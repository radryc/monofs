// Package pqcrypto is the public surface of MonoFS post-quantum primitives.
//
// The implementation lives in github.com/radryc/monofs/internal/pqcrypto. This
// package re-exports it so sibling modules (guardian, doctor, lb, kvs) can
// generate/verify keys without importing an internal package.
package pqcrypto

import internal "github.com/radryc/monofs/internal/pqcrypto"

type (
	// KEMKeyPair is a hybrid X25519 + ML-KEM-768 private/public key pair.
	KEMKeyPair = internal.KEMKeyPair
	// KEMPublicKey is the encapsulation half.
	KEMPublicKey = internal.KEMPublicKey
	// WrappedDEK is a data-encryption key encapsulated to a KEM public key.
	WrappedDEK = internal.WrappedDEK
	// Signer is a hybrid Ed25519 + ML-DSA-65 signer.
	Signer = internal.Signer
	// HybridPublicKey is the verifier-side public key material.
	HybridPublicKey = internal.HybridPublicKey
	// HybridSignature is an Ed25519 + ML-DSA-65 signature.
	HybridSignature = internal.HybridSignature
	// Verifier checks hybrid signatures.
	Verifier = internal.Verifier
	// VerifyMode selects hybrid vs classical-only verification.
	VerifyMode = internal.VerifyMode
)

const (
	// Version is the current envelope/transcript version.
	Version = internal.Version
	// Suite is the domain separator for PQ operations.
	Suite = internal.Suite
	// DEKSize is the symmetric data-encryption key size.
	DEKSize = internal.DEKSize
	// ModeHybrid requires both signature halves.
	ModeHybrid = internal.ModeHybrid
	// ModeClassicalOnly verifies Ed25519 only (migration only).
	ModeClassicalOnly = internal.ModeClassicalOnly
)

var (
	// Key generation and (de)serialization.
	GenerateKEMKeyPair    = internal.GenerateKEMKeyPair
	NewKEMKeyPair         = internal.NewKEMKeyPair
	SaveKEMKeyFile        = internal.SaveKEMKeyFile
	LoadKEMKeyFile        = internal.LoadKEMKeyFile
	SaveKEMPublicKeyFile  = internal.SaveKEMPublicKeyFile
	LoadKEMPublicKeyFile  = internal.LoadKEMPublicKeyFile
	ParseKEMKeyJSON       = internal.ParseKEMKeyJSON
	ParseKEMPublicKeyJSON = internal.ParseKEMPublicKeyJSON
	KEMPublicKeyJSON      = internal.KEMPublicKeyJSON
	SaveWrappedDEKFile    = internal.SaveWrappedDEKFile
	LoadWrappedDEKFile    = internal.LoadWrappedDEKFile
	ParseWrappedDEK       = internal.ParseWrappedDEK
	ParseWrappedDEKBase64 = internal.ParseWrappedDEKBase64
	GenerateSigner        = internal.GenerateSigner
	NewSigner             = internal.NewSigner
	SaveSignerFile        = internal.SaveSignerFile
	LoadSignerFile        = internal.LoadSignerFile
	ParseSignerJSON       = internal.ParseSignerJSON
	SaveVerifierFile      = internal.SaveVerifierFile
	LoadVerifierFile      = internal.LoadVerifierFile
	ParseVerifierJSON     = internal.ParseVerifierJSON
	NewVerifier           = internal.NewVerifier
	GenerateDEK           = internal.GenerateDEK
	ResolveKEMDEK         = internal.ResolveKEMDEK
	ResolveDEK            = internal.ResolveDEK
	ContentAddress        = internal.ContentAddress
	ParseDigest           = internal.ParseDigest
	VerifyDigest          = internal.VerifyDigest
)

// KEMKeyJSON is the JSON representation of a KEM key pair.
func KEMKeyJSON(key *KEMKeyPair) ([]byte, error) { return internal.KEMKeyJSON(key) }

// SignerJSON is the JSON representation of a signing key.
func SignerJSON(signer *Signer) ([]byte, error) { return internal.SignerJSON(signer) }

// VerifierJSON is the JSON representation of a verifier key set.
func VerifierJSON(keys ...*HybridPublicKey) ([]byte, error) {
	return internal.VerifierJSON(keys...)
}
