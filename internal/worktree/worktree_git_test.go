package worktree_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/store"
	"github.com/no7mks/mdf/internal/testutil"
	"github.com/no7mks/mdf/internal/worktree"
)

func runGitWT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v in %s failed: %v\nstdout: %s\nstderr: %s", args, dir, err, stdout.String(), stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "mdf-worktree-test-cfg-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "mkdir temp cfg: %v\n", err)
		os.Exit(1)
	}
	_ = os.Setenv("MDF_CONFIG_HOME", dir)
	_ = os.Setenv("XDG_CONFIG_HOME", dir)
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func appendGitConfigWT(t *testing.T, cfgPath, extra string) {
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

func isolateUserCfgWT(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("MDF_CONFIG_HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	return dir
}

func initV4Repo(t *testing.T, wsRoot, name string) string {
	t.Helper()
	repo := filepath.Join(wsRoot, name)
	if err := os.MkdirAll(filepath.Join(repo, ".mdf"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGitWT(t, repo, "init", "-b", "v4")
	appendGitConfigWT(t, filepath.Join(repo, ".git", "config"),
		"\n[user]\n\tname = MDF Test\n\temail = mdf-test@example.invalid\n[commit]\n\tgpgsign = false\n[tag]\n\tgpgsign = false\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n")

	cfg := "trunk: v4\nmerge_mode: pr\ndisposable_ignored:\n  - build\n  - dist/*.tmp\nsource_roots:\n  - pkg\nmodules:\n  core:\n    path: pkg/core\n    test_cmd: \"go test ./pkg/core\"\n    lint_cmd: \"go vet ./pkg/core\"\n    parallel: true\n"
	if err := os.WriteFile(filepath.Join(repo, ".mdf", "config.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".env\n.env.*\n*.key\n*.KEY\n.ENV\nbuild/\ndist/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "pkg", "core"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pkg", "core", "core.go"), []byte("package core\n\nfunc V() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitWT(t, repo, "add", ".")
	runGitWT(t, repo, "commit", "-m", "chore: seed v4 repo")
	return repo
}

func TestGitStartAndLinkedCommonDirTopology(t *testing.T) {
	isolateUserCfgWT(t)

	// 1) Normal repo: start from main root, subdir, and linked worktree all converge to sibling <repo>-worktrees/<slug>.
	t.Run("normal repo and linked worktree convergence", func(t *testing.T) {
		wsRoot := t.TempDir()
		repo := initV4Repo(t, wsRoot, "myrepo")
		canonRepo := worktree.CanonicalPath(repo)
		wantWTDir := filepath.Join(filepath.Dir(canonRepo), "myrepo-worktrees")

		// Start from subdir inside main repo.
		resA, err := worktree.Start(worktree.StartOptions{
			WorkDir:  filepath.Join(repo, "pkg", "core"),
			Branch:   "feat/alpha",
			IssueRef: "#115",
		})
		if err != nil {
			t.Fatalf("Start(feat/alpha) failed: %v", err)
		}
		wantPathA := filepath.Join(wantWTDir, "feat-alpha")
		if resA.WorktreePath != wantPathA || resA.Slug != "feat-alpha" || resA.TargetRef != "v4" || resA.IssueRef != "#115" {
			t.Fatalf("unexpected StartResult A: %+v", resA)
		}

		// Verify DiscoverRepo identifies .git gitfile and shared common-dir.
		discA, err := gitprobe.DiscoverRepo(resA.WorktreePath)
		if err != nil {
			t.Fatalf("DiscoverRepo(feat-alpha) failed: %v", err)
		}
		discMain, err := gitprobe.DiscoverRepo(repo)
		if err != nil {
			t.Fatalf("DiscoverRepo(main) failed: %v", err)
		}
		if worktree.CanonicalPath(discA.CommonDir) != worktree.CanonicalPath(discMain.CommonDir) {
			t.Fatalf("CommonDir mismatch: linked=%q main=%q", discA.CommonDir, discMain.CommonDir)
		}

		// Verify store delivery state persisted under common-dir and readable.
		exists, stPath, err := store.StatSlug(discA.CommonDir, "feat-alpha")
		if err != nil || !exists || stPath == "" {
			t.Fatalf("expected delivery state for feat-alpha, got exists=%v path=%q err=%v", exists, stPath, err)
		}

		// Corrupt <slug>.json for feat-beta before Start -> SOUL: auto-rebuild without conflict.
		betaStore, err := store.Open(discMain.CommonDir, "feat-beta")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(betaStore.Path()), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(betaStore.Path(), []byte("{corrupted json"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Start second branch FROM INSIDE the first linked worktree -> must NOT nest <slug>-worktrees!
		resB, err := worktree.Start(worktree.StartOptions{
			WorkDir: resA.WorktreePath,
			Branch:  "feat/beta",
		})
		if err != nil {
			t.Fatalf("Start(feat/beta) from linked worktree failed: %v", err)
		}
		wantPathB := filepath.Join(wantWTDir, "feat-beta")
		if resB.WorktreePath != wantPathB {
			t.Fatalf("expected sibling %q, got %q (nested worktrees bug)", wantPathB, resB.WorktreePath)
		}
		rawSec, secOK, secCorrupt, err := betaStore.ReadSection("worktree")
		if err != nil || !secOK || secCorrupt {
			t.Fatalf("expected rebuilt worktree section, got ok=%v corrupt=%v err=%v", secOK, secCorrupt, err)
		}
		var meta worktree.DeliveryMeta
		if err := json.Unmarshal(rawSec, &meta); err != nil || meta.Branch != "feat/beta" || !meta.CreatedByMDF {
			t.Fatalf("unexpected rebuilt DeliveryMeta: %+v err=%v", meta, err)
		}
	})

	// 2) Bare repo: from external cwd, bare root, bare/refs subdir, and derived linked worktree.
	t.Run("bare repo topology convergence from any cwd", func(t *testing.T) {
		wsRoot := t.TempDir()
		seed := initV4Repo(t, wsRoot, "seed")
		bareRepo := filepath.Join(wsRoot, "origin.git")
		runGitWT(t, wsRoot, "clone", "--bare", seed, bareRepo)

		canonBare := worktree.CanonicalPath(bareRepo)
		wantWTDir := filepath.Join(filepath.Dir(canonBare), "origin-worktrees")

		// Change process cwd to completely unrelated temp dir to prove zero cwd drift.
		outside := t.TempDir()
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(outside); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })

		// From bare root.
		topoRoot, err := worktree.ResolveTopology(bareRepo, nil)
		if err != nil {
			t.Fatalf("ResolveTopology(bare) failed: %v", err)
		}
		if topoRoot.WorktreesDir != wantWTDir || !topoRoot.CurrentIsBare || !topoRoot.MainIsBare {
			t.Fatalf("unexpected bare root topology: %+v wantWTDir=%q", topoRoot, wantWTDir)
		}

		// From bare refs/ subdirectory.
		topoSub, err := worktree.ResolveTopology(filepath.Join(bareRepo, "refs"), nil)
		if err != nil {
			t.Fatalf("ResolveTopology(bare/refs) failed: %v", err)
		}
		if topoSub.WorktreesDir != wantWTDir || topoSub.CommonDir != topoRoot.CommonDir {
			t.Fatalf("bare subdir drifted: %+v", topoSub)
		}

		// Start from bare/refs subdir (reads trunk: v4 via HEAD:.mdf/config.yaml).
		res, err := worktree.Start(worktree.StartOptions{
			WorkDir: filepath.Join(bareRepo, "refs"),
			Branch:  "feat/bare-one",
		})
		if err != nil {
			t.Fatalf("Start from bare repo failed: %v", err)
		}
		wantPath := filepath.Join(wantWTDir, "feat-bare-one")
		if res.WorktreePath != wantPath || res.TargetRef != "v4" {
			t.Fatalf("unexpected bare StartResult: %+v", res)
		}

		// ResolveTopology from derived linked worktree converges identically.
		topoLinked, err := worktree.ResolveTopology(res.WorktreePath, nil)
		if err != nil {
			t.Fatalf("ResolveTopology(bare linked) failed: %v", err)
		}
		if topoLinked.WorktreesDir != wantWTDir || topoLinked.CommonDir != topoRoot.CommonDir || topoLinked.CurrentIsBare {
			t.Fatalf("bare linked topology mismatch: %+v", topoLinked)
		}
	})
}

func TestGitToDeployIdempotentNoDrift(t *testing.T) {
	t.Parallel()
	wsRoot := t.TempDir()
	repo := initV4Repo(t, wsRoot, "app")
	initialTrunkOID := runGitWT(t, repo, "rev-parse", "v4")

	// First mdf to deploy creates sibling detached HEAD worktree at current trunk.
	first, err := worktree.To(worktree.ToOptions{WorkDir: repo, Target: "deploy"})
	if err != nil {
		t.Fatalf("first To(deploy) failed: %v", err)
	}
	wantDeploy := filepath.Join(filepath.Dir(worktree.CanonicalPath(repo)), "app-worktrees", "deploy")
	if first.WorktreePath != wantDeploy || !first.Created || !first.Detached || first.BranchKind != scope.BranchDeploy || first.HeadOID != initialTrunkOID {
		t.Fatalf("unexpected first To(deploy): %+v", first)
	}
	// Main repo must still be on v4.
	if gotBranch := runGitWT(t, repo, "branch", "--show-current"); gotBranch != "v4" {
		t.Fatalf("main repo branch changed to %q", gotBranch)
	}

	// Write private ignored config and untracked files in deploy worktree.
	envFile := filepath.Join(first.WorktreePath, ".env.production")
	keyFile := filepath.Join(first.WorktreePath, "certs", "tls.key")
	untrackedFile := filepath.Join(first.WorktreePath, "local-note.txt")
	if err := os.MkdirAll(filepath.Dir(keyFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envFile, []byte("SECRET=keep-me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, []byte("PRIVATE-KEY-BYTES\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(untrackedFile, []byte("local deploy state\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Advance trunk in main repo by 2 commits.
	for i := 0; i < 2; i++ {
		if err := os.WriteFile(filepath.Join(repo, "pkg", "core", "core.go"), []byte("package core\n\nfunc V() int { return "+string(rune('2'+i))+" }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitWT(t, repo, "commit", "-am", "feat: advance trunk")
	}
	newTrunkOID := runGitWT(t, repo, "rev-parse", "v4")
	if newTrunkOID == initialTrunkOID {
		t.Fatal("trunk did not advance")
	}

	// Re-enter from main repo AND from inside deploy worktree: ZERO drift and ZERO writes!
	for _, wd := range []string{repo, first.WorktreePath} {
		before := testutil.SnapshotDir(t, wsRoot)
		reenter, err := worktree.To(worktree.ToOptions{WorkDir: wd, Target: "deploy"})
		if err != nil {
			t.Fatalf("reenter To(deploy) from %s failed: %v", wd, err)
		}
		testutil.AssertRepoUnchanged(t, wsRoot, before)
		if reenter.Created || !reenter.Detached || reenter.BranchKind != scope.BranchDeploy || reenter.HeadOID != initialTrunkOID {
			t.Fatalf("deploy drifted on reenter from %s: %+v want HeadOID=%s", wd, reenter, initialTrunkOID)
		}
	}

	// Verify private files byte-identical.
	if b, err := os.ReadFile(envFile); err != nil || string(b) != "SECRET=keep-me\n" {
		t.Fatalf(".env.production corrupted: %q %v", string(b), err)
	}
	if b, err := os.ReadFile(keyFile); err != nil || string(b) != "PRIVATE-KEY-BYTES\n" {
		t.Fatalf("tls.key corrupted: %q %v", string(b), err)
	}

	// Accidental named branch checkout in deploy: dirty tracked blocks (N-2B-06), clean detaches in-place without drifting to trunk.
	runGitWT(t, first.WorktreePath, "checkout", "-b", "temp/accidental")
	if err := os.WriteFile(filepath.Join(first.WorktreePath, "pkg", "core", "core.go"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	beforeDirty := testutil.SnapshotDir(t, wsRoot)
	_, err = worktree.To(worktree.ToOptions{WorkDir: repo, Target: "deploy"})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
	testutil.AssertRepoUnchanged(t, wsRoot, beforeDirty)

	// Clean tracked modification (keep .env and untracked!) -> recovers by detaching in-place at initialTrunkOID.
	runGitWT(t, first.WorktreePath, "checkout", "--", "pkg/core/core.go")
	recovered, err := worktree.To(worktree.ToOptions{WorkDir: repo, Target: "deploy"})
	if err != nil {
		t.Fatalf("recovery To(deploy) failed: %v", err)
	}
	if !recovered.Detached || recovered.HeadOID != initialTrunkOID {
		t.Fatalf("expected in-place detach at %s, got %+v", initialTrunkOID, recovered)
	}
	if b, err := os.ReadFile(envFile); err != nil || string(b) != "SECRET=keep-me\n" {
		t.Fatalf(".env.production lost after detach recovery: %q %v", string(b), err)
	}

	// N-2B-05: Stale prunable deploy record returns ERR_WORKTREE_CONFLICT with git worktree prune hint.
	if err := os.RemoveAll(first.WorktreePath); err != nil {
		t.Fatal(err)
	}
	beforePrunable := testutil.SnapshotDir(t, wsRoot)
	_, err = worktree.To(worktree.ToOptions{WorkDir: repo, Target: "deploy"})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeConflict)
	if !strings.Contains(err.Error(), "git worktree prune") {
		t.Errorf("expected git worktree prune hint in error, got: %v", err)
	}
	testutil.AssertRepoUnchanged(t, wsRoot, beforePrunable)

	// Paired recovery: prune then To(deploy) succeeds.
	runGitWT(t, repo, "worktree", "prune")
	recreated, err := worktree.To(worktree.ToOptions{WorkDir: repo, Target: "deploy"})
	if err != nil || !recreated.Created || !recreated.Detached {
		t.Fatalf("recreated deploy failed: %+v err=%v", recreated, err)
	}
}

func TestGitToNormalBranchAndPairedNegatives(t *testing.T) {
	t.Parallel()
	wsRoot := t.TempDir()
	repo := initV4Repo(t, wsRoot, "svc")

	// Create local branch without worktree.
	runGitWT(t, repo, "branch", "feat/existing", "v4")

	// N-2B-04: unknown branch fails with ERR_TARGET_NOT_FOUND and zero writes (never creates branch).
	before := testutil.SnapshotDir(t, wsRoot)
	_, err := worktree.To(worktree.ToOptions{WorkDir: repo, Target: "feat/nonexistent"})
	testutil.AssertErrCode(t, err, errcode.ErrTargetNotFound)
	testutil.AssertRepoUnchanged(t, wsRoot, before)

	// Valid existing local branch without worktree creates sibling worktree.
	res, err := worktree.To(worktree.ToOptions{WorkDir: repo, Target: "feat/existing"})
	if err != nil || !res.Created || res.Branch != "feat/existing" {
		t.Fatalf("To(feat/existing) failed: %+v err=%v", res, err)
	}

	// Re-enter by slug name reuses without creating.
	res2, err := worktree.To(worktree.ToOptions{WorkDir: repo, Target: "feat-existing"})
	if err != nil || res2.Created || res2.WorktreePath != res.WorktreePath {
		t.Fatalf("To(feat-existing) reuse failed: %+v err=%v", res2, err)
	}

	// Alias "trunk" resolves to configured trunk (v4) in main worktree.
	resTrunk, err := worktree.To(worktree.ToOptions{WorkDir: res.WorktreePath, Target: "trunk"})
	if err != nil || resTrunk.Created || resTrunk.Branch != "v4" {
		t.Fatalf("To(trunk) failed: %+v err=%v", resTrunk, err)
	}

	// N-2B-05: Ambiguous slug match across two manually created worktrees.
	runGitWT(t, repo, "worktree", "add", "-b", "feat/a-b", filepath.Join(wsRoot, "svc-worktrees", "wt1"), "v4")
	runGitWT(t, repo, "worktree", "add", "-b", "feat-a/b", filepath.Join(wsRoot, "svc-worktrees", "wt2"), "v4")
	beforeAmb := testutil.SnapshotDir(t, wsRoot)
	_, err = worktree.To(worktree.ToOptions{WorkDir: repo, Target: "feat-a-b"})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeConflict)
	testutil.AssertRepoUnchanged(t, wsRoot, beforeAmb)

	// Paired recovery: exact branch name disambiguates.
	exact, err := worktree.To(worktree.ToOptions{WorkDir: repo, Target: "feat/a-b"})
	if err != nil || exact.Branch != "feat/a-b" {
		t.Fatalf("exact To(feat/a-b) recovery failed: %+v err=%v", exact, err)
	}
}

func TestGitCleanWorktreePairedNegatives(t *testing.T) {
	t.Parallel()
	wsRoot := t.TempDir()
	repo := initV4Repo(t, wsRoot, "proj")

	// Prepare deploy worktree and a support permanent branch worktree.
	deployRes, err := worktree.To(worktree.ToOptions{WorkDir: repo, Target: "deploy"})
	if err != nil {
		t.Fatal(err)
	}
	runGitWT(t, repo, "worktree", "add", "-b", "support/1.2", filepath.Join(wsRoot, "proj-worktrees", "support-1.2"), "v4")

	// N-2B-07: Protected boundaries (main, deploy, permanent branch, locked, CallerDir inside, mismatched identity, unmerged).
	t.Run("N-2B-07 protected boundaries and sibling CallerDir isolation", func(t *testing.T) {
		wtA, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/a"})
		if err != nil {
			t.Fatal(err)
		}
		wtA2, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/a-2"})
		if err != nil {
			t.Fatal(err)
		}

		// Add an unmerged commit on feat/a.
		if err := os.WriteFile(filepath.Join(wtA.WorktreePath, "pkg", "core", "core.go"), []byte("package core\n\nfunc V() int { return 9 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitWT(t, wtA.WorktreePath, "commit", "-am", "feat: unmerged")
		headA := runGitWT(t, wtA.WorktreePath, "rev-parse", "HEAD")

		before := testutil.SnapshotDir(t, wsRoot)

		// Main worktree, deploy worktree, permanent support branch.
		for _, p := range []string{repo, deployRes.WorktreePath, filepath.Join(wsRoot, "proj-worktrees", "support-1.2")} {
			_, err := worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: p, CallerDir: repo})
			testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)
			testutil.AssertRepoUnchanged(t, wsRoot, before)
		}

		// CallerDir inside target worktree (root and subdir).
		for _, caller := range []string{wtA.WorktreePath, filepath.Join(wtA.WorktreePath, "pkg")} {
			_, err := worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: wtA.WorktreePath, CallerDir: caller})
			testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)
			testutil.AssertRepoUnchanged(t, wsRoot, before)
		}

		// Mismatched ExpectedBranch / ExpectedHeadOID / RequireMergedInto.
		_, err = worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: wtA.WorktreePath, CallerDir: repo, ExpectedBranch: "feat/other"})
		testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)
		_, err = worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: wtA.WorktreePath, CallerDir: repo, ExpectedHeadOID: "1111111111111111111111111111111111111111"})
		testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)
		_, err = worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: wtA.WorktreePath, CallerDir: repo, RequireMergedInto: "v4"})
		testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)
		testutil.AssertRepoUnchanged(t, wsRoot, before)

		// Locked worktree.
		runGitWT(t, repo, "worktree", "lock", wtA.WorktreePath)
		beforeLocked := testutil.SnapshotDir(t, wsRoot)
		_, err = worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: wtA.WorktreePath, CallerDir: repo})
		testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)
		testutil.AssertRepoUnchanged(t, wsRoot, beforeLocked)
		runGitWT(t, repo, "worktree", "unlock", wtA.WorktreePath)

		// Paired recovery: CallerDir in sibling prefix feat-a-2 MUST NOT block removing feat-a!
		cleanRes, err := worktree.CleanWorktree(worktree.CleanOptions{
			WorktreePath:    wtA.WorktreePath,
			CallerDir:       wtA2.WorktreePath,
			ExpectedBranch:  "feat/a",
			ExpectedHeadOID: headA,
		})
		if err != nil || !cleanRes.Removed {
			t.Fatalf("expected CleanWorktree(feat/a) with CallerDir=feat-a-2 to succeed, got %+v err=%v", cleanRes, err)
		}
		// Clean up feat/a-2 as well (merged into v4).
		if _, err := worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: wtA2.WorktreePath, CallerDir: repo, RequireMergedInto: "v4"}); err != nil {
			t.Fatalf("CleanWorktree(feat/a-2) failed: %v", err)
		}
	})

	// N-2B-08: Dirty staged (incl. rename), unstaged, untracked.
	t.Run("N-2B-08 dirty staged rename unstaged untracked", func(t *testing.T) {
		wt, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/dirty"})
		if err != nil {
			t.Fatal(err)
		}

		// Untracked file.
		untracked := filepath.Join(wt.WorktreePath, "note.txt")
		if err := os.WriteFile(untracked, []byte("hi\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		before := testutil.SnapshotDir(t, wsRoot)
		_, err = worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: wt.WorktreePath, CallerDir: repo})
		testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
		testutil.AssertRepoUnchanged(t, wsRoot, before)
		_ = os.Remove(untracked)

		// Staged rename (verifies --no-renames handling).
		runGitWT(t, wt.WorktreePath, "mv", "pkg/core/core.go", "pkg/core/core2.go")
		beforeRen := testutil.SnapshotDir(t, wsRoot)
		_, err = worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: wt.WorktreePath, CallerDir: repo})
		testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
		testutil.AssertRepoUnchanged(t, wsRoot, beforeRen)

		// Paired recovery: reset rename -> CleanWorktree succeeds.
		runGitWT(t, wt.WorktreePath, "reset", "--hard", "HEAD")
		if _, err := worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: wt.WorktreePath, CallerDir: repo}); err != nil {
			t.Fatalf("recovery CleanWorktree failed: %v", err)
		}
	})

	// N-2B-09: Ongoing Git ops (MERGE_HEAD, rebase-merge, CHERRY_PICK_HEAD, BISECT_LOG).
	t.Run("N-2B-09 ongoing git ops", func(t *testing.T) {
		wt, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/op"})
		if err != nil {
			t.Fatal(err)
		}
		wtRepo, err := gitprobe.DiscoverRepo(wt.WorktreePath)
		if err != nil {
			t.Fatal(err)
		}

		for _, marker := range []string{"MERGE_HEAD", "rebase-merge", "CHERRY_PICK_HEAD", "BISECT_LOG"} {
			mp := filepath.Join(wtRepo.GitDir, marker)
			if err := os.WriteFile(mp, []byte("x\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			before := testutil.SnapshotDir(t, wsRoot)
			_, err = worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: wt.WorktreePath, CallerDir: repo})
			testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
			testutil.AssertRepoUnchanged(t, wsRoot, before)
			_ = os.Remove(mp)
		}

		// Paired recovery after clearing ongoing op.
		if _, err := worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: wt.WorktreePath, CallerDir: repo}); err != nil {
			t.Fatalf("recovery CleanWorktree failed: %v", err)
		}
	})

	// N-2B-10: Ignored secrets (.env, .ENV, server.KEY), secrets nested in disposable_ignored (build/.env, build/TLS.KEY), unreadable dir, and allowed disposable_ignored.
	t.Run("N-2B-10 ignored secrets and disposable whitelist", func(t *testing.T) {
		wt, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/secrets"})
		if err != nil {
			t.Fatal(err)
		}

		// Disposable build/cache.tmp stays present throughout; secret files should block, removing secrets allows clean removal!
		buildDir := filepath.Join(wt.WorktreePath, "build")
		if err := os.MkdirAll(buildDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(buildDir, "cache.tmp"), []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		secretPaths := []string{
			filepath.Join(wt.WorktreePath, ".env"),
			filepath.Join(wt.WorktreePath, ".ENV"),
			filepath.Join(wt.WorktreePath, "server.KEY"),
			filepath.Join(buildDir, ".env"),
			filepath.Join(buildDir, "TLS.KEY"),
		}
		for _, sp := range secretPaths {
			if err := os.WriteFile(sp, []byte("secret\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			before := testutil.SnapshotDir(t, wsRoot)
			_, err = worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: wt.WorktreePath, CallerDir: repo})
			testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
			testutil.AssertRepoUnchanged(t, wsRoot, before)
			if err := os.Remove(sp); err != nil {
				t.Fatal(err)
			}
		}

		// Unreadable subdir inside disposable_ignored must fail-closed (skip on Windows or root).
		if runtime.GOOS != "windows" && os.Geteuid() != 0 {
			lockedSub := filepath.Join(buildDir, "unreadable")
			if err := os.MkdirAll(lockedSub, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(lockedSub, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(lockedSub, 0o755) })
			_, err = worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: wt.WorktreePath, CallerDir: repo})
			testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
			if err := os.Chmod(lockedSub, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		// Paired recovery: with only build/cache.tmp (in disposable_ignored), CleanWorktree succeeds without --force!
		if _, err := worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: wt.WorktreePath, CallerDir: repo}); err != nil {
			t.Fatalf("expected CleanWorktree with pure disposable_ignored to succeed: %v", err)
		}
	})

	// Paired ownership guard: manual sibling, mdf to, and same-path native rebuild must not authorize CleanWorktree.
	t.Run("ownership guard blocks manual, to, and rebuilt worktrees with paired recovery", func(t *testing.T) {
		runGitWT(t, repo, "branch", "backup/manual", "v4")
		manualWT := filepath.Join(wsRoot, "proj-worktrees", "backup-manual")
		runGitWT(t, repo, "worktree", "add", manualWT, "backup/manual")

		runGitWT(t, repo, "branch", "backup/via-to", "v4")
		toWT, err := worktree.To(worktree.ToOptions{WorkDir: repo, Target: "backup/via-to"})
		if err != nil {
			t.Fatal(err)
		}

		stReb, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/rebuild"})
		if err != nil {
			t.Fatal(err)
		}
		runGitWT(t, repo, "worktree", "remove", stReb.WorktreePath)
		runGitWT(t, repo, "worktree", "add", stReb.WorktreePath, "feat/rebuild")

		before := testutil.SnapshotDir(t, wsRoot)
		for _, p := range []string{manualWT, toWT.WorktreePath, stReb.WorktreePath} {
			_, err := worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: p, CallerDir: repo})
			testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)
			testutil.AssertRepoUnchanged(t, wsRoot, before)
		}

		// Clean up non-MDF test trees; paired recovery: fresh Start cleans cleanly even after wiping delivery store.
		for _, p := range []string{manualWT, toWT.WorktreePath, stReb.WorktreePath} {
			runGitWT(t, repo, "worktree", "remove", p)
		}
		wtOwned, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/owned-ok"})
		if err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(wtOwned.StorePath)
		if res, err := worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: wtOwned.WorktreePath, CallerDir: repo}); err != nil || !res.Removed {
			t.Fatalf("expected owned Start worktree to clean after store wipe, got %+v err=%v", res, err)
		}
	})
}

func TestGitSquashTreeIdenticalAndNoRebaseOrPush(t *testing.T) {
	isolateUserCfgWT(t)

	// 1) Multi-commit squash with add/modify/delete, 100755 exec bit, 120000 symlink, ignored .env preserved, 0 rebase & 0 push.
	t.Run("linear squash preserves tree, exec bit, symlink, ignored .env, zero rebase/push", func(t *testing.T) {
		wsRoot := t.TempDir()
		repo := initV4Repo(t, wsRoot, "sq")
		wt, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/linear"})
		if err != nil {
			t.Fatal(err)
		}

		// Commit 1: add exec script & symlink.
		script := filepath.Join(wt.WorktreePath, "run.sh")
		if err := os.WriteFile(script, []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("run.sh", filepath.Join(wt.WorktreePath, "run-link")); err != nil {
			t.Fatal(err)
		}
		runGitWT(t, wt.WorktreePath, "add", ".")
		runGitWT(t, wt.WorktreePath, "commit", "-m", "feat: add script and link")

		// Commit 2: modify core.go & add temp.txt.
		if err := os.WriteFile(filepath.Join(wt.WorktreePath, "pkg", "core", "core.go"), []byte("package core\n\nfunc V() int { return 42 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt.WorktreePath, "temp.txt"), []byte("temp\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitWT(t, wt.WorktreePath, "add", ".")
		runGitWT(t, wt.WorktreePath, "commit", "-m", "feat: update core")

		// Commit 3: delete temp.txt.
		runGitWT(t, wt.WorktreePath, "rm", "temp.txt")
		runGitWT(t, wt.WorktreePath, "commit", "-m", "chore: drop temp")

		// Pure gitignored .env MUST NOT block squash and MUST survive untouched.
		envFile := filepath.Join(wt.WorktreePath, ".env")
		if err := os.WriteFile(envFile, []byte("LOCAL=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		oldTree := runGitWT(t, wt.WorktreePath, "rev-parse", "HEAD^{tree}")
		baseOID := runGitWT(t, wt.WorktreePath, "rev-parse", "v4")

		// Dry-run makes zero writes.
		beforeDry := testutil.SnapshotDir(t, wsRoot)
		dryRes, err := worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath, DryRun: true})
		if err != nil {
			t.Fatalf("dry-run Squash failed: %v", err)
		}
		testutil.AssertRepoUnchanged(t, wsRoot, beforeDry)
		if !dryRes.DryRun || dryRes.Noop || dryRes.SquashedCount != 3 || dryRes.EffectiveBaseOID != baseOID {
			t.Fatalf("unexpected dry-run result: %+v", dryRes)
		}

		// Real squash under GitCallCounter: assert zero rebase and zero push!
		counter := testutil.NewGitCallCounter(t)
		var sqRes worktree.SquashResult
		counter.WithPATH(t, func() {
			sqRes, err = worktree.Squash(worktree.SquashOptions{
				WorkDir: wt.WorktreePath,
				Message: "feat(core): squash linear commits",
			})
		})
		if err != nil {
			t.Fatalf("Squash failed: %v", err)
		}
		calls := counter.ReadAndReset()
		for _, c := range calls {
			fields := strings.Fields(c)
			for _, f := range fields {
				if f == "rebase" || f == "push" {
					t.Fatalf("forbidden git subcommand %q invoked: %v", f, calls)
				}
			}
		}

		newTree := runGitWT(t, wt.WorktreePath, "rev-parse", "HEAD^{tree}")
		if newTree != oldTree || sqRes.TreeOID != oldTree {
			t.Fatalf("tree mismatch: old=%s new=%s res=%s", oldTree, newTree, sqRes.TreeOID)
		}
		if sqRes.Noop || sqRes.SquashedCount != 3 || sqRes.NewHeadOID == sqRes.OldHeadOID {
			t.Fatalf("unexpected SquashResult: %+v", sqRes)
		}
		if parent := runGitWT(t, wt.WorktreePath, "rev-parse", "HEAD^1"); parent != baseOID {
			t.Fatalf("expected single parent %s, got %s", baseOID, parent)
		}
		if b, err := os.ReadFile(envFile); err != nil || string(b) != "LOCAL=1\n" {
			t.Fatalf(".env altered after squash: %q %v", string(b), err)
		}

		// Re-running Squash now (1 commit) is safe zero-write Noop.
		beforeNoop := testutil.SnapshotDir(t, wsRoot)
		noopRes, err := worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath})
		if err != nil {
			t.Fatalf("noop Squash failed: %v", err)
		}
		testutil.AssertRepoUnchanged(t, wsRoot, beforeNoop)
		if !noopRes.Noop || noopRes.NoopReason != "fewer_than_two_commits" {
			t.Fatalf("unexpected noop result: %+v", noopRes)
		}
	})

	// 2) Merge commit truncation + N-2B-13 explicit --base crossing merge commit.
	t.Run("merge commit truncation and explicit base crossing rejected", func(t *testing.T) {
		wsRoot := t.TempDir()
		repo := initV4Repo(t, wsRoot, "sqmerge")
		wt, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/merge-trunc"})
		if err != nil {
			t.Fatal(err)
		}
		// Commit on feature.
		if err := os.WriteFile(filepath.Join(wt.WorktreePath, "a.txt"), []byte("1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitWT(t, wt.WorktreePath, "add", "a.txt")
		runGitWT(t, wt.WorktreePath, "commit", "-m", "c1")
		c1 := runGitWT(t, wt.WorktreePath, "rev-parse", "HEAD")

		// Advance v4 on another file and merge into feature.
		if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("b\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitWT(t, repo, "add", "b.txt")
		runGitWT(t, repo, "commit", "-m", "v4 b")
		runGitWT(t, wt.WorktreePath, "merge", "--no-ff", "-m", "merge v4", "v4")
		mergeOID := runGitWT(t, wt.WorktreePath, "rev-parse", "HEAD")

		// Add 2 commits after merge commit.
		for _, n := range []string{"2", "3"} {
			if err := os.WriteFile(filepath.Join(wt.WorktreePath, "a.txt"), []byte(n+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGitWT(t, wt.WorktreePath, "commit", "-am", "post-merge "+n)
		}

		// Explicit --base crossing merge commit -> ERR_SQUASH_UNSAFE + zero writes.
		before := testutil.SnapshotDir(t, wsRoot)
		_, err = worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath, BaseRef: c1})
		testutil.AssertErrCode(t, err, errcode.ErrSquashUnsafe)
		testutil.AssertRepoUnchanged(t, wsRoot, before)

		// Default squash compresses only (mergeOID..HEAD] and preserves merge commit's 2 parents!
		oldTree := runGitWT(t, wt.WorktreePath, "rev-parse", "HEAD^{tree}")
		res, err := worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath})
		if err != nil {
			t.Fatalf("default Squash after merge failed: %v", err)
		}
		if res.Noop || res.FloorOID != mergeOID || res.FloorReason != "merge_commit" || res.SquashedCount != 2 {
			t.Fatalf("unexpected merge-truncated squash: %+v", res)
		}
		if gotTree := runGitWT(t, wt.WorktreePath, "rev-parse", "HEAD^{tree}"); gotTree != oldTree {
			t.Fatalf("tree mismatch after merge-truncated squash")
		}
		if gotP := runGitWT(t, wt.WorktreePath, "rev-parse", "HEAD^1"); gotP != mergeOID {
			t.Fatalf("expected parent %s, got %s", mergeOID, gotP)
		}
		if parents := strings.Fields(runGitWT(t, wt.WorktreePath, "rev-list", "--parents", "-n", "1", mergeOID)); len(parents) != 3 {
			t.Fatalf("merge commit lost parents: %v", parents)
		}
	})

	// 3) Published refs: nested annotated tag + non-commit blob tag noise + origin/<branch>.
	t.Run("published ref floor (nested annotated tag and remote tracking)", func(t *testing.T) {
		wsRoot := t.TempDir()
		repo := initV4Repo(t, wsRoot, "sqpub")
		wt, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/pub"})
		if err != nil {
			t.Fatal(err)
		}

		// C1 (tagged via nested annotated tag), C2, C3.
		if err := os.WriteFile(filepath.Join(wt.WorktreePath, "f.txt"), []byte("1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitWT(t, wt.WorktreePath, "add", "f.txt")
		runGitWT(t, wt.WorktreePath, "commit", "-m", "c1")
		c1 := runGitWT(t, wt.WorktreePath, "rev-parse", "HEAD")

		// Nested annotated tag pointing to tag pointing to C1, plus a blob tag distraction.
		runGitWT(t, wt.WorktreePath, "tag", "-a", "-m", "inner", "tag-inner", c1)
		runGitWT(t, wt.WorktreePath, "tag", "-a", "-m", "outer", "tag-outer", "tag-inner")
		blobOID := runGitWT(t, wt.WorktreePath, "rev-parse", "HEAD:f.txt")
		runGitWT(t, wt.WorktreePath, "tag", "-a", "-m", "blob", "tag-blob", blobOID)

		for _, n := range []string{"2", "3"} {
			if err := os.WriteFile(filepath.Join(wt.WorktreePath, "f.txt"), []byte(n+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGitWT(t, wt.WorktreePath, "commit", "-am", "c"+n)
		}

		// Crossing tagged C1 via --base v4 -> ERR_SQUASH_UNSAFE.
		before := testutil.SnapshotDir(t, wsRoot)
		_, err = worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath, BaseRef: "v4"})
		testutil.AssertErrCode(t, err, errcode.ErrSquashUnsafe)
		testutil.AssertRepoUnchanged(t, wsRoot, before)

		// Default squash stops at C1 with FloorReason == published_ref.
		res, err := worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath})
		if err != nil {
			t.Fatalf("Squash with nested tag failed: %v", err)
		}
		if res.FloorOID != c1 || res.FloorReason != "published_ref" || res.SquashedCount != 2 {
			t.Fatalf("unexpected published_ref squash: %+v", res)
		}

		// Now simulate origin/feat/pub pointing at HEAD -> default squash returns safe Noop blocked_by_published_ref.
		headNow := runGitWT(t, wt.WorktreePath, "rev-parse", "HEAD")
		runGitWT(t, wt.WorktreePath, "update-ref", "refs/remotes/origin/feat/pub", headNow)
		beforePub := testutil.SnapshotDir(t, wsRoot)
		noopRes, err := worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath})
		if err != nil {
			t.Fatalf("published tip noop failed: %v", err)
		}
		testutil.AssertRepoUnchanged(t, wsRoot, beforePub)
		if !noopRes.Noop || noopRes.FloorReason != "published_ref" || noopRes.NoopReason != "blocked_by_published_ref" {
			t.Fatalf("unexpected published noop: %+v", noopRes)
		}
	})

	// 4) Local shared refs: forked sibling branch non-tip shared ancestor + --no-ff second parent + orphan worktree all-zero OID.
	t.Run("local shared ref floor (forked non-tip, no-ff second parent, orphan worktree skipped)", func(t *testing.T) {
		wsRoot := t.TempDir()
		repo := initV4Repo(t, wsRoot, "sqloc")
		wt, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/mainline"})
		if err != nil {
			t.Fatal(err)
		}

		// Add an orphan worktree with all-zero OID to confirm review reminder #1 never breaks rev-list --stdin!
		runGitWT(t, repo, "worktree", "add", "--orphan", "-b", "feat/orphan", filepath.Join(wsRoot, "sqloc-worktrees", "feat-orphan"))

		// C1 on feat/mainline.
		if err := os.WriteFile(filepath.Join(wt.WorktreePath, "m.txt"), []byte("1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitWT(t, wt.WorktreePath, "add", "m.txt")
		runGitWT(t, wt.WorktreePath, "commit", "-m", "c1")
		c1 := runGitWT(t, wt.WorktreePath, "rev-parse", "HEAD")

		// Fork sibling branch feat/side from C1 and add D1 so C1 is a non-tip shared ancestor!
		sideWT := filepath.Join(wsRoot, "sqloc-worktrees", "feat-side")
		runGitWT(t, repo, "worktree", "add", "-b", "feat/side", sideWT, c1)
		if err := os.WriteFile(filepath.Join(sideWT, "side.txt"), []byte("side\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitWT(t, sideWT, "add", "side.txt")
		runGitWT(t, sideWT, "commit", "-m", "side d1")
		sideHeadBefore := runGitWT(t, sideWT, "rev-parse", "HEAD")

		// Add C2 and C3 on feat/mainline.
		for _, n := range []string{"2", "3"} {
			if err := os.WriteFile(filepath.Join(wt.WorktreePath, "m.txt"), []byte(n+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGitWT(t, wt.WorktreePath, "commit", "-am", "c"+n)
		}

		// Crossing shared C1 via --base v4 OR non-first-parent --base feat/side -> ERR_SQUASH_UNSAFE.
		before := testutil.SnapshotDir(t, wsRoot)
		for _, badBase := range []string{"v4", "feat/side"} {
			_, err = worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath, BaseRef: badBase})
			testutil.AssertErrCode(t, err, errcode.ErrSquashUnsafe)
			testutil.AssertRepoUnchanged(t, wsRoot, before)
		}

		// Default squash stops at C1 with FloorReason == local_ref and leaves feat/side untouched!
		res, err := worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath})
		if err != nil {
			t.Fatalf("local_ref Squash failed: %v", err)
		}
		if res.FloorOID != c1 || res.FloorReason != "local_ref" || res.SquashedCount != 2 {
			t.Fatalf("unexpected local_ref squash: %+v", res)
		}
		if got := runGitWT(t, sideWT, "rev-parse", "HEAD"); got != sideHeadBefore {
			t.Fatalf("sibling branch moved: before=%s after=%s", sideHeadBefore, got)
		}

		// Second-parent reachability test: merge current HEAD into a second branch via --no-ff so HEAD is reachable ONLY via 2nd parent.
		headNow := runGitWT(t, wt.WorktreePath, "rev-parse", "HEAD")
		runGitWT(t, sideWT, "merge", "--no-ff", "-m", "merge mainline as second parent", headNow)
		beforeSecond := testutil.SnapshotDir(t, wsRoot)
		noopRes, err := worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath})
		if err != nil {
			t.Fatalf("second-parent protected Squash failed: %v", err)
		}
		testutil.AssertRepoUnchanged(t, wsRoot, beforeSecond)
		if !noopRes.Noop || noopRes.FloorOID != headNow || noopRes.FloorReason != "local_ref" || noopRes.NoopReason != "blocked_by_local_ref" {
			t.Fatalf("expected second-parent local_ref noop, got %+v", noopRes)
		}
	})
}

func TestGitPrepareHintsInPackage(t *testing.T) {
	userDir := isolateUserCfgWT(t)
	userCfg := `stages:
  design_review:
    - harness: codex
      model: review-m
  implement:
    - harness: claude
      model: impl-m
  clarify:
    - harness: gemini
      model: clarify-m
`
	if err := os.WriteFile(filepath.Join(userDir, "config.yaml"), []byte(userCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	wsRoot := t.TempDir()
	repo := initV4Repo(t, wsRoot, "hintpkg")

	// Non-git error paths (clarify requires --against to reject non-git; without --against it runs standalone).
	nonGit := t.TempDir()
	_, _, err := worktree.PrepareDesign(worktree.DesignOptions{WorkDir: nonGit})
	testutil.AssertErrCode(t, err, errcode.ErrNotGitRepo)
	_, _, err = worktree.PrepareImplement(worktree.ImplementOptions{WorkDir: nonGit})
	testutil.AssertErrCode(t, err, errcode.ErrNotGitRepo)
	_, _, err = worktree.PrepareClarify(worktree.ClarifyOptions{WorkDir: nonGit, Topic: "t", AgainstSet: true, AgainstRef: "v4"})
	testutil.AssertErrCode(t, err, errcode.ErrNotGitRepo)
	cSolo, cSoloHint, err := worktree.PrepareClarify(worktree.ClarifyOptions{WorkDir: nonGit, Topic: "standalone-t", ModelSet: true, ModelHint: "neon"})
	if err != nil || !cSolo.Standalone || cSolo.Branch != "" || !cSoloHint.ReadOnly || len(cSoloHint.Agents) != 1 || cSoloHint.Agents[0].Model != "neon" {
		t.Fatalf("standalone PrepareClarify failed: res=%+v hint=%+v err=%v", cSolo, cSoloHint, err)
	}

	// Path escape returns ERR_CONFIG_INVALID.
	_, _, err = worktree.PrepareDesign(worktree.DesignOptions{WorkDir: repo, Paths: []string{"../escape"}})
	testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)

	// Clean repo fallback scopes (source_roots / fact_roots).
	dRes, dHint, err := worktree.PrepareDesign(worktree.DesignOptions{WorkDir: repo})
	if err != nil || dRes.Mode != "design" || dHint.Role != "design" || dHint.ReadOnly || len(dHint.Scope) == 0 {
		t.Fatalf("PrepareDesign clean failed: res=%+v hint=%+v err=%v", dRes, dHint, err)
	}
	dRev, dRevHint, err := worktree.PrepareDesign(worktree.DesignOptions{WorkDir: repo, Review: true})
	if err != nil || dRev.Mode != "design_review" || !dRevHint.ReadOnly {
		t.Fatalf("PrepareDesign --review failed: res=%+v hint=%+v err=%v", dRev, dRevHint, err)
	}
	dRevFin, dRevFinHint, err := worktree.PrepareDesign(worktree.DesignOptions{WorkDir: repo, Review: true, FinalSet: true, FinalRef: "#115"})
	if err != nil || dRevFin.Mode != "design_review_final" || !dRevFinHint.ReadOnly {
		t.Fatalf("PrepareDesign --review --final failed: res=%+v hint=%+v err=%v", dRevFin, dRevFinHint, err)
	}
	dFin, dFinHint, err := worktree.PrepareDesign(worktree.DesignOptions{WorkDir: repo, FinalSet: true, FinalRef: "#115", Paths: []string{"pkg/core"}})
	if err != nil || dFin.Mode != "design_final_map" || !dFinHint.ReadOnly || len(dFinHint.Scope) != 1 {
		t.Fatalf("PrepareDesign --final failed: res=%+v hint=%+v err=%v", dFin, dFinHint, err)
	}

	// Empty design_review stage falls back to implement stage on --final.
	if err := os.WriteFile(filepath.Join(userDir, "config.yaml"), []byte("stages:\n  implement:\n    - harness: claude\n      model: impl-only\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, dFinFallback, err := worktree.PrepareDesign(worktree.DesignOptions{WorkDir: repo, FinalSet: true, FinalRef: "#115"})
	if err != nil || len(dFinFallback.Agents) != 1 || dFinFallback.Agents[0].Model != "impl-only" {
		t.Fatalf("expected fallback to implement stage: %+v err=%v", dFinFallback, err)
	}

	// Implement clean + narrow path + dirty branch + deploy rejection.
	impClean, impCleanHint, err := worktree.PrepareImplement(worktree.ImplementOptions{WorkDir: repo, ModelSet: true, ModelHint: "neon"})
	if err != nil || impCleanHint.Role != "implement" || impCleanHint.Agents[0].Model != "neon" || len(impCleanHint.Scope) == 0 {
		t.Fatalf("PrepareImplement clean failed: %+v %+v %v", impClean, impCleanHint, err)
	}
	impNarrow, impNarrowHint, err := worktree.PrepareImplement(worktree.ImplementOptions{WorkDir: repo, Paths: []string{"pkg/core"}})
	if err != nil || len(impNarrow.ImpactedModules) != 1 || impNarrow.ImpactedModules[0].Name != "core" || len(impNarrowHint.Scope) != 1 {
		t.Fatalf("PrepareImplement narrow failed: %+v %+v %v", impNarrow, impNarrowHint, err)
	}

	// Clarify on clean and dirty repo.
	cClean, cCleanHint, err := worktree.PrepareClarify(worktree.ClarifyOptions{WorkDir: repo, Topic: "需求边界"})
	if err != nil || cClean.Topic != "需求边界" || !cCleanHint.ReadOnly || len(cCleanHint.Scope) == 0 {
		t.Fatalf("PrepareClarify clean failed: %+v %+v %v", cClean, cCleanHint, err)
	}
	wt, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/hint-dirty"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.WorktreePath, "pkg", "core", "core.go"), []byte("package core\n\nfunc V() int { return 5 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, cDirtyHint, err := worktree.PrepareClarify(worktree.ClarifyOptions{WorkDir: wt.WorktreePath, Topic: "dirty", ModelSet: true, ModelHint: "neon"})
	if err != nil || len(cDirtyHint.Scope) == 0 || cDirtyHint.Agents[0].Model != "neon" {
		t.Fatalf("PrepareClarify dirty failed: %+v %v", cDirtyHint, err)
	}
	impDirty, _, err := worktree.PrepareImplement(worktree.ImplementOptions{WorkDir: wt.WorktreePath})
	if err != nil || len(impDirty.ImpactedModules) != 1 {
		t.Fatalf("PrepareImplement dirty failed: %+v %v", impDirty, err)
	}

	// Deploy worktree rejects implement with ERR_WORKTREE_PROTECTED.
	dep, err := worktree.To(worktree.ToOptions{WorkDir: repo, Target: "deploy"})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = worktree.PrepareImplement(worktree.ImplementOptions{WorkDir: dep.WorktreePath})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)
}

func TestGitStartToCleanSquashAdditionalEdges(t *testing.T) {
	t.Parallel()
	wsRoot := t.TempDir()
	repo := initV4Repo(t, wsRoot, "edges")

	// Start edge cases: invalid ref format, protected branches, nonexistent --from, existing branch, occupied disk path, prunable path, slug collision (alive vs deleted).
	_, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat..bad"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	for _, prot := range []string{"v4", "support/2.0", "deploy"} {
		_, err = worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: prot})
		testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)
	}
	_, err = worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/x", FromRef: "missing-ref"})
	testutil.AssertErrCode(t, err, errcode.ErrTargetNotFound)

	wt1, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/a-b", FromRef: "v4"})
	if err != nil {
		t.Fatal(err)
	}
	// Existing branch.
	_, err = worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/a-b"})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeConflict)
	// Occupied path on disk.
	occupied := filepath.Join(filepath.Dir(worktree.CanonicalPath(repo)), "edges-worktrees", "feat-occ")
	if err := os.WriteFile(occupied, []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/occ"})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeConflict)
	_ = os.Remove(occupied)

	// Slug collision via store metadata when original worktree removed but branch still alive!
	if _, err := worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: wt1.WorktreePath, CallerDir: repo}); err != nil {
		t.Fatal(err)
	}
	_, err = worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat-a/b"})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeConflict)
	// Once old branch is deleted, slug can be reused cleanly!
	runGitWT(t, repo, "branch", "-D", "feat/a-b")
	wtReused, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat-a/b"})
	if err != nil {
		t.Fatalf("expected slug reuse after deleting old branch: %v", err)
	}

	// Prunable path conflict on Start and To.
	if err := os.RemoveAll(wtReused.WorktreePath); err != nil {
		t.Fatal(err)
	}
	_, err = worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/a-b"})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeConflict)
	_, err = worktree.To(worktree.ToOptions{WorkDir: repo, Target: "feat-a/b"})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeConflict)
	runGitWT(t, repo, "worktree", "prune")

	// To deploy edge cases: foreign file at deploy path, unborn deploy, ongoing op in deploy, missing trunk.
	deployPath := filepath.Join(filepath.Dir(worktree.CanonicalPath(repo)), "edges-worktrees", "deploy")
	if err := os.WriteFile(deployPath, []byte("foreign"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = worktree.To(worktree.ToOptions{WorkDir: repo, Target: "deploy"})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeConflict)
	_ = os.Remove(deployPath)

	dep, err := worktree.To(worktree.ToOptions{WorkDir: repo, Target: "deploy"})
	if err != nil {
		t.Fatal(err)
	}
	runGitWT(t, dep.WorktreePath, "checkout", "-b", "temp/dep-op")
	depRepo, err := gitprobe.DiscoverRepo(dep.WorktreePath)
	if err != nil {
		t.Fatal(err)
	}
	mh := filepath.Join(depRepo.GitDir, "MERGE_HEAD")
	if err := os.WriteFile(mh, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = worktree.To(worktree.ToOptions{WorkDir: repo, Target: "deploy"})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
	_ = os.Remove(mh)
	// Orphan/unborn branch inside deploy.
	runGitWT(t, dep.WorktreePath, "checkout", "--orphan", "temp/dep-unborn")
	runGitWT(t, dep.WorktreePath, "rm", "-rf", ".")
	_, err = worktree.To(worktree.ToOptions{WorkDir: repo, Target: "deploy"})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)

	// To normal: literal "trunk" branch + occupied sibling path + branch mapping to "deploy".
	runGitWT(t, repo, "branch", "trunk", "v4")
	resLitTrunk, err := worktree.To(worktree.ToOptions{WorkDir: repo, Target: "trunk"})
	if err != nil || resLitTrunk.Branch != "trunk" {
		t.Fatalf("literal trunk branch failed: %+v %v", resLitTrunk, err)
	}
	runGitWT(t, repo, "branch", "Deploy", "v4")
	_, err = worktree.To(worktree.ToOptions{WorkDir: repo, Target: "Deploy"})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeConflict)
	runGitWT(t, repo, "branch", "feat/occ2", "v4")
	occ2 := filepath.Join(filepath.Dir(worktree.CanonicalPath(repo)), "edges-worktrees", "feat-occ2")
	if err := os.WriteFile(occ2, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = worktree.To(worktree.ToOptions{WorkDir: repo, Target: "feat/occ2"})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeConflict)
	_ = os.Remove(occ2)

	// CleanWorktree edge cases: non-git, subdir (not root), detached, non-canonical path, CreatedByMDF=false, explicit RepoConfig, dirty submodule.
	_, err = worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: t.TempDir()})
	testutil.AssertErrCode(t, err, errcode.ErrNotGitRepo)
	_, err = worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: filepath.Join(repo, "pkg")})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)

	detWT := filepath.Join(wsRoot, "edges-worktrees", "det-wt")
	runGitWT(t, repo, "worktree", "add", "--detach", detWT, "v4")
	_, err = worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: detWT})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)

	nonCanonWT := filepath.Join(wsRoot, "edges-worktrees", "custom-dir-name")
	runGitWT(t, repo, "worktree", "add", "-b", "feat/noncanon", nonCanonWT, "v4")
	_, err = worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: nonCanonWT})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)

	// CreatedByMDF: false in store blocks CleanWorktree.
	wtMeta, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/meta-guard"})
	if err != nil {
		t.Fatal(err)
	}
	metaStore, err := store.Open(wtMeta.CommonDir, wtMeta.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := metaStore.UpdateSection("worktree", func(json.RawMessage, bool) (json.RawMessage, error) {
		return json.Marshal(worktree.DeliveryMeta{Slug: wtMeta.Slug, Branch: wtMeta.Branch, CreatedByMDF: false})
	}); err != nil {
		t.Fatal(err)
	}
	_, err = worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: wtMeta.WorktreePath, CallerDir: repo})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)
	// Restore CreatedByMDF: true and pass explicit RepoConfig -> succeeds.
	if _, err := metaStore.UpdateSection("worktree", func(json.RawMessage, bool) (json.RawMessage, error) {
		return json.Marshal(worktree.DeliveryMeta{Slug: wtMeta.Slug, Branch: wtMeta.Branch, CreatedByMDF: true})
	}); err != nil {
		t.Fatal(err)
	}
	explicitCfg := config.DefaultRepoConfig()
	explicitCfg.Trunk = "v4"
	if _, err := worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: wtMeta.WorktreePath, CallerDir: repo, RepoConfig: &explicitCfg}); err != nil {
		t.Fatalf("CleanWorktree with explicit RepoConfig failed: %v", err)
	}

	// Dirty submodule blocks CleanWorktree (N-2B-08).
	subOrigin := initV4Repo(t, wsRoot, "sub-origin")
	wtSub, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/submod"})
	if err != nil {
		t.Fatal(err)
	}
	runGitWT(t, wtSub.WorktreePath, "-c", "protocol.file.allow=always", "submodule", "add", subOrigin, "deps/sub")
	runGitWT(t, wtSub.WorktreePath, "commit", "-m", "chore: add submodule")
	// Modify file inside submodule without committing -> dirty submodule!
	subFile := filepath.Join(wtSub.WorktreePath, "deps", "sub", "pkg", "core", "core.go")
	if err := os.WriteFile(subFile, []byte("package core\n\nfunc V() int { return 999 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	beforeSub := testutil.SnapshotDir(t, wsRoot)
	_, err = worktree.CleanWorktree(worktree.CleanOptions{WorktreePath: wtSub.WorktreePath, CallerDir: repo})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
	testutil.AssertRepoUnchanged(t, wsRoot, beforeSub)

	// Squash additional edges: bare repo, unborn repo, detached, conflict, ongoing op, dirty, empty spine, valid explicit --base subset, mixed published+local disambiguation, shallow history.
	bare := filepath.Join(wsRoot, "edges.git")
	runGitWT(t, wsRoot, "clone", "--bare", repo, bare)
	_, err = worktree.Squash(worktree.SquashOptions{WorkDir: bare})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)

	unbornDir := filepath.Join(wsRoot, "unborn")
	if err := os.MkdirAll(unbornDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitWT(t, unbornDir, "init", "-b", "v4")
	_, err = worktree.Squash(worktree.SquashOptions{WorkDir: unbornDir})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)
	_, err = worktree.To(worktree.ToOptions{WorkDir: unbornDir, Target: "deploy"})
	testutil.AssertErrCode(t, err, errcode.ErrTargetNotFound)

	// Empty spine (0 commits ahead of v4) -> safe noop.
	wtEmpty, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/empty-sq"})
	if err != nil {
		t.Fatal(err)
	}
	noopEmpty, err := worktree.Squash(worktree.SquashOptions{WorkDir: wtEmpty.WorktreePath, AgainstRef: "v4"})
	if err != nil || !noopEmpty.Noop || noopEmpty.NoopReason != "fewer_than_two_commits" {
		t.Fatalf("expected empty spine noop, got %+v %v", noopEmpty, err)
	}
	// Missing --base ref -> ERR_TARGET_NOT_FOUND.
	_, err = worktree.Squash(worktree.SquashOptions{WorkDir: wtEmpty.WorktreePath, BaseRef: "no-such-ref"})
	testutil.AssertErrCode(t, err, errcode.ErrTargetNotFound)
	// Missing --against ref -> ERR_TARGET_NOT_FOUND.
	_, err = worktree.Squash(worktree.SquashOptions{WorkDir: wtEmpty.WorktreePath, AgainstRef: "no-such-target"})
	testutil.AssertErrCode(t, err, errcode.ErrTargetNotFound)

	// Valid explicit --base compressing subset of 3 commits (last 2 only) + ongoing op + dirty + mixed published+local floor.
	var oids []string
	for _, s := range []string{"1", "2", "3"} {
		if err := os.WriteFile(filepath.Join(wtEmpty.WorktreePath, "k.txt"), []byte(s+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitWT(t, wtEmpty.WorktreePath, "add", "k.txt")
		runGitWT(t, wtEmpty.WorktreePath, "commit", "-m", "step "+s)
		oids = append(oids, runGitWT(t, wtEmpty.WorktreePath, "rev-parse", "HEAD"))
	}
	// Ongoing op blocks squash.
	wtEmptyRepo, _ := gitprobe.DiscoverRepo(wtEmpty.WorktreePath)
	cp := filepath.Join(wtEmptyRepo.GitDir, "CHERRY_PICK_HEAD")
	_ = os.WriteFile(cp, []byte("x\n"), 0o644)
	_, err = worktree.Squash(worktree.SquashOptions{WorkDir: wtEmpty.WorktreePath})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
	_ = os.Remove(cp)

	// Add a published tag on v4 AND a local branch on oids[0] -> mixed published+local, floor at oids[0] must classify as local_ref!
	runGitWT(t, repo, "tag", "v0.1", "v4")
	runGitWT(t, repo, "branch", "feat/local-anchor", oids[0])
	subsetRes, err := worktree.Squash(worktree.SquashOptions{WorkDir: wtEmpty.WorktreePath, BaseRef: oids[0]})
	if err != nil || subsetRes.Noop || subsetRes.SquashedCount != 2 || subsetRes.FloorReason != "local_ref" || subsetRes.EffectiveBaseOID != oids[0] {
		t.Fatalf("unexpected subset squash: %+v err=%v", subsetRes, err)
	}

	// Shallow clone missing merge-base -> ERR_SHALLOW_HISTORY in Squash.
	shOrigin := initV4Repo(t, wsRoot, "sh-origin")
	runGitWT(t, shOrigin, "checkout", "-b", "feat/sh")
	for _, n := range []string{"1", "2", "3"} {
		_ = os.WriteFile(filepath.Join(shOrigin, "f.txt"), []byte(n+"\n"), 0o644)
		runGitWT(t, shOrigin, "add", "f.txt")
		runGitWT(t, shOrigin, "commit", "-m", "f"+n)
	}
	runGitWT(t, shOrigin, "checkout", "v4")
	for _, n := range []string{"1", "2", "3"} {
		_ = os.WriteFile(filepath.Join(shOrigin, "v.txt"), []byte(n+"\n"), 0o644)
		runGitWT(t, shOrigin, "add", "v.txt")
		runGitWT(t, shOrigin, "commit", "-m", "v"+n)
	}
	shClone := filepath.Join(wsRoot, "sh-clone")
	runGitWT(t, wsRoot, "clone", "--depth=1", "--no-single-branch", "file://"+shOrigin, shClone)
	runGitWT(t, shClone, "checkout", "feat/sh")
	_, err = worktree.Squash(worktree.SquashOptions{WorkDir: shClone, AgainstRef: "origin/v4"})
	testutil.AssertErrCode(t, err, errcode.ErrShallowHistory)
}

func TestGitReleaseExtendedMatrix(t *testing.T) {
	t.Parallel()
	testutil.RequireReleaseTier(t)

	// 1) Spaces & Unicode path + symlinked bare repo + concurrent To/ResolveTopology reads.
	wsRoot := t.TempDir()
	seed := initV4Repo(t, wsRoot, "项目 空间")
	bare := filepath.Join(wsRoot, "裸仓 空间.git")
	runGitWT(t, wsRoot, "clone", "--bare", seed, bare)
	symBare := filepath.Join(wsRoot, "sym-bare")
	if err := os.Symlink(bare, symBare); err != nil {
		t.Fatal(err)
	}

	res, err := worktree.Start(worktree.StartOptions{
		WorkDir: symBare,
		Branch:  "feat/unicode-test",
	})
	if err != nil {
		t.Fatalf("Start on symlinked Unicode bare repo failed: %v", err)
	}
	wantDir := filepath.Join(worktree.CanonicalPath(wsRoot), "裸仓 空间-worktrees", "feat-unicode-test")
	if res.WorktreePath != wantDir {
		t.Fatalf("WorktreePath = %q, want %q", res.WorktreePath, wantDir)
	}

	// Concurrent read-only To/ResolveTopology calls under race detector.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := worktree.ResolveTopology(res.WorktreePath, nil); err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := worktree.To(worktree.ToOptions{WorkDir: symBare, Target: "feat/unicode-test"}); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent read failed: %v", e)
	}
}

type recordingSnapshotWT struct {
	errors []string
}

func (r *recordingSnapshotWT) Helper() {}
func (r *recordingSnapshotWT) Fatalf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}
func (r *recordingSnapshotWT) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func TestInitV4RepoDisablesLocalAutoMaintenanceAndDetectsLock(t *testing.T) {
	wsRoot := t.TempDir()
	repo := initV4Repo(t, wsRoot, "demo")

	if got := runGitWT(t, repo, "config", "--local", "--get", "gc.auto"); got != "0" {
		t.Fatalf("local gc.auto = %q, want %q", got, "0")
	}
	if got := runGitWT(t, repo, "config", "--local", "--get", "maintenance.auto"); got != "false" {
		t.Fatalf("local maintenance.auto = %q, want %q", got, "false")
	}

	lockPath := filepath.Join(repo, ".git", "objects", "maintenance.lock")
	beforeAdd := testutil.SnapshotDir(t, wsRoot)
	if err := os.WriteFile(lockPath, []byte("lock"), 0o644); err != nil {
		t.Fatal(err)
	}
	recAdd := &recordingSnapshotWT{}
	testutil.AssertRepoUnchanged(recAdd, wsRoot, beforeAdd)
	if len(recAdd.errors) == 0 || !strings.Contains(recAdd.errors[0], `added "demo/.git/objects/maintenance.lock"`) {
		t.Fatalf("expected added maintenance.lock detection, got %v", recAdd.errors)
	}

	beforeRemove := testutil.SnapshotDir(t, wsRoot)
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	recRemove := &recordingSnapshotWT{}
	testutil.AssertRepoUnchanged(recRemove, wsRoot, beforeRemove)
	if len(recRemove.errors) == 0 || !strings.Contains(recRemove.errors[0], `removed "demo/.git/objects/maintenance.lock"`) {
		t.Fatalf("expected removed maintenance.lock detection, got %v", recRemove.errors)
	}
}

func TestGitStartFromTargetResolution(t *testing.T) {
	t.Parallel()
	wsRoot := t.TempDir()
	repo := initV4Repo(t, wsRoot, "fromrepo")
	seedOID := runGitWT(t, repo, "rev-parse", "HEAD")

	// Set up bare origin, support/1.0, tag, origin/HEAD, upstream remote, and an ahead origin/v4.
	bare := filepath.Join(wsRoot, "origin.git")
	runGitWT(t, wsRoot, "init", "--bare", "-b", "v4", bare)
	runGitWT(t, repo, "remote", "add", "origin", bare)
	runGitWT(t, repo, "push", "origin", "v4")

	// support/1.0 with its own commit pushed to origin.
	runGitWT(t, repo, "checkout", "-b", "support/1.0")
	if err := os.WriteFile(filepath.Join(repo, "pkg", "core", "sup.go"), []byte("package core\nfunc Sup() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitWT(t, repo, "add", ".")
	runGitWT(t, repo, "commit", "-m", "chore: seed support/1.0")
	supOID := runGitWT(t, repo, "rev-parse", "HEAD")
	runGitWT(t, repo, "push", "origin", "support/1.0")
	runGitWT(t, repo, "checkout", "v4")

	// Advance origin/v4 one commit ahead of local v4, and add tag v1.0.0 at seedOID + origin/HEAD symref + upstream remote.
	if err := os.WriteFile(filepath.Join(repo, "pkg", "core", "ahead.go"), []byte("package core\nfunc Ahead() int { return 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitWT(t, repo, "add", ".")
	runGitWT(t, repo, "commit", "-m", "chore: ahead commit on origin/v4")
	aheadOID := runGitWT(t, repo, "rev-parse", "HEAD")
	runGitWT(t, repo, "push", "origin", "v4")
	runGitWT(t, repo, "tag", "v1.0.0", seedOID)
	runGitWT(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/v4")
	runGitWT(t, repo, "update-ref", "refs/remotes/upstream/v4", aheadOID)
	// Reset local v4 back to seedOID so origin/v4 (aheadOID) != local v4 (seedOID).
	runGitWT(t, repo, "checkout", "--detach", seedOID)
	runGitWT(t, repo, "branch", "-f", "v4", seedOID)
	runGitWT(t, repo, "checkout", "v4")

	// Paired negative (#103): nonexistent --from rejects with ErrTargetNotFound and zero side effects.
	before := testutil.SnapshotDir(t, wsRoot)
	_, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/from-neg", FromRef: "no-such-ref"})
	testutil.AssertErrCode(t, err, errcode.ErrTargetNotFound)
	testutil.AssertRepoUnchanged(t, wsRoot, before)

	cases := []struct {
		branch     string
		fromRef    string
		wantBase   string
		wantTarget string
	}{
		{branch: "feat/from-default", fromRef: "", wantBase: seedOID, wantTarget: "v4"},
		{branch: "feat/from-v4", fromRef: "v4", wantBase: seedOID, wantTarget: "v4"},
		{branch: "feat/from-origin-v4", fromRef: "origin/v4", wantBase: aheadOID, wantTarget: "v4"},
		{branch: "feat/from-full-origin-v4", fromRef: "refs/remotes/origin/v4", wantBase: aheadOID, wantTarget: "v4"},
		{branch: "feat/from-sha", fromRef: seedOID, wantBase: seedOID, wantTarget: "v4"},
		{branch: "feat/from-short-sha", fromRef: aheadOID[:12], wantBase: aheadOID, wantTarget: "v4"},
		{branch: "feat/from-support", fromRef: "support/1.0", wantBase: supOID, wantTarget: "support/1.0"},
		{branch: "feat/from-full-support", fromRef: "refs/heads/support/1.0", wantBase: supOID, wantTarget: "support/1.0"},
		{branch: "feat/from-origin-support", fromRef: "origin/support/1.0", wantBase: supOID, wantTarget: "support/1.0"},
		{branch: "feat/from-full-origin-support", fromRef: "refs/remotes/origin/support/1.0", wantBase: supOID, wantTarget: "support/1.0"},
		{branch: "feat/from-tag", fromRef: "v1.0.0", wantBase: seedOID, wantTarget: "v4"},
		{branch: "feat/from-rel", fromRef: "origin/v4~1", wantBase: seedOID, wantTarget: "v4"},
		{branch: "feat/from-head", fromRef: "HEAD", wantBase: seedOID, wantTarget: "v4"},
		{branch: "feat/from-origin-head", fromRef: "origin/HEAD", wantBase: aheadOID, wantTarget: "v4"},
		{branch: "feat/from-full-origin-head", fromRef: "refs/remotes/origin/HEAD", wantBase: aheadOID, wantTarget: "v4"},
		{branch: "feat/from-upstream", fromRef: "upstream/v4", wantBase: aheadOID, wantTarget: "v4"},
	}

	discMain, err := gitprobe.DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.branch, func(t *testing.T) {
			res, err := worktree.Start(worktree.StartOptions{
				WorkDir: repo,
				Branch:  tc.branch,
				FromRef: tc.fromRef,
			})
			if err != nil {
				t.Fatalf("Start(branch=%q, from=%q) failed: %v", tc.branch, tc.fromRef, err)
			}
			if res.BaseOID != tc.wantBase || res.TargetRef != tc.wantTarget {
				t.Fatalf("Start(from=%q) = (base=%s target=%q), want (base=%s target=%q)",
					tc.fromRef, res.BaseOID, res.TargetRef, tc.wantBase, tc.wantTarget)
			}
			if gotHead := runGitWT(t, res.WorktreePath, "rev-parse", "HEAD"); gotHead != tc.wantBase {
				t.Fatalf("worktree HEAD = %s, want start-point %s", gotHead, tc.wantBase)
			}
			st, err := store.Open(discMain.CommonDir, res.Slug)
			if err != nil {
				t.Fatal(err)
			}
			raw, ok, corrupt, err := st.ReadSection("worktree")
			if err != nil || !ok || corrupt {
				t.Fatalf("ReadSection(worktree) = ok:%v corrupt:%v err:%v", ok, corrupt, err)
			}
			var meta worktree.DeliveryMeta
			if err := json.Unmarshal(raw, &meta); err != nil {
				t.Fatal(err)
			}
			if meta.TargetRef != tc.wantTarget || meta.BaseOID != tc.wantBase {
				t.Fatalf("persisted meta = (target=%q base=%s), want (target=%q base=%s)",
					meta.TargetRef, meta.BaseOID, tc.wantTarget, tc.wantBase)
			}
		})
	}
}

func TestGitSquashUpstreamChecks(t *testing.T) {
	isolateUserCfgWT(t)

	writeCommit := func(t *testing.T, dir, file, val string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(val+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitWT(t, dir, "add", file)
		runGitWT(t, dir, "commit", "-m", "feat: "+val)
		return runGitWT(t, dir, "rev-parse", "HEAD")
	}
	assertNoForbiddenGitOps := func(t *testing.T, calls []string) {
		t.Helper()
		for _, c := range calls {
			for _, f := range strings.Fields(c) {
				if f == "fetch" || f == "rebase" || f == "push" {
					t.Fatalf("forbidden git subcommand %q invoked: %v", f, calls)
				}
			}
		}
	}

	// S1: c1 (stale tracking) -> c2 (on bare remote) -> c3 -> c4.
	t.Run("S1 stale tracking ref protects remote c2 and allows normal push", func(t *testing.T) {
		wsRoot := t.TempDir()
		repo := initV4Repo(t, wsRoot, "s1")
		bare := filepath.Join(wsRoot, "origin.git")
		runGitWT(t, wsRoot, "init", "--bare", "-b", "v4", bare)
		runGitWT(t, repo, "remote", "add", "origin", bare)
		runGitWT(t, repo, "push", "-u", "origin", "v4")

		wt, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/s1"})
		if err != nil {
			t.Fatal(err)
		}
		c1 := writeCommit(t, wt.WorktreePath, "f.txt", "c1")
		runGitWT(t, wt.WorktreePath, "push", "-u", "origin", "feat/s1")
		c2 := writeCommit(t, wt.WorktreePath, "f.txt", "c2")
		runGitWT(t, wt.WorktreePath, "push", "origin", c2+":refs/heads/feat/s1")
		runGitWT(t, wt.WorktreePath, "update-ref", "refs/remotes/origin/feat/s1", c1)
		writeCommit(t, wt.WorktreePath, "f.txt", "c3")

		// With only c3 unshared -> zero-write noop with floor=c2, verified_ancestor.
		beforeNoop := testutil.SnapshotDir(t, wsRoot)
		counter := testutil.NewGitCallCounter(t)
		var noopRes worktree.SquashResult
		counter.WithPATH(t, func() {
			noopRes, err = worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath})
		})
		if err != nil {
			t.Fatalf("noop Squash failed: %v", err)
		}
		assertNoForbiddenGitOps(t, counter.ReadAndReset())
		testutil.AssertRepoUnchanged(t, wsRoot, beforeNoop)
		if !noopRes.Noop || noopRes.FloorOID != c2 || noopRes.FloorReason != "published_ref" || noopRes.NoopReason != "blocked_by_published_ref" {
			t.Fatalf("unexpected noopRes: %+v", noopRes)
		}
		if noopRes.Upstream == nil || noopRes.Upstream.Status != "verified_ancestor" || !noopRes.Upstream.Verified || noopRes.Upstream.RemoteOID != c2 {
			t.Fatalf("unexpected upstream check: %+v", noopRes.Upstream)
		}

		// #103: explicit --base c1 crossing remote c2 rejected with ERR_SQUASH_UNSAFE and zero writes.
		beforeBad := testutil.SnapshotDir(t, wsRoot)
		_, err = worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath, BaseRef: c1})
		testutil.AssertErrCode(t, err, errcode.ErrSquashUnsafe)
		testutil.AssertRepoUnchanged(t, wsRoot, beforeBad)

		// Paired recovery: add c4 -> squash only c3 and c4 -> normal push succeeds without --force.
		writeCommit(t, wt.WorktreePath, "f.txt", "c4")
		oldTree := runGitWT(t, wt.WorktreePath, "rev-parse", "HEAD^{tree}")
		res, err := worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath})
		if err != nil {
			t.Fatalf("recovery Squash failed: %v", err)
		}
		if res.Noop || res.SquashedCount != 2 || res.EffectiveBaseOID != c2 || res.TreeOID != oldTree {
			t.Fatalf("unexpected recovery SquashResult: %+v", res)
		}
		if gotParent := runGitWT(t, wt.WorktreePath, "rev-parse", "HEAD^1"); gotParent != c2 {
			t.Fatalf("HEAD^1 = %s, want remote c2 %s", gotParent, c2)
		}
		if gotTree := runGitWT(t, wt.WorktreePath, "rev-parse", "HEAD^{tree}"); gotTree != oldTree {
			t.Fatalf("tree mismatch after squash")
		}
		// Local tracking ref must NOT have been mutated by squash.
		if gotTrack := runGitWT(t, wt.WorktreePath, "rev-parse", "refs/remotes/origin/feat/s1"); gotTrack != c1 {
			t.Fatalf("squash mutated tracking ref: got %s, want %s", gotTrack, c1)
		}
		// Ordinary push (no --force) must succeed.
		runGitWT(t, wt.WorktreePath, "push", "origin", "feat/s1")
	})

	// S2: No tracking config, only origin remote (like mdf start + mdf pr without -u) + explicit non-origin branch remote.
	t.Run("S2 untracked origin same-name push and explicit non-origin remote", func(t *testing.T) {
		wsRoot := t.TempDir()
		repo := initV4Repo(t, wsRoot, "s2")
		bare := filepath.Join(wsRoot, "origin.git")
		runGitWT(t, wsRoot, "init", "--bare", "-b", "v4", bare)
		runGitWT(t, repo, "remote", "add", "origin", bare)
		runGitWT(t, repo, "push", "origin", "v4")

		wt, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/no-track"})
		if err != nil {
			t.Fatal(err)
		}
		writeCommit(t, wt.WorktreePath, "f.txt", "c1")
		c2 := writeCommit(t, wt.WorktreePath, "f.txt", "c2")
		// Push without -u and delete local tracking ref to simulate untracked origin branch.
		runGitWT(t, wt.WorktreePath, "push", "origin", c2+":refs/heads/feat/no-track")
		runGitWT(t, wt.WorktreePath, "update-ref", "-d", "refs/remotes/origin/feat/no-track")
		writeCommit(t, wt.WorktreePath, "f.txt", "c3")
		writeCommit(t, wt.WorktreePath, "f.txt", "c4")

		res, err := worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath})
		if err != nil {
			t.Fatalf("untracked origin Squash failed: %v", err)
		}
		if res.FloorOID != c2 || res.SquashedCount != 2 || res.Upstream == nil || res.Upstream.Remote != "origin" || res.Upstream.Status != "verified_ancestor" {
			t.Fatalf("unexpected S2 result: %+v", res)
		}
		runGitWT(t, wt.WorktreePath, "push", "origin", "feat/no-track")

		// Explicit non-origin remote (fork) takes precedence over origin.
		forkBare := filepath.Join(wsRoot, "fork.git")
		runGitWT(t, wsRoot, "init", "--bare", "-b", "v4", forkBare)
		runGitWT(t, repo, "remote", "add", "fork", forkBare)
		wt2, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/forked"})
		if err != nil {
			t.Fatal(err)
		}
		runGitWT(t, wt2.WorktreePath, "config", "branch.feat/forked.remote", "fork")
		writeCommit(t, wt2.WorktreePath, "g.txt", "f1")
		f2 := writeCommit(t, wt2.WorktreePath, "g.txt", "f2")
		runGitWT(t, wt2.WorktreePath, "push", "fork", f2+":refs/heads/feat/forked")
		writeCommit(t, wt2.WorktreePath, "g.txt", "f3")
		res2, err := worktree.Squash(worktree.SquashOptions{WorkDir: wt2.WorktreePath})
		if err != nil {
			t.Fatalf("fork Squash failed: %v", err)
		}
		if !res2.Noop || res2.FloorOID != f2 || res2.Upstream == nil || res2.Upstream.Remote != "fork" || res2.Upstream.Status != "verified_ancestor" {
			t.Fatalf("unexpected S2 fork result: %+v", res2)
		}
	})

	// S3: No remote configured -> zero ls-remote, zero warnings, normal squash; single commit shorts out ls-remote.
	t.Run("S3 no remote and single-commit short circuit", func(t *testing.T) {
		wsRoot := t.TempDir()
		repo := initV4Repo(t, wsRoot, "s3")
		wt, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/local-only"})
		if err != nil {
			t.Fatal(err)
		}
		writeCommit(t, wt.WorktreePath, "f.txt", "c1")

		// Single commit skips ls-remote even if a remote were present.
		counter := testutil.NewGitCallCounter(t)
		var singleRes worktree.SquashResult
		counter.WithPATH(t, func() {
			singleRes, err = worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath})
		})
		if err != nil || !singleRes.Noop || singleRes.Upstream != nil {
			t.Fatalf("unexpected single commit result: %+v err=%v", singleRes, err)
		}
		for _, c := range counter.ReadAndReset() {
			if strings.Contains(c, "ls-remote") {
				t.Fatalf("single commit must skip ls-remote, got: %s", c)
			}
		}

		writeCommit(t, wt.WorktreePath, "f.txt", "c2")
		writeCommit(t, wt.WorktreePath, "f.txt", "c3")
		res, err := worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath})
		if err != nil {
			t.Fatalf("no_remote Squash failed: %v", err)
		}
		if res.Noop || res.SquashedCount != 3 || res.Upstream == nil || res.Upstream.Status != "no_remote" || len(res.Warnings) != 0 {
			t.Fatalf("unexpected S3 result: %+v", res)
		}
	})

	// S4: Offline / unreachable remote -> non-blocking unavailable warning, local c1 preserved, recovery after restoring URL.
	t.Run("S4 offline remote degrades gracefully and recovers", func(t *testing.T) {
		wsRoot := t.TempDir()
		repo := initV4Repo(t, wsRoot, "s4")
		bare := filepath.Join(wsRoot, "origin.git")
		runGitWT(t, wsRoot, "init", "--bare", "-b", "v4", bare)
		runGitWT(t, repo, "remote", "add", "origin", bare)
		runGitWT(t, repo, "push", "-u", "origin", "v4")

		wt, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/offline"})
		if err != nil {
			t.Fatal(err)
		}
		c1 := writeCommit(t, wt.WorktreePath, "f.txt", "c1")
		runGitWT(t, wt.WorktreePath, "push", "-u", "origin", "feat/offline")
		writeCommit(t, wt.WorktreePath, "f.txt", "c2")
		writeCommit(t, wt.WorktreePath, "f.txt", "c3")

		// Point origin at a nonexistent path.
		runGitWT(t, repo, "remote", "set-url", "origin", "file://"+filepath.Join(wsRoot, "missing.git"))
		counter := testutil.NewGitCallCounter(t)
		var res worktree.SquashResult
		counter.WithPATH(t, func() {
			res, err = worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath})
		})
		if err != nil {
			t.Fatalf("offline Squash should not fail: %v", err)
		}
		assertNoForbiddenGitOps(t, counter.ReadAndReset())
		if res.FloorOID != c1 || res.SquashedCount != 2 || res.Upstream == nil || res.Upstream.Status != "unavailable" || res.Upstream.Verified || len(res.Warnings) == 0 {
			t.Fatalf("unexpected S4 offline result: %+v", res)
		}

		// Restore URL and dry-run recovers verified status.
		runGitWT(t, repo, "remote", "set-url", "origin", bare)
		rec, err := worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath, DryRun: true})
		if err != nil || rec.Upstream == nil || rec.Upstream.Status != "verified_ancestor" || !rec.Upstream.Verified {
			t.Fatalf("S4 recovery failed: %+v err=%v", rec, err)
		}
	})

	// S5: Timeout kills hanging uploadpack subprocess group without blocking.
	t.Run("S5 timeout terminates hanging uploadpack and recovers", func(t *testing.T) {
		wsRoot := t.TempDir()
		repo := initV4Repo(t, wsRoot, "s5")
		bare := filepath.Join(wsRoot, "origin.git")
		runGitWT(t, wsRoot, "init", "--bare", "-b", "v4", bare)
		runGitWT(t, repo, "remote", "add", "origin", bare)
		runGitWT(t, repo, "push", "-u", "origin", "v4")

		wt, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/timeout"})
		if err != nil {
			t.Fatal(err)
		}
		c1 := writeCommit(t, wt.WorktreePath, "f.txt", "c1")
		runGitWT(t, wt.WorktreePath, "push", "-u", "origin", "feat/timeout")
		writeCommit(t, wt.WorktreePath, "f.txt", "c2")
		writeCommit(t, wt.WorktreePath, "f.txt", "c3")

		runGitWT(t, repo, "config", "remote.origin.uploadpack", "sh -c 'sleep 30'")
		start := time.Now()
		res, err := worktree.Squash(worktree.SquashOptions{
			WorkDir:         wt.WorktreePath,
			DryRun:          true,
			UpstreamTimeout: 200 * time.Millisecond,
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("timeout Squash should not fail: %v", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("timeout Squash hung too long: %s", elapsed)
		}
		if res.FloorOID != c1 || res.Upstream == nil || res.Upstream.Status != "timeout" || res.Upstream.Verified || len(res.Warnings) == 0 {
			t.Fatalf("unexpected S5 timeout result: %+v", res)
		}

		// Recovery: remove hanging uploadpack config.
		runGitWT(t, repo, "config", "--unset", "remote.origin.uploadpack")
		rec, err := worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath, DryRun: true})
		if err != nil || rec.Upstream == nil || rec.Upstream.Status != "verified_ancestor" || !rec.Upstream.Verified {
			t.Fatalf("S5 recovery failed: %+v err=%v", rec, err)
		}
	})

	// S6: Remote commit missing from local object store -> warns without auto-fetch, preserves local c1.
	t.Run("S6 missing local object does not fetch or crash", func(t *testing.T) {
		wsRoot := t.TempDir()
		repo := initV4Repo(t, wsRoot, "s6")
		bare := filepath.Join(wsRoot, "origin.git")
		runGitWT(t, wsRoot, "init", "--bare", "-b", "v4", bare)
		runGitWT(t, repo, "remote", "add", "origin", bare)
		runGitWT(t, repo, "push", "-u", "origin", "v4")

		wt, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/missing"})
		if err != nil {
			t.Fatal(err)
		}
		c1 := writeCommit(t, wt.WorktreePath, "f.txt", "c1")
		runGitWT(t, wt.WorktreePath, "push", "-u", "origin", "feat/missing")

		// Push an external commit from a second clone so repo's object store lacks rExt.
		clone2 := filepath.Join(wsRoot, "clone2")
		runGitWT(t, wsRoot, "clone", bare, clone2)
		runGitWT(t, clone2, "config", "user.name", "MDF Clone")
		runGitWT(t, clone2, "config", "user.email", "clone@example.invalid")
		runGitWT(t, clone2, "checkout", "feat/missing")
		rExt := writeCommit(t, clone2, "ext.txt", "external")
		runGitWT(t, clone2, "push", "origin", "feat/missing")

		writeCommit(t, wt.WorktreePath, "f.txt", "c2")
		writeCommit(t, wt.WorktreePath, "f.txt", "c3")

		counter := testutil.NewGitCallCounter(t)
		var res worktree.SquashResult
		counter.WithPATH(t, func() {
			res, err = worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath, DryRun: true})
		})
		if err != nil {
			t.Fatalf("missing local object Squash failed: %v", err)
		}
		assertNoForbiddenGitOps(t, counter.ReadAndReset())
		if res.FloorOID != c1 || res.Upstream == nil || res.Upstream.Status != "missing_local_object" || res.Upstream.Verified || res.Upstream.RemoteOID != rExt || len(res.Warnings) == 0 {
			t.Fatalf("unexpected S6 result: %+v", res)
		}

		// Recovery: manual fetch brings rExt into local object store -> transitions to diverged protecting c1.
		runGitWT(t, repo, "fetch", "origin", "feat/missing")
		rec, err := worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath, DryRun: true})
		if err != nil || rec.Upstream == nil || rec.Upstream.Status != "diverged" || rec.FloorOID != c1 {
			t.Fatalf("S6 recovery after fetch failed: %+v err=%v", rec, err)
		}
	})

	// S7: Diverged remote tip present locally -> protects known common ancestor c2.
	t.Run("S7 diverged remote protects known common ancestor c2", func(t *testing.T) {
		wsRoot := t.TempDir()
		repo := initV4Repo(t, wsRoot, "s7")
		bare := filepath.Join(wsRoot, "origin.git")
		runGitWT(t, wsRoot, "init", "--bare", "-b", "v4", bare)
		runGitWT(t, repo, "remote", "add", "origin", bare)
		runGitWT(t, repo, "push", "-u", "origin", "v4")

		wt, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/div"})
		if err != nil {
			t.Fatal(err)
		}
		c1 := writeCommit(t, wt.WorktreePath, "f.txt", "c1")
		runGitWT(t, wt.WorktreePath, "push", "-u", "origin", "feat/div")
		c2 := writeCommit(t, wt.WorktreePath, "f.txt", "c2")
		// Build remote branch tip r1 on top of c2 while keeping local tracking ref stale at c1.
		runGitWT(t, wt.WorktreePath, "checkout", "-b", "tmp/r1", c2)
		r1 := writeCommit(t, wt.WorktreePath, "remote.txt", "r1")
		runGitWT(t, wt.WorktreePath, "push", "origin", r1+":refs/heads/feat/div")
		runGitWT(t, wt.WorktreePath, "checkout", "feat/div")
		runGitWT(t, wt.WorktreePath, "branch", "-D", "tmp/r1")
		runGitWT(t, wt.WorktreePath, "update-ref", "refs/remotes/origin/feat/div", c1)

		writeCommit(t, wt.WorktreePath, "f.txt", "c3")
		writeCommit(t, wt.WorktreePath, "f.txt", "c4")

		// #103: crossing common ancestor c2 via --base c1 rejected with zero writes.
		beforeBad := testutil.SnapshotDir(t, wsRoot)
		_, err = worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath, BaseRef: c1})
		testutil.AssertErrCode(t, err, errcode.ErrSquashUnsafe)
		testutil.AssertRepoUnchanged(t, wsRoot, beforeBad)

		// Default squash protects c2 and compresses only c3 and c4.
		res, err := worktree.Squash(worktree.SquashOptions{WorkDir: wt.WorktreePath, BaseRef: c2})
		if err != nil {
			t.Fatalf("S7 diverged Squash failed: %v", err)
		}
		if res.FloorOID != c2 || res.FloorReason != "published_ref" || res.SquashedCount != 2 {
			t.Fatalf("unexpected S7 floor/count: %+v", res)
		}
		if res.Upstream == nil || res.Upstream.Status != "diverged" || res.Upstream.Verified || len(res.Warnings) == 0 {
			t.Fatalf("unexpected S7 upstream/warnings: %+v", res)
		}
		if !strings.Contains(res.Warnings[0], "diverged") || !strings.Contains(res.Warnings[0], c2[:12]) {
			t.Fatalf("unexpected S7 warning text: %q", res.Warnings[0])
		}
	})

	// R1a: remote.pushDefault takes precedence over branch.<B>.remote.
	t.Run("R1a pushDefault takes precedence over branch remote", func(t *testing.T) {
		wsRoot := t.TempDir()
		repo := initV4Repo(t, wsRoot, "r1a")
		originBare := filepath.Join(wsRoot, "origin.git")
		forkBare := filepath.Join(wsRoot, "fork.git")
		runGitWT(t, wsRoot, "init", "--bare", "-b", "v4", originBare)
		runGitWT(t, wsRoot, "init", "--bare", "-b", "v4", forkBare)
		runGitWT(t, repo, "remote", "add", "origin", originBare)
		runGitWT(t, repo, "remote", "add", "fork", forkBare)
		runGitWT(t, repo, "push", "-u", "origin", "v4")
		runGitWT(t, repo, "push", "fork", "v4")
		runGitWT(t, repo, "checkout", "-b", "feat/pd")

		_ = writeCommit(t, repo, "f.txt", "c1")
		runGitWT(t, repo, "push", "-u", "origin", "feat/pd")
		c2 := writeCommit(t, repo, "f.txt", "c2")
		// Advance fork to c2 while origin and local tracking ref stay at c1; set remote.pushDefault=fork.
		runGitWT(t, repo, "push", forkBare, c2+":refs/heads/feat/pd")
		runGitWT(t, repo, "config", "remote.pushDefault", "fork")
		writeCommit(t, repo, "f.txt", "c3")

		res, err := worktree.Squash(worktree.SquashOptions{WorkDir: repo, DryRun: true})
		if err != nil {
			t.Fatalf("R1a Squash failed: %v", err)
		}
		if !res.Noop || res.FloorOID != c2 || res.Upstream == nil || res.Upstream.Remote != "fork" || res.Upstream.Status != "verified_ancestor" {
			t.Fatalf("R1a expected fork c2 protected noop, got %+v", res)
		}
		// Paired recovery: add c4 -> squash only c3/c4 -> normal push (to pushDefault=fork) succeeds.
		writeCommit(t, repo, "f.txt", "c4")
		sq, err := worktree.Squash(worktree.SquashOptions{WorkDir: repo})
		if err != nil || sq.Noop || sq.EffectiveBaseOID != c2 || sq.SquashedCount != 2 {
			t.Fatalf("R1a recovery squash failed: %+v err=%v", sq, err)
		}
		runGitWT(t, repo, "push")
	})

	// R1b: relative remote URL (../origin.git) resolved from repo working root, not .git common dir.
	t.Run("R1b relative remote URL resolved from CurrentRoot", func(t *testing.T) {
		wsRoot := t.TempDir()
		repo := initV4Repo(t, wsRoot, "r1b")
		bare := filepath.Join(wsRoot, "origin.git")
		runGitWT(t, wsRoot, "init", "--bare", "-b", "v4", bare)
		runGitWT(t, repo, "remote", "add", "origin", "../origin.git")
		runGitWT(t, repo, "push", "-u", "origin", "v4")
		runGitWT(t, repo, "checkout", "-b", "feat/rel")

		c1 := writeCommit(t, repo, "f.txt", "c1")
		runGitWT(t, repo, "push", "-u", "origin", "feat/rel")
		c2 := writeCommit(t, repo, "f.txt", "c2")
		runGitWT(t, repo, "push", bare, c2+":refs/heads/feat/rel")
		runGitWT(t, repo, "update-ref", "refs/remotes/origin/feat/rel", c1)
		writeCommit(t, repo, "f.txt", "c3")

		res, err := worktree.Squash(worktree.SquashOptions{WorkDir: repo, DryRun: true})
		if err != nil {
			t.Fatalf("R1b Squash failed: %v", err)
		}
		if !res.Noop || res.FloorOID != c2 || res.Upstream == nil || res.Upstream.Status != "verified_ancestor" {
			t.Fatalf("R1b expected relative remote c2 protected noop, got %+v", res)
		}
	})

	// R2: partial clone (--filter=blob:none) must NOT trigger promisor lazy fetch or write pack files.
	t.Run("R2 partial clone unknown remote tip triggers zero lazy fetch and zero writes", func(t *testing.T) {
		wsRoot := t.TempDir()
		seed := initV4Repo(t, wsRoot, "seed")
		bare := filepath.Join(wsRoot, "origin.git")
		runGitWT(t, wsRoot, "init", "--bare", "-b", "v4", bare)
		runGitWT(t, bare, "config", "uploadpack.allowFilter", "true")
		runGitWT(t, bare, "config", "uploadpack.allowAnySHA1InWant", "true")
		runGitWT(t, seed, "remote", "add", "origin", bare)
		runGitWT(t, seed, "push", "-u", "origin", "v4")
		runGitWT(t, seed, "checkout", "-b", "feat/partial")
		c1 := writeCommit(t, seed, "f.txt", "c1")
		runGitWT(t, seed, "push", "-u", "origin", "feat/partial")

		// Clone with --filter=blob:none as the local working repo.
		partial := filepath.Join(wsRoot, "partial")
		runGitWT(t, wsRoot, "clone", "--filter=blob:none", "-b", "feat/partial", "file://"+bare, partial)
		runGitWT(t, partial, "config", "user.name", "MDF Test")
		runGitWT(t, partial, "config", "user.email", "mdf-test@example.invalid")
		runGitWT(t, partial, "config", "--local", "gc.auto", "0")
		runGitWT(t, partial, "config", "--local", "maintenance.auto", "false")
		runGitWT(t, partial, "branch", "v4", "origin/v4")
		writeCommit(t, partial, "f.txt", "c2")
		writeCommit(t, partial, "f.txt", "c3")

		// Advance bare from seed with a commit absent in partial.
		rExt := writeCommit(t, seed, "ext.txt", "remote-only")
		runGitWT(t, seed, "push", "origin", "feat/partial")

		traceFile := filepath.Join(wsRoot, "partial.trace")
		t.Setenv("GIT_TRACE", traceFile)
		before := testutil.SnapshotDir(t, partial)
		res, err := worktree.Squash(worktree.SquashOptions{WorkDir: partial, DryRun: true})
		if err != nil {
			t.Fatalf("R2 Squash failed: %v", err)
		}
		testutil.AssertRepoUnchanged(t, partial, before)
		traceBytes, _ := os.ReadFile(traceFile)
		for _, line := range strings.Split(string(traceBytes), "\n") {
			if strings.Contains(line, "trace: built-in: git fetch") || strings.Contains(line, "trace: built-in: git index-pack") {
				t.Fatalf("R2 inner git trace recorded unexpected lazy fetch/pack write: %s", line)
			}
		}
		if res.FloorOID != c1 || res.Upstream == nil || res.Upstream.Status != "missing_local_object" || res.Upstream.Verified || res.Upstream.RemoteOID != rExt {
			t.Fatalf("R2 expected missing_local_object preserving c1, got %+v", res)
		}

		// Recovery: manual fetch brings rExt locally -> transitions to diverged.
		runGitWT(t, partial, "fetch", "origin", "feat/partial")
		rec, err := worktree.Squash(worktree.SquashOptions{WorkDir: partial, DryRun: true})
		if err != nil || rec.Upstream == nil || rec.Upstream.Status != "diverged" || rec.FloorOID != c1 {
			t.Fatalf("R2 recovery after manual fetch failed: %+v err=%v", rec, err)
		}
	})

	// R4: HTTP 401 with inherited GIT_ASKPASS must never invoke askpass helper.
	t.Run("R4 HTTP 401 suppresses inherited GIT_ASKPASS", func(t *testing.T) {
		wsRoot := t.TempDir()
		repo := initV4Repo(t, wsRoot, "r4")
		bare := filepath.Join(wsRoot, "origin.git")
		runGitWT(t, wsRoot, "init", "--bare", "-b", "v4", bare)
		runGitWT(t, repo, "remote", "add", "origin", bare)
		runGitWT(t, repo, "push", "-u", "origin", "v4")
		runGitWT(t, repo, "checkout", "-b", "feat/http401")
		writeCommit(t, repo, "f.txt", "c1")
		writeCommit(t, repo, "f.txt", "c2")

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", `Basic realm="mdf-test"`)
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()

		marker := filepath.Join(wsRoot, "askpass-called")
		askpass := filepath.Join(wsRoot, "askpass.sh")
		if err := os.WriteFile(askpass, []byte("#!/bin/sh\necho called >> '"+marker+"'\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_ASKPASS", askpass)
		t.Setenv("SSH_ASKPASS", askpass)
		runGitWT(t, repo, "remote", "set-url", "origin", srv.URL+"/r.git")

		res, err := worktree.Squash(worktree.SquashOptions{WorkDir: repo, DryRun: true})
		if err != nil {
			t.Fatalf("R4 Squash should degrade gracefully: %v", err)
		}
		if _, statErr := os.Stat(marker); statErr == nil {
			t.Fatalf("R4 inherited GIT_ASKPASS was invoked despite non-interactive check")
		}
		if res.Upstream == nil || res.Upstream.Status != "unavailable" || res.Upstream.Verified || len(res.Warnings) == 0 {
			t.Fatalf("R4 expected unavailable warning, got %+v", res)
		}

		// Recovery: restore local bare URL.
		runGitWT(t, repo, "remote", "set-url", "origin", bare)
		rec, err := worktree.Squash(worktree.SquashOptions{WorkDir: repo, DryRun: true})
		if err != nil || rec.Upstream == nil || !rec.Upstream.Verified {
			t.Fatalf("R4 recovery failed: %+v err=%v", rec, err)
		}
	})
}

func TestGitStageRulesMultiPathAndStandaloneClarify(t *testing.T) {
	t.Parallel()
	repo := testutil.InitTempGitRepo(t)
	runGitWT(t, repo, "branch", "-M", "v4")

	cfgYAML := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
trust_boundaries:
  - cli-args
  - external-http
design_rules:
  - docs/rules/design.md
  - pkg/core/a/design.md
  - pkg/api/design.md
review_rules:
  - docs/rules/cr.md
modules:
  core:
    paths:
      - pkg/core/a
      - pkg/core/b
  api:
    path: pkg/api
`
	if err := os.MkdirAll(filepath.Join(repo, ".mdf"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeWT := func(rel, body string) {
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeWT(".mdf/config.yaml", cfgYAML)
	writeWT("docs/rules/design.md", "DESIGN_ONLY\n")
	writeWT("docs/rules/cr.md", "CR_ONLY\n")
	writeWT("pkg/core/a/design.md", "CORE_DESIGN\n")
	writeWT("pkg/core/a/a.go", "package a\n")
	writeWT("pkg/core/b/b.go", "package b\n")
	writeWT("pkg/api/design.md", "API_DESIGN\n")
	writeWT("pkg/api/api.go", "package api\n")
	runGitWT(t, repo, "add", ".")
	runGitWT(t, repo, "commit", "-m", "chore: baseline")

	// design narrow to pkg/core/b -> global + core design rules, excludes api and review_rules.
	dRes, dHint, err := worktree.PrepareDesign(worktree.DesignOptions{WorkDir: repo, Paths: []string{"pkg/core/b"}})
	if err != nil {
		t.Fatalf("PrepareDesign failed: %v", err)
	}
	if strings.Join(dHint.Rules, ",") != "docs/rules/design.md,pkg/core/a/design.md" ||
		strings.Join(dRes.DesignRules, ",") != "docs/rules/design.md,pkg/core/a/design.md" {
		t.Fatalf("unexpected design rules: data=%v hint=%v", dRes.DesignRules, dHint.Rules)
	}
	if strings.Join(dHint.TrustBoundaries, ",") != "cli-args,external-http" {
		t.Fatalf("unexpected trust_boundaries: %v", dHint.TrustBoundaries)
	}

	// design --review shares same applicable design_rules & trust_boundaries.
	_, drHint, err := worktree.PrepareDesign(worktree.DesignOptions{WorkDir: repo, Review: true, Paths: []string{"pkg/core/b"}})
	if err != nil || strings.Join(drHint.Rules, ",") != "docs/rules/design.md,pkg/core/a/design.md" || strings.Join(drHint.TrustBoundaries, ",") != "cli-args,external-http" {
		t.Fatalf("design --review mismatch: hint=%+v err=%v", drHint, err)
	}

	// Root scope "." (and clean default with source_roots: ["."]) must include all module design rules.
	rootCfg := strings.Replace(cfgYAML, "  - pkg\n", "  - .\n", 1)
	writeWT(".mdf/config.yaml", rootCfg)
	runGitWT(t, repo, "add", ".mdf/config.yaml")
	runGitWT(t, repo, "commit", "-m", "chore: root source_roots")
	for _, tc := range []worktree.DesignOptions{
		{WorkDir: repo},
		{WorkDir: repo, Paths: []string{"."}},
		{WorkDir: repo, Review: true, Paths: []string{"."}},
	} {
		_, rHint, err := worktree.PrepareDesign(tc)
		if err != nil || strings.Join(rHint.Rules, ",") != "docs/rules/design.md,pkg/api/design.md,pkg/core/a/design.md" {
			t.Fatalf("root design scope %+v mismatch: hint=%+v err=%v", tc.Paths, rHint, err)
		}
	}
	writeWT(".mdf/config.yaml", cfgYAML)
	runGitWT(t, repo, "add", ".mdf/config.yaml")
	runGitWT(t, repo, "commit", "-m", "chore: restore source_roots")

	// Missing design rule emits warning without blocking design.
	if err := os.Remove(filepath.Join(repo, "docs/rules/design.md")); err != nil {
		t.Fatal(err)
	}
	dWarn, _, err := worktree.PrepareDesign(worktree.DesignOptions{WorkDir: repo, Paths: []string{"pkg/core/b"}})
	if err != nil || !strings.Contains(strings.Join(dWarn.Warnings, "\n"), `design_rules entry "docs/rules/design.md" matches no files`) {
		t.Fatalf("expected missing design_rules warning, got warnings=%v err=%v", dWarn.Warnings, err)
	}

	// implement dual-path module (narrow on second path) + single-path module.
	imp, _, err := worktree.PrepareImplement(worktree.ImplementOptions{WorkDir: repo, Paths: []string{"pkg/core/b", "pkg/api"}})
	if err != nil || len(imp.ImpactedModules) != 2 {
		t.Fatalf("PrepareImplement failed: imp=%+v err=%v", imp, err)
	}
	byName := map[string]worktree.ModuleTarget{}
	for _, m := range imp.ImpactedModules {
		byName[m.Name] = m
	}
	if byName["core"].Path != "pkg/core/a" || strings.Join(byName["core"].Paths, ",") != "pkg/core/a,pkg/core/b" {
		t.Fatalf("core ModuleTarget mismatch: %+v", byName["core"])
	}
	if byName["api"].Path != "pkg/api" || strings.Join(byName["api"].Paths, ",") != "pkg/api" {
		t.Fatalf("api ModuleTarget mismatch: %+v", byName["api"])
	}

	// Migrated v4 repo with only review_rules: ["docs/rules/design.md"] must NOT be guessed or rewritten.
	migRepo := testutil.InitTempGitRepo(t)
	runGitWT(t, migRepo, "branch", "-M", "v4")
	if err := os.MkdirAll(filepath.Join(migRepo, ".mdf"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(migRepo, "docs/rules"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgOnlyRev := "trunk: v4\nreview_rules:\n  - docs/rules/design.md\n"
	if err := os.WriteFile(filepath.Join(migRepo, ".mdf/config.yaml"), []byte(cfgOnlyRev), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(migRepo, "docs/rules/design.md"), []byte("LEGACY\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitWT(t, migRepo, "add", ".")
	runGitWT(t, migRepo, "commit", "-m", "chore: migrated v4")
	beforeMig := testutil.SnapshotDir(t, migRepo)
	dMig, dMigHint, err := worktree.PrepareDesign(worktree.DesignOptions{WorkDir: migRepo})
	if err != nil || len(dMig.DesignRules) != 0 || len(dMigHint.Rules) != 0 {
		t.Fatalf("must not guess design_rules from review_rules: data=%+v hint=%+v err=%v", dMig, dMigHint, err)
	}
	testutil.AssertRepoUnchanged(t, migRepo, beforeMig)

	// Corrupted .git file outside repo must still reject clarify with ERR_NOT_GIT_REPO, zero side effects, and recover when removed.
	corruptDir := t.TempDir()
	corruptGit := filepath.Join(corruptDir, ".git")
	if err := os.WriteFile(corruptGit, []byte("gitdir: /nonexistent/path\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	beforeCorrupt := testutil.SnapshotDir(t, corruptDir)
	_, _, err = worktree.PrepareClarify(worktree.ClarifyOptions{WorkDir: corruptDir, Topic: "x"})
	testutil.AssertErrCode(t, err, errcode.ErrNotGitRepo)
	testutil.AssertRepoUnchanged(t, corruptDir, beforeCorrupt)
	if err := os.Remove(corruptGit); err != nil {
		t.Fatal(err)
	}
	recSolo, recHint, err := worktree.PrepareClarify(worktree.ClarifyOptions{WorkDir: corruptDir, Topic: "x"})
	if err != nil || !recSolo.Standalone || !recHint.ReadOnly {
		t.Fatalf("same-dir recovery after removing corrupt .git failed: res=%+v hint=%+v err=%v", recSolo, recHint, err)
	}
}
