package release

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/no7mks/mdf/internal/changelog"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
)

// SupportLineOptions configures read-only preflight planning and on-demand alignment of support/<M.m>.
type SupportLineOptions struct {
	RepoDir   string
	CommonDir string
	Line      string // "<major>.<minor>" or "support/<major>.<minor>"
	Remote    string // default "origin"
	Runner    gitprobe.GitRunner
}

type supportTagCandidate struct {
	Name      string
	SemVer    SemVer
	TagOID    string
	CommitOID string
	FromLocal bool
}

// SupportLinePlan captures the 100% read-only inspection result of PlanSupportLine (zero .git writes).
type SupportLinePlan struct {
	Line               string
	Branch             string // "support/<M.m>"
	Remote             string
	LocalOID           string
	RemoteOID          string
	HasRemoteBranch    bool
	MaxTag             string
	MaxTagOID          string
	RemoteReachable    bool
	MissingObjects     []string
	MissingRemoteTags  []string
	CheckedOutWorktree string
	CheckedOutDirty    bool
	TargetOID          string // resolved when all objects exist locally
	NeedsFetch         bool

	allTags []supportTagCandidate
}

// SupportLineResult reports the post-alignment state of refs/heads/support/<M.m>.
type SupportLineResult struct {
	Line             string `json:"line"`
	Branch           string `json:"branch"`
	BaseOID          string `json:"base_oid"`
	PreviousLocalOID string `json:"previous_local_oid,omitempty"`
	Updated          bool   `json:"updated"`
	Created          bool   `json:"created"`
	Fetched          bool   `json:"fetched"`
}

// PlanSupportLine inspects local and remote support/<M.m> refs and tags STRICTLY READ-ONLY
// (zero .git writes). It uses `git --no-optional-locks ls-remote` without `--refs` to accurately
// distinguish annotated tag object OIDs from `^{}` peeled commit OIDs, and immediately rejects
// empty baselines, already-local divergences/missing published tags, or dirty checked-out trees.
func PlanSupportLine(opts SupportLineOptions) (SupportLinePlan, error) {
	r := defaultGitRunner(opts.Runner)
	maj, min, line, ok := ParseSupportLine(opts.Line)
	if !ok {
		return SupportLinePlan{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --support line %q (expected <major>.<minor>)", opts.Line))
	}
	remote := strings.TrimSpace(opts.Remote)
	if remote == "" {
		remote = "origin"
	}
	branch := "support/" + line
	dir := opts.RepoDir
	if dir == "" {
		dir = opts.CommonDir
	}

	plan := SupportLinePlan{
		Line:   line,
		Branch: branch,
		Remote: remote,
	}

	// 1) Read local refs/heads/support/<M.m> and local tracking refs/remotes/<remote>/support/<M.m>.
	if oid, err := resolveCommitOID(r, dir, "refs/heads/"+branch); err == nil {
		plan.LocalOID = oid
	}
	localTrackingOID := ""
	if oid, err := resolveCommitOID(r, dir, "refs/remotes/"+remote+"/"+branch); err == nil {
		localTrackingOID = oid
	}

	// 2) Read local same-line stable tags.
	tagMap := make(map[string]supportTagCandidate)
	localTags, err := listLocalStableTags(r, dir)
	if err != nil {
		return SupportLinePlan{}, err
	}
	for _, t := range localTags {
		if t.SemVer.Major == maj && t.SemVer.Minor == min && t.SemVer.Prerelease == "" {
			tagMap[t.Name] = supportTagCandidate{
				Name:      t.Name,
				SemVer:    t.SemVer,
				TagOID:    t.ObjectOID,
				CommitOID: t.CommitOID,
				FromLocal: true,
			}
		}
	}

	// 3) Read remote refs read-only via `ls-remote` (NO `--refs` so `^{}` peeled commit OIDs appear!).
	hasRemoteURL := false
	if uRes, uErr := r.Run(dir, nil, "--no-optional-locks", "config", "--get", "remote."+remote+".url"); uErr == nil && uRes.ExitCode == 0 && strings.TrimSpace(string(uRes.Stdout)) != "" {
		hasRemoteURL = true
	}
	if hasRemoteURL {
		lsRes, lsErr := r.Run(dir, nil, "--no-optional-locks",
			"ls-remote", remote, "refs/heads/"+branch, "refs/tags/v"+line+".*")
		if lsErr == nil && lsRes.ExitCode == 0 {
			plan.RemoteReachable = true
			rawTagOID := make(map[string]string)
			peeledTagOID := make(map[string]string)
			for _, lineStr := range strings.Split(strings.TrimSpace(string(lsRes.Stdout)), "\n") {
				fields := strings.Fields(lineStr)
				if len(fields) != 2 || !forge.IsValidSHA40(fields[0]) {
					continue
				}
				oid, ref := fields[0], fields[1]
				if ref == "refs/heads/"+branch {
					plan.RemoteOID = oid
					plan.HasRemoteBranch = true
					continue
				}
				if strings.HasPrefix(ref, "refs/tags/") {
					name := strings.TrimPrefix(ref, "refs/tags/")
					if strings.HasSuffix(name, "^{}") {
						base := strings.TrimSuffix(name, "^{}")
						peeledTagOID[base] = oid
					} else {
						rawTagOID[name] = oid
					}
				}
			}
			for name, tOID := range rawTagOID {
				sv, ok := ParseStrictSemVer(name)
				if !ok || sv.Prerelease != "" || sv.Major != maj || sv.Minor != min {
					continue
				}
				cOID := tOID
				if peeled, hasPeeled := peeledTagOID[name]; hasPeeled {
					cOID = peeled
				}
				// Remote truth takes precedence over stale local tags of same name if reachable.
				tagMap[name] = supportTagCandidate{
					Name:      name,
					SemVer:    sv,
					TagOID:    tOID,
					CommitOID: cOID,
					FromLocal: false,
				}
			}
		}
	}
	// If remote was not reachable, fall back to local tracking ref if present.
	if !plan.RemoteReachable && localTrackingOID != "" {
		plan.RemoteOID = localTrackingOID
	}

	// Collect sorted tags and identify T_max.
	for _, tc := range tagMap {
		plan.allTags = append(plan.allTags, tc)
	}
	sort.Slice(plan.allTags, func(i, j int) bool {
		return CompareSemVer(plan.allTags[i].SemVer, plan.allTags[j].SemVer) < 0
	})
	if len(plan.allTags) > 0 {
		top := plan.allTags[len(plan.allTags)-1]
		plan.MaxTag = top.Name
		plan.MaxTagOID = top.CommitOID
	}

	// All empty -> ERR_TARGET_NOT_FOUND (zero .git writes).
	if plan.LocalOID == "" && plan.RemoteOID == "" && plan.MaxTagOID == "" {
		return SupportLinePlan{}, errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("no local/remote %s branch or v%s.* release tag found", branch, line))
	}

	// Check which candidate commits already exist locally vs need on-demand fetch.
	seenMissing := make(map[string]bool)
	localPresent := make(map[string]bool)
	checkCandidate := func(oid string) bool {
		if oid == "" {
			return false
		}
		if typ, ok := readObjectType(r, dir, oid); ok && typ == "commit" {
			localPresent[oid] = true
			return true
		}
		if !seenMissing[oid] {
			seenMissing[oid] = true
			plan.MissingObjects = append(plan.MissingObjects, oid)
		}
		return false
	}

	checkCandidate(plan.LocalOID)
	checkCandidate(plan.RemoteOID)
	for _, tc := range plan.allTags {
		if !checkCandidate(tc.CommitOID) && !tc.FromLocal {
			plan.MissingRemoteTags = append(plan.MissingRemoteTags, tc.Name)
		}
	}
	sort.Strings(plan.MissingObjects)
	sort.Strings(plan.MissingRemoteTags)
	plan.NeedsFetch = len(plan.MissingObjects) > 0

	// Validate ancestry among all locally-present commits RIGHT NOW (read-only, zero .git writes!).
	presentList := make([]string, 0, len(localPresent))
	for oid := range localPresent {
		presentList = append(presentList, oid)
	}
	sort.Strings(presentList)
	localUpper, okUpper, err := findUniqueUpperBound(r, dir, presentList)
	if err != nil {
		return SupportLinePlan{}, err
	}
	if len(presentList) > 0 && !okUpper {
		return SupportLinePlan{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("support line %s has diverged commits or missing published tag ancestry; resolve divergence manually before starting patch work", branch))
	}
	if !plan.NeedsFetch {
		plan.TargetOID = localUpper
	}

	// Inspect if support/<M.m> is currently checked out in any worktree and whether it is dirty.
	wtPath, dirty, err := inspectCheckedOutBranch(r, dir, branch)
	if err != nil {
		return SupportLinePlan{}, err
	}
	plan.CheckedOutWorktree = wtPath
	plan.CheckedOutDirty = dirty

	// If we already know from local facts that L != localUpper (needs fast-forward) and checked-out tree is dirty -> fail read-only!
	if plan.CheckedOutDirty && plan.LocalOID != "" && localUpper != "" && localUpper != plan.LocalOID {
		return SupportLinePlan{}, errcode.New(errcode.ErrWorktreeUnclean, fmt.Sprintf("checked-out worktree %q for %s is dirty; clean it before fast-forwarding %s", plan.CheckedOutWorktree, branch, branch))
	}

	return plan, nil
}

// EnsureSupportLine executes the on-demand fetch (only when remote commit objects are missing
// locally, using `--no-tags --no-write-fetch-head` and never writing local refs/tags/** or FETCH_HEAD),
// confirms a unique safe fast-forward upper bound S, and aligns/creates refs/heads/support/<M.m>.
func EnsureSupportLine(opts SupportLineOptions, plan SupportLinePlan) (SupportLineResult, error) {
	r := defaultGitRunner(opts.Runner)
	dir := opts.RepoDir
	if dir == "" {
		dir = opts.CommonDir
	}

	if plan.NeedsFetch {
		// Fetch missing remote branch object (update remote-tracking ref ONLY when remote branch exists).
		if plan.HasRemoteBranch && plan.RemoteOID != "" {
			if typ, ok := readObjectType(r, dir, plan.RemoteOID); !ok || typ != "commit" {
				refspec := fmt.Sprintf("+refs/heads/%s:refs/remotes/%s/%s", plan.Branch, plan.Remote, plan.Branch)
				fRes, fErr := r.Run(dir, nil, "fetch", "--no-tags", "--no-write-fetch-head", plan.Remote, refspec)
				if fErr != nil {
					return SupportLineResult{}, fErr
				}
				if fRes.ExitCode != 0 {
					return SupportLineResult{}, errcode.New(errcode.ErrForgeUnavailable, fmt.Sprintf("fetch %s failed: %s", plan.Branch, strings.TrimSpace(string(fRes.Stderr))))
				}
			}
		}
		// Fetch missing remote tag objects without writing local refs/tags/** or FETCH_HEAD.
		for _, tagName := range plan.MissingRemoteTags {
			fRes, fErr := r.Run(dir, nil, "fetch", "--no-tags", "--no-write-fetch-head", plan.Remote, "refs/tags/"+tagName)
			if fErr != nil {
				return SupportLineResult{}, fErr
			}
			if fRes.ExitCode != 0 {
				return SupportLineResult{}, errcode.New(errcode.ErrForgeUnavailable, fmt.Sprintf("fetch tag %s objects failed: %s", tagName, strings.TrimSpace(string(fRes.Stderr))))
			}
		}
	}

	// Verify all candidate OIDs are real local commits now.
	allOIDSet := make(map[string]struct{})
	addOID := func(oid string) error {
		if oid == "" {
			return nil
		}
		typ, ok := readObjectType(r, dir, oid)
		if !ok || typ != "commit" {
			return errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("candidate object %s on %s is not a valid local commit", oid, plan.Branch))
		}
		allOIDSet[oid] = struct{}{}
		return nil
	}
	if err := addOID(plan.LocalOID); err != nil {
		return SupportLineResult{}, err
	}
	if err := addOID(plan.RemoteOID); err != nil {
		return SupportLineResult{}, err
	}
	for _, tc := range plan.allTags {
		if err := addOID(tc.CommitOID); err != nil {
			return SupportLineResult{}, err
		}
	}

	allOIDs := make([]string, 0, len(allOIDSet))
	for oid := range allOIDSet {
		allOIDs = append(allOIDs, oid)
	}
	sort.Strings(allOIDs)

	upper, okUpper, err := findUniqueUpperBound(r, dir, allOIDs)
	if err != nil {
		return SupportLineResult{}, err
	}
	if !okUpper || upper == "" {
		return SupportLineResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("support line %s cannot fast-forward safely (diverged local/remote branch or missing published tag)", plan.Branch))
	}

	// Align or create local refs/heads/support/<M.m> only AFTER safe upper bound S is verified.
	if plan.LocalOID != upper {
		if plan.CheckedOutWorktree != "" {
			// Re-verify cleanliness of checked-out worktree right before advancing.
			_, dirty, dErr := inspectCheckedOutBranch(r, dir, plan.Branch)
			if dErr != nil {
				return SupportLineResult{}, dErr
			}
			if dirty {
				return SupportLineResult{}, errcode.New(errcode.ErrWorktreeUnclean, fmt.Sprintf("checked-out worktree %q for %s is dirty; clean it before fast-forwarding %s", plan.CheckedOutWorktree, plan.Branch, plan.Branch))
			}
			// Fast-forward the same branch (support/<M.m>) in its clean checked-out worktree.
			ffRes, ffErr := r.Run(plan.CheckedOutWorktree, nil, "merge", "--ff-only", upper)
			if ffErr != nil {
				return SupportLineResult{}, ffErr
			}
			if ffRes.ExitCode != 0 {
				return SupportLineResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("failed to fast-forward %s to %s: %s", plan.Branch, upper, strings.TrimSpace(string(ffRes.Stderr))))
			}
		} else if plan.LocalOID == "" {
			uRes, uErr := r.Run(dir, nil, "update-ref", "refs/heads/"+plan.Branch, upper, "")
			if uErr != nil {
				return SupportLineResult{}, uErr
			}
			if uRes.ExitCode != 0 {
				return SupportLineResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("failed to create %s at %s: %s", plan.Branch, upper, strings.TrimSpace(string(uRes.Stderr))))
			}
		} else {
			uRes, uErr := r.Run(dir, nil, "update-ref", "refs/heads/"+plan.Branch, upper, plan.LocalOID)
			if uErr != nil {
				return SupportLineResult{}, uErr
			}
			if uRes.ExitCode != 0 {
				return SupportLineResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("failed to update %s from %s to %s: %s", plan.Branch, plan.LocalOID, upper, strings.TrimSpace(string(uRes.Stderr))))
			}
		}
	}

	return SupportLineResult{
		Line:             plan.Line,
		Branch:           plan.Branch,
		BaseOID:          upper,
		PreviousLocalOID: plan.LocalOID,
		Updated:          plan.LocalOID != upper,
		Created:          plan.LocalOID == "",
		Fetched:          plan.NeedsFetch,
	}, nil
}

// findUniqueUpperBound returns the unique commit S in oids such that every X in oids satisfies is-ancestor(X, S).
func findUniqueUpperBound(r gitprobe.GitRunner, dir string, oids []string) (string, bool, error) {
	if len(oids) == 0 {
		return "", false, nil
	}
	if len(oids) == 1 {
		return oids[0], true, nil
	}
	var uppers []string
	for _, cand := range oids {
		isUpper := true
		for _, other := range oids {
			if cand == other {
				continue
			}
			anc, err := IsAncestor(r, dir, other, cand)
			if err != nil {
				return "", false, err
			}
			if !anc {
				isUpper = false
				break
			}
		}
		if isUpper {
			uppers = append(uppers, cand)
		}
	}
	if len(uppers) != 1 {
		return "", false, nil
	}
	return uppers[0], true, nil
}

func inspectCheckedOutBranch(r gitprobe.GitRunner, dir, branch string) (wtPath string, dirty bool, err error) {
	res, err := r.Run(dir, nil, "--no-optional-locks", "worktree", "list", "--porcelain")
	if err != nil || res.ExitCode != 0 {
		return "", false, err
	}
	wantRef := "refs/heads/" + branch
	var curPath string
	for _, rawLine := range strings.Split(string(res.Stdout), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			curPath = ""
			continue
		}
		if strings.HasPrefix(line, "worktree ") {
			curPath = strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
		} else if strings.HasPrefix(line, "branch ") && strings.TrimSpace(strings.TrimPrefix(line, "branch ")) == wantRef {
			wtPath = curPath
			break
		}
	}
	if wtPath == "" {
		return "", false, nil
	}
	stRes, err := r.Run(wtPath, nil, "--no-optional-locks", "status", "--porcelain=v1")
	if err != nil {
		return wtPath, false, err
	}
	return wtPath, len(bytes.TrimSpace(stRes.Stdout)) > 0, nil
}

// --- Tag inspection & Publish ---

// TagInspection summarizes local and remote tag state before publish.
type TagInspection struct {
	TagName          string
	LocalExists      bool
	LocalTagOID      string
	RemoteExists     bool
	RemoteTagOID     string
	AlreadyPublished bool
}

func normalizeTagBody(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.TrimRight(s, "\n")
}

// InspectRemoteAndLocalTag checks local and (optionally) remote refs/tags/<tagName>.
// It rejects lightweight tags, mismatched target commits, or mismatched tag messages with
// ERR_RELEASE_TAG_CONFLICT (never using --force).
func InspectRemoteAndLocalTag(
	r gitprobe.GitRunner,
	repoDir, remote, tagName, expectedCommitOID, expectedBody string,
	checkRemote, dryRun bool,
) (TagInspection, error) {
	r = defaultGitRunner(r)
	var out TagInspection
	out.TagName = tagName

	// 1) Local tag check (read-only).
	locRes, err := r.Run(repoDir, nil, "--no-optional-locks", "for-each-ref",
		"--format=%(objecttype)\t%(objectname)\t%(*objectname)\t%(contents)",
		"refs/tags/"+tagName,
	)
	if err != nil {
		return TagInspection{}, err
	}
	if locRes.ExitCode == 0 && strings.TrimSpace(string(locRes.Stdout)) != "" {
		// Split first 3 tab fields; contents may contain newlines/tabs.
		raw := string(locRes.Stdout)
		parts := strings.SplitN(raw, "\t", 4)
		if len(parts) < 4 {
			return TagInspection{}, errcode.New(ErrReleaseTagConflict, fmt.Sprintf("local tag %s has unreadable metadata", tagName))
		}
		objType, tagOID, peeledOID, body := parts[0], parts[1], parts[2], parts[3]
		if objType != "tag" {
			return TagInspection{}, errcode.New(ErrReleaseTagConflict, fmt.Sprintf("local tag %s is lightweight (%s), expected annotated tag pointing to %s", tagName, objType, expectedCommitOID))
		}
		if peeledOID != expectedCommitOID {
			return TagInspection{}, errcode.New(ErrReleaseTagConflict, fmt.Sprintf("local tag %s points to %s instead of %s", tagName, peeledOID, expectedCommitOID))
		}
		if expectedBody != "" && normalizeTagBody(body) != normalizeTagBody(expectedBody) {
			return TagInspection{}, errcode.New(ErrReleaseTagConflict, fmt.Sprintf("local tag %s message body does not match expected release message", tagName))
		}
		out.LocalExists = true
		out.LocalTagOID = tagOID
	}

	// 2) Remote tag check (skipped on --dry-run to keep dry-run strictly 0 network/fetch).
	if checkRemote && !dryRun {
		lsRes, err := r.Run(repoDir, nil, "--no-optional-locks",
			"ls-remote", remote, "refs/tags/"+tagName, "refs/tags/"+tagName+"^{}")
		if err != nil {
			return TagInspection{}, err
		}
		if lsRes.ExitCode != 0 {
			return TagInspection{}, errcode.New(errcode.ErrForgeUnavailable, fmt.Sprintf("ls-remote %s for tag %s failed: %s", remote, tagName, strings.TrimSpace(string(lsRes.Stderr))))
		}
		var remTagOID, remPeeledOID string
		for _, line := range strings.Split(strings.TrimSpace(string(lsRes.Stdout)), "\n") {
			fields := strings.Fields(line)
			if len(fields) != 2 || !forge.IsValidSHA40(fields[0]) {
				continue
			}
			if fields[1] == "refs/tags/"+tagName {
				remTagOID = fields[0]
			} else if fields[1] == "refs/tags/"+tagName+"^{}" {
				remPeeledOID = fields[0]
			}
		}
		if remTagOID != "" {
			if remPeeledOID == "" {
				return TagInspection{}, errcode.New(ErrReleaseTagConflict, fmt.Sprintf("remote tag %s on %s is lightweight; refusing to overwrite", tagName, remote))
			}
			if remPeeledOID != expectedCommitOID {
				return TagInspection{}, errcode.New(ErrReleaseTagConflict, fmt.Sprintf("remote tag %s on %s points to %s instead of %s", tagName, remote, remPeeledOID, expectedCommitOID))
			}
			// Verify remote tag body matches expectedBody (fetch object without writing refs/tags or FETCH_HEAD if missing).
			if expectedBody != "" {
				if _, ok := readObjectType(r, repoDir, remTagOID); !ok {
					fRes, fErr := r.Run(repoDir, nil, "fetch", "--no-tags", "--no-write-fetch-head", remote, "refs/tags/"+tagName)
					if fErr != nil || fRes.ExitCode != 0 {
						return TagInspection{}, errcode.New(errcode.ErrForgeUnavailable, fmt.Sprintf("fetch remote tag %s object for verification failed", tagName))
					}
				}
				body, ok := readTagObjectBody(r, repoDir, remTagOID)
				if !ok || normalizeTagBody(body) != normalizeTagBody(expectedBody) {
					return TagInspection{}, errcode.New(ErrReleaseTagConflict, fmt.Sprintf("remote tag %s message body does not match expected release message", tagName))
				}
			}
			out.RemoteExists = true
			out.RemoteTagOID = remTagOID
			out.AlreadyPublished = true
		}
	} else if !checkRemote && out.LocalExists {
		out.AlreadyPublished = true
	}

	return out, nil
}

func readTagObjectBody(r gitprobe.GitRunner, dir, tagOID string) (string, bool) {
	res, err := r.Run(dir, nil, "--no-optional-locks", "cat-file", "tag", tagOID)
	if err != nil || res.ExitCode != 0 {
		return "", false
	}
	raw := string(res.Stdout)
	idx := strings.Index(raw, "\n\n")
	if idx < 0 {
		return "", true
	}
	return raw[idx+2:], true
}

// CommitCIOutcome represents the result of checking remote commit-level CI for an exact SHA.
type CommitCIOutcome struct {
	Status string // "checks_passed", "ci_failed", "timeout", "pending"
	Detail string
	Polls  int
}

// PublishOptions configures fixed-commit annotated SemVer tag publishing for trunk or support/<M.m>.
type PublishOptions struct {
	RepoRoot      string
	CommonDir     string
	Branch        string // branch to push in pr mode (e.g. "release/v1.2.0" or "support/1.2")
	TargetRef     string // "v4" or "support/1.2"
	Slug          string // delivery slug for persisting ReleaseMeta (optional for support line)
	Version       string // bare SemVer
	TargetCommit  string // exact 40-char commit OID R or M
	MergeMode     string // "pr" or "local"
	Remote        string // default "origin"
	TagMessage    string // optional; defaults to DefaultTagMessage(version)
	RequireChecks bool
	HasForge      bool   // true when GitHub remote or explicit --repo is configured
	RepoSlug      string // explicit --repo if set
	DryRun        bool
	PersistMeta   bool // true for trunk release branches
	Runner        gitprobe.GitRunner
	WatchChecks   func(ctx context.Context, commitSHA string, requireChecks bool) (CommitCIOutcome, error)
}

// PublishResult captures the structured result of release.Publish.
type PublishResult struct {
	Status          string `json:"status"` // "published", "already_published", "dry_run"
	Version         string `json:"version"`
	Tag             string `json:"tag"`
	PublishedCommit string `json:"published_commit"`
	PublishedTagOID string `json:"published_tag_oid,omitempty"`
	BranchPushed    bool   `json:"branch_pushed,omitempty"`
	TagPushed       bool   `json:"tag_pushed,omitempty"`
	CIStatus        string `json:"ci_status,omitempty"`
	DryRun          bool   `json:"dry_run,omitempty"`
}

// ValidateTargetCommitArtifacts verifies that targetCommit's tree has a valid non-empty CHANGELOG.md
// section for bareVer, and if changes/<ver>/release-notes.json exists at targetCommit, verifies that
// changes/<ver>/release-notes-<ver>.html exists and passes HTML self-audit.
func ValidateTargetCommitArtifacts(r gitprobe.GitRunner, repoDir, targetCommit, bareVer string) error {
	r = defaultGitRunner(r)
	catCL, err := r.Run(repoDir, nil, "--no-optional-locks", "cat-file", "-p", targetCommit+":CHANGELOG.md")
	if err != nil {
		return err
	}
	if catCL.ExitCode != 0 {
		return errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("commit %s does not contain CHANGELOG.md", targetCommit))
	}
	doc, diags := changelog.Parse(catCL.Stdout)
	if len(diags) > 0 {
		return errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("CHANGELOG.md at %s is invalid: %s", targetCommit, diags[0].Message))
	}
	var sec *changelog.Section
	for i := range doc.Sections {
		if !doc.Sections[i].Unreleased && doc.Sections[i].NormVersion == bareVer {
			cp := doc.Sections[i]
			sec = &cp
			break
		}
	}
	if sec == nil || !sectionHasItems(*sec) {
		return errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("CHANGELOG.md at %s has no non-empty section for version %s", targetCommit, bareVer))
	}

	// If release-notes.json exists in targetCommit, verify HTML exists and passes audit.
	jsonPath := ReleaseNotesJSONPath(bareVer)
	catJSON, jErr := r.Run(repoDir, nil, "--no-optional-locks", "cat-file", "-p", targetCommit+":"+jsonPath)
	if jErr == nil && catJSON.ExitCode == 0 {
		entries, eErr := ParseChangelogEntries(*sec)
		if eErr != nil {
			return errcode.Wrap(errcode.ErrDeliveryBlocked, "invalid CHANGELOG entries for release-notes.json", eErr)
		}
		if _, rErr := RenderReleaseNotes(catJSON.Stdout, entries, RenderNotesOptions{
			Version:  TagName(bareVer),
			Date:     sec.Date,
			Previous: "无",
		}); rErr != nil {
			return errcode.Wrap(errcode.ErrDeliveryBlocked, "release-notes.json failed validation at "+targetCommit, rErr)
		}
		htmlPath := ReleaseNotesHTMLPath(bareVer)
		catHTML, hErr := r.Run(repoDir, nil, "--no-optional-locks", "cat-file", "-p", targetCommit+":"+htmlPath)
		if hErr != nil || catHTML.ExitCode != 0 {
			return errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("%s is missing at commit %s while %s is present", htmlPath, targetCommit, jsonPath))
		}
		if aErr := AuditRenderedHTML(string(catHTML.Stdout), entries); aErr != nil {
			return errcode.Wrap(errcode.ErrDeliveryBlocked, htmlPath+" failed HTML audit at "+targetCommit, aErr)
		}
	}
	return nil
}

// CommitHasWorkflows reports whether commitSHA's tree contains any .github/workflows/*.yml or *.yaml file.
func CommitHasWorkflows(r gitprobe.GitRunner, repoDir, commitSHA string) bool {
	r = defaultGitRunner(r)
	res, err := r.Run(repoDir, nil, "--no-optional-locks", "ls-tree", "-r", "--name-only", "-z", commitSHA, "--", ".github/workflows")
	if err != nil || res.ExitCode != 0 {
		return false
	}
	for _, raw := range bytes.Split(res.Stdout, []byte{0}) {
		p := strings.ToLower(string(raw))
		if strings.HasSuffix(p, ".yml") || strings.HasSuffix(p, ".yaml") {
			return true
		}
	}
	return false
}

// Publish verifies release artifacts, inspects remote/local tags for idempotency or conflict,
// enforces exact-commit remote CI (zero downgrade on Forge errors or --require-checks), creates
// and pushes an annotated SemVer tag (zero --force), and locks PublishedCommit in ReleaseMeta.
func Publish(ctx context.Context, opts PublishOptions) (PublishResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	r := defaultGitRunner(opts.Runner)
	sv, ok := ParseStrictSemVer(opts.Version)
	if !ok {
		return PublishResult{}, errcode.New(ErrReleaseInvalid, fmt.Sprintf("invalid release version %q", opts.Version))
	}
	if !forge.IsValidSHA40(opts.TargetCommit) {
		return PublishResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid target commit SHA %q", opts.TargetCommit))
	}
	mergeMode := opts.MergeMode
	if mergeMode == "" {
		mergeMode = "pr"
	}
	if mergeMode == "local" && opts.RequireChecks {
		return PublishResult{}, errcode.New(errcode.ErrInvalidUsage, "flag --require-checks is not valid when merge_mode is 'local'")
	}
	remote := opts.Remote
	if remote == "" {
		remote = "origin"
	}
	tagName := sv.Canonical
	tagMsg := strings.TrimSpace(opts.TagMessage)
	if tagMsg == "" {
		tagMsg = DefaultTagMessage(sv.Bare)
	}

	// 1) Validate CHANGELOG & optional release-notes HTML at exact targetCommit.
	if err := ValidateTargetCommitArtifacts(r, opts.RepoRoot, opts.TargetCommit, sv.Bare); err != nil {
		return PublishResult{}, err
	}

	// 2) Inspect local & remote tag (remote read first in pr mode, zero --force).
	checkRemote := mergeMode == "pr"
	insp, err := InspectRemoteAndLocalTag(r, opts.RepoRoot, remote, tagName, opts.TargetCommit, tagMsg, checkRemote, opts.DryRun)
	if err != nil {
		return PublishResult{}, err
	}

	if opts.DryRun {
		ciStatus := "skipped_dry_run"
		if mergeMode == "local" {
			ciStatus = "skipped_local_mode"
		}
		return PublishResult{
			Status:          "dry_run",
			Version:         sv.Bare,
			Tag:             tagName,
			PublishedCommit: opts.TargetCommit,
			PublishedTagOID: insp.LocalTagOID,
			CIStatus:        ciStatus,
			DryRun:          true,
		}, nil
	}

	persistPublished := func(tagOID string) error {
		if !opts.PersistMeta || opts.CommonDir == "" || opts.Slug == "" {
			return nil
		}
		meta, _, _, rErr := ReadMeta(opts.CommonDir, opts.Slug)
		if rErr != nil {
			return rErr
		}
		meta.Version = sv.Bare
		if meta.TargetRef == "" {
			meta.TargetRef = opts.TargetRef
		}
		meta.PublishedCommit = opts.TargetCommit
		meta.PublishedTagOID = tagOID
		_, wErr := WriteMeta(opts.CommonDir, opts.Slug, meta)
		return wErr
	}

	// Idempotent recovery when tag is already published to exact targetCommit with matching body.
	if insp.AlreadyPublished {
		tagOID := insp.LocalTagOID
		if checkRemote && insp.RemoteTagOID != "" {
			tagOID = insp.RemoteTagOID
			if !insp.LocalExists {
				// Backfill local annotated tag ref without --force.
				uRes, uErr := r.Run(opts.RepoRoot, nil, "update-ref", "refs/tags/"+tagName, tagOID, "")
				if uErr != nil || uRes.ExitCode != 0 {
					return PublishResult{}, errcode.New(errcode.ErrInternal, fmt.Sprintf("backfill local tag %s failed", tagName))
				}
			}
		}
		if err := persistPublished(tagOID); err != nil {
			return PublishResult{}, err
		}
		return PublishResult{
			Status:          "already_published",
			Version:         sv.Bare,
			Tag:             tagName,
			PublishedCommit: opts.TargetCommit,
			PublishedTagOID: tagOID,
		}, nil
	}

	// 3) Local merge_mode: zero network, create annotated tag on TargetCommit & lock meta.
	if mergeMode == "local" {
		tagOID, err := createLocalAnnotatedTag(r, opts.RepoRoot, tagName, tagMsg, opts.TargetCommit)
		if err != nil {
			return PublishResult{}, err
		}
		if err := persistPublished(tagOID); err != nil {
			return PublishResult{}, err
		}
		return PublishResult{
			Status:          "published",
			Version:         sv.Bare,
			Tag:             tagName,
			PublishedCommit: opts.TargetCommit,
			PublishedTagOID: tagOID,
			CIStatus:        "skipped_local_mode",
		}, nil
	}

	// 4) PR merge_mode: non-force branch push -> exact-commit remote CI -> annotated tag -> non-force tag push.
	branchPushed := false
	if opts.Branch != "" {
		needsPush := true
		if lsRes, lsErr := r.Run(opts.RepoRoot, nil, "--no-optional-locks",
			"ls-remote", "--heads", remote, "refs/heads/"+opts.Branch); lsErr == nil && lsRes.ExitCode == 0 {
			fields := strings.Fields(string(lsRes.Stdout))
			if len(fields) >= 1 && fields[0] == opts.TargetCommit {
				needsPush = false
			}
		}
		if needsPush {
			pRes, pErr := r.Run(opts.RepoRoot, nil,
				"push", remote, opts.TargetCommit+":refs/heads/"+opts.Branch)
			if pErr != nil {
				return PublishResult{}, pErr
			}
			if pRes.ExitCode != 0 {
				return PublishResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("non-force push of %s to %s failed: %s", opts.Branch, remote, strings.TrimSpace(string(pRes.Stderr))))
			}
			branchPushed = true
		}
	}

	// Remote CI enforcement (zero silent downgrade!).
	hasWorkflows := CommitHasWorkflows(r, opts.RepoRoot, opts.TargetCommit)
	needCI := opts.RequireChecks || ((opts.HasForge || opts.RepoSlug != "") && hasWorkflows)
	ciStatus := "skipped_no_workflows"
	if needCI {
		if opts.WatchChecks == nil {
			if opts.RequireChecks || opts.RepoSlug != "" {
				return PublishResult{}, errcode.New(errcode.ErrForgeUnavailable, "remote commit CI verification requires a configured GitHub remote or --repo")
			}
			ciStatus = "skipped_non_forge_remote"
		} else {
			ciRes, ciErr := opts.WatchChecks(ctx, opts.TargetCommit, true)
			if ciErr != nil {
				// Propagate ERR_FORGE_* verbatim — NEVER downgrade!
				return PublishResult{}, ciErr
			}
			switch ciRes.Status {
			case "checks_passed":
				ciStatus = "passed"
			case "ci_failed":
				return PublishResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("remote CI failed for commit %s: %s", opts.TargetCommit, ciRes.Detail))
			case "pending":
				return PublishResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("remote CI checks are pending or missing for commit %s (--no-watch)", opts.TargetCommit))
			case "timeout":
				return PublishResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("timed out waiting for remote CI checks on commit %s", opts.TargetCommit))
			default:
				return PublishResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("remote CI not confirmed for commit %s (status=%s)", opts.TargetCommit, ciRes.Status))
			}
		}
	} else if !opts.HasForge && opts.RepoSlug == "" {
		ciStatus = "skipped_non_forge_remote"
	}

	// Create local annotated tag (if not already present) and push non-force.
	tagOID := insp.LocalTagOID
	if !insp.LocalExists {
		var tErr error
		tagOID, tErr = createLocalAnnotatedTag(r, opts.RepoRoot, tagName, tagMsg, opts.TargetCommit)
		if tErr != nil {
			return PublishResult{}, tErr
		}
	}

	ptRes, ptErr := r.Run(opts.RepoRoot, nil,
		"push", remote, "refs/tags/"+tagName+":refs/tags/"+tagName)
	if ptErr != nil {
		return PublishResult{}, ptErr
	}
	if ptRes.ExitCode != 0 {
		return PublishResult{}, errcode.New(ErrReleaseTagConflict, fmt.Sprintf("non-force push of tag %s to %s failed: %s", tagName, remote, strings.TrimSpace(string(ptRes.Stderr))))
	}

	if err := persistPublished(tagOID); err != nil {
		return PublishResult{}, err
	}

	return PublishResult{
		Status:          "published",
		Version:         sv.Bare,
		Tag:             tagName,
		PublishedCommit: opts.TargetCommit,
		PublishedTagOID: tagOID,
		BranchPushed:    branchPushed,
		TagPushed:       true,
		CIStatus:        ciStatus,
	}, nil
}

func createLocalAnnotatedTag(r gitprobe.GitRunner, repoDir, tagName, msg, targetCommit string) (string, error) {
	tRes, err := r.Run(repoDir, nil, "tag", "-a", tagName, "-m", msg, targetCommit)
	if err != nil {
		return "", err
	}
	if tRes.ExitCode != 0 {
		return "", errcode.New(ErrReleaseTagConflict, fmt.Sprintf("create annotated tag %s failed: %s", tagName, strings.TrimSpace(string(tRes.Stderr))))
	}
	tagOID, commitOID, ok := readLocalAnnotatedTag(r, repoDir, tagName)
	if !ok || commitOID != targetCommit {
		return "", errcode.New(errcode.ErrInternal, fmt.Sprintf("failed to read back newly created annotated tag %s", tagName))
	}
	return tagOID, nil
}
