package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
	"github.com/no7mks/mdf/internal/verify"
	skillassets "github.com/no7mks/mdf/skills/mdf"
)

func readCounterFile(t *testing.T, p string) int {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatal(err)
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return 0
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatalf("invalid counter %q in %s: %v", s, p, err)
	}
	return n
}

func resetCounterFile(t *testing.T, p string) {
	t.Helper()
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestCLI172VerifyPublishDeliverAndSupportAcceptance(t *testing.T) {
	t.Parallel()
	countFile := filepath.Join(t.TempDir(), "calls.txt")
	covPctFile := filepath.Join(t.TempDir(), "pct.txt")
	writeFileDel(t, filepath.Dir(covPctFile), filepath.Base(covPctFile), "85\n")

	runnerScript := `#!/bin/sh
set -eu
c=0
if [ -f "` + countFile + `" ]; then c=$(cat "` + countFile + `"); fi
c=$((c + 1))
printf '%s\n' "$c" > "` + countFile + `"
pct=$(cat "` + covPctFile + `")
if [ -n "${MDF_COVERAGE_OUT:-}" ]; then
  printf '{"metrics":{"lines":{"covered":%s,"total":100}}}\n' "$pct" > "$MDF_COVERAGE_OUT"
fi
exit 0
`
	cfgYAML := `trunk: v4
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
verification:
  release:
    manual:
      - tests/playbooks/rel.md
modules:
  app:
    path: pkg/app
    test_cmd: "sh scripts/run.sh $MDF_COVERAGE_OUT"
    coverage_targets:
      lines: 80
    release:
      coverage_targets:
        lines: 90
    docs:
      - docs/system/app.md
`
	_, repo, bare := initDeliveryRepoWithBare(t, cfgYAML)
	writeFileDel(t, repo, "scripts/run.sh", runnerScript)
	writeFileDel(t, repo, "pkg/app/app.go", "package app\nfunc V() int { return 1 }\n")
	writeFileDel(t, repo, "docs/system/app.md", "# app\n\nTracks [app.go](../../pkg/app/app.go).\n")
	writeFileDel(t, repo, "tests/playbooks/rel.md", "---\nsuites: [release]\n---\n\nManual check.\n")
	writeFileDel(t, repo, "CHANGELOG.md", "# Changelog\n\n## [1.1.0] - 2026-12-29\n\n### Added\n\n- init\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "feat: init")
	runGitDel(t, repo, "remote", "add", "origin", bare)
	runGitDel(t, repo, "push", "-u", "origin", "v4")

	// 1) Invalid verify flags (#103: ERR_INVALID_USAGE, stdout == "", zero mutation).
	snapBad := testutil.SnapshotDir(t, repo)
	for _, badArgs := range [][]string{
		{"verify", "--confirm-manual"},
		{"verify", "--release", "--plan", "--confirm-manual"},
		{"verify", "--release", "--rerun-failed"},
		{"verify", "--release", "--module", "app", "--confirm-manual"},
		{"verify", "--release", "--confirm-manual", "--candidate", "worktree"},
	} {
		code, out, errS := runInProc(repo, badArgs...)
		testutil.AssertExitErrCode(t, code, out, errS, 2, errcode.ErrInvalidUsage)
	}
	testutil.AssertRepoUnchanged(t, repo, snapBad)

	// Start release/v1.1.0 and make a business commit so daily verify runs too (85% vs 80%/90%).
	code, out, errS := runInProc(repo, "start", "release", "1.1.0")
	if code != 0 || errS != "" {
		t.Fatalf("start release failed: %d %s %s", code, out, errS)
	}
	var startEnv struct {
		Data struct {
			WorktreePath string `json:"worktree_path"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &startEnv)
	relWT := startEnv.Data.WorktreePath

	writeFileDel(t, relWT, "pkg/app/app.go", "package app\nfunc V() int { return 2 }\n")
	writeFileDel(t, relWT, "changes/1.1.0/item.md", "---\ncategory: Added\n---\n\n- release item\n")
	runGitDel(t, relWT, "add", ".")
	runGitDel(t, relWT, "commit", "-m", "fix: release change")

	// Helper to record clean CR & FA on relWT when testing Publish/Deliver gates.
	recordCleanCR := func(dir string) {
		t.Helper()
		c, o, e := runInProc(dir, "cr", "--candidate", "head")
		if c != 0 || e != "" {
			t.Fatalf("cr failed: %d %s %s", c, o, e)
		}
		var env struct {
			Data struct {
				CodeDigest string `json:"code_digest"`
			} `json:"data"`
		}
		_ = json.Unmarshal([]byte(o), &env)
		if env.Data.CodeDigest == "" {
			return
		}
		recFile := filepath.Join(t.TempDir(), "cr.json")
		rec := `{"code_digest":"` + env.Data.CodeDigest + `","findings":[]}`
		if err := os.WriteFile(recFile, []byte(rec), 0o600); err != nil {
			t.Fatal(err)
		}
		if c, o, e := runInProc(dir, "cr", "--candidate", "head", "--record", recFile); c != 0 || e != "" {
			t.Fatalf("cr --record failed: %d %s %s", c, o, e)
		}
		// Record clean fact-audit too so route advances past fact to StagePublish.
		if c, o, e := runInProc(dir, "fa", "--candidate", "head", "--record-clean"); c != 0 || e != "" {
			t.Fatalf("fa --record-clean failed: %d %s %s", c, o, e)
		}
	}

	// 2) 85% passes daily verify (1 call), blocks publish --dry-run (zero tag), fails verify --release!
	resetCounterFile(t, countFile)
	if code, out, errS := runInProc(relWT, "verify"); code != 0 || errS != "" {
		t.Fatalf("daily verify 85%% failed: %d %s %s", code, out, errS)
	}
	if n := readCounterFile(t, countFile); n != 1 {
		t.Fatalf("expected daily verify calls=1, got %d", n)
	}
	snapPub := testutil.SnapshotDir(t, relWT)
	code, out, errS = runInProc(relWT, "publish", "--dry-run")
	testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrDeliveryBlocked)
	testutil.AssertRepoUnchanged(t, relWT, snapPub)
	code, out, errS = runInProc(relWT, "verify", "--release")
	if code != 1 || !strings.Contains(errS, string(verify.ErrVerifyFailed)) {
		t.Fatalf("expected verify --release exit 1 ERR_VERIFY_FAILED on 85%% < 90%%: code=%d out=%s err=%s", code, out, errS)
	}
	var failEnv struct {
		OK   bool `json:"ok"`
		Data struct {
			ReleaseMode   bool                        `json:"release_mode"`
			Modules       []verify.ModuleReport       `json:"modules"`
			ReleaseManual map[string]any              `json:"release_manual"`
		} `json:"data"`
	}
	if jErr := json.Unmarshal([]byte(out), &failEnv); jErr != nil || failEnv.OK || !failEnv.Data.ReleaseMode ||
		len(failEnv.Data.Modules) != 1 || failEnv.Data.Modules[0].Reason != "coverage_below_threshold" ||
		len(failEnv.Data.Modules[0].UnmetCoverage) != 1 || failEnv.Data.Modules[0].UnmetCoverage[0].Actual != 85 ||
		failEnv.Data.Modules[0].UnmetCoverage[0].Target != 90 {
		t.Fatalf("unexpected structured verify --release failure JSON: err=%v out=%s", jErr, out)
	}
	if _, hasFU := failEnv.Data.ReleaseManual["followup_command"]; hasFU {
		t.Fatalf("verify --release 85%% must NOT expose manual confirmation under followup_command: %s", out)
	}
	if got, _ := failEnv.Data.ReleaseManual["confirmation_command"].(string); got != "mdf verify --release --confirm-manual" {
		t.Fatalf("verify --release 85%% expected release_manual.confirmation_command, got %+v", failEnv.Data.ReleaseManual)
	}
	// Same-R recovery: raise coverage to 92% on the EXACT SAME commit R1 -> verify --release passes & clears unmet_coverage!
	writeFileDel(t, filepath.Dir(covPctFile), filepath.Base(covPctFile), "92\n")
	if code, out, errS := runInProc(relWT, "verify", "--release"); code != 0 || errS != "" {
		t.Fatalf("same-R recovery verify --release failed: %d %s %s", code, out, errS)
	} else {
		if strings.Contains(out, `"unmet_coverage"`) {
			t.Fatalf("expected passed verify --release to clear stale unmet_coverage: %s", out)
		}
		if strings.Contains(out, `"followup_command"`) {
			t.Fatalf("passed verify --release must NOT expose followup_command for manual confirmation: %s", out)
		}
	}

	// 3) Improve to 92% on new candidate R2: daily verify runs 1, verify --release reuses cache (still 1!).
	writeFileDel(t, filepath.Dir(covPctFile), filepath.Base(covPctFile), "92\n")
	writeFileDel(t, relWT, "pkg/app/app.go", "package app\nfunc V() int { return 3 }\n")
	runGitDel(t, relWT, "add", ".")
	runGitDel(t, relWT, "commit", "-m", "fix: bump R2")
	resetCounterFile(t, countFile)
	if code, out, errS := runInProc(relWT, "verify"); code != 0 || errS != "" {
		t.Fatalf("daily R2 verify failed: %d %s %s", code, out, errS)
	}
	if n := readCounterFile(t, countFile); n != 1 {
		t.Fatalf("expected daily R2 calls=1, got %d", n)
	}
	if code, out, errS := runInProc(relWT, "verify", "--release"); code != 0 || errS != "" {
		t.Fatalf("release R2 verify failed: %d %s %s", code, out, errS)
	}
	if n := readCounterFile(t, countFile); n != 1 {
		t.Fatalf("expected release R2 to reuse daily cache (calls=1), got %d", n)
	}
	recordCleanCR(relWT)

	// 4) Unconfirmed manual item: next & deliver --yolo keep confirmation command strictly out of followup_command
	//    (both top-level and nested verify.release_manual / route.release), publish blocks (zero tag), --sudo rejected!
	assertManualConfirmOnly := func(label, out string, wantVerifyNested bool) {
		t.Helper()
		if strings.Contains(out, `"followup_command"`) || strings.Contains(out, `"manual_followup_command"`) {
			t.Fatalf("%s must NOT classify manual confirmation as followup_command/manual_followup_command: %s", label, out)
		}
		var env struct {
			Data struct {
				Status              string   `json:"status"`
				FollowupArgs        []string `json:"followup_args"`
				FollowupCommand     string   `json:"followup_command"`
				ConfirmationArgs    []string `json:"confirmation_args"`
				ConfirmationCommand string   `json:"confirmation_command"`
				Verify              *struct {
					ReleaseManual map[string]any `json:"release_manual"`
				} `json:"verify"`
				Route struct {
					Release map[string]any `json:"release"`
				} `json:"route"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatalf("%s invalid JSON: %v\n%s", label, err, out)
		}
		if env.Data.FollowupCommand != "" || len(env.Data.FollowupArgs) != 0 {
			t.Fatalf("%s must have empty followup_*: %+v", label, env.Data)
		}
		if env.Data.ConfirmationCommand != "mdf verify --release --confirm-manual" || strings.Join(env.Data.ConfirmationArgs, " ") != "verify --release --confirm-manual" {
			t.Fatalf("%s unexpected confirmation_*: %+v", label, env.Data)
		}
		if got, _ := env.Data.Route.Release["manual_confirmation_command"].(string); got != "mdf verify --release --confirm-manual" {
			t.Fatalf("%s expected route.release.manual_confirmation_command, got %+v", label, env.Data.Route.Release)
		}
		if env.Data.Verify != nil && env.Data.Verify.ReleaseManual != nil {
			if got, _ := env.Data.Verify.ReleaseManual["confirmation_command"].(string); got != "mdf verify --release --confirm-manual" {
				t.Fatalf("%s expected verify.release_manual.confirmation_command, got %+v", label, env.Data.Verify.ReleaseManual)
			}
		} else if wantVerifyNested {
			t.Fatalf("%s expected nested verify.release_manual: %s", label, out)
		}
	}
	code, out, errS = runInProc(relWT, "next")
	if code != 0 || errS != "" || !strings.Contains(out, "release_manual_unconfirmed") {
		t.Fatalf("next on unconfirmed manual items failed: code=%d out=%s err=%s", code, out, errS)
	}
	assertManualConfirmOnly("next", out, false)

	code, out, errS = runInProc(relWT, "deliver", "--yolo")
	if code != 0 || errS != "" || !strings.Contains(out, `"awaiting_confirmation"`) || !strings.Contains(out, "release_manual_unconfirmed") {
		t.Fatalf("deliver --yolo must stop at awaiting_confirmation for manual items: code=%d out=%s err=%s", code, out, errS)
	}
	assertManualConfirmOnly("deliver --yolo", out, false)
	snapMan := testutil.SnapshotDir(t, relWT)
	code, out, errS = runInProc(relWT, "publish", "--dry-run")
	testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrDeliveryBlocked)
	testutil.AssertRepoUnchanged(t, relWT, snapMan)
	code, out, errS = runInProc(relWT, "publish", "--sudo", "bypass", "--dry-run")
	testutil.AssertExitErrCode(t, code, out, errS, 2, errcode.ErrInvalidUsage)
	testutil.AssertRepoUnchanged(t, relWT, snapMan)

	// Confirm manual reuses auto cache (calls stays 1!), omits confirmation_command, and next points to publish!
	if code, out, errS := runInProc(relWT, "verify", "--release", "--confirm-manual"); code != 0 || errS != "" {
		t.Fatalf("confirm-manual failed: %d %s %s", code, out, errS)
	} else if strings.Contains(out, `"confirmation_command"`) || strings.Contains(out, `"followup_command"`) {
		t.Fatalf("confirmed verify --release must omit confirmation_command/followup_command: %s", out)
	}
	if n := readCounterFile(t, countFile); n != 1 {
		t.Fatalf("expected confirm-manual to reuse auto cache (calls=1), got %d", n)
	}
	if code, out, errS := runInProc(relWT, "next"); code != 0 || errS != "" {
		t.Fatalf("post-confirm next failed: %d %s %s", code, out, errS)
	} else if strings.Contains(out, `"manual_confirmation_command"`) || strings.Contains(out, `"followup_command"`) || !strings.Contains(out, `"mdf publish 1.1.0"`) {
		t.Fatalf("post-confirm next expected publish confirmation and no manual confirm/followup command: %s", out)
	}
	if code, out, errS := runInProc(relWT, "publish", "1.1.0"); code != 0 || errS != "" {
		t.Fatalf("publish 1.1.0 failed: %d %s %s", code, out, errS)
	}

	// 5) Maintenance line support/1.2: reject --sudo, block unverified / unconfirmed, recover after verify --release + --confirm-manual!
	runGitDel(t, repo, "checkout", "-b", "support/1.2")
	runGitDel(t, repo, "push", "-u", "origin", "support/1.2")
	writeFileDel(t, repo, "pkg/app/app.go", "package app\nfunc V() int { return 9 }\n")
	writeFileDel(t, repo, "CHANGELOG.md", "# Changelog\n\n## [1.2.1] - 2026-12-29\n\n### Fixed\n\n- patch 1.2.1\n\n## [1.1.0] - 2026-12-29\n\n### Added\n\n- init\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "fix: patch 1.2.1")
	runGitDel(t, repo, "push", "origin", "support/1.2")

	snapSup := testutil.SnapshotDir(t, repo)
	code, out, errS = runInProc(repo, "publish", "1.2.1", "--target", "support/1.2", "--sudo", "bypass")
	testutil.AssertExitErrCode(t, code, out, errS, 2, errcode.ErrInvalidUsage)
	testutil.AssertRepoUnchanged(t, repo, snapSup)

	code, out, errS = runInProc(repo, "publish", "1.2.1", "--target", "support/1.2")
	testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrDeliveryBlocked)
	if !strings.Contains(errS, "mdf verify --release") {
		t.Fatalf("expected maintenance line block hint for verify --release, got %q", errS)
	}
	resetCounterFile(t, countFile)
	if code, out, errS := runInProc(repo, "verify", "--release"); code != 0 || errS != "" {
		t.Fatalf("support verify --release failed: %d %s %s", code, out, errS)
	}
	if n := readCounterFile(t, countFile); n != 1 {
		t.Fatalf("expected support verify --release calls=1, got %d", n)
	}
	code, out, errS = runInProc(repo, "publish", "1.2.1", "--target", "support/1.2")
	testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrDeliveryBlocked)
	if !strings.Contains(errS, "mdf verify --release --confirm-manual") {
		t.Fatalf("expected maintenance line manual confirm hint, got %q", errS)
	}
	if code, out, errS := runInProc(repo, "verify", "--release", "--confirm-manual"); code != 0 || errS != "" {
		t.Fatalf("support confirm-manual failed: %d %s %s", code, out, errS)
	}
	if n := readCounterFile(t, countFile); n != 1 {
		t.Fatalf("expected support confirm-manual to reuse cache (calls=1), got %d", n)
	}
	if code, out, errS := runInProc(repo, "publish", "1.2.1", "--target", "support/1.2"); code != 0 || errS != "" {
		t.Fatalf("support publish 1.2.1 failed: %d %s %s", code, out, errS)
	}
}

func TestCIHeadlessIssue172ReleaseCandidateVsArchiveMergeBack(t *testing.T) {
	t.Parallel()
	_, step2 := extractCIRunScripts(t, skillassets.CIHeadlessYML)
	repo := testutil.InitTempGitRepo(t)
	logFile := filepath.Join(t.TempDir(), "boot.log")
	writeFileDel(t, repo, ".agents/skills/mdf/boot.sh", "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \""+logFile+"\"\nexit 0\n")
	writeFileDel(t, repo, "a.txt", "v1\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "init")
	baseSHA := strings.TrimSpace(runGitDel(t, repo, "rev-parse", "HEAD"))

	runCase := func(name string, env []string, wantSub, forbidSub string) {
		t.Helper()
		_ = os.Remove(logFile)
		rc, out, errS := runBashScript(t, repo, env, step2)
		if rc != 0 {
			t.Fatalf("%s failed: rc=%d out=%s err=%s", name, rc, out, errS)
		}
		gotB, _ := os.ReadFile(logFile)
		got := string(gotB)
		if !strings.Contains(got, wantSub) {
			t.Fatalf("%s: expected %q in boot log, got:\n%s", name, wantSub, got)
		}
		if forbidSub != "" && strings.Contains(got, forbidSub) {
			t.Fatalf("%s: forbidden %q in boot log, got:\n%s", name, forbidSub, got)
		}
	}

	// 1) Pre-publish release/v1.1.0 with archive-only diff -> verify --release --if-declared (NEVER --confirm-manual!).
	runGitDel(t, repo, "checkout", "-b", "release/v1.1.0")
	writeFileDel(t, repo, "CHANGELOG.md", "# Changelog\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "chore: archive")
	runCase("pre-publish release PR",
		[]string{"EVENT_NAME=pull_request", "HEAD_REF=release/v1.1.0", "REF_NAME=refs/pull/1/merge", "PR_BASE_SHA=" + baseSHA},
		"verify --release --if-declared", "--confirm-manual")

	// 2) After annotated tag v1.1.0 is created on R and R_sync descends from R -> incremental path (NOT verify --release)!
	runGitDel(t, repo, "tag", "-a", "v1.1.0", "-m", "Release v1.1.0")
	writeFileDel(t, repo, "changes/1.1.0/sync.md", "sync\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "chore: post-publish sync")
	runCase("post-publish R_sync PR",
		[]string{"EVENT_NAME=pull_request", "HEAD_REF=release/v1.1.0", "REF_NAME=refs/pull/1/merge", "PR_BASE_SHA=" + baseSHA},
		"verify --against "+baseSHA, "verify --release")

	// 3) Ordinary branch -> incremental path.
	runGitDel(t, repo, "checkout", "-b", "feat/normal", baseSHA)
	runCase("ordinary branch PR",
		[]string{"EVENT_NAME=pull_request", "HEAD_REF=feat/normal", "REF_NAME=refs/pull/2/merge", "PR_BASE_SHA=" + baseSHA},
		"verify --against "+baseSHA, "verify --release")

	// 4) Maintenance line push without tag -> verify --release; after annotated v1.2.1 tag at HEAD -> incremental!
	runGitDel(t, repo, "checkout", "-b", "support/1.2", baseSHA)
	writeFileDel(t, repo, "a.txt", "v1.2.1\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "fix: patch")
	runCase("support push pre-tag",
		[]string{"EVENT_NAME=push", "REF_NAME=refs/heads/support/1.2", "PUSH_BEFORE_SHA=" + baseSHA},
		"verify --release", "--confirm-manual")
	runGitDel(t, repo, "tag", "-a", "v1.2.1", "-m", "Release v1.2.1")
	runCase("support push post-tag",
		[]string{"EVENT_NAME=push", "REF_NAME=refs/heads/support/1.2", "PUSH_BEFORE_SHA=" + baseSHA},
		"verify --against "+baseSHA, "verify --release")
}

func TestCLI172LocalBareGlobalReleaseThreshold85Vs90AndTag(t *testing.T) {
	t.Parallel()
	covPctFile := filepath.Join(t.TempDir(), "pct.txt")
	writeFileDel(t, filepath.Dir(covPctFile), filepath.Base(covPctFile), "85\n")

	runnerScript := `#!/bin/sh
set -eu
mode="${1:-daily}"
out="${2:-}"
pct=$(cat "` + covPctFile + `")
if [ "$mode" = "rel" ] && [ -n "$out" ]; then
  printf '{"metrics":{"lines":{"covered":%s,"total":100}}}\n' "$pct" > "$out"
fi
exit 0
`
	cfgYAML := `trunk: v4
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
verification:
  release:
    coverage_targets:
      lines: 90
modules:
  app:
    path: pkg/app
    test_cmd: "sh scripts/test.sh daily"
    release:
      test_cmd: "sh scripts/test.sh rel $MDF_COVERAGE_OUT"
    docs:
      - docs/system/app.md
`
	_, repo, bare := initDeliveryRepoWithBare(t, cfgYAML)
	writeFileDel(t, repo, "scripts/test.sh", runnerScript)
	writeFileDel(t, repo, "pkg/app/app.go", "package app\nfunc V() int { return 1 }\n")
	writeFileDel(t, repo, "docs/system/app.md", "# app\n\nTracks [app.go](../../pkg/app/app.go).\n")
	writeFileDel(t, repo, "CHANGELOG.md", "# Changelog\n\n## [1.1.0] - 2026-12-29\n\n### Added\n\n- init\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "feat: init")
	runGitDel(t, repo, "remote", "add", "origin", bare)
	runGitDel(t, repo, "push", "-u", "origin", "v4")

	// Start release/v1.1.0 with archive-only change.
	code, out, errS := runInProc(repo, "start", "release", "1.1.0")
	if code != 0 || errS != "" {
		t.Fatalf("start release failed: %d %s %s", code, out, errS)
	}
	var startEnv struct {
		Data struct {
			WorktreePath string `json:"worktree_path"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &startEnv)
	relWT := startEnv.Data.WorktreePath
	writeFileDel(t, relWT, "changes/1.1.0/item.md", "---\ncategory: Added\n---\n\n- archive only\n")
	runGitDel(t, relWT, "add", ".")
	runGitDel(t, relWT, "commit", "-m", "chore: archive release 1.1.0")
	candSHA := strings.TrimSpace(runGitDel(t, relWT, "rev-parse", "HEAD"))

	// Daily passes first; deliver --yolo --once at 85% MUST fail against top-level release 90% with zero tag anywhere.
	if c, o, e := runInProc(relWT, "verify"); c != 0 || e != "" {
		t.Fatalf("daily verify failed: %d %s %s", c, o, e)
	}
	code, out, errS = runInProc(relWT, "deliver", "--yolo", "--once")
	testutil.AssertExitErrCode(t, code, out, errS, 1, verify.ErrVerifyFailed)
	if !strings.Contains(errS, "coverage_below_threshold") || !strings.Contains(errS, "85") || !strings.Contains(errS, "90") {
		t.Fatalf("expected deliver --yolo --once error to report 85 < 90 coverage_below_threshold, got %q", errS)
	}
	snapRel := testutil.SnapshotDir(t, relWT)
	snapBare := testutil.SnapshotDir(t, bare)
	code, out, errS = runInProc(relWT, "publish", "--dry-run")
	testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrDeliveryBlocked)
	testutil.AssertRepoUnchanged(t, relWT, snapRel)
	testutil.AssertRepoUnchanged(t, bare, snapBare)
	if tags := strings.TrimSpace(runGitDel(t, relWT, "tag", "-l", "v1.1.0")); tags != "" {
		t.Fatalf("85%% candidate must NOT create local tag v1.1.0, got %q", tags)
	}
	if bareTags := strings.TrimSpace(runGitDel(t, bare, "tag", "-l", "v1.1.0")); bareTags != "" {
		t.Fatalf("85%% candidate must NOT create bare tag v1.1.0, got %q", bareTags)
	}

	// Recover to 95% on the exact same candidate -> publish succeeds and local tag points to candSHA.
	// Note: merge_mode: local creates annotated tag locally and does not push to bare.
	writeFileDel(t, filepath.Dir(covPctFile), filepath.Base(covPctFile), "95\n")
	if c, o, e := runInProc(relWT, "verify", "--release"); c != 0 || e != "" {
		t.Fatalf("recovery verify --release at 95%% failed: %d %s %s", c, o, e)
	}
	if c, o, e := runInProc(relWT, "publish", "1.1.0"); c != 0 || e != "" {
		t.Fatalf("publish 1.1.0 after 95%% recovery failed: %d %s %s", c, o, e)
	}
	gotTagSHA := strings.TrimSpace(runGitDel(t, relWT, "rev-parse", "v1.1.0^{commit}"))
	if gotTagSHA != candSHA {
		t.Fatalf("expected local tag v1.1.0 at %s, got %s", candSHA, gotTagSHA)
	}
	if bareTags := strings.TrimSpace(runGitDel(t, bare, "tag", "-l", "v1.1.0")); bareTags != "" {
		t.Fatalf("merge_mode=local should not push tag to bare, got %q", bareTags)
	}

	// Maintenance line support/1.1: actually run verify --release at 85% and verify 85 < 90,
	// then assert publish rejection leaves repo & bare unchanged with zero tag (#103),
	// then recover to 95% on the exact same support commit and verify annotated tag.
	runGitDel(t, repo, "checkout", "-b", "support/1.1", candSHA)
	runGitDel(t, repo, "push", "-u", "origin", "support/1.1")
	writeFileDel(t, repo, "CHANGELOG.md", "# Changelog\n\n## [1.1.1] - 2026-12-29\n\n### Fixed\n\n- patch\n\n## [1.1.0] - 2026-12-29\n\n### Added\n\n- init\n")
	writeFileDel(t, repo, "pkg/app/app.go", "package app\nfunc V() int { return 2 }\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "fix: patch 1.1.1")
	runGitDel(t, repo, "push", "origin", "support/1.1")
	supSHA := strings.TrimSpace(runGitDel(t, repo, "rev-parse", "HEAD"))

	writeFileDel(t, filepath.Dir(covPctFile), filepath.Base(covPctFile), "85\n")
	code, out, errS = runInProc(repo, "verify", "--release")
	if code != 1 || !strings.Contains(errS, string(verify.ErrVerifyFailed)) {
		t.Fatalf("support verify --release at 85%% must fail ERR_VERIFY_FAILED: code=%d out=%s err=%s", code, out, errS)
	}
	var supFail struct {
		OK   bool `json:"ok"`
		Data struct {
			ReleaseMode bool                  `json:"release_mode"`
			Modules     []verify.ModuleReport `json:"modules"`
		} `json:"data"`
	}
	if jErr := json.Unmarshal([]byte(out), &supFail); jErr != nil || supFail.OK || !supFail.Data.ReleaseMode ||
		len(supFail.Data.Modules) != 1 || supFail.Data.Modules[0].Reason != "coverage_below_threshold" ||
		len(supFail.Data.Modules[0].UnmetCoverage) != 1 || supFail.Data.Modules[0].UnmetCoverage[0].Actual != 85 ||
		supFail.Data.Modules[0].UnmetCoverage[0].Target != 90 {
		t.Fatalf("unexpected support verify --release 85%% failure JSON: err=%v out=%s", jErr, out)
	}
	snapSup := testutil.SnapshotDir(t, repo)
	snapSupBare := testutil.SnapshotDir(t, bare)
	code, out, errS = runInProc(repo, "publish", "1.1.1", "--target", "support/1.1")
	testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrDeliveryBlocked)
	testutil.AssertRepoUnchanged(t, repo, snapSup)
	testutil.AssertRepoUnchanged(t, bare, snapSupBare)
	if tags := strings.TrimSpace(runGitDel(t, repo, "tag", "-l", "v1.1.1")); tags != "" {
		t.Fatalf("support 85%% must NOT create tag v1.1.1, got %q", tags)
	}
	if bareTags := strings.TrimSpace(runGitDel(t, bare, "tag", "-l", "v1.1.1")); bareTags != "" {
		t.Fatalf("support 85%% must NOT push tag v1.1.1 to bare, got %q", bareTags)
	}

	writeFileDel(t, filepath.Dir(covPctFile), filepath.Base(covPctFile), "95\n")
	if c, o, e := runInProc(repo, "verify", "--release"); c != 0 || e != "" {
		t.Fatalf("support recovery verify --release at 95%% failed: %d %s %s", c, o, e)
	}
	if c, o, e := runInProc(repo, "publish", "1.1.1", "--target", "support/1.1"); c != 0 || e != "" {
		t.Fatalf("support publish 1.1.1 after 95%% recovery failed: %d %s %s", c, o, e)
	}
	gotSupTagSHA := strings.TrimSpace(runGitDel(t, repo, "rev-parse", "v1.1.1^{commit}"))
	if gotSupTagSHA != supSHA {
		t.Fatalf("expected support tag v1.1.1 at %s, got %s", supSHA, gotSupTagSHA)
	}
	if bareTags := strings.TrimSpace(runGitDel(t, bare, "tag", "-l", "v1.1.1")); bareTags != "" {
		t.Fatalf("merge_mode=local should not push support tag v1.1.1 to bare, got %q", bareTags)
	}
}
