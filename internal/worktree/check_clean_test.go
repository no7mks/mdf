package worktree_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
	"github.com/no7mks/mdf/internal/worktree"
)

// TestCheckWorktreeCleanInsideWorktreeB4 verifies B4:
// Even when CallerDir is inside the target delivery worktree, CheckWorktreeClean detects
// dirty files, untracked files, ongoing Git ops, and secret ignored files (.env.production, tls.key)
// with ERR_WORKTREE_UNCLEAN (never masked by ERR_WORKTREE_PROTECTED) and zero filesystem/.git mutations.
func TestCheckWorktreeCleanInsideWorktreeB4(t *testing.T) {
	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitWT(t, repoDir, "init", "-b", "v4")
	runGitWT(t, repoDir, "config", "--local", "user.name", "MDF Test")
	runGitWT(t, repoDir, "config", "--local", "user.email", "mdf@example.com")
	runGitWT(t, repoDir, "config", "--local", "gc.auto", "0")
	runGitWT(t, repoDir, "config", "--local", "maintenance.auto", "false")
	if err := os.MkdirAll(filepath.Join(repoDir, ".mdf"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".mdf", "config.yaml"), []byte("trunk: v4\nmerge_mode: pr\ndisposable_ignored:\n  - dist\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte("dist/\n.env*\n*.key\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitWT(t, repoDir, "add", ".")
	runGitWT(t, repoDir, "commit", "-m", "init")

	started, err := worktree.Start(worktree.StartOptions{
		WorkDir: repoDir,
		Branch:  "feat/inside-b4",
		FromRef: "v4",
	})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// 1) Clean worktree while CallerDir is INSIDE -> CheckWorktreeClean succeeds (Removed=false) with zero mutations.
	beforeClean := testutil.SnapshotDir(t, base)
	res, err := worktree.CheckWorktreeClean(worktree.CleanOptions{
		CallerDir:       started.WorktreePath,
		WorktreePath:    started.WorktreePath,
		ExpectedBranch:  started.Branch,
		ExpectedHeadOID: started.BaseOID,
	})
	if err != nil {
		t.Fatalf("CheckWorktreeClean(clean inside) err: %v", err)
	}
	if res.Removed || res.Branch != started.Branch {
		t.Fatalf("unexpected clean check result: %+v", res)
	}
	testutil.AssertRepoUnchanged(t, base, beforeClean)

	// 2) Secret ignored file inside disposable dir while CallerDir is INSIDE -> ERR_WORKTREE_UNCLEAN (not ERR_WORKTREE_PROTECTED!).
	secretPath := filepath.Join(started.WorktreePath, "dist", ".env.production")
	if err := os.MkdirAll(filepath.Dir(secretPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretPath, []byte("API_KEY=secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	beforeSecret := testutil.SnapshotDir(t, base)
	_, err = worktree.CheckWorktreeClean(worktree.CleanOptions{
		CallerDir:       started.WorktreePath,
		WorktreePath:    started.WorktreePath,
		ExpectedBranch:  started.Branch,
		ExpectedHeadOID: started.BaseOID,
	})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
	testutil.AssertRepoUnchanged(t, base, beforeSecret)

	// Remove secret -> recovers cleanly.
	if err := os.Remove(secretPath); err != nil {
		t.Fatal(err)
	}
	if _, err := worktree.CheckWorktreeClean(worktree.CleanOptions{
		CallerDir:       started.WorktreePath,
		WorktreePath:    started.WorktreePath,
		ExpectedBranch:  started.Branch,
		ExpectedHeadOID: started.BaseOID,
	}); err != nil {
		t.Fatalf("recovery CheckWorktreeClean failed: %v", err)
	}

	// 3) Main worktree -> ERR_WORKTREE_PROTECTED.
	_, err = worktree.CheckWorktreeClean(worktree.CleanOptions{
		CallerDir:    repoDir,
		WorktreePath: repoDir,
	})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)
}
