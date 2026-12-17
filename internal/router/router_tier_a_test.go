package router

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/sharding"
	"google.golang.org/grpc"
)

// --- stream doubles ------------------------------------------------------

type tierAQueryResultStream struct {
	grpc.ServerStream
	ctx     context.Context
	sent    []*pb.QueryResultItem
	sendErr error
}

func (s *tierAQueryResultStream) Send(item *pb.QueryResultItem) error {
	if s.sendErr != nil {
		return s.sendErr
	}
	s.sent = append(s.sent, item)
	return nil
}

func (s *tierAQueryResultStream) Context() context.Context { return s.ctx }

type tierAMetricSeriesStream struct {
	grpc.ServerStream
	ctx     context.Context
	sent    []*pb.MetricSeriesItem
	sendErr error
}

func (s *tierAMetricSeriesStream) Send(item *pb.MetricSeriesItem) error {
	if s.sendErr != nil {
		return s.sendErr
	}
	s.sent = append(s.sent, item)
	return nil
}

func (s *tierAMetricSeriesStream) Context() context.Context { return s.ctx }

// --- GetNodeForFile ------------------------------------------------------

func TestTierAGetNodeForFileStates(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b", "node-c")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	storageID := "repo-stable"
	r.ingestedRepos[storageID] = &ingestedRepo{
		repoID:          "github.com/acme/repo",
		repoURL:         "https://github.com/acme/repo",
		topologyVersion: r.version.Load(),
		rebalanceState:  RebalanceStateStable,
	}

	resp, err := r.GetNodeForFile(context.Background(), &pb.GetNodeForFileRequest{
		StorageId: storageID,
		FilePath:  "src/main.go",
	})
	if err != nil {
		t.Fatalf("stable GetNodeForFile: %v", err)
	}
	if resp.GetNodeId() == "" || resp.GetRebalanceState() != "stable" || resp.GetCacheTtlSeconds() != 300 {
		t.Fatalf("unexpected stable response: %+v", resp)
	}
	if len(resp.GetFallbackNodeIds()) == 0 {
		t.Fatalf("expected HRW fallbacks, got %+v", resp)
	}

	// Unknown repository.
	if _, err := r.GetNodeForFile(context.Background(), &pb.GetNodeForFileRequest{StorageId: "missing"}); err == nil {
		t.Fatal("expected error for missing repository")
	}

	// Failover mapping: primary unhealthy, backup healthy. Pin the topology
	// snapshot so HRW keeps selecting the (now unhealthy) primary.
	primary := resp.GetNodeId()
	var backup string
	for _, node := range nodes {
		if node.id != primary {
			backup = node.id
			break
		}
	}
	r.topologySnapshots[1] = []sharding.Node{{ID: primary, Address: nodes[0].addr, Weight: 1, Healthy: true}}
	r.mu.Lock()
	r.nodes[primary].info.Healthy = false
	r.mu.Unlock()
	r.failoverMap.Store(primary, backup)

	resp, err = r.GetNodeForFile(context.Background(), &pb.GetNodeForFileRequest{StorageId: storageID, FilePath: "src/main.go"})
	if err != nil {
		t.Fatalf("failover GetNodeForFile: %v", err)
	}
	if resp.GetNodeId() != backup {
		t.Fatalf("expected failover to %q, got %+v", backup, resp)
	}
	if resp.GetCacheTtlSeconds() != 30 {
		t.Fatalf("failover TTL = %d, want 30", resp.GetCacheTtlSeconds())
	}

	// Primary unhealthy with no failover mapping falls back to HRW order.
	r.failoverMap.Delete(primary)
	r.topologySnapshots = map[int64][]sharding.Node{}
	resp, err = r.GetNodeForFile(context.Background(), &pb.GetNodeForFileRequest{StorageId: storageID, FilePath: "src/main.go"})
	if err != nil {
		t.Fatalf("fallback GetNodeForFile: %v", err)
	}
	if resp.GetNodeId() == primary {
		t.Fatalf("expected a healthy fallback, still routed to %q", primary)
	}

	// No healthy nodes at all.
	r.mu.Lock()
	for _, state := range r.nodes {
		state.info.Healthy = false
	}
	r.mu.Unlock()
	if _, err := r.GetNodeForFile(context.Background(), &pb.GetNodeForFileRequest{StorageId: storageID}); err == nil {
		t.Fatal("expected no healthy nodes error")
	}
}

func TestTierAGetNodeForFileRebalancingAndDualActive(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	storageID := "repo-moving"
	r.ingestedRepos[storageID] = &ingestedRepo{
		repoID:          "github.com/acme/moving",
		topologyVersion: 1,
		targetTopology:  2,
		rebalanceState:  RebalanceStateRebalancing,
	}
	// Old topology only contains node-a, new topology only node-b.
	r.topologySnapshots[1] = []sharding.Node{{ID: "node-a", Address: nodes[0].addr, Weight: 1, Healthy: true}}
	r.topologySnapshots[2] = []sharding.Node{{ID: "node-b", Address: nodes[1].addr, Weight: 1, Healthy: true}}

	resp, err := r.GetNodeForFile(context.Background(), &pb.GetNodeForFileRequest{StorageId: storageID, FilePath: "a.txt"})
	if err != nil {
		t.Fatalf("rebalancing GetNodeForFile: %v", err)
	}
	if resp.GetRebalanceState() != "rebalancing" || resp.GetCacheTtlSeconds() != 10 {
		t.Fatalf("unexpected rebalancing response: %+v", resp)
	}
	if resp.GetNodeId() != "node-b" {
		t.Fatalf("rebalancing should prefer the new topology, got %q", resp.GetNodeId())
	}

	r.ingestedRepos[storageID].rebalanceState = RebalanceStateDualActive
	resp, err = r.GetNodeForFile(context.Background(), &pb.GetNodeForFileRequest{StorageId: storageID, FilePath: "a.txt"})
	if err != nil {
		t.Fatalf("dual-active GetNodeForFile: %v", err)
	}
	if resp.GetRebalanceState() != "dual-active" || resp.GetCacheTtlSeconds() != 60 {
		t.Fatalf("unexpected dual-active response: %+v", resp)
	}

	r.ingestedRepos[storageID].rebalanceState = RebalanceState(99)
	if _, err := r.GetNodeForFile(context.Background(), &pb.GetNodeForFileRequest{StorageId: storageID}); err == nil {
		t.Fatal("expected unknown rebalance state error")
	}
}

// --- RequestFailover -----------------------------------------------------

func TestTierARequestFailover(t *testing.T) {
	cfg := DefaultRouterConfig()
	cfg.GracefulFailoverDelay = time.Hour
	nodes := startTierANodes(t, "node-a", "node-b")
	r, byID, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()

	// Unknown source node.
	resp, err := r.RequestFailover(context.Background(), &pb.FailoverRequest{SourceNodeId: "ghost"})
	if err != nil {
		t.Fatalf("RequestFailover(unknown): %v", err)
	}
	if resp.GetSuccess() {
		t.Fatalf("unknown node should fail: %+v", resp)
	}

	// Drain mode disables failover.
	r.drainMode.Store(true)
	resp, err = r.RequestFailover(context.Background(), &pb.FailoverRequest{SourceNodeId: "node-a"})
	if err != nil {
		t.Fatalf("RequestFailover(drained): %v", err)
	}
	if resp.GetSuccess() || !strings.Contains(resp.GetMessage(), "drain") {
		t.Fatalf("drain mode should reject failover: %+v", resp)
	}
	r.drainMode.Store(false)

	// Successful graceful failover.
	versionBefore := r.version.Load()
	resp, err = r.RequestFailover(context.Background(), &pb.FailoverRequest{SourceNodeId: "node-a"})
	if err != nil {
		t.Fatalf("RequestFailover: %v", err)
	}
	if !resp.GetSuccess() || resp.GetTargetNodeId() != "node-b" {
		t.Fatalf("unexpected failover response: %+v", resp)
	}
	if r.version.Load() != versionBefore+1 {
		t.Fatalf("version = %d, want %d", r.version.Load(), versionBefore+1)
	}
	if byID["node-a"].nodeInfoCalls != 0 {
		_ = byID // recorded for readability
	}
	if backup, ok := r.failoverMap.Load("node-a"); !ok || backup.(string) != "node-b" {
		t.Fatalf("failover map = %v, want node-b", backup)
	}

	// No healthy target.
	r.mu.Lock()
	r.nodes["node-b"].info.Healthy = false
	r.mu.Unlock()
	r.failoverMap.Delete("node-a")
	r.mu.Lock()
	r.nodes["node-a"].info.Healthy = true
	r.mu.Unlock()
	resp, err = r.RequestFailover(context.Background(), &pb.FailoverRequest{SourceNodeId: "node-a"})
	if err != nil {
		t.Fatalf("RequestFailover(no target): %v", err)
	}
	if resp.GetSuccess() {
		t.Fatalf("expected no-target failure: %+v", resp)
	}
}

// --- metrics / SQL -------------------------------------------------------

func TestTierAStreamMetricSeriesFanout(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	stream := &tierAMetricSeriesStream{ctx: context.Background()}
	if err := r.StreamMetricSeries(&pb.QueryMetricsRequest{}, stream); err != nil {
		t.Fatalf("StreamMetricSeries: %v", err)
	}
	if len(stream.sent) != 2 {
		t.Fatalf("sent %d series, want 2", len(stream.sent))
	}

	// One failing node still yields the other node's series.
	nodes[0].failWith("StreamMetricSeries", errors.New("boom"))
	stream = &tierAMetricSeriesStream{ctx: context.Background()}
	if err := r.StreamMetricSeries(&pb.QueryMetricsRequest{}, stream); err != nil {
		t.Fatalf("StreamMetricSeries(partial): %v", err)
	}
	if len(stream.sent) != 1 {
		t.Fatalf("sent %d series, want 1", len(stream.sent))
	}

	// All nodes failing surfaces the first error.
	nodes[1].failWith("StreamMetricSeries", errors.New("boom"))
	if err := r.StreamMetricSeries(&pb.QueryMetricsRequest{}, &tierAMetricSeriesStream{ctx: context.Background()}); err == nil {
		t.Fatal("expected fan-out error when every node fails")
	}

	// Send error is propagated.
	nodes[0].fail = map[string]error{}
	nodes[1].fail = map[string]error{}
	stream = &tierAMetricSeriesStream{ctx: context.Background(), sendErr: errors.New("client gone")}
	if err := r.StreamMetricSeries(&pb.QueryMetricsRequest{}, stream); err == nil {
		t.Fatal("expected Send error to propagate")
	}

	// No healthy nodes.
	r.mu.Lock()
	for _, state := range r.nodes {
		state.info.Healthy = false
	}
	r.mu.Unlock()
	if err := r.StreamMetricSeries(&pb.QueryMetricsRequest{}, &tierAMetricSeriesStream{ctx: context.Background()}); err == nil {
		t.Fatal("expected no healthy nodes error")
	}
}

func TestTierAStreamMetricSeriesOneNode(t *testing.T) {
	cfg := DefaultRouterConfig()
	cfg.SpanEngine = "clickhouse"
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()

	stream := &tierAMetricSeriesStream{ctx: context.Background()}
	if err := r.StreamMetricSeries(&pb.QueryMetricsRequest{}, stream); err != nil {
		t.Fatalf("single-node StreamMetricSeries: %v", err)
	}
	if len(stream.sent) != 1 {
		t.Fatalf("sent %d series, want 1", len(stream.sent))
	}

	// First node fails, second answers.
	nodes[0].failWith("StreamMetricSeries", errors.New("boom"))
	stream = &tierAMetricSeriesStream{ctx: context.Background()}
	if err := r.StreamMetricSeries(&pb.QueryMetricsRequest{}, stream); err != nil {
		t.Fatalf("single-node StreamMetricSeries(fallback): %v", err)
	}

	// Every node fails.
	nodes[1].failWith("StreamMetricSeries", errors.New("boom"))
	if err := r.StreamMetricSeries(&pb.QueryMetricsRequest{}, &tierAMetricSeriesStream{ctx: context.Background()}); err == nil {
		t.Fatal("expected error when all nodes fail")
	}

	r.mu.Lock()
	for _, state := range r.nodes {
		state.info.Healthy = false
	}
	r.mu.Unlock()
	if err := r.streamMetricSeriesOneNode(&pb.QueryMetricsRequest{}, &tierAMetricSeriesStream{ctx: context.Background()}); err == nil {
		t.Fatal("expected no healthy nodes error")
	}
}

func TestTierAQueryDuckDBSQL(t *testing.T) {
	cfg := DefaultRouterConfig()
	cfg.RequireSQLPolicy = false
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()

	// Unsupported dataset.
	if _, err := r.QueryDuckDBSQL(context.Background(), &pb.QueryDuckDBSQLRequest{Dataset: "bogus"}); err == nil {
		t.Fatal("expected unsupported dataset error")
	}

	// Per-node fan-out.
	resp, err := r.QueryDuckDBSQL(context.Background(), &pb.QueryDuckDBSQLRequest{Dataset: "logs", Query: "SELECT 1"})
	if err != nil {
		t.Fatalf("QueryDuckDBSQL: %v", err)
	}
	var payload struct {
		Nodes []struct {
			NodeID string `json:"node_id"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal([]byte(resp.GetResultsJson()), &payload); err != nil {
		t.Fatalf("decode results: %v", err)
	}
	if len(payload.Nodes) != 2 {
		t.Fatalf("expected 2 node results, got %+v", payload)
	}

	// One node failing is reported inline.
	nodes[0].failWith("QueryDuckDBSQL", errors.New("boom"))
	resp, err = r.QueryDuckDBSQL(context.Background(), &pb.QueryDuckDBSQLRequest{Dataset: "metrics", Query: "SELECT 1"})
	if err != nil {
		t.Fatalf("QueryDuckDBSQL(partial): %v", err)
	}
	if !strings.Contains(resp.GetResultsJson(), "boom") {
		t.Fatalf("expected inline error, got %s", resp.GetResultsJson())
	}
	// All healthy nodes failing must surface an error rather than a 200 with
	// only inline per-node errors.
	nodes[1].failWith("QueryDuckDBSQL", errors.New("boom"))
	if _, err := r.QueryDuckDBSQL(context.Background(), &pb.QueryDuckDBSQLRequest{Dataset: "metrics", Query: "SELECT 1"}); err == nil {
		t.Fatal("expected all-node QueryDuckDBSQL failure")
	}

	// Shared backend reads run on one node only.
	cfg2 := DefaultRouterConfig()
	cfg2.RequireSQLPolicy = false
	cfg2.SpanEngine = "clickhouse"
	nodes2 := startTierANodes(t, "shared-a", "shared-b")
	r2, byID2, cleanup2 := newTierANodeRouter(t, cfg2, nodes2...)
	defer cleanup2()
	if _, err := r2.QueryDuckDBSQL(context.Background(), &pb.QueryDuckDBSQLRequest{Dataset: "traces", Query: "SELECT 1"}); err != nil {
		t.Fatalf("shared QueryDuckDBSQL: %v", err)
	}
	total := byID2["shared-a"].querySQLCalls + byID2["shared-b"].querySQLCalls
	if total != 1 {
		t.Fatalf("shared backend ran %d node queries, want 1", total)
	}

	// Shared backend with every node failing.
	nodes2[0].failWith("QueryDuckDBSQL", errors.New("boom"))
	nodes2[1].failWith("QueryDuckDBSQL", errors.New("boom"))
	if _, err := r2.QueryDuckDBSQL(context.Background(), &pb.QueryDuckDBSQLRequest{Dataset: "traces", Query: "SELECT 1"}); err == nil {
		t.Fatal("expected all-node failure")
	}

	// No healthy nodes.
	r.mu.Lock()
	for _, state := range r.nodes {
		state.info.Healthy = false
	}
	r.mu.Unlock()
	if _, err := r.QueryDuckDBSQL(context.Background(), &pb.QueryDuckDBSQLRequest{Dataset: "logs"}); err == nil {
		t.Fatal("expected no healthy nodes error")
	}
}

// --- index rebuild -------------------------------------------------------

func TestTierATriggerIndexRebuild(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	if err := r.triggerIndexRebuild("missing", "repo"); err == nil {
		t.Fatal("expected node-not-found error")
	}

	r.mu.Lock()
	r.nodes["node-nil"] = &nodeState{info: &pb.NodeInfo{NodeId: "node-nil", Healthy: true}, status: NodeActive}
	r.mu.Unlock()
	if err := r.triggerIndexRebuild("node-nil", "repo"); err == nil {
		t.Fatal("expected no-client error")
	}

	if err := r.triggerIndexRebuild("node-a", "repo"); err != nil {
		t.Fatalf("triggerIndexRebuild: %v", err)
	}
	if nodes[0].indexRebuilds != 1 {
		t.Fatalf("index rebuilds = %d, want 1", nodes[0].indexRebuilds)
	}

	nodes[0].failWith("BuildDirectoryIndexes", errors.New("boom"))
	if err := r.triggerIndexRebuild("node-a", "repo"); err == nil {
		t.Fatal("expected rebuild error to propagate")
	}
}

// --- client cleanup ------------------------------------------------------

func TestTierACleanupStaleClientsOnce(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	now := time.Now()
	r.clients["fresh"] = &clientState{info: &pb.ClientInfo{ClientId: "fresh", State: pb.ClientState_CLIENT_CONNECTED}, lastHeartbeat: now}
	r.clients["stale"] = &clientState{info: &pb.ClientInfo{ClientId: "stale", State: pb.ClientState_CLIENT_CONNECTED}, lastHeartbeat: now.Add(-2 * time.Minute)}
	r.clients["gone"] = &clientState{info: &pb.ClientInfo{ClientId: "gone", State: pb.ClientState_CLIENT_STALE}, lastHeartbeat: now.Add(-10 * time.Minute)}

	r.cleanupStaleClientsOnce(60*time.Second, 5*time.Minute)

	if _, ok := r.clients["gone"]; ok {
		t.Fatal("expected removed client to be deleted")
	}
	if got := r.clients["stale"].info.State; got != pb.ClientState_CLIENT_STALE {
		t.Fatalf("stale client state = %v, want STALE", got)
	}
	if got := r.clients["fresh"].info.State; got != pb.ClientState_CLIENT_CONNECTED {
		t.Fatalf("fresh client state = %v, want CONNECTED", got)
	}

	total, connected, stale, _, _ := r.GetClientStats()
	if total != 2 || connected != 1 || stale != 1 {
		t.Fatalf("client stats = total %d connected %d stale %d", total, connected, stale)
	}
}

// --- discovery / recovery ------------------------------------------------

func TestTierADiscoverClusterRepositories(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	storageID := tierAStorageID("github.com/acme/discovered")
	nodes[0].setRepo(storageID, "github.com/acme/discovered", "https://github.com/acme/discovered")
	nodes[1].setRepo(storageID, "github.com/acme/discovered", "https://github.com/acme/discovered")
	nodes[1].failWith("ListRepositories", errors.New("boom"))

	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	r.discoverClusterRepositories()

	r.mu.RLock()
	repo, ok := r.ingestedRepos[storageID]
	r.mu.RUnlock()
	if !ok {
		t.Fatalf("expected discovered repository %s", storageID)
	}
	if repo.repoID != "github.com/acme/discovered" {
		t.Fatalf("repoID = %q", repo.repoID)
	}

	// No nodes available: discovery is a no-op.
	r2 := NewRouter(DefaultRouterConfig(), nil)
	defer r2.Close()
	r2.discoverClusterRepositories()
	if len(r2.ingestedRepos) != 0 {
		t.Fatal("expected no repositories without nodes")
	}
}

func TestTierAOnboardNewNode(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	storageID := tierAStorageID("github.com/acme/onboard")
	nodes[0].setRepo(storageID, "github.com/acme/onboard", "https://github.com/acme/onboard")
	var files []string
	for i := 0; i < 24; i++ {
		files = append(files, "src/file"+string(rune('a'+i))+".go")
	}
	nodes[0].setFiles(storageID, files...)

	r, byID, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	// RegisterNode starts onboarding asynchronously; call it directly for a
	// deterministic test and to cover the state machine.
	r.mu.Lock()
	r.nodes["node-b"].status = NodeSyncing
	// The rebalance goroutines triggered at the end compare against the
	// post-onboarding topology version (current + 1).
	r.ingestedRepos[storageID] = &ingestedRepo{
		repoID:          "github.com/acme/onboard",
		repoURL:         "https://github.com/acme/onboard",
		topologyVersion: r.version.Load() + 1,
		rebalanceState:  RebalanceStateStable,
	}
	r.mu.Unlock()

	r.onboardNewNode("node-b")

	r.mu.RLock()
	state := r.nodes["node-b"]
	status := state.status
	progress := state.syncProgress
	r.mu.RUnlock()
	if status != NodeActive || progress != 1.0 {
		t.Fatalf("node-b status=%v progress=%v, want Active/1.0", status, progress)
	}
	if len(byID["node-b"].registerRequests) != 1 {
		t.Fatalf("register calls = %d, want 1", len(byID["node-b"].registerRequests))
	}
	if len(byID["node-b"].syncRequests) == 0 {
		t.Fatal("expected at least one SyncMetadataFromNode call for the new node")
	}

	// Missing node id is a no-op.
	r.onboardNewNode("ghost")
}

func TestTierARecoverNode(t *testing.T) {
	nodes := startTierANodes(t, "source", "target")
	storageID := tierAStorageID("github.com/acme/recover")
	nodes[0].setRepo(storageID, "github.com/acme/recover", "https://github.com/acme/recover")
	var files []string
	for i := 0; i < 24; i++ {
		files = append(files, "pkg/f"+string(rune('a'+i))+".go")
	}
	nodes[0].setFiles(storageID, files...)

	r, byID, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	r.mu.Lock()
	// Source must look like it has data for this repo.
	r.nodes["source"].ownedFilesCount = 24
	r.nodes["target"].status = NodeSyncing
	r.nodes["target"].onboardRequested = true
	r.ingestedRepos[storageID] = &ingestedRepo{
		repoID:          "github.com/acme/recover",
		repoURL:         "https://github.com/acme/recover",
		topologyVersion: r.version.Load() + 1, // recovery increments once
		rebalanceState:  RebalanceStateStable,
	}
	r.mu.Unlock()

	r.recoverNode("target", []string{storageID}, nil)

	if len(byID["target"].registerRequests) != 1 {
		t.Fatalf("register calls = %d, want 1", len(byID["target"].registerRequests))
	}
	if len(byID["target"].markedOnboarded) == 0 {
		t.Fatal("expected recovered repository to be marked onboarded")
	}
	r.mu.RLock()
	status := r.nodes["target"].status
	r.mu.RUnlock()
	if status != NodeActive {
		t.Fatalf("target status = %v, want Active", status)
	}

	// Unknown target node is a no-op.
	r.recoverNode("ghost", []string{storageID}, nil)

	// Missing repository metadata is skipped.
	r.mu.Lock()
	r.nodes["target"].onboardRequested = true
	r.mu.Unlock()
	r.recoverNode("target", []string{"unknown-repo"}, nil)

	// No source nodes: repository is registered and marked onboarded directly.
	r.mu.Lock()
	r.nodes["source"].ownedFilesCount = 0
	r.nodes["target"].status = NodeSyncing
	r.nodes["target"].onboardRequested = true
	r.mu.Unlock()
	r.recoverNode("target", []string{storageID}, nil)
}

func TestTierACheckAndRecoverNode(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	storageID := tierAStorageID("github.com/acme/status")

	// nil client is ignored.
	r.checkAndRecoverNode("node-a", &nodeState{info: &pb.NodeInfo{NodeId: "node-a"}})

	// No cluster repositories is a no-op.
	r.checkAndRecoverNode("node-a", r.nodes["node-a"])

	// Fully onboarded node needs no recovery.
	r.ingestedRepos[storageID] = &ingestedRepo{repoID: "github.com/acme/status", repoURL: "https://github.com/acme/status"}
	nodes[0].onboarded[storageID] = true
	r.checkAndRecoverNode("node-a", r.nodes["node-a"])

	// Onboarding status RPC failure is tolerated.
	nodes[0].failWith("GetOnboardingStatus", errors.New("boom"))
	r.checkAndRecoverNode("node-a", r.nodes["node-a"])
}

// --- failover cache ------------------------------------------------------

func TestTierACleanupOldFileLocations(t *testing.T) {
	old := atomic.LoadInt64(&rebalanceCleanupGracePeriod)
	atomic.StoreInt64(&rebalanceCleanupGracePeriod, 0)
	defer atomic.StoreInt64(&rebalanceCleanupGracePeriod, old)

	nodes := startTierANodes(t, "source", "target")
	r, byID, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	plan, err := newRebalanceMovePlan()
	if err != nil {
		t.Fatalf("newRebalanceMovePlan: %v", err)
	}
	for _, path := range []string{"one.txt", "two.txt"} {
		if err := plan.record(rebalanceMoveEntry{From: "source", To: "target", Path: path}); err != nil {
			t.Fatalf("record: %v", err)
		}
	}
	if err := plan.record(rebalanceMoveEntry{From: "ghost", To: "target", Path: "skip.txt"}); err != nil {
		t.Fatalf("record: %v", err)
	}

	r.cleanupOldFileLocations("repo", plan)

	if len(byID["source"].deletedFiles) != 2 {
		t.Fatalf("deleted %d files, want 2", len(byID["source"].deletedFiles))
	}

	// nil plan is a no-op.
	r.cleanupOldFileLocations("repo", nil)

	// Server-side failure and unparsable plan lines are tolerated.
	nodes[0].deleteSuccessFalse = true
	plan2, err := newRebalanceMovePlan()
	if err != nil {
		t.Fatalf("newRebalanceMovePlan: %v", err)
	}
	if err := plan2.record(rebalanceMoveEntry{From: "source", To: "target", Path: "three.txt"}); err != nil {
		t.Fatalf("record: %v", err)
	}
	plan2.close()
	file, err := os.OpenFile(plan2.path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open plan: %v", err)
	}
	if _, err := file.WriteString("not-json\n"); err != nil {
		t.Fatalf("append plan: %v", err)
	}
	file.Close()
	r.cleanupOldFileLocations("repo", plan2)

	// Missing plan file is tolerated.
	missing := &rebalanceMovePlan{path: "/nonexistent/monofs-plan.jsonl"}
	r.cleanupOldFileLocations("repo", missing)
}

func TestTierAStreamAndSyncOwnedFiles(t *testing.T) {
	nodes := startTierANodes(t, "source", "target")
	storageID := "repo"
	var files []string
	for i := 0; i < 12; i++ {
		files = append(files, "f"+string(rune('a'+i))+".txt")
	}
	nodes[0].setFiles(storageID, files...)
	nodes[0].setRepo(storageID, "repo", "https://example.com/repo")

	r, byID, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	sharder := sharding.NewHRW([]sharding.Node{
		{ID: "source", Address: nodes[0].addr, Weight: 1, Healthy: true},
		{ID: "target", Address: nodes[1].addr, Weight: 1, Healthy: true},
	})
	var synced int64
	checked, moved, err := r.streamAndSyncOwnedFiles(context.Background(), r.nodes["source"].client, "source", "target", storageID, sharder, r.nodes["target"].client, func(n int64) { synced += n })
	if err != nil {
		t.Fatalf("streamAndSyncOwnedFiles: %v", err)
	}
	if checked != int64(len(files)) {
		t.Fatalf("checked = %d, want %d", checked, len(files))
	}
	if moved != int64(len(byID["target"].syncRequests)) && len(byID["target"].syncRequests) > 0 {
		// moved is the sum of FilesSynced from the fake target.
		if moved == 0 {
			t.Fatalf("expected moved files, got 0")
		}
	}
	if moved > 0 && synced != moved {
		t.Fatalf("onSynced total = %d, want %d", synced, moved)
	}

	// Source stream failure is returned.
	nodes[0].failWith("StreamRepositoryFiles", errors.New("boom"))
	if _, _, err := r.streamAndSyncOwnedFiles(context.Background(), r.nodes["source"].client, "source", "target", storageID, sharder, r.nodes["target"].client, nil); err == nil {
		t.Fatal("expected stream error")
	}

	// Sync failure drops the batch but does not error.
	nodes[0].fail = map[string]error{}
	nodes[1].failWith("SyncMetadataFromNode", errors.New("boom"))
	if _, _, err := r.streamAndSyncOwnedFiles(context.Background(), r.nodes["source"].client, "source", "target", storageID, sharder, r.nodes["target"].client, nil); err != nil {
		t.Fatalf("sync failure should be tolerated: %v", err)
	}
}

// --- rebalance short-circuits -------------------------------------------

func TestTierARebalanceRepositoryShortCircuits(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	// Unknown repository.
	r.rebalanceRepository("missing")

	// Already rebalancing.
	r.ingestedRepos["busy"] = &ingestedRepo{rebalanceState: RebalanceStateRebalancing}
	r.rebalanceRepository("busy")

	// Already on the current topology.
	r.ingestedRepos["current"] = &ingestedRepo{topologyVersion: r.version.Load(), rebalanceState: RebalanceStateStable}
	r.rebalanceRepository("current")

	// No active nodes.
	r.version.Add(1)
	r.mu.Lock()
	for _, state := range r.nodes {
		state.status = NodeSyncing
	}
	r.mu.Unlock()
	r.ingestedRepos["no-nodes"] = &ingestedRepo{topologyVersion: 1, rebalanceState: RebalanceStateStable}
	r.rebalanceRepository("no-nodes")
	if r.ingestedRepos["no-nodes"].rebalanceState != RebalanceStateStable {
		t.Fatalf("expected state reset to Stable, got %v", r.ingestedRepos["no-nodes"].rebalanceState)
	}
}

// --- RegisterNode --------------------------------------------------------

func TestTierARegisterNode(t *testing.T) {
	nodes := startTierANodes(t, "real")
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	if err := r.RegisterNode("real", nodes[0].addr, 7); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}
	r.mu.RLock()
	state := r.nodes["real"]
	r.mu.RUnlock()
	if state == nil {
		t.Fatal("node was not registered")
	}
	if state.status != NodeStaging && state.status != NodeActive && state.status != NodeSyncing {
		t.Fatalf("unexpected node status %v", state.status)
	}

	// Unreachable address fails verification.
	if err := r.RegisterNode("dead", "127.0.0.1:1", 1); err == nil {
		t.Fatal("expected registration of unreachable node to fail")
	}
}

// --- UI data builders ----------------------------------------------------

func TestTierABuildRepositoriesData(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	storageID := tierAStorageID("github.com/acme/ui")
	nodeRecord := &pb.RepositoryRecord{
		StorageId:   storageID,
		DisplayPath: "github.com/acme/ui",
		Source:      "https://github.com/acme/ui",
		Ref:         "main",
	}
	nodes[0].repos[storageID] = nodeRecord
	nodes[1].repos[storageID] = nodeRecord

	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	r.ingestedRepos[storageID] = &ingestedRepo{
		repoID:          "github.com/acme/ui",
		repoURL:         "https://github.com/acme/ui",
		filesCount:      42,
		ingestedAt:      time.Now(),
		rebalanceState:  RebalanceStateStable,
		topologyVersion: 1,
	}
	r.inProgressIngestions["inflight"] = &inProgressIngestion{
		storageID:      "inflight",
		repoID:         "github.com/acme/inflight",
		repoURL:        "https://github.com/acme/inflight",
		branch:         "main",
		startedAt:      time.Now(),
		stage:          pb.IngestProgress_CLONING,
		message:        "cloning",
		filesProcessed: 5,
		totalFiles:     10,
	}

	data := r.buildRepositoriesData()
	if len(data.Repositories) != 2 {
		t.Fatalf("expected 2 repositories (tracked + in-progress), got %d", len(data.Repositories))
	}
	var sawTracked, sawInProgress bool
	for _, repo := range data.Repositories {
		switch repo["storage_id"] {
		case storageID:
			sawTracked = true
			if repo["files_count"] != int64(42) {
				t.Fatalf("files_count = %v, want 42", repo["files_count"])
			}
		case "inflight":
			sawInProgress = true
			if repo["in_progress"] != true {
				t.Fatalf("expected in_progress flag, got %v", repo)
			}
		}
	}
	if !sawTracked || !sawInProgress {
		t.Fatalf("missing repositories: %+v", data.Repositories)
	}

	// Cached path reuses the snapshot within maxAge.
	cached := r.repositoriesDataCached(time.Minute)
	if cached == nil || len(cached.Repositories) != 2 {
		t.Fatalf("cached data = %+v", cached)
	}
	if again := r.repositoriesDataCached(time.Minute); again != cached {
		t.Fatal("expected cached snapshot to be reused")
	}

	// A list failure on every node still yields the in-progress entry.
	nodes[0].failWith("ListRepositories", errors.New("boom"))
	nodes[1].failWith("ListRepositories", errors.New("boom"))
	r.repoCache = nil
	data = r.buildRepositoriesData()
	if len(data.Repositories) != 1 {
		t.Fatalf("expected only in-progress entry, got %+v", data.Repositories)
	}
}

func TestTierABuildDependenciesData(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	dependencyID := tierAStorageID("dependency")
	nodes[0].setFiles(dependencyID,
		"go/pkg/mod/cache/download/a.zip",
		"go/pkg/mod/cache/download/b.zip",
		"node/pkg/cache/c.tgz",
	)

	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()
	r.ingestedRepos[dependencyID] = &ingestedRepo{repoID: "dependency", ingestedAt: time.Now()}

	data := r.buildDependenciesData()
	if data.TotalFiles != 3 {
		t.Fatalf("TotalFiles = %d, want 3", data.TotalFiles)
	}
	if data.Ecosystems != 2 {
		t.Fatalf("Ecosystems = %d, want 2", data.Ecosystems)
	}
	if len(data.Tools) != 2 || data.Tools[0].Tool != "go" || data.Tools[0].Files != 2 {
		t.Fatalf("unexpected tools: %+v", data.Tools)
	}
	if data.NodesWithData != 1 || len(data.Nodes) != 1 || data.Nodes[0].NodeID != "node-a" {
		t.Fatalf("unexpected node distribution: %+v", data.Nodes)
	}

	// Stream failure leaves totals empty but does not panic.
	nodes[0].failWith("StreamRepositoryFiles", errors.New("boom"))
	empty := r.buildDependenciesData()
	if empty.TotalFiles != 0 {
		t.Fatalf("expected 0 files on stream failure, got %d", empty.TotalFiles)
	}
}

func TestTierABuildRoutersData(t *testing.T) {
	statusPayload := StatusData{
		Nodes:    []map[string]interface{}{{"id": "peer-node"}},
		Features: []FeatureInfo{{ID: "peer", Enabled: true}},
	}
	reposPayload := RepositoriesData{Repositories: []map[string]interface{}{{"storage_id": "remote"}}}
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/status":
			_ = json.NewEncoder(w).Encode(statusPayload)
		case "/api/repositories":
			_ = json.NewEncoder(w).Encode(reposPayload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer peer.Close()

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer failing.Close()

	cfg := DefaultRouterConfig()
	cfg.RouterName = "router-1"
	cfg.PeerRouters = []RouterPeer{
		{Name: "peer", URL: peer.URL},
		{Name: "failing", URL: failing.URL},
		{Name: "invalid", URL: "://bad"},
	}
	nodes := startTierANodes(t, "node-a")
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()

	data := r.buildRoutersData()
	if len(data.Routers) != 4 {
		t.Fatalf("expected local + 3 peers, got %d", len(data.Routers))
	}
	if data.GeneratedAt == 0 {
		t.Fatal("expected GeneratedAt to be set")
	}
	byName := map[string]RouterSnapshot{}
	for _, snapshot := range data.Routers {
		byName[snapshot.Name] = snapshot
	}
	if local := byName["router-1"]; !local.Local || local.Status == nil {
		t.Fatalf("unexpected local snapshot: %+v", local)
	}
	if got := byName["peer"]; got.Error != "" || got.Status == nil || got.Repositories == nil {
		t.Fatalf("unexpected healthy peer snapshot: %+v", got)
	}
	if got := byName["failing"]; got.Error != "unreachable" {
		t.Fatalf("failing peer error = %q, want unreachable", got.Error)
	}
	if got := byName["invalid"]; got.Error != "invalid router url" {
		t.Fatalf("invalid peer error = %q", got.Error)
	}

	// Without peers only the local snapshot is returned.
	cfgNoPeers := DefaultRouterConfig()
	cfgNoPeers.PeerRouters = nil
	r2 := NewRouter(cfgNoPeers, nil)
	defer r2.Close()
	if got := r2.buildRoutersData(); len(got.Routers) != 1 || got.Routers[0].Name != "local" {
		t.Fatalf("unexpected local-only routers data: %+v", got)
	}
}

func TestTierAQueryResultStreamFanoutMergesJSON(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	stream := &tierAQueryResultStream{ctx: context.Background()}
	if err := r.StreamQueryLogs(&pb.QueryLogsRequest{}, stream); err != nil {
		t.Fatalf("StreamQueryLogs: %v", err)
	}
	if len(stream.sent) != 2 {
		t.Fatalf("streamed %d items, want 2", len(stream.sent))
	}

	// QueryLogs merges the fan-out into a single JSON array.
	resp, err := r.QueryLogs(context.Background(), &pb.QueryLogsRequest{})
	if err != nil {
		t.Fatalf("QueryLogs: %v", err)
	}
	if !strings.HasPrefix(string(resp.GetResultsJson()), "[") {
		t.Fatalf("unexpected merged JSON: %s", resp.GetResultsJson())
	}

	// Traces fan out as well.
	traceResp, err := r.QueryTraces(context.Background(), &pb.QueryTracesRequest{})
	if err != nil {
		t.Fatalf("QueryTraces: %v", err)
	}
	if !strings.Contains(string(traceResp.GetResultsJson()), "node-a") {
		t.Fatalf("unexpected traces JSON: %s", traceResp.GetResultsJson())
	}

	// Metrics fan out.
	if _, err := r.QueryMetrics(context.Background(), &pb.QueryMetricsRequest{}); err != nil {
		t.Fatalf("QueryMetrics: %v", err)
	}
}

func TestTierAIngestTelemetryRouting(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	if resp, err := r.IngestLogs(context.Background(), &pb.IngestLogsRequest{ChunkId: "chunk-1"}); err != nil || !resp.GetOk() {
		t.Fatalf("IngestLogs: resp=%+v err=%v", resp, err)
	}
	if resp, err := r.IngestMetrics(context.Background(), &pb.IngestMetricsRequest{ChunkId: "chunk-2"}); err != nil || !resp.GetOk() {
		t.Fatalf("IngestMetrics: resp=%+v err=%v", resp, err)
	}
	if resp, err := r.IngestTraces(context.Background(), &pb.IngestTracesRequest{ChunkId: "chunk-3"}); err != nil || !resp.GetOk() {
		t.Fatalf("IngestTraces: resp=%+v err=%v", resp, err)
	}

	r.mu.Lock()
	for _, state := range r.nodes {
		state.info.Healthy = false
	}
	r.mu.Unlock()
	if _, err := r.IngestLogs(context.Background(), &pb.IngestLogsRequest{ChunkId: "chunk-1"}); err == nil {
		t.Fatal("expected no healthy nodes error")
	}
}
