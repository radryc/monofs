package supplychain

import (
	"context"
	"os"
	"testing"
	"time"
)

const enforcePolicyYAML = `
version: 1
mode: enforce
require: {sbom: true, signature: true, provenance: true}
vulnerabilities:
  maxSeverity: high
  ignoreUnfixed: true
  allow:
    - {cve: CVE-2024-1, reason: "accepted", expires: "2030-01-31", approvedBy: "security"}
secrets: {blockOnFind: true}
sast: {blockOnSeverity: high}
`

func TestParsePolicy(t *testing.T) {
	p, err := ParsePolicy([]byte(enforcePolicyYAML))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.Mode != ModeEnforce || !p.Require.SBOM || !p.Require.Signature || !p.Require.Provenance {
		t.Fatalf("policy = %+v", p)
	}
	if p.Vulnerabilities.MaxSeverity != SeverityHigh || !p.Vulnerabilities.IgnoreUnfixed {
		t.Fatalf("vulnerability policy = %+v", p.Vulnerabilities)
	}
	if !p.Secrets.BlockOnFind || p.SAST.BlockOnSeverity != SeverityHigh {
		t.Fatalf("secrets/sast = %+v", p)
	}
}

func TestParsePolicyDefaults(t *testing.T) {
	p, err := ParsePolicy([]byte("version: 1\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.Mode != ModeReport || p.Vulnerabilities.MaxSeverity != SeverityHigh {
		t.Fatalf("defaults = %+v", p)
	}
}

func TestParsePolicyRejects(t *testing.T) {
	cases := []string{
		"version: 1\nmode: bogus\n",
		"version: 1\nvulnerabilities: {maxSeverity: bogus}\n",
		"version: 1\nvulnerabilities: {allow: [{reason: x}]}\n",
		"version: 1\nvulnerabilities: {allow: [{cve: CVE-1}]}\n",
		"version: 1\nsast: {blockOnSeverity: bogus}\n",
		"not: [valid",
	}
	for _, data := range cases {
		if _, err := ParsePolicy([]byte(data)); err == nil {
			t.Fatalf("expected an error for %q", data)
		}
	}
}

func TestWaiverActive(t *testing.T) {
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	if !(Waiver{}).Active(now) {
		t.Fatal("waiver without expiry must be active")
	}
	if !(Waiver{Expires: "2027-01-31"}).Active(now) {
		t.Fatal("future date waiver must be active")
	}
	if (Waiver{Expires: "2026-01-01"}).Active(now) {
		t.Fatal("past date waiver must be inactive")
	}
	if !(Waiver{Expires: "2027-01-31T00:00:00Z"}).Active(now) {
		t.Fatal("future RFC3339 waiver must be active")
	}
	if (Waiver{Expires: "garbage"}).Active(now) {
		t.Fatal("invalid expiry must be inactive")
	}
}

func TestEvaluateModes(t *testing.T) {
	now := time.Now().UTC()
	report := &ScanReport{Vulnerabilities: []Vulnerability{{ID: "CVE-9", Severity: SeverityCritical, Package: "p"}}}
	artifacts := Artifacts{SBOM: true, Signature: true, Provenance: true}

	for _, tc := range []struct {
		mode Mode
		want Result
	}{
		{ModeReport, ResultPass},
		{ModeWarn, ResultWarn},
		{ModeEnforce, ResultBlock},
	} {
		p := Policy{Mode: tc.mode, Vulnerabilities: VulnerabilityPolicy{MaxSeverity: SeverityHigh}}
		d := Evaluate(p, report, artifacts, now)
		if d.Result != tc.want {
			t.Fatalf("mode %s: result = %s, want %s", tc.mode, d.Result, tc.want)
		}
		if len(d.Blocked) != 1 {
			t.Fatalf("mode %s: blocked = %v", tc.mode, d.Blocked)
		}
	}
}

func TestEvaluateWaiversAndUnfixed(t *testing.T) {
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	artifacts := Artifacts{SBOM: true, Signature: true, Provenance: true}

	active := Policy{Mode: ModeEnforce, Vulnerabilities: VulnerabilityPolicy{
		MaxSeverity: SeverityHigh,
		Allow:       []Waiver{{CVE: "CVE-1", Reason: "ok", Expires: "2027-01-01"}},
	}}
	d := Evaluate(active, &ScanReport{Vulnerabilities: []Vulnerability{{ID: "CVE-1", Severity: SeverityCritical}}}, artifacts, now)
	if d.Result != ResultPass || len(d.Waived) != 1 {
		t.Fatalf("active waiver = %+v", d)
	}

	expired := Policy{Mode: ModeEnforce, Vulnerabilities: VulnerabilityPolicy{
		MaxSeverity: SeverityHigh,
		Allow:       []Waiver{{CVE: "CVE-1", Reason: "ok", Expires: "2026-01-01"}},
	}}
	d = Evaluate(expired, &ScanReport{Vulnerabilities: []Vulnerability{{ID: "CVE-1", Severity: SeverityCritical}}}, artifacts, now)
	if d.Result != ResultBlock {
		t.Fatalf("expired waiver = %+v", d)
	}

	unfixed := Policy{Mode: ModeEnforce, Vulnerabilities: VulnerabilityPolicy{MaxSeverity: SeverityHigh, IgnoreUnfixed: true}}
	d = Evaluate(unfixed, &ScanReport{Vulnerabilities: []Vulnerability{{ID: "CVE-2", Severity: SeverityCritical}}}, artifacts, now)
	if d.Result != ResultPass {
		t.Fatalf("ignoreUnfixed = %+v", d)
	}

	below := Policy{Mode: ModeEnforce, Vulnerabilities: VulnerabilityPolicy{MaxSeverity: SeverityHigh}}
	d = Evaluate(below, &ScanReport{Vulnerabilities: []Vulnerability{{ID: "CVE-3", Severity: SeverityLow}}}, artifacts, now)
	if d.Result != ResultPass {
		t.Fatalf("below threshold = %+v", d)
	}
}

func TestEvaluateArtifactsSecretsSAST(t *testing.T) {
	now := time.Now().UTC()
	p := Policy{
		Mode:            ModeEnforce,
		Require:         Require{SBOM: true, Signature: true, Provenance: true},
		Vulnerabilities: VulnerabilityPolicy{MaxSeverity: SeverityHigh},
		Secrets:         SecretPolicy{BlockOnFind: true},
		SAST:            SASTPolicy{BlockOnSeverity: SeverityHigh},
	}
	d := Evaluate(p, nil, Artifacts{}, now)
	if d.Result != ResultBlock || !d.MissingSBOM || !d.MissingSignature || !d.MissingProvenance {
		t.Fatalf("missing artifacts = %+v", d)
	}

	d = Evaluate(p, nil, Artifacts{SBOM: true, Signature: true, Provenance: true, Secrets: 2}, now)
	if d.Result != ResultBlock {
		t.Fatalf("secrets = %+v", d)
	}

	d = Evaluate(p, nil, Artifacts{
		SBOM: true, Signature: true, Provenance: true,
		SASTFindings: []Vulnerability{{ID: "SAST-1", Severity: SeverityCritical}},
	}, now)
	if d.Result != ResultBlock {
		t.Fatalf("sast = %+v", d)
	}
}

func TestStages(t *testing.T) {
	if !StageSourceScan.Before(StageBuild) || !StageBuild.Before(StagePublish) {
		t.Fatal("stage order is wrong")
	}
	if StagePublish.Before(StageBuild) {
		t.Fatal("publish must not be before build")
	}
	if !Stage("bogus").Valid() == false {
		t.Fatal("bogus stage should be invalid")
	}
	p := Policy{Mode: ModeEnforce, Require: Require{SBOM: true, Signature: true, Provenance: true}, Secrets: SecretPolicy{BlockOnFind: true}}
	if !p.StageBlocksPublish(StageSourceScan) || !p.StageBlocksPublish(StageImageScan) {
		t.Fatal("enforce policy should block on scan stages")
	}
	if (Policy{Mode: ModeReport}).StageBlocksPublish(StageImageScan) {
		t.Fatal("report mode must not block")
	}
}

type fakeBlobWriter struct{ files map[string][]byte }

func (f *fakeBlobWriter) WriteBlob(_ context.Context, path string, data []byte) error {
	if f.files == nil {
		f.files = map[string][]byte{}
	}
	f.files[path] = append([]byte(nil), data...)
	return nil
}

func (f *fakeBlobWriter) ReadBlob(_ context.Context, path string) ([]byte, error) {
	data, ok := f.files[path]
	if !ok {
		return nil, os.ErrNotExist
	}
	return data, nil
}

func TestAttestationStores(t *testing.T) {
	ctx := context.Background()
	att := Attestation{Tenant: "t", Repo: "app", Digest: "sha256:abc", Decision: Decision{Result: ResultPass}}

	mem := NewMemoryStore()
	if err := mem.Save(ctx, att); err != nil {
		t.Fatalf("memory save: %v", err)
	}
	got, err := mem.Load(ctx, "t", "app", "sha256:abc")
	if err != nil || got == nil || got.Digest != att.Digest {
		t.Fatalf("memory load = %+v,%v", got, err)
	}
	if got, _ := mem.Load(ctx, "t", "app", "missing"); got != nil {
		t.Fatalf("missing load = %+v", got)
	}
	if err := mem.Save(ctx, Attestation{}); err == nil {
		t.Fatal("memory save without digest should fail")
	}

	writer := &fakeBlobWriter{}
	path := NewPathStore(writer, "supplychain")
	if err := path.Save(ctx, att); err != nil {
		t.Fatalf("path save: %v", err)
	}
	got, err = path.Load(ctx, "t", "app", "sha256:abc")
	if err != nil || got == nil || got.Digest != att.Digest {
		t.Fatalf("path load = %+v,%v", got, err)
	}
	if err := path.Save(ctx, Attestation{}); err == nil {
		t.Fatal("path save without digest should fail")
	}
	if _, err := path.Load(ctx, "t", "app", "missing"); err == nil {
		t.Fatal("path load missing should fail")
	}
}

func BenchmarkEvaluate(b *testing.B) {
	report := &ScanReport{Vulnerabilities: make([]Vulnerability, 1000)}
	for i := range report.Vulnerabilities {
		report.Vulnerabilities[i] = Vulnerability{ID: "CVE-" + itoa(i), Severity: SeverityMedium, Package: "p"}
	}
	p := Policy{Mode: ModeEnforce, Vulnerabilities: VulnerabilityPolicy{MaxSeverity: SeverityHigh}}
	artifacts := Artifacts{SBOM: true, Signature: true, Provenance: true}
	now := time.Now().UTC()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = Evaluate(p, report, artifacts, now)
	}
}

func BenchmarkPathStoreSave(b *testing.B) {
	writer := &fakeBlobWriter{}
	store := NewPathStore(writer, "supplychain")
	att := Attestation{Tenant: "t", Repo: "app", Digest: "sha256:abc"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := store.Save(context.Background(), att); err != nil {
			b.Fatal(err)
		}
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [12]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(buf[pos:])
}
