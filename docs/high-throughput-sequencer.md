# MonoFS High-Throughput Sequencer & Post-Quantum Default Architecture

> **Status:** implemented. The sequencer, durable WAL, packer, PQC primitives,
> transport defaults, commit signatures, at-rest key transport and key tooling
> are in the live tree:
>
> * `internal/sequencer` — OCC + group commit (SEQ-1…SEQ-10 fixed)
> * `internal/commitstore` — Pebble WAL with atomic commit+signature
> * `internal/packer` — ordered coalescing, per-shard workers (PACK-1…PACK-7 fixed)
> * `internal/pqcrypto`, `internal/transport`, `internal/workspacebundle`,
>   `internal/router`, `internal/fuse`, `cmd/monofs-pqkey`
>
> Router integration is opt-in via `MONOFS_SEQUENCER_ENABLED`; namespace
> materialization is a second opt-in (`MONOFS_SEQUENCER_APPLY_NAMESPACE`).
> See [`sequencer-pqc-review.md`](./sequencer-pqc-review.md) for the finding-to-code map.

## 1. Overview & Goals

This specification extends `github.com/radryc/monofs` into a native Git
replacement capable of sustaining **1 to 50 commits/sec** while enforcing
**Post-Quantum Cryptography (PQC) by default** across transport, commit
authentication and at-rest key transport.

### Design Principles
1. **Decouple Ordering from Materialization:** keep the commit critical section
   strictly in RAM (< 1 ms) using Optimistic Concurrency Control (OCC) and
   group-commit WAL flushes, while micro-batching HRW namespace updates to
   `monofs-server` every 50–100 ms.
2. **Zero-Router Blob Plane:** clients encrypt and upload dirty file chunks
   directly to `monofs-fetcher` / CAS storage before submitting a compact
   `PushIntentRequest` to `monofs-router`.
3. **PQC Off the Hot Lock:** use quantum-safe 256-bit symmetric primitives
   (`AES-256-GCM`, `SHA3-256`) on the bulk data plane, hybrid
   `X25519MLKEM768` TLS 1.3 on long-lived gRPC streams, and hybrid
   `Ed25519 + ML-DSA-65` signatures verified before the OCC lock.
4. **Cross-Mount Freshness:** propagate committed changes across mounts in
   15–150 ms via prefix-filtered `SubscribeToChanges` invalidation streams
   without clobbering uncommitted local overlays.

### Non-goals / explicit limits
* Hybrid TLS key exchange protects session **confidentiality** against
  harvest-now-decrypt-later. It does **not** make certificate authentication
  quantum-safe; the chain is still Ed25519/ECDSA/RSA until ML-DSA certificates
  are provisioned. Application-layer commit signatures cover that leg.
* “50 commits/sec” is per-repository head, not per mount or per cluster; the
  sequencer must enforce per-repo fairness (see review OPS-2).

---

## 2. End-to-End Architecture

```
[monofs-client / monofs-session]
  internal/fuse/{overlaydb_vcs.go, commit.go, pull_merge.go, merge3.go}
  internal/pqcrypto (hybrid sign + ML-KEM DEK unwrap)
        |
        |-- (1) Direct encrypted CAS upload ---> [cmd/monofs-fetcher]
        |                                        internal/fetcher/workspace_source_push.go
        |
        |-- (2) PushIntent (PQ mTLS gRPC) -----> [cmd/monofs-router]
        |                                        internal/sequencer/sequencer.go
        |                                        (hybrid verify -> RAM OCC -> group-commit WAL)
        |                                               |
        |                       +-----------------------+-----------------------+
        |                       | (50-100ms micro-batch)                        | (async fanout)
        |                       v                                               v
        |       [internal/packer/packer.go]                         [Downstream Consumers]
        |       Coalesces path deltas & groups by HRW               internal/router/subscribe.go
        |       -> BatchApplyNamespace RPC                          internal/router/search_reindex.go
        |       -> [cmd/monofs-server / metastore]                  internal/router/pipeline/orchestrator.go
        |
        +<-- (3) InvalidationFrame (seq + changed paths) ----------- [internal/router/subscribe.go]
```

**Live-path integration.** The shipped commit path is
`internal/fuse/commit.go → workspacebundle.SourceCommitBundle →
internal/client.PushWorkspaceCommitBundle → router.UploadWorkspaceCommitBundle`.
The router now verifies the hybrid signature and, when enabled, sequences each
repository commit through `internal/sequencer`, assigning a durable
`Generation`. With `MONOFS_SEQUENCER_APPLY_NAMESPACE=true` the packer
materializes coalesced deltas through `IngestFileBatch`/`DeleteFile`.

---

## 3. Cryptographic Suite (PQC Default)

| Plane | Default Algorithm | Standard | Performance Profile |
| :--- | :--- | :--- | :--- |
| **Transport (mTLS)** | `X25519MLKEM768` (TLS 1.3) | Hybrid FIPS 203 | Amortized over persistent HTTP/2 gRPC streams |
| **Bulk Data (At Rest)** | `AES-256-GCM` + `HKDF-SHA3-256` | Symmetric AEAD | > 2 GB/s per core (AES-NI); 128-bit PQ security |
| **Key Wrapping (KEK -> DEK)** | `X25519MLKEM768` (hybrid) | FIPS 203 + RFC 7748 | Runs once per repository epoch / session |
| **Commit & Checkpoint Signing** | Hybrid `Ed25519 + ML-DSA-65` | FIPS 204 | ~0.1–0.3 ms verify/signature, executed before OCC lock |
| **Content Addressing** | `SHA3-256` (legacy `SHA-256` dual-read) | 256-bit Hash | ~128-bit classical collision resistance; Grover ~2^85 preimage |

### Key Hierarchy
* **Org/Root KEK (`ML-KEM-768` or hybrid):** managed in KMS/HSM or local
  vault. The KMS must actually hold an ML-KEM decapsulation key; an RSA/ECDSA
  KMS key cannot wrap post-quantum.
* **Epoch DEK (256-bit):** generated client-side, encapsulated to the repo’s
  public KEM key, stored as a `WrappedDEK`. Rotated weekly/monthly per
  repository; the key ring keeps previous epochs for reads.
* **Per-Blob AEAD Key:** derived via
  `HKDF-SHA3-256(EpochDEK, fresh_32B_salt, "monofs/pq/v1/aead/AES-256-GCM/"+epoch)`.
  A **separate** fresh 12-byte nonce is used for GCM. Ciphertext is
  content-addressed by `SHA3-256(plaintext)` or `SHA3-256(ciphertext)` per the
  CAS dedupe decision (review CRYPTO-12), not by an untagged bare digest.

### Signature transcript
Every signature covers a domain-separated, length-prefixed SHA3-256 transcript
that includes the protocol suite, operation domain, key id, repo, branch,
base generation, author/principal binding, timestamp, and every delta field
(path, op, mode, size, blob digest) plus the encrypted metadata hash. Never
sign a bare concatenation of caller-controlled fields (review CRYPTO-4).

---

## 4. Storage Keyspaces (`internal/metastore/store.go`)

| Bucket / Prefix | Key Structure | Value | Purpose |
| :--- | :--- | :--- | :--- |
| `tree/` | `<hrw_shard_key>` | Existing namespace/directory entry | Hot FUSE read path updated via `BatchApplyNamespace` |
| `heads/` | `<repo>/<branch>` | `{generation, commit_id}` | Durable head; recovered at startup, fenced in WAL batch |
| `commit/` | `<repo>/<branch>/<big_endian_gen>` | `CommitRecord` (encrypted payload + deltas) | Sequential commit history |
| `sig/` | `<repo>/<branch>/<big_endian_gen>` | `HybridSignature` (~3.3 KB) | Written in the same batch as `commit/` for atomicity |
| `hist/` | `<repo>/<branch>/<path_hash>/<inverted_gen>` | `gen`, `blob_digest`, `op_type` | $O(\log N)$ `log <file>` and `blame` on a single HRW shard |

**Generation rules.** Assign generations from a single-writer lease with a
fencing token; persist the head in the same Pebble batch as the commit; refuse
to serve after a restart or lease loss until the head is recovered. Never reset
`headGeneration` to zero (review SEQ-3, SEQ-10, STORE-1, STORE-2).

---

## 5. Load Profile (1 vs. 50 Commits/Sec)

| Subsystem | 1 Commit/Sec | 50 Commits/Sec | Mitigation |
| :--- | :--- | :--- | :--- |
| **PQ Verify (`internal/pqcrypto`)** | ~0.1–0.3 ms/signature | ~5–15 ms CPU/sec | Verified per request before acquiring the sequencer lock; gRPC supplies concurrency |
| **OCC Sequencer (`internal/sequencer`)** | < 1 ms RAM check | < 1 ms RAM check + 5–10 ms group-commit WAL | Zero network/disk I/O inside critical section |
| **Signature storage** | ~3.3 KB/s | ~165 KB/s (~14.3 GB/day) | Retention/compaction; consider cohort signatures for CI bursts |
| **Packer (`internal/packer`)** | 1 HRW flush/sec | 10 coalesced HRW flushes/sec (100 ms tick) | Deduplicates hot directory updates across ~5 commits/tick |
| **Search (`internal/search`)** | Near-real-time | 1–2 s debounced checkpoints | Indexes net diff between `materialized_generation` checkpoints |
| **CI (`internal/router/pipeline`)** | Per-commit | Coalesced `from_gen..to_gen` ranges | Prevents redundant build storms in `taskqueue.go` |

**Batching note.** A fixed 5 ms group-commit window at 50/s averages 0.25
commits per flush, so most commits still pay one fsync. Use linger-based group
commit (flush when the oldest request has waited N ms or the batch is full) and
measure p99, not just total time (review PERF-2).

---

## 6. Implemented correctness guarantees

| Finding | Implementation |
| :--- | :--- |
| SEQ-1 duplicate path / live eviction | `PathDelta` validation rejects duplicate paths; `repoState.evictOldestLocked` deletes only the current version |
| SEQ-2 bounded ring loses conflicts | pruning raises `minTracked`; `checkAndReserve` returns `ErrBaseTooOld` |
| SEQ-3 head before durability | generations are assigned and published only after `WAL.AppendBatch` succeeds |
| SEQ-4 duplicate retries | `request_id` dedup cache returns the original generation |
| SEQ-5 shutdown race | `sendMu` + `inflight` registration; the worker drains until no sender remains |
| SEQ-6 WAL stall | per-flush timeout + bounded exponential retry |
| SEQ-7 branch collisions | state and storage keys are `(repo, branch)` |
| SEQ-8 memory blowup | per-repo bound + process-wide `MaxTrackedPathsTotal` compaction |
| SEQ-10 restart | `WAL.Recover` + optional `VersionLoader` rebuild heads/versions |
| PACK-1 arrival order | `packer` keeps the highest generation per path |
| PACK-2 ignored apply errors | `materialized_generation` advances only after every shard acks |
| PACK-3 global materialized gen | per-`(repo, branch)` `applied` |
| PACK-4 head-of-line blocking | per-shard workers + bounded queues |
| PACK-5 blocking enqueue | non-blocking `Enqueue` with `OnDirty` replay signal |
| PACK-6 generation gaps | only contiguous runs are flushed |
| PACK-7 no retry | per-shard retry/backoff and requeue |

---

## 7. Observability

The sequencer and packer register Prometheus metrics on the router's existing
`/metrics` endpoint (the same registry as `monofs_server_ops_total`):

| Metric | Purpose |
| :--- | :--- |
| `monofs_sequencer_pushes_total{outcome}` | Accepted / conflict / invalid / unauthenticated / error |
| `monofs_sequencer_conflicts_total` | OCC conflicts |
| `monofs_sequencer_errors_total{kind}` | WAL and other errors |
| `monofs_sequencer_wal_queue_depth` | Group-commit backlog |
| `monofs_sequencer_wal_batch_size_bucket` | Group-commit batch size |
| `monofs_sequencer_wal_flush_seconds_bucket` | WAL append/fsync latency |
| `monofs_sequencer_signature_verify_seconds_bucket` | Hybrid signature verification latency |
| `monofs_sequencer_tracked_versions` | OCC memory footprint |
| `monofs_sequencer_head_generation{repo,branch}` | Committed head |
| `monofs_packer_queue_depth` | Inbound coalescing backlog |
| `monofs_packer_batches_applied_total` | Fully applied batches |
| `monofs_packer_batches_failed_total` | Failed/requeued batches |
| `monofs_packer_commits_dropped_total` | Non-blocking enqueue overflow |
| `monofs_packer_materialized_generation{repo,branch}` | Materialized high-water mark |
| `monofs_packer_worker_queue_depth{node}` | Per-shard apply backlog |

Doctor ships a built-in dashboard, **MonoFS Commit Pipeline & Sequencer**
(`preset-monofs-commit-pipeline`), in
`doctor/internal/dashboards/presets.go`. It is visible in the default
Dashboards list and covers commit rate by outcome, conflicts, WAL latency and
depth, verification latency, batch size, tracked versions, inflight senders,
packer queues, failures, drops, per-shard worker depth, and materialization lag
(`head_generation - materialized_generation`).

## 8. Migration plan (PQC rollout)

1. **Observe:** enable `STRATA_TLS_PQC=preferred` fleet-wide; collect
   `tls.CurveID` telemetry to confirm hybrid negotiations.
2. **Sign:** provision client signing keys (`monofs-pqkey gen-signing`), set
   `MONOFS_PQ_SIGNING_KEY_FILE`; configure the router verifier key set. Accept
   unsigned pushes but log them.
3. **Enforce signatures:** set `MONOFS_PQ_REQUIRE_COMMIT_SIG=true`.
4. **Wrap at-rest keys:** `monofs-pqkey wrap-dek` the existing archive key,
   deploy `MONOFS_PQ_KEM_KEY_FILE` + `MONOFS_PQ_WRAPPED_DEK_FILE`, then remove
   `MONOFS_ENCRYPTION_KEY` from the environment.
5. **CAS digest migration:** dual-read `sha256:` and `sha3-256:`, write new
   objects with SHA3-256, then retire legacy writes.
6. **Transport strict:** move to `STRATA_TLS_PQC=required` once every peer is
   upgraded.
