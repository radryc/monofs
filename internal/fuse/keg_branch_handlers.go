package fuse

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

func kegBranchDisplayName(current string) string {
	if strings.TrimSpace(current) == "" {
		return "main"
	}
	return strings.TrimSpace(current)
}

func kegSanitizeBranchSnapshot(s KegSnapshot) KegSnapshot {
	s.CommitsCaptured = false
	s.CommitIDs = nil
	s.Commits = nil
	s.Branches = nil
	s.Shelves = nil
	s.KegRecordsCaptured = false
	s.Branch = ""
	return s
}

func ensureKegSnapshotMaps(s *KegSnapshot) {
	if s.Files == nil {
		s.Files = make(map[string]KegFileSnapshot)
	}
	if s.Deleted == nil {
		s.Deleted = make(map[string]KegDeletedSnapshot)
	}
	if s.Staged == nil {
		s.Staged = make(map[string]StagedIndexEntry)
	}
}

func kegSnapshotPathSet(s KegSnapshot) map[string]struct{} {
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
	for _, ud := range s.UserDirs {
		out[ud] = struct{}{}
	}
	for _, c := range s.Conflicts {
		out[c.Path] = struct{}{}
	}
	return out
}

func kegSnapshotDirtyPaths(s KegSnapshot) map[string]struct{} {
	out := make(map[string]struct{})
	for p, f := range s.Files {
		if f.ChangeType != ChangeBaseline {
			out[p] = struct{}{}
		}
	}
	for p, d := range s.Deleted {
		if d.ChangeType != ChangeBaseline {
			out[p] = struct{}{}
		}
	}
	for p := range s.Staged {
		out[p] = struct{}{}
	}
	for _, c := range s.Conflicts {
		out[c.Path] = struct{}{}
	}
	for _, ud := range s.UserDirs {
		out[ud] = struct{}{}
	}
	return out
}

func intersectPathSets(a, b map[string]struct{}) []string {
	seen := make(map[string]struct{})
	for p := range a {
		if _, ok := b[p]; ok {
			seen[p] = struct{}{}
		}
	}
	return sortedSet(seen)
}

func copyDeltaPaths(src, dst *KegSnapshot, paths map[string]struct{}) {
	ensureKegSnapshotMaps(dst)
	ensureKegSnapshotMaps(src)
	for p := range paths {
		if f, ok := src.Files[p]; ok {
			dst.Files[p] = f
		} else {
			delete(dst.Files, p)
		}
		if d, ok := src.Deleted[p]; ok {
			dst.Deleted[p] = d
		} else {
			delete(dst.Deleted, p)
		}
		if se, ok := src.Staged[p]; ok {
			dst.Staged[p] = se
		} else {
			delete(dst.Staged, p)
		}
	}
	// User dirs are root-level directory names.
	for _, ud := range src.UserDirs {
		if _, ok := paths[ud]; ok {
			found := false
			for _, existing := range dst.UserDirs {
				if existing == ud {
					found = true
					break
				}
			}
			if !found {
				dst.UserDirs = append(dst.UserDirs, ud)
			}
		}
	}
	for _, c := range src.Conflicts {
		if _, ok := paths[c.Path]; ok {
			dst.Conflicts = append(dst.Conflicts, c)
		}
	}
}

func removeDeltaPaths(s *KegSnapshot, paths map[string]struct{}) {
	ensureKegSnapshotMaps(s)
	for p := range paths {
		delete(s.Files, p)
		delete(s.Deleted, p)
		delete(s.Staged, p)
	}
	if len(s.UserDirs) > 0 {
		filtered := s.UserDirs[:0]
		for _, ud := range s.UserDirs {
			if _, ok := paths[ud]; !ok {
				filtered = append(filtered, ud)
			}
		}
		s.UserDirs = filtered
	}
	if len(s.Conflicts) > 0 {
		filtered := s.Conflicts[:0]
		for _, c := range s.Conflicts {
			if _, ok := paths[c.Path]; !ok {
				filtered = append(filtered, c)
			}
		}
		s.Conflicts = filtered
	}
}

func (h *SessionSocketHandler) kegBaseRefs() []KegBaseRef {
	if h.rootNode == nil || h.rootNode.WorkspaceManifest() == nil {
		return nil
	}
	entries, err := h.rootNode.WorkspaceManifest().List(h.ctx)
	if err != nil {
		return nil
	}
	refs := make([]KegBaseRef, 0, len(entries))
	for _, entry := range entries {
		if !entry.Included {
			continue
		}
		refs = append(refs, KegBaseRef{
			DisplayPath: entry.Repository.DisplayPath,
			Ref:         entry.Repository.Ref,
			CommitHash:  entry.Repository.CommitHash,
		})
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].DisplayPath < refs[j].DisplayPath })
	return refs
}

func (h *SessionSocketHandler) kegCheckBaseDrift(branch KegBranchRecord) error {
	if len(branch.Base) == 0 {
		return nil
	}
	touched := kegSnapshotPathSet(branch.Snapshot)
	baseByRepo := make(map[string]string, len(branch.Base))
	for _, b := range branch.Base {
		baseByRepo[strings.Trim(b.DisplayPath, "/")] = b.CommitHash
	}
	current := make(map[string]string)
	for _, b := range h.kegBaseRefs() {
		current[strings.Trim(b.DisplayPath, "/")] = b.CommitHash
	}
	var drifted []string
	for repo, baseCommit := range baseByRepo {
		cur := current[repo]
		if baseCommit == "" || cur == "" || baseCommit == cur {
			continue
		}
		for p := range touched {
			if p == repo || strings.HasPrefix(p, repo+"/") {
				drifted = append(drifted, fmt.Sprintf("%s (base %s, current %s)", repo, shortRef(baseCommit), shortRef(cur)))
				break
			}
		}
	}
	if len(drifted) > 0 {
		sort.Strings(drifted)
		return fmt.Errorf("branch %q base drifted upstream for touched repositories: %s; run 'keg pull' or recreate the branch", branch.Name, strings.Join(drifted, ", "))
	}
	return nil
}

func shortRef(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

func (h *SessionSocketHandler) handleKegBranchList() SessionResponse {
	if !h.sessionMgr.HasActiveSession() {
		return SessionResponse{Success: false, Error: "no active session"}
	}
	currentRaw, _, err := h.sessionMgr.GetCurrentLogicalBranch()
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	current := kegBranchDisplayName(currentRaw)
	branches, mappings, err := h.collectLogicalBranchState(currentRaw)
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	// Ensure implicit main and stored keg branches are listed.
	names := make(map[string]bool)
	for _, b := range branches {
		names[kegBranchDisplayName(b.Name)] = true
	}
	names[current] = true
	stored, err := h.sessionMgr.ListKegBranches()
	if err == nil {
		for _, b := range stored {
			names[kegBranchDisplayName(b.Name)] = true
		}
	}
	byName := make(map[string]*BranchInfo)
	for _, b := range branches {
		name := kegBranchDisplayName(b.Name)
		c := b
		byName[name] = &c
	}
	for name := range names {
		if byName[name] == nil {
			byName[name] = &BranchInfo{Name: name}
		}
		byName[name].Name = name
		byName[name].Current = name == current
	}
	list := make([]BranchInfo, 0, len(byName))
	for _, b := range byName {
		list = append(list, *b)
	}
	sortBranchInfos(list)
	return SessionResponse{
		Success:        true,
		CurrentBranch:  currentRaw,
		BranchList:     list,
		BranchMappings: mappings,
	}
}

func (h *SessionSocketHandler) handleKegBranchCreate(rawName string) SessionResponse {
	name, err := normalizeLogicalBranchName(rawName)
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	if !h.sessionMgr.HasActiveSession() {
		if _, err := h.sessionMgr.StartSession(); err != nil {
			return SessionResponse{Success: false, Error: err.Error()}
		}
	}
	if _, found, _ := h.sessionMgr.GetKegBranch(name); found {
		return SessionResponse{Success: false, Error: fmt.Sprintf("branch %q already exists", name)}
	}
	currentRaw, _, _ := h.sessionMgr.GetCurrentLogicalBranch()
	current := kegBranchDisplayName(currentRaw)
	if name == current {
		return SessionResponse{Success: false, Error: fmt.Sprintf("branch %q already exists", name)}
	}
	snap, err := h.sessionMgr.CaptureKegSnapshot(false)
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	record := KegBranchRecord{
		Name:      name,
		Parent:    current,
		CreatedAt: time.Now().UTC(),
		Base:      h.kegBaseRefs(),
		Snapshot:  kegSanitizeBranchSnapshot(snap),
	}
	if err := h.ensureKegBranchBaseBlobs(&record); err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	if err := h.sessionMgr.PutKegBranch(record); err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	if err := h.seedLogicalBranchMappings(name); err != nil {
		h.logger.Warn("seed branch mappings failed", "branch", name, "error", err)
	}
	return SessionResponse{Success: true, CurrentBranch: currentRaw, Message: fmt.Sprintf("created branch %s", name)}
}

func (h *SessionSocketHandler) handleKegSwitchCreate(rawName string) SessionResponse {
	name, err := normalizeLogicalBranchName(rawName)
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	if !h.sessionMgr.HasActiveSession() {
		if _, err := h.sessionMgr.StartSession(); err != nil {
			return SessionResponse{Success: false, Error: err.Error()}
		}
	}
	if _, found, _ := h.sessionMgr.GetKegBranch(name); found {
		return SessionResponse{Success: false, Error: fmt.Sprintf("branch %q already exists", name)}
	}
	currentRaw, _, _ := h.sessionMgr.GetCurrentLogicalBranch()
	current := kegBranchDisplayName(currentRaw)
	if name == current {
		return SessionResponse{Success: false, Error: fmt.Sprintf("branch %q already exists", name)}
	}
	snap, err := h.sessionMgr.CaptureKegSnapshot(false)
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	record := KegBranchRecord{
		Name:      name,
		Parent:    current,
		CreatedAt: time.Now().UTC(),
		Base:      h.kegBaseRefs(),
		Snapshot:  kegSanitizeBranchSnapshot(snap),
	}
	if err := h.ensureKegBranchBaseBlobs(&record); err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	if err := h.sessionMgr.PutKegBranch(record); err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	if err := h.sessionMgr.SetCurrentLogicalBranch(name); err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	if err := h.seedLogicalBranchMappings(name); err != nil {
		h.logger.Warn("seed branch mappings failed", "branch", name, "error", err)
	}
	return SessionResponse{Success: true, CurrentBranch: name, Message: fmt.Sprintf("created and switched to branch %s", name)}
}

func (h *SessionSocketHandler) loadOrSeedKegBranch(name string, currentRaw string) (KegBranchRecord, bool, error) {
	if rec, found, err := h.sessionMgr.GetKegBranch(name); err != nil || found {
		return rec, found, err
	}
	if name != kegBranchDisplayName(currentRaw) {
		return KegBranchRecord{}, false, nil
	}
	// Implicit current branch (e.g. main) starts with history-only baseline.
	rec := KegBranchRecord{Name: name, CreatedAt: time.Now().UTC(), Base: h.kegBaseRefs()}
	ensureKegSnapshotMaps(&rec.Snapshot)
	return rec, true, nil
}

func (h *SessionSocketHandler) handleKegBranchSwitch(rawName string) SessionResponse {
	name, err := normalizeLogicalBranchName(rawName)
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	if !h.sessionMgr.HasActiveSession() {
		if _, err := h.sessionMgr.StartSession(); err != nil {
			return SessionResponse{Success: false, Error: err.Error()}
		}
	}
	currentRaw, _, err := h.sessionMgr.GetCurrentLogicalBranch()
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	currentName := kegBranchDisplayName(currentRaw)
	if name == currentName {
		return SessionResponse{Success: true, CurrentBranch: currentRaw, Message: fmt.Sprintf("already on branch %s", name)}
	}
	target, found, err := h.loadOrSeedKegBranch(name, currentRaw)
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	if !found {
		return SessionResponse{Success: false, Error: fmt.Sprintf("branch %q does not exist; use 'keg switch -c %s' to create it", name, name)}
	}
	if err := h.kegCheckBaseDrift(target); err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	working, err := h.sessionMgr.CaptureKegSnapshot(false)
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	if len(working.Conflicts) > 0 {
		return SessionResponse{Success: false, Error: "unresolved conflicts in working state; resolve or restore them before switching branches"}
	}
	oldRec, oldFound, err := h.loadOrSeedKegBranch(currentName, currentRaw)
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	if !oldFound {
		oldRec = KegBranchRecord{Name: currentName, CreatedAt: time.Now().UTC(), Base: h.kegBaseRefs()}
		ensureKegSnapshotMaps(&oldRec.Snapshot)
	}
	dirty := kegSnapshotDirtyPaths(working)
	oldPaths := kegSnapshotPathSet(oldRec.Snapshot)
	targetPaths := kegSnapshotPathSet(target.Snapshot)
	var carried map[string]struct{}
	if len(dirty) > 0 {
		conflictOld := intersectPathSets(dirty, oldPaths)
		conflictTarget := intersectPathSets(dirty, targetPaths)
		conflicts := append(conflictOld, conflictTarget...)
		if len(conflicts) > 0 {
			conflicts = uniqueStrings(conflicts)
			return SessionResponse{
				Success: false,
				Error: fmt.Sprintf("cannot switch with uncommitted changes overlapping branch %q: %s; run 'keg shelve' first or commit your changes",
					name, strings.Join(conflicts, ", ")),
			}
		}
		carried = dirty
	}
	// Persist old branch without carried dirty changes.
	oldSnap := working
	oldSnap = sanitizeSnapshotCopy(oldSnap)
	if len(carried) > 0 {
		removeDeltaPaths(&oldSnap, carried)
	}
	oldRec.Snapshot = oldSnap
	if len(oldRec.Base) == 0 {
		oldRec.Base = h.kegBaseRefs()
	}
	if err := h.ensureKegBranchBaseBlobs(&oldRec); err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	if err := h.sessionMgr.PutKegBranch(oldRec); err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	// Build target working snapshot and carry safe dirty changes.
	targetSnap := cloneSnapshot(target.Snapshot)
	ensureKegSnapshotMaps(&targetSnap)
	if len(carried) > 0 {
		copyDeltaPaths(&working, &targetSnap, carried)
	}
	targetSnap.Branch = name
	targetSnap.CommitsCaptured = false
	changed := unionSnapshotPaths(oldPaths, targetPaths)
	for p := range carried {
		changed[p] = struct{}{}
	}
	for p := range kegSnapshotPathSet(working) {
		changed[p] = struct{}{}
	}
	if err := h.sessionMgr.RestoreKegSnapshot(targetSnap); err != nil {
		return SessionResponse{Success: false, Error: fmt.Sprintf("switch to %s: %v", name, err)}
	}
	target.Snapshot = sanitizeSnapshotCopy(target.Snapshot)
	if len(target.Base) == 0 {
		target.Base = h.kegBaseRefs()
	}
	if err := h.ensureKegBranchBaseBlobs(&target); err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	if err := h.sessionMgr.PutKegBranch(target); err != nil {
		h.logger.Warn("persist target branch failed", "branch", name, "error", err)
	}
	h.invalidateKegPaths(sortedSet(changed))
	msg := fmt.Sprintf("switched to branch %s", name)
	if len(carried) > 0 {
		msg += fmt.Sprintf(" (carried %d uncommitted change(s))", len(carried))
	}
	return SessionResponse{Success: true, CurrentBranch: name, Message: msg}
}

func sanitizeSnapshotCopy(s KegSnapshot) KegSnapshot {
	ensureKegSnapshotMaps(&s)
	s = kegSanitizeBranchSnapshot(s)
	// Deep copy maps so callers can mutate safely.
	files := make(map[string]KegFileSnapshot, len(s.Files))
	for k, v := range s.Files {
		files[k] = v
	}
	deleted := make(map[string]KegDeletedSnapshot, len(s.Deleted))
	for k, v := range s.Deleted {
		deleted[k] = v
	}
	staged := make(map[string]StagedIndexEntry, len(s.Staged))
	for k, v := range s.Staged {
		staged[k] = v
	}
	s.Files = files
	s.Deleted = deleted
	s.Staged = staged
	s.UserDirs = append([]string(nil), s.UserDirs...)
	s.Conflicts = append([]SessionConflict(nil), s.Conflicts...)
	return s
}

func cloneSnapshot(s KegSnapshot) KegSnapshot {
	return sanitizeSnapshotCopy(s)
}

func unionSnapshotPaths(a, b map[string]struct{}) map[string]struct{} {
	out := make(map[string]struct{}, len(a)+len(b))
	for p := range a {
		out[p] = struct{}{}
	}
	for p := range b {
		out[p] = struct{}{}
	}
	return out
}

func uniqueStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func (h *SessionSocketHandler) handleKegBranchDelete(rawName string, force bool) SessionResponse {
	name, err := normalizeLogicalBranchName(rawName)
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	if !h.sessionMgr.HasActiveSession() {
		return SessionResponse{Success: false, Error: "no active session"}
	}
	currentRaw, _, _ := h.sessionMgr.GetCurrentLogicalBranch()
	if name == kegBranchDisplayName(currentRaw) {
		return SessionResponse{Success: false, Error: fmt.Sprintf("cannot delete the current branch %q", name)}
	}
	_, storedFound, err := h.sessionMgr.GetKegBranch(name)
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	commits, _ := h.sessionMgr.ListLocalVirtualCommits()
	unpushed := 0
	for _, c := range commits {
		if !c.Pushed && strings.TrimSpace(c.LogicalBranch) == name {
			unpushed++
		}
	}
	if unpushed > 0 && !force {
		return SessionResponse{Success: false, Error: fmt.Sprintf("branch %q has %d unpushed commit(s); use --force to delete it and its unpushed commits", name, unpushed)}
	}
	if !storedFound && unpushed == 0 {
		return SessionResponse{Success: false, Error: fmt.Sprintf("branch %q does not exist", name)}
	}
	if storedFound {
		if err := h.sessionMgr.DeleteKegBranch(name); err != nil {
			return SessionResponse{Success: false, Error: err.Error()}
		}
	}
	if deletedCommits, deletedMappings, err := h.sessionMgr.DeleteLogicalBranch(name); err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	} else if force || unpushed == 0 {
		_ = deletedCommits
		_ = deletedMappings
	}
	return SessionResponse{Success: true, Message: fmt.Sprintf("deleted branch %s", name)}
}

func (h *SessionSocketHandler) handleKegShelve(rawName string) SessionResponse {
	if !h.sessionMgr.HasActiveSession() {
		return SessionResponse{Success: false, Error: "no active session"}
	}
	if h.sessionMgr.HasSessionConflicts() {
		return SessionResponse{Success: false, Error: "unresolved conflicts present; resolve or restore them before shelving"}
	}
	snap, err := h.sessionMgr.CaptureKegSnapshot(false)
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	if len(kegSnapshotPathSet(snap)) == 0 {
		return SessionResponse{Success: false, Error: "nothing to shelve"}
	}
	name := strings.TrimSpace(rawName)
	if name == "" {
		name = fmt.Sprintf("shelf-%d", time.Now().UnixNano())
		if existing, _ := h.sessionMgr.ListKegShelves(); len(existing) > 0 {
			name = fmt.Sprintf("shelf-%d", len(existing)+1)
		}
	}
	// Ensure shelf name uniqueness by appending suffix if needed.
	existing, _ := h.sessionMgr.ListKegShelves()
	baseName := name
	for i := 1; ; i++ {
		dup := false
		for _, s := range existing {
			if s.Name == name || s.ID == name {
				dup = true
				break
			}
		}
		if !dup {
			break
		}
		name = fmt.Sprintf("%s-%d", baseName, i)
	}
	currentRaw, _, _ := h.sessionMgr.GetCurrentLogicalBranch()
	shelfSnap := sanitizeSnapshotCopy(snap)
	record := KegShelfRecord{
		ID:        fmt.Sprintf("shelf-%d", time.Now().UnixNano()),
		Name:      name,
		CreatedAt: time.Now().UTC(),
		Snapshot:  shelfSnap,
	}
	if err := h.sessionMgr.PutKegShelf(record); err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	empty := KegSnapshot{
		Files:           make(map[string]KegFileSnapshot),
		Deleted:         make(map[string]KegDeletedSnapshot),
		Staged:          make(map[string]StagedIndexEntry),
		Branch:          currentRaw,
		CommitsCaptured: false,
	}
	if err := h.sessionMgr.RestoreKegSnapshot(empty); err != nil {
		return SessionResponse{Success: false, Error: fmt.Sprintf("clear working state after shelve: %v", err)}
	}
	h.invalidateKegPaths(snapshotPaths(snap))
	return SessionResponse{Success: true, Message: fmt.Sprintf("shelved local changes as %s", name)}
}

func (h *SessionSocketHandler) handleKegUnshelve(rawName string) SessionResponse {
	if !h.sessionMgr.HasActiveSession() {
		return SessionResponse{Success: false, Error: "no active session"}
	}
	shelves, err := h.sessionMgr.ListKegShelves()
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	if len(shelves) == 0 {
		return SessionResponse{Success: false, Error: "no shelves to restore"}
	}
	var target *KegShelfRecord
	name := strings.TrimSpace(rawName)
	if name == "" || name == "latest" {
		target = &shelves[len(shelves)-1]
	} else {
		for i := range shelves {
			if shelves[i].Name == name || shelves[i].ID == name {
				target = &shelves[i]
				break
			}
		}
	}
	if target == nil {
		return SessionResponse{Success: false, Error: fmt.Sprintf("shelf %q not found", rawName)}
	}
	working, err := h.sessionMgr.CaptureKegSnapshot(false)
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	overlap := intersectPathSets(kegSnapshotPathSet(working), kegSnapshotPathSet(target.Snapshot))
	if len(overlap) > 0 {
		return SessionResponse{Success: false, Error: fmt.Sprintf("current changes overlap shelf %q: %s; commit, restore, or shelve them first", target.Name, strings.Join(overlap, ", "))}
	}
	currentRaw, _, _ := h.sessionMgr.GetCurrentLogicalBranch()
	merged := sanitizeSnapshotCopy(working)
	ensureKegSnapshotMaps(&merged)
	paths := kegSnapshotPathSet(target.Snapshot)
	copyDeltaPaths(&target.Snapshot, &merged, paths)
	merged.Branch = currentRaw
	merged.CommitsCaptured = false
	if err := h.sessionMgr.RestoreKegSnapshot(merged); err != nil {
		return SessionResponse{Success: false, Error: fmt.Sprintf("restore shelf: %v", err)}
	}
	if err := h.sessionMgr.DeleteKegShelf(target.ID); err != nil {
		h.logger.Warn("delete shelf failed", "shelf", target.ID, "error", err)
	}
	h.invalidateKegPaths(snapshotPaths(target.Snapshot))
	return SessionResponse{Success: true, Message: fmt.Sprintf("restored shelf %s", target.Name)}
}
