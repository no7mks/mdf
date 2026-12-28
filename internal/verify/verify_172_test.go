package verify

import (
	"context"
	"fmt"
	"os"
	"os/exec"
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
}
