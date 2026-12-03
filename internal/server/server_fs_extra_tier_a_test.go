package server

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"strings"
	"testing"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/metastore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type cfgReadStore struct {
	*fakeCfgStore
	content []byte
	readErr error
}

func (s *cfgReadStore) ReadFile(context.Context, string) ([]byte, error) {
	if s.readErr != nil {
		return nil, s.readErr
	}
	return s.content, nil
}

func TestCfgLookupAndReadTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := newDirectoryTestServer(t)
	registerTestRepo(t, server, "s-cfg", "cfg/product", "source", "", "cfg")
	server.SetCfgStore(&fakeCfgStore{})

	// A cfg-backed file resolves through the cfg store.
	if resp, err := server.Lookup(ctx, &pb.LookupRequest{ParentPath: "cfg/product/file"}); err != nil || !resp.GetFound() {
		t.Fatalf("cfg file lookup = %+v, %v", resp, err)
	}
	if resp, err := server.GetAttr(ctx, &pb.GetAttrRequest{Path: "cfg/product/file"}); err != nil || !resp.GetFound() {
		t.Fatalf("cfg file attr = %+v, %v", resp, err)
	}

	// Directories come from ListDir; missing paths return not-found.
	server.SetCfgStore(&fakeCfgStore{statErr: fs.ErrNotExist, dir: true})
	if resp, err := server.Lookup(ctx, &pb.LookupRequest{ParentPath: "cfg/product/dir"}); err != nil || !resp.GetFound() {
		t.Fatalf("cfg dir lookup = %+v, %v", resp, err)
	}
	server.SetCfgStore(&fakeCfgStore{statErr: fs.ErrNotExist})
	if resp, err := server.Lookup(ctx, &pb.LookupRequest{ParentPath: "cfg/product/missing"}); err != nil || resp.GetFound() {
		t.Fatalf("cfg missing lookup = %+v, %v", resp, err)
	}
	if resp, err := server.GetAttr(ctx, &pb.GetAttrRequest{Path: "cfg/product/missing"}); err != nil || resp.GetFound() {
		t.Fatalf("cfg missing attr = %+v, %v", resp, err)
	}
	// Stat/list failures surface as gRPC errors.
	server.SetCfgStore(&fakeCfgStore{statErr: errors.New("boom")})
	if _, err := server.Lookup(ctx, &pb.LookupRequest{ParentPath: "cfg/product/file"}); status.Code(err) != codes.Internal {
		t.Fatalf("cfg stat error = %v", err)
	}
	server.SetCfgStore(&fakeCfgStore{statErr: fs.ErrNotExist, listErr: errors.New("boom")})
	if _, err := server.GetAttr(ctx, &pb.GetAttrRequest{Path: "cfg/product/dir"}); status.Code(err) != codes.Internal {
		t.Fatalf("cfg list error = %v", err)
	}

	// Read streams cfg content with offset/size handling.
	content := strings.Repeat("c", 130*1024)
	server.SetCfgStore(&cfgReadStore{fakeCfgStore: &fakeCfgStore{}, content: []byte(content)})
	stream := &fakeDataChunkServer{}
	if err := server.Read(&pb.ReadRequest{Path: "cfg/product/file"}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.chunks) != 3 {
		t.Fatalf("cfg chunks = %d", len(stream.chunks))
	}
	stream = &fakeDataChunkServer{}
	if err := server.Read(&pb.ReadRequest{Path: "cfg/product/file", Offset: 5, Size: 3}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.chunks) != 1 || stream.chunks[0].GetOffset() != 5 || string(stream.chunks[0].GetData()) != "ccc" {
		t.Fatalf("cfg offset read = %+v", stream.chunks)
	}
	stream = &fakeDataChunkServer{}
	if err := server.Read(&pb.ReadRequest{Path: "cfg/product/file", Offset: int64(len(content))}, stream); err != nil || len(stream.chunks) != 0 {
		t.Fatalf("cfg past EOF = %+v, %v", stream.chunks, err)
	}
	if err := server.Read(&pb.ReadRequest{Path: "cfg/product/file"}, &fakeDataChunkServer{sendErr: errors.New("down")}); err == nil {
		t.Fatal("expected cfg send error")
	}
	// Missing and directory paths are rejected.
	server.SetCfgStore(&cfgReadStore{fakeCfgStore: &fakeCfgStore{statErr: fs.ErrNotExist}})
	if err := server.Read(&pb.ReadRequest{Path: "cfg/product/missing"}, &fakeDataChunkServer{}); status.Code(err) != codes.NotFound {
		t.Fatalf("cfg missing read = %v", err)
	}
	server.SetCfgStore(&cfgReadStore{fakeCfgStore: &fakeCfgStore{statErr: fs.ErrNotExist, dir: true}})
	if err := server.Read(&pb.ReadRequest{Path: "cfg/product/dir"}, &fakeDataChunkServer{}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("cfg dir read = %v", err)
	}
	// Read errors map to NotFound for missing content and Internal otherwise.
	server.SetCfgStore(&cfgReadStore{fakeCfgStore: &fakeCfgStore{}, readErr: fs.ErrNotExist})
	if err := server.Read(&pb.ReadRequest{Path: "cfg/product/file"}, &fakeDataChunkServer{}); status.Code(err) != codes.NotFound {
		t.Fatalf("cfg not found read = %v", err)
	}
	server.SetCfgStore(&cfgReadStore{fakeCfgStore: &fakeCfgStore{}, readErr: errors.New("read down")})
	if err := server.Read(&pb.ReadRequest{Path: "cfg/product/file"}, &fakeDataChunkServer{}); status.Code(err) != codes.Internal {
		t.Fatalf("cfg read error = %v", err)
	}
}

func TestLookupVirtualEntriesTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := newDirectoryTestServer(t)
	registerTestRepo(t, server, "virt", "virt/repo", "source", "", "")

	if err := server.db.Update(func(tx metastore.Tx) error {
		fileEntry := encodeDirEntry(dirIndexEntry{Name: "virtual.txt", Size: 11, Mtime: 0, Mode: 0o644})
		if err := tx.Put(bucketDirEntries, makeDirEntryKey("virt", "docs", "virtual.txt"), fileEntry, 0); err != nil {
			return err
		}
		dirEntry := encodeDirEntry(dirIndexEntry{Name: "sub", IsDir: true, Mtime: 0, Mode: 0o040755})
		return tx.Put(bucketDirEntries, makeDirEntryKey("virt", "", "sub"), dirEntry, 0)
	}); err != nil {
		t.Fatal(err)
	}

	// A file listed only in the parent directory index is a virtual file.
	lookup, err := server.Lookup(ctx, &pb.LookupRequest{ParentPath: "virt/repo/docs/virtual.txt"})
	if err != nil || !lookup.GetFound() || lookup.GetSize() != 11 {
		t.Fatalf("virtual file lookup = %+v, %v", lookup, err)
	}
	attr, err := server.GetAttr(ctx, &pb.GetAttrRequest{Path: "virt/repo/docs/virtual.txt"})
	if err != nil || !attr.GetFound() || attr.GetSize() != 11 {
		t.Fatalf("virtual file attr = %+v, %v", attr, err)
	}
	// A directory entry is a virtual directory.
	lookup, err = server.Lookup(ctx, &pb.LookupRequest{ParentPath: "virt/repo/sub"})
	if err != nil || !lookup.GetFound() || lookup.GetMode()&uint32(0o40000) == 0 {
		t.Fatalf("virtual dir lookup = %+v, %v", lookup, err)
	}
	attr, err = server.GetAttr(ctx, &pb.GetAttrRequest{Path: "virt/repo/sub"})
	if err != nil || !attr.GetFound() || attr.GetMode()&uint32(0o40000) == 0 {
		t.Fatalf("virtual dir attr = %+v, %v", attr, err)
	}
}

func TestFailoverDirectoryLookupTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := newDirectoryTestServer(t)
	registerTestRepo(t, server, "fail", "fail/pkg", "source", "", "")
	metadata, _ := json.Marshal(storedMetadata{
		StorageID: "fail", FilePath: "dir", IsDir: true, Mode: 0o755, Mtime: 5, DisplayPath: "fail/pkg",
	})
	if err := server.db.Update(func(tx metastore.Tx) error {
		return tx.Put(bucketReplicaFiles, makeReplicaKey("fail", "dir", "node"), metadata, 0)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := server.SyncMetadataFromNode(ctx, &pb.SyncMetadataFromNodeRequest{
		SourceNodeId: "node",
		Files:        []*pb.FileInfo{{StorageId: "fail", FilePath: "dir"}},
	}); err != nil {
		t.Fatal(err)
	}
	lookup, err := server.Lookup(ctx, &pb.LookupRequest{ParentPath: "fail/pkg/dir"})
	if err != nil || !lookup.GetFound() || lookup.GetMode()&uint32(0o40000) == 0 {
		t.Fatalf("failover dir = %+v, %v", lookup, err)
	}
}

func TestCfgBackendHelpersTierA(t *testing.T) {
	t.Parallel()
	server := newDirectoryTestServer(t)
	registerTestRepo(t, server, "s-cfg", "cfg/product", "source", "", "cfg")
	info, ok := server.repoInfoByStorageID("s-cfg")
	if !ok || !info.usesCfgBackend() {
		t.Fatalf("cfg backend flag = %+v, %v", info, ok)
	}
	if got := server.repositoryStorageBackend("s-cfg", ""); got != "cfg" {
		t.Fatalf("repositoryStorageBackend = %q", got)
	}
	if got := server.repositoryStorageBackend("s-cfg", " KVS "); got != "kvs" {
		t.Fatalf("fallback backend = %q", got)
	}
	req := &pb.RegisterRepositoryRequest{FetchConfig: map[string]string{"storage_backend": "cfg"}}
	if got := registerRepositoryStorageBackend(req); got != "cfg" {
		t.Fatalf("fetch config backend = %q", got)
	}
	req = &pb.RegisterRepositoryRequest{IngestionConfig: map[string]string{"storage_backend": "KVS"}}
	if got := registerRepositoryStorageBackend(req); got != "kvs" {
		t.Fatalf("ingestion config backend = %q", got)
	}
	if got := registerRepositoryStorageBackend(nil); got != "" {
		t.Fatalf("nil backend = %q", got)
	}
}
