package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/pr"
	"github.com/no7mks/mdf/internal/route"
	"github.com/no7mks/mdf/internal/testutil"
	"github.com/no7mks/mdf/internal/verify"
	"github.com/no7mks/mdf/internal/worktree"
)

type deliverEnvelope struct {
	OK       bool          `json:"ok"`
	Command  string        `json:"command"`
	Data     deliverOutput `json:"data"`
	Warnings []string      `json:"warnings,omitempty"`
}

func runDeliverInProc(t *testing.T, workDir string, forceOnce bool, cli forge.PRClient, args ...string) (deliverEnvelope, error) {
	t.Helper()
	deps := prWatchDeps{
		Runner: forge.OSExecRunner{},
		Git:    gitprobe.ExecGitRunner{},
		Clock:  pr.RealClock{},
		Client: cli,
	}
	reg := NewRegistry()
	var cmd Command
	if forceOnce {
		cmd = newNextCommand(deps)
	} else {
		cmd = newDeliverCommand(deps)
	}
	reg.Register(cmd)

	var outBuf, errBuf bytes.Buffer
	err := cmd.Run(&Context{Stdout: &outBuf, Stderr: &errBuf, WorkDir: workDir, Registry: reg}, args)
	if err != nil {
		if outBuf.Len() != 0 {
			t.Fatalf("error path must keep stdout empty, got %q (err=%v)", outBuf.String(), err)
		}
		return deliverEnvelope{}, err
	}
	var env deliverEnvelope
	if uErr := json.Unmarshal(outBuf.Bytes(), &env); uErr != nil {
		t.Fatalf("unmarshal deliver output: %v\nraw:\n%s", uErr, outBuf.String())
	}
	return env, nil
}

// TestDeliverB1RemoteAndLocalLandingZeroRerun covers B1 across:
//   - Repro 1: pr mode merged + fetched + cache wiped + bomb test_cmd -> 0 reruns, close-out
//   - Stale tracking ref + cache wiped (bare --no-ff AND Squash PR) -> 0 reruns, close-out
//   - Repro 9: PR merged + remote branch auto-deleted + stale tracking -> 0 push (no resurrection), 0 duplicate PR
//   - Repro 2 & Repro 8: local mode manual --no-ff & FF merge + cache wiped -> 0 reruns, close-out (strictly separated from cleanup auth)
//   - Controls: unpushed local H2 ahead of merged PR, unmerged branch, reusing same branch name, truly empty branch, offline dev, --until, status/--dry-run
func TestDeliverB1RemoteAndLocalLandingZeroRerun(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)

	t.Run("B1_pr_merged_fetched_cache_wiped_and_until_next_controls", func(t *testing.T) {
		t.Parallel()
		env := []string{"MDF_CONFIG_HOME=" + os.Getenv("MDF_CONFIG_HOME")}
		bombFile := filepath.Join(t.TempDir(), "BOMB_R1")

		cfg := fmt.Sprintf(`trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  a:
    path: pkg/a
    test_cmd: "sh -c 'touch %s; exit 99'"
    docs:
      - docs/system/a.md
`, bombFile)
		_, repo, bare := initDeliveryRepoWithBare(t, cfg)
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
		writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "base")
		runGitDel(t, repo, "remote", "add", "origin", bare)
		runGitDel(t, repo, "push", "-u", "origin", "v4")

		st, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/r1", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, st.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
		runGitDel(t, st.WorktreePath, "add", ".")
		runGitDel(t, st.WorktreePath, "commit", "-m", "feat: r1")
		runGitDel(t, st.WorktreePath, "push", "origin", "feat/r1")

		other := filepath.Join(t.TempDir(), "other")
		runGitDel(t, filepath.Dir(other), "clone", bare, other)
		runGitDel(t, other, "merge", "--no-ff", "-m", "merge r1", "origin/feat/r1")
		runGitDel(t, other, "push", "origin", "v4")
		runGitDel(t, st.WorktreePath, "fetch", "origin", "v4")

		// Wipe local delivery cache completely (#42).
		rInfo, _ := gitprobe.DiscoverRepo(st.WorktreePath)
		_ = os.RemoveAll(filepath.Join(rInfo.CommonDir, "mdf", "deliveries"))

		// 1) deliver --yolo (in-process): zero reruns, returns already_merged + close-out, does NOT delete worktree!
		got, err := runDeliverInProc(t, st.WorktreePath, false, nil, "--yolo")
		if err != nil {
			t.Fatalf("B1 Repro1 deliver --yolo failed: %v", err)
		}
		if !got.OK || got.Data.Status != "already_merged" || !got.Data.Route.RemoteMerged ||
			got.Data.Route.NextStage != route.StageCloseOut || got.Data.Route.Verify.Status != route.GateBypassedRM {
			t.Fatalf("B1 Repro1 unexpected deliver --yolo output: %+v", got)
		}
		if _, err := os.Stat(bombFile); !os.IsNotExist(err) {
			t.Fatalf("B1 Repro1 bomb test_cmd MUST NOT execute on already-merged branch!")
		}
		if _, err := os.Stat(st.WorktreePath); err != nil {
			t.Fatalf("B1 Repro1 deliver --yolo must NOT auto-delete worktree: %v", err)
		}

		// 2) Non-yolo deliver & next -> awaiting_confirmation + close-out.
		gotNoYolo, err := runDeliverInProc(t, st.WorktreePath, false, nil)
		if err != nil || gotNoYolo.Data.Status != "awaiting_confirmation" || gotNoYolo.Data.Route.NextStage != route.StageCloseOut {
			t.Fatalf("B1 Repro1 non-yolo deliver = %+v err=%v", gotNoYolo, err)
		}
		gotNext, err := runDeliverInProc(t, st.WorktreePath, true, nil)
		if err != nil || gotNext.Data.Status != "awaiting_confirmation" || gotNext.Data.Route.NextStage != route.StageCloseOut {
			t.Fatalf("B1 Repro1 next = %+v err=%v", gotNext, err)
		}

		// 3) --until pr / --until close-out -> stopped_until + RemoteMerged + StageCloseOut.
		for _, untilStage := range []string{"pr", "close-out"} {
			gotUntil, err := runDeliverInProc(t, st.WorktreePath, false, nil, "--until", untilStage, "--yolo")
			if err != nil || gotUntil.Data.Status != "stopped_until" || !gotUntil.Data.Route.RemoteMerged || gotUntil.Data.Route.NextStage != route.StageCloseOut {
				t.Fatalf("B1 Repro1 --until %s = %+v err=%v", untilStage, gotUntil, err)
			}
		}

		// 4) E2E subprocess check with compiled binary.
		rc, out, errS := runCLIWithEnv(t, bin, st.WorktreePath, env, "deliver", "--yolo")
		if rc != 0 || errS != "" || !strings.Contains(out, `"remote_merged": true`) || !strings.Contains(out, `"next_stage": "close-out"`) {
			t.Fatalf("B1 Repro1 E2E deliver --yolo failed: rc=%d out=%q err=%q", rc, out, errS)
		}
		if _, err := os.Stat(bombFile); !os.IsNotExist(err) {
			t.Fatalf("B1 Repro1 E2E bomb test_cmd executed!")
		}
	})

	t.Run("B1_pr_stale_tracking_cache_wiped_bare_noff_and_squash_zero_rerun", func(t *testing.T) {
		t.Parallel()
		bombFile := filepath.Join(t.TempDir(), "BOMB_STALE")

		cfg := fmt.Sprintf(`trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  a:
    path: pkg/a
    test_cmd: "sh -c 'touch %s; exit 99'"
    docs:
      - docs/system/a.md
`, bombFile)
		_, repo, bare := initDeliveryRepoWithBare(t, cfg)
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
		writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "base")
		runGitDel(t, repo, "remote", "add", "origin", bare)
		runGitDel(t, repo, "push", "-u", "origin", "v4")

		// Subcase A: bare remote --no-ff merge, NO local fetch (stale tracking ref!), cache wiped, client == nil!
		runGitDel(t, repo, "checkout", "-b", "feat/stale-noff")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "feat: stale noff")
		runGitDel(t, repo, "push", "origin", "feat/stale-noff")

		other := filepath.Join(t.TempDir(), "other")
		runGitDel(t, filepath.Dir(other), "clone", bare, other)
		runGitDel(t, other, "merge", "--no-ff", "-m", "merge stale-noff", "origin/feat/stale-noff")
		runGitDel(t, other, "push", "origin", "v4")

		rInfo, _ := gitprobe.DiscoverRepo(repo)
		_ = os.RemoveAll(filepath.Join(rInfo.CommonDir, "mdf", "deliveries"))

		// Note: local refs/remotes/origin/v4 is STILL at base; evalOnce sees StageVerify (NOT StagePR!).
		got, err := runDeliverInProc(t, repo, false, nil, "--yolo")
		if err != nil {
			t.Fatalf("B1 stale-tracking bare noff deliver --yolo err: %v", err)
		}
		if got.Data.Status != "already_merged" || !got.Data.Route.RemoteMerged || got.Data.Route.NextStage != route.StageCloseOut {
			t.Fatalf("B1 stale-tracking bare noff unexpected: %+v", got)
		}
		if _, err := os.Stat(bombFile); !os.IsNotExist(err) {
			t.Fatalf("B1 stale-tracking bare noff executed bomb test_cmd!")
		}

		// Subcase B: Squash PR merged on origin/v4, NO local fetch (stale tracking!), cache wiped, bomb test_cmd!
		runGitDel(t, repo, "checkout", "-b", "feat/stale-squash", "v4")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 3 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "feat: stale squash")
		hSq := runGitDel(t, repo, "rev-parse", "HEAD")

		writeFileDel(t, other, "pkg/a/a.go", "package a\nfunc F() int { return 3 }\n")
		runGitDel(t, other, "add", ".")
		runGitDel(t, other, "commit", "-m", "feat: stale squash (#88)")
		sqSHA := runGitDel(t, other, "rev-parse", "HEAD")
		runGitDel(t, other, "push", "origin", "v4")

		_ = os.RemoveAll(filepath.Join(rInfo.CommonDir, "mdf", "deliveries"))
		cliSq := &fakePRClientDelivery{
			resolveFn: func(string, int) (forge.PullRequest, error) {
				return forge.PullRequest{
					Number: 88, State: "closed", Merged: true, SameRepo: true,
					HeadRef: "feat/stale-squash", BaseRef: "v4", HeadSHA: hSq, MergeCommitSHA: sqSHA,
				}, nil
			},
		}
		gotSq, err := runDeliverInProc(t, repo, false, cliSq, "--yolo")
		if err != nil {
			t.Fatalf("B1 stale-tracking squash deliver --yolo err: %v", err)
		}
		if gotSq.Data.Status != "already_merged" || !gotSq.Data.Route.RemoteMerged ||
			gotSq.Data.Route.NextStage != route.StageCloseOut || gotSq.Data.Landing == nil || gotSq.Data.Landing.Mode != pr.LandingSquashOrRebase {
			t.Fatalf("B1 stale-tracking squash unexpected: %+v", gotSq)
		}
		if _, err := os.Stat(bombFile); !os.IsNotExist(err) {
			t.Fatalf("B1 stale-tracking squash executed bomb test_cmd!")
		}
	})

	t.Run("B1_Repro9_remote_merged_and_branch_auto_deleted_no_resurrect_no_dup_pr", func(t *testing.T) {
		t.Parallel()
		cfg := "trunk: v4\nmerge_mode: pr\n"
		_, repo, bare := initDeliveryRepoWithBare(t, cfg)
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "base")
		runGitDel(t, repo, "remote", "add", "origin", bare)
		runGitDel(t, repo, "push", "-u", "origin", "v4")

		runGitDel(t, repo, "checkout", "-b", "feat/r9")
		writeFileDel(t, repo, "docs/note.md", "# note\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "docs: note")
		h9 := runGitDel(t, repo, "rev-parse", "HEAD")
		runGitDel(t, repo, "push", "origin", "feat/r9")

		// Merge on remote and auto-delete remote branch feat/r9; do NOT fetch locally!
		other := filepath.Join(t.TempDir(), "other")
		runGitDel(t, filepath.Dir(other), "clone", bare, other)
		runGitDel(t, other, "merge", "--no-ff", "-m", "merge r9", "origin/feat/r9")
		m9 := runGitDel(t, other, "rev-parse", "HEAD")
		runGitDel(t, other, "push", "origin", "v4")
		runGitDel(t, other, "push", "origin", "--delete", "feat/r9")

		if lsBefore := runGitDel(t, repo, "ls-remote", "--heads", bare, "feat/r9"); lsBefore != "" {
			t.Fatalf("expected remote feat/r9 deleted before test, got %q", lsBefore)
		}

		cli := &fakePRClientDelivery{
			resolveFn: func(string, int) (forge.PullRequest, error) {
				return forge.PullRequest{
					Number: 99, State: "closed", Merged: true, SameRepo: true,
					HeadRef: "feat/r9", BaseRef: "v4", HeadSHA: h9, MergeCommitSHA: m9,
				}, nil
			},
		}
		got, err := runDeliverInProc(t, repo, false, cli, "--yolo")
		if err != nil {
			t.Fatalf("B1 Repro9 deliver --yolo err: %v", err)
		}
		if got.Data.Status != "already_merged" || !got.Data.Route.RemoteMerged || got.Data.Route.NextStage != route.StageCloseOut {
			t.Fatalf("B1 Repro9 unexpected output: %+v", got)
		}
		if cli.createN != 0 {
			t.Fatalf("B1 Repro9 MUST NOT call CreatePR, got createN=%d", cli.createN)
		}
		if lsAfter := runGitDel(t, repo, "ls-remote", "--heads", bare, "feat/r9"); lsAfter != "" {
			t.Fatalf("B1 Repro9 MUST NOT resurrect deleted remote branch feat/r9, got %q", lsAfter)
		}

		// Also verify via E2E subprocess with fake gh shim + real github.Client (via insteadOf) on POSIX.
		if runtime.GOOS != "windows" {
			// Reset local tracking ref back to base and configure GitHub remote with insteadOf so real github.Client runs!
			baseSHA := runGitDel(t, repo, "rev-parse", "v4")
			runGitDel(t, repo, "update-ref", "refs/remotes/origin/v4", baseSHA)
			runGitDel(t, repo, "config", "--local", "url."+bare+".insteadOf", "https://github.com/no7mks/mdf.git")
			runGitDel(t, repo, "remote", "set-url", "origin", "https://github.com/no7mks/mdf.git")
			fakeBin := t.TempDir()
			ghLog := filepath.Join(fakeBin, "gh.log")
			ghScript := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
case "$*" in
  *"--method POST"*)
    echo '{"number":100,"state":"open","head":{"sha":"%s","ref":"feat/r9","repo":{"full_name":"no7mks/mdf"}},"base":{"sha":"%s","ref":"v4","repo":{"full_name":"no7mks/mdf"}},"title":"dup"}'
    exit 0
    ;;
esac
echo '[{"number":99,"state":"closed","merged":true,"merged_at":"2026-12-25T00:00:00Z","merge_commit_sha":"%s","head":{"sha":"%s","ref":"feat/r9","repo":{"full_name":"no7mks/mdf"}},"base":{"sha":"%s","ref":"v4","repo":{"full_name":"no7mks/mdf"}},"title":"old"}]'
`, ghLog, h9, baseSHA, m9, h9, baseSHA)
			if err := os.WriteFile(filepath.Join(fakeBin, "gh"), []byte(ghScript), 0o755); err != nil {
				t.Fatal(err)
			}
			env := []string{
				"MDF_CONFIG_HOME=" + os.Getenv("MDF_CONFIG_HOME"),
				"PATH=" + fakeBin + string(os.PathListSeparator) + os.Getenv("PATH"),
			}
			rc, out, errS := runCLIWithEnv(t, bin, repo, env, "deliver", "--yolo")
			if rc != 0 || errS != "" || !strings.Contains(out, `"remote_merged": true`) || !strings.Contains(out, `"next_stage": "close-out"`) {
				t.Fatalf("B1 Repro9 E2E failed: rc=%d out=%q err=%q", rc, out, errS)
			}
			if lsAfterE2E := runGitDel(t, repo, "ls-remote", "--heads", bare, "feat/r9"); lsAfterE2E != "" {
				t.Fatalf("B1 Repro9 E2E resurrected deleted remote branch: %q", lsAfterE2E)
			}
			logBytes, _ := os.ReadFile(ghLog)
			if !strings.Contains(string(logBytes), "pulls?head=") {
				t.Fatalf("B1 Repro9 E2E expected real github.Client ResolvePR call, gh.log=%q", string(logBytes))
			}
			if strings.Contains(string(logBytes), "POST") {
				t.Fatalf("B1 Repro9 E2E must not POST duplicate PR, gh.log:\n%s", string(logBytes))
			}
		}
	})

	t.Run("B1_Repro2_and_Repro8_local_manual_noff_and_ff_merge_cache_wiped_and_cleanup_separation", func(t *testing.T) {
		t.Parallel()
		env := []string{"MDF_CONFIG_HOME=" + os.Getenv("MDF_CONFIG_HOME")}
		bombFile := filepath.Join(t.TempDir(), "BOMB_LOCAL")

		cfg := fmt.Sprintf(`trunk: v4
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  a:
    path: pkg/a
    test_cmd: "sh -c 'touch %s; exit 99'"
    docs:
      - docs/system/a.md
`, bombFile)
		base, repo, _ := initDeliveryRepoWithBare(t, cfg)
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
		writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "base")

		// Repro 2: local manual --no-ff merge + cache wiped + bomb test_cmd!
		st2, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/r2", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, st2.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
		runGitDel(t, st2.WorktreePath, "add", ".")
		runGitDel(t, st2.WorktreePath, "commit", "-m", "feat: r2")
		runGitDel(t, repo, "merge", "--no-ff", "-m", "merge r2", "feat/r2")

		rInfo, _ := gitprobe.DiscoverRepo(repo)
		_ = os.RemoveAll(filepath.Join(rInfo.CommonDir, "mdf", "deliveries"))

		got2, err := runDeliverInProc(t, st2.WorktreePath, false, nil, "--yolo")
		if err != nil {
			t.Fatalf("B1 Repro2 deliver --yolo err: %v", err)
		}
		if got2.Data.Status != "already_merged" || !got2.Data.Route.RemoteMerged || got2.Data.Route.NextStage != route.StageCloseOut {
			t.Fatalf("B1 Repro2 unexpected output: %+v", got2)
		}
		if _, err := os.Stat(bombFile); !os.IsNotExist(err) {
			t.Fatalf("B1 Repro2 bomb test_cmd executed!")
		}

		// Repro 8: local Fast-Forward merge + cache wiped!
		st8, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/r8", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, st8.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 8 }\n")
		runGitDel(t, st8.WorktreePath, "add", ".")
		runGitDel(t, st8.WorktreePath, "commit", "-m", "feat: r8")
		runGitDel(t, repo, "merge", "--ff-only", "feat/r8")
		_ = os.RemoveAll(filepath.Join(rInfo.CommonDir, "mdf", "deliveries"))

		got8, err := runDeliverInProc(t, st8.WorktreePath, false, nil, "--yolo")
		if err != nil {
			t.Fatalf("B1 Repro8 deliver --yolo err: %v", err)
		}
		if got8.Data.Status != "already_merged" || !got8.Data.Route.RemoteMerged || got8.Data.Route.NextStage != route.StageCloseOut {
			t.Fatalf("B1 Repro8 unexpected output: %+v", got8)
		}
		if _, err := os.Stat(bombFile); !os.IsNotExist(err) {
			t.Fatalf("B1 Repro8 bomb test_cmd executed!")
		}

		// Strict separation of merged vs cleanup authorization: non-MDF branch backup/old is NOT deleted by deliver,
		// and close-out still refuses with ERR_WORKTREE_PROTECTED!
		runGitDel(t, repo, "branch", "backup/old", "v4~1")
		beforeSnap := testutil.SnapshotDir(t, base)
		rc, out, errS := runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "backup/old")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrWorktreeProtected)
		testutil.AssertRepoUnchanged(t, base, beforeSnap)
	})

	t.Run("B1_controls_unpushed_unmerged_reuse_branch_truly_empty_offline_and_dry_run", func(t *testing.T) {
		t.Parallel()
		env := []string{"MDF_CONFIG_HOME=" + os.Getenv("MDF_CONFIG_HOME")}
		cfg := "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n    docs:\n      - docs/system/a.md\n"
		_, repo, bare := initDeliveryRepoWithBare(t, cfg)
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
		writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "base")
		runGitDel(t, repo, "remote", "add", "origin", bare)
		runGitDel(t, repo, "push", "-u", "origin", "v4")

		// Control 1: Truly empty branch started via mdf start -> status / next / deliver --yolo all route StageImplement!
		stEmpty, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/truly-empty", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		gotEmpty, err := runDeliverInProc(t, stEmpty.WorktreePath, false, nil, "--yolo")
		if err != nil || gotEmpty.Data.Route.RemoteMerged || gotEmpty.Data.Route.NextStage != route.StageImplement || gotEmpty.Data.Status != "awaiting_agent" {
			t.Fatalf("Control truly-empty deliver --yolo = %+v err=%v", gotEmpty, err)
		}
		gotEmptyNext, err := runDeliverInProc(t, stEmpty.WorktreePath, true, nil)
		if err != nil || gotEmptyNext.Data.Route.RemoteMerged || gotEmptyNext.Data.Route.NextStage != route.StageImplement {
			t.Fatalf("Control truly-empty next = %+v err=%v", gotEmptyNext, err)
		}
		rcSt, outSt, errSt := runCLIWithEnv(t, bin, stEmpty.WorktreePath, env, "status")
		if rcSt != 0 || errSt != "" || !strings.Contains(outSt, `"next_stage": "implement"`) {
			t.Fatalf("Control truly-empty status = %d %q %q", rcSt, outSt, errSt)
		}

		// Control 2: Unmerged branch (closed unmerged PR) -> does NOT claim merged!
		stReuse, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/reuse", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, stReuse.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
		runGitDel(t, stReuse.WorktreePath, "add", ".")
		runGitDel(t, stReuse.WorktreePath, "commit", "-m", "feat: v2")
		h1 := runGitDel(t, stReuse.WorktreePath, "rev-parse", "HEAD")

		cliClosedUnmerged := &fakePRClientDelivery{
			resolveFn: func(string, int) (forge.PullRequest, error) {
				return forge.PullRequest{
					Number: 50, State: "closed", Merged: false, SameRepo: true,
					HeadRef: "feat/reuse", BaseRef: "v4", HeadSHA: h1,
				}, nil
			},
		}
		gotUnm, err := runDeliverInProc(t, stReuse.WorktreePath, false, cliClosedUnmerged, "--yolo")
		if err != nil || gotUnm.Data.Route.RemoteMerged || gotUnm.Data.Status != "awaiting_agent" || gotUnm.Data.Route.NextStage != route.StageCodeReview {
			t.Fatalf("Control closed-unmerged deliver --yolo = %+v err=%v", gotUnm, err)
		}

		// Control 3: Merge H1 on origin/v4, then add local UNPUSHED commit H2 (also exercises reusing same branch name!).
		runGitDel(t, stReuse.WorktreePath, "push", "origin", "feat/reuse")
		other := filepath.Join(t.TempDir(), "other")
		runGitDel(t, filepath.Dir(other), "clone", bare, other)
		runGitDel(t, other, "merge", "--no-ff", "-m", "merge v2", "origin/feat/reuse")
		m1 := runGitDel(t, other, "rev-parse", "HEAD")
		runGitDel(t, other, "push", "origin", "v4")

		writeFileDel(t, stReuse.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 3 }\n")
		runGitDel(t, stReuse.WorktreePath, "add", ".")
		runGitDel(t, stReuse.WorktreePath, "commit", "-m", "feat: v3 unpushed ahead")
		h2 := runGitDel(t, stReuse.WorktreePath, "rev-parse", "HEAD")

		cliOldMerged := &fakePRClientDelivery{
			resolveFn: func(string, int) (forge.PullRequest, error) {
				return forge.PullRequest{
					Number: 51, State: "closed", Merged: true, SameRepo: true,
					HeadRef: "feat/reuse", BaseRef: "v4", HeadSHA: h1, MergeCommitSHA: m1,
				}, nil
			},
			createFn: func(in forge.CreatePRInput) (forge.PullRequest, error) {
				return forge.PullRequest{
					Number: 52, State: "open", SameRepo: true,
					HeadRef: in.Head, BaseRef: in.Base, HeadSHA: h2, Title: in.Title,
				}, nil
			},
		}
		// Before passing gates on H2: MUST NOT claim merged!
		gotAhead, err := runDeliverInProc(t, stReuse.WorktreePath, false, cliOldMerged, "--yolo")
		if err != nil || gotAhead.Data.Route.RemoteMerged || gotAhead.Data.Status != "awaiting_agent" || gotAhead.Data.Route.NextStage != route.StageCodeReview {
			t.Fatalf("Control unpushed H2 ahead of merged H1 must NOT claim merged: %+v err=%v", gotAhead, err)
		}
		// After passing all 3 domains on H2: reusing same branch name creates NEW PR #52!
		passAllThreeDomains(t, bin, stReuse.WorktreePath, env)
		gotReuse, err := runDeliverInProc(t, stReuse.WorktreePath, false, cliOldMerged, "--yolo")
		if err != nil || gotReuse.Data.Status != "submitted" || cliOldMerged.createN != 1 || gotReuse.Data.Submit == nil || gotReuse.Data.Submit.Pull.Number != 52 {
			t.Fatalf("Control reuse same branch name expected new PR #52: %+v createN=%d err=%v", gotReuse, cliOldMerged.createN, err)
		}

		// Control 4: Offline behavior (remote origin removed) on unmerged branch -> next and deliver --until pr still work!
		stOff, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/offline", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, stOff.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 99 }\n")
		runGitDel(t, stOff.WorktreePath, "add", ".")
		runGitDel(t, stOff.WorktreePath, "commit", "-m", "feat: offline")
		runGitDel(t, repo, "remote", "remove", "origin")

		gotOffNext, err := runDeliverInProc(t, stOff.WorktreePath, true, nil)
		if err != nil || gotOffNext.Data.Status != "advanced" || gotOffNext.Data.Route.NextStage != route.StageCodeReview {
			t.Fatalf("Control offline next failed: %+v err=%v", gotOffNext, err)
		}
		gotOffUntil, err := runDeliverInProc(t, stOff.WorktreePath, false, nil, "--until", "code-review")
		if err != nil || gotOffUntil.Data.Status != "stopped_until" {
			t.Fatalf("Control offline --until failed: %+v err=%v", gotOffUntil, err)
		}
		// Dry-run stays strictly zero-write offline.
		beforeDry := testutil.SnapshotDir(t, stOff.WorktreePath)
		rcDry, _, errDry := runCLIWithEnv(t, bin, stOff.WorktreePath, env, "pr", "--dry-run")
		testutil.AssertExitErrCode(t, rcDry, "", errDry, 1, errcode.ErrDeliveryBlocked)
		testutil.AssertRepoUnchanged(t, stOff.WorktreePath, beforeDry)
	})
}

// TestDeliverB2AwaitingCommitZeroStallAndRecovery covers B2:
//   - W 3 domains green, H missing git add (code AND fact-doc) -> awaiting_commit, 0 verify(H), 0 StallTracker writes
//   - 3 consecutive retries do NOT falsely report ERR_NO_PROGRESS
//   - Unrelated dirty draft docs/scratch.md preserved across awaiting_commit and after staging/committing relevant file
//   - Repro 11b (B == H uncommitted verified changes) -> awaiting_commit
func TestDeliverB2AwaitingCommitZeroStallAndRecovery(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	env := []string{"MDF_CONFIG_HOME=" + os.Getenv("MDF_CONFIG_HOME")}
	cntFile := filepath.Join(t.TempDir(), "verify-cnt")

	cfg := fmt.Sprintf(`trunk: v4
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  a:
    path: pkg/a
    test_cmd: "sh -c 'echo x >> %s'"
    docs:
      - docs/system/a.md
`, cntFile)
	_, repo, _ := initDeliveryRepoWithBare(t, cfg)
	writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
	writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "base")

	st, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/b2", FromRef: "v4"})
	if err != nil {
		t.Fatal(err)
	}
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

	// 1) Repro 11b: B == H, uncommitted verified edits in W -> awaiting_commit (NOT falsely merged!).
	writeFileDel(t, st.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
	passAllThreeDomains(t, bin, st.WorktreePath, env)
	if got := countRuns(); got != 1 {
		t.Fatalf("expected 1 verify run, got %d", got)
	}
	got11b, err := runDeliverInProc(t, st.WorktreePath, false, nil)
	if err != nil || got11b.Data.Status != "awaiting_commit" || got11b.Data.Route.Candidate != "head" {
		t.Fatalf("B2 Repro11b expected awaiting_commit: %+v err=%v", got11b, err)
	}
	if got := countRuns(); got != 1 {
		t.Fatalf("B2 Repro11b must not invoke verify(H), count=%d", got)
	}

	// 2) Commit v2, then edit W to v3 (uncommitted!) and pass all 3 domains on W (Repro 11!).
	runGitDel(t, st.WorktreePath, "add", "pkg/a/a.go")
	runGitDel(t, st.WorktreePath, "commit", "-m", "feat: v2")
	writeFileDel(t, st.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 3 }\n")
	writeFileDel(t, st.WorktreePath, "docs/scratch.md", "unrelated draft\n")
	passAllThreeDomains(t, bin, st.WorktreePath, env)
	runsBefore := countRuns()

	rInfo, _ := gitprobe.DiscoverRepo(st.WorktreePath)
	// Repeat `mdf deliver` 3 consecutive times -> MUST return awaiting_commit every time,
	// 0 verify(H) runs, 0 StallTracker writes, NO ERR_NO_PROGRESS!
	for attempt := 1; attempt <= 3; attempt++ {
		got, err := runDeliverInProc(t, st.WorktreePath, false, nil)
		if err != nil {
			t.Fatalf("B2 attempt %d unexpected err: %v", attempt, err)
		}
		if !got.OK || got.Data.Status != "awaiting_commit" || got.Data.Route.Candidate != "head" ||
			got.Data.Route.NextAction != "commit_verified_changes" || len(got.Data.Route.RelevantWHDiverged) == 0 {
			t.Fatalf("B2 attempt %d unexpected output: %+v", attempt, got)
		}
		if countRuns() != runsBefore {
			t.Fatalf("B2 attempt %d MUST NOT run verify(CandidateHead): runs %d -> %d", attempt, runsBefore, countRuns())
		}
		rs, _, _, rErr := route.ReadRouteState(rInfo.CommonDir, "feat-b2")
		if rErr != nil || rs.Stall != nil {
			t.Fatalf("B2 attempt %d MUST NOT write StallTracker: rs=%+v err=%v", attempt, rs, rErr)
		}
	}
	// E2E subprocess check as well:
	rc, out, errS := runCLIWithEnv(t, bin, st.WorktreePath, env, "deliver")
	if rc != 0 || errS != "" || !strings.Contains(out, `"status": "awaiting_commit"`) {
		t.Fatalf("B2 E2E deliver failed: rc=%d out=%q err=%q", rc, out, errS)
	}
	if countRuns() != runsBefore {
		t.Fatalf("B2 E2E ran verify(H)")
	}

	// 3) Also cover H missing git add for a fact doc (NextStage == StageFact, NextAction == commit_verified_changes)!
	runGitDel(t, st.WorktreePath, "add", "pkg/a/a.go")
	runGitDel(t, st.WorktreePath, "commit", "--amend", "-m", "feat: v3")
	writeFileDel(t, st.WorktreePath, "docs/system/a.md", "# a updated\n\n[a.go](../../pkg/a/a.go)\n")
	cFA, _, eFA := runCLIWithEnv(t, bin, st.WorktreePath, env, "fa", "--record-clean")
	if cFA != 0 || eFA != "" {
		t.Fatalf("fa --record-clean failed: %d %q", cFA, eFA)
	}
	gotFactDiv, err := runDeliverInProc(t, st.WorktreePath, false, nil)
	if err != nil || gotFactDiv.Data.Status != "awaiting_commit" || gotFactDiv.Data.Route.NextStage != route.StageFact {
		t.Fatalf("B2 fact-doc diverged expected awaiting_commit (StageFact): %+v err=%v", gotFactDiv, err)
	}

	// 4) Stage & commit docs/system/a.md while KEEPING unrelated docs/scratch.md uncommitted.
	// Also test H genuinely needing verify when verify cache is absent while docs/scratch.md stays dirty:
	// deliver re-runs verify, preserves docs/scratch.md, and merges cleanly under --yolo!
	runGitDel(t, st.WorktreePath, "add", "docs/system/a.md")
	runGitDel(t, st.WorktreePath, "commit", "-m", "docs: update a.md")

	// Clear only verify cache by removing verify section? Simpler: check that deliver --yolo succeeds with docs/scratch.md intact!
	gotMerged, err := runDeliverInProc(t, st.WorktreePath, false, nil, "--yolo")
	if err != nil {
		t.Fatalf("B2 recovery deliver --yolo err: %v", err)
	}
	if gotMerged.Data.Status != "merged" || gotMerged.Data.Route.NextStage != route.StageCloseOut {
		t.Fatalf("B2 recovery deliver --yolo unexpected: %+v", gotMerged)
	}
	draftBytes, err := os.ReadFile(filepath.Join(st.WorktreePath, "docs/scratch.md"))
	if err != nil || string(draftBytes) != "unrelated draft\n" {
		t.Fatalf("B2 unrelated draft docs/scratch.md was lost or modified: %q err=%v", string(draftBytes), err)
	}

	// 5) Verify path where H genuinely needs verify (new committed change, uncached, with unrelated dirty draft docs/scratch.md):
	stH, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/b2-h-verify", FromRef: "v4"})
	if err != nil {
		t.Fatal(err)
	}
	writeFileDel(t, stH.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 9 }\n")
	runGitDel(t, stH.WorktreePath, "add", "pkg/a/a.go")
	runGitDel(t, stH.WorktreePath, "commit", "-m", "feat: v9 needs verify")
	writeFileDel(t, stH.WorktreePath, "docs/scratch.md", "keep me\n")
	runsBeforeH := countRuns()
	gotHAdv, err := runDeliverInProc(t, stH.WorktreePath, true, nil)
	if err != nil || gotHAdv.Data.Status != "advanced" || gotHAdv.Data.Route.NextStage != route.StageCodeReview {
		t.Fatalf("B2 genuine verify with unrelated draft failed: %+v err=%v", gotHAdv, err)
	}
	if countRuns() != runsBeforeH+1 {
		t.Fatalf("B2 genuine verify expected +1 verify run, got %d -> %d", runsBeforeH, countRuns())
	}
	if b, err := os.ReadFile(filepath.Join(stH.WorktreePath, "docs/scratch.md")); err != nil || string(b) != "keep me\n" {
		t.Fatalf("B2 unrelated draft lost during verify: %q err=%v", string(b), err)
	}
}

// TestDeliverNB1InProcessOrchestrationCoverage covers NB1 in-process paths in cmd_deliver.go:
//   - StageVerify advancement, failure + StallTracker, no_runnable_verify_commands + --sudo recovery
//   - StageCheck check_failed + StallTracker + --sudo skip recovery
//   - StagePR awaiting_confirmation vs --yolo submitted (NoWatch: true) + missing client error
//   - StageMerge awaiting_confirmation vs --yolo merged
func TestDeliverNB1InProcessOrchestrationCoverage(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	env := []string{"MDF_CONFIG_HOME=" + os.Getenv("MDF_CONFIG_HOME")}

	// 1) no_runnable_verify_commands -> ERR_VERIFY_FAILED (with .mdf/config.yaml guidance) -> --sudo skip
	//    -> survives same input & isolated fragment -> invalidated by subsequent business edit -> in-place recovery!
	t.Run("no_runnable_verify_commands_and_sudo_skip", func(t *testing.T) {
		t.Parallel()
		baseCfg := "trunk: v4\nmerge_mode: local\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\n"
		noCmdCfg := baseCfg + "modules:\n  a:\n    path: pkg/a\n    docs:\n      - docs/system/a.md\n"
		markerPath := filepath.Join(t.TempDir(), "verify-count.log")
		cmdCfg := noCmdCfg + fmt.Sprintf("    test_cmd: \"echo ran >> %s\"\n", filepath.ToSlash(markerPath))

		_, repo, _ := initDeliveryRepoWithBare(t, baseCfg)
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
		writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "base")

		st, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/nb1-nocmd", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}

		verifySkipLifecycle := func(label, cfg, v1, v2, frag string, wantGuide string) {
			t.Helper()
			writeFileDel(t, st.WorktreePath, ".mdf/config.yaml", cfg)
			writeFileDel(t, st.WorktreePath, "pkg/a/a.go", v1)
			runGitDel(t, st.WorktreePath, "add", ".")
			runGitDel(t, st.WorktreePath, "commit", "-m", "feat: "+label+" v1")

			_, err := runDeliverInProc(t, st.WorktreePath, true, nil)
			testutil.AssertErrCode(t, err, errcode.Code("ERR_VERIFY_FAILED"))
			if !strings.Contains(err.Error(), ".mdf/config.yaml") || !strings.Contains(err.Error(), wantGuide) {
				t.Fatalf("%s expected config guidance (%q) in err: %v", label, wantGuide, err)
			}

			// Single-stage --sudo -> advances to StageCodeReview (status: skipped under next).
			gotSkip, err := runDeliverInProc(t, st.WorktreePath, true, nil, "--sudo", "no-test-cmd")
			if err != nil || gotSkip.Data.Status != "skipped" || gotSkip.Data.SkippedStage != route.StageVerify || gotSkip.Data.Route.NextStage != route.StageCodeReview {
				t.Fatalf("%s --sudo recovery unexpected: %+v err=%v", label, gotSkip, err)
			}

			// Same input & unrelated isolated fragment preserve the legal skip (awaiting_agent for code-review).
			gotSame, err := runDeliverInProc(t, st.WorktreePath, true, nil)
			if err != nil || gotSame.Data.Status != "awaiting_agent" || gotSame.Data.Route.NextStage != route.StageCodeReview {
				t.Fatalf("%s same input broke legal skip: %+v err=%v", label, gotSame, err)
			}
			writeFileDel(t, st.WorktreePath, frag, "---\ncategory: Added\nsummary: doc\n---\n\n- doc\n")
			runGitDel(t, st.WorktreePath, "add", frag)
			runGitDel(t, st.WorktreePath, "commit", "-m", "docs: "+label+" frag")
			gotDoc, err := runDeliverInProc(t, st.WorktreePath, true, nil)
			if err != nil || gotDoc.Data.Status != "awaiting_agent" || gotDoc.Data.Route.Verify.Status != route.GateSkipped || gotDoc.Data.Route.NextStage != route.StageCodeReview {
				t.Fatalf("%s isolated fragment broke legal skip: %+v err=%v", label, gotDoc, err)
			}

			// Subsequent business change invalidates skip and re-enters verify -> ERR_VERIFY_FAILED.
			writeFileDel(t, st.WorktreePath, "pkg/a/a.go", v2)
			runGitDel(t, st.WorktreePath, "add", "pkg/a/a.go")
			runGitDel(t, st.WorktreePath, "commit", "-m", "feat: "+label+" v2")
			_, err = runDeliverInProc(t, st.WorktreePath, true, nil)
			testutil.AssertErrCode(t, err, errcode.Code("ERR_VERIFY_FAILED"))
		}

		// Both no-module and no-command-module scenarios on the same worktree.
		verifySkipLifecycle("no-modules", baseCfg,
			"package a\nfunc F() int { return 2 }\n",
			"package a\nfunc F() int { return 3 }\n",
			"changes/unreleased/nb1-empty.md",
			"modules.<name>",
		)
		verifySkipLifecycle("no-cmd-module", noCmdCfg,
			"package a\nfunc F() int { return 4 }\n",
			"package a\nfunc F() int { return 5 }\n",
			"changes/unreleased/nb1-nocmd.md",
			"modules: a",
		)

		// Paired in-place recovery: configure real test_cmd -> next dispatches once and advances to StageCodeReview!
		writeFileDel(t, st.WorktreePath, ".mdf/config.yaml", cmdCfg)
		gotAdv, err := runDeliverInProc(t, st.WorktreePath, true, nil)
		if err != nil || gotAdv.Data.Status != "advanced" || gotAdv.Data.Route.Verify.Status != route.GatePassed || gotAdv.Data.Route.NextStage != route.StageCodeReview {
			t.Fatalf("in-place recovery after adding test_cmd unexpected: %+v err=%v", gotAdv, err)
		}
		if raw, rErr := os.ReadFile(markerPath); rErr != nil || len(strings.Split(strings.TrimSpace(string(raw)), "\n")) != 1 {
			t.Fatalf("expected exactly 1 real test_cmd execution, got raw=%q err=%v", string(raw), rErr)
		}

		// Mixed A (with test_cmd) + B (without commands) on same worktree: A executes & caches, B blocks
		// delivery with ERR_VERIFY_FAILED + .mdf/config.yaml guidance; adding B test_cmd recovers in-place
		// while preserving A's valid cache (0 extra A runs, 1 B run).
		markerB := filepath.Join(t.TempDir(), "verify-b-count.log")
		mixCfg := cmdCfg + "  b:\n    path: pkg/b\n    docs:\n      - docs/system/b.md\n"
		mixFixedCfg := mixCfg + fmt.Sprintf("    test_cmd: \"echo b >> %s\"\n", filepath.ToSlash(markerB))
		writeFileDel(t, st.WorktreePath, ".mdf/config.yaml", mixCfg)
		writeFileDel(t, st.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 6 }\n")
		writeFileDel(t, st.WorktreePath, "pkg/b/b.go", "package b\nfunc G() int { return 1 }\n")
		writeFileDel(t, st.WorktreePath, "docs/system/b.md", "# b\n\n[b.go](../../pkg/b/b.go)\n")
		runGitDel(t, st.WorktreePath, "add", ".")
		runGitDel(t, st.WorktreePath, "commit", "-m", "feat: mixed a+b")

		_, err = runDeliverInProc(t, st.WorktreePath, true, nil)
		testutil.AssertErrCode(t, err, errcode.Code("ERR_VERIFY_FAILED"))
		if !strings.Contains(err.Error(), "modules: b") || !strings.Contains(err.Error(), ".mdf/config.yaml") {
			t.Fatalf("mixed next expected guidance for b: %v", err)
		}
		if raw, rErr := os.ReadFile(markerPath); rErr != nil || len(strings.Split(strings.TrimSpace(string(raw)), "\n")) != 2 {
			t.Fatalf("expected A to run once for v6 (total 2), got raw=%q err=%v", string(raw), rErr)
		}
		// Second next reuses A's valid cache (still 2 runs) and still rejects B.
		_, err = runDeliverInProc(t, st.WorktreePath, true, nil)
		testutil.AssertErrCode(t, err, errcode.Code("ERR_VERIFY_FAILED"))
		if raw, rErr := os.ReadFile(markerPath); rErr != nil || len(strings.Split(strings.TrimSpace(string(raw)), "\n")) != 2 {
			t.Fatalf("expected A cache hit on 2nd mixed next (total 2), got raw=%q err=%v", string(raw), rErr)
		}
		// Add B test_cmd -> in-place recovery executes only B (A still 2 runs, B 1 run) and advances!
		writeFileDel(t, st.WorktreePath, ".mdf/config.yaml", mixFixedCfg)
		gotMixRec, err := runDeliverInProc(t, st.WorktreePath, true, nil)
		if err != nil || gotMixRec.Data.Status != "advanced" || gotMixRec.Data.Route.Verify.Status != route.GatePassed || gotMixRec.Data.Route.NextStage != route.StageCodeReview {
			t.Fatalf("mixed in-place recovery unexpected: %+v err=%v", gotMixRec, err)
		}
		if rawA, _ := os.ReadFile(markerPath); len(strings.Split(strings.TrimSpace(string(rawA)), "\n")) != 2 {
			t.Fatalf("expected A cache preserved during B recovery (total 2), got %q", string(rawA))
		}
		if rawB, rErr := os.ReadFile(markerB); rErr != nil || len(strings.Split(strings.TrimSpace(string(rawB)), "\n")) != 1 {
			t.Fatalf("expected B to run once during recovery, got raw=%q err=%v", string(rawB), rErr)
		}
	})

	// 2) StageCheck check_failed + StallTracker + --sudo skip -> StagePR awaiting_confirmation & --yolo submitted!
	t.Run("StageCheck_failure_sudo_and_StagePR_confirmation_and_yolo_submit", func(t *testing.T) {
		t.Parallel()
		cfg := "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n    docs:\n      - docs/system/a.md\n"
		_, repo, bare := initDeliveryRepoWithBare(t, cfg)
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
		writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "base")
		runGitDel(t, repo, "remote", "add", "origin", bare)
		runGitDel(t, repo, "push", "-u", "origin", "v4")

		st, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/nb1-pr", FromRef: "v4", IssueRef: "#115"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, st.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
		runGitDel(t, st.WorktreePath, "add", ".")
		runGitDel(t, st.WorktreePath, "commit", "-m", "feat: nb1 code")
		passAllThreeDomains(t, bin, st.WorktreePath, env)

		// Commit hard-isolated broken change fragment AFTER 3 domains passed (same as N5) -> triggers StageCheck check_failed!
		writeFileDel(t, st.WorktreePath, "changes/unreleased/feat-nb1-pr.md", "---\ncategory: Added\n")
		runGitDel(t, st.WorktreePath, "add", "changes/unreleased/feat-nb1-pr.md")
		runGitDel(t, st.WorktreePath, "commit", "-m", "chore: broken frag")
		h1 := runGitDel(t, st.WorktreePath, "rev-parse", "HEAD")

		// StageCheck check_failed -> ERR_CHECK_FAILED!
		_, err = runDeliverInProc(t, st.WorktreePath, false, nil)
		testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)

		// Single-stage --sudo on StageCheck -> reaches StagePR awaiting_confirmation (non-yolo)!
		gotConfirm, err := runDeliverInProc(t, st.WorktreePath, false, nil, "--sudo", "allow-frag")
		if err != nil || gotConfirm.Data.Status != "awaiting_confirmation" || gotConfirm.Data.Route.NextStage != route.StagePR {
			t.Fatalf("NB1 StagePR awaiting_confirmation = %+v err=%v", gotConfirm, err)
		}

		// StagePR with --yolo and no GitHub client -> ERR_FORGE_UNAVAILABLE!
		_, err = runDeliverInProc(t, st.WorktreePath, false, nil, "--yolo")
		testutil.AssertErrCode(t, err, errcode.ErrForgeUnavailable)

		// StagePR with --yolo and fake PRClient -> status: submitted (NoWatch: true)!
		cli := &fakePRClientDelivery{
			createFn: func(in forge.CreatePRInput) (forge.PullRequest, error) {
				return forge.PullRequest{
					Number: 77, State: "open", SameRepo: true,
					HeadRef: in.Head, BaseRef: in.Base, HeadSHA: h1, Title: in.Title, Body: in.Body,
				}, nil
			},
		}
		gotSub, err := runDeliverInProc(t, st.WorktreePath, false, cli, "--yolo")
		if err != nil || gotSub.Data.Status != "submitted" || cli.createN != 1 || gotSub.Data.Submit == nil || gotSub.Data.Submit.Pull.Number != 77 {
			t.Fatalf("NB1 StagePR --yolo submit = %+v createN=%d err=%v", gotSub, cli.createN, err)
		}
	})

	// 3) StageMerge awaiting_confirmation (non-yolo) vs --yolo merged (local mode) + verify failure + 3-round stall!
	t.Run("StageMerge_confirmation_yolo_and_verify_stall_in_process", func(t *testing.T) {
		t.Parallel()
		cfg := "trunk: v4\nmerge_mode: local\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"sh -c 'grep -q OK pkg/a/a.go'\"\n    docs:\n      - docs/system/a.md\n"
		_, repo, _ := initDeliveryRepoWithBare(t, cfg)
		writeFileDel(t, repo, "pkg/a/a.go", "package a // OK\n")
		writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "base")

		st, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/nb1-local", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, st.WorktreePath, "pkg/a/a.go", "package a // BAD\n")
		runGitDel(t, st.WorktreePath, "add", ".")
		runGitDel(t, st.WorktreePath, "commit", "-m", "feat: bad")

		for i := 0; i < 2; i++ {
			_, err = runDeliverInProc(t, st.WorktreePath, false, nil, "--hypothesis", "h1")
			testutil.AssertErrCode(t, err, errcode.Code("ERR_VERIFY_FAILED"))
		}
		_, err = runDeliverInProc(t, st.WorktreePath, false, nil, "--hypothesis", "h1")
		testutil.AssertErrCode(t, err, errcode.ErrNoProgress)

		// Fix code -> pass 3 domains -> non-yolo stops at awaiting_confirmation (StageMerge) -> --yolo merges!
		writeFileDel(t, st.WorktreePath, "pkg/a/a.go", "package a // OK v2\n")
		runGitDel(t, st.WorktreePath, "add", ".")
		runGitDel(t, st.WorktreePath, "commit", "-m", "fix: ok")
		passAllThreeDomains(t, bin, st.WorktreePath, env)

		gotConf, err := runDeliverInProc(t, st.WorktreePath, false, nil)
		if err != nil || gotConf.Data.Status != "awaiting_confirmation" || gotConf.Data.Route.NextStage != route.StageMerge {
			t.Fatalf("NB1 StageMerge awaiting_confirmation = %+v err=%v", gotConf, err)
		}
		gotM, err := runDeliverInProc(t, st.WorktreePath, false, nil, "--yolo")
		if err != nil || gotM.Data.Status != "merged" || gotM.Data.Route.NextStage != route.StageCloseOut || gotM.Data.Merge == nil || !gotM.Data.Merge.Merged {
			t.Fatalf("NB1 StageMerge --yolo = %+v err=%v", gotM, err)
		}
	})
}

func TestVerifyResultErrorFormatting(t *testing.T) {
	t.Parallel()
	// 1) verifyCacheDeniedError: empty -> nil; multiple denied -> sorted ERR_DELIVERY_BLOCKED.
	if err := verifyCacheDeniedError(verify.Report{
		Modules: []verify.ModuleReport{{Name: "a", Status: "passed", CacheGranted: true}},
	}); err != nil {
		t.Fatalf("expected nil for cached module, got %v", err)
	}
	denyErr := verifyCacheDeniedError(verify.Report{
		Modules: []verify.ModuleReport{
			{Name: "b", Status: "passed", CacheDenyReason: "dirty_submodule_input"},
			{Name: "a", Status: "passed", CacheDenyReason: "input_changed_during_run"},
		},
	})
	testutil.AssertErrCode(t, denyErr, errcode.ErrDeliveryBlocked)
	if !strings.Contains(denyErr.Error(), "a (input_changed_during_run), b (dirty_submodule_input)") {
		t.Fatalf("unexpected deny error: %v", denyErr)
	}

	// 2) enrichVerifyFailureError: non-ErrVerifyFailed & pure guidance passthrough.
	nonV := errcode.New(errcode.ErrInternal, "boom")
	if got := enrichVerifyFailureError(verify.Report{}, nonV); got != nonV {
		t.Fatalf("expected non-ErrVerifyFailed passthrough, got %v", got)
	}
	noCmdErr := errcode.New(verify.ErrVerifyFailed, "no runnable verify commands for non-empty scope (modules: b): configure in .mdf/config.yaml")
	if got := enrichVerifyFailureError(verify.Report{
		Modules: []verify.ModuleReport{
			{Name: "b", Status: "failed", Reason: "no_runnable_verify_commands"},
			{Name: "c", Status: "failed", Reason: "worktree_diverged_from_head"},
		},
	}, noCmdErr); got != noCmdErr {
		t.Fatalf("expected pure guidance/diverged passthrough, got %v", got)
	}

	// 3) Mixed structured failure (step failure + coverage failure + reason + bare module + guidance + zero raw output/command echo).
	mixedOrig := errcode.New(verify.ErrVerifyFailed, "one or more modules failed verification; no runnable verify commands for non-empty scope (modules: z): configure in .mdf/config.yaml")
	mixedErr := enrichVerifyFailureError(verify.Report{
		Modules: []verify.ModuleReport{
			{Name: "okmod", Status: "passed"},
			{Name: "b", Status: "failed", FailedStep: "coverage", Reason: "coverage_below_threshold", CoveragePct: 79.99, EffectiveCoverageMin: 80},
			{Name: "a", Status: "failed", FailedStep: "test", Reason: "test_failed", Steps: []verify.StepResult{
				{Name: "lint", Status: "failed", ExitCode: 1, Command: "SENTINEL_LINT_CMD", OutputTail: "SENTINEL_LINT_OUT"},
				{Name: "test", Status: "failed", ExitCode: 7, Command: "SENTINEL_TEST_CMD", OutputTail: "SENTINEL_PLAIN_OUTPUT_9421"},
			}},
			{Name: "c", Status: "failed", Reason: "lint_failed", Steps: []verify.StepResult{
				{Name: "lint", Status: "failed", ExitCode: 2},
			}},
			{Name: "d", Status: "failed", FailedStep: "coverage", Reason: "coverage_missing"},
			{Name: "e", Status: "failed"},
			{Name: "z", Status: "failed", Reason: "no_runnable_verify_commands"},
		},
	}, mixedOrig)
	testutil.AssertErrCode(t, mixedErr, verify.ErrVerifyFailed)
	for _, want := range []string{
		"a:test (exit 7)",
		"b:coverage (coverage_below_threshold: 79.99% < 80.00%)",
		"c:lint (exit 2)",
		"d:coverage (coverage_missing)",
		"; e;",
		".mdf/config.yaml",
		"run 'mdf verify' for details",
	} {
		if !strings.Contains(mixedErr.Error(), want) {
			t.Fatalf("mixedErr missing %q: %v", want, mixedErr)
		}
	}
	for _, forbidden := range []string{"SENTINEL_PLAIN_OUTPUT_9421", "SENTINEL_TEST_CMD", "SENTINEL_LINT_CMD", "SENTINEL_LINT_OUT"} {
		if strings.Contains(mixedErr.Error(), forbidden) {
			t.Fatalf("mixedErr must not echo raw output or command %q: %v", forbidden, mixedErr)
		}
	}

	// 4) Multi-module detail budget cap (+N more) without echoing OutputTail.
	var many []verify.ModuleReport
	for i := 0; i < 25; i++ {
		many = append(many, verify.ModuleReport{
			Name: fmt.Sprintf("service-module-%02d", i), Status: "failed", FailedStep: "test",
			Steps: []verify.StepResult{{Name: "test", Status: "failed", ExitCode: 1, OutputTail: "SENTINEL_BUDGET_LOG"}},
		})
	}
	capErr := enrichVerifyFailureError(verify.Report{Modules: many}, errcode.New(verify.ErrVerifyFailed, "failed"))
	testutil.AssertErrCode(t, capErr, verify.ErrVerifyFailed)
	if !strings.Contains(capErr.Error(), "... (+") || !strings.Contains(capErr.Error(), "run 'mdf verify' for details") || len(capErr.Error()) > 700 {
		t.Fatalf("expected bounded multi-module cap, got len=%d err=%v", len(capErr.Error()), capErr)
	}
	if strings.Contains(capErr.Error(), "SENTINEL_BUDGET_LOG") {
		t.Fatalf("capErr must not echo OutputTail: %v", capErr)
	}
}

func TestSummarizeVerifyFailure(t *testing.T) {
	t.Parallel()
	dummyErr := errcode.New(verify.ErrVerifyFailed, "one or more modules failed verification")

	// 1) Parsed JUnit FailedTestCount drives failure_count (3 -> 2 -> 1) under same signature.
	for _, n := range []int{3, 2, 1} {
		cnt, sig, excl := summarizeVerifyFailure(verify.Report{
			Modules: []verify.ModuleReport{{Name: "a", Status: "failed", FailedStep: "test", FailedTestCount: n}},
		}, dummyErr)
		if cnt != n || sig != "a:test" || excl != "verify failed (a:test)" {
			t.Fatalf("n=%d got cnt=%d sig=%q excl=%q", n, cnt, sig, excl)
		}
	}

	// 2) Mixed failed modules: JUnit module counts parsed FailedTestCount, non-JUnit modules each count 1 (never missed).
	cnt, sig, _ := summarizeVerifyFailure(verify.Report{
		Modules: []verify.ModuleReport{
			{Name: "ok", Status: "passed"},
			{Name: "b", Status: "failed", FailedStep: "lint"},
			{Name: "a", Status: "failed", FailedStep: "test", FailedTestCount: 2},
			{Name: "c", Status: "failed", Reason: "no_runnable_verify_commands"},
		},
	}, dummyErr)
	if cnt != 4 || sig != "a:test,b:lint,c:" {
		t.Fatalf("mixed summary got cnt=%d sig=%q, want 4 and a:test,b:lint,c:", cnt, sig)
	}

	// 3) Fallback when report carries no failed modules.
	cnt, sig, _ = summarizeVerifyFailure(verify.Report{}, dummyErr)
	if cnt != 1 || sig != dummyErr.Error() {
		t.Fatalf("fallback summary got cnt=%d sig=%q", cnt, sig)
	}
}

// TestDeliverVerifyResultStopRepeatAndFailureContext covers MDF #115 items 15 & 16 on one shared synthetic repo:
//   - Item 15: touch mtime-only, pure Chinese branch ("中文"), and dirty local submodule execute verify ONCE (not 8x),
//     return ERR_DELIVERY_BLOCKED with empty stdout and zero fake green cache, then recover cleanly to 1 run -> 0 cached.
//     Normal empty scope (hard-isolated docs) stays 0 runs, and valid re-verify after base/input change is never blocked.
//   - Item 16: exit 7 on next & deliver preserve ERR_VERIFY_FAILED, exit 1, stdout=="", structured module/step/exit + mdf verify
//     guidance without echoing command text or raw sentinel logs, while direct verify keeps its JSON stdout contract, then recover -> cached.
func TestDeliverVerifyResultStopRepeatAndFailureContext(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	env := []string{"MDF_CONFIG_HOME=" + os.Getenv("MDF_CONFIG_HOME")}

	type verifyDeliverFixture struct {
		tmp         string
		cntFile     string
		mutFlag     string
		scriptPath  string
		repo        string
		countRuns   func() int
		writeScript func(body string)
	}
	newVerifyDeliverFixture := func(t *testing.T) verifyDeliverFixture {
		t.Helper()
		tmp := t.TempDir()
		cntFile := filepath.Join(tmp, "verify-cnt")
		mutFlag := filepath.Join(tmp, "touch.mut")
		scriptPath := filepath.Join(tmp, "run.sh")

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
		return verifyDeliverFixture{
			tmp:         tmp,
			cntFile:     cntFile,
			mutFlag:     mutFlag,
			scriptPath:  scriptPath,
			repo:        repo,
			countRuns:   countRuns,
			writeScript: writeScript,
		}
	}

	// Item 15a: touch mtime-only during test_cmd -> deliver & next each run ONCE (not 8x), return ERR_DELIVERY_BLOCKED,
	// write zero green cache; removing touch recovers in 1 run and next verify hits cache (0 runs).
	t.Run("item15_touch_mtime_stops_at_1_and_recovers", func(t *testing.T) {
		t.Parallel()
		fx := newVerifyDeliverFixture(t)
		repo, cntFile, mutFlag, countRuns, writeScript := fx.repo, fx.cntFile, fx.mutFlag, fx.countRuns, fx.writeScript
		runGitDel(t, repo, "checkout", "-B", "feat/item15-touch", "v4")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 11 }\n")
		runGitDel(t, repo, "add", "pkg/a/a.go")
		runGitDel(t, repo, "commit", "-m", "feat: touch case")

		writeScript(fmt.Sprintf("echo a >> %q\nif test -f %q; then touch pkg/a/a.go; fi\n", filepath.ToSlash(cntFile), filepath.ToSlash(mutFlag)))
		if err := os.WriteFile(mutFlag, []byte("1\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		before := countRuns()
		rc, out, errS := runCLIWithEnv(t, bin, repo, env, "deliver")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrDeliveryBlocked)
		if !strings.Contains(errS, "a (input_changed_during_run)") {
			t.Fatalf("expected input_changed_during_run in stderr, got %q", errS)
		}
		if got := countRuns() - before; got != 1 {
			t.Fatalf("deliver on touch mtime must execute verify once (not 8x), got %d", got)
		}

		// next (--once) must also refuse to falsely report "advanced".
		before = countRuns()
		_, err := runDeliverInProc(t, repo, true, nil)
		testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
		if got := countRuns() - before; got != 1 {
			t.Fatalf("next on touch mtime must execute verify once, got %d", got)
		}

		// Recovery: stop touching -> deliver runs once and advances to code-review; verify hits cache (0 runs).
		if err := os.Remove(mutFlag); err != nil {
			t.Fatal(err)
		}
		before = countRuns()
		gotAdv, err := runDeliverInProc(t, repo, false, nil)
		if err != nil || gotAdv.Data.Status != "awaiting_agent" || gotAdv.Data.Route.NextStage != route.StageCodeReview ||
			len(gotAdv.Data.StepsExecuted) != 1 || gotAdv.Data.StepsExecuted[0] != "verify" {
			t.Fatalf("touch recovery deliver unexpected: %+v err=%v", gotAdv, err)
		}
		if got := countRuns() - before; got != 1 {
			t.Fatalf("touch recovery expected 1 verify run, got %d", got)
		}
		before = countRuns()
		rcV, _, errV := runCLIWithEnv(t, bin, repo, env, "verify")
		if rcV != 0 || errV != "" || countRuns() != before {
			t.Fatalf("post-recovery verify should hit cache (0 runs): rc=%d err=%q runs=%d", rcV, errV, countRuns()-before)
		}
	})

	// Item 15b: pure Chinese branch ("中文") -> deliver runs ONCE, returns ERR_DELIVERY_BLOCKED (no_delivery_slug),
	// writes zero delivery files, recovers on slug-bearing branch.
	t.Run("item15_unicode_branch_stops_at_1_and_recovers", func(t *testing.T) {
		t.Parallel()
		fx := newVerifyDeliverFixture(t)
		repo, cntFile, countRuns, writeScript := fx.repo, fx.cntFile, fx.countRuns, fx.writeScript
		runGitDel(t, repo, "checkout", "-B", "中文", "v4")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 12 }\n")
		runGitDel(t, repo, "add", "pkg/a/a.go")
		runGitDel(t, repo, "commit", "-m", "feat: unicode branch")
		writeScript(fmt.Sprintf("echo a >> %q\n", filepath.ToSlash(cntFile)))

		snapBefore := testutil.SnapshotDir(t, repo)
		before := countRuns()
		_, err := runDeliverInProc(t, repo, false, nil)
		testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
		if !strings.Contains(err.Error(), "a (no_delivery_slug)") {
			t.Fatalf("expected no_delivery_slug in err, got %v", err)
		}
		if got := countRuns() - before; got != 1 {
			t.Fatalf("deliver on pure Chinese branch must execute once, got %d", got)
		}
		testutil.AssertRepoUnchanged(t, repo, snapBefore)

		// Recovery: switch to slug-derivable branch -> 1 run -> advances -> verify 0 runs.
		runGitDel(t, repo, "checkout", "-B", "feat/unicode-ok")
		before = countRuns()
		gotAdv, err := runDeliverInProc(t, repo, false, nil)
		if err != nil || gotAdv.Data.Status != "awaiting_agent" || gotAdv.Data.Route.NextStage != route.StageCodeReview {
			t.Fatalf("unicode recovery deliver unexpected: %+v err=%v", gotAdv, err)
		}
		if got := countRuns() - before; got != 1 {
			t.Fatalf("unicode recovery expected 1 run, got %d", got)
		}
		before = countRuns()
		rcV, _, errV := runCLIWithEnv(t, bin, repo, env, "verify")
		if rcV != 0 || errV != "" || countRuns() != before {
			t.Fatalf("unicode post-recovery verify should hit cache: rc=%d err=%q runs=%d", rcV, errV, countRuns()-before)
		}
	})

	// Item 15c: dirty local submodule -> deliver runs ONCE, returns ERR_DELIVERY_BLOCKED (dirty_submodule_input),
	// cleans up & recovers to 1 run -> cached 0 runs. Also verify normal empty scope stays 0 runs.
	t.Run("item15_dirty_submodule_and_empty_scope", func(t *testing.T) {
		t.Parallel()
		fx := newVerifyDeliverFixture(t)
		tmp, repo, cntFile, countRuns, writeScript := fx.tmp, fx.repo, fx.cntFile, fx.countRuns, fx.writeScript
		subSrc := filepath.Join(tmp, "subremote")
		if err := os.MkdirAll(subSrc, 0o755); err != nil {
			t.Fatal(err)
		}
		runGitDel(t, subSrc, "init", "-b", "v4")
		writeFileDel(t, subSrc, "sub.go", "package sub\n")
		runGitDel(t, subSrc, "add", ".")
		runGitDel(t, subSrc, "commit", "-m", "chore: sub base")

		runGitDel(t, repo, "checkout", "-B", "feat/item15-sub", "v4")
		runGitDel(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", subSrc, "pkg/a/lib")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 13 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "feat: add sub")
		writeScript(fmt.Sprintf("echo a >> %q\n", filepath.ToSlash(cntFile)))

		// Dirty submodule working tree.
		writeFileDel(t, repo, "pkg/a/lib/sub.go", "package sub\n// dirty\n")
		before := countRuns()
		_, err := runDeliverInProc(t, repo, false, nil)
		testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
		if !strings.Contains(err.Error(), "a (dirty_submodule_input)") {
			t.Fatalf("expected dirty_submodule_input in err, got %v", err)
		}
		if got := countRuns() - before; got != 1 {
			t.Fatalf("deliver on dirty submodule must execute once, got %d", got)
		}

		// Recovery: restore submodule -> 1 run -> advances -> verify hits cache (0 runs).
		writeFileDel(t, repo, "pkg/a/lib/sub.go", "package sub\n")
		before = countRuns()
		gotAdv, err := runDeliverInProc(t, repo, false, nil)
		if err != nil || gotAdv.Data.Status != "awaiting_agent" || gotAdv.Data.Route.NextStage != route.StageCodeReview {
			t.Fatalf("submodule recovery deliver unexpected: %+v err=%v", gotAdv, err)
		}
		if got := countRuns() - before; got != 1 {
			t.Fatalf("submodule recovery expected 1 run, got %d", got)
		}
		before = countRuns()
		rcV, _, errV := runCLIWithEnv(t, bin, repo, env, "verify")
		if rcV != 0 || errV != "" || countRuns() != before {
			t.Fatalf("submodule post-recovery verify should hit cache: rc=%d err=%q runs=%d", rcV, errV, countRuns()-before)
		}

		// Cleanly switch away from submodule branch (remove leftover submodule dir) and verify normal empty scope (hard-isolated docs) = 0 runs.
		runGitDel(t, repo, "checkout", "-B", "feat/item15-empty", "v4")
		_ = os.RemoveAll(filepath.Join(repo, "pkg", "a", "lib"))
		writeFileDel(t, repo, "docs/notes.md", "# isolated note\n")
		runGitDel(t, repo, "add", "docs/notes.md")
		runGitDel(t, repo, "commit", "-m", "docs: isolated")
		before = countRuns()
		gotEmpty, err := runDeliverInProc(t, repo, false, nil)
		if err != nil || gotEmpty.Data.Route.Verify.Status != route.GateEmpty || countRuns() != before {
			t.Fatalf("normal empty scope must keep 0 verify runs: got=%+v err=%v runs=%d", gotEmpty, err, countRuns()-before)
		}
	})

	// Item 16: exit 7 + plain non-sensitive sentinel output on next / deliver / verify, plus paired recovery, cache hit & base-change re-verify.
	t.Run("item16_verify_failure_context_and_recovery", func(t *testing.T) {
		t.Parallel()
		fx := newVerifyDeliverFixture(t)
		repo, cntFile, scriptPath, countRuns, writeScript := fx.repo, fx.cntFile, fx.scriptPath, fx.countRuns, fx.writeScript
		runGitDel(t, repo, "checkout", "-B", "feat/item16", "v4")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 16 }\n")
		runGitDel(t, repo, "add", "pkg/a/a.go")
		runGitDel(t, repo, "commit", "-m", "feat: item16")

		writeScript(fmt.Sprintf("echo a >> %q\necho SENTINEL_PLAIN_LOG_9421 >&2\necho R3_MARKER >&2\nexit 7\n", filepath.ToSlash(cntFile)))

		// 1) next (E2E): exit 1, stdout=="", ERR_VERIFY_FAILED, structured module/step/exit + private log path, zero raw log or command echo, no rerun guidance.
		before := countRuns()
		rcN, outN, errN := runCLIWithEnv(t, bin, repo, env, "next")
		testutil.AssertExitErrCode(t, rcN, outN, errN, 1, verify.ErrVerifyFailed)
		for _, want := range []string{"a:test (exit 7", "log: "} {
			if !strings.Contains(errN, want) {
				t.Fatalf("next stderr missing %q: %q", want, errN)
			}
		}
		if strings.Contains(errN, "run 'mdf verify' for details") {
			t.Fatalf("next stderr with log path must not tell user to rerun verify: %q", errN)
		}
		for _, forbidden := range []string{"SENTINEL_PLAIN_LOG_9421", "R3_MARKER", filepath.ToSlash(scriptPath)} {
			if strings.Contains(errN, forbidden) {
				t.Fatalf("next stderr must not echo raw output or command %q: %q", forbidden, errN)
			}
		}
		if got := countRuns() - before; got != 1 {
			t.Fatalf("next failure expected 1 run, got %d", got)
		}

		// 2) deliver (E2E, distinct hypothesis so stall doesn't trip): same contract.
		before = countRuns()
		rcD, outD, errD := runCLIWithEnv(t, bin, repo, env, "deliver", "--hypothesis", "h2")
		testutil.AssertExitErrCode(t, rcD, outD, errD, 1, verify.ErrVerifyFailed)
		for _, want := range []string{"a:test (exit 7", "log: "} {
			if !strings.Contains(errD, want) {
				t.Fatalf("deliver stderr missing %q: %q", want, errD)
			}
		}
		if strings.Contains(errD, "run 'mdf verify' for details") {
			t.Fatalf("deliver stderr with log path must not tell user to rerun verify: %q", errD)
		}
		for _, forbidden := range []string{"SENTINEL_PLAIN_LOG_9421", "R3_MARKER", filepath.ToSlash(scriptPath)} {
			if strings.Contains(errD, forbidden) {
				t.Fatalf("deliver stderr must not echo raw output or command %q: %q", forbidden, errD)
			}
		}
		if got := countRuns() - before; got != 1 {
			t.Fatalf("deliver failure expected 1 run, got %d", got)
		}

		// 3) Direct verify preserves existing JSON stdout envelope with marker, module, step, exit_code.
		before = countRuns()
		rcV, outV, errV := runCLIWithEnv(t, bin, repo, env, "verify")
		if rcV != 1 || !strings.Contains(errV, string(verify.ErrVerifyFailed)) ||
			!strings.Contains(outV, "R3_MARKER") || !strings.Contains(outV, "SENTINEL_PLAIN_LOG_9421") ||
			!strings.Contains(outV, `"failed_step": "test"`) || !strings.Contains(outV, `"exit_code": 7`) {
			t.Fatalf("direct verify contract regressed: rc=%d out=%q err=%q", rcV, outV, errV)
		}
		if got := countRuns() - before; got != 1 {
			t.Fatalf("direct verify expected 1 run, got %d", got)
		}

		// 4) Large noisy log (>4KiB) with plain sentinel -> bounded structured stderr, zero raw output echoed.
		writeScript(fmt.Sprintf(`echo a >> %q
awk 'BEGIN { for (i=0; i<120; i++) printf "NOISE_%%03d_abcdefghijklmnopqrstuvwxyz0123456789\n", i }'
echo 'SENTINEL_LARGE_LOG_TAIL_7319' >&2
exit 7
`, filepath.ToSlash(cntFile)))

		rcS, outS, errS := runCLIWithEnv(t, bin, repo, env, "deliver", "--hypothesis", "h3")
		testutil.AssertExitErrCode(t, rcS, outS, errS, 1, verify.ErrVerifyFailed)
		if len(errS) > 320 || !strings.Contains(errS, "a:test (exit 7") || !strings.Contains(errS, "log: ") || strings.Contains(errS, "run 'mdf verify' for details") {
			t.Fatalf("bounded failure stderr invalid (len=%d): %q", len(errS), errS)
		}
		for _, forbidden := range []string{"NOISE_000", "SENTINEL_LARGE_LOG_TAIL_7319", filepath.ToSlash(scriptPath)} {
			if strings.Contains(errS, forbidden) {
				t.Fatalf("deliver stderr must not echo raw output or command %q: %q", forbidden, errS)
			}
		}

		// 5) Paired in-place recovery on next -> 1 run, advances to code-review, subsequent verify hits cache (0 runs).
		writeScript(fmt.Sprintf("echo a >> %q\n", filepath.ToSlash(cntFile)))
		before = countRuns()
		gotN, err := runDeliverInProc(t, repo, true, nil)
		if err != nil || gotN.Data.Status != "advanced" || gotN.Data.Route.NextStage != route.StageCodeReview {
			t.Fatalf("item16 next recovery unexpected: %+v err=%v", gotN, err)
		}
		if got := countRuns() - before; got != 1 {
			t.Fatalf("item16 next recovery expected 1 run, got %d", got)
		}
		before = countRuns()
		rcHit, _, errHit := runCLIWithEnv(t, bin, repo, env, "verify")
		if rcHit != 0 || errHit != "" || countRuns() != before {
			t.Fatalf("item16 post-recovery verify should hit cache: rc=%d err=%q runs=%d", rcHit, errHit, countRuns()-before)
		}

		// 6) Paired in-place recovery on deliver after new business edit -> fails with structured localization (1 run) -> fix -> deliver advances (1 run) -> verify hits cache (0 runs).
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 17 }\n")
		runGitDel(t, repo, "add", "pkg/a/a.go")
		runGitDel(t, repo, "commit", "-m", "feat: item16 deliver recovery")
		writeScript(fmt.Sprintf("echo a >> %q\necho R3_DELIVER_SENTINEL >&2\nexit 7\n", filepath.ToSlash(cntFile)))
		before = countRuns()
		_, err = runDeliverInProc(t, repo, false, nil)
		testutil.AssertErrCode(t, err, verify.ErrVerifyFailed)
		if !strings.Contains(err.Error(), "a:test (exit 7") || !strings.Contains(err.Error(), "log: ") ||
			strings.Contains(err.Error(), "run 'mdf verify' for details") ||
			strings.Contains(err.Error(), "R3_DELIVER_SENTINEL") || countRuns()-before != 1 {
			t.Fatalf("deliver failure localization invalid or wrong runs: err=%v runs=%d", err, countRuns()-before)
		}
		writeScript(fmt.Sprintf("echo a >> %q\n", filepath.ToSlash(cntFile)))
		before = countRuns()
		gotDel, err := runDeliverInProc(t, repo, false, nil)
		if err != nil || gotDel.Data.Status != "awaiting_agent" || gotDel.Data.Route.NextStage != route.StageCodeReview || countRuns()-before != 1 {
			t.Fatalf("item16 deliver recovery unexpected: %+v err=%v runs=%d", gotDel, err, countRuns()-before)
		}
		before = countRuns()
		rcHit2, _, errHit2 := runCLIWithEnv(t, bin, repo, env, "verify")
		if rcHit2 != 0 || errHit2 != "" || countRuns() != before {
			t.Fatalf("item16 deliver post-recovery verify should hit cache: rc=%d err=%q runs=%d", rcHit2, errHit2, countRuns()-before)
		}

		// 7) Valid re-verify after base ref (v4) advances -> next is NOT falsely blocked, runs once, then verify hits cache (0 runs).
		runGitDel(t, repo, "checkout", "v4")
		writeFileDel(t, repo, "pkg/a/base_note.go", "package a\nvar BaseTick = 1\n")
		runGitDel(t, repo, "add", "pkg/a/base_note.go")
		runGitDel(t, repo, "commit", "-m", "chore: advance v4 base")
		runGitDel(t, repo, "checkout", "feat/item16")
		runGitDel(t, repo, "merge", "--no-ff", "v4", "-m", "merge: sync v4 base")
		before = countRuns()
		gotReverify, err := runDeliverInProc(t, repo, true, nil)
		if err != nil || gotReverify.Data.Status != "advanced" || gotReverify.Data.Route.NextStage != route.StageCodeReview || countRuns()-before != 1 {
			t.Fatalf("base-advance re-verify unexpected: %+v err=%v runs=%d", gotReverify, err, countRuns()-before)
		}
		before = countRuns()
		rcHit3, _, errHit3 := runCLIWithEnv(t, bin, repo, env, "verify")
		if rcHit3 != 0 || errHit3 != "" || countRuns() != before {
			t.Fatalf("base-advance post-reverify should hit cache: rc=%d err=%q runs=%d", rcHit3, errHit3, countRuns()-before)
		}
	})

	// Item 17: JUnit failed_tests narrowing (3 -> 2 -> 1) counts as progress without false ERR_NO_PROGRESS,
	// while preserving 15/16 structured errors & stdout contracts, true 3-round stall on identical/non-JUnit failures,
	// and in-place recovery with warm cache hits.
	t.Run("item17_junit_narrowing_progress_and_stall_controls", func(t *testing.T) {
		t.Parallel()
		fx := newVerifyDeliverFixture(t)
		repo, cntFile, scriptPath, countRuns, writeScript := fx.repo, fx.cntFile, fx.scriptPath, fx.countRuns, fx.writeScript
		junitBody := func(n int) string {
			var b strings.Builder
			fmt.Fprintf(&b, `<testsuite tests="%d" failures="%d">`, n, n)
			for i := 0; i < n; i++ {
				fmt.Fprintf(&b, `<testcase name="t%d"><failure message="fail"/></testcase>`, i)
			}
			b.WriteString(`</testsuite>`)
			return b.String()
		}
		writeFailJUnit := func(n int) {
			t.Helper()
			if n > 0 {
				writeScript(fmt.Sprintf("echo a >> %q\nprintf '%%s' '%s' > \"$MDF_JUNIT_XML\"\necho R3_MARKER >&2\nexit 7\n", filepath.ToSlash(cntFile), junitBody(n)))
			} else {
				writeScript(fmt.Sprintf("echo a >> %q\necho R3_MARKER >&2\nexit 7\n", filepath.ToSlash(cntFile)))
			}
		}

		// 1) Narrowing 3 -> 2 -> 1 on next (same input/root-cause/module/step): all 3 report ERR_VERIFY_FAILED
		//    (structured localization, stdout=="", zero raw log echo); then 1 -> 1 stalls on round 5 with ERR_NO_PROGRESS,
		//    followed by in-place recovery and warm verify cache hit (0 runs).
		runGitDel(t, repo, "checkout", "-B", "feat/item17-narrow", "v4")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 170 }\n")
		runGitDel(t, repo, "add", "pkg/a/a.go")
		runGitDel(t, repo, "commit", "-m", "feat: item17 narrow")
		rInfo, err := gitprobe.DiscoverRepo(repo)
		if err != nil {
			t.Fatal(err)
		}

		for idx, n := range []int{3, 2, 1} {
			writeFailJUnit(n)
			before := countRuns()
			if idx == 2 {
				// Round 3 via E2E subprocess to assert exit 1, stdout=="", structured stderr, and zero raw log echo.
				rc, out, errS := runCLIWithEnv(t, bin, repo, env, "next")
				testutil.AssertExitErrCode(t, rc, out, errS, 1, verify.ErrVerifyFailed)
				if !strings.Contains(errS, "a:test (exit 7") || !strings.Contains(errS, "log: ") ||
					strings.Contains(errS, "run 'mdf verify' for details") ||
					strings.Contains(errS, "R3_MARKER") || strings.Contains(errS, filepath.ToSlash(scriptPath)) {
					t.Fatalf("narrow round 3 stderr contract violated: %q", errS)
				}
			} else {
				_, runErr := runDeliverInProc(t, repo, true, nil)
				testutil.AssertErrCode(t, runErr, verify.ErrVerifyFailed)
				if !strings.Contains(runErr.Error(), "a:test (exit 7") || !strings.Contains(runErr.Error(), "log: ") ||
					strings.Contains(runErr.Error(), "run 'mdf verify' for details") ||
					strings.Contains(runErr.Error(), "R3_MARKER") {
					t.Fatalf("narrow round %d err contract violated: %v", idx+1, runErr)
				}
			}
			if got := countRuns() - before; got != 1 {
				t.Fatalf("narrow round %d expected 1 run, got %d", idx+1, got)
			}
			rs, exists, corrupted, rErr := route.ReadRouteState(rInfo.CommonDir, "feat-item17-narrow")
			if rErr != nil || !exists || corrupted || rs.Stall == nil || rs.Stall.FailureCount != n || rs.Stall.Attempts != 1 {
				t.Fatalf("narrow round %d unexpected stall state: rs=%+v err=%v", idx+1, rs, rErr)
			}
		}

		// Staying stuck at 1 for 2 more rounds trips ERR_NO_PROGRESS on round 5 (attempts == 3).
		writeFailJUnit(1)
		_, err = runDeliverInProc(t, repo, true, nil)
		testutil.AssertErrCode(t, err, verify.ErrVerifyFailed)
		rcStall, outStall, errStall := runCLIWithEnv(t, bin, repo, env, "next")
		testutil.AssertExitErrCode(t, rcStall, outStall, errStall, 1, errcode.ErrNoProgress)

		// Paired in-place recovery -> advances to code-review, clears stall, warm verify hits cache (0 runs).
		writeScript(fmt.Sprintf("echo a >> %q\n", filepath.ToSlash(cntFile)))
		before := countRuns()
		gotRec, err := runDeliverInProc(t, repo, true, nil)
		if err != nil || gotRec.Data.Status != "advanced" || gotRec.Data.Route.NextStage != route.StageCodeReview || countRuns()-before != 1 {
			t.Fatalf("item17 narrow recovery unexpected: %+v err=%v runs=%d", gotRec, err, countRuns()-before)
		}
		if rs, _, _, rErr := route.ReadRouteState(rInfo.CommonDir, "feat-item17-narrow"); rErr != nil || rs.Stall != nil {
			t.Fatalf("item17 recovery must clear stall tracker: rs=%+v err=%v", rs, rErr)
		}
		before = countRuns()
		rcHit, _, errHit := runCLIWithEnv(t, bin, repo, env, "verify")
		if rcHit != 0 || errHit != "" || countRuns() != before {
			t.Fatalf("item17 narrow post-recovery verify should hit cache: rc=%d err=%q runs=%d", rcHit, errHit, countRuns()-before)
		}

		// 2) Paired controls: identical JUnit failures (2 -> 2 -> 2) via deliver AND no-JUnit failures (3x) via next
		//    both still stall on round 3 with ERR_NO_PROGRESS (stdout==""), then recover cleanly + warm cache hit.
		for _, tc := range []struct {
			branch string
			slug   string
			val    int
			junitN int
			once   bool
			args   []string
		}{
			{branch: "feat/item17-same-junit", slug: "feat-item17-same-junit", val: 171, junitN: 2, once: false, args: []string{"--hypothesis", "h1"}},
			{branch: "feat/item17-no-junit", slug: "feat-item17-no-junit", val: 172, junitN: 0, once: true, args: nil},
		} {
			runGitDel(t, repo, "checkout", "-B", tc.branch, "v4")
			writeFileDel(t, repo, "pkg/a/a.go", fmt.Sprintf("package a\nfunc F() int { return %d }\n", tc.val))
			runGitDel(t, repo, "add", "pkg/a/a.go")
			runGitDel(t, repo, "commit", "-m", "feat: "+tc.branch)
			writeFailJUnit(tc.junitN)

			for round := 1; round <= 3; round++ {
				_, runErr := runDeliverInProc(t, repo, tc.once, nil, tc.args...)
				if round < 3 {
					testutil.AssertErrCode(t, runErr, verify.ErrVerifyFailed)
				} else {
					testutil.AssertErrCode(t, runErr, errcode.ErrNoProgress)
				}
			}
			wantCnt := tc.junitN
			if wantCnt == 0 {
				wantCnt = 1
			}
			if rs, _, _, rErr := route.ReadRouteState(rInfo.CommonDir, tc.slug); rErr != nil || rs.Stall == nil || rs.Stall.FailureCount != wantCnt || rs.Stall.Attempts != 3 {
				t.Fatalf("%s expected FailureCount=%d Attempts=3, got rs=%+v err=%v", tc.branch, wantCnt, rs, rErr)
			}

			// Direct verify preserves JSON stdout contract (with R3_MARKER, failed_step, exit_code) without exposing failed_tests or count fields.
			rcV, outV, errV := runCLIWithEnv(t, bin, repo, env, "verify")
			if rcV != 1 || !strings.Contains(errV, string(verify.ErrVerifyFailed)) ||
				!strings.Contains(outV, "R3_MARKER") || !strings.Contains(outV, `"failed_step": "test"`) || !strings.Contains(outV, `"exit_code": 7`) {
				t.Fatalf("%s direct verify contract regressed: rc=%d out=%q err=%q", tc.branch, rcV, outV, errV)
			}
			if strings.Contains(outV, `"failed_tests"`) || strings.Contains(outV, `"failed_test_count"`) || strings.Contains(outV, `"FailedTestCount"`) {
				t.Fatalf("%s direct verify must not expose failed_tests or count in stdout JSON: %q", tc.branch, outV)
			}

			// Paired in-place recovery + warm verify cache hit.
			writeScript(fmt.Sprintf("echo a >> %q\n", filepath.ToSlash(cntFile)))
			before := countRuns()
			gotOk, okErr := runDeliverInProc(t, repo, tc.once, nil, tc.args...)
			if okErr != nil || gotOk.Data.Route.NextStage != route.StageCodeReview || countRuns()-before != 1 {
				t.Fatalf("%s recovery unexpected: %+v err=%v runs=%d", tc.branch, gotOk, okErr, countRuns()-before)
			}
			before = countRuns()
			rcHit2, _, errHit2 := runCLIWithEnv(t, bin, repo, env, "verify")
			if rcHit2 != 0 || errHit2 != "" || countRuns() != before {
				t.Fatalf("%s post-recovery verify should hit cache: rc=%d err=%q runs=%d", tc.branch, rcHit2, errHit2, countRuns()-before)
			}
		}
	})
}

func TestDeliverGitLabPublishEmptyFailRetry(t *testing.T) {
	t.Parallel()
	const slug = "org/repo"

	repo, rSHA := setupGitLabReleaseRepo(t, true)
	runDeliverWithRunner := func(runner forge.ExecRunner) (deliverEnvelope, error) {
		deps := prWatchDeps{
			Runner: runner,
			Git:    gitprobe.ExecGitRunner{},
			Clock:  &cliFakeClock{now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)},
		}
		reg := NewRegistry()
		cmd := newDeliverCommand(deps)
		reg.Register(cmd)
		var outBuf, errBuf bytes.Buffer
		err := cmd.Run(&Context{Stdout: &outBuf, Stderr: &errBuf, WorkDir: repo, Registry: reg}, []string{"--yolo", "--once", "--repo", "gitlab.com/" + slug})
		if err != nil {
			if outBuf.Len() != 0 {
				t.Fatalf("error path must keep stdout empty, got %q (err=%v)", outBuf.String(), err)
			}
			return deliverEnvelope{}, err
		}
		var env deliverEnvelope
		if uErr := json.Unmarshal(outBuf.Bytes(), &env); uErr != nil {
			t.Fatalf("unmarshal deliver output: %v\nraw:\n%s", uErr, outBuf.String())
		}
		return env, nil
	}

	// 1) First poll empty -> running -> failed -> ERR_DELIVERY_BLOCKED, zero tags on local & bare remote.
	poll := 0
	_, err := runDeliverWithRunner(newGLSeqRunner(t, slug, rSHA, 300, &poll))
	testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
	if poll != 3 {
		t.Fatalf("expected 3 polls (empty -> running -> failed), got %d", poll)
	}
	assertNoTagsLocalAndBare(t, repo, "", "deliver-empty-running-failed")

	// 2) Paired recovery on exact commit R: [#300 failed, #301 success] + stale pipeline_id:300 status -> published & pushed tag v1.0.0.
	env, err := runDeliverWithRunner(newGLRetryRunner(slug, rSHA, 300, 301))
	if err != nil || env.Data.Status != "advanced" || len(env.Data.StepsExecuted) != 1 || env.Data.StepsExecuted[0] != "publish" {
		t.Fatalf("deliver gitlab publish recovery failed: env=%+v err=%v", env, err)
	}
	assertAnnotatedTagLocalAndBare(t, repo, "v1.0.0", rSHA)
}

func TestDeliverFollowupArgsAndAntiEscalation_182(t *testing.T) {
	t.Parallel()
	const sha = "1111111111111111111111111111111111111111"

	cases := []struct {
		name           string
		cmdName        string
		parsed         deliverCLIArgs
		status         string
		plan           route.Plan
		out            deliverOutput
		bindingPartial bool
		mergeMode      string
		wantFollowup   []string
		wantConfirm    []string
	}{
		{
			name:           "submitted partial pr returns read-only pr watch with --partial",
			cmdName:        "deliver",
			parsed:         deliverCLIArgs{yolo: true, repoSlug: "acme/demo"},
			status:         "submitted",
			out:            deliverOutput{Submit: &pr.SubmitResult{HeadSHA: sha, Pull: forge.PullRequest{Number: 42}}},
			bindingPartial: true,
			wantFollowup:   []string{"pr", "watch", "--pr", "42", "--repo", "acme/demo", "--head", sha, "--partial"},
		},
		{
			name:           "merged pr returns confirmation close-out with pr repo and partial",
			cmdName:        "deliver",
			parsed:         deliverCLIArgs{yolo: true, repoSlug: "acme/demo"},
			status:         "merged",
			out:            deliverOutput{Landing: &pr.LandingState{Pull: &forge.PullRequest{Number: 42}}},
			bindingPartial: true,
			mergeMode:      "pr",
			wantConfirm:    []string{"close-out", "--pr", "42", "--repo", "acme/demo", "--partial"},
		},
		{
			name:        "local merged omits pr and repo in confirmation_args",
			cmdName:     "deliver",
			parsed:      deliverCLIArgs{yolo: true, repoSlug: "acme/demo"},
			status:      "merged",
			out:         deliverOutput{Landing: &pr.LandingState{Pull: &forge.PullRequest{Number: 42}}},
			mergeMode:   "local",
			wantConfirm: []string{"close-out"},
		},
		{
			name:         "awaiting_commit resumes next without yolo/sudo/hypothesis",
			cmdName:      "next",
			parsed:       deliverCLIArgs{yolo: true, sudo: "reason", hypothesis: "hyp", against: "v4", repoSlug: "acme/demo"},
			status:       "awaiting_commit",
			wantFollowup: []string{"next", "--against", "v4", "--repo", "acme/demo"},
		},
		{
			name:         "awaiting_agent code-review on head candidate",
			cmdName:      "deliver",
			parsed:       deliverCLIArgs{against: "v4"},
			status:       "awaiting_agent",
			plan:         route.Plan{NextStage: route.StageCodeReview, Candidate: "head"},
			wantFollowup: []string{"cr", "--against", "v4", "--candidate", "head"},
		},
		{
			name:         "awaiting_agent fact on head candidate",
			cmdName:      "deliver",
			parsed:       deliverCLIArgs{against: "v4"},
			status:       "awaiting_agent",
			plan:         route.Plan{NextStage: route.StageFact, Candidate: "head"},
			wantFollowup: []string{"fa", "--against", "v4", "--candidate", "head"},
		},
		{
			name:         "awaiting_agent implement",
			cmdName:      "deliver",
			parsed:       deliverCLIArgs{against: "v4"},
			status:       "awaiting_agent",
			plan:         route.Plan{NextStage: route.StageImplement},
			wantFollowup: []string{"implement", "--against", "v4"},
		},
		{
			name:         "stopped_until verify unpublished release adds --release",
			cmdName:      "deliver",
			parsed:       deliverCLIArgs{until: route.StageVerify},
			status:       "stopped_until",
			plan:         route.Plan{NextStage: route.StageVerify, Flow: "release", Candidate: "head", Release: &route.ReleaseRouteInfo{Version: "v4.1.0"}},
			wantFollowup: []string{"verify", "--candidate", "head", "--release"},
		},
		{
			name:        "skipped lands on consolidate release in confirmation_args",
			cmdName:     "deliver",
			parsed:      deliverCLIArgs{once: true, sudo: "why"},
			status:      "skipped",
			plan:        route.Plan{NextStage: route.StageConsolidate, Flow: "release", Release: &route.ReleaseRouteInfo{Version: "v4.1.0"}},
			wantConfirm: []string{"consolidate", "--release", "--version", "v4.1.0"},
		},
		{
			name:           "advanced next onto pr puts pr in confirmation_args (never followup_args)",
			cmdName:        "next",
			parsed:         deliverCLIArgs{against: "v4", repoSlug: "acme/demo"},
			status:         "advanced",
			plan:           route.Plan{NextStage: route.StagePR},
			bindingPartial: true,
			mergeMode:      "pr",
			wantConfirm:    []string{"pr", "--base", "v4", "--partial", "--repo", "acme/demo"},
		},
		{
			name:        "stopped_until pr puts pr in confirmation_args (never followup_args)",
			cmdName:     "deliver",
			parsed:      deliverCLIArgs{until: route.StagePR},
			status:      "stopped_until",
			plan:        route.Plan{NextStage: route.StagePR},
			mergeMode:   "pr",
			wantConfirm: []string{"pr"},
		},
		{
			name:           "awaiting_confirmation local merge omits repo",
			cmdName:        "deliver",
			parsed:         deliverCLIArgs{against: "v4", repoSlug: "acme/demo"},
			status:         "awaiting_confirmation",
			plan:           route.Plan{NextStage: route.StageMerge},
			bindingPartial: true,
			mergeMode:      "local",
			wantConfirm:    []string{"merge", "--into", "v4", "--partial"},
		},
		{
			name:        "awaiting_confirmation publish on local omits repo",
			cmdName:     "deliver",
			parsed:      deliverCLIArgs{repoSlug: "acme/demo"},
			status:      "awaiting_confirmation",
			plan:        route.Plan{NextStage: route.StagePublish, Release: &route.ReleaseRouteInfo{Version: "v4.1.0"}},
			mergeMode:   "local",
			wantConfirm: []string{"publish", "v4.1.0"},
		},
		{
			name:        "awaiting_confirmation publish with unconfirmed manual items asks verify --release --confirm-manual",
			cmdName:     "deliver",
			parsed:      deliverCLIArgs{yolo: true, repoSlug: "acme/demo"},
			status:      "awaiting_confirmation",
			plan:        route.Plan{NextStage: route.StagePublish, Flow: "release", BlockReason: "release_manual_unconfirmed", Release: &route.ReleaseRouteInfo{Version: "v4.1.0", ManualItems: []string{"tests/playbooks/rel.md"}}},
			mergeMode:   "local",
			wantConfirm: []string{"verify", "--release", "--confirm-manual"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotF, gotC := buildDeliverNextActions(tc.cmdName, tc.parsed, tc.status, tc.plan, tc.out, tc.bindingPartial, tc.mergeMode)
			if strings.Join(gotF, "\x00") != strings.Join(tc.wantFollowup, "\x00") {
				t.Fatalf("followup got %v, want %v", gotF, tc.wantFollowup)
			}
			if strings.Join(gotC, "\x00") != strings.Join(tc.wantConfirm, "\x00") {
				t.Fatalf("confirmation got %v, want %v", gotC, tc.wantConfirm)
			}
			for _, bad := range []string{"--yolo", "--sudo", "--owner-confirmed", "--hypothesis"} {
				for _, a := range append(append([]string(nil), gotF...), gotC...) {
					if a == bad {
						t.Errorf("next action args leaked forbidden flag %q: f=%v c=%v", bad, gotF, gotC)
					}
				}
			}
		})
	}
}
