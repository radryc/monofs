// Package pqtls applies the shared STRATA_TLS_PQC policy to a *tls.Config.
//
// It exists so Guardian, Doctor, LB, and other services that still use the
// published github.com/radryc/tlsx module can negotiate the hybrid
// X25519MLKEM768 group without waiting for a tlsx release.
package pqtls

import (
	"crypto/tls"
	"fmt"
	"os"
	"strings"
)

// Policy returns the effective policy: off, preferred, or required.
// An explicit STRATA_TLS_PQC always wins. When it is unset, a TLS-enabled
// STRATA_TLS_MODE defaults to preferred; legacy TLS (mode off) keeps its
// pre-PQC behaviour so direct API callers are not surprised.
func Policy() string {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("STRATA_TLS_PQC")))
	if raw != "" {
		return raw
	}
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("STRATA_TLS_MODE")))
	if mode == "" || mode == "off" {
		return "off"
	}
	return "preferred"
}

// Apply raises cfg to TLS 1.3 and installs hybrid PQ key-exchange preferences.
// "off" leaves the config untouched. A nil config is returned unchanged.
func Apply(cfg *tls.Config) (*tls.Config, error) {
	if cfg == nil {
		return nil, nil
	}
	switch Policy() {
	case "off":
		return cfg, nil
	case "preferred":
		cfg.MinVersion = tls.VersionTLS13
		cfg.CurvePreferences = []tls.CurveID{
			tls.X25519MLKEM768,
			tls.SecP256r1MLKEM768,
			tls.SecP384r1MLKEM1024,
			tls.X25519,
			tls.CurveP256,
		}
	case "required":
		cfg.MinVersion = tls.VersionTLS13
		cfg.CurvePreferences = []tls.CurveID{
			tls.X25519MLKEM768,
			tls.SecP256r1MLKEM768,
			tls.SecP384r1MLKEM1024,
		}
	default:
		return nil, fmt.Errorf("pqtls: invalid STRATA_TLS_PQC %q (want off, preferred or required)", Policy())
	}
	return cfg, nil
}
