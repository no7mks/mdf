package verify

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/testutil"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
}

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "mdf-verify-test-cfg-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "mkdir temp cfg: %v\n", err)
		os.Exit(1)
	}
	_ = os.Setenv("MDF_CONFIG_HOME", dir)
	_ = os.Setenv("XDG_CONFIG_HOME", dir)
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func isolateUserCfg(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("MDF_CONFIG_HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
}

func probeAndOpts(t *testing.T, repoDir string) (gitprobe.RepoInfo, config.EffectiveConfig, gitprobe.ProbeResult) {
	t.Helper()
	repo, err := gitprobe.DiscoverRepo(repoDir)
	if err != nil {
		t.Fatalf("DiscoverRepo: %v", err)
	}
	eff, err := config.LoadEffective(repo.Root, config.Overrides{})
	if err != nil {
		t.Fatalf("LoadEffective: %v", err)
	}
	probe, err := gitprobe.Probe(repo, gitprobe.Options{
		TargetRef:       eff.TargetRef,
		ManagedPrefixes: scope.ManagedPrefixes(eff.Repo),
		HistoryPaths:    []string{".mdf/config.yaml"},
	})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	return repo, eff, probe
}

func initTwoModRepo(t *testing.T, cfgYAML string) string {
	t.Helper()
	dir := testutil.InitTempGitRepo(t)
	runGit(t, dir, "branch", "-M", "v4")
	writeFileRel(t, dir, ".mdf/config.yaml", cfgYAML)
	writeFileRel(t, dir, "pkg/a/a.go", "package a\n")
	writeFileRel(t, dir, "pkg/b/b.go", "package b\n")
	writeFileRel(t, dir, "docs/spec.md", "v1\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")
	runGit(t, dir, "checkout", "-b", "feat/test")
	return dir
}

func TestGitVerifyRootMakefileConservativeExpand(t *testing.T) {
	t.Parallel()
	cfgYAML := "trunk: v4\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n  b:\n    path: pkg/b\n    test_cmd: \"true\"\n"
	dir := initTwoModRepo(t, cfgYAML)
	writeFileRel(t, dir, "Makefile", "all:\n\techo hi\n")

	repo, eff, probe := probeAndOpts(t, dir)
	rep, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe,
	})
	if err != nil || !rep.OK {
		t.Fatalf("Run failed: err=%v rep=%+v", err, rep)
	}
	if !rep.ConservativeAll || rep.ExpansionReason != "conservative_unowned_or_config" {
		t.Fatalf("expected conservative expansion, got %+v", rep)
	}
	if strings.Join(rep.RequiredModules, ",") != "a,b" || strings.Join(rep.UnownedPaths, ",") != "Makefile" {
		t.Fatalf("unexpected modules/unowned: %v / %v", rep.RequiredModules, rep.UnownedPaths)
	}

	// Repo with 0 runnable commands modifying Makefile -> ErrVerifyFailed (no empty-scope spoof),
	// actionable .mdf/config.yaml guidance, zero repo side effects, digest tracks business inputs,
	// and in-place recovery passes once real test_cmd is configured.
	dirEmpty := testutil.InitTempGitRepo(t)
	runGit(t, dirEmpty, "branch", "-M", "v4")
	runGit(t, dirEmpty, "checkout", "-b", "feat/empty-mod")
	writeFileRel(t, dirEmpty, "Makefile", "all:\n\techo hi\n")
	beforeEmpty := testutil.SnapshotDir(t, dirEmpty)
	repoE, effE, probeE := probeAndOpts(t, dirEmpty)
	repE, err := Run(context.Background(), Options{Repo: repoE, EffectiveConfig: effE, Probe: probeE})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if repE.Reason != "no_runnable_verify_commands" || repE.EmptyScope || repE.DispatchedCommands != 0 {
		t.Fatalf("expected no_runnable_verify_commands with 0 dispatches, got %+v", repE)
	}
	for _, want := range []string{".mdf/config.yaml", "modules.<name>", "path", "test_cmd"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("expected guidance containing %q in error %q", want, err.Error())
		}
	}
	if len(repE.Warnings) == 0 || !strings.Contains(repE.Warnings[0], ".mdf/config.yaml") {
		t.Fatalf("expected config guidance in report warnings, got %+v", repE.Warnings)
	}
	planE, err := Plan(Options{Repo: repoE, EffectiveConfig: effE, Probe: probeE})
	if err != nil || !planE.OK || planE.Reason != "no_runnable_verify_commands" || len(planE.Warnings) == 0 {
		t.Fatalf("expected plan with guidance warning, err=%v plan=%+v", err, planE)
	}
	cc1, err := CheckCache(Options{Repo: repoE, EffectiveConfig: effE, Probe: probeE, Candidate: CandidateWorktree})
	if err != nil || !cc1.NoRunnableCommands || cc1.AllCached || cc1.InputDigest == "" {
		t.Fatalf("expected CheckCache NoRunnableCommands + InputDigest, err=%v cc=%+v", err, cc1)
	}
	testutil.AssertRepoUnchanged(t, dirEmpty, beforeEmpty)

	// Unrelated isolated doc/fragment must keep no-module InputDigest identical; business edit must change it.
	writeFileRel(t, dirEmpty, "docs/guide.md", "# guide\n")
	writeFileRel(t, dirEmpty, "changes/unreleased/n.md", "---\ncategory: Added\nsummary: doc\n---\n\n- doc\n")
	repoE2, effE2, probeE2 := probeAndOpts(t, dirEmpty)
	ccDoc, err := CheckCache(Options{Repo: repoE2, EffectiveConfig: effE2, Probe: probeE2, Candidate: CandidateWorktree})
	if err != nil || ccDoc.InputDigest != cc1.InputDigest {
		t.Fatalf("isolated docs must preserve no-module verify digest: before=%q after=%q err=%v", cc1.InputDigest, ccDoc.InputDigest, err)
	}
	writeFileRel(t, dirEmpty, "Makefile", "all:\n\techo hi2\n")
	repoE3, effE3, probeE3 := probeAndOpts(t, dirEmpty)
	ccBiz, err := CheckCache(Options{Repo: repoE3, EffectiveConfig: effE3, Probe: probeE3, Candidate: CandidateWorktree})
	if err != nil || ccBiz.InputDigest == cc1.InputDigest {
		t.Fatalf("business edit must change no-module verify digest: before=%q after=%q err=%v", cc1.InputDigest, ccBiz.InputDigest, err)
	}

	// Paired in-place recovery: follow guidance in .mdf/config.yaml -> real command executes & passes!
	writeFileRel(t, dirEmpty, ".mdf/config.yaml", "trunk: v4\nmodules:\n  root:\n    path: .\n    test_cmd: \"true\"\n")
	repoE4, effE4, probeE4 := probeAndOpts(t, dirEmpty)
	repRec, err := Run(context.Background(), Options{Repo: repoE4, EffectiveConfig: effE4, Probe: probeE4})
	if err != nil || !repRec.OK || repRec.DispatchedCommands != 1 || len(repRec.Modules) != 1 || !repRec.Modules[0].CacheGranted {
		t.Fatalf("in-place recovery after configuring .mdf/config.yaml failed: err=%v rep=%+v", err, repRec)
	}
}

func TestGitVerifyDocsAndThinEntryZeroDispatch(t *testing.T) {
	t.Parallel()
	cfgYAML := "trunk: v4\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"false\"\n"
	dir := initTwoModRepo(t, cfgYAML)
	writeFileRel(t, dir, "docs/guide.md", "# guide\n")
	writeFileRel(t, dir, "CHANGELOG.md", "# log\n")
	writeFileRel(t, dir, "changes/a.md", "# change\n")
	writeFileRel(t, dir, "AGENTS.md", "# agents\n")
	writeFileRel(t, dir, "sub/AGENTS.md", "# sub agents\n")
	writeFileRel(t, dir, ".agents/skills/mdf/SKILL.md", "# thin\n")

	before := testutil.SnapshotDir(t, dir)
	repo, eff, probe := probeAndOpts(t, dir)
	runner := &mockRunner{}
	rep, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe, Runner: runner,
	})
	if err != nil || !rep.OK || !rep.EmptyScope || rep.DispatchedCommands != 0 || len(runner.Calls()) != 0 {
		t.Fatalf("docs/thin-entry must zero-dispatch pass: err=%v rep=%+v calls=%d", err, rep, len(runner.Calls()))
	}
	testutil.AssertRepoUnchanged(t, dir, before)
}

func TestGitVerifyExtraInputsLocalRecompute(t *testing.T) {
	t.Parallel()
	cfgYAML := `trunk: v4
modules:
  a:
    path: pkg/a
    extra_inputs:
      - docs/spec.md
    test_cmd: "echo a"
  b:
    path: pkg/b
    depends_on: [a]
    test_cmd: "echo b"
  c:
    path: pkg/c
    test_cmd: "echo c"
`
	dir := initTwoModRepo(t, cfgYAML)
	runGit(t, dir, "checkout", "v4")
	writeFileRel(t, dir, "pkg/c/c.go", "package c\n")
	runGit(t, dir, "add", "pkg/c/c.go")
	runGit(t, dir, "commit", "-m", "add c")
	runGit(t, dir, "checkout", "-B", "feat/test", "v4")

	// 1) COLD cache: modify ONLY docs/spec.md (extra_inputs of module a).
	//    Plan and execution must select and dispatch ONLY module a (never reverse dependent b).
	writeFileRel(t, dir, "docs/spec.md", "v2\n")
	repoCold, effCold, probeCold := probeAndOpts(t, dir)
	planCold, err := Plan(Options{Repo: repoCold, EffectiveConfig: effCold, Probe: probeCold})
	if err != nil || !planCold.OK || strings.Join(planCold.RequiredModules, ",") != "a" || len(planCold.Waves) != 1 || strings.Join(planCold.Waves[0], ",") != "a" {
		t.Fatalf("cold extra_inputs plan must select only [a], got err=%v plan=%+v", err, planCold)
	}
	rCold := &mockRunner{}
	repCold, err := Run(context.Background(), Options{
		Repo: repoCold, EffectiveConfig: effCold, Probe: probeCold, Runner: rCold,
	})
	if err != nil || !repCold.OK || repCold.DispatchedCommands != 1 || len(rCold.Calls()) != 1 ||
		strings.Join(repCold.RequiredModules, ",") != "a" || len(repCold.Modules) != 1 || repCold.Modules[0].Name != "a" || repCold.Modules[0].Status != "passed" {
		t.Fatalf("cold extra_inputs run must dispatch only a, got err=%v rep=%+v calls=%v", err, repCold, rCold.Calls())
	}
	// Immediate hot re-run hits cache with 0 dispatches and stays scoped to [a].
	rColdHot := &mockRunner{}
	repColdHot, err := Run(context.Background(), Options{
		Repo: repoCold, EffectiveConfig: effCold, Probe: probeCold, Runner: rColdHot,
	})
	if err != nil || !repColdHot.OK || repColdHot.DispatchedCommands != 0 || len(rColdHot.Calls()) != 0 ||
		strings.Join(repColdHot.RequiredModules, ",") != "a" || len(repColdHot.Modules) != 1 || repColdHot.Modules[0].Status != "cached" {
		t.Fatalf("hot extra_inputs rerun must hit cache for [a] only, got err=%v rep=%+v calls=%d", err, repColdHot, len(rColdHot.Calls()))
	}

	// 2) HOT cache (pre-warmed full verify for a, b, c): edit docs/spec.md again -> still selects & dispatches ONLY a!
	rWarm := &mockRunner{}
	repWarm, err := Run(context.Background(), Options{
		Repo: repoCold, EffectiveConfig: effCold, Probe: probeCold, Full: true, NoCache: true, Runner: rWarm,
	})
	if err != nil || !repWarm.OK || len(rWarm.Calls()) != 3 {
		t.Fatalf("warm full failed: err=%v rep=%+v calls=%d", err, repWarm, len(rWarm.Calls()))
	}
	writeFileRel(t, dir, "docs/spec.md", "v3\n")
	repo2, eff2, probe2 := probeAndOpts(t, dir)
	planHot, err := Plan(Options{Repo: repo2, EffectiveConfig: eff2, Probe: probe2})
	if err != nil || !planHot.OK || strings.Join(planHot.RequiredModules, ",") != "a" {
		t.Fatalf("hot extra_inputs plan must select only [a], got err=%v plan=%+v", err, planHot)
	}
	rInc := &mockRunner{}
	repInc, err := Run(context.Background(), Options{
		Repo: repo2, EffectiveConfig: eff2, Probe: probe2, Runner: rInc,
	})
	if err != nil || !repInc.OK || repInc.DispatchedCommands != 1 || len(rInc.Calls()) != 1 ||
		strings.Join(repInc.RequiredModules, ",") != "a" || len(repInc.Modules) != 1 || repInc.Modules[0].Name != "a" || repInc.Modules[0].Status != "passed" {
		t.Fatalf("hot extra_inputs run must dispatch only a, got err=%v rep=%+v calls=%v", err, repInc, rInc.Calls())
	}

	// 3) Contrast: normal source edit in pkg/a/a.go preserves reverse dependency closure [a, b] (2 dispatches).
	writeFileRel(t, dir, "pkg/a/a.go", "package a\nvar X = 2\n")
	repo3, eff3, probe3 := probeAndOpts(t, dir)
	rSrc := &mockRunner{}
	repSrc, err := Run(context.Background(), Options{
		Repo: repo3, EffectiveConfig: eff3, Probe: probe3, Runner: rSrc,
	})
	if err != nil || !repSrc.OK || strings.Join(repSrc.RequiredModules, ",") != "a,b" || repSrc.DispatchedCommands != 2 || len(rSrc.Calls()) != 2 {
		t.Fatalf("source edit in a must still trigger [a b] with 2 dispatches, got err=%v rep=%+v calls=%d", err, repSrc, len(rSrc.Calls()))
	}
}

func TestGitVerifyIsolatedEditsKeepHotCacheAcrossRootAndNested(t *testing.T) {
	t.Parallel()
	isolatedPaths := []string{
		"docs/spec.md",
		"changes/unreleased/n.md",
		"AGENTS.md",
		"pkg/a/AGENTS.md",
		"CHANGELOG.md",
		".agents/skills/mdf/SKILL.md",
	}
	cases := []struct {
		name         string
		cfg          string
		wantColdDisp int
	}{
		{
			name:         "root",
			cfg:          "trunk: v4\nmodules:\n  a:\n    path: .\n    test_cmd: \"echo a\"\n",
			wantColdDisp: 1,
		},
		{
			name:         "nested_with_dependent",
			cfg:          "trunk: v4\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"echo a\"\n  b:\n    path: pkg/b\n    depends_on: [a]\n    test_cmd: \"echo b\"\n",
			wantColdDisp: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := initTwoModRepo(t, tc.cfg)
			writeFileRel(t, dir, "pkg/a/a.go", "package a\nvar A = 1\n")
			runGit(t, dir, "add", "pkg/a/a.go")
			runGit(t, dir, "commit", "-m", "feat: edit a")

			repo, eff, probe := probeAndOpts(t, dir)
			rCold := &mockRunner{}
			repCold, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Runner: rCold})
			if err != nil || !repCold.OK || repCold.DispatchedCommands != tc.wantColdDisp {
				t.Fatalf("cold run failed: err=%v rep=%+v", err, repCold)
			}
			for _, rel := range isolatedPaths {
				writeFileRel(t, dir, rel, "# "+rel+"\n")
				repoI, effI, probeI := probeAndOpts(t, dir)
				rHot := &mockRunner{}
				repHot, err := Run(context.Background(), Options{Repo: repoI, EffectiveConfig: effI, Probe: probeI, Runner: rHot})
				if err != nil || !repHot.OK || repHot.DispatchedCommands != 0 || len(rHot.Calls()) != 0 {
					t.Fatalf("isolated edit %q busted cache for %s: err=%v rep=%+v calls=%d", rel, tc.name, err, repHot, len(rHot.Calls()))
				}
			}
		})
	}
}

func TestGitVerifyInFlightMutationSkipsCache(t *testing.T) {
	t.Parallel()
	cfgYAML := "trunk: v4\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n"
	dir := initTwoModRepo(t, cfgYAML)
	writeFileRel(t, dir, "pkg/a/a.go", "package a\n// v2\n")

	// Run 1: test command mutates pkg/a/a.go and reverts content with newer mtime -> exit 0, but cache MUST be denied!
	repo1, eff1, probe1 := probeAndOpts(t, dir)
	mutRunner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
		p := filepath.Join(dir, "pkg", "a", "a.go")
		_ = os.WriteFile(p, []byte("package a\n// mutated\n"), 0o644)
		_ = os.WriteFile(p, []byte("package a\n// v2\n"), 0o644)
		future := time.Now().Add(2 * time.Second)
		_ = os.Chtimes(p, future, future)
		return CommandResult{ExitCode: 0}, nil
	}}
	rep1, err := Run(context.Background(), Options{Repo: repo1, EffectiveConfig: eff1, Probe: probe1, Runner: mutRunner})
	if err != nil || !rep1.OK {
		t.Fatalf("run 1 failed: err=%v rep=%+v", err, rep1)
	}
	if rep1.Modules[0].CacheGranted || rep1.Modules[0].CacheDenyReason != "input_changed_during_run" {
		t.Fatalf("expected input_changed_during_run cache deny, got %+v", rep1.Modules[0])
	}

	// Run 2: stable run -> must execute (not cached) and grant cache.
	repo2, eff2, probe2 := probeAndOpts(t, dir)
	r2 := &mockRunner{}
	rep2, err := Run(context.Background(), Options{Repo: repo2, EffectiveConfig: eff2, Probe: probe2, Runner: r2})
	if err != nil || !rep2.OK || len(r2.Calls()) != 1 || !rep2.Modules[0].CacheGranted {
		t.Fatalf("run 2 should execute and cache: err=%v calls=%d mod=%+v", err, len(r2.Calls()), rep2.Modules[0])
	}

	// Run 3: stable run -> hits cache with 0 dispatches!
	repo3, eff3, probe3 := probeAndOpts(t, dir)
	r3 := &mockRunner{}
	rep3, err := Run(context.Background(), Options{Repo: repo3, EffectiveConfig: eff3, Probe: probe3, Runner: r3})
	if err != nil || !rep3.OK || len(r3.Calls()) != 0 || !rep3.Modules[0].CacheHit {
		t.Fatalf("run 3 should hit cache: err=%v calls=%d mod=%+v", err, len(r3.Calls()), rep3.Modules[0])
	}
}

func TestGitVerifyHeadCandidateRealGit(t *testing.T) {
	t.Parallel()
	cfgYAML := "trunk: v4\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n  b:\n    path: pkg/b\n    test_cmd: \"true\"\n"
	dir := initTwoModRepo(t, cfgYAML)
	writeFileRel(t, dir, "pkg/a/a.go", "package a\n// committed\n")
	runGit(t, dir, "add", "pkg/a/a.go")
	runGit(t, dir, "commit", "-m", "commit a")

	// Dirty unrelated module b in W; verify --candidate head on a should succeed & cache H.
	writeFileRel(t, dir, "pkg/b/b.go", "package b\n// dirty b\n")
	repo1, eff1, probe1 := probeAndOpts(t, dir)
	r1 := &mockRunner{}
	rep1, err := Run(context.Background(), Options{
		Repo: repo1, EffectiveConfig: eff1, Probe: probe1, Candidate: CandidateHead, Runner: r1,
	})
	if err != nil || !rep1.OK || len(r1.Calls()) != 1 || !rep1.Modules[0].CacheGranted {
		t.Fatalf("candidate head with clean module a should pass & cache: err=%v calls=%d rep=%+v", err, len(r1.Calls()), rep1)
	}

	// Now dirty module a in W too: because H is already cached, --candidate head MUST still 0ms hit cache!
	writeFileRel(t, dir, "pkg/a/a.go", "package a\n// dirty a\n")
	repo2, eff2, probe2 := probeAndOpts(t, dir)
	r2 := &mockRunner{}
	rep2, err := Run(context.Background(), Options{
		Repo: repo2, EffectiveConfig: eff2, Probe: probe2, Candidate: CandidateHead, Runner: r2,
	})
	if err != nil || !rep2.OK || len(r2.Calls()) != 0 || !rep2.Modules[0].CacheHit {
		t.Fatalf("cached candidate head must 0ms hit despite dirty W: err=%v calls=%d rep=%+v", err, len(r2.Calls()), rep2)
	}

	// With --no-cache and dirty a in W, --candidate head MUST refuse spoofing!
	r3 := &mockRunner{}
	rep3, err := Run(context.Background(), Options{
		Repo: repo2, EffectiveConfig: eff2, Probe: probe2, Candidate: CandidateHead, NoCache: true, Runner: r3,
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if rep3.Reason != "worktree_diverged_from_head" || len(r3.Calls()) != 0 {
		t.Fatalf("expected worktree_diverged_from_head: rep=%+v calls=%d", rep3, len(r3.Calls()))
	}

	// Corrupted HEAD .mdf/config.yaml while W has valid config -> ERR_CONFIG_INVALID (H2).
	writeFileRel(t, dir, ".mdf/config.yaml", "modules:\n  a:\n    path: pkg/a\n    coverage_min: NaN\n")
	runGit(t, dir, "add", ".mdf/config.yaml")
	runGit(t, dir, "commit", "-m", "commit corrupted config")
	writeFileRel(t, dir, ".mdf/config.yaml", cfgYAML)
	repo4, eff4, probe4 := probeAndOpts(t, dir)
	_, err = Run(context.Background(), Options{
		Repo: repo4, EffectiveConfig: eff4, Probe: probe4, Candidate: CandidateHead, Runner: &mockRunner{},
	})
	testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
}

func TestGitVerifySynthGitCallBudgetAndReleaseBench(t *testing.T) {
	isolateUserCfg(t)
	dir := t.TempDir()
	testutil.BuildSynthRepo(t, dir, 5, 10)
	// Add a module definition for m000 so verify has a target module.
	writeFileRel(t, dir, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nmodules:\n  m000:\n    path: pkg/m000\n    test_cmd: \"true\"\n")
	runGit(t, dir, "add", ".mdf/config.yaml")
	runGit(t, dir, "commit", "-m", "add module m000")

	// Warm cache once.
	repo, eff, probe := probeAndOpts(t, dir)
	if _, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe}); err != nil {
		t.Fatalf("warm cache failed: %v", err)
	}

	counter := testutil.NewGitCallCounter(t)
	before := testutil.SnapshotDir(t, dir)
	counter.WithPATH(t, func() {
		r, e, p := probeAndOpts(t, dir)
		rep, err := Run(context.Background(), Options{Repo: r, EffectiveConfig: e, Probe: p})
		if err != nil || !rep.OK || rep.DispatchedCommands != 0 {
			t.Fatalf("hot cache verify failed: err=%v rep=%+v", err, rep)
		}
	})
	calls := counter.ReadAndReset()
	if len(calls) > 8 {
		t.Fatalf("hot-cache verify spawned %d git calls (>8): %v", len(calls), calls)
	}
	testutil.AssertRepoUnchanged(t, dir, before)
}

func TestGitVerifyMixedNoCommandPairedRecovery(t *testing.T) {
	t.Parallel()
	cfgMix := "trunk: v4\nmerge_mode: local\nsource_roots:\n  - pkg\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n  b:\n    path: pkg/b\n"
	cfgFixed := cfgMix + "    test_cmd: \"true\"\n"
	dir := initTwoModRepo(t, cfgMix)

	// Empty-scope control on mixed repo: isolated doc change still 0ms silent pass.
	writeFileRel(t, dir, "docs/spec.md", "v2\n")
	beforeEmpty := testutil.SnapshotDir(t, dir)
	repo0, eff0, probe0 := probeAndOpts(t, dir)
	repEmpty, err := Run(context.Background(), Options{Repo: repo0, EffectiveConfig: eff0, Probe: probe0, Runner: &mockRunner{}})
	if err != nil || !repEmpty.OK || !repEmpty.EmptyScope || repEmpty.DispatchedCommands != 0 {
		t.Fatalf("empty scope on mixed repo failed: err=%v rep=%+v", err, repEmpty)
	}
	testutil.AssertRepoUnchanged(t, dir, beforeEmpty)

	// Edit both independent A (has cmd) and B (no cmd).
	writeFileRel(t, dir, "pkg/a/a.go", "package a\nvar A = 1\n")
	writeFileRel(t, dir, "pkg/b/b.go", "package b\nvar B = 1\n")
	runGit(t, dir, "add", "pkg/a/a.go", "pkg/b/b.go")
	runGit(t, dir, "commit", "-m", "edit a and b")

	// 1) Run 1: A runs once & caches; B fails ERR_VERIFY_FAILED with config guidance and is NOT cached.
	repo1, eff1, probe1 := probeAndOpts(t, dir)
	r1 := &mockRunner{}
	rep1, err := Run(context.Background(), Options{Repo: repo1, EffectiveConfig: eff1, Probe: probe1, Runner: r1})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if rep1.Reason != "no_runnable_verify_commands" || rep1.DispatchedCommands != 1 || len(r1.Calls()) != 1 || !strings.Contains(err.Error(), "modules: b") {
		t.Fatalf("mixed run 1 unexpected: err=%v rep=%+v calls=%d", err, rep1, len(r1.Calls()))
	}

	// 2) Run 2: A hits cache (0 dispatches), B still fails with ZERO repo writes (#103)!
	before2 := testutil.SnapshotDir(t, dir)
	r2 := &mockRunner{}
	rep2, err := Run(context.Background(), Options{Repo: repo1, EffectiveConfig: eff1, Probe: probe1, Runner: r2})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if rep2.DispatchedCommands != 0 || len(r2.Calls()) != 0 {
		t.Fatalf("mixed run 2 must reuse A cache with 0 dispatches: rep=%+v calls=%d", rep2, len(r2.Calls()))
	}
	testutil.AssertRepoUnchanged(t, dir, before2)

	// 3) Paired in-place recovery: add b.test_cmd -> A stays cached, only B runs once, then both cached!
	writeFileRel(t, dir, ".mdf/config.yaml", cfgFixed)
	repo3, eff3, probe3 := probeAndOpts(t, dir)
	r3 := &mockRunner{}
	rep3, err := Run(context.Background(), Options{Repo: repo3, EffectiveConfig: eff3, Probe: probe3, Runner: r3})
	if err != nil || !rep3.OK || rep3.DispatchedCommands != 1 || len(r3.Calls()) != 1 {
		t.Fatalf("in-place recovery should hit A cache and run only B: err=%v rep=%+v calls=%d", err, rep3, len(r3.Calls()))
	}
	r4 := &mockRunner{}
	rep4, err := Run(context.Background(), Options{Repo: repo3, EffectiveConfig: eff3, Probe: probe3, Runner: r4})
	if err != nil || !rep4.OK || rep4.DispatchedCommands != 0 || len(r4.Calls()) != 0 {
		t.Fatalf("post-recovery hot verify should hit both caches: err=%v rep=%+v calls=%d", err, rep4, len(r4.Calls()))
	}
}

func TestGitVerifyCoverageInvalidReportOverwritesGreenCacheAndRecovers(t *testing.T) {
	t.Parallel()
	cfgYAML := "trunk: v4\nmerge_mode: local\nmodules:\n  a:\n    path: pkg/a\n    coverage_cmd: \"echo cov\"\n    coverage_min: 80\n"
	dir := initTwoModRepo(t, cfgYAML)
	writeFileRel(t, dir, "pkg/a/a.go", "package a\nvar A = 1\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "change a")
	repo, eff, probe := probeAndOpts(t, dir)

	goodLCOV := "SF:a.go\nLF:1\nLH:1\nend_of_record\n"
	repairedLCOV := "SF:a.go\nLF:10\nLH:8\nend_of_record\n"

	cases := []struct {
		name       string
		payload    string
		wantReason string
		wantHasCov bool
		wantPct    float64
	}{
		{"lcov_unterminated", goodLCOV + "SF:b.go\nLF:999\n", "coverage_missing", false, 0},
		{"xml_start_only", `<coverage line-rate="1">`, "coverage_missing", false, 0},
		{"go_total_contradict", "total: (statements) 100%\ntotal: (statements) 20%\n", "coverage_missing", false, 0},
		{"unrecognized_junk", "junk", "coverage_missing", false, 0},
		{"below_threshold_79_99", "total: (statements) 79.99%\n", "coverage_below_threshold", true, 79.99},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := goodLCOV
			calls := 0
			runner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				calls++
				p, _ := envLookup(spec.Env, "MDF_COVERAGE_OUT")
				_ = os.WriteFile(p, []byte(payload), 0o644)
				return CommandResult{ExitCode: 0}, nil
			}}
			runOpts := func(noCache bool) Options {
				return Options{Repo: repo, EffectiveConfig: eff, Probe: probe, NoCache: noCache, Runner: runner}
			}

			// 1. Prime 100% green cache and confirm warm hit (external calls 1 -> 0).
			rep1, err := Run(context.Background(), runOpts(true))
			if err != nil || !rep1.OK || !rep1.Modules[0].CacheGranted || rep1.Modules[0].CoveragePct != 100 || calls != 1 {
				t.Fatalf("prime failed: err=%v calls=%d mod=%+v", err, calls, rep1.Modules[0])
			}
			rep2, err := Run(context.Background(), runOpts(false))
			if err != nil || !rep2.OK || rep2.Modules[0].Status != "cached" || calls != 1 {
				t.Fatalf("warm hit failed: err=%v calls=%d mod=%+v", err, calls, rep2.Modules[0])
			}

			// 2. Invalid/below-threshold report must reject and overwrite old green cache (no stale green reuse).
			payload = tc.payload
			bad1, err := Run(context.Background(), runOpts(true))
			testutil.AssertErrCode(t, err, ErrVerifyFailed)
			m1 := bad1.Modules[0]
			if m1.Status != "failed" || m1.FailedStep != "coverage" || m1.Reason != tc.wantReason || m1.HasCoverage != tc.wantHasCov || math.Abs(m1.CoveragePct-tc.wantPct) > 1e-6 || m1.CacheGranted || calls != 2 {
				t.Fatalf("invalid run 1 unexpected: calls=%d mod=%+v", calls, m1)
			}
			cacheAfter, _, _, cErr := readVerifyCache(repo.CommonDir, "feat-test")
			if cErr != nil || cacheAfter.Modules["a"].Status != "failed" || cacheAfter.Modules["a"].HasCoverage != tc.wantHasCov {
				t.Fatalf("old green cache not overwritten: err=%v entry=%+v", cErr, cacheAfter.Modules["a"])
			}

			// 3. Subsequent ordinary verify must miss (status_failed), re-dispatch (+1), and reject again.
			bad2, err := Run(context.Background(), runOpts(false))
			testutil.AssertErrCode(t, err, ErrVerifyFailed)
			m2 := bad2.Modules[0]
			if m2.CacheHit || m2.CacheMissReason != "status_failed" || m2.Status != "failed" || m2.Reason != tc.wantReason || calls != 3 {
				t.Fatalf("invalid run 2 reused stale cache or wrong reason: calls=%d mod=%+v", calls, m2)
			}

			// 4. Repair in-place to exact 80% LCOV -> recovers (+1) and caches (+0).
			payload = repairedLCOV
			ok1, err := Run(context.Background(), runOpts(false))
			if err != nil || !ok1.OK || ok1.Modules[0].Status != "passed" || ok1.Modules[0].CoveragePct != 80 || !ok1.Modules[0].CacheGranted || calls != 4 {
				t.Fatalf("in-place recovery failed: err=%v calls=%d mod=%+v", err, calls, ok1.Modules[0])
			}
			ok2, err := Run(context.Background(), runOpts(false))
			if err != nil || !ok2.OK || ok2.Modules[0].Status != "cached" || ok2.Modules[0].CoveragePct != 80 || calls != 4 {
				t.Fatalf("post-recovery warm hit failed: err=%v calls=%d mod=%+v", err, calls, ok2.Modules[0])
			}
		})
	}
}

func TestGitVerifyReleaseTierStress(t *testing.T) {
	t.Parallel()
	testutil.RequireReleaseTier(t)
	dir := t.TempDir()
	testutil.BuildSynthRepo(t, dir, 100, 100)
	writeFileRel(t, dir, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nmodules:\n  m000:\n    path: pkg/m000\n    test_cmd: \"true\"\n")
	runGit(t, dir, "add", ".mdf/config.yaml")
	runGit(t, dir, "commit", "-m", "register m000")

	repo, eff, probe := probeAndOpts(t, dir)
	if _, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe}); err != nil {
		t.Fatalf("warm 10k cache: %v", err)
	}
	for i := 0; i < 10; i++ {
		r, e, p := probeAndOpts(t, dir)
		rep, err := Run(context.Background(), Options{Repo: r, EffectiveConfig: e, Probe: p})
		if err != nil || !rep.OK || rep.DispatchedCommands != 0 {
			t.Fatalf("iter %d failed: err=%v rep=%+v", i, err, rep)
		}
	}
}
