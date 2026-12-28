package worktree

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/store"
)

// DeliveryMeta is the minimal delivery identity recorded in `<common-dir>/mdf/deliveries/<slug>.json`'s "worktree" section.
type DeliveryMeta struct {
	Slug         string `json:"slug"`
	Branch       string `json:"branch"`
	TargetRef    string `json:"target_ref"`
	BaseOID      string `json:"base_oid"`
	WorktreePath string `json:"worktree_path"`
	IssueRef     string `json:"issue_ref,omitempty"`
	CreatedByMDF bool   `json:"created_by_mdf"`
}

const worktreeOwnershipFile = "mdf-worktree.json"

type worktreeOwnership struct {
	Slug         string `json:"slug"`
	Branch       string `json:"branch"`
	WorktreePath string `json:"worktree_path"`
	CreatedByMDF bool   `json:"created_by_mdf"`
}

func writeWorktreeOwnership(gitDir string, own worktreeOwnership) error {
	payload, err := json.Marshal(own)
	if err != nil {
		return errcode.Wrap(errcode.ErrInternal, "marshal worktree ownership", err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, worktreeOwnershipFile), append(payload, '\n'), 0o644); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write worktree ownership", err)
	}
	return nil
}

// StartOptions configures `mdf start <branch> [--from <ref>] [--issue <ref>]`.
type StartOptions struct {
	WorkDir  string
	Branch   string
	FromRef  string
	IssueRef string
	Runner   gitprobe.GitRunner
}

// StartResult reports the created delivery branch, sibling worktree path, and metadata.
type StartResult struct {
	Slug               string `json:"slug"`
	Branch             string `json:"branch"`
	TargetRef          string `json:"target_ref"`
	BaseOID            string `json:"base_oid"`
	SourceWorktreePath string `json:"source_worktree_path,omitempty"`
	WorktreePath       string `json:"worktree_path"`
	CommonDir          string `json:"common_dir"`
	IssueRef           string `json:"issue_ref,omitempty"`
	StorePath          string `json:"store_path"`
	StoreRebuilt       bool   `json:"store_rebuilt,omitempty"`
}

// ToOptions configures `mdf to <target>`.
type ToOptions struct {
	WorkDir string
	Target  string
	Runner  gitprobe.GitRunner
}

// ToResult reports the resolved or created worktree target.
type ToResult struct {
	Target            string           `json:"target"`
	Branch            string           `json:"branch,omitempty"`
	BranchKind        scope.BranchKind `json:"branch_kind"`
	HeadOID           string           `json:"head_oid"`
	WorktreePath      string           `json:"worktree_path"`
	CommonDir         string           `json:"common_dir"`
	Detached          bool             `json:"detached"`
	Created           bool             `json:"created"`
	DetachedRecovered bool             `json:"detached_recovered,omitempty"`
}

func validateNameArg(label, val string) error {
	if val == "" || strings.TrimSpace(val) != val {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("%s must not be empty or whitespace-padded", label))
	}
	if strings.HasPrefix(val, "-") {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("%s %q must not start with '-'", label, val))
	}
	for i := 0; i < len(val); i++ {
		if val[i] <= 0x20 || val[i] == 0x7f {
			return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("%s %q contains whitespace or control characters", label, val))
		}
	}
	return nil
}

func refExists(r gitprobe.GitRunner, commonDir, fullRef string) (bool, error) {
	res, err := r.Run(commonDir, nil, "--no-optional-locks", "show-ref", "--verify", "--quiet", fullRef)
	if err != nil {
		return false, err
	}
	return res.ExitCode == 0, nil
}

func resolveCommitOID(r gitprobe.GitRunner, dir, ref string) (string, error) {
	res, err := r.Run(dir, nil, "--no-optional-locks", "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	oid := strings.TrimSpace(string(res.Stdout))
	if res.ExitCode != 0 || oid == "" {
		return "", errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("commit ref %q not found", ref))
	}
	return oid, nil
}

func resolveStartTargetRef(r gitprobe.GitRunner, commonDir, fromRef, trunk string) (string, error) {
	if fromRef == "" || fromRef == trunk {
		return trunk, nil
	}
	type refCandidate struct {
		fullRef string
		branch  string
	}
	var cands []refCandidate
	switch {
	case strings.HasPrefix(fromRef, "refs/heads/"):
		cands = append(cands, refCandidate{fullRef: fromRef, branch: strings.TrimPrefix(fromRef, "refs/heads/")})
	case strings.HasPrefix(fromRef, "refs/remotes/origin/"):
		if b := strings.TrimPrefix(fromRef, "refs/remotes/origin/"); b != "HEAD" {
			cands = append(cands, refCandidate{fullRef: fromRef, branch: b})
		}
	default:
		cands = append(cands, refCandidate{fullRef: "refs/heads/" + fromRef, branch: fromRef})
		if b, ok := strings.CutPrefix(fromRef, "origin/"); ok && b != "HEAD" {
			cands = append(cands, refCandidate{fullRef: "refs/remotes/origin/" + b, branch: b})
		}
	}
	for _, c := range cands {
		exists, err := refExists(r, commonDir, c.fullRef)
		if err != nil {
			return "", err
		}
		if exists {
			return c.branch, nil
		}
	}
	return trunk, nil
}

// PreflightStart validates branch ref format, protection rules, worktree path, and slug collisions
// strictly read-only (zero .git or filesystem writes).
func PreflightStart(workDir, branch string, runner gitprobe.GitRunner) (Topology, error) {
	if err := validateNameArg("branch", branch); err != nil {
		return Topology{}, err
	}
	topo, _, _, _, _, err := preflightStartCore(workDir, branch, defaultRunner(runner))
	return topo, err
}

func preflightStartCore(workDir, branch string, r gitprobe.GitRunner) (Topology, config.EffectiveConfig, string, string, *store.Store, error) {
	topo, err := ResolveTopology(workDir, r)
	if err != nil {
		return Topology{}, config.EffectiveConfig{}, "", "", nil, err
	}
	chkRes, err := r.Run(topo.CommonDir, nil, "--no-optional-locks", "check-ref-format", "--branch", branch)
	if err != nil {
		return Topology{}, config.EffectiveConfig{}, "", "", nil, err
	}
	if chkRes.ExitCode != 0 {
		return Topology{}, config.EffectiveConfig{}, "", "", nil, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid git branch name %q", branch))
	}
	eff, err := loadEffectiveForTopology(topo, config.Overrides{}, r)
	if err != nil {
		return Topology{}, config.EffectiveConfig{}, "", "", nil, err
	}
	slug, err := DeriveSlug(branch)
	if err != nil {
		return Topology{}, config.EffectiveConfig{}, "", "", nil, err
	}
	if scope.ClassifyBranch(branch, false, false, "", eff.Repo) == scope.BranchPermanent || strings.EqualFold(slug, "deploy") {
		return Topology{}, config.EffectiveConfig{}, "", "", nil, errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot start protected or reserved branch/slot %q", branch))
	}
	exists, err := refExists(r, topo.CommonDir, "refs/heads/"+branch)
	if err != nil {
		return Topology{}, config.EffectiveConfig{}, "", "", nil, err
	}
	if exists {
		return Topology{}, config.EffectiveConfig{}, "", "", nil, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("branch %q already exists; use 'mdf to %s'", branch, branch))
	}
	wtPath := CanonicalPath(filepath.Join(topo.WorktreesDir, slug))
	if _, statErr := os.Lstat(wtPath); statErr == nil {
		return Topology{}, config.EffectiveConfig{}, "", "", nil, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("worktree path %q already exists", wtPath))
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return Topology{}, config.EffectiveConfig{}, "", "", nil, errcode.Wrap(errcode.ErrInternal, "stat target worktree path", statErr)
	}
	for _, wt := range topo.Worktrees {
		if CanonicalPath(wt.Path) == wtPath {
			if wt.Prunable {
				return Topology{}, config.EffectiveConfig{}, "", "", nil, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("stale prunable worktree record at %q; run 'git worktree prune' first", wtPath))
			}
			return Topology{}, config.EffectiveConfig{}, "", "", nil, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("worktree path %q is already registered", wtPath))
		}
	}
	st, err := store.Open(topo.CommonDir, slug)
	if err != nil {
		return Topology{}, config.EffectiveConfig{}, "", "", nil, err
	}
	if rawSec, secExists, corrupted, readErr := st.ReadSection("worktree"); readErr != nil {
		return Topology{}, config.EffectiveConfig{}, "", "", nil, readErr
	} else if secExists && !corrupted {
		var prev DeliveryMeta
		if json.Unmarshal(rawSec, &prev) == nil && prev.Branch != "" && prev.Branch != branch {
			otherAlive, err := refExists(r, topo.CommonDir, "refs/heads/"+prev.Branch)
			if err != nil {
				return Topology{}, config.EffectiveConfig{}, "", "", nil, err
			}
			if otherAlive {
				return Topology{}, config.EffectiveConfig{}, "", "", nil, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("slug %q collides with existing branch %q", slug, prev.Branch))
			}
		}
	}
	return topo, eff, slug, wtPath, st, nil
}

// Start creates a new delivery branch and sibling `<repo>-worktrees/<slug>` worktree
// from the target baseline (default trunk or `--from`), recording minimal delivery metadata.
func Start(opts StartOptions) (StartResult, error) {
	if err := validateNameArg("branch", opts.Branch); err != nil {
		return StartResult{}, err
	}
	if opts.FromRef != "" {
		if err := config.ValidateTargetRef(opts.FromRef); err != nil {
			return StartResult{}, err
		}
	}

	r := defaultRunner(opts.Runner)
	topo, eff, slug, wtPath, st, err := preflightStartCore(opts.WorkDir, opts.Branch, r)
	if err != nil {
		return StartResult{}, err
	}

	startRef := eff.Repo.Trunk
	if opts.FromRef != "" {
		startRef = opts.FromRef
	}
	baseOID, err := resolveCommitOID(r, topo.CommonDir, startRef)
	if err != nil {
		return StartResult{}, err
	}
	targetRef, err := resolveStartTargetRef(r, topo.CommonDir, opts.FromRef, eff.Repo.Trunk)
	if err != nil {
		return StartResult{}, err
	}

	// Create branch and sibling worktree (git creates parent dir automatically).
	addRes, err := r.Run(topo.CommonDir, nil, "worktree", "add", "-b", opts.Branch, "--", wtPath, baseOID)
	if err != nil {
		return StartResult{}, err
	}
	if addRes.ExitCode != 0 {
		return StartResult{}, classifyGitErr("git worktree add", addRes)
	}

	newRepo, err := gitprobe.DiscoverRepo(wtPath)
	if err != nil {
		return StartResult{}, err
	}
	if CanonicalPath(newRepo.CommonDir) != topo.CommonDir {
		return StartResult{}, errcode.New(errcode.ErrInternal, fmt.Sprintf("created worktree common-dir %q does not match %q", newRepo.CommonDir, topo.CommonDir))
	}

	meta := DeliveryMeta{
		Slug:         slug,
		Branch:       opts.Branch,
		TargetRef:    targetRef,
		BaseOID:      baseOID,
		WorktreePath: wtPath,
		IssueRef:     strings.TrimSpace(opts.IssueRef),
		CreatedByMDF: true,
	}
	if err := writeWorktreeOwnership(newRepo.GitDir, worktreeOwnership{
		Slug:         slug,
		Branch:       opts.Branch,
		WorktreePath: wtPath,
		CreatedByMDF: true,
	}); err != nil {
		return StartResult{}, err
	}
	rebuilt, err := st.UpdateSection("worktree", func(json.RawMessage, bool) (json.RawMessage, error) {
		return json.Marshal(meta)
	})
	if err != nil {
		return StartResult{}, err
	}

	srcWT := topo.CurrentRoot
	if srcWT == "" && !topo.MainIsBare {
		srcWT = topo.MainRoot
	}
	return StartResult{
		Slug:               slug,
		Branch:             opts.Branch,
		TargetRef:          targetRef,
		BaseOID:            baseOID,
		SourceWorktreePath: CanonicalPath(srcWT),
		WorktreePath:       wtPath,
		CommonDir:          topo.CommonDir,
		IssueRef:           meta.IssueRef,
		StorePath:          st.Path(),
		StoreRebuilt:       rebuilt,
	}, nil
}

// BuildPostStartHint inspects the newly created worktree's .mdf/config.yaml and returns
// a passive post_start dispatch hint when hooks.post_start is configured.
// Core never reads/copies private files or executes rules.
func BuildPostStartHint(res StartResult) (*dispatch.Hint, []string) {
	cfg, err := config.LoadRepoConfig(res.WorktreePath)
	if err != nil {
		return nil, []string{fmt.Sprintf("post_start hook check skipped: %v", err)}
	}
	rulePath := cfg.Hooks.PostStart
	if rulePath == "" {
		return nil, nil
	}
	var warnings []string
	srcWT := CanonicalPath(res.SourceWorktreePath)
	wtPath := CanonicalPath(res.WorktreePath)
	if srcWT == "" {
		warnings = append(warnings, "post_start rule configured but source worktree is unavailable (bare repository)")
	}
	fullRule := filepath.Join(wtPath, filepath.FromSlash(rulePath))
	if fi, statErr := os.Lstat(fullRule); statErr != nil {
		warnings = append(warnings, fmt.Sprintf("post_start rule %q is missing in %s", rulePath, wtPath))
	} else if !fi.Mode().IsRegular() {
		warnings = append(warnings, fmt.Sprintf("post_start rule %q is not a regular file in %s", rulePath, wtPath))
	}
	return &dispatch.Hint{
		Role:           "post_start",
		Scope:          []string{wtPath},
		Rules:          []string{rulePath},
		SourceWorktree: srcWT,
		WorktreePath:   wtPath,
		ReadOnly:       false,
		DisclosureRule: "Read and follow the post_start rule in the host agent; Core does not read or copy private files or execute rules; if handling fails, keep the created worktree for retry.",
	}, warnings
}

// To locates and reuses an existing branch/worktree (creating a sibling worktree if an
// existing local branch lacks one, never creating a new branch). Built-in target "deploy"
// manages the persistent detached HEAD worktree without drifting HEAD or touching private files.
func To(opts ToOptions) (ToResult, error) {
	if err := validateNameArg("target", opts.Target); err != nil {
		return ToResult{}, err
	}
	r := defaultRunner(opts.Runner)
	topo, err := ResolveTopology(opts.WorkDir, r)
	if err != nil {
		return ToResult{}, err
	}
	eff, err := loadEffectiveForTopology(topo, config.Overrides{}, r)
	if err != nil {
		return ToResult{}, err
	}

	if opts.Target == "deploy" {
		return toDeploy(topo, eff, r)
	}
	return toNormal(topo, eff, opts.Target, r)
}

func toDeploy(topo Topology, eff config.EffectiveConfig, r gitprobe.GitRunner) (ToResult, error) {
	deployPath := CanonicalPath(filepath.Join(topo.WorktreesDir, "deploy"))

	var reg *WorktreeEntry
	for i := range topo.Worktrees {
		if CanonicalPath(topo.Worktrees[i].Path) == deployPath {
			reg = &topo.Worktrees[i]
			break
		}
	}

	_, statErr := os.Lstat(deployPath)
	diskExists := statErr == nil
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return ToResult{}, errcode.Wrap(errcode.ErrInternal, "stat deploy worktree path", statErr)
	}

	if reg != nil {
		if reg.Prunable || !diskExists {
			return ToResult{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("stale prunable deploy worktree record at %q; run 'git worktree prune' and retry", deployPath))
		}
		if reg.Detached {
			// Idempotent persistent re-entry: zero git write, zero drift, private files untouched.
			return ToResult{
				Target:       "deploy",
				BranchKind:   scope.BranchDeploy,
				HeadOID:      reg.HeadOID,
				WorktreePath: deployPath,
				CommonDir:    topo.CommonDir,
				Detached:     true,
				Created:      false,
			}, nil
		}

		// Registered deploy worktree accidentally on a named branch: recover in-place at current HEAD only if clean & non-unborn.
		if reg.HeadOID == "" || isZeroOID(reg.HeadOID) {
			return ToResult{}, errcode.New(errcode.ErrWorktreeUnclean, "deploy worktree is on an unborn branch; resolve manually before running 'mdf to deploy'")
		}
		wtRepo, err := gitprobe.DiscoverRepo(deployPath)
		if err != nil {
			return ToResult{}, err
		}
		if op, active := HasOngoingGitOp(wtRepo.GitDir); active {
			return ToResult{}, errcode.New(errcode.ErrWorktreeUnclean, fmt.Sprintf("deploy worktree has ongoing git operation (%s); finish or abort it before running 'mdf to deploy'", op))
		}
		// Only tracked modifications/conflicts block detach; ignored & untracked private files stay untouched.
		stRes, err := r.Run(deployPath, nil, "--no-optional-locks", "status", "--porcelain=v2", "-z", "--no-renames", "--untracked-files=no", "--ignore-submodules=none")
		if err != nil {
			return ToResult{}, err
		}
		if stRes.ExitCode != 0 {
			return ToResult{}, classifyGitErr("git status", stRes)
		}
		if len(stRes.Stdout) > 0 {
			return ToResult{}, errcode.New(errcode.ErrWorktreeUnclean, "deploy worktree is on a named branch with uncommitted tracked changes; commit or discard them before running 'mdf to deploy'")
		}

		detRes, err := r.Run(deployPath, nil, "checkout", "--detach")
		if err != nil {
			return ToResult{}, err
		}
		if detRes.ExitCode != 0 {
			return ToResult{}, classifyGitErr("git checkout --detach", detRes)
		}
		return ToResult{
			Target:            "deploy",
			BranchKind:        scope.BranchDeploy,
			HeadOID:           reg.HeadOID,
			WorktreePath:      deployPath,
			CommonDir:         topo.CommonDir,
			Detached:          true,
			Created:           false,
			DetachedRecovered: true,
		}, nil
	}

	// Not registered in this repo's worktree list.
	if diskExists {
		return ToResult{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("deploy path %q already exists and is not a registered worktree of this repository", deployPath))
	}

	trunkOID, err := resolveCommitOID(r, topo.CommonDir, eff.Repo.Trunk)
	if err != nil {
		return ToResult{}, err
	}
	addRes, err := r.Run(topo.CommonDir, nil, "worktree", "add", "--detach", "--", deployPath, trunkOID)
	if err != nil {
		return ToResult{}, err
	}
	if addRes.ExitCode != 0 {
		return ToResult{}, classifyGitErr("git worktree add --detach", addRes)
	}
	newRepo, err := gitprobe.DiscoverRepo(deployPath)
	if err != nil {
		return ToResult{}, err
	}
	if CanonicalPath(newRepo.CommonDir) != topo.CommonDir {
		return ToResult{}, errcode.New(errcode.ErrInternal, "created deploy worktree common-dir mismatch")
	}

	return ToResult{
		Target:       "deploy",
		BranchKind:   scope.BranchDeploy,
		HeadOID:      trunkOID,
		WorktreePath: deployPath,
		CommonDir:    topo.CommonDir,
		Detached:     true,
		Created:      true,
	}, nil
}

func toNormal(topo Topology, eff config.EffectiveConfig, rawTarget string, r gitprobe.GitRunner) (ToResult, error) {
	resolved := rawTarget
	if rawTarget == "trunk" {
		hasLiteralTrunk, err := refExists(r, topo.CommonDir, "refs/heads/trunk")
		if err != nil {
			return ToResult{}, err
		}
		if !hasLiteralTrunk {
			resolved = eff.Repo.Trunk
		}
	}

	// 1) Exact branch match among registered non-bare worktrees.
	for _, wt := range topo.Worktrees {
		if wt.Bare {
			continue
		}
		if wt.Branch == resolved {
			return reuseWorktreeEntry(topo, eff, rawTarget, wt)
		}
	}

	// 2) Unique basename (excluding "deploy") or derived slug match among registered non-bare worktrees.
	var matches []WorktreeEntry
	for _, wt := range topo.Worktrees {
		if wt.Bare {
			continue
		}
		base := filepath.Base(wt.Path)
		baseMatch := base != "deploy" && base == resolved
		slugMatch := false
		if wt.Branch != "" {
			if sl, err := DeriveSlug(wt.Branch); err == nil && sl == resolved {
				slugMatch = true
			}
		}
		if baseMatch || slugMatch {
			matches = append(matches, wt)
		}
	}
	if len(matches) > 1 {
		return ToResult{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("target %q matches %d worktrees; specify exact branch name", rawTarget, len(matches)))
	}
	if len(matches) == 1 {
		return reuseWorktreeEntry(topo, eff, rawTarget, matches[0])
	}

	// 3) No existing worktree: check if local branch exists (never create a new branch).
	exists, err := refExists(r, topo.CommonDir, "refs/heads/"+resolved)
	if err != nil {
		return ToResult{}, err
	}
	if !exists {
		return ToResult{}, errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("local branch or worktree %q not found (use 'mdf start' to create a new branch)", rawTarget))
	}

	slug, err := DeriveSlug(resolved)
	if err != nil {
		return ToResult{}, err
	}
	if strings.EqualFold(slug, "deploy") {
		return ToResult{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("branch %q maps to reserved worktree slot 'deploy'", resolved))
	}
	wtPath := CanonicalPath(filepath.Join(topo.WorktreesDir, slug))
	if _, statErr := os.Lstat(wtPath); statErr == nil {
		return ToResult{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("worktree path %q already exists", wtPath))
	}
	for _, wt := range topo.Worktrees {
		if CanonicalPath(wt.Path) == wtPath {
			return ToResult{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("worktree path %q is already registered (run 'git worktree prune' if stale)", wtPath))
		}
	}

	headOID, err := resolveCommitOID(r, topo.CommonDir, "refs/heads/"+resolved)
	if err != nil {
		return ToResult{}, err
	}
	addRes, err := r.Run(topo.CommonDir, nil, "worktree", "add", "--", wtPath, resolved)
	if err != nil {
		return ToResult{}, err
	}
	if addRes.ExitCode != 0 {
		return ToResult{}, classifyGitErr("git worktree add", addRes)
	}

	kind := scope.ClassifyBranch(resolved, false, false, wtPath, eff.Repo)
	return ToResult{
		Target:       rawTarget,
		Branch:       resolved,
		BranchKind:   kind,
		HeadOID:      headOID,
		WorktreePath: wtPath,
		CommonDir:    topo.CommonDir,
		Detached:     false,
		Created:      true,
	}, nil
}

func reuseWorktreeEntry(topo Topology, eff config.EffectiveConfig, rawTarget string, wt WorktreeEntry) (ToResult, error) {
	p := CanonicalPath(wt.Path)
	if wt.Prunable {
		return ToResult{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("worktree %q is prunable; run 'git worktree prune' first", p))
	}
	if st, err := os.Stat(p); err != nil || !st.IsDir() {
		return ToResult{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("registered worktree directory %q is missing; run 'git worktree prune' first", p))
	}
	unborn := wt.HeadOID == "" || isZeroOID(wt.HeadOID)
	kind := scope.ClassifyBranch(wt.Branch, wt.Detached, unborn, p, eff.Repo)
	return ToResult{
		Target:       rawTarget,
		Branch:       wt.Branch,
		BranchKind:   kind,
		HeadOID:      wt.HeadOID,
		WorktreePath: p,
		CommonDir:    topo.CommonDir,
		Detached:     wt.Detached,
		Created:      false,
	}, nil
}
