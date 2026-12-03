package router

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/nativeproto"
	"github.com/radryc/monofs/internal/router/pipeline"
	"github.com/radryc/monofs/internal/sharding"
)

// --- native gateway dispatch --------------------------------------------

func newTierANativeGateway(t *testing.T) (*NativeGateway, *tierAFakeNode, *nativeGatewaySession, func()) {
	t.Helper()
	nodes := startTierANodes(t, "node-a")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	gw := NewNativeGateway(r, slog.New(slog.DiscardHandler))
	gw.SetAuthToken("token")

	session := gw.newSession(1)
	if err := gw.populateMountSession(session, nativeproto.EncodeMountResponse(nativeproto.MountResponse{
		RootObjectID: pathObjectID(""),
	})); err != nil {
		t.Fatalf("populate mount session: %v", err)
	}
	return gw, nodes[0], session, cleanup
}

func TestTierANativeGatewayDispatch(t *testing.T) {
	gw, node, session, cleanup := newTierANativeGateway(t)
	defer cleanup()

	ctx := context.Background()

	// Hello: invalid body, version mismatch, valid.
	if _, status, _, _ := gw.dispatchFrame(ctx, nil, nativeproto.Header{Opcode: nativeproto.OpcodeHello}, []byte("bad")); status != nativeproto.StatusInvalidRequest {
		t.Fatalf("hello invalid status = %d", status)
	}
	if _, status, _, _ := gw.dispatchFrame(ctx, nil, nativeproto.Header{Opcode: nativeproto.OpcodeHello}, nativeproto.EncodeHelloRequest(nativeproto.HelloRequest{MinVersion: 2, MaxVersion: 3})); status != nativeproto.StatusUnsupported {
		t.Fatalf("hello version status = %d", status)
	}
	if _, status, _, _ := gw.dispatchFrame(ctx, nil, nativeproto.Header{Opcode: nativeproto.OpcodeHello}, nativeproto.EncodeHelloRequest(nativeproto.HelloRequest{MinVersion: 1, MaxVersion: 1})); status != nativeproto.StatusOK {
		t.Fatalf("hello status = %d", status)
	}

	// Mount: invalid body, wrong token, valid.
	if _, status, _, _ := gw.dispatchFrame(ctx, nil, nativeproto.Header{Opcode: nativeproto.OpcodeMount}, []byte("bad")); status != nativeproto.StatusInvalidRequest {
		t.Fatalf("mount invalid status = %d", status)
	}
	if _, status, _, _ := gw.dispatchFrame(ctx, nil, nativeproto.Header{Opcode: nativeproto.OpcodeMount}, nativeproto.EncodeMountRequest(nativeproto.MountRequest{AuthToken: "wrong"})); status != nativeproto.StatusAuth {
		t.Fatalf("mount auth status = %d", status)
	}
	if _, status, sessionID, _ := gw.dispatchFrame(ctx, nil, nativeproto.Header{Opcode: nativeproto.OpcodeMount}, nativeproto.EncodeMountRequest(nativeproto.MountRequest{AuthToken: "token"})); status != nativeproto.StatusOK || sessionID == 0 {
		t.Fatalf("mount status=%d session=%d", status, sessionID)
	}
	// Mount with no healthy nodes fails.
	emptyGW := NewNativeGateway(NewRouter(DefaultRouterConfig(), nil), slog.New(slog.DiscardHandler))
	if _, status, _, _ := emptyGW.dispatchFrame(ctx, nil, nativeproto.Header{Opcode: nativeproto.OpcodeMount}, nativeproto.EncodeMountRequest(nativeproto.MountRequest{})); status == nativeproto.StatusOK {
		t.Fatal("expected mount failure without nodes")
	}

	// Unmount and ping.
	if _, status, _, _ := gw.dispatchFrame(ctx, session, nativeproto.Header{Opcode: nativeproto.OpcodeUnmount}, nil); status != nativeproto.StatusOK {
		t.Fatalf("unmount status = %d", status)
	}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, nativeproto.Header{Opcode: nativeproto.OpcodePing}, nil); status != nativeproto.StatusOK {
		t.Fatalf("ping status = %d", status)
	}

	// Unknown opcode.
	if _, status, _, _ := gw.dispatchFrame(ctx, session, nativeproto.Header{Opcode: 0xffff}, nil); status != nativeproto.StatusUnsupported {
		t.Fatalf("unknown opcode status = %d", status)
	}

	// Lookup: stale session, invalid body, bad name, unknown parent, found and
	// not-found.
	hdr := nativeproto.Header{Opcode: nativeproto.OpcodeLookup, SessionID: 99}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, hdr, nil); status != nativeproto.StatusStaleNamespace {
		t.Fatalf("lookup stale status = %d", status)
	}
	hdr.SessionID = session.id
	if _, status, _, _ := gw.dispatchFrame(ctx, session, hdr, []byte("bad")); status != nativeproto.StatusInvalidRequest {
		t.Fatalf("lookup invalid status = %d", status)
	}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, hdr, nativeproto.EncodeLookupRequest(nativeproto.LookupRequest{Name: "a/b"})); status != nativeproto.StatusInvalidRequest {
		t.Fatalf("lookup name status = %d", status)
	}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, hdr, nativeproto.EncodeLookupRequest(nativeproto.LookupRequest{Name: "x"})); status != nativeproto.StatusStaleNamespace {
		t.Fatalf("lookup parent status = %d", status)
	}
	node.lookup["github.com"] = &pb.LookupResponse{Found: true, Ino: 10, Mode: 0o755}
	rootID := pathObjectID("")
	if _, status, _, _ := gw.dispatchFrame(ctx, session, hdr, nativeproto.EncodeLookupRequest(nativeproto.LookupRequest{ParentObjectID: rootID, Name: "github.com"})); status != nativeproto.StatusOK {
		t.Fatalf("lookup status = %d", status)
	}
	node.lookup = map[string]*pb.LookupResponse{}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, hdr, nativeproto.EncodeLookupRequest(nativeproto.LookupRequest{ParentObjectID: rootID, Name: "missing"})); status != nativeproto.StatusOK {
		t.Fatalf("lookup not-found status = %d", status)
	}

	// GetAttr: stale, invalid body, unknown object, found.
	hdr = nativeproto.Header{Opcode: nativeproto.OpcodeGetAttr, SessionID: session.id}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, nativeproto.Header{Opcode: nativeproto.OpcodeGetAttr, SessionID: 7}, nil); status != nativeproto.StatusStaleNamespace {
		t.Fatalf("getattr stale status = %d", status)
	}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, hdr, []byte("bad")); status != nativeproto.StatusInvalidRequest {
		t.Fatalf("getattr invalid status = %d", status)
	}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, hdr, nativeproto.EncodeGetAttrRequest(nativeproto.GetAttrRequest{ObjectID: pathObjectID("ghost")})); status != nativeproto.StatusStaleNamespace {
		t.Fatalf("getattr object status = %d", status)
	}
	filePath := "github.com/acme/repo/file.txt"
	node.attrs[filePath] = &pb.GetAttrResponse{Found: true, Ino: 11, Mode: 0o644, Size: 5}
	fileID := session.bindPath(filePath)
	if _, status, _, _ := gw.dispatchFrame(ctx, session, hdr, nativeproto.EncodeGetAttrRequest(nativeproto.GetAttrRequest{ObjectID: fileID})); status != nativeproto.StatusOK {
		t.Fatalf("getattr status = %d", status)
	}

	// ReadDir: stale, invalid, unknown object, success and cookie paging.
	dirPath := "/dir"
	dirID := session.bindPath(dirPath)
	node.dirEntries[dirPath] = []*pb.DirEntry{{Name: "a", Ino: 1}, {Name: "b", Ino: 2}}
	hdr = nativeproto.Header{Opcode: nativeproto.OpcodeReadDir, SessionID: session.id}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, nativeproto.Header{Opcode: nativeproto.OpcodeReadDir, SessionID: 3}, nil); status != nativeproto.StatusStaleNamespace {
		t.Fatalf("readdir stale status = %d", status)
	}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, hdr, []byte("bad")); status != nativeproto.StatusInvalidRequest {
		t.Fatalf("readdir invalid status = %d", status)
	}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, hdr, nativeproto.EncodeReadDirRequest(nativeproto.ReadDirRequest{DirObjectID: pathObjectID("ghost")})); status != nativeproto.StatusStaleNamespace {
		t.Fatalf("readdir object status = %d", status)
	}
	body, status, _, _ := gw.dispatchFrame(ctx, session, hdr, nativeproto.EncodeReadDirRequest(nativeproto.ReadDirRequest{DirObjectID: dirID, MaxEntries: 1}))
	if status != nativeproto.StatusOK {
		t.Fatalf("readdir status = %d", status)
	}
	if resp, err := nativeproto.DecodeReadDirResponse(body); err != nil || len(resp.Entries) != 1 || resp.EOF {
		t.Fatalf("readdir resp = %+v err=%v", resp, err)
	}
	// Cookie beyond the end returns EOF.
	body, _, _, _ = gw.dispatchFrame(ctx, session, hdr, nativeproto.EncodeReadDirRequest(nativeproto.ReadDirRequest{DirObjectID: dirID, Cookie: 99}))
	if resp, err := nativeproto.DecodeReadDirResponse(body); err != nil || !resp.EOF {
		t.Fatalf("readdir eof resp = %+v err=%v", resp, err)
	}

	// StatFS: stale and success.
	if _, status, _, _ := gw.dispatchFrame(ctx, session, nativeproto.Header{Opcode: nativeproto.OpcodeStatFS, SessionID: 3}, nil); status != nativeproto.StatusStaleNamespace {
		t.Fatalf("statfs stale status = %d", status)
	}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, nativeproto.Header{Opcode: nativeproto.OpcodeStatFS, SessionID: session.id}, nil); status != nativeproto.StatusOK {
		t.Fatalf("statfs status = %d", status)
	}

	// OpenRead: stale, invalid, unknown object, not found, directory, success.
	hdr = nativeproto.Header{Opcode: nativeproto.OpcodeOpenRead, SessionID: session.id}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, nativeproto.Header{Opcode: nativeproto.OpcodeOpenRead, SessionID: 3}, nil); status != nativeproto.StatusStaleNamespace {
		t.Fatalf("open stale status = %d", status)
	}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, hdr, []byte("bad")); status != nativeproto.StatusInvalidRequest {
		t.Fatalf("open invalid status = %d", status)
	}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, hdr, nativeproto.EncodeOpenReadRequest(nativeproto.OpenReadRequest{ObjectID: pathObjectID("ghost")})); status != nativeproto.StatusStaleNamespace {
		t.Fatalf("open object status = %d", status)
	}
	node.attrs["missing"] = &pb.GetAttrResponse{Found: false}
	missingID := session.bindPath("missing")
	if _, status, _, _ := gw.dispatchFrame(ctx, session, hdr, nativeproto.EncodeOpenReadRequest(nativeproto.OpenReadRequest{ObjectID: missingID})); status != nativeproto.StatusNotFound {
		t.Fatalf("open not-found status = %d", status)
	}
	dirAttrID := session.bindPath("somedir")
	node.attrs["somedir"] = &pb.GetAttrResponse{Found: true, Mode: 0o755 | 0o040000}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, hdr, nativeproto.EncodeOpenReadRequest(nativeproto.OpenReadRequest{ObjectID: dirAttrID})); status != nativeproto.StatusIsDir {
		t.Fatalf("open dir status = %d", status)
	}
	body, status, _, _ = gw.dispatchFrame(ctx, session, hdr, nativeproto.EncodeOpenReadRequest(nativeproto.OpenReadRequest{ObjectID: fileID}))
	if status != nativeproto.StatusOK {
		t.Fatalf("open status = %d", status)
	}
	openResp, err := nativeproto.DecodeOpenReadResponse(body)
	if err != nil || openResp.HandleID == 0 {
		t.Fatalf("open resp = %+v err=%v", openResp, err)
	}

	// Read: stale, invalid, unknown handle, success.
	node.readContent[filePath] = []byte("hello")
	hdr = nativeproto.Header{Opcode: nativeproto.OpcodeRead, SessionID: session.id}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, nativeproto.Header{Opcode: nativeproto.OpcodeRead, SessionID: 3}, nil); status != nativeproto.StatusStaleNamespace {
		t.Fatalf("read stale status = %d", status)
	}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, hdr, []byte("bad")); status != nativeproto.StatusInvalidRequest {
		t.Fatalf("read invalid status = %d", status)
	}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, hdr, nativeproto.EncodeReadRequest(nativeproto.ReadRequest{HandleID: 999})); status != nativeproto.StatusStaleNamespace {
		t.Fatalf("read handle status = %d", status)
	}
	body, status, _, _ = gw.dispatchFrame(ctx, session, hdr, nativeproto.EncodeReadRequest(nativeproto.ReadRequest{HandleID: openResp.HandleID, Length: 5}))
	if status != nativeproto.StatusOK {
		t.Fatalf("read status = %d", status)
	}
	if resp, err := nativeproto.DecodeReadResponse(body); err != nil || string(resp.Data) != "hello" {
		t.Fatalf("read resp = %+v err=%v", resp, err)
	}

	// Close: stale, invalid, success.
	if _, status, _, _ := gw.dispatchFrame(ctx, session, nativeproto.Header{Opcode: nativeproto.OpcodeClose, SessionID: 3}, nil); status != nativeproto.StatusStaleNamespace {
		t.Fatalf("close stale status = %d", status)
	}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, nativeproto.Header{Opcode: nativeproto.OpcodeClose, SessionID: session.id}, []byte("bad")); status != nativeproto.StatusInvalidRequest {
		t.Fatalf("close invalid status = %d", status)
	}
	if _, status, _, _ := gw.dispatchFrame(ctx, session, nativeproto.Header{Opcode: nativeproto.OpcodeClose, SessionID: session.id}, nativeproto.EncodeCloseRequest(nativeproto.CloseRequest{HandleID: openResp.HandleID})); status != nativeproto.StatusOK {
		t.Fatalf("close status = %d", status)
	}

	// populateMountSession rejects invalid bodies.
	if err := gw.populateMountSession(gw.newSession(2), []byte("bad")); err == nil {
		t.Fatal("expected mount response decode error")
	}
}

// --- guardian inject helpers --------------------------------------------

func TestTierAGuardianInjectHelpers(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	now := time.Now()
	nodes := []guardianNodeTarget{
		{id: "a", address: "addr-a", healthy: true, kvsStatus: &pb.KVSNodeStatus{Enabled: true, Healthy: true, Role: "follower", LeaderId: "b"}},
		{id: "b", address: "addr-b", healthy: true, kvsStatus: &pb.KVSNodeStatus{Enabled: true, Healthy: true, Role: "leader", LeaderId: "b"}},
		{id: "c", address: "addr-c", healthy: false},
		{id: "d", address: "addr-d", healthy: true, failedUntil: now.Add(time.Hour)},
	}
	if leader, ok := pickGuardianKVSLeader(nodes); !ok || leader.id != "b" {
		t.Fatalf("leader = %+v ok=%v", leader, ok)
	}
	if _, ok := pickGuardianKVSLeader([]guardianNodeTarget{{id: "x", healthy: true}}); ok {
		t.Fatal("expected no KVS leader")
	}
	// Follower with leader id is used when no node is the leader itself.
	if leader, ok := pickGuardianKVSLeader([]guardianNodeTarget{
		{id: "a", healthy: true, kvsStatus: &pb.KVSNodeStatus{Enabled: true, Healthy: true, Role: "follower", LeaderId: "b"}},
		{id: "b", healthy: true},
	}); !ok || leader.id != "b" {
		t.Fatalf("follower leader fallback = %+v ok=%v", leader, ok)
	}

	// KVS paths prefer the leader; without known KVS status any available node.
	if targets := r.guardianMutationTargets(nodes, "guardian-system"); len(targets) != 1 || targets[0].id != "b" {
		t.Fatalf("kvs targets = %+v", targets)
	}
	noStatus := []guardianNodeTarget{{id: "z", address: "z", healthy: true}, {id: "y", address: "y", healthy: true}}
	if targets := r.guardianMutationTargets(noStatus, "guardian-system"); len(targets) != 1 || targets[0].id != "y" {
		t.Fatalf("kvs fallback targets = %+v", targets)
	}
	if targets := r.guardianMutationTargets(nil, "guardian-system"); targets != nil {
		t.Fatalf("empty nodes = %+v", targets)
	}

	// Non-KVS replication uses HRW and honours the replication factor.
	r.config.GuardianReplicationFactor = 1
	if targets := r.guardianMutationTargets(nodes[:2], "guardian/genomics"); len(targets) != 1 {
		t.Fatalf("hrw targets = %+v", targets)
	}
	r.config.GuardianReplicationFactor = 0
	if targets := r.guardianMutationTargets(nodes[:2], "guardian/genomics"); len(targets) != 2 {
		t.Fatalf("all-healthy targets = %+v", targets)
	}
	if targets := r.guardianMutationTargets([]guardianNodeTarget{{id: "down", healthy: false}}, "guardian/genomics"); len(targets) != 0 {
		t.Fatalf("unhealthy targets = %+v", targets)
	}

	// guardianKVSMutationTarget requires exactly one target.
	if _, ok := r.guardianKVSMutationTarget("github.com/a/b"); ok {
		t.Fatal("non-kvs display path should have no target")
	}

	// Failure cooldown helpers.
	r.mu.Lock()
	r.nodes["n1"] = &nodeState{info: &pb.NodeInfo{NodeId: "n1", Healthy: true}}
	r.mu.Unlock()
	r.markGuardianNodeUnhealthy("n1", "test")
	r.mu.RLock()
	failed := r.nodes["n1"].guardianFailedUntil
	r.mu.RUnlock()
	if failed.IsZero() {
		t.Fatal("expected a guardian failure cooldown")
	}
	r.clearGuardianNodeFailure("n1")
	r.mu.RLock()
	cleared := r.nodes["n1"].guardianFailedUntil.IsZero()
	r.mu.RUnlock()
	if !cleared {
		t.Fatal("expected cooldown to be cleared")
	}
	r.markGuardianNodeUnhealthy("", "ignored")
	r.clearGuardianNodeFailure("")
}

// --- guardian principals -------------------------------------------------

func TestTierAGuardianPrincipalMisc(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	if err := r.SeedGuardianPrincipal("guardian-cli", "seed-token", "cli", "CLI", "http://cli"); err != nil {
		t.Fatalf("SeedGuardianPrincipal: %v", err)
	}
	if principal, ok := r.guardianPrincipals.validateTokenForPrincipal("seed-token", "guardian-cli"); !ok || principal.Role != "cli" {
		t.Fatalf("seeded principal = %+v ok=%v", principal, ok)
	}
	if _, ok := r.guardianPrincipals.validateTokenForPrincipal("seed-token", "other"); ok {
		t.Fatal("wrong principal should not validate")
	}
	if _, ok := r.guardianPrincipals.validateTokenForPrincipal("", ""); ok {
		t.Fatal("empty token/principal should not validate")
	}
	if _, ok := r.guardianPrincipals.validateToken(""); ok {
		t.Fatal("empty token should not validate")
	}

	// Re-registering an identical principal returns the existing entry.
	if err := r.SeedGuardianPrincipal("guardian-cli", "seed-token", "cli", "CLI", "http://cli"); err != nil {
		t.Fatalf("idempotent seed: %v", err)
	}

	roleCases := map[string]string{
		"guardian-pusher-a": "pusher",
		"guardian-cli":      "cli",
		"guardian-system":   "control-plane",
	}
	for id, want := range roleCases {
		if got := inferGuardianPrincipalRole(id); got != want {
			t.Errorf("inferGuardianPrincipalRole(%q) = %q, want %q", id, got, want)
		}
	}

	// A router without a principal store reports an error.
	broken := &Router{}
	if err := broken.SeedGuardianPrincipal("x", "y", "", "", ""); err == nil {
		t.Fatal("expected missing store error")
	}
}

// --- pipeline run projection --------------------------------------------

func TestTierAPipelineRunToData(t *testing.T) {
	start := time.Now()
	finish := start.Add(1500 * time.Millisecond)
	run := &pipeline.PipelineRun{
		RunID:        "run-1",
		PipelineName: "ci",
		State:        pipeline.RunSucceeded,
		Trigger:      pipeline.TriggerManual,
		CommitSHA:    "abc",
		Branch:       "main",
		Tag:          "v1",
		PRNumber:     7,
		CreatedAt:    start,
		StartedAt:    &start,
		FinishedAt:   &finish,
		Affected:     []string{"repo-a"},
		Jobs: map[string]*pipeline.JobStatus{
			"build": {
				JobName:    "build",
				State:      pipeline.JobSucceeded,
				Needs:      []string{"detect"},
				WorkerID:   "w1",
				Retries:    1,
				MaxRetries: 2,
				ExitCode:   0,
				StartedAt:  &start,
				FinishedAt: &finish,
			},
		},
	}
	data := pipelineRunToData(run)
	if data.RunID != "run-1" || data.StartedAt == "" || data.FinishedAt == "" {
		t.Fatalf("run data = %+v", data)
	}
	if len(data.Jobs) != 1 || data.Jobs[0].DurationMs != 1500 {
		t.Fatalf("job data = %+v", data.Jobs)
	}

	// Runs without start/finish timestamps and with an error job.
	partial := pipelineRunToData(&pipeline.PipelineRun{
		RunID: "run-2",
		Jobs: map[string]*pipeline.JobStatus{
			"test": {JobName: "test", State: pipeline.JobFailed, Error: "boom", ExitCode: 1},
		},
	})
	if partial.StartedAt != "" || len(partial.Jobs) != 1 || partial.Jobs[0].Error != "boom" {
		t.Fatalf("partial run data = %+v", partial)
	}
}

// --- delete helper error branches ---------------------------------------

func TestTierADeleteGuardianHandlersInvalidPath(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	cfg := DefaultRouterConfig()
	cfg.GuardianStateDir = t.TempDir()
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	r.initPipeline(r.logger)

	if _, err := r.RegisterClient(guardianAdminContext(), &pb.RegisterClientRequest{
		ClientId:       "guardian-cli",
		GuardianConfig: &pb.GuardianConfig{BaseUrl: "http://guardian", AuthToken: "secret"},
	}); err != nil {
		t.Fatalf("register guardian: %v", err)
	}

	guardianID := tierAStorageID("guardian/genomics")
	// An empty partition name cannot be converted back to a logical path.
	r.ingestedRepos[guardianID] = &ingestedRepo{repoID: "guardian/"}
	if _, err := r.DeleteGuardianFile(context.Background(), &pb.DeleteGuardianFileRequest{
		StorageId: guardianID, FilePath: "evil", Token: "secret",
	}); err == nil {
		t.Fatal("expected invalid file path error")
	}
	if _, err := r.DeleteGuardianDirectory(context.Background(), &pb.DeleteGuardianDirectoryRequest{
		StorageId: guardianID, DirPath: "evil", Token: "secret",
	}); err == nil {
		t.Fatal("expected invalid directory path error")
	}
}

// --- auto-push scan ------------------------------------------------------

func TestTierAAutoPushScan(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	pusher := &tierAFakePusher{results: []*pb.RepoSyncProgress{{Status: pb.RepoSyncStatus_REPO_SYNC_STATUS_PUBLISHED}}}
	worker := newAutoPushWorker(r, time.Minute, 2, r.logger)
	worker.pusher = pusher

	r.workspaceSyncJobs["job"] = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{
		JobId: "job", WorkspaceId: "ws", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH,
		State: pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_QUEUED, BundleId: "bundle",
	}}
	r.workspaceBundles["bundle"] = &stagedWorkspaceBundle{
		bundleID: "bundle", workspaceID: "ws", data: []byte("data"),
		commitBundle: tierATestCommitBundle(), createdAt: time.Now(), expiresAt: time.Now().Add(time.Hour),
	}
	worker.scan()
	if pusher.pushes != 1 {
		t.Fatalf("pushes = %d, want 1", pusher.pushes)
	}

	// Queued jobs for other actions are ignored.
	r.workspaceSyncJobs["other"] = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{
		JobId: "other", WorkspaceId: "ws2", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_REFRESH,
		State: pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_QUEUED,
	}}
	for _, candidate := range worker.getCandidates() {
		if candidate == "ws2" {
			t.Fatal("refresh jobs must not be auto-pushed")
		}
	}
}

// --- workspace sync store persistence -----------------------------------

func TestTierAWorkspaceSyncJobStore(t *testing.T) {
	cfg := DefaultRouterConfig()
	cfg.WorkspaceStateDir = t.TempDir()
	r := NewRouter(cfg, nil)
	if r.workspaceJobStore == nil {
		t.Fatal("expected a persistent workspace job store")
	}
	defer r.Close()

	entry := &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{
		JobId: "job", WorkspaceId: "ws", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_REFRESH,
		State: pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_QUEUED, CreatedAtUnix: time.Now().Unix(),
	}}
	if err := r.storeWorkspaceSyncJob(entry); err != nil {
		t.Fatalf("storeWorkspaceSyncJob: %v", err)
	}
	if err := r.updateWorkspaceSyncJob(entry, func(job *pb.WorkspaceSyncJob) {
		job.State = pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_RUNNING
	}); err != nil {
		t.Fatalf("updateWorkspaceSyncJob: %v", err)
	}
	if err := r.updateWorkspaceSyncRepository(entry, &pb.WorkspaceSyncRepositoryResult{StorageId: "s1", DisplayPath: "p"}); err != nil {
		t.Fatalf("updateWorkspaceSyncRepository: %v", err)
	}
	// Updating the same repository replaces rather than appends.
	if err := r.updateWorkspaceSyncRepository(entry, &pb.WorkspaceSyncRepositoryResult{StorageId: "s1", Status: pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_REFRESHED}); err != nil {
		t.Fatalf("update repository again: %v", err)
	}
	if len(entry.snapshot().GetRepositories()) != 1 {
		t.Fatalf("repositories = %+v", entry.snapshot().GetRepositories())
	}

	// Cancel persists the cancellation.
	ctx, cancel := context.WithCancel(context.Background())
	entry.cancel = cancel
	if resp, err := r.CancelWorkspaceSyncJob(context.Background(), &pb.CancelWorkspaceSyncJobRequest{JobId: "job"}); err != nil || !resp.GetSuccess() {
		t.Fatalf("cancel: %+v %v", resp, err)
	}
	select {
	case <-ctx.Done():
	default:
		t.Fatal("expected cancel func invocation")
	}

	// List filters by action/state and applies a limit.
	r.workspaceSyncJobs["done"] = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{
		JobId: "done", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH,
		State: pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_SUCCEEDED, CreatedAtUnix: time.Now().Unix() + 10,
	}}
	jobs := r.listWorkspaceSyncJobs(&pb.ListWorkspaceSyncJobsRequest{
		Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH,
		State:  pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_SUCCEEDED,
	})
	if len(jobs) != 1 || jobs[0].GetJobId() != "done" {
		t.Fatalf("filtered jobs = %+v", jobs)
	}
	if jobs := r.listWorkspaceSyncJobs(&pb.ListWorkspaceSyncJobsRequest{Limit: 1}); len(jobs) != 1 {
		t.Fatalf("limited jobs = %+v", jobs)
	}

	// A closed store makes persistence fail and rolls the journal back.
	r.workspaceJobStore.Close()
	if err := r.updateWorkspaceSyncJob(entry, func(job *pb.WorkspaceSyncJob) {
		job.State = pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_FAILED
	}); err == nil {
		t.Fatal("expected persistence failure after store close")
	}
	if entry.snapshot().GetState() == pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_FAILED {
		t.Fatal("failed update should be rolled back")
	}
	if resp, err := r.CancelWorkspaceSyncJob(context.Background(), &pb.CancelWorkspaceSyncJobRequest{JobId: "job"}); err != nil || resp.GetSuccess() {
		t.Fatalf("cancel with closed store: %+v %v", resp, err)
	}
}

// --- query ledger ranking ------------------------------------------------

func TestTierALedgerRoutingHelpers(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	if _, err := r.ledgerNodeClients(context.Background(), ""); err == nil {
		t.Fatal("expected empty workspace error")
	}
	clients, err := r.ledgerNodeClients(context.Background(), "ws")
	if err != nil || len(clients) != 2 {
		t.Fatalf("clients = %d err=%v", len(clients), err)
	}
	client, err := r.ledgerNodeClient(context.Background(), "ws")
	if err != nil || client == nil {
		t.Fatalf("client = %v err=%v", client, err)
	}

	r.mu.Lock()
	for _, state := range r.nodes {
		state.status = NodeSyncing
	}
	r.mu.Unlock()
	if _, err := r.ledgerNodeClients(context.Background(), "ws"); err == nil {
		t.Fatal("expected no healthy nodes error")
	}
}

// --- native statfs -------------------------------------------------------

func TestTierANativeStatFS(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	nodes[0].info = &pb.NodeInfoResponse{NodeId: "node-a", TotalFiles: 4, DiskUsedBytes: 4096, DiskTotalBytes: 8192, DiskFreeBytes: 4096}
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	stat, err := r.NativeStatFS(context.Background())
	if err != nil || stat.Blocks == 0 {
		t.Fatalf("NativeStatFS: %+v %v", stat, err)
	}

	empty := NewRouter(DefaultRouterConfig(), nil)
	defer empty.Close()
	if _, err := empty.NativeStatFS(context.Background()); err == nil {
		t.Fatal("expected no active nodes error")
	}
}

// --- aggregate comparison helpers ---------------------------------------

func TestTierAAggregateComparisons(t *testing.T) {
	if got := addJSONNumbers(json.Number("1.5"), json.Number("2.25")); got.String() != "3.75" {
		t.Errorf("addJSONNumbers = %s", got)
	}
	if compareJSONNumbers(json.Number("1"), json.Number("2")) >= 0 {
		t.Error("expected 1 < 2")
	}
	if compareJSONNumbers(json.Number("3"), json.Number("3")) != 0 {
		t.Error("expected equality")
	}
	if got := formatFloat(3.5); got != "3.5" {
		t.Errorf("formatFloat = %q", got)
	}
	if got := formatFloat(4); got != "4" {
		t.Errorf("formatFloat = %q", got)
	}
}

var _ = sharding.Node{}
var _ = errors.New
