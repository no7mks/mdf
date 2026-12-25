package pr_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/pr"
	"github.com/no7mks/mdf/internal/testutil"
)

type abortFailExecRunner struct {
	exitCode int
}

func (r abortFailExecRunner) Run(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) (forge.ExecResult, error) {
	if name == "git" && len(args) >= 2 && args[0] == "merge" && args[1] == "--abort" {
		return forge.ExecResult{ExitCode: r.exitCode, Stderr: []byte("injected abort failure\n")}, nil
	}
	return forge.OSExecRunner{}.Run(ctx, dir, env, stdin, name, args...)
}

func initMergeB1Repo(t *testing.T) (repo, wt string) {
	t.Helper()
	base := t.TempDir()
	repo = filepath.Join(base, "main")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitPR(t, repo, "init", "-b", "v4")
	runGitPR(t, repo, "config", "--local", "user.name", "MDF Test")
	runGitPR(t, repo, "config", "--local", "user.email", "mdf@example.com")
	runGitPR(t, repo, "config", "--local", "gc.auto", "0")
	runGitPR(t, repo, "config", "--local", "maintenance.auto", "false")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("*.ignored\nsecret/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitPR(t, repo, "add", ".")
	runGitPR(t, repo, "commit", "-m", "base")
	wt = filepath.Join(base, "wt-feat")
	return repo, wt
}

func TestMergeLocalB1_SymlinkAncestorDirSwapCaseRenameDualBaseAndAbortFail(t *testing.T) {
	ctx := context.Background()

	// 1) Untracked symlink ancestor blocks merge with ERR_WORKTREE_UNCLEAN + 0 .git writes + recovery.
	t.Run("untracked_symlink_ancestor_and_recovery", func(t *testing.T) {
		repo, wt := initMergeB1Repo(t)
		runGitPR(t, repo, "worktree", "add", "-b", "feat/sym-anc", wt, "v4")
		if err := os.MkdirAll(filepath.Join(wt, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, "sub", "f.txt"), []byte("hi\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, wt, "add", ".")
		runGitPR(t, wt, "commit", "-m", "feat: sub/f.txt")
		head := runGitPR(t, wt, "rev-parse", "HEAD")

		// Advance v4.
		if err := os.WriteFile(filepath.Join(repo, "v4.txt"), []byte("v4\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, repo, "add", "v4.txt")
		runGitPR(t, repo, "commit", "-m", "chore: v4")

		// Put untracked symlink at repo/sub pointing outside.
		extDir := t.TempDir()
		if err := os.Symlink(extDir, filepath.Join(repo, "sub")); err != nil {
			t.Fatal(err)
		}
		before := testutil.SnapshotDir(t, repo)
		_, err := pr.Merge(ctx, pr.MergeOptions{
			WorkDir: wt, MergeMode: "local", Branch: "feat/sym-anc", TargetRef: "v4", LocalHeadOID: head,
		})
		testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
		testutil.AssertRepoUnchanged(t, repo, before)

		// Recovery: remove symlink -> merge succeeds.
		if err := os.Remove(filepath.Join(repo, "sub")); err != nil {
			t.Fatal(err)
		}
		mRes, err := pr.Merge(ctx, pr.MergeOptions{
			WorkDir: wt, MergeMode: "local", Branch: "feat/sym-anc", TargetRef: "v4", LocalHeadOID: head,
		})
		if err != nil || !mRes.Merged {
			t.Fatalf("recovery merge failed: %+v err=%v", mRes, err)
		}
	})

	// 2) Directory -> file replacement: blocked when dir contains ignored file, allowed when clean!
	t.Run("dir_to_file_with_ignored_blocked_and_clean_swap_allowed", func(t *testing.T) {
		repo, wt := initMergeB1Repo(t)
		if err := os.MkdirAll(filepath.Join(repo, "box"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "box", "old.txt"), []byte("old\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, repo, "add", "box/old.txt")
		runGitPR(t, repo, "commit", "-m", "feat: add dir box")

		runGitPR(t, repo, "worktree", "add", "-b", "feat/dir2file", wt, "v4")
		runGitPR(t, wt, "rm", "-r", "box")
		if err := os.WriteFile(filepath.Join(wt, "box"), []byte("now-a-file\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, wt, "add", "box")
		runGitPR(t, wt, "commit", "-m", "feat: box dir -> file")
		head := runGitPR(t, wt, "rev-parse", "HEAD")

		// Put ignored file inside target's box/ directory!
		if err := os.WriteFile(filepath.Join(repo, "box", "keep.ignored"), []byte("secret\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		before := testutil.SnapshotDir(t, repo)
		_, err := pr.Merge(ctx, pr.MergeOptions{
			WorkDir: wt, MergeMode: "local", Branch: "feat/dir2file", TargetRef: "v4", LocalHeadOID: head,
		})
		testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
		testutil.AssertRepoUnchanged(t, repo, before)

		// Remove ignored file -> clean dir->file swap succeeds!
		if err := os.Remove(filepath.Join(repo, "box", "keep.ignored")); err != nil {
			t.Fatal(err)
		}
		mRes, err := pr.Merge(ctx, pr.MergeOptions{
			WorkDir: wt, MergeMode: "local", Branch: "feat/dir2file", TargetRef: "v4", LocalHeadOID: head,
		})
		if err != nil || !mRes.Merged {
			t.Fatalf("clean dir->file swap failed: %+v err=%v", mRes, err)
		}
	})

	// 3) Tracked symlink modification + clean file -> dir swap + case-only rename (APFS/darwin) + dual merge-base.
	t.Run("tracked_symlink_file2dir_caserename_and_dual_merge_base", func(t *testing.T) {
		repo, wt := initMergeB1Repo(t)
		if err := os.Symlink("base.txt", filepath.Join(repo, "link")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "swap"), []byte("file\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "foo.go"), []byte("package p\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, repo, "add", ".")
		runGitPR(t, repo, "commit", "-m", "feat: tracked symlink, file, foo.go")

		runGitPR(t, repo, "worktree", "add", "-b", "feat/specials", wt, "v4")
		// Modify tracked symlink.
		_ = os.Remove(filepath.Join(wt, "link"))
		if err := os.Symlink("base2.txt", filepath.Join(wt, "link")); err != nil {
			t.Fatal(err)
		}
		// Clean file -> dir swap.
		runGitPR(t, wt, "rm", "swap")
		if err := os.MkdirAll(filepath.Join(wt, "swap"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, "swap", "child.txt"), []byte("c\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Case-only rename on darwin/case-insensitive or normal rename elsewhere.
		if runtime.GOOS == "darwin" {
			runGitPR(t, wt, "mv", "-f", "foo.go", "Foo.go")
		} else {
			runGitPR(t, wt, "mv", "foo.go", "Foo.go")
		}
		runGitPR(t, wt, "add", ".")
		runGitPR(t, wt, "commit", "-m", "feat: specials")
		head := runGitPR(t, wt, "rev-parse", "HEAD")

		mRes, err := pr.Merge(ctx, pr.MergeOptions{
			WorkDir: wt, MergeMode: "local", Branch: "feat/specials", TargetRef: "v4", LocalHeadOID: head,
		})
		if err != nil || !mRes.Merged {
			t.Fatalf("specials merge failed: %+v err=%v", mRes, err)
		}

		// Criss-cross dual merge-base clean merge.
		repo2, wt2 := initMergeB1Repo(t)
		runGitPR(t, repo2, "checkout", "-b", "side", "v4")
		if err := os.WriteFile(filepath.Join(repo2, "s1.txt"), []byte("s1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, repo2, "add", "s1.txt")
		runGitPR(t, repo2, "commit", "-m", "s1")
		s1 := runGitPR(t, repo2, "rev-parse", "HEAD")

		runGitPR(t, repo2, "checkout", "v4")
		if err := os.WriteFile(filepath.Join(repo2, "v1.txt"), []byte("v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, repo2, "add", "v1.txt")
		runGitPR(t, repo2, "commit", "-m", "v1")
		v1 := runGitPR(t, repo2, "rev-parse", "HEAD")

		// Merge s1 into v4, and merge v1 into side -> criss-cross (2 merge bases: s1 and v1).
		runGitPR(t, repo2, "merge", "--no-ff", "-m", "merge s1", s1)
		runGitPR(t, repo2, "worktree", "add", wt2, "side")
		runGitPR(t, wt2, "merge", "--no-ff", "-m", "merge v1", v1)
		if err := os.WriteFile(filepath.Join(wt2, "s2.txt"), []byte("s2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, wt2, "add", "s2.txt")
		runGitPR(t, wt2, "commit", "-m", "s2")
		head2 := runGitPR(t, wt2, "rev-parse", "HEAD")

		mRes2, err := pr.Merge(ctx, pr.MergeOptions{
			WorkDir: wt2, MergeMode: "local", Branch: "side", TargetRef: "v4", LocalHeadOID: head2,
		})
		if err != nil || !mRes2.Merged {
			t.Fatalf("dual merge-base clean merge failed: %+v err=%v", mRes2, err)
		}
	})

	// 4) Real merge conflict: normal abort -> ERR_MERGE_CONFLICT; abort exit 73 -> ERR_WORKTREE_UNCLEAN (no "aborted cleanly")!
	t.Run("conflict_clean_abort_vs_failed_abort_exit_73", func(t *testing.T) {
		repo, wt := initMergeB1Repo(t)
		runGitPR(t, repo, "worktree", "add", "-b", "feat/conf", wt, "v4")
		if err := os.WriteFile(filepath.Join(wt, "base.txt"), []byte("branch-version\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, wt, "add", "base.txt")
		runGitPR(t, wt, "commit", "-m", "feat: conflict branch")
		head := runGitPR(t, wt, "rev-parse", "HEAD")

		if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("v4-version\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, repo, "add", "base.txt")
		runGitPR(t, repo, "commit", "-m", "feat: conflict v4")

		// Normal clean abort -> ERR_MERGE_CONFLICT, MERGE_HEAD absent.
		_, err := pr.Merge(ctx, pr.MergeOptions{
			WorkDir: wt, MergeMode: "local", Branch: "feat/conf", TargetRef: "v4", LocalHeadOID: head,
		})
		testutil.AssertErrCode(t, err, errcode.ErrMergeConflict)
		if _, statErr := os.Stat(filepath.Join(repo, ".git", "MERGE_HEAD")); !os.IsNotExist(statErr) {
			t.Fatalf("expected MERGE_HEAD removed after clean abort")
		}

		// Injected merge --abort exit 73 -> ERR_WORKTREE_UNCLEAN, mentions manual merge --abort, NEVER says "aborted cleanly"!
		_, err = pr.Merge(ctx, pr.MergeOptions{
			WorkDir: wt, MergeMode: "local", Branch: "feat/conf", TargetRef: "v4", LocalHeadOID: head,
			Exec: abortFailExecRunner{exitCode: 73},
		})
		testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
		if strings.Contains(err.Error(), "aborted cleanly") {
			t.Fatalf("failed abort MUST NEVER claim 'aborted cleanly': %v", err)
		}
		if !strings.Contains(err.Error(), "merge --abort") {
			t.Fatalf("failed abort must include manual merge --abort instruction: %v", err)
		}
		// Manual recovery: git merge --abort cleans MERGE_HEAD.
		runGitPR(t, repo, "merge", "--abort")
	})

	// 5) Target directory rename maps branch additions into renamed dir (blocks ignored collision in renamed dir)
	//    + untracked symlink leaf + untracked dir obstacle + disjoint orphan branch.
	t.Run("dir_rename_collision_special_leaf_untracked_dir_and_disjoint", func(t *testing.T) {
		repo, wt := initMergeB1Repo(t)
		runGitPR(t, repo, "config", "--local", "merge.directoryRenames", "true")
		if err := os.MkdirAll(filepath.Join(repo, "olddir"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "olddir", "a.txt"), []byte("a\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "olddir", "b.txt"), []byte("b\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, repo, "add", ".")
		runGitPR(t, repo, "commit", "-m", "feat: add olddir")

		// Branch adds olddir/c.ignored (force-added).
		runGitPR(t, repo, "worktree", "add", "-b", "feat/dirren", wt, "v4")
		if err := os.WriteFile(filepath.Join(wt, "olddir", "c.ignored"), []byte("from-branch\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, wt, "add", "-f", "olddir/c.ignored")
		runGitPR(t, wt, "commit", "-m", "feat: add olddir/c.ignored")
		head := runGitPR(t, wt, "rev-parse", "HEAD")

		// Target renames olddir -> newdir and puts gitignored newdir/c.ignored on disk!
		runGitPR(t, repo, "mv", "olddir", "newdir")
		runGitPR(t, repo, "commit", "-m", "refactor: olddir -> newdir")
		if err := os.WriteFile(filepath.Join(repo, "newdir", "c.ignored"), []byte("LOCAL-KEEP\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		before := testutil.SnapshotDir(t, repo)
		_, err := pr.Merge(ctx, pr.MergeOptions{
			WorkDir: wt, MergeMode: "local", Branch: "feat/dirren", TargetRef: "v4", LocalHeadOID: head,
		})
		testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
		testutil.AssertRepoUnchanged(t, repo, before)
		_ = os.Remove(filepath.Join(repo, "newdir", "c.ignored"))

		// Also test untracked symlink leaf at newdir/c.ignored -> blocked ERR_WORKTREE_UNCLEAN!
		if err := os.Symlink("a.txt", filepath.Join(repo, "newdir", "c.ignored")); err != nil {
			t.Fatal(err)
		}
		_, err = pr.Merge(ctx, pr.MergeOptions{
			WorkDir: wt, MergeMode: "local", Branch: "feat/dirren", TargetRef: "v4", LocalHeadOID: head,
		})
		testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
		_ = os.Remove(filepath.Join(repo, "newdir", "c.ignored"))

		// Also test untracked directory at newdir/c.ignored -> blocked ERR_WORKTREE_UNCLEAN!
		if err := os.MkdirAll(filepath.Join(repo, "newdir", "c.ignored"), 0o755); err != nil {
			t.Fatal(err)
		}
		_, err = pr.Merge(ctx, pr.MergeOptions{
			WorkDir: wt, MergeMode: "local", Branch: "feat/dirren", TargetRef: "v4", LocalHeadOID: head,
		})
		testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
		_ = os.RemoveAll(filepath.Join(repo, "newdir", "c.ignored"))

		// Now clean -> merge succeeds!
		mRes, err := pr.Merge(ctx, pr.MergeOptions{
			WorkDir: wt, MergeMode: "local", Branch: "feat/dirren", TargetRef: "v4", LocalHeadOID: head,
		})
		if err != nil || !mRes.Merged {
			t.Fatalf("dir-rename recovery merge failed: %+v err=%v", mRes, err)
		}

		// Disjoint orphan branch (no merge-base -> falls back to emptyTreeOID, git merge fails without MERGE_HEAD -> ERR_INTERNAL).
		repoD, wtD := initMergeB1Repo(t)
		runGitPR(t, repoD, "worktree", "add", "--orphan", "-b", "feat/orphan", wtD)
		if err := os.WriteFile(filepath.Join(wtD, "orph.txt"), []byte("o\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitPR(t, wtD, "add", "orph.txt")
		runGitPR(t, wtD, "commit", "-m", "orphan")
		headD := runGitPR(t, wtD, "rev-parse", "HEAD")
		_, err = pr.Merge(ctx, pr.MergeOptions{
			WorkDir: wtD, MergeMode: "local", Branch: "feat/orphan", TargetRef: "v4", LocalHeadOID: headD,
		})
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
	})
}
