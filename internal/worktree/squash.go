package worktree

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/store"
)

const defaultUpstreamTimeout = 5 * time.Second

// SquashOptions configures safe, zero-rebase, zero-force-push tail squashing.
type SquashOptions struct {
	WorkDir         string
	AgainstRef      string
	BaseRef         string
	Message         string
	DryRun          bool
	Runner          gitprobe.GitRunner
	UpstreamTimeout time.Duration
}

// UpstreamCheck records the optional read-only same-name upstream check performed before squashing.
type UpstreamCheck struct {
	Status    string `json:"status"`
	Remote    string `json:"remote,omitempty"`
	RemoteRef string `json:"remote_ref,omitempty"`
	RemoteOID string `json:"remote_oid,omitempty"`
	Verified  bool   `json:"verified"`
	Detail    string `json:"detail,omitempty"`
}

// SquashResult describes the analyzed safety floor and resulting commit (or safe no-op).
type SquashResult struct {
	Branch           string         `json:"branch"`
	TargetRef        string         `json:"target_ref"`
	MergeBaseOID     string         `json:"merge_base_oid"`
	FloorOID         string         `json:"floor_oid"`
	FloorReason      string         `json:"floor_reason"`
	EffectiveBaseOID string         `json:"effective_base_oid"`
	OldHeadOID       string         `json:"old_head_oid"`
	NewHeadOID       string         `json:"new_head_oid"`
	TreeOID          string         `json:"tree_oid"`
	SquashedCount    int            `json:"squashed_count"`
	CommitSubjects   []string       `json:"commit_subjects,omitempty"`
	DryRun           bool           `json:"dry_run"`
	Noop             bool           `json:"noop"`
	NoopReason       string         `json:"noop_reason,omitempty"`
	Message          string         `json:"message,omitempty"`
	Upstream         *UpstreamCheck `json:"upstream,omitempty"`
	Warnings         []string       `json:"-"`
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
	} else if slug, slugErr := DeriveSlug(stInfo.Branch); slugErr == nil {
		if st, openErr := store.Open(topo.CommonDir, slug); openErr == nil {
			if rawSec, ok, corrupted, readErr := st.ReadSection("worktree"); readErr == nil && ok && !corrupted {
				var meta DeliveryMeta
				if json.Unmarshal(rawSec, &meta) == nil && meta.TargetRef != "" {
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

	// Perform a single bounded, non-interactive, read-only same-name upstream check only when
	// there is a squashing candidate (at least 2 spine commits or an explicit --base).
	var (
		upstream *UpstreamCheck
		warnings []string
	)
	if len(spine) >= 2 || (len(spine) > 0 && opts.BaseRef != "") {
		timeout := opts.UpstreamTimeout
		if timeout <= 0 {
			timeout = defaultUpstreamTimeout
		}
		var err error
		upstream, warnings, err = checkSameNameUpstream(r, topo.CurrentRoot, stInfo.Branch, stInfo.HeadOID, ferRes.Stdout, publishedOIDs, timeout)
		if err != nil {
			return SquashResult{}, err
		}
	}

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
			Upstream:         upstream,
			Warnings:         warnings,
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
			Upstream:         upstream,
			Warnings:         warnings,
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
		Upstream:         upstream,
		Warnings:         warnings,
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

type upstreamConfig struct {
	hasSSHCommand     bool
	pushDefault       string
	remotes           map[string]struct{}
	branchRemotes     map[string]string
	branchPushRemotes map[string]string
}

func parseUpstreamConfig(raw []byte) upstreamConfig {
	cfg := upstreamConfig{
		remotes:           make(map[string]struct{}),
		branchRemotes:     make(map[string]string),
		branchPushRemotes: make(map[string]string),
	}
	for _, rec := range bytes.Split(raw, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		keyBytes, valBytes, ok := bytes.Cut(rec, []byte{'\n'})
		if !ok {
			continue
		}
		key := string(keyBytes)
		val := strings.TrimSpace(string(valBytes))
		switch {
		case key == "core.sshcommand":
			if val != "" {
				cfg.hasSSHCommand = true
			}
		case key == "remote.pushdefault":
			cfg.pushDefault = val
		case strings.HasPrefix(key, "remote."):
			rest := strings.TrimPrefix(key, "remote.")
			switch {
			case strings.HasSuffix(rest, ".url"):
				if name := strings.TrimSuffix(rest, ".url"); name != "" && val != "" {
					cfg.remotes[name] = struct{}{}
				}
			case strings.HasSuffix(rest, ".pushurl"):
				if name := strings.TrimSuffix(rest, ".pushurl"); name != "" && val != "" {
					cfg.remotes[name] = struct{}{}
				}
			}
		case strings.HasPrefix(key, "branch."):
			rest := strings.TrimPrefix(key, "branch.")
			switch {
			case strings.HasSuffix(rest, ".pushremote"):
				if name := strings.TrimSuffix(rest, ".pushremote"); name != "" {
					cfg.branchPushRemotes[name] = val
				}
			case strings.HasSuffix(rest, ".remote"):
				if name := strings.TrimSuffix(rest, ".remote"); name != "" {
					cfg.branchRemotes[name] = val
				}
			}
		}
	}
	return cfg
}

func isSafeRemoteName(name string) bool {
	if name == "" || name == "." || strings.HasPrefix(name, "-") {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c <= 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

func resolveUpstreamRemote(cfg upstreamConfig, branch string, forEachRefRaw []byte) (remote string, status string) {
	if r := cfg.branchPushRemotes[branch]; r != "" && r != "." {
		return r, ""
	}
	if cfg.pushDefault != "" && cfg.pushDefault != "." {
		if _, ok := cfg.remotes[cfg.pushDefault]; ok {
			return cfg.pushDefault, ""
		}
	}
	if r := cfg.branchRemotes[branch]; r != "" && r != "." {
		return r, ""
	}
	if _, ok := cfg.remotes["origin"]; ok {
		return "origin", ""
	}
	if len(cfg.remotes) == 0 {
		return "", "no_remote"
	}
	// Fallback when origin is absent: accept a unique configured remote that already tracks refs/remotes/<r>/<branch>.
	suffix := "/" + branch
	var match string
	matchCount := 0
	seen := make(map[string]struct{})
	for _, line := range strings.Split(strings.TrimSuffix(string(forEachRefRaw), "\n"), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 5 {
			continue
		}
		refName := parts[4]
		if !strings.HasPrefix(refName, "refs/remotes/") || !strings.HasSuffix(refName, suffix) {
			continue
		}
		r := strings.TrimSuffix(strings.TrimPrefix(refName, "refs/remotes/"), suffix)
		if _, ok := cfg.remotes[r]; !ok {
			continue
		}
		if _, dup := seen[r]; dup {
			continue
		}
		seen[r] = struct{}{}
		match = r
		matchCount++
	}
	if matchCount == 1 {
		return match, ""
	}
	return "", "ambiguous_remote"
}

func isValidHexOID(s string) bool {
	if len(s) != 40 || isZeroOID(s) {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func parseLSRemoteBranchTip(raw []byte, remoteRef string) (string, bool) {
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		oid, ref, ok := strings.Cut(line, "\t")
		if !ok || ref != remoteRef {
			continue
		}
		if isValidHexOID(oid) {
			return oid, true
		}
	}
	return "", false
}

func shortOID(oid string) string {
	if len(oid) > 12 {
		return oid[:12]
	}
	return oid
}

func isExecGitRunner(r gitprobe.GitRunner) bool {
	switch r.(type) {
	case gitprobe.ExecGitRunner, *gitprobe.ExecGitRunner:
		return true
	default:
		return false
	}
}

func mergeLSRemoteEnv(base []string, overrides ...string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	keys := make(map[string]struct{}, len(overrides))
	for _, kv := range overrides {
		if k, _, ok := strings.Cut(kv, "="); ok {
			keys[k] = struct{}{}
		}
	}
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if ok {
			if _, drop := keys[k]; drop {
				continue
			}
		}
		out = append(out, kv)
	}
	return append(out, overrides...)
}

func runUpstreamGit(dir string, timeout time.Duration, hasSSHCommand, withSSH bool, gitArgs ...string) (res gitprobe.GitResult, timedOut bool, err error) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		return gitprobe.GitResult{}, false, errcode.Wrap(errcode.ErrInternal, "locate git in PATH", err)
	}
	args := make([]string, 0, len(gitArgs)+5)
	args = append(args, "-c", "core.askPass=")
	if withSSH && !hasSSHCommand && os.Getenv("GIT_SSH_COMMAND") == "" && os.Getenv("GIT_SSH") == "" {
		args = append(args, "-c", "core.sshCommand=ssh -o BatchMode=yes -o ConnectTimeout=5")
	}
	args = append(args, gitArgs...)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, gitBin, args...)
	cmd.Dir = dir
	cmd.Stdin = nil
	cmd.Env = mergeLSRemoteEnv(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=",
		"SSH_ASKPASS=",
		"GCM_INTERACTIVE=never",
		"SSH_ASKPASS_REQUIRE=never",
		"GIT_NO_LAZY_FETCH=1",
		"LC_ALL=C",
	)
	cmd.WaitDelay = 200 * time.Millisecond
	configureLSRemoteCmd(cmd)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return gitprobe.GitResult{ExitCode: -1, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, true, nil
	}
	if runErr == nil {
		return gitprobe.GitResult{ExitCode: 0, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, false, nil
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return gitprobe.GitResult{ExitCode: exitErr.ExitCode(), Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, false, nil
	}
	return gitprobe.GitResult{ExitCode: -1, Stderr: []byte(runErr.Error())}, false, nil
}

func runLocalNoLazyGit(r gitprobe.GitRunner, dir string, timeout time.Duration, args ...string) (gitprobe.GitResult, bool, error) {
	if isExecGitRunner(r) {
		return runUpstreamGit(dir, timeout, true, false, args...)
	}
	res, err := r.Run(dir, nil, args...)
	return res, false, err
}

func checkSameNameUpstream(
	r gitprobe.GitRunner,
	workDir, branch, headOID string,
	forEachRefRaw []byte,
	publishedOIDs map[string]struct{},
	timeout time.Duration,
) (*UpstreamCheck, []string, error) {
	cfgRes, err := r.Run(workDir, nil,
		"--no-optional-locks", "config", "--null", "--get-regexp",
		`^(core\.sshcommand|remote\.pushdefault|remote\..+\.(url|pushurl)|branch\..+\.(remote|pushremote))$`,
	)
	if err != nil {
		return nil, nil, err
	}
	if cfgRes.ExitCode != 0 && cfgRes.ExitCode != 1 {
		return nil, nil, classifyGitErr("git config", cfgRes)
	}
	var cfg upstreamConfig
	if cfgRes.ExitCode == 0 {
		cfg = parseUpstreamConfig(cfgRes.Stdout)
	} else {
		cfg = parseUpstreamConfig(nil)
	}

	remote, fallbackStatus := resolveUpstreamRemote(cfg, branch, forEachRefRaw)
	if fallbackStatus == "no_remote" {
		return &UpstreamCheck{Status: "no_remote", Verified: false}, nil, nil
	}
	if fallbackStatus == "ambiguous_remote" {
		msg := fmt.Sprintf("no unambiguous upstream remote configured for branch %q; skipped remote check and kept local protection only", branch)
		return &UpstreamCheck{Status: "ambiguous_remote", Verified: false, Detail: msg}, []string{msg}, nil
	}
	if !isSafeRemoteName(remote) {
		msg := fmt.Sprintf("upstream remote name %q is invalid for read-only query; skipped remote check and kept local protection only", remote)
		return &UpstreamCheck{Status: "unavailable", Remote: remote, Verified: false, Detail: msg}, []string{msg}, nil
	}

	remoteRef := "refs/heads/" + branch
	var (
		lsRes    gitprobe.GitResult
		timedOut bool
	)
	if isExecGitRunner(r) {
		lsRes, timedOut, err = runUpstreamGit(workDir, timeout, cfg.hasSSHCommand, true, "--no-optional-locks", "ls-remote", "--heads", "--", remote, remoteRef)
		if err != nil {
			return nil, nil, err
		}
	} else {
		lsRes, err = r.Run(workDir, nil, "--no-optional-locks", "ls-remote", "--heads", "--", remote, remoteRef)
		if err != nil {
			return nil, nil, err
		}
	}

	if timedOut {
		msg := fmt.Sprintf("timed out querying upstream %s/%s after %s; could not verify remote pushed commits (kept known local protection; no fetch/rebase/force-push performed)", remote, branch, timeout)
		return &UpstreamCheck{Status: "timeout", Remote: remote, RemoteRef: remoteRef, Verified: false, Detail: msg}, []string{msg}, nil
	}
	if lsRes.ExitCode != 0 {
		detail := strings.TrimSpace(string(lsRes.Stderr))
		if detail == "" {
			detail = fmt.Sprintf("exit code %d", lsRes.ExitCode)
		}
		msg := fmt.Sprintf("unable to query upstream %s/%s (%s); could not verify remote pushed commits (kept known local protection; no fetch/rebase/force-push performed)", remote, branch, detail)
		return &UpstreamCheck{Status: "unavailable", Remote: remote, RemoteRef: remoteRef, Verified: false, Detail: msg}, []string{msg}, nil
	}

	remoteOID, found := parseLSRemoteBranchTip(lsRes.Stdout, remoteRef)
	if !found {
		return &UpstreamCheck{Status: "verified_absent", Remote: remote, RemoteRef: remoteRef, Verified: true}, nil, nil
	}

	// Verify remote tip exists as a commit object locally (with lazy fetch disabled) before passing it to rev-list --stdin.
	objRes, objTimedOut, err := runLocalNoLazyGit(r, workDir, timeout, "--no-optional-locks", "rev-parse", "--verify", "--quiet", remoteOID+"^{commit}")
	if err != nil {
		return nil, nil, err
	}
	if objTimedOut || objRes.ExitCode != 0 || strings.TrimSpace(string(objRes.Stdout)) != remoteOID {
		msg := fmt.Sprintf("upstream %s/%s points to commit %s missing from local object store; could not verify remote pushed boundary (run 'git fetch %s' manually; no auto-fetch performed)", remote, branch, shortOID(remoteOID), remote)
		return &UpstreamCheck{Status: "missing_local_object", Remote: remote, RemoteRef: remoteRef, RemoteOID: remoteOID, Verified: false, Detail: msg}, []string{msg}, nil
	}

	if remoteOID == headOID {
		publishedOIDs[remoteOID] = struct{}{}
		return &UpstreamCheck{Status: "verified_ancestor", Remote: remote, RemoteRef: remoteRef, RemoteOID: remoteOID, Verified: true}, nil, nil
	}

	ancRes, ancTimedOut, err := runLocalNoLazyGit(r, workDir, timeout, "--no-optional-locks", "merge-base", "--is-ancestor", remoteOID, headOID)
	if err != nil {
		return nil, nil, err
	}
	if ancTimedOut || ancRes.ExitCode > 1 {
		msg := fmt.Sprintf("could not inspect ancestry of upstream %s/%s (%s) against HEAD; kept known local protection (no auto-fetch performed)", remote, branch, shortOID(remoteOID))
		return &UpstreamCheck{Status: "missing_local_object", Remote: remote, RemoteRef: remoteRef, RemoteOID: remoteOID, Verified: false, Detail: msg}, []string{msg}, nil
	}
	if ancRes.ExitCode == 0 {
		publishedOIDs[remoteOID] = struct{}{}
		return &UpstreamCheck{Status: "verified_ancestor", Remote: remote, RemoteRef: remoteRef, RemoteOID: remoteOID, Verified: true}, nil, nil
	}

	aheadRes, aheadTimedOut, err := runLocalNoLazyGit(r, workDir, timeout, "--no-optional-locks", "merge-base", "--is-ancestor", headOID, remoteOID)
	if err != nil {
		return nil, nil, err
	}
	if aheadTimedOut || aheadRes.ExitCode > 1 {
		msg := fmt.Sprintf("could not inspect ancestry of upstream %s/%s (%s) against HEAD; kept known local protection (no auto-fetch performed)", remote, branch, shortOID(remoteOID))
		return &UpstreamCheck{Status: "missing_local_object", Remote: remote, RemoteRef: remoteRef, RemoteOID: remoteOID, Verified: false, Detail: msg}, []string{msg}, nil
	}
	if aheadRes.ExitCode == 0 {
		publishedOIDs[remoteOID] = struct{}{}
		msg := fmt.Sprintf("upstream %s/%s (%s) is ahead of local HEAD; no unshared commits left to squash", remote, branch, shortOID(remoteOID))
		return &UpstreamCheck{Status: "verified_remote_ahead", Remote: remote, RemoteRef: remoteRef, RemoteOID: remoteOID, Verified: true, Detail: msg}, []string{msg}, nil
	}

	// Diverged: protect known common ancestors via ^remoteOID only when a merge-base exists.
	mbRes, mbTimedOut, err := runLocalNoLazyGit(r, workDir, timeout, "--no-optional-locks", "merge-base", remoteOID, headOID)
	if err != nil {
		return nil, nil, err
	}
	if !mbTimedOut && mbRes.ExitCode == 0 {
		mbOID := strings.TrimSpace(string(mbRes.Stdout))
		if isValidHexOID(mbOID) {
			publishedOIDs[remoteOID] = struct{}{}
			msg := fmt.Sprintf("local %s and upstream %s/%s (%s) have diverged; protected known common ancestor %s (no fetch/rebase/force-push performed)", branch, remote, branch, shortOID(remoteOID), shortOID(mbOID))
			return &UpstreamCheck{Status: "diverged", Remote: remote, RemoteRef: remoteRef, RemoteOID: remoteOID, Verified: false, Detail: msg}, []string{msg}, nil
		}
	}
	if mbTimedOut || mbRes.ExitCode > 1 {
		msg := fmt.Sprintf("could not inspect common ancestor with upstream %s/%s (%s); kept known local protection (no auto-fetch performed)", remote, branch, shortOID(remoteOID))
		return &UpstreamCheck{Status: "missing_local_object", Remote: remote, RemoteRef: remoteRef, RemoteOID: remoteOID, Verified: false, Detail: msg}, []string{msg}, nil
	}

	msg := fmt.Sprintf("local %s and upstream %s/%s (%s) have diverged with no common ancestor in local history; remote boundary unverified (kept known local protection; no fetch/rebase/force-push performed)", branch, remote, branch, shortOID(remoteOID))
	return &UpstreamCheck{Status: "diverged", Remote: remote, RemoteRef: remoteRef, RemoteOID: remoteOID, Verified: false, Detail: msg}, []string{msg}, nil
}
