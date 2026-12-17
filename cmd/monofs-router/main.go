// MonoFS Router - Cluster topology coordinator
package main

import (
	"context"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/pqcrypto"
	"github.com/radryc/monofs/internal/router"
	"github.com/radryc/monofs/internal/sqlfederation"
	"github.com/radryc/monofs/internal/storage"
	filestorage "github.com/radryc/monofs/internal/storage/file"
	gitstorage "github.com/radryc/monofs/internal/storage/git"
	"github.com/radryc/monofs/internal/telemetry"
	"github.com/radryc/monofs/internal/transport"
	"github.com/radryc/monofs/pkg/audit"
	"github.com/radryc/monofs/pkg/authz"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/reflection"
)

var (
	// Version information (injected at build time)
	Version   = "dev"
	Commit    = "unknown"
	BuildTime = "unknown"
)

type switchableHandler struct {
	mu sync.RWMutex
	h  http.Handler
}

func newSwitchableHandler(initial http.Handler) *switchableHandler {
	return &switchableHandler{h: initial}
}

func (s *switchableHandler) Set(next http.Handler) {
	if next == nil {
		return
	}
	s.mu.Lock()
	s.h = next
	s.mu.Unlock()
}

func (s *switchableHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	h := s.h
	s.mu.RUnlock()
	if h == nil {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	h.ServeHTTP(w, r)
}

func init() {
	// Register Git backends
	storage.DefaultRegistry.RegisterIngestionBackend(
		storage.IngestionTypeGit,
		gitstorage.NewGitIngestionBackend,
	)

	// Register file backend
	storage.DefaultRegistry.RegisterIngestionBackend(
		storage.IngestionTypeFile,
		filestorage.NewFileIngestionBackend,
	)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func main() {
	var (
		port                         = flag.Int("port", 9090, "Router service port")
		httpPort                     = flag.Int("http-port", 8080, "HTTP UI port")
		nativeAddr                   = flag.String("native-addr", "", "Native protocol listen address (disabled when empty)")
		nativeAuthToken              = flag.String("native-auth-token", strings.TrimSpace(os.Getenv("MONOFS_TOKEN")), "Shared token required by native MountRequest.AuthToken (defaults to MONOFS_TOKEN)")
		clusterID                    = flag.String("cluster-id", "monofs-cluster", "Cluster identifier")
		routerName                   = flag.String("router-name", "local", "Router instance name for UI identification")
		nodes                        = flag.String("nodes", "", "Initial nodes: node1=host1:port1,node2=host2:port2,...")
		weights                      = flag.String("weights", "", "Node weights: node1=100,node2=100,...")
		externalAddrs                = flag.String("external-addrs", "", "External addresses for host clients: node1=localhost:9001,node2=localhost:9002,...")
		peerRouters                  = flag.String("peer-routers", "", "Peer routers for UI aggregation: name=http://host:port or host:port,...")
		searchAddr                   = flag.String("search-addr", "", "Search service address (e.g., search:9100)")
		searchDiagAddr               = flag.String("search-diagnostics-addr", "", "Search diagnostics address for pprof collection (e.g., search:9101)")
		fetcherAddrs                 = flag.String("fetcher-addrs", "", "Fetcher service addresses for cluster monitoring (e.g., fetcher1:9200,fetcher2:9200)")
		fetcherDiagAddrs             = flag.String("fetcher-diagnostics-addrs", "", "Fetcher diagnostics addresses for pprof collection (e.g., fetcher1:9201,fetcher2:9201)")
		registryAddr                 = flag.String("registry-addr", "", "Monofs-registry address for UI proxy (e.g., monofs-registry:5000)")
		registryAuthToken            = flag.String("registry-auth-token", os.Getenv("MONOFS_REGISTRY_TOKEN"), "Machine bearer token for router->registry API calls (defaults to MONOFS_REGISTRY_TOKEN)")
		peerRouterToken              = flag.String("peer-router-auth-token", os.Getenv("MONOFS_ROUTER_PEER_TOKEN"), "Machine bearer token for router->router UI aggregation calls (defaults to MONOFS_ROUTER_PEER_TOKEN)")
		registryDiagAddr             = flag.String("registry-diagnostics-addr", "", "Registry diagnostics address for pprof collection (e.g., registry:5001)")
		serverDiagAddrs              = flag.String("server-diagnostics-addrs", "", "Server diagnostics addresses for pprof collection (e.g., node-a=node-a:9100,node-b=node-b:9100)")
		healthInt                    = flag.Duration("health-interval", 5*time.Second, "Health check interval")
		unhealthyThr                 = flag.Duration("unhealthy-threshold", 15*time.Second, "Time before marking node unhealthy")
		healthProbeTimeout           = flag.Duration("health-probe-timeout", 2*time.Second, "Timeout for a single node health probe")
		queryNodeStartTimeout        = flag.Duration("query-node-start-timeout", 30*time.Second, "Max time to wait for any node to start returning telemetry query records")
		queryNodeGrace               = flag.Duration("query-node-straggler-grace", 3*time.Second, "Extra time allowed for remaining nodes after the first node responds to a telemetry query")
		queryNodeIdleTimeout         = flag.Duration("query-node-idle-timeout", 10*time.Second, "Max gap between records from one node before it is skipped")
		debug                        = flag.Bool("debug", false, "Enable debug logging (shorthand for --log-level=debug)")
		logLevel                     = flag.String("log-level", "info", "Log level: debug, info, warn, error")
		guardianStateDir             = flag.String("state-dir", ".monofs-router-state", "Directory for persistent router Guardian state")
		guardianVersionBackend       = flag.String("guardian-version-backend", "local", "Guardian version store backend: local|kvs")
		guardianVersionFallback      = flag.String("guardian-version-backend-fallback", "error", "Fallback when the KVS version backend fails: error|local")
		guardianCoordinatorLease     = flag.String("guardian-coordinator-lease", "", "Guardian mutation coordinator lease: auto|required|off (default: required with kvs backend)")
		guardianCoordinatorLeaseName = flag.String("guardian-coordinator-lease-name", "monofs-guardian-mutations", "Kubernetes Lease name for guardian mutations")
		guardianCoordinatorLeaseNS   = flag.String("guardian-coordinator-lease-namespace", "", "Kubernetes Lease namespace for guardian mutations")
		guardianAllowMultiWriter     = flag.Bool("guardian-allow-multi-writer", false, "Development override: bypass the guardian coordinator lease")
		workspaceStateDir            = flag.String("workspace-state-dir", "", "Directory for persistent workspace job state (Phase 1), separate from Guardian state")
		sourcePushMode               = flag.String("source-push-mode", "squash", "Source push mode: squash or preserve")
		policyGateEnabled            = flag.Bool("policy-gate", false, "Enable policy-gated push/publish/refresh (Phase 3)")
		policyConfigPath             = flag.String("policy-config", "", "Path to policy YAML config file (Phase 3)")
		autoPushEnabled              = flag.Bool("auto-push", false, "Enable automatic push of pending commits (Phase 3)")
		autoPushInterval             = flag.Duration("auto-push-interval", 60*time.Second, "Interval between auto-push scans (Phase 3)")
		autoRefreshEnabled           = flag.Bool("auto-refresh", false, "Enable automatic re-ingestion of advanced upstreams (Phase 5)")
		autoRefreshInterval          = flag.Duration("auto-refresh-interval", 5*time.Minute, "Interval between auto-refresh probes (Phase 5)")
		autoRefreshConcurrency       = flag.Int("auto-refresh-concurrency", 4, "Max concurrent auto-refresh probes (Phase 5)")
		autoRefreshOwner             = flag.String("auto-refresh-owner", "", "Only this router name runs the auto-refresh worker (empty = every router)")
		autoRefreshMaxInterval       = flag.Duration("auto-refresh-max-interval", time.Hour, "Maximum adaptive probe interval")
		autoRefreshBatchSize         = flag.Int("auto-refresh-batch-size", 32, "Repositories per probe RPC")
		autoRefreshShards            = flag.Int("auto-refresh-shards", 1, "Number of auto-refresh shards")
		autoRefreshShard             = flag.Int("auto-refresh-shard", 0, "Shard owned by this router (0-based)")
		autoRefreshStateDir          = flag.String("auto-refresh-state-dir", ".monofs-repowatch", "Directory for persisted auto-refresh schedule")
		autoRefreshLease             = flag.Bool("auto-refresh-lease", false, "Use Kubernetes Lease leader election for the auto-refresh worker")
		autoRefreshLeaseName         = flag.String("auto-refresh-lease-name", "monofs-repowatch", "Kubernetes Lease name prefix")
		autoRefreshLeaseNS           = flag.String("auto-refresh-lease-namespace", os.Getenv("POD_NAMESPACE"), "Kubernetes Lease namespace")
		localIngestEnabled           = flag.Bool("local-ingest", true, "Allow ingestion from router-local filesystem paths (file ingestion and uploads)")
		localIngestRoot              = flag.String("local-ingest-root", strings.TrimSpace(os.Getenv("MONOFS_LOCAL_INGEST_ROOT")), "Allowed root directory (comma-separated) for router-local filesystem path ingestion; empty disables direct path ingestion while keeping multipart uploads")
		gitSourceAllowlist           = flag.String("git-source-allowlist", strings.TrimSpace(firstNonEmpty(os.Getenv("MONOFS_GIT_SOURCE_ALLOWLIST"), os.Getenv("MONOFS_GIT_ALLOWED_HOSTS"), os.Getenv("MONOFS_GIT_ALLOWLIST"))), "Comma-separated hosts/IPs/CIDRs/wildcards allowed as outbound Git ingestion sources (internal hosts otherwise denied)")
		adminGroups                  = flag.String("admin-groups", strings.TrimSpace(os.Getenv("MONOFS_ADMIN_GROUPS")), "Comma-separated OIDC groups that confer MonoFS administrator rights")
		// Replication and failover configuration
		replicationFactor     = flag.Int("replication-factor", 2, "Number of data copies (1=no replication, 2=primary+1 backup, etc.)")
		rebalanceDelay        = flag.Duration("rebalance-delay", 10*time.Minute, "Wait time before permanent rebalancing after node failure")
		gracefulFailoverDelay = flag.Duration("graceful-failover-delay", 60*time.Second, "Wait time for graceful failover (planned restarts)")
		guardianIngestTimeout = flag.Duration("guardian-ingest-timeout", 5*time.Minute, "Timeout for guardian batch file ingestion to nodes")

		// Packager encryption
		encryptionKeyHex   = flag.String("encryption-key", "", "32-byte hex-encoded encryption key for packager archives")
		pqVerifyKeysFile   = flag.String("pq-verify-keys-file", strings.TrimSpace(os.Getenv("MONOFS_PQ_VERIFY_KEYS_FILE")), "Path to hybrid Ed25519+ML-DSA-65 public keys for source-push verification")
		pqRequireCommitSig = flag.Bool("pq-require-commit-signature", envBool("MONOFS_PQ_REQUIRE_COMMIT_SIG", false), "Reject source pushes that do not carry a valid hybrid signature")
		pqKEMKeyFile       = flag.String("pq-kem-key-file", strings.TrimSpace(os.Getenv("MONOFS_PQ_KEM_KEY_FILE")), "Path to an X25519+ML-KEM-768 private key used to unwrap the at-rest DEK")
		pqWrappedDEKFile   = flag.String("pq-wrapped-dek-file", strings.TrimSpace(os.Getenv("MONOFS_PQ_WRAPPED_DEK_FILE")), "Path to the ML-KEM-wrapped 32-byte at-rest DEK")
		sequencerEnabled   = flag.Bool("sequencer-enabled", envBool("MONOFS_SEQUENCER_ENABLED", false), "Enable the durable commit sequencer for source pushes")
		sequencerStateDir  = flag.String("sequencer-state-dir", strings.TrimSpace(os.Getenv("MONOFS_SEQUENCER_STATE_DIR")), "Pebble directory for sequencer heads and commits")
		sequencerApply     = flag.Bool("sequencer-apply-namespace", envBool("MONOFS_SEQUENCER_APPLY_NAMESPACE", false), "Materialize coalesced deltas onto server nodes")
		sequencerMaxPaths  = flag.Int("sequencer-max-tracked-paths", envInt("MONOFS_SEQUENCER_MAX_TRACKED_PATHS", 20000), "Per-repo/branch OCC version index bound")
		sequencerMaxTotal  = flag.Int64("sequencer-max-tracked-paths-total", int64(envInt("MONOFS_SEQUENCER_MAX_TRACKED_PATHS_TOTAL", 2000000)), "Process-wide OCC version index soft budget")
		sequencerLingerMS  = flag.Int("sequencer-group-commit-ms", envInt("MONOFS_SEQUENCER_GROUP_COMMIT_MS", 5), "Group commit linger in milliseconds")

		// SSO + ownership governance
		ownershipGate       = flag.Bool("ownership-gate", false, "Enable subtree-ownership review gate on source push (Phase 3 VCS governance)")
		searchIndexGuardian = flag.Bool("search-index-guardian", strings.EqualFold(strings.TrimSpace(os.Getenv("MONOFS_SEARCH_INDEX_GUARDIAN")), "true"), "Index Guardian-managed partitions in search (default false: no clonable upstream)")
		ownershipTeamMap    = flag.String("ownership-team-mapping", "", "Path to team->IdP group mapping YAML for OWNERS '@team' handles (optional)")
		oidcIssuer          = flag.String("oidc-issuer", strings.TrimSpace(os.Getenv("MONOFS_OIDC_ISSUER")), "OIDC issuer URL for SSO token verification")
		oidcAcceptedIssuers = flag.String("oidc-accepted-issuers", strings.TrimSpace(os.Getenv("MONOFS_OIDC_ACCEPTED_ISSUERS")), "Comma-separated additional OIDC issuers accepted in token iss claims")
		oidcAudience        = flag.String("oidc-audience", strings.TrimSpace(os.Getenv("MONOFS_OIDC_AUDIENCE")), "Expected OIDC audience for SSO tokens")
		oidcJWKSURL         = flag.String("oidc-jwks-url", strings.TrimSpace(os.Getenv("MONOFS_OIDC_JWKS_URL")), "OIDC JWKS URL (discovered from issuer when empty)")
		devDisableAuth      = flag.Bool("insecure-dev-disable-auth", strings.EqualFold(strings.TrimSpace(os.Getenv("MONOFS_INSECURE_DEV_DISABLE_AUTH")), "true"), "Disable all UI/API authentication (development only; insecure)")

		// Access policy (repo-managed ACL)
		accessPolicyURL        = flag.String("access-policy-url", strings.TrimSpace(os.Getenv("MONOFS_ACCESS_POLICY_URL")), "URL of the compiled access policy bundle (e.g. http://guardiand:8090/api/access/policy); empty disables access policy filtering")
		accessPolicyFile       = flag.String("access-policy-file", strings.TrimSpace(os.Getenv("MONOFS_ACCESS_POLICY_FILE")), "Local compiled access policy file (dev alternative to --access-policy-url)")
		accessPolicyToken      = flag.String("access-policy-token", strings.TrimSpace(os.Getenv("MONOFS_ACCESS_POLICY_TOKEN")), "Bearer token for fetching the access policy bundle")
		accessPolicyInterval   = flag.Duration("access-policy-interval", 30*time.Second, "Access policy refresh interval")
		accessEnforce          = flag.Bool("access-enforce", strings.EqualFold(strings.TrimSpace(os.Getenv("MONOFS_ACCESS_ENFORCE")), "true"), "Enforce access policy filtering on reads (default: observe only)")
		sqlRequirePolicy       = flag.Bool("sql-require-policy", envBool("MONOFS_SQL_REQUIRE_POLICY", true), "Require a loaded access policy for telemetry SQL RPCs (fail closed; default true)")
		accessPolicyServeToken = flag.String("access-policy-serve-token", strings.TrimSpace(os.Getenv("MONOFS_ACCESS_SERVE_TOKEN")), "Bearer token required by the internal /api/access/policy endpoint (empty allows unauthenticated)")
		internalToken          = flag.String("internal-token", strings.TrimSpace(os.Getenv("MONOFS_TOKEN")), "Cluster-internal token presented on router -> node calls so nodes bypass read enforcement for control-plane traffic (defaults to MONOFS_TOKEN)")
		spanEngine             = flag.String("spanengine", strings.TrimSpace(os.Getenv("MONOFS_SPANENGINE")), "Telemetry storage engine: logengine (fan out) or clickhouse (shared, one node read)")
		omniRegion             = flag.String("omni-region", strings.TrimSpace(os.Getenv("MONOFS_OMNI_REGION")), "Default AWS region for CloudWatch Omni placements (a shard region wins)")
		omniProfile            = flag.String("omni-profile", strings.TrimSpace(os.Getenv("MONOFS_OMNI_PROFILE")), "AWS shared config profile for Omni (empty uses the default chain)")
		omniEndpoint           = flag.String("omni-endpoint", strings.TrimSpace(os.Getenv("MONOFS_OMNI_ENDPOINT")), "CloudWatch Omni endpoint override")
		omniSessionPrefix      = flag.String("omni-session-prefix", strings.TrimSpace(os.Getenv("MONOFS_OMNI_SESSION_PREFIX")), "Omni session name prefix (default monofs)")
		omniTimeout            = flag.Duration("omni-timeout", envDuration("MONOFS_OMNI_TIMEOUT", 20*time.Second), "Per-query CloudWatch Omni timeout")
		insightsRegion         = flag.String("insights-region", strings.TrimSpace(os.Getenv("MONOFS_INSIGHTS_REGION")), "Default AWS region for Logs Insights placements (a shard region wins; falls back to --omni-region)")
		insightsProfile        = flag.String("insights-profile", strings.TrimSpace(os.Getenv("MONOFS_INSIGHTS_PROFILE")), "AWS shared config profile for Logs Insights (falls back to --omni-profile)")
		insightsEndpoint       = flag.String("insights-endpoint", strings.TrimSpace(os.Getenv("MONOFS_INSIGHTS_ENDPOINT")), "CloudWatch Logs Insights endpoint override")
		insightsTimeout        = flag.Duration("insights-timeout", envDuration("MONOFS_INSIGHTS_TIMEOUT", 90*time.Second), "Per-query CloudWatch Logs Insights timeout")
		insightsMaxRows        = flag.Int("insights-max-rows", envInt("MONOFS_INSIGHTS_MAX_ROWS", 10000), "Maximum rows returned by one Logs Insights partial query")
		bqProject              = flag.String("bigquery-project", strings.TrimSpace(os.Getenv("MONOFS_BIGQUERY_PROJECT")), "Billing project for BigQuery placements (empty derives it from the shard source)")
		bqLocation             = flag.String("bigquery-location", firstNonEmpty(strings.TrimSpace(os.Getenv("MONOFS_BIGQUERY_LOCATION")), "US"), "BigQuery dataset location")
		bqCredentials          = flag.String("bigquery-credentials", strings.TrimSpace(os.Getenv("MONOFS_BIGQUERY_CREDENTIALS")), "Service-account JSON for BigQuery (empty uses Application Default Credentials)")
		bqEndpoint             = flag.String("bigquery-endpoint", strings.TrimSpace(os.Getenv("MONOFS_BIGQUERY_ENDPOINT")), "BigQuery API endpoint override (emulators/tests)")
		bqTimeout              = flag.Duration("bigquery-timeout", envDuration("MONOFS_BIGQUERY_TIMEOUT", 60*time.Second), "Per-query BigQuery timeout")
		bqMaxRows              = flag.Int("bigquery-max-rows", envInt("MONOFS_BIGQUERY_MAX_ROWS", 200000), "Maximum rows returned by one BigQuery partial query")
		chURL                  = flag.String("clickhouse-url", strings.TrimSpace(os.Getenv("MONOFS_CLICKHOUSE_URL")), "ClickHouse HTTP endpoint for clickhouse placements")
		chDatabase             = flag.String("clickhouse-database", strings.TrimSpace(os.Getenv("MONOFS_CLICKHOUSE_DATABASE")), "ClickHouse database for clickhouse placements")
		chUser                 = flag.String("clickhouse-user", strings.TrimSpace(os.Getenv("MONOFS_CLICKHOUSE_USER")), "ClickHouse user")
		chPassword             = flag.String("clickhouse-password", strings.TrimSpace(os.Getenv("MONOFS_CLICKHOUSE_PASSWORD")), "ClickHouse password")
		chTimeout              = flag.Duration("clickhouse-timeout", envDuration("MONOFS_CLICKHOUSE_TIMEOUT", 20*time.Second), "Per-query ClickHouse timeout")
		chMaxRows              = flag.Int("clickhouse-max-rows", envInt("MONOFS_CLICKHOUSE_MAX_ROWS", 200000), "Maximum rows returned by one ClickHouse partial query")
	)
	flag.Parse()
	switch strings.ToLower(strings.TrimSpace(*spanEngine)) {
	case "", "logengine", "clickhouse":
	default:
		fmt.Fprintf(os.Stderr, "unsupported --spanengine %q (want logengine or clickhouse)\n", *spanEngine)
		os.Exit(2)
	}
	// Resolve transport security once and pass it to every component that
	// serves or dials traffic.
	tlsTransport, err := transport.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "load transport config: %v\n", err)
		os.Exit(1)
	}
	telemetryCfg, err := telemetry.LoadConfig("monofs-router")
	if err != nil {
		fmt.Fprintf(os.Stderr, "load telemetry config: %v\n", err)
		os.Exit(1)
	}
	telemetryHandle, err := telemetry.Setup(context.Background(), telemetryCfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "setup telemetry: %v\n", err)
		os.Exit(1)
	}
	if telemetryHandle.Enabled() {
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := telemetryHandle.Shutdown(shutdownCtx); err != nil {
				fmt.Fprintf(os.Stderr, "shutdown telemetry: %v\n", err)
			}
		}()
	}

	// Setup logger
	level := slog.LevelInfo
	switch *logLevel {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	if *debug {
		level = slog.LevelDebug
	}
	var handler slog.Handler = slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: level,
	})
	if telemetryHandle.Enabled() {
		handler = telemetry.WrapSlogHandler(handler, "monofs.router")
	}
	logger := slog.New(handler)
	slog.SetDefault(logger)
	if telemetryHandle.Enabled() {
		telemetry.EmitInfo(context.Background(), "monofs.router", "monofs router telemetry enabled")
	}

	logger.Info("starting monofs-router",
		"version", Version,
		"commit", Commit,
		"build_time", BuildTime,
		"router_name", *routerName,
		"port", *port,
		"http_port", *httpPort,
		"cluster_id", *clusterID,
		"replication_factor", *replicationFactor,
		"rebalance_delay", *rebalanceDelay,
		"graceful_failover_delay", *gracefulFailoverDelay)

	// Parse encryption key (flag > PQ-wrapped > env var).
	var encryptionKey []byte
	explicitKey := strings.TrimSpace(*encryptionKeyHex) != ""
	pqKeyFile := strings.TrimSpace(*pqKEMKeyFile)
	pqDEKFile := strings.TrimSpace(*pqWrappedDEKFile)
	pqKeyJSON := strings.TrimSpace(os.Getenv("MONOFS_PQ_KEM_KEY_JSON"))
	pqDEKB64 := strings.TrimSpace(os.Getenv("MONOFS_PQ_WRAPPED_DEK_B64"))
	pqConfigured := pqKeyFile != "" || pqDEKFile != "" || pqKeyJSON != "" || pqDEKB64 != ""
	if pqConfigured && !explicitKey {
		// Post-quantum at-rest key transport. When configured, the archive key
		// is unwrapped in memory from an ML-KEM-768 envelope rather than
		// supplied as plaintext. An explicit --encryption-key still wins for
		// break-glass recovery.
		dek, err := pqcrypto.ResolveDEK(pqKeyFile, pqDEKFile, pqKeyJSON, pqDEKB64)
		if err != nil {
			logger.Error("failed to unwrap at-rest DEK", "error", err)
			os.Exit(1)
		}
		encryptionKey = dek
		logger.Info("at-rest encryption key unwrapped from ML-KEM envelope")
	} else {
		encKeyStr := *encryptionKeyHex
		if encKeyStr == "" {
			encKeyStr = os.Getenv("MONOFS_ENCRYPTION_KEY")
		}
		if encKeyStr != "" {
			var err error
			encryptionKey, err = hex.DecodeString(encKeyStr)
			if err != nil || len(encryptionKey) != 32 {
				logger.Error("encryption key must be 32 bytes (64 hex chars)", "len", len(encryptionKey), "error", err)
				os.Exit(1)
			}
		}
	}

	// Load hybrid PQ source-push verifier keys (optional; enables commit
	// signature verification at the router).
	var pqVerifier *pqcrypto.Verifier
	if keyPath := strings.TrimSpace(*pqVerifyKeysFile); keyPath != "" {
		v, err := pqcrypto.LoadVerifierFile(keyPath)
		if err != nil {
			logger.Error("failed to load PQ verifier keys", "path", keyPath, "error", err)
			os.Exit(1)
		}
		pqVerifier = v
		logger.Info("source push signature verification enabled", "keys_file", keyPath)
	} else if inline := strings.TrimSpace(os.Getenv("MONOFS_PQ_VERIFY_KEYS_JSON")); inline != "" {
		v, err := pqcrypto.ParseVerifierJSON([]byte(inline))
		if err != nil {
			logger.Error("failed to parse inline PQ verifier keys", "error", err)
			os.Exit(1)
		}
		pqVerifier = v
		logger.Info("source push signature verification enabled", "source", "MONOFS_PQ_VERIFY_KEYS_JSON")
	}
	if *pqRequireCommitSig && pqVerifier == nil {
		logger.Error("--pq-require-commit-signature requires --pq-verify-keys-file, MONOFS_PQ_VERIFY_KEYS_FILE, or MONOFS_PQ_VERIFY_KEYS_JSON")
		os.Exit(1)
	}

	// Create router
	cfg := router.RouterConfig{
		ClusterID:                      *clusterID,
		RouterName:                     *routerName,
		HealthCheckInterval:            *healthInt,
		UnhealthyThreshold:             *unhealthyThr,
		HealthProbeTimeout:             *healthProbeTimeout,
		QueryNodeStartTimeout:          *queryNodeStartTimeout,
		QueryNodeStragglerGrace:        *queryNodeGrace,
		QueryNodeIdleTimeout:           *queryNodeIdleTimeout,
		SpanEngine:                     *spanEngine,
		PeerRouters:                    parsePeerRouters(*peerRouters),
		SearchDiagnostics:              strings.TrimSpace(*searchDiagAddr),
		FetcherDiagnostics:             parseCSVAddrs(*fetcherDiagAddrs),
		ServerDiagnostics:              parseServerDiagnostics(*serverDiagAddrs),
		RegistryDiagnostics:            strings.TrimSpace(*registryDiagAddr),
		GuardianStateDir:               *guardianStateDir,
		GuardianVersionBackend:         *guardianVersionBackend,
		GuardianVersionBackendFallback: *guardianVersionFallback,
		GuardianCoordinatorLease:       *guardianCoordinatorLease,
		GuardianCoordinatorLeaseName:   *guardianCoordinatorLeaseName,
		GuardianCoordinatorLeaseNS:     *guardianCoordinatorLeaseNS,
		GuardianAllowMultiWriter:       *guardianAllowMultiWriter,
		WorkspaceStateDir:              *workspaceStateDir,
		SourcePushMode:                 *sourcePushMode,
		PolicyGateEnabled:              *policyGateEnabled,
		PolicyConfigPath:               *policyConfigPath,
		RequireSQLPolicy:               *sqlRequirePolicy,
		AutoPushEnabled:                *autoPushEnabled,
		AutoPushInterval:               *autoPushInterval,
		AutoRefreshEnabled:             *autoRefreshEnabled,
		AutoRefreshInterval:            *autoRefreshInterval,
		AutoRefreshMaxInterval:         *autoRefreshMaxInterval,
		AutoRefreshConcurrency:         *autoRefreshConcurrency,
		AutoRefreshBatchSize:           *autoRefreshBatchSize,
		AutoRefreshShards:              *autoRefreshShards,
		AutoRefreshShard:               *autoRefreshShard,
		AutoRefreshStateDir:            strings.TrimSpace(*autoRefreshStateDir),
		AutoRefreshLease:               *autoRefreshLease,
		AutoRefreshLeaseName:           strings.TrimSpace(*autoRefreshLeaseName),
		AutoRefreshLeaseNS:             strings.TrimSpace(*autoRefreshLeaseNS),
		AutoRefreshOwner:               strings.TrimSpace(*autoRefreshOwner),
		EncryptionKey:                  encryptionKey,
		PQVerifier:                     pqVerifier,
		PQRequireCommitSignature:       *pqRequireCommitSig,
		SequencerEnabled:               *sequencerEnabled,
		SequencerStateDir:              strings.TrimSpace(*sequencerStateDir),
		SequencerApplyNamespace:        *sequencerApply,
		SequencerMaxTrackedPaths:       *sequencerMaxPaths,
		SequencerMaxTrackedPathsTotal:  *sequencerMaxTotal,
		SequencerGroupCommitLinger:     time.Duration(*sequencerLingerMS) * time.Millisecond,
		ReplicationFactor:              *replicationFactor,
		RebalanceDelay:                 *rebalanceDelay,
		GracefulFailoverDelay:          *gracefulFailoverDelay,
		GuardianIngestTimeout:          *guardianIngestTimeout,
		SearchIndexGuardian:            *searchIndexGuardian,
		OwnershipGateEnabled:           *ownershipGate,
		AllowLocalIngest:               *localIngestEnabled,
		LocalIngestRoot:                strings.TrimSpace(*localIngestRoot),
		GitSourceAllowlist:             splitCSVList(*gitSourceAllowlist),
		AdminGroups:                    splitCSVList(*adminGroups),
		OIDCEnabled:                    strings.TrimSpace(*oidcIssuer) != "",
		AccessPolicyURL:                strings.TrimSpace(*accessPolicyURL),
		AccessPolicyFile:               strings.TrimSpace(*accessPolicyFile),
		AccessPolicyToken:              strings.TrimSpace(*accessPolicyToken),
		AccessPolicyInterval:           *accessPolicyInterval,
		AccessEnforce:                  *accessEnforce,
		AccessPolicyServeToken:         strings.TrimSpace(*accessPolicyServeToken),
		InternalToken:                  strings.TrimSpace(*internalToken),
		SearchToken:                    routerSearchToken(),
		Transport:                      tlsTransport,
	}
	r := router.NewRouter(cfg, logger)
	r.SetVersion(Version, Commit, BuildTime)
	insightsDefaultRegion := firstNonEmpty(*insightsRegion, *omniRegion)
	insightsDefaultProfile := firstNonEmpty(*insightsProfile, *omniProfile)
	r.SetPlacementBackendResolver(sqlfederation.MultiResolver{Resolvers: map[string]sqlfederation.BackendResolver{
		"monofs_local": sqlfederation.LocalResolver{Nodes: r.FederationNodes},
		"omni": sqlfederation.NewOmniResolver(sqlfederation.OmniResolverConfig{
			DefaultRegion: strings.TrimSpace(*omniRegion),
			Profile:       strings.TrimSpace(*omniProfile),
			Endpoint:      strings.TrimSpace(*omniEndpoint),
			SessionPrefix: strings.TrimSpace(*omniSessionPrefix),
			Timeout:       *omniTimeout,
		}),
		"clickhouse": sqlfederation.NewClickHouseResolver(sqlfederation.ClickHouseResolverConfig{
			URL:      strings.TrimSpace(*chURL),
			Database: strings.TrimSpace(*chDatabase),
			User:     *chUser,
			Password: *chPassword,
			Timeout:  *chTimeout,
			MaxRows:  *chMaxRows,
		}),
		"bigquery": sqlfederation.NewBigQueryResolver(sqlfederation.BigQueryResolverConfig{
			ProjectID:       strings.TrimSpace(*bqProject),
			Location:        strings.TrimSpace(*bqLocation),
			CredentialsFile: strings.TrimSpace(*bqCredentials),
			Endpoint:        strings.TrimSpace(*bqEndpoint),
			Timeout:         *bqTimeout,
			MaxRows:         *bqMaxRows,
		}),
		"cloudwatch_logs_insights": sqlfederation.NewInsightsResolver(sqlfederation.InsightsResolverConfig{
			DefaultRegion: strings.TrimSpace(insightsDefaultRegion),
			Profile:       strings.TrimSpace(insightsDefaultProfile),
			Endpoint:      strings.TrimSpace(*insightsEndpoint),
			Timeout:       *insightsTimeout,
			MaxRows:       *insightsMaxRows,
		}),
	}})
	if strings.TrimSpace(*omniRegion) != "" || strings.TrimSpace(*omniEndpoint) != "" {
		logger.Info("federated SQL Omni resolver configured",
			"region", strings.TrimSpace(*omniRegion),
			"endpoint", strings.TrimSpace(*omniEndpoint))
	}
	if strings.TrimSpace(insightsDefaultRegion) != "" || strings.TrimSpace(*insightsEndpoint) != "" {
		logger.Info("federated SQL Logs Insights resolver configured",
			"region", strings.TrimSpace(insightsDefaultRegion),
			"endpoint", strings.TrimSpace(*insightsEndpoint))
	}
	if strings.TrimSpace(*bqProject) != "" || strings.TrimSpace(*bqCredentials) != "" {
		logger.Info("federated SQL BigQuery resolver configured",
			"project", strings.TrimSpace(*bqProject),
			"location", strings.TrimSpace(*bqLocation),
			"credentials", strings.TrimSpace(*bqCredentials) != "")
	}

	// GCP BigQuery credentials come from a mounted service-account JSON when
	// configured; the drivers otherwise use Application Default Credentials.
	if path := strings.TrimSpace(*bqCredentials); path != "" {
		if _, err := os.Stat(path); err != nil {
			logger.Warn("BigQuery credentials file is not readable", "path", path, "error", err)
		} else if os.Getenv("GOOGLE_APPLICATION_CREDENTIALS") == "" {
			_ = os.Setenv("GOOGLE_APPLICATION_CREDENTIALS", path)
		}
	}

	// Enable the subtree-ownership review gate when requested. It reads
	// OWNERS files from the managed partition store and gates direct pushes
	// into subtrees the pushing principal does not maintain.
	if *ownershipGate {
		var mapping authz.TeamMapping
		if path := strings.TrimSpace(*ownershipTeamMap); path != "" {
			data, err := os.ReadFile(path)
			if err != nil {
				logger.Error("failed to read ownership team mapping", "path", path, "error", err)
				os.Exit(1)
			}
			mapping, err = authz.ParseTeamMapping(data)
			if err != nil {
				logger.Error("failed to parse ownership team mapping", "path", path, "error", err)
				os.Exit(1)
			}
		}
		r.EnableOwnershipGate(mapping)
	}

	// Configure search service if provided
	if *searchAddr != "" {
		if err := r.SetSearchClient(*searchAddr); err != nil {
			logger.Error("failed to configure search service", "error", err)
		}
	}

	// Configure fetcher cluster for monitoring if provided
	if *fetcherAddrs != "" {
		addrs := strings.Split(*fetcherAddrs, ",")
		for i, addr := range addrs {
			addrs[i] = strings.TrimSpace(addr)
		}
		if err := r.SetFetcherClient(addrs); err != nil {
			logger.Warn("failed to configure fetcher cluster", "error", err)
		}
	}

	if *registryAddr != "" {
		r.SetRegistryAddr(strings.TrimSpace(*registryAddr))
	}
	if token := strings.TrimSpace(*registryAuthToken); token != "" {
		r.SetRegistryAuthToken(token)
	} else if fallback := strings.TrimSpace(os.Getenv("MONOFS_TOKEN")); fallback != "" {
		// Reuse break-glass token as machine auth fallback when a dedicated
		// registry token is not configured.
		r.SetRegistryAuthToken(fallback)
	}
	if token := strings.TrimSpace(*peerRouterToken); token != "" {
		r.SetPeerRouterAuthToken(token)
	} else if fallback := strings.TrimSpace(os.Getenv("MONOFS_TOKEN")); fallback != "" {
		// Reuse break-glass token as machine auth fallback when a dedicated
		// inter-router token is not configured.
		r.SetPeerRouterAuthToken(fallback)
	}

	// Parse initial nodes
	if *nodes != "" {
		weightMap := parseWeights(*weights)
		externalAddrMap := parseExternalAddrs(*externalAddrs)

		for _, nodeSpec := range strings.Split(*nodes, ",") {
			parts := strings.SplitN(nodeSpec, "=", 2)
			if len(parts) != 2 {
				log.Fatalf("Invalid node spec: %s (expected node_id=host:port)", nodeSpec)
			}
			nodeID := strings.TrimSpace(parts[0])
			address := strings.TrimSpace(parts[1])
			weight := uint32(100)
			if w, ok := weightMap[nodeID]; ok {
				weight = w
			}

			// Get external address if configured
			externalAddr := externalAddrMap[nodeID]
			if externalAddr != "" {
				r.RegisterNodeWithExternalAddr(nodeID, address, externalAddr, weight)
				logger.Info("registered node with dual addressing",
					"node_id", nodeID,
					"internal_address", address,
					"external_address", externalAddr,
					"weight", weight)
			} else {
				r.RegisterNodeStatic(nodeID, address, weight)
				logger.Info("registered node", "node_id", nodeID, "address", address, "weight", weight)
			}
		}
	}

	// Start background workers after all configuration is applied so they
	// observe the final node set, credentials, and policy.
	if err := r.Start(); err != nil {
		logger.Error("failed to start router background workers", "error", err)
		os.Exit(1)
	}

	// Start health checking
	r.StartHealthCheck()

	// Start access policy loading (no-op unless --access-policy-url or
	// --access-policy-file is set).
	r.StartAccessPolicy(context.Background())

	// Build the SSO verifier. It accepts OIDC tokens (when configured) and,
	// as a break-glass path, a static admin token supplied via MONOFS_TOKEN.
	// Authentication is enforced by default for HTTP (UI + CLI API); use
	// --insecure-dev-disable-auth only in local development to allow anonymous
	// access. gRPC service-to-service traffic remains in observe mode because
	// those connections already use their own transport credentials.
	var verifiers []authz.TokenVerifier
	if strings.TrimSpace(*oidcIssuer) != "" && strings.TrimSpace(*oidcAudience) != "" {
		acceptedIssuers := make([]string, 0, 4)
		for _, value := range strings.FieldsFunc(*oidcAcceptedIssuers, func(r rune) bool {
			return r == ',' || r == ' ' || r == '\n' || r == '\t'
		}) {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				acceptedIssuers = append(acceptedIssuers, trimmed)
			}
		}
		oidcVerifier, oidcErr := authz.NewOIDCVerifier(authz.OIDCConfig{
			Issuer:          strings.TrimSpace(*oidcIssuer),
			AcceptedIssuers: acceptedIssuers,
			Audience:        strings.TrimSpace(*oidcAudience),
			JWKSURL:         strings.TrimSpace(*oidcJWKSURL),
		})
		if oidcErr != nil {
			logger.Error("failed to configure OIDC verifier", "error", oidcErr)
			os.Exit(1)
		}
		verifiers = append(verifiers, oidcVerifier)
		logger.Info("OIDC SSO verification enabled", "issuer", *oidcIssuer, "audience", *oidcAudience)
	}
	const breakGlassClientID = "break-glass-admin"
	if bg := strings.TrimSpace(os.Getenv("MONOFS_TOKEN")); bg != "" {
		verifiers = append(verifiers, authz.NewBreakGlassVerifier(bg, breakGlassClientID))
		r.AddBreakGlassAdmin(breakGlassClientID)
		// Seed the guardian principal that Guardian's registry, reconciler,
		// results processor and observed collector claim for their writes
		// ("guardiand"). The guardian principal store is in-memory per pod, so
		// without this seed a mutation that lands on a router pod which has
		// not seen the caller's client registration is rejected with
		// "invalid guardian token".
		if err := r.SeedGuardianPrincipal(router.GuardianControlPlanePrincipalID, bg, "control-plane", "Guardian control plane", ""); err != nil {
			logger.Warn("failed to seed guardian control-plane principal from MONOFS_TOKEN", "error", err)
		}
		logger.Warn("break-glass admin token enabled via MONOFS_TOKEN; all usage is audited")
	}

	requireToken := !*devDisableAuth
	if requireToken && len(verifiers) == 0 {
		logger.Error("no authentication configured: set --oidc-issuer and --oidc-audience, set MONOFS_TOKEN for break-glass access, or use --insecure-dev-disable-auth for local development")
		os.Exit(1)
	}

	var verifier authz.TokenVerifier = authz.NoopVerifier{}
	switch len(verifiers) {
	case 0:
		// Development mode: anonymous identities allowed.
	case 1:
		verifier = verifiers[0]
	default:
		verifier = authz.NewChainVerifier(verifiers...)
	}
	// HTTP routes (UI + CLI API) enforce authentication when not in dev mode.
	// gRPC routes enforce bearer authentication by default (set
	// MONOFS_GRPC_REQUIRE_TOKEN=false to fall back to observe mode).
	grpcRequireToken := !*devDisableAuth && envBool("MONOFS_GRPC_REQUIRE_TOKEN", true)
	httpAuthenticator := authz.NewAuthenticator(verifier, logger, requireToken)
	// Honour an existing browser session even when the login flow is not
	// mounted (or was unavailable when the process started).
	httpAuthenticator.SessionCookie = authz.DefaultSessionCookieName
	grpcAuthenticator := authz.NewAuthenticator(verifier, logger, grpcRequireToken)

	// Emit Prometheus metrics for authentication outcomes on both protocols.
	// outcome is one of: authenticated, anonymous, rejected.
	observe := func(protocol string) func(string) {
		return func(outcome string) {
			router.RecordAuthOutcome(outcome, protocol)
		}
	}
	httpAuthenticator.Observe = observe("http")
	grpcAuthenticator.Observe = observe("grpc")

	// Create gRPC server with keepalive enforcement policy
	lis, err := net.Listen("tcp", fmt.Sprintf(":%d", *port))
	if err != nil {
		log.Fatalf("Failed to listen: %v", err)
	}

	transportServerOpt, err := tlsTransport.ServerOption()
	if err != nil {
		logger.Error("failed to configure transport security", "error", err)
		os.Exit(1)
	}

	auditEmitter, auditErr := audit.NewServiceEmitter(audit.ConfigFromEnv("monofs-router"))
	if auditErr != nil {
		logger.Error("failed to configure audit emitter", "error", auditErr)
		os.Exit(1)
	}
	if auditEmitter != nil {
		defer func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := auditEmitter.Close(closeCtx); err != nil {
				logger.Error("audit emitter close failed", "error", err)
			}
		}()
		logger.Info("audit emitter enabled", "wal", auditEmitter.WALPath())
	}

	grpcServer := grpc.NewServer(
		transportServerOpt,
		grpc.MaxRecvMsgSize(1024*1024*1024),
		grpc.MaxSendMsgSize(1024*1024*1024),
		grpc.StatsHandler(telemetry.NewGRPCServerStatsHandler()),
		grpc.ChainUnaryInterceptor(grpcAuthenticator.UnaryServerInterceptor()),
		grpc.ChainUnaryInterceptor(router.MetricsUnaryInterceptor()),
		grpc.ChainStreamInterceptor(grpcAuthenticator.StreamServerInterceptor()),
		grpc.ChainStreamInterceptor(router.MetricsStreamInterceptor()),
		grpc.ChainUnaryInterceptor(router.AuditUnaryInterceptor(auditEmitter)),
		grpc.ChainStreamInterceptor(router.AuditStreamInterceptor(auditEmitter)),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             5 * time.Second, // Allow pings every 5s (prevents too_many_pings)
			PermitWithoutStream: true,            // Allow pings even when no streams active
		}),
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time:    2 * time.Minute,  // Send keepalive pings if no activity
			Timeout: 20 * time.Second, // Wait 20s for ping ack before closing
		}),
	)
	pb.RegisterMonoFSRouterServer(grpcServer, r)
	reflection.Register(grpcServer)

	// Start gRPC server in background
	go func() {
		logger.Info("monofs router grpc listening", "port", *port, "cluster_id", *clusterID)
		if err := grpcServer.Serve(lis); err != nil {
			logger.Error("failed to serve grpc", "error", err)
			os.Exit(1)
		}
	}()

	// Start HTTP UI server
	base := r.ServeHTTP()

	// Public paths must remain reachable without authentication so probes,
	// scrapers, and static login-page assets keep working.
	publicPaths := []string{
		"/health", "/healthz", "/livez", "/readyz", "/-/health",
		"/metrics",
		"/favicon.ico", "/favicon.svg", "/icons.svg",
		"/assets/", "/static/",
	}
	// The WebAuthenticator only exempts /healthz variants by default, not /health.
	webAuthExemptPaths := []string{"/health"}
	publicExempt := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for _, p := range publicPaths {
				if r.URL.Path == p || strings.HasPrefix(r.URL.Path, p) {
					base.ServeHTTP(w, r)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}

	// API endpoints must not be anonymous when auth is enforced. The
	// WebAuthenticator attaches the identity (session cookie or bearer token) to
	// the request context before this check runs.
	apiIdentityCheck := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !*devDisableAuth && strings.HasPrefix(r.URL.Path, "/api/") {
				if id, ok := authz.IdentityFromContext(r.Context()); !ok || id.IsAnonymous() {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}

	// Base handler chain: public paths bypass auth, everything else needs a token.
	authChecked := publicExempt(httpAuthenticator.HTTPMiddleware(base))
	uiHandler := newSwitchableHandler(authChecked)
	uiAuthChain := publicExempt(apiIdentityCheck(base))

	// Browser login (Authorization Code + PKCE) for the router UI. When OIDC is
	// configured, anonymous browsers are redirected to the IdP by default.
	routerRedirect := strings.TrimSpace(os.Getenv("MONOFS_ROUTER_OIDC_REDIRECT_URL"))
	routerSecret := strings.TrimSpace(os.Getenv("MONOFS_OIDC_CLIENT_SECRET"))
	routerAuthURL := strings.TrimSpace(os.Getenv("MONOFS_ROUTER_OIDC_AUTH_URL"))
	if routerAuthURL == "" {
		routerAuthURL = strings.TrimSpace(os.Getenv("MONOFS_OIDC_AUTH_URL"))
	}
	var stopWebAuthRetry context.CancelFunc
	if strings.TrimSpace(*oidcIssuer) != "" && strings.TrimSpace(*oidcAudience) != "" && routerSecret != "" && routerRedirect != "" {
		clientID := strings.TrimSpace(os.Getenv("MONOFS_OIDC_CLIENT_ID"))
		if clientID == "" {
			clientID = "monofs"
		}
		waCfg := authz.WebAuthConfig{
			Issuer:        strings.TrimSpace(*oidcIssuer),
			ClientID:      clientID,
			ClientSecret:  routerSecret,
			RedirectURL:   routerRedirect,
			EndSessionURL: strings.TrimSpace(os.Getenv("MONOFS_ROUTER_OIDC_END_SESSION_URL")),
			Verifier:      verifier,
			RequireLogin:  !*devDisableAuth,
			ExemptPaths:   webAuthExemptPaths,
		}
		if routerAuthURL != "" {
			waCfg.Endpoints.AuthURL = routerAuthURL
		}
		// Land back on the router UI after login (e.g. /monofs/) instead of the
		// site root, which may be served by a different application.
		if p := strings.Index(routerRedirect, "://"); p >= 0 {
			if s := strings.Index(routerRedirect[p+3:], "/"); s >= 0 {
				if i := strings.LastIndex(routerRedirect[p+3+s:], "/auth/"); i >= 0 {
					waCfg.PostLoginRedirect = routerRedirect[p+3+s:p+3+s+i] + "/"
				}
			}
		}
		// Default session persistence under the state dir so browser logins
		// survive router restarts. Explicit MONOFS_SESSION_DIR overrides this.
		if os.Getenv("MONOFS_SESSION_DIR") == "" && *guardianStateDir != "" {
			if ps, err := authz.NewPersistentSessionStore(filepath.Join(*guardianStateDir, "sessions"), 12*time.Hour); err == nil {
				waCfg.Sessions = ps
			}
		}

		installWebAuth := func() error {
			wa, werr := authz.NewWebAuthenticator(context.Background(), waCfg)
			if werr != nil {
				return werr
			}
			// Browser auth handles the UI and attaches identity from session
			// cookie or bearer token. API calls must carry a non-anonymous
			// identity. Public paths bypass auth entirely.
			uiHandler.Set(wa.Handler(uiAuthChain))
			if routerAuthURL != "" {
				logger.Info("router ui browser login enabled", "redirect", routerRedirect, "auth_url", routerAuthURL)
			} else {
				logger.Info("router ui browser login enabled", "redirect", routerRedirect)
			}
			return nil
		}

		if err := installWebAuth(); err != nil {
			retryInterval := 15 * time.Second
			logger.Error("router ui browser login disabled; continuing with token-only auth until OIDC recovers",
				"error", err,
				"retry_interval", retryInterval)

			var retryCtx context.Context
			retryCtx, stopWebAuthRetry = context.WithCancel(context.Background())
			go func() {
				ticker := time.NewTicker(retryInterval)
				defer ticker.Stop()
				for {
					select {
					case <-retryCtx.Done():
						return
					case <-ticker.C:
						if rerr := installWebAuth(); rerr != nil {
							logger.Warn("router ui browser login retry failed", "error", rerr, "retry_interval", retryInterval)
							continue
						}
						logger.Info("router ui browser login recovered without restart")
						return
					}
				}
			}()
		}
	}
	httpServer := &http.Server{
		Addr:    fmt.Sprintf(":%d", *httpPort),
		Handler: uiHandler,
	}
	if telemetryHandle.Enabled() {
		httpServer.Handler = otelhttp.NewHandler(httpServer.Handler, "monofs-router-http")
	}

	var nativeListener net.Listener
	var nativeServer *router.NativeGateway
	if *nativeAddr != "" {
		if strings.TrimSpace(*nativeAuthToken) == "" {
			log.Fatal("native protocol requires --native-auth-token or MONOFS_TOKEN")
		}
		nativeListener, err = net.Listen("tcp", *nativeAddr)
		if err != nil {
			log.Fatalf("Failed to listen for native protocol: %v", err)
		}
		nativeServer = router.NewNativeGateway(r, logger)
		nativeServer.SetAuthToken(strings.TrimSpace(*nativeAuthToken))
		go func() {
			logger.Info("monofs router native listener", "addr", *nativeAddr)
			if err := nativeServer.Serve(nativeListener); err != nil {
				logger.Error("failed to serve native protocol", "error", err)
				os.Exit(1)
			}
		}()
	}

	go func() {
		logger.Info("monofs router http ui listening", "port", *httpPort, "scheme", tlsTransport.Scheme())
		if err := tlsTransport.ListenAndServe(httpServer); err != nil && err != http.ErrServerClosed {
			logger.Error("failed to serve http", "error", err)
			os.Exit(1)
		}
	}()

	// Graceful shutdown
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	logger.Info("shutting down router...")
	if stopWebAuthRetry != nil {
		stopWebAuthRetry()
	}
	httpServer.Close()
	if nativeListener != nil {
		nativeListener.Close()
	}
	grpcServer.GracefulStop()
	r.Close()
}

func parseWeights(weightsStr string) map[string]uint32 {
	result := make(map[string]uint32)
	if weightsStr == "" {
		return result
	}

	for _, spec := range strings.Split(weightsStr, ",") {
		parts := strings.SplitN(spec, "=", 2)
		if len(parts) != 2 {
			continue
		}
		nodeID := strings.TrimSpace(parts[0])
		var weight uint32
		if _, err := fmt.Sscanf(parts[1], "%d", &weight); err != nil {
			continue
		}
		if weight > 0 {
			result[nodeID] = weight
		}
	}
	return result
}

func parseExternalAddrs(addrsStr string) map[string]string {
	result := make(map[string]string)
	if addrsStr == "" {
		return result
	}

	for _, spec := range strings.Split(addrsStr, ",") {
		parts := strings.SplitN(spec, "=", 2)
		if len(parts) != 2 {
			continue
		}
		nodeID := strings.TrimSpace(parts[0])
		address := strings.TrimSpace(parts[1])
		if address != "" {
			result[nodeID] = address
		}
	}
	return result
}

func parsePeerRouters(peersStr string) []router.RouterPeer {
	if peersStr == "" {
		return nil
	}

	items := strings.Split(peersStr, ",")
	peers := make([]router.RouterPeer, 0, len(items))
	for _, raw := range items {
		spec := strings.TrimSpace(raw)
		if spec == "" {
			continue
		}
		if strings.Contains(spec, "=") {
			parts := strings.SplitN(spec, "=", 2)
			name := strings.TrimSpace(parts[0])
			url := strings.TrimSpace(parts[1])
			if name == "" {
				name = url
			}
			peers = append(peers, router.RouterPeer{Name: name, URL: url})
			continue
		}
		peers = append(peers, router.RouterPeer{Name: spec, URL: spec})
	}
	return peers
}

func splitCSVList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func parseCSVAddrs(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		addr := strings.TrimSpace(part)
		if addr != "" {
			result = append(result, addr)
		}
	}
	return result
}

func parseServerDiagnostics(raw string) map[string]string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	result := make(map[string]string)
	for _, spec := range strings.Split(raw, ",") {
		spec = strings.TrimSpace(spec)
		if spec == "" {
			continue
		}
		parts := strings.SplitN(spec, "=", 2)
		nodeID := strings.TrimSpace(parts[0])
		addr := ""
		if len(parts) == 2 {
			addr = strings.TrimSpace(parts[1])
		}
		if nodeID != "" && addr != "" {
			result[nodeID] = addr
		}
	}
	return result
}

// routerSearchToken returns the bearer credential presented to the search
// service. MONOFS_CLUSTER_TOKEN is preferred when an operator rotates the
// service-to-service credential independently of the break-glass token.
func routerSearchToken() string {
	if token := strings.TrimSpace(os.Getenv("MONOFS_CLUSTER_TOKEN")); token != "" {
		return token
	}
	return strings.TrimSpace(os.Getenv("MONOFS_TOKEN"))
}

func envBool(key string, def bool) bool {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}

func envDuration(key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return def
	}
	return d
}

func envInt(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}
