package pqtls

import (
	"crypto/tls"
	"slices"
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
	want := []tls.CurveID{
		tls.X25519MLKEM768,
		tls.SecP256r1MLKEM768,
		tls.SecP384r1MLKEM1024,
		tls.X25519,
		tls.CurveP256,
	}
	if !slices.Equal(cfg.CurvePreferences, want) {
		t.Fatalf("curves = %v, want %v", cfg.CurvePreferences, want)
	}
}

func TestApplyRequired(t *testing.T) {
	t.Setenv("STRATA_TLS_MODE", "required")
	t.Setenv("STRATA_TLS_PQC", "required")
	cfg, err := Apply(&tls.Config{MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	want := []tls.CurveID{
		tls.X25519MLKEM768,
		tls.SecP256r1MLKEM768,
		tls.SecP384r1MLKEM1024,
	}
	if !slices.Equal(cfg.CurvePreferences, want) {
		t.Fatalf("curves = %v, want %v", cfg.CurvePreferences, want)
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
