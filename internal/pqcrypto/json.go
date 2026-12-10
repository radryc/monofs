package pqcrypto

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
)

// ParseSignerJSON parses a private signing key from JSON.
func ParseSignerJSON(data []byte) (*Signer, error) {
	s := &Signer{}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, fmt.Errorf("pqcrypto: parse signer: %w", err)
	}
	return s, nil
}

// SignerJSON returns the JSON representation of a signing key.
func SignerJSON(s *Signer) ([]byte, error) {
	return json.Marshal(s)
}

// ParseVerifierJSON parses a public verifier key set from JSON.
func ParseVerifierJSON(data []byte) (*Verifier, error) {
	var w verifierWire
	if err := json.Unmarshal(data, &w); err != nil {
		return nil, fmt.Errorf("pqcrypto: parse verifier: %w", err)
	}
	v := NewVerifier()
	for _, key := range w.Keys {
		if key == nil {
			continue
		}
		if err := v.AddKey(key); err != nil {
			return nil, err
		}
	}
	if len(v.keys) == 0 {
		return nil, fmt.Errorf("pqcrypto: verifier JSON has no keys")
	}
	return v, nil
}

// VerifierJSON returns a JSON verifier key set.
func VerifierJSON(keys ...*HybridPublicKey) ([]byte, error) {
	return json.Marshal(verifierWire{Keys: keys})
}

// ParseKEMKeyJSON parses a private KEM key pair from JSON.
func ParseKEMKeyJSON(data []byte) (*KEMKeyPair, error) {
	k := &KEMKeyPair{}
	if err := json.Unmarshal(data, k); err != nil {
		return nil, fmt.Errorf("pqcrypto: parse kem key: %w", err)
	}
	return k, nil
}

// KEMKeyJSON returns the JSON representation of a KEM key pair.
func KEMKeyJSON(k *KEMKeyPair) ([]byte, error) {
	return json.Marshal(k)
}

// KEMPublicKeyJSON returns the JSON representation of a KEM public key.
func KEMPublicKeyJSON(k *KEMPublicKey) ([]byte, error) {
	return json.Marshal(k)
}

// ParseKEMPublicKeyJSON parses a KEM public key from JSON.
func ParseKEMPublicKeyJSON(data []byte) (*KEMPublicKey, error) {
	k := &KEMPublicKey{}
	if err := json.Unmarshal(data, k); err != nil {
		return nil, fmt.Errorf("pqcrypto: parse kem public key: %w", err)
	}
	return k, nil
}

// ParseWrappedDEKBase64 decodes a wrapped DEK from base64 (standard or raw).
func ParseWrappedDEKBase64(value string) (*WrappedDEK, error) {
	raw, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(value)
	}
	if err != nil {
		return nil, fmt.Errorf("pqcrypto: decode wrapped dek base64: %w", err)
	}
	return ParseWrappedDEK(raw)
}
