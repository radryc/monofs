package guardian

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	pb "github.com/radryc/monofs/api/proto"
)

func TestTierA_NewStoreErrorPaths(t *testing.T) {
	// StateDir is a regular file.
	root := t.TempDir()
	file := filepath.Join(root, "state")
	if err := os.WriteFile(file, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(file); err == nil {
		t.Fatal("NewStore with file state dir should fail")
	}

	// A corrupt legacy snapshot fails the one-time import.
	bad := filepath.Join(root, "legacy-bad")
	if err := os.MkdirAll(bad, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bad, "guardian_versions.json"), []byte("{bad"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(bad); err == nil {
		t.Fatal("NewStore with corrupt legacy snapshot should fail")
	}
}

func TestTierA_ImportLegacySnapshot(t *testing.T) {
	// Non-persistent stores and empty snapshots are no-ops.
	mem, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	if err := mem.importLegacySnapshot(); err != nil {
		t.Fatalf("import on memory store: %v", err)
	}

	dir := t.TempDir()
	empty := filepath.Join(dir, "guardian_versions.json")
	if err := os.WriteFile(empty, []byte(`{"records":{}}`), 0644); err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore(empty legacy): %v", err)
	}
	store.Close()

	// A snapshot with an asset path and a machinery path imports only the
	// asset, including an explicit current pointer.
	dir2 := t.TempDir()
	snapshot := `{
		"records": {
			"/partitions/demo/config.yaml": [
				{"logical_path":"/partitions/demo/config.yaml","content_sha256":"abc","committed_at":1},
				{"logical_path":"/partitions/demo/config.yaml","content_sha256":"def","committed_at":2}
			],
			"/.queues/tasks/1.json": [
				null,
				{"logical_path":"/.queues/tasks/1.json","version_id":"ignored"}
			]
		},
		"current": {"/partitions/demo/config.yaml":"explicit-version"}
	}`
	if err := os.WriteFile(filepath.Join(dir2, "guardian_versions.json"), []byte(snapshot), 0644); err != nil {
		t.Fatal(err)
	}
	store2, err := NewStore(dir2)
	if err != nil {
		t.Fatalf("NewStore(legacy): %v", err)
	}
	defer store2.Close()
	if _, err := os.Stat(filepath.Join(dir2, "guardian_versions.json.migrated")); err != nil {
		t.Fatalf("legacy snapshot was not renamed: %v", err)
	}
	if _, ok := store2.CurrentVersion("/partitions/demo/config.yaml"); !ok {
		t.Fatal("imported asset path has no current version")
	}
	if _, ok := store2.CurrentVersion("/.queues/tasks/1.json"); ok {
		t.Fatal("machinery path should not be persisted")
	}
}

func TestTierA_BackendAccessors(t *testing.T) {
	store, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if store.backend() != nil {
		t.Fatal("backend() should be nil by default")
	}
	backend := &fakeBackend{}
	store.UseBackend(backend, true)
	if store.backend() != backend {
		t.Fatal("backend() did not return the configured backend")
	}
	if b, fallback := store.backendState(); b != backend || !fallback {
		t.Fatalf("backendState = %v, %v", b, fallback)
	}

	if cloneStoredVersion(nil) != nil {
		t.Fatal("cloneStoredVersion(nil) should be nil")
	}
	rec := &Record{LogicalPath: "x", Content: []byte("data")}
	cloned := cloneStoredVersion(rec)
	if cloned.Content != nil || cloned.LogicalPath != "x" {
		t.Fatalf("cloneStoredVersion = %+v", cloned)
	}
	if rec.Content == nil {
		t.Fatal("cloneStoredVersion mutated the source")
	}
}

func TestTierA_ValidateExpectedVersionBranches(t *testing.T) {
	// Memory store: absent create when nothing exists, then conflict.
	store, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	path := "/partitions/demo/config.yaml"
	if err := store.validateExpectedVersionLocked(path, ""); err != nil {
		t.Fatalf("empty expected = %v", err)
	}
	if err := store.validateExpectedVersionLocked(path, "absent"); err != nil {
		t.Fatalf("absent with no record = %v", err)
	}
	if err := store.validateExpectedVersionLocked(path, "nope"); !errors.Is(err, ErrConflict) {
		t.Fatalf("missing record with expected id = %v", err)
	}

	rec, err := store.Commit(Commit{LogicalPath: path, Content: []byte("x"), CommittedAt: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.validateExpectedVersionLocked(path, "absent"); !errors.Is(err, ErrExists) {
		t.Fatalf("absent with live record = %v", err)
	}
	if err := store.validateExpectedVersionLocked(path, rec.GetVersionId()); err != nil {
		t.Fatalf("matching expected id = %v", err)
	}

	// The ephemeral map is consulted before the in-memory record map.
	eph := &Record{LogicalPath: "/.queues/q.json", VersionID: "eph-1"}
	store.mu.Lock()
	store.ephemeral["/.queues/q.json"] = eph
	store.mu.Unlock()
	if err := store.validateExpectedVersionLocked("/.queues/q.json", "eph-1"); err != nil {
		t.Fatalf("ephemeral expected id = %v", err)
	}
	if err := store.validateExpectedVersionLocked("/.queues/q.json", "absent"); !errors.Is(err, ErrExists) {
		t.Fatalf("ephemeral absent = %v", err)
	}
}

func TestTierA_PersistentCurrentRecordBranches(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	path := "/partitions/demo/config.yaml"
	if _, err := store.Commit(Commit{LogicalPath: path, Content: []byte("x"), CommittedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := store.validateExpectedVersionLocked(path, "absent"); !errors.Is(err, ErrExists) {
		t.Fatalf("persistent absent = %v", err)
	}

	// A missing key in the persistent store resolves to no record.
	if _, ok := store.currentRecordForCASLocked("/partitions/demo/missing.yaml"); ok {
		t.Fatal("missing persistent record should not exist")
	}

	// A closed db makes the lookup fail closed.
	store.mu.Lock()
	db := store.db
	store.db = nil
	store.mu.Unlock()
	_ = db.Close()
	if _, ok := store.currentRecordForCASLocked(path); ok {
		t.Fatal("closed db should not resolve a record")
	}
}

func TestTierA_CurrentRecordLockedMismatch(t *testing.T) {
	store, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.mu.Lock()
	store.current["/x"] = "missing-version"
	store.mu.Unlock()
	if _, ok := store.currentRecordLocked("/x"); ok {
		t.Fatal("current pointer to an unknown version should not resolve")
	}
}

func TestTierA_CacheContentBranches(t *testing.T) {
	store, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Empty content is never cached.
	store.CacheContent("/a", "v1", nil)
	if _, ok := store.CachedContent("/a", "v1"); ok {
		t.Fatal("empty content should not be cached")
	}

	store.CacheContent("/a", "v1", []byte("hello"))
	store.CacheContent("/a", "v1", []byte("ignored"))
	got, ok := store.CachedContent("/a", "v1")
	if !ok || string(got) != "hello" {
		t.Fatalf("CachedContent = %q, %v", got, ok)
	}
	got[0] = 'X'
	if again, _ := store.CachedContent("/a", "v1"); string(again) != "hello" {
		t.Fatal("CachedContent returned an aliased slice")
	}

	// Force the eviction loop by pretending the cache is nearly full.
	store.contentMu.Lock()
	store.contentBytes = guardianVersionsContentLimit - int64(len("new-content")) + 1
	store.contentCache["/old\x00old"] = []byte("old")
	store.contentQueue = append([]string{"/old\x00old"}, store.contentQueue...)
	store.contentMu.Unlock()
	store.CacheContent("/b", "v2", []byte("new-content"))
	if _, ok := store.CachedContent("/old", "old"); ok {
		t.Fatal("oldest entry should have been evicted")
	}
	if _, ok := store.CachedContent("/b", "v2"); !ok {
		t.Fatal("new entry should be cached")
	}
}

func TestTierA_ListCurrentUnderPrefixPersistent(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	paths := []string{
		"/partitions/a/config.yaml",
		"/partitions/a/intents/one.yaml",
		"/partitions/a/intents/two.yaml",
		"/partitions/b/config.yaml",
	}
	for i, p := range paths {
		if _, err := store.Commit(Commit{LogicalPath: p, Content: []byte{byte(i)}, CommittedAt: int64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	// Ephemeral paths are included and tombstones skipped.
	store.mu.Lock()
	store.ephemeral["/.queues/x.json"] = &Record{LogicalPath: "/.queues/x.json", VersionID: "e"}
	store.ephemeral["/.queues/dead.json"] = &Record{LogicalPath: "/.queues/dead.json", VersionID: "d", Tombstone: true}
	store.ephemeral["/.queues/nil.json"] = nil
	store.mu.Unlock()

	got := store.ListCurrentUnderPrefix("/partitions/a/", 0)
	if len(got) != 3 {
		t.Fatalf("ListCurrentUnderPrefix = %d, want 3", len(got))
	}
	// A limit truncates the result.
	if limited := store.ListCurrentUnderPrefix("/partitions/a/", 2); len(limited) != 2 {
		t.Fatalf("limited result = %d, want 2", len(limited))
	}
	// Prefixes without a trailing slash are normalised.
	if got := store.ListCurrentUnderPrefix("/partitions/a", 10); len(got) != 3 {
		t.Fatalf("normalised prefix = %d, want 3", len(got))
	}
}

func TestTierA_CommitEmptyBatch(t *testing.T) {
	store, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if versions, err := store.CommitBatch(nil); err != nil || versions != nil {
		t.Fatalf("CommitBatch(nil) = %v, %v", versions, err)
	}
}

func TestTierA_CommitBatchBackendFallback(t *testing.T) {
	backend := &fakeBackend{
		commitFn: func(context.Context, []Commit) ([]*pb.GuardianFileVersion, error) {
			return nil, errors.New("backend down")
		},
	}
	store, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.UseBackend(backend, true)

	versions, err := store.CommitBatch([]Commit{
		{LogicalPath: "/partitions/a/config.yaml", Content: []byte("x"), CommittedAt: 1},
		{LogicalPath: "/.queues/local.json", Content: []byte("y"), CommittedAt: 2},
	})
	if err != nil {
		t.Fatalf("fallback commit: %v", err)
	}
	if len(versions) != 2 || versions[0] == nil || versions[1] == nil {
		t.Fatalf("fallback versions = %+v", versions)
	}

	// Without fallback the backend error is returned.
	store2, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()
	store2.UseBackend(backend, false)
	if _, err := store2.CommitBatch([]Commit{{LogicalPath: "/partitions/a/config.yaml"}}); err == nil {
		t.Fatal("backend error should be returned without fallback")
	}
}
