package pqcrypto

import "errors"

// Protocol version identifiers. Bump Version when the on-disk or on-wire
// transcript layout changes; never reuse a version with different semantics.
const (
	// Version is the current envelope/transcript version.
	Version = 1
	// Suite is the domain separator for all MonoFS PQ operations.
	Suite = "monofs-pq-v1"
)

// Algorithm identifiers. They are carried on the wire so that a future suite
// can be added without ambiguity, and so that parsers can reject downgrades.
const (
	// KEMHybrid is X25519 + ML-KEM-768 (defence in depth against a break of
	// either primitive). This is the default for DEK wrapping.
	KEMHybrid = "X25519MLKEM768"
	// KEMMLKEM768 is ML-KEM-768 alone (FIPS 203).
	KEMMLKEM768 = "ML-KEM-768"

	// AEADAES256GCM is the only payload AEAD currently supported.
	AEADAES256GCM = "AES-256-GCM"

	// HashSHA3256 is the default content-addressing hash.
	HashSHA3256 = "SHA3-256"
	// HashSHA256 is retained only to read legacy CAS objects.
	HashSHA256 = "SHA-256"

	// SigEd25519 and SigMLDSA65 are the two halves of a hybrid signature.
	SigEd25519 = "Ed25519"
	SigMLDSA65 = "ML-DSA-65"
)

// Sizes for the fixed-width fields.
const (
	// DEKSize is the symmetric data-encryption key size.
	DEKSize = 32
	// SaltSize is the per-message HKDF salt size.
	SaltSize = 32
	// NonceSize is the AES-GCM nonce size.
	NonceSize = 12
	// DigestSize is the SHA3-256 digest size.
	DigestSize = 32
)

var (
	// ErrInvalidKeySize indicates a key with the wrong length.
	ErrInvalidKeySize = errors.New("pqcrypto: invalid key size")
	// ErrInvalidEnvelope indicates a malformed or truncated envelope.
	ErrInvalidEnvelope = errors.New("pqcrypto: invalid envelope")
	// ErrUnsupportedAlgorithm indicates an algorithm/suite downgrade attempt.
	ErrUnsupportedAlgorithm = errors.New("pqcrypto: unsupported algorithm")
	// ErrDecrypt indicates an authentication failure (wrong key or tampering).
	ErrDecrypt = errors.New("pqcrypto: decryption failed")
	// ErrInvalidSignature indicates a signature that did not verify.
	ErrInvalidSignature = errors.New("pqcrypto: signature verification failed")
	// ErrMissingSignature indicates a required signature was absent.
	ErrMissingSignature = errors.New("pqcrypto: required signature is missing")
	// ErrUnknownKey indicates a key id that is not in the verifier/keyring.
	ErrUnknownKey = errors.New("pqcrypto: unknown key id")
	// ErrClassicalOnly indicates a policy that refuses PQ verification.
	ErrClassicalOnly = errors.New("pqcrypto: classical-only mode is not permitted by policy")
)
