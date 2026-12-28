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
	code, stdout, stderr := runCLIWithEnv(t, bin, repo, nil, "verify", "--full")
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
	snapStatus := testutil.SnapshotDir(t, repo)
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, nil, "status")
	if code != 0 {
		t.Fatalf("status failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	testutil.AssertRepoUnchanged(t, repo, snapStatus)
	if readCnt("a") != 1 || readCnt("b") != 1 {
		t.Fatalf("status must not execute tests: got a=%d b=%d", readCnt("a"), readCnt("b"))
	}

	// 3. `next` / `deliver --once` MUST also re-run mod-a (external_state) and block, while mod-b stays cached (a=2, b=1).
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, nil, "next")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, verify.ErrVerifyFailed)
	if readCnt("a") != 2 || readCnt("b") != 1 {
		t.Fatalf("want a=2 b=1 after broken external next, got a=%d b=%d", readCnt("a"), readCnt("b"))
	}

	// 4. `merge --dry-run` is blocked (failed cache) with stdout == "" and zero repo mutation.
	snapMerge := testutil.SnapshotDir(t, repo)
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, nil, "merge", "--dry-run")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrDeliveryBlocked)
	testutil.AssertRepoUnchanged(t, repo, snapMerge)

	// 5. Fix external flag: `deliver --yolo` runs mod-a EXACTLY ONCE (a=3, b=1), passes both W and H in same invocation,
	// and advances past verify to awaiting_agent (code-review) with ZERO loop rerun!
	if err := os.WriteFile(flagFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, nil, "deliver", "--yolo")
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
	// 6. On a docs-extra-only commit (no CR/FA needed), cold-start `next --yolo` and post-failure `next --yolo`
	// must consume the single step (advanced/merge, zero Git write attempt), while consecutive calls with an
	// already-green cache on the same digest treat external_state as a precheck and reach awaiting_confirmation/merge.
	repoExt := testutil.InitTempGitRepo(t)
	runGitDel(t, repoExt, "branch", "-M", "master")
	extFlag2 := filepath.Join(t.TempDir(), "ext2.flag")
	_ = os.WriteFile(extFlag2, []byte("ok"), 0o644)
	writeFileDel(t, repoExt, "a/a.go", "package a\n")
	writeFileDel(t, repoExt, "b/b.go", "package b\n")
	writeFileDel(t, repoExt, "b/data/x.txt", "test\n")
	writeFileDel(t, repoExt, "docs/vector.txt", "ok\n")
	writeFileDel(t, repoExt, ".mdf/config.yaml", `trunk: master
merge_mode: local
modules:
  a:
    path: a
    external_state: true
    extra_inputs:
      - docs/vector.txt
    test_cmd: "echo x >> `+filepath.Join(cntDir, "ext_a")+` && grep -qx ok `+extFlag2+`"
    docs: none
  b:
    path: b
    extra_inputs:
      - docs/vector.txt
    test_cmd: "echo x >> `+filepath.Join(cntDir, "ext_b")+`"
    docs: none
  assets:
    path: b/data
    extra_inputs:
      - docs/vector.txt
    docs: none
`)
	runGitDel(t, repoExt, "add", ".")
	runGitDel(t, repoExt, "commit", "-m", "init")
	runGitDel(t, repoExt, "checkout", "-b", "feat/ext-step")
	writeFileDel(t, repoExt, "docs/vector.txt", "ok\nok\n")
	runGitDel(t, repoExt, "add", ".")
	runGitDel(t, repoExt, "commit", "-m", "update vector")

	// Build a Git write-blocking shim to confirm next --yolo never attempts merge on cold start or post-red recovery.
	shimDir := t.TempDir()
	attemptsFile := filepath.Join(shimDir, "attempts")
	shimPath := filepath.Join(shimDir, "git")
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git not found in PATH: %v", err)
	}
	shimBody := "#!/bin/sh\ncase \" $* \" in\n  *\" commit-tree \"*|*\" update-ref \"*|*\" merge \"*|*\" commit \"*|*\" fetch \"*|*\" push \"*|*\" checkout \"*|*\" switch \"*)\n    printf '%s\\n' \"$*\" >> " + strconv.Quote(attemptsFile) + "\n    echo blocked-git-write >&2\n    exit 95\n    ;;\nesac\nexec " + strconv.Quote(gitBin) + " \"$@\"\n"
	if err := os.WriteFile(shimPath, []byte(shimBody), 0o755); err != nil {
		t.Fatal(err)
	}
	shimEnv := []string{"PATH=" + shimDir + ":" + os.Getenv("PATH")}
	parseNext := func(raw string) (status, nextStage string) {
		var ne struct {
			Data struct {
				Status string `json:"status"`
				Route  struct {
					NextStage string `json:"next_stage"`
				} `json:"route"`
			} `json:"data"`
		}
		if err := json.Unmarshal(bytes.TrimSpace([]byte(raw)), &ne); err != nil {
			t.Fatalf("parse next json: %v\n%s", err, raw)
		}
		return ne.Data.Status, ne.Data.Route.NextStage
	}

	// 6a. Cold start: next --yolo consumes the single verify step (advanced/merge, zero Git write attempt).
	refsBefore := runGitDel(t, repoExt, "show-ref")
	code, stdout, stderr = runCLIWithEnv(t, bin, repoExt, shimEnv, "next", "--yolo")
	if code != 0 {
		t.Fatalf("cold next --yolo failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	if st, ns := parseNext(stdout); st != "advanced" || ns != "merge" {
		t.Fatalf("cold next --yolo = (%q, %q), want (advanced, merge)", st, ns)
	}
	if _, err := os.Stat(attemptsFile); err == nil {
		t.Fatal("cold next --yolo must not attempt git write/merge")
	}
	if runGitDel(t, repoExt, "show-ref") != refsBefore {
		t.Fatal("refs changed during cold next --yolo")
	}
	if readCnt("ext_a") != 1 || readCnt("ext_b") != 1 {
		t.Fatalf("cold next want a=1 b=1, got a=%d b=%d", readCnt("ext_a"), readCnt("ext_b"))
	}

	// 6b. Consecutive next & deliver --once with real green cache + covered assets: only re-run a, reach awaiting_confirmation/merge.
	for i, args := range [][]string{{"next"}, {"deliver", "--once"}} {
		code, stdout, stderr = runCLIWithEnv(t, bin, repoExt, nil, args...)
		if code != 0 {
			t.Fatalf("step %d %v failed: code=%d stdout=%s stderr=%s", i, args, code, stdout, stderr)
		}
		if st, ns := parseNext(stdout); st != "awaiting_confirmation" || ns != "merge" {
			t.Fatalf("step %d %v = (%q, %q), want (awaiting_confirmation, merge)", i, args, st, ns)
		}
		if readCnt("ext_a") != 2+i || readCnt("ext_b") != 1 {
			t.Fatalf("step %d %v want a=%d b=1, got a=%d b=%d", i, args, 2+i, readCnt("ext_a"), readCnt("ext_b"))
		}
	}

	// 6c. Previous red recovery: fail external verify, restore flag, next --yolo must stop at advanced/merge with zero write attempt.
	_ = os.WriteFile(extFlag2, []byte("bad"), 0o644)
	code, stdout, stderr = runCLIWithEnv(t, bin, repoExt, nil, "verify")
	if code != 1 || !strings.Contains(stderr, string(verify.ErrVerifyFailed)) || !strings.Contains(stdout, `"reason": "verify_failed"`) {
		t.Fatalf("expected verify failure JSON + ERR_VERIFY_FAILED: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	_ = os.WriteFile(extFlag2, []byte("ok"), 0o644)
	code, stdout, stderr = runCLIWithEnv(t, bin, repoExt, shimEnv, "next", "--yolo")
	if code != 0 {
		t.Fatalf("post-red next --yolo failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	if st, ns := parseNext(stdout); st != "advanced" || ns != "merge" {
		t.Fatalf("post-red next --yolo = (%q, %q), want (advanced, merge)", st, ns)
	}
	if _, err := os.Stat(attemptsFile); err == nil {
		t.Fatal("post-red next --yolo must not attempt git write/merge")
	}
}

func TestCLI171RepoVerificationNarrowBlocksMergeDryRunAndInvalidConfig(t *testing.T) {
	bin := getSharedDeliveryBin(t)
	cntDir := t.TempDir()
	repo := testutil.InitTempGitRepo(t)
	runGitDel(t, repo, "branch", "-M", "master")
	writeFileDel(t, repo, "mod-a/a.go", "package moda\n")
	writeFileDel(t, repo, "mod-b/b.go", "package modb\n")
	validCfg := `trunk: master
merge_mode: local
verification:
  test_cmd: "echo x >> ` + filepath.Join(cntDir, "repo") + `"
modules:
  mod-a:
    path: mod-a
  mod-b:
    path: mod-b
`
	writeFileDel(t, repo, ".mdf/config.yaml", validCfg)
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "init")
	runGitDel(t, repo, "checkout", "-b", "feat/narrow-171")
	writeFileDel(t, repo, "mod-a/a.go", "package moda\n// edit\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "feat: edit mod-a")

	// Narrow verify passes visually but does not grant repo green.
	code, stdout, stderr := runCLIWithEnv(t, bin, repo, nil, "verify", "--module", "mod-a")
	if code != 0 {
		t.Fatalf("narrow verify failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	snapNarrow := testutil.SnapshotDir(t, repo)
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, nil, "merge", "--dry-run")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrDeliveryBlocked)
	testutil.AssertRepoUnchanged(t, repo, snapNarrow)

	// #103 paired negative: invalid config returns ERR_CONFIG_INVALID, stdout == "", zero mutation,
	// then restoring valid config succeeds in the same repo.
	writeFileDel(t, repo, ".mdf/config.yaml", "verification:\n  bad_key: 1\n")
	snapBad := testutil.SnapshotDir(t, repo)
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, nil, "verify")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrConfigInvalid)
	testutil.AssertRepoUnchanged(t, repo, snapBad)

	writeFileDel(t, repo, ".mdf/config.yaml", validCfg)
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, nil, "verify", "--full")
	if code != 0 {
		t.Fatalf("paired valid config recovery failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
}
