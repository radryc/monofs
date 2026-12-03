package blob

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/radryc/monofs/internal/storage"
	"github.com/radryc/monofs/internal/storage/blob/layout"
)

func archiveBytes(t *testing.T, src *BlobBackend, entries map[string][]byte) []byte {
	t.Helper()
	return buildTestArchive(t, src, entries)
}

func TestTierA_ScanArchives(t *testing.T) {
	// A missing archive directory is fine.
	bb := NewBlobBackend()
	if err := bb.scanArchives(filepath.Join(t.TempDir(), "missing")); err != nil {
		t.Fatalf("missing dir: %v", err)
	}

	// Build a real archive in a source backend.
	src := newTestBlobBackend(t)
	content := []byte("scan-me")
	hash := blobHash(content)
	packBytes := archiveBytes(t, src, map[string][]byte{hash: content})

	root := t.TempDir()
	archiveDir := filepath.Join(root, "archives")
	sidDir := filepath.Join(archiveDir, "sid")
	if err := os.MkdirAll(sidDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sidDir, "chunk.pack"), packBytes, 0644); err != nil {
		t.Fatal(err)
	}
	// A corrupt archive in another storage dir is skipped.
	corruptDir := filepath.Join(archiveDir, "corrupt")
	if err := os.MkdirAll(corruptDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "bad.pack"), []byte("garbage"), 0644); err != nil {
		t.Fatal(err)
	}
	// A non-directory entry is ignored.
	if err := os.WriteFile(filepath.Join(archiveDir, "stray.pack"), packBytes, 0644); err != nil {
		t.Fatal(err)
	}

	scan := NewBlobBackend()
	scan.config = storage.BackendConfig{CacheDir: root}
	scan.pipeline = src.pipeline
	if err := scan.scanArchives(archiveDir); err != nil {
		t.Fatalf("scanArchives: %v", err)
	}
	scan.mu.RLock()
	_, indexed := scan.blobIndex[hash]
	_, tracked := scan.archivePaths[filepath.Join(sidDir, "chunk.pack")]
	scan.mu.RUnlock()
	if !indexed || !tracked {
		t.Fatalf("archive not indexed: index=%v tracked=%v", indexed, tracked)
	}
	if stats := scan.stats.Load(); stats.CachedItems != 1 {
		t.Fatalf("stats.CachedItems = %d", stats.CachedItems)
	}
	if !scan.storageIDs["sid"] || !scan.storageIDs["corrupt"] {
		t.Fatalf("storage IDs = %v", scan.storageIDs)
	}
}

func TestTierA_ArchiveIndexErrors(t *testing.T) {
	backend := newTestBlobBackend(t)
	if _, err := backend.indexArchive(filepath.Join(t.TempDir(), "missing.pack")); err == nil {
		t.Fatal("indexArchive on a missing file should fail")
	}
	bad := filepath.Join(t.TempDir(), "bad.pack")
	if err := os.WriteFile(bad, []byte("garbage"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.indexArchive(bad); err == nil {
		t.Fatal("indexArchive on a corrupt file should fail")
	}
	if _, err := backend.archiveHashes(bad); err == nil {
		t.Fatal("archiveHashes on a corrupt file should fail")
	}
	if _, err := backend.archiveHashes(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("archiveHashes on a missing file should fail")
	}

	// An empty hash list is not written.
	if err := backend.writeArchiveIndex(bad, nil); err != nil {
		t.Fatalf("empty index: %v", err)
	}
	// Empty and duplicate hashes are filtered and sorted.
	path := filepath.Join(t.TempDir(), "a.pack")
	if err := os.WriteFile(path, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := backend.writeArchiveIndex(path, []string{"b", "", "a", "b"}); err != nil {
		t.Fatalf("writeArchiveIndex: %v", err)
	}
	hashes, err := backend.readLocalArchiveIndex(path)
	if err != nil || len(hashes) != 2 || hashes[0] != "a" || hashes[1] != "b" {
		t.Fatalf("readLocalArchiveIndex = %v, %v", hashes, err)
	}
	// A directory in place of the temp sidecar fails the write.
	path2 := filepath.Join(t.TempDir(), "b.pack")
	if err := os.MkdirAll(path2+archiveIndexSuffix+".tmp", 0755); err != nil {
		t.Fatal(err)
	}
	if err := backend.writeArchiveIndex(path2, []string{"a"}); err == nil {
		t.Fatal("sidecar temp path being a directory should fail")
	}
	// Missing and corrupt sidecars fail to read.
	if _, err := backend.readLocalArchiveIndex(filepath.Join(t.TempDir(), "none")); err == nil {
		t.Fatal("missing sidecar should fail")
	}
	path3 := filepath.Join(t.TempDir(), "c.pack")
	if err := os.WriteFile(path3+archiveIndexSuffix, []byte("bad"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.readLocalArchiveIndex(path3); err == nil {
		t.Fatal("corrupt sidecar should fail")
	}
}

func TestTierA_StoreBlobBatch(t *testing.T) {
	backend := newTestBlobBackend(t)
	blobs := map[string][]byte{
		blobHash([]byte("one")): []byte("one"),
		blobHash([]byte("two")): []byte("two"),
	}
	result, err := backend.StoreBlobBatch(blobs)
	if err != nil {
		t.Fatalf("StoreBlobBatch: %v", err)
	}
	if result.Stored != 2 || result.ArchivesCreated != 1 {
		t.Fatalf("result = %+v", result)
	}
	for _, content := range [][]byte{[]byte("one"), []byte("two")} {
		got, err := backend.FetchBlob(context.Background(), &storage.FetchRequest{ContentID: blobHash(content)})
		if err != nil || string(got.Content) != string(content) {
			t.Fatalf("FetchBlob(%q) = %q, %v", content, got.Content, err)
		}
	}

	// An empty map still seals an empty archive cleanly.
	empty, err := backend.StoreBlobBatch(nil)
	if err != nil {
		t.Fatalf("empty StoreBlobBatch: %v", err)
	}
	if empty.Stored != 0 || empty.ArchivesCreated != 0 {
		t.Fatalf("empty result = %+v", empty)
	}

	// A pending key guard blocks the batch.
	backend.keyGuardPending.Store(true)
	if _, err := backend.StoreBlobBatch(blobs); err == nil {
		t.Fatal("pending key guard should block StoreBlobBatch")
	}
	backend.keyGuardPending.Store(false)

	// The _batch directory cannot be created when a file occupies the path.
	bad := newTestBlobBackend(t)
	if err := os.WriteFile(filepath.Join(bad.config.CacheDir, "archives", "_batch"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := bad.NewStoreBlobBatchWriter(); err == nil {
		t.Fatal("a file at the batch dir should fail")
	}
}

func TestTierA_BatchWriterBranches(t *testing.T) {
	backend := newTestBlobBackend(t)
	writer, err := backend.NewStoreBlobBatchWriter()
	if err != nil {
		t.Fatal(err)
	}
	// Invalid entries fail.
	writer.AddBlob("", []byte("x"))
	writer.AddBlob(blobHash([]byte("x")), nil)
	if writer.result.Failed != 2 {
		t.Fatalf("failed = %d", writer.result.Failed)
	}
	// Duplicates within one batch are not deduplicated until it is sealed.
	id := blobHash([]byte("dup"))
	writer.AddBlob(id, []byte("dup"))
	writer.AddBlob(id, []byte("dup"))
	if writer.result.Stored != 2 {
		t.Fatalf("result = %+v", writer.result)
	}
	// A nil writer fails further adds; do not seal this writer.
	writer.writer = nil
	writer.AddBlob(blobHash([]byte("y")), []byte("y"))
	if writer.result.Failed != 3 {
		t.Fatalf("failed = %d", writer.result.Failed)
	}

	// A writer with no entries seals cleanly.
	emptyWriter, err := backend.NewStoreBlobBatchWriter()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := emptyWriter.Finish(); err != nil {
		t.Fatalf("Finish with no entries: %v", err)
	}

	// Rename failure during seal.
	w2, err := backend.NewStoreBlobBatchWriter()
	if err != nil {
		t.Fatal(err)
	}
	w2.AddBlob(blobHash([]byte("rename")), []byte("rename"))
	dir := filepath.Join(t.TempDir(), "target.pack")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	w2.archivePath = dir
	if _, err := w2.Finish(); err == nil {
		t.Fatal("rename failure should surface")
	}

	// Sidecar write failure during seal.
	w3, err := backend.NewStoreBlobBatchWriter()
	if err != nil {
		t.Fatal(err)
	}
	w3.AddBlob(blobHash([]byte("sidecar")), []byte("sidecar"))
	target := filepath.Join(t.TempDir(), "sidecar.pack")
	if err := os.MkdirAll(target+archiveIndexSuffix+".tmp", 0755); err != nil {
		t.Fatal(err)
	}
	w3.archivePath = target
	if _, err := w3.Finish(); err == nil {
		t.Fatal("sidecar failure should surface")
	}

	// A cloud upload failure during seal.
	cloud := newTestBlobBackend(t)
	cloud.uploadArchiveFunc = func(context.Context, string) error { return errors.New("down") }
	w4, err := cloud.NewStoreBlobBatchWriter()
	if err != nil {
		t.Fatal(err)
	}
	w4.AddBlob(blobHash([]byte("cloud")), []byte("cloud"))
	if _, err := w4.Finish(); err == nil {
		t.Fatal("upload failure should surface")
	}
}

func TestTierA_V2BatchWriterErrors(t *testing.T) {
	backend, _ := newV2Backend(t)
	writer, err := backend.NewStoreBlobBatchWriter()
	if err != nil {
		t.Fatal(err)
	}
	if !writer.v2 {
		t.Fatal("expected a v2 writer")
	}
	writer.AddBlob("", []byte("x"))                // invalid entry
	writer.AddBlob(tierADigest("1"), nil)          // empty content
	if writer.result.Failed != 2 {
		t.Fatalf("failed = %d", writer.result.Failed)
	}
	// A valid blob followed by a duplicate.
	writer.v2Batcher = layout.NewBatcher(layout.BatchConfig{TargetBytes: 1 << 20, MaxObjects: 10})
	writer.AddBlob(tierADigest("2"), []byte("data"))
	backend.mu.Lock()
	backend.blobIndex[tierADigest("2")] = archiveRef{}
	backend.mu.Unlock()
	writer.AddBlob(tierADigest("2"), []byte("data"))
	if writer.result.Skipped == 0 {
		t.Fatalf("result = %+v", writer.result)
	}
	// An upload failure during flush is counted as failed.
	backend.uploadArchiveFunc = func(context.Context, string) error { return errors.New("down") }
	if _, err := writer.Finish(); err == nil {
		t.Fatal("flush failure should surface from Finish")
	}
	if writer.result.Failed == 0 {
		t.Fatalf("flush failures not counted: %+v", writer.result)
	}
}

func TestTierA_StoreArchiveErrorPaths(t *testing.T) {
	backend := newTestBlobBackend(t)

	// Key guard pending.
	backend.keyGuardPending.Store(true)
	if _, _, err := backend.StoreArchive("sid", 0, bytes.NewReader(nil)); err == nil {
		t.Fatal("pending key guard should block StoreArchive")
	}
	backend.keyGuardPending.Store(false)

	// Corrupt input.
	if _, _, err := backend.StoreArchive("sid", 0, strings.NewReader("garbage")); err == nil {
		t.Fatal("corrupt archive should fail")
	}

	// Copy failure from the reader.
	if _, _, err := backend.StoreArchive("sid", 1, errCloser{}); err == nil {
		t.Fatal("reader failure should fail")
	}

	// Archive directory creation failure.
	bad := NewBlobBackend()
	file := filepath.Join(t.TempDir(), "cache-file")
	if err := os.WriteFile(file, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	bad.config = storage.BackendConfig{CacheDir: file}
	bad.pipeline = backend.pipeline
	if _, _, err := bad.StoreArchive("sid", 0, bytes.NewReader(nil)); err == nil {
		t.Fatal("unwritable archive dir should fail")
	}

	// Temp create failure.
	dir := t.TempDir()
	bad2 := NewBlobBackend()
	bad2.config = storage.BackendConfig{CacheDir: dir}
	bad2.pipeline = backend.pipeline
	archiveDir := filepath.Join(dir, "archives", "sid")
	if err := os.MkdirAll(archiveDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(archiveDir, "chunk-0002.pack.tmp"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := bad2.StoreArchive("sid", 2, bytes.NewReader([]byte("x"))); err == nil {
		t.Fatal("temp path being a directory should fail")
	}

	// Rename failure: the destination exists as a non-empty directory.
	bad3 := NewBlobBackend()
	bad3.config = storage.BackendConfig{CacheDir: t.TempDir()}
	bad3.pipeline = backend.pipeline
	src := newTestBlobBackend(t)
	content := []byte("rename")
	pack := archiveBytes(t, src, map[string][]byte{blobHash(content): content})
	destDir := filepath.Join(bad3.config.CacheDir, "archives", "sid", "chunk-0003.pack")
	if err := os.MkdirAll(filepath.Join(destDir, "child"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := bad3.StoreArchive("sid", 3, bytes.NewReader(pack)); err == nil {
		t.Fatal("rename onto a directory should fail")
	}

	// Queue upload failure after a successful archive write.
	uploadFail := newTestBlobBackend(t)
	uploadFail.uploadArchiveFunc = func(context.Context, string) error { return errors.New("down") }
	content2 := []byte("upload")
	pack2 := archiveBytes(t, src, map[string][]byte{blobHash(content2): content2})
	if _, _, err := uploadFail.StoreArchive("sid", 0, bytes.NewReader(pack2)); err == nil {
		t.Fatal("upload failure should surface")
	}
}

func TestTierA_StoreBlobErrorPaths(t *testing.T) {
	backend := newTestBlobBackend(t)
	backend.keyGuardPending.Store(true)
	if err := backend.StoreBlob(blobHash([]byte("x")), []byte("x")); err == nil {
		t.Fatal("pending key guard should block StoreBlob")
	}
	backend.keyGuardPending.Store(false)

	// The loose archive directory is a file.
	bad := newTestBlobBackend(t)
	loose := filepath.Join(bad.config.CacheDir, "archives", "_loose")
	if err := os.MkdirAll(filepath.Dir(loose), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(loose, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := bad.StoreBlob(blobHash([]byte("y")), []byte("y")); err == nil {
		t.Fatal("unwritable loose dir should fail")
	}

	// The final rename target is a directory.
	rename := newTestBlobBackend(t)
	content := []byte("rename-loose")
	id := blobHash(content)
	looseDir := filepath.Join(rename.config.CacheDir, "archives", "_loose")
	if err := os.MkdirAll(filepath.Join(looseDir, id+".pack", "child"), 0755); err != nil {
		t.Fatal(err)
	}
	// The rename race is treated as "someone else already stored it".
	if err := rename.StoreBlob(id, content); err != nil {
		t.Fatalf("rename race returned %v", err)
	}

	// The sidecar temp path is a directory.
	sidecar := newTestBlobBackend(t)
	content2 := []byte("sidecar-loose")
	id2 := blobHash(content2)
	sidecarDir := filepath.Join(sidecar.config.CacheDir, "archives", "_loose")
	if err := os.MkdirAll(filepath.Join(sidecarDir, id2+".pack.idx.tmp"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := sidecar.StoreBlob(id2, content2); err == nil {
		t.Fatal("sidecar failure should surface")
	}

	// Upload queue failure.
	upload := newTestBlobBackend(t)
	upload.uploadArchiveFunc = func(context.Context, string) error { return errors.New("down") }
	if err := upload.StoreBlob(blobHash([]byte("up")), []byte("up")); err == nil {
		t.Fatal("upload failure should surface")
	}

	// The v2 path surfaces write errors and dedups existing entries.
	v2b, _ := newV2Backend(t)
	if err := v2b.StoreBlob(tierADigest("4"), []byte("v2")); err != nil {
		t.Fatal(err)
	}
	if err := v2b.StoreBlob(tierADigest("4"), []byte("v2")); err != nil {
		t.Fatalf("dedup StoreBlob: %v", err)
	}
	if err := v2b.StoreBlob("invalid", []byte("v2")); err == nil {
		t.Fatal("v2 StoreBlob with an invalid digest should fail")
	}
}

func TestTierA_BlobReadExtras(t *testing.T) {
	backend := newTestBlobBackend(t)
	content := []byte("stream-me")
	id := blobHash(content)
	if err := backend.StoreBlob(id, content); err != nil {
		t.Fatal(err)
	}
	rc, size, err := backend.FetchBlobStream(context.Background(), &storage.FetchRequest{ContentID: id})
	if err != nil {
		t.Fatalf("FetchBlobStream: %v", err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	if string(data) != string(content) || size != int64(len(content)) {
		t.Fatalf("stream = %q, size %d", data, size)
	}
	if _, _, err := backend.FetchBlobStream(context.Background(), &storage.FetchRequest{ContentID: "missing"}); err == nil {
		t.Fatal("missing stream should fail")
	}
	if err := backend.Warmup(context.Background(), "sid", nil); err != nil {
		t.Fatalf("Warmup: %v", err)
	}
	sources := backend.CachedSources()
	if len(sources) != 1 || sources[0] != "_loose" {
		t.Fatalf("CachedSources = %v", sources)
	}

	// Range reads slice the cached blob.
	got, err := backend.FetchBlob(context.Background(), &storage.FetchRequest{
		ContentID:    id,
		SourceConfig: map[string]string{"offset": "2", "length": "3"},
	})
	if err != nil || string(got.Content) != "rea" {
		t.Fatalf("range read = %q, %v", got.Content, err)
	}

	// A miss with no archives on disk reports a plain not-found.
	empty := newTestBlobBackend(t)
	if _, err := empty.FetchBlob(context.Background(), &storage.FetchRequest{ContentID: "nothing"}); err == nil || !strings.Contains(err.Error(), "blob not found") {
		t.Fatalf("empty miss error = %v", err)
	}

	// An index entry pointing at a deleted archive fails to open.
	openFail := newTestBlobBackend(t)
	content2 := []byte("deleted")
	id2 := blobHash(content2)
	if err := openFail.StoreBlob(id2, content2); err != nil {
		t.Fatal(err)
	}
	openFail.mu.RLock()
	path := openFail.blobIndex[id2].archivePath
	openFail.mu.RUnlock()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := openFail.FetchBlob(context.Background(), &storage.FetchRequest{ContentID: id2}); err == nil {
		t.Fatal("missing archive should fail the fetch")
	}
}

func TestTierA_FindBlobOnDisk(t *testing.T) {
	backend := newTestBlobBackend(t)
	content := []byte("disk-scan")
	id := blobHash(content)
	if err := backend.StoreBlob(id, content); err != nil {
		t.Fatal(err)
	}
	// Drop the index so the scan finds it again.
	backend.mu.Lock()
	backend.blobIndex = map[string]archiveRef{}
	backend.mu.Unlock()
	ref, ok, err := backend.findBlobOnDisk(id)
	if err != nil || !ok || ref.entryPath != id {
		t.Fatalf("findBlobOnDisk = %+v, %v, %v", ref, ok, err)
	}

	// A missing archive directory is not an error.
	missing := newTestBlobBackend(t)
	missing.config.CacheDir = filepath.Join(t.TempDir(), "none")
	if _, ok, err := missing.findBlobOnDisk("x"); ok || err != nil {
		t.Fatalf("missing dir scan = %v, %v", ok, err)
	}

	// A corrupt archive produces an open error.
	corrupt := newTestBlobBackend(t)
	dir := filepath.Join(corrupt.config.CacheDir, "archives", "sid")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.pack"), []byte("garbage"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := corrupt.findBlobOnDisk("x"); ok || err == nil {
		t.Fatalf("corrupt scan = %v, %v", ok, err)
	}

	// The archives root being a file is a read error.
	fileRoot := NewBlobBackend()
	fileRoot.config.CacheDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(fileRoot.config.CacheDir, "archives"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := fileRoot.findBlobOnDisk("x"); ok || err == nil {
		t.Fatalf("file root scan = %v, %v", ok, err)
	}
}

func TestTierA_DirectLooseAndCloudObjectRead(t *testing.T) {
	backend := newTestBlobBackend(t)
	if path, ok := backend.directLooseArchivePath(""); ok || path != "" {
		t.Fatal("empty content ID should not resolve")
	}
	if path, ok := backend.directLooseArchivePath("a/b"); ok || path != "" {
		t.Fatal("path traversal should not resolve")
	}
	if path, ok := backend.directLooseArchivePath(".."); ok || path != "" {
		t.Fatal("dot-dot should not resolve")
	}
	content := []byte("direct")
	id := blobHash(content)
	if err := backend.StoreBlob(id, content); err != nil {
		t.Fatal(err)
	}
	if path, ok := backend.directLooseArchivePath(id); !ok || !strings.HasSuffix(path, id+".pack") {
		t.Fatalf("directLooseArchivePath = %q, %v", path, ok)
	}
	// Cloud HEAD fallback.
	backend.headCloudObject = func(string) (cloudObjectInfo, bool) { return cloudObjectInfo{}, true }
	if _, ok := backend.directLooseArchivePath(tierADigest("3")); !ok {
		t.Fatal("cloud head fallback should resolve")
	}

	if _, err := backend.readCloudObject(context.Background(), "k"); err == nil {
		t.Fatal("readCloudObject without cloud should fail")
	}
	backend.openCloudReader = func(string) (io.ReadCloser, error) { return nil, errors.New("nope") }
	if _, err := backend.readCloudObject(context.Background(), "k"); err == nil {
		t.Fatal("reader error should surface")
	}
	backend.openCloudReader = func(string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("data")), nil
	}
	if data, err := backend.readCloudObject(context.Background(), "k"); err != nil || string(data) != "data" {
		t.Fatalf("readCloudObject = %q, %v", data, err)
	}

	if err := backend.ensureCloudBlobIndex(context.Background(), "sid"); err == nil {
		t.Fatal("ensureCloudBlobIndex without a lister should fail")
	}
}

func TestTierA_EnsureCloudBlobIndex(t *testing.T) {
	backend := newTestBlobBackend(t)
	backend.openCloudReader = func(key string) (io.ReadCloser, error) {
		switch key {
		case "sid/chunk.pack.idx":
			return io.NopCloser(strings.NewReader(`["hash-a","hash-b"]`)), nil
		case "sid/bad.pack.idx":
			return io.NopCloser(strings.NewReader("not json")), nil
		default:
			return nil, errors.New("missing")
		}
	}
	backend.listCloudObjects = func(context.Context, string, int) ([]storage.StorageObject, error) {
		return []storage.StorageObject{
			{Key: "sid/chunk.pack.idx"},
			{Key: "sid/bad.pack.idx"},
			{Key: "sid/chunk.pack"},
		}, nil
	}
	if err := backend.ensureCloudBlobIndex(context.Background(), "sid"); err != nil {
		t.Fatalf("ensureCloudBlobIndex: %v", err)
	}
	backend.cloudIndexMu.Lock()
	_, ok := backend.cloudBlobIndex["hash-a"]
	backend.cloudIndexMu.Unlock()
	if !ok {
		t.Fatal("cloud index missing hash-a")
	}
	// A second call within the TTL is skipped but succeeds.
	if err := backend.ensureCloudBlobIndex(context.Background(), "sid"); err != nil {
		t.Fatal(err)
	}

	// Lister errors surface.
	backend.listCloudObjects = func(context.Context, string, int) ([]storage.StorageObject, error) {
		return nil, errors.New("list down")
	}
	backend.cloudIndexMu.Lock()
	backend.cloudIndexPrefixes = map[string]time.Time{}
	backend.cloudIndexMu.Unlock()
	if err := backend.ensureCloudBlobIndex(context.Background(), "other"); err == nil {
		t.Fatal("lister error should surface")
	}
}

func TestTierA_FindBlobInCloudBranches(t *testing.T) {
	backend := newTestBlobBackend(t)
	ctx := context.Background()
	// No cloud download.
	if _, ok, err := backend.findBlobInCloud(ctx, "", "x"); ok || err != nil {
		t.Fatalf("no cloud = %v, %v", ok, err)
	}

	backend.openCloudReader = func(key string) (io.ReadCloser, error) {
		if strings.HasSuffix(key, ".idx") {
			return io.NopCloser(strings.NewReader(`["` + tierADigest("a") + `"]`)), nil
		}
		return nil, errors.New("missing")
	}
	backend.headCloudObject = func(string) (cloudObjectInfo, bool) { return cloudObjectInfo{}, false }
	backend.listCloudObjects = func(context.Context, string, int) ([]storage.StorageObject, error) {
		return []storage.StorageObject{{Key: "sid/chunk.pack.idx"}}, nil
	}
	// The index resolves the hash, but downloading the archive fails.
	if _, ok, err := backend.findBlobInCloud(ctx, "sid", tierADigest("a")); ok || err == nil {
		t.Fatalf("index hit with missing archive = %v, %v", ok, err)
	}
	// An unknown hash is a miss.
	if _, ok, err := backend.findBlobInCloud(ctx, "sid", tierADigest("b")); ok || err != nil {
		t.Fatalf("index miss = %v, %v", ok, err)
	}
}

func TestTierA_ObjectListing(t *testing.T) {
	backend := newTestBlobBackend(t)
	backend.config.StorageType = storage.StorageType("bogus")
	if _, err := backend.ListStorageObjects(context.Background()); err == nil {
		t.Fatal("unsupported storage type should fail")
	}

	// Local listing only returns .pack files.
	local := newTestBlobBackend(t)
	content := []byte("listed")
	if err := local.StoreBlob(blobHash(content), content); err != nil {
		t.Fatal(err)
	}
	objects, err := local.ListStorageObjects(context.Background())
	if err != nil {
		t.Fatalf("ListStorageObjects: %v", err)
	}
	if len(objects) != 1 || !strings.HasSuffix(objects[0].Key, ".pack") {
		t.Fatalf("objects = %+v", objects)
	}

	// A missing archive directory yields no objects rather than an error.
	missing := newTestBlobBackend(t)
	missing.config.CacheDir = filepath.Join(t.TempDir(), "missing")
	if objects, err := missing.ListStorageObjects(context.Background()); err != nil || len(objects) != 0 {
		t.Fatalf("missing archive dir = %v, %v", objects, err)
	}

	// Cloud listing without clients fails.
	s3less := newTestBlobBackend(t)
	s3less.config.StorageType = storage.StorageTypeS3
	if _, err := s3less.ListStorageObjects(context.Background()); err == nil {
		t.Fatal("s3 listing without a client should fail")
	}
	if _, err := s3less.listS3ObjectsPrefix(context.Background(), "p", 10); err == nil {
		t.Fatal("s3 prefix listing without a client should fail")
	}
	gcsless := newTestBlobBackend(t)
	gcsless.config.StorageType = storage.StorageTypeGCS
	if _, err := gcsless.ListStorageObjects(context.Background()); err == nil {
		t.Fatal("gcs listing without a client should fail")
	}
	if _, err := gcsless.listGCSObjectsPrefix(context.Background(), "p", 10); err == nil {
		t.Fatal("gcs prefix listing without a client should fail")
	}
}

func TestTierA_ArchiveCache(t *testing.T) {
	backend := newTestBlobBackend(t)
	content := []byte("cached-archive")
	if err := backend.StoreBlob(blobHash(content), content); err != nil {
		t.Fatal(err)
	}
	backend.mu.RLock()
	path := backend.blobIndex[blobHash(content)].archivePath
	backend.mu.RUnlock()
	first, err := backend.getArchiveReader(path)
	if err != nil {
		t.Fatalf("getArchiveReader: %v", err)
	}
	second, err := backend.getArchiveReader(path)
	if err != nil || first != second {
		t.Fatalf("archive reader not cached: %v", err)
	}
	backend.evictArchiveReader(path)
	if _, err := backend.getArchiveReader(path); err != nil {
		t.Fatalf("reopen after eviction: %v", err)
	}
	// Evicting an unknown path is a no-op.
	backend.evictArchiveReader("/missing")
	// A missing file without cloud download fails.
	if _, err := backend.getArchiveReader(filepath.Join(t.TempDir(), "nope.pack")); err == nil {
		t.Fatal("missing archive should fail")
	}
	// Cloud fallback failure is reported.
	backend.openCloudReader = func(string) (io.ReadCloser, error) { return nil, errors.New("no cloud") }
	if _, err := backend.getArchiveReader(filepath.Join(t.TempDir(), "nope2.pack")); err == nil {
		t.Fatal("cloud fallback failure should surface")
	}

	// Opening more archives than the cache limit evicts the oldest.
	evict := newTestBlobBackend(t)
	paths := make([]string, 0, maxOpenArchives+2)
	for i := 0; i < maxOpenArchives+2; i++ {
		content := []byte(strings.Repeat("x", i+1))
		id := blobHash(append(content, byte(i)))
		if err := evict.StoreBlob(id, content); err != nil {
			t.Fatal(err)
		}
		evict.mu.RLock()
		paths = append(paths, evict.blobIndex[id].archivePath)
		evict.mu.RUnlock()
	}
	for _, p := range paths {
		if _, err := evict.getArchiveReader(p); err != nil {
			t.Fatalf("open %q: %v", p, err)
		}
	}
	evict.archiveMu.Lock()
	open := len(evict.archiveCache)
	evict.archiveMu.Unlock()
	if open > maxOpenArchives {
		t.Fatalf("open archives = %d, limit %d", open, maxOpenArchives)
	}
}

func TestTierA_BlobCache(t *testing.T) {
	t.Setenv("MONOFS_FETCHER_TEST_BYTES", "123")
	if got := int64Env("MONOFS_FETCHER_TEST_BYTES", 9); got != 123 {
		t.Fatalf("int64Env = %d", got)
	}
	t.Setenv("MONOFS_FETCHER_TEST_BYTES", "bad")
	if got := int64Env("MONOFS_FETCHER_TEST_BYTES", 9); got != 9 {
		t.Fatalf("invalid int64Env = %d", got)
	}
	t.Setenv("MONOFS_FETCHER_TEST_BYTES", "-1")
	if got := int64Env("MONOFS_FETCHER_TEST_BYTES", 9); got != 9 {
		t.Fatalf("negative int64Env = %d", got)
	}

	bb := NewBlobBackend()
	bb.blobCacheMaxBytes = 10
	bb.blobCacheMaxObject = 6
	bb.putBlob("empty", nil)
	bb.putBlob("too-big", []byte("1234567"))
	if _, ok := bb.cachedBlob("too-big"); ok {
		t.Fatal("oversized blob should not be cached")
	}
	bb.putBlob("a", []byte("12345"))
	bb.putBlob("a", []byte("12345"))
	if data, ok := bb.cachedBlob("a"); !ok || string(data) != "12345" {
		t.Fatalf("cachedBlob = %q, %v", data, ok)
	}
	// Adding a second entry evicts the first.
	bb.putBlob("b", []byte("123456"))
	if _, ok := bb.cachedBlob("a"); ok {
		t.Fatal("oldest blob should have been evicted")
	}
	if _, ok := bb.cachedBlob("b"); !ok {
		t.Fatal("newest blob should be cached")
	}
	// A zero budget disables the cache.
	bb.blobCacheMaxBytes = 0
	bb.putBlob("c", []byte("1"))
	if _, ok := bb.cachedBlob("c"); ok {
		t.Fatal("zero budget should disable caching")
	}
}

func TestTierA_ObservabilityExtras(t *testing.T) {
	bb := NewBlobBackend()
	bb.SetLogger(nil)
	healthy, msg := bb.StorageHealth()
	if !healthy || msg != "" {
		t.Fatalf("initial health = %v, %q", healthy, msg)
	}
	bb.storageHealthy.Store(false)
	bb.lastStorageErr.Store("boom")
	if healthy, msg := bb.StorageHealth(); healthy || msg != "boom" {
		t.Fatalf("unhealthy = %v, %q", healthy, msg)
	}
}
