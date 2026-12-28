package importv3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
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
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/store"
	"github.com/no7mks/mdf/internal/workitem"
)

// Options configures one-shot v3 -> v4 migration via `mdf init --from-v3`.
type Options struct {
	RepoRoot        string
	Plan            bool
	Apply           bool
	Unpinned        bool
	Track           dist.Track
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
	SourceKind          string           `json:"source_kind"`
	SourceID            string           `json:"source_id"`
	SourcePath          string           `json:"source_path"`
	RemoteID            string           `json:"remote_id,omitempty"`
	URL                 string           `json:"url,omitempty"`
	Title               string           `json:"title"`
	Action              string           `json:"action"` // "planned" | "created" | "reused" | "updated" | "local_jot_created" | "local_jot_reused" | "skipped_closed" | "skipped_support" | "skipped_no_forge"
	Dependencies        []DependencyPlan `json:"dependencies,omitempty"`
	DriftedFields       []string         `json:"drifted_fields,omitempty"`
	PendingDependencies []DependencyPlan `json:"pending_dependencies,omitempty"`
	UnverifiedDeps      []string         `json:"unverified_deps,omitempty"`
}

// WorkItemSummary reports counts and per-item outcomes of v3 work item convergence.
type WorkItemSummary struct {
	Planned             int               `json:"planned"`
	Created             int               `json:"created"`
	Reused              int               `json:"reused"`
	Updated             int               `json:"updated"`
	DependenciesAdded   int               `json:"dependencies_added,omitempty"`
	DependenciesWritten int               `json:"dependencies_written,omitempty"`
	LocalJotsCreated    int               `json:"local_jots_created,omitempty"`
	LocalJotsReused     int               `json:"local_jots_reused,omitempty"`
	SkippedClosed       int               `json:"skipped_closed,omitempty"`
	SkippedSupport      int               `json:"skipped_support,omitempty"`
	Items               []ImportedItemRef `json:"items,omitempty"`
}

// Result is the structured JSON payload emitted by `mdf init --from-v3`.
type Result struct {
	Mode                     string                 `json:"mode"`
	FromV3                   bool                   `json:"from_v3"`
	Applied                  bool                   `json:"applied"`
	Noop                     bool                   `json:"noop,omitempty"`
	LocalRolledBack          bool                   `json:"local_rolled_back,omitempty"`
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
	FollowupArgs             []string               `json:"followup_args,omitempty"`
	FollowupCommand          string                 `json:"followup_command,omitempty"`
	WorkItems                WorkItemSummary        `json:"work_items"`
	DevelopInFlight          []SourceRef            `json:"develop_in_flight,omitempty"`
	TrunkLanded              []SourceRef            `json:"trunk_landed,omitempty"`
	ArchivedRetained         []SourceRef            `json:"archived_retained,omitempty"`
	PlanningOnly             []SourceRef            `json:"planning_only,omitempty"`
	RemovedBugTests          []RemovedBugTest       `json:"removed_bug_tests,omitempty"`
	PrecisionWidened         []PrecisionWidenedItem `json:"precision_widened,omitempty"`
	AdaptationDiffs          []AdaptationDiff       `json:"adaptation_diffs,omitempty"`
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
		AdaptationDiffs:  an.AdaptationDiffs,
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
		switch {
		case opts.Unpinned:
			res.PlannedFiles = append(res.PlannedFiles, ".mdf/config.yaml", ".gitignore")
			followupArgs := buildFromV3FollowupArgs(opts, "", "", "")
			res.FollowupArgs = followupArgs
			res.FollowupCommand = dist.FormatFollowupCommand(followupArgs)
		case opts.Plan || strings.TrimSpace(opts.Version) != "" || opts.Track != "":
			distPlan, dErr := dist.Init(ctx, dist.InitOptions{
				RepoRoot:        repo.Root,
				Plan:            true,
				Track:           opts.Track,
				Version:         opts.Version,
				ChecksumsSHA256: opts.ChecksumsSHA256,
				Trunk:           opts.Trunk,
				MergeMode:       opts.MergeMode,
				WithCI:          opts.WithCI,
				Force:           opts.Force,
				ReleaseBaseURL:  opts.ReleaseBaseURL,
				SourceRepo:      opts.SourceRepo,
				HTTPClient:      opts.HTTPClient,
				LookPath:        opts.LookPath,
			})
			if dErr != nil {
				return Result{}, dErr
			}
			res.Track = distPlan.Track
			res.Version = distPlan.Version
			res.CandidateChecksumsSHA256 = distPlan.CandidateChecksumsSHA256
			res.PlannedFiles = append(res.PlannedFiles, distPlan.PlannedFiles...)
			followupArgs := buildFromV3FollowupArgs(opts, distPlan.Track, distPlan.Version, distPlan.CandidateChecksumsSHA256)
			res.FollowupArgs = followupArgs
			res.FollowupCommand = dist.FormatFollowupCommand(followupArgs)
		default:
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
				SourceKind:   item.SourceKind,
				SourceID:     item.SourceID,
				SourcePath:   item.SourcePath,
				Title:        wt,
				Action:       "planned",
				Dependencies: append([]DependencyPlan(nil), item.Dependencies...),
			})
		}

		// In-memory check --full preview (zero disk/cache writes).
		overlayFiles := collectBusinessOverlayFiles(an, an.V3CfgBytes, giBytes)
		planPinned := !opts.Unpinned && strings.TrimSpace(res.Version) != ""
		outcome, checkErr := classifyMigrationFindings(repo.Root, an, an.TargetCfg, overlayFiles, planPinned, opts.WithCI, planPinned)
		if outcome.CandIndex != nil {
			res.AdaptationDiffs, res.UnmappedItems, res.Warnings = enrichWithCandidateIndex(an, an.TargetCfg, outcome.OverlayTree, outcome.CandIndex, res.AdaptationDiffs, res.UnmappedItems, res.Warnings)
		}
		if checkErr != nil {
			res.CheckFullReady = false
			res.CheckFindings = outcome.AllFindings
			res.Warnings = append(res.Warnings, fmt.Sprintf("in-memory check --full preview failed: %v", checkErr))
		} else if len(outcome.AllFindings) == 0 {
			res.CheckFullReady = true
		} else {
			res.CheckFullReady = false
			res.CheckFindings = outcome.AllFindings
			res.Warnings = appendFindingClassificationWarnings(res.Warnings, outcome, res.FollowupCommand)
		}
		return res, nil
	}

	// Step 2: Zero-write preflight gates (--apply only, strictly before any remote or disk write).
	res.Mode = "apply"

	existingCfg := an.ExistingCfg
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
		if opts.Track != "" && opts.Track != pin.Track {
			return Result{}, errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("explicit track %q does not match pin track %q", opts.Track, pin.Track))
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

	// In-memory overlay check --full preflight gate (catches migration-introduced issues, structural failures,
	// and custom .agents/skills/mdf/* before any remote write; allows continuation only when every residual finding
	// is proven to be unrelated preexisting historical debt via Pre vs Cand).
	overlayFiles := collectBusinessOverlayFiles(an, targetCfgBytes, giBytes)
	if !opts.Unpinned {
		overlayFiles[".agents/skills/mdf/SKILL.md"] = verifiedAssets.SkillMD
		overlayFiles[".agents/skills/mdf/agents/openai.yaml"] = verifiedAssets.OpenAIYAML
		overlayFiles[".agents/skills/mdf/boot.sh"] = bootSh
		if opts.WithCI {
			overlayFiles[".github/workflows/mdf-ci.yml"] = verifiedAssets.CIHeadlessYML
		}
	}
	preflightOutcome, preflightErr := classifyMigrationFindings(repo.Root, an, targetCfg, overlayFiles, !opts.Unpinned, opts.WithCI, false)
	if preflightErr != nil {
		return Result{}, preflightErr
	}
	if preflightOutcome.CandIndex != nil {
		res.AdaptationDiffs, res.UnmappedItems, res.Warnings = enrichWithCandidateIndex(an, targetCfg, preflightOutcome.OverlayTree, preflightOutcome.CandIndex, res.AdaptationDiffs, res.UnmappedItems, res.Warnings)
	}
	if len(preflightOutcome.Blocking) > 0 {
		retryArgs := buildFromV3FollowupArgs(opts, pin.Track, pin.Version, pin.ChecksumsSHA256)
		return Result{}, formatBlockingCheckErrorWithRetry(preflightOutcome.Blocking, len(preflightOutcome.AllFindings), dist.FormatFollowupCommand(retryArgs))
	}

	// Step 3: Remote (repo_id, source_id) two-phase convergence (or local jots when Client == nil).
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	wiSummary, wiWarns, err := convergeWorkItems(ctx, repo, an, opts.RepoSlug, opts.Client, nowFn)
	res.WorkItems = wiSummary
	res.Warnings = append(res.Warnings, wiWarns...)
	if err != nil {
		return res, err
	}

	hasExternalWrites := wiSummary.LocalJotsCreated > 0 || wiSummary.Created > 0 || wiSummary.Updated > 0 || wiSummary.DependenciesWritten > 0
	rollbackWithStatus := func(rollback func(), cause error) (Result, error) {
		rollback()
		res.LocalRolledBack = true
		if !hasExternalWrites {
			return res, cause
		}
		code, ok := errcode.CodeOf(cause)
		if !ok {
			code = errcode.ErrInternal
		}
		note := fmt.Sprintf(
			"local repository file writes rolled back, but Step 3 persisted work items remain (created=%d updated=%d dependencies_written=%d dependencies_added=%d local_jots_created=%d; no cross-system transaction, rerun with same args to reuse)",
			wiSummary.Created, wiSummary.Updated, wiSummary.DependenciesWritten, wiSummary.DependenciesAdded, wiSummary.LocalJotsCreated,
		)
		return res, errcode.Wrap(code, note, cause)
	}

	// Step 4: Pin-preserving noop short-circuit & single outer snapshot transaction.
	if !an.RemoveMdfEntryPy && allTargetFilesMatchDisk(repo.Root, overlayFiles) {
		res.Noop = !hasExternalWrites
		res.Applied = hasExternalWrites
		res.CheckFullReady = len(preflightOutcome.AllFindings) == 0
		if len(preflightOutcome.AllFindings) > 0 {
			res.CheckFindings = preflightOutcome.AllFindings
			res.Warnings = append(res.Warnings, fmt.Sprintf("%d verified preexisting historical check finding(s) remain (check_full_ready=false; standalone 'mdf check --full' remains strict)", len(preflightOutcome.AllFindings)))
		}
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

	rollback, err := dist.SnapshotRepoPaths(repo.Root, snapPaths)
	if err != nil {
		return res, err
	}

	// Determine which target files actually change on disk for accurate WrittenFiles reporting.
	changedBeforeWrite := make(map[string]bool, len(overlayFiles))
	for p, want := range overlayFiles {
		if !dist.FileMatchesBytes(filepath.Join(repo.Root, filepath.FromSlash(p)), want) {
			changedBeforeWrite[p] = true
		}
	}

	if an.RemoveMdfEntryPy {
		if err := callWriteHook(opts.txWriteHook, "remove", ".agents/skills/mdf/mdf_entry.py"); err != nil {
			return rollbackWithStatus(rollback, err)
		}
		if err := os.Remove(filepath.Join(repo.Root, ".agents", "skills", "mdf", "mdf_entry.py")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return rollbackWithStatus(rollback, errcode.Wrap(errcode.ErrInternal, "remove .agents/skills/mdf/mdf_entry.py", err))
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
			return rollbackWithStatus(rollback, err)
		}
		if err := store.WriteFileAtomic(filepath.Join(repo.Root, filepath.FromSlash(p)), data, 0o644); err != nil {
			return rollbackWithStatus(rollback, err)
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
				return rollbackWithStatus(rollback, err)
			}
			if err := store.WriteFileAtomic(filepath.Join(repo.Root, filepath.FromSlash(pair.rel)), pair.data, 0o644); err != nil {
				return rollbackWithStatus(rollback, err)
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
		if !dist.FileMatchesBytes(filepath.Join(repo.Root, ".mdf", "config.yaml"), preInitCfg) {
			if err := callWriteHook(opts.txWriteHook, "write", ".mdf/config.yaml"); err != nil {
				return rollbackWithStatus(rollback, err)
			}
			if err := store.WriteFileAtomic(filepath.Join(repo.Root, ".mdf", "config.yaml"), preInitCfg, 0o644); err != nil {
				return rollbackWithStatus(rollback, err)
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
			return rollbackWithStatus(rollback, dErr)
		}
		if err := callWriteHook(opts.txWriteHook, "post-dist-init", ".mdf/config.yaml"); err != nil {
			return rollbackWithStatus(rollback, err)
		}
	}

	// Step 5: Real-disk post-write check --full verification; any failure beyond Step 2's
	// verified preexisting set triggers full outer rollback.
	diskRep, diskErr := verifyPostWriteOnDisk(repo, targetCfg.Trunk, gitRunner)
	if diskErr != nil {
		code, ok := errcode.CodeOf(diskErr)
		if !ok || code != errcode.ErrCheckFailed {
			return rollbackWithStatus(rollback, diskErr)
		}
		var unexpected []check.Finding
		for _, f := range diskRep.Findings {
			if !preflightOutcome.AllowedExact[f] {
				unexpected = append(unexpected, f)
			}
		}
		if len(unexpected) > 0 {
			return rollbackWithStatus(rollback, formatBlockingCheckError(unexpected, len(diskRep.Findings)))
		}
	}

	var written []string
	for p, changed := range changedBeforeWrite {
		if changed {
			written = append(written, p)
		}
	}
	sort.Strings(written)
	res.WrittenFiles = written
	localWritten := len(written) > 0 || len(res.RemovedFiles) > 0
	anyWritten := localWritten || hasExternalWrites
	res.Applied = anyWritten
	res.Noop = !anyWritten
	res.CheckFullReady = len(diskRep.Findings) == 0
	if len(diskRep.Findings) > 0 {
		res.CheckFindings = diskRep.Findings
		res.Warnings = append(res.Warnings, fmt.Sprintf("%d verified preexisting historical check finding(s) remain (check_full_ready=false; standalone 'mdf check --full' remains strict)", len(diskRep.Findings)))
	}
	return res, nil
}

func validateOptions(opts Options) error {
	if opts.Plan && opts.Apply {
		return errcode.New(errcode.ErrInvalidUsage, "--plan and --apply are mutually exclusive")
	}
	if opts.Track != "" && opts.Track != dist.TrackRelease && opts.Track != dist.TrackSource {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid track %q (expected %q or %q)", opts.Track, dist.TrackRelease, dist.TrackSource))
	}
	if opts.Unpinned {
		if opts.WithCI {
			return errcode.New(errcode.ErrInvalidUsage, "--unpinned cannot be combined with --with-ci")
		}
		if opts.Track != "" {
			return errcode.New(errcode.ErrInvalidUsage, "--unpinned cannot be combined with explicit source/release track selection")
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

func buildFromV3FollowupArgs(opts Options, track dist.Track, canonVer, candSum string) []string {
	args := []string{"init", "--from-v3", "--apply"}
	if strings.TrimSpace(opts.RepoSlug) != "" {
		args = append(args, "--repo", strings.TrimSpace(opts.RepoSlug))
	}
	if opts.Unpinned {
		args = append(args, "--unpinned")
	} else {
		args = append(args, "--version", canonVer, "--checksums-sha256", candSum)
	}
	if strings.TrimSpace(opts.Trunk) != "" {
		args = append(args, "--trunk", strings.TrimSpace(opts.Trunk))
	}
	if strings.TrimSpace(opts.MergeMode) != "" {
		args = append(args, "--merge-mode", strings.TrimSpace(opts.MergeMode))
	}
	if opts.WithCI && !opts.Unpinned {
		args = append(args, "--with-ci")
	}
	if opts.Force {
		args = append(args, "--force")
	}
	if !opts.Unpinned {
		if track == dist.TrackRelease && strings.TrimSpace(opts.ReleaseBaseURL) != "" {
			args = append(args, "--release-base-url", strings.TrimSpace(opts.ReleaseBaseURL))
		}
		if track == dist.TrackSource && strings.TrimSpace(opts.SourceRepo) != "" {
			args = append(args, "--source-repo", strings.TrimSpace(opts.SourceRepo))
		}
	}
	return args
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

type findingKey struct {
	Rule    check.Rule
	Path    string
	Message string
}

type migrationCheckOutcome struct {
	AllFindings  []check.Finding
	Blocking     []check.Finding
	Preexisting  []check.Finding
	AllowedExact map[check.Finding]bool
	CandIndex    *factindex.Index
	OverlayTree  gitprobe.TreeView
}

func formatBlockingCheckError(blocking []check.Finding, total int) error {
	return formatBlockingCheckErrorWithRetry(blocking, total, "")
}

func buildPreBaselineConfig(an *v3Analysis, baseTree gitprobe.TreeView) config.RepoConfig {
	if an.ExistingCfg.Present {
		return an.ExistingCfg
	}
	// First-time unconfigured v3 repo: start from unpinned an.TargetCfg (preserving half-pin ERR_PIN_MISMATCH
	// fail-closed protection), fix FactRoots to actual existing v3 standard roots, and omit synthetic mc.Docs.
	preCfg := an.TargetCfg
	baseDirs := buildDirSet(baseTree)
	var preFactRoots []string
	for _, r := range config.DefaultFactRoots {
		if refExists(r, baseTree, baseDirs) {
			preFactRoots = append(preFactRoots, r)
		}
	}
	if e, ok := baseTree.Get("docs/README.md"); ok && factindex.IsRegularMode(e.Mode) {
		preFactRoots = append(preFactRoots, "docs/README.md")
	}
	if len(preFactRoots) == 0 {
		preFactRoots = append([]string(nil), config.DefaultFactRoots...)
	}
	preCfg.FactRoots = preFactRoots
	if len(an.TargetCfg.Modules) > 0 {
		mods := make(map[string]config.ModuleConfig, len(an.TargetCfg.Modules))
		for name, mc := range an.TargetCfg.Modules {
			mc.Docs = nil
			mods[name] = mc
		}
		preCfg.Modules = mods
	}
	return preCfg
}

// classifyMigrationFindings runs Cand check.ModeFull first (short-circuiting on 0 findings),
// and only when Cand has findings constructs and runs Pre to deterministically separate
// proven unrelated preexisting historical findings from blocking migration/structural issues.
func classifyMigrationFindings(
	repoRoot string,
	an *v3Analysis,
	targetCfg config.RepoConfig,
	overlayFiles map[string][]byte,
	pinned bool,
	withCI bool,
	appendPlanUnknownThin bool,
) (migrationCheckOutcome, error) {
	baseTree := an.Probe.W
	entries := baseTree.Entries()
	for p := range an.RemovedSet {
		delete(entries, p)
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
	overlayReader := func(p string) ([]byte, error) {
		if b, ok := overlayFiles[p]; ok {
			return b, nil
		}
		return diskReader(p)
	}

	candIdx, idxErr := factindex.Build(targetCfg, overlayTree, overlayReader)
	if idxErr != nil {
		return migrationCheckOutcome{}, idxErr
	}
	candRep, candErr := check.Run(check.Input{
		Mode:        check.ModeFull,
		Config:      targetCfg,
		TargetTree:  overlayTree,
		TargetIndex: candIdx,
		ReadBlob:    overlayReader,
	})
	if candErr != nil {
		if code, ok := errcode.CodeOf(candErr); !ok || code != errcode.ErrCheckFailed {
			return migrationCheckOutcome{}, candErr
		}
	}

	findings := candRep.Findings
	if appendPlanUnknownThin && len(an.UnknownThinEntries) > 0 {
		for _, p := range an.UnknownThinEntries {
			findings = append(findings, check.Finding{
				Rule:    check.RuleThinEntryInvalid,
				Path:    p,
				Message: "unmanaged file under .agents/skills/mdf/ blocks pinned check --full (will not be deleted automatically)",
			})
		}
		findings = check.SortAndDedupeFindings(findings)
	}

	if len(findings) == 0 {
		return migrationCheckOutcome{
			CandIndex:   candIdx,
			OverlayTree: overlayTree,
		}, nil
	}

	// Only construct and execute Pre when Cand has >=1 finding.
	preCfg := buildPreBaselineConfig(an, baseTree)
	preReader := func(p string) ([]byte, error) {
		raw, rErr := diskReader(p)
		if rErr != nil {
			return nil, rErr
		}
		if tracks := an.PreEvidenceTracks[p]; len(tracks) > 0 {
			updated, _ := injectTracksFrontmatter(p, raw, tracks)
			return updated, nil
		}
		return raw, nil
	}
	preRep, preErr := check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     preCfg,
		TargetTree: baseTree,
		ReadBlob:   preReader,
	})
	if preErr != nil {
		if code, ok := errcode.CodeOf(preErr); !ok || code != errcode.ErrCheckFailed {
			return migrationCheckOutcome{}, preErr
		}
	}

	preCount := make(map[findingKey]int, len(preRep.Findings))
	for _, f := range preRep.Findings {
		preCount[findingKey{Rule: f.Rule, Path: f.Path, Message: f.Message}]++
	}
	consumePre := func(k findingKey) bool {
		if preCount[k] > 0 {
			preCount[k]--
			return true
		}
		return false
	}

	isMigrationOwned := func(p string) bool {
		if _, ok := an.Fragments[p]; ok {
			return true
		}
		if p == ".mdf/config.yaml" {
			return true
		}
		if pinned && scope.IsManagedThinEntryPath(p) {
			return true
		}
		if pinned && withCI && p == ".github/workflows/mdf-ci.yml" {
			return true
		}
		return false
	}
	isOverlayChanged := func(p string) bool {
		want, ok := overlayFiles[p]
		if !ok {
			return false
		}
		if _, existed := baseTree.Get(p); !existed {
			return true
		}
		return !dist.FileMatchesBytes(filepath.Join(repoRoot, filepath.FromSlash(p)), want)
	}

	outcome := migrationCheckOutcome{
		AllFindings:  findings,
		AllowedExact: make(map[check.Finding]bool, len(findings)),
		CandIndex:    candIdx,
		OverlayTree:  overlayTree,
	}
	for _, f := range findings {
		k := findingKey{Rule: f.Rule, Path: f.Path, Message: f.Message}
		_, existedInBase := baseTree.Get(f.Path)
		preexisting := false
		switch f.Rule {
		case check.RuleThinEntryInvalid, check.RuleConfigRefMissing, check.RuleUndocumentedModule, check.RuleUnownedSource:
			preexisting = false
		case check.RuleChangelogFormat, check.RuleTracksEmpty:
			preexisting = !isMigrationOwned(f.Path) && !isOverlayChanged(f.Path) && consumePre(k)
		case check.RuleDeadLink:
			preexisting = existedInBase && !isMigrationOwned(f.Path) && consumePre(k)
		case check.RuleOrphanFactDoc:
			// Pre runs factindex's exact Case-1/Case-2 orphan predicate; consumePre(k) proves f.Path was already an orphan before migration.
			inStdFactDir := strings.HasPrefix(f.Path, "docs/system/") || strings.HasPrefix(f.Path, "docs/user-guide/")
			preexisting = existedInBase &&
				inStdFactDir &&
				!an.DocLostRemovedEvidence[f.Path] &&
				consumePre(k)
		}
		if preexisting {
			outcome.Preexisting = append(outcome.Preexisting, f)
			outcome.AllowedExact[f] = true
		} else {
			outcome.Blocking = append(outcome.Blocking, f)
		}
	}
	return outcome, nil
}

func verifyPostWriteOnDisk(repo gitprobe.RepoInfo, trunk string, gitRunner gitprobe.GitRunner) (check.Report, error) {
	eff, err := config.LoadEffective(repo.Root, config.Overrides{})
	if err != nil {
		return check.Report{}, err
	}
	probe, err := gitprobe.Probe(repo, gitprobe.Options{
		TargetRef: trunk,
		Runner:    gitRunner,
	})
	if err != nil {
		return check.Report{}, err
	}
	return check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     eff.Repo,
		TargetTree: probe.W,
		ReadBlob:   factindex.FSBlobReader(repo.Root, probe.W),
	})
}

// --- Step 3: Two-phase (repo_id, source_id) work item convergence ---

func sanitizeProvToken(raw string) string {
	r := strings.NewReplacer(" ", "_", "\t", "_", "\r", "_", "\n", "_", ",", "_", ">", "_")
	return r.Replace(strings.TrimSpace(raw))
}

func formatProvenance(repoID, kind, id, srcPath string) string {
	return workitem.FormatImportProvenance(repoID, kind, id, srcPath, nil)
}

func parseProvenance(body string) (repoID, kind, id, srcPath string, ok bool) {
	p, ok := workitem.ParseImportProvenance(body)
	if !ok {
		return "", "", "", "", false
	}
	return p.RepoID, p.SourceKind, p.SourceID, p.SourcePath, true
}

func renderItemBody(
	item activeSourceItem,
	repoID string,
	an *v3Analysis,
	client forge.WorkItemClient,
	resolvedIDs map[string]string,
	remoteByID map[string]forge.WorkItem,
	supportsNativeDeps bool,
	confirmedBlockers map[string]bool,
	pendingSyncIDs map[string]bool,
	unconfirmedIDs map[string]bool,
) (string, []string) {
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

	var unverified []string
	deps := item.Dependencies
	if len(deps) == 0 && len(item.DependsOn) > 0 {
		// Fallback for synthetic/non-proposal callers that populate DependsOn directly.
		for _, d := range item.DependsOn {
			if an.TrunkLandedIDs[d] {
				deps = append(deps, DependencyPlan{RawRef: d, TargetSourceID: d, Status: "satisfied", Reason: fmt.Sprintf("landed on `%s`", an.TargetCfg.Trunk)})
			} else {
				deps = append(deps, DependencyPlan{RawRef: d, TargetSourceID: d, Status: "pending_sync"})
			}
		}
	}

	if len(deps) > 0 {
		b.WriteString("\n## Dependencies\n\n")
		for _, dep := range deps {
			viaNote := ""
			if dep.ViaGroup != "" {
				viaNote = fmt.Sprintf(" via `%s`", dep.ViaGroup)
			}
			switch dep.Status {
			case "satisfied":
				reason := dep.Reason
				if reason == "" {
					reason = fmt.Sprintf("landed on `%s`", an.TargetCfg.Trunk)
				}
				fmt.Fprintf(&b, "- `%s`%s: satisfied (%s)\n", dep.TargetSourceID, viaNote, reason)
			case "unresolved":
				reason := dep.Reason
				if reason == "" {
					reason = "unresolved"
				}
				target := dep.TargetSourceID
				if target == "" {
					target = dep.RawRef
				}
				fmt.Fprintf(&b, "- `%s`%s (unverified: %s)\n", target, viaNote, reason)
				unverified = append(unverified, sanitizeProvToken(target)+":"+sanitizeProvToken(reason))
			default: // "pending_sync"
				srcID := dep.TargetSourceID
				if srcID == "" {
					srcID = dep.RawRef
				}
				remoteID := ""
				if resolvedIDs != nil {
					remoteID = resolvedIDs[srcID]
				}
				if remoteID == "" {
					fmt.Fprintf(&b, "- `%s`%s (unverified: unresolved v3 dependency)\n", srcID, viaNote)
					unverified = append(unverified, sanitizeProvToken(srcID)+":unresolved")
					continue
				}
				ref := remoteID
				if client != nil {
					if f := client.FormatWorkItemRef(remoteID); f != "" {
						ref = f
					}
				}
				if rm, ok := remoteByID[remoteID]; ok && strings.EqualFold(rm.State, "closed") {
					fmt.Fprintf(&b, "- `%s`%s: satisfied (%s closed)\n", srcID, viaNote, ref)
					continue
				}
				if an.InFlightIDs[srcID] {
					fmt.Fprintf(&b, "- Blocked by %s (`%s`%s, in-flight on `develop`, not yet landed on `%s`)\n", ref, srcID, viaNote, an.TargetCfg.Trunk)
				} else {
					fmt.Fprintf(&b, "- Blocked by %s (`%s`%s)\n", ref, srcID, viaNote)
				}
				switch {
				case confirmedBlockers != nil && confirmedBlockers[remoteID]:
					// Native BlockedBy relation confirmed; no provenance marker needed.
				case !supportsNativeDeps:
					unverified = append(unverified, sanitizeProvToken(remoteID)+":unsupported")
				case unconfirmedIDs != nil && unconfirmedIDs[remoteID]:
					unverified = append(unverified, sanitizeProvToken(remoteID)+":unconfirmed")
				case pendingSyncIDs != nil && pendingSyncIDs[remoteID]:
					unverified = append(unverified, sanitizeProvToken(remoteID)+":pending")
				}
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
	cleanUnverified := dedupeSortedStrings(unverified)
	b.WriteByte('\n')
	b.WriteString(workitem.FormatImportProvenance(repoID, item.SourceKind, item.SourceID, item.SourcePath, cleanUnverified))
	return strings.TrimSpace(b.String()), cleanUnverified
}

func blockedByIDSet(item forge.WorkItem) map[string]bool {
	set := make(map[string]bool, len(item.BlockedBy))
	for _, b := range item.BlockedBy {
		if b.Repo != "" {
			continue
		}
		if id := strings.TrimSpace(b.ID); id != "" {
			set[id] = true
		}
	}
	return set
}

func sameStringSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	sa := dedupeSortedStrings(a)
	sb := dedupeSortedStrings(b)
	if len(sa) != len(sb) {
		return false
	}
	for i := range sa {
		if sa[i] != sb[i] {
			return false
		}
	}
	return true
}

func reconcileUnverifiedDeps(
	existing []string,
	confirmed map[string]bool,
	unconfirmed map[string]bool,
	writtenUnconfirmed map[string]bool,
	resolvedIDs map[string]string,
	landedRemoteIDs map[string]bool,
	remoteByID map[string]forge.WorkItem,
	an *v3Analysis,
	srcDeps []DependencyPlan,
) []string {
	if len(existing) == 0 {
		return nil
	}
	satisfiedSources := make(map[string]bool, len(srcDeps))
	satisfiedRemoteIDs := make(map[string]bool, len(srcDeps))
	for _, dp := range srcDeps {
		if dp.Status == "satisfied" && dp.TargetSourceID != "" {
			satisfiedSources[dp.TargetSourceID] = true
			if rid := resolvedIDs[dp.TargetSourceID]; rid != "" {
				satisfiedRemoteIDs[rid] = true
			}
		}
	}
	var out []string
	for _, tok := range existing {
		target, reason, _ := strings.Cut(tok, ":")
		target = strings.TrimSpace(target)
		if target == "" {
			continue
		}
		// Directly matched same-repo remote ID token (e.g. #1:pending, #1:unsupported, #1:unconfirmed).
		if confirmed[target] || landedRemoteIDs[target] || satisfiedRemoteIDs[target] {
			continue
		}
		if rm, ok := remoteByID[target]; ok && strings.EqualFold(rm.State, "closed") {
			continue
		}
		if writtenUnconfirmed[target] && reason == "pending" {
			out = append(out, sanitizeProvToken(target)+":unconfirmed")
			continue
		}
		// Source ID token (e.g. prp-0003:not_found, prp-0003:planning_only).
		if an.TrunkLandedIDs[target] || satisfiedSources[target] {
			continue
		}
		if rid := resolvedIDs[target]; rid != "" {
			if confirmed[rid] {
				continue
			}
			if rm, ok := remoteByID[rid]; ok && strings.EqualFold(rm.State, "closed") {
				continue
			}
			if (unconfirmed[rid] || writtenUnconfirmed[rid]) && (reason == "not_found" || reason == "planning_only" || reason == "unresolved") {
				out = append(out, sanitizeProvToken(rid)+":unconfirmed")
				continue
			}
		}
		out = append(out, tok)
	}
	return dedupeSortedStrings(out)
}

func hasProvenanceToken(tokens []string, wantTarget, wantReason string) bool {
	for _, tok := range tokens {
		target, reason, _ := strings.Cut(tok, ":")
		if target == wantTarget && (wantReason == "" || reason == wantReason) {
			return true
		}
	}
	return false
}

func hasUnverifiedSourceToken(tokens []string, srcID string) bool {
	return hasProvenanceToken(tokens, srcID, "unresolved") ||
		hasProvenanceToken(tokens, srcID, "not_found") ||
		hasProvenanceToken(tokens, srcID, "planning_only")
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
			body, _ := renderItemBody(item, repoID, an, nil, nil, nil, false, nil, nil, nil)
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
	supportsNativeDeps := listRes.Capabilities.HasDependencies

	type remoteMatch struct {
		item       forge.WorkItem
		sourceKind string
	}
	remoteBySource := make(map[string]remoteMatch)
	remoteByID := make(map[string]forge.WorkItem, len(listRes.Items))
	for _, it := range listRes.Items {
		if id := strings.TrimSpace(it.ID); id != "" {
			remoteByID[id] = it
		}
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
		src                 activeSourceItem
		wantTitle           string
		sentInitBody        string
		remote              forge.WorkItem
		createdThisRun      bool
		action              string
		driftedFields       []string
		pendingDependencies []DependencyPlan
		unverifiedDeps      []string
	}
	records := make([]passRecord, len(an.ActiveItems))
	resolvedIDs := make(map[string]string, len(an.ActiveItems))

	// Pre-populate resolvedIDs from all existing remote matches (including closed/archived items).
	for srcID, rm := range remoteBySource {
		resolvedIDs[srcID] = rm.item.ID
	}

	collectPendingTargets := func(src activeSourceItem) (targets []string, plansByRemote map[string]DependencyPlan) {
		plansByRemote = make(map[string]DependencyPlan)
		seen := make(map[string]bool)
		for _, dep := range src.Dependencies {
			if dep.Status != "pending_sync" {
				continue
			}
			rid := resolvedIDs[dep.TargetSourceID]
			if rid == "" || rid == resolvedIDs[src.SourceID] {
				continue
			}
			if rm, ok := remoteByID[rid]; ok && strings.EqualFold(rm.State, "closed") {
				continue
			}
			if !seen[rid] {
				seen[rid] = true
				targets = append(targets, rid)
				dp := dep
				dp.TargetRemoteID = rid
				plansByRemote[rid] = dp
			}
		}
		return targets, plansByRemote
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
		pass1Pending := make(map[string]bool)
		if supportsNativeDeps {
			for _, dep := range item.Dependencies {
				if dep.Status == "pending_sync" {
					if rid := resolvedIDs[dep.TargetSourceID]; rid != "" {
						if rm, ok := remoteByID[rid]; !ok || !strings.EqualFold(rm.State, "closed") {
							pass1Pending[rid] = true
						}
					}
				}
			}
		}
		initBody, initUnv := renderItemBody(item, repoID, an, client, resolvedIDs, remoteByID, supportsNativeDeps, nil, pass1Pending, nil)
		created, err := client.CreateWorkItem(ctx, forge.CreateWorkItemInput{
			Title:  wantTitle,
			Body:   initBody,
			Kind:   item.ForgeKind,
			Status: item.WantStatus,
		})
		if err != nil {
			return summary, warnings, err
		}
		if strings.TrimSpace(created.ID) == "" {
			return summary, warnings, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("CreateWorkItem returned empty ID for source_id=%s", item.SourceID))
		}
		if created.Body == "" {
			created.Body = initBody
		}
		if len(created.Warnings) > 0 {
			for _, w := range created.Warnings {
				warnings = forge.AppendUniqueWarning(warnings, w)
			}
		}
		records[i] = passRecord{
			src:            item,
			wantTitle:      wantTitle,
			sentInitBody:   initBody,
			remote:         created,
			createdThisRun: true,
			action:         "created",
			unverifiedDeps: initUnv,
		}
		resolvedIDs[item.SourceID] = created.ID
		remoteByID[created.ID] = created
		summary.Created++
	}

	// Precompute landed/released remote IDs once before Pass 2.
	landedRemoteIDs := make(map[string]bool, len(an.TrunkLandedIDs))
	for srcID := range an.TrunkLandedIDs {
		if rid := resolvedIDs[srcID]; rid != "" {
			landedRemoteIDs[rid] = true
		}
	}

	hasSameIdentity := func(rec *passRecord, body string) bool {
		p, ok := workitem.ParseImportProvenance(body)
		return ok && p.RepoID == repoID && p.SourceKind == rec.src.SourceKind && p.SourceID == rec.src.SourceID
	}

	syncNativeBlockers := func(rec *passRecord, blockers []string, plansByRemote map[string]DependencyPlan) (confirmed, unconfirmed, writtenUnconfirmed map[string]bool, wrote, identityChanged bool, err error) {
		in := forge.UpdateWorkItemInput{AddBlockedBy: blockers}
		activeBlockers := blockers
		if !rec.createdThisRun {
			in.FilterBlockers = func(cur forge.WorkItem, req []string) []string {
				if !hasSameIdentity(rec, cur.Body) {
					identityChanged = true
					activeBlockers = nil
					return nil
				}
				curUnv := workitem.ParseProvenanceUnverifiedDeps(cur.Body)
				var keep []string
				for _, tid := range req {
					dp := plansByRemote[tid]
					if hasProvenanceToken(curUnv, tid, "pending") || hasUnverifiedSourceToken(curUnv, dp.TargetSourceID) {
						keep = append(keep, tid)
					}
				}
				activeBlockers = keep
				return keep
			}
		}
		updated, uErr := client.UpdateWorkItem(ctx, rec.remote.ID, in)
		if uErr != nil {
			return nil, nil, nil, false, false, uErr
		}
		rec.remote = updated
		remoteByID[updated.ID] = updated
		if identityChanged {
			rec.driftedFields = append(rec.driftedFields, "provenance")
			warnings = forge.AppendUniqueWarning(warnings, fmt.Sprintf("remote work item %s provenance changed (expected %s/%s/%s); skipped blocker write", rec.remote.ID, repoID, rec.src.SourceKind, rec.src.SourceID))
			return blockedByIDSet(updated), nil, nil, false, true, nil
		}
		accepted := make(map[string]bool, len(updated.AcceptedBlockers))
		for _, id := range updated.AcceptedBlockers {
			accepted[id] = true
		}
		writtenCount := len(updated.AcceptedBlockers)
		summary.DependenciesWritten += writtenCount
		for _, w := range updated.Warnings {
			warnings = forge.AppendUniqueWarning(warnings, w)
		}

		incomplete := updated.SyncState != forge.SyncSynced
		confirmed = blockedByIDSet(updated)
		unconfirmed = make(map[string]bool)
		writtenUnconfirmed = make(map[string]bool)
		confirmedCount := 0
		for _, tid := range activeBlockers {
			if !incomplete && confirmed[tid] {
				confirmedCount++
				continue
			}
			unconfirmed[tid] = true
			if accepted[tid] {
				writtenUnconfirmed[tid] = true
			}
			dp := plansByRemote[tid]
			if incomplete {
				dp.Reason = "readback_incomplete"
			} else {
				dp.Reason = "unconfirmed"
			}
			rec.pendingDependencies = append(rec.pendingDependencies, dp)
		}
		if incomplete {
			warnings = forge.AppendUniqueWarning(warnings, fmt.Sprintf("remote work item %s (source_id=%s) readback incomplete after dependency write (%s)", rec.remote.ID, rec.src.SourceID, updated.SyncState))
		} else {
			summary.DependenciesAdded += confirmedCount
			if len(unconfirmed) > 0 {
				warnings = forge.AppendUniqueWarning(warnings, fmt.Sprintf("native dependency readback did not confirm %d blocker(s) on %s (source_id=%s)", len(unconfirmed), rec.remote.ID, rec.src.SourceID))
			}
		}
		return confirmed, unconfirmed, writtenUnconfirmed, writtenCount > 0, false, nil
	}

	patchManagedBody := func(rec *passRecord, confirmed, unconfirmed, writtenUnconfirmed map[string]bool, finalBody string, allowFullOverwriteIfMatches string) (wrote, identityChanged bool, err error) {
		if !hasSameIdentity(rec, rec.remote.Body) {
			rec.driftedFields = append(rec.driftedFields, "provenance")
			warnings = forge.AppendUniqueWarning(warnings, fmt.Sprintf("remote work item %s provenance changed (expected %s/%s/%s); skipped managed marker patch", rec.remote.ID, repoID, rec.src.SourceKind, rec.src.SourceID))
			return false, true, nil
		}
		latestUnv := workitem.ParseProvenanceUnverifiedDeps(rec.remote.Body)
		nextUnv := reconcileUnverifiedDeps(latestUnv, confirmed, unconfirmed, writtenUnconfirmed, resolvedIDs, landedRemoteIDs, remoteByID, an, rec.src.Dependencies)
		rec.unverifiedDeps = latestUnv
		needTransform := !sameStringSlice(latestUnv, nextUnv) || (allowFullOverwriteIfMatches != "" && rec.remote.Body == allowFullOverwriteIfMatches && finalBody != rec.remote.Body)
		if !needTransform {
			return false, false, nil
		}
		appliedTransform := false
		var appliedUnv []string
		updated, uErr := client.UpdateWorkItem(ctx, rec.remote.ID, forge.UpdateWorkItemInput{
			BodyTransform: func(latest string) (string, bool) {
				if !hasSameIdentity(rec, latest) {
					identityChanged = true
					return "", false
				}
				if allowFullOverwriteIfMatches != "" && latest == allowFullOverwriteIfMatches {
					if finalBody == latest {
						return "", false
					}
					appliedTransform = true
					appliedUnv = workitem.ParseProvenanceUnverifiedDeps(finalBody)
					return finalBody, true
				}
				curUnv := workitem.ParseProvenanceUnverifiedDeps(latest)
				targetUnv := reconcileUnverifiedDeps(curUnv, confirmed, unconfirmed, writtenUnconfirmed, resolvedIDs, landedRemoteIDs, remoteByID, an, rec.src.Dependencies)
				if sameStringSlice(curUnv, targetUnv) {
					return "", false
				}
				rep, changed := workitem.ReplaceProvenanceUnverifiedDeps(latest, targetUnv)
				if changed {
					appliedTransform = true
					appliedUnv = targetUnv
				}
				return rep, changed
			},
		})
		if uErr != nil {
			return false, false, uErr
		}
		rec.remote = updated
		remoteByID[updated.ID] = updated
		if identityChanged {
			rec.driftedFields = append(rec.driftedFields, "provenance")
			warnings = forge.AppendUniqueWarning(warnings, fmt.Sprintf("remote work item %s provenance changed (expected %s/%s/%s); skipped managed marker patch", rec.remote.ID, repoID, rec.src.SourceKind, rec.src.SourceID))
			return false, true, nil
		}
		if appliedTransform {
			rec.unverifiedDeps = appliedUnv
			return true, false, nil
		}
		rec.unverifiedDeps = workitem.ParseProvenanceUnverifiedDeps(updated.Body)
		return false, false, nil
	}

	// Pass 2: Safe cross-item link backfill, native dependency sync & readback,
	// human edit protection, closed & support/* protection, and no re-adding removed deps.
	isSupportBranch := strings.HasPrefix(an.Probe.Branch, "support/")
	for i := range records {
		rec := &records[i]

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

		// Isolate individual items with incomplete remote sync (never blind-write or poison siblings).
		if rec.remote.SyncState != forge.SyncSynced {
			warnings = forge.AppendUniqueWarning(warnings, fmt.Sprintf("remote work item %s (source_id=%s) has incomplete sync (%s); preserved remote unchanged", rec.remote.ID, rec.src.SourceID, rec.remote.SyncState))
			for _, dep := range rec.src.Dependencies {
				if dep.Status != "satisfied" {
					rec.pendingDependencies = append(rec.pendingDependencies, dep)
				}
			}
			continue
		}

		wantTargets, plansByRemote := collectPendingTargets(rec.src)
		confirmed := blockedByIDSet(rec.remote)
		var (
			blockersToSync     []string
			reportedMissing    []string
			allowFullOverwrite string
		)

		if rec.createdThisRun {
			allowFullOverwrite = rec.sentInitBody
			for _, tid := range wantTargets {
				if !confirmed[tid] {
					blockersToSync = append(blockersToSync, tid)
				}
			}
			if !supportsNativeDeps {
				for _, tid := range blockersToSync {
					dp := plansByRemote[tid]
					dp.Reason = "unsupported"
					rec.pendingDependencies = append(rec.pendingDependencies, dp)
				}
				blockersToSync = nil
			}
		} else {
			// Reused open non-support work item:
			// NEVER overwrite human edits to title, status, or body prose (even with --force).
			// Only backfill native blockers provably marked pending/unresolved in the latest provenance.
			existingUnv := workitem.ParseProvenanceUnverifiedDeps(rec.remote.Body)
			if !isTitleConverged(rec.remote.ID, rec.remote.Title, rec.wantTitle) {
				rec.driftedFields = append(rec.driftedFields, "title")
			}
			if !rec.remote.Degraded && rec.remote.Status != "" && rec.remote.Status != rec.src.WantStatus {
				rec.driftedFields = append(rec.driftedFields, "status")
			}
			for _, tid := range wantTargets {
				if confirmed[tid] {
					continue
				}
				dp := plansByRemote[tid]
				provablyGap := hasProvenanceToken(existingUnv, tid, "pending") ||
					hasUnverifiedSourceToken(existingUnv, dp.TargetSourceID)
				if supportsNativeDeps && provablyGap {
					blockersToSync = append(blockersToSync, tid)
				} else {
					if !supportsNativeDeps {
						dp.Reason = "unsupported"
					} else {
						dp.Reason = "missing_native_not_readded"
					}
					rec.pendingDependencies = append(rec.pendingDependencies, dp)
					reportedMissing = append(reportedMissing, tid)
				}
			}
		}

		var (
			unconfirmedIDs     map[string]bool
			writtenUnconfirmed map[string]bool
			didUpdate          bool
			identityChanged    bool
		)
		if len(blockersToSync) > 0 {
			var syncErr error
			confirmed, unconfirmedIDs, writtenUnconfirmed, didUpdate, identityChanged, syncErr = syncNativeBlockers(rec, blockersToSync, plansByRemote)
			if syncErr != nil {
				return summary, warnings, syncErr
			}
		}

		finalBody, finalUnv := renderItemBody(rec.src, repoID, an, client, resolvedIDs, remoteByID, supportsNativeDeps, confirmed, nil, unconfirmedIDs)
		if !identityChanged && (rec.remote.SyncState == forge.SyncSynced || len(writtenUnconfirmed) > 0) {
			patchFinalBody, patchAllowFull := finalBody, allowFullOverwrite
			if rec.remote.SyncState != forge.SyncSynced {
				// Even when /links or blockedBy readback truncated right after write acceptance,
				// mark ONLY the accepted targets as :unconfirmed on the adapter's fresh pre-PUT body.
				patchFinalBody, patchAllowFull = "", ""
			}
			bodyWrote, idCh, pErr := patchManagedBody(rec, confirmed, unconfirmedIDs, writtenUnconfirmed, patchFinalBody, patchAllowFull)
			if pErr != nil {
				return summary, warnings, pErr
			}
			identityChanged = idCh
			if bodyWrote {
				didUpdate = true
			}
			if !identityChanged && rec.remote.SyncState == forge.SyncSynced && rec.createdThisRun && len(rec.unverifiedDeps) == 0 && len(finalUnv) > 0 && allowFullOverwrite != "" && rec.remote.Body == allowFullOverwrite {
				rec.unverifiedDeps = finalUnv
			}
		}

		// Reconcile if the final complete readback after PUT now confirms previously unconfirmed blocker(s).
		if !identityChanged && rec.remote.SyncState == forge.SyncSynced && len(unconfirmedIDs) > 0 {
			finalConfirmed := blockedByIDSet(rec.remote)
			var newlyConfirmed []string
			for tid := range unconfirmedIDs {
				if finalConfirmed[tid] {
					newlyConfirmed = append(newlyConfirmed, tid)
				}
			}
			if len(newlyConfirmed) > 0 {
				newlySet := make(map[string]bool, len(newlyConfirmed))
				for _, tid := range newlyConfirmed {
					newlySet[tid] = true
					delete(unconfirmedIDs, tid)
					delete(writtenUnconfirmed, tid)
				}
				filtered := rec.pendingDependencies[:0]
				for _, dp := range rec.pendingDependencies {
					if !newlySet[dp.TargetRemoteID] {
						filtered = append(filtered, dp)
					}
				}
				rec.pendingDependencies = filtered
				summary.DependenciesAdded += len(newlyConfirmed)
				confirmed = finalConfirmed
				bodyWrote, idCh, pErr := patchManagedBody(rec, confirmed, unconfirmedIDs, writtenUnconfirmed, "", "")
				if pErr != nil {
					return summary, warnings, pErr
				}
				identityChanged = idCh
				if bodyWrote {
					didUpdate = true
				}
				finalBody, _ = renderItemBody(rec.src, repoID, an, client, resolvedIDs, remoteByID, supportsNativeDeps, confirmed, nil, unconfirmedIDs)
			}
		}
		if !identityChanged && !rec.createdThisRun && rec.remote.SyncState == forge.SyncSynced && rec.remote.Body != finalBody {
			rec.driftedFields = append(rec.driftedFields, "body")
		}

		if didUpdate {
			if !rec.createdThisRun {
				rec.action = "updated"
			}
			summary.Updated++
		}
		if len(rec.driftedFields) > 0 {
			warnings = forge.AppendUniqueWarning(warnings, fmt.Sprintf("preserved remote edits on %s (source_id=%s); drifted fields: %s", rec.remote.ID, rec.src.SourceID, strings.Join(rec.driftedFields, ", ")))
		}
		if len(reportedMissing) > 0 {
			warnings = forge.AppendUniqueWarning(warnings, fmt.Sprintf("native blocker(s) %s not present on %s (source_id=%s); preserved remote without re-adding", strings.Join(reportedMissing, ", "), rec.remote.ID, rec.src.SourceID))
		}
	}

	for _, rec := range records {
		summary.Items = append(summary.Items, ImportedItemRef{
			SourceKind:          rec.src.SourceKind,
			SourceID:            rec.src.SourceID,
			SourcePath:          rec.src.SourcePath,
			RemoteID:            rec.remote.ID,
			URL:                 rec.remote.URL,
			Title:               rec.remote.Title,
			Action:              rec.action,
			DriftedFields:       rec.driftedFields,
			PendingDependencies: rec.pendingDependencies,
			UnverifiedDeps:      rec.unverifiedDeps,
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

// --- Step 4: File read & transaction helpers ---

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

func allTargetFilesMatchDisk(repoRoot string, files map[string][]byte) bool {
	for rel, want := range files {
		if !dist.FileMatchesBytes(filepath.Join(repoRoot, filepath.FromSlash(rel)), want) {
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
