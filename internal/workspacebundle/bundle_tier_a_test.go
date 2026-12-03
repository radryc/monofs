package workspacebundle

import (
	"strings"
	"testing"
)

func TestTierA_ParseErrors(t *testing.T) {
	if _, err := Parse([]byte("not json")); err == nil {
		t.Fatal("invalid JSON should fail")
	}
	var nilBundle *Bundle
	if err := nilBundle.Validate(); err == nil {
		t.Fatal("nil bundle should fail")
	}
	if nilBundle.RepositoryRefs() != nil {
		t.Fatal("nil RepositoryRefs should be nil")
	}
	if nilBundle.RepositoryByStorageID("x") != nil {
		t.Fatal("nil RepositoryByStorageID should be nil")
	}

	cases := []Bundle{
		{},
		{WorkspaceID: "w"},
		{WorkspaceID: "w", Repositories: []RepositoryBundle{{}}},
		{WorkspaceID: "w", Repositories: []RepositoryBundle{
			{StorageID: "s", DisplayPath: "p", RepoURL: "u"},
			{StorageID: "s", DisplayPath: "p2", RepoURL: "u2"},
		}},
		{WorkspaceID: "w", Repositories: []RepositoryBundle{{StorageID: "s", RepoURL: "u"}}},
		{WorkspaceID: "w", Repositories: []RepositoryBundle{{StorageID: "s", DisplayPath: "p"}}},
		{WorkspaceID: "w", Repositories: []RepositoryBundle{{
			StorageID: "s", DisplayPath: "p", RepoURL: "u",
			Operations: []Operation{{Kind: "bogus", Path: "a"}},
		}}},
		{WorkspaceID: "w", Repositories: []RepositoryBundle{{
			StorageID: "s", DisplayPath: "p", RepoURL: "u",
			Operations: []Operation{{Kind: OperationUpsert, Path: "  "}},
		}}},
		{WorkspaceID: "w", Repositories: []RepositoryBundle{{
			StorageID: "s", DisplayPath: "p", RepoURL: "u",
			Operations: []Operation{{Kind: OperationUpsert, Path: "../escape"}},
		}}},
		{WorkspaceID: "w", Repositories: []RepositoryBundle{{
			StorageID: "s", DisplayPath: "p", RepoURL: "u",
			Operations: []Operation{{Kind: OperationSymlink, Path: "a"}},
		}}},
		{WorkspaceID: "w", Repositories: []RepositoryBundle{{
			StorageID: "s", DisplayPath: "p", RepoURL: "u",
			Operations: []Operation{{Kind: OperationRename, Path: "a"}},
		}}},
		{WorkspaceID: "w", Repositories: []RepositoryBundle{{
			StorageID: "s", DisplayPath: "p", RepoURL: "u",
			Operations: []Operation{{Kind: OperationRename, Path: "a", Target: "../b"}},
		}}},
	}
	for i, b := range cases {
		b := b
		if err := b.Validate(); err == nil {
			t.Fatalf("case %d should fail: %+v", i, b)
		}
	}
}

func TestTierA_ValidateOperations(t *testing.T) {
	valid := &Bundle{
		WorkspaceID: "w",
		Repositories: []RepositoryBundle{{
			StorageID:   "s",
			DisplayPath: "p",
			RepoURL:     "u",
			Operations: []Operation{
				{Kind: OperationUpsert, Path: "a/b.txt"},
				{Kind: OperationDelete, Path: "a/b.txt"},
				{Kind: OperationMkdir, Path: "a/dir"},
				{Kind: OperationRmdir, Path: "a/dir"},
				{Kind: OperationSymlink, Path: "a/link", Target: "a/b.txt"},
				{Kind: OperationRename, Path: "a/b.txt", Target: "a/c.txt"},
				{Kind: OperationChmod, Path: "a/b.txt", Mode: 0644},
			},
		}},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid bundle rejected: %v", err)
	}
	refs := valid.RepositoryRefs()
	if len(refs) != 1 || refs[0].StorageId != "s" || refs[0].RepoUrl != "u" {
		t.Fatalf("RepositoryRefs = %+v", refs)
	}
	if repo := valid.RepositoryByStorageID("s"); repo == nil || repo.DisplayPath != "p" {
		t.Fatalf("RepositoryByStorageID = %+v", repo)
	}
	if valid.RepositoryByStorageID("missing") != nil {
		t.Fatal("RepositoryByStorageID(missing) should be nil")
	}

	// JSON round-trip through Parse.
	data := []byte(`{"workspace_id":"w","repositories":[{"storage_id":"s","display_path":"p","repo_url":"u","operations":[{"kind":"upsert","path":"a"}]}]}`)
	if _, err := Parse(data); err != nil {
		t.Fatalf("Parse: %v", err)
	}
}

func TestTierA_IsSafeRelativePath(t *testing.T) {
	bad := []string{"", ".", "..", "../x", "/abs", "dir/.GIT/config", "a/.git"}
	for _, p := range bad {
		if isSafeRelativePath(p) {
			t.Fatalf("isSafeRelativePath(%q) = true, want false", p)
		}
	}
	good := []string{"a", "a/b", "./a", "a/../b", "dir/.gitignore", "a/b.txt"}
	for _, p := range good {
		if !isSafeRelativePath(p) {
			t.Fatalf("isSafeRelativePath(%q) = false, want true", p)
		}
	}
}

func TestTierA_SourceCommitBundleValidate(t *testing.T) {
	var nilBundle *SourceCommitBundle
	if err := nilBundle.Validate(); err == nil {
		t.Fatal("nil bundle should fail")
	}
	if nilBundle.RepositoryRefs() != nil || nilBundle.LocalCommitIDs() != nil {
		t.Fatal("nil accessors should be nil")
	}
	if nilBundle.RepositoryByStorageID("x") != nil {
		t.Fatal("nil RepositoryByStorageID should be nil")
	}

	if _, err := ParseSourceCommitBundle([]byte("not json")); err == nil {
		t.Fatal("invalid JSON should fail")
	}

	repo := SourceCommitRepository{StorageID: "s", DisplayPath: "p", RepoURL: "u", Branch: "b", BaseCommit: "c"}
	commit := SourceCommit{ID: "c1", Repositories: []SourceCommitRepository{repo}}
	cases := []SourceCommitBundle{
		{},
		{WorkspaceID: "w"},
		{WorkspaceID: "w", Commits: []SourceCommit{{Repositories: []SourceCommitRepository{repo}}}},
		{WorkspaceID: "w", Commits: []SourceCommit{commit, commit}},
		{WorkspaceID: "w", Commits: []SourceCommit{{ID: "c1"}}},
		{WorkspaceID: "w", Commits: []SourceCommit{{ID: "c1", Repositories: []SourceCommitRepository{{}}}}},
		{WorkspaceID: "w", Commits: []SourceCommit{{ID: "c1", Repositories: []SourceCommitRepository{repo, repo}}}},
		{WorkspaceID: "w", Commits: []SourceCommit{{ID: "c1", Repositories: []SourceCommitRepository{{StorageID: "s", RepoURL: "u", Branch: "b", BaseCommit: "c"}}}}},
		{WorkspaceID: "w", Commits: []SourceCommit{{ID: "c1", Repositories: []SourceCommitRepository{{StorageID: "s", DisplayPath: "p", Branch: "b", BaseCommit: "c"}}}}},
		{WorkspaceID: "w", Commits: []SourceCommit{{ID: "c1", Repositories: []SourceCommitRepository{{StorageID: "s", DisplayPath: "p", RepoURL: "u", BaseCommit: "c"}}}}},
		{WorkspaceID: "w", Commits: []SourceCommit{{ID: "c1", Repositories: []SourceCommitRepository{{StorageID: "s", DisplayPath: "p", RepoURL: "u", Branch: "b"}}}}},
		{WorkspaceID: "w", Commits: []SourceCommit{{ID: "c1", Repositories: []SourceCommitRepository{{
			StorageID: "s", DisplayPath: "p", RepoURL: "u", Branch: "b", BaseCommit: "c",
			Operations: []Operation{{Kind: "bogus", Path: "a"}},
		}}}}},
	}
	for i, b := range cases {
		b := b
		if err := b.Validate(); err == nil {
			t.Fatalf("case %d should fail", i)
		}
	}

	// Duplicate commit IDs are rejected.
	dup := SourceCommitBundle{WorkspaceID: "w", Commits: []SourceCommit{
		{ID: "dup", Repositories: []SourceCommitRepository{repo}},
		{ID: "dup", Repositories: []SourceCommitRepository{repo}},
	}}
	if err := dup.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate commit id") {
		t.Fatalf("duplicate commit id: %v", err)
	}

	good := SourceCommitBundle{WorkspaceID: "w", Commits: []SourceCommit{
		{ID: "c1", Repositories: []SourceCommitRepository{repo}},
		{ID: "c2", Repositories: []SourceCommitRepository{repo}},
	}}
	if err := good.Validate(); err != nil {
		t.Fatalf("valid bundle rejected: %v", err)
	}
	refs := good.RepositoryRefs()
	if len(refs) != 1 || refs[0].StorageId != "s" {
		t.Fatalf("RepositoryRefs should dedupe: %+v", refs)
	}
	if ids := good.LocalCommitIDs(); len(ids) != 2 || ids[0] != "c1" || ids[1] != "c2" {
		t.Fatalf("LocalCommitIDs = %v", ids)
	}
	if r := good.RepositoryByStorageID("s"); r == nil || r.DisplayPath != "p" {
		t.Fatalf("RepositoryByStorageID = %+v", r)
	}
	if good.RepositoryByStorageID("missing") != nil {
		t.Fatal("RepositoryByStorageID(missing) should be nil")
	}

	// ParseSourceCommitBundle round-trips a valid payload.
	payload := `{"workspace_id":"w","commits":[{"id":"c1","repositories":[{"storage_id":"s","display_path":"p","repo_url":"u","branch":"b","base_commit":"c"}]}]}`
	if _, err := ParseSourceCommitBundle([]byte(payload)); err != nil {
		t.Fatalf("ParseSourceCommitBundle: %v", err)
	}
}
