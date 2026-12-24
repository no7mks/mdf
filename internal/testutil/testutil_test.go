package testutil_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

type recordingTB struct {
	errors []string
	fatals []string
}

func (r *recordingTB) Helper() {}

func (r *recordingTB) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func (r *recordingTB) Fatalf(format string, args ...any) {
	r.fatals = append(r.fatals, fmt.Sprintf(format, args...))
}

func TestAssertErrCodeSelfCheck(t *testing.T) {
	t.Run("exact match passes", func(t *testing.T) {
		rec := &recordingTB{}
		testutil.AssertErrCode(rec, errcode.New(errcode.ErrUnknownCommand, "nope"), errcode.ErrUnknownCommand)
		if len(rec.errors) != 0 {
			t.Fatalf("unexpected errors: %v", rec.errors)
		}
	})

	t.Run("wrong code fails", func(t *testing.T) {
		rec := &recordingTB{}
		testutil.AssertErrCode(rec, errcode.New(errcode.ErrInvalidUsage, "wrong branch"), errcode.ErrUnknownCommand)
		if len(rec.errors) == 0 {
			t.Fatal("expected failure for wrong errcode")
		}
	})

	t.Run("plain text masquerading as errcode fails", func(t *testing.T) {
		rec := &recordingTB{}
		testutil.AssertErrCode(rec, errors.New("[ERR_UNKNOWN_COMMAND] forged"), errcode.ErrUnknownCommand)
		if len(rec.errors) == 0 {
			t.Fatal("expected failure for plain text error masquerading as errcode")
		}
	})

	t.Run("nil error fails", func(t *testing.T) {
		rec := &recordingTB{}
		testutil.AssertErrCode(rec, nil, errcode.ErrUnknownCommand)
		if len(rec.errors) == 0 {
			t.Fatal("expected failure for nil error")
		}
	})
}

func TestAssertExitErrCodeSelfCheck(t *testing.T) {
	t.Run("exact exit empty stdout exact prefix passes", func(t *testing.T) {
		rec := &recordingTB{}
		testutil.AssertExitErrCode(rec, 2, "", "mdf: [ERR_UNKNOWN_COMMAND] unknown command \"x\"\n", 2, errcode.ErrUnknownCommand)
		if len(rec.errors) != 0 {
			t.Fatalf("unexpected errors: %v", rec.errors)
		}
	})

	t.Run("non-empty stdout fails", func(t *testing.T) {
		rec := &recordingTB{}
		testutil.AssertExitErrCode(rec, 2, "partial output", "mdf: [ERR_UNKNOWN_COMMAND] bad\n", 2, errcode.ErrUnknownCommand)
		if len(rec.errors) == 0 {
			t.Fatal("expected failure for non-empty stdout")
		}
	})

	t.Run("wrong exit code and wrong prefix fail", func(t *testing.T) {
		rec := &recordingTB{}
		testutil.AssertExitErrCode(rec, 1, "", "mdf: [ERR_INVALID_USAGE] bad\n", 2, errcode.ErrUnknownCommand)
		if len(rec.errors) < 2 {
			t.Fatalf("expected 2 errors (exitCode + stderr prefix), got %v", rec.errors)
		}
	})
}

func TestAssertRepoUnchangedDetectsAllMutations(t *testing.T) {
	t.Run("unchanged repo passes", func(t *testing.T) {
		repo := testutil.InitTempGitRepo(t)
		before := testutil.SnapshotDir(t, repo)
		rec := &recordingTB{}
		testutil.AssertRepoUnchanged(rec, repo, before)
		if len(rec.errors) != 0 {
			t.Fatalf("unexpected diff on unchanged repo: %v", rec.errors)
		}
	})

	t.Run("untracked file detected", func(t *testing.T) {
		repo := testutil.InitTempGitRepo(t)
		before := testutil.SnapshotDir(t, repo)
		if err := os.WriteFile(filepath.Join(repo, "stray.tmp"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		rec := &recordingTB{}
		testutil.AssertRepoUnchanged(rec, repo, before)
		if len(rec.errors) == 0 || !strings.Contains(rec.errors[0], "added \"stray.tmp\"") {
			t.Fatalf("expected added stray.tmp failure, got %v", rec.errors)
		}
	})

	t.Run("content and mode change detected", func(t *testing.T) {
		repo := testutil.InitTempGitRepo(t)
		target := filepath.Join(repo, "README.md")
		before := testutil.SnapshotDir(t, repo)
		if err := os.WriteFile(target, []byte("mutated\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		rec := &recordingTB{}
		testutil.AssertRepoUnchanged(rec, repo, before)
		if len(rec.errors) == 0 || !strings.Contains(rec.errors[0], "modified \"README.md\"") {
			t.Fatalf("expected modified README.md failure, got %v", rec.errors)
		}

		// Restore content, mutate file mode only.
		if err := os.WriteFile(target, []byte("# temp repo\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(target, 0o755); err != nil {
			t.Fatal(err)
		}
		recMode := &recordingTB{}
		testutil.AssertRepoUnchanged(recMode, repo, before)
		if len(recMode.errors) == 0 || !strings.Contains(recMode.errors[0], "modified \"README.md\"") {
			t.Fatalf("expected mode change failure, got %v", recMode.errors)
		}
	})

	t.Run("git internal pollution detected", func(t *testing.T) {
		repo := testutil.InitTempGitRepo(t)
		before := testutil.SnapshotDir(t, repo)
		if err := os.WriteFile(filepath.Join(repo, ".git", "mdf-stray"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		rec := &recordingTB{}
		testutil.AssertRepoUnchanged(rec, repo, before)
		if len(rec.errors) == 0 || !strings.Contains(rec.errors[0], ".git/mdf-stray") {
			t.Fatalf("expected .git pollution failure, got %v", rec.errors)
		}
	})

	t.Run("symlink target change detected without following symlink", func(t *testing.T) {
		repo := testutil.InitTempGitRepo(t)
		linkPath := filepath.Join(repo, "dangling-link")
		if err := os.Symlink("/nonexistent/target-a", linkPath); err != nil {
			t.Fatal(err)
		}
		before := testutil.SnapshotDir(t, repo)
		if err := os.Remove(linkPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/nonexistent/target-b", linkPath); err != nil {
			t.Fatal(err)
		}
		rec := &recordingTB{}
		testutil.AssertRepoUnchanged(rec, repo, before)
		if len(rec.errors) == 0 || !strings.Contains(rec.errors[0], "modified \"dangling-link\"") {
			t.Fatalf("expected symlink target change failure, got %v", rec.errors)
		}
	})
}

func TestRequireReleaseTier(t *testing.T) {
	t.Setenv("MDF_TEST_TIER", "release")
	testutil.RequireReleaseTier(t)
}
