// Package sessionapi contains the wire protocol shared between the MonoFS
// overlay session CLI clients (monofs-session and keg) and the FUSE client's
// session socket handler.
package sessionapi

// SessionRequest is sent to the FUSE client.
type SessionRequest struct {
	Action                  string   `json:"action"` // start, add, rm, status, branch, log, commit, pull, discard, push, push-blobs, diff, list, read, stat, write, mkdir
	Path                    string   `json:"path,omitempty"`
	Paths                   []string `json:"paths,omitempty"`
	Content                 []byte   `json:"content,omitempty"`        // write payload (base64 in JSON)
	Mode                    uint32   `json:"mode,omitempty"`           // write/mkdir permissions
	Offset                  int64    `json:"offset,omitempty"`         // read offset
	Size                    int64    `json:"size,omitempty"`           // read length; 0 = to EOF
	CreateParents           bool     `json:"create_parents,omitempty"` // write: create a missing top-level user dir
	BranchOp                string   `json:"branch_op,omitempty"`
	BranchName              string   `json:"branch_name,omitempty"`
	ShowBlobs               bool     `json:"show_blobs,omitempty"`
	Upstream                bool     `json:"upstream,omitempty"`
	RepoFilter              string   `json:"repo_filter,omitempty"`
	Limit                   int      `json:"limit,omitempty"`
	LogicalCommitMessage    string   `json:"logical_commit_message,omitempty"`
	AuthorName              string   `json:"author_name,omitempty"`
	AuthorEmail             string   `json:"author_email,omitempty"`
	RequestedBranchStrategy string   `json:"requested_branch_strategy,omitempty"`
	SourcePushMode          string   `json:"source_push_mode,omitempty"` // squash or preserve (empty = router default)

	// keg extensions
	PathPrefix string `json:"path_prefix,omitempty"`
	Staged     bool   `json:"staged,omitempty"`
	AutoStage  bool   `json:"auto_stage,omitempty"`
	Force      bool   `json:"force,omitempty"`
	ShelfName  string `json:"shelf_name,omitempty"`
	CommitID   string `json:"commit_id,omitempty"`
	Target     string `json:"target,omitempty"`
	Side       string `json:"side,omitempty"`
}

// FileDiff holds the unified diff output for a single changed file.
type FileDiff struct {
	Path       string `json:"path"`
	ChangeType string `json:"change_type"`
	Repository string `json:"repository,omitempty"`
	StorageID  string `json:"storage_id,omitempty"`
	Diff       string `json:"diff"`
}

// SessionResponse is received from the FUSE client.
type SessionResponse struct {
	Success           bool                `json:"success"`
	SessionID         string              `json:"session_id,omitempty"`
	CreatedAt         string              `json:"created_at,omitempty"`
	Changes           int                 `json:"changes,omitempty"`
	UnstagedChanges   int                 `json:"unstaged_changes,omitempty"`
	StagedChanges     int                 `json:"staged_changes,omitempty"`
	PendingCommits    int                 `json:"pending_commits,omitempty"`
	BlobChanges       int                 `json:"blob_changes,omitempty"`
	ExcludedChanges   int                 `json:"excluded_changes,omitempty"`
	Conflicts         int                 `json:"conflicts,omitempty"`
	ConflictList      []ConflictInfo      `json:"conflict_list,omitempty"`
	Message           string              `json:"message,omitempty"`
	Error             string              `json:"error,omitempty"`
	ChangeList        []ChangeInfo        `json:"change_list,omitempty"`
	StagedChangeList  []ChangeInfo        `json:"staged_change_list,omitempty"`
	LocalCommitList   []LocalCommitInfo   `json:"local_commit_list,omitempty"`
	PendingCommitList []LocalCommitInfo   `json:"pending_commit_list,omitempty"`
	CurrentBranch     string              `json:"current_branch,omitempty"`
	BranchList        []BranchInfo        `json:"branch_list,omitempty"`
	BranchMappings    []BranchMappingInfo `json:"branch_mappings,omitempty"`
	BlobChangeList    []ChangeInfo        `json:"blob_change_list,omitempty"`
	WorkspaceRefs     []WorkspaceRef      `json:"workspace_refs,omitempty"`
	DepsInfo          *BlobsInfoData      `json:"blobs_info,omitempty"`
	DiffData          []FileDiff          `json:"diff_data,omitempty"`
	BlobDiffData      []FileDiff          `json:"blob_diff_data,omitempty"`
	UpstreamLogList   []UpstreamLogInfo   `json:"upstream_log_list,omitempty"`
	TagList           []UpstreamTagInfo   `json:"tag_list,omitempty"`
	BlameLines        []UpstreamBlameInfo `json:"blame_lines,omitempty"`
	Content           []byte              `json:"content,omitempty"` // read payload (base64 in JSON)
	Stat              *FileStat           `json:"stat,omitempty"`
	Entries           []FileStat          `json:"entries,omitempty"`
	OperationList     []KegOperationInfo  `json:"operation_list,omitempty"`
	ShowData          *KegShowData        `json:"show_data,omitempty"`
	ShelfList         []KegShelfInfo      `json:"shelf_list,omitempty"`
}

// FileStat describes one file or directory returned by the filesystem API.
type FileStat struct {
	Path          string `json:"path"`
	Name          string `json:"name,omitempty"`
	Mode          uint32 `json:"mode"`
	Size          int64  `json:"size"`
	Mtime         int64  `json:"mtime,omitempty"`
	IsDir         bool   `json:"is_dir,omitempty"`
	SymlinkTarget string `json:"symlink_target,omitempty"`
}

// UpstreamLogInfo is one commit in an upstream branch's history.
type UpstreamLogInfo struct {
	Hash        string `json:"hash"`
	AuthorName  string `json:"author_name,omitempty"`
	AuthorEmail string `json:"author_email,omitempty"`
	AuthoredAt  string `json:"authored_at,omitempty"`
	Message     string `json:"message,omitempty"`
}

// UpstreamTagInfo is one upstream tag.
type UpstreamTagInfo struct {
	Name       string `json:"name"`
	CommitHash string `json:"commit_hash"`
	TaggedAt   string `json:"tagged_at,omitempty"`
}

// UpstreamBlameInfo is one blamed line of a file.
type UpstreamBlameInfo struct {
	LineNo     int    `json:"line_no"`
	Hash       string `json:"hash"`
	Author     string `json:"author,omitempty"`
	AuthoredAt string `json:"authored_at,omitempty"`
	Content    string `json:"content"`
}

// ConflictInfo represents one unresolved merge conflict for display.
type ConflictInfo struct {
	Path      string `json:"path"`
	Reason    string `json:"reason,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
}

// WorkspaceRef describes the authoritative tracked ref for one mounted repository.
type WorkspaceRef struct {
	DisplayPath string `json:"display_path"`
	Ref         string `json:"ref,omitempty"`
	CommitHash  string `json:"commit_hash,omitempty"`
	Source      string `json:"source,omitempty"`
}

// BlobsInfoData contains blob file information.
type BlobsInfoData struct {
	TotalFiles int             `json:"total_files"`
	TotalBytes int64           `json:"total_bytes"`
	Tools      []BlobsToolInfo `json:"tools"`
}

// BlobsToolInfo contains per-tool dependency information.
type BlobsToolInfo struct {
	Tool     string         `json:"tool"`
	Files    int            `json:"files"`
	Bytes    int64          `json:"bytes"`
	FileList []BlobFileInfo `json:"file_list,omitempty"`
}

// BlobFileInfo describes a single blob file.
type BlobFileInfo struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// ChangeInfo represents a single change for display.
type ChangeInfo struct {
	Type       string `json:"type"`
	Path       string `json:"path"`
	Repository string `json:"repository,omitempty"`
	StorageID  string `json:"storage_id,omitempty"`
	Timestamp  string `json:"timestamp"`
}

// LocalCommitInfo describes one local virtual commit.
type LocalCommitInfo struct {
	ID              string `json:"id"`
	ParentID        string `json:"parent_id,omitempty"`
	Message         string `json:"message"`
	LogicalBranch   string `json:"logical_branch,omitempty"`
	AuthorName      string `json:"author_name,omitempty"`
	AuthorEmail     string `json:"author_email,omitempty"`
	PrincipalID     string `json:"principal_id,omitempty"`
	CreatedAt       string `json:"created_at,omitempty"`
	RepositoryCount int    `json:"repository_count,omitempty"`
	OperationCount  int    `json:"operation_count,omitempty"`
	Pushed          bool   `json:"pushed,omitempty"`
}

// BranchInfo describes a logical branch.
type BranchInfo struct {
	Name           string `json:"name"`
	Current        bool   `json:"current,omitempty"`
	PendingCommits int    `json:"pending_commits,omitempty"`
	HasMappings    bool   `json:"has_mappings,omitempty"`
}

// KegShowData describes one local commit in detail.
type KegShowData struct {
	ID            string              `json:"id"`
	ParentID      string              `json:"parent_id,omitempty"`
	Message       string              `json:"message"`
	AuthorName    string              `json:"author_name,omitempty"`
	AuthorEmail   string              `json:"author_email,omitempty"`
	LogicalBranch string              `json:"logical_branch,omitempty"`
	CreatedAt     string              `json:"created_at,omitempty"`
	Pushed        bool                `json:"pushed,omitempty"`
	Repositories  []KegShowRepository `json:"repositories,omitempty"`
}

// KegShowRepository groups operations for one repository in a shown commit.
type KegShowRepository struct {
	DisplayPath string             `json:"display_path"`
	Branch      string             `json:"branch,omitempty"`
	BaseCommit  string             `json:"base_commit,omitempty"`
	Operations  []KegShowOperation `json:"operations,omitempty"`
}

// KegShowOperation is one file operation in a shown commit.
type KegShowOperation struct {
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	Mode   uint32 `json:"mode,omitempty"`
	Target string `json:"target,omitempty"`
}

// KegShelfInfo is a compact shelf listing entry.
type KegShelfInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
	FileCount int    `json:"file_count,omitempty"`
}

// KegOperationInfo is a compact operation-log entry.
type KegOperationInfo struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Description string `json:"description,omitempty"`
	Timestamp   string `json:"timestamp,omitempty"`
	Reversible  bool   `json:"reversible,omitempty"`
}

// BranchMappingInfo describes the current branch's per-repo remote mapping.
type BranchMappingInfo struct {
	DisplayPath      string `json:"display_path"`
	OriginalBranch   string `json:"original_branch,omitempty"`
	ActualBranch     string `json:"actual_branch,omitempty"`
	LastPushedCommit string `json:"last_pushed_commit,omitempty"`
}
