package fuse

import (
	"os"
	"strings"
	"testing"

	"context"
	monoclient "github.com/radryc/monofs/internal/client"
)

func setupKegPullConflict(t *testing.T, before, after map[string]string, path, localContent string, changeType ChangeType) (*SessionSocketHandler, *SessionManager) {
	t.Helper()
	mockCli := &mockClient{workspaceRepos: testWorkspaceRepositories()}
	handler, sessionMgr := newVirtualMonorepoSessionHandlerWithClient(t, mockCli)
	reader := &switchableDiffReader{beforeContent: before, afterContent: after}
	handler.diffReader = reader
	if changeType == ChangeDelete {
		if err := sessionMgr.TrackChange(ChangeDelete, path, ""); err != nil {
			t.Fatalf("TrackChange delete: %v", err)
		}
	} else {
		writeTrackedSessionFile(t, sessionMgr, path, localContent, changeType)
	}
	handler.SetWorkspaceRefresher(WorkspaceRefresherFunc(func(ctx context.Context, repos []monoclient.WorkspaceRepository) (*monoclient.WorkspaceRefreshResult, error) {
		reader.after = true
		return &monoclient.WorkspaceRefreshResult{Requested: len(repos), Refreshed: len(repos)}, nil
	}))
	if resp := socketAction(t, handler, "pull", SessionRequest{}); !resp.Success {
		t.Fatalf("pull: %s", resp.Error)
	}
	return handler, sessionMgr
}

func TestKegResolveModifyModifyAndUndo(t *testing.T) {
	const path = "github.com/acme/monofs/res.go"
	handler, sessionMgr := setupKegPullConflict(t,
		map[string]string{path: "base\n"},
		map[string]string{path: "upstream\n"},
		path, "local\n", ChangeModify)

	conflicts, _ := sessionMgr.ListSessionConflicts()
	if len(conflicts) != 1 || !conflicts[0].SidesCaptured {
		t.Fatalf("conflicts = %+v", conflicts)
	}
	if string(conflicts[0].OursContent) != "local\n" || string(conflicts[0].TheirsContent) != "upstream\n" || string(conflicts[0].BaseContent) != "base\n" {
		t.Fatalf("conflict sides = %+v", conflicts[0])
	}
	localPath, _ := sessionMgr.GetLocalPath(path)
	if data, _ := os.ReadFile(localPath); !strings.Contains(string(data), "<<<<<<<") {
		t.Fatalf("expected marker file before resolve, got %q", data)
	}
	resp := socketAction(t, handler, "resolve", SessionRequest{Paths: []string{path}, Side: "ours", Staged: true})
	if !resp.Success {
		t.Fatalf("resolve ours: %s", resp.Error)
	}
	if data, _ := os.ReadFile(localPath); string(data) != "local\n" {
		t.Fatalf("resolved content = %q, want local", data)
	}
	conflicts, _ = sessionMgr.ListSessionConflicts()
	if len(conflicts) != 0 {
		t.Fatalf("conflicts after resolve = %+v", conflicts)
	}
	staged, found, _ := sessionMgr.GetStagedEntry(path)
	if !found || string(staged.Content) != "local\n" {
		t.Fatalf("staged after resolve = %+v found=%v", staged, found)
	}
	// Undo restores the conflict and pre-resolve marker file.
	if r := socketAction(t, handler, "undo", SessionRequest{}); !r.Success {
		t.Fatalf("undo resolve: %s", r.Error)
	}
	conflicts, _ = sessionMgr.ListSessionConflicts()
	if len(conflicts) != 1 || !conflicts[0].SidesCaptured {
		t.Fatalf("conflicts after undo = %+v", conflicts)
	}
	if data, _ := os.ReadFile(localPath); !strings.Contains(string(data), "<<<<<<<") {
		t.Fatalf("expected conflict markers restored after undo, got %q", data)
	}
}

func TestKegResolveModifyVsUpstreamDelete(t *testing.T) {
	const path = "github.com/acme/monofs/delmod.go"
	handler, sessionMgr := setupKegPullConflict(t,
		map[string]string{path: "base\n"},
		map[string]string{},
		path, "local\n", ChangeModify)
	conflicts, _ := sessionMgr.ListSessionConflicts()
	if len(conflicts) != 1 || conflicts[0].Reason != "local modify vs upstream delete" {
		t.Fatalf("conflicts = %+v", conflicts)
	}
	resp := socketAction(t, handler, "resolve", SessionRequest{Paths: []string{path}, Side: "theirs", Staged: true})
	if !resp.Success {
		t.Fatalf("resolve theirs: %s", resp.Error)
	}
	if sessionMgr.HasLocalOverride(path) {
		t.Fatal("expected overlay entry removed when choosing upstream delete")
	}
	if sessionMgr.HasSessionConflicts() {
		t.Fatal("expected conflict cleared")
	}
}

func TestKegResolveLocalDeleteVsUpstreamModify(t *testing.T) {
	const path = "github.com/acme/monofs/delup.go"
	handler, sessionMgr := setupKegPullConflict(t,
		map[string]string{path: "base\n"},
		map[string]string{path: "upstream\n"},
		path, "", ChangeDelete)
	conflicts, _ := sessionMgr.ListSessionConflicts()
	if len(conflicts) != 1 || conflicts[0].Reason != "local delete vs upstream modify" {
		t.Fatalf("conflicts = %+v", conflicts)
	}
	resp := socketAction(t, handler, "resolve", SessionRequest{Paths: []string{path}, Side: "ours", Staged: true})
	if !resp.Success {
		t.Fatalf("resolve ours: %s", resp.Error)
	}
	if !sessionMgr.IsDeleted(path) {
		t.Fatal("expected local deletion kept")
	}
	localPath, _ := sessionMgr.GetLocalPath(path)
	if _, err := os.Stat(localPath); !os.IsNotExist(err) {
		t.Fatalf("expected local file removed, err=%v", err)
	}
	if sessionMgr.HasSessionConflicts() {
		t.Fatal("expected conflict cleared")
	}
}
