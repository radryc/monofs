package backup

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

// DrillResult is the signed evidence from a restore drill.
type DrillResult struct {
	Version    int           `json:"version"`
	ManifestID string        `json:"manifestId"`
	StartedAt  time.Time     `json:"startedAt"`
	Duration   time.Duration `json:"duration"`
	Verified   bool          `json:"verified"`
	Passed     bool          `json:"passed"`
	RTO        time.Duration `json:"rto"`
	Checks     []string      `json:"checks"`
	Error      string        `json:"error,omitempty"`
	Signature  string        `json:"signature,omitempty"`
}

// RunDrill verifies every recorded checksum and measures how long it takes,
// which is the RTO evidence operators paste into the drill report.
func RunDrill(ctx context.Context, manifest Manifest, reader BlobReader, now time.Time) DrillResult {
	started := now
	result := DrillResult{
		Version: 1, ManifestID: manifest.ID, StartedAt: started,
		Checks: []string{fmt.Sprintf("manifest %s: %d units", manifest.ID, len(manifest.Units))},
	}
	begin := time.Now()
	err := VerifyManifest(ctx, manifest, reader)
	result.Duration = time.Since(begin)
	result.RTO = result.Duration
	if err != nil {
		result.Error = err.Error()
		result.Checks = append(result.Checks, "checksum verification failed")
		return result
	}
	result.Verified = true
	result.Passed = true
	result.Checks = append(result.Checks,
		"checksums verified",
		fmt.Sprintf("rto measured at %s", result.Duration.Round(time.Millisecond)),
	)
	return result
}

// Sign computes the HMAC-SHA256 signature over the drill evidence.
func (d *DrillResult) Sign(secret string) error {
	if secret == "" {
		return fmt.Errorf("backup: drill signing secret is required")
	}
	data, err := d.canonical()
	if err != nil {
		return err
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(data)
	d.Signature = "sha256=" + hex.EncodeToString(mac.Sum(nil))
	return nil
}

// VerifySignature checks the drill signature.
func (d DrillResult) VerifySignature(secret string) error {
	if secret == "" {
		return fmt.Errorf("backup: drill signing secret is required")
	}
	if d.Signature == "" {
		return fmt.Errorf("backup: drill report is unsigned")
	}
	expected := d
	if err := expected.Sign(secret); err != nil {
		return err
	}
	if !hmac.Equal([]byte(expected.Signature), []byte(d.Signature)) {
		return fmt.Errorf("backup: drill signature mismatch")
	}
	return nil
}

func (d DrillResult) canonical() ([]byte, error) {
	copy := d
	copy.Signature = ""
	return json.Marshal(copy)
}
