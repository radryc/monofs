package server

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/metastore"
	"github.com/radryc/monofs/internal/sharding"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func enablePeerForwarding(s *Server, peer *fakePeerClient) {
	s.hrw = sharding.NewHRW([]sharding.Node{{ID: "peer", Healthy: true}})
	s.enableForwarding = true
	s.peerClients = map[string]pb.MonoFSClient{"peer": peer}
}

func TestFSForwardingDecisionsTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := newFSTestServer(t)
	peer := &fakePeerClient{
		lookupResp: &pb.LookupResponse{Found: true, Ino: 7},
		attrResp:   &pb.GetAttrResponse{Found: true, Ino: 8},
		chunks:     []*pb.DataChunk{{Data: []byte("peer-data")}},
		entries:    []*pb.DirEntry{{Name: "peer-entry"}},
	}
	enablePeerForwarding(server, peer)

	// Lookup of a path with no local metadata forwards to the peer.
	lookup, err := server.Lookup(ctx, &pb.LookupRequest{ParentPath: "repo/docs/missing.txt"})
	if err != nil || !lookup.GetFound() || lookup.GetIno() != 7 {
		t.Fatalf("forwarded lookup = %+v, %v", lookup, err)
	}
	attr, err := server.GetAttr(ctx, &pb.GetAttrRequest{Path: "repo/docs/missing.txt"})
	if err != nil || !attr.GetFound() || attr.GetIno() != 8 {
		t.Fatalf("forwarded attr = %+v, %v", attr, err)
	}

	// Read forwards when metadata is missing.
	stream := &fakeDataChunkServer{}
	if err := server.Read(&pb.ReadRequest{Path: "repo/docs/missing.txt"}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.chunks) != 1 || string(stream.chunks[0].GetData()) != "peer-data" {
		t.Fatalf("forwarded read = %+v", stream.chunks)
	}

	// ReadDir forwards an empty, unowned directory.
	dirStream := &fakeDirEntryServer{}
	if err := server.ReadDir(&pb.ReadDirRequest{Path: "repo/docs/empty"}, dirStream); err != nil {
		t.Fatal(err)
	}
	if len(dirStream.entries) != 1 || dirStream.entries[0].GetName() != "peer-entry" {
		t.Fatalf("forwarded readdir = %+v", dirStream.entries)
	}

	// Already-forwarded requests must not loop.
	loopCtx := metadata.NewIncomingContext(ctx, metadata.Pairs("x-monofs-forwarded", "node"))
	if resp, err := server.Lookup(loopCtx, &pb.LookupRequest{ParentPath: "repo/docs/missing.txt"}); err != nil || resp.GetFound() {
		t.Fatalf("loop lookup = %+v, %v", resp, err)
	}
	if resp, err := server.GetAttr(loopCtx, &pb.GetAttrRequest{Path: "repo/docs/missing.txt"}); err != nil || resp.GetFound() {
		t.Fatalf("loop attr = %+v, %v", resp, err)
	}
	loopStream := &fakeDataChunkServer{ctx: loopCtx}
	if err := server.Read(&pb.ReadRequest{Path: "repo/docs/missing.txt"}, loopStream); status.Code(err) != codes.NotFound {
		t.Fatalf("loop read = %v", err)
	}
}

func TestReadBlobBranchesTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := newFSTestServer(t)

	// Successful blob read with a prefetch hit.
	server.SetBlobFetcher(&fakeBlobFetcher{content: []byte("hello world"), prefetched: true})
	stream := &fakeDataChunkServer{}
	if err := server.Read(&pb.ReadRequest{Path: "repo/docs/a.txt", Offset: -5, Size: 5}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.chunks) != 1 || string(stream.chunks[0].GetData()) != "hello" {
		t.Fatalf("read chunks = %+v", stream.chunks)
	}
	if hits, _ := server.GetPrefetchStats(); hits == 0 {
		t.Fatal("prefetch hit not counted")
	}

	// Large content is chunked.
	server.SetBlobFetcher(&fakeBlobFetcher{content: make([]byte, 130*1024)})
	stream = &fakeDataChunkServer{}
	if err := server.Read(&pb.ReadRequest{Path: "repo/docs/a.txt"}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.chunks) != 3 {
		t.Fatalf("chunk count = %d", len(stream.chunks))
	}
	// Send failures propagate.
	if err := server.Read(&pb.ReadRequest{Path: "repo/docs/a.txt"}, &fakeDataChunkServer{sendErr: errors.New("down")}); err == nil {
		t.Fatal("expected send error")
	}

	// Empty-content blobs stream nothing.
	stream = &fakeDataChunkServer{}
	if err := server.Read(&pb.ReadRequest{Path: "repo/docs/empty.txt"}, stream); err != nil || len(stream.chunks) != 0 {
		t.Fatalf("empty read = %+v, %v", stream.chunks, err)
	}

	// No fetcher configured.
	server.SetBlobFetcher(nil)
	if err := server.Read(&pb.ReadRequest{Path: "repo/docs/a.txt"}, &fakeDataChunkServer{}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("missing fetcher = %v", err)
	}

	// Negative cache short-circuits.
	server.SetBlobFetcher(&fakeBlobFetcher{content: []byte("x")})
	server.markBlobNegative("hash-a")
	if err := server.Read(&pb.ReadRequest{Path: "repo/docs/a.txt"}, &fakeDataChunkServer{}); status.Code(err) != codes.NotFound {
		t.Fatalf("negative cache = %v", err)
	}

	// Fetcher errors: not-found is cached, other failures map to Unavailable.
	notFoundHash := "1111111111111111111111111111111111111111111111111111111111111111"
	if _, err := server.RegisterRepository(ctx, &pb.RegisterRepositoryRequest{StorageId: "read-repo", DisplayPath: "read/repo", Source: "src"}); err != nil {
		t.Fatal(err)
	}
	if _, err := server.IngestFile(ctx, &pb.IngestFileRequest{
		Metadata: &pb.FileMetadata{StorageId: "read-repo", DisplayPath: "read/repo", Path: "f.txt", Size: 1, Mtime: 1, Mode: 0o644, BlobHash: notFoundHash},
	}); err != nil {
		t.Fatal(err)
	}
	server.SetBlobFetcher(&fakeBlobFetcher{err: errors.New("blob not found: missing")})
	if err := server.Read(&pb.ReadRequest{Path: "read/repo/f.txt"}, &fakeDataChunkServer{}); status.Code(err) != codes.NotFound {
		t.Fatalf("miss error = %v", err)
	}
	if !server.blobIsNegative(notFoundHash) {
		t.Fatal("missed blob not neg-cached")
	}
	server.SetBlobFetcher(&fakeBlobFetcher{err: errors.New("network down")})
	otherHash := "2222222222222222222222222222222222222222222222222222222222222222"
	if _, err := server.IngestFile(ctx, &pb.IngestFileRequest{
		Metadata: &pb.FileMetadata{StorageId: "read-repo", DisplayPath: "read/repo", Path: "g.txt", Size: 1, Mtime: 1, Mode: 0o644, BlobHash: otherHash},
	}); err != nil {
		t.Fatal(err)
	}
	if err := server.Read(&pb.ReadRequest{Path: "read/repo/g.txt"}, &fakeDataChunkServer{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("fetch error = %v", err)
	}
}

func TestReadFailoverCacheTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := newDirectoryTestServer(t)
	registerTestRepo(t, server, "fail", "fail/pkg", "source", "", "")

	stored, _ := json.Marshal(storedMetadata{StorageID: "fail", FilePath: "file.txt", Size: 5, Mode: 0o644, BlobHash: "abcdef", DisplayPath: "fail/pkg"})
	if err := server.db.Update(func(tx metastore.Tx) error {
		return tx.Put(bucketReplicaFiles, makeReplicaKey("fail", "file.txt", "failed-node"), stored, 0)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := server.SyncMetadataFromNode(ctx, &pb.SyncMetadataFromNodeRequest{
		SourceNodeId: "failed-node",
		Files:        []*pb.FileInfo{{StorageId: "fail", FilePath: "file.txt"}},
	}); err != nil {
		t.Fatal(err)
	}

	server.SetBlobFetcher(&fakeBlobFetcher{content: []byte("hello")})
	stream := &fakeDataChunkServer{}
	if err := server.Read(&pb.ReadRequest{Path: "fail/pkg/file.txt"}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.chunks) != 1 || string(stream.chunks[0].GetData()) != "hello" {
		t.Fatalf("failover read = %+v", stream.chunks)
	}
	_ = time.Now
}
