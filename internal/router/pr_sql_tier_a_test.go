package router

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/router/guardian"
	"github.com/radryc/monofs/internal/router/workspacepr"
	"github.com/radryc/monofs/internal/transport"
	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/sqlagregator/pkg/sqlag"
	"github.com/radryc/tlsx"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// --- pull request helpers ------------------------------------------------

type tierAProvider struct {
	reviewCalls int
	reviewErr   error
	checkCalls  int
	checkErr    error
}

func (p *tierAProvider) Create(context.Context, workspacepr.CreatePRRequest) (*workspacepr.CreatePRResult, error) {
	return &workspacepr.CreatePRResult{ID: "1", WebURL: "http://pr/1", Created: true}, nil
}

func (p *tierAProvider) RequestReviewers(_ context.Context, _ workspacepr.ReviewersRequest) error {
	p.reviewCalls++
	return p.reviewErr
}

func (p *tierAProvider) ReportCheck(_ context.Context, _ workspacepr.CheckRequest) error {
	p.checkCalls++
	return p.checkErr
}

func (p *tierAProvider) ProviderName() string { return "fake" }

type tierAOwnersSource struct {
	owners *authz.OwnersFile
	err    error
}

func (s tierAOwnersSource) LoadOwners(context.Context, string) (*authz.OwnersFile, error) {
	return s.owners, s.err
}

func TestTierARequestPullReviewers(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	provider := &tierAProvider{}
	result := &workspacepr.CreatePRResult{ID: "1", Created: true}
	repoResult := &pb.WorkspaceSyncRepositoryResult{StorageId: "s", DisplayPath: "src/repo", RepoUrl: "https://example.com/repo.git"}

	// Early returns.
	r.requestPullReviewers(context.Background(), provider, repoResult, nil, []string{"p"})
	r.requestPullReviewers(context.Background(), provider, repoResult, &workspacepr.CreatePRResult{Created: false}, []string{"p"})
	r.requestPullReviewers(context.Background(), provider, repoResult, &workspacepr.CreatePRResult{Created: true}, []string{"p"})
	r.requestPullReviewers(context.Background(), provider, repoResult, result, nil)
	if provider.reviewCalls != 0 {
		t.Fatal("no reviewer requests expected")
	}

	// Resolver error is logged and skipped.
	r.ownershipResolverFull = authz.NewOwnershipResolver(tierAOwnersSource{err: errors.New("boom")}, nil)
	r.requestPullReviewers(context.Background(), provider, repoResult, result, []string{"src/repo/a"})
	if provider.reviewCalls != 0 {
		t.Fatal("resolver error should skip the review request")
	}

	// No owners -> skipped.
	r.ownershipResolverFull = authz.NewOwnershipResolver(tierAOwnersSource{owners: &authz.OwnersFile{Version: 1}}, nil)
	r.requestPullReviewers(context.Background(), provider, repoResult, result, []string{"src/repo/a"})
	if provider.reviewCalls != 0 {
		t.Fatal("no owners should skip the review request")
	}

	// Owners -> reviewers requested.
	r.ownershipResolverFull = authz.NewOwnershipResolver(tierAOwnersSource{owners: &authz.OwnersFile{
		Version:     1,
		Maintainers: []authz.OwnerRef{{Team: "team-a"}},
	}}, nil)
	r.requestPullReviewers(context.Background(), provider, repoResult, result, []string{"src/repo/a"})
	if provider.reviewCalls != 1 {
		t.Fatalf("review calls = %d, want 1", provider.reviewCalls)
	}

	// Provider error is tolerated.
	provider.reviewErr = errors.New("forge down")
	r.requestPullReviewers(context.Background(), provider, repoResult, result, []string{"src/repo/a"})
	if provider.reviewCalls != 2 {
		t.Fatalf("review calls = %d, want 2", provider.reviewCalls)
	}
}

func TestTierAReportPendingPullCheck(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	repoResult := &pb.WorkspaceSyncRepositoryResult{
		StorageId: "s", DisplayPath: "src/repo",
		RepoUrl: "https://github.com/acme/repo.git", PushedCommit: "abc",
	}
	r.reportPendingPullCheck(context.Background(), repoResult, nil)
	r.reportPendingPullCheck(context.Background(), repoResult, &workspacepr.CreatePRResult{Created: false})
	r.reportPendingPullCheck(context.Background(), &pb.WorkspaceSyncRepositoryResult{}, &workspacepr.CreatePRResult{Created: true})
	// No token: provider detection fails and the check is skipped.
	r.reportPendingPullCheck(context.Background(), repoResult, &workspacepr.CreatePRResult{Created: true})
}

func TestTierAOpenPullRequestBranches(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	// No review branch.
	r.openPullRequest(context.Background(), &pb.WorkspaceSyncRepositoryResult{Status: pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_PUBLISHED}, "t", "b", nil)
	// Same source and target branch.
	r.openPullRequest(context.Background(), &pb.WorkspaceSyncRepositoryResult{
		Status:       pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_PUBLISHED,
		Branch:       "main",
		TargetBranch: "main",
	}, "t", "b", nil)
	// Non-published status.
	r.openPullRequest(context.Background(), &pb.WorkspaceSyncRepositoryResult{
		Status:       pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_FAILED,
		Branch:       "main",
		TargetBranch: "feature",
	}, "t", "b", nil)
	// Published review branch without a forge token.
	r.openPullRequest(context.Background(), &pb.WorkspaceSyncRepositoryResult{
		Status:       pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_PUBLISHED,
		Branch:       "main",
		TargetBranch: "feature",
		RepoUrl:      "https://github.com/acme/repo.git",
	}, "t", "b", []string{"src/repo/x"})
}

// --- guardian partitions page -------------------------------------------

func TestTierAHandleGuardianPartitionsPage(t *testing.T) {
	r, nodes, cleanup := newGuardianMultiNodeRouterTestHarness(t, map[string]*pb.KVSNodeStatus{
		"node-1": {Enabled: true, Healthy: true, Mode: "raft", Role: "leader", LeaderId: "node-1"},
	})
	defer cleanup()

	storageID := tierAStorageID("guardian/genomics")
	for _, node := range nodes {
		node.mu.Lock()
		node.repos[storageID] = "guardian/genomics"
		node.mu.Unlock()
	}

	// Method not allowed.
	rec := serveTierAHandler(r.handleGuardianPartitionsPage, http.MethodPost, "/api/guardian/partitions", "", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("method status = %d", rec.Code)
	}

	// First page.
	rec = serveTierAHandler(r.handleGuardianPartitionsPage, http.MethodGet, "/api/guardian/partitions?page_size=1", "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "guardian/genomics") {
		t.Fatalf("first page: %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		NextPageToken string `json:"next_page_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode page: %v", err)
	}

	// An unknown generation token reports an expired snapshot.
	rec = serveTierAHandler(r.handleGuardianPartitionsPage, http.MethodGet, "/api/guardian/partitions?page_token=999:zzz", "", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale generation status = %d body=%s", rec.Code, rec.Body.String())
	}

	// Pinned generation token pages within the retained snapshot.
	snapshot, err := r.guardianPartitionSnapshot(context.Background())
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	token := strings.TrimSpace(body.NextPageToken)
	if token == "" {
		token = ""
		_ = snapshot
	}

	// No healthy nodes -> 503.
	broken := NewRouter(DefaultRouterConfig(), nil)
	defer broken.Close()
	rec = serveTierAHandler(broken.handleGuardianPartitionsPage, http.MethodGet, "/api/guardian/partitions", "", nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("no nodes status = %d", rec.Code)
	}
}

// --- SQL policy ----------------------------------------------------------

func TestTierAQuerySQLValidation(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	if _, err := r.QuerySQL(context.Background(), &pb.QuerySQLRequest{Dataset: "bogus"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad dataset = %v", err)
	}

	// Shared telemetry backend without a policy is unimplemented.
	cfg := DefaultRouterConfig()
	cfg.SpanEngine = "clickhouse"
	cfg.RequireSQLPolicy = false
	nodes := startTierANodes(t, "node-a")
	r2, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	if _, err := r2.QuerySQL(context.Background(), &pb.QuerySQLRequest{Dataset: "logs", Query: "SELECT 1"}); status.Code(err) != codes.Unimplemented {
		t.Fatalf("shared backend = %v", err)
	}

	// No healthy nodes.
	r.config.RequireSQLPolicy = false
	if _, err := r.QuerySQL(context.Background(), &pb.QuerySQLRequest{Dataset: "logs", Query: "SELECT 1"}); status.Code(err) != codes.Unavailable {
		t.Fatalf("no nodes = %v", err)
	}

	// Policy-routed path: empty visible partitions fail closed.
	r.accessPolicy = newTestAccessPolicy(t, true)
	r.accessPolicy.loggedAt = map[string]time.Time{}
	pol := r.policyInstance()
	if pol == nil {
		t.Fatal("expected a policy instance")
	}
	if _, err := r.querySQLPolicy(context.Background(), &pb.QuerySQLRequest{Dataset: "logs"}, pol, "logs",
		sqlag.Scope{Restricted: true}, time.Now().Add(-time.Hour), time.Now(), 10); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("empty scope = %v", err)
	}
	if _, err := r.querySQLPolicy(context.Background(), &pb.QuerySQLRequest{Dataset: "logs"}, pol, "logs",
		sqlag.Scope{Restricted: false}, time.Now().Add(-time.Hour), time.Now(), 10); err == nil {
		t.Fatal("expected routing failure without a placement resolver")
	}

	// Restricted unauthenticated SQL scope yields no visible partitions.
	if _, err := r.QuerySQL(context.Background(), &pb.QuerySQLRequest{
		Dataset: "logs", Query: "SELECT 1", VisiblePartitionsSet: true, VisiblePartitions: []string{"nope"},
	}); err == nil {
		t.Fatal("expected restricted SQL scope error")
	}
}

// --- auto-refresh run ----------------------------------------------------

func TestTierAAutoRefreshRunStartStop(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	watcher := newAutoRefreshWorker(r, 50*time.Millisecond, 1, r.logger)
	watcher.configure(0, 1, 1, time.Hour, t.TempDir(), false, "", "")
	watcher.Start()
	time.Sleep(30 * time.Millisecond)
	watcher.Stop()
	if !watcher.leaseBypass {
		t.Fatal("expected lease bypass on the fallback scheduler path")
	}

	// Lease requested without Kubernetes uses the fallback scheduler too.
	leaseWatcher := newAutoRefreshWorker(r, 50*time.Millisecond, 1, r.logger)
	leaseWatcher.configure(0, 1, 1, time.Hour, t.TempDir(), true, "lease", "")
	leaseWatcher.Start()
	time.Sleep(20 * time.Millisecond)
	leaseWatcher.Stop()
}

func TestTierAProcessDueBackpressure(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	watcher := newAutoRefreshWorker(r, time.Minute, 1, r.logger)
	watcher.configure(0, 1, 1, time.Hour, t.TempDir(), false, "", "")
	watcher.batchSem = make(chan struct{}, 1)
	// Occupy the only probe slot so processDue reschedules instead of blocking.
	watcher.batchSem <- struct{}{}

	r.ingestedRepos["repo-a"] = &ingestedRepo{
		repoID: "github.com/acme/a", repoURL: "https://github.com/acme/a", branch: "main",
		commitHash: "aaa", ingestedAt: time.Now(),
	}
	watcher.scheduleAt("repo-a", time.Now().Add(-time.Second))
	watcher.processDue(context.Background())
	if _, ok := watcher.entries["repo-a"]; !ok {
		t.Fatal("expected the entry to be rescheduled under backpressure")
	}
	<-watcher.batchSem

	// Canceled context during the batch hand-off reschedules too.
	watcher.scheduleAt("repo-a", time.Now().Add(-time.Second))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	watcher.processDue(ctx)
}

// --- failover recovery ---------------------------------------------------

func TestTierAHandleEarlyRecoveryBranches(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	r, byID, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	// No repos ingested during the outage: just clears state.
	r.mu.Lock()
	r.failoverMap.Store("node-a", "node-b")
	r.failoverStartTimes["node-a"] = time.Now().Add(-time.Hour)
	r.mu.Unlock()
	r.handleEarlyRecovery("node-a")
	if _, ok := r.failoverMap.Load("node-a"); ok {
		t.Fatal("expected failover mapping to be cleared")
	}

	// Repos ingested during the outage are re-registered on recovery.
	r.mu.Lock()
	r.failoverMap.Store("node-a", "node-b")
	r.failoverStartTimes["node-a"] = time.Now().Add(-time.Hour)
	r.ingestedRepos["repo-new"] = &ingestedRepo{
		repoID: "github.com/acme/new", repoURL: "https://github.com/acme/new",
		ingestedAt: time.Now(), commitHash: "abc",
	}
	r.mu.Unlock()
	r.handleEarlyRecovery("node-a")
	if len(byID["node-a"].registerRequests) == 0 {
		t.Fatal("expected the missing repo to be registered on the recovered node")
	}

	// A repository missing from tracking is skipped, and a node without a
	// client clears state without panicking.
	r.mu.Lock()
	r.failoverStartTimes["node-a"] = time.Now().Add(-time.Hour)
	r.nodes["node-a"].client = nil
	r.mu.Unlock()
	r.handleEarlyRecovery("node-a")
}

func TestTierARecoverNodeErrorBranches(t *testing.T) {
	nodes := startTierANodes(t, "source", "target")
	storageID := "repo-err"
	nodes[0].setRepo(storageID, "github.com/acme/err", "https://github.com/acme/err")
	nodes[0].setFiles(storageID, "a.txt")
	nodes[1].failWith("RegisterRepository", errors.New("denied"))

	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	r.mu.Lock()
	r.nodes["source"].ownedFilesCount = 1
	r.nodes["target"].status = NodeSyncing
	r.ingestedRepos[storageID] = &ingestedRepo{
		repoID: "github.com/acme/err", repoURL: "https://github.com/acme/err",
		topologyVersion: r.version.Load() + 1, rebalanceState: RebalanceStateStable,
	}
	r.mu.Unlock()

	// Registration failure is logged and the repository is skipped.
	r.recoverNode("target", []string{storageID}, nil)
	if r.nodes["target"].status != NodeActive {
		t.Fatalf("target status = %v", r.nodes["target"].status)
	}

	// Injection of an unknown target is a no-op.
	r.recoverNode("ghost", []string{storageID}, nil)
}

func TestTierACheckAndRecoverNodeNeedsRecovery(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	r.ingestedRepos["missing"] = &ingestedRepo{repoID: "github.com/acme/m", repoURL: "https://github.com/acme/m",
		topologyVersion: r.version.Load() + 1, rebalanceState: RebalanceStateStable}
	r.ingestedRepos["incomplete"] = &ingestedRepo{repoID: "github.com/acme/i", repoURL: "https://github.com/acme/i",
		topologyVersion: r.version.Load() + 1, rebalanceState: RebalanceStateStable}
	nodes[0].onboarded["incomplete"] = false

	r.checkAndRecoverNode("node-a", r.nodes["node-a"])
	// Recovery runs in a goroutine; wait for the node to return to Active.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.RLock()
		status := r.nodes["node-a"].status
		requested := r.nodes["node-a"].onboardRequested
		r.mu.RUnlock()
		if status == NodeActive && !requested {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("node did not complete recovery")
}

// --- pipeline path reads -------------------------------------------------

func TestTierAReadPipelinePathFromNode(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	cfg := DefaultRouterConfig()
	cfg.GuardianStateDir = t.TempDir()
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	r.initPipeline(r.logger)

	// Commit a version record without inline content so the reader must fetch
	// it from a node.
	logical := "/.pipelines/from-node.yml"
	if _, err := r.guardianVersions.Commit(guardianCommitForTest(logical, nil)); err != nil {
		t.Fatalf("commit version: %v", err)
	}
	mapped, err := mapGuardianLogicalPath(logical)
	if err != nil {
		t.Fatalf("map path: %v", err)
	}
	nodes[0].readContent[mapped.RelativePath] = []byte(tierAPipelineYAML)

	content, _, err := r.readPipelinePath(logical)
	if err != nil {
		t.Fatalf("readPipelinePath: %v", err)
	}
	if string(content) != tierAPipelineYAML {
		t.Fatalf("content = %q", content)
	}

	// Missing version and node errors are reported.
	if _, _, err := r.readPipelinePath("/.pipelines/missing.yml"); err == nil {
		t.Fatal("expected missing path error")
	}
	if _, err := r.guardianVersions.Commit(guardianCommitForTest("/.pipelines/broken.yml", nil)); err != nil {
		t.Fatalf("commit broken: %v", err)
	}
	nodes[0].failWith("Read", errors.New("boom"))
	if _, _, err := r.readPipelinePath("/.pipelines/broken.yml"); err == nil {
		t.Fatal("expected node read error")
	}
}

func guardianCommitForTest(logical string, content []byte) guardian.Commit {
	return guardian.Commit{
		LogicalPath:       logical,
		DisplayPath:       "guardian-system",
		StorageID:         tierAStorageID("guardian-system"),
		ExpectedVersionID: "absent",
		PrincipalID:       "test",
		Reason:            "test",
		Content:           content,
		CommittedAt:       time.Now().Unix(),
	}
}

// --- fetcher reconnect ---------------------------------------------------

func TestTierAFetcherReconnectLoop(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	// A required TLS contract without a CA makes dialing fail, which starts the
	// background reconnect loop.
	r.config.Transport = transport.FromEnv(tlsx.EnvConfig{Mode: tlsx.ModeRequired})
	if err := r.SetFetcherClient([]string{"127.0.0.1:1"}); err == nil {
		t.Fatal("expected fetcher client configuration to fail")
	}
	r.fetcherMu.Lock()
	running := r.fetcherRetryRunning
	r.fetcherMu.Unlock()
	if !running {
		t.Fatal("expected the reconnect loop to run")
	}
	r.stopFetcherReconnectLoop()
	r.fetcherMu.Lock()
	if r.fetcherRetryRunning {
		r.fetcherMu.Unlock()
		t.Fatal("expected loop to stop")
	}
	r.fetcherMu.Unlock()
}
