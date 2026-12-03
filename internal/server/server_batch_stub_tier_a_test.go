package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	pb "github.com/radryc/monofs/api/proto"
)

func TestIngestFileBatchBackendsTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := newKVSTestServer(t, &fakeKVSStore{})
	registerTestRepo(t, server, "s-cfg", "cfg/product", "source", "", "cfg")
	server.SetCfgStore(&fakeCfgStore{})

	// Empty batch is a no-op.
	if resp, err := server.IngestFileBatch(ctx, &pb.IngestFileBatchRequest{}); err != nil || resp.GetFilesIngested() != 0 {
		t.Fatalf("empty batch = %+v, %v", resp, err)
	}

	// KVS batch success and failure.
	resp, err := server.IngestFileBatch(ctx, &pb.IngestFileBatchRequest{
		StorageId: "s-kvs", DisplayPath: "kvs/product",
		Files: []*pb.FileMetadata{{Path: "a.txt", InlineContent: []byte("x")}},
	})
	if err != nil || !resp.GetSuccess() || resp.GetFilesIngested() != 1 {
		t.Fatalf("kvs batch = %+v, %v", resp, err)
	}
	server.SetKVSStore(&fakeKVSStore{upsertErr: errors.New("upsert down")})
	if resp, err := server.IngestFileBatch(ctx, &pb.IngestFileBatchRequest{
		StorageId: "s-kvs", DisplayPath: "kvs/product",
		Files: []*pb.FileMetadata{{Path: "b.txt", InlineContent: []byte("x")}},
	}); err == nil || resp.GetSuccess() {
		t.Fatalf("kvs batch error = %+v, %v", resp, err)
	}

	// Cfg batch success (with SetCurrent) and failure.
	server.SetCfgStore(&fakeCfgStore{})
	resp, err = server.IngestFileBatch(ctx, &pb.IngestFileBatchRequest{
		StorageId: "s-cfg", DisplayPath: "cfg/product",
		Files: []*pb.FileMetadata{{
			Path: "abc123/app.yaml", InlineContent: []byte("a: 1"),
			BackendMetadata: map[string]string{"cfg_set_current": "true"},
		}},
	})
	if err != nil || !resp.GetSuccess() || resp.GetFilesIngested() != 1 {
		t.Fatalf("cfg batch = %+v, %v", resp, err)
	}
	server.SetCfgStore(&fakeCfgStore{pushErr: errors.New("push down")})
	if resp, err := server.IngestFileBatch(ctx, &pb.IngestFileBatchRequest{
		StorageId: "s-cfg", DisplayPath: "cfg/product",
		Files: []*pb.FileMetadata{{Path: "def456/app.yaml", InlineContent: []byte("a: 2")}},
	}); err == nil || resp.GetSuccess() {
		t.Fatalf("cfg batch error = %+v, %v", resp, err)
	}

	// Dir-hint-only entries take the regular path and update indexes.
	plain := newFSTestServer(t)
	resp, err = plain.IngestFileBatch(ctx, &pb.IngestFileBatchRequest{
		StorageId: "fs-storage", DisplayPath: "repo", Source: "test",
		Files: []*pb.FileMetadata{
			{Path: "docs/sub", Mode: 0o755, BackendMetadata: map[string]string{"dir_hint": "true", "file_type": "1"}},
			{Path: "docs/sub/new.txt", Mode: 0o644, Size: 1, Mtime: 1, BlobHash: "hash-new"},
		},
	})
	if err != nil || !resp.GetSuccess() || resp.GetFilesIngested() != 1 {
		t.Fatalf("dir hint batch = %+v, %v", resp, err)
	}
}

func TestIngestFileSingleBackendsTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := newKVSTestServer(t, &fakeKVSStore{})
	registerTestRepo(t, server, "s-cfg", "cfg/product", "source", "", "cfg")
	server.SetCfgStore(&fakeCfgStore{})

	// Missing identifiers.
	if _, err := server.IngestFile(ctx, &pb.IngestFileRequest{Metadata: &pb.FileMetadata{}}); err == nil {
		t.Fatal("expected missing identifiers error")
	}

	// KVS-backed single file.
	resp, err := server.IngestFile(ctx, &pb.IngestFileRequest{Metadata: &pb.FileMetadata{
		StorageId: "s-kvs", DisplayPath: "kvs/product", Path: "single.txt", InlineContent: []byte("x"),
	}})
	if err != nil || !resp.GetSuccess() {
		t.Fatalf("kvs ingest = %+v, %v", resp, err)
	}
	// Cfg-backed single file.
	resp, err = server.IngestFile(ctx, &pb.IngestFileRequest{Metadata: &pb.FileMetadata{
		StorageId: "s-cfg", DisplayPath: "cfg/product", Path: "sha1/file.yaml", InlineContent: []byte("x"),
	}})
	if err != nil || !resp.GetSuccess() {
		t.Fatalf("cfg ingest = %+v, %v", resp, err)
	}
	// KVS ingest errors propagate.
	server.SetKVSStore(&fakeKVSStore{upsertErr: errors.New("down")})
	if resp, err := server.IngestFile(ctx, &pb.IngestFileRequest{Metadata: &pb.FileMetadata{
		StorageId: "s-kvs", DisplayPath: "kvs/product", Path: "err.txt", InlineContent: []byte("x"),
	}}); err == nil || resp.GetSuccess() {
		t.Fatalf("kvs ingest error = %+v, %v", resp, err)
	}

	// Re-ingesting an owned file exercises the update branch.
	plain := newFSTestServer(t)
	for i := 0; i < 2; i++ {
		if _, err := plain.IngestFile(ctx, &pb.IngestFileRequest{Metadata: &pb.FileMetadata{
			StorageId: "fs-storage", DisplayPath: "repo", Path: "root.txt", Size: 3, Mtime: 1000, Mode: 0o644, BlobHash: "hash-root",
		}}); err != nil {
			t.Fatalf("re-ingest %d: %v", i, err)
		}
	}
}

func TestStubServerBranchesTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stub := NewStubServer("stub", "addr", slog.New(slog.NewTextHandler(io.Discard, nil)))

	// Lookup by parent/name and by direct path.
	if resp, err := stub.Lookup(ctx, &pb.LookupRequest{ParentPath: "src", Name: "main.go"}); err != nil || !resp.GetFound() {
		t.Fatalf("lookup name = %+v, %v", resp, err)
	}
	if resp, err := stub.Lookup(ctx, &pb.LookupRequest{Name: "README.md"}); err != nil || !resp.GetFound() {
		t.Fatalf("lookup direct = %+v, %v", resp, err)
	}
	if resp, err := stub.Lookup(ctx, &pb.LookupRequest{ParentPath: "missing"}); err != nil || resp.GetFound() {
		t.Fatalf("lookup missing = %+v, %v", resp, err)
	}

	// GetAttr for files, directories and misses.
	if resp, err := stub.GetAttr(ctx, &pb.GetAttrRequest{Path: "src"}); err != nil || !resp.GetFound() || resp.GetNlink() != 2 {
		t.Fatalf("dir attr = %+v, %v", resp, err)
	}
	if resp, err := stub.GetAttr(ctx, &pb.GetAttrRequest{Path: "README.md"}); err != nil || !resp.GetFound() || resp.GetNlink() != 1 {
		t.Fatalf("file attr = %+v, %v", resp, err)
	}
	if resp, err := stub.GetAttr(ctx, &pb.GetAttrRequest{Path: "missing"}); err != nil || resp.GetFound() {
		t.Fatalf("missing attr = %+v, %v", resp, err)
	}

	// ReadDir lists direct children and propagates send errors.
	stream := &fakeDirEntryServer{}
	if err := stub.ReadDir(&pb.ReadDirRequest{Path: "src"}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.entries) != 2 {
		t.Fatalf("stub entries = %+v", stream.entries)
	}
	if err := stub.ReadDir(&pb.ReadDirRequest{Path: "src"}, &fakeDirEntryServer{sendErr: errors.New("down")}); err == nil {
		t.Fatal("expected stub readdir send error")
	}

	// Reads: missing and directories return EOF; partial reads work.
	if err := stub.Read(&pb.ReadRequest{Path: "missing"}, &fakeDataChunkServer{}); !errors.Is(err, io.EOF) {
		t.Fatalf("missing read = %v", err)
	}
	if err := stub.Read(&pb.ReadRequest{Path: "src"}, &fakeDataChunkServer{}); !errors.Is(err, io.EOF) {
		t.Fatalf("dir read = %v", err)
	}
	streamRead := &fakeDataChunkServer{}
	if err := stub.Read(&pb.ReadRequest{Path: "README.md", Offset: 2, Size: 3}, streamRead); err != nil {
		t.Fatal(err)
	}
	if len(streamRead.chunks) != 1 || len(streamRead.chunks[0].GetData()) != 3 {
		t.Fatalf("stub read = %+v", streamRead.chunks)
	}
	if err := stub.Read(&pb.ReadRequest{Path: "README.md", Offset: 1 << 20}, &fakeDataChunkServer{}); err != nil {
		t.Fatalf("past EOF = %v", err)
	}
	if err := stub.Read(&pb.ReadRequest{Path: "README.md"}, &fakeDataChunkServer{sendErr: errors.New("down")}); err == nil {
		t.Fatal("expected stub read send error")
	}
}
