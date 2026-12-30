package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
	"github.com/no7mks/mdf/internal/verify"
	"github.com/no7mks/mdf/internal/workitem"
)

func TestCLISlimAReleaseRequireTestMergeDryRun(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	scriptPath := filepath.Join(tmp, "run_junit.sh")
	script := `#!/bin/sh
set -eu
cat > "$MDF_JUNIT_XML" <<'EOF'
<testsuite name="pkg/app" tests="1" failures="0" errors="0"><testcase classname="pkg/app" name="TestReq"/></testsuite>
EOF
exit 0
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := fmt.Sprintf("trunk: v4\nmerge_mode: local\nmodules:\n  app:\n    path: pkg/app\n    docs: none\n    test_cmd: \"sh %s\"\n", scriptPath)
	baseDir, repoDir, _ := initDeliveryRepoWithBare(t, cfgYAML)
	writeFileDel(t, repoDir, "pkg/app/app.go", "package app\n")
	runGitDel(t, repoDir, "add", ".")
	runGitDel(t, repoDir, "commit", "-m", "chore: base")
	runGitDel(t, repoDir, "checkout", "-b", "feat/rel-req-cli")
	writeFileDel(t, repoDir, "pkg/app/app.go", "package app\n// change\n")
	runGitDel(t, repoDir, "add", ".")
	runGitDel(t, repoDir, "commit", "-m", "fix: app")

	reg := buildTestWorkItemRegistry(newInMemForgeClient(nil))
	// 1) Normal branch: verify --release --require-test app:TestReq
	if code, out, errS := runInProcCLI(reg, repoDir, "verify", "--release", "--require-test", "app:TestReq"); code != 0 || errS != "" {
		t.Fatalf("verify --release --require-test failed: code=%d out=%s err=%s", code, out, errS)
	}
	// 2) Normal verify hits cache (0 dispatches) and pass cr/fa; merge --dry-run MUST pass!
	passAllThreeInProc(t, reg, repoDir)
	snap := testutil.SnapshotDir(t, baseDir)
	code, mOut, mErr := runInProcCLI(reg, repoDir, "merge", "--dry-run", "--require-test", "app:TestReq")
	if code != 0 || mErr != "" || !strings.Contains(mOut, `"status": "dry_run"`) {
		t.Fatalf("merge --dry-run should reuse release recorded test via selectCacheEntry: code=%d out=%s err=%s", code, mOut, mErr)
	}
	testutil.AssertRepoUnchanged(t, baseDir, snap)

	// 3) Negative (#103): unrecorded required test still blocks with empty stdout and zero side effects.
	code, bOut, bErr := runInProcCLI(reg, repoDir, "merge", "--dry-run", "--require-test", "app:TestMissing")
	testutil.AssertExitErrCode(t, code, bOut, bErr, 1, workitem.ErrWorkItemBlocked)
	testutil.AssertRepoUnchanged(t, baseDir, snap)

	// 4) Paired recovery call in the same repo still passes.
	code, mOut, mErr = runInProcCLI(reg, repoDir, "merge", "--dry-run", "--require-test", "app:TestReq")
	if code != 0 || mErr != "" || !strings.Contains(mOut, `"status": "dry_run"`) {
		t.Fatalf("paired recovery merge --dry-run failed: code=%d out=%s err=%s", code, mOut, mErr)
	}
}

func TestCLISlimAReleaseManualSupportPatchParity(t *testing.T) {
	t.Parallel()
	cfgYAML := `trunk: v4
merge_mode: local
verification:
  release:
    manual:
      - tests/playbooks/rel.md
modules:
  app:
    path: pkg/app
    docs: none
    test_cmd: "echo ok"
`
	_, repoDir, bare := initDeliveryRepoWithBare(t, cfgYAML)
	runGitDel(t, repoDir, "remote", "add", "origin", bare)
	writeFileDel(t, repoDir, "pkg/app/app.go", "package app\n")
	writeFileDel(t, repoDir, "tests/playbooks/rel.md", "---\nsuites: [release]\n---\n\nCheck.\n")
	writeFileDel(t, repoDir, "CHANGELOG.md", "# Changelog\n\n## [1.1.0] - 2026-12-30\n\n### Added\n\n- init\n")
	runGitDel(t, repoDir, "add", ".")
	runGitDel(t, repoDir, "commit", "-m", "chore: base")
	runGitDel(t, repoDir, "push", "-u", "origin", "v4")
	runGitDel(t, repoDir, "checkout", "-b", "support/1.1")
	runGitDel(t, repoDir, "push", "-u", "origin", "support/1.1")

	reg := defaultRegistry
	if code, out, errS := runInProcCLI(reg, repoDir, "verify", "--release", "--confirm-manual"); code != 0 || errS != "" {
		t.Fatalf("support verify --release --confirm-manual failed: code=%d out=%s err=%s", code, out, errS)
	}

	// Create patch branch at exact support HEAD targeting support/1.1.
	startCode, startOut, startErr := runInProcCLI(reg, repoDir, "start", "fix/p1", "--support", "1.1")
	if startCode != 0 || startErr != "" {
		t.Fatalf("start fix/p1 --support 1.1 failed: code=%d out=%s err=%s", startCode, startOut, startErr)
	}
	patchDir := repoDir
	var sEnv struct {
		Data struct {
			WorktreePath string `json:"worktree_path"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(startOut), &sEnv); err == nil && sEnv.Data.WorktreePath != "" {
		patchDir = sEnv.Data.WorktreePath
	}
	if br := strings.TrimSpace(runGitDel(t, patchDir, "branch", "--show-current")); br != "fix/p1" {
		t.Fatalf("expected patchDir %q on branch fix/p1, got %q (startOut=%s)", patchDir, br, startOut)
	}

	// verify --release on patch branch (with approved support fallback) must report confirmed=true,
	// matching publish --target support/1.1 --dry-run!
	code, vOut, vErr := runInProcCLI(reg, patchDir, "verify", "--release")
	if code != 0 || vErr != "" {
		t.Fatalf("patch verify --release failed: code=%d out=%s err=%s", code, vOut, vErr)
	}
	var vEnv struct {
		Data struct {
			ReleaseManual *verify.ReleaseManualReport `json:"release_manual"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(vOut), &vEnv); err != nil || vEnv.Data.ReleaseManual == nil || !vEnv.Data.ReleaseManual.Confirmed {
		t.Fatalf("patch verify --release must match support manual confirmation: err=%v out=%s", err, vOut)
	}
	if code, pOut, pErr := runInProcCLI(reg, patchDir, "publish", "1.1.0", "--target", "support/1.1", "--dry-run"); code != 0 || pErr != "" {
		t.Fatalf("publish --target support/1.1 --dry-run from patchDir failed: code=%d out=%s err=%s", code, pOut, pErr)
	}
	if code, pOut, pErr := runInProcCLI(reg, repoDir, "publish", "1.1.0", "--target", "support/1.1", "--dry-run"); code != 0 || pErr != "" {
		t.Fatalf("publish --target support/1.1 --dry-run from support repoDir failed: code=%d out=%s err=%s", code, pOut, pErr)
	}
}

func TestCLISlimARerunReleaseOnlyInvalidatesMerge(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	runnerPath := filepath.Join(tmp, "runner.sh")
	stateDir := t.TempDir()
	covFile := filepath.Join(stateDir, "cov.txt")
	failFile := filepath.Join(stateDir, "fail.txt")
	runnerScript := fmt.Sprintf(`#!/bin/sh
set -eu
cov=$(cat %q)
fail=$(cat %q)
printf '{"metrics":{"lines":{"covered":%%s,"total":100}}}' "$cov" > "$MDF_COVERAGE_OUT"
f=''
if [ "$fail" = "1" ]; then f='<failure message="rerun failed"/>'; fi
printf '<testsuite name="pkg/a" tests="1" failures="%%s"><testcase classname="pkg/a" name="TestReq">%%s</testcase></testsuite>' "$fail" "$f" > "$MDF_JUNIT_XML"
exit 0
`, covFile, failFile)
	if err := os.WriteFile(runnerPath, []byte(runnerScript), 0o755); err != nil {
		t.Fatal(err)
	}
	prevXML := filepath.Join(tmp, "previous.xml")
	if err := os.WriteFile(prevXML, []byte(`<testsuite name="pkg/a" tests="1" failures="1"><testcase classname="pkg/a" name="TestReq"><failure message="previous"/></testcase></testsuite>`), 0o600); err != nil {
		t.Fatal(err)
	}
	setState := func(cov string, fail string) {
		if err := os.WriteFile(covFile, []byte(cov), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(failFile, []byte(fail), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, isRepo := range []bool{false, true} {
		scopeName := "module"
		cfgYAML := fmt.Sprintf("trunk: v4\nmerge_mode: local\nmodules:\n  a:\n    path: pkg/a\n    docs: none\n    test_cmd: \"sh %s $MDF_COVERAGE_OUT\"\n    coverage_targets:\n      lines: 90\n    release:\n      coverage_targets:\n        lines: 80\n", runnerPath)
		if isRepo {
			scopeName = "repo"
			cfgYAML = fmt.Sprintf("trunk: v4\nmerge_mode: local\nverification:\n  test_cmd: \"sh %s $MDF_COVERAGE_OUT\"\n  coverage_targets:\n    lines: 90\n  release:\n    coverage_targets:\n      lines: 80\nmodules:\n  a:\n    path: pkg/a\n    docs: none\n", runnerPath)
		}
		t.Run(scopeName, func(t *testing.T) {
			// Cannot run subtests sharing stateDir in parallel.
			baseDir, repoDir, _ := initDeliveryRepoWithBare(t, cfgYAML)
			writeFileDel(t, repoDir, "pkg/a/a.go", "package a\n")
			runGitDel(t, repoDir, "add", ".")
			runGitDel(t, repoDir, "commit", "-m", "chore: base")
			runGitDel(t, repoDir, "checkout", "-b", "feat/rel-inv")
			writeFileDel(t, repoDir, "pkg/a/a.go", "package a\n// A\n")
			runGitDel(t, repoDir, "add", ".")
			runGitDel(t, repoDir, "commit", "-m", "fix: A")

			reg := buildTestWorkItemRegistry(newInMemForgeClient(nil))
			setState("95", "0")
			if code, out, errS := runInProcCLI(reg, repoDir, "verify", "--release", "--require-test", "a:TestReq"); code != 0 || errS != "" {
				t.Fatalf("verify --release failed: code=%d out=%s err=%s", code, out, errS)
			}
			passAllThreeInProc(t, reg, repoDir)
			snap := testutil.SnapshotDir(t, baseDir)
			if code, out, errS := runInProcCLI(reg, repoDir, "merge", "--dry-run", "--require-test", "a:TestReq"); code != 0 || errS != "" || !strings.Contains(out, `"status": "dry_run"`) {
				t.Fatalf("initial merge --dry-run failed: code=%d out=%s err=%s", code, out, errS)
			}
			testutil.AssertRepoUnchanged(t, baseDir, snap)

			// 1) external --junit rerun fails on A (only release green, daily empty).
			setState("95", "1")
			code, rOut, rErr := runInProcCLI(reg, repoDir, "verify", "--rerun-failed", "--junit", prevXML)
			if code != 1 || !strings.Contains(rErr, string(verify.ErrVerifyFailed)) || !strings.Contains(rOut, `"reason": "junit_report_failed"`) {
				t.Fatalf("expected ERR_VERIFY_FAILED junit_report_failed: code=%d out=%s err=%s", code, rOut, rErr)
			}
			snapAfterFail := testutil.SnapshotDir(t, baseDir)
			mCode, mOut, mErr := runInProcCLI(reg, repoDir, "merge", "--dry-run", "--require-test", "a:TestReq")
			testutil.AssertExitErrCode(t, mCode, mOut, mErr, 1, errcode.ErrDeliveryBlocked)
			testutil.AssertRepoUnchanged(t, baseDir, snapAfterFail)

			// Full re-verify restores green and merge --dry-run.
			setState("95", "0")
			if code, out, errS := runInProcCLI(reg, repoDir, "verify", "--full", "--require-test", "a:TestReq"); code != 0 || errS != "" {
				t.Fatalf("full recovery failed: code=%d out=%s err=%s", code, out, errS)
			}
			if code, out, errS := runInProcCLI(reg, repoDir, "merge", "--dry-run", "--require-test", "a:TestReq"); code != 0 || errS != "" || !strings.Contains(out, `"status": "dry_run"`) {
				t.Fatalf("recovered merge --dry-run failed: code=%d out=%s err=%s", code, out, errS)
			}

			// 2) switch: daily A CovOnlyLow, commit B, release B green, bare rerun fails on B.
			setState("85", "0")
			if code, out, errS := runInProcCLI(reg, repoDir, "verify", "--full", "--no-cache", "--require-test", "a:TestReq"); code != 1 || !strings.Contains(errS, string(verify.ErrVerifyFailed)) {
				t.Fatalf("expected daily A 85%% failure: code=%d out=%s err=%s", code, out, errS)
			}
			writeFileDel(t, repoDir, "pkg/a/a.go", "package a\n// B\n")
			runGitDel(t, repoDir, "add", ".")
			runGitDel(t, repoDir, "commit", "-m", "fix: B")
			setState("95", "0")
			if code, out, errS := runInProcCLI(reg, repoDir, "verify", "--release", "--require-test", "a:TestReq"); code != 0 || errS != "" {
				t.Fatalf("release B failed: code=%d out=%s err=%s", code, out, errS)
			}
			passAllThreeInProc(t, reg, repoDir)
			setState("95", "1")
			code, rOut, rErr = runInProcCLI(reg, repoDir, "verify", "--rerun-failed")
			if code != 1 || !strings.Contains(rErr, string(verify.ErrVerifyFailed)) || !strings.Contains(rOut, `"reason": "junit_report_failed"`) {
				t.Fatalf("expected bare rerun B junit_report_failed: code=%d out=%s err=%s", code, rOut, rErr)
			}
			snapB := testutil.SnapshotDir(t, baseDir)
			mCode, mOut, mErr = runInProcCLI(reg, repoDir, "merge", "--dry-run", "--require-test", "a:TestReq")
			testutil.AssertExitErrCode(t, mCode, mOut, mErr, 1, errcode.ErrDeliveryBlocked)
			testutil.AssertRepoUnchanged(t, baseDir, snapB)

			// 3) return: both slots hold B (release 85%, daily 85% CovOnlyLow), dirty C rerun fails, revert to B keeps 0-dispatch release hit.
			setState("85", "0")
			if code, out, errS := runInProcCLI(reg, repoDir, "verify", "--release", "--no-cache", "--require-test", "a:TestReq"); code != 0 || errS != "" {
				t.Fatalf("release B 85%% failed: code=%d out=%s err=%s", code, out, errS)
			}
			if code, out, errS := runInProcCLI(reg, repoDir, "verify", "--full", "--no-cache", "--require-test", "a:TestReq"); code != 1 || !strings.Contains(errS, string(verify.ErrVerifyFailed)) {
				t.Fatalf("daily B 85%% expected fail: code=%d out=%s err=%s", code, out, errS)
			}
			writeFileDel(t, repoDir, "pkg/a/a.go", "package a\n// dirty C\n")
			setState("85", "1")
			if code, out, errS := runInProcCLI(reg, repoDir, "verify", "--rerun-failed"); code != 1 || !strings.Contains(errS, string(verify.ErrVerifyFailed)) {
				t.Fatalf("dirty C rerun expected fail: code=%d out=%s err=%s", code, out, errS)
			}
			writeFileDel(t, repoDir, "pkg/a/a.go", "package a\n// B\n")
			setState("85", "0")
			if code, out, errS := runInProcCLI(reg, repoDir, "verify", "--release", "--require-test", "a:TestReq"); code != 0 || errS != "" || !strings.Contains(out, `"dispatched_commands": 0`) {
				t.Fatalf("revert to B must keep 0-dispatch release hit: code=%d out=%s err=%s", code, out, errS)
			}
		})
	}
}
