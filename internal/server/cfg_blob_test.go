package server

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"testing"
	"time"

	"github.com/radryc/cfg"
	"github.com/radryc/kvs/pkg/kvsapi"
	pb "github.com/radryc/monofs/api/proto"
)

func TestCfgPathHelpers(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"/cfg/my-app":  "my-app",
		"/cfg/my-app/": "my-app",
		"my-app":       "my-app",
		"":             "",
		"/":            "",
		"/cfg/a/b/c":   "c",
	}
	for in, want := range tests {
		if got := cfgProductFromDisplayPath(in); got != want {
			t.Fatalf("cfgProductFromDisplayPath(%q) = %q, want %q", in, got, want)
		}
	}

	sha, rel, ok := splitSHAFromPath("deadbeef/path/to/file")
	if !ok || sha != "deadbeef" || rel != "path/to/file" {
		t.Fatalf("splitSHAFromPath = %q, %q, %v", sha, rel, ok)
	}
	if _, _, ok := splitSHAFromPath("nopath"); ok {
		t.Fatal("splitSHAFromPath accepted a path without a separator")
	}
	if _, rel, ok := splitSHAFromPath("sha/"); !ok || rel != "" {
		t.Fatalf("splitSHAFromPath trailing slash = %q, %v", rel, ok)
	}

	if mode := cfgMode(true); mode&uint32(0o40000) == 0 {
		t.Fatalf("cfgMode(dir) = %o", mode)
	}
	if mode := cfgMode(false); mode&uint32(0o100000) == 0 {
		t.Fatalf("cfgMode(file) = %o", mode)
	}
}

func TestNormalizeStorageBackend(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"":      "",
		" cfg ": storageBackendCfg,
		"CFG":   storageBackendCfg,
		"local": "local",
		"git":   "git",
	}
	for in, want := range tests {
		if got := normalizeStorageBackend(in); got != want {
			t.Fatalf("normalizeStorageBackend(%q) = %q, want %q", in, got, want)
		}
	}
	if !(repoInfo{StorageBackend: "cfg"}).usesCfgBackend() {
		t.Fatal("usesCfgBackend false for cfg")
	}
	if (repoInfo{StorageBackend: "local"}).usesCfgBackend() {
		t.Fatal("usesCfgBackend true for local")
	}
}

func TestBlobNegativeCache(t *testing.T) {

	s := &Server{}
	if got := s.blobNegativeTTL(); got != defaultBlobNegativeTTL {
		t.Fatalf("default TTL = %v", got)
	}
	t.Setenv("MONOFS_BLOB_NEGATIVE_TTL", "2s")
	if got := s.blobNegativeTTL(); got != 2*time.Second {
		t.Fatalf("env TTL = %v", got)
	}
	t.Setenv("MONOFS_BLOB_NEGATIVE_TTL", "bad")
	if got := s.blobNegativeTTL(); got != defaultBlobNegativeTTL {
		t.Fatalf("bad env TTL = %v", got)
	}
	t.Setenv("MONOFS_BLOB_NEGATIVE_TTL", "-1s")
	if got := s.blobNegativeTTL(); got != defaultBlobNegativeTTL {
		t.Fatalf("negative env TTL = %v", got)
	}

	if s.blobIsNegative("") {
		t.Fatal("empty hash is negative")
	}
	s.markBlobNegative("")
	if len(s.blobNeg) != 0 {
		t.Fatal("empty hash was cached")
	}
	s.markBlobNegative("abc")
	if !s.blobIsNegative("abc") {
		t.Fatal("marked hash is not negative")
	}
	s.blobNegMu.Lock()
	s.blobNeg["abc"] = time.Now().Add(-time.Second)
	s.blobNegMu.Unlock()
	if s.blobIsNegative("abc") {
		t.Fatal("expired hash is still negative")
	}
	s.blobNegMu.Lock()
	_, ok := s.blobNeg["abc"]
	s.blobNegMu.Unlock()
	if ok {
		t.Fatal("expired hash was not deleted")
	}
}

func TestIsBlobNotFoundError(t *testing.T) {
	t.Parallel()

	cases := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("blob not found"), true},
		{errors.New("object not found in blob store"), true},
		{errors.New("no such object"), true},
		{errors.New("NoSuchKey"), true},
		{errors.New("timeout"), false},
		{errors.New("permission denied"), false},
	}
	for _, tt := range cases {
		if got := isBlobNotFoundError(tt.err); got != tt.want {
			t.Fatalf("isBlobNotFoundError(%v) = %v", tt.err, got)
		}
	}
}

type fakeCfgStore struct {
	pushed  map[string]map[string][]byte
	current []string
	pushErr error
	setErr  error
	dir     bool
	statErr error
	listErr error
}

func (f *fakeCfgStore) ReadFile(context.Context, string) ([]byte, error) {
	return nil, fs.ErrNotExist
}

func (f *fakeCfgStore) ListDir(context.Context, string) ([]kvsapi.DirEntry, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	if f.dir {
		return []kvsapi.DirEntry{{Name: "file", Size: 1}}, nil
	}
	return nil, fs.ErrNotExist
}

func (f *fakeCfgStore) Stat(context.Context, string) (kvsapi.FileInfo, error) {
	if f.statErr != nil {
		return kvsapi.FileInfo{}, f.statErr
	}
	return kvsapi.FileInfo{Size: 12, ModTime: time.Now()}, nil
}

func (f *fakeCfgStore) Watch(context.Context, []string) (<-chan kvsapi.ChangeEvent, error) {
	return make(chan kvsapi.ChangeEvent), nil
}

func (f *fakeCfgStore) PushVersion(_ context.Context, product, sha string, files map[string][]byte) error {
	if f.pushErr != nil {
		return f.pushErr
	}
	if f.pushed == nil {
		f.pushed = map[string]map[string][]byte{}
	}
	f.pushed[product+"/"+sha] = files
	return nil
}

func (f *fakeCfgStore) SetCurrent(_ context.Context, _ string, sha string) error {
	f.current = append(f.current, sha)
	return f.setErr
}

func (f *fakeCfgStore) GetCurrent(context.Context, string) (string, error) {
	return "", nil
}

func (f *fakeCfgStore) ListProductVersions(context.Context, string) ([]cfg.VersionRecord, error) {
	return nil, nil
}

func (f *fakeCfgStore) Compact(context.Context, string) error { return nil }

func TestIngestCfgFiles(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	server := &Server{}
	if _, _, err := server.ingestCfgFiles(ctx, "/cfg/app", nil); err == nil {
		t.Fatal("ingest without a cfg store succeeded")
	}

	store := &fakeCfgStore{}
	server.SetCfgStore(store)
	server.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, _, err := server.ingestCfgFiles(ctx, "", nil); err == nil {
		t.Fatal("ingest without a product succeeded")
	}

	files := []*pb.FileMetadata{
		{Path: "sha1/a.conf", InlineContent: []byte("a")},
		{Path: "sha1/nested/b.conf", InlineContent: []byte("b"), BackendMetadata: map[string]string{"cfg_set_current": "true"}},
		{Path: "sha2/c.conf", InlineContent: []byte("c")},
		{Path: "no-slash", InlineContent: []byte("x")},
		{Path: "sha3/", InlineContent: []byte("x")},
		{Path: "sha4/dir", BackendMetadata: map[string]string{"dir_hint": "true"}},
		{Path: "sha4/filetype", BackendMetadata: map[string]string{"file_type": "1"}},
		nil,
	}
	ingested, failed, err := server.ingestCfgFiles(ctx, "/cfg/app", files)
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if ingested != 3 || failed != 0 {
		t.Fatalf("ingested/failed = %d/%d", ingested, failed)
	}
	if len(store.pushed) != 2 {
		t.Fatalf("pushed = %+v", store.pushed)
	}
	if len(store.pushed["app/sha1"]) != 2 {
		t.Fatalf("sha1 files = %+v", store.pushed["app/sha1"])
	}
	if len(store.current) != 1 || store.current[0] != "sha1" {
		t.Fatalf("current = %+v", store.current)
	}

	store.pushErr = errors.New("push failed")
	if ingested, failed, err := server.ingestCfgFiles(ctx, "/cfg/app", files); err == nil || failed == 0 {
		t.Fatalf("push failure = %d/%d/%v", ingested, failed, err)
	} else if ingested != 0 {
		t.Fatalf("ingested after failure = %d", ingested)
	}
}
