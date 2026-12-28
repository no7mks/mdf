package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/route"
	"github.com/no7mks/mdf/internal/testutil"
	"github.com/no7mks/mdf/internal/verify"
)

type deliverFixture173 struct {
	repo        string
	repoInfo    gitprobe.RepoInfo
	env         []string
	cntFile     string
	countRuns   func() int
	writeScript func(body string)
}

func newDeliverFixture173(t *testing.T) deliverFixture173 {
	t.Helper()
	tmp := t.TempDir()
	cntFile := filepath.Join(tmp, "verify-cnt")
	scriptPath := filepath.Join(tmp, "run.sh")
	cfgHome := filepath.Join(tmp, "cfg")
	env := []string{"MDF_CONFIG_HOME=" + cfgHome, "XDG_CONFIG_HOME=" + cfgHome}
	countRuns := func() int {
		b, err := os.ReadFile(cntFile)
		if err != nil {
			return 0
		}
		s := strings.TrimSpace(string(b))
		if s == "" {
			return 0
		}
		return len(strings.Split(s, "\n"))
	}
	writeScript := func(body string) {
		t.Helper()
		if err := os.WriteFile(scriptPath, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := fmt.Sprintf(`trunk: v4
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  a:
    path: pkg/a
    test_cmd: "sh %s"
    docs:
      - docs/system/a.md
`, filepath.ToSlash(scriptPath))
	_, repo, _ := initDeliveryRepoWithBare(t, cfg)
	writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
	writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "base")
	info, err := gitprobe.DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	return deliverFixture173{
		repo:        repo,
		repoInfo:    info,
		env:         env,
		cntFile:     cntFile,
		countRuns:   countRuns,
		writeScript: writeScript,
	}
}

func extractLogPathFromStderr(t *testing.T, errText string) string {
	t.Helper()
	idx := strings.Index(errText, "log: ")
	if idx < 0 {
		t.Fatalf("stderr missing 'log: ' path: %q", errText)
	}
	rest := errText[idx+len("log: "):]
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case ')', ';', ',', '\n', '\r':
			return strings.TrimSpace(rest[:i])
		}
	}
	return strings.TrimSpace(rest)
}

func TestIssue173DeliverNextStatusFailureLogClosure(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)
	fx := newDeliverFixture173(t)
	repo, env, cntFile, countRuns, writeScript := fx.repo, fx.env, fx.cntFile, fx.countRuns, fx.writeScript

	runGitDel(t, repo, "checkout", "-B", "feat/log173", "v4")
	writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 173 }\n")
	runGitDel(t, repo, "add", "pkg/a/a.go")
	runGitDel(t, repo, "commit", "-m", "feat: log173")

	const secret = "SINGLE_LINE_SECRET_173"
	writeScript(fmt.Sprintf("echo a >> %q\necho %s >&2\nexit 1\n", filepath.ToSlash(cntFile), secret))

	readStall := func() int {
		rs, _, _, err := route.ReadRouteState(fx.repoInfo.CommonDir, "feat-log173")
		if err != nil {
			t.Fatal(err)
		}
		if rs.Stall == nil {
			return 0
		}
		return rs.Stall.Attempts
	}
	checkStatus := func(wantPath string, wantAvail bool) {
		t.Helper()
		beforeRuns := countRuns()
		beforeStall := readStall()
		rc, out, errS := runCLIWithEnv(t, bin, repo, env, "status")
		if rc != 0 || errS != "" {
			t.Fatalf("status failed: rc=%d err=%q out=%q", rc, errS, out)
		}
		if strings.Contains(out, secret) || strings.Contains(errS, secret) {
			t.Fatalf("status must not echo failure log content: out=%q err=%q", out, errS)
		}
		if got := countRuns(); got != beforeRuns {
			t.Fatalf("status must not trigger verify runs: before=%d after=%d", beforeRuns, got)
		}
		if got := readStall(); got != beforeStall {
			t.Fatalf("status must not advance stall counter: before=%d after=%d", beforeStall, got)
		}
		var envResp struct {
			Data struct {
				Route struct {
					Verify struct {
						FailureLogs []verify.FailureLogRef `json:"failure_logs"`
					} `json:"verify"`
				} `json:"route"`
			} `json:"data"`
			Warnings []string `json:"warnings"`
		}
		if err := json.Unmarshal([]byte(out), &envResp); err != nil {
			t.Fatalf("unmarshal status JSON: %v\n%s", err, out)
		}
		logs := envResp.Data.Route.Verify.FailureLogs
		if len(logs) != 1 || logs[0].Module != "a" || logs[0].Step != "test" || logs[0].Path != wantPath || logs[0].Available != wantAvail {
			t.Fatalf("unexpected status failure_logs: got=%+v want path=%q avail=%v", logs, wantPath, wantAvail)
		}
		if !wantAvail && !strings.Contains(strings.Join(envResp.Warnings, "\n"), "unavailable") {
			t.Fatalf("expected unavailable warning in status, got %v", envResp.Warnings)
		}
	}

	// 1) deliver single-line failure -> returns P1, hides secret, increments runs & stall to 1.
	before := countRuns()
	rcD, outD, errD := runCLIWithEnv(t, bin, repo, env, "deliver")
	testutil.AssertExitErrCode(t, rcD, outD, errD, 1, verify.ErrVerifyFailed)
	if strings.Contains(errD, secret) || strings.Contains(errD, "run 'mdf verify' for details") {
		t.Fatalf("deliver stderr leaked secret or told user to rerun verify: %q", errD)
	}
	p1 := extractLogPathFromStderr(t, errD)
	if info, err := os.Stat(p1); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("P1 %q stat err=%v perm=%v", p1, err, info.Mode().Perm())
	}
	if body, _ := os.ReadFile(p1); !strings.Contains(string(body), secret) {
		t.Fatalf("P1 missing original error: %q", string(body))
	}
	if countRuns()-before != 1 || readStall() != 1 {
		t.Fatalf("deliver expected runs+1 and stall=1, got runs+%d stall=%d", countRuns()-before, readStall())
	}
	checkStatus(p1, true)

	// 2) next single-line failure -> returns P2 (!= P1), hides secret, increments runs & stall to 2.
	before = countRuns()
	rcN, outN, errN := runCLIWithEnv(t, bin, repo, env, "next")
	testutil.AssertExitErrCode(t, rcN, outN, errN, 1, verify.ErrVerifyFailed)
	if strings.Contains(errN, secret) || strings.Contains(errN, "run 'mdf verify' for details") {
		t.Fatalf("next stderr leaked secret or told user to rerun verify: %q", errN)
	}
	p2 := extractLogPathFromStderr(t, errN)
	if p2 == p1 {
		t.Fatalf("expected distinct log path for next, got same %q", p2)
	}
	if countRuns()-before != 1 || readStall() != 2 {
		t.Fatalf("next expected runs+1 and stall=2, got runs+%d stall=%d", countRuns()-before, readStall())
	}
	checkStatus(p2, true)

	// 3) Remove P2 -> status reports available=false with warning, still zero reruns and unchanged stall.
	if err := os.Remove(p2); err != nil {
		t.Fatal(err)
	}
	checkStatus(p2, false)

	// 4) Fix script -> next advances and clears failure_logs, subsequent verify hits cache.
	writeScript(fmt.Sprintf("echo a >> %q\n", filepath.ToSlash(cntFile)))
	before = countRuns()
	gotN, err := runDeliverInProc(t, repo, true, nil)
	if err != nil || gotN.Data.Status != "advanced" || gotN.Data.Route.NextStage != route.StageCodeReview {
		t.Fatalf("recovery next failed: got=%+v err=%v", gotN, err)
	}
	if countRuns()-before != 1 {
		t.Fatalf("recovery next expected 1 run, got %d", countRuns()-before)
	}
	before = countRuns()
	rcHit, _, errHit := runCLIWithEnv(t, bin, repo, env, "verify")
	if rcHit != 0 || errHit != "" || countRuns() != before {
		t.Fatalf("expected cache hit after recovery: rc=%d err=%q runs=%d", rcHit, errHit, countRuns()-before)
	}
}

func TestIssue173VerifyTimeoutPairedNegatives(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)
	fx := newDeliverFixture173(t)
	repo, env, cntFile, _, writeScript := fx.repo, fx.env, fx.cntFile, fx.countRuns, fx.writeScript

	runGitDel(t, repo, "checkout", "-B", "feat/to173", "v4")
	writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 273 }\n")
	runGitDel(t, repo, "add", "pkg/a/a.go")
	runGitDel(t, repo, "commit", "-m", "feat: to173")
	writeScript(fmt.Sprintf("echo a >> %q\n", filepath.ToSlash(cntFile)))

	snap := testutil.SnapshotDir(t, repo)
	badCases := [][]string{
		{"verify", "--timeout"},
		{"verify", "--timeout", "0s"},
		{"verify", "--timeout", "-5s"},
		{"verify", "--timeout", "bad"},
		{"verify", "--timeout", "1s", "--timeout=2s"},
	}
	for _, args := range badCases {
		rc, out, errS := runCLIWithEnv(t, bin, repo, env, args...)
		testutil.AssertExitErrCode(t, rc, out, errS, 2, errcode.ErrInvalidUsage)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)

	// Paired recovery with valid positive --timeout.
	rcOK, outOK, errOK := runCLIWithEnv(t, bin, repo, env, "verify", "--timeout", "5s")
	if rcOK != 0 || errOK != "" || !strings.Contains(outOK, `"ok": true`) {
		t.Fatalf("expected valid --timeout 5s recovery, rc=%d err=%q out=%q", rcOK, errOK, outOK)
	}
}
