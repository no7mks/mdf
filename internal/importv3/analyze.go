package importv3

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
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

// DependencyPlan captures one resolved v3 depends_on entry or expanded milestone member.
type DependencyPlan struct {
	RawRef         string `json:"raw_ref"`
	ViaGroup       string `json:"via_group,omitempty"`
	TargetSourceID string `json:"target_source_id,omitempty"`
	TargetRemoteID string `json:"target_remote_id,omitempty"`
	Status         string `json:"status"` // "satisfied" | "pending_sync" | "unresolved"
	Reason         string `json:"reason,omitempty"`
}

type activeSourceItem struct {
	SourceKind   string // "prp" | "bug" | "jot"
	SourceID     string
	SourcePath   string
	Title        string
	PrefixKind   workitem.PrefixKind
	RFCVersion   int
	ForgeKind    forge.WorkItemKind
	WantStatus   forge.WorkItemStatus
	DependsOn    []string
	Dependencies []DependencyPlan
	RawBody      string
	InFlight     bool
	RegSpecs     []string
	Removed      []RemovedBugTest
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
	ExistingCfg            config.RepoConfig
	UpdatedDocs            map[string][]byte // fact docs + AGENTS.md
	Fragments              map[string][]byte // changes/unreleased/<slug>*.md
	RemoveMdfEntryPy       bool
	RemovedSet             map[string]bool
	DocLostRemovedEvidence map[string]bool
	PreEvidenceTracks      map[string][]string
	UnknownThinEntries     []string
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
	manifestNode, err := config.ParseYAML(manifestRaw)
	if err != nil {
		return nil, err
	}
	if manifestNode.Kind() != config.YAMLMap {
		return nil, errcode.New(errcode.ErrConfigInvalid, ".mdf/manifest.yaml root must be a YAML mapping")
	}
	schemaVer := strings.TrimSpace(manifestNode.Get("schema_version").Str())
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
	wfModel := strings.TrimSpace(manifestNode.Get("workflow", "model").Str())
	if wfModel == "" {
		wfModel = "gitflow"
	}
	trunk := strings.TrimSpace(opts.Trunk)
	if trunk == "" {
		trunk = strings.TrimSpace(manifestNode.Get("workflow", "trunk").Str())
	}
	if trunk == "" {
		trunk = "master"
	}
	if err := config.ValidateTargetRef(trunk); err != nil {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("invalid trunk branch %q", trunk))
	}

	mergeMode := strings.TrimSpace(opts.MergeMode)
	if mergeMode == "" {
		mergeMode = strings.TrimSpace(manifestNode.Get("closeout", "mode").Str())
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

	existingCfg, err := config.LoadRepoConfig(repo.Root)
	if err != nil {
		return nil, err
	}

	removedSet := make(map[string]bool)
	if removeEntryPy {
		removedSet[".agents/skills/mdf/mdf_entry.py"] = true
	}

	a := &v3Analysis{
		Repo:                   repo,
		Probe:                  probe,
		WorkflowModel:          wfModel,
		ExistingCfg:            existingCfg,
		TrunkLandedIDs:         make(map[string]bool),
		InFlightIDs:            make(map[string]bool),
		UpdatedDocs:            make(map[string][]byte),
		Fragments:              make(map[string][]byte),
		RemoveMdfEntryPy:       removeEntryPy,
		RemovedSet:             removedSet,
		DocLostRemovedEvidence: make(map[string]bool),
		PreEvidenceTracks:      make(map[string][]string),
	}

	refs, err := listAllRefs(repo.Root, gitRunner)
	if err != nil {
		return nil, err
	}
	a.PreservedTags = refs.tags
	a.SupportBranches = refs.supportBranches

	if latest := strings.TrimSpace(manifestNode.Get("versioning", "latest_release").Str()); latest != "" {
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

	isSupportBranch := strings.HasPrefix(probe.Branch, "support/")
	var trunkRef, developRef, planningRef branchRefOIDs
	if !isSupportBranch {
		trunkRef = resolveBranchRef(refs, trunk, &a.Warnings)
		if trunkRef.primary == "" && probe.HeadOID != "" {
			trunkRef.primary = probe.HeadOID
			trunkRef.all = []string{probe.HeadOID}
			a.Warnings = append(a.Warnings, fmt.Sprintf("trunk ref %q not found in local/origin refs; falling back to HEAD", trunk))
		}
		developRef = resolveBranchRef(refs, "develop", &a.Warnings)
		planningRef = resolveBranchRef(refs, "planning", &a.Warnings)
	}

	// Warn about unknown files under .agents/skills/mdf/ (never delete them).
	var unknownThin []string
	probe.W.ForEachPrefix(".agents/skills/mdf", func(p string, _ gitprobe.TreeEntry) {
		if p == ".agents/skills/mdf/mdf_entry.py" || scope.IsManagedThinEntryPath(p) {
			return
		}
		unknownThin = append(unknownThin, p)
	})
	sort.Strings(unknownThin)
	a.UnknownThinEntries = unknownThin
	for _, p := range unknownThin {
		a.Warnings = append(a.Warnings, fmt.Sprintf("custom file under .agents/skills/mdf/ will NOT be deleted automatically: %s", p))
	}

	// Construct single-source candidate tree excluding actual removedSet entries.
	candEntries := probe.W.Entries()
	for p := range removedSet {
		delete(candEntries, p)
	}
	candTree := gitprobe.NewTreeView(candEntries)
	candDirs := buildDirSet(candTree)

	// Warn if --unpinned keeps an existing SKILL.md still referencing mdf_entry.py.
	if opts.Unpinned {
		if e, ok := candTree.Get(".agents/skills/mdf/SKILL.md"); ok && factindex.IsRegularMode(e.Mode) {
			if rawSkill, rErr := readRegularRepoFile(repo.Root, ".agents/skills/mdf/SKILL.md", false); rErr == nil && strings.Contains(string(rawSkill), "mdf_entry.py") {
				a.Warnings = append(a.Warnings, ".agents/skills/mdf/SKILL.md still references mdf_entry.py under --unpinned; upgrade thin entry to refresh it")
			}
		}
	}

	// 5. Inspect fact docs for tracks: injection, generated.generator disclosure, and docs/README.md connectivity.
	factRoots := computeFactRoots(repo.Root, candTree, candDirs)
	factDocPaths := collectFactDocs(candTree, factRoots)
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
		fmNode, pErr := config.ParseYAML(fmRaw)
		if pErr != nil {
			continue
		}
		if gen := strings.TrimSpace(fmNode.Get("generated", "generator").Str()); gen != "" {
			a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("generated.generator (%s: %s)", docPath, gen))
		}
		evNode := fmNode.Get("evidence")
		genNode := fmNode.Get("generated")
		if evNode == nil && genNode == nil {
			continue
		}
		var candPaths []string
		widened := false
		if evNode != nil && evNode.Kind() == config.YAMLSeq {
			for _, item := range evNode.Items() {
				if item.Kind() == config.YAMLScalar && item.Str() != "" {
					candPaths = append(candPaths, item.Str())
					continue
				}
				if item.Kind() == config.YAMLMap {
					if p := strings.TrimSpace(item.Get("path").Str()); p != "" {
						candPaths = append(candPaths, p)
					}
					if item.Get("region") != nil || item.Get("keys") != nil {
						widened = true
					}
				}
			}
		}
		if genNode != nil {
			if src := strings.TrimSpace(genNode.Get("source").Str()); src != "" {
				candPaths = append(candPaths, src)
			}
		}

		baseTracks := make([]string, 0, len(candPaths))
		seenBase := make(map[string]struct{})
		validTracks := make([]string, 0, len(candPaths))
		seenTrack := make(map[string]struct{})
		skippedRemoved := false
		for _, cp := range candPaths {
			norm, nErr := config.NormalizeRepoPath(cp)
			if nErr != nil || norm == "." {
				continue
			}
			if e, ok := probe.W.Get(norm); ok && factindex.IsRegularMode(e.Mode) {
				if _, dup := seenBase[norm]; !dup {
					seenBase[norm] = struct{}{}
					baseTracks = append(baseTracks, norm)
				}
			}
			if removedSet[norm] {
				skippedRemoved = true
				a.Warnings = append(a.Warnings, fmt.Sprintf("%s: skipped removed legacy entry %s from tracks", docPath, norm))
				continue
			}
			if e, ok := candTree.Get(norm); ok && factindex.IsRegularMode(e.Mode) {
				if _, dup := seenTrack[norm]; !dup {
					seenTrack[norm] = struct{}{}
					validTracks = append(validTracks, norm)
				}
			}
		}
		if len(baseTracks) > 0 {
			a.PreEvidenceTracks[docPath] = baseTracks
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
			if skippedRemoved && len(baseTracks) > 0 {
				a.DocLostRemovedEvidence[docPath] = true
			}
			a.PrecisionWidened = append(a.PrecisionWidened, PrecisionWidenedItem{
				Path:   docPath,
				Reason: "all v3 evidence paths are missing or removed; skipped tracks injection to avoid empty tracks",
			})
			a.Warnings = append(a.Warnings, fmt.Sprintf("%s: all v3 evidence paths are missing or removed; skipped tracks injection", docPath))
		}
	}

	// 6. Map manifest.yaml + modules.yaml -> v4 config.RepoConfig.
	cfg, err := buildV4Config(repo.Root, manifestNode, trunk, mergeMode, factRoots, factDocPaths, docTrackedFiles, candTree, candDirs, a)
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

	// 9. Load v3 artifacts. On support/* branches, read strictly from the current working tree
	// so future trunk/develop/planning commits never leak into the maintenance line.
	var trunkFiles, developFiles, planningFiles map[string][]byte
	if isSupportBranch {
		trunkFiles = make(map[string][]byte)
		overlayWorkingTreeV3Files(repo.Root, probe.W, trunkFiles)
	} else {
		trunkFiles, err = loadV3TreeFiles(repo.Root, trunkRef.all, gitRunner)
		if err != nil {
			return nil, err
		}
		if probe.Branch == trunk {
			overlayWorkingTreeV3Files(repo.Root, probe.W, trunkFiles)
		}
		developFiles, err = loadV3TreeFiles(repo.Root, developRef.all, gitRunner)
		if err != nil {
			return nil, err
		}
		planningFiles, err = loadV3TreeFiles(repo.Root, planningRef.all, gitRunner)
		if err != nil {
			return nil, err
		}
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

func stripTrailingGlobs(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsRune(s, '\x00') || strings.ContainsRune(s, '\\') {
		return "", errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("invalid v3 path pattern %q", raw))
	}
	if strings.HasPrefix(s, "/") || (len(s) >= 2 && s[1] == ':' && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z'))) {
		return "", errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("v3 path pattern %q must be repository-relative", raw))
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." {
			return "", errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("v3 path pattern %q escapes repository root", raw))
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
			return trimmed, nil
		}
	}
}

func validateAndStripGlob(raw string) (prefix string, hadMidGlob bool, err error) {
	trimmed, err := stripTrailingGlobs(raw)
	if err != nil {
		return "", false, err
	}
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

func resolveSourcesetPrefixes(raw string, tree gitprobe.TreeView, dirs map[string]struct{}) (prefixes []string, hadMidGlob bool, err error) {
	trimmed, err := stripTrailingGlobs(raw)
	if err != nil {
		return nil, false, err
	}
	if trimmed == "" {
		trimmed = "."
	}
	if !strings.ContainsAny(trimmed, "*?") {
		norm, nErr := config.NormalizeRepoPath(trimmed)
		if nErr != nil {
			return nil, false, nErr
		}
		if refExists(norm, tree, dirs) {
			return []string{norm}, false, nil
		}
		if !strings.ContainsRune(trimmed, '[') {
			return nil, false, nil
		}
	}

	// Expand mid-segment glob pattern strictly against existing directories/regular files in candTree.
	cleanPat := path.Clean(trimmed)
	patSegs := strings.Split(cleanPat, "/")
	matchSegs := func(candidate string) bool {
		segs := strings.Split(candidate, "/")
		if len(segs) != len(patSegs) {
			return false
		}
		for i, ps := range patSegs {
			ok, mErr := path.Match(ps, segs[i])
			if mErr != nil || !ok {
				return false
			}
		}
		return true
	}
	var matched []string
	for d := range dirs {
		if matchSegs(d) {
			matched = append(matched, d)
		}
	}
	tree.ForEachPrefix(".", func(p string, e gitprobe.TreeEntry) {
		if factindex.IsRegularMode(e.Mode) && matchSegs(p) {
			matched = append(matched, p)
		}
	})
	return config.CollapseModulePaths(matched), true, nil
}

func buildV4Config(
	repoRoot string,
	manifest *config.YAMLNode,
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
	if a.ExistingCfg.Present {
		cfg.FeishuSpaceURI = a.ExistingCfg.FeishuSpaceURI
		if len(a.ExistingCfg.DisposableIgnored) > 0 {
			cfg.DisposableIgnored = append([]string(nil), a.ExistingCfg.DisposableIgnored...)
		}
	}

	// source_roots from implementation_roots.
	var srcRoots []string
	for _, rawRoot := range manifest.Get("implementation_roots").StrSlice() {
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
		if p := strings.TrimSpace(manifest.Get("rules", key).Str()); p != "" {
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
	if manifest.Get("hooks") != nil {
		a.UnmappedItems = append(a.UnmappedItems, "manifest.hooks")
	}
	if manifest.Get("fast_lane") != nil {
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
	modRoot, err := config.ParseYAML(modRaw)
	if err != nil {
		return config.RepoConfig{}, err
	}
	if modRoot.Kind() != config.YAMLMap {
		return config.RepoConfig{}, errcode.New(errcode.ErrConfigInvalid, ".mdf/modules.yaml root must be a YAML mapping")
	}

	// Top-level verification overrides.
	overrideLint := strings.TrimSpace(modRoot.Get("verification", "lint").Str())
	overrideBuild := strings.TrimSpace(modRoot.Get("verification", "build").Str())
	overrideSmoke := strings.TrimSpace(modRoot.Get("verification", "smoke").Str())

	modsNode := modRoot.Get("modules")
	if modsNode == nil || modsNode.Kind() != config.YAMLMap {
		return cfg, nil
	}

	// Resolve every module's sourceset strictly against candTree (zero LCP guessing).
	type rawModInfo struct {
		name     string
		node     *config.YAMLNode
		rawSets  []string
		prefixes []string
	}
	modInfos := make([]rawModInfo, 0, len(modsNode.Keys()))
	for _, name := range modsNode.Keys() {
		mn := modsNode.Get(name)
		if mn == nil || mn.Kind() != config.YAMLMap {
			return config.RepoConfig{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("module %q in .mdf/modules.yaml must be a mapping", name))
		}
		rawSets := mn.Get("sourceset").StrSlice()
		if len(rawSets) == 0 {
			return config.RepoConfig{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("module %q in .mdf/modules.yaml must declare non-empty sourceset", name))
		}
		var prefixes []string
		for _, rs := range rawSets {
			resolved, mid, rErr := resolveSourcesetPrefixes(rs, tree, dirs)
			if rErr != nil {
				return config.RepoConfig{}, rErr
			}
			if mid {
				a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("modules.%s.sourceset mid-glob expanded (future matching directories must be added to paths): %s", name, rs))
			}
			if len(resolved) == 0 {
				a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("modules.%s.sourceset unmatched: %s", name, rs))
				a.Warnings = append(a.Warnings, fmt.Sprintf("module %q sourceset %q matched no existing path; skipped", name, rs))
				continue
			}
			prefixes = append(prefixes, resolved...)
		}
		collapsed := config.CollapseModulePaths(prefixes)
		if len(collapsed) == 0 {
			return config.RepoConfig{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("module %q has no existing sourceset paths on disk", name))
		}
		modInfos = append(modInfos, rawModInfo{name: name, node: mn, rawSets: rawSets, prefixes: collapsed})
	}

	// Determine system_boundary fallback fact doc.
	boundaryFallback := ""
	if bp := strings.TrimSpace(manifest.Get("baselines", "system_boundary", "path").Str()); bp != "" {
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
		var modPaths []string
		if len(mi.prefixes) > 1 {
			modPaths = mi.prefixes
		}

		// lint + build -> lint_cmd.
		lintCmd := strings.TrimSpace(mn.Get("lint").Str())
		if overrideLint != "" {
			lintCmd = overrideLint
		}
		buildCmd := strings.TrimSpace(mn.Get("build").Str())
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
		smokeCmd := strings.TrimSpace(mn.Get("smoke", "command").Str())
		if overrideSmoke != "" {
			smokeCmd = overrideSmoke
		}
		if smokeCmd == "" || smokeCmd == "true" {
			qCmd := strings.TrimSpace(mn.Get("quick", "command").Str())
			if qCmd != "" && qCmd != "true" {
				smokeCmd = qCmd
			}
		}
		if smokeCmd == "true" {
			smokeCmd = ""
		}

		// release command difference disclosure.
		relCmd := strings.TrimSpace(mn.Get("release", "command").Str())
		if relCmd != "" && relCmd != "true" && relCmd != smokeCmd {
			a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("modules.%s.release.command: %s", mi.name, relCmd))
		}

		// coverage_min & branches disclosure.
		covMin := 0.0
		if v, ok := mn.Get("smoke", "coverage", "targets", "lines").FloatVal(); ok {
			covMin = v
		}
		if mn.Get("smoke", "coverage", "targets", "branches") != nil {
			a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("modules.%s.smoke.coverage.targets.branches", mi.name))
		}

		// Unmapped module keys.
		if mn.Get("size_limits") != nil {
			a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("modules.%s.size_limits", mi.name))
		}
		if ig := mn.Get("ignore"); ig != nil && ig.Kind() == config.YAMLSeq && len(ig.Items()) > 0 {
			a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("modules.%s.ignore (%d rules)", mi.name, len(ig.Items())))
		}
		if named := mn.Get("named").StrSlice(); len(named) > 0 {
			a.UnmappedItems = append(a.UnmappedItems, fmt.Sprintf("modules.%s.named: %s", mi.name, strings.Join(named, ",")))
		}

		// contracts -> repo-level cfg.Contracts (converged to existing tree prefixes).
		for _, rawC := range mn.Get("contracts").StrSlice() {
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
		rawExtras := append(mn.Get("extra_inputs").StrSlice(), mn.Get("smoke", "extra_inputs").StrSlice()...)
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
			Paths:       modPaths,
			DependsOn:   mn.Get("depends_on").StrSlice(),
			ExtraInputs: dedupeSortedStrings(extraInputs),
			TestCmd:     smokeCmd,
			LintCmd:     strings.Join(lintParts, " && "),
			CoverageMin: covMin,
			Parallel:    mn.Get("smoke", "parallel").BoolVal(),
		}

		// Module fact doc association (guarantee no undocumented_module finding).
		if !hasConventionalModuleDocs(mi.name, tree) {
			var assoc []string
			for _, d := range factDocPaths {
				for _, tp := range docTrackedFiles[d] {
					if scope.MatchesAnyPrefix(tp, mc.EffectivePaths()) {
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
// strictly using read-only --no-optional-locks plumbing via gitprobe.
func loadV3TreeFiles(repoRoot string, oids []string, gitRunner gitprobe.GitRunner) (map[string][]byte, error) {
	files := make(map[string][]byte)
	for _, oid := range oids {
		if oid == "" {
			continue
		}
		tree, err := gitprobe.LoadCommitTree(gitRunner, repoRoot, oid, "docs/proposals", "docs/bugs", "docs/JOTS.md", "changes/unreleased")
		if err != nil {
			return nil, err
		}
		var (
			paths   []string
			blobIDs []string
		)
		tree.ForEachPrefix(".", func(p string, e gitprobe.TreeEntry) {
			if !factindex.IsRegularMode(e.Mode) {
				return
			}
			if _, exists := files[p]; exists {
				return
			}
			paths = append(paths, p)
			blobIDs = append(blobIDs, e.OID)
		})
		if len(blobIDs) == 0 {
			continue
		}
		blobs, err := gitprobe.ReadBlobsBatch(gitRunner, repoRoot, blobIDs)
		if err != nil {
			return nil, err
		}
		for i, p := range paths {
			if data, ok := blobs[blobIDs[i]]; ok {
				files[p] = data
			}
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
			if fm, err := config.ParseYAML(fmRaw); err == nil {
				for _, propID := range fm.Get("proposals").StrSlice() {
					a.InFlightIDs[propID] = true
				}
				for _, bugID := range append(fm.Get("fixed").StrSlice(), fm.Get("closed").StrSlice()...) {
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
		fm, err := config.ParseYAML(fmRaw)
		if err != nil {
			return errcode.Wrap(errcode.ErrConfigInvalid, fmt.Sprintf("parse %s frontmatter", p), err)
		}
		rn := fm.Get("release_notes")
		if rn == nil || (rn.Kind() == config.YAMLScalar && (rn.Str() == "" || strings.EqualFold(rn.Str(), "none"))) {
			continue
		}
		if rn.Kind() != config.YAMLMap {
			continue
		}
		breaking := fm.Get("breaking").BoolVal()
		var issues []string
		issues = append(issues, fm.Get("proposals").StrSlice()...)
		issues = append(issues, fm.Get("fixed").StrSlice()...)
		issues = append(issues, fm.Get("closed").StrSlice()...)

		type catEntry struct {
			cat       string
			summaries []string
		}
		var cats []catEntry
		for _, k := range rn.Keys() {
			summaries := rn.Get(k).StrSlice()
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

type v3DocMeta struct {
	id        string
	status    string
	milestone string
	title     string
	dependsOn []string
	body      string
}

func parseV3DocMeta(relPath string, data []byte) v3DocMeta {
	fmRaw, body, hasFM, _, _ := splitFrontmatter(data)
	meta := v3DocMeta{id: strings.TrimSuffix(path.Base(relPath), ".md")}
	if hasFM {
		if fm, err := config.ParseYAML(fmRaw); err == nil {
			if v := strings.TrimSpace(fm.Get("id").Str()); v != "" {
				meta.id = v
			}
			meta.status = strings.ToLower(strings.TrimSpace(fm.Get("status").Str()))
			if mn := fm.Get("milestone"); mn != nil && mn.Kind() == config.YAMLScalar {
				if mv := strings.TrimSpace(mn.Str()); mv != "" && !strings.EqualFold(mv, "null") && mv != "~" {
					meta.milestone = mv
				}
			}
			meta.dependsOn = fm.Get("depends_on").StrSlice()
		}
	}
	meta.title = extractMarkdownHeading(body, meta.id)
	meta.body = strings.TrimSpace(string(body))
	return meta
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

// resolveV3DocEntry handles shared planning_only, archive/, and trunk/develop metadata resolution
// for v3 proposals and bugs. Returns keep=false when already classified into PlanningOnly/ArchivedRetained.
func resolveV3DocEntry(
	kind, label, archivePrefix, p string,
	trunkFiles, developFiles, planningFiles map[string][]byte,
	a *v3Analysis,
) (base, trunk, dev v3DocMeta, onTrunk, onDev, keep bool) {
	tData, onTrunk := trunkFiles[p]
	dData, onDev := developFiles[p]
	pData, onPlan := planningFiles[p]

	if !onTrunk && !onDev && onPlan {
		pm := parseV3DocMeta(p, pData)
		a.PlanningOnly = append(a.PlanningOnly, SourceRef{
			Kind:   kind,
			ID:     pm.id,
			Path:   p,
			Status: pm.status,
			Title:  pm.title,
			Reason: "exists only on planning branch (not landed to trunk or develop)",
		})
		a.Warnings = append(a.Warnings, fmt.Sprintf("planning_only: %s %s (%s) exists only on planning branch; not auto-imported", label, pm.id, p))
		return v3DocMeta{}, v3DocMeta{}, v3DocMeta{}, false, false, false
	}
	if strings.HasPrefix(p, archivePrefix) {
		raw := tData
		if !onTrunk {
			raw = dData
		}
		am := parseV3DocMeta(p, raw)
		a.ArchivedRetained = append(a.ArchivedRetained, SourceRef{Kind: kind, ID: am.id, Path: p, Status: am.status, Title: am.title})
		return v3DocMeta{}, v3DocMeta{}, v3DocMeta{}, false, false, false
	}
	if onTrunk {
		trunk = parseV3DocMeta(p, tData)
	}
	if onDev {
		dev = parseV3DocMeta(p, dData)
	}
	base = trunk
	if !onTrunk {
		base = dev
	}
	return base, trunk, dev, onTrunk, onDev, true
}

func classifyProposals(trunkFiles, developFiles, planningFiles map[string][]byte, a *v3Analysis) {
	type proposalInfo struct {
		id           string
		status       string
		milestone    string
		satisfied    bool
		active       bool
		planningOnly bool
		reason       string
	}
	proposalByID := make(map[string]proposalInfo)
	milestoneMembers := make(map[string][]string)
	registerProposal := func(info proposalInfo) {
		if info.id == "" {
			return
		}
		if prev, exists := proposalByID[info.id]; exists {
			// Prefer trunk/satisfied/active classification over archive/planning duplicates.
			if prev.satisfied && !info.satisfied {
				return
			}
			if prev.active && !info.active && !info.satisfied {
				return
			}
			if info.milestone == "" {
				info.milestone = prev.milestone
			}
		}
		proposalByID[info.id] = info
		if info.milestone != "" {
			milestoneMembers[info.milestone] = append(milestoneMembers[info.milestone], info.id)
		}
	}

	paths := collectUnionPaths("docs/proposals/", trunkFiles, developFiles, planningFiles)
	for _, p := range paths {
		cur, trunk, dev, onTrunk, onDev, keep := resolveV3DocEntry("prp", "proposal", "docs/proposals/archive/", p, trunkFiles, developFiles, planningFiles, a)
		if !keep {
			tData, inTrunk := trunkFiles[p]
			dData, inDev := developFiles[p]
			if !inTrunk && !inDev {
				if pData, ok := planningFiles[p]; ok {
					pm := parseV3DocMeta(p, pData)
					registerProposal(proposalInfo{
						id:           pm.id,
						status:       pm.status,
						milestone:    pm.milestone,
						planningOnly: true,
						reason:       "planning_only",
					})
				}
			} else if strings.HasPrefix(p, "docs/proposals/archive/") {
				raw := tData
				if !inTrunk {
					raw = dData
				}
				am := parseV3DocMeta(p, raw)
				satisfied := inTrunk && am.status == "released"
				if satisfied {
					a.TrunkLandedIDs[am.id] = true
				}
				reason := am.status
				if satisfied {
					reason = fmt.Sprintf("released on `%s`", a.TargetCfg.Trunk)
				}
				registerProposal(proposalInfo{
					id:        am.id,
					status:    am.status,
					milestone: am.milestone,
					satisfied: satisfied,
					reason:    reason,
				})
			}
			continue
		}
		if onTrunk {
			switch trunk.status {
			case "released":
				a.TrunkLandedIDs[trunk.id] = true
				a.ArchivedRetained = append(a.ArchivedRetained, SourceRef{Kind: "prp", ID: trunk.id, Path: p, Status: trunk.status, Title: trunk.title})
				registerProposal(proposalInfo{
					id:        trunk.id,
					status:    trunk.status,
					milestone: trunk.milestone,
					satisfied: true,
					reason:    fmt.Sprintf("released on `%s`", a.TargetCfg.Trunk),
				})
				continue
			case "rejected", "replaced":
				a.ArchivedRetained = append(a.ArchivedRetained, SourceRef{Kind: "prp", ID: trunk.id, Path: p, Status: trunk.status, Title: trunk.title})
				registerProposal(proposalInfo{
					id:        trunk.id,
					status:    trunk.status,
					milestone: trunk.milestone,
					reason:    trunk.status,
				})
				continue
			case "implemented":
				a.TrunkLandedIDs[trunk.id] = true
				a.TrunkLanded = append(a.TrunkLanded, SourceRef{Kind: "prp", ID: trunk.id, Path: p, Status: trunk.status, Title: trunk.title})
				registerProposal(proposalInfo{
					id:        trunk.id,
					status:    trunk.status,
					milestone: trunk.milestone,
					satisfied: true,
					reason:    fmt.Sprintf("landed on `%s`", a.TargetCfg.Trunk),
				})
				continue
			}
		}

		// Gitflow in-flight detection: implemented on develop (or referenced by develop-only CHANGE.md) but NOT implemented on trunk.
		if (onDev && dev.status == "implemented") || a.InFlightIDs[cur.id] {
			if onDev {
				cur = dev
			}
			a.InFlightIDs[cur.id] = true
			a.DevelopInFlight = append(a.DevelopInFlight, SourceRef{
				Kind:   "prp",
				ID:     cur.id,
				Path:   p,
				Status: "implemented_on_develop",
				Title:  cur.title,
				Reason: "implemented on develop but not landed on trunk; imported as open [FINAL] in_progress",
			})
			a.ActiveItems = append(a.ActiveItems, activeSourceItem{
				SourceKind: "prp",
				SourceID:   cur.id,
				SourcePath: p,
				Title:      cur.title,
				PrefixKind: workitem.PrefixFINAL,
				ForgeKind:  forge.KindPRP,
				WantStatus: forge.StatusInProgress,
				DependsOn:  cur.dependsOn,
				RawBody:    cur.body,
				InFlight:   true,
			})
			registerProposal(proposalInfo{
				id:        cur.id,
				status:    cur.status,
				milestone: cur.milestone,
				active:    true,
			})
			continue
		}

		prefix := workitem.PrefixRFC
		rfcVer := 1
		if cur.status == "ready" {
			prefix = workitem.PrefixFINAL
			rfcVer = 0
		}
		a.ActiveItems = append(a.ActiveItems, activeSourceItem{
			SourceKind: "prp",
			SourceID:   cur.id,
			SourcePath: p,
			Title:      cur.title,
			PrefixKind: prefix,
			RFCVersion: rfcVer,
			ForgeKind:  forge.KindPRP,
			WantStatus: forge.StatusBacklog,
			DependsOn:  cur.dependsOn,
			RawBody:    cur.body,
		})
		registerProposal(proposalInfo{
			id:        cur.id,
			status:    cur.status,
			milestone: cur.milestone,
			active:    true,
		})
	}

	// Expand direct depends_on references and milestone groups into deterministic DependencyPlan entries.
	for ms, members := range milestoneMembers {
		milestoneMembers[ms] = dedupeSortedStrings(members)
	}
	resolveProposalInfo := func(rawRef, viaGroup string, info proposalInfo) DependencyPlan {
		dp := DependencyPlan{
			RawRef:         rawRef,
			ViaGroup:       viaGroup,
			TargetSourceID: info.id,
		}
		switch {
		case info.satisfied:
			dp.Status = "satisfied"
			dp.Reason = info.reason
		case info.active:
			dp.Status = "pending_sync"
		case info.planningOnly:
			dp.Status = "unresolved"
			dp.Reason = "planning_only"
		case info.status == "rejected" || info.status == "replaced":
			dp.Status = "unresolved"
			dp.Reason = info.status
		default:
			dp.Status = "unresolved"
			dp.Reason = "unresolved"
		}
		return dp
	}
	for i := range a.ActiveItems {
		item := &a.ActiveItems[i]
		if item.SourceKind != "prp" || len(item.DependsOn) == 0 {
			continue
		}
		type depKey struct {
			rawRef, viaGroup, target, status string
		}
		seen := make(map[depKey]bool)
		addPlan := func(dp DependencyPlan) {
			k := depKey{dp.RawRef, dp.ViaGroup, dp.TargetSourceID, dp.Status}
			if seen[k] {
				return
			}
			seen[k] = true
			item.Dependencies = append(item.Dependencies, dp)
		}
		for _, raw := range item.DependsOn {
			ref := strings.TrimSpace(raw)
			if ref == "" {
				continue
			}
			if ref == item.SourceID {
				addPlan(DependencyPlan{RawRef: ref, Status: "unresolved", Reason: "self_reference"})
				continue
			}
			if info, ok := proposalByID[ref]; ok {
				addPlan(resolveProposalInfo(ref, "", info))
				continue
			}
			if members, ok := milestoneMembers[ref]; ok {
				var nonSelf []string
				skippedTerminal := 0
				for _, mid := range members {
					if mid == item.SourceID {
						continue
					}
					info := proposalByID[mid]
					// Per v3 object-contract.md, rejected/replaced members do not block a milestone group;
					// direct depends_on references still report them as unresolved.
					if !info.satisfied && !info.active && !info.planningOnly && (info.status == "rejected" || info.status == "replaced") {
						skippedTerminal++
						continue
					}
					nonSelf = append(nonSelf, mid)
				}
				if len(nonSelf) == 0 {
					if skippedTerminal > 0 {
						addPlan(DependencyPlan{RawRef: ref, ViaGroup: ref, Status: "satisfied", Reason: "no deliverable members (only rejected/replaced)"})
					} else {
						addPlan(DependencyPlan{RawRef: ref, ViaGroup: ref, Status: "unresolved", Reason: "empty_group"})
					}
					continue
				}
				for _, mid := range nonSelf {
					addPlan(resolveProposalInfo(ref, ref, proposalByID[mid]))
				}
				continue
			}
			addPlan(DependencyPlan{RawRef: ref, Status: "unresolved", Reason: "not_found"})
		}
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

func normalizeTestFilePath(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	if s == "" {
		return ""
	}
	clean := path.Clean(strings.TrimPrefix(s, "./"))
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return ""
	}
	return clean
}

func readGoModulePathFromMaps(maps ...map[string][]byte) string {
	for _, m := range maps {
		data, ok := m["go.mod"]
		if !ok {
			continue
		}
		for _, raw := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
			line := strings.TrimSpace(raw)
			if idx := strings.Index(line, "//"); idx >= 0 {
				line = strings.TrimSpace(line[:idx])
			}
			if strings.HasPrefix(line, "module ") {
				mod := strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "module ")), `"`)
				if mod != "" {
					return mod
				}
			}
		}
	}
	return ""
}

func isSameGoDirQualified(dir, tid string) bool {
	if dir == "" || dir == "." {
		return false
	}
	if left, right, ok := strings.Cut(tid, "::"); ok && right != "" {
		return !strings.ContainsAny(left, " \t") && strings.HasSuffix(left, "/"+dir)
	}
	limit := len(tid)
	if br := strings.IndexByte(tid, '['); br >= 0 {
		limit = br
	}
	if dot := strings.LastIndexByte(tid[:limit], '.'); dot > 0 && dot+1 < len(tid) {
		left, right := tid[:dot], tid[dot+1:]
		return !strings.ContainsAny(left, " \t") && !strings.ContainsAny(right, " \t/") && strings.HasSuffix(left, "/"+dir)
	}
	return false
}

func qualifyTestID(normFile, tid, goModPath string) string {
	if normFile == "" {
		return tid
	}
	if tid == normFile || strings.HasPrefix(tid, normFile+"::") {
		return tid
	}
	if strings.HasSuffix(strings.ToLower(normFile), ".go") {
		dir := strings.Trim(path.Dir(normFile), "/")
		if dir != "" && dir != "." && strings.HasPrefix(tid, dir+"::") {
			return tid
		}
		if goModPath != "" {
			pkgImport := goModPath
			if dir != "" && dir != "." {
				pkgImport = goModPath + "/" + dir
			}
			if (strings.HasPrefix(tid, pkgImport+"::") && len(tid) > len(pkgImport)+2) ||
				(strings.HasPrefix(tid, pkgImport+".") && len(tid) > len(pkgImport)+1) {
				return tid
			}
		} else if isSameGoDirQualified(dir, tid) {
			return tid
		}
	}
	return normFile + "::" + tid
}

func classifyBugs(trunkFiles, developFiles, planningFiles map[string][]byte, a *v3Analysis) {
	paths := collectUnionPaths("docs/bugs/", trunkFiles, developFiles, planningFiles)
	for _, p := range paths {
		cur, trunk, dev, onTrunk, onDev, keep := resolveV3DocEntry("bug", "bug", "docs/bugs/archive/", p, trunkFiles, developFiles, planningFiles, a)
		if !keep {
			continue
		}
		if onTrunk && (trunk.status == "closed" || trunk.status == "rejected") {
			a.ArchivedRetained = append(a.ArchivedRetained, SourceRef{Kind: "bug", ID: trunk.id, Path: p, Status: trunk.status, Title: trunk.title})
			continue
		}

		wantStatus := forge.StatusBacklog
		inFlight := false
		if (onDev && dev.status == "fixed") || cur.status == "fixed" || a.InFlightIDs[cur.id] {
			wantStatus = forge.StatusInProgress
			if onDev && dev.status == "fixed" && trunk.status != "fixed" {
				inFlight = true
				cur.body = dev.body
				cur.title = dev.title
				a.InFlightIDs[cur.id] = true
				a.DevelopInFlight = append(a.DevelopInFlight, SourceRef{
					Kind:   "bug",
					ID:     cur.id,
					Path:   p,
					Status: "fixed_on_develop",
					Title:  cur.title,
					Reason: "fixed on develop but not closed on trunk; imported as open [Bug] in_progress",
				})
			}
		}

		goModPath := readGoModulePathFromMaps(trunkFiles, developFiles, planningFiles)
		if inFlight {
			goModPath = readGoModulePathFromMaps(developFiles, trunkFiles, planningFiles)
		}

		links := parseMdfTestLinks(cur.body)
		var specs []workitem.RegressionSpec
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
				qualified := qualifyTestID(normalizeTestFilePath(lnk.File), tid, goModPath)
				sp := workitem.RegressionSpec{Module: mod, Test: qualified}
				if _, err := workitem.ParseSingleRegressionSpec(workitem.FormatRegressionSpec(sp)); err == nil {
					specs = append(specs, sp)
				}
			case "removed":
				rbt := RemovedBugTest{
					BugID:  cur.id,
					Module: mod,
					File:   strings.TrimSpace(lnk.File),
					TestID: tid,
					Suites: lnk.Suites,
				}
				removed = append(removed, rbt)
				a.RemovedBugTests = append(a.RemovedBugTests, rbt)
				a.Warnings = append(a.Warnings, fmt.Sprintf("bug %s has temporarily removed test %s:%s (suites=%s); restore before closing", cur.id, mod, tid, strings.Join(lnk.Suites, ",")))
			}
		}

		merged := workitem.MergeRegressionSpecs(specs)
		regLines := make([]string, 0, len(merged))
		for _, sp := range merged {
			regLines = append(regLines, workitem.FormatRegressionSpec(sp))
		}

		a.ActiveItems = append(a.ActiveItems, activeSourceItem{
			SourceKind: "bug",
			SourceID:   cur.id,
			SourcePath: p,
			Title:      cur.title,
			PrefixKind: workitem.PrefixBug,
			ForgeKind:  forge.KindBug,
			WantStatus: wantStatus,
			RawBody:    cur.body,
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
	in = slices.DeleteFunc(in, func(s string) bool { return s == "" })
	if len(in) == 0 {
		return nil
	}
	slices.Sort(in)
	return slices.Compact(in)
}
