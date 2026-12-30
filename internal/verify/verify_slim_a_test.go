package verify

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestSlimARerunJUnitFailureClearsCovOnlyLow(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		isRepo  bool
		cfgYAML string
	}{
		{
			name:   "module",
			isRepo: false,
			cfgYAML: `trunk: v4
merge_mode: pr
modules:
  a:
    path: pkg/a
    test_cmd: "run-single $MDF_COVERAGE_OUT"
    coverage_targets:
      lines: 90
    release:
      coverage_targets:
        lines: 80
`,
		},
		{
			name:   "repo",
			isRepo: true,
			cfgYAML: `trunk: v4
merge_mode: pr
verification:
  test_cmd: "run-single $MDF_COVERAGE_OUT"
  coverage_targets:
    lines: 90
  release:
    coverage_targets:
      lines: 80
modules:
  a:
    path: pkg/a
`,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := testutil.InitTempGitRepo(t)
			runGitIn172(t, dir, "rm", "-f", "README.md")
			writeFileRel(t, dir, ".mdf/config.yaml", tc.cfgYAML)
			writeFileRel(t, dir, "pkg/a/a.go", "package a\n")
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
			eff := config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}
			probe, err := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})
			if err != nil {
				t.Fatal(err)
			}
			slug := deriveVerifySlug(probe)
			logDir := t.TempDir()

			tick := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
			nowFn := func() time.Time {
				tick = tick.Add(time.Second)
				return tick
			}

			covVal := 85
			junitFail := false
			stdoutMsg := "initial stdout"
			runner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				if p, ok := envLookup(spec.Env, "MDF_COVERAGE_OUT"); ok && p != "" {
					_ = os.WriteFile(p, []byte(fmt.Sprintf(`{"metrics":{"lines":{"covered":%d,"total":100}}}`, covVal)), 0o600)
				}
				if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
					if junitFail {
						_ = os.WriteFile(p, []byte(`<testsuite name="pkg/a" tests="1" failures="1" errors="0"><testcase classname="pkg/a" name="TestA"><failure message="boom"/></testcase></testsuite>`), 0o600)
					} else {
						_ = os.WriteFile(p, []byte(`<testsuite name="pkg/a" tests="1" failures="0" errors="0"><testcase classname="pkg/a" name="TestA"/></testsuite>`), 0o600)
					}
				}
				return CommandResult{ExitCode: 0, Stdout: []byte(stdoutMsg)}, nil
			}}

			// 1) Pre-populate release green at same digest (85% >= 80%) to verify opposite-slot sync too.
			relPass, err := Run(context.Background(), Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true,
				PersistFailureLogs: true, FailureLogDir: logDir, Runner: runner, Now: nowFn,
			})
			if err != nil || !relPass.OK {
				t.Fatalf("seed release pass at 85%% failed: rep=%+v err=%v", relPass, err)
			}

			// 2) Daily/smoke verify at 85% < 90% fails ONLY low coverage (CovOnlyLow=true).
			stdoutMsg = "smoke low-cov log"
			_, err = Run(context.Background(), Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe, Full: true,
				PersistFailureLogs: true, FailureLogDir: logDir, Runner: runner, Now: nowFn,
			})
			testutil.AssertErrCode(t, err, ErrVerifyFailed)
			c1, _, _, err := readVerifyCache(repo.CommonDir, slug)
			if err != nil {
				t.Fatal(err)
			}
			var e1 ModuleCacheEntry
			if tc.isRepo {
				e1 = *c1.Repo
			} else {
				e1 = c1.Modules["a"]
			}
			if !e1.CovOnlyLow || e1.Status != "failed" || e1.FailedStep != "coverage" {
				t.Fatalf("expected CovOnlyLow=true coverage failure, got %+v", e1)
			}
			// Seed an original LogPath on both slots to assert rerun failure preserves original logs.
			origSmokeLog := filepath.Join(logDir, "orig-smoke.log")
			origRelLog := filepath.Join(logDir, "orig-rel.log")
			if err := updateVerifyCache(repo.CommonDir, slug, func(c *VerifyCache) {
				if tc.isRepo {
					c.Repo.LogPath = origSmokeLog
					c.ReleaseRepo.LogPath = origRelLog
				} else {
					m := c.Modules["a"]
					m.LogPath = origSmokeLog
					c.Modules["a"] = m
					rm := c.ReleaseModules["a"]
					rm.LogPath = origRelLog
					c.ReleaseModules["a"] = rm
				}
			}); err != nil {
				t.Fatal(err)
			}
			// Release cache should still pass via CovOnlyLow projection.
			ccRelBefore, err := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true})
			if err != nil || !ccRelBefore.AllCached {
				t.Fatalf("release 80%% should pass on 85%% CovOnlyLow before rerun failure: cc=%+v err=%v", ccRelBefore, err)
			}

			// 3) Same-input --rerun-failed exits 0 BUT writes JUnit failure.
			junitFail = true
			stdoutMsg = "rerun junit fail log"
			repRerun, err := Run(context.Background(), Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe, RerunFailed: true,
				PersistFailureLogs: true, FailureLogDir: logDir, Runner: runner, Now: nowFn,
			})
			testutil.AssertErrCode(t, err, ErrVerifyFailed)
			if repRerun.Reason != "junit_report_failed" {
				t.Fatalf("expected junit_report_failed, got %+v", repRerun)
			}
			c2, _, _, err := readVerifyCache(repo.CommonDir, slug)
			if err != nil {
				t.Fatal(err)
			}
			var e2, rel2 ModuleCacheEntry
			if tc.isRepo {
				e2 = *c2.Repo
				rel2 = *c2.ReleaseRepo
			} else {
				e2 = c2.Modules["a"]
				rel2 = c2.ReleaseModules["a"]
			}
			if e2.CovOnlyLow || e2.Status != "failed" || e2.FailedStep != "test" {
				t.Fatalf("rerun JUnit failure must clear CovOnlyLow and set FailedStep=test, got %+v", e2)
			}
			if e2.LogPath != origSmokeLog {
				t.Fatalf("original LogPath must be preserved: got %q want %q", e2.LogPath, origSmokeLog)
			}
			if e2.LastRerun == nil || e2.LastRerun.Status != "failed" || e2.LastRerun.LogPath == "" {
				t.Fatalf("expected LastRerun failed with log path, got %+v", e2.LastRerun)
			}
			if rel2.CovOnlyLow || rel2.Status != "failed" || rel2.FailedStep != "test" {
				t.Fatalf("same-digest release slot must be marked failed with CovOnlyLow=false, got %+v", rel2)
			}
			if rel2.LogPath != origRelLog {
				t.Fatalf("release slot original LogPath must be preserved: got %q want %q", rel2.LogPath, origRelLog)
			}
			// Release cache MUST NOT report false green!
			ccRelAfter, err := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true})
			if err != nil || ccRelAfter.AllCached {
				t.Fatalf("release CheckCache must NOT stay green after rerun JUnit failure: cc=%+v err=%v", ccRelAfter, err)
			}

			// 4) Passing diagnostic --rerun-failed updates LastRerun only and NEVER promotes to green.
			junitFail = false
			stdoutMsg = "rerun diag pass"
			repDiag, err := Run(context.Background(), Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe, RerunFailed: true,
				PersistFailureLogs: true, FailureLogDir: logDir, Runner: runner, Now: nowFn,
			})
			if err != nil || !repDiag.OK {
				t.Fatalf("diagnostic rerun pass failed: rep=%+v err=%v", repDiag, err)
			}
			c3, _, _, err := readVerifyCache(repo.CommonDir, slug)
			if err != nil {
				t.Fatal(err)
			}
			var e3 ModuleCacheEntry
			if tc.isRepo {
				e3 = *c3.Repo
			} else {
				e3 = c3.Modules["a"]
			}
			if e3.Status != "failed" || e3.CovOnlyLow || e3.LastRerun == nil || e3.LastRerun.Status != "passed" {
				t.Fatalf("diagnostic pass must keep Status=failed, CovOnlyLow=false, LastRerun=passed: %+v", e3)
			}
			ccRelDiag, err := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true})
			if err != nil || ccRelDiag.AllCached {
				t.Fatalf("diagnostic rerun pass must NOT promote release cache: cc=%+v err=%v", ccRelDiag, err)
			}

			// 5) Full re-verify recovers both daily and release.
			covVal = 95
			repRec, err := Run(context.Background(), Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe, Full: true,
				Runner: runner, Now: nowFn,
			})
			if err != nil || !repRec.OK {
				t.Fatalf("full recovery verify failed: rep=%+v err=%v", repRec, err)
			}
			if ccD, _ := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Full: true}); !ccD.AllCached {
				t.Fatalf("daily cache must recover after full verify: %+v", ccD)
			}
			if ccR, _ := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true}); !ccR.AllCached {
				t.Fatalf("release cache must recover after full verify: %+v", ccR)
			}
		})
	}
}

func TestSlimACheckRecordedTestsCrossTier(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		cfgYAML string
	}{
		{
			name: "module",
			cfgYAML: `trunk: v4
merge_mode: pr
modules:
  app:
    path: pkg/app
    test_cmd: "echo test"
`,
		},
		{
			name: "repo",
			cfgYAML: `trunk: v4
merge_mode: pr
verification:
  test_cmd: "echo repo-test"
modules:
  app:
    path: pkg/app
`,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := testutil.InitTempGitRepo(t)
			runGitIn172(t, dir, "rm", "-f", "README.md")
			writeFileRel(t, dir, ".mdf/config.yaml", tc.cfgYAML)
			writeFileRel(t, dir, "pkg/app/app.go", "package app\n")
			runGitIn172(t, dir, "branch", "-M", "v4")
			runGitIn172(t, dir, "add", ".")
			runGitIn172(t, dir, "commit", "-m", "base")
			runGitIn172(t, dir, "checkout", "-b", "feat/rel-req")
			writeFileRel(t, dir, "pkg/app/app.go", "package app\n// change\n")
			runGitIn172(t, dir, "add", ".")
			runGitIn172(t, dir, "commit", "-m", "change")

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

			tick := time.Date(2026, 12, 30, 11, 0, 0, 0, time.UTC)
			nowFn := func() time.Time {
				tick = tick.Add(time.Second)
				return tick
			}
			exitCode := 0
			runner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
					_ = os.WriteFile(p, []byte(`<testsuite name="pkg/app" tests="1" failures="0" errors="0"><testcase classname="pkg/app" name="TestReq"/></testsuite>`), 0o600)
				}
				return CommandResult{ExitCode: exitCode}, nil
			}}

			req := map[string][]string{"app": {"TestReq"}}
			// 1) Run verify --release --require-test app:TestReq (writes Release* slot only).
			repRel, err := Run(context.Background(), Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true,
				RequiredTests: req, Runner: runner, Now: nowFn,
			})
			if err != nil || !repRel.OK {
				t.Fatalf("verify --release failed: rep=%+v err=%v", repRel, err)
			}
			// 2) Normal verify hits cache (0 dispatches) and CheckCache reports AllCached.
			repDaily, err := Run(context.Background(), Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe, Runner: runner, Now: nowFn,
			})
			if err != nil || !repDaily.OK || repDaily.DispatchedCommands != 0 {
				t.Fatalf("normal verify should hit release cache: rep=%+v err=%v", repDaily, err)
			}
			cc, err := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateHead, RequiredTests: req})
			if err != nil || !cc.AllCached {
				t.Fatalf("CheckCache should hit release cache: cc=%+v err=%v", cc, err)
			}
			// 3) CheckRecordedTests MUST also reuse selectCacheEntry and return TestReq=passed!
			rec, err := CheckRecordedTests(Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateHead, RequiredTests: req,
			})
			if err != nil || rec["app"]["TestReq"] != "passed" {
				t.Fatalf("CheckRecordedTests must reuse release slot via selectCacheEntry: rec=%+v err=%v", rec, err)
			}

			// 4) Negative (#103 read-only): unrecorded test name must not match and must leave repo unchanged.
			snap := testutil.SnapshotDir(t, dir)
			recWrong, err := CheckRecordedTests(Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateHead, RequiredTests: map[string][]string{"app": {"TestOther"}},
			})
			if err != nil || len(recWrong) != 0 {
				t.Fatalf("wrong test name must not match: rec=%+v err=%v", recWrong, err)
			}
			testutil.AssertRepoUnchanged(t, dir, snap)

			// 5) Negative: newer failure in daily slot must prevent reuse!
			exitCode = 5
			repFail, err := Run(context.Background(), Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe, NoCache: true, Runner: runner, Now: nowFn,
			})
			testutil.AssertErrCode(t, err, ErrVerifyFailed)
			if repFail.DispatchedCommands != 1 {
				t.Fatalf("expected 1 dispatched command on failing run, got %+v", repFail)
			}
			if tc.name == "repo" {
				if repFail.RepoVerification == nil || repFail.RepoVerification.Reason != "test_failed" {
					t.Fatalf("expected repo test_failed, got %+v", repFail.RepoVerification)
				}
			} else if len(repFail.Modules) != 1 || repFail.Modules[0].Reason != "test_failed" {
				t.Fatalf("expected module test_failed, got %+v", repFail.Modules)
			}
			snapFail := testutil.SnapshotDir(t, dir)
			recFail, err := CheckRecordedTests(Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateHead, RequiredTests: req,
			})
			if err != nil || len(recFail) != 0 {
				t.Fatalf("newer failure must block CheckRecordedTests reuse: rec=%+v err=%v", recFail, err)
			}
			testutil.AssertRepoUnchanged(t, dir, snapFail)

			// 6) Restore green, confirm readback passes, then confirm Selection != "*" is rejected.
			exitCode = 0
			if _, err := Run(context.Background(), Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true, NoCache: true, RequiredTests: req, Runner: runner, Now: nowFn,
			}); err != nil {
				t.Fatalf("restore release green failed: %v", err)
			}
			recRestored, err := CheckRecordedTests(Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateHead, RequiredTests: req,
			})
			if err != nil || recRestored["app"]["TestReq"] != "passed" {
				t.Fatalf("restored green must read back TestReq=passed before Selection check: rec=%+v err=%v", recRestored, err)
			}
			slug := deriveVerifySlug(probe)
			if err := updateVerifyCache(repo.CommonDir, slug, func(c *VerifyCache) {
				if c.Repo != nil {
					c.Repo.Selection = "app"
				}
				if c.ReleaseRepo != nil {
					c.ReleaseRepo.Selection = "app"
				}
				if m, ok := c.Modules["app"]; ok {
					m.Selection = "partial"
					c.Modules["app"] = m
				}
				if m, ok := c.ReleaseModules["app"]; ok {
					m.Selection = "partial"
					c.ReleaseModules["app"] = m
				}
			}); err != nil {
				t.Fatal(err)
			}
			recPartial, err := CheckRecordedTests(Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateHead, RequiredTests: req,
			})
			if err != nil || len(recPartial) != 0 {
				t.Fatalf("incomplete selection must not be reused: rec=%+v err=%v", recPartial, err)
			}

			// 7) Negative: new commit (changed InputDigest) must not reuse.
			if err := updateVerifyCache(repo.CommonDir, slug, func(c *VerifyCache) {
				if c.Repo != nil {
					c.Repo.Selection = "*"
				}
				if c.ReleaseRepo != nil {
					c.ReleaseRepo.Selection = "*"
				}
				if m, ok := c.Modules["app"]; ok {
					m.Selection = "*"
					c.Modules["app"] = m
				}
				if m, ok := c.ReleaseModules["app"]; ok {
					m.Selection = "*"
					c.ReleaseModules["app"] = m
				}
			}); err != nil {
				t.Fatal(err)
			}
			writeFileRel(t, dir, "pkg/app/app.go", "package app\n// newer\n")
			runGitIn172(t, dir, "add", ".")
			runGitIn172(t, dir, "commit", "-m", "newer")
			probeNew, err := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "v4", HistoryPaths: []string{".mdf/config.yaml"}})
			if err != nil {
				t.Fatal(err)
			}
			recNew, err := CheckRecordedTests(Options{
				Repo: repo, EffectiveConfig: eff, Probe: probeNew, Candidate: CandidateHead, RequiredTests: req,
			})
			if err != nil || len(recNew) != 0 {
				t.Fatalf("changed HEAD digest must not reuse old cache: rec=%+v err=%v", recNew, err)
			}
		})
	}
}

func TestSlimAReleaseManualFallbackAndParity(t *testing.T) {
	t.Parallel()
	dir := testutil.InitTempGitRepo(t)
	runGitIn172(t, dir, "rm", "-f", "README.md")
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
	writeFileRel(t, dir, "tests/playbooks/rel.md", "---\nsuites: [release]\n---\n\nCheck.\n")
	runGitIn172(t, dir, "branch", "-M", "v4")
	runGitIn172(t, dir, "add", ".")
	runGitIn172(t, dir, "commit", "-m", "base")
	runGitIn172(t, dir, "checkout", "-b", "support/1.1")
	oidM := strings.TrimSpace(runGitIn172(t, dir, "rev-parse", "HEAD"))
	runGitIn172(t, dir, "checkout", "-b", "fix/p1", oidM)

	repo, err := gitprobe.DiscoverRepo(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadRepoConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	eff := config.EffectiveConfig{Repo: cfg, TargetRef: "support/1.1"}
	patchProbe, err := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "support/1.1", HistoryPaths: []string{".mdf/config.yaml"}})
	if err != nil {
		t.Fatal(err)
	}
	supProbe := patchProbe
	supProbe.Branch = "support/1.1"
	supSlug := deriveVerifySlug(supProbe)
	patchSlug := deriveVerifySlug(patchProbe)

	runner := &mockRunner{fn: func(_ context.Context, _ CommandSpec) (CommandResult, error) {
		return CommandResult{ExitCode: 0}, nil
	}}

	// Confirm manual on support/1.1 ONLY.
	repConf, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: supProbe, Release: true, ConfirmManual: true, Runner: runner,
	})
	if err != nil || !repConf.OK || repConf.ReleaseManual == nil || !repConf.ReleaseManual.Confirmed {
		t.Fatalf("confirm-manual on support/1.1 failed: rep=%+v err=%v", repConf, err)
	}

	// Verify (with approved FallbackSlugs) and CheckCache (publish path) MUST agree: Confirmed=true.
	repPatch, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: patchProbe, Release: true, FallbackSlugs: []string{supSlug}, Runner: runner,
	})
	if err != nil || !repPatch.OK || repPatch.ReleaseManual == nil || !repPatch.ReleaseManual.Confirmed {
		t.Fatalf("verify --release on patch with approved support fallback must report Confirmed=true: rep=%+v err=%v", repPatch, err)
	}
	ccPatch, err := CheckCache(Options{
		Repo: repo, EffectiveConfig: eff, Probe: patchProbe, Release: true, FallbackSlugs: []string{supSlug},
	})
	if err != nil || !ccPatch.AllCached || ccPatch.ReleaseManual == nil || !ccPatch.ReleaseManual.Confirmed {
		t.Fatalf("CheckCache with approved support fallback must report Confirmed=true: cc=%+v err=%v", ccPatch, err)
	}
	// Auto verify must NOT copy/sign ReleaseManual into patchSlug.
	pCache, _, _, err := readVerifyCache(repo.CommonDir, patchSlug)
	if err != nil || pCache.ReleaseManual != nil {
		t.Fatalf("auto verify must NOT sign ReleaseManual on patch slug: %+v err=%v", pCache.ReleaseManual, err)
	}

	// Without approved FallbackSlugs, patch slug MUST NOT see support/1.1's signature.
	repNoFB, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: patchProbe, Release: true, PlanOnly: true,
	})
	if err != nil || repNoFB.ReleaseManual == nil || repNoFB.ReleaseManual.Confirmed {
		t.Fatalf("without FallbackSlugs, patch must stay unconfirmed: rep=%+v err=%v", repNoFB, err)
	}

	// New commit invalidates fallback signature too.
	writeFileRel(t, dir, filepath.Join("changes", "note.md"), "note\n")
	runGitIn172(t, dir, "add", ".")
	runGitIn172(t, dir, "commit", "-m", "new commit")
	probeNew, err := gitprobe.Probe(repo, gitprobe.Options{TargetRef: "support/1.1", HistoryPaths: []string{".mdf/config.yaml"}})
	if err != nil {
		t.Fatal(err)
	}
	repNew, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probeNew, Release: true, PlanOnly: true, FallbackSlugs: []string{supSlug},
	})
	if err != nil || repNew.ReleaseManual == nil || repNew.ReleaseManual.Confirmed {
		t.Fatalf("new commit must invalidate fallback signature: rep=%+v err=%v", repNew, err)
	}
}

func TestSlimARerunInvalidationByCurrentDigest(t *testing.T) {
	t.Parallel()

	for _, isRepo := range []bool{false, true} {
		scopeName := "module"
		cfgYAML := `trunk: v4
merge_mode: local
modules:
  a:
    path: pkg/a
    test_cmd: "run-single $MDF_COVERAGE_OUT"
    coverage_targets:
      lines: 90
    release:
      coverage_targets:
        lines: 80
`
		if isRepo {
			scopeName = "repo"
			cfgYAML = `trunk: v4
merge_mode: local
verification:
  test_cmd: "run-single $MDF_COVERAGE_OUT"
  coverage_targets:
    lines: 90
  release:
    coverage_targets:
      lines: 80
modules:
  a:
    path: pkg/a
`
		}
		t.Run(scopeName, func(t *testing.T) {
			t.Parallel()
			modes := []string{
				"external_only_release",
				"switch_old_daily_A_release_B_green",
				"reverse_isolation_dirty_B_preserves_A",
				"green_A_release_B_bare_rerun",
			}
			for _, mode := range modes {
				mode := mode
				t.Run(mode, func(t *testing.T) {
					t.Parallel()
					dir := testutil.InitTempGitRepo(t)
					runGitIn172(t, dir, "rm", "-f", "README.md")
					writeFileRel(t, dir, ".mdf/config.yaml", cfgYAML)
					writeFileRel(t, dir, "pkg/a/a.go", "package a\n")
					runGitIn172(t, dir, "branch", "-M", "v4")
					runGitIn172(t, dir, "add", ".")
					runGitIn172(t, dir, "commit", "-m", "base")
					runGitIn172(t, dir, "checkout", "-b", "feat/dig-inv")
					writeFileRel(t, dir, "pkg/a/a.go", "package a\n// A\n")
					runGitIn172(t, dir, "add", ".")
					runGitIn172(t, dir, "commit", "-m", "commit A")

					covVal := 95
					junitFail := false
					runner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
						if p, ok := envLookup(spec.Env, "MDF_COVERAGE_OUT"); ok && p != "" {
							_ = os.WriteFile(p, []byte(fmt.Sprintf(`{"metrics":{"lines":{"covered":%d,"total":100}}}`, covVal)), 0o600)
						}
						if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
							f := ""
							if junitFail {
								f = `<failure message="rerun failed"/>`
							}
							n := "0"
							if junitFail {
								n = "1"
							}
							_ = os.WriteFile(p, []byte(fmt.Sprintf(`<testsuite name="pkg/a" tests="1" failures="%s"><testcase classname="pkg/a" name="TestReq">%s</testcase></testsuite>`, n, f)), 0o600)
						}
						return CommandResult{ExitCode: 0}, nil
					}}
					tick := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
					nowFn := func() time.Time {
						tick = tick.Add(time.Second)
						return tick
					}
					req := map[string][]string{"a": {"TestReq"}}
					slotPair := func(c VerifyCache) (daily, rel *ModuleCacheEntry) {
						if isRepo {
							return c.Repo, c.ReleaseRepo
						}
						if e, ok := c.Modules["a"]; ok {
							cp := e
							daily = &cp
						}
						if e, ok := c.ReleaseModules["a"]; ok {
							cp := e
							rel = &cp
						}
						return daily, rel
					}

					prevXML := filepath.Join(t.TempDir(), "previous.xml")
					if err := os.WriteFile(prevXML, []byte(`<testsuite name="pkg/a" tests="1" failures="1"><testcase classname="pkg/a" name="TestReq"><failure message="prev"/></testcase></testsuite>`), 0o600); err != nil {
						t.Fatal(err)
					}

					switch mode {
					case "external_only_release":
						repo, eff, probe := probeAndOpts(t, dir)
						slug := deriveVerifySlug(probe)
						if rep, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true, RequiredTests: req, Runner: runner, Now: nowFn}); err != nil || !rep.OK {
							t.Fatalf("seed release failed: %+v err=%v", rep, err)
						}
						junitFail = true
						repR, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, RerunFailed: true, JUnitPath: prevXML, Runner: runner, Now: nowFn})
						testutil.AssertErrCode(t, err, ErrVerifyFailed)
						if repR.Reason != "junit_report_failed" {
							t.Fatalf("expected junit_report_failed, got %+v", repR)
						}
						cache, _, _, err := readVerifyCache(repo.CommonDir, slug)
						if err != nil {
							t.Fatal(err)
						}
						daily, rel := slotPair(cache)
						if daily == nil || daily.Status != "failed" || daily.Selection != "" || rel == nil || rel.Status != "failed" || rel.InputDigest != daily.InputDigest {
							t.Fatalf("expected matching release slot invalidated and daily failed without full selection: daily=%+v rel=%+v", daily, rel)
						}
						ccRel, err := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true, RequiredTests: req})
						if err != nil || ccRel.AllCached {
							t.Fatalf("release must not stay green after rerun fail: cc=%+v err=%v", ccRel, err)
						}
						rec, err := CheckRecordedTests(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateHead, RequiredTests: req})
						if err != nil || len(rec) != 0 {
							t.Fatalf("CheckRecordedTests must reject invalidated release slot: rec=%+v err=%v", rec, err)
						}
						// Full recovery.
						junitFail = false
						if repOK, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Full: true, RequiredTests: req, Runner: runner, Now: nowFn}); err != nil || !repOK.OK {
							t.Fatalf("full recovery failed: %+v err=%v", repOK, err)
						}
						if ccOK, err := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Release: true, RequiredTests: req}); err != nil || !ccOK.AllCached {
							t.Fatalf("release recovery failed: cc=%+v err=%v", ccOK, err)
						}

					case "switch_old_daily_A_release_B_green":
						repoA, effA, probeA := probeAndOpts(t, dir)
						slug := deriveVerifySlug(probeA)
						covVal = 85
						_, err := Run(context.Background(), Options{Repo: repoA, EffectiveConfig: effA, Probe: probeA, Full: true, RequiredTests: req, Runner: runner, Now: nowFn})
						testutil.AssertErrCode(t, err, ErrVerifyFailed)
						cA, _, _, err := readVerifyCache(repoA.CommonDir, slug)
						if err != nil {
							t.Fatal(err)
						}
						dailyA, _ := slotPair(cA)

						writeFileRel(t, dir, "pkg/a/a.go", "package a\n// B\n")
						runGitIn172(t, dir, "add", ".")
						runGitIn172(t, dir, "commit", "-m", "commit B")
						repoB, effB, probeB := probeAndOpts(t, dir)
						covVal = 95
						if rep, err := Run(context.Background(), Options{Repo: repoB, EffectiveConfig: effB, Probe: probeB, Release: true, RequiredTests: req, Runner: runner, Now: nowFn}); err != nil || !rep.OK {
							t.Fatalf("release B failed: %+v err=%v", rep, err)
						}
						junitFail = true
						repR, err := Run(context.Background(), Options{Repo: repoB, EffectiveConfig: effB, Probe: probeB, RerunFailed: true, Runner: runner, Now: nowFn})
						testutil.AssertErrCode(t, err, ErrVerifyFailed)
						if repR.Reason != "junit_report_failed" {
							t.Fatalf("expected junit_report_failed, got %+v", repR)
						}
						cAfter, _, _, err := readVerifyCache(repoB.CommonDir, slug)
						if err != nil {
							t.Fatal(err)
						}
						dailyAfter, relAfter := slotPair(cAfter)
						if dailyAfter.InputDigest != dailyA.InputDigest || !dailyAfter.CovOnlyLow || dailyAfter.FailedStep != dailyA.FailedStep || dailyAfter.UpdatedAt != dailyA.UpdatedAt {
							t.Fatalf("old daily A slot verdict/metadata must stay intact: before=%+v after=%+v", dailyA, dailyAfter)
						}
						if dailyAfter.LastRerun == nil || dailyAfter.LastRerun.Status != "failed" {
							t.Fatalf("daily slot must record diagnostic LastRerun: %+v", dailyAfter)
						}
						if relAfter == nil || relAfter.Status != "failed" || relAfter.CovOnlyLow {
							t.Fatalf("release B slot must be invalidated: %+v", relAfter)
						}
						ccB, err := CheckCache(Options{Repo: repoB, EffectiveConfig: effB, Probe: probeB, Release: true, RequiredTests: req})
						if err != nil || ccB.AllCached {
							t.Fatalf("release B must not stay green: cc=%+v err=%v", ccB, err)
						}
						recB, err := CheckRecordedTests(Options{Repo: repoB, EffectiveConfig: effB, Probe: probeB, Candidate: CandidateHead, RequiredTests: req})
						if err != nil || len(recB) != 0 {
							t.Fatalf("CheckRecordedTests B must be empty: rec=%+v err=%v", recB, err)
						}

					case "reverse_isolation_dirty_B_preserves_A":
						repoA, effA, probeA := probeAndOpts(t, dir)
						slug := deriveVerifySlug(probeA)
						covVal = 85
						if rep, err := Run(context.Background(), Options{Repo: repoA, EffectiveConfig: effA, Probe: probeA, Release: true, RequiredTests: req, Runner: runner, Now: nowFn}); err != nil || !rep.OK {
							t.Fatalf("release A failed: %+v err=%v", rep, err)
						}
						_, err := Run(context.Background(), Options{Repo: repoA, EffectiveConfig: effA, Probe: probeA, Full: true, RequiredTests: req, Runner: runner, Now: nowFn})
						testutil.AssertErrCode(t, err, ErrVerifyFailed)
						cBefore, _, _, err := readVerifyCache(repoA.CommonDir, slug)
						if err != nil {
							t.Fatal(err)
						}
						dailyBefore, relBefore := slotPair(cBefore)

						writeFileRel(t, dir, "pkg/a/a.go", "package a\n// dirty B\n")
						repoB, effB, probeB := probeAndOpts(t, dir)
						junitFail = true
						_, err = Run(context.Background(), Options{Repo: repoB, EffectiveConfig: effB, Probe: probeB, RerunFailed: true, Runner: runner, Now: nowFn})
						testutil.AssertErrCode(t, err, ErrVerifyFailed)

						cAfter, _, _, err := readVerifyCache(repoB.CommonDir, slug)
						if err != nil {
							t.Fatal(err)
						}
						dailyAfter, relAfter := slotPair(cAfter)
						if dailyAfter.InputDigest != dailyBefore.InputDigest || !dailyAfter.CovOnlyLow || dailyAfter.UpdatedAt != dailyBefore.UpdatedAt || dailyAfter.FailedStep != dailyBefore.FailedStep {
							t.Fatalf("daily A slot must stay intact on dirty B rerun fail: before=%+v after=%+v", dailyBefore, dailyAfter)
						}
						if relAfter.Status != "passed" || relAfter.InputDigest != relBefore.InputDigest || relAfter.UpdatedAt != relBefore.UpdatedAt {
							t.Fatalf("release A slot must stay intact on dirty B rerun fail: before=%+v after=%+v", relBefore, relAfter)
						}
						writeFileRel(t, dir, "pkg/a/a.go", "package a\n// A\n")
						repoA2, effA2, probeA2 := probeAndOpts(t, dir)
						junitFail = false
						repHit, err := Run(context.Background(), Options{Repo: repoA2, EffectiveConfig: effA2, Probe: probeA2, Release: true, RequiredTests: req, Runner: runner, Now: nowFn})
						if err != nil || !repHit.OK || repHit.DispatchedCommands != 0 {
							t.Fatalf("revert to A must keep 0-dispatch release cache hit: rep=%+v err=%v", repHit, err)
						}

					case "green_A_release_B_bare_rerun":
						repoA, effA, probeA := probeAndOpts(t, dir)
						slug := deriveVerifySlug(probeA)
						covVal = 95
						if rep, err := Run(context.Background(), Options{Repo: repoA, EffectiveConfig: effA, Probe: probeA, Full: true, RequiredTests: req, Runner: runner, Now: nowFn}); err != nil || !rep.OK {
							t.Fatalf("daily full A failed: %+v err=%v", rep, err)
						}
						cA, _, _, err := readVerifyCache(repoA.CommonDir, slug)
						if err != nil {
							t.Fatal(err)
						}
						dailyA, _ := slotPair(cA)

						writeFileRel(t, dir, "pkg/a/a.go", "package a\n// B\n")
						runGitIn172(t, dir, "add", ".")
						runGitIn172(t, dir, "commit", "-m", "commit B")
						repoB, effB, probeB := probeAndOpts(t, dir)
						junitFail = true
						beforeRelease := Options{Repo: repoB, EffectiveConfig: effB, Probe: probeB, RerunFailed: true, JUnitPath: prevXML, Runner: runner, Now: nowFn}
						for _, source := range []string{prevXML, ""} {
							beforeRelease.JUnitPath = source
							rep, err := Run(context.Background(), beforeRelease)
							testutil.AssertErrCode(t, err, ErrVerifyFailed)
							if rep.EmptyScope || rep.DispatchedCommands != 1 || rep.Reason != "junit_report_failed" {
								t.Errorf("before release, --junit=%q: empty=%v commands=%d reason=%q", source, rep.EmptyScope, rep.DispatchedCommands, rep.Reason)
							}
						}
						junitFail = false
						if rep, err := Run(context.Background(), Options{Repo: repoB, EffectiveConfig: effB, Probe: probeB, Release: true, RequiredTests: req, Runner: runner, Now: nowFn}); err != nil || !rep.OK {
							t.Fatalf("release B failed: %+v err=%v", rep, err)
						}
						junitFail = true
						repExt, err := Run(context.Background(), Options{Repo: repoB, EffectiveConfig: effB, Probe: probeB, RerunFailed: true, JUnitPath: prevXML, Runner: runner, Now: nowFn})
						testutil.AssertErrCode(t, err, ErrVerifyFailed)
						if repExt.Reason != "junit_report_failed" || repExt.DispatchedCommands != 1 {
							t.Fatalf("expected external rerun junit_report_failed with 1 dispatch, got %+v", repExt)
						}
						// Bare rerun on B must pick up B's release failure (NOT return empty_scope=true, dispatched=0).
						repBare, err := Run(context.Background(), Options{Repo: repoB, EffectiveConfig: effB, Probe: probeB, RerunFailed: true, Runner: runner, Now: nowFn})
						testutil.AssertErrCode(t, err, ErrVerifyFailed)
						if repBare.EmptyScope || repBare.DispatchedCommands != 1 || repBare.Reason != "junit_report_failed" {
							t.Fatalf("bare rerun on B must dispatch 1 and fail junit_report_failed: rep=%+v", repBare)
						}
						cAfter, _, _, err := readVerifyCache(repoB.CommonDir, slug)
						if err != nil {
							t.Fatal(err)
						}
						dailyAfter, relAfter := slotPair(cAfter)
						if dailyAfter.InputDigest != dailyA.InputDigest || dailyAfter.Status != "passed" || dailyAfter.UpdatedAt != dailyA.UpdatedAt {
							t.Fatalf("daily A green must remain intact: before=%+v after=%+v", dailyA, dailyAfter)
						}
						if relAfter == nil || relAfter.Status != "failed" || relAfter.CovOnlyLow {
							t.Fatalf("release B slot must stay failed: %+v", relAfter)
						}

					default:
						t.Fatalf("unmatched mode %q", mode)
					}
				})
			}
		})
	}
}
