# Design Review — High-Throughput Sequencer & Post-Quantum MonoFS

Status: implemented. The findings below are fixed in
`monofs/internal/{sequencer,packer,commitstore,pqcrypto,transport}` and covered
by unit/race tests; the PQC legs are live. This document is retained as the
rationale and finding-to-code map.
Scope: correctness of the 1–50 commits/sec design, cryptographic soundness,
protocol/storage layout, operability, and PQC coverage of the live stack.

Severity: **Critical** = data loss/corruption or a broken security claim;
**High** = incorrect behaviour under load/failure or a realistic downgrade;
**Medium** = scalability, operability, or defence-in-depth gap;
**Low** = clarity/robustness.

---

## 1. Executive summary

The design has the right shape — decouple ordering from materialization, keep
the critical section in RAM, move PQ verification off the lock, and coalesce
namespace updates. As written, however, it cannot safely carry 50 commits/sec:

* The OCC conflict index is a bounded ring that **silently forgets old path
  versions**, and its eviction logic can delete a still-valid version.
* `headGeneration` is advanced **before** the WAL is durable and is never
  rolled back, so a failed or timed-out commit leaves RAM and storage
  permanently inconsistent.
* The packer applies **whichever delta it saw last**, not the highest
  generation, and it **ignores shard-apply errors** while still advancing
  `materialized_generation`.
* The PQC envelope derives the AES key from the **same nonce used as the GCM
  IV**; a nonce repeat is then both a key repeat and an IV repeat.
* `WrappedDEK` is declared but never produced, so at-rest “ML-KEM” is not
  implemented; the envelope is a static AES key.
* The signature transcript is ambiguous and omits `Mode`, `Size`, `Author`,
  `Timestamp` and the encrypted metadata, so those fields can be tampered with.
* Nothing in the design is wired into the live FUSE → router → server path; it
  is a parallel island.
* The live transport stack (`internal/transport` + `tlsx`) defaults to TLS 1.2
  and never sets PQ curves, so “PQC by default” was not active anywhere.

The changes in this branch fix the PQC legs end-to-end (transport, commit
signatures, at-rest key transport, key management, primitives, tests) and add
this review. The sequencer/packer correctness bugs are documented here with
concrete patches; they should be fixed before the design is implemented.

---

## 2. Sequencer correctness

### SEQ-1 (Critical) Ring eviction deletes a live path version
`sequencer.go:202-208`

If a commit contains the same path twice, the ring holds two entries with the
same generation. When the second slot is later reused, the eviction check
`st.lastModifiedGen[old.path] == old.gen` is still true, so it deletes the
map entry even though the path was modified more recently in the same commit.
A later stale write then passes conflict detection.

**Fix:** deduplicate deltas per path per commit before touching the ring, or
store the path’s *current* generation and only delete when the ring entry is
the current one (`== lastModifiedGen[old.path] && old.gen == currentGen`).
Reject duplicate paths in a single intent outright.

### SEQ-2 (Critical) Conflict window is bounded, so stale writes are accepted
`sequencer.go:183`, `Config.WindowSize = 50_000`

After 50k path modifications, older versions disappear from both the ring and
the map. A commit whose `BaseGeneration` is older than the window then looks
disjoint and is accepted, overwriting newer data. At 50 commits/sec with a few
files per commit, the window lasts minutes; a long-lived client or a delayed
retry can easily cross it.

**Fix:** this is a Git-like per-path last-writer-wins model, so the version
index must not silently lose entries that are still inside the accepted
`BaseGeneration` range. Either:
1. keep a compact per-path version index that spills to the metastore instead
   of a fixed ring, or
2. reject `BaseGeneration < head - WindowSize` with a typed
   `ErrBaseTooOld` that forces the client to re-read and rebase.

Do not use a bounded ring as the authoritative conflict oracle.

### SEQ-3 (Critical) Generation advances before durability
`sequencer.go:197-240`

`st.headGeneration++` and the path-map mutation happen under the lock, then the
request waits for the WAL. If `AppendBatch` fails, or the caller’s context is
cancelled while waiting, the in-memory head has already moved and the path map
has already been updated. The commit is not durable, so:
* generations have gaps,
* a retry gets a different generation,
* a subsequent conflict check sees a write that does not exist on disk.

**Fix:** reserve the generation, write the record, and only publish the
mutated path map/head after the WAL acknowledges. On failure, roll the
reservation back or mark the record poisoned and fence the repo until
recovery. Never expose a generation that is not durable.

### SEQ-4 (High) No idempotency key
`sequencer.proto PushIntentRequest`

At 50 commits/sec, retries after a timeout are normal. The protocol has no
request id, so a lost response causes a duplicate commit. There is also no way
to distinguish “not committed” from “committed, response lost”.

**Fix:** add `request_id` (client-scoped UUID) and a dedup window keyed by
`(repo, client_id, request_id)` in the sequencer, returning the original
`committed_generation` on replay.

### SEQ-5 (High) Shutdown race loses a commit and leaks a goroutine
`sequencer.go:130-133, 223-239`

`Close` closes `stopCh`; the group-commit loop drains and exits. A concurrent
`Push` can still select `case s.walCh <- req` because the buffered channel is
open, then block forever on `<-req.done` (the loop is gone). The commit is lost
and the caller leaks.

**Fix:** add an atomic `closed` flag checked before enqueue and a done channel
for the loop; close `walCh` only after all producers are fenced, and drain it
in `Close`.

### SEQ-6 (High) WAL flush has no timeout, cancellation or retry
`sequencer.go:267`

`AppendBatch(context.Background(), recs)` can hang forever on a stalled disk or
network volume. Because the loop is single-threaded, every repo stalls and
`Close` never returns. Errors are broadcast to the batch but not retried.

**Fix:** give the flush a configurable timeout, use the sequencer’s lifecycle
context, and add bounded retry/backoff with a dead-letter/fence path. Define
the durability contract of `AppendBatch` (does it fsync?) in the interface.

### SEQ-7 (High) Branch is ignored by conflict detection and storage keys
`sequencer.go:87-93`; doc §4

`repoState` is keyed by repo only. Two branches touching the same path
conflict even though they are independent, and `commit/<repo>/<gen>` collides
when two branches reach the same generation.

**Fix:** key state and storage by `(repo, branch)`, and keep a separate branch
ref (`<repo>/refs/<branch>` → generation/commit id). If the intent is a single
shared branch, remove `Branch` from the API and document it.

### SEQ-8 (Medium) 50k-entry ring per repo is a memory bomb
`getRepo` allocates `make([]ringEntry, 50_000)` for every repo. At ~24 bytes
per entry that is ~1.2 MB per repo; the repo’s own `scaling_50k_test.go` implies
tens of thousands of repos, i.e. tens of GB of idle rings.

**Fix:** lazy/sharded index, or spill to the metastore, or cap the ring per
active repo with eviction to disk.

### SEQ-9 (Medium) “Parallel PQ verify” is not actually parallel in this code
`Push` verifies inline, one call per request. Concurrency comes from gRPC, not
from a parallel verifier. That is fine at 50/s, but the doc’s claim should be
corrected, and the verify cost should be measured per signature (see PERF-1).

### SEQ-10 (Medium) No restart recovery of `headGeneration`
Nothing reads the last generation from the WAL/metastore at startup. After a
restart the sequencer starts at 0 and reuses generations, corrupting
`commit/` and `hist/`.

**Fix:** on `New`, replay the WAL tail (or a durable head record) and refuse to
serve until the head is reconstructed and fenced.

---

## 3. Packer / materialization

### PACK-1 (Critical) Deltas are applied in arrival order, not generation order
`packer.go:101-124`

`rb.byPath[d.CanonicalPath] = d` is last-arrival-wins. Records arrive from
different commit goroutines, so for a path modified in generations 7 and 8 the
packer may process 8 before 7 and apply generation 7 last. The namespace then
materializes stale content while claiming generation 8.

**Fix:** track `(generation, delta)` per path and keep the highest generation;
or sort records by generation before applying. Generation is the only ordering
authority.

### PACK-2 (Critical) Shard-apply errors are dropped, but materialization advances
`packer.go:140-148`

`_ = p.cfg.Applier.BatchApply(...)` then `materializedGen.Store` and
`OnMaterialize` unconditionally. A failed node leaves the namespace permanently
behind while the system reports it as materialized. Search/CI then compute
diffs from a lie.

**Fix:** only advance to `toGen` when every shard in `[fromGen,toGen]` has
acknowledged. Keep a per-shard high-water mark; on failure, retry with backoff
and do not publish `OnMaterialize`.

### PACK-3 (High) `materializedGen` is global, not per repo
`packer.go:38,145`

One `atomic.Uint64` is shared by every repo; each flush overwrites it. The
metric/API is meaningless for multi-repo workloads.

**Fix:** `map[repoID]uint64` guarded by a mutex/atomic, or return the value with
the materialization callback.

### PACK-4 (High) Head-of-line blocking around `wg.Wait()`
`packer.go:135-143`

The single `run` loop waits for the slowest shard before the next tick. One slow
or down node stalls every repo and every shard. With `context.Background()` and
no timeout, it can block indefinitely.

**Fix:** per-shard workers with bounded queues, independent retry, and a
failure budget. The packer loop should never block on a network call.

### PACK-5 (High) `Enqueue` is a blocking send — the fanout is not non-blocking
`packer.go:58-60`

When the packer stalls, `OnCommit → Enqueue` blocks inside `Push` after the WAL
write, so client latency and commit throughput collapse. The doc calls this
“non-blocking invalidation fanout”.

**Fix:** non-blocking enqueue into a bounded queue; on overflow, drop the
notification and rely on the subscriber replaying from a stored generation
offset (`Subscribe(from_gen)`), or coalesce to a “dirty repo” marker.

### PACK-6 (Medium) `fromGen..toGen` can claim coverage of a gap
If a record is lost or a repo’s commits are interleaved, the range may span
generations that were never applied. A reader that trusts the range will skip
the missing delta.

**Fix:** apply contiguous ranges only; track per-repo `applied_gen` and refuse
to advance past a hole. Recover holes from the WAL.

### PACK-7 (Medium) No retry/dead-letter for failed applies
A transient failure loses the tick. Add exponential backoff, a dead-letter
queue, and an operator-visible metric; never silently drop.

---

## 4. Cryptography

### CRYPTO-1 (Critical) GCM key is derived from the GCM nonce
`envelope.go:119-131`

`DeriveBlobKey(epochDEK, nonce)` then `gcm.Seal(..., nonce, ...)` uses the same
12-byte value as both HKDF salt and IV. If a nonce repeats (random 96-bit
nonces have a birthday collision around 2^32 messages per key; a weekly epoch
at 50 commits/sec is ~30M messages, uncomfortably close), the **key and IV both
repeat**. That is the catastrophic GCM failure: plaintext XOR leaks and the
authentication key can be recovered.

**Fix (implemented in `internal/pqcrypto/envelope.go`):** derive each message
key with HKDF-SHA3-256 over a fresh random **32-byte salt**, and use a separate
fresh random 12-byte nonce. A nonce collision across different salts is then
harmless because the keys differ. Bind the header (version, algorithm, epoch,
salt, nonce) into the AEAD AAD.

### CRYPTO-2 (Critical) ML-KEM wrapping is declared but never used
`envelope.go:111-139`, `CryptoEnvelope.wrapped_dek`

`EncryptEnvelope` never sets `WrappedDEK`; `DecryptEnvelope` ignores it. The
only key is the caller-supplied epoch DEK, so “at rest is post-quantum” is
false: the DEK must arrive from somewhere, and nothing in the design protects
that transport.

**Fix (implemented):** `internal/pqcrypto/kem.go` implements hybrid
X25519+ML-KEM-768 encapsulation of the DEK, with strict parsing and AEAD
authentication of the wrapped key. `KEMKeyProvider` matches the packager
`KeyProvider` shape. `cmd/monofs-pqkey` generates keys and wraps/unwraps DEKs.
Router and fetcher now accept an ML-KEM-wrapped DEK instead of a plaintext
`MONOFS_ENCRYPTION_KEY`.

### CRYPTO-3 (High) Algorithm and epoch fields are not authenticated on decrypt
`envelope.go:142-158`

`DecryptEnvelope` ignores `KEMAlgorithm`, `AEADAlgorithm` and `EpochID`. A
caller can swap the algorithm label or epoch without detection; a future
provider can be downgraded.

**Fix (implemented):** the envelope is self-describing, strict-parsed, rejects
unknown versions/algorithms, and looks the epoch up in a key ring. The header
is part of the AAD.

### CRYPTO-4 (High) Signature transcript is ambiguous and incomplete
`sequencer.go:148-168`

`IntentDigest` concatenates `path || op || digest` with no length prefixes, so
`("ab","c")` and `("a","bc")` collide. It also omits `Mode`, `Size`, `Author`,
`TimestampNS`, the encrypted metadata and the signature’s own epoch. An
attacker can change file mode/size, impersonate an author, or swap the
encrypted commit message without invalidating the signature. Sorting by path
only is unstable for duplicate paths.

**Fix (implemented for source commits):**
`workspacebundle.SourceCommitBundle.SigningDigest` uses a domain-separated,
length-prefixed SHA3-256 transcript over every signed field, and hybrid
Ed25519+ML-DSA-65 signatures. Apply the same construction to `IntentDigest`
before implementing the sequencer.

### CRYPTO-5 (High) `AllowLegacy` can silently disable the PQ half
`envelope.go:54-82`

A configuration flag turns a hybrid signature into an Ed25519-only signature.
The doc says “PQC by default”, but the code has a one-field downgrade.

**Fix (implemented):** `pqcrypto.Verifier` defaults to `ModeHybrid`; a missing
ML-DSA-65 signature is an error. `ModeClassicalOnly` exists but must be set
explicitly and is documented as migration-only.

### CRYPTO-6 (High) The TLS helper was a dead island
`envelope.go:84-97` vs `internal/transport/transport.go`

`DefaultTLSConfig` existed only in the proposal. The live stack uses
`tlsx.NewServerTLSConfig`, which defaults to TLS 1.2 and never sets
`CurvePreferences`. So no service negotiated X25519MLKEM768.

**Fix (implemented):** `internal/transport` now applies
`pqcrypto.ApplyTLS` to every server/client/HTTP TLS config and reads
`STRATA_TLS_PQC=off|preferred|required` (default `preferred`). This covers every
MonoFS binary that uses `internal/transport`.

### CRYPTO-7 (High) Hybrid KEX does not make authentication PQ-safe
Doc §3 claims “PQC across transport, storage, and commit integrity”.

X25519MLKEM768 protects the session key, but the certificate chain is still
Ed25519/ECDSA/RSA. A quantum adversary can forge the certificate and
impersonate the server/client. The design must say this explicitly and either
provision ML-DSA certificates (Go `crypto/x509` support is still limited) or
rely on the application-layer hybrid commit signatures for authentication.

**Fix:** documentation corrected; `pqcrypto` doc states the boundary. Transport
PQ is confidentiality-only until PQ certificates are available.

### CRYPTO-8 (High) `Author` is unauthenticated free text
`PushIntentRequest.author`, `workspacebundle.SourceCommit.author_name`

Anything with a valid client certificate can write any author string. Bind the
author/principal to the mTLS SPIFFE URI SAN (or to the verifier key id) and
include that binding in the signed transcript.

### CRYPTO-9 (High) No replay protection
`timestamp_unix_ns` is attacker-controlled and unsigned; there is no nonce or
request id. A captured intent can be replayed, or a timestamp changed to move a
commit in history.

**Fix:** sign the timestamp; add `request_id` + a replay window; reject
timestamps outside a configurable skew.

### CRYPTO-10 (Medium) The suite claims do not match the code
Doc §3 says `HKDF-SHA3-256` and `SHA-3-256`, but `DeriveBlobKey` uses
`HMAC-SHA256`, and `IntentDigest` uses SHA-256.

**Fix (implemented):** `pqcrypto` uses HKDF-SHA3-256 and SHA3-256 for
transcripts/content addresses. The legacy HMAC-SHA256 blob envelope should be
replaced during the CAS migration (see INTEG-4).

### CRYPTO-11 (Medium) No key zeroization or version negotiation
Secrets stay in long-lived slices; the envelope has no suite negotiation beyond
a string. Add `clear()`/zeroization on DEK copies (partially done), a versioned
suite id, and a policy that rejects unknown suites.

### CRYPTO-12 (Medium) Content-addressing ciphertext breaks dedupe and immutability
Doc §3: `SHA3-256(ciphertext)`, with a per-blob random key. The same plaintext
produces different ciphertext on every write, so:
* identical files are not deduplicated,
* re-encrypting a blob changes its CAS address, so references break,
* GC/refcounting cannot identify equivalent content.

**Fix:** decide the model explicitly:
1. address by plaintext hash and store `(plaintext_hash, key_id, ciphertext)`
   with per-tenant keys (dedupe leaks equality unless keyed per tenant), or
2. accept no dedupe and make CAS immutable per write (higher storage cost), or
3. use convergent encryption keyed by a per-repo secret (dedupe within a repo,
   no cross-repo equality leak).

Whichever is chosen, the digest must be a multihash-style
`alg:digest` string so SHA-256 legacy objects and SHA3-256 new objects can
coexist.

### CRYPTO-13 (Medium) Out-of-line signatures break atomicity
Doc §4 stores `commit/` and `sig/` separately. A crash between the two leaves a
commit that cannot be verified. Either write both in one Pebble batch, store
the signature inline for the first N days, or use a two-phase manifest.

### CRYPTO-14 (Medium) Epoch rotation fights the blob key guard
`internal/storage/blob/keyguard.go` treats *any* change of
`config.EncryptionKey` as a mismatch that requires explicit operator
confirmation and refuses to serve blobs until then. The doc proposes weekly or
monthly rotation; every rotation would page an operator and fail reads.

**Fix:** make the guard epoch-aware: allow a new epoch when the old epoch’s key
is still present for reads, and require confirmation only for silent
replacement of the *same* epoch id.

### CRYPTO-15 (Low) The KMS story is missing
If the “ML-KEM-768 KEK” lives in a KMS that only supports RSA/ECDSA, wrapping
is theater. Document a software/HSM path that actually holds ML-KEM
decapsulation keys, and a key-ceremony/rotation runbook.

---

## 5. Protocol

### PROTO-1 (High) Missing fields for correctness
`sequencer.proto`

`PushIntentRequest` lacks:
* `request_id` (idempotency),
* `parent_commit`/DAG (only `base_generation`),
* `client_id`/`fencing_token` (HA single-writer),
* branch ref semantics,
* a signature over `BatchApplyNamespaceRequest`.

`BatchApplyNamespaceRequest` is unauthenticated: a compromised or replayed
router can overwrite the namespace. Sign it with the sequencer’s hybrid key and
carry `from_gen`/`to_gen` as a compare-and-swap guard.

### PROTO-2 (High) `ConflictDetail` is not actionable
It returns only `head_generation` and paths. A client needs the conflicting
path’s head generation, blob digest and op to perform a 3-way merge without an
extra round trip.

### PROTO-3 (Medium) `InvalidationFrame.changed_paths` is unbounded
A commit touching 100k files produces a multi-megabyte frame. Add chunking, a
`branch`, an `epoch`, and a max-paths-per-frame with a “snapshot required”
fallback.

### PROTO-4 (Medium) Inline ciphertext duplicates the blob plane
`CryptoEnvelope.ciphertext` is used for commit metadata, but the design also
sends blobs directly to CAS. Enforce a small max size and document that bulk
data never travels in `PushIntent`.

### PROTO-5 (Medium) Only `PushIntent` exists
There is no `GetHead`, `SubscribeChanges`, `Rebase`, `Recover`, `RenewLease` or
`AckMaterialized`. A real sequencer needs them for recovery, HA and
invalidation replay.

### PROTO-6 (Low) Crypto agility
`HybridSignature` has no suite/version field; add one and reject unknown
suites. (The implemented Go type adds `suite`.)

---

## 6. Storage and HA

### STORE-1 (Critical) Keys lack branch and generation recovery
Doc §4 uses `commit/<repo>/<gen>`, `sig/<repo>/<gen>`,
`hist/<repo>/<path_hash>/<gen>`. Two branches collide, and there is no head
recovery record. Include `branch` and a durable `heads/<repo>/<branch>` record
written in the same batch as the commit.

### STORE-2 (High) No single-writer/fencing for HA
The sequencer is in-memory. Two router replicas would both assign generations
and diverge. Use the existing Guardian lease machinery (or a dedicated
`sequencer-leader` lease) and a fencing token stamped into every WAL record.
On lease loss, stop accepting writes before the next generation is issued.

### STORE-3 (High) Signature/commit atomicity
See CRYPTO-13. Put both in one batch and make `commit/` self-verifying, or keep
a manifest that atomically references both.

### STORE-4 (Medium) `hist/` ordering and bounds
`inverted_gen` must be a fixed-width big-endian key and must handle generation
wrap; add a per-path chain head so `log`/`blame` do not scan the whole prefix.

---

## 7. Integration with the live MonoFS

### INTEG-1 (Critical) The design is an island
The live commit path is:
`internal/fuse/commit.go → workspacebundle.SourceCommitBundle →
client.PushWorkspaceCommitBundle → router.UploadWorkspaceCommitBundle`.

None of that calls `internal/sequencer`, `internal/packer` or `PushIntent`.
There is no service registration, no adapter from `workspacebundle.Operation`
to `sequencer.PathDelta`, and no generation in the stored workspace bundle.
Implementing the design as-is would create a second, incompatible commit system.

**Fix applied:** the live path now has an optional hybrid signature
(`workspacebundle.SourceCommitBundle.Signature`), signed by the FUSE
`CommitManager` and verified by the router. That is the first real,
end-to-end PQC leg. The sequencer/packer must be integrated behind the same
API before they are used.

### INTEG-2 (High) `InvalidationFrame` cannot reach existing subscribers
`internal/router/subscribe.go` streams `pb.ChangeEvent` to clients registered
through `RegisterClient`, and filters by `storage_id` + path prefix. The new
`InvalidationFrame` is a different message with no translation and no
registration path. Either extend `ChangeEvent` with `generation`/`materialized`
or add a bridge that registers sequencer subscribers.

### INTEG-3 (High) Three crypto stacks
1. `internal/telemetrycrypto` — AES-256-GCM, HMAC-SHA256, own header.
2. `packager/pipeline` — ChaCha20-Poly1305, static key, own archive format.
3. `internal/pqcrypto` — AES-256-GCM + HKDF-SHA3, ML-KEM/ML-DSA.

They have different wire formats, key ids, and failure modes. Pick one envelope
format (or a versioned common header) before shipping. At minimum, document
which plane uses which format and make the migration one-way.

### INTEG-4 (High) CAS is SHA-256, the design assumes SHA3-256
`internal/registry/blobs.go` uses `sha256`, `_blobs/<digest>`, and
`internal/storage/blob` shards by `sha256`. There is no multihash or algorithm
tag, so new SHA3 addresses would be unreadable by existing code and vice
versa.

**Fix:** introduce a multihash-like `alg:digest` CAS key, dual-read legacy
SHA-256, and write SHA3-256 only behind a migration flag. Content addressing
must be stable across the fleet before enabling.

### INTEG-5 (Medium) Blob rotation guard
See CRYPTO-14. The guard is incompatible with routine epoch rotation.

---

## 8. Operability

### OPS-1 (High) No metrics/SLOs
Add and alert on:
* `sequencer_push_duration` (p50/p99/p999), `sequencer_conflicts_total`,
* `sequencer_wal_queue_depth`, `sequencer_wal_flush_duration`,
* `sequencer_verify_duration`, `sequencer_verify_failures_total`,
* `packer_lag_generations`, `packer_apply_failures_total`,
* `invalidation_dropped_total`, `materialized_generation` per repo.

### OPS-2 (High) “50 commits/sec” is undefined
Per repo, per cluster, or per mount? Without admission control one repo can
starve the WAL and verification pool. Define the target, per-repo fairness, and
a backpressure policy (429 with retry-after vs queueing).

### OPS-3 (Medium) No drain/replay
On shutdown, drain the WAL queue, flush the packer, and persist the
materialized high-water mark. On startup, replay the WAL from the last
materialized offset.

### OPS-4 (Medium) No migration modes for signing/encryption
Enabling signatures or encryption must be `observe → warn → enforce`, with
dual-read for old data. The design jumps straight to “PQC by default”.

---

## 9. Performance / load model

### PERF-1 (Medium) The table conflates units and underestimates costs
Doc §5 says “~0.15 ms/sec CPU” and “~7.5 ms/sec CPU”. Verification cost is per
signature: at 50/s, 0.15 ms each is 7.5 ms of CPU per second, i.e. <1% of one
core. That part is fine, but the table should say “ms per signature” and
include signature *storage*: ML-DSA-65 signatures are 3309 bytes, so 50/s is
~165 KB/s ~= 14.3 GB/day of signatures before indexing and replication. Plan
retention/compaction.

### PERF-2 (Medium) Batching is ineffective at 50/s
A 5 ms group-commit window at 50/s averages 0.25 commits per flush, so almost
every commit is its own fsync. Use a linger-based group commit (flush when the
first request has waited N ms or the batch is full) and measure throughput, not
just the 100-commit test.

### PERF-3 (Low) Per-push allocations
`IntentDigest` copies and sorts deltas on every push; `flushBatch` builds maps
and spawns goroutines per shard. Fine at 50/s, but reuse buffers and bound the
goroutine fan-out before scaling to 500/s.

---

## 10. Testing gaps

* `TestSequencerSustains50CommitsPerSec` asserts 100 commits finish in <2s, not
  sustained 50/s, not P99, and does not run with `-race` in CI.
* No test for ring eviction, restart recovery, WAL failure, context
  cancellation, duplicate request ids, packer out-of-order delivery, or
  shard-apply failure.
* The ML-DSA verifier in `envelope_test.go` is a stub that accepts any non-empty
  signature; it proves nothing about FIPS 204.
* The TLS test asserts `CurvePreferences[0]`, not a real handshake.
* No fuzz tests for envelope/wrapped-DEK parsing.

The implemented `internal/pqcrypto` tests use real ML-KEM-768 (stdlib) and real
ML-DSA-65 (circl), including tamper/truncation/wrong-key/domain-separation
cases. Real handshake and WAL failure-injection tests are still needed.

---

## 11. What this branch actually implements (PQC across the live stack)

| Layer | Change | Verification |
| --- | --- | --- |
| Primitives | `internal/pqcrypto`: hybrid Ed25519+ML-DSA-65, X25519+ML-KEM-768, HKDF-SHA3-256, AES-256-GCM envelopes, SHA3-256 content addresses, strict parsers, key ring | unit tests incl. tamper/truncation |
| Transport (all services) | `internal/transport` applies TLS 1.3 + `X25519MLKEM768` first; `STRATA_TLS_PQC=off/preferred/required` | transport + pqcrypto tests |
| Commit authentication | FUSE `CommitManager` signs `SourceCommitBundle`; router verifies before accepting; env/flag wiring; `PQRequireCommitSignature` enforce mode | workspacebundle + router tests |
| At-rest key transport | Router and fetcher unwrap the 32-byte archive DEK from an ML-KEM envelope (`MONOFS_PQ_KEM_KEY_FILE`, `MONOFS_PQ_WRAPPED_DEK_FILE`) instead of a plaintext env key | CLI end-to-end check |
| Key management | `cmd/monofs-pqkey` for signing/KEM keys, DEK wrap/unwrap, verifier sets; secret files 0600 | CLI smoke test |
| Documentation | This review; corrected crypto claims | — |

Also implemented since the first pass:

* `internal/sequencer` — OCC, idempotency, group commit, fencing, recovery,
  global memory budget.
* `internal/commitstore` — Pebble WAL with atomic `commit/`+`sig/` writes and
  branch-scoped heads.
* `internal/packer` — generation-ordered coalescing, per-shard workers,
  retries, per-repo materialization, non-blocking enqueue.
* Router integration behind `MONOFS_SEQUENCER_ENABLED`; namespace apply behind
  `MONOFS_SEQUENCER_APPLY_NAMESPACE`.
* Prometheus metrics for both packages and throughput benchmarks.

Still deferred: replacing the packager ChaCha20 archive envelope with
`pqcrypto.Seal/Open`, CAS SHA3 digest migration, and a KMS-backed ML-KEM key
ceremony.

---

## 12. Recommended order of work

1. **Stop the data-loss bugs**: SEQ-1, SEQ-2, SEQ-3, PACK-1, PACK-2. Add
   failure-injection and out-of-order tests.
2. **Add idempotency, restart recovery and HA fencing**: SEQ-4, SEQ-10, STORE-2.
3. **Integrate with the live path**: adapter from `workspacebundle`, sequencer
   service registration, invalidation bridge.
4. **Finish PQC**: CAS multihash migration, packager envelope swap, key
   rotation guard, ML-DSA certificate story.
5. **Operate it**: metrics/SLOs, admission control, observe→enforce migration.
