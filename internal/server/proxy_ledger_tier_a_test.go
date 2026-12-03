package server

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/sharding"
	"google.golang.org/grpc"
)

type routerStub struct {
	pb.MonoFSRouterServer
	mu     sync.Mutex
	resp   *pb.ClusterInfoResponse
	err    error
	calls  int
	onCall func()
}

func (r *routerStub) GetClusterInfo(context.Context, *pb.ClusterInfoRequest) (*pb.ClusterInfoResponse, error) {
	r.mu.Lock()
	r.calls++
	resp, err, hook := r.resp, r.err, r.onCall
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
	return resp, err
}

func (r *routerStub) set(resp *pb.ClusterInfoResponse, err error) {
	r.mu.Lock()
	r.resp, r.err = resp, err
	r.mu.Unlock()
}

func startRouterStub(t *testing.T, stub *routerStub) (string, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := grpc.NewServer()
	pb.RegisterMonoFSRouterServer(grpcServer, stub)
	go func() { _ = grpcServer.Serve(listener) }()
	return listener.Addr().String(), func() { grpcServer.Stop() }
}

func TestLedgerRPCsTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := newDirectoryTestServer(t)

	if resp, err := server.AppendLedgerEntries(ctx, nil); err != nil || !resp.GetSuccess() {
		t.Fatalf("nil append = %+v, %v", resp, err)
	}

	commit1 := &pb.LocalCommit{TimestampUnix: 0}
	commit2 := &pb.LocalCommit{TimestampUnix: 123}
	outcome1 := &pb.PushOutcome{TimestampUnix: 0}
	outcome2 := &pb.PushOutcome{TimestampUnix: 456}
	refresh1 := &pb.RefreshEvent{TimestampUnix: 0}
	refresh2 := &pb.RefreshEvent{TimestampUnix: 789}
	resp, err := server.AppendLedgerEntries(ctx, &pb.AppendLedgerEntriesRequest{
		Commits:       []*pb.LocalCommit{commit1, nil, commit2},
		PushOutcomes:  []*pb.PushOutcome{outcome1, nil, outcome2},
		RefreshEvents: []*pb.RefreshEvent{refresh1, nil, refresh2},
	})
	if err != nil || resp.GetAccepted() != 6 {
		t.Fatalf("append = %+v, %v", resp, err)
	}
	if commit1.GetTimestampUnix() <= 0 || outcome1.GetTimestampUnix() <= 0 || refresh1.GetTimestampUnix() <= 0 {
		t.Fatal("zero timestamps were not defaulted")
	}

	if resp, err := server.QueryLedger(ctx, nil); err != nil || resp == nil {
		t.Fatalf("nil query = %+v, %v", resp, err)
	}
	if resp, err := server.QueryLedger(ctx, &pb.QueryLedgerRequest{}); err != nil || resp == nil {
		t.Fatalf("empty query = %+v, %v", resp, err)
	}
}

func TestProxyForwardingTierA(t *testing.T) {
	// No t.Parallel: this test binds a local listener and inspects shared state.
	stub := &routerStub{}
	addr, stop := startRouterStub(t, stub)
	defer stop()

	nodes := []*pb.NodeInfo{
		{NodeId: "self", Address: addr, Weight: 1, Healthy: true},
		{NodeId: "peer-1", Address: addr, Weight: 1, Healthy: true},
		{NodeId: "peer-2", Address: addr, Weight: 1, Healthy: true},
	}
	stub.set(&pb.ClusterInfoResponse{Version: 1, Nodes: nodes}, nil)

	server := newDirectoryTestServer(t)
	server.nodeID = "self"

	if err := server.EnableForwarding("", time.Hour); err == nil {
		t.Fatal("expected missing router address error")
	}
	if err := server.EnableForwarding(addr, time.Hour); err != nil {
		t.Fatalf("EnableForwarding: %v", err)
	}
	t.Cleanup(server.DisableForwarding)

	if server.hrw == nil {
		t.Fatal("HRW not initialized")
	}
	if server.clusterVersion.Load() != 1 {
		t.Fatalf("cluster version = %d", server.clusterVersion.Load())
	}
	if len(server.peerClients) != 2 {
		t.Fatalf("peers = %d", len(server.peerClients))
	}

	// Routing helpers.
	if node := server.getTargetNode("storage", "file"); node == nil {
		t.Fatal("expected a target node")
	}
	if node := server.getTargetNode("storage", ""); node == nil {
		t.Fatal("expected a target node for the storage key")
	}
	if !server.isNodeHealthy("peer-1") {
		t.Fatal("peer should be healthy")
	}
	if server.isNodeHealthy("missing") {
		t.Fatal("missing node reported healthy")
	}
	if backups := server.getBackupNodes("storage", "file"); len(backups) == 0 {
		t.Fatal("expected backup nodes")
	}

	// Same version short-circuits.
	if err := server.refreshTopology(); err != nil {
		t.Fatal(err)
	}
	// A version bump with fewer nodes removes stale peer connections and
	// updates health in place.
	stub.set(&pb.ClusterInfoResponse{Version: 2, Nodes: []*pb.NodeInfo{
		{NodeId: "self", Address: addr, Healthy: true},
		{NodeId: "peer-1", Address: addr, Healthy: false},
	}}, nil)
	if err := server.refreshTopology(); err != nil {
		t.Fatal(err)
	}
	if _, ok := server.peerClients["peer-2"]; ok {
		t.Fatal("stale peer was not removed")
	}
	if server.isNodeHealthy("peer-1") {
		t.Fatal("unhealthy peer still reported healthy")
	}
	if server.getBackupNodes("storage", "file") != nil {
		t.Fatal("unhealthy peers should not be backups")
	}
	if server.getTargetNode("storage", "file") == nil {
		t.Fatal("self should still be a target")
	}

	// Router errors are surfaced.
	stub.set(nil, errors.New("router down"))
	if err := server.refreshTopology(); err == nil {
		t.Fatal("expected topology error")
	}
}

func TestProxyHelpersDisabledTierA(t *testing.T) {
	t.Parallel()
	server := &Server{}
	if node := server.getTargetNode("s", "f"); node != nil {
		t.Fatalf("disabled target = %+v", node)
	}
	if server.isNodeHealthy("node") {
		t.Fatal("nil HRW reported healthy")
	}
	if backups := server.getBackupNodes("s", "f"); backups != nil {
		t.Fatalf("disabled backups = %+v", backups)
	}
	// Disabling an already-disabled server is a no-op.
	server.DisableForwarding()

	// A single-node HRW has no backups.
	server.enableForwarding = true
	server.hrw = sharding.NewHRW([]sharding.Node{{ID: "one", Healthy: true}})
	if backups := server.getBackupNodes("s", "f"); backups != nil {
		t.Fatalf("single-node backups = %+v", backups)
	}
	if node := server.getTargetNode("s", "f"); node == nil {
		t.Fatal("single-node target missing")
	}
}

func TestProxyRefreshLoopTierA(t *testing.T) {
	stub := &routerStub{}
	addr, stop := startRouterStub(t, stub)
	defer stop()
	stub.set(&pb.ClusterInfoResponse{Version: 1, Nodes: []*pb.NodeInfo{{NodeId: "self", Address: addr, Healthy: true}}}, nil)

	server := newDirectoryTestServer(t)
	server.nodeID = "self"
	if err := server.EnableForwarding(addr, 10*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	// Let the background loop run at least once.
	time.Sleep(50 * time.Millisecond)
	server.DisableForwarding()
	if server.enableForwarding {
		t.Fatal("forwarding still enabled")
	}
	if server.stopRefresh == nil {
		t.Fatal("stop channel cleared")
	}
}
