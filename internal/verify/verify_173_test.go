package verify

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

func waitForPIDFile(t *testing.T, pidFile string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(pidFile); err == nil {
			if pid, pErr := strconv.Atoi(strings.TrimSpace(string(b))); pErr == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for pid file %s", pidFile)
	return 0
}

func waitForProcessExit(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return true
		}
		time.Sleep(15 * time.Millisecond)
	}
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

func TestIssue173FailureLogsShortLargeSuccessAndUnwritableDir(t *testing.T) {
	t.Parallel()
	root := testutil.InitTempGitRepo(t)
	writeFileRel(t, root, ".mdf/config.yaml", `trunk: v4
modules:
  a:
    path: pkg/a
    test_cmd: "echo ok"
`)
	writeFileRel(t, root, "pkg/a/a.go", "package a\n")
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "init")
	runGit(t, root, "branch", "-M", "v4")
	runGit(t, root, "checkout", "-b", "feat/logs173")
	writeFileRel(t, root, "pkg/a/a.go", "package a\n// change\n")
	runGit(t, root, "add", "pkg/a/a.go")
	runGit(t, root, "commit", "-m", "feat: change")

	repo, eff, probe := probeAndOpts(t, root)
	logDir := t.TempDir()

	// 1) 10 KiB failing output -> truncated tail + full 0600 private log containing front root cause; repo stays clean.
	front := "ROOT_CAUSE_FRONT_MARKER_173\n"
	noise := strings.Repeat("NOISE_LINE_0123456789abcdefghijklmnopqrstuvwxyz\n", 220)
	tailMarker := "TAIL_NOISE_END_173"
	repLarge, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe, NoCache: true,
		FailureLogDir: logDir,
		Runner: &mockRunner{fn: func(_ context.Context, _ CommandSpec) (CommandResult, error) {
			return CommandResult{ExitCode: 1, Stdout: []byte(front + noise + tailMarker)}, nil
		}},
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	sr := repLarge.Modules[0].Steps[0]
	if sr.LogPath == "" || repLarge.Modules[0].LogPath != sr.LogPath {
		t.Fatalf("expected persisted log path for truncated failure, got step=%q mod=%q", sr.LogPath, repLarge.Modules[0].LogPath)
	}
	if !strings.Contains(sr.OutputTail, tailMarker) || strings.Contains(sr.OutputTail, "ROOT_CAUSE_FRONT_MARKER_173") {
		t.Fatalf("OutputTail should keep tail only, got len=%d", len(sr.OutputTail))
	}
	info, statErr := os.Stat(sr.LogPath)
	if statErr != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("log file mode = %v err = %v, want 0600", info.Mode().Perm(), statErr)
	}
	body, rErr := os.ReadFile(sr.LogPath)
	if rErr != nil || !strings.Contains(string(body), "ROOT_CAUSE_FRONT_MARKER_173") || !strings.Contains(string(body), tailMarker) {
		t.Fatalf("persisted log missing full content: err=%v len=%d", rErr, len(body))
	}
	stCmd := exec.Command("git", "status", "--porcelain")
	stCmd.Dir = root
	stOut, stErr := stCmd.Output()
	if stErr != nil || strings.TrimSpace(string(stOut)) != "" {
		t.Fatalf("repo must stay clean after failure log write, err=%v got: %s", stErr, string(stOut))
	}

	// 2) Short failure output (<= 2 KiB) without PersistFailureLogs -> no temp log created.
	shortDir := t.TempDir()
	repShort, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe, NoCache: true,
		FailureLogDir: shortDir,
		Runner: &mockRunner{fn: func(_ context.Context, _ CommandSpec) (CommandResult, error) {
			return CommandResult{ExitCode: 2, Stderr: []byte("SHORT_FAIL_173")}, nil
		}},
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if repShort.Modules[0].LogPath != "" || repShort.Modules[0].Steps[0].LogPath != "" {
		t.Fatalf("short direct verify failure must not persist log, got %+v", repShort.Modules[0])
	}
	if entries, _ := os.ReadDir(shortDir); len(entries) != 0 {
		t.Fatalf("short direct verify failure created unexpected files: %v", entries)
	}

	// 3) PersistFailureLogs=true with single-line failure -> persisted; empty output -> not persisted.
	persistDir := t.TempDir()
	repPersist, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe, NoCache: true,
		PersistFailureLogs: true, FailureLogDir: persistDir,
		Runner: &mockRunner{fn: func(_ context.Context, _ CommandSpec) (CommandResult, error) {
			return CommandResult{ExitCode: 7, Stderr: []byte("ONE_LINE_ERR_173")}, nil
		}},
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if repPersist.Modules[0].LogPath == "" {
		t.Fatalf("expected persisted log when PersistFailureLogs=true")
	}
	pBody, _ := os.ReadFile(repPersist.Modules[0].LogPath)
	if !strings.Contains(string(pBody), "ONE_LINE_ERR_173") {
		t.Fatalf("persisted single-line log missing content: %q", string(pBody))
	}
	emptyDir := t.TempDir()
	repEmpty, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe, NoCache: true,
		PersistFailureLogs: true, FailureLogDir: emptyDir,
		Runner: &mockRunner{fn: func(_ context.Context, _ CommandSpec) (CommandResult, error) {
			return CommandResult{ExitCode: 1}, nil
		}},
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if repEmpty.Modules[0].LogPath != "" {
		t.Fatalf("empty output failure must not persist log, got %q", repEmpty.Modules[0].LogPath)
	}

	// 4) Passing run (even 10 KiB output) -> zero logs written, clears previous LogPath in cache.
	passDir := t.TempDir()
	repPass, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe, NoCache: true,
		PersistFailureLogs: true, FailureLogDir: passDir,
		Runner: &mockRunner{fn: func(_ context.Context, _ CommandSpec) (CommandResult, error) {
			return CommandResult{ExitCode: 0, Stdout: []byte(front + noise)}, nil
		}},
	})
	if err != nil || !repPass.OK {
		t.Fatalf("expected pass, got rep=%+v err=%v", repPass, err)
	}
	if entries, _ := os.ReadDir(passDir); len(entries) != 0 {
		t.Fatalf("passing run must not create logs: %v", entries)
	}
	chk, err := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateWorktree})
	if err != nil || !chk.AllCached || len(chk.FailureLogs) != 0 {
		t.Fatalf("passing run should clear failure logs: chk=%+v err=%v", chk, err)
	}

	// 5) Unwritable FailureLogDir (regular file) -> preserves ErrVerifyFailed, exit code 7, emits warning, then recovers.
	badDir := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(badDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	repBad, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe, NoCache: true,
		PersistFailureLogs: true, FailureLogDir: badDir,
		Runner: &mockRunner{fn: func(_ context.Context, _ CommandSpec) (CommandResult, error) {
			return CommandResult{ExitCode: 7, Stderr: []byte("ORIG_ERR_173")}, nil
		}},
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if repBad.Modules[0].Steps[0].ExitCode != 7 || repBad.Modules[0].LogPath != "" {
		t.Fatalf("unwritable log dir must preserve exit code 7 and leave LogPath empty: %+v", repBad.Modules[0])
	}
	if len(repBad.Warnings) == 0 || !strings.Contains(strings.Join(repBad.Warnings, "\n"), "failed to save failure log") {
		t.Fatalf("expected failure-log warning, got %v", repBad.Warnings)
	}
	repRec, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe, NoCache: true,
		PersistFailureLogs: true, FailureLogDir: logDir,
		Runner: &mockRunner{fn: func(_ context.Context, _ CommandSpec) (CommandResult, error) {
			return CommandResult{ExitCode: 0}, nil
		}},
	})
	if err != nil || !repRec.OK {
		t.Fatalf("expected recovery after unwritable log dir, got err=%v", err)
	}
}

func TestIssue173UnixProcessGroupCleanupAndTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix process group test")
	}

	// Start an external sentinel process unrelated to verify.
	extCmd := exec.Command("sleep", "30")
	if err := extCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = extCmd.Process.Kill()
		_, _ = extCmd.Process.Wait()
	})

	// 1) Parallel fail-fast cancels module A; A's child exits while external sentinel stays alive.
	root := testutil.InitTempGitRepo(t)
	pidDir := t.TempDir()
	pidA := filepath.Join(pidDir, "a.pid")
	cmdA := fmt.Sprintf("sleep 30 & echo $! > %q; wait", pidA)
	cmdB := fmt.Sprintf("i=0; while [ ! -s %q ] && [ $i -lt 100 ]; do sleep 0.02; i=$((i+1)); done; exit 1", pidA)
	writeFileRel(t, root, ".mdf/config.yaml", fmt.Sprintf(`trunk: v4
modules:
  a:
    path: pkg/a
    parallel: true
    test_cmd: %q
  b:
    path: pkg/b
    parallel: true
    test_cmd: %q
`, cmdA, cmdB))
	writeFileRel(t, root, "pkg/a/a.go", "package a\n")
	writeFileRel(t, root, "pkg/b/b.go", "package b\n")
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "init")
	runGit(t, root, "branch", "-M", "v4")
	runGit(t, root, "checkout", "-b", "feat/pg173")
	writeFileRel(t, root, "pkg/a/a.go", "package a\n// 1\n")
	writeFileRel(t, root, "pkg/b/b.go", "package b\n// 1\n")
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "feat: parallel")

	repo, eff, probe := probeAndOpts(t, root)
	t0 := time.Now()
	repPar, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Jobs: 2})
	elapsed := time.Since(t0)
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if elapsed > 3*time.Second {
		t.Fatalf("parallel fail-fast took too long: %s", elapsed)
	}
	childA := waitForPIDFile(t, pidA, 500*time.Millisecond)
	if !waitForProcessExit(childA, 2*time.Second) {
		_ = syscall.Kill(childA, syscall.SIGKILL)
		t.Fatalf("child pid %d of cancelled module A is still alive", childA)
	}
	if err := syscall.Kill(extCmd.Process.Pid, 0); err != nil {
		t.Fatalf("external sentinel process should remain alive, got err=%v", err)
	}
	byName := make(map[string]ModuleReport, len(repPar.Modules))
	for _, m := range repPar.Modules {
		byName[m.Name] = m
	}
	if byName["a"].Status != "not_run" || byName["a"].Reason != "fail_fast_aborted" {
		t.Fatalf("expected module a fail_fast_aborted, got %+v", byName["a"])
	}

	// 2) Independent command timeout fails explicitly (never cancelled/green), kills child, and is not cached.
	pidT := filepath.Join(pidDir, "t.pid")
	eff.Repo.Modules["a"] = config.ModuleConfig{
		Path:     "pkg/a",
		Parallel: true,
		TestCmd:  fmt.Sprintf("sleep 30 & echo $! > %q; echo PARTIAL_TIMEOUT_173; wait", pidT),
	}
	eff.Repo.Modules["b"] = config.ModuleConfig{
		Path:     "pkg/b",
		Parallel: true,
		TestCmd:  "echo B_OK",
	}
	repTO, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe, Modules: []string{"a"},
		Timeout: 300 * time.Millisecond, FailureLogDir: pidDir,
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if repTO.OK || repTO.Modules[0].Status != "failed" || repTO.Modules[0].Reason != "command_timeout" {
		t.Fatalf("expected explicit command_timeout failure, got ok=%v mod=%+v", repTO.OK, repTO.Modules[0])
	}
	if !strings.Contains(repTO.Modules[0].Steps[0].OutputTail, "PARTIAL_TIMEOUT_173") {
		t.Fatalf("expected partial output on timeout, got %q", repTO.Modules[0].Steps[0].OutputTail)
	}
	childT := waitForPIDFile(t, pidT, 500*time.Millisecond)
	if !waitForProcessExit(childT, 2*time.Second) {
		_ = syscall.Kill(childT, syscall.SIGKILL)
		t.Fatalf("timed-out child pid %d is still alive", childT)
	}
	chkTO, err := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateWorktree, Modules: []string{"a"}})
	if err != nil || chkTO.AllCached {
		t.Fatalf("timed-out module must not be cached as passed: chk=%+v err=%v", chkTO, err)
	}

	// 3) Parallel --no-fail-fast: A times out while B completes normally and gets cached.
	pidT2 := filepath.Join(pidDir, "t2.pid")
	eff.Repo.Modules["a"] = config.ModuleConfig{
		Path:     "pkg/a",
		Parallel: true,
		TestCmd:  fmt.Sprintf("sleep 30 & echo $! > %q; wait", pidT2),
	}
	repNFF, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe, Jobs: 2, NoFailFast: true,
		Timeout: 300 * time.Millisecond,
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	byName = make(map[string]ModuleReport, len(repNFF.Modules))
	for _, m := range repNFF.Modules {
		byName[m.Name] = m
	}
	if byName["a"].Status != "failed" || byName["a"].Reason != "command_timeout" {
		t.Fatalf("expected module a command_timeout under --no-fail-fast, got %+v", byName["a"])
	}
	if byName["b"].Status != "passed" || !byName["b"].CacheGranted {
		t.Fatalf("expected module b passed and cached under --no-fail-fast, got %+v", byName["b"])
	}
	childT2 := waitForPIDFile(t, pidT2, 500*time.Millisecond)
	if !waitForProcessExit(childT2, 2*time.Second) {
		_ = syscall.Kill(childT2, syscall.SIGKILL)
		t.Fatalf("timed-out child pid %d is still alive", childT2)
	}

	// 4) Paired recovery: fix module A and rerun with --timeout 5s -> passes and caches.
	eff.Repo.Modules["a"] = config.ModuleConfig{Path: "pkg/a", Parallel: true, TestCmd: "echo A_OK"}
	repFix, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe, Jobs: 2, Timeout: 5 * time.Second,
	})
	if err != nil || !repFix.OK {
		t.Fatalf("expected recovery pass with --timeout 5s, got rep=%+v err=%v", repFix, err)
	}
}

func TestIssue173GoJSONTargetedRerunNoJUnitAndFallback(t *testing.T) {
	runScopedCase := func(t *testing.T, repoLevel bool) {
		t.Helper()
		root := testutil.InitTempGitRepo(t)
		runLog := filepath.Join(t.TempDir(), "runs.log")
		cfgText := `trunk: v4
modules:
  app:
    path: pkg
    test_cmd: "go test -count=1 ./pkg/..."
`
		if repoLevel {
			cfgText = `trunk: v4
verification:
  test_cmd: "go test -count=1 ./pkg/..."
modules:
  app:
    path: pkg
`
		}
		writeFileRel(t, root, ".mdf/config.yaml", cfgText)
		writeFileRel(t, root, "go.mod", "module example.com/dup173\n\ngo 1.23\n")
		writeFileRel(t, root, "pkg/p1/p1_test.go", fmt.Sprintf(`package p1

import (
	"os"
	"testing"
)

func TestDup(t *testing.T) {
	f, _ := os.OpenFile(%q, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	_, _ = f.WriteString("p1:TestDup\n")
	_ = f.Close()
}
`, runLog))
		writeTestP2 := func(fail bool) {
			failLine := ""
			if fail {
				failLine = `t.Fatalf("BOOM_P2_173")`
			}
			writeFileRel(t, root, "pkg/p2/p2_test.go", fmt.Sprintf(`package p2

import (
	"os"
	"testing"
)

func TestDup(t *testing.T) {
	f, _ := os.OpenFile(%q, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	_, _ = f.WriteString("p2:TestDup\n")
	_ = f.Close()
	%s
}
`, runLog, failLine))
		}
		writeTestP2(true)
		runGit(t, root, "add", ".")
		runGit(t, root, "commit", "-m", "init go dup")
		runGit(t, root, "branch", "-M", "v4")
		runGit(t, root, "checkout", "-b", "feat/gojson173")
		writeFileRel(t, root, "pkg/p2/touch.go", "package p2\n")
		runGit(t, root, "add", "pkg/p2/touch.go")
		runGit(t, root, "commit", "-m", "feat: trigger")

		repo, eff, probe := probeAndOpts(t, root)
		readRuns := func() string {
			b, _ := os.ReadFile(runLog)
			return string(b)
		}
		clearRuns := func() { _ = os.Remove(runLog) }

		// 1) Full verify fails with readable output (no raw JSON Action framing) and stores exact (pkg/p2, TestDup).
		repFail, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		var mr ModuleReport
		if repoLevel {
			mr = *repFail.RepoVerification
		} else {
			mr = repFail.Modules[0]
		}
		if !strings.Contains(mr.Steps[0].OutputTail, "BOOM_P2_173") || strings.Contains(mr.Steps[0].OutputTail, `"Action":`) {
			t.Fatalf("expected readable Go test output without JSON framing, got %q", mr.Steps[0].OutputTail)
		}
		runs1 := readRuns()
		if !strings.Contains(runs1, "p1:TestDup") || !strings.Contains(runs1, "p2:TestDup") {
			t.Fatalf("full verify should run both packages, got:\n%s", runs1)
		}

		// 2) Fix pkg/p2 and run --rerun-failed -> ONLY pkg/p2 TestDup runs; full suite cache NOT promoted!
		writeTestP2(false)
		repo, eff, probe = probeAndOpts(t, root)
		clearRuns()
		repRerun, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, RerunFailed: true})
		if err != nil || !repRerun.OK || repRerun.SuiteComplete || !repRerun.FullVerifyRequired {
			t.Fatalf("targeted rerun failed or promoted suite: rep=%+v err=%v", repRerun, err)
		}
		var rmr ModuleReport
		if repoLevel {
			rmr = *repRerun.RepoVerification
		} else {
			rmr = repRerun.Modules[0]
		}
		if rmr.RerunStrategy != "targeted_argv" || rmr.PreciseFilter == nil || !*rmr.PreciseFilter {
			t.Fatalf("expected targeted_argv precise rerun, got %+v", rmr)
		}
		runs2 := readRuns()
		if !strings.Contains(runs2, "p2:TestDup") || strings.Contains(runs2, "p1:TestDup") {
			t.Fatalf("rerun must run ONLY p2:TestDup, got:\n%s", runs2)
		}
		chkAfterRerun, err := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateWorktree})
		if err != nil || chkAfterRerun.AllCached {
			t.Fatalf("targeted rerun pass must NOT promote full cache: chk=%+v err=%v", chkAfterRerun, err)
		}

		// 3) Full verify runs both packages, passes, caches; next verify hits cache (0 dispatches).
		clearRuns()
		repFull, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe})
		if err != nil || !repFull.OK || !repFull.SuiteComplete {
			t.Fatalf("full verify after fix failed: rep=%+v err=%v", repFull, err)
		}
		runs3 := readRuns()
		if !strings.Contains(runs3, "p1:TestDup") || !strings.Contains(runs3, "p2:TestDup") {
			t.Fatalf("full verify should run both packages, got:\n%s", runs3)
		}
		repHit, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe})
		if err != nil || !repHit.OK || repHit.DispatchedCommands != 0 {
			t.Fatalf("expected cache hit with 0 dispatches, got rep=%+v err=%v", repHit, err)
		}
	}

	t.Run("module_level", func(t *testing.T) { runScopedCase(t, false) })
	t.Run("repo_level", func(t *testing.T) { runScopedCase(t, true) })

	t.Run("compile_error_and_wrapper_fallback", func(t *testing.T) {
		// A) extractFailedTestsFromGoJSON: build-fail on pkg/p1 alongside test fail on pkg/p2 => suiteErr=true.
		sum := newGoTestJSONSummary()
		input := strings.Join([]string{
			`{"Action":"build-output","Package":"example.com/m/pkg/p1","Output":"undefined: nope\n"}`,
			`{"Action":"build-fail","Package":"example.com/m/pkg/p1"}`,
			`{"Action":"output","Package":"example.com/m/pkg/p2","Test":"TestDup","Output":"--- FAIL: TestDup\n"}`,
			`{"Action":"fail","Package":"example.com/m/pkg/p2","Test":"TestDup"}`,
			`{"Action":"fail","Package":"example.com/m/pkg/p2"}`,
			"raw trailing line",
		}, "\n") + "\n"
		if err := mergeGoTestJSONEvents(&sum, []byte(input)); err == nil {
			t.Fatalf("expected parse error for raw trailing line")
		}
		if !strings.Contains(sum.ReadableOut.String(), "undefined: nope") || !strings.Contains(sum.ReadableOut.String(), "raw trailing line") {
			t.Fatalf("ReadableOut must keep both build-output and raw line, got %q", sum.ReadableOut.String())
		}
		targets, suiteErr := extractFailedTestsFromGoJSON(sum)
		if !suiteErr || len(targets) != 1 || targets[0].Pkg != "example.com/m/pkg/p2" {
			t.Fatalf("build-fail must trigger conservative suiteErr=true, got targets=%+v suiteErr=%v", targets, suiteErr)
		}

		// B) splitGoTestFlagsAndPkgs unknown flag followed by non-flag conservatively refuses replacement.
		if _, _, ok := splitGoTestFlagsAndPkgs([]string{"-customflag", "val", "./pkg/..."}); ok {
			t.Fatalf("unknown flag followed by value should refuse package replacement")
		}

		// C) Wrapper script without JUnit unsets inherited MDF_RERUN_TESTS and reports honest fallback.
		root := testutil.InitTempGitRepo(t)
		envDump := filepath.Join(t.TempDir(), "env.txt")
		wrap := filepath.Join(t.TempDir(), "wrap.sh")
		if err := os.WriteFile(wrap, []byte(fmt.Sprintf("#!/bin/sh\nif [ -z \"${MDF_RERUN_TESTS+x}\" ]; then echo UNSET > %q; else echo \"SET:$MDF_RERUN_TESTS\" > %q; fi\nexit 0\n", envDump, envDump)), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFileRel(t, root, ".mdf/config.yaml", fmt.Sprintf(`trunk: v4
modules:
  wrap:
    path: pkg/w
    test_cmd: "sh %s"
`, wrap))
		writeFileRel(t, root, "pkg/w/w.go", "package w\n")
		runGit(t, root, "add", ".")
		runGit(t, root, "commit", "-m", "init wrapper")
		runGit(t, root, "branch", "-M", "v4")
		runGit(t, root, "checkout", "-b", "feat/wrap173")
		writeFileRel(t, root, "pkg/w/w.go", "package w\n// c\n")
		runGit(t, root, "add", ".")
		runGit(t, root, "commit", "-m", "feat: wrap")

		repo, eff, probe := probeAndOpts(t, root)
		_, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe,
			Runner: &mockRunner{fn: func(_ context.Context, _ CommandSpec) (CommandResult, error) {
				return CommandResult{ExitCode: 1, Stderr: []byte("wrap fail")}, nil
			}},
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		t.Setenv("MDF_RERUN_TESTS", "STALE_VALUE")
		repR, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, RerunFailed: true})
		if err != nil || !repR.OK {
			t.Fatalf("wrapper rerun failed: rep=%+v err=%v", repR, err)
		}
		mr := repR.Modules[0]
		if mr.RerunStrategy != "module_full_test_cmd" || mr.PreciseFilter == nil || *mr.PreciseFilter || mr.FallbackReason != "suite_level_error" {
			t.Fatalf("expected honest suite_level_error fallback, got %+v", mr)
		}
		dumped, _ := os.ReadFile(envDump)
		if strings.TrimSpace(string(dumped)) != "UNSET" {
			t.Fatalf("expected inherited MDF_RERUN_TESTS to be unset on suite_level_error, got %q", string(dumped))
		}
	})
}

func TestIssue173ValidateOptionsNegativeTimeout(t *testing.T) {
	t.Parallel()
	testutil.AssertErrCode(t, validateOptions(Options{Timeout: -time.Second}), errcode.ErrInvalidUsage)
	if err := validateOptions(Options{Timeout: time.Second}); err != nil {
		t.Fatalf("expected valid positive timeout to pass, got %v", err)
	}
}

func TestIssue173GoJSONSafetyAndRerunMatrix(t *testing.T) {
	t.Run("path_override_uses_mock_go_via_shell", func(t *testing.T) {
		t.Parallel()
		root := testutil.InitTempGitRepo(t)
		tcDir := filepath.Join(t.TempDir(), "toolchain")
		if err := os.MkdirAll(tcDir, 0o755); err != nil {
			t.Fatal(err)
		}
		callsFile := filepath.Join(t.TempDir(), "mock-go.calls")
		mockGo := filepath.Join(tcDir, "go")
		if err := os.WriteFile(mockGo, []byte(fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\nexit 13\n", callsFile)), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := fmt.Sprintf("PATH=%s:/usr/bin:/bin go test -count=1 ./pkg/...", tcDir)
		writeFileRel(t, root, ".mdf/config.yaml", fmt.Sprintf("trunk: v4\nmodules:\n  app:\n    path: pkg\n    test_cmd: %q\n", cmd))
		writeFileRel(t, root, "go.mod", "module example.com/path173\n\ngo 1.23\n")
		writeFileRel(t, root, "pkg/a/a_test.go", "package a\nimport \"testing\"\nfunc TestOK(t *testing.T) {}\n")
		runGit(t, root, "add", ".")
		runGit(t, root, "commit", "-m", "init")
		runGit(t, root, "branch", "-M", "v4")
		runGit(t, root, "checkout", "-b", "feat/path173")
		writeFileRel(t, root, "pkg/a/touch.go", "package a\n")
		runGit(t, root, "add", "pkg/a/touch.go")
		runGit(t, root, "commit", "-m", "feat: touch")

		repo, eff, probe := probeAndOpts(t, root)
		rep, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if rep.Modules[0].Steps[0].ExitCode != 13 || rep.Modules[0].CacheGranted {
			t.Fatalf("expected mock go exit 13 without green cache, got %+v", rep.Modules[0])
		}
		rawCalls, _ := os.ReadFile(callsFile)
		if !strings.Contains(string(rawCalls), "test -count=1 ./pkg/...") {
			t.Fatalf("mock go was not invoked via PATH override: %q", string(rawCalls))
		}
		chk, _ := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateWorktree})
		if chk.AllCached {
			t.Fatalf("failed mock go must not grant cache")
		}
	})

	t.Run("dash_C_stays_on_shell", func(t *testing.T) {
		t.Parallel()
		root := testutil.InitTempGitRepo(t)
		writeFileRel(t, root, ".mdf/config.yaml", "trunk: v4\nmodules:\n  app:\n    path: pkg\n    test_cmd: \"go test -C pkg -count=1 ./...\"\n")
		writeFileRel(t, root, "pkg/go.mod", "module example.com/c173\n\ngo 1.23\n")
		writeFileRel(t, root, "pkg/a/a_test.go", "package a\nimport \"testing\"\nfunc TestOK(t *testing.T) {}\n")
		writeFileRel(t, root, "pkg/b/b_test.go", "package b\nimport \"testing\"\nfunc TestOK(t *testing.T) {}\n")
		runGit(t, root, "add", ".")
		runGit(t, root, "commit", "-m", "init")
		runGit(t, root, "branch", "-M", "v4")
		runGit(t, root, "checkout", "-b", "feat/c173")
		writeFileRel(t, root, "pkg/a/touch.go", "package a\n")
		runGit(t, root, "add", "pkg/a/touch.go")
		runGit(t, root, "commit", "-m", "feat: touch")

		repo, eff, probe := probeAndOpts(t, root)
		rep, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe})
		if err != nil || !rep.OK {
			t.Fatalf("go test -C must pass via shell without inserting -json before -C: rep=%+v err=%v", rep, err)
		}
	})

	t.Run("explicit_json_readable_and_single_json_rerun", func(t *testing.T) {
		t.Parallel()
		root := testutil.InitTempGitRepo(t)
		runLog := filepath.Join(t.TempDir(), "runs.log")
		writeFileRel(t, root, ".mdf/config.yaml", "trunk: v4\nmodules:\n  app:\n    path: pkg\n    test_cmd: \"go test -json -count=1 ./pkg/...\"\n")
		writeFileRel(t, root, "go.mod", "module example.com/j173\n\ngo 1.23\n")
		writeFileRel(t, root, "pkg/a/a_test.go", fmt.Sprintf("package a\nimport (\n\t\"os\"\n\t\"testing\"\n)\nfunc TestSame(t *testing.T) { f, _ := os.OpenFile(%q, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); _, _ = f.WriteString(\"a:TestSame\\n\"); _ = f.Close() }\n", runLog))
		writeB := func(fail bool) {
			fLine := ""
			if fail {
				fLine = `t.Fatalf("BOOM_JSON_173")`
			}
			writeFileRel(t, root, "pkg/b/b_test.go", fmt.Sprintf("package b\nimport (\n\t\"os\"\n\t\"testing\"\n)\nfunc TestSame(t *testing.T) { f, _ := os.OpenFile(%q, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); _, _ = f.WriteString(\"b:TestSame\\n\"); _ = f.Close(); %s }\n", runLog, fLine))
		}
		writeB(true)
		runGit(t, root, "add", ".")
		runGit(t, root, "commit", "-m", "init")
		runGit(t, root, "branch", "-M", "v4")
		runGit(t, root, "checkout", "-b", "feat/j173")
		writeFileRel(t, root, "pkg/b/touch.go", "package b\n")
		runGit(t, root, "add", "pkg/b/touch.go")
		runGit(t, root, "commit", "-m", "feat: touch")

		repo, eff, probe := probeAndOpts(t, root)
		repF, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if !strings.Contains(repF.Modules[0].Steps[0].OutputTail, "BOOM_JSON_173") || strings.Contains(repF.Modules[0].Steps[0].OutputTail, `"Action":`) {
			t.Fatalf("explicit -json should produce readable tail, got %q", repF.Modules[0].Steps[0].OutputTail)
		}

		writeB(false)
		_ = os.Remove(runLog)
		repo, eff, probe = probeAndOpts(t, root)
		repR, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, RerunFailed: true})
		if err != nil || !repR.OK {
			t.Fatalf("rerun failed: rep=%+v err=%v", repR, err)
		}
		mr := repR.Modules[0]
		if mr.RerunStrategy != "targeted_argv" || mr.PreciseFilter == nil || !*mr.PreciseFilter {
			t.Fatalf("expected targeted_argv for explicit -json, got %+v", mr)
		}
		jsonCnt, countCnt := 0, 0
		for _, tok := range mr.Steps[0].Argv {
			if tok == "-json" || tok == "-test.json" {
				jsonCnt++
			}
			if strings.HasPrefix(tok, "-count") || strings.HasPrefix(tok, "-test.count") {
				countCnt++
			}
		}
		if jsonCnt != 1 || countCnt != 1 {
			t.Fatalf("expected single -json and single -count=1, got argv=%v", mr.Steps[0].Argv)
		}
		runs, _ := os.ReadFile(runLog)
		if !strings.Contains(string(runs), "b:TestSame") || strings.Contains(string(runs), "a:TestSame") {
			t.Fatalf("expected ONLY b:TestSame, got %q", string(runs))
		}
	})

	t.Run("unknown_flag_falls_back_honestly", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			flagArg   string
			repoLevel bool
		}{
			{name: "separate_value", flagArg: "-customflag val"},
			{name: "equals_value", flagArg: "-customflag=value"},
			{name: "bool_flag", flagArg: "-update", repoLevel: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := testutil.InitTempGitRepo(t)
				runLog := filepath.Join(t.TempDir(), "runs.log")
				testCmd := fmt.Sprintf("go test -count=1 ./pkg/... %s", tc.flagArg)
				cfgText := fmt.Sprintf("trunk: v4\nmodules:\n  app:\n    path: pkg\n    test_cmd: %q\n", testCmd)
				if tc.repoLevel {
					cfgText = fmt.Sprintf("trunk: v4\nverification:\n  test_cmd: %q\nmodules:\n  app:\n    path: pkg\n", testCmd)
				}
				writeFileRel(t, root, ".mdf/config.yaml", cfgText)
				writeFileRel(t, root, "go.mod", "module example.com/u173\n\ngo 1.23\n")
				flagDecl := `var _ = flag.String("customflag", "", "")`
				if tc.flagArg == "-update" {
					flagDecl = `var _ = flag.Bool("update", false, "")`
				}
				writeFileRel(t, root, "pkg/a/a_test.go", fmt.Sprintf("package a\nimport (\n\t\"flag\"\n\t\"os\"\n\t\"testing\"\n)\n%s\nfunc TestSame(t *testing.T) { f, _ := os.OpenFile(%q, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); _, _ = f.WriteString(\"a:TestSame\\n\"); _ = f.Close() }\nfunc TestOther(t *testing.T) { f, _ := os.OpenFile(%q, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); _, _ = f.WriteString(\"a:TestOther\\n\"); _ = f.Close() }\n", flagDecl, runLog, runLog))
				writeB := func(fail bool) {
					fLine := ""
					if fail {
						fLine = `t.Fatalf("BOOM_U_173")`
					}
					writeFileRel(t, root, "pkg/b/b_test.go", fmt.Sprintf("package b\nimport (\n\t\"flag\"\n\t\"os\"\n\t\"testing\"\n)\n%s\nfunc TestSame(t *testing.T) { f, _ := os.OpenFile(%q, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); _, _ = f.WriteString(\"b:TestSame\\n\"); _ = f.Close(); %s }\nfunc TestOther(t *testing.T) { f, _ := os.OpenFile(%q, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); _, _ = f.WriteString(\"b:TestOther\\n\"); _ = f.Close() }\n", flagDecl, runLog, fLine, runLog))
				}
				writeB(true)
				runGit(t, root, "add", ".")
				runGit(t, root, "commit", "-m", "init")
				runGit(t, root, "branch", "-M", "v4")
				runGit(t, root, "checkout", "-b", "feat/u173")
				writeFileRel(t, root, "pkg/b/touch.go", "package b\n")
				runGit(t, root, "add", "pkg/b/touch.go")
				runGit(t, root, "commit", "-m", "feat: touch")

				repo, eff, probe := probeAndOpts(t, root)
				_, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe})
				testutil.AssertErrCode(t, err, ErrVerifyFailed)
				writeB(false)
				_ = os.Remove(runLog)
				repo, eff, probe = probeAndOpts(t, root)
				repR, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, RerunFailed: true})
				if err != nil || !repR.OK {
					t.Fatalf("rerun failed: rep=%+v err=%v", repR, err)
				}
				var mr ModuleReport
				if tc.repoLevel {
					mr = *repR.RepoVerification
				} else {
					mr = repR.Modules[0]
				}
				if mr.RerunStrategy != "module_full_test_cmd" || mr.PreciseFilter == nil || *mr.PreciseFilter {
					t.Fatalf("unknown flag %q must fall back with precise_filter=false, got %+v", tc.flagArg, mr)
				}
				runsBytes, _ := os.ReadFile(runLog)
				runs := string(runsBytes)
				for _, want := range []string{"a:TestSame", "a:TestOther", "b:TestSame", "b:TestOther"} {
					if !strings.Contains(runs, want) {
						t.Fatalf("fallback for %q should run full suite (missing %q), got:\n%s", tc.flagArg, want, runs)
					}
				}
			})
		}
	})

	t.Run("go_file_list_never_synthesizes_command_line_arguments", func(t *testing.T) {
		t.Parallel()
		root := testutil.InitTempGitRepo(t)
		writeFileRel(t, root, ".mdf/config.yaml", "trunk: v4\nmodules:\n  app:\n    path: pkg\n    test_cmd: \"go test -count=1 ./pkg/b/example_test.go\"\n")
		writeFileRel(t, root, "go.mod", "module example.com/f173\n\ngo 1.23\n")
		writeEx := func(fail bool) {
			fLine := ""
			if fail {
				fLine = `t.Fatalf("BOOM_FILE_173")`
			}
			writeFileRel(t, root, "pkg/b/example_test.go", fmt.Sprintf("package b\nimport \"testing\"\nfunc TestEx(t *testing.T) { %s }\n", fLine))
		}
		writeEx(true)
		runGit(t, root, "add", ".")
		runGit(t, root, "commit", "-m", "init")
		runGit(t, root, "branch", "-M", "v4")
		runGit(t, root, "checkout", "-b", "feat/f173")
		writeFileRel(t, root, "pkg/b/touch.go", "package b\n")
		runGit(t, root, "add", "pkg/b/touch.go")
		runGit(t, root, "commit", "-m", "feat: touch")

		repo, eff, probe := probeAndOpts(t, root)
		_, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		writeEx(false)
		repo, eff, probe = probeAndOpts(t, root)
		repR, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, RerunFailed: true})
		if err != nil || !repR.OK {
			t.Fatalf("file-list rerun failed: rep=%+v err=%v", repR, err)
		}
		mr := repR.Modules[0]
		if mr.RerunStrategy != "module_full_test_cmd" || mr.PreciseFilter == nil || *mr.PreciseFilter {
			t.Fatalf("file-list must fall back honestly, got %+v", mr)
		}
	})

	t.Run("wrapper_mixed_junit_suite_error_unsets_mdf_rerun_tests", func(t *testing.T) {
		root := testutil.InitTempGitRepo(t)
		envDump := filepath.Join(t.TempDir(), "env.txt")
		wrap := filepath.Join(t.TempDir(), "wrap.sh")
		if err := os.WriteFile(wrap, []byte(fmt.Sprintf("#!/bin/sh\nif [ -z \"${MDF_RERUN_TESTS+x}\" ]; then echo UNSET > %q; else echo \"SET:$MDF_RERUN_TESTS\" > %q; fi\nexit 0\n", envDump, envDump)), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFileRel(t, root, ".mdf/config.yaml", fmt.Sprintf("trunk: v4\nmodules:\n  wrap:\n    path: pkg/w\n    test_cmd: \"sh %s\"\n", wrap))
		writeFileRel(t, root, "pkg/w/w.go", "package w\n")
		runGit(t, root, "add", ".")
		runGit(t, root, "commit", "-m", "init")
		runGit(t, root, "branch", "-M", "v4")
		runGit(t, root, "checkout", "-b", "feat/mixj173")
		writeFileRel(t, root, "pkg/w/w.go", "package w\n// c\n")
		runGit(t, root, "add", "pkg/w/w.go")
		runGit(t, root, "commit", "-m", "feat: c")

		junitPath := filepath.Join(t.TempDir(), "mixed.xml")
		mixedXML := `<testsuite name="pkg/w" tests="2" failures="1" errors="1"><testcase classname="pkg/w" name="TestBroken"><failure/></testcase><testcase classname="pkg/w" name=" "><error/></testcase></testsuite>`
		if err := os.WriteFile(junitPath, []byte(mixedXML), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MDF_RERUN_TESTS", "STALE_VALUE")
		repo, eff, probe := probeAndOpts(t, root)
		repR, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, RerunFailed: true, JUnitPath: junitPath})
		if err != nil || !repR.OK {
			t.Fatalf("mixed junit rerun failed: rep=%+v err=%v", repR, err)
		}
		dumped, _ := os.ReadFile(envDump)
		if strings.TrimSpace(string(dumped)) != "UNSET" {
			t.Fatalf("mixed named+suite JUnit error must unset MDF_RERUN_TESTS, got %q", string(dumped))
		}
	})
}

func TestIssue173InRepoTmpDirAndRerunLogAttribution(t *testing.T) {
	t.Parallel()
	root := testutil.InitTempGitRepo(t)
	writeFileRel(t, root, ".mdf/config.yaml", "trunk: v4\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"echo ok\"\n")
	writeFileRel(t, root, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "init")
	runGit(t, root, "branch", "-M", "v4")
	runGit(t, root, "checkout", "-b", "feat/attr173")
	writeFileRel(t, root, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
	runGit(t, root, "add", "pkg/a/a.go")
	runGit(t, root, "commit", "-m", "feat: A")

	// 1) FailureLogDir inside repo worktree must fall back outside repo and keep git status clean.
	inRepoTmp := filepath.Join(root, "tmp")
	if err := os.MkdirAll(inRepoTmp, 0o755); err != nil {
		t.Fatal(err)
	}
	repo, eff, probe := probeAndOpts(t, root)
	repA, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe,
		PersistFailureLogs: true, FailureLogDir: inRepoTmp,
		Runner: &mockRunner{fn: func(_ context.Context, _ CommandSpec) (CommandResult, error) {
			return CommandResult{ExitCode: 1, Stderr: []byte("LOG_A_173")}, nil
		}},
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	p1 := repA.Modules[0].LogPath
	if p1 == "" || isPathInsideDir(p1, root) {
		t.Fatalf("failure log must be written outside repo worktree, got %q (root=%q)", p1, root)
	}
	t.Cleanup(func() { _ = os.Remove(p1) })
	_ = os.RemoveAll(inRepoTmp)
	stCmd := exec.Command("git", "status", "--porcelain")
	stCmd.Dir = root
	if stOut, _ := stCmd.Output(); strings.TrimSpace(string(stOut)) != "" {
		t.Fatalf("repo worktree must remain clean, got: %s", string(stOut))
	}

	// 2) A (lint fail P1) -> B (rerun test fail P2) -> A (status must still report (lint, P1)), for both module and repo scopes.
	for _, repoLevel := range []bool{false, true} {
		label := "module"
		if repoLevel {
			label = "repo"
		}
		t.Run("preserve_failed_step_"+label, func(t *testing.T) {
			r := testutil.InitTempGitRepo(t)
			cfg := "trunk: v4\nmodules:\n  a:\n    path: pkg/a\n    lint_cmd: \"echo lint\"\n    test_cmd: \"echo test\"\n"
			if repoLevel {
				cfg = "trunk: v4\nverification:\n  lint_cmd: \"echo lint\"\n  test_cmd: \"echo test\"\nmodules:\n  a:\n    path: pkg/a\n"
			}
			writeFileRel(t, r, ".mdf/config.yaml", cfg)
			writeFileRel(t, r, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
			runGit(t, r, "add", ".")
			runGit(t, r, "commit", "-m", "init")
			runGit(t, r, "branch", "-M", "v4")
			runGit(t, r, "checkout", "-b", "feat/lintstep-"+label)
			writeFileRel(t, r, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
			runGit(t, r, "add", "pkg/a/a.go")
			runGit(t, r, "commit", "-m", "feat: A")

			rpA, efA, prA := probeAndOpts(t, r)
			repA, err := Run(context.Background(), Options{
				Repo: rpA, EffectiveConfig: efA, Probe: prA,
				PersistFailureLogs: true,
				Runner: &mockRunner{fn: func(_ context.Context, _ CommandSpec) (CommandResult, error) {
					return CommandResult{ExitCode: 7, Stderr: []byte("LINT_ERR_173")}, nil
				}},
			})
			testutil.AssertErrCode(t, err, ErrVerifyFailed)
			var p1 string
			if repoLevel {
				p1 = repA.RepoVerification.LogPath
			} else {
				p1 = repA.Modules[0].LogPath
			}
			if p1 == "" {
				t.Fatalf("expected P1 lint log path")
			}
			t.Cleanup(func() { _ = os.Remove(p1) })

			writeFileRel(t, r, "pkg/a/a.go", "package a\nfunc F() int { return 3 }\n")
			rpB, efB, prB := probeAndOpts(t, r)
			repB, err := Run(context.Background(), Options{
				Repo: rpB, EffectiveConfig: efB, Probe: prB,
				RerunFailed: true, PersistFailureLogs: true,
				Runner: &mockRunner{fn: func(_ context.Context, _ CommandSpec) (CommandResult, error) {
					return CommandResult{ExitCode: 9, Stderr: []byte("TEST_RERUN_ERR_173")}, nil
				}},
			})
			testutil.AssertErrCode(t, err, ErrVerifyFailed)
			var p2 string
			if repoLevel {
				p2 = repB.RepoVerification.LogPath
			} else {
				p2 = repB.Modules[0].LogPath
			}
			if p2 == "" || p2 == p1 {
				t.Fatalf("expected distinct P2 rerun log path, got p1=%q p2=%q", p1, p2)
			}
			t.Cleanup(func() { _ = os.Remove(p2) })
			chkB, _ := CheckCache(Options{Repo: rpB, EffectiveConfig: efB, Probe: prB, Candidate: CandidateWorktree})
			if len(chkB.FailureLogs) != 0 {
				t.Fatalf("status on B must not surface A's digest log, got %+v", chkB.FailureLogs)
			}

			writeFileRel(t, r, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
			rpA2, efA2, prA2 := probeAndOpts(t, r)
			chkA2, _ := CheckCache(Options{Repo: rpA2, EffectiveConfig: efA2, Probe: prA2, Candidate: CandidateWorktree})
			if len(chkA2.FailureLogs) != 1 || chkA2.FailureLogs[0].Path != p1 || chkA2.FailureLogs[0].Step != "lint" {
				t.Fatalf("status restored on A must keep (lint, P1=%q), got %+v", p1, chkA2.FailureLogs)
			}
			if body, _ := os.ReadFile(p1); !strings.Contains(string(body), "LINT_ERR_173") {
				t.Fatalf("P1 should still contain original lint error, got %q", string(body))
			}

			// Recovery clears failure logs.
			repRec, err := Run(context.Background(), Options{
				Repo: rpA2, EffectiveConfig: efA2, Probe: prA2,
				Runner: &mockRunner{fn: func(_ context.Context, _ CommandSpec) (CommandResult, error) {
					return CommandResult{ExitCode: 0}, nil
				}},
			})
			if err != nil || !repRec.OK {
				t.Fatalf("recovery failed: rep=%+v err=%v", repRec, err)
			}
			chkRec, _ := CheckCache(Options{Repo: rpA2, EffectiveConfig: efA2, Probe: prA2, Candidate: CandidateWorktree})
			if !chkRec.AllCached || len(chkRec.FailureLogs) != 0 {
				t.Fatalf("recovery should clear failure logs: %+v", chkRec)
			}
		})
	}
}
