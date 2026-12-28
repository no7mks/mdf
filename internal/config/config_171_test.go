package config

import (
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestParseRepoVerificationAndBuildExternalState(t *testing.T) {
	t.Parallel()
	valid := []byte(`trunk: v4
merge_mode: pr
verification:
  lint_cmd: "echo lint"
  build_cmd: "echo build"
  test_cmd: "echo test"
  coverage_cmd: "echo cov"
  coverage_min: 80
  external_state: true
modules:
  mod-a:
    path: mod-a
    lint_cmd: "echo la"
    build_cmd: "echo ba"
    external_state: true
`)
	cfg, err := ParseRepoConfigBytes(valid)
	if err != nil {
		t.Fatalf("ParseRepoConfigBytes valid failed: %v", err)
	}
	if cfg.Verification.IsEmpty() || !cfg.Verification.HasCommands() {
		t.Fatalf("unexpected Verification state: %+v", cfg.Verification)
	}
	if cfg.Verification.BuildCmd != "echo build" || cfg.Verification.CoverageMin != 80 || !cfg.Verification.ExternalState {
		t.Fatalf("unexpected Verification fields: %+v", cfg.Verification)
	}
	ma := cfg.Modules["mod-a"]
	if ma.BuildCmd != "echo ba" || !ma.ExternalState {
		t.Fatalf("unexpected mod-a fields: %+v", ma)
	}

	// #103 negative cases: invalid repo verification & user-scope rejection.
	badRepoCases := []string{
		"verification: not-a-map\n",
		"verification:\n  unknown_key: true\n",
		"verification:\n  harness: codex\n",
		"verification:\n  coverage_min: 101\n",
		"verification:\n  coverage_min: -1\n",
		"verification:\n  external_state: \"true\"\n",
		"modules:\n  a:\n    path: a\n    external_state: \"yes\"\n",
	}
	for _, raw := range badRepoCases {
		_, err := ParseRepoConfigBytes([]byte(raw))
		testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
	}

	_, err = ParseUserConfigBytes([]byte("verification:\n  test_cmd: echo x\n"))
	testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
}
