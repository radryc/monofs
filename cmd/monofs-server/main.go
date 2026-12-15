// MonoFS Server - gRPC backend for MonoFS filesystem
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	kvsv1 "github.com/radryc/kvs/api/proto/kvs/v1"
	kvsgrpc "github.com/radryc/kvs/pkg/grpcserver"
	"github.com/radryc/kvs/pkg/kvsapi"
	"github.com/radryc/kvs/pkg/raftstore"
	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/diagnostics"
	"github.com/radryc/monofs/internal/fetcher"
	"github.com/radryc/monofs/internal/server"
	"github.com/radryc/monofs/internal/storage/clickhouse"
	"github.com/radryc/monofs/internal/storage/logengine"
	"github.com/radryc/monofs/internal/telemetry"
	"github.com/radryc/monofs/internal/telemetrycrypto"
	"github.com/radryc/monofs/internal/transport"
	"github.com/radryc/monofs/pkg/audit"
	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/monofs/pkg/authz/policy"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/reflection"
)

var (
	// Version information (injected at build time)
	Version   = "dev"
	Commit    = "unknown"
	BuildTime = "unknown"
)

// stringSlice is a flag that can be specified multiple times
type stringSlice []string

func (s *stringSlice) String() string {
	return strings.Join(*s, ",")
}

func (s *stringSlice) Set(value string) error {
	*s = append(*s, value)
	return nil
}

// kvsOffloaderAdapter implements kvsapi.FetcherOffloader using a fetcher.Client,
// routing KVS archive blobs through the fetcher tier (and on to MinIO).
type kvsOffloaderAdapter struct {
	client *fetcher.Client
}

func (a *kvsOffloaderAdapter) StoreBlob(ctx context.Context, blobHash string, content []byte) error {
	_, failed, err := a.client.StoreBlobBatch(ctx, "kvs-archive", map[string][]byte{blobHash: content})
	if err != nil {
		return err
	}
	if failed > 0 {
		return fmt.Errorf("fetcher rejected blob upload")
	}
	return nil
}

func (a *kvsOffloaderAdapter) FetchBlob(ctx context.Context, blobHash string) ([]byte, error) {
	req := &fetcher.FetchRequest{
		ContentID: blobHash,
		SourceKey: "kvs-archive",
		Priority:  3,
	}
	return a.client.FetchBlob(ctx, req, fetcher.SourceTypeBlob)
}

var _ kvsapi.FetcherOffloader = (*kvsOffloaderAdapter)(nil)

// initializeRuntimeOptimizations sets up Go runtime tuning for optimal performance.
// This reduces CPU usage during high-load operations, particularly in garbage collection
// and memory allocation.
func initializeRuntimeOptimizations() {
	// Tune GOGC: Higher values reduce GC frequency, trading memory for CPU
	// Default is 100; setting to 75 reduces GC pressure by ~15-20%
	gogc := os.Getenv("GOGC")
	if gogc == "" {
		gogc = "75"
	}
	debug.SetGCPercent(parseIntOrDefault(gogc, 75))

	// Reserve CPU cores for system: allows OS and other processes headroom
	// Default: use all CPU cores for the server
	numCPU := runtime.NumCPU()
	gomaxprocs := os.Getenv("GOMAXPROCS")
	if gomaxprocs == "" && numCPU > 2 {
		// Leave one core free for system tasks if we have more than 2 cores
		gomaxprocs = fmt.Sprintf("%d", numCPU-1)
	}
	if gomaxprocs != "" {
		if maxprocs, err := strconv.Atoi(gomaxprocs); err == nil {
			runtime.GOMAXPROCS(maxprocs)
		}
	}
}

func parseIntOrDefault(s string, defaultVal int) int {
	if i, err := strconv.Atoi(s); err == nil {
		return i
	}
	return defaultVal
}

func main() {
	// Performance tuning: Optimize GC and CPU usage
	initializeRuntimeOptimizations()

	addr := flag.String("addr", ":9000", "Server listen address")
	nodeID := flag.String("node-id", "", "Unique node identifier (required)")
	routerAddr := flag.String("router", "", "Router address for failover coordination (optional)")
	dbPath := flag.String("db-path", "/tmp/monofs-db", "NutsDB database path")
	dbSync := flag.Bool("db-sync", false, "Enable synchronous writes to NutsDB for durability (trade performance for data safety)")
	gitCache := flag.String("git-cache", "/tmp/monofs-git-cache", "Git repository cache directory")
	debug := flag.Bool("debug", false, "Enable debug logging (shorthand for --log-level=debug)")
	logLevel := flag.String("log-level", "info", "Log level: debug, info, warn, error")

	// Fetcher configuration
	var fetcherAddrs stringSlice
	flag.Var(&fetcherAddrs, "fetcher", "Fetcher service address (can be specified multiple times)")
	enablePrediction := flag.Bool("enable-prediction", false, "Enable access pattern prediction and prefetching")

	// Embedded KVS configuration
	kvsDataDir := flag.String("kvs-data-dir", "", "Embedded KVS data directory (empty disables KVS-backed repositories)")
	kvsAPIAddr := flag.String("kvs-api-addr", "", "Dialable gRPC address for this node's embedded KVS service (defaults to --addr)")
	kvsRaftAddr := flag.String("kvs-raft-addr", "", "Raft address for the embedded KVS store (empty keeps the embedded KVS store local-only)")
	kvsRaftAdvertiseAddr := flag.String("kvs-raft-advertise-addr", "", "Advertised Raft address for the embedded KVS store (defaults to --kvs-raft-addr)")
	kvsBootstrap := flag.Bool("kvs-bootstrap", false, "Bootstrap this node as the initial embedded KVS raft cluster member")
	kvsMaxHotVersions := flag.Int("kvs-max-hot-versions", 5, "Maximum number of hot versions retained in the embedded KVS store")
	kvsAuthToken := flag.String("kvs-auth-token", strings.TrimSpace(os.Getenv("KVS_AUTH_TOKEN")), "Bearer token required by the embedded KVS gRPC service (env KVS_AUTH_TOKEN)")
	kvsAllowUnauthenticated := flag.Bool("kvs-allow-unauthenticated", strings.EqualFold(strings.TrimSpace(os.Getenv("KVS_ALLOW_UNAUTHENTICATED")), "true"), "Serve the embedded KVS without authentication (development only; insecure)")
	var kvsPeers stringSlice
	flag.Var(&kvsPeers, "kvs-peer", "Embedded KVS peer in the form nodeID,apiAddress,raftAddress (repeatable)")

	// Doctor telemetry log engine
	logengineDir := flag.String("logengine-dir", "", "Directory for the doctor telemetry log engine (empty disables)")
	logengineCompactInterval := flag.Duration("logengine-compact-interval", 10*time.Minute, "Interval for background telemetry chunk compaction (0 disables)")
	logengineCompactAge := flag.Duration("logengine-compact-age", time.Hour, "Only compact telemetry chunks older than this")
	logengineCompactStartupDelay := flag.Duration("logengine-compact-startup-delay", logengine.DefaultCompactionStartupDelay, "Delay before the first background telemetry compaction after startup (0 disables the delay)")
	logengineRetention := flag.Duration("logengine-retention", 0, "Delete telemetry chunks older than this (0 disables)")
	logengineRetentionInterval := flag.Duration("logengine-retention-interval", time.Hour, "How often to run logengine retention")
	logengineRetentionPolicy := flag.Bool("logengine-retention-policy", false, "Use per-partition retention from the access policy (the global --logengine-retention value is the fallback)")
	logQuerySidecar := flag.String("logquery-sidecar", "", "Node-local DuckDB query sidecar address (host:port; empty uses the native scanner)")
	logQuerySidecarFallback := flag.Bool("logquery-sidecar-fallback", true, "Fall back to the native scanner when the DuckDB sidecar is unavailable")

	// Trace engine selection. Logs and metrics currently always use the local
	// logengine; only traces can be moved to an external engine.
	spanEngine := flag.String("spanengine", strings.TrimSpace(os.Getenv("MONOFS_SPANENGINE")), "Telemetry storage engine: logengine or clickhouse (default logengine)")
	clickhouseURL := flag.String("clickhouse-url", strings.TrimSpace(os.Getenv("MONOFS_CLICKHOUSE_URL")), "ClickHouse HTTP URL, e.g. http://clickhouse:8123")
	clickhouseDatabase := flag.String("clickhouse-database", "strata", "ClickHouse database for telemetry")
	clickhouseTable := flag.String("clickhouse-table", "spans", "ClickHouse table for spans")
	clickhouseLogsTable := flag.String("clickhouse-logs-table", "logs", "ClickHouse table for logs")
	clickhouseMetricsTable := flag.String("clickhouse-metrics-table", "metrics", "ClickHouse table for metrics")
	clickhouseTenant := flag.String("clickhouse-tenant", "default", "Tenant written to and queried from ClickHouse spans")
	clickhouseUser := flag.String("clickhouse-user", strings.TrimSpace(os.Getenv("MONOFS_CLICKHOUSE_USER")), "ClickHouse HTTP user")
	clickhousePassword := flag.String("clickhouse-password", strings.TrimSpace(os.Getenv("MONOFS_CLICKHOUSE_PASSWORD")), "ClickHouse HTTP password")
	clickhouseRetention := flag.Duration("clickhouse-retention", 30*24*time.Hour, "ClickHouse span TTL")
	telemetryMaxQueryChunks := flag.Int("telemetry-max-query-chunks", 20000, "Maximum candidate chunks one telemetry query may inspect")
	telemetryMaxQueryRecords := flag.Int64("telemetry-max-query-records", 1000000, "Maximum records one telemetry streaming query may yield")
	telemetryEncryption := flag.String("telemetry-encryption", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_ENCRYPTION")), "Telemetry encryption: off, read, or envelope (default off)")
	telemetryEncryptionMode := flag.String("telemetry-encryption-mode", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_ENCRYPTION_MODE")), "Telemetry encryption read policy: observe or enforce (default observe)")
	telemetryEncryptionKeysFile := flag.String("telemetry-encryption-keys-file", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_ENCRYPTION_KEYS_FILE")), "Path to the telemetry encryption key file")
	telemetryEncryptionKeysJSON := flag.String("telemetry-encryption-keys-json", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_ENCRYPTION_KEYS_JSON")), "Inline telemetry encryption key JSON")
	telemetryEncryptionTenant := flag.String("telemetry-encryption-tenant", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_ENCRYPTION_TENANT")), "Tenant used for telemetry encryption keys (default default)")
	clickhouseEncryption := flag.String("clickhouse-encryption", strings.TrimSpace(os.Getenv("MONOFS_CLICKHOUSE_ENCRYPTION")), "ClickHouse encryption: inherit, off, read, or envelope (default inherit)")
	telemetrySearch := flag.String("telemetry-search", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_SEARCH")), "Encrypted candidate search: off or sse (default off)")
	telemetrySearchKey := flag.String("telemetry-search-key", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_SEARCH_KEY")), "Base64 32-byte search key for encrypted candidate search")
	telemetrySearchTenant := flag.String("telemetry-search-tenant", strings.TrimSpace(os.Getenv("MONOFS_TELEMETRY_SEARCH_TENANT")), "Tenant used for search index keys (default default)")
	telemetrySearchNgram := flag.Int("telemetry-search-ngram", 3, "Character ngram size for encrypted regex search (0 disables)")

	// Metrics
	metricsAddr := flag.String("metrics-addr", ":9100", "Listen address for Prometheus /metrics endpoint (empty disables)")
	adminToken := flag.String("admin-token", strings.TrimSpace(os.Getenv("MONOFS_ADMIN_TOKEN")), "Bearer token for /admin endpoints (empty disables them)")
	checkpointRoot := flag.String("checkpoint-root", "", "Directory that may hold metadata checkpoints (default: parent of --db)")

	// Access policy (repo-managed ACL) enforcement on read RPCs. Disabled
	// unless a policy source is configured; observe unless --access-enforce.
	accessPolicyURL := flag.String("access-policy-url", strings.TrimSpace(os.Getenv("MONOFS_ACCESS_POLICY_URL")), "URL of the compiled access policy bundle (e.g. the router /api/access/policy endpoint)")
	accessPolicyFile := flag.String("access-policy-file", strings.TrimSpace(os.Getenv("MONOFS_ACCESS_POLICY_FILE")), "Local compiled access policy file (dev alternative to --access-policy-url)")
	accessPolicyToken := flag.String("access-policy-token", strings.TrimSpace(os.Getenv("MONOFS_ACCESS_POLICY_TOKEN")), "Bearer token for fetching the access policy bundle")
	accessPolicyInterval := flag.Duration("access-policy-interval", 30*time.Second, "Access policy refresh interval")
	accessEnforce := flag.Bool("access-enforce", strings.EqualFold(strings.TrimSpace(os.Getenv("MONOFS_ACCESS_ENFORCE")), "true"), "Enforce access policy on read RPCs (default false: observe only)")
	internalToken := flag.String("internal-token", strings.TrimSpace(os.Getenv("MONOFS_TOKEN")), "Cluster-internal token; calls presenting it via x-monofs-internal bypass policy (defaults to MONOFS_TOKEN)")
	authzOIDCIssuer := flag.String("oidc-issuer", strings.TrimSpace(os.Getenv("MONOFS_OIDC_ISSUER")), "OIDC issuer for bearer token verification")
	authzOIDCAudience := flag.String("oidc-audience", strings.TrimSpace(os.Getenv("MONOFS_OIDC_AUDIENCE")), "OIDC audience for bearer token verification")
	authzOIDCJWKSURL := flag.String("oidc-jwks-url", strings.TrimSpace(os.Getenv("MONOFS_OIDC_JWKS_URL")), "OIDC JWKS URL (discovered from the issuer when empty)")
	authzBreakGlass := flag.String("break-glass-token", strings.TrimSpace(os.Getenv("MONOFS_BREAK_GLASS_TOKEN")), "Break-glass admin bearer token")

	flag.Parse()

	if *nodeID == "" {
		fmt.Fprintln(os.Stderr, "Error: --node-id is required")
		flag.Usage()
		os.Exit(1)
	}
	// Resolve transport security once; the gRPC listener, the fetcher client,
	// and server-side forwarding all use this configuration.
	tlsTransport, err := transport.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "load transport config: %v\n", err)
		os.Exit(1)
	}
	telemetryCfg, err := telemetry.LoadConfig("monofs-server")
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
		handler = telemetry.WrapSlogHandler(handler, "monofs.server")
	}
	logger := slog.New(handler)
	slog.SetDefault(logger)
	if telemetryHandle.Enabled() {
		telemetry.EmitInfo(context.Background(), "monofs.server", "monofs server telemetry enabled")
	}

	logger.Info("starting monofs-server",
		"version", Version,
		"commit", Commit,
		"build_time", BuildTime,
		"addr", *addr,
		"node_id", *nodeID)

	// Node-side access control: verify bearer tokens and, when enforcing,
	// filter read RPCs by the compiled access policy.
	var accessVerifiers []authz.TokenVerifier
	if strings.TrimSpace(*authzOIDCIssuer) != "" && strings.TrimSpace(*authzOIDCAudience) != "" {
		oidcVerifier, oidcErr := authz.NewOIDCVerifier(authz.OIDCConfig{
			Issuer:   strings.TrimSpace(*authzOIDCIssuer),
			Audience: strings.TrimSpace(*authzOIDCAudience),
			JWKSURL:  strings.TrimSpace(*authzOIDCJWKSURL),
		})
		if oidcErr != nil {
			logger.Error("failed to configure OIDC verifier", "error", oidcErr)
			os.Exit(1)
		}
		accessVerifiers = append(accessVerifiers, oidcVerifier)
	}
	if bg := strings.TrimSpace(*authzBreakGlass); bg != "" {
		accessVerifiers = append(accessVerifiers, authz.NewBreakGlassVerifier(bg, "break-glass-admin"))
	}
	var accessVerifier authz.TokenVerifier = authz.NoopVerifier{}
	switch len(accessVerifiers) {
	case 1:
		accessVerifier = accessVerifiers[0]
	case 2:
		accessVerifier = authz.NewChainVerifier(accessVerifiers...)
	}
	accessControl := server.NewAccessControl(server.AccessControlOptions{
		Verifier:      accessVerifier,
		InternalToken: strings.TrimSpace(*internalToken),
		PolicyFile:    strings.TrimSpace(*accessPolicyFile),
		PolicyURL:     strings.TrimSpace(*accessPolicyURL),
		PolicyToken:   strings.TrimSpace(*accessPolicyToken),
		Interval:      *accessPolicyInterval,
		Enforce:       *accessEnforce,
		Logger:        logger,
	})
	auditEmitter, auditErr := audit.NewServiceEmitter(audit.ConfigFromEnv("monofs-server"))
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

	if accessControl != nil {
		go accessControl.Run(context.Background())
		if auditEmitter != nil {
			accessControl.SetAuditEmitter(auditEmitter)
		}
		logger.Info("access policy enabled",
			"url", strings.TrimSpace(*accessPolicyURL),
			"file", strings.TrimSpace(*accessPolicyFile),
			"enforce_read", *accessEnforce)
	}

	// Create listener
	lis, err := net.Listen("tcp", *addr)
	if err != nil {
		logger.Error("failed to listen", "error", err)
		os.Exit(1)
	}

	if *kvsBootstrap && *kvsRaftAddr == "" {
		logger.Error("invalid kvs configuration", "error", "--kvs-bootstrap requires --kvs-raft-addr")
		os.Exit(1)
	}
	if strings.TrimSpace(*kvsRaftAdvertiseAddr) != "" && *kvsRaftAddr == "" {
		logger.Error("invalid kvs configuration", "error", "--kvs-raft-advertise-addr requires --kvs-raft-addr")
		os.Exit(1)
	}

	// Create fetcher client early so KVS can use it as a blob offloader.
	var kvsOffloader kvsapi.FetcherOffloader
	if len(fetcherAddrs) > 0 {
		kvsClientCfg := fetcher.DefaultClientConfig()
		kvsClientCfg.FetcherAddresses = []string(fetcherAddrs)
		kvsClientCfg.Transport = tlsTransport
		if fc, fcErr := fetcher.NewClient(kvsClientCfg, logger); fcErr != nil {
			logger.Warn("failed to create fetcher client for KVS offloading, archived blobs will stay local",
				"error", fcErr)
		} else {
			kvsOffloader = &kvsOffloaderAdapter{client: fc}
			logger.Info("KVS fetcher offloader configured",
				"fetcher_count", len(fetcherAddrs))
		}
	}

	// Initialize the embedded KVS store before the gRPC server so its
	// authentication interceptors can be installed at construction time.
	var kvsStore *raftstore.Store
	var kvsService kvsv1.KVStoreServer
	var kvsServerOpts []grpc.ServerOption
	// kvsHandlesTransport is set when the KVS constructor installed the
	// transport credentials for the whole gRPC server, so the storage service
	// does not add a second grpc.Creds option.
	kvsHandlesTransport := false
	if strings.TrimSpace(*kvsDataDir) != "" {
		peerDefs, peerErr := parseKVSPeers(kvsPeers)
		if peerErr != nil {
			logger.Error("failed to parse kvs peers", "error", peerErr)
			os.Exit(1)
		}
		apiAddr := strings.TrimSpace(*kvsAPIAddr)
		if apiAddr == "" {
			apiAddr = *addr
		}
		kvsStore, err = raftstore.Open(raftstore.Config{
			NodeID:         *nodeID,
			DataDir:        *kvsDataDir,
			RaftAddress:    strings.TrimSpace(*kvsRaftAddr),
			RaftAdvertise:  strings.TrimSpace(*kvsRaftAdvertiseAddr),
			APIAddress:     apiAddr,
			Peers:          peerDefs,
			Bootstrap:      *kvsBootstrap,
			MaxHotVersions: *kvsMaxHotVersions,
			LogOutput:      os.Stdout,
			Offloader:      kvsOffloader,
		})
		if err != nil {
			logger.Error("failed to create embedded kvs store", "error", err)
			os.Exit(1)
		}
		switch {
		case strings.TrimSpace(*kvsAuthToken) != "":
			if tlsTransport.Required() {
				// Required mode: KVS installs the shared TLS/mTLS server
				// options alongside bearer auth.
				kvsService, kvsServerOpts, err = kvsgrpc.NewWithAuthAndTLS(kvsStore, kvsgrpc.Config{AuthToken: strings.TrimSpace(*kvsAuthToken)})
				kvsHandlesTransport = true
			} else {
				kvsService, kvsServerOpts, err = kvsgrpc.NewWithAuth(kvsStore, kvsgrpc.Config{AuthToken: strings.TrimSpace(*kvsAuthToken)})
			}
			if err != nil {
				logger.Error("failed to configure embedded kvs authentication", "error", err)
				os.Exit(1)
			}
		case *kvsAllowUnauthenticated:
			logger.Warn("embedded kvs authentication disabled via --kvs-allow-unauthenticated; do not use in production")
			kvsService = kvsgrpc.New(kvsStore, kvsgrpc.Config{})
		default:
			logger.Error("embedded kvs requires authentication: set --kvs-auth-token or KVS_AUTH_TOKEN (or --kvs-allow-unauthenticated for local development)")
			os.Exit(1)
		}
		logger.Info("embedded kvs store initialized",
			"data_dir", *kvsDataDir,
			"api_addr", apiAddr,
			"raft_addr", strings.TrimSpace(*kvsRaftAddr),
			"peer_count", len(peerDefs),
			"bootstrap", *kvsBootstrap,
			"authenticated", strings.TrimSpace(*kvsAuthToken) != "")
	}

	// Create gRPC server with raised message limits for inline dep blobs.
	// When the embedded KVS installed TLS options, they cover every service on
	// this server, so adding our own grpc.Creds would be a duplicate.
	serverOpts := []grpc.ServerOption{
		grpc.StatsHandler(telemetry.NewGRPCServerStatsHandler()),
		grpc.MaxRecvMsgSize(1024 * 1024 * 1024), // 1 GB
		grpc.MaxSendMsgSize(1024 * 1024 * 1024),
		// Accept keepalive pings from long-idle clients (e.g. guardian's
		// result-processor) without kicking them with ENHANCE_YOUR_CALM.
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             5 * time.Second,
			PermitWithoutStream: true,
		}),
	}
	if accessControl != nil {
		serverOpts = append(serverOpts,
			grpc.ChainUnaryInterceptor(accessControl.UnaryInterceptor()),
			grpc.ChainStreamInterceptor(accessControl.StreamInterceptor()),
		)
	}
	if !kvsHandlesTransport {
		transportServerOpt, transportErr := tlsTransport.ServerOption()
		if transportErr != nil {
			logger.Error("failed to configure transport security", "error", transportErr)
			os.Exit(1)
		}
		serverOpts = append(serverOpts, transportServerOpt)
	}
	serverOpts = append(serverOpts, kvsServerOpts...)
	grpcServer := grpc.NewServer(serverOpts...)

	// Create server with NutsDB backend
	srv, err := server.NewServer(*nodeID, *addr, *dbPath, *gitCache, *dbSync, logger)
	if err != nil {
		logger.Error("failed to create server", "error", err)
		os.Exit(1)
	}
	srv.SetInternalToken(strings.TrimSpace(*internalToken))
	if strings.TrimSpace(*internalToken) == "" {
		logger.Warn("telemetry SQL RPCs are disabled: set --internal-token or MONOFS_TOKEN")
	}
	srv.SetTransport(tlsTransport)
	srv.SetAccessControl(accessControl)

	if kvsStore != nil {
		srv.SetKVSStore(kvsStore)
		kvsv1.RegisterKVStoreServer(grpcServer, kvsService)
		kvsStore.StartPurge(context.Background(), 5*time.Minute)
		logger.Info("embedded kvs enabled",
			"authenticated", strings.TrimSpace(*kvsAuthToken) != "")
	}

	// Configure fetcher client and prediction if enabled
	if len(fetcherAddrs) > 0 && *enablePrediction {
		if err := srv.ConfigureFetcher([]string(fetcherAddrs)); err != nil {
			logger.Warn("failed to configure fetcher client, continuing without prediction",
				"error", err)
		} else {
			logger.Info("prediction and prefetching enabled",
				"fetcher_count", len(fetcherAddrs),
				"fetcher_addrs", fetcherAddrs)
		}
	} else if len(fetcherAddrs) > 0 {
		logger.Info("fetcher addresses provided but prediction not enabled, use --enable-prediction to enable")
	}

	// Enable server-side request forwarding if router is configured
	if *routerAddr != "" {
		if err := srv.EnableForwarding(*routerAddr, 30*time.Second); err != nil {
			logger.Warn("failed to enable forwarding, continuing without it",
				"error", err,
				"router", *routerAddr)
		} else {
			logger.Info("server-side request forwarding enabled",
				"router", *routerAddr)
		}
	}

	// Initialize the telemetry backend. Logs and metrics always use the local
	// logengine; spans can optionally be routed to ClickHouse.
	traceEngine, err := server.ParseSpanEngine(*spanEngine)
	if err != nil {
		logger.Error("invalid span engine", "value", *spanEngine, "error", err)
		os.Exit(1)
	}

	globalSetting, err := telemetrycrypto.ParseSetting(*telemetryEncryption)
	if err != nil {
		logger.Error("invalid telemetry encryption setting", "value", *telemetryEncryption, "error", err)
		os.Exit(1)
	}

	clickhouseMode := strings.ToLower(strings.TrimSpace(*clickhouseEncryption))
	if clickhouseMode == "" {
		clickhouseMode = "inherit"
	}
	var clickhouseSetting telemetrycrypto.Setting
	switch clickhouseMode {
	case "inherit":
		clickhouseSetting = globalSetting
	case "off", "false", "disabled":
	case "read", "decrypt", "decrypt-only", "read-only":
		clickhouseSetting = telemetrycrypto.Setting{Read: true}
	case "envelope", "on", "true", "enabled":
		clickhouseSetting = telemetrycrypto.Setting{Write: true, Read: true}
	default:
		logger.Error("invalid ClickHouse encryption mode", "value", *clickhouseEncryption, "want", "inherit, off, read or envelope")
		os.Exit(1)
	}

	encryptionMode := telemetrycrypto.Mode(strings.ToLower(strings.TrimSpace(*telemetryEncryptionMode)))
	if encryptionMode == "" {
		encryptionMode = telemetrycrypto.ModeObserve
	}
	newEncryptionProvider := func(setting telemetrycrypto.Setting) (*telemetrycrypto.Provider, error) {
		if !setting.Write && !setting.Read {
			return nil, nil
		}
		return telemetrycrypto.LoadProvider(telemetrycrypto.Config{
			Enabled:     setting.Write,
			DecryptOnly: setting.Read && !setting.Write,
			Mode:        encryptionMode,
			Tenant:      strings.TrimSpace(*telemetryEncryptionTenant),
			KeysFile:    *telemetryEncryptionKeysFile,
			KeysJSON:    *telemetryEncryptionKeysJSON,
		})
	}
	telemetryEnc, err := newEncryptionProvider(globalSetting)
	if err != nil {
		logger.Error("invalid telemetry encryption configuration", "error", err)
		os.Exit(1)
	}
	var clickhouseEnc *telemetrycrypto.Provider
	if clickhouseSetting == globalSetting {
		clickhouseEnc = telemetryEnc
	} else {
		clickhouseEnc, err = newEncryptionProvider(clickhouseSetting)
		if err != nil {
			logger.Error("invalid ClickHouse encryption configuration", "error", err)
			os.Exit(1)
		}
	}
	if telemetryEnc != nil {
		logger.Info("telemetry encryption configured",
			"write", globalSetting.Write,
			"read", globalSetting.Read,
			"mode", telemetryEnc.Mode(),
			"tenant", telemetryEnc.Tenant(),
			"root_key_id", telemetryEnc.RootKeyID())
	}
	if clickhouseEnc != nil && clickhouseEnc != telemetryEnc {
		logger.Info("ClickHouse encryption configured",
			"write", clickhouseSetting.Write,
			"read", clickhouseSetting.Read,
			"mode", clickhouseEnc.Mode(),
			"tenant", clickhouseEnc.Tenant(),
			"root_key_id", clickhouseEnc.RootKeyID())
	}

	searchIndexConfig, err := logengine.ParseSearchIndexConfig(*telemetrySearch, *telemetrySearchKey, *telemetrySearchTenant, *telemetrySearchNgram)
	if err != nil {
		logger.Error("invalid telemetry search configuration", "error", err)
		os.Exit(1)
	}
	if searchIndexConfig != nil {
		logger.Info("telemetry search index enabled",
			"tenant", searchIndexConfig.Tenant,
			"ngram_size", searchIndexConfig.NgramSize)
	}

	var clickhouseStore *clickhouse.TraceStore
	if traceEngine == server.SpanEngineClickHouse {
		store, err := clickhouse.New(clickhouse.Config{
			URL:          *clickhouseURL,
			Database:     *clickhouseDatabase,
			Table:        *clickhouseTable,
			LogsTable:    *clickhouseLogsTable,
			MetricsTable: *clickhouseMetricsTable,
			Tenant:       *clickhouseTenant,
			User:         *clickhouseUser,
			Password:     *clickhousePassword,
			Retention:    *clickhouseRetention,
			Encryption:   clickhouseEnc,
		})
		if err != nil {
			logger.Error("failed to configure ClickHouse trace store", "error", err)
			os.Exit(1)
		}
		bootstrapCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err = store.Bootstrap(bootstrapCtx)
		cancel()
		if err != nil {
			logger.Error("failed to bootstrap ClickHouse trace schema", "error", err)
			os.Exit(1)
		}
		clickhouseStore = store
		defer clickhouseStore.Close()
		logger.Info("doctor telemetry uses ClickHouse",
			"url", *clickhouseURL,
			"database", *clickhouseDatabase,
			"spans_table", *clickhouseTable,
			"logs_table", *clickhouseLogsTable,
			"metrics_table", *clickhouseMetricsTable,
			"tenant", *clickhouseTenant,
			"encryption", clickhouseEnc != nil)
	}

	var stopLogEngine func()
	var localBackend server.DoctorBackend
	if dir := strings.TrimSpace(*logengineDir); dir != "" && traceEngine == server.SpanEngineClickHouse {
		logger.Warn("logengine directory is ignored because --spanengine=clickhouse", "dir", dir)
	}
	if dir := strings.TrimSpace(*logengineDir); dir != "" && traceEngine == server.SpanEngineLogEngine {
		if err := os.MkdirAll(dir, 0755); err != nil {
			logger.Error("failed to create logengine directory", "error", err)
			os.Exit(1)
		}
		le := logengine.New(logengine.NewMockS3Store(dir), logengine.Config{
			LocalCacheDir:   dir,
			ChunkDuration:   5 * time.Minute,
			MaxQueryChunks:  *telemetryMaxQueryChunks,
			MaxQueryRecords: *telemetryMaxQueryRecords,
			Encryption:      telemetryEnc,
			SearchIndex:     searchIndexConfig,
		})
		compactCtx, compactCancel := context.WithCancel(context.Background())
		stopLogEngine = compactCancel
		if *logengineCompactInterval > 0 {
			le.RunCompactorWithStartupDelay(compactCtx, *logengineCompactInterval, *logengineCompactAge, *logengineCompactStartupDelay)
			logger.Info("doctor logengine compaction enabled",
				"interval", logengineCompactInterval.String(),
				"min_age", logengineCompactAge.String(),
				"startup_delay", logengineCompactStartupDelay.String())
		}
		if *logengineRetentionPolicy {
			resolver := policyRetentionResolver{access: accessControl, fallback: *logengineRetention}
			le.RunRetentionWithPolicy(compactCtx, *logengineRetentionInterval, resolver, *logengineRetention)
			logger.Info("doctor logengine policy retention enabled",
				"fallback_max_age", logengineRetention.String(),
				"interval", logengineRetentionInterval.String())
		} else if *logengineRetention > 0 {
			le.RunRetention(compactCtx, *logengineRetentionInterval, *logengineRetention)
			logger.Info("doctor logengine retention enabled",
				"max_age", logengineRetention.String(),
				"interval", logengineRetentionInterval.String())
		}
		localBackend = le
		logger.Info("doctor logengine enabled", "dir", dir)

		if sidecarAddr := strings.TrimSpace(*logQuerySidecar); sidecarAddr != "" {
			conn, err := grpc.NewClient(sidecarAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				logger.Error("failed to connect to logquery sidecar", "addr", sidecarAddr, "error", err)
				os.Exit(1)
			}
			defer conn.Close()
			srv.SetLogQuerySidecar(pb.NewMonoFSClient(conn), *logQuerySidecarFallback, traceEngine == server.SpanEngineLogEngine)
			logger.Info("doctor DuckDB query sidecar enabled",
				"addr", sidecarAddr,
				"fallback", *logQuerySidecarFallback,
				"proxy_traces", traceEngine == server.SpanEngineLogEngine)
		}
	}

	switch traceEngine {
	case server.SpanEngineLogEngine:
		if localBackend != nil {
			srv.SetDoctorBackend(localBackend)
		}
	case server.SpanEngineClickHouse:
		if strings.TrimSpace(*logQuerySidecar) != "" {
			logger.Warn("logquery sidecar is ignored because telemetry uses ClickHouse", "addr", *logQuerySidecar)
		}
		srv.SetDoctorBackend(clickhouseStore)
	default:
		logger.Error("unsupported span engine", "value", traceEngine)
		os.Exit(1)
	}

	srv.Register(grpcServer)

	// Enable reflection for debugging with grpcurl
	reflection.Register(grpcServer)

	// Start the diagnostics HTTP server (metrics; pprof only when
	// MONOFS_DIAGNOSTICS_PPROF=true), separate from gRPC. The admin token
	// additionally enables the metadata checkpoint endpoint used by the
	// backup worker (P0-10 T1.1).
	diagMux := diagnostics.NewHandler()
	if token := strings.TrimSpace(*adminToken); token != "" {
		root := strings.TrimSpace(*checkpointRoot)
		if root == "" {
			root = filepath.Dir(*dbPath)
		}
		absRoot, err := filepath.Abs(root)
		if err != nil {
			logger.Error("invalid checkpoint root", "error", err)
			os.Exit(1)
		}
		diagMux.HandleFunc("/admin/checkpoint", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			auth := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
			if subtle.ConstantTimeCompare([]byte(auth), []byte(token)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			var req struct {
				Dir string `json:"dir"`
			}
			if r.Body != nil {
				_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req)
			}
			dir := strings.TrimSpace(req.Dir)
			if dir == "" {
				dir = filepath.Join(absRoot, "checkpoint-"+time.Now().UTC().Format("20060102T150405Z"))
			}
			if !filepath.IsAbs(dir) {
				dir = filepath.Join(absRoot, dir)
			}
			abs, err := filepath.Abs(dir)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if abs != absRoot && !strings.HasPrefix(abs, absRoot+string(os.PathSeparator)) {
				http.Error(w, "checkpoint path escapes the checkpoint root", http.StatusForbidden)
				return
			}
			// Pebble refuses a non-empty target. The checkpoint root is
			// dedicated to backup jobs, so replace the previous snapshot.
			if _, err := os.Stat(abs); err == nil {
				if err := os.RemoveAll(abs); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
			}
			if err := srv.Checkpoint(abs); err != nil {
				logger.Error("metadata checkpoint failed", "dir", abs, "error", err)
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			logger.Info("metadata checkpoint written", "dir", abs)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"dir": abs})
		})
	}
	diagServer := diagnostics.StartServerWithMux(logger, "monofs-server", strings.TrimSpace(*metricsAddr), diagMux)
	defer diagnostics.ShutdownServer(logger, "monofs-server", diagServer)

	// Start serving in background
	go func() {
		logger.Info("server listening", "addr", *addr)
		if err := grpcServer.Serve(lis); err != nil {
			logger.Error("server error", "error", err)
		}
	}()

	// Handle shutdown with graceful failover
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	sig := <-sigCh
	logger.Info("received signal, initiating graceful shutdown", "signal", sig)

	if stopLogEngine != nil {
		stopLogEngine()
	}

	// Attempt graceful failover if router address is configured
	if *routerAddr != "" {
		if err := requestFailover(tlsTransport, *routerAddr, *nodeID, logger); err != nil {
			logger.Warn("failover request failed", "error", err)
		} else {
			logger.Info("failover completed successfully")
		}
	}

	// Close server resources
	srv.Close()

	// Graceful stop with timeout
	stopCh := make(chan struct{})
	go func() {
		grpcServer.GracefulStop()
		close(stopCh)
	}()

	select {
	case <-stopCh:
		logger.Info("server stopped gracefully")
	case <-time.After(30 * time.Second):
		logger.Warn("graceful shutdown timeout, forcing stop")
		grpcServer.Stop()
	}

	logger.Info("server stopped")
}

func newMetricsHandler() http.Handler {
	return diagnostics.NewHandler()
}

func requestFailover(tr transport.Config, routerAddr, nodeID string, logger *slog.Logger) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	logger.Info("connecting to router for failover", "router", routerAddr)

	transportOpt, err := tr.DialOption()
	if err != nil {
		return fmt.Errorf("configure transport for router: %w", err)
	}
	conn, err := grpc.DialContext(ctx, routerAddr,
		transportOpt,
		grpc.WithBlock())
	if err != nil {
		return fmt.Errorf("failed to connect to router: %w", err)
	}
	defer conn.Close()

	client := pb.NewMonoFSRouterClient(conn)

	resp, err := client.RequestFailover(ctx, &pb.FailoverRequest{
		SourceNodeId: nodeID,
		Timestamp:    time.Now().Unix(),
	})
	if err != nil {
		return fmt.Errorf("failover RPC failed: %w", err)
	}

	if !resp.Success {
		return fmt.Errorf("failover rejected: %s", resp.Message)
	}

	logger.Info("failover accepted",
		"target_node", resp.TargetNodeId,
		"message", resp.Message)

	return nil
}

func parseKVSPeers(values []string) ([]raftstore.Peer, error) {
	peers := make([]raftstore.Peer, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		parts := strings.Split(trimmed, ",")
		if len(parts) != 3 {
			return nil, fmt.Errorf("invalid kvs peer %q: expected nodeID,apiAddress,raftAddress", value)
		}
		peer := raftstore.Peer{
			NodeID:      strings.TrimSpace(parts[0]),
			APIAddress:  strings.TrimSpace(parts[1]),
			RaftAddress: strings.TrimSpace(parts[2]),
		}
		if peer.NodeID == "" || peer.APIAddress == "" || peer.RaftAddress == "" {
			return nil, fmt.Errorf("invalid kvs peer %q: nodeID, apiAddress, and raftAddress are required", value)
		}
		peers = append(peers, peer)
	}
	return peers, nil
}

// policyRetentionResolver bridges the compiled access-policy quota bundle to
// the logengine retention pass. It reads the latest policy on every call so a
// policy refresh does not require a server restart.
type policyRetentionResolver struct {
	access   *server.AccessControl
	fallback time.Duration
}

func (r policyRetentionResolver) current() *policy.Policy {
	if r.access == nil {
		return nil
	}
	return r.access.Policy()
}

func (r policyRetentionResolver) Retention(partition string, signal logengine.Signal) (time.Duration, bool) {
	if compiled := r.current(); compiled != nil {
		quota := compiled.QuotaForPartition(partition)
		if raw := retentionValue(quota, signal); strings.TrimSpace(raw) != "" {
			if parsed, err := policy.ParseQuotaDuration(raw); err == nil {
				return parsed, true
			}
		}
	}
	if r.fallback > 0 {
		return r.fallback, true
	}
	return 0, false
}

func (r policyRetentionResolver) Ready() bool {
	for _, signal := range []logengine.Signal{logengine.SignalLogs, logengine.SignalMetrics, logengine.SignalTraces} {
		if _, ok := r.MinRetention(signal); ok {
			return true
		}
	}
	return false
}

func (r policyRetentionResolver) MinRetention(signal logengine.Signal) (time.Duration, bool) {
	compiled := r.current()
	var shortest time.Duration
	if compiled != nil {
		for _, partition := range compiled.KnownPartitions() {
			if value, ok := r.Retention(partition, signal); ok && value > 0 {
				if shortest == 0 || value < shortest {
					shortest = value
				}
			}
		}
		if shortest == 0 {
			quota := compiled.QuotaForPartition("")
			if raw := retentionValue(quota, signal); strings.TrimSpace(raw) != "" {
				if parsed, err := policy.ParseQuotaDuration(raw); err == nil {
					shortest = parsed
				}
			}
		}
	}
	if shortest > 0 {
		return shortest, true
	}
	if r.fallback > 0 {
		return r.fallback, true
	}
	return 0, false
}

func retentionValue(quota policy.Quota, signal logengine.Signal) string {
	if quota.Storage == nil {
		return ""
	}
	switch signal {
	case logengine.SignalLogs:
		return quota.Storage.RetentionLogs
	case logengine.SignalMetrics:
		return quota.Storage.RetentionMetrics
	case logengine.SignalTraces:
		return quota.Storage.RetentionTraces
	default:
		return ""
	}
}
