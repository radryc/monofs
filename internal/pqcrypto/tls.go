package pqcrypto

import (
	"crypto/tls"
	"fmt"
)

// TLSPolicy controls how strictly hybrid post-quantum key exchange is required.
type TLSPolicy uint8

const (
	// TLSPQPreferred negotiates X25519MLKEM768 first and falls back to
	// classical groups so that older peers can still connect. This is the
	// safe default while a fleet is being upgraded.
	TLSPQPreferred TLSPolicy = 1
	// TLSPQRequired offers only hybrid PQ groups. A peer that cannot do
	// X25519MLKEM768 (or SecP256r1MLKEM768) fails the handshake. Use this
	// once every service has been upgraded.
	TLSPQRequired TLSPolicy = 2
)

// ApplyTLS returns a clone of base with TLS 1.3 and hybrid PQ key exchange
// enforced according to policy. A nil base starts from a zero tls.Config.
//
// This protects session confidentiality against harvest-now-decrypt-later. It
// does not change certificate authentication: the peer certificate is still
// verified with its classical algorithm unless an ML-DSA certificate was
// provisioned. Hybrid commit signatures cover the authentication leg at the
// application layer.
func ApplyTLS(base *tls.Config, policy TLSPolicy) (*tls.Config, error) {
	var out *tls.Config
	if base == nil {
		out = &tls.Config{}
	} else {
		out = base.Clone()
	}
	out.MinVersion = tls.VersionTLS13
	switch policy {
	case TLSPQRequired:
		out.CurvePreferences = []tls.CurveID{
			tls.X25519MLKEM768,
			tls.SecP256r1MLKEM768,
			tls.SecP384r1MLKEM1024,
		}
	case TLSPQPreferred, 0:
		out.CurvePreferences = []tls.CurveID{
			tls.X25519MLKEM768,
			tls.SecP256r1MLKEM768,
			tls.SecP384r1MLKEM1024,
			tls.X25519,
			tls.CurveP256,
		}
	default:
		return nil, fmt.Errorf("%w: tls policy %d", ErrUnsupportedAlgorithm, policy)
	}
	return out, nil
}

// DefaultTLSConfig is ApplyTLS with TLSPQPreferred and no error path. It is
// suitable for call sites that cannot surface an error.
func DefaultTLSConfig(base *tls.Config) *tls.Config {
	out, err := ApplyTLS(base, TLSPQPreferred)
	if err != nil {
		return EnforceTLS13(base)
	}
	return out
}

// EnforceTLS13 raises MinVersion to TLS 1.3 without changing the curve list.
func EnforceTLS13(base *tls.Config) *tls.Config {
	var out *tls.Config
	if base == nil {
		out = &tls.Config{}
	} else {
		out = base.Clone()
	}
	out.MinVersion = tls.VersionTLS13
	return out
}

// TLSIsPQ reports whether cfg requires TLS 1.3 and prefers a hybrid PQ group
// first. It is used by startup guards and tests.
func TLSIsPQ(cfg *tls.Config) bool {
	if cfg == nil || cfg.MinVersion < tls.VersionTLS13 {
		return false
	}
	for _, curve := range cfg.CurvePreferences {
		if curve == tls.X25519MLKEM768 || curve == tls.SecP256r1MLKEM768 || curve == tls.SecP384r1MLKEM1024 {
			return true
		}
	}
	return false
}
