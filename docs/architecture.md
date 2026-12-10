# MonoFS Architecture

**Scope:** code-derived architecture of the MonoFS monorepo. References are to source files and symbols; line numbers are navigation aids.

## 1. What MonoFS is

MonoFS is a distributed, content-addressed filesystem and workspace service aimed at large monorepos. It exposes a POSIX-like namespace through a FUSE client (and an optional kernel module), while separating:

- **namespace and metadata** (storage nodes, Pebble),
- **content and upstream fetch** (fetcher tier, encrypted archives plus Git),
- **coordination and write-back** (router, workspace bundles, Git sync),
- **specialized namespaces** for Guardian control data and Doctor telemetry,
- **peripheral services**: code search, OCI registry, CI pipelines, Bazel tooling.

The central design choice is that a file's identity is derived from its user-visible path:

```text
display path          github.com/acme/monorepo
storage ID            SHA-256(display path)                     (hex)
file metadata key     SHA-256(storage ID + ":" + file path)
shard key             storage ID + ":" + file path
blob identity         content hash (usually SHA-256; Git SHA-1 is tolerated in places)
```

The router and sharded client compute the same key from the same path, and HRW maps the key to a weighted, healthy node. A file's primary and replicas are decided by the router during ingestion; reads attempt HRW-ranked nodes, then router fallbacks.

## 2. System context

```mermaid
flowchart TB
    subgraph Users
        DEV[Developer / CI]
        BROWSER[Browser]
        DOCKER[Docker client]
    end

    subgraph Edge[Clients and protocols]
        FUSE[monofs-client<br/>go-fuse]
        KMOD[monofs kernel module]
        SESSION[monofs-session<br/>Unix-socket CLI]
        ADMIN[monofs-admin]
        UI[Router SPA]
    end

    subgraph Router[monofs-router]
        RGRPC[gRPC :9090]
        RHTTP[HTTP :8080]
        RNATIVE[native TCP<br/>--native-addr]
        RSTATE[(router state dir<br/>Guardian / workspace / sessions)]
    end

    subgraph Nodes[monofs-server x N]
        NGRPC[gRPC :9000]
        META[(Pebble metadata)]
        DIRIDX[(directory index)]
        KVS[(optional raft KVS)]
        FAIL[(failover cache)]
    end

    subgraph Fetch[monofs-fetcher x N]
        FGRPC[gRPC :9200]
        ARCH[(encrypted .pack archives)]
        GITCACHE[(Git clone cache)]
        CLOUD[(S3 / GCS)]
    end

    subgraph Aux[Auxiliary]
        SEARCH[monofs-search<br/>Zoekt]
        REG[monofs-registry<br/>OCI :5000]
        WORKER[monofs-pipeline-worker]
        CACHE[monofs-cache<br/>Bazel :9092]
        DOCTOR[(Doctor log engine)]
    end

    DEV --> FUSE
    DEV --> SESSION
    DEV --> ADMIN
    BROWSER --> UI
    DOCKER --> REG
    FUSE --> RGRPC
    KMOD --> RNATIVE
    SESSION --> FUSE
    ADMIN --> RGRPC
    UI --> RHTTP

    FUSE --> NGRPC
    RGRPC --> NGRPC
    RHTTP --> NGRPC
    RNATIVE --> NGRPC
    RGRPC --> RSTATE

    NGRPC --> META
    NGRPC --> DIRIDX
    NGRPC --> KVS
    NGRPC --> FAIL
    NGRPC --> FGRPC
    RGRPC --> FGRPC
    FGRPC --> ARCH
    FGRPC --> GITCACHE
    ARCH --> CLOUD

    RGRPC --> SEARCH
    RHTTP --> SEARCH
    RHTTP --> REG
    RGRPC --> WORKER
    RHTTP --> CACHE
    RGRPC --> DOCTOR
```

## 3. Runtime components

| Component | Binary / entry point | Default listeners | Durable state | Primary responsibility |
|---|---|---|---|---|
| Router | `cmd/monofs-router` | gRPC `:9090`, HTTP `:8080`, native TCP optional | Guardian principals/versions, workspace jobs/bundles/WAL, auto-refresh schedule, browser sessions (all local to each router) | Topology, HRW placement, ingestion orchestration, workspace sync, Guardian API, Doctor fan-out, pipeline orchestration, registry/UI proxy, access policy |
| Storage node | `cmd/monofs-server` | gRPC `:9000`, diagnostics `:9100` | Pebble DB (`--db-path`), Git cache, optional KVS data, Doctor log engine, workspace ledger | File metadata, directory index, KVS/CFG content backends, replication metadata, failover cache, predictor, forwarding proxy |
| Fetcher | `cmd/monofs-fetcher` | gRPC `:9200`, diagnostics `:9201` | Local archive cache; optional S3/GCS; Git clone cache; in-memory staged workspace bundles | Content-addressed blob archives, Git blob fetch, workspace publish/push/refresh, upstream log/tags/blame |
| FUSE client | `cmd/monofs-client` | Unix socket under overlay | Overlay session DB, local files, metadata cache, persistent client ID | Mount, read path, overlay writes, local virtual commits, session control; `--headless` serves list/read/stat/write/mkdir over the socket without FUSE |
| Session CLI | `cmd/monofs-session` | none (connects to client socket) | none | `add`, `commit`, `push`, `pull`, `branch`, `diff`, `blobs-info`, `list`, `read`, `stat`, `write`, `mkdir`, etc. |
| Search | `cmd/monofs-search` | gRPC `:9100`, diagnostics `:9101` | Zoekt index and clone cache | Index repositories from MonoFS or Git; query code; symbol extraction |
| Registry | `cmd/monofs-registry` | HTTP `:5000`, diagnostics `:5001` | MonoFS namespace `docker-registry` | OCI Distribution API; pull-through proxy; manifests/tags/blobs |
| Pipeline worker | `cmd/monofs-pipeline-worker` | optional executor HTTP port | none (task state in Guardian queue) | Execute builder/docker/deployer/bazel jobs; report results |
| Bazel cache | `cmd/monofs-cache` | HTTP `:9092` | local disk (`--dir`) | Bazel AC/CAS remote cache |
| Admin CLI | `cmd/monofs-admin` | none | none | Ingest, delete, status, rebalance, failover, drain, whitelist, index rebuild |
| Bazel CLI | `cmd/monofs-bazelctl` | none | workspace manifest/lock | Generate Bazel workspace, dependency graph, migration states |
| Load test | `cmd/monofs-loadtest` | none | temp files in mount | Filesystem load generation |
| Load generator | `cmd/monofs-loadgen` | optional metrics HTTP | none | gRPC load generator (`read`, `meta`, `ingest`, `mixed`, `cleanup`) |
| Trace dump | `cmd/monofs-trace-dump` | none | none | Query Doctor traces from router or server |
| Log compactor | `cmd/monofs-logengine-compact` | none | Doctor log directory | Offline compaction |
| Log query sidecar | `cmd/monofs-logquery` | gRPC `:9101` | reads local logengine dir | DuckDB SQL query sidecar for logs, metrics, traces, and SQL console |
| FUSE device plugin | `cmd/k8s-fuse-device-plugin` | kubelet device plugin socket | none | Advertise `/dev/fuse` as a Kubernetes resource |
| Kernel module | `monofs-kmod/` | none | none | Out-of-tree read-only filesystem speaking the native protocol; pair with overlayfs for writes |
| Native build tool | `tools/monofs-native-build` | none | output marker | Bazel genrule fallback for non-migrated repos |

### 3.1 API surface

`api/proto/` defines five gRPC services and 125 RPCs:

| Service | RPCs | Purpose |
|---|---:|---|
| `monofs.MonoFSRouter` | 57 | Topology, ingestion, Guardian, Doctor, whitelist, workspace sync, ledger, upstream reads, federated SQL |
| `monofs.MonoFS` | 41 | Filesystem metadata/data, auth, ingestion, failover, indexing, Doctor, ledger |
| `monofs.BlobFetcher` | 9 | Blob/archive fetch, prefetch, cache check, store, delete |
| `monofs.RepoSyncWorker` | 10 | Workspace bundle staging, publish/push, refresh probe, upstream reads |
| `monofs.MonoFSSearch` | 8 | Index, search, status, rebuild, delete, stats |

The protobuf contract is broad but weakly typed at the telemetry boundary: Doctor query results are opaque JSON (`results_json`, `item_json`, `items_json`), and `QueryResultItem` has two mutually exclusive representations. Authentication is **not** part of the contract; it is carried out-of-band through `authorization: Bearer`, `x-monofs-internal`, and Guardian tokens inside message fields.

## 4. Control plane: `monofs-router`

### 4.1 Startup

`cmd/monofs-router/main.go` registers Git/file ingestion backends in a process-global registry, initializes telemetry, parses roughly 95 flags, constructs `router.NewRouter`, optionally enables the ownership gate, configures search/fetcher/registry/peer credentials, registers static nodes, starts health checks and the access-policy loader, builds auth verifiers, and serves three listeners.

`router.NewRouter` does substantial work before serving:

- opens the Guardian principal and version stores;
- optionally opens the workspace job store;
- loads workspace policy;
- builds the partition grant evaluator;
- starts auto-push and one or more auto-refresh workers;
- initializes the pipeline principal, config watcher, and result watcher;
- starts the UI request goroutine and stale-client cleanup.

### 4.2 Listeners and middleware

| Listener | Server | Authentication |
|---|---|---|
| gRPC `:9090` | `grpc.NewServer`, 1 GiB max messages, telemetry stats, keepalive enforcement | Bearer authentication required by default (`MONOFS_GRPC_REQUIRE_TOKEN=true`); missing/invalid tokens are rejected. Per-method authorization only where explicitly coded. |
| HTTP `:8080` | `net/http`, no read/write/idle timeouts | Browser OIDC session or bearer middleware; public health/metrics/static paths; `/api/` requires a non-anonymous identity. |
| Native TCP `--native-addr` | `router.NativeGateway` | Shared token in `MountRequest.AuthToken` (defaults to `MONOFS_TOKEN`); startup fails if native is enabled without one. |

Router and search gRPC both default to bearer-token enforcement
(`cmd/monofs-router/main.go`, `cmd/monofs-search/main.go`). They fall back to
observe mode only when `MONOFS_GRPC_REQUIRE_TOKEN=false`; the router's
`--insecure-dev-disable-auth` flag (env `MONOFS_INSECURE_DEV_DISABLE_AUTH`) also
disables gRPC enforcement. Search refuses to start without a verifier while
enforcement is on. Storage nodes still install their access interceptor only
when an access-policy source is configured.

The HTTP chain in browser-OIDC mode is:

```text
otelhttp -> WebAuthenticator -> publicExempt -> apiIdentityCheck -> Router.ServeHTTP -> inner mux
```

In token-only mode it is:

```text
otelhttp -> publicExempt -> Authenticator.HTTPMiddleware -> Router.ServeHTTP -> inner mux
```

`Router.ServeHTTP` also supports a `/monofs/` prefix strip for sub-path deployments.

Transport security for the router, storage nodes, fetcher, search, registry, and the Go clients is resolved from the shared `STRATA_TLS_*` contract by `internal/transport` (`github.com/radryc/tlsx`). `off` is the default and keeps gRPC and HTTP plaintext; `optional` terminates TLS/mTLS on gRPC when a certificate/key exist and keeps HTTP plaintext; `required` serves TLS/mTLS on gRPC and HTTP and verifies client certificates unless `STRATA_TLS_REQUIRE_CLIENT_CERT=false`. The native gateway and the diagnostics listeners are not wrapped by this layer.

### 4.3 Routing and topology

- Nodes are `nodeState` values containing `pb.NodeInfo`, a gRPC client, status, health timestamps, and failover bookkeeping.
- Static nodes are marked active without dialing by `RegisterNodeStatic`; dynamic registration dials and probes `GetNodeInfo`.
- `StartHealthCheck` periodically dials/probes nodes, updates versions, handles recovery, and triggers repository discovery.
- `GetClusterInfo` returns the node list, weights, external addresses, cluster version, and feature flags. The same list feeds the client's HRW ring.
- `GetNodeForFile` returns a primary and fallback nodes for a file, derived from repository placement metadata.

The router has one global `sync.RWMutex` for nodes/repos/config and many narrower locks for caches and stores. Several slow operations (node registration, health checks) hold locks across network calls, and the UI snapshot path is serialized through a single goroutine.

### 4.4 Ingestion orchestration

`Router.IngestRepository` is the production write path. It validates the source and authorization, selects an ingestion backend, registers the repository on all healthy nodes, walks files, builds encrypted archives, sends them to a fetcher, shards file metadata by `storageID:path`, sends primary and replica batches, marks onboarding, updates in-memory state, and triggers rebalance/search reindex.

Subsystems and files:

| Concern | Files |
|---|---|
| Validation/normalization | `ingest.go` (`normalizeRepoID`, `goModuleVersion`, `validateGitRef`, `reservedManagedDisplayPathConflict`) |
| Authorization | `authz_ingest.go` |
| Guardian ingestion | `ingest.go`, `guardian_inject.go`, `guardian_path_mapper.go` |
| Ingestion backends | `internal/storage/git`, `internal/storage/file` |
| Archive building | `ingest.go`, `internal/storage/blob` (fetcher side) |
| Replica/batch fan-out | `ingest.go`, `internal/client` |

The detailed step sequence is in [logical-flows.md](logical-flows.md#3-ingestion).

### 4.5 Workspace write-back

The router owns the state machine for publish, source push, and refresh:

- `UploadWorkspaceBundle` / `UploadWorkspaceCommitBundle` buffer client-streamed bundles and validate them with `internal/workspacebundle`.
- `PublishWorkspace` stages the bundle on a fetcher and asks it to apply operations to the upstream branch.
- `PushWorkspaceCommits` applies local virtual commits, either squashed or preserved, with rollback on hard failure.
- `RefreshWorkspace` asks the fetcher to probe upstream heads and re-ingests repositories whose head advanced.
- `autopush.go` retries queued source-push jobs; `autorefresh.go` polls upstream refs and re-ingests.

Jobs live in `r.workspaceSyncJobs` and, when configured, in `internal/storage/workspacestore` (WAL + snapshots). The router currently **writes** jobs/bundles to that store but never rehydrates them after restart.

### 4.6 Guardian control namespace

Guardian is not a separate binary in this repository. It is a set of logical paths managed through the router:

```text
/partitions/<partition>/...       partition assets
/.queues/<principal>/...          pipeline/worker task queues
/.archive/<principal>/...         archived queue/task records
/.scans/<pusher>/...              scan requests/results
/.pipelines/...                   pipeline configs
/.registry/...                    registry/probe metadata
/.access/...                      access control-plane documents
/.display/...                     display-key mapping data
/doctor/...                       Doctor telemetry namespace
/guardian-system/...              system-managed data
```

The router maps logical Guardian paths to physical repository paths (`guardian/<partition>`, `doctor/...`, `guardian-system`), authenticates Guardian principals by token, authorizes mutations by role, writes inline files to KVS or storage nodes, and maintains a version store and change subscriptions.

Guardian principals are persisted in `guardian_principals.json` (tokens hashed with unsalted SHA-256) and can be seeded from `MONOFS_TOKEN`. Roles are `control-plane`, `cli`, `pipeline`, `pusher`, and `doctor`. Admin-initiated registrations that omit a role infer `control-plane` for unknown IDs; non-admin callers register themselves as `viewer`.

### 4.7 Doctor telemetry

Doctor is the observability namespace:

- Services export OTLP traces/metrics/logs (or direct ingest) to storage nodes or the router.
- Storage nodes use `internal/storage/logengine` to write Parquet chunks, manifests, text indexes, and series indexes, or `internal/storage/clickhouse` to write shared ClickHouse tables when `--spanengine=clickhouse`.
- The router fans out `QueryLogs`, `QueryMetrics`, `QueryTraces`, `StreamQuery*`, and `StreamMetricSeries` to nodes, merges results, and proxies ingest. In ClickHouse mode the tables are shared, so `QueryDuckDBSQL` (the Doctor SQL console) executes on one healthy node to avoid duplicate results; the separate federated `QuerySQL` path instead requires explicit partition placements and returns `Unimplemented` without them (see [8.6](#86-federated-sql)).
- `internal/storage/logquery` parses a log query language; `monofs-logquery` exposes the same data through DuckDB SQL views.
- `monofs-logengine-compact` compacts ranges offline.

### 4.8 Pipeline orchestration

The router hosts a small CI system:

- Configs are YAML objects in the Guardian KVS under `/.pipelines/`; `internal/router/pipeline` parses them. The router loads that prefix at startup and watches it for changes (`pipeline_router.go`). There is no workspace directory scan or local-file load path.
- Webhooks (GitHub/GitLab) and manual runs create `PipelineRun` values in memory.
- Jobs are expanded (including matrices), written as tasks to `/.queues/pipeline/<run>/tasks/`, and claimed by `monofs-pipeline-worker` through Guardian change subscriptions.
- Results are written to `.results/`, watched by the router, and advance the DAG.
- Commit statuses are reported back to GitHub/GitLab.

The pipeline store is split: configs/tasks/results are persistent Guardian paths, runs/job state/stats are in-memory.

### 4.9 Web UI

`internal/router/ui` is a Vue 3 + Vite + Tailwind SPA embedded into the router binary. It covers dashboard, repositories, ingest, search, fetchers, registry, pipelines, CI/CD, Bazel adoption, cluster, replication, performance, clients, dependencies, and indexer views. The UI calls the router's HTTP API directly with `fetch`; no generated API client is used.

The repository list merges ingest counts from peer routers (`--peer-routers`) with a loop-guard header and a 2-second timeout, and the HTTP ingest handler pre-authorizes the display path and returns `403` synchronously instead of logging a denial after the UI has already reported success.

### 4.10 Audit trail

`pkg/audit` provides the shared audit path. It is **off unless `AUDIT_ENABLED=true`** (`ConfigFromEnv`):

- `WALSpoolEmitter` appends JSONL records to a hash-chained WAL (default `/var/lib/audit/wal/<writer>.wal`). Each event carries the previous hash, sequence number, actor, action, resource, decision, and request/source metadata. `AUDIT_SYNC_ON_WRITE` defaults to true. Router mutations use `EmitDurable`, which is fail-closed; other emitters honor `AUDIT_MODE=strict` or `AUDIT_FAIL_CLOSED=true`.
- `ServiceEmitter` runs a background batcher. When `AUDIT_CH_URL` is set it ships batches to ClickHouse `audit.events` (database defaults to `audit`).
- The router installs `AuditUnaryInterceptor`/`AuditStreamInterceptor`, which audit mutating control-plane RPCs (delete/remove, drain/failover/unregister/whitelist/rebalance/promote, and upsert/ingest/publish/create/write/update/put/commit/push). A WAL failure returns `Unavailable: audit_unavailable`.
- On storage nodes, `internal/server.AccessControl` emits authentication and read allow/deny events through the same emitter, but logs emission errors rather than failing the read. Router reads are not duplicated (the node audits them); fetcher, registry, and search are not wired.

## 5. Metadata plane: `monofs-server`

### 5.1 Storage engine and buckets

Each node stores metadata in Pebble through `internal/metastore`. Buckets are key prefixes:

| Bucket | Key | Value |
|---|---|---|
| `metadata` | `sha256(storageID:filePath)` | JSON `storedMetadata` (path, mode, size, mtime, blob hash, repo info) |
| `repos` | `storageID` | JSON `repoInfo` |
| `pathindex` | `storageID:filePath` | metadata hash key (redundant with deterministic hash) |
| `repolookup` | `displayPath` | `storageID` |
| `repoprefixes` | intermediate display-path prefix | reference count |
| `repochidren` | `parent\0child` | reference count for namespace children |
| `schema` | `repo_namespace_index` | namespace-index version marker |
| `dirmeta` | `storageID:dirPath` | canonical directory metadata |
| `direntry` | `sha256(storageID\0dirPath)\0name` | binary directory entry |
| `ownedfiles` | `storageID:filePath` | `"1"` |
| `replicafiles` | `storageID:filePath:primary:nodeID` | replica metadata |
| `onboarding_status` | `storageID` | `"true"`/`"false"` |
| `nodecounters` | `"usage"` | `{total_files, owned_bytes}` |
| `failover` | `failedNodeID:storageID:filePath` | JSON metadata |

### 5.2 Inodes and path model

There is no persistent inode allocation table. Inodes are FNV-1a-64 hashes of paths:

- root = 1;
- repo/intermediate dir = `hashPath(fullPath)`;
- file = `hashPath(fullPath)`;
- canonical/virtual subdirectories = `hashPath(storageID + ":" + dirPath)`.

Attributes are synthetic: uid/gid 1000, `Nlink` 1 for files and 2 for dirs, ctime = atime = mtime, and synthetic directory mtimes are `time.Now()` on each call. The inconsistent hash inputs mean the same directory can have different inode numbers when observed through `ReadDir` and `Lookup`/`GetAttr`.

### 5.3 Directory index

The index has two tiers:

1. **Canonical directory metadata** (`dirmeta`) marks real directories and supports `Lookup`/`GetAttr`.
2. **Per-entry index** (`direntry`) stores one record per child, keyed by a name-ordered prefix, so `ReadDir` can stream and paginate without materializing the directory.

Both are maintained incrementally during ingest. `BuildDirectoryIndexes` is a repair tool, but it only scans `ownedfiles`; it does not rebuild canonical metadata or remove stale entries.

### 5.4 Storage backends

| Backend | Selection | Content location | Notes |
|---|---|---|---|
| Blob (default) | empty/unknown `storage_backend` | Fetcher archives | Blob hash resolved by fetcher; inline content is forwarded to fetcher for batch ingest |
| KVS | `storage_backend="kvs"` | Embedded KVS (local or raft) | Used by the `guardian-system` namespace; replicated by raft when enabled |
| CFG | `storage_backend="cfg"` | CFG version store | Interface and read/ingest code exist, but `SetCfgStore` has no production call site |

### 5.5 Replication, failover, and forwarding

- **Replication**: router sends `IngestReplicaBatch` to replica nodes. Replica metadata is stored in both `metadata` and `replicafiles`; replicas do not get directory-index entries or counters.
- **Failover**: when a node fails, the router calls `SyncMetadataFromNode` with the failed node's file list; the backup copies matching replica metadata into the `failover` bucket. Reads consult that cache on a local metadata miss.
- **Forwarding**: when `--router` is set, a node polls cluster topology, builds an HRW ring, and forwards read RPCs to the owner with `x-monofs-forwarded` as a loop marker.

### 5.6 Predictor and prefetch

`internal/server/predictor.go` maintains per-repo Markov chains, per-client sessions, directory-access counts, and heuristics. The predictor records successful reads asynchronously and can request prefetch. In practice prefetch is dead because `PredictedFile.ContentID` is never populated, so every prefetch is skipped.

### 5.7 Doctor and ledger

The node's Doctor backend wraps `internal/storage/logengine`, configured with a local mock object store (`NewMockS3Store`) even though the type is named S3. The node also exposes a workspace ledger (`AppendLedgerEntries`, `QueryLedger`) backed by an in-memory slice and a WAL in `workspacestore`.

## 6. Content plane: `monofs-fetcher`

### 6.1 Services

`monofs-fetcher` registers both `BlobFetcher` and `RepoSyncWorker` on one gRPC server. It is described in comments as stateless, but it is stateful:

- blob archives live on local disk (and optionally S3/GCS);
- Git clones are cached per process;
- staged workspace/commit bundles live in an in-memory map with a 30-minute TTL.

### 6.2 Blob backend

`internal/storage/blob/` implements a content-addressed store on top of `github.com/radryc/packager`.

By default (`--blob-layout=v2`, opt out with `--blob-layout=legacy` or `MONOFS_BLOB_LAYOUT_V2=false`), blobs are stored in 256 sharded packs with versioned manifests (`internal/storage/blob/layout/` and `v2.go`):

```text
packs/v2/sha256/<shard>/<packID>.pack
packs/v2/sha256/<shard>/<packID>.pack.idx
packs/v2/sha256/<shard>/MANIFEST.json
```

Reads resolve a digest in O(1) bounded GETs via the shard `MANIFEST.json` and `.idx` files without object-store listings, falling back to the legacy layout (`_loose/<blobHash>.pack`, `_batch/`, `archives/<storageID>/chunk-0000.pack`) on miss. An optional background compactor (`--blob-compactor`) merges small or dead-heavy packs per shard using compare-and-swap on `MANIFEST.json`. See [blob-layout-v2.md](blob-layout-v2.md) for details.

Archives are encrypted with a 32-byte key (ChaCha20-Poly1305 in the packager pipeline) and compressed. For legacy archives, a process-local `blobIndex` maps content hash to archive path and entry path and is rebuilt by scanning local `.pack` files at startup.

Cloud replication is asynchronous. Before an archive is queued for S3/GCS, the backend records it in a disk-backed upload WAL; startup replays pending entries so an archive created just before a crash is uploaded after restart (`internal/storage/blob/backend.go`). The backup scanner only checks that an object exists via HEAD; it does not compare size or checksum.

### 6.3 Git backend

Two independent Git stacks exist:

- **go-git v5** in `internal/storage/git` for blob fetching (`GitBackend`) and the alternate `GitFetchBackend`.
- **go-git v6** in `internal/git` for workspace sync, upstream reads, clone/fetch, refs, and blob cache.

`internal/gittoken` does not mint tokens. It looks up opaque PATs from `MONOFS_GIT_TOKEN*`, `MONOFS_GITHUB_TOKEN*`, and `MONOFS_GITLAB_TOKEN*`, derives a slug from owner/repo (ignoring the host), and returns HTTP BasicAuth for HTTPS URLs.

### 6.4 Workspace sync worker

The fetcher applies workspace bundles to temporary Git worktrees:

- clone/open the upstream repo;
- verify base commit if provided;
- checkout/create target branch;
- apply `upsert`, `delete`, `mkdir`, `rmdir`, `symlink`, `rename`, `chmod`;
- stage, commit with an explicitly unsigned signer;
- push with `AuthForRepo`;
- report per-repository `RepoSyncProgress`.

Publish filters sensitive paths; source push does not apply the same filter. Source push supports squash and preserve modes, with best-effort revert commits for rollback.

### 6.5 Upstream reads

`GetUpstreamLog`, `GetUpstreamTags`, and `GetUpstreamBlame` clone full history into a cache and return results. Log is capped at 200 entries; blame caps files at 1 MiB.

## 7. Client plane

### 7.1 FUSE client

`internal/fuse` is a library of go-fuse node implementations plus overlay/session/VCS machinery; the mount lifecycle is in `cmd/monofs-client`.

Key models:

- `MonoNode` is the inode; it holds a path, cached full content, mode/size, client, cache, session manager, workspace projection, and visible owner.
- `SessionManager` owns one current write session, stored under `<overlay>/sessions/<id>/` with `overlay.db` (NutsDB) and ordinary files.
- `OverlayManager` merges backend listings with overlay files, tombstones, and user root dirs.
- `CommitManager` builds local virtual commits and pushes `workspacebundle.SourceCommitBundle`.
- `SessionSocketHandler` is the JSON-over-Unix-socket control plane used by `monofs-session`. With `monofs-client --headless` it also fronts `WorkspaceFS` (list/read/stat/write/mkdir), so the same overlay and commit machinery is available without a FUSE mount.
- `WorkspaceManifest`, `RepoFilter`, and `WorkspaceGitProjection` implement the virtual monorepo and a synthetic Git repository.

### 7.2 Read path

The normal read path is:

```text
Lookup -> overlay state -> metadata cache -> ShardedClient.Lookup (2 retries)
Open   -> overlay file or ShardedClient.Read(path, 0, 0)  (whole file)
Read   -> slice of cached content
```

Backend files are always materialized in full at open, regardless of requested read size. `n.content` has no TTL, size cap, or eviction beyond inode GC.

### 7.3 Write path

Writable mounts (and `monofs-client --headless`) create a session automatically. Writes go to ordinary files under the session directory; `Flush` records a `ChangeModify`/`ChangeCreate` in NutsDB. NutsDB is opened with `SyncEnable=false`. A crash between `write(2)` and `close(2)` leaves a file on disk with no DB entry, and `RebuildFromDisk` only runs when the DB is completely empty.

`monofs-session add/commit/push` stages content snapshots, builds local virtual commits grouped by repository, advances committed entries to a hidden `ChangeBaseline` state, and pushes via the router/fetcher.

### 7.4 Native client

`monofs-kmod` is an out-of-tree, read-only filesystem that speaks a custom framed TCP protocol to the router's optional native gateway. The gateway reuses the router namespace APIs (`NativeLookup`, `NativeGetAttr`, `NativeReadDir`, `NativeRead`, `NativeStatFS`) and object IDs are the first 16 bytes of `SHA-256("monofs-native-path:" + path)`. The mount requires the shared gateway token (`--native-auth-token`, default `MONOFS_TOKEN`) when the listener is enabled; the kmod sends it as `auth_token=`.

The kernel client forces `SB_RDONLY` and requires `CAP_SYS_ADMIN` (no `FS_USERNS_MOUNT`). Writes are expected to land in an overlayfs upper on top of the read-only lower; `scripts/mount-monofs-kmod.sh --upper=DIR` sets that up. Each mount publishes `/sys/fs/monofs/<id>/{overlay,reset,stats}` so userspace can find the overlay upper and read request telemetry; the kmod does not enumerate overlay changes itself. The client validates reply request IDs/session IDs and frame sizes, bounds each read and readdir page, caches the namespace generation for the negotiated entry TTL, paginates readdir to EOF, and reconnects transparently after a gateway restart. Namespace requests carry a path in addition to the object ID so they can be rebound to a new session; the gateway accepts the path only when its deterministic object ID matches. See [`native-kmod.md`](native-kmod.md) for build, mount, protocol, and limitations.

## 8. Auxiliary planes

### 8.1 Search (`monofs-search`)

- Index jobs are queued in memory and persisted as job/repo metadata.
- Indexing reads a repository through the sharded client (or clones it when no router client is configured), filters binary and oversized files, and feeds documents to a Zoekt builder.
- Search supports Zoekt query syntax, substring queries, file patterns, and symbol extraction.
- Bearer authentication is required by default (`MONOFS_GRPC_REQUIRE_TOKEN=true`; observe mode only with `MONOFS_GRPC_REQUIRE_TOKEN=false` or `MONOFS_INSECURE_DEV_DISABLE_AUTH=true`). Read-policy filtering is applied **after** search; enforcement stays off unless `--access-enforce` is set.

### 8.2 Registry (`monofs-registry`)

- OCI Distribution HTTP API with manifests, tags, blobs, chunked uploads, pull-through proxy, stats, and repo listing.
- Data is stored in a MonoFS namespace (`docker-registry` by default): `_blobs/sha256/<hex>`, `<repo>/_tags/<tag>`, `_catalog`.
- The HTTP API has no application authentication and no HTTP timeouts; TLS is available when `STRATA_TLS_MODE=required` (optional mode keeps HTTP plaintext).
- Blobs are global by digest; uploads are in-memory sessions writing temp files; manifests are stored as blobs.
- Registry router/node gRPC clients attach the cluster token as `authorization: Bearer` plus `x-monofs-internal`, so an enforcing router still serves `/v2/`. Without it `GetClusterInfo` fails `Unauthenticated` and `docker push` surfaces an EOF.

### 8.3 Pipeline worker

- Subscribes to Guardian `/.queues/pipeline` changes, parses task events, claims tasks with `expected_version_id="absent"`, executes one of four handlers, and writes results.
- Handlers: `builder` (shell + builtins), `docker` (shell), `deployer` (shell), `bazel` (shell + BEP parsing).
- Optional executor HTTP API executes arbitrary argv with env/files/outputs. It now requires a bearer/dedicated token and bounds request size; it is still unsandboxed.

### 8.4 Doctor and telemetry

- `internal/telemetry` configures OTLP exporters, trace/metric/log providers, and a `slog` bridge.
- The default endpoint mode is insecure; `https://` schemes are stripped and not re-applied unless `insecure=false`.
- **Span engine selection.** `--spanengine` (or `MONOFS_SPANENGINE`) chooses the telemetry backend:
  - `logengine` (default) keeps logs, metrics, and traces in local Parquet chunks plus manifests/indexes; query execution prunes by time, labels, partitions, and manifests.
  - `clickhouse` writes all three signals to shared ClickHouse tables. `internal/server.HybridBackend` keeps the signal switch in one place, so the router, Doctor APIs, and SQL console do not need engine-specific code. The node exposes ClickHouse table and disk statistics to the span-engine UI; the data is shared across nodes.
- `internal/storage/logquery` implements the query language (filters, regex, pipes; unknown pipes are silently ignored).
- `cmd/monofs-logquery` is an optional DuckDB sidecar on each storage node. `monofs-server --logquery-sidecar=...` proxies telemetry read RPCs to it and keeps ingest/compaction local. The sidecar renders `logs`, `metrics`, and `traces` views over Parquet or ClickHouse and enforces partition scope. See `docs/duckdb-logquery.md`.
- **Optional telemetry encryption.** `MONOFS_TELEMETRY_ENCRYPTION=envelope` seals logengine chunk objects and sensitive ClickHouse payload columns with tenant/partition subkeys (`internal/telemetrycrypto`). `MONOFS_CLICKHOUSE_ENCRYPTION=inherit|off|read|envelope` overrides the mode for ClickHouse only: `read` stops encrypting new writes while still decrypting historical envelopes, so encryption can be turned off without stranding data. `MONOFS_TELEMETRY_ENCRYPTION_MODE=observe|enforce` controls whether legacy plaintext is accepted or rejected. The node, the DuckDB sidecar, and the offline compactor share the same key configuration.
- **Optional encrypted candidate search.** `--telemetry-search=sse` (or `MONOFS_TELEMETRY_SEARCH=sse`) enables the `github.com/radryc/sse` index. It writes `<chunk>/search.sse` beside each log chunk, using a separate base64 32-byte key from `MONOFS_TELEMETRY_SEARCH_KEY`; the tenant and ngram size come from `MONOFS_TELEMETRY_SEARCH_TENANT` and `MONOFS_TELEMETRY_SEARCH_NGRAM` (default 3). The node, `monofs-logquery`, and `monofs-logengine-compact` must use the same values. At query time the index returns candidate row IDs for positive `|=`/`|~` filters; the query engine still decrypts and applies the exact filter/regex. A missing, corrupt, or incompatible segment falls back to scanning that chunk. Index build failure does not fail ingestion. Existing chunks can be indexed with `monofs-sse-backfill --logengine-dir ... --telemetry-search=sse ...`; it is resumable, skips already-indexed chunks, and accepts `--force` and `--limit`.
- **Per-partition retention.** `--logengine-retention-policy` makes the retention pass read `storage.retentionLogs/Metrics/Traces` from the compiled access-policy quota for each chunk partition. The existing `--logengine-retention` value remains the fallback when a partition has no policy value. Fully expired chunks are deleted; mixed or partially expired chunks are rewritten with only their retained rows, and those rewritten chunks get fresh `search.sse` segments. Retention and compaction counters are exposed in `/api/span-engine` and by `monofs-logengine-compact --stats`.

### 8.5 Bazel

- `internal/bazel` generates `MODULE.bazel`, `WORKSPACE`, `.bazelrc`, `BUILD.bazel`, and `.bazelversion`.
- `deps` discovers go.mod imports, writes a lockfile, builds a dependency resolver, and detects cycles.
- `gazelle` invokes Gazelle or a simple fallback to generate BUILD files.
- `cache` is a standalone Bazel AC/CAS HTTP server (built by `make build-cache`; not wired into the Docker Compose deployment).
- `migration` tracks fallback genrules and state transitions.

### 8.6 Federated SQL

`QuerySQL` executes one restricted SELECT through the `sqlagregator` coordinator (`internal/sqlfederation`). Two routing modes exist:

- **No partition policy.** `BuildCatalog` treats every healthy node as a disjoint shard of the dataset view and `NodeBackend` executes a generated pushdown through `QueryPartial`. This path requires disjoint node shards, so it returns `Unimplemented` when telemetry reads are shared through ClickHouse.
- **Partition policy.** `Route` intersects the caller's visible partitions with the policy, resolves each shard to one placement, and the router's `BackendResolver` builds the driver. Because placements are explicit backends rather than replicas, this path stays available with shared ClickHouse.

The router registers resolvers for `monofs_local` (node shards), `omni` (CloudWatch Omni), `bigquery`, `clickhouse`, and `cloudwatch_logs_insights`. The ClickHouse resolver caches one HTTP driver per endpoint and is configured with `--clickhouse-url`, `--clickhouse-database`, `--clickhouse-user`, `--clickhouse-password`, `--clickhouse-timeout`, and `--clickhouse-max-rows` (or `MONOFS_CLICKHOUSE_*`). Dialect differences live in `sqlagregator/internal/dialect`: ClickHouse renders attribute bindings as map subscripts (`attributes['guardian.partition']`) and Logs Insights renders the time window with `FROM_UNIXTIME(...)` because `@timestamp` is a string there.

## 9. Data model and addressing

### 9.1 Paths and identifiers

| Concept | Definition | Code |
|---|---|---|
| Display path | User-visible repository path, e.g. `github.com/acme/repo` | `normalizeRepoID`, `monopath.SplitDisplayPath` |
| Storage ID | `hex(SHA-256(displayPath))` | `sharding.GenerateStorageID` |
| File key | `sha256(storageID + ":" + filePath)` | `server.makeStorageKey` |
| Shard key | `storageID:filePath` | `sharding.BuildShardKey` |
| Blob hash | Content hash; Git SHA-1 or SHA-256 depending on source | `FileMetadata.ContentHash`, fetcher |
| Workspace ID | Client-scoped workspace identifier | `workspacebundle`, `ShardedClient` |
| Guardian logical path | `/partitions/...`, `/.queues/...`, etc. | `router.guardian_path_mapper` |

`monopath.SplitDisplayPath` uses namespace-specific component counts:

- `dependency`, `guardian-system`: one component;
- `guardian`, `doctor`: two components;
- everything else: three components.

There is no tenant component, no path cleaning at the authorization boundary, and no case folding.

### 9.2 Repository metadata

A repository is registered by `storageID` and mapped from `displayPath`. It records source URL, branch, commit, file count, fetch type, storage backend, Guardian URL, and onboarding state. Registration is not uniqueness-checked: a later registration can overwrite the display-path mapping and hijack a namespace.

### 9.3 Workspace job model

`WorkspaceSyncJob` has states `QUEUED`, `RUNNING`, `SUCCEEDED`, `FAILED`, `CANCELLED`; each repository result has `UNCHANGED`, `REFRESH_REQUIRED`, `REFRESHED`, `PUBLISHED`, `ROLLED_BACK`, `CONFLICT`, `FAILED`, or `CANCELLED`. Bundles are identified by `wbundle-<UnixNano>` / `wcommit-<UnixNano>` and expire after 30 minutes.

## 10. Deployment topology

The checked-in base `docker-compose.yml` defines 19 services: 14 core services plus five DuckDB logquery sidecars.

| Service | Image target | Exposure | Notes |
|---|---|---|---|
| `fetcher-a`, `fetcher-b` | main `fetcher` | internal `:9200`/`:9201` | encryption key required; local archive by default |
| `search-index` | main `search` | internal `:9100`/`:9101` | no compose dependency on router |
| `haproxy` | external `../lb` build | host `9090`, `8080` | plain TCP/HTTP; stats not published |
| `router-a`, `router-b` | main `router` | via HAProxy | no state volume; independent local state |
| `node-a` ... `node-e` | main `server` | `127.0.0.1:9001`-`9005` | `/data` volume; `node-a` bootstraps KVS raft |
| `logquery-a` ... `logquery-e` | `Dockerfile.logquery` | internal `:9101` | read-only mount of the matching node's `/data`; serves the DuckDB sidecar |
| `client`, `client2`, `client3` | main `client` | SSH `127.0.0.1:2222`-`2224` | `cap_add: SYS_ADMIN`, `/dev/fuse`, unconfined AppArmor; no privileged flag, no SSH password auth, no passwordless sudo |
| `minio` (S3 overlay) | MinIO | host `19000`/`19001` | requires operator-supplied `MINIO_ROOT_USER`/`MINIO_ROOT_PASSWORD`; no default credentials; init job sets the bucket public-read |

The `Dockerfile` is a 19-stage multi-target build for UI, Go builders, and runtime images. `sqlagregator` is a sibling build context (`--build-context sqlagregator=<repo>`), so local dialect/SQL changes are copied into the image instead of fetched from a pinned Git ref. `Dockerfile.search` duplicates the search image with a different base and healthcheck. `Dockerfile.pipeline-worker` and `Dockerfile.guardianctl` require an external `guardian` build context that is not in this repository.

Deployment guarantees verified in the current tree:

- **[fixed]** Compose used `context: ..` while the Dockerfile expects the repository root.
- **[fixed]** Compose now passes `MONOFS_TOKEN`; it also sets `MONOFS_INSECURE_DEV_DISABLE_AUTH=true` so the local lab boots without an IdP. Outside that harness, router/search gRPC require a bearer token by default.
- **[fixed]** The fetcher entrypoint passed `monofs-fetcher` as a positional argument, so later flags (including `--config`) were ignored.
- **[fixed]** Node ports bypassed the router/HAProxy boundary; host mappings are now loopback-only.
- **[fixed]** CI built the wrong Docker target and did not build most binaries; the matrix now builds server/router/search/logquery and `make build` covers the core binaries (with separate targets for `monofs-logquery` and `monofs-server-duckdb`).
- **[fixed]** `go.sum` was deleted on release; the workflow/action are removed. KVS/CFG pins still differ between images.

## 11. Consistency, durability, and failure model

### 11.1 What is strongly consistent

- A single storage node's metadata writes are one Pebble batch under `metastore.Update` (unless `db_sync=false`, the default, which still writes but does not fsync).
- KVS mode delegates consistency to the embedded/raft KVS.
- The workspace WAL replays records in sequence order; a truncated tail is tolerated.

### 11.2 What is eventually consistent or best-effort

- Cross-node placement: no distributed transaction, no lease, no epoch, no anti-entropy.
- Replica ingestion is fire-and-forget; replica failures never fail the request.
- Blob upload is asynchronous for cloud copies; local archives are authoritative.
- Search indexing is asynchronous and has no retry/backpressure.
- Workspace jobs and bundles are not rehydrated after a router restart despite being persisted.
- Guardian version history is in-memory for content; only metadata snapshots are persisted, and machinery paths (dot-prefixed) are never persisted.
- Failover cache TTL is accepted by the metastore API but ignored; deleted files can be resurrected from it.

### 11.3 Read and write guarantees

- A read from any healthy HRW-ranked node can serve a replica; there is no read-your-writes guarantee across nodes.
- The sharded client retries ranked nodes and fallbacks; `ReadDir` queries all healthy nodes and errors rather than returning a partial listing.
- Ingestion is upsert-only: files deleted upstream remain visible until explicitly deleted.
- Partial primary batch failures still end in `COMPLETED`; only a total failure fails the RPC.
- The writable client is not atomic with Git: overlay, local commits, and remote pushes are separate steps with crash windows.

## 12. Configuration and secrets

### 12.1 Main configuration surfaces

| Binary | Main inputs |
|---|---|
| Router | ~95 flags; `MONOFS_TOKEN`, OIDC variables, access-policy URL/file/token, authz grants JSON, encryption key, peer/registry tokens, state dirs, federated SQL backend credentials (`MONOFS_CLICKHOUSE_*`, `MONOFS_BIGQUERY_*`, `MONOFS_OMNI_*`) |
| Server | node ID, address, DB/Git paths, fetcher addresses, KVS peers/raft, access policy, OIDC, internal token, log engine, span engine (`logengine`/`clickhouse`), telemetry encryption, router for forwarding |
| Fetcher | JSON config (`/etc/monofs/fetcher.json`), env, flags; encryption key; S3/GCS settings; cache limits |
| Client | router, mount (optional with `--headless`/`--no-mount`), cache, overlay, writable, virtual monorepo, token, external addresses |
| Search | port, index/cache dirs, router address, token, OIDC, authz enforce, guardian index flag |
| Registry | listen address, router address, token, data namespace, upstream mappings, credentials (parsed but unused) |
| Worker | router, guardian token, worker type, executor port |
| Pipeline | config YAML, package metadata, webhook secrets, forge tokens |

### 12.2 Secret handling

- `MONOFS_TOKEN` is reused as break-glass admin, Guardian control-plane seed, internal node/search bypass token, peer/registry token, ingest token, and default `dogfood` token.
- The fetcher encryption key is a 32-byte process value; it is also accepted from JSON config and CLI flags.
- Git tokens are static environment PATs; there is no token minting, scope, expiry, or revocation.
- Browser sessions store the raw ID token in a cookie; the persistent session store is unused.
- Registry upstream username/password flags exist but are never read.
- Telemetry encryption keys are loaded from a key file or inline JSON (`MONOFS_TELEMETRY_ENCRYPTION_KEYS_FILE` / `_KEYS_JSON`). The tenant root key never leaves the process; only per-object data keys are stored beside the ciphertext.

## 13. Cross-cutting concerns

### 13.1 Observability

- Prometheus metrics are registered in router, server, fetcher, search, registry, pipeline worker, and log engine.
- OTLP traces/metrics/logs use `internal/telemetry`; the default is insecure and the endpoint scheme is stripped.
- Doctor stores logs/metrics/traces in the log engine; the router fans queries out to nodes.
- Diagnostics HTTP servers expose `/metrics` without authentication; pprof routes are registered only when `MONOFS_DIAGNOSTICS_PPROF=true`, and are then also unauthenticated.
- `pkg/display` is a presentation-only display-key mapping library (`X-Strata-Display-Profile` / `displayProfile`); it renames canonical keys for rendering and does not change stored values, ACLs, or query execution.

### 13.2 Authentication and authorization

The detailed model is in [security-architecture.md](security-architecture.md). In brief:

- HTTP: browser OIDC (Authorization Code + PKCE) or bearer token; session cookie contains the raw ID token.
- gRPC: router and search require a bearer token by default; storage-node authentication and read enforcement are installed only when a policy source exists.
- Guardian: opaque payload/header token mapped to a persisted principal and role.
- Internal: `x-monofs-internal` shared token bypasses node/search read policy.
- Authorization: one runtime policy (`authz/policy`), plus OWNERS/CODEOWNERS governance, per-handler role checks, and an in-memory ingestion whitelist.

### 13.3 Error handling

Most handlers return plain `fmt.Errorf` errors, which become gRPC `Unknown`; only a few paths map to `PermissionDenied`, `InvalidArgument`, `NotFound`, or `FailedPrecondition`. Several control-plane RPCs return `Success:false` with a nil error, so clients cannot distinguish partial failure from success.

### 13.4 Extension points

| Extension | Mechanism |
|---|---|
| Ingestion backend | `storage.DefaultRegistry.RegisterIngestionBackend` (Git, file; S3 enum exists but no backend) |
| Fetch backend | `RegisterFetchBackend` exists but no `CreateFetchBackend`; fetcher uses its own registry |
| Storage backend | Per-repository `storage_backend` (`blob`, `kvs`, `cfg`) |
| Auth verifier | `authz.Verifier` chain (OIDC, static/break-glass, noop) |
| Policy | `access.yaml` compiled to a bundle and polled by router/nodes/search |
| Ownership | `OwnershipResolver` with `.guardian/OWNERS` and an optional CODEOWNERS provider |
| Pipeline runner | `builder`, `docker`, `deployer`, `bazel`, `lambda` runner names |
| UI | Vue pages under `internal/router/ui/src/pages`, static embed in router |
| Client | FUSE ops in `internal/fuse`; native protocol in `internal/nativeproto`; kernel module in `monofs-kmod` |
| Search | `internal/search` indexer/handlers; Zoekt builder |
| Telemetry | OTLP exporters in `internal/telemetry`; log engine backend |

## 14. Where to find what

This is a coarse map of the main areas.

| Area | Key files |
|---|---|
| Router startup/topology | `cmd/monofs-router/main.go`, `internal/router/router.go`, `ui_handler.go`, `stats.go` |
| Router authn/authz | `access_policy.go`, `authz_*.go`, `guardian_principals.go`, `whitelist.go`, `grpc_auth.go` |
| Ingestion | `internal/router/ingest.go`, `internal/storage/git/ingestion.go`, `internal/storage/file/ingestion.go` |
| Workspace write-back | `internal/router/workspace_*.go`, `internal/router/autopush.go`, `internal/router/autorefresh.go`, `internal/fetcher/workspace_*.go` |
| Guardian | `internal/router/guardian_*.go`, `pipeline_kvs.go`, `internal/router/pipeline/` |
| Storage node | `internal/server/fs.go`, `directory.go`, `direntry.go`, `server.go`, `proxy.go`, `failover.go`, `predictor.go` |
| Storage backends | `internal/storage/blob/` (including the upload WAL in `backend.go`), `internal/storage/workspacestore/`, `internal/metastore/store.go` |
| FUSE | `internal/fuse/*.go` (ops, session, overlay, commit, workspace) |
| Client | `internal/client/sharded.go`, `workspace_*.go`, `internal/fetcher/client.go` |
| Auth library | `pkg/authz/`, `pkg/authz/policy/` |
| Audit | `pkg/audit/`, `internal/router/audit_interceptor.go`, `internal/server/access.go` |
| Display mapping | `pkg/display/` |
| Search | `internal/search/` |
| Registry | `internal/registry/` |
| Git | `internal/git/`, `internal/gittoken/`, `internal/storage/git/` |
| Pipeline worker | `internal/worker/`, `internal/worker/executor/` |
| Telemetry | `internal/telemetry/`, `internal/storage/logengine/`, `internal/storage/logquery/` |
| Bazel | `internal/bazel/` |
| Kernel module | `monofs-kmod/` |
