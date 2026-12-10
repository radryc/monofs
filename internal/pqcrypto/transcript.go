package pqcrypto

import (
	"crypto/sha3"
	"encoding/binary"
	"fmt"
	"hash"
	"io"
)

// Transcript is a domain-separated, length-prefixed hash transcript. It exists
// so that signers and verifiers cannot disagree about field boundaries: a
// naive concatenation of "ab" + "c" and "a" + "bc" produces the same bytes and
// therefore the same signature over different logical payloads.
//
// The layout is:
//
//	H(domain) || 0x00 || field*        (domain is length-prefixed)
//	field := uint64be(len) || bytes
type Transcript struct {
	h hash.Hash
}

// NewTranscript starts a SHA3-256 transcript bound to domain. Use a distinct
// domain per operation, for example "commit", "push-intent", "namespace".
func NewTranscript(domain string) *Transcript {
	t := &Transcript{h: sha3.New256()}
	t.WriteString(Suite)
	t.WriteString(domain)
	return t
}

// WriteBytes appends a length-prefixed byte field.
func (t *Transcript) WriteBytes(b []byte) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(len(b)))
	_, _ = t.h.Write(buf[:])
	_, _ = t.h.Write(b)
}

// WriteString appends a length-prefixed string field.
func (t *Transcript) WriteString(s string) {
	t.WriteBytes([]byte(s))
}

// WriteUint64 appends a fixed-width unsigned integer.
func (t *Transcript) WriteUint64(v uint64) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	_, _ = t.h.Write(buf[:])
}

// WriteUint32 appends a fixed-width unsigned integer.
func (t *Transcript) WriteUint32(v uint32) {
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], v)
	_, _ = t.h.Write(buf[:])
}

// WriteReader appends the SHA3-256 digest of r, prefixed by its byte length.
// This lets large payloads (for example file contents) contribute to a
// transcript without buffering them twice.
func (t *Transcript) WriteReader(r io.Reader) error {
	h := sha3.New256()
	n, err := io.Copy(h, r)
	if err != nil {
		return fmt.Errorf("pqcrypto: transcript read: %w", err)
	}
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(n))
	_, _ = t.h.Write(lenBuf[:])
	_, _ = t.h.Write(h.Sum(nil))
	return nil
}

// Sum returns the 32-byte transcript digest. The transcript remains usable.
func (t *Transcript) Sum() []byte {
	return t.h.Sum(nil)
}

// HashParts is a convenience helper for small fixed transcripts. Prefer
// Transcript when any field is caller-controlled.
func HashParts(domain string, parts ...[]byte) []byte {
	t := NewTranscript(domain)
	for _, p := range parts {
		t.WriteBytes(p)
	}
	return t.Sum()
}
