package pqcrypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/sha3"
	"encoding/binary"
	"encoding/json"
	"fmt"
)

// KEMKeyPair is a hybrid X25519 + ML-KEM-768 decapsulation key pair.
type KEMKeyPair struct {
	KeyID     string
	Algorithm string
	decap     *mlkem.DecapsulationKey768
	x25519    *ecdh.PrivateKey
}

// KEMPublicKey is the encapsulation half of a KEMKeyPair.
type KEMPublicKey struct {
	KeyID     string
	Algorithm string
	mlkem     *mlkem.EncapsulationKey768
	x25519    *ecdh.PublicKey
}

// GenerateKEMKeyPair creates a fresh hybrid KEM key pair.
func GenerateKEMKeyPair(keyID string) (*KEMKeyPair, error) {
	if keyID == "" {
		return nil, fmt.Errorf("%w: empty key id", ErrInvalidKeySize)
	}
	decap, err := mlkem.GenerateKey768()
	if err != nil {
		return nil, fmt.Errorf("pqcrypto: ml-kem-768 keygen: %w", err)
	}
	x, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("pqcrypto: x25519 keygen: %w", err)
	}
	return &KEMKeyPair{KeyID: keyID, Algorithm: KEMHybrid, decap: decap, x25519: x}, nil
}

// NewKEMKeyPair reconstructs a key pair from raw seed material. decapSeed is
// the 64-byte ML-KEM-768 seed; xPriv is the 32-byte X25519 private key. Pass a
// nil xPriv for an ML-KEM-only key.
func NewKEMKeyPair(keyID string, decapSeed, xPriv []byte) (*KEMKeyPair, error) {
	if keyID == "" {
		return nil, fmt.Errorf("%w: empty key id", ErrInvalidKeySize)
	}
	decap, err := mlkem.NewDecapsulationKey768(decapSeed)
	if err != nil {
		return nil, fmt.Errorf("pqcrypto: ml-kem-768 key: %w", err)
	}
	kp := &KEMKeyPair{KeyID: keyID, Algorithm: KEMMLKEM768, decap: decap}
	if len(xPriv) > 0 {
		x, err := ecdh.X25519().NewPrivateKey(xPriv)
		if err != nil {
			return nil, fmt.Errorf("pqcrypto: x25519 key: %w", err)
		}
		kp.x25519 = x
		kp.Algorithm = KEMHybrid
	}
	return kp, nil
}

// PublicKey returns the encapsulation half.
func (k *KEMKeyPair) PublicKey() (*KEMPublicKey, error) {
	if k == nil || k.decap == nil {
		return nil, fmt.Errorf("%w: uninitialised kem key", ErrInvalidKeySize)
	}
	pub := &KEMPublicKey{
		KeyID:     k.KeyID,
		Algorithm: k.Algorithm,
		mlkem:     k.decap.EncapsulationKey(),
	}
	if k.x25519 != nil {
		pub.x25519 = k.x25519.PublicKey()
	}
	return pub, nil
}

// MarshalJSON serialises the private key for an operator key file. The result
// contains secret material and must be written with 0600 permissions.
func (k *KEMKeyPair) MarshalJSON() ([]byte, error) {
	if k == nil || k.decap == nil {
		return nil, fmt.Errorf("%w: uninitialised kem key", ErrInvalidKeySize)
	}
	type wire struct {
		KeyID     string `json:"key_id"`
		Algorithm string `json:"algorithm"`
		MLKEM     string `json:"mlkem768_seed"`
		X25519    string `json:"x25519_private,omitempty"`
	}
	w := wire{KeyID: k.KeyID, Algorithm: k.Algorithm, MLKEM: mustBase64(k.decap.Bytes())}
	if k.x25519 != nil {
		w.X25519 = mustBase64(k.x25519.Bytes())
	}
	return json.Marshal(w)
}

// UnmarshalJSON parses a private key file.
func (k *KEMKeyPair) UnmarshalJSON(data []byte) error {
	type wire struct {
		KeyID     string `json:"key_id"`
		Algorithm string `json:"algorithm"`
		MLKEM     string `json:"mlkem768_seed"`
		X25519    string `json:"x25519_private,omitempty"`
	}
	var w wire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	seed, err := decodeBase64(w.MLKEM)
	if err != nil {
		return fmt.Errorf("pqcrypto: mlkem seed: %w", err)
	}
	x, err := decodeBase64(w.X25519)
	if err != nil {
		return fmt.Errorf("pqcrypto: x25519 private: %w", err)
	}
	kp, err := NewKEMKeyPair(w.KeyID, seed, x)
	if err != nil {
		return err
	}
	if w.Algorithm != "" && w.Algorithm != kp.Algorithm {
		return fmt.Errorf("%w: key %q declares %s but material is %s", ErrUnsupportedAlgorithm, w.KeyID, w.Algorithm, kp.Algorithm)
	}
	*k = *kp
	return nil
}

// MarshalJSON serialises the public key.
func (k *KEMPublicKey) MarshalJSON() ([]byte, error) {
	if k == nil || k.mlkem == nil {
		return nil, fmt.Errorf("%w: uninitialised kem public key", ErrInvalidKeySize)
	}
	type wire struct {
		KeyID     string `json:"key_id"`
		Algorithm string `json:"algorithm"`
		MLKEM     string `json:"mlkem768_public"`
		X25519    string `json:"x25519_public,omitempty"`
	}
	w := wire{KeyID: k.KeyID, Algorithm: k.Algorithm, MLKEM: mustBase64(k.mlkem.Bytes())}
	if k.x25519 != nil {
		w.X25519 = mustBase64(k.x25519.Bytes())
	}
	return json.Marshal(w)
}

// UnmarshalJSON parses a public key file.
func (k *KEMPublicKey) UnmarshalJSON(data []byte) error {
	type wire struct {
		KeyID     string `json:"key_id"`
		Algorithm string `json:"algorithm"`
		MLKEM     string `json:"mlkem768_public"`
		X25519    string `json:"x25519_public,omitempty"`
	}
	var w wire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	raw, err := decodeBase64(w.MLKEM)
	if err != nil {
		return fmt.Errorf("pqcrypto: mlkem public: %w", err)
	}
	ek, err := mlkem.NewEncapsulationKey768(raw)
	if err != nil {
		return fmt.Errorf("pqcrypto: mlkem public: %w", err)
	}
	pub := &KEMPublicKey{KeyID: w.KeyID, Algorithm: w.Algorithm, mlkem: ek}
	if w.X25519 != "" {
		xRaw, err := decodeBase64(w.X25519)
		if err != nil {
			return fmt.Errorf("pqcrypto: x25519 public: %w", err)
		}
		x, err := ecdh.X25519().NewPublicKey(xRaw)
		if err != nil {
			return fmt.Errorf("pqcrypto: x25519 public: %w", err)
		}
		pub.x25519 = x
	}
	if pub.Algorithm == "" {
		if pub.x25519 != nil {
			pub.Algorithm = KEMHybrid
		} else {
			pub.Algorithm = KEMMLKEM768
		}
	}
	*k = *pub
	return nil
}

// WrappedDEK is a data-encryption key encapsulated to a KEM public key.
type WrappedDEK struct {
	KeyID           string
	Algorithm       string
	Salt            []byte
	Nonce           []byte
	KEMCiphertext   []byte
	X25519Ephemeral []byte
	Wrapped         []byte
}

const wrappedDEKMagic = "MFKW"

// Bytes serialises the wrapped DEK into the self-describing on-disk format.
func (w *WrappedDEK) Bytes() ([]byte, error) {
	if w == nil {
		return nil, fmt.Errorf("%w: nil wrapped dek", ErrInvalidEnvelope)
	}
	if len(w.KeyID) == 0 || len(w.KeyID) > 255 {
		return nil, fmt.Errorf("%w: key id length %d", ErrInvalidEnvelope, len(w.KeyID))
	}
	if len(w.Salt) != SaltSize || len(w.Nonce) != NonceSize {
		return nil, fmt.Errorf("%w: bad salt/nonce", ErrInvalidEnvelope)
	}
	if len(w.KEMCiphertext) == 0 || len(w.KEMCiphertext) > 0xffff {
		return nil, fmt.Errorf("%w: bad kem ciphertext length", ErrInvalidEnvelope)
	}
	if len(w.X25519Ephemeral) != 0 && len(w.X25519Ephemeral) != 32 {
		return nil, fmt.Errorf("%w: bad x25519 ephemeral length", ErrInvalidEnvelope)
	}
	if len(w.Wrapped) == 0 {
		return nil, fmt.Errorf("%w: empty wrapped dek", ErrInvalidEnvelope)
	}
	alg := kemAlgorithmByte(w.Algorithm)
	out := make([]byte, 0, 64+len(w.KeyID)+len(w.KEMCiphertext)+len(w.X25519Ephemeral)+len(w.Wrapped))
	out = append(out, wrappedDEKMagic...)
	out = append(out, Version)
	out = append(out, alg)
	out = append(out, byte(len(w.KeyID)))
	out = append(out, w.Salt...)
	out = append(out, w.Nonce...)
	var kemLen [2]byte
	binary.BigEndian.PutUint16(kemLen[:], uint16(len(w.KEMCiphertext)))
	out = append(out, kemLen[:]...)
	out = append(out, byte(len(w.X25519Ephemeral)))
	out = append(out, w.KeyID...)
	out = append(out, w.KEMCiphertext...)
	out = append(out, w.X25519Ephemeral...)
	out = append(out, w.Wrapped...)
	return out, nil
}

// ParseWrappedDEK parses and strictly validates the wrapped-DEK format.
func ParseWrappedDEK(data []byte) (*WrappedDEK, error) {
	if len(data) < 4+1+1+1+SaltSize+NonceSize+2+1 {
		return nil, fmt.Errorf("%w: wrapped dek truncated", ErrInvalidEnvelope)
	}
	if string(data[:4]) != wrappedDEKMagic {
		return nil, fmt.Errorf("%w: wrapped dek magic", ErrInvalidEnvelope)
	}
	off := 4
	if data[off] != Version {
		return nil, fmt.Errorf("%w: wrapped dek version %d", ErrInvalidEnvelope, data[off])
	}
	off++
	alg := kemAlgorithmName(data[off])
	if alg == "" {
		return nil, fmt.Errorf("%w: wrapped dek algorithm %d", ErrUnsupportedAlgorithm, data[off])
	}
	off++
	keyIDLen := int(data[off])
	off++
	if keyIDLen == 0 || len(data) < off+SaltSize+NonceSize+3 {
		return nil, fmt.Errorf("%w: wrapped dek key id", ErrInvalidEnvelope)
	}
	salt := append([]byte(nil), data[off:off+SaltSize]...)
	off += SaltSize
	nonce := append([]byte(nil), data[off:off+NonceSize]...)
	off += NonceSize
	kemLen := int(binary.BigEndian.Uint16(data[off:]))
	off += 2
	ephLen := int(data[off])
	off++
	if ephLen != 0 && ephLen != 32 {
		return nil, fmt.Errorf("%w: x25519 ephemeral length %d", ErrInvalidEnvelope, ephLen)
	}
	if len(data) < off+keyIDLen+kemLen+ephLen+1 {
		return nil, fmt.Errorf("%w: wrapped dek body truncated", ErrInvalidEnvelope)
	}
	keyID := string(data[off : off+keyIDLen])
	off += keyIDLen
	kemCT := append([]byte(nil), data[off:off+kemLen]...)
	off += kemLen
	eph := append([]byte(nil), data[off:off+ephLen]...)
	off += ephLen
	wrapped := append([]byte(nil), data[off:]...)
	return &WrappedDEK{
		KeyID:           keyID,
		Algorithm:       alg,
		Salt:            salt,
		Nonce:           nonce,
		KEMCiphertext:   kemCT,
		X25519Ephemeral: eph,
		Wrapped:         wrapped,
	}, nil
}

// SealDEK encapsulates dek to the public key.
func (k *KEMPublicKey) SealDEK(dek []byte) (*WrappedDEK, error) {
	if k == nil || k.mlkem == nil {
		return nil, fmt.Errorf("%w: uninitialised kem public key", ErrInvalidKeySize)
	}
	if len(dek) != DEKSize {
		return nil, fmt.Errorf("%w: dek must be %d bytes, got %d", ErrInvalidKeySize, DEKSize, len(dek))
	}
	salt, err := randomBytes(SaltSize)
	if err != nil {
		return nil, err
	}
	nonce, err := randomBytes(NonceSize)
	if err != nil {
		return nil, err
	}
	mlkemShared, kemCT := k.mlkem.Encapsulate()
	var xShared, ephPub []byte
	if k.Algorithm == KEMHybrid || k.x25519 != nil {
		if k.x25519 == nil {
			return nil, fmt.Errorf("%w: hybrid key missing x25519 half", ErrInvalidKeySize)
		}
		eph, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			return nil, fmt.Errorf("pqcrypto: x25519 ephemeral: %w", err)
		}
		xShared, err = eph.ECDH(k.x25519)
		if err != nil {
			return nil, fmt.Errorf("pqcrypto: x25519 ecdh: %w", err)
		}
		ephPub = eph.PublicKey().Bytes()
	}
	alg := k.Algorithm
	if alg == "" {
		alg = KEMMLKEM768
	}
	wrappingKey, err := combineKEM(mlkemShared, xShared, alg, salt)
	if err != nil {
		return nil, err
	}
	defer zeroize(wrappingKey)
	aead, err := newGCM(wrappingKey)
	if err != nil {
		return nil, err
	}
	header, err := wrappedHeader(alg, k.KeyID, salt, nonce, kemCT, ephPub)
	if err != nil {
		return nil, err
	}
	wrapped := aead.Seal(nil, nonce, dek, header)
	return &WrappedDEK{
		KeyID:           k.KeyID,
		Algorithm:       alg,
		Salt:            salt,
		Nonce:           nonce,
		KEMCiphertext:   kemCT,
		X25519Ephemeral: ephPub,
		Wrapped:         wrapped,
	}, nil
}

// OpenDEK decapsulates a wrapped DEK.
func (k *KEMKeyPair) OpenDEK(w *WrappedDEK) ([]byte, error) {
	if k == nil || k.decap == nil {
		return nil, fmt.Errorf("%w: uninitialised kem key", ErrInvalidKeySize)
	}
	if w == nil {
		return nil, fmt.Errorf("%w: nil wrapped dek", ErrInvalidEnvelope)
	}
	if w.KeyID != k.KeyID {
		return nil, fmt.Errorf("%w: wrapped dek key %q, have %q", ErrUnknownKey, w.KeyID, k.KeyID)
	}
	if w.Algorithm != KEMMLKEM768 && w.Algorithm != KEMHybrid {
		return nil, fmt.Errorf("%w: wrapped dek algorithm %q", ErrUnsupportedAlgorithm, w.Algorithm)
	}
	mlkemShared, err := k.decap.Decapsulate(w.KEMCiphertext)
	if err != nil {
		return nil, fmt.Errorf("pqcrypto: ml-kem decapsulate: %w", err)
	}
	var xShared []byte
	if w.Algorithm == KEMHybrid || len(w.X25519Ephemeral) > 0 {
		if k.x25519 == nil {
			return nil, fmt.Errorf("%w: hybrid wrapped dek but key has no x25519 half", ErrInvalidKeySize)
		}
		if len(w.X25519Ephemeral) != 32 {
			return nil, fmt.Errorf("%w: x25519 ephemeral length %d", ErrInvalidEnvelope, len(w.X25519Ephemeral))
		}
		eph, err := ecdh.X25519().NewPublicKey(w.X25519Ephemeral)
		if err != nil {
			return nil, fmt.Errorf("pqcrypto: x25519 ephemeral: %w", err)
		}
		xShared, err = k.x25519.ECDH(eph)
		if err != nil {
			return nil, fmt.Errorf("pqcrypto: x25519 ecdh: %w", err)
		}
	}
	wrappingKey, err := combineKEM(mlkemShared, xShared, w.Algorithm, w.Salt)
	if err != nil {
		return nil, err
	}
	defer zeroize(wrappingKey)
	aead, err := newGCM(wrappingKey)
	if err != nil {
		return nil, err
	}
	if len(w.Nonce) != aead.NonceSize() {
		return nil, fmt.Errorf("%w: wrapped dek nonce length %d", ErrInvalidEnvelope, len(w.Nonce))
	}
	header, err := wrappedHeader(w.Algorithm, w.KeyID, w.Salt, w.Nonce, w.KEMCiphertext, w.X25519Ephemeral)
	if err != nil {
		return nil, err
	}
	dek, err := aead.Open(nil, w.Nonce, w.Wrapped, header)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDecrypt, err)
	}
	if len(dek) != DEKSize {
		return nil, fmt.Errorf("%w: unwrapped dek length %d", ErrInvalidKeySize, len(dek))
	}
	return dek, nil
}

func wrappedHeader(alg, keyID string, salt, nonce, kemCT, eph []byte) ([]byte, error) {
	w := &WrappedDEK{
		KeyID:           keyID,
		Algorithm:       alg,
		Salt:            salt,
		Nonce:           nonce,
		KEMCiphertext:   kemCT,
		X25519Ephemeral: eph,
		Wrapped:         []byte{0},
	}
	full, err := w.Bytes()
	if err != nil {
		return nil, err
	}
	return full[:len(full)-1], nil
}

func combineKEM(mlkemShared, xShared []byte, alg string, salt []byte) ([]byte, error) {
	t := NewTranscript("kem-combiner")
	t.WriteString(alg)
	t.WriteBytes(mlkemShared)
	t.WriteBytes(xShared)
	ikm := t.Sum()
	key, err := hkdf.Key(sha3.New256, ikm, salt, "monofs/pq/v1/kek/"+alg, DEKSize)
	if err != nil {
		return nil, fmt.Errorf("pqcrypto: hkdf: %w", err)
	}
	return key, nil
}

func kemAlgorithmByte(alg string) byte {
	switch alg {
	case KEMMLKEM768:
		return 1
	case KEMHybrid:
		return 2
	default:
		return 0
	}
}

func kemAlgorithmName(alg byte) string {
	switch alg {
	case 1:
		return KEMMLKEM768
	case 2:
		return KEMHybrid
	default:
		return ""
	}
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != DEKSize {
		return nil, fmt.Errorf("%w: aes-256 key must be %d bytes, got %d", ErrInvalidKeySize, DEKSize, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("pqcrypto: aes: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("pqcrypto: gcm: %w", err)
	}
	return aead, nil
}
