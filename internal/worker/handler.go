package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/radryc/monofs/internal/router/pipeline"
	"github.com/radryc/monofs/internal/worker/executor"
	"github.com/radryc/monofs/pkg/supplychain"
)

type BuilderHandler struct {
	mountPath string
	logger    *slog.Logger
}

func NewBuilderHandler(mountPath string, logger *slog.Logger) *BuilderHandler {
	return &BuilderHandler{mountPath: mountPath, logger: logger}
}

func (h *BuilderHandler) Execute(ctx context.Context, task *TaskData, logWriter io.Writer) (int, map[string]string, error) {
	outputs := make(map[string]string)
	for _, step := range task.Steps {
		code, stepOutputs, err := h.executeStep(ctx, task, step, logWriter)
		for k, v := range stepOutputs {
			outputs[k] = v
		}
		if err != nil {
			return code, outputs, err
		}
	}
	return 0, outputs, nil
}

func (h *BuilderHandler) executeStep(ctx context.Context, task *TaskData, step StepData, logWriter io.Writer) (int, map[string]string, error) {
	if step.Uses != "" {
		return h.executeBuiltin(ctx, task, step, logWriter)
	}
	if step.Run != "" {
		code, err := h.executeShell(ctx, step.Run, logWriter)
		return code, nil, err
	}
	return 0, nil, fmt.Errorf("step has no run or uses directive")
}

func (h *BuilderHandler) executeShell(ctx context.Context, cmdStr string, logWriter io.Writer) (int, error) {
	shell := []string{"/bin/sh", "-c"}
	if os.Getenv("SHELL") != "" {
		shell[0] = os.Getenv("SHELL")
	}

	cmd := exec.CommandContext(ctx, shell[0], append(shell[1:], cmdStr)...)
	cmd.Dir = h.mountPath
	cmd.Env = executor.FilteredHostEnv()
	cmd.Stdout = io.MultiWriter(logWriter, &stepLogBuffer{})
	cmd.Stderr = io.MultiWriter(logWriter, &stepLogBuffer{})

	h.logger.Debug("executing step", "cmd", cmdStr)

	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return exitErr.ExitCode(), fmt.Errorf("step failed with exit code %d: %s", exitErr.ExitCode(), cmdStr)
		}
		return -1, fmt.Errorf("step failed: %s: %w", cmdStr, err)
	}
	return 0, nil
}

func (h *BuilderHandler) executeBuiltin(ctx context.Context, task *TaskData, step StepData, logWriter io.Writer) (int, map[string]string, error) {
	name := strings.TrimPrefix(step.Uses, "monofs/")

	switch {
	case name == "affected@v1" || name == "affected":
		return h.builtinAffected(ctx, task, step, logWriter)
	case strings.HasPrefix(name, "checkout"):
		return h.builtinCheckout(ctx, step, logWriter)
	case name == "supplychain-evaluate@v1" || name == "supplychain-evaluate":
		return h.builtinSupplyChainEvaluate(ctx, step, logWriter)
	default:
		return -1, nil, fmt.Errorf("unknown builtin action: %s", step.Uses)
	}
}

// builtinAffected computes the transitive set of affected packages from
// the workspace packages file and the run's changed files, exposing the
// result as job outputs (packages, count, any) for downstream matrix
// jobs.
func (h *BuilderHandler) builtinAffected(ctx context.Context, task *TaskData, step StepData, logWriter io.Writer) (int, map[string]string, error) {
	packagesPath := step.With["packages"]
	if packagesPath == "" {
		packagesPath = filepath.Join(h.mountPath, "monofs-packages.yaml")
	} else if !filepath.IsAbs(packagesPath) {
		packagesPath = filepath.Join(h.mountPath, packagesPath)
	}

	data, err := os.ReadFile(packagesPath)
	if err != nil {
		fmt.Fprintf(logWriter, "::error::cannot read packages file: %v\n", err)
		return -1, nil, err
	}
	meta, err := pipeline.ParsePackageMeta(data)
	if err != nil {
		fmt.Fprintf(logWriter, "::error::cannot parse packages file: %v\n", err)
		return -1, nil, err
	}

	affected := pipeline.DetectAffectedPackages(meta, task.ChangedFiles)
	if len(affected) == 0 && len(task.Affected) > 0 {
		// Fall back to the run-level affected list computed at trigger
		// time when no per-file information reached the task.
		affected = task.Affected
	}

	outputs := map[string]string{
		"packages": strings.Join(affected, ","),
		"count":    strconv.Itoa(len(affected)),
	}
	if len(affected) > 0 {
		outputs["any"] = "true"
	} else {
		outputs["any"] = "false"
	}

	fmt.Fprintf(logWriter, "::group::Affected packages\n%s\n::endgroup::\n", outputs["packages"])
	return 0, outputs, nil
}

func (h *BuilderHandler) builtinCheckout(ctx context.Context, step StepData, logWriter io.Writer) (int, map[string]string, error) {
	fmt.Fprintf(logWriter, "::notice::source is at %s\n", h.mountPath)
	return 0, nil, nil
}

// builtinSupplyChainEvaluate applies the supply-chain policy to a scanner
// report. The scanners (gitleaks, Syft, Trivy, cosign) run as ordinary shell
// steps; this builtin owns the decision so it is identical in CI and in
// Guardian CHECK.
func (h *BuilderHandler) builtinSupplyChainEvaluate(ctx context.Context, step StepData, logWriter io.Writer) (int, map[string]string, error) {
	policy, err := h.readSupplyChainPolicy(step.With["policy"])
	if err != nil {
		fmt.Fprintf(logWriter, "::error::supply-chain policy: %v\n", err)
		return -1, nil, err
	}
	report, err := h.readSupplyChainReport(step.With["scan"])
	if err != nil {
		fmt.Fprintf(logWriter, "::error::supply-chain scan report: %v\n", err)
		return -1, nil, err
	}
	sbom, err := h.readSupplyChainSBOM(step.With["sbom"])
	if err != nil {
		fmt.Fprintf(logWriter, "::error::supply-chain sbom: %v\n", err)
		return -1, nil, err
	}
	secrets, err := h.readSupplyChainSecrets(step.With["secrets"])
	if err != nil {
		fmt.Fprintf(logWriter, "::error::supply-chain secrets report: %v\n", err)
		return -1, nil, err
	}
	artifacts := supplychain.Artifacts{
		SBOM:       sbom,
		Signature:  step.With["signature"] == "true",
		Provenance: step.With["provenance"] == "true",
		Secrets:    secrets,
	}
	now := time.Now().UTC()
	decision := supplychain.Evaluate(policy, report, artifacts, now)
	outputs := map[string]string{
		"supplychain.result":  string(decision.Result),
		"supplychain.blocked": strings.Join(decision.Blocked, ","),
		"supplychain.reasons": strings.Join(decision.Reasons, "; "),
		"supplychain.secrets": strconv.Itoa(secrets),
	}

	// Persist the durable attestation that Guardian CHECK reads. The pipeline
	// supplies the image identity (tenant/repo/digest) and optionally a
	// Guardian endpoint to POST it to.
	digest := strings.TrimSpace(step.With["digest"])
	if digest == "" && strings.TrimSpace(step.With["digestFile"]) != "" {
		if digestPath, resolveErr := h.resolveWorkspacePath(step.With["digestFile"]); resolveErr == nil {
			if raw, readErr := os.ReadFile(digestPath); readErr == nil {
				digest = strings.TrimSpace(string(raw))
			}
		}
	}
	tenant := strings.TrimSpace(step.With["tenant"])
	repo := strings.TrimSpace(step.With["repo"])
	if tenant == "" {
		tenant = "default"
	}
	if digest != "" && repo != "" {
		// The signer identity is usually static (keyless OIDC subject), but an
		// air-gapped KMS key URI is supplied at runtime per job. Allow the
		// step to name an environment variable that overrides the value.
		signatureIdentity := strings.TrimSpace(step.With["signatureIdentity"])
		if envName := strings.TrimSpace(step.With["signatureIdentityEnv"]); envName != "" {
			if value := strings.TrimSpace(os.Getenv(envName)); value != "" {
				signatureIdentity = value
			}
		}
		att := supplychain.Attestation{
			Version: 1, Tenant: tenant, Repo: repo, Digest: digest,
			Scan: report, Decision: decision, CreatedAt: now,
			Signature:  signatureIdentity,
			Provenance: strings.TrimSpace(step.With["provenanceIdentity"]),
		}
		if artifacts.SBOM {
			att.SBOM = &supplychain.SBOM{Digest: digest, Format: strings.TrimSpace(step.With["sbomFormat"])}
			if att.SBOM.Format == "" {
				att.SBOM.Format = "spdx-json"
			}
		}
		attData, attErr := json.MarshalIndent(att, "", "  ")
		if attErr == nil {
			attPath := strings.TrimSpace(step.With["attestation"])
			if attPath == "" {
				attPath = ".supplychain/attestation.json"
			}
			if full, resolveErr := h.resolveWorkspacePath(attPath); resolveErr == nil {
				if mkErr := os.MkdirAll(filepath.Dir(full), 0o755); mkErr == nil {
					if writeErr := os.WriteFile(full, attData, 0o644); writeErr == nil {
						outputs["supplychain.attestation"] = attPath
						fmt.Fprintf(logWriter, "::notice::supply-chain attestation written to %s\n", attPath)
					} else {
						fmt.Fprintf(logWriter, "::warning::supply-chain attestation write failed: %v\n", writeErr)
					}
				}
			}
		}
		if post := strings.TrimSpace(step.With["post"]); post != "" {
			if err := postSupplyChainAttestation(ctx, post, attData); err != nil {
				return 1, outputs, fmt.Errorf("post supply-chain attestation: %w", err)
			}
			fmt.Fprintf(logWriter, "::notice::supply-chain attestation posted to %s\n", post)
		}
	} else {
		fmt.Fprintf(logWriter, "::warning::supply-chain attestation skipped: set with.tenant, with.repo, and with.digest\n")
	}

	fmt.Fprintf(logWriter, "::notice::supply-chain decision: %s\n", decision.Result)
	if decision.BlockedPublish() {
		return 1, outputs, fmt.Errorf("supply-chain policy blocked publish: %s", strings.Join(decision.Reasons, "; "))
	}
	return 0, outputs, nil
}

func postSupplyChainAttestation(ctx context.Context, endpoint string, data []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token := strings.TrimSpace(os.Getenv("GUARDIAN_SUPPLYCHAIN_TOKEN")); token != "" {
		req.Header.Set("X-Guardian-Internal-Token", token)
	}
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

func (h *BuilderHandler) resolveWorkspacePath(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("path is required")
	}
	if filepath.IsAbs(raw) {
		return "", fmt.Errorf("absolute path %q is not allowed", raw)
	}
	clean := filepath.Clean(raw)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes the workspace", raw)
	}
	return filepath.Join(h.mountPath, clean), nil
}

func (h *BuilderHandler) readSupplyChainPolicy(raw string) (supplychain.Policy, error) {
	if strings.TrimSpace(raw) == "" {
		return supplychain.DefaultPolicy(), nil
	}
	path, err := h.resolveWorkspacePath(raw)
	if err != nil {
		return supplychain.Policy{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return supplychain.Policy{}, err
	}
	return supplychain.ParsePolicy(data)
}

// readSupplyChainSecrets accepts either a finding count or the path to a
// gitleaks JSON report (array or {"findings": [...]} wrapper).
func (h *BuilderHandler) readSupplyChainSecrets(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	if n, err := strconv.Atoi(raw); err == nil {
		if n < 0 {
			return 0, fmt.Errorf("secret finding count must not be negative")
		}
		return n, nil
	}
	path, err := h.resolveWorkspacePath(raw)
	if err != nil {
		return 0, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	var findings []json.RawMessage
	if err := json.Unmarshal(data, &findings); err == nil {
		return len(findings), nil
	}
	var wrapped struct {
		Findings []json.RawMessage `json:"findings"`
	}
	if err := json.Unmarshal(data, &wrapped); err != nil {
		return 0, fmt.Errorf("decode gitleaks report: %w", err)
	}
	return len(wrapped.Findings), nil
}

// readSupplyChainSBOM accepts a boolean or the path to a Syft SBOM. Any
// non-empty report counts as present; the builtin does not parse the format.
func (h *BuilderHandler) readSupplyChainSBOM(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	}
	path, err := h.resolveWorkspacePath(raw)
	if err != nil {
		return false, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return false, fmt.Errorf("sbom report is empty")
	}
	return true, nil
}

func (h *BuilderHandler) readSupplyChainReport(raw string) (*supplychain.ScanReport, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	path, err := h.resolveWorkspacePath(raw)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var report supplychain.ScanReport
	if err := json.Unmarshal(data, &report); err != nil {
		return nil, err
	}
	return &report, nil
}

type stepLogBuffer struct {
	buf bytes.Buffer
}

func (b *stepLogBuffer) Write(p []byte) (int, error) {
	b.buf.Write(p)
	return len(p), nil
}

func (b *stepLogBuffer) String() string {
	return b.buf.String()
}

type DockerHandler struct {
	logger *slog.Logger
}

func NewDockerHandler(logger *slog.Logger) *DockerHandler {
	return &DockerHandler{logger: logger}
}

func (h *DockerHandler) Execute(ctx context.Context, task *TaskData, logWriter io.Writer) (int, map[string]string, error) {
	for _, step := range task.Steps {
		if step.Run == "" {
			continue
		}
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", step.Run)
		cmd.Env = executor.FilteredHostEnv()
		cmd.Stdout = logWriter
		cmd.Stderr = logWriter

		h.logger.Debug("executing docker step", "cmd", step.Run)

		if err := cmd.Run(); err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok {
				return exitErr.ExitCode(), nil, fmt.Errorf("docker step failed: %s", step.Run)
			}
			return -1, nil, fmt.Errorf("docker step failed: %s: %w", step.Run, err)
		}
	}
	return 0, nil, nil
}

type DeployerHandler struct {
	mountPath string
	logger    *slog.Logger
}

func NewDeployerHandler(mountPath string, logger *slog.Logger) *DeployerHandler {
	return &DeployerHandler{mountPath: mountPath, logger: logger}
}

func (h *DeployerHandler) Execute(ctx context.Context, task *TaskData, logWriter io.Writer) (int, map[string]string, error) {
	for _, step := range task.Steps {
		if step.Run == "" {
			continue
		}
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", step.Run)
		cmd.Dir = h.mountPath
		cmd.Env = executor.FilteredHostEnv()
		cmd.Stdout = logWriter
		cmd.Stderr = logWriter

		h.logger.Debug("executing deploy step", "cmd", step.Run)

		if err := cmd.Run(); err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok {
				return exitErr.ExitCode(), nil, fmt.Errorf("deploy step failed: %s", step.Run)
			}
			return -1, nil, fmt.Errorf("deploy step failed: %s: %w", step.Run, err)
		}
	}
	return 0, nil, nil
}
