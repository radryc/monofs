// Package supplychain implements the supply-chain policy, attestation store, and
// stage model used by the pipeline worker and Guardian CHECK. The external
// scanners (gitleaks, Syft, Trivy, cosign) run as pipeline steps; this package
// owns the policy decision and the durable attestation record.
package supplychain

import (
	"fmt"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Mode controls how a policy failure is treated.
type Mode string

const (
	ModeReport  Mode = "report"
	ModeWarn    Mode = "warn"
	ModeEnforce Mode = "enforce"
)

// Valid reports whether the mode is recognized.
func (m Mode) Valid() bool { return m == ModeReport || m == ModeWarn || m == ModeEnforce }

// Severity is a vulnerability severity.
type Severity string

const (
	SeverityUnknown  Severity = "unknown"
	SeverityLow      Severity = "low"
	SeverityMedium   Severity = "medium"
	SeverityHigh     Severity = "high"
	SeverityCritical Severity = "critical"
)

func (s Severity) rank() int {
	switch strings.ToLower(strings.TrimSpace(string(s))) {
	case "critical":
		return 4
	case "high":
		return 3
	case "medium":
		return 2
	case "low":
		return 1
	default:
		return 0
	}
}

// Valid reports whether the severity is a known rank.
func (s Severity) Valid() bool { return s.rank() > 0 }

// Policy is the per-partition supply-chain policy.
type Policy struct {
	Version         int                 `yaml:"version" json:"version"`
	Mode            Mode                `yaml:"mode" json:"mode"`
	Require         Require             `yaml:"require" json:"require"`
	Vulnerabilities VulnerabilityPolicy `yaml:"vulnerabilities" json:"vulnerabilities"`
	Secrets         SecretPolicy        `yaml:"secrets" json:"secrets"`
	SAST            SASTPolicy          `yaml:"sast" json:"sast"`
}

// Require lists artifacts that must be present before publish.
type Require struct {
	SBOM       bool `yaml:"sbom" json:"sbom"`
	Signature  bool `yaml:"signature" json:"signature"`
	Provenance bool `yaml:"provenance" json:"provenance"`
}

// VulnerabilityPolicy configures the CVE gate and waivers.
type VulnerabilityPolicy struct {
	MaxSeverity   Severity `yaml:"maxSeverity" json:"maxSeverity"`
	IgnoreUnfixed bool     `yaml:"ignoreUnfixed" json:"ignoreUnfixed"`
	Allow         []Waiver `yaml:"allow" json:"allow"`
}

// Waiver suppresses one CVE until it expires.
type Waiver struct {
	CVE        string `yaml:"cve" json:"cve"`
	Reason     string `yaml:"reason" json:"reason"`
	Expires    string `yaml:"expires" json:"expires"`
	ApprovedBy string `yaml:"approvedBy" json:"approvedBy"`
}

// Active reports whether the waiver is still in effect at now.
func (w Waiver) Active(now time.Time) bool {
	if strings.TrimSpace(w.Expires) == "" {
		return true
	}
	t, err := time.Parse("2006-01-02", strings.TrimSpace(w.Expires))
	if err != nil {
		t, err = time.Parse(time.RFC3339, strings.TrimSpace(w.Expires))
		if err != nil {
			return false
		}
	}
	return !now.After(t)
}

// SecretPolicy configures the source secret scan gate.
type SecretPolicy struct {
	BlockOnFind bool `yaml:"blockOnFind" json:"blockOnFind"`
}

// SASTPolicy configures the optional SAST gate.
type SASTPolicy struct {
	BlockOnSeverity Severity `yaml:"blockOnSeverity" json:"blockOnSeverity"`
}

// DefaultPolicy is a safe, report-only policy with a high-severity gate.
func DefaultPolicy() Policy {
	return Policy{
		Version:         1,
		Mode:            ModeReport,
		Vulnerabilities: VulnerabilityPolicy{MaxSeverity: SeverityHigh},
	}
}

// ParsePolicy parses and validates a policy document.
func ParsePolicy(data []byte) (Policy, error) {
	var p Policy
	if err := yaml.Unmarshal(data, &p); err != nil {
		return Policy{}, fmt.Errorf("supplychain: parse policy: %w", err)
	}
	if err := p.Validate(); err != nil {
		return Policy{}, err
	}
	return p, nil
}

// Validate applies defaults and rejects invalid policies.
func (p *Policy) Validate() error {
	if p.Version == 0 {
		p.Version = 1
	}
	if p.Mode == "" {
		p.Mode = ModeReport
	}
	if !p.Mode.Valid() {
		return fmt.Errorf("supplychain: invalid mode %q (report|warn|enforce)", p.Mode)
	}
	if p.Vulnerabilities.MaxSeverity == "" {
		p.Vulnerabilities.MaxSeverity = SeverityHigh
	}
	if !p.Vulnerabilities.MaxSeverity.Valid() {
		return fmt.Errorf("supplychain: invalid maxSeverity %q", p.Vulnerabilities.MaxSeverity)
	}
	for i, w := range p.Vulnerabilities.Allow {
		if strings.TrimSpace(w.CVE) == "" {
			return fmt.Errorf("supplychain: waiver[%d] has no cve", i)
		}
		if strings.TrimSpace(w.Reason) == "" {
			return fmt.Errorf("supplychain: waiver[%d] has no reason", i)
		}
	}
	if p.SAST.BlockOnSeverity != "" && !p.SAST.BlockOnSeverity.Valid() {
		return fmt.Errorf("supplychain: invalid sast.blockOnSeverity %q", p.SAST.BlockOnSeverity)
	}
	return nil
}
