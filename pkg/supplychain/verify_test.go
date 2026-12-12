package supplychain

import (
	"testing"
	"time"
)

func TestVerifyFoundPass(t *testing.T) {
	now := time.Now().UTC()
	p := Policy{Mode: ModeEnforce, Vulnerabilities: VulnerabilityPolicy{MaxSeverity: SeverityHigh}}
	att := &Attestation{
		Digest:    "sha256:abc",
		Signature: "https://issuer|ci@example.com",
		SBOM:      &SBOM{Digest: "sha256:abc"},
	}
	res := Verify(att, p, TrustRoot{
		AllowedIdentities: []string{"https://issuer|ci@example.com"},
		RequireSignature:  true,
		RequireSBOMDigest: true,
	}, now)
	if !res.Found || !res.SignatureOK || !res.SBOMMatch || res.Decision.Result != ResultPass {
		t.Fatalf("verify = %+v", res)
	}
}

func TestVerifyMissingAttestation(t *testing.T) {
	now := time.Now().UTC()
	report := Policy{Mode: ModeReport}
	warn := Policy{Mode: ModeWarn}
	enforce := Policy{Mode: ModeEnforce}
	if res := Verify(nil, report, TrustRoot{}, now); res.Found || res.Decision.Result != ResultPass {
		t.Fatalf("report missing = %+v", res)
	}
	if res := Verify(nil, warn, TrustRoot{}, now); res.Decision.Result != ResultWarn {
		t.Fatalf("warn missing = %+v", res)
	}
	if res := Verify(nil, enforce, TrustRoot{}, now); res.Decision.Result != ResultBlock {
		t.Fatalf("enforce missing = %+v", res)
	}
}

func TestVerifyUntrustedSignature(t *testing.T) {
	now := time.Now().UTC()
	p := Policy{Mode: ModeEnforce}
	att := &Attestation{Digest: "sha256:abc", Signature: "https://evil|attacker", SBOM: &SBOM{Digest: "sha256:abc"}}
	res := Verify(att, p, TrustRoot{
		AllowedIdentities: []string{"https://issuer|ci@example.com"},
		RequireSignature:  true,
	}, now)
	if res.SignatureOK || res.Decision.Result != ResultBlock {
		t.Fatalf("verify = %+v", res)
	}
}

func TestVerifySBOMDigestMismatch(t *testing.T) {
	now := time.Now().UTC()
	p := Policy{Mode: ModeEnforce}
	att := &Attestation{Digest: "sha256:abc", Signature: "id", SBOM: &SBOM{Digest: "sha256:other"}}
	res := Verify(att, p, TrustRoot{RequireSBOMDigest: true}, now)
	if res.SBOMMatch || res.Decision.Result != ResultBlock {
		t.Fatalf("verify = %+v", res)
	}
}

func TestVerifyCVEs(t *testing.T) {
	now := time.Now().UTC()
	p := Policy{Mode: ModeEnforce, Vulnerabilities: VulnerabilityPolicy{MaxSeverity: SeverityHigh}}
	att := &Attestation{
		Digest:    "sha256:abc",
		Signature: "id",
		SBOM:      &SBOM{Digest: "sha256:abc"},
		Scan:      &ScanReport{Vulnerabilities: []Vulnerability{{ID: "CVE-1", Severity: SeverityCritical}}},
	}
	res := Verify(att, p, TrustRoot{}, now)
	if res.Decision.Result != ResultBlock {
		t.Fatalf("verify = %+v", res)
	}
}

func TestIdentityAllowed(t *testing.T) {
	if identityAllowed("", nil) {
		t.Fatal("empty identity must not be allowed")
	}
	if !identityAllowed("id", nil) {
		t.Fatal("any identity must be allowed with an empty allowlist")
	}
	if !identityAllowed("ID", []string{"id"}) {
		t.Fatal("allowlist match must be case-insensitive")
	}
	if identityAllowed("id2", []string{"id"}) {
		t.Fatal("allowlist mismatch must be rejected")
	}
}

func BenchmarkVerify(b *testing.B) {
	now := time.Now().UTC()
	att := &Attestation{
		Digest:    "sha256:abc",
		Signature: "id",
		SBOM:      &SBOM{Digest: "sha256:abc"},
		Scan:      &ScanReport{Vulnerabilities: []Vulnerability{{ID: "CVE-1", Severity: SeverityMedium}}},
	}
	p := Policy{Mode: ModeEnforce, Vulnerabilities: VulnerabilityPolicy{MaxSeverity: SeverityHigh}}
	trust := TrustRoot{RequireSignature: true, RequireSBOMDigest: true}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = Verify(att, p, trust, now)
	}
}
