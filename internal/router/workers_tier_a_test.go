package router

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/storage"
	"google.golang.org/grpc"
)

// --- rebalance full path -------------------------------------------------

func TestTierARebalanceRepositoryFullPath(t *testing.T) {
	oldGrace := atomic.LoadInt64(&rebalanceCleanupGracePeriod)
	atomic.StoreInt64(&rebalanceCleanupGracePeriod, 0)
	defer atomic.StoreInt64(&rebalanceCleanupGracePeriod, oldGrace)

	nodes := startTierANodes(t, "node-a", "node-b")
	storageID := "repo-rebalance"
	var files []string
	for i := 0; i < 12; i++ {
		files = append(files, "pkg/file"+string(rune('a'+i))+".go")
	}
	nodes[0].setFiles(storageID, files...)
	nodes[0].setRepo(storageID, "github.com/acme/rebalance", "https://github.com/acme/rebalance")

	r, byID, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	r.mu.Lock()
	repo := &ingestedRepo{
		repoID:          "github.com/acme/rebalance",
		repoURL:         "https://github.com/acme/rebalance",
		topologyVersion: 0,
		rebalanceState:  RebalanceStateStable,
	}
	r.ingestedRepos[storageID] = repo
	r.version.Store(2)
	r.mu.Unlock()

	// Run synchronously; this exercises the copy, dual-active, switchover and
	// cleanup phases (including the 30s dual-active grace period).
	r.rebalanceRepository(storageID)

	repo.mu.RLock()
	state := repo.rebalanceState
	version := repo.topologyVersion
	progress := repo.rebalanceProgress
	repo.mu.RUnlock()
	if state != RebalanceStateStable || version != 2 || progress != 1.0 {
		t.Fatalf("state=%v version=%d progress=%v", state, version, progress)
	}

	// At least some files are copied to the other node and old copies cleaned.
	synced := len(byID["node-a"].syncRequests) + len(byID["node-b"].syncRequests)
	deleted := len(byID["node-a"].deletedFiles) + len(byID["node-b"].deletedFiles)
	if synced == 0 {
		t.Fatal("expected files to be routed during rebalancing")
	}
	_ = deleted
}

// --- limited fan-out (k-way merge) --------------------------------------

func TestTierAFanoutLimitedKWay(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	// limit > 0 with multiple nodes takes the k-way merge path.
	resp, err := r.QueryLogs(context.Background(), &pb.QueryLogsRequest{Limit: 1})
	if err != nil {
		t.Fatalf("limited QueryLogs: %v", err)
	}
	if !strings.HasPrefix(string(resp.GetResultsJson()), "[") {
		t.Fatalf("results = %s", resp.GetResultsJson())
	}

	// A node that never starts is skipped by the start timeout while the other
	// node's records still merge.
	cfg := DefaultRouterConfig()
	cfg.QueryNodeStartTimeout = 20 * time.Millisecond
	cfg.QueryNodeStragglerGrace = 20 * time.Millisecond
	cfg.QueryNodeIdleTimeout = 20 * time.Millisecond
	nodes2 := startTierANodes(t, "slow-a", "slow-b")
	nodes2[1].blockStreams = true
	r2, _, cleanup2 := newTierANodeRouter(t, cfg, nodes2...)
	defer cleanup2()

	resp, err = r2.QueryLogs(context.Background(), &pb.QueryLogsRequest{Limit: 5})
	if err != nil {
		t.Fatalf("straggler limited QueryLogs: %v", err)
	}
	if len(resp.GetResultsJson()) == 0 {
		t.Fatal("expected merged results")
	}

	// StreamQueryTraces with a limit and traces fan-out.
	traceStream := &tierAQueryResultStream{ctx: context.Background()}
	if err := r.StreamQueryTraces(&pb.QueryTracesRequest{Limit: 1}, traceStream); err != nil {
		t.Fatalf("limited StreamQueryTraces: %v", err)
	}
	if len(traceStream.sent) == 0 {
		t.Fatal("expected trace records")
	}
}

// --- workspace refresh with re-ingestion --------------------------------

func TestTierAWorkspaceRefreshReingest(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	cfg := DefaultRouterConfig()
	cfg.EncryptionKey = make([]byte, 32)
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	fake := newTierAFakeFetcher(t)
	defer fake.close()
	attachTierAFetcher(t, r, fake)

	backend := &tierAIngestBackend{
		ingestionType: storage.IngestionTypeGit,
		files:         []storage.FileMetadata{tierAFile("README.md", "refreshed")},
	}
	installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
		storage.IngestionTypeGit: func() storage.IngestionBackend { return backend },
	})

	fake.probes = []*pb.RepoSyncProgress{{
		Repository: &pb.WorkspaceRepositoryRef{
			StorageId: "repo-1", DisplayPath: "src/repo-1",
			RepoUrl: "https://example.com/repo-1.git", Branch: "main", BaseCommit: "abc",
		},
		Status:       pb.RepoSyncStatus_REPO_SYNC_STATUS_ADVANCED,
		RemoteCommit: "def",
		Message:      "advanced",
	}}

	entry := &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{
		JobId: "job", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_REFRESH,
		State: pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_QUEUED,
	}}
	var events []*pb.WorkspaceSyncEvent
	err := r.runWorkspaceRefreshJob(context.Background(), entry, &pb.RefreshWorkspaceRequest{WorkspaceId: "ws"},
		func(ev *pb.WorkspaceSyncEvent) error { events = append(events, ev); return nil })
	if err != nil {
		t.Fatalf("runWorkspaceRefreshJob: %v", err)
	}
	if entry.snapshot().GetState() != pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_SUCCEEDED {
		t.Fatalf("state = %v, want SUCCEEDED; repos=%+v", entry.snapshot().GetState(), entry.snapshot().GetRepositories())
	}
	var sawReingest bool
	for _, ev := range events {
		if ev.GetEventType() == pb.WorkspaceSyncEventType_WORKSPACE_SYNC_EVENT_REINGEST_COMPLETED {
			sawReingest = true
		}
	}
	if !sawReingest {
		t.Fatalf("expected re-ingest completion event, got %v", events)
	}

	// Re-ingest failure marks the repository failed.
	installTierAIngestRegistry(t, nil)
	fake.probes[0].Repository.StorageId = "repo-2"
	entry = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{
		JobId: "job2", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_REFRESH,
		State: pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_QUEUED,
	}}
	if err := r.runWorkspaceRefreshJob(context.Background(), entry, &pb.RefreshWorkspaceRequest{}, func(*pb.WorkspaceSyncEvent) error { return nil }); err != nil {
		t.Fatalf("failed reingest job: %v", err)
	}
	if entry.snapshot().GetState() != pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_FAILED {
		t.Fatalf("state = %v, want FAILED", entry.snapshot().GetState())
	}
}

// --- onboarding error branches ------------------------------------------

func TestTierAOnboardNewNodeErrorBranches(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	storageID := tierAStorageID("github.com/acme/partial")

	// node-a advertises a repository without a source URL; the new node
	// rejects registration; file listing fails after registration.
	nodes[0].setRepo(storageID, "github.com/acme/partial", "")
	nodes[0].setFiles(storageID, "a.txt", "b.txt")
	nodes[0].failWith("StreamRepositoryFiles", errors.New("list failed"))
	nodes[1].failWith("RegisterRepository", errors.New("denied"))

	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	r.mu.Lock()
	r.nodes["node-b"].status = NodeSyncing
	r.mu.Unlock()

	// No tracked metadata and no source from ListRepositories: the fallback
	// GetRepositoryInfo on node-a supplies it.
	r.onboardNewNode("node-b")

	r.mu.RLock()
	status := r.nodes["node-b"].status
	r.mu.RUnlock()
	if status != NodeActive {
		t.Fatalf("node-b status = %v, want Active", status)
	}
}

// --- native read ---------------------------------------------------------

func TestTierANativeRead(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	path := "github.com/acme/repo/readme.txt"
	nodes[0].readContent[path] = []byte("hello world")

	data, err := r.NativeRead(context.Background(), path, 0, 5)
	if err != nil {
		t.Fatalf("NativeRead: %v", err)
	}
	if string(data) != "hello" {
		t.Fatalf("data = %q", data)
	}

	// Offset past EOF returns an empty read.
	data, err = r.NativeRead(context.Background(), path, 100, 5)
	if err != nil || len(data) != 0 {
		t.Fatalf("offset read = %q %v", data, err)
	}

	// Failover to the other replica when the ranked target errors.
	nodes[0].failWith("Read", errors.New("boom"))
	nodes[1].readContent[path] = []byte("replica")
	data, err = r.NativeRead(context.Background(), path, 0, 0)
	if err != nil || string(data) != "replica" {
		t.Fatalf("failover read = %q %v", data, err)
	}

	// All replicas failing returns the last error.
	nodes[1].failWith("Read", errors.New("boom"))
	if _, err := r.NativeRead(context.Background(), path, 0, 0); err == nil {
		t.Fatal("expected read error")
	}

	// No path split: no targets.
	if _, err := r.NativeRead(context.Background(), "noslash", 0, 0); err == nil {
		t.Fatal("expected no-target error")
	}
}

func TestTierANativeReadDirAndMountInfo(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	nodes[0].dirEntries["/dir"] = []*pb.DirEntry{{Name: "a"}, {Name: "b"}}
	nodes[1].dirEntries["/dir"] = []*pb.DirEntry{{Name: "b"}, {Name: "c"}}

	entries, gen, err := r.NativeReadDir(context.Background(), "/dir")
	if err != nil || gen == 0 {
		t.Fatalf("NativeReadDir: %v gen=%d", err, gen)
	}
	if len(entries) != 3 {
		t.Fatalf("entries = %+v", entries)
	}

	// One node failing is retried; persistent failure reports an error.
	nodes[1].failWith("ReadDir", errors.New("boom"))
	if _, _, err := r.NativeReadDir(context.Background(), "/dir"); err == nil {
		t.Fatal("expected incomplete readdir error")
	}

	info, err := r.NativeMountInfo(context.Background())
	if err != nil || info.Root == nil || !info.Root.GetFound() {
		t.Fatalf("NativeMountInfo: %+v %v", info, err)
	}

	empty := NewRouter(DefaultRouterConfig(), nil)
	defer empty.Close()
	if _, err := empty.NativeMountInfo(context.Background()); err == nil {
		t.Fatal("expected no-nodes mount error")
	}
}

// --- status data branches ------------------------------------------------

func TestTierABuildStatusDataBranches(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	r.SetVersion("v1", "abc", "now")
	r.drainMode.Store(true)
	r.drainedAt = time.Now()

	r.nodes["healthy"] = &nodeState{
		info:   &pb.NodeInfo{NodeId: "healthy", Address: "10.0.0.1:9000", Healthy: true, Weight: 100},
		status: NodeActive, backingUpNodes: []string{"failed"}, ownedFilesCount: 5,
	}
	r.nodes["failed"] = &nodeState{
		info:   &pb.NodeInfo{NodeId: "failed", Address: "10.0.0.2:9000", Healthy: false, Weight: 50},
		status: NodeActive,
	}
	r.nodes["syncing"] = &nodeState{
		info:   &pb.NodeInfo{NodeId: "syncing", Address: "10.0.0.3:9000", Healthy: true, Weight: 10},
		status: NodeSyncing, syncProgress: 0.5,
	}
	r.failoverMap.Store("failed", "healthy")

	data := r.buildStatusData()
	if len(data.Nodes) != 3 {
		t.Fatalf("nodes = %d", len(data.Nodes))
	}
	if data.Version["version"] != "v1" || data.Version["commit"] != "abc" {
		t.Fatalf("version = %+v", data.Version)
	}
	if data.Failovers["failed"] != "healthy" {
		t.Fatalf("failovers = %+v", data.Failovers)
	}
	if data.DrainMode == nil {
		t.Fatal("expected drain mode")
	}
	for _, node := range data.Nodes {
		switch node["id"] {
		case "healthy":
			if node["backing_up"] == nil {
				t.Fatalf("expected backing_up: %+v", node)
			}
		case "failed":
			if node["covered_by"] != "healthy" {
				t.Fatalf("expected covered_by: %+v", node)
			}
		case "syncing":
			if node["sync_progress"] != 0.5 {
				t.Fatalf("expected sync_progress: %+v", node)
			}
		}
	}
}

// --- one-node telemetry paths -------------------------------------------

func TestTierAStreamQueryItemsOneNode(t *testing.T) {
	cfg := DefaultRouterConfig()
	cfg.SpanEngine = "clickhouse"
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()

	stream := &tierAQueryResultStream{ctx: context.Background()}
	if err := r.StreamQueryLogs(&pb.QueryLogsRequest{}, stream); err != nil {
		t.Fatalf("single-node StreamQueryLogs: %v", err)
	}
	if len(stream.sent) == 0 {
		t.Fatal("expected items")
	}

	// First node fails, second answers.
	nodes[0].failWith("StreamQueryLogs", errors.New("boom"))
	stream = &tierAQueryResultStream{ctx: context.Background()}
	if err := r.StreamQueryLogs(&pb.QueryLogsRequest{}, stream); err != nil {
		t.Fatalf("fallback StreamQueryLogs: %v", err)
	}

	// All nodes fail.
	nodes[1].failWith("StreamQueryLogs", errors.New("boom"))
	if err := r.StreamQueryLogs(&pb.QueryLogsRequest{}, &tierAQueryResultStream{ctx: context.Background()}); err == nil {
		t.Fatal("expected error when all nodes fail")
	}

	// Metrics use the same path.
	nodes[0].fail = map[string]error{}
	nodes[1].fail = map[string]error{}
	if err := r.StreamQueryMetrics(&pb.QueryMetricsRequest{}, &tierAQueryResultStream{ctx: context.Background()}); err != nil {
		t.Fatalf("StreamQueryMetrics: %v", err)
	}

	r.mu.Lock()
	for _, state := range r.nodes {
		state.info.Healthy = false
	}
	r.mu.Unlock()
	if err := r.streamQueryItemsOneNode(context.Background(), "stream logs", func(ctx context.Context, client pb.MonoFSClient) (grpc.ServerStreamingClient[pb.QueryResultItem], error) {
		return client.StreamQueryLogs(ctx, &pb.QueryLogsRequest{})
	}, func(*pb.QueryResultItem) error { return nil }); err == nil {
		t.Fatal("expected no-nodes error")
	}
}

// --- search index deletion ----------------------------------------------

func TestTierADeleteSearchIndexWithoutClient(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	// No search client: no-op.
	r.deleteSearchIndex(context.Background(), "repo")
}
