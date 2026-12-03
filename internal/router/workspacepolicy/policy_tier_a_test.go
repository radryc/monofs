package workspacepolicy

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTierA_Load(t *testing.T) {
	dir := t.TempDir()
	if _, err := Load("  "); err == nil {
		t.Fatal("empty path should fail")
	}
	if _, err := Load(filepath.Join(dir, "missing.yaml")); err == nil {
		t.Fatal("missing file should fail")
	}

	path := filepath.Join(dir, "policy.yaml")
	valid := "version: 1\ndefault: deny\nrules:\n  - name: allow all\n    effect: allow\n"
	if err := os.WriteFile(path, []byte(valid), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Default != EffectDeny || len(cfg.Rules) != 1 {
		t.Fatalf("Load = %+v", cfg)
	}

	badPath := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(badPath, []byte("version: ["), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(badPath); err == nil {
		t.Fatal("invalid YAML should fail")
	}
}

func TestTierA_ParseErrors(t *testing.T) {
	cases := map[string]string{
		"invalid yaml":       "version: [",
		"wrong version":      "version: 2\ndefault: deny\n",
		"bad default":        "version: 1\ndefault: maybe\n",
		"empty rule name":    "version: 1\ndefault: deny\nrules:\n  - effect: allow\n",
		"bad rule effect":    "version: 1\ndefault: deny\nrules:\n  - name: r\n    effect: maybe\n",
		"bad action":         "version: 1\ndefault: deny\nrules:\n  - name: r\n    effect: allow\n    match:\n      actions: [BOGUS]\n",
		"bad push mode":      "version: 1\ndefault: deny\nrules:\n  - name: r\n    effect: allow\n    match:\n      push_modes: [bogus]\n",
		"bad strategy":       "version: 1\ndefault: deny\nrules:\n  - name: r\n    effect: allow\n    match:\n      branch_strategies: [bogus]\n",
		"bad not action":     "version: 1\ndefault: deny\nrules:\n  - name: r\n    effect: allow\n    match_not:\n      actions: [BOGUS]\n",
		"bad not push mode":  "version: 1\ndefault: deny\nrules:\n  - name: r\n    effect: allow\n    match_not:\n      push_modes: [bogus]\n",
		"bad not strategy":   "version: 1\ndefault: deny\nrules:\n  - name: r\n    effect: allow\n    match_not:\n      branch_strategies: [bogus]\n",
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(data)); err == nil {
				t.Fatalf("expected error for %s", name)
			}
		})
	}

	// All valid action/mode/strategy values parse.
	valid := `version: 1
default: allow
rules:
  - name: r
    effect: deny
    match:
      actions: [REFRESH, PUBLISH, SOURCE_PUSH]
      push_modes: [squash, preserve]
      branch_strategies: [direct, workspace_branch, per_repo_branch]
    match_not:
      actions: [REFRESH]
      push_modes: [squash]
      branch_strategies: [direct]
`
	if _, err := Parse([]byte(valid)); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
}

func TestTierA_EvaluateNilInputs(t *testing.T) {
	res := Evaluate(nil, &EvaluationRequest{})
	if res.Effect != EffectDeny || res.ReasonCode != ReasonPolicyDenied {
		t.Fatalf("nil config = %+v", res)
	}
	res = Evaluate(&PolicyConfig{Version: 1, Default: EffectAllow}, nil)
	if res.Effect != EffectDeny || res.ReasonCode != ReasonPolicyDenied {
		t.Fatalf("nil request = %+v", res)
	}
}

func TestTierA_EvaluateReasonFallback(t *testing.T) {
	cfg := &PolicyConfig{
		Version: 1,
		Default: EffectAllow,
		Rules: []Rule{{
			Name:   "block protected-main",
			Match:  MatchSet{LogicalBranches: []string{"main"}},
			Effect: EffectDeny,
		}},
	}
	res := Evaluate(cfg, &EvaluationRequest{LogicalBranch: "main"})
	if res.ReasonCode != "BLOCK_PROTECTED_MAIN" {
		t.Fatalf("ReasonCode = %q", res.ReasonCode)
	}
	if res.RuleName != "block protected-main" {
		t.Fatalf("RuleName = %q", res.RuleName)
	}

	// Explicit reason wins.
	cfg.Rules[0].Reason = "CUSTOM_CODE"
	if got := Evaluate(cfg, &EvaluationRequest{LogicalBranch: "main"}); got.ReasonCode != "CUSTOM_CODE" {
		t.Fatalf("explicit reason = %q", got.ReasonCode)
	}
}

func TestTierA_MatchNotSkipsRule(t *testing.T) {
	cfg := &PolicyConfig{
		Version: 1,
		Default: EffectDeny,
		Rules: []Rule{
			{
				Name:     "allow pushes except admin",
				Match:    MatchSet{Actions: []string{ActionSourcePush}},
				MatchNot: MatchSet{PrincipalIDs: []string{"admin"}},
				Effect:   EffectAllow,
			},
		},
	}
	if res := Evaluate(cfg, &EvaluationRequest{Action: ActionSourcePush, PrincipalID: "admin"}); res.Effect != EffectDeny {
		t.Fatalf("match_not should skip rule, got %s", res.Effect)
	}
	if res := Evaluate(cfg, &EvaluationRequest{Action: ActionSourcePush, PrincipalID: "alice"}); res.Effect != EffectAllow {
		t.Fatalf("non-excluded principal should match, got %s", res.Effect)
	}
}

func TestTierA_MatchHelpers(t *testing.T) {
	// No patterns matches anything.
	if !matchStringGlob(nil, "x") {
		t.Fatal("empty patterns should match")
	}
	if !matchAnyStringGlob(nil, []string{"x"}) {
		t.Fatal("empty any-patterns should match")
	}
	if !matchStringExact(nil, "x") {
		t.Fatal("empty exact patterns should match")
	}
	// An invalid glob does not match.
	if matchStringGlob([]string{"["}, "x") {
		t.Fatal("invalid glob should not match")
	}
	if matchAnyStringGlob([]string{"["}, []string{"x"}) {
		t.Fatal("invalid any-glob should not match")
	}
	// Empty values with patterns do not match.
	if matchAnyStringGlob([]string{"repo-*"}, nil) {
		t.Fatal("patterns with no values should not match")
	}
	// Repository matching uses globs against every value.
	if !matchAnyStringGlob([]string{"repo-*"}, []string{"other", "repo-1"}) {
		t.Fatal("repo glob should match against any value")
	}
	if matchStringExact([]string{"a"}, "b") {
		t.Fatal("exact mismatch should not match")
	}
}
