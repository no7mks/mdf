package config

import (
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestParseRepoConfigIssue172ReleaseAndCoverageTargets(t *testing.T) {
	t.Parallel()
	valid := []byte(`trunk: v4
merge_mode: pr
verification:
  test_cmd: "echo daily"
  coverage_targets:
    lines: 80
    branches: 70
  release:
    test_cmd: "echo rel"
    coverage_cmd: "echo cov"
    coverage_min: 85
    coverage_targets:
      lines: 90
      branches: 80
      functions: 75
    extra_inputs:
      - "scripts/rel.sh"
    external_state: true
    manual:
      - "tests/playbooks/release-check.md"
modules:
  app:
    path: pkg/app
    test_cmd: "echo app"
    coverage_targets:
      lines: 80
    release:
      test_cmd: "echo app-rel"
      coverage_targets:
        lines: 90
      extra_inputs:
        - "fixtures/rel.json"
      external_state: true
      parallel: true
`)
	cfg, err := ParseRepoConfigBytes(valid)
	if err != nil {
		t.Fatalf("valid config failed: %v", err)
	}
	if cfg.Verification.CoverageTargets["lines"] != 80 || cfg.Verification.CoverageTargets["branches"] != 70 {
		t.Fatalf("unexpected verification.coverage_targets: %+v", cfg.Verification.CoverageTargets)
	}
	rr := cfg.Verification.Release
	if rr == nil || rr.TestCmd != "echo rel" || rr.CoverageCmd != "echo cov" || rr.CoverageMin != 85 ||
		rr.CoverageTargets["lines"] != 90 || rr.CoverageTargets["branches"] != 80 || rr.CoverageTargets["functions"] != 75 ||
		!rr.ExternalState || len(rr.ExtraInputs) != 1 || rr.ExtraInputs[0] != "scripts/rel.sh" ||
		len(rr.Manual) != 1 || rr.Manual[0] != "tests/playbooks/release-check.md" {
		t.Fatalf("unexpected verification.release: %+v", rr)
	}
	mr := cfg.Modules["app"].Release
	if mr == nil || mr.TestCmd != "echo app-rel" || mr.CoverageTargets["lines"] != 90 ||
		!mr.ExternalState || !mr.Parallel || len(mr.ExtraInputs) != 1 || mr.ExtraInputs[0] != "fixtures/rel.json" {
		t.Fatalf("unexpected modules.app.release: %+v", mr)
	}

	// #103 negative cases: invalid values, unknown keys, user-scope keys, path traversal.
	invalidCases := []struct {
		name string
		yaml string
	}{
		{"empty coverage_targets", "verification:\n  coverage_targets: {}\n"},
		{"coverage_target out of range", "verification:\n  coverage_targets:\n    lines: 101\n"},
		{"coverage_target negative", "verification:\n  coverage_targets:\n    lines: -1\n"},
		{"coverage_target NaN", "verification:\n  coverage_targets:\n    lines: NaN\n"},
		{"coverage_min Inf", "verification:\n  coverage_min: Inf\n"},
		{"release unknown key", "verification:\n  release:\n    bogus: true\n"},
		{"release user-scope key", "verification:\n  release:\n    model: x\n"},
		{"release manual escapes root", "verification:\n  release:\n    manual:\n      - ../outside.md\n"},
		{"module release unknown key", "modules:\n  a:\n    path: pkg/a\n    release:\n      bogus: 1\n"},
		{"module release user-scope key", "modules:\n  a:\n    path: pkg/a\n    release:\n      harness: codex\n"},
		{"module release extra_inputs escapes", "modules:\n  a:\n    path: pkg/a\n    release:\n      extra_inputs:\n        - /etc/passwd\n"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseRepoConfigBytes([]byte(tc.yaml))
			testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
		})
	}
	// User-Scope continues forbidding verification/release.
	_, err = ParseUserConfigBytes([]byte("verification:\n  release:\n    test_cmd: echo x\n"))
	testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
}
