package testutil_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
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

func serialSnapshotRef(t *testing.T, root string) testutil.DirSnapshot {
	t.Helper()
	entries := make(map[string]testutil.Entry)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()
		entry := testutil.Entry{Mode: mode}
		switch {
		case mode.IsRegular():
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			entry.SHA256 = hex.EncodeToString(sum[:])
		case mode&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			entry.LinkTarget = target
		}
		entries[filepath.ToSlash(rel)] = entry
		return nil
	})
	if err != nil {
		t.Fatalf("serialSnapshotRef(%q) failed: %v", root, err)
	}
	return testutil.DirSnapshot{Entries: entries}
}

func TestSnapshotDirConcurrentEquivalenceAndNegatives(t *testing.T) {
	repo := testutil.InitTempGitRepo(t)
	subDir := filepath.Join(repo, "files")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 80; i++ {
		p := filepath.Join(subDir, fmt.Sprintf("f%03d.txt", i))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("payload-%03d\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	linkPath := filepath.Join(repo, "dangling-link")
	if err := os.Symlink("/nonexistent/concurrent-a", linkPath); err != nil {
		t.Fatal(err)
	}

	got := testutil.SnapshotDir(t, repo)
	want := serialSnapshotRef(t, repo)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("concurrent SnapshotDir diverged from serial reference: got %d entries, want %d entries", len(got.Entries), len(want.Entries))
	}

	t.Run("1-byte content mutation and recovery", func(t *testing.T) {
		target := filepath.Join(subDir, "f042.txt")
		orig, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		mut := append([]byte(nil), orig...)
		mut[0] ^= 0x01
		if err := os.WriteFile(target, mut, 0o644); err != nil {
			t.Fatal(err)
		}
		rec := &recordingTB{}
		testutil.AssertRepoUnchanged(rec, repo, got)
		if len(rec.errors) == 0 || !strings.Contains(rec.errors[0], `modified "files/f042.txt"`) {
			t.Fatalf("expected modified files/f042.txt, got %v", rec.errors)
		}
		if err := os.WriteFile(target, orig, 0o644); err != nil {
			t.Fatal(err)
		}
		recOK := &recordingTB{}
		testutil.AssertRepoUnchanged(recOK, repo, got)
		if len(recOK.errors) != 0 {
			t.Fatalf("expected clean recovery, got %v", recOK.errors)
		}
	})

	t.Run("added untracked file and recovery", func(t *testing.T) {
		extra := filepath.Join(subDir, "untracked.tmp")
		if err := os.WriteFile(extra, []byte("new"), 0o644); err != nil {
			t.Fatal(err)
		}
		rec := &recordingTB{}
		testutil.AssertRepoUnchanged(rec, repo, got)
		if len(rec.errors) == 0 || !strings.Contains(rec.errors[0], `added "files/untracked.tmp"`) {
			t.Fatalf("expected added files/untracked.tmp, got %v", rec.errors)
		}
		if err := os.Remove(extra); err != nil {
			t.Fatal(err)
		}
		recOK := &recordingTB{}
		testutil.AssertRepoUnchanged(recOK, repo, got)
		if len(recOK.errors) != 0 {
			t.Fatalf("expected clean recovery, got %v", recOK.errors)
		}
	})

	t.Run("deleted file and recovery", func(t *testing.T) {
		target := filepath.Join(subDir, "f010.txt")
		orig, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(target); err != nil {
			t.Fatal(err)
		}
		rec := &recordingTB{}
		testutil.AssertRepoUnchanged(rec, repo, got)
		if len(rec.errors) == 0 || !strings.Contains(rec.errors[0], `removed "files/f010.txt"`) {
			t.Fatalf("expected removed files/f010.txt, got %v", rec.errors)
		}
		if err := os.WriteFile(target, orig, 0o644); err != nil {
			t.Fatal(err)
		}
		recOK := &recordingTB{}
		testutil.AssertRepoUnchanged(recOK, repo, got)
		if len(recOK.errors) != 0 {
			t.Fatalf("expected clean recovery, got %v", recOK.errors)
		}
	})

	t.Run("mode change and recovery", func(t *testing.T) {
		target := filepath.Join(subDir, "f020.txt")
		if err := os.Chmod(target, 0o755); err != nil {
			t.Fatal(err)
		}
		rec := &recordingTB{}
		testutil.AssertRepoUnchanged(rec, repo, got)
		if len(rec.errors) == 0 || !strings.Contains(rec.errors[0], `modified "files/f020.txt"`) {
			t.Fatalf("expected mode change on files/f020.txt, got %v", rec.errors)
		}
		if err := os.Chmod(target, 0o644); err != nil {
			t.Fatal(err)
		}
		recOK := &recordingTB{}
		testutil.AssertRepoUnchanged(recOK, repo, got)
		if len(recOK.errors) != 0 {
			t.Fatalf("expected clean recovery, got %v", recOK.errors)
		}
	})

	t.Run("symlink target change and recovery", func(t *testing.T) {
		if err := os.Remove(linkPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/nonexistent/concurrent-b", linkPath); err != nil {
			t.Fatal(err)
		}
		rec := &recordingTB{}
		testutil.AssertRepoUnchanged(rec, repo, got)
		if len(rec.errors) == 0 || !strings.Contains(rec.errors[0], `modified "dangling-link"`) {
			t.Fatalf("expected symlink target change, got %v", rec.errors)
		}
		if err := os.Remove(linkPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/nonexistent/concurrent-a", linkPath); err != nil {
			t.Fatal(err)
		}
		recOK := &recordingTB{}
		testutil.AssertRepoUnchanged(recOK, repo, got)
		if len(recOK.errors) != 0 {
			t.Fatalf("expected clean recovery, got %v", recOK.errors)
		}
	})

	t.Run("git internal 1-byte mutation and recovery", func(t *testing.T) {
		descPath := filepath.Join(repo, ".git", "description")
		orig, err := os.ReadFile(descPath)
		if err != nil {
			t.Fatal(err)
		}
		mut := append([]byte(nil), orig...)
		if len(mut) == 0 {
			mut = []byte("x")
		} else {
			mut[0] ^= 0x01
		}
		if err := os.WriteFile(descPath, mut, 0o644); err != nil {
			t.Fatal(err)
		}
		rec := &recordingTB{}
		testutil.AssertRepoUnchanged(rec, repo, got)
		if len(rec.errors) == 0 || !strings.Contains(rec.errors[0], `modified ".git/description"`) {
			t.Fatalf("expected .git/description 1-byte mutation failure, got %v", rec.errors)
		}
		if err := os.WriteFile(descPath, orig, 0o644); err != nil {
			t.Fatal(err)
		}
		recOK := &recordingTB{}
		testutil.AssertRepoUnchanged(recOK, repo, got)
		if len(recOK.errors) != 0 {
			t.Fatalf("expected clean recovery, got %v", recOK.errors)
		}
	})

	t.Run("empty file and large streaming file equivalence", func(t *testing.T) {
		emptyPath := filepath.Join(subDir, "empty.bin")
		if err := os.WriteFile(emptyPath, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		largePath := filepath.Join(subDir, "large.bin")
		largeData := make([]byte, 70*1024+13)
		for i := range largeData {
			largeData[i] = byte(i*31 + 7)
		}
		if err := os.WriteFile(largePath, largeData, 0o644); err != nil {
			t.Fatal(err)
		}
		origInfo, err := os.Stat(largePath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = os.Remove(emptyPath)
			_ = os.Remove(largePath)
		}()

		gotLarge := testutil.SnapshotDir(t, repo)
		wantLarge := serialSnapshotRef(t, repo)
		if !reflect.DeepEqual(gotLarge, wantLarge) {
			t.Fatalf("SnapshotDir diverged from serial reference with empty/large files")
		}

		// Flip 1 byte near EOF with identical size and exact mtime.
		mutLarge := append([]byte(nil), largeData...)
		mutLarge[len(mutLarge)-5] ^= 0x01
		if err := os.WriteFile(largePath, mutLarge, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(largePath, origInfo.ModTime(), origInfo.ModTime()); err != nil {
			t.Fatal(err)
		}
		rec := &recordingTB{}
		testutil.AssertRepoUnchanged(rec, repo, gotLarge)
		if len(rec.errors) == 0 || !strings.Contains(rec.errors[0], `modified "files/large.bin"`) {
			t.Fatalf("expected large same-size same-mtime mutation failure, got %v", rec.errors)
		}

		if err := os.WriteFile(largePath, largeData, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(largePath, origInfo.ModTime(), origInfo.ModTime()); err != nil {
			t.Fatal(err)
		}
		recOK := &recordingTB{}
		testutil.AssertRepoUnchanged(recOK, repo, gotLarge)
		if len(recOK.errors) != 0 {
			t.Fatalf("expected clean recovery after restoring large file, got %v", recOK.errors)
		}
	})

	t.Run("same-size same-mtime mutation and recovery", func(t *testing.T) {
		target := filepath.Join(subDir, "f042.txt")
		orig, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		origInfo, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		mut := append([]byte(nil), orig...)
		mut[len(mut)-2] ^= 0x01
		if err := os.WriteFile(target, mut, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(target, origInfo.ModTime(), origInfo.ModTime()); err != nil {
			t.Fatal(err)
		}
		rec := &recordingTB{}
		testutil.AssertRepoUnchanged(rec, repo, got)
		if len(rec.errors) == 0 || !strings.Contains(rec.errors[0], `modified "files/f042.txt"`) {
			t.Fatalf("expected same-size same-mtime mutation failure, got %v", rec.errors)
		}
		if err := os.WriteFile(target, orig, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(target, origInfo.ModTime(), origInfo.ModTime()); err != nil {
			t.Fatal(err)
		}
		recOK := &recordingTB{}
		testutil.AssertRepoUnchanged(recOK, repo, got)
		if len(recOK.errors) != 0 {
			t.Fatalf("expected clean recovery, got %v", recOK.errors)
		}
	})

	t.Run("deterministic first error in sorted path order", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0000 permission error test requires non-root POSIX user")
		}
		firstErrPath := filepath.Join(subDir, "f001.txt")
		secondErrPath := filepath.Join(subDir, "f079.txt")
		if err := os.Chmod(firstErrPath, 0o000); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(secondErrPath, 0o000); err != nil {
			_ = os.Chmod(firstErrPath, 0o644)
			t.Fatal(err)
		}
		defer func() {
			_ = os.Chmod(firstErrPath, 0o644)
			_ = os.Chmod(secondErrPath, 0o644)
		}()

		for iter := 0; iter < 20; iter++ {
			rec := &recordingTB{}
			_ = testutil.SnapshotDir(rec, repo)
			if len(rec.fatals) != 1 || !strings.Contains(rec.fatals[0], "f001.txt") {
				t.Fatalf("iter %d: expected deterministic first error for f001.txt, got fatals=%v", iter, rec.fatals)
			}
		}

		if err := os.Chmod(firstErrPath, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(secondErrPath, 0o644); err != nil {
			t.Fatal(err)
		}
		recOK := &recordingTB{}
		testutil.AssertRepoUnchanged(recOK, repo, got)
		if len(recOK.errors) != 0 {
			t.Fatalf("expected clean recovery after restoring permissions, got %v", recOK.errors)
		}
	})
}

func TestSnapshotDirRootSemantics(t *testing.T) {
	if dir := os.Getenv("TESTUTIL_SNAPSHOT_ROOT_DIR"); dir != "" {
		for _, root := range []string{".", "./", dir, dir + string(os.PathSeparator), ""} {
			rec := &recordingTB{}
			snap := testutil.SnapshotDir(rec, root)
			if root == "" {
				if len(rec.fatals) != 1 {
					t.Fatalf("SnapshotDir(\"\") expected fatal error, got fatals=%v entries=%d", rec.fatals, len(snap.Entries))
				}
				continue
			}
			if len(rec.fatals) != 0 {
				t.Fatalf("SnapshotDir(%q) unexpected fatal: %v", root, rec.fatals)
			}
			want := serialSnapshotRef(t, root)
			if !reflect.DeepEqual(snap, want) {
				t.Fatalf("SnapshotDir(%q) diverged from serialSnapshotRef: got=%v want=%v", root, snap.Entries, want.Entries)
			}
			for _, wantKey := range []string{".", "ab", "cb", "ln"} {
				if _, ok := snap.Entries[wantKey]; !ok {
					t.Fatalf("SnapshotDir(%q) missing key %q", root, wantKey)
				}
			}
		}
		return
	}

	dir := t.TempDir()
	for name, body := range map[string]string{
		"ab": "payload-ab\n",
		"cb": "payload-cb\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/nonexistent/rel-link", filepath.Join(dir, "ln")); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestSnapshotDirRootSemantics$")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "TESTUTIL_SNAPSHOT_ROOT_DIR="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("root semantics subprocess failed: %v\n%s", err, out)
	}
}
