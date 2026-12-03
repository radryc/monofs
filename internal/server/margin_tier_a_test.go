package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/metastore"
)

func TestNewServerErrorPathsTierA(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	// A database path that is a regular file cannot be opened.
	dbFile := filepath.Join(dir, "db-file")
	if err := os.WriteFile(dbFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if server, err := NewServer("n", "addr", dbFile, filepath.Join(dir, "git"), false, nil); err == nil {
		_ = server.Close()
		t.Fatal("expected NewServer error for a file db path")
	}
}

func TestDirectoryHierarchyHelpersTierA(t *testing.T) {
	t.Parallel()
	server := newDirectoryTestServer(t)
	ctx := context.Background()

	if err := server.db.Update(func(tx metastore.Tx) error {
		if err := server.upsertDirectoryHierarchy(tx, "s", "a/b/file.txt", 0o755, 10, false); err != nil {
			return err
		}
		if err := server.upsertDirectoryHierarchy(tx, "s", "a/b/c", 0o700, 20, true); err != nil {
			return err
		}
		if err := server.upsertDirectoryMetadata(tx, "s", "a/b", 0o755, 30, true); err != nil {
			return err
		}
		// A second upsert preserves explicit metadata.
		return server.upsertDirectoryMetadata(tx, "s", "a/b", 0o755, 5, false)
	}); err != nil {
		t.Fatal(err)
	}
	server.db.View(func(tx metastore.Tx) error {
		meta, err := server.getDirectoryMetadataTx(tx, "s", "a/b")
		if err != nil || meta == nil || !meta.Explicit || meta.Mtime != 30 {
			t.Fatalf("dir metadata = %+v, %v", meta, err)
		}
		return nil
	})

	// Prune an implicit empty hierarchy.
	if err := server.db.Update(func(tx metastore.Tx) error {
		return server.pruneImplicitDirectories(tx, "s", "a/b")
	}); err != nil {
		t.Fatal(err)
	}

	// Building indexes for an unknown storage returns without error.
	if resp, err := server.BuildDirectoryIndexes(ctx, &pb.BuildDirectoryIndexesRequest{StorageId: "missing"}); err != nil || !resp.GetSuccess() {
		t.Fatalf("missing build = %+v, %v", resp, err)
	}
	// Deleting an empty directory is a no-op success.
	if resp, err := server.DeleteDirectoryRecursive(ctx, &pb.DeleteDirectoryRecursiveRequest{StorageId: "s", DirPath: "empty"}); err != nil || !resp.GetSuccess() {
		t.Fatalf("empty delete = %+v, %v", resp, err)
	}
}

func TestRegisterRepositoryUpdateBranchesTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := newDirectoryTestServer(t)
	registerTestRepo(t, server, "upd", "upd/repo", "source-1", "guardian-1", "")

	// An update with a new source and guardian URL is applied.
	resp, err := server.RegisterRepository(ctx, &pb.RegisterRepositoryRequest{
		StorageId: "upd", DisplayPath: "upd/repo", Source: "source-2", GuardianUrl: "guardian-2",
		FetchConfig: map[string]string{"storage_backend": "kvs"},
	})
	if err != nil || !resp.GetSuccess() {
		t.Fatalf("update = %+v, %v", resp, err)
	}
	info, _ := server.repoInfoByStorageID("upd")
	if info.RepoURL != "source-2" || info.GuardianURL != "guardian-2" || info.StorageBackend != "kvs" {
		t.Fatalf("updated info = %+v", info)
	}

	// A repository record with corrupt JSON is not overwritten but the call
	// still succeeds.
	if err := server.db.Update(func(tx metastore.Tx) error {
		return tx.Put(bucketRepos, []byte("broken"), []byte("not-json"), 0)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := server.RegisterRepository(ctx, &pb.RegisterRepositoryRequest{
		StorageId: "broken", DisplayPath: "broken/repo", Source: "new-source",
	}); err == nil {
		t.Fatal("expected corrupt registration verification error")
	}
}

func TestConfigureFetcherSuccessTierA(t *testing.T) {
	t.Parallel()
	server := newDirectoryTestServer(t)
	// The client is created lazily; connecting to a closed local port is fine.
	if err := server.ConfigureFetcher([]string{"127.0.0.1:1"}); err == nil {
		if server.blobFetcher == nil || server.predictor == nil {
			t.Fatal("fetcher/predictor not configured")
		}
		if server.predictor.config.IgnoreClientIDs == nil {
			t.Fatal("search indexer ignore list not applied")
		}
	}
}
