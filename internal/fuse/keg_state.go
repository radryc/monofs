package fuse

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func (sm *SessionManager) kegBlobDir() string {
	return filepath.Join(sm.overlayBase, "keg", "blobs")
}

func (sm *SessionManager) storeKegBlobLocked(data []byte) (string, error) {
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	dir := filepath.Join(sm.kegBlobDir(), hash[:2])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create keg blob dir: %w", err)
	}
	path := filepath.Join(dir, hash)
	if _, err := os.Stat(path); err == nil {
		return hash, nil
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return "", fmt.Errorf("write keg blob: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("install keg blob: %w", err)
	}
	return hash, nil
}

// StoreKegBlob stores content in the content-addressed keg blob store and
// returns its hash.
func (sm *SessionManager) StoreKegBlob(data []byte) (string, error) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.storeKegBlobLocked(data)
}

// ReadKegBlob reads content from the keg blob store by hash.
func (sm *SessionManager) ReadKegBlob(hash string) ([]byte, error) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.readKegBlobLocked(hash)
}

func (sm *SessionManager) readKegBlobLocked(hash string) ([]byte, error) {
	if len(hash) < 2 {
		return nil, fmt.Errorf("invalid keg blob hash %q", hash)
	}
	path := filepath.Join(sm.kegBlobDir(), hash[:2], hash)
	return os.ReadFile(path)
}

// CaptureKegSnapshot captures the current overlay state for undo/branch
// operations. includeCommits additionally records full local commit bodies
// (needed when an operation amends an existing commit).
func (sm *SessionManager) CaptureKegSnapshot(includeCommits bool) (KegSnapshot, error) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	snap := KegSnapshot{
		Files:           make(map[string]KegFileSnapshot),
		Deleted:         make(map[string]KegDeletedSnapshot),
		Staged:          make(map[string]StagedIndexEntry),
		CommitsCaptured: true,
	}
	if sm.current == nil || sm.db == nil {
		return snap, nil
	}
	basePath := sm.current.BasePath

	files, err := sm.db.GetAllFiles()
	if err != nil {
		return snap, fmt.Errorf("capture files: %w", err)
	}
	for path, entry := range files {
		fs := KegFileSnapshot{
			Type:          entry.Type,
			Mode:          entry.Mode,
			Size:          entry.Size,
			Mtime:         entry.Mtime,
			SymlinkTarget: entry.SymlinkTarget,
			OrigHash:      entry.OrigHash,
			ChangeType:    entry.ChangeType,
			Timestamp:     entry.Timestamp,
		}
		localPath := entry.LocalPath
		if localPath == "" {
			localPath = filepath.Join(basePath, path)
		}
		switch entry.Type {
		case FileEntryRegular:
			content, readErr := os.ReadFile(localPath)
			if readErr != nil {
				return snap, fmt.Errorf("capture %s: %w", path, readErr)
			}
			hash, hashErr := sm.storeKegBlobLocked(content)
			if hashErr != nil {
				return snap, hashErr
			}
			fs.BlobHash = hash
			fs.Size = uint64(len(content))
		case FileEntrySymlink:
			if fs.SymlinkTarget == "" {
				if target, linkErr := os.Readlink(localPath); linkErr == nil {
					fs.SymlinkTarget = target
				}
			}
		}
		snap.Files[path] = fs
	}

	deleted, err := sm.db.GetAllDeletedEntries()
	if err != nil {
		return snap, fmt.Errorf("capture deleted: %w", err)
	}
	for _, de := range deleted {
		snap.Deleted[de.Path] = KegDeletedSnapshot{ChangeType: de.ChangeType, DeletedAt: de.DeletedAt}
	}

	staged, err := sm.db.ListStagedEntries()
	if err != nil {
		return snap, fmt.Errorf("capture staged: %w", err)
	}
	for _, se := range staged {
		snap.Staged[se.Path] = se
	}

	conflicts, err := sm.db.ListSessionConflicts()
	if err != nil {
		return snap, fmt.Errorf("capture conflicts: %w", err)
	}
	snap.Conflicts = conflicts

	if branch, found, err := sm.db.GetCurrentLogicalBranch(); err == nil && found {
		snap.Branch = branch
	}

	commits, err := sm.db.ListLocalVirtualCommits()
	if err != nil {
		return snap, fmt.Errorf("capture commits: %w", err)
	}
	sortLocalVirtualCommits(commits)
	for _, c := range commits {
		snap.CommitIDs = append(snap.CommitIDs, c.ID)
	}
	if includeCommits {
		snap.Commits = make(map[string]LocalVirtualCommit, len(commits))
		for _, c := range commits {
			snap.Commits[c.ID] = c
		}
	}
	snap.UserDirs = sm.db.ListUserDirs()
	if branches, listErr := sm.db.ListKegBranches(); listErr == nil {
		snap.Branches = branches
	}
	if shelves, listErr := sm.db.ListKegShelves(); listErr == nil {
		snap.Shelves = shelves
	}
	snap.KegRecordsCaptured = true
	return snap, nil
}

// RestoreKegSnapshot restores the overlay state to a previously captured
// snapshot, including filesystem contents, DB metadata, staged entries,
// conflicts, logical branch, and local commit IDs.
func (sm *SessionManager) RestoreKegSnapshot(snap KegSnapshot) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	if sm.current == nil || sm.db == nil {
		return fmt.Errorf("no active session")
	}
	basePath := sm.current.BasePath

	currentFiles, err := sm.db.GetAllFiles()
	if err != nil {
		return fmt.Errorf("list current files: %w", err)
	}
	currentDeleted, err := sm.db.GetAllDeletedEntries()
	if err != nil {
		return fmt.Errorf("list current deleted: %w", err)
	}
	currentStaged, err := sm.db.ListStagedEntries()
	if err != nil {
		return fmt.Errorf("list current staged: %w", err)
	}
	currentConflicts, err := sm.db.ListSessionConflicts()
	if err != nil {
		return fmt.Errorf("list current conflicts: %w", err)
	}
	currentCommits, err := sm.db.ListLocalVirtualCommits()
	if err != nil {
		return fmt.Errorf("list current commits: %w", err)
	}

	// Remove current overlay files/dirs from disk (never touch overlay.db).
	dirs := make([]string, 0)
	for path, entry := range currentFiles {
		localPath := entry.LocalPath
		if localPath == "" {
			localPath = filepath.Join(basePath, path)
		}
		if entry.Type == FileEntryDir {
			dirs = append(dirs, localPath)
			continue
		}
		_ = os.Remove(localPath)
	}
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, dir := range dirs {
		_ = os.Remove(dir)
	}

	// Clear current DB overlay state.
	for path := range currentFiles {
		if err := sm.db.DeleteFile(path); err != nil {
			return err
		}
	}
	for _, de := range currentDeleted {
		if err := sm.db.UnmarkDeleted(de.Path); err != nil {
			return err
		}
	}
	for _, se := range currentStaged {
		if err := sm.db.DeleteStagedEntry(se.Path); err != nil {
			return err
		}
	}
	for _, c := range currentConflicts {
		if err := sm.db.DeleteSessionConflict(c.Path); err != nil {
			return err
		}
	}
	for _, ud := range sm.db.ListUserDirs() {
		_ = sm.db.RemoveUserDir(ud)
	}

	// Apply snapshot files.
	newPaths := make([]string, 0, len(snap.Files))
	for path := range snap.Files {
		newPaths = append(newPaths, path)
	}
	sort.Strings(newPaths)
	for _, path := range newPaths {
		fs := snap.Files[path]
		localPath := filepath.Join(basePath, path)
		if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
			return fmt.Errorf("create parent for %s: %w", path, err)
		}
		var content []byte
		switch fs.Type {
		case FileEntryDir:
			if err := os.MkdirAll(localPath, 0o755); err != nil {
				return fmt.Errorf("mkdir %s: %w", path, err)
			}
		case FileEntrySymlink:
			_ = os.Remove(localPath)
			if err := os.Symlink(fs.SymlinkTarget, localPath); err != nil {
				return fmt.Errorf("symlink %s: %w", path, err)
			}
		default:
			if fs.BlobHash != "" {
				content, err = sm.readKegBlobLocked(fs.BlobHash)
				if err != nil {
					return fmt.Errorf("read blob for %s: %w", path, err)
				}
			}
			mode := os.FileMode(fs.Mode & 0o777)
			if mode == 0 {
				mode = 0o644
			}
			if err := os.WriteFile(localPath, content, mode); err != nil {
				return fmt.Errorf("write %s: %w", path, err)
			}
			_ = os.Chmod(localPath, mode)
		}
		ts := fs.Timestamp
		if ts.IsZero() {
			ts = time.Now().UTC()
		}
		entry := FileEntry{
			Type:          fs.Type,
			LocalPath:     localPath,
			Mode:          fs.Mode,
			Size:          uint64(len(content)),
			Mtime:         fs.Mtime,
			SymlinkTarget: fs.SymlinkTarget,
			OrigHash:      fs.OrigHash,
			ChangeType:    fs.ChangeType,
			Timestamp:     ts,
		}
		if fs.Size > 0 && entry.Size == 0 {
			entry.Size = fs.Size
		}
		if entry.Mtime == 0 {
			entry.Mtime = ts.Unix()
		}
		if err := sm.db.PutFile(path, entry); err != nil {
			return fmt.Errorf("put file %s: %w", path, err)
		}
	}

	for path, de := range snap.Deleted {
		ct := de.ChangeType
		if ct == "" {
			ct = ChangeDelete
		}
		if err := sm.db.MarkDeletedWithType(path, ct); err != nil {
			return err
		}
	}
	for _, ud := range snap.UserDirs {
		_ = sm.db.PutUserDir(ud)
	}
	for _, se := range snap.Staged {
		if err := sm.db.PutStagedEntry(se.Path, se); err != nil {
			return err
		}
	}
	for _, c := range snap.Conflicts {
		if err := sm.db.PutSessionConflict(c); err != nil {
			return err
		}
	}
	if err := sm.db.SetCurrentLogicalBranch(snap.Branch); err != nil {
		return err
	}

	// Reconcile keg branch/shelf records when this snapshot tracks them.
	if snap.KegRecordsCaptured {
		desiredBranches := make(map[string]bool, len(snap.Branches))
		for _, b := range snap.Branches {
			desiredBranches[b.Name] = true
		}
		if existing, listErr := sm.db.ListKegBranches(); listErr == nil {
			for _, b := range existing {
				if !desiredBranches[b.Name] {
					_ = sm.db.DeleteKegBranch(b.Name)
				}
			}
		}
		for _, b := range snap.Branches {
			if err := sm.db.PutKegBranch(b); err != nil {
				return err
			}
		}
		desiredShelves := make(map[string]bool, len(snap.Shelves))
		for _, sh := range snap.Shelves {
			desiredShelves[sh.ID] = true
		}
		if existing, listErr := sm.db.ListKegShelves(); listErr == nil {
			for _, sh := range existing {
				if !desiredShelves[sh.ID] {
					_ = sm.db.DeleteKegShelf(sh.ID)
				}
			}
		}
		for _, sh := range snap.Shelves {
			if err := sm.db.PutKegShelf(sh); err != nil {
				return err
			}
		}
	}

	// Reconcile local commits only when this snapshot tracks them (branch and
	// shelf snapshots leave commits untouched).
	if !snap.CommitsCaptured {
		return nil
	}
	desired := make(map[string]bool, len(snap.CommitIDs))
	for _, id := range snap.CommitIDs {
		desired[id] = true
	}
	for _, c := range currentCommits {
		if !desired[c.ID] {
			if err := sm.db.DeleteLocalVirtualCommit(c.ID); err != nil {
				return err
			}
		}
	}
	for id, c := range snap.Commits {
		if desired[id] {
			if err := sm.db.PutLocalVirtualCommit(c); err != nil {
				return err
			}
		}
	}
	return nil
}

// RestoreKegPaths discards working (and staged/conflict) changes for the
// requested paths or path prefixes.
func (sm *SessionManager) RestoreKegPaths(requested []string) ([]string, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if sm.current == nil || sm.db == nil {
		return nil, fmt.Errorf("no active session")
	}
	matches := func(path string) bool {
		if len(requested) == 0 {
			return true
		}
		for _, req := range requested {
			req = strings.Trim(strings.TrimSpace(req), "/")
			if req == "" || requestedPathMatchesChange(req, path) {
				return true
			}
		}
		return false
	}
	changed := make(map[string]struct{})
	files, err := sm.db.GetAllFiles()
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		if !matches(path) {
			continue
		}
		entry := files[path]
		localPath := entry.LocalPath
		if localPath == "" {
			localPath = filepath.Join(sm.current.BasePath, path)
		}
		if entry.Type == FileEntryDir {
			if err := forceRemoveAll(localPath); err != nil {
				return nil, err
			}
		} else {
			if err := os.Remove(localPath); err != nil && !os.IsNotExist(err) {
				return nil, err
			}
		}
		if err := sm.db.DeleteFile(path); err != nil {
			return nil, err
		}
		changed[path] = struct{}{}
	}
	deleted, err := sm.db.GetAllDeletedEntries()
	if err != nil {
		return nil, err
	}
	for _, de := range deleted {
		if !matches(de.Path) {
			continue
		}
		if err := sm.db.UnmarkDeleted(de.Path); err != nil {
			return nil, err
		}
		changed[de.Path] = struct{}{}
	}
	staged, err := sm.db.ListStagedEntries()
	if err != nil {
		return nil, err
	}
	for _, se := range staged {
		if !matches(se.Path) {
			continue
		}
		if err := sm.db.DeleteStagedEntry(se.Path); err != nil {
			return nil, err
		}
		changed[se.Path] = struct{}{}
	}
	conflicts, err := sm.db.ListSessionConflicts()
	if err != nil {
		return nil, err
	}
	for _, c := range conflicts {
		if !matches(c.Path) {
			continue
		}
		_ = sm.db.DeleteSessionConflict(c.Path)
		changed[c.Path] = struct{}{}
	}
	out := make([]string, 0, len(changed))
	for p := range changed {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, nil
}

// UnstageKegPaths removes staged index entries for the requested paths.
func (sm *SessionManager) UnstageKegPaths(requested []string) ([]string, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if sm.current == nil || sm.db == nil {
		return nil, fmt.Errorf("no active session")
	}
	staged, err := sm.db.ListStagedEntries()
	if err != nil {
		return nil, err
	}
	removed := make([]string, 0)
	for _, se := range staged {
		match := len(requested) == 0
		for _, req := range requested {
			req = strings.Trim(strings.TrimSpace(req), "/")
			if req == "" || requestedPathMatchesChange(req, se.Path) {
				match = true
				break
			}
		}
		if !match {
			continue
		}
		if err := sm.db.DeleteStagedEntry(se.Path); err != nil {
			return nil, err
		}
		removed = append(removed, se.Path)
	}
	sort.Strings(removed)
	return removed, nil
}

// ListKegOperations returns the operation log oldest-first.
func (sm *SessionManager) ListKegOperations() ([]KegOperation, error) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.current == nil || sm.db == nil {
		return nil, nil
	}
	return sm.db.ListKegOperations()
}

func (sm *SessionManager) PutKegOperation(op KegOperation) error {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.current == nil || sm.db == nil {
		return fmt.Errorf("no active session")
	}
	return sm.db.PutKegOperation(op)
}

func (sm *SessionManager) DeleteKegOperation(id string) error {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.current == nil || sm.db == nil {
		return fmt.Errorf("no active session")
	}
	return sm.db.DeleteKegOperation(id)
}

// GarbageCollectKegBlobs removes content-addressed blobs not referenced by any
// branch, shelf, or operation-log snapshot.
func (sm *SessionManager) GarbageCollectKegBlobs() (removed int, reclaimed int64, err error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if sm.current == nil || sm.db == nil {
		return 0, 0, fmt.Errorf("no active session")
	}
	referenced := make(map[string]struct{})
	var addSnap func(KegSnapshot)
	addBranchRefs := func(b KegBranchRecord, refs map[string]struct{}) {
		for _, f := range b.Snapshot.Files {
			if f.BlobHash != "" {
				refs[f.BlobHash] = struct{}{}
			}
		}
		for _, h := range b.BaseBlobs {
			if h != "" {
				refs[h] = struct{}{}
			}
		}
	}
	addSnap = func(s KegSnapshot) {
		for _, f := range s.Files {
			if f.BlobHash != "" {
				referenced[f.BlobHash] = struct{}{}
			}
		}
		for _, b := range s.Branches {
			addBranchRefs(b, referenced)
		}
		for _, sh := range s.Shelves {
			addSnap(sh.Snapshot)
		}
	}
	if ops, listErr := sm.db.ListKegOperations(); listErr == nil {
		for _, op := range ops {
			addSnap(op.Before)
			addSnap(op.After)
		}
	}
	if branches, listErr := sm.db.ListKegBranches(); listErr == nil {
		for _, b := range branches {
			addBranchRefs(b, referenced)
		}
	}
	if shelves, listErr := sm.db.ListKegShelves(); listErr == nil {
		for _, sh := range shelves {
			addSnap(sh.Snapshot)
		}
	}
	blobRoot := sm.kegBlobDir()
	entries, readErr := os.ReadDir(blobRoot)
	if readErr != nil {
		if os.IsNotExist(readErr) {
			return 0, 0, nil
		}
		return 0, 0, readErr
	}
	for _, dir := range entries {
		if !dir.IsDir() {
			continue
		}
		dirPath := filepath.Join(blobRoot, dir.Name())
		files, err := os.ReadDir(dirPath)
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() {
				continue
			}
			hash := f.Name()
			if strings.HasSuffix(hash, ".tmp") {
				continue
			}
			if _, ok := referenced[hash]; ok {
				continue
			}
			path := filepath.Join(dirPath, hash)
			if info, statErr := f.Info(); statErr == nil {
				reclaimed += info.Size()
			}
			if err := os.Remove(path); err == nil {
				removed++
			}
		}
	}
	return removed, reclaimed, nil
}
