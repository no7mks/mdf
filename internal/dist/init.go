package dist

import (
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
	Track           Track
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
	Mode                     string   `json:"mode"`
	Unpinned                 bool     `json:"unpinned,omitempty"`
	Applied                  bool     `json:"applied"`
	Noop                     bool     `json:"noop,omitempty"`
	RequiresConfirmation     bool     `json:"requires_confirmation,omitempty"`
	Track                    Track    `json:"track,omitempty"`
	Version                  string   `json:"version,omitempty"`
	ChecksumsSHA256          string   `json:"checksums_sha256,omitempty"`
	CandidateChecksumsSHA256 string   `json:"candidate_checksums_sha256,omitempty"`
	SlotDir                  string   `json:"slot_dir,omitempty"`
	WithCI                   bool     `json:"with_ci,omitempty"`
	PlannedFiles             []string `json:"planned_files,omitempty"`
	WrittenFiles             []string `json:"written_files,omitempty"`
	FollowupArgs             []string `json:"followup_args,omitempty"`
	FollowupCommand          string   `json:"followup_command,omitempty"`
	Warnings                 []string `json:"warnings,omitempty"`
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
		if opts.Track != "" {
			return InitResult{}, errcode.New(errcode.ErrInvalidUsage, "--unpinned cannot be combined with explicit source/release track selection")
		}
		if strings.TrimSpace(opts.Version) != "" || strings.TrimSpace(opts.ChecksumsSHA256) != "" {
			return InitResult{}, errcode.New(errcode.ErrInvalidUsage, "--unpinned cannot be combined with --version or --checksums-sha256")
		}
		return initUnpinned(opts)
	}

	if !opts.Plan && strings.TrimSpace(opts.Version) == "" {
		return InitResult{}, errcode.New(errcode.ErrInvalidUsage, "init requires either --unpinned or --version <ver> (run 'mdf init --plan' to resolve a target)")
	}
	if !opts.Plan && strings.TrimSpace(opts.ChecksumsSHA256) == "" {
		return InitResult{}, errcode.New(errcode.ErrInvalidUsage, "explicit --checksums-sha256 is required (run 'mdf init --plan' first to inspect candidate digest)")
	}

	cfg, err := config.LoadRepoConfig(opts.RepoRoot)
	if err != nil {
		return InitResult{}, err
	}
	thin, err := config.InspectThinEntry(opts.RepoRoot)
	if err != nil {
		return InitResult{}, err
	}

	if opts.Plan {
		existingTrack, ambiguous := inferExistingTrack(cfg, thin)
		if ambiguous {
			existingTrack = ""
		}
		track, canonVer, candSum, err := resolvePlanTarget(ctx, planTargetOptions{
			Track:          opts.Track,
			DefaultTrack:   existingTrack,
			Version:        opts.Version,
			ReleaseBaseURL: opts.ReleaseBaseURL,
			SourceRepo:     opts.SourceRepo,
			HTTPClient:     opts.HTTPClient,
			LookPath:       opts.LookPath,
		})
		if err != nil {
			return InitResult{}, err
		}
		if strings.TrimSpace(opts.ChecksumsSHA256) != "" && opts.ChecksumsSHA256 != candSum {
			return InitResult{}, errcode.New(ErrChecksumMismatch, fmt.Sprintf("provided --checksums-sha256 %s != fetched candidate %s", opts.ChecksumsSHA256, candSum))
		}
		planned := []string{
			".agents/skills/mdf/SKILL.md",
			".agents/skills/mdf/agents/openai.yaml",
			".agents/skills/mdf/boot.sh",
			".gitignore",
			".mdf/config.yaml",
		}
		if opts.WithCI {
			planned = append(planned, ".github/workflows/mdf-ci.yml")
		}
		followupArgs := buildInitFollowupArgs(opts, track, canonVer, candSum)
		return InitResult{
			Mode:                     "plan",
			Applied:                  false,
			RequiresConfirmation:     true,
			Track:                    track,
			Version:                  canonVer,
			CandidateChecksumsSHA256: candSum,
			WithCI:                   opts.WithCI,
			PlannedFiles:             planned,
			FollowupArgs:             followupArgs,
			FollowupCommand:          FormatFollowupCommand(followupArgs),
		}, nil
	}

	pin, err := ParsePin(opts.Version, opts.ChecksumsSHA256)
	if err != nil {
		return InitResult{}, err
	}
	if opts.Track != "" && opts.Track != pin.Track {
		return InitResult{}, errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("explicit track %q does not match pin track %q", opts.Track, pin.Track))
	}
	pin.RawVersion = pin.Version // canonical version in repo config & boot scripts

	// Conflict check before touching cache or disk.
	hasExistingPinOrThin := cfg.MDFVersion != "" || cfg.MDFChecksumsSHA256 != "" || thin.Present()
	if hasExistingPinOrThin && !opts.Force {
		if symErr := config.ValidateSymmetricPin(cfg, thin); symErr != nil {
			return InitResult{}, symErr
		}
		existingPin, pErr := ParsePin(cfg.MDFVersion, cfg.MDFChecksumsSHA256)
		if pErr != nil || existingPin.Version != pin.Version || existingPin.ChecksumsSHA256 != pin.ChecksumsSHA256 {
			return InitResult{}, errcode.New(ErrAlreadyInitialized, fmt.Sprintf("repository is already pinned to %s; use 'mdf upgrade' to change version or pass --force", cfg.MDFVersion))
		}
	}

	// Activate target binary and extract target-version templates before any repo write.
	resolveAssets := opts.ResolveAssets
	if resolveAssets == nil {
		resolveAssets = ExportAssetsFromBinary
	}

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

	bootSh, err := RenderBootSh(assets.BootShTemplate, pin)
	if err != nil {
		return InitResult{}, err
	}

	cfgPath := filepath.Join(opts.RepoRoot, ".mdf", "config.yaml")
	var existingCfgBytes []byte
	if cfg.Present {
		existingCfgBytes, err = os.ReadFile(cfgPath)
		if err != nil {
			return InitResult{}, errcode.Wrap(errcode.ErrInternal, "read existing .mdf/config.yaml", err)
		}
	}
	trunk := opts.Trunk
	if trunk == "" {
		trunk = cfg.Trunk
	}
	mergeMode := opts.MergeMode
	if mergeMode == "" {
		mergeMode = cfg.MergeMode
	}
	cfgBytes, err := UpdateRepoConfigPin(existingCfgBytes, pin, trunk, mergeMode)
	if err != nil {
		return InitResult{}, err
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
		{RelPath: ".mdf/config.yaml", Data: cfgBytes, Perm: 0o644},
		{RelPath: ".agents/skills/mdf/SKILL.md", Data: assets.SkillMD, Perm: 0o644},
		{RelPath: ".agents/skills/mdf/agents/openai.yaml", Data: assets.OpenAIYAML, Perm: 0o644},
		{RelPath: ".agents/skills/mdf/boot.sh", Data: bootSh, Perm: 0o755},
		{RelPath: ".gitignore", Data: giBytes, Perm: 0o644},
	}
	if opts.WithCI {
		ops = append(ops, txFileOp{RelPath: ".github/workflows/mdf-ci.yml", Data: assets.CIHeadlessYML, Perm: 0o644})
	}

	allMatch := true
	for _, op := range ops {
		if !FileMatchesBytes(filepath.Join(opts.RepoRoot, filepath.FromSlash(op.RelPath)), op.Data) {
			allMatch = false
			break
		}
	}
	if allMatch && hasExistingPinOrThin {
		return InitResult{
			Mode:            "apply",
			Applied:         false,
			Noop:            true,
			Track:           pin.Track,
			Version:         pin.Version,
			ChecksumsSHA256: pin.ChecksumsSHA256,
			SlotDir:         ensureRes.SlotDir,
			WithCI:          opts.WithCI,
		}, nil
	}

	rollback, err := commitFileTransaction(opts.RepoRoot, ops, opts.txCommitHook)
	if err != nil {
		return InitResult{}, err
	}
	if err := verifyManagedThinEntryOnDisk(opts.RepoRoot, pin); err != nil {
		rollback()
		return InitResult{}, err
	}
	if opts.PostCommitCheck != nil {
		if err := opts.PostCommitCheck(opts.RepoRoot); err != nil {
			rollback()
			return InitResult{}, err
		}
	}

	written := make([]string, 0, len(ops))
	for _, op := range ops {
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
	}, nil
}

func initUnpinned(opts InitOptions) (InitResult, error) {
	cfg, err := config.LoadRepoConfig(opts.RepoRoot)
	if err != nil {
		return InitResult{}, err
	}
	thin, err := config.InspectThinEntry(opts.RepoRoot)
	if err != nil {
		return InitResult{}, err
	}
	if cfg.MDFVersion != "" || cfg.MDFChecksumsSHA256 != "" || thin.Present() {
		return InitResult{}, errcode.New(ErrAlreadyInitialized, "repository already has pin or thin entry; --unpinned does not overwrite config or remove thin entry (use 'mdf upgrade' to change pin, or remove pin keys from .mdf/config.yaml and .agents/skills/mdf/ manually first)")
	}

	trunk := opts.Trunk
	if trunk == "" {
		trunk = cfg.Trunk
	}
	mergeMode := opts.MergeMode
	if mergeMode == "" {
		mergeMode = cfg.MergeMode
	}
	cfgBytes, err := RenderUnpinnedRepoConfig(trunk, mergeMode)
	if err != nil {
		return InitResult{}, err
	}

	gitignorePath := filepath.Join(opts.RepoRoot, ".gitignore")
	var existingGI []byte
	if data, rErr := os.ReadFile(gitignorePath); rErr == nil {
		existingGI = data
	} else if !errors.Is(rErr, os.ErrNotExist) {
		return InitResult{}, errcode.Wrap(errcode.ErrInternal, "read .gitignore", rErr)
	}
	giBytes := EnsureManagedGitignore(existingGI)

	var ops []txFileOp
	if !FileMatchesBytes(gitignorePath, giBytes) {
		ops = append(ops, txFileOp{RelPath: ".gitignore", Data: giBytes, Perm: 0o644})
	}
	if !cfg.Present {
		ops = append(ops, txFileOp{RelPath: ".mdf/config.yaml", Data: cfgBytes, Perm: 0o644})
	}

	if opts.Plan {
		planned := make([]string, 0, len(ops))
		for _, op := range ops {
			planned = append(planned, op.RelPath)
		}
		res := InitResult{
			Mode:         "plan",
			Unpinned:     true,
			Applied:      false,
			Noop:         len(planned) == 0,
			PlannedFiles: planned,
		}
		if len(planned) > 0 {
			followupArgs := buildInitFollowupArgs(opts, "", "", "")
			res.FollowupArgs = followupArgs
			res.FollowupCommand = FormatFollowupCommand(followupArgs)
		}
		return res, nil
	}

	if len(ops) == 0 {
		return InitResult{
			Mode:     "apply",
			Unpinned: true,
			Applied:  false,
			Noop:     true,
		}, nil
	}

	rollback, err := commitFileTransaction(opts.RepoRoot, ops, opts.txCommitHook)
	if err != nil {
		return InitResult{}, err
	}
	if _, err := config.LoadRepoConfig(opts.RepoRoot); err != nil {
		rollback()
		return InitResult{}, err
	}

	written := make([]string, 0, len(ops))
	for _, op := range ops {
		written = append(written, op.RelPath)
	}
	return InitResult{
		Mode:         "apply",
		Unpinned:     true,
		Applied:      true,
		WrittenFiles: written,
	}, nil
}
