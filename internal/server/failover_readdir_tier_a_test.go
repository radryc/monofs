package server

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"testing"

	"github.com/radryc/kvs/pkg/kvsapi"
	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/metastore"
	"google.golang.org/grpc"
)

type fakeDirEntryServer struct {
	grpc.ServerStream
	ctx     context.Context
	entries []*pb.DirEntry
	sendErr error
}

func (s *fakeDirEntryServer) Send(entry *pb.DirEntry) error {
	if s.sendErr != nil {
		return s.sendErr
	}
	s.entries = append(s.entries, entry)
	return nil
}
func (s *fakeDirEntryServer) Context() context.Context {
	if s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}

func TestFailoverCacheTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := newDirectoryTestServer(t)
	registerTestRepo(t, server, "fail", "fail/pkg", "source", "", "")

	metadata, _ := json.Marshal(storedMetadata{
		StorageID: "fail", FilePath: "file.txt", Size: 9, Mode: 0o644, Mtime: 123, DisplayPath: "fail/pkg",
	})
	if err := server.db.Update(func(tx metastore.Tx) error {
		return tx.Put(bucketReplicaFiles, makeReplicaKey("fail", "file.txt", "failed-node"), metadata, 0)
	}); err != nil {
		t.Fatal(err)
	}

	// A file without replica metadata is counted as missing, with replica
	// metadata is synced.
	resp, err := server.SyncMetadataFromNode(ctx, &pb.SyncMetadataFromNodeRequest{
		SourceNodeId: "failed-node",
		Files: []*pb.FileInfo{
			{StorageId: "fail", FilePath: "missing.txt"},
			{StorageId: "fail", FilePath: "file.txt"},
		},
	})
	if err != nil || !resp.GetSuccess() || resp.GetFilesSynced() != 1 {
		t.Fatalf("sync = %+v, %v", resp, err)
	}

	// The failover cache now serves lookups and GetAttr.
	if cached, ok := server.checkFailoverCache("fail", "file.txt"); !ok || cached.Size != 9 {
		t.Fatalf("cache hit = %+v, %v", cached, ok)
	}
	if resp, err := server.Lookup(ctx, &pb.LookupRequest{ParentPath: "fail/pkg/file.txt"}); err != nil || !resp.GetFound() || resp.GetSize() != 9 {
		t.Fatalf("failover lookup = %+v, %v", resp, err)
	}
	if resp, err := server.GetAttr(ctx, &pb.GetAttrRequest{Path: "fail/pkg/file.txt"}); err != nil || !resp.GetFound() || resp.GetSize() != 9 {
		t.Fatalf("failover attr = %+v, %v", resp, err)
	}

	// Missing entries and corrupt JSON are ignored.
	if _, ok := server.checkFailoverCache("fail", "missing.txt"); ok {
		t.Fatal("unexpected failover hit")
	}
	if err := server.db.Update(func(tx metastore.Tx) error {
		return tx.Put(bucketFailover, makeFailoverKey("bad", "fail", "corrupt.txt"), []byte("not-json"), 0)
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := server.checkFailoverCache("fail", "corrupt.txt"); ok {
		t.Fatal("corrupt failover entry accepted")
	}

	// Clearing removes entries for the recovered node and tolerates an empty
	// bucket.
	cleared, err := server.ClearFailoverCache(ctx, &pb.ClearFailoverCacheRequest{RecoveredNodeId: "failed-node"})
	if err != nil || !cleared.GetSuccess() || cleared.GetEntriesCleared() < 1 {
		t.Fatalf("clear = %+v, %v", cleared, err)
	}
	if _, ok := server.checkFailoverCache("fail", "file.txt"); ok {
		t.Fatal("failover entry not cleared")
	}
	again, err := server.ClearFailoverCache(ctx, &pb.ClearFailoverCacheRequest{RecoveredNodeId: "nothing"})
	if err != nil || !again.GetSuccess() {
		t.Fatalf("clear empty = %+v, %v", again, err)
	}
}

func TestReadDirKVSBranchTierA(t *testing.T) {
	t.Parallel()
	server := newKVSTestServer(t, &fakeKVSStore{})
	registerTestRepo(t, server, "s-cfg", "cfg/product", "source", "", "cfg")
	server.SetCfgStore(&fakeCfgStore{statErr: fs.ErrNotExist, dir: true})

	// KVS directory pagination.
	server.SetKVSStore(&fakeKVSStore{dirs: map[string][]kvsapi.DirEntry{
		"/kvs/product/dir": {{Name: "b.txt"}, {Name: "a.txt"}},
	}})
	stream := &fakeDirEntryServer{}
	if err := server.ReadDir(&pb.ReadDirRequest{Path: "kvs/product/dir"}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.entries) != 2 || stream.entries[0].GetName() != "a.txt" {
		t.Fatalf("kvs readdir = %+v", stream.entries)
	}
	stream = &fakeDirEntryServer{}
	if err := server.ReadDir(&pb.ReadDirRequest{Path: "kvs/product/dir", StartAfter: "a.txt", Limit: 1}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.entries) != 1 || stream.entries[0].GetName() != "b.txt" {
		t.Fatalf("kvs paged readdir = %+v", stream.entries)
	}
	if err := server.ReadDir(&pb.ReadDirRequest{Path: "kvs/product/dir"}, &fakeDirEntryServer{sendErr: errors.New("down")}); err == nil {
		t.Fatal("expected kvs send error")
	}
	// Missing and non-directory KVS paths are empty.
	if err := server.ReadDir(&pb.ReadDirRequest{Path: "kvs/product/missing"}, &fakeDirEntryServer{}); err != nil {
		t.Fatal(err)
	}
	server.SetKVSStore(&fakeKVSStore{files: map[string][]byte{"/kvs/product/file.txt": []byte("x")}})
	if err := server.ReadDir(&pb.ReadDirRequest{Path: "kvs/product/file.txt"}, &fakeDirEntryServer{}); err != nil {
		t.Fatal(err)
	}

	// Cfg directory pagination.
	stream = &fakeDirEntryServer{}
	if err := server.ReadDir(&pb.ReadDirRequest{Path: "cfg/product/dir", Limit: 1}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.entries) != 1 {
		t.Fatalf("cfg readdir = %+v", stream.entries)
	}
	if err := server.ReadDir(&pb.ReadDirRequest{Path: "cfg/product/dir"}, &fakeDirEntryServer{sendErr: errors.New("down")}); err == nil {
		t.Fatal("expected cfg send error")
	}
	// A cfg-backed file is not a directory.
	server.SetCfgStore(&fakeCfgStore{})
	if err := server.ReadDir(&pb.ReadDirRequest{Path: "cfg/product/file"}, &fakeDirEntryServer{}); err != nil {
		t.Fatal(err)
	}

	// Root listing includes managed namespaces and registered hierarchies.
	stream = &fakeDirEntryServer{}
	if err := server.ReadDir(&pb.ReadDirRequest{Path: ""}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.entries) == 0 {
		t.Fatal("expected root entries")
	}
	// Intermediate repository hierarchy listing.
	stream = &fakeDirEntryServer{}
	if err := server.ReadDir(&pb.ReadDirRequest{Path: "cfg"}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.entries) == 0 {
		t.Fatalf("expected intermediate entries")
	}
}

func TestReadDirForwardingTierA(t *testing.T) {
	t.Parallel()
	server := newFSTestServer(t)
	// An empty unowned directory with forwarding enabled and no HRW target
	// stays local and returns no entries.
	server.enableForwarding = true
	server.hrw = nil
	stream := &fakeDirEntryServer{}
	if err := server.ReadDir(&pb.ReadDirRequest{Path: "repo/docs/empty"}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.entries) != 0 {
		t.Fatalf("empty dir entries = %+v", stream.entries)
	}
}
