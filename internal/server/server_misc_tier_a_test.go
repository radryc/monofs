package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/metastore"
	"github.com/radryc/monofs/internal/storage/logengine"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestServerMiscRPCsTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := newDirectoryTestServer(t)

	// Register wires the RPC surface.
	grpcServer := grpc.NewServer()
	server.Register(grpcServer)
	grpcServer.Stop()

	if server.NodeID() != "test-node" {
		t.Fatalf("NodeID = %q", server.NodeID())
	}
	resp, err := server.Authenticate(ctx, &pb.AuthRequest{Token: "token"})
	if err != nil || !resp.GetSuccess() || resp.GetSessionId() != "session-test-node" {
		t.Fatalf("Authenticate = %+v, %v", resp, err)
	}

	// Predictor stats without a predictor, then with one.
	stats, err := server.GetPredictorStats(ctx, &pb.PredictorStatsRequest{})
	if err != nil || stats.Enabled {
		t.Fatalf("nil predictor stats = %+v, %v", stats, err)
	}
	server.prefetchHits.Add(3)
	server.prefetchMisses.Add(1)
	config := DefaultPredictorConfig()
	config.CleanupInterval = time.Hour
	server.predictor = NewPredictor(nil, config, slog.New(slog.NewTextHandler(io.Discard, nil)))
	stats, err = server.GetPredictorStats(ctx, &pb.PredictorStatsRequest{})
	if err != nil || !stats.Enabled {
		t.Fatalf("predictor stats = %+v, %v", stats, err)
	}
	if stats.HitRate != 0.75 {
		t.Fatalf("hit rate = %v", stats.HitRate)
	}
	if hits, misses := server.GetPrefetchStats(); hits != 3 || misses != 1 {
		t.Fatalf("prefetch stats = %d, %d", hits, misses)
	}

	// Fetcher configuration and blob injection.
	if err := server.ConfigureFetcher(nil); err == nil {
		t.Fatal("expected missing fetcher error")
	}
	server.SetBlobFetcher(&fakeBlobFetcher{})
	if server.blobFetcher == nil {
		t.Fatal("blob fetcher not set")
	}

	// Node info reflects the configured node.
	info, err := server.GetNodeInfo(ctx, &pb.NodeInfoRequest{})
	if err != nil || info.GetNodeId() != "test-node" {
		t.Fatalf("GetNodeInfo = %+v, %v", info, err)
	}

	// Page size normalisation.
	if got := normalizeListPageSize(0, 10, 100); got != 10 {
		t.Fatalf("fallback page size = %d", got)
	}
	if got := normalizeListPageSize(-1, 10, 100); got != 10 {
		t.Fatalf("negative page size = %d", got)
	}
	if got := normalizeListPageSize(500, 10, 100); got != 100 {
		t.Fatalf("max page size = %d", got)
	}
	if got := normalizeListPageSize(20, 10, 100); got != 20 {
		t.Fatalf("page size = %d", got)
	}
}

func registerTestRepo(t *testing.T, server *Server, storageID, displayPath, source, guardianURL, backend string) {
	t.Helper()
	req := &pb.RegisterRepositoryRequest{StorageId: storageID, DisplayPath: displayPath, Source: source, GuardianUrl: guardianURL}
	if backend != "" {
		req.FetchConfig = map[string]string{"storage_backend": backend}
	}
	if _, err := server.RegisterRepository(context.Background(), req); err != nil {
		t.Fatalf("RegisterRepository(%s): %v", displayPath, err)
	}
}

func TestRepositoryListingAndOnboardingTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := newDirectoryTestServer(t)

	registerTestRepo(t, server, "s-alpha-one", "alpha/one", "https://example.com/one", "", "")
	registerTestRepo(t, server, "s-alpha-two", "alpha/two", "https://example.com/two", "", "")
	registerTestRepo(t, server, "s-beta", "beta/three", "https://example.com/three", "", "")
	registerTestRepo(t, server, "s-guardian-p1", "guardian/p1", "https://guardian/p1", "https://guardian/p1", "")
	registerTestRepo(t, server, "s-guardian-p2", "guardian/p2", "https://guardian/p2", "https://guardian/p2", "")
	registerTestRepo(t, server, "s-guardian-system", "guardian-system", "https://guardian/system", "https://guardian/system", "")
	// Re-registering updates mutable fields.
	if _, err := server.RegisterRepository(ctx, &pb.RegisterRepositoryRequest{
		StorageId: "s-alpha-one", DisplayPath: "alpha/one", Source: "https://example.com/one-updated", GuardianUrl: "https://guardian/one",
	}); err != nil {
		t.Fatal(err)
	}

	// Prefix filter and details.
	resp, err := server.ListRepositories(ctx, &pb.ListRepositoriesRequest{Prefix: "alpha/", IncludeDetails: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetRepositoryIds()) != 2 || len(resp.GetRepositories()) != 2 {
		t.Fatalf("alpha list = %+v", resp)
	}
	for _, record := range resp.GetRepositories() {
		if record.GetStorageId() == "s-alpha-one" && record.GetSource() != "https://example.com/one-updated" {
			t.Fatalf("repository update not applied: %+v", record)
		}
	}

	// Pagination: first page, then the token page which skips the total.
	first, err := server.ListRepositories(ctx, &pb.ListRepositoriesRequest{PageSize: 2})
	if err != nil || len(first.GetRepositoryIds()) != 2 || first.GetNextPageToken() == "" {
		t.Fatalf("first page = %+v, %v", first, err)
	}
	second, err := server.ListRepositories(ctx, &pb.ListRepositoriesRequest{PageSize: 2, PageToken: first.GetNextPageToken()})
	if err != nil || len(second.GetRepositoryIds()) == 0 {
		t.Fatalf("second page = %+v, %v", second, err)
	}
	if second.GetTotal() != -1 {
		t.Fatalf("later page total = %d", second.GetTotal())
	}

	// Guardian listing includes system partitions only when asked.
	partitions, err := server.ListGuardianPartitions(ctx, &pb.ListGuardianPartitionsRequest{PageSize: 1})
	if err != nil || len(partitions.GetPartitions()) != 1 {
		t.Fatalf("guardian page = %+v, %v", partitions, err)
	}
	if partitions.GetNextPageToken() == "" {
		t.Fatal("expected guardian page token")
	}
	next, err := server.ListGuardianPartitions(ctx, &pb.ListGuardianPartitionsRequest{PageToken: partitions.GetNextPageToken()})
	if err != nil {
		t.Fatalf("guardian next page: %v", err)
	}
	if next.GetTotal() != -1 {
		t.Fatalf("guardian later total = %d", next.GetTotal())
	}

	// Repository info and onboarding state.
	info, err := server.GetRepositoryInfo(ctx, &pb.GetRepositoryInfoRequest{StorageId: "s-beta"})
	if err != nil || info.GetDisplayPath() != "beta/three" {
		t.Fatalf("repository info = %+v, %v", info, err)
	}
	if _, err := server.GetRepositoryInfo(ctx, &pb.GetRepositoryInfoRequest{StorageId: "missing"}); err == nil {
		t.Fatal("expected missing repository error")
	}
	onboarding, err := server.GetOnboardingStatus(ctx, &pb.OnboardingStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(onboarding.GetRepositories()) != 0 {
		t.Fatalf("initial onboarding = %+v", onboarding)
	}
	marked, err := server.MarkRepositoryOnboarded(ctx, &pb.MarkRepositoryOnboardedRequest{StorageId: "s-beta"})
	if err != nil || !marked.GetSuccess() {
		t.Fatalf("mark onboarded = %+v, %v", marked, err)
	}
	onboarding, err = server.GetOnboardingStatus(ctx, &pb.OnboardingStatusRequest{})
	if err != nil || !onboarding.GetRepositories()["s-beta"] {
		t.Fatalf("onboarding = %+v, %v", onboarding, err)
	}
}

func TestResolvePathAndUsageHelpersTierA(t *testing.T) {
	t.Parallel()
	server := newDirectoryTestServer(t)
	registerTestRepo(t, server, "s-mod", "example.com/mod", "https://example.com/mod", "", "")

	if _, _, ok := server.resolvePathToStorage(""); ok {
		t.Fatal("empty path resolved")
	}
	if storageID, filePath, ok := server.resolvePathToStorage("example.com/mod/pkg/file.go"); !ok || storageID != "s-mod" || filePath != "pkg/file.go" {
		t.Fatalf("resolve = %q, %q, %v", storageID, filePath, ok)
	}
	if storageID, filePath, ok := server.resolvePathToStorage("example.com/mod@v1.2.3/pkg/file.go"); !ok || storageID != "s-mod" || filePath != "pkg/file.go" {
		t.Fatalf("version fallback = %q, %q, %v", storageID, filePath, ok)
	}
	if _, _, ok := server.resolvePathToStorage("unknown/path"); ok {
		t.Fatal("unknown path resolved")
	}

	if storageID, filePath, ok := splitOwnedFileKey([]byte("s:path/to/file")); !ok || storageID != "s" || filePath != "path/to/file" {
		t.Fatalf("split key = %q, %q, %v", storageID, filePath, ok)
	}
	for _, key := range []string{"no-colon", ":missing-storage"} {
		if _, _, ok := splitOwnedFileKey([]byte(key)); ok {
			t.Fatalf("malformed key accepted: %q", key)
		}
	}
	if got := decodeRefCount([]byte{1, 2, 3}); got != 0 {
		t.Fatalf("short refcount = %d", got)
	}

	// Metadata size parsing.
	valid, _ := json.Marshal(storedMetadata{Size: 42})
	if size, err := storedMetadataSize(valid); err != nil || size != 42 {
		t.Fatalf("metadata size = %d, %v", size, err)
	}
	if _, err := storedMetadataSize([]byte("not-json")); err == nil {
		t.Fatal("expected metadata decode error")
	}
	overflow, _ := json.Marshal(storedMetadata{Size: math.MaxUint64})
	if _, err := storedMetadataSize(overflow); err == nil {
		t.Fatal("expected metadata size overflow error")
	}
	server.db.View(func(tx metastore.Tx) error {
		if size, err := loadStoredMetadataSize(tx, []byte("missing")); err != nil || size != 0 {
			t.Fatalf("missing metadata size = %d, %v", size, err)
		}
		return nil
	})

	// Usage counters: corrupt records are treated as absent.
	if err := server.db.Update(func(tx metastore.Tx) error {
		return tx.Put(bucketNodeCounters, []byte(usageCounterKey), []byte("corrupt"), 0)
	}); err != nil {
		t.Fatal(err)
	}
	server.db.View(func(tx metastore.Tx) error {
		if _, _, found, err := loadUsageCounters(tx); err != nil || found {
			t.Fatalf("corrupt counters = found=%v err=%v", found, err)
		}
		return nil
	})
	server.totalFiles.Store(3)
	server.ownedBytes.Store(99)
	server.persistUsageCounters()
	server.db.View(func(tx metastore.Tx) error {
		files, bytes, found, err := loadUsageCounters(tx)
		if err != nil || !found || files != 3 || bytes != 99 {
			t.Fatalf("counters = %d, %d, %v, %v", files, bytes, found, err)
		}
		return nil
	})

	// loadOwnedUsage skips malformed keys and sums known metadata.
	if err := server.db.Update(func(tx metastore.Tx) error {
		if err := tx.Put(bucketOwnedFiles, []byte("malformed"), nil, 0); err != nil {
			return err
		}
		if err := tx.Put(bucketOwnedFiles, []byte("s-mod:file.go"), nil, 0); err != nil {
			return err
		}
		meta, _ := json.Marshal(storedMetadata{Size: 7})
		return tx.Put(bucketMetadata, makeStorageKey("s-mod", "file.go"), meta, 0)
	}); err != nil {
		t.Fatal(err)
	}
	server.db.View(func(tx metastore.Tx) error {
		files, bytes, err := loadOwnedUsage(tx)
		if err != nil || files != 1 || bytes != 7 {
			t.Fatalf("owned usage = %d, %d, %v", files, bytes, err)
		}
		return nil
	})
}

func TestAggregateTelemetryRPCTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := protocolTestServer(&queryBackendStub{doctorStreamBackendStub: doctorStreamBackendStub{
		aggregateRows: []logengine.AggregateRow{{Values: map[string]any{"count": int64(2)}}},
	}})

	resp, err := server.AggregateTelemetry(ctx, &pb.AggregateTelemetryRequest{
		Signal: "logs", Query: "{}", Service: "svc", TraceId: "t", MetricName: "cpu",
		FromUnixNano: 10, ToUnixNano: 20,
		VisiblePartitionsSet: true, VisiblePartitions: []string{"p1"},
		GroupBy: []string{"service"},
		Aggregates: []*pb.AggregateSpec{
			{Op: pb.AggregateOp_AGGREGATE_OP_COUNT},
			{Op: pb.AggregateOp_AGGREGATE_OP_SUM, Field: "value", Alias: "sum"},
			{Op: pb.AggregateOp_AGGREGATE_OP_MIN, Field: "value"},
			{Op: pb.AggregateOp_AGGREGATE_OP_MAX, Field: "value"},
			{Op: pb.AggregateOp(99)},
		},
		Limit: 5,
	})
	if err != nil || len(resp.GetRowsJson()) == 0 {
		t.Fatalf("AggregateTelemetry = %+v, %v", resp, err)
	}

	// Signal variants.
	for _, name := range []string{"", "log", "metrics", "metric", "traces", "trace"} {
		if _, err := aggregateSignalName(name); err != nil {
			t.Fatalf("signal %q: %v", name, err)
		}
	}
	if _, err := aggregateSignalName("bogus"); err == nil {
		t.Fatal("expected unknown signal error")
	}
	server = protocolTestServer(&queryBackendStub{})
	if _, err := server.AggregateTelemetry(ctx, &pb.AggregateTelemetryRequest{Signal: "bogus"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown signal RPC = %v", err)
	}
	if _, err := (&Server{}).AggregateTelemetry(ctx, &pb.AggregateTelemetryRequest{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("missing backend = %v", err)
	}
	failing := protocolTestServer(&queryBackendStub{aggregateErr: errors.New("boom")})
	if _, err := failing.AggregateTelemetry(ctx, &pb.AggregateTelemetryRequest{Signal: "logs"}); status.Code(err) != codes.Internal {
		t.Fatalf("aggregate error = %v", err)
	}

	// Operation name mapping.
	ops := map[pb.AggregateOp]logengine.AggregateOp{
		pb.AggregateOp_AGGREGATE_OP_COUNT: logengine.AggregateCount,
		pb.AggregateOp_AGGREGATE_OP_SUM:   logengine.AggregateSum,
		pb.AggregateOp_AGGREGATE_OP_MIN:   logengine.AggregateMin,
		pb.AggregateOp_AGGREGATE_OP_MAX:   logengine.AggregateMax,
	}
	for input, want := range ops {
		if got := aggregateOpName(input); got != want {
			t.Fatalf("aggregateOpName(%v) = %q", input, got)
		}
	}
	if got := aggregateOpName(pb.AggregateOp_AGGREGATE_OP_UNSPECIFIED); got == "" {
		t.Fatal("unspecified op should map to a name")
	}
}

func TestPredictorMaintenanceTierA(t *testing.T) {
	t.Parallel()
	config := DefaultPredictorConfig()
	config.CleanupInterval = time.Hour
	config.MaxTransitionsPerFile = 4
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	predictor := NewPredictor(&fakeBlobFetcher{}, config, logger)

	// Prune keeps the highest-weighted transitions.
	chain := &markovChain{transitions: map[string]map[string]*transitionEdge{"from": {}}}
	for i := 0; i < 8; i++ {
		chain.transitions["from"][string(rune('a'+i))] = &transitionEdge{count: int64(i + 1), decayFactor: 1}
	}
	predictor.pruneTransitions(chain, "from")
	if len(chain.transitions["from"]) != config.MaxTransitionsPerFile*3/4 {
		t.Fatalf("pruned transitions = %d", len(chain.transitions["from"]))
	}

	// Prefetch skips missing content IDs and counts successful requests.
	predictor.triggerPrefetch(context.Background(), []PredictedFile{
		{ContentID: "", StorageID: "s"},
		{ContentID: "hash", StorageID: "s"},
	}, &BlobMeta{RepoURL: "url", Branch: "main"})
	if predictor.prefetches != 1 {
		t.Fatalf("prefetches = %d", predictor.prefetches)
	}
	// Nil meta and nil fetcher are no-ops.
	predictor.triggerPrefetch(context.Background(), nil, nil)
	noFetcher := NewPredictor(nil, config, logger)
	noFetcher.triggerPrefetch(context.Background(), []PredictedFile{{ContentID: "hash"}}, &BlobMeta{})

	// Cleanup drops stale chains, sessions and directory maps.
	now := time.Now()
	predictor.mu.Lock()
	predictor.markovChains["stale"] = &markovChain{
		lastUpdate:  now.Add(-2 * config.MaxChainAge),
		sessions:    map[string]*clientSession{},
		transitions: map[string]map[string]*transitionEdge{},
	}
	predictor.markovChains["fresh"] = &markovChain{
		lastUpdate:  now,
		sessions:    map[string]*clientSession{"old": {lastAccess: now.Add(-2 * config.SessionTimeout * 10)}},
		transitions: map[string]map[string]*transitionEdge{},
	}
	predictor.dirAccess["stale"] = &directoryAccess{lastUpdate: now.Add(-2 * config.MaxChainAge)}
	predictor.dirAccess["fresh"] = &directoryAccess{lastUpdate: now}
	predictor.mu.Unlock()
	predictor.cleanup()
	predictor.mu.RLock()
	_, staleChain := predictor.markovChains["stale"]
	_, staleDir := predictor.dirAccess["stale"]
	freshChain := predictor.markovChains["fresh"]
	predictor.mu.RUnlock()
	if staleChain || staleDir {
		t.Fatal("stale predictor state not cleaned")
	}
	if freshChain == nil || len(freshChain.sessions) != 0 {
		t.Fatalf("fresh chain not cleaned correctly: %+v", freshChain)
	}
}

func TestResolveCfgPathTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := newDirectoryTestServer(t)
	registerTestRepo(t, server, "s-cfg", "cfg/product", "source", "", "cfg")
	registerTestRepo(t, server, "s-plain", "plain/repo", "source", "", "")

	// Non-cfg repositories are not handled.
	if resolved, handled, err := server.resolveCfgPath(ctx, "s-plain", "file"); err != nil || handled || resolved != nil {
		t.Fatalf("plain repo = %+v, %v, %v", resolved, handled, err)
	}
	// A cfg repo without a store fails explicitly.
	if _, handled, err := server.resolveCfgPath(ctx, "s-cfg", "file"); !handled || status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("missing store = handled=%v err=%v", handled, err)
	}

	server.SetCfgStore(&fakeCfgStore{})
	resolved, handled, err := server.resolveCfgPath(ctx, "s-cfg", "file")
	if err != nil || !handled || resolved == nil || resolved.isDir || resolved.size != 12 {
		t.Fatalf("file resolve = %+v, %v, %v", resolved, handled, err)
	}

	// Missing files fall through to a directory listing.
	server.SetCfgStore(&fakeCfgStore{statErr: fs.ErrNotExist, dir: true})
	resolved, handled, err = server.resolveCfgPath(ctx, "s-cfg", "dir")
	if err != nil || !handled || resolved == nil || !resolved.isDir {
		t.Fatalf("dir resolve = %+v, %v, %v", resolved, handled, err)
	}
	// Empty listing is not found.
	server.SetCfgStore(&fakeCfgStore{statErr: fs.ErrNotExist})
	if resolved, handled, err := server.resolveCfgPath(ctx, "s-cfg", "empty"); err != nil || !handled || resolved != nil {
		t.Fatalf("empty resolve = %+v, %v, %v", resolved, handled, err)
	}
	// Stat and list errors map to Internal.
	server.SetCfgStore(&fakeCfgStore{statErr: errors.New("boom")})
	if _, _, err := server.resolveCfgPath(ctx, "s-cfg", "file"); status.Code(err) != codes.Internal {
		t.Fatalf("stat error = %v", err)
	}
	server.SetCfgStore(&fakeCfgStore{statErr: fs.ErrNotExist, listErr: errors.New("boom")})
	if _, _, err := server.resolveCfgPath(ctx, "s-cfg", "dir"); status.Code(err) != codes.Internal {
		t.Fatalf("list error = %v", err)
	}
}
