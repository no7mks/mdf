package review

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/scope"
)

const (
	MaxGroupDiffLines = 1000
	MaxGroupTextFiles = 25
	MaxGroupDiffBytes = 65536
)

// ReviewGroup is a pure read-only grouping suggestion for reviewers (zero shard receipt locks).
type ReviewGroup struct {
	ID        string   `json:"id"`
	Mode      string   `json:"mode"`
	Modules   []string `json:"modules,omitempty"`
	Paths     []string `json:"paths"`
	TextFiles int      `json:"text_files"`
	DiffLines int      `json:"diff_lines"`
	DiffBytes int      `json:"diff_bytes"`
	Reason    string   `json:"reason,omitempty"`
}

// ContractEdge describes a static read-only dependency or contract boundary edge.
type ContractEdge struct {
	Kind         string `json:"kind"`
	Source       string `json:"source"`
	Target       string `json:"target"`
	ContractPath string `json:"contract_path,omitempty"`
}

type packUnit struct {
	module    string
	files     []ChangedFile
	textFiles int
	diffLines int
	diffBytes int
}

// buildReviewGroups separates oversized single files first, then packs remaining normal
// changed files in topological module order within (1000 lines, 25 text files, 64 KiB)
// balanced across available reviewers.
func buildReviewGroups(
	changed []ChangedFile,
	refs []ReferenceFile,
	openFindings []Finding,
	candCfg config.RepoConfig,
	availableReviewers int,
	explicitMulti bool,
) []ReviewGroup {
	if len(changed) == 0 {
		if len(refs) == 0 && len(openFindings) == 0 {
			return nil
		}
		pathSet := make(map[string]struct{}, len(refs)+len(openFindings))
		modSet := make(map[string]struct{})
		for _, r := range refs {
			pathSet[r.Path] = struct{}{}
			if r.Module != "" {
				modSet[r.Module] = struct{}{}
			}
		}
		for _, f := range openFindings {
			if f.Path != "" {
				pathSet[f.Path] = struct{}{}
			}
		}
		return []ReviewGroup{{
			ID:      "g01-recheck",
			Mode:    "recheck",
			Modules: sortedMapKeys(modSet),
			Paths:   sortedMapKeys(pathSet),
			Reason:  "focused recheck for reference interactions or open findings",
		}}
	}

	levels := computeModuleTopoLevels(candCfg.Modules)
	ordered := append([]ChangedFile(nil), changed...)
	sort.Slice(ordered, func(i, j int) bool {
		li, lj := moduleSortRank(ordered[i].Module, levels), moduleSortRank(ordered[j].Module, levels)
		if li != lj {
			return li < lj
		}
		if ordered[i].Module != ordered[j].Module {
			return ordered[i].Module < ordered[j].Module
		}
		return ordered[i].Path < ordered[j].Path
	})

	// Step 1: isolate oversized_single_file entries into dedicated single-file groups first.
	var oversized []ChangedFile
	var normal []ChangedFile
	for _, f := range ordered {
		if f.OversizedSingleFile {
			oversized = append(oversized, f)
		} else {
			normal = append(normal, f)
		}
	}

	var groups []ReviewGroup
	nextID := 1
	addGroup := func(mode string, files []ChangedFile, reason string) {
		modSet := make(map[string]struct{})
		paths := make([]string, 0, len(files))
		tf, dl, db := 0, 0, 0
		for _, f := range files {
			if f.Module != "" {
				modSet[f.Module] = struct{}{}
			}
			paths = append(paths, f.Path)
			if !f.IsBinary {
				tf++
			}
			dl += f.DiffLines
			db += f.DiffBytes
		}
		sort.Strings(paths)
		groups = append(groups, ReviewGroup{
			ID:        fmt.Sprintf("g%02d", nextID),
			Mode:      mode,
			Modules:   sortedMapKeys(modSet),
			Paths:     paths,
			TextFiles: tf,
			DiffLines: dl,
			DiffBytes: db,
			Reason:    reason,
		})
		nextID++
	}

	for _, f := range oversized {
		addGroup("oversized_single_file", []ChangedFile{f}, "single file exceeds diff threshold; review by hunk_index")
	}

	if len(normal) == 0 {
		return groups
	}

	// Step 2: compute 3D minimum groups on remaining normal files.
	totLines, totText, totBytes := 0, 0, 0
	for _, f := range normal {
		if !f.IsBinary {
			totText++
		}
		totLines += f.DiffLines
		totBytes += f.DiffBytes
	}
	gMin := maxInt(1, ceilDiv(totLines, MaxGroupDiffLines), ceilDiv(totText, MaxGroupTextFiles), ceilDiv(totBytes, MaxGroupDiffBytes))
	if gMin == 1 && !explicitMulti {
		addGroup("standard", normal, "within single-group capacity")
		return groups
	}

	units := buildAtomicUnits(normal)
	if len(units) == 1 && availableReviewers > 1 {
		// Split single module at the shallowest diverging directory when multiple reviewers were requested.
		units, _ = splitUnitByFirstDivergingDir(units[0], 1)
	}

	k := availableReviewers
	if k < 1 {
		k = 1
	}
	gTarget := gMin
	if capped := minInt(k, len(units)); capped > gTarget {
		gTarget = capped
	}

	softBytes := ceilDiv(totBytes, gTarget)
	softLines := ceilDiv(totLines, gTarget)
	softFiles := ceilDiv(totText, gTarget)
	if softBytes < 1 {
		softBytes = 1
	}

	var cur []ChangedFile
	curText, curLines, curBytes := 0, 0, 0
	groupsEmitted := 0
	flush := func() {
		if len(cur) == 0 {
			return
		}
		addGroup("balanced", cur, "balanced topological grouping")
		cur = nil
		curText, curLines, curBytes = 0, 0, 0
		groupsEmitted++
	}

	for idx, u := range units {
		remUnits := len(units) - idx
		remGroupsNeeded := gTarget - groupsEmitted

		exceedsHard := len(cur) > 0 && (curText+u.textFiles > MaxGroupTextFiles || curLines+u.diffLines > MaxGroupDiffLines || curBytes+u.diffBytes > MaxGroupDiffBytes)
		mustSplitForBalance := len(cur) > 0 && remGroupsNeeded > 1 && remUnits == remGroupsNeeded-1
		exceedsSoft := len(cur) > 0 && remGroupsNeeded > 1 &&
			(curBytes >= softBytes || (softLines > 0 && curLines >= softLines) || (softFiles > 0 && curText >= softFiles))

		if exceedsHard || mustSplitForBalance || exceedsSoft {
			flush()
		}
		cur = append(cur, u.files...)
		curText += u.textFiles
		curLines += u.diffLines
		curBytes += u.diffBytes
	}
	flush()
	return groups
}

func buildAtomicUnits(ordered []ChangedFile) []packUnit {
	var raw []packUnit
	for _, f := range ordered {
		if len(raw) == 0 || raw[len(raw)-1].module != f.Module {
			raw = append(raw, packUnit{module: f.Module})
		}
		u := &raw[len(raw)-1]
		u.files = append(u.files, f)
		if !f.IsBinary {
			u.textFiles++
		}
		u.diffLines += f.DiffLines
		u.diffBytes += f.DiffBytes
	}

	var out []packUnit
	for _, u := range raw {
		if u.textFiles <= MaxGroupTextFiles && u.diffLines <= MaxGroupDiffLines && u.diffBytes <= MaxGroupDiffBytes {
			out = append(out, u)
			continue
		}
		out = append(out, splitOversizedUnit(u, 1)...)
	}
	return out
}

func splitOversizedUnit(u packUnit, depth int) []packUnit {
	if u.textFiles <= MaxGroupTextFiles && u.diffLines <= MaxGroupDiffLines && u.diffBytes <= MaxGroupDiffBytes {
		return []packUnit{u}
	}
	sub, usedDepth := splitUnitByFirstDivergingDir(u, depth)
	if len(sub) > 1 {
		var out []packUnit
		for _, s := range sub {
			out = append(out, splitOversizedUnit(s, usedDepth+1)...)
		}
		return out
	}
	return chunkUnitByCapacity(u)
}

func splitUnitByFirstDivergingDir(u packUnit, startDepth int) ([]packUnit, int) {
	maxD := maxDirDepth(u.files)
	if startDepth < 1 {
		startDepth = 1
	}
	for d := startDepth; d <= maxD; d++ {
		sub := splitUnitByDir(u, d)
		if len(sub) > 1 {
			return sub, d
		}
	}
	return []packUnit{u}, maxD
}

func maxDirDepth(files []ChangedFile) int {
	maxD := 0
	for _, f := range files {
		dir := path.Dir(f.Path)
		if dir == "." {
			continue
		}
		if d := strings.Count(dir, "/") + 1; d > maxD {
			maxD = d
		}
	}
	return maxD
}

func splitUnitByDir(u packUnit, depth int) []packUnit {
	type bucket struct {
		key  string
		unit packUnit
	}
	var buckets []bucket
	idxByKey := make(map[string]int)
	for _, f := range u.files {
		k := dirPrefixAtDepth(f.Path, depth)
		bi, ok := idxByKey[k]
		if !ok {
			bi = len(buckets)
			idxByKey[k] = bi
			buckets = append(buckets, bucket{key: k, unit: packUnit{module: u.module}})
		}
		b := &buckets[bi].unit
		b.files = append(b.files, f)
		if !f.IsBinary {
			b.textFiles++
		}
		b.diffLines += f.DiffLines
		b.diffBytes += f.DiffBytes
	}
	sort.Slice(buckets, func(i, j int) bool { return buckets[i].key < buckets[j].key })
	out := make([]packUnit, len(buckets))
	for i, b := range buckets {
		out[i] = b.unit
	}
	return out
}

func dirPrefixAtDepth(p string, depth int) string {
	dir := path.Dir(p)
	if dir == "." {
		return "."
	}
	segs := strings.Split(dir, "/")
	if depth >= len(segs) {
		return dir
	}
	return strings.Join(segs[:depth], "/")
}

func chunkUnitByCapacity(u packUnit) []packUnit {
	var out []packUnit
	cur := packUnit{module: u.module}
	for _, f := range u.files {
		tf := 0
		if !f.IsBinary {
			tf = 1
		}
		if len(cur.files) > 0 && (cur.textFiles+tf > MaxGroupTextFiles || cur.diffLines+f.DiffLines > MaxGroupDiffLines || cur.diffBytes+f.DiffBytes > MaxGroupDiffBytes) {
			out = append(out, cur)
			cur = packUnit{module: u.module}
		}
		cur.files = append(cur.files, f)
		cur.textFiles += tf
		cur.diffLines += f.DiffLines
		cur.diffBytes += f.DiffBytes
	}
	if len(cur.files) > 0 {
		out = append(out, cur)
	}
	return out
}

func computeModuleTopoLevels(mods map[string]config.ModuleConfig) map[string]int {
	levels := make(map[string]int, len(mods))
	var visit func(name string, stack map[string]bool) int
	visit = func(name string, stack map[string]bool) int {
		if lv, ok := levels[name]; ok {
			return lv
		}
		if stack[name] {
			return 0
		}
		stack[name] = true
		maxDep := -1
		for _, dep := range mods[name].DependsOn {
			if _, ok := mods[dep]; !ok {
				continue
			}
			if dl := visit(dep, stack); dl > maxDep {
				maxDep = dl
			}
		}
		delete(stack, name)
		levels[name] = maxDep + 1
		return maxDep + 1
	}
	for name := range mods {
		visit(name, map[string]bool{})
	}
	return levels
}

func moduleSortRank(mod string, levels map[string]int) int {
	if mod == "" || mod == "_unowned" {
		return 1 << 30
	}
	if lv, ok := levels[mod]; ok {
		return lv
	}
	return (1 << 30) - 1
}

// buildContractEdges generates deterministic read-only static edges across 4 kinds:
// contract_changed, upstream_contract_changed, module_dependency, shared_overlap.
func buildContractEdges(
	changed []ChangedFile,
	refs []ReferenceFile,
	upstreamChangedContracts []string,
	candCfg, baseCfg config.RepoConfig,
	groups []ReviewGroup,
) []ContractEdge {
	seen := make(map[ContractEdge]struct{})
	add := func(e ContractEdge) {
		seen[e] = struct{}{}
	}

	allContractPrefixes := append(append([]string(nil), candCfg.Contracts...), baseCfg.Contracts...)
	touchedMods := make(map[string]struct{})
	for _, f := range changed {
		for _, m := range matchModulesByPath(f.Path, candCfg.Modules) {
			touchedMods[m] = struct{}{}
		}
	}
	for _, r := range refs {
		for _, m := range matchModulesByPath(r.Path, candCfg.Modules) {
			touchedMods[m] = struct{}{}
		}
	}

	// 1) contract_changed
	for _, f := range changed {
		if !scope.MatchesAnyPrefix(f.Path, allContractPrefixes) {
			continue
		}
		owned := matchModulesByPath(f.Path, candCfg.Modules)
		if len(owned) == 0 {
			for m := range touchedMods {
				add(ContractEdge{Kind: "contract_changed", Source: "_global", Target: m, ContractPath: f.Path})
			}
			continue
		}
		for _, src := range owned {
			for _, consumer := range reverseClosure([]string{src}, candCfg.Modules) {
				if consumer != src {
					add(ContractEdge{Kind: "contract_changed", Source: src, Target: consumer, ContractPath: f.Path})
				}
			}
		}
	}

	// 2) upstream_contract_changed
	for _, cp := range upstreamChangedContracts {
		owned := matchModulesByPath(cp, candCfg.Modules)
		if len(owned) == 0 {
			for m := range touchedMods {
				add(ContractEdge{Kind: "upstream_contract_changed", Source: "_global", Target: m, ContractPath: cp})
			}
			continue
		}
		for _, src := range owned {
			for _, consumer := range reverseClosure([]string{src}, candCfg.Modules) {
				if consumer != src {
					if _, ok := touchedMods[consumer]; ok {
						add(ContractEdge{Kind: "upstream_contract_changed", Source: src, Target: consumer, ContractPath: cp})
					}
				}
			}
			for _, dep := range forwardClosure([]string{src}, candCfg.Modules) {
				if dep != src {
					if _, ok := touchedMods[dep]; ok {
						add(ContractEdge{Kind: "upstream_contract_changed", Source: src, Target: dep, ContractPath: cp})
					}
				}
			}
		}
	}

	// 3) module_dependency
	for m := range touchedMods {
		for _, dep := range candCfg.Modules[m].DependsOn {
			if dep != m {
				if _, ok := touchedMods[dep]; ok {
					add(ContractEdge{Kind: "module_dependency", Source: m, Target: dep})
				}
			}
		}
	}

	// 4) shared_overlap: paths owned by multiple modules OR same module split across multiple groups.
	for _, f := range changed {
		owned := matchModulesByPath(f.Path, candCfg.Modules)
		for i := 0; i < len(owned); i++ {
			for j := i + 1; j < len(owned); j++ {
				add(ContractEdge{Kind: "shared_overlap", Source: owned[i], Target: owned[j], ContractPath: f.Path})
			}
		}
	}
	modGroups := make(map[string][]string)
	for _, g := range groups {
		for _, m := range g.Modules {
			modGroups[m] = append(modGroups[m], g.ID)
		}
	}
	for m, gids := range modGroups {
		if len(gids) < 2 {
			continue
		}
		sort.Strings(gids)
		for i := 0; i+1 < len(gids); i++ {
			add(ContractEdge{Kind: "shared_overlap", Source: gids[i], Target: gids[i+1], ContractPath: m})
		}
	}

	if len(seen) == 0 {
		return nil
	}
	out := make([]ContractEdge, 0, len(seen))
	for e := range seen {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		if out[i].Source != out[j].Source {
			return out[i].Source < out[j].Source
		}
		if out[i].Target != out[j].Target {
			return out[i].Target < out[j].Target
		}
		return out[i].ContractPath < out[j].ContractPath
	})
	return out
}

func ceilDiv(a, b int) int {
	if a <= 0 {
		return 0
	}
	return (a + b - 1) / b
}

func maxInt(vals ...int) int {
	m := vals[0]
	for _, v := range vals[1:] {
		if v > m {
			m = v
		}
	}
	return m
}
