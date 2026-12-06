package pipeline

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
)

type WebhookConfig struct {
	GitHubSecret string
	GitLabSecret string
}

type WebhookHandler struct {
	mu           sync.RWMutex
	orchestrator *Orchestrator
	configs      map[string]*PipelineConfig
	webhookCfg   WebhookConfig
	metaPath     string
	// metaLoader, when set, resolves package metadata content from a
	// source other than the local filesystem (e.g. a KVS read). It is
	// preferred over metaPath.
	metaLoader func() ([]byte, error)
	// repoChangedHandler, when set, is invoked for every incoming push
	// event with the repository URL and branch, so the router can re-ingest
	// affected repositories.
	repoChangedHandler func(repoURL, branch, sha string)
}

func NewWebhookHandler(orchestrator *Orchestrator, cfg WebhookConfig, metaPath string) *WebhookHandler {
	return &WebhookHandler{
		orchestrator: orchestrator,
		configs:      make(map[string]*PipelineConfig),
		webhookCfg:   cfg,
		metaPath:     metaPath,
	}
}

// SetRepoChangedHandler installs a callback invoked when a push event signals
// that an upstream repository changed.
func (h *WebhookHandler) SetRepoChangedHandler(fn func(repoURL, branch, sha string)) {
	h.repoChangedHandler = fn
}

// SetMetaLoader installs an alternate package-metadata content loader.
func (h *WebhookHandler) SetMetaLoader(loader func() ([]byte, error)) {
	h.metaLoader = loader
}

// loadPackageMeta resolves package metadata, preferring the configured
// meta loader over the local filesystem path.
func (h *WebhookHandler) loadPackageMeta() (*PackageMeta, error) {
	if h.metaLoader != nil {
		if content, err := h.metaLoader(); err == nil && len(content) > 0 {
			return ParsePackageMeta(content)
		}
	}
	return LoadPackageMeta(nil, h.metaPath)
}

func (h *WebhookHandler) RegisterPipeline(cfg *PipelineConfig) {
	h.mu.Lock()
	h.configs[cfg.Name] = cfg
	h.mu.Unlock()
}

func (h *WebhookHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	eventType := r.Header.Get("X-GitHub-Event")
	if eventType != "" {
		h.handleGitHub(w, r, eventType)
		return
	}

	eventType = r.Header.Get("X-Gitlab-Event")
	if eventType != "" {
		h.handleGitLab(w, r, eventType)
		return
	}

	http.Error(w, "unknown webhook source", http.StatusBadRequest)
}

func (h *WebhookHandler) handleGitHub(w http.ResponseWriter, r *http.Request, eventType string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}

	if h.webhookCfg.GitHubSecret != "" {
		sig := r.Header.Get("X-Hub-Signature-256")
		if !h.verifyGitHubSignature(sig, body) {
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}
	}

	var event WebhookEvent

	switch eventType {
	case "push":
		event = h.parseGitHubPush(body)
		event.EventType = TriggerPush
	case "pull_request":
		event = h.parseGitHubPullRequest(body)
		event.EventType = TriggerPullRequest
	case "create":
		event = h.parseGitHubCreate(body)
		if event.Tag != "" {
			event.EventType = TriggerTag
		}
	default:
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"message": "event type not supported"}`))
		return
	}

	if event.CommitSHA == "" && event.EventType != TriggerTag {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"message": "no commit to process"}`))
		return
	}

	go h.processEvent(event)

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"message": "accepted"}`))
}

func (h *WebhookHandler) handleGitLab(w http.ResponseWriter, r *http.Request, eventType string) {
	if h.webhookCfg.GitLabSecret != "" {
		if !h.verifyGitLabSignature(r.Header.Get("X-Gitlab-Token")) {
			http.Error(w, "invalid token", http.StatusUnauthorized)
			return
		}
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}

	var event WebhookEvent

	switch eventType {
	case "Push Hook":
		event = h.parseGitLabPush(body)
		event.EventType = TriggerPush
	case "Merge Request Hook":
		event = h.parseGitLabMergeRequest(body)
		event.EventType = TriggerPullRequest
	case "Tag Push Hook":
		event = h.parseGitLabTagPush(body)
		event.EventType = TriggerTag
	default:
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"message": "event type not supported"}`))
		return
	}

	if event.CommitSHA == "" && event.EventType != TriggerTag {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"message": "no commit to process"}`))
		return
	}

	go h.processEvent(event)

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"message": "accepted"}`))
}

func (h *WebhookHandler) processEvent(event WebhookEvent) {
	// Notify the router that an upstream repository changed (auto-refresh
	// re-ingest hook), regardless of whether any pipeline matches.
	if h.repoChangedHandler != nil && event.RepoURL != "" {
		h.repoChangedHandler(event.RepoURL, event.Branch, event.CommitSHA)
	}

	meta, err := h.loadPackageMeta()
	if err != nil {
		return
	}

	if len(event.ChangedFiles) == 0 {
		event.ChangedFiles, _ = ComputeChangedFilesFromHead(1)
	}
	affected := DetectAffectedPackages(meta, event.ChangedFiles)

	h.mu.RLock()
	configs := make([]*PipelineConfig, 0, len(h.configs))
	for _, cfg := range h.configs {
		configs = append(configs, cfg)
	}
	h.mu.RUnlock()
	for _, cfg := range configs {
		if cfg.MatchEvent(event) {
			h.orchestrator.StartRun(cfg, event, affected)
		}
	}
}

func (h *WebhookHandler) verifyGitHubSignature(sigHeader string, body []byte) bool {
	if sigHeader == "" || !strings.HasPrefix(sigHeader, "sha256=") {
		return false
	}
	sigBytes, err := hex.DecodeString(sigHeader[7:])
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(h.webhookCfg.GitHubSecret))
	mac.Write(body)
	expected := mac.Sum(nil)
	return hmac.Equal(sigBytes, expected)
}

func (h *WebhookHandler) verifyGitLabSignature(token string) bool {
	return h.webhookCfg.GitLabSecret != "" && hmac.Equal([]byte(token), []byte(h.webhookCfg.GitLabSecret))
}

type gitHubPushEvent struct {
	Ref    string `json:"ref"`
	After  string `json:"after"`
	Sender struct {
		Login string `json:"login"`
	} `json:"sender"`
	Repository struct {
		FullName string `json:"full_name"`
		HTMLURL  string `json:"html_url"`
	} `json:"repository"`
	Commits []struct {
		ID       string   `json:"id"`
		Added    []string `json:"added"`
		Removed  []string `json:"removed"`
		Modified []string `json:"modified"`
	} `json:"commits"`
}

func (h *WebhookHandler) parseGitHubPush(body []byte) WebhookEvent {
	var evt gitHubPushEvent
	if err := json.Unmarshal(body, &evt); err != nil {
		return WebhookEvent{}
	}

	branch := strings.TrimPrefix(evt.Ref, "refs/heads/")

	var files []string
	for _, c := range evt.Commits {
		files = append(files, c.Added...)
		files = append(files, c.Removed...)
		files = append(files, c.Modified...)
	}

	return WebhookEvent{
		CommitSHA:    evt.After,
		Branch:       branch,
		RepoURL:      evt.Repository.HTMLURL,
		Sender:       evt.Sender.Login,
		ChangedFiles: dedupeStrings(files),
	}
}

type gitHubPullRequestEvent struct {
	Action      string `json:"action"`
	Number      int    `json:"number"`
	PullRequest struct {
		Head struct {
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	} `json:"pull_request"`
	Sender struct {
		Login string `json:"login"`
	} `json:"sender"`
	Repository struct {
		FullName string `json:"full_name"`
		HTMLURL  string `json:"html_url"`
	} `json:"repository"`
}

func (h *WebhookHandler) parseGitHubPullRequest(body []byte) WebhookEvent {
	var evt gitHubPullRequestEvent
	if err := json.Unmarshal(body, &evt); err != nil {
		return WebhookEvent{}
	}

	if evt.Action != "opened" && evt.Action != "synchronize" && evt.Action != "reopened" {
		return WebhookEvent{}
	}

	files, _ := ComputeChangedFiles("HEAD~1", "HEAD")

	return WebhookEvent{
		CommitSHA:    evt.PullRequest.Head.SHA,
		Branch:       evt.PullRequest.Head.Ref,
		PRNumber:     evt.Number,
		RepoURL:      evt.Repository.HTMLURL,
		Sender:       evt.Sender.Login,
		ChangedFiles: files,
	}
}

type gitHubCreateEvent struct {
	RefType string `json:"ref_type"`
	Ref     string `json:"ref"`
	Sender  struct {
		Login string `json:"login"`
	} `json:"sender"`
	Repository struct {
		FullName string `json:"full_name"`
		HTMLURL  string `json:"html_url"`
	} `json:"repository"`
}

func (h *WebhookHandler) parseGitHubCreate(body []byte) WebhookEvent {
	var evt gitHubCreateEvent
	if err := json.Unmarshal(body, &evt); err != nil {
		return WebhookEvent{}
	}

	if evt.RefType != "tag" {
		return WebhookEvent{}
	}

	return WebhookEvent{
		Tag:     evt.Ref,
		RepoURL: evt.Repository.HTMLURL,
		Sender:  evt.Sender.Login,
	}
}

type gitLabPushEvent struct {
	Ref         string `json:"ref"`
	CheckoutSHA string `json:"checkout_sha"`
	UserName    string `json:"user_username"`
	Project     struct {
		WebURL string `json:"web_url"`
	} `json:"project"`
	Commits []struct {
		ID       string   `json:"id"`
		Added    []string `json:"added"`
		Removed  []string `json:"removed"`
		Modified []string `json:"modified"`
	} `json:"commits"`
}

func (h *WebhookHandler) parseGitLabPush(body []byte) WebhookEvent {
	var evt gitLabPushEvent
	if err := json.Unmarshal(body, &evt); err != nil {
		return WebhookEvent{}
	}

	branch := strings.TrimPrefix(evt.Ref, "refs/heads/")

	var files []string
	for _, c := range evt.Commits {
		files = append(files, c.Added...)
		files = append(files, c.Removed...)
		files = append(files, c.Modified...)
	}

	return WebhookEvent{
		CommitSHA:    evt.CheckoutSHA,
		Branch:       branch,
		RepoURL:      evt.Project.WebURL,
		Sender:       evt.UserName,
		ChangedFiles: dedupeStrings(files),
	}
}

type gitLabMergeRequestEvent struct {
	ObjectAttributes struct {
		IID        int    `json:"iid"`
		Action     string `json:"action"`
		LastCommit struct {
			ID string `json:"id"`
		} `json:"last_commit"`
		SourceBranch string `json:"source_branch"`
	} `json:"object_attributes"`
	UserName string `json:"user_username"`
	Project  struct {
		WebURL string `json:"web_url"`
	} `json:"project"`
}

func (h *WebhookHandler) parseGitLabMergeRequest(body []byte) WebhookEvent {
	var evt gitLabMergeRequestEvent
	if err := json.Unmarshal(body, &evt); err != nil {
		return WebhookEvent{}
	}

	if evt.ObjectAttributes.Action != "open" && evt.ObjectAttributes.Action != "update" && evt.ObjectAttributes.Action != "reopen" {
		return WebhookEvent{}
	}

	return WebhookEvent{
		CommitSHA: evt.ObjectAttributes.LastCommit.ID,
		Branch:    evt.ObjectAttributes.SourceBranch,
		PRNumber:  evt.ObjectAttributes.IID,
		RepoURL:   evt.Project.WebURL,
		Sender:    evt.UserName,
	}
}

type gitLabTagPushEvent struct {
	Ref         string `json:"ref"`
	CheckoutSHA string `json:"checkout_sha"`
	UserName    string `json:"user_username"`
	Project     struct {
		WebURL string `json:"web_url"`
	} `json:"project"`
}

func (h *WebhookHandler) parseGitLabTagPush(body []byte) WebhookEvent {
	var evt gitLabTagPushEvent
	if err := json.Unmarshal(body, &evt); err != nil {
		return WebhookEvent{}
	}

	tag := strings.TrimPrefix(evt.Ref, "refs/tags/")

	return WebhookEvent{
		CommitSHA: evt.CheckoutSHA,
		Tag:       tag,
		RepoURL:   evt.Project.WebURL,
		Sender:    evt.UserName,
	}
}

func dedupeStrings(s []string) []string {
	seen := make(map[string]bool)
	var result []string
	for _, item := range s {
		if !seen[item] {
			seen[item] = true
			result = append(result, item)
		}
	}
	return result
}
