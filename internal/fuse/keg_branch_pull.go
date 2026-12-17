package fuse

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
	"time"
)

type branchPullStats struct {
	Merged     int
	Dropped    int
	Conflicted int
	Updated    int
}

func (s *branchPullStats) message(branch string) string {
	if s.Merged+s.Dropped+s.Conflicted+s.Updated == 0 {
		return ""
	}
	msg := fmt.Sprintf("branch %s: %d merged, %d dropped, %d base updated", branch, s.Merged, s.Dropped, s.Updated)
	if s.Conflicted > 0 {
		msg += fmt.Sprintf(", %d CONFLICTED", s.Conflicted)
	}
	return msg
}

func kegBranchSnapshotPaths(s KegSnapshot) map[string]struct{} {
	out := make(map[string]struct{})
	for p := range s.Files {
		out[p] = struct{}{}
	}
	for p := range s.Deleted {
		out[p] = struct{}{}
	}
	for p := range s.Staged {
		out[p] = struct{}{}
	}
	return out
}

func (h *SessionSocketHandler) ensureKegBranchBaseBlobs(rec *KegBranchRecord) error {
	if rec == nil {
		return nil
	}
	if rec.BaseBlobs == nil {
		rec.BaseBlobs = make(map[string]string)
	}
	paths := kegBranchSnapshotPaths(rec.Snapshot)
	for _, path := range sortedSetFromPaths(paths) {
		if _, ok := rec.BaseBlobs[path]; ok {
			continue
		}
		if h.diffReader == nil {
			continue
		}
		content, err := h.diffReader.ReadOriginal(h.ctx, path)
		if err != nil {
			if isNotFoundStatus(err) {
				rec.BaseBlobs[path] = ""
				continue
			}
			return fmt.Errorf("read base content for branch %s path %s: %w", rec.Name, path, err)
		}
		hash, err := h.sessionMgr.StoreKegBlob(content)
		if err != nil {
			return err
		}
		rec.BaseBlobs[path] = hash
	}
	return nil
}

func sortedSetFromPaths(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (h *SessionSocketHandler) refreshKegBranchBaseBlobs(rec *KegBranchRecord) error {
	if rec == nil {
		return nil
	}
	rec.BaseBlobs = make(map[string]string)
	paths := kegBranchSnapshotPaths(rec.Snapshot)
	for _, path := range sortedSetFromPaths(paths) {
		if h.diffReader == nil {
			continue
		}
		content, err := h.diffReader.ReadOriginal(h.ctx, path)
		if err != nil {
			if isNotFoundStatus(err) {
				rec.BaseBlobs[path] = ""
				continue
			}
			return fmt.Errorf("read refreshed base content for branch %s path %s: %w", rec.Name, path, err)
		}
		hash, err := h.sessionMgr.StoreKegBlob(content)
		if err != nil {
			return err
		}
		rec.BaseBlobs[path] = hash
	}
	return nil
}

func kegTouchedInRepo(s KegSnapshot, repo string) []string {
	repo = strings.Trim(repo, "/")
	seen := make(map[string]struct{})
	for _, p := range sortedSetFromPaths(kegBranchSnapshotPaths(s)) {
		if p == repo || strings.HasPrefix(p, repo+"/") {
			seen[p] = struct{}{}
		}
	}
	return sortedSet(seen)
}

func (h *SessionSocketHandler) readBlob(hash string) ([]byte, error) {
	if hash == "" {
		return nil, nil
	}
	return h.sessionMgr.ReadKegBlob(hash)
}

func (h *SessionSocketHandler) readTheirs(path string) (content []byte, exists bool, err error) {
	if h.diffReader == nil {
		return nil, false, nil
	}
	data, readErr := h.diffReader.ReadOriginal(h.ctx, path)
	if readErr != nil {
		if isNotFoundStatus(readErr) {
			return nil, false, nil
		}
		return nil, false, readErr
	}
	return data, true, nil
}

func addBranchConflict(snap *KegSnapshot, path, reason string) {
	addBranchConflictSides(snap, path, reason, false, nil, false, nil, false, nil)
}

func addBranchConflictSides(snap *KegSnapshot, path, reason string, oursExists bool, ours []byte, theirsExists bool, theirs []byte, baseExists bool, base []byte) {
	conflict := SessionConflict{
		Path:          path,
		Reason:        reason,
		CreatedAt:     time.Now().UTC(),
		SidesCaptured: true,
		OursExists:    oursExists,
		OursContent:   append([]byte(nil), ours...),
		TheirsExists:  theirsExists,
		TheirsContent: append([]byte(nil), theirs...),
		BaseExists:    baseExists,
		BaseContent:   append([]byte(nil), base...),
	}
	for i := range snap.Conflicts {
		if snap.Conflicts[i].Path == path {
			snap.Conflicts[i] = conflict
			return
		}
	}
	snap.Conflicts = append(snap.Conflicts, conflict)
}

func updateBranchStagedEntry(snap *KegSnapshot, path string, content []byte, mode uint32, exists bool) {
	if snap.Staged == nil {
		return
	}
	se, ok := snap.Staged[path]
	if !ok {
		return
	}
	if !exists {
		delete(snap.Staged, path)
		return
	}
	se.Content = append([]byte(nil), content...)
	if mode != 0 {
		se.Mode = mode
	}
	if se.StagedAt.IsZero() {
		se.StagedAt = time.Now().UTC()
	}
	snap.Staged[path] = se
}

func (h *SessionSocketHandler) setBranchFileBlob(snap *KegSnapshot, path string, content []byte, changeType ChangeType) error {
	hash, err := h.sessionMgr.StoreKegBlob(content)
	if err != nil {
		return err
	}
	entry, ok := snap.Files[path]
	if !ok {
		delete(snap.Deleted, path)
		mode := uint32(0o644)
		if se, staged := snap.Staged[path]; staged && se.Mode != 0 {
			mode = se.Mode
		}
		entry = KegFileSnapshot{
			Type:       FileEntryRegular,
			Mode:       mode,
			ChangeType: changeType,
			Timestamp:  time.Now().UTC(),
		}
	}
	entry.Type = FileEntryRegular
	entry.BlobHash = hash
	entry.Size = uint64(len(content))
	entry.ChangeType = changeType
	if entry.Mode == 0 {
		entry.Mode = 0o644
	}
	snap.Files[path] = entry
	delete(snap.Deleted, path)
	return nil
}

func (h *SessionSocketHandler) dropBranchPath(snap *KegSnapshot, path string) {
	delete(snap.Files, path)
	delete(snap.Deleted, path)
	delete(snap.Staged, path)
	if len(snap.Conflicts) > 0 {
		filtered := snap.Conflicts[:0]
		for _, c := range snap.Conflicts {
			if c.Path != path {
				filtered = append(filtered, c)
			}
		}
		snap.Conflicts = filtered
	}
}

// mergeKegBranchAfterPull reconciles a stored branch snapshot against
// refreshed upstream refs. Repositories the branch did not touch only get
// their base refs updated; touched files are 3-way merged using stored base
// blobs and conflicts are recorded on the branch snapshot.
func (h *SessionSocketHandler) mergeKegBranchAfterPull(b *KegBranchRecord, newRefs map[string]KegBaseRef) (branchPullStats, error) {
	stats := branchPullStats{}
	if b == nil {
		return stats, nil
	}
	ensureKegSnapshotMaps(&b.Snapshot)
	oldBase := make(map[string]KegBaseRef, len(b.Base))
	for _, ref := range b.Base {
		oldBase[ref.DisplayPath] = ref
	}
	repos := make([]string, 0, len(oldBase))
	for repo := range oldBase {
		repos = append(repos, repo)
	}
	sort.Strings(repos)
	for _, repo := range repos {
		old := oldBase[repo]
		cur, ok := newRefs[repo]
		if !ok {
			continue
		}
		if cur.CommitHash == "" || cur.CommitHash == old.CommitHash {
			continue
		}
		touched := kegTouchedInRepo(b.Snapshot, repo)
		if len(touched) == 0 {
			stats.Updated++
			continue
		}
		stats.Updated++
		for _, path := range touched {
			if err := h.mergeKegBranchPath(b, path, &stats); err != nil {
				return stats, err
			}
		}
	}
	// Refresh base refs for all current repositories.
	newBase := make([]KegBaseRef, 0, len(newRefs))
	for _, ref := range newRefs {
		newBase = append(newBase, ref)
	}
	sort.Slice(newBase, func(i, j int) bool { return newBase[i].DisplayPath < newBase[j].DisplayPath })
	b.Base = newBase
	return stats, nil
}

func (h *SessionSocketHandler) mergeKegBranchPath(b *KegBranchRecord, path string, stats *branchPullStats) error {
	if b.BaseBlobs == nil {
		b.BaseBlobs = make(map[string]string)
	}
	baseHash, baseCaptured := b.BaseBlobs[path]
	if !baseCaptured {
		// We don't know the pre-branch upstream content; keep branch state and
		// flag a conflict instead of risking data loss.
		addBranchConflict(&b.Snapshot, path, "branch base content unavailable for upstream merge")
		stats.Conflicted++
		return nil
	}
	base, err := h.readBlob(baseHash)
	if err != nil {
		return fmt.Errorf("read base blob for %s: %w", path, err)
	}
	baseExists := baseHash != ""
	theirs, theirsExists, err := h.readTheirs(path)
	if err != nil {
		return fmt.Errorf("read upstream content for %s: %w", path, err)
	}
	// New base blob is the refreshed upstream content.
	if theirsExists {
		newHash, err := h.sessionMgr.StoreKegBlob(theirs)
		if err != nil {
			return err
		}
		b.BaseBlobs[path] = newHash
	} else {
		b.BaseBlobs[path] = ""
	}

	file, hasFile := b.Snapshot.Files[path]
	_, hasDeleted := b.Snapshot.Deleted[path]
	_, hasStaged := b.Snapshot.Staged[path]
	if !hasFile && !hasDeleted && !hasStaged {
		return nil
	}

	if hasFile && file.Type == FileEntryRegular {
		ours, err := h.readBlob(file.BlobHash)
		if err != nil {
			return fmt.Errorf("read branch blob for %s: %w", path, err)
		}
		switch {
		case !baseExists && !theirsExists:
			// Local creation still unique upstream: keep.
			return nil
		case !baseExists && theirsExists:
			if bytes.Equal(ours, theirs) {
				h.dropBranchPath(&b.Snapshot, path)
				stats.Dropped++
				return nil
			}
			merged, conflicts := Merge3(nil, ours, theirs)
			if err := h.setBranchFileBlob(&b.Snapshot, path, merged, ChangeCreate); err != nil {
				return err
			}
			updateBranchStagedEntry(&b.Snapshot, path, merged, file.Mode, true)
			if conflicts > 0 {
				addBranchConflictSides(&b.Snapshot, path, "both sides created the file",
					true, ours, true, theirs, false, nil)
				stats.Conflicted++
			} else {
				stats.Merged++
			}
			return nil
		case baseExists && !theirsExists:
			addBranchConflictSides(&b.Snapshot, path, "local modify vs upstream delete",
				true, ours, false, nil, true, base)
			stats.Conflicted++
			return nil
		case bytes.Equal(base, theirs):
			// Upstream unchanged for this file: keep branch change.
			return nil
		case bytes.Equal(ours, base) || bytes.Equal(ours, theirs):
			h.dropBranchPath(&b.Snapshot, path)
			stats.Dropped++
			return nil
		default:
			merged, conflicts := Merge3(base, ours, theirs)
			ct := file.ChangeType
			if ct == "" || ct == ChangeBaseline {
				ct = ChangeModify
			}
			if err := h.setBranchFileBlob(&b.Snapshot, path, merged, ct); err != nil {
				return err
			}
			updateBranchStagedEntry(&b.Snapshot, path, merged, file.Mode, true)
			if conflicts > 0 {
				addBranchConflictSides(&b.Snapshot, path, "both sides modified",
					true, ours, true, theirs, true, base)
				stats.Conflicted++
			} else {
				stats.Merged++
			}
			return nil
		}
	}

	if hasDeleted && !hasFile {
		switch {
		case !baseExists && !theirsExists:
			delete(b.Snapshot.Deleted, path)
			stats.Dropped++
			return nil
		case baseExists && !theirsExists:
			delete(b.Snapshot.Deleted, path)
			stats.Dropped++
			return nil
		case baseExists && bytes.Equal(base, theirs):
			// Upstream unchanged; keep branch deletion.
			return nil
		default:
			// Upstream modified or created the file the branch deleted.
			delete(b.Snapshot.Deleted, path)
			if theirsExists {
				if err := h.setBranchFileBlob(&b.Snapshot, path, theirs, ChangeModify); err != nil {
					return err
				}
				updateBranchStagedEntry(&b.Snapshot, path, theirs, 0, false)
			}
			addBranchConflictSides(&b.Snapshot, path, "local delete vs upstream modify",
				false, nil, theirsExists, theirs, baseExists, base)
			stats.Conflicted++
			return nil
		}
	}

	// Staged-only path without file/deleted entry: keep untouched.
	return nil
}
