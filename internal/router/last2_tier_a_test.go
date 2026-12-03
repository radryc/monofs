package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/sharding"
	"github.com/radryc/monofs/pkg/authz"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// --- native route fallback ----------------------------------------------

func TestTierANativeRouteFallback(t *testing.T) {
	// Route fallback: the ranked target errors, the other node answers only
	// after the secondary and route-target probes.
	routeNodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), routeNodes...)
	defer cleanup()
	routeNodes[0].lookupFailUntil = 1 << 20
	routeNodes[1].lookupFoundAfter = 3
	routeNodes[0].attrFailUntil = 1 << 20
	routeNodes[1].attrFoundAfter = 3

	var routePath string
	for i := 0; i < 128 && routePath == ""; i++ {
		candidate := fmt.Sprintf("github.com/acme/repo/f%d.txt", i)
		ranked, _ := r.nativeRankedTargets(candidate, 3)
		if len(ranked) > 0 && ranked[0].id == "node-a" {
			routePath = candidate
		}
	}
	if routePath == "" {
		t.Fatal("could not find a path ranked to node-a")
	}
	storageID := sharding.GenerateStorageID("github.com/acme/repo")
	r.ingestedRepos[storageID] = &ingestedRepo{
		repoID: "github.com/acme/repo", topologyVersion: r.version.Load(), rebalanceState: RebalanceStateStable,
	}
	routeNodes[1].lookup[routePath] = &pb.LookupResponse{Found: true, Ino: 1}
	routeNodes[1].attrs[routePath] = &pb.GetAttrResponse{Found: true, Ino: 1}
	if resp, _, err := r.NativeLookup(context.Background(), routePath); err != nil || !resp.GetFound() {
		t.Fatalf("route lookup = %+v %v", resp, err)
	}
	if resp, _, err := r.NativeGetAttr(context.Background(), routePath); err != nil || !resp.GetFound() {
		t.Fatalf("route getattr = %+v %v", resp, err)
	}

	// Secondary-healthy loop: node-a is ranked first and errors, node-b answers
	// on the probe that follows the first not-found.
	secondaryNodes := startTierANodes(t, "node-a", "node-b")
	r2, _, cleanup2 := newTierANodeRouter(t, DefaultRouterConfig(), secondaryNodes...)
	defer cleanup2()
	secondaryNodes[0].lookupFailUntil = 1 << 20
	secondaryNodes[1].lookupFoundAfter = 2
	secondaryNodes[0].attrFailUntil = 1 << 20
	secondaryNodes[1].attrFoundAfter = 2

	var secondaryPath string
	for i := 0; i < 128 && secondaryPath == ""; i++ {
		candidate := fmt.Sprintf("github.com/acme/repo/g%d.txt", i)
		ranked, _ := r2.nativeRankedTargets(candidate, 3)
		if len(ranked) > 0 && ranked[0].id == "node-a" {
			secondaryPath = candidate
		}
	}
	if secondaryPath == "" {
		t.Fatal("could not find a path ranked to node-b")
	}
	secondaryNodes[1].lookup[secondaryPath] = &pb.LookupResponse{Found: true, Ino: 2}
	secondaryNodes[1].attrs[secondaryPath] = &pb.GetAttrResponse{Found: true, Ino: 2}
	if resp, _, err := r2.NativeLookup(context.Background(), secondaryPath); err != nil || !resp.GetFound() {
		t.Fatalf("secondary lookup = %+v %v", resp, err)
	}
	if resp, _, err := r2.NativeGetAttr(context.Background(), secondaryPath); err != nil || !resp.GetFound() {
		t.Fatalf("secondary getattr = %+v %v", resp, err)
	}
}

// --- search retry success ------------------------------------------------

func TestTierARetrySearchConnectionSuccess(t *testing.T) {
	search := &tierAFakeSearch{}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()
	server := grpc.NewServer()
	pb.RegisterMonoFSSearchServer(server, search)
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()

	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	r.searchMu.Lock()
	r.searchClient = nil
	r.searchMu.Unlock()

	done := make(chan struct{})
	go func() {
		r.retrySearchConnection(listener.Addr().String())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(7 * time.Second):
		t.Fatal("retrySearchConnection did not connect")
	}
	if r.searchClientSnapshot() == nil {
		t.Fatal("expected a search client after retry")
	}
}

// --- fetcher reconnect loop tick ----------------------------------------

func TestTierAFetcherReconnectSucceeds(t *testing.T) {
	old := fetcherReconnectInterval
	fetcherReconnectInterval = 30 * time.Millisecond
	defer func() { fetcherReconnectInterval = old }()

	fake := newTierAFakeFetcher(t)
	defer fake.close()
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	r.startFetcherReconnectLoop([]string{fake.addr})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if r.getFetcherClient() != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("fetcher reconnect loop did not install a client")
}

// --- auto-refresh startup extras ---------------------------------------

func TestTierAStartAutoRefreshWorkersDefaults(t *testing.T) {
	cfg := DefaultRouterConfig()
	cfg.AutoRefreshEnabled = true
	cfg.AutoRefreshOwner = ""
	cfg.RouterName = "router"
	cfg.AutoRefreshInterval = 0
	cfg.AutoRefreshShards = 0
	cfg.AutoRefreshLease = true // no Kubernetes: falls back to static ownership
	cfg.AutoRefreshShard = 9    // clamped by configure
	cfg.AutoRefreshStateDir = t.TempDir()
	r := NewRouter(cfg, nil)
	defer r.Close()
	r.startAutoRefreshWorkers()
	if r.autoRefreshWorker == nil {
		t.Fatal("expected a worker with defaulted interval/shards")
	}
	if r.autoRefreshWorker.shards != 1 || r.autoRefreshWorker.shard != 0 {
		t.Fatalf("worker shard config = %d/%d", r.autoRefreshWorker.shard, r.autoRefreshWorker.shards)
	}
}

// --- workspace refresh cancel / send error ------------------------------

func TestTierAWorkspaceRefreshCancelAndSendError(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()
	fake := newTierAFakeFetcher(t)
	defer fake.close()
	attachTierAFetcher(t, r, fake)

	fake.probes = []*pb.RepoSyncProgress{
		{Repository: &pb.WorkspaceRepositoryRef{StorageId: "r1", DisplayPath: "a", Branch: "main"}, Status: pb.RepoSyncStatus_REPO_SYNC_STATUS_UNCHANGED},
		{Repository: &pb.WorkspaceRepositoryRef{StorageId: "r2", DisplayPath: "b", Branch: "main"}, Status: pb.RepoSyncStatus_REPO_SYNC_STATUS_UNCHANGED},
	}

	// Send error after the first repository result.
	entry := &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "j", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_REFRESH}}
	if err := r.runWorkspaceRefreshJob(context.Background(), entry, &pb.RefreshWorkspaceRequest{}, func(ev *pb.WorkspaceSyncEvent) error {
		if ev.GetEventType() == pb.WorkspaceSyncEventType_WORKSPACE_SYNC_EVENT_REPOSITORY_COMPLETED {
			return errors.New("client gone")
		}
		return nil
	}); err == nil {
		t.Fatal("expected send error")
	}

	// Cancellation during the results loop marks the job cancelled.
	ctx, cancel := context.WithCancel(context.Background())
	entry = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "j2", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_REFRESH}}
	if err := r.runWorkspaceRefreshJob(ctx, entry, &pb.RefreshWorkspaceRequest{}, func(ev *pb.WorkspaceSyncEvent) error {
		if ev.GetEventType() == pb.WorkspaceSyncEventType_WORKSPACE_SYNC_EVENT_REPOSITORY_COMPLETED {
			cancel()
		}
		return nil
	}); err != nil {
		t.Fatalf("refresh cancel: %v", err)
	}
	if entry.snapshot().GetState() != pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_CANCELLED {
		t.Fatalf("state = %v, want CANCELLED", entry.snapshot().GetState())
	}
}

// --- guardian principal persistence errors ------------------------------

func TestTierAGuardianPrincipalSaveErrors(t *testing.T) {
	dir := t.TempDir()
	store, err := newGuardianPrincipalStore(dir)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if _, err := store.upsertConnectedClient("p", "tok", "cli", "P", ""); err != nil {
		t.Fatalf("seed: %v", err)
	}
	store.close()

	// Replace the state path with a directory so the atomic write fails.
	badDir := t.TempDir()
	bad := &guardianPrincipalStore{
		principals:  map[string]*guardianPrincipal{},
		byTokenHash: map[string][]*guardianPrincipal{},
		persistPath: badDir,
	}
	if _, err := bad.upsertConnectedClient("p", "tok", "cli", "P", ""); err == nil {
		t.Fatal("expected save failure when persist path is a directory")
	}

	// Coalesced saves schedule a flush timer and stop cleanly.
	store2, err := newGuardianPrincipalStore(t.TempDir())
	if err != nil {
		t.Fatalf("store2: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := store2.upsertConnectedClient(fmt.Sprintf("p%d", i), fmt.Sprintf("tok%d", i), "cli", "P", ""); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}
	store2.close()
}

// --- pipeline delete node error -----------------------------------------

func TestTierAProcessGuardianDeleteNodeError(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	cfg := DefaultRouterConfig()
	cfg.GuardianStateDir = t.TempDir()
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	r.initPipeline(r.logger)

	if _, err := r.writePipelinePath("/.pipelines/delnode.yml", []byte(tierAPipelineYAML), ""); err != nil {
		t.Fatalf("write: %v", err)
	}
	nodes[0].failWith("DeleteFile", errors.New("node delete failed"))
	if err := r.deletePipelinePath("/.pipelines/delnode.yml"); err == nil {
		t.Fatal("expected node delete error")
	}
}

// --- cluster info status branches ---------------------------------------

func TestTierAGetClusterInfoStatuses(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	r.RegisterNodeWithExternalAddr("active", "10.0.0.1:9000", "host:9000", 100)
	r.mu.Lock()
	r.nodes["staging"] = &nodeState{info: &pb.NodeInfo{NodeId: "staging", Address: "10.0.0.2:9000", Healthy: true}, status: NodeStaging}
	r.nodes["syncing"] = &nodeState{info: &pb.NodeInfo{NodeId: "syncing", Address: "10.0.0.3:9000", Healthy: true}, status: NodeSyncing}
	r.nodes["down"] = &nodeState{info: &pb.NodeInfo{NodeId: "down", Address: "10.0.0.4:9000", Healthy: false}, status: NodeActive}
	r.mu.Unlock()

	info, err := r.GetClusterInfo(context.Background(), &pb.ClusterInfoRequest{})
	if err != nil {
		t.Fatalf("GetClusterInfo: %v", err)
	}
	if len(info.GetNodes()) != 4 {
		t.Fatalf("nodes = %d", len(info.GetNodes()))
	}
}

// --- workspace sync UI policy detail ------------------------------------

func TestTierAWorkspaceSyncJobAccessEmptyRepos(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	r.accessPolicy = newTestAccessPolicy(t, true)
	r.accessPolicy.loggedAt = map[string]time.Time{}

	r.workspaceSyncJobs["empty"] = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{
		JobId: "empty", State: pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_RUNNING, CreatedAtUnix: time.Now().Unix(),
	}}
	// Anonymous callers cannot see a job with no repositories.
	rec := serveTierAHandler(r.handleWorkspaceSyncJobsAPI, http.MethodGet, "/api/workspace-sync/jobs/empty", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anonymous status = %d", rec.Code)
	}
	admin := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "admin@example.com"})
	rec = serveTierAHandler(r.handleWorkspaceSyncJobsAPI, http.MethodGet, "/api/workspace-sync/jobs/empty", "", admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin status = %d", rec.Code)
	}
}

// --- open pull request via GitLab ---------------------------------------

func TestTierAOpenPullRequestGitLab(t *testing.T) {
	var created, reviewers, checks int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/merge_requests"):
			created++
			_ = json.NewEncoder(w).Encode(map[string]any{"web_url": "http://forge/mr/1", "iid": 1})
		case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/users"):
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 7, "username": "team-a"}})
		case req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/merge_requests/"):
			reviewers++
			w.WriteHeader(http.StatusOK)
		case req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/statuses/"):
			checks++
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, req)
		}
	}))
	defer server.Close()

	host := strings.TrimPrefix(server.URL, "http://")
	t.Setenv("MONOFS_GITLAB_BASE_URL", server.URL)
	t.Setenv("MONOFS_GITLAB_TOKEN", "token")

	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	r.ownershipResolverFull = authz.NewOwnershipResolver(tierAOwnersSource{owners: &authz.OwnersFile{
		Version:     1,
		Maintainers: []authz.OwnerRef{{Team: "team-a"}},
	}}, nil)

	repoResult := &pb.WorkspaceSyncRepositoryResult{
		StorageId:    "s1",
		DisplayPath:  "src/repo",
		RepoUrl:      "https://" + host + "/acme/repo.git",
		Branch:       "main",
		TargetBranch: "feature/review",
		Status:       pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_PUBLISHED,
		PushedCommit: "abc",
	}
	r.openPullRequest(context.Background(), repoResult, "title", "body", []string{"src/repo/README.md"})

	if created != 1 || reviewers != 1 || checks != 1 {
		t.Fatalf("forge calls: created=%d reviewers=%d checks=%d", created, reviewers, checks)
	}
	if repoResult.GetPullRequestUrl() != "http://forge/mr/1" || !repoResult.GetPullRequestCreated() {
		t.Fatalf("repo result = %+v", repoResult)
	}
}

// --- native readdir partial ---------------------------------------------

func TestTierANativeReadDirPartial(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	nodes[0].failWith("ReadDir", errors.New("boom"))
	if _, _, err := r.NativeReadDir(context.Background(), "/dir"); err == nil {
		t.Fatal("expected readdir failure")
	}
	nodes[0].fail = map[string]error{}
	if _, _, err := r.NativeReadDir(context.Background(), "/dir"); err != nil {
		t.Fatalf("readdir after recovery: %v", err)
	}
}

// --- misc ----------------------------------------------------------------

var _ = strconv.Itoa
var _ = os.Getenv
var _ = insecure.NewCredentials
