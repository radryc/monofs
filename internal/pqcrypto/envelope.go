package pqcrypto

import (
	"crypto/hkdf"
	"crypto/sha3"
	"fmt"
	"sync"
)

// Envelope is an AES-256-GCM payload sealed under an epoch DEK. Each envelope
// carries a fresh random salt (for HKDF key derivation) and a fresh random
// nonce. Because the salt yields a unique per-message key, a nonce collision
// cannot trigger the classic GCM nonce-reuse failure.
type Envelope struct {
	EpochID    string
	Algorithm  string
	Salt       []byte
	Nonce      []byte
	Ciphertext []byte
}

const (
	envelopeMagic = "MFPQ"
	// envelopeHeaderPrefix is magic + version + algorithm + epoch length +
	// salt + nonce.
	envelopeHeaderPrefix = 4 + 1 + 1 + 1 + SaltSize + NonceSize
)

// MarshalBinary serialises the envelope into the self-describing format.
func (e *Envelope) MarshalBinary() ([]byte, error) {
	if e == nil {
		return nil, fmt.Errorf("%w: nil envelope", ErrInvalidEnvelope)
	}
	if len(e.EpochID) == 0 || len(e.EpochID) > 255 {
		return nil, fmt.Errorf("%w: epoch id length %d", ErrInvalidEnvelope, len(e.EpochID))
	}
	if len(e.Salt) != SaltSize || len(e.Nonce) != NonceSize {
		return nil, fmt.Errorf("%w: bad salt/nonce", ErrInvalidEnvelope)
	}
	if len(e.Ciphertext) == 0 {
		return nil, fmt.Errorf("%w: empty ciphertext", ErrInvalidEnvelope)
	}
	alg := aeadAlgorithmByte(e.Algorithm)
	if alg == 0 {
		return nil, fmt.Errorf("%w: envelope algorithm %q", ErrUnsupportedAlgorithm, e.Algorithm)
	}
	out := make([]byte, 0, envelopeHeaderPrefix+len(e.EpochID)+len(e.Ciphertext))
	out = append(out, envelopeMagic...)
	out = append(out, Version)
	out = append(out, alg)
	out = append(out, byte(len(e.EpochID)))
	out = append(out, e.Salt...)
	out = append(out, e.Nonce...)
	out = append(out, e.EpochID...)
	out = append(out, e.Ciphertext...)
	return out, nil
}

// ParseEnvelope parses and strictly validates an envelope.
func ParseEnvelope(data []byte) (*Envelope, error) {
	if len(data) < envelopeHeaderPrefix+1 {
		return nil, fmt.Errorf("%w: envelope truncated", ErrInvalidEnvelope)
	}
	if string(data[:4]) != envelopeMagic {
		return nil, fmt.Errorf("%w: envelope magic", ErrInvalidEnvelope)
	}
	off := 4
	if data[off] != Version {
		return nil, fmt.Errorf("%w: envelope version %d", ErrInvalidEnvelope, data[off])
	}
	off++
	alg := aeadAlgorithmName(data[off])
	if alg == "" {
		return nil, fmt.Errorf("%w: envelope algorithm %d", ErrUnsupportedAlgorithm, data[off])
	}
	off++
	epochLen := int(data[off])
	off++
	if epochLen == 0 || len(data) < off+SaltSize+NonceSize+epochLen+1 {
		return nil, fmt.Errorf("%w: envelope header truncated", ErrInvalidEnvelope)
	}
	salt := append([]byte(nil), data[off:off+SaltSize]...)
	off += SaltSize
	nonce := append([]byte(nil), data[off:off+NonceSize]...)
	off += NonceSize
	epoch := string(data[off : off+epochLen])
	off += epochLen
	return &Envelope{
		EpochID:    epoch,
		Algorithm:  alg,
		Salt:       salt,
		Nonce:      nonce,
		Ciphertext: append([]byte(nil), data[off:]...),
	}, nil
}

// Seal encrypts plaintext under dek for epochID. aad is additional
// authenticated data supplied by the caller (for example the storage path or
// commit id). The envelope header is always bound into the AEAD tag.
func Seal(dek []byte, epochID string, aad, plaintext []byte) ([]byte, error) {
	if len(dek) != DEKSize {
		return nil, fmt.Errorf("%w: dek must be %d bytes, got %d", ErrInvalidKeySize, DEKSize, len(dek))
	}
	if len(epochID) == 0 || len(epochID) > 255 {
		return nil, fmt.Errorf("%w: epoch id length %d", ErrInvalidEnvelope, len(epochID))
	}
	salt, err := randomBytes(SaltSize)
	if err != nil {
		return nil, err
	}
	nonce, err := randomBytes(NonceSize)
	if err != nil {
		return nil, err
	}
	key, err := derivePayloadKey(dek, AEADAES256GCM, epochID, salt)
	if err != nil {
		return nil, err
	}
	defer zeroize(key)
	aead, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	env := &Envelope{
		EpochID:   epochID,
		Algorithm: AEADAES256GCM,
		Salt:      salt,
		Nonce:     nonce,
	}
	header, err := env.headerBytes()
	if err != nil {
		return nil, err
	}
	env.Ciphertext = aead.Seal(nil, nonce, plaintext, appendAAD(header, aad))
	return env.MarshalBinary()
}

// Open decrypts an envelope produced by Seal.
func Open(dek []byte, epochID string, aad, sealed []byte) ([]byte, error) {
	env, err := ParseEnvelope(sealed)
	if err != nil {
		return nil, err
	}
	if env.EpochID != epochID {
		return nil, fmt.Errorf("%w: envelope epoch %q, want %q", ErrUnknownKey, env.EpochID, epochID)
	}
	if env.Algorithm != AEADAES256GCM {
		return nil, fmt.Errorf("%w: envelope algorithm %q", ErrUnsupportedAlgorithm, env.Algorithm)
	}
	header, err := env.headerBytes()
	if err != nil {
		return nil, err
	}
	key, err := derivePayloadKey(dek, env.Algorithm, env.EpochID, env.Salt)
	if err != nil {
		return nil, err
	}
	defer zeroize(key)
	aead, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	plain, err := aead.Open(nil, env.Nonce, env.Ciphertext, appendAAD(header, aad))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDecrypt, err)
	}
	return plain, nil
}

func (e *Envelope) headerBytes() ([]byte, error) {
	if len(e.EpochID) == 0 || len(e.EpochID) > 255 {
		return nil, fmt.Errorf("%w: epoch id length %d", ErrInvalidEnvelope, len(e.EpochID))
	}
	alg := aeadAlgorithmByte(e.Algorithm)
	if alg == 0 {
		return nil, fmt.Errorf("%w: envelope algorithm %q", ErrUnsupportedAlgorithm, e.Algorithm)
	}
	if len(e.Salt) != SaltSize || len(e.Nonce) != NonceSize {
		return nil, fmt.Errorf("%w: bad salt/nonce", ErrInvalidEnvelope)
	}
	out := make([]byte, 0, envelopeHeaderPrefix+len(e.EpochID))
	out = append(out, envelopeMagic...)
	out = append(out, Version)
	out = append(out, alg)
	out = append(out, byte(len(e.EpochID)))
	out = append(out, e.Salt...)
	out = append(out, e.Nonce...)
	out = append(out, e.EpochID...)
	return out, nil
}

func derivePayloadKey(dek []byte, alg, epochID string, salt []byte) ([]byte, error) {
	if len(dek) != DEKSize {
		return nil, fmt.Errorf("%w: dek must be %d bytes, got %d", ErrInvalidKeySize, DEKSize, len(dek))
	}
	if len(salt) != SaltSize {
		return nil, fmt.Errorf("%w: salt must be %d bytes", ErrInvalidEnvelope, SaltSize)
	}
	info := "monofs/pq/v1/aead/" + alg + "/" + epochID
	key, err := hkdf.Key(sha3.New256, dek, salt, info, DEKSize)
	if err != nil {
		return nil, fmt.Errorf("pqcrypto: hkdf: %w", err)
	}
	return key, nil
}

func appendAAD(header, aad []byte) []byte {
	out := make([]byte, 0, len(header)+len(aad))
	out = append(out, header...)
	out = append(out, aad...)
	return out
}

func aeadAlgorithmByte(alg string) byte {
	if alg == AEADAES256GCM {
		return 1
	}
	return 0
}

func aeadAlgorithmName(alg byte) string {
	if alg == 1 {
		return AEADAES256GCM
	}
	return ""
}

// KeyRing holds epoch DEKs for decryption and an active epoch for encryption.
// It is safe for concurrent use. Rotation is a single atomic Add.
type KeyRing struct {
	mu     sync.RWMutex
	active string
	deks   map[string][]byte
}

// NewKeyRing creates a key ring. Every DEK must be exactly DEKSize bytes.
func NewKeyRing(activeEpoch string, deks map[string][]byte) (*KeyRing, error) {
	r := &KeyRing{deks: make(map[string][]byte, len(deks))}
	for epoch, dek := range deks {
		if err := r.Add(epoch, dek); err != nil {
			return nil, err
		}
	}
	if activeEpoch != "" {
		if _, ok := r.deks[activeEpoch]; !ok {
			return nil, fmt.Errorf("%w: active epoch %q not in key ring", ErrUnknownKey, activeEpoch)
		}
		r.active = activeEpoch
	} else if len(deks) > 0 {
		for epoch := range deks {
			r.active = epoch
			break
		}
	}
	return r, nil
}

// Add registers (or replaces) an epoch key.
func (r *KeyRing) Add(epoch string, dek []byte) error {
	if epoch == "" || len(epoch) > 255 {
		return fmt.Errorf("%w: epoch id length %d", ErrInvalidEnvelope, len(epoch))
	}
	if len(dek) != DEKSize {
		return fmt.Errorf("%w: dek must be %d bytes, got %d", ErrInvalidKeySize, DEKSize, len(dek))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.deks == nil {
		r.deks = make(map[string][]byte)
	}
	r.deks[epoch] = append([]byte(nil), dek...)
	if r.active == "" {
		r.active = epoch
	}
	return nil
}

// SetActive changes the epoch used for new seals.
func (r *KeyRing) SetActive(epoch string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.deks[epoch]; !ok {
		return fmt.Errorf("%w: epoch %q", ErrUnknownKey, epoch)
	}
	r.active = epoch
	return nil
}

// ActiveEpoch returns the epoch used for new seals.
func (r *KeyRing) ActiveEpoch() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.active
}

// Seal encrypts under the active epoch.
func (r *KeyRing) Seal(aad, plaintext []byte) ([]byte, error) {
	r.mu.RLock()
	epoch := r.active
	dek := r.deks[epoch]
	r.mu.RUnlock()
	if epoch == "" || len(dek) == 0 {
		return nil, fmt.Errorf("%w: key ring has no active epoch", ErrUnknownKey)
	}
	return Seal(dek, epoch, aad, plaintext)
}

// Open decrypts by looking up the envelope's epoch.
func (r *KeyRing) Open(aad, sealed []byte) ([]byte, error) {
	env, err := ParseEnvelope(sealed)
	if err != nil {
		return nil, err
	}
	r.mu.RLock()
	dek := r.deks[env.EpochID]
	r.mu.RUnlock()
	if len(dek) == 0 {
		return nil, fmt.Errorf("%w: epoch %q", ErrUnknownKey, env.EpochID)
	}
	return Open(dek, env.EpochID, aad, sealed)
}
