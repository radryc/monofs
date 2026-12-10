// Package pqcrypto provides the post-quantum primitives used across the
// MonoFS stack:
//
//   - TLS 1.3 transport defaults with hybrid X25519MLKEM768 key exchange.
//   - Hybrid Ed25519 + ML-DSA-65 commit signatures.
//   - Hybrid X25519 + ML-KEM-768 encapsulation of data-encryption keys.
//   - AES-256-GCM payload envelopes with HKDF-SHA3-256 key derivation.
//   - SHA3-256 content addressing with an explicit algorithm prefix.
//
// The package deliberately keeps policy separate from mechanism. Hybrid
// signatures and PQ key exchange are on by default; the only classical-only
// escape hatch is an explicit ModeClassicalOnly value that callers must set
// deliberately (it exists for migration and test vectors, not for production).
//
// Security notes:
//
//   - TLS hybrid key exchange protects confidentiality of the session against
//     a future quantum adversary ("harvest now, decrypt later"). It does not
//     make the certificate authentication quantum-safe: the certificate chain
//     is still Ed25519/ECDSA/RSA unless the deployment provisions an ML-DSA
//     certificate. Commit signatures and PQ key wrapping cover the
//     authentication and at-rest key-transport legs.
//   - Every AEAD operation uses a fresh random 32-byte KDF salt *and* a fresh
//     random 96-bit nonce. The salt produces a unique per-message key, so a
//     nonce collision cannot cause catastrophic GCM nonce reuse.
//   - Signature transcripts are length-prefixed and domain-separated. Never
//     sign a bare concatenation of caller-controlled fields.
package pqcrypto
