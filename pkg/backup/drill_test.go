package backup

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func drillFixture(t *testing.T) (Manifest, string) {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "guardian"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "guardian", "state.json"), []byte("state"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest, err := BuildManifest(root, "m1", []UnitSource{{Name: "guardian-state", Path: "guardian"}},
		Encryption{Algorithm: "age"}, Retention{Daily: 1}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return manifest, root
}

func TestRunDrillAndSign(t *testing.T) {
	manifest, root := drillFixture(t)
	result := RunDrill(context.Background(), manifest, FSReader{Root: root}, time.Now())
	if !result.Passed || !result.Verified || len(result.Checks) < 3 {
		t.Fatalf("result = %+v", result)
	}
	if err := result.Sign("secret"); err != nil {
		t.Fatal(err)
	}
	if err := result.VerifySignature("secret"); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if err := result.VerifySignature("other"); err == nil {
		t.Fatal("wrong secret should fail")
	}
	tampered := result
	tampered.Passed = false
	if err := tampered.VerifySignature("secret"); err == nil {
		t.Fatal("tampered report should fail")
	}
	if err := (DrillResult{}).VerifySignature("secret"); err == nil {
		t.Fatal("unsigned report should fail")
	}
}

func TestRunDrillDetectsTamper(t *testing.T) {
	manifest, root := drillFixture(t)
	if err := os.WriteFile(filepath.Join(root, "guardian", "state.json"), []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	result := RunDrill(context.Background(), manifest, FSReader{Root: root}, time.Now())
	if result.Passed || result.Verified || result.Error == "" {
		t.Fatalf("result = %+v", result)
	}
}
