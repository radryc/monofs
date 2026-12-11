package supplychain

import (
	"strings"
	"time"
)

// TrustRoot configures verification of a stored attestation.
type TrustRoot struct {
	// AllowedIdentities lists the signer identities (issuer/subject) accepted.
	// Empty means any non-empty signature is accepted.
	AllowedIdentities []string
	// RequireSignature upgrades a missing/untrusted signature to a failure.
	RequireSignature bool
	// RequireSBOMDigest requires the SBOM digest to equal the image digest.
	RequireSBOMDigest bool
}

// VerifyResult is the outcome of verifying an attestation.
type VerifyResult struct {
	Found       bool     `json:"found"`
	Decision    Decision `json:"decision"`
	SignatureOK bool     `json:"signatureOk"`
	SBOMMatch   bool     `json:"sbomMatch"`
}

// Verify checks a stored attestation against the policy and trust root. A nil
// attestation means the image has no record; the report/warn/enforce mode
// decides whether that blocks.
func Verify(att *Attestation, policy Policy, trust TrustRoot, now time.Time) VerifyResult {
	result := VerifyResult{Found: att != nil}
	var report *ScanReport
	artifacts := Artifacts{}
	if att != nil {
		report = att.Scan
		artifacts.SBOM = att.SBOM != nil
		artifacts.Signature = strings.TrimSpace(att.Signature) != ""
		artifacts.Provenance = strings.TrimSpace(att.Provenance) != ""
		result.SignatureOK = artifacts.Signature && identityAllowed(att.Signature, trust.AllowedIdentities)
		result.SBOMMatch = att.SBOM != nil && strings.TrimSpace(att.SBOM.Digest) == strings.TrimSpace(att.Digest)
	}

	decision := Evaluate(policy, report, artifacts, now)
	blocking := false
	if !result.Found {
		decision.Reasons = append(decision.Reasons, "no attestation for digest")
		blocking = true
	}
	if trust.RequireSignature && !result.SignatureOK {
		decision.Reasons = append(decision.Reasons, "signature missing or untrusted")
		blocking = true
	}
	if trust.RequireSBOMDigest && !result.SBOMMatch {
		decision.Reasons = append(decision.Reasons, "SBOM digest does not match the image digest")
		blocking = true
	}
	if blocking {
		switch policy.Mode {
		case ModeEnforce:
			decision.Result = ResultBlock
		case ModeWarn:
			if decision.Result == ResultPass {
				decision.Result = ResultWarn
			}
		default:
			// report: keep pass
		}
	}
	result.Decision = decision
	return result
}

func identityAllowed(identity string, allowed []string) bool {
	identity = strings.TrimSpace(identity)
	if identity == "" {
		return false
	}
	if len(allowed) == 0 {
		return true
	}
	for _, candidate := range allowed {
		if strings.EqualFold(strings.TrimSpace(candidate), identity) {
			return true
		}
	}
	return false
}
