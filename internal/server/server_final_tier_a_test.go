package server

import (
	"context"
	"errors"
	"testing"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/metastore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestRepositoryRegistrationRepairTierA(t *testing.T) {
	t.Parallel()
	server := newDirectoryTestServer(t)

	if err := server.ensureRepositoryRegistration("", "path", "url", "main", ""); err == nil {
		t.Fatal("expected missing storage id error")
	}
	if err := server.ensureRepositoryRegistration("id", "", "url", "main", ""); err == nil {
		t.Fatal("expected missing display path error")
	}

	// New repository.
	if err := server.ensureRepositoryRegistration("id-1", "ns/repo", "url", "main", "kvs"); err != nil {
		t.Fatal(err)
	}
	info, ok := server.repoInfoByStorageID("id-1")
	if !ok || info.StorageBackend != "kvs" || info.DisplayPath != "ns/repo" {
		t.Fatalf("registration = %+v, %v", info, ok)
	}
	// Existing repository keeps fields unless overridden.
	if err := server.ensureRepositoryRegistration("id-1", "ns/repo", "", "", ""); err != nil {
		t.Fatal(err)
	}
	info, _ = server.repoInfoByStorageID("id-1")
	if info.RepoURL != "url" || info.Branch != "main" || info.StorageBackend != "kvs" {
		t.Fatalf("preserved fields = %+v", info)
	}

	// A missing lookup entry is repaired for an existing repository.
	if err := server.db.Update(func(tx metastore.Tx) error {
		return tx.Delete(bucketRepoLookup, []byte("ns/repo"))
	}); err != nil {
		t.Fatal(err)
	}
	if err := server.ensureRepositoryRegistration("id-1", "ns/repo", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, found := server.lookupStorageID("ns/repo"); !found {
		t.Fatal("lookup entry not repaired")
	}
}

func TestDeleteFileAndRepositoryTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := newFSTestServer(t)

	// Deleting an existing owned file updates the counters and index.
	resp, err := server.DeleteFile(ctx, &pb.DeleteFileRequest{StorageId: "fs-storage", FilePath: "docs/a.txt"})
	if err != nil || !resp.GetSuccess() {
		t.Fatalf("delete existing = %+v, %v", resp, err)
	}
	// Deleting a missing file still succeeds.
	resp, err = server.DeleteFile(ctx, &pb.DeleteFileRequest{StorageId: "fs-storage", FilePath: "docs/missing.txt"})
	if err != nil || !resp.GetSuccess() {
		t.Fatalf("delete missing = %+v, %v", resp, err)
	}
	// Deleting an entire repository removes its files and indexes.
	del, err := server.DeleteRepository(ctx, &pb.DeleteRepositoryOnNodeRequest{StorageId: "fs-storage"})
	if err != nil || !del.GetSuccess() {
		t.Fatalf("delete repository = %+v, %v", del, err)
	}
	if _, found := server.lookupStorageID("repo"); found {
		t.Fatal("repository lookup not removed")
	}
	// Deleting an unknown repository is idempotent.
	if _, err := server.DeleteRepository(ctx, &pb.DeleteRepositoryOnNodeRequest{StorageId: "unknown"}); err != nil {
		t.Fatalf("unknown repository delete: %v", err)
	}
}

func TestReplicaBatchTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := newFSTestServer(t)
	resp, err := server.IngestReplicaBatch(ctx, &pb.IngestReplicaBatchRequest{
		StorageId:     "fs-storage",
		DisplayPath:   "repo",
		Source:        "source",
		PrimaryNodeId: "primary",
		Files: []*pb.FileMetadata{
			{Path: "docs/a.txt", Size: 5, Mtime: 1000, Mode: 0o644, BlobHash: "hash-a"},
			{Path: "docs/replica.txt", Size: 3, Mtime: 1000, Mode: 0o644, BlobHash: "hash-r"},
		},
	})
	if err != nil || !resp.GetSuccess() || resp.GetFilesReplicated() != 2 {
		t.Fatalf("replica batch = %+v, %v", resp, err)
	}
}

func TestReadDirEntryIndexPaginationTierA(t *testing.T) {
	t.Parallel()
	server := newFSTestServer(t)
	if _, err := server.BuildDirectoryIndexes(context.Background(), &pb.BuildDirectoryIndexesRequest{StorageId: "fs-storage"}); err != nil {
		t.Fatalf("build indexes: %v", err)
	}

	// The entry index serves paginated listings.
	stream := &fakeDirEntryServer{}
	if err := server.ReadDir(&pb.ReadDirRequest{Path: "repo/docs", Limit: 1}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.entries) != 1 || stream.entries[0].GetName() != "a.txt" {
		t.Fatalf("first entry page = %+v", stream.entries)
	}
	stream = &fakeDirEntryServer{}
	if err := server.ReadDir(&pb.ReadDirRequest{Path: "repo/docs", StartAfter: "a.txt"}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.entries) != 1 || stream.entries[0].GetName() != "empty.txt" {
		t.Fatalf("resumed entry page = %+v", stream.entries)
	}
	// Send errors propagate from the entry index.
	if err := server.ReadDir(&pb.ReadDirRequest{Path: "repo/docs"}, &fakeDirEntryServer{sendErr: errors.New("down")}); err == nil {
		t.Fatal("expected entry send error")
	}

	// Recursive deletion of a populated directory.
	del, err := server.DeleteDirectoryRecursive(context.Background(), &pb.DeleteDirectoryRecursiveRequest{StorageId: "fs-storage", DirPath: "docs"})
	if err != nil || !del.GetSuccess() || del.GetFilesDeleted() != 2 {
		t.Fatalf("delete dir = %+v, %v", del, err)
	}
}

func TestReadMetadataEdgesTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := newDirectoryTestServer(t)
	registerTestRepo(t, server, "meta", "meta/repo", "source", "", "")

	// A registered file with an empty blob hash is not readable.
	if _, err := server.IngestFile(ctx, &pb.IngestFileRequest{Metadata: &pb.FileMetadata{
		StorageId: "meta", DisplayPath: "meta/repo", Path: "nohash.txt", Size: 1, Mtime: 1, Mode: 0o644,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := server.Read(&pb.ReadRequest{Path: "meta/repo/nohash.txt"}, &fakeDataChunkServer{}); status.Code(err) != codes.NotFound {
		t.Fatalf("empty hash read = %v", err)
	}

	// Corrupt metadata is treated as not found.
	if err := server.db.Update(func(tx metastore.Tx) error {
		return tx.Put(bucketMetadata, makeStorageKey("meta", "corrupt.txt"), []byte("not-json"), 0)
	}); err != nil {
		t.Fatal(err)
	}
	if resp, err := server.Lookup(ctx, &pb.LookupRequest{ParentPath: "meta/repo/corrupt.txt"}); err != nil || resp.GetFound() {
		t.Fatalf("corrupt lookup = %+v, %v", resp, err)
	}
}
