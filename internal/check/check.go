package check

import (
	"fmt"
	"path"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/no7mks/mdf/internal/changelog"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

// Mode controls whether check inspects only the current branch scope or the full repository.
type Mode string

const (
	ModeBranch Mode = "branch"
	ModeFull   Mode = "full"
)

// Rule identifies one of the 7 deterministic static check invariants.
type Rule string

const (
	RuleConfigRefMissing   Rule = "config.missing_ref"
	RuleDeadLink           Rule = "dead_link"
	RuleChangelogFormat    Rule = "changelog.invalid"
	RuleUnownedSource      Rule = "unowned_source"
	RuleUndocumentedModule Rule = "undocumented_module"
	RuleTracksEmpty        Rule = "tracks.empty"
	RuleOrphanFactDoc      Rule = "orphan_fact_doc"
)

// Finding describes a single deterministic check violation.
type Finding struct {
	Rule    Rule   `json:"rule"`
	Path    string `json:"path"`
	Line    int    `json:"line,omitempty"`
	Message string `json:"message"`
}

// Report summarizes a check execution and its deterministic findings.
type Report struct {
	Mode              Mode      `json:"mode"`
	EmptyScope        bool      `json:"empty_scope"`
	FactDocsCount     int       `json:"fact_docs_count"`
	OrdinaryDocsCount int       `json:"ordinary_docs_count"`
	ModulesCount      int       `json:"modules_count"`
	SourcesCount      int       `json:"sources_count"`
	Findings          []Finding `json:"findings"`
}

// Input provides native TreeViews and read-only blob access to the check engine.
type Input struct {
	Mode         Mode
	Config       config.RepoConfig
	BaseConfig   *config.RepoConfig
	BaseTree     gitprobe.TreeView
	TargetTree   gitprobe.TreeView
	TargetIndex  *factindex.Index
	OutTreeIndex **factindex.Index
	CheckScope   scope.CheckScope
	ReadBlob     factindex.BlobReader
	ReadBaseBlob factindex.BlobReader
}

// Run executes deterministic static checks in ModeBranch or ModeFull without invoking git.
func Run(in Input) (Report, error) {
	thinFindings, err := checkSymmetricPinAndThinEntry(in)
	if err != nil {
		return Report{}, err
	}

	mode := in.Mode
	if mode == "" {
		mode = ModeBranch
	}

	if mode == ModeFull {
		return runFull(in, thinFindings)
	}
	return runBranch(in, thinFindings)
}

func runFull(in Input, thinFindings []Finding) (Report, error) {
	idx := in.TargetIndex
	if idx == nil {
		var err error
		idx, err = factindex.Build(in.Config, in.TargetTree, in.ReadBlob)
		if err != nil {
			return Report{}, err
		}
	}

	var findings []Finding
	findings = append(findings, thinFindings...)
	findings = append(findings, checkConfigRefs(in.Config, in.TargetTree, idx.DirSet, nil)...)
	for _, src := range idx.UnownedSources {
		findings = append(findings, Finding{
			Rule:    RuleUnownedSource,
			Path:    src,
			Message: "behavioral source under source_roots is not owned by any declared module",
		})
	}
	for _, mod := range idx.UndocumentedModules {
		findings = append(findings, Finding{
			Rule:    RuleUndocumentedModule,
			Path:    in.Config.Modules[mod].Path,
			Message: fmt.Sprintf("module %q has 0 associated fact docs (add docs or set docs: none)", mod),
		})
	}
	for _, dl := range idx.DeadLinks {
		findings = append(findings, Finding{
			Rule:    RuleDeadLink,
			Path:    dl.DocPath,
			Line:    dl.Line,
			Message: fmt.Sprintf("broken link %q: %s", dl.Dest, dl.Reason),
		})
	}
	for _, et := range idx.EmptyTracks {
		msg := et.Reason
		if et.Pattern != "" {
			msg = fmt.Sprintf("tracks %q: %s", et.Pattern, et.Reason)
		}
		findings = append(findings, Finding{
			Rule:    RuleTracksEmpty,
			Path:    et.DocPath,
			Message: msg,
		})
	}
	for _, orph := range idx.OrphanFactDocs {
		findings = append(findings, Finding{
			Rule:    RuleOrphanFactDoc,
			Path:    orph,
			Message: "fact doc has no module/code/contract tracking or inbound navigation link",
		})
	}

	clFindings, err := checkChangelogFull(in.TargetTree, in.ReadBlob)
	if err != nil {
		return Report{}, err
	}
	findings = append(findings, clFindings...)

	return finalizeReport(Report{
		Mode:              ModeFull,
		EmptyScope:        false,
		FactDocsCount:     len(idx.FactDocs),
		OrdinaryDocsCount: len(idx.OrdinaryCheckDocs),
		ModulesCount:      len(in.Config.Modules),
		SourcesCount:      len(idx.SourceModule),
		Findings:          findings,
	})
}

func runBranch(in Input, thinFindings []Finding) (Report, error) {
	diffs := gitprobe.DiffTree(in.BaseTree, in.TargetTree)
	var deletedPaths []string
	changedSet := make(map[string]struct{}, len(diffs))
	deletedFileSet := make(map[string]struct{})
	deletedAncestorDirs := make(map[string]struct{})

	for _, d := range diffs {
		if d.FromExist && !d.ToExist {
			deletedPaths = append(deletedPaths, d.Path)
			deletedFileSet[d.Path] = struct{}{}
			// Stop strictly before "." / "" so deleting root files never records ".".
			dir := path.Dir(d.Path)
			for dir != "." && dir != "" && dir != "/" {
				if _, seen := deletedAncestorDirs[dir]; seen {
					break
				}
				deletedAncestorDirs[dir] = struct{}{}
				dir = path.Dir(dir)
			}
		} else if d.ToExist {
			changedSet[d.Path] = struct{}{}
		}
	}

	// Empty-scope fast path: 0 disk reads, 0ms silent pass (unless active thin-entry findings exist).
	if in.CheckScope.EmptyScope && len(deletedPaths) == 0 {
		if len(thinFindings) == 0 {
			return Report{
				Mode:         ModeBranch,
				EmptyScope:   true,
				ModulesCount: len(in.Config.Modules),
				Findings:     []Finding{},
			}, nil
		}
		return finalizeReport(Report{
			Mode:         ModeBranch,
			EmptyScope:   false,
			ModulesCount: len(in.Config.Modules),
			Findings:     thinFindings,
		})
	}

	// Single Pass-1 scan over TargetTree (reusing caller-supplied TargetIndex Pass-1 only,
	// so cross-module and root-navigation inbound scans still inspect unparsed FactDocs).
	var idx *factindex.Index
	if in.TargetIndex != nil {
		idx = in.TargetIndex.ShallowCloneTreeOnly(false)
	} else {
		idx = factindex.BuildTreeOnly(in.Config, in.TargetTree)
	}

	_, cfgChanged := changedSet[".mdf/config.yaml"]
	_, cfgDeleted := deletedFileSet[".mdf/config.yaml"]
	cfgTouched := cfgChanged || cfgDeleted

	var baseIdx *factindex.Index
	if cfgTouched && in.BaseConfig != nil && configFactDocMappingChanged(in.Config, *in.BaseConfig) {
		baseIdx = factindex.BuildTreeOnly(*in.BaseConfig, in.BaseTree)
	}

	affectedModules := computeAffectedModules(in.Config, in.BaseConfig, cfgTouched, baseIdx, changedSet, deletedPaths, idx)

	// Direct docs to fully check: changed/added checked Markdown + affected modules' FactDocs
	// + docs newly admitted into checked Markdown by a .mdf/config.yaml mapping change.
	directDocs := make(map[string]struct{})
	for p := range changedSet {
		if _, ok := idx.FactDocs[p]; ok {
			directDocs[p] = struct{}{}
		} else if _, ok := idx.OrdinaryCheckDocs[p]; ok {
			directDocs[p] = struct{}{}
		}
	}
	for mod := range affectedModules {
		for _, d := range idx.ModuleFactDocs[mod] {
			directDocs[d] = struct{}{}
		}
	}
	if cfgTouched && (baseIdx != nil || in.BaseConfig == nil) {
		for _, curSet := range []map[string]struct{}{idx.FactDocs, idx.OrdinaryCheckDocs} {
			for d := range curSet {
				if !scope.IsThirdPartyAgentSkillPath(d) || idx.SkipsOutboundLinks(d) {
					continue
				}
				if baseIdx == nil {
					directDocs[d] = struct{}{}
					continue
				}
				_, wasChecked := baseIdx.FactDocs[d]
				if !wasChecked {
					_, wasChecked = baseIdx.OrdinaryCheckDocs[d]
				}
				if !wasChecked || baseIdx.SkipsOutboundLinks(d) {
					directDocs[d] = struct{}{}
				}
			}
		}
	}

	if len(directDocs) > 0 {
		if err := idx.PopulateDocs(in.ReadBlob, directDocs); err != nil {
			return Report{}, err
		}
	}
	if in.OutTreeIndex != nil {
		*in.OutTreeIndex = idx
	}

	removedAnchors, err := collectRemovedAnchors(changedSet, directDocs, in.BaseTree, in.TargetTree, idx, in.ReadBaseBlob)
	if err != nil {
		return Report{}, err
	}

	var findings []Finding
	findings = append(findings, thinFindings...)

	// 1) Config references.
	if cfgTouched {
		findings = append(findings, checkConfigRefs(in.Config, in.TargetTree, idx.DirSet, nil)...)
	} else {
		findings = append(findings, checkConfigRefs(in.Config, in.TargetTree, idx.DirSet, affectedModules)...)
		// Also check any contract/review_rule matching a deleted path.
		for _, pref := range in.Config.Contracts {
			if anyPathMatchesPrefix(deletedPaths, pref) && !refExistsInTree(pref, in.TargetTree, idx.DirSet) {
				findings = append(findings, Finding{
					Rule:    RuleConfigRefMissing,
					Path:    ".mdf/config.yaml",
					Message: fmt.Sprintf("contracts entry %q does not match any file or directory", pref),
				})
			}
		}
		for _, pref := range in.Config.DesignRules {
			if anyPathMatchesPrefix(deletedPaths, pref) && !refExistsInTree(pref, in.TargetTree, idx.DirSet) {
				findings = append(findings, Finding{
					Rule:    RuleConfigRefMissing,
					Path:    ".mdf/config.yaml",
					Message: fmt.Sprintf("design_rules entry %q does not match any file or directory", pref),
				})
			}
		}
		for _, pref := range in.Config.ReviewRules {
			if anyPathMatchesPrefix(deletedPaths, pref) && !refExistsInTree(pref, in.TargetTree, idx.DirSet) {
				findings = append(findings, Finding{
					Rule:    RuleConfigRefMissing,
					Path:    ".mdf/config.yaml",
					Message: fmt.Sprintf("review_rules entry %q does not match any file or directory", pref),
				})
			}
		}
		for _, hk := range []struct {
			key  string
			path string
		}{
			{key: "hooks.post_start", path: in.Config.Hooks.PostStart},
			{key: "hooks.pre_finish", path: in.Config.Hooks.PreFinish},
		} {
			if hk.path == "" {
				continue
			}
			_, isChanged := changedSet[hk.path]
			if (isChanged || anyPathMatchesPrefix(deletedPaths, hk.path)) && !regularFileExistsInTree(hk.path, in.TargetTree) {
				findings = append(findings, Finding{
					Rule:    RuleConfigRefMissing,
					Path:    ".mdf/config.yaml",
					Message: fmt.Sprintf("%s entry %q does not exist or is not a regular file", hk.key, hk.path),
				})
			}
		}
	}

	// 2) Unowned sources: full TargetTree scan if config ownership fields changed (or BaseConfig unavailable/corrupted),
	//    otherwise strictly scoped to changed/added files on this branch.
	if cfgTouched && configOwnershipChanged(in.Config, in.BaseConfig) {
		for _, src := range idx.UnownedSources {
			findings = append(findings, Finding{
				Rule:    RuleUnownedSource,
				Path:    src,
				Message: "behavioral source under source_roots is not owned by any declared module",
			})
		}
	} else {
		for _, src := range idx.UnownedSources {
			if _, ok := changedSet[src]; ok {
				findings = append(findings, Finding{
					Rule:    RuleUnownedSource,
					Path:    src,
					Message: "behavioral source under source_roots is not owned by any declared module",
				})
			}
		}
	}

	// 3) Undocumented modules (affected modules only).
	for _, mod := range idx.UndocumentedModules {
		if _, ok := affectedModules[mod]; ok {
			findings = append(findings, Finding{
				Rule:    RuleUndocumentedModule,
				Path:    in.Config.Modules[mod].Path,
				Message: fmt.Sprintf("module %q has 0 associated fact docs (add docs or set docs: none)", mod),
			})
		}
	}

	// 4) Direct & affected Markdown findings (dead_link, tracks.empty, orphan_fact_doc on FactDocs only).
	for _, dl := range idx.DeadLinks {
		findings = append(findings, Finding{
			Rule:    RuleDeadLink,
			Path:    dl.DocPath,
			Line:    dl.Line,
			Message: fmt.Sprintf("broken link %q: %s", dl.Dest, dl.Reason),
		})
	}
	for _, et := range idx.EmptyTracks {
		msg := et.Reason
		if et.Pattern != "" {
			msg = fmt.Sprintf("tracks %q: %s", et.Pattern, et.Reason)
		}
		findings = append(findings, Finding{
			Rule:    RuleTracksEmpty,
			Path:    et.DocPath,
			Message: msg,
		})
	}
	for _, orph := range idx.OrphanFactDocs {
		findings = append(findings, Finding{
			Rule:    RuleOrphanFactDoc,
			Path:    orph,
			Message: "fact doc has no module/code/contract tracking or inbound navigation link",
		})
	}

	// 5) Reverse-scan across unchanged checked Markdown (FactDocs U OrdinaryCheckDocs),
	//    strictly reporting ONLY breakages newly caused by B -> TargetTree deletions or removed anchors (zero historical debt).
	if len(deletedPaths) > 0 || len(removedAnchors) > 0 {
		revFindings, err := scanUnchangedDocsForBranchBreakages(idx, directDocs, deletedPaths, deletedFileSet, deletedAncestorDirs, removedAnchors, in.TargetTree, in.ReadBlob)
		if err != nil {
			return Report{}, err
		}
		findings = append(findings, revFindings...)
	}

	// 6) Changed/added CHANGELOG.md and changes/**.
	if _, ok := changedSet["CHANGELOG.md"]; ok {
		if e, exists := in.TargetTree.Get("CHANGELOG.md"); exists && factindex.IsRegularMode(e.Mode) {
			data, err := in.ReadBlob("CHANGELOG.md")
			if err != nil {
				return Report{}, errcode.Wrap(errcode.ErrInternal, "read CHANGELOG.md", err)
			}
			_, diags := changelog.Parse(data)
			for _, d := range diags {
				findings = append(findings, Finding{
					Rule:    RuleChangelogFormat,
					Path:    "CHANGELOG.md",
					Line:    d.Line,
					Message: d.Message,
				})
			}
		}
	}
	var changedChangeFiles []string
	for p := range changedSet {
		if strings.HasPrefix(p, "changes/") {
			changedChangeFiles = append(changedChangeFiles, p)
		}
	}
	sort.Strings(changedChangeFiles)
	for _, p := range changedChangeFiles {
		if e, exists := in.TargetTree.Get(p); exists && factindex.IsRegularMode(e.Mode) {
			data, err := in.ReadBlob(p)
			if err != nil {
				return Report{}, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("read %q", p), err)
			}
			for _, d := range changelog.ValidateChangeFile(p, data) {
				findings = append(findings, Finding{
					Rule:    RuleChangelogFormat,
					Path:    p,
					Line:    d.Line,
					Message: d.Message,
				})
			}
		}
	}

	return finalizeReport(Report{
		Mode:              ModeBranch,
		EmptyScope:        false,
		FactDocsCount:     len(idx.FactDocs),
		OrdinaryDocsCount: len(idx.OrdinaryCheckDocs),
		ModulesCount:      len(in.Config.Modules),
		SourcesCount:      len(idx.SourceModule),
		Findings:          findings,
	})
}

func collectRemovedAnchors(
	changedSet map[string]struct{},
	directDocs map[string]struct{},
	baseTree gitprobe.TreeView,
	targetTree gitprobe.TreeView,
	idx *factindex.Index,
	readBaseBlob factindex.BlobReader,
) (map[string]map[string]struct{}, error) {
	if readBaseBlob == nil {
		return nil, nil
	}
	var modDocs []string
	for p := range changedSet {
		if !strings.HasSuffix(p, ".md") {
			continue
		}
		if _, ok := directDocs[p]; !ok {
			continue
		}
		bEntry, bOK := baseTree.Get(p)
		if !bOK || !factindex.IsRegularMode(bEntry.Mode) {
			continue
		}
		tEntry, tOK := targetTree.Get(p)
		if !tOK || !factindex.IsRegularMode(tEntry.Mode) || bEntry.OID == tEntry.OID {
			continue
		}
		modDocs = append(modDocs, p)
	}
	if len(modDocs) == 0 {
		return nil, nil
	}
	sort.Strings(modDocs)

	var removed map[string]map[string]struct{}
	for _, p := range modDocs {
		baseData, err := readBaseBlob(p)
		if err != nil {
			return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("read base markdown %q", p), err)
		}
		basePM := factindex.ParseMarkdown(p, baseData)
		curAnchors := idx.ParsedDocs[p].Anchors
		for anchor := range basePM.Anchors {
			if _, stillExists := curAnchors[anchor]; !stillExists {
				if removed == nil {
					removed = make(map[string]map[string]struct{})
				}
				if removed[p] == nil {
					removed[p] = make(map[string]struct{})
				}
				removed[p][anchor] = struct{}{}
			}
		}
	}
	return removed, nil
}

func scanUnchangedDocsForBranchBreakages(
	idx *factindex.Index,
	directDocs map[string]struct{},
	deletedPaths []string,
	deletedFileSet map[string]struct{},
	deletedAncestorDirs map[string]struct{},
	removedAnchors map[string]map[string]struct{},
	targetTree gitprobe.TreeView,
	readBlob factindex.BlobReader,
) ([]Finding, error) {
	var unchanged []string
	for d := range idx.FactDocs {
		if _, direct := directDocs[d]; !direct {
			unchanged = append(unchanged, d)
		}
	}
	for d := range idx.OrdinaryCheckDocs {
		if _, direct := directDocs[d]; !direct {
			unchanged = append(unchanged, d)
		}
	}
	if len(unchanged) == 0 {
		return nil, nil
	}
	sort.Strings(unchanged)
	if readBlob == nil {
		return nil, errcode.New(errcode.ErrInternal, "check: nil BlobReader for deletion scan")
	}

	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	if workers < 1 {
		workers = 1
	}
	if workers > len(unchanged) {
		workers = len(unchanged)
	}

	perDocFindings := make([][]Finding, len(unchanged))
	errs := make([]error, len(unchanged))
	jobs := make(chan int, len(unchanged))
	for i := range unchanged {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for i := range jobs {
				docPath := unchanged[i]
				data, err := readBlob(docPath)
				if err != nil {
					errs[i] = err
					continue
				}
				pm := factindex.ParseMarkdown(docPath, data)
				var local []Finding

				// 1) Links newly broken by deleted files, emptied directories, or removed heading anchors (zero historical leaks).
				if !idx.SkipsOutboundLinks(docPath) {
					for _, link := range pm.Links {
						if link.IsExternal || link.IsLocalOnly || link.InvalidReason != "" {
							continue
						}
						target := link.TargetPath
						if target == "" || target == "." {
							continue
						}
						_, fileSurvives := targetTree.Get(target)
						_, dirSurvives := idx.DirSet[target]
						if fileSurvives || dirSurvives {
							if fileSurvives && link.Anchor != "" {
								if rem := removedAnchors[target]; rem != nil {
									if _, wasRemoved := rem[link.Anchor]; wasRemoved {
										local = append(local, Finding{
											Rule:    RuleDeadLink,
											Path:    docPath,
											Line:    link.Line,
											Message: fmt.Sprintf("broken link %q: heading anchor #%s not found in %s", link.RawDest, link.Anchor, target),
										})
									}
								}
							}
							continue
						}
						if _, wasDeletedFile := deletedFileSet[target]; wasDeletedFile {
							local = append(local, Finding{
								Rule:    RuleDeadLink,
								Path:    docPath,
								Line:    link.Line,
								Message: fmt.Sprintf("broken link %q: target file %q was deleted on this branch", link.RawDest, target),
							})
						} else if _, wasDeletedDir := deletedAncestorDirs[target]; wasDeletedDir {
							local = append(local, Finding{
								Rule:    RuleDeadLink,
								Path:    docPath,
								Line:    link.Line,
								Message: fmt.Sprintf("broken link %q: target directory %q became empty on this branch", link.RawDest, target),
							})
						}
					}
				}

				// 2) Tracks newly emptied by deletions (covers both unchanged FactDocs & OrdinaryCheckDocs with explicit tracks).
				if len(deletedPaths) > 0 && pm.FrontmatterErr == "" && pm.HasTracks {
					for _, pat := range pm.Tracks {
						hitDeleted, mErr := factindex.MatchAnyPath(pat, deletedPaths)
						if mErr != nil || !hitDeleted {
							continue
						}
						matched, mErr := idx.MatchTracksPattern(pat)
						if mErr == nil && len(matched) == 0 {
							local = append(local, Finding{
								Rule:    RuleTracksEmpty,
								Path:    docPath,
								Message: fmt.Sprintf("tracks %q now matches 0 regular files after branch deletions", pat),
							})
						}
					}
				}
				perDocFindings[i] = local
			}
		}()
	}
	wg.Wait()

	var out []Finding
	for i, err := range errs {
		if err != nil {
			return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("read unchanged markdown %q", unchanged[i]), err)
		}
		out = append(out, perDocFindings[i]...)
	}
	return out, nil
}

func computeAffectedModules(
	cfg config.RepoConfig,
	baseCfg *config.RepoConfig,
	cfgTouched bool,
	baseIdx *factindex.Index,
	changedSet map[string]struct{},
	deletedPaths []string,
	idx *factindex.Index,
) map[string]struct{} {
	affected := make(map[string]struct{})
	if cfgTouched {
		if baseCfg == nil {
			for name := range cfg.Modules {
				affected[name] = struct{}{}
			}
		} else {
			for name, curMod := range cfg.Modules {
				if baseMod, ok := baseCfg.Modules[name]; !ok || !reflect.DeepEqual(baseMod, curMod) {
					affected[name] = struct{}{}
				}
			}
			if baseIdx != nil {
				for name := range cfg.Modules {
					if len(baseIdx.ModuleFactDocs[name]) > 0 && len(idx.ModuleFactDocs[name]) == 0 {
						affected[name] = struct{}{}
					}
				}
			}
		}
	}

	checkPath := func(p string) {
		if mod, ok := idx.SourceModule[p]; ok {
			affected[mod] = struct{}{}
		}
		isBehavioralOrContract := scope.MatchesAnyPrefix(p, cfg.Contracts) ||
			(!scope.IsHardIsolated(p, true) && !factindex.IsTestFile(p) && !factindex.IsGeneratedFileForConfig(p, cfg) && !strings.HasSuffix(p, ".md"))
		for name, mc := range cfg.Modules {
			if (isBehavioralOrContract && scope.MatchesAnyPrefix(p, mc.EffectivePaths())) || scope.MatchesAnyPrefix(p, mc.ExtraInputs) || scope.MatchesAnyPrefix(p, mc.Docs) {
				affected[name] = struct{}{}
				continue
			}
			if !mc.DocsNone && len(mc.Docs) == 0 {
				if p == "docs/system/"+name+".md" || strings.HasPrefix(p, "docs/system/"+name+"/") {
					affected[name] = struct{}{}
				}
			}
		}
	}

	for p := range changedSet {
		checkPath(p)
	}
	for _, p := range deletedPaths {
		checkPath(p)
	}
	return affected
}

func configFactDocMappingChanged(cur, base config.RepoConfig) bool {
	return !reflect.DeepEqual(effectiveFactRoots(cur), effectiveFactRoots(base)) ||
		!reflect.DeepEqual(cur.DisposableIgnored, base.DisposableIgnored) ||
		!reflect.DeepEqual(cur.Contracts, base.Contracts) ||
		!reflect.DeepEqual(cur.ReviewRules, base.ReviewRules) ||
		!reflect.DeepEqual(cur.SourceRoots, base.SourceRoots)
}

func effectiveFactRoots(cfg config.RepoConfig) []string {
	if len(cfg.FactRoots) == 0 && !cfg.Present {
		return config.DefaultFactRoots
	}
	return cfg.FactRoots
}

func configOwnershipChanged(cur config.RepoConfig, base *config.RepoConfig) bool {
	if base == nil {
		return true
	}
	if !reflect.DeepEqual(cur.SourceRoots, base.SourceRoots) ||
		!reflect.DeepEqual(cur.Contracts, base.Contracts) ||
		!reflect.DeepEqual(cur.DisposableIgnored, base.DisposableIgnored) ||
		len(cur.Modules) != len(base.Modules) {
		return true
	}
	for name, cm := range cur.Modules {
		bm, ok := base.Modules[name]
		if !ok || !reflect.DeepEqual(cm.EffectivePaths(), bm.EffectivePaths()) {
			return true
		}
	}
	return false
}

func checkConfigRefs(cfg config.RepoConfig, tree gitprobe.TreeView, dirSet map[string]struct{}, onlyModules map[string]struct{}) []Finding {
	var findings []Finding
	if onlyModules == nil {
		for _, pref := range cfg.Contracts {
			if !refExistsInTree(pref, tree, dirSet) {
				findings = append(findings, Finding{
					Rule:    RuleConfigRefMissing,
					Path:    ".mdf/config.yaml",
					Message: fmt.Sprintf("contracts entry %q does not match any file or directory", pref),
				})
			}
		}
		for _, pref := range cfg.DesignRules {
			if !refExistsInTree(pref, tree, dirSet) {
				findings = append(findings, Finding{
					Rule:    RuleConfigRefMissing,
					Path:    ".mdf/config.yaml",
					Message: fmt.Sprintf("design_rules entry %q does not match any file or directory", pref),
				})
			}
		}
		for _, pref := range cfg.ReviewRules {
			if !refExistsInTree(pref, tree, dirSet) {
				findings = append(findings, Finding{
					Rule:    RuleConfigRefMissing,
					Path:    ".mdf/config.yaml",
					Message: fmt.Sprintf("review_rules entry %q does not match any file or directory", pref),
				})
			}
		}
		for _, hk := range []struct {
			key  string
			path string
		}{
			{key: "hooks.post_start", path: cfg.Hooks.PostStart},
			{key: "hooks.pre_finish", path: cfg.Hooks.PreFinish},
		} {
			if hk.path != "" && !regularFileExistsInTree(hk.path, tree) {
				findings = append(findings, Finding{
					Rule:    RuleConfigRefMissing,
					Path:    ".mdf/config.yaml",
					Message: fmt.Sprintf("%s entry %q does not exist or is not a regular file", hk.key, hk.path),
				})
			}
		}
		if cfg.Verification.Release != nil {
			for _, extra := range cfg.Verification.Release.ExtraInputs {
				if !refExistsInTree(extra, tree, dirSet) {
					findings = append(findings, Finding{
						Rule:    RuleConfigRefMissing,
						Path:    ".mdf/config.yaml",
						Message: fmt.Sprintf("verification.release.extra_inputs %q does not match any file or directory", extra),
					})
				}
			}
			for _, m := range cfg.Verification.Release.Manual {
				if !refExistsInTree(m, tree, dirSet) {
					findings = append(findings, Finding{
						Rule:    RuleConfigRefMissing,
						Path:    ".mdf/config.yaml",
						Message: fmt.Sprintf("verification.release.manual %q does not match any file or directory", m),
					})
				}
			}
		}
	}

	modNames := make([]string, 0, len(cfg.Modules))
	for name := range cfg.Modules {
		if onlyModules != nil {
			if _, ok := onlyModules[name]; !ok {
				continue
			}
		}
		modNames = append(modNames, name)
	}
	sort.Strings(modNames)

	for _, name := range modNames {
		mc := cfg.Modules[name]
		for _, mp := range mc.EffectivePaths() {
			if !refExistsInTree(mp, tree, dirSet) {
				findings = append(findings, Finding{
					Rule:    RuleConfigRefMissing,
					Path:    ".mdf/config.yaml",
					Message: fmt.Sprintf("module %q path %q does not match any file or directory", name, mp),
				})
			}
		}
		for _, extra := range mc.ExtraInputs {
			if !refExistsInTree(extra, tree, dirSet) {
				findings = append(findings, Finding{
					Rule:    RuleConfigRefMissing,
					Path:    ".mdf/config.yaml",
					Message: fmt.Sprintf("module %q extra_inputs %q does not match any file or directory", name, extra),
				})
			}
		}
		if mc.Release != nil {
			for _, extra := range mc.Release.ExtraInputs {
				if !refExistsInTree(extra, tree, dirSet) {
					findings = append(findings, Finding{
						Rule:    RuleConfigRefMissing,
						Path:    ".mdf/config.yaml",
						Message: fmt.Sprintf("module %q release.extra_inputs %q does not match any file or directory", name, extra),
					})
				}
			}
		}
		for _, doc := range mc.Docs {
			if !refExistsInTree(doc, tree, dirSet) {
				findings = append(findings, Finding{
					Rule:    RuleConfigRefMissing,
					Path:    ".mdf/config.yaml",
					Message: fmt.Sprintf("module %q docs %q does not match any file or directory", name, doc),
				})
			}
		}
	}
	return findings
}

func checkChangelogFull(tree gitprobe.TreeView, readBlob factindex.BlobReader) ([]Finding, error) {
	var findings []Finding
	if e, ok := tree.Get("CHANGELOG.md"); ok && factindex.IsRegularMode(e.Mode) {
		if readBlob == nil {
			return nil, errcode.New(errcode.ErrInternal, "check: nil BlobReader for CHANGELOG.md")
		}
		data, err := readBlob("CHANGELOG.md")
		if err != nil {
			return nil, errcode.Wrap(errcode.ErrInternal, "read CHANGELOG.md", err)
		}
		_, diags := changelog.Parse(data)
		for _, d := range diags {
			findings = append(findings, Finding{
				Rule:    RuleChangelogFormat,
				Path:    "CHANGELOG.md",
				Line:    d.Line,
				Message: d.Message,
			})
		}
	}

	var changeFiles []string
	tree.ForEachPrefix("changes", func(p string, e gitprobe.TreeEntry) {
		if factindex.IsRegularMode(e.Mode) {
			changeFiles = append(changeFiles, p)
		}
	})
	sort.Strings(changeFiles)
	for _, p := range changeFiles {
		data, err := readBlob(p)
		if err != nil {
			return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("read %q", p), err)
		}
		for _, d := range changelog.ValidateChangeFile(p, data) {
			findings = append(findings, Finding{
				Rule:    RuleChangelogFormat,
				Path:    p,
				Line:    d.Line,
				Message: d.Message,
			})
		}
	}
	return findings, nil
}

// SortAndDedupeFindings returns a sorted, deduplicated copy of findings ordered by
// (Rule, Path, Line, Message), preserving nil vs non-nil empty slice semantics.
func SortAndDedupeFindings(findings []Finding) []Finding {
	if len(findings) == 0 {
		if findings == nil {
			return nil
		}
		return []Finding{}
	}
	out := append([]Finding(nil), findings...)
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Rule != b.Rule {
			return a.Rule < b.Rule
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.Message < b.Message
	})
	dedup := out[:0]
	for _, f := range out {
		if len(dedup) > 0 && dedup[len(dedup)-1] == f {
			continue
		}
		dedup = append(dedup, f)
	}
	return dedup
}

func finalizeReport(rep Report) (Report, error) {
	if len(rep.Findings) == 0 {
		rep.Findings = []Finding{}
		return rep, nil
	}
	rep.Findings = SortAndDedupeFindings(rep.Findings)

	var b strings.Builder
	fmt.Fprintf(&b, "%d check finding(s)", len(rep.Findings))
	for _, f := range rep.Findings {
		fmt.Fprintf(&b, "\n[%s] %s:%d: %s", f.Rule, f.Path, f.Line, f.Message)
	}
	return rep, errcode.New(errcode.ErrCheckFailed, b.String())
}

func refExistsInTree(ref string, tree gitprobe.TreeView, dirSet map[string]struct{}) bool {
	if ref == "" {
		return false
	}
	if ref == "." {
		return tree.Len() > 0
	}
	if _, ok := tree.Get(ref); ok {
		return true
	}
	_, ok := dirSet[ref]
	return ok
}

func regularFileExistsInTree(ref string, tree gitprobe.TreeView) bool {
	if ref == "" || ref == "." {
		return false
	}
	e, ok := tree.Get(ref)
	return ok && factindex.IsRegularMode(e.Mode)
}

func anyPathMatchesPrefix(paths []string, prefix string) bool {
	for _, p := range paths {
		if scope.PathMatchesPrefix(p, prefix) {
			return true
		}
	}
	return false
}
