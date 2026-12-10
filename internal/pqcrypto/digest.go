package pqcrypto

import (
	"crypto/sha256"
	"crypto/sha3"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"strings"
)

// DigestAlgorithm identifies a content-addressing hash.
type DigestAlgorithm uint8

const (
	// DigestSHA3256 is the default, PQ-friendly digest.
	DigestSHA3256 DigestAlgorithm = 1
	// DigestSHA256 reads legacy CAS objects. New writes should use SHA3-256.
	DigestSHA256 DigestAlgorithm = 2
)

func (a DigestAlgorithm) String() string {
	switch a {
	case DigestSHA3256:
		return HashSHA3256
	case DigestSHA256:
		return HashSHA256
	default:
		return fmt.Sprintf("unknown(%d)", uint8(a))
	}
}

// Prefix returns the canonical string prefix, e.g. "sha3-256:".
func (a DigestAlgorithm) Prefix() string {
	switch a {
	case DigestSHA3256:
		return "sha3-256:"
	case DigestSHA256:
		return "sha256:"
	default:
		return ""
	}
}

// Digest hashes data with the given algorithm and returns the raw digest.
func Digest(alg DigestAlgorithm, data []byte) ([]byte, error) {
	switch alg {
	case DigestSHA3256:
		sum := sha3.Sum256(data)
		return sum[:], nil
	case DigestSHA256:
		sum := sha256.Sum256(data)
		return sum[:], nil
	default:
		return nil, fmt.Errorf("%w: digest algorithm %d", ErrUnsupportedAlgorithm, alg)
	}
}

// DigestString returns the canonical "alg:hex" content address.
func DigestString(alg DigestAlgorithm, data []byte) (string, error) {
	raw, err := Digest(alg, data)
	if err != nil {
		return "", err
	}
	return alg.Prefix() + hex.EncodeToString(raw), nil
}

// ParseDigest validates and splits a canonical content address.
func ParseDigest(s string) (DigestAlgorithm, []byte, error) {
	s = strings.TrimSpace(s)
	var alg DigestAlgorithm
	switch {
	case strings.HasPrefix(s, "sha3-256:"):
		alg = DigestSHA3256
		s = strings.TrimPrefix(s, "sha3-256:")
	case strings.HasPrefix(s, "sha256:"):
		alg = DigestSHA256
		s = strings.TrimPrefix(s, "sha256:")
	default:
		return 0, nil, fmt.Errorf("%w: digest %q has no recognised prefix", ErrInvalidEnvelope, s)
	}
	raw, err := hex.DecodeString(s)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: digest hex: %v", ErrInvalidEnvelope, err)
	}
	if len(raw) != DigestSize {
		return 0, nil, fmt.Errorf("%w: digest length %d", ErrInvalidEnvelope, len(raw))
	}
	return alg, raw, nil
}

// VerifyDigest checks that content matches a canonical content address in
// constant time.
func VerifyDigest(address string, content []byte) error {
	alg, want, err := ParseDigest(address)
	if err != nil {
		return err
	}
	got, err := Digest(alg, content)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(got, want) != 1 {
		return fmt.Errorf("%w: content does not match %s", ErrInvalidEnvelope, address)
	}
	return nil
}

// ContentAddress computes the default (SHA3-256) address for content.
func ContentAddress(content []byte) string {
	s, _ := DigestString(DigestSHA3256, content)
	return s
}
