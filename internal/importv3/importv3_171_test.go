package importv3

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

func buildTwoModuleV3VerifyRepo(t *testing.T, modulesYAML string) string {
	t.Helper()
	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "branch", "-M", "master")
	writeFile(t, repo, "mod-a/a.go", "package moda\n")
	writeFile(t, repo, "mod-b/b.go", "package modb\n")
	writeFile(t, repo, "docs/vector.txt", "ok\n")
	writeFile(t, repo, "docs/dir/sub/deep.txt", "ok\n")
	writeFile(t, repo, "docs/unrelated.md", "# unrelated\n")
	writeFile(t, repo, "rel-only/release.txt", "rel\n")
	writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"mod-a/a.go\"\n  - \"mod-b/b.go\"\n---\n\n# Overview\n")
	writeFile(t, repo, "scripts/wrap.sh", "#!/bin/sh\necho wrapped\n")
	writeFile(t, repo, ".mdf/manifest.yaml", `schema_version: 3
workflow:
  model: github-flow
  trunk: master
implementation_roots:
  - mod-a/**
  - mod-b/**
`)
	writeFile(t, repo, ".mdf/modules.yaml", modulesYAML)
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "init v3 two-module repo")
	return repo
}

func TestImportV3Issue171SplitBuildRepoOverrideInputsExternalAndReports(t *testing.T) {
	t.Parallel()
	modulesYAML := `verification:
  smoke:
    command: "python3 runner.py --junitxml=\"$MDF_REPORT_DIR/junit.xml\""
  quick:
    command: "echo repo-quick"
  release:
    command: "echo repo-release"
modules:
  mod-a:
    sourceset:
      - mod-a/**
    lint: "exit 0"
    build: "sh build-a.sh"
    build_artifacts:
      - dist/mod-a
    smoke:
      command: "sh scripts/wrap.sh"
      coverage:
        targets:
          lines: 80
          branches: 70
      tests:
        - "docs/**/*.txt"
      external_state: true
    quick:
      command: "echo quick-a"
  mod-b:
    sourceset:
      - mod-b/**
    build: "sh build-b.sh"
    smoke:
      command: "sh scripts/wrap.sh"
    release:
      command: "echo rel-b"
      tests:
        - "rel-only/release.txt"
      extra_inputs:
        - "rel-only/release.txt"
      external_state: true
`
	repo := buildTwoModuleV3VerifyRepo(t, modulesYAML)
	wrapBefore := readFileStr(t, repo, "scripts/wrap.sh")
	snap := testutil.SnapshotDir(t, repo)

	planRes, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
	if err != nil {
		t.Fatalf("plan failed: %v", err)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)

	// Verify adaptation_diffs discloses mapped XML, non-equivalent glob, quick, release, and build_artifacts.
	findDiff := func(srcKey, status string) (AdaptationDiff, bool) {
		for _, d := range planRes.AdaptationDiffs {
			if d.SourceKey == srcKey && (status == "" || d.Status == status) {
				return d, true
			}
		}
		return AdaptationDiff{}, false
	}
	xmlDiff, ok := findDiff("verification.smoke", "mapped")
	if !ok || !strings.Contains(xmlDiff.Replacement, "$MDF_JUNIT_XML") || strings.Contains(xmlDiff.Replacement, "MDF_REPORT_DIR") {
		t.Fatalf("expected mapped verification.smoke XML diff, got %+v", planRes.AdaptationDiffs)
	}
	globDiff, ok := findDiff("modules.mod-a.smoke.tests", "needs_adaptation")
	if !ok || !strings.Contains(globDiff.Replacement, "docs/vector.txt") || !strings.Contains(globDiff.Replacement, "docs/dir/sub/deep.txt") || strings.Contains(globDiff.Replacement, "docs/unrelated.md") {
		t.Fatalf("expected recursive glob diff expanding docs/vector.txt and docs/dir/sub/deep.txt, got %+v", globDiff)
	}
	for _, key := range []string{"verification.quick", "modules.mod-a.build_artifacts"} {
		if _, found := findDiff(key, "needs_adaptation"); !found {
			t.Errorf("missing adaptation_diff for %s in %+v", key, planRes.AdaptationDiffs)
		}
	}
	qDiff, _ := findDiff("verification.quick", "needs_adaptation")
	if qDiff.Original != "echo repo-quick" || !strings.Contains(qDiff.Replacement, "$MDF_JUNIT_XML") {
		t.Fatalf("unexpected verification.quick diff: %+v", qDiff)
	}

	// Apply unpinned and parse resulting .mdf/config.yaml.
	applyRes, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
	if err != nil || !applyRes.Applied {
		t.Fatalf("apply failed: res=%+v err=%v", applyRes, err)
	}
	cfg, err := config.LoadRepoConfig(repo)
	if err != nil {
		t.Fatalf("LoadRepoConfig failed: %v", err)
	}

	// Repo verification mapping holds mapped command once; not copied to modules.
	if cfg.Verification.TestCmd != `python3 runner.py --junitxml="$MDF_JUNIT_XML"` {
		t.Fatalf("unexpected verification.test_cmd = %q", cfg.Verification.TestCmd)
	}
	if cfg.Verification.Release == nil || cfg.Verification.Release.TestCmd != "echo repo-release" {
		t.Fatalf("expected top-level verification.release.test_cmd preserved, got %+v", cfg.Verification.Release)
	}
	ma, mb := cfg.Modules["mod-a"], cfg.Modules["mod-b"]
	if ma.LintCmd != "exit 0" || ma.BuildCmd != "sh build-a.sh" || ma.TestCmd != "" {
		t.Fatalf("mod-a commands not split/overridden properly: %+v", ma)
	}
	if ma.CoverageMin != 0 || len(ma.CoverageTargets) != 0 {
		t.Fatalf("overridden mod-a smoke.coverage must not leak into mod-a, got min=%v targets=%+v", ma.CoverageMin, ma.CoverageTargets)
	}
	if mb.Release == nil || mb.Release.TestCmd != "" || len(mb.Release.CoverageTargets) != 0 ||
		!mb.Release.ExternalState || strings.Join(mb.Release.ExtraInputs, ",") != "rel-only/release.txt" {
		t.Fatalf("expected mod-b release to keep extra_inputs & external_state while dropping overridden cmd/coverage, got %+v", mb.Release)
	}
	if mb.BuildCmd != "sh build-b.sh" || mb.TestCmd != "" {
		t.Fatalf("mod-b commands not preserved/overridden properly: %+v", mb)
	}
	if !ma.ExternalState || mb.ExternalState {
		t.Fatalf("external_state mismatch: mod-a=%v mod-b=%v (release.external_state must not leak)", ma.ExternalState, mb.ExternalState)
	}
	// mod-a extra_inputs must contain docs/vector.txt and docs/rel-only.txt? No, only docs/vector.txt!
	if strings.Join(ma.ExtraInputs, ",") != "docs/dir/sub/deep.txt,docs/vector.txt" {
		t.Fatalf("mod-a.extra_inputs = %v, want [docs/dir/sub/deep.txt docs/vector.txt]", ma.ExtraInputs)
	}
	if len(mb.ExtraInputs) != 0 {
		t.Fatalf("mod-b.extra_inputs = %v, want empty (release.* must not leak)", mb.ExtraInputs)
	}
	if readFileStr(t, repo, "scripts/wrap.sh") != wrapBefore {
		t.Fatal("scripts/wrap.sh must not be modified on disk")
	}
}

func TestImportV3Issue171WrapperAndComplexReportAdaptation(t *testing.T) {
	t.Parallel()
	// Wrapper command, directory target, multi-ref target, and ${MDF_REPORT_DIR}/smoke.xml mapping.
	mapped, diff, unmapped := adaptV3ReportCommand("m.smoke", "pytest --junitxml=${MDF_REPORT_DIR}/smoke.xml")
	if mapped != "pytest --junitxml=$MDF_JUNIT_XML" || diff == nil || diff.Status != "mapped" || unmapped != "" {
		t.Fatalf("unexpected braced xml mapping: mapped=%q diff=%+v unmapped=%q", mapped, diff, unmapped)
	}
	for _, complexCmd := range []string{
		"sh scripts/wrap.sh",
		`sh run.sh --report-dir "$MDF_REPORT_DIR"`,
		`sh run.sh --a "$MDF_REPORT_DIR/a.xml" --b "$MDF_REPORT_DIR/b.xml"`,
		`sh run.sh "$MDF_REPORT_DIR/sub/junit.xml"`,
	} {
		got, d, um := adaptV3ReportCommand("m.smoke", complexCmd)
		if got != complexCmd || d == nil || d.Status != "needs_adaptation" || !strings.Contains(um, "$MDF_JUNIT_XML") {
			t.Fatalf("complex cmd %q: got=%q diff=%+v unmapped=%q", complexCmd, got, d, um)
		}
	}
	// Native simple go test stays unflagged.
	if got, d, um := adaptV3ReportCommand("m.smoke", "go test ./..."); got != "go test ./..." || d != nil || um != "" {
		t.Fatalf("simple go test should not warn: got=%q diff=%+v um=%q", got, d, um)
	}
	// Verify wrapper script on disk stays untouched during migration plan.
	repo := buildTwoModuleV3VerifyRepo(t, `modules:
  mod-a:
    sourceset: ["mod-a/**"]
    smoke:
      command: "sh scripts/wrap.sh"
  mod-b:
    sourceset: ["mod-b/**"]
    smoke:
      command: "sh run.sh --report-dir \"$MDF_REPORT_DIR\""
`)
	snap := testutil.SnapshotDir(t, repo)
	res, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
	if err != nil {
		t.Fatalf("plan failed: %v", err)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)
	foundWrap, foundDir := false, false
	for _, d := range res.AdaptationDiffs {
		if d.SourceKey == "modules.mod-a.smoke.command" && d.Status == "needs_adaptation" && strings.Contains(d.Diff, "$MDF_JUNIT_XML") {
			foundWrap = true
		}
		if d.SourceKey == "modules.mod-b.smoke.command" && d.Status == "needs_adaptation" && strings.Contains(d.Diff, "$MDF_JUNIT_XML") {
			foundDir = true
		}
	}
	if !foundWrap || !foundDir {
		t.Fatalf("missing wrapper/dir report adaptation diffs: %+v", res.AdaptationDiffs)
	}
}

func TestImportV3Issue171InvalidVerificationSmokeMappingPairedRecovery(t *testing.T) {
	t.Parallel()
	// #103 paired negative: invalid verification.smoke mapping (missing command / unknown key / out-of-range lines)
	// fails with ERR_CONFIG_INVALID and zero mutation, then valid mapping recovers in the same repo.
	repo := buildTwoModuleV3VerifyRepo(t, `verification:
  smoke:
    parallel: true
modules:
  mod-a:
    sourceset: ["mod-a/**"]
    smoke: "echo a"
  mod-b:
    sourceset: ["mod-b/**"]
    smoke: "echo b"
`)
	snap := testutil.SnapshotDir(t, repo)
	_, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true})
	testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
	testutil.AssertRepoUnchanged(t, repo, snap)

	// Unknown key.
	writeFile(t, repo, ".mdf/modules.yaml", `verification:
  smoke:
    command: "echo ok"
    bogus: 1
modules:
  mod-a:
    sourceset: ["mod-a/**"]
    smoke: "echo a"
  mod-b:
    sourceset: ["mod-b/**"]
    smoke: "echo b"
`)
	snap2 := testutil.SnapshotDir(t, repo)
	_, err = Run(context.Background(), Options{RepoRoot: repo, Plan: true})
	testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
	testutil.AssertRepoUnchanged(t, repo, snap2)

	// Paired valid recovery in the same repo.
	writeFile(t, repo, ".mdf/modules.yaml", `verification:
  smoke:
    command: "echo repo-smoke"
    coverage:
      targets:
        lines: 75
modules:
  mod-a:
    sourceset: ["mod-a/**"]
    smoke: "echo a"
  mod-b:
    sourceset: ["mod-b/**"]
    smoke: "echo b"
`)
	res, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
	if err != nil || !res.Applied {
		t.Fatalf("paired recovery apply failed: res=%+v err=%v", res, err)
	}
	cfg, err := config.LoadRepoConfig(repo)
	if err != nil {
		t.Fatalf("LoadRepoConfig failed: %v", err)
	}
	if cfg.Verification.TestCmd != "echo repo-smoke" || cfg.Verification.CoverageMin != 0 || cfg.Verification.CoverageTargets["lines"] != 75 {
		t.Fatalf("unexpected recovered verification config: %+v", cfg.Verification)
	}
	// Quick check os.Stat just to verify config file exists.
	if _, err := os.Stat(filepath.Join(repo, ".mdf", "config.yaml")); err != nil {
		t.Fatal(err)
	}
}
