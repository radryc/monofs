package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/bazel"
	"github.com/radryc/monofs/internal/router/mergerequest"
	"github.com/radryc/monofs/internal/router/pipeline"
	"github.com/radryc/monofs/pkg/authz"
	"google.golang.org/grpc"
)

func serveTierAHandler(handler http.HandlerFunc, method, target string, body string, ctx context.Context) *httptest.ResponseRecorder {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

const tierAPipelineYAML = `
name: server-ci
on:
  push:
    branches: [main]
jobs:
  build:
    runs-on: builder
    steps:
      - run: make build
`

// --- pipelines -----------------------------------------------------------

func TestTierAPipelinesAPIWithoutOrchestrator(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	rec := serveTierAHandler(r.handlePipelinesAPI, http.MethodGet, "/api/pipelines", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "pipelines") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestTierAPipelinesAPI(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	cfg := DefaultRouterConfig()
	cfg.GuardianStateDir = t.TempDir()
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	r.initPipeline(r.logger)

	parsed, err := pipeline.ParseConfig([]byte(tierAPipelineYAML))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	r.pipelineOrchestrator.RegisterPipeline(parsed)

	t.Run("list", func(t *testing.T) {
		rec := serveTierAHandler(r.handlePipelinesAPI, http.MethodGet, "/api/pipelines", "", nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "server-ci") {
			t.Fatalf("list: status=%d body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("method not allowed", func(t *testing.T) {
		rec := serveTierAHandler(r.handlePipelinesAPI, http.MethodPost, "/api/pipelines", "{}", nil)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want 405", rec.Code)
		}
	})

	t.Run("trigger", func(t *testing.T) {
		rec := serveTierAHandler(r.handlePipelinesAPI, http.MethodPost, "/api/pipelines/server-ci/run",
			`{"branch":"feature","commit":"abc123"}`, nil)
		if rec.Code != http.StatusCreated {
			t.Fatalf("trigger status = %d body=%s", rec.Code, rec.Body.String())
		}
		var run PipelineRunData
		if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil {
			t.Fatalf("decode run: %v", err)
		}
		if run.PipelineName != "server-ci" || run.Branch != "feature" {
			t.Fatalf("unexpected run: %+v", run)
		}

		// Missing pipeline.
		rec = serveTierAHandler(r.handlePipelinesAPI, http.MethodPost, "/api/pipelines/ghost/run", "", nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("missing pipeline status = %d", rec.Code)
		}

		// Runs list for the pipeline (documented route and legacy alias).
		rec = serveTierAHandler(r.handlePipelinesAPI, http.MethodGet, "/api/pipelines/server-ci/runs", "", nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "runs") {
			t.Fatalf("runs list: %d %s", rec.Code, rec.Body.String())
		}
		rec = serveTierAHandler(r.handlePipelinesAPI, http.MethodGet, "/api/pipelines/server-ci/runs/runs", "", nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "runs") {
			t.Fatalf("runs list alias: %d %s", rec.Code, rec.Body.String())
		}

		// Run detail.
		rec = serveTierAHandler(r.handlePipelinesAPI, http.MethodGet, "/api/pipelines/server-ci/runs/"+run.RunID, "", nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), run.RunID) {
			t.Fatalf("run detail: %d %s", rec.Code, rec.Body.String())
		}

		// Unknown run.
		rec = serveTierAHandler(r.handlePipelinesAPI, http.MethodGet, "/api/pipelines/server-ci/runs/ghost", "", nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("unknown run status = %d", rec.Code)
		}

		// Cancel requires POST.
		rec = serveTierAHandler(r.handlePipelinesAPI, http.MethodGet, "/api/pipelines/server-ci/runs/"+run.RunID+"/cancel", "", nil)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("cancel GET status = %d", rec.Code)
		}
		rec = serveTierAHandler(r.handlePipelinesAPI, http.MethodPost, "/api/pipelines/server-ci/runs/"+run.RunID+"/cancel", "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("cancel status = %d body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("stats", func(t *testing.T) {
		rec := serveTierAHandler(r.handlePipelinesAPI, http.MethodGet, "/api/pipelines/stats", "", nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "total_runs") {
			t.Fatalf("stats: %d %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("unregister", func(t *testing.T) {
		rec := serveTierAHandler(r.handlePipelinesAPI, http.MethodDelete, "/api/pipelines/server-ci", "", nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "unregistered") {
			t.Fatalf("unregister: %d %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("run trigger method mismatch", func(t *testing.T) {
		rec := serveTierAHandler(r.handlePipelinesAPI, http.MethodGet, "/api/pipelines/server-ci/run", "", nil)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("run GET status = %d", rec.Code)
		}
	})

	t.Run("unknown route", func(t *testing.T) {
		rec := serveTierAHandler(r.handlePipelinesAPI, http.MethodGet, "/api/pipelines/a/b/c", "", nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("unknown route status = %d", rec.Code)
		}
	})
}

func TestTierAPipelineWebhookHandlersNil(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	for _, handler := range []http.HandlerFunc{r.handleGitHubWebhook, r.handleGitLabWebhook} {
		rec := serveTierAHandler(handler, http.MethodPost, "/webhook", "{}", nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "webhooks not configured") {
			t.Fatalf("webhook: %d %s", rec.Code, rec.Body.String())
		}
	}
}

func TestTierAPipelineKVSRoundTrip(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	cfg := DefaultRouterConfig()
	cfg.GuardianStateDir = t.TempDir()
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	r.initPipeline(r.logger)

	versionID, err := r.writePipelinePath("/.pipelines/server-ci.yml", []byte(tierAPipelineYAML), "")
	if err != nil {
		t.Fatalf("writePipelinePath: %v", err)
	}
	if versionID == "" {
		t.Fatal("expected a version id")
	}

	content, gotVersion, err := r.readPipelinePath("/.pipelines/server-ci.yml")
	if err != nil {
		t.Fatalf("readPipelinePath: %v", err)
	}
	if !bytes.Equal(content, []byte(tierAPipelineYAML)) || gotVersion != versionID {
		t.Fatalf("read mismatch: version=%q", gotVersion)
	}

	if err := r.loadPipelinesFromKVS(r.logger); err != nil {
		t.Fatalf("loadPipelinesFromKVS: %v", err)
	}
	if _, ok := r.pipelineOrchestrator.PipelineConfigs()["server-ci"]; !ok {
		t.Fatal("expected pipeline to be registered from KVS")
	}

	entries, err := r.listPipelinePath("/.pipelines")
	if err != nil {
		t.Fatalf("listPipelinePath: %v", err)
	}
	if len(entries) != 1 || entries[0] != "server-ci.yml" {
		t.Fatalf("entries = %v", entries)
	}

	// Reading a missing path fails.
	if _, _, err := r.readPipelinePath("/.pipelines/missing.yml"); err == nil {
		t.Fatal("expected read error for missing path")
	}

	// Invalid config is skipped by the loader.
	if _, err := r.writePipelinePath("/.pipelines/broken.yml", []byte("not: a pipeline"), ""); err != nil {
		t.Fatalf("write broken: %v", err)
	}
	r.loadPipelinesFromKVS(r.logger)

	if err := r.deletePipelinePath("/.pipelines/server-ci.yml"); err != nil {
		t.Fatalf("deletePipelinePath: %v", err)
	}
	if _, _, err := r.readPipelinePath("/.pipelines/server-ci.yml"); err == nil {
		t.Fatal("expected read error after delete")
	}
}

func TestTierAUpsertGuardianPathsStream(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	cfg := DefaultRouterConfig()
	cfg.GuardianStateDir = t.TempDir()
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	r.initPipeline(r.logger)

	stream := &tierAWriteStream{ctx: context.Background()}
	stream.chunks = []*pb.GuardianPathWriteChunk{
		{GuardianToken: pipelinePrincipalToken, Writes: []*pb.GuardianPathWrite{{LogicalPath: "/.pipelines/streamed.yml", Content: []byte(tierAPipelineYAML)}}},
		{IsLast: true},
	}
	if err := r.UpsertGuardianPathsStream(stream); err != nil {
		t.Fatalf("UpsertGuardianPathsStream: %v", err)
	}
	if stream.resp == nil || !stream.resp.GetSuccess() {
		t.Fatalf("stream response = %+v", stream.resp)
	}

	// Missing writes.
	empty := &tierAWriteStream{ctx: context.Background()}
	empty.chunks = []*pb.GuardianPathWriteChunk{{GuardianToken: pipelinePrincipalToken, IsLast: true}}
	if err := r.UpsertGuardianPathsStream(empty); err == nil {
		t.Fatal("expected empty-writes error")
	}

	// Receive error.
	failing := &tierAWriteStream{ctx: context.Background(), recvErr: errors.New("broken stream")}
	if err := r.UpsertGuardianPathsStream(failing); err == nil {
		t.Fatal("expected recv error")
	}
}

// tierAWriteStream implements the client-streaming upsert API.
type tierAWriteStream struct {
	grpc.ServerStream
	ctx     context.Context
	chunks  []*pb.GuardianPathWriteChunk
	idx     int
	recvErr error
	resp    *pb.UpsertGuardianPathsResponse
}

func (s *tierAWriteStream) Recv() (*pb.GuardianPathWriteChunk, error) {
	if s.recvErr != nil {
		return nil, s.recvErr
	}
	if s.idx >= len(s.chunks) {
		return nil, io.EOF
	}
	chunk := s.chunks[s.idx]
	s.idx++
	return chunk, nil
}

func (s *tierAWriteStream) SendAndClose(resp *pb.UpsertGuardianPathsResponse) error {
	s.resp = resp
	return nil
}

func (s *tierAWriteStream) Context() context.Context { return s.ctx }

// --- workspace sync API --------------------------------------------------

func TestTierAWorkspaceSyncJobsAPI(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	r.workspaceSyncJobs["job-1"] = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{
		JobId:         "job-1",
		WorkspaceId:   "ws",
		State:         pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_RUNNING,
		CreatedAtUnix: time.Now().Unix(),
		Repositories: []*pb.WorkspaceSyncRepositoryResult{
			{StorageId: "s1", DisplayPath: "github.com/acme/repo"},
		},
	}}
	r.workspaceSyncJobs["job-done"] = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{
		JobId: "job-done",
		State: pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_SUCCEEDED,
	}}

	t.Run("list", func(t *testing.T) {
		rec := serveTierAHandler(r.handleWorkspaceSyncJobsAPI, http.MethodGet, "/api/workspace-sync/jobs", "", nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "job-1") {
			t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("list method not allowed", func(t *testing.T) {
		rec := serveTierAHandler(r.handleWorkspaceSyncJobsAPI, http.MethodPost, "/api/workspace-sync/jobs", "{}", nil)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d", rec.Code)
		}
	})

	t.Run("get job", func(t *testing.T) {
		rec := serveTierAHandler(r.handleWorkspaceSyncJobsAPI, http.MethodGet, "/api/workspace-sync/jobs/job-1", "", nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "job-1") {
			t.Fatalf("get: %d %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("get unknown", func(t *testing.T) {
		rec := serveTierAHandler(r.handleWorkspaceSyncJobsAPI, http.MethodGet, "/api/workspace-sync/jobs/ghost", "", nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d", rec.Code)
		}
	})

	t.Run("cancel", func(t *testing.T) {
		rec := serveTierAHandler(r.handleWorkspaceSyncJobsAPI, http.MethodPost, "/api/workspace-sync/jobs/job-1/cancel", "", nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "cancelled") {
			t.Fatalf("cancel: %d %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("cancel finished", func(t *testing.T) {
		rec := serveTierAHandler(r.handleWorkspaceSyncJobsAPI, http.MethodPost, "/api/workspace-sync/jobs/job-done/cancel", "", nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "already finished") {
			t.Fatalf("cancel finished: %d %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("cancel unknown", func(t *testing.T) {
		rec := serveTierAHandler(r.handleWorkspaceSyncJobsAPI, http.MethodPost, "/api/workspace-sync/jobs/ghost/cancel", "", nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "job not found") {
			t.Fatalf("cancel unknown: %d %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("cancel method not allowed", func(t *testing.T) {
		rec := serveTierAHandler(r.handleWorkspaceSyncJobsAPI, http.MethodGet, "/api/workspace-sync/jobs/job-1/cancel", "", nil)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d", rec.Code)
		}
	})

	t.Run("unknown route", func(t *testing.T) {
		rec := serveTierAHandler(r.handleWorkspaceSyncJobsAPI, http.MethodGet, "/api/workspace-sync/jobs/a/b/c", "", nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d", rec.Code)
		}
	})
}

func TestTierAWorkspaceSyncJobsAccessPolicy(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	r.accessPolicy = newTestAccessPolicy(t, true)
	// newTestAccessPolicy builds the state directly; logAccessDenied writes to
	// this map and StartAccessPolicy is what normally initialises it.
	r.accessPolicy.loggedAt = map[string]time.Time{}

	r.workspaceSyncJobs["job-1"] = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{
		JobId:         "job-1",
		State:         pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_RUNNING,
		CreatedAtUnix: time.Now().Unix(),
		Repositories: []*pb.WorkspaceSyncRepositoryResult{
			{StorageId: "s1", DisplayPath: "github.com/acme/private"},
		},
	}}

	// Anonymous caller cannot see the job.
	rec := serveTierAHandler(r.handleWorkspaceSyncJobsAPI, http.MethodGet, "/api/workspace-sync/jobs/job-1", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anonymous job status = %d", rec.Code)
	}

	// Anonymous list is filtered to nothing.
	rec = serveTierAHandler(r.handleWorkspaceSyncJobsAPI, http.MethodGet, "/api/workspace-sync/jobs", "", nil)
	if strings.Contains(rec.Body.String(), "job-1") {
		t.Fatalf("anonymous list leaked job: %s", rec.Body.String())
	}

	// Admin sees everything.
	ctx := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "admin@example.com"})
	rec = serveTierAHandler(r.handleWorkspaceSyncJobsAPI, http.MethodGet, "/api/workspace-sync/jobs", "", ctx)
	if !strings.Contains(rec.Body.String(), "job-1") {
		t.Fatalf("admin list = %s", rec.Body.String())
	}
	rec = serveTierAHandler(r.handleWorkspaceSyncJobsAPI, http.MethodGet, "/api/workspace-sync/jobs/job-1", "", ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin job status = %d", rec.Code)
	}
}

// --- auto-refresh UI -----------------------------------------------------

func TestTierAAutoRefreshWorkerAPI(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	t.Run("method not allowed", func(t *testing.T) {
		rec := serveTierAHandler(r.handleAutoRefreshWorker, http.MethodPost, "/api/workers/auto-refresh", "", nil)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d", rec.Code)
		}
	})

	t.Run("disabled", func(t *testing.T) {
		rec := serveTierAHandler(r.handleAutoRefreshWorker, http.MethodGet, "/api/workers/auto-refresh", "", nil)
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body["enabled"] != false {
			t.Fatalf("expected disabled stats: %v", body)
		}
	})

	t.Run("single worker", func(t *testing.T) {
		worker := newAutoRefreshWorker(r, time.Minute, 2, r.logger)
		r.autoRefreshWorker = worker
		rec := serveTierAHandler(r.handleAutoRefreshWorker, http.MethodGet, "/api/workers/auto-refresh", "", nil)
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body["enabled"] != true {
			t.Fatalf("expected enabled stats: %v", body)
		}
		r.autoRefreshWorker = nil
	})

	t.Run("multiple workers", func(t *testing.T) {
		workerA := newAutoRefreshWorker(r, time.Minute, 2, r.logger)
		workerA.configure(0, 2, 5, time.Hour, t.TempDir(), false, "", "")
		workerB := newAutoRefreshWorker(r, 2*time.Minute, 4, r.logger)
		workerB.configure(1, 2, 5, time.Hour, t.TempDir(), false, "", "")
		workerB.probes["unchanged"] = 2
		workerB.reingests = 1
		workerB.leaseHeld = true
		r.autoRefreshWorkers = []*autoRefreshWorker{workerA, workerB}
		defer func() { r.autoRefreshWorkers = nil }()
		rec := serveTierAHandler(r.handleAutoRefreshWorker, http.MethodGet, "/api/workers/auto-refresh", "", nil)
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body["shard"] != float64(-1) && body["shard"] != -1 {
			t.Fatalf("aggregate shard = %v", body["shard"])
		}
		if body["reingests"] != float64(1) {
			t.Fatalf("aggregate reingests = %v", body["reingests"])
		}
	})
}

func TestTierAProxyAutoRefreshStats(t *testing.T) {
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/workers/auto-refresh" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"lease_held": true,
			"probes":     map[string]int{"changed": 3},
			"tracked":    1,
		})
	}))
	defer peer.Close()

	cfg := DefaultRouterConfig()
	cfg.PeerRouters = []RouterPeer{{Name: "peer", URL: peer.URL}}
	r := NewRouter(cfg, nil)
	defer r.Close()
	r.SetPeerRouterAuthToken("token")

	stats := r.proxyAutoRefreshStats(map[string]any{"lease_held": false})
	if stats["proxied_from"] != "peer" {
		t.Fatalf("expected proxied stats, got %v", stats)
	}

	// A router that already holds the lease returns local stats untouched.
	local := map[string]any{"lease_held": true}
	if got := r.proxyAutoRefreshStats(local); got["proxied_from"] != nil {
		t.Fatalf("expected local stats, got %v", got)
	}

	// No peers returns local stats.
	r2 := NewRouter(DefaultRouterConfig(), nil)
	defer r2.Close()
	if got := r2.proxyAutoRefreshStats(map[string]any{"lease_held": false}); got["proxied_from"] != nil {
		t.Fatalf("expected local stats without peers, got %v", got)
	}
}

func TestTierARepositoryRefreshAPI(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	r.ingestedRepos["repo-1"] = &ingestedRepo{
		repoID:     "github.com/acme/repo",
		repoURL:    "https://github.com/acme/repo",
		branch:     "main",
		commitHash: "abc123",
	}

	t.Run("method not allowed", func(t *testing.T) {
		rec := serveTierAHandler(r.handleRepositoryRefresh, http.MethodGet, "/api/repositories/refresh", "", nil)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d", rec.Code)
		}
	})

	t.Run("missing storage id", func(t *testing.T) {
		rec := serveTierAHandler(r.handleRepositoryRefresh, http.MethodPost, "/api/repositories/refresh", "x=1", nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d", rec.Code)
		}
	})

	t.Run("worker disabled", func(t *testing.T) {
		rec := serveTierAHandler(r.handleRepositoryRefresh, http.MethodPost, "/api/repositories/refresh?storage_id=repo-1", "", nil)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d", rec.Code)
		}
	})

	t.Run("repository not found", func(t *testing.T) {
		r.autoRefreshWorker = newAutoRefreshWorker(r, time.Minute, 1, r.logger)
		defer func() { r.autoRefreshWorker = nil }()
		rec := serveTierAHandler(r.handleRepositoryRefresh, http.MethodPost, "/api/repositories/refresh?storage_id=ghost", "", nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d", rec.Code)
		}
	})

	t.Run("queued", func(t *testing.T) {
		r.autoRefreshWorker = newAutoRefreshWorker(r, time.Minute, 1, r.logger)
		defer func() { r.autoRefreshWorker = nil }()
		rec := serveTierAHandler(r.handleRepositoryRefresh, http.MethodPost, "/api/repositories/refresh?storage_id=repo-1", "", nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "queued") {
			t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
	})
}

// --- bazel ---------------------------------------------------------------

func TestTierABazelStatusAPI(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	rec := serveTierAHandler(r.handleBazelStatusAPI, http.MethodGet, "/api/bazel/status", "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "workspace not mounted") {
		t.Fatalf("no manifest: %d %s", rec.Code, rec.Body.String())
	}

	if rec := serveTierAHandler(r.handleBazelStatusAPI, http.MethodPost, "/api/bazel/status", "", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("method status = %d", rec.Code)
	}

	dir := t.TempDir()
	manifest := bazel.WorkspaceManifest{
		Repositories: []bazel.ManifestRepository{
			{DisplayPath: "github.com/acme/build", Source: "https://github.com/acme/build", Included: true},
		},
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	if err := os.WriteFile(dir+"/workspace.json", data, 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	r.config.WorkspaceStateDir = dir

	rec = serveTierAHandler(r.handleBazelStatusAPI, http.MethodGet, "/api/bazel/status", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("with manifest status = %d body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["total_repos"] != float64(1) {
		t.Fatalf("total_repos = %v body=%s", body["total_repos"], rec.Body.String())
	}
}

// --- whitelist -----------------------------------------------------------

func TestTierAWhitelistAPI(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	rec := serveTierAHandler(r.handleWhitelistAPI, http.MethodPost, "/api/whitelist", `{"client_id":"abc","label":"laptop"}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "added") {
		t.Fatalf("add: %d %s", rec.Code, rec.Body.String())
	}

	rec = serveTierAHandler(r.handleWhitelistAPI, http.MethodGet, "/api/whitelist", "", nil)
	if !strings.Contains(rec.Body.String(), "abc") {
		t.Fatalf("list: %s", rec.Body.String())
	}

	rec = serveTierAHandler(r.handleWhitelistAPI, http.MethodDelete, "/api/whitelist", `{"client_id":"abc"}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "removed") {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}

	rec = serveTierAHandler(r.handleWhitelistAPI, http.MethodDelete, "/api/whitelist", `{"client_id":"abc"}`, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("delete missing status = %d", rec.Code)
	}

	if rec := serveTierAHandler(r.handleWhitelistAPI, http.MethodPost, "/api/whitelist", `{`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid add status = %d", rec.Code)
	}
	if rec := serveTierAHandler(r.handleWhitelistAPI, http.MethodPost, "/api/whitelist", `{}`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty client status = %d", rec.Code)
	}
	if rec := serveTierAHandler(r.handleWhitelistAPI, http.MethodDelete, "/api/whitelist", `{}`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty delete status = %d", rec.Code)
	}
	if rec := serveTierAHandler(r.handleWhitelistAPI, http.MethodPut, "/api/whitelist", ``, nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("put status = %d", rec.Code)
	}
}

func TestTierAWhitelistToggleAPI(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	rec := serveTierAHandler(r.handleWhitelistToggleAPI, http.MethodPost, "/api/whitelist/toggle", `{"enabled":true}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "enabled") {
		t.Fatalf("enable: %d %s", rec.Code, rec.Body.String())
	}
	if !r.whitelist.Enabled() {
		t.Fatal("expected whitelist enabled")
	}

	rec = serveTierAHandler(r.handleWhitelistToggleAPI, http.MethodPost, "/api/whitelist/toggle", `{"enabled":false}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "disabled") {
		t.Fatalf("disable: %d %s", rec.Code, rec.Body.String())
	}

	if rec := serveTierAHandler(r.handleWhitelistToggleAPI, http.MethodPost, "/api/whitelist/toggle", `{`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid body status = %d", rec.Code)
	}
	if rec := serveTierAHandler(r.handleWhitelistToggleAPI, http.MethodGet, "/api/whitelist/toggle", ``, nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("get status = %d", rec.Code)
	}
}

// --- merge requests ------------------------------------------------------

type tierAOwners struct{ owns bool }

func (o tierAOwners) OwnsAll(context.Context, []string, authz.Identity) (bool, []string, error) {
	if o.owns {
		return true, nil, nil
	}
	return false, []string{"path"}, nil
}

func TestTierAMergeRequestsAPI(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	// No store configured.
	rec := serveTierAHandler(r.handleMergeRequestsAPI, http.MethodGet, "/api/merge-requests", "", nil)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("no store status = %d", rec.Code)
	}

	r.mergeRequests = mergerequest.NewStore(tierAOwners{owns: true})
	admin := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "author@example.com"})
	owner := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "owner@example.com"})

	// Create.
	rec = serveTierAHandler(r.handleMergeRequestsAPI, http.MethodPost, "/api/merge-requests",
		`{"partition":"team-a","paths":["a.txt"],"title":"t","description":"d"}`, admin)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", rec.Code, rec.Body.String())
	}
	var proposal mergerequest.Proposal
	if err := json.Unmarshal(rec.Body.Bytes(), &proposal); err != nil {
		t.Fatalf("decode proposal: %v", err)
	}

	// Invalid body / anonymous / missing paths.
	if rec := serveTierAHandler(r.handleMergeRequestsAPI, http.MethodPost, "/api/merge-requests", `{`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid create status = %d", rec.Code)
	}
	if rec := serveTierAHandler(r.handleMergeRequestsAPI, http.MethodPost, "/api/merge-requests", `{"paths":["a"]}`, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous create status = %d", rec.Code)
	}
	if rec := serveTierAHandler(r.handleMergeRequestsAPI, http.MethodPost, "/api/merge-requests", `{"paths":[]}`, admin); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty paths status = %d", rec.Code)
	}

	// List + status filter.
	rec = serveTierAHandler(r.handleMergeRequestsAPI, http.MethodGet, "/api/merge-requests?partition=team-a&status=open", "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), proposal.ID) {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}

	// Detail.
	rec = serveTierAHandler(r.handleMergeRequestsAPI, http.MethodGet, "/api/merge-requests/"+proposal.ID, "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), proposal.ID) {
		t.Fatalf("detail: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serveTierAHandler(r.handleMergeRequestsAPI, http.MethodGet, "/api/merge-requests/ghost", "", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing detail status = %d", rec.Code)
	}
	if rec := serveTierAHandler(r.handleMergeRequestsAPI, http.MethodPost, "/api/merge-requests/"+proposal.ID, "", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("detail POST status = %d", rec.Code)
	}

	// Unknown action / deep path.
	if rec := serveTierAHandler(r.handleMergeRequestsAPI, http.MethodPost, "/api/merge-requests/"+proposal.ID+"/explode", "", admin); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown action status = %d", rec.Code)
	}
	if rec := serveTierAHandler(r.handleMergeRequestsAPI, http.MethodPost, "/api/merge-requests/a/b/c", "", admin); rec.Code != http.StatusNotFound {
		t.Fatalf("deep path status = %d", rec.Code)
	}

	// Approve requires identity.
	if rec := serveTierAHandler(r.handleMergeRequestsAPI, http.MethodPost, "/api/merge-requests/"+proposal.ID+"/approve", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous approve status = %d", rec.Code)
	}

	// Merge before approval fails.
	if rec := serveTierAHandler(r.handleMergeRequestsAPI, http.MethodPost, "/api/merge-requests/"+proposal.ID+"/merge", "", owner); rec.Code != http.StatusBadRequest {
		t.Fatalf("premature merge status = %d", rec.Code)
	}

	// Approve then merge.
	if rec := serveTierAHandler(r.handleMergeRequestsAPI, http.MethodPost, "/api/merge-requests/"+proposal.ID+"/approve", "", owner); rec.Code != http.StatusOK {
		t.Fatalf("approve status = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := serveTierAHandler(r.handleMergeRequestsAPI, http.MethodPost, "/api/merge-requests/"+proposal.ID+"/merge", "", owner); rec.Code != http.StatusOK {
		t.Fatalf("merge status = %d body=%s", rec.Code, rec.Body.String())
	}

	// Collection method not allowed.
	if rec := serveTierAHandler(r.handleMergeRequestsAPI, http.MethodPut, "/api/merge-requests", "", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("collection PUT status = %d", rec.Code)
	}
}

func TestTierAMergeRequestsReject(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	r.mergeRequests = mergerequest.NewStore(tierAOwners{owns: true})
	admin := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "author@example.com"})
	owner := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "owner@example.com"})

	rec := serveTierAHandler(r.handleMergeRequestsAPI, http.MethodPost, "/api/merge-requests",
		`{"workspace":"team-a","paths":["a.txt"],"title":"t"}`, admin)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d", rec.Code)
	}
	var proposal mergerequest.Proposal
	if err := json.Unmarshal(rec.Body.Bytes(), &proposal); err != nil {
		t.Fatalf("decode: %v", err)
	}

	rec = serveTierAHandler(r.handleMergeRequestsAPI, http.MethodPost, "/api/merge-requests/"+proposal.ID+"/reject", "", owner)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "rejected") {
		t.Fatalf("reject: %d %s", rec.Code, rec.Body.String())
	}

	// Rejecting a merged proposal is an error.
	rec = serveTierAHandler(r.handleMergeRequestsAPI, http.MethodPost, "/api/merge-requests", `{"paths":["b.txt"]}`, admin)
	var second mergerequest.Proposal
	if err := json.Unmarshal(rec.Body.Bytes(), &second); err != nil {
		t.Fatalf("decode second: %v", err)
	}
	serveTierAHandler(r.handleMergeRequestsAPI, http.MethodPost, "/api/merge-requests/"+second.ID+"/approve", "", owner)
	serveTierAHandler(r.handleMergeRequestsAPI, http.MethodPost, "/api/merge-requests/"+second.ID+"/merge", "", owner)
	if rec := serveTierAHandler(r.handleMergeRequestsAPI, http.MethodPost, "/api/merge-requests/"+second.ID+"/reject", "", owner); rec.Code != http.StatusBadRequest {
		t.Fatalf("reject merged status = %d", rec.Code)
	}

	// Ownership failure surfaces as 400.
	r.mergeRequests = mergerequest.NewStore(tierAOwners{owns: false})
	rec = serveTierAHandler(r.handleMergeRequestsAPI, http.MethodPost, "/api/merge-requests", `{"paths":["c.txt"]}`, admin)
	var third mergerequest.Proposal
	if err := json.Unmarshal(rec.Body.Bytes(), &third); err != nil {
		t.Fatalf("decode third: %v", err)
	}
	if rec := serveTierAHandler(r.handleMergeRequestsAPI, http.MethodPost, "/api/merge-requests/"+third.ID+"/approve", "", owner); rec.Code != http.StatusBadRequest {
		t.Fatalf("ownership approve status = %d", rec.Code)
	}
}

// --- access policy endpoint ---------------------------------------------

func TestTierAAccessPolicyEndpoint(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	if rec := serveTierAHandler(r.handleAccessPolicy, http.MethodGet, "/api/access-policy", "", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("disabled status = %d", rec.Code)
	}
	if rec := serveTierAHandler(r.handleAccessPolicy, http.MethodPost, "/api/access-policy", "", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("method status = %d", rec.Code)
	}

	r.accessPolicy = newTestAccessPolicy(t, false)
	rec := serveTierAHandler(r.handleAccessPolicy, http.MethodGet, "/api/access-policy", "", nil)
	if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Fatalf("policy status = %d", rec.Code)
	}
	version := rec.Header().Get("X-Policy-Version")
	if version == "" {
		t.Fatal("expected X-Policy-Version")
	}

	// Conditional request returns 304.
	req := httptest.NewRequest(http.MethodGet, "/api/access-policy", nil)
	req.Header.Set("If-None-Match", fmt.Sprintf(`"%s"`, version))
	rec304 := httptest.NewRecorder()
	r.handleAccessPolicy(rec304, req)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("conditional status = %d", rec304.Code)
	}

	// Serve token protects the endpoint.
	r.accessPolicy.serveToken = "secret"
	if rec := serveTierAHandler(r.handleAccessPolicy, http.MethodGet, "/api/access-policy", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/access-policy", nil)
	req.Header.Set("X-Monofs-Access-Token", "secret")
	ok := httptest.NewRecorder()
	r.handleAccessPolicy(ok, req)
	if ok.Code != http.StatusOK {
		t.Fatalf("token status = %d", ok.Code)
	}
}
