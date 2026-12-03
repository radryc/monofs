package pipeline

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }
func (errReader) Close() error             { return nil }

func newWebhookTestHandler(t *testing.T, cfg WebhookConfig) (*WebhookHandler, *Orchestrator) {
	t.Helper()
	orch := testOrchestrator()
	h := NewWebhookHandler(orch, cfg, "/nonexistent/meta.yaml")
	h.SetMetaLoader(func() ([]byte, error) {
		return []byte("packages:\n  app:\n    path: app\n    build: //app:app\n"), nil
	})
	h.RegisterPipeline(orch.configs["test-pipeline"])
	return h, orch
}

func postWebhook(t *testing.T, h *WebhookHandler, headers map[string]string, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewBufferString(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestTierA_WebhookGitHubPush(t *testing.T) {
	h, _ := newWebhookTestHandler(t, WebhookConfig{})
	body := `{"ref":"refs/heads/main","after":"abc123","repository":{"html_url":"https://github.com/org/repo"},"sender":{"login":"alice"},"commits":[{"id":"abc123","added":["app/x.go"],"modified":["app/x.go"]}]}`
	rec := postWebhook(t, h, map[string]string{"X-GitHub-Event": "push"}, body)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "accepted") {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
}

func TestTierA_WebhookGitHubUnsupportedAndEmpty(t *testing.T) {
	h, _ := newWebhookTestHandler(t, WebhookConfig{})

	rec := postWebhook(t, h, map[string]string{"X-GitHub-Event": "issue"}, `{}`)
	if !strings.Contains(rec.Body.String(), "not supported") {
		t.Fatalf("body = %s", rec.Body.String())
	}

	// A create event for a branch (not a tag) yields no commit.
	rec = postWebhook(t, h, map[string]string{"X-GitHub-Event": "create"},
		`{"ref_type":"branch","ref":"feature","repository":{"html_url":"https://github.com/org/repo"}}`)
	if !strings.Contains(rec.Body.String(), "no commit") {
		t.Fatalf("body = %s", rec.Body.String())
	}

	// A tag create event drives tag pipelines even without a SHA in the payload.
	rec = postWebhook(t, h, map[string]string{"X-GitHub-Event": "create"},
		`{"ref_type":"tag","ref":"v1.0.0","repository":{"html_url":"https://github.com/org/repo"}}`)
	if !strings.Contains(rec.Body.String(), "accepted") {
		t.Fatalf("tag create body = %s", rec.Body.String())
	}

	// A pull_request event includes the head SHA.
	rec = postWebhook(t, h, map[string]string{"X-GitHub-Event": "pull_request"},
		`{"action":"opened","number":3,"pull_request":{"head":{"sha":"deadbeef","ref":"feature"},"base":{"ref":"main"}},"repository":{"html_url":"https://github.com/org/repo"}}`)
	if !strings.Contains(rec.Body.String(), "accepted") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestTierA_WebhookGitHubSignature(t *testing.T) {
	secret := "s3cret"
	h, _ := newWebhookTestHandler(t, WebhookConfig{GitHubSecret: secret})
	body := `{"ref":"refs/heads/main","after":"abc123","repository":{"html_url":"https://github.com/org/repo"},"commits":[]}`

	rec := postWebhook(t, h, map[string]string{"X-GitHub-Event": "push", "X-Hub-Signature-256": "nope"}, body)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature status = %d", rec.Code)
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	rec = postWebhook(t, h, map[string]string{"X-GitHub-Event": "push", "X-Hub-Signature-256": sig}, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("good signature status = %d body=%s", rec.Code, rec.Body.String())
	}

	if h.verifyGitHubSignature("sha256=zz", []byte(body)) {
		t.Fatal("invalid hex signature should fail")
	}
	if h.verifyGitHubSignature("sha1=abc", []byte(body)) {
		t.Fatal("wrong algorithm prefix should fail")
	}
}

func TestTierA_WebhookGitLab(t *testing.T) {
	h, _ := newWebhookTestHandler(t, WebhookConfig{})

	// Push Hook.
	rec := postWebhook(t, h, map[string]string{"X-Gitlab-Event": "Push Hook"},
		`{"ref":"refs/heads/main","checkout_sha":"abc","user_username":"bob","project":{"web_url":"https://gitlab.com/g/r"},"commits":[{"added":["app/a.go"]}]}`)
	if !strings.Contains(rec.Body.String(), "accepted") {
		t.Fatalf("push body = %s", rec.Body.String())
	}

	// Merge Request Hook.
	rec = postWebhook(t, h, map[string]string{"X-Gitlab-Event": "Merge Request Hook"},
		`{"object_attributes":{"iid":4,"action":"open","last_commit":{"id":"def"},"source_branch":"feature"},"project":{"web_url":"https://gitlab.com/g/r"}}`)
	if !strings.Contains(rec.Body.String(), "accepted") {
		t.Fatalf("mr body = %s", rec.Body.String())
	}

	// Tag Push Hook dispatches tag pipelines.
	rec = postWebhook(t, h, map[string]string{"X-Gitlab-Event": "Tag Push Hook"},
		`{"ref":"refs/tags/v1","checkout_sha":"abc","user_username":"bob","project":{"web_url":"https://gitlab.com/g/r"}}`)
	if !strings.Contains(rec.Body.String(), "accepted") {
		t.Fatalf("tag body = %s", rec.Body.String())
	}

	// Unsupported event type.
	rec = postWebhook(t, h, map[string]string{"X-Gitlab-Event": "Note Hook"}, `{}`)
	if !strings.Contains(rec.Body.String(), "not supported") {
		t.Fatalf("unsupported body = %s", rec.Body.String())
	}

	// Unknown source.
	rec = postWebhook(t, h, nil, `{}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown source status = %d", rec.Code)
	}
}

func TestTierA_WebhookGitLabSecret(t *testing.T) {
	h, _ := newWebhookTestHandler(t, WebhookConfig{GitLabSecret: "tok"})
	body := `{"ref":"refs/heads/main","checkout_sha":"abc","project":{"web_url":"https://gitlab.com/g/r"}}`
	rec := postWebhook(t, h, map[string]string{"X-Gitlab-Event": "Push Hook", "X-Gitlab-Token": "wrong"}, body)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad token status = %d", rec.Code)
	}
	rec = postWebhook(t, h, map[string]string{"X-Gitlab-Event": "Push Hook", "X-Gitlab-Token": "tok"}, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("good token status = %d", rec.Code)
	}

	if h.verifyGitLabSignature("") {
		t.Fatal("empty token should fail")
	}
	if !h.verifyGitLabSignature("tok") {
		t.Fatal("matching token should pass")
	}
	noSecret := &WebhookHandler{webhookCfg: WebhookConfig{}}
	if noSecret.verifyGitLabSignature("anything") {
		t.Fatal("no configured secret should never verify")
	}
}

func TestTierA_WebhookBodyReadErrors(t *testing.T) {
	h, _ := newWebhookTestHandler(t, WebhookConfig{})
	for _, header := range []string{"X-GitHub-Event", "X-Gitlab-Event"} {
		req := httptest.NewRequest(http.MethodPost, "/webhook", nil)
		req.Body = errReader{}
		req.Header.Set(header, "push")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s read error status = %d", header, rec.Code)
		}
	}
}

func TestTierA_ProcessEventBranches(t *testing.T) {
	orch := testOrchestrator()
	h := NewWebhookHandler(orch, WebhookConfig{}, "")
	h.RegisterPipeline(orch.configs["test-pipeline"])

	// A metadata loader error aborts processing.
	h.SetMetaLoader(func() ([]byte, error) { return nil, errors.New("meta down") })
	h.processEvent(WebhookEvent{EventType: TriggerPush, CommitSHA: "abc", Branch: "main", ChangedFiles: []string{"app/x.go"}})

	// A successful load starts a matching run, and the repo-changed hook
	// fires for push events with a repo URL.
	var changedRepo, changedBranch, changedSHA string
	h.SetRepoChangedHandler(func(repo, branch, sha string) {
		changedRepo, changedBranch, changedSHA = repo, branch, sha
	})
	h.SetMetaLoader(func() ([]byte, error) {
		return []byte("packages:\n  app:\n    path: app\n    build: //app:app\n"), nil
	})
	h.processEvent(WebhookEvent{EventType: TriggerPush, CommitSHA: "abc", Branch: "main", RepoURL: "https://github.com/o/r", ChangedFiles: []string{"app/x.go"}})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(orch.ListRuns("test-pipeline", 10)) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if len(orch.ListRuns("test-pipeline", 10)) == 0 {
		t.Fatal("processEvent did not start a run")
	}
	if changedRepo != "https://github.com/o/r" || changedBranch != "main" || changedSHA != "abc" {
		t.Fatalf("repo-changed hook = %q %q %q", changedRepo, changedBranch, changedSHA)
	}

	// A meta loader returning empty content falls back to the file path,
	// which is missing: processing stops without panicking.
	h.SetMetaLoader(func() ([]byte, error) { return nil, nil })
	h.metaPath = "/definitely/missing/meta.yaml"
	h.processEvent(WebhookEvent{EventType: TriggerPush, CommitSHA: "def", Branch: "main", ChangedFiles: []string{"app/x.go"}})
}

func TestTierA_ParseGitLabMergeRequestInvalid(t *testing.T) {
	h := &WebhookHandler{}
	if evt := h.parseGitLabMergeRequest([]byte("not json")); evt.CommitSHA != "" {
		t.Fatalf("invalid JSON = %+v", evt)
	}
	if evt := h.parseGitLabMergeRequest([]byte(`{"object_attributes":{"action":"close"}}`)); evt.CommitSHA != "" {
		t.Fatalf("unsupported action = %+v", evt)
	}
	if evt := h.parseGitLabTagPush([]byte("not json")); evt.Tag != "" {
		t.Fatalf("invalid tag JSON = %+v", evt)
	}
	if evt := h.parseGitLabPush([]byte("not json")); evt.CommitSHA != "" {
		t.Fatalf("invalid push JSON = %+v", evt)
	}
	if evt := h.parseGitHubPush([]byte("not json")); evt.CommitSHA != "" {
		t.Fatalf("invalid GitHub push JSON = %+v", evt)
	}
	if evt := h.parseGitHubPullRequest([]byte(`{"action":"closed"}`)); evt.CommitSHA != "" {
		t.Fatalf("unsupported PR action = %+v", evt)
	}
	if evt := h.parseGitHubCreate([]byte("not json")); evt.Tag != "" {
		t.Fatalf("invalid create JSON = %+v", evt)
	}

	if got := dedupeStrings([]string{"a", "b", "a", ""}); len(got) != 3 {
		t.Fatalf("dedupeStrings = %v", got)
	}
}

func TestTierA_WebhookGETRejected(t *testing.T) {
	h, _ := newWebhookTestHandler(t, WebhookConfig{})
	req := httptest.NewRequest(http.MethodGet, "/webhook", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d", rec.Code)
	}
}

var _ = io.Discard
