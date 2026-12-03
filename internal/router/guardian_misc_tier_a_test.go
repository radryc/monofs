package router

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// --- guardian coordinator lease -----------------------------------------

func TestTierAStartGuardianCoordinatorLease(t *testing.T) {
	modeCases := []struct {
		name       string
		mode       string
		backend    string
		allowMulti bool
		wantLeader bool
	}{
		{name: "default local is off", mode: "", backend: "local", wantLeader: true},
		{name: "explicit off", mode: "off", backend: "local", wantLeader: true},
		{name: "required without kubernetes fails closed", mode: "required", backend: "local", wantLeader: false},
		{name: "auto without kubernetes is single-router", mode: "auto", backend: "local", wantLeader: true},
		{name: "kvs default requires lease", mode: "", backend: "kvs", wantLeader: false},
	}
	for _, tt := range modeCases {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultRouterConfig()
			cfg.GuardianCoordinatorLease = tt.mode
			cfg.GuardianVersionBackend = tt.backend
			cfg.GuardianAllowMultiWriter = tt.allowMulti
			r := NewRouter(cfg, nil)
			defer r.Close()
			if r.guardianLeader.Load() != tt.wantLeader {
				t.Fatalf("leader = %v, want %v", r.guardianLeader.Load(), tt.wantLeader)
			}
			err := r.requireGuardianCoordinator()
			if tt.allowMulti && err != nil {
				t.Fatalf("multi-writer should bypass: %v", err)
			}
			if tt.wantLeader && err != nil {
				t.Fatalf("leader should be allowed: %v", err)
			}
			if !tt.wantLeader && err == nil {
				t.Fatal("non-leader should be rejected")
			}
		})
	}

	// KVS backend with the lease off and multi-writer enabled is allowed.
	cfg := DefaultRouterConfig()
	cfg.GuardianVersionBackend = "kvs"
	cfg.GuardianCoordinatorLease = "off"
	cfg.GuardianAllowMultiWriter = true
	r := NewRouter(cfg, nil)
	defer r.Close()
	if err := r.requireGuardianCoordinator(); err != nil {
		t.Fatalf("multi-writer kvs: %v", err)
	}

	// Lease name/namespace overrides are accepted.
	cfg = DefaultRouterConfig()
	cfg.GuardianCoordinatorLease = "auto"
	cfg.GuardianCoordinatorLeaseName = "custom"
	cfg.GuardianCoordinatorLeaseNS = "custom-ns"
	r = NewRouter(cfg, nil)
	defer r.Close()
	r.stopGuardianCoordinatorLease()
	if r.guardianLeader.Load() {
		t.Fatal("stop should clear leadership")
	}
}

// --- guardian path mutation authorization -------------------------------

func TestTierAAuthorizeGuardianMutation(t *testing.T) {
	if err := authorizeGuardianMutation(nil, "/partitions/x", false); err == nil {
		t.Fatal("nil principal should be rejected")
	}

	cases := []struct {
		principal *guardianPrincipal
		path      string
		wantOK    bool
	}{
		{&guardianPrincipal{Role: "control-plane"}, "/partitions/any/file", true},
		{&guardianPrincipal{Role: "cli"}, "/partitions/any/file", true},
		{&guardianPrincipal{Role: "pipeline", PrincipalID: "monofs-pipeline"}, "/.pipelines/ci.yml", true},
		{&guardianPrincipal{Role: "pipeline", PrincipalID: "monofs-pipeline"}, "/.queues/pipeline/x", true},
		{&guardianPrincipal{Role: "pipeline", PrincipalID: "monofs-pipeline"}, "/partitions/x", false},
		{&guardianPrincipal{Role: "doctor", PrincipalID: "doctor"}, "/doctor/v1/file", true},
		{&guardianPrincipal{Role: "doctor", PrincipalID: "doctor"}, "/partitions/doctor-system/x", true},
		{&guardianPrincipal{Role: "doctor", PrincipalID: "doctor"}, "/partitions/other/x", false},
		{&guardianPrincipal{Role: "pusher", PrincipalID: "guardian-pusher-a"}, "/.queues/a/.state/x", true},
		{&guardianPrincipal{Role: "pusher", PrincipalID: "guardian-pusher-a"}, "/.queues/b/.state/x", false},
		{&guardianPrincipal{Role: "pusher", PrincipalID: "guardian-pusher-a"}, "/.registry/probes/a/snap.json", true},
		{&guardianPrincipal{Role: "pusher", PrincipalID: "guardian-pusher-a"}, "/.registry/probes/b/snap.json", false},
		{&guardianPrincipal{Role: "pusher", PrincipalID: "guardian-pusher-a"}, "/.scans/a/.claims/x", true},
		{&guardianPrincipal{Role: "pusher", PrincipalID: "guardian-pusher-a"}, "/.scans/a/.results/x", true},
		{&guardianPrincipal{Role: "pusher", PrincipalID: "guardian-pusher-a"}, "/.scans/a/data", false},
		{&guardianPrincipal{Role: "pusher", PrincipalID: "guardian-pusher-a"}, "/.scans/b/.claims/x", false},
		{&guardianPrincipal{Role: "pusher", PrincipalID: "other"}, "/.scans/a/x", false},
		{&guardianPrincipal{Role: "viewer"}, "/partitions/x", false},
	}
	for _, tt := range cases {
		err := authorizeGuardianMutation(tt.principal, tt.path, false)
		if (err == nil) != tt.wantOK {
			t.Errorf("authorize(%q,%q) err=%v wantOK=%v", tt.principal.Role, tt.path, err, tt.wantOK)
		}
	}
}

// --- guardian delete / upsert -------------------------------------------

func TestTierADeleteGuardianPaths(t *testing.T) {
	r, _, node, cleanup := newGuardianRouterTestHarness(t)
	defer cleanup()

	// Invalid token.
	if _, err := r.DeleteGuardianPaths(context.Background(), &pb.DeleteGuardianPathsRequest{GuardianToken: "nope"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("invalid token = %v", err)
	}
	// No deletes.
	if _, err := r.DeleteGuardianPaths(context.Background(), &pb.DeleteGuardianPathsRequest{GuardianToken: "secret-token"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty deletes = %v", err)
	}
	// Invalid logical path.
	if _, err := r.DeleteGuardianPaths(context.Background(), &pb.DeleteGuardianPathsRequest{
		GuardianToken: "secret-token",
		Deletes:       []*pb.GuardianPathDelete{{LogicalPath: "../../etc/passwd"}},
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid path = %v", err)
	}
	// Guardian-system root cannot be deleted.
	if _, err := r.DeleteGuardianPaths(context.Background(), &pb.DeleteGuardianPathsRequest{
		GuardianToken: "secret-token",
		Deletes:       []*pb.GuardianPathDelete{{LogicalPath: "/"}},
	}); err == nil {
		t.Fatal("expected guardian-system root delete rejection")
	}

	// Create a file, then delete it with the current version id.
	if _, err := r.UpsertGuardianPaths(context.Background(), &pb.UpsertGuardianPathsRequest{
		GuardianToken: "secret-token",
		Writes: []*pb.GuardianPathWrite{{
			LogicalPath: "/partitions/genomics/intents/del.yaml",
			Content:     []byte("kind: Intent\n"),
		}},
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	rec, exists := r.guardianVersions.CurrentVersion("/partitions/genomics/intents/del.yaml")
	if !exists {
		t.Fatal("expected a version")
	}

	// Wrong expected version.
	if _, err := r.DeleteGuardianPaths(context.Background(), &pb.DeleteGuardianPathsRequest{
		GuardianToken: "secret-token",
		Deletes:       []*pb.GuardianPathDelete{{LogicalPath: "/partitions/genomics/intents/del.yaml", ExpectedVersionId: "bogus"}},
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("wrong expected version = %v", err)
	}
	// Expected absent when the file exists.
	if _, err := r.DeleteGuardianPaths(context.Background(), &pb.DeleteGuardianPathsRequest{
		GuardianToken: "secret-token",
		Deletes:       []*pb.GuardianPathDelete{{LogicalPath: "/partitions/genomics/intents/del.yaml", ExpectedVersionId: "absent"}},
	}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("expected absent = %v", err)
	}

	resp, err := r.DeleteGuardianPaths(context.Background(), &pb.DeleteGuardianPathsRequest{
		GuardianToken: "secret-token",
		Deletes:       []*pb.GuardianPathDelete{{LogicalPath: "/partitions/genomics/intents/del.yaml", ExpectedVersionId: rec.VersionID}},
		Context:       &pb.GuardianMutationContext{Reason: "test", CorrelationId: "c1"},
	})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !resp.GetSuccess() {
		t.Fatalf("delete resp = %+v", resp)
	}

	// Deleting a missing file is a no-op success.
	if _, err := r.DeleteGuardianPaths(context.Background(), &pb.DeleteGuardianPathsRequest{
		GuardianToken: "secret-token",
		Deletes:       []*pb.GuardianPathDelete{{LogicalPath: "/partitions/genomics/intents/missing.yaml"}},
	}); err != nil {
		t.Fatalf("delete missing: %v", err)
	}

	// Deleting a whole partition (empty relative path) deletes the repo.
	if _, err := r.DeleteGuardianPaths(context.Background(), &pb.DeleteGuardianPathsRequest{
		GuardianToken: "secret-token",
		Deletes:       []*pb.GuardianPathDelete{{LogicalPath: "/partitions/genomics"}},
	}); err != nil {
		t.Fatalf("delete partition: %v", err)
	}
	node.mu.Lock()
	deleteRepoCalls := node.deleteRepoCalls
	node.mu.Unlock()
	if deleteRepoCalls == 0 {
		t.Fatal("expected node DeleteRepository call for partition delete")
	}

	// No healthy nodes.
	routerNoNodes := NewRouter(DefaultRouterConfig(), nil)
	defer routerNoNodes.Close()
	routerNoNodes.guardianPrincipalForTest(t, "secret-token")
	if _, err := routerNoNodes.DeleteGuardianPaths(context.Background(), &pb.DeleteGuardianPathsRequest{
		GuardianToken: "secret-token",
		Deletes:       []*pb.GuardianPathDelete{{LogicalPath: "/partitions/genomics/x.yaml"}},
	}); status.Code(err) != codes.Unavailable {
		t.Fatalf("no nodes = %v", err)
	}
}

// guardianPrincipalForTest seeds a control-plane principal on a router without
// going through RegisterClient's node/guardian bookkeeping.
func (r *Router) guardianPrincipalForTest(t *testing.T, token string) {
	t.Helper()
	if _, err := r.guardianPrincipals.upsertConnectedClient("test-control-plane", token, "control-plane", "test", ""); err != nil {
		t.Fatalf("seed principal: %v", err)
	}
}

func TestTierAProcessGuardianUpsertErrors(t *testing.T) {
	r, _, _, cleanup := newGuardianRouterTestHarness(t)
	defer cleanup()

	// Invalid token.
	if _, err := r.UpsertGuardianPaths(context.Background(), &pb.UpsertGuardianPathsRequest{GuardianToken: "nope"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("invalid token = %v", err)
	}
	// No writes.
	if _, err := r.UpsertGuardianPaths(context.Background(), &pb.UpsertGuardianPathsRequest{GuardianToken: "secret-token"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty writes = %v", err)
	}
	// Invalid path / directory target.
	if _, err := r.UpsertGuardianPaths(context.Background(), &pb.UpsertGuardianPathsRequest{
		GuardianToken: "secret-token",
		Writes:        []*pb.GuardianPathWrite{{LogicalPath: "../../evil", Content: []byte("x")}},
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid path = %v", err)
	}
	if _, err := r.UpsertGuardianPaths(context.Background(), &pb.UpsertGuardianPathsRequest{
		GuardianToken: "secret-token",
		Writes:        []*pb.GuardianPathWrite{{LogicalPath: "/partitions/genomics", Content: []byte("x")}},
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("directory target = %v", err)
	}
	// Pipeline principal may not write partition paths.
	if _, err := r.UpsertGuardianPaths(context.Background(), &pb.UpsertGuardianPathsRequest{
		GuardianToken: pipelinePrincipalToken,
		Writes:        []*pb.GuardianPathWrite{{LogicalPath: "/partitions/genomics/x.yaml", Content: []byte("x")}},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("pipeline partition write = %v", err)
	}

	// Expected version semantics: absent on a fresh path works, then fails.
	if _, err := r.UpsertGuardianPaths(context.Background(), &pb.UpsertGuardianPathsRequest{
		GuardianToken: "secret-token",
		Writes: []*pb.GuardianPathWrite{{
			LogicalPath:       "/partitions/genomics/expected.yaml",
			Content:           []byte("v1"),
			ExpectedVersionId: "absent",
		}},
	}); err != nil {
		t.Fatalf("absent write: %v", err)
	}
	if _, err := r.UpsertGuardianPaths(context.Background(), &pb.UpsertGuardianPathsRequest{
		GuardianToken: "secret-token",
		Writes: []*pb.GuardianPathWrite{{
			LogicalPath:       "/partitions/genomics/expected.yaml",
			Content:           []byte("v2"),
			ExpectedVersionId: "absent",
		}},
	}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("second absent write = %v", err)
	}
	if _, err := r.UpsertGuardianPaths(context.Background(), &pb.UpsertGuardianPathsRequest{
		GuardianToken: "secret-token",
		Writes: []*pb.GuardianPathWrite{{
			LogicalPath:       "/partitions/genomics/expected.yaml",
			Content:           []byte("v3"),
			ExpectedVersionId: "bogus",
		}},
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("wrong expected version = %v", err)
	}

}

// --- guardian reads ------------------------------------------------------

func TestTierAReadGuardianPathErrors(t *testing.T) {
	r, _, node, cleanup := newGuardianRouterTestHarness(t)
	defer cleanup()

	if _, err := r.ReadGuardianPath(context.Background(), &pb.ReadGuardianPathRequest{GuardianToken: "nope", LogicalPath: "/partitions/genomics/x.yaml"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("invalid token = %v", err)
	}
	if _, err := r.ReadGuardianPath(context.Background(), &pb.ReadGuardianPathRequest{GuardianToken: "secret-token", LogicalPath: "../../etc/passwd"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid path = %v", err)
	}

	// Missing version and missing node content.
	resp, err := r.ReadGuardianPath(context.Background(), &pb.ReadGuardianPathRequest{
		GuardianToken: "secret-token",
		LogicalPath:   "/partitions/genomics/intents/never-existed.yaml",
	})
	if err != nil {
		t.Fatalf("read missing: %v", err)
	}
	if resp.GetFound() {
		t.Fatal("expected not found")
	}

	// Missing version but node content present: recover a version record.
	physical := guardianDisplayPathJoin("guardian/genomics", "intents/recovered.yaml")
	node.mu.Lock()
	node.files[physical] = []byte("recovered content\n")
	node.mu.Unlock()

	resp, err = r.ReadGuardianPath(context.Background(), &pb.ReadGuardianPathRequest{
		GuardianToken: "secret-token",
		LogicalPath:   "/partitions/genomics/intents/recovered.yaml",
	})
	if err != nil {
		t.Fatalf("read recovered: %v", err)
	}
	if !resp.GetFound() || string(resp.GetContent()) != "recovered content\n" || resp.GetVersion().GetVersionId() == "" {
		t.Fatalf("recovered response = %+v", resp)
	}

	// A second read now uses the committed version.
	resp, err = r.ReadGuardianPath(context.Background(), &pb.ReadGuardianPathRequest{
		GuardianToken: "secret-token",
		LogicalPath:   "/partitions/genomics/intents/recovered.yaml",
	})
	if err != nil || !resp.GetFound() {
		t.Fatalf("second read = %+v err=%v", resp, err)
	}
}

// --- guardian principal store -------------------------------------------

func TestTierAGuardianPrincipalStore(t *testing.T) {
	dir := t.TempDir()
	store, err := newGuardianPrincipalStore(dir)
	if err != nil {
		t.Fatalf("newGuardianPrincipalStore: %v", err)
	}

	if _, err := store.upsertConnectedClient("p1", "token-1", "viewer", "P1", "http://p1"); err != nil {
		t.Fatalf("upsert p1: %v", err)
	}
	// Re-registering with a new token must drop the old token index entry.
	if _, err := store.upsertConnectedClient("p1", "token-2", "viewer", "P1", "http://p1"); err != nil {
		t.Fatalf("upsert p1 again: %v", err)
	}
	if _, ok := store.validateToken("token-1"); ok {
		t.Fatal("old token should be invalidated")
	}
	if principal, ok := store.validateToken("token-2"); !ok || principal.PrincipalID != "p1" {
		t.Fatalf("new token validation = %+v %v", principal, ok)
	}
	// A token-less principal is rejected.
	if _, err := store.upsertConnectedClient("p2", "", "viewer", "P2", ""); err == nil {
		t.Fatal("expected token-less principal rejection")
	}

	// Flush and reload from disk.
	store.close()
	reloaded, err := newGuardianPrincipalStore(dir)
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	defer reloaded.close()
	if principal, ok := reloaded.validateToken("token-2"); !ok || principal.PrincipalID != "p1" {
		t.Fatalf("reloaded token validation = %+v %v", principal, ok)
	}

	// Corrupt state is reported.
	if err := osWrite(dir, "guardian_principals.json", []byte("{not json")); err != nil {
		t.Fatalf("write corrupt state: %v", err)
	}
	if _, err := newGuardianPrincipalStore(dir); err == nil {
		t.Fatal("expected corrupt state error")
	}
	// Missing state file is fine.
	empty, err := newGuardianPrincipalStore(t.TempDir())
	if err != nil {
		t.Fatalf("empty store: %v", err)
	}
	empty.close()
}

func osWrite(dir, name string, data []byte) error {
	return os.WriteFile(filepath.Join(dir, name), data, 0o600)
}

// --- misc small helpers --------------------------------------------------

func TestTierAMetricsInterceptors(t *testing.T) {
	// The interceptors instrument the call and delegate.
	info := &grpc.UnaryServerInfo{FullMethod: "/monofs.MonoFS/Ping"}
	resp, err := MetricsUnaryInterceptor()(context.Background(), "req", info, func(ctx context.Context, req any) (any, error) {
		return "resp", nil
	})
	if err != nil || resp != "resp" {
		t.Fatalf("unary interceptor = %v %v", resp, err)
	}

	handler := func(srv any, stream grpc.ServerStream) error { return nil }
	if err := MetricsStreamInterceptor()(nil, &tierAEventStreamImpl{ctx: context.Background()}, &grpc.StreamServerInfo{FullMethod: "/monofs.MonoFS/Stream"}, handler); err != nil {
		t.Fatalf("stream interceptor: %v", err)
	}
}

func TestTierACancelWorkspaceSyncJob(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	resp, err := r.CancelWorkspaceSyncJob(context.Background(), &pb.CancelWorkspaceSyncJobRequest{JobId: "missing"})
	if err != nil || resp.GetSuccess() {
		t.Fatalf("cancel missing = %+v %v", resp, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	entry := &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{
		JobId: "job", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH,
		State: pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_RUNNING,
	}, cancel: cancel}
	r.workspaceSyncJobs["job"] = entry
	resp, err = r.CancelWorkspaceSyncJob(context.Background(), &pb.CancelWorkspaceSyncJobRequest{JobId: "job"})
	if err != nil || !resp.GetSuccess() {
		t.Fatalf("cancel running = %+v %v", resp, err)
	}
	if entry.snapshot().GetState() != pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_CANCELLED {
		t.Fatalf("state = %v", entry.snapshot().GetState())
	}
	select {
	case <-ctx.Done():
	default:
		t.Fatal("expected cancel func to be invoked")
	}

	// Already-finished job cannot be cancelled again.
	resp, err = r.CancelWorkspaceSyncJob(context.Background(), &pb.CancelWorkspaceSyncJobRequest{JobId: "job"})
	if err != nil || resp.GetSuccess() {
		t.Fatalf("cancel finished = %+v %v", resp, err)
	}
}

func TestTierAStoreWorkspaceBundleMetadata(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	// Without a persistent store the bundle is kept in memory only.
	entry := &stagedWorkspaceBundle{
		bundleID: "b1", workspaceID: "ws", data: []byte("data"),
		bundle: tierATestBundle(), createdAt: time.Now(), expiresAt: time.Now().Add(time.Hour),
	}
	if err := r.storeWorkspaceBundle(entry); err != nil {
		t.Fatalf("storeWorkspaceBundle: %v", err)
	}
	if r.getWorkspaceBundle("b1") == nil {
		t.Fatal("expected bundle in memory")
	}

	// Commit bundles record a different kind and local commit ids.
	commit := &stagedWorkspaceBundle{
		bundleID: "b2", workspaceID: "ws", data: []byte("data"),
		commitBundle: tierATestCommitBundle(), createdAt: time.Now(), expiresAt: time.Now().Add(time.Hour),
	}
	if err := r.storeWorkspaceBundle(commit); err != nil {
		t.Fatalf("store commit bundle: %v", err)
	}

	// Expired bundles are pruned on read.
	r.workspaceBundles["old"] = &stagedWorkspaceBundle{
		bundleID: "old", workspaceID: "ws", createdAt: time.Now().Add(-2 * time.Hour), expiresAt: time.Now().Add(-time.Hour),
	}
	if r.getWorkspaceBundle("old") != nil {
		t.Fatal("expected expired bundle to be pruned")
	}
}

// --- telemetry fan-out edge cases ---------------------------------------

func TestTierAFanoutQueryDeadlineAndStraggler(t *testing.T) {
	cfg := DefaultRouterConfig()
	cfg.QueryNodeStartTimeout = 30 * time.Millisecond
	cfg.QueryNodeStragglerGrace = 30 * time.Millisecond
	cfg.QueryNodeIdleTimeout = 30 * time.Millisecond
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()

	stream := &tierAQueryResultStream{ctx: context.Background()}
	if err := r.StreamQueryLogs(&pb.QueryLogsRequest{}, stream); err != nil {
		t.Fatalf("baseline stream: %v", err)
	}

	// One node never sends records: the straggler is skipped after the grace
	// period and the healthy node's records still arrive.
	nodes[1].blockStreams = true
	stream = &tierAQueryResultStream{ctx: context.Background()}
	if err := r.StreamQueryLogs(&pb.QueryLogsRequest{}, stream); err != nil {
		t.Fatalf("straggler stream: %v", err)
	}
	if len(stream.sent) == 0 {
		t.Fatal("expected records from the healthy node")
	}

	// An already-expired caller deadline is reported before any fan-out.
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if err := r.StreamQueryLogs(&pb.QueryLogsRequest{}, &tierAQueryResultStream{ctx: ctx}); err == nil {
		t.Fatal("expected expired deadline error")
	}
}

func TestTierAFanoutQueryErrorsAndInvalidJSON(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	// No healthy nodes.
	r.mu.Lock()
	for _, state := range r.nodes {
		state.info.Healthy = false
	}
	r.mu.Unlock()
	if err := r.StreamQueryLogs(&pb.QueryLogsRequest{}, &tierAQueryResultStream{ctx: context.Background()}); err == nil {
		t.Fatal("expected no healthy nodes error")
	}
	r.mu.Lock()
	for _, state := range r.nodes {
		state.info.Healthy = true
	}
	r.mu.Unlock()

	// Every node failing returns the first error.
	nodes[0].fail = map[string]error{"StreamQueryLogs": errors.New("boom-a")}
	nodes[1].fail = map[string]error{"StreamQueryLogs": errors.New("boom-b")}
	if err := r.StreamQueryLogs(&pb.QueryLogsRequest{}, &tierAQueryResultStream{ctx: context.Background()}); err == nil {
		t.Fatalf("expected fan-out error")
	}
	nodes[0].fail = map[string]error{}
	nodes[1].fail = map[string]error{}

	// Invalid JSON from one node and an error from the other is reported.
	nodes[0].streamHook = func(_ string, send func(*pb.QueryResultItem) error) error {
		if err := send(&pb.QueryResultItem{ItemJson: []byte("{bad json")}); err != nil {
			return err
		}
		return errors.New("stream aborted after invalid item")
	}
	nodes[1].streamHook = func(string, func(*pb.QueryResultItem) error) error {
		return errors.New("broken stream")
	}
	if err := r.StreamQueryLogs(&pb.QueryLogsRequest{}, &tierAQueryResultStream{ctx: context.Background()}); err == nil {
		t.Fatalf("expected invalid-json error")
	}
	nodes[0].streamHook = nil
	nodes[1].streamHook = nil

	// Send failure on the client side is returned.
	if err := r.StreamQueryLogs(&pb.QueryLogsRequest{}, &tierAQueryResultStream{ctx: context.Background(), sendErr: errors.New("client gone")}); err == nil {
		t.Fatal("expected send error")
	}
}

// --- checkAllNodes -------------------------------------------------------

func TestTierACheckAllNodes(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b", "node-c")
	cfg := DefaultRouterConfig()
	cfg.UnhealthyThreshold = time.Millisecond
	cfg.HealthProbeTimeout = time.Second
	cfg.ReplicationFactor = 1
	cfg.RebalanceDelay = time.Hour
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()

	// node-a was last seen long ago and its probe fails -> unhealthy + failover.
	r.mu.Lock()
	r.nodes["node-a"].lastSeen = time.Now().Add(-time.Hour)
	r.mu.Unlock()
	nodes[0].failWith("GetNodeInfo", errors.New("dead"))

	// node-b recovers via a successful probe.
	r.mu.Lock()
	r.nodes["node-b"].info.Healthy = false
	r.nodes["node-b"].lastSeen = time.Now().Add(-time.Hour)
	r.mu.Unlock()

	// node-c has no client yet; checkAllNodes dials the real listener.
	r.mu.Lock()
	r.nodes["node-c"].client = nil
	r.nodes["node-c"].conn = nil
	r.nodes["node-c"].lastSeen = time.Now()
	r.mu.Unlock()

	r.checkAllNodes()

	r.mu.RLock()
	healthyA := r.nodes["node-a"].info.Healthy
	healthyB := r.nodes["node-b"].info.Healthy
	clientC := r.nodes["node-c"].client != nil
	r.mu.RUnlock()
	if healthyA {
		t.Fatal("node-a should be unhealthy")
	}
	if !healthyB {
		t.Fatal("node-b should have recovered")
	}
	if !clientC {
		t.Fatal("node-c should have a client after dial")
	}
	if _, ok := r.failoverMap.Load("node-a"); !ok {
		t.Fatal("expected a failover assignment for node-a")
	}

	// A stale node with a failing probe but recently seen stays healthy.
	nodes[1].failWith("GetNodeInfo", errors.New("blip"))
	r.mu.Lock()
	r.nodes["node-b"].lastSeen = time.Now()
	r.mu.Unlock()
	r.checkAllNodes()
	r.mu.RLock()
	healthyB = r.nodes["node-b"].info.Healthy
	r.mu.RUnlock()
	if !healthyB {
		t.Fatal("recent failure should not mark the node unhealthy")
	}
}
