package backup

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/radryc/monofs/internal/pqcrypto"
)

const (
	// EncryptionPQMLKEM identifies hybrid X25519 + ML-KEM-768 DEK wrapping with
	// AES-256-GCM (HKDF-SHA3-256) payload envelopes.
	EncryptionPQMLKEM = "pq-mlkem"

	// ManifestSignatureDomain separates backup manifest signatures from other
	// hybrid Ed25519 + ML-DSA-65 transcripts.
	ManifestSignatureDomain = "strata-backup-manifest-v1"

	pqBlobMagic   = "SBQP"
	pqBlobVersion = byte(1)
)

// SealBlobPQ encrypts plaintext under a fresh 32-byte DEK using AES-256-GCM
// (HKDF-SHA3-256) and encapsulates that DEK to pub with X25519 + ML-KEM-768.
func SealBlobPQ(pub *pqcrypto.KEMPublicKey, aad, plaintext []byte) ([]byte, error) {
	if pub == nil {
		return nil, errors.New("backup: KEM public key is required")
	}
	dek, err := pqcrypto.GenerateDEK()
	if err != nil {
		return nil, err
	}
	defer zeroizeBytes(dek)

	wrapped, err := pub.SealDEK(dek)
	if err != nil {
		return nil, err
	}
	wrappedBytes, err := wrapped.Bytes()
	if err != nil {
		return nil, err
	}
	envBytes, err := pqcrypto.Seal(dek, pub.KeyID, aad, plaintext)
	if err != nil {
		return nil, err
	}

	out := make([]byte, 4+1+4+len(wrappedBytes)+len(envBytes))
	copy(out[:4], pqBlobMagic)
	out[4] = pqBlobVersion
	binary.BigEndian.PutUint32(out[5:9], uint32(len(wrappedBytes)))
	copy(out[9:9+len(wrappedBytes)], wrappedBytes)
	copy(out[9+len(wrappedBytes):], envBytes)
	return out, nil
}

// OpenBlobPQ decapsulates the DEK with key and decrypts a blob sealed by SealBlobPQ.
func OpenBlobPQ(key *pqcrypto.KEMKeyPair, aad, sealed []byte) ([]byte, error) {
	if key == nil {
		return nil, errors.New("backup: KEM private key is required")
	}
	if len(sealed) < 9 || string(sealed[:4]) != pqBlobMagic {
		return nil, errors.New("backup: invalid post-quantum blob header")
	}
	if sealed[4] != pqBlobVersion {
		return nil, fmt.Errorf("backup: unsupported post-quantum blob version %d", sealed[4])
	}
	wrappedLen := int(binary.BigEndian.Uint32(sealed[5:9]))
	if wrappedLen <= 0 || len(sealed) < 9+wrappedLen+1 {
		return nil, errors.New("backup: truncated post-quantum wrapped DEK")
	}
	wrapped, err := pqcrypto.ParseWrappedDEK(sealed[9 : 9+wrappedLen])
	if err != nil {
		return nil, err
	}
	dek, err := key.OpenDEK(wrapped)
	if err != nil {
		return nil, err
	}
	defer zeroizeBytes(dek)
	return pqcrypto.Open(dek, wrapped.KeyID, aad, sealed[9+wrappedLen:])
}

// SignManifestPQ attaches a hybrid Ed25519 + ML-DSA-65 signature over m's
// canonical fields.
func SignManifestPQ(signer *pqcrypto.Signer, m *Manifest) error {
	if signer == nil {
		return errors.New("backup: PQ signer is required")
	}
	if m == nil {
		return errors.New("backup: manifest is required")
	}
	payload, err := canonicalManifestPayload(*m)
	if err != nil {
		return err
	}
	sig, err := signer.Sign(ManifestSignatureDomain, payload)
	if err != nil {
		return err
	}
	m.Signature = sig
	return nil
}

// VerifyManifestSignaturePQ verifies m's hybrid Ed25519 + ML-DSA-65 signature
// against verifier in ModeHybrid (both halves must verify).
func VerifyManifestSignaturePQ(verifier *pqcrypto.Verifier, m Manifest) error {
	if verifier == nil {
		return errors.New("backup: PQ verifier is required")
	}
	if m.Signature == nil {
		return pqcrypto.ErrMissingSignature
	}
	payload, err := canonicalManifestPayload(m)
	if err != nil {
		return err
	}
	return verifier.Verify(ManifestSignatureDomain, payload, m.Signature)
}

func canonicalManifestPayload(m Manifest) ([]byte, error) {
	canonical := struct {
		Version      int            `json:"version"`
		ID           string         `json:"id"`
		CreatedAt    any            `json:"createdAt"`
		Units        []UnitSnapshot `json:"units"`
		Encryption   Encryption     `json:"encryption"`
		Retention    Retention      `json:"retention"`
		PreviousID   string         `json:"previousId,omitempty"`
		PreviousHash string         `json:"previousHash,omitempty"`
	}{
		Version:      m.Version,
		ID:           m.ID,
		CreatedAt:    m.CreatedAt.UTC(),
		Units:        m.Units,
		Encryption:   m.Encryption,
		Retention:    m.Retention,
		PreviousID:   m.PreviousID,
		PreviousHash: m.PreviousHash,
	}
	return json.Marshal(canonical)
}

func zeroizeBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
