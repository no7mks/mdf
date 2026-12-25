package worktree

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/store"
)

// SquashOptions configures safe, zero-rebase, zero-force-push tail squashing.
type SquashOptions struct {
	WorkDir    string
	AgainstRef string
	BaseRef    string
	Message    string
	DryRun     bool
	Runner     gitprobe.GitRunner
}

// SquashResult describes the analyzed safety floor and resulting commit (or safe no-op).
type SquashResult struct {
	Branch           string   `json:"branch"`
	TargetRef        string   `json:"target_ref"`
	MergeBaseOID     string   `json:"merge_base_oid"`
	FloorOID         string   `json:"floor_oid"`
	FloorReason      string   `json:"floor_reason"`
	EffectiveBaseOID string   `json:"effective_base_oid"`
	OldHeadOID       string   `json:"old_head_oid"`
	NewHeadOID       string   `json:"new_head_oid"`
	TreeOID          string   `json:"tree_oid"`
	SquashedCount    int      `json:"squashed_count"`
	CommitSubjects   []string `json:"commit_subjects,omitempty"`
	DryRun           bool     `json:"dry_run"`
	Noop             bool     `json:"noop"`
	NoopReason       string   `json:"noop_reason,omitempty"`
	Message          string   `json:"message,omitempty"`
}

type spineNode struct {
	OID     string
	Parents []string
}

type squashStatusInfo struct {
	Branch    string
	HeadOID   string
	Unborn    bool
	Detached  bool
	Conflicts []string
	Dirty     bool
}

// Squash rewrites only the unshared linear first-parent tail of the current local delivery
// branch using `git commit-tree -F -` and CAS `git update-ref`, verifying S^{tree} == H^{tree}.
// Never invokes `git rebase` or `git push`.
func Squash(opts SquashOptions) (SquashResult, error) {
	if opts.AgainstRef != "" {
		if err := config.ValidateTargetRef(opts.AgainstRef); err != nil {
			return SquashResult{}, err
		}
	}
	if opts.BaseRef != "" {
		if err := config.ValidateTargetRef(opts.BaseRef); err != nil {
			return SquashResult{}, err
		}
	}

	r := defaultRunner(opts.Runner)
	topo, err := ResolveTopology(opts.WorkDir, r)
	if err != nil {
		return SquashResult{}, err
	}
	if topo.CurrentIsBare || topo.CurrentRoot == "" {
		return SquashResult{}, errcode.New(errcode.ErrWorktreeProtected, "cannot run squash directly in a bare repository; run inside a delivery worktree")
	}

	eff, err := config.LoadEffective(topo.CurrentRoot, config.Overrides{TargetRef: opts.AgainstRef})
	if err != nil {
		return SquashResult{}, err
	}

	// Inspect branch state, merge conflicts, ongoing ops, and tracked/untracked dirtiness.
	// Ignored files (such as .env) are intentionally omitted so private config never blocks squash.
	stRes, err := r.Run(topo.CurrentRoot, nil,
		"--no-optional-locks", "status",
		"--porcelain=v2", "--branch", "-z",
		"--no-renames",
		"--untracked-files=all",
		"--ignore-submodules=none",
	)
	if err != nil {
		return SquashResult{}, err
	}
	if stRes.ExitCode != 0 {
		return SquashResult{}, classifyGitErr("git status", stRes)
	}
	stInfo := parseSquashStatus(stRes.Stdout)

	if len(stInfo.Conflicts) > 0 {
		return SquashResult{}, errcode.New(errcode.ErrMergeConflict, fmt.Sprintf("unresolved merge conflicts: %s", strings.Join(stInfo.Conflicts, ", ")))
	}
	if op, active := HasOngoingGitOp(topo.CurrentGitDir); active {
		return SquashResult{}, errcode.New(errcode.ErrWorktreeUnclean, fmt.Sprintf("worktree has ongoing git operation (%s)", op))
	}

	kind := scope.ClassifyBranch(stInfo.Branch, stInfo.Detached, stInfo.Unborn, topo.CurrentRoot, eff.Repo)
	if stInfo.Unborn || stInfo.Detached || kind == scope.BranchPermanent || kind == scope.BranchDeploy {
		return SquashResult{}, errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot squash on %s branch/state", kind))
	}
	if stInfo.Dirty {
		return SquashResult{}, errcode.New(errcode.ErrWorktreeUnclean, "worktree has uncommitted tracked or untracked changes")
	}

	// Determine target ref priority: --against -> delivery store target_ref -> repo trunk.
	targetRef := eff.Repo.Trunk
	if opts.AgainstRef != "" {
		targetRef = opts.AgainstRef
	} else if stateKey, keyErr := store.BranchStateKey(stInfo.Branch); keyErr == nil {
		if st, openErr := store.Open(topo.CommonDir, stateKey); openErr == nil {
			if rawSec, ok, corrupted, readErr := st.ReadSection("worktree"); readErr == nil && ok && !corrupted {
				var meta DeliveryMeta
				if json.Unmarshal(rawSec, &meta) == nil && meta.TargetRef != "" {
					if err := config.ValidateBareBranchName(meta.TargetRef); err != nil {
						return SquashResult{}, err
					}
					targetRef = meta.TargetRef
				}
			}
		}
	}

	// Compute B = merge-base(targetRef, HEAD).
	mbRes, err := r.Run(topo.CurrentRoot, nil, "--no-optional-locks", "merge-base", targetRef, "HEAD")
	if err != nil {
		return SquashResult{}, err
	}
	if mbRes.ExitCode == 1 && topo.IsShallow {
		return SquashResult{}, errcode.New(errcode.ErrShallowHistory, fmt.Sprintf("shallow repository lacks history to find merge-base between %q and HEAD", targetRef))
	}
	mergeBaseOID := strings.TrimSpace(string(mbRes.Stdout))
	if mbRes.ExitCode != 0 || mergeBaseOID == "" {
		return SquashResult{}, errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("cannot resolve merge-base between %q and HEAD", targetRef))
	}

	// Extract first-parent spine (B..HEAD].
	spineRes, err := r.Run(topo.CurrentRoot, nil, "--no-optional-locks", "rev-list", "--first-parent", "--parents", mergeBaseOID+"..HEAD")
	if err != nil {
		return SquashResult{}, err
	}
	if spineRes.ExitCode != 0 {
		return SquashResult{}, classifyGitErr("git rev-list --first-parent", spineRes)
	}
	spine := parseRevListParents(spineRes.Stdout)

	// Enumerate published refs (refs/remotes/**, peeled refs/tags/**) vs local shared refs.
	ferRes, err := r.Run(topo.CommonDir, nil,
		"--no-optional-locks", "for-each-ref",
		"--format=%(objectname)%09%(*objectname)%09%(objecttype)%09%(*objecttype)%09%(refname)",
		"refs/heads", "refs/remotes", "refs/tags",
	)
	if err != nil {
		return SquashResult{}, err
	}
	if ferRes.ExitCode != 0 {
		return SquashResult{}, classifyGitErr("git for-each-ref", ferRes)
	}
	publishedOIDs, localOIDs := parseProtectedRefs(ferRes.Stdout, stInfo.Branch)

	// Add other active worktree HEAD OIDs to localOIDs (skipping bare, empty, and orphan all-zero OIDs).
	for _, wt := range topo.Worktrees {
		if wt.Bare || CanonicalPath(wt.Path) == topo.CurrentRoot {
			continue
		}
		if wt.HeadOID != "" && !isZeroOID(wt.HeadOID) {
			localOIDs[wt.HeadOID] = struct{}{}
		}
	}

	// Compute strictly unshared commits via full-parent rev-list --stdin (WITHOUT --first-parent).
	unsharedSet := make(map[string]struct{}, len(spine))
	if len(spine) > 0 {
		if len(publishedOIDs)+len(localOIDs) == 0 {
			for _, n := range spine {
				unsharedSet[n.OID] = struct{}{}
			}
		} else {
			allProtected := make(map[string]struct{}, len(publishedOIDs)+len(localOIDs))
			for oid := range publishedOIDs {
				allProtected[oid] = struct{}{}
			}
			for oid := range localOIDs {
				allProtected[oid] = struct{}{}
			}
			stdin := buildRevListExcludeStdin(stInfo.HeadOID, mergeBaseOID, allProtected)
			exclRes, err := r.Run(topo.CommonDir, stdin, "--no-optional-locks", "rev-list", "--stdin")
			if err != nil {
				return SquashResult{}, err
			}
			if exclRes.ExitCode != 0 {
				return SquashResult{}, classifyGitErr("git rev-list --stdin", exclRes)
			}
			for _, line := range strings.Split(strings.TrimSpace(string(exclRes.Stdout)), "\n") {
				if oid := strings.TrimSpace(line); oid != "" {
					unsharedSet[oid] = struct{}{}
				}
			}
		}
	}

	// Scan spine from HEAD toward B to locate safety floor P.
	floorOID := mergeBaseOID
	floorReason := "base"
	safeCount := len(spine)
	for i, node := range spine {
		if _, isUnshared := unsharedSet[node.OID]; !isUnshared {
			floorOID = node.OID
			safeCount = i
			reason, err := classifyProtectionFloor(r, topo.CommonDir, node.OID, publishedOIDs, localOIDs)
			if err != nil {
				return SquashResult{}, err
			}
			floorReason = reason
			break
		}
		if len(node.Parents) > 1 {
			floorOID = node.OID
			floorReason = "merge_commit"
			safeCount = i
			break
		}
	}

	safeTail := spine[:safeCount]
	validSafeBases := make(map[string]int, safeCount+1)
	for i := 0; i < safeCount; i++ {
		validSafeBases[safeTail[i].OID] = i
	}
	validSafeBases[floorOID] = safeCount

	effectiveBase := floorOID
	tail := safeTail
	if opts.BaseRef != "" {
		baseOID, err := resolveCommitOID(r, topo.CurrentRoot, opts.BaseRef)
		if err != nil {
			return SquashResult{}, err
		}
		tailLen, ok := validSafeBases[baseOID]
		if !ok {
			return SquashResult{}, errcode.New(
				errcode.ErrSquashUnsafe,
				fmt.Sprintf("explicit --base %q (%s) violates safe first-parent unshared boundary (floor=%s, reason=%s)", opts.BaseRef, baseOID, floorOID, floorReason),
			)
		}
		effectiveBase = baseOID
		tail = safeTail[:tailLen]
	}

	treeRes, err := r.Run(topo.CurrentRoot, nil, "--no-optional-locks", "rev-parse", "--verify", "HEAD^{tree}")
	if err != nil {
		return SquashResult{}, err
	}
	if treeRes.ExitCode != 0 {
		return SquashResult{}, classifyGitErr("git rev-parse HEAD^{tree}", treeRes)
	}
	treeOID := strings.TrimSpace(string(treeRes.Stdout))

	// SOUL: Empty/single safe tail defaults to zero-write success no-op with clear reason.
	if len(tail) < 2 {
		noopReason := "fewer_than_two_commits"
		if opts.BaseRef == "" && len(spine) >= 2 && floorReason != "base" {
			noopReason = "blocked_by_" + floorReason
		}
		return SquashResult{
			Branch:           stInfo.Branch,
			TargetRef:        targetRef,
			MergeBaseOID:     mergeBaseOID,
			FloorOID:         floorOID,
			FloorReason:      floorReason,
			EffectiveBaseOID: effectiveBase,
			OldHeadOID:       stInfo.HeadOID,
			NewHeadOID:       stInfo.HeadOID,
			TreeOID:          treeOID,
			SquashedCount:    0,
			DryRun:           opts.DryRun,
			Noop:             true,
			NoopReason:       noopReason,
		}, nil
	}

	// Collect chronological commit subjects for default message & dry-run report.
	logRes, err := r.Run(topo.CurrentRoot, nil, "--no-optional-locks", "log", "--reverse", "--format=%s", effectiveBase+"..HEAD")
	if err != nil {
		return SquashResult{}, err
	}
	if logRes.ExitCode != 0 {
		return SquashResult{}, classifyGitErr("git log", logRes)
	}
	var subjects []string
	for _, line := range strings.Split(strings.TrimSuffix(string(logRes.Stdout), "\n"), "\n") {
		if s := strings.TrimSpace(line); s != "" {
			subjects = append(subjects, s)
		}
	}

	msg := strings.TrimSpace(opts.Message)
	if msg == "" {
		msg = buildDefaultSquashMessage(subjects)
	}

	if opts.DryRun {
		return SquashResult{
			Branch:           stInfo.Branch,
			TargetRef:        targetRef,
			MergeBaseOID:     mergeBaseOID,
			FloorOID:         floorOID,
			FloorReason:      floorReason,
			EffectiveBaseOID: effectiveBase,
			OldHeadOID:       stInfo.HeadOID,
			NewHeadOID:       stInfo.HeadOID,
			TreeOID:          treeOID,
			SquashedCount:    len(tail),
			CommitSubjects:   subjects,
			DryRun:           true,
			Noop:             false,
			Message:          msg,
		}, nil
	}

	// Create single-parent squashed commit via commit-tree -F - (stdin message).
	ctRes, err := r.Run(topo.CurrentRoot, []byte(msg+"\n"), "commit-tree", treeOID, "-p", effectiveBase, "-F", "-")
	if err != nil {
		return SquashResult{}, err
	}
	if ctRes.ExitCode != 0 {
		return SquashResult{}, classifyGitErr("git commit-tree", ctRes)
	}
	newHeadOID := strings.TrimSpace(string(ctRes.Stdout))

	// Strong pre-update verification: S^{tree} == H^{tree} and single parent == effectiveBase.
	verTreeRes, err := r.Run(topo.CurrentRoot, nil, "--no-optional-locks", "rev-parse", "--verify", newHeadOID+"^{tree}")
	if err != nil {
		return SquashResult{}, err
	}
	if verTreeRes.ExitCode != 0 || strings.TrimSpace(string(verTreeRes.Stdout)) != treeOID {
		return SquashResult{}, errcode.New(errcode.ErrInternal, "squashed commit tree OID mismatch; aborting ref update")
	}
	verParRes, err := r.Run(topo.CurrentRoot, nil, "--no-optional-locks", "rev-list", "--parents", "-n", "1", newHeadOID)
	if err != nil {
		return SquashResult{}, err
	}
	parFields := strings.Fields(strings.TrimSpace(string(verParRes.Stdout)))
	if verParRes.ExitCode != 0 || len(parFields) != 2 || parFields[1] != effectiveBase {
		return SquashResult{}, errcode.New(errcode.ErrInternal, "squashed commit parent verification failed; aborting ref update")
	}

	// Atomic CAS ref update on current local branch only (zero rebase, zero push).
	updRes, err := r.Run(topo.CurrentRoot, nil, "update-ref", "-m", "mdf squash", "refs/heads/"+stInfo.Branch, newHeadOID, stInfo.HeadOID)
	if err != nil {
		return SquashResult{}, err
	}
	if updRes.ExitCode != 0 {
		return SquashResult{}, classifyGitErr("git update-ref", updRes)
	}

	return SquashResult{
		Branch:           stInfo.Branch,
		TargetRef:        targetRef,
		MergeBaseOID:     mergeBaseOID,
		FloorOID:         floorOID,
		FloorReason:      floorReason,
		EffectiveBaseOID: effectiveBase,
		OldHeadOID:       stInfo.HeadOID,
		NewHeadOID:       newHeadOID,
		TreeOID:          treeOID,
		SquashedCount:    len(tail),
		CommitSubjects:   subjects,
		DryRun:           false,
		Noop:             false,
		Message:          msg,
	}, nil
}

func parseSquashStatus(raw []byte) squashStatusInfo {
	var info squashStatusInfo
	for _, tok := range bytes.Split(raw, []byte{0}) {
		if len(tok) == 0 {
			continue
		}
		rec := string(tok)
		switch {
		case strings.HasPrefix(rec, "# branch.oid "):
			oid := strings.TrimSpace(strings.TrimPrefix(rec, "# branch.oid "))
			if oid == "(initial)" {
				info.Unborn = true
			} else {
				info.HeadOID = oid
			}
		case strings.HasPrefix(rec, "# branch.head "):
			head := strings.TrimSpace(strings.TrimPrefix(rec, "# branch.head "))
			if head == "(detached)" {
				info.Detached = true
			} else {
				info.Branch = head
			}
		case strings.HasPrefix(rec, "u "):
			fields := strings.SplitN(rec, " ", 11)
			if len(fields) >= 11 {
				info.Conflicts = append(info.Conflicts, fields[10])
			} else {
				info.Conflicts = append(info.Conflicts, rec)
			}
		case strings.HasPrefix(rec, "1 "), strings.HasPrefix(rec, "2 "), strings.HasPrefix(rec, "? "):
			info.Dirty = true
		}
	}
	sort.Strings(info.Conflicts)
	return info
}

func parseRevListParents(raw []byte) []spineNode {
	var out []spineNode
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		out = append(out, spineNode{
			OID:     fields[0],
			Parents: fields[1:],
		})
	}
	return out
}

func parseProtectedRefs(raw []byte, currentBranch string) (published map[string]struct{}, local map[string]struct{}) {
	published = make(map[string]struct{})
	local = make(map[string]struct{})
	curRef := "refs/heads/" + currentBranch

	for _, line := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 5 {
			continue
		}
		obj, peeled, objType, peeledType, refName := parts[0], parts[1], parts[2], parts[3], parts[4]
		var oid string
		switch {
		case objType == "commit":
			oid = obj
		case objType == "tag" && peeledType == "commit":
			oid = peeled
		default:
			continue
		}
		if oid == "" || isZeroOID(oid) {
			continue
		}
		switch {
		case strings.HasPrefix(refName, "refs/remotes/"), strings.HasPrefix(refName, "refs/tags/"):
			published[oid] = struct{}{}
		case strings.HasPrefix(refName, "refs/heads/") && refName != curRef:
			local[oid] = struct{}{}
		}
	}
	return published, local
}

func buildRevListExcludeStdin(positiveOID, baseOID string, exclude map[string]struct{}) []byte {
	keys := make([]string, 0, len(exclude))
	for oid := range exclude {
		keys = append(keys, oid)
	}
	sort.Strings(keys)

	var buf bytes.Buffer
	buf.WriteString(positiveOID)
	buf.WriteByte('\n')
	if baseOID != "" {
		buf.WriteByte('^')
		buf.WriteString(baseOID)
		buf.WriteByte('\n')
	}
	for _, oid := range keys {
		buf.WriteByte('^')
		buf.WriteString(oid)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func classifyProtectionFloor(r gitprobe.GitRunner, commonDir, commitOID string, published, local map[string]struct{}) (string, error) {
	if len(published) == 0 {
		return "local_ref", nil
	}
	if len(local) == 0 {
		return "published_ref", nil
	}
	stdin := buildRevListExcludeStdin(commitOID, "", published)
	res, err := r.Run(commonDir, stdin, "--no-optional-locks", "rev-list", "-n", "1", "--stdin")
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", classifyGitErr("git rev-list -n 1 --stdin", res)
	}
	if len(bytes.TrimSpace(res.Stdout)) == 0 {
		return "published_ref", nil
	}
	return "local_ref", nil
}

func buildDefaultSquashMessage(subjects []string) string {
	if len(subjects) == 0 {
		return "chore: squash commits"
	}
	if len(subjects) == 1 {
		return subjects[0]
	}
	var b strings.Builder
	b.WriteString(subjects[0])
	b.WriteString("\n")
	for _, s := range subjects {
		b.WriteString("\n- ")
		b.WriteString(s)
	}
	return b.String()
}
