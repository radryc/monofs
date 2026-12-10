package client

import (
	"testing"

	"github.com/radryc/monofs/internal/pqcrypto"
	"github.com/radryc/monofs/internal/workspacebundle"
)

func signedPushBundle(t *testing.T, signer *pqcrypto.Signer) *workspacebundle.SourceCommitBundle {
	t.Helper()
	b := &workspacebundle.SourceCommitBundle{
		WorkspaceID:   "ws-signed",
		PrincipalID:   "principal",
		LogicalBranch: "main",
		Commits: []workspacebundle.SourceCommit{{
			ID:      "local-1",
			Message: "msg",
			Repositories: []workspacebundle.SourceCommitRepository{{
				StorageID:   "repo",
				DisplayPath: "src/repo",
				RepoURL:     "https://example.com/repo",
				Branch:      "main",
				BaseCommit:  "abc",
				Operations: []workspacebundle.Operation{{
					Kind:    workspacebundle.OperationUpsert,
					Path:    "a.go",
					Content: []byte("package a\n"),
				}},
			}},
		}},
	}
	if signer != nil {
		if err := b.Sign(signer); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

func TestNormalizePreservesSignedBundle(t *testing.T) {
	signer, err := pqcrypto.GenerateSigner("c1")
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := signer.PublicKey()
	bundle := signedPushBundle(t, signer)

	normalized, err := normalizeSourceCommitBundleForPush(bundle, "ignored-client")
	if err != nil {
		t.Fatal(err)
	}
	if normalized.Signature == nil {
		t.Fatal("signature was dropped during normalization")
	}
	if err := normalized.VerifySignature(pqcrypto.NewVerifier(pub)); err != nil {
		t.Fatalf("signature no longer verifies after normalization: %v", err)
	}
	if normalized.WorkspaceID != bundle.WorkspaceID ||
		normalized.PrincipalID != bundle.PrincipalID ||
		normalized.LogicalBranch != bundle.LogicalBranch {
		t.Fatal("signed fields were mutated during normalization")
	}
}

func TestNormalizeTrimsUnsignedBundle(t *testing.T) {
	bundle := signedPushBundle(t, nil)
	bundle.WorkspaceID = "  ws  "
	bundle.PrincipalID = "  p  "
	bundle.LogicalBranch = "  main  "
	normalized, err := normalizeSourceCommitBundleForPush(bundle, "client")
	if err != nil {
		t.Fatal(err)
	}
	if normalized.WorkspaceID != "ws" || normalized.PrincipalID != "p" || normalized.LogicalBranch != "main" {
		t.Fatalf("normalization did not trim: %+v", normalized)
	}
}

func TestNormalizeRejectsSignedBundleWithoutWorkspaceID(t *testing.T) {
	signer, _ := pqcrypto.GenerateSigner("c1")
	bundle := signedPushBundle(t, signer)
	bundle.WorkspaceID = ""
	if _, err := normalizeSourceCommitBundleForPush(bundle, "client"); err == nil {
		t.Fatal("expected signed bundle without workspace_id to fail")
	}
}
