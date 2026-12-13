package backup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRestoreApproval(t *testing.T) {
	secret := "approval-secret"
	approval := RestoreApproval{
		Version: 1, Principal: "oncall@example.com", Role: "backup.restore",
		Environment: "production", ManifestID: "backup-1",
		ApprovedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour),
	}
	if err := approval.Sign(secret); err != nil {
		t.Fatal(err)
	}
	if err := AuthorizeProductionRestore(approval, secret, "backup-1"); err != nil {
		t.Fatal(err)
	}
	if err := AuthorizeProductionRestore(approval, secret, "backup-2"); err == nil {
		t.Fatal("approval authorized a different manifest")
	}
	if err := AuthorizeProductionRestore(approval, "wrong", "backup-1"); err == nil {
		t.Fatal("approval verified with the wrong secret")
	}

	file := filepath.Join(t.TempDir(), "approval.json")
	data, _ := json.Marshal(approval)
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadRestoreApproval(file)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ManifestID != "backup-1" {
		t.Fatalf("loaded=%+v", loaded)
	}
}

func TestRestoreApprovalRejectsRole(t *testing.T) {
	approval := RestoreApproval{
		Version: 1, Principal: "x", Role: "maintainer", Environment: "production",
		ManifestID: "b", ExpiresAt: time.Now().UTC().Add(time.Hour),
	}
	if err := approval.Validate(); err == nil {
		t.Fatal("approval with the wrong role accepted")
	}
}
