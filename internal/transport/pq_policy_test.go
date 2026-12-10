package transport

import (
	"crypto/tls"
	"testing"

	"github.com/radryc/monofs/internal/pqcrypto"
)

func TestPQPolicyFromEnv(t *testing.T) {
	cases := []struct {
		raw  string
		want pqcrypto.TLSPolicy
		off  bool
	}{
		{"", pqcrypto.TLSPQPreferred, false},
		{"preferred", pqcrypto.TLSPQPreferred, false},
		{"required", pqcrypto.TLSPQRequired, false},
		{"off", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			t.Setenv("STRATA_TLS_PQC", tc.raw)
			got, off, err := pqPolicyFromEnv()
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want || off != tc.off {
				t.Fatalf("pqPolicyFromEnv(%q) = (%v,%v), want (%v,%v)", tc.raw, got, off, tc.want, tc.off)
			}
		})
	}
}

func TestLoadRejectsInvalidPQPolicy(t *testing.T) {
	t.Setenv("STRATA_TLS_PQC", "quantum-ish")
	if _, err := Load(); err == nil {
		t.Fatal("expected invalid STRATA_TLS_PQC to fail")
	}
}

func TestApplyPQToTLSConfig(t *testing.T) {
	cfg := Config{pq: pqcrypto.TLSPQPreferred}
	out, err := cfg.applyPQ(&tls.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if !pqcrypto.TLSIsPQ(out) {
		t.Fatal("applyPQ did not produce a PQ TLS config")
	}

	off := Config{pqOff: true}
	plain, err := off.applyPQ(&tls.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if plain.MinVersion != 0 {
		t.Fatal("pq off should leave the base config unchanged")
	}
}
