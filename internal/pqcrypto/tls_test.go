package pqcrypto

import (
	"crypto/tls"
	"testing"
)

func TestApplyTLSPreferred(t *testing.T) {
	cfg, err := ApplyTLS(nil, TLSPQPreferred)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MinVersion != tls.VersionTLS13 {
		t.Fatalf("MinVersion = %x, want TLS 1.3", cfg.MinVersion)
	}
	if len(cfg.CurvePreferences) == 0 || cfg.CurvePreferences[0] != tls.X25519MLKEM768 {
		t.Fatalf("CurvePreferences = %v, want X25519MLKEM768 first", cfg.CurvePreferences)
	}
	if !TLSIsPQ(cfg) {
		t.Fatal("TLSIsPQ reported false")
	}
}

func TestApplyTLSRequiredRejectsClassicalOnly(t *testing.T) {
	cfg, err := ApplyTLS(&tls.Config{CurvePreferences: []tls.CurveID{tls.X25519}}, TLSPQRequired)
	if err != nil {
		t.Fatal(err)
	}
	for _, curve := range cfg.CurvePreferences {
		if curve == tls.X25519 || curve == tls.CurveP256 {
			t.Fatalf("required policy kept classical curve %v", curve)
		}
	}
}

func TestApplyTLSDoesNotMutateBase(t *testing.T) {
	base := &tls.Config{MinVersion: tls.VersionTLS12, CurvePreferences: []tls.CurveID{tls.X25519}}
	if _, err := ApplyTLS(base, TLSPQPreferred); err != nil {
		t.Fatal(err)
	}
	if base.MinVersion != tls.VersionTLS12 {
		t.Fatal("base config was mutated")
	}
}

func TestDefaultTLSConfig(t *testing.T) {
	cfg := DefaultTLSConfig(nil)
	if !TLSIsPQ(cfg) {
		t.Fatal("DefaultTLSConfig is not PQ")
	}
}
