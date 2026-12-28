package gitprobe

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/no7mks/mdf/internal/errcode"
)

// BaseState describes the merge-base resolution state between TargetRef and HEAD.
type BaseState string

const (
	BaseResolved      BaseState = "resolved"
	BaseUnborn        BaseState = "unborn"
	BaseTargetMissing BaseState = "target_missing"
	BaseDisjoint      BaseState = "disjoint"
)

// BaseStateError returns ERR_TARGET_NOT_FOUND when state is not BaseResolved, or nil otherwise.
func BaseStateError(state BaseState, targetRef string) error {
	switch state {
	case BaseResolved:
		return nil
	case BaseUnborn:
		return errcode.New(errcode.ErrTargetNotFound, "HEAD is unborn (no commits yet)")
	case BaseTargetMissing:
		return errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("target ref %q not found locally", targetRef))
	case BaseDisjoint:
		return errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("no common ancestor between %q and HEAD", targetRef))
	default:
		return errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("target ref %q base is unresolved (%s)", targetRef, state))
	}
}

// GitResult captures the raw result of a single git subprocess invocation.
type GitResult struct {
	ExitCode int
	Stdout   []byte
	Stderr   []byte
}

// GitRunner executes read-only git commands. Production uses ExecGitRunner (normal PATH);
// unit tests can inject deterministic or counting runners.
type GitRunner interface {
	Run(dir string, stdin []byte, args ...string) (GitResult, error)
	RunStream(dir string, args []string, parse func(r io.Reader) error) (exitCode int, stderr []byte, err error)
}

// ExecGitRunner invokes git via standard PATH lookup (exec.LookPath("git")).
type ExecGitRunner struct {
	gitBin string
	env    []string
}

func gitEnv() []string {
	return append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
}

func (r ExecGitRunner) prepareCmd(dir string, args []string) (*exec.Cmd, error) {
	gitBin := r.gitBin
	if gitBin == "" {
		var err error
		gitBin, err = exec.LookPath("git")
		if err != nil {
			return nil, errcode.Wrap(errcode.ErrInternal, "locate git in PATH", err)
		}
	}
	cmd := exec.Command(gitBin, args...)
	cmd.Dir = dir
	if len(r.env) > 0 {
		cmd.Env = r.env
	} else {
		cmd.Env = gitEnv()
	}
	return cmd, nil
}

// Run executes git with optional stdin bytes and captures stdout/stderr.
func (r ExecGitRunner) Run(dir string, stdin []byte, args ...string) (GitResult, error) {
	cmd, err := r.prepareCmd(dir, args)
	if err != nil {
		return GitResult{}, err
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if runErr == nil {
		return GitResult{ExitCode: 0, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, nil
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return GitResult{ExitCode: exitErr.ExitCode(), Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, nil
	}
	return GitResult{}, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("exec git %v", args), runErr)
}

// RunStream launches git and streams stdout directly into parse while the subprocess runs.
func (r ExecGitRunner) RunStream(dir string, args []string, parse func(r io.Reader) error) (int, []byte, error) {
	cmd, err := r.prepareCmd(dir, args)
	if err != nil {
		return -1, nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return -1, nil, errcode.Wrap(errcode.ErrInternal, "open git stdout pipe", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return -1, nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("start git %v", args), err)
	}
	parseErr := parse(stdout)
	_, _ = io.Copy(io.Discard, stdout)
	waitErr := cmd.Wait()
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			return exitErr.ExitCode(), stderr.Bytes(), nil
		}
		return -1, stderr.Bytes(), errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("wait git %v", args), waitErr)
	}
	if parseErr != nil {
		return 0, stderr.Bytes(), parseErr
	}
	return 0, stderr.Bytes(), nil
}

// Wave1DiffRecord exposes a read-only B->H diff entry from Wave 1.
type Wave1DiffRecord struct {
	Path     string
	BaseMode string
	BaseOID  string
	HeadMode string
	HeadOID  string
}

// Wave1Snapshot exposes read-only Wave-1 facts right before Wave-2 hash-object runs.
type Wave1Snapshot struct {
	BaseState             BaseState
	Branch                string
	NeedMultiBase         bool
	AmbiguousEmptyDeletes bool
	StatusPaths           map[string]struct{}
	DiffRecords           []Wave1DiffRecord
}

// Options configures a single read-only two-wave Probe execution.
type Options struct {
	TargetRef            string
	PreferRemoteTracking bool
	ManagedPrefixes      []string
	HistoryPaths         []string
	Runner               GitRunner
	OnBeforeWave2Hash    func(Wave1Snapshot)
	// CommittedOnly is for HEAD readers that never evaluate W. Keep HistoryPaths
	// for configuration resolution and omit other unstaged/untracked contents.
	CommittedOnly bool
}

// ProbeResult contains B/H/W TreeViews and branch/base metadata.
// In CommittedOnly mode W is only a disk reuse hint, not a worktree snapshot.
type ProbeResult struct {
	Repo         RepoInfo
	Branch       string
	HeadOID      string
	Unborn       bool
	Detached     bool
	BaseState    BaseState
	BaseOID      string
	MergeBases   []string
	B            TreeView
	H            TreeView
	W            TreeView
	HistoryBlobs map[string][]byte
}

// Probe executes the O(1) two-wave read-only Git probe against repo.
// Wave 1 runs 4 concurrent plumbing commands; Wave 2 runs at most 4 batched slots on demand.
func Probe(repo RepoInfo, opts Options) (ProbeResult, error) {
	runner := opts.Runner
	if runner == nil {
		gitBin, err := exec.LookPath("git")
		if err != nil {
			return ProbeResult{}, errcode.Wrap(errcode.ErrInternal, "locate git in PATH", err)
		}
		runner = ExecGitRunner{gitBin: gitBin, env: gitEnv()}
	}
	target := opts.TargetRef
	if target == "" {
		target = "main"
	}
	probeTarget := target
	if opts.PreferRemoteTracking {
		probeTarget = resolveRemoteTrackingRef(repo, target)
	}

	var (
		stData    statusData
		stRC      int
		stStderr  []byte
		stErr     error
		idxMap    map[string]TreeEntry
		idxConf   []string
		idxRC     int
		idxStderr []byte
		idxErr    error
		diffRecs  []diffRecord
		diffRC    int
		diffStd   []byte
		diffErr   error
		mbRes     GitResult
		mbErr     error
	)

	// Wave 1: 4 concurrent read-only --no-optional-locks commands with streaming parse.
	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		args := []string{
			"--no-optional-locks", "status",
			"--porcelain=v2", "--branch", "--no-renames",
			"--ignore-submodules=none", "-z", "--untracked-files=normal",
		}
		stRC, stStderr, stErr = runner.RunStream(repo.Root, args, func(r io.Reader) error {
			var err error
			stData, err = parseStatusV2(r)
			return err
		})
	}()
	go func() {
		defer wg.Done()
		args := []string{"--no-optional-locks", "ls-files", "--stage", "-z"}
		idxRC, idxStderr, idxErr = runner.RunStream(repo.Root, args, func(r io.Reader) error {
			var err error
			idxMap, idxConf, err = parseLsFilesStage(r)
			return err
		})
	}()
	go func() {
		defer wg.Done()
		args := []string{
			"--no-optional-locks", "diff",
			"--raw", "--no-abbrev", "--no-renames",
			"--ignore-submodules=none", "-z",
			probeTarget + "...HEAD",
		}
		diffRC, diffStd, diffErr = runner.RunStream(repo.Root, args, func(r io.Reader) error {
			var err error
			diffRecs, err = parseDiffRaw(r)
			return err
		})
	}()
	go func() {
		defer wg.Done()
		mbRes, mbErr = runner.Run(repo.Root, nil, "--no-optional-locks", "merge-base", "--all", probeTarget, "HEAD")
	}()
	wg.Wait()

	// Step 1: status & ls-files baseline error checks (independent of target/HEAD commits).
	if stErr != nil {
		return ProbeResult{}, stErr
	}
	if stRC != 0 {
		return ProbeResult{}, classifyGitFailure("git status", stRC, stStderr)
	}
	if idxErr != nil {
		return ProbeResult{}, idxErr
	}
	if idxRC != 0 {
		return ProbeResult{}, classifyGitFailure("git ls-files --stage", idxRC, idxStderr)
	}

	// Step 2: Unresolved merge conflict short-circuit (before Wave 2).
	if len(idxConf) > 0 || len(stData.Conflicts) > 0 {
		conflicts := dedupeSorted(append(idxConf, stData.Conflicts...))
		return ProbeResult{}, errcode.New(errcode.ErrMergeConflict, fmt.Sprintf("unresolved merge conflicts: %s", strings.Join(conflicts, ", ")))
	}

	res := ProbeResult{
		Repo:         repo,
		Branch:       stData.Branch,
		HeadOID:      stData.HeadOID,
		Unborn:       stData.Unborn,
		Detached:     stData.Detached,
		HistoryBlobs: make(map[string][]byte),
	}

	// Step 3 & 4: Determine BaseState & BaseOID using strict Wave 1 exit-code priority.
	needMultiBaseLsTree := false
	if stData.Unborn {
		res.BaseState = BaseUnborn
	} else {
		if mbErr != nil {
			return ProbeResult{}, mbErr
		}
		switch mbRes.ExitCode {
		case 128:
			res.BaseState = BaseTargetMissing
		case 1:
			if repo.IsShallow {
				return ProbeResult{}, errcode.New(errcode.ErrShallowHistory, fmt.Sprintf("shallow repository lacks history to find merge-base between %q and HEAD", target))
			}
			res.BaseState = BaseDisjoint
		case 0:
			bases := parseMergeBases(mbRes.Stdout)
			if len(bases) == 0 {
				return ProbeResult{}, errcode.New(errcode.ErrInternal, "git merge-base returned exit 0 without commit OIDs")
			}
			res.BaseState = BaseResolved
			res.MergeBases = bases
			res.BaseOID = bases[0]
			if len(bases) == 1 {
				if diffErr != nil {
					return ProbeResult{}, diffErr
				}
				if diffRC != 0 {
					return ProbeResult{}, classifyGitFailure("git diff --raw", diffRC, diffStd)
				}
			} else if res.BaseOID != res.HeadOID {
				needMultiBaseLsTree = true
			}
		default:
			return ProbeResult{}, classifyGitFailure("git merge-base --all", mbRes.ExitCode, mbRes.Stderr)
		}
	}

	// Construct H, W, and B as delta overlays over the immutable index base map (zero 10k map cloning).
	idxBase := &idxMap
	var hBase *map[string]TreeEntry
	var hOverlay map[string]treeDelta
	if !stData.Unborn {
		hBase = idxBase
		if len(stData.Records) > 0 {
			hOverlay = make(map[string]treeDelta, len(stData.Records))
		}
	}
	var wOverlay map[string]treeDelta
	ensureWOverlay := func() {
		if wOverlay == nil {
			wOverlay = make(map[string]treeDelta, len(stData.Records)+len(stData.Untracked)+4)
		}
	}

	var (
		regularToHash         []string
		regularModes          = make(map[string]string)
		ambiguousEmptyDeletes []string
		foldedCandidates      = append([]string(nil), stData.FoldedDirs...)
	)

	for _, rec := range stData.Records {
		// Reconstruct H from Index + status record.
		if !stData.Unborn {
			if rec.MH == "000000" {
				hOverlay[rec.Path] = treeDelta{present: false}
			} else {
				hOverlay[rec.Path] = treeDelta{present: true, entry: TreeEntry{Mode: rec.MH, OID: rec.HH}}
				if rec.XY == ".D" && rec.HI == emptyBlobOID {
					ambiguousEmptyDeletes = append(ambiguousEmptyDeletes, rec.Path)
				}
			}
		}

		// Reconstruct W for dirty tracked entries or dirty submodules.
		subDirty := len(rec.Sub) == 4 && rec.Sub[0] == 'S' && (rec.Sub[2] == 'M' || rec.Sub[3] == 'U')
		subCommitChanged := len(rec.Sub) == 4 && rec.Sub[0] == 'S' && rec.Sub[1] == 'C'
		if rec.XY[1] == '.' && !subDirty && !subCommitChanged {
			continue
		}

		// HEAD readers can reuse clean disk blobs, never a dirty index entry.
		// Keep deletions below so file-to-directory replacements are detected.
		if opts.CommittedOnly && rec.MW != "000000" && !slices.Contains(opts.HistoryPaths, rec.Path) {
			ensureWOverlay()
			wOverlay[rec.Path] = treeDelta{present: false}
			continue
		}
		fullPath := filepath.Join(repo.Root, filepath.FromSlash(rec.Path))
		switch rec.MW {
		case "000000":
			ensureWOverlay()
			wOverlay[rec.Path] = treeDelta{present: false}
			// File -> Dir replacement: status only emits .D for the removed file, not ? dir/.
			if info, err := os.Lstat(fullPath); err == nil && info.IsDir() {
				foldedCandidates = append(foldedCandidates, rec.Path+"/")
			}
		case "100644", "100755":
			if info, err := os.Lstat(fullPath); err == nil && info.Mode().IsRegular() {
				regularToHash = append(regularToHash, rec.Path)
				regularModes[rec.Path] = rec.MW
			} else {
				ensureWOverlay()
				wOverlay[rec.Path] = treeDelta{present: false}
			}
		case "120000":
			ensureWOverlay()
			if target, err := os.Readlink(fullPath); err == nil {
				wOverlay[rec.Path] = treeDelta{present: true, entry: TreeEntry{Mode: "120000", OID: gitBlobSHA1([]byte(target))}}
			} else {
				wOverlay[rec.Path] = treeDelta{present: false}
			}
		case "160000":
			ensureWOverlay()
			subOID := rec.HI
			if rec.XY[1] == 'M' || subCommitChanged {
				subOID = resolveSubmoduleHEAD(fullPath, rec.HI)
			}
			wOverlay[rec.Path] = treeDelta{present: true, entry: TreeEntry{Mode: "160000", OID: subOID, SubmoduleDirty: subDirty}}
		}
	}

	// Wave 2 Slot ②: Narrowed expansion for folded untracked dirs (and file->dir replacements).
	untrackedPaths := append([]string(nil), stData.Untracked...)
	prefixes := opts.ManagedPrefixes
	if opts.CommittedOnly {
		prefixes = opts.HistoryPaths
		if len(prefixes) == 0 {
			foldedCandidates = nil
		}
	}
	narrowedDirs := narrowFoldedDirs(repo.Root, foldedCandidates, prefixes)
	if len(narrowedDirs) > 0 {
		args := append([]string{"--no-optional-locks", "ls-files", "--others", "--exclude-standard", "-z", "--"}, narrowedDirs...)
		var unfolded []string
		rc, stderr, err := runner.RunStream(repo.Root, args, func(r io.Reader) error {
			var pErr error
			unfolded, pErr = parseNulStrings(r)
			return pErr
		})
		if err != nil {
			return ProbeResult{}, err
		}
		if rc != 0 {
			return ProbeResult{}, classifyGitFailure("git ls-files --others", rc, stderr)
		}
		untrackedPaths = append(untrackedPaths, unfolded...)
	}

	// Process untracked entries (lazy effective core.fileMode lookup only if an exec bit is seen).
	fileModeLoaded := false
	effFileMode := true
	for _, rawU := range untrackedPaths {
		isTrailingSlash := strings.HasSuffix(rawU, "/")
		u := strings.TrimSuffix(rawU, "/")
		if u == "" || (opts.CommittedOnly && !slices.Contains(opts.HistoryPaths, u)) {
			continue
		}
		fullPath := filepath.Join(repo.Root, filepath.FromSlash(u))
		info, err := os.Lstat(fullPath)
		if err != nil {
			continue
		}
		switch {
		case isTrailingSlash || info.IsDir():
			if nestedOID := resolveSubmoduleHEAD(fullPath, ""); nestedOID != "" {
				ensureWOverlay()
				wOverlay[u] = treeDelta{present: true, entry: TreeEntry{Mode: "160000", OID: nestedOID}}
			}
		case info.Mode()&os.ModeSymlink != 0:
			if target, err := os.Readlink(fullPath); err == nil {
				ensureWOverlay()
				wOverlay[u] = treeDelta{present: true, entry: TreeEntry{Mode: "120000", OID: gitBlobSHA1([]byte(target))}}
			}
		case info.Mode().IsRegular():
			mode := "100644"
			if info.Mode()&0o111 != 0 {
				if !fileModeLoaded {
					effFileMode = readEffectiveFileMode(repo)
					fileModeLoaded = true
				}
				if effFileMode {
					mode = "100755"
				}
			}
			regularToHash = append(regularToHash, u)
			regularModes[u] = mode
		}
	}

	// Wave 2 Slot ③: Single batched read-only git hash-object --stdin-paths (no -w).
	if len(regularToHash) > 0 {
		if opts.OnBeforeWave2Hash != nil {
			stPaths := make(map[string]struct{}, len(stData.Records)+len(untrackedPaths))
			for _, rec := range stData.Records {
				stPaths[rec.Path] = struct{}{}
			}
			for _, u := range untrackedPaths {
				stPaths[strings.TrimSuffix(u, "/")] = struct{}{}
			}
			w1Diffs := make([]Wave1DiffRecord, len(diffRecs))
			for i, d := range diffRecs {
				w1Diffs[i] = Wave1DiffRecord{
					Path:     d.Path,
					BaseMode: d.MB,
					BaseOID:  d.HB,
					HeadMode: d.MH,
					HeadOID:  d.HH,
				}
			}
			opts.OnBeforeWave2Hash(Wave1Snapshot{
				BaseState:             res.BaseState,
				Branch:                res.Branch,
				NeedMultiBase:         needMultiBaseLsTree,
				AmbiguousEmptyDeletes: len(ambiguousEmptyDeletes) > 0,
				StatusPaths:           stPaths,
				DiffRecords:           w1Diffs,
			})
		}
		ensureWOverlay()
		oids, err := batchHashRegularFiles(runner, repo.Root, regularToHash)
		if err != nil {
			return ProbeResult{}, err
		}
		for _, p := range regularToHash {
			oid, ok := oids[p]
			if !ok {
				wOverlay[p] = treeDelta{present: false}
				continue
			}
			wOverlay[p] = treeDelta{present: true, entry: TreeEntry{Mode: regularModes[p], OID: oid}}
		}
	}

	// Wave 2 Slot ① (only when multi-base) or O(|diff|) delta overlay B construction.
	var bBase *map[string]TreeEntry
	var bOverlay map[string]treeDelta
	var diffPaths map[string]struct{}
	switch {
	case res.BaseOID == "":
		// Empty B tree.
	case needMultiBaseLsTree:
		args := []string{"--no-optional-locks", "ls-tree", "-r", "-z", res.BaseOID}
		var bMap map[string]TreeEntry
		rc, stderr, err := runner.RunStream(repo.Root, args, func(r io.Reader) error {
			var pErr error
			bMap, pErr = parseLsTree(r)
			return pErr
		})
		if err != nil {
			return ProbeResult{}, err
		}
		if rc != 0 {
			return ProbeResult{}, classifyGitFailure("git ls-tree", rc, stderr)
		}
		bBase = &bMap
	case res.BaseOID == res.HeadOID:
		bBase = hBase
		bOverlay = maps.Clone(hOverlay)
	default:
		bBase = hBase
		bOverlay = make(map[string]treeDelta, len(hOverlay)+len(diffRecs))
		for k, v := range hOverlay {
			bOverlay[k] = v
		}
		diffPaths = make(map[string]struct{}, len(diffRecs))
		for _, d := range diffRecs {
			diffPaths[d.Path] = struct{}{}
			if d.MB == "000000" {
				bOverlay[d.Path] = treeDelta{present: false}
			} else {
				bOverlay[d.Path] = treeDelta{present: true, entry: TreeEntry{Mode: d.MB, OID: d.HB}}
			}
		}
	}

	bView := newOverlayTreeView(bBase, bOverlay)
	hView := newOverlayTreeView(hBase, hOverlay)
	wView := newOverlayTreeView(idxBase, wOverlay)

	// Wave 2 Slot ④: Single combined cat-file --batch for ambiguous .D+emptyBlobOID and HistoryPaths.
	var batchQueries []string
	querySeen := make(map[string]struct{})
	addQuery := func(q string) {
		if _, ok := querySeen[q]; !ok {
			querySeen[q] = struct{}{}
			batchQueries = append(batchQueries, q)
		}
	}

	for _, p := range ambiguousEmptyDeletes {
		addQuery("HEAD:" + p)
	}

	type historyReq struct {
		key   string
		query string
	}
	var historyReqs []historyReq
	for _, p := range opts.HistoryPaths {
		wEntry, wOK := wView.Get(p)
		hEntry, hOK := hView.Get(p)
		if bEntry, ok := bView.Get(p); ok && bEntry.OID != "" {
			if !wOK || wEntry.OID != bEntry.OID || !hOK || hEntry.OID != bEntry.OID {
				addQuery(bEntry.OID)
				historyReqs = append(historyReqs, historyReq{key: "B:" + p, query: bEntry.OID})
			}
		}
		if hOK && hEntry.OID != "" {
			if !wOK || wEntry.OID != hEntry.OID {
				addQuery(hEntry.OID)
				historyReqs = append(historyReqs, historyReq{key: "H:" + p, query: hEntry.OID})
			}
		}
	}

	if len(batchQueries) > 0 {
		var stdin bytes.Buffer
		for _, q := range batchQueries {
			stdin.WriteString(q)
			stdin.WriteByte('\n')
		}
		catRes, err := runner.Run(repo.Root, stdin.Bytes(), "--no-optional-locks", "cat-file", "--batch")
		if err != nil {
			return ProbeResult{}, err
		}
		if catRes.ExitCode != 0 {
			return ProbeResult{}, classifyGitFailure("git cat-file --batch", catRes.ExitCode, catRes.Stderr)
		}
		items, err := parseCatFileBatch(bytes.NewReader(catRes.Stdout), batchQueries)
		if err != nil {
			return ProbeResult{}, err
		}
		for _, p := range ambiguousEmptyDeletes {
			if item, ok := items["HEAD:"+p]; ok && item.Missing {
				hOverlay[p] = treeDelta{present: false}
				if !needMultiBaseLsTree && res.BaseOID != "" {
					if _, inDiff := diffPaths[p]; res.BaseOID == res.HeadOID || !inDiff {
						bOverlay[p] = treeDelta{present: false}
					}
				}
			}
		}
		for _, req := range historyReqs {
			if item, ok := items[req.query]; ok && !item.Missing {
				res.HistoryBlobs[req.key] = item.Data
			}
		}
	}

	res.B = newOverlayTreeView(bBase, bOverlay)
	res.H = newOverlayTreeView(hBase, hOverlay)
	res.W = newOverlayTreeView(idxBase, wOverlay)
	return res, nil
}

// batchHashRegularFiles hashes regular worktree paths in a single read-only git hash-object
// call (no -w), retrying at most once if a file disappeared or became non-regular concurrently.
func batchHashRegularFiles(runner GitRunner, repoRoot string, paths []string) (map[string]string, error) {
	runOnce := func(targets []string) (map[string]string, int, []byte, error) {
		var stdin bytes.Buffer
		for _, p := range targets {
			stdin.WriteString(quoteGitStdinPath(p))
			stdin.WriteByte('\n')
		}
		res, err := runner.Run(repoRoot, stdin.Bytes(), "-c", "core.safecrlf=false", "--no-optional-locks", "hash-object", "--stdin-paths")
		if err != nil {
			return nil, -1, nil, err
		}
		if res.ExitCode != 0 {
			return nil, res.ExitCode, res.Stderr, nil
		}
		trimmed := strings.TrimSuffix(string(res.Stdout), "\n")
		var lines []string
		if trimmed != "" {
			lines = strings.Split(trimmed, "\n")
		}
		if len(lines) != len(targets) {
			return nil, 0, res.Stderr, errcode.New(errcode.ErrInternal, fmt.Sprintf("hash-object returned %d hashes for %d paths", len(lines), len(targets)))
		}
		out := make(map[string]string, len(targets))
		for i, p := range targets {
			out[p] = strings.TrimSpace(lines[i])
		}
		return out, 0, nil, nil
	}

	out, rc, stderr, err := runOnce(paths)
	if err != nil {
		return nil, err
	}
	if rc == 0 {
		return out, nil
	}

	// Single race-tolerant retry: filter out paths that disappeared or ceased to be regular files.
	surviving := make([]string, 0, len(paths))
	for _, p := range paths {
		if info, lstatErr := os.Lstat(filepath.Join(repoRoot, filepath.FromSlash(p))); lstatErr == nil && info.Mode().IsRegular() {
			surviving = append(surviving, p)
		}
	}
	if len(surviving) == len(paths) {
		return nil, classifyGitFailure("git hash-object --stdin-paths", rc, stderr)
	}
	if len(surviving) == 0 {
		return map[string]string{}, nil
	}
	out2, rc2, stderr2, err2 := runOnce(surviving)
	if err2 != nil {
		return nil, err2
	}
	if rc2 != 0 {
		return nil, classifyGitFailure("git hash-object --stdin-paths", rc2, stderr2)
	}
	return out2, nil
}

func classifyGitFailure(op string, rc int, stderr []byte) error {
	msg := strings.TrimSpace(string(stderr))
	if strings.Contains(msg, "not a git repository") {
		return errcode.New(errcode.ErrNotGitRepo, fmt.Sprintf("%s: %s", op, msg))
	}
	if msg == "" {
		return errcode.New(errcode.ErrInternal, fmt.Sprintf("%s failed with exit code %d", op, rc))
	}
	return errcode.New(errcode.ErrInternal, fmt.Sprintf("%s failed (rc=%d): %s", op, rc, msg))
}

func dedupeSorted(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, it := range items {
		if _, ok := seen[it]; !ok {
			seen[it] = struct{}{}
			out = append(out, it)
		}
	}
	sort.Strings(out)
	return out
}

// resolveRemoteTrackingRef resolves a plain branch TargetRef to refs/remotes/origin/<target>
// when that remote-tracking ref exists locally (loose or packed, zero extra git calls).
// Missing remote-tracking refs, full refs, HEAD, or rev expressions fall back to target verbatim.
func resolveRemoteTrackingRef(repo RepoInfo, target string) string {
	if repo.CommonDir == "" || !isPlainBranchRefName(target) {
		return target
	}
	fullRef := "refs/remotes/origin/" + target
	loosePath := filepath.Join(repo.CommonDir, filepath.FromSlash(fullRef))
	if info, err := os.Stat(loosePath); err == nil && !info.IsDir() && info.Size() > 0 {
		return fullRef
	}
	if hasPackedRef(filepath.Join(repo.CommonDir, "packed-refs"), fullRef) {
		return fullRef
	}
	return target
}

func isPlainBranchRefName(ref string) bool {
	if ref == "" || ref == "HEAD" || strings.HasPrefix(ref, "refs/") || strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") {
		return false
	}
	if strings.ContainsAny(ref, "\\:~^?*[ \t\r\n") || strings.Contains(ref, "..") || strings.Contains(ref, "@{") {
		return false
	}
	return true
}

func hasPackedRef(packedPath, fullRef string) bool {
	data, err := os.ReadFile(packedPath)
	if err != nil {
		return false
	}
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || line[0] == '#' || line[0] == '^' {
			continue
		}
		if sp := strings.IndexByte(line, ' '); sp > 0 && line[sp+1:] == fullRef {
			return true
		}
	}
	return false
}
