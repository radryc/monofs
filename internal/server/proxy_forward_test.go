package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/sharding"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type fakePeerClient struct {
	pb.MonoFSClient
	lookupResp *pb.LookupResponse
	attrResp   *pb.GetAttrResponse
	chunks     []*pb.DataChunk
	entries    []*pb.DirEntry
	err        error
}

func (f *fakePeerClient) Lookup(context.Context, *pb.LookupRequest, ...grpc.CallOption) (*pb.LookupResponse, error) {
	return f.lookupResp, f.err
}

func (f *fakePeerClient) GetAttr(context.Context, *pb.GetAttrRequest, ...grpc.CallOption) (*pb.GetAttrResponse, error) {
	return f.attrResp, f.err
}

func (f *fakePeerClient) Read(context.Context, *pb.ReadRequest, ...grpc.CallOption) (pb.MonoFS_ReadClient, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &fakeReadClient{chunks: f.chunks}, nil
}

func (f *fakePeerClient) ReadDir(context.Context, *pb.ReadDirRequest, ...grpc.CallOption) (pb.MonoFS_ReadDirClient, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &fakeReadDirClient{entries: f.entries}, nil
}

type fakeReadClient struct {
	grpc.ServerStreamingClient[pb.DataChunk]
	chunks []*pb.DataChunk
	index  int
}

func (f *fakeReadClient) Recv() (*pb.DataChunk, error) {
	if f.index >= len(f.chunks) {
		return nil, io.EOF
	}
	chunk := f.chunks[f.index]
	f.index++
	return chunk, nil
}

type fakeReadDirClient struct {
	grpc.ServerStreamingClient[pb.DirEntry]
	entries []*pb.DirEntry
	index   int
}

func (f *fakeReadDirClient) Recv() (*pb.DirEntry, error) {
	if f.index >= len(f.entries) {
		return nil, io.EOF
	}
	entry := f.entries[f.index]
	f.index++
	return entry, nil
}

func forwardingServer(t *testing.T, client pb.MonoFSClient) *Server {
	t.Helper()
	s := &Server{
		nodeID:      "local",
		logger:      slog.Default(),
		rpcTimeout:  time.Second,
		peerClients: map[string]pb.MonoFSClient{},
	}
	if client != nil {
		s.peerClients["peer"] = client
	}
	return s
}

func TestForwardLookupAndGetAttr(t *testing.T) {
	t.Parallel()

	peer := &fakePeerClient{
		lookupResp: &pb.LookupResponse{Found: true, Ino: 7},
		attrResp:   &pb.GetAttrResponse{Found: true, Ino: 8},
	}
	s := forwardingServer(t, peer)
	target := &sharding.Node{ID: "peer"}

	lookup, err := s.forwardLookup(context.Background(), &pb.LookupRequest{ParentPath: "repo"}, target)
	if err != nil || !lookup.Found || lookup.Ino != 7 {
		t.Fatalf("forwardLookup = %+v, %v", lookup, err)
	}
	attr, err := s.forwardGetAttr(context.Background(), &pb.GetAttrRequest{Path: "repo"}, target)
	if err != nil || !attr.Found || attr.Ino != 8 {
		t.Fatalf("forwardGetAttr = %+v, %v", attr, err)
	}

	if _, err := s.forwardLookup(context.Background(), &pb.LookupRequest{}, &sharding.Node{ID: "missing"}); err == nil {
		t.Fatal("forwardLookup accepted a missing peer")
	}
	if _, err := s.forwardGetAttr(context.Background(), &pb.GetAttrRequest{}, &sharding.Node{ID: "missing"}); err == nil {
		t.Fatal("forwardGetAttr accepted a missing peer")
	}

	peer.err = errors.New("peer down")
	if _, err := s.forwardLookup(context.Background(), &pb.LookupRequest{}, target); err == nil {
		t.Fatal("forwardLookup swallowed the peer error")
	}
	if _, err := s.forwardGetAttr(context.Background(), &pb.GetAttrRequest{}, target); err == nil {
		t.Fatal("forwardGetAttr swallowed the peer error")
	}
}

func TestForwardReadAndReadDir(t *testing.T) {
	t.Parallel()

	peer := &fakePeerClient{
		chunks:  []*pb.DataChunk{{Offset: 0, Data: []byte("a")}, {Offset: 1, Data: []byte("b")}},
		entries: []*pb.DirEntry{{Name: "one"}, {Name: "two"}},
	}
	s := forwardingServer(t, peer)
	target := &sharding.Node{ID: "peer"}

	readStream := &mockReadStream{}
	if err := s.forwardRead(&pb.ReadRequest{Path: "repo/file"}, readStream, target); err != nil {
		t.Fatalf("forwardRead: %v", err)
	}
	if len(readStream.chunks) != 2 || string(readStream.chunks[1].Data) != "b" {
		t.Fatalf("read chunks = %+v", readStream.chunks)
	}

	dirStream := &mockReadDirStream{}
	if err := s.forwardReadDir(&pb.ReadDirRequest{Path: "repo"}, dirStream, target); err != nil {
		t.Fatalf("forwardReadDir: %v", err)
	}
	if len(dirStream.entries) != 2 || dirStream.entries[0].Name != "one" {
		t.Fatalf("dir entries = %+v", dirStream.entries)
	}

	if err := s.forwardRead(&pb.ReadRequest{}, &mockReadStream{}, &sharding.Node{ID: "missing"}); err == nil {
		t.Fatal("forwardRead accepted a missing peer")
	}
	if err := s.forwardReadDir(&pb.ReadDirRequest{}, &mockReadDirStream{}, &sharding.Node{ID: "missing"}); err == nil {
		t.Fatal("forwardReadDir accepted a missing peer")
	}

	peer.err = errors.New("peer down")
	if err := s.forwardRead(&pb.ReadRequest{}, &mockReadStream{}, target); err == nil {
		t.Fatal("forwardRead swallowed the peer error")
	}
	if err := s.forwardReadDir(&pb.ReadDirRequest{}, &mockReadDirStream{}, target); err == nil {
		t.Fatal("forwardReadDir swallowed the peer error")
	}
}

func TestForwardingMarkerAndMetadata(t *testing.T) {
	t.Parallel()

	if isAlreadyForwarded(context.Background()) {
		t.Fatal("plain context marked as forwarded")
	}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-monofs-forwarded", "node"))
	if !isAlreadyForwarded(ctx) {
		t.Fatal("forwarding marker not detected")
	}
	out := withForwardingMarker(context.Background(), "node")
	md, ok := metadata.FromOutgoingContext(out)
	if !ok || len(md.Get("x-monofs-forwarded")) != 1 {
		t.Fatalf("outgoing metadata = %v", md)
	}
}
