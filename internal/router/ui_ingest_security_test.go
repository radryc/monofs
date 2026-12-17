package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/storage"
	"github.com/radryc/monofs/pkg/authz"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func postIngestForm(t *testing.T, r *Router, values url.Values, id *authz.Identity) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/ingest", strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if id != nil {
		req = req.WithContext(authz.ContextWithIdentity(req.Context(), *id))
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP().ServeHTTP(rec, req)
	return rec
}

func decodeIngestResponse(t *testing.T, rec *httptest.ResponseRecorder) (bool, string) {
	t.Helper()
	var resp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	return resp.Success, resp.Message
}

func TestHandleIngestFileRequiresConfiguredRootAndConfinesPaths(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "repo")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	symlink := filepath.Join(root, "escape")
	if err := os.Symlink(outside, symlink); err != nil {
		t.Fatal(err)
	}

	// No root configured: absolute host paths are disabled.
	r := newUITestRouter()
	r.config.LocalIngestRoot = ""
	rec := postIngestForm(t, r, url.Values{
		"source": {"/etc"}, "ingestion_type": {"file"}, "source_id": {"probe"},
	}, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("no-root /etc status = %d body=%s, want 400", rec.Code, rec.Body.String())
	}
	if success, _ := decodeIngestResponse(t, rec); success {
		t.Fatal("no-root path ingest reported success")
	}

	// Outside the configured root.
	r = newUITestRouter()
	r.config.LocalIngestRoot = root
	rec = postIngestForm(t, r, url.Values{
		"source": {outside}, "ingestion_type": {"file"}, "source_id": {"outside"},
	}, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("outside root status = %d body=%s, want 400", rec.Code, rec.Body.String())
	}

	// Symlink escape under an otherwise valid root.
	rec = postIngestForm(t, r, url.Values{
		"source": {symlink}, "ingestion_type": {"file"}, "source_id": {"escape"},
	}, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("symlink escape status = %d body=%s, want 400", rec.Code, rec.Body.String())
	}

	// Sensitive paths remain denied even if root is "/".
	rSensitive := newUITestRouter()
	rSensitive.config.LocalIngestRoot = "/"
	rec = postIngestForm(t, rSensitive, url.Values{
		"source": {"/etc"}, "ingestion_type": {"file"}, "source_id": {"etc"},
	}, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("sensitive /etc status = %d body=%s, want 400", rec.Code, rec.Body.String())
	}

	// Valid path inside root is accepted.
	rValid := newUITestRouter()
	rValid.config.LocalIngestRoot = root
	rec = postIngestForm(t, rValid, url.Values{
		"source": {inside}, "ingestion_type": {"file"}, "source_id": {"good"},
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("inside root status = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	if success, _ := decodeIngestResponse(t, rec); !success {
		t.Fatal("valid inside-root path did not report success")
	}
}

func TestHandleIngestFilePathRequiresAdmin(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "repo")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	r := newAuthzTestRouter(t, false)
	r.config.LocalIngestRoot = root

	reader := authz.Identity{Subject: "reader@example.com"}
	rec := postIngestForm(t, r, url.Values{
		"source": {sub}, "ingestion_type": {"file"}, "source_id": {"team-a"},
	}, &reader)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin path ingest status = %d body=%s, want 403", rec.Code, rec.Body.String())
	}

	admin := authz.Identity{Subject: "admin@example.com"}
	rec = postIngestForm(t, r, url.Values{
		"source": {sub}, "ingestion_type": {"file"}, "source_id": {"team-a"},
	}, &admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin path ingest status = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
}

func TestHandleIngestGitRejectsInternalSources(t *testing.T) {
	r := newUITestRouter()
	targets := []string{
		"http://guardiand.strata.svc.cluster.local:8090/health",
		"http://prometheus.strata.svc:9090/-/healthy",
		"http://127.0.0.1:8080/health",
		"http://169.254.169.254/latest/meta-data",
		"https://kubernetes.default.svc.cluster.local/api",
		"file:///etc",
	}
	for _, target := range targets {
		rec := postIngestForm(t, r, url.Values{
			"source": {target}, "ingestion_type": {"git"}, "fetch_type": {"git"}, "source_id": {"probe"},
		}, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("target %q status = %d body=%s, want 400", target, rec.Code, rec.Body.String())
		}
		if success, _ := decodeIngestResponse(t, rec); success {
			t.Fatalf("target %q reported success", target)
		}
	}
}

func TestValidateGitIngestSourceAllowlistOverride(t *testing.T) {
	r := newUITestRouter()
	target := "http://127.0.0.1:8080/health"
	if _, _, err := r.validateGitIngestSource(context.Background(), target); err == nil {
		t.Fatal("loopback git source accepted without allowlist")
	}
	t.Setenv("MONOFS_GIT_SOURCE_ALLOWLIST", "127.0.0.1")
	if _, _, err := r.validateGitIngestSource(context.Background(), target); err != nil {
		t.Fatalf("allowlisted loopback git source rejected: %v", err)
	}
}

func TestHandleIngestFileUploadStillWorksWithoutLocalRoot(t *testing.T) {
	r := newUITestRouter()
	r.config.LocalIngestRoot = ""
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
	if rec.Code != http.StatusOK {
		t.Fatalf("upload status = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
}

func TestIngestRepositoryAcceptsManagedUploadWithoutLocalRoot(t *testing.T) {
	dir, err := os.MkdirTemp("", "monofs-upload-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultRouterConfig()
	cfg.LocalIngestRoot = ""
	nodes := startTierANodes(t, "node-a")
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
		storage.IngestionTypeFile: func() storage.IngestionBackend {
			return &tierAIngestBackend{
				ingestionType: storage.IngestionTypeFile,
				files:         []storage.FileMetadata{tierAFile("a.txt", "a")},
			}
		},
	})
	stream := &recordingIngestStream{mockIngestStream: mockIngestStream{ctx: context.Background()}}
	err = r.IngestRepository(&pb.IngestRequest{
		Source:        dir,
		SourceId:      "upload",
		IngestionType: pb.IngestionType_INGESTION_FILE,
		IngestionConfig: map[string]string{
			managedUploadConfigKey: "1",
		},
	}, stream)
	if err != nil {
		t.Fatalf("managed upload ingest failed: %v", err)
	}
}

func TestIngestRepositoryRejectsHostFilePaths(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultRouterConfig()
	cfg.LocalIngestRoot = root
	nodes := startTierANodes(t, "node-a")
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	installTierAIngestRegistry(t, map[storage.IngestionType]func() storage.IngestionBackend{
		storage.IngestionTypeFile: func() storage.IngestionBackend {
			return &tierAIngestBackend{ingestionType: storage.IngestionTypeFile}
		},
	})
	stream := &recordingIngestStream{mockIngestStream: mockIngestStream{ctx: context.Background()}}
	if err := r.IngestRepository(&pb.IngestRequest{
		Source:        "/etc",
		SourceId:      "etc",
		IngestionType: pb.IngestionType_INGESTION_FILE,
	}, stream); err == nil {
		t.Fatal("IngestRepository accepted /etc")
	}

	// A non-admin identity cannot ingest a valid path even inside the root.
	inside := filepath.Join(root, "repo")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	r.accessPolicy = newTestAccessPolicy(t, false)
	readerCtx := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "reader@example.com"})
	err := r.IngestRepository(&pb.IngestRequest{
		Source:        inside,
		SourceId:      "team-a",
		IngestionType: pb.IngestionType_INGESTION_FILE,
	}, &recordingIngestStream{mockIngestStream: mockIngestStream{ctx: readerCtx}})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("non-admin path ingest error = %v, want PermissionDenied", err)
	}
}

func TestSanitizeIngestBackendErrorHidesInternalDetails(t *testing.T) {
	raw := errors.New(`validation failed: failed to list remote refs: unexpected requesting "http://guardiand.strata.svc.cluster.local:8090/health/info/refs" status code: 404: secret-body`)
	got := sanitizeIngestBackendError(raw, storage.IngestionTypeGit)
	if strings.Contains(got, "guardiand") || strings.Contains(got, "secret-body") || strings.Contains(got, "404") {
		t.Fatalf("sanitized error leaked details: %q", got)
	}
}

// Ensure logging router created in tests does not panic with nil nodes maps.
func TestSourceGuardRouterSmoke(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), slog.New(slog.DiscardHandler))
	defer r.Close()
	if _, _, err := r.validateGitIngestSource(context.Background(), "http://127.0.0.1/x"); err == nil {
		t.Fatal("expected loopback rejection")
	}
}
