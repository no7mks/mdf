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

type dirRenameCase struct {
	name       string
	branch     string
	dirRenMode string            // "", "conflict", "true", "false"
	baseFiles  map[string]string // extra files on base commit (may override .gitignore)
	branchOps  func(t *testing.T, wt string)
	targetOps  func(t *testing.T, repo string)
	sentinel   string // relative path in target repo
	sentinelB  string // expected sentinel bytes
	wantBlock  bool
	recoverErr errcode.Code      // expected error after removing sentinel ("" means Merged: true)
	wantAfter  map[string]string // expected file bytes in target repo after final call
	wantAbsent []string          // paths that must not exist after final call
}

func writeRelFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func assertTargetCleanState(t *testing.T, repo, wantHead string) {
	t.Helper()
	if got := runGitPR(t, repo, "rev-parse", "HEAD"); got != wantHead {
		t.Fatalf("target HEAD moved unexpectedly: got=%s want=%s", got, wantHead)
	}
	if _, err := os.Lstat(filepath.Join(repo, ".git", "MERGE_HEAD")); !os.IsNotExist(err) {
		t.Fatalf("unexpected MERGE_HEAD residue: err=%v", err)
	}
	if st := runGitPR(t, repo, "status", "--porcelain", "--untracked-files=no"); st != "" {
		t.Fatalf("unexpected target index/worktree changes: %q", st)
	}
}

func runDirRenameCases(t *testing.T, cases []dirRenameCase) {
	t.Helper()
	ctx := context.Background()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")

			repo, wt := initMergeB1Repo(t)
			if tc.dirRenMode != "" {
				runGitPR(t, repo, "config", "--local", "merge.directoryRenames", tc.dirRenMode)
			}
			writeRelFiles(t, repo, tc.baseFiles)
			runGitPR(t, repo, "add", ".")
			runGitPR(t, repo, "commit", "-m", "feat: base layout")

			runGitPR(t, repo, "worktree", "add", "-b", tc.branch, wt, "v4")
			tc.branchOps(t, wt)
			head := runGitPR(t, wt, "rev-parse", "HEAD")

			tc.targetOps(t, repo)
			sentinelFull := filepath.Join(repo, filepath.FromSlash(tc.sentinel))
			if err := os.MkdirAll(filepath.Dir(sentinelFull), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(sentinelFull, []byte(tc.sentinelB), 0o644); err != nil {
				t.Fatal(err)
			}

			opts := pr.MergeOptions{
				WorkDir: wt, MergeMode: "local", Branch: tc.branch, TargetRef: "v4", LocalHeadOID: head,
			}
			if !tc.wantBlock {
				mRes, err := pr.Merge(ctx, opts)
				if err != nil || !mRes.Merged {
					t.Fatalf("merge should succeed: res=%+v err=%v", mRes, err)
				}
				gotS, err := os.ReadFile(sentinelFull)
				if err != nil || string(gotS) != tc.sentinelB {
					t.Fatalf("unrelated ignored %s modified: got=%q err=%v", tc.sentinel, string(gotS), err)
				}
			} else {
				beforeHead := runGitPR(t, repo, "rev-parse", "HEAD")
				before := testutil.SnapshotDir(t, repo)
				_, err := pr.Merge(ctx, opts)
				testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
				testutil.AssertRepoUnchanged(t, repo, before)
				assertTargetCleanState(t, repo, beforeHead)
				gotS, rErr := os.ReadFile(sentinelFull)
				if rErr != nil || string(gotS) != tc.sentinelB {
					t.Fatalf("sentinel %s altered on blocked merge: got=%q err=%v", tc.sentinel, string(gotS), rErr)
				}

				if err := os.Remove(sentinelFull); err != nil {
					t.Fatal(err)
				}
				mRes, err := pr.Merge(ctx, opts)
				if tc.recoverErr != "" {
					testutil.AssertErrCode(t, err, tc.recoverErr)
					assertTargetCleanState(t, repo, beforeHead)
				} else if err != nil || !mRes.Merged {
					t.Fatalf("recovery after removing %s failed: res=%+v err=%v", tc.sentinel, mRes, err)
				}
			}

			for rel, want := range tc.wantAfter {
				got, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(rel)))
				if err != nil || string(got) != want {
					t.Fatalf("post-merge %s mismatch: got=%q want=%q err=%v", rel, string(got), want, err)
				}
			}
			for _, rel := range tc.wantAbsent {
				if _, err := os.Lstat(filepath.Join(repo, filepath.FromSlash(rel))); !os.IsNotExist(err) {
					t.Fatalf("expected %s absent after merge, err=%v", rel, err)
				}
			}
		})
	}
}

func TestMergeLocalB1_SingleFileMoveNotDirRenameAndRealDirRenameBoundaries(t *testing.T) {
	runDirRenameCases(t, []dirRenameCase{
		// Forward 1: root single-file move must NOT treat repo root as renamed dir.
		{
			name:   "root_single_file_move_allows_unrelated_ignored",
			branch: "feat/root-notes",
			baseFiles: map[string]string{
				"README.md":  "readme\n",
				"pkg/a.go":   "package pkg\n",
				".gitignore": "*.ignored\ndocs/notes.md\n",
			},
			branchOps: func(t *testing.T, wt string) {
				writeRelFiles(t, wt, map[string]string{"notes.md": "root notes\n", "pkg/b.go": "package pkg\n"})
				runGitPR(t, wt, "add", ".")
				runGitPR(t, wt, "commit", "-m", "feat: add notes.md and pkg/b.go")
			},
			targetOps: func(t *testing.T, repo string) {
				_ = os.MkdirAll(filepath.Join(repo, "docs"), 0o755)
				runGitPR(t, repo, "mv", "README.md", "docs/README.md")
				runGitPR(t, repo, "commit", "-m", "docs: move README into docs")
			},
			sentinel:  "docs/notes.md",
			sentinelB: "SECRET-LOCAL\n",
			wantAfter: map[string]string{"notes.md": "root notes\n"},
		},
		// Forward 2: subdir single-file move with remaining file must NOT treat pkg as renamed dir.
		{
			name:   "subdir_single_file_move_with_remaining_file_allows_unrelated_ignored",
			branch: "feat/pkg-newfile",
			baseFiles: map[string]string{
				"pkg/README.md": "pkg readme\n",
				"pkg/a.go":      "package pkg\n",
				".gitignore":    "*.ignored\ndocs/newfile.md\n",
			},
			branchOps: func(t *testing.T, wt string) {
				writeRelFiles(t, wt, map[string]string{"pkg/newfile.md": "pkg newfile\n", "pkg/b.go": "package pkg\n"})
				runGitPR(t, wt, "add", ".")
				runGitPR(t, wt, "commit", "-m", "feat: add pkg/newfile.md and pkg/b.go")
			},
			targetOps: func(t *testing.T, repo string) {
				_ = os.MkdirAll(filepath.Join(repo, "docs"), 0o755)
				runGitPR(t, repo, "mv", "pkg/README.md", "docs/README.md")
				runGitPR(t, repo, "commit", "-m", "docs: move pkg/README.md to docs")
			},
			sentinel:  "docs/newfile.md",
			sentinelB: "SECRET-LOCAL\n",
			wantAfter: map[string]string{"pkg/newfile.md": "pkg newfile\n"},
		},
		// Forward 3: majority moved (2 of 3) while 1 tracked file remains -> Git does NOT rename old dir.
		{
			name:       "subdir_majority_moved_with_one_remaining_allows_unrelated_ignored",
			branch:     "feat/pkg-maj",
			dirRenMode: "true",
			baseFiles: map[string]string{
				"pkg/a.go": "package pkg // a.go\n",
				"pkg/b.go": "package pkg // b.go\n",
				"pkg/c.go": "package pkg // c.go\n",
			},
			branchOps: func(t *testing.T, wt string) {
				writeRelFiles(t, wt, map[string]string{"pkg/new.ignored": "from-branch\n"})
				runGitPR(t, wt, "add", "-f", "pkg/new.ignored")
				runGitPR(t, wt, "commit", "-m", "feat: add pkg/new.ignored")
			},
			targetOps: func(t *testing.T, repo string) {
				_ = os.MkdirAll(filepath.Join(repo, "docs"), 0o755)
				runGitPR(t, repo, "mv", "pkg/a.go", "docs/a.go")
				runGitPR(t, repo, "mv", "pkg/b.go", "docs/b.go")
				runGitPR(t, repo, "commit", "-m", "refactor: move 2 of 3 files out of pkg")
			},
			sentinel:  "docs/new.ignored",
			sentinelB: "SECRET-MAJORITY\n",
		},
		// Forward 4: direct file moved out while tracked child subdir stays -> Git does NOT rename pkg/.
		{
			name:       "subdir_direct_file_moved_with_tracked_child_dir_allows_unrelated_ignored",
			branch:     "feat/pkg-sub",
			dirRenMode: "true",
			baseFiles: map[string]string{
				"pkg/README.md": "readme\n",
				"pkg/sub/x.go":  "package sub\n",
			},
			branchOps: func(t *testing.T, wt string) {
				writeRelFiles(t, wt, map[string]string{"pkg/new.ignored": "from-branch\n"})
				runGitPR(t, wt, "add", "-f", "pkg/new.ignored")
				runGitPR(t, wt, "commit", "-m", "feat: add pkg/new.ignored")
			},
			targetOps: func(t *testing.T, repo string) {
				_ = os.MkdirAll(filepath.Join(repo, "docs"), 0o755)
				runGitPR(t, repo, "mv", "pkg/README.md", "docs/README.md")
				runGitPR(t, repo, "commit", "-m", "docs: move pkg/README.md")
			},
			sentinel:  "docs/new.ignored",
			sentinelB: "SECRET-SUBDIR\n",
		},
		// Forward 5: single-file dir completely emptied -> blocks real overwrite and recovers.
		{
			name:       "single_file_dir_emptied_blocks_real_overwrite_and_recovers",
			branch:     "feat/onlyone",
			dirRenMode: "true",
			baseFiles:  map[string]string{"onlyone/a.txt": "only\n"},
			branchOps: func(t *testing.T, wt string) {
				writeRelFiles(t, wt, map[string]string{"onlyone/c.ignored": "from-branch\n"})
				runGitPR(t, wt, "add", "-f", "onlyone/c.ignored")
				runGitPR(t, wt, "commit", "-m", "feat: add onlyone/c.ignored")
			},
			targetOps: func(t *testing.T, repo string) {
				_ = os.MkdirAll(filepath.Join(repo, "movedone"), 0o755)
				runGitPR(t, repo, "mv", "onlyone/a.txt", "movedone/a.txt")
				runGitPR(t, repo, "commit", "-m", "refactor: onlyone -> movedone")
			},
			sentinel:  "movedone/c.ignored",
			sentinelB: "LOCAL-ONE\n",
			wantBlock: true,
			wantAfter: map[string]string{"movedone/c.ignored": "from-branch\n"},
		},
		// Forward 6a: emptied dir moved to repo root -> blocks real overwrite and recovers.
		{
			name:       "dir_moved_to_root_blocks_real_overwrite",
			branch:     "feat/oldroot",
			dirRenMode: "true",
			baseFiles:  map[string]string{"oldroot/a.txt": "a\n"},
			branchOps: func(t *testing.T, wt string) {
				writeRelFiles(t, wt, map[string]string{"oldroot/c.ignored": "from-branch\n"})
				runGitPR(t, wt, "add", "-f", "oldroot/c.ignored")
				runGitPR(t, wt, "commit", "-m", "feat: add oldroot/c.ignored")
			},
			targetOps: func(t *testing.T, repo string) {
				runGitPR(t, repo, "mv", "oldroot/a.txt", "a.txt")
				runGitPR(t, repo, "commit", "-m", "refactor: oldroot -> root")
			},
			sentinel:  "c.ignored",
			sentinelB: "LOCAL-ROOT\n",
			wantBlock: true,
			wantAfter: map[string]string{"c.ignored": "from-branch\n"},
		},
		// Forward 6b: nested dir rename -> blocks real overwrite and recovers.
		{
			name:       "nested_dir_rename_blocks_real_overwrite",
			branch:     "feat/oldnest",
			dirRenMode: "true",
			baseFiles:  map[string]string{"oldnest/sub/a.txt": "a\n"},
			branchOps: func(t *testing.T, wt string) {
				writeRelFiles(t, wt, map[string]string{"oldnest/c.ignored": "from-branch\n"})
				runGitPR(t, wt, "add", "-f", "oldnest/c.ignored")
				runGitPR(t, wt, "commit", "-m", "feat: add oldnest/c.ignored")
			},
			targetOps: func(t *testing.T, repo string) {
				_ = os.MkdirAll(filepath.Join(repo, "newnest"), 0o755)
				runGitPR(t, repo, "mv", "oldnest", "newnest/moved")
				runGitPR(t, repo, "commit", "-m", "refactor: oldnest -> newnest/moved")
			},
			sentinel:  "newnest/moved/c.ignored",
			sentinelB: "LOCAL-NEST\n",
			wantBlock: true,
			wantAfter: map[string]string{"newnest/moved/c.ignored": "from-branch\n"},
		},
	})
}

func TestMergeLocalB1_ReverseDirRenameProtection(t *testing.T) {
	mvDir := func(src, dst string) func(t *testing.T, dir string) {
		return func(t *testing.T, dir string) {
			if p := filepath.Dir(dst); p != "." {
				_ = os.MkdirAll(filepath.Join(dir, filepath.FromSlash(p)), 0o755)
			}
			runGitPR(t, dir, "mv", src, dst)
			runGitPR(t, dir, "commit", "-m", "refactor: "+src+" -> "+dst)
		}
	}
	addTargetFile := func(rel, body string, force bool) func(t *testing.T, dir string) {
		return func(t *testing.T, dir string) {
			writeRelFiles(t, dir, map[string]string{rel: body})
			if force {
				runGitPR(t, dir, "add", "-f", rel)
			} else {
				runGitPR(t, dir, "add", rel)
			}
			runGitPR(t, dir, "commit", "-m", "feat: add "+rel)
		}
	}

	runDirRenameCases(t, []dirRenameCase{
		// Reverse 1: default (unset merge.directoryRenames) + normal filename ignored by .gitignore ->
		// blocks BEFORE merge (no deletion/false clean abort); removing sentinel yields native ERR_MERGE_CONFLICT.
		{
			name:   "reverse_default_unset_blocks_and_recovers_as_native_conflict",
			branch: "feat/rev-default",
			baseFiles: map[string]string{
				"olddir/a.txt": "a\n",
				".gitignore":   "*.ignored\nnewdir/c.txt\n",
			},
			branchOps:  mvDir("olddir", "newdir"),
			targetOps:  addTargetFile("olddir/c.txt", "FROM-TARGET-TRACKED\n", false),
			sentinel:   "newdir/c.txt",
			sentinelB:  "SECRET-REV-DEFAULT\n",
			wantBlock:  true,
			recoverErr: errcode.ErrMergeConflict,
			wantAfter:  map[string]string{"olddir/c.txt": "FROM-TARGET-TRACKED\n"},
		},
		// Reverse 2: explicit merge.directoryRenames=conflict -> blocks; removing sentinel yields native ERR_MERGE_CONFLICT.
		{
			name:       "reverse_conflict_mode_blocks_and_recovers_as_native_conflict",
			branch:     "feat/rev-conflict",
			dirRenMode: "conflict",
			baseFiles:  map[string]string{"olddir/a.txt": "a\n"},
			branchOps:  mvDir("olddir", "newdir"),
			targetOps:  addTargetFile("olddir/c.ignored", "FROM-TARGET-CONFLICT\n", true),
			sentinel:   "newdir/c.ignored",
			sentinelB:  "SECRET-REV-CONFLICT\n",
			wantBlock:  true,
			recoverErr: errcode.ErrMergeConflict,
			wantAfter:  map[string]string{"olddir/c.ignored": "FROM-TARGET-CONFLICT\n"},
		},
		// Reverse 3: merge.directoryRenames=true -> blocks BEFORE overwrite; removing sentinel merges cleanly to newdir/c.txt.
		{
			name:       "reverse_true_mode_blocks_and_recovers_merged",
			branch:     "feat/rev-true",
			dirRenMode: "true",
			baseFiles: map[string]string{
				"olddir/a.txt": "a\n",
				".gitignore":   "*.ignored\nnewdir/c.txt\n",
			},
			branchOps: mvDir("olddir", "newdir"),
			targetOps: addTargetFile("olddir/c.txt", "FROM-TARGET-TRUE\n", false),
			sentinel:  "newdir/c.txt",
			sentinelB: "SECRET-REV-TRUE\n",
			wantBlock: true,
			wantAfter: map[string]string{"newdir/c.txt": "FROM-TARGET-TRUE\n"},
		},
		// Reverse 4: candidate empties dir into repo root under default Git -> blocks; recovery is native ERR_MERGE_CONFLICT.
		{
			name:       "reverse_to_root_default_blocks_and_recovers_as_native_conflict",
			branch:     "feat/rev-root",
			baseFiles:  map[string]string{"oldroot/a.txt": "a\n"},
			branchOps:  mvDir("oldroot/a.txt", "a.txt"),
			targetOps:  addTargetFile("oldroot/c.ignored", "FROM-TARGET-ROOT\n", true),
			sentinel:   "c.ignored",
			sentinelB:  "SECRET-REV-ROOT\n",
			wantBlock:  true,
			recoverErr: errcode.ErrMergeConflict,
			wantAfter:  map[string]string{"oldroot/c.ignored": "FROM-TARGET-ROOT\n"},
		},
		// Reverse 5: candidate nested dir rename under default Git -> blocks; recovery is native ERR_MERGE_CONFLICT.
		{
			name:       "reverse_nested_default_blocks_and_recovers_as_native_conflict",
			branch:     "feat/rev-nest-def",
			baseFiles:  map[string]string{"oldnest/sub/a.txt": "a\n"},
			branchOps:  mvDir("oldnest", "newnest/moved"),
			targetOps:  addTargetFile("oldnest/c.ignored", "FROM-TARGET-NEST\n", true),
			sentinel:   "newnest/moved/c.ignored",
			sentinelB:  "SECRET-REV-NEST-DEF\n",
			wantBlock:  true,
			recoverErr: errcode.ErrMergeConflict,
			wantAfter:  map[string]string{"oldnest/c.ignored": "FROM-TARGET-NEST\n"},
		},
		// Reverse 6: candidate nested dir rename under true -> blocks; recovery merges cleanly to newnest/moved/c.ignored.
		{
			name:       "reverse_nested_true_blocks_and_recovers_merged",
			branch:     "feat/rev-nest-true",
			dirRenMode: "true",
			baseFiles:  map[string]string{"oldnest/sub/a.txt": "a\n"},
			branchOps:  mvDir("oldnest", "newnest/moved"),
			targetOps:  addTargetFile("oldnest/c.ignored", "FROM-TARGET-NEST\n", true),
			sentinel:   "newnest/moved/c.ignored",
			sentinelB:  "SECRET-REV-NEST-TRUE\n",
			wantBlock:  true,
			wantAfter:  map[string]string{"newnest/moved/c.ignored": "FROM-TARGET-NEST\n"},
		},
		// Reverse 7: target renames an existing file into olddir while candidate empties olddir -> blocks and recovers.
		{
			name:       "reverse_target_rename_into_olddir_true_blocks_and_recovers",
			branch:     "feat/rev-ren-into",
			dirRenMode: "true",
			baseFiles: map[string]string{
				"olddir/a.txt": "a\n",
				"other/x.txt":  "FROM-OTHER\n",
				".gitignore":   "*.ignored\nnewdir/x.txt\n",
			},
			branchOps: mvDir("olddir", "newdir"),
			targetOps: mvDir("other/x.txt", "olddir/x.txt"),
			sentinel:  "newdir/x.txt",
			sentinelB: "SECRET-REV-RENINTO\n",
			wantBlock: true,
			wantAfter: map[string]string{"newdir/x.txt": "FROM-OTHER\n"},
		},
		// Reverse 8: candidate partial move (olddir/keep.txt stays) must NOT falsely block unrelated ignored file.
		{
			name:   "reverse_partial_move_allows_unrelated_ignored",
			branch: "feat/rev-partial",
			baseFiles: map[string]string{
				"olddir/a.txt":    "a\n",
				"olddir/keep.txt": "keep\n",
			},
			branchOps: mvDir("olddir/a.txt", "newdir/a.txt"),
			targetOps: addTargetFile("olddir/c.ignored", "FROM-TARGET-PARTIAL\n", true),
			sentinel:  "newdir/c.ignored",
			sentinelB: "KEEP-REV-PARTIAL\n",
			wantAfter: map[string]string{"olddir/c.ignored": "FROM-TARGET-PARTIAL\n"},
		},
		// Reverse 9: merge.directoryRenames=false (no extra git-config read, symmetric with forward):
		// conservatively blocks with zero file loss; after removing sentinel merges cleanly keeping olddir/c.txt in olddir.
		{
			name:       "reverse_false_mode_conservative_blocks_and_recovers_in_olddir",
			branch:     "feat/rev-false",
			dirRenMode: "false",
			baseFiles: map[string]string{
				"olddir/a.txt": "a\n",
				".gitignore":   "*.ignored\nnewdir/c.txt\n",
			},
			branchOps:  mvDir("olddir", "newdir"),
			targetOps:  addTargetFile("olddir/c.txt", "FROM-TARGET-FALSE\n", false),
			sentinel:   "newdir/c.txt",
			sentinelB:  "SECRET-REV-FALSE\n",
			wantBlock:  true,
			wantAfter:  map[string]string{"olddir/c.txt": "FROM-TARGET-FALSE\n"},
			wantAbsent: []string{"newdir/c.txt"},
		},
	})
}
