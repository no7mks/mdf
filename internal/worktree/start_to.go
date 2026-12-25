package worktree

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/store"
)

// DeliveryMeta is the minimal branch-level delivery metadata recorded in
// `<common-dir>/mdf/deliveries/<state_key>.json`'s "worktree" section.
// Tree-deletion authorization lives exclusively in a linked worktree's private
// `<GitDir>/mdf/worktree.json` and is never stored in shared DeliveryMeta.
type DeliveryMeta struct {
	Slug         string `json:"slug,omitempty"`
	Branch       string `json:"branch,omitempty"`
	TargetRef    string `json:"target_ref"`
	BaseOID      string `json:"base_oid,omitempty"`
	IssueRef     string `json:"issue_ref,omitempty"`
	CreatedByMDF bool   `json:"created_by_mdf"`
}

// StartOptions configures `mdf start <branch> [--from <ref>] [--target <branch>] [--issue <ref>]`.
type StartOptions struct {
	WorkDir       string
	Branch        string
	FromRef       string
	TargetRef     string
	IssueRef      string
	Runner        gitprobe.GitRunner
	authWriteHook func(gitDir string) error // test-only hook to simulate private GitDir write failure
}

// StartResult reports the created delivery branch, sibling worktree path, and metadata.
type StartResult struct {
	Slug         string `json:"slug"`
	Branch       string `json:"branch"`
	TargetRef    string `json:"target_ref"`
	BaseOID      string `json:"base_oid"`
	WorktreePath string `json:"worktree_path"`
	CommonDir    string `json:"common_dir"`
	IssueRef     string `json:"issue_ref,omitempty"`
	StorePath    string `json:"store_path"`
	StoreRebuilt bool   `json:"store_rebuilt,omitempty"`
}

// ToOptions configures `mdf to [<target>] [--target <branch>]`.
type ToOptions struct {
	WorkDir   string
	Target    string
	TargetRef string
	Runner    gitprobe.GitRunner
}

// ToResult reports the resolved or created worktree target.
type ToResult struct {
	Target            string           `json:"target"`
	Branch            string           `json:"branch,omitempty"`
	BranchKind        scope.BranchKind `json:"branch_kind"`
	HeadOID           string           `json:"head_oid"`
	WorktreePath      string           `json:"worktree_path"`
	CommonDir         string           `json:"common_dir"`
	TargetRef         string           `json:"target_ref,omitempty"`
	TargetUpdated     bool             `json:"target_updated,omitempty"`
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

func validateBareBranchViaGit(r gitprobe.GitRunner, commonDir, label, name string) error {
	if err := config.ValidateBareBranchName(name); err != nil {
		return err
	}
	chkRes, err := r.Run(commonDir, nil, "--no-optional-locks", "check-ref-format", "--branch", name)
	if err != nil {
		return err
	}
	if chkRes.ExitCode != 0 {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid %s branch name %q", label, name))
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

func listLocalBranches(r gitprobe.GitRunner, commonDir string) ([]string, error) {
	res, err := r.Run(commonDir, nil, "--no-optional-locks", "for-each-ref", "--format=%(refname)", "refs/heads")
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, classifyGitErr("git for-each-ref", res)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(res.Stdout)), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "refs/heads/") {
			out = append(out, strings.TrimPrefix(line, "refs/heads/"))
		}
	}
	return out, nil
}

func targetNotFoundHint(targetBranch, mergeMode string) error {
	if mergeMode == "local" {
		return errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("local target branch refs/heads/%s not found (create or fetch local branch %q first)", targetBranch, targetBranch))
	}
	return errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("target branch %q not found locally or at origin (run 'git fetch origin refs/heads/%s:refs/remotes/origin/%s')", targetBranch, targetBranch, targetBranch))
}

func inferTargetFromRef(r gitprobe.GitRunner, commonDir, fromRef string) (string, error) {
	switch {
	case strings.HasPrefix(fromRef, "refs/heads/"):
		cand := strings.TrimPrefix(fromRef, "refs/heads/")
		ok, err := refExists(r, commonDir, fromRef)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("commit ref %q not found", fromRef))
		}
		if err := validateBareBranchViaGit(r, commonDir, "target", cand); err != nil {
			return "", err
		}
		return cand, nil

	case strings.HasPrefix(fromRef, "refs/remotes/origin/"):
		cand := strings.TrimPrefix(fromRef, "refs/remotes/origin/")
		ok, err := refExists(r, commonDir, fromRef)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("commit ref %q not found", fromRef))
		}
		if err := validateBareBranchViaGit(r, commonDir, "target", cand); err != nil {
			return "", err
		}
		return cand, nil

	case strings.HasPrefix(fromRef, "origin/"):
		cand := strings.TrimPrefix(fromRef, "origin/")
		hasTag, err := refExists(r, commonDir, "refs/tags/"+fromRef)
		if err != nil {
			return "", err
		}
		if hasTag {
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("--from %q is ambiguous with tag refs/tags/%s; pass explicit --target <branch>", fromRef, fromRef))
		}
		hasRemote, err := refExists(r, commonDir, "refs/remotes/origin/"+cand)
		if err != nil {
			return "", err
		}
		if hasRemote {
			if err := validateBareBranchViaGit(r, commonDir, "target", cand); err != nil {
				return "", err
			}
			return cand, nil
		}
		if _, err := resolveCommitOID(r, commonDir, fromRef); err != nil {
			return "", err
		}
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("cannot infer target branch from --from %q; pass explicit --target <branch>", fromRef))

	case strings.HasPrefix(fromRef, "refs/"):
		if _, err := resolveCommitOID(r, commonDir, fromRef); err != nil {
			return "", err
		}
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("cannot infer target branch from --from %q; pass explicit --target <branch>", fromRef))
	}

	// Bare name: check local branch vs tag disambiguation.
	if strings.ContainsAny(fromRef, "~^:") || config.IsLowerHexLen(strings.ToLower(fromRef), 40) || fromRef == "HEAD" || fromRef == "@" {
		if _, err := resolveCommitOID(r, commonDir, fromRef); err != nil {
			return "", err
		}
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("cannot infer target branch from --from %q; pass explicit --target <branch>", fromRef))
	}

	hasHead, err := refExists(r, commonDir, "refs/heads/"+fromRef)
	if err != nil {
		return "", err
	}
	hasTag, err := refExists(r, commonDir, "refs/tags/"+fromRef)
	if err != nil {
		return "", err
	}
	if hasHead && hasTag {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("--from %q matches both a local branch and a tag; pass explicit --target <branch>", fromRef))
	}
	if hasTag {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("--from %q is a tag; pass explicit --target <branch>", fromRef))
	}
	if hasHead {
		if err := validateBareBranchViaGit(r, commonDir, "target", fromRef); err != nil {
			return "", err
		}
		return fromRef, nil
	}
	// Not a local branch or tag: if it resolves to a commit (e.g. short SHA), require explicit --target; else ERR_TARGET_NOT_FOUND.
	if _, err := resolveCommitOID(r, commonDir, fromRef); err != nil {
		return "", err
	}
	return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("cannot infer target branch from --from %q; pass explicit --target <branch>", fromRef))
}

// Start creates a new delivery branch and sibling `<repo>-worktrees/<slug>` worktree
// from the selected target baseline (default selected target ref or explicit `--from`),
// recording branch-level delivery metadata in shared state and worktree-deletion
// authorization exclusively in the created linked worktree's private GitDir.
func Start(opts StartOptions) (StartResult, error) {
	if err := validateNameArg("branch", opts.Branch); err != nil {
		return StartResult{}, err
	}
	if opts.FromRef != "" {
		if err := config.ValidateTargetRef(opts.FromRef); err != nil {
			return StartResult{}, err
		}
	}
	if opts.TargetRef != "" {
		if err := config.ValidateBareBranchName(opts.TargetRef); err != nil {
			return StartResult{}, err
		}
	}

	r := defaultRunner(opts.Runner)
	topo, err := ResolveTopology(opts.WorkDir, r)
	if err != nil {
		return StartResult{}, err
	}

	// Validate branch ref format via Git before any write.
	chkRes, err := r.Run(topo.CommonDir, nil, "--no-optional-locks", "check-ref-format", "--branch", opts.Branch)
	if err != nil {
		return StartResult{}, err
	}
	if chkRes.ExitCode != 0 {
		return StartResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid git branch name %q", opts.Branch))
	}

	eff, err := loadEffectiveForTopology(topo, config.Overrides{}, r)
	if err != nil {
		return StartResult{}, err
	}

	slug, err := DeriveSlug(opts.Branch)
	if err != nil {
		return StartResult{}, err
	}

	// Resolve final bare targetBranch.
	var targetBranch string
	switch {
	case opts.TargetRef != "":
		if err := validateBareBranchViaGit(r, topo.CommonDir, "target", opts.TargetRef); err != nil {
			return StartResult{}, err
		}
		targetBranch = opts.TargetRef
	case opts.FromRef == "":
		targetBranch = eff.Repo.Trunk
	default:
		inferred, infErr := inferTargetFromRef(r, topo.CommonDir, opts.FromRef)
		if infErr != nil {
			return StartResult{}, infErr
		}
		targetBranch = inferred
	}

	// Explicit same-source target -> ERR_INVALID_USAGE; otherwise permanent/deploy -> N3 ERR_WORKTREE_PROTECTED;
	// derived/default same-source on non-permanent branch -> ERR_INVALID_USAGE.
	if opts.TargetRef != "" && opts.Branch == targetBranch {
		return StartResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("delivery branch %q cannot target itself", opts.Branch))
	}
	if scope.ClassifyBranch(opts.Branch, false, false, "", eff.Repo) == scope.BranchPermanent || strings.EqualFold(slug, "deploy") {
		return StartResult{}, errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot start protected or reserved branch/slot %q", opts.Branch))
	}
	if opts.Branch == targetBranch {
		return StartResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("delivery branch %q cannot target itself", opts.Branch))
	}

	// Verify targetBranch exists under current merge_mode using ResolveDefaultBaselineRef.
	baselineRef, _, found := gitprobe.ResolveDefaultBaselineRef(gitprobe.RepoInfo{CommonDir: topo.CommonDir}, targetBranch, eff.Repo.MergeMode, r)
	if !found {
		if opts.TargetRef != "" {
			if isTag, tErr := refExists(r, topo.CommonDir, "refs/tags/"+targetBranch); tErr == nil && isTag {
				return StartResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("--target %q is a tag, not a branch", targetBranch))
			}
		}
		return StartResult{}, targetNotFoundHint(targetBranch, eff.Repo.MergeMode)
	}

	// Default start point follows the selected target baselineRef when --from is omitted.
	var baseOID string
	if opts.FromRef == "" {
		baseOID, err = resolveCommitOID(r, topo.CommonDir, baselineRef)
	} else {
		baseOID, err = resolveCommitOID(r, topo.CommonDir, opts.FromRef)
	}
	if err != nil {
		return StartResult{}, err
	}

	// Zero-side-effect conflict checks.
	exists, err := refExists(r, topo.CommonDir, "refs/heads/"+opts.Branch)
	if err != nil {
		return StartResult{}, err
	}
	if exists {
		return StartResult{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("branch %q already exists; use 'mdf to %s'", opts.Branch, opts.Branch))
	}

	// Scan all live local branches for readable worktree directory slot collision.
	localBranches, err := listLocalBranches(r, topo.CommonDir)
	if err != nil {
		return StartResult{}, err
	}
	for _, other := range localBranches {
		if other == opts.Branch {
			continue
		}
		if otherSlug, slErr := DeriveSlug(other); slErr == nil && otherSlug == slug {
			return StartResult{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("worktree directory slug %q collides with existing local branch %q", slug, other))
		}
	}

	wtPath := CanonicalPath(filepath.Join(topo.WorktreesDir, slug))
	if _, statErr := os.Lstat(wtPath); statErr == nil {
		return StartResult{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("worktree path %q already exists", wtPath))
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return StartResult{}, errcode.Wrap(errcode.ErrInternal, "stat target worktree path", statErr)
	}

	for _, wt := range topo.Worktrees {
		if CanonicalPath(wt.Path) == wtPath {
			if wt.Prunable {
				return StartResult{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("stale prunable worktree record at %q; run 'git worktree prune' first", wtPath))
			}
			return StartResult{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("worktree path %q is already registered", wtPath))
		}
	}

	stateKey, err := store.BranchStateKey(opts.Branch)
	if err != nil {
		return StartResult{}, err
	}
	st, err := store.Open(topo.CommonDir, stateKey)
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
	if CanonicalPath(newRepo.GitDir) == topo.CommonDir {
		return StartResult{}, errcode.New(errcode.ErrInternal, fmt.Sprintf("created worktree %q lacks a private linked GitDir", wtPath))
	}

	// Write sole worktree-deletion authorization inside the created linked worktree's private GitDir.
	if opts.authWriteHook != nil {
		if hookErr := opts.authWriteHook(newRepo.GitDir); hookErr != nil {
			return StartResult{}, errcode.Wrap(errcode.ErrInternal, "write private worktree auth", hookErr)
		}
	}
	if err := writeWorktreeAuth(newRepo.GitDir, opts.Branch, wtPath); err != nil {
		return StartResult{}, err
	}

	meta := DeliveryMeta{
		Slug:         slug,
		Branch:       opts.Branch,
		TargetRef:    targetBranch,
		BaseOID:      baseOID,
		IssueRef:     strings.TrimSpace(opts.IssueRef),
		CreatedByMDF: true,
	}
	rebuilt, err := st.UpdateSection("worktree", func(json.RawMessage, bool) (json.RawMessage, error) {
		return json.Marshal(meta)
	})
	if err != nil {
		return StartResult{}, err
	}

	return StartResult{
		Slug:         slug,
		Branch:       opts.Branch,
		TargetRef:    targetBranch,
		BaseOID:      baseOID,
		WorktreePath: wtPath,
		CommonDir:    topo.CommonDir,
		IssueRef:     meta.IssueRef,
		StorePath:    st.Path(),
		StoreRebuilt: rebuilt,
	}, nil
}

// To locates and reuses an existing branch/worktree (creating a sibling worktree if an
// existing local branch lacks one, never creating a new branch). Built-in target "deploy"
// manages the persistent detached HEAD worktree without drifting HEAD or touching private files.
// When TargetRef (--target <branch>) is supplied, it serves as the sole retargeting write entry.
func To(opts ToOptions) (ToResult, error) {
	if opts.Target == "" && opts.TargetRef == "" {
		return ToResult{}, errcode.New(errcode.ErrInvalidUsage, "to requires <target> or --target <branch>")
	}
	if opts.Target != "" {
		if err := validateNameArg("target", opts.Target); err != nil {
			return ToResult{}, err
		}
	}
	if opts.TargetRef != "" {
		if err := config.ValidateBareBranchName(opts.TargetRef); err != nil {
			return ToResult{}, err
		}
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

	if opts.TargetRef != "" {
		return toWithTarget(topo, eff, opts.Target, opts.TargetRef, r)
	}
	if opts.Target == "deploy" {
		return toDeploy(topo, eff, r)
	}
	return toNormal(topo, eff, opts.Target, r)
}

func toWithTarget(topo Topology, eff config.EffectiveConfig, rawTarget, targetRef string, r gitprobe.GitRunner) (ToResult, error) {
	if err := validateBareBranchViaGit(r, topo.CommonDir, "target", targetRef); err != nil {
		return ToResult{}, err
	}
	if rawTarget == "deploy" {
		return ToResult{}, errcode.New(errcode.ErrWorktreeProtected, "cannot retarget persistent deploy worktree")
	}

	var (
		branch     string
		existingWT *WorktreeEntry
		needMount  bool
	)

	if rawTarget == "" {
		if topo.CurrentIsBare || topo.CurrentRoot == "" {
			return ToResult{}, errcode.New(errcode.ErrWorktreeProtected, "cannot retarget without <branch> inside a bare repository")
		}
		for i := range topo.Worktrees {
			wt := &topo.Worktrees[i]
			if !wt.Bare && CanonicalPath(wt.Path) == topo.CurrentRoot {
				existingWT = wt
				break
			}
		}
		if existingWT == nil || existingWT.Detached || existingWT.Branch == "" || isZeroOID(existingWT.HeadOID) {
			return ToResult{}, errcode.New(errcode.ErrWorktreeProtected, "cannot retarget detached or unborn HEAD (pass <branch> explicitly)")
		}
		branch = existingWT.Branch
		rawTarget = branch
	} else {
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
		if resolved == targetRef {
			return ToResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("delivery branch %q cannot target itself", resolved))
		}
		// Exact checked-out branch first.
		for i := range topo.Worktrees {
			wt := &topo.Worktrees[i]
			if !wt.Bare && wt.Branch == resolved {
				existingWT = wt
				branch = wt.Branch
				break
			}
		}
		if existingWT == nil {
			// Exact local branch next.
			hasLocal, err := refExists(r, topo.CommonDir, "refs/heads/"+resolved)
			if err != nil {
				return ToResult{}, err
			}
			if hasLocal {
				branch = resolved
				needMount = true
			} else {
				// Fallback to unique basename/slug match among checked-out worktrees.
				matches := matchWorktreesByBaseOrSlug(topo.Worktrees, resolved)
				if len(matches) > 1 {
					return ToResult{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("target %q matches %d worktrees; specify exact branch name", rawTarget, len(matches)))
				}
				if len(matches) == 1 {
					existingWT = &matches[0]
					branch = existingWT.Branch
				} else {
					return ToResult{}, errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("local branch or worktree %q not found (use 'mdf start' to create a new branch)", rawTarget))
				}
			}
		}
	}

	if branch == targetRef {
		return ToResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("delivery branch %q cannot target itself", branch))
	}
	wtPathForKind := ""
	if existingWT != nil {
		wtPathForKind = CanonicalPath(existingWT.Path)
	}
	kind := scope.ClassifyBranch(branch, false, false, wtPathForKind, eff.Repo)
	if kind == scope.BranchPermanent || kind == scope.BranchDeploy || strings.EqualFold(branch, "deploy") {
		return ToResult{}, errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot retarget protected %s branch %q", kind, branch))
	}

	// Validate targetRef exists under current merge_mode BEFORE any mount or state write.
	_, _, found := gitprobe.ResolveDefaultBaselineRef(gitprobe.RepoInfo{CommonDir: topo.CommonDir}, targetRef, eff.Repo.MergeMode, r)
	if !found {
		if isTag, tErr := refExists(r, topo.CommonDir, "refs/tags/"+targetRef); tErr == nil && isTag {
			return ToResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("--target %q is a tag, not a branch", targetRef))
		}
		return ToResult{}, targetNotFoundHint(targetRef, eff.Repo.MergeMode)
	}

	var res ToResult
	var err error
	if needMount {
		res, err = mountLocalBranchWorktree(topo, eff, rawTarget, branch, r)
	} else {
		res, err = reuseWorktreeEntry(topo, eff, rawTarget, *existingWT)
	}
	if err != nil {
		return ToResult{}, err
	}

	// Update TargetRef in <state_key>.json ONLY if target actually changed;
	// preserve existing Branch/BaseOID/IssueRef/CreatedByMDF verbatim and NEVER grant delete auth.
	stateKey, err := store.BranchStateKey(branch)
	if err != nil {
		return ToResult{}, err
	}
	st, err := store.Open(topo.CommonDir, stateKey)
	if err != nil {
		return ToResult{}, err
	}
	rawSec, secExists, corrupted, err := st.ReadSection("worktree")
	if err != nil {
		return ToResult{}, err
	}
	var existingMeta DeliveryMeta
	hasValidMeta := false
	if secExists && !corrupted && len(rawSec) > 0 {
		if json.Unmarshal(rawSec, &existingMeta) == nil {
			hasValidMeta = true
		}
	}

	targetChanged := true
	if hasValidMeta && existingMeta.TargetRef == targetRef {
		targetChanged = false
	} else if !hasValidMeta && targetRef == eff.Repo.Trunk {
		targetChanged = false
	}

	if targetChanged {
		nextMeta := existingMeta
		if !hasValidMeta {
			nextMeta = DeliveryMeta{}
		}
		nextMeta.TargetRef = targetRef
		if _, err := st.UpdateSection("worktree", func(json.RawMessage, bool) (json.RawMessage, error) {
			return json.Marshal(nextMeta)
		}); err != nil {
			return ToResult{}, err
		}
		res.TargetUpdated = true
	}
	res.TargetRef = targetRef
	return res, nil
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

func matchWorktreesByBaseOrSlug(worktrees []WorktreeEntry, resolved string) []WorktreeEntry {
	var matches []WorktreeEntry
	for _, wt := range worktrees {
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
	return matches
}

func mountLocalBranchWorktree(topo Topology, eff config.EffectiveConfig, rawTarget, branch string, r gitprobe.GitRunner) (ToResult, error) {
	slug, err := DeriveSlug(branch)
	if err != nil {
		return ToResult{}, err
	}
	if strings.EqualFold(slug, "deploy") {
		return ToResult{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("branch %q maps to reserved worktree slot 'deploy'", branch))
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

	headOID, err := resolveCommitOID(r, topo.CommonDir, "refs/heads/"+branch)
	if err != nil {
		return ToResult{}, err
	}
	// Never write private GitDir worktree.json: `mdf to` mounted trees do NOT acquire tree-delete authorization.
	addRes, err := r.Run(topo.CommonDir, nil, "worktree", "add", "--", wtPath, branch)
	if err != nil {
		return ToResult{}, err
	}
	if addRes.ExitCode != 0 {
		return ToResult{}, classifyGitErr("git worktree add", addRes)
	}

	kind := scope.ClassifyBranch(branch, false, false, wtPath, eff.Repo)
	return ToResult{
		Target:       rawTarget,
		Branch:       branch,
		BranchKind:   kind,
		HeadOID:      headOID,
		WorktreePath: wtPath,
		CommonDir:    topo.CommonDir,
		Detached:     false,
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

	// 2) Exact local branch ref match (before fuzzy basename/slug matching).
	exists, err := refExists(r, topo.CommonDir, "refs/heads/"+resolved)
	if err != nil {
		return ToResult{}, err
	}
	if exists {
		return mountLocalBranchWorktree(topo, eff, rawTarget, resolved, r)
	}

	// 3) Only when no exact local branch exists: unique basename (excluding "deploy") or derived slug match.
	matches := matchWorktreesByBaseOrSlug(topo.Worktrees, resolved)
	if len(matches) > 1 {
		return ToResult{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("target %q matches %d worktrees; specify exact branch name", rawTarget, len(matches)))
	}
	if len(matches) == 1 {
		return reuseWorktreeEntry(topo, eff, rawTarget, matches[0])
	}

	return ToResult{}, errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("local branch or worktree %q not found (use 'mdf start' to create a new branch)", rawTarget))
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
