package verify

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestIssue172ExactCoverageAndNoStatementsSubstitute(t *testing.T) {
	t.Parallel()
	// 1) coverage.json exact rational comparison: 8499/10000 fails 85%, 8500/10000 passes 85%.
	badJSON := ParseCoverage([]byte(`{"metrics":{"lines":{"covered":8499,"total":10000}}}`))
	if !badJSON.HasCoverage || badJSON.Format != "coverage_json" {
		t.Fatalf("expected valid coverage_json: %+v", badJSON)
	}
	if _, reason, issues := evaluateCoverageTargets(true, badJSON, 0, map[string]float64{"lines": 85}); reason != "coverage_below_threshold" || len(issues) != 1 || issues[0].Metric != "lines" {
		t.Fatalf("8499/10000 should fail 85%%: reason=%q issues=%+v", reason, issues)
	}
	okJSON := ParseCoverage([]byte(`{"metrics":{"lines":{"covered":8500,"total":10000},"branches":{"covered":80,"total":100},"functions":{"covered":70,"total":100}}}`))
	if _, reason, _ := evaluateCoverageTargets(true, okJSON, 0, map[string]float64{"lines": 85, "branches": 80, "functions": 70}); reason != "" {
		t.Fatalf("8500/10000 should pass 85%%: reason=%q", reason)
	}
	// Invalid coverage.json (covered > total / missing total / unknown field) rejected.
	for _, raw := range []string{
		`{"metrics":{"lines":{"covered":101,"total":100}}}`,
		`{"metrics":{"lines":{"covered":50}}}`,
		`{"metrics":{}}`,
		`{"metrics":{"lines":{"covered":50,"total":100}},"extra":1}`,
	} {
		if r := ParseCoverage([]byte(raw)); r.HasCoverage {
			t.Errorf("invalid coverage.json %s must be rejected, got %+v", raw, r)
		}
	}

	// 2) Go coverprofile & stdout ONLY populate statements — NEVER substitute for lines/branches/functions!
	goProf := ParseCoverage([]byte("mode: set\npkg/a/a.go:1.1,10.2 10 1\n"))
	if !goProf.HasCoverage || goProf.Metrics["statements"] != 100 {
		t.Fatalf("unexpected go coverprofile parse: %+v", goProf)
	}
	if _, ok := goProf.Metrics["lines"]; ok {
		t.Fatalf("go_coverprofile must never populate lines: %+v", goProf)
	}
	_, reason, issues := evaluateCoverageTargets(true, goProf, 0, map[string]float64{"lines": 80, "branches": 70})
	if reason != "coverage_metric_missing" || len(issues) != 2 || !strings.Contains(issues[0].FixHint, "statements") {
		t.Fatalf("go_coverprofile must reject lines/branches: reason=%q issues=%+v", reason, issues)
	}
	goOut := ParseCoverage([]byte("total: (statements) 95.0%\n"))
	if _, reason, _ := evaluateCoverageTargets(true, goOut, 0, map[string]float64{"lines": 80}); reason != "coverage_metric_missing" {
		t.Fatalf("go_cover_output must reject lines: reason=%q", reason)
	}

	// 3) LCOV branches & functions + Cobertura branches.
	lcov := ParseCoverage([]byte("SF:a.js\nLF:100\nLH:85\nBRF:100\nBRH:75\nFNF:100\nFNH:68\nend_of_record\n"))
	if lcov.Metrics["lines"] != 85 || lcov.Metrics["branches"] != 75 || lcov.Metrics["functions"] != 68 {
		t.Fatalf("unexpected lcov metrics: %+v", lcov)
	}
	if _, reason, issues := evaluateCoverageTargets(true, lcov, 0, map[string]float64{"branches": 80, "functions": 70}); reason != "coverage_below_threshold" || len(issues) != 2 {
		t.Fatalf("expected branches/functions unmet: reason=%q issues=%+v", reason, issues)
	}
	lcovOK := ParseCoverage([]byte("SF:a.js\nLF:100\nLH:85\nBRF:100\nBRH:82\nFNF:100\nFNH:72\nend_of_record\n"))
	if _, reason, _ := evaluateCoverageTargets(true, lcovOK, 0, map[string]float64{"branches": 80, "functions": 70}); reason != "" {
		t.Fatalf("expected lcov pass: reason=%q", reason)
	}
	cob := ParseCoverage([]byte(`<coverage lines-valid="100" lines-covered="90" branches-valid="50" branches-covered="40"/>`))
	if cob.Metrics["lines"] != 90 || cob.Metrics["branches"] != 80 {
		t.Fatalf("unexpected cobertura metrics: %+v", cob)
	}
}

func runGitIn172(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestIssue172SharedRunner85Vs80And90AndCacheReuse(t *testing.T) {
	t.Parallel()
	dir := testutil.InitTempGitRepo(t)
	cfgYAML := `trunk: v4
merge_mode: pr
modules:
  a:
    path: pkg/a
    test_cmd: "run-single --cov $MDF_COVERAGE_OUT"
    coverage_targets:
      lines: 80
    release:
      coverage_targets:
        lines: 90
`
	writeFileRel(t, dir, ".mdf/config.yaml", cfgYAML)
	writeFileRel(t, dir, "pkg/a/a.go", "package a\nfunc V() int { return 0 }\n")
	runGitIn172(t, dir, "branch", "-M", "v4")
	runGitIn172(t, dir, "add", ".")
	runGitIn172(t, dir, "commit", "-m", "base")

	runGitIn172(t, dir, "checkout", "-b", "release/v1.1.0")
	writeFileRel(t, dir, "pkg/a/a.go", "package a\nfunc V() int { return 1 }\n")
	runGitIn172(t, dir, "add", ".")
	runGitIn172(t, dir, "commit", "-m", "R1")

	repo, err := gitprobe.DiscoverRepo(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadRepoConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	eff := config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}
	probe, err := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})
	if err != nil {
		t.Fatal(err)
	}

	calls := 0
	covLines := 85
	runner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
		calls++
		covPath, ok := envLookup(spec.Env, "MDF_COVERAGE_OUT")
		if !ok || covPath == "" {
			return CommandResult{ExitCode: 9}, fmt.Errorf("missing MDF_COVERAGE_OUT")
		}
		payload := fmt.Sprintf(`{"metrics":{"lines":{"covered":%d,"total":100}}}`, covLines)
		if err := os.WriteFile(covPath, []byte(payload), 0o600); err != nil {
			return CommandResult{ExitCode: 9}, err
		}
		return CommandResult{ExitCode: 0}, nil
	}}

	// Daily smoke (80% target) runs ONCE and passes with 85%.
	rep1, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Runner: runner})
	if err != nil || !rep1.OK || calls != 1 {
		t.Fatalf("daily verify 85%% vs 80%% failed: ok=%v calls=%d err=%v", rep1.OK, calls, err)
	}
	if !rep1.Modules[0].CacheGranted {
		t.Fatalf("expected daily cache granted, got %+v", rep1.Modules[0])
	}

	// Release (90% target) rejects 85% and writes failure ONLY to ReleaseModules (daily green stays intact!).
	rep2, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true, Runner: runner})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if rep2.Modules[0].Reason != "coverage_below_threshold" || len(rep2.Modules[0].UnmetCoverage) != 1 {
		t.Fatalf("expected coverage_below_threshold 85 < 90, got %+v", rep2.Modules[0])
	}
	ccDaily, err := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateWorktree})
	if err != nil || !ccDaily.AllCached {
		t.Fatalf("daily cache must remain green after release threshold failure: %+v err=%v", ccDaily, err)
	}

	// New candidate R2 emits 92/100: daily runs ONCE, then verify --release REUSES daily cache (zero extra calls!).
	calls = 0
	covLines = 92
	writeFileRel(t, dir, "pkg/a/a.go", "package a\nfunc V() int { return 2 }\n")
	runGitIn172(t, dir, "add", ".")
	runGitIn172(t, dir, "commit", "-m", "R2")
	probe2, err := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe2, Runner: runner}); err != nil || calls != 1 {
		t.Fatalf("daily R2 verify failed: calls=%d err=%v", calls, err)
	}
	repRel, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe2, Release: true, Runner: runner})
	if err != nil || !repRel.OK || calls != 1 {
		t.Fatalf("release R2 should reuse daily cache with 0 extra calls: ok=%v calls=%d err=%v", repRel.OK, calls, err)
	}

	// Missing coverage_cmd and no MDF_COVERAGE_OUT in test_cmd -> coverage_cmd_missing with fix hint.
	cfgNoCov := cfg
	cfgNoCov.Modules = map[string]config.ModuleConfig{
		"a": {Path: "pkg/a", TestCmd: "echo only-test", CoverageTargets: map[string]float64{"lines": 80}},
	}
	repMiss, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfgNoCov, TargetRef: "v4"},
		Probe: probe2, NoCache: true,
		Runner: &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
			return CommandResult{ExitCode: 0, Stdout: []byte("total: (statements) 100.0%\n")}, nil
		}},
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if repMiss.Modules[0].Reason != "coverage_cmd_missing" || len(repMiss.Modules[0].UnmetCoverage) == 0 {
		t.Fatalf("expected coverage_cmd_missing with issues, got %+v", repMiss.Modules[0])
	}
}

func TestIssue172RepoReleaseOverrideOnceAndCrossTierIsolation(t *testing.T) {
	t.Parallel()
	repo := makeFakeRepo(t)
	writeFileRel(t, repo.Root, "mod-a/a.go", "package a\n")
	writeFileRel(t, repo.Root, "mod-b/b.go", "package b\n")
	writeFileRel(t, repo.Root, "rel-only/input.txt", "v1\n")
	cfg := config.RepoConfig{
		Present: true, Trunk: "v4", MergeMode: "pr",
		Verification: config.RepoVerification{
			Release: &config.ReleaseVerification{
				TestCmd:     "echo repo-release",
				ExtraInputs: []string{"rel-only/input.txt"},
			},
		},
		Modules: map[string]config.ModuleConfig{
			"mod-a": {Path: "mod-a", TestCmd: "echo daily-a"},
			"mod-b": {Path: "mod-b", TestCmd: "echo daily-b"},
		},
	}
	// Pure archive diff between B and H, with modules present -> --release must NOT empty-skip!
	bTree := map[string]gitprobe.TreeEntry{
		"mod-a/a.go":         {Mode: "100644", OID: "a1"},
		"mod-b/b.go":         {Mode: "100644", OID: "b1"},
		"rel-only/input.txt": {Mode: "100644", OID: "r1"},
	}
	hTree := map[string]gitprobe.TreeEntry{
		"mod-a/a.go":         {Mode: "100644", OID: "a1"},
		"mod-b/b.go":         {Mode: "100644", OID: "b1"},
		"rel-only/input.txt": {Mode: "100644", OID: "r1"},
		"CHANGELOG.md":       {Mode: "100644", OID: "cl1"},
	}
	probe := makeProbe(repo, "release/v1.1.0", bTree, hTree, hTree, nil)
	relCalls := 0
	runner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
		if spec.ShellCmd == "echo repo-release" {
			relCalls++
		}
		return CommandResult{ExitCode: 0}, nil
	}}
	eff := config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}

	rep, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true, Runner: runner})
	if err != nil || !rep.OK || rep.EmptyScope || relCalls != 1 {
		t.Fatalf("expected repo release override to run exactly once on archive-only diff: ok=%v empty=%v calls=%d err=%v", rep.OK, rep.EmptyScope, relCalls, err)
	}
	for _, m := range rep.Modules {
		if m.Status != "covered" || m.Reason != "covered_by:repo_verification" {
			t.Fatalf("expected %s covered_by:repo_verification, got %+v", m.Name, m)
		}
	}

	// Changing rel-only/input.txt invalidates release cache (no false reuse).
	hTree2 := map[string]gitprobe.TreeEntry{
		"mod-a/a.go":         {Mode: "100644", OID: "a1"},
		"mod-b/b.go":         {Mode: "100644", OID: "b1"},
		"rel-only/input.txt": {Mode: "100644", OID: "r2"},
		"CHANGELOG.md":       {Mode: "100644", OID: "cl1"},
	}
	probe2 := makeProbe(repo, "release/v1.1.0", bTree, hTree2, hTree2, nil)
	cc, err := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe2, Release: true})
	if err != nil || cc.AllCached {
		t.Fatalf("expected rel-only/input.txt change to miss release cache: %+v err=%v", cc, err)
	}
}

func TestIssue172ManualConfirmationAndInvalidOptions(t *testing.T) {
	t.Parallel()
	dir := testutil.InitTempGitRepo(t)
	cfgYAML := `trunk: v4
merge_mode: pr
verification:
  release:
    manual:
      - tests/playbooks/rel.md
modules:
  a:
    path: pkg/a
    test_cmd: "echo ok"
`
	writeFileRel(t, dir, ".mdf/config.yaml", cfgYAML)
	writeFileRel(t, dir, "pkg/a/a.go", "package a\n")
	writeFileRel(t, dir, "tests/playbooks/rel.md", "---\nsuites: [release]\n---\n\nManual check.\n")
	runGitIn172(t, dir, "branch", "-M", "v4")
	runGitIn172(t, dir, "add", ".")
	runGitIn172(t, dir, "commit", "-m", "base")
	runGitIn172(t, dir, "checkout", "-b", "release/v1.1.0")
	oid1 := runGitIn172(t, dir, "rev-parse", "HEAD")

	repo, err := gitprobe.DiscoverRepo(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadRepoConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	eff := config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}
	probe, err := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})
	if err != nil {
		t.Fatal(err)
	}

	// Invalid option combinations (#103).
	badOpts := []Options{
		{Repo: repo, EffectiveConfig: eff, Probe: probe, ConfirmManual: true},                                         // missing --release
		{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true, ConfirmManual: true, PlanOnly: true},          // --plan
		{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true, ConfirmManual: true, Modules: []string{"a"}},  // --module
		{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true, RerunFailed: true},                            // --rerun-failed
		{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true, ConfirmManual: true, Candidate: CandidateWorktree},
	}
	for _, o := range badOpts {
		_, err := Run(context.Background(), o)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}
	// Dirty worktree rejected before signing.
	writeFileRel(t, dir, "pkg/a/a.go", "package a\n// dirty\n")
	dirtyProbe, err := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: dirtyProbe, Release: true, ConfirmManual: true})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	writeFileRel(t, dir, "pkg/a/a.go", "package a\n")

	// Run auto release verify (1 call); manual stays unconfirmed but auto verify passes (CI-friendly).
	calls := 0
	runner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
		calls++
		return CommandResult{ExitCode: 0}, nil
	}}
	rep, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true, Runner: runner})
	if err != nil || !rep.OK || calls != 1 || rep.ReleaseManual == nil || rep.ReleaseManual.Confirmed {
		t.Fatalf("unexpected auto release report: rep=%+v calls=%d err=%v", rep, calls, err)
	}

	// Confirm manual reuses auto cache (calls stays 1!) and persists confirmation for oid1.
	repC, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true, ConfirmManual: true, Runner: runner})
	if err != nil || !repC.OK || calls != 1 || repC.ReleaseManual == nil || !repC.ReleaseManual.Confirmed {
		t.Fatalf("confirm-manual should reuse auto cache: rep=%+v calls=%d err=%v", repC, calls, err)
	}

	// New commit R2 invalidates confirmation!
	writeFileRel(t, dir, "changes/1.1.0/note.md", "note\n")
	runGitIn172(t, dir, "add", ".")
	runGitIn172(t, dir, "commit", "-m", "R2")
	oid2 := runGitIn172(t, dir, "rev-parse", "HEAD")
	probe2, err := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})
	if err != nil {
		t.Fatal(err)
	}
	ok2, _, err := CheckReleaseManual(repo.CommonDir, deriveVerifySlug(probe2), oid2, []string{"tests/playbooks/rel.md"}, probe2.H)
	if err != nil || ok2 {
		t.Fatalf("new candidate oid2 must invalidate manual confirmation: ok=%v err=%v", ok2, err)
	}
	// Same oid1 but mutated playbook blob also invalidates confirmation!
	hTreeMod := map[string]gitprobe.TreeEntry{
		"pkg/a/a.go":             {Mode: "100644", OID: "a1"},
		"tests/playbooks/rel.md": {Mode: "100644", OID: "p2"},
	}
	probeMod := makeProbe(repo, "release/v1.1.0", hTreeMod, hTreeMod, hTreeMod, nil)
	okMod, _, err := CheckReleaseManual(repo.CommonDir, deriveVerifySlug(probe2), oid1, []string{"tests/playbooks/rel.md"}, probeMod.H)
	if err != nil || okMod {
		t.Fatalf("modified playbook blob must invalidate manual confirmation: ok=%v err=%v", okMod, err)
	}
	// Worktree-only playbook edit: verify --release --plan reports Confirmed=false!
	writeFileRel(t, dir, "tests/playbooks/rel.md", "---\nsuites: [release]\n---\n\nEdited in W.\n")
	wModProbe, err := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})
	if err != nil {
		t.Fatal(err)
	}
	planW, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: wModProbe, Release: true, PlanOnly: true})
	if err != nil || planW.ReleaseManual == nil || planW.ReleaseManual.Confirmed {
		t.Fatalf("expected --plan on dirty playbook W to report confirmed=false, got %+v err=%v", planW.ReleaseManual, err)
	}
}

func TestIssue172Review1Regressions(t *testing.T) {
	t.Parallel()

	// 1) Repo-level daily smoke MUST NOT shadow module release.command; un-overridden lint/build kept.
	t.Run("repo_smoke_does_not_shadow_module_release", func(t *testing.T) {
		dir := testutil.InitTempGitRepo(t)
		runGitIn172(t, dir, "rm", "-f", "README.md")
		cfgYAML := `trunk: v4
merge_mode: pr
verification:
  lint_cmd: "echo repo-lint"
  test_cmd: "echo top-smoke"
modules:
  a:
    path: pkg/a
    release:
      test_cmd: "echo mod-a-rel"
  b:
    path: pkg/b
`
		writeFileRel(t, dir, ".mdf/config.yaml", cfgYAML)
		writeFileRel(t, dir, "pkg/a/a.go", "package a\n")
		writeFileRel(t, dir, "pkg/b/b.go", "package b\n")
		runGitIn172(t, dir, "branch", "-M", "v4")
		runGitIn172(t, dir, "add", ".")
		runGitIn172(t, dir, "commit", "-m", "base")
		repo, err := gitprobe.DiscoverRepo(dir)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := config.LoadRepoConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		probe, err := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})
		if err != nil {
			t.Fatal(err)
		}
		var cmds []string
		runner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
			cmds = append(cmds, spec.ShellCmd)
			if spec.ShellCmd == "echo mod-a-rel" {
				return CommandResult{ExitCode: 23}, nil
			}
			return CommandResult{ExitCode: 0}, nil
		}}
		rep, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe, Release: true, Runner: runner})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if !strings.Contains(strings.Join(cmds, ","), "echo repo-lint") || !strings.Contains(strings.Join(cmds, ","), "echo mod-a-rel") {
			t.Fatalf("expected repo-lint and mod-a-rel to run, got cmds=%v rep=%+v", cmds, rep)
		}
		// Unconfigured --if-declared stays on incremental path (release_mode=false).
		cfgNoRel := cfg
		cfgNoRel.Modules = map[string]config.ModuleConfig{"a": {Path: "pkg/a"}, "b": {Path: "pkg/b"}}
		repIf, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfgNoRel, TargetRef: "v4"}, Probe: probe, Release: true, IfDeclared: true, Runner: runner})
		if err != nil || !repIf.EmptyScope || repIf.ReleaseMode {
			t.Fatalf("expected --if-declared without release config to stay incremental/empty, got %+v err=%v", repIf, err)
		}
	})

	// 2) Same-input newer failure kills old green across tiers; newer 85% overwrites old 95%; fallback slug failure wins.
	t.Run("same_input_newer_failure_and_downgrade_invalidate_old_green", func(t *testing.T) {
		dir := testutil.InitTempGitRepo(t)
		runGitIn172(t, dir, "rm", "-f", "README.md")
		cfgYAML := `trunk: v4
merge_mode: pr
modules:
  a:
    path: pkg/a
    test_cmd: "run-single $MDF_COVERAGE_OUT"
    coverage_targets:
      lines: 80
    release:
      coverage_targets:
        lines: 90
`
		writeFileRel(t, dir, ".mdf/config.yaml", cfgYAML)
		writeFileRel(t, dir, "pkg/a/a.go", "package a\n")
		runGitIn172(t, dir, "branch", "-M", "v4")
		runGitIn172(t, dir, "add", ".")
		runGitIn172(t, dir, "commit", "-m", "base")
		repo, _ := gitprobe.DiscoverRepo(dir)
		cfg, _ := config.LoadRepoConfig(dir)
		eff := config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}
		probe, _ := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})

		covVal := 95
		exitCode := 0
		runner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
			if exitCode != 0 {
				return CommandResult{ExitCode: exitCode}, nil
			}
			if p, ok := envLookup(spec.Env, "MDF_COVERAGE_OUT"); ok {
				_ = os.WriteFile(p, []byte(fmt.Sprintf(`{"metrics":{"lines":{"covered":%d,"total":100}}}`, covVal)), 0o600)
			}
			return CommandResult{ExitCode: 0}, nil
		}}

		// Release passes with 95%.
		if rep, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true, Runner: runner}); err != nil || !rep.OK {
			t.Fatalf("initial 95%% release failed: %+v err=%v", rep, err)
		}
		// Rerun drops to 85% (below 90%, still >= 80%): old 95% must be overwritten!
		covVal = 85
		if _, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true, NoCache: true, Runner: runner}); err == nil {
			t.Fatal("expected 85% < 90% release failure")
		}
		if ccRel, _ := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true}); ccRel.AllCached {
			t.Fatalf("stale 95%% must not survive 85%% rerun: %+v", ccRel)
		}
		if ccDaily, _ := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe}); !ccDaily.AllCached {
			t.Fatalf("85%% measurement should still satisfy 80%% daily: %+v", ccDaily)
		}
		// Rerun back to 95% clears stale UnmetCoverage!
		covVal = 95
		repPass, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true, Runner: runner})
		if err != nil || !repPass.OK || len(repPass.Modules[0].UnmetCoverage) != 0 {
			t.Fatalf("rerun pass must clear stale UnmetCoverage: %+v err=%v", repPass.Modules[0], err)
		}
		// Full daily command failure on same input kills release green!
		exitCode = 7
		if _, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Full: true, NoCache: true, Runner: runner}); err == nil {
			t.Fatal("expected full daily failure")
		}
		if ccRel, _ := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true}); ccRel.AllCached {
			t.Fatalf("release green must be invalidated by same-input daily failure: %+v", ccRel)
		}
		// Fallback slug failure overrides primary green for exact same commit M!
		exitCode = 0
		covVal = 95
		if _, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true, Runner: runner}); err != nil {
			t.Fatalf("restore green failed: %v", err)
		}
		patchProbe := probe
		patchProbe.Branch = "fix/patch"
		exitCode = 9
		if _, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: patchProbe, Release: true, NoCache: true, Runner: runner}); err == nil {
			t.Fatal("expected patch failure")
		}
		if ccSup, _ := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true, FallbackSlugs: []string{deriveVerifySlug(patchProbe)}}); ccSup.AllCached {
			t.Fatalf("fallback patch failure must not be masked by primary green: %+v", ccSup)
		}
	})

	// 3) Coverage: top-level release target without repo command applies to modules; 0 threshold requires metric; release lower than smoke is allowed.
	t.Run("coverage_targets_top_level_zero_and_lower_release", func(t *testing.T) {
		dir := testutil.InitTempGitRepo(t)
		runGitIn172(t, dir, "rm", "-f", "README.md")
		cfgYAML := `trunk: v4
merge_mode: pr
verification:
  release:
    coverage_targets:
      lines: 90
modules:
  a:
    path: pkg/a
    test_cmd: "echo ok"
`
		writeFileRel(t, dir, ".mdf/config.yaml", cfgYAML)
		writeFileRel(t, dir, "pkg/a/a.go", "package a\n")
		runGitIn172(t, dir, "branch", "-M", "v4")
		runGitIn172(t, dir, "add", ".")
		runGitIn172(t, dir, "commit", "-m", "base")
		repo, _ := gitprobe.DiscoverRepo(dir)
		cfg, _ := config.LoadRepoConfig(dir)
		probe, _ := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})
		runner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
			return CommandResult{ExitCode: 0}, nil
		}}
		repTop, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe, Release: true, Runner: runner})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if repTop.Modules[0].Reason != "coverage_cmd_missing" {
			t.Fatalf("top-level release coverage_targets without repo cmd must fail module: %+v", repTop.Modules[0])
		}

		// Zero threshold still requires the declared metric to exist (go statements cannot satisfy lines: 0).
		goProf := ParseCoverage([]byte("mode: set\npkg/a/a.go:1.1,10.2 10 1\n"))
		if _, reason, _ := evaluateCoverageTargets(true, goProf, 0, map[string]float64{"lines": 0}); reason != "coverage_metric_missing" {
			t.Fatalf("lines: 0 must require lines metric, got reason=%q", reason)
		}

		// Smoke 90, release 80, actual 85 -> release PASSES (no cross-suite max!).
		cfgLower := cfg
		cfgLower.Verification.Release = nil
		cfgLower.Modules = map[string]config.ModuleConfig{
			"a": {
				Path:            "pkg/a",
				TestCmd:         "run-single $MDF_COVERAGE_OUT",
				CoverageTargets: map[string]float64{"lines": 90},
				Release:         &config.ModuleReleaseVerification{CoverageTargets: map[string]float64{"lines": 80}},
			},
		}
		repLow, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfgLower, TargetRef: "v4"}, Probe: probe, Release: true, NoCache: true,
			Runner: &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				if p, ok := envLookup(spec.Env, "MDF_COVERAGE_OUT"); ok {
					_ = os.WriteFile(p, []byte(`{"metrics":{"lines":{"covered":85,"total":100}}}`), 0o600)
				}
				return CommandResult{ExitCode: 0}, nil
			}},
		})
		if err != nil || !repLow.OK {
			t.Fatalf("release 80%% with 85%% actual must pass even when smoke is 90%%: %+v err=%v", repLow, err)
		}
	})

	// 4) Manual-only pure-doc repo passes auto empty scope and allows --confirm-manual!
	t.Run("manual_only_repo_allows_confirm_manual", func(t *testing.T) {
		dir := testutil.InitTempGitRepo(t)
		runGitIn172(t, dir, "rm", "-f", "README.md")
		cfgYAML := `trunk: v4
merge_mode: pr
verification:
  release:
    manual:
      - docs/manual.md
`
		writeFileRel(t, dir, ".mdf/config.yaml", cfgYAML)
		writeFileRel(t, dir, "docs/manual.md", "# Manual\n")
		runGitIn172(t, dir, "branch", "-M", "v4")
		runGitIn172(t, dir, "add", ".")
		runGitIn172(t, dir, "commit", "-m", "base")
		repo, _ := gitprobe.DiscoverRepo(dir)
		cfg, _ := config.LoadRepoConfig(dir)
		probe, _ := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})
		eff := config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}

		repAuto, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true})
		if err != nil || !repAuto.OK || !repAuto.EmptyScope || repAuto.ReleaseManual == nil || repAuto.ReleaseManual.Confirmed {
			t.Fatalf("manual-only repo auto verify should pass empty scope with unconfirmed manual: %+v err=%v", repAuto, err)
		}
		repConf, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true, ConfirmManual: true})
		if err != nil || !repConf.OK || repConf.ReleaseManual == nil || !repConf.ReleaseManual.Confirmed {
			t.Fatalf("manual-only repo --confirm-manual should succeed: %+v err=%v", repConf, err)
		}
	})

	// 5) Editing ONLY release config leaves daily verify EmptyScope (0 dispatches).
	t.Run("release_only_config_change_is_empty_for_daily_verify", func(t *testing.T) {
		dir := testutil.InitTempGitRepo(t)
		writeFileRel(t, dir, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"echo daily\"\n")
		writeFileRel(t, dir, "pkg/a/a.go", "package a\n")
		runGitIn172(t, dir, "branch", "-M", "v4")
		runGitIn172(t, dir, "add", ".")
		runGitIn172(t, dir, "commit", "-m", "base")
		runGitIn172(t, dir, "checkout", "-b", "feat/rel-cfg")
		writeFileRel(t, dir, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nverification:\n  release:\n    test_cmd: \"echo rel-all\"\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"echo daily\"\n    release:\n      extra_inputs:\n        - pkg/a/a.go\n")
		runGitIn172(t, dir, "add", ".")
		runGitIn172(t, dir, "commit", "-m", "chore: edit release only")
		repo, _ := gitprobe.DiscoverRepo(dir)
		cfg, _ := config.LoadRepoConfig(dir)
		probe, _ := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})
		calls := 0
		runner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
			calls++
			return CommandResult{ExitCode: 0}, nil
		}}
		rep, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe, Runner: runner})
		if err != nil || !rep.OK || !rep.EmptyScope || calls != 0 {
			t.Fatalf("release-only config change must stay empty for daily verify: ok=%v empty=%v calls=%d err=%v", rep.OK, rep.EmptyScope, calls, err)
		}
	})
}

func TestIssue172Review2Regressions(t *testing.T) {
	t.Parallel()

	// 1) Cross-slug latest measurement wins (slug-failed, slug-downgraded, followup) & different digest never clobbered (lost-daily).
	t.Run("slug_latest_wins_and_no_cross_digest_clobber", func(t *testing.T) {
		dir := testutil.InitTempGitRepo(t)
		cfgYAML := `trunk: v4
merge_mode: pr
modules:
  a:
    path: pkg/a
    test_cmd: "run-single $MDF_COVERAGE_OUT"
    coverage_targets:
      lines: 80
    release:
      coverage_targets:
        lines: 90
`
		writeFileRel(t, dir, ".mdf/config.yaml", cfgYAML)
		writeFileRel(t, dir, "pkg/a/a.go", "package a\n")
		runGitIn172(t, dir, "branch", "-M", "v4")
		runGitIn172(t, dir, "add", ".")
		runGitIn172(t, dir, "commit", "-m", "base")
		repo, _ := gitprobe.DiscoverRepo(dir)
		cfg, _ := config.LoadRepoConfig(dir)
		eff := config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}
		baseProbe, _ := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})

		supProbe := baseProbe
		supProbe.Branch = "support/1.1"
		patchProbe := baseProbe
		patchProbe.Branch = "fix/patch"
		supSlug := deriveVerifySlug(supProbe)
		patchSlug := deriveVerifySlug(patchProbe)

		var (
			covVal   = 95
			exitCode = 0
		)
		runner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
			if exitCode != 0 {
				return CommandResult{ExitCode: exitCode}, nil
			}
			if p, ok := envLookup(spec.Env, "MDF_COVERAGE_OUT"); ok {
				_ = os.WriteFile(p, []byte(fmt.Sprintf(`{"metrics":{"lines":{"covered":%d,"total":100}}}`, covVal)), 0o600)
			}
			return CommandResult{ExitCode: 0}, nil
		}}

		// slug-failed: support release passes 95%, then same-M patch --full fails exit 26 -> support must NOT pass!
		if rep, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: supProbe, Release: true, Runner: runner}); err != nil || !rep.OK {
			t.Fatalf("support release pass failed: %+v err=%v", rep, err)
		}
		exitCode = 26
		if _, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: patchProbe, Full: true, NoCache: true, Runner: runner}); err == nil {
			t.Fatal("expected patch full failure exit 26")
		}
		if cc, _ := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: supProbe, Release: true, FallbackSlugs: []string{patchSlug}}); cc.AllCached {
			t.Fatalf("slug-failed: newer patch failure must block support green: %+v", cc)
		}

		// slug-downgraded: support release passes 95%, then same-M patch --full measures 85% -> support release (90%) must FAIL!
		exitCode = 0
		covVal = 95
		if rep, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: supProbe, Release: true, NoCache: true, Runner: runner}); err != nil || !rep.OK {
			t.Fatalf("support release re-pass failed: %+v err=%v", rep, err)
		}
		covVal = 85
		if rep, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: patchProbe, Full: true, NoCache: true, Runner: runner}); err != nil || !rep.OK {
			t.Fatalf("patch full 85%% vs 80%% should pass: %+v err=%v", rep, err)
		}
		if cc, _ := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: supProbe, Release: true, FallbackSlugs: []string{patchSlug}}); cc.AllCached {
			t.Fatalf("slug-downgraded: newer patch 85%% must block support 90%% release: %+v", cc)
		}

		// followup: patch release fails, then support same-M release passes 95% -> patch CheckCache with support fallback PASSES!
		exitCode = 27
		if _, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: patchProbe, Release: true, NoCache: true, Runner: runner}); err == nil {
			t.Fatal("expected patch release failure")
		}
		exitCode = 0
		covVal = 95
		if rep, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: supProbe, Release: true, NoCache: true, Runner: runner}); err != nil || !rep.OK {
			t.Fatalf("support release recovery failed: %+v err=%v", rep, err)
		}
		if cc, _ := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: patchProbe, Release: true, FallbackSlugs: []string{supSlug}}); !cc.AllCached {
			t.Fatalf("followup: newer support pass must unblock patch without 3rd run: %+v", cc)
		}

		// lost-daily: different-digest release covOnlyLow (85 < 90) must NEVER clobber daily digest!
		cfgDiff := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "pr",
			Modules: map[string]config.ModuleConfig{
				"a": {
					Path:    "pkg/a",
					TestCmd: "echo daily-only",
					Release: &config.ModuleReleaseVerification{
						TestCmd:         "echo rel-only $MDF_COVERAGE_OUT",
						CoverageTargets: map[string]float64{"lines": 90},
					},
				},
			},
		}
		effDiff := config.EffectiveConfig{Repo: cfgDiff, TargetRef: "v4"}
		dailyCalls := 0
		diffRunner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
			if spec.ShellCmd == "echo daily-only" {
				dailyCalls++
			}
			if p, ok := envLookup(spec.Env, "MDF_COVERAGE_OUT"); ok {
				_ = os.WriteFile(p, []byte(`{"metrics":{"lines":{"covered":85,"total":100}}}`), 0o600)
			}
			return CommandResult{ExitCode: 0}, nil
		}}
		if _, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: effDiff, Probe: baseProbe, Full: true, Runner: diffRunner}); err != nil || dailyCalls != 1 {
			t.Fatalf("daily-only failed: calls=%d err=%v", dailyCalls, err)
		}
		if _, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: effDiff, Probe: baseProbe, Release: true, Runner: diffRunner}); err == nil {
			t.Fatal("expected release 85 < 90 failure")
		}
		if cc, _ := CheckCache(Options{Repo: repo, EffectiveConfig: effDiff, Probe: baseProbe, Full: true}); !cc.AllCached {
			t.Fatalf("lost-daily: different-digest release must not clobber daily cache: %+v", cc)
		}
	})

	// 2) Mixed repo & module test/coverage independence + ordinary daily path untouched.
	t.Run("mixed_repo_and_module_suite_independence", func(t *testing.T) {
		dir := testutil.InitTempGitRepo(t)
		writeFileRel(t, dir, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nmodules:\n  app:\n    path: pkg/app\n  other:\n    path: pkg/other\n")
		writeFileRel(t, dir, "pkg/app/a.go", "package app\n")
		writeFileRel(t, dir, "pkg/other/o.go", "package other\n")
		runGitIn172(t, dir, "branch", "-M", "v4")
		runGitIn172(t, dir, "add", ".")
		runGitIn172(t, dir, "commit", "-m", "base")
		repo, _ := gitprobe.DiscoverRepo(dir)
		probe, _ := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})

		// repo-cov-one: daily repo coverage_cmd reports 95%, app release.coverage_cmd exits 23 -> MUST run app's release coverage_cmd and fail!
		cfgRepoCov := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "pr",
			Verification: config.RepoVerification{TestCmd: "echo repo-t", CoverageCmd: "echo daily-cov"},
			Modules: map[string]config.ModuleConfig{
				"app":   {Path: "pkg/app", Release: &config.ModuleReleaseVerification{CoverageCmd: "echo app-rel-cov"}},
				"other": {Path: "pkg/other"},
			},
		}
		var covCalls []string
		_, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfgRepoCov, TargetRef: "v4"}, Probe: probe, Release: true, NoCache: true,
			Runner: &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				covCalls = append(covCalls, spec.ShellCmd)
				if spec.ShellCmd == "echo app-rel-cov" {
					return CommandResult{ExitCode: 23}, nil
				}
				return CommandResult{ExitCode: 0}, nil
			}},
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if !strings.Contains(strings.Join(covCalls, ","), "echo app-rel-cov") {
			t.Fatalf("repo-cov-one: app release coverage_cmd was skipped, got calls=%v", covCalls)
		}

		// mix-false: app independent release.coverage_min=90 measuring 85% must fail even when repo runner reports 95%!
		cfgMix := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "pr",
			Verification: config.RepoVerification{TestCmd: "echo repo-runner $MDF_COVERAGE_OUT"},
			Modules: map[string]config.ModuleConfig{
				"app": {
					Path: "pkg/app",
					Release: &config.ModuleReleaseVerification{
						TestCmd:     "echo app-rel $MDF_COVERAGE_OUT",
						CoverageMin: 90,
					},
				},
				"other": {Path: "pkg/other"},
			},
		}
		repMix, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfgMix, TargetRef: "v4"}, Probe: probe, Release: true, NoCache: true,
			Runner: &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				if p, ok := envLookup(spec.Env, "MDF_COVERAGE_OUT"); ok {
					pct := 95
					if strings.Contains(spec.ShellCmd, "app-rel") {
						pct = 85
					}
					_ = os.WriteFile(p, []byte(fmt.Sprintf(`{"metrics":{"lines":{"covered":%d,"total":100}}}`, pct)), 0o600)
				}
				return CommandResult{ExitCode: 0}, nil
			}},
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if repMix.RepoVerification != nil && repMix.RepoVerification.EffectiveCoverageMin == 90 {
			t.Fatalf("mix-false: app release.coverage_min leaked to repo_verification: %+v", repMix.RepoVerification)
		}

		// override-threshold: module smoke=90, repo release=80, actual=85 -> PASS!
		cfgOver := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "pr",
			Verification: config.RepoVerification{
				Release: &config.ReleaseVerification{
					TestCmd:         "echo repo-rel $MDF_COVERAGE_OUT",
					CoverageTargets: map[string]float64{"lines": 80},
				},
			},
			Modules: map[string]config.ModuleConfig{
				"app": {Path: "pkg/app", CoverageTargets: map[string]float64{"lines": 90}},
			},
		}
		if repOver, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfgOver, TargetRef: "v4"}, Probe: probe, Release: true, NoCache: true,
			Runner: &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				if p, ok := envLookup(spec.Env, "MDF_COVERAGE_OUT"); ok {
					_ = os.WriteFile(p, []byte(`{"metrics":{"lines":{"covered":85,"total":100}}}`), 0o600)
				}
				return CommandResult{ExitCode: 0}, nil
			}},
		}); err != nil || !repOver.OK {
			t.Fatalf("override-threshold: repo release 80%% with 85%% actual must pass despite smoke 90%%: %+v err=%v", repOver, err)
		}

		// no-rel-target: module smoke=80, independent release command with NO coverage requirement -> PASS!
		cfgNoRel := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "pr",
			Modules: map[string]config.ModuleConfig{
				"app": {
					Path:            "pkg/app",
					TestCmd:         "echo smoke",
					CoverageTargets: map[string]float64{"lines": 80},
					Release:         &config.ModuleReleaseVerification{TestCmd: "echo rel-no-cov"},
				},
			},
		}
		if repNo, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfgNoRel, TargetRef: "v4"}, Probe: probe, Release: true, NoCache: true,
			Runner: &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				return CommandResult{ExitCode: 0}, nil
			}},
		}); err != nil || !repNo.OK {
			t.Fatalf("no-rel-target: independent release cmd with no coverage target must pass: %+v err=%v", repNo, err)
		}

		// replaced-daily: ordinary verify MUST ignore m.Release and NOT run shadowed daily module test_cmd!
		cfgDaily := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "pr",
			Verification: config.RepoVerification{TestCmd: "echo repo-daily"},
			Modules: map[string]config.ModuleConfig{
				"app": {
					Path:    "pkg/app",
					TestCmd: "echo shadowed-mod-daily",
					Release: &config.ModuleReleaseVerification{TestCmd: "echo app-rel"},
				},
			},
		}
		var dailyCmds []string
		if repD, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfgDaily, TargetRef: "v4"}, Probe: probe, Full: true, NoCache: true,
			Runner: &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				dailyCmds = append(dailyCmds, spec.ShellCmd)
				if spec.ShellCmd == "echo shadowed-mod-daily" {
					return CommandResult{ExitCode: 21}, nil
				}
				return CommandResult{ExitCode: 0}, nil
			}},
		}); err != nil || !repD.OK || strings.Join(dailyCmds, ",") != "echo repo-daily" {
			t.Fatalf("replaced-daily: ordinary verify must only run repo-daily: cmds=%v rep=%+v err=%v", dailyCmds, repD, err)
		}
	})

	// 3) Manual-only repo with official playbook path tests/playbooks/review.md passes auto empty scope; unowned source still blocked!
	t.Run("manual_only_playbook_review_md_and_unowned_guard", func(t *testing.T) {
		dir := testutil.InitTempGitRepo(t)
		runGitIn172(t, dir, "rm", "-f", "README.md")
		cfgYAML := `trunk: v4
merge_mode: pr
verification:
  release:
    manual:
      - tests/playbooks/review.md
`
		writeFileRel(t, dir, ".mdf/config.yaml", cfgYAML)
		writeFileRel(t, dir, "tests/playbooks/review.md", "---\nsuites: [release]\n---\n\nCheck.\n")
		writeFileRel(t, dir, "CHANGELOG.md", "# Changelog\n")
		runGitIn172(t, dir, "branch", "-M", "v4")
		runGitIn172(t, dir, "add", ".")
		runGitIn172(t, dir, "commit", "-m", "base")
		repo, _ := gitprobe.DiscoverRepo(dir)
		cfg, _ := config.LoadRepoConfig(dir)
		probe, _ := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})
		eff := config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}

		repAuto, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true, IfDeclared: true})
		if err != nil || !repAuto.OK || !repAuto.EmptyScope || !repAuto.ReleaseMode || repAuto.ReleaseManual == nil || repAuto.ReleaseManual.Confirmed {
			t.Fatalf("manual-only tests/playbooks/review.md should pass auto empty scope: %+v err=%v", repAuto, err)
		}
		repConf, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true, ConfirmManual: true})
		if err != nil || !repConf.OK || repConf.ReleaseManual == nil || !repConf.ReleaseManual.Confirmed {
			t.Fatalf("manual-only tests/playbooks/review.md --confirm-manual should succeed: %+v err=%v", repConf, err)
		}

		// Adding an unowned source file must NOT be treated as empty scope!
		writeFileRel(t, dir, "main.go", "package main\n")
		runGitIn172(t, dir, "add", "main.go")
		runGitIn172(t, dir, "commit", "-m", "add unowned source")
		probeUnowned, _ := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})
		_, err = Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probeUnowned, Release: true})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
	})
}

func TestIssue172Review3Regressions(t *testing.T) {
	t.Parallel()

	// 1) Top-level release coverage_targets must still apply when a module declares an independent
	// release test_cmd/coverage_cmd without its own release threshold (global-0..4 + lint-only repo),
	// and replaced repo daily smoke thresholds must NOT leak onto a lint-only repo (v3-repo-smoke-lint).
	t.Run("top_level_release_threshold_and_replaced_smoke_lint", func(t *testing.T) {
		dir := testutil.InitTempGitRepo(t)
		runGitIn172(t, dir, "rm", "-f", "README.md")
		writeFileRel(t, dir, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nmodules:\n  app:\n    path: pkg/app\n")
		writeFileRel(t, dir, "pkg/app/a.go", "package app\n")
		runGitIn172(t, dir, "branch", "-M", "v4")
		runGitIn172(t, dir, "add", ".")
		runGitIn172(t, dir, "commit", "-m", "base")
		repo, _ := gitprobe.DiscoverRepo(dir)
		probe, _ := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})

		makeGlobalCfg := func(lintCmd string, useCovCmd bool) config.RepoConfig {
			rel := &config.ModuleReleaseVerification{TestCmd: "sh rel.sh $MDF_COVERAGE_OUT"}
			if useCovCmd {
				rel = &config.ModuleReleaseVerification{CoverageCmd: "sh rel-cov.sh $MDF_COVERAGE_OUT"}
			}
			return config.RepoConfig{
				Present: true, Trunk: "v4", MergeMode: "pr",
				Verification: config.RepoVerification{
					LintCmd: lintCmd,
					Release: &config.ReleaseVerification{
						CoverageTargets: map[string]float64{"lines": 90},
					},
				},
				Modules: map[string]config.ModuleConfig{
					"app": {
						Path:    "pkg/app",
						TestCmd: "sh daily.sh",
						Release: rel,
					},
				},
			}
		}

		// global-0..3 + global-cov-cmd + global-with-lint
		cases := []struct {
			name      string
			lintCmd   string
			useCovCmd bool
			covBody   string
			wantErr   bool
			wantRsn   string
		}{
			{name: "global-0_lines_85", covBody: `{"metrics":{"lines":{"covered":85,"total":100}}}`, wantErr: true, wantRsn: "coverage_below_threshold"},
			{name: "global-1_statements_only", covBody: `mode: set` + "\n" + `pkg/app/a.go:1.1,10.2 10 1` + "\n", wantErr: true, wantRsn: "coverage_metric_missing"},
			{name: "global-2_no_output", covBody: "", wantErr: true, wantRsn: "coverage_missing"},
			{name: "global-3_lines_95", covBody: `{"metrics":{"lines":{"covered":95,"total":100}}}`, wantErr: false},
			{name: "global-4_rel_cov_cmd_85", useCovCmd: true, covBody: `{"metrics":{"lines":{"covered":85,"total":100}}}`, wantErr: true, wantRsn: "coverage_below_threshold"},
			{name: "global-with-lint_85", lintCmd: "echo lint", covBody: `{"metrics":{"lines":{"covered":85,"total":100}}}`, wantErr: true, wantRsn: "coverage_below_threshold"},
			{name: "global-with-lint_95", lintCmd: "echo lint", covBody: `{"metrics":{"lines":{"covered":95,"total":100}}}`, wantErr: false},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				cfg := makeGlobalCfg(tc.lintCmd, tc.useCovCmd)
				runner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
					if tc.covBody != "" {
						if p, ok := envLookup(spec.Env, "MDF_COVERAGE_OUT"); ok {
							_ = os.WriteFile(p, []byte(tc.covBody), 0o600)
						}
					}
					return CommandResult{ExitCode: 0}, nil
				}}
				rep, err := Run(context.Background(), Options{
					Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"},
					Probe: probe, Release: true, NoCache: true, Runner: runner,
				})
				if tc.wantErr {
					testutil.AssertErrCode(t, err, ErrVerifyFailed)
					if len(rep.Modules) != 1 || rep.Modules[0].Reason != tc.wantRsn {
						t.Fatalf("%s: want reason=%q, got modules=%+v repo=%+v", tc.name, tc.wantRsn, rep.Modules, rep.RepoVerification)
					}
					if rep.Modules[0].EffectiveCoverageTargets["lines"] != 90 {
						t.Fatalf("%s: want effective lines=90, got %+v", tc.name, rep.Modules[0].EffectiveCoverageTargets)
					}
				} else if err != nil || !rep.OK {
					t.Fatalf("%s: unexpected failure: rep=%+v err=%v", tc.name, rep, err)
				}
				if tc.lintCmd != "" && rep.RepoVerification != nil && len(rep.RepoVerification.EffectiveCoverageTargets) != 0 {
					t.Fatalf("%s: lint-only repo must not carry coverage targets: %+v", tc.name, rep.RepoVerification)
				}
			})
		}

		// mixed repo daily smoke + top-level release 90 + app independent release runner without threshold:
		// app must enforce 90 while repo covers other.
		cfgMixedTop := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "pr",
			Verification: config.RepoVerification{
				TestCmd: "sh smoke.sh $MDF_COVERAGE_OUT",
				Release: &config.ReleaseVerification{CoverageTargets: map[string]float64{"lines": 90}},
			},
			Modules: map[string]config.ModuleConfig{
				"app":   {Path: "pkg/app", Release: &config.ModuleReleaseVerification{TestCmd: "sh app-rel.sh $MDF_COVERAGE_OUT"}},
				"other": {Path: "pkg/other"},
			},
		}
		repMixTop, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfgMixedTop, TargetRef: "v4"},
			Probe: probe, Release: true, NoCache: true,
			Runner: &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				if p, ok := envLookup(spec.Env, "MDF_COVERAGE_OUT"); ok {
					pct := 95
					if strings.Contains(spec.ShellCmd, "app-rel.sh") {
						pct = 85
					}
					_ = os.WriteFile(p, []byte(fmt.Sprintf(`{"metrics":{"lines":{"covered":%d,"total":100}}}`, pct)), 0o600)
				}
				return CommandResult{ExitCode: 0}, nil
			}},
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		var appRep *ModuleReport
		for i := range repMixTop.Modules {
			if repMixTop.Modules[i].Name == "app" {
				appRep = &repMixTop.Modules[i]
			}
		}
		if appRep == nil || appRep.Reason != "coverage_below_threshold" || appRep.EffectiveCoverageTargets["lines"] != 90 {
			t.Fatalf("mixed top-level release 90 must fail app at 85%%: %+v", repMixTop.Modules)
		}

		// v3-repo-smoke-lint: repo has lint + daily smoke 90, all modules have release runner 80 ->
		// lint-only repo must NOT carry replaced smoke 90 or fail coverage_cmd_missing.
		cfgSmokeLint := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "pr",
			Verification: config.RepoVerification{
				LintCmd:         "echo lint",
				TestCmd:         "sh smoke.sh $MDF_COVERAGE_OUT",
				CoverageTargets: map[string]float64{"lines": 90},
			},
			Modules: map[string]config.ModuleConfig{
				"app": {
					Path: "pkg/app",
					Release: &config.ModuleReleaseVerification{
						TestCmd:         "sh app-rel.sh $MDF_COVERAGE_OUT",
						CoverageTargets: map[string]float64{"lines": 80},
					},
				},
			},
		}
		repSL, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfgSmokeLint, TargetRef: "v4"},
			Probe: probe, Release: true, NoCache: true,
			Runner: &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				if p, ok := envLookup(spec.Env, "MDF_COVERAGE_OUT"); ok {
					_ = os.WriteFile(p, []byte(`{"metrics":{"lines":{"covered":85,"total":100}}}`), 0o600)
				}
				return CommandResult{ExitCode: 0}, nil
			}},
		})
		if err != nil || !repSL.OK {
			t.Fatalf("v3-repo-smoke-lint: expected pass with app 85 >= 80 and lint-only repo, got rep=%+v err=%v", repSL, err)
		}
		if repSL.RepoVerification == nil || len(repSL.RepoVerification.EffectiveCoverageTargets) != 0 {
			t.Fatalf("v3-repo-smoke-lint: lint-only repo must have empty coverage targets: %+v", repSL.RepoVerification)
		}

		// Disjoint per-metric inheritance within the same release suite (Review 4 P1):
		// top-level explicit release target must NOT be masked by a different module metric or scalar min;
		// same-key module override keeps module value; daily smoke isolation remains intact.
		disjointCases := []struct {
			name        string
			topTargets  map[string]float64
			topMin      float64
			modTargets  map[string]float64
			modMin      float64
			covBody     string
			wantTargets map[string]float64
			wantMin     float64
			wantErr     bool
			wantRsn     string
		}{
			{
				name:        "top_lines_90_mod_branches_80_missing_line",
				topTargets:  map[string]float64{"lines": 90},
				modTargets:  map[string]float64{"branches": 80},
				covBody:     `{"metrics":{"branches":{"covered":95,"total":100}}}`,
				wantTargets: map[string]float64{"lines": 90, "branches": 80},
				wantErr:     true, wantRsn: "coverage_metric_missing",
			},
			{
				name:        "top_lines_90_mod_branches_80_lines_85",
				topTargets:  map[string]float64{"lines": 90},
				modTargets:  map[string]float64{"branches": 80},
				covBody:     `{"metrics":{"lines":{"covered":85,"total":100},"branches":{"covered":95,"total":100}}}`,
				wantTargets: map[string]float64{"lines": 90, "branches": 80},
				wantErr:     true, wantRsn: "coverage_below_threshold",
			},
			{
				name:        "top_lines_90_mod_branches_80_lines_95",
				topTargets:  map[string]float64{"lines": 90},
				modTargets:  map[string]float64{"branches": 80},
				covBody:     `{"metrics":{"lines":{"covered":95,"total":100},"branches":{"covered":95,"total":100}}}`,
				wantTargets: map[string]float64{"lines": 90, "branches": 80},
				wantErr:     false,
			},
			{
				name:        "swapped_top_branches_90_mod_lines_80_missing_branch",
				topTargets:  map[string]float64{"branches": 90},
				modTargets:  map[string]float64{"lines": 80},
				covBody:     `{"metrics":{"lines":{"covered":95,"total":100}}}`,
				wantTargets: map[string]float64{"lines": 80, "branches": 90},
				wantErr:     true, wantRsn: "coverage_metric_missing",
			},
			{
				name:        "swapped_top_branches_90_mod_lines_80_branches_85",
				topTargets:  map[string]float64{"branches": 90},
				modTargets:  map[string]float64{"lines": 80},
				covBody:     `{"metrics":{"lines":{"covered":95,"total":100},"branches":{"covered":85,"total":100}}}`,
				wantTargets: map[string]float64{"lines": 80, "branches": 90},
				wantErr:     true, wantRsn: "coverage_below_threshold",
			},
			{
				name:        "top_lines_90_mod_coverage_min_80_lines_85",
				topTargets:  map[string]float64{"lines": 90},
				modMin:      80,
				covBody:     `{"metrics":{"lines":{"covered":85,"total":100}}}`,
				wantTargets: map[string]float64{"lines": 90},
				wantMin:     80,
				wantErr:     true, wantRsn: "coverage_below_threshold",
			},
			{
				name:        "top_branches_90_mod_coverage_min_80_branches_85",
				topTargets:  map[string]float64{"branches": 90},
				modMin:      80,
				covBody:     `{"metrics":{"lines":{"covered":95,"total":100},"branches":{"covered":85,"total":100}}}`,
				wantTargets: map[string]float64{"branches": 90},
				wantMin:     80,
				wantErr:     true, wantRsn: "coverage_below_threshold",
			},
			{
				name:        "same_key_module_lower_override_lines_80_vs_top_90",
				topTargets:  map[string]float64{"lines": 90, "branches": 85},
				modTargets:  map[string]float64{"lines": 80},
				covBody:     `{"metrics":{"lines":{"covered":85,"total":100},"branches":{"covered":90,"total":100}}}`,
				wantTargets: map[string]float64{"lines": 80, "branches": 85},
				wantErr:     false,
			},
			{
				name:        "same_key_module_zero_override_lines_0_vs_top_90",
				topTargets:  map[string]float64{"lines": 90},
				modTargets:  map[string]float64{"lines": 0},
				covBody:     `{"metrics":{"lines":{"covered":50,"total":100}}}`,
				wantTargets: map[string]float64{"lines": 0},
				wantErr:     false,
			},
		}
		for _, tc := range disjointCases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				cfg := config.RepoConfig{
					Present: true, Trunk: "v4", MergeMode: "pr",
					Verification: config.RepoVerification{
						Release: &config.ReleaseVerification{
							CoverageTargets: tc.topTargets,
							CoverageMin:     tc.topMin,
						},
					},
					Modules: map[string]config.ModuleConfig{
						"app": {
							Path:    "pkg/app",
							TestCmd: "sh daily.sh",
							Release: &config.ModuleReleaseVerification{
								TestCmd:         "sh rel.sh $MDF_COVERAGE_OUT",
								CoverageTargets: tc.modTargets,
								CoverageMin:     tc.modMin,
							},
						},
					},
				}
				runner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
					if p, ok := envLookup(spec.Env, "MDF_COVERAGE_OUT"); ok {
						_ = os.WriteFile(p, []byte(tc.covBody), 0o600)
					}
					return CommandResult{ExitCode: 0}, nil
				}}
				rep, err := Run(context.Background(), Options{
					Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"},
					Probe: probe, Release: true, NoCache: true, Runner: runner,
				})
				if tc.wantErr {
					testutil.AssertErrCode(t, err, ErrVerifyFailed)
					if len(rep.Modules) != 1 || rep.Modules[0].Reason != tc.wantRsn {
						t.Fatalf("%s: want reason=%q, got modules=%+v", tc.name, tc.wantRsn, rep.Modules)
					}
				} else if err != nil || !rep.OK {
					t.Fatalf("%s: unexpected failure: rep=%+v err=%v", tc.name, rep, err)
				}
				if len(rep.Modules) != 1 {
					t.Fatalf("%s: expected 1 module, got %+v", tc.name, rep.Modules)
				}
				gotTargets := rep.Modules[0].EffectiveCoverageTargets
				if len(gotTargets) != len(tc.wantTargets) {
					t.Fatalf("%s: effective targets mismatch: got=%+v want=%+v", tc.name, gotTargets, tc.wantTargets)
				}
				for k, wv := range tc.wantTargets {
					if gv, ok := gotTargets[k]; !ok || gv != wv {
						t.Fatalf("%s: effective target %q mismatch: got=%v(ok=%v) want=%v", tc.name, k, gv, ok, wv)
					}
				}
				if rep.Modules[0].EffectiveCoverageMin != tc.wantMin {
					t.Fatalf("%s: effective min mismatch: got=%v want=%v", tc.name, rep.Modules[0].EffectiveCoverageMin, tc.wantMin)
				}
			})
		}
	})

	// 2) Mixed repo + module release execution must route --require-test strictly via modOwnTest
	// in report consumption, cache reads, and final verdict.
	t.Run("mixed_execution_required_tests_per_mod_own_test", func(t *testing.T) {
		dir := testutil.InitTempGitRepo(t)
		runGitIn172(t, dir, "rm", "-f", "README.md")
		writeFileRel(t, dir, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nmodules:\n  app:\n    path: pkg/app\n  other:\n    path: pkg/other\n")
		writeFileRel(t, dir, "pkg/app/a.go", "package app\n")
		writeFileRel(t, dir, "pkg/other/o.go", "package other\n")
		runGitIn172(t, dir, "branch", "-M", "v4")
		runGitIn172(t, dir, "add", ".")
		runGitIn172(t, dir, "commit", "-m", "base")
		repo, _ := gitprobe.DiscoverRepo(dir)
		probe, _ := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})

		req := map[string][]string{"app": {"TestRelease"}}
		makeCfg := func(otherOwn bool) config.RepoConfig {
			other := config.ModuleConfig{Path: "pkg/other"}
			if otherOwn {
				other.Release = &config.ModuleReleaseVerification{TestCmd: "sh other-rel.sh"}
			}
			return config.RepoConfig{
				Present: true, Trunk: "v4", MergeMode: "pr",
				Verification: config.RepoVerification{TestCmd: "sh repo-t.sh"},
				Modules: map[string]config.ModuleConfig{
					"app":   {Path: "pkg/app", Release: &config.ModuleReleaseVerification{TestCmd: "sh app-rel.sh"}},
					"other": other,
				},
			}
		}
		writeJUnit := func(env []string, pkg, name, body string) {
			if p, ok := envLookup(env, "MDF_JUNIT_XML"); ok {
				xml := fmt.Sprintf(`<testsuite name="%s"><testcase classname="%s" name="%s">%s</testcase></testsuite>`, pkg, pkg, name, body)
				_ = os.WriteFile(p, []byte(xml), 0o600)
			}
		}

		// required-mod: app passes TestRelease in its own report; repo report only has other:TestOther -> PASS (+ cache hit)!
		cfgMixed := makeCfg(false)
		effMixed := config.EffectiveConfig{Repo: cfgMixed, TargetRef: "v4"}
		repMod, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: effMixed, Probe: probe, Release: true, NoCache: true, RequiredTests: req,
			Runner: &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				if strings.Contains(spec.ShellCmd, "app-rel.sh") {
					writeJUnit(spec.Env, "pkg/app", "TestRelease", "")
				} else {
					writeJUnit(spec.Env, "pkg/other", "TestOther", "")
				}
				return CommandResult{ExitCode: 0}, nil
			}},
		})
		if err != nil || !repMod.OK || len(repMod.UnmetRequiredTests) != 0 {
			t.Fatalf("required-mod: app own TestRelease pass must satisfy requirement: rep=%+v err=%v", repMod, err)
		}
		if cc, err := CheckCache(Options{Repo: repo, EffectiveConfig: effMixed, Probe: probe, Release: true, RequiredTests: req}); err != nil || !cc.AllCached || len(cc.UnmetRequiredTests) != 0 {
			t.Fatalf("required-mod CheckCache must hit app slot: cc=%+v err=%v", cc, err)
		}

		// required-skip: repo report has app:TestRelease passed, but app's own release report skipped TestRelease -> FAIL (+ cache miss)!
		repSkip, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: effMixed, Probe: probe, Release: true, NoCache: true, RequiredTests: req,
			Runner: &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				if strings.Contains(spec.ShellCmd, "app-rel.sh") {
					writeJUnit(spec.Env, "pkg/app", "TestRelease", "<skipped/>")
				} else {
					writeJUnit(spec.Env, "pkg/app", "TestRelease", "")
				}
				return CommandResult{ExitCode: 0}, nil
			}},
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if len(repSkip.UnmetRequiredTests) == 0 || repSkip.UnmetRequiredTests[0].Module != "app" || repSkip.UnmetRequiredTests[0].Status != "skipped" {
			t.Fatalf("required-skip: must reject app skipped TestRelease even when repo passed it: %+v", repSkip.UnmetRequiredTests)
		}
		if cc, _ := CheckCache(Options{Repo: repo, EffectiveConfig: effMixed, Probe: probe, Release: true, RequiredTests: req}); cc.AllCached || len(cc.UnmetRequiredTests) == 0 {
			t.Fatalf("required-skip CheckCache must NOT accept repo pass for app: %+v", cc)
		}

		// required-control: both modules have own release runner -> app pass still succeeds.
		cfgCtrl := makeCfg(true)
		repCtrl, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfgCtrl, TargetRef: "v4"}, Probe: probe, Release: true, NoCache: true, RequiredTests: req,
			Runner: &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				if strings.Contains(spec.ShellCmd, "app-rel.sh") {
					writeJUnit(spec.Env, "pkg/app", "TestRelease", "")
				} else {
					writeJUnit(spec.Env, "pkg/other", "TestOther", "")
				}
				return CommandResult{ExitCode: 0}, nil
			}},
		})
		if err != nil || !repCtrl.OK {
			t.Fatalf("required-control: expected pass, got rep=%+v err=%v", repCtrl, err)
		}
	})
}

func TestIssue172DualRunnerRerunSuppliesCoverageOut(t *testing.T) {
	for _, mode := range []string{"module", "repo"} {
		t.Run(mode, func(t *testing.T) {
			dir := testutil.InitTempGitRepo(t)
			runGitIn172(t, dir, "rm", "-f", "README.md")
			failFlag := filepath.Join(t.TempDir(), "fail.flag")
			poisonCov := filepath.Join(t.TempDir(), "poison.json")
			writeFileRel(t, filepath.Dir(failFlag), filepath.Base(failFlag), "1\n")
			writeFileRel(t, filepath.Dir(poisonCov), filepath.Base(poisonCov), "POISON\n")

			dualScript := `#!/bin/sh
set -eu
if [ "$#" -ne 2 ] || [ -z "$1" ] || [ -z "$2" ]; then
  echo "missing dual report paths: argc=$#" >&2
  exit 42
fi
junit="$1"
cov="$2"
printf '{"metrics":{"lines":{"covered":95,"total":100}}}\n' > "$cov"
if [ -f "` + failFlag + `" ]; then
  printf '<testsuite name="pkg/app"><testcase classname="pkg/app" name="TestReceipt"><failure message="boom"/></testcase></testsuite>\n' > "$junit"
else
  printf '<testsuite name="pkg/app"><testcase classname="pkg/app" name="TestReceipt"/></testsuite>\n' > "$junit"
fi
exit 0
`
			writeFileRel(t, dir, "scripts/dual.sh", dualScript)
			writeFileRel(t, dir, "pkg/app/a.go", "package app\n")
			cfgYAML := `trunk: v4
merge_mode: pr
modules:
  app:
    path: pkg/app
    test_cmd: "sh scripts/dual.sh $MDF_JUNIT_XML $MDF_COVERAGE_OUT"
    coverage_targets:
      lines: 90
`
			if mode == "repo" {
				cfgYAML = `trunk: v4
merge_mode: pr
verification:
  test_cmd: "sh scripts/dual.sh $MDF_JUNIT_XML $MDF_COVERAGE_OUT"
  coverage_targets:
    lines: 90
modules:
  app:
    path: pkg/app
`
			}
			writeFileRel(t, dir, ".mdf/config.yaml", cfgYAML)
			runGitIn172(t, dir, "branch", "-M", "v4")
			runGitIn172(t, dir, "add", ".")
			runGitIn172(t, dir, "commit", "-m", "base")
			repo, _ := gitprobe.DiscoverRepo(dir)
			cfg, _ := config.LoadRepoConfig(dir)
			probe, _ := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})
			eff := config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}

			// 1) Initial full run exits 0 but JUnit reports TestReceipt failure -> junit_report_failed.
			repFail, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Full: true})
			testutil.AssertErrCode(t, err, ErrVerifyFailed)
			if mode == "module" {
				if len(repFail.Modules) != 1 || repFail.Modules[0].Reason != "junit_report_failed" {
					t.Fatalf("module initial run expected junit_report_failed, got %+v", repFail.Modules)
				}
			} else if repFail.RepoVerification == nil || repFail.RepoVerification.Reason != "junit_report_failed" {
				t.Fatalf("repo initial run expected junit_report_failed, got %+v", repFail.RepoVerification)
			}

			// 2) Poison parent MDF_COVERAGE_OUT and fix wrapper failure -> --rerun-failed must receive
			//    a fresh isolated covOut (never poisonCov), succeed, and NOT promote full cache.
			t.Setenv("MDF_COVERAGE_OUT", poisonCov)
			if err := os.Remove(failFlag); err != nil {
				t.Fatal(err)
			}
			repRerun, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, RerunFailed: true})
			if err != nil || !repRerun.OK || repRerun.SuiteComplete || !repRerun.FullVerifyRequired {
				t.Fatalf("%s --rerun-failed failed: rep=%+v err=%v", mode, repRerun, err)
			}
			gotPoison, pErr := os.ReadFile(poisonCov)
			if pErr != nil || string(gotPoison) != "POISON\n" {
				t.Fatalf("%s parent MDF_COVERAGE_OUT was touched during rerun: err=%v got=%q", mode, pErr, string(gotPoison))
			}
			if cc, _ := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Full: true}); cc.AllCached {
				t.Fatalf("%s diagnostic rerun must NOT promote full-suite cache: %+v", mode, cc)
			}

			// 3) Full verify after rerun passes and populates green cache.
			repFull, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Full: true})
			if err != nil || !repFull.OK || !repFull.SuiteComplete {
				t.Fatalf("%s full verify after rerun failed: rep=%+v err=%v", mode, repFull, err)
			}
			if cc, _ := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Full: true}); !cc.AllCached {
				t.Fatalf("%s expected full cache hit after full verify: %+v", mode, cc)
			}
		})
	}

	// Single-JUnit control: command NOT referencing MDF_COVERAGE_OUT must keep it unset during rerun.
	t.Run("single_junit_unsets_parent_coverage_out", func(t *testing.T) {
		dir := testutil.InitTempGitRepo(t)
		runGitIn172(t, dir, "rm", "-f", "README.md")
		writeFileRel(t, dir, "pkg/app/a.go", "package app\n")
		writeFileRel(t, dir, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nmodules:\n  app:\n    path: pkg/app\n    test_cmd: \"sh scripts/single.sh $MDF_JUNIT_XML\"\n")
		runGitIn172(t, dir, "branch", "-M", "v4")
		runGitIn172(t, dir, "add", ".")
		runGitIn172(t, dir, "commit", "-m", "base")
		repo, _ := gitprobe.DiscoverRepo(dir)
		cfg, _ := config.LoadRepoConfig(dir)
		probe, _ := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})
		eff := config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}

		var gotRerunCov string
		var sawRerunCovSet bool
		call := 0
		runner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
			call++
			if call == 1 {
				if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok {
					_ = os.WriteFile(p, []byte(`<testsuite name="pkg/app"><testcase classname="pkg/app" name="TestOne"><failure/></testcase></testsuite>`), 0o600)
				}
				return CommandResult{ExitCode: 0}, nil
			}
			gotRerunCov, sawRerunCovSet = envLookup(spec.Env, "MDF_COVERAGE_OUT")
			if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok {
				_ = os.WriteFile(p, []byte(`<testsuite name="pkg/app"><testcase classname="pkg/app" name="TestOne"/></testsuite>`), 0o600)
			}
			return CommandResult{ExitCode: 0}, nil
		}}
		if _, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Full: true, Runner: runner}); err == nil {
			t.Fatal("expected initial junit_report_failed")
		}
		if rep, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, RerunFailed: true, Runner: runner}); err != nil || !rep.OK {
			t.Fatalf("single junit rerun failed: rep=%+v err=%v", rep, err)
		}
		if sawRerunCovSet {
			t.Fatalf("single junit rerun must leave MDF_COVERAGE_OUT unset, got %q", gotRerunCov)
		}
	})
}
