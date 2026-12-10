package commitstore

import (
	"context"
	"testing"

	"github.com/radryc/monofs/internal/pqcrypto"
	"github.com/radryc/monofs/internal/sequencer"
)

func TestStoreAppendRecoverAndLoad(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	signer, err := pqcrypto.GenerateSigner("ci")
	if err != nil {
		t.Fatal(err)
	}
	intent := &sequencer.PushIntent{
		RequestID:   "r1",
		RepoID:      "repo",
		Branch:      "main",
		Author:      "ada",
		PrincipalID: "p1",
		TimestampNS: 123,
		Deltas: []sequencer.PathDelta{{
			CanonicalPath: "a/b.go",
			Op:            sequencer.DeltaModify,
			BlobDigest:    "sha3-256:abc",
			Mode:          0o644,
			Size:          10,
		}},
	}
	if err := intent.Sign(signer); err != nil {
		t.Fatal(err)
	}
	rec1 := &sequencer.CommitRecord{
		RequestID: "r1", RepoID: "repo", Branch: "main", Generation: 1,
		Author: "ada", PrincipalID: "p1", TimestampNS: 123,
		Deltas: intent.Deltas, Signature: intent.Signature,
	}
	rec2 := &sequencer.CommitRecord{
		RequestID: "r2", RepoID: "repo", Branch: "main", Generation: 2,
		Author: "ada", PrincipalID: "p1", TimestampNS: 124,
		Deltas: []sequencer.PathDelta{{
			CanonicalPath: "a/c.go", Op: sequencer.DeltaAdd, BlobDigest: "sha3-256:def",
		}},
	}
	if err := store.AppendBatch(context.Background(), []*sequencer.CommitRecord{rec1, rec2}); err != nil {
		t.Fatal(err)
	}

	heads, err := store.Recover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(heads) != 1 || heads[0].Generation != 2 || heads[0].RepoID != "repo" || heads[0].Branch != "main" {
		t.Fatalf("unexpected heads: %+v", heads)
	}

	versions, err := store.LoadVersions(context.Background(), "repo", "main", 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if versions["a/b.go"] != 1 || versions["a/c.go"] != 2 {
		t.Fatalf("unexpected versions: %+v", versions)
	}

	loaded, err := store.LoadRecord(context.Background(), "repo", "main", 1)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Signature == nil {
		t.Fatal("signature was not loaded")
	}
	pub, _ := signer.PublicKey()
	if err := pqcrypto.NewVerifier(pub).Verify(sequencer.SigningDomain, intent.SigningDigest(), loaded.Signature); err != nil {
		t.Fatalf("loaded signature does not verify: %v", err)
	}
}

func TestStoreRejectsNonContiguousGeneration(t *testing.T) {
	store, err := Open(t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	rec := &sequencer.CommitRecord{RepoID: "repo", Branch: "main", Generation: 5}
	if err := store.AppendBatch(context.Background(), []*sequencer.CommitRecord{rec}); err == nil {
		t.Fatal("expected non-contiguous generation to fail")
	}
}

func TestStoreRecoversAfterReopen(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AppendBatch(context.Background(), []*sequencer.CommitRecord{{
		RepoID: "repo", Branch: "main", Generation: 1,
		Deltas: []sequencer.PathDelta{{CanonicalPath: "a", Op: sequencer.DeltaAdd, BlobDigest: "d"}},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store2, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()
	heads, err := store2.Recover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(heads) != 1 || heads[0].Generation != 1 {
		t.Fatalf("unexpected recovered heads: %+v", heads)
	}
}
