package fuse

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/pmezard/go-difflib/difflib"
	pb "github.com/radryc/monofs/api/proto"
)

// absentBackendClient reports every backend path as missing so WorkspaceFS
// falls through to overlay-only state in move tests.
type absentBackendClient struct{ *mockClient }

func (c *absentBackendClient) GetAttr(ctx context.Context, path string) (*pb.GetAttrResponse, error) {
	return &pb.GetAttrResponse{Found: false}, nil
}

func socketAction(t *testing.T, h *SessionSocketHandler, name string, req SessionRequest) SessionResponse {
	t.Helper()
	action, ok := h.resolveAction(name)
	if !ok {
		t.Fatalf("unknown action %q", name)
	}
	return action(&req)
}

func TestKegRestoreUnstageUndo(t *testing.T) {
	handler, sessionMgr := newVirtualMonorepoSessionHandler(t)
	const path = "github.com/acme/monofs/newfile.go"
	writeTrackedSessionFile(t, sessionMgr, path, "package main\n", ChangeCreate)

	// add -> unstage -> restore
	if resp := socketAction(t, handler, "add", SessionRequest{Paths: []string{path}}); !resp.Success {
		t.Fatalf("add: %s", resp.Error)
	}
	if _, found, _ := sessionMgr.GetStagedEntry(path); !found {
		t.Fatal("expected staged entry after add")
	}
	if resp := socketAction(t, handler, "unstage", SessionRequest{Paths: []string{path}}); !resp.Success {
		t.Fatalf("unstage: %s", resp.Error)
	}
	if _, found, _ := sessionMgr.GetStagedEntry(path); found {
		t.Fatal("expected staged entry removed after unstage")
	}
	if resp := socketAction(t, handler, "restore", SessionRequest{Paths: []string{path}}); !resp.Success {
		t.Fatalf("restore: %s", resp.Error)
	}
	if sessionMgr.HasLocalOverride(path) {
		t.Fatal("expected overlay entry removed after restore")
	}
	localPath, _ := sessionMgr.GetLocalPath(path)
	if _, err := os.Stat(localPath); !os.IsNotExist(err) {
		t.Fatalf("expected local file removed after restore, err=%v", err)
	}

	// undo restore -> file back (unstaged)
	if resp := socketAction(t, handler, "undo", SessionRequest{}); !resp.Success {
		t.Fatalf("undo restore: %s", resp.Error)
	}
	if !sessionMgr.HasLocalOverride(path) {
		t.Fatal("expected overlay entry restored by undo")
	}
	if content, err := os.ReadFile(localPath); err != nil || string(content) != "package main\n" {
		t.Fatalf("restored content = %q, err=%v", string(content), err)
	}
	if _, found, _ := sessionMgr.GetStagedEntry(path); found {
		t.Fatal("unstaged state should not be staged after undoing restore")
	}

	// undo unstage -> staged again
	if resp := socketAction(t, handler, "undo", SessionRequest{}); !resp.Success {
		t.Fatalf("undo unstage: %s", resp.Error)
	}
	if _, found, _ := sessionMgr.GetStagedEntry(path); !found {
		t.Fatal("expected staged entry restored by undo")
	}

	// undo add -> file returns to unstaged state
	if resp := socketAction(t, handler, "undo", SessionRequest{}); !resp.Success {
		t.Fatalf("undo add: %s", resp.Error)
	}
	if !sessionMgr.HasLocalOverride(path) {
		t.Fatal("expected overlay entry present after undoing add")
	}
	if _, found, _ := sessionMgr.GetStagedEntry(path); found {
		t.Fatal("expected staged entry removed after undoing add")
	}
}

func TestKegRestoreDeletedPath(t *testing.T) {
	handler, sessionMgr := newVirtualMonorepoSessionHandler(t)
	const path = "github.com/acme/monofs/deleted.go"
	if err := sessionMgr.TrackChange(ChangeDelete, path, ""); err != nil {
		t.Fatalf("TrackChange delete: %v", err)
	}
	if !sessionMgr.IsDeleted(path) {
		t.Fatal("expected delete marker")
	}
	if resp := socketAction(t, handler, "restore", SessionRequest{Paths: []string{path}}); !resp.Success {
		t.Fatalf("restore: %s", resp.Error)
	}
	if sessionMgr.IsDeleted(path) {
		t.Fatal("expected delete marker removed")
	}
	if resp := socketAction(t, handler, "undo", SessionRequest{}); !resp.Success {
		t.Fatalf("undo: %s", resp.Error)
	}
	if !sessionMgr.IsDeleted(path) {
		t.Fatal("expected delete marker restored by undo")
	}
}

func TestKegMoveFileAndUndo(t *testing.T) {
	handler, sessionMgr := newVirtualMonorepoSessionHandler(t)
	handler.fs = NewWorkspaceFS(&absentBackendClient{mockClient: &mockClient{workspaceRepos: testWorkspaceRepositories()}}, sessionMgr, handler.rootNode.WorkspaceManifest(), testLogger())
	const src = "github.com/acme/monofs/old.go"
	const dst = "github.com/acme/monofs/new.go"
	writeTrackedSessionFile(t, sessionMgr, src, "package main\n", ChangeCreate)

	resp := socketAction(t, handler, "mv", SessionRequest{Path: src, Target: dst})
	if !resp.Success {
		t.Fatalf("mv: %s", resp.Error)
	}
	dstLocal, _ := sessionMgr.GetLocalPath(dst)
	content, err := os.ReadFile(dstLocal)
	if err != nil || string(content) != "package main\n" {
		t.Fatalf("moved content = %q, err=%v", string(content), err)
	}
	srcLocal, _ := sessionMgr.GetLocalPath(src)
	if _, err := os.Stat(srcLocal); !os.IsNotExist(err) {
		t.Fatalf("expected source removed, err=%v", err)
	}
	if sessionMgr.HasLocalOverride(src) {
		t.Fatal("expected source overlay entry gone")
	}

	if resp := socketAction(t, handler, "undo", SessionRequest{}); !resp.Success {
		t.Fatalf("undo mv: %s", resp.Error)
	}
	if !sessionMgr.HasLocalOverride(src) {
		t.Fatal("expected source restored by undo")
	}
	if sessionMgr.HasLocalOverride(dst) {
		t.Fatal("expected destination removed by undo")
	}
}

func TestKegStagedDiffUsesStagedSnapshot(t *testing.T) {
	handler, sessionMgr := newVirtualMonorepoSessionHandler(t)
	const path = "github.com/acme/monofs/main.go"
	handler.diffReader = DiffReaderFunc(func(ctx context.Context, p string) ([]byte, error) {
		if p == path {
			return []byte("line1\nline2\n"), nil
		}
		return nil, os.ErrNotExist
	})
	writeTrackedSessionFile(t, sessionMgr, path, "line1\nSTAGED\n", ChangeModify)
	if resp := socketAction(t, handler, "add", SessionRequest{Paths: []string{path}}); !resp.Success {
		t.Fatalf("add: %s", resp.Error)
	}
	// Modify working copy after staging.
	localPath, _ := sessionMgr.GetLocalPath(path)
	if err := os.WriteFile(localPath, []byte("line1\nWORKING\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := sessionMgr.TrackChange(ChangeModify, path, ""); err != nil {
		t.Fatal(err)
	}
	resp := socketAction(t, handler, "diff", SessionRequest{Staged: true})
	if !resp.Success {
		t.Fatalf("staged diff: %s", resp.Error)
	}
	if len(resp.DiffData) != 1 {
		t.Fatalf("DiffData = %+v", resp.DiffData)
	}
	if !strings.Contains(resp.DiffData[0].Diff, "+STAGED") || strings.Contains(resp.DiffData[0].Diff, "WORKING") {
		t.Fatalf("staged diff should show staged snapshot only: %s", resp.DiffData[0].Diff)
	}
	// Sanity check unified diff format.
	if _, err := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{}); err != nil {
		t.Fatal(err)
	}
}

func TestKegAmendAndUndo(t *testing.T) {
	handler, sessionMgr := newVirtualMonorepoSessionHandler(t)
	handler.commitMgr = NewCommitManager(sessionMgr, &mockClient{workspaceRepos: testWorkspaceRepositories()}, testLogger())
	handler.commitMgr.SetWorkspaceManifest(handler.rootNode.WorkspaceManifest())
	handler.commitMgr.SetPrincipalID("principal-test")
	const first = "github.com/acme/monofs/main.go"
	writeTrackedSessionFile(t, sessionMgr, first, "package main\n", ChangeModify)
	if resp := socketAction(t, handler, "add", SessionRequest{Paths: []string{first}}); !resp.Success {
		t.Fatalf("add: %s", resp.Error)
	}
	if resp := socketAction(t, handler, "commit", SessionRequest{LogicalCommitMessage: "first"}); !resp.Success {
		t.Fatalf("commit: %s", resp.Error)
	}
	commits, _ := sessionMgr.ListLocalVirtualCommits()
	if len(commits) != 1 {
		t.Fatalf("commits = %d, want 1", len(commits))
	}
	commitID := commits[0].ID
	if len(commits[0].Repositories) != 1 || len(commits[0].Repositories[0].Operations) != 1 {
		t.Fatalf("initial commit = %+v", commits[0])
	}

	const extra = "github.com/acme/monofs/extra.go"
	writeTrackedSessionFile(t, sessionMgr, extra, "package main\nconst Extra = 1\n", ChangeCreate)
	if resp := socketAction(t, handler, "add", SessionRequest{Paths: []string{extra}}); !resp.Success {
		t.Fatalf("add extra: %s", resp.Error)
	}
	if resp := socketAction(t, handler, "amend", SessionRequest{LogicalCommitMessage: "first amended"}); !resp.Success {
		t.Fatalf("amend: %s", resp.Error)
	}
	showResp := socketAction(t, handler, "show", SessionRequest{CommitID: commitID})
	if !showResp.Success || showResp.ShowData == nil || showResp.ShowData.Message != "first amended" {
		t.Fatalf("show after amend = %+v", showResp)
	}
	if len(showResp.ShowData.Repositories) != 1 || len(showResp.ShowData.Repositories[0].Operations) != 2 {
		t.Fatalf("show repositories = %+v", showResp.ShowData.Repositories)
	}
	commits, _ = sessionMgr.ListLocalVirtualCommits()
	if len(commits) != 1 || commits[0].ID != commitID {
		t.Fatalf("commit after amend = %+v", commits)
	}
	if commits[0].Message != "first amended" {
		t.Fatalf("message = %q", commits[0].Message)
	}
	totalOps := 0
	for _, repo := range commits[0].Repositories {
		totalOps += len(repo.Operations)
	}
	if totalOps != 2 {
		t.Fatalf("operations after amend = %d, want 2 (%+v)", totalOps, commits[0].Repositories)
	}
	if staged, _ := sessionMgr.ListStagedEntries(); len(staged) != 0 {
		t.Fatalf("staged entries after amend = %+v", staged)
	}

	// Undo amend restores original commit message/operations and staged extra.
	if resp := socketAction(t, handler, "undo", SessionRequest{}); !resp.Success {
		t.Fatalf("undo amend: %s", resp.Error)
	}
	commits, _ = sessionMgr.ListLocalVirtualCommits()
	if len(commits) != 1 || commits[0].Message != "first" {
		t.Fatalf("commit after undo amend = %+v", commits)
	}
	totalOps = 0
	for _, repo := range commits[0].Repositories {
		totalOps += len(repo.Operations)
	}
	if totalOps != 1 {
		t.Fatalf("operations after undo amend = %d, want 1", totalOps)
	}
	staged, _ := sessionMgr.ListStagedEntries()
	if len(staged) != 1 || staged[0].Path != extra {
		t.Fatalf("staged after undo amend = %+v", staged)
	}

	// Op log contains the recorded entries (newest first).
	logResp := handler.handleKegOpLog()
	if !logResp.Success || len(logResp.OperationList) < 3 {
		t.Fatalf("oplog = %+v", logResp)
	}
}

func TestKegLightBranchesCarryAndShelve(t *testing.T) {
	handler, sessionMgr := newVirtualMonorepoSessionHandler(t)
	handler.commitMgr = NewCommitManager(sessionMgr, &mockClient{workspaceRepos: testWorkspaceRepositories()}, testLogger())
	handler.commitMgr.SetWorkspaceManifest(handler.rootNode.WorkspaceManifest())
	handler.commitMgr.SetPrincipalID("principal-test")

	const basePath = "github.com/acme/monofs/main.go"
	writeTrackedSessionFile(t, sessionMgr, basePath, "package main\n", ChangeModify)
	if resp := socketAction(t, handler, "add", SessionRequest{Paths: []string{basePath}}); !resp.Success {
		t.Fatalf("add: %s", resp.Error)
	}
	if resp := socketAction(t, handler, "commit", SessionRequest{LogicalCommitMessage: "base"}); !resp.Success {
		t.Fatalf("commit: %s", resp.Error)
	}

	// Create a named branch at current state without switching.
	if resp := socketAction(t, handler, "branch", SessionRequest{BranchOp: "keg-create", BranchName: "feature"}); !resp.Success {
		t.Fatalf("branch create: %s", resp.Error)
	}
	cur, _, _ := sessionMgr.GetCurrentLogicalBranch()
	if cur != "" {
		t.Fatalf("current branch after keg-create = %q, want implicit main", cur)
	}
	listResp := socketAction(t, handler, "branch", SessionRequest{BranchOp: "keg-list"})
	if !listResp.Success || len(listResp.BranchList) < 2 {
		t.Fatalf("branch list = %+v", listResp)
	}

	// Switch to feature.
	if resp := socketAction(t, handler, "branch", SessionRequest{BranchOp: "keg-switch", BranchName: "feature"}); !resp.Success {
		t.Fatalf("switch feature: %s", resp.Error)
	}
	cur, _, _ = sessionMgr.GetCurrentLogicalBranch()
	if cur != "feature" {
		t.Fatalf("current branch = %q, want feature", cur)
	}
	baseLocal, _ := sessionMgr.GetLocalPath(basePath)
	if content, err := os.ReadFile(baseLocal); err != nil || string(content) != "package main\n" {
		t.Fatalf("feature content = %q, err=%v", string(content), err)
	}

	// Uncommitted change on feature.
	const featurePath = "github.com/acme/monofs/feature.go"
	writeTrackedSessionFile(t, sessionMgr, featurePath, "package main\n// feature\n", ChangeCreate)
	if resp := socketAction(t, handler, "add", SessionRequest{Paths: []string{featurePath}}); !resp.Success {
		t.Fatalf("add feature: %s", resp.Error)
	}

	// Switch back to main: safe dirty change carries over.
	if resp := socketAction(t, handler, "branch", SessionRequest{BranchOp: "keg-switch", BranchName: "main"}); !resp.Success {
		t.Fatalf("switch main: %s", resp.Error)
	}
	cur, _, _ = sessionMgr.GetCurrentLogicalBranch()
	if cur != "main" {
		t.Fatalf("current branch = %q, want main", cur)
	}
	if _, _, err := sessionMgr.GetStagedEntry(featurePath); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := sessionMgr.GetStagedEntry(featurePath); !found {
		t.Fatal("expected carried staged change on main")
	}

	// Shelve the carried change and verify working state is clean.
	if resp := socketAction(t, handler, "shelve", SessionRequest{ShelfName: "exp"}); !resp.Success {
		t.Fatalf("shelve: %s", resp.Error)
	}
	if sessionMgr.HasLocalOverride(featurePath) {
		t.Fatal("expected feature file removed from working overlay after shelve")
	}
	if len(sessionMgr.GetChanges()) != 0 {
		t.Fatalf("expected clean working changes after shelve, got %+v", sessionMgr.GetChanges())
	}

	// Unshelve restores it.
	if resp := socketAction(t, handler, "unshelve", SessionRequest{ShelfName: "exp"}); !resp.Success {
		t.Fatalf("unshelve: %s", resp.Error)
	}
	if !sessionMgr.HasLocalOverride(featurePath) {
		t.Fatal("expected feature file restored by unshelve")
	}

	// Commit on main, then switching to feature should refuse conflicting dirty
	// changes when feature also touches the same path.
	if resp := socketAction(t, handler, "commit", SessionRequest{LogicalCommitMessage: "main work"}); !resp.Success {
		t.Fatalf("commit main work: %s", resp.Error)
	}
	// feature branch snapshot does not include featurePath; create a conflicting
	// file on feature and commit it there, then edit on main to trigger refusal.
	if resp := socketAction(t, handler, "branch", SessionRequest{BranchOp: "keg-switch", BranchName: "feature"}); !resp.Success {
		t.Fatalf("switch feature again: %s", resp.Error)
	}
	writeTrackedSessionFile(t, sessionMgr, "github.com/acme/monofs/conflict.go", "feature content\n", ChangeCreate)
	if resp := socketAction(t, handler, "add", SessionRequest{Paths: []string{"github.com/acme/monofs/conflict.go"}}); !resp.Success {
		t.Fatalf("add conflict feature: %s", resp.Error)
	}
	if resp := socketAction(t, handler, "commit", SessionRequest{LogicalCommitMessage: "feature commit"}); !resp.Success {
		t.Fatalf("commit feature: %s", resp.Error)
	}
	if resp := socketAction(t, handler, "branch", SessionRequest{BranchOp: "keg-switch", BranchName: "main"}); !resp.Success {
		t.Fatalf("switch main after feature commit: %s", resp.Error)
	}
	writeTrackedSessionFile(t, sessionMgr, "github.com/acme/monofs/conflict.go", "main dirty content\n", ChangeCreate)
	if resp := socketAction(t, handler, "branch", SessionRequest{BranchOp: "keg-switch", BranchName: "feature"}); resp.Success {
		t.Fatal("expected switch to refuse overlapping uncommitted change")
	} else if !strings.Contains(resp.Error, "shelve") {
		t.Fatalf("unexpected refusal error: %s", resp.Error)
	}
}

func TestKegBranchDeleteAndSwitchCreate(t *testing.T) {
	handler, sessionMgr := newVirtualMonorepoSessionHandler(t)
	writeTrackedSessionFile(t, sessionMgr, "github.com/acme/monofs/a.go", "package main\n", ChangeCreate)

	// switch -c creates and switches, preserving current working files.
	if resp := socketAction(t, handler, "branch", SessionRequest{BranchOp: "keg-switch-create", BranchName: "try"}); !resp.Success {
		t.Fatalf("switch-create: %s", resp.Error)
	}
	cur, _, _ := sessionMgr.GetCurrentLogicalBranch()
	if cur != "try" {
		t.Fatalf("current branch = %q, want try", cur)
	}
	if !sessionMgr.HasLocalOverride("github.com/acme/monofs/a.go") {
		t.Fatal("expected working file preserved on switch-create")
	}
	if resp := socketAction(t, handler, "branch", SessionRequest{BranchOp: "keg-switch-create", BranchName: "other"}); !resp.Success {
		t.Fatalf("second switch-create: %s", resp.Error)
	}
	if resp := socketAction(t, handler, "branch", SessionRequest{BranchOp: "keg-delete", BranchName: "try"}); !resp.Success {
		t.Fatalf("delete try: %s", resp.Error)
	}
	if _, found, _ := sessionMgr.GetKegBranch("try"); found {
		t.Fatal("expected branch record deleted")
	}
	if resp := socketAction(t, handler, "branch", SessionRequest{BranchOp: "keg-delete", BranchName: "other"}); resp.Success {
		t.Fatal("expected deleting current branch to fail")
	}
}

func TestKegStatusAndCommitScopedByPath(t *testing.T) {
	handler, sessionMgr := newVirtualMonorepoSessionHandler(t)
	const repoA = "github.com/acme/monofs/a.go"
	const repoB = "github.com/acme/guardian/b.go"
	writeTrackedSessionFile(t, sessionMgr, repoA, "package main\n", ChangeModify)
	writeTrackedSessionFile(t, sessionMgr, repoB, "package guardian\n", ChangeCreate)

	// Scoped status shows only the requested repo.
	resp := socketAction(t, handler, "status", SessionRequest{PathPrefix: "github.com/acme/monofs"})
	if !resp.Success {
		t.Fatalf("scoped status: %s", resp.Error)
	}
	if len(resp.ChangeList) != 1 || resp.ChangeList[0].Path != repoA {
		t.Fatalf("scoped ChangeList = %+v, want only %s", resp.ChangeList, repoA)
	}

	// Stage both, then commit only the scoped repo.
	if r := socketAction(t, handler, "add", SessionRequest{Paths: []string{repoA, repoB}}); !r.Success {
		t.Fatalf("add: %s", r.Error)
	}
	handler.commitMgr = NewCommitManager(sessionMgr, &mockClient{workspaceRepos: testWorkspaceRepositories()}, testLogger())
	handler.commitMgr.SetWorkspaceManifest(handler.rootNode.WorkspaceManifest())
	handler.commitMgr.SetPrincipalID("principal-test")
	cr := socketAction(t, handler, "commit", SessionRequest{LogicalCommitMessage: "scoped", PathPrefix: "github.com/acme/monofs"})
	if !cr.Success {
		t.Fatalf("scoped commit: %s", cr.Error)
	}
	commits, _ := sessionMgr.ListLocalVirtualCommits()
	if len(commits) != 1 {
		t.Fatalf("commits = %d, want 1", len(commits))
	}
	totalOps := 0
	for _, repo := range commits[0].Repositories {
		totalOps += len(repo.Operations)
	}
	if totalOps != 1 {
		t.Fatalf("commit ops = %d, want 1 (%+v)", totalOps, commits[0].Repositories)
	}
	staged, _ := sessionMgr.ListStagedEntries()
	if len(staged) != 1 || staged[0].Path != repoB {
		t.Fatalf("remaining staged = %+v, want %s", staged, repoB)
	}

	// Log scoped to a repo filters local commits.
	logResp := socketAction(t, handler, "log", SessionRequest{PathPrefix: "github.com/acme/guardian"})
	if !logResp.Success || len(logResp.LocalCommitList) != 0 {
		t.Fatalf("guardian-scoped log = %+v, want empty", logResp)
	}
	logResp = socketAction(t, handler, "log", SessionRequest{PathPrefix: "github.com/acme/monofs"})
	if !logResp.Success || len(logResp.LocalCommitList) != 1 {
		t.Fatalf("monofs-scoped log = %+v, want 1", logResp)
	}

	// Invalidation over a real path must not panic.
	handler.invalidateKegPaths([]string{repoA, repoB})
}
