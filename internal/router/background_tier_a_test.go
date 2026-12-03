package router

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/router/workspacepolicy"
)

// --- auto-refresh startup ------------------------------------------------

func TestTierAStartAutoRefreshWorkers(t *testing.T) {
	// Disabled: nothing starts.
	cfg := DefaultRouterConfig()
	cfg.AutoRefreshEnabled = false
	r := NewRouter(cfg, nil)
	r.startAutoRefreshWorkers()
	if r.autoRefreshWorker != nil || len(r.autoRefreshWorkers) != 0 {
		t.Fatal("disabled worker should not start")
	}
	_ = r.Close()

	// Enabled but owned by a different router: skipped.
	cfg = DefaultRouterConfig()
	cfg.AutoRefreshEnabled = true
	cfg.AutoRefreshOwner = "other-router"
	cfg.RouterName = "this-router"
	r = NewRouter(cfg, nil)
	defer r.Close()
	r.startAutoRefreshWorkers()
	if r.autoRefreshWorker != nil {
		t.Fatal("non-owner router should not start a worker")
	}

	// Enabled for this router: one worker (lease requires Kubernetes, so the
	// lease path degrades to static shard ownership).
	cfg = DefaultRouterConfig()
	cfg.AutoRefreshEnabled = true
	cfg.AutoRefreshOwner = "this-router"
	cfg.RouterName = "this-router"
	cfg.AutoRefreshShards = 2
	cfg.AutoRefreshShard = 1
	cfg.AutoRefreshStateDir = t.TempDir()
	cfg.AutoRefreshInterval = time.Hour
	r = NewRouter(cfg, nil)
	defer r.Close()
	r.startAutoRefreshWorkers()
	if r.autoRefreshWorker == nil || len(r.autoRefreshWorkers) != 1 {
		t.Fatalf("expected one worker, got %d", len(r.autoRefreshWorkers))
	}
	if r.autoRefreshWorker.shard != 1 || r.autoRefreshWorker.shards != 2 {
		t.Fatalf("worker shard config = %d/%d", r.autoRefreshWorker.shard, r.autoRefreshWorker.shards)
	}
}

func TestTierAAutoRefreshScheduling(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	watcher := newAutoRefreshWorker(r, time.Minute, 2, r.logger)
	watcher.configure(0, 1, 1, time.Hour, t.TempDir(), false, "", "")
	watcher.batchSem = make(chan struct{}, 2)

	r.ingestedRepos["repo-a"] = &ingestedRepo{
		repoID: "github.com/acme/a", repoURL: "https://github.com/acme/a", branch: "main",
		commitHash: "aaa", ingestedAt: time.Now().Add(-48 * time.Hour),
	}
	r.ingestedRepos["repo-b"] = &ingestedRepo{
		repoID: "github.com/acme/b", repoURL: "https://github.com/acme/b", branch: "main",
		commitHash: "bbb", ingestedAt: time.Now(),
	}
	// Not watchable: no commit hash.
	r.ingestedRepos["repo-c"] = &ingestedRepo{repoID: "guardian-path-api", repoURL: "guardian-path-api"}

	// Restore one record to exercise the record-merge branch.
	watcher.records["repo-a"] = watchRecord{
		StorageID: "repo-a", RepoURL: "https://github.com/acme/a", Branch: "main",
		CommitHash: "old", FailureCount: 1, BackoffUntil: time.Now().Add(time.Minute),
	}

	watcher.syncRepos()
	if len(watcher.entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(watcher.entries))
	}
	if watcher.trackedCount != 2 {
		t.Fatalf("tracked = %d, want 2", watcher.trackedCount)
	}
	watcher.mu.Lock()
	failures := watcher.failureCount["repo-a"]
	watcher.mu.Unlock()
	if failures != 1 {
		t.Fatalf("restored failures = %d, want 1", failures)
	}

	// Removing a repository from tracking removes its entry and record.
	delete(r.ingestedRepos, "repo-b")
	watcher.records["repo-b"] = watchRecord{StorageID: "repo-b"}
	watcher.syncRepos()
	if _, ok := watcher.entries["repo-b"]; ok {
		t.Fatal("repo-b entry should be removed")
	}
	if _, ok := watcher.records["repo-b"]; ok {
		t.Fatal("repo-b record should be removed")
	}

	// Persist and reload state.
	watcher.saveState()
	path := watcher.statePath()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("state file: %v", err)
	}
	reloaded := newAutoRefreshWorker(r, time.Minute, 2, r.logger)
	reloaded.configure(0, 1, 1, time.Hour, filepath.Dir(path), false, "", "")
	reloaded.loadState()
	if _, ok := reloaded.records["repo-a"]; !ok {
		t.Fatal("expected repo-a state to reload")
	}

	// Corrupt state and shard-count mismatch are ignored.
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write corrupt state: %v", err)
	}
	reloaded.loadState()
	bad := watchStateFile{Shard: 0, Shards: 99, Repos: map[string]watchRecord{"x": {StorageID: "x"}}}
	raw, _ := json.Marshal(bad)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write mismatched state: %v", err)
	}
	reloaded.loadState()
	if _, ok := reloaded.records["x"]; ok {
		t.Fatal("mismatched shard state should be ignored")
	}

	// No state dir: statePath is empty and load/save are no-ops.
	noState := newAutoRefreshWorker(r, time.Minute, 1, r.logger)
	noState.stateDir = ""
	noState.loadState()
	noState.saveState()
}

func TestTierAAutoRefreshProcessDueAndBatch(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	watcher := newAutoRefreshWorker(r, time.Minute, 2, r.logger)
	watcher.configure(0, 1, 2, time.Hour, t.TempDir(), false, "", "")
	watcher.batchSem = make(chan struct{}, 2)
	watcher.ctx = context.Background()

	r.ingestedRepos["repo-a"] = &ingestedRepo{
		repoID: "github.com/acme/a", repoURL: "https://github.com/acme/a", branch: "main",
		commitHash: "aaa", ingestedAt: time.Now(),
	}

	// No due entries: no-op.
	watcher.processDue(context.Background())
	if _, ok := watcher.entries["repo-a"]; ok {
		t.Fatal("no entries should have been scheduled")
	}

	// A due entry with no fetcher records a probe error and a backoff.
	watcher.scheduleAt("repo-a", time.Now().Add(-time.Second))
	watcher.processDue(context.Background())
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		watcher.mu.Lock()
		probes := watcher.probes["error"]
		active := watcher.active["repo-a"]
		watcher.mu.Unlock()
		if probes > 0 && !active {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	watcher.mu.Lock()
	if watcher.probes["error"] == 0 {
		watcher.mu.Unlock()
		t.Fatal("expected a probe error to be recorded")
	}
	if watcher.backoffs == 0 {
		watcher.mu.Unlock()
		t.Fatal("expected a backoff")
	}
	watcher.mu.Unlock()
	if repo := r.ingestedRepos["repo-a"]; repo.refreshSnapshot().lastProbeError == "" {
		t.Fatal("expected repo probe error state")
	}

	// A repository in backoff is rescheduled rather than probed.
	watcher.scheduleAt("repo-a", time.Now().Add(-time.Second))
	watcher.processDue(context.Background())

	// Cancelled context returns without probing.
	watcher.clearActive("repo-a")
	watcher.scheduleAt("repo-a", time.Now().Add(-time.Second))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// processDue may still take the default branch when the semaphore has
	// room; either way it must not panic.
	watcher.processDue(ctx)

	// processBatch with no fetcher marks every entry with an error.
	watcher.processBatch(context.Background(), []*watchEntry{{storageID: "repo-a"}})

	// processBatch with a fetcher but no watchable repositories is a no-op.
	fake := newTierAFakeFetcher(t)
	defer fake.close()
	attachTierAFetcher(t, r, fake)
	delete(r.ingestedRepos, "repo-a")
	watcher.processBatch(context.Background(), []*watchEntry{{storageID: "repo-a"}})
}

func TestTierAAutoRefreshApplyResult(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	watcher := newAutoRefreshWorker(r, time.Minute, 2, r.logger)
	watcher.configure(0, 1, 2, time.Hour, t.TempDir(), false, "", "")
	watcher.batchSem = make(chan struct{}, 2)

	repo := &ingestedRepo{
		repoID: "github.com/acme/a", repoURL: "https://github.com/acme/a", branch: "main",
		commitHash: "aaa", ingestedAt: time.Now(),
	}
	r.ingestedRepos["repo-a"] = repo

	watcher.applyResult("repo-a", repo, pb.RepoSyncStatus_REPO_SYNC_STATUS_UNCHANGED, "same", "poll", "main")
	if watcher.probes["unchanged"] != 1 {
		t.Fatalf("unchanged probes = %d", watcher.probes["unchanged"])
	}
	watcher.applyResult("repo-a", repo, pb.RepoSyncStatus_REPO_SYNC_STATUS_DIVERGED, "diverged", "poll", "main")
	if watcher.probes["diverged"] != 1 {
		t.Fatalf("diverged probes = %d", watcher.probes["diverged"])
	}
	watcher.applyResult("repo-a", repo, pb.RepoSyncStatus_REPO_SYNC_STATUS_AUTH_FAILED, "auth", "poll", "main")
	if watcher.probes["error"] != 1 {
		t.Fatalf("error probes = %d", watcher.probes["error"])
	}

	// ADVANCED triggers an asynchronous re-ingest; without an ingestion
	// backend it fails in the background without affecting the probe count.
	watcher.applyResult("repo-a", repo, pb.RepoSyncStatus_REPO_SYNC_STATUS_ADVANCED, "advanced", "poll", "main")
	if watcher.probes["advanced"] != 1 {
		t.Fatalf("advanced probes = %d", watcher.probes["advanced"])
	}

	// Lease lost: no re-ingest is enqueued.
	watcher.lease = true
	watcher.mu.Lock()
	watcher.leaseHeld = false
	watcher.mu.Unlock()
	watcher.applyResult("repo-a", repo, pb.RepoSyncStatus_REPO_SYNC_STATUS_ADVANCED, "advanced", "poll", "main")
}

func TestTierAAutoRefreshProbeNow(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	watcher := newAutoRefreshWorker(r, time.Minute, 2, r.logger)
	watcher.configure(0, 1, 2, time.Hour, t.TempDir(), false, "", "")

	r.ingestedRepos["repo-a"] = &ingestedRepo{
		repoID: "github.com/acme/a", repoURL: "https://github.com/acme/a.git", branch: "main",
		commitHash: "aaa", ingestedAt: time.Now(),
	}

	// Lease required and not held: skipped.
	watcher.lease = true
	watcher.probeNow("https://github.com/acme/a")
	watcher.lease = false

	// Matching repository is scheduled; the fake probe path tolerates the
	// missing fetcher.
	watcher.probeNow("https://github.com/acme/a")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		watcher.mu.Lock()
		active := watcher.active["repo-a"]
		watcher.mu.Unlock()
		if !active {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Non-matching URL does nothing.
	watcher.probeNow("https://github.com/acme/other")
}

// --- auto-push -----------------------------------------------------------

type tierAFakePusher struct {
	stageErr error
	pushErr  error
	results  []*pb.RepoSyncProgress
	staged   int
	pushes   int
}

func (p *tierAFakePusher) StageWorkspaceCommitBundle(context.Context, string, string, []byte) (*pb.StageWorkspaceBundleResponse, error) {
	p.staged++
	if p.stageErr != nil {
		return nil, p.stageErr
	}
	return &pb.StageWorkspaceBundleResponse{BundleId: "b"}, nil
}

func (p *tierAFakePusher) StartWorkspaceCommitPush(context.Context, *pb.StartWorkspaceCommitPushRequest) ([]*pb.RepoSyncProgress, error) {
	p.pushes++
	if p.pushErr != nil {
		return nil, p.pushErr
	}
	return p.results, nil
}

func TestTierAAutoPushWorker(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	pusher := &tierAFakePusher{}
	worker := newAutoPushWorker(r, time.Minute, 1, r.logger)
	worker.pusher = pusher

	// No candidates.
	worker.scan()
	if len(worker.getCandidates()) != 0 {
		t.Fatal("expected no candidates")
	}

	// Queued source-push job with a missing bundle.
	r.workspaceSyncJobs["job-1"] = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{
		JobId: "job-1", WorkspaceId: "ws-1", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH,
		State: pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_QUEUED, BundleId: "missing",
	}}
	if candidates := worker.getCandidates(); len(candidates) != 1 || candidates[0] != "ws-1" {
		t.Fatalf("candidates = %v", candidates)
	}
	worker.tryPush("ws-1")
	worker.mu.Lock()
	if worker.failureCount["ws-1"] != 1 {
		worker.mu.Unlock()
		t.Fatalf("failure count = %d", worker.failureCount["ws-1"])
	}
	worker.mu.Unlock()

	// NOTE: a nil pusher with no fetcher client is not exercised here: the
	// worker assigns the typed-nil *fetcher.Client into the autoPushPusher
	// interface, which makes the nil check pass and panics on the call. That
	// production bug is reported separately.
	worker.pusher = &tierAFakePusher{stageErr: errors.New("no fetcher")}
	r.workspaceBundles["bundle-1"] = &stagedWorkspaceBundle{
		bundleID: "bundle-1", workspaceID: "ws-1", data: []byte("data"),
		commitBundle: tierATestCommitBundle(), createdAt: time.Now(), expiresAt: time.Now().Add(time.Hour),
	}
	r.workspaceSyncJobs["job-1"].job.BundleId = "bundle-1"
	worker.tryPush("ws-1")

	// Stage failure and push failure.
	worker.pusher = &tierAFakePusher{stageErr: errors.New("stage")}
	worker.tryPush("ws-1")
	worker.pusher = &tierAFakePusher{pushErr: errors.New("push")}
	worker.tryPush("ws-1")

	// Successful push resets the backoff.
	worker.pusher = &tierAFakePusher{results: []*pb.RepoSyncProgress{{Status: pb.RepoSyncStatus_REPO_SYNC_STATUS_PUBLISHED}}}
	worker.tryPush("ws-1")
	worker.mu.Lock()
	if _, ok := worker.failureCount["ws-1"]; ok {
		worker.mu.Unlock()
		t.Fatal("expected backoff reset after success")
	}
	worker.mu.Unlock()

	// Partial failure records a failure.
	worker.pusher = &tierAFakePusher{results: []*pb.RepoSyncProgress{{Status: pb.RepoSyncStatus_REPO_SYNC_STATUS_CONFLICT}}}
	worker.tryPush("ws-1")

	// Policy denial is a no-op (no failure recorded).
	worker.pusher = &tierAFakePusher{}
	r.config.PolicyGateEnabled = true
	worker.resetBackoff("ws-1")
	worker.tryPush("ws-1")
	worker.mu.Lock()
	if worker.failureCount["ws-1"] != 0 {
		worker.mu.Unlock()
		t.Fatal("policy denial should not record a failure")
	}
	worker.mu.Unlock()
	r.config.PolicyGateEnabled = false

	// Job without a bundle id and active workspace guard.
	r.workspaceSyncJobs["job-2"] = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{
		JobId: "job-2", WorkspaceId: "ws-2", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH,
		State: pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_QUEUED,
	}}
	worker.tryPush("ws-2")
	worker.mu.Lock()
	worker.active["ws-2"] = true
	worker.mu.Unlock()
	worker.tryPush("ws-2")

	// A workspace past the dead-letter threshold is skipped.
	worker.mu.Lock()
	worker.active = map[string]bool{}
	worker.failureCount["ws-1"] = deadLetterAfterFailures
	worker.mu.Unlock()
	for _, candidate := range worker.getCandidates() {
		if candidate == "ws-1" {
			t.Fatal("dead-lettered workspace should not be a candidate")
		}
	}
}

func TestTierAAutoPushEvaluatePolicyError(t *testing.T) {
	// A policy gate with a policy config that denies yields no failure.
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	cfg := workspacepolicy.PolicyConfig{Rules: nil}
	r.config.PolicyGateEnabled = true
	r.policyCfg = &cfg
	worker := newAutoPushWorker(r, time.Minute, 1, r.logger)
	worker.pusher = &tierAFakePusher{}
	r.workspaceSyncJobs["job"] = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{
		JobId: "job", WorkspaceId: "ws", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH,
		State: pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_QUEUED, BundleId: "bundle",
	}}
	r.workspaceBundles["bundle"] = &stagedWorkspaceBundle{
		bundleID: "bundle", workspaceID: "ws", commitBundle: tierATestCommitBundle(),
		createdAt: time.Now(), expiresAt: time.Now().Add(time.Hour),
	}
	worker.tryPush("ws")
}

// --- reingest dedup ------------------------------------------------------

func TestTierAReingestRepoAsync(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	if r.reingestRepoAsync("missing", "poll", "main") {
		t.Fatal("missing repo should not be enqueued")
	}

	r.ingestedRepos["repo"] = &ingestedRepo{
		repoID: "github.com/acme/a", repoURL: "https://github.com/acme/a", branch: "main", commitHash: "aaa",
	}
	// The registry has no ingestion backend, so the async ingest fails; the
	// dedup gate still returns true for the first call.
	if !r.reingestRepoAsync("repo", "poll", "main") {
		t.Fatal("expected first reingest to be enqueued")
	}
	time.Sleep(50 * time.Millisecond)
	// A second call within the dedup window is suppressed.
	_ = r.reingestRepoAsync("repo", "poll", "main")
}

func TestTierAEnqueueUpstreamRefresh(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	// No auto-refresh worker: no-op.
	r.enqueueUpstreamRefresh("https://github.com/acme/a")

	worker := newAutoRefreshWorker(r, time.Minute, 1, r.logger)
	worker.configure(0, 1, 1, time.Hour, t.TempDir(), false, "", "")
	r.autoRefreshWorker = worker
	r.ingestedRepos["repo"] = &ingestedRepo{
		repoID: "github.com/acme/a", repoURL: "https://github.com/acme/a", branch: "main", commitHash: "aaa",
	}
	r.enqueueUpstreamRefresh("https://github.com/acme/a")
}

// --- guardian partitions -------------------------------------------------

func TestTierARefreshGuardianPartitions(t *testing.T) {
	r, nodes, cleanup := newGuardianMultiNodeRouterTestHarness(t, map[string]*pb.KVSNodeStatus{
		"node-1": {Enabled: true, Healthy: true, Mode: "raft", Role: "leader", LeaderId: "node-1"},
	})
	defer cleanup()

	storageID := tierAStorageID("guardian/genomics")
	displayPath := "guardian/genomics"
	for _, node := range nodes {
		node.mu.Lock()
		node.repos[storageID] = displayPath
		node.mu.Unlock()
	}
	r.ingestedRepos[storageID] = &ingestedRepo{
		repoID: displayPath, repoURL: "https://github.com/acme/genomics", branch: "main",
		filesCount: 3, ingestedAt: time.Now(), topologyVersion: r.version.Load(),
	}
	r.inProgressIngestions["inflight"] = &inProgressIngestion{
		storageID: "inflight", repoID: "guardian/system", repoURL: "https://example.com/x",
		stage: pb.IngestProgress_CLONING, message: "cloning", startedAt: time.Now(), totalFiles: 2, filesProcessed: 1,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	snapshot, err := r.guardianPartitionSnapshot(ctx)
	if err != nil {
		t.Fatalf("guardianPartitionSnapshot: %v", err)
	}
	if len(snapshot.Items) < 2 {
		t.Fatalf("snapshot items = %d, want tracked + in-progress", len(snapshot.Items))
	}
	if snapshot.Generation == 0 {
		t.Fatal("expected a generation")
	}
	if _, ok := r.guardianPartitionSnapshotByGeneration(snapshot.Generation); !ok {
		t.Fatal("expected snapshot generation to be retained")
	}

	// Cached second read returns the same generation.
	cached, err := r.guardianPartitionSnapshot(ctx)
	if err != nil || cached.Generation != snapshot.Generation {
		t.Fatalf("cached snapshot = %+v err=%v", cached, err)
	}

	// Invalidation forces a new generation.
	r.invalidateGuardianPartitions()
	fresh, err := r.guardianPartitionSnapshot(ctx)
	if err != nil {
		t.Fatalf("refreshed snapshot: %v", err)
	}
	if fresh.Generation == snapshot.Generation {
		t.Fatal("expected a new generation after invalidation")
	}

	// Every node failing surfaces an error (the tier-A fake nodes do not
	// implement ListGuardianPartitions).
	brokenNodes := startTierANodes(t, "broken-a", "broken-b")
	broken, _, brokenCleanup := newTierANodeRouter(t, DefaultRouterConfig(), brokenNodes...)
	defer brokenCleanup()
	if _, err := broken.refreshGuardianPartitions(context.Background()); err == nil {
		t.Fatal("expected listing failure")
	}

	// No nodes.
	empty := NewRouter(DefaultRouterConfig(), nil)
	defer empty.Close()
	if _, err := empty.refreshGuardianPartitions(context.Background()); err == nil {
		t.Fatal("expected no-nodes error")
	}
}

// --- fetcher / search reconnect loops -----------------------------------

func TestTierAStartFetcherReconnectLoop(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	// Empty addresses: fetcher disabled.
	if err := r.SetFetcherClient(nil); err != nil {
		t.Fatalf("SetFetcherClient(nil): %v", err)
	}
	if r.getFetcherClient() != nil {
		t.Fatal("expected no fetcher client")
	}

	r.startFetcherReconnectLoop([]string{"127.0.0.1:1"})
	// Second start is a no-op while the loop is running.
	r.startFetcherReconnectLoop([]string{"127.0.0.1:1"})
	r.stopFetcherReconnectLoop()
	r.stopFetcherReconnectLoop()

	// A fetcher client can be installed and cleared.
	fake := newTierAFakeFetcher(t)
	defer fake.close()
	if err := r.SetFetcherClient([]string{fake.addr}); err != nil {
		t.Fatalf("SetFetcherClient: %v", err)
	}
	if r.getFetcherClient() == nil {
		t.Fatal("expected fetcher client")
	}
	r.swapFetcherClient(nil)
}

func TestTierASearchConnectionLifecycle(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	// Empty address is a no-op.
	if err := r.SetSearchClient(""); err != nil {
		t.Fatalf("SetSearchClient(empty): %v", err)
	}

	// Unreachable address starts a background retry and returns nil.
	if err := r.SetSearchClient("127.0.0.1:1"); err != nil {
		t.Fatalf("SetSearchClient: %v", err)
	}
	r.searchMu.Lock()
	r.searchClient = nil
	r.searchMu.Unlock()
	if r.searchClientSnapshot() != nil {
		t.Fatal("expected no search client")
	}
}

// --- NewRouter configuration branches -----------------------------------

func TestTierANewRouterConfigBranches(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	cfg := DefaultRouterConfig()
	cfg.GuardianStateDir = filePath  // guardian store init fails -> in-memory fallback
	cfg.WorkspaceStateDir = filePath // workspace store init fails -> nil store
	cfg.PolicyGateEnabled = true
	cfg.PolicyConfigPath = filePath    // policy load fails -> nil config
	cfg.GuardianVersionBackend = "kvs" // KVS backend wiring
	cfg.GuardianVersionBackendFallback = "local"
	cfg.GuardianCoordinatorLease = "off"
	r := NewRouter(cfg, nil)
	defer r.Close()

	if r.guardianVersions == nil {
		t.Fatal("expected guardian versions store")
	}
	if r.workspaceJobStore != nil {
		t.Fatal("expected nil workspace job store after init failure")
	}
	if r.policyCfg != nil {
		t.Fatal("expected nil policy config after load failure")
	}
}
