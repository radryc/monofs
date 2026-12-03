package sharding

import (
	"testing"

	pb "github.com/radryc/monofs/api/proto"
)

func TestTierA_ProtoConversionsSkipNil(t *testing.T) {
	nodes := []*pb.NodeInfo{
		nil,
		{NodeId: "n1", Address: "a1", Weight: 3, Healthy: true},
		{NodeId: "n2", Address: "a2", Weight: 0, Healthy: false},
	}
	h := NewHRWFromProto(nodes)
	if h.NodeCount() != 2 {
		t.Fatalf("NodeCount = %d, want 2", h.NodeCount())
	}
	if got := h.GetNodeByID("n1"); got == nil || got.Address != "a1" || got.Weight != 3 || !got.Healthy {
		t.Fatalf("GetNodeByID(n1) = %+v", got)
	}

	h.UpdateNodesFromProto([]*pb.NodeInfo{nil, {NodeId: "n3", Address: "a3", Healthy: true}})
	if h.NodeCount() != 1 || h.GetNodeByID("n3") == nil {
		t.Fatalf("UpdateNodesFromProto = %+v", h.GetAllNodes())
	}
}

func TestTierA_UpdateNodeHealthFromProto(t *testing.T) {
	h := NewHRW([]Node{
		{ID: "n1", Address: "old1", Healthy: true},
		{ID: "n2", Address: "old2", Healthy: true},
	})

	// n1 updates in place; n2 is absent so it becomes unhealthy; n3 appends.
	h.UpdateNodeHealthFromProto([]*pb.NodeInfo{
		nil,
		{NodeId: "n1", Address: "new1", Weight: 7, Healthy: true},
		{NodeId: "n3", Address: "new3", Healthy: true},
		{NodeId: "n3", Address: "dup", Healthy: true}, // duplicate must not append twice
	})

	nodes := h.GetAllNodes()
	if len(nodes) != 3 {
		t.Fatalf("nodes = %+v, want 3", nodes)
	}
	if nodes[0].ID != "n1" || nodes[0].Address != "new1" || nodes[0].Weight != 7 || !nodes[0].Healthy {
		t.Fatalf("n1 not updated: %+v", nodes[0])
	}
	if nodes[1].ID != "n2" || nodes[1].Healthy {
		t.Fatalf("n2 should stay unhealthy: %+v", nodes[1])
	}
	if nodes[2].ID != "n3" || nodes[2].Address != "new3" {
		t.Fatalf("n3 not appended: %+v", nodes[2])
	}
}

func TestTierA_SetNodeHealth(t *testing.T) {
	h := NewHRW([]Node{{ID: "n1", Healthy: true}})
	if !h.SetNodeHealth("n1", false) {
		t.Fatal("SetNodeHealth should find n1")
	}
	if node := h.GetNodeByID("n1"); node == nil || node.Healthy {
		t.Fatalf("n1 should be unhealthy: %+v", node)
	}
	if h.SetNodeHealth("missing", true) {
		t.Fatal("SetNodeHealth should not find a missing node")
	}
}

func TestTierA_ComputeScoreZeroWeightIsOne(t *testing.T) {
	zero := NewHRW([]Node{{ID: "n1", Weight: 0, Healthy: true}})
	one := NewHRW([]Node{{ID: "n1", Weight: 1, Healthy: true}})
	if zero.computeScore("key", &zero.nodes[0]) != one.computeScore("key", &one.nodes[0]) {
		t.Fatal("weight 0 should behave like weight 1")
	}
}

func TestTierA_GetNodeReturnsCopy(t *testing.T) {
	h := NewHRW([]Node{{ID: "n1", Address: "addr", Healthy: true}})
	node := h.GetNode("key")
	if node == nil {
		t.Fatal("expected a node")
	}
	node.Address = "mutated"
	if got := h.GetNodeByID("n1"); got.Address != "addr" {
		t.Fatalf("GetNode leaked internal state: %+v", got)
	}
}
