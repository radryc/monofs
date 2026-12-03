package server

import (
	"context"
	"errors"
	"testing"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/sharding"
)

func TestForwardStreamErrorsTierA(t *testing.T) {
	t.Parallel()

	// Client creation failures.
	peer := &fakePeerClient{err: errors.New("peer down")}
	server := forwardingServer(t, peer)
	target := &sharding.Node{ID: "peer"}
	if err := server.forwardRead(&pb.ReadRequest{Path: "x"}, &fakeDataChunkServer{}, target); err == nil {
		t.Fatal("expected read client error")
	}
	if err := server.forwardReadDir(&pb.ReadDirRequest{Path: "x"}, &fakeDirEntryServer{}, target); err == nil {
		t.Fatal("expected readdir client error")
	}

	// Sending to the local client fails after a successful receive.
	peer = &fakePeerClient{chunks: []*pb.DataChunk{{Data: []byte("x")}}, entries: []*pb.DirEntry{{Name: "e"}}}
	server = forwardingServer(t, peer)
	if err := server.forwardRead(&pb.ReadRequest{Path: "x"}, &fakeDataChunkServer{sendErr: errors.New("send down")}, target); err == nil {
		t.Fatal("expected forwarded read send error")
	}
	if err := server.forwardReadDir(&pb.ReadDirRequest{Path: "x"}, &fakeDirEntryServer{sendErr: errors.New("send down")}, target); err == nil {
		t.Fatal("expected forwarded readdir send error")
	}

	// Missing peer connection.
	server = forwardingServer(t, nil)
	if err := server.forwardRead(&pb.ReadRequest{}, &fakeDataChunkServer{}, target); err == nil {
		t.Fatal("expected missing peer error")
	}
	if err := server.forwardReadDir(&pb.ReadDirRequest{}, &fakeDirEntryServer{}, target); err == nil {
		t.Fatal("expected missing peer error")
	}
	if client := server.getPeerClient("peer"); client != nil {
		t.Fatal("unexpected peer client")
	}
}

func TestStubCreateAndAccessTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stub := NewStubServer("stub", "addr", nil)
	if _, err := stub.Create(ctx, &pb.CreateRequest{ParentPath: "", Name: "new.txt"}); err != nil {
		t.Fatalf("stub create: %v", err)
	}
	if _, err := stub.Create(ctx, &pb.CreateRequest{ParentPath: "dir", Name: "new.txt"}); err != nil {
		t.Fatalf("stub create nested: %v", err)
	}

	var nilAC *AccessControl
	nilAC.SetAuditEmitter(nil)
	ac := NewAccessControl(AccessControlOptions{PolicyFile: "/missing"})
	ac.SetAuditEmitter(nil)
	ac.emitGRPCDecision(context.Background(), "/svc/Method", nil)
}
