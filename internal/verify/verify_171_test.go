package verify

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/testutil"
)

func readCounter171(t *testing.T, dir, name string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("read counter %s: %v", name, err)
	}
	trimmed := strings.TrimSpace(string(b))
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "\n"))
}

func TestVerify171SplitBuildAndRecovery(t *testing.T) {
	cntDir := t.TempDir()
	flagDir := t.TempDir()
	repo := initTwoModRepo(t, `trunk: v4
merge_mode: local
modules:
  mod-a:
    path: pkg/a
    lint_cmd: "exit 0"
    build_cmd: "sh build-a.sh"
    test_cmd: "echo x >> `+filepath.Join(cntDir, "test_a")+`"
  mod-b:
    path: pkg/b
    test_cmd: "echo x >> `+filepath.Join(cntDir, "test_b")+`"
`)
	writeFileRel(t, repo, "build-a.sh", "#!/bin/sh\necho x >> "+strconv.Quote(filepath.Join(cntDir, "build_a"))+"\n[ -f "+strconv.Quote(filepath.Join(flagDir, "build_ok"))+" ] || exit 7\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "add build script")

	ri, eff, pr := probeAndOpts(t, repo)
	rep, err := Run(context.Background(), Options{Repo: ri, EffectiveConfig: eff, Probe: pr, Full: true})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if readCounter171(t, cntDir, "build_a") != 1 || readCounter171(t, cntDir, "test_a") != 0 {
		t.Fatalf("expected build_a=1 test_a=0, got build_a=%d test_a=%d", readCounter171(t, cntDir, "build_a"), readCounter171(t, cntDir, "test_a"))
	}
	var modA ModuleReport
	for _, m := range rep.Modules {
		if m.Name == "mod-a" {
			modA = m
		}
	}
	if modA.FailedStep != "build" || modA.Reason != "build_failed" {
		t.Fatalf("unexpected mod-a failure: %+v", modA)
	}

	// Paired recovery: make build succeed and re-run in place.
	if err := os.WriteFile(filepath.Join(flagDir, "build_ok"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep2, err := Run(context.Background(), Options{Repo: ri, EffectiveConfig: eff, Probe: pr, Full: true})
	if err != nil || !rep2.OK {
		t.Fatalf("recovery failed: rep=%+v err=%v", rep2, err)
	}
	if readCounter171(t, cntDir, "build_a") != 2 || readCounter171(t, cntDir, "test_a") != 1 || readCounter171(t, cntDir, "test_b") != 1 {
		t.Fatalf("unexpected counters after recovery: build_a=%d test_a=%d test_b=%d",
			readCounter171(t, cntDir, "build_a"), readCounter171(t, cntDir, "test_a"), readCounter171(t, cntDir, "test_b"))
	}
}

func TestVerify171RepoOverrideSingleRunNarrowGuardCrossModuleAndDocsExtraInputs(t *testing.T) {
	cntDir := t.TempDir()
	repo := initTwoModRepo(t, `trunk: v4
merge_mode: local
verification:
  test_cmd: "sh repo-smoke.sh"
modules:
  mod-a:
    path: pkg/a
    extra_inputs:
      - docs/vector.txt
    lint_cmd: "echo x >> `+filepath.Join(cntDir, "lint_a")+`"
  mod-b:
    path: pkg/b
    build_cmd: "echo x >> `+filepath.Join(cntDir, "build_b")+`"
`)
	writeFileRel(t, repo, "docs/vector.txt", "ok\n")
	writeFileRel(t, repo, "docs/unrelated.md", "# ok\n")
	writeFileRel(t, repo, "repo-smoke.sh", "#!/bin/sh\necho x >> "+strconv.Quote(filepath.Join(cntDir, "repo_smoke"))+"\ngrep -q '^ok$' docs/vector.txt || exit 5\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "add repo smoke fixtures")

	// 1. Narrow diagnostic must NOT grant cache.Repo green.
	ri, eff, pr := probeAndOpts(t, repo)
	nRep, err := Run(context.Background(), Options{Repo: ri, EffectiveConfig: eff, Probe: pr, Modules: []string{"mod-a"}})
	if err != nil || !nRep.NarrowDiagnostic || nRep.SuiteComplete || !nRep.FullVerifyRequired {
		t.Fatalf("unexpected narrow report: rep=%+v err=%v", nRep, err)
	}
	if nRep.RepoVerification == nil || nRep.RepoVerification.CacheGranted || nRep.RepoVerification.CacheDenyReason != "narrow_diagnostic" {
		t.Fatalf("expected narrow_diagnostic cache denial on repo, got %+v", nRep.RepoVerification)
	}
	if readCounter171(t, cntDir, "repo_smoke") != 1 || readCounter171(t, cntDir, "lint_a") != 1 || readCounter171(t, cntDir, "build_b") != 0 {
		t.Fatalf("unexpected counters after narrow run: repo=%d lint_a=%d build_b=%d",
			readCounter171(t, cntDir, "repo_smoke"), readCounter171(t, cntDir, "lint_a"), readCounter171(t, cntDir, "build_b"))
	}
	cc, err := CheckCache(Options{Repo: ri, EffectiveConfig: eff, Probe: pr, Full: true})
	if err != nil || cc.AllCached {
		t.Fatalf("narrow diagnostic must not satisfy full CheckCache: cc=%+v err=%v", cc, err)
	}

	// 2. Full run executes repo_smoke ONCE (mod-a lint is already cached, mod-b build runs once).
	fRep, err := Run(context.Background(), Options{Repo: ri, EffectiveConfig: eff, Probe: pr, Full: true})
	if err != nil || !fRep.OK {
		t.Fatalf("full run failed: rep=%+v err=%v", fRep, err)
	}
	if readCounter171(t, cntDir, "repo_smoke") != 2 || readCounter171(t, cntDir, "lint_a") != 1 || readCounter171(t, cntDir, "build_b") != 1 {
		t.Fatalf("unexpected counters after full run: repo=%d lint_a=%d build_b=%d",
			readCounter171(t, cntDir, "repo_smoke"), readCounter171(t, cntDir, "lint_a"), readCounter171(t, cntDir, "build_b"))
	}

	// 3. Repeated full run hits cache (zero dispatch).
	fRep2, err := Run(context.Background(), Options{Repo: ri, EffectiveConfig: eff, Probe: pr, Full: true})
	if err != nil || !fRep2.OK || fRep2.DispatchedCommands != 0 {
		t.Fatalf("cached full run should dispatch 0: rep=%+v err=%v", fRep2, err)
	}

	// 4. Advance base so working tree starts clean, then edit unrelated doc -> empty_scope, zero dispatch.
	runGit(t, repo, "checkout", "v4")
	runGit(t, repo, "merge", "--no-ff", "-m", "merge base", "feat/test")
	runGit(t, repo, "checkout", "-b", "feat/docs-check")
	writeFileRel(t, repo, "docs/unrelated.md", "# updated\n")
	ri, eff, pr = probeAndOpts(t, repo)
	dRep, err := Run(context.Background(), Options{Repo: ri, EffectiveConfig: eff, Probe: pr})
	if err != nil || !dRep.EmptyScope || dRep.DispatchedCommands != 0 {
		t.Fatalf("unrelated doc should be empty_scope: rep=%+v err=%v", dRep, err)
	}

	// 5. Cross-module edit (pkg/b/b.go) invalidates cache.Repo on feat/test.
	runGit(t, repo, "checkout", "feat/test")
	writeFileRel(t, repo, "pkg/b/b.go", "package b\n// changed\n")
	ri, eff, pr = probeAndOpts(t, repo)
	xRep, err := Run(context.Background(), Options{Repo: ri, EffectiveConfig: eff, Probe: pr})
	if err != nil || !xRep.OK || readCounter171(t, cntDir, "repo_smoke") != 3 {
		t.Fatalf("mod-b edit must invalidate repo cache: rep=%+v cnt=%d err=%v", xRep, readCounter171(t, cntDir, "repo_smoke"), err)
	}

	// 6. Breaking docs/vector.txt (in mod-a.extra_inputs) triggers ordinary verify AND fails!
	writeFileRel(t, repo, "docs/vector.txt", "broken\n")
	ri, eff, pr = probeAndOpts(t, repo)
	vFail, err := Run(context.Background(), Options{Repo: ri, EffectiveConfig: eff, Probe: pr})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if vFail.EmptyScope || readCounter171(t, cntDir, "repo_smoke") != 4 {
		t.Fatalf("breaking docs/vector.txt must re-run repo_smoke: rep=%+v cnt=%d", vFail, readCounter171(t, cntDir, "repo_smoke"))
	}

	// Recovery: restore docs/vector.txt.
	writeFileRel(t, repo, "docs/vector.txt", "ok\n")
	ri, eff, pr = probeAndOpts(t, repo)
	vOK, err := Run(context.Background(), Options{Repo: ri, EffectiveConfig: eff, Probe: pr})
	if err != nil || !vOK.OK || readCounter171(t, cntDir, "repo_smoke") != 5 {
		t.Fatalf("restoring docs/vector.txt should pass: rep=%+v cnt=%d err=%v", vOK, readCounter171(t, cntDir, "repo_smoke"), err)
	}
}

func TestVerify171ExternalStateAndJUnitExitZeroFailure(t *testing.T) {
	cntDir := t.TempDir()
	flagFile := filepath.Join(t.TempDir(), "ext.flag")
	if err := os.WriteFile(flagFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo := initTwoModRepo(t, `trunk: v4
merge_mode: local
modules:
  mod-a:
    path: pkg/a
    test_cmd: "sh run-ext.sh"
    external_state: true
  mod-b:
    path: pkg/b
    test_cmd: "echo x >> `+filepath.Join(cntDir, "b")+`"
`)
	writeFileRel(t, repo, "run-ext.sh", "#!/bin/sh\necho x >> "+strconv.Quote(filepath.Join(cntDir, "a"))+"\n"+
		"if [ -n \"${MDF_REPORT_DIR:-}\" ]; then exit 99; fi\n"+
		"if grep -q '^ok$' "+strconv.Quote(flagFile)+"; then\n"+
		"  printf '<testsuite name=\"a\"><testcase name=\"TestExt\"/></testsuite>' > \"$MDF_JUNIT_XML\"\n"+
		"else\n"+
		"  printf '<testsuite name=\"a\" failures=\"1\"><testcase name=\"TestExt\"><failure>bad</failure></testcase></testsuite>' > \"$MDF_JUNIT_XML\"\n"+
		"fi\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "add ext script")

	// Set inherited MDF_REPORT_DIR to verify verify unsets it in subprocesses.
	t.Setenv("MDF_REPORT_DIR", t.TempDir())

	ri, eff, pr := probeAndOpts(t, repo)
	rep1, err := Run(context.Background(), Options{Repo: ri, EffectiveConfig: eff, Probe: pr, Full: true})
	if err != nil || !rep1.OK {
		t.Fatalf("initial run failed: rep=%+v err=%v", rep1, err)
	}
	if readCounter171(t, cntDir, "a") != 1 || readCounter171(t, cntDir, "b") != 1 {
		t.Fatalf("want a=1 b=1, got a=%d b=%d", readCounter171(t, cntDir, "a"), readCounter171(t, cntDir, "b"))
	}

	// Break external flag (zero Git changes): mod-a MUST re-run and fail (even though script exits 0, JUnit has <failure>!),
	// while mod-b MUST stay cached!
	if err := os.WriteFile(flagFile, []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep2, err := Run(context.Background(), Options{Repo: ri, EffectiveConfig: eff, Probe: pr, Full: true})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if rep2.Reason != "junit_report_failed" {
		t.Fatalf("expected junit_report_failed, got %q", rep2.Reason)
	}
	if readCounter171(t, cntDir, "a") != 2 || readCounter171(t, cntDir, "b") != 1 {
		t.Fatalf("want a=2 b=1, got a=%d b=%d", readCounter171(t, cntDir, "a"), readCounter171(t, cntDir, "b"))
	}

	// Verify old green cache was overwritten to failed.
	cc, err := CheckCache(Options{Repo: ri, EffectiveConfig: eff, Probe: pr, Full: true})
	if err != nil || cc.AllCached {
		t.Fatalf("expected failed cache after external failure: cc=%+v err=%v", cc, err)
	}

	// Fix external flag: recovers in place without re-running mod-b.
	if err := os.WriteFile(flagFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep3, err := Run(context.Background(), Options{Repo: ri, EffectiveConfig: eff, Probe: pr, Full: true})
	if err != nil || !rep3.OK {
		t.Fatalf("recovery failed: rep=%+v err=%v", rep3, err)
	}
	if readCounter171(t, cntDir, "a") != 3 || readCounter171(t, cntDir, "b") != 1 {
		t.Fatalf("want a=3 b=1, got a=%d b=%d", readCounter171(t, cntDir, "a"), readCounter171(t, cntDir, "b"))
	}
}

func TestVerify171RepoOverrideRequiredTestsAndExternalState(t *testing.T) {
	cntDir := t.TempDir()
	flagFile := filepath.Join(t.TempDir(), "repo-ext.flag")
	if err := os.WriteFile(flagFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo := initTwoModRepo(t, `trunk: v4
merge_mode: local
verification:
  test_cmd: "sh repo-req.sh"
modules:
  mod-a:
    path: pkg/a
    external_state: true
  mod-b:
    path: pkg/b
`)
	writeFileRel(t, repo, "repo-req.sh", "#!/bin/sh\necho x >> "+strconv.Quote(filepath.Join(cntDir, "repo"))+"\n"+
		"if grep -q '^ok$' "+strconv.Quote(flagFile)+"; then\n"+
		"  printf '<testsuite name=\"repo\"><testcase name=\"TestReqA\"/></testsuite>' > \"$MDF_JUNIT_XML\"\n"+
		"else\n"+
		"  printf '<testsuite name=\"repo\" skipped=\"1\"><testcase name=\"TestReqA\"><skipped/></testcase></testsuite>' > \"$MDF_JUNIT_XML\"\n"+
		"fi\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "add repo required test script")

	req := map[string][]string{"mod-a": {"TestReqA"}}
	ri, eff, pr := probeAndOpts(t, repo)

	// 1. Full pass records TestReqA in cache.Repo and satisfies CheckRecordedTests.
	rep1, err := Run(context.Background(), Options{Repo: ri, EffectiveConfig: eff, Probe: pr, Full: true, RequiredTests: req})
	if err != nil || !rep1.OK {
		t.Fatalf("initial repo req run failed: rep=%+v err=%v", rep1, err)
	}
	rec, err := CheckRecordedTests(Options{Repo: ri, EffectiveConfig: eff, Probe: pr, RequiredTests: req, Candidate: CandidateWorktree})
	if err != nil || rec["mod-a"]["TestReqA"] != "passed" {
		t.Fatalf("CheckRecordedTests mismatch: rec=%+v err=%v", rec, err)
	}

	// 2. Break flag: mod-a.ExternalState forces repo re-run; skipped TestReqA fails required_tests_unmet.
	if err := os.WriteFile(flagFile, []byte("skip"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep2, err := Run(context.Background(), Options{Repo: ri, EffectiveConfig: eff, Probe: pr, Full: true, RequiredTests: req})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if rep2.Reason != "required_tests_unmet" || readCounter171(t, cntDir, "repo") != 2 {
		t.Fatalf("expected required_tests_unmet and repo=2, got reason=%q repo=%d", rep2.Reason, readCounter171(t, cntDir, "repo"))
	}

	// 3. Only mod-b changed (not external_state) and no flag reset: repo uses non-external scope once restored.
	if err := os.WriteFile(flagFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep3, err := Run(context.Background(), Options{Repo: ri, EffectiveConfig: eff, Probe: pr, Full: true, RequiredTests: req})
	if err != nil || !rep3.OK || readCounter171(t, cntDir, "repo") != 3 {
		t.Fatalf("recovery failed: rep=%+v repo=%d err=%v", rep3, readCounter171(t, cntDir, "repo"), err)
	}
	// Advance base so mod-b alone changes -> repo hits cache because mod-b has external_state=false and rv.ExternalState=false.
	runGit(t, repo, "checkout", "v4")
	runGit(t, repo, "merge", "--no-ff", "-m", "merge base", "feat/test")
	runGit(t, repo, "checkout", "-b", "feat/mod-b-only")
	ri, eff, pr = probeAndOpts(t, repo)
	cc, err := CheckCache(Options{Repo: ri, EffectiveConfig: eff, Probe: pr, Modules: []string{"mod-b"}})
	if err != nil {
		t.Fatalf("CheckCache mod-b failed: %v", err)
	}
	if cc.RepoVerification == nil || cc.RepoVerification.CacheMissReason == "external_state" {
		t.Fatalf("mod-b-only check must not treat repo as external_state: %+v", cc.RepoVerification)
	}
}
