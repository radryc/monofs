package fuse

import "time"

// KegFileSnapshot captures an overlay file/dir/symlink entry plus the blob
// hash of its content (regular files) so a snapshot can be restored later.
type KegFileSnapshot struct {
	Type          FileEntryType `json:"type"`
	Mode          uint32        `json:"mode,omitempty"`
	Size          uint64        `json:"size,omitempty"`
	Mtime         int64         `json:"mtime,omitempty"`
	SymlinkTarget string        `json:"symlink_target,omitempty"`
	OrigHash      string        `json:"orig_hash,omitempty"`
	ChangeType    ChangeType    `json:"change_type"`
	Timestamp     time.Time     `json:"timestamp,omitempty"`
	BlobHash      string        `json:"blob_hash,omitempty"`
}

// KegDeletedSnapshot captures a deleted-path marker.
type KegDeletedSnapshot struct {
	ChangeType ChangeType `json:"change_type"`
	DeletedAt  time.Time  `json:"deleted_at,omitempty"`
}

// KegSnapshot is a complete undoable picture of the local overlay state.
type KegSnapshot struct {
	Files              map[string]KegFileSnapshot    `json:"files,omitempty"`
	Deleted            map[string]KegDeletedSnapshot `json:"deleted,omitempty"`
	UserDirs           []string                      `json:"user_dirs,omitempty"`
	Staged             map[string]StagedIndexEntry   `json:"staged,omitempty"`
	Conflicts          []SessionConflict             `json:"conflicts,omitempty"`
	Branch             string                        `json:"branch,omitempty"`
	CommitIDs          []string                      `json:"commit_ids,omitempty"`
	Commits            map[string]LocalVirtualCommit `json:"commits,omitempty"`
	CommitsCaptured    bool                          `json:"commits_captured,omitempty"`
	Branches           []KegBranchRecord             `json:"branches,omitempty"`
	Shelves            []KegShelfRecord              `json:"shelves,omitempty"`
	KegRecordsCaptured bool                          `json:"keg_records_captured,omitempty"`
}

// KegBaseRef records one repository's upstream commit at branch creation.
type KegBaseRef struct {
	DisplayPath string `json:"display_path"`
	Ref         string `json:"ref,omitempty"`
	CommitHash  string `json:"commit_hash,omitempty"`
}

// KegBranchRecord is a named lightweight branch: its working delta over the
// live mount plus base refs for drift detection.
type KegBranchRecord struct {
	Name      string       `json:"name"`
	Parent    string       `json:"parent,omitempty"`
	CreatedAt time.Time    `json:"created_at"`
	Base      []KegBaseRef `json:"base,omitempty"`
	// BaseBlobs maps touched paths to blob hashes of their upstream content at
	// branch creation/refresh. An empty string value means the path did not
	// exist upstream at that base.
	BaseBlobs map[string]string `json:"base_blobs,omitempty"`
	Snapshot  KegSnapshot       `json:"snapshot"`
}

// KegShelfRecord stores a shelved working delta.
type KegShelfRecord struct {
	ID        string      `json:"id"`
	Name      string      `json:"name,omitempty"`
	CreatedAt time.Time   `json:"created_at"`
	Snapshot  KegSnapshot `json:"snapshot"`
}

// KegOperation is one undoable entry in the keg operation log.
type KegOperation struct {
	ID          string      `json:"id"`
	Kind        string      `json:"kind"`
	Description string      `json:"description,omitempty"`
	Timestamp   time.Time   `json:"timestamp"`
	Reversible  bool        `json:"reversible"`
	Before      KegSnapshot `json:"before"`
	After       KegSnapshot `json:"after"`
}
