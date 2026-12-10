package pqcrypto

import (
	"context"
	"fmt"
)

// PackagerKeyProvider is the structural contract used by
// github.com/radryc/packager/pipeline.KeyProvider. Keeping the local
// declaration lets the core package avoid a hard dependency on the packager
// module; provider_packager.go asserts compatibility at compile time.
type PackagerKeyProvider interface {
	KeyID() string
	WrapDEK(ctx context.Context, dek []byte) ([]byte, error)
	UnwrapDEK(ctx context.Context, keyID string, wrappedDEK []byte) ([]byte, error)
}

// KEMKeyProvider adapts a hybrid KEM key pair to the packager envelope
// KeyProvider contract, replacing static AES key wrapping with X25519+ML-KEM-768.
type KEMKeyProvider struct {
	key *KEMKeyPair
	pub *KEMPublicKey
}

// NewKEMKeyProvider creates a provider from a KEM key pair.
func NewKEMKeyProvider(key *KEMKeyPair) (*KEMKeyProvider, error) {
	if key == nil {
		return nil, fmt.Errorf("%w: nil kem key", ErrInvalidKeySize)
	}
	pub, err := key.PublicKey()
	if err != nil {
		return nil, err
	}
	return &KEMKeyProvider{key: key, pub: pub}, nil
}

// KeyID returns the active key identifier.
func (p *KEMKeyProvider) KeyID() string {
	if p == nil || p.key == nil {
		return ""
	}
	return p.key.KeyID
}

// WrapDEK encapsulates dek to the provider's public key.
func (p *KEMKeyProvider) WrapDEK(_ context.Context, dek []byte) ([]byte, error) {
	if p == nil || p.pub == nil {
		return nil, fmt.Errorf("%w: uninitialised key provider", ErrInvalidKeySize)
	}
	w, err := p.pub.SealDEK(dek)
	if err != nil {
		return nil, err
	}
	return w.Bytes()
}

// UnwrapDEK decapsulates a previously wrapped DEK.
func (p *KEMKeyProvider) UnwrapDEK(_ context.Context, keyID string, wrapped []byte) ([]byte, error) {
	if p == nil || p.key == nil {
		return nil, fmt.Errorf("%w: uninitialised key provider", ErrInvalidKeySize)
	}
	if keyID != p.key.KeyID {
		return nil, fmt.Errorf("%w: provider %q, requested %q", ErrUnknownKey, p.key.KeyID, keyID)
	}
	w, err := ParseWrappedDEK(wrapped)
	if err != nil {
		return nil, err
	}
	return p.key.OpenDEK(w)
}

// ResolveKEMDEK loads a wrapped DEK from wrappedPath and unwraps it with the
// KEM private key at keyPath. It is used by services that currently take a
// static 32-byte MONOFS_ENCRYPTION_KEY so that the key can be transported
// post-quantum instead of sitting in the environment in plaintext.
func ResolveKEMDEK(keyPath, wrappedPath string) ([]byte, error) {
	key, err := LoadKEMKeyFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("pqcrypto: load kem key: %w", err)
	}
	wrapped, err := LoadWrappedDEKFile(wrappedPath)
	if err != nil {
		return nil, fmt.Errorf("pqcrypto: load wrapped dek: %w", err)
	}
	return key.OpenDEK(wrapped)
}

// Compile-time assertion that the adapter matches the local provider contract.
var _ PackagerKeyProvider = (*KEMKeyProvider)(nil)

// ResolveDEK unwraps the archive DEK from either a file pair or inline
// JSON/base64 values. Deployments use the file form for Kubernetes secret
// mounts and the inline form where a secret is injected as an environment
// variable.
func ResolveDEK(keyFile, wrappedFile, keyJSON, wrappedB64 string) ([]byte, error) {
	useFiles := keyFile != "" || wrappedFile != ""
	useInline := keyJSON != "" || wrappedB64 != ""
	if useFiles && useInline {
		return nil, fmt.Errorf("pqcrypto: set either key files or inline key JSON, not both")
	}
	if useFiles {
		if keyFile == "" || wrappedFile == "" {
			return nil, fmt.Errorf("pqcrypto: both kem key file and wrapped dek file are required")
		}
		return ResolveKEMDEK(keyFile, wrappedFile)
	}
	if keyJSON == "" || wrappedB64 == "" {
		return nil, fmt.Errorf("pqcrypto: both kem key JSON and wrapped dek base64 are required")
	}
	key, err := ParseKEMKeyJSON([]byte(keyJSON))
	if err != nil {
		return nil, err
	}
	wrapped, err := ParseWrappedDEKBase64(wrappedB64)
	if err != nil {
		return nil, err
	}
	return key.OpenDEK(wrapped)
}
