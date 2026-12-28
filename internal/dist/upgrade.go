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

// UpgradeOptions configures target repository version upgrade via Upgrade.
type UpgradeOptions struct {
	RepoRoot        string
	Plan            bool
	Track           Track
	Version         string
	ChecksumsSHA256 string
	WithCI          bool
	CacheRoot       string
	ReleaseBaseURL  string
	SourceRepo      string
	HTTPClient      *http.Client
	LookPath        func(string) (string, error)
	ResolveAssets   func(ctx context.Context, verifiedBinPath string) (TargetAssets, error)
	PostCommitCheck func(repoRoot string) error
	txCommitHook    func(idx int, relPath string) error
}

// UpgradeResult reports the outcome of Upgrade (plan preview, noop, or atomic upgrade).
type UpgradeResult struct {
	Mode                     string   `json:"mode"`
	Applied                  bool     `json:"applied"`
	Noop                     bool     `json:"noop,omitempty"`
	RequiresConfirmation     bool     `json:"requires_confirmation,omitempty"`
	PriorVersion             string   `json:"prior_version,omitempty"`
	PriorPinBroken           bool     `json:"prior_pin_broken,omitempty"`
	Track                    Track    `json:"track,omitempty"`
	Version                  string   `json:"version,omitempty"`
	ChecksumsSHA256          string   `json:"checksums_sha256,omitempty"`
	CandidateChecksumsSHA256 string   `json:"candidate_checksums_sha256,omitempty"`
	SlotDir                  string   `json:"slot_dir,omitempty"`
	WithCI                   bool     `json:"with_ci,omitempty"`
	CITemplateOutdated       bool     `json:"ci_template_outdated,omitempty"`
	PlannedFiles             []string `json:"planned_files,omitempty"`
	WrittenFiles             []string `json:"written_files,omitempty"`
	FollowupArgs             []string `json:"followup_args,omitempty"`
	FollowupCommand          string   `json:"followup_command,omitempty"`
	Warnings                 []string `json:"warnings,omitempty"`
}

// Upgrade upgrades a pinned (or half-broken pinned) target repository to a verified target version.
// It bypasses config.LoadEffective and calls LoadRepoConfig + InspectThinEntry directly so half-broken
// repositories can converge in a single trusted upgrade call. By default, existing .github/workflows/mdf-ci.yml
// is never modified unless opts.WithCI is true. Any commit or managed self-check failure atomically rolls back.
func Upgrade(ctx context.Context, opts UpgradeOptions) (UpgradeResult, error) {
	if strings.TrimSpace(opts.RepoRoot) == "" {
		return UpgradeResult{}, errcode.New(errcode.ErrInvalidUsage, "RepoRoot must be non-empty")
	}
	if !opts.Plan && strings.TrimSpace(opts.Version) == "" {
		return UpgradeResult{}, errcode.New(errcode.ErrInvalidUsage, "upgrade requires --version <ver> (run 'mdf upgrade --plan' first to resolve target)")
	}
	if !opts.Plan && strings.TrimSpace(opts.ChecksumsSHA256) == "" {
		return UpgradeResult{}, errcode.New(errcode.ErrInvalidUsage, "explicit --checksums-sha256 is required (run 'mdf upgrade --plan' first to inspect candidate digest)")
	}

	cfg, err := config.LoadRepoConfig(opts.RepoRoot)
	if err != nil {
		return UpgradeResult{}, err
	}
	thin, err := config.InspectThinEntry(opts.RepoRoot)
	if err != nil {
		return UpgradeResult{}, err
	}

	// Uninitialized check (S4): reject repos with neither config pin nor thin entry scripts.
	if cfg.MDFVersion == "" && cfg.MDFChecksumsSHA256 == "" && !thin.Present() {
		return UpgradeResult{}, errcode.New(errcode.ErrPinMismatch, "repository has no mdf pin or thin entry; run 'mdf init' first")
	}

	priorBroken := config.ValidateSymmetricPin(cfg, thin) != nil
	var warnings []string
	if priorBroken {
		warnings = append(warnings, "existing repository pin/thin-entry is inconsistent; applying upgrade will converge all managed files to the target version")
	}

	if opts.Plan {
		existingTrack, ambiguous := inferExistingTrack(cfg, thin)
		rawVer := strings.TrimSpace(opts.Version)
		explicitVerTrack := config.IsLowerHexLen(rawVer, 40)
		if !explicitVerTrack && rawVer != "" {
			_, explicitVerTrack = config.ParseStrictSemVer(rawVer)
		}
		if opts.Track == "" && !explicitVerTrack && ambiguous {
			return UpgradeResult{}, errcode.New(errcode.ErrPinMismatch, "cannot determine existing repository track (conflicting or invalid pin anchors); pass explicit --version <ver> or --source-repo <repo>")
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
			return UpgradeResult{}, err
		}
		if strings.TrimSpace(opts.ChecksumsSHA256) != "" && opts.ChecksumsSHA256 != candSum {
			return UpgradeResult{}, errcode.New(ErrChecksumMismatch, fmt.Sprintf("provided --checksums-sha256 %s != fetched candidate %s", opts.ChecksumsSHA256, candSum))
		}
		planned := []string{
			".agents/skills/mdf/SKILL.md",
			".agents/skills/mdf/agents/openai.yaml",
			".agents/skills/mdf/boot.sh",
			".mdf/config.yaml",
		}
		if opts.WithCI {
			planned = append(planned, ".github/workflows/mdf-ci.yml")
		}
		followupArgs := buildUpgradeFollowupArgs(opts, track, canonVer, candSum)
		return UpgradeResult{
			Mode:                     "plan",
			Applied:                  false,
			RequiresConfirmation:     true,
			PriorVersion:             cfg.MDFVersion,
			PriorPinBroken:           priorBroken,
			Track:                    track,
			Version:                  canonVer,
			CandidateChecksumsSHA256: candSum,
			WithCI:                   opts.WithCI,
			PlannedFiles:             planned,
			FollowupArgs:             followupArgs,
			FollowupCommand:          FormatFollowupCommand(followupArgs),
			Warnings:                 warnings,
		}, nil
	}

	pin, err := ParsePin(opts.Version, opts.ChecksumsSHA256)
	if err != nil {
		return UpgradeResult{}, err
	}
	if opts.Track != "" && opts.Track != pin.Track {
		return UpgradeResult{}, errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("explicit track %q does not match pin track %q", opts.Track, pin.Track))
	}
	pin.RawVersion = pin.Version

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
		return UpgradeResult{}, err
	}

	var assets TargetAssets
	if capturedAssets != nil {
		assets = *capturedAssets
	} else {
		assets, err = resolveAssets(ctx, ensureRes.BinaryPath)
		if err != nil {
			return UpgradeResult{}, err
		}
	}

	bootSh, err := RenderBootSh(assets.BootShTemplate, pin)
	if err != nil {
		return UpgradeResult{}, err
	}

	cfgPath := filepath.Join(opts.RepoRoot, ".mdf", "config.yaml")
	var existingCfgBytes []byte
	if cfg.Present {
		existingCfgBytes, err = os.ReadFile(cfgPath)
		if err != nil {
			return UpgradeResult{}, errcode.Wrap(errcode.ErrInternal, "read existing .mdf/config.yaml", err)
		}
	}
	cfgBytes, err := UpdateRepoConfigPin(existingCfgBytes, pin, cfg.Trunk, cfg.MergeMode)
	if err != nil {
		return UpgradeResult{}, err
	}

	ops := []txFileOp{
		{RelPath: ".mdf/config.yaml", Data: cfgBytes, Perm: 0o644},
		{RelPath: ".agents/skills/mdf/SKILL.md", Data: assets.SkillMD, Perm: 0o644},
		{RelPath: ".agents/skills/mdf/agents/openai.yaml", Data: assets.OpenAIYAML, Perm: 0o644},
		{RelPath: ".agents/skills/mdf/boot.sh", Data: bootSh, Perm: 0o755},
	}

	ciPath := filepath.Join(opts.RepoRoot, ".github", "workflows", "mdf-ci.yml")
	ciOutdated := false
	if opts.WithCI {
		ops = append(ops, txFileOp{RelPath: ".github/workflows/mdf-ci.yml", Data: assets.CIHeadlessYML, Perm: 0o644})
	} else {
		if existingCI, rErr := os.ReadFile(ciPath); rErr == nil {
			if !bytes.Equal(existingCI, assets.CIHeadlessYML) {
				ciOutdated = true
				warnings = append(warnings, "existing .github/workflows/mdf-ci.yml differs from target template (preserved by default so pure upgrade stays within < 20ms check; pass --with-ci to update)")
			}
		} else if !errors.Is(rErr, os.ErrNotExist) {
			return UpgradeResult{}, errcode.Wrap(errcode.ErrInternal, "read existing .github/workflows/mdf-ci.yml", rErr)
		}
	}

	allMatch := !priorBroken
	if allMatch {
		for _, op := range ops {
			if !FileMatchesBytes(filepath.Join(opts.RepoRoot, filepath.FromSlash(op.RelPath)), op.Data) {
				allMatch = false
				break
			}
		}
	}
	if allMatch {
		return UpgradeResult{
			Mode:               "apply",
			Applied:            false,
			Noop:               true,
			PriorVersion:       cfg.MDFVersion,
			Track:              pin.Track,
			Version:            pin.Version,
			ChecksumsSHA256:    pin.ChecksumsSHA256,
			SlotDir:            ensureRes.SlotDir,
			WithCI:             opts.WithCI,
			CITemplateOutdated: ciOutdated,
			Warnings:           warnings,
		}, nil
	}

	rollback, err := commitFileTransaction(opts.RepoRoot, ops, opts.txCommitHook)
	if err != nil {
		return UpgradeResult{}, err
	}
	if err := verifyManagedThinEntryOnDisk(opts.RepoRoot, pin); err != nil {
		rollback()
		return UpgradeResult{}, err
	}
	if opts.PostCommitCheck != nil {
		if err := opts.PostCommitCheck(opts.RepoRoot); err != nil {
			rollback()
			return UpgradeResult{}, err
		}
	}

	written := make([]string, 0, len(ops))
	for _, op := range ops {
		written = append(written, op.RelPath)
	}
	return UpgradeResult{
		Mode:               "apply",
		Applied:            true,
		PriorVersion:       cfg.MDFVersion,
		PriorPinBroken:     priorBroken,
		Track:              pin.Track,
		Version:            pin.Version,
		ChecksumsSHA256:    pin.ChecksumsSHA256,
		SlotDir:            ensureRes.SlotDir,
		WithCI:             opts.WithCI,
		CITemplateOutdated: ciOutdated,
		WrittenFiles:       written,
		Warnings:           warnings,
	}, nil
}
