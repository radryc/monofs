package router

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/router/pipeline"
	"github.com/radryc/monofs/pkg/authz"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestTierAQueryResultItemValid(t *testing.T) {
	cases := []struct {
		item *pb.QueryResultItem
		want bool
	}{
		{&pb.QueryResultItem{}, false},
		{&pb.QueryResultItem{ItemJson: []byte(`{"a":1}`)}, true},
		{&pb.QueryResultItem{ItemJson: []byte("{bad")}, false},
		{&pb.QueryResultItem{ItemsJson: [][]byte{[]byte(`{"a":1}`), []byte(`{"b":2}`)}}, true},
		{&pb.QueryResultItem{ItemsJson: [][]byte{[]byte("{bad")}}, false},
	}
	for i, tt := range cases {
		if got := queryResultItemValid(tt.item); got != tt.want {
			t.Errorf("case %d = %v, want %v", i, got, tt.want)
		}
	}
}

func TestTierAQueryOneNodeHelpers(t *testing.T) {
	cfg := DefaultRouterConfig()
	cfg.SpanEngine = "clickhouse"
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()

	if _, err := r.queryLogsOneNode(context.Background(), &pb.QueryLogsRequest{}); err != nil {
		t.Fatalf("queryLogsOneNode: %v", err)
	}
	if _, err := r.queryMetricsOneNode(context.Background(), &pb.QueryMetricsRequest{}); err != nil {
		t.Fatalf("queryMetricsOneNode: %v", err)
	}
	if _, err := r.queryTracesOneNode(context.Background(), &pb.QueryTracesRequest{}); err != nil {
		t.Fatalf("queryTracesOneNode: %v", err)
	}

	// First node fails, second answers.
	nodes[0].failWith("QueryLogs", errors.New("boom"))
	if _, err := r.queryLogsOneNode(context.Background(), &pb.QueryLogsRequest{}); err != nil {
		t.Fatalf("fallback queryLogsOneNode: %v", err)
	}
	nodes[1].failWith("QueryLogs", errors.New("boom"))
	if _, err := r.queryLogsOneNode(context.Background(), &pb.QueryLogsRequest{}); err == nil {
		t.Fatal("expected all-node failure")
	}

	// No nodes.
	r.mu.Lock()
	for _, state := range r.nodes {
		state.info.Healthy = false
	}
	r.mu.Unlock()
	if _, err := r.queryLogsOneNode(context.Background(), &pb.QueryLogsRequest{}); err == nil {
		t.Fatal("expected no-nodes error")
	}
	if _, err := r.queryMetricsOneNode(context.Background(), &pb.QueryMetricsRequest{}); err == nil {
		t.Fatal("expected no-nodes error")
	}
	if _, err := r.queryTracesOneNode(context.Background(), &pb.QueryTracesRequest{}); err == nil {
		t.Fatal("expected no-nodes error")
	}
}

func TestTierASetRegistryAddrAndAutoPushStart(t *testing.T) {
	cfg := DefaultRouterConfig()
	r := NewRouter(cfg, nil)
	defer r.Close()
	r.SetRegistryAddr("registry:9000")
	r.SetRegistryAddr("")

	// Auto-push disabled: no worker.
	r.startAutoPushWorker()
	if r.autoPushWorker != nil {
		t.Fatal("disabled auto-push should not start")
	}

	cfg2 := DefaultRouterConfig()
	cfg2.AutoPushEnabled = true
	cfg2.AutoPushInterval = time.Hour
	r2 := NewRouter(cfg2, nil)
	defer r2.Close()
	r2.startAutoPushWorker()
	if r2.autoPushWorker == nil {
		t.Fatal("expected an auto-push worker")
	}
}

func TestTierASetLeaseHeldAndFlowLabels(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	watcher := newAutoRefreshWorker(r, time.Minute, 1, r.logger)
	watcher.setLeaseHeld(true)
	watcher.mu.Lock()
	held := watcher.leaseHeld
	watcher.mu.Unlock()
	if !held {
		t.Fatal("expected lease held")
	}
	watcher.setLeaseHeld(false)

	for _, path := range []string{"/partitions/genomics/intents/a.yaml", "/partitions/genomics/scans/b.yaml", "/.pipelines/ci.yml", "/"} {
		partition, intent, kind := guardianFlowMetricLabels(path)
		if kind == "" && partition == "" && intent == "" && path != "/" {
			t.Errorf("labels for %q were empty", path)
		}
	}

	resolver := authz.NewOwnershipResolver(tierAOwnersSource{owners: &authz.OwnersFile{Version: 1}}, nil)
	r.ConfigureOwnership(resolver)
	if r.mergeRequests == nil {
		t.Fatal("ConfigureOwnership should install the merge request store")
	}
}

func TestTierARefreshGuardianKVSStatuses(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	nodes[0].info = &pb.NodeInfoResponse{
		NodeId: "node-a",
		Kvs:    &pb.KVSNodeStatus{Enabled: true, Healthy: true, Mode: "raft", Role: "leader", LeaderId: "node-a"},
	}
	nodes[1].failWith("GetNodeInfo", status.Error(codes.Unavailable, "connection refused"))
	r.refreshGuardianKVSStatuses(context.Background())

	r.mu.RLock()
	kvs := r.nodes["node-a"].kvsStatus
	failed := r.nodes["node-b"].guardianFailedUntil
	r.mu.RUnlock()
	if kvs == nil || kvs.GetRole() != "leader" {
		t.Fatalf("kvs status = %+v", kvs)
	}
	if failed.IsZero() {
		t.Fatal("transport failure should quarantine the node")
	}
}

func TestTierANativeContextErrors(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := r.NativeReadDir(ctx, "/dir"); err == nil {
		t.Fatal("expected canceled readdir error")
	}
	if _, err := r.NativeRead(ctx, "github.com/acme/repo/a.txt", 0, 0); err == nil {
		t.Fatal("expected no-target read error")
	}
	if _, err := r.NativeStatFS(ctx); err == nil {
		t.Fatal("expected canceled statfs error")
	}
	if _, err := r.NativeMountInfo(ctx); err == nil {
		t.Fatal("expected canceled mount error")
	}
}

func TestTierABuildRepositoriesDataSkipsStaleNodes(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	nodes[0].setRepo(tierAStorageID("github.com/acme/skip"), "github.com/acme/skip", "https://github.com/acme/skip")

	cfg := DefaultRouterConfig()
	cfg.UnhealthyThreshold = time.Second
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	r.nodes["node-a"].lastSeen = time.Now().Add(-time.Hour)

	data := r.buildRepositoriesData()
	for _, repo := range data.Repositories {
		if repo["repo_id"] == "github.com/acme/skip" {
			t.Fatal("stale node data should be skipped")
		}
	}
}

func TestTierABuildRoutersDataPartialPeerFailures(t *testing.T) {
	statusOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/api/status":
			_ = json.NewEncoder(w).Encode(StatusData{Nodes: []map[string]interface{}{{"id": "n"}}})
		default:
			http.Error(w, "no", http.StatusInternalServerError)
		}
	}))
	defer statusOK.Close()
	reposOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/api/repositories":
			_ = json.NewEncoder(w).Encode(RepositoriesData{})
		default:
			http.Error(w, "no", http.StatusInternalServerError)
		}
	}))
	defer reposOK.Close()

	cfg := DefaultRouterConfig()
	cfg.PeerRouters = []RouterPeer{{Name: "status-only", URL: statusOK.URL}, {Name: "repos-only", URL: reposOK.URL}}
	r := NewRouter(cfg, nil)
	defer r.Close()

	data := r.buildRoutersData()
	byName := map[string]RouterSnapshot{}
	for _, snapshot := range data.Routers {
		byName[snapshot.Name] = snapshot
	}
	if got := byName["status-only"]; got.Error != "repositories unavailable" {
		t.Fatalf("status-only error = %q", got.Error)
	}
	if got := byName["repos-only"]; got.Error != "status unavailable" {
		t.Fatalf("repos-only error = %q", got.Error)
	}
}

func TestTierAGetNodeForFileRebalanceFallbacks(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	r, _, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	storageID := "repo-fallback"
	r.ingestedRepos[storageID] = &ingestedRepo{
		repoID: "github.com/acme/x", topologyVersion: 1, targetTopology: 2,
		rebalanceState: RebalanceStateRebalancing,
	}
	// Old topology maps to node-a, new topology maps to node-b.
	r.topologySnapshots[1] = shardingNode("node-a")
	r.topologySnapshots[2] = shardingNode("node-b")

	// New node unhealthy: falls back to the old node.
	r.mu.Lock()
	r.nodes["node-b"].info.Healthy = false
	r.mu.Unlock()
	resp, err := r.GetNodeForFile(context.Background(), &pb.GetNodeForFileRequest{StorageId: storageID, FilePath: "a"})
	if err != nil {
		t.Fatalf("fallback GetNodeForFile: %v", err)
	}
	if resp.GetNodeId() != "node-a" {
		t.Fatalf("node = %q, want node-a", resp.GetNodeId())
	}
}

func TestTierACleanupStaleClientsAlreadyStale(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	now := time.Now()
	r.clients["already-stale"] = &clientState{
		info:          &pb.ClientInfo{ClientId: "already-stale", State: pb.ClientState_CLIENT_STALE},
		lastHeartbeat: now.Add(-2 * time.Minute),
	}
	r.cleanupStaleClientsOnce(time.Minute, 5*time.Minute)
	if _, ok := r.clients["already-stale"]; !ok {
		t.Fatal("stale client should not be removed before the remove threshold")
	}
}

func TestTierAHandlePipelineRunTriggerInvalidBody(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	cfg := DefaultRouterConfig()
	cfg.GuardianStateDir = t.TempDir()
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	r.initPipeline(r.logger)
	parsed, err := pipeline.ParseConfig([]byte(tierAPipelineYAML))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	r.pipelineOrchestrator.RegisterPipeline(parsed)

	rec := serveTierAHandler(r.handlePipelinesAPI, http.MethodPost, "/api/pipelines/server-ci/run", "{bad json", nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("invalid body status = %d body=%s", rec.Code, rec.Body.String())
	}
}
