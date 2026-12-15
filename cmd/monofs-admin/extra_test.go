package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/radryc/monofs/internal/transport"
)

func TestUploadLocalRepositorySendsMultipartFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "README.md"), []byte("# readme\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var gotPaths []string
	var gotFiles []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/ingest/file" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("ParseMultipartForm: %v", err)
			http.Error(w, "bad multipart", http.StatusBadRequest)
			return
		}
		defer r.MultipartForm.RemoveAll()
		gotPaths = append([]string{}, r.MultipartForm.Value["paths"]...)
		for _, headers := range r.MultipartForm.File {
			for _, h := range headers {
				gotFiles = append(gotFiles, h.Filename)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"success":true,"file_count":2}`))
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	if err := uploadLocalRepository(transport.Config{}, addr, dir, "demo", ""); err != nil {
		t.Fatalf("uploadLocalRepository: %v", err)
	}
	if len(gotPaths) != 2 || len(gotFiles) != 2 {
		t.Fatalf("paths=%v files=%v, want 2 each", gotPaths, gotFiles)
	}
}
