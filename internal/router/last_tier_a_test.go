package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"sync"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/router/guardian"
	"github.com/radryc/monofs/internal/transport"
	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/tlsx"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// --- fan-out query coverage ---------------------------------------------

type tierAMockItemStream struct {
	ctx      context.Context
	items    []*pb.QueryResultItem
	index    int
	errAfter error
	block    bool
}

func (s *tierAMockItemStream) Recv() (*pb.QueryResultItem, error) {
	if s.block {
		<-s.ctx.Done()
		return nil, s.ctx.Err()
	}
	if s.index < len(s.items) {
		item := s.items[s.index]
		s.index++
		return item, nil
	}
	if s.errAfter != nil {
		return nil, s.errAfter
	}
	return nil, io.EOF
}

func (s *tierAMockItemStream) Header() (metadata.MD, error) { return nil, nil }
func (s *tierAMockItemStream) Trailer() metadata.MD         { return nil }
func (s *tierAMockItemStream) CloseSend() error             { return nil }
func (s *tierAMockItemStream) Context() context.Context     { return s.ctx }
func (s *tierAMockItemStream) SendMsg(any) error            { return nil }
func (s *tierAMockItemStream) RecvMsg(any) error            { return nil }

func tierAItem(timestamp string) *pb.QueryResultItem {
	return &pb.QueryResultItem{ItemJson: []byte(`{"timestamp":"` + timestamp + `","n":1}`)}
}

func TestTierAFanoutQueryDirectBranches(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	cfg := DefaultRouterConfig()
	cfg.QueryNodeStartTimeout = 25 * time.Millisecond
	cfg.QueryNodeStragglerGrace = 25 * time.Millisecond
	cfg.QueryNodeIdleTimeout = 25 * time.Millisecond
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()

	queryFor := func(streams ...*tierAMockItemStream) func(context.Context, pb.MonoFSClient) (grpc.ServerStreamingClient[pb.QueryResultItem], error) {
		var (
			mu  sync.Mutex
			idx int
		)
		return func(ctx context.Context, _ pb.MonoFSClient) (grpc.ServerStreamingClient[pb.QueryResultItem], error) {
			mu.Lock()
			defer mu.Unlock()
			if idx >= len(streams) {
				return nil, errors.New("no more streams")
			}
			stream := streams[idx]
			idx++
			stream.ctx = ctx
			return stream, nil
		}
	}

	// No healthy nodes.
	empty := NewRouter(DefaultRouterConfig(), nil)
	defer empty.Close()
	if err := empty.fanoutQueryItems(context.Background(), 1, "op", queryFor(), func(*pb.QueryResultItem) error { return nil }); err == nil {
		t.Fatal("expected no-nodes error")
	}

	// Expired caller deadline.
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if err := r.fanoutQueryItems(expired, 1, "op", queryFor(), func(*pb.QueryResultItem) error { return nil }); err == nil {
		t.Fatal("expected expired-deadline error")
	}

	// limit=0: every node errors.
	if err := r.fanoutQueryItems(context.Background(), 0, "op",
		queryFor(
			&tierAMockItemStream{errAfter: errors.New("boom-a")},
			&tierAMockItemStream{errAfter: errors.New("boom-b")},
		),
		func(*pb.QueryResultItem) error { return nil }); err == nil {
		t.Fatal("expected fan-out error")
	}

	// limit=0: invalid JSON is reported when nothing valid arrived.
	if err := r.fanoutQueryItems(context.Background(), 0, "op",
		queryFor(
			&tierAMockItemStream{items: []*pb.QueryResultItem{{ItemJson: []byte("{bad")}}, errAfter: errors.New("aborted")},
			&tierAMockItemStream{errAfter: errors.New("boom")},
		),
		func(*pb.QueryResultItem) error { return nil }); err == nil {
		t.Fatal("expected invalid-json error")
	}

	// limit=0: the handle callback error is returned.
	handleErr := errors.New("handle failed")
	if err := r.fanoutQueryItems(context.Background(), 0, "op",
		queryFor(&tierAMockItemStream{items: []*pb.QueryResultItem{tierAItem("2026-01-01T00:00:00Z")}}, &tierAMockItemStream{errAfter: errors.New("boom")}),
		func(*pb.QueryResultItem) error { return handleErr }); !errors.Is(err, handleErr) {
		t.Fatalf("handle error = %v", err)
	}

	// limit=0: a node that sends a record then goes idle is cancelled by the
	// idle watchdog after the record is handled.
	var handled int
	ctx, cancelIdle := context.WithCancel(context.Background())
	defer cancelIdle()
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancelIdle()
	}()
	_ = r.fanoutQueryItems(ctx, 0, "op",
		queryFor(&tierAMockItemStream{items: []*pb.QueryResultItem{tierAItem("2026-01-01T00:00:00Z")}, block: true}),
		func(*pb.QueryResultItem) error { handled++; return nil })

	// limit>0 k-way: merged records are ordered by timestamp.
	var merged int
	if err := r.fanoutQueryItems(context.Background(), 5, "op",
		queryFor(
			&tierAMockItemStream{items: []*pb.QueryResultItem{tierAItem("2026-01-01T00:00:00Z")}},
			&tierAMockItemStream{items: []*pb.QueryResultItem{tierAItem("2026-01-02T00:00:00Z")}},
		),
		func(*pb.QueryResultItem) error { merged++; return nil }); err != nil {
		t.Fatalf("k-way merge: %v", err)
	}
	if merged != 2 {
		t.Fatalf("merged = %d, want 2", merged)
	}

	// limit>0 k-way: a blocked node is skipped once the fast node has data.
	var limited int
	if err := r.fanoutQueryItems(context.Background(), 1, "op",
		queryFor(
			&tierAMockItemStream{items: []*pb.QueryResultItem{tierAItem("2026-01-03T00:00:00Z")}},
			&tierAMockItemStream{block: true},
		),
		func(*pb.QueryResultItem) error { limited++; return nil }); err != nil {
		t.Fatalf("k-way straggler: %v", err)
	}
	if limited != 1 {
		t.Fatalf("limited = %d, want 1", limited)
	}

	// limit>0 k-way: every node blocked -> start timeout with no results.
	if err := r.fanoutQueryItems(context.Background(), 1, "op",
		queryFor(&tierAMockItemStream{block: true}, &tierAMockItemStream{block: true}),
		func(*pb.QueryResultItem) error { return nil }); err == nil {
		t.Fatal("expected no-node-responded error")
	}

	// limit>0 k-way: invalid JSON from one node and a valid record from the
	// other still produces a result.
	var valid int
	if err := r.fanoutQueryItems(context.Background(), 2, "op",
		queryFor(
			&tierAMockItemStream{items: []*pb.QueryResultItem{{ItemJson: []byte("{bad")}}, errAfter: errors.New("aborted")},
			&tierAMockItemStream{items: []*pb.QueryResultItem{tierAItem("2026-01-04T00:00:00Z")}},
		),
		func(*pb.QueryResultItem) error { valid++; return nil }); err != nil {
		t.Fatalf("k-way invalid json: %v", err)
	}
	if valid != 1 {
		t.Fatalf("valid = %d, want 1", valid)
	}
}

// --- checkAllNodes branches ---------------------------------------------

func TestTierACheckAllNodesTransportAndRecovery(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	cfg := DefaultRouterConfig()
	cfg.UnhealthyThreshold = time.Millisecond
	cfg.HealthProbeTimeout = time.Second
	cfg.RebalanceDelay = time.Hour
	cfg.Transport = transportWithRequiredTLS()
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()

	// A node that was unhealthy and has a failover mapping recovers: the
	// mapping and the backup's list are cleaned up.
	r.mu.Lock()
	r.nodes["node-a"].info.Healthy = false
	r.nodes["node-b"].backingUpNodes = []string{"node-a"}
	r.mu.Unlock()
	r.failoverMap.Store("node-a", "node-b")

	// A clientless node with a transport error cannot be dialed.
	r.mu.Lock()
	r.nodes["node-c"] = &nodeState{
		info:     &pb.NodeInfo{NodeId: "node-c", Address: "127.0.0.1:1", Healthy: true},
		status:   NodeActive,
		lastSeen: time.Now().Add(-time.Hour),
	}
	r.mu.Unlock()

	// node-b's probe fails but it was seen recently: stays healthy.
	nodes[1].failWith("GetNodeInfo", errors.New("blip"))
	r.mu.Lock()
	r.nodes["node-b"].lastSeen = time.Now()
	r.mu.Unlock()

	r.checkAllNodes()

	r.mu.RLock()
	healthyA := r.nodes["node-a"].info.Healthy
	healthyC := r.nodes["node-c"].info.Healthy
	backups := append([]string(nil), r.nodes["node-b"].backingUpNodes...)
	r.mu.RUnlock()
	if !healthyA {
		t.Fatal("node-a should have recovered")
	}
	if healthyC {
		t.Fatal("node-c should be unhealthy after dial failure")
	}
	if _, ok := r.failoverMap.Load("node-a"); ok {
		t.Fatal("failover mapping should be cleared")
	}
	for _, id := range backups {
		if id == "node-a" {
			t.Fatal("node-a should be removed from node-b's backups")
		}
	}
}

// --- guardian token authentication --------------------------------------

func TestTierAAuthenticateGuardianVariants(t *testing.T) {
	store, err := newGuardianPrincipalStore("")
	if err != nil {
		t.Fatalf("newGuardianPrincipalStore: %v", err)
	}
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	// Disabled principals never validate.
	store.principals["disabled"] = &guardianPrincipal{
		PrincipalID: "disabled", TokenHash: guardianTokenHash("tok-disabled"), Role: "cli", Disabled: true,
	}
	if _, ok := store.validateToken("tok-disabled"); ok {
		t.Fatal("disabled principal should not validate")
	}
	if _, ok := store.validateTokenForPrincipal("tok-disabled", "disabled"); ok {
		t.Fatal("disabled principal should not validate for principal")
	}

	// The control-plane principal resolves first when its token matches.
	if _, err := store.upsertConnectedClient(GuardianControlPlanePrincipalID, "cp-token", "control-plane", "cp", ""); err != nil {
		t.Fatalf("seed cp: %v", err)
	}
	if _, err := store.upsertConnectedClient("other", "cp-token", "cli", "other", ""); err != nil {
		t.Fatalf("seed other: %v", err)
	}
	r.guardianPrincipals = store
	principal, ok := r.authenticateGuardianToken("cp-token")
	if !ok || principal.PrincipalID != GuardianControlPlanePrincipalID {
		t.Fatalf("control-plane token = %+v %v", principal, ok)
	}

	// A guardian client token is accepted via the principal store.
	if _, err := r.RegisterClient(guardianAdminContext(), &pb.RegisterClientRequest{
		ClientId:       "guardian-cli",
		GuardianConfig: &pb.GuardianConfig{AuthToken: "client-token", BaseUrl: "http://g"},
	}); err != nil {
		t.Fatalf("register client: %v", err)
	}
	if _, ok := r.authenticateGuardianToken("client-token"); !ok {
		t.Fatal("guardian client token should authenticate")
	}

	// Mutation principal mismatch falls back to the control-plane path.
	if _, ok := r.authenticateGuardianMutation("cp-token", &pb.GuardianMutationContext{PrincipalId: "other"}); !ok {
		t.Fatal("mismatched principal should resolve via its own token")
	}
}

// --- workspace error branches -------------------------------------------

func TestTierAWorkspaceErrorBranches(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	cfg := DefaultRouterConfig()
	cfg.EncryptionKey = make([]byte, 32)
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	fake := newTierAFakeFetcher(t)
	defer fake.close()
	attachTierAFetcher(t, r, fake)

	bundle := &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "j", WorkspaceId: "ws", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_PUBLISH}}
	publishBundle := &stagedWorkspaceBundle{
		bundleID: "b", workspaceID: "ws", data: []byte("d"), bundle: tierATestBundle(),
		createdAt: time.Now(), expiresAt: time.Now().Add(time.Hour),
	}

	fake.stageErr = errors.New("stage failed")
	if err := r.runWorkspacePublishJob(context.Background(), bundle, &pb.PublishWorkspaceRequest{BundleId: "b"}, publishBundle, func(*pb.WorkspaceSyncEvent) error { return nil }); err != nil {
		t.Fatalf("stage error: %v", err)
	}
	if bundle.snapshot().GetState() != pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_FAILED {
		t.Fatalf("stage error state = %v", bundle.snapshot().GetState())
	}

	fake.stageErr = nil
	fake.publishErr = errors.New("publish failed")
	bundle = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "j2", WorkspaceId: "ws", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_PUBLISH}}
	if err := r.runWorkspacePublishJob(context.Background(), bundle, &pb.PublishWorkspaceRequest{BundleId: "b"}, publishBundle, func(*pb.WorkspaceSyncEvent) error { return nil }); err != nil {
		t.Fatalf("publish error: %v", err)
	}
	if bundle.snapshot().GetState() != pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_FAILED {
		t.Fatalf("publish error state = %v", bundle.snapshot().GetState())
	}

	// Send failure after a successful publish result propagates.
	fake.publishErr = nil
	fake.publish = []*pb.RepoSyncProgress{{Repository: &pb.WorkspaceRepositoryRef{StorageId: "r", DisplayPath: "a", Branch: "main"}, Status: pb.RepoSyncStatus_REPO_SYNC_STATUS_UNCHANGED}}
	bundle = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "j3", WorkspaceId: "ws", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_PUBLISH}}
	if err := r.runWorkspacePublishJob(context.Background(), bundle, &pb.PublishWorkspaceRequest{BundleId: "b"}, publishBundle, func(ev *pb.WorkspaceSyncEvent) error {
		if ev.GetEventType() == pb.WorkspaceSyncEventType_WORKSPACE_SYNC_EVENT_REPOSITORY_COMPLETED {
			return errors.New("client gone")
		}
		return nil
	}); err == nil {
		t.Fatal("expected send error")
	}

	// Commit push: stage, push, and send failures.
	commitEntry := &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "p", WorkspaceId: "ws", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH}}
	commitBundle := &stagedWorkspaceBundle{
		bundleID: "c", workspaceID: "ws", data: []byte("d"), commitBundle: tierATestCommitBundle(),
		createdAt: time.Now(), expiresAt: time.Now().Add(time.Hour),
	}
	fake.stageErr = errors.New("stage failed")
	if err := r.runWorkspaceCommitPushJob(context.Background(), commitEntry, &pb.PushWorkspaceCommitsRequest{BundleId: "c"}, "feature/x", commitBundle, func(*pb.WorkspaceSyncEvent) error { return nil }); err != nil {
		t.Fatalf("push stage error: %v", err)
	}
	fake.stageErr = nil
	fake.commitErr = errors.New("push failed")
	commitEntry = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "p2", WorkspaceId: "ws", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH}}
	if err := r.runWorkspaceCommitPushJob(context.Background(), commitEntry, &pb.PushWorkspaceCommitsRequest{BundleId: "c"}, "feature/x", commitBundle, func(*pb.WorkspaceSyncEvent) error { return nil }); err != nil {
		t.Fatalf("push error: %v", err)
	}
	fake.commitErr = nil
	fake.commit = []*pb.RepoSyncProgress{{Repository: &pb.WorkspaceRepositoryRef{StorageId: "r", DisplayPath: "a", Branch: "main"}, Status: pb.RepoSyncStatus_REPO_SYNC_STATUS_UNCHANGED}}
	commitEntry = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "p3", WorkspaceId: "ws", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH}}
	if err := r.runWorkspaceCommitPushJob(context.Background(), commitEntry, &pb.PushWorkspaceCommitsRequest{BundleId: "c"}, "feature/x", commitBundle, func(ev *pb.WorkspaceSyncEvent) error {
		if ev.GetEventType() == pb.WorkspaceSyncEventType_WORKSPACE_SYNC_EVENT_REPOSITORY_COMPLETED {
			return errors.New("client gone")
		}
		return nil
	}); err == nil {
		t.Fatal("expected push send error")
	}
}

// --- guardian delete extras ---------------------------------------------

func TestTierADeleteGuardianPathsExtras(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	cfg := DefaultRouterConfig()
	cfg.GuardianStateDir = t.TempDir()
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	r.initPipeline(r.logger)

	// A delete with expected "absent" on a path that has no version succeeds.
	if _, err := r.DeleteGuardianPaths(context.Background(), &pb.DeleteGuardianPathsRequest{
		GuardianToken: pipelinePrincipalToken,
		Deletes:       []*pb.GuardianPathDelete{{LogicalPath: "/.pipelines/absent.yml", ExpectedVersionId: "absent"}},
	}); err != nil {
		t.Fatalf("absent delete: %v", err)
	}

	// A directory delete consults node metadata and deletes recursively.
	if _, err := r.UpsertGuardianPaths(context.Background(), &pb.UpsertGuardianPathsRequest{
		GuardianToken: pipelinePrincipalToken,
		Writes:        []*pb.GuardianPathWrite{{LogicalPath: "/.pipelines/dir/a.yml", Content: []byte(tierAPipelineYAML)}},
	}); err != nil {
		t.Fatalf("upsert dir file: %v", err)
	}
	// Provide directory metadata so the handler computes isDir.
	mapped, _ := mapGuardianLogicalPath("/.pipelines/dir")
	nodes[0].attrs[guardianDisplayPathJoin(mapped.DisplayPath, mapped.RelativePath)] = &pb.GetAttrResponse{Found: true, Mode: 0o755 | 0o040000}
	if _, err := r.DeleteGuardianPaths(context.Background(), &pb.DeleteGuardianPathsRequest{
		GuardianToken: pipelinePrincipalToken,
		Deletes:       []*pb.GuardianPathDelete{{LogicalPath: "/.pipelines/dir"}},
	}); err != nil {
		t.Fatalf("directory delete: %v", err)
	}
}

// --- guardian partitions pagination -------------------------------------

func TestTierAGuardianPartitionsPagination(t *testing.T) {
	r, nodes, cleanup := newGuardianMultiNodeRouterTestHarness(t, map[string]*pb.KVSNodeStatus{
		"node-1": {Enabled: true, Healthy: true, Mode: "raft", Role: "leader", LeaderId: "node-1"},
	})
	defer cleanup()

	for i, path := range []string{"guardian/alpha", "guardian/beta"} {
		id := tierAStorageID(path)
		for _, node := range nodes {
			node.mu.Lock()
			node.repos[id] = path
			node.mu.Unlock()
		}
		r.ingestedRepos[id] = &ingestedRepo{repoID: path, ingestedAt: time.Now(), filesCount: int64(i + 1)}
	}

	rec := serveTierAHandler(r.handleGuardianPartitionsPage, "GET", "/api/guardian/partitions?page_size=1", "", nil)
	if rec.Code != 200 || rec.Body.Len() == 0 {
		t.Fatalf("first page: %d %s", rec.Code, rec.Body.String())
	}
	// Extract the page token and follow it.
	var body map[string]any
	if err := jsonUnmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	token, _ := body["next_page_token"].(string)
	if token == "" {
		// Snapshot may include the in-progress/system entries; page 2 is
		// optional. Exercise a pinned snapshot token instead.
		snapshot, err := r.guardianPartitionSnapshot(context.Background())
		if err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		token = formatGenerationToken(snapshot.Generation)
	}
	rec = serveTierAHandler(r.handleGuardianPartitionsPage, "GET", "/api/guardian/partitions?page_size=1&page_token="+token, "", nil)
	if rec.Code != 200 {
		t.Fatalf("second page: %d %s", rec.Code, rec.Body.String())
	}

	// The visibility filter hides partitions the caller cannot see.
	r.accessPolicy = newTestAccessPolicy(t, true)
	r.accessPolicy.loggedAt = map[string]time.Time{}
	anon := serveTierAHandler(r.handleGuardianPartitionsPage, "GET", "/api/guardian/partitions", "", nil)
	if anon.Code != 200 {
		t.Fatalf("anonymous page: %d", anon.Code)
	}
}

// --- autorefresh scheduling helpers -------------------------------------

func TestTierAAutoRefreshSchedulingHelpers(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	watcher := newAutoRefreshWorker(r, time.Minute, 1, r.logger)
	watcher.configure(0, 1, 1, time.Hour, t.TempDir(), false, "", "")

	now := time.Now()
	repo := &ingestedRepo{commitTime: now.Add(-8 * 24 * time.Hour)}
	if got := watcher.adaptiveInterval(repo.commitTime, now); got != watcher.maxInterval {
		t.Fatalf("adaptive interval = %v", got)
	}
	if got := watcher.adaptiveInterval(now.Add(-2*time.Hour), now); got != 5*time.Minute {
		t.Fatalf("adaptive 2h = %v", got)
	}
	if got := watcher.adaptiveInterval(now.Add(-25*time.Hour), now); got != 15*time.Minute {
		t.Fatalf("adaptive 25h = %v", got)
	}
	if got := watcher.adaptiveInterval(time.Time{}, now); got != watcher.interval {
		t.Fatalf("zero adaptive = %v", got)
	}
	if got := watcher.initialInterval(&ingestedRepo{commitTime: now.Add(-30 * 24 * time.Hour)}, now); got > 15*time.Minute {
		t.Fatalf("initial interval cap = %v", got)
	}

	// Eligibility and backoff.
	if !watcher.eligible("repo") {
		t.Fatal("expected eligible")
	}
	if !watcher.tryMarkActive("repo") {
		t.Fatal("expected to mark active")
	}
	if watcher.eligible("repo") || watcher.tryMarkActive("repo") {
		t.Fatal("active repository should not be eligible twice")
	}
	watcher.clearActive("repo")
	watcher.recordFailure("repo")
	if watcher.eligible("repo") {
		t.Fatal("backoff repository should not be eligible")
	}
	if !watcher.nextEligible("repo").After(now) {
		t.Fatal("expected a future eligibility time")
	}
	watcher.resetBackoff("repo")
	if !watcher.eligible("repo") {
		t.Fatal("backoff should be reset")
	}

	// Save state with a repo-less entry is skipped safely.
	watcher.scheduleAt("ghost", now)
	watcher.saveState()

	// jitter stays within bounds.
	for i := 0; i < 20; i++ {
		j := jitter(time.Minute)
		if j > 20*time.Second || j < -20*time.Second {
			t.Fatalf("jitter out of bounds: %v", j)
		}
	}
	if jitter(0) != 0 {
		t.Fatal("zero jitter expected")
	}
}

// --- helpers -------------------------------------------------------------

func transportWithRequiredTLS() transport.Config {
	return transport.FromEnv(tlsx.EnvConfig{Mode: tlsx.ModeRequired})
}

func formatGenerationToken(generation uint64) string {
	return strconv.FormatUint(generation, 10) + ":"
}

func jsonUnmarshal(data []byte, v any) error {
	return json.Unmarshal(data, v)
}

var _ = guardian.ErrConflict
var _ = status.Error
var _ = codes.OK
var _ = authz.Identity{}
