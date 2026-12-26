package release

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/changelog"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

var (
	revertBodyRe = regexp.MustCompile(`This reverts commit ([0-9a-f]{40})`)
	revertSubjRe = regexp.MustCompile(`^Revert "(.+)"$`)
	prNumberRe   = regexp.MustCompile(`#([1-9][0-9]*)`)
	convCommitRe = regexp.MustCompile(`^([a-zA-Z]+)(?:\(([^)]+)\))?(!)?:\s*(.+)$`)
)

// ResolveLastTagOptions configures ResolveLastTag for trunk or support/<M.m> cutpoint validation.
type ResolveLastTagOptions struct {
	RepoDir    string
	TargetRef  string
	Cutpoint   string // commit ref or OID C (or M for support line)
	Version    string // target SemVer (with or without leading 'v')
	FromCommit string // optional explicit baseline commit/ref
	Runner     gitprobe.GitRunner
}

// LastTagResult holds the dual reconciliation baselines derived for a release cutpoint.
type LastTagResult struct {
	Version     string `json:"version"`
	CutpointOID string `json:"cutpoint_oid"`
	LastTag     string `json:"last_tag,omitempty"`
	LastTagOID  string `json:"last_tag_oid,omitempty"`
	DiffBaseOID string `json:"diff_base_oid"`
	EnumBaseOID string `json:"enum_base_oid,omitempty"`
	IsInitial   bool   `json:"is_initial,omitempty"`
}

type tagCandidate struct {
	tag     localTagInfo
	baseOID string
	inC     bool
}

// ResolveLastTag determines the dual release baselines using real Git topology and SemVer ordering.
// It rejects historical regressions, duplicate cutpoints, incomparable fork ambiguities (prompting
// --from-commit), and non-increasing versions.
func ResolveLastTag(opts ResolveLastTagOptions) (LastTagResult, error) {
	r := defaultGitRunner(opts.Runner)
	targetSV, ok := ParseStrictSemVer(opts.Version)
	if !ok {
		return LastTagResult{}, errcode.New(ErrReleaseInvalid, fmt.Sprintf("invalid release version %q (expected strict SemVer 2.0 without +build)", opts.Version))
	}
	cutRef := strings.TrimSpace(opts.Cutpoint)
	if cutRef == "" {
		cutRef = "HEAD"
	}
	cutOID, err := resolveCommitOID(r, opts.RepoDir, cutRef)
	if err != nil {
		return LastTagResult{}, err
	}

	// Support line version constraint applies even with explicit --from-commit.
	supMaj, supMin, _, isSupport := ParseSupportBranch(opts.TargetRef)
	if isSupport {
		if targetSV.Prerelease != "" || targetSV.Major != supMaj || targetSV.Minor != supMin {
			return LastTagResult{}, errcode.New(ErrReleaseInvalid, fmt.Sprintf("version %s does not belong to stable maintenance line %s", targetSV.Bare, opts.TargetRef))
		}
	}

	// Explicit --from-commit bypasses fork-ambiguity guessing and validates strict ancestry of C.
	if strings.TrimSpace(opts.FromCommit) != "" {
		fromOID, err := resolveCommitOID(r, opts.RepoDir, strings.TrimSpace(opts.FromCommit))
		if err != nil {
			return LastTagResult{}, errcode.Wrap(ErrReleaseInvalid, fmt.Sprintf("invalid --from-commit %q", opts.FromCommit), err)
		}
		if fromOID == cutOID {
			return LastTagResult{}, errcode.New(ErrReleaseInvalid, fmt.Sprintf("--from-commit %s must be a strict ancestor of cutpoint %s", fromOID, cutOID))
		}
		anc, err := IsAncestor(r, opts.RepoDir, fromOID, cutOID)
		if err != nil {
			return LastTagResult{}, err
		}
		if !anc {
			return LastTagResult{}, errcode.New(ErrReleaseInvalid, fmt.Sprintf("--from-commit %s is not an ancestor of cutpoint %s", fromOID, cutOID))
		}
		return LastTagResult{
			Version:     targetSV.Bare,
			CutpointOID: cutOID,
			DiffBaseOID: fromOID,
			EnumBaseOID: fromOID,
		}, nil
	}

	tags, err := listLocalStableTags(r, opts.RepoDir)
	if err != nil {
		return LastTagResult{}, err
	}

	if isSupport {
		var best *localTagInfo
		for i := range tags {
			t := tags[i]
			if t.SemVer.Major != supMaj || t.SemVer.Minor != supMin {
				continue
			}
			anc, err := IsAncestor(r, opts.RepoDir, t.CommitOID, cutOID)
			if err != nil {
				return LastTagResult{}, err
			}
			if !anc {
				return LastTagResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("published tag %s (%s) on %s is not an ancestor of %s (forked or missing tag)", t.Name, t.CommitOID, opts.TargetRef, cutOID))
			}
			if best == nil || CompareSemVer(t.SemVer, best.SemVer) > 0 {
				cp := t
				best = &cp
			}
		}
		if best == nil {
			return LastTagResult{
				Version:     targetSV.Bare,
				CutpointOID: cutOID,
				DiffBaseOID: EmptyTreeOID,
				IsInitial:   true,
			}, nil
		}
		if CompareSemVer(targetSV, best.SemVer) <= 0 {
			return LastTagResult{}, errcode.New(ErrReleaseInvalid, fmt.Sprintf("target version %s must be strictly greater than latest %s tag %s", targetSV.Bare, opts.TargetRef, best.Name))
		}
		return LastTagResult{
			Version:     targetSV.Bare,
			CutpointOID: cutOID,
			LastTag:     best.Name,
			LastTagOID:  best.CommitOID,
			DiffBaseOID: best.CommitOID,
			EnumBaseOID: best.CommitOID,
		}, nil
	}

	// Trunk release line: topological merge-base maximal element + SemVer disambiguation.
	var cands []tagCandidate
	for _, t := range tags {
		bases, err := resolveMergeBasesAll(r, opts.RepoDir, t.CommitOID, cutOID)
		if err != nil {
			return LastTagResult{}, err
		}
		if len(bases) == 0 {
			continue // disjoint history
		}
		// Reject historical regression, re-cutting old cutpoint C_0, or re-tagging R_T.
		cAncT, err := IsAncestor(r, opts.RepoDir, cutOID, t.CommitOID)
		if err != nil {
			return LastTagResult{}, err
		}
		if cAncT {
			return LastTagResult{}, errcode.New(ErrReleaseInvalid, fmt.Sprintf("cutpoint %s is an ancestor of existing release tag %s (%s); refusing historical regression or duplicate cutpoint", cutOID, t.Name, t.CommitOID))
		}
		if len(bases) > 1 {
			return LastTagResult{}, errcode.New(ErrReleaseInvalid, fmt.Sprintf("tag %s has multiple incomparable merge-bases with cutpoint %s; pass --from-commit to disambiguate", t.Name, cutOID))
		}
		inC, err := IsAncestor(r, opts.RepoDir, t.CommitOID, cutOID)
		if err != nil {
			return LastTagResult{}, err
		}
		cands = append(cands, tagCandidate{
			tag:     t,
			baseOID: bases[0],
			inC:     inC,
		})
	}

	if len(cands) == 0 {
		return LastTagResult{
			Version:     targetSV.Bare,
			CutpointOID: cutOID,
			DiffBaseOID: EmptyTreeOID,
			IsInitial:   true,
		}, nil
	}

	// Compute unique topological maximal merge-base B(T).
	uniqueBs := make(map[string]struct{}, len(cands))
	for _, c := range cands {
		uniqueBs[c.baseOID] = struct{}{}
	}
	bList := make([]string, 0, len(uniqueBs))
	for b := range uniqueBs {
		bList = append(bList, b)
	}
	sort.Strings(bList)

	bMax, okMax, err := findUniqueBound(r, opts.RepoDir, bList, true)
	if err != nil {
		return LastTagResult{}, err
	}
	if !okMax {
		return LastTagResult{}, errcode.New(ErrReleaseInvalid, "ambiguous release baseline: incomparable maximal merge-bases across existing tags; pass --from-commit to disambiguate")
	}

	var inCGroup, outCGroup []tagCandidate
	for _, c := range cands {
		if c.baseOID != bMax {
			continue
		}
		if c.inC {
			inCGroup = append(inCGroup, c)
		} else {
			outCGroup = append(outCGroup, c)
		}
	}

	var winCommit string
	var winCandidates []tagCandidate
	if len(inCGroup) > 0 {
		// Merge/FF history: restrict to tags reachable from C (excludes side support/* patch tags off R_0).
		winCommit, okMax, err = findUniqueBound(r, opts.RepoDir, uniqueCandidateCommits(inCGroup), true)
		if err != nil {
			return LastTagResult{}, err
		}
		if !okMax {
			return LastTagResult{}, errcode.New(ErrReleaseInvalid, "ambiguous release baseline: multiple incomparable reachable release commits; pass --from-commit to disambiguate")
		}
		winCandidates = inCGroup
	} else {
		// Squash history: select unique ancestor minimal root R_min (excludes support/* patches; refuses divergent forks).
		winCommit, okMax, err = findUniqueBound(r, opts.RepoDir, uniqueCandidateCommits(outCGroup), false)
		if err != nil {
			return LastTagResult{}, err
		}
		if !okMax {
			return LastTagResult{}, errcode.New(ErrReleaseInvalid, "ambiguous release baseline: divergent side-branch tags share merge-base without a unique root commit; pass --from-commit to disambiguate")
		}
		winCandidates = outCGroup
	}

	var winner *localTagInfo
	for _, c := range winCandidates {
		if c.tag.CommitOID != winCommit {
			continue
		}
		if winner == nil || CompareSemVer(c.tag.SemVer, winner.SemVer) > 0 {
			cp := c.tag
			winner = &cp
		}
	}
	if winner == nil {
		return LastTagResult{}, errcode.New(ErrReleaseInvalid, "failed to resolve winning release tag")
	}
	if CompareSemVer(targetSV, winner.SemVer) <= 0 {
		return LastTagResult{}, errcode.New(ErrReleaseInvalid, fmt.Sprintf("target version %s must be strictly greater than previous release tag %s", targetSV.Bare, winner.Name))
	}

	return LastTagResult{
		Version:     targetSV.Bare,
		CutpointOID: cutOID,
		LastTag:     winner.Name,
		LastTagOID:  winner.CommitOID,
		DiffBaseOID: winner.CommitOID,
		EnumBaseOID: bMax,
	}, nil
}

func uniqueCandidateCommits(cands []tagCandidate) []string {
	m := make(map[string]struct{}, len(cands))
	for _, c := range cands {
		m[c.tag.CommitOID] = struct{}{}
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// CheckNonEmptyCutpoint verifies cutpointOID contains either non-isolated net diffs against
// diffBaseOID, or pending unreleased fragments / ## Unreleased CHANGELOG items.
func CheckNonEmptyCutpoint(r gitprobe.GitRunner, repoDir, diffBaseOID, cutpointOID string) error {
	r = defaultGitRunner(r)
	diffRes, err := r.Run(repoDir, nil, "--no-optional-locks", "diff", "--name-only", "-z", diffBaseOID, cutpointOID)
	if err != nil {
		return err
	}
	if diffRes.ExitCode != 0 {
		return errcode.New(errcode.ErrInternal, fmt.Sprintf("git diff %s %s failed: %s", diffBaseOID, cutpointOID, strings.TrimSpace(string(diffRes.Stderr))))
	}
	for _, raw := range bytes.Split(diffRes.Stdout, []byte{0}) {
		p := string(raw)
		if p == "" {
			continue
		}
		if !scope.IsHardIsolated(p, false) {
			return nil
		}
	}

	// Check pending fragments under changes/unreleased/*.md at cutpointOID.
	lsRes, err := r.Run(repoDir, nil, "--no-optional-locks", "ls-tree", "-r", "--name-only", "-z", cutpointOID, "--", "changes/unreleased")
	if err == nil && lsRes.ExitCode == 0 {
		for _, raw := range bytes.Split(lsRes.Stdout, []byte{0}) {
			p := string(raw)
			if strings.HasSuffix(p, ".md") && p != "changes/unreleased/README.md" {
				return nil
			}
		}
	}

	// Check non-empty ## Unreleased items in cutpointOID:CHANGELOG.md.
	catRes, err := r.Run(repoDir, nil, "--no-optional-locks", "cat-file", "-p", cutpointOID+":CHANGELOG.md")
	if err == nil && catRes.ExitCode == 0 {
		doc, _ := changelog.Parse(catRes.Stdout)
		for _, sec := range doc.Sections {
			if sec.Unreleased && SectionHasItems(sec) {
				return nil
			}
		}
	}

	return errcode.New(ErrReleaseInvalid, fmt.Sprintf("empty release cutpoint %s: no net non-isolated changes, unreleased fragments, or Unreleased entries since %s", cutpointOID, diffBaseOID))
}

// ReconcileOptions configures dual-baseline release reconciliation (`mdf consolidate --release`).
type ReconcileOptions struct {
	RepoRoot      string
	CommonDir     string
	Branch        string
	TargetRef     string
	Slug          string
	Version       string // bare SemVer
	FromCommit    string
	Date          string // YYYY-MM-DD (optional; defaults to UTC today)
	DryRun        bool
	CheckOnly     bool
	Runner        gitprobe.GitRunner
	PRTitleLookup func(prNumber int) (string, bool)
}

// ReconcileResult reports the deterministic reconciliation outcome.
type ReconcileResult struct {
	Status            string   `json:"status"`
	Version           string   `json:"version"`
	Tag               string   `json:"tag"`
	LastTag           string   `json:"last_tag,omitempty"`
	DiffBaseOID       string   `json:"diff_base_oid"`
	EnumBaseOID       string   `json:"enum_base_oid,omitempty"`
	ChangelogPath     string   `json:"changelog_path"`
	MigratedFragments []string `json:"migrated_fragments,omitempty"`
	ExcludedReverts   []string `json:"excluded_reverts,omitempty"`
	ReleaseNotesHTML  string   `json:"release_notes_html,omitempty"`
	EntriesCount      int      `json:"entries_count"`
	Written           bool     `json:"written"`
	Noop              bool     `json:"noop"`
	DryRun            bool     `json:"dry_run,omitempty"`
}

type commitRecord struct {
	SHA     string
	Subject string
	Body    string
}

// Reconcile aggregates changes/unreleased/*.md, CHANGELOG ## Unreleased, and non-reverted net-diff
// commits in EnumBase..HEAD into CHANGELOG.md and changes/<ver>/, validating release-notes.json in
// memory before touching disk when present.
func Reconcile(opts ReconcileOptions) (ReconcileResult, error) {
	r := defaultGitRunner(opts.Runner)
	sv, ok := ParseStrictSemVer(opts.Version)
	if !ok {
		return ReconcileResult{}, errcode.New(ErrReleaseInvalid, fmt.Sprintf("invalid release version %q", opts.Version))
	}
	bareVer := sv.Bare

	// Enforce post-publish immutability (local tag + store).
	repoInfo := gitprobe.RepoInfo{Root: opts.RepoRoot, CommonDir: opts.CommonDir}
	meta, hasMeta, err := RecoverMeta(repoInfo, opts.Branch, opts.TargetRef, opts.Slug, r, false)
	if err != nil {
		return ReconcileResult{}, err
	}
	if hasMeta && meta.PublishedCommit != "" {
		return ReconcileResult{}, errcode.New(ErrReleaseImmutable, fmt.Sprintf("release v%s is already locked to published commit %s; refusing to mutate consolidate artifacts", bareVer, meta.PublishedCommit))
	}

	fromCommit := strings.TrimSpace(opts.FromCommit)
	if fromCommit == "" && hasMeta {
		fromCommit = meta.FromCommit
	}
	targetRef := opts.TargetRef
	if targetRef == "" && hasMeta {
		targetRef = meta.TargetRef
	}

	baseline, err := ResolveLastTag(ResolveLastTagOptions{
		RepoDir:    opts.RepoRoot,
		TargetRef:  targetRef,
		Cutpoint:   "HEAD",
		Version:    bareVer,
		FromCommit: fromCommit,
		Runner:     r,
	})
	if err != nil {
		return ReconcileResult{}, err
	}

	dateStr := strings.TrimSpace(opts.Date)
	if dateStr == "" {
		dateStr = time.Now().UTC().Format("2006-01-02")
	}

	// 1) Read existing CHANGELOG.md from disk (or initialize minimal document).
	clFullPath := filepath.Join(opts.RepoRoot, "CHANGELOG.md")
	doc, existingCLBytes, clExisted, err := loadDiskChangelog(clFullPath)
	if err != nil {
		return ReconcileResult{}, err
	}

	// Locate existing section for bareVer (if already consolidated/polished) and collect items in OTHER versions.
	existingSecIdx := -1
	otherVersionItems := make(map[string]bool)
	existingVerItems := make(map[string]bool)
	for i, sec := range doc.Sections {
		if sec.Unreleased {
			continue
		}
		if sec.NormVersion == bareVer {
			existingSecIdx = i
			collectNormalizedItems(sec, existingVerItems)
		} else {
			collectNormalizedItems(sec, otherVersionItems)
		}
	}

	// 2) Compute net non-isolated diff (git diff DiffBaseOID HEAD) — single truth for business changes.
	netPaths, err := netNonIsolatedDiffPaths(r, opts.RepoRoot, baseline.DiffBaseOID, baseline.CutpointOID)
	if err != nil {
		return ReconcileResult{}, err
	}

	// 3) Collect pending fragments from working tree changes/unreleased/*.md.
	type pendingFrag struct {
		slug    string
		srcPath string
		dstRel  string
		raw     []byte
		parsed  changelog.Fragment
	}
	var pendingFrags []pendingFrag
	unrelDir := filepath.Join(opts.RepoRoot, "changes", "unreleased")
	if entries, rdErr := os.ReadDir(unrelDir); rdErr == nil {
		for _, de := range entries {
			if de.IsDir() || !strings.HasSuffix(de.Name(), ".md") || strings.EqualFold(de.Name(), "README.md") {
				continue
			}
			slug := strings.TrimSuffix(de.Name(), ".md")
			srcFull := filepath.Join(unrelDir, de.Name())
			raw, rErr := os.ReadFile(srcFull)
			if rErr != nil {
				return ReconcileResult{}, errcode.Wrap(errcode.ErrInternal, "read unreleased fragment "+de.Name(), rErr)
			}
			frag, pErr := changelog.ParseFragment(slug, raw)
			if pErr != nil {
				return ReconcileResult{}, errcode.Wrap(ErrReleaseInvalid, "parse unreleased fragment "+de.Name(), pErr)
			}
			pendingFrags = append(pendingFrags, pendingFrag{
				slug:    slug,
				srcPath: srcFull,
				dstRel:  ArchiveDir(bareVer) + "/" + de.Name(),
				raw:     raw,
				parsed:  frag,
			})
		}
		sort.Slice(pendingFrags, func(i, j int) bool { return pendingFrags[i].slug < pendingFrags[j].slug })
	}

	// 4) Gather candidate additions by Keep-a-Changelog category.
	addByCat := make(map[string][]string)
	seenAdded := make(map[string]bool)
	for k := range existingVerItems {
		seenAdded[k] = true
	}
	addItem := func(cat, item string) {
		norm := normalizeChangelogKey(item)
		if norm == "" || seenAdded[norm] || otherVersionItems[norm] {
			return
		}
		seenAdded[norm] = true
		addByCat[cat] = append(addByCat[cat], strings.TrimSpace(item))
	}

	// 4a) From changes/unreleased/*.md fragments.
	for _, pf := range pendingFrags {
		cat := pf.parsed.Category
		if cat == "" {
			cat = "Changed"
		}
		for _, s := range pf.parsed.Summaries {
			item := strings.TrimSpace(s)
			if pf.parsed.Breaking && !strings.HasPrefix(strings.ToUpper(item), "BREAKING") {
				item = "**BREAKING**: " + item
			}
			if len(pf.parsed.Issues) > 0 {
				var missingRefs []string
				for _, iss := range pf.parsed.Issues {
					if !strings.Contains(item, iss) {
						missingRefs = append(missingRefs, iss)
					}
				}
				if len(missingRefs) > 0 {
					item += " (" + strings.Join(missingRefs, ", ") + ")"
				}
			}
			addItem(cat, item)
		}
	}

	// 4b) From CHANGELOG.md ## Unreleased section.
	for i := range doc.Sections {
		if !doc.Sections[i].Unreleased {
			continue
		}
		for _, it := range doc.Sections[i].DirectItems {
			addItem("Changed", it)
		}
		for _, sub := range doc.Sections[i].Subsections {
			cat := sub.Name
			if normCat, cErr := changelog.NormalizeCategory(cat); cErr == nil {
				cat = normCat
			} else {
				cat = "Changed"
			}
			for _, it := range sub.Items {
				addItem(cat, it)
			}
		}
		doc.Sections[i].DirectItems = nil
		doc.Sections[i].Subsections = nil
	}

	// 4c) Enumerate commits in EnumBase..HEAD, advancing past the latest pure hard-isolated CHANGELOG commit
	// that already contains this version section (so manual polish is preserved while mixed code+CHANGELOG
	// stabilization commits are never skipped).
	enumFrom := baseline.EnumBaseOID
	if existingSecIdx >= 0 {
		if lastCLCommit := lastPureChangelogCommit(r, opts.RepoRoot, baseline.EnumBaseOID, baseline.CutpointOID, bareVer); lastCLCommit != "" {
			enumFrom = lastCLCommit
		}
	}
	commits, err := listCommitsInWindow(r, opts.RepoRoot, enumFrom, baseline.CutpointOID)
	if err != nil {
		return ReconcileResult{}, err
	}

	// Identify complete vs partial reverts across EnumBase..HEAD.
	fullWindowCommits := commits
	if enumFrom != baseline.EnumBaseOID {
		if allC, lErr := listCommitsInWindow(r, opts.RepoRoot, baseline.EnumBaseOID, baseline.CutpointOID); lErr == nil {
			fullWindowCommits = allC
		}
	}
	excludedSHAs, excludedReverts, err := detectCompleteReverts(r, opts.RepoRoot, fullWindowCommits, netPaths)
	if err != nil {
		return ReconcileResult{}, err
	}

	for _, c := range commits {
		if excludedSHAs[c.SHA] {
			continue
		}
		// Only include commits that touch at least one non-isolated path with net diff in diff(last_tag, HEAD).
		cPaths, err := commitChangedPaths(r, opts.RepoRoot, c.SHA)
		if err != nil {
			return ReconcileResult{}, err
		}
		hasNetBiz := false
		for _, p := range cPaths {
			if !scope.IsHardIsolated(p, false) && netPaths[p] {
				hasNetBiz = true
				break
			}
		}
		if !hasNetBiz {
			continue
		}
		cat, summary := formatCommitEntry(c, opts.PRTitleLookup)
		if summary == "" {
			continue
		}
		addItem(cat, summary)
	}

	// 5) Build or update section ## [v<ver>] - <date>.
	var targetSec changelog.Section
	if existingSecIdx >= 0 {
		targetSec = doc.Sections[existingSecIdx]
	} else {
		targetSec = changelog.Section{
			Heading:     fmt.Sprintf("[%s] - %s", TagName(bareVer), dateStr),
			RawVersion:  TagName(bareVer),
			NormVersion: bareVer,
			Date:        dateStr,
		}
	}
	mergeAdditionsIntoSection(&targetSec, addByCat)

	if !SectionHasItems(targetSec) {
		return ReconcileResult{}, errcode.New(ErrReleaseInvalid, fmt.Sprintf("reconciliation produced zero entries for release v%s", bareVer))
	}

	if existingSecIdx >= 0 {
		doc.Sections[existingSecIdx] = targetSec
	} else {
		// Insert right after ## Unreleased (if present), otherwise at index 0.
		insertAt := 0
		if len(doc.Sections) > 0 && doc.Sections[0].Unreleased {
			insertAt = 1
		}
		updated := make([]changelog.Section, 0, len(doc.Sections)+1)
		updated = append(updated, doc.Sections[:insertAt]...)
		updated = append(updated, targetSec)
		updated = append(updated, doc.Sections[insertAt:]...)
		doc.Sections = updated
	}

	newCLBytes := changelog.Format(doc)
	if _, diags := changelog.Parse(newCLBytes); len(diags) > 0 {
		return ReconcileResult{}, errcode.New(ErrReleaseInvalid, fmt.Sprintf("generated CHANGELOG.md invalid at line %d: %s", diags[0].Line, diags[0].Message))
	}

	// 6) In-memory release-notes.json validation & HTML rendering BEFORE any disk write!
	notesJSONRel := ReleaseNotesJSONPath(bareVer)
	notesJSONFull := filepath.Join(opts.RepoRoot, filepath.FromSlash(notesJSONRel))
	notesHTMLRel := ReleaseNotesHTMLPath(bareVer)
	notesHTMLFull := filepath.Join(opts.RepoRoot, filepath.FromSlash(notesHTMLRel))
	var (
		hasNotesJSON   bool
		newHTMLBytes   []byte
		htmlNeedsWrite bool
	)
	if rawNotes, rErr := os.ReadFile(notesJSONFull); rErr == nil {
		hasNotesJSON = true
		entries, eErr := ParseChangelogEntries(targetSec)
		if eErr != nil {
			return ReconcileResult{}, eErr
		}
		prev := baseline.LastTag
		if prev == "" {
			prev = "无"
		}
		rendered, renErr := RenderReleaseNotes(rawNotes, entries, RenderNotesOptions{
			Version:  TagName(bareVer),
			Date:     targetSec.Date,
			Previous: prev,
		})
		if renErr != nil {
			return ReconcileResult{}, renErr
		}
		newHTMLBytes = []byte(rendered)
		existingHTML, hErr := os.ReadFile(notesHTMLFull)
		htmlNeedsWrite = hErr != nil || !bytes.Equal(existingHTML, newHTMLBytes)
	} else if !errors.Is(rErr, os.ErrNotExist) {
		return ReconcileResult{}, errcode.Wrap(errcode.ErrInternal, "read "+notesJSONRel, rErr)
	}

	clNeedsWrite := !clExisted || !bytes.Equal(existingCLBytes, newCLBytes)
	needsMigrate := len(pendingFrags) > 0
	anyWrite := clNeedsWrite || needsMigrate || htmlNeedsWrite

	entriesCount := countSectionItems(targetSec)
	migratedList := make([]string, 0, len(pendingFrags))
	for _, pf := range pendingFrags {
		migratedList = append(migratedList, pf.dstRel)
	}

	res := ReconcileResult{
		Version:           bareVer,
		Tag:               TagName(bareVer),
		LastTag:           baseline.LastTag,
		DiffBaseOID:       baseline.DiffBaseOID,
		EnumBaseOID:       baseline.EnumBaseOID,
		ChangelogPath:     "CHANGELOG.md",
		MigratedFragments: migratedList,
		ExcludedReverts:   excludedReverts,
		EntriesCount:      entriesCount,
		DryRun:            opts.DryRun,
	}
	if hasNotesJSON {
		res.ReleaseNotesHTML = notesHTMLRel
	}

	res.Status, res.Written, res.Noop = resolveWriteOutcome(opts.CheckOnly, opts.DryRun, anyWrite, "written")
	if opts.CheckOnly || opts.DryRun {
		return res, nil
	}

	// 7) Commit validated writes atomically.
	if clNeedsWrite {
		if err := WriteFileAtomic(clFullPath, newCLBytes, 0o644); err != nil {
			return ReconcileResult{}, err
		}
	}
	for _, pf := range pendingFrags {
		dstFull := filepath.Join(opts.RepoRoot, filepath.FromSlash(pf.dstRel))
		if err := WriteFileAtomic(dstFull, pf.raw, 0o644); err != nil {
			return ReconcileResult{}, err
		}
		if err := os.Remove(pf.srcPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return ReconcileResult{}, errcode.Wrap(errcode.ErrInternal, "remove migrated fragment "+pf.srcPath, err)
		}
	}
	if hasNotesJSON && htmlNeedsWrite {
		if err := WriteFileAtomic(notesHTMLFull, newHTMLBytes, 0o644); err != nil {
			return ReconcileResult{}, err
		}
	}
	return res, nil
}

// SyncTagOptions configures `mdf consolidate --sync-tag <tag>` pure record synchronization into trunk.
type SyncTagOptions struct {
	RepoRoot  string
	Tag       string
	DryRun    bool
	CheckOnly bool
	Runner    gitprobe.GitRunner
}

// SyncTagResult reports the pure changelog/archive files synced from a published support tag.
type SyncTagResult struct {
	Status      string   `json:"status"`
	Tag         string   `json:"tag"`
	Version     string   `json:"version"`
	SyncedFiles []string `json:"synced_files,omitempty"`
	Written     bool     `json:"written"`
	Noop        bool     `json:"noop"`
	DryRun      bool     `json:"dry_run,omitempty"`
}

// SyncChangelogFromTag extracts ONLY the version section of CHANGELOG.md and changes/<ver>/** from
// refs/tags/<tag> via `git cat-file`, never carrying support/* commits, source code, or configs.
func SyncChangelogFromTag(opts SyncTagOptions) (SyncTagResult, error) {
	r := defaultGitRunner(opts.Runner)
	sv, ok := ParseStrictSemVer(opts.Tag)
	if !ok {
		return SyncTagResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --sync-tag %q (expected strict SemVer tag)", opts.Tag))
	}
	tagName := sv.Canonical
	bareVer := sv.Bare

	if _, err := resolveCommitOID(r, opts.RepoRoot, "refs/tags/"+tagName); err != nil {
		return SyncTagResult{}, errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("tag %q not found locally", tagName))
	}

	// Read CHANGELOG.md from tag.
	catCL, err := r.Run(opts.RepoRoot, nil, "--no-optional-locks", "cat-file", "-p", "refs/tags/"+tagName+":CHANGELOG.md")
	if err != nil {
		return SyncTagResult{}, err
	}
	if catCL.ExitCode != 0 {
		return SyncTagResult{}, errcode.New(ErrReleaseInvalid, fmt.Sprintf("tag %s does not contain CHANGELOG.md", tagName))
	}
	_, tagSec, _, err := ParseChangelogSection(catCL.Stdout, bareVer, ErrReleaseInvalid)
	if err != nil {
		return SyncTagResult{}, err
	}
	if tagSec == nil {
		return SyncTagResult{}, errcode.New(ErrReleaseInvalid, fmt.Sprintf("tag %s CHANGELOG.md has no section for version %s", tagName, bareVer))
	}

	// Parse current working tree CHANGELOG.md and detect section conflict BEFORE any write.
	clFullPath := filepath.Join(opts.RepoRoot, "CHANGELOG.md")
	curDoc, existingCL, clExisted, err := loadDiskChangelog(clFullPath)
	if err != nil {
		return SyncTagResult{}, err
	}

	clNeedsWrite := false
	if curSec, _ := FindChangelogSection(curDoc, bareVer); curSec != nil {
		if !sectionsEqual(*curSec, *tagSec) {
			return SyncTagResult{}, errcode.New(ErrReleaseInvalid, fmt.Sprintf("CHANGELOG.md already contains a conflicting section for version %s", bareVer))
		}
	} else {
		insertAt := 0
		if len(curDoc.Sections) > 0 && curDoc.Sections[0].Unreleased {
			insertAt = 1
		}
		// Keep SemVer sections ordered descending where comparable.
		for insertAt < len(curDoc.Sections) {
			s := curDoc.Sections[insertAt]
			if existingSV, ok := ParseStrictSemVer(s.NormVersion); ok && CompareSemVer(existingSV, sv) > 0 {
				insertAt++
				continue
			}
			break
		}
		updated := make([]changelog.Section, 0, len(curDoc.Sections)+1)
		updated = append(updated, curDoc.Sections[:insertAt]...)
		updated = append(updated, *tagSec)
		updated = append(updated, curDoc.Sections[insertAt:]...)
		curDoc.Sections = updated
		clNeedsWrite = true
	}
	newCLBytes := changelog.Format(curDoc)
	if clExisted && bytes.Equal(existingCL, newCLBytes) {
		clNeedsWrite = false
	}

	// Collect changes/<ver>/** blobs from tag strictly by prefix (zero source/config leakage).
	archivePrefix := ArchiveDir(bareVer) + "/"
	type syncBlob struct {
		relPath    string
		data       []byte
		needsWrite bool
	}
	var blobs []syncBlob
	lsRes, err := r.Run(opts.RepoRoot, nil, "--no-optional-locks", "ls-tree", "-r", "--name-only", "-z", "refs/tags/"+tagName, "--", ArchiveDir(bareVer))
	if err != nil {
		return SyncTagResult{}, err
	}
	if lsRes.ExitCode == 0 {
		for _, raw := range bytes.Split(lsRes.Stdout, []byte{0}) {
			rel := string(raw)
			if rel == "" {
				continue
			}
			if !strings.HasPrefix(rel, archivePrefix) {
				return SyncTagResult{}, errcode.New(ErrReleaseInvalid, fmt.Sprintf("refusing non-archive path %q during --sync-tag", rel))
			}
			catRes, cErr := r.Run(opts.RepoRoot, nil, "--no-optional-locks", "cat-file", "-p", "refs/tags/"+tagName+":"+rel)
			if cErr != nil || catRes.ExitCode != 0 {
				return SyncTagResult{}, errcode.New(errcode.ErrInternal, fmt.Sprintf("read %s from tag %s failed", rel, tagName))
			}
			dstFull := filepath.Join(opts.RepoRoot, filepath.FromSlash(rel))
			needs := true
			if curBytes, rdErr := os.ReadFile(dstFull); rdErr == nil {
				if bytes.Equal(curBytes, catRes.Stdout) {
					needs = false
				} else {
					return SyncTagResult{}, errcode.New(ErrReleaseInvalid, fmt.Sprintf("archive file %s already exists with conflicting content", rel))
				}
			} else if !errors.Is(rdErr, os.ErrNotExist) {
				return SyncTagResult{}, errcode.Wrap(errcode.ErrInternal, "read "+rel, rdErr)
			}
			blobs = append(blobs, syncBlob{relPath: rel, data: catRes.Stdout, needsWrite: needs})
		}
	}

	var syncedFiles []string
	anyWrite := clNeedsWrite
	if clNeedsWrite {
		syncedFiles = append(syncedFiles, "CHANGELOG.md")
	}
	for _, b := range blobs {
		if b.needsWrite {
			anyWrite = true
			syncedFiles = append(syncedFiles, b.relPath)
		}
	}
	sort.Strings(syncedFiles)

	res := SyncTagResult{
		Tag:         tagName,
		Version:     bareVer,
		SyncedFiles: syncedFiles,
		DryRun:      opts.DryRun,
	}
	res.Status, res.Written, res.Noop = resolveWriteOutcome(opts.CheckOnly, opts.DryRun, anyWrite, "synced")
	if opts.CheckOnly || opts.DryRun {
		return res, nil
	}

	if clNeedsWrite {
		if err := WriteFileAtomic(clFullPath, newCLBytes, 0o644); err != nil {
			return SyncTagResult{}, err
		}
	}
	for _, b := range blobs {
		if !b.needsWrite {
			continue
		}
		if err := WriteFileAtomic(filepath.Join(opts.RepoRoot, filepath.FromSlash(b.relPath)), b.data, 0o644); err != nil {
			return SyncTagResult{}, err
		}
	}
	return res, nil
}

// --- Reconciliation helpers ---

func loadDiskChangelog(clFullPath string) (changelog.Document, []byte, bool, error) {
	raw, err := os.ReadFile(clFullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return changelog.Document{Title: "Changelog"}, nil, false, nil
		}
		return changelog.Document{}, nil, false, errcode.Wrap(errcode.ErrInternal, "read CHANGELOG.md", err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return changelog.Document{Title: "Changelog"}, raw, true, nil
	}
	doc, diags := changelog.Parse(raw)
	if len(diags) > 0 {
		return changelog.Document{}, nil, false, errcode.New(ErrReleaseInvalid, fmt.Sprintf("CHANGELOG.md:%d: %s", diags[0].Line, diags[0].Message))
	}
	return doc, raw, true, nil
}

func resolveWriteOutcome(checkOnly, dryRun, anyWrite bool, writtenStatus string) (status string, written, noop bool) {
	if checkOnly {
		if anyWrite {
			return "out_of_date", false, true
		}
		return "valid", false, true
	}
	if dryRun {
		return "dry_run", false, !anyWrite
	}
	if anyWrite {
		return writtenStatus, true, false
	}
	return "up_to_date", false, true
}

func netNonIsolatedDiffPaths(r gitprobe.GitRunner, repoDir, diffBaseOID, headOID string) (map[string]bool, error) {
	res, err := r.Run(repoDir, nil, "--no-optional-locks", "diff", "--name-only", "-z", diffBaseOID, headOID)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("git diff %s %s failed: %s", diffBaseOID, headOID, strings.TrimSpace(string(res.Stderr))))
	}
	out := make(map[string]bool)
	for _, raw := range bytes.Split(res.Stdout, []byte{0}) {
		p := string(raw)
		if p != "" && !scope.IsHardIsolated(p, false) {
			out[p] = true
		}
	}
	return out, nil
}

func lastPureChangelogCommit(r gitprobe.GitRunner, repoDir, enumBaseOID, headOID, bareVer string) string {
	revRange := headOID
	if enumBaseOID != "" {
		revRange = enumBaseOID + ".." + headOID
	}
	res, err := r.Run(repoDir, nil, "--no-optional-locks", "log", "--format=%H", revRange, "--", "CHANGELOG.md")
	if err != nil || res.ExitCode != 0 {
		return ""
	}
	for _, line := range strings.Fields(string(res.Stdout)) {
		if !forge.IsValidSHA40(line) {
			continue
		}
		paths, err := commitChangedPaths(r, repoDir, line)
		if err != nil || len(paths) == 0 {
			continue
		}
		pureIsolated := true
		for _, p := range paths {
			if !scope.IsHardIsolated(p, false) {
				pureIsolated = false
				break
			}
		}
		if !pureIsolated {
			continue
		}
		catRes, cErr := r.Run(repoDir, nil, "--no-optional-locks", "cat-file", "-p", line+":CHANGELOG.md")
		if cErr != nil || catRes.ExitCode != 0 {
			continue
		}
		if _, sec, _, pErr := ParseChangelogSection(catRes.Stdout, bareVer, ErrReleaseInvalid); pErr == nil && sec != nil {
			return line
		}
	}
	return ""
}

func listCommitsInWindow(r gitprobe.GitRunner, repoDir, enumBaseOID, headOID string) ([]commitRecord, error) {
	revRange := headOID
	if enumBaseOID != "" {
		revRange = enumBaseOID + ".." + headOID
	}
	res, err := r.Run(repoDir, nil, "--no-optional-locks", "log", "--reverse", "--format=%H%x1f%s%x1f%b%x1e", revRange)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("git log %s failed: %s", revRange, strings.TrimSpace(string(res.Stderr))))
	}
	var out []commitRecord
	for _, rec := range bytes.Split(res.Stdout, []byte{0x1e}) {
		trimmed := bytes.TrimSpace(rec)
		if len(trimmed) == 0 {
			continue
		}
		fields := bytes.Split(trimmed, []byte{0x1f})
		if len(fields) < 3 {
			continue
		}
		sha := strings.TrimSpace(string(fields[0]))
		if !forge.IsValidSHA40(sha) {
			continue
		}
		out = append(out, commitRecord{
			SHA:     sha,
			Subject: strings.TrimSpace(string(fields[1])),
			Body:    strings.TrimSpace(string(fields[2])),
		})
	}
	return out, nil
}

func commitChangedPaths(r gitprobe.GitRunner, repoDir, sha string) ([]string, error) {
	res, err := r.Run(repoDir, nil, "--no-optional-locks", "diff-tree", "--no-commit-id", "--name-only", "-r", "-m", "--first-parent", "--root", "-z", sha)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("git diff-tree %s failed: %s", sha, strings.TrimSpace(string(res.Stderr))))
	}
	var paths []string
	for _, raw := range bytes.Split(res.Stdout, []byte{0}) {
		if p := string(raw); p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// detectCompleteReverts identifies Revert commit pairs whose reverted non-isolated paths have zero
// net difference in netPaths (complete revert -> exclude both original and revert). Partial reverts
// with remaining net business changes keep the original commit.
func detectCompleteReverts(r gitprobe.GitRunner, repoDir string, commits []commitRecord, netPaths map[string]bool) (map[string]bool, []string, error) {
	bySHA := make(map[string]commitRecord, len(commits))
	bySubject := make(map[string]string, len(commits))
	for _, c := range commits {
		bySHA[c.SHA] = c
		bySubject[c.Subject] = c.SHA
	}

	excluded := make(map[string]bool)
	var excludedList []string
	for _, c := range commits {
		var origSHA string
		if m := revertBodyRe.FindStringSubmatch(c.Body); len(m) == 2 {
			origSHA = m[1]
		} else if m := revertSubjRe.FindStringSubmatch(c.Subject); len(m) == 2 {
			if found, ok := bySubject[m[1]]; ok {
				origSHA = found
			}
		}
		if origSHA == "" {
			continue
		}
		if _, inWindow := bySHA[origSHA]; !inWindow {
			continue
		}
		origPaths, err := commitChangedPaths(r, repoDir, origSHA)
		if err != nil {
			return nil, nil, err
		}
		var bizPaths []string
		remainingNet := false
		for _, p := range origPaths {
			if !scope.IsHardIsolated(p, false) {
				bizPaths = append(bizPaths, p)
				if netPaths[p] {
					remainingNet = true
				}
			}
		}
		complete := !remainingNet
		if !complete && len(bizPaths) > 0 {
			reverted, pErr := isCompleteRevertByPatch(r, repoDir, origSHA, c.SHA, bizPaths)
			if pErr != nil {
				return nil, nil, pErr
			}
			complete = reverted
		}
		if complete {
			excluded[origSHA] = true
			excluded[c.SHA] = true
			excludedList = append(excludedList, origSHA[:8])
		} else {
			// Partial revert: exclude the revert commit label itself, keep original effective change.
			excluded[c.SHA] = true
		}
	}
	sort.Strings(excludedList)
	return excluded, excludedList, nil
}

func firstParentOrEmptyTree(r gitprobe.GitRunner, repoDir, sha string) string {
	res, err := r.Run(repoDir, nil, "--no-optional-locks", "rev-parse", "--verify", "--quiet", sha+"^1")
	if err == nil && res.ExitCode == 0 {
		if oid := strings.TrimSpace(string(res.Stdout)); forge.IsValidSHA40(oid) {
			return oid
		}
	}
	return EmptyTreeOID
}

func isCompleteRevertByPatch(r gitprobe.GitRunner, repoDir, origSHA, revSHA string, paths []string) (bool, error) {
	origParent := firstParentOrEmptyTree(r, repoDir, origSHA)
	revParent := firstParentOrEmptyTree(r, repoDir, revSHA)
	runDiff := func(from, to string) ([]byte, error) {
		args := make([]string, 0, 8+len(paths))
		args = append(args, "--no-optional-locks", "diff", "--no-ext-diff", "-U0", "--binary", from, to, "--")
		args = append(args, paths...)
		res, err := r.Run(repoDir, nil, args...)
		if err != nil {
			return nil, err
		}
		if res.ExitCode != 0 {
			return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("git diff %s %s failed: %s", from, to, strings.TrimSpace(string(res.Stderr))))
		}
		return res.Stdout, nil
	}
	origPatch, err := runDiff(origParent, origSHA)
	if err != nil {
		return false, err
	}
	if len(bytes.TrimSpace(origPatch)) == 0 {
		return true, nil
	}
	revInvPatch, err := runDiff(revSHA, revParent)
	if err != nil {
		return false, err
	}
	if bytes.Equal(origPatch, revInvPatch) {
		return true, nil
	}
	return bytes.Equal(canonicalizeUnifiedPatch(origPatch), canonicalizeUnifiedPatch(revInvPatch)), nil
}

// canonicalizeUnifiedPatch strips blob-hash index lines and hunk line numbers while keeping file
// headers, mode/rename metadata, and every +/- or binary payload line intact.
func canonicalizeUnifiedPatch(raw []byte) []byte {
	var out bytes.Buffer
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		if bytes.HasPrefix(line, []byte("index ")) || bytes.HasPrefix(line, []byte("@@ ")) {
			continue
		}
		out.Write(line)
		out.WriteByte('\n')
	}
	return out.Bytes()
}

func formatCommitEntry(c commitRecord, prLookup func(int) (string, bool)) (cat string, summary string) {
	subj := strings.TrimSpace(c.Subject)
	if subj == "" {
		return "", ""
	}
	// Skip pure release/delivery merge commits unless PR lookup resolves a human PR title.
	if strings.HasPrefix(subj, "Merge branch ") || strings.HasPrefix(subj, "Merge pull request ") {
		resolved := false
		if prLookup != nil {
			if m := prNumberRe.FindStringSubmatch(subj); len(m) == 2 {
				if num, err := strconv.Atoi(m[1]); err == nil {
					if title, ok := prLookup(num); ok && strings.TrimSpace(title) != "" {
						subj = strings.TrimSpace(title)
						resolved = true
					}
				}
			}
		}
		if !resolved {
			return "", ""
		}
	}

	cat = "Changed"
	text := subj
	if m := convCommitRe.FindStringSubmatch(subj); len(m) == 5 {
		typ := strings.ToLower(m[1])
		scopeName := strings.TrimSpace(m[2])
		breaking := m[3] == "!"
		desc := strings.TrimSpace(m[4])
		switch typ {
		case "feat":
			cat = "Added"
		case "fix":
			cat = "Fixed"
		case "security", "sec":
			cat = "Security"
		case "deprecate":
			cat = "Deprecated"
		case "remove":
			cat = "Removed"
		default:
			cat = "Changed"
		}
		if scopeName != "" {
			text = fmt.Sprintf("%s: %s", scopeName, desc)
		} else {
			text = desc
		}
		if breaking {
			text = "**BREAKING**: " + text
		}
	}
	return cat, text
}

func normalizeChangelogKey(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(s)), " "))
}

func collectNormalizedItems(sec changelog.Section, dst map[string]bool) {
	for _, it := range sec.DirectItems {
		if k := normalizeChangelogKey(it); k != "" {
			dst[k] = true
		}
	}
	for _, sub := range sec.Subsections {
		for _, it := range sub.Items {
			if k := normalizeChangelogKey(it); k != "" {
				dst[k] = true
			}
		}
	}
}

func mergeAdditionsIntoSection(sec *changelog.Section, addByCat map[string][]string) {
	if len(addByCat) == 0 {
		return
	}
	subIdx := make(map[string]int, len(sec.Subsections))
	for i, s := range sec.Subsections {
		subIdx[strings.ToLower(s.Name)] = i
	}
	for _, cat := range changelog.AllowedCategories {
		items := addByCat[cat]
		if len(items) == 0 {
			continue
		}
		if idx, ok := subIdx[strings.ToLower(cat)]; ok {
			sec.Subsections[idx].Items = append(sec.Subsections[idx].Items, items...)
		} else {
			subIdx[strings.ToLower(cat)] = len(sec.Subsections)
			sec.Subsections = append(sec.Subsections, changelog.Subsection{Name: cat, Items: items})
		}
	}
}

func countSectionItems(sec changelog.Section) int {
	n := len(sec.DirectItems)
	for _, sub := range sec.Subsections {
		n += len(sub.Items)
	}
	return n
}

func sectionsEqual(a, b changelog.Section) bool {
	fa := changelog.Format(changelog.Document{Title: "Changelog", Sections: []changelog.Section{a}})
	fb := changelog.Format(changelog.Document{Title: "Changelog", Sections: []changelog.Section{b}})
	return bytes.Equal(fa, fb)
}

// WriteFileAtomic writes data to fullPath via same-directory temp file + fsync + chmod + rename.
func WriteFileAtomic(fullPath string, data []byte, perm os.FileMode) error {
	parent := filepath.Dir(fullPath)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "create parent dir for "+fullPath, err)
	}
	tmp, err := os.CreateTemp(parent, ".mdf-rel-*")
	if err != nil {
		return errcode.Wrap(errcode.ErrInternal, "create temp file for "+fullPath, err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return errcode.Wrap(errcode.ErrInternal, "write temp file for "+fullPath, err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return errcode.Wrap(errcode.ErrInternal, "sync temp file for "+fullPath, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return errcode.Wrap(errcode.ErrInternal, "close temp file for "+fullPath, err)
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		_ = os.Remove(tmpName)
		return errcode.Wrap(errcode.ErrInternal, "chmod temp file for "+fullPath, err)
	}
	if err := os.Rename(tmpName, fullPath); err != nil {
		_ = os.Remove(tmpName)
		return errcode.Wrap(errcode.ErrInternal, "rename temp file to "+fullPath, err)
	}
	return nil
}
