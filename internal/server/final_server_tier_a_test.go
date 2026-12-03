package server

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/radryc/monofs/internal/metastore"
	"github.com/radryc/monofs/internal/sharding"
)

func TestGetForwardingStatsTierA(t *testing.T) {
	t.Parallel()

	server := &Server{}
	stats := server.GetForwardingStats()
	if stats["enabled"] != false {
		t.Fatalf("disabled stats = %+v", stats)
	}
	if _, ok := stats["healthy_nodes"]; ok {
		t.Fatalf("unexpected node stats = %+v", stats)
	}

	server.enableForwarding = true
	server.hrw = sharding.NewHRW([]sharding.Node{{ID: "a", Healthy: true}, {ID: "b", Healthy: false}})
	stats = server.GetForwardingStats()
	if stats["enabled"] != true {
		t.Fatalf("enabled stats = %+v", stats)
	}
	if stats["healthy_nodes"] != 1 || stats["total_nodes"] != 2 {
		t.Fatalf("node stats = %+v", stats)
	}
	if stats["peer_connections"] != 0 {
		t.Fatalf("peer stats = %+v", stats)
	}
}

func TestRepairRepositoryNamespaceIndexTierA(t *testing.T) {
	t.Parallel()

	dbPath := t.TempDir() + "/meta.db"
	if err := RepairRepositoryNamespaceIndex(dbPath); err != nil {
		t.Fatalf("repair empty db: %v", err)
	}
	// The marker now exists; a second repair rebuilds it again.
	if err := RepairRepositoryNamespaceIndex(dbPath); err != nil {
		t.Fatalf("repair repeated: %v", err)
	}
	// An unopenable path surfaces the open error.
	badPath := t.TempDir() + "/db-file"
	if err := os.WriteFile(badPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RepairRepositoryNamespaceIndex(badPath); err == nil {
		t.Fatal("expected open error")
	}
}

func TestBlobNegativeEvictionTierA(t *testing.T) {
	t.Parallel()

	server := &Server{}
	server.markBlobNegative("")
	if server.blobNeg != nil {
		t.Fatal("empty hash created the cache")
	}
	server.markBlobNegative("first")
	if !server.blobIsNegative("first") {
		t.Fatal("negative entry missing")
	}

	// Expired entries are purged when the cache is full.
	server.blobNeg = make(map[string]time.Time, maxBlobNegativeEntries)
	past := time.Now().Add(-time.Hour)
	for i := 0; i < maxBlobNegativeEntries; i++ {
		server.blobNeg[fmt.Sprint(i)] = past
	}
	server.markBlobNegative("after-expired")
	if len(server.blobNeg) != 1 || !server.blobIsNegative("after-expired") {
		t.Fatalf("expired eviction left %d entries", len(server.blobNeg))
	}

	// A full cache of live entries is reset.
	future := time.Now().Add(time.Hour)
	for i := 0; i < maxBlobNegativeEntries; i++ {
		server.blobNeg[fmt.Sprint(i)] = future
	}
	server.markBlobNegative("after-reset")
	if len(server.blobNeg) != 1 {
		t.Fatalf("reset left %d entries", len(server.blobNeg))
	}
	// Expired reads remove the entry lazily.
	server.blobNeg["lazy"] = past
	if server.blobIsNegative("lazy") {
		t.Fatal("expired entry reported live")
	}
	if _, ok := server.blobNeg["lazy"]; ok {
		t.Fatal("expired entry not deleted")
	}
}

func TestDirEntryHelpersTierA(t *testing.T) {
	t.Parallel()
	server := newDirectoryTestServer(t)

	if err := server.db.Update(func(tx metastore.Tx) error {
		entry := dirIndexEntry{Name: "file.txt", Mode: 0o644, Size: 5, Mtime: 1, HashKey: "hash"}
		if err := tx.Put(bucketDirEntries, makeDirEntryKey("s", "dir", "file.txt"), encodeDirEntry(entry), 0); err != nil {
			return err
		}
		// A corrupt sibling is skipped by listDirEntries.
		return tx.Put(bucketDirEntries, makeDirEntryKey("s", "dir", "bad"), []byte{9, 9}, 0)
	}); err != nil {
		t.Fatal(err)
	}

	server.db.View(func(tx metastore.Tx) error {
		if _, found, err := getDirEntry(tx, "s", "dir", "missing"); err != nil || found {
			t.Fatalf("missing entry = %v, %v", found, err)
		}
		entry, found, err := getDirEntry(tx, "s", "dir", "file.txt")
		if err != nil || !found || entry.Size != 5 {
			t.Fatalf("entry = %+v, %v, %v", entry, found, err)
		}
		entries, err := listDirEntries(tx, "s", "dir")
		if err != nil || len(entries) != 1 {
			t.Fatalf("entries = %+v, %v", entries, err)
		}
		if ok, err := hasDirEntries(tx, "s", "dir"); err != nil || !ok {
			t.Fatalf("has entries = %v, %v", ok, err)
		}
		if ok, err := hasDirEntries(tx, "s", "empty"); err != nil || ok {
			t.Fatalf("empty has entries = %v, %v", ok, err)
		}
		return nil
	})

	// Encoding/decoding edge cases.
	if _, err := decodeDirEntry("short", []byte{1}); err == nil {
		t.Fatal("short entry decoded")
	}
	if _, err := decodeDirEntry("version", append([]byte{99}, make([]byte, 30)...)); err == nil {
		t.Fatal("bad version decoded")
	}
	truncated := make([]byte, 23)
	truncated[0] = dirEntryVersion
	truncated[21] = 5
	if _, err := decodeDirEntry("truncated", truncated); err == nil {
		t.Fatal("truncated entry decoded")
	}
	if got := prefixUpperBound([]byte{0xff, 0xff}); got != nil {
		t.Fatalf("all-0xff prefix bound = %v", got)
	}
	if got := prefixUpperBound(nil); got != nil {
		t.Fatalf("empty prefix bound = %v", got)
	}
	if got := prefixUpperBound([]byte{1, 0xff}); len(got) != 1 || got[0] != 2 {
		t.Fatalf("prefix bound = %v", got)
	}
	if got := dirEntryNameFromKey([]byte{1}); got != "" {
		t.Fatalf("short key name = %q", got)
	}

	// Accumulating an entry for a directory and file merges correctly.
	pending := map[string]dirIndexEntry{}
	accumulateDirectoryIndexEntry(pending, "s", "", 0, 0, 0, true, "h")
	accumulateDirectoryIndexEntry(pending, "s", "dir/file.txt", 0o644, 1, 1, false, "h1")
	accumulateDirectoryIndexEntry(pending, "s", "dir/file.txt", 0o755, 2, 2, true, "h2")
	if len(pending) == 0 {
		t.Fatal("accumulated no entries")
	}
	if err := server.db.Update(func(tx metastore.Tx) error {
		return flushDirectoryIndexEntries(tx, pending)
	}); err != nil {
		t.Fatal(err)
	}
	// Deleting the child entries returns their count.
	server.db.Update(func(tx metastore.Tx) error {
		deleted, err := deleteDirEntries(tx, "s", "dir")
		if err != nil || deleted != 2 {
			t.Fatalf("delete entries = %d, %v", deleted, err)
		}
		return nil
	})
}
