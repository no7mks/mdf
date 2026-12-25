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
