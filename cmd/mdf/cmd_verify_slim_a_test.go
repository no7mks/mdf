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

func assertVerifyErrJSON(t *testing.T, code int, out, errS, wantReason string, wantDispatched int) {
	t.Helper()
	wantPrefix := "mdf: [" + string(verify.ErrVerifyFailed) + "]"
	if code != 1 || !strings.HasPrefix(errS, wantPrefix) {
		t.Fatalf("expected exit 1 with prefix %q, got code=%d err=%q out=%s", wantPrefix, code, errS, out)
	}
	var env struct {
		OK   bool `json:"ok"`
		Data struct {
			Reason             string `json:"reason"`
			DispatchedCommands int    `json:"dispatched_commands"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil || env.OK {
		t.Fatalf("expected valid ok=false verify JSON envelope: err=%v out=%s", err, out)
	}
	if wantReason != "" && env.Data.Reason != wantReason {
		t.Fatalf("expected reason=%q, got %q (out=%s)", wantReason, env.Data.Reason, out)
	}
	if wantDispatched >= 0 && env.Data.DispatchedCommands != wantDispatched {
		t.Fatalf("expected dispatched_commands=%d, got %d (out=%s)", wantDispatched, env.Data.DispatchedCommands, out)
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
IFS= read -r cov < %q
IFS= read -r fail < %q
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
		if err := os.WriteFile(covFile, []byte(cov+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(failFile, []byte(fail+"\n"), 0o600); err != nil {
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
			assertVerifyErrJSON(t, code, rOut, rErr, "junit_report_failed", 1)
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
			code, dOut, dErr := runInProcCLI(reg, repoDir, "verify", "--full", "--no-cache", "--require-test", "a:TestReq")
			assertVerifyErrJSON(t, code, dOut, dErr, "verify_failed", 1)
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
			assertVerifyErrJSON(t, code, rOut, rErr, "junit_report_failed", 1)
			snapB := testutil.SnapshotDir(t, baseDir)
			mCode, mOut, mErr = runInProcCLI(reg, repoDir, "merge", "--dry-run", "--require-test", "a:TestReq")
			testutil.AssertExitErrCode(t, mCode, mOut, mErr, 1, errcode.ErrDeliveryBlocked)
			testutil.AssertRepoUnchanged(t, baseDir, snapB)

			// Full daily recovery on B + merge --dry-run before entering 85% scenario.
			setState("95", "0")
			if code, out, errS := runInProcCLI(reg, repoDir, "verify", "--full", "--require-test", "a:TestReq"); code != 0 || errS != "" {
				t.Fatalf("full recovery on B failed: code=%d out=%s err=%s", code, out, errS)
			}
			if code, out, errS := runInProcCLI(reg, repoDir, "merge", "--dry-run", "--require-test", "a:TestReq"); code != 0 || errS != "" || !strings.Contains(out, `"status": "dry_run"`) {
				t.Fatalf("recovered merge --dry-run on B failed: code=%d out=%s err=%s", code, out, errS)
			}

			// 3) return: both slots hold B (release 85%, daily 85% CovOnlyLow), dirty C rerun fails, revert to B keeps 0-dispatch release hit.
			setState("85", "0")
			if code, out, errS := runInProcCLI(reg, repoDir, "verify", "--release", "--no-cache", "--require-test", "a:TestReq"); code != 0 || errS != "" {
				t.Fatalf("release B 85%% failed: code=%d out=%s err=%s", code, out, errS)
			}
			code, dOut, dErr = runInProcCLI(reg, repoDir, "verify", "--full", "--no-cache", "--require-test", "a:TestReq")
			assertVerifyErrJSON(t, code, dOut, dErr, "verify_failed", 1)
			writeFileDel(t, repoDir, "pkg/a/a.go", "package a\n// dirty C\n")
			setState("85", "1")
			code, rOut, rErr = runInProcCLI(reg, repoDir, "verify", "--rerun-failed")
			assertVerifyErrJSON(t, code, rOut, rErr, "junit_report_failed", 1)
			writeFileDel(t, repoDir, "pkg/a/a.go", "package a\n// B\n")
			setState("85", "0")
			if code, out, errS := runInProcCLI(reg, repoDir, "verify", "--release", "--require-test", "a:TestReq"); code != 0 || errS != "" || !strings.Contains(out, `"dispatched_commands": 0`) {
				t.Fatalf("revert to B must keep 0-dispatch release hit: code=%d out=%s err=%s", code, out, errS)
			}
		})
	}
}

func TestCLISlimAFallbackRerunInvalidatesPublish(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	runnerPath := filepath.Join(tmp, "runner.sh")
	stateDir := t.TempDir()
	covFile := filepath.Join(stateDir, "cov.txt")
	failFile := filepath.Join(stateDir, "fail.txt")
	runnerScript := fmt.Sprintf(`#!/bin/sh
set -eu
IFS= read -r cov < %q
IFS= read -r fail < %q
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
	setState := func(cov, fail string) {
		if err := os.WriteFile(covFile, []byte(cov+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(failFile, []byte(fail+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, isRepo := range []bool{false, true} {
		scopeName := "module"
		cfgYAML := fmt.Sprintf("trunk: v4\nmerge_mode: local\nverification:\n  release:\n    manual:\n      - tests/playbooks/rel.md\nmodules:\n  a:\n    path: pkg/a\n    docs: none\n    test_cmd: \"sh %s $MDF_COVERAGE_OUT\"\n    coverage_targets:\n      lines: 90\n    release:\n      coverage_targets:\n        lines: 80\n", runnerPath)
		if isRepo {
			scopeName = "repo"
			cfgYAML = fmt.Sprintf("trunk: v4\nmerge_mode: local\nverification:\n  test_cmd: \"sh %s $MDF_COVERAGE_OUT\"\n  coverage_targets:\n    lines: 90\n  release:\n    coverage_targets:\n      lines: 80\n    manual:\n      - tests/playbooks/rel.md\nmodules:\n  a:\n    path: pkg/a\n    docs: none\n", runnerPath)
		}
		t.Run(scopeName, func(t *testing.T) {
			// Build support/1.1 + patch worktree once per scope and reset back to exact post-setup state before subsequent subtests.
			baseDir, repoDir, bare := initDeliveryRepoWithBare(t, cfgYAML)
			runGitDel(t, repoDir, "remote", "add", "origin", bare)
			writeFileDel(t, repoDir, "pkg/a/a.go", "package a\n")
			writeFileDel(t, repoDir, "tests/playbooks/rel.md", "---\nsuites: [release]\n---\n\nCheck.\n")
			writeFileDel(t, repoDir, "CHANGELOG.md", "# Changelog\n\n## [1.1.0] - 2026-12-30\n\n### Added\n\n- init\n")
			runGitDel(t, repoDir, "add", ".")
			runGitDel(t, repoDir, "commit", "-m", "chore: base")
			runGitDel(t, repoDir, "push", "-u", "origin", "v4")
			runGitDel(t, repoDir, "checkout", "-b", "support/1.1")
			runGitDel(t, repoDir, "push", "-u", "origin", "support/1.1")
			setState("95", "0")
			if code, out, errS := runInProcCLI(defaultRegistry, repoDir, "verify", "--release", "--confirm-manual", "--require-test", "a:TestReq"); code != 0 || errS != "" {
				t.Fatalf("support verify --release --confirm-manual failed: code=%d out=%s err=%s", code, out, errS)
			}
			sc, sOut, sErr := runInProcCLI(defaultRegistry, repoDir, "start", "fix/p1", "--support", "1.1")
			if sc != 0 || sErr != "" {
				t.Fatalf("start fix/p1 failed: code=%d out=%s err=%s", sc, sOut, sErr)
			}
			var sEnv struct {
				Data struct {
					WorktreePath string `json:"worktree_path"`
				} `json:"data"`
			}
			if err := json.Unmarshal([]byte(sOut), &sEnv); err != nil || sEnv.Data.WorktreePath == "" {
				t.Fatalf("missing patch worktree_path: err=%v out=%s", err, sOut)
			}
			patchDir := sEnv.Data.WorktreePath
			sourceBefore, err := os.ReadFile(filepath.Join(patchDir, "pkg", "a", "a.go"))
			if err != nil {
				t.Fatal(err)
			}
			supCachePath := filepath.Join(repoDir, ".git", "mdf", "deliveries", "support-1.1.json")
			patchCachePath := filepath.Join(repoDir, ".git", "mdf", "deliveries", "fix-p1.json")
			supBefore, err := os.ReadFile(supCachePath)
			if err != nil {
				t.Fatal(err)
			}
			patchCacheBefore, patchCacheErr := os.ReadFile(patchCachePath)
			patchCacheMode := os.FileMode(0o600)
			if patchCacheErr == nil {
				fi, statErr := os.Stat(patchCachePath)
				if statErr != nil {
					t.Fatal(statErr)
				}
				patchCacheMode = fi.Mode().Perm()
			} else if !os.IsNotExist(patchCacheErr) {
				t.Fatal(patchCacheErr)
			}
			initBase := testutil.SnapshotDir(t, baseDir)
			initPatch := testutil.SnapshotDir(t, patchDir)
			dirty := false
			resetFixture := func(t *testing.T) {
				t.Helper()
				if !dirty {
					dirty = true
					return
				}
				writeFileDel(t, patchDir, "pkg/a/a.go", string(sourceBefore))
				if patchCacheErr == nil {
					if err := os.WriteFile(patchCachePath, patchCacheBefore, patchCacheMode); err != nil {
						t.Fatal(err)
					}
				} else if err := os.Remove(patchCachePath); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				setState("95", "0")
				testutil.AssertRepoUnchanged(t, baseDir, initBase)
				testutil.AssertRepoUnchanged(t, patchDir, initPatch)
			}

			t.Run("external", func(t *testing.T) {
				resetFixture(t)
				setState("95", "1")
				code, rOut, rErr := runInProcCLI(defaultRegistry, patchDir, "verify", "--rerun-failed", "--junit", prevXML)
				assertVerifyErrJSON(t, code, rOut, rErr, "junit_report_failed", 1)

				snap := testutil.SnapshotDir(t, baseDir)
				snapPatch := testutil.SnapshotDir(t, patchDir)
				pCode, pOut, pErr := runInProcCLI(defaultRegistry, patchDir, "publish", "1.1.0", "--target", "support/1.1", "--dry-run")
				testutil.AssertExitErrCode(t, pCode, pOut, pErr, 1, errcode.ErrDeliveryBlocked)
				testutil.AssertRepoUnchanged(t, baseDir, snap)
				testutil.AssertRepoUnchanged(t, patchDir, snapPatch)

				supAfter, _ := os.ReadFile(supCachePath)
				if string(supAfter) != string(supBefore) {
					t.Fatalf("support/1.1 cache file must not be modified by patch rerun failure")
				}
				code, rOut, rErr = runInProcCLI(defaultRegistry, patchDir, "verify", "--full", "--require-test", "a:TestReq")
				assertVerifyErrJSON(t, code, rOut, rErr, "junit_report_failed", 1)
				setState("75", "0")
				code, rOut, rErr = runInProcCLI(defaultRegistry, patchDir, "verify", "--full", "--require-test", "a:TestReq")
				assertVerifyErrJSON(t, code, rOut, rErr, "verify_failed", 1)
				if !strings.Contains(rOut, `"reason": "coverage_below_threshold"`) {
					t.Fatalf("expected measured low coverage, got %s", rOut)
				}
				writeFileDel(t, patchDir, "pkg/a/a.go", "package a\n// dirty B\n")
				setState("95", "0")
				if c, o, e := runInProcCLI(defaultRegistry, patchDir, "verify", "--full", "--require-test", "a:TestReq"); c != 0 || e != "" || !strings.Contains(o, `"dispatched_commands": 1`) {
					t.Fatalf("expected full B pass: %d %s %s", c, o, e)
				}
				writeFileDel(t, patchDir, "pkg/a/a.go", "package a\n")
				setState("95", "1")
				snap, snapPatch = testutil.SnapshotDir(t, baseDir), testutil.SnapshotDir(t, patchDir)
				pCode, pOut, pErr = runInProcCLI(defaultRegistry, patchDir, "publish", "1.1.0", "--target", "support/1.1", "--dry-run")
				testutil.AssertExitErrCode(t, pCode, pOut, pErr, 1, errcode.ErrDeliveryBlocked)
				testutil.AssertRepoUnchanged(t, baseDir, snap)
				testutil.AssertRepoUnchanged(t, patchDir, snapPatch)
				rc, rvOut, rvErr := runInProcCLI(defaultRegistry, patchDir, "verify", "--release", "--require-test", "a:TestReq")
				assertVerifyErrJSON(t, rc, rvOut, rvErr, "junit_report_failed", 1)

				setState("95", "0")
				if c, o, e := runInProcCLI(defaultRegistry, patchDir, "verify", "--full", "--require-test", "a:TestReq"); c != 0 || e != "" {
					t.Fatalf("full recovery failed: code=%d out=%s err=%s", c, o, e)
				}
				if c, o, e := runInProcCLI(defaultRegistry, patchDir, "publish", "1.1.0", "--target", "support/1.1", "--dry-run"); c != 0 || e != "" {
					t.Fatalf("recovered publish --dry-run failed: code=%d out=%s err=%s", c, o, e)
				}
			})

			t.Run("bare_cross", func(t *testing.T) {
				resetFixture(t)
				writeFileDel(t, patchDir, "pkg/a/a.go", "package a\n// dirty B\n")
				setState("95", "1")
				code, dOut, dErr := runInProcCLI(defaultRegistry, patchDir, "verify", "--full", "--require-test", "a:TestReq")
				assertVerifyErrJSON(t, code, dOut, dErr, "junit_report_failed", 1)
				writeFileDel(t, patchDir, "pkg/a/a.go", "package a\n")
				if c, o, e := runInProcCLI(defaultRegistry, patchDir, "publish", "1.1.0", "--target", "support/1.1", "--dry-run"); c != 0 || e != "" {
					t.Fatalf("publish dry-run on M with isolated B failure must pass: code=%d out=%s err=%s", c, o, e)
				}

				code, rOut, rErr := runInProcCLI(defaultRegistry, patchDir, "verify", "--rerun-failed")
				assertVerifyErrJSON(t, code, rOut, rErr, "junit_report_failed", 1)
				snap := testutil.SnapshotDir(t, baseDir)
				snapPatch := testutil.SnapshotDir(t, patchDir)
				pCode, pOut, pErr := runInProcCLI(defaultRegistry, patchDir, "publish", "1.1.0", "--target", "support/1.1", "--dry-run")
				testutil.AssertExitErrCode(t, pCode, pOut, pErr, 1, errcode.ErrDeliveryBlocked)
				testutil.AssertRepoUnchanged(t, baseDir, snap)
				testutil.AssertRepoUnchanged(t, patchDir, snapPatch)
				supAfter, _ := os.ReadFile(supCachePath)
				if string(supAfter) != string(supBefore) {
					t.Fatalf("support/1.1 cache file must not be modified by patch bare rerun failure")
				}

				// Dirty C rerun failure must NOT evict committed M's veto (nor alter support/1.1).
				writeFileDel(t, patchDir, "pkg/a/a.go", "package a\n// dirty C\n")
				code, rOut, rErr = runInProcCLI(defaultRegistry, patchDir, "verify", "--rerun-failed")
				assertVerifyErrJSON(t, code, rOut, rErr, "junit_report_failed", 1)
				// Bare rerun while still on dirty C still dispatches and fails (daily slot holds failed).
				code, rOut, rErr = runInProcCLI(defaultRegistry, patchDir, "verify", "--rerun-failed")
				assertVerifyErrJSON(t, code, rOut, rErr, "junit_report_failed", 1)
				writeFileDel(t, patchDir, "pkg/a/a.go", "package a\n")
				snap = testutil.SnapshotDir(t, baseDir)
				snapPatch = testutil.SnapshotDir(t, patchDir)
				pCode, pOut, pErr = runInProcCLI(defaultRegistry, patchDir, "publish", "1.1.0", "--target", "support/1.1", "--dry-run")
				testutil.AssertExitErrCode(t, pCode, pOut, pErr, 1, errcode.ErrDeliveryBlocked)
				testutil.AssertRepoUnchanged(t, baseDir, snap)
				testutil.AssertRepoUnchanged(t, patchDir, snapPatch)

				setState("95", "0")
				if c, o, e := runInProcCLI(defaultRegistry, patchDir, "verify", "--full", "--require-test", "a:TestReq"); c != 0 || e != "" {
					t.Fatalf("full recovery failed: code=%d out=%s err=%s", c, o, e)
				}
				if c, o, e := runInProcCLI(defaultRegistry, patchDir, "publish", "1.1.0", "--target", "support/1.1", "--dry-run"); c != 0 || e != "" {
					t.Fatalf("recovered publish --dry-run failed: code=%d out=%s err=%s", c, o, e)
				}
			})

			t.Run("bare_cross_both_occupied", func(t *testing.T) {
				resetFixture(t)
				// Occupy BOTH daily and release slots with dirty B failure.
				writeFileDel(t, patchDir, "pkg/a/a.go", "package a\n// dirty B\n")
				setState("95", "1")
				bCode, bOut, bErr := runInProcCLI(defaultRegistry, patchDir, "verify", "--release", "--require-test", "a:TestReq")
				assertVerifyErrJSON(t, bCode, bOut, bErr, "junit_report_failed", 1)
				dCode, dOut, dErr := runInProcCLI(defaultRegistry, patchDir, "verify", "--full", "--require-test", "a:TestReq")
				assertVerifyErrJSON(t, dCode, dOut, dErr, "junit_report_failed", 1)
				writeFileDel(t, patchDir, "pkg/a/a.go", "package a\n")
				if c, o, e := runInProcCLI(defaultRegistry, patchDir, "publish", "1.1.0", "--target", "support/1.1", "--dry-run"); c != 0 || e != "" {
					t.Fatalf("publish dry-run on M with isolated B slots must pass: code=%d out=%s err=%s", c, o, e)
				}

				code, rOut, rErr := runInProcCLI(defaultRegistry, patchDir, "verify", "--rerun-failed")
				assertVerifyErrJSON(t, code, rOut, rErr, "junit_report_failed", 1)
				snap := testutil.SnapshotDir(t, baseDir)
				snapPatch := testutil.SnapshotDir(t, patchDir)
				pCode, pOut, pErr := runInProcCLI(defaultRegistry, patchDir, "publish", "1.1.0", "--target", "support/1.1", "--dry-run")
				testutil.AssertExitErrCode(t, pCode, pOut, pErr, 1, errcode.ErrDeliveryBlocked)
				testutil.AssertRepoUnchanged(t, baseDir, snap)
				testutil.AssertRepoUnchanged(t, patchDir, snapPatch)
				supAfter, _ := os.ReadFile(supCachePath)
				if string(supAfter) != string(supBefore) {
					t.Fatalf("support/1.1 cache file must not be modified by patch bare rerun failure")
				}

				// Diagnostic rerun pass must NOT clear veto!
				setState("95", "0")
				if c, o, e := runInProcCLI(defaultRegistry, patchDir, "verify", "--rerun-failed"); c != 0 || e != "" {
					t.Fatalf("diagnostic rerun pass failed: code=%d out=%s err=%s", c, o, e)
				}
				snapDiag := testutil.SnapshotDir(t, baseDir)
				snapDiagPatch := testutil.SnapshotDir(t, patchDir)
				pCode, pOut, pErr = runInProcCLI(defaultRegistry, patchDir, "publish", "1.1.0", "--target", "support/1.1", "--dry-run")
				testutil.AssertExitErrCode(t, pCode, pOut, pErr, 1, errcode.ErrDeliveryBlocked)
				testutil.AssertRepoUnchanged(t, baseDir, snapDiag)
				testutil.AssertRepoUnchanged(t, patchDir, snapDiagPatch)

				// Release verify must re-run (dispatch 1) while runner fails; full verify recovers.
				setState("95", "1")
				rc, rvOut, rvErr := runInProcCLI(defaultRegistry, patchDir, "verify", "--release", "--require-test", "a:TestReq")
				assertVerifyErrJSON(t, rc, rvOut, rvErr, "junit_report_failed", 1)
				setState("95", "0")
				if c, o, e := runInProcCLI(defaultRegistry, patchDir, "verify", "--full", "--require-test", "a:TestReq"); c != 0 || e != "" {
					t.Fatalf("full recovery failed: code=%d out=%s err=%s", c, o, e)
				}
				if c, o, e := runInProcCLI(defaultRegistry, patchDir, "publish", "1.1.0", "--target", "support/1.1", "--dry-run"); c != 0 || e != "" {
					t.Fatalf("recovered publish --dry-run failed: code=%d out=%s err=%s", c, o, e)
				}
			})

			t.Run("bare_cross_distinct_occupied", func(t *testing.T) {
				resetFixture(t)
				// Release slot holds B, daily slot holds C (two distinct non-M inputs).
				writeFileDel(t, patchDir, "pkg/a/a.go", "package a\n// dirty B\n")
				setState("95", "1")
				bCode, bOut, bErr := runInProcCLI(defaultRegistry, patchDir, "verify", "--release", "--require-test", "a:TestReq")
				assertVerifyErrJSON(t, bCode, bOut, bErr, "junit_report_failed", 1)
				writeFileDel(t, patchDir, "pkg/a/a.go", "package a\n// dirty C\n")
				cCode, cOut, cErr := runInProcCLI(defaultRegistry, patchDir, "verify", "--full", "--require-test", "a:TestReq")
				assertVerifyErrJSON(t, cCode, cOut, cErr, "junit_report_failed", 1)
				writeFileDel(t, patchDir, "pkg/a/a.go", "package a\n")
				code, rOut, rErr := runInProcCLI(defaultRegistry, patchDir, "verify", "--rerun-failed")
				assertVerifyErrJSON(t, code, rOut, rErr, "junit_report_failed", 1)
				snap := testutil.SnapshotDir(t, baseDir)
				snapPatch := testutil.SnapshotDir(t, patchDir)
				pCode, pOut, pErr := runInProcCLI(defaultRegistry, patchDir, "publish", "1.1.0", "--target", "support/1.1", "--dry-run")
				testutil.AssertExitErrCode(t, pCode, pOut, pErr, 1, errcode.ErrDeliveryBlocked)
				testutil.AssertRepoUnchanged(t, baseDir, snap)
				testutil.AssertRepoUnchanged(t, patchDir, snapPatch)
				supAfter, _ := os.ReadFile(supCachePath)
				if string(supAfter) != string(supBefore) {
					t.Fatalf("support/1.1 cache file must not be modified")
				}
				setState("95", "0")
				if c, o, e := runInProcCLI(defaultRegistry, patchDir, "verify", "--full", "--require-test", "a:TestReq"); c != 0 || e != "" {
					t.Fatalf("full recovery failed: code=%d out=%s err=%s", c, o, e)
				}
				if c, o, e := runInProcCLI(defaultRegistry, patchDir, "publish", "1.1.0", "--target", "support/1.1", "--dry-run"); c != 0 || e != "" {
					t.Fatalf("recovered publish --dry-run failed: code=%d out=%s err=%s", c, o, e)
				}
			})
		})
	}
}

func TestCLISlimAIndependentReleaseCmdVeto(t *testing.T) {
	tmp := t.TempDir()
	runnerPath := filepath.Join(tmp, "runner.sh")
	stateFile := filepath.Join(tmp, "fail.txt")
	runnerScript := fmt.Sprintf(`#!/bin/sh
set -eu
mode="$1"
IFS= read -r fail < %q
f=''
if [ "$fail" = "1" ]; then f='<failure message="failed"/>'; fi
printf '<testsuite name="pkg/a" tests="1" failures="%%s"><testcase classname="pkg/a" name="TestReq">%%s</testcase></testsuite>' "$fail" "$f" > "$MDF_JUNIT_XML"
printf '{"mode":"%%s"}\n' "$mode" > /dev/null
exit 0
`, stateFile)
	if err := os.WriteFile(runnerPath, []byte(runnerScript), 0o755); err != nil {
		t.Fatal(err)
	}
	setFail := func(v string) {
		if err := os.WriteFile(stateFile, []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, isRepo := range []bool{false, true} {
		scopeName := "module"
		dailyCfg := fmt.Sprintf("trunk: v4\nmerge_mode: local\nverification:\n  release:\n    manual:\n      - tests/playbooks/rel.md\nmodules:\n  a:\n    path: pkg/a\n    docs: none\n    test_cmd: \"sh %s daily\"\n    release:\n      test_cmd: \"sh %s release\"\n", runnerPath, runnerPath)
		tempRelCfg := fmt.Sprintf("trunk: v4\nmerge_mode: local\nverification:\n  release:\n    manual:\n      - tests/playbooks/rel.md\nmodules:\n  a:\n    path: pkg/a\n    docs: none\n    test_cmd: \"sh %s release\"\n    release:\n      test_cmd: \"sh %s release\"\n", runnerPath, runnerPath)
		if isRepo {
			scopeName = "repo"
			dailyCfg = fmt.Sprintf("trunk: v4\nmerge_mode: local\nverification:\n  test_cmd: \"sh %s daily\"\n  release:\n    test_cmd: \"sh %s release\"\n    manual:\n      - tests/playbooks/rel.md\nmodules:\n  a:\n    path: pkg/a\n    docs: none\n", runnerPath, runnerPath)
			tempRelCfg = fmt.Sprintf("trunk: v4\nmerge_mode: local\nverification:\n  test_cmd: \"sh %s release\"\n  release:\n    test_cmd: \"sh %s release\"\n    manual:\n      - tests/playbooks/rel.md\nmodules:\n  a:\n    path: pkg/a\n    docs: none\n", runnerPath, runnerPath)
		}
		t.Run(scopeName, func(t *testing.T) {
			baseDir, repoDir, bare := initDeliveryRepoWithBare(t, dailyCfg)
			runGitDel(t, repoDir, "remote", "add", "origin", bare)
			writeFileDel(t, repoDir, "pkg/a/a.go", "package a\n")
			writeFileDel(t, repoDir, "tests/playbooks/rel.md", "---\nsuites: [release]\n---\n\nCheck.\n")
			writeFileDel(t, repoDir, "CHANGELOG.md", "# Changelog\n\n## [1.1.0] - 2026-12-30\n\n### Added\n\n- init\n")
			runGitDel(t, repoDir, "add", ".")
			runGitDel(t, repoDir, "commit", "-m", "chore: base")
			runGitDel(t, repoDir, "push", "-u", "origin", "v4")
			runGitDel(t, repoDir, "checkout", "-b", "support/1.1")
			runGitDel(t, repoDir, "push", "-u", "origin", "support/1.1")
			setFail("0")
			if c, o, e := runInProcCLI(defaultRegistry, repoDir, "verify", "--release", "--confirm-manual", "--require-test", "a:TestReq"); c != 0 || e != "" {
				t.Fatalf("support verify failed: %d %s %s", c, o, e)
			}
			sc, sOut, sErr := runInProcCLI(defaultRegistry, repoDir, "start", "fix/p1", "--support", "1.1")
			if sc != 0 || sErr != "" {
				t.Fatalf("start fix/p1 failed: %d %s %s", sc, sOut, sErr)
			}
			var sEnv struct {
				Data struct {
					WorktreePath string `json:"worktree_path"`
				} `json:"data"`
			}
			if err := json.Unmarshal([]byte(sOut), &sEnv); err != nil || sEnv.Data.WorktreePath == "" {
				t.Fatalf("missing patch worktree_path: err=%v out=%s", err, sOut)
			}
			patchDir := sEnv.Data.WorktreePath

			// 1. Daily full failure must not block unrelated release.test_cmd.
			setFail("1")
			code, o, e := runInProcCLI(defaultRegistry, patchDir, "verify", "--full", "--require-test", "a:TestReq")
			assertVerifyErrJSON(t, code, o, e, "junit_report_failed", 1)
			if c, po, pe := runInProcCLI(defaultRegistry, patchDir, "publish", "1.1.0", "--target", "support/1.1", "--dry-run"); c != 0 || pe != "" {
				t.Fatalf("daily failure must not block distinct release cmd: %d %s %s", c, po, pe)
			}

			assertPublishBlocked := func(label string) {
				t.Helper()
				sb, sp := testutil.SnapshotDir(t, baseDir), testutil.SnapshotDir(t, patchDir)
				pCode, pOut, pErr := runInProcCLI(defaultRegistry, patchDir, "publish", "1.1.0", "--target", "support/1.1", "--dry-run")
				testutil.AssertExitErrCode(t, pCode, pOut, pErr, 1, errcode.ErrDeliveryBlocked)
				if pCode != 1 {
					t.Fatalf("%s: unexpected exit %d", label, pCode)
				}
				testutil.AssertRepoUnchanged(t, baseDir, sb)
				testutil.AssertRepoUnchanged(t, patchDir, sp)
			}

			// 2. Temporarily match declared release.test_cmd, bare rerun fails (records release HEAD digest).
			writeFileDel(t, patchDir, ".mdf/config.yaml", tempRelCfg)
			code, o, e = runInProcCLI(defaultRegistry, patchDir, "verify", "--rerun-failed")
			assertVerifyErrJSON(t, code, o, e, "junit_report_failed", 1)
			writeFileDel(t, patchDir, ".mdf/config.yaml", dailyCfg)
			assertPublishBlocked("after_rel_rerun_fail")

			// 3. Subsequent daily bare rerun failure must NOT evict the release HEAD failure.
			code, o, e = runInProcCLI(defaultRegistry, patchDir, "verify", "--rerun-failed")
			assertVerifyErrJSON(t, code, o, e, "junit_report_failed", 1)
			assertPublishBlocked("after_daily_rerun_fail")
			rc, ro, re := runInProcCLI(defaultRegistry, patchDir, "verify", "--release", "--require-test", "a:TestReq")
			assertVerifyErrJSON(t, rc, ro, re, "junit_report_failed", 1)

			// 4. Full release recovery clears the veto and restores publish --dry-run.
			setFail("0")
			if c, fo, fe := runInProcCLI(defaultRegistry, patchDir, "verify", "--release", "--require-test", "a:TestReq"); c != 0 || fe != "" {
				t.Fatalf("release recovery failed: %d %s %s", c, fo, fe)
			}
			if c, po, pe := runInProcCLI(defaultRegistry, patchDir, "publish", "1.1.0", "--target", "support/1.1", "--dry-run"); c != 0 || pe != "" {
				t.Fatalf("recovered publish failed: %d %s %s", c, po, pe)
			}
		})
	}
}
