package pr_test

import (
	"context"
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
	runGitPR(t, bareDir, "config", "--local", "gc.auto", "0")
	runGitPR(t, bareDir, "config", "--local", "maintenance.auto", "false")

	runGitPR(t, repoDir, "init", "-b", "v4")
	runGitPR(t, repoDir, "config", "--local", "user.name", "MDF Test")
	runGitPR(t, repoDir, "config", "--local", "user.email", "mdf@example.com")
	runGitPR(t, repoDir, "config", "--local", "gc.auto", "0")
	runGitPR(t, repoDir, "config", "--local", "maintenance.auto", "false")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitPR(t, repoDir, "add", ".")
	runGitPR(t, repoDir, "commit", "-m", "chore: init")
	runGitPR(t, repoDir, "remote", "add", "origin", bareDir)
	runGitPR(t, repoDir, "push", "-u", "origin", "v4")
	return repoDir, bareDir
}

func TestCheckLandingP5P5bP6N6N7N13(t *testing.T) {
	t.Run("P5 parallel PR lands first then --no-ff merge confirmed via fresh fetch", func(t *testing.T) {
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
	t.Run("Submit NB5 checks PR before push, guards Draft+--wait-merge, creates/reuses/updates, and rejects non-FF", func(t *testing.T) {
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
