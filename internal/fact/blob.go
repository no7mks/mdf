package fact

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

// BlobLoader manages single-invocation view-isolated blob reads across B, H, and W.
// Each CLI invocation or analysis call constructs a fresh local instance (zero package-level state,
// zero persistent disk locks, zero cross-call error carryover).
type dirCacheEntry struct {
	realDir string
	err     error
}

type BlobLoader struct {
	repoRoot   string
	realRoot   string
	rootPrefix string
	rootErr    error
	probe      gitprobe.ProbeResult
	runner     gitprobe.GitRunner

	mu                 sync.Mutex
	oidCache           map[string][]byte
	dirCache           map[string]dirCacheEntry
	prefetchedFor      map[Candidate]bool
	firstConcurrentErr error
}

// NewBlobLoader creates a fresh single-invocation view-isolated BlobLoader.
func NewBlobLoader(repoRoot string, probe gitprobe.ProbeResult, runner gitprobe.GitRunner) *BlobLoader {
	if runner == nil {
		runner = gitprobe.ExecGitRunner{}
	}
	l := &BlobLoader{
		repoRoot:      repoRoot,
		probe:         probe,
		runner:        runner,
		oidCache:      make(map[string][]byte, 32),
		dirCache:      make(map[string]dirCacheEntry, 32),
		prefetchedFor: make(map[Candidate]bool, 2),
	}
	if repoRoot != "" {
		realRoot, err := filepath.EvalSymlinks(repoRoot)
		if err != nil {
			l.rootErr = err
		} else {
			l.realRoot = filepath.Clean(realRoot)
			l.rootPrefix = l.realRoot + string(os.PathSeparator)
			l.dirCache["."] = dirCacheEntry{realDir: l.realRoot}
			l.dirCache[""] = dirCacheEntry{realDir: l.realRoot}
		}
	}
	// Seed oidCache with any HistoryBlobs already fetched by Probe (zero extra git calls).
	for key, data := range probe.HistoryBlobs {
		if strings.HasPrefix(key, "B:") {
			p := strings.TrimPrefix(key, "B:")
			if e, ok := probe.B.Get(p); ok && e.OID != "" {
				l.oidCache[e.OID] = data
			}
		} else if strings.HasPrefix(key, "H:") {
			p := strings.TrimPrefix(key, "H:")
			if e, ok := probe.H.Get(p); ok && e.OID != "" {
				l.oidCache[e.OID] = data
			}
		}
	}
	return l
}

// ConcurrentErr returns the first unstored worktree concurrent mismatch error (ERR_FACT_FAILED)
// observed during this loader's lifetime, or nil if none occurred.
func (l *BlobLoader) ConcurrentErr() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.firstConcurrentErr
}

func (l *BlobLoader) recordConcurrentErr(err error) {
	l.mu.Lock()
	if l.firstConcurrentErr == nil {
		l.firstConcurrentErr = err
	}
	l.mu.Unlock()
}

// BaseReader returns a view-isolated BlobReader bound to the committed base tree B.
func (l *BlobLoader) BaseReader() factindex.BlobReader {
	return l.readerFor(l.probe.B, false)
}

// HeadReader returns a view-isolated BlobReader bound to the committed HEAD tree H.
func (l *BlobLoader) HeadReader() factindex.BlobReader {
	return l.readerFor(l.probe.H, false)
}

// WorktreeReader returns a view-isolated BlobReader bound to the worktree snapshot W.
func (l *BlobLoader) WorktreeReader() factindex.BlobReader {
	return l.readerFor(l.probe.W, true)
}

// CandidateReader returns HeadReader for CandidateHead and WorktreeReader for CandidateWorktree.
func (l *BlobLoader) CandidateReader(cand Candidate) factindex.BlobReader {
	if cand == CandidateHead {
		return l.HeadReader()
	}
	return l.WorktreeReader()
}

// Prefetch performs at most 1 batched git cat-file --batch call for committed B (and H when cand==head)
// Markdown, changes/**, and .mdf/config.yaml blobs whose OIDs differ from W.
func (l *BlobLoader) Prefetch(cand Candidate) error {
	cand = normalizeCandidate(cand)
	l.mu.Lock()
	if l.prefetchedFor[cand] {
		l.mu.Unlock()
		return nil
	}
	l.mu.Unlock()

	oidSet := make(map[string]struct{})
	collectFromDiff := func(fromTree gitprobe.TreeView) {
		for _, d := range gitprobe.DiffTree(fromTree, l.probe.W) {
			if !d.FromExist || !factindex.IsRegularMode(d.From.Mode) || d.From.OID == "" {
				continue
			}
			if !isPrefetchPath(d.Path) {
				continue
			}
			oidSet[d.From.OID] = struct{}{}
		}
	}
	collectFromDiff(l.probe.B)
	if cand == CandidateHead {
		collectFromDiff(l.probe.H)
	}

	var missing []string
	l.mu.Lock()
	for oid := range oidSet {
		if _, cached := l.oidCache[oid]; !cached {
			missing = append(missing, oid)
		}
	}
	l.mu.Unlock()

	if len(missing) > 0 {
		sort.Strings(missing)
		items, err := l.runCatFileBatch(missing)
		if err != nil {
			return err
		}
		l.mu.Lock()
		for oid, it := range items {
			if !it.missing {
				l.oidCache[oid] = it.data
			}
		}
		l.mu.Unlock()
	}

	l.mu.Lock()
	l.prefetchedFor[cand] = true
	l.mu.Unlock()
	return nil
}

func isPrefetchPath(p string) bool {
	return strings.HasSuffix(p, ".md") || strings.HasPrefix(p, "changes/") || p == ".mdf/config.yaml" || scope.IsManagedThinEntryPath(p)
}

func (l *BlobLoader) readerFor(tree gitprobe.TreeView, isWorktree bool) factindex.BlobReader {
	return func(p string) ([]byte, error) {
		norm, err := config.NormalizeRepoPath(p)
		if err != nil || norm != p || norm == "." {
			return nil, fmt.Errorf("invalid repository path %q", p)
		}
		entry, ok := tree.Get(p)
		if !ok {
			return nil, os.ErrNotExist
		}
		if !factindex.IsRegularMode(entry.Mode) {
			return nil, fmt.Errorf("path %q is not a regular file (mode %s)", p, entry.Mode)
		}

		// Fast path: OID cache hit (zero I/O).
		l.mu.Lock()
		if cached, hit := l.oidCache[entry.OID]; hit {
			l.mu.Unlock()
			return cached, nil
		}
		l.mu.Unlock()

		// Hot-disk reuse when repoRoot is set and W holds the exact same OID.
		wMismatch := false
		wEntry, wOK := l.probe.W.Get(p)
		if l.repoRoot != "" && wOK && factindex.IsRegularMode(wEntry.Mode) && wEntry.OID == entry.OID {
			data, mismatch, diskErr := l.readVerifiedDiskBlob(p, entry.OID, isWorktree)
			if diskErr != nil {
				// Ordinary OS error (permission denied, symlink escape, device I/O): NEVER set firstConcurrentErr.
				return nil, diskErr
			}
			if !mismatch {
				l.mu.Lock()
				l.oidCache[entry.OID] = data
				l.mu.Unlock()
				return data, nil
			}
			wMismatch = true
		}

		// Fallback to git cat-file --batch for entry.OID.
		l.mu.Lock()
		if cached, hit := l.oidCache[entry.OID]; hit {
			l.mu.Unlock()
			return cached, nil
		}
		l.mu.Unlock()

		items, err := l.runCatFileBatch([]string{entry.OID})
		if err != nil {
			// cat-file subprocess failure or malformed output stays ERR_INTERNAL (never firstConcurrentErr).
			return nil, err
		}
		it, found := items[entry.OID]
		if found && !it.missing {
			l.mu.Lock()
			l.oidCache[entry.OID] = it.data
			l.mu.Unlock()
			return it.data, nil
		}

		// cat-file exited 0 and reported "<oid> missing":
		// When this is a real worktree content/state mismatch on an unstored W blob, record first ERR_FACT_FAILED.
		if isWorktree && wMismatch {
			cErr := errcode.New(
				errcode.ErrFactFailed,
				fmt.Sprintf("worktree file %q changed or disappeared concurrently after probe (oid %s missing from git object store); re-run to recompute from latest diff", p, entry.OID),
			)
			l.recordConcurrentErr(cErr)
			return nil, cErr
		}

		return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("git object %s for %q is missing", entry.OID, p))
	}
}

// readVerifiedDiskBlob reads p from disk under repoRoot, verifying ancestor symlink containment,
// regular file mode, and exact Git blob SHA-1 match against wantOID.
// Returns (data, false, nil) on verified match; (nil, true, nil) on real W concurrent mismatch
// (missing file, replaced by non-regular, or SHA-1 mismatch); or (nil, false, err) on ordinary I/O / security error.
func (l *BlobLoader) readVerifiedDiskBlob(p, wantOID string, isWorktree bool) ([]byte, bool, error) {
	if l.rootErr != nil {
		if !isWorktree {
			return nil, true, nil
		}
		return nil, false, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("resolve repository root %q", l.repoRoot), l.rootErr)
	}

	parentReal, err := l.resolveParentDir(path.Dir(p))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, true, nil
		}
		if !isWorktree {
			// Committed views B/H must fall back to git object store instead of failing on W disk anomalies.
			return nil, true, nil
		}
		return nil, false, err
	}

	fullPath := filepath.Join(parentReal, path.Base(p))
	info, err := os.Lstat(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, true, nil
		}
		if !isWorktree {
			return nil, true, nil
		}
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		// Probe recorded a regular file, but disk now has a directory/symlink/fifo -> real concurrent state mismatch.
		return nil, true, nil
	}

	data, err := os.ReadFile(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, true, nil
		}
		if !isWorktree {
			return nil, true, nil
		}
		return nil, false, err
	}
	if matchesGitBlobOID(data, wantOID) {
		return data, false, nil
	}
	return nil, true, nil
}

func (l *BlobLoader) resolveParentDir(relDir string) (string, error) {
	if relDir == "" {
		relDir = "."
	}
	l.mu.Lock()
	if cached, seen := l.dirCache[relDir]; seen {
		l.mu.Unlock()
		return cached.realDir, cached.err
	}
	l.mu.Unlock()

	parentReal, err := l.resolveParentDir(path.Dir(relDir))
	if err != nil {
		return "", err
	}
	cand := filepath.Join(parentReal, path.Base(relDir))
	info, err := os.Lstat(cand)
	if err != nil {
		// Do not cache transient os.ErrNotExist in case a sibling checks differently.
		if !errors.Is(err, os.ErrNotExist) {
			l.mu.Lock()
			l.dirCache[relDir] = dirCacheEntry{err: err}
			l.mu.Unlock()
		}
		return "", err
	}
	if info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
		l.mu.Lock()
		l.dirCache[relDir] = dirCacheEntry{realDir: cand}
		l.mu.Unlock()
		return cand, nil
	}
	resolved, err := filepath.EvalSymlinks(cand)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			l.mu.Lock()
			l.dirCache[relDir] = dirCacheEntry{err: err}
			l.mu.Unlock()
		}
		return "", err
	}
	resolved = filepath.Clean(resolved)
	if resolved != l.realRoot && !strings.HasPrefix(resolved, l.rootPrefix) {
		checkErr := errcode.New(errcode.ErrInternal, fmt.Sprintf("directory %q escapes repository root via symlink", relDir))
		l.mu.Lock()
		l.dirCache[relDir] = dirCacheEntry{err: checkErr}
		l.mu.Unlock()
		return "", checkErr
	}
	l.mu.Lock()
	l.dirCache[relDir] = dirCacheEntry{realDir: resolved}
	l.mu.Unlock()
	return resolved, nil
}

type catBatchItem struct {
	missing bool
	data    []byte
}

func (l *BlobLoader) runCatFileBatch(oids []string) (map[string]catBatchItem, error) {
	var stdin bytes.Buffer
	for _, oid := range oids {
		stdin.WriteString(oid)
		stdin.WriteByte('\n')
	}
	res, err := l.runner.Run(l.repoRoot, stdin.Bytes(), "--no-optional-locks", "cat-file", "--batch")
	if err != nil {
		return nil, errcode.Wrap(errcode.ErrInternal, "exec git cat-file --batch", err)
	}
	if res.ExitCode != 0 {
		msg := strings.TrimSpace(string(res.Stderr))
		if msg == "" {
			return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("git cat-file --batch failed with exit code %d", res.ExitCode))
		}
		return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("git cat-file --batch failed (rc=%d): %s", res.ExitCode, msg))
	}
	return parseCatFileBatchOutput(bytes.NewReader(res.Stdout), oids)
}

func parseCatFileBatchOutput(r io.Reader, queries []string) (map[string]catBatchItem, error) {
	br := bufio.NewReaderSize(r, 32*1024)
	out := make(map[string]catBatchItem, len(queries))
	for _, q := range queries {
		header, err := br.ReadString('\n')
		if err != nil {
			return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("read cat-file --batch header for %q", q), err)
		}
		line := strings.TrimSuffix(strings.TrimSuffix(header, "\n"), "\r")
		if line == q+" missing" {
			out[q] = catBatchItem{missing: true}
			continue
		}
		parts := strings.Split(line, " ")
		if len(parts) != 3 || parts[1] != "blob" {
			return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("malformed cat-file --batch header %q", line))
		}
		size, err := strconv.Atoi(parts[2])
		if err != nil || size < 0 {
			return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("invalid cat-file --batch size in %q", line))
		}
		payload := make([]byte, size)
		if _, err := io.ReadFull(br, payload); err != nil {
			return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("read cat-file --batch payload for %q", q), err)
		}
		nl, err := br.ReadByte()
		if err != nil || nl != '\n' {
			return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("missing trailing newline in cat-file --batch for %q", q))
		}
		out[q] = catBatchItem{data: payload}
	}
	return out, nil
}

func matchesGitBlobOID(data []byte, wantOID string) bool {
	if gitBlobSHA1(data) == wantOID {
		return true
	}
	if bytes.Contains(data, []byte("\r\n")) {
		norm := bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		if gitBlobSHA1(norm) == wantOID {
			return true
		}
	}
	return false
}

func gitBlobSHA1(data []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}
