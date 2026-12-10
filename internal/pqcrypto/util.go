package pqcrypto

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
)

func mustBase64(b []byte) string {
	return base64.StdEncoding.EncodeToString(b)
}

func decodeBase64(s string) ([]byte, error) {
	if s == "" {
		return nil, nil
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// GenerateDEK returns a fresh random 256-bit data-encryption key.
func GenerateDEK() ([]byte, error) {
	return randomBytes(DEKSize)
}

// randomBytes fills an n-byte buffer from crypto/rand.
func randomBytes(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return nil, fmt.Errorf("pqcrypto: random: %w", err)
	}
	return b, nil
}

// zeroize overwrites secret material. Go cannot guarantee the compiler keeps
// this store, but it removes the obvious long-lived plaintext copy.
func zeroize(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
