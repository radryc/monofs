package supplychain

import (
	"fmt"
	"strings"
	"time"
)

// Vulnerability is one CVE finding from an image scan.
type Vulnerability struct {
	ID               string   `json:"id"`
	Severity         Severity `json:"severity"`
	Package          string   `json:"package"`
	InstalledVersion string   `json:"installedVersion"`
	FixedVersion     string   `json:"fixedVersion,omitempty"`
}

// ScanReport is the normalized Trivy output.
type ScanReport struct {
	ImageDigest     string          `json:"imageDigest"`
	GeneratedAt     time.Time       `json:"generatedAt"`
	Vulnerabilities []Vulnerability `json:"vulnerabilities"`
}

// SBOM is the normalized Syft output.
type SBOM struct {
	Digest   string    `json:"digest"`
	Format   string    `json:"format"`
	Packages []Package `json:"packages,omitempty"`
}

// Package is one SBOM entry.
type Package struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	License string `json:"license,omitempty"`
}

// Result is the outcome of a policy evaluation.
type Result string

const (
	ResultPass  Result = "pass"
	ResultWarn  Result = "warn"
	ResultBlock Result = "block"
)

// Decision is the policy verdict for one image or build.
type Decision struct {
	Mode              Mode     `json:"mode"`
	Result            Result   `json:"result"`
	Reasons           []string `json:"reasons,omitempty"`
	Blocked           []string `json:"blocked,omitempty"`
	Waived            []string `json:"waived,omitempty"`
	MissingSBOM       bool     `json:"missingSbom,omitempty"`
	MissingSignature  bool     `json:"missingSignature,omitempty"`
	MissingProvenance bool     `json:"missingProvenance,omitempty"`
}

// BlockedPublish reports whether the decision must stop a publish/apply.
func (d Decision) BlockedPublish() bool { return d.Result == ResultBlock }

// Artifacts reports which supply-chain artifacts are present.
type Artifacts struct {
	SBOM       bool
	Signature  bool
	Provenance bool
	// Secrets is the number of secrets found by the source scan.
	Secrets int
	// SASTFindings are static-analysis findings (severity is used to gate).
	SASTFindings []Vulnerability
}

// Evaluate applies the policy. The result is pass in report mode, warn in warn
// mode, and block in enforce mode when any gate fails.
func Evaluate(policy Policy, report *ScanReport, artifacts Artifacts, now time.Time) Decision {
	decision := Decision{Mode: policy.Mode, Result: ResultPass}
	blocking := false

	if policy.Require.SBOM && !artifacts.SBOM {
		decision.MissingSBOM = true
		decision.Reasons = append(decision.Reasons, "missing SBOM")
		blocking = true
	}
	if policy.Require.Signature && !artifacts.Signature {
		decision.MissingSignature = true
		decision.Reasons = append(decision.Reasons, "missing signature")
		blocking = true
	}
	if policy.Require.Provenance && !artifacts.Provenance {
		decision.MissingProvenance = true
		decision.Reasons = append(decision.Reasons, "missing provenance")
		blocking = true
	}

	if policy.Secrets.BlockOnFind && artifacts.Secrets > 0 {
		decision.Reasons = append(decision.Reasons, fmt.Sprintf("%d secret(s) found", artifacts.Secrets))
		blocking = true
	}

	if policy.SAST.BlockOnSeverity != "" {
		for _, finding := range artifacts.SASTFindings {
			if finding.Severity.rank() >= policy.SAST.BlockOnSeverity.rank() {
				decision.Blocked = append(decision.Blocked, finding.ID)
				decision.Reasons = append(decision.Reasons, fmt.Sprintf("sast %s %s", finding.ID, finding.Severity))
				blocking = true
			}
		}
	}

	if report != nil {
		waivers := map[string]Waiver{}
		for _, w := range policy.Vulnerabilities.Allow {
			if w.Active(now) {
				waivers[strings.ToUpper(strings.TrimSpace(w.CVE))] = w
			}
		}
		threshold := policy.Vulnerabilities.MaxSeverity.rank()
		for _, v := range report.Vulnerabilities {
			if _, ok := waivers[strings.ToUpper(strings.TrimSpace(v.ID))]; ok {
				decision.Waived = append(decision.Waived, v.ID)
				continue
			}
			if policy.Vulnerabilities.IgnoreUnfixed && strings.TrimSpace(v.FixedVersion) == "" {
				continue
			}
			if v.Severity.rank() > 0 && v.Severity.rank() >= threshold {
				decision.Blocked = append(decision.Blocked, v.ID)
				decision.Reasons = append(decision.Reasons, fmt.Sprintf("%s %s (%s)", v.ID, v.Package, v.Severity))
				blocking = true
			}
		}
	}

	if !blocking {
		return decision
	}
	switch policy.Mode {
	case ModeEnforce:
		decision.Result = ResultBlock
	case ModeWarn:
		decision.Result = ResultWarn
	default:
		decision.Result = ResultPass
	}
	return decision
}
