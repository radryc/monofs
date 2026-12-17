// Package router provides the MonoFSRouter service for cluster topology management.
package router

import (
	"bufio"
	"bytes"
	"container/heap"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/commitstore"
	"github.com/radryc/monofs/internal/fetcher"
	"github.com/radryc/monofs/internal/packer"
	"github.com/radryc/monofs/internal/pqcrypto"
	"github.com/radryc/monofs/internal/router/guardian"
	"github.com/radryc/monofs/internal/router/mergerequest"
	"github.com/radryc/monofs/internal/router/pipeline"
	"github.com/radryc/monofs/internal/router/workspacepolicy"
	"github.com/radryc/monofs/internal/sequencer"
	"github.com/radryc/monofs/internal/sharding"
	"github.com/radryc/monofs/internal/sqlfederation"
	"github.com/radryc/monofs/internal/storage/workspacestore"
	"github.com/radryc/monofs/internal/telemetry"
	"github.com/radryc/monofs/internal/transport"
	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/monofs/pkg/authz/policy"
	"github.com/radryc/monofs/pkg/grpcx"
	"github.com/radryc/monofs/pkg/repowatch"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// RouterConfig holds configuration for the Router service.
type RouterConfig struct {
	ClusterID           string
	RouterName          string
	HealthCheckInterval time.Duration
	UnhealthyThreshold  time.Duration
	// HealthProbeTimeout bounds a single node GetNodeInfo probe. A loaded node
	// can take longer than a few hundred milliseconds to answer; too tight a
	// timeout marks healthy nodes unhealthy and fails routing.
	HealthProbeTimeout  time.Duration
	PeerRouters         []RouterPeer
	FetcherAddresses    []string          // Fetcher cluster addresses for monitoring
	FetcherDiagnostics  []string          // Optional explicit diagnostics addresses for fetchers
	SearchDiagnostics   string            // Optional explicit diagnostics address for search
	ServerDiagnostics   map[string]string // Optional explicit diagnostics addresses for servers: nodeID -> addr
	RegistryDiagnostics string            // Optional explicit diagnostics address for registry
	EncryptionKey       []byte            // 32-byte ChaCha20-Poly1305 key for packager archives
	// PQVerifier verifies hybrid Ed25519 + ML-DSA-65 source-commit signatures.
	// When nil, signatures are not verified (migration mode).
	PQVerifier *pqcrypto.Verifier
	// PQRequireCommitSignature rejects unsigned source pushes. Enable after
	// every client has a signing key configured.
	PQRequireCommitSignature bool
	// SequencerEnabled starts the commit sequencer for source pushes. It
	// assigns durable generations and enforces OCC conflict detection.
	SequencerEnabled bool
	// SequencerStateDir is the Pebble directory for durable heads/commits.
	SequencerStateDir string
	// SequencerApplyNamespace materializes coalesced deltas onto server nodes
	// via IngestFileBatch/DeleteFile. When false, the sequencer still assigns
	// generations but does not advance a materialized namespace.
	SequencerApplyNamespace bool
	// SequencerMaxTrackedPaths bounds the per-(repo, branch) OCC index.
	SequencerMaxTrackedPaths int
	// SequencerMaxTrackedPathsTotal is the process-wide soft memory budget.
	SequencerMaxTrackedPathsTotal int64
	// SequencerGroupCommitLinger is the group-commit window.
	SequencerGroupCommitLinger time.Duration
	GuardianStateDir           string // Optional directory for persistent Guardian router state
	WorkspaceStateDir          string // Optional directory for persistent workspace job state (Phase 1)

	// Guardian version store backend.
	//   local: router-local Pebble store (default, single-router)
	//   kvs:   KVS-backed authoritative store for asset paths (multicluster)
	GuardianVersionBackend         string
	GuardianVersionBackendFallback string // error (default) or local

	// Guardian coordinator lease (cross-router mutation serialization).
	// auto|required|off. Defaults to required when the version backend is kvs.
	GuardianCoordinatorLease     string
	GuardianCoordinatorLeaseName string
	GuardianCoordinatorLeaseNS   string
	// GuardianAllowMultiWriter bypasses the coordinator lease for development.
	GuardianAllowMultiWriter bool

	// Source push behavior
	SourcePushMode string // "squash" (default) or "preserve"

	// Policy gate (Phase 3)
	PolicyGateEnabled bool
	PolicyConfigPath  string
	// RequireSQLPolicy makes the SQL RPCs fail closed: they need a loaded
	// access policy even when read enforcement is in observe mode. Disable
	// only for development clusters.
	RequireSQLPolicy bool

	// Auto-push (Phase 3)
	AutoPushEnabled  bool
	AutoPushInterval time.Duration

	// Auto-refresh (Phase 5): polling re-ingestion of advanced upstreams.
	AutoRefreshEnabled     bool
	AutoRefreshInterval    time.Duration
	AutoRefreshMaxInterval time.Duration
	AutoRefreshConcurrency int
	AutoRefreshBatchSize   int
	AutoRefreshShards      int
	AutoRefreshShard       int
	AutoRefreshStateDir    string
	AutoRefreshLease       bool
	AutoRefreshLeaseName   string
	AutoRefreshLeaseNS     string
	AutoRefreshOwner       string // only this router name runs the worker; empty = all

	// AllowLocalIngest permits ingestion from router-local filesystem paths
	// and multipart uploads (ingestion_type=file). Multipart uploads are
	// confined to router-managed temp dirs. Direct filesystem path ingestion
	// additionally requires LocalIngestRoot to be configured and the caller to
	// be an administrator.
	AllowLocalIngest bool

	// LocalIngestRoot restricts direct router-local filesystem path ingestion
	// to directories beneath this root (comma-separated roots are supported).
	// Empty disables arbitrary filesystem path ingestion while keeping
	// multipart uploads working.
	LocalIngestRoot string

	// GitSourceAllowlist lists hosts, host:port values, wildcards, IPs, or
	// CIDRs explicitly permitted as outbound Git ingestion sources, including
	// internal/loopback destinations. Internal destinations remain blocked by
	// default.
	GitSourceAllowlist []string

	// AdminGroups lists OIDC group names that confer MonoFS administrator
	// rights (control-plane mutations and access to all repositories).
	AdminGroups []string

	// OIDCEnabled records whether OIDC login/authentication is configured.
	// When true, authenticated non-admin callers are denied control-plane
	// endpoints and repositories unless an access policy grants access.
	OIDCEnabled bool

	// Replication and failover configuration
	ReplicationFactor         int           // Number of copies (primary + backups), default: 2
	GuardianReplicationFactor int           // HRW replica count for non-KVS Guardian partitions (0 = all healthy nodes)
	RebalanceDelay            time.Duration // Wait before triggering permanent rebalance after failure, default: 10m
	GracefulFailoverDelay     time.Duration // Wait for planned restarts/upgrades, default: 60s
	GuardianIngestTimeout     time.Duration // Timeout for guardian batch ingestion to nodes, default: 5m

	// SearchIndexGuardian indexes Guardian-managed partitions in the search
	// service. Default false: they have no clonable upstream git remote, so
	// indexing would fall back to a failing git clone.
	SearchIndexGuardian bool

	// Ownership gate (Phase 3 VCS governance): subtree-ownership review
	// gate. When enabled, direct pushes into subtrees the principal does
	// not own are rejected, requiring a non-direct (PR) strategy. Defaults
	// off so existing deployments are unchanged.
	OwnershipGateEnabled bool

	// Access policy (repo-managed ACL): when AccessPolicyURL or
	// AccessPolicyFile is set, the router loads a compiled access policy and
	// filters UI/API reads for partitions and MonoFS display paths. Enforcement
	// is opt-in via AccessEnforce (default observe-only).
	AccessPolicyURL        string
	AccessPolicyFile       string
	AccessPolicyToken      string
	AccessPolicyInterval   time.Duration
	AccessEnforce          bool
	AccessPolicyServeToken string

	// InternalToken is presented on router -> node calls so storage nodes can
	// treat control-plane traffic as internal when read enforcement is on.
	InternalToken string

	// SearchToken is presented as a bearer token on router -> search calls
	// (re-indexing, deletion, UI search). Search requires authentication by
	// default; an empty token means no credential is attached and calls fail
	// closed on an enforcing search service.
	SearchToken string

	// Telemetry query fan-out limits. The router fans log/metric/trace queries
	// out to every healthy node; these bounds stop one slow or wedged node from
	// stalling the whole query while still returning results from the rest.
	QueryNodeStartTimeout   time.Duration // Max time to wait for any node to start returning records.
	QueryNodeStragglerGrace time.Duration // Extra time allowed for the remaining nodes after the first node responds.
	QueryNodeIdleTimeout    time.Duration // Max gap between records from a node once it has started.

	// SpanEngine selects how trace reads are routed. "logengine" fans out to
	// every node because trace chunks are shard-local. "clickhouse" reads from
	// one node because all nodes share the same ClickHouse table.
	SpanEngine string

	// Transport carries the resolved STRATA_TLS_* contract used for every
	// dial the router makes to nodes, fetchers, search, and peer services.
	// The zero value is plaintext.
	Transport transport.Config
}

// RouterPeer identifies another router instance to aggregate UI data from.
type RouterPeer struct {
	Name string
	URL  string
}

// defaultQueryNodeStragglerGrace is how long the router keeps waiting for the
// remaining replicas after the first one starts returning telemetry records.
// Telemetry chunks are only partly shared between nodes, so cutting stragglers
// off too early drops records. Node query starts have been measured at
// 0.2-1.2s under load, so 1s was too tight; 3s still bounds tail latency well
// below the idle timeout and typical caller deadlines.
const defaultQueryNodeStragglerGrace = 3 * time.Second

// DefaultRouterConfig returns default router configuration.
func DefaultRouterConfig() RouterConfig {
	return RouterConfig{
		ClusterID:                      "monofs-cluster",
		HealthCheckInterval:            5 * time.Second,  // Check every 5 seconds (reduced frequency to avoid lock contention)
		UnhealthyThreshold:             15 * time.Second, // Mark unhealthy after 15 seconds (3 missed checks)
		HealthProbeTimeout:             2 * time.Second,  // Allow headroom for a busy (not dead) node to answer
		PeerRouters:                    nil,
		GuardianStateDir:               "",
		GuardianVersionBackend:         "local",
		GuardianVersionBackendFallback: "error",
		ReplicationFactor:              2,                // Primary + 1 backup (protects against 1 node failure)
		RebalanceDelay:                 10 * time.Minute, // Wait 10 minutes before permanent rebalancing
		GracefulFailoverDelay:          60 * time.Second, // 60 seconds for planned restarts
		GuardianIngestTimeout:          5 * time.Minute,  // 5 minutes for large guardian file batches
		AllowLocalIngest:               true,             // Local filesystem ingestion is on unless explicitly disabled
		LocalIngestRoot:                "",               // Direct path ingestion disabled until a root is configured
		AutoRefreshInterval:            1 * time.Minute,
		AutoRefreshMaxInterval:         1 * time.Hour,
		AutoRefreshConcurrency:         4,
		AutoRefreshBatchSize:           32,
		AutoRefreshShards:              1,
		AutoRefreshStateDir:            ".monofs-repowatch",
		AutoRefreshLeaseName:           "monofs-repowatch",
		QueryNodeStartTimeout:          30 * time.Second,
		QueryNodeStragglerGrace:        defaultQueryNodeStragglerGrace,
		QueryNodeIdleTimeout:           10 * time.Second,
		SpanEngine:                     "logengine",
		RequireSQLPolicy:               true,
	}
}

// Router implements the MonoFSRouter gRPC service.
// It manages cluster topology and node health.
type Router struct {
	pb.UnimplementedMonoFSRouterServer

	mu                   sync.RWMutex
	nodes                map[string]*nodeState
	ingestedRepos        map[string]*ingestedRepo        // repoID -> repo info
	inProgressIngestions map[string]*inProgressIngestion // storageID -> ingestion progress
	version              atomic.Int64
	namespaceGeneration  atomic.Uint64
	config               RouterConfig
	stopHealth           chan struct{}
	logger               *slog.Logger

	// Version information
	buildVersion string
	buildCommit  string
	buildTime    string

	// Failover tracking
	failoverMap        sync.Map               // failedNodeID -> backupNodeID
	nodeFileIndex      sync.Map               // nodeID -> map[path]bool
	failoverTimers     map[string]*time.Timer // failedNodeID -> rebalance timer (cancelled if node returns)
	failoverTimersMu   sync.Mutex
	failoverStartTimes map[string]time.Time // failedNodeID -> when failure was detected

	// UI communication channels (prevents UI from blocking router operations)
	uiRequests chan UIRequest
	stopUI     chan struct{}

	// UI caches
	repoCacheMu sync.RWMutex
	repoCache   *RepositoriesData
	repoCacheAt time.Time

	guardianPartitionsMu      sync.RWMutex
	guardianPartitionsCache   *guardianPartitionSnapshot
	guardianPartitionsAt      time.Time
	guardianPartitionsGen     uint64
	guardianPartitionsSeq     atomic.Uint64
	guardianPartitionsHistory map[uint64]*guardianPartitionSnapshot
	guardianPartitionsOrder   []uint64
	guardianPartitionsGroup   singleflight.Group

	statusCacheMu sync.RWMutex
	statusCache   *StatusData
	statusCacheAt time.Time

	routersCacheMu sync.RWMutex
	routersCache   *RoutersData
	routersCacheAt time.Time

	// Commit sequencer (optional, enabled by SequencerEnabled).
	sequencer      *sequencer.Sequencer
	packer         *packer.Packer
	sequencerStore *commitstore.Store
	sequencerClose sync.Once

	// Search service integration
	searchMu     sync.RWMutex
	searchClient pb.MonoFSSearchClient
	searchConn   *grpc.ClientConn
	searchAddr   string
	// searchTokenValue is the bearer credential attached to router -> search
	// RPCs. Stored atomically so dial/interceptor paths never take r.mu.
	searchTokenValue atomic.Value

	// Search re-index debounce (guardian partitions)
	searchReindexDebounceMu sync.Mutex
	searchReindexDebounce   map[string]*time.Timer

	// Ingestion whitelist (replicated through the shared KVS when available)
	whitelist         *whitelistStore
	whitelistSyncMu   sync.Mutex
	whitelistSyncedAt time.Time

	// Fetcher cluster integration (for monitoring)
	fetcherMu           sync.RWMutex
	fetcherClient       *fetcher.Client
	fetcherRetryStop    chan struct{}
	fetcherRetryRunning bool

	// Workspace sync jobs
	workspaceSyncMu   sync.RWMutex
	workspaceSyncJobs map[string]*workspaceSyncJobEntry
	workspaceBundleMu sync.RWMutex
	workspaceBundles  map[string]*stagedWorkspaceBundle

	// Phase 1: Persistent workspace job store (nil when WorkspaceStateDir is empty)
	workspaceJobStore *workspacestore.Store

	// Phase 3: Policy evaluation
	policyCfg   *workspacepolicy.PolicyConfig
	policyCfgMu sync.RWMutex

	// Phase 3: Auto-push worker (nil when disabled)
	autoPushWorker *autoPushWorker

	// Phase 5: Auto-refresh worker (nil when disabled)
	autoRefreshWorker  *autoRefreshWorker
	autoRefreshWorkers []*autoRefreshWorker

	// Auto-refresh re-ingest dedup (shared by poll + webhook paths)
	reingestDedupMu sync.Mutex
	reingestSeen    map[string]time.Time

	// Connected FUSE clients
	clients     map[string]*clientState // clientID -> state
	clientsMu   sync.RWMutex
	stopClients chan struct{}
	closeOnce   sync.Once
	startOnce   sync.Once

	// Guardian clients (guardian-* prefixed clients with special config)
	guardianClients   map[string]*guardianClientState // clientID -> guardian state
	guardianClientsMu sync.RWMutex

	// Guardian persistence
	guardianPrincipals          *guardianPrincipalStore
	guardianVersions            *guardian.Store
	guardianVersionKVS          *kvsGuardianVersionBackend
	guardianRegisteredNodeRepos sync.Map // "nodeID|addr|storageID|displayPath|repoURL" -> bool
	// guardianMutationLocks are striped locks that serialize the
	// check -> node apply -> version commit critical section for a display
	// path. Cross-router serialization is provided by the coordinator lease
	// and the KVS-backed version store.
	guardianMutationLocks [guardianMutationLockStripes]sync.Mutex

	guardianLeaseMode        string
	guardianLeaseCancel      context.CancelFunc
	guardianLeader           atomic.Bool
	guardianLeaseActive      atomic.Bool
	guardianLeaseUnavailable atomic.Bool

	// Guardian change subscriptions
	guardianChangeSubs   map[uint64]*guardianChangeSubscriber
	guardianChangeSubsMu sync.RWMutex
	guardianChangeSeq    atomic.Uint64

	guardianLogicalChangeSubs   map[uint64]*guardianLogicalChangeSubscriber
	guardianLogicalChangeSubsMu sync.RWMutex
	guardianLogicalChangeSeq    atomic.Uint64

	// Drain mode for planned maintenance
	drainMode   atomic.Bool
	drainedAt   time.Time
	drainReason string
	drainMu     sync.RWMutex

	// Topology snapshots for rebalancing (version -> node list)
	topologySnapshots   map[int64][]sharding.Node
	topologySnapshotsMu sync.RWMutex

	// Directory index rebuild tracking (nodeID -> set of storageIDs)
	pendingIndexRebuilds   map[string]map[string]bool
	pendingIndexRebuildsMu sync.Mutex

	// Registry integration
	registryAddr      string
	registryAuthToken string
	peerRouterToken   string

	// Authz (partition-level authorization)
	ownershipResolver ownershipChecker
	authzEnforceRead  bool
	breakGlassAdmins  map[string]bool
	serviceIdentity   authz.Identity

	// internalTokenValue is presented on router -> node calls (policy bypass).
	// Stored atomically because dial paths run while r.mu is write-locked.
	internalTokenValue atomic.Value

	// Access policy (repo-managed ACL) for UI/API read filtering.
	accessPolicyMu sync.RWMutex
	accessPolicy   *accessPolicyState

	placementMu       sync.RWMutex
	placementResolver sqlfederation.BackendResolver

	// Ownership gate (Phase 3 VCS governance)
	ownershipResolverFull *authz.OwnershipResolver // concrete resolver (OwnersOf, Governed)
	mergeRequests         *mergerequest.Store      // native merge-request proposals

	// Pipeline orchestration
	pipelineOrchestrator   *pipeline.Orchestrator
	pipelineWebhookHandler *pipeline.WebhookHandler
	pipelineTaskQueue      *pipeline.TaskQueue
}

var fetcherReconnectInterval = 5 * time.Second

// clientState tracks a connected FUSE client with performance metrics.
type clientState struct {
	info            *pb.ClientInfo
	lastHeartbeat   time.Time
	operationsCount int64 // Total FUSE operations
	bytesRead       int64 // Total bytes read
	errorsCount     int64 // Total I/O errors
	mu              sync.RWMutex
}

// guardianClientState tracks a connected guardian-* client.
type guardianClientState struct {
	clientID      string
	principalID   string
	role          string
	displayName   string
	baseURL       string
	authToken     string
	lastHeartbeat time.Time
}

// nodeState tracks a backend node's state.
type nodeState struct {
	info                     *pb.NodeInfo
	externalAddress          string // External address for host clients (e.g., localhost:9001)
	lastSeen                 time.Time
	conn                     *grpc.ClientConn
	client                   pb.MonoFSClient
	kvsStatus                *pb.KVSNodeStatus
	lastHealthCheckError     string
	healthCheckFailureLogged bool
	// guardianFailedUntil excludes the node from Guardian mutation targets for
	// a short cooldown after a transport failure. The connection is kept alive
	// so gRPC can reconnect in the background instead of redialing per request.
	guardianFailedUntil time.Time

	// NEW: Staging and failover state
	status           NodeStatus
	syncProgress     float64            // 0.0 - 1.0 for new nodes syncing
	ownedFilesCount  int64              // Count of files owned by this node
	diskUsedBytes    int64              // Disk space used by this node
	diskTotalBytes   int64              // Total disk space available on this node
	diskFreeBytes    int64              // Disk space free on filesystem
	backingUpNodes   []string           // Node IDs this node is backing up
	onboardRequested bool               // Track if onboarding has been requested
	logEngineStats   *pb.LogEngineStats // Doctor telemetry engine stats (nil = unknown)
}

// NodeStatus represents the operational status of a node.
type NodeStatus int

const (
	NodeStaging NodeStatus = iota // Just registered, not in HRW pool
	NodeSyncing                   // Fetching assigned metadata
	NodeActive                    // Fully operational
)

// String returns the string representation of NodeStatus.
func (ns NodeStatus) String() string {
	switch ns {
	case NodeStaging:
		return "Staging"
	case NodeSyncing:
		return "Syncing"
	case NodeActive:
		return "Active"
	default:
		return "Unknown"
	}
}

// RebalanceState represents the rebalancing status of a repository.
type RebalanceState int

const (
	RebalanceStateStable      RebalanceState = iota // Using current topology, no rebalancing
	RebalanceStateRebalancing                       // Transitioning to new topology
	RebalanceStateDualActive                        // Files exist on both old and new nodes
)

// String returns the string representation of RebalanceState.
func (rs RebalanceState) String() string {
	switch rs {
	case RebalanceStateStable:
		return "Stable"
	case RebalanceStateRebalancing:
		return "Rebalancing"
	case RebalanceStateDualActive:
		return "DualActive"
	default:
		return "Unknown"
	}
}

// ingestedRepo tracks an ingested repository.
type ingestedRepo struct {
	repoID      string
	repoURL     string
	guardianURL string
	branch      string
	commitHash  string    // resolved commit at ingest time (base for refresh probes)
	commitTime  time.Time // upstream commit timestamp, used for adaptive probes
	filesCount  int64
	ingestedAt  time.Time

	// Topology tracking for atomic rebalancing
	topologyVersion   int64          // Topology version when ingested/last rebalanced
	targetTopology    int64          // Target version if rebalancing
	rebalanceState    RebalanceState // Current rebalancing state
	rebalanceProgress float64        // 0.0 - 1.0
	mu                sync.RWMutex   // Protects rebalance state

	// Auto-refresh tracing. Kept separate from the rebalance mutex so UI reads
	// never wait on rebalance work.
	refreshMu    sync.RWMutex
	refreshState repoRefreshState
}

// discoveredIngestedRepo rebuilds the router's in-memory tracking record from
// the durable repository metadata on a node. CommitHash matters: the
// auto-refresh worker uses it as the base commit for upstream probes, so
// dropping it after a restart would make every probe fail with an empty
// base_commit.
func discoveredIngestedRepo(info *pb.GetRepositoryInfoResponse, topologyVersion int64) *ingestedRepo {
	if info == nil {
		return nil
	}
	return &ingestedRepo{
		repoID:            info.DisplayPath,
		repoURL:           info.Source,
		guardianURL:       info.GuardianUrl,
		branch:            info.Ref,
		commitHash:        info.CommitHash,
		commitTime:        unixTimeOrZero(info.CommitTime),
		filesCount:        0, // Will be updated by health checks
		ingestedAt:        time.Now(),
		topologyVersion:   topologyVersion,
		rebalanceState:    RebalanceStateStable,
		rebalanceProgress: 1.0,
	}
}

// listRepositoryRecords fetches repository metadata from a node in pages. It
// uses the batched ListRepositories details mode so large clusters do not
// require one unary GetRepositoryInfo call per repository.
func listRepositoryRecords(ctx context.Context, client pb.MonoFSClient, prefix string) ([]*pb.RepositoryRecord, error) {
	const pageSize = 5000
	var out []*pb.RepositoryRecord
	pageToken := ""
	for page := 0; page < 1000; page++ {
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		resp, err := client.ListRepositories(callCtx, &pb.ListRepositoriesRequest{
			Prefix:         prefix,
			PageSize:       pageSize,
			PageToken:      pageToken,
			IncludeDetails: true,
		})
		cancel()
		if err != nil {
			return nil, err
		}
		out = append(out, resp.GetRepositories()...)
		nextToken := resp.GetNextPageToken()
		if nextToken == "" {
			return out, nil
		}
		if nextToken == pageToken {
			return nil, fmt.Errorf("repository listing pagination token did not advance at %q", pageToken)
		}
		pageToken = nextToken
	}
	return nil, fmt.Errorf("repository listing exceeded %d pages (possible pagination loop)", 1000)
}

func autoRefreshOwnerMatches(owner, routerName string) bool {
	owner = strings.TrimSpace(owner)
	return owner == "" || owner == strings.TrimSpace(routerName)
}

func trackedRepoRegisterRequest(storageID string, repo *ingestedRepo) *pb.RegisterRepositoryRequest {
	req := &pb.RegisterRepositoryRequest{StorageId: storageID}
	if repo == nil {
		return req
	}
	req.DisplayPath = repo.repoID
	req.Source = repo.repoURL
	req.GuardianUrl = repo.guardianURL
	return applyGuardianRepoStorageBackend(req)
}

// inProgressIngestion tracks an active ingestion.
type inProgressIngestion struct {
	storageID      string
	repoID         string
	repoURL        string
	branch         string
	startedAt      time.Time
	stage          pb.IngestProgress_Stage
	message        string
	filesProcessed int64
	totalFiles     int64
	mu             sync.RWMutex
}

// NewRouter creates a new Router service.
func NewRouter(cfg RouterConfig, logger *slog.Logger) *Router {
	if logger == nil {
		logger = slog.Default()
	}
	logger = logger.With("component", "router")
	if cfg.QueryNodeStartTimeout <= 0 {
		cfg.QueryNodeStartTimeout = 30 * time.Second
	}
	if cfg.QueryNodeStragglerGrace <= 0 {
		cfg.QueryNodeStragglerGrace = defaultQueryNodeStragglerGrace
	}
	if cfg.QueryNodeIdleTimeout <= 0 {
		cfg.QueryNodeIdleTimeout = 10 * time.Second
	}
	cfg.SpanEngine = strings.ToLower(strings.TrimSpace(cfg.SpanEngine))
	if cfg.SpanEngine == "" {
		cfg.SpanEngine = "logengine"
	}
	guardianPrincipals, err := newGuardianPrincipalStore(cfg.GuardianStateDir)
	if err != nil {
		logger.Error("failed to initialize guardian principal store", "state_dir", cfg.GuardianStateDir, "error", err)
		guardianPrincipals, _ = newGuardianPrincipalStore("")
	}
	guardianVersions, err := guardian.NewStore(cfg.GuardianStateDir)
	if err != nil {
		logger.Error("failed to initialize guardian version store", "state_dir", cfg.GuardianStateDir, "error", err)
		guardianVersions, _ = guardian.NewStore("")
	}

	var wjs *workspacestore.Store
	if cfg.WorkspaceStateDir != "" {
		wjsCfg := workspacestore.DefaultStoreConfig(cfg.WorkspaceStateDir)
		wjs, err = workspacestore.New(wjsCfg, logger)
		if err != nil {
			logger.Error("failed to initialize workspace job store, falling back to in-memory",
				"state_dir", cfg.WorkspaceStateDir, "error", err)
			wjs = nil
		}
	}

	var policyCfg *workspacepolicy.PolicyConfig
	if cfg.PolicyGateEnabled && cfg.PolicyConfigPath != "" {
		policyCfg, err = workspacepolicy.Load(cfg.PolicyConfigPath)
		if err != nil {
			logger.Error("failed to load policy config, policy gate will deny all",
				"path", cfg.PolicyConfigPath, "error", err)
			policyCfg = nil
		} else {
			logger.Info("policy config loaded", "path", cfg.PolicyConfigPath, "rules", len(policyCfg.Rules))
		}
	}
	r := &Router{
		nodes:                     make(map[string]*nodeState),
		ingestedRepos:             make(map[string]*ingestedRepo),
		inProgressIngestions:      make(map[string]*inProgressIngestion),
		clients:                   make(map[string]*clientState),
		guardianClients:           make(map[string]*guardianClientState),
		guardianPrincipals:        guardianPrincipals,
		guardianVersions:          guardianVersions,
		guardianChangeSubs:        make(map[uint64]*guardianChangeSubscriber),
		guardianLogicalChangeSubs: make(map[uint64]*guardianLogicalChangeSubscriber),
		topologySnapshots:         make(map[int64][]sharding.Node),
		pendingIndexRebuilds:      make(map[string]map[string]bool),
		workspaceSyncJobs:         make(map[string]*workspaceSyncJobEntry),
		workspaceBundles:          make(map[string]*stagedWorkspaceBundle),
		workspaceJobStore:         wjs,
		policyCfg:                 policyCfg,
		reingestSeen:              make(map[string]time.Time),
		failoverTimers:            make(map[string]*time.Timer),
		failoverStartTimes:        make(map[string]time.Time),
		breakGlassAdmins:          make(map[string]bool),
		config:                    cfg,
		stopHealth:                make(chan struct{}),
		stopClients:               make(chan struct{}),
		uiRequests:                make(chan UIRequest, 100), // Buffered to prevent UI blocking
		stopUI:                    make(chan struct{}),
		logger:                    logger,
		whitelist:                 newWhitelistStore(),
	}
	if strings.EqualFold(strings.TrimSpace(cfg.GuardianVersionBackend), "kvs") {
		fallbackLocal := strings.EqualFold(strings.TrimSpace(cfg.GuardianVersionBackendFallback), "local")
		backend := newKVSGuardianVersionBackend(r, r.guardianVersions)
		r.guardianVersionKVS = backend
		r.guardianVersions.UseBackend(backend, fallbackLocal)
		logger.Info("guardian version store using KVS backend", "fallback_local", fallbackLocal)
	}
	// Resolve the coordinator lease mode and synchronous leadership state.
	// With the local backend this is a no-op; it only starts an elector
	// goroutine when Kubernetes is configured.
	r.startGuardianCoordinatorLease(logger)
	r.internalTokenValue.Store(strings.TrimSpace(cfg.InternalToken))
	r.searchTokenValue.Store(strings.TrimSpace(cfg.SearchToken))
	r.version.Store(1)
	r.namespaceGeneration.Store(1)
	if cfg.SequencerEnabled {
		r.initSequencer(logger)
	}

	return r
}

// Start launches the router's background workers: auto-push and auto-refresh
// workers, the pipeline orchestrator, the UI request loop, and stale-client
// cleanup. NewRouter deliberately starts none of them, so tests and embedders
// can construct a Router without background goroutines. The Guardian
// coordinator lease is resolved in NewRouter because it determines synchronous
// authorization state; it only runs an elector when Kubernetes is configured.
// Start is idempotent and paired with Close.
func (r *Router) Start() error {
	r.startOnce.Do(func() {
		r.startAutoPushWorker()
		r.startAutoRefreshWorkers()
		// Boot the pipeline orchestrator: registers the internal principal,
		// loads pipeline configs from /.pipelines/, and starts config watching.
		r.initPipeline(r.logger)
		// Replicated control-plane state (pipelines, pipeline tasks, workers)
		// is written through the KVS. Mirror remote KVS changes into the local
		// logical-change subscribers so a worker or watcher on this router sees
		// writes made by another router.
		if r.guardianVersionKVS != nil {
			go r.watchKVSGuardianChanges()
		}
		go r.handleUIRequests()
		go r.cleanupStaleClients()
	})
	return nil
}

func (r *Router) startAutoPushWorker() {
	if !r.config.AutoPushEnabled {
		return
	}
	interval := r.config.AutoPushInterval
	if interval <= 0 {
		interval = defaultAutoPushInterval
	}
	r.autoPushWorker = newAutoPushWorker(r, interval, defaultConcurrencyCap, r.logger)
	r.autoPushWorker.Start()
}

func (r *Router) startAutoRefreshWorkers() {
	cfg := r.config
	leaseMode := cfg.AutoRefreshLease
	if cfg.AutoRefreshEnabled && leaseMode {
		leaseCfg := repowatch.DefaultLeaseConfig(cfg.AutoRefreshLeaseName)
		if cfg.AutoRefreshLeaseNS != "" {
			leaseCfg.Namespace = cfg.AutoRefreshLeaseNS
		}
		if !leaseCfg.Enabled() {
			leaseMode = false
			r.logger.Warn("auto-refresh lease requested but Kubernetes is not configured; using static shard ownership (set --auto-refresh-shard per router)")
		}
	}

	// Lease mode must start the workers on every router: the lease, not the
	// static owner flag, decides who actually probes each shard.
	ownerMatches := autoRefreshOwnerMatches(cfg.AutoRefreshOwner, cfg.RouterName) || leaseMode
	if !cfg.AutoRefreshEnabled || !ownerMatches {
		if cfg.AutoRefreshEnabled {
			r.logger.Info("auto-refresh worker skipped on this router", "owner", cfg.AutoRefreshOwner, "router", cfg.RouterName)
		}
		return
	}

	interval := cfg.AutoRefreshInterval
	if interval <= 0 {
		interval = defaultAutoRefreshInterval
	}
	shards := cfg.AutoRefreshShards
	if shards <= 0 {
		shards = 1
	}
	if leaseMode {
		// Every router competes for every shard lease. This gives both
		// horizontal scaling and automatic takeover when a router dies.
		for shard := 0; shard < shards; shard++ {
			worker := newAutoRefreshWorker(r, interval, cfg.AutoRefreshConcurrency, r.logger)
			worker.configure(
				shard, shards, cfg.AutoRefreshBatchSize,
				cfg.AutoRefreshMaxInterval, cfg.AutoRefreshStateDir,
				cfg.AutoRefreshLease, cfg.AutoRefreshLeaseName, cfg.AutoRefreshLeaseNS,
			)
			worker.Start()
			r.autoRefreshWorkers = append(r.autoRefreshWorkers, worker)
		}
		if len(r.autoRefreshWorkers) > 0 {
			r.autoRefreshWorker = r.autoRefreshWorkers[0]
		}
		return
	}

	worker := newAutoRefreshWorker(r, interval, cfg.AutoRefreshConcurrency, r.logger)
	worker.configure(
		cfg.AutoRefreshShard, shards, cfg.AutoRefreshBatchSize,
		cfg.AutoRefreshMaxInterval, cfg.AutoRefreshStateDir,
		false, cfg.AutoRefreshLeaseName, cfg.AutoRefreshLeaseNS,
	)
	worker.Start()
	r.autoRefreshWorker = worker
	r.autoRefreshWorkers = []*autoRefreshWorker{worker}
}

// SetVersion sets the build version information.
func (r *Router) SetVersion(version, commit, buildTime string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buildVersion = version
	r.buildCommit = commit
	r.buildTime = buildTime
}

// markForIndexRebuild marks a repository on a node for directory index rebuild.
// This is used after rebalancing or recovery to defer index updates until operations complete.
func (r *Router) markForIndexRebuild(nodeID, storageID string) {
	r.pendingIndexRebuildsMu.Lock()
	defer r.pendingIndexRebuildsMu.Unlock()

	if r.pendingIndexRebuilds[nodeID] == nil {
		r.pendingIndexRebuilds[nodeID] = make(map[string]bool)
	}
	r.pendingIndexRebuilds[nodeID][storageID] = true

	r.logger.Debug("marked repository for index rebuild",
		"node_id", nodeID,
		"storage_id", storageID)
}

// triggerIndexRebuild triggers directory index rebuild on a specific node for a repository.
func (r *Router) triggerIndexRebuild(nodeID, storageID string) error {
	r.mu.RLock()
	state := r.nodes[nodeID]
	var client pb.MonoFSClient
	if state != nil {
		client = state.client
	}
	r.mu.RUnlock()

	if state == nil {
		return fmt.Errorf("node not found: %s", nodeID)
	}
	if client == nil {
		return fmt.Errorf("node %s has no active client connection", nodeID)
	}

	r.logger.Info("triggering directory index rebuild",
		"node_id", nodeID,
		"storage_id", storageID)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	resp, err := client.BuildDirectoryIndexes(ctx, &pb.BuildDirectoryIndexesRequest{
		StorageId: storageID,
	})

	if err != nil {
		r.logger.Error("failed to rebuild directory indexes",
			"node_id", nodeID,
			"storage_id", storageID,
			"error", err)
		return err
	}

	r.logger.Info("directory indexes rebuilt",
		"node_id", nodeID,
		"storage_id", storageID,
		"directories", resp.DirectoriesIndexed)

	return nil
}

// SetSearchClient configures the search service client for automatic indexing.
// It will retry the connection in the background if initial connection fails.
func (r *Router) SetSearchClient(addr string) error {
	addr = strings.TrimSpace(addr)
	r.mu.Lock()
	r.searchAddr = addr
	r.mu.Unlock()

	if addr == "" {
		r.logger.Info("search service not configured")
		return nil
	}

	// Try initial connection. Search requires bearer authentication by
	// default, so attach the configured router credential.
	transportOpt, err := r.config.Transport.DialOption()
	if err != nil {
		return fmt.Errorf("configure transport for search: %w", err)
	}
	dialOpts := []grpc.DialOption{
		transportOpt,
		grpc.WithStatsHandler(telemetry.NewGRPCClientStatsHandler()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(256 * 1024 * 1024)),
	}
	dialOpts = append(dialOpts, r.searchDialOptions()...)
	conn, err := grpc.NewClient(addr, dialOpts...)
	if err != nil {
		r.logger.Warn("failed to connect to search service, will retry in background",
			"addr", addr,
			"error", err)
		// Start background retry
		go r.retrySearchConnection(addr)
		return nil
	}

	r.setSearchClientConn(conn)
	r.logger.Info("search service client configured", "addr", addr)
	return nil
}

// setSearchClientConn stores the search connection under lock, closing any
// previous connection so it is not leaked.
func (r *Router) setSearchClientConn(conn *grpc.ClientConn) {
	r.searchMu.Lock()
	old := r.searchConn
	r.searchConn = conn
	r.searchClient = pb.NewMonoFSSearchClient(conn)
	r.searchMu.Unlock()
	if old != nil && old != conn {
		old.Close()
	}
}

// searchClientSnapshot returns the current search client under lock.
func (r *Router) searchClientSnapshot() pb.MonoFSSearchClient {
	r.searchMu.RLock()
	defer r.searchMu.RUnlock()
	return r.searchClient
}

// retrySearchConnection retries connecting to search service in background
func (r *Router) retrySearchConnection(addr string) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.stopClients:
			return
		case <-ticker.C:
		}

		if r.searchClientSnapshot() != nil {
			// Already connected
			return
		}

		transportOpt, err := r.config.Transport.DialOption()
		if err != nil {
			r.logger.Warn("retry search connection: bad transport config",
				"addr", addr,
				"error", err)
			continue
		}
		dialOpts := []grpc.DialOption{
			transportOpt,
			grpc.WithStatsHandler(telemetry.NewGRPCClientStatsHandler()),
			grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(256 * 1024 * 1024)),
		}
		dialOpts = append(dialOpts, r.searchDialOptions()...)
		conn, err := grpc.NewClient(addr, dialOpts...)
		if err != nil {
			r.logger.Debug("retry search connection failed",
				"addr", addr,
				"error", err)
			continue
		}

		r.setSearchClientConn(conn)
		r.logger.Info("search service client connected after retry", "addr", addr)
		return
	}
}

func (r *Router) getSearchAddress() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.searchAddr
}

// SetFetcherClient configures the fetcher cluster client for monitoring.
func (r *Router) SetFetcherClient(addrs []string) error {
	normalized := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		addr = strings.TrimSpace(addr)
		if addr != "" {
			normalized = append(normalized, addr)
		}
	}

	if len(normalized) == 0 {
		r.logger.Info("fetcher cluster not configured")
		r.stopFetcherReconnectLoop()
		r.swapFetcherClient(nil)
		return nil
	}

	r.stopFetcherReconnectLoop()

	config := fetcher.DefaultClientConfig()
	config.FetcherAddresses = normalized
	config.Transport = r.config.Transport

	client, err := fetcher.NewClient(config, r.logger)
	if err != nil {
		r.logger.Warn("failed to connect to fetcher cluster",
			"addrs", normalized,
			"error", err)
		r.startFetcherReconnectLoop(normalized)
		return err
	}

	r.stopFetcherReconnectLoop()
	r.swapFetcherClient(client)
	r.logger.Info("fetcher cluster client configured", "addrs", normalized)
	return nil
}

// GetFetcherClusterStats returns statistics from all fetchers in the cluster.
func (r *Router) GetFetcherClusterStats(ctx context.Context, includeSourceStats bool) (*fetcher.ClusterStats, error) {
	client := r.getFetcherClient()
	if client == nil {
		return nil, fmt.Errorf("fetcher cluster not configured")
	}
	return client.GetClusterStats(ctx, includeSourceStats)
}

func (r *Router) getFetcherClient() *fetcher.Client {
	r.fetcherMu.RLock()
	defer r.fetcherMu.RUnlock()
	return r.fetcherClient
}

func (r *Router) swapFetcherClient(client *fetcher.Client) {
	r.fetcherMu.Lock()
	oldClient := r.fetcherClient
	r.fetcherClient = client
	r.fetcherMu.Unlock()

	if oldClient != nil && oldClient != client {
		_ = oldClient.Close()
	}
}

func (r *Router) SetRegistryAddr(addr string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.registryAddr = addr
	if addr != "" {
		r.logger.Info("registry api configured", "addr", addr)
	}
}

func (r *Router) SetRegistryAuthToken(token string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.registryAuthToken = strings.TrimSpace(token)
	if r.registryAuthToken != "" {
		r.logger.Info("registry api machine token configured")
	}
}

func (r *Router) SetPeerRouterAuthToken(token string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.peerRouterToken = strings.TrimSpace(token)
	if r.peerRouterToken != "" {
		r.logger.Info("peer router machine token configured")
	}
}

func (r *Router) startFetcherReconnectLoop(addrs []string) {
	r.fetcherMu.Lock()
	if r.fetcherRetryRunning {
		r.fetcherMu.Unlock()
		return
	}
	stop := make(chan struct{})
	r.fetcherRetryStop = stop
	r.fetcherRetryRunning = true
	r.fetcherMu.Unlock()

	go func(expectedAddrs []string, stopCh chan struct{}) {
		ticker := time.NewTicker(fetcherReconnectInterval)
		defer ticker.Stop()

		for {
			select {
			case <-stopCh:
				r.finishFetcherReconnectLoop(stopCh)
				return
			case <-ticker.C:
				config := fetcher.DefaultClientConfig()
				config.FetcherAddresses = expectedAddrs
				config.Transport = r.config.Transport

				client, err := fetcher.NewClient(config, r.logger)
				if err != nil {
					r.logger.Debug("retrying fetcher cluster connection", "addrs", expectedAddrs, "error", err)
					continue
				}

				r.swapFetcherClient(client)
				r.logger.Info("fetcher cluster client configured after retry", "addrs", expectedAddrs)
				r.finishFetcherReconnectLoop(stopCh)
				return
			}
		}
	}(append([]string(nil), addrs...), stop)
}

func (r *Router) stopFetcherReconnectLoop() {
	r.fetcherMu.Lock()
	stop := r.fetcherRetryStop
	if stop != nil {
		r.fetcherRetryStop = nil
		r.fetcherRetryRunning = false
	}
	r.fetcherMu.Unlock()

	if stop != nil {
		close(stop)
	}
}

func (r *Router) finishFetcherReconnectLoop(stopCh chan struct{}) {
	r.fetcherMu.Lock()
	defer r.fetcherMu.Unlock()
	if r.fetcherRetryStop == stopCh {
		r.fetcherRetryStop = nil
		r.fetcherRetryRunning = false
	}
}

// RegisterNode adds a backend node to the cluster.
func (r *Router) RegisterNode(nodeID, address string, weight uint32) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	// Connect to the node to verify it's reachable
	transportOpt, err := r.config.Transport.DialOption()
	if err != nil {
		return fmt.Errorf("configure transport for node %s: %w", nodeID, err)
	}
	conn, err := grpc.NewClient(address,
		append([]grpc.DialOption{
			transportOpt,
			grpcx.IPv4DialerOption(),
			grpc.WithStatsHandler(telemetry.NewGRPCClientStatsHandler()),
		}, r.internalDialOptions()...)...,
	)
	if err != nil {
		return fmt.Errorf("connect to node %s: %w", nodeID, err)
	}

	client := pb.NewMonoFSClient(conn)

	// Verify node is responsive
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	_, err = client.GetNodeInfo(ctx, &pb.NodeInfoRequest{})
	if err != nil {
		conn.Close()
		return fmt.Errorf("verify node %s: %w", nodeID, err)
	}

	// Close existing connection if re-registering
	if existing, ok := r.nodes[nodeID]; ok {
		if existing.conn != nil {
			existing.conn.Close()
		}
	}

	r.nodes[nodeID] = &nodeState{
		info: &pb.NodeInfo{
			NodeId:  nodeID,
			Address: address,
			Weight:  weight,
			Healthy: true,
		},
		lastSeen:         time.Now(),
		conn:             conn,
		client:           client,
		status:           NodeStaging, // NEW: Start in staging
		ownedFilesCount:  0,
		backingUpNodes:   []string{},
		onboardRequested: true, // Will be onboarded immediately
	}

	// DO NOT increment version yet - node is not in active pool

	// NEW: Start metadata sync in background
	go r.onboardNewNode(nodeID)

	return nil
}

// RegisterNodeStatic adds a node without health checking (for initial setup).
func (r *Router) RegisterNodeStatic(nodeID, address string, weight uint32) {
	r.RegisterNodeWithExternalAddr(nodeID, address, "", weight)
}

// RegisterNodeWithExternalAddr registers a node with separate internal and external addresses.
// Internal address is used for router-to-node communication within Docker network.
// External address is returned to clients connecting from outside (e.g., host machine).
func (r *Router) RegisterNodeWithExternalAddr(nodeID, internalAddr, externalAddr string, weight uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.nodes[nodeID] = &nodeState{
		info: &pb.NodeInfo{
			NodeId:  nodeID,
			Address: internalAddr,
			Weight:  weight,
			Healthy: true,
		},
		externalAddress:  externalAddr,
		lastSeen:         time.Now(),
		status:           NodeActive, // Static nodes are immediately active
		ownedFilesCount:  0,
		backingUpNodes:   []string{},
		onboardRequested: false, // Will be detected by health check
	}

	r.version.Add(1)
}

// UnregisterNode removes a backend node from the cluster.
func (r *Router) UnregisterNode(nodeID string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if state, ok := r.nodes[nodeID]; ok {
		if state.conn != nil {
			state.conn.Close()
		}
		delete(r.nodes, nodeID)
		r.version.Add(1)
	}
}

// GetClusterInfo implements pb.MonoFSRouterServer.
func (r *Router) GetClusterInfo(ctx context.Context, req *pb.ClusterInfoRequest) (*pb.ClusterInfoResponse, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	// Determine if client is external (requesting external addresses)
	useExternalAddrs := req.GetUseExternalAddresses()

	nodes := make([]*pb.NodeInfo, 0, len(r.nodes))
	for _, state := range r.nodes {
		// NEW: Only include nodes in ACTIVE status for HRW sharding
		// But still report all nodes for admin visibility
		includeInCluster := state.status == NodeActive

		// Build metadata map with operational status
		metadata := make(map[string]string)
		metadata["status"] = state.status.String()
		metadata["span_engine"] = r.config.SpanEngine
		if state.status == NodeSyncing {
			metadata["sync_progress"] = fmt.Sprintf("%.1f%%", state.syncProgress*100)
		}
		if len(state.backingUpNodes) > 0 {
			metadata["backing_up"] = fmt.Sprintf("%d nodes", len(state.backingUpNodes))
		}
		kvsStatus := normalizedKVSNodeStatus(state.kvsStatus)
		metadata["kvs_enabled"] = fmt.Sprintf("%t", kvsStatus.GetEnabled())
		metadata["kvs_mode"] = kvsStatus.GetMode()
		metadata["kvs_role"] = kvsStatus.GetRole()
		metadata["kvs_healthy"] = fmt.Sprintf("%t", kvsStatus.GetHealthy())
		if kvsStatus.GetLeaderId() != "" {
			metadata["kvs_leader_id"] = kvsStatus.GetLeaderId()
		}
		if kvsStatus.GetLeaderAddress() != "" {
			metadata["kvs_leader_address"] = kvsStatus.GetLeaderAddress()
		}
		if kvsStatus.GetTerm() > 0 {
			metadata["kvs_term"] = fmt.Sprintf("%d", kvsStatus.GetTerm())
		}
		if kvsStatus.GetPeerCount() > 0 {
			metadata["kvs_peer_count"] = fmt.Sprintf("%d", kvsStatus.GetPeerCount())
		}

		// Determine which address to return
		address := state.info.Address
		if useExternalAddrs && state.externalAddress != "" {
			address = state.externalAddress
			r.logger.Debug("using external address for client",
				"node_id", state.info.NodeId,
				"internal", state.info.Address,
				"external", state.externalAddress)
		}

		// Create NodeInfo with metadata
		nodeInfo := &pb.NodeInfo{
			NodeId:         state.info.NodeId,
			Address:        address,
			Weight:         state.info.Weight,
			Healthy:        state.info.Healthy,
			Tags:           state.info.Tags,
			TotalFiles:     state.ownedFilesCount,
			Metadata:       metadata,
			DiskUsedBytes:  state.diskUsedBytes,
			DiskTotalBytes: state.diskTotalBytes,
			DiskFreeBytes:  state.diskFreeBytes,
		}

		// Only report as part of cluster if Active
		if includeInCluster {
			nodes = append(nodes, nodeInfo)
		} else {
			r.logger.Debug("excluding node from cluster sharding",
				"node_id", state.info.NodeId,
				"status", state.status)
			// Still include in response but clients know it's not in shard pool
			nodes = append(nodes, nodeInfo)
		}
	}

	return &pb.ClusterInfoResponse{
		Nodes:           nodes,
		ClusterId:       r.config.ClusterID,
		Version:         r.version.Load(),
		GuardianVisible: r.isGuardianVisible(),
	}, nil
}

// Heartbeat implements pb.MonoFSRouterServer.
func (r *Router) Heartbeat(ctx context.Context, req *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if state, ok := r.nodes[req.NodeId]; ok {
		state.lastSeen = time.Now()
		if !state.info.Healthy {
			r.logger.Info("node recovered via heartbeat", "node_id", req.NodeId)
			state.info.Healthy = true
			r.version.Add(1)

			// Recovery will be triggered by checkAllNodes health check
			// which will verify onboarding status and recover if needed
		}
	}

	return &pb.HeartbeatResponse{
		Acknowledged:   true,
		ClusterVersion: r.version.Load(),
	}, nil
}

// GetNodeForFile returns the correct node for a file, handling rebalancing and failover scenarios.
func (r *Router) GetNodeForFile(ctx context.Context, req *pb.GetNodeForFileRequest) (*pb.GetNodeForFileResponse, error) {
	r.mu.RLock()
	repo, exists := r.ingestedRepos[req.StorageId]
	r.mu.RUnlock()

	if !exists {
		return nil, fmt.Errorf("repository not found: %s", req.StorageId)
	}

	repo.mu.RLock()
	state := repo.rebalanceState
	topologyVersion := repo.topologyVersion
	targetTopology := repo.targetTopology
	repo.mu.RUnlock()

	key := req.StorageId + ":" + req.FilePath

	// Helper to check if a node is healthy and add failover if needed
	checkNodeWithFailover := func(primaryNodeID string) (string, []string) {
		r.mu.RLock()
		defer r.mu.RUnlock()

		primaryState := r.nodes[primaryNodeID]
		if primaryState != nil && primaryState.info.Healthy && primaryState.status == NodeActive {
			// Primary is healthy, return it with other healthy nodes as fallbacks (HRW order)
			fallbacks := r.getHRWFallbacks(key, primaryNodeID, 2)
			return primaryNodeID, fallbacks
		}

		// Primary is unhealthy - check if we have a failover assignment
		if backupNodeIDVal, hasFailover := r.failoverMap.Load(primaryNodeID); hasFailover {
			backupNodeID := backupNodeIDVal.(string)
			backupState := r.nodes[backupNodeID]
			if backupState != nil && backupState.info.Healthy && backupState.status == NodeActive {
				r.logger.Debug("routing to failover node",
					"primary_node", primaryNodeID,
					"failover_node", backupNodeID,
					"key", key)
				// Return backup node as primary, with other healthy nodes as fallbacks
				fallbacks := r.getHRWFallbacks(key, backupNodeID, 2)
				return backupNodeID, fallbacks
			}
		}

		// No failover assignment - return next healthy nodes per HRW
		// This allows on-demand fetch to work on any healthy node
		fallbacks := r.getHRWFallbacks(key, "", 3)
		if len(fallbacks) > 0 {
			return fallbacks[0], fallbacks[1:]
		}

		// No healthy nodes at all
		return "", nil
	}

	switch state {
	case RebalanceStateStable:
		// Normal case: Use current topology
		r.mu.RLock()
		primaryNode := r.getNodeForTopologyVersion(key, topologyVersion)
		r.mu.RUnlock()

		nodeID, fallbacks := checkNodeWithFailover(primaryNode)
		if nodeID == "" {
			return nil, fmt.Errorf("no healthy nodes available")
		}

		// Short TTL if we're using failover
		ttl := int64(300) // 5 minutes - stable
		if nodeID != primaryNode {
			ttl = 30 // 30 seconds during failover
		}

		return &pb.GetNodeForFileResponse{
			NodeId:          nodeID,
			FallbackNodeIds: fallbacks,
			CacheTtlSeconds: ttl,
			RebalanceState:  "stable",
		}, nil

	case RebalanceStateRebalancing:
		// Copying in progress: Try new location first, fallback to old
		r.mu.RLock()
		newNode := r.getNodeForTopologyVersion(key, targetTopology)
		oldNode := r.getNodeForTopologyVersion(key, topologyVersion)
		r.mu.RUnlock()

		nodeID, fallbacks := checkNodeWithFailover(newNode)
		if nodeID == "" {
			// Try old node
			nodeID, fallbacks = checkNodeWithFailover(oldNode)
		}
		if nodeID == "" {
			return nil, fmt.Errorf("no healthy nodes available")
		}

		// Ensure old node is in fallbacks if different
		if oldNode != newNode && oldNode != nodeID {
			fallbacks = append([]string{oldNode}, fallbacks...)
		}

		return &pb.GetNodeForFileResponse{
			NodeId:          nodeID,
			FallbackNodeIds: fallbacks,
			CacheTtlSeconds: 10, // 10 seconds - rebalancing
			RebalanceState:  "rebalancing",
		}, nil

	case RebalanceStateDualActive:
		// Both locations valid: Prefer new, but old also works
		r.mu.RLock()
		newNode := r.getNodeForTopologyVersion(key, targetTopology)
		oldNode := r.getNodeForTopologyVersion(key, topologyVersion)
		r.mu.RUnlock()

		nodeID, fallbacks := checkNodeWithFailover(newNode)
		if nodeID == "" {
			nodeID, fallbacks = checkNodeWithFailover(oldNode)
		}
		if nodeID == "" {
			return nil, fmt.Errorf("no healthy nodes available")
		}

		// Ensure old node is in fallbacks if different
		if oldNode != newNode && oldNode != nodeID {
			fallbacks = append([]string{oldNode}, fallbacks...)
		}

		return &pb.GetNodeForFileResponse{
			NodeId:          nodeID,
			FallbackNodeIds: fallbacks,
			CacheTtlSeconds: 60, // 1 minute - dual active
			RebalanceState:  "dual-active",
		}, nil

	default:
		return nil, fmt.Errorf("unknown rebalance state: %v", state)
	}
}

// QueryLogs implements pb.MonoFSRouterServer.
func (r *Router) QueryLogs(ctx context.Context, req *pb.QueryLogsRequest) (*pb.QueryLogsResponse, error) {
	if partitions, restricted := r.queryScope(ctx, policy.SignalLogs); restricted {
		req.VisiblePartitions = partitions
		req.VisiblePartitionsSet = true
	}
	if r.sharedTelemetryReads() {
		return r.queryLogsOneNode(ctx, req)
	}
	resultsJSON, err := r.fanoutJSONQueryStream(ctx, int(req.GetLimit()), "merge log results", func(callCtx context.Context, client pb.MonoFSClient) (grpc.ServerStreamingClient[pb.QueryResultItem], error) {
		return client.StreamQueryLogs(callCtx, req)
	})
	if err != nil {
		return nil, err
	}
	return &pb.QueryLogsResponse{ResultsJson: resultsJSON}, nil
}

// StreamQueryLogs implements pb.MonoFSRouterServer.
func (r *Router) StreamQueryLogs(req *pb.QueryLogsRequest, stream grpc.ServerStreamingServer[pb.QueryResultItem]) error {
	if partitions, restricted := r.queryScope(stream.Context(), policy.SignalLogs); restricted {
		req.VisiblePartitions = partitions
		req.VisiblePartitionsSet = true
	}
	if r.sharedTelemetryReads() {
		return r.streamQueryItemsOneNode(stream.Context(), "stream log results", func(ctx context.Context, client pb.MonoFSClient) (grpc.ServerStreamingClient[pb.QueryResultItem], error) {
			return client.StreamQueryLogs(ctx, req)
		}, stream.Send)
	}
	return r.fanoutQueryItems(stream.Context(), int(req.GetLimit()), "stream log results", func(callCtx context.Context, client pb.MonoFSClient) (grpc.ServerStreamingClient[pb.QueryResultItem], error) {
		return client.StreamQueryLogs(callCtx, req)
	}, stream.Send)
}

// QueryMetrics implements pb.MonoFSRouterServer.
func (r *Router) QueryMetrics(ctx context.Context, req *pb.QueryMetricsRequest) (*pb.QueryMetricsResponse, error) {
	if r.sharedTelemetryReads() {
		return r.queryMetricsOneNode(ctx, req)
	}
	resultsJSON, err := r.fanoutJSONQueryStream(ctx, 0, "merge metric results", func(callCtx context.Context, client pb.MonoFSClient) (grpc.ServerStreamingClient[pb.QueryResultItem], error) {
		return client.StreamQueryMetrics(callCtx, req)
	})
	if err != nil {
		return nil, err
	}
	return &pb.QueryMetricsResponse{ResultsJson: resultsJSON}, nil
}

// StreamQueryMetrics implements pb.MonoFSRouterServer.
func (r *Router) StreamQueryMetrics(req *pb.QueryMetricsRequest, stream grpc.ServerStreamingServer[pb.QueryResultItem]) error {
	if r.sharedTelemetryReads() {
		return r.streamQueryItemsOneNode(stream.Context(), "stream metric results", func(ctx context.Context, client pb.MonoFSClient) (grpc.ServerStreamingClient[pb.QueryResultItem], error) {
			return client.StreamQueryMetrics(ctx, req)
		}, stream.Send)
	}
	return r.fanoutQueryItems(stream.Context(), 0, "stream metric results", func(callCtx context.Context, client pb.MonoFSClient) (grpc.ServerStreamingClient[pb.QueryResultItem], error) {
		return client.StreamQueryMetrics(callCtx, req)
	}, stream.Send)
}

// QueryTraces implements pb.MonoFSRouterServer.
// It fans out to all healthy nodes and merges results so that traces
// distributed across shards are always returned regardless of which node
// holds the chunks.
func (r *Router) QueryTraces(ctx context.Context, req *pb.QueryTracesRequest) (*pb.QueryTracesResponse, error) {
	if partitions, restricted := r.queryScope(ctx, policy.SignalTraces); restricted {
		req.VisiblePartitions = partitions
		req.VisiblePartitionsSet = true
	}
	if r.traceReadsShared() {
		return r.queryTracesOneNode(ctx, req)
	}
	resultsJSON, err := r.fanoutJSONQueryStream(ctx, int(req.GetLimit()), "merge trace results", func(callCtx context.Context, client pb.MonoFSClient) (grpc.ServerStreamingClient[pb.QueryResultItem], error) {
		return client.StreamQueryTraces(callCtx, req)
	})
	if err != nil {
		return nil, err
	}
	return &pb.QueryTracesResponse{ResultsJson: resultsJSON}, nil
}

func (r *Router) traceReadsShared() bool {
	return strings.EqualFold(strings.TrimSpace(r.config.SpanEngine), "clickhouse")
}

// sharedTelemetryReads reports whether all telemetry signals live in a shared
// backend (currently ClickHouse). In that mode a query must run on one node,
// not every node, or results are duplicated.
func (r *Router) sharedTelemetryReads() bool {
	return r.traceReadsShared()
}

func (r *Router) queryLogsOneNode(ctx context.Context, req *pb.QueryLogsRequest) (*pb.QueryLogsResponse, error) {
	targets := r.allHealthyNodeTargets()
	if len(targets) == 0 {
		return nil, fmt.Errorf("no healthy nodes available")
	}
	var firstErr error
	for _, target := range targets {
		resp, err := target.client.QueryLogs(ctx, req)
		if err == nil {
			return resp, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, fmt.Errorf("query logs failed on all nodes: %w", firstErr)
}

func (r *Router) queryMetricsOneNode(ctx context.Context, req *pb.QueryMetricsRequest) (*pb.QueryMetricsResponse, error) {
	targets := r.allHealthyNodeTargets()
	if len(targets) == 0 {
		return nil, fmt.Errorf("no healthy nodes available")
	}
	var firstErr error
	for _, target := range targets {
		resp, err := target.client.QueryMetrics(ctx, req)
		if err == nil {
			return resp, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, fmt.Errorf("query metrics failed on all nodes: %w", firstErr)
}

func (r *Router) queryTracesOneNode(ctx context.Context, req *pb.QueryTracesRequest) (*pb.QueryTracesResponse, error) {
	targets := r.allHealthyNodeTargets()
	if len(targets) == 0 {
		return nil, fmt.Errorf("no healthy nodes available")
	}
	var firstErr error
	for _, target := range targets {
		resp, err := target.client.QueryTraces(ctx, req)
		if err == nil {
			return resp, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, fmt.Errorf("query traces failed on all nodes: %w", firstErr)
}

// QueryDuckDBSQL implements pb.MonoFSRouterServer. SQL is evaluated on each
// healthy node because the Parquet chunks are shard-local; results are
// returned per node rather than pretending a cross-node aggregate is exact.
func (r *Router) QueryDuckDBSQL(ctx context.Context, req *pb.QueryDuckDBSQLRequest) (*pb.QueryDuckDBSQLResponse, error) {
	var signal policy.Signal
	switch req.GetDataset() {
	case "logs":
		signal = policy.SignalLogs
	case "traces":
		signal = policy.SignalTraces
	case "metrics":
		signal = policy.SignalMetrics
	default:
		return nil, fmt.Errorf("unsupported SQL dataset %q", req.GetDataset())
	}
	partitions, restricted, err := r.querySQLScope(ctx, signal, req.GetVisiblePartitions(), req.GetVisiblePartitionsSet())
	if err != nil {
		return nil, err
	}
	req.VisiblePartitions = partitions
	req.VisiblePartitionsSet = restricted

	type nodeClient struct {
		id      string
		address string
		client  pb.MonoFSClient
	}
	r.mu.RLock()
	nodes := make([]nodeClient, 0, len(r.nodes))
	for nodeID, state := range r.nodes {
		if state == nil || state.info == nil || !state.info.Healthy || state.status != NodeActive || state.client == nil {
			continue
		}
		nodes = append(nodes, nodeClient{id: nodeID, address: state.externalAddress, client: state.client})
	}
	r.mu.RUnlock()
	if len(nodes) == 0 {
		return nil, fmt.Errorf("no healthy nodes available")
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].id < nodes[j].id })

	type nodeResult struct {
		NodeID  string          `json:"node_id"`
		Address string          `json:"address"`
		Result  json.RawMessage `json:"result,omitempty"`
		Error   string          `json:"error,omitempty"`
	}
	// A shared backend (ClickHouse) already contains every node's data. Run the
	// statement on one healthy node and return a single result envelope instead
	// of duplicating the same global result once per node.
	if r.sharedTelemetryReads() {
		var firstErr error
		for _, node := range nodes {
			resp, err := node.client.QueryDuckDBSQL(ctx, req)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			results := []nodeResult{{
				NodeID:  node.id,
				Address: node.address,
				Result:  json.RawMessage(resp.GetResultsJson()),
			}}
			data, err := json.Marshal(map[string]any{"nodes": results})
			if err != nil {
				return nil, fmt.Errorf("marshal duckdb sql results: %w", err)
			}
			return &pb.QueryDuckDBSQLResponse{ResultsJson: string(data)}, nil
		}
		return nil, fmt.Errorf("query duckdb sql failed on all nodes: %w", firstErr)
	}
	results := make([]nodeResult, len(nodes))
	errs := make([]error, len(nodes))
	var wg sync.WaitGroup
	for i, node := range nodes {
		wg.Add(1)
		go func(i int, node nodeClient) {
			defer wg.Done()
			results[i] = nodeResult{NodeID: node.id, Address: node.address}
			resp, err := node.client.QueryDuckDBSQL(ctx, req)
			if err != nil {
				errs[i] = err
				results[i].Error = err.Error()
				return
			}
			results[i].Result = json.RawMessage(resp.GetResultsJson())
		}(i, node)
	}
	wg.Wait()

	// If every node failed, surface the node error (preserving gRPC status,
	// e.g. ResourceExhausted when the isolated SQL worker queue is full)
	// instead of returning HTTP 200 with a list of per-node errors.
	firstErr := error(nil)
	allFailed := true
	for _, err := range errs {
		if err == nil {
			allFailed = false
			continue
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if allFailed && firstErr != nil {
		return nil, firstErr
	}

	data, err := json.Marshal(map[string]any{"nodes": results})
	if err != nil {
		return nil, fmt.Errorf("marshal duckdb sql results: %w", err)
	}
	return &pb.QueryDuckDBSQLResponse{ResultsJson: string(data)}, nil
}

func intersectPartitions(left, right []string) []string {
	if len(left) == 0 || len(right) == 0 {
		return []string{}
	}
	allowed := make(map[string]struct{}, len(right))
	for _, partition := range right {
		allowed[partition] = struct{}{}
	}
	out := make([]string, 0, len(left))
	for _, partition := range left {
		if _, ok := allowed[partition]; ok {
			out = append(out, partition)
		}
	}
	return out
}

// StreamQueryTraces implements pb.MonoFSRouterServer.
func (r *Router) StreamQueryTraces(req *pb.QueryTracesRequest, stream grpc.ServerStreamingServer[pb.QueryResultItem]) error {
	if partitions, restricted := r.queryScope(stream.Context(), policy.SignalTraces); restricted {
		req.VisiblePartitions = partitions
		req.VisiblePartitionsSet = true
	}
	if r.traceReadsShared() {
		return r.streamTracesOneNode(req, stream)
	}
	return r.fanoutQueryItems(stream.Context(), int(req.GetLimit()), "stream trace results", func(callCtx context.Context, client pb.MonoFSClient) (grpc.ServerStreamingClient[pb.QueryResultItem], error) {
		return client.StreamQueryTraces(callCtx, req)
	}, stream.Send)
}

func (r *Router) streamTracesOneNode(req *pb.QueryTracesRequest, stream grpc.ServerStreamingServer[pb.QueryResultItem]) error {
	return r.streamQueryItemsOneNode(stream.Context(), "stream trace results", func(ctx context.Context, client pb.MonoFSClient) (grpc.ServerStreamingClient[pb.QueryResultItem], error) {
		return client.StreamQueryTraces(ctx, req)
	}, stream.Send)
}

func (r *Router) streamQueryItemsOneNode(
	ctx context.Context,
	operation string,
	query func(context.Context, pb.MonoFSClient) (grpc.ServerStreamingClient[pb.QueryResultItem], error),
	handle func(*pb.QueryResultItem) error,
) error {
	targets := r.allHealthyNodeTargets()
	if len(targets) == 0 {
		return fmt.Errorf("no healthy nodes available")
	}
	var firstErr error
	for _, target := range targets {
		nodeStream, err := query(ctx, target.client)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		sent := false
		for {
			item, recvErr := nodeStream.Recv()
			if recvErr == io.EOF {
				return nil
			}
			if recvErr != nil {
				if sent {
					return recvErr
				}
				if firstErr == nil {
					firstErr = recvErr
				}
				break
			}
			if item == nil {
				continue
			}
			if err := handle(item); err != nil {
				return err
			}
			sent = true
		}
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("no %s node responded", operation)
	}
	return firstErr
}

// StreamMetricSeries implements pb.MonoFSRouterServer. Series metadata is
// small and already merged per node, so it is forwarded as-is.
func (r *Router) StreamMetricSeries(req *pb.QueryMetricsRequest, stream grpc.ServerStreamingServer[pb.MetricSeriesItem]) error {
	if r.sharedTelemetryReads() {
		return r.streamMetricSeriesOneNode(req, stream)
	}
	clients := r.allHealthyNodeClients()
	if len(clients) == 0 {
		return fmt.Errorf("no healthy nodes available")
	}
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()

	type result struct {
		items []*pb.MetricSeriesItem
		err   error
	}
	results := make(chan result, len(clients))
	var wg sync.WaitGroup
	for _, c := range clients {
		wg.Add(1)
		go func(cl pb.MonoFSClient) {
			defer wg.Done()
			nodeStream, err := cl.StreamMetricSeries(ctx, req)
			if err != nil {
				results <- result{err: err}
				return
			}
			items := make([]*pb.MetricSeriesItem, 0)
			for {
				item, err := nodeStream.Recv()
				if err == io.EOF {
					break
				}
				if err != nil {
					results <- result{err: err}
					return
				}
				if item != nil {
					items = append(items, item)
				}
			}
			results <- result{items: items}
		}(c)
	}
	go func() {
		wg.Wait()
		close(results)
	}()

	var firstErr error
	success := false
	for res := range results {
		if res.err != nil {
			if firstErr == nil {
				firstErr = res.err
			}
			continue
		}
		success = true
		for _, item := range res.items {
			if err := stream.Send(item); err != nil {
				return err
			}
		}
	}
	if !success && firstErr != nil {
		return firstErr
	}
	return nil
}

// QueryServiceDiscovery implements pb.MonoFSRouterServer. Chunk manifests are
// shard-local, so the router fans out to every healthy node and merges the
// per-service signal/partition/time information.
func (r *Router) QueryServiceDiscovery(ctx context.Context, req *pb.ServiceDiscoveryRequest) (*pb.ServiceDiscoveryResponse, error) {
	r.logger.Info("service discovery index request", "tenant", req.GetTenant())
	if r.sharedTelemetryReads() {
		return r.queryServiceDiscoveryOneNode(ctx, req)
	}
	clients := r.allHealthyNodeClients()
	if len(clients) == 0 {
		return nil, fmt.Errorf("no healthy nodes available")
	}
	type result struct {
		services []*pb.DiscoveredService
		partial  bool
		err      error
	}
	results := make(chan result, len(clients))
	var wg sync.WaitGroup
	for _, client := range clients {
		wg.Add(1)
		go func(cl pb.MonoFSClient) {
			defer wg.Done()
			resp, err := cl.QueryServiceDiscovery(ctx, req)
			if err != nil {
				results <- result{err: err}
				return
			}
			results <- result{services: resp.GetServices(), partial: resp.GetPartial()}
		}(client)
	}
	go func() {
		wg.Wait()
		close(results)
	}()

	merged := make(map[string]*pb.DiscoveredService)
	var firstErr error
	success := false
	partial := false
	for res := range results {
		if res.err != nil {
			if firstErr == nil {
				firstErr = res.err
			}
			continue
		}
		success = true
		if res.partial {
			partial = true
		}
		for _, service := range res.services {
			if service == nil || service.GetService() == "" {
				continue
			}
			current := merged[service.GetService()]
			if current == nil {
				current = &pb.DiscoveredService{Service: service.GetService()}
				merged[service.GetService()] = current
			}
			current.Partitions = mergeUniqueStrings(current.GetPartitions(), service.GetPartitions())
			current.Signals = mergeUniqueStrings(current.GetSignals(), service.GetSignals())
			if current.GetAssetType() == "" {
				current.AssetType = service.GetAssetType()
			}
			if current.GetIdentityKind() == "" {
				current.IdentityKind = service.GetIdentityKind()
			}
			current.LogCount += service.GetLogCount()
			current.ErrorCount += service.GetErrorCount()
			current.TraceCount += service.GetTraceCount()
			current.TraceErrorCount += service.GetTraceErrorCount()
			current.MetricSeriesCount += service.GetMetricSeriesCount()
			if service.GetFirstSeenUnixNano() > 0 && (current.GetFirstSeenUnixNano() == 0 || service.GetFirstSeenUnixNano() < current.GetFirstSeenUnixNano()) {
				current.FirstSeenUnixNano = service.GetFirstSeenUnixNano()
			}
			if service.GetLastSeenUnixNano() > current.GetLastSeenUnixNano() {
				current.LastSeenUnixNano = service.GetLastSeenUnixNano()
			}
		}
	}
	if !success && firstErr != nil {
		return nil, firstErr
	}
	out := make([]*pb.DiscoveredService, 0, len(merged))
	for _, service := range merged {
		sort.Strings(service.Partitions)
		sort.Strings(service.Signals)
		out = append(out, service)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetService() < out[j].GetService() })
	return &pb.ServiceDiscoveryResponse{Services: out, Partial: partial}, nil
}

func (r *Router) queryServiceDiscoveryOneNode(ctx context.Context, req *pb.ServiceDiscoveryRequest) (*pb.ServiceDiscoveryResponse, error) {
	targets := r.allHealthyNodeTargets()
	if len(targets) == 0 {
		return nil, fmt.Errorf("no healthy nodes available")
	}
	var firstErr error
	for _, target := range targets {
		resp, err := target.client.QueryServiceDiscovery(ctx, req)
		if err == nil {
			return resp, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, fmt.Errorf("query service discovery failed on all nodes: %w", firstErr)
}

func mergeUniqueStrings(dst, src []string) []string {
	for _, value := range src {
		if value == "" {
			continue
		}
		found := false
		for _, existing := range dst {
			if existing == value {
				found = true
				break
			}
		}
		if !found {
			dst = append(dst, value)
		}
	}
	return dst
}

// IngestLogs implements pb.MonoFSRouterServer.
func (r *Router) IngestLogs(ctx context.Context, req *pb.IngestLogsRequest) (*pb.IngestLogsResponse, error) {
	client, err := r.telemetryNodeClient("logs", req.GetChunkId())
	if err != nil {
		return nil, err
	}
	return client.IngestLogs(ctx, req)
}

// IngestMetrics implements pb.MonoFSRouterServer.
func (r *Router) IngestMetrics(ctx context.Context, req *pb.IngestMetricsRequest) (*pb.IngestMetricsResponse, error) {
	client, err := r.telemetryNodeClient("metrics", req.GetChunkId())
	if err != nil {
		return nil, err
	}
	return client.IngestMetrics(ctx, req)
}

// IngestTraces implements pb.MonoFSRouterServer.
func (r *Router) IngestTraces(ctx context.Context, req *pb.IngestTracesRequest) (*pb.IngestTracesResponse, error) {
	client, err := r.telemetryNodeClient("traces", req.GetChunkId())
	if err != nil {
		return nil, err
	}
	return client.IngestTraces(ctx, req)
}

func (r *Router) streamMetricSeriesOneNode(req *pb.QueryMetricsRequest, stream grpc.ServerStreamingServer[pb.MetricSeriesItem]) error {
	targets := r.allHealthyNodeTargets()
	if len(targets) == 0 {
		return fmt.Errorf("no healthy nodes available")
	}
	var firstErr error
	for _, target := range targets {
		nodeStream, err := target.client.StreamMetricSeries(stream.Context(), req)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		sent := false
		for {
			item, recvErr := nodeStream.Recv()
			if recvErr == io.EOF {
				return nil
			}
			if recvErr != nil {
				if sent {
					return recvErr
				}
				if firstErr == nil {
					firstErr = recvErr
				}
				break
			}
			if item == nil {
				continue
			}
			if err := stream.Send(item); err != nil {
				return err
			}
			sent = true
		}
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("no metric series node responded")
	}
	return firstErr
}

func (r *Router) fanoutJSONQueryStream(ctx context.Context, limit int, mergeErrPrefix string, query func(context.Context, pb.MonoFSClient) (grpc.ServerStreamingClient[pb.QueryResultItem], error)) ([]byte, error) {
	var merged bytes.Buffer
	items := 0
	merged.WriteByte('[')
	err := r.fanoutQueryItems(ctx, limit, mergeErrPrefix, query, func(item *pb.QueryResultItem) error {
		records := item.GetItemsJson()
		if len(records) == 0 {
			if raw := item.GetItemJson(); len(raw) > 0 {
				records = [][]byte{raw}
			}
		}
		for _, record := range records {
			if limit > 0 && items >= limit {
				break
			}
			if items > 0 {
				merged.WriteByte(',')
			}
			merged.Write(record)
			items++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	merged.WriteByte(']')
	return append([]byte(nil), merged.Bytes()...), nil
}

// queryResultItemValid reports whether a streamed item carries decodable JSON,
// for both legacy single-record and batched messages.
func queryResultItemValid(item *pb.QueryResultItem) bool {
	if records := item.GetItemsJson(); len(records) > 0 {
		for _, record := range records {
			if !json.Valid(record) {
				return false
			}
		}
		return true
	}
	return json.Valid(item.GetItemJson())
}

type kwayNodeRecord struct {
	raw     []byte
	ts      int64
	nodeIdx int
	seq     int64
}

type kwayNodeStreamCursor struct {
	nodeIdx int
	current kwayNodeRecord
	ch      <-chan kwayNodeEvent
}

type kwayNodeEvent struct {
	rec     kwayNodeRecord
	err     error
	started bool
}

type kwayCursorMaxHeap []*kwayNodeStreamCursor

func (h kwayCursorMaxHeap) Len() int { return len(h) }

func (h kwayCursorMaxHeap) Less(i, j int) bool {
	if h[i].current.ts != h[j].current.ts {
		return h[i].current.ts > h[j].current.ts
	}
	if h[i].current.nodeIdx != h[j].current.nodeIdx {
		return h[i].current.nodeIdx < h[j].current.nodeIdx
	}
	return h[i].current.seq < h[j].current.seq
}

func (h kwayCursorMaxHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }

func (h *kwayCursorMaxHeap) Push(x any) { *h = append(*h, x.(*kwayNodeStreamCursor)) }

func (h *kwayCursorMaxHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

func extractTelemetryRecordTimestamp(raw []byte) int64 {
	var probe struct {
		Timestamp any `json:"timestamp"`
		StartTime any `json:"start_time"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return 0
	}
	for _, val := range []any{probe.Timestamp, probe.StartTime} {
		switch v := val.(type) {
		case string:
			if v == "" {
				continue
			}
			if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
				return t.UnixNano()
			}
		case float64:
			return int64(v)
		}
	}
	return 0
}

func (r *Router) fanoutQueryItems(ctx context.Context, limit int, mergeErrPrefix string, query func(context.Context, pb.MonoFSClient) (grpc.ServerStreamingClient[pb.QueryResultItem], error), handle func(*pb.QueryResultItem) error) error {
	targets := r.allHealthyNodeTargets()
	if len(targets) == 0 {
		return fmt.Errorf("no healthy nodes available")
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	startTimeout := r.config.QueryNodeStartTimeout
	if startTimeout <= 0 {
		startTimeout = 30 * time.Second
	}
	// Leave room to merge and return partial results before the caller's own
	// deadline. Without this, a short client deadline (Doctor uses 15s) would
	// cancel the RPC before the router can shed a straggler.
	budgetLimited := false
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			// The caller's budget is already gone (typically a retry or a later
			// page after an earlier attempt consumed it). Starting a fan-out now
			// would only log a skip for every node, so report the real cause.
			return fmt.Errorf("%s: query deadline expired before fan-out", mergeErrPrefix)
		}
		if remaining*8/10 < startTimeout {
			startTimeout = remaining * 8 / 10
			budgetLimited = true
		}
	}
	stragglerGrace := r.config.QueryNodeStragglerGrace
	if stragglerGrace <= 0 {
		stragglerGrace = defaultQueryNodeStragglerGrace
	}
	idleTimeout := r.config.QueryNodeIdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = 10 * time.Second
	}

	// skipNode records a replica that did not join the merge. A short caller
	// budget or an already-cancelled request is not a node fault, so those stay
	// at debug level; only real stalls deserve a warning.
	skipNode := func(nodeID, reason string) {
		if budgetLimited || ctx.Err() != nil {
			r.logger.Debug("telemetry query skipped node",
				"operation", mergeErrPrefix,
				"node", nodeID,
				"reason", reason)
			return
		}
		r.logger.Warn("telemetry query skipped slow node",
			"operation", mergeErrPrefix,
			"node", nodeID,
			"reason", reason)
	}

	nodeCtxs := make([]context.Context, len(targets))
	nodeCancels := make([]context.CancelFunc, len(targets))
	for i := range targets {
		nodeCtxs[i], nodeCancels[i] = context.WithCancel(ctx)
	}
	defer func() {
		for _, stop := range nodeCancels {
			stop()
		}
	}()

	// When limit > 0 and multiple nodes are queried, merge per-node streams via
	// a k-way max-heap ordered by record timestamp so that a faster node with
	// older records never truncates newer records from other nodes.
	//
	// Initialization is deliberately concurrent. Waiting for every node before
	// merging means one slow (or wedged) node stalls a query that already has
	// usable results from the others. The straggler grace timer lets the fast
	// nodes proceed while giving the rest a short, bounded window to catch up.
	if limit > 0 && len(targets) > 1 {
		nodeChs := make([]chan kwayNodeEvent, len(targets))
		for i := range targets {
			ch := make(chan kwayNodeEvent, 8)
			nodeChs[i] = ch
			go func(nodeIdx int, cl pb.MonoFSClient, out chan<- kwayNodeEvent) {
				defer close(out)
				nodeCtx := nodeCtxs[nodeIdx]
				watchdog := time.AfterFunc(startTimeout, nodeCancels[nodeIdx])
				defer watchdog.Stop()
				stream, err := query(nodeCtx, cl)
				if err != nil {
					select {
					case out <- kwayNodeEvent{err: err}:
					case <-nodeCtx.Done():
					}
					return
				}
				select {
				case out <- kwayNodeEvent{started: true}:
				case <-nodeCtx.Done():
					return
				}
				var seq int64
				for {
					item, err := stream.Recv()
					if err == io.EOF {
						return
					}
					if err != nil {
						select {
						case out <- kwayNodeEvent{err: err}:
						case <-nodeCtx.Done():
						}
						return
					}
					if item == nil {
						continue
					}
					watchdog.Reset(idleTimeout)
					records := item.GetItemsJson()
					if len(records) == 0 && len(item.GetItemJson()) > 0 {
						records = [][]byte{item.GetItemJson()}
					}
					for _, rec := range records {
						if len(rec) == 0 {
							continue
						}
						seq++
						ev := kwayNodeEvent{
							rec: kwayNodeRecord{
								raw:     append([]byte(nil), rec...),
								ts:      extractTelemetryRecordTimestamp(rec),
								nodeIdx: nodeIdx,
								seq:     seq,
							},
						}
						select {
						case out <- ev:
						case <-nodeCtx.Done():
							return
						}
					}
				}
			}(i, targets[i].client, ch)
		}

		type nodeInit struct {
			idx     int
			cur     *kwayNodeStreamCursor
			started bool
			done    bool
			err     error
		}
		initCh := make(chan nodeInit, len(targets))
		for i, ch := range nodeChs {
			go func(nodeIdx int, ch <-chan kwayNodeEvent) {
				var (
					started  bool
					firstErr error
				)
				for ev := range ch {
					if ev.started {
						started = true
						continue
					}
					if ev.err != nil {
						if firstErr == nil {
							firstErr = ev.err
						}
						initCh <- nodeInit{idx: nodeIdx, started: started, err: firstErr}
						return
					}
					if !json.Valid(ev.rec.raw) {
						if firstErr == nil {
							firstErr = fmt.Errorf("%s: invalid streamed json item", mergeErrPrefix)
						}
						continue
					}
					initCh <- nodeInit{
						idx:     nodeIdx,
						started: started,
						cur: &kwayNodeStreamCursor{
							nodeIdx: nodeIdx,
							current: ev.rec,
							ch:      ch,
						},
					}
					return
				}
				if firstErr == nil {
					firstErr = nodeCtxs[nodeIdx].Err()
				}
				initCh <- nodeInit{
					idx:     nodeIdx,
					started: started,
					done:    nodeCtxs[nodeIdx].Err() == nil,
					err:     firstErr,
				}
			}(i, ch)
		}

		var (
			firstErr error
			success  bool
			emitted  int
			pq       = make(kwayCursorMaxHeap, 0, len(targets))
		)
		advanceCursor := func(nodeIdx int, ch <-chan kwayNodeEvent) (*kwayNodeStreamCursor, bool) {
			for ev := range ch {
				if ev.started {
					success = true
					continue
				}
				if ev.err != nil {
					if ctx.Err() != nil && emitted >= limit {
						return nil, false
					}
					if firstErr == nil {
						firstErr = ev.err
					}
					return nil, false
				}
				if !json.Valid(ev.rec.raw) {
					if firstErr == nil {
						firstErr = fmt.Errorf("%s: invalid streamed json item", mergeErrPrefix)
					}
					continue
				}
				return &kwayNodeStreamCursor{
					nodeIdx: nodeIdx,
					current: ev.rec,
					ch:      ch,
				}, true
			}
			return nil, false
		}

		responded := make([]bool, len(targets))
		received := 0
		gotCursor := false
		var (
			graceTimer *time.Timer
			graceC     <-chan time.Time
		)
		startTimer := time.NewTimer(startTimeout)
		defer startTimer.Stop()

		for received < len(targets) {
			select {
			case res := <-initCh:
				if responded[res.idx] {
					continue
				}
				responded[res.idx] = true
				received++
				if res.cur != nil || res.done {
					success = true
				}
				if res.err != nil && firstErr == nil {
					firstErr = res.err
				}
				if res.cur != nil {
					pq = append(pq, res.cur)
					if !gotCursor {
						gotCursor = true
						graceTimer = time.NewTimer(stragglerGrace)
						graceC = graceTimer.C
					}
				}
			case <-graceC:
				if ctx.Err() != nil {
					return ctx.Err()
				}
				for i := range targets {
					if responded[i] {
						continue
					}
					responded[i] = true
					received++
					nodeCancels[i]()
					skipNode(targets[i].id, "straggler grace exceeded")
				}
				graceC = nil
			case <-startTimer.C:
				if ctx.Err() != nil {
					return ctx.Err()
				}
				for i := range targets {
					if responded[i] {
						continue
					}
					responded[i] = true
					received++
					nodeCancels[i]()
					skipNode(targets[i].id, "start timeout exceeded")
				}
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if graceTimer != nil {
			graceTimer.Stop()
		}
		if !success && firstErr == nil && len(pq) == 0 {
			return fmt.Errorf("%s: no node responded within %s", mergeErrPrefix, startTimeout)
		}
		heap.Init(&pq)

		for pq.Len() > 0 && emitted < limit {
			cur := heap.Pop(&pq).(*kwayNodeStreamCursor)
			outItem := &pb.QueryResultItem{
				ItemJson:  cur.current.raw,
				ItemsJson: [][]byte{cur.current.raw},
			}
			if err := handle(outItem); err != nil {
				cancel()
				return err
			}
			emitted++
			if emitted >= limit {
				cancel()
				break
			}
			if nextCur, ok := advanceCursor(cur.nodeIdx, cur.ch); ok {
				heap.Push(&pq, nextCur)
			}
		}

		if !success && firstErr != nil {
			return firstErr
		}
		return nil
	}

	type streamEvent struct {
		nodeIdx int
		item    *pb.QueryResultItem
		count   int
		err     error
		started bool
		done    bool
	}
	events := make(chan streamEvent, len(targets))
	var wg sync.WaitGroup
	for i := range targets {
		wg.Add(1)
		go func(nodeIdx int, cl pb.MonoFSClient) {
			defer wg.Done()
			nodeCtx := nodeCtxs[nodeIdx]
			watchdog := time.AfterFunc(startTimeout, nodeCancels[nodeIdx])
			defer watchdog.Stop()
			normalEOF := false
			defer func() {
				if !normalEOF {
					return
				}
				select {
				case events <- streamEvent{nodeIdx: nodeIdx, done: true}:
				case <-nodeCtx.Done():
				}
			}()

			stream, err := query(nodeCtx, cl)
			if err != nil {
				select {
				case events <- streamEvent{nodeIdx: nodeIdx, err: err}:
				case <-nodeCtx.Done():
				}
				return
			}
			select {
			case events <- streamEvent{nodeIdx: nodeIdx, started: true}:
			case <-nodeCtx.Done():
				return
			}

			for {
				item, err := stream.Recv()
				if err == io.EOF {
					normalEOF = true
					return
				}
				if err != nil {
					select {
					case events <- streamEvent{nodeIdx: nodeIdx, err: err}:
					case <-nodeCtx.Done():
					}
					return
				}
				if item == nil {
					continue
				}
				watchdog.Reset(idleTimeout)
				count := len(item.GetItemsJson())
				if count == 0 && len(item.GetItemJson()) > 0 {
					count = 1
				}
				if count == 0 {
					continue
				}

				select {
				case events <- streamEvent{nodeIdx: nodeIdx, item: item, count: count}:
				case <-nodeCtx.Done():
					return
				}
			}
		}(i, targets[i].client)
	}
	go func() {
		wg.Wait()
		close(events)
	}()

	var (
		items     int
		firstErr  error
		success   bool
		itemNodes = make([]bool, len(targets))
		doneNodes = make([]bool, len(targets))
	)
	var (
		graceTimer *time.Timer
		graceC     <-chan time.Time
	)

loop:
	for {
		select {
		case event, ok := <-events:
			if !ok {
				break loop
			}
			if event.done {
				doneNodes[event.nodeIdx] = true
				success = true
				continue
			}
			if event.started {
				continue
			}
			if event.err != nil {
				if ctx.Err() != nil && limit > 0 && items >= limit {
					continue
				}
				if firstErr == nil {
					firstErr = event.err
				}
				continue
			}
			if !queryResultItemValid(event.item) {
				if firstErr == nil {
					firstErr = fmt.Errorf("%s: invalid streamed json item", mergeErrPrefix)
				}
				continue
			}
			success = true
			if !itemNodes[event.nodeIdx] {
				itemNodes[event.nodeIdx] = true
				if graceTimer == nil {
					graceTimer = time.NewTimer(stragglerGrace)
					graceC = graceTimer.C
				}
			}

			if limit > 0 && items >= limit {
				cancel()
				continue
			}
			if err := handle(event.item); err != nil {
				cancel()
				return err
			}
			items += event.count
			if limit > 0 && items >= limit {
				cancel()
			}
		case <-graceC:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			for i := range targets {
				if itemNodes[i] || doneNodes[i] {
					continue
				}
				nodeCancels[i]()
				skipNode(targets[i].id, "straggler grace exceeded")
			}
			graceC = nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if graceTimer != nil {
		graceTimer.Stop()
	}

	if !success {
		if firstErr != nil {
			return firstErr
		}
		return fmt.Errorf("%s: no node produced results", mergeErrPrefix)
	}
	return nil
}

// forEachRepositoryFile streams a repository's file list from a node and invokes
// fn for each path without materializing the whole list, so callers can process
// very large repositories in bounded memory.
func forEachRepositoryFile(ctx context.Context, client pb.MonoFSClient, storageID string, fn func(filePath string) error) error {
	stream, err := client.StreamRepositoryFiles(ctx, &pb.GetRepositoryFilesRequest{StorageId: storageID})
	if err != nil {
		return err
	}
	for {
		item, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if item != nil && item.GetFilePath() != "" {
			if err := fn(item.GetFilePath()); err != nil {
				return err
			}
		}
	}
}

// streamAndSyncOwnedFiles streams file paths from sourceClient for storageID,
// selects those whose HRW target is targetNodeID, and syncs them to
// targetClient in bounded batches. Memory stays O(batch) regardless of repo
// size. onSynced (optional) is invoked with each batch's synced count.
func (r *Router) streamAndSyncOwnedFiles(
	streamCtx context.Context,
	sourceClient pb.MonoFSClient,
	sourceNodeID, targetNodeID, storageID string,
	sharder *sharding.HRW,
	targetClient pb.MonoFSClient,
	onSynced func(int64),
) (checked int64, moved int64, err error) {
	const syncBatchSize = 5000
	batch := make([]*pb.FileInfo, 0, syncBatchSize)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		resp, syncErr := targetClient.SyncMetadataFromNode(ctx, &pb.SyncMetadataFromNodeRequest{
			SourceNodeId: sourceNodeID,
			TargetNodeId: targetNodeID,
			Files:        batch,
		})
		cancel()
		if syncErr != nil {
			r.logger.Warn("failed to sync files to target node",
				"source_node", sourceNodeID,
				"target_node", targetNodeID,
				"storage_id", storageID,
				"file_count", len(batch),
				"error", syncErr)
			batch = batch[:0]
			return
		}
		moved += resp.FilesSynced
		if onSynced != nil {
			onSynced(resp.FilesSynced)
		}
		batch = batch[:0]
	}

	err = forEachRepositoryFile(streamCtx, sourceClient, storageID, func(filePath string) error {
		checked++
		targetNode := sharder.GetNode(storageID + ":" + filePath)
		if targetNode == nil || targetNode.ID != targetNodeID {
			return nil
		}
		batch = append(batch, &pb.FileInfo{StorageId: storageID, FilePath: filePath})
		if len(batch) >= syncBatchSize {
			flush()
		}
		return nil
	})
	flush()
	return checked, moved, err
}

func telemetryShardKey(signal, chunkID string) string {
	// Tenant is not carried in MonoFS telemetry RPCs yet, so shard under the
	// current global/default tenant namespace to keep placement stable.
	return "telemetry:tenant=default:signal=" + signal + ":chunk=" + chunkID
}

func (r *Router) telemetryNodeID(signal, chunkID string) (string, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	nodes := make([]sharding.Node, 0, len(r.nodes))
	for _, state := range r.nodes {
		if state.info.Healthy && state.status == NodeActive && state.client != nil {
			nodes = append(nodes, sharding.Node{
				ID:      state.info.NodeId,
				Address: state.info.Address,
				Weight:  state.info.Weight,
				Healthy: true,
			})
		}
	}
	if len(nodes) == 0 {
		return "", fmt.Errorf("no healthy nodes available")
	}

	sharder := sharding.NewHRW(nodes)
	node := sharder.GetNode(telemetryShardKey(signal, chunkID))
	if node == nil {
		return "", fmt.Errorf("no healthy nodes available")
	}
	return node.ID, nil
}

func (r *Router) telemetryNodeClient(signal, chunkID string) (pb.MonoFSClient, error) {
	nodeID, err := r.telemetryNodeID(signal, chunkID)
	if err != nil {
		return nil, err
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	state := r.nodes[nodeID]
	if state == nil || !state.info.Healthy || state.status != NodeActive || state.client == nil {
		return nil, fmt.Errorf("no healthy nodes available")
	}
	return state.client, nil
}

type healthyNodeTarget struct {
	id     string
	client pb.MonoFSClient
}

// allHealthyNodeTargets returns the IDs and gRPC clients for all healthy
// active nodes. The IDs are used for query diagnostics so an operator can tell
// which shard was skipped when a partial result is returned.
func (r *Router) allHealthyNodeTargets() []healthyNodeTarget {
	r.mu.RLock()
	defer r.mu.RUnlock()
	targets := make([]healthyNodeTarget, 0, len(r.nodes))
	for id, state := range r.nodes {
		if state != nil && state.info != nil && state.info.Healthy && state.status == NodeActive && state.client != nil {
			nodeID := state.info.NodeId
			if nodeID == "" {
				nodeID = id
			}
			targets = append(targets, healthyNodeTarget{id: nodeID, client: state.client})
		}
	}
	return targets
}

// allHealthyNodeClients returns gRPC clients for all healthy active nodes.
func (r *Router) allHealthyNodeClients() []pb.MonoFSClient {
	targets := r.allHealthyNodeTargets()
	clients := make([]pb.MonoFSClient, 0, len(targets))
	for _, target := range targets {
		clients = append(clients, target.client)
	}
	return clients
}

// getHRWFallbacks returns fallback nodes for a key in HRW order, excluding a specific node.
// Must be called with r.mu held.
func (r *Router) getHRWFallbacks(key string, excludeNodeID string, count int) []string {
	// Build list of healthy active nodes
	nodes := make([]sharding.Node, 0, len(r.nodes))
	for _, state := range r.nodes {
		if state.info.Healthy && state.status == NodeActive {
			nodes = append(nodes, sharding.Node{
				ID:      state.info.NodeId,
				Address: state.info.Address,
				Weight:  state.info.Weight,
				Healthy: true,
			})
		}
	}

	if len(nodes) == 0 {
		return nil
	}

	sharder := sharding.NewHRW(nodes)
	rankedNodes := sharder.GetNodes(key, count+1) // Get one extra since we might exclude

	fallbacks := make([]string, 0, count)
	for _, node := range rankedNodes {
		if node.ID != excludeNodeID {
			fallbacks = append(fallbacks, node.ID)
			if len(fallbacks) >= count {
				break
			}
		}
	}

	return fallbacks
}

// getNodeForTopologyVersion calculates the node for a key using a specific topology version.
// It uses topology snapshots captured during rebalancing to ensure consistent routing.
// Must be called with r.mu held for reading.
func (r *Router) getNodeForTopologyVersion(key string, version int64) string {
	// Try to get snapshot for this version
	r.topologySnapshotsMu.RLock()
	snapshot, exists := r.topologySnapshots[version]
	r.topologySnapshotsMu.RUnlock()

	var nodes []sharding.Node
	if exists {
		// Use snapshot if available
		nodes = snapshot
	} else {
		// Fallback: Use current topology (for backwards compatibility)
		// This happens when version matches current version or no snapshot exists
		nodes = make([]sharding.Node, 0, len(r.nodes))
		for _, state := range r.nodes {
			if state.info.Healthy && state.status == NodeActive {
				nodes = append(nodes, sharding.Node{
					ID:      state.info.NodeId,
					Address: state.info.Address,
					Weight:  state.info.Weight,
					Healthy: true,
				})
			}
		}
	}

	if len(nodes) == 0 {
		return ""
	}

	// Create sharder and get node
	sharder := sharding.NewHRW(nodes)
	node := sharder.GetNode(key)
	if node == nil {
		return ""
	}
	return node.ID
}

// StartHealthCheck starts the background health checking loop.
func (r *Router) StartHealthCheck() {
	go r.healthCheckLoop()
	// Discover existing repositories from nodes on startup (after nodes connect)
	go func() {
		// Wait for initial health check to establish connections
		time.Sleep(r.config.HealthCheckInterval + time.Second)
		r.discoverClusterRepositories()
	}()
}

// discoverClusterRepositories queries all connected nodes to discover existing repositories.
// This builds the router's view of the cluster state on startup, enabling recovery/rebalancing.
func (r *Router) discoverClusterRepositories() {
	r.logger.Info("discovering cluster repositories from nodes")

	// Get snapshot of connected nodes
	r.mu.RLock()
	nodeClients := make(map[string]pb.MonoFSClient)
	for nodeID, state := range r.nodes {
		if state.client != nil && state.info.Healthy {
			nodeClients[nodeID] = state.client
		}
	}
	r.mu.RUnlock()

	if len(nodeClients) == 0 {
		r.logger.Warn("no healthy nodes available for repository discovery")
		return
	}

	// Collect all unique repositories from all nodes
	discoveredRepos := make(map[string]*ingestedRepo) // storageID -> repo info
	var mu sync.Mutex
	var wg sync.WaitGroup

	for nodeID, client := range nodeClients {
		wg.Add(1)
		go func(nid string, c pb.MonoFSClient) {
			defer wg.Done()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			records, err := listRepositoryRecords(ctx, c, "")
			if err != nil {
				r.logger.Warn("failed to list repositories from node",
					"node_id", nid,
					"error", err)
				return
			}

			r.logger.Debug("discovered repositories on node",
				"node_id", nid,
				"count", len(records))

			for _, record := range records {
				if record == nil || record.GetStorageId() == "" {
					continue
				}
				infoResp := &pb.GetRepositoryInfoResponse{
					StorageId:     record.GetStorageId(),
					DisplayPath:   record.GetDisplayPath(),
					Source:        record.GetSource(),
					Ref:           record.GetRef(),
					CommitHash:    record.GetCommitHash(),
					CommitTime:    record.GetCommitTime(),
					CommitMessage: record.GetCommitMessage(),
					GuardianUrl:   record.GetGuardianUrl(),
				}
				storageID := record.GetStorageId()
				mu.Lock()
				if _, exists := discoveredRepos[storageID]; !exists {
					discoveredRepos[storageID] = discoveredIngestedRepo(infoResp, r.version.Load())
					r.logger.Debug("discovered repository",
						"storage_id", storageID,
						"display_path", infoResp.DisplayPath,
						"from_node", nid)
				}
				mu.Unlock()
			}
		}(nodeID, client)
	}

	wg.Wait()

	// Merge discovered repos into ingestedRepos (don't overwrite existing)
	r.mu.Lock()
	newCount := 0
	for storageID, repo := range discoveredRepos {
		if _, exists := r.ingestedRepos[storageID]; !exists {
			r.ingestedRepos[storageID] = repo
			newCount++
		}
	}
	r.mu.Unlock()
	if newCount > 0 {
		r.bumpNativeNamespaceGeneration("repository discovery")
	}
	r.invalidateGuardianPartitions()

	r.logger.Info("cluster repository discovery complete",
		"discovered", len(discoveredRepos),
		"new_added", newCount,
		"total_tracked", len(r.ingestedRepos))
}

// StopHealthCheck stops the background health checking.
func (r *Router) StopHealthCheck() {
	close(r.stopHealth)
}

// healthCheckLoop periodically checks node health.
func (r *Router) healthCheckLoop() {
	ticker := time.NewTicker(r.config.HealthCheckInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			r.checkAllNodes()
		case <-r.stopHealth:
			return
		}
	}
}

// checkAllNodes checks health of all registered nodes.
func (r *Router) checkAllNodes() {
	// Probe existing node connections without holding the router lock. A slow
	// or dead node must not stall routing for every other request while its
	// health check is in flight.
	type nodeProbe struct {
		info      *pb.NodeInfoResponse
		err       error
		startedAt time.Time
	}
	probeTimeout := r.config.HealthProbeTimeout
	if probeTimeout <= 0 {
		probeTimeout = 2 * time.Second
	}
	runProbes := func(clients map[string]pb.MonoFSClient) map[string]nodeProbe {
		probes := make(map[string]nodeProbe, len(clients))
		var probeMu sync.Mutex
		var probeWG sync.WaitGroup
		for id, probeClient := range clients {
			probeWG.Add(1)
			go func(id string, probeClient pb.MonoFSClient) {
				defer probeWG.Done()
				startedAt := time.Now()
				ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
				info, err := probeClient.GetNodeInfo(ctx, &pb.NodeInfoRequest{})
				cancel()
				probeMu.Lock()
				probes[id] = nodeProbe{info: info, err: err, startedAt: startedAt}
				probeMu.Unlock()
			}(id, probeClient)
		}
		probeWG.Wait()
		return probes
	}

	r.mu.RLock()
	clients := make(map[string]pb.MonoFSClient, len(r.nodes))
	for id, st := range r.nodes {
		if st.client != nil {
			clients[id] = st.client
		}
	}
	r.mu.RUnlock()

	probes := runProbes(clients)

	// First locked pass: detect timeouts and (re)create connections. Do not
	// perform network probes here; that would block routing for every request
	// during the probe timeout.
	newClients := make(map[string]pb.MonoFSClient)
	now := time.Now()
	r.mu.Lock()
	for nodeID, state := range r.nodes {
		timeSinceLastSeen := now.Sub(state.lastSeen)

		if timeSinceLastSeen > r.config.UnhealthyThreshold {
			if state.info.Healthy {
				r.logger.Warn("node became unhealthy, assigning failover",
					"node_id", nodeID,
					"last_seen", timeSinceLastSeen,
					"status", state.status.String())
				state.info.Healthy = false
				state.kvsStatus = nil
				state.guardianFailedUntil = now.Add(guardianNodeFailureCooldown)
				r.version.Add(1)

				if state.status == NodeActive && !r.IsDrained() {
					r.assignFailoverNodeLocked(nodeID)
				}
			}
		}

		if state.client == nil && state.conn == nil {
			transportOpt, transportErr := r.config.Transport.DialOption()
			if transportErr != nil {
				r.logger.Warn("failed to configure node transport", "node_id", nodeID, "error", transportErr)
				continue
			}
			conn, err := grpc.NewClient(state.info.Address,
				append([]grpc.DialOption{
					transportOpt,
					grpcx.IPv4DialerOption(),
					grpc.WithStatsHandler(telemetry.NewGRPCClientStatsHandler()),
				}, r.internalDialOptions()...)...,
			)
			if err != nil {
				r.logger.Debug("failed to connect to node", "node_id", nodeID, "error", err)
				if timeSinceLastSeen > r.config.UnhealthyThreshold/2 && state.info.Healthy {
					r.logger.Warn("node became unhealthy (connection failed), assigning failover",
						"node_id", nodeID,
						"last_seen", timeSinceLastSeen,
						"status", state.status.String())
					state.info.Healthy = false
					r.version.Add(1)
					if state.status == NodeActive && !r.IsDrained() {
						r.assignFailoverNodeLocked(nodeID)
					}
				}
				continue
			}
			state.conn = conn
			state.client = pb.NewMonoFSClient(conn)
			newClients[nodeID] = state.client
			r.logger.Info("established connection to node", "node_id", nodeID, "address", state.info.Address)
		}
	}
	r.mu.Unlock()

	// Probe newly established connections outside the lock, then merge them
	// into the pre-lock probe results.
	if len(newClients) > 0 {
		for id, probe := range runProbes(newClients) {
			probes[id] = probe
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	now = time.Now()

	// Log overall cluster health state at start of each check
	healthyCount := 0
	for _, s := range r.nodes {
		if s.info.Healthy {
			healthyCount++
		}
	}
	r.logger.Debug("health check starting", "total_nodes", len(r.nodes), "healthy_nodes", healthyCount)

	for nodeID, state := range r.nodes {
		if state.client == nil {
			continue
		}
		probe, probed := probes[nodeID]
		if !probed {
			// The connection was replaced between the probe pass and this
			// pass. Leave it for the next health tick instead of blocking here.
			continue
		}
		timeSinceLastSeen := probe.startedAt.Sub(state.lastSeen)
		nodeInfo, err := probe.info, probe.err

		if err != nil {
			errText := err.Error()
			if !state.healthCheckFailureLogged || state.lastHealthCheckError != errText {
				r.logger.Warn("health check failed", "node_id", nodeID, "error", err, "was_healthy", state.info.Healthy)
				state.healthCheckFailureLogged = true
				state.lastHealthCheckError = errText
			}
			// Keep the connection: gRPC reconnects with its own backoff.
			// Closing it here would force a fresh dial on every request
			// while the node is restarting.
			// Immediately exclude the node from Guardian mutations and drop
			// cached KVS roles, which are stale while the node is unreachable.
			state.kvsStatus = nil
			state.guardianFailedUntil = now.Add(guardianNodeFailureCooldown)
			if timeSinceLastSeen > r.config.UnhealthyThreshold/2 && state.info.Healthy {
				r.logger.Warn("node became unhealthy (health check failed), assigning failover",
					"node_id", nodeID,
					"last_seen", timeSinceLastSeen,
					"status", state.status.String())
				state.info.Healthy = false
				r.version.Add(1)
				if state.status == NodeActive && !r.IsDrained() {
					r.assignFailoverNodeLocked(nodeID)
				}
			}
			continue
		}

		state.healthCheckFailureLogged = false
		state.lastHealthCheckError = ""
		state.lastSeen = now
		state.guardianFailedUntil = time.Time{}

		state.ownedFilesCount = nodeInfo.TotalFiles
		state.diskUsedBytes = nodeInfo.DiskUsedBytes
		state.diskTotalBytes = nodeInfo.DiskTotalBytes
		state.diskFreeBytes = nodeInfo.DiskFreeBytes
		state.kvsStatus = normalizedKVSNodeStatus(nodeInfo.GetKvs())
		state.logEngineStats = nodeInfo.GetLogEngine()
		if !state.info.Healthy {
			state.info.Healthy = true
			r.version.Add(1)

			r.cancelFailoverTimer(nodeID)

			if backupNodeID, hadFailover := r.failoverMap.LoadAndDelete(nodeID); hadFailover {
				r.logger.Info("cleared failover mapping for newly healthy node",
					"node_id", nodeID,
					"backup_node", backupNodeID)

				if backupState, exists := r.nodes[backupNodeID.(string)]; exists {
					for i, id := range backupState.backingUpNodes {
						if id == nodeID {
							backupState.backingUpNodes = append(
								backupState.backingUpNodes[:i],
								backupState.backingUpNodes[i+1:]...,
							)
							r.logger.Debug("removed from backup node's list",
								"recovered_node", nodeID,
								"backup_node", backupNodeID)
							break
						}
					}
				}
			}

			if state.status == NodeActive {
				go r.handleEarlyRecovery(nodeID)
			}
		}

		if state.status == NodeActive && state.client != nil && !state.onboardRequested {
			go r.checkAndRecoverNode(nodeID, state)
		}
	}
}

func (r *Router) evalPolicy(req *workspacepolicy.EvaluationRequest) (*workspacepolicy.EvaluationResult, error) {
	if !r.config.PolicyGateEnabled {
		return &workspacepolicy.EvaluationResult{Effect: workspacepolicy.EffectAllow, ReasonCode: workspacepolicy.ReasonPolicyAllowed}, nil
	}
	r.policyCfgMu.RLock()
	cfg := r.policyCfg
	r.policyCfgMu.RUnlock()

	if cfg == nil {
		return &workspacepolicy.EvaluationResult{Effect: workspacepolicy.EffectDeny, ReasonCode: workspacepolicy.ReasonPolicyDenied, Reason: "policy config not loaded"}, nil
	}

	return workspacepolicy.Evaluate(cfg, req), nil
}

// Close shuts down the router and all connections. It is idempotent.
func (r *Router) Close() error {
	r.closeOnce.Do(func() {
		r.StopHealthCheck()

		// Stop the UI handler and background client/search-retry goroutines.
		close(r.stopUI)
		close(r.stopClients)
		r.stopFetcherReconnectLoop()

		// Stop the coordinator lease, then the Guardian stores.
		r.stopGuardianCoordinatorLease()
		r.guardianVersions.Close()
		if r.guardianPrincipals != nil {
			r.guardianPrincipals.close()
		}

		if r.autoPushWorker != nil {
			r.autoPushWorker.Stop()
		}

		for _, worker := range r.autoRefreshWorkers {
			worker.Stop()
		}
		if r.autoRefreshWorker != nil && len(r.autoRefreshWorkers) == 0 {
			r.autoRefreshWorker.Stop()
		}

		if r.workspaceJobStore != nil {
			r.workspaceJobStore.Close()
		}
		r.closeSequencer()

		// Close search connection.
		r.searchMu.Lock()
		conn := r.searchConn
		r.searchConn = nil
		r.searchClient = nil
		r.searchMu.Unlock()
		if conn != nil {
			conn.Close()
		}

		r.swapFetcherClient(nil)

		r.mu.Lock()
		for _, state := range r.nodes {
			if state.conn != nil {
				state.conn.Close()
			}
		}
		r.nodes = nil
		r.mu.Unlock()
	})
	return nil
}

// NodeCount returns the number of registered nodes.
func (r *Router) NodeCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.nodes)
}

// HealthyNodeCount returns the number of healthy nodes.
func (r *Router) HealthyNodeCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()

	count := 0
	for _, state := range r.nodes {
		if state.info.Healthy {
			count++
		}
	}
	return count
}

// assignFailoverNode assigns a healthy node to cover for a failed node.
func (r *Router) assignFailoverNode(failedNodeID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.assignFailoverNodeLocked(failedNodeID)
}

// assignFailoverNodeLocked assigns a healthy node to cover for a failed node.
// Must be called with r.mu held.
// The backup node already has replica data from ingestion, so failover is instant.
// A delayed rebalance timer is started - if the node doesn't return within
// RebalanceDelay, permanent rebalancing will be triggered.
func (r *Router) assignFailoverNodeLocked(failedNodeID string) {
	// Find healthiest node with least load
	var bestNode *nodeState
	var bestNodeID string
	minBackups := 999

	for nodeID, state := range r.nodes {
		if nodeID == failedNodeID || !state.info.Healthy || state.status != NodeActive {
			continue
		}

		if len(state.backingUpNodes) < minBackups {
			bestNode = state
			bestNodeID = nodeID
			minBackups = len(state.backingUpNodes)
		}
	}

	if bestNode == nil {
		r.logger.Error("no healthy nodes available for failover", "failed_node", failedNodeID)
		return
	}

	// Assign failover
	r.failoverMap.Store(failedNodeID, bestNodeID)
	bestNode.backingUpNodes = append(bestNode.backingUpNodes, failedNodeID)

	r.logger.Info("assigned failover node",
		"failed_node", failedNodeID,
		"backup_node", bestNodeID)

	// Track when failure started (for detecting repos ingested during outage)
	r.failoverTimersMu.Lock()
	r.failoverStartTimes[failedNodeID] = time.Now()

	// Start delayed rebalance timer
	// If node returns before timer fires, timer is cancelled and no rebalance happens
	// If timer fires, permanent rebalancing is triggered
	if existingTimer, exists := r.failoverTimers[failedNodeID]; exists {
		existingTimer.Stop()
	}
	r.failoverTimers[failedNodeID] = time.AfterFunc(r.config.RebalanceDelay, func() {
		r.triggerDelayedRebalance(failedNodeID)
	})
	r.failoverTimersMu.Unlock()

	r.logger.Info("started rebalance timer",
		"failed_node", failedNodeID,
		"backup_node", bestNodeID,
		"delay", r.config.RebalanceDelay)

	// Populate failover cache on backup node asynchronously.
	// The backup node already has replica data in bucketMetadata from IngestReplicaBatch,
	// so reads will work immediately. This sync copies bucketReplicaFiles → bucketFailover
	// as a defensive safety net for edge cases (e.g., files ingested after initial replication).
	backupClient := bestNode.client
	allRepos := make([]string, 0, len(r.ingestedRepos))
	for storageID := range r.ingestedRepos {
		allRepos = append(allRepos, storageID)
	}
	activeNodes := make([]sharding.Node, 0, len(r.nodes))
	sourceClients := make(map[string]pb.MonoFSClient)
	for nid, ns := range r.nodes {
		if nid != failedNodeID && ns.info.Healthy && ns.status == NodeActive {
			activeNodes = append(activeNodes, sharding.Node{
				ID:      nid,
				Address: ns.info.Address,
				Weight:  ns.info.Weight,
				Healthy: true,
			})
			if ns.client != nil {
				sourceClients[nid] = ns.client
			}
		}
	}

	go r.syncFailoverCache(failedNodeID, bestNodeID, backupClient, allRepos, activeNodes, sourceClients)
}

// syncFailoverCache populates the failover cache on the backup node.
// It queries healthy source nodes for file lists, determines which files were owned
// by the failed node via HRW, and calls SyncMetadataFromNode on the backup.
func (r *Router) syncFailoverCache(failedNodeID, backupNodeID string, backupClient pb.MonoFSClient,
	allRepos []string, activeNodes []sharding.Node, sourceClients map[string]pb.MonoFSClient) {

	if backupClient == nil || len(activeNodes) == 0 || len(allRepos) == 0 || len(sourceClients) == 0 {
		return
	}

	// Build sharder including the failed node so HRW identifies its files correctly
	nodesWithFailed := make([]sharding.Node, len(activeNodes), len(activeNodes)+1)
	copy(nodesWithFailed, activeNodes)
	nodesWithFailed = append(nodesWithFailed, sharding.Node{
		ID:      failedNodeID,
		Healthy: true, // Mark healthy so HRW includes it
		Weight:  1,
	})
	sharder := sharding.NewHRW(nodesWithFailed)

	totalSynced := int64(0)

	for _, storageID := range allRepos {
		// Stream each source node's files and sync the ones HRW assigns to the
		// failed node to the backup, in bounded batches.
		for sourceID, client := range sourceClients {
			listCtx, listCancel := context.WithTimeout(context.Background(), 5*time.Minute)
			_, moved, err := r.streamAndSyncOwnedFiles(
				listCtx, client, sourceID, failedNodeID, storageID, sharder, backupClient, nil)
			listCancel()
			if err != nil {
				r.logger.Debug("failover sync: failed to stream file list",
					"source_node", sourceID,
					"storage_id", storageID,
					"error", err)
				continue
			}
			totalSynced += moved
		}
	}

	r.logger.Info("failover cache sync completed",
		"failed_node", failedNodeID,
		"backup_node", backupNodeID,
		"files_synced", totalSynced)
}

// triggerDelayedRebalance is called when the rebalance timer fires after RebalanceDelay.
// This means the node has been down long enough that we should permanently redistribute its data.
func (r *Router) triggerDelayedRebalance(failedNodeID string) {
	r.logger.Info("rebalance timer fired - node still down, triggering permanent rebalance",
		"failed_node", failedNodeID,
		"delay_elapsed", r.config.RebalanceDelay)

	// Clean up timer tracking
	r.failoverTimersMu.Lock()
	delete(r.failoverTimers, failedNodeID)
	// Keep failoverStartTimes for now - needed for recovery
	r.failoverTimersMu.Unlock()

	// Collect all repos for rebalancing
	r.mu.RLock()
	allRepos := make([]string, 0, len(r.ingestedRepos))
	for storageID := range r.ingestedRepos {
		allRepos = append(allRepos, storageID)
	}
	r.mu.RUnlock()

	r.logger.Info("triggering permanent rebalance for all repositories",
		"failed_node", failedNodeID,
		"repo_count", len(allRepos))

	for _, storageID := range allRepos {
		go r.rebalanceRepository(storageID)
	}
}

// cancelFailoverTimer cancels the pending rebalance timer for a node.
// Called when a node recovers before the timer fires.
// Returns true if a timer was cancelled (node was in failover state).
func (r *Router) cancelFailoverTimer(nodeID string) bool {
	r.failoverTimersMu.Lock()
	defer r.failoverTimersMu.Unlock()

	timer, exists := r.failoverTimers[nodeID]
	if !exists {
		return false
	}

	timer.Stop()
	delete(r.failoverTimers, nodeID)
	r.logger.Info("cancelled rebalance timer - node recovered",
		"node_id", nodeID)
	return true
}

// getReposIngestedDuringOutage returns repos that were ingested while a node was down.
// These repos need to be synced to the returning node.
func (r *Router) getReposIngestedDuringOutage(nodeID string) []string {
	r.failoverTimersMu.Lock()
	failoverStart, wasDown := r.failoverStartTimes[nodeID]
	r.failoverTimersMu.Unlock()

	if !wasDown {
		return nil
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	var newRepos []string
	for storageID, repo := range r.ingestedRepos {
		if repo.ingestedAt.After(failoverStart) {
			newRepos = append(newRepos, storageID)
		}
	}

	return newRepos
}

// clearFailoverState cleans up all failover tracking for a recovered node.
// Also notifies backup nodes to clear their failover cache.
func (r *Router) clearFailoverState(nodeID string) {
	// Get the backup node before deleting the failover mapping
	backupNodeID, hadFailover := r.failoverMap.LoadAndDelete(nodeID)

	r.failoverTimersMu.Lock()
	delete(r.failoverStartTimes, nodeID)
	if timer, exists := r.failoverTimers[nodeID]; exists {
		timer.Stop()
		delete(r.failoverTimers, nodeID)
	}
	r.failoverTimersMu.Unlock()

	// Notify backup nodes to clear their failover cache
	if hadFailover {
		backupID := backupNodeID.(string)
		r.mu.RLock()
		backupState := r.nodes[backupID]
		r.mu.RUnlock()

		if backupState != nil && backupState.client != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, err := backupState.client.ClearFailoverCache(ctx, &pb.ClearFailoverCacheRequest{
				RecoveredNodeId: nodeID,
			})
			cancel()

			if err != nil {
				r.logger.Warn("failed to clear failover cache on backup node",
					"recovered_node", nodeID,
					"backup_node", backupID,
					"error", err)
			} else {
				r.logger.Info("cleared failover cache on backup node",
					"recovered_node", nodeID,
					"backup_node", backupID)
			}
		}
	}
}

// handleEarlyRecovery handles a node that recovered before the rebalance timer fired.
// For repos that existed BEFORE the outage: node still has data, no action needed.
// For repos ingested DURING the outage: node needs to sync them (mark as not onboarded).
func (r *Router) handleEarlyRecovery(nodeID string) {
	// Get repos ingested while this node was down
	newRepos := r.getReposIngestedDuringOutage(nodeID)

	r.logger.Info("handling early node recovery",
		"node_id", nodeID,
		"repos_ingested_during_outage", len(newRepos))

	if len(newRepos) == 0 {
		// No new repos during outage - node has all data, just clear state
		r.clearFailoverState(nodeID)
		r.logger.Info("early recovery complete - no repos to sync",
			"node_id", nodeID)
		return
	}

	// Node needs to sync the repos that were ingested while it was down
	r.logger.Info("node needs to sync repos ingested during outage",
		"node_id", nodeID,
		"repos", newRepos)

	// Get node client
	r.mu.RLock()
	state := r.nodes[nodeID]
	r.mu.RUnlock()

	if state == nil || state.client == nil {
		r.logger.Warn("cannot sync repos - node not available",
			"node_id", nodeID)
		r.clearFailoverState(nodeID)
		return
	}

	// For each new repo, trigger the onboarding/sync process
	// This marks them as not-onboarded so checkAndRecoverNode will sync them
	for _, storageID := range newRepos {
		r.mu.RLock()
		repo, exists := r.ingestedRepos[storageID]
		r.mu.RUnlock()

		if !exists {
			continue
		}

		// Register the repository on the returning node (it doesn't know about it)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, err := state.client.RegisterRepository(ctx, trackedRepoRegisterRequest(storageID, repo))
		cancel()

		if err != nil {
			r.logger.Warn("failed to register repo on recovered node",
				"node_id", nodeID,
				"storage_id", storageID,
				"error", err)
		} else {
			r.logger.Info("registered missing repo on recovered node",
				"node_id", nodeID,
				"storage_id", storageID)
		}
	}

	// Clear failover state
	r.clearFailoverState(nodeID)

	// Trigger checkAndRecoverNode which will handle the actual file sync
	go r.checkAndRecoverNode(nodeID, state)
}

// checkAndRecoverNode verifies node onboarding status and triggers recovery if needed.
// This handles nodes that were offline during repository ingestion.
func (r *Router) checkAndRecoverNode(nodeID string, state *nodeState) {
	// Get cluster's known repositories and snapshot the client reference under
	// the read lock. The goroutine may run after the node has disconnected and
	// state.client set to nil, so we must capture it while holding the lock and
	// guard against a nil value.
	r.mu.RLock()
	clusterRepos := make(map[string]*ingestedRepo)
	for storageID, repo := range r.ingestedRepos {
		clusterRepos[storageID] = repo
	}
	fileCount := state.ownedFilesCount
	nodeClient := state.client
	r.mu.RUnlock()

	if nodeClient == nil {
		r.logger.Debug("skipping checkAndRecoverNode: node client is nil", "node_id", nodeID)
		return
	}

	if len(clusterRepos) == 0 {
		r.logger.Debug("no cluster repositories to check for recovery", "node_id", nodeID)
		return // No repositories to check
	}

	r.logger.Debug("checking node onboarding status",
		"node_id", nodeID,
		"owned_files", fileCount,
		"cluster_repos", len(clusterRepos))

	// Query node's onboarding status
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	statusResp, err := nodeClient.GetOnboardingStatus(ctx, &pb.OnboardingStatusRequest{
		NodeId: nodeID,
	})
	cancel()

	if err != nil {
		r.logger.Warn("failed to get onboarding status",
			"node_id", nodeID,
			"error", err)
		return
	}

	// Check for missing or incomplete repositories
	missingRepos := []string{}
	incompleteRepos := []string{}

	for storageID := range clusterRepos {
		onboarded, exists := statusResp.Repositories[storageID]
		if !exists {
			missingRepos = append(missingRepos, storageID)
		} else if !onboarded {
			incompleteRepos = append(incompleteRepos, storageID)
		}
	}

	if len(missingRepos) > 0 || len(incompleteRepos) > 0 {
		r.logger.Info("detected node needs recovery",
			"node_id", nodeID,
			"missing_repos", len(missingRepos),
			"incomplete_repos", len(incompleteRepos),
			"missing_repo_ids", missingRepos,
			"incomplete_repo_ids", incompleteRepos)

		// Trigger recovery
		r.mu.Lock()
		if !state.onboardRequested {
			state.status = NodeSyncing
			state.onboardRequested = true
			r.mu.Unlock()

			go r.recoverNode(nodeID, missingRepos, incompleteRepos)
		} else {
			r.logger.Debug("recovery already in progress for node", "node_id", nodeID)
			r.mu.Unlock()
		}
	} else {
		r.logger.Debug("node fully onboarded, no recovery needed",
			"node_id", nodeID,
			"repositories", len(clusterRepos))
	}
}

// recoverNode synchronizes missing/incomplete repositories to a node.
// This is the primary recovery mechanism for nodes with missing data.
func (r *Router) recoverNode(nodeID string, missingRepos, incompleteRepos []string) {
	r.logger.Info("starting node recovery",
		"node_id", nodeID,
		"missing_repos", len(missingRepos),
		"incomplete_repos", len(incompleteRepos))

	r.mu.RLock()
	targetState := r.nodes[nodeID]

	// Find source nodes (healthy active nodes with data)
	sourceNodes := make(map[string]*nodeState)
	for nid, ns := range r.nodes {
		if nid != nodeID && ns.info.Healthy && ns.status == NodeActive && ns.ownedFilesCount > 0 {
			sourceNodes[nid] = ns
		}
	}
	r.mu.RUnlock()

	if targetState == nil {
		r.logger.Warn("cannot recover node - target node not found", "node_id", nodeID)
		return
	}

	// If no source nodes available, we can still register repos and let rebalancing handle data
	// This is important when all nodes were offline and come back - they already have their data
	noSourceNodes := len(sourceNodes) == 0
	if noSourceNodes {
		r.logger.Info("no source nodes available for recovery, will register repos and trigger rebalancing",
			"node_id", nodeID,
			"missing_repos", len(missingRepos),
			"incomplete_repos", len(incompleteRepos))
	}

	allReposToRecover := append(missingRepos, incompleteRepos...)
	totalRecovered := int64(0)

	for _, storageID := range allReposToRecover {
		r.logger.Info("recovering repository",
			"node_id", nodeID,
			"storage_id", storageID)

		// Get repository metadata
		r.mu.RLock()
		repoInfo, exists := r.ingestedRepos[storageID]
		r.mu.RUnlock()

		if !exists {
			r.logger.Warn("repository not found in cluster tracking", "storage_id", storageID)
			continue
		}

		// STEP 1: Register repository on target node FIRST
		// This ensures the repo is available even if rebalancing moves files here later
		r.logger.Info("registering repository on recovering node",
			"node_id", nodeID,
			"storage_id", storageID,
			"display_path", repoInfo.repoID,
			"repo_url", repoInfo.repoURL)

		regCtx, regCancel := context.WithTimeout(context.Background(), 10*time.Second)
		regResp, err := targetState.client.RegisterRepository(regCtx, trackedRepoRegisterRequest(storageID, repoInfo))
		regCancel()

		if err != nil {
			r.logger.Error("failed to register repository on recovering node",
				"node_id", nodeID,
				"storage_id", storageID,
				"error", err)
			continue
		}

		r.logger.Info("repository registered on recovering node",
			"node_id", nodeID,
			"storage_id", storageID,
			"success", regResp.Success,
			"message", regResp.Message)

		// If no source nodes, skip file syncing - the node may already have data
		// or rebalancing will handle redistributing files later
		if noSourceNodes {
			r.logger.Info("no source nodes for file sync, marking repository onboarded",
				"node_id", nodeID,
				"storage_id", storageID)
			markCtx, markCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _ = targetState.client.MarkRepositoryOnboarded(markCtx, &pb.MarkRepositoryOnboardedRequest{
				StorageId: storageID,
			})
			markCancel()
			continue
		}

		// STEP 2: Build HRW sharder to determine which files belong to this node
		r.mu.RLock()
		activeNodes := []sharding.Node{}
		for nid, ns := range r.nodes {
			if ns.info.Healthy && ns.status == NodeActive {
				activeNodes = append(activeNodes, sharding.Node{
					ID:      nid,
					Address: ns.info.Address,
					Weight:  ns.info.Weight,
					Healthy: true,
				})
			}
		}
		r.mu.RUnlock()

		sharder := sharding.NewHRW(activeNodes)

		// STEP 3: Stream files from source nodes and sync the ones HRW assigns
		// to this node, in bounded batches.
		repoFilesRecovered := int64(0)
		for sourceID, sourceState := range sourceNodes {
			listCtx, listCancel := context.WithTimeout(context.Background(), 5*time.Minute)
			_, _, err := r.streamAndSyncOwnedFiles(
				listCtx, sourceState.client, sourceID, nodeID, storageID, sharder, targetState.client,
				func(n int64) {
					repoFilesRecovered += n
					totalRecovered += n
				})
			listCancel()
			if err != nil {
				r.logger.Warn("failed to get file list from source node",
					"source_node", sourceID,
					"storage_id", storageID,
					"error", err)
			}
		}

		// STEP 4: If this node owns no files for the repo, just mark onboarded.
		if repoFilesRecovered == 0 {
			r.logger.Info("node does not own any files for this repository, skipping file sync",
				"node_id", nodeID,
				"storage_id", storageID,
				"repo_name", repoInfo.repoID)
			markCtx, markCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _ = targetState.client.MarkRepositoryOnboarded(markCtx, &pb.MarkRepositoryOnboardedRequest{
				StorageId: storageID,
			})
			markCancel()
			continue
		}

		// STEP 6: Mark repository as onboarded (only after successful sync)
		markCtx, markCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err = targetState.client.MarkRepositoryOnboarded(markCtx, &pb.MarkRepositoryOnboardedRequest{
			StorageId: storageID,
		})
		markCancel()

		if err != nil {
			r.logger.Warn("failed to mark repository onboarded after recovery",
				"node_id", nodeID,
				"storage_id", storageID,
				"error", err)
		} else {
			// Mark repository for directory index rebuild (deferred, after recovery completes)
			r.markForIndexRebuild(nodeID, storageID)

			r.logger.Info("repository recovery complete",
				"node_id", nodeID,
				"storage_id", storageID,
				"files_recovered", repoFilesRecovered)
		}
	}

	// Mark node as active again
	r.mu.Lock()
	if state := r.nodes[nodeID]; state != nil {
		state.status = NodeActive
		state.syncProgress = 1.0
		state.onboardRequested = false
		r.version.Add(1) // CRITICAL: Increment version to trigger topology change
	}
	r.mu.Unlock()

	r.logger.Info("node recovery complete",
		"node_id", nodeID,
		"repositories_recovered", len(allReposToRecover),
		"total_files_recovered", totalRecovered)

	// CRITICAL: Trigger rebalancing for ALL repositories after topology change
	// This ensures consistent HRW sharding across all repositories
	r.logger.Info("triggering rebalancing for all repositories after topology change",
		"node_id", nodeID,
		"new_topology_version", r.version.Load())

	r.mu.RLock()
	allRepos := make([]string, 0, len(r.ingestedRepos))
	for storageID := range r.ingestedRepos {
		allRepos = append(allRepos, storageID)
	}
	r.mu.RUnlock()

	// Trigger rebalancing for each repository
	for _, storageID := range allRepos {
		go r.rebalanceRepository(storageID)
	}

	// Trigger directory index rebuilds for repositories that were recovered
	// This is done asynchronously after rebalancing to ensure correctness
	for _, storageID := range allReposToRecover {
		if err := r.triggerIndexRebuild(nodeID, storageID); err != nil {
			r.logger.Warn("failed to trigger index rebuild after recovery",
				"node_id", nodeID,
				"storage_id", storageID,
				"error", err)
		}
	}
}

// onboardNewNode brings a new node into active rotation and rebalances data.
func (r *Router) onboardNewNode(nodeID string) {
	r.logger.Info("starting node onboarding", "node_id", nodeID)

	r.mu.Lock()
	state := r.nodes[nodeID]
	if state == nil {
		r.mu.Unlock()
		return
	}
	state.status = NodeSyncing
	newNode := state
	r.mu.Unlock()

	// Build list of all active nodes (including the new one for HRW calculation)
	r.mu.RLock()
	activeNodes := []sharding.Node{}
	for nid, ns := range r.nodes {
		if ns.info.Healthy {
			activeNodes = append(activeNodes, sharding.Node{
				ID:      nid,
				Address: ns.info.Address,
				Weight:  ns.info.Weight,
				Healthy: ns.info.Healthy,
			})
		}
	}
	r.mu.RUnlock()

	// Create HRW sharder with new topology
	sharder := sharding.NewHRW(activeNodes)

	totalSynced := int64(0)
	totalChecked := int64(0)

	// Discover repositories using majority consensus from all nodes
	repoVotes := make(map[string]int) // repoID -> count of nodes that have it

	r.mu.RLock()
	existingNodes := make(map[string]*nodeState)
	for nid, ns := range r.nodes {
		if nid != nodeID && ns.info.Healthy && ns.status == NodeActive {
			existingNodes[nid] = ns
		}
	}
	totalNodes := len(existingNodes)
	r.mu.RUnlock()

	// Query all existing nodes for their repository lists
	r.logger.Info("discovering repositories via consensus",
		"node_count", totalNodes,
		"new_node", nodeID)

	repoMetadata := make(map[string]*pb.RepositoryRecord)
	var voteMu sync.Mutex
	var voteWG sync.WaitGroup
	voteSem := make(chan struct{}, 6)
	for sourceNodeID, sourceState := range existingNodes {
		sourceNodeID := sourceNodeID
		sourceState := sourceState
		voteWG.Add(1)
		go func() {
			defer voteWG.Done()
			voteSem <- struct{}{}
			defer func() { <-voteSem }()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			records, err := listRepositoryRecords(ctx, sourceState.client, "")
			cancel()
			if err != nil {
				r.logger.Warn("failed to list repositories from node",
					"node", sourceNodeID,
					"error", err)
				return
			}

			voteMu.Lock()
			for _, record := range records {
				if record == nil || record.GetStorageId() == "" {
					continue
				}
				repoVotes[record.GetStorageId()]++
				if _, exists := repoMetadata[record.GetStorageId()]; !exists {
					repoMetadata[record.GetStorageId()] = record
				}
			}
			voteMu.Unlock()
		}()
	}
	voteWG.Wait()

	// Calculate majority threshold (more than 50% of nodes)
	majorityThreshold := (totalNodes / 2) + 1

	// Select repositories that have majority consensus
	repoIDsSet := make(map[string]bool)
	for repoID, votes := range repoVotes {
		if votes >= majorityThreshold {
			repoIDsSet[repoID] = true
			r.logger.Info("repository has majority consensus",
				"repo", repoID,
				"votes", votes,
				"total_nodes", totalNodes,
				"threshold", majorityThreshold)
		} else {
			r.logger.Warn("repository does not have majority consensus, skipping",
				"repo", repoID,
				"votes", votes,
				"total_nodes", totalNodes,
				"threshold", majorityThreshold)
		}
	}

	r.logger.Info("discovered repositories via majority consensus",
		"repo_count", len(repoIDsSet),
		"total_candidates", len(repoVotes))

	// For each repository, redistribute files
	for repoID := range repoIDsSet {
		r.logger.Info("rebalancing repository",
			"repo", repoID,
			"new_node", nodeID)

		// STEP 1: Get repository metadata from router's tracking or query a node
		var repoURL, displayPath, guardianURL string

		r.mu.RLock()
		if repoInfo, ok := r.ingestedRepos[repoID]; ok {
			repoURL = repoInfo.repoURL
			displayPath = repoInfo.repoID // displayPath stored in repoID field
			guardianURL = repoInfo.guardianURL
		}
		r.mu.RUnlock()

		// If not in router memory, use the metadata already returned by the
		// batched node listing instead of one unary RPC per repository.
		if repoURL == "" {
			if record := repoMetadata[repoID]; record != nil {
				repoURL = record.GetSource()
				displayPath = record.GetDisplayPath()
				guardianURL = record.GetGuardianUrl()
			}
		}
		if repoURL == "" {
			for _, sourceState := range existingNodes {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				repoInfo, err := sourceState.client.GetRepositoryInfo(ctx, &pb.GetRepositoryInfoRequest{
					StorageId: repoID,
				})
				cancel()

				if err == nil {
					repoURL = repoInfo.Source
					displayPath = repoInfo.DisplayPath
					guardianURL = repoInfo.GuardianUrl
					r.logger.Info("retrieved repository metadata from node",
						"repo", repoID,
						"display_path", displayPath,
						"repo_url", repoURL)
					break
				}
			}
		}

		if repoURL == "" {
			r.logger.Warn("could not find repository metadata, skipping",
				"repo", repoID)
			continue
		}

		// STEP 2: Register repository on new node before syncing files
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, err := newNode.client.RegisterRepository(ctx, trackedRepoRegisterRequest(repoID, &ingestedRepo{
			repoID:      displayPath,
			repoURL:     repoURL,
			guardianURL: guardianURL,
		}))
		cancel()

		if err != nil {
			r.logger.Error("failed to register repository on new node",
				"node", nodeID,
				"repo", repoID,
				"error", err)
			continue
		}

		r.logger.Info("registered repository on new node",
			"node", nodeID,
			"repo", repoID,
			"display_path", displayPath)

		// STEP 3: Get files from all existing nodes
		r.mu.RLock()
		existingNodes := make(map[string]*nodeState)
		for nid, ns := range r.nodes {
			if nid != nodeID && ns.info.Healthy && ns.status == NodeActive {
				existingNodes[nid] = ns
			}
		}
		r.mu.RUnlock()

		// Stream files from each existing node and sync the ones the new node
		// should own in bounded chunks, so memory stays O(batch) regardless of
		// repository size.
		const syncBatchSize = 5000
		for sourceNodeID := range existingNodes {
			r.mu.RLock()
			sourceState := r.nodes[sourceNodeID]
			r.mu.RUnlock()
			if sourceState == nil || sourceState.client == nil {
				continue
			}

			batch := make([]*pb.FileInfo, 0, syncBatchSize)
			flush := func() {
				if len(batch) == 0 {
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				resp, err := newNode.client.SyncMetadataFromNode(ctx, &pb.SyncMetadataFromNodeRequest{
					SourceNodeId: sourceNodeID,
					TargetNodeId: nodeID,
					Files:        batch,
				})
				cancel()
				if err != nil {
					r.logger.Warn("failed to sync files from source node",
						"source_node", sourceNodeID,
						"file_count", len(batch),
						"error", err)
					return
				}
				totalSynced += resp.FilesSynced
				r.mu.Lock()
				if totalChecked > 0 {
					state.syncProgress = float64(totalSynced) / float64(totalChecked)
				}
				r.mu.Unlock()
				batch = batch[:0]
			}

			streamCtx, streamCancel := context.WithTimeout(context.Background(), 5*time.Minute)
			err := forEachRepositoryFile(streamCtx, sourceState.client, repoID, func(filePath string) error {
				totalChecked++
				key := repoID + ":" + filePath
				targetNode := sharder.GetNode(key)
				if targetNode != nil && targetNode.ID == nodeID {
					batch = append(batch, &pb.FileInfo{StorageId: repoID, FilePath: filePath})
					if len(batch) >= syncBatchSize {
						flush()
					}
				}
				return nil
			})
			streamCancel()
			if err != nil {
				r.logger.Warn("failed to stream file list from node",
					"node", sourceNodeID,
					"repo", repoID,
					"error", err)
			}
			flush()
		}
	}

	r.mu.Lock()
	state.status = NodeActive
	state.syncProgress = 1.0
	r.version.Add(1) // NOW increment version - node is active
	r.mu.Unlock()

	r.logger.Info("node onboarding complete",
		"node_id", nodeID,
		"files_synced", totalSynced,
		"files_checked", totalChecked)

	// CRITICAL: Trigger rebalancing for ALL repositories after new node is active
	// This ensures consistent HRW sharding across all repositories with the new topology
	r.logger.Info("triggering rebalancing for all repositories after node onboarding",
		"node_id", nodeID,
		"new_topology_version", r.version.Load())

	r.mu.RLock()
	allRepos := make([]string, 0, len(r.ingestedRepos))
	for storageID := range r.ingestedRepos {
		allRepos = append(allRepos, storageID)
	}
	r.mu.RUnlock()

	// Trigger rebalancing for each repository
	for _, storageID := range allRepos {
		go r.rebalanceRepository(storageID)
	}
}

// rebalanceRepository redistributes files for a specific repository across all active nodes.
// Uses atomic rebalancing with dual-state period to ensure zero downtime.
func (r *Router) rebalanceRepository(storageID string) {
	r.logger.Info("starting atomic repository rebalancing", "storage_id", storageID)

	r.mu.RLock()
	repo, exists := r.ingestedRepos[storageID]
	r.mu.RUnlock()

	if !exists {
		r.logger.Warn("repository not found for rebalancing", "storage_id", storageID)
		return
	}

	// Check if already rebalancing
	repo.mu.Lock()
	if repo.rebalanceState != RebalanceStateStable {
		r.logger.Info("rebalancing already in progress for repository",
			"storage_id", storageID,
			"state", repo.rebalanceState.String())
		repo.mu.Unlock()
		return
	}

	// Mark as rebalancing
	currentTopology := repo.topologyVersion
	targetTopology := r.version.Load()

	// Check if rebalancing is needed
	if currentTopology == targetTopology {
		r.logger.Debug("repository already using current topology",
			"storage_id", storageID,
			"topology_version", currentTopology)
		repo.mu.Unlock()
		return
	}

	repo.rebalanceState = RebalanceStateRebalancing
	repo.targetTopology = targetTopology
	repo.rebalanceProgress = 0.0
	repo.mu.Unlock()

	r.logger.Info("rebalancing repository",
		"storage_id", storageID,
		"from_topology", currentTopology,
		"to_topology", targetTopology)

	// Build list of all active healthy nodes
	r.mu.RLock()
	activeNodes := make([]sharding.Node, 0, len(r.nodes))
	nodeStates := make(map[string]*nodeState)
	for nodeID, state := range r.nodes {
		// Require a live client: statically registered nodes are Active before
		// the health check connects them, and this loop dereferences the client.
		if state.info.Healthy && state.status == NodeActive && state.client != nil {
			activeNodes = append(activeNodes, sharding.Node{
				ID:      state.info.NodeId,
				Address: state.info.Address,
				Weight:  state.info.Weight,
				Healthy: true,
			})
			nodeStates[nodeID] = state
		}
	}
	r.mu.RUnlock()

	// Capture topology snapshots for old and new versions
	// This allows getNodeForTopologyVersion to route correctly during rebalancing
	r.topologySnapshotsMu.Lock()
	if _, exists := r.topologySnapshots[currentTopology]; !exists {
		// Capture old topology snapshot (if not already captured)
		r.topologySnapshots[currentTopology] = make([]sharding.Node, len(activeNodes))
		copy(r.topologySnapshots[currentTopology], activeNodes)
	}
	if _, exists := r.topologySnapshots[targetTopology]; !exists {
		// Capture new topology snapshot
		r.topologySnapshots[targetTopology] = make([]sharding.Node, len(activeNodes))
		copy(r.topologySnapshots[targetTopology], activeNodes)
	}
	r.topologySnapshotsMu.Unlock()

	if len(activeNodes) < 1 {
		r.logger.Warn("not enough nodes for rebalancing", "active_nodes", len(activeNodes))
		repo.mu.Lock()
		repo.rebalanceState = RebalanceStateStable
		repo.mu.Unlock()
		return
	}

	// Create HRW sharder with current topology
	sharder := sharding.NewHRW(activeNodes)

	// PHASE 1+2: stream each source node's file list and copy the files that
	// must move to their new owner in bounded batches. Confirmed copies are
	// recorded to a temp plan for later cleanup, so peak memory is O(batch)
	// instead of O(repository).
	const syncBatchSize = 2000
	plan, planErr := newRebalanceMovePlan()
	if planErr != nil {
		r.logger.Warn("failed to create rebalance move plan; source cleanup will be skipped",
			"storage_id", storageID, "error", planErr)
		plan = nil
	}
	if plan != nil {
		defer plan.close()
	}

	var filesChecked, filesMoved, filesToMove int64
	attemptedTargets := make(map[string]bool)
	planRecordErrored := false

	flushBatch := func(sourceNodeID, targetNodeID string, batch []*pb.FileInfo) {
		if len(batch) == 0 {
			return
		}
		targetState := nodeStates[targetNodeID]
		if targetState == nil || targetState.client == nil {
			r.logger.Warn("target node unavailable during rebalancing",
				"target_node", targetNodeID, "storage_id", storageID)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		resp, err := targetState.client.SyncMetadataFromNode(ctx, &pb.SyncMetadataFromNodeRequest{
			SourceNodeId: sourceNodeID,
			TargetNodeId: targetNodeID,
			Files:        batch,
		})
		cancel()
		if err != nil {
			r.logger.Warn("failed to copy files during rebalancing",
				"from", sourceNodeID, "to", targetNodeID,
				"file_count", len(batch), "error", err)
			return
		}
		filesMoved += resp.FilesSynced
		// Only a fully-confirmed batch is eligible for source deletion. A
		// partial sync must never trigger deletion (data-loss guard).
		if !resp.Success || resp.FilesSynced != int64(len(batch)) {
			r.logger.Warn("rebalancing sync incomplete, source copies retained",
				"from", sourceNodeID, "to", targetNodeID,
				"synced", resp.FilesSynced, "total", len(batch), "success", resp.Success)
			return
		}
		if plan != nil && !planRecordErrored {
			for _, f := range batch {
				if err := plan.record(rebalanceMoveEntry{
					From: sourceNodeID, To: targetNodeID, Path: f.GetFilePath(),
				}); err != nil {
					r.logger.Warn("failed to record rebalance move; source cleanup will be skipped",
						"storage_id", storageID, "error", err)
					planRecordErrored = true
					break
				}
			}
		}
	}

	nodesProcessed := 0
	for sourceNodeID := range nodeStates {
		r.mu.RLock()
		sourceState := r.nodes[sourceNodeID]
		r.mu.RUnlock()
		if sourceState == nil || sourceState.client == nil {
			continue
		}

		batches := make(map[string][]*pb.FileInfo)
		streamCtx, streamCancel := context.WithTimeout(context.Background(), 5*time.Minute)
		err := forEachRepositoryFile(streamCtx, sourceState.client, storageID, func(filePath string) error {
			filesChecked++
			targetNode := sharder.GetNode(storageID + ":" + filePath)
			if targetNode == nil {
				r.logger.Warn("no target node for file", "file", filePath)
				return nil
			}
			if targetNode.ID == sourceNodeID {
				return nil
			}
			filesToMove++
			attemptedTargets[targetNode.ID] = true
			batch := append(batches[targetNode.ID], &pb.FileInfo{StorageId: storageID, FilePath: filePath})
			batches[targetNode.ID] = batch
			if len(batch) >= syncBatchSize {
				flushBatch(sourceNodeID, targetNode.ID, batch)
				batches[targetNode.ID] = nil
			}
			return nil
		})
		streamCancel()
		if err != nil {
			r.logger.Warn("failed to get file list during rebalancing",
				"node", sourceNodeID, "storage_id", storageID, "error", err)
		}
		for targetNodeID, batch := range batches {
			flushBatch(sourceNodeID, targetNodeID, batch)
		}

		nodesProcessed++
		repo.mu.Lock()
		repo.rebalanceProgress = 0.9 * float64(nodesProcessed) / float64(len(nodeStates))
		repo.mu.Unlock()
	}

	if planRecordErrored && plan != nil {
		// The move plan is incomplete; skip cleanup rather than risk deleting
		// source copies that were never confirmed on the target.
		plan.remove()
		plan = nil
	}

	r.logger.Info("files routed during rebalancing",
		"storage_id", storageID,
		"files_checked", filesChecked,
		"files_to_move", filesToMove,
		"files_moved", filesMoved)

	// Mark target nodes that received files for directory index rebuild.
	for nodeID := range attemptedTargets {
		r.markForIndexRebuild(nodeID, storageID)
	}

	// PHASE 3: Dual-active period (both old and new locations valid)
	r.logger.Info("entering dual-active period",
		"storage_id", storageID,
		"files_moved", filesMoved)

	repo.mu.Lock()
	repo.rebalanceState = RebalanceStateDualActive
	repo.rebalanceProgress = 0.95
	repo.mu.Unlock()

	// Grace period for clients to refresh routing
	time.Sleep(30 * time.Second)

	// PHASE 4: Atomic switchover
	repo.mu.Lock()
	repo.topologyVersion = targetTopology
	repo.rebalanceState = RebalanceStateStable
	repo.rebalanceProgress = 1.0
	repo.mu.Unlock()

	r.logger.Info("rebalancing complete, topology switched",
		"storage_id", storageID,
		"new_topology", targetTopology,
		"files_moved", filesMoved)

	// PHASE 5: Trigger directory index rebuild (async, non-blocking)
	r.pendingIndexRebuildsMu.Lock()
	pendingRebuilds := make(map[string]map[string]bool)
	for nodeID, storageIDs := range r.pendingIndexRebuilds {
		pendingRebuilds[nodeID] = make(map[string]bool)
		for sid := range storageIDs {
			pendingRebuilds[nodeID][sid] = true
		}
	}
	r.pendingIndexRebuildsMu.Unlock()

	// Trigger rebuilds asynchronously
	for nodeID, storageIDs := range pendingRebuilds {
		for sid := range storageIDs {
			if sid != storageID {
				continue // Only rebuild this repository
			}
			go func(nid, sid string) {
				if err := r.triggerIndexRebuild(nid, sid); err != nil {
					r.logger.Warn("index rebuild failed",
						"node_id", nid,
						"storage_id", sid,
						"error", err)
				} else {
					// Remove from pending on success
					r.pendingIndexRebuildsMu.Lock()
					if r.pendingIndexRebuilds[nid] != nil {
						delete(r.pendingIndexRebuilds[nid], sid)
						if len(r.pendingIndexRebuilds[nid]) == 0 {
							delete(r.pendingIndexRebuilds, nid)
						}
					}
					r.pendingIndexRebuildsMu.Unlock()
				}
			}(nodeID, sid)
		}
	}

	// PHASE 6: Cleanup old locations (async, best effort). Only files confirmed
	// copied to their new home are eligible for deletion.
	go r.cleanupOldFileLocations(storageID, plan)
}

// rebalanceCleanupGracePeriod is how long source copies are retained after the
// topology switch before cleanup deletes them. Atomic so a background cleanup
// goroutine can read it while tests shorten it.
var rebalanceCleanupGracePeriod int64 = int64(5 * time.Minute)

// rebalanceMoveEntry records one file that was copied to a new owner and must
// be deleted from its old owner after the grace period.
type rebalanceMoveEntry struct {
	From string `json:"from"`
	To   string `json:"to"`
	Path string `json:"path"`
}

// rebalanceMovePlan is a temp-file-backed append-only log of confirmed moves.
// Keeping it on disk bounds rebalance memory to O(batch) instead of O(repo).
type rebalanceMovePlan struct {
	path string
	file *os.File
	enc  *json.Encoder
}

func newRebalanceMovePlan() (*rebalanceMovePlan, error) {
	f, err := os.CreateTemp("", "monofs-rebalance-*.jsonl")
	if err != nil {
		return nil, err
	}
	return &rebalanceMovePlan{path: f.Name(), file: f, enc: json.NewEncoder(f)}, nil
}

func (p *rebalanceMovePlan) record(e rebalanceMoveEntry) error {
	return p.enc.Encode(e)
}

func (p *rebalanceMovePlan) close() {
	if p.file != nil {
		p.file.Close()
		p.file = nil
	}
}

func (p *rebalanceMovePlan) remove() {
	os.Remove(p.path)
}

// cleanupOldFileLocations removes files from old locations after rebalancing.
// It streams the move plan from disk so memory stays bounded regardless of
// repository size. It runs ONLY after rebalancing (not during recovery) to
// avoid data loss, and only deletes files whose copy to the new owner was
// fully confirmed.
func (r *Router) cleanupOldFileLocations(storageID string, plan *rebalanceMovePlan) {
	if plan == nil {
		return
	}
	defer plan.remove()

	// Wait for the dual-active / grace period so clients refresh routing.
	gracePeriod := time.Duration(atomic.LoadInt64(&rebalanceCleanupGracePeriod))
	if gracePeriod > 0 {
		time.Sleep(gracePeriod)
	}

	r.mu.RLock()
	nodeStates := make(map[string]*nodeState)
	for nodeID, state := range r.nodes {
		nodeStates[nodeID] = state
	}
	r.mu.RUnlock()

	f, err := os.Open(plan.path)
	if err != nil {
		r.logger.Warn("failed to open rebalance move plan for cleanup",
			"storage_id", storageID, "error", err)
		return
	}
	defer f.Close()

	r.logger.Info("starting cleanup of old file locations after rebalancing",
		"storage_id", storageID, "grace_period", gracePeriod)

	deletedCount := 0
	failedCount := 0
	skippedCount := 0
	deletedPerNode := make(map[string]int)

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		var entry rebalanceMoveEntry
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			continue
		}
		sourceState := nodeStates[entry.From]
		if sourceState == nil || sourceState.client == nil {
			r.logger.Warn("source node not available for cleanup",
				"file", entry.Path, "source_node", entry.From, "storage_id", storageID)
			skippedCount++
			continue
		}

		// Delete old copy from source node.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		resp, err := sourceState.client.DeleteFile(ctx, &pb.DeleteFileRequest{
			StorageId: storageID,
			FilePath:  entry.Path,
		})
		cancel()

		if err != nil {
			r.logger.Warn("failed to delete old file copy",
				"file", entry.Path, "source_node", entry.From,
				"target_node", entry.To, "storage_id", storageID, "error", err)
			failedCount++
		} else if !resp.Success {
			r.logger.Warn("failed to delete old file copy (server error)",
				"file", entry.Path, "source_node", entry.From,
				"target_node", entry.To, "storage_id", storageID, "message", resp.Message)
			failedCount++
		} else {
			deletedCount++
			deletedPerNode[entry.From]++
			if deletedCount%1000 == 0 {
				r.logger.Info("cleanup progress",
					"storage_id", storageID,
					"deleted", deletedCount,
					"failed", failedCount,
					"skipped", skippedCount,
					"deleted_per_node", deletedPerNode)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		r.logger.Warn("error reading rebalance move plan", "storage_id", storageID, "error", err)
	}

	total := deletedCount + failedCount + skippedCount
	r.logger.Info("rebalancing cleanup complete",
		"storage_id", storageID,
		"files_deleted", deletedCount,
		"files_failed", failedCount,
		"files_skipped", skippedCount,
		"total_files", total,
		"deleted_per_node", deletedPerNode)

	if failedCount > 0 && total > 0 && float64(failedCount)/float64(total) > 0.1 {
		r.logger.Warn("significant number of files failed to delete during cleanup",
			"storage_id", storageID,
			"failed_percentage", float64(failedCount)/float64(total)*100)
	}
}

// ============================================================================
// Client Registration and Lifecycle Management
// ============================================================================

// RegisterClient registers a new FUSE client with the router
func (r *Router) RegisterClient(ctx context.Context, req *pb.RegisterClientRequest) (*pb.RegisterClientResponse, error) {
	if req.ClientId == "" {
		return &pb.RegisterClientResponse{
			Success: false,
			Message: "client_id is required",
		}, nil
	}

	// Registration establishes a principal and, for guardian clients, the
	// token used for later managed-path writes. The caller-supplied principal
	// and role are therefore security-sensitive: derive them from the verified
	// bearer identity and only let break-glass/admin callers assert another
	// principal (for example Guardian's "guardiand" control-plane id).
	caller, _ := authz.IdentityFromContext(ctx)
	if caller.IsAnonymous() {
		return nil, status.Error(codes.PermissionDenied, "client registration requires an authenticated identity")
	}
	callerPrincipalID := strings.TrimSpace(caller.PrincipalID())
	if callerPrincipalID == "" {
		return nil, status.Error(codes.PermissionDenied, "client registration requires a verified principal")
	}
	callerIsAdmin := r.accessAdmin(caller)

	r.clientsMu.Lock()
	defer r.clientsMu.Unlock()

	// Handle clients that participate in managed-path auth.
	if req.GuardianConfig != nil {
		if req.GuardianConfig.AuthToken == "" {
			return &pb.RegisterClientResponse{
				Success: false,
				Message: "guardian_config with auth_token is required",
			}, nil
		}
		principalID := callerPrincipalID
		requestedPrincipalID := strings.TrimSpace(req.GuardianConfig.GetPrincipalId())
		switch {
		case requestedPrincipalID == "" || requestedPrincipalID == principalID:
			// Use the verified identity.
		case callerIsAdmin:
			// Break-glass/admin identities may assert known control-plane
			// principals (Guardian's registrations and the seeded
			// control-plane id).
			principalID = requestedPrincipalID
		case requestedPrincipalID == GuardianControlPlanePrincipalID:
			return nil, status.Errorf(codes.PermissionDenied,
				"principal %q may only be asserted by a break-glass or admin identity", requestedPrincipalID)
		}
		// A caller-supplied role is untrusted. Only admins may choose it;
		// everyone else is registered as a viewer.
		role := string(authz.RoleViewer)
		if callerIsAdmin {
			if requestedRole := strings.TrimSpace(req.GuardianConfig.GetRole()); requestedRole != "" {
				role = requestedRole
			} else {
				role = inferGuardianPrincipalRole(principalID)
			}
		}
		displayName := strings.TrimSpace(req.GuardianConfig.GetDisplayName())
		if displayName == "" {
			displayName = principalID
		}
		if strings.HasPrefix(req.ClientId, "guardian-") {
			r.guardianClientsMu.Lock()
			r.guardianClients[req.ClientId] = &guardianClientState{
				clientID:      req.ClientId,
				principalID:   principalID,
				role:          role,
				displayName:   displayName,
				baseURL:       req.GuardianConfig.BaseUrl,
				authToken:     req.GuardianConfig.AuthToken,
				lastHeartbeat: time.Now(),
			}
			r.guardianClientsMu.Unlock()
			r.logger.Info("guardian client registered",
				"client_id", req.ClientId,
				"principal_id", principalID,
				"base_url", req.GuardianConfig.BaseUrl)
		}
		if _, err := r.guardianPrincipals.upsertConnectedClient(principalID, req.GuardianConfig.AuthToken, role, displayName, req.GuardianConfig.BaseUrl); err != nil {
			r.logger.Warn("failed to persist guardian principal",
				"client_id", req.ClientId,
				"principal_id", principalID,
				"error", err)
		}
	} else if strings.HasPrefix(req.ClientId, "guardian-") {
		return &pb.RegisterClientResponse{
			Success: false,
			Message: "guardian_config with auth_token required for guardian-* clients",
		}, nil
	}

	// Check if client already exists (reconnection)
	if existing, ok := r.clients[req.ClientId]; ok {
		existing.mu.Lock()
		existing.info.MountPoint = req.MountPoint
		existing.info.Hostname = req.Hostname
		existing.info.Writable = req.Writable
		existing.info.Version = req.Version
		existing.info.State = pb.ClientState_CLIENT_CONNECTED
		existing.lastHeartbeat = time.Now()
		existing.mu.Unlock()

		r.logger.Info("client reconnected",
			"client_id", req.ClientId,
			"hostname", req.Hostname,
			"mount_point", req.MountPoint)

		return &pb.RegisterClientResponse{
			Success:             true,
			Message:             "reconnected",
			HeartbeatIntervalMs: 30000, // 30 seconds
		}, nil
	}

	// Create new client state
	now := time.Now()
	state := &clientState{
		info: &pb.ClientInfo{
			ClientId:        req.ClientId,
			MountPoint:      req.MountPoint,
			Hostname:        req.Hostname,
			Writable:        req.Writable,
			Version:         req.Version,
			State:           pb.ClientState_CLIENT_CONNECTED,
			ConnectedAt:     now.Unix(),
			LastHeartbeat:   now.Unix(),
			OperationsCount: 0,
			BytesRead:       0,
		},
		lastHeartbeat:   now,
		operationsCount: 0,
		bytesRead:       0,
	}

	r.clients[req.ClientId] = state

	r.logger.Info("client registered",
		"client_id", req.ClientId,
		"hostname", req.Hostname,
		"mount_point", req.MountPoint,
		"writable", req.Writable,
		"version", req.Version,
		"total_clients", len(r.clients))

	return &pb.RegisterClientResponse{
		Success:             true,
		Message:             "registered",
		HeartbeatIntervalMs: 30000, // 30 seconds
	}, nil
}

// UnregisterClient removes a FUSE client from the router
func (r *Router) UnregisterClient(ctx context.Context, req *pb.UnregisterClientRequest) (*pb.UnregisterClientResponse, error) {
	if req.ClientId == "" {
		return &pb.UnregisterClientResponse{
			Success: false,
			Message: "client_id is required",
		}, nil
	}

	r.clientsMu.Lock()
	defer r.clientsMu.Unlock()

	state, ok := r.clients[req.ClientId]
	if !ok {
		return &pb.UnregisterClientResponse{
			Success: true,
			Message: "client not found (already unregistered)",
		}, nil
	}

	// Log final stats
	state.mu.RLock()
	opsCount := state.operationsCount
	bytesRead := state.bytesRead
	connectedAt := time.Unix(state.info.ConnectedAt, 0)
	state.mu.RUnlock()

	duration := time.Since(connectedAt)

	delete(r.clients, req.ClientId)

	// Remove from guardian clients if applicable
	if strings.HasPrefix(req.ClientId, "guardian-") {
		r.guardianClientsMu.Lock()
		delete(r.guardianClients, req.ClientId)
		r.guardianClientsMu.Unlock()
		r.logger.Info("guardian client unregistered", "client_id", req.ClientId)
	}

	r.logger.Info("client unregistered",
		"client_id", req.ClientId,
		"reason", req.Reason,
		"session_duration", duration.String(),
		"total_operations", opsCount,
		"total_bytes_read", bytesRead,
		"remaining_clients", len(r.clients))

	return &pb.UnregisterClientResponse{
		Success: true,
		Message: "unregistered",
	}, nil
}

// ClientHeartbeat updates client state and metrics
func (r *Router) ClientHeartbeat(ctx context.Context, req *pb.ClientHeartbeatRequest) (*pb.ClientHeartbeatResponse, error) {
	if req.ClientId == "" {
		return &pb.ClientHeartbeatResponse{
			Success: false,
			Message: "client_id is required",
		}, nil
	}

	r.clientsMu.RLock()
	state, ok := r.clients[req.ClientId]
	r.clientsMu.RUnlock()

	if !ok {
		// Client not registered - tell it to re-register
		return &pb.ClientHeartbeatResponse{
			Success:        false,
			Message:        "client not registered",
			ShouldRegister: true,
		}, nil
	}

	now := time.Now()

	state.mu.Lock()
	state.lastHeartbeat = now
	state.operationsCount = req.OperationsCount
	state.bytesRead = req.BytesRead
	state.errorsCount = req.ErrorsCount
	state.info.LastHeartbeat = now.Unix()
	state.info.OperationsCount = req.OperationsCount
	state.info.BytesRead = req.BytesRead
	state.info.ErrorsCount = req.ErrorsCount
	state.info.State = pb.ClientState_CLIENT_CONNECTED
	state.mu.Unlock()

	if strings.HasPrefix(req.ClientId, "guardian-") {
		r.guardianClientsMu.Lock()
		if guardianState, ok := r.guardianClients[req.ClientId]; ok {
			guardianState.lastHeartbeat = now
		}
		r.guardianClientsMu.Unlock()
	}

	return &pb.ClientHeartbeatResponse{
		Success: true,
		Message: "heartbeat received",
	}, nil
}

// ListClients returns information about all connected clients
func (r *Router) ListClients(ctx context.Context, req *pb.ListClientsRequest) (*pb.ListClientsResponse, error) {
	r.clientsMu.RLock()
	defer r.clientsMu.RUnlock()

	clients := make([]*pb.ClientInfo, 0, len(r.clients))
	now := time.Now()

	for _, state := range r.clients {
		state.mu.RLock()
		// Create a copy of the info
		info := &pb.ClientInfo{
			ClientId:        state.info.ClientId,
			MountPoint:      state.info.MountPoint,
			Hostname:        state.info.Hostname,
			Writable:        state.info.Writable,
			Version:         state.info.Version,
			State:           state.info.State,
			ConnectedAt:     state.info.ConnectedAt,
			LastHeartbeat:   state.info.LastHeartbeat,
			OperationsCount: state.operationsCount,
			BytesRead:       state.bytesRead,
			ErrorsCount:     state.errorsCount,
		}

		// Update state based on heartbeat freshness
		lastHB := time.Unix(state.info.LastHeartbeat, 0)
		if now.Sub(lastHB) > 60*time.Second {
			info.State = pb.ClientState_CLIENT_STALE
		}

		state.mu.RUnlock()
		clients = append(clients, info)
	}

	return &pb.ListClientsResponse{
		Clients: clients,
	}, nil
}

// cleanupStaleClients periodically removes clients that haven't sent heartbeats
func (r *Router) cleanupStaleClients() {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	staleThreshold := 60 * time.Second // Mark as stale after 60s
	removeThreshold := 5 * time.Minute // Remove after 5 minutes

	for {
		select {
		case <-r.stopClients:
			return
		case <-ticker.C:
			r.cleanupStaleClientsOnce(staleThreshold, removeThreshold)
		}
	}
}

func (r *Router) cleanupStaleClientsOnce(staleThreshold, removeThreshold time.Duration) {
	now := time.Now()
	var toRemove []string
	var staleCount int

	r.clientsMu.RLock()
	for clientID, state := range r.clients {
		state.mu.RLock()
		lastHB := state.lastHeartbeat
		currentState := state.info.State
		state.mu.RUnlock()

		elapsed := now.Sub(lastHB)

		if elapsed > removeThreshold {
			toRemove = append(toRemove, clientID)
		} else if elapsed > staleThreshold && currentState == pb.ClientState_CLIENT_CONNECTED {
			// Mark as stale
			state.mu.Lock()
			state.info.State = pb.ClientState_CLIENT_STALE
			state.mu.Unlock()
			staleCount++
		}
	}
	r.clientsMu.RUnlock()

	// Remove timed-out clients
	if len(toRemove) > 0 {
		r.clientsMu.Lock()
		for _, clientID := range toRemove {
			if state, ok := r.clients[clientID]; ok {
				state.mu.RLock()
				r.logger.Warn("removing stale client",
					"client_id", clientID,
					"hostname", state.info.Hostname,
					"last_heartbeat", state.lastHeartbeat.Format(time.RFC3339))
				state.mu.RUnlock()
				delete(r.clients, clientID)
			}
			// Also remove from guardian clients if applicable
			if strings.HasPrefix(clientID, "guardian-") {
				r.guardianClientsMu.Lock()
				if _, ok := r.guardianClients[clientID]; ok {
					delete(r.guardianClients, clientID)
					r.logger.Info("removed stale guardian client", "client_id", clientID)
				}
				r.guardianClientsMu.Unlock()
			}
		}
		r.clientsMu.Unlock()
	}

	if len(toRemove) > 0 || staleCount > 0 {
		r.logger.Debug("client cleanup completed",
			"removed", len(toRemove),
			"marked_stale", staleCount)
	}
}

// GetClientCount returns the number of connected clients (for dashboard)
func (r *Router) GetClientCount() int {
	r.clientsMu.RLock()
	defer r.clientsMu.RUnlock()
	return len(r.clients)
}

// isGuardianVisible reports whether Guardian namespaces should be exposed to clients.
// Guardian visibility is no longer gated on a connected guardian-* UI client.
func (r *Router) isGuardianVisible() bool {
	return true
}

// validateGuardianToken checks if the given token matches a persistent or connected guardian principal.
// Returns the matching principal ID and true if valid, or empty string and false if not.
func (r *Router) validateGuardianToken(token string) (string, bool) {
	if principal, ok := r.authenticateGuardianToken(token); ok {
		return principal.PrincipalID, true
	}
	return "", false
}

func (r *Router) authenticateGuardianToken(token string) (*guardianPrincipal, bool) {
	if r.guardianPrincipals != nil {
		// Prefer the seeded control-plane principal so the operator token
		// resolves to a deterministic, fully-authorized identity even when
		// several registered principals share the same token.
		if principal, ok := r.guardianPrincipals.validateTokenForPrincipal(token, GuardianControlPlanePrincipalID); ok {
			return principal, true
		}
		if principal, ok := r.guardianPrincipals.validateToken(token); ok {
			return principal, true
		}
	}

	r.guardianClientsMu.RLock()
	defer r.guardianClientsMu.RUnlock()
	for clientID, state := range r.guardianClients {
		if state.authToken == token {
			principalID := state.principalID
			if principalID == "" {
				principalID = clientID
			}
			role := state.role
			if role == "" {
				role = inferGuardianPrincipalRole(principalID)
			}
			displayName := state.displayName
			if displayName == "" {
				displayName = principalID
			}
			return &guardianPrincipal{
				PrincipalID: principalID,
				Role:        role,
				DisplayName: displayName,
				BaseURL:     state.baseURL,
			}, true
		}
	}
	return nil, false
}

func (r *Router) authenticateGuardianMutation(token string, mutationCtx *pb.GuardianMutationContext) (*guardianPrincipal, bool) {
	if mutationCtx != nil {
		requestedPrincipalID := strings.TrimSpace(mutationCtx.GetPrincipalId())
		if requestedPrincipalID != "" {
			if r.guardianPrincipals != nil {
				if principal, ok := r.guardianPrincipals.validateTokenForPrincipal(token, requestedPrincipalID); ok {
					return principal, true
				}
			}

			r.guardianClientsMu.RLock()
			for clientID, state := range r.guardianClients {
				if state.authToken != token {
					continue
				}
				principalID := state.principalID
				if principalID == "" {
					principalID = clientID
				}
				if principalID != requestedPrincipalID {
					continue
				}
				role := state.role
				if role == "" {
					role = inferGuardianPrincipalRole(principalID)
				}
				displayName := state.displayName
				if displayName == "" {
					displayName = principalID
				}
				r.guardianClientsMu.RUnlock()
				return &guardianPrincipal{
					PrincipalID: principalID,
					Role:        role,
					DisplayName: displayName,
					BaseURL:     state.baseURL,
				}, true
			}
			r.guardianClientsMu.RUnlock()
			// Guardian's own components claim principal ids such as
			// "guardiand" or "guardian-repo-import" that are not client
			// registrations. The seeded operator (break-glass) token is
			// trusted for guardian mutations under any claimed id; the token
			// owner's identity is returned so authorization and audit use it.
			if r.guardianPrincipals != nil {
				if principal, ok := r.guardianPrincipals.validateTokenForPrincipal(token, GuardianControlPlanePrincipalID); ok {
					return principal, true
				}
			}
			return nil, false
		}
	}

	return r.authenticateGuardianToken(token)
}

// getGuardianBaseURL returns the base URL for a guardian client.
func (r *Router) getGuardianBaseURL(clientID string) string {
	r.guardianClientsMu.RLock()
	defer r.guardianClientsMu.RUnlock()
	if state, ok := r.guardianClients[clientID]; ok {
		return state.baseURL
	}
	return ""
}

// isGuardianRepo returns true if the given display path is a guardian partition.
func (r *Router) isGuardianRepo(displayPath string) bool {
	return displayPath == "guardian-system" || strings.HasPrefix(displayPath, "guardian/")
}

// GetClientStats returns aggregated client statistics for the performance page
func (r *Router) GetClientStats() (total int, connected int, stale int, totalOps int64, totalBytes int64) {
	r.clientsMu.RLock()
	defer r.clientsMu.RUnlock()

	for _, state := range r.clients {
		state.mu.RLock()
		total++
		switch state.info.State {
		case pb.ClientState_CLIENT_CONNECTED:
			connected++
		case pb.ClientState_CLIENT_STALE:
			stale++
		}
		totalOps += state.operationsCount
		totalBytes += state.bytesRead
		state.mu.RUnlock()
	}

	return
}

// RequestFailover handles graceful node shutdown by redistributing its responsibilities
func (r *Router) RequestFailover(ctx context.Context, req *pb.FailoverRequest) (*pb.FailoverResponse, error) {
	sourceNodeID := req.SourceNodeId

	// Check if cluster is in drain mode
	if r.IsDrained() {
		r.logger.Info("ignoring failover request - cluster is in drain mode",
			"source_node", sourceNodeID)
		return &pb.FailoverResponse{
			Success: false,
			Message: "cluster is in drain mode - failover disabled",
		}, nil
	}

	r.logger.Info("received failover request", "source_node", sourceNodeID)

	r.mu.Lock()
	sourceNode, exists := r.nodes[sourceNodeID]
	if !exists {
		r.mu.Unlock()
		return &pb.FailoverResponse{
			Success: false,
			Message: fmt.Sprintf("source node %s not found", sourceNodeID),
		}, nil
	}

	// Find a healthy node to take over
	var targetNode *nodeState
	var targetNodeID string
	minLoad := int64(^uint64(0) >> 1) // max int64

	for nodeID, node := range r.nodes {
		if nodeID == sourceNodeID || !node.info.Healthy {
			continue
		}
		// Select node with minimum load (owned files)
		if node.ownedFilesCount < minLoad {
			minLoad = node.ownedFilesCount
			targetNode = node
			targetNodeID = nodeID
		}
	}

	if targetNode == nil {
		r.mu.Unlock()
		return &pb.FailoverResponse{
			Success: false,
			Message: "no healthy nodes available for failover",
		}, nil
	}

	r.logger.Info("selected failover target",
		"source_node", sourceNodeID,
		"target_node", targetNodeID,
		"target_load", minLoad)

	// Mark source node as unhealthy immediately
	sourceNode.info.Healthy = false
	sourceNode.status = NodeStaging // Remove from active pool

	// Track the failover relationship
	if targetNode.backingUpNodes == nil {
		targetNode.backingUpNodes = []string{}
	}
	targetNode.backingUpNodes = append(targetNode.backingUpNodes, sourceNodeID)

	// Store failover mapping
	r.failoverMap.Store(sourceNodeID, targetNodeID)

	// Track when failure started
	r.failoverTimersMu.Lock()
	r.failoverStartTimes[sourceNodeID] = time.Now()

	// For graceful failover (planned restart), use shorter delay
	// The node is intentionally leaving, so we expect a quick return
	delay := r.config.GracefulFailoverDelay
	if existingTimer, exists := r.failoverTimers[sourceNodeID]; exists {
		existingTimer.Stop()
	}
	r.failoverTimers[sourceNodeID] = time.AfterFunc(delay, func() {
		r.triggerDelayedRebalance(sourceNodeID)
	})
	r.failoverTimersMu.Unlock()

	// Increment cluster version to trigger client topology refresh
	r.version.Add(1)

	r.mu.Unlock()

	r.logger.Info("graceful failover initiated",
		"source_node", sourceNodeID,
		"target_node", targetNodeID,
		"rebalance_delay", delay,
		"topology_version", r.version.Load())

	// Target node already has replica data (from ingestion), so it can serve immediately
	// Mark target as active - no sync needed since replicas were populated during ingestion
	r.mu.Lock()
	if target, exists := r.nodes[targetNodeID]; exists {
		target.status = NodeActive
		target.syncProgress = 1.0
	}
	r.mu.Unlock()

	return &pb.FailoverResponse{
		Success:      true,
		TargetNodeId: targetNodeID,
		Message:      fmt.Sprintf("graceful failover to node %s, rebalance in %v if not recovered", targetNodeID, delay),
	}, nil
}
