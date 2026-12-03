package router

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/router/guardian"
	"github.com/radryc/monofs/internal/sharding"
	"github.com/radryc/monofs/internal/storage"
	"github.com/radryc/monofs/internal/transport"
	"github.com/radryc/monofs/internal/workspacebundle"
	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/monofs/pkg/authz/policy"
	"github.com/radryc/tlsx"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// --- failover cache sync -------------------------------------------------

func TestTierASyncFailoverCache(t *testing.T) {
	nodes := startTierANodes(t, "failed", "source", "backup")
	var files []string
	for i := 0; i < 10; i++ {
		files = append(files, "file"+string(rune('a'+i))+".txt")
	}
	nodes[1].setFiles("repo", files...)
	nodes[1].setRepo("repo", "github.com/acme/repo", "https://github.com/acme/repo")

	r, byID, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	backupClient := r.nodes["backup"].client
	sourceClient := r.nodes["source"].client
	active := []sharding.Node{
		{ID: "source", Address: nodes[1].addr, Weight: 1, Healthy: true},
		{ID: "backup", Address: nodes[2].addr, Weight: 1, Healthy: true},
	}

	r.syncFailoverCache("failed", "backup", backupClient, []string{"repo"}, active, map[string]pb.MonoFSClient{"source": sourceClient})

	if len(byID["backup"].syncRequests) == 0 {
		t.Fatal("expected the backup node to receive failover files")
	}

	// Early returns for missing inputs.
	r.syncFailoverCache("failed", "backup", nil, []string{"repo"}, active, map[string]pb.MonoFSClient{"source": sourceClient})
	r.syncFailoverCache("failed", "backup", backupClient, nil, active, map[string]pb.MonoFSClient{"source": sourceClient})
	r.syncFailoverCache("failed", "backup", backupClient, []string{"repo"}, nil, map[string]pb.MonoFSClient{"source": sourceClient})
	r.syncFailoverCache("failed", "backup", backupClient, []string{"repo"}, active, nil)

	// A listing failure is logged, not fatal.
	nodes[1].failWith("StreamRepositoryFiles", errors.New("boom"))
	r.syncFailoverCache("failed", "backup", backupClient, []string{"repo"}, active, map[string]pb.MonoFSClient{"source": sourceClient})
}

// --- search retry --------------------------------------------------------

func TestTierARetrySearchConnection(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	// Already connected: the loop returns after the first tick.
	r.setSearchClientConn(nil)
	r.searchMu.Lock()
	r.searchClient = pb.NewMonoFSSearchClient(nil)
	r.searchMu.Unlock()
	done := make(chan struct{})
	go func() {
		r.retrySearchConnection("127.0.0.1:1")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(7 * time.Second):
		t.Fatal("retrySearchConnection did not observe the existing client")
	}

	// A bad transport keeps retrying until the stop channel closes.
	cfg := DefaultRouterConfig()
	cfg.Transport = transport.FromEnv(tlsx.EnvConfig{Mode: tlsx.ModeRequired})
	r2 := NewRouter(cfg, nil)
	r2.searchMu.Lock()
	r2.searchClient = nil
	r2.searchMu.Unlock()
	done2 := make(chan struct{})
	go func() {
		r2.retrySearchConnection("127.0.0.1:1")
		close(done2)
	}()
	time.Sleep(20 * time.Millisecond)
	close(r2.stopClients)
	select {
	case <-done2:
	case <-time.After(7 * time.Second):
		t.Fatal("retrySearchConnection did not stop")
	}
	_ = r2
}

// --- guardian authorization extras --------------------------------------

func TestTierAAuthorizeGuardianMutationDeleteAndQueue(t *testing.T) {
	pusher := &guardianPrincipal{Role: "pusher", PrincipalID: "guardian-pusher-p1"}

	writeCases := []struct {
		path string
		ok   bool
	}{
		{"/.queues/p1/.claims/task", true},
		{"/.queues/p1/.results/task", true},
		{"/.queues/p1/task", false},
		{"/.queues/p1", false},
		{"/.queues/other/.claims/task", false},
		{"/.scans/p1/.claims/x", true},
		{"/.scans/p1", false},
		{"/.scans/p1/.results/x", true},
		{"/.registry/probes/p1/snap", true},
		{"/.registry/probes/p1", false},
		{"/other", false},
	}
	for _, tt := range writeCases {
		if err := authorizeGuardianMutation(pusher, tt.path, false); (err == nil) != tt.ok {
			t.Errorf("write %q err=%v wantOK=%v", tt.path, err, tt.ok)
		}
	}

	deleteCases := []struct {
		path string
		ok   bool
	}{
		{"/.queues/p1/.claims/task", true},
		{"/.queues/p1/.results/task", false},
		{"/.scans/p1/.claims/x", true},
		{"/.scans/p1/.results/x", false},
		{"/.queues/p1", false},
	}
	for _, tt := range deleteCases {
		if err := authorizeGuardianMutation(pusher, tt.path, true); (err == nil) != tt.ok {
			t.Errorf("delete %q err=%v wantOK=%v", tt.path, err, tt.ok)
		}
	}

	noNamespace := &guardianPrincipal{Role: "pusher", PrincipalID: "nope"}
	if err := authorizeGuardianMutation(noNamespace, "/.queues/p1/.claims/x", false); err == nil {
		t.Error("expected namespace-qualified identity error")
	}
	unsupported := &guardianPrincipal{Role: "weird", PrincipalID: "x"}
	if err := authorizeGuardianMutation(unsupported, "/partitions/x", false); err == nil {
		t.Error("expected unsupported role error")
	}
}

func TestTierAProcessGuardianDeleteBranches(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	cfg := DefaultRouterConfig()
	cfg.GuardianStateDir = t.TempDir()
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	r.initPipeline(r.logger)

	if _, err := r.processGuardianDelete(context.Background(), &pb.DeleteGuardianPathsRequest{GuardianToken: "nope"}); err == nil {
		t.Fatal("expected unauthorized delete")
	}
	if _, err := r.processGuardianDelete(context.Background(), &pb.DeleteGuardianPathsRequest{GuardianToken: pipelinePrincipalToken}); err == nil {
		t.Fatal("expected empty-deletes error")
	}
	if _, err := r.processGuardianDelete(context.Background(), &pb.DeleteGuardianPathsRequest{
		GuardianToken: pipelinePrincipalToken,
		Deletes:       []*pb.GuardianPathDelete{{LogicalPath: "/../x"}},
	}); err == nil {
		t.Fatal("expected invalid path error")
	}

	// Deleting a missing version is a no-op success.
	if _, err := r.processGuardianDelete(context.Background(), &pb.DeleteGuardianPathsRequest{
		GuardianToken: pipelinePrincipalToken,
		Deletes:       []*pb.GuardianPathDelete{{LogicalPath: "/.pipelines/missing.yml"}},
	}); err != nil {
		t.Fatalf("delete missing: %v", err)
	}

	// Create a version, then fail on expected-version mismatches.
	if _, err := r.writePipelinePath("/.pipelines/del.yml", []byte(tierAPipelineYAML), ""); err != nil {
		t.Fatalf("write pipeline: %v", err)
	}
	if _, err := r.processGuardianDelete(context.Background(), &pb.DeleteGuardianPathsRequest{
		GuardianToken: pipelinePrincipalToken,
		Deletes:       []*pb.GuardianPathDelete{{LogicalPath: "/.pipelines/del.yml", ExpectedVersionId: "absent"}},
	}); err == nil {
		t.Fatal("expected already-exists error")
	}
	if _, err := r.processGuardianDelete(context.Background(), &pb.DeleteGuardianPathsRequest{
		GuardianToken: pipelinePrincipalToken,
		Deletes:       []*pb.GuardianPathDelete{{LogicalPath: "/.pipelines/del.yml", ExpectedVersionId: "bogus"}},
	}); err == nil {
		t.Fatal("expected version-mismatch error")
	}

	// No healthy nodes.
	r.mu.Lock()
	r.nodes["node-a"].info.Healthy = false
	r.mu.Unlock()
	if _, err := r.processGuardianDelete(context.Background(), &pb.DeleteGuardianPathsRequest{
		GuardianToken: pipelinePrincipalToken,
		Deletes:       []*pb.GuardianPathDelete{{LogicalPath: "/.pipelines/del.yml"}},
	}); err == nil {
		t.Fatalf("no nodes should fail")
	}
}

func TestTierAApplyGuardianUpsertNodeFailure(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	cfg := DefaultRouterConfig()
	cfg.GuardianStateDir = t.TempDir()
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	r.initPipeline(r.logger)
	nodes[0].failWith("IngestFileBatch", errors.New("disk full"))

	if _, err := r.UpsertGuardianPaths(context.Background(), &pb.UpsertGuardianPathsRequest{
		GuardianToken: pipelinePrincipalToken,
		Writes:        []*pb.GuardianPathWrite{{LogicalPath: "/.pipelines/fail.yml", Content: []byte(tierAPipelineYAML)}},
	}); err == nil {
		t.Fatal("expected node ingest failure")
	}

	// No nodes at all is reported as unavailable.
	empty := NewRouter(DefaultRouterConfig(), nil)
	defer empty.Close()
	empty.initPipeline(empty.logger)
	if _, err := empty.UpsertGuardianPaths(context.Background(), &pb.UpsertGuardianPathsRequest{
		GuardianToken: pipelinePrincipalToken,
		Writes:        []*pb.GuardianPathWrite{{LogicalPath: "/.pipelines/x.yml", Content: []byte("x")}},
	}); status.Code(err) != codes.Unavailable {
		t.Fatalf("no nodes = %v", err)
	}
}

// --- workspace cancel branches ------------------------------------------

func TestTierAWorkspaceJobCancelDuringProgress(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	cfg := DefaultRouterConfig()
	cfg.EncryptionKey = make([]byte, 32)
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	fake := newTierAFakeFetcher(t)
	defer fake.close()
	attachTierAFetcher(t, r, fake)

	fake.publish = []*pb.RepoSyncProgress{
		{Repository: &pb.WorkspaceRepositoryRef{StorageId: "r1", DisplayPath: "a", Branch: "main"}, Status: pb.RepoSyncStatus_REPO_SYNC_STATUS_UNCHANGED},
		{Repository: &pb.WorkspaceRepositoryRef{StorageId: "r2", DisplayPath: "b", Branch: "main"}, Status: pb.RepoSyncStatus_REPO_SYNC_STATUS_UNCHANGED},
	}
	bundle := &stagedWorkspaceBundle{
		bundleID: "b", workspaceID: "ws", data: []byte("d"), bundle: tierATestBundle(),
		createdAt: time.Now(), expiresAt: time.Now().Add(time.Hour),
	}
	ctx, cancel := context.WithCancel(context.Background())
	entry := &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "j", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_PUBLISH}}
	if err := r.runWorkspacePublishJob(ctx, entry, &pb.PublishWorkspaceRequest{BundleId: "b"}, bundle, func(ev *pb.WorkspaceSyncEvent) error {
		if ev.GetEventType() == pb.WorkspaceSyncEventType_WORKSPACE_SYNC_EVENT_REPOSITORY_COMPLETED {
			cancel()
		}
		return nil
	}); err != nil {
		t.Fatalf("publish cancel: %v", err)
	}
	if entry.snapshot().GetState() != pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_CANCELLED {
		t.Fatalf("publish state = %v, want CANCELLED", entry.snapshot().GetState())
	}

	fake.commit = []*pb.RepoSyncProgress{
		{Repository: &pb.WorkspaceRepositoryRef{StorageId: "r1", DisplayPath: "a", Branch: "main"}, Status: pb.RepoSyncStatus_REPO_SYNC_STATUS_UNCHANGED},
		{Repository: &pb.WorkspaceRepositoryRef{StorageId: "r2", DisplayPath: "b", Branch: "main"}, Status: pb.RepoSyncStatus_REPO_SYNC_STATUS_UNCHANGED},
	}
	commitBundle := &stagedWorkspaceBundle{
		bundleID: "c", workspaceID: "ws", data: []byte("d"), commitBundle: tierATestCommitBundle(),
		createdAt: time.Now(), expiresAt: time.Now().Add(time.Hour),
	}
	ctx, cancel = context.WithCancel(context.Background())
	entry = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "j2", WorkspaceId: "ws", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH}}
	if err := r.runWorkspaceCommitPushJob(ctx, entry, &pb.PushWorkspaceCommitsRequest{BundleId: "c"}, "feature/x", commitBundle, func(ev *pb.WorkspaceSyncEvent) error {
		if ev.GetEventType() == pb.WorkspaceSyncEventType_WORKSPACE_SYNC_EVENT_REPOSITORY_COMPLETED {
			cancel()
		}
		return nil
	}); err != nil {
		t.Fatalf("push cancel: %v", err)
	}
	if entry.snapshot().GetState() != pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_CANCELLED {
		t.Fatalf("push state = %v, want CANCELLED; repos=%+v err=%q", entry.snapshot().GetState(), entry.snapshot().GetRepositories(), entry.snapshot().GetErrorMessage())
	}
}

// --- UI dispatch ---------------------------------------------------------

func TestTierAUIRequestDispatch(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	r.ingestedRepos["repo"] = &ingestedRepo{repoID: "github.com/acme/repo", repoURL: "https://github.com/acme/repo"}
	go r.handleUIRequests()
	defer r.Close()

	for _, requestType := range []UIRequestType{UIRequestRepositories, UIRequestStatus, UIRequestRouters, UIRequestDependencies} {
		respChan := make(chan UIResponse, 1)
		r.processUIRequest(UIRequest{Type: requestType, Response: respChan})
		select {
		case resp := <-respChan:
			if resp.Error != nil || resp.Data == nil {
				t.Fatalf("type %v response = %+v", requestType, resp)
			}
		case <-time.After(time.Second):
			t.Fatalf("type %v did not respond", requestType)
		}
	}

	data, err := r.sendUIRequest(UIRequestRepositories, time.Second)
	if err != nil || data == nil {
		t.Fatalf("sendUIRequest = %v %v", data, err)
	}

}

// --- workspace bundle persistence ---------------------------------------

func TestTierAStoreWorkspaceBundlePersistent(t *testing.T) {
	cfg := DefaultRouterConfig()
	cfg.WorkspaceStateDir = t.TempDir()
	r := NewRouter(cfg, nil)
	defer r.Close()
	if r.workspaceJobStore == nil {
		t.Fatal("expected a persistent store")
	}

	publish := &stagedWorkspaceBundle{
		bundleID: "p", workspaceID: "ws", data: []byte("d"), bundle: tierATestBundle(),
		createdAt: time.Now(), expiresAt: time.Now().Add(time.Hour),
	}
	if err := r.storeWorkspaceBundle(publish); err != nil {
		t.Fatalf("store publish bundle: %v", err)
	}
	commit := &stagedWorkspaceBundle{
		bundleID: "c", workspaceID: "ws", data: []byte("d"), commitBundle: tierATestCommitBundle(),
		createdAt: time.Now(), expiresAt: time.Now().Add(time.Hour),
	}
	if err := r.storeWorkspaceBundle(commit); err != nil {
		t.Fatalf("store commit bundle: %v", err)
	}

	// Persistence failure surfaces.
	r.workspaceJobStore.Close()
	if err := r.storeWorkspaceBundle(&stagedWorkspaceBundle{
		bundleID: "x", workspaceID: "ws", data: []byte("d"), bundle: tierATestBundle(),
		createdAt: time.Now(), expiresAt: time.Now().Add(time.Hour),
	}); err == nil {
		t.Fatal("expected persistence failure after store close")
	}
}

func TestTierACancelWorkspaceSyncJobHelper(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	entry := &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{
		JobId: "j", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_REFRESH,
		State: pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_RUNNING,
	}}
	if err := r.cancelWorkspaceSyncJob(entry); err != nil {
		t.Fatalf("cancel helper: %v", err)
	}
	if entry.snapshot().GetState() != pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_CANCELLED {
		t.Fatalf("state = %v", entry.snapshot().GetState())
	}

	cfg := DefaultRouterConfig()
	cfg.WorkspaceStateDir = t.TempDir()
	persisted := NewRouter(cfg, nil)
	defer persisted.Close()
	persisted.workspaceJobStore.Close()
	entry2 := &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "j2", State: pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_RUNNING}}
	if err := persisted.cancelWorkspaceSyncJob(entry2); err == nil {
		t.Fatal("expected persistence failure")
	}
}

// --- guardian node client dialing ---------------------------------------

func TestTierAGuardianNodeClientDial(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	client, closeFn, err := r.guardianNodeClient(guardianNodeTarget{id: "node-a", address: nodes[0].addr})
	if err != nil || client == nil {
		t.Fatalf("dial client: %v", err)
	}
	closeFn()

	// A bad TLS contract fails the dial configuration.
	badCfg := DefaultRouterConfig()
	badCfg.Transport = transport.FromEnv(tlsx.EnvConfig{Mode: tlsx.ModeRequired})
	bad := NewRouter(badCfg, nil)
	defer bad.Close()
	if _, _, err := bad.guardianNodeClient(guardianNodeTarget{id: "x", address: "127.0.0.1:1"}); err == nil {
		t.Fatal("expected transport configuration error")
	}
}

// --- ownership gate ------------------------------------------------------

func TestTierAEnforceOwnershipGate(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	bundle := tierATestCommitBundle()
	ctx := context.Background()

	// Disabled gate.
	if err := r.enforceOwnershipGate(ctx, "", bundle); err != nil {
		t.Fatalf("disabled gate: %v", err)
	}

	r.config.OwnershipGateEnabled = true
	if err := r.enforceOwnershipGate(ctx, "", nil); err != nil {
		t.Fatalf("nil bundle: %v", err)
	}
	if err := r.enforceOwnershipGate(ctx, "feature/x", bundle); err != nil {
		t.Fatalf("review branch should pass: %v", err)
	}
	emptyBundle := &workspacebundle.SourceCommitBundle{WorkspaceID: "ws"}
	if err := r.enforceOwnershipGate(ctx, "", emptyBundle); err != nil {
		t.Fatalf("empty paths: %v", err)
	}
	if err := r.enforceOwnershipGate(ctx, "", bundle); err == nil {
		t.Fatal("expected fail-closed without a resolver")
	}

	// With a resolver that reports ownership, the gate opens.
	r.ownershipResolverFull = authz.NewOwnershipResolver(tierAOwnersSource{owners: &authz.OwnersFile{
		Version:     1,
		Maintainers: []authz.OwnerRef{{Team: "team"}},
	}}, nil)
	ownedCtx := authz.ContextWithIdentity(ctx, authz.Identity{Subject: "alice@example.com"})
	if err := r.enforceOwnershipGate(ownedCtx, "", bundle); err != nil {
		t.Fatalf("resolver-owned push should pass: %v", err)
	}
}

// --- SQL scope -----------------------------------------------------------

func TestTierAQuerySQLScopeDirect(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	r.config.RequireSQLPolicy = false
	defer r.Close()

	// No policy and not required: unrestricted.
	parts, restricted, err := r.querySQLScope(context.Background(), policy.SignalLogs, nil, false)
	if err != nil || restricted || parts != nil {
		t.Fatalf("no policy = %v %v %v", parts, restricted, err)
	}

	// No policy but required: fail closed.
	r.config.RequireSQLPolicy = true
	if _, _, err := r.querySQLScope(context.Background(), policy.SignalLogs, nil, false); err == nil {
		t.Fatal("expected required-policy error")
	}

	// Policy loaded: admin bypasses, anonymous is restricted.
	r.config.RequireSQLPolicy = false
	r.accessPolicy = newTestAccessPolicy(t, true)
	r.accessPolicy.loggedAt = map[string]time.Time{}
	adminCtx := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "admin@example.com"})
	if parts, restricted, err := r.querySQLScope(adminCtx, policy.SignalLogs, nil, false); err != nil || restricted || parts != nil {
		t.Fatalf("admin scope = %v %v %v", parts, restricted, err)
	}
	parts, restricted, err = r.querySQLScope(context.Background(), policy.SignalLogs, []string{"team-a"}, true)
	if err != nil || !restricted || len(parts) != 0 {
		t.Fatalf("anonymous scope = %v %v %v", parts, restricted, err)
	}

	// Missing bundle with requirement enabled fails closed.
	r.accessPolicy = &accessPolicyState{}
	r.accessPolicy.enforce.Store(true)
	r.config.RequireSQLPolicy = true
	if _, _, err := r.querySQLScope(context.Background(), policy.SignalLogs, nil, false); err == nil {
		t.Fatal("expected missing-bundle error")
	}
}

// --- guardian status helpers --------------------------------------------

func TestTierAGuardianStatusHelpers(t *testing.T) {
	if guardianUpsertStatus(nil) != nil {
		t.Fatal("nil error should map to nil")
	}
	if status.Code(guardianUpsertStatus(guardian.ErrConflict)) != codes.Internal {
		t.Fatalf("conflict upsert status = %v", guardianUpsertStatus(guardian.ErrConflict))
	}
	if status.Code(guardianUpsertStatus(errors.New("connection refused"))) != codes.Unavailable {
		t.Fatalf("transport upsert status = %v", guardianUpsertStatus(errors.New("connection refused")))
	}

	if status.Code(guardianVersionCommitStatus(guardian.ErrExists)) != codes.AlreadyExists {
		t.Fatal("exists should map to AlreadyExists")
	}
	if status.Code(guardianVersionCommitStatus(guardian.ErrConflict)) != codes.FailedPrecondition {
		t.Fatal("conflict should map to FailedPrecondition")
	}
	if status.Code(guardianVersionCommitStatus(errors.New("other"))) != codes.Internal {
		t.Fatal("other should map to Internal")
	}

	// GetGuardianVersion validation.
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	if _, err := r.GetGuardianVersion(context.Background(), &pb.GetGuardianVersionRequest{}); err == nil {
		t.Fatal("expected invalid token error")
	}
	r.guardianPrincipals.upsertConnectedClient("cp", "tok", "control-plane", "cp", "")
	if _, err := r.GetGuardianVersion(context.Background(), &pb.GetGuardianVersionRequest{GuardianToken: "tok", LogicalPath: "/../x"}); err == nil {
		t.Fatal("expected invalid path error")
	}
	if _, err := r.GetGuardianVersion(context.Background(), &pb.GetGuardianVersionRequest{GuardianToken: "tok", LogicalPath: "/partitions/x/a.yaml"}); err == nil {
		t.Fatal("expected missing version id error")
	}
	if _, err := r.GetGuardianVersion(context.Background(), &pb.GetGuardianVersionRequest{GuardianToken: "tok", LogicalPath: "/partitions/x/a.yaml", VersionId: "v1"}); err == nil {
		t.Fatal("expected version-not-found error")
	}
}

// --- auto-refresh fetcher paths -----------------------------------------

func TestTierAAutoRefreshProbeWithFetcher(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	fake := newTierAFakeFetcher(t)
	defer fake.close()
	attachTierAFetcher(t, r, fake)

	watcher := newAutoRefreshWorker(r, time.Minute, 2, r.logger)
	watcher.configure(0, 1, 2, time.Hour, t.TempDir(), false, "", "")

	repo := &ingestedRepo{
		repoID: "github.com/acme/a", repoURL: "https://github.com/acme/a", branch: "main",
		commitHash: "aaa", ingestedAt: time.Now(),
	}
	r.ingestedRepos["repo-a"] = repo

	fake.probes = []*pb.RepoSyncProgress{{
		Repository: &pb.WorkspaceRepositoryRef{StorageId: "repo-a", DisplayPath: repo.repoID, RepoUrl: repo.repoURL, Branch: "main"},
		Status:     pb.RepoSyncStatus_REPO_SYNC_STATUS_UNCHANGED,
	}}
	watcher.probeRepo("repo-a", repo, "manual")
	if watcher.probes["unchanged"] != 1 {
		t.Fatalf("probes = %+v", watcher.probes)
	}

	// Probe error applies a backoff.
	fake.probeErr = errors.New("probe failed")
	watcher.probeRepo("repo-a", repo, "manual")
	if watcher.probes["error"] == 0 {
		t.Fatal("expected probe error")
	}

	// Batch processing maps results by storage id and by position.
	fake.probeErr = nil
	fake.probes = []*pb.RepoSyncProgress{
		{Repository: &pb.WorkspaceRepositoryRef{StorageId: "repo-a"}, Status: pb.RepoSyncStatus_REPO_SYNC_STATUS_UNCHANGED},
		{Repository: &pb.WorkspaceRepositoryRef{}, Status: pb.RepoSyncStatus_REPO_SYNC_STATUS_UNCHANGED},
	}
	r.ingestedRepos["repo-b"] = &ingestedRepo{repoID: "b", repoURL: "https://github.com/acme/b", branch: "main", commitHash: "bbb"}
	watcher.processBatch(context.Background(), []*watchEntry{{storageID: "repo-a"}, {storageID: "repo-b"}, {storageID: "missing"}})

	// saveState tolerates an unusable state directory.
	badState := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(badState, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	watcher.stateDir = badState
	watcher.scheduleAt("repo-a", time.Now())
	watcher.saveState()
}

// --- search index deletion ----------------------------------------------

type tierAFakeSearch struct {
	pb.UnimplementedMonoFSSearchServer
	deleteCalls int
	err         error
}

func (s *tierAFakeSearch) DeleteIndex(context.Context, *pb.DeleteIndexRequest) (*pb.DeleteIndexResponse, error) {
	s.deleteCalls++
	if s.err != nil {
		return nil, s.err
	}
	return &pb.DeleteIndexResponse{Success: true}, nil
}

func TestTierADeleteSearchIndex(t *testing.T) {
	search := &tierAFakeSearch{}
	cfg := DefaultRouterConfig()
	cfg.RequireSQLPolicy = false
	r := NewRouter(cfg, nil)
	defer r.Close()

	// No client is a no-op.
	r.deleteSearchIndex(context.Background(), "repo")

	// Install a search client backed by an in-process server.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()
	server := grpc.NewServer()
	pb.RegisterMonoFSSearchServer(server, search)
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	r.setSearchClientConn(conn)

	r.deleteSearchIndex(context.Background(), "repo")
	if search.deleteCalls != 1 {
		t.Fatalf("delete calls = %d", search.deleteCalls)
	}

	search.err = errors.New("boom")
	r.deleteSearchIndex(context.Background(), "repo")
}

// --- storage import guard -----------------------------------------------

var _ = storage.DefaultRegistry
var _ = http.MethodGet
