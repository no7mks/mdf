package importv3

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/check"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dist"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/workitem"
)

// Options configures one-shot v3 -> v4 migration via `mdf init --from-v3`.
type Options struct {
	RepoRoot        string
	Plan            bool
	Apply           bool
	Unpinned        bool
	Version         string
	ChecksumsSHA256 string
	Trunk           string
	MergeMode       string
	WithCI          bool
	Force           bool
	CacheRoot       string
	ReleaseBaseURL  string
	SourceRepo      string
	RepoSlug        string
	Client          forge.WorkItemClient
	GitRunner       gitprobe.GitRunner
	HTTPClient      *http.Client
	LookPath        func(string) (string, error)
	ResolveAssets   func(ctx context.Context, verifiedBinPath string) (dist.TargetAssets, error)
	Now             func() time.Time

	txWriteHook func(step string, relPath string) error
}

// ImportedItemRef summarizes one active v3 item planned or reconciled during migration.
type ImportedItemRef struct {
	SourceKind string `json:"source_kind"`
	SourceID   string `json:"source_id"`
	SourcePath string `json:"source_path"`
	RemoteID   string `json:"remote_id,omitempty"`
	URL        string `json:"url,omitempty"`
	Title      string `json:"title"`
	Action     string `json:"action"` // "planned" | "created" | "reused" | "updated" | "local_jot_created" | "local_jot_reused" | "skipped_closed" | "skipped_support" | "skipped_no_forge"
}

// WorkItemSummary reports counts and per-item outcomes of v3 work item convergence.
type WorkItemSummary struct {
	Planned          int               `json:"planned"`
	Created          int               `json:"created"`
	Reused           int               `json:"reused"`
	Updated          int               `json:"updated"`
	LocalJotsCreated int               `json:"local_jots_created,omitempty"`
	LocalJotsReused  int               `json:"local_jots_reused,omitempty"`
	SkippedClosed    int               `json:"skipped_closed,omitempty"`
	SkippedSupport   int               `json:"skipped_support,omitempty"`
	Items            []ImportedItemRef `json:"items,omitempty"`
}

// Result is the structured JSON payload emitted by `mdf init --from-v3`.
type Result struct {
	Mode                     string                 `json:"mode"`
	FromV3                   bool                   `json:"from_v3"`
	Applied                  bool                   `json:"applied"`
	Noop                     bool                   `json:"noop,omitempty"`
	RequiresConfirmation     bool                   `json:"requires_confirmation,omitempty"`
	Unpinned                 bool                   `json:"unpinned,omitempty"`
	Track                    dist.Track             `json:"track,omitempty"`
	Version                  string                 `json:"version,omitempty"`
	ChecksumsSHA256          string                 `json:"checksums_sha256,omitempty"`
	CandidateChecksumsSHA256 string                 `json:"candidate_checksums_sha256,omitempty"`
	SlotDir                  string                 `json:"slot_dir,omitempty"`
	WithCI                   bool                   `json:"with_ci,omitempty"`
	WorkflowModel            string                 `json:"workflow_model,omitempty"`
	Trunk                    string                 `json:"trunk,omitempty"`
	MergeMode                string                 `json:"merge_mode,omitempty"`
	PreservedTags            []string               `json:"preserved_tags,omitempty"`
	SupportBranches          []string               `json:"support_branches,omitempty"`
	PlannedFiles             []string               `json:"planned_files,omitempty"`
	WrittenFiles             []string               `json:"written_files,omitempty"`
	RemovedFiles             []string               `json:"removed_files,omitempty"`
	WorkItems                WorkItemSummary        `json:"work_items"`
	DevelopInFlight          []SourceRef            `json:"develop_in_flight,omitempty"`
	TrunkLanded              []SourceRef            `json:"trunk_landed,omitempty"`
	ArchivedRetained         []SourceRef            `json:"archived_retained,omitempty"`
	PlanningOnly             []SourceRef            `json:"planning_only,omitempty"`
	RemovedBugTests          []RemovedBugTest       `json:"removed_bug_tests,omitempty"`
	PrecisionWidened         []PrecisionWidenedItem `json:"precision_widened,omitempty"`
	UnmappedItems            []string               `json:"unmapped_items,omitempty"`
	CheckFullReady           bool                   `json:"check_full_ready"`
	CheckFindings            []check.Finding        `json:"check_findings,omitempty"`
	Warnings                 []string               `json:"warnings,omitempty"`
}

// Run executes the 5-step one-shot v3 -> v4 migration flow:
// Step 1: read-only probe & preview (default / --plan: zero writes to repo, cache, or remote);
// Step 2: zero-write preflight gates (config/pin conflict, binary digest verify, in-memory check --full);
// Step 3: remote two-phase (repo_id, source_id) convergence (closed/support protected, title-prefix neutral);
// Step 4: pin-preserving noop short-circuit & single outer snapshot transaction + dist.Init(PostCommitCheck: nil);
// Step 5: post-write real-disk check.Run(ModeFull) with unified full rollback on any failure.
func Run(ctx context.Context, opts Options) (Result, error) {
	if err := validateOptions(opts); err != nil {
		return Result{}, err
	}

	repo, err := gitprobe.DiscoverRepo(opts.RepoRoot)
	if err != nil {
		return Result{}, err
	}
	gitRunner := opts.GitRunner
	if gitRunner == nil {
		gitRunner = gitprobe.ExecGitRunner{}
	}

	// Step 1: Read-only analysis of v3 repository state.
	an, err := analyzeV3Repo(repo, opts, gitRunner)
	if err != nil {
		return Result{}, err
	}

	res := Result{
		Mode:             "plan",
		FromV3:           true,
		Unpinned:         opts.Unpinned,
		WithCI:           opts.WithCI,
		WorkflowModel:    an.WorkflowModel,
		Trunk:            an.TargetCfg.Trunk,
		MergeMode:        an.TargetCfg.MergeMode,
		PreservedTags:    an.PreservedTags,
		SupportBranches:  an.SupportBranches,
		DevelopInFlight:  an.DevelopInFlight,
		TrunkLanded:      an.TrunkLanded,
		ArchivedRetained: an.ArchivedRetained,
		PlanningOnly:     an.PlanningOnly,
		RemovedBugTests:  an.RemovedBugTests,
		PrecisionWidened: an.PrecisionWidened,
		UnmappedItems:    an.UnmappedItems,
		Warnings:         append([]string(nil), an.Warnings...),
	}

	existingGI, err := readOptionalFile(filepath.Join(repo.Root, ".gitignore"))
	if err != nil {
		return Result{}, err
	}
	giBytes := dist.EnsureManagedGitignore(existingGI)

	// Step 1收口: Default / --plan read-only preview (100% zero writes).
	if !opts.Apply {
		res.RequiresConfirmation = true
		if strings.TrimSpace(opts.Version) != "" {
			distPlan, dErr := dist.Init(ctx, dist.InitOptions{
				RepoRoot:        repo.Root,
				Plan:            true,
				Version:         opts.Version,
				ChecksumsSHA256: opts.ChecksumsSHA256,
				WithCI:          opts.WithCI,
				ReleaseBaseURL:  opts.ReleaseBaseURL,
				HTTPClient:      opts.HTTPClient,
			})
			if dErr != nil {
				return Result{}, dErr
			}
			res.Track = distPlan.Track
			res.Version = distPlan.Version
			res.CandidateChecksumsSHA256 = distPlan.CandidateChecksumsSHA256
			res.PlannedFiles = append(res.PlannedFiles, distPlan.PlannedFiles...)
		} else {
			res.PlannedFiles = append(res.PlannedFiles, ".mdf/config.yaml", ".gitignore")
		}
		for p := range an.UpdatedDocs {
			res.PlannedFiles = append(res.PlannedFiles, p)
		}
		for p := range an.Fragments {
			res.PlannedFiles = append(res.PlannedFiles, p)
		}
		res.PlannedFiles = dedupeSortedStrings(res.PlannedFiles)
		if an.RemoveMdfEntryPy {
			res.RemovedFiles = []string{".agents/skills/mdf/mdf_entry.py"}
		}

		// Plan-mode work item preview (zero remote calls).
		res.WorkItems.Planned = len(an.ActiveItems)
		for _, item := range an.ActiveItems {
			wt, _ := workitem.FormatTitle(item.PrefixKind, item.RFCVersion, item.Title)
			res.WorkItems.Items = append(res.WorkItems.Items, ImportedItemRef{
				SourceKind: item.SourceKind,
				SourceID:   item.SourceID,
				SourcePath: item.SourcePath,
				Title:      wt,
				Action:     "planned",
			})
		}

		// In-memory check --full preview (zero disk/cache writes).
		overlayFiles := collectBusinessOverlayFiles(an, an.V3CfgBytes, giBytes)
		rep, checkErr := runInMemoryCheckFull(repo.Root, an.Probe.W, an.TargetCfg, overlayFiles, an.RemoveMdfEntryPy)
		if checkErr == nil && len(rep.Findings) == 0 {
			res.CheckFullReady = true
		} else {
			res.CheckFullReady = false
			res.CheckFindings = rep.Findings
			if checkErr != nil && len(rep.Findings) == 0 {
				res.Warnings = append(res.Warnings, fmt.Sprintf("in-memory check --full preview failed: %v", checkErr))
			}
		}
		return res, nil
	}

	// Step 2: Zero-write preflight gates (--apply only, strictly before any remote or disk write).
	res.Mode = "apply"

	existingCfg, err := config.LoadRepoConfig(repo.Root)
	if err != nil {
		return Result{}, err
	}
	thin, err := config.InspectThinEntry(repo.Root)
	if err != nil {
		return Result{}, err
	}
	hasExistingPinOrThin := existingCfg.MDFVersion != "" || existingCfg.MDFChecksumsSHA256 != "" || thin.Present()

	var (
		pin            dist.Pin
		ensureRes      dist.EnsureResult
		verifiedAssets dist.TargetAssets
		bootSh         []byte
		bootPs1        []byte
		targetCfgBytes = an.V3CfgBytes
		targetCfg      = an.TargetCfg
	)

	if opts.Unpinned {
		if hasExistingPinOrThin {
			return Result{}, errcode.New(dist.ErrAlreadyInitialized, "repository already has pin or thin entry; --unpinned refuses to overwrite existing pin")
		}
	} else {
		pin, err = dist.ParsePin(opts.Version, opts.ChecksumsSHA256)
		if err != nil {
			return Result{}, err
		}
		pin.RawVersion = pin.Version
		if hasExistingPinOrThin && !opts.Force {
			if symErr := config.ValidateSymmetricPin(existingCfg, thin); symErr != nil {
				return Result{}, symErr
			}
			existingPin, pErr := dist.ParsePin(existingCfg.MDFVersion, existingCfg.MDFChecksumsSHA256)
			if pErr != nil || existingPin.Version != pin.Version || existingPin.ChecksumsSHA256 != pin.ChecksumsSHA256 {
				return Result{}, errcode.New(dist.ErrAlreadyInitialized, fmt.Sprintf("repository is already pinned to %s; pass --force to override", existingCfg.MDFVersion))
			}
		}
	}

	// Protect existing (including uncommitted hand-edited) .mdf/config.yaml against silent overwrite.
	if existingCfg.Present && !opts.Force {
		rawExistingCfg, rErr := readOptionalFile(filepath.Join(repo.Root, ".mdf", "config.yaml"))
		if rErr != nil {
			return Result{}, rErr
		}
		stripped := stripConfigPinLines(rawExistingCfg)
		if !bytes.Equal(stripped, an.V3CfgBytes) {
			return Result{}, errcode.New(dist.ErrAlreadyInitialized, "existing .mdf/config.yaml differs from v3-derived config (possibly uncommitted manual edits); pass --force to overwrite")
		}
	}

	// Pinned binary pre-verification & asset extraction (before any remote calls).
	resolveAssets := opts.ResolveAssets
	if resolveAssets == nil {
		resolveAssets = dist.ExportAssetsFromBinary
	}
	if !opts.Unpinned {
		var captured *dist.TargetAssets
		ensureOpts := dist.EnsureOptions{
			CacheRoot:  opts.CacheRoot,
			HTTPClient: opts.HTTPClient,
			LookPath:   opts.LookPath,
			SelfCheck:  true,
		}
		if pin.Track == dist.TrackRelease {
			baseURL := strings.TrimRight(strings.TrimSpace(opts.ReleaseBaseURL), "/")
			if baseURL == "" {
				baseURL = dist.DefaultReleaseURLPrefix + "/" + pin.Version
			}
			ensureOpts.ReleaseBaseURL = baseURL
			ensureOpts.ResolveTargetDocs = func(ctx context.Context, verifiedBinPath string, _ dist.Target) (dist.SkillDocs, error) {
				a, aErr := resolveAssets(ctx, verifiedBinPath)
				if aErr != nil {
					return dist.SkillDocs{}, aErr
				}
				captured = &a
				return dist.SkillDocs{SkillMD: a.SkillMD, OpenAIYAML: a.OpenAIYAML}, nil
			}
		} else {
			srcRepo := strings.TrimSpace(opts.SourceRepo)
			if srcRepo == "" {
				srcRepo = dist.DefaultSourceRepoURL
			}
			ensureOpts.SourceRepo = srcRepo
		}

		ensureRes, err = dist.Ensure(ctx, pin, ensureOpts)
		if err != nil {
			return Result{}, err
		}
		if captured != nil {
			verifiedAssets = *captured
		} else {
			verifiedAssets, err = resolveAssets(ctx, ensureRes.BinaryPath)
			if err != nil {
				return Result{}, err
			}
		}
		bootSh, err = dist.RenderBootSh(verifiedAssets.BootShTemplate, pin)
		if err != nil {
			return Result{}, err
		}
		bootPs1, err = dist.RenderBootPs1(verifiedAssets.BootPs1Template, pin)
		if err != nil {
			return Result{}, err
		}
		targetCfgBytes, err = dist.UpdateRepoConfigPin(an.V3CfgBytes, pin, an.TargetCfg.Trunk, an.TargetCfg.MergeMode)
		if err != nil {
			return Result{}, err
		}
		targetCfg, err = config.ParseRepoConfigBytes(targetCfgBytes)
		if err != nil {
			return Result{}, err
		}
		res.Track = pin.Track
		res.Version = pin.Version
		res.ChecksumsSHA256 = pin.ChecksumsSHA256
		res.SlotDir = ensureRes.SlotDir
	}

	// In-memory overlay check --full preflight gate (catches dead links, unowned sources, and custom .agents/skills/mdf/* before any remote write!).
	overlayFiles := collectBusinessOverlayFiles(an, targetCfgBytes, giBytes)
	if !opts.Unpinned {
		overlayFiles[".agents/skills/mdf/SKILL.md"] = verifiedAssets.SkillMD
		overlayFiles[".agents/skills/mdf/agents/openai.yaml"] = verifiedAssets.OpenAIYAML
		overlayFiles[".agents/skills/mdf/boot.sh"] = bootSh
		overlayFiles[".agents/skills/mdf/boot.ps1"] = bootPs1
		if opts.WithCI {
			overlayFiles[".github/workflows/mdf-ci.yml"] = verifiedAssets.CIHeadlessYML
		}
	}
	if _, checkErr := runInMemoryCheckFull(repo.Root, an.Probe.W, targetCfg, overlayFiles, an.RemoveMdfEntryPy); checkErr != nil {
		return Result{}, checkErr
	}

	// Step 3: Remote (repo_id, source_id) two-phase convergence (or local jots when Client == nil).
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	wiSummary, wiWarns, err := convergeWorkItems(ctx, repo, an, opts.RepoSlug, opts.Client, nowFn)
	if err != nil {
		return Result{}, err
	}
	res.WorkItems = wiSummary
	res.Warnings = append(res.Warnings, wiWarns...)

	// Step 4: Pin-preserving noop short-circuit & single outer snapshot transaction.
	if !an.RemoveMdfEntryPy && allTargetFilesMatchDisk(repo.Root, overlayFiles) {
		res.Noop = true
		res.Applied = false
		res.CheckFullReady = true
		return res, nil
	}

	// Build unified snapshot covering every target file AND mdf_entry.py.
	snapPaths := make([]string, 0, len(overlayFiles)+1)
	for p := range overlayFiles {
		snapPaths = append(snapPaths, p)
	}
	if an.RemoveMdfEntryPy {
		snapPaths = append(snapPaths, ".agents/skills/mdf/mdf_entry.py")
	}
	snapPaths = dedupeSortedStrings(snapPaths)

	rollback, err := snapshotRepoPaths(repo.Root, snapPaths)
	if err != nil {
		return Result{}, err
	}

	// Determine which target files actually change on disk for accurate WrittenFiles reporting.
	changedBeforeWrite := make(map[string]bool, len(overlayFiles))
	for p, want := range overlayFiles {
		if !fileMatchesDiskBytes(filepath.Join(repo.Root, filepath.FromSlash(p)), want) {
			changedBeforeWrite[p] = true
		}
	}

	if an.RemoveMdfEntryPy {
		if err := callWriteHook(opts.txWriteHook, "remove", ".agents/skills/mdf/mdf_entry.py"); err != nil {
			rollback()
			return Result{}, err
		}
		if err := os.Remove(filepath.Join(repo.Root, ".agents", "skills", "mdf", "mdf_entry.py")); err != nil && !errors.Is(err, os.ErrNotExist) {
			rollback()
			return Result{}, errcode.Wrap(errcode.ErrInternal, "remove .agents/skills/mdf/mdf_entry.py", err)
		}
		res.RemovedFiles = []string{".agents/skills/mdf/mdf_entry.py"}
	}

	// Write business files (fact docs, AGENTS.md, changelog fragments).
	bizPaths := make([]string, 0, len(an.UpdatedDocs)+len(an.Fragments))
	for p := range an.UpdatedDocs {
		bizPaths = append(bizPaths, p)
	}
	for p := range an.Fragments {
		bizPaths = append(bizPaths, p)
	}
	sort.Strings(bizPaths)
	for _, p := range bizPaths {
		data := an.UpdatedDocs[p]
		if data == nil {
			data = an.Fragments[p]
		}
		if !changedBeforeWrite[p] {
			continue
		}
		if err := callWriteHook(opts.txWriteHook, "write", p); err != nil {
			rollback()
			return Result{}, err
		}
		if err := writeRepoFileAtomic(repo.Root, p, data, 0o644); err != nil {
			rollback()
			return Result{}, err
		}
	}

	if opts.Unpinned {
		for _, pair := range []struct {
			rel  string
			data []byte
		}{
			{".mdf/config.yaml", an.V3CfgBytes},
			{".gitignore", giBytes},
		} {
			if !changedBeforeWrite[pair.rel] {
				continue
			}
			if err := callWriteHook(opts.txWriteHook, "write", pair.rel); err != nil {
				rollback()
				return Result{}, err
			}
			if err := writeRepoFileAtomic(repo.Root, pair.rel, pair.data, 0o644); err != nil {
				rollback()
				return Result{}, err
			}
		}
	} else {
		// Pinned mode: write unpinned v3CfgBytes before dist.Init when no existing pin/thin entry
		// so dist.Init's ValidateSymmetricPin precheck does not self-block; when existing pin is present,
		// write targetCfgBytes (which preserves the valid pin header) and let dist.Init converge thin entry.
		preInitCfg := an.V3CfgBytes
		if hasExistingPinOrThin {
			preInitCfg = targetCfgBytes
		}
		if !fileMatchesDiskBytes(filepath.Join(repo.Root, ".mdf", "config.yaml"), preInitCfg) {
			if err := callWriteHook(opts.txWriteHook, "write", ".mdf/config.yaml"); err != nil {
				rollback()
				return Result{}, err
			}
			if err := writeRepoFileAtomic(repo.Root, ".mdf/config.yaml", preInitCfg, 0o644); err != nil {
				rollback()
				return Result{}, err
			}
		}

		cachedAssets := verifiedAssets
		if _, dErr := dist.Init(ctx, dist.InitOptions{
			RepoRoot:        repo.Root,
			Version:         opts.Version,
			ChecksumsSHA256: opts.ChecksumsSHA256,
			Trunk:           targetCfg.Trunk,
			MergeMode:       targetCfg.MergeMode,
			WithCI:          opts.WithCI,
			Force:           opts.Force,
			CacheRoot:       opts.CacheRoot,
			ReleaseBaseURL:  opts.ReleaseBaseURL,
			SourceRepo:      opts.SourceRepo,
			HTTPClient:      opts.HTTPClient,
			LookPath:        opts.LookPath,
			ResolveAssets: func(context.Context, string) (dist.TargetAssets, error) {
				return cachedAssets, nil
			},
			PostCommitCheck: nil,
		}); dErr != nil {
			rollback()
			return Result{}, dErr
		}
		if err := callWriteHook(opts.txWriteHook, "post-dist-init", ".mdf/config.yaml"); err != nil {
			rollback()
			return Result{}, err
		}
	}

	// Step 5: Real-disk post-write check --full verification; any failure triggers full outer rollback.
	if err := verifyPostWriteOnDisk(repo, targetCfg.Trunk, gitRunner); err != nil {
		rollback()
		return Result{}, err
	}

	var written []string
	for p, changed := range changedBeforeWrite {
		if changed {
			written = append(written, p)
		}
	}
	sort.Strings(written)
	res.WrittenFiles = written
	res.Applied = len(written) > 0 || len(res.RemovedFiles) > 0
	res.CheckFullReady = true
	return res, nil
}

func validateOptions(opts Options) error {
	if opts.Plan && opts.Apply {
		return errcode.New(errcode.ErrInvalidUsage, "--plan and --apply are mutually exclusive")
	}
	if opts.Unpinned {
		if opts.WithCI {
			return errcode.New(errcode.ErrInvalidUsage, "--unpinned cannot be combined with --with-ci")
		}
		if strings.TrimSpace(opts.Version) != "" || strings.TrimSpace(opts.ChecksumsSHA256) != "" {
			return errcode.New(errcode.ErrInvalidUsage, "--unpinned cannot be combined with --version or --checksums-sha256")
		}
	}
	if opts.Apply && !opts.Unpinned {
		if strings.TrimSpace(opts.Version) == "" {
			return errcode.New(errcode.ErrInvalidUsage, "--from-v3 --apply requires either --unpinned or --version <ver> --checksums-sha256 <sum>")
		}
		if strings.TrimSpace(opts.ChecksumsSHA256) == "" {
			return errcode.New(errcode.ErrInvalidUsage, "--from-v3 --apply with --version requires explicit --checksums-sha256")
		}
	}
	if !opts.Apply && strings.TrimSpace(opts.ChecksumsSHA256) != "" && strings.TrimSpace(opts.Version) == "" {
		return errcode.New(errcode.ErrInvalidUsage, "--checksums-sha256 requires --version")
	}
	return nil
}

func collectBusinessOverlayFiles(an *v3Analysis, cfgBytes, giBytes []byte) map[string][]byte {
	out := make(map[string][]byte, len(an.UpdatedDocs)+len(an.Fragments)+2)
	out[".mdf/config.yaml"] = cfgBytes
	out[".gitignore"] = giBytes
	for p, b := range an.UpdatedDocs {
		out[p] = b
	}
	for p, b := range an.Fragments {
		out[p] = b
	}
	return out
}

func runInMemoryCheckFull(
	repoRoot string,
	baseTree gitprobe.TreeView,
	cfg config.RepoConfig,
	overlayFiles map[string][]byte,
	removeEntryPy bool,
) (check.Report, error) {
	entries := baseTree.Entries()
	if removeEntryPy {
		delete(entries, ".agents/skills/mdf/mdf_entry.py")
	}
	for p := range overlayFiles {
		mode := "100644"
		if p == ".agents/skills/mdf/boot.sh" {
			mode = "100755"
		}
		entries[p] = gitprobe.TreeEntry{Mode: mode, OID: "overlay-" + p}
	}
	overlayTree := gitprobe.NewTreeView(entries)
	diskReader := factindex.FSBlobReader(repoRoot, baseTree)
	reader := func(p string) ([]byte, error) {
		if b, ok := overlayFiles[p]; ok {
			return b, nil
		}
		return diskReader(p)
	}
	return check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     cfg,
		TargetTree: overlayTree,
		ReadBlob:   reader,
	})
}

func verifyPostWriteOnDisk(repo gitprobe.RepoInfo, trunk string, gitRunner gitprobe.GitRunner) error {
	eff, err := config.LoadEffective(repo.Root, config.Overrides{})
	if err != nil {
		return err
	}
	probe, err := gitprobe.Probe(repo, gitprobe.Options{
		TargetRef: trunk,
		Runner:    gitRunner,
	})
	if err != nil {
		return err
	}
	_, err = check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     eff.Repo,
		TargetTree: probe.W,
		ReadBlob:   factindex.FSBlobReader(repo.Root, probe.W),
	})
	return err
}

// --- Step 3: Two-phase (repo_id, source_id) work item convergence ---

var provenanceRe = regexp.MustCompile(`<!-- mdf-v3-import: repo_id=([^\s]+) source_kind=([^\s]+) source_id=([^\s]+) source_path=([^\s]+) -->`)

func formatProvenance(repoID, kind, id, srcPath string) string {
	return fmt.Sprintf("<!-- mdf-v3-import: repo_id=%s source_kind=%s source_id=%s source_path=%s -->", repoID, kind, id, srcPath)
}

func parseProvenance(body string) (repoID, kind, id, srcPath string, ok bool) {
	m := provenanceRe.FindStringSubmatch(body)
	if len(m) != 5 {
		return "", "", "", "", false
	}
	return m[1], m[2], m[3], m[4], true
}

func renderItemBody(
	item activeSourceItem,
	repoID string,
	an *v3Analysis,
	client forge.WorkItemClient,
	resolvedIDs map[string]string,
) string {
	var b strings.Builder
	if item.RawBody != "" {
		b.WriteString(item.RawBody)
		b.WriteString("\n")
	}
	if item.InFlight {
		b.WriteString("\n> **MDF v3 Migration Note**: Implemented/fixed on `develop` but not yet landed on `")
		b.WriteString(an.TargetCfg.Trunk)
		b.WriteString("` (in-flight).\n")
	}
	if len(item.DependsOn) > 0 {
		b.WriteString("\n## Dependencies\n\n")
		for _, dep := range item.DependsOn {
			switch {
			case an.TrunkLandedIDs[dep]:
				fmt.Fprintf(&b, "- `%s`: satisfied (landed on `%s`)\n", dep, an.TargetCfg.Trunk)
			case resolvedIDs != nil && resolvedIDs[dep] != "":
				ref := resolvedIDs[dep]
				if client != nil {
					ref = client.FormatWorkItemRef(ref)
				}
				if an.InFlightIDs[dep] {
					fmt.Fprintf(&b, "- Blocked by %s (`%s`, in-flight on `develop`, not yet landed on `%s`)\n", ref, dep, an.TargetCfg.Trunk)
				} else {
					fmt.Fprintf(&b, "- Blocked by %s (`%s`)\n", ref, dep)
				}
			default:
				fmt.Fprintf(&b, "- Blocked by `%s` (unresolved v3 dependency)\n", dep)
			}
		}
	}
	if len(item.RegSpecs) > 0 {
		b.WriteString("\n## Regression Tests\n\n")
		for _, spec := range item.RegSpecs {
			b.WriteString("Regression: ")
			b.WriteString(spec)
			b.WriteByte('\n')
		}
	}
	if len(item.Removed) > 0 {
		b.WriteString("\n## Temporarily Removed Tests (Restore Before Closing)\n\n")
		for _, r := range item.Removed {
			fmt.Fprintf(&b, "- `%s:%s` (file: `%s`, original suites: %s)\n", r.Module, r.TestID, r.File, strings.Join(r.Suites, ", "))
		}
	}
	b.WriteByte('\n')
	b.WriteString(formatProvenance(repoID, item.SourceKind, item.SourceID, item.SourcePath))
	return strings.TrimSpace(b.String())
}

func convergeWorkItems(
	ctx context.Context,
	repo gitprobe.RepoInfo,
	an *v3Analysis,
	repoSlug string,
	client forge.WorkItemClient,
	nowFn func() time.Time,
) (WorkItemSummary, []string, error) {
	summary := WorkItemSummary{Planned: len(an.ActiveItems)}
	var warnings []string
	repoID := workitem.RepoID(repoSlug, repo.CommonDir)

	if len(an.ActiveItems) == 0 {
		return summary, nil, nil
	}

	// Pure local repository without Forge client: deduplicate & append Jots into <UserConfigDir>/jots/<repo-id>.md.
	if client == nil {
		_, existingJots, err := workitem.ListLocalJots(repoID)
		if err != nil {
			return summary, nil, err
		}
		seenLocal := make(map[string]bool)
		for _, ej := range existingJots {
			if pRepo, _, pID, _, ok := parseProvenance(ej.Body); ok && pRepo == repoID {
				seenLocal[pID] = true
			}
		}
		skippedNonJot := 0
		for _, item := range an.ActiveItems {
			wt, _ := workitem.FormatTitle(item.PrefixKind, item.RFCVersion, item.Title)
			if item.SourceKind != "jot" {
				skippedNonJot++
				summary.Items = append(summary.Items, ImportedItemRef{
					SourceKind: item.SourceKind,
					SourceID:   item.SourceID,
					SourcePath: item.SourcePath,
					Title:      wt,
					Action:     "skipped_no_forge",
				})
				continue
			}
			if seenLocal[item.SourceID] {
				summary.LocalJotsReused++
				summary.Items = append(summary.Items, ImportedItemRef{
					SourceKind: item.SourceKind,
					SourceID:   item.SourceID,
					SourcePath: item.SourcePath,
					Title:      wt,
					Action:     "local_jot_reused",
				})
				continue
			}
			body := renderItemBody(item, repoID, an, nil, nil)
			if _, _, err := workitem.AppendLocalJot(repoID, item.Title, body, nowFn()); err != nil {
				return summary, nil, err
			}
			seenLocal[item.SourceID] = true
			summary.LocalJotsCreated++
			summary.Items = append(summary.Items, ImportedItemRef{
				SourceKind: item.SourceKind,
				SourceID:   item.SourceID,
				SourcePath: item.SourcePath,
				Title:      wt,
				Action:     "local_jot_created",
			})
		}
		if skippedNonJot > 0 {
			warnings = append(warnings, fmt.Sprintf("no Forge client configured (pass --repo <owner/repo> to import %d active PRP/Bug work items)", skippedNonJot))
		}
		return summary, warnings, nil
	}

	// Remote Forge mode: list all existing items and validate completeness.
	listRes, err := client.ListWorkItems(ctx, forge.ListWorkItemsOptions{State: "all"})
	if err != nil {
		return summary, nil, err
	}
	if listRes.SyncState != forge.SyncSynced {
		return summary, nil, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("remote ListWorkItems incomplete (sync_state=%s); refusing to import", listRes.SyncState))
	}
	warnings = append(warnings, listRes.Warnings...)

	type remoteMatch struct {
		item       forge.WorkItem
		sourceKind string
	}
	remoteBySource := make(map[string]remoteMatch)
	for _, it := range listRes.Items {
		pRepo, pKind, pID, _, ok := parseProvenance(it.Body)
		if !ok || pRepo != repoID {
			continue
		}
		if strings.TrimSpace(it.ID) == "" {
			return summary, nil, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("remote work item matched (%s, %s) has empty ID; refusing to proceed", repoID, pID))
		}
		if _, dup := remoteBySource[pID]; dup {
			return summary, nil, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("duplicate remote work items found for (repo_id=%s, source_id=%s); resolve duplicates before retrying", repoID, pID))
		}
		remoteBySource[pID] = remoteMatch{item: it, sourceKind: pKind}
	}

	// Validate source_kind consistency before creating anything.
	for _, item := range an.ActiveItems {
		if rm, ok := remoteBySource[item.SourceID]; ok && rm.sourceKind != item.SourceKind {
			return summary, nil, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("remote work item %s for source_id=%s has conflicting source_kind=%q (expected %q)", rm.item.ID, item.SourceID, rm.sourceKind, item.SourceKind))
		}
	}

	type passRecord struct {
		src            activeSourceItem
		wantTitle      string
		remote         forge.WorkItem
		createdThisRun bool
		action         string
	}
	records := make([]passRecord, len(an.ActiveItems))
	resolvedIDs := make(map[string]string, len(an.ActiveItems))

	// Pre-populate resolvedIDs from all existing remote matches (including closed items) so Pass 1 bodies can link them immediately.
	for srcID, rm := range remoteBySource {
		resolvedIDs[srcID] = rm.item.ID
	}

	// Pass 1: Create missing work items or reuse existing ones.
	for i, item := range an.ActiveItems {
		wantTitle, err := workitem.FormatTitle(item.PrefixKind, item.RFCVersion, item.Title)
		if err != nil {
			return summary, nil, err
		}
		if rm, ok := remoteBySource[item.SourceID]; ok {
			records[i] = passRecord{
				src:            item,
				wantTitle:      wantTitle,
				remote:         rm.item,
				createdThisRun: false,
				action:         "reused",
			}
			resolvedIDs[item.SourceID] = rm.item.ID
			summary.Reused++
			continue
		}
		initBody := renderItemBody(item, repoID, an, client, resolvedIDs)
		created, err := client.CreateWorkItem(ctx, forge.CreateWorkItemInput{
			Title:  wantTitle,
			Body:   initBody,
			Kind:   item.ForgeKind,
			Status: item.WantStatus,
		})
		if err != nil {
			return summary, nil, err
		}
		if strings.TrimSpace(created.ID) == "" {
			return summary, nil, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("CreateWorkItem returned empty ID for source_id=%s", item.SourceID))
		}
		if created.Body == "" {
			created.Body = initBody
		}
		records[i] = passRecord{
			src:            item,
			wantTitle:      wantTitle,
			remote:         created,
			createdThisRun: true,
			action:         "created",
		}
		resolvedIDs[item.SourceID] = created.ID
		summary.Created++
	}

	// Pass 2: Cross-item body backfill, closed & support/* protection, title-prefix stability.
	isSupportBranch := strings.HasPrefix(an.Probe.Branch, "support/")
	for i := range records {
		rec := &records[i]
		finalBody := renderItemBody(rec.src, repoID, an, client, resolvedIDs)

		if !rec.createdThisRun && strings.EqualFold(rec.remote.State, "closed") {
			rec.action = "skipped_closed"
			summary.SkippedClosed++
			continue
		}
		if !rec.createdThisRun && isSupportBranch {
			rec.action = "skipped_support"
			summary.SkippedSupport++
			continue
		}

		if rec.createdThisRun {
			if finalBody != rec.remote.Body {
				b := finalBody
				updated, err := client.UpdateWorkItem(ctx, rec.remote.ID, forge.UpdateWorkItemInput{Body: &b})
				if err != nil {
					return summary, nil, err
				}
				rec.remote = updated
				summary.Updated++
			}
			continue
		}

		// Reused open non-support work item: compute minimal update with title-prefix neutrality.
		var upd forge.UpdateWorkItemInput
		if !isTitleConverged(rec.remote.ID, rec.remote.Title, rec.wantTitle) {
			t := rec.wantTitle
			upd.Title = &t
		}
		if rec.remote.Body != finalBody {
			b := finalBody
			upd.Body = &b
		}
		if !rec.remote.Degraded && rec.remote.Status != "" && rec.remote.Status != rec.src.WantStatus {
			st := rec.src.WantStatus
			upd.Status = &st
		}
		if upd.Title != nil || upd.Body != nil || upd.Status != nil {
			updated, err := client.UpdateWorkItem(ctx, rec.remote.ID, upd)
			if err != nil {
				return summary, nil, err
			}
			rec.remote = updated
			rec.action = "updated"
			summary.Updated++
		}
	}

	for _, rec := range records {
		summary.Items = append(summary.Items, ImportedItemRef{
			SourceKind: rec.src.SourceKind,
			SourceID:   rec.src.SourceID,
			SourcePath: rec.src.SourcePath,
			RemoteID:   rec.remote.ID,
			URL:        rec.remote.URL,
			Title:      rec.remote.Title,
			Action:     rec.action,
		})
	}
	return summary, warnings, nil
}

// isTitleConverged checks whether remoteTitle already matches wantTitle directly or with
// a Step 6A provider-managed "<remoteID>: " body prefix (e.g. "[FINAL] PRP-01A2: <title>").
func isTitleConverged(remoteID, remoteTitle, wantTitle string) bool {
	if remoteTitle == wantTitle {
		return true
	}
	if strings.TrimSpace(remoteID) == "" {
		return false
	}
	rp := workitem.ParseTitle(remoteTitle)
	wp := workitem.ParseTitle(wantTitle)
	if !rp.Valid || !wp.Valid {
		return false
	}
	return rp.PrefixKind == wp.PrefixKind &&
		rp.RFCVersion == wp.RFCVersion &&
		rp.BodyTitle == remoteID+": "+wp.BodyTitle
}

// --- Step 4: Outer snapshot transaction & atomic file helpers ---

type fileSnap struct {
	fullPath   string
	existed    bool
	isSymlink  bool
	linkTarget string
	perm       os.FileMode
	data       []byte
}

func snapshotRepoPaths(repoRoot string, relPaths []string) (func(), error) {
	snaps := make([]fileSnap, 0, len(relPaths))
	var createdDirs []string
	seenDir := make(map[string]struct{})
	cleanRoot := filepath.Clean(repoRoot)

	for _, rel := range relPaths {
		full := filepath.Join(repoRoot, filepath.FromSlash(rel))
		snap := fileSnap{fullPath: full}
		fi, err := os.Lstat(full)
		if err == nil {
			if fi.IsDir() {
				return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("cannot overwrite directory at %s", rel))
			}
			snap.existed = true
			snap.perm = fi.Mode().Perm()
			if fi.Mode()&os.ModeSymlink != 0 {
				snap.isSymlink = true
				target, rErr := os.Readlink(full)
				if rErr != nil {
					return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("readlink %s", rel), rErr)
				}
				snap.linkTarget = target
			} else {
				data, rErr := os.ReadFile(full)
				if rErr != nil {
					return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("snapshot %s", rel), rErr)
				}
				snap.data = data
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("stat %s", rel), err)
		}
		snaps = append(snaps, snap)

		cur := filepath.Clean(filepath.Dir(full))
		for cur != cleanRoot && cur != "." && cur != "/" {
			if _, statErr := os.Lstat(cur); statErr == nil {
				break
			}
			if _, seen := seenDir[cur]; !seen {
				seenDir[cur] = struct{}{}
				createdDirs = append(createdDirs, cur)
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	sort.Slice(createdDirs, func(i, j int) bool { return len(createdDirs[i]) > len(createdDirs[j]) })

	rollback := func() {
		for _, snap := range snaps {
			if !snap.existed {
				_ = os.Remove(snap.fullPath)
				continue
			}
			if snap.isSymlink {
				_ = os.Remove(snap.fullPath)
				_ = os.Symlink(snap.linkTarget, snap.fullPath)
				continue
			}
			_ = os.MkdirAll(filepath.Dir(snap.fullPath), 0o755)
			_ = os.WriteFile(snap.fullPath, snap.data, snap.perm)
		}
		for _, dir := range createdDirs {
			_ = os.Remove(dir)
		}
	}
	return rollback, nil
}

func writeRepoFileAtomic(repoRoot, rel string, data []byte, perm os.FileMode) error {
	full := filepath.Join(repoRoot, filepath.FromSlash(rel))
	dir := filepath.Dir(full)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("mkdir for %s", rel), err)
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "generate temp suffix", err)
	}
	tmpPath := filepath.Join(dir, fmt.Sprintf(".%s.tmp.%d.%s", filepath.Base(full), os.Getpid(), hex.EncodeToString(rnd[:])))
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("create temp for %s", rel), err)
	}
	if _, wErr := f.Write(data); wErr != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("write temp for %s", rel), wErr)
	}
	if sErr := f.Sync(); sErr != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("sync temp for %s", rel), sErr)
	}
	if cErr := f.Close(); cErr != nil {
		_ = os.Remove(tmpPath)
		return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("close temp for %s", rel), cErr)
	}
	if rErr := os.Rename(tmpPath, full); rErr != nil {
		_ = os.Remove(tmpPath)
		return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("rename temp for %s", rel), rErr)
	}
	return nil
}

func readOptionalFile(fullPath string) ([]byte, error) {
	data, err := os.ReadFile(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("read %s", fullPath), err)
	}
	return data, nil
}

func fileMatchesDiskBytes(fullPath string, want []byte) bool {
	fi, err := os.Lstat(fullPath)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	got, err := os.ReadFile(fullPath)
	if err != nil {
		return false
	}
	return bytes.Equal(got, want)
}

func allTargetFilesMatchDisk(repoRoot string, files map[string][]byte) bool {
	for rel, want := range files {
		if !fileMatchesDiskBytes(filepath.Join(repoRoot, filepath.FromSlash(rel)), want) {
			return false
		}
	}
	return true
}

func callWriteHook(hook func(step, relPath string) error, step, rel string) error {
	if hook == nil {
		return nil
	}
	err := hook(step, rel)
	if err == nil {
		return nil
	}
	if _, ok := errcode.CodeOf(err); ok {
		return err
	}
	return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("injected %s failure at %s", step, rel), err)
}
