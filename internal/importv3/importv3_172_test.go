package importv3

import (
	"context"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestImportV3Issue172ReleaseCoveragePlaybooksAndDualMapping(t *testing.T) {
	t.Parallel()
	// 1) Report command mapping: JUnit XML + coverage.json / lcov.info / *.lcov / cobertura.xml.
	dual, diff, um := adaptV3ReportCommand("m.smoke", `python3 run.py --junit "$MDF_REPORT_DIR/junit.xml" --cov "${MDF_REPORT_DIR}/coverage.json"`)
	if dual != `python3 run.py --junit "$MDF_JUNIT_XML" --cov "$MDF_COVERAGE_OUT"` || diff == nil || diff.Status != "mapped" || um != "" {
		t.Fatalf("unexpected dual mapping: got=%q diff=%+v um=%q", dual, diff, um)
	}
	for _, covFile := range []string{"coverage.json", "lcov.info", "unit.lcov", "cobertura.xml"} {
		mapped, d, u := adaptV3ReportCommand("m.rel", "tool --out $MDF_REPORT_DIR/"+covFile)
		if mapped != "tool --out $MDF_COVERAGE_OUT" || d == nil || d.Status != "mapped" || u != "" {
			t.Fatalf("cov file %s: got=%q diff=%+v um=%q", covFile, mapped, d, u)
		}
	}
	// Ambiguous dual coverage files must remain unmapped.
	bad := `tool --a "$MDF_REPORT_DIR/coverage.json" --b "$MDF_REPORT_DIR/lcov.info"`
	got, d, u := adaptV3ReportCommand("m.rel", bad)
	if got != bad || d == nil || d.Status != "needs_adaptation" || u == "" {
		t.Fatalf("expected ambiguous dual coverage to need adaptation: got=%q diff=%+v um=%q", got, d, u)
	}

	// 2) Module-level release preservation, deduplication, all coverage targets, and playbook filtering (exclude named-only!).
	modulesYAML := `modules:
  mod-a:
    sourceset: ["mod-a/**"]
    smoke:
      command: "python3 run-a.py --junit $MDF_REPORT_DIR/junit.xml --cov $MDF_REPORT_DIR/coverage.json"
      coverage:
        targets:
          lines: 80
          branches: 70
          functions: 60
      extra_inputs:
        - "docs/vector.txt"
    release:
      command: "python3 run-a.py --junit $MDF_REPORT_DIR/junit.xml --cov $MDF_REPORT_DIR/coverage.json"
      coverage:
        targets:
          lines: 90
          branches: 80
      extra_inputs:
        - "docs/vector.txt"
        - "rel-only/release.txt"
      external_state: true
  mod-b:
    sourceset: ["mod-b/**"]
    smoke:
      command: "sh scripts/wrap.sh"
      coverage:
        targets:
          lines: 80
    release:
      command: "sh scripts/wrap-rel.sh"
      coverage:
        targets:
          branches: 75
`
	repo := buildTwoModuleV3VerifyRepo(t, modulesYAML)
	writeFile(t, repo, "tests/playbooks/README.md", "---\nsuites: [release]\n---\n\nCheck S01.\n")
	writeFile(t, repo, "tests/playbooks/release-smoke.md", "---\nsuites: [release]\n---\n\nCheck billing.\n")
	writeFile(t, repo, "tests/playbooks/perf-only.md", "---\nsuites: [perf]\n---\n\nPerf checklist.\n")
	writeFile(t, repo, "tests/playbooks/broken.md", "---\nsuites: [unterminated\n---\n\nBad.\n")
	writeFile(t, repo, "scripts/wrap-rel.sh", "#!/bin/sh\nexit 0\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "add playbooks and wrapper")

	wrapBefore := readFileStr(t, repo, "scripts/wrap-rel.sh")
	snap := testutil.SnapshotDir(t, repo)

	planRes, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
	if err != nil {
		t.Fatalf("plan failed: %v", err)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)

	foundSmokeCovDiff, foundRelCovDiff := false, false
	for _, d := range planRes.AdaptationDiffs {
		if d.SourceKey == "modules.mod-b.smoke.coverage.targets" && d.Status == "needs_adaptation" && strings.Contains(d.Diff, "$MDF_COVERAGE_OUT") {
			foundSmokeCovDiff = true
		}
		if d.SourceKey == "modules.mod-b.release.coverage.targets" && d.Status == "needs_adaptation" && strings.Contains(d.Original, "branches=75") {
			foundRelCovDiff = true
		}
	}
	if !foundSmokeCovDiff || !foundRelCovDiff {
		t.Fatalf("missing wrapper coverage adaptation diffs: %+v", planRes.AdaptationDiffs)
	}
	warns := strings.Join(planRes.Warnings, "\n")
	if !strings.Contains(warns, "tests/playbooks/broken.md") {
		t.Fatalf("expected warning for broken playbook, got %q", warns)
	}
	if readFileStr(t, repo, "scripts/wrap-rel.sh") != wrapBefore {
		t.Fatal("wrapper script must not be modified on disk")
	}

	// Apply roundtrip validates rendered YAML via ParseRepoConfigBytes.
	applyRes, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
	if err != nil || !applyRes.Applied {
		t.Fatalf("apply failed: res=%+v err=%v", applyRes, err)
	}
	cfg, err := config.LoadRepoConfig(repo)
	if err != nil {
		t.Fatalf("LoadRepoConfig failed: %v", err)
	}
	ma := cfg.Modules["mod-a"]
	// Smoke command maps both JUnit and coverage.json; all targets preserved (no bare coverage_min!).
	if ma.TestCmd != "python3 run-a.py --junit $MDF_JUNIT_XML --cov $MDF_COVERAGE_OUT" {
		t.Fatalf("unexpected mod-a.test_cmd: %q", ma.TestCmd)
	}
	if ma.CoverageMin != 0 || ma.CoverageTargets["lines"] != 80 || ma.CoverageTargets["branches"] != 70 || ma.CoverageTargets["functions"] != 60 {
		t.Fatalf("unexpected mod-a coverage targets: min=%v targets=%+v", ma.CoverageMin, ma.CoverageTargets)
	}
	// Release command equals daily command -> omitted so daily cache is shared automatically!
	if ma.Release == nil || ma.Release.TestCmd != "" {
		t.Fatalf("expected redundant mod-a.release.test_cmd omitted, got %+v", ma.Release)
	}
	if ma.Release.CoverageTargets["lines"] != 90 || ma.Release.CoverageTargets["branches"] != 80 {
		t.Fatalf("unexpected mod-a.release.coverage_targets: %+v", ma.Release.CoverageTargets)
	}
	// Daily extra_inputs deduplicated from release.extra_inputs; external_state stays isolated in release!
	if strings.Join(ma.Release.ExtraInputs, ",") != "rel-only/release.txt" || ma.ExternalState || !ma.Release.ExternalState {
		t.Fatalf("mod-a release isolation mismatch: dailyExt=%v rel=%+v", ma.ExternalState, ma.Release)
	}

	// mod-b wrapper keeps all thresholds without deleting them.
	mb := cfg.Modules["mod-b"]
	if mb.CoverageTargets["lines"] != 80 || mb.Release == nil || mb.Release.TestCmd != "sh scripts/wrap-rel.sh" || mb.Release.CoverageTargets["branches"] != 75 {
		t.Fatalf("mod-b release/targets not preserved: %+v", mb)
	}
	// Playbooks: ONLY suites containing "release" included (including README.md when it declares suites: [release]); perf-only excluded.
	if cfg.Verification.Release == nil || strings.Join(cfg.Verification.Release.Manual, ",") != "tests/playbooks/README.md,tests/playbooks/release-smoke.md" {
		t.Fatalf("unexpected verification.release.manual: %+v", cfg.Verification.Release)
	}
}

func TestImportV3Issue172RepoSmokeSameNameKeepsModuleRelease(t *testing.T) {
	t.Parallel()
	modulesYAML := `verification:
  smoke: "echo shared-cmd"
modules:
  mod-a:
    sourceset: ["mod-a/**"]
    release:
      command: "echo shared-cmd"
  mod-b:
    sourceset: ["mod-b/**"]
    smoke: "echo b-smoke"
`
	repo := buildTwoModuleV3VerifyRepo(t, modulesYAML)
	res, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
	if err != nil || !res.Applied {
		t.Fatalf("apply failed: res=%+v err=%v", res, err)
	}
	cfg, err := config.LoadRepoConfig(repo)
	if err != nil {
		t.Fatal(err)
	}
	// Module release command must NOT be omitted merely because it equals top-level verification.smoke.
	if cfg.Modules["mod-a"].Release == nil || cfg.Modules["mod-a"].Release.TestCmd != "echo shared-cmd" {
		t.Fatalf("expected mod-a.release.test_cmd preserved despite matching top-level smoke, got %+v", cfg.Modules["mod-a"].Release)
	}
}
