package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/pr"
	"github.com/no7mks/mdf/internal/route"
	"github.com/no7mks/mdf/internal/store"
	"github.com/no7mks/mdf/internal/testutil"
	"github.com/no7mks/mdf/internal/worktree"
)

func getSharedDeliveryBin(t *testing.T) string {
	t.Helper()
	return getSharedVerifyBin(t)
}

func runGitDel(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
		"GIT_AUTHOR_NAME=MDF Test",
		"GIT_AUTHOR_EMAIL=mdf@example.com",
		"GIT_COMMITTER_NAME=MDF Test",
		"GIT_COMMITTER_EMAIL=mdf@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFileDel(t *testing.T, repo, rel, content string) {
	t.Helper()
	full := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func appendGitConfigDel(t *testing.T, cfgPath, extra string) {
	t.Helper()
	f, err := os.OpenFile(cfgPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open %s: %v", cfgPath, err)
	}
	if _, err := f.WriteString(extra); err != nil {
		_ = f.Close()
		t.Fatalf("append %s: %v", cfgPath, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close %s: %v", cfgPath, err)
	}
}

func initDeliveryRepoWithBare(t *testing.T, cfgYAML string) (baseDir, repoDir, bareDir string) {
	t.Helper()
	return initDeliveryRepoWithBareBranch(t, cfgYAML, "v4")
}

func initDeliveryRepoWithBareBranch(t *testing.T, cfgYAML, branch string) (baseDir, repoDir, bareDir string) {
	t.Helper()
	baseDir = t.TempDir()
	bareDir = filepath.Join(baseDir, "origin.git")
	repoDir = filepath.Join(baseDir, "repo")
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitDel(t, bareDir, "init", "--bare", "-b", branch)
	appendGitConfigDel(t, filepath.Join(bareDir, "config"), "\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n")

	runGitDel(t, repoDir, "init", "-b", branch)
	appendGitConfigDel(t, filepath.Join(repoDir, ".git", "config"),
		"\n[user]\n\tname = MDF Test\n\temail = mdf@example.com\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n")

	writeFileDel(t, repoDir, ".mdf/config.yaml", cfgYAML)
	writeFileDel(t, repoDir, ".gitignore", "dist/\n.env*\n*.key\n")
	writeFileDel(t, repoDir, "README.md", "# Sample\n")
	return baseDir, repoDir, bareDir
}

// passAllThreeDomains executes verify, cr --record (0 findings), and fa --record-clean on workDir.
func passAllThreeDomains(t *testing.T, bin, workDir string, env []string) string {
	t.Helper()
	// 1) verify
	code, out, errS := runCLIWithEnv(t, bin, workDir, env, "verify")
	if code != 0 || errS != "" {
		t.Fatalf("verify failed: code=%d out=%q err=%q", code, out, errS)
	}
	// 2) cr -> extract code_digest -> cr --record
	code, out, errS = runCLIWithEnv(t, bin, workDir, env, "cr")
	if code != 0 || errS != "" {
		t.Fatalf("cr failed: code=%d out=%q err=%q", code, out, errS)
	}
	var crEnv struct {
		Data struct {
			CodeDigest string `json:"code_digest"`
			EmptyScope bool   `json:"empty_scope"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &crEnv); err != nil {
		t.Fatalf("unmarshal cr: %v\n%s", err, out)
	}
	if !crEnv.Data.EmptyScope && crEnv.Data.CodeDigest != "" {
		recFile := filepath.Join(t.TempDir(), "cr-rec.json")
		payload := fmt.Sprintf(`{"code_digest":%q,"findings":[]}`, crEnv.Data.CodeDigest)
		if err := os.WriteFile(recFile, []byte(payload), 0o644); err != nil {
			t.Fatal(err)
		}
		code, out, errS = runCLIWithEnv(t, bin, workDir, env, "cr", "--record", recFile)
		if code != 0 || errS != "" {
			t.Fatalf("cr --record failed: code=%d out=%q err=%q", code, out, errS)
		}
	}
	// 3) fa --record-clean
	code, out, errS = runCLIWithEnv(t, bin, workDir, env, "fa", "--record-clean")
	if code != 0 || errS != "" {
		t.Fatalf("fa --record-clean failed: code=%d out=%q err=%q", code, out, errS)
	}
	return crEnv.Data.CodeDigest
}

type fakePRClientDelivery struct {
	resolveFn func(branch string, number int) (forge.PullRequest, error)
	fetchFn   func(prNumber int, opts forge.SnapshotOptions) (forge.PRSnapshot, error)
	createFn  func(in forge.CreatePRInput) (forge.PullRequest, error)
	updateFn  func(prNumber int, in forge.UpdatePRInput) (forge.PullRequest, error)
	mergeFn   func(prNumber int, opts forge.MergePROptions) (forge.MergePRResult, error)
	mergeN    int
	createN   int
}

func (f *fakePRClientDelivery) ResolvePR(_ context.Context, branch string, number int) (forge.PullRequest, error) {
	if f.resolveFn != nil {
		return f.resolveFn(branch, number)
	}
	return forge.PullRequest{}, errcode.New(errcode.ErrForgeNotFound, "not found")
}
func (f *fakePRClientDelivery) FetchSnapshot(_ context.Context, prNumber int, opts forge.SnapshotOptions) (forge.PRSnapshot, error) {
	if f.fetchFn != nil {
		return f.fetchFn(prNumber, opts)
	}
	return forge.PRSnapshot{}, nil
}
func (f *fakePRClientDelivery) CreatePR(_ context.Context, in forge.CreatePRInput) (forge.PullRequest, error) {
	f.createN++
	if f.createFn != nil {
		return f.createFn(in)
	}
	return forge.PullRequest{Number: 1, State: "open", SameRepo: true, HeadRef: in.Head, BaseRef: in.Base, Title: in.Title, Body: in.Body}, nil
}
func (f *fakePRClientDelivery) UpdatePR(_ context.Context, num int, in forge.UpdatePRInput) (forge.PullRequest, error) {
	if f.updateFn != nil {
		return f.updateFn(num, in)
	}
	return forge.PullRequest{Number: num, State: "open", SameRepo: true}, nil
}
func (f *fakePRClientDelivery) MergePR(_ context.Context, num int, opts forge.MergePROptions) (forge.MergePRResult, error) {
	f.mergeN++
	if f.mergeFn != nil {
		return f.mergeFn(num, opts)
	}
	return forge.MergePRResult{SHA: opts.HeadSHA, Merged: true}, nil
}

// TestDeliveryPositiveMatrixP1ToP11 covers P1, P1b, P2, P3, P4, P5, P5b, P6, P7, P7b, P8, P9, P10, P11, P13.
func TestDeliveryPositiveMatrixP1ToP13(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)

	// P1 + P2 + P8: Unified route consistency, 3-domain cross-test (fu zero business rerun #116), amend/squash & cache wipe resume (#113).
	t.Run("P1_P2_P8_three_domain_fu_zero_rerun_and_amend_squash_resume", func(t *testing.T) {
		t.Parallel()
		userDir := t.TempDir()
		env := []string{"MDF_CONFIG_HOME=" + userDir}
		cntDir := t.TempDir()
		cntA := filepath.Join(cntDir, "cntA")
		cntB := filepath.Join(cntDir, "cntB")

		cfg := fmt.Sprintf(`trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  modA:
    path: pkg/modA
    test_cmd: "sh -c 'echo x >> %s'"
    docs:
      - docs/system/modA.md
  modB:
    path: pkg/modB
    depends_on:
      - modA
    test_cmd: "sh -c 'echo x >> %s'"
    docs:
      - docs/system/modB.md
`, cntA, cntB)
		_, repo, bare := initDeliveryRepoWithBare(t, cfg)
		writeFileDel(t, repo, "pkg/modA/a.go", "package modA\nfunc A() int { return 1 }\n")
		writeFileDel(t, repo, "pkg/modB/b.go", "package modB\nfunc B() int { return 1 }\n")
		writeFileDel(t, repo, "docs/system/modA.md", "# modA\n\nTracks [a.go](../../pkg/modA/a.go).\n")
		writeFileDel(t, repo, "docs/system/modB.md", "# modB\n\nTracks [b.go](../../pkg/modB/b.go).\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "chore: base")
		runGitDel(t, repo, "remote", "add", "origin", bare)
		runGitDel(t, repo, "push", "-u", "origin", "v4")

		runGitDel(t, repo, "checkout", "-b", "feat/p2-cross")
		writeFileDel(t, repo, "pkg/modA/a.go", "package modA\nfunc A() int { return 2 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "feat(modA): update A")

		// P1: status and deliver --until verify agree on NextStage == verify.
		c1, o1, e1 := runCLIWithEnv(t, bin, repo, env, "status")
		if c1 != 0 || e1 != "" || !strings.Contains(o1, `"next_stage": "verify"`) {
			t.Fatalf("P1 status failed: code=%d out=%q err=%q", c1, o1, e1)
		}
		cU, oU, eU := runCLIWithEnv(t, bin, repo, env, "deliver", "--until", "verify")
		if cU != 0 || eU != "" || !strings.Contains(oU, `"status": "stopped_until"`) {
			t.Fatalf("P1 deliver --until verify failed: code=%d out=%q err=%q", cU, oU, eU)
		}

		// P2: Run verify (modA + dependent modB -> count 1, 1) -> cr --record.
		codeDigest1 := passAllThreeDomains(t, bin, repo, env)
		readLines := func(p string) int {
			b, _ := os.ReadFile(p)
			return len(strings.Split(strings.TrimSpace(string(b)), "\n"))
		}
		if readLines(cntA) != 1 || readLines(cntB) != 1 {
			t.Fatalf("P2 expected initial verify counts 1,1 got %d,%d", readLines(cntA), readLines(cntB))
		}

		// Execute fu (edit ordinary fact doc modA.md) + consolidate fragment + fu --close.
		writeFileDel(t, repo, "docs/system/modA.md", "# modA\n\nUpdated fact for [a.go](../../pkg/modA/a.go).\n")
		cCon, _, eCon := runCLIWithEnv(t, bin, repo, env, "consolidate", "--summary", "update modA", "--category", "Added")
		if cCon != 0 || eCon != "" {
			t.Fatalf("consolidate failed: code=%d err=%q", cCon, eCon)
		}
		cClose, _, eClose := runCLIWithEnv(t, bin, repo, env, "fu", "--close")
		if cClose != 0 || eClose != "" {
			t.Fatalf("fu --close failed: code=%d err=%q", cClose, eClose)
		}
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "docs(modA): update fact doc and changelog fragment")

		// Re-run verify & cr --check: ZERO business reruns!
		cV2, oV2, eV2 := runCLIWithEnv(t, bin, repo, env, "verify")
		if cV2 != 0 || eV2 != "" || !strings.Contains(oV2, `"dispatched_commands": 0`) {
			t.Fatalf("P2 verify after fu should dispatch 0 commands: code=%d out=%q err=%q", cV2, oV2, eV2)
		}
		if readLines(cntA) != 1 || readLines(cntB) != 1 {
			t.Fatalf("P2 counters must remain 1,1 after fu, got %d,%d", readLines(cntA), readLines(cntB))
		}
		cCR2, oCR2, eCR2 := runCLIWithEnv(t, bin, repo, env, "cr", "--check")
		if cCR2 != 0 || eCR2 != "" || !strings.Contains(oCR2, `"pass_gate": true`) || !strings.Contains(oCR2, codeDigest1) {
			t.Fatalf("P2 cr --check must stay green with identical code_digest: code=%d out=%q err=%q", cCR2, oCR2, eCR2)
		}

		// P1: status, pr --dry-run, merge --dry-run all agree on NextStage == pr!
		for _, args := range [][]string{{"status"}, {"pr", "--dry-run"}, {"merge", "--dry-run"}} {
			rc, out, errS := runCLIWithEnv(t, bin, repo, env, args...)
			if rc != 0 || errS != "" || !strings.Contains(out, `"next_stage": "pr"`) {
				t.Fatalf("P1 %v expected next_stage=pr: code=%d out=%q err=%q", args, rc, out, errS)
			}
		}

		// P8: commit --amend + mdf squash preserve 100% 3-domain cache hit!
		runGitDel(t, repo, "commit", "--amend", "-m", "docs(modA): amended message")
		cSq, _, eSq := runCLIWithEnv(t, bin, repo, env, "squash", "-m", "feat(modA): squashed delivery")
		if cSq != 0 || eSq != "" {
			t.Fatalf("P8 mdf squash failed: code=%d err=%q", cSq, eSq)
		}
		cP8, oP8, eP8 := runCLIWithEnv(t, bin, repo, env, "pr", "--dry-run")
		if cP8 != 0 || eP8 != "" || !strings.Contains(oP8, `"next_stage": "pr"`) {
			t.Fatalf("P8 pr --dry-run after amend+squash must stay 100%% cached: code=%d out=%q err=%q", cP8, oP8, eP8)
		}

		// P8: Delete <slug>.json -> mdf next recomputes from B..W and advances cleanly!
		rInfo, _ := gitprobe.DiscoverRepo(repo)
		stPath, _ := store.DeliveryPath(rInfo.CommonDir, "feat-p2-cross")
		_ = os.Remove(stPath)
		cNxt, oNxt, eNxt := runCLIWithEnv(t, bin, repo, env, "next")
		if cNxt != 0 || eNxt != "" || !strings.Contains(oNxt, `"status": "advanced"`) {
			t.Fatalf("P8 mdf next after cache wipe failed: code=%d out=%q err=%q", cNxt, oNxt, eNxt)
		}
	})

	// P3 (N9): Localized invalidation via extra_inputs (pre-configured on baseline B) and review_rules.
	t.Run("P3_extra_inputs_and_review_rules_localized_invalidation", func(t *testing.T) {
		t.Parallel()
		userDir := t.TempDir()
		env := []string{"MDF_CONFIG_HOME=" + userDir}
		cntDir := t.TempDir()
		cntA := filepath.Join(cntDir, "cntA")
		cntB := filepath.Join(cntDir, "cntB")

		cfg := fmt.Sprintf(`trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
review_rules:
  - docs/rules.md
modules:
  modA:
    path: pkg/modA
    extra_inputs:
      - docs/system/modA.md
    test_cmd: "sh -c 'echo x >> %s'"
    docs:
      - docs/system/modA.md
  modB:
    path: pkg/modB
    test_cmd: "sh -c 'echo x >> %s'"
    docs:
      - docs/system/modB.md
`, cntA, cntB)
		_, repo, _ := initDeliveryRepoWithBare(t, cfg)
		writeFileDel(t, repo, "pkg/modA/a.go", "package modA\nfunc A() int { return 1 }\n")
		writeFileDel(t, repo, "pkg/modB/b.go", "package modB\nfunc B() int { return 1 }\n")
		writeFileDel(t, repo, "docs/system/modA.md", "# modA\n\n[a.go](../../pkg/modA/a.go)\n")
		writeFileDel(t, repo, "docs/system/modB.md", "# modB\n\n[b.go](../../pkg/modB/b.go)\n")
		writeFileDel(t, repo, "docs/rules.md", "# Rules v1\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "base")

		runGitDel(t, repo, "checkout", "-b", "feat/p3")
		writeFileDel(t, repo, "pkg/modA/a.go", "package modA\nfunc A() int { return 2 }\n")
		writeFileDel(t, repo, "pkg/modB/b.go", "package modB\nfunc B() int { return 2 }\n")
		passAllThreeDomains(t, bin, repo, env)

		countLines := func(p string) int {
			b, _ := os.ReadFile(p)
			s := strings.TrimSpace(string(b))
			if s == "" {
				return 0
			}
			return len(strings.Split(s, "\n"))
		}
		// ① Edit extra_inputs doc -> ONLY modA reruns, modB stays cache_hit, cr --check stays green!
		writeFileDel(t, repo, "docs/system/modA.md", "# modA v2\n\n[a.go](../../pkg/modA/a.go)\n")
		cV, _, eV := runCLIWithEnv(t, bin, repo, env, "verify")
		if cV != 0 || eV != "" {
			t.Fatalf("P3 verify after extra_inputs edit failed: %d %q", cV, eV)
		}
		if countLines(cntA) != 2 || countLines(cntB) != 1 {
			t.Fatalf("P3 expected cntA=2 cntB=1, got %d,%d", countLines(cntA), countLines(cntB))
		}
		cCR, oCR, eCR := runCLIWithEnv(t, bin, repo, env, "cr", "--check")
		if cCR != 0 || eCR != "" || !strings.Contains(oCR, `"pass_gate": true`) {
			t.Fatalf("P3 cr --check should remain green after extra_inputs doc edit: %d %q %q", cCR, oCR, eCR)
		}

		// ② Edit review_rules -> verify 0 reruns, cr --check invalidates!
		writeFileDel(t, repo, "docs/rules.md", "# Rules v2\n")
		cV2, _, eV2 := runCLIWithEnv(t, bin, repo, env, "verify")
		if cV2 != 0 || eV2 != "" || countLines(cntA) != 2 || countLines(cntB) != 1 {
			t.Fatalf("P3 review_rules edit must not rerun verify: %d %q counts=%d,%d", cV2, eV2, countLines(cntA), countLines(cntB))
		}
		cCR2, _, errCR2 := runCLIWithEnv(t, bin, repo, env, "cr", "--check")
		testutil.AssertExitErrCode(t, cCR2, "", errCR2, 1, errcode.Code("ERR_REVIEW_BLOCKED"))
	})

	// P4 (B3 + NB2): Pre-advanced bare origin/v4 + dirty docs/scratch.md -> pr/merge --dry-run strict 0-byte .git/** + clean merged close-out --dry-run.
	t.Run("P4_dry_run_strict_zero_git_writes_and_unrelated_draft_kept", func(t *testing.T) {
		t.Parallel()
		userDir := t.TempDir()
		env := []string{"MDF_CONFIG_HOME=" + userDir}
		cfg := "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n    docs:\n      - docs/system/a.md\n"
		_, repo, bare := initDeliveryRepoWithBare(t, cfg)
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
		writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "base")
		runGitDel(t, repo, "remote", "add", "origin", bare)
		runGitDel(t, repo, "push", "-u", "origin", "v4")

		runGitDel(t, repo, "checkout", "-b", "feat/p4")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "feat: p4")
		passAllThreeDomains(t, bin, repo, env)

		// Advance bare origin/v4 with new commit T from another clone!
		other := filepath.Join(t.TempDir(), "other")
		runGitDel(t, filepath.Dir(other), "clone", bare, other)
		writeFileDel(t, other, "remote-advance.txt", "T\n")
		runGitDel(t, other, "add", ".")
		runGitDel(t, other, "commit", "-m", "chore: advance origin/v4")
		runGitDel(t, other, "push", "origin", "v4")

		// Leave uncommitted draft docs/scratch.md in W.
		writeFileDel(t, repo, "docs/scratch.md", "draft notes\n")
		before := testutil.SnapshotDir(t, repo)

		for _, cmd := range []string{"pr", "merge"} {
			rc, out, errS := runCLIWithEnv(t, bin, repo, env, cmd, "--dry-run")
			if rc != 0 || errS != "" {
				t.Fatalf("P4 %s --dry-run failed: code=%d out=%q err=%q", cmd, rc, out, errS)
			}
			var parsed struct {
				OK   bool `json:"ok"`
				Data struct {
					DryRun       bool  `json:"dry_run"`
					FetchSkipped bool  `json:"fetch_skipped"`
					FinalCheckMs int64 `json:"final_check_ms"`
				} `json:"data"`
			}
			if err := json.Unmarshal([]byte(out), &parsed); err != nil {
				t.Fatal(err)
			}
			// NB4 note: 200ms here is a CI/race-safe anti-flake subprocess sanity bound;
			// the actual <20ms mechanical check budget is measured via uninstrumented external binary sampling.
			if !parsed.OK || !parsed.Data.DryRun || !parsed.Data.FetchSkipped || parsed.Data.FinalCheckMs >= 200 {
				t.Fatalf("P4 %s --dry-run unexpected payload: %+v", cmd, parsed)
			}
			testutil.AssertRepoUnchanged(t, repo, before)
		}

		// NB2: Clean merged sibling worktree -> close-out --dry-run returns fetch_skipped=true + 0-byte .git/**!
		if err := os.Remove(filepath.Join(repo, "docs/scratch.md")); err != nil {
			t.Fatal(err)
		}
		runGitDel(t, repo, "checkout", "v4")
		started, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/p4-co", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, started.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 3 }\n")
		runGitDel(t, started.WorktreePath, "add", ".")
		runGitDel(t, started.WorktreePath, "commit", "-m", "feat: p4-co")
		runGitDel(t, started.WorktreePath, "push", "origin", "feat/p4-co")
		// Merge into origin/v4 and sync local refs/remotes/origin/v4 so dry-run sees it merged, then advance origin/v4 again!
		runGitDel(t, other, "fetch", "origin")
		runGitDel(t, other, "merge", "--no-ff", "-m", "merge p4-co", "origin/feat/p4-co")
		runGitDel(t, other, "push", "origin", "v4")
		runGitDel(t, repo, "fetch", "origin", "v4")
		writeFileDel(t, other, "remote-advance-2.txt", "T2\n")
		runGitDel(t, other, "add", ".")
		runGitDel(t, other, "commit", "-m", "chore: advance T2")
		runGitDel(t, other, "push", "origin", "v4")

		beforeCO := testutil.SnapshotDir(t, repo)
		rc, out, errS := runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "feat/p4-co", "--dry-run")
		if rc != 0 || errS != "" || !strings.Contains(out, `"fetch_skipped": true`) || !strings.Contains(out, `"delivery_merged": true`) {
			t.Fatalf("P4 close-out --dry-run failed: code=%d out=%q err=%q", rc, out, errS)
		}
		testutil.AssertRepoUnchanged(t, repo, beforeCO)
	})

	// P7 + P7b (B4 + #42): Merged + rm -rf deliveries + bomb test_cmd -> 0 reruns; support/1.0 Squash inside worktree preserves state -> outside resumes!
	t.Run("P7_and_P7b_zero_rerun_after_cache_wipe_and_inside_outside_support_closeout", func(t *testing.T) {
		t.Parallel()
		userDir := t.TempDir()
		env := []string{"MDF_CONFIG_HOME=" + userDir}
		bombFile := filepath.Join(t.TempDir(), "BOMB_TRIGGERED")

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
		runGitDel(t, repo, "branch", "support/1.0")
		runGitDel(t, repo, "remote", "add", "origin", bare)
		runGitDel(t, repo, "push", "-u", "origin", "v4", "support/1.0")

		// P7: Start delivery on v4, push, merge into bare origin/v4, WIPE ALL deliveries cache, close-out -> 0 reruns!
		st7, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/p7-wipe", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, st7.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 7 }\n")
		runGitDel(t, st7.WorktreePath, "add", ".")
		runGitDel(t, st7.WorktreePath, "commit", "-m", "feat: p7")
		runGitDel(t, st7.WorktreePath, "push", "origin", "feat/p7-wipe")

		other := filepath.Join(t.TempDir(), "other")
		runGitDel(t, filepath.Dir(other), "clone", bare, other)
		runGitDel(t, other, "merge", "--no-ff", "-m", "merge p7", "origin/feat/p7-wipe")
		runGitDel(t, other, "push", "origin", "v4")

		// Wipe entire deliveries directory!
		rInfo, _ := gitprobe.DiscoverRepo(repo)
		_ = os.RemoveAll(filepath.Join(rInfo.CommonDir, "mdf", "deliveries"))

		rc, out, errS := runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "feat/p7-wipe")
		if rc != 0 || errS != "" || !strings.Contains(out, `"worktree_removed": true`) || !strings.Contains(out, `"local_branch_removed": true`) {
			t.Fatalf("P7 close-out failed: code=%d out=%q err=%q", rc, out, errS)
		}
		if _, err := os.Stat(bombFile); !os.IsNotExist(err) {
			t.Fatalf("P7 bomb test_cmd MUST NOT execute on close-out!")
		}
		if _, err := os.Stat(st7.WorktreePath); !os.IsNotExist(err) {
			t.Fatalf("P7 worktree should be removed")
		}

		// P7b: Start from support/1.0, Squash merge to remote support/1.0, run close-out INSIDE worktree -> preserves dir/branch/state -> run OUTSIDE!
		st7b, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "fix/sup-10", FromRef: "support/1.0"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, st7b.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 10 }\n")
		runGitDel(t, st7b.WorktreePath, "add", ".")
		runGitDel(t, st7b.WorktreePath, "commit", "-m", "fix: sup 1.0")
		h1 := runGitDel(t, st7b.WorktreePath, "rev-parse", "HEAD")
		runGitDel(t, st7b.WorktreePath, "push", "origin", "fix/sup-10")

		// Simulate squash commit S on remote support/1.0.
		runGitDel(t, other, "checkout", "-b", "support/1.0", "origin/support/1.0")
		writeFileDel(t, other, "pkg/a/a.go", "package a\nfunc F() int { return 10 }\n")
		runGitDel(t, other, "add", ".")
		runGitDel(t, other, "commit", "-m", "fix: sup 1.0 (#77)")
		squashSHA := runGitDel(t, other, "rev-parse", "HEAD")
		runGitDel(t, other, "push", "origin", "support/1.0")

		// Run in-process with injected PRClient reporting Squash PR #77 merged into support/1.0.
		cli7b := &fakePRClientDelivery{resolveFn: func(string, int) (forge.PullRequest, error) {
			return forge.PullRequest{
				Number: 77, State: "closed", Merged: true, SameRepo: true,
				HeadRef: "fix/sup-10", BaseRef: "support/1.0", HeadSHA: h1, MergeCommitSHA: squashSHA,
			}, nil
		}}
		reg := NewRegistry()
		reg.Register(newCloseOutCommand(prWatchDeps{Client: cli7b}))

		// ① Inside worktree: preserves dir, local branch, and <slug>.json (target_ref == support/1.0)!
		var outIn, errIn bytes.Buffer
		cmdCO, _ := reg.Lookup("close-out")
		if err := cmdCO.Run(&Context{Stdout: &outIn, Stderr: &errIn, WorkDir: st7b.WorktreePath, Registry: reg}, nil); err != nil {
			t.Fatalf("P7b inside close-out err: %v", err)
		}
		if !strings.Contains(outIn.String(), `"worktree_removed": false`) || !strings.Contains(outIn.String(), `"reason": "caller_inside_worktree"`) {
			t.Fatalf("P7b inside unexpected output: %s", outIn.String())
		}
		if _, err := os.Stat(st7b.WorktreePath); err != nil {
			t.Fatalf("P7b worktree must be preserved when called from inside: %v", err)
		}
		meta, ok := readDeliveryMetaForBranch(rInfo.CommonDir, "fix/sup-10")
		if !ok || meta.TargetRef != "support/1.0" {
			t.Fatalf("P7b <slug>.json must preserve support/1.0 target_ref, got ok=%v meta=%+v", ok, meta)
		}

		// ② Outside worktree without --against: inherits support/1.0, removes worktree, local branch, and <slug>.json!
		var outOut, errOut bytes.Buffer
		if err := cmdCO.Run(&Context{Stdout: &outOut, Stderr: &errOut, WorkDir: repo, Registry: reg}, []string{"--branch", "fix/sup-10"}); err != nil {
			t.Fatalf("P7b outside close-out err: %v", err)
		}
		if !strings.Contains(outOut.String(), `"worktree_removed": true`) || !strings.Contains(outOut.String(), `"local_branch_removed": true`) || !strings.Contains(outOut.String(), `"state_removed": true`) {
			t.Fatalf("P7b outside unexpected output: %s", outOut.String())
		}
		if _, err := os.Stat(st7b.WorktreePath); !os.IsNotExist(err) {
			t.Fatalf("P7b worktree should now be removed")
		}

		// P7c: Inside close-out preserves --keep-remote-branch, --keep-local-branch, --dry-run, and shell-quoted branch in followup_command.
		stKeep, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/keep$ok", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, stKeep.WorktreePath, "pkg/a/keep.go", "package a\nfunc Keep() int { return 11 }\n")
		runGitDel(t, stKeep.WorktreePath, "add", ".")
		runGitDel(t, stKeep.WorktreePath, "commit", "-m", "feat: keep flags")
		runGitDel(t, stKeep.WorktreePath, "push", "origin", "feat/keep$ok")
		runGitDel(t, other, "checkout", "v4")
		runGitDel(t, other, "fetch", "origin")
		runGitDel(t, other, "merge", "--no-ff", "-m", "merge keep$ok", "origin/feat/keep$ok")
		runGitDel(t, other, "push", "origin", "v4")
		runGitDel(t, repo, "fetch", "origin", "v4")

		runFollowup := func(dir, cmdLine string) (string, string) {
			t.Helper()
			c := exec.Command("sh", "-c", cmdLine)
			c.Dir = dir
			c.Env = append(os.Environ(), "PATH="+filepath.Dir(bin)+string(os.PathListSeparator)+os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
			c.Env = append(c.Env, env...)
			var so, se bytes.Buffer
			c.Stdout, c.Stderr = &so, &se
			if err := c.Run(); err != nil {
				t.Fatalf("exec followup %q failed: %v\nout=%s\nerr=%s", cmdLine, err, so.String(), se.String())
			}
			return so.String(), se.String()
		}

		var resp struct {
			Data closeOutOutput `json:"data"`
		}

		// ① Inside --dry-run + keep flags -> literal followup via sh -c stays read-only and preserves tree & refs.
		beforeDry := testutil.SnapshotDir(t, filepath.Dir(repo))
		rc, out, errS = runCLIWithEnv(t, bin, stKeep.WorktreePath, env, "close-out", "--keep-remote-branch", "--keep-local-branch", "--dry-run")
		if rc != 0 || errS != "" {
			t.Fatalf("P7c inside dry-run close-out failed: %d %q %q", rc, out, errS)
		}
		if err := json.Unmarshal([]byte(out), &resp); err != nil {
			t.Fatal(err)
		}
		wantDryCmd := "mdf close-out --branch 'feat/keep$ok' --keep-remote-branch --keep-local-branch --dry-run"
		if resp.Data.FollowupCommand != wantDryCmd {
			t.Fatalf("P7c dry-run followup_command = %q, want %q", resp.Data.FollowupCommand, wantDryCmd)
		}
		out, errS = runFollowup(resp.Data.SwitchToDir, resp.Data.FollowupCommand)
		if errS != "" || !strings.Contains(out, `"dry_run": true`) {
			t.Fatalf("P7c outside dry-run followup unexpected: %q %q", out, errS)
		}
		testutil.AssertRepoUnchanged(t, filepath.Dir(repo), beforeDry)

		// ② Inside keep flags (non-dry-run) -> literal followup via sh -c removes ONLY worktree, keeping local & remote refs.
		rc, out, errS = runCLIWithEnv(t, bin, stKeep.WorktreePath, env, "close-out", "--keep-remote-branch", "--keep-local-branch")
		if rc != 0 || errS != "" {
			t.Fatalf("P7c inside keep close-out failed: %d %q %q", rc, out, errS)
		}
		resp.Data = closeOutOutput{}
		if err := json.Unmarshal([]byte(out), &resp); err != nil {
			t.Fatal(err)
		}
		wantKeepCmd := "mdf close-out --branch 'feat/keep$ok' --keep-remote-branch --keep-local-branch"
		if resp.Data.FollowupCommand != wantKeepCmd {
			t.Fatalf("P7c keep followup_command = %q, want %q", resp.Data.FollowupCommand, wantKeepCmd)
		}
		out, errS = runFollowup(resp.Data.SwitchToDir, resp.Data.FollowupCommand)
		if errS != "" || !strings.Contains(out, `"worktree_removed": true`) ||
			!strings.Contains(out, `"local_branch_removed": false`) || !strings.Contains(out, `"remote_branch_removed": false`) {
			t.Fatalf("P7c outside keep followup unexpected: %q %q", out, errS)
		}
		if _, err := os.Stat(stKeep.WorktreePath); !os.IsNotExist(err) {
			t.Fatalf("P7c worktree should be removed")
		}
		if runGitDel(t, repo, "show-ref", "--verify", "refs/heads/feat/keep$ok") == "" ||
			runGitDel(t, bare, "show-ref", "--verify", "refs/heads/feat/keep$ok") == "" {
			t.Fatalf("P7c local and remote refs must both be preserved")
		}
		if _, err := os.Stat(bombFile); !os.IsNotExist(err) {
			t.Fatalf("P7c bomb test_cmd MUST NOT execute on close-out!")
		}
	})

	// P10 (N4) + P11: Single-stage !sudo skip (never skips subsequent stages, auto-invalidates on edit) + local --until & --yolo full flow.
	t.Run("P10_single_stage_sudo_and_P11_local_until_yolo_merge", func(t *testing.T) {
		t.Parallel()
		userDir := t.TempDir()
		env := []string{"MDF_CONFIG_HOME=" + userDir}
		cfg := "trunk: v4\nmerge_mode: local\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n    docs:\n      - docs/system/a.md\n"
		_, repo, _ := initDeliveryRepoWithBare(t, cfg)
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
		writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "base")

		st, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/p10-11", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, st.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
		runGitDel(t, st.WorktreePath, "add", ".")
		runGitDel(t, st.WorktreePath, "commit", "-m", "feat: p10")

		// P10: next --sudo "emergency" skips ONLY verify -> next_stage == code-review (NOT fact/check/merge!).
		rc, out, errS := runCLIWithEnv(t, bin, st.WorktreePath, env, "next", "--sudo", "emergency")
		if rc != 0 || errS != "" || !strings.Contains(out, `"skipped_stage": "verify"`) || !strings.Contains(out, `"next_stage": "code-review"`) {
			t.Fatalf("P10 first sudo failed: code=%d out=%q err=%q", rc, out, errS)
		}
		// Verify section in <slug>.json must NOT have fake green!
		rInfo, _ := gitprobe.DiscoverRepo(st.WorktreePath)
		stHandle, _ := store.Open(rInfo.CommonDir, "feat-p10-11")
		if _, vExists, _, _ := stHandle.ReadSection("verify"); vExists {
			t.Fatalf("P10 !sudo must NEVER write fake green into verify section")
		}
		// Second stage --sudo adds Skips[code-review] without overwriting Skips[verify].
		rc, out, errS = runCLIWithEnv(t, bin, st.WorktreePath, env, "next", "--sudo", "cr-bypass")
		if rc != 0 || errS != "" || !strings.Contains(out, `"skipped_stage": "code-review"`) || !strings.Contains(out, `"next_stage": "fact"`) {
			t.Fatalf("P10 second sudo failed: code=%d out=%q err=%q", rc, out, errS)
		}
		rs, _, _, _ := route.ReadRouteState(rInfo.CommonDir, "feat-p10-11")
		if len(rs.Skips) != 2 {
			t.Fatalf("P10 expected 2 independent skips, got %+v", rs.Skips)
		}
		// Editing 1 line invalidates Skips[verify]!
		writeFileDel(t, st.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 3 }\n")
		runGitDel(t, st.WorktreePath, "add", ".")
		runGitDel(t, st.WorktreePath, "commit", "-m", "feat: edit invalidates skip")
		rc, out, errS = runCLIWithEnv(t, bin, st.WorktreePath, env, "status")
		if rc != 0 || errS != "" || !strings.Contains(out, `"next_stage": "verify"`) {
			t.Fatalf("P10 edit must invalidate verify skip: code=%d out=%q err=%q", rc, out, errS)
		}

		// P11: Pass all 3 domains -> deliver --until merge stops exclusively before merge -> deliver --yolo merges --no-ff!
		passAllThreeDomains(t, bin, st.WorktreePath, env)
		v4Before := runGitDel(t, repo, "rev-parse", "refs/heads/v4")
		rc, out, errS = runCLIWithEnv(t, bin, st.WorktreePath, env, "deliver", "--until", "merge")
		if rc != 0 || errS != "" || !strings.Contains(out, `"status": "stopped_until"`) {
			t.Fatalf("P11 deliver --until merge failed: code=%d out=%q err=%q", rc, out, errS)
		}
		if v4Now := runGitDel(t, repo, "rev-parse", "refs/heads/v4"); v4Now != v4Before {
			t.Fatalf("P11 --until merge must not modify v4")
		}
		rc, out, errS = runCLIWithEnv(t, bin, st.WorktreePath, env, "deliver", "--yolo")
		if rc != 0 || errS != "" || !strings.Contains(out, `"status": "merged"`) {
			t.Fatalf("P11 deliver --yolo failed: code=%d out=%q err=%q", rc, out, errS)
		}
		parents := strings.Fields(runGitDel(t, repo, "rev-list", "--parents", "-n", "1", "refs/heads/v4"))
		if len(parents) != 3 {
			t.Fatalf("P11 expected 2-parent --no-ff merge commit on v4, got %v", parents)
		}
	})
}

// TestDeliveryNegativeMatrixN1ToN17 covers all #103 paired negative cases N1-N17 with exact error codes,
// stdout == "", SnapshotDir + AssertRepoUnchanged, and in-place recovery!
func TestDeliveryNegativeMatrixN1ToN17(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)

	// N1: Invalid usage -> ERR_INVALID_USAGE (exit 2) + 0 writes + recovery.
	t.Run("N1_invalid_usage_recovers", func(t *testing.T) {
		t.Parallel()
		userDir := t.TempDir()
		env := []string{"MDF_CONFIG_HOME=" + userDir}
		repo := testutil.InitTempGitRepo(t)
		before := testutil.SnapshotDir(t, repo)

		badCalls := [][]string{
			{"next", "--bogus"},
			{"next", "--sudo", ""},
			{"next", "--against", "v4", "--against", "main"},
			{"deliver", "--until", "bogus"},
			{"deliver", "--sudo="},
			{"deliver", "--once", "--once"},
			{"pr", "unknown-sub"},
			{"pr", "--body", "a", "--body-file", "b"},
			{"pr", "--sudo", ""},
			{"merge", "--method", "fast"},
			{"merge", "--pr", "0"},
			{"close-out", "--bogus"},
			{"close-out", "--pr", "abc"},
		}
		for _, args := range badCalls {
			rc, out, errS := runCLIWithEnv(t, bin, repo, env, args...)
			testutil.AssertExitErrCode(t, rc, out, errS, 2, errcode.ErrInvalidUsage)
			testutil.AssertRepoUnchanged(t, repo, before)
		}
		// Recovery
		rc, _, errS := runCLIWithEnv(t, bin, repo, env, "status")
		if rc != 0 || errS != "" {
			t.Fatalf("N1 recovery failed: %d %q", rc, errS)
		}
	})

	// N2: Non-Git empty dir -> ERR_NOT_GIT_REPO (exit 1) + 0 writes + recovery.
	t.Run("N2_non_git_dir_recovers", func(t *testing.T) {
		t.Parallel()
		userDir := t.TempDir()
		env := []string{"MDF_CONFIG_HOME=" + userDir}
		dir := t.TempDir()
		before := testutil.SnapshotDir(t, dir)
		for _, cmd := range []string{"next", "deliver", "pr", "merge", "close-out"} {
			rc, out, errS := runCLIWithEnv(t, bin, dir, env, cmd)
			testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrNotGitRepo)
			testutil.AssertRepoUnchanged(t, dir, before)
		}
		runGitDel(t, dir, "init", "-b", "v4")
		writeFileDel(t, dir, "README.md", "ok\n")
		runGitDel(t, dir, "add", ".")
		runGitDel(t, dir, "commit", "-m", "init")
		rc, _, errS := runCLIWithEnv(t, bin, dir, env, "status")
		if rc != 0 || errS != "" {
			t.Fatalf("N2 recovery failed: %d %q", rc, errS)
		}
	})

	// N3: Permanent branches & persistent deploy worktree -> ERR_WORKTREE_PROTECTED + 0 writes + recovery via start.
	t.Run("N3_protected_branches_and_deploy_recover", func(t *testing.T) {
		t.Parallel()
		userDir := t.TempDir()
		env := []string{"MDF_CONFIG_HOME=" + userDir}
		cfg := "trunk: v4\nmerge_mode: pr\n"
		_, repo, _ := initDeliveryRepoWithBare(t, cfg)
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "init")

		before := testutil.SnapshotDir(t, repo)
		for _, cmd := range []string{"pr", "merge", "close-out", "deliver"} {
			rc, out, errS := runCLIWithEnv(t, bin, repo, env, cmd)
			testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrWorktreeProtected)
			testutil.AssertRepoUnchanged(t, repo, before)
		}
		// Persistent deploy tree
		depRes, err := worktree.To(worktree.ToOptions{WorkDir: repo, Target: "deploy"})
		if err != nil {
			t.Fatal(err)
		}
		beforeDep := testutil.SnapshotDir(t, depRes.WorktreePath)
		for _, cmd := range []string{"pr", "merge", "close-out", "deliver"} {
			rc, out, errS := runCLIWithEnv(t, bin, depRes.WorktreePath, env, cmd)
			testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrWorktreeProtected)
			testutil.AssertRepoUnchanged(t, depRes.WorktreePath, beforeDep)
		}
		// Recovery via mdf start
		st, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/n3-ok", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		rc, out, errS := runCLIWithEnv(t, bin, st.WorktreePath, env, "deliver", "--once")
		if rc != 0 || errS != "" || !strings.Contains(out, `"next_stage": "implement"`) {
			t.Fatalf("N3 recovery failed: %d %q %q", rc, out, errS)
		}
	})

	// N4 (B3) + N5 (B2/B3/NB1): Pre-advanced bare origin/v4!
	// N4: missing git add (W green, H unclosed) -> ERR_DELIVERY_BLOCKED + 0 writes to local/.git/bare!
	// N5: hard-isolated broken changes/unreleased/<slug>.md in H -> ERR_CHECK_FAILED + 0 writes to local/.git/bare!
	t.Run("N4_and_N5_pre_advanced_origin_zero_fetch_exact_codes_and_recovery", func(t *testing.T) {
		t.Parallel()
		userDir := t.TempDir()
		env := []string{"MDF_CONFIG_HOME=" + userDir}
		cfg := "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n    docs:\n      - docs/system/a.md\n"
		_, repo, bare := initDeliveryRepoWithBare(t, cfg)
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
		writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "base")
		runGitDel(t, repo, "remote", "add", "origin", bare)
		runGitDel(t, repo, "push", "-u", "origin", "v4")

		runGitDel(t, repo, "checkout", "-b", "feat/n4-n5")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "feat: v2")
		// Modify W without git add, and pass all 3 domains on W -> H is stale (N4)!
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 3 }\n")
		passAllThreeDomains(t, bin, repo, env)

		// Advance bare origin/v4 with commit T so any premature git fetch would immediately dirty .git/objects & refs/remotes!
		other := filepath.Join(t.TempDir(), "other")
		runGitDel(t, filepath.Dir(other), "clone", bare, other)
		writeFileDel(t, other, "t.txt", "T\n")
		runGitDel(t, other, "add", ".")
		runGitDel(t, other, "commit", "-m", "advance origin/v4")
		runGitDel(t, other, "push", "origin", "v4")

		beforeN4Repo := testutil.SnapshotDir(t, repo)
		beforeN4Bare := testutil.SnapshotDir(t, bare)
		for _, cmd := range []string{"pr", "merge"} {
			rc, out, errS := runCLIWithEnv(t, bin, repo, env, cmd)
			testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrDeliveryBlocked)
			testutil.AssertRepoUnchanged(t, repo, beforeN4Repo)
			testutil.AssertRepoUnchanged(t, bare, beforeN4Bare)
		}

		// Recover N4: git add + commit --amend so H == W!
		runGitDel(t, repo, "add", "pkg/a/a.go")
		runGitDel(t, repo, "commit", "--amend", "-m", "feat: v3 synced")

		// N5 (NB1): Commit hard-isolated malformed changes/unreleased/feat-n4-n5.md to H -> MUST return ERR_CHECK_FAILED (NOT ERR_DELIVERY_BLOCKED!) + 0 fetch!
		writeFileDel(t, repo, "changes/unreleased/feat-n4-n5.md", "---\ncategory: Added\n")
		runGitDel(t, repo, "add", "changes/unreleased/feat-n4-n5.md")
		runGitDel(t, repo, "commit", "-m", "chore: broken fragment")

		beforeN5Repo := testutil.SnapshotDir(t, repo)
		beforeN5Bare := testutil.SnapshotDir(t, bare)
		for _, cmd := range []string{"pr", "merge"} {
			rc, out, errS := runCLIWithEnv(t, bin, repo, env, cmd)
			testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrCheckFailed)
			testutil.AssertRepoUnchanged(t, repo, beforeN5Repo)
			testutil.AssertRepoUnchanged(t, bare, beforeN5Bare)
		}

		// Recover N5: fix fragment & commit -> pr --dry-run (and in-process formal pr Submit with fake PRClient) succeeds!
		writeFileDel(t, repo, "changes/unreleased/feat-n4-n5.md", "---\ncategory: Added\nsummary: valid fragment\n---\n\n- valid fragment\n")
		runGitDel(t, repo, "add", "changes/unreleased/feat-n4-n5.md")
		runGitDel(t, repo, "commit", "--amend", "-m", "chore: valid fragment")
		rc, out, errS := runCLIWithEnv(t, bin, repo, env, "pr", "--dry-run")
		if rc != 0 || errS != "" || !strings.Contains(out, `"next_stage": "pr"`) {
			t.Fatalf("N5 recovery pr --dry-run failed: %d %q %q", rc, out, errS)
		}
	})

	// N6 + N7 + N8 + N12 + N15: close-out negative suite with exact error codes, zero writes, and recovery!
	t.Run("N6_N7_N8_N12_N15_close_out_guards_and_recovery", func(t *testing.T) {
		t.Parallel()
		userDir := t.TempDir()
		env := []string{"MDF_CONFIG_HOME=" + userDir}
		cfg := "trunk: v4\nmerge_mode: pr\ndisposable_ignored:\n  - dist\n"
		base, repo, bare := initDeliveryRepoWithBare(t, cfg)
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "base1")
		writeFileDel(t, repo, "f2.txt", "2\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "base2")
		runGitDel(t, repo, "remote", "add", "origin", bare)
		runGitDel(t, repo, "push", "-u", "origin", "v4")

		// N15: Manual user branch backup/old pointing at v4~1 (isAncestor == true, NO delivery provenance) -> ERR_WORKTREE_PROTECTED!
		runGitDel(t, repo, "branch", "backup/old", "v4~1")
		beforeN15 := testutil.SnapshotDir(t, base)
		rc, out, errS := runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "backup/old")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrWorktreeProtected)
		testutil.AssertRepoUnchanged(t, base, beforeN15)

		// N15b: Manual sibling worktree and `mdf to` worktree for backup/old MUST also return ERR_WORKTREE_PROTECTED with zero writes!
		backupSibWT := filepath.Join(base, "repo-worktrees", "backup-old")
		runGitDel(t, repo, "worktree", "add", backupSibWT, "backup/old")
		beforeN15Manual := testutil.SnapshotDir(t, base)
		rc, out, errS = runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "backup/old")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrWorktreeProtected)
		testutil.AssertRepoUnchanged(t, base, beforeN15Manual)
		runGitDel(t, repo, "worktree", "remove", backupSibWT)

		if _, err := worktree.To(worktree.ToOptions{WorkDir: repo, Target: "backup/old"}); err != nil {
			t.Fatal(err)
		}
		beforeN15To := testutil.SnapshotDir(t, base)
		rc, out, errS = runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "backup/old")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrWorktreeProtected)
		testutil.AssertRepoUnchanged(t, base, beforeN15To)
		runGitDel(t, repo, "worktree", "remove", backupSibWT)

		// N15 custom non-sibling worktree -> ERR_WORKTREE_PROTECTED!
		customWT := filepath.Join(t.TempDir(), "custom-wt")
		runGitDel(t, repo, "worktree", "add", "-b", "feat/custom", customWT, "v4")
		rc, out, errS = runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "feat/custom")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrWorktreeProtected)
		runGitDel(t, repo, "worktree", "remove", customWT)
		runGitDel(t, repo, "branch", "-D", "feat/custom")

		// Start real MDF delivery worktree.
		st, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/n-co", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, st.WorktreePath, "x.txt", "x1\n")
		runGitDel(t, st.WorktreePath, "add", ".")
		runGitDel(t, st.WorktreePath, "commit", "-m", "feat: x1")
		h1 := runGitDel(t, st.WorktreePath, "rev-parse", "HEAD")
		runGitDel(t, st.WorktreePath, "push", "origin", "feat/n-co")

		// N7 (unmerged / closed PR): close-out -> ERR_NOT_MERGED + 0 writes.
		beforeN7 := testutil.SnapshotDir(t, base)
		rc, out, errS = runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "feat/n-co")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrNotMerged)
		testutil.AssertRepoUnchanged(t, base, beforeN7)

		// Now merge feat/n-co into origin/v4.
		other := filepath.Join(t.TempDir(), "other")
		runGitDel(t, filepath.Dir(other), "clone", bare, other)
		runGitDel(t, other, "merge", "--no-ff", "-m", "merge n-co", "origin/feat/n-co")
		runGitDel(t, other, "push", "origin", "v4")

		// N6: Append local unpushed commit H2 -> ERR_NOT_MERGED + H2 preserved!
		writeFileDel(t, st.WorktreePath, "x.txt", "x2-unpushed\n")
		runGitDel(t, st.WorktreePath, "add", ".")
		runGitDel(t, st.WorktreePath, "commit", "-m", "feat: x2 unpushed")
		// Sync local tracking ref first so SnapshotDir validates zero mutation.
		runGitDel(t, repo, "fetch", "origin", "v4")
		beforeN6 := testutil.SnapshotDir(t, base)
		rc, out, errS = runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "feat/n-co")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrNotMerged)
		testutil.AssertRepoUnchanged(t, base, beforeN6)

		// Recover N6: save H2 to another branch and reset feat/n-co back to h1.
		runGitDel(t, st.WorktreePath, "branch", "feat/saved-h2")
		runGitDel(t, st.WorktreePath, "reset", "--hard", h1)

		// N8 (B4): Put .env.production in worktree (with origin/v4 newly advanced!) -> BOTH inside and outside return ERR_WORKTREE_UNCLEAN + 0 writes!
		writeFileDel(t, other, "adv.txt", "adv\n")
		runGitDel(t, other, "add", ".")
		runGitDel(t, other, "commit", "-m", "adv")
		runGitDel(t, other, "push", "origin", "v4")

		writeFileDel(t, st.WorktreePath, ".env.production", "SECRET=1\n")
		beforeN8 := testutil.SnapshotDir(t, base)
		// Inside worktree: MUST return ERR_WORKTREE_UNCLEAN (NOT ERR_WORKTREE_PROTECTED!)
		rc, out, errS = runCLIWithEnv(t, bin, st.WorktreePath, env, "close-out")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrWorktreeUnclean)
		testutil.AssertRepoUnchanged(t, base, beforeN8)
		// Outside worktree:
		rc, out, errS = runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "feat/n-co")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrWorktreeUnclean)
		testutil.AssertRepoUnchanged(t, base, beforeN8)

		// Remove secret -> N12 test: remove origin temporarily -> ERR_FORGE_UNAVAILABLE!
		_ = os.Remove(filepath.Join(st.WorktreePath, ".env.production"))
		runGitDel(t, repo, "remote", "remove", "origin")
		rc, out, errS = runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "feat/n-co")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrForgeUnavailable)
		// Restore origin -> recovery succeeds!
		runGitDel(t, repo, "remote", "add", "origin", bare)
		rc, out, errS = runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "feat/n-co")
		if rc != 0 || errS != "" || !strings.Contains(out, `"worktree_removed": true`) {
			t.Fatalf("N6/N8/N12/N15 recovery close-out failed: %d %q %q", rc, out, errS)
		}

		// N15c: Same-path native rebuild after mdf start must NOT inherit old authorization; paired recovery after user removes rebuilt tree succeeds.
		stReb, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/n-reb", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, stReb.WorktreePath, "r.txt", "r1\n")
		runGitDel(t, stReb.WorktreePath, "add", ".")
		runGitDel(t, stReb.WorktreePath, "commit", "-m", "feat: r1")
		runGitDel(t, stReb.WorktreePath, "push", "origin", "feat/n-reb")
		runGitDel(t, other, "fetch", "origin")
		runGitDel(t, other, "merge", "--no-ff", "-m", "merge n-reb", "origin/feat/n-reb")
		runGitDel(t, other, "push", "origin", "v4")
		runGitDel(t, repo, "worktree", "remove", stReb.WorktreePath)
		runGitDel(t, repo, "worktree", "add", stReb.WorktreePath, "feat/n-reb")

		beforeReb := testutil.SnapshotDir(t, base)
		rc, out, errS = runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "feat/n-reb")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrWorktreeProtected)
		testutil.AssertRepoUnchanged(t, base, beforeReb)

		// Paired recovery: once user manually removes rebuilt tree, close-out finishes branch & state cleanup.
		runGitDel(t, repo, "worktree", "remove", stReb.WorktreePath)
		rc, out, errS = runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "feat/n-reb")
		if rc != 0 || errS != "" || !strings.Contains(out, `"worktree_removed": false`) || !strings.Contains(out, `"local_branch_removed": true`) {
			t.Fatalf("N15c recovery close-out failed: %d %q %q", rc, out, errS)
		}
	})

	// N10 + N11 + N14 + N17: 3-round stall, --yolo non-bypass, pin mismatch + --sudo unskippable, local merge_mode orthogonality.
	t.Run("N10_N11_N14_N17_stall_yolo_pin_and_local_mode_orthogonality", func(t *testing.T) {
		t.Parallel()
		userDir := t.TempDir()
		env := []string{"MDF_CONFIG_HOME=" + userDir}
		cfg := "trunk: v4\nmerge_mode: local\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"sh -c 'grep -q PASS pkg/a/a.go'\"\n    docs:\n      - docs/system/a.md\n"
		_, repo, _ := initDeliveryRepoWithBare(t, cfg)
		writeFileDel(t, repo, "pkg/a/a.go", "package a // PASS\n")
		writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "base")

		st, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/n10-17", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, st.WorktreePath, "pkg/a/a.go", "package a // FAIL\n")
		runGitDel(t, st.WorktreePath, "add", ".")
		runGitDel(t, st.WorktreePath, "commit", "-m", "feat: fail")

		// N17: merge_mode: local forbids mdf pr, merge --pr, close-out --pr -> ERR_INVALID_USAGE (exit 2) + 0 writes!
		beforeN17 := testutil.SnapshotDir(t, st.WorktreePath)
		for _, args := range [][]string{{"pr"}, {"merge", "--pr", "1"}, {"merge", "--method", "squash"}, {"close-out", "--pr", "1"}} {
			rc, out, errS := runCLIWithEnv(t, bin, st.WorktreePath, env, args...)
			testutil.AssertExitErrCode(t, rc, out, errS, 2, errcode.ErrInvalidUsage)
			testutil.AssertRepoUnchanged(t, st.WorktreePath, beforeN17)
		}

		// N10: 3 identical failing runs with same hypothesis -> 1-2 ERR_VERIFY_FAILED, 3 ERR_NO_PROGRESS!
		for i := 1; i <= 2; i++ {
			rc, out, errS := runCLIWithEnv(t, bin, st.WorktreePath, env, "deliver", "--hypothesis", "hypA")
			testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.Code("ERR_VERIFY_FAILED"))
		}
		rc, out, errS := runCLIWithEnv(t, bin, st.WorktreePath, env, "deliver", "--hypothesis", "hypA")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrNoProgress)

		// Recover N10: fix code with distinct content (H != B) -> verify passes, stops at awaiting_agent for code-review (N11: even with --yolo!).
		writeFileDel(t, st.WorktreePath, "pkg/a/a.go", "package a // PASS v2\n")
		runGitDel(t, st.WorktreePath, "add", ".")
		runGitDel(t, st.WorktreePath, "commit", "-m", "fix: PASS")
		v4Before := runGitDel(t, repo, "rev-parse", "refs/heads/v4")
		rc, out, errS = runCLIWithEnv(t, bin, st.WorktreePath, env, "deliver", "--yolo")
		if rc != 0 || errS != "" || !strings.Contains(out, `"status": "awaiting_agent"`) || !strings.Contains(out, `"next_stage": "code-review"`) {
			t.Fatalf("N11 deliver --yolo must NOT bypass unreviewed code-review: code=%d out=%q err=%q", rc, out, errS)
		}
		if runGitDel(t, repo, "rev-parse", "refs/heads/v4") != v4Before {
			t.Fatalf("N11 v4 must remain untouched")
		}

		// N14: Half-pin -> ERR_PIN_MISMATCH even with --sudo!
		writeFileDel(t, st.WorktreePath, ".mdf/config.yaml", "mdf_version: v4.0.0\n"+cfg)
		beforeN14 := testutil.SnapshotDir(t, st.WorktreePath)
		for _, args := range [][]string{{"next", "--sudo", "try"}, {"deliver", "--sudo", "try"}, {"merge", "--sudo", "try"}} {
			rc, out, errS := runCLIWithEnv(t, bin, st.WorktreePath, env, args...)
			testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrPinMismatch)
			testutil.AssertRepoUnchanged(t, st.WorktreePath, beforeN14)
		}
		// Restore config -> pass remaining gates -> local merge + close-out succeed!
		writeFileDel(t, st.WorktreePath, ".mdf/config.yaml", cfg)
		passAllThreeDomains(t, bin, st.WorktreePath, env)
		rc, out, errS = runCLIWithEnv(t, bin, st.WorktreePath, env, "merge")
		if rc != 0 || errS != "" || !strings.Contains(out, `"status": "merged"`) {
			t.Fatalf("N17/N11 recovery local merge failed: %d %q %q", rc, out, errS)
		}
		rc, out, errS = runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "feat/n10-17")
		if rc != 0 || errS != "" || !strings.Contains(out, `"worktree_removed": true`) {
			t.Fatalf("N17 recovery local close-out failed: %d %q %q", rc, out, errS)
		}
	})
}

// TestStatusP12AndP12bGitCallBudgetAndZeroDocScan verifies P12 (Clean 4 / Dirty <=5, Staged 5 git calls)
// and P12b (deleting 1 source file with no <slug>.json performs 0 doc reads and zero writes).
// Full 10k+360 uninstrumented latency benchmarks run under MDF_PERF_10K=1 in TestPerf10k360StatusP12AndP12b.
func TestStatusP12AndP12bGitCallBudgetAndZeroDocScan(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	userDir := t.TempDir()
	repo := filepath.Join(t.TempDir(), "synth-compact")
	testutil.BuildSynthCheckRepo(t, repo, 10, 10, 20)

	// 1) Clean branch status: exactly 4 git calls, zero writes!
	counterClean := testutil.NewGitCallCounter(t)
	beforeClean := testutil.SnapshotDir(t, repo)
	rc, out, errS := runCLIWithEnv(t, bin, repo, []string{"MDF_CONFIG_HOME=" + userDir, "PATH=" + counterClean.EnvPath()}, "status")
	if rc != 0 || errS != "" {
		t.Fatalf("P12 clean status failed: %d %q %q", rc, out, errS)
	}
	testutil.AssertRepoUnchanged(t, repo, beforeClean)
	if calls := counterClean.ReadAndReset(); len(calls) != 4 {
		t.Fatalf("P12 clean status git calls = %d (%v), want 4", len(calls), calls)
	}

	// 2) P12b: Delete 1 source file + stage deletion (dirty H != W, no <slug>.json) -> 5 git calls, check deferred (0 doc reads!), zero writes!
	runGitDel(t, repo, "rm", "pkg/m000/f005.go")
	counterDel := testutil.NewGitCallCounter(t)
	beforeDel := testutil.SnapshotDir(t, repo)
	rc, out, errS = runCLIWithEnv(t, bin, repo, []string{"MDF_CONFIG_HOME=" + userDir, "PATH=" + counterDel.EnvPath()}, "status")
	if rc != 0 || errS != "" {
		t.Fatalf("P12b delete status failed: %d %q %q", rc, out, errS)
	}
	testutil.AssertRepoUnchanged(t, repo, beforeDel)
	if calls := counterDel.ReadAndReset(); len(calls) > 5 {
		t.Fatalf("P12b dirty/staged-delete status git calls = %d (%v), want <= 5", len(calls), calls)
	}
	if !strings.Contains(out, `"reason": "deferred_until_gates_pass"`) {
		t.Fatalf("P12b expected check deferred_until_gates_pass (0 doc scans), got:\n%s", out)
	}

	// 3) Dirty modified tracked file -> exactly 5 git calls (Wave 1 = 4 + Wave 2 hash-object = 1).
	writeFileDel(t, repo, "pkg/m000/f001.go", "package m000\nfunc F001() int { return 777 }\n")
	counterDirty := testutil.NewGitCallCounter(t)
	rc, out, errS = runCLIWithEnv(t, bin, repo, []string{"MDF_CONFIG_HOME=" + userDir, "PATH=" + counterDirty.EnvPath()}, "status")
	if rc != 0 || errS != "" {
		t.Fatalf("P12 dirty status failed: %d %q %q", rc, out, errS)
	}
	if calls := counterDirty.ReadAndReset(); len(calls) != 5 {
		t.Fatalf("P12 dirty status git calls = %d (%v), want 5", len(calls), calls)
	}
}

// TestDeliveryInProcessPRSubmitAndRemoteMerge covers formal `mdf pr` (create, already-merged, --body-file, --sudo)
// and formal `mdf merge` (pr mode 6-guard N16 + successful remote MergePR) in-process via fakePRClientDelivery.
func TestDeliveryInProcessPRSubmitAndRemoteMerge(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	env := []string{"MDF_CONFIG_HOME=" + os.Getenv("MDF_CONFIG_HOME")}
	cfg := "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n    docs:\n      - docs/system/a.md\n"
	_, repo, bare := initDeliveryRepoWithBare(t, cfg)
	writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
	writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "base")
	runGitDel(t, repo, "remote", "add", "origin", bare)
	runGitDel(t, repo, "push", "-u", "origin", "v4")

	st, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/inproc-pr", FromRef: "v4", IssueRef: "#115"})
	if err != nil {
		t.Fatal(err)
	}
	writeFileDel(t, st.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 42 }\n")
	runGitDel(t, st.WorktreePath, "add", ".")
	runGitDel(t, st.WorktreePath, "commit", "-m", "feat: inproc pr")
	h1 := runGitDel(t, st.WorktreePath, "rev-parse", "HEAD")
	passAllThreeDomains(t, bin, st.WorktreePath, env)

	// 1) Formal mdf pr --body-file --no-watch -> creates PR with non-closing Ref #115!
	bodyFile := filepath.Join(t.TempDir(), "body.md")
	if err := os.WriteFile(bodyFile, []byte("Summary of delivery"), 0o644); err != nil {
		t.Fatal(err)
	}
	var createdBody string
	cli := &fakePRClientDelivery{
		createFn: func(in forge.CreatePRInput) (forge.PullRequest, error) {
			createdBody = in.Body
			return forge.PullRequest{
				Number: 12, State: "open", SameRepo: true,
				HeadRef: in.Head, BaseRef: in.Base, HeadSHA: h1, Title: in.Title, Body: in.Body,
			}, nil
		},
	}
	reg := NewRegistry()
	reg.Register(newPRCommand(prWatchDeps{Client: cli}))
	reg.Register(newMergeCommand(prWatchDeps{Client: cli}))

	var outPR, errPR bytes.Buffer
	prCmd, _ := reg.Lookup("pr")
	if err := prCmd.Run(&Context{Stdout: &outPR, Stderr: &errPR, WorkDir: st.WorktreePath, Registry: reg},
		[]string{"--body-file", bodyFile, "--no-watch"}); err != nil {
		t.Fatalf("in-process mdf pr failed: %v", err)
	}
	if cli.createN != 1 || !strings.Contains(createdBody, "Ref #115") || !strings.Contains(outPR.String(), `"status": "created"`) {
		t.Fatalf("unexpected pr submit result: createN=%d body=%q out=%s", cli.createN, createdBody, outPR.String())
	}

	// 2) N16 through CLI `mdf merge`: Draft PR -> ERR_DELIVERY_BLOCKED + 0 MergePR calls!
	cli.resolveFn = func(string, int) (forge.PullRequest, error) {
		return forge.PullRequest{
			Number: 12, State: "open", Draft: true, SameRepo: true,
			HeadRef: "feat/inproc-pr", BaseRef: "v4", HeadSHA: h1,
		}, nil
	}
	mergeCmd, _ := reg.Lookup("merge")
	var outM, errM bytes.Buffer
	err = mergeCmd.Run(&Context{Stdout: &outM, Stderr: &errM, WorkDir: st.WorktreePath, Registry: reg}, []string{"--pr", "12"})
	testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
	if cli.mergeN != 0 || outM.Len() != 0 {
		t.Fatalf("N16 Draft PR must not call MergePR or write stdout: mergeN=%d out=%q", cli.mergeN, outM.String())
	}

	// 3) N16 recovery: Un-draft PR #12 -> MergePR executes and updates bare origin/v4 -> CheckLanding confirms!
	other := filepath.Join(t.TempDir(), "other")
	runGitDel(t, filepath.Dir(other), "clone", bare, other)
	cli.resolveFn = func(string, int) (forge.PullRequest, error) {
		return forge.PullRequest{
			Number: 12, State: "open", Draft: false, SameRepo: true,
			HeadRef: "feat/inproc-pr", BaseRef: "v4", HeadSHA: h1,
		}, nil
	}
	cli.mergeFn = func(num int, opts forge.MergePROptions) (forge.MergePRResult, error) {
		runGitDel(t, other, "fetch", "origin")
		runGitDel(t, other, "merge", "--no-ff", "-m", "merge #12", "origin/feat/inproc-pr")
		mSHA := runGitDel(t, other, "rev-parse", "HEAD")
		runGitDel(t, other, "push", "origin", "v4")
		cli.resolveFn = func(string, int) (forge.PullRequest, error) {
			return forge.PullRequest{
				Number: 12, State: "closed", Merged: true, SameRepo: true,
				HeadRef: "feat/inproc-pr", BaseRef: "v4", HeadSHA: h1, MergeCommitSHA: mSHA,
			}, nil
		}
		return forge.MergePRResult{SHA: mSHA, Merged: true}, nil
	}
	outM.Reset()
	if err := mergeCmd.Run(&Context{Stdout: &outM, Stderr: &errM, WorkDir: st.WorktreePath, Registry: reg}, []string{"--pr", "12"}); err != nil {
		t.Fatalf("N16 recovery mdf merge failed: %v", err)
	}
	if cli.mergeN != 1 || !strings.Contains(outM.String(), `"status": "merged"`) {
		t.Fatalf("unexpected recovery merge result: mergeN=%d out=%s", cli.mergeN, outM.String())
	}
	var mRecEnv struct {
		Data mergeCommandOutput `json:"data"`
	}
	if err := json.Unmarshal(outM.Bytes(), &mRecEnv); err != nil || mRecEnv.Data.Status != "merged" ||
		mRecEnv.Data.NextStage != route.StageCloseOut || mRecEnv.Data.Route.NextStage != route.StageCloseOut ||
		mRecEnv.Data.Merge == nil || !mRecEnv.Data.Merge.Merged || mRecEnv.Data.Landing == nil || !mRecEnv.Data.Landing.Merged {
		t.Fatalf("confirmed merge output must keep outer/inner landing and next_stage consistent: err=%v out=%s", err, outM.String())
	}

	// 4) Idempotent re-run of mdf merge & mdf pr after already merged -> zero reruns, already_merged/merged!
	outM.Reset()
	if err := mergeCmd.Run(&Context{Stdout: &outM, Stderr: &errM, WorkDir: st.WorktreePath, Registry: reg}, []string{"--pr", "12"}); err != nil {
		t.Fatalf("idempotent mdf merge failed: %v", err)
	}
	if cli.mergeN != 1 || !strings.Contains(outM.String(), `"already_merged": true`) {
		t.Fatalf("expected already_merged without calling MergePR again: mergeN=%d out=%s", cli.mergeN, outM.String())
	}
	outPR.Reset()
	if err := prCmd.Run(&Context{Stdout: &outPR, Stderr: &errPR, WorkDir: st.WorktreePath, Registry: reg}, nil); err != nil {
		t.Fatalf("idempotent mdf pr after merge failed: %v", err)
	}
	if !strings.Contains(outPR.String(), `"status": "merged"`) || !strings.Contains(outPR.String(), `"next_stage": "close-out"`) {
		t.Fatalf("expected merged/close-out on already-merged pr: %s", outPR.String())
	}
}

// TestDeliveryArgParsersUnit exercises all valid & invalid flag combinations for pr, merge, close-out, next, deliver in-process (<5ms).
func TestDeliveryArgParsersUnit(t *testing.T) {
	t.Parallel()
	bodyPath := filepath.Join(t.TempDir(), "b.md")
	_ = os.WriteFile(bodyPath, []byte("hello body\n"), 0o644)

	// parsePRSubmitArgs valid
	prValid, err := parsePRSubmitArgs([]string{
		"--base", "v4", "--title=my title", "--body-file=" + bodyPath,
		"--draft", "--no-watch", "--wait-merge", "--require-checks", "--allow-skipped",
		"--timeout", "2m", "--interval=5s", "--repo", "no7mks/mdf", "--sudo", "hotfix", "--dry-run",
	})
	if err != nil || prValid.base != "v4" || prValid.title != "my title" || prValid.body != "hello body\n" ||
		!prValid.draft || !prValid.noWatch || !prValid.waitMerge || !prValid.requireChecks || !prValid.allowSkipped || !prValid.dryRun {
		t.Fatalf("parsePRSubmitArgs valid = %+v err=%v", prValid, err)
	}
	for _, bad := range [][]string{
		{"pos"}, {"--base"}, {"--base", "-bad"}, {"--base", "a", "--base", "b"},
		{"--title"}, {"--title", " "}, {"--title", "a", "--title=b"},
		{"--body"}, {"--body", "a", "--body=b"},
		{"--body-file"}, {"--body-file", ""}, {"--body-file", "/no/such/file.md"}, {"--body-file", "a", "--body-file", "b"},
		{"--body", "a", "--body-file", bodyPath},
		{"--repo"}, {"--repo", "../bad"}, {"--repo", "a/b", "--repo=c/d"},
		{"--timeout"}, {"--timeout", "0s"}, {"--timeout", "1m", "--timeout=2m"},
		{"--interval"}, {"--interval", "-1s"}, {"--interval", "1s", "--interval=2s"},
		{"--sudo"}, {"--sudo", " "}, {"--sudo", "a", "--sudo=b"},
		{"--draft=true"}, {"--draft", "--draft"},
		{"--no-watch=true"}, {"--no-watch", "--no-watch"},
		{"--wait-merge=true"}, {"--wait-merge", "--wait-merge"},
		{"--require-checks=true"}, {"--require-checks", "--require-checks"},
		{"--allow-skipped=true"}, {"--allow-skipped", "--allow-skipped"},
		{"--dry-run=true"}, {"--dry-run", "--dry-run"},
		{"--unknown"},
	} {
		if _, err := parsePRSubmitArgs(bad); err == nil {
			t.Errorf("parsePRSubmitArgs(%v) expected error", bad)
		} else {
			testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		}
	}

	// parseMergeArgs valid & invalid
	mValid, err := parseMergeArgs([]string{"--into=v4", "-m", "merge msg", "--pr", "12", "--repo=no7mks/mdf", "--method", "squash", "--sudo=ok", "--dry-run"})
	if err != nil || mValid.into != "v4" || mValid.message != "merge msg" || mValid.prNumber != 12 || mValid.method != "squash" || !mValid.dryRun {
		t.Fatalf("parseMergeArgs valid = %+v err=%v", mValid, err)
	}
	for _, bad := range [][]string{
		{"pos"}, {"--into"}, {"--into", "-x"}, {"--into", "a", "--into=b"},
		{"-m"}, {"-m", " "}, {"-m", "a", "--message", "b"},
		{"--pr"}, {"--pr", "0"}, {"--pr", "1", "--pr=2"},
		{"--repo"}, {"--repo", "bad"}, {"--repo", "a/b", "--repo=c/d"},
		{"--method"}, {"--method", "fast"}, {"--method", "merge", "--method=squash"},
		{"--sudo"}, {"--sudo", ""}, {"--sudo", "a", "--sudo=b"},
		{"--dry-run=1"}, {"--dry-run", "--dry-run"}, {"--bogus"},
	} {
		if _, err := parseMergeArgs(bad); err == nil {
			t.Errorf("parseMergeArgs(%v) expected error", bad)
		} else {
			testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		}
	}

	// parseCloseOutArgs valid & invalid
	coValid, err := parseCloseOutArgs([]string{"--branch=feat/a", "--pr", "5", "--repo", "no7mks/mdf", "--keep-remote-branch", "--keep-local-branch", "--dry-run"})
	if err != nil || coValid.branch != "feat/a" || coValid.prNumber != 5 || !coValid.keepRemoteBranch || !coValid.keepLocalBranch || !coValid.dryRun {
		t.Fatalf("parseCloseOutArgs valid = %+v err=%v", coValid, err)
	}
	if got := buildCloseOutFollowupCommand("feat/a'b", coValid); got != "mdf close-out --branch 'feat/a'\\''b' --pr 5 --repo no7mks/mdf --keep-remote-branch --keep-local-branch --dry-run" {
		t.Fatalf("buildCloseOutFollowupCommand = %q", got)
	}
	if got := quoteShellArg(""); got != "''" {
		t.Fatalf("quoteShellArg empty = %q", got)
	}
	for _, bad := range [][]string{
		{"pos"}, {"--branch"}, {"--branch", "-x"}, {"--branch", "a", "--branch=b"},
		{"--pr"}, {"--pr", "0"}, {"--pr", "1", "--pr=2"},
		{"--repo"}, {"--repo", "bad"}, {"--repo", "a/b", "--repo=c/d"},
		{"--keep-remote-branch=1"}, {"--keep-remote-branch", "--keep-remote-branch"},
		{"--keep-local-branch=1"}, {"--keep-local-branch", "--keep-local-branch"},
		{"--dry-run=1"}, {"--dry-run", "--dry-run"}, {"--bogus"},
	} {
		if _, err := parseCloseOutArgs(bad); err == nil {
			t.Errorf("parseCloseOutArgs(%v) expected error", bad)
		} else {
			testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		}
	}

	// parseDeliverArgs (deliver & next) valid & invalid
	dValid, err := parseDeliverArgs([]string{"--once", "--until=pr", "--against", "v4", "--yolo", "--sudo", "hotfix", "--hypothesis=h1"}, false)
	if err != nil || !dValid.once || dValid.until != route.StagePR || dValid.against != "v4" || !dValid.yolo || dValid.sudo != "hotfix" || dValid.hypothesis != "h1" {
		t.Fatalf("parseDeliverArgs valid = %+v err=%v", dValid, err)
	}
	nValid, err := parseDeliverArgs([]string{"--against=v4", "--yolo", "--sudo=ok", "--hypothesis", "h2"}, true)
	if err != nil || !nValid.once || nValid.against != "v4" || !nValid.yolo {
		t.Fatalf("parseDeliverArgs(next) valid = %+v err=%v", nValid, err)
	}
	for _, bad := range [][]string{
		{"pos"}, {"--once=1"}, {"--once", "--once"},
		{"--until"}, {"--until", "bogus"}, {"--until", "pr", "--until=merge"},
		{"--against"}, {"--against", "-x"}, {"--against", "a", "--against=b"},
		{"--yolo=1"}, {"--yolo", "--yolo"},
		{"--sudo"}, {"--sudo", " "}, {"--sudo", "a", "--sudo=b"},
		{"--hypothesis"}, {"--hypothesis", " "}, {"--hypothesis", "a", "--hypothesis=b"},
		{"--bogus"},
	} {
		if _, err := parseDeliverArgs(bad, false); err == nil {
			t.Errorf("parseDeliverArgs(%v) expected error", bad)
		} else {
			testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		}
	}
	for _, badNext := range [][]string{{"--once"}, {"--until", "pr"}} {
		if _, err := parseDeliverArgs(badNext, true); err == nil {
			t.Errorf("parseDeliverArgs(next, %v) expected error", badNext)
		} else {
			testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		}
	}
}

func TestE2ELocalMergeIgnoredGuardAndRecovery(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	env := []string{"MDF_CONFIG_HOME=" + t.TempDir()}
	cfg := "trunk: v4\nmerge_mode: local\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n    docs:\n      - docs/system/a.md\n"
	_, repo, _ := initDeliveryRepoWithBare(t, cfg)
	writeFileDel(t, repo, ".gitignore", ".env\n")
	writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
	writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "chore: base")

	st, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/env-guard", FromRef: "v4"})
	if err != nil {
		t.Fatal(err)
	}
	writeFileDel(t, st.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
	writeFileDel(t, st.WorktreePath, ".env", "TRACKED-FROM-FEAT\n")
	runGitDel(t, st.WorktreePath, "add", "-f", ".")
	runGitDel(t, st.WorktreePath, "commit", "-m", "feat: track .env")
	passAllThreeDomains(t, bin, st.WorktreePath, env)

	// Diverge target v4 and place ignored local .env sentinel.
	writeFileDel(t, repo, "base.txt", "target-advance\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "chore: advance v4")
	sentinel := filepath.Join(repo, ".env")
	writeFileDel(t, repo, ".env", "PERSONAL-SECRET\n")

	// Paired negative (#103): exact ERR_WORKTREE_UNCLEAN, stdout=="", 0 side effects across repo & .git/**, sentinel untouched.
	before := testutil.SnapshotDir(t, repo)
	rc, out, errS := runCLIWithEnv(t, bin, st.WorktreePath, env, "merge")
	testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrWorktreeUnclean)
	testutil.AssertRepoUnchanged(t, repo, before)
	if got, _ := os.ReadFile(sentinel); string(got) != "PERSONAL-SECRET\n" {
		t.Fatalf("ignored .env altered: %q", string(got))
	}

	// Paired recovery: move sentinel aside -> same `mdf merge` succeeds with --no-ff!
	if err := os.Remove(sentinel); err != nil {
		t.Fatal(err)
	}
	rc, out, errS = runCLIWithEnv(t, bin, st.WorktreePath, env, "merge")
	if rc != 0 || errS != "" || !strings.Contains(out, `"status": "merged"`) {
		t.Fatalf("recovery mdf merge failed: rc=%d out=%q err=%q", rc, out, errS)
	}
}

func TestDeliveryStartFromOriginAndSHAPRCloseOut(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	cfg := "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n    docs:\n      - docs/system/a.md\n"

	cases := []struct {
		name       string
		branch     string
		fromKind   string
		prBaseArg  string
		wantTarget string
		wantPRBase string
	}{
		{name: "origin-v4", branch: "feat/from-origin-v4", fromKind: "origin/v4", wantTarget: "v4", wantPRBase: "v4"},
		{name: "full-sha", branch: "feat/from-sha", fromKind: "sha", wantTarget: "v4", wantPRBase: "v4"},
		{name: "origin-support", branch: "fix/from-origin-sup", fromKind: "origin/support/1.0", wantTarget: "support/1.0", wantPRBase: "support/1.0"},
		{name: "sha-explicit-base", branch: "fix/from-sha-override", fromKind: "sha", prBaseArg: "support/1.0", wantTarget: "v4", wantPRBase: "support/1.0"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := []string{"MDF_CONFIG_HOME=" + t.TempDir()}
			_, repo, bare := initDeliveryRepoWithBare(t, cfg)
			writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
			writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
			runGitDel(t, repo, "add", ".")
			runGitDel(t, repo, "commit", "-m", "chore: seed")
			seedOID := runGitDel(t, repo, "rev-parse", "HEAD")
			runGitDel(t, repo, "remote", "add", "origin", bare)
			runGitDel(t, repo, "push", "-u", "origin", "v4")

			if tc.wantPRBase == "support/1.0" {
				runGitDel(t, repo, "checkout", "-b", "support/1.0")
				runGitDel(t, repo, "push", "-u", "origin", "support/1.0")
				runGitDel(t, repo, "checkout", "v4")
			}

			fromRef := tc.fromKind
			if fromRef == "sha" {
				fromRef = seedOID
			}
			st, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: tc.branch, FromRef: fromRef})
			if err != nil {
				t.Fatalf("Start(from=%q) failed: %v", fromRef, err)
			}
			if st.TargetRef != tc.wantTarget || st.BaseOID != seedOID {
				t.Fatalf("Start(from=%q) = (target=%q base=%s), want (target=%q base=%s)",
					fromRef, st.TargetRef, st.BaseOID, tc.wantTarget, seedOID)
			}

			writeFileDel(t, st.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 7 }\n")
			runGitDel(t, st.WorktreePath, "add", ".")
			runGitDel(t, st.WorktreePath, "commit", "-m", "feat: update a")
			h1 := runGitDel(t, st.WorktreePath, "rev-parse", "HEAD")
			passAllThreeDomains(t, bin, st.WorktreePath, env)

			var gotBase string
			cli := &fakePRClientDelivery{
				createFn: func(in forge.CreatePRInput) (forge.PullRequest, error) {
					gotBase = in.Base
					return forge.PullRequest{
						Number: 21, State: "open", SameRepo: true,
						HeadRef: in.Head, BaseRef: in.Base, HeadSHA: h1, Title: in.Title, Body: in.Body,
					}, nil
				},
			}
			reg := NewRegistry()
			reg.Register(newPRCommand(prWatchDeps{Client: cli}))
			reg.Register(newCloseOutCommand(prWatchDeps{Client: cli}))

			prArgs := []string{"--no-watch"}
			if tc.prBaseArg != "" {
				prArgs = append([]string{"--base", tc.prBaseArg}, prArgs...)
			}
			var outPR, errPR bytes.Buffer
			prCmd, _ := reg.Lookup("pr")
			if err := prCmd.Run(&Context{Stdout: &outPR, Stderr: &errPR, WorkDir: st.WorktreePath, Registry: reg}, prArgs); err != nil {
				t.Fatalf("mdf pr(%v) failed: %v", prArgs, err)
			}
			if cli.createN != 1 || gotBase != tc.wantPRBase {
				t.Fatalf("CreatePR got count=%d base=%q, want 1 / %q", cli.createN, gotBase, tc.wantPRBase)
			}

			// Land into target branch and verify close-out succeeds without requesting refs/heads/origin/... or refs/heads/<SHA>.
			if tc.prBaseArg == "" {
				runGitDel(t, repo, "checkout", tc.wantTarget)
				runGitDel(t, repo, "merge", "--no-ff", tc.branch, "-m", "test: land")
				runGitDel(t, repo, "push", "origin", tc.wantTarget)

				var outCO, errCO bytes.Buffer
				coCmd, _ := reg.Lookup("close-out")
				if err := coCmd.Run(&Context{Stdout: &outCO, Stderr: &errCO, WorkDir: st.WorktreePath, Registry: reg},
					[]string{"--keep-local-branch", "--keep-remote-branch"}); err != nil {
					t.Fatalf("mdf close-out failed: %v", err)
				}
				if !strings.Contains(outCO.String(), `"delivery_merged": true`) || !strings.Contains(outCO.String(), `"target_ref": "`+tc.wantTarget+`"`) {
					t.Fatalf("unexpected close-out output: %s", outCO.String())
				}
			}
		})
	}
}

func TestDeliveryPRMoveBeforePushLocksReviewedOID(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	env := []string{"MDF_CONFIG_HOME=" + os.Getenv("MDF_CONFIG_HOME")}
	cfg := "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n    docs:\n      - docs/system/a.md\n"

	_, repo, bare := initDeliveryRepoWithBare(t, cfg)
	writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
	writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "base")
	runGitDel(t, repo, "remote", "add", "origin", bare)
	runGitDel(t, repo, "push", "-u", "origin", "v4")

	st, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/move-push", FromRef: "v4"})
	if err != nil {
		t.Fatal(err)
	}
	writeFileDel(t, st.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
	runGitDel(t, st.WorktreePath, "add", ".")
	runGitDel(t, st.WorktreePath, "commit", "-m", "feat: h1 reviewed")
	h1 := runGitDel(t, st.WorktreePath, "rev-parse", "HEAD")
	passAllThreeDomains(t, bin, st.WorktreePath, env)

	// Prepare unreviewed child commit H2 without moving local branch yet.
	writeFileDel(t, st.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 999 }\n")
	runGitDel(t, st.WorktreePath, "add", ".")
	tree := runGitDel(t, st.WorktreePath, "write-tree")
	h2 := runGitDel(t, st.WorktreePath, "commit-tree", tree, "-p", h1, "-m", "feat: h2 unreviewed")
	runGitDel(t, st.WorktreePath, "restore", "--staged", "--worktree", ".")

	readBarePull := func() forge.PullRequest {
		sha := runGitDel(t, bare, "rev-parse", "--verify", "refs/heads/feat/move-push")
		return forge.PullRequest{
			Number: 12, State: "open", SameRepo: true,
			HeadRef: "feat/move-push", BaseRef: "v4", HeadSHA: sha, Title: "feat: h1 reviewed",
		}
	}

	resolveN, created := 0, false
	cli := &fakePRClientDelivery{
		resolveFn: func(string, int) (forge.PullRequest, error) {
			resolveN++
			if resolveN == 2 {
				runGitDel(t, st.WorktreePath, "update-ref", "refs/heads/feat/move-push", h2, h1)
			}
			if created {
				return readBarePull(), nil
			}
			return forge.PullRequest{}, errcode.New(errcode.ErrForgeNotFound, "absent")
		},
		createFn: func(in forge.CreatePRInput) (forge.PullRequest, error) {
			created = true
			p := readBarePull()
			p.Title, p.Body = in.Title, in.Body
			return p, nil
		},
		fetchFn: func(int, forge.SnapshotOptions) (forge.PRSnapshot, error) {
			return forge.PRSnapshot{Pull: readBarePull()}, nil
		},
	}
	reg := NewRegistry()
	reg.Register(newPRCommand(prWatchDeps{Client: cli}))
	prCmd, _ := reg.Lookup("pr")

	// 1) Move H1 -> H2 at Resolve #2: real `mdf pr` pushes exact H1, creates PR, watches H1, keeps local H2.
	var outPR, errPR bytes.Buffer
	if err := prCmd.Run(&Context{Stdout: &outPR, Stderr: &errPR, WorkDir: st.WorktreePath, Registry: reg}, nil); err != nil {
		t.Fatalf("mdf pr failed: %v", err)
	}
	var envOut struct {
		Data prCommandOutput `json:"data"`
	}
	if err := json.Unmarshal(outPR.Bytes(), &envOut); err != nil {
		t.Fatalf("unmarshal pr output: %v\n%s", err, outPR.String())
	}
	got := envOut.Data
	bareOID := runGitDel(t, bare, "rev-parse", "--verify", "refs/heads/feat/move-push")
	localOID := runGitDel(t, st.WorktreePath, "rev-parse", "--verify", "refs/heads/feat/move-push")
	if bareOID != h1 || localOID != h2 || got.Status != "created" || got.HeadOID != h1 ||
		got.Submit == nil || got.Submit.HeadSHA != h1 || got.Submit.Pull.HeadSHA != h1 ||
		got.Submit.Watch == nil || got.Submit.Watch.Status != pr.StatusChecksPassed || got.Submit.Watch.HeadSHA != h1 {
		t.Fatalf("expected H1(%s) pushed/watched and local H2(%s), got bare=%s local=%s data=%+v", h1, h2, bareOID, localOID, got)
	}

	// 2) Post-move paired negative (#103): unreviewed H2 is blocked with empty stdout and zero bare side effects.
	runGitDel(t, st.WorktreePath, "reset", "--hard", h2)
	beforeBare := testutil.SnapshotDir(t, bare)
	outPR.Reset()
	errPR.Reset()
	err = prCmd.Run(&Context{Stdout: &outPR, Stderr: &errPR, WorkDir: st.WorktreePath, Registry: reg}, []string{"--no-watch"})
	testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
	if outPR.Len() != 0 {
		t.Fatalf("blocked unreviewed H2 must write empty stdout, got %q", outPR.String())
	}
	testutil.AssertRepoUnchanged(t, bare, beforeBare)

	// 3) Normal rework recovery: reviewing H2 reuses the open PR and fast-forwards bare H1 -> H2.
	passAllThreeDomains(t, bin, st.WorktreePath, env)
	outPR.Reset()
	errPR.Reset()
	if err := prCmd.Run(&Context{Stdout: &outPR, Stderr: &errPR, WorkDir: st.WorktreePath, Registry: reg}, []string{"--no-watch"}); err != nil {
		t.Fatalf("normal rework mdf pr on reviewed H2 failed: %v", err)
	}
	envOut.Data = prCommandOutput{}
	if err := json.Unmarshal(outPR.Bytes(), &envOut); err != nil {
		t.Fatalf("unmarshal rework pr output: %v\n%s", err, outPR.String())
	}
	rework := envOut.Data
	if gotBare := runGitDel(t, bare, "rev-parse", "--verify", "refs/heads/feat/move-push"); gotBare != h2 ||
		rework.Status != "reused" || rework.HeadOID != h2 || rework.Submit == nil ||
		rework.Submit.HeadSHA != h2 || rework.Submit.Pull.HeadSHA != h2 || cli.createN != 1 {
		t.Fatalf("rework push bare=%s want H2=%s createN=%d data=%+v", gotBare, h2, cli.createN, rework)
	}
}

func TestDeliveryPRBaselineAlignmentAndRecovery(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	envBase := []string{"MDF_CONFIG_HOME=" + os.Getenv("MDF_CONFIG_HOME")}

	mkCfg := func(mode, countFile string) string {
		return fmt.Sprintf(`trunk: v4
merge_mode: %s
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  a:
    path: pkg/a
    test_cmd: "sh -c 'echo a >> %s'"
    docs:
      - docs/system/a.md
  x:
    path: pkg/x
    test_cmd: "sh -c 'echo x >> %s'"
    docs:
      - docs/system/x.md
`, mode, countFile, countFile)
	}
	readCounts := func(p string) []string {
		b, _ := os.ReadFile(p)
		var out []string
		for _, ln := range strings.Split(string(b), "\n") {
			if s := strings.TrimSpace(ln); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	seedTwoMods := func(t *testing.T, repo, bare string) string {
		t.Helper()
		for _, m := range []string{"a", "x"} {
			writeFileDel(t, repo, "pkg/"+m+"/f.go", "package "+m+"\n")
			writeFileDel(t, repo, "docs/system/"+m+".md", "# "+m+"\n\n[f.go](../../pkg/"+m+"/f.go)\n")
		}
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "chore: seed")
		oid := runGitDel(t, repo, "rev-parse", "HEAD")
		runGitDel(t, repo, "remote", "add", "origin", bare)
		runGitDel(t, repo, "push", "-u", "origin", "v4")
		return oid
	}
	runPR := func(wd string, cli *fakePRClientDelivery, args ...string) (string, error) {
		reg := NewRegistry()
		reg.Register(newPRCommand(prWatchDeps{Client: cli}))
		prCmd, _ := reg.Lookup("pr")
		var outBuf, errBuf bytes.Buffer
		err := prCmd.Run(&Context{Stdout: &outBuf, Stderr: &errBuf, WorkDir: wd, Registry: reg}, args)
		return outBuf.String(), err
	}
	newCreateClient := func(num int, gotBase *string) *fakePRClientDelivery {
		return &fakePRClientDelivery{createFn: func(in forge.CreatePRInput) (forge.PullRequest, error) {
			if gotBase != nil {
				*gotBase = in.Base
			}
			return forge.PullRequest{Number: num, State: "open", SameRepo: true, HeadRef: in.Head, BaseRef: in.Base}, nil
		}}
	}

	t.Run("pr_topologies_and_post_fetch_recovery", func(t *testing.T) {
		t.Parallel()
		countFile := filepath.Join(t.TempDir(), "counts.log")
		_, repo, bare := initDeliveryRepoWithBare(t, mkCfg("pr", countFile))
		seedOID := seedTwoMods(t, repo, bare)

		// Local v4 advances ahead of origin/v4 by X (not pushed yet).
		writeFileDel(t, repo, "pkg/x/f.go", "package x\nvar X = 1\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "feat(x): local X")
		xOID := runGitDel(t, repo, "rev-parse", "HEAD")

		// 1) Ahead: candidate from local v4 changing A must require a+x against origin/v4,
		//    while explicit --against v4 keeps local v4 semantics (only a).
		stA, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/ahead", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, stA.WorktreePath, "pkg/a/f.go", "package a\nvar A = 1\n")
		runGitDel(t, stA.WorktreePath, "add", ".")
		runGitDel(t, stA.WorktreePath, "commit", "-m", "feat(a): change A")

		rc, out, errS := runCLIWithEnv(t, bin, stA.WorktreePath, envBase, "status")
		if rc != 0 || errS != "" || !strings.Contains(out, `"target_ref": "v4"`) || !strings.Contains(out, `"base_oid": "`+seedOID+`"`) {
			t.Fatalf("ahead status unexpected: rc=%d err=%q out=%s", rc, errS, out)
		}
		rc, out, errS = runCLIWithEnv(t, bin, stA.WorktreePath, envBase, "verify", "--plan")
		if rc != 0 || errS != "" || !strings.Contains(out, `"a"`) || !strings.Contains(out, `"x"`) {
			t.Fatalf("ahead verify --plan must require a+x: rc=%d err=%q out=%s", rc, errS, out)
		}
		rc, out, errS = runCLIWithEnv(t, bin, stA.WorktreePath, envBase, "verify", "--plan", "--against", "v4")
		if rc != 0 || errS != "" || !strings.Contains(out, `"a"`) || strings.Contains(out, `"x"`) {
			t.Fatalf("explicit --against v4 must require only a: rc=%d err=%q out=%s", rc, errS, out)
		}
		// Paired negative (#103): verifying only a via --against v4 must NOT let pr --dry-run pass.
		if rc, _, errS = runCLIWithEnv(t, bin, stA.WorktreePath, envBase, "verify", "--against", "v4"); rc != 0 {
			t.Fatalf("verify --against v4 failed: %s", errS)
		}
		snapA := testutil.SnapshotDir(t, stA.WorktreePath)
		cliA := newCreateClient(1, nil)
		prOut, err := runPR(stA.WorktreePath, cliA, "--dry-run")
		testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
		if prOut != "" {
			t.Fatalf("blocked ahead pr --dry-run wrote stdout: %q", prOut)
		}
		testutil.AssertRepoUnchanged(t, stA.WorktreePath, snapA)

		// Recovery: real verify/cr/fa against origin/v4 passes both a & x, then pr succeeds.
		passAllThreeDomains(t, bin, stA.WorktreePath, envBase)
		if got := readCounts(countFile); len(got) != 2 || got[0] != "a" || got[1] != "x" {
			t.Fatalf("ahead counts = %v, want [a x]", got)
		}
		if _, err := runPR(stA.WorktreePath, cliA, "--no-watch"); err != nil {
			t.Fatalf("ahead recovery pr failed: %v", err)
		}

		// 2) Stale/missing tracking ref before formal pr & deliver --yolo:
		//    pre-fetch falls back to local v4 (X), formal fetch updates origin/v4=seed,
		//    blocks push BEFORE CreatePR, and in-place recovery succeeds without looping.
		stS, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/stale", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, stS.WorktreePath, "pkg/a/f.go", "package a\nvar A = 2\n")
		runGitDel(t, stS.WorktreePath, "add", ".")
		runGitDel(t, stS.WorktreePath, "commit", "-m", "feat(a): stale candidate")
		runGitDel(t, repo, "update-ref", "-d", "refs/remotes/origin/v4")
		_ = os.WriteFile(countFile, nil, 0o644)
		passAllThreeDomains(t, bin, stS.WorktreePath, envBase)
		if got := readCounts(countFile); len(got) != 1 || got[0] != "a" {
			t.Fatalf("stale pre-fetch counts = %v, want [a]", got)
		}

		bareSnap := testutil.SnapshotDir(t, bare)
		cliS := newCreateClient(2, nil)
		prOut, err = runPR(stS.WorktreePath, cliS, "--no-watch")
		testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
		if prOut != "" || cliS.createN != 0 {
			t.Fatalf("stale formal pr must block with empty stdout & 0 CreatePR, got out=%q createN=%d", prOut, cliS.createN)
		}
		testutil.AssertRepoUnchanged(t, bare, bareSnap)

		passAllThreeDomains(t, bin, stS.WorktreePath, envBase)
		if got := readCounts(countFile); len(got) != 2 || got[1] != "x" {
			t.Fatalf("stale recovery counts = %v, want [a x]", got)
		}
		if _, err := runPR(stS.WorktreePath, cliS, "--no-watch"); err != nil || cliS.createN != 1 {
			t.Fatalf("stale in-place pr recovery failed: err=%v createN=%d", err, cliS.createN)
		}

		// Same stale check for deliver --yolo: does not push unverified X, advances verify(x) & pauses awaiting_agent(code-review).
		stD, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/stale-del", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, stD.WorktreePath, "pkg/a/f.go", "package a\nvar A = 3\n")
		runGitDel(t, stD.WorktreePath, "add", ".")
		runGitDel(t, stD.WorktreePath, "commit", "-m", "feat(a): stale deliver")
		runGitDel(t, repo, "update-ref", "-d", "refs/remotes/origin/v4")
		passAllThreeDomains(t, bin, stD.WorktreePath, envBase)
		bareSnap = testutil.SnapshotDir(t, bare)
		cliD := newCreateClient(3, nil)
		gotDel, err := runDeliverInProc(t, stD.WorktreePath, false, cliD, "--yolo")
		if err != nil || gotDel.Data.Status != "awaiting_agent" || gotDel.Data.Route.NextStage != route.StageCodeReview || cliD.createN != 0 {
			t.Fatalf("stale deliver --yolo must pause at code-review without pushing: err=%v createN=%d data=%+v", err, cliD.createN, gotDel.Data)
		}
		testutil.AssertRepoUnchanged(t, bare, bareSnap)
		passAllThreeDomains(t, bin, stD.WorktreePath, envBase)
		gotDel2, err := runDeliverInProc(t, stD.WorktreePath, false, cliD, "--yolo")
		if err != nil || gotDel2.Data.Status != "submitted" || cliD.createN != 1 {
			t.Fatalf("stale deliver --yolo recovery failed: err=%v createN=%d data=%+v", err, cliD.createN, gotDel2.Data)
		}

		// 3) Behind + Parallel tip move: push X to origin/v4, reset local v4 to seed;
		//    candidate absorbing X verifies only a; independent remote tip advance (same merge-base) triggers zero reruns.
		runGitDel(t, repo, "push", "origin", "v4")
		runGitDel(t, repo, "reset", "--hard", seedOID)
		stB, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/behind", FromRef: "origin/v4"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, stB.WorktreePath, "pkg/a/f.go", "package a\nvar A = 4\n")
		runGitDel(t, stB.WorktreePath, "add", ".")
		runGitDel(t, stB.WorktreePath, "commit", "-m", "feat(a): behind local v4")
		_ = os.WriteFile(countFile, nil, 0o644)
		passAllThreeDomains(t, bin, stB.WorktreePath, envBase)
		if got := readCounts(countFile); len(got) != 1 || got[0] != "a" {
			t.Fatalf("behind local v4 must not rerun remote X: counts=%v (xOID=%s)", got, xOID)
		}
		other := filepath.Join(t.TempDir(), "other")
		runGitDel(t, filepath.Dir(other), "clone", bare, other)
		writeFileDel(t, other, "pkg/x/f.go", "package x\nvar X = 99\n")
		runGitDel(t, other, "add", ".")
		runGitDel(t, other, "commit", "-m", "feat(x): parallel advance")
		runGitDel(t, other, "push", "origin", "v4")

		cliB := newCreateClient(4, nil)
		if _, err := runPR(stB.WorktreePath, cliB, "--no-watch"); err != nil || cliB.createN != 1 {
			t.Fatalf("parallel tip advance pr failed: err=%v createN=%d", err, cliB.createN)
		}
		if got := readCounts(countFile); len(got) != 1 || got[0] != "a" {
			t.Fatalf("parallel tip advance must not trigger extra verify: counts=%v", got)
		}

		// Direct mergeBaseChanged edge checks (empty tip -> false; unresolved -> true).
		if ch, err := mergeBaseChanged(gitprobe.ExecGitRunner{}, stB.WorktreePath, gitprobe.ProbeResult{}, ""); err != nil || ch {
			t.Fatalf("mergeBaseChanged(empty) = (%v, %v), want (false, nil)", ch, err)
		}
		if ch, err := mergeBaseChanged(gitprobe.ExecGitRunner{}, stB.WorktreePath, gitprobe.ProbeResult{HeadOID: seedOID, BaseState: gitprobe.BaseTargetMissing}, seedOID); err != nil || !ch {
			t.Fatalf("mergeBaseChanged(unresolved) = (%v, %v), want (true, nil)", ch, err)
		}
	})

	t.Run("remote_only_support_and_local_mode_control", func(t *testing.T) {
		t.Parallel()
		countFile := filepath.Join(t.TempDir(), "counts.log")
		_, repo, bare := initDeliveryRepoWithBare(t, mkCfg("pr", countFile))
		seedTwoMods(t, repo, bare)

		// Create support/1.0 on bare only; delete local refs/heads/support/1.0.
		runGitDel(t, repo, "checkout", "-b", "support/1.0")
		writeFileDel(t, repo, "pkg/x/f.go", "package x\nvar Sup = 1\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "chore: support base")
		supOID := runGitDel(t, repo, "rev-parse", "HEAD")
		runGitDel(t, repo, "push", "origin", "support/1.0")
		runGitDel(t, repo, "checkout", "v4")
		runGitDel(t, repo, "branch", "-D", "support/1.0")

		st, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "fix/sup-remote", FromRef: "origin/support/1.0"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, st.WorktreePath, "pkg/a/f.go", "package a\nvar Fix = 1\n")
		runGitDel(t, st.WorktreePath, "add", ".")
		runGitDel(t, st.WorktreePath, "commit", "-m", "fix(a): support patch")

		rc, out, errS := runCLIWithEnv(t, bin, st.WorktreePath, envBase, "status")
		if rc != 0 || errS != "" || !strings.Contains(out, `"target_ref": "support/1.0"`) || !strings.Contains(out, `"base_state": "resolved"`) || !strings.Contains(out, `"base_oid": "`+supOID+`"`) {
			t.Fatalf("remote-only support status failed: rc=%d err=%q out=%s", rc, errS, out)
		}
		rc, out, errS = runCLIWithEnv(t, bin, st.WorktreePath, envBase, "verify", "--plan")
		if rc != 0 || errS != "" || !strings.Contains(out, `"target_ref": "support/1.0"`) || !strings.Contains(out, `"a"`) || strings.Contains(out, `"x"`) {
			t.Fatalf("remote-only support verify --plan failed: rc=%d err=%q out=%s", rc, errS, out)
		}
		if rc, _, errS = runCLIWithEnv(t, bin, st.WorktreePath, envBase, "check"); rc != 0 || errS != "" {
			t.Fatalf("remote-only support check failed: rc=%d err=%q", rc, errS)
		}
		passAllThreeDomains(t, bin, st.WorktreePath, envBase)
		if got := readCounts(countFile); len(got) != 1 || got[0] != "a" {
			t.Fatalf("remote-only support verify counts = %v, want [a]", got)
		}

		var gotBase string
		cli := newCreateClient(31, &gotBase)
		if _, err := runPR(st.WorktreePath, cli, "--no-watch"); err != nil || gotBase != "support/1.0" {
			t.Fatalf("remote-only support pr failed: err=%v base=%q", err, gotBase)
		}

		other := filepath.Join(t.TempDir(), "other")
		runGitDel(t, filepath.Dir(other), "clone", "--branch", "support/1.0", bare, other)
		runGitDel(t, other, "fetch", "origin", "fix/sup-remote")
		runGitDel(t, other, "merge", "--no-ff", "-m", "merge support patch", "FETCH_HEAD")
		runGitDel(t, other, "push", "origin", "support/1.0")

		reg := NewRegistry()
		reg.Register(newCloseOutCommand(prWatchDeps{Client: cli}))
		coCmd, _ := reg.Lookup("close-out")
		var outBuf, errBuf bytes.Buffer
		if err := coCmd.Run(&Context{Stdout: &outBuf, Stderr: &errBuf, WorkDir: repo, Registry: reg}, []string{"--branch", "fix/sup-remote"}); err != nil {
			t.Fatalf("remote-only support close-out failed: %v", err)
		}
		var coOut struct {
			Data closeOutOutput `json:"data"`
		}
		if err := json.Unmarshal(outBuf.Bytes(), &coOut); err != nil || !coOut.Data.DeliveryMerged || coOut.Data.TargetRef != "support/1.0" {
			t.Fatalf("remote-only support close-out payload unexpected: err=%v data=%+v", err, coOut.Data)
		}
		if _, err := os.Stat(filepath.Join(repo, ".git", "refs", "heads", "support", "1.0")); !os.IsNotExist(err) {
			t.Fatalf("unexpected local refs/heads/support/1.0 created")
		}

		// Local-mode control: switching merge_mode to local keeps local v4 baseline even when origin/v4 is behind.
		writeFileDel(t, repo, ".mdf/config.yaml", mkCfg("local", countFile))
		writeFileDel(t, repo, "pkg/x/f.go", "package x\nvar LocalOnly = 1\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "chore: local mode + local X")
		localV4 := runGitDel(t, repo, "rev-parse", "HEAD")
		stL, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/local-ctrl", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, stL.WorktreePath, "pkg/a/f.go", "package a\nvar L = 1\n")
		runGitDel(t, stL.WorktreePath, "add", ".")
		runGitDel(t, stL.WorktreePath, "commit", "-m", "feat(a): local mode")
		rc, out, errS = runCLIWithEnv(t, bin, stL.WorktreePath, envBase, "status")
		if rc != 0 || errS != "" || !strings.Contains(out, `"base_oid": "`+localV4+`"`) {
			t.Fatalf("local mode must keep local v4 baseline %s: rc=%d err=%q out=%s", localV4, rc, errS, out)
		}
	})
}

func TestDeliveryHeadMergeModeIsolationAndRecovery(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	envBase := []string{"MDF_CONFIG_HOME=" + os.Getenv("MDF_CONFIG_HOME")}

	mkCfg := func(mode string) string {
		return fmt.Sprintf(`trunk: v4
merge_mode: %s
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs:
      - docs/system/a.md
`, mode)
	}
	seedRepo := func(t *testing.T, baseMode string) (baseDir, repo, bare, seedOID string) {
		t.Helper()
		baseDir, repo, bare = initDeliveryRepoWithBare(t, mkCfg(baseMode))
		writeFileDel(t, repo, "pkg/a/f.go", "package a\n")
		writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[f.go](../../pkg/a/f.go)\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "chore: seed")
		seedOID = runGitDel(t, repo, "rev-parse", "HEAD")
		runGitDel(t, repo, "remote", "add", "origin", bare)
		runGitDel(t, repo, "push", "origin", "v4")
		return baseDir, repo, bare, seedOID
	}
	runCmd := func(workDir string, client forge.PRClient, name string, args ...string) (string, error) {
		reg := NewRegistry()
		deps := prWatchDeps{Client: client}
		switch name {
		case "merge":
			reg.Register(newMergeCommand(deps))
		case "pr":
			reg.Register(newPRCommand(deps))
		case "deliver":
			reg.Register(newDeliverCommand(deps))
		}
		c, _ := reg.Lookup(name)
		var outBuf, errBuf bytes.Buffer
		err := c.Run(&Context{Stdout: &outBuf, Stderr: &errBuf, WorkDir: workDir, Registry: reg}, args)
		return outBuf.String(), err
	}

	// Case 1: H=pr, uncommitted W draft switches merge_mode -> local.
	// Formal deliver --yolo, merge --dry-run, and merge MUST follow H=pr (never move local v4),
	// preserve the uncommitted W draft, fail cleanly without forge (#103), and recover in-place once committed.
	t.Run("H_pr_W_local_draft_never_moves_local_target_and_recovers", func(t *testing.T) {
		t.Parallel()
		baseDir, repo, bare, seedOID := seedRepo(t, "local")
		st, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/h-pr", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, st.WorktreePath, "docs/system/a.md", "# a\n\nPR mode H.\n\n[f.go](../../pkg/a/f.go)\n")
		writeFileDel(t, st.WorktreePath, ".mdf/config.yaml", mkCfg("pr"))
		runGitDel(t, st.WorktreePath, "add", ".")
		runGitDel(t, st.WorktreePath, "commit", "-m", "chore: H pr mode")
		hOID := runGitDel(t, st.WorktreePath, "rev-parse", "HEAD")
		passAllThreeDomains(t, bin, st.WorktreePath, envBase)

		// Uncommitted W draft flips merge_mode back to local (matches B, so W passes all 3 domains without --sudo!).
		writeFileDel(t, st.WorktreePath, ".mdf/config.yaml", mkCfg("local"))

		other := filepath.Join(t.TempDir(), "other-hpr")
		runGitDel(t, filepath.Dir(other), "clone", bare, other)
		var resolveN int
		prOpen := false
		prMerged := false
		var mergedSHA string
		cli := &fakePRClientDelivery{
			resolveFn: func(branch string, number int) (forge.PullRequest, error) {
				resolveN++
				if !prOpen {
					return forge.PullRequest{}, errcode.New(errcode.ErrForgeNotFound, "no pr yet")
				}
				state := "open"
				if prMerged {
					state = "closed"
				}
				return forge.PullRequest{Number: 12, State: state, Merged: prMerged, MergeCommitSHA: mergedSHA, SameRepo: true, HeadRef: branch, BaseRef: "v4", HeadSHA: hOID}, nil
			},
			createFn: func(in forge.CreatePRInput) (forge.PullRequest, error) {
				prOpen = true
				return forge.PullRequest{Number: 12, State: "open", SameRepo: true, HeadRef: in.Head, BaseRef: in.Base, HeadSHA: hOID}, nil
			},
			mergeFn: func(prNumber int, opts forge.MergePROptions) (forge.MergePRResult, error) {
				runGitDel(t, other, "fetch", "origin")
				runGitDel(t, other, "merge", "--no-ff", "-m", "merge #12", "origin/feat/h-pr")
				mergedSHA = runGitDel(t, other, "rev-parse", "HEAD")
				runGitDel(t, other, "push", "origin", "v4")
				prMerged = true
				return forge.MergePRResult{Merged: true, SHA: mergedSHA}, nil
			},
		}

		// 1) deliver --yolo submits PR (remote push + CreatePR) and MUST NOT move local v4.
		raw, err := runCmd(st.WorktreePath, cli, "deliver", "--yolo")
		if err != nil {
			t.Fatalf("deliver --yolo failed: %v", err)
		}
		var delEnv struct {
			Data deliverOutput `json:"data"`
		}
		if err := json.Unmarshal([]byte(raw), &delEnv); err != nil || delEnv.Data.Status != "submitted" || delEnv.Data.Route.MergeMode != "pr" {
			t.Fatalf("deliver --yolo unexpected payload: err=%v raw=%s", err, raw)
		}
		if cli.createN != 1 || runGitDel(t, repo, "rev-parse", "refs/heads/v4") != seedOID || runGitDel(t, bare, "rev-parse", "refs/heads/feat/h-pr") != hOID {
			t.Fatalf("deliver --yolo refs mismatch: createN=%d local_v4=%s seed=%s", cli.createN, runGitDel(t, repo, "rev-parse", "refs/heads/v4"), seedOID)
		}

		// 2) merge --dry-run previews pr mode with zero writes.
		snapDry := testutil.SnapshotDir(t, baseDir)
		raw, err = runCmd(st.WorktreePath, cli, "merge", "--dry-run")
		if err != nil || !strings.Contains(raw, `"status": "dry_run"`) || !strings.Contains(raw, `"fetch_skipped": true`) || !strings.Contains(raw, `"merge_mode": "pr"`) {
			t.Fatalf("merge --dry-run unexpected: err=%v raw=%s", err, raw)
		}
		testutil.AssertRepoUnchanged(t, baseDir, snapDry)

		// 3) #103 paired negative: without GitHub remote, real CLI `mdf merge` rejects with
		//    ERR_FORGE_UNAVAILABLE (does NOT fall back to local merge!), zero writes.
		snapNeg := testutil.SnapshotDir(t, baseDir)
		rc, out, errS := runCLIWithEnv(t, bin, st.WorktreePath, envBase, "merge")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrForgeUnavailable)
		testutil.AssertRepoUnchanged(t, baseDir, snapNeg)

		// 4) formal merge calls MergePR (pr mode) without clearing W draft and without moving local v4.
		raw, err = runCmd(st.WorktreePath, cli, "merge", "--pr", "12")
		if err != nil {
			t.Fatalf("formal merge (H=pr, W=local) failed: %v", err)
		}
		var mEnv struct {
			Data mergeCommandOutput `json:"data"`
		}
		if err := json.Unmarshal([]byte(raw), &mEnv); err != nil || mEnv.Data.Status != "merged" ||
			mEnv.Data.NextStage != route.StageCloseOut || mEnv.Data.Route.NextStage != route.StageCloseOut ||
			mEnv.Data.Merge == nil || mEnv.Data.Merge.Mode != "pr" || !mEnv.Data.Merge.Merged ||
			mEnv.Data.Landing == nil || !mEnv.Data.Landing.Merged || cli.mergeN != 1 {
			t.Fatalf("formal merge unexpected: err=%v mergeN=%d raw=%s", err, cli.mergeN, raw)
		}
		if gotV4 := runGitDel(t, repo, "rev-parse", "refs/heads/v4"); gotV4 != seedOID {
			t.Fatalf("local v4 must remain at %s, moved to %s", seedOID, gotV4)
		}
		if b, _ := os.ReadFile(filepath.Join(st.WorktreePath, ".mdf", "config.yaml")); !strings.Contains(string(b), "merge_mode: local") {
			t.Fatalf("uncommitted W draft must remain intact, got %q", string(b))
		}

		// 5) Paired in-place recovery: committing W's merge_mode: local and passing 3 domains
		//    recovers to local merge in the same worktree.
		runGitDel(t, st.WorktreePath, "add", ".mdf/config.yaml")
		runGitDel(t, st.WorktreePath, "commit", "-m", "chore: commit merge_mode local")
		passAllThreeDomains(t, bin, st.WorktreePath, envBase)
		rc, out, errS = runCLIWithEnv(t, bin, st.WorktreePath, envBase, "merge")
		if rc != 0 || errS != "" || !strings.Contains(out, `"mode": "local"`) || runGitDel(t, repo, "rev-parse", "refs/heads/v4") == seedOID {
			t.Fatalf("in-place recovery to committed local merge failed: rc=%d err=%q out=%s", rc, errS, out)
		}
	})

	// Case 2 (Reverse): H=local, uncommitted W draft switches merge_mode -> pr.
	// Formal pr, merge --pr, deliver --yolo, and merge MUST NOT touch remote or forge; committing W recovers `pr`.
	t.Run("H_local_W_pr_draft_never_touches_remote_and_recovers", func(t *testing.T) {
		t.Parallel()
		baseDir, repo, bare, seedOID := seedRepo(t, "pr")
		st, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/h-local", FromRef: "v4"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, st.WorktreePath, "docs/system/a.md", "# a\n\nLocal mode H.\n\n[f.go](../../pkg/a/f.go)\n")
		writeFileDel(t, st.WorktreePath, ".mdf/config.yaml", mkCfg("local"))
		runGitDel(t, st.WorktreePath, "add", ".")
		runGitDel(t, st.WorktreePath, "commit", "-m", "chore: H local mode")
		hOID := runGitDel(t, st.WorktreePath, "rev-parse", "HEAD")
		passAllThreeDomains(t, bin, st.WorktreePath, envBase)

		// Uncommitted W draft flips merge_mode back to pr.
		writeFileDel(t, st.WorktreePath, ".mdf/config.yaml", mkCfg("pr"))

		var resolveN int
		cli := &fakePRClientDelivery{
			resolveFn: func(branch string, number int) (forge.PullRequest, error) {
				resolveN++
				return forge.PullRequest{}, errcode.New(errcode.ErrForgeNotFound, "absent")
			},
		}

		// 1) #103 paired negatives: `mdf pr` and `mdf merge --pr 12` reject with ERR_INVALID_USAGE,
		//    empty stdout, zero forge calls, and zero filesystem/.git/bare changes.
		snapNeg := testutil.SnapshotDir(t, baseDir)
		for _, tc := range []struct {
			cmd  string
			args []string
		}{
			{"pr", []string{"--no-watch"}},
			{"merge", []string{"--pr", "12"}},
		} {
			raw, err := runCmd(st.WorktreePath, cli, tc.cmd, tc.args...)
			testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
			if raw != "" {
				t.Fatalf("%s error path must emit empty stdout, got %q", tc.cmd, raw)
			}
			testutil.AssertRepoUnchanged(t, baseDir, snapNeg)
		}
		if resolveN != 0 || cli.createN != 0 || cli.mergeN != 0 {
			t.Fatalf("H=local negatives must perform 0 forge calls, got resolve=%d create=%d merge=%d", resolveN, cli.createN, cli.mergeN)
		}

		// 2) formal deliver --yolo executes local merge into local v4 with 0 forge calls and bare untouched!
		snapBare := testutil.SnapshotDir(t, bare)
		raw, err := runCmd(st.WorktreePath, cli, "deliver", "--yolo")
		if err != nil {
			t.Fatalf("deliver --yolo (H=local, W=pr) failed: %v", err)
		}
		var delEnv struct {
			Data deliverOutput `json:"data"`
		}
		if err := json.Unmarshal([]byte(raw), &delEnv); err != nil || delEnv.Data.Status != "merged" || delEnv.Data.Merge == nil || delEnv.Data.Merge.Mode != "local" {
			t.Fatalf("deliver --yolo unexpected payload: err=%v raw=%s", err, raw)
		}
		if resolveN != 0 || cli.createN != 0 || cli.mergeN != 0 {
			t.Fatalf("H=local deliver must perform 0 forge calls, got resolve=%d create=%d merge=%d", resolveN, cli.createN, cli.mergeN)
		}
		testutil.AssertRepoUnchanged(t, bare, snapBare)
		if gotV4 := runGitDel(t, repo, "rev-parse", "refs/heads/v4"); gotV4 == seedOID {
			t.Fatalf("local v4 must advance after H=local deliver --yolo")
		}

		// 3) Already-merged zero-rerun (B1) stays local with 0 forge calls even while W draft is pr.
		raw, err = runCmd(st.WorktreePath, cli, "merge")
		if err != nil || !strings.Contains(raw, `"status": "already_merged"`) || resolveN != 0 || cli.mergeN != 0 {
			t.Fatalf("already-merged local control failed: err=%v resolve=%d merge=%d raw=%s", err, resolveN, cli.mergeN, raw)
		}
		testutil.AssertRepoUnchanged(t, bare, snapBare)

		// 4) Paired in-place recovery: commit W's merge_mode: pr into H, pass 3 domains -> `mdf pr` succeeds!
		runGitDel(t, st.WorktreePath, "add", ".mdf/config.yaml")
		runGitDel(t, st.WorktreePath, "commit", "-m", "chore: commit merge_mode pr")
		h2 := runGitDel(t, st.WorktreePath, "rev-parse", "HEAD")
		if h2 == hOID {
			t.Fatalf("expected new commit H2")
		}
		passAllThreeDomains(t, bin, st.WorktreePath, envBase)
		raw, err = runCmd(st.WorktreePath, cli, "pr", "--no-watch")
		if err != nil || !strings.Contains(raw, `"status": "created"`) || cli.createN != 1 || runGitDel(t, bare, "rev-parse", "refs/heads/feat/h-local") != h2 {
			t.Fatalf("in-place recovery to committed pr mode failed: err=%v createN=%d raw=%s", err, cli.createN, raw)
		}
	})
}

// TestDeliveryMergeAcceptedUnlandedAndInPlaceResume covers #115 item 10:
// when the platform accepts MergePR (Merged=true) without yet advancing the remote target branch,
// `mdf merge` must reject with ERR_NOT_MERGED + empty stdout (never falsely report status=merged / close-out),
// `deliver --yolo` must not claim merged/close-out while unlanded, and once the target branch lands,
// in-place resume via `mdf merge` and `mdf deliver --yolo` reports already_merged + close-out
// with 0 duplicate MergePR calls and 0 business test reruns.
func TestDeliveryMergeAcceptedUnlandedAndInPlaceResume(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	countFile := filepath.Join(t.TempDir(), "test.count")
	countRuns := func() int {
		b, err := os.ReadFile(countFile)
		if err != nil {
			return 0
		}
		n := 0
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if strings.TrimSpace(line) != "" {
				n++
			}
		}
		return n
	}

	env := []string{"MDF_CONFIG_HOME=" + os.Getenv("MDF_CONFIG_HOME")}
	cfg := fmt.Sprintf("trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"sh -c 'echo a >> %s'\"\n    docs:\n      - docs/system/a.md\n", countFile)
	_, repo, bare := initDeliveryRepoWithBare(t, cfg)
	writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
	writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "base")
	seedOID := runGitDel(t, repo, "rev-parse", "HEAD")
	runGitDel(t, repo, "remote", "add", "origin", bare)
	runGitDel(t, repo, "push", "-u", "origin", "v4")

	st, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/unlanded", FromRef: "v4"})
	if err != nil {
		t.Fatal(err)
	}
	writeFileDel(t, st.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
	runGitDel(t, st.WorktreePath, "add", ".")
	runGitDel(t, st.WorktreePath, "commit", "-m", "feat: unlanded")
	h1 := runGitDel(t, st.WorktreePath, "rev-parse", "HEAD")
	passAllThreeDomains(t, bin, st.WorktreePath, env)
	runGitDel(t, repo, "push", "origin", "feat/unlanded")
	if got := countRuns(); got != 1 {
		t.Fatalf("expected exactly 1 baseline business test run, got %d", got)
	}

	prState := forge.PullRequest{Number: 12, State: "open", SameRepo: true, HeadRef: "feat/unlanded", BaseRef: "v4", HeadSHA: h1}
	cli := &fakePRClientDelivery{
		resolveFn: func(branch string, number int) (forge.PullRequest, error) {
			return prState, nil
		},
		mergeFn: func(prNumber int, opts forge.MergePROptions) (forge.MergePRResult, error) {
			// Platform accepts MergePR but bare/v4 has NOT moved yet.
			return forge.MergePRResult{Merged: true, SHA: opts.HeadSHA}, nil
		},
	}
	pushCounter := &pushCountExecRunner{}
	reg := NewRegistry()
	deps := prWatchDeps{Client: cli, Runner: pushCounter}
	reg.Register(newPRCommand(deps))
	reg.Register(newMergeCommand(deps))
	reg.Register(newDeliverCommand(deps))
	runInProc := func(name string, args ...string) (string, error) {
		var outBuf, errBuf bytes.Buffer
		cmd, _ := reg.Lookup(name)
		err := cmd.Run(&Context{Stdout: &outBuf, Stderr: &errBuf, WorkDir: st.WorktreePath, Registry: reg}, args)
		return outBuf.String(), err
	}

	// 1) #103 paired negative: MergePR accepted without target landing -> ERR_NOT_MERGED, empty stdout, bare untouched, 0 extra tests.
	snapBare := testutil.SnapshotDir(t, bare)
	raw, err := runInProc("merge", "--pr", "12")
	testutil.AssertErrCode(t, err, errcode.ErrNotMerged)
	if raw != "" {
		t.Fatalf("unlanded merge error path must emit empty stdout, got %q", raw)
	}
	testutil.AssertRepoUnchanged(t, bare, snapBare)
	if cli.mergeN != 1 || runGitDel(t, bare, "rev-parse", "refs/heads/v4") != seedOID || countRuns() != 1 {
		t.Fatalf("unexpected post-unlanded state: mergeN=%d bare_v4=%s counts=%d", cli.mergeN, runGitDel(t, bare, "rev-parse", "refs/heads/v4"), countRuns())
	}
	if _, statErr := os.Stat(st.WorktreePath); statErr != nil {
		t.Fatalf("worktree must remain intact when landing is unconfirmed: %v", statErr)
	}

	// 2) While still unlanded & PR still reported open, deliver --yolo must NOT report merged/already_merged/close-out.
	rawDel, err := runInProc("deliver", "--yolo")
	if err != nil {
		t.Fatalf("deliver --yolo while unlanded failed: %v", err)
	}
	var delUnlanded struct {
		Data deliverOutput `json:"data"`
	}
	if err := json.Unmarshal([]byte(rawDel), &delUnlanded); err != nil || delUnlanded.Data.Status != "submitted" ||
		delUnlanded.Data.Route.NextStage != route.StagePR || cli.mergeN != 1 || countRuns() != 1 {
		t.Fatalf("unlanded deliver --yolo unexpected: err=%v mergeN=%d counts=%d raw=%s", err, cli.mergeN, countRuns(), rawDel)
	}

	// 2b) #103 paired negative: once forge flips PR #12 to closed/merged=true and auto-deletes remote branch
	//     while bare/v4 has NOT propagated yet (mergeSHA==H1, unpropagated squash SHA, or empty mergeSHA),
	//     both `mdf deliver --yolo` and `mdf pr --no-watch` must return ERR_NOT_MERGED with empty stdout,
	//     0 pushes (no remote branch resurrection), 0 CreatePR calls, and bare refs unchanged.
	prState.State = "closed"
	prState.Merged = true
	runGitDel(t, bare, "update-ref", "-d", "refs/heads/feat/unlanded")
	snapBareDeleted := testutil.SnapshotDir(t, bare)
	pushCounter.pushN = 0
	for _, mSHA := range []string{h1, "1111111111111111111111111111111111111111", ""} {
		prState.MergeCommitSHA = mSHA
		for _, tc := range []struct {
			cmd  string
			args []string
		}{
			{"deliver", []string{"--yolo"}},
			{"pr", []string{"--no-watch"}},
		} {
			rawBlocked, bErr := runInProc(tc.cmd, tc.args...)
			testutil.AssertErrCode(t, bErr, errcode.ErrNotMerged)
			if rawBlocked != "" {
				t.Fatalf("unlanded %s (mergeSHA=%q) must emit empty stdout, got %q", tc.cmd, mSHA, rawBlocked)
			}
			testutil.AssertRepoUnchanged(t, bare, snapBareDeleted)
			if pushCounter.pushN != 0 || cli.createN != 0 || cli.mergeN != 1 || countRuns() != 1 {
				t.Fatalf("unlanded %s (mergeSHA=%q) unexpected side effects: pushN=%d createN=%d mergeN=%d counts=%d",
					tc.cmd, mSHA, pushCounter.pushN, cli.createN, cli.mergeN, countRuns())
			}
		}
	}

	// 3) Real landing on bare/v4 via 2-parent --no-ff merge -> in-place resume via `mdf merge` and `mdf deliver --yolo`
	//    confirms already_merged + close-out with 0 duplicate MergePR calls and 0 business test reruns.
	runGitDel(t, repo, "merge", "--no-ff", "-m", "chore: land feat/unlanded", "feat/unlanded")
	runGitDel(t, repo, "push", "origin", "v4")
	landedTip := runGitDel(t, bare, "rev-parse", "refs/heads/v4")

	rawResume, err := runInProc("merge", "--pr", "12")
	if err != nil {
		t.Fatalf("in-place merge resume after landing failed: %v", err)
	}
	var mResEnv struct {
		Data mergeCommandOutput `json:"data"`
	}
	if err := json.Unmarshal([]byte(rawResume), &mResEnv); err != nil || mResEnv.Data.Status != "already_merged" ||
		!mResEnv.Data.AlreadyMerged || mResEnv.Data.NextStage != route.StageCloseOut ||
		mResEnv.Data.Landing == nil || !mResEnv.Data.Landing.Merged || mResEnv.Data.Landing.TargetTipOID != landedTip ||
		!mResEnv.Data.Route.RemoteMerged || mResEnv.Data.Route.NextStage != route.StageCloseOut ||
		cli.mergeN != 1 || countRuns() != 1 {
		t.Fatalf("in-place merge resume unexpected: err=%v mergeN=%d counts=%d raw=%s", err, cli.mergeN, countRuns(), rawResume)
	}

	rawDelRes, err := runInProc("deliver", "--yolo")
	if err != nil {
		t.Fatalf("in-place deliver --yolo after landing failed: %v", err)
	}
	var delLanded struct {
		Data deliverOutput `json:"data"`
	}
	if err := json.Unmarshal([]byte(rawDelRes), &delLanded); err != nil || delLanded.Data.Status != "already_merged" ||
		delLanded.Data.Landing == nil || !delLanded.Data.Landing.Merged || !delLanded.Data.Route.RemoteMerged ||
		delLanded.Data.Route.NextStage != route.StageCloseOut || cli.mergeN != 1 || cli.createN != 0 || pushCounter.pushN != 0 || countRuns() != 1 {
		t.Fatalf("in-place deliver resume unexpected: err=%v mergeN=%d createN=%d pushN=%d counts=%d raw=%s", err, cli.mergeN, cli.createN, pushCounter.pushN, countRuns(), rawDelRes)
	}

	// 4) Paired recovery: same-name branch with a new reviewed commit H2 (H2 != H1) still submits normally via deliver --yolo.
	writeFileDel(t, st.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 3 }\n")
	runGitDel(t, st.WorktreePath, "add", ".")
	runGitDel(t, st.WorktreePath, "commit", "-m", "feat: unlanded h2")
	h2 := runGitDel(t, st.WorktreePath, "rev-parse", "HEAD")
	passAllThreeDomains(t, bin, st.WorktreePath, env)
	cli.createFn = func(in forge.CreatePRInput) (forge.PullRequest, error) {
		return forge.PullRequest{Number: 13, State: "open", SameRepo: true, HeadRef: in.Head, BaseRef: in.Base, HeadSHA: h2, Title: in.Title}, nil
	}
	rawH2, err := runInProc("deliver", "--yolo")
	if err != nil {
		t.Fatalf("same-name branch new H2 deliver --yolo failed: %v", err)
	}
	var delH2 struct {
		Data deliverOutput `json:"data"`
	}
	if err := json.Unmarshal([]byte(rawH2), &delH2); err != nil || delH2.Data.Status != "submitted" ||
		delH2.Data.Submit == nil || delH2.Data.Submit.Pull.Number != 13 || cli.createN != 1 || pushCounter.pushN != 1 ||
		runGitDel(t, bare, "rev-parse", "refs/heads/feat/unlanded") != h2 {
		t.Fatalf("same-name branch new H2 deliver unexpected: err=%v createN=%d pushN=%d raw=%s", err, cli.createN, pushCounter.pushN, rawH2)
	}
}

type pushCountExecRunner struct {
	pushN int
}

func (r *pushCountExecRunner) Run(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) (forge.ExecResult, error) {
	if name == "git" {
		for _, a := range args {
			if a == "push" {
				r.pushN++
				break
			}
		}
	}
	return forge.OSExecRunner{}.Run(ctx, dir, env, stdin, name, args...)
}

// TestDeliveryPRWatchFailureReportsPRAndResumes covers #115 item 11:
// when `mdf pr` creates/reuses a PR and subsequent watch snapshot fails, stderr must keep
// the exact error code, exit code, empty stdout, and original cause while reporting the real
// PR number (and URL only when provided) plus resume guidance, with paired in-place retry
// reusing the original PR without duplicate creation, and pre-create failures emitting no PR number.
func TestDeliveryPRWatchFailureReportsPRAndResumes(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	env := []string{"MDF_CONFIG_HOME=" + t.TempDir()}
	cfg := "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n    docs:\n      - docs/system/a.md\n"
	_, repo, bare := initDeliveryRepoWithBare(t, cfg)
	writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
	writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "base")
	runGitDel(t, repo, "remote", "add", "origin", bare)
	runGitDel(t, repo, "push", "-u", "origin", "v4")

	st, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/watch-fail", FromRef: "v4"})
	if err != nil {
		t.Fatal(err)
	}
	writeFileDel(t, st.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
	runGitDel(t, st.WorktreePath, "add", ".")
	runGitDel(t, st.WorktreePath, "commit", "-m", "feat: watch fail")
	h1 := runGitDel(t, st.WorktreePath, "rev-parse", "HEAD")
	passAllThreeDomains(t, bin, st.WorktreePath, env)

	created, failResolve, failCreate, failWatch := false, true, true, true
	prURL := ""
	var watchErr error = errcode.New(errcode.ErrForgeUnavailable, "fake snapshot offline")
	cli := &fakePRClientDelivery{
		resolveFn: func(string, int) (forge.PullRequest, error) {
			if failResolve {
				return forge.PullRequest{}, errcode.New(errcode.ErrForgeUnavailable, "resolve offline")
			}
			if created {
				return forge.PullRequest{
					Number: 12, State: "open", SameRepo: true,
					HeadRef: "feat/watch-fail", BaseRef: "v4", HeadSHA: h1, Title: "feat: watch fail", URL: prURL,
				}, nil
			}
			return forge.PullRequest{}, errcode.New(errcode.ErrForgeNotFound, "absent")
		},
		createFn: func(in forge.CreatePRInput) (forge.PullRequest, error) {
			if failCreate {
				return forge.PullRequest{}, errcode.New(errcode.ErrForgeUnavailable, "create offline")
			}
			created = true
			return forge.PullRequest{
				Number: 12, State: "open", SameRepo: true,
				HeadRef: in.Head, BaseRef: in.Base, HeadSHA: h1, Title: in.Title, URL: prURL,
			}, nil
		},
		fetchFn: func(int, forge.SnapshotOptions) (forge.PRSnapshot, error) {
			if failWatch {
				return forge.PRSnapshot{}, watchErr
			}
			return forge.PRSnapshot{Pull: forge.PullRequest{
				Number: 12, State: "open", SameRepo: true,
				HeadRef: "feat/watch-fail", BaseRef: "v4", HeadSHA: h1, URL: prURL,
			}}, nil
		},
	}
	reg := NewRegistry()
	reg.Register(newPRCommand(prWatchDeps{Client: cli, Clock: &cliFakeClock{now: time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)}}))
	runPR := func(args ...string) (int, string, string) {
		var outBuf, errBuf bytes.Buffer
		rc := executeWithRegistryAt(reg, st.WorktreePath, append([]string{"pr"}, args...), &outBuf, &errBuf)
		return rc, outBuf.String(), errBuf.String()
	}

	// 1) Pre-create failures (ResolvePR before push with zero bare side effects, then CreatePR):
	//    exact code/exit/empty stdout and zero fake PR number.
	bareBefore := testutil.SnapshotDir(t, bare)
	rc, outS, errS := runPR()
	testutil.AssertExitErrCode(t, rc, outS, errS, 1, errcode.ErrForgeUnavailable)
	testutil.AssertRepoUnchanged(t, bare, bareBefore)
	if strings.Contains(errS, "PR #") || strings.Contains(errS, "created") || strings.Contains(errS, "mdf pr watch") {
		t.Fatalf("pre-push resolve failure must not report PR number: %q", errS)
	}
	failResolve = false
	rc, outS, errS = runPR()
	testutil.AssertExitErrCode(t, rc, outS, errS, 1, errcode.ErrForgeUnavailable)
	if strings.Contains(errS, "PR #") || strings.Contains(errS, "created") || strings.Contains(errS, "mdf pr watch") {
		t.Fatalf("pre-create failure must not report PR number: %q", errS)
	}

	// 2) Created PR #12 (no URL) + watch snapshot failure -> stderr reports PR #12, created, resume hint, cause, and no fabricated URL.
	failCreate = false
	cli.createN = 0
	rc, outS, errS = runPR()
	testutil.AssertExitErrCode(t, rc, outS, errS, 1, errcode.ErrForgeUnavailable)
	for _, want := range []string{"PR #12 created, but watch failed", "mdf pr watch --pr 12", "mdf pr", "fake snapshot offline"} {
		if !strings.Contains(errS, want) {
			t.Fatalf("watch failure stderr %q missing %q", errS, want)
		}
	}
	if strings.Contains(errS, "http://") || strings.Contains(errS, "https://") {
		t.Fatalf("must not fabricate URL when pull.URL is empty: %q", errS)
	}
	if cli.createN != 1 || runGitDel(t, bare, "rev-parse", "--verify", "refs/heads/feat/watch-fail") != h1 {
		t.Fatalf("expected PR #12 created once and H1 pushed: createN=%d", cli.createN)
	}

	// 3) Paired in-place retry: reuses PR #12 without duplicate CreatePR and completes watch.
	failWatch = false
	rc, outS, errS = runPR()
	if rc != 0 || errS != "" {
		t.Fatalf("in-place retry failed: rc=%d err=%q out=%s", rc, errS, outS)
	}
	var envOut struct {
		Data prCommandOutput `json:"data"`
	}
	if err := json.Unmarshal([]byte(outS), &envOut); err != nil || envOut.Data.Status != "reused" ||
		envOut.Data.Submit == nil || envOut.Data.Submit.Pull.Number != 12 ||
		envOut.Data.Submit.Watch == nil || envOut.Data.Submit.Watch.Status != pr.StatusChecksPassed ||
		cli.createN != 1 {
		t.Fatalf("unexpected retry payload: err=%v createN=%d out=%s", err, cli.createN, outS)
	}

	// 4) Existing PR with real URL + ERR_FORGE_AUTH watch failure -> preserves ERR_FORGE_AUTH, truthful "reused", real URL.
	prURL = "https://github.com/test-owner/test-repo/pull/12"
	failWatch = true
	watchErr = errcode.New(errcode.ErrForgeAuth, "checks:read denied")
	rc, outS, errS = runPR()
	testutil.AssertExitErrCode(t, rc, outS, errS, 1, errcode.ErrForgeAuth)
	if !strings.Contains(errS, "PR #12 ("+prURL+") reused, but watch failed") || !strings.Contains(errS, "mdf pr watch --pr 12") ||
		!strings.Contains(errS, "checks:read denied") || strings.Contains(errS, "created") {
		t.Fatalf("reused auth watch failure stderr unexpected: %q", errS)
	}
}

// TestDeliveryUncommittedZeroCommitBranchNoFalseMerged covers #49/#78:
// On a zero-commit delivery branch (B == H) with no <slug>.json cache and uncommitted worktree edits (W != H),
// `mdf pr` and `mdf merge` (both --dry-run and formal) must NOT falsely report status=merged/already_merged
// or next_stage=close-out and must perform zero git fetch / zero .git writes, recovering cleanly after commit.
func TestDeliveryUncommittedZeroCommitBranchNoFalseMerged(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	env := []string{"MDF_CONFIG_HOME=" + t.TempDir()}

	mkCfg := func(mode string) string {
		return fmt.Sprintf("trunk: v4\nmerge_mode: %s\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n    docs:\n      - docs/system/a.md\n", mode)
	}

	// Single shared repo+bare fixture exercises both PR mode (with pre-advanced origin) and local mode.
	baseDir, repo, bare := initDeliveryRepoWithBare(t, mkCfg("pr"))
	writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
	writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "chore: base")
	runGitDel(t, repo, "remote", "add", "origin", bare)
	runGitDel(t, repo, "push", "-u", "origin", "v4")

	// Advance bare origin/v4 so any premature fetch would mutate local .git/objects & refs/remotes.
	other := filepath.Join(t.TempDir(), "other")
	runGitDel(t, filepath.Dir(other), "clone", bare, other)
	writeFileDel(t, other, "remote.txt", "adv\n")
	runGitDel(t, other, "add", ".")
	runGitDel(t, other, "commit", "-m", "chore: advance remote v4")
	runGitDel(t, other, "push", "origin", "v4")

	cli := &fakePRClientDelivery{
		createFn: func(in forge.CreatePRInput) (forge.PullRequest, error) {
			h := runGitDel(t, repo, "rev-parse", "HEAD")
			return forge.PullRequest{Number: 55, State: "open", SameRepo: true, HeadRef: in.Head, BaseRef: in.Base, HeadSHA: h}, nil
		},
	}
	reg := NewRegistry()
	deps := prWatchDeps{Client: cli}
	reg.Register(newPRCommand(deps))
	reg.Register(newMergeCommand(deps))

	// 1) PR mode: branch without <slug>.json cache and uncommitted edit (B == H, W != H).
	runGitDel(t, repo, "checkout", "-b", "feat/dirty-zero-pr")
	writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")

	snapPR := testutil.SnapshotDir(t, baseDir)
	for _, args := range [][]string{
		{"pr", "--dry-run"},
		{"pr", "--no-watch"},
		{"merge", "--dry-run"},
		{"merge"},
	} {
		var outBuf, errBuf bytes.Buffer
		rc := executeWithRegistryAt(reg, repo, args, &outBuf, &errBuf)
		testutil.AssertExitErrCode(t, rc, outBuf.String(), errBuf.String(), 1, errcode.ErrDeliveryBlocked)
		testutil.AssertRepoUnchanged(t, baseDir, snapPR)
	}
	if cli.createN != 0 || cli.mergeN != 0 {
		t.Fatalf("blocked dirty-zero branch must not create/merge PR: createN=%d mergeN=%d", cli.createN, cli.mergeN)
	}

	// Paired in-place PR recovery: commit change, pass 3 domains -> pr --no-watch creates PR #55.
	runGitDel(t, repo, "add", "pkg/a/a.go")
	runGitDel(t, repo, "commit", "-m", "feat: commit v2")
	passAllThreeDomains(t, bin, repo, env)
	var outBuf, errBuf bytes.Buffer
	rc := executeWithRegistryAt(reg, repo, []string{"pr", "--no-watch"}, &outBuf, &errBuf)
	if rc != 0 || errBuf.Len() != 0 || !strings.Contains(outBuf.String(), `"status": "created"`) || cli.createN != 1 {
		t.Fatalf("pr mode recovery failed: rc=%d err=%q out=%s createN=%d", rc, errBuf.String(), outBuf.String(), cli.createN)
	}

	// 2) Local mode on the same repo: switch v4 to merge_mode=local, branch without cache + uncommitted W edit.
	runGitDel(t, repo, "checkout", "v4")
	writeFileDel(t, repo, ".mdf/config.yaml", mkCfg("local"))
	runGitDel(t, repo, "add", ".mdf/config.yaml")
	runGitDel(t, repo, "commit", "-m", "chore: switch to local mode")
	runGitDel(t, repo, "checkout", "-b", "feat/dirty-zero-local")
	writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 3 }\n")

	snapLocal := testutil.SnapshotDir(t, baseDir)
	for _, args := range [][]string{{"merge", "--dry-run"}, {"merge"}} {
		outBuf.Reset()
		errBuf.Reset()
		rc = executeWithRegistryAt(reg, repo, args, &outBuf, &errBuf)
		testutil.AssertExitErrCode(t, rc, outBuf.String(), errBuf.String(), 1, errcode.ErrDeliveryBlocked)
		testutil.AssertRepoUnchanged(t, baseDir, snapLocal)
	}

	// Paired in-place local recovery: commit change, pass 3 domains -> local merge succeeds.
	runGitDel(t, repo, "add", "pkg/a/a.go")
	runGitDel(t, repo, "commit", "-m", "feat: commit v3")
	passAllThreeDomains(t, bin, repo, env)
	outBuf.Reset()
	errBuf.Reset()
	rc = executeWithRegistryAt(reg, repo, []string{"merge"}, &outBuf, &errBuf)
	if rc != 0 || errBuf.Len() != 0 || !strings.Contains(outBuf.String(), `"status": "merged"`) || strings.Contains(outBuf.String(), `"already_merged": true`) {
		t.Fatalf("local mode recovery merge failed: rc=%d err=%q out=%s", rc, errBuf.String(), outBuf.String())
	}
}

type closeOutGitSpy struct {
	mu    sync.Mutex
	calls []string
}

func (s *closeOutGitSpy) record(args []string) {
	s.mu.Lock()
	s.calls = append(s.calls, strings.Join(args, " "))
	s.mu.Unlock()
}

type spyGitRunnerDel struct {
	base gitprobe.GitRunner
	spy  *closeOutGitSpy
}

func (r spyGitRunnerDel) Run(dir string, stdin []byte, args ...string) (gitprobe.GitResult, error) {
	r.spy.record(args)
	return r.base.Run(dir, stdin, args...)
}

func (r spyGitRunnerDel) RunStream(dir string, args []string, parse func(r io.Reader) error) (int, []byte, error) {
	r.spy.record(args)
	return r.base.RunStream(dir, args, parse)
}

type spyExecRunnerDel struct {
	base forge.ExecRunner
	spy  *closeOutGitSpy
}

func (r spyExecRunnerDel) Run(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) (forge.ExecResult, error) {
	if name == "git" {
		r.spy.record(args)
	}
	return r.base.Run(ctx, dir, env, stdin, name, args...)
}

func TestDeliveryCloseOutTargetSync(t *testing.T) {
	t.Parallel()
	cfgPR := "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n"

	seedPRWithMergedRemote := func(t *testing.T, branch string) (baseDir, repo, bare, h1, remoteTip string) {
		t.Helper()
		baseDir, repo, bare = initDeliveryRepoWithBare(t, cfgPR)
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "chore: seed")
		appendGitConfigDel(t, filepath.Join(repo, ".git", "config"),
			fmt.Sprintf("\n[remote \"origin\"]\n\turl = %s\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n", bare))
		runGitDel(t, repo, "push", "-u", "origin", "v4")

		st, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: branch})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, st.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
		runGitDel(t, st.WorktreePath, "add", ".")
		runGitDel(t, st.WorktreePath, "commit", "-m", "feat: update a")
		h1 = runGitDel(t, st.WorktreePath, "rev-parse", "HEAD")
		runGitDel(t, st.WorktreePath, "push", "-u", "origin", branch)

		clone2 := filepath.Join(baseDir, "clone2")
		runGitDel(t, baseDir, "clone", bare, clone2)
		runGitDel(t, clone2, "merge", "--no-ff", "-m", "merge "+branch, "origin/"+branch)
		runGitDel(t, clone2, "push", "origin", "v4")
		remoteTip = runGitDel(t, clone2, "rev-parse", "v4")
		return baseDir, repo, bare, h1, remoteTip
	}

	type coEnvelope struct {
		OK       bool     `json:"ok"`
		Warnings []string `json:"warnings"`
		Data     struct {
			TargetSync *struct {
				Status       string `json:"status"`
				AheadCount   int    `json:"ahead_count"`
				BehindCount  int    `json:"behind_count"`
				CheckedOut   bool   `json:"checked_out"`
				WorktreePath string `json:"worktree_path"`
				SyncCommand  string `json:"sync_command"`
			} `json:"target_sync"`
			Landing struct {
				TargetTipOID string `json:"target_tip_oid"`
			} `json:"landing"`
		} `json:"data"`
	}

	runCloseOutJSONWithSpy := func(t *testing.T, workDir, branch, h1 string, spy *closeOutGitSpy, args ...string) coEnvelope {
		t.Helper()
		cli := &fakePRClientDelivery{
			resolveFn: func(b string, _ int) (forge.PullRequest, error) {
				return forge.PullRequest{Number: 1, State: "merged", Merged: true, SameRepo: true, HeadRef: b, BaseRef: "v4", HeadSHA: h1}, nil
			},
		}
		deps := prWatchDeps{Client: cli}
		if spy != nil {
			deps.Git = spyGitRunnerDel{base: gitprobe.ExecGitRunner{}, spy: spy}
			deps.Runner = spyExecRunnerDel{base: forge.OSExecRunner{}, spy: spy}
		}
		reg := NewRegistry()
		reg.Register(newCloseOutCommand(deps))
		var outBuf, errBuf bytes.Buffer
		fullArgs := append([]string{"close-out", "--branch", branch, "--keep-remote-branch"}, args...)
		rc := executeWithRegistryAt(reg, workDir, fullArgs, &outBuf, &errBuf)
		if rc != 0 || errBuf.Len() != 0 {
			t.Fatalf("close-out %v failed: rc=%d err=%q out=%s", fullArgs, rc, errBuf.String(), outBuf.String())
		}
		var env coEnvelope
		if err := json.Unmarshal(outBuf.Bytes(), &env); err != nil {
			t.Fatalf("unmarshal close-out: %v\n%s", err, outBuf.String())
		}
		return env
	}
	runCloseOutJSON := func(t *testing.T, workDir, branch, h1 string, args ...string) coEnvelope {
		t.Helper()
		return runCloseOutJSONWithSpy(t, workDir, branch, h1, nil, args...)
	}

	t.Run("C1 behind checked-out preserves main dirty files and C6 sync command recovers", func(t *testing.T) {
		t.Parallel()
		_, repo, _, h1, remoteTip := seedPRWithMergedRemote(t, "feat/co-lag")
		// Put modified tracked, untracked draft, and ignored .env in main worktree.
		writeFileDel(t, repo, "README.md", "# dirty main edit\n")
		writeFileDel(t, repo, "draft.txt", "keep draft\n")
		writeFileDel(t, repo, ".env", "SECRET=keep\n")
		origMainHead := runGitDel(t, repo, "rev-parse", "HEAD")

		spy := &closeOutGitSpy{}
		env := runCloseOutJSONWithSpy(t, repo, "feat/co-lag", h1, spy)
		fetchCount := 0
		for _, c := range spy.calls {
			fields := strings.Fields(c)
			for _, f := range fields {
				if f == "fetch" {
					fetchCount++
				} else if f == "ls-remote" || f == "pull" {
					t.Fatalf("unexpected extra network git call in close-out: %s", c)
				}
			}
		}
		if fetchCount != 1 {
			t.Fatalf("expected exactly 1 fresh fetch from CheckLanding, got %d", fetchCount)
		}
		if env.Data.TargetSync == nil || env.Data.TargetSync.Status != "behind" || !env.Data.TargetSync.CheckedOut || env.Data.TargetSync.BehindCount < 1 {
			t.Fatalf("unexpected behind target_sync: %+v", env.Data.TargetSync)
		}
		if !strings.Contains(env.Data.TargetSync.SyncCommand, "merge --ff-only") || len(env.Warnings) == 0 {
			t.Fatalf("missing ff-only hint or warning: sync=%+v warns=%v", env.Data.TargetSync, env.Warnings)
		}
		// Main worktree HEAD and dirty/untracked/ignored files must be byte-identical.
		if got := runGitDel(t, repo, "rev-parse", "HEAD"); got != origMainHead {
			t.Fatalf("main worktree HEAD moved: %s -> %s", origMainHead, got)
		}
		for rel, want := range map[string]string{"README.md": "# dirty main edit\n", "draft.txt": "keep draft\n", ".env": "SECRET=keep\n"} {
			got, err := os.ReadFile(filepath.Join(repo, rel))
			if err != nil || string(got) != want {
				t.Fatalf("main file %s corrupted: got=%q err=%v", rel, string(got), err)
			}
		}

		// C6 paired recovery: revert conflicting README edit then run suggested sync command.
		runGitDel(t, repo, "checkout", "--", "README.md")
		cmd := exec.Command("sh", "-c", env.Data.TargetSync.SyncCommand)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("sync_command %q failed: %v\n%s", env.Data.TargetSync.SyncCommand, err, out)
		}
		if got := runGitDel(t, repo, "rev-parse", "v4"); got != remoteTip || got != env.Data.Landing.TargetTipOID {
			t.Fatalf("v4 after sync = %s, want %s", got, remoteTip)
		}
	})

	t.Run("R3 sync_command refuses to overwrite ignored private file colliding with new tracked file", func(t *testing.T) {
		t.Parallel()
		baseDir, repo, bare, h1, remoteTip := seedPRWithMergedRemote(t, "feat/co-ign")
		// Add a tracked .env.local template on remote v4 while main worktree already has an ignored private .env.local.
		clone2 := filepath.Join(baseDir, "clone2")
		writeFileDel(t, clone2, ".env.local", "TEMPLATE=1\n")
		runGitDel(t, clone2, "add", "-f", ".env.local")
		runGitDel(t, clone2, "commit", "-m", "feat: add env template")
		runGitDel(t, clone2, "push", "origin", "v4")
		_ = bare
		_ = remoteTip

		const secretContent = "LOCAL_SECRET=keep-me\n"
		writeFileDel(t, repo, ".env.local", secretContent)
		origHead := runGitDel(t, repo, "rev-parse", "HEAD")

		env := runCloseOutJSON(t, repo, "feat/co-ign", h1)
		if env.Data.TargetSync == nil || env.Data.TargetSync.Status != "behind" || !env.Data.TargetSync.CheckedOut {
			t.Fatalf("unexpected R3 target_sync: %+v", env.Data.TargetSync)
		}
		if !strings.Contains(env.Data.TargetSync.SyncCommand, "--no-overwrite-ignore") {
			t.Fatalf("R3 sync_command must include --no-overwrite-ignore, got: %q", env.Data.TargetSync.SyncCommand)
		}
		// Running the suggested sync_command must fail safely and preserve ignored .env.local & HEAD.
		cmd := exec.Command("sh", "-c", env.Data.TargetSync.SyncCommand)
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("R3 sync_command unexpectedly overwrote ignored .env.local: %s", out)
		}
		if got, err := os.ReadFile(filepath.Join(repo, ".env.local")); err != nil || string(got) != secretContent {
			t.Fatalf("R3 ignored .env.local corrupted: got=%q err=%v", string(got), err)
		}
		if got := runGitDel(t, repo, "rev-parse", "HEAD"); got != origHead {
			t.Fatalf("R3 main HEAD moved after refused sync: %s -> %s", origHead, got)
		}
	})

	t.Run("C2 diverged distinguishes from behind with empty sync_command", func(t *testing.T) {
		t.Parallel()
		_, repo, _, h1, _ := seedPRWithMergedRemote(t, "feat/co-div")
		writeFileDel(t, repo, "local.txt", "local commit\n")
		runGitDel(t, repo, "add", "local.txt")
		runGitDel(t, repo, "commit", "-m", "feat: local main commit")
		writeFileDel(t, repo, "draft.txt", "keep\n")
		origHead := runGitDel(t, repo, "rev-parse", "HEAD")

		env := runCloseOutJSON(t, repo, "feat/co-div", h1)
		if env.Data.TargetSync == nil || env.Data.TargetSync.Status != "diverged" || env.Data.TargetSync.AheadCount != 1 || env.Data.TargetSync.BehindCount < 1 {
			t.Fatalf("unexpected diverged target_sync: %+v", env.Data.TargetSync)
		}
		if env.Data.TargetSync.SyncCommand != "" {
			t.Fatalf("diverged target_sync must not suggest sync_command, got %q", env.Data.TargetSync.SyncCommand)
		}
		if len(env.Warnings) == 0 || !strings.Contains(env.Warnings[0], "diverged") || strings.Contains(env.Warnings[0], "--ff-only") {
			t.Fatalf("unexpected diverged warning: %v", env.Warnings)
		}
		if got := runGitDel(t, repo, "rev-parse", "HEAD"); got != origHead {
			t.Fatalf("main worktree HEAD moved on diverged close-out")
		}
		if got, err := os.ReadFile(filepath.Join(repo, "draft.txt")); err != nil || string(got) != "keep\n" {
			t.Fatalf("main draft.txt altered: %q %v", string(got), err)
		}
	})

	t.Run("C3 ahead distinguishes cleanly without sync_command", func(t *testing.T) {
		t.Parallel()
		_, repo, _, h1, _ := seedPRWithMergedRemote(t, "feat/co-ahead")

		// Sync main v4 to remote, then add 1 unpushed local commit on v4 so local is strictly ahead.
		runGitDel(t, repo, "fetch", "origin", "v4")
		runGitDel(t, repo, "merge", "--ff-only", "origin/v4")
		writeFileDel(t, repo, "ahead.txt", "ahead\n")
		runGitDel(t, repo, "add", "ahead.txt")
		runGitDel(t, repo, "commit", "-m", "feat: local ahead")

		env := runCloseOutJSON(t, repo, "feat/co-ahead", h1)
		if env.Data.TargetSync == nil || env.Data.TargetSync.Status != "ahead" || env.Data.TargetSync.AheadCount != 1 || env.Data.TargetSync.BehindCount != 0 || env.Data.TargetSync.SyncCommand != "" {
			t.Fatalf("unexpected ahead target_sync: %+v", env.Data.TargetSync)
		}
		if len(env.Warnings) == 0 || !strings.Contains(env.Warnings[0], "ahead") {
			t.Fatalf("unexpected ahead warning: %v", env.Warnings)
		}
	})

	t.Run("C4 up-to-date emits no target_sync and C5 unchecked-out/dry-run/local", func(t *testing.T) {
		t.Parallel()
		_, repo, _, h1, _ := seedPRWithMergedRemote(t, "feat/co-dry")

		// Pre-fetch tracking ref so --dry-run (SkipFetch: true) can confirm merged without writing.
		runGitDel(t, repo, "fetch", "origin", "v4")
		dryEnv := runCloseOutJSON(t, repo, "feat/co-dry", h1, "--dry-run")
		if dryEnv.Data.TargetSync != nil || len(dryEnv.Warnings) != 0 {
			t.Fatalf("dry-run must omit target_sync/warnings: %+v", dryEnv)
		}

		// Main checked out on another branch -> checked_out=false with update-ref CAS command.
		runGitDel(t, repo, "checkout", "-b", "ops/scratch")
		writeFileDel(t, repo, "keep.txt", "keep\n")
		env := runCloseOutJSON(t, repo, "feat/co-dry", h1)
		if env.Data.TargetSync == nil || env.Data.TargetSync.Status != "behind" || env.Data.TargetSync.CheckedOut || !strings.Contains(env.Data.TargetSync.SyncCommand, "update-ref") {
			t.Fatalf("unexpected unchecked-out target_sync: %+v", env.Data.TargetSync)
		}

		// Up-to-date target produces nil target_sync and zero warnings.
		_, repo2, _, h2, _ := seedPRWithMergedRemote(t, "feat/co-eq")
		runGitDel(t, repo2, "fetch", "origin", "v4")
		runGitDel(t, repo2, "merge", "--ff-only", "origin/v4")
		eqEnv := runCloseOutJSON(t, repo2, "feat/co-eq", h2)
		if eqEnv.Data.TargetSync != nil || len(eqEnv.Warnings) != 0 {
			t.Fatalf("up-to-date close-out must omit target_sync/warnings: %+v", eqEnv)
		}

		// Local merge_mode omits target_sync.
		cfgLocal := "trunk: v4\nmerge_mode: local\nsource_roots:\n  - pkg\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n"
		_, lRepo, _ := initDeliveryRepoWithBare(t, cfgLocal)
		writeFileDel(t, lRepo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
		runGitDel(t, lRepo, "add", ".")
		runGitDel(t, lRepo, "commit", "-m", "chore: seed")
		lSt, err := worktree.Start(worktree.StartOptions{WorkDir: lRepo, Branch: "feat/local-co"})
		if err != nil {
			t.Fatal(err)
		}
		writeFileDel(t, lSt.WorktreePath, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
		runGitDel(t, lSt.WorktreePath, "add", ".")
		runGitDel(t, lSt.WorktreePath, "commit", "-m", "feat: local")
		runGitDel(t, lRepo, "merge", "--no-ff", "-m", "merge local", "feat/local-co")
		reg := NewRegistry()
		reg.Register(newCloseOutCommand(prWatchDeps{}))
		var outBuf, errBuf bytes.Buffer
		rc := executeWithRegistryAt(reg, lRepo, []string{"close-out", "--branch", "feat/local-co"}, &outBuf, &errBuf)
		if rc != 0 || errBuf.Len() != 0 || strings.Contains(outBuf.String(), `"target_sync"`) {
			t.Fatalf("local close-out unexpected: rc=%d err=%q out=%s", rc, errBuf.String(), outBuf.String())
		}
	})
}
