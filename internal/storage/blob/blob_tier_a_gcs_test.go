package blob

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	gcStorage "cloud.google.com/go/storage"
	"google.golang.org/api/option"

	"github.com/radryc/monofs/internal/storage"
)

type gcsObject struct {
	data     []byte
	metadata map[string]string
	updated  time.Time
}

// fakeGCS implements the subset of the Cloud Storage XML/JSON APIs the blob
// backend uses: XML reads, JSON attrs/list/delete and multipart uploads.
type fakeGCS struct {
	mu      sync.Mutex
	bucket  string
	objects map[string]gcsObject
}

func newFakeGCS(t *testing.T, bucket string) (*fakeGCS, *httptest.Server) {
	t.Helper()
	f := &fakeGCS{bucket: bucket, objects: make(map[string]gcsObject)}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("STORAGE_EMULATOR_HOST", u.Host)
	return f, srv
}

func (f *fakeGCS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch {
	case strings.HasPrefix(r.URL.Path, "/upload/storage/v1/b/"):
		f.upload(w, r)
	case strings.HasPrefix(r.URL.Path, "/storage/v1/b/"):
		f.jsonAPI(w, r)
	case strings.HasPrefix(r.URL.Path, "/"+f.bucket+"/"):
		key := strings.TrimPrefix(r.URL.Path, "/"+f.bucket+"/")
		obj, ok := f.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<Error><Code>NoSuchKey</Code><Message>missing</Message></Error>`))
			return
		}
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(obj.data)))
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = w.Write(obj.data)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeGCS) jsonAPI(w http.ResponseWriter, r *http.Request) {
	prefix := "/storage/v1/b/" + f.bucket + "/o"
	if r.URL.Path == prefix {
		q := r.URL.Query()
		want := q.Get("prefix")
		items := []map[string]any{}
		for key, obj := range f.objects {
			if !strings.HasPrefix(key, want) {
				continue
			}
			items = append(items, gcsJSON(key, obj))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"kind": "storage#objects", "items": items})
		return
	}
	key, err := url.PathUnescape(strings.TrimPrefix(r.URL.Path, prefix+"/"))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	obj, ok := f.objects[key]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":404,"message":"Not Found"}}`))
		return
	}
	switch r.Method {
	case http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	case http.MethodGet:
		_ = json.NewEncoder(w).Encode(gcsJSON(key, obj))
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func gcsJSON(key string, obj gcsObject) map[string]any {
	return map[string]any{
		"name":     key,
		"size":     fmt.Sprintf("%d", len(obj.data)),
		"updated":  obj.updated.Format(time.RFC3339Nano),
		"metadata": obj.metadata,
	}
}

func (f *fakeGCS) upload(w http.ResponseWriter, r *http.Request) {
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var name string
	var data []byte
	if strings.HasPrefix(mediaType, "multipart/") {
		reader := multipart.NewReader(r.Body, params["boundary"])
		part, err := reader.NextPart()
		if err == nil {
			var meta map[string]any
			_ = json.NewDecoder(part).Decode(&meta)
			if n, ok := meta["name"].(string); ok {
				name = n
			}
			if part, err = reader.NextPart(); err == nil {
				data, _ = io.ReadAll(part)
			}
		}
	} else {
		name = r.URL.Query().Get("name")
		data, _ = io.ReadAll(r.Body)
	}
	if name == "" {
		name = r.URL.Query().Get("name")
	}
	if name == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.objects[name] = gcsObject{data: data, updated: time.Now().UTC()}
	_ = json.NewEncoder(w).Encode(gcsJSON(name, f.objects[name]))
}

func newFakeGCSBackend(t *testing.T) (*BlobBackend, *fakeGCS) {
	t.Helper()
	fake, _ := newFakeGCS(t, "gcs-bucket")
	client, err := gcStorage.NewClient(context.Background(), option.WithoutAuthentication())
	if err != nil {
		t.Fatalf("gcs client: %v", err)
	}
	backend := newTestBlobBackend(t)
	backend.gcsClient = client
	backend.config.StorageType = storage.StorageTypeGCS
	backend.config.Cloud.GCSBucket = "gcs-bucket"
	backend.openCloudReader = backend.openGCSReader
	backend.uploadArchiveFunc = backend.uploadArchiveToGCS
	backend.headCloudObject = backend.headGCSObject
	backend.listCloudObjects = backend.listGCSObjectsPrefix
	return backend, fake
}

func TestTierA_GCSReadHeadListDelete(t *testing.T) {
	backend, fake := newFakeGCSBackend(t)
	ctx := context.Background()
	fake.mu.Lock()
	fake.objects["sid/a.pack"] = gcsObject{data: []byte("gcs-body"), metadata: map[string]string{"sha256": "abc"}, updated: time.Now()}
	fake.objects["sid/a.pack.idx"] = gcsObject{data: []byte(`[]`), updated: time.Now()}
	fake.objects["other/b.pack"] = gcsObject{data: []byte("b"), updated: time.Now()}
	fake.mu.Unlock()

	rc, err := backend.openGCSReader("sid/a.pack")
	if err != nil {
		t.Fatalf("openGCSReader: %v", err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	if string(data) != "gcs-body" {
		t.Fatalf("reader = %q", data)
	}
	if _, err := backend.openGCSReader("missing"); err == nil {
		t.Fatal("missing GCS object should fail")
	}

	info, ok := backend.headGCSObject("sid/a.pack")
	if !ok || info.Size != int64(len("gcs-body")) || info.SHA256 != "abc" {
		t.Fatalf("headGCSObject = %+v, %v", info, ok)
	}
	if _, ok := backend.headGCSObject("missing"); ok {
		t.Fatal("head of a missing object should fail")
	}

	objects, err := backend.listGCSObjects(ctx)
	if err != nil || len(objects) != 3 {
		t.Fatalf("listGCSObjects = %d, %v", len(objects), err)
	}
	prefixed, err := backend.listGCSObjectsPrefix(ctx, "sid/", 10)
	if err != nil || len(prefixed) != 2 {
		t.Fatalf("listGCSObjectsPrefix = %d, %v", len(prefixed), err)
	}
	if limited, err := backend.listGCSObjectsPrefix(ctx, "sid/", 1); err != nil || len(limited) != 1 {
		t.Fatalf("limited = %d, %v", len(limited), err)
	}
	if got, err := backend.listGCSObjectsPrefix(ctx, "sid/", 0); err != nil || len(got) != 2 {
		t.Fatalf("default max = %d, %v", len(got), err)
	}
	backend.config.Cloud.GCSPrefix = "base"
	if got, err := backend.listGCSObjectsPrefix(ctx, "sid/", 10); err != nil || len(got) != 0 {
		t.Fatalf("prefixed = %d, %v", len(got), err)
	}
	backend.config.Cloud.GCSPrefix = ""

	archives, err := backend.ListStorageObjects(ctx)
	if err != nil || len(archives) != 2 {
		t.Fatalf("ListStorageObjects = %d, %v", len(archives), err)
	}

	// Delete removes both the pack and its sidecar.
	archive := filepath.Join(backend.config.CacheDir, "archives", "sid", "a.pack")
	if err := backend.deleteCloudArchive(ctx, archive); err != nil {
		t.Fatalf("deleteCloudArchive: %v", err)
	}
	fake.mu.Lock()
	_, packOK := fake.objects["sid/a.pack"]
	_, idxOK := fake.objects["sid/a.pack.idx"]
	fake.mu.Unlock()
	if packOK || idxOK {
		t.Fatal("GCS delete left objects behind")
	}
}

func TestTierA_GCSUploads(t *testing.T) {
	backend, fake := newFakeGCSBackend(t)
	ctx := context.Background()
	archive := filepath.Join(backend.config.CacheDir, "archives", "sid", "chunk.pack")
	if err := os.MkdirAll(filepath.Dir(archive), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, []byte("gcs-upload"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive+archiveIndexSuffix, []byte(`["h"]`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := backend.uploadArchiveToGCS(ctx, archive); err != nil {
		t.Fatalf("uploadArchiveToGCS: %v", err)
	}
	fake.mu.Lock()
	obj, ok := fake.objects["sid/chunk.pack"]
	_, idxOK := fake.objects["sid/chunk.pack.idx"]
	fake.mu.Unlock()
	if !ok || !idxOK || string(obj.data) != "gcs-upload" {
		t.Fatalf("GCS upload = %+v, sidecar=%v", obj, idxOK)
	}

	// A missing source file fails.
	if err := backend.uploadArchiveToGCS(ctx, filepath.Join(t.TempDir(), "nope.pack")); err == nil {
		t.Fatal("missing upload source should fail")
	}
	// A missing sidecar is tolerated.
	only := filepath.Join(backend.config.CacheDir, "archives", "sid", "only.pack")
	if err := os.WriteFile(only, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := backend.uploadArchiveToGCS(ctx, only); err != nil {
		t.Fatalf("upload without sidecar: %v", err)
	}

	// The key fingerprint is written through the GCS client.
	if err := backend.writeCloudAcceptedKeyFingerprint("gcs-fingerprint"); err != nil {
		t.Fatalf("writeCloudAcceptedKeyFingerprint: %v", err)
	}
	if got := backend.bucketName(); got != "gcs-bucket" {
		t.Fatalf("bucketName = %q", got)
	}
}

func TestTierA_GCSCloudFallbacks(t *testing.T) {
	backend, fake := newFakeGCSBackend(t)
	fake.mu.Lock()
	fake.objects["a.pack"] = gcsObject{data: []byte("downloaded"), updated: time.Now()}
	fake.mu.Unlock()
	archive := filepath.Join(backend.config.CacheDir, "archives", "a.pack")
	if err := backend.downloadFromCloud(archive); err != nil {
		t.Fatalf("downloadFromCloud: %v", err)
	}
	data, err := os.ReadFile(archive)
	if err != nil || string(data) != "downloaded" {
		t.Fatalf("downloaded = %q, %v", data, err)
	}

	// The key guard persists its fingerprint through GCS.
	if err := backend.verifyEncryptionKey(); err != nil {
		t.Fatalf("verifyEncryptionKey: %v", err)
	}
	fake.mu.Lock()
	_, ok := fake.objects[acceptedKeyFingerprintPath]
	fake.mu.Unlock()
	if !ok {
		t.Fatal("GCS key fingerprint object missing")
	}
	fp, location, err := backend.readAcceptedKeyFingerprint()
	if err != nil || fp == "" || !strings.HasPrefix(location, "gcs://gcs-bucket/") {
		t.Fatalf("readAcceptedKeyFingerprint = %q, %q, %v", fp, location, err)
	}
}

func TestTierA_InitializeGCSAgainstFake(t *testing.T) {
	_, _ = newFakeGCS(t, "init-gcs")
	backend := NewBlobBackend()
	key := make([]byte, 32)
	if err := backend.Initialize(context.Background(), storage.BackendConfig{
		CacheDir:      t.TempDir(),
		EncryptionKey: key,
		StorageType:   storage.StorageTypeGCS,
		Cloud:         storage.CloudStorageConfig{GCSBucket: "init-gcs"},
	}); err != nil {
		t.Fatalf("Initialize GCS: %v", err)
	}
	defer backend.Close()
	if backend.gcsClient == nil || backend.openCloudReader == nil || backend.headCloudObject == nil {
		t.Fatalf("GCS initialization incomplete: %+v", backend)
	}
}
