package router

import (
	"io"
	"log/slog"
	"testing"

	"github.com/radryc/monofs/internal/pqcrypto"
	"github.com/radryc/monofs/internal/workspacebundle"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func pqTestBundle() *workspacebundle.SourceCommitBundle {
	return &workspacebundle.SourceCommitBundle{
		WorkspaceID: "ws-pq",
		PrincipalID: "principal-pq",
		Commits: []workspacebundle.SourceCommit{{
			ID:      "local-pq-1",
			Message: "pq",
			Repositories: []workspacebundle.SourceCommitRepository{{
				StorageID:   "repo-pq",
				DisplayPath: "src/repo-pq",
				RepoURL:     "https://example.com/repo-pq",
				Branch:      "main",
				BaseCommit:  "deadbeef",
				Operations: []workspacebundle.Operation{{
					Kind:    workspacebundle.OperationUpsert,
					Path:    "a.go",
					Content: []byte("package a\n"),
				}},
			}},
		}},
	}
}

func TestVerifySourceCommitBundleModes(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	signer, err := pqcrypto.GenerateSigner("ci")
	if err != nil {
		t.Fatal(err)
	}
	pub, err := signer.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	verifier := pqcrypto.NewVerifier(pub)

	r := &Router{logger: logger, config: RouterConfig{PQVerifier: verifier}}
	unsigned := pqTestBundle()
	if err := r.verifySourceCommitBundle(unsigned); err != nil {
		t.Fatalf("migration mode should accept unsigned bundle: %v", err)
	}

	r.config.PQRequireCommitSignature = true
	if err := r.verifySourceCommitBundle(unsigned); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated for unsigned bundle, got %v", err)
	}

	signed := pqTestBundle()
	if err := signed.Sign(signer); err != nil {
		t.Fatal(err)
	}
	if err := r.verifySourceCommitBundle(signed); err != nil {
		t.Fatalf("signed bundle rejected: %v", err)
	}

	signed.Commits[0].Message = "tampered"
	if err := r.verifySourceCommitBundle(signed); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected tampered bundle rejection, got %v", err)
	}
}

func TestVerifySourceCommitBundleRequiresVerifier(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := &Router{logger: logger, config: RouterConfig{PQRequireCommitSignature: true}}
	if err := r.verifySourceCommitBundle(pqTestBundle()); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition, got %v", err)
	}
}
