package fact

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

type analysisResult struct {
	report AuditReport
	cfgB   config.RepoConfig
	cfgT   config.RepoConfig
	idxT   *factindex.Index
}

type stage1Result struct {
	cand                   Candidate
	loader                 *BlobLoader
	treeB                  gitprobe.TreeView
	treeT                  gitprobe.TreeView
	cfgB                   config.RepoConfig
	cfgT                   config.RepoConfig
	baseValid              bool
	report                 AuditReport
	emptyScope             bool
	fastGuaranteedNonEmpty bool
	sharedPopulated        bool
	diffs                  []gitprobe.TreeDiff
	diffSet                map[string]gitprobe.TreeDiff
	dirtySubmodules        []string
	idxB                   *factindex.Index
	idxT                   *factindex.Index
	rulesB                 []scope.TreeRef
	rulesT                 []scope.TreeRef
	reviewRulesChanged     bool
}

// With stable configuration, only changed paths can gain or lose a module.
// Configuration changes can reassign unchanged files, so keep the full scan.
func (s *stage1Result) sourceCandidates() []string {
	if _, changed := s.diffSet[".mdf/config.yaml"]; changed || !s.baseValid {
		return unionMapKeys(s.idxB.SourceModule, s.idxT.SourceModule)
	}
	var paths []string
	for _, d := range s.diffs {
		if s.idxB.SourceModule[d.Path] != "" || s.idxT.SourceModule[d.Path] != "" {
			paths = append(paths, d.Path)
		}
	}
	return paths
}

func runStage1(opts Options) (stage1Result, error) {
	return runStage1WithFastShortCircuit(opts, nil)
}

func runStage1WithFastShortCircuit(opts Options, isUncached func() (bool, error)) (stage1Result, error) {
	cand := normalizeCandidate(opts.Candidate)
	loader := opts.ensureLoader()

	treeB := opts.Probe.B
	treeT := opts.Probe.W
	if cand == CandidateHead {
		treeT = opts.Probe.H
	}

	cfgT, cfgB, baseValid, baseCorrupted, err := ResolveConfigs(opts.Probe, opts.EffectiveConfig.Repo, cand, loader)
	if err != nil {
		return stage1Result{}, err
	}
	if cErr := loader.ConcurrentErr(); cErr != nil {
		return stage1Result{}, cErr
	}

	branchKind := opts.Projection.BranchKind
	if branchKind == "" {
		branchKind = scope.ClassifyBranch(opts.Probe.Branch, opts.Probe.Detached, opts.Probe.Unborn, opts.Repo.Root, cfgT)
	}

	rep := AuditReport{
		Candidate:           cand,
		TargetRef:           opts.EffectiveConfig.TargetRef,
		Branch:              opts.Probe.Branch,
		BranchKind:          branchKind,
		DeliverySlug:        opts.slug(),
		BaseOID:             opts.Probe.BaseOID,
		HeadOID:             opts.Probe.HeadOID,
		BaseConfigCorrupted: baseCorrupted,
	}

	res := stage1Result{
		cand:      cand,
		loader:    loader,
		treeB:     treeB,
		treeT:     treeT,
		cfgB:      cfgB,
		cfgT:      cfgT,
		baseValid: baseValid,
		report:    rep,
	}

	// Stage 1a: Zero tree diff -> 0ms silent pass, zero BuildTreeOnly, zero I/O.
	diffs := gitprobe.DiffTree(treeB, treeT)
	if len(diffs) == 0 {
		res.report.EmptyScope = true
		res.report.Status = StatusPassed
		res.emptyScope = true
		return res, nil
	}
	res.diffs = diffs

	diffSet := make(map[string]gitprobe.TreeDiff, len(diffs))
	for _, d := range diffs {
		diffSet[d.Path] = d
	}
	res.diffSet = diffSet

	dirtySubmodules := collectDirtySubmodules(diffs, cfgB, cfgT)
	res.dirtySubmodules = dirtySubmodules
	if len(dirtySubmodules) > 0 {
		res.report.SubmoduleDirty = true
	}

	// Stage 1a+: O(|diffs|) zero-scan fast filter when .mdf/config.yaml is unchanged and base config is valid.
	// Since cfgB == cfgT, any path outside diffSet has identical classification in B and T.
	_, cfgChanged := diffSet[".mdf/config.yaml"]
	if !cfgChanged && baseValid && len(dirtySubmodules) == 0 {
		if !diffsMayTouchFactDomain(diffs, cfgT) {
			res.report.EmptyScope = true
			res.report.Status = StatusPassed
			res.emptyScope = true
			return res, nil
		}
		if isUncached != nil && isDiffGuaranteedNonEmpty(diffs, cfgT) {
			uncached, sErr := isUncached()
			if sErr != nil {
				return stage1Result{}, sErr
			}
			if uncached {
				res.fastGuaranteedNonEmpty = true
				return res, nil
			}
		}
	}

	// Stage 1b: Pure in-memory dual-view BuildTreeOnly classification delta check.
	// When cfgB == cfgT and every diff modifies an existing regular file in place,
	// both views share identical Pass-1 structure so BuildTreeOnly runs at most once.
	// Pass-3 edges are shared only when no Markdown path changed (avoiding lookupAnchors drift).
	var idxB, idxT *factindex.Index
	sameStructure := !cfgChanged && baseValid && diffsPreserveFactStructure(diffs)
	if sameStructure {
		if opts.TargetTreeIndex != nil {
			idxT = opts.TargetTreeIndex.ShallowCloneTreeOnly(true)
		} else {
			idxT = factindex.BuildTreeOnly(cfgT, treeT)
		}
		mdChanged := false
		for _, d := range diffs {
			if strings.HasSuffix(d.Path, ".md") {
				mdChanged = true
				break
			}
		}
		if mdChanged {
			idxB = idxT.ShallowCloneTreeOnly(false)
			for d, pm := range idxT.ParsedDocs {
				bEntry, bOK := treeB.Get(d)
				tEntry, tOK := treeT.Get(d)
				if bOK && tOK && bEntry.OID == tEntry.OID && bEntry.Mode == tEntry.Mode {
					idxB.ParsedDocs[d] = pm
				}
			}
		} else {
			idxB = idxT
			res.sharedPopulated = true
		}
	} else if opts.TargetTreeIndex != nil {
		idxB = factindex.BuildTreeOnly(cfgB, treeB)
		idxT = opts.TargetTreeIndex.ShallowCloneTreeOnly(true)
	} else {
		var wgBuild sync.WaitGroup
		wgBuild.Add(2)
		go func() {
			defer wgBuild.Done()
			idxB = factindex.BuildTreeOnly(cfgB, treeB)
		}()
		go func() {
			defer wgBuild.Done()
			idxT = factindex.BuildTreeOnly(cfgT, treeT)
		}()
		wgBuild.Wait()
	}

	rulesB := collectTreeRefs(treeB, cfgB.ReviewRules)
	rulesT := collectTreeRefs(treeT, cfgT.ReviewRules)
	reviewRulesChanged := !equalStringSlices(sortedUnique(cfgB.ReviewRules), sortedUnique(cfgT.ReviewRules)) || !equalTreeRefs(rulesB, rulesT)

	res.idxB = idxB
	res.idxT = idxT
	res.rulesB = rulesB
	res.rulesT = rulesT
	res.reviewRulesChanged = reviewRulesChanged

	if !hasStage1FactTrigger(diffSet, cfgB, cfgT, idxB, idxT, baseValid, reviewRulesChanged, len(dirtySubmodules) > 0) {
		res.report.EmptyScope = true
		res.report.Status = StatusPassed
		res.emptyScope = true
		return res, nil
	}

	return res, nil
}

// isStage2GuaranteedNonEmpty returns true ONLY when Stage 1 in-memory structures prove with 100%
// certainty that Stage 2 will emit at least one doc, deleted doc, or signal (EmptyScope == false).
// All docs:none source/contract/config changes, non-deleted contract changes, and whole-module
// removals return false so CheckGate falls through to Stage 2 and stays mathematically identical to Audit.
func isStage2GuaranteedNonEmpty(s1 stage1Result) bool {
	if s1.reviewRulesChanged {
		return true
	}
	// 2) FactDocs added, removed, or modified -> Dimension 1 emits PrimaryDocs or DeletedFactDocs.
	if !keySetsEqual(s1.idxB.FactDocs, s1.idxT.FactDocs) {
		return true
	}
	for p := range s1.diffSet {
		if _, ok := s1.idxB.FactDocs[p]; ok {
			return true
		}
		if _, ok := s1.idxT.FactDocs[p]; ok {
			return true
		}
	}
	// 3) Unowned behavioral sources in T that are new/modified or under !baseValid -> SignalUnownedSource.
	unownedBSet := sliceToSet(s1.idxB.UnownedSources)
	for _, p := range s1.idxT.UnownedSources {
		_, inDiff := s1.diffSet[p]
		_, wasUnowned := unownedBSet[p]
		if inDiff || !wasUnowned || !s1.baseValid {
			return true
		}
	}
	// 4) Deleted baseline contract -> Rule ① unconditionally emits SignalDeletedSurface.
	for p := range s1.idxB.Contracts {
		if _, existsT := s1.treeT.Get(p); !existsT {
			return true
		}
	}
	// 5) Config change touching a surviving non-docs:none module -> SignalModuleTopologyChanged.
	if _, cfgChanged := s1.diffSet[".mdf/config.yaml"]; cfgChanged {
		for _, m := range unionMapKeys(s1.cfgB.Modules, s1.cfgT.Modules) {
			mcB, okB := s1.cfgB.Modules[m]
			mcT, okT := s1.cfgT.Modules[m]
			if okT && !mcT.DocsNone && (!s1.baseValid || !okB || !moduleFactConfigEqual(mcB, mcT)) {
				return true
			}
		}
	}
	// 6) Non-contract changed/migrated source whose Stage 2 ownerSet includes a surviving !DocsNone
	// module with candModSources[m] > 0 -> guaranteed exactDocsTSet, SignalUndocumentedModule, or SignalPrivateImplFallback.
	candModSources := make(map[string]int, len(s1.cfgT.Modules))
	for _, m := range s1.idxT.SourceModule {
		candModSources[m]++
	}
	for _, p := range s1.sourceCandidates() {
		if _, isCB := s1.idxB.Contracts[p]; isCB {
			continue
		}
		if _, isCT := s1.idxT.Contracts[p]; isCT {
			continue
		}
		modB := s1.idxB.SourceModule[p]
		modT := s1.idxT.SourceModule[p]
		_, inDiff := s1.diffSet[p]
		if !inDiff && modB == modT {
			continue
		}
		ownerSet := make(map[string]struct{}, 2)
		if modB != "" {
			ownerSet[modB] = struct{}{}
		}
		if modT != "" {
			ownerSet[modT] = struct{}{}
		}
		if _, existsT := s1.treeT.Get(p); !existsT && modB != "" {
			if _, survives := s1.cfgT.Modules[modB]; !survives {
				if renamed, ok := longestModulePathMatch(p, s1.cfgT.Modules, true); ok {
					ownerSet[renamed] = struct{}{}
				}
			}
		}
		for m := range ownerSet {
			if mcT, ok := s1.cfgT.Modules[m]; ok && !mcT.DocsNone && candModSources[m] > 0 {
				return true
			}
		}
	}
	return false
}

func analyze(opts Options) (analysisResult, error) {
	s1, err := runStage1(opts)
	if err != nil {
		return analysisResult{}, err
	}
	if s1.emptyScope {
		return analysisResult{report: s1.report, cfgB: s1.cfgB, cfgT: s1.cfgT}, nil
	}
	return runStage2(s1)
}

func runStage2(s1 stage1Result) (analysisResult, error) {
	cand := s1.cand
	loader := s1.loader
	treeB := s1.treeB
	treeT := s1.treeT
	cfgB := s1.cfgB
	cfgT := s1.cfgT
	baseValid := s1.baseValid
	rep := s1.report
	diffSet := s1.diffSet
	dirtySubmodules := s1.dirtySubmodules
	idxB := s1.idxB
	idxT := s1.idxT
	rulesB := s1.rulesB
	rulesT := s1.rulesT
	reviewRulesChanged := s1.reviewRulesChanged

	// Stage 2: Prefetch B/H differing blobs (at most 1 cat-file --batch) and populate dual-view FactDocs
	// with same-(path, oid) ParsedDocs reuse and priority ConcurrentErr() checks.
	if err := loader.Prefetch(cand); err != nil {
		return analysisResult{}, err
	}

	errB := idxB.PopulateDocs(loader.BaseReader(), idxB.FactDocs)
	if cErr := loader.ConcurrentErr(); cErr != nil {
		return analysisResult{}, cErr
	}
	if errB != nil {
		return analysisResult{}, errB
	}

	if !s1.sharedPopulated {
		for d := range idxT.FactDocs {
			if pm, ok := idxB.ParsedDocs[d]; ok {
				bEntry, bOK := treeB.Get(d)
				tEntry, tOK := treeT.Get(d)
				if bOK && tOK && bEntry.OID == tEntry.OID && bEntry.Mode == tEntry.Mode {
					idxT.ParsedDocs[d] = pm
				}
			}
		}

		errT := idxT.PopulateDocs(loader.CandidateReader(cand), idxT.FactDocs)
		if cErr := loader.ConcurrentErr(); cErr != nil {
			return analysisResult{}, cErr
		}
		if errT != nil {
			return analysisResult{}, errT
		}
	}

	// Prepare reachability tables & consumer maps on B and T.
	reachB := buildReachability(cfgB.Modules)
	reachT := buildReachability(cfgT.Modules)
	reachUnion := buildUnionReachability(cfgB.Modules, cfgT.Modules)
	consumers := buildDirectConsumers(cfgB.Modules, cfgT.Modules)

	primarySet := make(map[string]struct{})
	relatedSet := make(map[string]struct{})
	omittedSet := make(map[string]struct{})
	deletedFactSet := make(map[string]struct{})
	impactedModSet := make(map[string]struct{})
	impactedSrcSet := make(map[string]struct{})
	changedFactDocs := make([]string, 0)
	var signals []SurfaceSignal

	addPrimary := func(docs ...string) {
		for _, d := range docs {
			if _, ok := idxT.FactDocs[d]; ok {
				primarySet[d] = struct{}{}
			}
		}
	}
	addRelated := func(docs ...string) {
		for _, d := range docs {
			if _, ok := idxT.FactDocs[d]; ok {
				relatedSet[d] = struct{}{}
			}
		}
	}
	addNoiseReduced := func(mod string, toPrimary bool) {
		keep, omitted := moduleNoiseReducedTargets(idxT, mod)
		if toPrimary {
			addPrimary(keep...)
		} else {
			addRelated(keep...)
		}
		for _, leaf := range omitted {
			omittedSet[leaf] = struct{}{}
		}
	}
	anyTouched := func(docs []string) bool {
		for _, d := range docs {
			if _, ok := diffSet[d]; ok {
				return true
			}
		}
		return false
	}

	// === Dimension 1: DIRECT_FACT_DOC ===
	factDocUnion := unionMapKeys(idxB.FactDocs, idxT.FactDocs)
	for _, d := range factDocUnion {
		_, inB := idxB.FactDocs[d]
		_, inT := idxT.FactDocs[d]
		_, inDiff := diffSet[d]
		if !inDiff && inB == inT {
			continue
		}
		if inT {
			addPrimary(d)
			changedFactDocs = append(changedFactDocs, d)
			for _, m := range idxT.DocModules[d] {
				impactedModSet[m] = struct{}{}
			}
			for _, src := range idxT.DocExactSources[d] {
				impactedSrcSet[src] = struct{}{}
			}
			signals = append(signals, SurfaceSignal{
				Kind:               SignalDirectFactDoc,
				Path:               d,
				Module:             firstOrEmpty(idxT.DocModules[d]),
				DocTouchedOnBranch: true,
			})
		} else {
			deletedFactSet[d] = struct{}{}
			for _, m := range idxB.DocModules[d] {
				impactedModSet[m] = struct{}{}
				if mc, survives := cfgT.Modules[m]; survives && !mc.DocsNone && len(idxT.ModuleFactDocs[m]) == 0 {
					signals = append(signals, SurfaceSignal{
						Kind:   SignalUndocumentedModule,
						Module: m,
						Path:   d,
						Reason: "module lost all fact docs after deletion or exclusion",
					})
				}
			}
		}
	}

	// Precompute per-module contract counts on B and T using four-tier ordered fallback.
	baseModContracts := make(map[string]int)
	baseContractOwners := make(map[string][]string, len(idxB.Contracts))
	baseContractTier := make(map[string]int, len(idxB.Contracts))
	for p := range idxB.Contracts {
		owners, tier := contractModules(p, cfgB, idxB, reachB)
		baseContractOwners[p] = owners
		baseContractTier[p] = tier
		for _, m := range owners {
			baseModContracts[m]++
		}
	}
	candModContracts := make(map[string]int)
	candContractOwners := make(map[string][]string, len(idxT.Contracts))
	candContractTier := make(map[string]int, len(idxT.Contracts))
	for p := range idxT.Contracts {
		owners, tier := contractModules(p, cfgT, idxT, reachT)
		candContractOwners[p] = owners
		candContractTier[p] = tier
		for _, m := range owners {
			candModContracts[m]++
		}
	}

	// Precompute per-module behavioral source counts on B and T.
	baseModSources := make(map[string]int)
	for _, m := range idxB.SourceModule {
		baseModSources[m]++
	}
	candModSources := make(map[string]int)
	for _, m := range idxT.SourceModule {
		candModSources[m]++
	}

	// === Dimension 2: DELETED_SURFACE (rules ①②③④) ===
	// Rule ①: Explicit contract file deleted from T.
	for _, p := range sortedMapKeys(idxB.Contracts) {
		if _, existsT := treeT.Get(p); existsT {
			continue
		}
		ownersB := baseContractOwners[p]
		ownerSet := sliceToSet(ownersB)
		survSet := make(map[string]struct{})
		if len(ownersB) > 0 {
			for _, m := range ownersB {
				impactedModSet[m] = struct{}{}
				for _, d := range idxB.ModuleFactDocs[m] {
					if _, ok := idxT.FactDocs[d]; ok {
						survSet[d] = struct{}{}
					}
				}
				for _, d := range idxT.ModuleFactDocs[m] {
					if _, ok := idxT.FactDocs[d]; ok {
						survSet[d] = struct{}{}
					}
				}
			}
			for _, d := range idxB.SourceExactDocs[p] {
				if _, ok := idxT.FactDocs[d]; !ok {
					continue
				}
				dMods := idxB.DocModules[d]
				if len(dMods) == 0 || setsIntersect(dMods, ownerSet) {
					survSet[d] = struct{}{}
				}
			}
		} else {
			for _, d := range idxB.SourceExactDocs[p] {
				if _, ok := idxT.FactDocs[d]; ok {
					survSet[d] = struct{}{}
				}
			}
		}
		survDocs := sortedMapKeys(survSet)
		addPrimary(survDocs...)
		signals = append(signals, SurfaceSignal{
			Kind:               SignalDeletedSurface,
			Path:               p,
			Module:             firstOrEmpty(ownersB),
			Reason:             "contract_deleted",
			SurvivingDocs:      survDocs,
			DocTouchedOnBranch: anyTouched(survDocs),
		})
	}

	// Rule ②: Module contract surface emptied (|C_B(M)| > 0 && |C_T(M)| == 0).
	for _, m := range sortedMapKeys(baseModContracts) {
		if baseModContracts[m] <= 0 || candModContracts[m] > 0 {
			continue
		}
		impactedModSet[m] = struct{}{}
		survSet := make(map[string]struct{})
		for _, d := range idxB.ModuleFactDocs[m] {
			if _, ok := idxT.FactDocs[d]; ok {
				survSet[d] = struct{}{}
			}
		}
		for _, d := range idxT.ModuleFactDocs[m] {
			if _, ok := idxT.FactDocs[d]; ok {
				survSet[d] = struct{}{}
			}
		}
		survDocs := sortedMapKeys(survSet)
		addPrimary(survDocs...)
		signals = append(signals, SurfaceSignal{
			Kind:               SignalDeletedSurface,
			Module:             m,
			Reason:             "module_contracts_emptied",
			SurvivingDocs:      survDocs,
			DocTouchedOnBranch: anyTouched(survDocs),
		})
	}

	// Rule ③: Whole module removed or behavioral sources emptied while old module docs survive.
	for _, m := range sortedMapKeys(cfgB.Modules) {
		_, survivesInCfg := cfgT.Modules[m]
		emptied := !survivesInCfg || (baseModSources[m] > 0 && candModSources[m] == 0)
		if !emptied {
			continue
		}
		var survDocs []string
		for _, d := range idxB.ModuleFactDocs[m] {
			if _, ok := idxT.FactDocs[d]; ok {
				survDocs = append(survDocs, d)
			}
		}
		if len(survDocs) == 0 {
			continue
		}
		sort.Strings(survDocs)
		impactedModSet[m] = struct{}{}
		addPrimary(survDocs...)
		signals = append(signals, SurfaceSignal{
			Kind:               SignalDeletedSurface,
			Module:             m,
			Reason:             "module_or_sources_emptied",
			SurvivingDocs:      survDocs,
			DocTouchedOnBranch: anyTouched(survDocs),
		})
	}

	// Rule ④: Surviving fact doc's own-module exact tracked files deleted / silently stripped.
	for _, d := range sortedMapKeys(idxB.FactDocs) {
		if _, survivesT := idxT.FactDocs[d]; !survivesT {
			continue
		}
		exactB := idxB.DocExactSources[d]
		if len(exactB) == 0 {
			continue
		}
		docMods := sliceToSet(idxB.DocModules[d])
		var ownTracked []string
		var deletedOwn []string
		for _, f := range exactB {
			var fOwners []string
			if _, isContract := idxB.Contracts[f]; isContract {
				fOwners = baseContractOwners[f]
			} else if m, ok := idxB.SourceModule[f]; ok {
				fOwners = []string{m}
			}
			isOwn := false
			if len(docMods) > 0 {
				isOwn = setsIntersect(fOwners, docMods)
			} else {
				isOwn = len(fOwners) == 0
			}
			if !isOwn {
				continue
			}
			ownTracked = append(ownTracked, f)
			if _, existsT := treeT.Get(f); !existsT {
				deletedOwn = append(deletedOwn, f)
			}
		}
		if len(deletedOwn) == 0 {
			continue
		}
		exactTSet := sliceToSet(idxT.DocExactSources[d])
		removedEdge := false
		for _, f := range deletedOwn {
			if _, stillTracked := exactTSet[f]; !stillTracked {
				removedEdge = true
				break
			}
		}
		if len(deletedOwn) == len(ownTracked) || removedEdge {
			addPrimary(d)
			for m := range docMods {
				impactedModSet[m] = struct{}{}
			}
			signals = append(signals, SurfaceSignal{
				Kind:               SignalDeletedSurface,
				Path:               d,
				Module:             firstOrEmpty(idxB.DocModules[d]),
				Reason:             "tracked_surface_deleted",
				SurvivingDocs:      []string{d},
				DocTouchedOnBranch: anyTouched([]string{d}),
			})
		}
	}

	// === Dimension 3: ContractDelta & strict 1-hop UPSTREAM_CONTRACT_CHANGED ===
	contractDeltaSet := make(map[string]struct{})
	for _, p := range unionMapKeys(idxB.Contracts, idxT.Contracts) {
		_, inB := idxB.Contracts[p]
		_, inT := idxT.Contracts[p]
		_, inDiff := diffSet[p]
		if inDiff || inB != inT {
			contractDeltaSet[p] = struct{}{}
		}
	}
	contractDelta := sortedMapKeys(contractDeltaSet)

	for _, p := range contractDelta {
		impactedSrcSet[p] = struct{}{}
		owners := mergeContractOwners(
			baseContractOwners[p], baseContractTier[p],
			candContractOwners[p], candContractTier[p],
			reachB, reachT, reachUnion,
		)

		exactDocsTSet := make(map[string]struct{})
		for _, d := range idxB.SourceExactDocs[p] {
			if _, ok := idxT.FactDocs[d]; ok {
				exactDocsTSet[d] = struct{}{}
			}
		}
		for _, d := range idxT.SourceExactDocs[p] {
			if _, ok := idxT.FactDocs[d]; ok {
				exactDocsTSet[d] = struct{}{}
			}
		}
		exactDocsT := sortedMapKeys(exactDocsTSet)
		addPrimary(exactDocsT...)

		if len(owners) == 0 && len(exactDocsT) == 0 {
			_, factB := idxB.FactDocs[p]
			_, factT := idxT.FactDocs[p]
			if !factB && !factT {
				signals = append(signals, SurfaceSignal{
					Kind:   SignalUnmappedContract,
					Path:   p,
					Reason: "contract has no owning module or fact doc link",
				})
			}
		}

		for _, u := range owners {
			impactedModSet[u] = struct{}{}
			if mcU, ok := cfgT.Modules[u]; ok && !mcU.DocsNone {
				if len(idxT.ModuleFactDocs[u]) == 0 {
					signals = append(signals, SurfaceSignal{
						Kind:   SignalUndocumentedModule,
						Module: u,
						Path:   p,
						Reason: "owning module of changed contract has 0 fact docs",
					})
				} else if !setsIntersect(idxT.ModuleFactDocs[u], exactDocsTSet) {
					// Ensure owning module's own docs are never masked by a consumer's exact link.
					addNoiseReduced(u, true)
				}
			}

			// Strict 1-hop propagation to direct consumers in B U T (surviving & !docs:none).
			for _, c := range consumers[u] {
				impactedModSet[c] = struct{}{}
				signals = append(signals, SurfaceSignal{
					Kind:     SignalUpstreamContractChanged,
					Module:   c,
					Upstream: u,
					Path:     p,
					Reason:   fmt.Sprintf("direct upstream %q contract %q changed", u, p),
				})
				if len(idxT.ModuleFactDocs[c]) == 0 {
					signals = append(signals, SurfaceSignal{
						Kind:   SignalUndocumentedModule,
						Module: c,
						Path:   p,
						Reason: "direct consumer module has 0 fact docs",
					})
				} else {
					addNoiseReduced(c, false)
				}
			}
		}
	}

	// Local module topology change (only changed modules, never repo-wide broadcast).
	if _, cfgChanged := diffSet[".mdf/config.yaml"]; cfgChanged {
		allMods := unionMapKeys(cfgB.Modules, cfgT.Modules)
		for _, m := range allMods {
			mcB, okB := cfgB.Modules[m]
			mcT, okT := cfgT.Modules[m]
			if !okT {
				impactedModSet[m] = struct{}{}
				continue
			}
			if mcT.DocsNone {
				if !okB || !moduleFactConfigEqual(mcB, mcT) {
					impactedModSet[m] = struct{}{}
				}
				continue
			}
			if !baseValid || !okB || !moduleFactConfigEqual(mcB, mcT) {
				impactedModSet[m] = struct{}{}
				signals = append(signals, SurfaceSignal{
					Kind:   SignalModuleTopologyChanged,
					Module: m,
					Reason: "module fact topology changed in .mdf/config.yaml",
				})
				if len(idxT.ModuleFactDocs[m]) == 0 {
					signals = append(signals, SurfaceSignal{
						Kind:   SignalUndocumentedModule,
						Module: m,
						Reason: "module with changed topology has 0 fact docs",
					})
				} else if ov := idxT.OverviewDocs[m]; len(ov) > 0 {
					addRelated(ov...)
				} else {
					addRelated(idxT.ModuleFactDocs[m]...)
				}
			}
		}
	}

	// === Dimension 4: PRIVATE_IMPL_FALLBACK (#35) & deleted unlinked private fallback ===
	for _, p := range s1.sourceCandidates() {
		if _, isCB := idxB.Contracts[p]; isCB {
			continue
		}
		if _, isCT := idxT.Contracts[p]; isCT {
			continue
		}
		modB := idxB.SourceModule[p]
		modT := idxT.SourceModule[p]
		_, inDiff := diffSet[p]
		if !inDiff && modB == modT {
			continue
		}

		impactedSrcSet[p] = struct{}{}
		exactDocsTSet := make(map[string]struct{})
		for _, d := range idxB.SourceExactDocs[p] {
			if _, ok := idxT.FactDocs[d]; ok {
				exactDocsTSet[d] = struct{}{}
			}
		}
		for _, d := range idxT.SourceExactDocs[p] {
			if _, ok := idxT.FactDocs[d]; ok {
				exactDocsTSet[d] = struct{}{}
			}
		}
		if len(exactDocsTSet) > 0 {
			addPrimary(sortedMapKeys(exactDocsTSet)...)
			if modB != "" {
				impactedModSet[modB] = struct{}{}
			}
			if modT != "" {
				impactedModSet[modT] = struct{}{}
			}
			continue
		}

		// No exact docs: fall back via B U T owning modules (including renamed module path match for deleted p).
		ownerSet := make(map[string]struct{})
		if modB != "" {
			ownerSet[modB] = struct{}{}
		}
		if modT != "" {
			ownerSet[modT] = struct{}{}
		}
		if _, existsT := treeT.Get(p); !existsT && modB != "" {
			if _, survives := cfgT.Modules[modB]; !survives {
				if renamed, ok := longestModulePathMatch(p, cfgT.Modules, true); ok {
					ownerSet[renamed] = struct{}{}
				}
			}
		}
		for _, m := range sortedMapKeys(ownerSet) {
			impactedModSet[m] = struct{}{}
			mcT, survives := cfgT.Modules[m]
			if !survives || candModSources[m] == 0 {
				continue
			}
			if mcT.DocsNone {
				continue
			}
			if len(idxT.ModuleFactDocs[m]) == 0 {
				signals = append(signals, SurfaceSignal{
					Kind:   SignalUndocumentedModule,
					Module: m,
					Path:   p,
					Reason: "module with changed source has 0 fact docs",
				})
				continue
			}
			addNoiseReduced(m, false)
			signals = append(signals, SurfaceSignal{
				Kind:   SignalPrivateImplFallback,
				Module: m,
				Path:   p,
			})
		}
	}

	// Unowned behavioral sources in T that are changed/new or under !baseValid.
	unownedBSet := sliceToSet(idxB.UnownedSources)
	for _, p := range idxT.UnownedSources {
		_, inDiff := diffSet[p]
		_, wasUnowned := unownedBSet[p]
		if inDiff || !wasUnowned || !baseValid {
			impactedSrcSet[p] = struct{}{}
			signals = append(signals, SurfaceSignal{
				Kind:   SignalUnownedSource,
				Path:   p,
				Reason: "behavioral source under source_roots is not owned by any declared module",
			})
		}
	}

	// === Dimension 5: review_rules ===
	if reviewRulesChanged {
		for _, d := range s1.diffs {
			if scope.MatchesAnyPrefix(d.Path, cfgB.ReviewRules) || scope.MatchesAnyPrefix(d.Path, cfgT.ReviewRules) {
				rep.changedRulePaths = append(rep.changedRulePaths, d.Path)
			}
		}
		if len(rep.changedRulePaths) == 0 {
			rep.changedRulePaths = []string{".mdf/config.yaml"}
		}
		signals = append(signals, SurfaceSignal{
			Kind:   SignalReviewRulesChanged,
			Reason: "review_rules configuration or files changed",
		})
	}
	rep.ReviewRules = rulesT

	// Finalize deduplicated, deterministic sets.
	for d := range primarySet {
		delete(relatedSet, d)
		delete(omittedSet, d)
	}
	for d := range relatedSet {
		delete(omittedSet, d)
	}

	rep.PrimaryDocs = sortedMapKeys(primarySet)
	rep.RelatedDocs = sortedMapKeys(relatedSet)
	rep.OmittedLeafDocs = sortedMapKeys(omittedSet)
	rep.DeletedFactDocs = sortedMapKeys(deletedFactSet)
	rep.ImpactedModules = sortedMapKeys(impactedModSet)
	for _, sm := range dirtySubmodules {
		impactedSrcSet[sm] = struct{}{}
	}
	rep.ImpactedSources = sortedMapKeys(impactedSrcSet)
	rep.Signals = dedupeSortSignals(signals)
	rep.ImpactNotice = ComputeImpactNotice(cfgT, changedFactDocs)

	// Docs-none-only final check: if zero docs, zero deleted docs, zero signals, and no dirty submodule -> EmptyScope!
	if len(rep.PrimaryDocs) == 0 && len(rep.RelatedDocs) == 0 && len(rep.DeletedFactDocs) == 0 &&
		len(rep.Signals) == 0 && !rep.SubmoduleDirty {
		rep.EmptyScope = true
		rep.Status = StatusPassed
		return analysisResult{report: rep, cfgB: cfgB, cfgT: cfgT, idxT: idxT}, nil
	}

	allImpactedDocs := make([]string, 0, len(rep.PrimaryDocs)+len(rep.RelatedDocs)+len(rep.DeletedFactDocs))
	allImpactedDocs = append(allImpactedDocs, rep.PrimaryDocs...)
	allImpactedDocs = append(allImpactedDocs, rep.RelatedDocs...)
	allImpactedDocs = append(allImpactedDocs, rep.DeletedFactDocs...)

	rep.FactDigest = computeFactDigest(digestInput{
		baseValid:       baseValid,
		cfgB:            cfgB,
		cfgT:            cfgT,
		treeB:           treeB,
		treeT:           treeT,
		impactedModules: rep.ImpactedModules,
		impactedPaths:   rep.ImpactedSources,
		impactedDocs:    allImpactedDocs,
		rulesB:          rulesB,
		rulesT:          rulesT,
	})

	return analysisResult{report: rep, cfgB: cfgB, cfgT: cfgT, idxT: idxT}, nil
}

// diffsPreserveFactStructure reports whether every diff modifies an existing regular file
// in place (no additions, deletions, or non-regular mode transitions), guaranteeing identical
// Pass-1 directory sets, ownership, and document classification on B and T when cfgB == cfgT.
func diffsPreserveFactStructure(diffs []gitprobe.TreeDiff) bool {
	for _, d := range diffs {
		if !d.FromExist || !d.ToExist || !factindex.IsRegularMode(d.From.Mode) || !factindex.IsRegularMode(d.To.Mode) {
			return false
		}
	}
	return true
}

// isDiffGuaranteedNonEmpty checks O(|diffs|) sufficient conditions proving Stage 2 will emit
// EmptyScope == false when cfgB == cfgT (strict subset of isStage2GuaranteedNonEmpty).
func isDiffGuaranteedNonEmpty(diffs []gitprobe.TreeDiff, cfg config.RepoConfig) bool {
	factRoots := cfg.FactRoots
	if len(factRoots) == 0 && !cfg.Present {
		factRoots = config.DefaultFactRoots
	}
	for _, d := range diffs {
		p := d.Path
		fromReg := d.FromExist && factindex.IsRegularMode(d.From.Mode)
		toReg := d.ToExist && factindex.IsRegularMode(d.To.Mode)
		if !fromReg && !toReg {
			continue
		}
		if scope.MatchesAnyPrefix(p, cfg.ReviewRules) {
			return true
		}
		isContract := scope.MatchesAnyPrefix(p, cfg.Contracts)
		if strings.HasSuffix(p, ".md") {
			isExplicitDoc := false
			for _, mc := range cfg.Modules {
				if scope.MatchesAnyPrefix(p, mc.Docs) {
					isExplicitDoc = true
					break
				}
			}
			isADR := p == "docs/context/adr" || strings.HasPrefix(p, "docs/context/adr/")
			defaultExcluded := isADR || scope.MatchesAnyPrefix(p, cfg.DisposableIgnored) || scope.IsExcludedDirForConfig(p, cfg)
			if isExplicitDoc || (scope.MatchesAnyPrefix(p, factRoots) && (isContract || !defaultExcluded)) {
				return true
			}
			continue
		}
		if isContract {
			if fromReg && !d.ToExist {
				return true
			}
			continue
		}
		if !toReg {
			continue
		}
		if scope.IsHardIsolated(p, true) || scope.MatchesAnyPrefix(p, cfg.DisposableIgnored) ||
			factindex.IsTestFile(p) || factindex.IsGeneratedFileForConfig(p, cfg) {
			continue
		}
		if mod, ok := longestModulePathMatch(p, cfg.Modules, true); ok {
			if mc, exists := cfg.Modules[mod]; exists && !mc.DocsNone {
				return true
			}
		} else if scope.MatchesAnyPrefix(p, cfg.SourceRoots) {
			return true
		}
	}
	return false
}

// diffsMayTouchFactDomain conservatively checks in O(|diffs|) whether any changed path
// could belong to FactDocs, Contracts, ReviewRules, SourceModule, or UnownedSources when cfgB == cfgT.
func diffsMayTouchFactDomain(diffs []gitprobe.TreeDiff, cfg config.RepoConfig) bool {
	factRoots := cfg.FactRoots
	if len(factRoots) == 0 && !cfg.Present {
		factRoots = config.DefaultFactRoots
	}
	for _, d := range diffs {
		p := d.Path
		if scope.MatchesAnyPrefix(p, cfg.Contracts) || scope.MatchesAnyPrefix(p, cfg.ReviewRules) {
			return true
		}
		if strings.HasSuffix(p, ".md") {
			for _, mc := range cfg.Modules {
				if scope.MatchesAnyPrefix(p, mc.Docs) {
					return true
				}
			}
			isADR := p == "docs/context/adr" || strings.HasPrefix(p, "docs/context/adr/")
			if scope.MatchesAnyPrefix(p, factRoots) && !isADR && !scope.MatchesAnyPrefix(p, cfg.DisposableIgnored) && !scope.IsExcludedDirForConfig(p, cfg) {
				return true
			}
			continue
		}
		if scope.IsHardIsolated(p, true) || scope.MatchesAnyPrefix(p, cfg.DisposableIgnored) || factindex.IsTestFile(p) || factindex.IsGeneratedFileForConfig(p, cfg) {
			continue
		}
		if scope.MatchesAnyPrefix(p, cfg.SourceRoots) {
			return true
		}
		for _, mc := range cfg.Modules {
			if scope.MatchesAnyPrefix(p, mc.EffectivePaths()) {
				return true
			}
		}
	}
	return false
}

// hasStage1FactTrigger implements the exact 5-condition Stage 1 filter immune to unrelated configs/files.
func hasStage1FactTrigger(
	diffSet map[string]gitprobe.TreeDiff,
	cfgB, cfgT config.RepoConfig,
	idxB, idxT *factindex.Index,
	baseValid bool,
	reviewRulesChanged bool,
	hasDirtySubmodule bool,
) bool {
	if reviewRulesChanged || hasDirtySubmodule {
		return true
	}
	// 1) FactDocs diff or symmetric difference.
	if !keySetsEqual(idxB.FactDocs, idxT.FactDocs) {
		return true
	}
	for p := range diffSet {
		if _, ok := idxB.FactDocs[p]; ok {
			return true
		}
		if _, ok := idxT.FactDocs[p]; ok {
			return true
		}
	}
	// 2) Contracts diff or symmetric difference (pure config contract add/remove).
	if !keySetsEqual(idxB.Contracts, idxT.Contracts) {
		return true
	}
	for p := range diffSet {
		if _, ok := idxB.Contracts[p]; ok {
			return true
		}
		if _, ok := idxT.Contracts[p]; ok {
			return true
		}
	}
	// 3) ReviewRules hit in diffSet (already covered if files changed, double-check prefix match).
	for p := range diffSet {
		if scope.MatchesAnyPrefix(p, cfgB.ReviewRules) || scope.MatchesAnyPrefix(p, cfgT.ReviewRules) {
			return true
		}
	}
	// 4) Behavioral source diff, ownership change, or newly unowned sources.
	unownedBSet := sliceToSet(idxB.UnownedSources)
	for _, p := range idxT.UnownedSources {
		if _, inDiff := diffSet[p]; inDiff {
			return true
		}
		if _, was := unownedBSet[p]; !was {
			return true
		}
	}
	for _, p := range idxB.UnownedSources {
		if _, inDiff := diffSet[p]; inDiff {
			return true
		}
	}
	for p := range diffSet {
		if _, ok := idxB.SourceModule[p]; ok {
			return true
		}
		if _, ok := idxT.SourceModule[p]; ok {
			return true
		}
	}
	if len(idxB.SourceModule) != len(idxT.SourceModule) {
		return true
	}
	for p, mB := range idxB.SourceModule {
		if mT, ok := idxT.SourceModule[p]; !ok || mT != mB {
			return true
		}
	}
	// 5) Module fact topology changed or corrupted base config.
	if _, cfgChanged := diffSet[".mdf/config.yaml"]; cfgChanged {
		if !baseValid {
			return true
		}
		for _, m := range unionMapKeys(cfgB.Modules, cfgT.Modules) {
			mcB, okB := cfgB.Modules[m]
			mcT, okT := cfgT.Modules[m]
			if okB != okT || !moduleFactConfigEqual(mcB, mcT) {
				// Pure internal docs:none module with 0 contracts and 0 surviving docs on both sides is immune.
				if okB && okT && mcB.DocsNone && mcT.DocsNone &&
					len(idxB.ModuleFactDocs[m]) == 0 && len(idxT.ModuleFactDocs[m]) == 0 {
					continue
				}
				return true
			}
		}
	}
	return false
}

// contractModules implements the R2 / R2-1 four-tier ordered fallback for a single view V:
//
//	Tier 1: Non-root module path longest exact-segment prefix (mc.Path != ".")
//	Tier 2: idxV.DocModules[p] explicit module fact-doc ownership
//	Tier 3: Root module mc.Path == "." fallback (sorted last-wins consistent with factindex)
//	Tier 4: External contract SourceExactDocs fallback, pruning transitive downstream consumers on cfgV DAG
func contractModules(
	p string,
	cfgV config.RepoConfig,
	idxV *factindex.Index,
	reachV map[string]map[string]bool,
) ([]string, int) {
	if _, ok := idxV.Contracts[p]; !ok {
		return nil, 0
	}

	// Tier 1: non-root module path longest prefix.
	if mod, ok := longestModulePathMatch(p, cfgV.Modules, false); ok {
		return []string{mod}, 1
	}

	// Tier 2: explicit module fact-doc ownership (never swallowed by path:"." root).
	if mods := idxV.DocModules[p]; len(mods) > 0 {
		return sortedUnique(mods), 2
	}

	// Tier 3: root module (path == ".") fallback.
	if rootMod, ok := rootModuleMatch(cfgV.Modules); ok {
		return []string{rootMod}, 3
	}

	// Tier 4: unowned external contract exact-reference fallback, pruning downstream consumers.
	rawRefSet := make(map[string]struct{})
	for _, d := range idxV.SourceExactDocs[p] {
		for _, m := range idxV.DocModules[d] {
			if _, exists := cfgV.Modules[m]; exists {
				rawRefSet[m] = struct{}{}
			}
		}
	}
	if len(rawRefSet) == 0 {
		return nil, 4
	}
	rawRefs := sortedMapKeys(rawRefSet)
	var kept []string
	for _, m := range rawRefs {
		pruned := false
		for _, u := range rawRefs {
			if u != m && reachV[m][u] {
				pruned = true
				break
			}
		}
		if !pruned {
			kept = append(kept, m)
		}
	}
	return kept, 4
}

// mergeContractOwners merges B and T single-view contract owners.
// Explicit owners (Tier 1-3 on either side) are kept unconditionally; pure Tier-4 external
// candidates are pruned only under the asymmetric acyclic condition (reach_V(m, u) && !reach_{D^+}(u, m))
// so cross-version dependency reversals never mutually eliminate both sides.
func mergeContractOwners(
	ownersB []string, tierB int,
	ownersT []string, tierT int,
	reachB, reachT, reachUnion map[string]map[string]bool,
) []string {
	uSet := make(map[string]struct{}, len(ownersB)+len(ownersT))
	for _, m := range ownersB {
		uSet[m] = struct{}{}
	}
	for _, m := range ownersT {
		uSet[m] = struct{}{}
	}
	if len(uSet) == 0 {
		return nil
	}
	allU := sortedMapKeys(uSet)

	keep := make(map[string]struct{}, len(allU))
	// Explicit Tier 1-3 owners are kept unconditionally.
	if tierB >= 1 && tierB <= 3 {
		for _, m := range ownersB {
			keep[m] = struct{}{}
		}
	}
	if tierT >= 1 && tierT <= 3 {
		for _, m := range ownersT {
			keep[m] = struct{}{}
		}
	}
	// Pure Tier-4 candidates checked asymmetrically against union reachability D^+.
	checkTier4 := func(cands []string, reachV map[string]map[string]bool) {
		for _, m := range cands {
			if _, already := keep[m]; already {
				continue
			}
			eliminated := false
			for _, u := range allU {
				if u != m && reachV[m][u] && !reachUnion[u][m] {
					eliminated = true
					break
				}
			}
			if !eliminated {
				keep[m] = struct{}{}
			}
		}
	}
	if tierB == 4 {
		checkTier4(ownersB, reachB)
	}
	if tierT == 4 {
		checkTier4(ownersT, reachT)
	}
	return sortedMapKeys(keep)
}

func longestModulePathMatch(p string, mods map[string]config.ModuleConfig, includeRoot bool) (string, bool) {
	bestMod := ""
	bestDepth := -1
	for _, name := range sortedMapKeys(mods) {
		for _, mp := range mods[name].EffectivePaths() {
			if mp == "" {
				continue
			}
			if mp == "." {
				if !includeRoot {
					continue
				}
				if bestDepth <= 0 {
					bestDepth = 0
					bestMod = name
				}
				continue
			}
			if !scope.PathMatchesPrefix(p, mp) {
				continue
			}
			depth := strings.Count(mp, "/") + 1
			if depth >= bestDepth {
				bestDepth = depth
				bestMod = name
			}
		}
	}
	return bestMod, bestDepth >= 0
}

func rootModuleMatch(mods map[string]config.ModuleConfig) (string, bool) {
	rootMod := ""
	found := false
	// Sorted iteration last-wins matches factindex/index.go segTrie.insert semantics.
	for _, name := range sortedMapKeys(mods) {
		for _, mp := range mods[name].EffectivePaths() {
			if mp == "." {
				rootMod = name
				found = true
			}
		}
	}
	return rootMod, found
}

func buildReachability(mods map[string]config.ModuleConfig) map[string]map[string]bool {
	reach := make(map[string]map[string]bool, len(mods))
	for m := range mods {
		visited := make(map[string]bool)
		queue := append([]string(nil), mods[m].DependsOn...)
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if visited[cur] {
				continue
			}
			visited[cur] = true
			if mc, ok := mods[cur]; ok {
				queue = append(queue, mc.DependsOn...)
			}
		}
		reach[m] = visited
	}
	return reach
}

func buildUnionReachability(modsB, modsT map[string]config.ModuleConfig) map[string]map[string]bool {
	adj := make(map[string]map[string]struct{})
	addEdges := func(mods map[string]config.ModuleConfig) {
		for m, mc := range mods {
			if adj[m] == nil {
				adj[m] = make(map[string]struct{})
			}
			for _, dep := range mc.DependsOn {
				adj[m][dep] = struct{}{}
				if adj[dep] == nil {
					adj[dep] = make(map[string]struct{})
				}
			}
		}
	}
	addEdges(modsB)
	addEdges(modsT)

	reach := make(map[string]map[string]bool, len(adj))
	for m := range adj {
		visited := make(map[string]bool)
		queue := make([]string, 0, len(adj[m]))
		for dep := range adj[m] {
			queue = append(queue, dep)
		}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if visited[cur] {
				continue
			}
			visited[cur] = true
			for next := range adj[cur] {
				if !visited[next] {
					queue = append(queue, next)
				}
			}
		}
		reach[m] = visited
	}
	return reach
}

func buildDirectConsumers(modsB, modsT map[string]config.ModuleConfig) map[string][]string {
	revSet := make(map[string]map[string]struct{})
	add := func(mods map[string]config.ModuleConfig) {
		for consumer, mc := range mods {
			mcT, survives := modsT[consumer]
			if !survives || mcT.DocsNone {
				continue
			}
			for _, up := range mc.DependsOn {
				if revSet[up] == nil {
					revSet[up] = make(map[string]struct{})
				}
				revSet[up][consumer] = struct{}{}
			}
		}
	}
	add(modsB)
	add(modsT)

	out := make(map[string][]string, len(revSet))
	for up, set := range revSet {
		out[up] = sortedMapKeys(set)
	}
	return out
}

func moduleNoiseReducedTargets(idx *factindex.Index, mod string) (keep, omitted []string) {
	docs := idx.ModuleFactDocs[mod]
	if len(docs) <= 1 {
		return append([]string(nil), docs...), nil
	}
	keepSet := make(map[string]struct{}, len(idx.OverviewDocs[mod])+2)
	for _, d := range idx.OverviewDocs[mod] {
		keepSet[d] = struct{}{}
	}
	for _, d := range docs {
		for _, s := range idx.DocExactSources[d] {
			if _, isContract := idx.Contracts[s]; isContract {
				keepSet[d] = struct{}{}
				break
			}
		}
	}
	if len(keepSet) == 0 {
		return append([]string(nil), docs...), nil
	}
	for _, d := range docs {
		if _, ok := keepSet[d]; ok {
			keep = append(keep, d)
		} else {
			omitted = append(omitted, d)
		}
	}
	return keep, omitted
}

func collectDirtySubmodules(diffs []gitprobe.TreeDiff, cfgB, cfgT config.RepoConfig) []string {
	var out []string
	for _, d := range diffs {
		if !d.ToExist || !d.To.SubmoduleDirty {
			continue
		}
		if scope.MatchesAnyPrefix(d.Path, cfgB.Contracts) ||
			scope.MatchesAnyPrefix(d.Path, cfgT.Contracts) ||
			scope.MatchesAnyPrefix(d.Path, cfgB.SourceRoots) ||
			scope.MatchesAnyPrefix(d.Path, cfgT.SourceRoots) ||
			scope.MatchesAnyPrefix(d.Path, cfgB.FactRoots) ||
			scope.MatchesAnyPrefix(d.Path, cfgT.FactRoots) ||
			!scope.IsHardIsolated(d.Path, true) {
			out = append(out, d.Path)
		}
	}
	return sortedUnique(out)
}

func collectTreeRefs(tree gitprobe.TreeView, prefixes []string) []scope.TreeRef {
	if len(prefixes) == 0 {
		return nil
	}
	seen := make(map[string]scope.TreeRef)
	for _, pref := range sortedUnique(prefixes) {
		tree.ForEachPrefix(pref, func(p string, e gitprobe.TreeEntry) {
			seen[p] = scope.TreeRef{Path: p, Mode: e.Mode, OID: e.OID}
		})
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]scope.TreeRef, 0, len(seen))
	for _, ref := range seen {
		out = append(out, ref)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func moduleFactConfigEqual(a, b config.ModuleConfig) bool {
	return equalStringSlices(a.EffectivePaths(), b.EffectivePaths()) &&
		a.DocsNone == b.DocsNone &&
		equalStringSlices(sortedUnique(a.Docs), sortedUnique(b.Docs)) &&
		equalStringSlices(sortedUnique(a.DependsOn), sortedUnique(b.DependsOn))
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equalTreeRefs(a, b []scope.TreeRef) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func keySetsEqual(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func unionMapKeys[V any](a, b map[string]V) []string {
	m := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		m[k] = struct{}{}
	}
	for k := range b {
		m[k] = struct{}{}
	}
	return sortedMapKeys(m)
}

func sortedMapKeys[V any](m map[string]V) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sliceToSet(items []string) map[string]struct{} {
	m := make(map[string]struct{}, len(items))
	for _, it := range items {
		m[it] = struct{}{}
	}
	return m
}

func setsIntersect(items []string, set map[string]struct{}) bool {
	for _, it := range items {
		if _, ok := set[it]; ok {
			return true
		}
	}
	return false
}

func firstOrEmpty(items []string) string {
	if len(items) == 0 {
		return ""
	}
	return items[0]
}

func dedupeSortSignals(in []SurfaceSignal) []SurfaceSignal {
	if len(in) == 0 {
		return nil
	}
	sort.Slice(in, func(i, j int) bool {
		a, b := in[i], in[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Module != b.Module {
			return a.Module < b.Module
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.Upstream != b.Upstream {
			return a.Upstream < b.Upstream
		}
		return a.Reason < b.Reason
	})
	out := make([]SurfaceSignal, 0, len(in))
	for _, s := range in {
		if len(out) > 0 {
			prev := out[len(out)-1]
			if prev.Kind == s.Kind && prev.Module == s.Module && prev.Path == s.Path &&
				prev.Upstream == s.Upstream && prev.Reason == s.Reason &&
				prev.DocTouchedOnBranch == s.DocTouchedOnBranch &&
				equalStringSlices(prev.SurvivingDocs, s.SurvivingDocs) {
				continue
			}
		}
		out = append(out, s)
	}
	return out
}
