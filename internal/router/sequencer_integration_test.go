package router

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/radryc/monofs/internal/commitstore"
	"github.com/radryc/monofs/internal/sequencer"
	"github.com/radryc/monofs/internal/workspacebundle"
)

func newSequencerTestRouter(t *testing.T) *Router {
	t.Helper()
	store, err := commitstore.Open(t.TempDir(), commitstore.Options{})
	if err != nil {
		t.Fatal(err)
	}
	seq, err := sequencer.New(sequencer.Config{
		WAL:               store,
		GroupCommitLinger: time.Millisecond,
		RequireRequestID:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	r := &Router{
		sequencer:      seq,
		sequencerStore: store,
		logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	t.Cleanup(func() { r.closeSequencer() })
	return r
}

func sourceBundleWith(repo workspacebundle.SourceCommitRepository) *workspacebundle.SourceCommitBundle {
	return &workspacebundle.SourceCommitBundle{
		WorkspaceID: "ws",
		Commits: []workspacebundle.SourceCommit{{
			ID:            "commit-1",
			Message:       "test",
			AuthorName:    "ada",
			CreatedAtUnix: time.Now().Unix(),
			Repositories:  []workspacebundle.SourceCommitRepository{repo},
		}},
	}
}

func TestDeltasFromOperations(t *testing.T) {
	deltas, err := deltasFromOperations([]workspacebundle.Operation{
		{Kind: workspacebundle.OperationUpsert, Path: "a.go", Mode: 0o644, Content: []byte("hello")},
		{Kind: workspacebundle.OperationUpsert, Path: "empty", Mode: 0o644},
		{Kind: workspacebundle.OperationUpsert, Path: "external", Mode: 0o644, BlobDigest: "sha3-256:abc", Size: 10},
		{Kind: workspacebundle.OperationDelete, Path: "gone"},
		{Kind: workspacebundle.OperationMkdir, Path: "dir"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(deltas) != 4 {
		t.Fatalf("deltas = %d, want 4", len(deltas))
	}
	if deltas[0].BlobDigest == "" || deltas[0].Size != 5 {
		t.Fatalf("content digest/size: %+v", deltas[0])
	}
	if deltas[1].BlobDigest == "" || deltas[1].Size != 0 {
		t.Fatalf("empty file digest: %+v", deltas[1])
	}
	if deltas[2].BlobDigest != "sha3-256:abc" || deltas[2].Size != 10 {
		t.Fatalf("external blob: %+v", deltas[2])
	}
	if deltas[3].Op != sequencer.DeltaDelete {
		t.Fatalf("delete op: %+v", deltas[3])
	}

	if _, err := deltasFromOperations([]workspacebundle.Operation{{
		Kind: workspacebundle.OperationUpsert, Path: "big", Size: 100,
	}}); err == nil {
		t.Fatal("expected missing blob_digest for external content to fail")
	}
}

func TestSequenceSourceCommitBundleAssignsGeneration(t *testing.T) {
	r := newSequencerTestRouter(t)
	bundle := sourceBundleWith(workspacebundle.SourceCommitRepository{
		StorageID:   "repo",
		DisplayPath: "src/repo",
		RepoURL:     "https://example.com/repo",
		Branch:      "main",
		BaseCommit:  "abc",
		Operations: []workspacebundle.Operation{{
			Kind: workspacebundle.OperationUpsert, Path: "a.go", Mode: 0o644, Content: []byte("hello"),
		}},
	})
	if err := r.sequenceSourceCommitBundle(context.Background(), bundle); err != nil {
		t.Fatal(err)
	}
	if got := bundle.Commits[0].Repositories[0].Generation; got != 1 {
		t.Fatalf("generation = %d, want 1", got)
	}
	if head, ok := r.sequencer.Head("repo", "main"); !ok || head != 1 {
		t.Fatalf("head = %d,%v", head, ok)
	}
}

func TestSequenceSourceCommitBundleDetectsConflict(t *testing.T) {
	r := newSequencerTestRouter(t)
	mk := func(id string, base uint64) *workspacebundle.SourceCommitBundle {
		b := sourceBundleWith(workspacebundle.SourceCommitRepository{
			StorageID:      "repo",
			DisplayPath:    "src/repo",
			RepoURL:        "https://example.com/repo",
			Branch:         "main",
			BaseCommit:     "abc",
			BaseGeneration: base,
			Operations: []workspacebundle.Operation{{
				Kind: workspacebundle.OperationUpsert, Path: "a.go", Mode: 0o644, Content: []byte("x"),
			}},
		})
		b.Commits[0].ID = id
		return b
	}
	if err := r.sequenceSourceCommitBundle(context.Background(), mk("c1", 0)); err != nil {
		t.Fatal(err)
	}
	if err := r.sequenceSourceCommitBundle(context.Background(), mk("c2", 1)); err != nil {
		t.Fatal(err)
	}
	err := r.sequenceSourceCommitBundle(context.Background(), mk("c3", 1))
	if err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("expected conflict error, got %v", err)
	}
}

func TestSequenceSourceCommitBundleSkipsNonFileOps(t *testing.T) {
	r := newSequencerTestRouter(t)
	bundle := sourceBundleWith(workspacebundle.SourceCommitRepository{
		StorageID:   "repo",
		DisplayPath: "src/repo",
		RepoURL:     "https://example.com/repo",
		Branch:      "main",
		BaseCommit:  "abc",
		Operations:  []workspacebundle.Operation{{Kind: workspacebundle.OperationMkdir, Path: "dir"}},
	})
	if err := r.sequenceSourceCommitBundle(context.Background(), bundle); err != nil {
		t.Fatal(err)
	}
	if got := bundle.Commits[0].Repositories[0].Generation; got != 0 {
		t.Fatalf("non-file commit got generation %d", got)
	}
}
