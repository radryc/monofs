package blob

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/radryc/monofs/internal/storage"
)

type fakeS3Object struct {
	data     []byte
	metadata map[string]string
	etag     string
	modified time.Time
}

// fakeS3 is a minimal path-style S3 endpoint covering the operations the blob
// backend uses: Get/Put/Head/DeleteObject and ListObjectsV2.
type fakeS3 struct {
	mu      sync.Mutex
	bucket  string
	objects map[string]fakeS3Object
	seq     int
}

func newFakeS3(t *testing.T, bucket string) (*fakeS3, *httptest.Server) {
	t.Helper()
	f := &fakeS3{bucket: bucket, objects: make(map[string]fakeS3Object)}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	path := strings.TrimPrefix(r.URL.Path, "/")
	if !strings.HasPrefix(path, f.bucket) {
		writeS3Error(w, http.StatusNotFound, "NoSuchBucket", "bucket missing")
		return
	}
	key := strings.TrimPrefix(strings.TrimPrefix(path, f.bucket), "/")

	// ListObjectsV2: GET /<bucket>?list-type=2
	if key == "" && r.Method == http.MethodGet {
		f.list(w, r)
		return
	}

	switch r.Method {
	case http.MethodPut:
		data, err := io.ReadAll(r.Body)
		if err != nil {
			writeS3Error(w, http.StatusBadRequest, "InvalidRequest", "read body")
			return
		}
		if r.Header.Get("If-None-Match") == "*" {
			if _, exists := f.objects[key]; exists {
				writeS3Error(w, http.StatusPreconditionFailed, "PreconditionFailed", "exists")
				return
			}
		}
		if match := r.Header.Get("If-Match"); match != "" {
			existing, ok := f.objects[key]
			if !ok || existing.etag != match {
				writeS3Error(w, http.StatusPreconditionFailed, "PreconditionFailed", "etag mismatch")
				return
			}
		}
		f.seq++
		metadata := map[string]string{}
		for name, values := range r.Header {
			lower := strings.ToLower(name)
			if strings.HasPrefix(lower, "x-amz-meta-") && len(values) > 0 {
				metadata[strings.TrimPrefix(lower, "x-amz-meta-")] = values[0]
			}
		}
		etag := fmt.Sprintf("\"etag-%d\"", f.seq)
		f.objects[key] = fakeS3Object{data: data, metadata: metadata, etag: etag, modified: time.Now().UTC()}
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		obj, ok := f.objects[key]
		if !ok {
			writeS3Error(w, http.StatusNotFound, "NoSuchKey", "missing")
			return
		}
		w.Header().Set("ETag", obj.etag)
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(obj.data)))
		for k, v := range obj.metadata {
			w.Header().Set("x-amz-meta-"+k, v)
		}
		_, _ = w.Write(obj.data)
	case http.MethodHead:
		obj, ok := f.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(obj.data)))
		for k, v := range obj.metadata {
			w.Header().Set("x-amz-meta-"+k, v)
		}
		w.WriteHeader(http.StatusOK)
	case http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		writeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "unsupported")
	}
}

type listBucketResult struct {
	XMLName     xml.Name      `xml:"ListBucketResult"`
	Xmlns       string        `xml:"xmlns,attr"`
	Name        string        `xml:"Name"`
	Prefix      string        `xml:"Prefix"`
	KeyCount    int           `xml:"KeyCount"`
	MaxKeys     int           `xml:"MaxKeys"`
	IsTruncated bool          `xml:"IsTruncated"`
	Contents    []listContent `xml:"Contents"`
}

type listContent struct {
	Key          string `xml:"Key"`
	Size         int64  `xml:"Size"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	StorageClass string `xml:"StorageClass"`
}

func (f *fakeS3) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	prefix := q.Get("prefix")
	result := listBucketResult{
		Xmlns:    "http://s3.amazonaws.com/doc/2006-03-01/",
		Name:     f.bucket,
		Prefix:   prefix,
		MaxKeys:  1000,
		KeyCount: 0,
	}
	for key, obj := range f.objects {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		result.Contents = append(result.Contents, listContent{
			Key:          key,
			Size:         int64(len(obj.data)),
			LastModified: obj.modified.Format("2006-01-02T15:04:05.000Z"),
			ETag:         obj.etag,
		})
	}
	result.KeyCount = len(result.Contents)
	w.Header().Set("Content-Type", "application/xml")
	_ = xml.NewEncoder(w).Encode(result)
}

func writeS3Error(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(fmt.Sprintf(
		`<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message><RequestId>req-1</RequestId></Error>`,
		code, message)))
}

func newFakeS3Backend(t *testing.T) (*BlobBackend, *fakeS3) {
	t.Helper()
	fake, srv := newFakeS3(t, "test-bucket")
	client := s3.NewFromConfig(aws.Config{
		Region:      "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider("key", "secret", ""),
		HTTPClient:  srv.Client(),
	}, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(srv.URL)
		o.UsePathStyle = true
	})
	backend := newTestBlobBackend(t)
	backend.s3Client = client
	backend.config.StorageType = storage.StorageTypeS3
	backend.config.Cloud.S3Bucket = "test-bucket"
	backend.openCloudReader = backend.openS3Reader
	backend.uploadArchiveFunc = backend.uploadArchiveToS3
	backend.headCloudObject = backend.headS3Object
	backend.listCloudObjects = func(ctx context.Context, prefix string, max int) ([]storage.StorageObject, error) {
		return backend.listS3ObjectsPrefix(ctx, prefix, max)
	}
	backend.v2Objects = &s3V2ObjectStore{bb: backend}
	return backend, fake
}

func TestTierA_S3ArchiveUploadHeadReadDelete(t *testing.T) {
	backend, fake := newFakeS3Backend(t)
	ctx := context.Background()

	archive := filepath.Join(backend.config.CacheDir, "archives", "sid", "chunk.pack")
	if err := os.MkdirAll(filepath.Dir(archive), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, []byte("archive-body"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive+archiveIndexSuffix, []byte(`["hash"]`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := backend.uploadArchiveToS3(ctx, archive); err != nil {
		t.Fatalf("uploadArchiveToS3: %v", err)
	}
	fake.mu.Lock()
	_, packOK := fake.objects["sid/chunk.pack"]
	_, idxOK := fake.objects["sid/chunk.pack.idx"]
	meta := fake.objects["sid/chunk.pack"].metadata["sha256"]
	fake.mu.Unlock()
	if !packOK || !idxOK || meta == "" {
		t.Fatalf("uploaded objects missing: pack=%v idx=%v meta=%q", packOK, idxOK, meta)
	}

	info, ok := backend.headS3Object("sid/chunk.pack")
	if !ok || info.Size != int64(len("archive-body")) || info.SHA256 != meta {
		t.Fatalf("headS3Object = %+v, %v", info, ok)
	}
	if _, ok := backend.headS3Object("missing"); ok {
		t.Fatal("head of a missing object should fail")
	}
	rc, err := backend.openS3Reader("sid/chunk.pack")
	if err != nil {
		t.Fatalf("openS3Reader: %v", err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	if string(data) != "archive-body" {
		t.Fatalf("reader = %q", data)
	}
	if _, err := backend.openS3Reader("missing"); err == nil {
		t.Fatal("reader of a missing object should fail")
	}

	if err := backend.deleteCloudArchive(ctx, archive); err != nil {
		t.Fatalf("deleteCloudArchive: %v", err)
	}
	fake.mu.Lock()
	_, packStill := fake.objects["sid/chunk.pack"]
	_, idxStill := fake.objects["sid/chunk.pack.idx"]
	fake.mu.Unlock()
	if packStill || idxStill {
		t.Fatal("deleteCloudArchive left objects behind")
	}

	// Upload errors surface when the archive cannot be read.
	if err := backend.uploadArchiveToS3(ctx, filepath.Join(t.TempDir(), "nope.pack")); err == nil {
		t.Fatal("missing archive upload should fail")
	}
	// A missing sidecar is tolerated.
	only := filepath.Join(backend.config.CacheDir, "archives", "sid", "only.pack")
	if err := os.WriteFile(only, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := backend.uploadArchiveToS3(ctx, only); err != nil {
		t.Fatalf("upload without sidecar: %v", err)
	}
}

func TestTierA_S3ObjectListing(t *testing.T) {
	backend, fake := newFakeS3Backend(t)
	ctx := context.Background()
	fake.mu.Lock()
	for _, key := range []string{"sid/a.pack", "sid/a.pack.idx", "sid/b.pack", "other/c.pack", "empty-key"} {
		fake.objects[key] = fakeS3Object{data: []byte("x"), etag: "\"e\"", modified: time.Now()}
	}
	fake.mu.Unlock()

	objects, err := backend.listS3Objects(ctx)
	if err != nil {
		t.Fatalf("listS3Objects: %v", err)
	}
	if len(objects) != 5 {
		t.Fatalf("listS3Objects = %d", len(objects))
	}
	archives, err := backend.ListStorageObjects(ctx)
	if err != nil {
		t.Fatalf("ListStorageObjects: %v", err)
	}
	if len(archives) != 3 {
		t.Fatalf("archives = %+v", archives)
	}

	prefixed, err := backend.listS3ObjectsPrefix(ctx, "sid/", 10)
	if err != nil || len(prefixed) != 3 {
		t.Fatalf("listS3ObjectsPrefix = %d, %v", len(prefixed), err)
	}
	limited, err := backend.listS3ObjectsPrefix(ctx, "sid/", 2)
	if err != nil || len(limited) != 2 {
		t.Fatalf("limited listing = %d, %v", len(limited), err)
	}
	// A zero max uses the default.
	if got, err := backend.listS3ObjectsPrefix(ctx, "sid/", 0); err != nil || len(got) != 3 {
		t.Fatalf("default-max listing = %d, %v", len(got), err)
	}
	// The configured prefix is prepended.
	backend.config.Cloud.S3Prefix = "base"
	if got, err := backend.listS3ObjectsPrefix(ctx, "sid/", 10); err != nil || len(got) != 0 {
		t.Fatalf("prefixed listing = %d, %v", len(got), err)
	}
}

func TestTierA_S3V2ObjectStore(t *testing.T) {
	backend, _ := newFakeS3Backend(t)
	ctx := context.Background()
	store := &s3V2ObjectStore{bb: backend}

	etag, err := store.Put(ctx, "key", []byte("data"), "", "*")
	if err != nil || etag == "" {
		t.Fatalf("Put = %q, %v", etag, err)
	}
	data, gotETag, err := store.Get(ctx, "key")
	if err != nil || string(data) != "data" || gotETag == "" {
		t.Fatalf("Get = %q, %q, %v", data, gotETag, err)
	}
	// Conditional put against the current etag succeeds; a stale etag conflicts.
	if _, err := store.Put(ctx, "key", []byte("two"), gotETag, ""); err != nil {
		t.Fatalf("conditional Put: %v", err)
	}
	if _, err := store.Put(ctx, "key", []byte("three"), "stale", ""); err == nil {
		t.Fatal("stale If-Match should conflict")
	}
	// If-None-Match against an existing key conflicts.
	if _, err := store.Put(ctx, "key", []byte("four"), "", "*"); err == nil {
		t.Fatal("If-None-Match on an existing key should conflict")
	}
	if err := store.Delete(ctx, "key"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	// Missing objects map to os.ErrNotExist.
	if _, _, err := store.Get(ctx, "key"); err == nil || !os.IsNotExist(err) {
		t.Fatalf("Get missing = %v", err)
	}

	// A nil client is rejected.
	plain := &s3V2ObjectStore{bb: NewBlobBackend()}
	if _, _, err := plain.Get(ctx, "k"); err == nil {
		t.Fatal("Get without a client should fail")
	}
	if _, err := plain.Put(ctx, "k", nil, "", ""); err == nil {
		t.Fatal("Put without a client should fail")
	}
	if err := plain.Delete(ctx, "k"); err == nil {
		t.Fatal("Delete without a client should fail")
	}
}

type fakeAPIError struct{ code string }

func (e fakeAPIError) Error() string                 { return e.code }
func (e fakeAPIError) ErrorCode() string             { return e.code }
func (e fakeAPIError) ErrorMessage() string          { return e.code }
func (e fakeAPIError) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }

func TestTierA_S3ErrorClassification(t *testing.T) {
	for _, code := range []string{"NoSuchKey", "NotFound", "404"} {
		if !isS3NotFound(fakeAPIError{code: code}) {
			t.Errorf("isS3NotFound(%s) = false", code)
		}
	}
	if !isS3NotFound(fmt.Errorf("StatusCode: 404")) {
		t.Fatal("string 404 should be not-found")
	}
	if isS3NotFound(fakeAPIError{code: "AccessDenied"}) {
		t.Fatal("AccessDenied is not not-found")
	}
	for _, code := range []string{"PreconditionFailed", "ConditionalRequestConflict"} {
		if !isS3Precondition(fakeAPIError{code: code}) {
			t.Errorf("isS3Precondition(%s) = false", code)
		}
	}
	for _, msg := range []string{"preconditionfailed", "StatusCode: 412", "conditionalrequestconflict"} {
		if !isS3Precondition(errors.New(msg)) {
			t.Errorf("isS3Precondition(%q) = false", msg)
		}
	}
	if isS3Precondition(errors.New("other")) {
		t.Fatal("unrelated error is not a precondition failure")
	}
	if got := s3ErrorCode(fakeAPIError{code: "X"}); got != "X" {
		t.Fatalf("s3ErrorCode = %q", got)
	}
	if got := s3ErrorCode(errors.New("plain")); got != "" {
		t.Fatalf("s3ErrorCode plain = %q", got)
	}
}

func TestTierA_InitializeValidation(t *testing.T) {
	ctx := context.Background()

	backend := NewBlobBackend()
	if err := backend.Initialize(ctx, storage.BackendConfig{}); err == nil {
		t.Fatal("missing encryption key should fail")
	}
	if err := backend.Initialize(ctx, storage.BackendConfig{EncryptionKey: make([]byte, 16)}); err == nil {
		t.Fatal("short encryption key should fail")
	}

	key := make([]byte, 32)
	if err := backend.Initialize(ctx, storage.BackendConfig{
		CacheDir: t.TempDir(), EncryptionKey: key, StorageType: storage.StorageTypeS3,
	}); err == nil {
		t.Fatal("S3 without a bucket should fail")
	}
	if err := backend.Initialize(ctx, storage.BackendConfig{
		CacheDir: t.TempDir(), EncryptionKey: key, StorageType: storage.StorageTypeGCS,
	}); err == nil {
		t.Fatal("GCS without a bucket should fail")
	}

	// A cache dir that is a file fails.
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := backend.Initialize(ctx, storage.BackendConfig{CacheDir: file, EncryptionKey: key}); err == nil {
		t.Fatal("file cache dir should fail")
	}
}

func TestTierA_InitializeS3AgainstFake(t *testing.T) {
	fake, srv := newFakeS3(t, "init-bucket")
	backend := NewBlobBackend()
	key := make([]byte, 32)
	err := backend.Initialize(context.Background(), storage.BackendConfig{
		CacheDir:      t.TempDir(),
		EncryptionKey: key,
		StorageType:   storage.StorageTypeS3,
		Cloud: storage.CloudStorageConfig{
			S3Bucket:        "init-bucket",
			S3Region:        "us-east-1",
			S3Endpoint:      srv.URL,
			S3AccessKeyID:   "key",
			S3SecretAccessKey: "secret",
			S3UsePathStyle:  true,
		},
	})
	if err != nil {
		t.Fatalf("Initialize S3: %v", err)
	}
	defer backend.Close()
	if backend.s3Client == nil || backend.v2Objects == nil || backend.uploadArchiveFunc == nil {
		t.Fatalf("S3 initialization incomplete: %+v", backend)
	}

	// Storing a blob goes through the S3 v2 object store when layout v2 is on.
	backend.layoutMode = "v2"
	backend.uploadArchiveFunc = backend.uploadArchiveToS3
	id := tierADigest("a")
	if err := backend.StoreBlob(id, []byte("s3-blob")); err != nil {
		t.Fatalf("StoreBlob over S3: %v", err)
	}
	fake.mu.Lock()
	hasManifest := false
	for key := range fake.objects {
		if strings.HasSuffix(key, "MANIFEST.json") {
			hasManifest = true
		}
	}
	fake.mu.Unlock()
	if !hasManifest {
		t.Fatal("v2 manifest was not written to S3")
	}
}

func TestTierA_S3KeyFingerprint(t *testing.T) {
	backend, fake := newFakeS3Backend(t)
	if err := backend.writeCloudAcceptedKeyFingerprint("fingerprint"); err != nil {
		t.Fatalf("writeCloudAcceptedKeyFingerprint: %v", err)
	}
	fake.mu.Lock()
	_, ok := fake.objects[acceptedKeyFingerprintPath]
	fake.mu.Unlock()
	if !ok {
		t.Fatal("fingerprint object missing")
	}
	// The cloud read path returns the stored fingerprint.
	fp, location, err := backend.readAcceptedKeyFingerprint()
	if err != nil || fp != "fingerprint" || !strings.HasPrefix(location, "s3://test-bucket/") {
		t.Fatalf("readAcceptedKeyFingerprint = %q, %q, %v", fp, location, err)
	}
}

func TestTierA_S3KeyGuardFlow(t *testing.T) {
	backend, _ := newFakeS3Backend(t)
	if err := backend.verifyEncryptionKey(); err != nil {
		t.Fatalf("first verifyEncryptionKey: %v", err)
	}
	if err := backend.keyGuardCheck(); err != nil {
		t.Fatalf("keyGuardCheck: %v", err)
	}
	if status := backend.EncryptionKeyStatus(); status.State != "auto_accepted" {
		t.Fatalf("status = %+v", status)
	}
}

func TestTierA_S3ReplayBackfill(t *testing.T) {
	backend, fake := newFakeS3Backend(t)
	archive := filepath.Join(backend.config.CacheDir, "archives", "a.pack")
	if err := os.MkdirAll(filepath.Dir(archive), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, []byte("payload"), 0644); err != nil {
		t.Fatal(err)
	}
	backend.walPending[archive] = struct{}{}
	backend.replayUploadWAL(context.Background())
	fake.mu.Lock()
	_, ok := fake.objects["a.pack"]
	fake.mu.Unlock()
	if !ok {
		t.Fatal("replayed archive was not uploaded")
	}

	// Backfill uploads a sidecar for a matching cloud archive.
	sha, err := fileSHA256(archive)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive+archiveIndexSuffix, []byte(`["h"]`), 0644); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.objects["a.pack"] = fakeS3Object{data: []byte("payload"), metadata: map[string]string{"sha256": sha}}
	delete(fake.objects, "a.pack.idx")
	fake.mu.Unlock()
	backend.mu.Lock()
	backend.archivePaths[archive] = true
	backend.mu.Unlock()
	backend.backfillCloudArchiveIndexes(context.Background())
	fake.mu.Lock()
	_, idxOK := fake.objects["a.pack.idx"]
	fake.mu.Unlock()
	if !idxOK {
		t.Fatal("backfill did not upload the sidecar")
	}
}

