package pqcrypto

import (
	"bytes"
	"errors"
	"testing"
)

func TestKEMWrapUnwrapHybrid(t *testing.T) {
	kp, err := GenerateKEMKeyPair("repo-1-2026-12")
	if err != nil {
		t.Fatal(err)
	}
	pub, err := kp.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	dek := randomDEK(t)
	wrapped, err := pub.SealDEK(dek)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := wrapped.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseWrappedDEK(raw)
	if err != nil {
		t.Fatal(err)
	}
	got, err := kp.OpenDEK(parsed)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, dek) {
		t.Fatal("unwrapped DEK differs")
	}
	if wrapped.Algorithm != KEMHybrid {
		t.Fatalf("algorithm = %q, want %q", wrapped.Algorithm, KEMHybrid)
	}
}

func TestKEMUnwrapRejectsWrongKeyAndTamper(t *testing.T) {
	kp, _ := GenerateKEMKeyPair("k1")
	other, _ := GenerateKEMKeyPair("k2")
	pub, _ := kp.PublicKey()
	dek := randomDEK(t)
	wrapped, _ := pub.SealDEK(dek)

	if _, err := other.OpenDEK(wrapped); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("expected key id mismatch, got %v", err)
	}

	raw, _ := wrapped.Bytes()
	for i := 0; i < len(raw); i += 13 {
		tampered := append([]byte(nil), raw...)
		tampered[i] ^= 0x01
		parsed, err := ParseWrappedDEK(tampered)
		if err != nil {
			continue
		}
		if _, err := kp.OpenDEK(parsed); err == nil {
			t.Fatalf("tampering byte %d was not detected", i)
		}
	}
}

func TestKEMRejectsTruncation(t *testing.T) {
	kp, _ := GenerateKEMKeyPair("k1")
	pub, _ := kp.PublicKey()
	wrapped, _ := pub.SealDEK(randomDEK(t))
	raw, _ := wrapped.Bytes()
	for i := 0; i < len(raw); i++ {
		parsed, err := ParseWrappedDEK(raw[:i])
		if err != nil {
			continue
		}
		if _, err := kp.OpenDEK(parsed); err == nil {
			t.Fatalf("truncation at %d was not detected", i)
		}
	}
}

func TestKEMKeyFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	kp, err := GenerateKEMKeyPair("kb")
	if err != nil {
		t.Fatal(err)
	}
	keyPath := dir + "/kem.json"
	pubPath := dir + "/kem.pub.json"
	if err := SaveKEMKeyFile(keyPath, kp); err != nil {
		t.Fatal(err)
	}
	pub, _ := kp.PublicKey()
	if err := SaveKEMPublicKeyFile(pubPath, pub); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadKEMKeyFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	loadedPub, err := LoadKEMPublicKeyFile(pubPath)
	if err != nil {
		t.Fatal(err)
	}
	dek := randomDEK(t)
	wrapped, err := loadedPub.SealDEK(dek)
	if err != nil {
		t.Fatal(err)
	}
	wrappedPath := dir + "/dek.wrapped"
	if err := SaveWrappedDEKFile(wrappedPath, wrapped); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveKEMDEK(keyPath, wrappedPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, dek) {
		t.Fatal("resolved DEK differs")
	}
	if _, err := loaded.OpenDEK(wrapped); err != nil {
		t.Fatal(err)
	}
}

func TestKEMProviderContract(t *testing.T) {
	kp, _ := GenerateKEMKeyPair("provider")
	provider, err := NewKEMKeyProvider(kp)
	if err != nil {
		t.Fatal(err)
	}
	dek := randomDEK(t)
	wrapped, err := provider.WrapDEK(nil, dek)
	if err != nil {
		t.Fatal(err)
	}
	got, err := provider.UnwrapDEK(nil, provider.KeyID(), wrapped)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, dek) {
		t.Fatal("provider DEK differs")
	}
}
