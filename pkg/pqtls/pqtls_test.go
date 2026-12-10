package pqtls

import (
	"crypto/tls"
	"testing"
)

func TestApplyPreferred(t *testing.T) {
	t.Setenv("STRATA_TLS_MODE", "optional")
	t.Setenv("STRATA_TLS_PQC", "")
	cfg, err := Apply(&tls.Config{MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MinVersion != tls.VersionTLS13 {
		t.Fatalf("MinVersion = %x", cfg.MinVersion)
	}
	if len(cfg.CurvePreferences) == 0 || cfg.CurvePreferences[0] != tls.X25519MLKEM768 {
		t.Fatalf("curves = %v", cfg.CurvePreferences)
	}
}

func TestApplyLegacyDefaultsOff(t *testing.T) {
	t.Setenv("STRATA_TLS_MODE", "")
	t.Setenv("STRATA_TLS_PQC", "")
	cfg, err := Apply(&tls.Config{MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MinVersion != tls.VersionTLS12 || len(cfg.CurvePreferences) != 0 {
		t.Fatalf("legacy config changed: %+v", cfg)
	}
}
