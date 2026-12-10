package pqcrypto

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"

	mldsa65 "github.com/cloudflare/circl/sign/mldsa/mldsa65"
)

// HybridSignature is an Ed25519 signature plus an ML-DSA-65 signature over the
// same domain-separated transcript. Both must verify: there is no fallback to
// a single algorithm in hybrid mode.
type HybridSignature struct {
	KeyID   string `json:"key_id"`
	Suite   string `json:"suite"`
	Ed25519 []byte `json:"ed25519,omitempty"`
	MLDSA65 []byte `json:"mldsa65,omitempty"`
}

// VerifyMode selects which halves of a hybrid signature are enforced.
type VerifyMode uint8

const (
	// ModeHybrid requires both Ed25519 and ML-DSA-65. This is the default and
	// the only mode permitted for production callers.
	ModeHybrid VerifyMode = 1
	// ModeClassicalOnly verifies Ed25519 only. It exists for migration and
	// test vectors. Callers must opt into it explicitly.
	ModeClassicalOnly VerifyMode = 2
)

func (m VerifyMode) normalized() VerifyMode {
	if m == 0 {
		return ModeHybrid
	}
	return m
}

// Signer holds a hybrid signing key pair. The zero value is not usable.
type Signer struct {
	KeyID   string
	ed25519 ed25519.PrivateKey
	mldsa   *mldsa65.PrivateKey
}

// GenerateSigner creates a fresh Ed25519 + ML-DSA-65 key pair.
func GenerateSigner(keyID string) (*Signer, error) {
	if keyID == "" {
		return nil, fmt.Errorf("%w: empty key id", ErrInvalidKeySize)
	}
	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("pqcrypto: ed25519 keygen: %w", err)
	}
	_, pqPriv, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("pqcrypto: ml-dsa-65 keygen: %w", err)
	}
	return &Signer{KeyID: keyID, ed25519: edPriv, mldsa: pqPriv}, nil
}

// NewSigner reconstructs a signer from raw key bytes.
func NewSigner(keyID string, edPriv, pqPriv []byte) (*Signer, error) {
	if keyID == "" {
		return nil, fmt.Errorf("%w: empty key id", ErrInvalidKeySize)
	}
	if len(edPriv) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("%w: ed25519 private key must be %d bytes, got %d", ErrInvalidKeySize, ed25519.PrivateKeySize, len(edPriv))
	}
	priv := &mldsa65.PrivateKey{}
	if len(pqPriv) != mldsa65.PrivateKeySize {
		return nil, fmt.Errorf("%w: ml-dsa-65 private key must be %d bytes, got %d", ErrInvalidKeySize, mldsa65.PrivateKeySize, len(pqPriv))
	}
	if err := priv.UnmarshalBinary(pqPriv); err != nil {
		return nil, fmt.Errorf("pqcrypto: ml-dsa-65 private key: %w", err)
	}
	return &Signer{KeyID: keyID, ed25519: append(ed25519.PrivateKey(nil), edPriv...), mldsa: priv}, nil
}

// PublicKey returns the verifier-side half of the signer.
func (s *Signer) PublicKey() (*HybridPublicKey, error) {
	if s == nil || len(s.ed25519) == 0 || s.mldsa == nil {
		return nil, fmt.Errorf("%w: uninitialised signer", ErrInvalidKeySize)
	}
	return &HybridPublicKey{
		KeyID:   s.KeyID,
		Ed25519: append([]byte(nil), s.ed25519.Public().(ed25519.PublicKey)...),
		MLDSA65: s.mldsa.Public().(*mldsa65.PublicKey).Bytes(),
	}, nil
}

// Sign returns a hybrid signature over the domain-separated transcript of
// message. The same keyID is bound into the transcript, so a signature cannot
// be replayed under a different identity.
func (s *Signer) Sign(domain string, message []byte) (*HybridSignature, error) {
	if s == nil || len(s.ed25519) == 0 || s.mldsa == nil {
		return nil, fmt.Errorf("%w: uninitialised signer", ErrInvalidKeySize)
	}
	digest := signedDigest(domain, s.KeyID, message)
	edSig := ed25519.Sign(s.ed25519, digest)
	pqSig := make([]byte, mldsa65.SignatureSize)
	if err := mldsa65.SignTo(s.mldsa, digest, []byte(Suite), false, pqSig); err != nil {
		return nil, fmt.Errorf("pqcrypto: ml-dsa-65 sign: %w", err)
	}
	return &HybridSignature{
		KeyID:   s.KeyID,
		Suite:   Suite,
		Ed25519: edSig,
		MLDSA65: pqSig,
	}, nil
}

// HybridPublicKey is the verifier-side material for one key id.
type HybridPublicKey struct {
	KeyID   string `json:"key_id"`
	Ed25519 []byte `json:"ed25519"`
	MLDSA65 []byte `json:"mldsa65"`
}

// MarshalJSON implements json.Marshaler with explicit algorithm identifiers.
func (k *HybridPublicKey) MarshalJSON() ([]byte, error) {
	type wire struct {
		KeyID   string `json:"key_id"`
		Ed25519 string `json:"ed25519"`
		MLDSA65 string `json:"mldsa65"`
	}
	return json.Marshal(wire{KeyID: k.KeyID, Ed25519: mustBase64(k.Ed25519), MLDSA65: mustBase64(k.MLDSA65)})
}

// UnmarshalJSON implements json.Unmarshaler with strict length checks.
func (k *HybridPublicKey) UnmarshalJSON(data []byte) error {
	type wire struct {
		KeyID   string `json:"key_id"`
		Ed25519 string `json:"ed25519"`
		MLDSA65 string `json:"mldsa65"`
	}
	var w wire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	ed, err := decodeBase64(w.Ed25519)
	if err != nil {
		return fmt.Errorf("pqcrypto: ed25519 public key: %w", err)
	}
	pq, err := decodeBase64(w.MLDSA65)
	if err != nil {
		return fmt.Errorf("pqcrypto: ml-dsa-65 public key: %w", err)
	}
	if len(ed) != ed25519.PublicKeySize {
		return fmt.Errorf("%w: ed25519 public key length %d", ErrInvalidKeySize, len(ed))
	}
	if len(pq) != mldsa65.PublicKeySize {
		return fmt.Errorf("%w: ml-dsa-65 public key length %d", ErrInvalidKeySize, len(pq))
	}
	k.KeyID = w.KeyID
	k.Ed25519 = ed
	k.MLDSA65 = pq
	return nil
}

// Verifier checks hybrid signatures against a registry of public keys.
// The zero value is usable but rejects every signature until keys are added.
type Verifier struct {
	keys map[string]*HybridPublicKey
	mode VerifyMode
}

// NewVerifier creates a verifier. The default mode is ModeHybrid.
func NewVerifier(keys ...*HybridPublicKey) *Verifier {
	v := &Verifier{keys: make(map[string]*HybridPublicKey, len(keys)), mode: ModeHybrid}
	for _, k := range keys {
		if k == nil {
			continue
		}
		if err := v.AddKey(k); err != nil {
			// Store a nil entry so that Verify fails closed rather than
			// silently ignoring an invalid key.
			v.keys[k.KeyID] = nil
		}
	}
	return v
}

// SetMode changes the verification policy. ModeClassicalOnly is rejected
// unless the caller is explicit; the method exists for tests and migration.
func (v *Verifier) SetMode(mode VerifyMode) {
	if v == nil {
		return
	}
	v.mode = mode.normalized()
}

// Mode returns the effective verification mode.
func (v *Verifier) Mode() VerifyMode {
	if v == nil {
		return ModeHybrid
	}
	return v.mode.normalized()
}

// AddKey registers a public key.
func (v *Verifier) AddKey(k *HybridPublicKey) error {
	if k == nil {
		return fmt.Errorf("%w: nil public key", ErrInvalidKeySize)
	}
	if k.KeyID == "" {
		return fmt.Errorf("%w: empty key id", ErrInvalidKeySize)
	}
	if len(k.Ed25519) != ed25519.PublicKeySize {
		return fmt.Errorf("%w: ed25519 public key length %d", ErrInvalidKeySize, len(k.Ed25519))
	}
	if len(k.MLDSA65) != mldsa65.PublicKeySize {
		return fmt.Errorf("%w: ml-dsa-65 public key length %d", ErrInvalidKeySize, len(k.MLDSA65))
	}
	if v.keys == nil {
		v.keys = make(map[string]*HybridPublicKey)
	}
	v.keys[k.KeyID] = k
	return nil
}

// PublicKeys returns a snapshot of the registered public keys.
func (v *Verifier) PublicKeys() []*HybridPublicKey {
	if v == nil {
		return nil
	}
	out := make([]*HybridPublicKey, 0, len(v.keys))
	for _, k := range v.keys {
		if k != nil {
			out = append(out, k)
		}
	}
	return out
}

// Verify checks sig over the domain transcript of message.
func (v *Verifier) Verify(domain string, message []byte, sig *HybridSignature) error {
	if v == nil {
		return fmt.Errorf("%w: nil verifier", ErrInvalidSignature)
	}
	if sig == nil {
		return ErrMissingSignature
	}
	if sig.Suite != "" && sig.Suite != Suite {
		return fmt.Errorf("%w: signature suite %q", ErrUnsupportedAlgorithm, sig.Suite)
	}
	pub, ok := v.keys[sig.KeyID]
	if !ok || pub == nil {
		return fmt.Errorf("%w: %q", ErrUnknownKey, sig.KeyID)
	}
	if len(sig.Ed25519) != ed25519.SignatureSize {
		return fmt.Errorf("%w: ed25519 signature length %d", ErrInvalidSignature, len(sig.Ed25519))
	}
	digest := signedDigest(domain, sig.KeyID, message)
	if !ed25519.Verify(ed25519.PublicKey(pub.Ed25519), digest, sig.Ed25519) {
		return fmt.Errorf("%w: ed25519", ErrInvalidSignature)
	}
	mode := v.Mode()
	if mode == ModeClassicalOnly {
		return nil
	}
	if len(sig.MLDSA65) != mldsa65.SignatureSize {
		return fmt.Errorf("%w: ml-dsa-65 signature length %d", ErrInvalidSignature, len(sig.MLDSA65))
	}
	pqPub := &mldsa65.PublicKey{}
	if err := pqPub.UnmarshalBinary(pub.MLDSA65); err != nil {
		return fmt.Errorf("%w: ml-dsa-65 public key: %v", ErrInvalidSignature, err)
	}
	if !mldsa65.Verify(pqPub, digest, []byte(Suite), sig.MLDSA65) {
		return fmt.Errorf("%w: ml-dsa-65", ErrInvalidSignature)
	}
	return nil
}

// signedDigest binds the protocol suite, operation domain, key id and message
// into a single length-prefixed transcript.
func signedDigest(domain, keyID string, message []byte) []byte {
	t := NewTranscript(domain)
	t.WriteString("hybrid-signature")
	t.WriteString(keyID)
	t.WriteBytes(message)
	return t.Sum()
}
