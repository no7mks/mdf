package worktree

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestDeriveSlugUnicodeAndBrLitDisambiguation(t *testing.T) {
	uni, err := DeriveSlug("修复/登录")
	if err != nil || !strings.HasPrefix(uni, "br-") || len(uni) != 15 {
		t.Fatalf("DeriveSlug(unicode) = (%q, %v)", uni, err)
	}
	lit, err := DeriveSlug("br-abcdef012345")
	if err != nil || !strings.HasPrefix(lit, "br-lit-") || len(lit) != 15 {
		t.Fatalf("DeriveSlug(literal br-12hex) = (%q, %v)", lit, err)
	}
	litSlash, err := DeriveSlug("br/abcdef012345")
	if err != nil || !strings.HasPrefix(litSlash, "br-lit-") {
		t.Fatalf("DeriveSlug(br/12hex) = (%q, %v)", litSlash, err)
	}
	if lit == uni || lit == litSlash {
		t.Fatalf("disambiguated slugs must be distinct: uni=%q lit=%q litSlash=%q", uni, lit, litSlash)
	}
}

func TestStartAuthWriteFailureReturnsInternalAndGrantsZeroAuth(t *testing.T) {
	t.Setenv("MDF_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	repo := filepath.Join(ws, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C",
			"GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "v4")
	if err := os.MkdirAll(filepath.Join(repo, ".mdf"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".mdf", "config.yaml"), []byte("trunk: v4\nmerge_mode: local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "base")

	var capturedGitDir string
	_, err := Start(StartOptions{
		WorkDir: repo,
		Branch:  "feat/auth-fail",
		authWriteHook: func(gitDir string) error {
			capturedGitDir = gitDir
			return errors.New("injected disk error")
		},
	})
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
	if capturedGitDir == "" {
		t.Fatal("expected authWriteHook to run")
	}
	wtPath := filepath.Join(ws, "repo-worktrees", "feat-auth-fail")
	rInfo, err := gitprobe.DiscoverRepo(wtPath)
	if err != nil {
		t.Fatal(err)
	}
	if VerifyWorktreeAuth(rInfo.GitDir, rInfo.CommonDir, "feat/auth-fail", wtPath) {
		t.Fatal("failed auth write MUST NOT grant delete authorization")
	}
	if _, statErr := os.Stat(WorktreeAuthPath(rInfo.GitDir)); !os.IsNotExist(statErr) {
		t.Fatalf("expected no worktree.json after failed write, statErr=%v", statErr)
	}
	_, cleanErr := CleanWorktree(CleanOptions{WorktreePath: wtPath, CallerDir: repo})
	testutil.AssertErrCode(t, cleanErr, errcode.ErrWorktreeProtected)
}

func TestStartAndToTargetResolutionInProcess(t *testing.T) {
	t.Setenv("MDF_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	bare := filepath.Join(ws, "origin.git")
	repo := filepath.Join(ws, "repo")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C",
			"GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit(bare, "init", "--bare", "-b", "v4")
	runGit(repo, "init", "-b", "v4")
	if err := os.MkdirAll(filepath.Join(repo, ".mdf"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".mdf", "config.yaml"), []byte("trunk: v4\nmerge_mode: pr\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(repo, "add", ".")
	runGit(repo, "commit", "-m", "base")
	baseOID := runGit(repo, "rev-parse", "HEAD")
	runGit(repo, "tag", "v1.0.0")
	runGit(repo, "branch", "support/1.0")
	runGit(repo, "branch", "ambig")
	runGit(repo, "tag", "ambig")
	runGit(repo, "remote", "add", "origin", bare)
	runGit(repo, "push", "-u", "origin", "v4", "support/1.0")

	// Start --from variations (refs/heads, refs/remotes/origin, origin/, tag, ambig, SHA, HEAD, missing).
	resH, err := Start(StartOptions{WorkDir: repo, Branch: "feat/from-heads", FromRef: "refs/heads/v4"})
	if err != nil || resH.TargetRef != "v4" {
		t.Fatalf("Start refs/heads/v4 = (%+v, %v)", resH, err)
	}
	resR, err := Start(StartOptions{WorkDir: repo, Branch: "feat/from-rem", FromRef: "refs/remotes/origin/support/1.0"})
	if err != nil || resR.TargetRef != "support/1.0" {
		t.Fatalf("Start refs/remotes/origin/support/1.0 = (%+v, %v)", resR, err)
	}
	resO, err := Start(StartOptions{WorkDir: repo, Branch: "feat/from-orig", FromRef: "origin/support/1.0"})
	if err != nil || resO.TargetRef != "support/1.0" {
		t.Fatalf("Start origin/support/1.0 = (%+v, %v)", resO, err)
	}

	// Rejections with ERR_INVALID_USAGE: tag, ambig branch+tag, 40-hex SHA, HEAD, refs/tags/, same-source, --target tag.
	for _, bad := range []StartOptions{
		{WorkDir: repo, Branch: "feat/t1", FromRef: "v1.0.0"},
		{WorkDir: repo, Branch: "feat/t2", FromRef: "ambig"},
		{WorkDir: repo, Branch: "feat/t3", FromRef: baseOID},
		{WorkDir: repo, Branch: "feat/t4", FromRef: "HEAD"},
		{WorkDir: repo, Branch: "feat/t5", FromRef: "refs/tags/v1.0.0"},
		{WorkDir: repo, Branch: "feat/t6", TargetRef: "v1.0.0"},
		{WorkDir: repo, Branch: "v4", TargetRef: "v4"},
		{WorkDir: repo, Branch: "feat/t7", TargetRef: "refs/heads/v4"},
	} {
		_, err := Start(bad)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}
	// Missing --from / --target -> ERR_TARGET_NOT_FOUND.
	for _, miss := range []StartOptions{
		{WorkDir: repo, Branch: "feat/m1", FromRef: "refs/heads/no-such"},
		{WorkDir: repo, Branch: "feat/m2", FromRef: "refs/remotes/origin/no-such"},
		{WorkDir: repo, Branch: "feat/m3", FromRef: "origin/no-such"},
		{WorkDir: repo, Branch: "feat/m4", TargetRef: "no-such-branch"},
	} {
		_, err := Start(miss)
		testutil.AssertErrCode(t, err, errcode.ErrTargetNotFound)
	}

	// To --target retargeting: omit <branch>, explicit <branch> checked out, explicit <branch> unmounted, no-op repeat, errors!
	toRes, err := To(ToOptions{WorkDir: resH.WorktreePath, TargetRef: "support/1.0"})
	if err != nil || !toRes.TargetUpdated || toRes.TargetRef != "support/1.0" {
		t.Fatalf("To --target support/1.0 = (%+v, %v)", toRes, err)
	}
	// Repeat same target -> TargetUpdated == false!
	toNoop, err := To(ToOptions{WorkDir: resH.WorktreePath, TargetRef: "support/1.0"})
	if err != nil || toNoop.TargetUpdated {
		t.Fatalf("To repeat same target should be noop: (%+v, %v)", toNoop, err)
	}
	// Native unmounted branch + --target -> mounts worktree + updates target without writing private GitDir auth!
	runGit(repo, "branch", "feat/unmounted", "v4")
	toMount, err := To(ToOptions{WorkDir: repo, Target: "feat/unmounted", TargetRef: "support/1.0"})
	if err != nil || !toMount.Created || !toMount.TargetUpdated {
		t.Fatalf("To unmounted --target = (%+v, %v)", toMount, err)
	}
	// To --target error cases: deploy, permanent, bare, detached, same-source, missing target, tag target, local mode missing local ref.
	_, err = To(ToOptions{WorkDir: repo, Target: "deploy", TargetRef: "v4"})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)
	_, err = To(ToOptions{WorkDir: repo, Target: "trunk", TargetRef: "support/1.0"})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)
	_, err = To(ToOptions{WorkDir: repo, Target: "v4", TargetRef: "v4"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = To(ToOptions{WorkDir: repo, Target: "feat/unmounted", TargetRef: "feat/unmounted"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = To(ToOptions{WorkDir: repo, Target: "feat/unmounted", TargetRef: "v1.0.0"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = To(ToOptions{WorkDir: repo, Target: "feat/unmounted", TargetRef: "no-such"})
	testutil.AssertErrCode(t, err, errcode.ErrTargetNotFound)
	_, err = To(ToOptions{WorkDir: repo, Target: "no-such-br", TargetRef: "v4"})
	testutil.AssertErrCode(t, err, errcode.ErrTargetNotFound)
	_, err = To(ToOptions{WorkDir: bare, TargetRef: "v4"})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)

	// Switch to local mode with only remote tracking support/1.0 -> ERR_TARGET_NOT_FOUND!
	runGit(repo, "branch", "-D", "support/1.0")
	if err := os.WriteFile(filepath.Join(repo, ".mdf", "config.yaml"), []byte("trunk: v4\nmerge_mode: local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = Start(StartOptions{WorkDir: repo, Branch: "feat/loc-miss", TargetRef: "support/1.0"})
	testutil.AssertErrCode(t, err, errcode.ErrTargetNotFound)
	_, err = To(ToOptions{WorkDir: repo, Target: "feat/unmounted", TargetRef: "support/1.0"})
	testutil.AssertErrCode(t, err, errcode.ErrTargetNotFound)

	// VerifyWorktreeAuth edge cases (empty args, commonDir == gitDir, missing/bad json).
	if VerifyWorktreeAuth("", "", "b", "/tmp") || VerifyWorktreeAuth(repo, repo, "b", repo) {
		t.Fatal("VerifyWorktreeAuth should reject empty or main GitDir")
	}
}
