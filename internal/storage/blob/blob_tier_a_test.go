package blob

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/radryc/monofs/internal/storage"
	"github.com/radryc/monofs/internal/storage/blob/layout"
)

func tierADigest(fill string) string {
	return strings.Repeat(fill, 64)
}

func TestTierA_V2CacheNilAndExpiry(t *testing.T) {
	var c *v2Cache
	if m, _, ok := c.getManifest("aa"); m != nil || ok {
		t.Fatal("nil cache getManifest")
	}
	if c.seenShards() != 0 {
		t.Fatal("nil cache seenShards")
	}
	c.putManifest("aa", layout.NewManifest("aa"), "e")
	c.putIndex("aa/p", map[string]struct{}{"x": {}})
	c.invalidateIndex("aa", "p")

	c = newV2Cache()
	if _, _, ok := c.getManifest("aa"); ok {
		t.Fatal("empty cache should miss")
	}
	if _, ok := c.getIndex("aa/p"); ok {
		t.Fatal("empty index cache should miss")
	}
	m := layout.NewManifest("aa")
	c.putManifest("aa", m, "e1")
	got, etag, ok := c.getManifest("aa")
	if !ok || etag != "e1" || got == nil {
		t.Fatalf("getManifest = %+v, %q, %v", got, etag, ok)
	}
	// The cached manifest is a clone.
	got.Shard = "mutated"
	again, _, _ := c.getManifest("aa")
	if again.Shard != "aa" {
		t.Fatal("cache exposed its internal manifest")
	}
	// A nil manifest is ignored.
	c.putManifest("bb", nil, "e")
	if _, _, ok := c.getManifest("bb"); ok {
		t.Fatal("nil manifest should not be cached")
	}
	// Expired entries miss.
	c.mu.Lock()
	c.manifests["cc"] = v2CachedManifest{manifest: layout.NewManifest("cc"), expires: time.Now().Add(-time.Second)}
	c.mu.Unlock()
	if _, _, ok := c.getManifest("cc"); ok {
		t.Fatal("expired manifest should miss")
	}

	set := map[string]struct{}{"a": {}}
	c.putIndex("aa/p1", set)
	if got, ok := c.getIndex("aa/p1"); !ok || len(got) != 1 {
		t.Fatalf("getIndex = %v, %v", got, ok)
	}
	c.putIndex("aa/p2", nil)
	if _, ok := c.getIndex("aa/p2"); ok {
		t.Fatal("nil index should not be cached")
	}
	c.mu.Lock()
	c.indexes["aa/p3"] = v2CachedIndex{set: set, expires: time.Now().Add(-time.Second)}
	c.mu.Unlock()
	if _, ok := c.getIndex("aa/p3"); ok {
		t.Fatal("expired index should miss")
	}
	c.invalidateIndex("aa", "p1")
	if _, ok := c.getIndex("aa/p1"); ok {
		t.Fatal("invalidated index still present")
	}
	if c.seenShards() == 0 {
		t.Fatal("seenShards should count recorded shards")
	}

	// Filling the cache resets it.
	c.mu.Lock()
	c.manifests = make(map[string]v2CachedManifest, v2CacheMaxEntries)
	for i := 0; i < v2CacheMaxEntries; i++ {
		c.manifests[fmt.Sprintf("s%04d", i)] = v2CachedManifest{}
	}
	c.mu.Unlock()
	c.putManifest("fresh", layout.NewManifest("fresh"), "e")
	if _, _, ok := c.getManifest("fresh"); !ok {
		t.Fatal("manifest should be cached after a reset")
	}
}

func TestTierA_V2KeysAndNormalization(t *testing.T) {
	bb := NewBlobBackend()
	bb.config.Cloud.S3Prefix = "/pre/"
	bb.config.StorageType = storage.StorageTypeS3
	if got := bb.v2ObjectKey("/packs/x"); got != "/pre/packs/x" {
		t.Fatalf("v2ObjectKey s3 = %q", got)
	}
	bb.config.StorageType = storage.StorageTypeGCS
	bb.config.Cloud.GCSPrefix = "gpre"
	if got := bb.v2ObjectKey("packs/x"); got != "gpre/packs/x" {
		t.Fatalf("v2ObjectKey gcs = %q", got)
	}
	bb.config.StorageType = storage.StorageTypeLocal
	bb.config.Cloud.S3Prefix = ""
	if got := bb.v2ObjectKey("packs/x"); got != "packs/x" {
		t.Fatalf("v2ObjectKey local = %q", got)
	}

	cases := map[string]string{
		"sha256:abc": "abc",
		"sha256-abc": "abc",
		"  abc  ":    "abc",
		"a/b":        "",
		"a\\b":       "",
		"..":         "",
		"":           "",
	}
	for in, want := range cases {
		if got := normalizeV2Entry(in); got != want {
			t.Errorf("normalizeV2Entry(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTierA_V2WritePackValidation(t *testing.T) {
	backend, _ := newV2Backend(t)
	ctx := context.Background()

	if _, err := backend.v2WritePack(ctx, "zz", "p", map[string][]byte{"aa": {1}}); err == nil {
		t.Fatal("invalid shard should fail")
	}
	if _, err := backend.v2WritePack(ctx, "aa", "", map[string][]byte{"aa": {1}}); err == nil {
		t.Fatal("empty pack id should fail")
	}
	if _, err := backend.v2WritePack(ctx, "aa", "p", nil); err == nil {
		t.Fatal("empty pack should fail")
	}
	noPipeline, _ := newV2Backend(t)
	noPipeline.pipeline = nil
	if _, err := noPipeline.v2WritePack(ctx, "aa", "p", map[string][]byte{"aa": {1}}); err == nil {
		t.Fatal("nil pipeline should fail")
	}
	noUpload, _ := newV2Backend(t)
	noUpload.uploadArchiveFunc = nil
	if _, err := noUpload.v2WritePack(ctx, "aa", "p", map[string][]byte{"aa": {1}}); err == nil {
		t.Fatal("nil upload should fail")
	}
	if _, err := backend.v2WritePack(ctx, "aa", "p", map[string][]byte{"a/b": {1}}); err == nil {
		t.Fatal("invalid entry should fail")
	}

	uploadErr, _ := newV2Backend(t)
	uploadErr.uploadArchiveFunc = func(context.Context, string) error { return errors.New("upload down") }
	if _, err := uploadErr.v2WritePack(ctx, "ab", "p2", map[string][]byte{tierADigest("b"): {1}}); err == nil {
		t.Fatal("upload failure should fail")
	}

	// A successful write returns a sealed ref.
	ref, err := backend.v2WritePack(ctx, "ac", "p3", map[string][]byte{tierADigest("c"): []byte("data")})
	if err != nil || !ref.Sealed || ref.Blobs != 1 {
		t.Fatalf("v2WritePack = %+v, %v", ref, err)
	}
}

type errGetV2Store struct {
	*memV2Store
	getErr  error
	putErr  error
	delErr  error
	putData []byte
}

func (e *errGetV2Store) Get(ctx context.Context, key string) ([]byte, string, error) {
	if e.getErr != nil {
		return nil, "", e.getErr
	}
	return e.memV2Store.Get(ctx, key)
}

func (e *errGetV2Store) Put(ctx context.Context, key string, data []byte, ifMatch, ifNoneMatch string) (string, error) {
	if e.putErr != nil {
		return "", e.putErr
	}
	e.putData = append([]byte(nil), data...)
	return e.memV2Store.Put(ctx, key, data, ifMatch, ifNoneMatch)
}

func (e *errGetV2Store) Delete(ctx context.Context, key string) error {
	if e.delErr != nil {
		return e.delErr
	}
	return e.memV2Store.Delete(ctx, key)
}

func TestTierA_V2StoreBlobAndAddPackErrors(t *testing.T) {
	backend, _ := newV2Backend(t)
	ctx := context.Background()

	if err := backend.v2StoreBlob(ctx, "not-a-digest", []byte("x")); err == nil {
		t.Fatal("invalid digest should fail")
	}
	if err := backend.v2StoreBlob(ctx, tierADigest("d"), []byte("x")); err != nil {
		t.Fatalf("v2StoreBlob: %v", err)
	}

	// addV2Pack seals an existing unsealed pack and is idempotent.
	m := layout.NewManifest("ee")
	unsealed := layout.PackRef{ID: "old", Sealed: false}
	if err := m.AddPack(unsealed); err != nil {
		t.Fatal(err)
	}
	etag, err := backend.CompareAndSwap(ctx, "ee", "", m)
	if err != nil {
		t.Fatalf("seed manifest: %v", err)
	}
	ref := layout.PackRef{ID: "new", Sealed: true}
	if err := backend.addV2Pack(ctx, "ee", ref); err != nil {
		t.Fatalf("addV2Pack: %v", err)
	}
	got, _, err := backend.ReadManifest(ctx, "ee")
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := got.Find("old"); !ok || !p.Sealed {
		t.Fatalf("old pack not sealed: %+v", got)
	}
	if _, ok := got.Find("new"); !ok {
		t.Fatal("new pack missing")
	}
	// Adding the same ref again does not duplicate it.
	if err := backend.addV2Pack(ctx, "ee", ref); err != nil {
		t.Fatalf("repeat addV2Pack: %v", err)
	}
	_ = etag

	// CAS always conflicted: addV2Pack exhausts retries.
	conflict, conflictMem := newV2Backend(t)
	conflict.v2Objects = &conflictStore{memV2Store: conflictMem}
	if err := conflict.addV2Pack(ctx, "ff", layout.PackRef{ID: "x", Sealed: true}); err == nil {
		t.Fatal("exhausted CAS should fail")
	}

	// A non-conflict CAS error is returned immediately.
	bad, _ := newV2Backend(t)
	bad.v2Objects = &errGetV2Store{memV2Store: newMemV2Store(), putErr: errors.New("put down")}
	if err := bad.addV2Pack(ctx, "11", layout.PackRef{ID: "x", Sealed: true}); err == nil {
		t.Fatal("non-conflict CAS error should fail")
	}

	// A read error aborts immediately.
	readBad, _ := newV2Backend(t)
	readBad.v2Objects = &errGetV2Store{memV2Store: newMemV2Store(), getErr: errors.New("get down")}
	if err := readBad.addV2Pack(ctx, "22", layout.PackRef{ID: "x", Sealed: true}); err == nil {
		t.Fatal("read error should fail")
	}
}

type conflictStore struct{ *memV2Store }

func (c *conflictStore) Get(ctx context.Context, key string) ([]byte, string, error) {
	return c.memV2Store.Get(ctx, key)
}
func (c *conflictStore) Put(context.Context, string, []byte, string, string) (string, error) {
	return "", layout.ErrVersionConflict
}

func TestTierA_V2FindBlobBranches(t *testing.T) {
	plain := newTestBlobBackend(t)
	ctx := context.Background()
	if ref, ok, err := plain.v2FindBlob(ctx, tierADigest("a")); ok || err != nil || ref.archivePath != "" {
		t.Fatalf("read-disabled v2FindBlob = %+v, %v, %v", ref, ok, err)
	}

	backend, _ := newV2Backend(t)
	if _, ok, err := backend.v2FindBlob(ctx, "not-a-digest"); ok || err != nil {
		t.Fatalf("invalid digest = %v, %v", ok, err)
	}
	if _, ok, err := backend.v2FindBlob(ctx, tierADigest("9")); ok || err != nil {
		t.Fatalf("missing manifest = %v, %v", ok, err)
	}

	// Manifest read errors are returned.
	bad, _ := newV2Backend(t)
	bad.v2Objects = &errGetV2Store{memV2Store: newMemV2Store(), getErr: errors.New("get down")}
	if _, _, err := bad.v2FindBlob(ctx, tierADigest("8")); err == nil {
		t.Fatal("manifest read error should surface")
	}

	// A manifest with an unreadable index is skipped, resolving to a miss.
	shard := "77"
	m := layout.NewManifest(shard)
	if err := m.AddPack(layout.PackRef{ID: "p1", Sealed: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.CompareAndSwap(ctx, shard, "", m); err != nil {
		t.Fatal(err)
	}
	hash := shard + tierADigest("0")[2:]
	if _, ok, err := backend.v2FindBlob(ctx, hash); ok || err != nil {
		t.Fatalf("unreadable index should miss: %v, %v", ok, err)
	}
}

func TestTierA_V2ManifestIndexCaching(t *testing.T) {
	backend, mem := newV2Backend(t)
	ctx := context.Background()
	shard := "33"
	m := layout.NewManifest(shard)
	if err := m.AddPack(layout.PackRef{ID: "p1", Sealed: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.CompareAndSwap(ctx, shard, "", m); err != nil {
		t.Fatal(err)
	}
	// Cached manifest is reused even after the backing store disappears.
	first, err := backend.v2Manifest(ctx, shard)
	if err != nil {
		t.Fatal(err)
	}
	mem.mu.Lock()
	delete(mem.data, backend.v2ObjectKey(layout.ManifestKey(shard)))
	mem.mu.Unlock()
	second, err := backend.v2Manifest(ctx, shard)
	if err != nil || second.Shard != first.Shard {
		t.Fatalf("cached v2Manifest = %+v, %v", second, err)
	}

	// Index caching.
	indexKey := layout.IndexKey(shard, "p1")
	data, _ := json.Marshal([]string{"sha256:" + tierADigest("a"), tierADigest("b")})
	if _, err := mem.Put(ctx, backend.v2ObjectKey(indexKey), data, "", ""); err != nil {
		t.Fatal(err)
	}
	set, err := backend.v2Index(ctx, shard, "p1")
	if err != nil || len(set) != 3 {
		t.Fatalf("v2Index = %v, %v", set, err)
	}
	// Cached index is reused.
	_ = mem.Delete(ctx, backend.v2ObjectKey(indexKey))
	if _, err := backend.v2Index(ctx, shard, "p1"); err != nil {
		t.Fatalf("cached v2Index: %v", err)
	}
	// Missing index errors.
	if _, err := backend.v2Index(ctx, shard, "missing"); err == nil {
		t.Fatal("missing index should fail")
	}
}

func TestTierA_ReadManifestCompareAndSwapIndex(t *testing.T) {
	plain := newTestBlobBackend(t)
	ctx := context.Background()
	if _, _, err := plain.ReadManifest(ctx, "aa"); err == nil {
		t.Fatal("ReadManifest without object store should fail")
	}
	if _, err := plain.CompareAndSwap(ctx, "aa", "", layout.NewManifest("aa")); err == nil {
		t.Fatal("CompareAndSwap without object store should fail")
	}
	if _, err := plain.ReadIndex(ctx, "aa", "p"); err == nil {
		t.Fatal("ReadIndex without object store should fail")
	}
	if err := plain.DeletePack(ctx, "aa", "p"); err == nil {
		t.Fatal("DeletePack without object store should fail")
	}
	if _, err := plain.RewritePack(ctx, "aa", "t", nil); err == nil {
		t.Fatal("RewritePack without object store should fail")
	}

	backend, mem := newV2Backend(t)
	if _, err := backend.CompareAndSwap(ctx, "aa", "", nil); err == nil {
		t.Fatal("nil manifest should fail")
	}
	// Bad manifest JSON.
	if _, err := mem.Put(ctx, backend.v2ObjectKey(layout.ManifestKey("aa")), []byte("not json"), "", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := backend.ReadManifest(ctx, "aa"); err == nil {
		t.Fatal("bad manifest JSON should fail")
	}
	// Manifest not found maps to ErrManifestNotFound.
	if _, _, err := backend.ReadManifest(ctx, "zz"); !errors.Is(err, layout.ErrManifestNotFound) {
		t.Fatalf("missing manifest error = %v", err)
	}
	// Bad index JSON.
	if _, err := mem.Put(ctx, backend.v2ObjectKey(layout.IndexKey("aa", "p")), []byte("bad"), "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.ReadIndex(ctx, "aa", "p"); err == nil {
		t.Fatal("bad index JSON should fail")
	}
}

func TestTierA_RewriteAndDeletePack(t *testing.T) {
	backend, mem := newV2Backend(t)
	ctx := context.Background()
	id := tierADigest("5")
	content := []byte("rewrite-me")
	if err := backend.v2StoreBlob(ctx, id, content); err != nil {
		t.Fatal(err)
	}
	shard := id[:2]
	m, _, err := backend.ReadManifest(ctx, shard)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Packs) != 1 {
		t.Fatalf("packs = %+v", m.Packs)
	}
	ref, err := backend.RewritePack(ctx, shard, "target", m.Packs)
	if err != nil {
		t.Fatalf("RewritePack: %v", err)
	}
	if ref.ID != "target" || ref.Blobs != 1 {
		t.Fatalf("RewritePack ref = %+v", ref)
	}

	// A source pack whose index lists an unknown hash yields no live entries.
	m2 := layout.NewManifest("66")
	if err := m2.AddPack(layout.PackRef{ID: "dead", Sealed: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.CompareAndSwap(ctx, "66", "", m2); err != nil {
		t.Fatal(err)
	}
	// The pack file itself must exist locally for the reader to open it.
	deadRef, err := backend.v2WritePack(ctx, "66", "dead", map[string][]byte{tierADigest("e"): []byte("x")})
	if err != nil {
		t.Fatal(err)
	}
	// Overwrite the index so it lists a digest that is not in the pack.
	deadData, _ := json.Marshal([]string{tierADigest("f")})
	if _, err := mem.Put(ctx, backend.v2ObjectKey(layout.IndexKey("66", "dead")), deadData, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.RewritePack(ctx, "66", "target2", []layout.PackRef{deadRef}); err == nil {
		t.Fatal("no live entries should fail the rewrite")
	}

	// DeletePack removes both objects and local files.
	packPath := backend.v2LocalPack(shard, "target")
	if _, err := os.Stat(packPath); err != nil {
		t.Fatalf("pack file missing before delete: %v", err)
	}
	if err := backend.DeletePack(ctx, shard, "target"); err != nil {
		t.Fatalf("DeletePack: %v", err)
	}
	if _, err := os.Stat(packPath); !os.IsNotExist(err) {
		t.Fatalf("pack file still present: %v", err)
	}
	if _, _, err := mem.Get(ctx, backend.v2ObjectKey(layout.PackKey(shard, "target"))); err == nil {
		t.Fatal("pack object still present")
	}

	// Object-store delete errors are surfaced, not-found is ignored.
	delBad, _ := newV2Backend(t)
	delBad.v2Objects = &errGetV2Store{memV2Store: newMemV2Store(), delErr: errors.New("delete down")}
	if err := delBad.DeletePack(ctx, shard, "missing"); err == nil {
		t.Fatal("delete error should surface")
	}
}

func TestTierA_V2EnsureLocalPackAndCounts(t *testing.T) {
	backend, _ := newV2Backend(t)
	ctx := context.Background()
	// A missing local pack is downloaded via the cloud hook.
	id := tierADigest("7")
	if err := backend.v2StoreBlob(ctx, id, []byte("count")); err != nil {
		t.Fatal(err)
	}
	shard := id[:2]
	m, _, err := backend.ReadManifest(ctx, shard)
	if err != nil {
		t.Fatal(err)
	}
	packID := m.Packs[0].ID
	packPath := backend.v2LocalPack(shard, packID)
	if err := os.Remove(packPath); err != nil {
		t.Fatal(err)
	}
	if got, err := backend.v2EnsureLocalPack(ctx, shard, packID); err != nil || got != packPath {
		t.Fatalf("v2EnsureLocalPack = %q, %v", got, err)
	}
	// A download failure surfaces.
	bad, _ := newV2Backend(t)
	bad.openCloudReader = func(string) (io.ReadCloser, error) { return nil, errors.New("no cloud") }
	if _, err := bad.v2EnsureLocalPack(ctx, shard, "missing"); err == nil {
		t.Fatal("download failure should surface")
	}

	packs, manifests := backend.v2Counts()
	if packs == 0 || manifests == 0 {
		t.Fatalf("v2Counts = %d packs, %d manifests", packs, manifests)
	}
	// A cache dir with no v2 tree reports no packs.
	empty, _ := newV2Backend(t)
	empty.config.CacheDir = t.TempDir()
	if packs, _ := empty.v2Counts(); packs != 0 {
		t.Fatalf("empty v2Counts packs = %d", packs)
	}

	// RunCompactor is a no-op when v2 reads are disabled.
	plain := newTestBlobBackend(t)
	if res, err := plain.RunCompactor(ctx, layout.CompactionConfig{}); err != nil || res.ShardsScanned != 0 {
		t.Fatalf("disabled RunCompactor = %+v, %v", res, err)
	}
}

func TestTierA_UploadWALInitAndPersist(t *testing.T) {
	dir := t.TempDir()
	archiveDir := filepath.Join(dir, "archives")
	if err := os.MkdirAll(archiveDir, 0755); err != nil {
		t.Fatal(err)
	}

	// No cloud upload configured: no-op.
	local := &BlobBackend{walPending: make(map[string]struct{})}
	if err := local.initUploadWAL(archiveDir); err != nil {
		t.Fatal(err)
	}

	bb := &BlobBackend{walPending: make(map[string]struct{}), uploadArchiveFunc: func(context.Context, string) error { return nil }}
	if err := bb.initUploadWAL(archiveDir); err != nil {
		t.Fatalf("missing WAL should be fine: %v", err)
	}
	if err := os.WriteFile(bb.walPath, []byte(`["/a"," ", "/b"]`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := bb.initUploadWAL(archiveDir); err != nil {
		t.Fatalf("initUploadWAL: %v", err)
	}
	if len(bb.walPending) != 2 {
		t.Fatalf("pending = %v", bb.walPending)
	}
	// Bad JSON and read errors surface.
	if err := os.WriteFile(bb.walPath, []byte("not json"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := bb.initUploadWAL(archiveDir); err == nil {
		t.Fatal("bad WAL JSON should fail")
	}
	if err := os.Remove(bb.walPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(bb.walPath, 0755); err != nil {
		t.Fatal(err)
	}
	if err := bb.initUploadWAL(archiveDir); err == nil {
		t.Fatal("a WAL directory should fail")
	}

	// persistUploadWALLocked without a path is a no-op.
	noPath := &BlobBackend{walPending: map[string]struct{}{"x": {}}}
	if err := noPath.persistUploadWALLocked(); err != nil {
		t.Fatal(err)
	}
}

func TestTierA_UploadWALAddRemove(t *testing.T) {
	dir := t.TempDir()
	bb := &BlobBackend{walPending: make(map[string]struct{})}
	bb.walPath = filepath.Join(dir, "upload.wal.json")

	if err := bb.walAdd("/archive/one.pack"); err != nil {
		t.Fatalf("walAdd: %v", err)
	}
	if _, ok := bb.walPending["/archive/one.pack"]; !ok {
		t.Fatal("archive not recorded")
	}
	// Adding the same path is idempotent.
	if err := bb.walAdd("/archive/one.pack"); err != nil {
		t.Fatal(err)
	}
	if bb.walRecordedTotal.Load() != 1 {
		t.Fatalf("recorded = %d", bb.walRecordedTotal.Load())
	}

	// A persist failure rolls back the addition.
	bad := &BlobBackend{walPending: make(map[string]struct{})}
	bad.walPath = filepath.Join(dir, "missing-dir", "wal.json")
	if err := bad.walAdd("/x"); err == nil {
		t.Fatal("persist failure should surface")
	}
	if _, ok := bad.walPending["/x"]; ok {
		t.Fatal("failed addition was not rolled back")
	}

	if err := bb.walRemove("/archive/one.pack"); err != nil {
		t.Fatalf("walRemove: %v", err)
	}
	if _, ok := bb.walPending["/archive/one.pack"]; ok {
		t.Fatal("archive not removed")
	}
	// Removing an unknown path is a no-op.
	if err := bb.walRemove("/none"); err != nil {
		t.Fatal(err)
	}

	// A persist failure on removal restores the entry.
	bad.walPending["/y"] = struct{}{}
	if err := bad.walRemove("/y"); err == nil {
		t.Fatal("persist failure on removal should surface")
	}
	if _, ok := bad.walPending["/y"]; !ok {
		t.Fatal("removal was not rolled back")
	}
}

func TestTierA_ReplayAndBackfillUploadWAL(t *testing.T) {
	// No cloud upload: replay and backfill are no-ops.
	local := &BlobBackend{walPending: map[string]struct{}{"/x": {}}}
	local.replayUploadWAL(context.Background())
	local.backfillCloudArchiveIndexes(context.Background())

	dir := t.TempDir()
	bb := &BlobBackend{
		walPending:        make(map[string]struct{}),
		archivePaths:      make(map[string]bool),
		uploadArchiveFunc: func(context.Context, string) error { return nil },
		walPath:           filepath.Join(dir, "wal.json"),
	}
	// A missing archive is dropped from the WAL.
	bb.walPending["/missing.pack"] = struct{}{}
	bb.replayUploadWAL(context.Background())
	if _, ok := bb.walPending["/missing.pack"]; ok {
		t.Fatal("missing archive should be dropped from the WAL")
	}

	// An existing archive is queued synchronously (no queue configured).
	archive := filepath.Join(dir, "exists.pack")
	if err := os.WriteFile(archive, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	bb.walPending[archive] = struct{}{}
	bb.replayUploadWAL(context.Background())
	if bb.walReplayedTotal.Load() == 0 {
		t.Fatal("replay should count the existing archive")
	}
	if _, ok := bb.walPending[archive]; ok {
		t.Fatal("uploaded archive should leave the WAL")
	}
}

func TestTierA_BackfillCloudArchiveIndexes(t *testing.T) {
	dir := t.TempDir()
	backend := newTestBlobBackend(t)
	backend.uploadArchiveFunc = func(context.Context, string) error { return nil }
	backend.headCloudObject = func(string) (cloudObjectInfo, bool) { return cloudObjectInfo{}, false }
	corrupt := filepath.Join(dir, "chunk.pack")
	if err := os.WriteFile(corrupt, []byte("not an archive"), 0644); err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	backend.archivePaths[corrupt] = true
	backend.mu.Unlock()
	// archiveHashes fails on the corrupt archive: the entry is skipped.
	backend.backfillCloudArchiveIndexes(context.Background())

	// A valid archive without a sidecar gets one written and uploaded.
	id := tierADigest("6")
	if err := backend.StoreBlob(id, []byte("index-me")); err != nil {
		t.Fatal(err)
	}
	backend.mu.RLock()
	path := backend.blobIndex[id].archivePath
	backend.mu.RUnlock()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("archive missing: %v", err)
	}
	_ = os.Remove(path + archiveIndexSuffix)
	backend.backfillCloudArchiveIndexes(context.Background())
	if _, err := os.Stat(path + archiveIndexSuffix); err != nil {
		t.Fatalf("sidecar not backfilled: %v", err)
	}
}

func TestTierA_QueueCloudUpload(t *testing.T) {
	if err := (&BlobBackend{}).queueCloudUpload("/x"); err != nil {
		t.Fatalf("no cloud upload should be a no-op: %v", err)
	}

	closed := &BlobBackend{uploadArchiveFunc: func(context.Context, string) error { return nil }}
	closed.closed.Store(true)
	if err := closed.queueCloudUpload("/x"); err == nil {
		t.Fatal("closed backend should refuse uploads")
	}

	dir := t.TempDir()
	uploaded := 0
	bb := &BlobBackend{
		walPending:        make(map[string]struct{}),
		uploadArchiveFunc: func(context.Context, string) error { uploaded++; return nil },
		walPath:           filepath.Join(dir, "wal.json"),
	}
	if err := bb.queueCloudUpload("/x"); err != nil {
		t.Fatalf("synchronous upload: %v", err)
	}
	if uploaded != 1 {
		t.Fatalf("uploaded = %d", uploaded)
	}

	// The worker queue path, including a full queue falling back to blocking.
	bb.cloudUploadQueue = make(chan cloudArchiveUploadJob, 1)
	bb.cloudUploadQueue <- cloudArchiveUploadJob{archivePath: "/already"}
	done := make(chan error, 1)
	go func() { done <- bb.queueCloudUpload("/queued") }()
	job := <-bb.cloudUploadQueue
	if job.archivePath != "/already" {
		t.Fatalf("unexpected first job: %+v", job)
	}
	job = <-bb.cloudUploadQueue
	if job.archivePath != "/queued" {
		t.Fatalf("unexpected queued job: %+v", job)
	}
	if err := <-done; err != nil {
		t.Fatalf("queueCloudUpload: %v", err)
	}

	// uploadArchiveNow records failures and clears the WAL on success.
	fail := &BlobBackend{
		walPending:        make(map[string]struct{}),
		uploadArchiveFunc: func(context.Context, string) error { return errors.New("down") },
	}
	if err := fail.uploadArchiveNow("/x"); err == nil {
		t.Fatal("upload failure should surface")
	}
	if fail.storageHealthy.Load() {
		t.Fatal("storage should be marked unhealthy")
	}
	if err := bb.uploadArchiveNow("/ok"); err != nil {
		t.Fatalf("uploadArchiveNow: %v", err)
	}
	if !bb.storageHealthy.Load() {
		t.Fatal("storage should be marked healthy")
	}
}

func TestTierA_CloudBackupScanner(t *testing.T) {
	// Not configured: no scanner.
	local := &BlobBackend{}
	local.startCloudBackupScanner()
	if local.scannerStop != nil {
		t.Fatal("scanner should not start without cloud")
	}

	bb := &BlobBackend{
		archivePaths:      make(map[string]bool),
		walPending:        make(map[string]struct{}),
		uploadArchiveFunc: func(context.Context, string) error { return nil },
	}
	bb.startCloudBackupScanner()
	if bb.scannerStop == nil {
		t.Fatal("scanner did not start")
	}
	// Starting twice keeps the existing scanner.
	first := bb.scannerStop
	bb.startCloudBackupScanner()
	if bb.scannerStop != first {
		t.Fatal("scanner restarted")
	}
	close(bb.scannerStop)
	bb.scannerWG.Wait()
	bb.scannerStop = nil

	// runCloudBackupScan repairs a missing archive and removes it from the WAL.
	dir := t.TempDir()
	archive := filepath.Join(dir, "a.pack")
	if err := os.WriteFile(archive, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	repair := &BlobBackend{
		archivePaths:      map[string]bool{archive: true},
		walPending:        map[string]struct{}{archive: {}},
		uploadArchiveFunc: func(context.Context, string) error { return nil },
		headCloudObject:   func(string) (cloudObjectInfo, bool) { return cloudObjectInfo{}, false },
	}
	repair.runCloudBackupScan()
	if _, ok := repair.walPending[archive]; ok {
		t.Fatal("repaired archive should leave the WAL")
	}

	// A failing repair leaves the archive pending.
	broken := &BlobBackend{
		archivePaths:      map[string]bool{archive: true},
		walPending:        map[string]struct{}{archive: {}},
		uploadArchiveFunc: func(context.Context, string) error { return errors.New("down") },
		headCloudObject:   func(string) (cloudObjectInfo, bool) { return cloudObjectInfo{}, false },
	}
	broken.runCloudBackupScan()
	if _, ok := broken.walPending[archive]; !ok {
		t.Fatal("failed repair should keep the WAL entry")
	}
}

func TestTierA_CloudObjectHooks(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "archives", "sid", "chunk.pack")
	if err := os.MkdirAll(filepath.Dir(archive), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, []byte("payload"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := fileSHA256(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("fileSHA256 on a missing file should fail")
	}

	bb := &BlobBackend{config: storage.BackendConfig{CacheDir: dir}}
	bb.openCloudReader = func(string) (io.ReadCloser, error) { return nil, errors.New("not found") }
	if got := bb.cloudKey(archive); got != "sid/chunk.pack" {
		t.Fatalf("cloudKey = %q", got)
	}
	bb.config.Cloud.S3Prefix = "pre"
	bb.config.StorageType = storage.StorageTypeS3
	if got := bb.cloudKey(archive); got != "pre/sid/chunk.pack" {
		t.Fatalf("cloudKey with prefix = %q", got)
	}

	// No upload configured.
	if err := bb.ensureArchiveInCloud(context.Background(), archive); err == nil {
		t.Fatal("ensureArchiveInCloud without upload should fail")
	}

	uploads := 0
	bb.uploadArchiveFunc = func(context.Context, string) error { uploads++; return nil }
	bb.headCloudObject = func(string) (cloudObjectInfo, bool) { return cloudObjectInfo{}, false }
	if err := bb.ensureArchiveInCloud(context.Background(), archive); err != nil {
		t.Fatal(err)
	}
	if uploads != 1 {
		t.Fatalf("uploads = %d", uploads)
	}

	// A matching object with a missing sidecar triggers a sidecar-only upload.
	bb.config.StorageType = storage.StorageTypeLocal
	sha, err := fileSHA256(archive)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive+archiveIndexSuffix, []byte("[]"), 0644); err != nil {
		t.Fatal(err)
	}
	bb.headCloudObject = func(key string) (cloudObjectInfo, bool) {
		if strings.HasSuffix(key, archiveIndexSuffix) {
			return cloudObjectInfo{}, false
		}
		return cloudObjectInfo{Size: int64(len("payload")), SHA256: sha}, true
	}
	bb.uploadArchiveFunc = func(context.Context, string) error { uploads++; return nil }
	// The index upload path for a non-S3/GCS type is a no-op, which is enough
	// to exercise the repair branch.
	if err := bb.ensureArchiveInCloud(context.Background(), archive); err != nil {
		t.Fatalf("repair sidecar: %v", err)
	}

	// Size and hash mismatches request a full upload.
	bb.config.StorageType = storage.StorageTypeLocal
	bb.headCloudObject = func(string) (cloudObjectInfo, bool) {
		return cloudObjectInfo{Size: 1, SHA256: "other"}, true
	}
	if err := bb.ensureArchiveInCloud(context.Background(), archive); err != nil {
		t.Fatal(err)
	}
	bb.headCloudObject = func(string) (cloudObjectInfo, bool) { return cloudObjectInfo{}, false }
	if bb.cloudArchiveMatches(archive) {
		t.Fatal("missing cloud object should not match")
	}
	bb.headCloudObject = func(string) (cloudObjectInfo, bool) {
		return cloudObjectInfo{Size: int64(len("payload"))}, true
	}
	if !bb.cloudArchiveMatches(archive) {
		t.Fatal("size-only match should succeed")
	}
	if !bb.cloudArchiveExists(archive) {
		t.Fatal("cloudArchiveExists should be true")
	}
	bb.headCloudObject = nil
	if bb.cloudArchiveExists(archive) || bb.cloudArchiveMatches(archive) {
		t.Fatal("nil head hook should not match")
	}
	if bb.cloudArchiveIndexExists(archive) {
		t.Fatal("nil head hook should not report an index")
	}
	if err := bb.uploadArchiveIndex(context.Background(), archive); err != nil {
		t.Fatalf("local uploadArchiveIndex should be a no-op: %v", err)
	}

	// isMissingCloudObject recognises common not-found errors.
	for _, msg := range []string{"not found", "NoSuchKey", "statuscode=404", "storage: object doesn't exist"} {
		if !bb.isMissingCloudObject(errors.New(msg)) {
			t.Errorf("isMissingCloudObject(%q) = false", msg)
		}
	}
	if bb.isMissingCloudObject(nil) || bb.isMissingCloudObject(errors.New("other")) {
		t.Fatal("unexpected missing-object classification")
	}
	if got := bb.bucketName(); got != "" {
		t.Fatalf("local bucketName = %q", got)
	}
}

func TestTierA_DownloadFromCloud(t *testing.T) {
	dir := t.TempDir()
	bb := &BlobBackend{config: storage.BackendConfig{CacheDir: dir}}
	if err := bb.downloadFromCloud(filepath.Join(dir, "archives", "a.pack")); err == nil {
		t.Fatal("download without cloud should fail")
	}

	archive := filepath.Join(dir, "archives", "a.pack")
	bb.openCloudReader = func(string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("cloud-data")), nil
	}
	if err := bb.downloadFromCloud(archive); err != nil {
		t.Fatalf("downloadFromCloud: %v", err)
	}
	data, err := os.ReadFile(archive)
	if err != nil || string(data) != "cloud-data" {
		t.Fatalf("downloaded = %q, %v", data, err)
	}

	// Reader failures and short reads surface.
	bb.openCloudReader = func(string) (io.ReadCloser, error) { return nil, errors.New("no object") }
	if err := bb.downloadFromCloud(archive + "2"); err == nil {
		t.Fatal("reader error should surface")
	}
	bb.openCloudReader = func(string) (io.ReadCloser, error) { return errCloser{}, nil }
	if err := bb.downloadFromCloud(archive + "3"); err == nil {
		t.Fatal("read error should surface")
	}
}

type errCloser struct{}

func (errCloser) Read([]byte) (int, error) { return 0, errors.New("read failed") }
func (errCloser) Close() error             { return nil }

func TestTierA_KeyGuardLocal(t *testing.T) {
	key := make([]byte, 32)
	dir := t.TempDir()
	bb := NewBlobBackend()
	bb.config = storage.BackendConfig{CacheDir: dir, EncryptionKey: key}

	if _, _, err := bb.readAcceptedKeyFingerprint(); err != nil {
		t.Fatalf("readAcceptedKeyFingerprint first use: %v", err)
	}
	if err := bb.verifyEncryptionKey(); err != nil {
		t.Fatalf("verifyEncryptionKey: %v", err)
	}
	status := bb.EncryptionKeyStatus()
	if status.State != "auto_accepted" || !status.FirstKeyAutoAccepted || status.CanConfirm {
		t.Fatalf("first-use status = %+v", status)
	}
	if err := bb.keyGuardCheck(); err != nil {
		t.Fatalf("keyGuardCheck: %v", err)
	}

	// Re-verification with the same key is clean.
	if err := bb.verifyEncryptionKey(); err != nil {
		t.Fatal(err)
	}
	if got := bb.EncryptionKeyStatus().State; got != "ok" {
		t.Fatalf("state after reverify = %q", got)
	}

	// A different key becomes pending until confirmed.
	other := NewBlobBackend()
	otherKey := make([]byte, 32)
	otherKey[0] = 1
	other.config = storage.BackendConfig{CacheDir: bb.config.CacheDir, EncryptionKey: otherKey}
	if err := other.verifyEncryptionKey(); err != nil {
		t.Fatal(err)
	}
	if !other.keyGuardPending.Load() {
		t.Fatal("key mismatch should be pending")
	}
	if err := other.keyGuardCheck(); err == nil {
		t.Fatal("pending key should block operations")
	}
	if status := other.EncryptionKeyStatus(); status.State != "pending" || !status.CanConfirm {
		t.Fatalf("pending status = %+v", status)
	}
	if _, err := other.ConfirmEncryptionKey(); err != nil {
		t.Fatalf("ConfirmEncryptionKey: %v", err)
	}
	if other.keyGuardPending.Load() {
		t.Fatal("confirmed key should not be pending")
	}
	if status := other.EncryptionKeyStatus(); status.State != "confirmed" {
		t.Fatalf("confirmed status = %+v", status)
	}
	if err := other.verifyEncryptionKey(); err != nil {
		t.Fatal(err)
	}

	// A directory in place of the fingerprint file is a read error.
	bad := NewBlobBackend()
	badDir := t.TempDir()
	bad.config = storage.BackendConfig{CacheDir: badDir, EncryptionKey: key}
	if err := os.MkdirAll(bad.acceptedKeyFingerprintFile(), 0755); err != nil {
		t.Fatal(err)
	}
	if err := bad.verifyEncryptionKey(); err == nil {
		t.Fatal("unreadable fingerprint should fail")
	}
	// A no-key status is reported when nothing is accepted yet.
	if status := bad.EncryptionKeyStatus(); status.State == "" {
		t.Fatalf("status = %+v", status)
	}
}

func TestTierA_KeyGuardCloud(t *testing.T) {
	key := make([]byte, 32)
	bb := NewBlobBackend()
	bb.config = storage.BackendConfig{CacheDir: t.TempDir(), EncryptionKey: key, StorageType: storage.StorageTypeS3}
	bb.config.Cloud.S3Bucket = "bucket"

	// A missing object is treated as the first key.
	bb.openCloudReader = func(string) (io.ReadCloser, error) { return nil, errors.New("NoSuchKey") }
	if err := bb.verifyEncryptionKey(); err != nil {
		t.Fatalf("verifyEncryptionKey: %v", err)
	}
	if got := bb.bucketName(); got != "bucket" {
		t.Fatalf("bucketName = %q", got)
	}

	// An already accepted fingerprint is read back.
	accepted := NewBlobBackend()
	accepted.config = bb.config
	accepted.openCloudReader = func(string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(" fingerprint \n")), nil
	}
	got, location, err := accepted.readAcceptedKeyFingerprint()
	if err != nil || got != "fingerprint" || !strings.HasPrefix(location, "s3://bucket/") {
		t.Fatalf("readAcceptedKeyFingerprint = %q, %q, %v", got, location, err)
	}
	// A body read error surfaces.
	accepted.openCloudReader = func(string) (io.ReadCloser, error) { return errCloser{}, nil }
	if _, _, err := accepted.readAcceptedKeyFingerprint(); err == nil {
		t.Fatal("body read error should surface")
	}
	// A generic open error surfaces.
	accepted.openCloudReader = func(string) (io.ReadCloser, error) { return nil, errors.New("boom") }
	if _, _, err := accepted.readAcceptedKeyFingerprint(); err == nil {
		t.Fatal("open error should surface")
	}

	// Unsupported cloud type for fingerprint writes.
	unsupported := NewBlobBackend()
	unsupported.config = storage.BackendConfig{CacheDir: t.TempDir(), EncryptionKey: key, StorageType: storage.StorageTypeLocal}
	unsupported.uploadArchiveFunc = func(context.Context, string) error { return nil }
	if err := unsupported.writeAcceptedKeyFingerprint("abc"); err == nil {
		t.Fatal("unsupported cloud type should fail")
	}
}
