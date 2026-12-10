# High-Throughput Sequencer + Post-Quantum MonoFS — Change Summary

This change implements the revised sequencer/PQC design in the live tree.

## 1. Sequencer and WAL

- `internal/sequencer` implements OCC with:
  - duplicate-path rejection and safe ring eviction;
  - a `minTracked` floor that returns `ErrBaseTooOld` instead of silently
    accepting a stale base;
  - generation assignment and publication only after WAL acknowledgement;
  - `request_id` idempotency with concurrent-retry coalescing;
  - graceful shutdown that drains registered senders;
  - WAL timeout/retry, per-`(repo, branch)` state, sharded state maps, fencing
    tokens, and a process-wide version-index budget.
- `internal/commitstore` is a Pebble WAL with branch-scoped keys and atomic
  `commit/` + `sig/` writes (`pq_heads`, `pq_commit`, `pq_sig`). It implements
  `WALStore` and `VersionLoader`, so restart recovers heads and recent versions.
- Tests cover disjoint/overlapping stale bases, pruning floors, WAL failure,
  idempotency, concurrency, branch isolation, recovery, fencing, shutdown,
  signature binding, and the global memory budget. Benchmarks are in
  `bench_test.go`.

## 2. Packer

- `internal/packer`:
  - applies deltas by generation (highest generation wins per path);
  - flushes only contiguous generation runs;
  - advances `materialized_generation` only after every shard acknowledges;
  - keeps per-`(repo, branch)` materialized generations;
  - uses per-shard workers with bounded queues, retries/backoff, and a backlog,
    so a slow node cannot block other repos;
  - `Enqueue` is non-blocking and signals `OnDirty` on overflow.
- Tests cover coalescing, out-of-order arrival, gaps, apply failures, per-repo
  materialization, slow shards, close/drain, and enqueue-after-close.

## 3. Router integration (opt-in)

- `MONOFS_SEQUENCER_ENABLED=true` starts the sequencer with
  `MONOFS_SEQUENCER_STATE_DIR`.
- `UploadWorkspaceCommitBundle` sequences each repository commit after the
  hybrid signature check and stores the assigned `Generation`.
- `MONOFS_SEQUENCER_APPLY_NAMESPACE=true` starts the packer and materializes
  coalesced deltas via `IngestFileBatch`/`DeleteFile`.
- `BaseGeneration` and `Generation` were added to
  `workspacebundle.SourceCommitRepository`; `BaseGeneration` is signed.
- `Operation` gained `blob_digest` and `size` so clients can commit content
  uploaded out of band.

## 4. Post-quantum coverage

- `internal/pqcrypto`: hybrid Ed25519+ML-DSA-65 signatures, hybrid
  X25519+ML-KEM-768 DEK wrapping, HKDF-SHA3-256 + AES-256-GCM envelopes with
  separate salt/nonce, SHA3-256 content addresses, strict parsers, epoch key
  ring, 0600 key files.
- `internal/transport`: TLS 1.3 + `X25519MLKEM768` first;
  `STRATA_TLS_PQC=off|preferred|required`.
- Source pushes carry hybrid signatures; the router verifies them and supports
  `MONOFS_PQ_REQUIRE_COMMIT_SIG=true`.
- Router/fetcher can unwrap the at-rest DEK from an ML-KEM envelope
  (`MONOFS_PQ_KEM_KEY_FILE`, `MONOFS_PQ_WRAPPED_DEK_FILE`).
- `cmd/monofs-pqkey` generates keys, wraps/unwraps DEKs, and builds verifier
  sets.

## 5. Doctor dashboards

All sequencer and packer metrics are registered in the router's default
Prometheus registry and scraped from `/metrics`. Doctor has a built-in preset,
`preset-monofs-commit-pipeline` ("MonoFS Commit Pipeline & Sequencer"), which
is included in `builtInPresets()` and therefore appears in the default
Dashboards list. It covers commit outcomes, conflicts, WAL queue/flush, verify
latency, tracked versions, inflight senders, packer queue/failures/drops,
per-shard worker depth, and materialization lag.

## 6. Verification

```bash
go build ./...
go test ./internal/pqcrypto ./internal/transport \
        ./internal/workspacebundle ./internal/client ./internal/fuse
go test ./internal/sequencer ./internal/packer ./internal/commitstore
go test -race ./internal/sequencer ./internal/packer ./internal/commitstore
go test ./internal/router
```

All pass. Benchmarks:

```bash
go test ./internal/sequencer -run '^$' -bench BenchmarkSequencer -benchtime=2s
```

Reference result on the development host: ~14k disjoint commits/sec parallel,
~450 serial single-repo commits/sec with a 2ms group-commit linger (well above
the 50/sec target).
