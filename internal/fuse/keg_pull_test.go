package fuse

import (
	"context"
	"os"
	"strings"
	"testing"

	monoclient "github.com/radryc/monofs/internal/client"
)

func TestKegPullMergesBranchesAndUpdatesBases(t *testing.T) {
	mockCli := &mockClient{workspaceRepos: testWorkspaceRepositories()}
	handler, sessionMgr := newVirtualMonorepoSessionHandlerWithClient(t, mockCli)
	const basePath = "github.com/acme/monofs/base.go"
	reader := &switchableDiffReader{
		beforeContent: map[string]string{
			basePath: "line1\nline2\nline3\n",
		},
		afterContent: map[string]string{
			basePath: "line1\nline2\nUPSTREAM3\n",
		},
	}
	handler.diffReader = reader

	// Branch feature changes line1.
	writeTrackedSessionFile(t, sessionMgr, basePath, "LOCAL1\nline2\nline3\n", ChangeModify)
	if resp := socketAction(t, handler, "branch", SessionRequest{BranchOp: "keg-create", BranchName: "feature"}); !resp.Success {
		t.Fatalf("create feature: %s", resp.Error)
	}
	// Branch conflict changes the same line upstream will change (line3).
	localPath, _ := sessionMgr.GetLocalPath(basePath)
	if err := os.WriteFile(localPath, []byte("line1\nline2\nCONFLICT3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := sessionMgr.TrackChange(ChangeModify, basePath, ""); err != nil {
		t.Fatal(err)
	}
	if resp := socketAction(t, handler, "branch", SessionRequest{BranchOp: "keg-create", BranchName: "conflict"}); !resp.Success {
		t.Fatalf("create conflict branch: %s", resp.Error)
	}

	// Refresher advances monofs and doctor commit hashes and switches reader.
	handler.SetWorkspaceRefresher(WorkspaceRefresherFunc(func(ctx context.Context, repos []monoclient.WorkspaceRepository) (*monoclient.WorkspaceRefreshResult, error) {
		for i := range mockCli.workspaceRepos {
			switch mockCli.workspaceRepos[i].DisplayPath {
			case "github.com/acme/monofs":
				mockCli.workspaceRepos[i].CommitHash = "aaaaaaa9"
			case "github.com/acme/doctor":
				mockCli.workspaceRepos[i].CommitHash = "ccccccc9"
			}
		}
		reader.after = true
		return &monoclient.WorkspaceRefreshResult{Requested: 3, Refreshed: 3}, nil
	}))

	resp := socketAction(t, handler, "pull", SessionRequest{})
	if !resp.Success {
		t.Fatalf("pull: %s", resp.Error)
	}
	if !strings.Contains(resp.Message, "branch feature") || !strings.Contains(resp.Message, "CONFLICTED") {
		t.Fatalf("pull message = %q, want branch merge summary/conflict", resp.Message)
	}

	feature, found, err := sessionMgr.GetKegBranch("feature")
	if err != nil || !found {
		t.Fatalf("load feature: found=%v err=%v", found, err)
	}
	if len(feature.Snapshot.Conflicts) != 0 {
		t.Fatalf("feature conflicts = %+v, want none", feature.Snapshot.Conflicts)
	}
	mergedFeature, err := sessionMgr.ReadKegBlob(feature.Snapshot.Files[basePath].BlobHash)
	if err != nil {
		t.Fatalf("read feature blob: %v", err)
	}
	if string(mergedFeature) != "LOCAL1\nline2\nUPSTREAM3\n" {
		t.Fatalf("feature merged content = %q", string(mergedFeature))
	}
	// Base refs updated for touched monofs and untouched doctor.
	featureBase := map[string]string{}
	for _, ref := range feature.Base {
		featureBase[ref.DisplayPath] = ref.CommitHash
	}
	if featureBase["github.com/acme/monofs"] != "aaaaaaa9" {
		t.Fatalf("feature monofs base = %q, want aaaaaaa9", featureBase["github.com/acme/monofs"])
	}
	if featureBase["github.com/acme/doctor"] != "ccccccc9" {
		t.Fatalf("feature doctor base = %q, want ccccccc9", featureBase["github.com/acme/doctor"])
	}

	conflictBranch, found, err := sessionMgr.GetKegBranch("conflict")
	if err != nil || !found {
		t.Fatalf("load conflict: found=%v err=%v", found, err)
	}
	if len(conflictBranch.Snapshot.Conflicts) != 1 || conflictBranch.Snapshot.Conflicts[0].Path != basePath {
		t.Fatalf("conflict branch conflicts = %+v", conflictBranch.Snapshot.Conflicts)
	}
	bc := conflictBranch.Snapshot.Conflicts[0]
	if !bc.SidesCaptured || string(bc.OursContent) != "line1\nline2\nCONFLICT3\n" || string(bc.TheirsContent) != "line1\nline2\nUPSTREAM3\n" || !bc.BaseExists || string(bc.BaseContent) != "line1\nline2\nline3\n" {
		t.Fatalf("branch conflict sides = %+v", bc)
	}
	mergedConflict, err := sessionMgr.ReadKegBlob(conflictBranch.Snapshot.Files[basePath].BlobHash)
	if err != nil {
		t.Fatalf("read conflict blob: %v", err)
	}
	if !strings.Contains(string(mergedConflict), "<<<<<<<") || !strings.Contains(string(mergedConflict), "CONFLICT3") || !strings.Contains(string(mergedConflict), "UPSTREAM3") {
		t.Fatalf("conflict merge content = %q", string(mergedConflict))
	}

	// Clean active working changes so switching doesn't see overlapping dirt,
	// then switch to feature: base drift must not block and merged content shows.
	if r := socketAction(t, handler, "restore", SessionRequest{Paths: []string{basePath}}); !r.Success {
		t.Fatalf("restore working path: %s", r.Error)
	}
	if r := socketAction(t, handler, "branch", SessionRequest{BranchOp: "keg-switch", BranchName: "feature"}); !r.Success {
		t.Fatalf("switch feature: %s", r.Error)
	}
	content, err := os.ReadFile(localPath)
	if err != nil || string(content) != "LOCAL1\nline2\nUPSTREAM3\n" {
		t.Fatalf("switched feature content = %q err=%v", string(content), err)
	}
}

func TestKegUndoRestoresBranchAndShelfRecords(t *testing.T) {
	handler, sessionMgr := newVirtualMonorepoSessionHandler(t)
	const path = "github.com/acme/monofs/x.go"
	writeTrackedSessionFile(t, sessionMgr, path, "package main\n", ChangeCreate)

	// Branch record create/undo.
	if r := socketAction(t, handler, "branch", SessionRequest{BranchOp: "keg-create", BranchName: "feature"}); !r.Success {
		t.Fatalf("branch create: %s", r.Error)
	}
	if _, found, _ := sessionMgr.GetKegBranch("feature"); !found {
		t.Fatal("expected feature branch")
	}
	if r := socketAction(t, handler, "undo", SessionRequest{}); !r.Success {
		t.Fatalf("undo branch create: %s", r.Error)
	}
	if _, found, _ := sessionMgr.GetKegBranch("feature"); found {
		t.Fatal("expected feature branch removed by undo")
	}

	// Shelve record create/undo.
	if r := socketAction(t, handler, "shelve", SessionRequest{ShelfName: "exp"}); !r.Success {
		t.Fatalf("shelve: %s", r.Error)
	}
	if shelves, _ := sessionMgr.ListKegShelves(); len(shelves) != 1 {
		t.Fatalf("shelves after shelve = %+v", shelves)
	}
	if sessionMgr.HasLocalOverride(path) {
		t.Fatal("expected working file cleared by shelve")
	}
	if r := socketAction(t, handler, "undo", SessionRequest{}); !r.Success {
		t.Fatalf("undo shelve: %s", r.Error)
	}
	if shelves, _ := sessionMgr.ListKegShelves(); len(shelves) != 0 {
		t.Fatalf("shelves after undo shelve = %+v", shelves)
	}
	if !sessionMgr.HasLocalOverride(path) {
		t.Fatal("expected working file restored by undo shelve")
	}

	// Unshelve then undo restores both shelf and working state.
	if r := socketAction(t, handler, "shelve", SessionRequest{ShelfName: "s2"}); !r.Success {
		t.Fatalf("shelve s2: %s", r.Error)
	}
	if r := socketAction(t, handler, "unshelve", SessionRequest{ShelfName: "s2"}); !r.Success {
		t.Fatalf("unshelve s2: %s", r.Error)
	}
	if shelves, _ := sessionMgr.ListKegShelves(); len(shelves) != 0 {
		t.Fatalf("shelves after unshelve = %+v", shelves)
	}
	if !sessionMgr.HasLocalOverride(path) {
		t.Fatal("expected working file after unshelve")
	}
	if r := socketAction(t, handler, "undo", SessionRequest{}); !r.Success {
		t.Fatalf("undo unshelve: %s", r.Error)
	}
	if shelves, _ := sessionMgr.ListKegShelves(); len(shelves) != 1 {
		t.Fatalf("shelves after undo unshelve = %+v, want 1", shelves)
	}
	if sessionMgr.HasLocalOverride(path) {
		t.Fatal("expected working file cleared after undo unshelve")
	}
}

func TestKegPullSkipsNonRefreshableRepositories(t *testing.T) {
	repos := append(testWorkspaceRepositories(), monoclient.WorkspaceRepository{
		StorageID:   "repo-snapshot",
		DisplayPath: "snapshots/remote",
		Source:      "http://127.0.0.1:18090",
	})
	handler, _ := newVirtualMonorepoSessionHandlerWithClient(t, &mockClient{workspaceRepos: repos})
	refresher := &workspaceRefreshMock{
		result: &monoclient.WorkspaceRefreshResult{Requested: 3, Refreshed: 3},
	}
	handler.SetWorkspaceRefresher(refresher)
	resp := socketAction(t, handler, "pull", SessionRequest{})
	if !resp.Success {
		t.Fatalf("pull failed: %s", resp.Error)
	}
	if !strings.Contains(resp.Message, "skipped 1 non-refreshable") {
		t.Fatalf("pull message = %q, want skipped notice", resp.Message)
	}
	if len(refresher.calls) != 1 {
		t.Fatalf("refresh calls = %d, want 1", len(refresher.calls))
	}
	for _, repo := range refresher.calls[0] {
		if repo.DisplayPath == "snapshots/remote" {
			t.Fatal("non-refreshable repo should not be sent to workspace refresh")
		}
	}
}
