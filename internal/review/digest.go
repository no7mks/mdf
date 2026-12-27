package review

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"sort"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/scope"
)

const digestDomainV1 = "mdf.review.v1"

// ReferenceFile represents a zero-net-delta P_our file surfaced as read-only context
// because of upstream contract, local contract, or module dependency interaction.
type ReferenceFile struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
	Module string `json:"module,omitempty"`
}

// RuleDelta captures a changed review_rules entry between S_0 and the current candidate.
type RuleDelta struct {
	Path     string
	BaseMode string
	BaseOID  string
	CandMode string
	CandOID  string
}

type classifiedEntry struct {
	Entry  scope.CodeReviewEntry
	Reason string
	Module string
}

type classificationResult struct {
	Changed                  []classifiedEntry
	Reference                []ReferenceFile
	UnchangedCount           int
	ChangedRuleDiffs         []RuleDelta
	UpstreamChangedContracts []string
}

func (c classificationResult) ChangedPaths() []string {
	out := make([]string, 0, len(c.Changed))
	for _, ch := range c.Changed {
		out = append(out, ch.Entry.Path)
	}
	sort.Strings(out)
	return out
}

// ComputeCodeDigest computes the deterministic SHA-256 code_digest ("sha256:<64-hex>")
// over P_our dual-end tuples, relevant BaseContracts, and effective ReviewRules
// (with explicit MISSING tombstones for unmatched rule prefixes). HEAD commit SHA is excluded.
func ComputeCodeDigest(
	changed []scope.CodeReviewEntry,
	baseContracts []scope.TreeRef,
	rulePrefixes []string,
	reviewRules []scope.TreeRef,
) string {
	h := sha256.New()
	writeLP := func(s string) {
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(s)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(s))
	}
	writeBool := func(b bool) {
		if b {
			_, _ = h.Write([]byte{1})
		} else {
			_, _ = h.Write([]byte{0})
		}
	}

	writeLP(digestDomainV1)

	sortedChanged := append([]scope.CodeReviewEntry(nil), changed...)
	sort.Slice(sortedChanged, func(i, j int) bool { return sortedChanged[i].Path < sortedChanged[j].Path })
	writeLP("P_OUR")
	for _, e := range sortedChanged {
		writeLP(e.Path)
		writeLP(e.BaseMode)
		writeLP(e.BaseOID)
		writeLP(e.CandMode)
		writeLP(e.CandOID)
		writeBool(e.SubmoduleDirty)
	}

	sortedContracts := append([]scope.TreeRef(nil), baseContracts...)
	sort.Slice(sortedContracts, func(i, j int) bool { return sortedContracts[i].Path < sortedContracts[j].Path })
	writeLP("BASE_CONTRACTS")
	for _, c := range sortedContracts {
		writeLP(c.Path)
		writeLP(c.Mode)
		writeLP(c.OID)
	}

	sortedPrefixes := sortedUniqueStrings(rulePrefixes)
	sortedRules := append([]scope.TreeRef(nil), reviewRules...)
	sort.Slice(sortedRules, func(i, j int) bool { return sortedRules[i].Path < sortedRules[j].Path })
	writeLP("REVIEW_RULES")
	for _, pref := range sortedPrefixes {
		writeLP("PREFIX:" + pref)
		matched := false
		for _, r := range sortedRules {
			if scope.PathMatchesPrefix(r.Path, pref) {
				matched = true
				break
			}
		}
		if !matched {
			writeLP("MISSING")
		}
	}
	for _, r := range sortedRules {
		writeLP(r.Path)
		writeLP(r.Mode)
		writeLP(r.OID)
	}

	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

type relevantContractScope struct {
	retainAll bool
	mInteract map[string]struct{}
	mods      map[string]config.ModuleConfig
}

func buildRelevantContractScope(
	entries []scope.CodeReviewEntry,
	candCfg, baseCfg config.RepoConfig,
) relevantContractScope {
	allContractPrefixes := append(append([]string(nil), candCfg.Contracts...), baseCfg.Contracts...)
	mOur := make(map[string]struct{})
	hasUnownedNonContract := false
	for _, e := range entries {
		mods := matchModulesByPath(e.Path, candCfg.Modules)
		if len(mods) == 0 {
			if !scope.MatchesAnyPrefix(e.Path, allContractPrefixes) {
				hasUnownedNonContract = true
			}
			continue
		}
		for _, m := range mods {
			mOur[m] = struct{}{}
		}
	}
	if hasUnownedNonContract {
		return relevantContractScope{retainAll: true, mods: candCfg.Modules}
	}
	seeds := sortedMapKeys(mOur)
	mInteract := make(map[string]struct{}, len(seeds))
	for _, m := range seeds {
		mInteract[m] = struct{}{}
	}
	for _, m := range forwardClosure(seeds, candCfg.Modules) {
		mInteract[m] = struct{}{}
	}
	for _, m := range reverseClosure(seeds, candCfg.Modules) {
		mInteract[m] = struct{}{}
	}
	return relevantContractScope{mInteract: mInteract, mods: candCfg.Modules}
}

func (s relevantContractScope) includes(contractPath string) bool {
	if s.retainAll {
		return true
	}
	owned := matchModulesByPath(contractPath, s.mods)
	if len(owned) == 0 {
		return true
	}
	for _, m := range owned {
		if _, ok := s.mInteract[m]; ok {
			return true
		}
	}
	return false
}

// pruneRelevantBaseContracts filters BaseContracts to global unowned contracts plus
// module contracts owned by M_interact = M_our ∪ forwardClosure(M_our) ∪ reverseClosure(M_our).
// If any non-contract P_our path is unowned by any module (e.g. root go.mod/Makefile), all
// BaseContracts are conservatively retained.
func pruneRelevantBaseContracts(
	changed []scope.CodeReviewEntry,
	baseContracts []scope.TreeRef,
	candCfg, baseCfg config.RepoConfig,
) []scope.TreeRef {
	if len(baseContracts) == 0 {
		return nil
	}
	sortedBase := append([]scope.TreeRef(nil), baseContracts...)
	sort.Slice(sortedBase, func(i, j int) bool { return sortedBase[i].Path < sortedBase[j].Path })

	relScope := buildRelevantContractScope(changed, candCfg, baseCfg)
	if relScope.retainAll {
		return sortedBase
	}
	out := make([]scope.TreeRef, 0, len(sortedBase))
	for _, c := range sortedBase {
		if relScope.includes(c.Path) {
			out = append(out, c)
		}
	}
	return out
}

type relevantRuleScope struct {
	mOur map[string]struct{}
	mods map[string]config.ModuleConfig
}

func buildRelevantRuleScope(entries []scope.CodeReviewEntry, mods map[string]config.ModuleConfig) relevantRuleScope {
	mOur := make(map[string]struct{})
	for _, e := range entries {
		for _, m := range matchModulesByPath(e.Path, mods) {
			mOur[m] = struct{}{}
		}
	}
	return relevantRuleScope{mOur: mOur, mods: mods}
}

func (s relevantRuleScope) includes(rulePath string) bool {
	owned := matchModulesByPath(rulePath, s.mods)
	if len(owned) == 0 {
		return true
	}
	return intersectsModules(owned, s.mOur)
}

// pruneRelevantReviewRules filters review_rules prefixes and matched files to
// global unowned rules plus module-local rules owned by M_our.
func pruneRelevantReviewRules(
	entries []scope.CodeReviewEntry,
	rulePrefixes []string,
	reviewRules []scope.TreeRef,
	mods map[string]config.ModuleConfig,
) ([]string, []scope.TreeRef) {
	rs := buildRelevantRuleScope(entries, mods)
	var prefixes []string
	for _, pref := range sortedUniqueStrings(rulePrefixes) {
		if rs.includes(pref) {
			prefixes = append(prefixes, pref)
		}
	}
	var rules []scope.TreeRef
	for _, r := range reviewRules {
		if rs.includes(r.Path) {
			rules = append(rules, r)
		}
	}
	sort.Slice(rules, func(i, j int) bool { return rules[i].Path < rules[j].Path })
	return prefixes, rules
}

// classifyIncremental performs orthogonal 3-way classification (changed D / reference R / unchanged)
// relative to the last reviewed snapshot S_0. fullEntries is the un-narrowed current P_our used to
// detect real path withdrawals and contract pruning scope even under narrow diagnostic filtering.
func classifyIncremental(
	entries []scope.CodeReviewEntry,
	fullEntries []scope.CodeReviewEntry,
	relContracts []scope.TreeRef,
	candCfg, baseCfg config.RepoConfig,
	curRules []scope.TreeRef,
	prevSnap *ReviewedSnapshot,
	findings []Finding,
) classificationResult {
	sortedEntries := append([]scope.CodeReviewEntry(nil), entries...)
	sort.Slice(sortedEntries, func(i, j int) bool { return sortedEntries[i].Path < sortedEntries[j].Path })

	if prevSnap == nil {
		changed := make([]classifiedEntry, 0, len(sortedEntries))
		for _, e := range sortedEntries {
			reason := "initial_or_full"
			if e.SubmoduleDirty {
				reason = "submodule_dirty"
			}
			changed = append(changed, classifiedEntry{
				Entry:  e,
				Reason: reason,
				Module: primaryModuleForPath(e.Path, candCfg.Modules),
			})
		}
		return classificationResult{Changed: changed}
	}

	prevEntries := make(map[string]scope.CodeReviewEntry, len(prevSnap.Entries))
	for _, pe := range prevSnap.Entries {
		prevEntries[pe.Path] = pe
	}

	curFullPaths := make(map[string]struct{}, len(fullEntries))
	for _, e := range fullEntries {
		curFullPaths[e.Path] = struct{}{}
	}
	allContractPrefixes := append(append([]string(nil), candCfg.Contracts...), baseCfg.Contracts...)
	var withdrawn []scope.CodeReviewEntry
	wMods := make(map[string]struct{})
	wContractAffected := make(map[string]struct{})
	wGlobalContract := false
	for _, pe := range prevSnap.Entries {
		if _, ok := curFullPaths[pe.Path]; ok {
			continue
		}
		withdrawn = append(withdrawn, pe)
		mods := matchModulesByPath(pe.Path, candCfg.Modules)
		if len(mods) == 0 {
			mods = matchModulesByPath(pe.Path, baseCfg.Modules)
		}
		for _, m := range mods {
			wMods[m] = struct{}{}
		}
		if scope.MatchesAnyPrefix(pe.Path, allContractPrefixes) {
			if len(mods) == 0 {
				wGlobalContract = true
			} else {
				for _, m := range mods {
					wContractAffected[m] = struct{}{}
				}
				for _, m := range reverseClosure(mods, candCfg.Modules) {
					wContractAffected[m] = struct{}{}
				}
			}
		}
	}

	openPaths := make(map[string]struct{})
	for _, f := range findings {
		if f.Status == FindingOpen && f.Path != "" {
			openPaths[f.Path] = struct{}{}
		}
	}

	// Detect review_rules changes (content deltas + prefix list changes) while ignoring cross-round pruning shifts.
	prevRuleScope := buildRelevantRuleScope(prevSnap.Entries, candCfg.Modules)
	curRuleScope := buildRelevantRuleScope(fullEntries, candCfg.Modules)
	curRelRulePrefixes, curRelRules := pruneRelevantReviewRules(fullEntries, candCfg.ReviewRules, curRules, candCfg.Modules)
	globalRuleChanged, localRuleMods, ruleDiffs := diffScopedReviewRules(prevSnap.RulePrefixes, prevSnap.ReviewRules, curRelRulePrefixes, curRelRules, prevRuleScope, curRuleScope, candCfg.Modules)

	// Detect upstream BaseContracts changes while ignoring cross-round pruning scope shifts.
	prevRelScope := buildRelevantContractScope(prevSnap.Entries, candCfg, baseCfg)
	curRelScope := buildRelevantContractScope(fullEntries, candCfg, baseCfg)
	globalUpstreamChanged, upstreamAffectedMods, upstreamChangedPaths := diffBaseContracts(prevSnap.BaseContracts, relContracts, prevRelScope, curRelScope, candCfg.Modules)

	// Pass 1: identify changed (D).
	var changed []classifiedEntry
	var remaining []scope.CodeReviewEntry
	dMods := make(map[string]struct{})
	dContractAffected := make(map[string]struct{})
	globalChangedContract := false
	addChanged := func(e scope.CodeReviewEntry, reason string) {
		mods := matchModulesByPath(e.Path, candCfg.Modules)
		for _, m := range mods {
			dMods[m] = struct{}{}
		}
		if scope.MatchesAnyPrefix(e.Path, candCfg.Contracts) {
			if len(mods) == 0 {
				globalChangedContract = true
			} else {
				for _, m := range mods {
					dContractAffected[m] = struct{}{}
				}
				for _, m := range reverseClosure(mods, candCfg.Modules) {
					dContractAffected[m] = struct{}{}
				}
			}
		}
		changed = append(changed, classifiedEntry{
			Entry:  e,
			Reason: reason,
			Module: primaryModuleForPath(e.Path, candCfg.Modules),
		})
	}

	for _, e := range sortedEntries {
		reason := ""
		prev, existed := prevEntries[e.Path]
		switch {
		case e.SubmoduleDirty:
			reason = "submodule_dirty"
		case !existed || e.CandMode != prev.CandMode || e.CandOID != prev.CandOID:
			reason = "cand_blob_changed"
		case e.BaseMode != prev.BaseMode || e.BaseOID != prev.BaseOID:
			reason = "base_blob_changed"
		case hasKey(openPaths, e.Path):
			reason = "open_finding"
		case globalRuleChanged || intersectsModules(matchModulesByPath(e.Path, candCfg.Modules), localRuleMods):
			reason = "review_rules_changed"
		}
		if reason != "" {
			addChanged(e, reason)
		} else {
			remaining = append(remaining, e)
		}
	}

	// Pure partial withdrawal: previously reviewed path(s) left P_our while current P_our remains
	// non-empty and blob-unchanged. Promote the minimal withdrawal-impacted remaining subset
	// (same module / withdrawn contract consumers -> direct dependency neighbors -> full remaining
	// net-diff fallback) to Changed so reviewers inspect real current net diffs for the new digest.
	if len(changed) == 0 && len(withdrawn) > 0 && len(remaining) > 0 {
		promote := func(match func(scope.CodeReviewEntry) bool) {
			var kept []scope.CodeReviewEntry
			for _, e := range remaining {
				if match(e) {
					addChanged(e, "scope_withdrawn")
				} else {
					kept = append(kept, e)
				}
			}
			remaining = kept
		}
		promote(func(e scope.CodeReviewEntry) bool {
			mods := matchModulesByPath(e.Path, candCfg.Modules)
			return wGlobalContract || intersectsModules(mods, wMods) || intersectsModules(mods, wContractAffected)
		})
		if len(changed) == 0 && len(wMods) > 0 {
			wNeighbors := directNeighborModules(wMods, candCfg.Modules)
			promote(func(e scope.CodeReviewEntry) bool {
				return intersectsModules(matchModulesByPath(e.Path, candCfg.Modules), wNeighbors)
			})
		}
		if len(changed) == 0 {
			promote(func(scope.CodeReviewEntry) bool { return true })
		}
	}

	// Direct forward & reverse dependency neighbors of changed and withdrawn modules.
	neighborSeeds := make(map[string]struct{}, len(dMods)+len(wMods))
	for m := range dMods {
		neighborSeeds[m] = struct{}{}
	}
	for m := range wMods {
		neighborSeeds[m] = struct{}{}
	}
	directInteract := directNeighborModules(neighborSeeds, candCfg.Modules)
	if wGlobalContract {
		globalChangedContract = true
	}
	for m := range wContractAffected {
		dContractAffected[m] = struct{}{}
	}

	// Pass 2: split remaining into reference (R) vs unchanged.
	var refs []ReferenceFile
	unchangedCount := 0
	for _, e := range remaining {
		mods := matchModulesByPath(e.Path, candCfg.Modules)
		refReason := ""
		switch {
		case globalUpstreamChanged || intersectsModules(mods, upstreamAffectedMods) ||
			(len(mods) == 0 && len(upstreamChangedPaths) > 0 && !scope.MatchesAnyPrefix(e.Path, allContractPrefixes)):
			refReason = "upstream_contract_changed"
		case globalChangedContract || intersectsModules(mods, dContractAffected):
			refReason = "contract_changed"
		case intersectsModules(mods, directInteract):
			refReason = "module_interaction"
		}
		if refReason != "" {
			refs = append(refs, ReferenceFile{
				Path:   e.Path,
				Reason: refReason,
				Module: primaryModuleForPath(e.Path, candCfg.Modules),
			})
		} else {
			unchangedCount++
		}
	}

	return classificationResult{
		Changed:                  changed,
		Reference:                refs,
		UnchangedCount:           unchangedCount,
		ChangedRuleDiffs:         ruleDiffs,
		UpstreamChangedContracts: upstreamChangedPaths,
	}
}

func diffReviewRules(
	prevPrefixes []string,
	prevRules []scope.TreeRef,
	curPrefixes []string,
	curRules []scope.TreeRef,
	mods map[string]config.ModuleConfig,
) (globalChanged bool, localMods map[string]struct{}, deltas []RuleDelta) {
	all := relevantRuleScope{}
	return diffScopedReviewRules(prevPrefixes, prevRules, curPrefixes, curRules, all, all, mods)
}

func diffScopedReviewRules(
	prevPrefixes []string,
	prevRules []scope.TreeRef,
	curPrefixes []string,
	curRules []scope.TreeRef,
	prevScope, curScope relevantRuleScope,
	mods map[string]config.ModuleConfig,
) (globalChanged bool, localMods map[string]struct{}, deltas []RuleDelta) {
	localMods = make(map[string]struct{})
	prevMap := make(map[string]scope.TreeRef, len(prevRules))
	for _, r := range prevRules {
		prevMap[r.Path] = r
	}
	curMap := make(map[string]scope.TreeRef, len(curRules))
	for _, r := range curRules {
		curMap[r.Path] = r
	}

	allPaths := make(map[string]struct{}, len(prevMap)+len(curMap))
	for p := range prevMap {
		allPaths[p] = struct{}{}
	}
	for p := range curMap {
		allPaths[p] = struct{}{}
	}
	for _, p := range sortedMapKeys(allPaths) {
		pr, pOK := prevMap[p]
		cr, cOK := curMap[p]
		if pOK && cOK {
			if pr.Mode == cr.Mode && pr.OID == cr.OID {
				continue
			}
		} else if !pOK {
			if !prevScope.includes(p) {
				continue
			}
		} else {
			if !curScope.includes(p) {
				continue
			}
		}
		deltas = append(deltas, RuleDelta{
			Path:     p,
			BaseMode: pr.Mode,
			BaseOID:  pr.OID,
			CandMode: cr.Mode,
			CandOID:  cr.OID,
		})
		owned := matchModulesByPath(p, mods)
		if len(owned) == 0 {
			globalChanged = true
		} else {
			for _, m := range owned {
				localMods[m] = struct{}{}
			}
		}
	}

	// Prefix list changes (e.g., adding/removing an unmatched rule prefix).
	prevPrefSet := toStringSet(prevPrefixes)
	curPrefSet := toStringSet(curPrefixes)
	for pref := range prevPrefSet {
		if _, ok := curPrefSet[pref]; !ok {
			if !curScope.includes(pref) {
				continue
			}
			owned := matchModulesByPath(pref, mods)
			if len(owned) == 0 {
				globalChanged = true
			} else {
				for _, m := range owned {
					localMods[m] = struct{}{}
				}
			}
		}
	}
	for pref := range curPrefSet {
		if _, ok := prevPrefSet[pref]; !ok {
			if !prevScope.includes(pref) {
				continue
			}
			owned := matchModulesByPath(pref, mods)
			if len(owned) == 0 {
				globalChanged = true
			} else {
				for _, m := range owned {
					localMods[m] = struct{}{}
				}
			}
		}
	}
	return globalChanged, localMods, deltas
}

func diffBaseContracts(
	prevContracts, curContracts []scope.TreeRef,
	prevScope, curScope relevantContractScope,
	mods map[string]config.ModuleConfig,
) (globalChanged bool, affectedMods map[string]struct{}, changedPaths []string) {
	affectedMods = make(map[string]struct{})
	prevMap := make(map[string]scope.TreeRef, len(prevContracts))
	for _, c := range prevContracts {
		prevMap[c.Path] = c
	}
	curMap := make(map[string]scope.TreeRef, len(curContracts))
	for _, c := range curContracts {
		curMap[c.Path] = c
	}

	all := make(map[string]struct{}, len(prevMap)+len(curMap))
	for p := range prevMap {
		all[p] = struct{}{}
	}
	for p := range curMap {
		all[p] = struct{}{}
	}
	for _, p := range sortedMapKeys(all) {
		pc, pOK := prevMap[p]
		cc, cOK := curMap[p]
		if pOK && cOK {
			if pc.Mode == cc.Mode && pc.OID == cc.OID {
				continue
			}
		} else if !pOK {
			// Only report a contract absent from prevSnap as newly added if prevSnap's
			// interactive scope would have retained it (otherwise it was merely pruned).
			if !prevScope.includes(p) {
				continue
			}
		} else {
			// Only report a contract absent from curContracts as deleted if the current
			// interactive scope would still retain it (otherwise it was merely pruned).
			if !curScope.includes(p) {
				continue
			}
		}
		changedPaths = append(changedPaths, p)
		owned := matchModulesByPath(p, mods)
		if len(owned) == 0 {
			globalChanged = true
		} else {
			for _, m := range owned {
				affectedMods[m] = struct{}{}
			}
			for _, m := range reverseClosure(owned, mods) {
				affectedMods[m] = struct{}{}
			}
			for _, m := range forwardClosure(owned, mods) {
				affectedMods[m] = struct{}{}
			}
		}
	}
	return globalChanged, affectedMods, changedPaths
}

func matchModulesByPath(p string, mods map[string]config.ModuleConfig) []string {
	var out []string
	for name, mod := range mods {
		if scope.MatchesAnyPrefix(p, mod.EffectivePaths()) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func primaryModuleForPath(p string, mods map[string]config.ModuleConfig) string {
	matched := matchModulesByPath(p, mods)
	if len(matched) == 0 {
		return "_unowned"
	}
	// Prefer deepest matching path prefix, then lexicographical name.
	best := ""
	bestLen := -1
	for _, name := range matched {
		for _, mp := range mods[name].EffectivePaths() {
			if !scope.PathMatchesPrefix(p, mp) {
				continue
			}
			mlen := len(mp)
			if mp == "." {
				mlen = 0
			}
			if mlen > bestLen {
				best = name
				bestLen = mlen
			}
		}
	}
	return best
}

func forwardClosure(seeds []string, mods map[string]config.ModuleConfig) []string {
	return traverseMods(seeds, mods, func(m string) []string { return mods[m].DependsOn })
}

func reverseClosure(seeds []string, mods map[string]config.ModuleConfig) []string {
	rev := make(map[string][]string, len(mods))
	for name, mod := range mods {
		for _, dep := range mod.DependsOn {
			rev[dep] = append(rev[dep], name)
		}
	}
	return traverseMods(seeds, mods, func(m string) []string { return rev[m] })
}

func traverseMods(seeds []string, mods map[string]config.ModuleConfig, next func(string) []string) []string {
	if len(seeds) == 0 {
		return nil
	}
	visited := make(map[string]struct{}, len(seeds))
	queue := make([]string, 0, len(seeds))
	enqueue := func(m string) {
		if _, ok := mods[m]; !ok {
			return
		}
		if _, seen := visited[m]; !seen {
			visited[m] = struct{}{}
			queue = append(queue, m)
		}
	}
	for _, s := range seeds {
		enqueue(s)
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, nb := range next(cur) {
			enqueue(nb)
		}
	}
	return sortedMapKeys(visited)
}

func directNeighborModules(dMods map[string]struct{}, mods map[string]config.ModuleConfig) map[string]struct{} {
	out := make(map[string]struct{}, len(dMods)*2)
	for m := range dMods {
		out[m] = struct{}{}
		for _, dep := range mods[m].DependsOn {
			out[dep] = struct{}{}
		}
	}
	for name, mod := range mods {
		for _, dep := range mod.DependsOn {
			if _, ok := dMods[dep]; ok {
				out[name] = struct{}{}
				break
			}
		}
	}
	return out
}

func intersectsModules(list []string, set map[string]struct{}) bool {
	for _, m := range list {
		if _, ok := set[m]; ok {
			return true
		}
	}
	return false
}

func hasKey(set map[string]struct{}, k string) bool {
	_, ok := set[k]
	return ok
}

func toStringSet(items []string) map[string]struct{} {
	m := make(map[string]struct{}, len(items))
	for _, it := range items {
		m[it] = struct{}{}
	}
	return m
}

func sortedMapKeys(m map[string]struct{}) []string {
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

func sortedUniqueStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	return sortedMapKeys(toStringSet(items))
}
