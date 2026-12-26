package importv3

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/no7mks/mdf/internal/changelog"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/workitem"
)

// SourceRef identifies a v3 repository artifact classified during migration analysis.
type SourceRef struct {
	Kind   string `json:"kind"` // "prp" | "bug" | "jot" | "change"
	ID     string `json:"id"`
	Path   string `json:"path"`
	Status string `json:"status,omitempty"`
	Title  string `json:"title,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// RemovedBugTest records a temporarily excluded v3 mdf-test-links entry (state=="removed").
type RemovedBugTest struct {
	BugID  string   `json:"bug_id"`
	Module string   `json:"module"`
	File   string   `json:"file,omitempty"`
	TestID string   `json:"test_id"`
	Suites []string `json:"suites,omitempty"`
}

// PrecisionWidenedItem reports a fact doc whose v3 evidence lost region/keys granularity
// or had all evidence paths missing (skipped tracks injection to avoid RuleTracksEmpty).
type PrecisionWidenedItem struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type activeSourceItem struct {
	SourceKind string // "prp" | "bug" | "jot"
	SourceID   string
	SourcePath string
	Title      string
	PrefixKind workitem.PrefixKind
	RFCVersion int
	ForgeKind  forge.WorkItemKind
	WantStatus forge.WorkItemStatus
	DependsOn  []string
	RawBody    string
	InFlight   bool
	RegSpecs   []string
	Removed    []RemovedBugTest
}

type v3Analysis struct {
	Repo             gitprobe.RepoInfo
	Probe            gitprobe.ProbeResult
	WorkflowModel    string
	TargetCfg        config.RepoConfig
	V3CfgBytes       []byte
	PreservedTags    []string
	SupportBranches  []string
	ActiveItems      []activeSourceItem
	TrunkLandedIDs   map[string]bool
	InFlightIDs      map[string]bool
	DevelopInFlight  []SourceRef
	TrunkLanded      []SourceRef
	ArchivedRetained []SourceRef
	PlanningOnly     []SourceRef
	RemovedBugTests  []RemovedBugTest
	PrecisionWidened []PrecisionWidenedItem
	UnmappedItems    []string
	Warnings         []string

	// Candidate local file changes (excluding pin/thin-entry managed by Step 4).
	UpdatedDocs      map[string][]byte // fact docs + AGENTS.md
	Fragments        map[string][]byte // changes/unreleased/<slug>*.md
	RemoveMdfEntryPy bool
}

type branchRefOIDs struct {
	primary string
	all     []string
}

func analyzeV3Repo(repo gitprobe.RepoInfo, opts Options, gitRunner gitprobe.GitRunner) (*v3Analysis, error) {
	if gitRunner == nil {
		gitRunner = gitprobe.ExecGitRunner{}
	}

	// 1. Validate .mdf/manifest.yaml is a regular repo file (reject missing/symlink/dir).
	manifestRaw, err := readRegularRepoFile(repo.Root, ".mdf/manifest.yaml", true)
	if err != nil {
		return nil, err
	}
	manifestNode, err := parseV3YAML(manifestRaw)
	if err != nil {
		return nil, err
	}
	if manifestNode.kind != yMap {
		return nil, errcode.New(errcode.ErrConfigInvalid, ".mdf/manifest.yaml root must be a YAML mapping")
	}
	schemaVer := strings.TrimSpace(manifestNode.get("schema_version").str())
	if schemaVer != "3" {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf(".mdf/manifest.yaml schema_version must be 3, got %q", schemaVer))
	}

	// 2. Validate .agents/skills/mdf/mdf_entry.py if present (reject symlink/dir).
	removeEntryPy := false
	entryPyPath := filepath.Join(repo.Root, ".agents", "skills", "mdf", "mdf_entry.py")
	if fi, stErr := os.Lstat(entryPyPath); stErr == nil {
		if !fi.Mode().IsRegular() {
			return nil, errcode.New(errcode.ErrConfigInvalid, ".agents/skills/mdf/mdf_entry.py must be a regular file (refusing symlink or directory)")
		}
		removeEntryPy = true
	} else if !errors.Is(stErr, os.ErrNotExist) {
		return nil, errcode.Wrap(errcode.ErrInternal, "stat .agents/skills/mdf/mdf_entry.py", stErr)
	}

	// 3. Determine workflow model, trunk, and merge_mode.
	wfModel := strings.TrimSpace(manifestNode.get("workflow", "model").str())
	if wfModel == "" {
		wfModel = "gitflow"
	}
	trunk := strings.TrimSpace(opts.Trunk)
	if trunk == "" {
		trunk = strings.TrimSpace(manifestNode.get("workflow", "trunk").str())
	}
	if trunk == "" {
		trunk = "master"
	}
	if err := config.ValidateTargetRef(trunk); err != nil {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("invalid trunk branch %q", trunk))
	}

	mergeMode := strings.TrimSpace(opts.MergeMode)
	if mergeMode == "" {
		mergeMode = strings.TrimSpace(manifestNode.get("closeout", "mode").str())
	}
	if mergeMode == "" {
		mergeMode = "local"
	}
	if mergeMode != "pr" && mergeMode != "local" {
		if strings.TrimSpace(opts.MergeMode) != "" {
			return nil, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("merge-mode must be 'pr' or 'local', got %q", mergeMode))
		}
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("manifest closeout.mode must be 'pr' or 'local', got %q", mergeMode))
	}

	// 4. Probe working tree & inspect all refs (heads, origin/*, tags) with --no-optional-locks.
	probe, err := gitprobe.Probe(repo, gitprobe.Options{
		TargetRef: trunk,
		Runner:    gitRunner,
	})
	if err != nil {
		return nil, err
	}

	a := &v3Analysis{
		Repo:             repo,
		Probe:            probe,
		WorkflowModel:    wfModel,
		TrunkLandedIDs:   make(map[string]bool),
		InFlightIDs:      make(map[string]bool),
		UpdatedDocs:      make(map[string][]byte),
		Fragments:        make(map[string][]byte),
		RemoveMdfEntryPy: removeEntryPy,
	}

	refs, err := listAllRefs(repo.Root, gitRunner)
	if err != nil {
		return nil, err
	}
	a.PreservedTags = refs.tags
	a.SupportBranches = refs.supportBranches

	if latest := strings.TrimSpace(manifestNode.get("versioning", "latest_release").str()); latest != "" {
		foundTag := false
		for _, tag := range a.PreservedTags {
			if tag == latest || tag == "v"+latest || strings.TrimPrefix(tag, "v") == strings.TrimPrefix(latest, "v") {
				foundTag = true
				break
			}
		}
		if !foundTag {
			a.Warnings = append(a.Warnings, fmt.Sprintf("manifest versioning.latest_release %q does not match any existing git tag", latest))
		}
	}

	trunkRef := resolveBranchRef(refs, trunk, &a.Warnings)
	if trunkRef.primary == "" && probe.HeadOID != "" {
		trunkRef.primary = probe.HeadOID
		trunkRef.all = []string{probe.HeadOID}
		a.Warnings = append(a.Warnings, fmt.Sprintf("trunk ref %q not found in local/origin refs; falling back to HEAD", trunk))
	}
	developRef := resolveBranchRef(refs, "develop", &a.Warnings)
	planningRef := resolveBranchRef(refs, "planning", &a.Warnings)

	// Warn about unknown files under .agents/skills/mdf/ (never delete them).
	var unknownThin []string
	probe.W.ForEachPrefix(".agents/skills/mdf", func(p string, _ gitprobe.TreeEntry) {
		if p == ".agents/skills/mdf/mdf_entry.py" || scope.IsManagedThinEntryPath(p) {
			return
		}
		unknownThin = append(unknownThin, p)
	})
	sort.Strings(unknownThin)
	for _, p := range unknownThin {
		a.Warnings = append(a.Warnings, fmt.Sprintf("custom file under .agents/skills/mdf/ will NOT be deleted automatically: %s", p))
	}

	// 5. Inspect fact docs for tracks: injection, generated.generator disclosure, and docs/README.md connectivity.
	dirSet := buildDirSet(probe.W)
	factRoots := computeFactRoots(repo.Root, probe.W, dirSet)
	factDocPaths := collectFactDocs(probe.W, factRoots)
	docTrackedFiles := make(map[string][]string)

	for _, docPath := range factDocPaths {
		if !strings.HasPrefix(docPath, "docs/system/") && !strings.HasPrefix(docPath, "docs/user-guide/") {
			continue
		}
		raw, rErr := readRegularRepoFile(repo.Root, docPath, true)
		if rErr != nil {
			return nil, rErr
		}
		fmRaw, _, hasFM, _, _ := splitFrontmatter(raw)
		if !hasFM {
			continue
		}
		fmNode, pErr := parseV3YAML(fmRaw)
		if pErr != nil {
			continue
		}
		if gen := strings.TrimSpace(fmNode.get("generated", "generator").str()); gen != "" {
			a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("generated.generator (%s: %s)", docPath, gen))
		}
		evNode := fmNode.get("evidence")
		genNode := fmNode.get("generated")
		if evNode == nil && genNode == nil {
			continue
		}
		var candPaths []string
		widened := false
		if evNode != nil && evNode.kind == ySeq {
			for _, item := range evNode.items {
				if item.kind == yScalar && item.scalar != "" {
					candPaths = append(candPaths, item.scalar)
					continue
				}
				if item.kind == yMap {
					if p := strings.TrimSpace(item.get("path").str()); p != "" {
						candPaths = append(candPaths, p)
					}
					if item.get("region") != nil || item.get("keys") != nil {
						widened = true
					}
				}
			}
		}
		if genNode != nil {
			if src := strings.TrimSpace(genNode.get("source").str()); src != "" {
				candPaths = append(candPaths, src)
			}
		}

		validTracks := make([]string, 0, len(candPaths))
		seenTrack := make(map[string]struct{})
		for _, cp := range candPaths {
			norm, nErr := config.NormalizeRepoPath(cp)
			if nErr != nil || norm == "." {
				continue
			}
			if e, ok := probe.W.Get(norm); ok && factindex.IsRegularMode(e.Mode) {
				if _, dup := seenTrack[norm]; !dup {
					seenTrack[norm] = struct{}{}
					validTracks = append(validTracks, norm)
				}
			}
		}
		if len(validTracks) > 0 {
			docTrackedFiles[docPath] = validTracks
			if updated, changed := injectTracksFrontmatter(docPath, raw, validTracks); changed {
				a.UpdatedDocs[docPath] = updated
			}
			if widened {
				a.PrecisionWidened = append(a.PrecisionWidened, PrecisionWidenedItem{
					Path:   docPath,
					Reason: "evidence region/keys widened to file-level tracks",
				})
			}
		} else if len(candPaths) > 0 {
			a.PrecisionWidened = append(a.PrecisionWidened, PrecisionWidenedItem{
				Path:   docPath,
				Reason: "all v3 evidence paths are missing on disk; skipped tracks injection to avoid empty tracks",
			})
			a.Warnings = append(a.Warnings, fmt.Sprintf("%s: all v3 evidence paths are missing; skipped tracks injection", docPath))
		}
	}

	// 6. Map manifest.yaml + modules.yaml -> v4 config.RepoConfig.
	cfg, err := buildV4Config(repo.Root, manifestNode, trunk, mergeMode, factRoots, factDocPaths, docTrackedFiles, probe.W, dirSet, a)
	if err != nil {
		return nil, err
	}
	v3CfgBytes, err := renderV4Config(cfg)
	if err != nil {
		return nil, err
	}
	a.TargetCfg = cfg
	a.V3CfgBytes = v3CfgBytes

	// 7. Inspect AGENTS.md managed block (if regular file exists).
	if e, ok := probe.W.Get("AGENTS.md"); ok && factindex.IsRegularMode(e.Mode) {
		rawAgents, rErr := readRegularRepoFile(repo.Root, "AGENTS.md", true)
		if rErr != nil {
			return nil, rErr
		}
		updatedAgents, changed, aErr := replaceAgentsManagedBlock(rawAgents)
		if aErr != nil {
			return nil, aErr
		}
		if changed {
			a.UpdatedDocs["AGENTS.md"] = updatedAgents
		}
	}

	// 8. Scan legacy CI files referencing mdf_entry.py / mdf.py for unmapped_items disclosure.
	var ciPaths []string
	probe.W.ForEachPrefix(".github/workflows", func(p string, e gitprobe.TreeEntry) {
		if factindex.IsRegularMode(e.Mode) {
			ciPaths = append(ciPaths, p)
		}
	})
	if e, ok := probe.W.Get(".gitlab-ci.yml"); ok && factindex.IsRegularMode(e.Mode) {
		ciPaths = append(ciPaths, ".gitlab-ci.yml")
	}
	sort.Strings(ciPaths)
	for _, cip := range ciPaths {
		if raw, rErr := readRegularRepoFile(repo.Root, cip, false); rErr == nil && len(raw) > 0 {
			s := string(raw)
			if strings.Contains(s, "mdf_entry.py") || strings.Contains(s, "mdf.py") {
				a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("legacy CI workflow referencing v3 script: %s", cip))
			}
		}
	}

	// 9. Load v3 artifacts across trunk, develop (union), and planning (union).
	trunkFiles, err := loadV3TreeFiles(repo.Root, trunkRef.all, gitRunner)
	if err != nil {
		return nil, err
	}
	if probe.Branch == trunk {
		overlayWorkingTreeV3Files(repo.Root, probe.W, trunkFiles)
	}
	developFiles, err := loadV3TreeFiles(repo.Root, developRef.all, gitRunner)
	if err != nil {
		return nil, err
	}
	planningFiles, err := loadV3TreeFiles(repo.Root, planningRef.all, gitRunner)
	if err != nil {
		return nil, err
	}

	if err := classifyChanges(trunkFiles, developFiles, a); err != nil {
		return nil, err
	}
	classifyProposals(trunkFiles, developFiles, planningFiles, a)
	classifyBugs(trunkFiles, developFiles, planningFiles, a)
	classifyJots(trunkFiles, developFiles, planningFiles, a)

	sort.Slice(a.ActiveItems, func(i, j int) bool {
		if a.ActiveItems[i].SourceKind != a.ActiveItems[j].SourceKind {
			return kindOrder(a.ActiveItems[i].SourceKind) < kindOrder(a.ActiveItems[j].SourceKind)
		}
		return a.ActiveItems[i].SourceID < a.ActiveItems[j].SourceID
	})
	sortSourceRefs(a.DevelopInFlight)
	sortSourceRefs(a.TrunkLanded)
	sortSourceRefs(a.ArchivedRetained)
	sortSourceRefs(a.PlanningOnly)
	sort.Strings(a.UnmappedItems)
	a.UnmappedItems = dedupeSortedStrings(a.UnmappedItems)

	return a, nil
}

func kindOrder(k string) int {
	switch k {
	case "prp":
		return 0
	case "bug":
		return 1
	case "jot":
		return 2
	default:
		return 3
	}
}

func sortSourceRefs(refs []SourceRef) {
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].Kind != refs[j].Kind {
			return refs[i].Kind < refs[j].Kind
		}
		if refs[i].ID != refs[j].ID {
			return refs[i].ID < refs[j].ID
		}
		return refs[i].Path < refs[j].Path
	})
}

func readRegularRepoFile(repoRoot, rel string, required bool) ([]byte, error) {
	full := filepath.Join(repoRoot, filepath.FromSlash(rel))
	fi, err := os.Lstat(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if required {
				return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("required v3 file %q does not exist", rel))
			}
			return nil, nil
		}
		return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("stat %s", rel), err)
	}
	if !fi.Mode().IsRegular() {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("v3 file %q must be a regular file (symlinks and directories are forbidden)", rel))
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("read %s", rel), err)
	}
	return data, nil
}

type refInventory struct {
	heads           map[string]string
	originHeads     map[string]string
	tags            []string
	supportBranches []string
}

func listAllRefs(repoRoot string, gitRunner gitprobe.GitRunner) (refInventory, error) {
	inv := refInventory{
		heads:       make(map[string]string),
		originHeads: make(map[string]string),
	}
	res, err := gitRunner.Run(repoRoot, nil, "--no-optional-locks", "for-each-ref", "--format=%(refname)\t%(objectname)", "refs/heads", "refs/remotes/origin", "refs/tags")
	if err != nil {
		return inv, err
	}
	if res.ExitCode != 0 {
		return inv, errcode.New(errcode.ErrInternal, fmt.Sprintf("git for-each-ref failed: %s", strings.TrimSpace(string(res.Stderr))))
	}
	supportSet := make(map[string]struct{})
	for _, raw := range strings.Split(strings.ReplaceAll(string(res.Stdout), "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		tab := strings.IndexByte(line, '\t')
		if tab <= 0 {
			continue
		}
		refName := line[:tab]
		oid := strings.TrimSpace(line[tab+1:])
		switch {
		case strings.HasPrefix(refName, "refs/heads/"):
			name := strings.TrimPrefix(refName, "refs/heads/")
			inv.heads[name] = oid
			if strings.HasPrefix(name, "support/") {
				supportSet[name] = struct{}{}
			}
		case strings.HasPrefix(refName, "refs/remotes/origin/"):
			name := strings.TrimPrefix(refName, "refs/remotes/origin/")
			if name == "HEAD" {
				continue
			}
			inv.originHeads[name] = oid
			if strings.HasPrefix(name, "support/") {
				supportSet[name] = struct{}{}
			}
		case strings.HasPrefix(refName, "refs/tags/"):
			inv.tags = append(inv.tags, strings.TrimPrefix(refName, "refs/tags/"))
		}
	}
	sort.Strings(inv.tags)
	for sb := range supportSet {
		inv.supportBranches = append(inv.supportBranches, sb)
	}
	sort.Strings(inv.supportBranches)
	return inv, nil
}

func resolveBranchRef(inv refInventory, name string, warnings *[]string) branchRefOIDs {
	localOID := inv.heads[name]
	remoteOID := inv.originHeads[name]
	if localOID != "" && remoteOID != "" {
		if localOID != remoteOID {
			*warnings = append(*warnings, fmt.Sprintf("branch %q diverged between local (%s) and origin/%s (%s); taking union for conservative in-flight detection", name, shortOID(localOID), name, shortOID(remoteOID)))
			return branchRefOIDs{primary: localOID, all: []string{localOID, remoteOID}}
		}
		return branchRefOIDs{primary: localOID, all: []string{localOID}}
	}
	if localOID != "" {
		return branchRefOIDs{primary: localOID, all: []string{localOID}}
	}
	if remoteOID != "" {
		return branchRefOIDs{primary: remoteOID, all: []string{remoteOID}}
	}
	return branchRefOIDs{}
}

func shortOID(oid string) string {
	if len(oid) > 8 {
		return oid[:8]
	}
	return oid
}

func buildDirSet(tree gitprobe.TreeView) map[string]struct{} {
	dirs := make(map[string]struct{})
	tree.ForEachPrefix(".", func(p string, _ gitprobe.TreeEntry) {
		cur := path.Dir(p)
		for cur != "." && cur != "" && cur != "/" {
			if _, ok := dirs[cur]; ok {
				break
			}
			dirs[cur] = struct{}{}
			cur = path.Dir(cur)
		}
	})
	return dirs
}

func refExists(pref string, tree gitprobe.TreeView, dirs map[string]struct{}) bool {
	if pref == "." {
		return tree.Len() > 0
	}
	if _, ok := tree.Get(pref); ok {
		return true
	}
	_, ok := dirs[pref]
	return ok
}

func computeFactRoots(repoRoot string, tree gitprobe.TreeView, dirs map[string]struct{}) []string {
	var roots []string
	for _, r := range config.DefaultFactRoots {
		if refExists(r, tree, dirs) {
			roots = append(roots, r)
		}
	}
	if e, ok := tree.Get("docs/README.md"); ok && factindex.IsRegularMode(e.Mode) {
		if raw, err := readRegularRepoFile(repoRoot, "docs/README.md", false); err == nil && len(raw) > 0 {
			pm := factindex.ParseMarkdown("docs/README.md", raw)
			for _, lnk := range pm.Links {
				if lnk.IsExternal || lnk.IsLocalOnly || lnk.InvalidReason != "" {
					continue
				}
				if strings.HasPrefix(lnk.TargetPath, "docs/system/") || strings.HasPrefix(lnk.TargetPath, "docs/user-guide/") {
					roots = append(roots, "docs/README.md")
					break
				}
			}
		}
	}
	if len(roots) == 0 {
		roots = append([]string(nil), config.DefaultFactRoots...)
	}
	return roots
}

func collectFactDocs(tree gitprobe.TreeView, factRoots []string) []string {
	var docs []string
	tree.ForEachPrefix(".", func(p string, e gitprobe.TreeEntry) {
		if !factindex.IsRegularMode(e.Mode) || !strings.HasSuffix(p, ".md") {
			return
		}
		if scope.MatchesAnyPrefix(p, factRoots) {
			docs = append(docs, p)
		}
	})
	sort.Strings(docs)
	return docs
}

func validateAndStripGlob(raw string) (prefix string, hadMidGlob bool, err error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsRune(s, '\x00') || strings.ContainsRune(s, '\\') {
		return "", false, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("invalid v3 path pattern %q", raw))
	}
	if strings.HasPrefix(s, "/") || (len(s) >= 2 && s[1] == ':' && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z'))) {
		return "", false, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("v3 path pattern %q must be repository-relative", raw))
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." {
			return "", false, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("v3 path pattern %q escapes repository root", raw))
		}
	}
	trimmed := s
	for {
		switch {
		case strings.HasSuffix(trimmed, "/**"):
			trimmed = strings.TrimSuffix(trimmed, "/**")
		case strings.HasSuffix(trimmed, "/*"):
			trimmed = strings.TrimSuffix(trimmed, "/*")
		default:
			goto doneStrip
		}
	}
doneStrip:
	if idx := strings.IndexAny(trimmed, "*?["); idx >= 0 {
		hadMidGlob = true
		before := trimmed[:idx]
		if sl := strings.LastIndexByte(before, '/'); sl >= 0 {
			trimmed = before[:sl]
		} else {
			trimmed = "."
		}
	}
	if trimmed == "" {
		trimmed = "."
	}
	norm, nErr := config.NormalizeRepoPath(trimmed)
	if nErr != nil {
		return "", false, nErr
	}
	return norm, hadMidGlob, nil
}

func longestCommonDirPrefix(paths []string) string {
	if len(paths) == 0 {
		return "."
	}
	segs := strings.Split(paths[0], "/")
	if paths[0] == "." {
		return "."
	}
	for _, p := range paths[1:] {
		if p == "." {
			return "."
		}
		cur := strings.Split(p, "/")
		limit := len(segs)
		if len(cur) < limit {
			limit = len(cur)
		}
		match := 0
		for match < limit && segs[match] == cur[match] {
			match++
		}
		segs = segs[:match]
		if len(segs) == 0 {
			return "."
		}
	}
	return strings.Join(segs, "/")
}

func buildV4Config(
	repoRoot string,
	manifest *yNode,
	trunk, mergeMode string,
	factRoots, factDocPaths []string,
	docTrackedFiles map[string][]string,
	tree gitprobe.TreeView,
	dirs map[string]struct{},
	a *v3Analysis,
) (config.RepoConfig, error) {
	cfg := config.RepoConfig{
		Present:   true,
		Trunk:     trunk,
		MergeMode: mergeMode,
		FactRoots: factRoots,
		Modules:   make(map[string]config.ModuleConfig),
	}

	// source_roots from implementation_roots.
	var srcRoots []string
	for _, rawRoot := range manifest.get("implementation_roots").strSlice() {
		pref, _, err := validateAndStripGlob(rawRoot)
		if err != nil {
			return config.RepoConfig{}, err
		}
		srcRoots = append(srcRoots, pref)
	}
	cfg.SourceRoots = dedupeSortedStrings(srcRoots)

	// review_rules from manifest.rules.{design, code-review}.
	var reviewRules []string
	for _, key := range []string{"design", "code-review"} {
		if p := strings.TrimSpace(manifest.get("rules", key).str()); p != "" {
			norm, err := config.NormalizeRepoPath(p)
			if err != nil {
				return config.RepoConfig{}, err
			}
			if refExists(norm, tree, dirs) {
				reviewRules = append(reviewRules, norm)
			} else {
				a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("manifest.rules.%s missing path: %s", key, norm))
			}
		}
	}
	cfg.ReviewRules = dedupeSortedStrings(reviewRules)

	// Unmapped manifest sections disclosure.
	if manifest.get("hooks") != nil {
		a.UnmappedItems = append(a.UnmappedItems, "manifest.hooks")
	}
	if manifest.get("fast_lane") != nil {
		a.UnmappedItems = append(a.UnmappedItems, "manifest.fast_lane")
	}

	// Parse .mdf/modules.yaml if present.
	modRaw, err := readRegularRepoFile(repoRoot, ".mdf/modules.yaml", false)
	if err != nil {
		return config.RepoConfig{}, err
	}
	if len(modRaw) == 0 {
		return cfg, nil
	}
	modRoot, err := parseV3YAML(modRaw)
	if err != nil {
		return config.RepoConfig{}, err
	}
	if modRoot.kind != yMap {
		return config.RepoConfig{}, errcode.New(errcode.ErrConfigInvalid, ".mdf/modules.yaml root must be a YAML mapping")
	}

	// Top-level verification overrides.
	overrideLint := strings.TrimSpace(modRoot.get("verification", "lint").str())
	overrideBuild := strings.TrimSpace(modRoot.get("verification", "build").str())
	overrideSmoke := strings.TrimSpace(modRoot.get("verification", "smoke").str())

	modsNode := modRoot.get("modules")
	if modsNode == nil || modsNode.kind != yMap {
		return cfg, nil
	}

	// First pass: validate & normalize every module's sourceset prefixes so we can check sibling swallowing.
	type rawModInfo struct {
		name     string
		node     *yNode
		rawSets  []string
		prefixes []string
		midGlobs []string
	}
	modInfos := make([]rawModInfo, 0, len(modsNode.keys))
	allModPrefixes := make(map[string][]string, len(modsNode.keys))
	for _, name := range modsNode.keys {
		mn := modsNode.fields[name]
		if mn == nil || mn.kind != yMap {
			return config.RepoConfig{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("module %q in .mdf/modules.yaml must be a mapping", name))
		}
		rawSets := mn.get("sourceset").strSlice()
		if len(rawSets) == 0 {
			return config.RepoConfig{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("module %q in .mdf/modules.yaml must declare non-empty sourceset", name))
		}
		var prefixes []string
		var midGlobs []string
		for _, rs := range rawSets {
			pref, mid, err := validateAndStripGlob(rs)
			if err != nil {
				return config.RepoConfig{}, err
			}
			prefixes = append(prefixes, pref)
			if mid {
				midGlobs = append(midGlobs, rs)
			}
		}
		modInfos = append(modInfos, rawModInfo{name: name, node: mn, rawSets: rawSets, prefixes: prefixes, midGlobs: midGlobs})
		allModPrefixes[name] = prefixes
	}

	// Determine system_boundary fallback fact doc.
	boundaryFallback := ""
	if bp := strings.TrimSpace(manifest.get("baselines", "system_boundary", "path").str()); bp != "" {
		if norm, nErr := config.NormalizeRepoPath(bp); nErr == nil {
			if e, ok := tree.Get(norm); ok && factindex.IsRegularMode(e.Mode) && scope.MatchesAnyPrefix(norm, factRoots) {
				boundaryFallback = norm
			}
		}
	}
	if boundaryFallback == "" {
		if e, ok := tree.Get("docs/system/overview.md"); ok && factindex.IsRegularMode(e.Mode) {
			boundaryFallback = "docs/system/overview.md"
		} else if len(factDocPaths) > 0 {
			boundaryFallback = factDocPaths[0]
		}
	}

	var contracts []string
	for _, mi := range modInfos {
		mn := mi.node
		modPath := mi.prefixes[0]
		if len(mi.prefixes) > 1 {
			lcp := longestCommonDirPrefix(mi.prefixes)
			swallowsSibling := false
			if lcp != "." {
				for otherName, otherPrefs := range allModPrefixes {
					if otherName == mi.name {
						continue
					}
					for _, op := range otherPrefs {
						if scope.PathMatchesPrefix(op, lcp) {
							swallowsSibling = true
							break
						}
					}
					if swallowsSibling {
						break
					}
				}
			}
			if lcp != "." && !swallowsSibling {
				modPath = lcp
			} else {
				modPath = mi.prefixes[0]
				for _, extra := range mi.rawSets[1:] {
					a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("modules.%s.sourceset extra entry: %s", mi.name, extra))
					a.Warnings = append(a.Warnings, fmt.Sprintf("module %q has multiple sourcesets (%s); mapped path=%q and left %q unmapped", mi.name, strings.Join(mi.rawSets, ", "), modPath, extra))
				}
			}
		}
		for _, mg := range mi.midGlobs {
			a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("modules.%s.sourceset mid-glob simplified: %s", mi.name, mg))
		}

		// lint + build -> lint_cmd.
		lintCmd := strings.TrimSpace(mn.get("lint").str())
		if overrideLint != "" {
			lintCmd = overrideLint
		}
		buildCmd := strings.TrimSpace(mn.get("build").str())
		if overrideBuild != "" {
			buildCmd = overrideBuild
		}
		var lintParts []string
		if lintCmd != "" && lintCmd != "true" {
			lintParts = append(lintParts, lintCmd)
		}
		if buildCmd != "" && buildCmd != "true" {
			lintParts = append(lintParts, buildCmd)
		}

		// smoke.command -> test_cmd.
		smokeCmd := strings.TrimSpace(mn.get("smoke", "command").str())
		if overrideSmoke != "" {
			smokeCmd = overrideSmoke
		}
		if smokeCmd == "" || smokeCmd == "true" {
			qCmd := strings.TrimSpace(mn.get("quick", "command").str())
			if qCmd != "" && qCmd != "true" {
				smokeCmd = qCmd
			}
		}
		if smokeCmd == "true" {
			smokeCmd = ""
		}

		// release command difference disclosure.
		relCmd := strings.TrimSpace(mn.get("release", "command").str())
		if relCmd != "" && relCmd != "true" && relCmd != smokeCmd {
			a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("modules.%s.release.command: %s", mi.name, relCmd))
		}

		// coverage_min & branches disclosure.
		covMin := 0.0
		if v, ok := mn.get("smoke", "coverage", "targets", "lines").floatVal(); ok {
			covMin = v
		}
		if mn.get("smoke", "coverage", "targets", "branches") != nil {
			a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("modules.%s.smoke.coverage.targets.branches", mi.name))
		}

		// Unmapped module keys.
		if mn.get("size_limits") != nil {
			a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("modules.%s.size_limits", mi.name))
		}
		if ig := mn.get("ignore"); ig != nil && ig.kind == ySeq && len(ig.items) > 0 {
			a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("modules.%s.ignore (%d rules)", mi.name, len(ig.items)))
		}
		if named := mn.get("named").strSlice(); len(named) > 0 {
			a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("modules.%s.named: %s", mi.name, strings.Join(named, ",")))
		}

		// contracts -> repo-level cfg.Contracts (converged to existing tree prefixes).
		for _, rawC := range mn.get("contracts").strSlice() {
			pref, _, cErr := validateAndStripGlob(rawC)
			if cErr != nil {
				return config.RepoConfig{}, cErr
			}
			if refExists(pref, tree, dirs) {
				contracts = append(contracts, pref)
			} else {
				a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("modules.%s.contracts unmatched: %s", mi.name, rawC))
			}
		}

		// extra_inputs (module + smoke.extra_inputs) converged to existing tree prefixes.
		var extraInputs []string
		rawExtras := append(mn.get("extra_inputs").strSlice(), mn.get("smoke", "extra_inputs").strSlice()...)
		for _, rawE := range rawExtras {
			pref, _, eErr := validateAndStripGlob(rawE)
			if eErr != nil {
				return config.RepoConfig{}, eErr
			}
			if refExists(pref, tree, dirs) {
				extraInputs = append(extraInputs, pref)
			} else {
				a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("modules.%s.extra_inputs unmatched: %s", mi.name, rawE))
			}
		}

		mc := config.ModuleConfig{
			Path:        modPath,
			DependsOn:   mn.get("depends_on").strSlice(),
			ExtraInputs: dedupeSortedStrings(extraInputs),
			TestCmd:     smokeCmd,
			LintCmd:     strings.Join(lintParts, " && "),
			CoverageMin: covMin,
			Parallel:    mn.get("smoke", "parallel").boolVal(),
		}

		// Module fact doc association (guarantee no undocumented_module finding).
		if !hasConventionalModuleDocs(mi.name, tree) {
			var assoc []string
			for _, d := range factDocPaths {
				for _, tp := range docTrackedFiles[d] {
					if scope.PathMatchesPrefix(tp, modPath) {
						assoc = append(assoc, d)
						break
					}
				}
			}
			if len(assoc) > 0 {
				mc.Docs = dedupeSortedStrings(assoc)
			} else if boundaryFallback != "" {
				mc.Docs = []string{boundaryFallback}
			} else {
				mc.DocsNone = true
			}
		}

		cfg.Modules[mi.name] = mc
	}
	cfg.Contracts = dedupeSortedStrings(contracts)

	return cfg, nil
}

func hasConventionalModuleDocs(modName string, tree gitprobe.TreeView) bool {
	if e, ok := tree.Get("docs/system/" + modName + ".md"); ok && factindex.IsRegularMode(e.Mode) {
		return true
	}
	found := false
	tree.ForEachPrefix("docs/system/"+modName, func(p string, e gitprobe.TreeEntry) {
		if factindex.IsRegularMode(e.Mode) && strings.HasSuffix(p, ".md") {
			found = true
		}
	})
	return found
}

// loadV3TreeFiles reads docs/proposals/**, docs/bugs/**, docs/JOTS.md, and changes/unreleased/**
// from one or more Git commit OIDs (union when diverged, first OID wins on duplicate paths)
// strictly using read-only --no-optional-locks plumbing.
func loadV3TreeFiles(repoRoot string, oids []string, gitRunner gitprobe.GitRunner) (map[string][]byte, error) {
	files := make(map[string][]byte)
	for _, oid := range oids {
		if oid == "" {
			continue
		}
		res, err := gitRunner.Run(repoRoot, nil, "--no-optional-locks", "ls-tree", "-r", "-z", oid, "--", "docs/proposals", "docs/bugs", "docs/JOTS.md", "changes/unreleased")
		if err != nil {
			return nil, err
		}
		if res.ExitCode != 0 {
			continue
		}
		type objRef struct {
			path string
			oid  string
		}
		var refs []objRef
		for _, rec := range bytes.Split(res.Stdout, []byte{0}) {
			if len(rec) == 0 {
				continue
			}
			tab := bytes.IndexByte(rec, '\t')
			if tab <= 0 {
				continue
			}
			meta := strings.Fields(string(rec[:tab]))
			if len(meta) < 3 || meta[1] != "blob" || !factindex.IsRegularMode(meta[0]) {
				continue
			}
			p := string(rec[tab+1:])
			if _, exists := files[p]; exists {
				continue
			}
			refs = append(refs, objRef{path: p, oid: meta[2]})
		}
		if len(refs) == 0 {
			continue
		}
		var stdinBuf bytes.Buffer
		for _, r := range refs {
			stdinBuf.WriteString(r.oid)
			stdinBuf.WriteByte('\n')
		}
		batchRes, err := gitRunner.Run(repoRoot, stdinBuf.Bytes(), "--no-optional-locks", "cat-file", "--batch")
		if err != nil {
			return nil, err
		}
		if batchRes.ExitCode != 0 {
			return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("git cat-file --batch failed: %s", strings.TrimSpace(string(batchRes.Stderr))))
		}
		br := bufio.NewReader(bytes.NewReader(batchRes.Stdout))
		for _, r := range refs {
			header, hErr := br.ReadString('\n')
			if hErr != nil {
				return nil, errcode.Wrap(errcode.ErrInternal, "parse cat-file header", hErr)
			}
			fields := strings.Fields(strings.TrimSpace(header))
			if len(fields) < 3 || fields[1] == "missing" {
				continue
			}
			sz, sErr := strconv.Atoi(fields[2])
			if sErr != nil || sz < 0 {
				return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("invalid blob size in cat-file header %q", header))
			}
			payload := make([]byte, sz)
			if _, rErr := io.ReadFull(br, payload); rErr != nil {
				return nil, errcode.Wrap(errcode.ErrInternal, "read cat-file blob payload", rErr)
			}
			_, _ = br.ReadByte() // trailing '\n'
			files[r.path] = payload
		}
	}
	return files, nil
}

func overlayWorkingTreeV3Files(repoRoot string, tree gitprobe.TreeView, dst map[string][]byte) {
	for _, pref := range []string{"docs/proposals", "docs/bugs", "docs/JOTS.md", "changes/unreleased"} {
		tree.ForEachPrefix(pref, func(p string, e gitprobe.TreeEntry) {
			if !factindex.IsRegularMode(e.Mode) {
				return
			}
			if raw, err := readRegularRepoFile(repoRoot, p, false); err == nil && raw != nil {
				dst[p] = raw
			}
		})
	}
}

func classifyChanges(trunkFiles, developFiles map[string][]byte, a *v3Analysis) error {
	collectChangePaths := func(files map[string][]byte) []string {
		var paths []string
		for p := range files {
			if strings.HasPrefix(p, "changes/unreleased/") && strings.HasSuffix(p, "/CHANGE.md") {
				paths = append(paths, p)
			}
		}
		sort.Strings(paths)
		return paths
	}

	// Changes only on develop (not on trunk) -> develop_in_flight (also mark referenced proposals as in-flight).
	for _, p := range collectChangePaths(developFiles) {
		if _, onTrunk := trunkFiles[p]; onTrunk {
			continue
		}
		slug := strings.TrimSuffix(strings.TrimPrefix(p, "changes/unreleased/"), "/CHANGE.md")
		a.DevelopInFlight = append(a.DevelopInFlight, SourceRef{
			Kind:   "change",
			ID:     slug,
			Path:   p,
			Status: "unreleased_on_develop",
			Reason: "CHANGE.md exists on develop only (not landed on trunk)",
		})
		fmRaw, _, hasFM, _, _ := splitFrontmatter(developFiles[p])
		if hasFM {
			if fm, err := parseV3YAML(fmRaw); err == nil {
				for _, propID := range fm.get("proposals").strSlice() {
					a.InFlightIDs[propID] = true
				}
				for _, bugID := range append(fm.get("fixed").strSlice(), fm.get("closed").strSlice()...) {
					a.InFlightIDs[bugID] = true
				}
			}
		}
	}

	// Changes landed on trunk -> generate deterministic changes/unreleased/<slug>*.md fragments.
	for _, p := range collectChangePaths(trunkFiles) {
		slug := strings.TrimSuffix(strings.TrimPrefix(p, "changes/unreleased/"), "/CHANGE.md")
		fmRaw, _, hasFM, _, _ := splitFrontmatter(trunkFiles[p])
		if !hasFM {
			continue
		}
		fm, err := parseV3YAML(fmRaw)
		if err != nil {
			return errcode.Wrap(errcode.ErrConfigInvalid, fmt.Sprintf("parse %s frontmatter", p), err)
		}
		rn := fm.get("release_notes")
		if rn == nil || (rn.kind == yScalar && (rn.scalar == "" || strings.EqualFold(rn.scalar, "none"))) {
			continue
		}
		if rn.kind != yMap {
			continue
		}
		breaking := fm.get("breaking").boolVal()
		var issues []string
		issues = append(issues, fm.get("proposals").strSlice()...)
		issues = append(issues, fm.get("fixed").strSlice()...)
		issues = append(issues, fm.get("closed").strSlice()...)

		type catEntry struct {
			cat       string
			summaries []string
		}
		var cats []catEntry
		for _, k := range rn.keys {
			summaries := rn.fields[k].strSlice()
			if len(summaries) == 0 {
				continue
			}
			normCat, cErr := changelog.NormalizeCategory(k)
			if cErr != nil {
				return errcode.Wrap(errcode.ErrConfigInvalid, fmt.Sprintf("%s: invalid release_notes category %q", p, k), cErr)
			}
			cats = append(cats, catEntry{cat: normCat, summaries: summaries})
		}
		if len(cats) == 0 {
			continue
		}
		sort.Slice(cats, func(i, j int) bool { return cats[i].cat < cats[j].cat })

		for _, ce := range cats {
			fragSlug := slug
			if len(cats) > 1 {
				fragSlug = slug + "-" + strings.ToLower(ce.cat)
			}
			relPath, rErr := changelog.FragmentRelPath(fragSlug)
			if rErr != nil {
				return errcode.Wrap(errcode.ErrConfigInvalid, fmt.Sprintf("%s: invalid fragment slug %q", p, fragSlug), rErr)
			}
			if _, dup := a.Fragments[relPath]; dup {
				return errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("duplicate generated changelog fragment path %q from %s", relPath, p))
			}
			fragBytes, fErr := changelog.FormatFragment(changelog.Fragment{
				Slug:      fragSlug,
				Category:  ce.cat,
				Issues:    issues,
				Breaking:  breaking,
				Summaries: ce.summaries,
			})
			if fErr != nil {
				return errcode.Wrap(errcode.ErrConfigInvalid, fmt.Sprintf("format fragment for %s", p), fErr)
			}
			if diags := changelog.ValidateChangeFile(relPath, fragBytes); len(diags) > 0 {
				return changelog.ErrorFromDiagnostics(relPath, diags)
			}
			a.Fragments[relPath] = fragBytes
		}
	}
	return nil
}

func extractMarkdownHeading(body []byte, fallback string) string {
	for _, raw := range strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "# ") {
			t := strings.TrimSpace(strings.TrimPrefix(line, "# "))
			if t != "" {
				return t
			}
		}
	}
	return fallback
}

func parseV3DocMeta(relPath string, data []byte) (id, status, title string, dependsOn []string, bodyStr string) {
	fmRaw, body, hasFM, _, _ := splitFrontmatter(data)
	stem := strings.TrimSuffix(path.Base(relPath), ".md")
	id = stem
	if hasFM {
		if fm, err := parseV3YAML(fmRaw); err == nil {
			if v := strings.TrimSpace(fm.get("id").str()); v != "" {
				id = v
			}
			status = strings.ToLower(strings.TrimSpace(fm.get("status").str()))
			dependsOn = fm.get("depends_on").strSlice()
		}
	}
	title = extractMarkdownHeading(body, id)
	bodyStr = strings.TrimSpace(string(body))
	return id, status, title, dependsOn, bodyStr
}

func collectUnionPaths(prefix string, maps ...map[string][]byte) []string {
	set := make(map[string]struct{})
	for _, m := range maps {
		for p := range m {
			if strings.HasPrefix(p, prefix) && strings.HasSuffix(p, ".md") && !strings.EqualFold(path.Base(p), "README.md") {
				set[p] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func classifyProposals(trunkFiles, developFiles, planningFiles map[string][]byte, a *v3Analysis) {
	paths := collectUnionPaths("docs/proposals/", trunkFiles, developFiles, planningFiles)
	for _, p := range paths {
		tData, onTrunk := trunkFiles[p]
		dData, onDev := developFiles[p]
		pData, onPlan := planningFiles[p]

		if !onTrunk && !onDev && onPlan {
			id, st, title, _, _ := parseV3DocMeta(p, pData)
			a.PlanningOnly = append(a.PlanningOnly, SourceRef{
				Kind:   "prp",
				ID:     id,
				Path:   p,
				Status: st,
				Title:  title,
				Reason: "exists only on planning branch (not landed to trunk or develop)",
			})
			a.Warnings = append(a.Warnings, fmt.Sprintf("planning_only: proposal %s (%s) exists only on planning branch; not auto-imported", id, p))
			continue
		}

		// Archive path or terminal status on trunk.
		if strings.HasPrefix(p, "docs/proposals/archive/") {
			raw := tData
			if !onTrunk {
				raw = dData
			}
			id, st, title, _, _ := parseV3DocMeta(p, raw)
			a.ArchivedRetained = append(a.ArchivedRetained, SourceRef{Kind: "prp", ID: id, Path: p, Status: st, Title: title})
			continue
		}

		var tID, tStatus, tTitle, tBody string
		var tDeps []string
		if onTrunk {
			tID, tStatus, tTitle, tDeps, tBody = parseV3DocMeta(p, tData)
			switch tStatus {
			case "released", "rejected", "replaced":
				a.ArchivedRetained = append(a.ArchivedRetained, SourceRef{Kind: "prp", ID: tID, Path: p, Status: tStatus, Title: tTitle})
				continue
			case "implemented":
				a.TrunkLandedIDs[tID] = true
				a.TrunkLanded = append(a.TrunkLanded, SourceRef{Kind: "prp", ID: tID, Path: p, Status: tStatus, Title: tTitle})
				continue
			}
		}

		var dID, dStatus, dTitle, dBody string
		var dDeps []string
		if onDev {
			dID, dStatus, dTitle, dDeps, dBody = parseV3DocMeta(p, dData)
		}

		id, status, title, deps, body := tID, tStatus, tTitle, tDeps, tBody
		if !onTrunk {
			id, status, title, deps, body = dID, dStatus, dTitle, dDeps, dBody
		}

		// Gitflow in-flight detection: implemented on develop (or referenced by develop-only CHANGE.md) but NOT implemented on trunk.
		inFlight := (onDev && dStatus == "implemented") || a.InFlightIDs[id]
		if inFlight {
			if onDev {
				id, title, deps, body = dID, dTitle, dDeps, dBody
			}
			a.InFlightIDs[id] = true
			a.DevelopInFlight = append(a.DevelopInFlight, SourceRef{
				Kind:   "prp",
				ID:     id,
				Path:   p,
				Status: "implemented_on_develop",
				Title:  title,
				Reason: "implemented on develop but not landed on trunk; imported as open [FINAL] in_progress",
			})
			a.ActiveItems = append(a.ActiveItems, activeSourceItem{
				SourceKind: "prp",
				SourceID:   id,
				SourcePath: p,
				Title:      title,
				PrefixKind: workitem.PrefixFINAL,
				ForgeKind:  forge.KindPRP,
				WantStatus: forge.StatusInProgress,
				DependsOn:  deps,
				RawBody:    body,
				InFlight:   true,
			})
			continue
		}

		prefix := workitem.PrefixRFC
		rfcVer := 1
		if status == "ready" {
			prefix = workitem.PrefixFINAL
			rfcVer = 0
		}
		a.ActiveItems = append(a.ActiveItems, activeSourceItem{
			SourceKind: "prp",
			SourceID:   id,
			SourcePath: p,
			Title:      title,
			PrefixKind: prefix,
			RFCVersion: rfcVer,
			ForgeKind:  forge.KindPRP,
			WantStatus: forge.StatusBacklog,
			DependsOn:  deps,
			RawBody:    body,
		})
	}
}

type mdfTestLink struct {
	Module string   `json:"module"`
	File   string   `json:"file"`
	TestID string   `json:"test_id"`
	Suites []string `json:"suites"`
	State  string   `json:"state"`
}

var mdfTestLinksBlockRe = regexp.MustCompile("(?s)```mdf-test-links\\s*\\n(.*?)\\n```")

func parseMdfTestLinks(body string) []mdfTestLink {
	m := mdfTestLinksBlockRe.FindStringSubmatch(body)
	if len(m) != 2 {
		return nil
	}
	var links []mdfTestLink
	if err := json.Unmarshal([]byte(strings.TrimSpace(m[1])), &links); err != nil {
		return nil
	}
	return links
}

func classifyBugs(trunkFiles, developFiles, planningFiles map[string][]byte, a *v3Analysis) {
	paths := collectUnionPaths("docs/bugs/", trunkFiles, developFiles, planningFiles)
	for _, p := range paths {
		tData, onTrunk := trunkFiles[p]
		dData, onDev := developFiles[p]
		pData, onPlan := planningFiles[p]

		if !onTrunk && !onDev && onPlan {
			id, st, title, _, _ := parseV3DocMeta(p, pData)
			a.PlanningOnly = append(a.PlanningOnly, SourceRef{
				Kind:   "bug",
				ID:     id,
				Path:   p,
				Status: st,
				Title:  title,
				Reason: "exists only on planning branch (not landed to trunk or develop)",
			})
			a.Warnings = append(a.Warnings, fmt.Sprintf("planning_only: bug %s (%s) exists only on planning branch; not auto-imported", id, p))
			continue
		}

		if strings.HasPrefix(p, "docs/bugs/archive/") {
			raw := tData
			if !onTrunk {
				raw = dData
			}
			id, st, title, _, _ := parseV3DocMeta(p, raw)
			a.ArchivedRetained = append(a.ArchivedRetained, SourceRef{Kind: "bug", ID: id, Path: p, Status: st, Title: title})
			continue
		}

		var tID, tStatus, tTitle, tBody string
		if onTrunk {
			tID, tStatus, tTitle, _, tBody = parseV3DocMeta(p, tData)
			if tStatus == "closed" || tStatus == "rejected" {
				a.ArchivedRetained = append(a.ArchivedRetained, SourceRef{Kind: "bug", ID: tID, Path: p, Status: tStatus, Title: tTitle})
				continue
			}
		}

		var dID, dStatus, dTitle, dBody string
		if onDev {
			dID, dStatus, dTitle, _, dBody = parseV3DocMeta(p, dData)
		}

		id, status, title, body := tID, tStatus, tTitle, tBody
		if !onTrunk {
			id, status, title, body = dID, dStatus, dTitle, dBody
		}

		wantStatus := forge.StatusBacklog
		inFlight := false
		if (onDev && dStatus == "fixed") || status == "fixed" || a.InFlightIDs[id] {
			wantStatus = forge.StatusInProgress
			if onDev && dStatus == "fixed" && tStatus != "fixed" {
				inFlight = true
				body = dBody
				title = dTitle
				a.InFlightIDs[id] = true
				a.DevelopInFlight = append(a.DevelopInFlight, SourceRef{
					Kind:   "bug",
					ID:     id,
					Path:   p,
					Status: "fixed_on_develop",
					Title:  title,
					Reason: "fixed on develop but not closed on trunk; imported as open [Bug] in_progress",
				})
			}
		}

		links := parseMdfTestLinks(body)
		var cleanSpecs []workitem.RegressionSpec
		var rawWithSep []string
		var removed []RemovedBugTest

		for _, lnk := range links {
			st := strings.ToLower(strings.TrimSpace(lnk.State))
			if st == "" {
				st = "active"
			}
			mod := strings.TrimSpace(lnk.Module)
			tid := strings.TrimSpace(lnk.TestID)
			switch st {
			case "active", "restored":
				if mod == "" || tid == "" {
					continue
				}
				if strings.ContainsAny(tid, " \t,;") {
					rawSpec := mod + ":" + tid
					rawWithSep = append(rawWithSep, rawSpec)
					a.Warnings = append(a.Warnings, fmt.Sprintf("bug %s test_id %q contains whitespace/separator characters; pass --require-test %q explicitly in mdf verify/fix", id, tid, rawSpec))
				} else if sp, err := workitem.ParseSingleRegressionSpec(mod + ":" + tid); err == nil {
					cleanSpecs = append(cleanSpecs, sp)
				}
			case "removed":
				rbt := RemovedBugTest{
					BugID:  id,
					Module: mod,
					File:   strings.TrimSpace(lnk.File),
					TestID: tid,
					Suites: lnk.Suites,
				}
				removed = append(removed, rbt)
				a.RemovedBugTests = append(a.RemovedBugTests, rbt)
				a.Warnings = append(a.Warnings, fmt.Sprintf("bug %s has temporarily removed test %s:%s (suites=%s); restore before closing", id, mod, tid, strings.Join(lnk.Suites, ",")))
			}
		}

		merged := workitem.MergeRegressionSpecs(cleanSpecs)
		regLines := make([]string, 0, len(merged)+len(rawWithSep))
		for _, sp := range merged {
			regLines = append(regLines, sp.Module+":"+sp.Test)
		}
		regLines = append(regLines, rawWithSep...)

		a.ActiveItems = append(a.ActiveItems, activeSourceItem{
			SourceKind: "bug",
			SourceID:   id,
			SourcePath: p,
			Title:      title,
			PrefixKind: workitem.PrefixBug,
			ForgeKind:  forge.KindBug,
			WantStatus: wantStatus,
			RawBody:    body,
			InFlight:   inFlight,
			RegSpecs:   regLines,
			Removed:    removed,
		})
	}
}

type parsedV3Jot struct {
	ID    string
	Title string
	Body  string
}

var v3JotEntryRe = regexp.MustCompile(`(?s)<!-- jot: ([^\s>]+) -->\r?\n## ([^\r\n]+)\r?\n(.*?)<!-- /jot -->`)

func parseV3Jots(data []byte) []parsedV3Jot {
	matches := v3JotEntryRe.FindAllStringSubmatch(string(data), -1)
	out := make([]parsedV3Jot, 0, len(matches))
	for _, m := range matches {
		id := strings.TrimSpace(m[1])
		title := strings.TrimSpace(m[2])
		body := strings.TrimSpace(m[3])
		if id == "" || title == "" {
			continue
		}
		out = append(out, parsedV3Jot{ID: id, Title: title, Body: body})
	}
	return out
}

func classifyJots(trunkFiles, developFiles, planningFiles map[string][]byte, a *v3Analysis) {
	const jotsPath = "docs/JOTS.md"
	tJots := parseV3Jots(trunkFiles[jotsPath])
	dJots := parseV3Jots(developFiles[jotsPath])
	pJots := parseV3Jots(planningFiles[jotsPath])

	seenActive := make(map[string]bool)
	addActive := func(j parsedV3Jot) {
		if seenActive[j.ID] {
			return
		}
		seenActive[j.ID] = true
		a.ActiveItems = append(a.ActiveItems, activeSourceItem{
			SourceKind: "jot",
			SourceID:   j.ID,
			SourcePath: jotsPath,
			Title:      j.Title,
			PrefixKind: workitem.PrefixJot,
			ForgeKind:  forge.KindJot,
			WantStatus: forge.StatusDraft,
			RawBody:    j.Body,
		})
	}
	for _, j := range tJots {
		addActive(j)
	}
	for _, j := range dJots {
		addActive(j)
	}
	for _, j := range pJots {
		if seenActive[j.ID] {
			continue
		}
		a.PlanningOnly = append(a.PlanningOnly, SourceRef{
			Kind:   "jot",
			ID:     j.ID,
			Path:   jotsPath,
			Title:  j.Title,
			Reason: "exists only on planning branch (not landed to trunk or develop)",
		})
		a.Warnings = append(a.Warnings, fmt.Sprintf("planning_only: jot %s (%s) exists only on planning branch; not auto-imported", j.ID, jotsPath))
	}
}

func dedupeSortedStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
