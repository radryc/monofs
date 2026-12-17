package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/radryc/monofs/internal/pqcrypto"
)

func TestBackupManifestVerifyAndPlan(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "metadata"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "logengine"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "metadata", "state.json"), []byte("state"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "logengine", "wal.bin"), []byte("wal"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(dir, "manifest.json")
	var out, errOut bytes.Buffer
	code := run([]string{
		"manifest", "--dir", dir, "--id", "bk-1", "--out", manifestPath,
		"--unit", "metadata=metadata", "--unit", "logengine=logengine",
	}, &out, &errOut)
	if code != 0 {
		t.Fatalf("manifest code=%d stderr=%s", code, errOut.String())
	}

	errOut.Reset()
	out.Reset()
	if code := run([]string{"verify", "--manifest", manifestPath, "--dir", dir}, &out, &errOut); code != 0 {
		t.Fatalf("verify code=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "verified") {
		t.Fatalf("verify out=%s", out.String())
	}

	// Tampering fails verification.
	if err := os.WriteFile(filepath.Join(dir, "metadata", "state.json"), []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	errOut.Reset()
	if code := run([]string{"verify", "--manifest", manifestPath, "--dir", dir}, &out, &errOut); code != 1 {
		t.Fatalf("tampered verify code=%d", code)
	}

	out.Reset()
	errOut.Reset()
	if code := run([]string{"restore-plan", "--manifest", manifestPath}, &out, &errOut); code != 0 {
		t.Fatalf("plan code=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "metadata") || strings.Index(out.String(), "logengine") < strings.Index(out.String(), "metadata") {
		t.Fatalf("restore order = %s", out.String())
	}
}

func TestBackupCatalog(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"catalog", "--format", "json"}, &out, &errOut); code != 0 {
		t.Fatalf("catalog code=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "guardian-state") {
		t.Fatalf("catalog = %s", out.String())
	}
}

func TestBackupManifestRejectsEscape(t *testing.T) {
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	code := run([]string{"manifest", "--dir", dir, "--id", "bk", "--unit", "x=../etc"}, &out, &errOut)
	if code == 0 {
		t.Fatal("path escape should fail")
	}
}

func TestBackupWorkerOnce(t *testing.T) {
	dir := t.TempDir()
	outDir := filepath.Join(t.TempDir(), "manifests")
	if err := os.MkdirAll(filepath.Join(dir, "guardian"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "guardian", "state.json"), []byte("state"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	code := run([]string{
		"worker", "--dir", dir, "--out", outDir, "--once",
		"--id-prefix", "nightly", "--unit", "guardian-state=guardian", "--keep", "2",
	}, &out, &errOut)
	if code != 0 {
		t.Fatalf("worker code=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "verified") {
		t.Fatalf("worker out=%s", out.String())
	}
	entries, err := os.ReadDir(outDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries=%v err=%v", entries, err)
	}
	if !strings.HasSuffix(entries[0].Name(), ".json") {
		t.Fatalf("manifest name = %s", entries[0].Name())
	}
}

func TestBackupDrill(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "guardian"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "guardian", "state.json"), []byte("state"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(dir, "manifest.json")
	var out, errOut bytes.Buffer
	if code := run([]string{"manifest", "--dir", dir, "--id", "bk", "--out", manifestPath, "--unit", "guardian-state=guardian"}, &out, &errOut); code != 0 {
		t.Fatalf("manifest code=%d stderr=%s", code, errOut.String())
	}
	out.Reset()
	drillPath := filepath.Join(dir, "drill.json")
	if code := run([]string{"drill", "--manifest", manifestPath, "--dir", dir, "--secret", "s", "--out", drillPath}, &out, &errOut); code != 0 {
		t.Fatalf("drill code=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "passed=true") {
		t.Fatalf("out=%s", out.String())
	}
	data, err := os.ReadFile(drillPath)
	if err != nil || !strings.Contains(string(data), `"signature"`) {
		t.Fatalf("drill file=%s err=%v", data, err)
	}
}

func TestBackupVerifyChain(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(t.TempDir(), "manifests")
	if err := os.MkdirAll(filepath.Join(dir, "guardian"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "guardian", "state.json"), []byte("state"), 0o644); err != nil {
		t.Fatal(err)
	}
	var log, errOut bytes.Buffer
	for i := 0; i < 2; i++ {
		if code := run([]string{
			"worker", "--dir", dir, "--out", out, "--once", "--id-prefix", "n",
			"--unit", "guardian-state=guardian",
		}, &log, &errOut); code != 0 {
			t.Fatalf("worker code=%d stderr=%s", code, errOut.String())
		}
	}
	log.Reset()
	if code := run([]string{"verify-chain", "--dir", out}, &log, &errOut); code != 0 {
		t.Fatalf("verify-chain code=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(log.String(), "verified chain of 2") {
		t.Fatalf("out=%s", log.String())
	}
}

func TestBackupPQSealOpenAndSignedManifest(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "guardian"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "guardian", "state.json"), []byte("state-data"), 0o644); err != nil {
		t.Fatal(err)
	}

	kem, err := pqcrypto.GenerateKEMKeyPair("backup-kem")
	if err != nil {
		t.Fatal(err)
	}
	kemPub, err := kem.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	kemPrivPath := filepath.Join(dir, "kem.json")
	kemPubPath := filepath.Join(dir, "kem.pub.json")
	if err := pqcrypto.SaveKEMKeyFile(kemPrivPath, kem); err != nil {
		t.Fatal(err)
	}
	if err := pqcrypto.SaveKEMPublicKeyFile(kemPubPath, kemPub); err != nil {
		t.Fatal(err)
	}

	signer, err := pqcrypto.GenerateSigner("backup-sig")
	if err != nil {
		t.Fatal(err)
	}
	sigPub, err := signer.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	signerPath := filepath.Join(dir, "signer.json")
	verifierPath := filepath.Join(dir, "verifier.json")
	if err := pqcrypto.SaveSignerFile(signerPath, signer); err != nil {
		t.Fatal(err)
	}
	if err := pqcrypto.SaveVerifierFile(verifierPath, []*pqcrypto.HybridPublicKey{sigPub}); err != nil {
		t.Fatal(err)
	}

	manifestPath := filepath.Join(dir, "manifest.json")
	var out, errOut bytes.Buffer
	if code := run([]string{
		"manifest", "--dir", dir, "--id", "pq-1", "--encryption", "pq-mlkem",
		"--key-id", "backup-kem", "--pq-signing-key", signerPath,
		"--out", manifestPath, "--unit", "guardian-state=guardian",
	}, &out, &errOut); code != 0 {
		t.Fatalf("manifest code=%d stderr=%s", code, errOut.String())
	}

	out.Reset()
	errOut.Reset()
	if code := run([]string{
		"verify", "--manifest", manifestPath, "--dir", dir, "--pq-verify-keys", verifierPath,
	}, &out, &errOut); code != 0 {
		t.Fatalf("verify code=%d stderr=%s", code, errOut.String())
	}

	// pq-seal and pq-open round-trip
	inFile := filepath.Join(dir, "guardian", "state.json")
	sealedFile := filepath.Join(dir, "state.pq")
	openedFile := filepath.Join(dir, "state.opened")
	out.Reset()
	errOut.Reset()
	if code := run([]string{
		"pq-seal", "--pub", kemPubPath, "--in", inFile, "--out", sealedFile, "--aad", "guardian",
	}, &out, &errOut); code != 0 {
		t.Fatalf("pq-seal code=%d stderr=%s", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{
		"pq-open", "--key", kemPrivPath, "--in", sealedFile, "--out", openedFile, "--aad", "guardian",
	}, &out, &errOut); code != 0 {
		t.Fatalf("pq-open code=%d stderr=%s", code, errOut.String())
	}
	got, err := os.ReadFile(openedFile)
	if err != nil || string(got) != "state-data" {
		t.Fatalf("opened=%q err=%v", got, err)
	}
}
