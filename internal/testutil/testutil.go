package testutil

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
)

// TB is the minimal testing assertion interface accepted by testutil helpers.
type TB interface {
	Helper()
	Fatalf(format string, args ...any)
	Errorf(format string, args ...any)
}

// Entry records the immutable metadata and content hash of a filesystem entry.
type Entry struct {
	Mode       fs.FileMode
	SHA256     string
	LinkTarget string
}

// DirSnapshot stores a complete recursive Lstat snapshot of a directory tree,
// including .git/** objects, index, refs, and untracked files.
type DirSnapshot struct {
	Entries map[string]Entry
}

// AssertErrCode verifies that err carries the exact structured errcode.Code.
func AssertErrCode(tb TB, err error, want errcode.Code) {
	tb.Helper()
	if err == nil {
		tb.Errorf("expected error with code %q, got nil", want)
		return
	}
	got, ok := errcode.CodeOf(err)
	if !ok {
		tb.Errorf("expected structured errcode %q, got non-errcode error: %v", want, err)
		return
	}
	if got != want {
		tb.Errorf("errcode = %q, want %q (full error: %v)", got, want, err)
	}
}

// AssertExitErrCode verifies CLI negative-path exit code, empty stdout, and
// exact "mdf: [<wantCode>]" machine prefix on the first line of stderr.
func AssertExitErrCode(tb TB, exitCode int, stdout, stderr string, wantExit int, wantCode errcode.Code) {
	tb.Helper()
	if exitCode != wantExit {
		tb.Errorf("exitCode = %d, want %d (stderr=%q)", exitCode, wantExit, stderr)
	}
	if stdout != "" {
		tb.Errorf("stdout = %q, want empty string on error path", stdout)
	}
	firstLine := strings.TrimSuffix(strings.SplitN(stderr, "\n", 2)[0], "\r")
	wantPrefix := fmt.Sprintf("mdf: [%s]", wantCode)
	if !strings.HasPrefix(firstLine, wantPrefix) {
		tb.Errorf("stderr first line = %q, want prefix %q", firstLine, wantPrefix)
	}
}

// SnapshotDir walks root using Lstat (without following symlinks) and records
// every relative entry's mode, regular-file SHA-256, and symlink target.
func SnapshotDir(tb TB, root string) DirSnapshot {
	tb.Helper()
	snap, err := snapshotDir(root)
	if err != nil {
		tb.Fatalf("SnapshotDir(%q) failed: %v", root, err)
	}
	return snap
}

type snapshotFile struct {
	path string
	rel  string
	mode fs.FileMode
}

const (
	snapshotConcurrentThreshold = 64
	snapshotMaxWorkers          = 4
)

func snapshotDir(root string) (DirSnapshot, error) {
	entries := make(map[string]Entry)
	var files []snapshotFile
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
		relSlash := filepath.ToSlash(rel)
		switch {
		case mode.IsRegular():
			files = append(files, snapshotFile{
				path: path,
				rel:  relSlash,
				mode: mode,
			})
		case mode&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			entries[relSlash] = Entry{Mode: mode, LinkTarget: target}
		default:
			entries[relSlash] = Entry{Mode: mode}
		}
		return nil
	})
	if err != nil {
		return DirSnapshot{}, err
	}
	if len(files) == 0 {
		return DirSnapshot{Entries: entries}, nil
	}
	sort.Slice(files, func(i, j int) bool { return files[i].rel < files[j].rel })

	workers := runtime.GOMAXPROCS(0)
	if workers > snapshotMaxWorkers {
		workers = snapshotMaxWorkers
	}
	if len(files) < snapshotConcurrentThreshold || workers <= 1 {
		for _, f := range files {
			data, err := os.ReadFile(f.path)
			if err != nil {
				return DirSnapshot{}, err
			}
			sum := sha256.Sum256(data)
			entries[f.rel] = Entry{Mode: f.mode, SHA256: hex.EncodeToString(sum[:])}
		}
		return DirSnapshot{Entries: entries}, nil
	}

	hashes := make([]string, len(files))
	errs := make([]error, len(files))
	var next atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1) - 1)
				if i >= len(files) {
					return
				}
				data, err := os.ReadFile(files[i].path)
				if err != nil {
					errs[i] = err
					continue
				}
				sum := sha256.Sum256(data)
				hashes[i] = hex.EncodeToString(sum[:])
			}
		}()
	}
	wg.Wait()

	for i, f := range files {
		if errs[i] != nil {
			return DirSnapshot{}, errs[i]
		}
		entries[f.rel] = Entry{Mode: f.mode, SHA256: hashes[i]}
	}
	return DirSnapshot{Entries: entries}, nil
}

// AssertRepoUnchanged asserts that root matches before with zero filesystem
// or .git/** side effects.
func AssertRepoUnchanged(tb TB, root string, before DirSnapshot) {
	tb.Helper()
	after, err := snapshotDir(root)
	if err != nil {
		tb.Errorf("AssertRepoUnchanged(%q) snapshot failed: %v", root, err)
		return
	}

	var diffs []string
	allKeys := make(map[string]struct{}, len(before.Entries)+len(after.Entries))
	for k := range before.Entries {
		allKeys[k] = struct{}{}
	}
	for k := range after.Entries {
		allKeys[k] = struct{}{}
	}

	keys := make([]string, 0, len(allKeys))
	for k := range allKeys {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		b, okB := before.Entries[k]
		a, okA := after.Entries[k]
		switch {
		case !okB:
			diffs = append(diffs, fmt.Sprintf("added %q (mode=%v sha256=%s link=%q)", k, a.Mode, a.SHA256, a.LinkTarget))
		case !okA:
			diffs = append(diffs, fmt.Sprintf("removed %q", k))
		case b != a:
			diffs = append(diffs, fmt.Sprintf("modified %q: before=%+v after=%+v", k, b, a))
		}
	}
	if len(diffs) > 0 {
		tb.Errorf("unexpected repository side effects under %s:\n%s", root, strings.Join(diffs, "\n"))
	}
}

// InitTempGitRepo initializes an isolated temporary Git repository with one
// committed file and deterministic local config.
func InitTempGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init")
	AppendGitConfig(t, filepath.Join(dir, ".git", "config"),
		"\n[user]\n\tname = MDF Test\n\temail = mdf-test@example.invalid\n[commit]\n\tgpgsign = false\n[tag]\n\tgpgsign = false\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n")

	readme := filepath.Join(dir, "README.md")
	if err := os.WriteFile(readme, []byte("# temp repo\n"), 0o644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "-m", "init")
	return dir
}

// AppendGitConfig appends static INI configuration lines directly to an
// existing local Git config file without spawning extra git config subprocesses.
func AppendGitConfig(t *testing.T, cfgPath, extra string) {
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

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
}

// RequireReleaseTier skips t unless MDF_TEST_TIER=release is set.
func RequireReleaseTier(t *testing.T) {
	t.Helper()
	if os.Getenv("MDF_TEST_TIER") != "release" {
		t.Skip("set MDF_TEST_TIER=release to run release-tier test")
	}
}
