package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
	"github.com/no7mks/mdf/internal/verify"
)

func runMdfCLI171(t *testing.T, bin, dir string, args ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cfgHome := filepath.Join(t.TempDir(), "mdf-cfg")
	cmd.Env = append(os.Environ(), "MDF_CONFIG_HOME="+cfgHome, "XDG_CONFIG_HOME="+cfgHome, "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			t.Fatalf("exec mdf %v failed: %v", args, err)
		}
	}
	return outBuf.String(), errBuf.String(), exitCode
}

func TestCLI171DeliverExternalStateNoLoopAndNarrowBlock(t *testing.T) {
	bin := getSharedDeliveryBin(t)
	cntDir := t.TempDir()
	flagFile := filepath.Join(t.TempDir(), "ext.flag")
	if err := os.WriteFile(flagFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo := testutil.InitTempGitRepo(t)
	runGitDel(t, repo, "branch", "-M", "master")
	writeFileDel(t, repo, "mod-a/a.go", "package moda\n")
	writeFileDel(t, repo, "mod-b/b.go", "package modb\n")
	writeFileDel(t, repo, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"mod-a/a.go\"\n  - \"mod-b/b.go\"\n---\n\n# Overview\n")
	writeFileDel(t, repo, "run-a.sh", "#!/bin/sh\necho x >> "+strconv.Quote(filepath.Join(cntDir, "a"))+"\n"+
		"if grep -q '^ok$' "+strconv.Quote(flagFile)+"; then\n"+
		"  printf '<testsuite name=\"a\"><testcase name=\"TestA\"/></testsuite>' > \"$MDF_JUNIT_XML\"\n"+
		"else\n"+
		"  printf '<testsuite name=\"a\" failures=\"1\"><testcase name=\"TestA\"><failure>bad</failure></testcase></testsuite>' > \"$MDF_JUNIT_XML\"\n"+
		"fi\n")
	writeFileDel(t, repo, ".mdf/config.yaml", `trunk: master
merge_mode: local
fact_roots:
  - docs/system
modules:
  mod-a:
    path: mod-a
    test_cmd: "sh run-a.sh"
    external_state: true
    docs:
      - docs/system/overview.md
  mod-b:
    path: mod-b
    test_cmd: "echo x >> `+filepath.Join(cntDir, "b")+`"
    docs:
      - docs/system/overview.md
`)
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "init")
	runGitDel(t, repo, "checkout", "-b", "feat/ext-171")
	writeFileDel(t, repo, "mod-a/a.go", "package moda\n// change a\n")
	writeFileDel(t, repo, "mod-b/b.go", "package modb\n// change b\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "feat: touch both modules")

	readCnt := func(name string) int {
		b, err := os.ReadFile(filepath.Join(cntDir, name))
		if err != nil {
			return 0
		}
		return len(strings.Split(strings.TrimSpace(string(b)), "\n"))
	}

	// 1. First verify --full succeeds (a=1, b=1).
	stdout, stderr, code := runMdfCLI171(t, bin, repo, "verify", "--full")
	if code != 0 {
		t.Fatalf("verify --full failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	if readCnt("a") != 1 || readCnt("b") != 1 {
		t.Fatalf("want a=1 b=1, got a=%d b=%d", readCnt("a"), readCnt("b"))
	}

	// 2. Break external flag (zero Git changes); `status` is read-only (a=1, b=1).
	if err := os.WriteFile(flagFile, []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code = runMdfCLI171(t, bin, repo, "status")
	if code != 0 {
		t.Fatalf("status failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	if readCnt("a") != 1 || readCnt("b") != 1 {
		t.Fatalf("status must not execute tests: got a=%d b=%d", readCnt("a"), readCnt("b"))
	}

	// 3. `deliver --yolo` MUST re-run mod-a (external_state) and block, while mod-b hits cache (a=2, b=1).
	stdout, stderr, code = runMdfCLI171(t, bin, repo, "deliver", "--yolo")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, verify.ErrVerifyFailed)
	if readCnt("a") != 2 || readCnt("b") != 1 {
		t.Fatalf("want a=2 b=1 after broken external deliver, got a=%d b=%d", readCnt("a"), readCnt("b"))
	}

	// 4. `merge --dry-run` is blocked (failed cache) with stdout == "".
	stdout, stderr, code = runMdfCLI171(t, bin, repo, "merge", "--dry-run")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrDeliveryBlocked)

	// 5. Fix external flag: `deliver --yolo` runs mod-a EXACTLY ONCE (a=3, b=1), passes both W and H in same invocation,
	// and advances past verify to awaiting_agent (code-review) with ZERO loop rerun!
	if err := os.WriteFile(flagFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code = runMdfCLI171(t, bin, repo, "deliver", "--yolo")
	if code != 0 {
		t.Fatalf("deliver recovery failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	if readCnt("a") != 3 || readCnt("b") != 1 {
		t.Fatalf("deliver recovery must run mod-a once (no loop) and keep mod-b cached: got a=%d b=%d", readCnt("a"), readCnt("b"))
	}
	var env struct {
		Data struct {
			Status string `json:"status"`
			Route  struct {
				NextStage string `json:"next_stage"`
			} `json:"route"`
		} `json:"data"`
	}
	if err := json.Unmarshal(bytes.TrimSpace([]byte(stdout)), &env); err != nil {
		t.Fatalf("parse deliver json: %v\n%s", err, stdout)
	}
	if env.Data.Status != "awaiting_agent" || env.Data.Route.NextStage != "code-review" {
		t.Fatalf("expected deliver to advance to code-review, got %+v", env.Data)
	}
}

func TestCLI171RepoVerificationNarrowBlocksMergeDryRunAndInvalidConfig(t *testing.T) {
	bin := getSharedDeliveryBin(t)
	cntDir := t.TempDir()
	repo := testutil.InitTempGitRepo(t)
	runGitDel(t, repo, "branch", "-M", "master")
	writeFileDel(t, repo, "mod-a/a.go", "package moda\n")
	writeFileDel(t, repo, "mod-b/b.go", "package modb\n")
	writeFileDel(t, repo, ".mdf/config.yaml", `trunk: master
merge_mode: local
verification:
  test_cmd: "echo x >> `+filepath.Join(cntDir, "repo")+`"
modules:
  mod-a:
    path: mod-a
  mod-b:
    path: mod-b
`)
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "init")
	runGitDel(t, repo, "checkout", "-b", "feat/narrow-171")
	writeFileDel(t, repo, "mod-a/a.go", "package moda\n// edit\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "feat: edit mod-a")

	// Narrow verify passes visually but does not grant repo green.
	stdout, stderr, code := runMdfCLI171(t, bin, repo, "verify", "--module", "mod-a")
	if code != 0 {
		t.Fatalf("narrow verify failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	stdout, stderr, code = runMdfCLI171(t, bin, repo, "merge", "--dry-run")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrDeliveryBlocked)

	// Invalid config returns ERR_CONFIG_INVALID, stdout == "", zero mutation.
	writeFileDel(t, repo, ".mdf/config.yaml", "verification:\n  bad_key: 1\n")
	snap := testutil.SnapshotDir(t, repo)
	stdout, stderr, code = runMdfCLI171(t, bin, repo, "verify")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrConfigInvalid)
	testutil.AssertRepoUnchanged(t, repo, snap)
}
