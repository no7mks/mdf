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
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/pr"
	"github.com/no7mks/mdf/internal/release"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/store"
	"github.com/no7mks/mdf/internal/workitem"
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
		Summary: "确证远端或本地已合入后零业务重跑安全清理交付 worktree、分支与本地缓存，并保守同步工作项关单",
		Usage:   "mdf close-out [--branch <name>] [--pr <num>] [--repo <o/r>] [--keep-remote-branch] [--keep-local-branch] [--partial] [--keep-issue-open] [--close-reason <done|not-planned|duplicate>] [--duplicate-of <#id>] [--dry-run]",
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
	partial          bool
	keepIssueOpen    bool
	closeReason      string
	duplicateOf      string
	dryRun           bool
}

func parseCloseOutArgs(args []string) (closeOutArgs, error) {
	var out closeOutArgs
	fc := newFlagCursor(args)
	for fc.i = 0; fc.i < len(args); fc.i++ {
		raw := args[fc.i]
		if !strings.HasPrefix(raw, "-") {
			return closeOutArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unexpected positional argument %q for close-out", raw))
		}
		name, inline, hasInline := splitFlag(raw)
		switch name {
		case "--branch":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return closeOutArgs{}, err
			}
			if err := config.ValidateTargetRef(val); err != nil {
				return closeOutArgs{}, err
			}
			out.branch = val
		case "--pr":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return closeOutArgs{}, err
			}
			n, err := strconv.Atoi(val)
			if err != nil || n <= 0 {
				return closeOutArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --pr value %q (must be positive integer)", val))
			}
			out.prNumber = n
		case "--repo":
			slug, ref, err := fc.repoFlag(inline, hasInline)
			if err != nil {
				return closeOutArgs{}, err
			}
			out.repoSlug = slug
			out.repoRef = ref
		case "--keep-remote-branch":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return closeOutArgs{}, err
			}
			out.keepRemoteBranch = true
		case "--keep-local-branch":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return closeOutArgs{}, err
			}
			out.keepLocalBranch = true
		case "--dry-run":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return closeOutArgs{}, err
			}
			out.dryRun = true
		case "--partial":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return closeOutArgs{}, err
			}
			out.partial = true
		case "--keep-issue-open":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return closeOutArgs{}, err
			}
			out.keepIssueOpen = true
		case "--close-reason":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return closeOutArgs{}, err
			}
			val = strings.ToLower(strings.TrimSpace(val))
			switch val {
			case "done", "not-planned", "duplicate":
				out.closeReason = val
			default:
				return closeOutArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --close-reason %q (expected done, not-planned, or duplicate)", val))
			}
		case "--duplicate-of":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return closeOutArgs{}, err
			}
			norm, err := workitem.NormalizeRef(val)
			if err != nil {
				return closeOutArgs{}, err
			}
			out.duplicateOf = norm
		default:
			return closeOutArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for close-out", raw))
		}
	}
	if out.duplicateOf != "" && out.closeReason != "duplicate" {
		return closeOutArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --duplicate-of requires --close-reason duplicate")
	}
	return out, nil
}

type targetSyncHint struct {
	Status       string `json:"status"`
	AheadCount   int    `json:"ahead_count,omitempty"`
	BehindCount  int    `json:"behind_count,omitempty"`
	CheckedOut   bool   `json:"checked_out"`
	WorktreePath string `json:"worktree_path,omitempty"`
	SyncCommand  string `json:"sync_command,omitempty"`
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
	IssueRef            string                `json:"issue_ref,omitempty"`
	IssueClosed         bool                  `json:"issue_closed"`
	IssueStatus         string                `json:"issue_status,omitempty"`
	Reason              string                `json:"reason,omitempty"`
	SwitchToDir         string                `json:"switch_to_dir,omitempty"`
	FollowupCommand     string                `json:"followup_command,omitempty"`
	TargetSync          *targetSyncHint       `json:"target_sync,omitempty"`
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

	// Guard unpublished release/* branches BEFORE CheckLanding so cache-wiped cutpoints or
	// un-tagged manual merges can never be falsely closed out or trigger mutating fetches (#49, #117).
	if release.IsReleaseBranch(branch) {
		checkRemoteTag := eff.Repo.MergeMode == "pr" && !parsed.dryRun
		if isUnpublishedReleaseBranch(repo, branch, targetRef, slug, gitRunner, checkRemoteTag) {
			bareVer, _ := release.ParseReleaseBranch(branch)
			return errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("release branch %q is not published (no annotated tag v%s found); run 'mdf publish' before close-out", branch, bareVer))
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

	// Capture work item binding BEFORE removing <slug>.json so close-out never loses binding metadata.
	binding, _, _ := workitem.ReadDeliveryBinding(topo.CommonDir, slug)

	stateRemoved := removeDeliveryState(topo.CommonDir, slug)

	wiClient := resolveWorkItemClientForDelivery(client, gitRunner, execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef)
	issueRef, issueClosed, issueStatus, closeWarnings := closeOutWorkItemConservative(bg, wiClient, binding, meta.IssueRef, landing.Pull, parsed)

	var (
		targetSync   *targetSyncHint
		syncWarnings []string
	)
	if eff.Repo.MergeMode == "pr" && !landing.FetchSkipped && forge.IsValidSHA40(landing.TargetTipOID) {
		targetSync, syncWarnings = inspectTargetSync(gitRunner, topo, targetRef, landing.TargetTipOID)
	}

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
		IssueRef:            issueRef,
		IssueClosed:         issueClosed,
		IssueStatus:         issueStatus,
		TargetSync:          targetSync,
		Landing:             landing,
	}, mergeUniqueWarnings(closeWarnings, syncWarnings))
}

func inspectTargetSync(gitRunner gitprobe.GitRunner, topo worktree.Topology, targetRef, remoteTipOID string) (*targetSyncHint, []string) {
	lRes, err := gitRunner.Run(topo.CommonDir, nil, "--no-optional-locks", "rev-parse", "--verify", "--quiet", "refs/heads/"+targetRef+"^{commit}")
	if err != nil || lRes.ExitCode != 0 {
		return nil, nil
	}
	localOID := strings.TrimSpace(string(lRes.Stdout))
	if !forge.IsValidSHA40(localOID) || localOID == remoteTipOID {
		return nil, nil
	}
	cntRes, err := gitRunner.Run(topo.CommonDir, nil, "--no-optional-locks", "rev-list", "--left-right", "--count", localOID+"..."+remoteTipOID)
	if err != nil || cntRes.ExitCode != 0 {
		return nil, nil
	}
	fields := strings.Fields(strings.TrimSpace(string(cntRes.Stdout)))
	if len(fields) != 2 {
		return nil, nil
	}
	ahead, errA := strconv.Atoi(fields[0])
	behind, errB := strconv.Atoi(fields[1])
	if errA != nil || errB != nil || (ahead == 0 && behind == 0) {
		return nil, nil
	}

	checkedOut := false
	wtPath := ""
	for _, wt := range topo.Worktrees {
		if wt.Branch == targetRef && !wt.Bare {
			checkedOut = true
			wtPath = worktree.CanonicalPath(wt.Path)
			break
		}
	}
	baseDir := worktree.CanonicalPath(topo.MainRoot)
	if baseDir == "" {
		baseDir = worktree.CanonicalPath(topo.CommonDir)
	}
	dir := baseDir
	if checkedOut {
		dir = wtPath
	}

	switch {
	case ahead == 0 && behind > 0:
		var syncCmd, warn string
		if checkedOut {
			syncCmd = fmt.Sprintf("git -C %s merge --ff-only --no-overwrite-ignore %s", quoteShellArg(wtPath), quoteShellArg("origin/"+targetRef))
			warn = fmt.Sprintf("local %s in %s is behind origin/%s by %d commit(s); run `%s` to fast-forward safely (main worktree untouched)", targetRef, wtPath, targetRef, behind, syncCmd)
		} else {
			syncCmd = fmt.Sprintf("git -C %s update-ref %s %s %s", quoteShellArg(baseDir), quoteShellArg("refs/heads/"+targetRef), remoteTipOID, localOID)
			warn = fmt.Sprintf("local %s (not checked out) is behind origin/%s by %d commit(s); run `%s` to fast-forward safely (main worktree untouched)", targetRef, targetRef, behind, syncCmd)
		}
		return &targetSyncHint{
			Status:       "behind",
			BehindCount:  behind,
			CheckedOut:   checkedOut,
			WorktreePath: dir,
			SyncCommand:  syncCmd,
		}, []string{warn}
	case ahead > 0 && behind > 0:
		warn := fmt.Sprintf("local %s in %s has diverged from origin/%s (ahead %d, behind %d; cannot fast-forward); inspect local commits with `git -C %s log --oneline %s` before syncing (main worktree untouched)", targetRef, dir, targetRef, ahead, behind, quoteShellArg(dir), quoteShellArg("origin/"+targetRef+".."+targetRef))
		return &targetSyncHint{
			Status:       "diverged",
			AheadCount:   ahead,
			BehindCount:  behind,
			CheckedOut:   checkedOut,
			WorktreePath: dir,
		}, []string{warn}
	default:
		warn := fmt.Sprintf("local %s in %s is ahead of origin/%s by %d commit(s); main worktree untouched", targetRef, dir, targetRef, ahead)
		return &targetSyncHint{
			Status:       "ahead",
			AheadCount:   ahead,
			CheckedOut:   checkedOut,
			WorktreePath: dir,
		}, []string{warn}
	}
}

func closeOutWorkItemConservative(
	ctx context.Context,
	client forge.WorkItemClient,
	binding workitem.DeliveryBinding,
	metaIssueRef string,
	pull *forge.PullRequest,
	parsed closeOutArgs,
) (itemID string, closed bool, status string, warnings []string) {
	itemID = strings.TrimSpace(binding.ItemID)
	if itemID == "" {
		itemID = strings.TrimSpace(metaIssueRef)
	}
	if itemID == "" && pull != nil && client != nil {
		uID, unique, cands := workitem.RecoverUniqueItemRef(client, pull.Title, pull.Body)
		if unique {
			itemID = uID
		} else if len(cands) > 1 {
			warnings = append(warnings, fmt.Sprintf("multiple work items referenced in merged PR #%d (%s); skipping remote close to prevent misclose", pull.Number, strings.Join(cands, ", ")))
			return "", false, "", warnings
		}
	}
	if itemID == "" {
		return "", false, "", warnings
	}
	if parsed.partial || binding.Partial {
		warnings = append(warnings, fmt.Sprintf("partial delivery for %s; keeping work item open", itemID))
		return itemID, false, "", warnings
	}
	if parsed.keepIssueOpen {
		warnings = append(warnings, fmt.Sprintf("--keep-issue-open set for %s; keeping work item open", itemID))
		return itemID, false, "", warnings
	}
	if client == nil {
		warnings = append(warnings, fmt.Sprintf("forge workitem client unavailable for %s; keeping work item open", itemID))
		return itemID, false, "", warnings
	}

	item, err := client.GetWorkItem(ctx, itemID)
	if err != nil || item.SyncState != forge.SyncSynced {
		warnings = append(warnings, fmt.Sprintf("unable to verify full remote state of %s (sync=%s, err=%v); keeping work item open", itemID, item.SyncState, err))
		return itemID, false, "", warnings
	}
	if item.State == "closed" {
		return item.ID, false, string(item.Status), item.Warnings
	}
	if !item.Capabilities.CanClose {
		warnings = append(warnings, fmt.Sprintf("viewer lacks permission to close %s; keeping work item open", item.ID))
		return item.ID, false, string(item.Status), warnings
	}
	for _, sub := range item.SubIssues {
		if sub.State != "closed" {
			warnings = append(warnings, fmt.Sprintf("work item %s still has open sub-issue %s; keeping work item open", item.ID, sub.ID))
			return item.ID, false, string(item.Status), warnings
		}
	}

	excludePR := 0
	if pull != nil {
		excludePR = pull.Number
	}
	refPRs, refErr := client.ListOpenPRsReferencing(ctx, item.ID, excludePR)
	if refErr != nil || refPRs.SyncState != forge.SyncSynced {
		warnings = append(warnings, fmt.Sprintf("open PR reference query incomplete for %s (sync=%s, err=%v); keeping work item open", item.ID, refPRs.SyncState, refErr))
		return item.ID, false, string(item.Status), warnings
	}
	if len(refPRs.PRNumbers) > 0 {
		warnings = append(warnings, fmt.Sprintf("other open PR(s) %v still reference %s; keeping work item open", refPRs.PRNumbers, item.ID))
		return item.ID, false, string(item.Status), warnings
	}

	targetStatus := forge.StatusDone
	switch parsed.closeReason {
	case "not-planned":
		targetStatus = forge.StatusNotPlanned
	case "duplicate":
		targetStatus = forge.StatusDuplicate
	}
	closedItem, cErr := client.CloseWorkItem(ctx, item.ID, forge.CloseWorkItemInput{
		Status:      targetStatus,
		DuplicateOf: parsed.duplicateOf,
	})
	if cErr != nil {
		warnings = append(warnings, fmt.Sprintf("failed to close work item %s after local cleanup: %v", item.ID, cErr))
		return item.ID, false, string(item.Status), warnings
	}
	warnings = append(warnings, closedItem.Warnings...)
	return closedItem.ID, closedItem.State == "closed", string(closedItem.Status), warnings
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
	if parsed.partial {
		parts = append(parts, "--partial")
	}
	if parsed.keepIssueOpen {
		parts = append(parts, "--keep-issue-open")
	}
	if parsed.closeReason != "" {
		parts = append(parts, "--close-reason", quoteShellArg(parsed.closeReason))
	}
	if parsed.duplicateOf != "" {
		parts = append(parts, "--duplicate-of", quoteShellArg(parsed.duplicateOf))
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
