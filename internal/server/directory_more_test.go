package server

import (
	"context"
	"encoding/json"
	"path/filepath"
	"syscall"
	"testing"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/metastore"
)

func newDirectoryTestServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	s, err := NewServer("test-node", "localhost:9000", filepath.Join(dir, "test.db"), filepath.Join(dir, "git"), false, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestNormalizeExplicitDirectoryMode(t *testing.T) {
	t.Parallel()

	if got := normalizeExplicitDirectoryMode(0); got&uint32(syscall.S_IFDIR) == 0 {
		t.Fatalf("mode = %o", got)
	}
	if got := normalizeExplicitDirectoryMode(0o700); got != 0o700|uint32(syscall.S_IFDIR) {
		t.Fatalf("mode = %o", got)
	}
	if got := inferDirectoryMode(0o555); got != 0o555|uint32(syscall.S_IFDIR) {
		t.Fatalf("read-only mode = %o", got)
	}
}

func TestCheckVirtualFileAndDirectory(t *testing.T) {
	t.Parallel()

	s := newDirectoryTestServer(t)
	storageID := "storage-1"

	if got := s.checkVirtualFile(storageID, "missing.txt"); got != nil {
		t.Fatalf("missing file = %+v", got)
	}

	if err := s.db.Update(func(tx metastore.Tx) error {
		value := encodeDirEntry(dirIndexEntry{Name: "file.txt", Size: 12, Mtime: 0, Mode: 0})
		if err := tx.Put(bucketDirEntries, makeDirEntryKey(storageID, "", "file.txt"), value, 0); err != nil {
			return err
		}
		dirValue := encodeDirEntry(dirIndexEntry{Name: "dir", IsDir: true, Mode: 0o755 | uint32(syscall.S_IFDIR)})
		return tx.Put(bucketDirEntries, makeDirEntryKey(storageID, "", "dir"), dirValue, 0)
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	got := s.checkVirtualFile(storageID, "file.txt")
	if got == nil || !got.Found || got.Size != 12 || got.Mode&uint32(syscall.S_IFREG) == 0 || got.Mtime == 0 {
		t.Fatalf("virtual file = %+v", got)
	}
	if got := s.checkVirtualFile(storageID, "dir"); got != nil {
		t.Fatalf("directory returned as file: %+v", got)
	}
	if got := s.checkVirtualDirectory(storageID, "missing"); got != nil {
		t.Fatalf("missing directory = %+v", got)
	}
}

func TestHasDirEntries(t *testing.T) {
	t.Parallel()

	s := newDirectoryTestServer(t)
	s.db.View(func(tx metastore.Tx) error {
		if has, err := hasDirEntries(tx, "s", ""); err != nil || has {
			t.Fatalf("empty hasDirEntries = %v, %v", has, err)
		}
		return nil
	})
	if err := s.db.Update(func(tx metastore.Tx) error {
		value := encodeDirEntry(dirIndexEntry{Name: "x"})
		return tx.Put(bucketDirEntries, makeDirEntryKey("s", "", "x"), value, 0)
	}); err != nil {
		t.Fatal(err)
	}
	s.db.View(func(tx metastore.Tx) error {
		if has, err := hasDirEntries(tx, "s", ""); err != nil || !has {
			t.Fatalf("hasDirEntries = %v, %v", has, err)
		}
		if has, err := hasDirEntries(tx, "s", "other"); err != nil || has {
			t.Fatalf("other hasDirEntries = %v, %v", has, err)
		}
		return nil
	})
}

func TestPruneImplicitDirectories(t *testing.T) {
	t.Parallel()

	s := newDirectoryTestServer(t)
	storageID := "s"

	seed := func(tx metastore.Tx, path string, explicit bool) error {
		meta := dirMetadata{Path: path, Mode: 0o755 | uint32(syscall.S_IFDIR), Explicit: explicit}
		data, _ := json.Marshal(meta)
		if err := tx.Put(bucketDirMeta, makeDirMetaKey(storageID, path), data, 0); err != nil {
			return err
		}
		parent := extractDirPath(path)
		entry := encodeDirEntry(dirIndexEntry{Name: extractFileName(path), IsDir: true, Mode: 0o755 | uint32(syscall.S_IFDIR)})
		return tx.Put(bucketDirEntries, makeDirEntryKey(storageID, parent, extractFileName(path)), entry, 0)
	}

	if err := s.db.Update(func(tx metastore.Tx) error {
		if err := seed(tx, "a", false); err != nil {
			return err
		}
		return seed(tx, "a/b", false)
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.db.Update(func(tx metastore.Tx) error {
		return s.pruneImplicitDirectories(tx, storageID, "a/b")
	}); err != nil {
		t.Fatalf("prune: %v", err)
	}

	if err := s.db.View(func(tx metastore.Tx) error {
		for _, path := range []string{"a", "a/b"} {
			if _, err := tx.Get(bucketDirMeta, makeDirMetaKey(storageID, path)); err == nil {
				t.Fatalf("implicit dir %q was not pruned", path)
			}
		}
		if has, _ := hasDirEntries(tx, storageID, ""); has {
			t.Fatal("root entry was not removed")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// An explicit ancestor stops pruning.
	if err := s.db.Update(func(tx metastore.Tx) error {
		if err := seed(tx, "keep", true); err != nil {
			return err
		}
		return seed(tx, "keep/child", false)
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Update(func(tx metastore.Tx) error {
		return s.pruneImplicitDirectories(tx, storageID, "keep/child")
	}); err != nil {
		t.Fatalf("prune explicit: %v", err)
	}
	if err := s.db.View(func(tx metastore.Tx) error {
		if _, err := tx.Get(bucketDirMeta, makeDirMetaKey(storageID, "keep")); err != nil {
			t.Fatalf("explicit dir was pruned: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteDirectoryRecursive(t *testing.T) {
	t.Parallel()

	s := newDirectoryTestServer(t)
	ctx := context.Background()
	storageID := "del-storage"
	display := "repo"

	_, err := s.IngestFileBatch(ctx, &pb.IngestFileBatchRequest{
		StorageId: storageID, DisplayPath: display, Source: "test",
		Files: []*pb.FileMetadata{
			{Path: "docs/a.txt", Mode: 0o644, Size: 1, Mtime: 1000, BlobHash: "a"},
			{Path: "docs/nested/b.txt", Mode: 0o644, Size: 2, Mtime: 1001, BlobHash: "b"},
			{Path: "other.txt", Mode: 0o644, Size: 3, Mtime: 1002, BlobHash: "c"},
		},
	})
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}

	resp, err := s.DeleteDirectoryRecursive(ctx, &pb.DeleteDirectoryRecursiveRequest{StorageId: storageID, DirPath: "docs"})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !resp.Success || resp.FilesDeleted != 2 || resp.DirsDeleted < 2 {
		t.Fatalf("response = %+v", resp)
	}

	if err := s.db.View(func(tx metastore.Tx) error {
		if entries, err := listDirEntries(tx, storageID, "docs"); err != nil || len(entries) != 0 {
			t.Fatalf("docs entries = %v, %v", entries, err)
		}
		if has, err := hasDirEntries(tx, storageID, "docs/nested"); err != nil || has {
			t.Fatalf("nested entries = %v, %v", has, err)
		}
		if entries, err := listDirEntries(tx, storageID, ""); err != nil || len(entries) != 1 {
			t.Fatalf("root entries = %v, %v", entries, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
