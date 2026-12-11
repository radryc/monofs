// API response types matching Go server exactly

export interface BazelAdoptionRepo {
  display_path: string
  state: string
  build_system: string
  commit_hash: string
}

export interface BazelAdoptionData {
  ok: boolean
  total_repos: number
  active_count: number
  hermetic_count: number
  adoption_pct: number
  repos: BazelAdoptionRepo[]
  message?: string
}

export interface NodeStatus {
  id: string
  address: string
  healthy: boolean
  weight: number
  status: string
  file_count: number
  // Disk fields are flat (not nested) in the actual API response
  disk_used: number
  disk_total: number
  disk_free: number
  kvs: KVSInfo
  // backing_up is a string[] of node IDs being covered (omitted when empty)
  backing_up?: string[]
  // covered_by is set on unhealthy nodes to indicate which node covers them
  covered_by?: string
  sync_progress: number
}

export interface KVSInfo {
  enabled: boolean
  healthy: boolean
  mode: string      // 'local' | 'raft'
  role: string      // 'leader' | 'follower' | 'disabled' | ...
  leader_id: string
  leader_address: string
  term: number
  peer_count: number
  key_count: number
}

export interface StatusData {
  nodes: NodeStatus[]
  // failovers is a map of failed_node_id -> backup_node_id
  failovers: Record<string, string>
  drain_mode: { active: boolean; reason?: string; drained_at?: number; duration?: number }
  version: { version: string; commit: string; build_time: string }
  features?: FeatureInfo[]
  metrics?: Record<string, number>
}

export interface FeatureInfo {
  id: string
  name: string
  description: string
  enabled: boolean
  status: string
  enable_hint?: string
  disable_hint?: string
  help_hint?: string
}

export interface RepoRefreshState {
  last_probed_at: number
  last_probe_status: string
  last_probe_error: string
  last_change_at: number
  changes_total: number
  reingests_total: number
  next_probe_at: number
}

export interface AutoRefreshWorkerStats {
  enabled: boolean
  interval: string
  max_interval?: string
  concurrency: number
  batch_size?: number
  shard?: number
  shards?: number
  lease_held?: boolean
  lease_bypass?: boolean
  owner?: string
  router?: string
  tracked: number
  trace_limit?: number
  trace_truncated?: boolean
  scheduled?: number
  active: number
  last_scan: number
  next_scan: number
  next_probe?: number
  probes: Record<string, number>
  reingests: number
  backoffs: number
  repositories?: Array<RepoRefreshState & {
    storage_id: string
    repo_id: string
    repo_url: string
    branch: string
    commit_hash: string
  }>
}

export interface Repository {
  storage_id: string
  repo_id: string
  repo_url: string
  branch: string
  commit_hash: string
  refresh?: RepoRefreshState
  commit_time?: number        // Unix timestamp (seconds)
  commit_message?: string
  files_count: number
  total_files?: number        // Total files (in-progress only)
  ingested_at: number         // Unix timestamp (seconds)
  topology_version?: number
  rebalance_state: string
  rebalance_progress: number
  target_topology?: number
  guardian_url: string
  product_kind: string
  product_ui_url?: string
  product_ui_label?: string
  is_guardian?: boolean
  is_doctor?: boolean
  in_progress?: boolean
  stage?: string
  message?: string
}

export interface RepositoriesData {
  repositories: Repository[]
  current_topology_version: number
  auto_refresh_enabled?: boolean
  in_progress?: Repository[]
}

export interface RouterInfo {
  address: string
  name: string
  url: string
  local: boolean
  status: StatusData
  repositories: RepositoriesData
  error?: string
}

export interface RoutersData {
  routers: RouterInfo[]
  generated_at: number
}

export interface Client {
  client_id: string
  mount_point: string
  hostname: string
  writable: boolean
  version: string
  state: number  // 0=UNKNOWN 1=CONNECTED 2=STALE 3=DISCONNECTED
  connected_at: number   // Unix timestamp (seconds)
  last_heartbeat: number // Unix timestamp (seconds)
  operations_count: number
  bytes_read: number
  errors_count: number
}

export interface ListClientsResponse {
  clients: Client[]
}

export interface GuardianClient {
  client_id: string
  base_url: string
  last_heartbeat: number  // Unix timestamp (seconds)
  connected_sec: number
  state: string
  router: string
}

export interface ListGuardianClientsResponse {
  guardian_clients: GuardianClient[]
  count: number
}

export interface WhitelistEntry {
  client_id: string
  label: string
  added_at: number  // Unix timestamp (seconds)
}

export interface WhitelistData {
  enabled: boolean
  clients: WhitelistEntry[]
}

// FetcherClusterStats matches fetcher.ClusterStats from Go
export interface FetcherClusterStats {
  total_fetchers: number
  healthy_fetchers: number
  total_requests: number
  total_cache_hits: number
  total_cache_misses: number
  aggregated_hit_rate: number
  total_cache_size_bytes: number
  total_cache_entries: number
  total_active_fetches: number
  total_queued_prefetch: number
  total_bytes_fetched: number
  total_bytes_served: number
  total_blobs: number
  client_affinity_hits: number
  client_affinity_misses: number
  client_total_requests: number
  sync_worker: SyncWorkerStatsInfo
  fetchers: FetcherInstanceStats[]
  blob_stats?: Record<string, BlobBackendSum>
  storage_blobs?: Record<string, BlobBackendSum>
  cloud_objects_stored: number
  cloud_objects_retrieved: number
}

// FetcherInstanceStats matches fetcher.FetcherStats from Go
export interface FetcherInstanceStats {
  address: string
  fetcher_id: string
  healthy: boolean
  uptime_seconds: number
  total_requests: number
  cache_hits: number
  cache_misses: number
  cache_hit_rate: number
  cache_size_bytes: number
  cache_entries: number
  active_fetches: number
  queued_prefetches: number
  bytes_fetched: number
  bytes_served: number
  sync_worker: SyncWorkerStatsInfo
  source_stats?: Record<string, SourceStatsInfo>
  error_count: number
  last_error?: string
  storage_healthy: boolean
  storage_error?: string
}

export interface BlobObservability {
  wal_path: string
  wal_pending: number
  wal_recorded_total: number
  wal_replayed_total: number
  wal_upload_failures_total: number
  cloud_index_loaded: boolean
  cloud_index_prefixes: number
  cloud_index_entries: number
  cloud_index_loads_total: number
  cloud_lookup_hits: number
  cloud_lookup_misses: number
  cloud_lookup_errors: number
  cloud_downloads_total: number
  cloud_download_bytes: number
  archive_deletes_total: number
  cache_invalidations_total: number
  layout: string
  direct_lookup_hits: number
  direct_lookup_misses: number
  v2_manifests: number
  v2_packs: number
  batch_pending_bytes: number
  batch_open_shards: number
  compactor_runs_total: number
  compactor_shards_total: number
  compactor_plans_total: number
  compactor_packs_retired_total: number
  compactor_packs_deleted_total: number
  compactor_bytes_rewritten_total: number
  compactor_last_run_unix: number
  compactor_last_error?: string
}

export interface FetcherObservabilityEntry {
  address: string
  healthy: boolean
  error?: string
  fetcher_id?: string
  blob?: BlobObservability
}

export interface FetcherObservabilityTotals {
  wal_pending: number
  wal_recorded_total: number
  wal_replayed_total: number
  wal_upload_failures_total: number
  cloud_index_entries: number
  cloud_index_loads_total: number
  cloud_lookup_hits: number
  cloud_lookup_misses: number
  cloud_lookup_errors: number
  cloud_downloads_total: number
  cloud_download_bytes: number
  archive_deletes_total: number
  cache_invalidations_total: number
  direct_lookup_hits: number
  direct_lookup_misses: number
  v2_manifests: number
  v2_packs: number
  batch_pending_bytes: number
  batch_open_shards: number
  compactor_runs_total: number
  compactor_shards_total: number
  compactor_plans_total: number
  compactor_packs_retired_total: number
  compactor_packs_deleted_total: number
  compactor_bytes_rewritten_total: number
  compactor_last_run_unix: number
  compactor_last_error?: string
}

export interface FetcherObservabilityResponse {
  fetchers: FetcherObservabilityEntry[]
  totals: FetcherObservabilityTotals
  healthy: boolean
  generated_at: number
}

export interface SyncWorkerStatsInfo {
  total_jobs: number
  active_jobs: number
  completed_jobs: number
  failed_jobs: number
  refresh_probes: number
  refresh_probe_failures: number
  git_cache_entries: number
  publish_jobs: number
  published_repositories: number
  staged_bundles: number
  staged_bundle_bytes: number
  worktree_bytes: number
  bundle_stage_failures: number
}

export interface BlobBackendSum {
  blob_count: number
  blob_bytes: number
}

export interface WorkspaceSyncSummary {
  repositories_total: number
  repositories_succeeded: number
  repositories_conflicted: number
  repositories_failed: number
  repositories_refreshed: number
  repositories_published: number
}

export interface WorkspaceSyncRepositoryResult {
  storage_id: string
  display_path: string
  repo_url: string
  branch: string
  base_commit: string
  remote_commit: string
  status: number
  message: string
  conflict_reason: string
  target_branch: string
  pushed_commit: string
}

export interface WorkspaceSyncJob {
  job_id: string
  workspace_id: string
  action: number
  state: number
  requested_by_client_id: string
  created_at_unix: number
  started_at_unix: number
  finished_at_unix: number
  summary?: WorkspaceSyncSummary
  repositories: WorkspaceSyncRepositoryResult[]
  error_message: string
  allow_fast_forward_only: boolean
  reject_if_local_changes: boolean
  bundle_id: string
  logical_commit_message: string
}

export interface WorkspaceSyncJobsResponse {
  jobs: WorkspaceSyncJob[]
}

export interface SourceStatsInfo {
  requests: number
  errors: number
  bytes_fetched: number
  avg_latency_ms: number
  cached_items: number
  cache_bytes: number
  objects_stored: number
  objects_retrieved: number
}

export interface StorageObject {
  key: string
  size: number
  last_modified: number
  storage_type: string
  bucket?: string
}

export interface FetcherStorageObjectEntry {
  address: string
  healthy: boolean
  error?: string
  objects: StorageObject[]
  objects_count: number
}

export interface FetcherStorageObjectsResponse {
  fetchers: FetcherStorageObjectEntry[]
  total_objects: number
  healthy: boolean
  generated_at: number
}

// Keep FetcherStats as alias for backwards compatibility
export type FetcherStats = FetcherClusterStats

export interface FetcherKeyStatus {
  fetchers: {
    address: string
    healthy: boolean
    state: string
    key_source?: string
    current_fingerprint?: string
    accepted_fingerprint?: string
    error?: string
    can_confirm: boolean
  }[]
  pending_count: number
  healthy_count: number
  total_count: number
  all_good: boolean
  generated_at: number
}

export interface LogEngineData {
  span_engine?: 'native' | 'logengine' | 'clickhouse'
  clickhouse?: ClickHouseStats | null
  enabled: boolean
  log_chunks: number
  metric_chunks: number
  trace_chunks: number
  log_buckets?: number
  metric_buckets?: number
  trace_buckets?: number
  log_compacted_buckets?: number
  metric_compacted_buckets?: number
  trace_compacted_buckets?: number
  stored_buckets?: number
  compacted_buckets?: number
  duckdb_nodes?: number
  duckdb_queries?: number
  duckdb_errors?: number
  duckdb_fallbacks?: number
  compaction_runs?: number
  compaction_input_chunks?: number
  compaction_output_chunks?: number
  compaction_deleted_chunks?: number
  compaction_records?: number
  retention_runs?: number
  retention_deleted_chunks?: number
  retention_rewritten_chunks?: number
  retention_dropped_rows?: number
  nodes: LogEngineNode[]
}

export interface ClickHouseStats {
  enabled: boolean
  healthy: boolean
  version?: string
  url?: string
  database?: string
  tenant?: string
  disk_total_bytes: number
  disk_free_bytes: number
  disk_used_bytes: number
  total_bytes: number
  total_rows: number
  parts: number
  spans_bytes: number
  spans_rows: number
  logs_bytes: number
  logs_rows: number
  metrics_bytes: number
  metrics_rows: number
  retention_seconds: number
  error?: string
  measured_unix_nano: number
  reporting_node?: string
}

export interface LogEngineNode {
  node_id: string
  address: string
  enabled: boolean
  log_chunks: number
  metric_chunks: number
  trace_chunks: number
  log_buckets?: number
  metric_buckets?: number
  trace_buckets?: number
  log_compacted_buckets?: number
  metric_compacted_buckets?: number
  trace_compacted_buckets?: number
  duckdb_enabled?: boolean
  duckdb_memory_limit?: string
  duckdb_threads?: number
  duckdb_queries?: number
  duckdb_errors?: number
  duckdb_fallbacks?: number
  duckdb_temp_dir?: string
  compaction_runs?: number
  compaction_input_chunks?: number
  compaction_output_chunks?: number
  compaction_deleted_chunks?: number
  compaction_records?: number
  compaction_running?: boolean
  compaction_target_bytes?: number
  last_compaction_unix_nano?: number
  retention_runs?: number
  retention_deleted_chunks?: number
  retention_rewritten_chunks?: number
  retention_dropped_rows?: number
  last_retention_unix_nano?: number
  last_retention_deleted_chunks?: number
  last_retention_rewritten_chunks?: number
  last_retention_dropped_rows?: number
}

// DependenciesData matches router.DependenciesData from Go
export interface DependenciesData {
  total_files: number
  ecosystems: number
  nodes_with_data: number
  ingested_at: number   // Unix timestamp (seconds)
  tools: DepsToolSummary[]
  nodes: DepsNodeInfo[]
}

export interface DepsToolSummary {
  tool: string    // e.g. 'go', 'npm', 'pip', 'cargo'
  files: number
}

export interface DepsNodeInfo {
  node_id: string
  files: number
}

export interface PredictorStats {
  nodes: PredictorNode[]
  total_predictions: number
  total_prefetches: number
  total_hits: number
  total_misses: number
  cluster_hit_rate: number
  enabled_nodes: number
  total_nodes: number
  total_chains: number
  total_dir_maps: number
}

export interface PredictorNode {
  node_id: string
  address: string
  enabled: boolean
  markov_chains: number
  directory_maps: number
  predictions: number
  prefetches: number
  prefetch_hits: number
  prefetch_misses: number
  hit_rate: number
  error?: string
}

export type PprofProfile = 'cpu' | 'heap' | 'goroutine' | 'allocs' | 'mutex' | 'block' | 'threadcreate' | 'trace'

export interface PprofCollectRequest {
  profiles: PprofProfile[]
  cpu_duration_seconds: number
}

export interface SearchIndex {
  storage_id: string
  display_path: string
  status: number  // IndexStatus enum: 0=UNKNOWN 1=PENDING 2=INDEXING 3=READY 4=ERROR
  files_count: number
  index_size_bytes: number
  last_indexed: string
  error_message: string
  progress: number
}

export interface SearchIndexesResponse {
  indexes: SearchIndex[]
}

export interface SearchStatsData {
  total_indexes: number
  total_files_indexed: number
  total_index_size_bytes: number
  searches_total: number
  avg_search_duration_ms: number
  queue_length: number
  active_jobs: number
  jobs_queued: number
  jobs_completed: number
  jobs_failed: number
  jobs_rejected?: number
  uptime: string
}

export interface SearchNode {
  address: string
  indexes: number
  files: number
  searches: number
}

export interface SearchResult {
  repo_id: string
  repo_url: string
  file: string
  line: number
  column: number
  content: string
  score: number
}

export interface SearchResponse {
  results: SearchResult[]
  total: number
  duration_ms: number
}

export interface FileContentRequest {
  storage_id: string
  file_path: string
}

export interface FileContentResponse {
  content: string
  language: string
}

export interface GuardianPartition {
  name: string
  files: number
  size: number
  created_at: string
}

export interface GuardianPartitionsResponse {
  partitions: GuardianPartition[]
}

export interface IngestRequest {
  source: string
  ref?: string
  source_id?: string
  ingestion_type?: string
  fetch_type?: string
  replicate_data?: boolean
}

export interface IngestResponse {
  success: boolean
  message: string
  status?: string
  display_path?: string
  file_count?: number
}

export interface RebalanceResponse {
  success: boolean
  message: string
}

export interface RebuildResponse {
  success: boolean
  message: string
}

export interface ToggleWhitelistRequest {
  enabled: boolean
}

export interface AddWhitelistRequest {
  client_id: string
}

export interface RegistryStats {
  pulls: number
  pushes: number
  cache_hits: number
  cache_misses: number
  bytes_served: number
  bytes_fetched: number
  bytes_stored: number
  blob_count: number
}

export interface RegistryRepoTag {
  name: string
  digest: string
}

export interface RegistryRepoSummary {
  name: string
  updated_at: number
}

export interface RegistryReposResponse {
  repositories: string[]
  items: RegistryRepoSummary[]
  total: number
  limit: number
  offset: number
  has_more: boolean
  next_offset: number
}

export interface RegistryRepoDetail {
  name: string
  tags: RegistryRepoTag[]
}

export interface PipelineSummary {
  name: string
  source_dir?: string
  last_run_state: string
  last_run_id?: string
  run_count: number
}

export interface PipelineListResponse {
  pipelines: PipelineSummary[]
}

export interface WorkerSummary {
  id: string
  type: string
  status: string
  started_at?: string
  last_seen: string
}

export interface WorkersResponse {
  workers: WorkerSummary[]
}

export interface PipelineRunData {
  run_id: string
  pipeline_name: string
  state: string
  trigger: string
  commit_sha: string
  branch: string
  tag?: string
  pr_number?: number
  created_at: string
  started_at?: string
  finished_at?: string
  jobs: JobStatusData[]
  affected?: string[]
}

export interface JobStatusData {
  job_name: string
  state: string
  needs?: string[]
  worker_id?: string
  retries: number
  max_retries: number
  error?: string
  exit_code?: number
  started_at?: string
  finished_at?: string
  duration_ms?: number
}

export interface PipelineRunsResponse {
  runs: PipelineRunData[]
}

export interface PipelineStatsData {
  total_runs: number
  succeeded_runs: number
  failed_runs: number
  success_rate: number
  avg_duration_ms: number
  p50_duration_ms: number
  p95_duration_ms: number
}
