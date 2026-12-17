package fuse

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/pmezard/go-difflib/difflib"
)

var kegOpSeq atomic.Uint64

func newKegOpID() string {
	return fmt.Sprintf("op-%020d-%04d", time.Now().UnixNano(), kegOpSeq.Add(1)%10000)
}

func kegSnapshotsEqual(a, b KegSnapshot) bool {
	ab, err1 := json.Marshal(a)
	bb, err2 := json.Marshal(b)
	if err1 != nil || err2 != nil {
		return false
	}
	return string(ab) == string(bb)
}

// runKegOp executes a mutating handler and records an undoable operation log
// entry when the handler succeeds and changes state.
func (h *SessionSocketHandler) runKegOp(kind string, includeCommits bool, fn func() SessionResponse) SessionResponse {
	before, err := h.sessionMgr.CaptureKegSnapshot(includeCommits)
	if err != nil {
		return SessionResponse{Success: false, Error: fmt.Sprintf("capture state before %s: %v", kind, err)}
	}
	resp := fn()
	if !resp.Success {
		return resp
	}
	after, err := h.sessionMgr.CaptureKegSnapshot(includeCommits)
	if err != nil {
		return resp
	}
	if kegSnapshotsEqual(before, after) {
		return resp
	}
	desc := strings.TrimSpace(resp.Message)
	if desc == "" {
		desc = kind
	}
	op := KegOperation{
		ID:          newKegOpID(),
		Kind:        kind,
		Description: desc,
		Timestamp:   time.Now().UTC(),
		Reversible:  true,
		Before:      before,
		After:       after,
	}
	if err := h.sessionMgr.PutKegOperation(op); err != nil {
		h.logger.Warn("record keg operation failed", "kind", kind, "error", err)
	}
	return resp
}

func (h *SessionSocketHandler) handleKegOpLog() SessionResponse {
	ops, err := h.sessionMgr.ListKegOperations()
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	list := make([]KegOperationInfo, 0, len(ops))
	for i := len(ops) - 1; i >= 0; i-- {
		op := ops[i]
		list = append(list, KegOperationInfo{
			ID:          op.ID,
			Kind:        op.Kind,
			Description: op.Description,
			Timestamp:   op.Timestamp.Format("2006-01-02 15:04:05"),
			Reversible:  op.Reversible,
		})
	}
	return SessionResponse{Success: true, OperationList: list}
}

func (h *SessionSocketHandler) handleKegUndo() SessionResponse {
	ops, err := h.sessionMgr.ListKegOperations()
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	if len(ops) == 0 {
		return SessionResponse{Success: false, Error: "nothing to undo"}
	}
	op := ops[len(ops)-1]
	if !op.Reversible {
		return SessionResponse{Success: false, Error: fmt.Sprintf("operation %s (%s) cannot be undone", op.ID, op.Kind)}
	}
	paths := make(map[string]struct{})
	for _, p := range snapshotPaths(op.Before) {
		paths[p] = struct{}{}
	}
	for _, p := range snapshotPaths(op.After) {
		paths[p] = struct{}{}
	}
	if err := h.sessionMgr.RestoreKegSnapshot(op.Before); err != nil {
		return SessionResponse{Success: false, Error: fmt.Sprintf("undo %s: %v", op.Kind, err)}
	}
	if err := h.sessionMgr.DeleteKegOperation(op.ID); err != nil {
		h.logger.Warn("delete undone operation failed", "id", op.ID, "error", err)
	}
	h.invalidateKegPaths(sortedSet(paths))
	return SessionResponse{
		Success: true,
		Message: fmt.Sprintf("undid %s (%s)", op.Kind, op.Description),
	}
}

func snapshotPaths(s KegSnapshot) []string {
	seen := make(map[string]struct{})
	add := func(p string) {
		p = strings.Trim(strings.TrimSpace(p), "/")
		if p != "" {
			seen[p] = struct{}{}
		}
	}
	for p := range s.Files {
		add(p)
	}
	for p := range s.Deleted {
		add(p)
	}
	for p := range s.Staged {
		add(p)
	}
	for _, c := range s.Conflicts {
		add(c.Path)
	}
	for _, ud := range s.UserDirs {
		add(ud)
	}
	return sortedSet(seen)
}

func sortedSet(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (h *SessionSocketHandler) invalidateKegPaths(paths []string) {
	if len(paths) == 0 {
		return
	}
	if h.attrCache != nil {
		h.attrCache.Invalidate("")
		for _, p := range paths {
			h.attrCache.InvalidatePrefix(p)
		}
	}
	if h.rootNode != nil {
		h.invalidateFusePaths(paths)
	}
}

// invalidateFusePaths walks the go-fuse inode tree for each changed path,
// evicts cached child inodes (depth-first) and notifies the kernel entry/page
// caches so subsequent lookups observe the updated overlay state immediately.
func (h *SessionSocketHandler) invalidateFusePaths(paths []string) {
	if h.rootNode == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			// Inode not mounted (e.g. unit tests).
			h.logger.Debug("invalidateFusePaths: recovered panic", "panic", r)
		}
	}()
	root := h.rootNode.EmbeddedInode()
	if root == nil {
		return
	}

	var evictChildren func(inode *fs.Inode)
	evictChildren = func(inode *fs.Inode) {
		if inode == nil {
			return
		}
		type child struct {
			name  string
			inode *fs.Inode
		}
		children := make([]child, 0, len(inode.Children()))
		for name, ch := range inode.Children() {
			children = append(children, child{name, ch})
		}
		for _, c := range children {
			evictChildren(c.inode)
			inode.RmChild(c.name)
			inode.NotifyEntry(c.name)
		}
		_ = inode.NotifyContent(0, -1)
	}

	seen := make(map[string]struct{}, len(paths))
	for _, raw := range paths {
		p := strings.Trim(filepath.ToSlash(strings.TrimSpace(raw)), "/")
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		parts := strings.Split(p, "/")
		parent := root
		walkOK := true
		for i := 0; i < len(parts)-1; i++ {
			name := parts[i]
			child := parent.GetChild(name)
			if child == nil {
				parent.NotifyEntry(name)
				walkOK = false
				break
			}
			_ = child.NotifyContent(0, -1)
			parent = child
		}
		if !walkOK {
			continue
		}
		name := parts[len(parts)-1]
		target := parent.GetChild(name)
		if target != nil {
			evictChildren(target)
			parent.NotifyDelete(name, target)
			parent.RmChild(name)
		}
		parent.NotifyEntry(name)
		_ = parent.NotifyContent(0, -1)
	}
}

func normalizeKegPaths(paths []string) []string {
	out := make([]string, 0, len(paths))
	seen := make(map[string]struct{})
	for _, raw := range paths {
		p := strings.Trim(strings.TrimSpace(raw), "/")
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

func (h *SessionSocketHandler) handleKegUnstage(paths []string) SessionResponse {
	requested := normalizeKegPaths(paths)
	removed, err := h.sessionMgr.UnstageKegPaths(requested)
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	if len(removed) == 0 {
		return SessionResponse{Success: false, Error: "no staged changes match the requested paths"}
	}
	h.invalidateKegPaths(removed)
	return SessionResponse{
		Success:       true,
		Message:       fmt.Sprintf("unstaged %d path(s)", len(removed)),
		Changes:       len(removed),
		StagedChanges: 0,
	}
}

func (h *SessionSocketHandler) handleKegRestore(paths []string) SessionResponse {
	requested := normalizeKegPaths(paths)
	restored, err := h.sessionMgr.RestoreKegPaths(requested)
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	if len(restored) == 0 {
		return SessionResponse{Success: false, Error: "no local changes match the requested paths"}
	}
	h.invalidateKegPaths(restored)
	return SessionResponse{
		Success: true,
		Message: fmt.Sprintf("restored %d path(s) to upstream state", len(restored)),
		Changes: len(restored),
	}
}

func (h *SessionSocketHandler) handleKegAmend(req SessionRequest) SessionResponse {
	if h.commitMgr == nil {
		return SessionResponse{Success: false, Error: "commit manager not available"}
	}
	if h.sessionMgr.HasSessionConflicts() {
		return SessionResponse{Success: false, Error: "unresolved merge conflicts; resolve them before amending"}
	}
	if req.SourcePushMode != "" {
		mode, err := parseSourcePushMode(req.SourcePushMode)
		if err != nil {
			return SessionResponse{Success: false, Error: err.Error()}
		}
		h.setPreferredPushMode(mode)
	}
	result, err := h.commitMgr.AmendLocalCommit(h.ctx, CommitOptions{
		LogicalCommitMessage:    req.LogicalCommitMessage,
		AuthorName:              req.AuthorName,
		AuthorEmail:             req.AuthorEmail,
		RequestedBranchStrategy: req.RequestedBranchStrategy,
		PathPrefix:              req.PathPrefix,
		PathPrefixes:            req.Paths,
	})
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	msg := strings.TrimSpace(result.Message)
	if msg == "" {
		msg = fmt.Sprintf("amended local commit %s", result.LocalCommitID)
	}
	return SessionResponse{Success: result.Success, SessionID: result.SessionID, Message: msg}
}

func (h *SessionSocketHandler) handleKegMove(srcRaw, dstRaw string) SessionResponse {
	if h.fs == nil {
		return h.fsUnavailable()
	}
	src := strings.Trim(strings.TrimSpace(srcRaw), "/")
	dst := strings.Trim(strings.TrimSpace(dstRaw), "/")
	if src == "" || dst == "" {
		return SessionResponse{Success: false, Error: "move requires source and destination paths"}
	}
	if src == dst {
		return SessionResponse{Success: false, Error: "source and destination are identical"}
	}
	if strings.HasPrefix(dst, src+"/") {
		return SessionResponse{Success: false, Error: "cannot move a directory into itself"}
	}
	if isDependencyPath(src) || isDependencyPath(dst) {
		return SessionResponse{Success: false, Error: "moving dependency paths is not supported; use push-blobs"}
	}
	if !h.sessionMgr.HasActiveSession() {
		if _, err := h.sessionMgr.StartSession(); err != nil {
			return SessionResponse{Success: false, Error: err.Error()}
		}
	}
	if _, err := h.fs.Stat(h.fsContext(), src); err != nil {
		return SessionResponse{Success: false, Error: fmt.Sprintf("source %s not found: %v", srcRaw, err)}
	}
	if _, err := h.fs.Stat(h.fsContext(), dst); err == nil {
		return SessionResponse{Success: false, Error: fmt.Sprintf("destination %s already exists", dstRaw)}
	}

	var move func(from, to string) error
	move = func(from, to string) error {
		st, err := h.fs.Stat(h.fsContext(), from)
		if err != nil {
			return err
		}
		if st.IsDir {
			entries, err := h.fs.List(h.fsContext(), from)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				childFrom := strings.Trim(entry.Path, "/")
				childName := entry.Name
				if childName == "" {
					childName = filepath.Base(childFrom)
				}
				if err := move(childFrom, to+"/"+childName); err != nil {
					return err
				}
			}
			if err := h.sessionMgr.TrackChange(ChangeRmdir, from, ""); err != nil {
				return err
			}
			if local, lerr := h.sessionMgr.GetLocalPath(from); lerr == nil {
				_ = os.RemoveAll(local)
			}
			_ = h.clearStagedEntriesForPath(from)
			return nil
		}
		if st.SymlinkTarget != "" {
			if err := h.sessionMgr.CreateSymlink(to, st.SymlinkTarget); err != nil {
				return err
			}
		} else {
			content, err := h.fs.Read(h.fsContext(), from, 0, 0)
			if err != nil {
				return fmt.Errorf("read %s: %w", from, err)
			}
			localDst, err := h.sessionMgr.GetLocalPath(to)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(localDst), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(st.Mode & 0o777)
			if mode == 0 {
				mode = 0o644
			}
			if err := os.WriteFile(localDst, content, mode); err != nil {
				return err
			}
			if err := h.sessionMgr.TrackChange(ChangeCreate, to, ""); err != nil {
				return err
			}
		}
		if err := h.sessionMgr.TrackChange(ChangeDelete, from, ""); err != nil {
			return err
		}
		if local, lerr := h.sessionMgr.GetLocalPath(from); lerr == nil {
			_ = os.Remove(local)
		}
		_ = h.clearStagedEntriesForPath(from)
		return nil
	}
	if err := move(src, dst); err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	h.invalidateKegPaths([]string{src, dst})
	return SessionResponse{
		Success: true,
		Message: fmt.Sprintf("moved %s -> %s", src, dst),
	}
}

func (h *SessionSocketHandler) handleDiffStaged(filterPath string, showBlobs bool) SessionResponse {
	session := h.sessionMgr.GetCurrentSession()
	if session == nil {
		return SessionResponse{Success: false, Error: "no active session"}
	}
	staged, err := h.sessionMgr.ListStagedEntries()
	if err != nil {
		return SessionResponse{Success: false, Error: fmt.Sprintf("list staged entries: %v", err)}
	}
	if len(staged) == 0 {
		return SessionResponse{Success: true, SessionID: session.ID, Message: "no staged changes to diff"}
	}
	var diffs []FileDiff
	ctx := h.ctx
	for _, entry := range staged {
		if filterPath != "" && !requestedPathMatchesChange(filterPath, entry.Path) {
			continue
		}
		if isDependencyPath(entry.Path) && !showBlobs {
			continue
		}
		fd := FileDiff{
			Path:       entry.Path,
			ChangeType: string(entry.ChangeType),
			Repository: entry.RepositoryPath,
			StorageID:  entry.RepositoryStorageID,
		}
		switch entry.ChangeType {
		case ChangeCreate:
			header := fmt.Sprintf("diff --git a/%s b/%s\nnew file mode 100644\n", entry.Path, entry.Path)
			diff, _ := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
				A:        difflib.SplitLines(""),
				B:        difflib.SplitLines(string(entry.Content)),
				FromFile: "/dev/null",
				ToFile:   "b/" + entry.Path,
				Context:  3,
			})
			fd.Diff = header + diff
		case ChangeModify:
			var orig []byte
			if h.diffReader != nil {
				orig, err = h.diffReader.ReadOriginal(ctx, entry.Path)
				if err != nil {
					orig = nil
				}
			}
			diff, _ := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
				A:        difflib.SplitLines(string(orig)),
				B:        difflib.SplitLines(string(entry.Content)),
				FromFile: "a/" + entry.Path,
				ToFile:   "b/" + entry.Path,
				Context:  3,
			})
			if diff == "" {
				continue
			}
			fd.Diff = fmt.Sprintf("diff --git a/%s b/%s\n", entry.Path, entry.Path) + diff
		case ChangeDelete:
			var orig []byte
			if h.diffReader != nil {
				orig, _ = h.diffReader.ReadOriginal(ctx, entry.Path)
			}
			header := fmt.Sprintf("diff --git a/%s b/%s\ndeleted file mode 100644\n", entry.Path, entry.Path)
			diff, _ := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
				A:        difflib.SplitLines(string(orig)),
				B:        difflib.SplitLines(""),
				FromFile: "a/" + entry.Path,
				ToFile:   "/dev/null",
				Context:  3,
			})
			fd.Diff = header + diff
		default:
			continue
		}
		diffs = append(diffs, fd)
	}
	sortFileDiffs(diffs)
	if filterPath != "" && len(diffs) == 0 {
		return SessionResponse{Success: true, SessionID: session.ID, Message: fmt.Sprintf("no staged changes for %s", filterPath)}
	}
	if len(diffs) == 0 {
		return SessionResponse{Success: true, SessionID: session.ID, Message: "no staged changes to diff"}
	}
	return SessionResponse{
		Success:   true,
		SessionID: session.ID,
		Changes:   len(diffs),
		DiffData:  diffs,
	}
}

func (h *SessionSocketHandler) handleKegShow(commitID string) SessionResponse {
	if !h.sessionMgr.HasActiveSession() {
		return SessionResponse{Success: false, Error: "no active session"}
	}
	commitID = strings.TrimSpace(commitID)
	if commitID == "" {
		return SessionResponse{Success: false, Error: "show requires a commit id"}
	}
	commits, err := h.sessionMgr.ListLocalVirtualCommits()
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	sortLocalVirtualCommits(commits)
	var found *LocalVirtualCommit
	for i := range commits {
		if commits[i].ID == commitID {
			found = &commits[i]
			break
		}
	}
	if found == nil {
		for i := range commits {
			if strings.HasPrefix(commits[i].ID, commitID) {
				if found != nil {
					return SessionResponse{Success: false, Error: fmt.Sprintf("ambiguous commit prefix %q", commitID)}
				}
				found = &commits[i]
			}
		}
	}
	if found == nil {
		return SessionResponse{Success: false, Error: fmt.Sprintf("commit %q not found in local commits", commitID)}
	}
	data := &KegShowData{
		ID:            found.ID,
		ParentID:      found.ParentID,
		Message:       found.Message,
		AuthorName:    found.AuthorName,
		AuthorEmail:   found.AuthorEmail,
		LogicalBranch: found.LogicalBranch,
		CreatedAt:     found.CreatedAt.Format("2006-01-02 15:04:05"),
		Pushed:        found.Pushed,
	}
	for _, repo := range found.Repositories {
		rd := KegShowRepository{
			DisplayPath: repo.DisplayPath,
			Branch:      repo.Branch,
			BaseCommit:  repo.BaseCommit,
		}
		for _, op := range repo.Operations {
			rd.Operations = append(rd.Operations, KegShowOperation{
				Kind:   op.Kind,
				Path:   op.Path,
				Mode:   op.Mode,
				Target: op.Target,
			})
		}
		data.Repositories = append(data.Repositories, rd)
	}
	return SessionResponse{Success: true, ShowData: data}
}

func (h *SessionSocketHandler) handleKegOpPrune(keep int) SessionResponse {
	if !h.sessionMgr.HasActiveSession() {
		return SessionResponse{Success: false, Error: "no active session"}
	}
	if keep < 0 {
		return SessionResponse{Success: false, Error: "keep count must be >= 0"}
	}
	ops, err := h.sessionMgr.ListKegOperations()
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	remove := len(ops) - keep
	if remove < 0 {
		remove = 0
	}
	for i := 0; i < remove; i++ {
		if err := h.sessionMgr.DeleteKegOperation(ops[i].ID); err != nil {
			return SessionResponse{Success: false, Error: fmt.Sprintf("prune operation %s: %v", ops[i].ID, err)}
		}
	}
	removedBlobs, reclaimed, err := h.sessionMgr.GarbageCollectKegBlobs()
	if err != nil {
		return SessionResponse{Success: false, Error: fmt.Sprintf("gc after prune: %v", err)}
	}
	msg := fmt.Sprintf("pruned %d operation(s), kept %d; garbage-collected %d blob(s), reclaimed %d bytes",
		remove, len(ops)-remove, removedBlobs, reclaimed)
	return SessionResponse{Success: true, Message: msg}
}
