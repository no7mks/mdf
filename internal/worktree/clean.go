package worktree

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/store"
)

// CleanOptions configures safe delivery worktree removal (`CleanWorktree`).
type CleanOptions struct {
	CallerDir         string
	WorktreePath      string
	ExpectedBranch    string
	ExpectedHeadOID   string
	RequireMergedInto string
	RepoConfig        *config.RepoConfig
	Runner            gitprobe.GitRunner
}

// CleanResult reports the outcome of a safe worktree removal.
type CleanResult struct {
	WorktreePath string `json:"worktree_path"`
	Branch       string `json:"branch"`
	HeadOID      string `json:"head_oid"`
	Removed      bool   `json:"removed"`
}

type validatedCleanTarget struct {
	runner gitprobe.GitRunner
	topo   Topology
	target string
	wt     *WorktreeEntry
}

// CheckWorktreeClean runs the exact same structural, sibling-path, linked-gitdir
// worktree ownership marker, DeliveryMeta, expected branch/HEAD OID, ongoing Git
// operation, dirty/untracked, and secret-ignored inspections as CleanWorktree,
// WITHOUT rejecting CallerDir inside the worktree and WITHOUT removing the worktree.
// Zero filesystem or .git mutations.
func CheckWorktreeClean(opts CleanOptions) (CleanResult, error) {
	v, err := validateWorktreeForClean(opts, false)
	if err != nil {
		return CleanResult{}, err
	}
	return CleanResult{
		WorktreePath: v.target,
		Branch:       v.wt.Branch,
		HeadOID:      v.wt.HeadOID,
		Removed:      false,
	}, nil
}

// CleanWorktree safely removes a temporary delivery worktree without `--force`.
// All read-only guards (protected boundaries, caller location, identity, merged check,
// ongoing Git ops, dirty tracked/untracked/submodule, non-disposable or secret ignored files)
// must pass before any disk or `.git` mutation occurs.
func CleanWorktree(opts CleanOptions) (CleanResult, error) {
	v, err := validateWorktreeForClean(opts, true)
	if err != nil {
		return CleanResult{}, err
	}

	// 5) Safe removal without --force.
	rmRes, err := v.runner.Run(v.topo.CommonDir, nil, "worktree", "remove", "--", v.target)
	if err != nil {
		return CleanResult{}, err
	}
	if rmRes.ExitCode != 0 {
		msg := strings.TrimSpace(string(rmRes.Stderr))
		if strings.Contains(msg, "modified or untracked") {
			return CleanResult{}, errcode.New(errcode.ErrWorktreeUnclean, msg)
		}
		return CleanResult{}, classifyGitErr("git worktree remove", rmRes)
	}

	return CleanResult{
		WorktreePath: v.target,
		Branch:       v.wt.Branch,
		HeadOID:      v.wt.HeadOID,
		Removed:      true,
	}, nil
}

func validateWorktreeForClean(opts CleanOptions, requireCallerOutside bool) (validatedCleanTarget, error) {
	if strings.TrimSpace(opts.WorktreePath) == "" {
		return validatedCleanTarget{}, errcode.New(errcode.ErrInvalidUsage, "worktree path must not be empty")
	}
	if opts.RequireMergedInto != "" {
		if err := config.ValidateTargetRef(opts.RequireMergedInto); err != nil {
			return validatedCleanTarget{}, err
		}
	}

	r := defaultRunner(opts.Runner)
	target := CanonicalPath(opts.WorktreePath)

	wtRepo, err := gitprobe.DiscoverRepo(target)
	if err != nil {
		return validatedCleanTarget{}, err
	}
	if CanonicalPath(wtRepo.Root) != target {
		return validatedCleanTarget{}, errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("path %q is not a worktree root (root is %q)", target, wtRepo.Root))
	}

	topo, err := ResolveTopology(target, r)
	if err != nil {
		return validatedCleanTarget{}, err
	}

	var wt *WorktreeEntry
	for i := range topo.Worktrees {
		if CanonicalPath(topo.Worktrees[i].Path) == target {
			wt = &topo.Worktrees[i]
			break
		}
	}
	if wt == nil || wt.Bare {
		return validatedCleanTarget{}, errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("path %q is not a registered non-bare worktree", target))
	}

	// 1) Protected structural boundaries.
	if !topo.MainIsBare && CanonicalPath(topo.MainRoot) == target {
		return validatedCleanTarget{}, errcode.New(errcode.ErrWorktreeProtected, "cannot remove the main worktree")
	}
	deployPath := CanonicalPath(filepath.Join(topo.WorktreesDir, "deploy"))
	if target == deployPath {
		return validatedCleanTarget{}, errcode.New(errcode.ErrWorktreeProtected, "cannot remove persistent deploy worktree")
	}
	if wt.Locked {
		return validatedCleanTarget{}, errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot remove locked worktree %q", target))
	}
	if wt.Detached || wt.Branch == "" || wt.HeadOID == "" || isZeroOID(wt.HeadOID) {
		return validatedCleanTarget{}, errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot remove detached or unborn worktree %q", target))
	}

	var repoCfg config.RepoConfig
	if opts.RepoConfig != nil {
		repoCfg = *opts.RepoConfig
	} else {
		loaded, loadErr := config.LoadRepoConfig(target)
		if loadErr != nil {
			return validatedCleanTarget{}, loadErr
		}
		repoCfg = loaded
	}

	kind := scope.ClassifyBranch(wt.Branch, false, false, target, repoCfg)
	if kind == scope.BranchPermanent || kind == scope.BranchDeploy {
		return validatedCleanTarget{}, errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot remove %s branch worktree %q", kind, wt.Branch))
	}

	if requireCallerOutside && strings.TrimSpace(opts.CallerDir) != "" && isWithinDir(target, CanonicalPath(opts.CallerDir)) {
		return validatedCleanTarget{}, errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot remove worktree %q while caller is inside it (%q)", target, opts.CallerDir))
	}

	// 2) Path, store identity, expected ref/OID, and merged-ancestor guards.
	slug, err := DeriveSlug(wt.Branch)
	if err != nil {
		return validatedCleanTarget{}, errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot derive slug for branch %q", wt.Branch))
	}
	expectedPath := CanonicalPath(filepath.Join(topo.WorktreesDir, slug))
	if target != expectedPath {
		return validatedCleanTarget{}, errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("worktree path %q does not match expected sibling path %q", target, expectedPath))
	}
	if err := verifyWorktreeOwnership(wtRepo.GitDir, topo.CommonDir, slug, wt.Branch, target); err != nil {
		return validatedCleanTarget{}, err
	}

	st, err := store.Open(topo.CommonDir, slug)
	if err != nil {
		return validatedCleanTarget{}, err
	}
	if rawSec, secExists, corrupted, readErr := st.ReadSection("worktree"); readErr != nil {
		return validatedCleanTarget{}, readErr
	} else if secExists && !corrupted {
		var meta DeliveryMeta
		if json.Unmarshal(rawSec, &meta) == nil {
			if !meta.CreatedByMDF || (meta.Branch != "" && meta.Branch != wt.Branch) || (meta.WorktreePath != "" && CanonicalPath(meta.WorktreePath) != target) {
				return validatedCleanTarget{}, errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("delivery metadata mismatch for worktree %q", target))
			}
		}
	}

	if opts.ExpectedBranch != "" && wt.Branch != opts.ExpectedBranch {
		return validatedCleanTarget{}, errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("worktree branch %q does not match expected %q", wt.Branch, opts.ExpectedBranch))
	}
	if opts.ExpectedHeadOID != "" && wt.HeadOID != opts.ExpectedHeadOID {
		return validatedCleanTarget{}, errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("worktree HEAD %q does not match expected %q", wt.HeadOID, opts.ExpectedHeadOID))
	}
	if opts.RequireMergedInto != "" {
		if _, err := resolveCommitOID(r, topo.CommonDir, opts.RequireMergedInto); err != nil {
			return validatedCleanTarget{}, err
		}
		ancRes, err := r.Run(topo.CommonDir, nil, "--no-optional-locks", "merge-base", "--is-ancestor", wt.HeadOID, opts.RequireMergedInto)
		if err != nil {
			return validatedCleanTarget{}, err
		}
		if ancRes.ExitCode != 0 {
			return validatedCleanTarget{}, errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("branch %q (%s) has commits not merged into %q", wt.Branch, wt.HeadOID, opts.RequireMergedInto))
		}
	}

	// 3) Ongoing Git operations check.
	if op, active := HasOngoingGitOp(wtRepo.GitDir); active {
		return validatedCleanTarget{}, errcode.New(errcode.ErrWorktreeUnclean, fmt.Sprintf("worktree has ongoing git operation (%s)", op))
	}

	// 4) Full working tree status + ignored whitelist & secret blacklist inspection.
	stRes, err := r.Run(target, nil,
		"--no-optional-locks", "status",
		"--porcelain=v2", "-z",
		"--no-renames",
		"--untracked-files=all",
		"--ignored=matching",
		"--ignore-submodules=none",
	)
	if err != nil {
		return validatedCleanTarget{}, err
	}
	if stRes.ExitCode != 0 {
		return validatedCleanTarget{}, classifyGitErr("git status", stRes)
	}
	if err := inspectCleanStatus(target, stRes.Stdout, repoCfg.DisposableIgnored); err != nil {
		return validatedCleanTarget{}, err
	}

	return validatedCleanTarget{
		runner: r,
		topo:   topo,
		target: target,
		wt:     wt,
	}, nil
}

func verifyWorktreeOwnership(gitDir, commonDir, slug, branch, target string) error {
	canonGitDir := CanonicalPath(gitDir)
	if canonGitDir == "" || canonGitDir == CanonicalPath(commonDir) {
		return errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("worktree %q has no dedicated linked gitdir ownership", target))
	}
	p := filepath.Join(canonGitDir, worktreeOwnershipFile)
	info, err := os.Lstat(p)
	if err != nil || !info.Mode().IsRegular() {
		return errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("worktree %q lacks MDF delivery creation ownership; refusing automatic cleanup", target))
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot read MDF worktree ownership for %q", target))
	}
	var own worktreeOwnership
	if err := json.Unmarshal(raw, &own); err != nil ||
		!own.CreatedByMDF ||
		own.Slug != slug ||
		own.Branch != branch ||
		CanonicalPath(own.WorktreePath) != target {
		return errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("worktree %q MDF delivery ownership does not match branch %q", target, branch))
	}
	return nil
}

func isWithinDir(base, candidate string) bool {
	rel, err := filepath.Rel(base, candidate)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func inspectCleanStatus(worktreeRoot string, raw []byte, disposable []string) error {
	for _, tok := range bytes.Split(raw, []byte{0}) {
		if len(tok) == 0 {
			continue
		}
		rec := string(tok)
		switch {
		case strings.HasPrefix(rec, "u "), strings.HasPrefix(rec, "1 "), strings.HasPrefix(rec, "2 "), strings.HasPrefix(rec, "? "):
			return errcode.New(errcode.ErrWorktreeUnclean, fmt.Sprintf("worktree contains uncommitted or untracked changes (%s)", rec))
		case strings.HasPrefix(rec, "! "):
			rel := strings.TrimSuffix(rec[2:], "/")
			if rel == "" {
				continue
			}
			if !matchesDisposableIgnored(rel, disposable) {
				return errcode.New(errcode.ErrWorktreeUnclean, fmt.Sprintf("worktree contains non-disposable ignored path %q", rel))
			}
			if err := inspectIgnoredTree(worktreeRoot, rel); err != nil {
				return err
			}
		}
	}
	return nil
}

func matchesDisposableIgnored(rel string, patterns []string) bool {
	for _, d := range patterns {
		d = strings.TrimSuffix(strings.TrimSpace(d), "/")
		if d == "" {
			continue
		}
		if rel == d || strings.HasPrefix(rel, d+"/") {
			return true
		}
		if strings.ContainsAny(d, "*?[") {
			if ok, err := path.Match(d, rel); err == nil && ok {
				return true
			}
		}
	}
	return false
}

// inspectIgnoredTree checks rel and (for non-symlink directories) recursively checks all
// descendants without following symlinks. Any Lstat/ReadDir error fails closed as ERR_WORKTREE_UNCLEAN.
func inspectIgnoredTree(worktreeRoot, rel string) error {
	if isSecretFilename(path.Base(rel)) {
		return errcode.New(errcode.ErrWorktreeUnclean, fmt.Sprintf("worktree contains protected private/secret file %q", rel))
	}
	full := filepath.Join(worktreeRoot, filepath.FromSlash(rel))
	info, err := os.Lstat(full)
	if err != nil {
		return errcode.Wrap(errcode.ErrWorktreeUnclean, fmt.Sprintf("cannot inspect ignored path %q", rel), err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil
	}
	entries, err := os.ReadDir(full)
	if err != nil {
		return errcode.Wrap(errcode.ErrWorktreeUnclean, fmt.Sprintf("cannot read ignored directory %q", rel), err)
	}
	for _, e := range entries {
		childRel := rel + "/" + e.Name()
		if err := inspectIgnoredTree(worktreeRoot, childRel); err != nil {
			return err
		}
	}
	return nil
}

func isSecretFilename(name string) bool {
	low := strings.ToLower(name)
	if low == ".env" || strings.HasPrefix(low, ".env.") {
		return true
	}
	for _, suf := range []string{".key", ".pem", ".p12", ".pfx", ".keystore", ".jks"} {
		if strings.HasSuffix(low, suf) {
			return true
		}
	}
	for _, pref := range []string{"id_rsa", "id_ed25519", "id_ecdsa"} {
		if strings.HasPrefix(low, pref) {
			return true
		}
	}
	return false
}
