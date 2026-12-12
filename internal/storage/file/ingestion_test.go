package file

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	gitplumbing "github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"

	"github.com/radryc/monofs/internal/storage"
)

func TestType(t *testing.T) {
	t.Parallel()

	backend := NewFileIngestionBackend()
	if got := backend.Type(); got != storage.IngestionTypeFile {
		t.Fatalf("Type = %q, want %q", got, storage.IngestionTypeFile)
	}
}

func TestValidate(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	file := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	backend := NewFileIngestionBackend()
	if err := backend.Validate(context.Background(), filepath.Join(dir, "missing"), nil); err == nil {
		t.Fatal("Validate accepted a missing path")
	}
	if err := backend.Validate(context.Background(), file, nil); err == nil {
		t.Fatal("Validate accepted a regular file")
	}
	if err := backend.Validate(context.Background(), dir, nil); err != nil {
		t.Fatalf("Validate(dir): %v", err)
	}
}

func TestPlainDirectoryIngestion(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	content := []byte("hello world")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "nested", "b.txt"), []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "a.txt"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}

	backend := NewFileIngestionBackend().(*FileIngestionBackend)
	config := map[string]string{"repo_id": fmt.Sprintf("plain-%d", time.Now().UnixNano())}
	if err := backend.Initialize(ctx, dir, config); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	// Add a .git directory after initialization so the walker's skip branch is
	// exercised without being treated as a real repository.
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "ignored"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if backend.isGitRepo {
		t.Fatal("plain directory detected as a git repo")
	}
	if backend.branch != "default" {
		t.Fatalf("branch = %q", backend.branch)
	}
	if config["commit_hash"] == "" || config["commit_message"] != "Local directory upload" {
		t.Fatalf("unexpected config: %v", config)
	}

	found := map[string]storage.FileMetadata{}
	if err := backend.WalkFiles(ctx, func(meta storage.FileMetadata) error {
		found[meta.Path] = meta
		return nil
	}); err != nil {
		t.Fatalf("WalkFiles: %v", err)
	}
	if len(found) != 2 {
		t.Fatalf("walked %d files, want 2: %v", len(found), found)
	}
	a, ok := found["a.txt"]
	if !ok {
		t.Fatalf("a.txt not walked: %v", found)
	}
	wantHash := fmt.Sprintf("%x", sha256.Sum256(content))
	if a.ContentHash != wantHash || string(a.Content) != "hello world" {
		t.Fatalf("a.txt metadata = %+v", a)
	}
	if a.Metadata["branch"] != "default" || a.Metadata["repo_url"] != dir {
		t.Fatalf("a.txt backend metadata = %v", a.Metadata)
	}
	if _, ok := found[filepath.Join("nested", "b.txt")]; !ok {
		t.Fatalf("nested file not walked: %v", found)
	}
	if _, ok := found[filepath.Join(".git", "ignored")]; ok {
		t.Fatal(".git content was walked")
	}
	if _, ok := found["link"]; ok {
		t.Fatal("symlink was walked")
	}

	meta, err := backend.GetMetadata(ctx, "a.txt")
	if err != nil {
		t.Fatalf("GetMetadata: %v", err)
	}
	if meta.Size != uint64(len(content)) || meta.Path != "a.txt" {
		t.Fatalf("metadata = %+v", meta)
	}
	if _, err := backend.GetMetadata(ctx, "missing.txt"); err == nil {
		t.Fatal("GetMetadata accepted a missing file")
	}

	if err := backend.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
}

func TestPlainWalkStopsOnCallbackError(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	backend := NewFileIngestionBackend().(*FileIngestionBackend)
	if err := backend.Initialize(ctx, dir, map[string]string{"repo_id": fmt.Sprintf("stop-%d", time.Now().UnixNano())}); err != nil {
		t.Fatal(err)
	}

	wantErr := fmt.Errorf("stop here")
	got := backend.WalkFiles(ctx, func(storage.FileMetadata) error { return wantErr })
	if got != wantErr {
		t.Fatalf("WalkFiles error = %v, want %v", got, wantErr)
	}
}

func TestInitializeDerivesRepoID(t *testing.T) {
	dir := t.TempDir()
	backend := NewFileIngestionBackend().(*FileIngestionBackend)
	config := map[string]string{}
	if err := backend.Initialize(context.Background(), dir, config); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if backend.repoID != filepath.Base(dir) {
		t.Fatalf("repoID = %q, want %q", backend.repoID, filepath.Base(dir))
	}
}

func TestGitRepositoryIngestion(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatalf("PlainInit: %v", err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("Worktree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Add("main.go"); err != nil {
		t.Fatalf("Add: %v", err)
	}
	commit, err := wt.Commit("initial commit", &git.CommitOptions{
		Author: &object.Signature{Name: "tester", Email: "tester@example.com", When: time.Now()},
	})
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}

	backend := NewFileIngestionBackend().(*FileIngestionBackend)
	config := map[string]string{"repo_id": fmt.Sprintf("git-%d", time.Now().UnixNano())}
	if err := backend.Initialize(ctx, dir, config); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	defer backend.Cleanup()

	if !backend.isGitRepo {
		t.Fatal("git repo not detected")
	}
	if config["commit_hash"] != commit.String() {
		t.Fatalf("commit_hash = %q, want %q", config["commit_hash"], commit.String())
	}
	if config["commit_message"] != "initial commit" {
		t.Fatalf("commit_message = %q", config["commit_message"])
	}

	found := map[string]storage.FileMetadata{}
	if err := backend.WalkFiles(ctx, func(meta storage.FileMetadata) error {
		found[meta.Path] = meta
		return nil
	}); err != nil {
		t.Fatalf("WalkFiles: %v", err)
	}
	meta, ok := found["main.go"]
	if !ok {
		t.Fatalf("main.go not walked: %v", found)
	}
	if meta.Metadata["branch"] != backend.branch || meta.ContentHash == "" {
		t.Fatalf("git metadata = %+v", meta)
	}

	got, err := backend.GetMetadata(ctx, "main.go")
	if err != nil {
		t.Fatalf("GetMetadata: %v", err)
	}
	if got.Path != "main.go" || got.ContentHash == "" {
		t.Fatalf("git GetMetadata = %+v", got)
	}
	if _, err := backend.GetMetadata(ctx, "missing.go"); err == nil {
		t.Fatal("GetMetadata accepted a missing git file")
	}
}

func TestInitializeMissingRepository(t *testing.T) {
	ctx := context.Background()
	backend := NewFileIngestionBackend().(*FileIngestionBackend)
	missing := filepath.Join(t.TempDir(), "missing")
	// Initialize treats a non-git path as a plain directory; the missing path
	// surfaces when the directory is walked.
	if err := backend.Initialize(ctx, missing, map[string]string{"repo_id": fmt.Sprintf("missing-%d", time.Now().UnixNano())}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if err := backend.WalkFiles(ctx, func(storage.FileMetadata) error { return nil }); err == nil {
		t.Fatal("WalkFiles accepted a missing directory")
	}
}

func TestCleanupWithoutGitRepo(t *testing.T) {
	t.Parallel()

	backend := &FileIngestionBackend{}
	if err := backend.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
}

func TestGitRepositoryRefSelection(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatalf("PlainInit: %v", err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("Worktree: %v", err)
	}
	sig := &object.Signature{Name: "tester", Email: "tester@example.com", When: time.Now()}

	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Add("a.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Commit("initial commit", &git.CommitOptions{Author: sig}); err != nil {
		t.Fatal(err)
	}

	head, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	if err := wt.Checkout(&git.CheckoutOptions{
		Branch: gitplumbing.NewBranchReferenceName("feature"),
		Create: true,
		Hash:   head.Hash(),
	}); err != nil {
		t.Fatalf("Checkout: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Add("b.txt"); err != nil {
		t.Fatal(err)
	}
	featureCommit, err := wt.Commit("feature commit", &git.CommitOptions{Author: sig})
	if err != nil {
		t.Fatal(err)
	}

	backend := NewFileIngestionBackend().(*FileIngestionBackend)
	config := map[string]string{
		"repo_id": fmt.Sprintf("ref-%d", time.Now().UnixNano()),
		"branch":  "feature",
	}
	if err := backend.Initialize(ctx, dir, config); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	defer backend.Cleanup()

	if backend.branch != "feature" {
		t.Fatalf("branch = %q, want feature", backend.branch)
	}
	if config["commit_hash"] != featureCommit.String() {
		t.Fatalf("commit_hash = %q, want %q", config["commit_hash"], featureCommit)
	}
	if config["commit_message"] != "feature commit" {
		t.Fatalf("commit_message = %q", config["commit_message"])
	}

	found := map[string]bool{}
	if err := backend.WalkFiles(ctx, func(meta storage.FileMetadata) error {
		found[meta.Path] = true
		return nil
	}); err != nil {
		t.Fatalf("WalkFiles: %v", err)
	}
	if !found["a.txt"] || !found["b.txt"] {
		t.Fatalf("walked files = %v, want a.txt and b.txt", found)
	}
}
