package dist

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
)

// InitOptions configures target repository initialization via Init.
type InitOptions struct {
	RepoRoot        string
	Plan            bool
	Unpinned        bool
	Version         string
	ChecksumsSHA256 string
	Trunk           string // defaults to "main" when config does not exist
	MergeMode       string // defaults to "pr" when config does not exist
	WithCI          bool
	Force           bool
	CacheRoot       string
	ReleaseBaseURL  string
	SourceRepo      string
	HTTPClient      *http.Client
	LookPath        func(string) (string, error)
	ResolveAssets   func(ctx context.Context, verifiedBinPath string) (TargetAssets, error)
	PostCommitCheck func(repoRoot string) error
	txCommitHook    func(idx int, relPath string) error
}

// InitResult reports the outcome of Init (plan preview, noop, or applied files).
type InitResult struct {
	Mode                     string            `json:"mode"`
	Unpinned                 bool              `json:"unpinned,omitempty"`
	Applied                  bool              `json:"applied"`
	Noop                     bool              `json:"noop,omitempty"`
	RequiresConfirmation     bool              `json:"requires_confirmation,omitempty"`
	Track                    Track             `json:"track,omitempty"`
	Version                  string            `json:"version,omitempty"`
	ChecksumsSHA256          string            `json:"checksums_sha256,omitempty"`
	CandidateChecksumsSHA256 string            `json:"candidate_checksums_sha256,omitempty"`
	SlotDir                  string            `json:"slot_dir,omitempty"`
	WithCI                   bool              `json:"with_ci,omitempty"`
	PlannedFiles             []string          `json:"planned_files,omitempty"`
	PlannedActions           map[string]string `json:"planned_actions,omitempty"`
	WrittenFiles             []string          `json:"written_files,omitempty"`
	Warnings                 []string          `json:"warnings,omitempty"`
}

// Init initializes a target repository with either an explicit unpinned config or a verified
// symmetric dual-track pin and thin-entry files. In --plan mode, performs zero writes to both
// the target repository and <CacheRoot>.
func Init(ctx context.Context, opts InitOptions) (InitResult, error) {
	if strings.TrimSpace(opts.RepoRoot) == "" {
		return InitResult{}, errcode.New(errcode.ErrInvalidUsage, "RepoRoot must be non-empty")
	}

	if opts.Unpinned {
		if opts.WithCI {
			return InitResult{}, errcode.New(errcode.ErrInvalidUsage, "--unpinned cannot be combined with --with-ci")
		}
		if strings.TrimSpace(opts.Version) != "" || strings.TrimSpace(opts.ChecksumsSHA256) != "" {
			return InitResult{}, errcode.New(errcode.ErrInvalidUsage, "--unpinned cannot be combined with --version or --checksums-sha256")
		}
		return initUnpinned(opts)
	}

	if strings.TrimSpace(opts.Version) == "" {
		return InitResult{}, errcode.New(errcode.ErrInvalidUsage, "init requires either --unpinned or --version <ver>")
	}
	if !opts.Plan && strings.TrimSpace(opts.ChecksumsSHA256) == "" {
		return InitResult{}, errcode.New(errcode.ErrInvalidUsage, "explicit --checksums-sha256 is required (run 'mdf init --plan --version <ver>' first to inspect candidate digest)")
	}

	// Pre-read full-path os.Lstat guard before any ReadFile, cache lookup, or HTTP request.
	if err := guardManagedRepoPaths(opts.RepoRoot); err != nil {
		return InitResult{}, err
	}

	cfg, err := config.LoadRepoConfig(opts.RepoRoot)
	if err != nil {
		return InitResult{}, err
	}
	thin, err := config.InspectThinEntry(opts.RepoRoot)
	if err != nil {
		return InitResult{}, err
	}

	hasExistingPinOrThin := cfg.MDFVersion != "" || cfg.MDFChecksumsSHA256 != "" || thin.Present()
	var existingPin Pin
	if hasExistingPinOrThin && !opts.Force {
		if symErr := config.ValidateSymmetricPin(cfg, thin); symErr != nil {
			return InitResult{}, symErr
		}
		if symRel, hasSym := hasAnyThinEntrySymlink(opts.RepoRoot); hasSym {
			return InitResult{}, errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("managed thin-entry %s is a symlink; run 'mdf upgrade' or 'mdf init --force' to repair", symRel))
		}
		var pErr error
		existingPin, pErr = ParsePin(cfg.MDFVersion, cfg.MDFChecksumsSHA256)
		if pErr != nil {
			return InitResult{}, pErr
		}
	} else if !hasExistingPinOrThin && !opts.Force {
		if err := checkUnmanagedInitConflicts(opts.RepoRoot, opts.WithCI); err != nil {
			return InitResult{}, err
		}
	}

	effectiveTrunk := cfg.Trunk
	if !cfg.Present && opts.Trunk != "" {
		effectiveTrunk = opts.Trunk
	}
	effectiveMergeMode := cfg.MergeMode
	if !cfg.Present && opts.MergeMode != "" {
		effectiveMergeMode = opts.MergeMode
	}

	var warnings []string
	if isGit, ok := repoBranchRefExists(opts.RepoRoot, effectiveTrunk); isGit && !ok {
		warnings = append(warnings, fmt.Sprintf("configured trunk branch %q not found in refs/heads/%s or refs/remotes/origin/%s; create or fetch the baseline branch before delivery", effectiveTrunk, effectiveTrunk, effectiveTrunk))
	}

	resolveAssets := opts.ResolveAssets
	if resolveAssets == nil {
		resolveAssets = ExportAssetsFromBinary
	}

	if opts.Plan {
		track, canonVer, candSum, err := resolveInitPlanCandidate(ctx, opts, hasExistingPinOrThin && !opts.Force, existingPin)
		if err != nil {
			return InitResult{}, err
		}

		// Same-version valid pinned repo without --force: idempotent --plan (including --with-ci).
		if hasExistingPinOrThin && !opts.Force {
			return planSamePinInit(ctx, opts, cfg, existingPin, track, canonVer, candSum, resolveAssets, warnings)
		}

		planned := []string{
			".agents/skills/mdf/SKILL.md",
			".agents/skills/mdf/agents/openai.yaml",
			".agents/skills/mdf/boot.ps1",
			".agents/skills/mdf/boot.sh",
			".gitignore",
			".mdf/config.yaml",
		}
		if opts.WithCI {
			planned = append(planned, ".github/workflows/mdf-ci.yml")
		}
		return InitResult{
			Mode:                     "plan",
			Applied:                  false,
			RequiresConfirmation:     true,
			Track:                    track,
			Version:                  canonVer,
			CandidateChecksumsSHA256: candSum,
			WithCI:                   opts.WithCI,
			PlannedFiles:             planned,
			Warnings:                 warnings,
		}, nil
	}

	pin, err := ParsePin(opts.Version, opts.ChecksumsSHA256)
	if err != nil {
		return InitResult{}, err
	}
	pin.RawVersion = pin.Version // canonical version in repo config & boot scripts

	if hasExistingPinOrThin && !opts.Force {
		if existingPin.Version != pin.Version || existingPin.ChecksumsSHA256 != pin.ChecksumsSHA256 {
			return InitResult{}, errcode.New(ErrAlreadyInitialized, fmt.Sprintf("repository is already pinned to %s; run 'mdf upgrade --version %s --checksums-sha256 %s' or pass --force", cfg.MDFVersion, pin.Version, pin.ChecksumsSHA256))
		}
	}

	// Activate target binary and extract target-version templates before any repo write.
	var capturedAssets *TargetAssets
	ensureOpts := EnsureOptions{
		CacheRoot:  opts.CacheRoot,
		HTTPClient: opts.HTTPClient,
		LookPath:   opts.LookPath,
		SelfCheck:  true,
	}
	if pin.Track == TrackRelease {
		ensureOpts.ReleaseBaseURL = defaultReleaseURL(pin.Version, opts.ReleaseBaseURL)
		ensureOpts.ResolveTargetDocs = func(ctx context.Context, verifiedBinPath string, _ Target) (SkillDocs, error) {
			a, err := resolveAssets(ctx, verifiedBinPath)
			if err != nil {
				return SkillDocs{}, err
			}
			capturedAssets = &a
			return SkillDocs{SkillMD: a.SkillMD, OpenAIYAML: a.OpenAIYAML}, nil
		}
	} else {
		ensureOpts.SourceRepo = defaultSourceRepo(opts.SourceRepo)
	}

	ensureRes, err := Ensure(ctx, pin, ensureOpts)
	if err != nil {
		return InitResult{}, err
	}

	var assets TargetAssets
	if capturedAssets != nil {
		assets = *capturedAssets
	} else {
		assets, err = resolveAssets(ctx, ensureRes.BinaryPath)
		if err != nil {
			return InitResult{}, err
		}
	}

	// Same-version pinned --with-ci without --force: refuse overwriting locally modified mdf-ci.yml before any repo write.
	if hasExistingPinOrThin && !opts.Force && opts.WithCI {
		ciPath := filepath.Join(opts.RepoRoot, ".github", "workflows", "mdf-ci.yml")
		if existingCI, rErr := os.ReadFile(ciPath); rErr == nil {
			if !bytes.Equal(existingCI, assets.CIHeadlessYML) {
				return InitResult{}, errcode.New(ErrAlreadyInitialized, "existing .github/workflows/mdf-ci.yml differs from managed template; pass --force to overwrite or use 'mdf upgrade --with-ci'")
			}
		} else if !errors.Is(rErr, os.ErrNotExist) {
			return InitResult{}, errcode.Wrap(errcode.ErrInternal, "read .github/workflows/mdf-ci.yml", rErr)
		}
	}

	ops, err := buildPinnedInitOps(opts.RepoRoot, cfg, pin, assets, effectiveTrunk, effectiveMergeMode, opts.WithCI)
	if err != nil {
		return InitResult{}, err
	}

	if len(cfg.Modules) == 0 {
		warnings = append(warnings, fmt.Sprintf("no modules configured in .mdf/config.yaml; add a runnable module before running verify, e.g.:\n%s", config.MinimalModulesYAMLHint))
	}

	pendingOps := filterPendingTxOps(opts.RepoRoot, ops)
	if len(pendingOps) == 0 && hasExistingPinOrThin {
		return InitResult{
			Mode:            "apply",
			Applied:         false,
			Noop:            true,
			Track:           pin.Track,
			Version:         pin.Version,
			ChecksumsSHA256: pin.ChecksumsSHA256,
			SlotDir:         ensureRes.SlotDir,
			WithCI:          opts.WithCI,
			Warnings:        warnings,
		}, nil
	}
	if len(pendingOps) == 0 {
		pendingOps = ops
	}

	rollback, err := commitFileTransaction(opts.RepoRoot, pendingOps, opts.txCommitHook)
	if err != nil {
		return InitResult{}, err
	}
	if err := verifyManagedThinEntryOnDisk(opts.RepoRoot, pin); err != nil {
		return InitResult{}, wrapRollbackError(err, rollback())
	}
	if opts.PostCommitCheck != nil {
		if err := opts.PostCommitCheck(opts.RepoRoot); err != nil {
			return InitResult{}, wrapRollbackError(err, rollback())
		}
	}

	written := make([]string, 0, len(pendingOps))
	for _, op := range pendingOps {
		written = append(written, op.RelPath)
	}
	return InitResult{
		Mode:            "apply",
		Applied:         true,
		Track:           pin.Track,
		Version:         pin.Version,
		ChecksumsSHA256: pin.ChecksumsSHA256,
		SlotDir:         ensureRes.SlotDir,
		WithCI:          opts.WithCI,
		WrittenFiles:    written,
		Warnings:        warnings,
	}, nil
}

func resolveInitPlanCandidate(ctx context.Context, opts InitOptions, enforceSamePin bool, existingPin Pin) (Track, string, string, error) {
	providedSum := strings.TrimSpace(opts.ChecksumsSHA256)
	if config.IsLowerHexLen(opts.Version, 40) {
		candSum := "source:" + opts.Version
		if providedSum != "" && providedSum != candSum {
			return "", "", "", errcode.New(ErrChecksumMismatch, fmt.Sprintf("provided --checksums-sha256 %s != candidate %s", providedSum, candSum))
		}
		if enforceSamePin && (existingPin.Version != opts.Version || existingPin.ChecksumsSHA256 != candSum) {
			return "", "", "", errcode.New(ErrAlreadyInitialized, fmt.Sprintf("repository is already pinned to %s; run 'mdf upgrade --version %s --checksums-sha256 %s' or pass --force", existingPin.Version, opts.Version, candSum))
		}
		return TrackSource, opts.Version, candSum, nil
	}

	canonVer, ok := config.ParseStrictSemVer(opts.Version)
	if !ok {
		return "", "", "", errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("invalid --version %q (expected strict SemVer 2.0 without +build or 40-char lowercase hex SHA)", opts.Version))
	}

	if enforceSamePin {
		if canonVer != existingPin.Version {
			return "", "", "", errcode.New(ErrAlreadyInitialized, fmt.Sprintf("repository is already pinned to %s; run 'mdf upgrade --version %s --checksums-sha256 <sum>' or pass --force", existingPin.Version, canonVer))
		}
		if providedSum != "" {
			if err := config.ValidatePinPairFormat(canonVer, providedSum); err != nil {
				return "", "", "", err
			}
			if providedSum != existingPin.ChecksumsSHA256 {
				return "", "", "", errcode.New(ErrAlreadyInitialized, fmt.Sprintf("repository is already pinned to %s (%s); run 'mdf upgrade --version %s --checksums-sha256 %s' or pass --force", existingPin.Version, existingPin.ChecksumsSHA256, canonVer, providedSum))
			}
			return TrackRelease, canonVer, providedSum, nil
		}
	}

	track, resolvedVer, candSum, err := resolveCandidateChecksums(ctx, opts.Version, opts.ReleaseBaseURL, opts.HTTPClient)
	if err != nil {
		return "", "", "", err
	}
	if providedSum != "" && providedSum != candSum {
		return "", "", "", errcode.New(ErrChecksumMismatch, fmt.Sprintf("provided --checksums-sha256 %s != fetched candidate %s", providedSum, candSum))
	}
	if enforceSamePin && (existingPin.Version != resolvedVer || existingPin.ChecksumsSHA256 != candSum) {
		return "", "", "", errcode.New(ErrAlreadyInitialized, fmt.Sprintf("repository is already pinned to %s; run 'mdf upgrade --version %s --checksums-sha256 %s' or pass --force", existingPin.Version, resolvedVer, candSum))
	}
	return track, resolvedVer, candSum, nil
}

func planSamePinInit(
	ctx context.Context,
	opts InitOptions,
	cfg config.RepoConfig,
	existingPin Pin,
	track Track,
	canonVer, candSum string,
	resolveAssets func(ctx context.Context, verifiedBinPath string) (TargetAssets, error),
	warnings []string,
) (InitResult, error) {
	effectiveTrunk := cfg.Trunk
	if !cfg.Present && opts.Trunk != "" {
		effectiveTrunk = opts.Trunk
	}
	effectiveMergeMode := cfg.MergeMode
	if !cfg.Present && opts.MergeMode != "" {
		effectiveMergeMode = opts.MergeMode
	}

	gitignorePath := filepath.Join(opts.RepoRoot, ".gitignore")
	var existingGI []byte
	if data, rErr := os.ReadFile(gitignorePath); rErr == nil {
		existingGI = data
	} else if !errors.Is(rErr, os.ErrNotExist) {
		return InitResult{}, errcode.Wrap(errcode.ErrInternal, "read .gitignore", rErr)
	}
	giNeedsUpdate := !fileMatchesModeAndBytes(gitignorePath, EnsureManagedGitignore(existingGI), 0o644)

	hotBinPath, isHot := findHealthyHotSlotBinary(opts.CacheRoot, existingPin)

	if opts.WithCI {
		ciRel := ".github/workflows/mdf-ci.yml"
		ciPath := filepath.Join(opts.RepoRoot, filepath.FromSlash(ciRel))
		existingCI, rErr := os.ReadFile(ciPath)
		if errors.Is(rErr, os.ErrNotExist) {
			planned := []string{ciRel}
			if giNeedsUpdate {
				planned = append([]string{".gitignore"}, planned...)
			}
			return InitResult{
				Mode:                     "plan",
				Applied:                  false,
				RequiresConfirmation:     true,
				Track:                    track,
				Version:                  canonVer,
				CandidateChecksumsSHA256: candSum,
				WithCI:                   true,
				PlannedFiles:             planned,
				PlannedActions:           map[string]string{ciRel: "create"},
				Warnings:                 warnings,
			}, nil
		}
		if rErr != nil {
			return InitResult{}, errcode.Wrap(errcode.ErrInternal, "read .github/workflows/mdf-ci.yml", rErr)
		}

		// mdf-ci.yml exists on disk: compare offline when hot slot is ready, otherwise defer without downloading.
		if isHot {
			assets, err := resolveAssets(ctx, hotBinPath)
			if err != nil {
				return InitResult{}, err
			}
			if !bytes.Equal(existingCI, assets.CIHeadlessYML) {
				return InitResult{}, errcode.New(ErrAlreadyInitialized, "existing .github/workflows/mdf-ci.yml differs from managed template; pass --force to overwrite or use 'mdf upgrade --with-ci'")
			}
			ops, err := buildPinnedInitOps(opts.RepoRoot, cfg, existingPin, assets, effectiveTrunk, effectiveMergeMode, true)
			if err != nil {
				return InitResult{}, err
			}
			pending := filterPendingTxOps(opts.RepoRoot, ops)
			if len(pending) == 0 {
				return InitResult{
					Mode:                     "plan",
					Applied:                  false,
					Noop:                     true,
					Track:                    track,
					Version:                  canonVer,
					CandidateChecksumsSHA256: candSum,
					WithCI:                   true,
					Warnings:                 warnings,
				}, nil
			}
			planned := make([]string, 0, len(pending))
			for _, op := range pending {
				planned = append(planned, op.RelPath)
			}
			return InitResult{
				Mode:                     "plan",
				Applied:                  false,
				RequiresConfirmation:     true,
				Track:                    track,
				Version:                  canonVer,
				CandidateChecksumsSHA256: candSum,
				WithCI:                   true,
				PlannedFiles:             planned,
				Warnings:                 warnings,
			}, nil
		}

		planned := []string{ciRel}
		if giNeedsUpdate {
			planned = append([]string{".gitignore"}, planned...)
		}
		warnings = append(warnings, "cache slot is not populated; actual apply will fetch the target binary and verify existing .github/workflows/mdf-ci.yml against the managed template")
		return InitResult{
			Mode:                     "plan",
			Applied:                  false,
			RequiresConfirmation:     true,
			Track:                    track,
			Version:                  canonVer,
			CandidateChecksumsSHA256: candSum,
			WithCI:                   true,
			PlannedFiles:             planned,
			PlannedActions:           map[string]string{ciRel: "verify_or_noop"},
			Warnings:                 warnings,
		}, nil
	}

	// Same-version plan without --with-ci.
	if isHot {
		assets, err := resolveAssets(ctx, hotBinPath)
		if err != nil {
			return InitResult{}, err
		}
		ops, err := buildPinnedInitOps(opts.RepoRoot, cfg, existingPin, assets, effectiveTrunk, effectiveMergeMode, false)
		if err != nil {
			return InitResult{}, err
		}
		pending := filterPendingTxOps(opts.RepoRoot, ops)
		if len(pending) == 0 {
			return InitResult{
				Mode:                     "plan",
				Applied:                  false,
				Noop:                     true,
				Track:                    track,
				Version:                  canonVer,
				CandidateChecksumsSHA256: candSum,
				Warnings:                 warnings,
			}, nil
		}
		planned := make([]string, 0, len(pending))
		for _, op := range pending {
			planned = append(planned, op.RelPath)
		}
		return InitResult{
			Mode:                     "plan",
			Applied:                  false,
			RequiresConfirmation:     true,
			Track:                    track,
			Version:                  canonVer,
			CandidateChecksumsSHA256: candSum,
			PlannedFiles:             planned,
			Warnings:                 warnings,
		}, nil
	}

	var planned []string
	if giNeedsUpdate {
		planned = append(planned, ".gitignore")
	}
	return InitResult{
		Mode:                     "plan",
		Applied:                  false,
		Noop:                     len(planned) == 0,
		RequiresConfirmation:     len(planned) > 0,
		Track:                    track,
		Version:                  canonVer,
		CandidateChecksumsSHA256: candSum,
		PlannedFiles:             planned,
		Warnings:                 warnings,
	}, nil
}

func buildPinnedInitOps(repoRoot string, cfg config.RepoConfig, pin Pin, assets TargetAssets, trunk, mergeMode string, withCI bool) ([]txFileOp, error) {
	bootSh, err := RenderBootSh(assets.BootShTemplate, pin)
	if err != nil {
		return nil, err
	}
	bootPs1, err := RenderBootPs1(assets.BootPs1Template, pin)
	if err != nil {
		return nil, err
	}

	cfgPath := filepath.Join(repoRoot, ".mdf", "config.yaml")
	var existingCfgBytes []byte
	if cfg.Present {
		existingCfgBytes, err = os.ReadFile(cfgPath)
		if err != nil {
			return nil, errcode.Wrap(errcode.ErrInternal, "read existing .mdf/config.yaml", err)
		}
	}
	cfgBytes, err := UpdateRepoConfigPin(existingCfgBytes, pin, trunk, mergeMode)
	if err != nil {
		return nil, err
	}

	gitignorePath := filepath.Join(repoRoot, ".gitignore")
	var existingGI []byte
	if data, rErr := os.ReadFile(gitignorePath); rErr == nil {
		existingGI = data
	} else if !errors.Is(rErr, os.ErrNotExist) {
		return nil, errcode.Wrap(errcode.ErrInternal, "read .gitignore", rErr)
	}
	giBytes := EnsureManagedGitignore(existingGI)

	ops := []txFileOp{
		{RelPath: ".mdf/config.yaml", Data: cfgBytes, Perm: 0o644},
		{RelPath: ".agents/skills/mdf/SKILL.md", Data: assets.SkillMD, Perm: 0o644},
		{RelPath: ".agents/skills/mdf/agents/openai.yaml", Data: assets.OpenAIYAML, Perm: 0o644},
		{RelPath: ".agents/skills/mdf/boot.sh", Data: bootSh, Perm: 0o755},
		{RelPath: ".agents/skills/mdf/boot.ps1", Data: bootPs1, Perm: 0o644},
		{RelPath: ".gitignore", Data: giBytes, Perm: 0o644},
	}
	if withCI {
		ops = append(ops, txFileOp{RelPath: ".github/workflows/mdf-ci.yml", Data: assets.CIHeadlessYML, Perm: 0o644})
	}
	return ops, nil
}

func initUnpinned(opts InitOptions) (InitResult, error) {
	if err := guardManagedRepoPaths(opts.RepoRoot); err != nil {
		return InitResult{}, err
	}

	cfg, err := config.LoadRepoConfig(opts.RepoRoot)
	if err != nil {
		return InitResult{}, err
	}
	thin, err := config.InspectThinEntry(opts.RepoRoot)
	if err != nil {
		return InitResult{}, err
	}
	// Never allow --unpinned (even with --force) on a repo that has any pin key or managed thin-entry file.
	if cfg.MDFVersion != "" || cfg.MDFChecksumsSHA256 != "" || thin.Present() || hasAnyManagedThinDoc(opts.RepoRoot) {
		return InitResult{}, errcode.New(ErrAlreadyInitialized, "repository already has mdf pin or managed thin-entry files; refusing --unpinned to avoid corrupting pinned state")
	}

	if opts.Trunk != "" {
		if err := config.ValidateBareBranchName(opts.Trunk); err != nil {
			return InitResult{}, err
		}
	}
	if opts.MergeMode != "" && opts.MergeMode != "pr" && opts.MergeMode != "local" {
		return InitResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("merge-mode must be 'pr' or 'local', got %q", opts.MergeMode))
	}

	cfgPath := filepath.Join(opts.RepoRoot, ".mdf", "config.yaml")
	var cfgBytes []byte
	effectiveTrunk := opts.Trunk
	if effectiveTrunk == "" {
		effectiveTrunk = cfg.Trunk
	}
	effectiveMergeMode := opts.MergeMode
	if effectiveMergeMode == "" {
		effectiveMergeMode = cfg.MergeMode
	}

	if cfg.Present {
		existingCfgBytes, rErr := os.ReadFile(cfgPath)
		if rErr != nil {
			return InitResult{}, errcode.Wrap(errcode.ErrInternal, "read existing .mdf/config.yaml", rErr)
		}
		hasTrunkKey := hasTopLevelYAMLKey(existingCfgBytes, "trunk")
		hasModeKey := hasTopLevelYAMLKey(existingCfgBytes, "merge_mode")
		if !opts.Force {
			if hasTrunkKey && opts.Trunk != "" && opts.Trunk != cfg.Trunk {
				return InitResult{}, errcode.New(ErrAlreadyInitialized, fmt.Sprintf("existing .mdf/config.yaml already sets trunk=%q; pass --force to change to %q", cfg.Trunk, opts.Trunk))
			}
			if hasModeKey && opts.MergeMode != "" && opts.MergeMode != cfg.MergeMode {
				return InitResult{}, errcode.New(ErrAlreadyInitialized, fmt.Sprintf("existing .mdf/config.yaml already sets merge_mode=%q; pass --force to change to %q", cfg.MergeMode, opts.MergeMode))
			}
		}
		wantTrunk := opts.Trunk
		if wantTrunk == "" && !hasTrunkKey {
			wantTrunk = cfg.Trunk
		}
		wantMode := opts.MergeMode
		if wantMode == "" && !hasModeKey {
			wantMode = cfg.MergeMode
		}
		if wantTrunk != "" || wantMode != "" {
			cfgBytes, err = UpdateRepoConfigDefaults(existingCfgBytes, wantTrunk, wantMode)
			if err != nil {
				return InitResult{}, err
			}
		} else {
			cfgBytes = existingCfgBytes
		}
	} else {
		cfgBytes, err = RenderUnpinnedRepoConfig(effectiveTrunk, effectiveMergeMode)
		if err != nil {
			return InitResult{}, err
		}
	}

	gitignorePath := filepath.Join(opts.RepoRoot, ".gitignore")
	var existingGI []byte
	if data, rErr := os.ReadFile(gitignorePath); rErr == nil {
		existingGI = data
	} else if !errors.Is(rErr, os.ErrNotExist) {
		return InitResult{}, errcode.Wrap(errcode.ErrInternal, "read .gitignore", rErr)
	}
	giBytes := EnsureManagedGitignore(existingGI)

	ops := []txFileOp{
		{RelPath: ".gitignore", Data: giBytes, Perm: 0o644},
		{RelPath: ".mdf/config.yaml", Data: cfgBytes, Perm: 0o644},
	}
	pendingOps := filterPendingTxOps(opts.RepoRoot, ops)

	var warnings []string
	if isGit, ok := repoBranchRefExists(opts.RepoRoot, effectiveTrunk); isGit && !ok {
		warnings = append(warnings, fmt.Sprintf("configured trunk branch %q not found in refs/heads/%s or refs/remotes/origin/%s; create or fetch the baseline branch before delivery", effectiveTrunk, effectiveTrunk, effectiveTrunk))
	}

	if opts.Plan {
		planned := make([]string, 0, len(pendingOps))
		for _, op := range pendingOps {
			planned = append(planned, op.RelPath)
		}
		return InitResult{
			Mode:         "plan",
			Unpinned:     true,
			Applied:      false,
			Noop:         len(planned) == 0,
			PlannedFiles: planned,
			Warnings:     warnings,
		}, nil
	}

	if len(cfg.Modules) == 0 {
		warnings = append(warnings, fmt.Sprintf("no modules configured in .mdf/config.yaml; add a runnable module before running verify, e.g.:\n%s", config.MinimalModulesYAMLHint))
	}

	if len(pendingOps) == 0 {
		return InitResult{
			Mode:     "apply",
			Unpinned: true,
			Applied:  false,
			Noop:     true,
			Warnings: warnings,
		}, nil
	}

	rollback, err := commitFileTransaction(opts.RepoRoot, pendingOps, opts.txCommitHook)
	if err != nil {
		return InitResult{}, err
	}
	if _, err := config.LoadRepoConfig(opts.RepoRoot); err != nil {
		return InitResult{}, wrapRollbackError(err, rollback())
	}

	written := make([]string, 0, len(pendingOps))
	for _, op := range pendingOps {
		written = append(written, op.RelPath)
	}
	return InitResult{
		Mode:         "apply",
		Unpinned:     true,
		Applied:      true,
		WrittenFiles: written,
		Warnings:     warnings,
	}, nil
}
