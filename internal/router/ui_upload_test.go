package router

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCleanUploadRelPath(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
		ok   bool
	}{
		{name: "nested file", in: "myrepo/src/main.go", want: "myrepo/src/main.go", ok: true},
		{name: "backslashes", in: `myrepo\src\main.go`, want: "myrepo/src/main.go", ok: true},
		{name: "leading slash", in: "/etc/passwd", want: "etc/passwd", ok: true},
		{name: "parent traversal", in: "../secret", ok: false},
		{name: "nested traversal", in: "a/../../b", ok: false},
		{name: "empty", in: "", ok: false},
		{name: "dot", in: ".", ok: false},
		{name: "nul byte", in: "a\x00b", ok: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := cleanUploadRelPath(tt.in)
			if ok != tt.ok {
				t.Fatalf("cleanUploadRelPath(%q) ok = %v, want %v", tt.in, ok, tt.ok)
			}
			if ok && got != tt.want {
				t.Fatalf("cleanUploadRelPath(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestCommonUploadRoot(t *testing.T) {
	entries := []uploadEntry{
		{path: "myrepo/src/main.go"},
		{path: "myrepo/README.md"},
	}
	if got := commonUploadRoot(entries); got != "myrepo" {
		t.Fatalf("commonUploadRoot = %q, want myrepo", got)
	}

	entries = []uploadEntry{
		{path: "one/a.txt"},
		{path: "two/b.txt"},
	}
	if got := commonUploadRoot(entries); got != "" {
		t.Fatalf("commonUploadRoot = %q, want empty", got)
	}

	// A single root-level file must not be mistaken for a shared directory.
	entries = []uploadEntry{{path: "hello.txt"}}
	if got := commonUploadRoot(entries); got != "" {
		t.Fatalf("commonUploadRoot(%q) = %q, want empty", "hello.txt", got)
	}

	entries = []uploadEntry{{path: "myrepo/README.md"}}
	if got := commonUploadRoot(entries); got != "myrepo" {
		t.Fatalf("commonUploadRoot(myrepo/README.md) = %q, want myrepo", got)
	}
}

func TestHandleIngestFileUploadRejectsDisabledLocalIngest(t *testing.T) {
	r := newUITestRouter()
	r.config.AllowLocalIngest = false

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("files", "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, "hello"); err != nil {
		t.Fatal(err)
	}
	if err := mw.WriteField("paths", "repo/a.txt"); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/ingest/file", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	r.ServeHTTP().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d (body %s)", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	var resp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Success {
		t.Fatal("disabled local ingest reported success")
	}
}

func TestHandleIngestFileRejectsMissingLocalPath(t *testing.T) {
	r := newUITestRouter()
	r.config.AllowLocalIngest = true
	req := httptest.NewRequest(http.MethodPost, "/api/ingest",
		bytes.NewBufferString("source=/definitely/not/here&ingestion_type=file"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	r.ServeHTTP().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d (body %s)", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestCollectUploadEntriesPairsPaths(t *testing.T) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, name := range []string{"a.txt", "b.txt"} {
		part, err := mw.CreateFormFile("files", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(part, name); err != nil {
			t.Fatal(err)
		}
		if err := mw.WriteField("paths", "repo/"+name); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/ingest/file", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if err := req.ParseMultipartForm(1 << 20); err != nil {
		t.Fatal(err)
	}
	defer req.MultipartForm.RemoveAll()

	entries := collectUploadEntries(req)
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	if entries[0].path != "repo/a.txt" || entries[1].path != "repo/b.txt" {
		t.Fatalf("paths = %q, %q", entries[0].path, entries[1].path)
	}
}
