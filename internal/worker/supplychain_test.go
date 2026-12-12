package worker

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testWorker(t *testing.T, dir string) *BuilderHandler {
	t.Helper()
	return NewBuilderHandler(dir, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestSupplyChainEvaluateBlocksInEnforce(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte("version: 1\nmode: enforce\nvulnerabilities: {maxSeverity: high}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scan.json"), []byte(`{"vulnerabilities":[{"id":"CVE-1","severity":"critical","package":"p"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	task := &TaskData{Steps: []StepData{{
		Uses: "monofs/supplychain-evaluate@v1",
		With: map[string]string{"policy": "policy.yaml", "scan": "scan.json"},
	}}}

	code, outputs, err := testWorker(t, dir).Execute(context.Background(), task, io.Discard)
	if code != 1 || err == nil {
		t.Fatalf("code=%d err=%v outputs=%v", code, err, outputs)
	}
	if outputs["supplychain.result"] != "block" {
		t.Fatalf("outputs = %v", outputs)
	}
}

func TestSupplyChainEvaluateReportsWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte("version: 1\nmode: report\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "scan.json"), []byte(`{"vulnerabilities":[{"id":"CVE-1","severity":"critical"}]}`), 0o644)
	task := &TaskData{Steps: []StepData{{
		Uses: "monofs/supplychain-evaluate",
		With: map[string]string{"policy": "policy.yaml", "scan": "scan.json"},
	}}}

	code, outputs, err := testWorker(t, dir).Execute(context.Background(), task, io.Discard)
	if code != 0 || err != nil {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if outputs["supplychain.result"] != "pass" {
		t.Fatalf("outputs = %v", outputs)
	}
}

func TestSupplyChainEvaluateRejectsPathEscape(t *testing.T) {
	task := &TaskData{Steps: []StepData{{
		Uses: "monofs/supplychain-evaluate",
		With: map[string]string{"policy": "../etc/passwd"},
	}}}
	code, _, err := testWorker(t, t.TempDir()).Execute(context.Background(), task, io.Discard)
	if code == 0 || err == nil {
		t.Fatalf("expected a path-escape error, code=%d err=%v", code, err)
	}
}

func TestSupplyChainEvaluateReadsGitleaksReport(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte("version: 1\nmode: enforce\nsecrets:\n  blockOnFind: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	report := `[{"RuleID":"aws-key","File":"a.go","Secret":"x"},{"RuleID":"token","File":"b.go","Secret":"y"}]`
	if err := os.WriteFile(filepath.Join(dir, "secrets.json"), []byte(report), 0o644); err != nil {
		t.Fatal(err)
	}
	task := &TaskData{Steps: []StepData{{
		Uses: "monofs/supplychain-evaluate@v1",
		With: map[string]string{"policy": "policy.yaml", "secrets": "secrets.json"},
	}}}
	code, outputs, err := testWorker(t, dir).Execute(context.Background(), task, io.Discard)
	if code != 1 || err == nil {
		t.Fatalf("code=%d err=%v outputs=%v", code, err, outputs)
	}
	if outputs["supplychain.result"] != "block" || outputs["supplychain.secrets"] != "2" {
		t.Fatalf("outputs = %v", outputs)
	}
}

func TestSupplyChainEvaluateReadsSyftSBOM(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte("version: 1\nmode: report\nrequire:\n  sbom: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sbom.json"), []byte(`{"spdxVersion":"SPDX-2.3","packages":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	task := &TaskData{Steps: []StepData{{
		Uses: "monofs/supplychain-evaluate@v1",
		With: map[string]string{"policy": "policy.yaml", "sbom": "sbom.json"},
	}}}
	code, outputs, err := testWorker(t, dir).Execute(context.Background(), task, io.Discard)
	if code != 0 || err != nil {
		t.Fatalf("code=%d err=%v outputs=%v", code, err, outputs)
	}
	if outputs["supplychain.result"] != "pass" {
		t.Fatalf("outputs = %v", outputs)
	}
}

func TestSupplyChainEvaluateRejectsBadSecretsReport(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "secrets.json"), []byte("not-json"), 0o644)
	task := &TaskData{Steps: []StepData{{
		Uses: "monofs/supplychain-evaluate@v1",
		With: map[string]string{"secrets": "secrets.json"},
	}}}
	code, _, err := testWorker(t, dir).Execute(context.Background(), task, io.Discard)
	if code == 0 || err == nil {
		t.Fatalf("expected a decode error, code=%d err=%v", code, err)
	}
}

func TestSupplyChainEvaluateWritesAttestation(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte("version: 1\nmode: report\nrequire:\n  sbom: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scan.json"), []byte(`{"vulnerabilities":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sbom.json"), []byte(`{"spdxVersion":"SPDX-2.3"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "digest.txt"), []byte("sha256:abc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	task := &TaskData{Steps: []StepData{{
		Uses: "monofs/supplychain-evaluate@v1",
		With: map[string]string{
			"policy": "policy.yaml", "scan": "scan.json", "sbom": "sbom.json",
			"digestFile": "digest.txt", "tenant": "default", "repo": "acme/app",
			"attestation": ".supplychain/attestation.json",
		},
	}}}
	code, outputs, err := testWorker(t, dir).Execute(context.Background(), task, io.Discard)
	if code != 0 || err != nil {
		t.Fatalf("code=%d err=%v outputs=%v", code, err, outputs)
	}
	if outputs["supplychain.attestation"] != ".supplychain/attestation.json" {
		t.Fatalf("outputs = %v", outputs)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".supplychain", "attestation.json"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, `"digest": "sha256:abc"`) || !strings.Contains(text, `"repo": "acme/app"`) {
		t.Fatalf("attestation = %s", text)
	}
}

func TestSupplyChainEvaluatePostsAttestation(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "digest.txt"), []byte("sha256:abc"), 0o644)
	var gotToken string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get("X-Guardian-Internal-Token")
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	t.Setenv("GUARDIAN_SUPPLYCHAIN_TOKEN", "internal")
	task := &TaskData{Steps: []StepData{{
		Uses: "monofs/supplychain-evaluate@v1",
		With: map[string]string{
			"digestFile": "digest.txt", "tenant": "default", "repo": "acme/app",
			"post": server.URL,
		},
	}}}
	code, _, err := testWorker(t, dir).Execute(context.Background(), task, io.Discard)
	if code != 0 || err != nil {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if gotToken != "internal" {
		t.Fatalf("token = %q", gotToken)
	}
}
