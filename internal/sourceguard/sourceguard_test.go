package sourceguard

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateGitSourceURLRejectsInternalTargets(t *testing.T) {
	ctx := context.Background()
	cases := []string{
		"http://127.0.0.1:8080/health",
		"http://localhost:8080/health",
		"http://127.1:8080/health",
		"http://[::1]:8080/health",
		"http://[::ffff:127.0.0.1]/health",
		"http://10.0.0.5/repo.git",
		"http://172.16.1.2/repo.git",
		"http://192.168.1.10/repo.git",
		"http://169.254.169.254/latest/meta-data",
		"http://0.0.0.0/repo.git",
		"http://100.64.0.1/repo.git",
		"http://guardiand.strata.svc.cluster.local:8090/health",
		"http://prometheus.strata.svc:9090/-/healthy",
		"https://kubernetes.default.svc.cluster.local/api",
		"http://metadata.google.internal/computeMetadata/v1",
		"git@127.0.0.1:repo.git",
		"file:///etc/passwd",
		"ftp://example.com/repo.git",
	}
	for _, raw := range cases {
		if err := ValidateGitSourceURL(ctx, raw, nil); err == nil {
			t.Errorf("ValidateGitSourceURL(%q) = nil, want error", raw)
		}
	}
}

func TestValidateGitSourceURLAllowsPublicAndAllowlistedTargets(t *testing.T) {
	ctx := context.Background()
	if err := ValidateGitSourceURL(ctx, "https://8.8.8.8/repo.git", nil); err != nil {
		t.Fatalf("public IP rejected: %v", err)
	}
	if err := ValidateGitSourceURL(ctx, "http://127.0.0.1:8080/repo", nil); err == nil {
		t.Fatal("loopback accepted without allowlist")
	}
	if err := ValidateGitSourceURL(ctx, "http://127.0.0.1:8080/repo", []string{"127.0.0.1"}); err != nil {
		t.Fatalf("allowlisted loopback rejected: %v", err)
	}
	if err := ValidateGitSourceURL(ctx, "http://10.2.3.4/repo", []string{"10.0.0.0/8"}); err != nil {
		t.Fatalf("allowlisted CIDR rejected: %v", err)
	}
	if err := ValidateGitSourceURL(ctx, "http://git.internal:8080/repo", []string{"git.internal:8080"}); err != nil {
		t.Fatalf("allowlisted host:port rejected: %v", err)
	}
}

func TestSafeHTTPClientEnforcesAllowlistAndRedirects(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer server.Close()

	ctx := context.Background()
	if err := ValidateGitSourceURL(ctx, server.URL, nil); err == nil {
		t.Fatal("httptest loopback URL accepted without allowlist")
	}

	client := NewSafeHTTPClient(nil)
	if _, err := client.Get(server.URL); err == nil {
		t.Fatal("safe client reached loopback without allowlist")
	}

	allowed := []string{"127.0.0.1"}
	client = NewSafeHTTPClient(allowed)
	resp, err := client.Get(server.URL)
	if err != nil {
		t.Fatalf("safe client with allowlist failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "ok" {
		t.Fatalf("body = %q, want ok", body)
	}
}

func TestSanitizeGitErrorHidesTargetAndBody(t *testing.T) {
	raw := `failed to list remote refs: http transport: repository not found: unexpected requesting "http://guardiand.strata.svc.cluster.local:8090/health/info/refs?a=b" status code: 404: secret internal body`
	got := SanitizeGitError(io.EOF)
	if strings.Contains(got, "secret internal body") || strings.Contains(got, "guardiand") {
		t.Fatalf("sanitized error leaked details: %q", got)
	}
	if got = SanitizeGitError(&stringError{raw}); strings.Contains(got, "secret internal body") || strings.Contains(got, "guardiand") || strings.Contains(got, "404") {
		t.Fatalf("sanitized error leaked details: %q", got)
	}
}

type stringError struct{ s string }

func (e *stringError) Error() string { return e.s }

func TestValidateLocalDirConfinement(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "inside")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()

	got, err := ValidateLocalDir(inside, []string{root})
	if err != nil {
		t.Fatalf("inside root rejected: %v", err)
	}
	if !strings.HasPrefix(got, root) {
		t.Fatalf("canonical path = %q, want under %q", got, root)
	}
	if _, err := ValidateLocalDir(outside, []string{root}); err == nil {
		t.Fatal("outside path accepted")
	}
	if _, err := ValidateLocalDir(inside, nil); err == nil {
		t.Fatal("path accepted with no configured root")
	}
	if _, err := ValidateLocalDir("/etc", []string{"/"}); err == nil {
		t.Fatal("sensitive /etc accepted even with root /")
	}
	if _, err := ValidateLocalDir(filepath.Join(root, "missing"), []string{root}); err == nil {
		t.Fatal("missing path accepted")
	}
	file := filepath.Join(root, "file.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateLocalDir(file, []string{root}); err == nil {
		t.Fatal("regular file accepted as directory")
	}
	link := filepath.Join(root, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateLocalDir(link, []string{root}); err == nil {
		t.Fatal("symlink escape accepted")
	}
}

func TestValidateManagedUploadDir(t *testing.T) {
	dir, err := os.MkdirTemp("", "monofs-upload-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	if _, err := ValidateManagedUploadDir(dir); err != nil {
		t.Fatalf("managed upload dir rejected: %v", err)
	}
	plain := t.TempDir()
	if _, err := ValidateManagedUploadDir(plain); err == nil {
		t.Fatal("non-managed temp dir accepted")
	}
}
