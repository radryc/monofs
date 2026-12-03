package router

import (
	"context"
	"errors"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/router/guardian"
	"github.com/radryc/monofs/internal/transport"
	"github.com/radryc/tlsx"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// --- guardian coordinator lease with an API endpoint ---------------------

func TestTierAGuardianLeaseWithAPIServer(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "127.0.0.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "1")

	// Required lease with an unreachable API server: the elector either fails
	// to construct or stops immediately, both fail closed.
	cfg := DefaultRouterConfig()
	cfg.GuardianCoordinatorLease = "required"
	r := NewRouter(cfg, nil)
	time.Sleep(30 * time.Millisecond)
	err := r.requireGuardianCoordinator()
	if err == nil {
		t.Fatal("required lease should not grant leadership")
	}
	r.stopGuardianCoordinatorLease()
	_ = r.Close()

	// Auto mode with the same endpoint falls back without failing closed.
	cfg = DefaultRouterConfig()
	cfg.GuardianCoordinatorLease = "auto"
	cfg.GuardianCoordinatorLeaseNS = "ns"
	r2 := NewRouter(cfg, nil)
	time.Sleep(30 * time.Millisecond)
	_ = r2.requireGuardianCoordinator()
	r2.stopGuardianCoordinatorLease()
	_ = r2.Close()
}

// --- guardian token fallback via guardian clients -----------------------

func TestTierAAuthenticateGuardianClientFallback(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	r.guardianPrincipals = nil

	r.guardianClients["g1"] = &guardianClientState{
		clientID:  "g1",
		authToken: "tok",
		baseURL:   "http://guardian",
	}

	principal, ok := r.authenticateGuardianToken("tok")
	if !ok || principal.PrincipalID != "g1" || principal.Role == "" || principal.DisplayName != "g1" || principal.BaseURL != "http://guardian" {
		t.Fatalf("fallback principal = %+v ok=%v", principal, ok)
	}
	if _, ok := r.authenticateGuardianToken("other"); ok {
		t.Fatal("unknown token should not authenticate")
	}

	// Mutation with a matching requested principal uses the client entry.
	principal, ok = r.authenticateGuardianMutation("tok", &pb.GuardianMutationContext{PrincipalId: "g1"})
	if !ok || principal.PrincipalID != "g1" {
		t.Fatalf("mutation principal = %+v ok=%v", principal, ok)
	}
	// A mismatched requested principal cannot be asserted without the seeded
	// control-plane principal.
	if _, ok := r.authenticateGuardianMutation("tok", &pb.GuardianMutationContext{PrincipalId: "other"}); ok {
		t.Fatal("mismatched principal should be rejected")
	}
}

// --- guardian read repair -------------------------------------------------

func TestTierAReadGuardianPathTombstonesMissingContent(t *testing.T) {
	r, _, node, cleanup := newGuardianRouterTestHarness(t)
	defer cleanup()

	oldGrace := guardianContentMissingGrace
	guardianContentMissingGrace = 30 * time.Minute
	defer func() { guardianContentMissingGrace = oldGrace }()

	logical := "/partitions/genomics/intents/old.yaml"
	// A version that references content no node has.
	if _, err := r.guardianVersions.Commit(guardian.Commit{
		LogicalPath:       logical,
		DisplayPath:       "guardian/genomics",
		StorageID:         tierAStorageID("guardian/genomics"),
		ExpectedVersionID: "absent",
		PrincipalID:       "test",
		CommittedAt:       time.Now().Add(-time.Hour).Unix(),
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	node.mu.Lock()
	delete(node.files, guardianDisplayPathJoin("guardian/genomics", "intents/old.yaml"))
	node.mu.Unlock()

	resp, err := r.ReadGuardianPath(context.Background(), &pb.ReadGuardianPathRequest{
		GuardianToken: "secret-token",
		LogicalPath:   logical,
	})
	if err != nil {
		t.Fatalf("ReadGuardianPath: %v", err)
	}
	if resp.GetFound() {
		t.Fatal("expected the unreadable old version to be retired")
	}
	// The version is tombstoned now.
	current, exists := r.guardianVersions.CurrentVersion(logical)
	if !exists || current == nil || !current.Tombstone {
		t.Fatalf("current version = %+v exists=%v", current, exists)
	}

	// A recent unreadable version is reported as transient instead.
	recent := "/partitions/genomics/intents/recent.yaml"
	if _, err := r.guardianVersions.Commit(guardian.Commit{
		LogicalPath:       recent,
		DisplayPath:       "guardian/genomics",
		StorageID:         tierAStorageID("guardian/genomics"),
		ExpectedVersionID: "absent",
		PrincipalID:       "test",
		CommittedAt:       time.Now().Unix(),
	}); err != nil {
		t.Fatalf("commit recent: %v", err)
	}
	if _, err := r.ReadGuardianPath(context.Background(), &pb.ReadGuardianPathRequest{
		GuardianToken: "secret-token",
		LogicalPath:   recent,
	}); status.Code(err) != codes.Unavailable {
		t.Fatalf("recent read = %v", err)
	}

	// Content that mismatches the recorded hash is served from the replica.
	mismatch := "/partitions/genomics/intents/mismatch.yaml"
	if _, err := r.guardianVersions.Commit(guardian.Commit{
		LogicalPath:       mismatch,
		DisplayPath:       "guardian/genomics",
		StorageID:         tierAStorageID("guardian/genomics"),
		Content:           []byte("real content"),
		ExpectedVersionID: "absent",
		PrincipalID:       "test",
		CommittedAt:       time.Now().Unix(),
	}); err != nil {
		t.Fatalf("commit mismatch: %v", err)
	}
	node.mu.Lock()
	node.files[guardianDisplayPathJoin("guardian/genomics", "intents/mismatch.yaml")] = []byte("stale content")
	node.mu.Unlock()
	resp, err = r.ReadGuardianPath(context.Background(), &pb.ReadGuardianPathRequest{
		GuardianToken: "secret-token",
		LogicalPath:   mismatch,
	})
	if err != nil || !resp.GetFound() || string(resp.GetContent()) != "stale content" {
		t.Fatalf("mismatch read = %+v %v", resp, err)
	}
}

// --- delete directory error counting ------------------------------------

func TestTierADeleteGuardianDirErrors(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	nodes[0].failWith("DeleteDirectoryRecursive", errors.New("boom"))
	nodes[1].deleteSuccessFalse = true
	res, err := r.deleteGuardianDirFromAllNodes("guardian/repo", "dir")
	if err != nil {
		t.Fatalf("deleteGuardianDirFromAllNodes: %v", err)
	}
	if res["nodes_error"] != int64(1) {
		t.Fatalf("result = %+v", res)
	}

	// Failed files deletes surface as success=false on the node.
	nodes[0].fail = map[string]error{}
	nodes[0].deleteSuccessFalse = true
	res, err = r.deleteGuardianFileFromAllNodes("guardian/repo", "file")
	if err != nil {
		t.Fatalf("deleteGuardianFileFromAllNodes: %v", err)
	}
	if res["nodes_success"] != int64(0) {
		t.Fatalf("file delete result = %+v", res)
	}
}

// --- guardian partition stale cache -------------------------------------

func TestTierAGuardianPartitionSnapshotKeepsCacheOnError(t *testing.T) {
	r, nodes, cleanup := newGuardianMultiNodeRouterTestHarness(t, map[string]*pb.KVSNodeStatus{
		"node-1": {Enabled: true, Healthy: true, Mode: "raft", Role: "leader", LeaderId: "node-1"},
	})
	defer cleanup()

	storageID := tierAStorageID("guardian/cached")
	for _, node := range nodes {
		node.mu.Lock()
		node.repos[storageID] = "guardian/cached"
		node.mu.Unlock()
	}
	first, err := r.guardianPartitionSnapshot(context.Background())
	if err != nil {
		t.Fatalf("first snapshot: %v", err)
	}

	// Make the listing fail and invalidate: the cached snapshot is served.
	nodes["node-1"].mu.Lock()
	// Remove all repos so the listing succeeds but is empty; then force a
	// failure by closing the node client.
	nodes["node-1"].mu.Unlock()
	r.invalidateGuardianPartitions()
	r.mu.Lock()
	r.nodes["node-1"].client = nil
	r.nodes["node-1"].info.Healthy = false
	r.mu.Unlock()
	second, err := r.guardianPartitionSnapshot(context.Background())
	if err != nil {
		t.Fatalf("fallback snapshot: %v", err)
	}
	if second.Generation != first.Generation {
		t.Fatalf("expected cached generation %d, got %d", first.Generation, second.Generation)
	}
}

// --- GetNodeForFile dual active -----------------------------------------

func TestTierAGetNodeForFileDualActiveFallbacks(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	storageID := "repo-dual"
	r.ingestedRepos[storageID] = &ingestedRepo{
		repoID: "github.com/acme/dual", topologyVersion: 1, targetTopology: 2,
		rebalanceState: RebalanceStateDualActive,
	}
	r.topologySnapshots[1] = shardingNode("node-a")
	r.topologySnapshots[2] = shardingNode("node-b")

	resp, err := r.GetNodeForFile(context.Background(), &pb.GetNodeForFileRequest{StorageId: storageID, FilePath: "f"})
	if err != nil {
		t.Fatalf("GetNodeForFile: %v", err)
	}
	if resp.GetNodeId() != "node-b" || resp.GetRebalanceState() != "dual-active" {
		t.Fatalf("response = %+v", resp)
	}
	// The old node is prepended to the fallbacks.
	if len(resp.GetFallbackNodeIds()) == 0 || resp.GetFallbackNodeIds()[0] != "node-a" {
		t.Fatalf("fallbacks = %v", resp.GetFallbackNodeIds())
	}
}

// --- upsert connect failure ---------------------------------------------

func TestTierAUpsertGuardianConnectFailure(t *testing.T) {
	cfg := DefaultRouterConfig()
	cfg.GuardianStateDir = t.TempDir()
	cfg.Transport = transportFromRequiredTLS()
	r := NewRouter(cfg, nil)
	defer r.Close()
	r.initPipeline(r.logger)
	r.mu.Lock()
	r.nodes["node-a"] = &nodeState{
		info:     &pb.NodeInfo{NodeId: "node-a", Address: "127.0.0.1:1", Healthy: true},
		status:   NodeActive,
		lastSeen: time.Now(),
	}
	r.mu.Unlock()

	if _, err := r.UpsertGuardianPaths(context.Background(), &pb.UpsertGuardianPathsRequest{
		GuardianToken: pipelinePrincipalToken,
		Writes:        []*pb.GuardianPathWrite{{LogicalPath: "/.pipelines/x.yml", Content: []byte("x")}},
	}); err == nil {
		t.Fatal("expected connect failure")
	}
}

func transportFromRequiredTLS() transport.Config {
	return transport.FromEnv(tlsx.EnvConfig{Mode: tlsx.ModeRequired})
}
