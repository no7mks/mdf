package main

import (
	"bytes"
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
		Usage:   "mdf close-out [--branch <name>] [--into <branch>] [--pr <num>] [--repo <o/r>] [--keep-remote-branch] [--keep-local-branch] [--dry-run]",
		Run: func(ctx *Context, args []string) error {
			return runCloseOut(ctx, args, deps)
		},
	}
}

type closeOutArgs struct {
	branch           string
	into             string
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
		case "--into":
			if err := markOnce(name); err != nil {
				return closeOutArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return closeOutArgs{}, err
			}
			if err := config.ValidateBareBranchName(val); err != nil {
				return closeOutArgs{}, err
			}
			out.into = val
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
	Retained            bool                  `json:"retained,omitempty"`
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
	// Step ①: Parse args and resolve topology first (supports normal, linked, and bare repositories).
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

	topo, err := worktree.ResolveTopology(workDir, gitRunner)
	if err != nil {
		return err
	}

	deployPath := worktree.CanonicalPath(filepath.Join(topo.WorktreesDir, "deploy"))
	branch := parsed.branch
	if branch == "" {
		if topo.CurrentIsBare || topo.CurrentRoot == "" {
			return errcode.New(errcode.ErrWorktreeProtected, "cannot close-out from a bare repository without --branch <delivery-branch>")
		}
		curCanon := worktree.CanonicalPath(topo.CurrentRoot)
		if !topo.MainIsBare && curCanon == worktree.CanonicalPath(topo.MainRoot) {
			return errcode.New(errcode.ErrWorktreeProtected, "cannot close-out the main worktree without --branch <delivery-branch>")
		}
		if curCanon == deployPath {
			return errcode.New(errcode.ErrWorktreeProtected, "cannot close-out persistent deploy worktree")
		}
		res, gErr := gitRunner.Run(topo.CurrentRoot, nil, "--no-optional-locks", "symbolic-ref", "--quiet", "HEAD")
		if gErr != nil {
			return errcode.Wrap(errcode.ErrInternal, "resolve current branch", gErr)
		}
		fullRef := strings.TrimSpace(string(res.Stdout))
		if res.ExitCode != 0 || !strings.HasPrefix(fullRef, "refs/heads/") {
			return errcode.New(errcode.ErrWorktreeProtected, "cannot close-out detached or unborn HEAD (pass --branch <delivery-branch>)")
		}
		branch = strings.TrimPrefix(fullRef, "refs/heads/")
	}

	// Step ②: Resolve local branch commit H and load policy & symmetric pin EXCLUSIVELY from H.
	hRes, err := gitRunner.Run(topo.CommonDir, nil, "--no-optional-locks", "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}")
	if err != nil {
		return errcode.Wrap(errcode.ErrInternal, "resolve local branch HEAD", err)
	}
	localHeadOID := strings.TrimSpace(string(hRes.Stdout))
	if hRes.ExitCode != 0 || !forge.IsValidSHA40(localHeadOID) {
		return errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("local branch %q not found", branch))
	}

	repoCfg, err := loadRepoConfigAndPinFromCommit(gitRunner, topo.CommonDir, localHeadOID)
	if err != nil {
		return err
	}
	if repoCfg.MergeMode == "local" && (parsed.prNumber > 0 || parsed.repoSlug != "") {
		return errcode.New(errcode.ErrInvalidUsage, "flags --pr and --repo are forbidden when merge_mode is 'local'")
	}

	// Step ③: Resolve target branch (explicit --into > valid meta.TargetRef > H.Trunk) & enforce N3 / same-source guard.
	stateKey, err := store.BranchStateKey(branch)
	if err != nil {
		return errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot derive delivery state key for branch %q", branch))
	}
	meta, hasMeta := readDeliveryMetaForBranch(topo.CommonDir, branch)

	var targetRef string
	switch {
	case parsed.into != "":
		targetRef = parsed.into
	case hasMeta && meta.TargetRef != "":
		if err := config.ValidateBareBranchName(meta.TargetRef); err != nil {
			return err
		}
		targetRef = meta.TargetRef
	default:
		targetRef = repoCfg.Trunk
	}

	if parsed.into != "" && branch == targetRef {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("delivery branch %q cannot close-out into itself (%q)", branch, targetRef))
	}
	kind := scope.ClassifyBranch(branch, false, false, "", repoCfg)
	if kind == scope.BranchPermanent || kind == scope.BranchDeploy || strings.EqualFold(branch, "deploy") {
		return errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot close-out protected %s branch %q", kind, branch))
	}
	if branch == targetRef {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("delivery branch %q cannot close-out into itself (%q); pass --into <other> or run 'mdf to --target <other>'", branch, targetRef))
	}

	// Step ④: Structural checks, contradictory metadata rejection, provenance & private GitDir tree-delete auth.
	var targetWT *worktree.WorktreeEntry
	wtMatchCount := 0
	for i := range topo.Worktrees {
		wt := &topo.Worktrees[i]
		if wt.Bare {
			continue
		}
		if wt.Branch == branch {
			wtMatchCount++
			targetWT = wt
		}
	}
	if wtMatchCount > 1 {
		return errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("branch %q is checked out in %d worktrees; refusing ambiguous cleanup", branch, wtMatchCount))
	}
	if hasMeta {
		if (meta.Branch != "" && meta.Branch != branch) || (!meta.CreatedByMDF && meta.Branch != "") {
			return errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("delivery metadata mismatch for branch %q", branch))
		}
	}

	provenBranchByMeta := false
	if hasMeta && meta.CreatedByMDF && meta.Branch == branch {
		if meta.BaseOID == "" {
			provenBranchByMeta = true
		} else {
			ancOK, ancErr := isCommitAncestor(gitRunner, topo.CommonDir, meta.BaseOID, localHeadOID)
			if ancErr != nil {
				return ancErr
			}
			provenBranchByMeta = ancOK
		}
	}

	var wtPath string
	canDeleteTree := false
	if targetWT != nil {
		wtPath = worktree.CanonicalPath(targetWT.Path)
		if provenBranchByMeta && !targetWT.Locked && !targetWT.Prunable &&
			(topo.MainIsBare || wtPath != worktree.CanonicalPath(topo.MainRoot)) &&
			wtPath != deployPath {
			if wtRepo, discErr := gitprobe.DiscoverRepo(wtPath); discErr == nil &&
				worktree.CanonicalPath(wtRepo.CommonDir) == topo.CommonDir &&
				worktree.VerifyWorktreeAuth(wtRepo.GitDir, topo.CommonDir, branch, wtPath) {
				canDeleteTree = true
			}
		}
	}

	// Pre-fetch cleanliness guard ONLY when this worktree is authorized for deletion (preserves N8 zero-fetch).
	if canDeleteTree {
		if _, err := worktree.CheckWorktreeClean(worktree.CleanOptions{
			CallerDir:         workDir,
			WorktreePath:      wtPath,
			ExpectedBranch:    branch,
			ExpectedHeadOID:   localHeadOID,
			RequireMergedInto: "",
			RepoConfig:        &repoCfg,
			Runner:            gitRunner,
		}); err != nil {
			return err
		}
	}

	gitOpDir := topo.CommonDir
	if topo.CurrentRoot != "" && !topo.CurrentIsBare {
		gitOpDir = topo.CurrentRoot
	}

	var client forge.PRClient
	if repoCfg.MergeMode == "pr" {
		c, cErr := resolveCloseOutPRClient(deps, gitRunner, execRunner, topo.CommonDir, workDir, parsed.repoSlug, parsed.repoRef, parsed.prNumber)
		if cErr != nil {
			return cErr
		}
		client = c
	}

	// If neither MDF metadata provenance nor a PR client exists, provenBranch cannot become true:
	// reject BEFORE any git fetch (covers N15 and pure-bare wiped-cache fixtures with zero network/writes).
	if !provenBranchByMeta && client == nil {
		return errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("branch %q has no MDF delivery provenance; refusing to delete non-delivery asset", branch))
	}

	// Step ⑤: Landing confirmation (zero verify/cr/fa/check reruns).
	bg := context.Background()
	landing, err := pr.CheckLanding(bg, pr.CheckLandingOptions{
		WorkDir:      gitOpDir,
		MergeMode:    repoCfg.MergeMode,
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

	provenBranchByPR := false
	if landing.Pull != nil && landing.Pull.SameRepo && landing.Pull.Merged &&
		landing.Pull.BaseRef == targetRef && landing.Pull.HeadRef == branch &&
		landing.Pull.HeadSHA == localHeadOID && forge.IsValidSHA40(landing.Pull.MergeCommitSHA) &&
		landing.TargetTipOID != "" {
		ancOK, ancErr := isCommitAncestor(gitRunner, topo.CommonDir, landing.Pull.MergeCommitSHA, landing.TargetTipOID)
		if ancErr != nil {
			return ancErr
		}
		provenBranchByPR = ancOK
	}

	provenBranch := provenBranchByMeta || provenBranchByPR
	if !provenBranch {
		return errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("branch %q has no confirmed MDF or merged-PR delivery provenance; refusing to delete non-delivery asset", branch))
	}
	if !landing.Merged {
		return notMergedError(branch, targetRef, landing)
	}

	// Step ⑥: Three-branch cleanup verdict (strict separation of confirmed landing vs tree-delete authorization).
	// Branch 2: provenBranch && targetWT != nil && !canDeleteTree -> retain local tree & branch, exit 0 (never spin on caller_inside_worktree!).
	if targetWT != nil && !canDeleteTree {
		if parsed.dryRun {
			return writeEnvelopeJSON(ctx.Stdout, "close-out", closeOutOutput{
				DryRun:         true,
				FetchSkipped:   landing.FetchSkipped,
				DeliveryMerged: true,
				Retained:       true,
				Branch:         branch,
				TargetRef:      targetRef,
				LocalHeadOID:   localHeadOID,
				WorktreePath:   wtPath,
				Reason:         "worktree_provenance_unconfirmed",
				Landing:        landing,
			}, nil)
		}
		var remoteClean *pr.CleanRemoteResult
		remoteRemoved := false
		if !parsed.keepRemoteBranch {
			rc, rcErr := pr.CleanRemoteBranch(bg, execRunner, gitOpDir, repoCfg.MergeMode, "origin", branch, localHeadOID)
			if rcErr != nil {
				return rcErr
			}
			remoteClean = &rc
			remoteRemoved = rc.Removed
		}
		return writeEnvelopeJSON(ctx.Stdout, "close-out", closeOutOutput{
			DeliveryMerged:      true,
			Retained:            true,
			Branch:              branch,
			TargetRef:           targetRef,
			LocalHeadOID:        localHeadOID,
			WorktreePath:        wtPath,
			WorktreeRemoved:     false,
			LocalBranchRemoved:  false,
			RemoteBranchRemoved: remoteRemoved,
			RemoteClean:         remoteClean,
			StateRemoved:        false,
			Reason:              "worktree_provenance_unconfirmed",
			Landing:             landing,
		}, nil)
	}

	// Only authorized deletable trees enter caller_inside_worktree follow-up flow.
	callerInside := canDeleteTree && wtPath != "" && pathIsWithinDir(wtPath, worktree.CanonicalPath(workDir))
	baseDir := topo.MainRoot
	if topo.MainIsBare || baseDir == "" {
		baseDir = topo.CommonDir
	}
	followupCmd := buildCloseOutFollowupCommand(branch, parsed)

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
			out.FollowupCommand = followupCmd
		}
		return writeEnvelopeJSON(ctx.Stdout, "close-out", out, nil)
	}

	if callerInside {
		var remoteClean *pr.CleanRemoteResult
		remoteRemoved := false
		if !parsed.keepRemoteBranch {
			rc, rcErr := pr.CleanRemoteBranch(bg, execRunner, gitOpDir, repoCfg.MergeMode, "origin", branch, localHeadOID)
			if rcErr != nil {
				return rcErr
			}
			remoteClean = &rc
			remoteRemoved = rc.Removed
		}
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
			FollowupCommand:     followupCmd,
			Landing:             landing,
		}, nil)
	}

	// Branch 3: canDeleteTree (outside) or provenBranch && targetWT == nil.
	// Execute remote lease cleanup BEFORE local destructive steps (preserves N12).
	var remoteClean *pr.CleanRemoteResult
	remoteRemoved := false
	if !parsed.keepRemoteBranch {
		rc, rcErr := pr.CleanRemoteBranch(bg, execRunner, gitOpDir, repoCfg.MergeMode, "origin", branch, localHeadOID)
		if rcErr != nil {
			return rcErr
		}
		remoteClean = &rc
		remoteRemoved = rc.Removed
	}

	wtRemoved := false
	if canDeleteTree {
		if _, err := worktree.CleanWorktree(worktree.CleanOptions{
			CallerDir:         workDir,
			WorktreePath:      wtPath,
			ExpectedBranch:    branch,
			ExpectedHeadOID:   localHeadOID,
			RequireMergedInto: "",
			RepoConfig:        &repoCfg,
			Runner:            gitRunner,
		}); err != nil {
			return err
		}
		wtRemoved = true
	}

	localRemoved := false
	stateRemoved := false
	if !parsed.keepLocalBranch {
		delRes, dErr := gitRunner.Run(topo.CommonDir, nil, "update-ref", "-d", "refs/heads/"+branch, localHeadOID)
		if dErr != nil {
			return errcode.Wrap(errcode.ErrInternal, "delete local branch", dErr)
		}
		if delRes.ExitCode != 0 {
			return errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("failed to delete local branch %q at expected %s: %s", branch, localHeadOID, strings.TrimSpace(string(delRes.Stderr))))
		}
		localRemoved = true
		stateRemoved = removeDeliveryState(topo.CommonDir, stateKey)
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
		Landing:             landing,
	}, nil)
}

func loadRepoConfigAndPinFromCommit(r gitprobe.GitRunner, commonDir, commitOID string) (config.RepoConfig, error) {
	lsRes, err := r.Run(commonDir, nil,
		"--no-optional-locks", "ls-tree", "-z", commitOID, "--",
		".mdf/config.yaml",
		".agents/skills/mdf/boot.sh",
		".agents/skills/mdf/boot.ps1",
	)
	if err != nil {
		return config.RepoConfig{}, err
	}
	if lsRes.ExitCode != 0 {
		return config.RepoConfig{}, errcode.New(errcode.ErrInternal, fmt.Sprintf("git ls-tree %s failed: %s", commitOID, strings.TrimSpace(string(lsRes.Stderr))))
	}

	type treeItem struct {
		mode string
		oid  string
	}
	found := make(map[string]treeItem)
	for _, rec := range bytes.Split(lsRes.Stdout, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		tab := bytes.IndexByte(rec, '\t')
		if tab < 0 {
			continue
		}
		meta := strings.Fields(string(rec[:tab]))
		if len(meta) < 3 {
			continue
		}
		found[string(rec[tab+1:])] = treeItem{mode: meta[0], oid: meta[2]}
	}

	readBlob := func(oid string) ([]byte, error) {
		res, gErr := r.Run(commonDir, nil, "--no-optional-locks", "cat-file", "blob", oid)
		if gErr != nil {
			return nil, gErr
		}
		if res.ExitCode != 0 {
			return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("git cat-file blob %s failed: %s", oid, strings.TrimSpace(string(res.Stderr))))
		}
		return res.Stdout, nil
	}

	repoCfg := config.DefaultRepoConfig()
	if cfgItem, ok := found[".mdf/config.yaml"]; ok {
		if cfgItem.mode != "100644" && cfgItem.mode != "100755" {
			return config.RepoConfig{}, errcode.New(errcode.ErrConfigInvalid, ".mdf/config.yaml in commit H must be a regular file")
		}
		data, bErr := readBlob(cfgItem.oid)
		if bErr != nil {
			return config.RepoConfig{}, bErr
		}
		parsed, pErr := config.ParseRepoConfigBytes(data)
		if pErr != nil {
			return config.RepoConfig{}, pErr
		}
		repoCfg = parsed
	}

	var thin config.ThinEntryState
	if shItem, ok := found[".agents/skills/mdf/boot.sh"]; ok {
		thin.BootShPresent = true
		if shItem.mode != "100644" && shItem.mode != "100755" {
			thin.BootShNonRegular = true
		} else {
			data, bErr := readBlob(shItem.oid)
			if bErr != nil {
				return config.RepoConfig{}, bErr
			}
			if ver, sum, ok := config.ExtractBootShPin(string(data)); ok {
				thin.BootShVersion = ver
				thin.BootShChecksums = sum
			} else {
				thin.BootShInvalidAnchor = true
			}
		}
	}
	if psItem, ok := found[".agents/skills/mdf/boot.ps1"]; ok {
		thin.BootPs1Present = true
		if psItem.mode != "100644" && psItem.mode != "100755" {
			thin.BootPs1NonRegular = true
		} else {
			data, bErr := readBlob(psItem.oid)
			if bErr != nil {
				return config.RepoConfig{}, bErr
			}
			if ver, sum, ok := config.ExtractBootPs1Pin(string(data)); ok {
				thin.BootPs1Version = ver
				thin.BootPs1Checksums = sum
			} else {
				thin.BootPs1InvalidAnchor = true
			}
		}
	}

	if err := config.ValidateSymmetricPin(repoCfg, thin); err != nil {
		return config.RepoConfig{}, err
	}
	return repoCfg, nil
}

func isCommitAncestor(r gitprobe.GitRunner, commonDir, anc, desc string) (bool, error) {
	if !forge.IsValidSHA40(anc) || !forge.IsValidSHA40(desc) {
		return false, nil
	}
	res, err := r.Run(commonDir, nil, "--no-optional-locks", "merge-base", "--is-ancestor", anc, desc)
	if err != nil {
		return false, err
	}
	return res.ExitCode == 0, nil
}

func buildCloseOutFollowupCommand(branch string, parsed closeOutArgs) string {
	argv := []string{"mdf", "close-out", "--branch", branch}
	if parsed.into != "" {
		argv = append(argv, "--into", parsed.into)
	}
	if parsed.prNumber > 0 {
		argv = append(argv, "--pr", strconv.Itoa(parsed.prNumber))
	}
	if parsed.repoSlug != "" {
		argv = append(argv, "--repo", parsed.repoSlug)
	}
	if parsed.keepLocalBranch {
		argv = append(argv, "--keep-local-branch")
	}
	if parsed.keepRemoteBranch {
		argv = append(argv, "--keep-remote-branch")
	}
	if parsed.dryRun {
		argv = append(argv, "--dry-run")
	}
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		quoted[i] = shellQuoteArg(arg)
	}
	return strings.Join(quoted, " ")
}

func shellQuoteArg(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == '-' || c == '/' || c == '@' || c == ':' || c == '='
		if !ok {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func resolveCloseOutPRClient(deps prWatchDeps, gitRunner gitprobe.GitRunner, execRunner forge.ExecRunner, gitDir, workDir, explicitSlug string, explicitRef forge.RepoRef, prNumber int) (forge.PRClient, error) {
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
	res, gErr := gitRunner.Run(gitDir, nil, "--no-optional-locks", "config", "--get", "remote.origin.url")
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

func removeDeliveryState(commonDir, stateKey string) bool {
	removed := false
	if p, err := store.DeliveryPath(commonDir, stateKey); err == nil {
		if rmErr := os.Remove(p); rmErr == nil {
			removed = true
		}
	}
	// Also remove per-state-key directory (e.g. <commonDir>/mdf/deliveries/<state_key>/cr-snapshot).
	if commonDir != "" && store.ValidateSlug(stateKey) == nil {
		stateDir := filepath.Join(commonDir, "mdf", "deliveries", stateKey)
		if info, err := os.Stat(stateDir); err == nil && info.IsDir() {
			if os.RemoveAll(stateDir) == nil {
				removed = true
			}
		}
	}
	return removed
}
