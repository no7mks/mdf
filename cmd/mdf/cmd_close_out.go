package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/forge/github"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/pr"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/store"
	"github.com/no7mks/mdf/internal/worktree"
)

func init() {
	Register(newCloseOutCommand(prWatchDeps{
		Runner: forge.OSExecRunner{},
		Git:    gitprobe.ExecGitRunner{},
		Clock:  pr.RealClock{},
	}))
}

func newCloseOutCommand(deps prWatchDeps) Command {
	return Command{
		Name:    "close-out",
		Group:   "delivery",
		Summary: "确证远端或本地已合入后零业务重跑安全清理交付 worktree、分支与本地缓存",
		Usage:   "mdf close-out [--branch <name>] [--pr <num>] [--repo <o/r>] [--keep-remote-branch] [--keep-local-branch] [--dry-run]",
		Run: func(ctx *Context, args []string) error {
			return runCloseOut(ctx, args, deps)
		},
	}
}

type closeOutArgs struct {
	branch           string
	prNumber         int
	repoSlug         string
	repoRef          forge.RepoRef
	keepRemoteBranch bool
	keepLocalBranch  bool
	dryRun           bool
}

func parseCloseOutArgs(args []string) (closeOutArgs, error) {
	var out closeOutArgs
	seen := make(map[string]bool)
	markOnce := func(name string) error {
		if seen[name] {
			return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("duplicate flag %s", name))
		}
		seen[name] = true
		return nil
	}
	nextVal := func(name string, i *int, inline string, hasInline bool) (string, error) {
		if hasInline {
			return inline, nil
		}
		if *i+1 >= len(args) {
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag %s requires a value", name))
		}
		*i++
		return args[*i], nil
	}

	for i := 0; i < len(args); i++ {
		raw := args[i]
		if !strings.HasPrefix(raw, "-") {
			return closeOutArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unexpected positional argument %q for close-out", raw))
		}
		name, inline, hasInline := raw, "", false
		if eq := strings.IndexByte(raw, '='); eq >= 0 {
			name = raw[:eq]
			inline = raw[eq+1:]
			hasInline = true
		}

		switch name {
		case "--branch":
			if err := markOnce(name); err != nil {
				return closeOutArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return closeOutArgs{}, err
			}
			if err := config.ValidateTargetRef(val); err != nil {
				return closeOutArgs{}, err
			}
			out.branch = val
		case "--pr":
			if err := markOnce(name); err != nil {
				return closeOutArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return closeOutArgs{}, err
			}
			n, err := strconv.Atoi(val)
			if err != nil || n <= 0 {
				return closeOutArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --pr value %q (must be positive integer)", val))
			}
			out.prNumber = n
		case "--repo":
			if err := markOnce(name); err != nil {
				return closeOutArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return closeOutArgs{}, err
			}
			ref, err := forge.ValidateRepoSlug(val)
			if err != nil {
				return closeOutArgs{}, err
			}
			out.repoSlug = val
			out.repoRef = ref
		case "--keep-remote-branch":
			if hasInline {
				return closeOutArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --keep-remote-branch does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return closeOutArgs{}, err
			}
			out.keepRemoteBranch = true
		case "--keep-local-branch":
			if hasInline {
				return closeOutArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --keep-local-branch does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return closeOutArgs{}, err
			}
			out.keepLocalBranch = true
		case "--dry-run":
			if hasInline {
				return closeOutArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --dry-run does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return closeOutArgs{}, err
			}
			out.dryRun = true
		default:
			return closeOutArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for close-out", raw))
		}
	}
	return out, nil
}

type closeOutOutput struct {
	DryRun              bool                  `json:"dry_run,omitempty"`
	FetchSkipped        bool                  `json:"fetch_skipped,omitempty"`
	DeliveryMerged      bool                  `json:"delivery_merged"`
	Branch              string                `json:"branch"`
	TargetRef           string                `json:"target_ref"`
	LocalHeadOID        string                `json:"local_head_oid"`
	WorktreePath        string                `json:"worktree_path,omitempty"`
	WorktreeRemoved     bool                  `json:"worktree_removed"`
	LocalBranchRemoved  bool                  `json:"local_branch_removed"`
	RemoteBranchRemoved bool                  `json:"remote_branch_removed"`
	RemoteClean         *pr.CleanRemoteResult `json:"remote_clean,omitempty"`
	StateRemoved        bool                  `json:"state_removed"`
	Reason              string                `json:"reason,omitempty"`
	SwitchToDir         string                `json:"switch_to_dir,omitempty"`
	FollowupCommand     string                `json:"followup_command,omitempty"`
	Landing             pr.LandingState       `json:"landing"`
}

func runCloseOut(ctx *Context, args []string, deps prWatchDeps) error {
	// Step ①: Parse args, discover repo, load effective config, validate merge_mode orthogonality.
	parsed, err := parseCloseOutArgs(args)
	if err != nil {
		return err
	}
	workDir, err := resolveWorkDir(ctx)
	if err != nil {
		return err
	}
	gitRunner := deps.Git
	if gitRunner == nil {
		gitRunner = gitprobe.ExecGitRunner{}
	}
	execRunner := deps.Runner
	if execRunner == nil {
		execRunner = forge.OSExecRunner{}
	}

	repo, err := gitprobe.DiscoverRepo(workDir)
	if err != nil {
		return err
	}
	eff, err := config.LoadEffective(repo.Root, config.Overrides{})
	if err != nil {
		return err
	}
	if eff.Repo.MergeMode == "local" && (parsed.prNumber > 0 || parsed.repoSlug != "") {
		return errcode.New(errcode.ErrInvalidUsage, "flags --pr and --repo are forbidden when merge_mode is 'local'")
	}

	// Step ② Part A (pre-fetch): Structural, path, and metadata protection of AuthorizeCleanup (NB4).
	topo, err := worktree.ResolveTopology(repo.Root, gitRunner)
	if err != nil {
		return err
	}

	branch := parsed.branch
	if branch == "" {
		res, gErr := gitRunner.Run(repo.Root, nil, "--no-optional-locks", "symbolic-ref", "--quiet", "--short", "HEAD")
		if gErr != nil {
			return errcode.Wrap(errcode.ErrInternal, "resolve current branch", gErr)
		}
		branch = strings.TrimSpace(string(res.Stdout))
		if res.ExitCode != 0 || branch == "" {
			return errcode.New(errcode.ErrWorktreeProtected, "cannot close-out detached or unborn HEAD (pass --branch <delivery-branch>)")
		}
	}

	// Reject permanent/deploy branches immediately (zero writes, zero fetch).
	kind := scope.ClassifyBranch(branch, false, false, repo.Root, eff.Repo)
	if kind == scope.BranchPermanent || kind == scope.BranchDeploy {
		return errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot close-out protected %s branch %q", kind, branch))
	}

	// Resolve local branch HEAD OID.
	hRes, err := gitRunner.Run(topo.CommonDir, nil, "--no-optional-locks", "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}")
	if err != nil {
		return errcode.Wrap(errcode.ErrInternal, "resolve local branch HEAD", err)
	}
	localHeadOID := strings.TrimSpace(string(hRes.Stdout))
	if hRes.ExitCode != 0 || !forge.IsValidSHA40(localHeadOID) {
		return errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("local branch %q not found", branch))
	}

	slug, err := worktree.DeriveSlug(branch)
	if err != nil {
		return errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot derive delivery slug for branch %q", branch))
	}

	meta, hasMeta := readDeliveryMetaForBranch(topo.CommonDir, branch)
	targetRef := eff.Repo.Trunk
	if hasMeta && meta.TargetRef != "" && config.ValidateTargetRef(meta.TargetRef) == nil {
		targetRef = meta.TargetRef
	}

	expectedWT := worktree.CanonicalPath(filepath.Join(topo.WorktreesDir, slug))
	var targetWT *worktree.WorktreeEntry
	for i := range topo.Worktrees {
		wt := &topo.Worktrees[i]
		if wt.Branch == branch {
			targetWT = wt
			break
		}
	}

	if targetWT != nil {
		wtCanon := worktree.CanonicalPath(targetWT.Path)
		if !topo.MainIsBare && wtCanon == worktree.CanonicalPath(topo.MainRoot) {
			return errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot close-out branch %q checked out in the main worktree", branch))
		}
		if wtCanon == worktree.CanonicalPath(filepath.Join(topo.WorktreesDir, "deploy")) {
			return errcode.New(errcode.ErrWorktreeProtected, "cannot close-out persistent deploy worktree")
		}
		if wtCanon != expectedWT {
			return errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("worktree path %q is not an MDF sibling delivery worktree (%q)", wtCanon, expectedWT))
		}
		if hasMeta && (!meta.CreatedByMDF || (meta.Branch != "" && meta.Branch != branch)) {
			return errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("delivery metadata mismatch for branch %q", branch))
		}
	} else if hasMeta && (!meta.CreatedByMDF || (meta.Branch != "" && meta.Branch != branch)) {
		return errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("delivery metadata marks branch %q as non-MDF asset", branch))
	}

	// Step ③ (pre-fetch): Local cleanliness guard via CheckWorktreeClean (works both outside and inside worktree! B4).
	var wtPath string
	if targetWT != nil {
		wtPath = worktree.CanonicalPath(targetWT.Path)
		if _, err := worktree.CheckWorktreeClean(worktree.CleanOptions{
			CallerDir:         workDir,
			WorktreePath:      wtPath,
			ExpectedBranch:    branch,
			ExpectedHeadOID:   localHeadOID,
			RequireMergedInto: "",
			RepoConfig:        &eff.Repo,
			Runner:            gitRunner,
		}); err != nil {
			return err
		}
	}

	// Resolve optional PRClient for pr mode.
	var client forge.PRClient
	if eff.Repo.MergeMode == "pr" {
		c, cErr := resolveCloseOutPRClient(deps, gitRunner, execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef, parsed.prNumber)
		if cErr != nil {
			return cErr
		}
		client = c
	}

	// Step ④: Landing confirmation (zero verify/cr/fa/check reruns! #42, #49).
	bg := context.Background()
	landing, err := pr.CheckLanding(bg, pr.CheckLandingOptions{
		WorkDir:      repo.Root,
		MergeMode:    eff.Repo.MergeMode,
		Remote:       "origin",
		Branch:       branch,
		TargetRef:    targetRef,
		LocalHeadOID: localHeadOID,
		InitialBase:  meta.BaseOID,
		PRNumber:     parsed.prNumber,
		IsShallow:    topo.IsShallow,
		SkipFetch:    parsed.dryRun,
		Client:       client,
		Exec:         execRunner,
	})
	if err != nil {
		return err
	}

	// Step ② Part B (post-landing): Delivery provenance authorization when no sibling delivery worktree exists (NB4, B5/N15).
	if targetWT == nil {
		provenByMeta := hasMeta && meta.CreatedByMDF && (meta.Branch == "" || meta.Branch == branch)
		provenByPR := landing.Pull != nil && landing.Pull.SameRepo && landing.Pull.Merged &&
			landing.Pull.BaseRef == targetRef && landing.Pull.HeadRef == branch
		provenByMergeParent := landing.HasTargetMergeParent
		if !provenByMeta && !provenByPR && !provenByMergeParent {
			return errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("branch %q has no MDF delivery worktree, metadata, merged PR, or target merge-parent provenance; refusing to delete non-delivery branch", branch))
		}
	}

	if !landing.Merged {
		return notMergedError(branch, targetRef, landing)
	}

	callerInside := wtPath != "" && pathIsWithinDir(wtPath, worktree.CanonicalPath(workDir))
	baseDir := topo.MainRoot
	if baseDir == "" {
		baseDir = filepath.Dir(topo.CommonDir)
	}

	if parsed.dryRun {
		out := closeOutOutput{
			DryRun:         true,
			FetchSkipped:   landing.FetchSkipped,
			DeliveryMerged: true,
			Branch:         branch,
			TargetRef:      targetRef,
			LocalHeadOID:   localHeadOID,
			WorktreePath:   wtPath,
			Landing:        landing,
		}
		if callerInside {
			out.Reason = "caller_inside_worktree"
			out.SwitchToDir = baseDir
			out.FollowupCommand = buildCloseOutFollowupCommand(branch, parsed)
		}
		return writeEnvelopeJSON(ctx.Stdout, "close-out", out, nil)
	}

	// Step ⑤: Location-aware cleanup (B4).
	if callerInside {
		var remoteClean *pr.CleanRemoteResult
		remoteRemoved := false
		if !parsed.keepRemoteBranch {
			rc, rcErr := pr.CleanRemoteBranch(bg, execRunner, repo.Root, eff.Repo.MergeMode, "origin", branch, localHeadOID)
			if rcErr != nil {
				return rcErr
			}
			remoteClean = &rc
			remoteRemoved = rc.Removed
		}
		// Preserve worktree directory, local branch refs/heads/<br>, and <slug>.json / cr-snapshot/
		// so follow-up `mdf close-out --branch <br>` from outside inherits TargetRef (e.g. support/1.0)!
		return writeEnvelopeJSON(ctx.Stdout, "close-out", closeOutOutput{
			DeliveryMerged:      true,
			Branch:              branch,
			TargetRef:           targetRef,
			LocalHeadOID:        localHeadOID,
			WorktreePath:        wtPath,
			WorktreeRemoved:     false,
			LocalBranchRemoved:  false,
			RemoteBranchRemoved: remoteRemoved,
			RemoteClean:         remoteClean,
			StateRemoved:        false,
			Reason:              "caller_inside_worktree",
			SwitchToDir:         baseDir,
			FollowupCommand:     buildCloseOutFollowupCommand(branch, parsed),
			Landing:             landing,
		}, nil)
	}

	// Caller is outside the target delivery worktree.
	// Execute remote lease cleanup BEFORE local destructive steps so remote lease conflict (N12)
	// leaves local worktree and local branch 100% intact.
	var remoteClean *pr.CleanRemoteResult
	remoteRemoved := false
	if !parsed.keepRemoteBranch {
		rc, rcErr := pr.CleanRemoteBranch(bg, execRunner, repo.Root, eff.Repo.MergeMode, "origin", branch, localHeadOID)
		if rcErr != nil {
			return rcErr
		}
		remoteClean = &rc
		remoteRemoved = rc.Removed
	}

	wtRemoved := false
	if wtPath != "" {
		// RequireMergedInto: "" so Merge/FF/Squash/Rebase landings already confirmed by CheckLanding succeed (B4).
		if _, err := worktree.CleanWorktree(worktree.CleanOptions{
			CallerDir:         workDir,
			WorktreePath:      wtPath,
			ExpectedBranch:    branch,
			ExpectedHeadOID:   localHeadOID,
			RequireMergedInto: "",
			RepoConfig:        &eff.Repo,
			Runner:            gitRunner,
		}); err != nil {
			return err
		}
		wtRemoved = true
	}

	localRemoved := false
	if !parsed.keepLocalBranch {
		delRes, dErr := gitRunner.Run(topo.CommonDir, nil, "update-ref", "-d", "refs/heads/"+branch, localHeadOID)
		if dErr != nil {
			return errcode.Wrap(errcode.ErrInternal, "delete local branch", dErr)
		}
		if delRes.ExitCode != 0 {
			return errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("failed to delete local branch %q at expected %s: %s", branch, localHeadOID, strings.TrimSpace(string(delRes.Stderr))))
		}
		localRemoved = true
	}

	stateRemoved := removeDeliveryState(topo.CommonDir, slug)

	return writeEnvelopeJSON(ctx.Stdout, "close-out", closeOutOutput{
		DeliveryMerged:      true,
		Branch:              branch,
		TargetRef:           targetRef,
		LocalHeadOID:        localHeadOID,
		WorktreePath:        wtPath,
		WorktreeRemoved:     wtRemoved,
		LocalBranchRemoved:  localRemoved,
		RemoteBranchRemoved: remoteRemoved,
		RemoteClean:         remoteClean,
		StateRemoved:        stateRemoved,
		Landing:             landing,
	}, nil)
}

func resolveCloseOutPRClient(deps prWatchDeps, gitRunner gitprobe.GitRunner, execRunner forge.ExecRunner, repoRoot, workDir, explicitSlug string, explicitRef forge.RepoRef, prNumber int) (forge.PRClient, error) {
	if deps.Client != nil {
		return deps.Client, nil
	}
	if explicitSlug != "" {
		return &github.Client{
			Repo:    explicitRef,
			Runner:  execRunner,
			WorkDir: workDir,
		}, nil
	}
	res, gErr := gitRunner.Run(repoRoot, nil, "--no-optional-locks", "config", "--get", "remote.origin.url")
	if gErr != nil {
		return nil, errcode.Wrap(errcode.ErrForgeUnavailable, "failed to read remote.origin.url", gErr)
	}
	rawURL := strings.TrimSpace(string(res.Stdout))
	if res.ExitCode != 0 || rawURL == "" {
		return nil, errcode.New(errcode.ErrForgeUnavailable, "remote 'origin' is not configured")
	}
	if parsedRef, ok := forge.ParseGitHubRemote(rawURL); ok {
		return &github.Client{
			Repo:    parsedRef,
			Runner:  execRunner,
			WorkDir: workDir,
		}, nil
	}
	if prNumber > 0 {
		return nil, errcode.New(errcode.ErrForgeUnavailable, "explicit --pr requires a GitHub remote.origin.url or --repo <owner/repo>")
	}
	// Non-GitHub remote (e.g. local bare remote in isolated testing): CheckLanding still fetches
	// and checks git ancestry + merge parent without requiring GitHub API.
	return nil, nil
}

func notMergedError(branch, targetRef string, landing pr.LandingState) error {
	switch {
	case landing.UnpushedAheadOfPR:
		return errcode.New(errcode.ErrNotMerged, fmt.Sprintf("branch %q (%s) has local unpushed commits ahead of merged PR head (%s); refusing to delete", branch, landing.LocalHeadOID, landing.Pull.HeadSHA))
	case landing.ClosedUnmerged:
		return errcode.New(errcode.ErrNotMerged, fmt.Sprintf("PR for branch %q was closed without merging into %q", branch, targetRef))
	case landing.ZeroCommitBranch:
		return errcode.New(errcode.ErrNotMerged, fmt.Sprintf("branch %q has zero commits ahead of its initial base and no merged PR", branch))
	default:
		return errcode.New(errcode.ErrNotMerged, fmt.Sprintf("branch %q (%s) is not confirmed merged into %q", branch, landing.LocalHeadOID, targetRef))
	}
}

func pathIsWithinDir(base, candidate string) bool {
	rel, err := filepath.Rel(base, candidate)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func buildCloseOutFollowupCommand(branch string, parsed closeOutArgs) string {
	parts := []string{"mdf", "close-out", "--branch", quoteShellArg(branch)}
	if parsed.prNumber > 0 {
		parts = append(parts, "--pr", strconv.Itoa(parsed.prNumber))
	}
	if parsed.repoSlug != "" {
		parts = append(parts, "--repo", quoteShellArg(parsed.repoSlug))
	}
	if parsed.keepRemoteBranch {
		parts = append(parts, "--keep-remote-branch")
	}
	if parsed.keepLocalBranch {
		parts = append(parts, "--keep-local-branch")
	}
	if parsed.dryRun {
		parts = append(parts, "--dry-run")
	}
	return strings.Join(parts, " ")
}

func quoteShellArg(s string) string {
	if s == "" {
		return "''"
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '/' || c == '+' || c == '-') {
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}

func removeDeliveryState(commonDir, slug string) bool {
	removed := false
	if p, err := store.DeliveryPath(commonDir, slug); err == nil {
		if rmErr := os.Remove(p); rmErr == nil {
			removed = true
		}
	}
	// Also remove per-slug directory (e.g. <commonDir>/mdf/deliveries/<slug>/cr-snapshot).
	if commonDir != "" && store.ValidateSlug(slug) == nil {
		slugDir := filepath.Join(commonDir, "mdf", "deliveries", slug)
		if info, err := os.Stat(slugDir); err == nil && info.IsDir() {
			if os.RemoveAll(slugDir) == nil {
				removed = true
			}
		}
	}
	return removed
}
