package pqcrypto

import (
	"bytes"
	"errors"
	"testing"
)

func TestHybridSignVerify(t *testing.T) {
	signer, err := GenerateSigner("ci-2026")
	if err != nil {
		t.Fatal(err)
	}
	pub, err := signer.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	v := NewVerifier(pub)

	msg := []byte("commit intent digest")
	sig, err := signer.Sign("commit", msg)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Verify("commit", msg, sig); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if err := v.Verify("namespace", msg, sig); err == nil {
		t.Fatal("expected domain mismatch to fail")
	}
	if err := v.Verify("commit", []byte("tampered"), sig); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected tampered message to fail, got %v", err)
	}
}

func TestHybridSignatureRequiresBothHalves(t *testing.T) {
	signer, _ := GenerateSigner("k1")
	pub, _ := signer.PublicKey()
	v := NewVerifier(pub)
	msg := []byte("payload")
	sig, _ := signer.Sign("commit", msg)

	classicalOnly := &HybridSignature{KeyID: sig.KeyID, Suite: sig.Suite, Ed25519: sig.Ed25519}
	if err := v.Verify("commit", msg, classicalOnly); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected missing ML-DSA-65 to fail, got %v", err)
	}

	pqOnly := &HybridSignature{KeyID: sig.KeyID, Suite: sig.Suite, MLDSA65: sig.MLDSA65}
	if err := v.Verify("commit", msg, pqOnly); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected missing Ed25519 to fail, got %v", err)
	}
}

func TestHybridSignatureUnknownKeyAndSuite(t *testing.T) {
	signer, _ := GenerateSigner("k1")
	other, _ := GenerateSigner("k2")
	pub, _ := other.PublicKey()
	v := NewVerifier(pub)
	msg := []byte("payload")
	sig, _ := signer.Sign("commit", msg)

	if err := v.Verify("commit", msg, sig); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("expected unknown key, got %v", err)
	}
	pub1, _ := signer.PublicKey()
	v.AddKey(pub1)
	sig.Suite = "classical-downgrade"
	if err := v.Verify("commit", msg, sig); !errors.Is(err, ErrUnsupportedAlgorithm) {
		t.Fatalf("expected unsupported suite, got %v", err)
	}
}

func TestClassicalOnlyMode(t *testing.T) {
	signer, _ := GenerateSigner("k1")
	pub, _ := signer.PublicKey()
	v := NewVerifier(pub)
	v.SetMode(ModeClassicalOnly)
	msg := []byte("payload")
	sig, _ := signer.Sign("commit", msg)
	if err := v.Verify("commit", msg, sig); err != nil {
		t.Fatalf("classical-only verify: %v", err)
	}
}

func TestSignerKeyFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	signer, err := GenerateSigner("file-key")
	if err != nil {
		t.Fatal(err)
	}
	path := dir + "/signer.json"
	if err := SaveSignerFile(path, signer); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadSignerFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := loaded.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	origPub, _ := signer.PublicKey()
	if !bytes.Equal(pub.Ed25519, origPub.Ed25519) || !bytes.Equal(pub.MLDSA65, origPub.MLDSA65) {
		t.Fatal("loaded public key differs")
	}
	sig, err := loaded.Sign("commit", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	if err := NewVerifier(pub).Verify("commit", []byte("x"), sig); err != nil {
		t.Fatal(err)
	}
}

func TestVerifierFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	signer, _ := GenerateSigner("vk")
	pub, _ := signer.PublicKey()
	path := dir + "/verifier.json"
	if err := SaveVerifierFile(path, []*HybridPublicKey{pub}); err != nil {
		t.Fatal(err)
	}
	v, err := LoadVerifierFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sig, _ := signer.Sign("commit", []byte("payload"))
	if err := v.Verify("commit", []byte("payload"), sig); err != nil {
		t.Fatal(err)
	}
}
