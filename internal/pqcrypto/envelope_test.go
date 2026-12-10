package pqcrypto

import (
	"bytes"
	"crypto/rand"
	"errors"
	"testing"
)

func randomDEK(t *testing.T) []byte {
	t.Helper()
	dek := make([]byte, DEKSize)
	if _, err := rand.Read(dek); err != nil {
		t.Fatal(err)
	}
	return dek
}

func TestEnvelopeRoundTripAndDomainSeparation(t *testing.T) {
	dek := randomDEK(t)
	aad := []byte("repo-1:pkg/router/server.go")
	plain := []byte("post-quantum protected source blob")

	sealed, err := Seal(dek, "epoch-2026-12", aad, plain)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	got, err := Open(dek, "epoch-2026-12", aad, sealed)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("plaintext mismatch: got %q, want %q", got, plain)
	}

	// Additional authenticated data must be required.
	if _, err := Open(dek, "epoch-2026-12", []byte("other"), sealed); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("expected AAD mismatch to fail with ErrDecrypt, got %v", err)
	}
	// Epoch confusion must be rejected before decryption.
	if _, err := Open(dek, "epoch-other", aad, sealed); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("expected epoch mismatch, got %v", err)
	}
	// Wrong key must fail.
	if _, err := Open(randomDEK(t), "epoch-2026-12", aad, sealed); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("expected wrong key to fail with ErrDecrypt, got %v", err)
	}
}

func TestEnvelopeFreshSaltAndNonce(t *testing.T) {
	dek := randomDEK(t)
	seenSalt := map[string]bool{}
	seenNonce := map[string]bool{}
	for i := 0; i < 64; i++ {
		sealed, err := Seal(dek, "e1", nil, []byte("same plaintext"))
		if err != nil {
			t.Fatal(err)
		}
		env, err := ParseEnvelope(sealed)
		if err != nil {
			t.Fatal(err)
		}
		if seenSalt[string(env.Salt)] {
			t.Fatal("salt repeated")
		}
		if seenNonce[string(env.Nonce)] {
			t.Fatal("nonce repeated")
		}
		seenSalt[string(env.Salt)] = true
		seenNonce[string(env.Nonce)] = true
	}
}

func TestEnvelopeTamperEveryRegion(t *testing.T) {
	dek := randomDEK(t)
	sealed, err := Seal(dek, "e1", []byte("aad"), []byte("payload"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(sealed); i += 7 {
		tampered := append([]byte(nil), sealed...)
		tampered[i] ^= 0x01
		if _, err := Open(dek, "e1", []byte("aad"), tampered); err == nil {
			t.Fatalf("tampering byte %d was not detected", i)
		}
	}
}

func TestEnvelopeRejectsTruncation(t *testing.T) {
	dek := randomDEK(t)
	sealed, err := Seal(dek, "e1", nil, []byte("payload"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(sealed); i++ {
		if _, err := Open(dek, "e1", nil, sealed[:i]); err == nil {
			t.Fatalf("truncation at %d was not detected", i)
		}
	}
}

func TestKeyRingRotation(t *testing.T) {
	ring, err := NewKeyRing("e2", map[string][]byte{"e1": randomDEK(t), "e2": randomDEK(t)})
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := ring.Seal(nil, []byte("data"))
	if err != nil {
		t.Fatal(err)
	}
	env, _ := ParseEnvelope(sealed)
	if env.EpochID != "e2" {
		t.Fatalf("active epoch = %q, want e2", env.EpochID)
	}
	if _, err := ring.Open(nil, sealed); err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := ring.SetActive("e1"); err != nil {
		t.Fatal(err)
	}
	sealed, err = ring.Seal(nil, []byte("data"))
	if err != nil {
		t.Fatal(err)
	}
	env, _ = ParseEnvelope(sealed)
	if env.EpochID != "e1" {
		t.Fatalf("active epoch = %q, want e1", env.EpochID)
	}
}

func TestDigestContentAddress(t *testing.T) {
	addr := ContentAddress([]byte("hello"))
	if got, err := DigestString(DigestSHA3256, []byte("hello")); err != nil || got != addr {
		t.Fatalf("ContentAddress = %q, want %q (err %v)", addr, got, err)
	}
	if err := VerifyDigest(addr, []byte("hello")); err != nil {
		t.Fatalf("VerifyDigest: %v", err)
	}
	if err := VerifyDigest(addr, []byte("tampered")); err == nil {
		t.Fatal("expected digest mismatch")
	}
	if _, _, err := ParseDigest("md5:abc"); err == nil {
		t.Fatal("expected unknown digest prefix to fail")
	}
}

func TestTranscriptFieldBoundaries(t *testing.T) {
	a := HashParts("domain", []byte("ab"), []byte("c"))
	b := HashParts("domain", []byte("a"), []byte("bc"))
	if bytes.Equal(a, b) {
		t.Fatal("length-prefixed transcript collided on shifted fields")
	}
	if bytes.Equal(HashParts("one", []byte("x")), HashParts("two", []byte("x"))) {
		t.Fatal("domain separation failed")
	}
}
