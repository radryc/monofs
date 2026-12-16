package backup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/radryc/monofs/internal/pqcrypto"
)

func TestSealAndOpenBlobPQ(t *testing.T) {
	kem, err := pqcrypto.GenerateKEMKeyPair("backup-kem-1")
	if err != nil {
		t.Fatal(err)
	}
	pub, err := kem.PublicKey()
	if err != nil {
		t.Fatal(err)
	}

	aad := []byte("unit=monofs-meta")
	plain := []byte("post-quantum backup payload")
	sealed, err := SealBlobPQ(pub, aad, plain)
	if err != nil {
		t.Fatalf("SealBlobPQ: %v", err)
	}

	got, err := OpenBlobPQ(kem, aad, sealed)
	if err != nil {
		t.Fatalf("OpenBlobPQ: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("got %q, want %q", got, plain)
	}

	if _, err := OpenBlobPQ(kem, []byte("wrong-aad"), sealed); err == nil {
		t.Fatal("expected AAD mismatch error")
	}
	tampered := append([]byte(nil), sealed...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := OpenBlobPQ(kem, aad, tampered); err == nil {
		t.Fatal("expected tamper error")
	}

	other, err := pqcrypto.GenerateKEMKeyPair("backup-kem-other")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenBlobPQ(other, aad, sealed); err == nil {
		t.Fatal("expected wrong key error")
	}
}

func TestManifestPQSignatureAndChainCompatibility(t *testing.T) {
	signer, err := pqcrypto.GenerateSigner("backup-signer-1")
	if err != nil {
		t.Fatal(err)
	}
	pub, err := signer.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	verifier := pqcrypto.NewVerifier(pub)

	m := testManifest([]byte("hello"))
	m.Version = 1
	m.Encryption = Encryption{Algorithm: EncryptionPQMLKEM, KeyID: "backup-kem-1"}

	hashBefore, err := m.Hash()
	if err != nil {
		t.Fatal(err)
	}
	if err := SignManifestPQ(signer, &m); err != nil {
		t.Fatalf("SignManifestPQ: %v", err)
	}
	hashAfter, err := m.Hash()
	if err != nil {
		t.Fatal(err)
	}
	if hashBefore != hashAfter {
		t.Fatalf("Manifest.Hash changed after signing: %q != %q", hashBefore, hashAfter)
	}
	if err := VerifyManifestSignaturePQ(verifier, m); err != nil {
		t.Fatalf("VerifyManifestSignaturePQ: %v", err)
	}

	// Tampering any manifest field must invalidate the hybrid signature.
	tampered := m
	tampered.ID = "snap-tampered"
	if err := VerifyManifestSignaturePQ(verifier, tampered); err == nil {
		t.Fatal("expected tampered manifest signature failure")
	}

	// Missing signature must fail with ErrMissingSignature.
	unsigned := testManifest([]byte("hello"))
	if err := VerifyManifestSignaturePQ(verifier, unsigned); !errors.Is(err, pqcrypto.ErrMissingSignature) {
		t.Fatalf("unsigned err = %v, want ErrMissingSignature", err)
	}
}

func TestSchedulerSignsManifestWhenPQSignerSet(t *testing.T) {
	dir := t.TempDir()
	outDir := filepath.Join(t.TempDir(), "manifests")
	if err := os.MkdirAll(filepath.Join(dir, "guardian"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "guardian", "state.json"), []byte("state"), 0o644); err != nil {
		t.Fatal(err)
	}
	signer, err := pqcrypto.GenerateSigner("sched-signer")
	if err != nil {
		t.Fatal(err)
	}
	pub, err := signer.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	verifier := pqcrypto.NewVerifier(pub)

	s := &Scheduler{
		Root:       dir,
		OutputDir:  outDir,
		IDPrefix:   "pq",
		Units:      []UnitSource{{Name: "guardian-state", Path: "guardian"}},
		Encryption: Encryption{Algorithm: EncryptionPQMLKEM},
		Retention:  Retention{Daily: 7},
		Now:        func() time.Time { return time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC) },
		PQSigner:   signer,
	}
	m, err := s.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if err := VerifyManifestSignaturePQ(verifier, m); err != nil {
		t.Fatalf("VerifyManifestSignaturePQ: %v", err)
	}
}
