package testutil_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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

	t.Run("init temp repo disables local auto-maintenance without exempting maintenance.lock", func(t *testing.T) {
		repo := testutil.InitTempGitRepo(t)
		for _, tc := range []struct {
			key  string
			want string
		}{
			{key: "gc.auto", want: "0"},
			{key: "maintenance.auto", want: "false"},
		} {
			cmd := exec.Command("git", "config", "--local", "--get", tc.key)
			cmd.Dir = repo
			cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git config --local --get %s failed: %v\n%s", tc.key, err, out)
			}
			if got := strings.TrimSpace(string(out)); got != tc.want {
				t.Fatalf("local %s = %q, want %q", tc.key, got, tc.want)
			}
		}

		// Confirm SnapshotDir / AssertRepoUnchanged still catches .git/objects/maintenance.lock side effects.
		lockPath := filepath.Join(repo, ".git", "objects", "maintenance.lock")
		beforeAdd := testutil.SnapshotDir(t, repo)
		if err := os.WriteFile(lockPath, []byte("lock"), 0o644); err != nil {
			t.Fatal(err)
		}
		recAdd := &recordingTB{}
		testutil.AssertRepoUnchanged(recAdd, repo, beforeAdd)
		if len(recAdd.errors) == 0 || !strings.Contains(recAdd.errors[0], `added ".git/objects/maintenance.lock"`) {
			t.Fatalf("expected added maintenance.lock failure, got %v", recAdd.errors)
		}

		beforeRemove := testutil.SnapshotDir(t, repo)
		if err := os.Remove(lockPath); err != nil {
			t.Fatal(err)
		}
		recRemove := &recordingTB{}
		testutil.AssertRepoUnchanged(recRemove, repo, beforeRemove)
		if len(recRemove.errors) == 0 || !strings.Contains(recRemove.errors[0], `removed ".git/objects/maintenance.lock"`) {
			t.Fatalf("expected removed maintenance.lock failure, got %v", recRemove.errors)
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

func TestBuildSynthRepoHotIndexNonRacyAndDetectsMutations(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "synth-racy-check")
	beforeBuild := time.Now().Add(-2 * time.Second)
	testutil.BuildSynthRepo(t, repo, 3, 4) // 12 .go + .gitignore + README.md + .mdf/config.yaml = 15 tracked files
	afterBuild := time.Now().Add(2 * time.Second)

	rep := testutil.InspectGitIndexRacy(t, repo)
	if rep.Entries != 15 {
		t.Fatalf("index entries = %d, want 15", rep.Entries)
	}
	if rep.RacySecCount != 0 || rep.RacyNSCount != 0 || rep.DiskRacySecCount != 0 || rep.SmudgedSizeZeroCount != 0 {
		t.Fatalf("expected zero racy/smudged entries immediately after BuildSynthRepo, got %+v", rep)
	}
	if rep.MaxEntryMTime.Unix() >= rep.IndexMTime.Unix() {
		t.Fatalf("expected max tracked mtime (%s) strictly before index mtime (%s)", rep.MaxEntryMTime, rep.IndexMTime)
	}
	if rep.IndexMTime.Before(beforeBuild) || rep.IndexMTime.After(afterBuild) {
		t.Fatalf("index mtime %s outside real build window [%s, %s]", rep.IndexMTime, beforeBuild, afterBuild)
	}
	if !slices.Contains(rep.Extensions, "TREE") || !slices.Contains(rep.Extensions, "UNTR") {
		t.Fatalf("expected TREE and UNTR index extensions, got %v", rep.Extensions)
	}

	gitStatus := func() string {
		t.Helper()
		cmd := exec.Command("git", "--no-optional-locks", "status", "--porcelain=v2", "--untracked-files=normal")
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git status failed: %v\n%s", err, out)
		}
		return string(out)
	}

	if out := gitStatus(); out != "" {
		t.Fatalf("expected clean synth repo, got status:\n%s", out)
	}

	// Mutate tracked files (equal-size branch file + different-size baseline file) and add untracked files (existing & new dir).
	if err := os.WriteFile(filepath.Join(repo, "pkg", "m000", "f000.go"),
		[]byte("package m000\n\nfunc F000() int { return 88888 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pkg", "m001", "f001.go"),
		[]byte("package m001\n// changed length\nfunc F001() int { return 42 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pkg", "m002", "new_untracked.go"),
		[]byte("package m002\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "pkg", "m_new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pkg", "m_new", "sub.go"),
		[]byte("package m_new\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out := gitStatus()
	for _, want := range []string{
		"pkg/m000/f000.go",
		"pkg/m001/f001.go",
		"? pkg/m002/new_untracked.go",
		"? pkg/m_new/",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in git status output, got:\n%s", want, out)
		}
	}
}
