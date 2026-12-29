package pr_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/pr"
	"github.com/no7mks/mdf/internal/testutil"
)

func runGitPR(t *testing.T, dir string, args ...string) string {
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

func appendGitConfigPR(t *testing.T, cfgPath, extra string) {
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

func initTempRepoWithBareRemote(t *testing.T) (repoDir, bareDir string) {
	t.Helper()
	base := t.TempDir()
	bareDir = filepath.Join(base, "origin.git")
	repoDir = filepath.Join(base, "repo")
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitPR(t, bareDir, "init", "--bare", "-b", "v4")
	appendGitConfigPR(t, filepath.Join(bareDir, "config"), "\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n")

	runGitPR(t, repoDir, "init", "-b", "v4")
	appendGitConfigPR(t, filepath.Join(repoDir, ".git", "config"),
		"\n[user]\n\tname = MDF Test\n\temail = mdf@example.com\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n[remote \"origin\"]\n\turl = "+bareDir+"\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitPR(t, repoDir, "add", ".")
	runGitPR(t, repoDir, "commit", "-m", "chore: init")
	runGitPR(t, repoDir, "push", "-u", "origin", "v4")
	return repoDir, bareDir
}

func TestCheckLandingP5P5bP6N6N7N13(t *testing.T) {
	t.Parallel()
	t.Run("P5 parallel PR lands first then --no-ff merge confirmed via fresh fetch", func(t *testing.T) {
		t.Parallel()
		repo, bare := initTempRepoWithBareRemote(t)
		baseOID := runGitPR(t, repo, "rev-parse", "HEAD")

		// Create delivery branch feat/a.
		runGitPR(t, repo, "checkout", "-b", "feat/a")
		if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, repo, "add", ".")
		runGitPR(t, repo, "commit", "-m", "feat: a")
		localHead := runGitPR(t, repo, "rev-parse", "HEAD")
		runGitPR(t, repo, "push", "origin", "feat/a")

		// Simulate parallel PR landing on remote v4 first, then merging feat/a with --no-ff in a separate clone.
		other := filepath.Join(t.TempDir(), "other")
		runGitPR(t, filepath.Dir(other), "clone", bare, other)
		runGitPR(t, other, "config", "--local", "gc.auto", "0")
		runGitPR(t, other, "config", "--local", "maintenance.auto", "false")
		if err := os.WriteFile(filepath.Join(other, "parallel.txt"), []byte("p\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, other, "add", ".")
		runGitPR(t, other, "commit", "-m", "feat: parallel")
		runGitPR(t, other, "merge", "--no-ff", "-m", "merge feat/a", "origin/feat/a")
		runGitPR(t, other, "push", "origin", "v4")

		// Dry-run SkipFetch=true must NOT touch .git/**.
		beforeDry := testutil.SnapshotDir(t, repo)
		drySt, err := pr.CheckLanding(context.Background(), pr.CheckLandingOptions{
			WorkDir:      repo,
			MergeMode:    "pr",
			Branch:       "feat/a",
			TargetRef:    "v4",
			LocalHeadOID: localHead,
			InitialBase:  baseOID,
			SkipFetch:    true,
		})
		if err != nil {
			t.Fatalf("pr.CheckLanding(dry) err: %v", err)
		}
		if drySt.Merged || !drySt.FetchSkipped {
			t.Fatalf("expected unmerged dry-run with FetchSkipped=true, got %+v", drySt)
		}
		testutil.AssertRepoUnchanged(t, repo, beforeDry)

		// Formal fresh fetch confirms pr.LandingMerge + HasTargetMergeParent (NB4).
		st, err := pr.CheckLanding(context.Background(), pr.CheckLandingOptions{
			WorkDir:      repo,
			MergeMode:    "pr",
			Branch:       "feat/a",
			TargetRef:    "v4",
			LocalHeadOID: localHead,
			InitialBase:  baseOID,
			SkipFetch:    false,
		})
		if err != nil {
			t.Fatalf("pr.CheckLanding(formal) err: %v", err)
		}
		if !st.Merged || st.Mode != pr.LandingMerge || !st.HasTargetMergeParent || st.MergeCommitSHA == "" {
			t.Fatalf("unexpected P5 landing: %+v", st)
		}
	})

	t.Run("P5b pr mode FF manual merge without cache and local mode L1-L3c exhaustive table", func(t *testing.T) {
		t.Parallel()
		repo, _ := initTempRepoWithBareRemote(t)
		baseOID := runGitPR(t, repo, "rev-parse", "HEAD")

		// L2: zero-commit branch with InitialBase == LocalHeadOID.
		runGitPR(t, repo, "checkout", "-b", "feat/zero")
		stL2, err := pr.CheckLanding(context.Background(), pr.CheckLandingOptions{
			WorkDir:      repo,
			MergeMode:    "local",
			Branch:       "feat/zero",
			TargetRef:    "v4",
			LocalHeadOID: baseOID,
			InitialBase:  baseOID,
		})
		if err != nil || stL2.Merged || !stL2.ZeroCommitBranch {
			t.Fatalf("L2 expected ZeroCommitBranch=true Merged=false, got %+v err=%v", stL2, err)
		}

		// L1: unmerged commit.
		if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, repo, "add", ".")
		runGitPR(t, repo, "commit", "-m", "feat: f")
		h1 := runGitPR(t, repo, "rev-parse", "HEAD")
		stL1, err := pr.CheckLanding(context.Background(), pr.CheckLandingOptions{
			WorkDir:      repo,
			MergeMode:    "local",
			Branch:       "feat/zero",
			TargetRef:    "v4",
			LocalHeadOID: h1,
			InitialBase:  baseOID,
		})
		if err != nil || stL1.Merged || stL1.Mode != pr.LandingNone {
			t.Fatalf("L1 expected Merged=false, got %+v err=%v", stL1, err)
		}

		// Fast-forward merge into v4 + push -> tests pr mode FF without cache + local L3b & L3c (H == target_tip and H != target_tip).
		runGitPR(t, repo, "checkout", "v4")
		runGitPR(t, repo, "merge", "--ff-only", "feat/zero")
		runGitPR(t, repo, "push", "origin", "v4")

		// pr mode FF with absent cache (InitialBase == "") and Pull == nil.
		stPRFF, err := pr.CheckLanding(context.Background(), pr.CheckLandingOptions{
			WorkDir:      repo,
			MergeMode:    "pr",
			Branch:       "feat/zero",
			TargetRef:    "v4",
			LocalHeadOID: h1,
			InitialBase:  "",
			SkipFetch:    false,
		})
		if err != nil || !stPRFF.Merged || stPRFF.Mode != pr.LandingMerge || stPRFF.MergeCommitSHA != "" {
			t.Fatalf("P5b pr FF without cache = %+v err=%v", stPRFF, err)
		}

		// local L3b (InitialBase != "", H == target_tip).
		stL3b, err := pr.CheckLanding(context.Background(), pr.CheckLandingOptions{
			WorkDir:      repo,
			MergeMode:    "local",
			Branch:       "feat/zero",
			TargetRef:    "v4",
			LocalHeadOID: h1,
			InitialBase:  baseOID,
		})
		if err != nil || !stL3b.Merged || stL3b.Mode != pr.LandingLocal {
			t.Fatalf("L3b = %+v err=%v", stL3b, err)
		}

		// Advance v4 further -> local L3c (InitialBase == "", H != target_tip).
		if err := os.WriteFile(filepath.Join(repo, "next.txt"), []byte("2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, repo, "add", ".")
		runGitPR(t, repo, "commit", "-m", "chore: advance v4")
		stL3c, err := pr.CheckLanding(context.Background(), pr.CheckLandingOptions{
			WorkDir:      repo,
			MergeMode:    "local",
			Branch:       "feat/zero",
			TargetRef:    "v4",
			LocalHeadOID: h1,
			InitialBase:  "",
		})
		if err != nil || !stL3c.Merged || stL3c.Mode != pr.LandingLocal {
			t.Fatalf("L3c (H != target_tip, no cache) = %+v err=%v", stL3c, err)
		}

		// local L3a (--no-ff merge with HasTargetMergeParent == true).
		runGitPR(t, repo, "checkout", "-b", "feat/noff")
		if err := os.WriteFile(filepath.Join(repo, "noff.txt"), []byte("3\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, repo, "add", ".")
		runGitPR(t, repo, "commit", "-m", "feat: noff")
		hNoff := runGitPR(t, repo, "rev-parse", "HEAD")
		runGitPR(t, repo, "checkout", "v4")
		runGitPR(t, repo, "merge", "--no-ff", "-m", "merge noff", "feat/noff")
		stL3a, err := pr.CheckLanding(context.Background(), pr.CheckLandingOptions{
			WorkDir:      repo,
			MergeMode:    "local",
			Branch:       "feat/noff",
			TargetRef:    "v4",
			LocalHeadOID: hNoff,
			InitialBase:  "",
		})
		if err != nil || !stL3a.Merged || stL3a.Mode != pr.LandingLocal || !stL3a.HasTargetMergeParent || stL3a.MergeCommitSHA == "" {
			t.Fatalf("L3a = %+v err=%v", stL3a, err)
		}
	})

	t.Run("P6 Squash/Rebase 3-condition confirmation + N6 unpushed H2 + N7 closed unmerged & fork", func(t *testing.T) {
		t.Parallel()
		repo, bare := initTempRepoWithBareRemote(t)
		runGitPR(t, repo, "checkout", "-b", "feat/squash")
		if err := os.WriteFile(filepath.Join(repo, "sq.txt"), []byte("sq1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, repo, "add", ".")
		runGitPR(t, repo, "commit", "-m", "feat: sq1")
		h1 := runGitPR(t, repo, "rev-parse", "HEAD")

		// Simulate remote squash commit S on origin/v4 (h1 is NOT ancestor of S!).
		other := filepath.Join(t.TempDir(), "other")
		runGitPR(t, filepath.Dir(other), "clone", bare, other)
		runGitPR(t, other, "config", "--local", "gc.auto", "0")
		runGitPR(t, other, "config", "--local", "maintenance.auto", "false")
		if err := os.WriteFile(filepath.Join(other, "sq.txt"), []byte("sq1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, other, "add", ".")
		runGitPR(t, other, "commit", "-m", "feat: sq1 (#10)")
		squashSHA := runGitPR(t, other, "rev-parse", "HEAD")
		runGitPR(t, other, "push", "origin", "v4")

		// P6: all 3 conditions met -> pr.LandingSquashOrRebase.
		cliMerged := &fakeClient{resolveFn: func(string, int) (forge.PullRequest, error) {
			return forge.PullRequest{
				Number: 10, State: "closed", Merged: true, SameRepo: true,
				HeadRef: "feat/squash", BaseRef: "v4", HeadSHA: h1, MergeCommitSHA: squashSHA,
			}, nil
		}}
		st, err := pr.CheckLanding(context.Background(), pr.CheckLandingOptions{
			WorkDir: repo, MergeMode: "pr", Branch: "feat/squash", TargetRef: "v4",
			LocalHeadOID: h1, Client: cliMerged,
		})
		if err != nil || !st.Merged || st.Mode != pr.LandingSquashOrRebase || st.MergeCommitSHA != squashSHA {
			t.Fatalf("P6 squash landing = %+v err=%v", st, err)
		}

		// N7: closed without merge (even with speculative merge_commit_sha) -> Merged=false, ClosedUnmerged=true.
		cliClosed := &fakeClient{resolveFn: func(string, int) (forge.PullRequest, error) {
			return forge.PullRequest{
				Number: 10, State: "closed", Merged: false, SameRepo: true,
				HeadRef: "feat/squash", BaseRef: "v4", HeadSHA: h1, MergeCommitSHA: squashSHA,
			}, nil
		}}
		stClosed, err := pr.CheckLanding(context.Background(), pr.CheckLandingOptions{
			WorkDir: repo, MergeMode: "pr", Branch: "feat/squash", TargetRef: "v4",
			LocalHeadOID: h1, Client: cliClosed,
		})
		if err != nil || stClosed.Merged || !stClosed.ClosedUnmerged {
			t.Fatalf("N7 closed unmerged = %+v err=%v", stClosed, err)
		}

		// N7: cross-repo fork PR -> ignored (implicit) or ErrForgeResponse (explicit --pr).
		cliFork := &fakeClient{resolveFn: func(string, int) (forge.PullRequest, error) {
			return forge.PullRequest{
				Number: 10, State: "closed", Merged: true, SameRepo: false,
				HeadRef: "feat/squash", BaseRef: "v4", HeadSHA: h1, MergeCommitSHA: squashSHA,
			}, nil
		}}
		stFork, err := pr.CheckLanding(context.Background(), pr.CheckLandingOptions{
			WorkDir: repo, MergeMode: "pr", Branch: "feat/squash", TargetRef: "v4",
			LocalHeadOID: h1, Client: cliFork,
		})
		if err != nil || stFork.Merged {
			t.Fatalf("N7 fork implicit should not confirm merge, got %+v err=%v", stFork, err)
		}
		_, err = pr.CheckLanding(context.Background(), pr.CheckLandingOptions{
			WorkDir: repo, MergeMode: "pr", Branch: "feat/squash", TargetRef: "v4",
			LocalHeadOID: h1, PRNumber: 10, Client: cliFork,
		})
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)

		// N6: local unpushed commit H2 ahead of merged PR H1 -> UnpushedAheadOfPR=true, Merged=false.
		if err := os.WriteFile(filepath.Join(repo, "sq.txt"), []byte("sq2-unpushed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, repo, "add", ".")
		runGitPR(t, repo, "commit", "-m", "feat: sq2 unpushed")
		h2 := runGitPR(t, repo, "rev-parse", "HEAD")
		stN6, err := pr.CheckLanding(context.Background(), pr.CheckLandingOptions{
			WorkDir: repo, MergeMode: "pr", Branch: "feat/squash", TargetRef: "v4",
			LocalHeadOID: h2, Client: cliMerged,
		})
		if err != nil || stN6.Merged || !stN6.UnpushedAheadOfPR {
			t.Fatalf("N6 unpushed H2 = %+v err=%v", stN6, err)
		}
	})

	t.Run("N13 shallow history truncation returns ERR_SHALLOW_HISTORY and recovers after unshallow", func(t *testing.T) {
		t.Parallel()
		repo, bare := initTempRepoWithBareRemote(t)
		runGitPR(t, repo, "checkout", "-b", "feat/sh")
		if err := os.WriteFile(filepath.Join(repo, "s.txt"), []byte("1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, repo, "add", ".")
		runGitPR(t, repo, "commit", "-m", "feat: s")
		h1 := runGitPR(t, repo, "rev-parse", "HEAD")
		runGitPR(t, repo, "push", "origin", "feat/sh")

		// Merge feat/sh into v4 and add 2 commits so depth=1 shallow clone of v4 cannot reach h1!
		runGitPR(t, repo, "checkout", "v4")
		runGitPR(t, repo, "merge", "--no-ff", "-m", "merge sh", "feat/sh")
		mergeSHA := runGitPR(t, repo, "rev-parse", "HEAD")
		for _, fn := range []string{"x1.txt", "x2.txt"} {
			_ = os.WriteFile(filepath.Join(repo, fn), []byte(fn), 0o644)
			runGitPR(t, repo, "add", ".")
			runGitPR(t, repo, "commit", "-m", "advance "+fn)
		}
		runGitPR(t, repo, "push", "origin", "v4")

		shallowDir := filepath.Join(t.TempDir(), "shallow")
		runGitPR(t, filepath.Dir(shallowDir), "clone", "--depth=1", "--no-single-branch", "file://"+bare, shallowDir)
		runGitPR(t, shallowDir, "checkout", "feat/sh")
		runGitPR(t, shallowDir, "config", "--local", "gc.auto", "0")
		runGitPR(t, shallowDir, "config", "--local", "maintenance.auto", "false")

		cli := &fakeClient{resolveFn: func(string, int) (forge.PullRequest, error) {
			return forge.PullRequest{
				Number: 7, State: "closed", Merged: true, SameRepo: true,
				HeadRef: "feat/sh", BaseRef: "v4", HeadSHA: h1, MergeCommitSHA: mergeSHA,
			}, nil
		}}
		_, err := pr.CheckLanding(context.Background(), pr.CheckLandingOptions{
			WorkDir: shallowDir, MergeMode: "pr", Branch: "feat/sh", TargetRef: "v4",
			LocalHeadOID: h1, IsShallow: true, Client: cli,
		})
		testutil.AssertErrCode(t, err, errcode.ErrShallowHistory)

		// Recover with --unshallow.
		runGitPR(t, shallowDir, "fetch", "--unshallow")
		st, err := pr.CheckLanding(context.Background(), pr.CheckLandingOptions{
			WorkDir: shallowDir, MergeMode: "pr", Branch: "feat/sh", TargetRef: "v4",
			LocalHeadOID: h1, IsShallow: false, Client: cli,
		})
		if err != nil || !st.Merged {
			t.Fatalf("expected merged after unshallow, got %+v err=%v", st, err)
		}
	})
}

func TestSubmitMergeAndCleanRemoteBranch(t *testing.T) {
	t.Parallel()
	t.Run("Submit NB5 checks PR before push, guards Draft+--wait-merge, creates/reuses/updates, and rejects non-FF", func(t *testing.T) {
		t.Parallel()
		repo, bare := initTempRepoWithBareRemote(t)
		runGitPR(t, repo, "checkout", "-b", "feat/sub")
		if err := os.WriteFile(filepath.Join(repo, "sub.txt"), []byte("1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, repo, "add", ".")
		runGitPR(t, repo, "commit", "-m", "feat(sub): initial")
		h1 := runGitPR(t, repo, "rev-parse", "HEAD")

		// NB5: existing open PR targeting support/1.0 instead of v4 -> ErrDeliveryBlocked BEFORE push!
		cliWrongBase := &fakeClient{resolveFn: func(string, int) (forge.PullRequest, error) {
			return forge.PullRequest{Number: 9, State: "open", SameRepo: true, HeadRef: "feat/sub", BaseRef: "support/1.0", HeadSHA: h1}, nil
		}}
		beforeBare := testutil.SnapshotDir(t, bare)
		_, err := pr.Submit(context.Background(), cliWrongBase, pr.SubmitOptions{
			WorkDir: repo, Branch: "feat/sub", Base: "v4", LocalHeadOID: h1, NoWatch: true,
		})
		testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
		testutil.AssertRepoUnchanged(t, bare, beforeBare)

		// Draft + --wait-merge -> ErrDeliveryBlocked BEFORE push.
		cliNotFound := &fakeClient{
			resolveFn: func(string, int) (forge.PullRequest, error) {
				return forge.PullRequest{}, errcode.New(errcode.ErrForgeNotFound, "none")
			},
		}
		_, err = pr.Submit(context.Background(), cliNotFound, pr.SubmitOptions{
			WorkDir: repo, Branch: "feat/sub", Base: "v4", LocalHeadOID: h1, Draft: true, WaitMerge: true,
		})
		testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
		testutil.AssertRepoUnchanged(t, bare, beforeBare)

		// Create PR with non-closing Ref #115.
		var createdIn forge.CreatePRInput
		cliCreate := &fakeClient{
			resolveFn: func(string, int) (forge.PullRequest, error) {
				return forge.PullRequest{}, errcode.New(errcode.ErrForgeNotFound, "none")
			},
			createFn: func(in forge.CreatePRInput) (forge.PullRequest, error) {
				createdIn = in
				return forge.PullRequest{Number: 15, State: "open", SameRepo: true, HeadRef: in.Head, BaseRef: in.Base, HeadSHA: h1, Title: in.Title, Body: in.Body}, nil
			},
		}
		res, err := pr.Submit(context.Background(), cliCreate, pr.SubmitOptions{
			WorkDir: repo, Branch: "feat/sub", Base: "v4", LocalHeadOID: h1, IssueRef: "#115", NoWatch: true,
		})
		if err != nil || res.Action != "created" || !res.Pushed || !strings.Contains(createdIn.Body, "Ref #115") {
			t.Fatalf("Submit create = %+v createdIn=%+v err=%v", res, createdIn, err)
		}

		// Idempotent reuse and explicit title update.
		cliReuse := &fakeClient{
			resolveFn: func(string, int) (forge.PullRequest, error) {
				return forge.PullRequest{Number: 15, State: "open", SameRepo: true, HeadRef: "feat/sub", BaseRef: "v4", HeadSHA: h1, Title: createdIn.Title}, nil
			},
			updateFn: func(num int, in forge.UpdatePRInput) (forge.PullRequest, error) {
				return forge.PullRequest{Number: num, State: "open", SameRepo: true, HeadRef: "feat/sub", BaseRef: "v4", HeadSHA: h1, Title: *in.Title}, nil
			},
		}
		resReuse, err := pr.Submit(context.Background(), cliReuse, pr.SubmitOptions{
			WorkDir: repo, Branch: "feat/sub", Base: "v4", LocalHeadOID: h1, NoWatch: true,
		})
		if err != nil || resReuse.Action != "reused" || cliReuse.updateN != 0 {
			t.Fatalf("Submit reuse = %+v updateN=%d err=%v", resReuse, cliReuse.updateN, err)
		}
		resUpd, err := pr.Submit(context.Background(), cliReuse, pr.SubmitOptions{
			WorkDir: repo, Branch: "feat/sub", Base: "v4", LocalHeadOID: h1, Title: "new title", ExplicitTitle: true, NoWatch: true,
		})
		if err != nil || resUpd.Action != "updated" || cliReuse.updateN != 1 {
			t.Fatalf("Submit update = %+v updateN=%d err=%v", resUpd, cliReuse.updateN, err)
		}
	})

	t.Run("Merge N16 6 identity and Draft guards + local --no-ff + N9 conflict abort", func(t *testing.T) {
		t.Parallel()
		repo, bare := initTempRepoWithBareRemote(t)
		runGitPR(t, repo, "checkout", "-b", "feat/m16")
		if err := os.WriteFile(filepath.Join(repo, "m.txt"), []byte("1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, repo, "add", ".")
		runGitPR(t, repo, "commit", "-m", "feat: m16")
		h1 := runGitPR(t, repo, "rev-parse", "HEAD")

		// N16: All 6 guard failures -> 0 calls to MergePR!
		badPRs := []struct {
			name string
			pr   forge.PullRequest
			want errcode.Code
		}{
			{"cross-repo fork", forge.PullRequest{Number: 12, State: "open", SameRepo: false, BaseRef: "v4", HeadRef: "feat/m16", HeadSHA: h1}, errcode.ErrForgeResponse},
			{"closed", forge.PullRequest{Number: 12, State: "closed", SameRepo: true, BaseRef: "v4", HeadRef: "feat/m16", HeadSHA: h1}, errcode.ErrDeliveryBlocked},
			{"draft", forge.PullRequest{Number: 12, State: "open", Draft: true, SameRepo: true, BaseRef: "v4", HeadRef: "feat/m16", HeadSHA: h1}, errcode.ErrDeliveryBlocked},
			{"wrong base", forge.PullRequest{Number: 12, State: "open", SameRepo: true, BaseRef: "support/1.0", HeadRef: "feat/m16", HeadSHA: h1}, errcode.ErrDeliveryBlocked},
			{"wrong head ref", forge.PullRequest{Number: 12, State: "open", SameRepo: true, BaseRef: "v4", HeadRef: "feat/other", HeadSHA: h1}, errcode.ErrDeliveryBlocked},
			{"wrong head sha", forge.PullRequest{Number: 12, State: "open", SameRepo: true, BaseRef: "v4", HeadRef: "feat/m16", HeadSHA: sha2}, errcode.ErrDeliveryBlocked},
		}
		for _, tc := range badPRs {
			cli := &fakeClient{resolveFn: func(string, int) (forge.PullRequest, error) { return tc.pr, nil }}
			_, err := pr.Merge(context.Background(), pr.MergeOptions{
				WorkDir: repo, MergeMode: "pr", Branch: "feat/m16", TargetRef: "v4", LocalHeadOID: h1, PRNumber: 12, Client: cli,
			})
			testutil.AssertErrCode(t, err, tc.want)
			if cli.mergeN != 0 {
				t.Fatalf("%s: expected 0 calls to MergePR, got %d", tc.name, cli.mergeN)
			}
		}

		// Local non-checked-out target merge uses commit-tree + CAS update-ref creating 2-parent merge commit!
		mRes, err := pr.Merge(context.Background(), pr.MergeOptions{
			WorkDir: repo, MergeMode: "local", Branch: "feat/m16", TargetRef: "v4", LocalHeadOID: h1,
		})
		if err != nil || !mRes.Merged || !mRes.Landing.HasTargetMergeParent {
			t.Fatalf("local commit-tree merge = %+v err=%v", mRes, err)
		}
		parents := strings.Fields(runGitPR(t, repo, "rev-list", "--parents", "-n", "1", "refs/heads/v4"))
		if len(parents) != 3 {
			t.Fatalf("expected 2-parent merge commit on v4, got %v", parents)
		}

		// N9: checked-out target conflict auto-aborts cleanly with zero MERGE_HEAD residue.
		_ = bare
		wtTarget := filepath.Join(t.TempDir(), "wt-v4")
		runGitPR(t, repo, "worktree", "add", wtTarget, "v4")
		if err := os.WriteFile(filepath.Join(wtTarget, "README.md"), []byte("# v4 side\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, wtTarget, "add", ".")
		runGitPR(t, wtTarget, "commit", "-m", "v4 conflict side")

		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# feat side\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, repo, "add", ".")
		runGitPR(t, repo, "commit", "-m", "feat conflict side")
		hConf := runGitPR(t, repo, "rev-parse", "HEAD")

		beforeTarget := testutil.SnapshotDir(t, wtTarget)
		_, err = pr.Merge(context.Background(), pr.MergeOptions{
			WorkDir: repo, MergeMode: "local", Branch: "feat/m16", TargetRef: "v4", LocalHeadOID: hConf,
		})
		testutil.AssertErrCode(t, err, errcode.ErrMergeConflict)
		testutil.AssertRepoUnchanged(t, wtTarget, beforeTarget)
	})

	t.Run("CleanRemoteBranch N3/N12 local skip, lease delete, already deleted, and stale-info rejection", func(t *testing.T) {
		t.Parallel()
		repo, bare := initTempRepoWithBareRemote(t)
		runGitPR(t, repo, "checkout", "-b", "feat/clean-rem")
		if err := os.WriteFile(filepath.Join(repo, "c.txt"), []byte("1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, repo, "add", ".")
		runGitPR(t, repo, "commit", "-m", "c1")
		h1 := runGitPR(t, repo, "rev-parse", "HEAD")
		runGitPR(t, repo, "push", "origin", "feat/clean-rem")

		// Local mode skips without network.
		sk, err := pr.CleanRemoteBranch(context.Background(), nil, repo, "local", "origin", "feat/clean-rem", h1)
		if err != nil || !sk.Skipped || sk.Removed {
			t.Fatalf("local mode CleanRemoteBranch = %+v err=%v", sk, err)
		}

		// Concurrent remote push advances origin/feat/clean-rem past h1 -> lease MUST fail with ErrDeliveryBlocked!
		other := filepath.Join(t.TempDir(), "other")
		runGitPR(t, filepath.Dir(other), "clone", "--branch", "feat/clean-rem", bare, other)
		runGitPR(t, other, "config", "--local", "gc.auto", "0")
		runGitPR(t, other, "config", "--local", "maintenance.auto", "false")
		if err := os.WriteFile(filepath.Join(other, "c.txt"), []byte("2-concurrent\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, other, "add", ".")
		runGitPR(t, other, "commit", "-m", "c2 concurrent")
		h2 := runGitPR(t, other, "rev-parse", "HEAD")
		runGitPR(t, other, "push", "origin", "feat/clean-rem")

		_, err = pr.CleanRemoteBranch(context.Background(), nil, repo, "pr", "origin", "feat/clean-rem", h1)
		testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
		// Verify remote branch still points to h2!
		if got := runGitPR(t, bare, "rev-parse", "refs/heads/feat/clean-rem"); got != h2 {
			t.Fatalf("remote branch was modified/deleted on lease conflict: got %q want %q", got, h2)
		}

		// With matching h2 lease -> deletes cleanly.
		del, err := pr.CleanRemoteBranch(context.Background(), nil, repo, "pr", "origin", "feat/clean-rem", h2)
		if err != nil || !del.Removed {
			t.Fatalf("CleanRemoteBranch matching lease = %+v err=%v", del, err)
		}
		// Second delete -> AlreadyDeleted=true idempotently.
		del2, err := pr.CleanRemoteBranch(context.Background(), nil, repo, "pr", "origin", "feat/clean-rem", h2)
		if err != nil || !del2.AlreadyDeleted {
			t.Fatalf("CleanRemoteBranch second call = %+v err=%v", del2, err)
		}
	})
}

func writeFilePR(t *testing.T, dir, rel, body string) string {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func initLocalMergePair(t *testing.T, gitignore string) (mainDir, featDir string) {
	t.Helper()
	base := t.TempDir()
	mainDir = filepath.Join(base, "main")
	featDir = filepath.Join(base, "feat")
	if err := os.MkdirAll(mainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitPR(t, mainDir, "init", "-b", "v4")
	appendGitConfigPR(t, filepath.Join(mainDir, ".git", "config"),
		"\n[user]\n\tname = MDF Test\n\temail = mdf@example.com\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n")
	writeFilePR(t, mainDir, ".gitignore", gitignore)
	writeFilePR(t, mainDir, "README.md", "# base\n")
	runGitPR(t, mainDir, "add", ".")
	runGitPR(t, mainDir, "commit", "-m", "chore: init")
	runGitPR(t, mainDir, "worktree", "add", "-b", "feat/x", featDir)
	return mainDir, featDir
}

type interceptExecRunner struct {
	base forge.OSExecRunner
	fn   func(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) (bool, forge.ExecResult, error)
}

func (r *interceptExecRunner) Run(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) (forge.ExecResult, error) {
	if handled, res, err := r.fn(ctx, dir, env, stdin, name, args...); handled {
		return res, err
	}
	return r.base.Run(ctx, dir, env, stdin, name, args...)
}

func TestMergeLocalOverwriteGuardAndRecovery(t *testing.T) {
	t.Parallel()
	type blockCase struct {
		name           string
		gitignore      string
		dirRenamesMode string // "", "true", "false"
		setupBase      func(t *testing.T, mainDir string)
		setupFeat      func(t *testing.T, featDir string)
		setupTarget    func(t *testing.T, mainDir string)
		sentinelRel    string
		sentinelBody   string
		recoverWantErr errcode.Code // "" means expect merge success
	}
	blockCases := []blockCase{
		{
			name:      "non_ff_ignored_env",
			gitignore: ".env\n",
			setupFeat: func(t *testing.T, f string) {
				writeFilePR(t, f, ".env", "from-feat\n")
				runGitPR(t, f, "add", "-f", ".env")
				runGitPR(t, f, "commit", "-m", "feat: env")
			},
			setupTarget: func(t *testing.T, m string) {
				writeFilePR(t, m, "base.txt", "b\n")
				runGitPR(t, m, "add", ".")
				runGitPR(t, m, "commit", "-m", "v4: base")
			},
			sentinelRel:  ".env",
			sentinelBody: "PERSONAL-SECRET\n",
		},
		{
			name:      "fwd_dir_rename_default",
			gitignore: "*.ignored\n",
			setupBase: func(t *testing.T, m string) {
				writeFilePR(t, m, "olddir/a.txt", "a\n")
				writeFilePR(t, m, "olddir/b.txt", "b\n")
			},
			setupFeat: func(t *testing.T, f string) {
				writeFilePR(t, f, "olddir/c.ignored", "from-feat\n")
				runGitPR(t, f, "add", "-f", ".")
				runGitPR(t, f, "commit", "-m", "feat: c")
			},
			setupTarget: func(t *testing.T, m string) {
				runGitPR(t, m, "mv", "olddir", "newdir")
				runGitPR(t, m, "commit", "-m", "v4: mv")
			},
			sentinelRel:    "newdir/c.ignored",
			sentinelBody:   "LOCAL-FWD\n",
			recoverWantErr: errcode.ErrMergeConflict,
		},
		{
			name:           "fwd_dir_rename_true",
			gitignore:      "*.ignored\n",
			dirRenamesMode: "true",
			setupBase: func(t *testing.T, m string) {
				writeFilePR(t, m, "olddir/a.txt", "a\n")
				writeFilePR(t, m, "olddir/b.txt", "b\n")
			},
			setupFeat: func(t *testing.T, f string) {
				writeFilePR(t, f, "olddir/c.ignored", "from-feat\n")
				runGitPR(t, f, "add", "-f", ".")
				runGitPR(t, f, "commit", "-m", "feat: c")
			},
			setupTarget: func(t *testing.T, m string) {
				runGitPR(t, m, "mv", "olddir", "newdir")
				runGitPR(t, m, "commit", "-m", "v4: mv")
			},
			sentinelRel:  "newdir/c.ignored",
			sentinelBody: "LOCAL-FWD-TRUE\n",
		},
		{
			name:      "rev_dir_rename_default",
			gitignore: "newdir/c.txt\n",
			setupBase: func(t *testing.T, m string) {
				writeFilePR(t, m, "olddir/a.txt", "a\n")
				writeFilePR(t, m, "olddir/b.txt", "b\n")
			},
			setupFeat: func(t *testing.T, f string) {
				runGitPR(t, f, "mv", "olddir", "newdir")
				runGitPR(t, f, "commit", "-m", "feat: mv")
			},
			setupTarget: func(t *testing.T, m string) {
				writeFilePR(t, m, "olddir/c.txt", "from-v4\n")
				runGitPR(t, m, "add", ".")
				runGitPR(t, m, "commit", "-m", "v4: c")
			},
			sentinelRel:    "newdir/c.txt",
			sentinelBody:   "LOCAL-REV\n",
			recoverWantErr: errcode.ErrMergeConflict,
		},
		{
			name:           "rev_dir_rename_true",
			gitignore:      "newdir/c.txt\n",
			dirRenamesMode: "true",
			setupBase: func(t *testing.T, m string) {
				writeFilePR(t, m, "olddir/a.txt", "a\n")
				writeFilePR(t, m, "olddir/b.txt", "b\n")
			},
			setupFeat: func(t *testing.T, f string) {
				runGitPR(t, f, "mv", "olddir", "newdir")
				runGitPR(t, f, "commit", "-m", "feat: mv")
			},
			setupTarget: func(t *testing.T, m string) {
				writeFilePR(t, m, "olddir/c.txt", "from-v4\n")
				runGitPR(t, m, "add", ".")
				runGitPR(t, m, "commit", "-m", "v4: c")
			},
			sentinelRel:  "newdir/c.txt",
			sentinelBody: "LOCAL-REV-TRUE\n",
		},
		{
			name:      "ignored_file_blocks_new_dir",
			gitignore: "foo\n",
			setupFeat: func(t *testing.T, f string) {
				writeFilePR(t, f, "foo/sub/bar.txt", "bar\n")
				runGitPR(t, f, "add", "-f", ".")
				runGitPR(t, f, "commit", "-m", "feat: foo/sub/bar")
			},
			sentinelRel:  "foo",
			sentinelBody: "IGNORED-FILE\n",
		},
		{
			name:      "case_sensitive_config_blocks_exact_ignored",
			gitignore: ".env\n",
			setupFeat: func(t *testing.T, f string) {
				writeFilePR(t, f, ".env", "from-feat\n")
				runGitPR(t, f, "add", "-f", ".env")
				runGitPR(t, f, "commit", "-m", "feat: env")
			},
			setupTarget: func(t *testing.T, m string) {
				runGitPR(t, m, "config", "--local", "core.ignorecase", "false")
			},
			sentinelRel:  ".env",
			sentinelBody: "EXACT-SECRET\n",
		},
		{
			name:      "ignored_inside_dir_replaced_by_file",
			gitignore: "*.env\n",
			setupBase: func(t *testing.T, m string) { writeFilePR(t, m, "dir/old.txt", "old\n") },
			setupFeat: func(t *testing.T, f string) {
				runGitPR(t, f, "rm", "dir/old.txt")
				writeFilePR(t, f, "dir", "file-dir\n")
				runGitPR(t, f, "add", "dir")
				runGitPR(t, f, "commit", "-m", "feat: dir file")
			},
			sentinelRel:  "dir/.env",
			sentinelBody: "DIR-SECRET\n",
		},
	}

	for _, tc := range blockCases {
		t.Run("block_"+tc.name, func(t *testing.T) {
			t.Parallel()
			mainDir, featDir := initLocalMergePair(t, tc.gitignore)
			if tc.dirRenamesMode != "" {
				runGitPR(t, mainDir, "config", "--local", "merge.directoryRenames", tc.dirRenamesMode)
			}
			if tc.setupBase != nil {
				tc.setupBase(t, mainDir)
				runGitPR(t, mainDir, "add", ".")
				runGitPR(t, mainDir, "commit", "-m", "chore: base files")
				runGitPR(t, featDir, "reset", "--hard", "refs/heads/v4")
			}
			tc.setupFeat(t, featDir)
			if tc.setupTarget != nil {
				tc.setupTarget(t, mainDir)
			}
			sentinelPath := writeFilePR(t, mainDir, tc.sentinelRel, tc.sentinelBody)
			headOID := runGitPR(t, featDir, "rev-parse", "HEAD")

			// #103: Exact error code + zero side effects across entire mainDir (including .git/**) + sentinel intact.
			before := testutil.SnapshotDir(t, mainDir)
			_, err := pr.Merge(context.Background(), pr.MergeOptions{
				WorkDir: featDir, MergeMode: "local", Branch: "feat/x", TargetRef: "v4", LocalHeadOID: headOID,
			})
			testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
			testutil.AssertRepoUnchanged(t, mainDir, before)
			got, readErr := os.ReadFile(sentinelPath)
			if readErr != nil || string(got) != tc.sentinelBody {
				t.Fatalf("sentinel altered: got=%q err=%v want=%q", string(got), readErr, tc.sentinelBody)
			}

			// Paired in-place recovery after removing sentinel.
			if err := os.Remove(sentinelPath); err != nil {
				t.Fatal(err)
			}
			res, err := pr.Merge(context.Background(), pr.MergeOptions{
				WorkDir: featDir, MergeMode: "local", Branch: "feat/x", TargetRef: "v4", LocalHeadOID: headOID,
			})
			if tc.recoverWantErr != "" {
				testutil.AssertErrCode(t, err, tc.recoverWantErr)
			} else if err != nil || !res.Merged {
				t.Fatalf("recovery merge failed: res=%+v err=%v", res, err)
			}
		})
	}

	t.Run("allow_unrelated_ignored_single_file_moves_glob_literal_rev_false_and_clean_dir_to_file", func(t *testing.T) {
		t.Parallel()
		// 1) Root + subdir single-file moves, unrelated .env, glob literal a[0].txt vs ignored a0.txt, clean tracked dir->file.
		mainDir, featDir := initLocalMergePair(t, ".env\na0.txt\ndocs/notes.md\ndocs/newfile.md\n")
		writeFilePR(t, mainDir, "pkg/README.md", "# pkg\n")
		writeFilePR(t, mainDir, "pkg/a.go", "package pkg\n")
		writeFilePR(t, mainDir, "docs/keep.md", "# keep\n")
		writeFilePR(t, mainDir, "dir/old.txt", "old\n")
		runGitPR(t, mainDir, "add", ".")
		runGitPR(t, mainDir, "commit", "-m", "chore: setup")
		runGitPR(t, featDir, "reset", "--hard", "refs/heads/v4")

		writeFilePR(t, featDir, "notes.md", "root-notes\n")
		writeFilePR(t, featDir, "pkg/newfile.md", "pkg-notes\n")
		writeFilePR(t, featDir, "a[0].txt", "glob-literal\n")
		runGitPR(t, featDir, "rm", "dir/old.txt")
		writeFilePR(t, featDir, "dir", "now-file\n")
		runGitPR(t, featDir, "add", ".")
		runGitPR(t, featDir, "commit", "-m", "feat: non-colliding changes")
		headOID := runGitPR(t, featDir, "rev-parse", "HEAD")

		runGitPR(t, mainDir, "mv", "README.md", "docs/README.md")
		runGitPR(t, mainDir, "mv", "pkg/README.md", "docs/pkg-README.md")
		runGitPR(t, mainDir, "commit", "-m", "v4: single file moves")

		sentinels := map[string]string{
			".env":            "KEEP-ENV\n",
			"a0.txt":          "KEEP-A0\n",
			"docs/notes.md":   "KEEP-ROOT\n",
			"docs/newfile.md": "KEEP-SUB\n",
		}
		for rel, body := range sentinels {
			writeFilePR(t, mainDir, rel, body)
		}

		res, err := pr.Merge(context.Background(), pr.MergeOptions{
			WorkDir: featDir, MergeMode: "local", Branch: "feat/x", TargetRef: "v4", LocalHeadOID: headOID,
		})
		if err != nil || !res.Merged {
			t.Fatalf("expected non-colliding local merge to succeed, got res=%+v err=%v", res, err)
		}
		for rel, want := range sentinels {
			got, rErr := os.ReadFile(filepath.Join(mainDir, filepath.FromSlash(rel)))
			if rErr != nil || string(got) != want {
				t.Fatalf("unrelated ignored %s altered: got=%q err=%v want=%q", rel, string(got), rErr, want)
			}
		}

		// 2) Reverse dir rename with merge.directoryRenames=false does not touch newdir/c.txt -> must succeed.
		m2, f2 := initLocalMergePair(t, "newdir/c.txt\n")
		runGitPR(t, m2, "config", "--local", "merge.directoryRenames", "false")
		writeFilePR(t, m2, "olddir/a.txt", "a\n")
		writeFilePR(t, m2, "olddir/b.txt", "b\n")
		runGitPR(t, m2, "add", ".")
		runGitPR(t, m2, "commit", "-m", "chore: olddir")
		runGitPR(t, f2, "reset", "--hard", "refs/heads/v4")
		runGitPR(t, f2, "mv", "olddir", "newdir")
		runGitPR(t, f2, "commit", "-m", "feat: mv")
		h2 := runGitPR(t, f2, "rev-parse", "HEAD")
		writeFilePR(t, m2, "olddir/c.txt", "from-v4\n")
		runGitPR(t, m2, "add", ".")
		runGitPR(t, m2, "commit", "-m", "v4: add c")
		s2 := writeFilePR(t, m2, "newdir/c.txt", "KEEP-REV-FALSE\n")
		res2, err2 := pr.Merge(context.Background(), pr.MergeOptions{
			WorkDir: f2, MergeMode: "local", Branch: "feat/x", TargetRef: "v4", LocalHeadOID: h2,
		})
		if err2 != nil || !res2.Merged {
			t.Fatalf("rev dir rename with directoryRenames=false failed: res=%+v err=%v", res2, err2)
		}
		if got, _ := os.ReadFile(s2); string(got) != "KEEP-REV-FALSE\n" {
			t.Fatalf("sentinel altered under directoryRenames=false: %q", string(got))
		}
	})
}

func TestMergeLocalAbortFailureReportingAndRecovery(t *testing.T) {
	t.Parallel()
	setupConflict := func(t *testing.T) (mainDir, featDir, headOID string) {
		t.Helper()
		mainDir, featDir = initLocalMergePair(t, ".env\n")
		writeFilePR(t, featDir, "README.md", "# feat conflict\n")
		runGitPR(t, featDir, "add", ".")
		runGitPR(t, featDir, "commit", "-m", "feat: conflict")
		headOID = runGitPR(t, featDir, "rev-parse", "HEAD")
		writeFilePR(t, mainDir, "README.md", "# v4 conflict\n")
		runGitPR(t, mainDir, "add", ".")
		runGitPR(t, mainDir, "commit", "-m", "v4: conflict")
		return mainDir, featDir, headOID
	}

	t.Run("abort_nonzero_and_silent_noop_report_unclean_and_recover", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name     string
			exitCode int
			stderr   string
		}{
			{"abort_exit_73", 73, "simulated abort failure\n"},
			{"abort_noop_exit_0", 0, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mainDir, featDir, headOID := setupConflict(t)
				runner := &interceptExecRunner{
					fn: func(_ context.Context, _ string, _ []string, _ []byte, name string, args ...string) (bool, forge.ExecResult, error) {
						if name == "git" && len(args) >= 2 && args[0] == "merge" && args[1] == "--abort" {
							return true, forge.ExecResult{ExitCode: tc.exitCode, Stderr: []byte(tc.stderr)}, nil
						}
						return false, forge.ExecResult{}, nil
					},
				}
				_, err := pr.Merge(context.Background(), pr.MergeOptions{
					WorkDir: featDir, MergeMode: "local", Branch: "feat/x", TargetRef: "v4", LocalHeadOID: headOID, Exec: runner,
				})
				testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
				if strings.Contains(strings.ToLower(err.Error()), "aborted cleanly") {
					t.Fatalf("must not claim aborted cleanly when abort failed: %v", err)
				}
				if !strings.Contains(err.Error(), "merge --abort") {
					t.Fatalf("expected manual recovery guidance in error: %v", err)
				}
				if _, statErr := os.Lstat(filepath.Join(mainDir, ".git", "MERGE_HEAD")); statErr != nil {
					t.Fatalf("expected MERGE_HEAD to still exist after failed abort: %v", statErr)
				}

				// Manual recovery + conflict resolution -> merge succeeds in place.
				runGitPR(t, mainDir, "merge", "--abort")
				writeFilePR(t, mainDir, "README.md", "# base\n")
				runGitPR(t, mainDir, "add", ".")
				runGitPR(t, mainDir, "commit", "-m", "v4: resolve")
				res, recErr := pr.Merge(context.Background(), pr.MergeOptions{
					WorkDir: featDir, MergeMode: "local", Branch: "feat/x", TargetRef: "v4", LocalHeadOID: headOID,
				})
				if recErr != nil || !res.Merged {
					t.Fatalf("recovery merge failed: res=%+v err=%v", res, recErr)
				}
			})
		}
	})

	t.Run("merge_failure_without_MERGE_HEAD_skips_abort", func(t *testing.T) {
		t.Parallel()
		mainDir, featDir := initLocalMergePair(t, ".env\n")
		writeFilePR(t, featDir, "ok.txt", "ok\n")
		runGitPR(t, featDir, "add", ".")
		runGitPR(t, featDir, "commit", "-m", "feat: ok")
		headOID := runGitPR(t, featDir, "rev-parse", "HEAD")

		abortCalls := 0
		runner := &interceptExecRunner{
			fn: func(_ context.Context, _ string, _ []string, _ []byte, name string, args ...string) (bool, forge.ExecResult, error) {
				if name == "git" && len(args) >= 2 && args[0] == "merge" && args[1] == "--no-ff" {
					return true, forge.ExecResult{ExitCode: 1, Stderr: []byte("error: The following untracked working tree files would be overwritten by merge:\n")}, nil
				}
				if name == "git" && len(args) >= 2 && args[0] == "merge" && args[1] == "--abort" {
					abortCalls++
				}
				return false, forge.ExecResult{}, nil
			},
		}
		before := testutil.SnapshotDir(t, mainDir)
		_, err := pr.Merge(context.Background(), pr.MergeOptions{
			WorkDir: featDir, MergeMode: "local", Branch: "feat/x", TargetRef: "v4", LocalHeadOID: headOID, Exec: runner,
		})
		testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
		testutil.AssertRepoUnchanged(t, mainDir, before)
		if abortCalls != 0 {
			t.Fatalf("expected 0 merge --abort calls when MERGE_HEAD absent, got %d", abortCalls)
		}
	})
}

func TestSubmitPushesExactReviewedOID(t *testing.T) {
	t.Parallel()
	setupMovedBranch := func(t *testing.T) (repo, bare, baseOID, h1, h2 string) {
		t.Helper()
		repo, bare = initTempRepoWithBareRemote(t)
		baseOID = runGitPR(t, repo, "rev-parse", "HEAD")
		runGitPR(t, repo, "checkout", "-b", "feat/x")
		writeFilePR(t, repo, "a.go", "package a\nvar A = 1\n")
		runGitPR(t, repo, "add", ".")
		runGitPR(t, repo, "commit", "-m", "feat: h1 reviewed")
		h1 = runGitPR(t, repo, "rev-parse", "HEAD")
		writeFilePR(t, repo, "a.go", "package a\nvar A = 2\n")
		runGitPR(t, repo, "add", ".")
		tree := runGitPR(t, repo, "write-tree")
		h2 = runGitPR(t, repo, "commit-tree", tree, "-p", h1, "-m", "feat: h2 unreviewed")
		runGitPR(t, repo, "restore", "--staged", "--worktree", ".")
		return repo, bare, baseOID, h1, h2
	}

	readBarePull := func(t *testing.T, bare string) forge.PullRequest {
		t.Helper()
		sha := runGitPR(t, bare, "rev-parse", "--verify", "refs/heads/feat/x")
		return forge.PullRequest{
			Number: 12, State: "open", SameRepo: true,
			HeadRef: "feat/x", BaseRef: "v4", HeadSHA: sha, Title: "feat: h1 reviewed",
		}
	}

	t.Run("create_reuse_update_and_watch_push_exact_H1_not_moved_H2", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name          string
			seedBareBase  bool
			openPR        bool
			explicitTitle string
			noWatch       bool
			wantAction    string
			wantCreate    int
			wantUpdate    int
			wantWatch     pr.WatchStatus
		}{
			{"move_create", false, false, "", true, "created", 1, 0, ""},
			{"move_reuse", true, true, "", true, "reused", 0, 0, ""},
			{"move_update", true, true, "feat: updated title", true, "updated", 0, 1, ""},
			{"move_default_watch", false, false, "", false, "created", 1, 0, pr.StatusChecksPassed},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				repo, bare, baseOID, h1, h2 := setupMovedBranch(t)
				if tc.seedBareBase {
					runGitPR(t, repo, "push", "origin", baseOID+":refs/heads/feat/x")
				}
				cli := &fakeClient{
					resolveFn: func(string, int) (forge.PullRequest, error) {
						runGitPR(t, repo, "update-ref", "refs/heads/feat/x", h2, h1)
						if tc.openPR {
							return readBarePull(t, bare), nil
						}
						return forge.PullRequest{}, errcode.New(errcode.ErrForgeNotFound, "absent")
					},
					createFn: func(in forge.CreatePRInput) (forge.PullRequest, error) {
						p := readBarePull(t, bare)
						p.Title, p.Body = in.Title, in.Body
						return p, nil
					},
					updateFn: func(num int, in forge.UpdatePRInput) (forge.PullRequest, error) {
						p := readBarePull(t, bare)
						p.Number = num
						if in.Title != nil {
							p.Title = *in.Title
						}
						return p, nil
					},
					snapshotFn: func(int, forge.SnapshotOptions) (forge.PRSnapshot, error) {
						return forge.PRSnapshot{Pull: readBarePull(t, bare)}, nil
					},
				}

				res, err := pr.Submit(context.Background(), cli, pr.SubmitOptions{
					WorkDir:       repo,
					Branch:        "feat/x",
					Base:          "v4",
					LocalHeadOID:  h1,
					Title:         tc.explicitTitle,
					ExplicitTitle: tc.explicitTitle != "",
					NoWatch:       tc.noWatch,
				})
				if err != nil {
					t.Fatalf("Submit(%s) failed: %v", tc.name, err)
				}
				bareOID := runGitPR(t, bare, "rev-parse", "--verify", "refs/heads/feat/x")
				localOID := runGitPR(t, repo, "rev-parse", "--verify", "refs/heads/feat/x")
				if bareOID != h1 || localOID != h2 {
					t.Fatalf("refs mismatch: bare=%s (want h1=%s) local=%s (want h2=%s)", bareOID, h1, localOID, h2)
				}
				if res.Action != tc.wantAction || res.HeadSHA != h1 || res.Pull.HeadSHA != h1 || cli.createN != tc.wantCreate || cli.updateN != tc.wantUpdate {
					t.Fatalf("Submit(%s) = %+v createN=%d updateN=%d", tc.name, res, cli.createN, cli.updateN)
				}
				if tc.wantWatch != "" {
					if res.Watch == nil || res.Watch.Status != tc.wantWatch || res.Watch.HeadSHA != h1 {
						t.Fatalf("Watch(%s) = %+v, want %q / %s", tc.name, res.Watch, tc.wantWatch, h1)
					}
				}
			})
		}
	})

	t.Run("preserves_platform_pull_head_rework_retry_and_non_ff_paired_negative", func(t *testing.T) {
		t.Parallel()
		repo, bare, _, h1, h2 := setupMovedBranch(t)
		// 1) Platform returns a distinct concurrent remote SHA -> Submit must not overwrite pull.HeadSHA, and Watch detects head_changed.
		cliRemoteAdvance := &fakeClient{
			resolveFn: func(string, int) (forge.PullRequest, error) {
				return forge.PullRequest{}, errcode.New(errcode.ErrForgeNotFound, "absent")
			},
			createFn: func(in forge.CreatePRInput) (forge.PullRequest, error) {
				return forge.PullRequest{Number: 12, State: "open", SameRepo: true, HeadRef: in.Head, BaseRef: in.Base, HeadSHA: h2}, nil
			},
			snapshotFn: func(int, forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{Pull: forge.PullRequest{Number: 12, State: "open", SameRepo: true, HeadRef: "feat/x", BaseRef: "v4", HeadSHA: h2}}, nil
			},
		}
		resAdv, err := pr.Submit(context.Background(), cliRemoteAdvance, pr.SubmitOptions{
			WorkDir: repo, Branch: "feat/x", Base: "v4", LocalHeadOID: h1,
		})
		if err != nil || resAdv.HeadSHA != h1 || resAdv.Pull.HeadSHA != h2 || resAdv.Watch == nil || resAdv.Watch.Status != pr.StatusHeadChanged {
			t.Fatalf("expected preserved platform pull.HeadSHA=%s and watch=head_changed, got %+v err=%v", h2, resAdv, err)
		}
		if bareOID := runGitPR(t, bare, "rev-parse", "--verify", "refs/heads/feat/x"); bareOID != h1 {
			t.Fatalf("bare should have exact pushed H1=%s, got %s", h1, bareOID)
		}

		// 2) Idempotent retry on H1 + normal rework fast-forward H1 -> H2.
		cliOpen := &fakeClient{
			resolveFn: func(string, int) (forge.PullRequest, error) { return readBarePull(t, bare), nil },
		}
		resRetry, err := pr.Submit(context.Background(), cliOpen, pr.SubmitOptions{
			WorkDir: repo, Branch: "feat/x", Base: "v4", LocalHeadOID: h1, NoWatch: true,
		})
		if err != nil || resRetry.Action != "reused" || resRetry.Pull.HeadSHA != h1 {
			t.Fatalf("idempotent retry = %+v err=%v", resRetry, err)
		}
		runGitPR(t, repo, "update-ref", "refs/heads/feat/x", h2, h1)
		resRework, err := pr.Submit(context.Background(), cliOpen, pr.SubmitOptions{
			WorkDir: repo, Branch: "feat/x", Base: "v4", LocalHeadOID: h2, NoWatch: true,
		})
		if err != nil || resRework.Action != "reused" || runGitPR(t, bare, "rev-parse", "--verify", "refs/heads/feat/x") != h2 {
			t.Fatalf("normal rework H1->H2 = %+v err=%v", resRework, err)
		}

		// 3) #103 paired negative: pushing older H1 over remote H2 must reject non-FF with zero bare side effects, then paired H2 succeeds.
		beforeBare := testutil.SnapshotDir(t, bare)
		_, err = pr.Submit(context.Background(), cliOpen, pr.SubmitOptions{
			WorkDir: repo, Branch: "feat/x", Base: "v4", LocalHeadOID: h1, NoWatch: true,
		})
		testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
		testutil.AssertRepoUnchanged(t, bare, beforeBare)

		resRec, err := pr.Submit(context.Background(), cliOpen, pr.SubmitOptions{
			WorkDir: repo, Branch: "feat/x", Base: "v4", LocalHeadOID: h2, NoWatch: true,
		})
		if err != nil || resRec.Action != "reused" || resRec.HeadSHA != h2 {
			t.Fatalf("paired recovery after non-FF = %+v err=%v", resRec, err)
		}
	})
}

func TestMergeLandingConfirmationGuards(t *testing.T) {
	t.Parallel()
	t.Run("pr_merged_false_unpropagated_squash_retry_and_recovery", func(t *testing.T) {
		t.Parallel()
		repo, bare := initTempRepoWithBareRemote(t)
		runGitPR(t, repo, "checkout", "-b", "feat/lag")
		writeFilePR(t, repo, "lag.txt", "1\n")
		runGitPR(t, repo, "add", ".")
		runGitPR(t, repo, "commit", "-m", "feat: lag")
		h1 := runGitPR(t, repo, "rev-parse", "HEAD")
		runGitPR(t, repo, "push", "origin", "feat/lag")

		// 1) Platform returns Merged=false -> ERR_FORGE_RESPONSE, zero bare/repo writes.
		snapFalse := testutil.SnapshotDir(t, bare)
		cliFalse := &fakeClient{
			resolveFn: func(string, int) (forge.PullRequest, error) {
				return forge.PullRequest{Number: 12, State: "open", SameRepo: true, HeadRef: "feat/lag", BaseRef: "v4", HeadSHA: h1}, nil
			},
			mergeFn: func(int, forge.MergePROptions) (forge.MergePRResult, error) {
				return forge.MergePRResult{Merged: false, Message: "not mergeable"}, nil
			},
		}
		_, err := pr.Merge(context.Background(), pr.MergeOptions{
			WorkDir: repo, MergeMode: "pr", Branch: "feat/lag", TargetRef: "v4", LocalHeadOID: h1, PRNumber: 12, Client: cliFalse,
		})
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
		testutil.AssertRepoUnchanged(t, bare, snapFalse)

		// 2) Platform accepts squash MergePR & marks PR closed/merged with an unpropagated SHA while bare/v4 has NOT moved:
		//    must return ERR_NOT_MERGED (never ERR_SHALLOW_HISTORY on a non-shallow repo, never nil/Merged=false).
		prState := forge.PullRequest{Number: 12, State: "open", SameRepo: true, HeadRef: "feat/lag", BaseRef: "v4", HeadSHA: h1}
		unpropSHA := "1111111111111111111111111111111111111111"
		cliLag := &fakeClient{
			resolveFn: func(string, int) (forge.PullRequest, error) { return prState, nil },
			mergeFn: func(int, forge.MergePROptions) (forge.MergePRResult, error) {
				prState.State = "closed"
				prState.Merged = true
				prState.MergeCommitSHA = unpropSHA
				return forge.MergePRResult{Merged: true, SHA: unpropSHA}, nil
			},
		}
		_, err = pr.Merge(context.Background(), pr.MergeOptions{
			WorkDir: repo, MergeMode: "pr", Branch: "feat/lag", TargetRef: "v4", LocalHeadOID: h1, PRNumber: 12, Method: "squash", Client: cliLag,
		})
		testutil.AssertErrCode(t, err, errcode.ErrNotMerged)
		testutil.AssertRepoUnchanged(t, bare, snapFalse)
		if cliLag.mergeN != 1 {
			t.Fatalf("expected 1 MergePR call, got %d", cliLag.mergeN)
		}

		// 3) Premature retry before bare/v4 propagates: must return ERR_NOT_MERGED with 0 duplicate MergePR calls.
		_, err = pr.Merge(context.Background(), pr.MergeOptions{
			WorkDir: repo, MergeMode: "pr", Branch: "feat/lag", TargetRef: "v4", LocalHeadOID: h1, PRNumber: 12, Method: "squash", Client: cliLag,
		})
		testutil.AssertErrCode(t, err, errcode.ErrNotMerged)
		if cliLag.mergeN != 1 {
			t.Fatalf("premature retry must not repeat MergePR, got mergeN=%d", cliLag.mergeN)
		}

		// 3b) #103 paired negative on pr.Submit during propagation lag (squash unpropSHA & empty merge SHA)
		//     after remote branch auto-deletion: must return ERR_NOT_MERGED with 0 pushes (no branch resurrection) & 0 CreatePR calls.
		runGitPR(t, bare, "update-ref", "-d", "refs/heads/feat/lag")
		snapDeleted := testutil.SnapshotDir(t, bare)
		pushN := 0
		pushCounter := &interceptExecRunner{
			fn: func(_ context.Context, _ string, _ []string, _ []byte, name string, args ...string) (bool, forge.ExecResult, error) {
				if name == "git" {
					for _, a := range args {
						if a == "push" {
							pushN++
							break
						}
					}
				}
				return false, forge.ExecResult{}, nil
			},
		}
		for _, mSHA := range []string{unpropSHA, ""} {
			prState.MergeCommitSHA = mSHA
			_, err = pr.Submit(context.Background(), cliLag, pr.SubmitOptions{
				WorkDir: repo, Branch: "feat/lag", Base: "v4", LocalHeadOID: h1, NoWatch: true, Exec: pushCounter,
			})
			testutil.AssertErrCode(t, err, errcode.ErrNotMerged)
			testutil.AssertRepoUnchanged(t, bare, snapDeleted)
			if pushN != 0 || cliLag.createN != 0 {
				t.Fatalf("Submit during unlanded lag (mergeSHA=%q) must not push or CreatePR: pushN=%d createN=%d", mSHA, pushN, cliLag.createN)
			}
		}

		// 4) Real squash commit lands on bare/v4 -> CheckLanding confirms LandingSquashOrRebase without another MergePR.
		other := filepath.Join(t.TempDir(), "other")
		runGitPR(t, filepath.Dir(other), "clone", bare, other)
		writeFilePR(t, other, "lag.txt", "1\n")
		runGitPR(t, other, "add", ".")
		runGitPR(t, other, "commit", "-m", "feat: lag (#12)")
		sqSHA := runGitPR(t, other, "rev-parse", "HEAD")
		runGitPR(t, other, "push", "origin", "v4")
		prState.MergeCommitSHA = sqSHA

		land, lErr := pr.CheckLanding(context.Background(), pr.CheckLandingOptions{
			WorkDir: repo, MergeMode: "pr", Branch: "feat/lag", TargetRef: "v4", LocalHeadOID: h1, PRNumber: 12, Client: cliLag,
		})
		if lErr != nil || !land.Merged || land.Mode != pr.LandingSquashOrRebase || land.MergeCommitSHA != sqSHA {
			t.Fatalf("expected confirmed squash landing after propagation, got land=%+v err=%v", land, lErr)
		}

		// 5) Paired recovery: same-name branch with a new reviewed commit H2 (H2 != H1) still submits normally.
		writeFilePR(t, repo, "lag.txt", "2\n")
		runGitPR(t, repo, "add", ".")
		runGitPR(t, repo, "commit", "-m", "feat: lag h2")
		h2 := runGitPR(t, repo, "rev-parse", "HEAD")
		cliLag.createFn = func(in forge.CreatePRInput) (forge.PullRequest, error) {
			return forge.PullRequest{Number: 13, State: "open", SameRepo: true, HeadRef: in.Head, BaseRef: in.Base, HeadSHA: h2, Title: in.Title}, nil
		}
		subRes, subErr := pr.Submit(context.Background(), cliLag, pr.SubmitOptions{
			WorkDir: repo, Branch: "feat/lag", Base: "v4", LocalHeadOID: h2, NoWatch: true, Exec: pushCounter,
		})
		if subErr != nil || subRes.Action != "created" || !subRes.Pushed || cliLag.createN != 1 || pushN != 1 ||
			runGitPR(t, bare, "rev-parse", "refs/heads/feat/lag") != h2 {
			t.Fatalf("same-name branch new H2 Submit failed: res=%+v err=%v createN=%d pushN=%d", subRes, subErr, cliLag.createN, pushN)
		}
	})

	t.Run("local_merge_post_landing_false_returns_err_not_merged", func(t *testing.T) {
		t.Parallel()
		mainDir, featDir := initLocalMergePair(t, "")
		writeFilePR(t, featDir, "ok.txt", "ok\n")
		runGitPR(t, featDir, "add", ".")
		runGitPR(t, featDir, "commit", "-m", "feat: ok")
		h1 := runGitPR(t, featDir, "rev-parse", "HEAD")

		// Simulate post-merge landing check seeing target not containing localHead (e.g. concurrent reset).
		runner := &interceptExecRunner{
			fn: func(_ context.Context, _ string, _ []string, _ []byte, name string, args ...string) (bool, forge.ExecResult, error) {
				if name == "git" && len(args) >= 3 && args[1] == "merge-base" && args[2] == "--is-ancestor" {
					return true, forge.ExecResult{ExitCode: 1}, nil
				}
				return false, forge.ExecResult{}, nil
			},
		}
		_, err := pr.Merge(context.Background(), pr.MergeOptions{
			WorkDir: featDir, MergeMode: "local", Branch: "feat/x", TargetRef: "v4", LocalHeadOID: h1, Exec: runner,
		})
		testutil.AssertErrCode(t, err, errcode.ErrNotMerged)
		_ = mainDir
	})
}

func TestSubmitWatchFailurePreservesPRContextAndRetry(t *testing.T) {
	t.Parallel()
	repo, bare := initTempRepoWithBareRemote(t)
	runGitPR(t, repo, "checkout", "-b", "feat/wf")
	writeFilePR(t, repo, "a.go", "package a\nvar A = 1\n")
	runGitPR(t, repo, "add", ".")
	runGitPR(t, repo, "commit", "-m", "feat: wf")
	h1 := runGitPR(t, repo, "rev-parse", "HEAD")

	// 1) Pre-create CreatePR failure must NOT emit any PR number or claim created.
	cliPre := &fakeClient{
		resolveFn: func(string, int) (forge.PullRequest, error) {
			return forge.PullRequest{}, errcode.New(errcode.ErrForgeNotFound, "absent")
		},
		createFn: func(forge.CreatePRInput) (forge.PullRequest, error) {
			return forge.PullRequest{}, errcode.New(errcode.ErrForgeUnavailable, "create offline")
		},
	}
	_, err := pr.Submit(context.Background(), cliPre, pr.SubmitOptions{
		WorkDir: repo, Branch: "feat/wf", Base: "v4", LocalHeadOID: h1, Clock: newFakeClock(),
	})
	testutil.AssertErrCode(t, err, errcode.ErrForgeUnavailable)
	if strings.Contains(err.Error(), "PR #") || strings.Contains(err.Error(), "created") || strings.Contains(err.Error(), "mdf pr watch") {
		t.Fatalf("pre-create failure must not report PR number or created: %v", err)
	}

	// 2) Created PR with real URL + transient watch failure -> preserves code, transient/unwrap, URL, resume hint; retry reuses PR #12 with 0 duplicate creates.
	const prURL = "https://github.com/test-owner/test-repo/pull/12"
	created := false
	failSnap := true
	origTransient := forge.MarkTransient(errcode.New(errcode.ErrForgeUnavailable, "check-runs 503"))
	cli := &fakeClient{
		resolveFn: func(string, int) (forge.PullRequest, error) {
			if created {
				return forge.PullRequest{Number: 12, State: "open", SameRepo: true, HeadRef: "feat/wf", BaseRef: "v4", HeadSHA: h1, Title: "feat: wf", URL: prURL}, nil
			}
			return forge.PullRequest{}, errcode.New(errcode.ErrForgeNotFound, "absent")
		},
		createFn: func(in forge.CreatePRInput) (forge.PullRequest, error) {
			created = true
			return forge.PullRequest{Number: 12, State: "open", SameRepo: true, HeadRef: in.Head, BaseRef: in.Base, HeadSHA: h1, Title: in.Title, URL: prURL}, nil
		},
		updateFn: func(num int, in forge.UpdatePRInput) (forge.PullRequest, error) {
			return forge.PullRequest{Number: num, State: "open", SameRepo: true, HeadRef: "feat/wf", BaseRef: "v4", HeadSHA: h1, Title: *in.Title}, nil
		},
		snapshotFn: func(int, forge.SnapshotOptions) (forge.PRSnapshot, error) {
			if failSnap {
				return forge.PRSnapshot{}, origTransient
			}
			return forge.PRSnapshot{Pull: forge.PullRequest{Number: 12, State: "open", SameRepo: true, HeadRef: "feat/wf", BaseRef: "v4", HeadSHA: h1, URL: prURL}}, nil
		},
	}
	_, err = pr.Submit(context.Background(), cli, pr.SubmitOptions{
		WorkDir: repo, Branch: "feat/wf", Base: "v4", LocalHeadOID: h1, Clock: newFakeClock(),
	})
	testutil.AssertErrCode(t, err, errcode.ErrForgeUnavailable)
	if !errors.Is(err, origTransient) || !forge.IsTransient(err) {
		t.Fatalf("expected wrapped cause & transient marker preserved: %v", err)
	}
	msg := err.Error()
	for _, want := range []string{"PR #12 (" + prURL + ") created, but watch failed", "mdf pr watch --pr 12", "mdf pr", "check-runs 503"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("watch failure %q missing %q", msg, want)
		}
	}
	if cli.createN != 1 || runGitPR(t, bare, "rev-parse", "--verify", "refs/heads/feat/wf") != h1 {
		t.Fatalf("expected PR created once and H1 pushed: createN=%d", cli.createN)
	}

	failSnap = false
	res, err := pr.Submit(context.Background(), cli, pr.SubmitOptions{
		WorkDir: repo, Branch: "feat/wf", Base: "v4", LocalHeadOID: h1, Clock: newFakeClock(),
	})
	if err != nil || res.Action != "reused" || res.Pull.Number != 12 || res.Watch == nil || res.Watch.Status != pr.StatusChecksPassed || cli.createN != 1 {
		t.Fatalf("paired retry failed: res=%+v err=%v createN=%d", res, err, cli.createN)
	}

	// 3) Reused (non-errcode context.Canceled -> ErrInternal) and Updated (no URL -> no fabricated link, truthful action).
	cli.snapshotFn = func(int, forge.SnapshotOptions) (forge.PRSnapshot, error) {
		return forge.PRSnapshot{}, context.Canceled
	}
	_, err = pr.Submit(context.Background(), cli, pr.SubmitOptions{
		WorkDir: repo, Branch: "feat/wf", Base: "v4", LocalHeadOID: h1, Clock: newFakeClock(),
	})
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "PR #12 ("+prURL+") reused, but watch failed") || strings.Contains(err.Error(), "created") {
		t.Fatalf("reused watch failure unexpected: %v", err)
	}

	cli.snapshotFn = func(int, forge.SnapshotOptions) (forge.PRSnapshot, error) {
		return forge.PRSnapshot{}, errcode.New(errcode.ErrForgeAuth, "forbidden 403")
	}
	_, err = pr.Submit(context.Background(), cli, pr.SubmitOptions{
		WorkDir: repo, Branch: "feat/wf", Base: "v4", LocalHeadOID: h1, Title: "feat: updated", ExplicitTitle: true, Clock: newFakeClock(),
	})
	testutil.AssertErrCode(t, err, errcode.ErrForgeAuth)
	if !strings.Contains(err.Error(), "PR #12 updated, but watch failed") || strings.Contains(err.Error(), "http://") || strings.Contains(err.Error(), "https://") || strings.Contains(err.Error(), "created") {
		t.Fatalf("updated no-URL watch failure unexpected: %v", err)
	}

	// 4) Guard: invalid PR number <= 0 from custom client must not emit fake "PR #0".
	cliZero := &fakeClient{
		resolveFn: func(string, int) (forge.PullRequest, error) {
			return forge.PullRequest{}, errcode.New(errcode.ErrForgeNotFound, "absent")
		},
		createFn: func(forge.CreatePRInput) (forge.PullRequest, error) {
			return forge.PullRequest{Number: 0, State: "open", SameRepo: true, HeadSHA: h1}, nil
		},
	}
	_, err = pr.Submit(context.Background(), cliZero, pr.SubmitOptions{
		WorkDir: repo, Branch: "feat/wf", Base: "v4", LocalHeadOID: h1, Clock: newFakeClock(),
	})
	testutil.AssertErrCode(t, err, errcode.ErrForgeNotFound)
	if strings.Contains(err.Error(), "PR #") {
		t.Fatalf("must not emit PR number for invalid pull number: %v", err)
	}
}

func TestSubmitAndMergePartialExistingPRGuard_182(t *testing.T) {
	t.Parallel()
	repo, bare := initTempRepoWithBareRemote(t)
	runGitPR(t, repo, "checkout", "-b", "feat/partial-old-pr")
	writeFilePR(t, repo, "p.go", "package p\nvar P = 1\n")
	runGitPR(t, repo, "add", ".")
	runGitPR(t, repo, "commit", "-m", "feat: part 2")
	h1 := runGitPR(t, repo, "rev-parse", "HEAD")

	existing := forge.PullRequest{
		Number:   10,
		State:    "open",
		SameRepo: true,
		HeadRef:  "feat/partial-old-pr",
		BaseRef:  "v4",
		HeadSHA:  h1,
		Title:    "feat: part 1",
		Body:     "Closes #42",
	}
	updateCalls, mergeCalls := 0, 0
	cli := &fakeClient{
		resolveFn: func(string, int) (forge.PullRequest, error) {
			return existing, nil
		},
		updateFn: func(int, forge.UpdatePRInput) (forge.PullRequest, error) {
			updateCalls++
			return existing, nil
		},
		mergeFn: func(int, forge.MergePROptions) (forge.MergePRResult, error) {
			mergeCalls++
			return forge.MergePRResult{Merged: true, SHA: h1}, nil
		},
	}
	validateExisting := func(prNum int, title, body string) error {
		if strings.Contains(title, "Closes #42") || strings.Contains(body, "Closes #42") {
			return errcode.New(errcode.Code("ERR_WORKITEM_BLOCKED"), "existing PR still closes #42")
		}
		return nil
	}

	// Submit with new safe body "Ref #42" while existing PR #10 still has "Closes #42":
	// MUST block before git push and before UpdatePR with full repo+bare zero side effects!
	repoBefore := testutil.SnapshotDir(t, repo)
	bareBefore := testutil.SnapshotDir(t, bare)
	_, err := pr.Submit(context.Background(), cli, pr.SubmitOptions{
		WorkDir:            repo,
		Branch:             "feat/partial-old-pr",
		Base:               "v4",
		LocalHeadOID:       h1,
		Title:              "feat: part 2",
		ExplicitTitle:      true,
		Body:               "Ref #42",
		ExplicitBody:       true,
		NoWatch:            true,
		ValidateExistingPR: validateExisting,
		Clock:              newFakeClock(),
	})
	testutil.AssertErrCode(t, err, errcode.Code("ERR_WORKITEM_BLOCKED"))
	testutil.AssertRepoUnchanged(t, repo, repoBefore)
	testutil.AssertRepoUnchanged(t, bare, bareBefore)
	if updateCalls != 0 {
		t.Fatalf("expected 0 UpdatePR calls, got %d", updateCalls)
	}

	// Merge with existing PR #10 still closing #42: MUST block before MergePR with zero side effects!
	_, err = pr.Merge(context.Background(), pr.MergeOptions{
		WorkDir:            repo,
		MergeMode:          "pr",
		Branch:             "feat/partial-old-pr",
		TargetRef:          "v4",
		LocalHeadOID:       h1,
		PRNumber:           10,
		ValidateExistingPR: validateExisting,
		Client:             cli,
	})
	testutil.AssertErrCode(t, err, errcode.Code("ERR_WORKITEM_BLOCKED"))
	testutil.AssertRepoUnchanged(t, repo, repoBefore)
	testutil.AssertRepoUnchanged(t, bare, bareBefore)
	if mergeCalls != 0 {
		t.Fatalf("expected 0 MergePR calls, got %d", mergeCalls)
	}

	// Paired recovery: existing PR body updated to "Ref #42" -> Submit pushes & updates, Merge succeeds!
	existing.Body = "Ref #42"
	res, err := pr.Submit(context.Background(), cli, pr.SubmitOptions{
		WorkDir:            repo,
		Branch:             "feat/partial-old-pr",
		Base:               "v4",
		LocalHeadOID:       h1,
		Title:              "feat: part 2",
		ExplicitTitle:      true,
		Body:               "Ref #42",
		ExplicitBody:       true,
		NoWatch:            true,
		ValidateExistingPR: validateExisting,
		Clock:              newFakeClock(),
	})
	if err != nil || !res.Pushed || res.Action != "updated" || updateCalls != 1 {
		t.Fatalf("paired recovery Submit failed: res=%+v err=%v updateCalls=%d", res, err, updateCalls)
	}
	// Land h1 on bare v4 so Merge's post-merge CheckLanding confirms landing.
	runGitPR(t, repo, "push", "origin", h1+":refs/heads/v4")
	mRes, err := pr.Merge(context.Background(), pr.MergeOptions{
		WorkDir:            repo,
		MergeMode:          "pr",
		Branch:             "feat/partial-old-pr",
		TargetRef:          "v4",
		LocalHeadOID:       h1,
		PRNumber:           10,
		ValidateExistingPR: validateExisting,
		Client:             cli,
	})
	if err != nil || !mRes.Merged || mergeCalls != 1 {
		t.Fatalf("paired recovery Merge failed: mRes=%+v err=%v mergeCalls=%d", mRes, err, mergeCalls)
	}
}
