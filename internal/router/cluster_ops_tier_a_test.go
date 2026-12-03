package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/workspacebundle"
	"google.golang.org/grpc"
)

// --- deletion ------------------------------------------------------------

func TestTierADeleteRepository(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b", "node-c")
	nodes[1].failWith("DeleteRepository", errors.New("node down"))
	nodes[2].deleteSuccessFalse = true

	cfg := DefaultRouterConfig()
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()

	// Hold a third node with no client to cover the nil-client branch.
	r.mu.Lock()
	r.nodes["node-nil"] = &nodeState{info: &pb.NodeInfo{NodeId: "node-nil", Healthy: true}, status: NodeActive}
	r.mu.Unlock()

	r.ingestedRepos["repo-1"] = &ingestedRepo{repoID: "github.com/acme/repo", filesCount: 7}

	resp, err := r.DeleteRepository(context.Background(), &pb.DeleteRepositoryRequest{StorageId: "repo-1"})
	if err != nil {
		t.Fatalf("DeleteRepository: %v", err)
	}
	if !resp.GetSuccess() || resp.GetFilesDeleted() != 4 {
		t.Fatalf("response = %+v", resp)
	}
	if !strings.Contains(resp.GetMessage(), "node errors") {
		t.Fatalf("expected node error summary, got %q", resp.GetMessage())
	}
	r.mu.RLock()
	_, tracked := r.ingestedRepos["repo-1"]
	r.mu.RUnlock()
	if tracked {
		t.Fatal("repository should be removed from memory")
	}

	// Unknown repository still runs node cleanup.
	resp, err = r.DeleteRepository(context.Background(), &pb.DeleteRepositoryRequest{StorageId: "ghost"})
	if err != nil || !resp.GetSuccess() {
		t.Fatalf("delete unknown: resp=%+v err=%v", resp, err)
	}
}

func TestTierADeleteRepositoryKVSPath(t *testing.T) {
	nodes := startTierANodes(t, "leader", "other")
	cfg := DefaultRouterConfig()
	r, byID, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	r.nodes["leader"].kvsStatus = &pb.KVSNodeStatus{Enabled: true, Healthy: true, Mode: "raft", Role: "leader", LeaderId: "leader"}

	r.ingestedRepos["guardian-system"] = &ingestedRepo{repoID: "guardian-system"}
	resp, err := r.DeleteRepository(context.Background(), &pb.DeleteRepositoryRequest{StorageId: "guardian-system"})
	if err != nil || !resp.GetSuccess() {
		t.Fatalf("kvs delete: resp=%+v err=%v", resp, err)
	}
	if len(byID["leader"].deletedRepos) != 1 {
		t.Fatalf("leader delete calls = %d, want 1", len(byID["leader"].deletedRepos))
	}
	if len(byID["other"].deletedRepos) != 0 {
		t.Fatalf("non-leader delete calls = %d, want 0", len(byID["other"].deletedRepos))
	}

	// Leader reports failure.
	byID["leader"].deleteSuccessFalse = true
	r.ingestedRepos["guardian-system"] = &ingestedRepo{repoID: "guardian-system"}
	resp, err = r.DeleteRepository(context.Background(), &pb.DeleteRepositoryRequest{StorageId: "guardian-system"})
	if err != nil || !resp.GetSuccess() {
		t.Fatalf("kvs delete failure: resp=%+v err=%v", resp, err)
	}

	// Non-KVS display paths have no KVS target.
	r.nodes["leader"].kvsStatus = nil
	if _, _, _, ok := r.deleteRepositoryFromKVSNode(context.Background(), "repo", "github.com/acme/repo"); ok {
		t.Fatal("expected no KVS target")
	}
}

func TestTierADeleteGuardianFileAndDirFromAllNodes(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	cfg := DefaultRouterConfig()
	r, byID, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()

	res, err := r.deleteGuardianFileFromAllNodes("guardian/repo", "intents/a.yaml")
	if err != nil {
		t.Fatalf("deleteGuardianFileFromAllNodes: %v", err)
	}
	if res["nodes_success"] != int64(2) {
		t.Fatalf("file delete result = %+v", res)
	}
	if len(byID["node-a"].deletedFiles) != 1 {
		t.Fatalf("deleted files on node-a = %d", len(byID["node-a"].deletedFiles))
	}

	res, err = r.deleteGuardianDirFromAllNodes("guardian/repo", "intents")
	if err != nil {
		t.Fatalf("deleteGuardianDirFromAllNodes: %v", err)
	}
	if res["files_deleted"] != int64(6) || res["dirs_deleted"] != int64(2) {
		t.Fatalf("dir delete result = %+v", res)
	}

	// Node errors are counted, and an empty guardian repo has no display path.
	nodes[0].failWith("DeleteFile", errors.New("boom"))
	res, err = r.deleteGuardianFileFromAllNodes("guardian/repo", "intents/b.yaml")
	if err != nil {
		t.Fatalf("file delete with error: %v", err)
	}
	if res["nodes_error"] != int64(1) || res["nodes_success"] != int64(1) {
		t.Fatalf("file delete error result = %+v", res)
	}

	// KVS-backed guardian-system deletes on the leader only.
	r.nodes["node-a"].kvsStatus = &pb.KVSNodeStatus{Enabled: true, Healthy: true, Mode: "raft", Role: "leader", LeaderId: "node-a"}
	r.ingestedRepos["gs"] = &ingestedRepo{repoID: "guardian-system"}
	res, err = r.deleteGuardianFileFromAllNodes("gs", "file.yaml")
	if err != nil {
		t.Fatalf("kvs file delete: %v", err)
	}
	if res["nodes_success"] != int64(1) {
		t.Fatalf("kvs file delete result = %+v", res)
	}
	res, err = r.deleteGuardianDirFromAllNodes("gs", "dir")
	if err != nil {
		t.Fatalf("kvs dir delete: %v", err)
	}
	if res["files_deleted"] != int64(3) || res["dirs_deleted"] != int64(1) {
		t.Fatalf("kvs dir delete result = %+v", res)
	}

	// KVS delete failure falls back to the node fan-out.
	r.nodes["node-a"].kvsStatus = nil
	nodes[0].fail = map[string]error{}
	res, err = r.deleteGuardianFileFromAllNodes("gs", "other.yaml")
	if err != nil {
		t.Fatalf("fallback file delete: %v", err)
	}
	_ = res
}

func TestTierADeleteGuardianFileHandlers(t *testing.T) {
	nodes := startTierANodes(t, "node-a")
	cfg := DefaultRouterConfig()
	cfg.GuardianStateDir = t.TempDir()
	r, _, cleanup := newTierANodeRouter(t, cfg, nodes...)
	defer cleanup()
	r.initPipeline(r.logger)

	// Unknown storage id.
	if _, err := r.DeleteGuardianFile(context.Background(), &pb.DeleteGuardianFileRequest{StorageId: "ghost"}); err == nil {
		t.Fatal("expected unknown guardian storage error")
	}
	if _, err := r.DeleteGuardianDirectory(context.Background(), &pb.DeleteGuardianDirectoryRequest{StorageId: "ghost"}); err == nil {
		t.Fatal("expected unknown guardian storage error")
	}

	// Non-guardian repository.
	r.ingestedRepos["plain"] = &ingestedRepo{repoID: "github.com/acme/repo"}
	if _, err := r.DeleteGuardianFile(context.Background(), &pb.DeleteGuardianFileRequest{StorageId: "plain"}); err == nil {
		t.Fatal("expected non-guardian error")
	}

	// Register a guardian principal allowed to mutate partition paths.
	if _, err := r.RegisterClient(guardianAdminContext(), &pb.RegisterClientRequest{
		ClientId:       "guardian-cli",
		GuardianConfig: &pb.GuardianConfig{BaseUrl: "http://guardian.local", AuthToken: "secret-token"},
	}); err != nil {
		t.Fatalf("register guardian client: %v", err)
	}

	// Guardian repository: create a file through the guardian API, then delete
	// it through the legacy handlers.
	guardianID := tierAStorageID("guardian/genomics")
	r.ingestedRepos[guardianID] = &ingestedRepo{repoID: "guardian/genomics"}
	if _, err := r.UpsertGuardianPaths(context.Background(), &pb.UpsertGuardianPathsRequest{
		GuardianToken: "secret-token",
		Writes: []*pb.GuardianPathWrite{{
			LogicalPath: "/partitions/genomics/intents/a.yaml",
			Content:     []byte("kind: Intent\n"),
		}},
	}); err != nil {
		t.Fatalf("upsert guardian file: %v", err)
	}

	resp, err := r.DeleteGuardianFile(context.Background(), &pb.DeleteGuardianFileRequest{
		StorageId: guardianID,
		FilePath:  "intents/a.yaml",
		Token:     "secret-token",
	})
	if err != nil {
		t.Fatalf("DeleteGuardianFile: %v", err)
	}
	if !resp.GetSuccess() {
		t.Fatalf("delete response = %+v", resp)
	}

	// Directory delete for a missing directory still succeeds (nothing to do).
	dirResp, err := r.DeleteGuardianDirectory(context.Background(), &pb.DeleteGuardianDirectoryRequest{
		StorageId: guardianID,
		DirPath:   "intents",
		Token:     "secret-token",
	})
	if err != nil {
		t.Fatalf("DeleteGuardianDirectory: %v", err)
	}
	if dirResp == nil {
		t.Fatal("expected a directory delete response")
	}
}

// --- workspace sync helpers ---------------------------------------------

func TestTierAWorkspaceResultMappings(t *testing.T) {
	probeCases := []struct {
		status pb.RepoSyncStatus
		want   pb.WorkspaceSyncRepositoryStatus
	}{
		{pb.RepoSyncStatus_REPO_SYNC_STATUS_UNCHANGED, pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_UNCHANGED},
		{pb.RepoSyncStatus_REPO_SYNC_STATUS_ADVANCED, pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_REFRESH_REQUIRED},
		{pb.RepoSyncStatus_REPO_SYNC_STATUS_DIVERGED, pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_CONFLICT},
		{pb.RepoSyncStatus_REPO_SYNC_STATUS_MISSING_BRANCH, pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_CONFLICT},
		{pb.RepoSyncStatus_REPO_SYNC_STATUS_AUTH_FAILED, pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_FAILED},
		{pb.RepoSyncStatus_REPO_SYNC_STATUS_TRANSIENT_ERROR, pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_FAILED},
		{pb.RepoSyncStatus_REPO_SYNC_STATUS_FAILED, pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_FAILED},
		{pb.RepoSyncStatus(99), pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_FAILED},
	}
	for _, tt := range probeCases {
		result := workspaceRepositoryResultFromProbe(&pb.RepoSyncProgress{
			Repository: &pb.WorkspaceRepositoryRef{StorageId: "s", DisplayPath: "p", RepoUrl: "u", Branch: "main", BaseCommit: "base"},
			Status:     tt.status,
		})
		if result.GetStatus() != tt.want {
			t.Errorf("probe %v => %v, want %v", tt.status, result.GetStatus(), tt.want)
		}
	}
	if got := workspaceRepositoryResultFromProbe(nil); got.GetStatus() != pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_FAILED {
		t.Errorf("nil probe => %v", got.GetStatus())
	}

	publishCases := []struct {
		status pb.RepoSyncStatus
		want   pb.WorkspaceSyncRepositoryStatus
	}{
		{pb.RepoSyncStatus_REPO_SYNC_STATUS_UNCHANGED, pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_UNCHANGED},
		{pb.RepoSyncStatus_REPO_SYNC_STATUS_PUBLISHED, pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_PUBLISHED},
		{pb.RepoSyncStatus_REPO_SYNC_STATUS_ROLLED_BACK, pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_ROLLED_BACK},
		{pb.RepoSyncStatus_REPO_SYNC_STATUS_CONFLICT, pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_CONFLICT},
		{pb.RepoSyncStatus_REPO_SYNC_STATUS_DIVERGED, pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_CONFLICT},
		{pb.RepoSyncStatus_REPO_SYNC_STATUS_MISSING_BRANCH, pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_CONFLICT},
		{pb.RepoSyncStatus_REPO_SYNC_STATUS_AUTH_FAILED, pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_FAILED},
		{pb.RepoSyncStatus(99), pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_FAILED},
	}
	for _, tt := range publishCases {
		result := workspaceRepositoryResultFromPublish(&pb.RepoSyncProgress{
			Repository: &pb.WorkspaceRepositoryRef{StorageId: "s", DisplayPath: "p", RepoUrl: "u", Branch: "main"},
			Status:     tt.status,
		}, "publish")
		if result.GetStatus() != tt.want {
			t.Errorf("publish %v => %v, want %v", tt.status, result.GetStatus(), tt.want)
		}
	}
	if got := workspaceRepositoryResultFromPublish(nil, "publish"); got.GetStatus() != pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_FAILED {
		t.Errorf("nil publish => %v", got.GetStatus())
	}

	// Summary accounting across every terminal status.
	job := &pb.WorkspaceSyncJob{Repositories: []*pb.WorkspaceSyncRepositoryResult{
		{Status: pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_UNCHANGED},
		{Status: pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_REFRESH_REQUIRED},
		{Status: pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_REFRESHED},
		{Status: pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_PUBLISHED},
		{Status: pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_ROLLED_BACK},
		{Status: pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_CONFLICT},
		{Status: pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_FAILED},
	}}
	updateWorkspaceSyncSummary(job)
	if job.Summary.GetRepositoriesTotal() != 7 ||
		job.Summary.GetRepositoriesSucceeded() != 3 ||
		job.Summary.GetRepositoriesRefreshed() != 1 ||
		job.Summary.GetRepositoriesPublished() != 1 ||
		job.Summary.GetRepositoriesConflicted() != 2 ||
		job.Summary.GetRepositoriesFailed() != 1 {
		t.Fatalf("summary = %+v", job.Summary)
	}

	eventCases := []struct {
		status pb.WorkspaceSyncRepositoryStatus
		want   pb.WorkspaceSyncEventType
	}{
		{pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_UNCHANGED, pb.WorkspaceSyncEventType_WORKSPACE_SYNC_EVENT_REPOSITORY_COMPLETED},
		{pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_REFRESH_REQUIRED, pb.WorkspaceSyncEventType_WORKSPACE_SYNC_EVENT_REPOSITORY_COMPLETED},
		{pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_CONFLICT, pb.WorkspaceSyncEventType_WORKSPACE_SYNC_EVENT_REPOSITORY_CONFLICTED},
		{pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_FAILED, pb.WorkspaceSyncEventType_WORKSPACE_SYNC_EVENT_REPOSITORY_FAILED},
	}
	for _, tt := range eventCases {
		if got := workspaceEventTypeForRepository(&pb.WorkspaceSyncRepositoryResult{Status: tt.status}); got != tt.want {
			t.Errorf("event for %v = %v, want %v", tt.status, got, tt.want)
		}
	}

	if workspaceSyncResultLabel(pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_SUCCEEDED) != "succeeded" ||
		workspaceSyncResultLabel(pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_CANCELLED) != "cancelled" ||
		workspaceSyncResultLabel(pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_FAILED) != "failed" {
		t.Error("unexpected result labels")
	}
	if workspaceSyncActionMetricLabel(pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_PUBLISH) != "publish" ||
		workspaceSyncActionMetricLabel(pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_REFRESH) != "refresh" ||
		workspaceSyncActionMetricLabel(pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH) != "source_push" ||
		workspaceSyncActionMetricLabel(pb.WorkspaceSyncAction(99)) != "unknown" {
		t.Error("unexpected action labels")
	}
	if workspaceSyncRepositoryMetricLabel(pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_UNCHANGED) != "unchanged" ||
		workspaceSyncRepositoryMetricLabel(pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_REFRESH_REQUIRED) != "refresh_required" ||
		workspaceSyncRepositoryMetricLabel(pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_REFRESHED) != "refreshed" ||
		workspaceSyncRepositoryMetricLabel(pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_PUBLISHED) != "published" ||
		workspaceSyncRepositoryMetricLabel(pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_CONFLICT) != "conflict" ||
		workspaceSyncRepositoryMetricLabel(pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_CANCELLED) != "cancelled" ||
		workspaceSyncRepositoryMetricLabel(pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_FAILED) != "failed" {
		t.Error("unexpected repository labels")
	}
	if got := pushStatusFromRepositoryResult(&pb.WorkspaceSyncRepositoryResult{Status: pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_PUBLISHED}); got != "pushed" {
		t.Errorf("push status = %q", got)
	}
	if got := pushStatusFromRepositoryResult(&pb.WorkspaceSyncRepositoryResult{Status: pb.WorkspaceSyncRepositoryStatus_WORKSPACE_SYNC_REPOSITORY_STATUS_CONFLICT}); got != "conflict" {
		t.Errorf("push status = %q", got)
	}
	if got := pushStatusFromRepositoryResult(&pb.WorkspaceSyncRepositoryResult{}); got != "failed" {
		t.Errorf("push status = %q", got)
	}
}

func TestTierAWorkspaceRefreshJobWithoutFetcher(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	entry := &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{
		JobId:  "job",
		Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_REFRESH,
		State:  pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_QUEUED,
	}}
	var events []*pb.WorkspaceSyncEvent
	err := r.runWorkspaceRefreshJob(context.Background(), entry, &pb.RefreshWorkspaceRequest{WorkspaceId: "ws"},
		func(ev *pb.WorkspaceSyncEvent) error { events = append(events, ev); return nil })
	if err != nil {
		t.Fatalf("runWorkspaceRefreshJob: %v", err)
	}
	if entry.snapshot().GetState() != pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_FAILED {
		t.Fatalf("state = %v, want FAILED", entry.snapshot().GetState())
	}
	if len(events) == 0 || events[0].GetEventType() != pb.WorkspaceSyncEventType_WORKSPACE_SYNC_EVENT_JOB_STARTED {
		t.Fatalf("expected a job-started event, got %+v", events)
	}
}

func TestTierAWorkspaceRefreshJobWithFetcher(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	fake := newTierAFakeFetcher(t)
	defer fake.close()
	attachTierAFetcher(t, r, fake)

	fake.probes = []*pb.RepoSyncProgress{
		{
			Repository: &pb.WorkspaceRepositoryRef{StorageId: "repo-1", DisplayPath: "src/repo-1", RepoUrl: "https://example.com/repo-1.git", Branch: "main", BaseCommit: "abc"},
			Status:     pb.RepoSyncStatus_REPO_SYNC_STATUS_UNCHANGED,
			Message:    "unchanged",
		},
		{
			Repository: &pb.WorkspaceRepositoryRef{StorageId: "repo-2", DisplayPath: "src/repo-2", RepoUrl: "https://example.com/repo-2.git", Branch: "main", BaseCommit: "def"},
			Status:     pb.RepoSyncStatus_REPO_SYNC_STATUS_DIVERGED,
			Message:    "diverged",
		},
	}

	entry := &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{
		JobId:  "job",
		Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_REFRESH,
		State:  pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_QUEUED,
	}}
	var events []*pb.WorkspaceSyncEvent
	err := r.runWorkspaceRefreshJob(context.Background(), entry, &pb.RefreshWorkspaceRequest{WorkspaceId: "ws"},
		func(ev *pb.WorkspaceSyncEvent) error { events = append(events, ev); return nil })
	if err != nil {
		t.Fatalf("runWorkspaceRefreshJob: %v", err)
	}
	if entry.snapshot().GetState() != pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_FAILED {
		t.Fatalf("state = %v, want FAILED due to conflict", entry.snapshot().GetState())
	}

	// Probe error path.
	fake.probeErr = errors.New("probe failed")
	entry = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "job2", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_REFRESH}}
	if err := r.runWorkspaceRefreshJob(context.Background(), entry, &pb.RefreshWorkspaceRequest{}, func(*pb.WorkspaceSyncEvent) error { return nil }); err != nil {
		t.Fatalf("probe error job: %v", err)
	}
	if entry.snapshot().GetState() != pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_FAILED {
		t.Fatalf("probe error state = %v", entry.snapshot().GetState())
	}

	// Send error propagates.
	fake.probeErr = nil
	entry = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "job3", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_REFRESH}}
	if err := r.runWorkspaceRefreshJob(context.Background(), entry, &pb.RefreshWorkspaceRequest{}, func(*pb.WorkspaceSyncEvent) error {
		return errors.New("client gone")
	}); err == nil {
		t.Fatal("expected send error")
	}
}

// --- workspace publish / push -------------------------------------------

func tierATestBundle() *workspacebundle.Bundle {
	return &workspacebundle.Bundle{
		WorkspaceID: "ws",
		Repositories: []workspacebundle.RepositoryBundle{{
			StorageID:   "repo-1",
			DisplayPath: "src/repo-1",
			RepoURL:     "https://example.com/repo-1.git",
			Branch:      "main",
			BaseCommit:  "abc",
			Operations: []workspacebundle.Operation{{
				Kind:    workspacebundle.OperationUpsert,
				Path:    "README.md",
				Content: []byte("x"),
			}},
		}},
	}
}

func tierATestCommitBundle() *workspacebundle.SourceCommitBundle {
	return &workspacebundle.SourceCommitBundle{
		WorkspaceID:   "ws",
		LogicalBranch: "feature/x",
		Commits: []workspacebundle.SourceCommit{{
			ID:      "local-1",
			Message: "msg",
			Repositories: []workspacebundle.SourceCommitRepository{{
				StorageID:   "repo-1",
				DisplayPath: "src/repo-1",
				RepoURL:     "https://example.com/repo-1.git",
				Branch:      "main",
				BaseCommit:  "abc",
				Operations: []workspacebundle.Operation{{
					Kind:    workspacebundle.OperationUpsert,
					Path:    "README.md",
					Content: []byte("x"),
				}},
			}},
		}},
	}
}

func TestTierARunWorkspacePublishJob(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	bundleEntry := &stagedWorkspaceBundle{
		bundleID:    "bundle-1",
		workspaceID: "ws",
		data:        []byte("bundle"),
		bundle:      tierATestBundle(),
		createdAt:   time.Now(),
		expiresAt:   time.Now().Add(time.Hour),
	}

	// Without a fetcher the job fails cleanly.
	entry := &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "job", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_PUBLISH}}
	var events []*pb.WorkspaceSyncEvent
	if err := r.runWorkspacePublishJob(context.Background(), entry, &pb.PublishWorkspaceRequest{BundleId: "bundle-1"}, bundleEntry,
		func(ev *pb.WorkspaceSyncEvent) error { events = append(events, ev); return nil }); err != nil {
		t.Fatalf("publish without fetcher: %v", err)
	}
	if entry.snapshot().GetState() != pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_FAILED {
		t.Fatalf("state = %v", entry.snapshot().GetState())
	}

	// With a fetcher, publish results drive the job state.
	fake := newTierAFakeFetcher(t)
	defer fake.close()
	attachTierAFetcher(t, r, fake)
	fake.publish = []*pb.RepoSyncProgress{
		{
			Repository: &pb.WorkspaceRepositoryRef{StorageId: "repo-1", DisplayPath: "src/repo-1", RepoUrl: "https://example.com/repo-1.git", Branch: "main"},
			Status:     pb.RepoSyncStatus_REPO_SYNC_STATUS_PUBLISHED,
			Message:    "published",
		},
		{
			Repository: &pb.WorkspaceRepositoryRef{StorageId: "repo-2", DisplayPath: "src/repo-2", RepoUrl: "https://example.com/repo-2.git", Branch: "main"},
			Status:     pb.RepoSyncStatus_REPO_SYNC_STATUS_CONFLICT,
			Message:    "conflict",
		},
	}

	entry = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "job2", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_PUBLISH}}
	events = nil
	if err := r.runWorkspacePublishJob(context.Background(), entry, &pb.PublishWorkspaceRequest{BundleId: "bundle-1"}, bundleEntry,
		func(ev *pb.WorkspaceSyncEvent) error { events = append(events, ev); return nil }); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if entry.snapshot().GetState() != pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_FAILED {
		t.Fatalf("state = %v, want FAILED", entry.snapshot().GetState())
	}

	// Stage failure is reported.
	fake.publish = nil
	r2 := NewRouter(DefaultRouterConfig(), nil)
	defer r2.Close()
	fake2 := newTierAFakeFetcher(t)
	defer fake2.close()
	attachTierAFetcher(t, r2, fake2)
	fake2.mu.Lock()
	// Force StageWorkspaceBundle to fail by stopping the server.
	fake2.server.Stop()
	fake2.mu.Unlock()
	entry = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "job3", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_PUBLISH}}
	if err := r2.runWorkspacePublishJob(context.Background(), entry, &pb.PublishWorkspaceRequest{BundleId: "bundle-1"}, bundleEntry,
		func(*pb.WorkspaceSyncEvent) error { return nil }); err != nil {
		t.Fatalf("stage failure: %v", err)
	}
	if entry.snapshot().GetState() != pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_FAILED {
		t.Fatalf("stage failure state = %v", entry.snapshot().GetState())
	}
}

func TestTierARunWorkspaceCommitPushJob(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	bundleEntry := &stagedWorkspaceBundle{
		bundleID:     "bundle-1",
		workspaceID:  "ws",
		data:         []byte("bundle"),
		commitBundle: tierATestCommitBundle(),
		createdAt:    time.Now(),
		expiresAt:    time.Now().Add(time.Hour),
	}

	// Without a fetcher the job fails cleanly.
	entry := &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "job", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH}}
	if err := r.runWorkspaceCommitPushJob(context.Background(), entry, &pb.PushWorkspaceCommitsRequest{BundleId: "bundle-1"}, "feature/x", bundleEntry,
		func(*pb.WorkspaceSyncEvent) error { return nil }); err != nil {
		t.Fatalf("push without fetcher: %v", err)
	}
	if entry.snapshot().GetState() != pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_FAILED {
		t.Fatalf("state = %v", entry.snapshot().GetState())
	}

	fake := newTierAFakeFetcher(t)
	defer fake.close()
	attachTierAFetcher(t, r, fake)
	fake.commit = []*pb.RepoSyncProgress{
		{
			Repository:   &pb.WorkspaceRepositoryRef{StorageId: "repo-1", DisplayPath: "src/repo-1", RepoUrl: "https://example.com/repo-1.git", Branch: "main"},
			Status:       pb.RepoSyncStatus_REPO_SYNC_STATUS_PUBLISHED,
			TargetBranch: "feature/x",
			Message:      "pushed",
		},
		{
			Repository: &pb.WorkspaceRepositoryRef{StorageId: "repo-2", DisplayPath: "src/repo-2", RepoUrl: "https://example.com/repo-2.git", Branch: "main"},
			Status:     pb.RepoSyncStatus_REPO_SYNC_STATUS_ROLLED_BACK,
			Message:    "rolled back",
		},
	}
	entry = &workspaceSyncJobEntry{job: &pb.WorkspaceSyncJob{JobId: "job2", Action: pb.WorkspaceSyncAction_WORKSPACE_SYNC_ACTION_SOURCE_PUSH}}
	if err := r.runWorkspaceCommitPushJob(context.Background(), entry, &pb.PushWorkspaceCommitsRequest{BundleId: "bundle-1"}, "feature/x", bundleEntry,
		func(*pb.WorkspaceSyncEvent) error { return nil }); err != nil {
		t.Fatalf("push: %v", err)
	}
	if entry.snapshot().GetState() != pb.WorkspaceSyncState_WORKSPACE_SYNC_STATE_FAILED {
		t.Fatalf("state = %v, want FAILED", entry.snapshot().GetState())
	}
}

func tierAEventStream(ctx context.Context) *tierAEventStreamImpl {
	return &tierAEventStreamImpl{ctx: ctx}
}

type tierAEventStreamImpl struct {
	grpc.ServerStream
	ctx     context.Context
	sent    []*pb.WorkspaceSyncEvent
	sendErr error
}

func (s *tierAEventStreamImpl) Send(ev *pb.WorkspaceSyncEvent) error {
	if s.sendErr != nil {
		return s.sendErr
	}
	s.sent = append(s.sent, ev)
	return nil
}

func (s *tierAEventStreamImpl) Context() context.Context { return s.ctx }

func TestTierAPublishWorkspaceErrors(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	if err := r.PublishWorkspace(&pb.PublishWorkspaceRequest{BundleId: "ghost"}, tierAEventStream(context.Background())); err == nil {
		t.Fatal("expected missing bundle error")
	}

	r.workspaceBundles["bundle-1"] = &stagedWorkspaceBundle{
		bundleID: "bundle-1", workspaceID: "ws", bundle: tierATestBundle(),
		createdAt: time.Now(), expiresAt: time.Now().Add(time.Hour),
	}
	if err := r.PublishWorkspace(&pb.PublishWorkspaceRequest{BundleId: "bundle-1", WorkspaceId: "other"}, tierAEventStream(context.Background())); err == nil {
		t.Fatal("expected workspace mismatch error")
	}

	// Expired bundles are pruned and reported missing.
	r.workspaceBundles["expired"] = &stagedWorkspaceBundle{
		bundleID: "expired", workspaceID: "ws", bundle: tierATestBundle(),
		createdAt: time.Now().Add(-2 * time.Hour), expiresAt: time.Now().Add(-time.Hour),
	}
	if err := r.PublishWorkspace(&pb.PublishWorkspaceRequest{BundleId: "expired"}, tierAEventStream(context.Background())); err == nil {
		t.Fatal("expected expired bundle error")
	}
	if r.getWorkspaceBundle("expired") != nil {
		t.Fatal("expected expired bundle to be pruned")
	}
}

func TestTierAPushWorkspaceCommitsErrors(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	if err := r.PushWorkspaceCommits(&pb.PushWorkspaceCommitsRequest{BundleId: "ghost"}, tierAEventStream(context.Background())); err == nil {
		t.Fatal("expected missing bundle error")
	}

	// A publish bundle is not a commit bundle.
	r.workspaceBundles["publish"] = &stagedWorkspaceBundle{
		bundleID: "publish", workspaceID: "ws", bundle: tierATestBundle(),
		createdAt: time.Now(), expiresAt: time.Now().Add(time.Hour),
	}
	if err := r.PushWorkspaceCommits(&pb.PushWorkspaceCommitsRequest{BundleId: "publish"}, tierAEventStream(context.Background())); err == nil {
		t.Fatal("expected commit bundle error")
	}

	r.workspaceBundles["commit"] = &stagedWorkspaceBundle{
		bundleID: "commit", workspaceID: "ws", commitBundle: tierATestCommitBundle(),
		createdAt: time.Now(), expiresAt: time.Now().Add(time.Hour),
	}
	if err := r.PushWorkspaceCommits(&pb.PushWorkspaceCommitsRequest{BundleId: "commit", LogicalBranch: "other"}, tierAEventStream(context.Background())); err == nil {
		t.Fatal("expected logical branch mismatch error")
	}

	// Policy gate denial (enabled without a loaded config denies).
	r.config.PolicyGateEnabled = true
	stream := tierAEventStream(context.Background())
	if err := r.PushWorkspaceCommits(&pb.PushWorkspaceCommitsRequest{BundleId: "commit"}, stream); err != nil {
		t.Fatalf("policy denial: %v", err)
	}
	if len(stream.sent) != 1 || !strings.Contains(stream.sent[0].GetMessage(), "denied") {
		t.Fatalf("policy denial events = %+v", stream.sent)
	}

	// Ownership gate denial (enabled without a resolver fails closed for a
	// direct push, i.e. one with no logical review branch).
	r.config.PolicyGateEnabled = false
	r.config.OwnershipGateEnabled = true
	directBundle := tierATestCommitBundle()
	directBundle.LogicalBranch = ""
	r.workspaceBundles["direct"] = &stagedWorkspaceBundle{
		bundleID: "direct", workspaceID: "ws", commitBundle: directBundle,
		createdAt: time.Now(), expiresAt: time.Now().Add(time.Hour),
	}
	stream = tierAEventStream(context.Background())
	if err := r.PushWorkspaceCommits(&pb.PushWorkspaceCommitsRequest{BundleId: "direct"}, stream); err != nil {
		t.Fatalf("ownership denial: %v", err)
	}
	if len(stream.sent) != 1 || !strings.Contains(stream.sent[0].GetMessage(), "ownership") {
		t.Fatalf("ownership denial events = %+v", stream.sent)
	}
}

func TestTierAUploadWorkspaceBundles(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()

	// Empty upload.
	empty := &tierAChunkStream{ctx: context.Background()}
	if err := r.UploadWorkspaceBundle(empty); err == nil {
		t.Fatal("expected empty bundle error")
	}

	// Invalid JSON.
	bad := &tierAChunkStream{ctx: context.Background(), chunks: []*pb.WorkspaceBundleChunk{{Data: []byte("not json")}}}
	if err := r.UploadWorkspaceBundle(bad); err == nil {
		t.Fatal("expected parse error")
	}

	// Workspace id changes mid-stream.
	change := &tierAChunkStream{ctx: context.Background(), chunks: []*pb.WorkspaceBundleChunk{
		{WorkspaceId: "a", Data: []byte("x")},
		{WorkspaceId: "b", Data: []byte("y")},
	}}
	if err := r.UploadWorkspaceBundle(change); err == nil {
		t.Fatal("expected workspace change error")
	}

	// Workspace id mismatch with the bundle.
	bundleBytes, err := json.Marshal(tierATestBundle())
	if err != nil {
		t.Fatalf("marshal bundle: %v", err)
	}
	mismatch := &tierAChunkStream{ctx: context.Background(), chunks: []*pb.WorkspaceBundleChunk{{WorkspaceId: "other", Data: bundleBytes}}}
	if err := r.UploadWorkspaceBundle(mismatch); err == nil {
		t.Fatal("expected workspace mismatch error")
	}

	// Success.
	ok := &tierAChunkStream{ctx: context.Background(), chunks: []*pb.WorkspaceBundleChunk{{Data: bundleBytes}}}
	if err := r.UploadWorkspaceBundle(ok); err != nil {
		t.Fatalf("upload bundle: %v", err)
	}
	if ok.resp == nil || ok.resp.GetBundleId() == "" || ok.resp.GetRepositoryCount() != 1 {
		t.Fatalf("upload response = %+v", ok.resp)
	}

	// Commit bundle: empty and success.
	emptyCommit := &tierAChunkStream{ctx: context.Background()}
	if err := r.UploadWorkspaceCommitBundle(emptyCommit); err == nil {
		t.Fatal("expected empty commit bundle error")
	}
	commitBytes, err := json.Marshal(tierATestCommitBundle())
	if err != nil {
		t.Fatalf("marshal commit bundle: %v", err)
	}
	commit := &tierAChunkStream{ctx: context.Background(), chunks: []*pb.WorkspaceBundleChunk{{Data: commitBytes}}}
	if err := r.UploadWorkspaceCommitBundle(commit); err != nil {
		t.Fatalf("upload commit bundle: %v", err)
	}
	if commit.resp == nil || commit.resp.GetBundleId() == "" {
		t.Fatalf("commit upload response = %+v", commit.resp)
	}
}

type tierAChunkStream struct {
	grpc.ServerStream
	ctx     context.Context
	chunks  []*pb.WorkspaceBundleChunk
	idx     int
	recvErr error
	resp    *pb.UploadWorkspaceBundleResponse
}

func (s *tierAChunkStream) Recv() (*pb.WorkspaceBundleChunk, error) {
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

func (s *tierAChunkStream) SendAndClose(resp *pb.UploadWorkspaceBundleResponse) error {
	s.resp = resp
	return nil
}

func (s *tierAChunkStream) Context() context.Context { return s.ctx }
