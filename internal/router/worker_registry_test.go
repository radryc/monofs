package router

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/radryc/monofs/internal/router/guardian"
)

func TestHandlePipelineWorkers(t *testing.T) {
	r := newPipelineKVSTestRouter(t)
	now := time.Now().UTC()
	commit := func(id, workerType string, lastSeen time.Time) {
		t.Helper()
		content := []byte(fmt.Sprintf(
			`{"id":%q,"type":%q,"started_at":%q,"last_seen":%q}`,
			id, workerType, now.Add(-time.Minute).Format(time.RFC3339), lastSeen.Format(time.RFC3339),
		))
		if _, err := r.guardianVersions.Commit(guardian.Commit{
			LogicalPath: "/.workers/" + id + ".json",
			Content:     content,
			CommittedAt: 1,
		}); err != nil {
			t.Fatalf("commit %s: %v", id, err)
		}
	}
	commit("worker-live", "builder", now)
	commit("worker-stale", "docker", now.Add(-5*time.Minute))

	rec := httptest.NewRecorder()
	r.handlePipelineWorkers(rec, httptest.NewRequest("GET", "/api/pipelines/workers", nil))
	var got WorkerListData
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.Workers) != 1 || got.Workers[0].ID != "worker-live" || got.Workers[0].Status != "active" {
		t.Fatalf("workers = %+v", got.Workers)
	}
}

func TestDecodeGuardianKVSRecordName(t *testing.T) {
	path := "/.pipelines/demo.yml"
	name := guardianKVSRecordPath(path)
	decoded, ok := decodeGuardianKVSRecordName(trimRecordPrefix(name))
	if !ok || decoded != path {
		t.Fatalf("decode = %q, %v; want %q", decoded, ok, path)
	}
	if _, ok := decodeGuardianKVSRecordName("not-base64!!"); ok {
		t.Fatal("invalid record name accepted")
	}
}

func trimRecordPrefix(path string) string {
	if len(path) > len(guardianKVSRecordPrefix) {
		return path[len(guardianKVSRecordPrefix):]
	}
	return path
}

func TestPipelinesAPIWorkersRoute(t *testing.T) {
	r := newPipelineKVSTestRouter(t)
	now := time.Now().UTC()
	content := []byte(fmt.Sprintf(`{"id":"worker-route","type":"builder","last_seen":%q}`, now.Format(time.RFC3339)))
	if _, err := r.guardianVersions.Commit(guardian.Commit{
		LogicalPath: "/.workers/worker-route.json",
		Content:     content,
		CommittedAt: 1,
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	rec := httptest.NewRecorder()
	r.handlePipelinesAPI(rec, httptest.NewRequest("GET", "/api/pipelines/workers", nil))
	if rec.Code != 200 {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got WorkerListData
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.Workers) != 1 || got.Workers[0].ID != "worker-route" {
		t.Fatalf("workers = %+v", got.Workers)
	}
}
