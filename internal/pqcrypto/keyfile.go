package pqcrypto

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// signerWire is the on-disk private signing key format. The file contains
// secret key material and is written with 0600 permissions.
type signerWire struct {
	KeyID       string `json:"key_id"`
	Ed25519     string `json:"ed25519_private"`
	MLDSA65     string `json:"mldsa65_private"`
	Description string `json:"description,omitempty"`
}

// MarshalJSON serialises a signer for an operator key file.
func (s *Signer) MarshalJSON() ([]byte, error) {
	if s == nil || len(s.ed25519) == 0 || s.mldsa == nil {
		return nil, fmt.Errorf("%w: uninitialised signer", ErrInvalidKeySize)
	}
	return json.Marshal(signerWire{
		KeyID:   s.KeyID,
		Ed25519: mustBase64(s.ed25519),
		MLDSA65: mustBase64(s.mldsa.Bytes()),
	})
}

// UnmarshalJSON parses a private signing key file.
func (s *Signer) UnmarshalJSON(data []byte) error {
	var w signerWire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	ed, err := decodeBase64(w.Ed25519)
	if err != nil {
		return fmt.Errorf("pqcrypto: ed25519 private: %w", err)
	}
	pq, err := decodeBase64(w.MLDSA65)
	if err != nil {
		return fmt.Errorf("pqcrypto: mldsa65 private: %w", err)
	}
	parsed, err := NewSigner(w.KeyID, ed, pq)
	if err != nil {
		return err
	}
	*s = *parsed
	return nil
}

// SaveSignerFile writes a private signing key with 0600 permissions.
func SaveSignerFile(path string, s *Signer) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeSecretFile(path, data)
}

// LoadSignerFile reads a private signing key file.
func LoadSignerFile(path string) (*Signer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s := &Signer{}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, fmt.Errorf("pqcrypto: signer file %q: %w", path, err)
	}
	return s, nil
}

// verifierWire is an operator-facing verifier key set.
type verifierWire struct {
	Keys []*HybridPublicKey `json:"keys"`
}

// SaveVerifierFile writes a public verifier key set.
func SaveVerifierFile(path string, keys []*HybridPublicKey) error {
	data, err := json.MarshalIndent(verifierWire{Keys: keys}, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, data, 0o644)
}

// LoadVerifierFile reads a public verifier key set.
func LoadVerifierFile(path string) (*Verifier, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var w verifierWire
	if err := json.Unmarshal(data, &w); err != nil {
		return nil, fmt.Errorf("pqcrypto: verifier file %q: %w", path, err)
	}
	v := NewVerifier()
	for _, key := range w.Keys {
		if key == nil {
			continue
		}
		if err := v.AddKey(key); err != nil {
			return nil, fmt.Errorf("pqcrypto: verifier file %q: %w", path, err)
		}
	}
	if len(v.keys) == 0 {
		return nil, fmt.Errorf("pqcrypto: verifier file %q has no keys", path)
	}
	return v, nil
}

// SaveKEMKeyFile writes a KEM private key with 0600 permissions.
func SaveKEMKeyFile(path string, k *KEMKeyPair) error {
	data, err := json.MarshalIndent(k, "", "  ")
	if err != nil {
		return err
	}
	return writeSecretFile(path, data)
}

// LoadKEMKeyFile reads a KEM private key file.
func LoadKEMKeyFile(path string) (*KEMKeyPair, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	k := &KEMKeyPair{}
	if err := json.Unmarshal(data, k); err != nil {
		return nil, fmt.Errorf("pqcrypto: kem key file %q: %w", path, err)
	}
	return k, nil
}

// SaveKEMPublicKeyFile writes a KEM public key.
func SaveKEMPublicKeyFile(path string, k *KEMPublicKey) error {
	data, err := json.MarshalIndent(k, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, data, 0o644)
}

// LoadKEMPublicKeyFile reads a KEM public key file.
func LoadKEMPublicKeyFile(path string) (*KEMPublicKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	k := &KEMPublicKey{}
	if err := json.Unmarshal(data, k); err != nil {
		return nil, fmt.Errorf("pqcrypto: kem public key file %q: %w", path, err)
	}
	return k, nil
}

// SaveWrappedDEKFile writes a wrapped DEK.
func SaveWrappedDEKFile(path string, w *WrappedDEK) error {
	data, err := w.Bytes()
	if err != nil {
		return err
	}
	return writeFile(path, data, 0o644)
}

// LoadWrappedDEKFile reads a wrapped DEK.
func LoadWrappedDEKFile(path string) (*WrappedDEK, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	w, err := ParseWrappedDEK(data)
	if err != nil {
		return nil, fmt.Errorf("pqcrypto: wrapped dek file %q: %w", path, err)
	}
	return w, nil
}

// LoadOrCreateSignerFile loads keyID's signing key, generating it on first
// use. This is convenient for development; production deployments should
// provision keys through their secret manager.
func LoadOrCreateSignerFile(path, keyID string) (*Signer, error) {
	if _, err := os.Stat(path); err == nil {
		return LoadSignerFile(path)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	s, err := GenerateSigner(keyID)
	if err != nil {
		return nil, err
	}
	if err := SaveSignerFile(path, s); err != nil {
		return nil, err
	}
	return s, nil
}

// LoadOrCreateKEMKeyFile loads a KEM key pair, generating it on first use.
func LoadOrCreateKEMKeyFile(path, keyID string) (*KEMKeyPair, error) {
	if _, err := os.Stat(path); err == nil {
		return LoadKEMKeyFile(path)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	k, err := GenerateKEMKeyPair(keyID)
	if err != nil {
		return nil, err
	}
	if err := SaveKEMKeyFile(path, k); err != nil {
		return nil, err
	}
	return k, nil
}

func writeSecretFile(path string, data []byte) error {
	return writeFile(path, data, 0o600)
}

func writeFile(path string, data []byte, mode os.FileMode) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".pqcrypto-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
