package workspacebundle

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/radryc/monofs/internal/pqcrypto"
)

func signTestBundle() *SourceCommitBundle {
	return &SourceCommitBundle{
		WorkspaceID:   "ws-1",
		PrincipalID:   "principal-1",
		LogicalBranch: "feature/pq",
		Commits: []SourceCommit{{
			ID:            "local-1",
			ParentID:      "",
			Message:       "sign me",
			AuthorName:    "Ada",
			AuthorEmail:   "ada@example.com",
			CreatedAtUnix: 1_700_000_000,
			Repositories: []SourceCommitRepository{{
				StorageID:   "repo-1",
				DisplayPath: "src/repo-1",
				RepoURL:     "https://example.com/repo-1",
				Branch:      "main",
				BaseCommit:  "abcdef",
				Operations: []Operation{{
					Kind:    OperationUpsert,
					Path:    "pkg/a.go",
					Mode:    0o644,
					Content: []byte("package a\n"),
				}},
			}},
		}},
	}
}

func TestSourceCommitBundleSignAndVerify(t *testing.T) {
	signer, err := pqcrypto.GenerateSigner("client-1")
	if err != nil {
		t.Fatal(err)
	}
	pub, err := signer.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	verifier := pqcrypto.NewVerifier(pub)

	bundle := signTestBundle()
	if err := bundle.Sign(signer); err != nil {
		t.Fatal(err)
	}
	if bundle.Signature == nil {
		t.Fatal("signature not set")
	}
	if err := bundle.VerifySignature(verifier); err != nil {
		t.Fatalf("VerifySignature: %v", err)
	}

	// Any field mutation must invalidate the signature.
	tampered := signTestBundle()
	tampered.Signature = bundle.Signature
	tampered.Commits[0].Repositories[0].Operations[0].Content = []byte("package evil\n")
	if err := tampered.VerifySignature(verifier); err == nil {
		t.Fatal("tampered content verified")
	}

	// Missing signature is distinguishable for migration mode.
	unsigned := signTestBundle()
	if err := unsigned.VerifySignature(verifier); !errors.Is(err, pqcrypto.ErrMissingSignature) {
		t.Fatalf("expected ErrMissingSignature, got %v", err)
	}

	// Unknown signer key id fails.
	other, _ := pqcrypto.GenerateSigner("client-2")
	otherPub, _ := other.PublicKey()
	if err := bundle.VerifySignature(pqcrypto.NewVerifier(otherPub)); !errors.Is(err, pqcrypto.ErrUnknownKey) {
		t.Fatalf("expected ErrUnknownKey, got %v", err)
	}
}

func TestSourceCommitBundleSignatureSurvivesJSON(t *testing.T) {
	signer, _ := pqcrypto.GenerateSigner("client-json")
	pub, _ := signer.PublicKey()
	bundle := signTestBundle()
	if err := bundle.Sign(signer); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseSourceCommitBundle(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := parsed.VerifySignature(pqcrypto.NewVerifier(pub)); err != nil {
		t.Fatalf("signature did not survive JSON round trip: %v", err)
	}
}
