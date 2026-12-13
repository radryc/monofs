package backup

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// RestoreApproval is the signed, expiring authorization required before a
// production restore. It is deliberately narrow: it names the manifest and the
// environment, so an approval for a staging backup cannot authorize production.
type RestoreApproval struct {
	Version     int       `json:"version"`
	Principal   string    `json:"principal"`
	Role        string    `json:"role"`
	Environment string    `json:"environment"`
	ManifestID  string    `json:"manifestId"`
	ApprovedAt  time.Time `json:"approvedAt"`
	ExpiresAt   time.Time `json:"expiresAt"`
	Reason      string    `json:"reason,omitempty"`
	Signature   string    `json:"signature,omitempty"`
}

// LoadRestoreApproval reads and validates a signed approval file.
func LoadRestoreApproval(path string) (RestoreApproval, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return RestoreApproval{}, err
	}
	var approval RestoreApproval
	if err := json.Unmarshal(data, &approval); err != nil {
		return RestoreApproval{}, fmt.Errorf("backup: parse approval: %w", err)
	}
	return approval, approval.Validate()
}

func (a RestoreApproval) Validate() error {
	if a.Version == 0 {
		return fmt.Errorf("backup: approval version is required")
	}
	if strings.TrimSpace(a.Principal) == "" {
		return fmt.Errorf("backup: approval principal is required")
	}
	if !strings.EqualFold(strings.TrimSpace(a.Role), "backup.restore") {
		return fmt.Errorf("backup: approval role must be backup.restore (got %q)", a.Role)
	}
	if strings.TrimSpace(a.Environment) == "" {
		return fmt.Errorf("backup: approval environment is required")
	}
	if strings.TrimSpace(a.ManifestID) == "" {
		return fmt.Errorf("backup: approval manifestId is required")
	}
	if a.ExpiresAt.IsZero() || !a.ExpiresAt.After(time.Now().UTC()) {
		return fmt.Errorf("backup: approval is expired")
	}
	return nil
}

// Sign computes the HMAC-SHA256 signature over the approval body.
func (a *RestoreApproval) Sign(secret string) error {
	if strings.TrimSpace(secret) == "" {
		return fmt.Errorf("backup: approval signing secret is required")
	}
	data, err := a.canonical()
	if err != nil {
		return err
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(data)
	a.Signature = "sha256=" + hex.EncodeToString(mac.Sum(nil))
	return nil
}

// VerifySignature checks the approval signature.
func (a RestoreApproval) VerifySignature(secret string) error {
	if strings.TrimSpace(secret) == "" {
		return fmt.Errorf("backup: approval signing secret is required")
	}
	if a.Signature == "" {
		return fmt.Errorf("backup: approval is unsigned")
	}
	expected := a
	if err := expected.Sign(secret); err != nil {
		return err
	}
	if !hmac.Equal([]byte(expected.Signature), []byte(a.Signature)) {
		return fmt.Errorf("backup: approval signature mismatch")
	}
	return nil
}

func (a RestoreApproval) canonical() ([]byte, error) {
	copy := a
	copy.Signature = ""
	return json.Marshal(copy)
}

// AuthorizeProductionRestore enforces the production guard: the approval must
// be signed, unexpired, scoped to the manifest, and carry backup.restore.
func AuthorizeProductionRestore(approval RestoreApproval, secret, manifestID string) error {
	if err := approval.Validate(); err != nil {
		return err
	}
	if err := approval.VerifySignature(secret); err != nil {
		return err
	}
	if approval.ManifestID != manifestID {
		return fmt.Errorf("backup: approval is for manifest %q, not %q", approval.ManifestID, manifestID)
	}
	if !strings.EqualFold(approval.Environment, "production") {
		return fmt.Errorf("backup: approval environment is %q, not production", approval.Environment)
	}
	return nil
}
