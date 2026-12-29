package testutil

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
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

type snapshotEntry struct {
	rel   string
	entry Entry
}

type snapshotShard struct {
	items  []snapshotEntry
	errRel string
	err    error
}

func (s *snapshotShard) recordErr(rel string, err error) {
	if err != nil && (s.err == nil || rel < s.errRel) {
		s.err = err
		s.errRel = rel
	}
}

const (
	snapshotConcurrentThreshold = 64
	snapshotMaxWorkers          = 4
	snapshotReadBufSize         = 32 * 1024
)

func readAndHashRegular(path string, buf []byte, h hash.Hash, sumBuf *[sha256.Size]byte) (fs.FileMode, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return 0, "", err
	}
	mode := info.Mode()
	if !mode.IsRegular() {
		_ = f.Close()
		return mode, "", nil
	}

	n := 0
	for n < len(buf) {
		m, rerr := f.Read(buf[n:])
		n += m
		if rerr == io.EOF {
			if err := f.Close(); err != nil {
				return 0, "", err
			}
			sum := sha256.Sum256(buf[:n])
			return mode, hex.EncodeToString(sum[:]), nil
		}
		if rerr != nil {
			_ = f.Close()
			return 0, "", rerr
		}
	}

	h.Reset()
	_, _ = h.Write(buf[:n])
	for {
		m, rerr := f.Read(buf)
		if m > 0 {
			_, _ = h.Write(buf[:m])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			_ = f.Close()
			return 0, "", rerr
		}
	}
	if err := f.Close(); err != nil {
		return 0, "", err
	}
	return mode, hex.EncodeToString(h.Sum(sumBuf[:0])), nil
}

func snapshotDirEntries(root, relDir string, shard *snapshotShard, buf []byte, h hash.Hash, sumBuf *[sha256.Size]byte, subdirs []string) []string {
	fullDir := root
	errRel := "."
	if relDir != "" {
		fullDir = filepath.Join(root, filepath.FromSlash(relDir))
		errRel = relDir
	}
	df, err := os.Open(fullDir)
	if err != nil {
		shard.recordErr(errRel, err)
		return subdirs
	}
	des, err := df.ReadDir(-1)
	if closeErr := df.Close(); err == nil && closeErr != nil {
		err = closeErr
	}
	if err != nil {
		shard.recordErr(errRel, err)
		return subdirs
	}

	for _, de := range des {
		name := de.Name()
		rel := name
		if relDir != "" {
			rel = relDir + "/" + name
		}
		fullPath := filepath.Join(fullDir, name)
		if de.Type().IsRegular() {
			mode, sha, err := readAndHashRegular(fullPath, buf, h, sumBuf)
			if err != nil {
				shard.recordErr(rel, err)
				continue
			}
			if mode.IsRegular() {
				shard.items = append(shard.items, snapshotEntry{rel: rel, entry: Entry{Mode: mode, SHA256: sha}})
				continue
			}
		}

		info, err := os.Lstat(fullPath)
		if err != nil {
			shard.recordErr(rel, err)
			continue
		}
		mode := info.Mode()
		switch {
		case mode.IsDir():
			shard.items = append(shard.items, snapshotEntry{rel: rel, entry: Entry{Mode: mode}})
			subdirs = append(subdirs, rel)
		case mode.IsRegular():
			// Fallback for filesystems where DirEntry.Type returns ModeIrregular/unknown.
			rmode, sha, err := readAndHashRegular(fullPath, buf, h, sumBuf)
			if err != nil {
				shard.recordErr(rel, err)
				continue
			}
			shard.items = append(shard.items, snapshotEntry{rel: rel, entry: Entry{Mode: rmode, SHA256: sha}})
		case mode&os.ModeSymlink != 0:
			target, err := os.Readlink(fullPath)
			if err != nil {
				shard.recordErr(rel, err)
				continue
			}
			shard.items = append(shard.items, snapshotEntry{rel: rel, entry: Entry{Mode: mode, LinkTarget: target}})
		default:
			shard.items = append(shard.items, snapshotEntry{rel: rel, entry: Entry{Mode: mode}})
		}
	}
	return subdirs
}

func snapshotDir(root string) (DirSnapshot, error) {
	rootInfo, err := os.Lstat(root)
	if err != nil {
		return DirSnapshot{}, err
	}
	rootMode := rootInfo.Mode()
	if !rootMode.IsDir() {
		entry := Entry{Mode: rootMode}
		switch {
		case rootMode.IsRegular():
			buf := make([]byte, snapshotReadBufSize)
			var sumBuf [sha256.Size]byte
			mode, sha, err := readAndHashRegular(root, buf, sha256.New(), &sumBuf)
			if err != nil {
				return DirSnapshot{}, err
			}
			entry = Entry{Mode: mode, SHA256: sha}
		case rootMode&os.ModeSymlink != 0:
			target, err := os.Readlink(root)
			if err != nil {
				return DirSnapshot{}, err
			}
			entry.LinkTarget = target
		}
		return DirSnapshot{Entries: map[string]Entry{".": entry}}, nil
	}

	workers := runtime.GOMAXPROCS(0)
	if workers > snapshotMaxWorkers {
		workers = snapshotMaxWorkers
	}
	if workers < 1 {
		workers = 1
	}

	shards := make([]snapshotShard, workers)
	shards[0].items = append(shards[0].items, snapshotEntry{rel: ".", entry: Entry{Mode: rootMode}})
	dirQ := []string{""}

	// Fast serial path on the calling goroutine avoids worker setup on small repos.
	buf := make([]byte, snapshotReadBufSize)
	h := sha256.New()
	var sumBuf [sha256.Size]byte
	var subdirs []string
	for len(dirQ) > 0 && (workers <= 1 || len(shards[0].items) < snapshotConcurrentThreshold) {
		relDir := dirQ[len(dirQ)-1]
		dirQ = dirQ[:len(dirQ)-1]
		subdirs = snapshotDirEntries(root, relDir, &shards[0], buf, h, &sumBuf, subdirs[:0])
		if len(subdirs) > 0 {
			dirQ = append(dirQ, subdirs...)
		}
	}

	if len(dirQ) > 0 {
		var qMu sync.Mutex
		cond := sync.NewCond(&qMu)
		inFlight := 0
		runWorker := func(wid int, wbuf []byte, wh hash.Hash, wsum *[sha256.Size]byte, wsubdirs []string) {
			shard := &shards[wid]
			for {
				qMu.Lock()
				for len(dirQ) == 0 && inFlight > 0 {
					cond.Wait()
				}
				if len(dirQ) == 0 {
					cond.Broadcast()
					qMu.Unlock()
					return
				}
				relDir := dirQ[len(dirQ)-1]
				dirQ = dirQ[:len(dirQ)-1]
				inFlight++
				qMu.Unlock()

				wsubdirs = snapshotDirEntries(root, relDir, shard, wbuf, wh, wsum, wsubdirs[:0])

				qMu.Lock()
				if len(wsubdirs) > 0 {
					dirQ = append(dirQ, wsubdirs...)
				}
				inFlight--
				if len(dirQ) > 0 || inFlight == 0 {
					cond.Broadcast()
				}
				qMu.Unlock()
			}
		}

		var wg sync.WaitGroup
		wg.Add(workers - 1)
		for w := 1; w < workers; w++ {
			go func(wid int) {
				defer wg.Done()
				var s [sha256.Size]byte
				runWorker(wid, make([]byte, snapshotReadBufSize), sha256.New(), &s, nil)
			}(w)
		}
		runWorker(0, buf, h, &sumBuf, subdirs)
		wg.Wait()
	}

	total := 0
	var firstErr error
	firstErrRel := ""
	for i := range shards {
		if shards[i].err != nil && (firstErr == nil || shards[i].errRel < firstErrRel) {
			firstErr = shards[i].err
			firstErrRel = shards[i].errRel
		}
		total += len(shards[i].items)
	}
	if firstErr != nil {
		return DirSnapshot{}, firstErr
	}

	entries := make(map[string]Entry, total)
	for i := range shards {
		for _, it := range shards[i].items {
			entries[it.rel] = it.entry
		}
	}
	return DirSnapshot{Entries: entries}, nil
}

func entriesEqual(before, after map[string]Entry) bool {
	if len(before) != len(after) {
		return false
	}
	for k, b := range before {
		if a, ok := after[k]; !ok || a != b {
			return false
		}
	}
	return true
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
	if entriesEqual(before.Entries, after.Entries) {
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
