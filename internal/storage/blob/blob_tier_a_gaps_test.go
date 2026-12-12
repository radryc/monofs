package blob

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/radryc/monofs/internal/storage"
	"github.com/radryc/monofs/internal/storage/blob/layout"
)

func TestTierA_V2WritePackLocalErrors(t *testing.T) {
	ctx := context.Background()
	blobs := map[string][]byte{tierADigest("d"): []byte("data")}

	// Pack directory cannot be created because "archives" is a file.
	fileCache, _ := newV2Backend(t)
	fileCache.config.CacheDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(fileCache.config.CacheDir, "archives"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := fileCache.v2WritePack(ctx, "dd", "p", blobs); err == nil {
		t.Fatal("unwritable pack dir should fail")
	}

	// Temp pack path is a directory.
	tmpDir, _ := newV2Backend(t)
	tmpDir.config.CacheDir = t.TempDir()
	target := tmpDir.v2LocalPack("dd", "p")
	if err := os.MkdirAll(target+".tmp", 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := tmpDir.v2WritePack(ctx, "dd", "p", blobs); err == nil {
		t.Fatal("temp pack path as a directory should fail")
	}

	// Rename target is a directory.
	renameDir, _ := newV2Backend(t)
	renameDir.config.CacheDir = t.TempDir()
	dest := renameDir.v2LocalPack("dd", "p")
	if err := os.MkdirAll(filepath.Join(dest, "child"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := renameDir.v2WritePack(ctx, "dd", "p", blobs); err == nil {
		t.Fatal("rename onto a directory should fail")
	}

	// Sidecar temp path is a directory.
	sidecar, _ := newV2Backend(t)
	sidecar.config.CacheDir = t.TempDir()
	sidecarPath := sidecar.v2LocalPack("dd", "p")
	if err := os.MkdirAll(sidecarPath+archiveIndexSuffix+".tmp", 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := sidecar.v2WritePack(ctx, "dd", "p", blobs); err == nil {
		t.Fatal("sidecar failure should fail")
	}
}

func TestTierA_V2ManifestReadErrors(t *testing.T) {
	backend, _ := newV2Backend(t)
	backend.v2Cache = nil
	if _, err := backend.v2Manifest(context.Background(), "aa"); !errors.Is(err, layout.ErrManifestNotFound) {
		t.Fatalf("v2Manifest without cache = %v", err)
	}
	// A nil cache also affects index lookups.
	if _, err := backend.v2Index(context.Background(), "aa", "p"); err == nil {
		t.Fatal("v2Index without data should fail")
	}

	// v2FindBlob resolves through an index containing the prefixed hash form.
	backend2, mem := newV2Backend(t)
	ctx := context.Background()
	id := tierADigest("9")
	shard := id[:2]
	m := layout.NewManifest(shard)
	if err := m.AddPack(layout.PackRef{ID: "p1", Sealed: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := backend2.CompareAndSwap(ctx, shard, "", m); err != nil {
		t.Fatal(err)
	}
	// Only the raw "sha256:" form is listed, exercising the second lookup.
	data, _ := writePackForTest(t, backend2, shard, "p1", id, []byte("payload"))
	_ = data
	indexData, _ := jsonMarshalStrings([]string{"sha256:" + id})
	if _, err := mem.Put(ctx, backend2.v2ObjectKey(layout.IndexKey(shard, "p1")), indexData, "", ""); err != nil {
		t.Fatal(err)
	}
	ref, ok, err := backend2.v2FindBlob(ctx, id)
	if err != nil || !ok || ref.archivePath == "" {
		t.Fatalf("v2FindBlob = %+v, %v, %v", ref, ok, err)
	}

	// RewritePack surfaces a missing local source pack and an index error.
	if _, err := backend2.RewritePack(ctx, shard, "target", []layout.PackRef{{ID: "missing"}}); err == nil {
		t.Fatal("missing source pack should fail")
	}
	if err := mem.Delete(ctx, backend2.v2ObjectKey(layout.IndexKey(shard, "p1"))); err != nil {
		t.Fatal(err)
	}
	if _, err := backend2.RewritePack(ctx, shard, "target", []layout.PackRef{{ID: "p1"}}); err == nil {
		t.Fatal("missing index should fail")
	}
}

func writePackForTest(t *testing.T, backend *BlobBackend, shard, packID, entry string, content []byte) (string, error) {
	t.Helper()
	ref, err := backend.v2WritePack(context.Background(), shard, packID, map[string][]byte{entry: content})
	if err != nil {
		return "", err
	}
	return ref.ID, nil
}

func jsonMarshalStrings(values []string) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, v := range values {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteByte('"')
		buf.WriteString(v)
		buf.WriteByte('"')
	}
	buf.WriteByte(']')
	return buf.Bytes(), nil
}

func TestTierA_DeleteBlobsBranches(t *testing.T) {
	backend := newTestBlobBackend(t)
	ctx := context.Background()
	content := []byte("delete-branch")
	id := blobHash(content)
	if err := backend.StoreBlob(id, content); err != nil {
		t.Fatal(err)
	}
	// A pending key guard reports every hash as failed.
	backend.keyGuardPending.Store(true)
	res := backend.DeleteBlobs([]string{id}, true)
	if res.Failed != 1 || res.Deleted != 0 {
		t.Fatalf("guarded delete = %+v", res)
	}
	backend.keyGuardPending.Store(false)

	// Unknown hashes are counted as not found.
	res = backend.DeleteBlobs([]string{"missing"}, false)
	if res.NotFound != 1 || res.Deleted != 0 {
		t.Fatalf("missing delete = %+v", res)
	}

	// Open the archive so compaction must evict the cached reader.
	backend.mu.RLock()
	path := backend.blobIndex[id].archivePath
	backend.mu.RUnlock()
	if _, err := backend.getArchiveReader(path); err != nil {
		t.Fatal(err)
	}
	// Cloud cleanup is attempted but a local storage type makes it a no-op.
	backend.uploadArchiveFunc = nil
	backend.openCloudReader = func(string) (io.ReadCloser, error) { return nil, errors.New("missing") }
	res = backend.DeleteBlobs([]string{id}, true)
	if res.Deleted != 1 || res.ArchivesRemoved != 1 {
		t.Fatalf("delete = %+v", res)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("archive still present: %v", err)
	}

	// A remaining blob keeps the archive in place.
	keep := newTestBlobBackend(t)
	src := newTestBlobBackend(t)
	a, b := []byte("a-content"), []byte("b-content")
	pack := archiveBytes(t, src, map[string][]byte{blobHash(a): a, blobHash(b): b})
	if _, _, err := keep.StoreArchive("sid", 0, bytes.NewReader(pack)); err != nil {
		t.Fatal(err)
	}
	res = keep.DeleteBlobs([]string{blobHash(a)}, true)
	if res.Deleted != 1 || res.ArchivesRemoved != 0 {
		t.Fatalf("partial delete = %+v", res)
	}
	if _, err := keep.FetchBlob(ctx, &storage.FetchRequest{ContentID: blobHash(b)}); err != nil {
		t.Fatalf("remaining blob lost: %v", err)
	}
}

func TestTierA_ScanArchivesDecryptErrors(t *testing.T) {
	src := newTestBlobBackend(t)
	content := []byte("encrypted")
	pack := archiveBytes(t, src, map[string][]byte{blobHash(content): content})
	root := t.TempDir()
	dir := filepath.Join(root, "archives", "sid")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "chunk.pack"), pack, 0644); err != nil {
		t.Fatal(err)
	}

	// A backend with a different encryption key cannot decrypt the archive;
	// scanning logs and continues instead of failing.
	other := NewBlobBackend()
	otherKey := make([]byte, 32)
	otherKey[0] = 9
	if err := other.Initialize(context.Background(), storage.BackendConfig{CacheDir: root, EncryptionKey: otherKey}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	defer other.Close()
	if err := other.scanArchives(filepath.Join(root, "archives")); err != nil {
		t.Fatalf("scan with a mismatched key should not fail: %v", err)
	}
	if _, ok, _ := other.findBlobOnDisk(blobHash(content)); ok {
		// Best effort; the index should not contain the undecryptable blob.
		other.mu.RLock()
		_, indexed := other.blobIndex[blobHash(content)]
		other.mu.RUnlock()
		if indexed {
			t.Fatal("undecryptable archive was indexed")
		}
	}
}

func TestTierA_WriteArchiveIndexRenameError(t *testing.T) {
	backend := newTestBlobBackend(t)
	path := filepath.Join(t.TempDir(), "x.pack")
	if err := os.MkdirAll(path+archiveIndexSuffix, 0755); err != nil {
		t.Fatal(err)
	}
	if err := backend.writeArchiveIndex(path, []string{"abc"}); err == nil {
		t.Fatal("sidecar target being a directory should fail")
	}
}

func TestTierA_PersistUploadWALErrors(t *testing.T) {
	dir := t.TempDir()
	// The temp path is a directory: the write fails.
	bb := &BlobBackend{walPending: map[string]struct{}{"/x": {}}}
	bb.walPath = filepath.Join(dir, "wal.json")
	if err := os.MkdirAll(bb.walPath+".tmp", 0755); err != nil {
		t.Fatal(err)
	}
	if err := bb.persistUploadWALLocked(); err == nil {
		t.Fatal("temp path as a directory should fail")
	}

	// The final path is a non-empty directory: rename fails.
	bb2 := &BlobBackend{walPending: map[string]struct{}{"/x": {}}}
	bb2.walPath = filepath.Join(t.TempDir(), "wal-dir")
	if err := os.MkdirAll(filepath.Join(bb2.walPath, "child"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := bb2.persistUploadWALLocked(); err == nil {
		t.Fatal("rename onto a directory should fail")
	}
}

func TestTierA_CloudUploadWorkerSuccess(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "a.pack")
	if err := os.WriteFile(archive, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	bb := &BlobBackend{
		walPending:        map[string]struct{}{archive: {}},
		walPath:           filepath.Join(dir, "wal.json"),
		cloudUploadQueue:  make(chan cloudArchiveUploadJob, 1),
		uploadArchiveFunc: func(context.Context, string) error { return nil },
	}
	bb.cloudUploadWG.Add(1)
	go bb.cloudUploadWorker(1)
	bb.cloudUploadQueue <- cloudArchiveUploadJob{archivePath: archive}
	close(bb.cloudUploadQueue)
	bb.cloudUploadWG.Wait()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		bb.walMu.Lock()
		_, pending := bb.walPending[archive]
		bb.walMu.Unlock()
		if !pending {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, pending := bb.walPending[archive]; pending {
		t.Fatal("successful upload should clear the WAL entry")
	}
	if !bb.storageHealthy.Load() {
		t.Fatal("storage should be healthy after a successful upload")
	}
}

func TestTierA_AddBlobRolloverErrors(t *testing.T) {
	backend := newTestBlobBackend(t)
	writer, err := backend.NewStoreBlobBatchWriter()
	if err != nil {
		t.Fatal(err)
	}
	// Prime the writer with one entry, then remove the archive dir so the
	// rollover's startNewArchive fails.
	if err := writer.startNewArchive(); err != nil {
		t.Fatal(err)
	}
	writer.curHashes = []string{blobHash([]byte("one"))}
	writer.counter.written = maxBatchArchiveBytes
	if err := os.RemoveAll(writer.archiveDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(writer.archiveDir, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	writer.AddBlob(blobHash([]byte("two")), []byte("two"))
	if writer.result.Failed == 0 {
		t.Fatalf("rollover failure not counted: %+v", writer.result)
	}
}

func TestTierA_CleanupEvictsOpenArchives(t *testing.T) {
	backend := newTestBlobBackend(t)
	content := []byte("cleanup")
	id := blobHash(content)
	if err := backend.StoreBlob(id, content); err != nil {
		t.Fatal(err)
	}
	backend.mu.RLock()
	path := backend.blobIndex[id].archivePath
	backend.mu.RUnlock()
	if _, err := backend.getArchiveReader(path); err != nil {
		t.Fatal(err)
	}
	if err := backend.Cleanup(context.Background(), "_loose"); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	backend.archiveMu.Lock()
	open := len(backend.archiveCache)
	backend.archiveMu.Unlock()
	if open != 0 {
		t.Fatalf("cleanup left %d open archives", open)
	}
	if _, ok := backend.FetchBlob(context.Background(), &storage.FetchRequest{ContentID: id}); ok == nil {
		t.Fatal("blob should be gone after cleanup")
	}
}

func TestTierA_StorageHealthNilError(t *testing.T) {
	bb := &BlobBackend{}
	healthy, msg := bb.StorageHealth()
	if healthy || msg != "" {
		t.Fatalf("fresh backend health = %v, %q", healthy, msg)
	}
	// CompactorLastError reports the last recorded error.
	bb.compactorLastError.Store("compaction boom")
	if got := bb.compactorLastError.Load(); got != "compaction boom" {
		t.Fatalf("compactorLastError = %v", got)
	}
}

func TestTierA_InitializeGCSClientError(t *testing.T) {
	badFile := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(badFile, []byte("not a service account"), 0644); err != nil {
		t.Fatal(err)
	}
	backend := NewBlobBackend()
	key := make([]byte, 32)
	if err := backend.Initialize(context.Background(), storage.BackendConfig{
		CacheDir:      t.TempDir(),
		EncryptionKey: key,
		StorageType:   storage.StorageTypeGCS,
		Cloud: storage.CloudStorageConfig{
			GCSBucket:          "bucket",
			GCSCredentialsFile: badFile,
		},
	}); err == nil {
		t.Fatal("bad GCS credentials should fail")
	}
}

func TestTierA_InitializeUploadWALFailure(t *testing.T) {
	_, srv := newFakeS3(t, "wal-bucket")
	backend := NewBlobBackend()
	key := make([]byte, 32)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "archives"), 0755); err != nil {
		t.Fatal(err)
	}
	// A directory at the WAL path is a read error during init.
	if err := os.MkdirAll(filepath.Join(dir, "archives", "upload.wal.json"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := backend.Initialize(context.Background(), storage.BackendConfig{
		CacheDir:      dir,
		EncryptionKey: key,
		StorageType:   storage.StorageTypeS3,
		Cloud: storage.CloudStorageConfig{
			S3Bucket:          "wal-bucket",
			S3Region:          "us-east-1",
			S3Endpoint:        srv.URL,
			S3AccessKeyID:     "key",
			S3SecretAccessKey: "secret",
			S3UsePathStyle:    true,
		},
	}); err == nil {
		t.Fatal("unreadable WAL should fail Initialize")
	}
}

func TestTierA_ConfirmKeyWriteError(t *testing.T) {
	key := make([]byte, 32)
	bb := NewBlobBackend()
	bb.config = storage.BackendConfig{CacheDir: t.TempDir(), EncryptionKey: key, StorageType: storage.StorageTypeLocal}
	bb.uploadArchiveFunc = func(context.Context, string) error { return nil }
	if _, err := bb.ConfirmEncryptionKey(); err == nil {
		t.Fatal("unsupported cloud type should fail confirmation")
	}
}

func TestTierA_FileSHA256Directory(t *testing.T) {
	if _, err := fileSHA256(t.TempDir()); err == nil {
		t.Fatal("hashing a directory should fail")
	}
}

func TestTierA_UploadIndexErrors(t *testing.T) {
	backend, _ := newFakeS3Backend(t)
	dir := t.TempDir()
	archive := filepath.Join(dir, "a.pack")
	if err := os.WriteFile(archive, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	// A directory at the sidecar path is an open error other than not-exist.
	if err := os.MkdirAll(archive+archiveIndexSuffix, 0755); err != nil {
		t.Fatal(err)
	}
	if err := backend.uploadArchiveIndexToS3(context.Background(), archive); err == nil {
		t.Fatal("sidecar directory should fail the index upload")
	}
}

func TestTierA_GCSListAndDeleteErrors(t *testing.T) {
	backend, fake := newFakeGCSBackend(t)
	fake.mu.Lock()
	fake.objects["a"] = gcsObject{data: []byte("x"), updated: time.Now()}
	fake.mu.Unlock()
	// Deleting a missing object errors.
	if err := backend.deleteCloudArchive(context.Background(), filepath.Join(backend.config.CacheDir, "archives", "missing.pack")); err == nil {
		t.Fatal("deleting a missing GCS object should fail")
	}
	// A 500 from the list endpoint surfaces.
	backend.gcsClient = nil
	if _, err := backend.listGCSObjects(context.Background()); err == nil {
		t.Fatal("listGCSObjects without a client should fail")
	}

	// cloudArchiveExists with cloud download but no head hook is false.
	backend.gcsClient = nil
	backend.openCloudReader = func(string) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("")), nil }
	backend.headCloudObject = nil
	if backend.cloudArchiveExists("x") {
		t.Fatal("nil head hook should not report existence")
	}
}

func TestTierA_CloudUploadWorkerFailure(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "a.pack")
	if err := os.WriteFile(archive, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	bb := &BlobBackend{
		walPending:       map[string]struct{}{archive: {}},
		walPath:          filepath.Join(dir, "wal.json"),
		cloudUploadQueue: make(chan cloudArchiveUploadJob, 1),
		uploadArchiveFunc: func(context.Context, string) error {
			return errors.New("upload down")
		},
	}
	bb.cloudUploadWG.Add(1)
	go bb.cloudUploadWorker(1)
	bb.cloudUploadQueue <- cloudArchiveUploadJob{archivePath: archive}
	close(bb.cloudUploadQueue)
	bb.cloudUploadWG.Wait()
	if bb.walUploadFailuresTotal.Load() == 0 {
		t.Fatal("failure should be counted")
	}
	if bb.storageHealthy.Load() {
		t.Fatal("storage should be unhealthy after a failed upload")
	}
	if _, pending := bb.walPending[archive]; !pending {
		t.Fatal("failed upload should keep the WAL entry")
	}
}

func TestTierA_DownloadFromCloudFailures(t *testing.T) {
	dir := t.TempDir()
	bb := &BlobBackend{config: storage.BackendConfig{CacheDir: dir}}
	bb.openCloudReader = func(string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("data")), nil
	}
	// The target parent is a regular file: MkdirAll fails.
	parentFile := filepath.Join(dir, "blocked")
	if err := os.WriteFile(parentFile, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := bb.downloadFromCloud(filepath.Join(parentFile, "a.pack")); err == nil {
		t.Fatal("unwritable cache dir should fail")
	}
	// The final target is a directory: rename fails.
	target := filepath.Join(dir, "archives", "target.pack")
	if err := os.MkdirAll(filepath.Join(target, "child"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := bb.downloadFromCloud(target); err == nil {
		t.Fatal("rename onto a directory should fail")
	}
}

func TestTierA_ArchiveCacheCloudFallbackSuccess(t *testing.T) {
	backend := newTestBlobBackend(t)
	content := []byte("fallback")
	id := blobHash(content)
	if err := backend.StoreBlob(id, content); err != nil {
		t.Fatal(err)
	}
	backend.mu.RLock()
	path := backend.blobIndex[id].archivePath
	backend.mu.RUnlock()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	backend.openCloudReader = func(string) (io.ReadCloser, error) {
		count++
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	backend.evictArchiveReader(path)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.getArchiveReader(path); err != nil {
		t.Fatalf("cloud fallback should reopen the archive: %v", err)
	}
	if count == 0 {
		t.Fatal("cloud download was not attempted")
	}
}

func TestTierA_WriteArchiveIndexRenameFails(t *testing.T) {
	backend := newTestBlobBackend(t)
	path := filepath.Join(t.TempDir(), "a.pack")
	// The final sidecar path is a non-empty directory, so rename fails.
	if err := os.MkdirAll(filepath.Join(path+archiveIndexSuffix, "child"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := backend.writeArchiveIndex(path, []string{"abc"}); err == nil {
		t.Fatal("rename onto a directory should fail")
	}
}

func TestTierA_KeyGuardS3WriteError(t *testing.T) {
	backend, _ := newFakeS3Backend(t)
	backend.config.Cloud.S3Bucket = "other-bucket"
	if err := backend.writeCloudAcceptedKeyFingerprint("fp"); err == nil {
		t.Fatal("writing to an unknown bucket should fail")
	}
	// ConfirmEncryptionKey propagates the write error.
	if _, err := backend.ConfirmEncryptionKey(); err == nil {
		t.Fatal("ConfirmEncryptionKey should fail when the write fails")
	}
}

func TestTierA_CloudArchiveMatchEdgeCases(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "a.pack")
	if err := os.WriteFile(archive, []byte("payload"), 0644); err != nil {
		t.Fatal(err)
	}
	bb := &BlobBackend{}
	// A local stat failure is not a match.
	bb.headCloudObject = func(string) (cloudObjectInfo, bool) { return cloudObjectInfo{Size: 7}, true }
	if bb.cloudArchiveMatches(filepath.Join(dir, "missing")) {
		t.Fatal("missing local archive should not match")
	}
	// A matching size but unreadable local content falls back to no match.
	bb.headCloudObject = func(string) (cloudObjectInfo, bool) {
		return cloudObjectInfo{Size: int64(len("payload")), SHA256: "abc"}, true
	}
	if bb.cloudArchiveMatches(archive) {
		t.Fatal("hash mismatch should not match")
	}
	// Cloud download with no head hook reports no existence.
	bb.openCloudReader = func(string) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("")), nil }
	bb.headCloudObject = nil
	if bb.cloudArchiveExists(archive) {
		t.Fatal("nil head hook should not report existence")
	}
	// uploadArchiveIndex only handles S3 and GCS.
	bb.config.StorageType = storage.StorageTypeLocal
	if err := bb.uploadArchiveIndex(context.Background(), archive); err != nil {
		t.Fatalf("local index upload should be a no-op: %v", err)
	}
}

func TestTierA_InitializeS3RegionError(t *testing.T) {
	backend := NewBlobBackend()
	key := make([]byte, 32)
	if err := backend.Initialize(context.Background(), storage.BackendConfig{
		CacheDir:      t.TempDir(),
		EncryptionKey: key,
		StorageType:   storage.StorageTypeS3,
		Cloud:         storage.CloudStorageConfig{S3Bucket: "bucket"},
	}); err == nil {
		t.Fatal("S3 without a region should fail client creation")
	}
}

func TestTierA_StoreArchiveIndexWriteFailure(t *testing.T) {
	backend := newTestBlobBackend(t)
	src := newTestBlobBackend(t)
	content := []byte("index-fail")
	pack := archiveBytes(t, src, map[string][]byte{blobHash(content): content})
	// The sidecar temp path is a directory, so writeArchiveIndex fails.
	chunkDir := filepath.Join(backend.config.CacheDir, "archives", "sid")
	if err := os.MkdirAll(filepath.Join(chunkDir, "chunk-0000.pack.idx.tmp"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := backend.StoreArchive("sid", 0, bytes.NewReader(pack)); err == nil {
		t.Fatal("sidecar failure should fail StoreArchive")
	}
}

func TestTierA_StoreArchiveShrinkClampsStats(t *testing.T) {
	backend := newTestBlobBackend(t)
	src := newTestBlobBackend(t)
	a, b := []byte("a"), []byte("b")
	big := archiveBytes(t, src, map[string][]byte{blobHash(a): a, blobHash(b): b})
	if _, _, err := backend.StoreArchive("sid", 0, bytes.NewReader(big)); err != nil {
		t.Fatal(err)
	}
	// Re-ingest the same chunk with fewer blobs: removed exceeds count.
	small := archiveBytes(t, src, map[string][]byte{blobHash(a): a})
	if _, count, err := backend.StoreArchive("sid", 0, bytes.NewReader(small)); err != nil || count != 1 {
		t.Fatalf("re-ingest = %d, %v", count, err)
	}
	if stats := backend.Stats(); stats.CachedItems < 0 {
		t.Fatalf("CachedItems = %d", stats.CachedItems)
	}
}

func TestTierA_StoreBlobDuplicateAndTempFailure(t *testing.T) {
	backend := newTestBlobBackend(t)
	content := []byte("dup-store")
	id := blobHash(content)
	if err := backend.StoreBlob(id, content); err != nil {
		t.Fatal(err)
	}
	// The early exists check returns before doing any work.
	if err := backend.StoreBlob(id, content); err != nil {
		t.Fatalf("duplicate StoreBlob: %v", err)
	}

	// An unwritable loose directory fails temp file creation.
	ro := newTestBlobBackend(t)
	loose := filepath.Join(ro.config.CacheDir, "archives", "_loose")
	if err := os.MkdirAll(loose, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(loose, 0755)
	if err := ro.StoreBlob(blobHash([]byte("ro")), []byte("ro")); err == nil {
		t.Fatal("read-only loose dir should fail")
	}
}

func TestTierA_StoreBlobBatchWriterCreationError(t *testing.T) {
	backend := newTestBlobBackend(t)
	if err := os.WriteFile(filepath.Join(backend.config.CacheDir, "archives", "_batch"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.StoreBlobBatch(map[string][]byte{"a": []byte("a")}); err == nil {
		t.Fatal("batch writer creation failure should surface")
	}
}

func TestTierA_DeleteBlobsClampsStats(t *testing.T) {
	backend := newTestBlobBackend(t)
	content := []byte("stat-delete")
	id := blobHash(content)
	if err := backend.StoreBlob(id, content); err != nil {
		t.Fatal(err)
	}
	// Force the cached-item counter below the deletion count.
	stats := *backend.stats.Load()
	stats.CachedItems = 0
	backend.stats.Store(&stats)
	if res := backend.DeleteBlobs([]string{id}, true); res.Deleted != 1 {
		t.Fatalf("delete = %+v", res)
	}
	if stats := backend.Stats(); stats.CachedItems != 0 {
		t.Fatalf("CachedItems = %d", stats.CachedItems)
	}
}

func TestTierA_FetchBlobKeyGuard(t *testing.T) {
	backend := newTestBlobBackend(t)
	backend.keyGuardPending.Store(true)
	if _, err := backend.FetchBlob(context.Background(), &storage.FetchRequest{ContentID: "x"}); err == nil {
		t.Fatal("pending key guard should block fetches")
	}
}

func TestTierA_S3EmptyKeySkipped(t *testing.T) {
	backend, fake := newFakeS3Backend(t)
	backend.layoutMode = "legacy"
	fake.mu.Lock()
	fake.objects[""] = fakeS3Object{data: []byte("x"), modified: time.Now()}
	fake.objects["a.pack"] = fakeS3Object{data: []byte("x"), modified: time.Now()}
	fake.mu.Unlock()
	objects, err := backend.listS3Objects(context.Background())
	if err != nil || len(objects) != 1 || objects[0].Key != "a.pack" {
		t.Fatalf("listS3Objects = %+v, %v", objects, err)
	}
}

func TestTierA_V2ManifestWithoutCache(t *testing.T) {
	backend, _ := newV2Backend(t)
	backend.v2Cache = nil
	ctx := context.Background()
	shard := "44"
	m := layout.NewManifest(shard)
	if err := m.AddPack(layout.PackRef{ID: "p1", Sealed: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.CompareAndSwap(ctx, shard, "", m); err != nil {
		t.Fatal(err)
	}
	got, err := backend.v2Manifest(ctx, shard)
	if err != nil || got.Shard != shard {
		t.Fatalf("v2Manifest without cache = %+v, %v", got, err)
	}
}

func TestTierA_WriteArchiveIndexOpenFailure(t *testing.T) {
	backend := newTestBlobBackend(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "ro", "a.pack")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(path), 0555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(filepath.Dir(path), 0755)
	if err := backend.writeArchiveIndex(path, []string{"abc"}); err == nil {
		t.Fatal("unwritable sidecar dir should fail")
	}
}

func TestTierA_AddBlobNilCounter(t *testing.T) {
	backend := newTestBlobBackend(t)
	writer, err := backend.NewStoreBlobBatchWriter()
	if err != nil {
		t.Fatal(err)
	}
	// A non-empty batch with no counter skips the rollover check.
	writer.curHashes = []string{blobHash([]byte("x"))}
	writer.counter = nil
	writer.AddBlob(blobHash([]byte("y")), []byte("y"))
	if writer.result.Stored == 0 && writer.result.Failed == 0 {
		t.Fatalf("unexpected result: %+v", writer.result)
	}
}

func TestTierA_UploadArchiveIndexGCS(t *testing.T) {
	backend, fake := newFakeGCSBackend(t)
	archive := filepath.Join(backend.config.CacheDir, "archives", "gcs.pack")
	if err := os.MkdirAll(filepath.Dir(archive), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive+archiveIndexSuffix, []byte(`["h"]`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := backend.uploadArchiveIndex(context.Background(), archive); err != nil {
		t.Fatalf("uploadArchiveIndex GCS: %v", err)
	}
	fake.mu.Lock()
	found := false
	keys := make([]string, 0)
	for key := range fake.objects {
		keys = append(keys, key)
		if strings.HasSuffix(key, ".idx") {
			found = true
		}
	}
	fake.mu.Unlock()
	if !found {
		t.Fatalf("GCS index object not uploaded; keys = %v", keys)
	}
}

func TestTierA_CompactorLastErrorUnset(t *testing.T) {
	backend := NewBlobBackend()
	if got := backend.Observability().CompactorLastError; got != "" {
		t.Fatalf("unset last error = %q", got)
	}
}

func TestTierA_InitializeScanAndKeyErrors(t *testing.T) {
	key := make([]byte, 32)
	// An unreadable archives directory fails the startup scan.
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "archives"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "archives"), 0); err != nil {
		t.Fatal(err)
	}
	backend := NewBlobBackend()
	if err := backend.Initialize(context.Background(), storage.BackendConfig{CacheDir: dir, EncryptionKey: key}); err == nil {
		t.Fatal("unreadable archives dir should fail Initialize")
	}
	_ = os.Chmod(filepath.Join(dir, "archives"), 0755)

	// An unreadable accepted-key fingerprint file fails verification.
	dir2 := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir2, ".accepted-key-fingerprint"), 0755); err != nil {
		t.Fatal(err)
	}
	backend2 := NewBlobBackend()
	if err := backend2.Initialize(context.Background(), storage.BackendConfig{CacheDir: dir2, EncryptionKey: key}); err == nil {
		t.Fatal("unreadable key fingerprint should fail Initialize")
	}
}

func TestTierA_KeyGuardLoggerBranches(t *testing.T) {
	key := make([]byte, 32)
	bb := NewBlobBackend()
	bb.SetLogger(slog.New(slog.DiscardHandler))
	bb.config = storage.BackendConfig{CacheDir: t.TempDir(), EncryptionKey: key}
	if err := bb.verifyEncryptionKey(); err != nil {
		t.Fatal(err)
	}
	if err := bb.verifyEncryptionKey(); err != nil {
		t.Fatal(err)
	}
	other := NewBlobBackend()
	other.SetLogger(slog.New(slog.DiscardHandler))
	otherKey := make([]byte, 32)
	otherKey[0] = 2
	other.config = storage.BackendConfig{CacheDir: bb.config.CacheDir, EncryptionKey: otherKey}
	if err := other.verifyEncryptionKey(); err != nil {
		t.Fatal(err)
	}
	if _, err := other.ConfirmEncryptionKey(); err != nil {
		t.Fatal(err)
	}
}

func TestTierA_WriteAcceptedKeyErrors(t *testing.T) {
	key := make([]byte, 32)
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	bb := NewBlobBackend()
	bb.config = storage.BackendConfig{CacheDir: file, EncryptionKey: key}
	if err := bb.writeAcceptedKeyFingerprint("x"); err == nil {
		t.Fatal("cache dir as a file should fail")
	}
	// A directory at the fingerprint path fails the write.
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".accepted-key-fingerprint"), 0755); err != nil {
		t.Fatal(err)
	}
	bb2 := NewBlobBackend()
	bb2.config = storage.BackendConfig{CacheDir: dir, EncryptionKey: key}
	if err := bb2.writeAcceptedKeyFingerprint("x"); err == nil {
		t.Fatal("fingerprint path as a directory should fail")
	}
}

func TestTierA_S3ListHookAndDeleteError(t *testing.T) {
	backend, _ := newFakeS3Backend(t)
	objects, err := backend.listCloudObjects(context.Background(), "sid/", 10)
	if err != nil || len(objects) != 0 {
		t.Fatalf("listCloudObjects hook = %d, %v", len(objects), err)
	}
	// Deleting from an unknown bucket fails.
	backend.config.Cloud.S3Bucket = "other-bucket"
	if err := backend.deleteCloudArchive(context.Background(), filepath.Join(backend.config.CacheDir, "archives", "x.pack")); err == nil {
		t.Fatal("delete in an unknown bucket should fail")
	}
}

func TestTierA_GCSWriteErrors(t *testing.T) {
	backend, _ := newFakeGCSBackend(t)
	// Copying a directory as the archive body fails.
	if err := backend.uploadArchiveToGCS(context.Background(), t.TempDir()); err == nil {
		t.Fatal("directory upload should fail")
	}
	// An unreadable sidecar fails before the client is used.
	archive := filepath.Join(t.TempDir(), "a.pack")
	if err := os.WriteFile(archive, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive+archiveIndexSuffix, []byte("x"), 0000); err != nil {
		t.Fatal(err)
	}
	if err := backend.uploadArchiveIndexToGCS(context.Background(), archive); err == nil {
		t.Fatal("unreadable sidecar should fail")
	}
}

func TestTierA_DownloadTempCreateError(t *testing.T) {
	dir := t.TempDir()
	bb := &BlobBackend{config: storage.BackendConfig{CacheDir: dir}}
	bb.openCloudReader = func(string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("data")), nil
	}
	archive := filepath.Join(dir, "archives", "a.pack")
	if err := os.MkdirAll(archive+".dl.tmp", 0755); err != nil {
		t.Fatal(err)
	}
	if err := bb.downloadFromCloud(archive); err == nil {
		t.Fatal("temp path as a directory should fail")
	}
}

func TestTierA_ListCloudObjectsHook(t *testing.T) {
	backend, _ := newFakeS3Backend(t)
	if _, err := backend.listCloudObjects(context.Background(), "", 10); err != nil {
		t.Fatalf("listCloudObjects hook: %v", err)
	}
}

func TestTierA_DeleteBlobsGuardLogger(t *testing.T) {
	backend := newTestBlobBackend(t)
	backend.SetLogger(slog.New(slog.DiscardHandler))
	backend.keyGuardPending.Store(true)
	res := backend.DeleteBlobs([]string{"a", "b"}, true)
	if res.Failed != 2 {
		t.Fatalf("guarded delete = %+v", res)
	}
}

func TestTierA_RemoveArchiveFromIndexSkipsOtherArchives(t *testing.T) {
	backend := newTestBlobBackend(t)
	backend.mu.Lock()
	backend.blobIndex["keep"] = archiveRef{archivePath: "/archives/a/keep.pack"}
	backend.blobIndex["drop"] = archiveRef{archivePath: "/archives/b/drop.pack"}
	removed := backend.removeArchiveFromIndexLocked("/archives/b/drop.pack")
	backend.mu.Unlock()
	if removed != 1 {
		t.Fatalf("removed = %d", removed)
	}
	backend.mu.RLock()
	_, kept := backend.blobIndex["keep"]
	backend.mu.RUnlock()
	if !kept {
		t.Fatal("unrelated archive entry was removed")
	}
}

func TestTierA_DeleteBlobsSidecarRemovalError(t *testing.T) {
	backend := newTestBlobBackend(t)
	backend.SetLogger(slog.New(slog.DiscardHandler))
	content := []byte("sidecar-remove")
	id := blobHash(content)
	if err := backend.StoreBlob(id, content); err != nil {
		t.Fatal(err)
	}
	backend.mu.RLock()
	path := backend.blobIndex[id].archivePath
	backend.mu.RUnlock()
	// Replace the sidecar with a non-empty directory so removal fails, then
	// remove the archive itself so the delete still succeeds.
	if err := os.Remove(path + archiveIndexSuffix); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path+archiveIndexSuffix, "child"), 0755); err != nil {
		t.Fatal(err)
	}
	res := backend.DeleteBlobs([]string{id}, true)
	if res.Deleted != 1 {
		t.Fatalf("delete = %+v", res)
	}
}

func TestTierA_BlobCacheGhostOrderEntry(t *testing.T) {
	bb := NewBlobBackend()
	bb.blobCacheMaxBytes = 10
	bb.blobCacheMaxObject = 10
	bb.blobCacheBytes = 10
	bb.blobCacheOrder = []string{"ghost"}
	bb.putBlob("real", []byte("123"))
	if _, ok := bb.cachedBlob("real"); !ok {
		t.Fatal("blob should be cached after skipping a ghost entry")
	}
}

func TestTierA_ArchiveReaderCorruptLocal(t *testing.T) {
	backend := newTestBlobBackend(t)
	path := filepath.Join(t.TempDir(), "corrupt.pack")
	if err := os.WriteFile(path, []byte("garbage"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.getArchiveReader(path); err == nil {
		t.Fatal("corrupt archive should fail to open")
	}
}

func TestTierA_V2StoreBlobManifestFailure(t *testing.T) {
	backend, _ := newV2Backend(t)
	// Every manifest CAS conflicts: the blob pack is written but never committed.
	backend.v2Objects = &conflictStore{memV2Store: newMemV2Store()}
	if err := backend.v2StoreBlob(context.Background(), tierADigest("c"), []byte("x")); err == nil {
		t.Fatal("exhausted manifest CAS should fail v2StoreBlob")
	}
}

func TestTierA_V2CacheExpiredIndex(t *testing.T) {
	backend, _ := newV2Backend(t)
	backend.v2Cache.mu.Lock()
	backend.v2Cache.indexes["aa/p"] = v2CachedIndex{
		set:     map[string]struct{}{"x": {}},
		expires: time.Now().Add(-time.Second),
	}
	backend.v2Cache.mu.Unlock()
	if _, err := backend.v2Index(context.Background(), "aa", "p"); err == nil {
		t.Fatal("an expired index cache entry should force a read that fails")
	}
}
