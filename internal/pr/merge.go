package pr

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
)

// LandingMode describes how a delivery branch head was confirmed landed on the target branch.
type LandingMode string

const (
	LandingNone           LandingMode = ""
	LandingMerge          LandingMode = "merge"
	LandingSquashOrRebase LandingMode = "squash_or_rebase"
	LandingLocal          LandingMode = "local"
)

// CheckLandingOptions configures CheckLanding across pr and local merge modes.
type CheckLandingOptions struct {
	WorkDir      string
	MergeMode    string // "pr" | "local" (required)
	Remote       string // default "origin"
	Branch       string // delivery source branch
	TargetRef    string // target branch name, e.g. "v4" or "support/1.0"
	LocalHeadOID string // 40-hex local HEAD OID
	InitialBase  string // optional DeliveryMeta.BaseOID ("" when cache absent)
	PRNumber     int    // optional explicit --pr <num>
	IsShallow    bool
	SkipFetch    bool // true ONLY for --dry-run (strictly 0 .git writes)
	Client       forge.PRClient
	Exec         forge.ExecRunner
}

// LandingState captures the confirmed landing outcome without conflating merge confirmation
// with cleanup authorization.
type LandingState struct {
	Merged               bool               `json:"merged"`
	Mode                 LandingMode        `json:"mode,omitempty"`
	LocalHeadOID         string             `json:"local_head_oid"`
	TargetRef            string             `json:"target_ref"`
	TargetTipOID         string             `json:"target_tip_oid,omitempty"`
	MergeCommitSHA       string             `json:"merge_commit_sha,omitempty"`
	HasTargetMergeParent bool               `json:"has_target_merge_parent,omitempty"`
	UnpushedAheadOfPR    bool               `json:"unpushed_ahead_of_pr,omitempty"`
	ClosedUnmerged       bool               `json:"closed_unmerged,omitempty"`
	ZeroCommitBranch     bool               `json:"zero_commit_branch,omitempty"`
	FetchSkipped         bool               `json:"fetch_skipped,omitempty"`
	Pull                 *forge.PullRequest `json:"pull,omitempty"`
}

// MergeOptions configures local --no-ff merge or remote PR API merge.
type MergeOptions struct {
	WorkDir      string
	MergeMode    string // "pr" | "local"
	Remote       string // default "origin"
	Branch       string
	TargetRef    string
	LocalHeadOID string
	InitialBase  string
	PRNumber     int
	Method       string // "", "merge", "squash", "rebase" (pr mode only)
	Message      string
	IsShallow    bool
	Client       forge.PRClient
	Exec         forge.ExecRunner
}

// MergeResult reports the outcome of pr.Merge.
type MergeResult struct {
	Mode           string       `json:"mode"`
	Merged         bool         `json:"merged"`
	AlreadyMerged  bool         `json:"already_merged,omitempty"`
	PRNumber       int          `json:"pr_number,omitempty"`
	Method         string       `json:"method,omitempty"`
	MergeCommitSHA string       `json:"merge_commit_sha,omitempty"`
	TargetRef      string       `json:"target_ref"`
	TargetTipOID   string       `json:"target_tip_oid,omitempty"`
	Landing        LandingState `json:"landing"`
}

// CleanRemoteResult reports the outcome of CleanRemoteBranch.
type CleanRemoteResult struct {
	Removed        bool `json:"removed"`
	AlreadyDeleted bool `json:"already_deleted,omitempty"`
	Skipped        bool `json:"skipped,omitempty"`
}

func defaultExec(e forge.ExecRunner) forge.ExecRunner {
	if e != nil {
		return e
	}
	return forge.OSExecRunner{}
}

func runGit(ctx context.Context, exec forge.ExecRunner, dir string, localMode bool, args ...string) (forge.ExecResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := defaultExec(exec).Run(ctx, dir, []string{"GIT_TERMINAL_PROMPT=0"}, nil, "git", args...)
	if err != nil {
		if localMode {
			if code, ok := errcode.CodeOf(err); ok && code == errcode.ErrForgeUnavailable {
				return forge.ExecResult{}, errcode.Wrap(errcode.ErrInternal, "git execution failed", err)
			}
		}
		return forge.ExecResult{}, err
	}
	return res, nil
}

func checkIsAncestor(ctx context.Context, exec forge.ExecRunner, dir string, localMode bool, anc, desc string) (bool, bool, error) {
	res, err := runGit(ctx, exec, dir, localMode, "--no-optional-locks", "merge-base", "--is-ancestor", anc, desc)
	if err != nil {
		return false, false, err
	}
	if res.ExitCode == 0 {
		return true, false, nil
	}
	if res.ExitCode == 1 {
		return false, false, nil
	}
	low := strings.ToLower(string(res.Stderr))
	if strings.Contains(low, "not a valid") || strings.Contains(low, "shallow") || strings.Contains(low, "bad object") {
		return false, true, nil
	}
	return false, false, errcode.New(errcode.ErrInternal, fmt.Sprintf("git merge-base --is-ancestor failed (exit %d): %s", res.ExitCode, strings.TrimSpace(string(res.Stderr))))
}

func hasCommonAncestor(ctx context.Context, exec forge.ExecRunner, dir string, localMode bool, a, b string) (bool, error) {
	res, err := runGit(ctx, exec, dir, localMode, "--no-optional-locks", "merge-base", a, b)
	if err != nil {
		return false, err
	}
	return res.ExitCode == 0, nil
}

// findMergeParentInTarget searches the first-parent chain of targetTip (excluding commits reachable from localHead)
// for a merge commit having localHead as a non-first parent (M^2 == localHead).
func findMergeParentInTarget(ctx context.Context, exec forge.ExecRunner, dir string, localMode bool, localHead, targetTip string) (string, bool, error) {
	if localHead == "" || targetTip == "" || localHead == targetTip {
		return "", false, nil
	}
	res, err := runGit(ctx, exec, dir, localMode, "--no-optional-locks", "rev-list", "--first-parent", "--parents", localHead+".."+targetTip)
	if err != nil {
		return "", false, err
	}
	if res.ExitCode != 0 {
		return "", false, nil
	}
	for _, line := range strings.Split(strings.TrimSpace(string(res.Stdout)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		for _, parent := range fields[2:] {
			if parent == localHead {
				return fields[0], true, nil
			}
		}
	}
	return "", false, nil
}

// CheckLanding confirms whether opts.LocalHeadOID has landed on opts.TargetRef under pr or local mode.
func CheckLanding(ctx context.Context, opts CheckLandingOptions) (LandingState, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.MergeMode != "pr" && opts.MergeMode != "local" {
		return LandingState{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid merge_mode %q (expected 'pr' or 'local')", opts.MergeMode))
	}
	if strings.TrimSpace(opts.TargetRef) == "" {
		return LandingState{}, errcode.New(errcode.ErrInvalidUsage, "target ref must not be empty")
	}
	if !forge.IsValidSHA40(opts.LocalHeadOID) {
		return LandingState{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid local head OID %q", opts.LocalHeadOID))
	}
	if opts.MergeMode == "local" {
		return checkLandingLocal(ctx, opts)
	}
	return checkLandingPR(ctx, opts)
}

func checkLandingLocal(ctx context.Context, opts CheckLandingOptions) (LandingState, error) {
	state := LandingState{
		LocalHeadOID: opts.LocalHeadOID,
		TargetRef:    opts.TargetRef,
	}
	ref := "refs/heads/" + opts.TargetRef + "^{commit}"
	res, err := runGit(ctx, opts.Exec, opts.WorkDir, true, "--no-optional-locks", "rev-parse", "--verify", "--quiet", ref)
	if err != nil {
		return LandingState{}, err
	}
	targetTip := strings.TrimSpace(string(res.Stdout))
	if res.ExitCode != 0 || !forge.IsValidSHA40(targetTip) {
		return LandingState{}, errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("local target branch %q not found", opts.TargetRef))
	}
	state.TargetTipOID = targetTip

	anc, shallowErr, err := checkIsAncestor(ctx, opts.Exec, opts.WorkDir, true, opts.LocalHeadOID, targetTip)
	if err != nil {
		return LandingState{}, err
	}
	if !anc {
		if opts.IsShallow {
			if shallowErr {
				return LandingState{}, errcode.New(errcode.ErrShallowHistory, "shallow history prevents confirming local merge ancestry; run 'git fetch --unshallow'")
			}
			common, cErr := hasCommonAncestor(ctx, opts.Exec, opts.WorkDir, true, opts.LocalHeadOID, targetTip)
			if cErr != nil {
				return LandingState{}, cErr
			}
			if !common {
				return LandingState{}, errcode.New(errcode.ErrShallowHistory, "shallow history prevents confirming local merge ancestry; run 'git fetch --unshallow'")
			}
		}
		// L1: not an ancestor.
		return state, nil
	}

	mpSHA, hasMP, err := findMergeParentInTarget(ctx, opts.Exec, opts.WorkDir, true, opts.LocalHeadOID, targetTip)
	if err != nil {
		return LandingState{}, err
	}
	if hasMP {
		// L3a: standard --no-ff local merge (including target advance and absent cache).
		state.Merged = true
		state.Mode = LandingLocal
		state.MergeCommitSHA = mpSHA
		state.HasTargetMergeParent = true
		return state, nil
	}
	if opts.InitialBase != "" && opts.LocalHeadOID == opts.InitialBase {
		// L2: cache explicitly proves zero delivery commits since start.
		state.Merged = false
		state.ZeroCommitBranch = true
		return state, nil
	}
	// L3b (InitialBase != "" && LocalHeadOID != InitialBase) and L3c (InitialBase == "", both H == targetTip and H != targetTip).
	state.Merged = true
	state.Mode = LandingLocal
	return state, nil
}

func checkLandingPR(ctx context.Context, opts CheckLandingOptions) (LandingState, error) {
	remote := opts.Remote
	if remote == "" {
		remote = "origin"
	}
	state := LandingState{
		LocalHeadOID: opts.LocalHeadOID,
		TargetRef:    opts.TargetRef,
	}

	remoteTracking := fmt.Sprintf("refs/remotes/%s/%s", remote, opts.TargetRef)
	if opts.SkipFetch {
		state.FetchSkipped = true
		res, err := runGit(ctx, opts.Exec, opts.WorkDir, false, "--no-optional-locks", "rev-parse", "--verify", "--quiet", remoteTracking+"^{commit}")
		if err != nil {
			return LandingState{}, err
		}
		tip := strings.TrimSpace(string(res.Stdout))
		if res.ExitCode == 0 && forge.IsValidSHA40(tip) {
			state.TargetTipOID = tip
		}
	} else {
		refspec := fmt.Sprintf("refs/heads/%s:%s", opts.TargetRef, remoteTracking)
		fRes, err := runGit(ctx, opts.Exec, opts.WorkDir, false, "fetch", "--no-tags", "--no-write-fetch-head", "--quiet", remote, "--", refspec)
		if err != nil {
			return LandingState{}, err
		}
		if fRes.ExitCode != 0 {
			return LandingState{}, errcode.New(errcode.ErrForgeUnavailable, fmt.Sprintf("git fetch %s %s failed: %s", remote, opts.TargetRef, strings.TrimSpace(string(fRes.Stderr))))
		}
		res, err := runGit(ctx, opts.Exec, opts.WorkDir, false, "--no-optional-locks", "rev-parse", "--verify", "--quiet", remoteTracking+"^{commit}")
		if err != nil {
			return LandingState{}, err
		}
		tip := strings.TrimSpace(string(res.Stdout))
		if res.ExitCode != 0 || !forge.IsValidSHA40(tip) {
			return LandingState{}, errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("remote target ref %q not resolved after fetch", remoteTracking))
		}
		state.TargetTipOID = tip
	}

	// Step 2: Platform PR identity check.
	if opts.Client != nil {
		pull, err := opts.Client.ResolvePR(ctx, opts.Branch, opts.PRNumber)
		if opts.PRNumber > 0 {
			if err != nil {
				return LandingState{}, err
			}
			if !pull.SameRepo || pull.BaseRef != opts.TargetRef || (opts.Branch != "" && pull.HeadRef != opts.Branch) {
				return LandingState{}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("PR #%d identity mismatch (same_repo=%v base=%q head=%q; expected base=%q head=%q)", pull.Number, pull.SameRepo, pull.BaseRef, pull.HeadRef, opts.TargetRef, opts.Branch))
			}
			cp := pull
			state.Pull = &cp
		} else {
			if err != nil {
				if code, ok := errcode.CodeOf(err); !ok || code != errcode.ErrForgeNotFound {
					return LandingState{}, err
				}
			} else if pull.SameRepo && pull.BaseRef == opts.TargetRef && (opts.Branch == "" || pull.HeadRef == opts.Branch) {
				cp := pull
				state.Pull = &cp
			}
		}
	}

	// Step 3: Path A — Merge / Fast-Forward / Manual landing (ancestor reachable).
	var anc, shallowErr bool
	if state.TargetTipOID != "" {
		var err error
		anc, shallowErr, err = checkIsAncestor(ctx, opts.Exec, opts.WorkDir, false, opts.LocalHeadOID, state.TargetTipOID)
		if err != nil {
			return LandingState{}, err
		}
		if anc {
			if opts.InitialBase != "" && opts.LocalHeadOID == opts.InitialBase && (state.Pull == nil || !state.Pull.Merged) {
				state.Merged = false
				state.ZeroCommitBranch = true
				return state, nil
			}
			state.Merged = true
			state.Mode = LandingMerge
			if state.Pull != nil && state.Pull.Merged {
				state.MergeCommitSHA = state.Pull.MergeCommitSHA
			} else {
				// NB4: populate HasTargetMergeParent on PR-absent / manual merge for AuthorizeCleanup.
				if mpSHA, hasMP, mpErr := findMergeParentInTarget(ctx, opts.Exec, opts.WorkDir, false, opts.LocalHeadOID, state.TargetTipOID); mpErr == nil && hasMP {
					state.HasTargetMergeParent = true
					if state.MergeCommitSHA == "" {
						state.MergeCommitSHA = mpSHA
					}
				}
			}
			return state, nil
		}
	}

	// Step 4: Path B — Squash / Rebase three-condition joint confirmation (#115 §8.2).
	if state.Pull != nil {
		if state.Pull.Merged {
			if state.Pull.HeadSHA != opts.LocalHeadOID {
				state.Merged = false
				state.UnpushedAheadOfPR = true
				return state, nil
			}
			if forge.IsValidSHA40(state.Pull.MergeCommitSHA) && state.TargetTipOID != "" {
				mAnc, mShallowErr, err := checkIsAncestor(ctx, opts.Exec, opts.WorkDir, false, state.Pull.MergeCommitSHA, state.TargetTipOID)
				if err != nil {
					return LandingState{}, err
				}
				if mAnc {
					state.Merged = true
					state.Mode = LandingSquashOrRebase
					state.MergeCommitSHA = state.Pull.MergeCommitSHA
					return state, nil
				}
				if opts.IsShallow || mShallowErr {
					return LandingState{}, errcode.New(errcode.ErrShallowHistory, "shallow history prevents confirming merged PR commit ancestry; run 'git fetch --unshallow'")
				}
			}
		} else if state.Pull.State == "closed" {
			state.ClosedUnmerged = true
		}
	}

	// Step 5: Shallow history truncation guard.
	if opts.IsShallow {
		if shallowErr || (state.Pull != nil && state.Pull.Merged && state.Pull.HeadSHA == opts.LocalHeadOID) {
			return LandingState{}, errcode.New(errcode.ErrShallowHistory, "shallow history prevents confirming merge ancestry; run 'git fetch --unshallow'")
		}
		if state.TargetTipOID != "" {
			common, cErr := hasCommonAncestor(ctx, opts.Exec, opts.WorkDir, false, opts.LocalHeadOID, state.TargetTipOID)
			if cErr != nil {
				return LandingState{}, cErr
			}
			if !common {
				return LandingState{}, errcode.New(errcode.ErrShallowHistory, "shallow history prevents confirming merge ancestry; run 'git fetch --unshallow'")
			}
		}
	}

	return state, nil
}

// Merge performs a local --no-ff merge (merge_mode: local) or a verified remote PR API merge (merge_mode: pr).
func Merge(ctx context.Context, opts MergeOptions) (MergeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.MergeMode != "pr" && opts.MergeMode != "local" {
		return MergeResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid merge_mode %q", opts.MergeMode))
	}
	if strings.TrimSpace(opts.TargetRef) == "" {
		return MergeResult{}, errcode.New(errcode.ErrInvalidUsage, "target ref must not be empty")
	}
	if !forge.IsValidSHA40(opts.LocalHeadOID) {
		return MergeResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid local head OID %q", opts.LocalHeadOID))
	}
	if opts.MergeMode == "local" {
		return mergeLocal(ctx, opts)
	}
	return mergePR(ctx, opts)
}

func mergeLocal(ctx context.Context, opts MergeOptions) (MergeResult, error) {
	ref := "refs/heads/" + opts.TargetRef + "^{commit}"
	res, err := runGit(ctx, opts.Exec, opts.WorkDir, true, "--no-optional-locks", "rev-parse", "--verify", "--quiet", ref)
	if err != nil {
		return MergeResult{}, err
	}
	targetTip := strings.TrimSpace(string(res.Stdout))
	if res.ExitCode != 0 || !forge.IsValidSHA40(targetTip) {
		return MergeResult{}, errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("local target branch %q not found", opts.TargetRef))
	}

	msg := strings.TrimSpace(opts.Message)
	if msg == "" {
		msg = fmt.Sprintf("chore(merge): 合入分支 %s 至 %s", opts.Branch, opts.TargetRef)
	}

	wtPath, found, err := findWorktreeForBranch(ctx, opts.Exec, opts.WorkDir, opts.TargetRef)
	if err != nil {
		return MergeResult{}, err
	}

	var mergeSHA string
	if found {
		// Verify target worktree has no ongoing git op and no tracked/unmerged dirty changes.
		if err := ensureTargetWorktreeClean(ctx, opts.Exec, wtPath); err != nil {
			return MergeResult{}, err
		}
		mRes, err := runGit(ctx, opts.Exec, wtPath, true, "merge", "--no-ff", "-m", msg, "--", opts.LocalHeadOID)
		if err != nil {
			return MergeResult{}, err
		}
		if mRes.ExitCode != 0 {
			_, _ = runGit(ctx, opts.Exec, wtPath, true, "merge", "--abort")
			combined := strings.ToLower(string(mRes.Stdout) + " " + string(mRes.Stderr))
			if strings.Contains(combined, "conflict") || strings.Contains(combined, "automatic merge failed") {
				return MergeResult{}, errcode.New(errcode.ErrMergeConflict, fmt.Sprintf("merge conflict merging %s into %s; target worktree aborted cleanly", opts.Branch, opts.TargetRef))
			}
			return MergeResult{}, errcode.New(errcode.ErrInternal, fmt.Sprintf("git merge --no-ff failed: %s", strings.TrimSpace(string(mRes.Stderr))))
		}
		hRes, err := runGit(ctx, opts.Exec, wtPath, true, "--no-optional-locks", "rev-parse", "--verify", "HEAD")
		if err != nil {
			return MergeResult{}, err
		}
		mergeSHA = strings.TrimSpace(string(hRes.Stdout))
	} else {
		anc, _, err := checkIsAncestor(ctx, opts.Exec, opts.WorkDir, true, targetTip, opts.LocalHeadOID)
		if err != nil {
			return MergeResult{}, err
		}
		if !anc {
			return MergeResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("target branch %q has diverged and is not checked out in any worktree; merge %q into %q first", opts.TargetRef, opts.TargetRef, opts.Branch))
		}
		tRes, err := runGit(ctx, opts.Exec, opts.WorkDir, true, "--no-optional-locks", "rev-parse", "--verify", "--quiet", opts.LocalHeadOID+"^{tree}")
		if err != nil {
			return MergeResult{}, err
		}
		treeOID := strings.TrimSpace(string(tRes.Stdout))
		if tRes.ExitCode != 0 || !forge.IsValidSHA40(treeOID) {
			return MergeResult{}, errcode.New(errcode.ErrInternal, fmt.Sprintf("failed to resolve tree for %s", opts.LocalHeadOID))
		}
		cRes, err := runGit(ctx, opts.Exec, opts.WorkDir, true, "commit-tree", treeOID, "-p", targetTip, "-p", opts.LocalHeadOID, "-m", msg)
		if err != nil {
			return MergeResult{}, err
		}
		mergeSHA = strings.TrimSpace(string(cRes.Stdout))
		if cRes.ExitCode != 0 || !forge.IsValidSHA40(mergeSHA) {
			return MergeResult{}, errcode.New(errcode.ErrInternal, fmt.Sprintf("git commit-tree failed: %s", strings.TrimSpace(string(cRes.Stderr))))
		}
		uRes, err := runGit(ctx, opts.Exec, opts.WorkDir, true, "update-ref", "refs/heads/"+opts.TargetRef, mergeSHA, targetTip)
		if err != nil {
			return MergeResult{}, err
		}
		if uRes.ExitCode != 0 {
			return MergeResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("failed to update refs/heads/%s (concurrent ref update): %s", opts.TargetRef, strings.TrimSpace(string(uRes.Stderr))))
		}
	}

	landing, err := CheckLanding(ctx, CheckLandingOptions{
		WorkDir:      opts.WorkDir,
		MergeMode:    "local",
		Branch:       opts.Branch,
		TargetRef:    opts.TargetRef,
		LocalHeadOID: opts.LocalHeadOID,
		InitialBase:  opts.InitialBase,
		IsShallow:    opts.IsShallow,
		Exec:         opts.Exec,
	})
	if err != nil {
		return MergeResult{}, err
	}
	return MergeResult{
		Mode:           "local",
		Merged:         landing.Merged,
		Method:         "merge",
		MergeCommitSHA: mergeSHA,
		TargetRef:      opts.TargetRef,
		TargetTipOID:   landing.TargetTipOID,
		Landing:        landing,
	}, nil
}

func mergePR(ctx context.Context, opts MergeOptions) (MergeResult, error) {
	if opts.Client == nil {
		return MergeResult{}, errcode.New(errcode.ErrForgeUnavailable, "pr merge requires a PRClient")
	}
	method := opts.Method
	if method == "" {
		method = "merge"
	}
	switch method {
	case "merge", "squash", "rebase":
	default:
		return MergeResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --method %q (expected merge, squash, or rebase)", method))
	}

	pull, err := opts.Client.ResolvePR(ctx, opts.Branch, opts.PRNumber)
	if err != nil {
		return MergeResult{}, err
	}
	// Enforce all 6 identity & readiness guards BEFORE calling MergePR.
	if !pull.SameRepo {
		return MergeResult{}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("PR #%d is from a cross-repo fork; refusing automated merge", pull.Number))
	}
	if pull.State != "open" || pull.Merged {
		return MergeResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("PR #%d is not open for merge (state=%q merged=%v)", pull.Number, pull.State, pull.Merged))
	}
	if pull.Draft {
		return MergeResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("PR #%d is still a Draft; mark it ready for review before merging", pull.Number))
	}
	if pull.BaseRef != opts.TargetRef {
		return MergeResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("PR #%d base_ref %q does not match target %q", pull.Number, pull.BaseRef, opts.TargetRef))
	}
	if opts.Branch != "" && pull.HeadRef != opts.Branch {
		return MergeResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("PR #%d head_ref %q does not match current branch %q", pull.Number, pull.HeadRef, opts.Branch))
	}
	if pull.HeadSHA != opts.LocalHeadOID {
		return MergeResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("PR #%d head_sha %s does not match local HEAD %s (push local commits or reconcile remote changes first)", pull.Number, pull.HeadSHA, opts.LocalHeadOID))
	}

	mRes, err := opts.Client.MergePR(ctx, pull.Number, forge.MergePROptions{
		HeadSHA:     opts.LocalHeadOID,
		Method:      method,
		CommitTitle: strings.TrimSpace(opts.Message),
	})
	if err != nil {
		return MergeResult{}, err
	}

	landing, err := CheckLanding(ctx, CheckLandingOptions{
		WorkDir:      opts.WorkDir,
		MergeMode:    "pr",
		Remote:       opts.Remote,
		Branch:       opts.Branch,
		TargetRef:    opts.TargetRef,
		LocalHeadOID: opts.LocalHeadOID,
		InitialBase:  opts.InitialBase,
		PRNumber:     pull.Number,
		IsShallow:    opts.IsShallow,
		SkipFetch:    false,
		Client:       opts.Client,
		Exec:         opts.Exec,
	})
	if err != nil {
		return MergeResult{}, err
	}
	return MergeResult{
		Mode:           "pr",
		Merged:         landing.Merged,
		PRNumber:       pull.Number,
		Method:         method,
		MergeCommitSHA: mRes.SHA,
		TargetRef:      opts.TargetRef,
		TargetTipOID:   landing.TargetTipOID,
		Landing:        landing,
	}, nil
}

// CleanRemoteBranch safely deletes a remote branch using --force-with-lease pinned to expectedSHA.
// Under local merge_mode it is a zero-network no-op.
func CleanRemoteBranch(ctx context.Context, exec forge.ExecRunner, workDir, mergeMode, remote, branch, expectedSHA string) (CleanRemoteResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if mergeMode == "local" {
		return CleanRemoteResult{Skipped: true}, nil
	}
	if remote == "" {
		remote = "origin"
	}
	if strings.TrimSpace(branch) == "" || !forge.IsValidSHA40(expectedSHA) {
		return CleanRemoteResult{}, errcode.New(errcode.ErrInvalidUsage, "CleanRemoteBranch requires non-empty branch and valid 40-hex expectedSHA")
	}

	lease := fmt.Sprintf("--force-with-lease=refs/heads/%s:%s", branch, expectedSHA)
	res, err := runGit(ctx, exec, workDir, false, "push", remote, lease, "--delete", branch)
	if err != nil {
		return CleanRemoteResult{}, err
	}
	if res.ExitCode == 0 {
		return CleanRemoteResult{Removed: true}, nil
	}

	stderr := strings.TrimSpace(string(res.Stderr))
	low := strings.ToLower(stderr)
	if strings.Contains(low, "stale info") || strings.Contains(low, "[rejected]") {
		return CleanRemoteResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("remote branch %s/%s moved past expected %s (lease rejected): %s", remote, branch, expectedSHA, stderr))
	}
	if strings.Contains(low, "remote ref does not exist") {
		return CleanRemoteResult{AlreadyDeleted: true}, nil
	}

	// Ambiguous error message: verify via zero-write ls-remote whether the remote branch is actually gone.
	lsRes, lsErr := runGit(ctx, exec, workDir, false, "--no-optional-locks", "ls-remote", "--heads", remote, "refs/heads/"+branch)
	if lsErr == nil && lsRes.ExitCode == 0 {
		out := strings.TrimSpace(string(lsRes.Stdout))
		if out == "" {
			return CleanRemoteResult{AlreadyDeleted: true}, nil
		}
		return CleanRemoteResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("remote branch %s/%s still exists with different tip (%s); refusing to delete", remote, branch, out))
	}

	return CleanRemoteResult{}, errcode.New(errcode.ErrForgeUnavailable, fmt.Sprintf("failed to delete remote branch %s/%s: %s", remote, branch, stderr))
}

func findWorktreeForBranch(ctx context.Context, exec forge.ExecRunner, dir, branch string) (string, bool, error) {
	res, err := runGit(ctx, exec, dir, true, "--no-optional-locks", "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return "", false, err
	}
	if res.ExitCode != 0 {
		return "", false, errcode.New(errcode.ErrInternal, fmt.Sprintf("git worktree list failed: %s", strings.TrimSpace(string(res.Stderr))))
	}
	wantRef := "refs/heads/" + branch
	var curPath, curBranch string
	for _, tok := range bytes.Split(res.Stdout, []byte{0}) {
		s := string(tok)
		if s == "" {
			if curPath != "" && curBranch == wantRef {
				return curPath, true, nil
			}
			curPath, curBranch = "", ""
			continue
		}
		if strings.HasPrefix(s, "worktree ") {
			curPath = strings.TrimPrefix(s, "worktree ")
		} else if strings.HasPrefix(s, "branch ") {
			curBranch = strings.TrimPrefix(s, "branch ")
		}
	}
	if curPath != "" && curBranch == wantRef {
		return curPath, true, nil
	}
	return "", false, nil
}

var targetOngoingOps = []string{
	"MERGE_HEAD", "rebase-merge", "rebase-apply", "CHERRY_PICK_HEAD", "REVERT_HEAD", "BISECT_START", "sequencer",
}

func ensureTargetWorktreeClean(ctx context.Context, exec forge.ExecRunner, wtPath string) error {
	gdRes, err := runGit(ctx, exec, wtPath, true, "--no-optional-locks", "rev-parse", "--git-dir")
	if err != nil {
		return err
	}
	if gdRes.ExitCode == 0 {
		gitDir := strings.TrimSpace(string(gdRes.Stdout))
		if !filepath.IsAbs(gitDir) {
			gitDir = filepath.Join(wtPath, gitDir)
		}
		for _, op := range targetOngoingOps {
			if _, statErr := os.Lstat(filepath.Join(gitDir, op)); statErr == nil {
				return errcode.New(errcode.ErrWorktreeUnclean, fmt.Sprintf("target worktree %q has ongoing git operation (%s)", wtPath, op))
			}
		}
	}
	stRes, err := runGit(ctx, exec, wtPath, true, "--no-optional-locks", "status", "--porcelain=v2", "-z", "--untracked-files=no")
	if err != nil {
		return err
	}
	if stRes.ExitCode != 0 {
		return errcode.New(errcode.ErrInternal, fmt.Sprintf("git status in target worktree failed: %s", strings.TrimSpace(string(stRes.Stderr))))
	}
	if len(bytes.Trim(stRes.Stdout, "\x00")) > 0 {
		return errcode.New(errcode.ErrWorktreeUnclean, fmt.Sprintf("target worktree %q has uncommitted tracked changes", wtPath))
	}
	return nil
}
