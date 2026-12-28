package verify

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

const digestAlgoVersion = "mdf.verify.v1"

type treeItem struct {
	Path  string
	Entry gitprobe.TreeEntry
}

type moduleDigest struct {
	Digest         string
	SubmoduleDirty bool
	WatchedPaths   []string
}

type diskStat struct {
	Exists        bool
	Mode          os.FileMode
	Size          int64
	MTimeUnixNano int64
}

type treePartition struct {
	modFiles       map[string][]treeItem
	extraFiles     map[string]map[string][]treeItem
	contractFiles  map[string]gitprobe.TreeEntry
	globalUnowned  []treeItem
	contractPrefix []string
}

func sortedUniqueStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, s := range items {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func forwardClosureNames(modName string, mods map[string]config.ModuleConfig) []string {
	visited := make(map[string]struct{})
	queue := append([]string(nil), mods[modName].DependsOn...)
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur == modName {
			continue
		}
		if _, exists := mods[cur]; !exists {
			continue
		}
		if _, seen := visited[cur]; seen {
			continue
		}
		visited[cur] = struct{}{}
		queue = append(queue, mods[cur].DependsOn...)
	}
	out := make([]string, 0, len(visited))
	for k := range visited {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// partitionTree performs a single-pass partition of tree across module paths,
// module extra_inputs, two-version contracts, and global unowned non-isolated paths.
func partitionTree(tree gitprobe.TreeView, candCfg, baseCfg config.RepoConfig, baseValid bool) *treePartition {
	p := &treePartition{
		modFiles:      make(map[string][]treeItem, len(candCfg.Modules)),
		extraFiles:    make(map[string]map[string][]treeItem, len(candCfg.Modules)),
		contractFiles: make(map[string]gitprobe.TreeEntry),
	}

	contractPrefixes := append([]string(nil), candCfg.Contracts...)
	if baseValid && len(baseCfg.Contracts) > 0 {
		contractPrefixes = append(contractPrefixes, baseCfg.Contracts...)
	}
	p.contractPrefix = sortedUniqueStrings(contractPrefixes)

	// Index the full module paths. Shared top-level directories (e.g. pkg/)
	// must not turn each file lookup into a scan of all sibling modules.
	owners := make(map[string][]string, len(candCfg.Modules))
	for name, m := range candCfg.Modules {
		for _, prefix := range m.EffectivePaths() {
			owners[prefix] = append(owners[prefix], name)
		}
	}

	type extraMatcher struct {
		mod    string
		prefix string
	}
	extraBySeg := make(map[string][]extraMatcher)
	var rootExtras []extraMatcher
	for name, m := range candCfg.Modules {
		for _, pref := range m.ExtraInputs {
			if pref == "." {
				rootExtras = append(rootExtras, extraMatcher{mod: name, prefix: pref})
			} else {
				seg := pref
				if idx := strings.IndexByte(seg, '/'); idx >= 0 {
					seg = seg[:idx]
				}
				extraBySeg[seg] = append(extraBySeg[seg], extraMatcher{mod: name, prefix: pref})
			}
		}
	}

	tree.ForEachPrefix(".", func(filePath string, entry gitprobe.TreeEntry) {
		seg := filePath
		if idx := strings.IndexByte(seg, '/'); idx >= 0 {
			seg = seg[:idx]
		}

		isIsolated := scope.IsHardIsolated(filePath, false)
		isConfig := filePath == ".mdf/config.yaml"

		ownedByMod := false
		if !isIsolated && !isConfig {
			appendModFile := func(modName string) {
				items := p.modFiles[modName]
				if len(items) == 0 || items[len(items)-1].Path != filePath {
					p.modFiles[modName] = append(items, treeItem{Path: filePath, Entry: entry})
				}
				ownedByMod = true
			}
			// Include exact-file owners, every ancestor and the repository root.
			for prefix := filePath; ; {
				for _, name := range owners[prefix] {
					appendModFile(name)
				}
				if prefix == "." {
					break
				}
				if i := strings.LastIndexByte(prefix, '/'); i >= 0 {
					prefix = prefix[:i]
				} else {
					prefix = "."
				}
			}
		}

		matchedExtra := false
		for _, em := range rootExtras {
			if scope.ExtraInputMatches(filePath, em.prefix) {
				if p.extraFiles[em.mod] == nil {
					p.extraFiles[em.mod] = make(map[string][]treeItem)
				}
				p.extraFiles[em.mod][em.prefix] = append(p.extraFiles[em.mod][em.prefix], treeItem{Path: filePath, Entry: entry})
				matchedExtra = true
			}
		}
		for _, em := range extraBySeg[seg] {
			if scope.ExtraInputMatches(filePath, em.prefix) {
				if p.extraFiles[em.mod] == nil {
					p.extraFiles[em.mod] = make(map[string][]treeItem)
				}
				p.extraFiles[em.mod][em.prefix] = append(p.extraFiles[em.mod][em.prefix], treeItem{Path: filePath, Entry: entry})
				matchedExtra = true
			}
		}

		isContract := false
		for _, cp := range p.contractPrefix {
			if scope.PathMatchesPrefix(filePath, cp) {
				p.contractFiles[filePath] = entry
				isContract = true
				break
			}
		}

		if !ownedByMod && !matchedExtra && !isContract && !isConfig && !isIsolated {
			p.globalUnowned = append(p.globalUnowned, treeItem{Path: filePath, Entry: entry})
		}
	})

	sortItems := func(items []treeItem) {
		sort.Slice(items, func(i, j int) bool { return items[i].Path < items[j].Path })
	}
	for name := range p.modFiles {
		sortItems(p.modFiles[name])
	}
	for _, m := range p.extraFiles {
		for pref := range m {
			sortItems(m[pref])
		}
	}
	sortItems(p.globalUnowned)
	return p
}

func computeModuleDigest(
	modName string,
	candCfg, baseCfg config.RepoConfig,
	baseValid bool,
	bTree gitprobe.TreeView,
	part *treePartition,
	unownedPaths []string,
	ownership ...bool,
) moduleDigest {
	ownTest := len(ownership) > 0 && ownership[0]
	ownCov := len(ownership) > 1 && ownership[1]
	mod := candCfg.Modules[modName]
	fwdDeps := forwardClosureNames(modName, candCfg.Modules)

	h := sha256.New()
	subDirty := false
	watchedSet := make(map[string]struct{})
	addWatch := func(p string) {
		watchedSet[p] = struct{}{}
	}
	recordEntry := func(p string, e gitprobe.TreeEntry) {
		if hashTreeEntry(h, p, e) {
			subDirty = true
		}
		addWatch(p)
	}

	// 1. Algorithm version & module static config tuple.
	hashStr(h, digestAlgoVersion)
	hashStr(h, "module")
	hashStr(h, modName)
	hashStr(h, mod.Path)
	if len(mod.Paths) > 1 {
		hashStr(h, "paths")
		sortedPaths := config.CollapseModulePaths(mod.Paths)
		hashInt(h, len(sortedPaths))
		for _, mp := range sortedPaths {
			hashStr(h, mp)
		}
	}
	effLint, effBuild, effTest, effCov := moduleEffectiveCommands(mod, candCfg.Verification, ownTest, ownCov)
	hashStr(h, effLint)
	if effBuild != "" {
		hashStr(h, "build_cmd")
		hashStr(h, effBuild)
	}
	hashStr(h, effTest)
	hashStr(h, effCov)
	// Threshold numbers (coverage_min / coverage_targets) are intentionally excluded from
	// InputDigest and verified independently in isCacheHitWithTargets so identical commands/inputs
	// can share cached measurements across smoke (e.g. 80%) and release (e.g. 90%).
	if mod.ExternalState {
		hashStr(h, "external_state")
	}

	// Forward dependency closure module names.
	hashStr(h, "forward_deps")
	hashInt(h, len(fwdDeps))
	for _, d := range fwdDeps {
		hashStr(h, d)
	}

	// Top-level source_roots & contracts.
	hashVerifyGlobals(h, candCfg)

	// 2. Module own files + forward transitive closure dependency files.
	srcModules := append([]string{modName}, fwdDeps...)
	hashStr(h, "module_trees")
	hashInt(h, len(srcModules))
	for _, sm := range srcModules {
		hashStr(h, sm)
		items := part.modFiles[sm]
		hashInt(h, len(items))
		for _, it := range items {
			recordEntry(it.Path, it.Entry)
		}
	}

	// 3. Module-exclusive extra_inputs (never leaked to unrelated or reverse-dependent modules).
	extraPrefixes := sortedUniqueStrings(mod.ExtraInputs)
	hashStr(h, "extra_inputs")
	hashInt(h, len(extraPrefixes))
	for _, pref := range extraPrefixes {
		hashStr(h, pref)
		items := part.extraFiles[modName][pref]
		hashInt(h, len(items))
		for _, it := range items {
			recordEntry(it.Path, it.Entry)
		}
	}

	// 4. Two-version contracts (PRESENT in T, DELETED tombstone if only in B).
	closureSet := make(map[string]struct{}, len(srcModules))
	for _, sm := range srcModules {
		closureSet[sm] = struct{}{}
	}
	hashContractsState(h, bTree, part, func(cp string) bool {
		ownedAny := false
		for name, m := range candCfg.Modules {
			if scope.MatchesAnyPrefix(cp, m.EffectivePaths()) {
				ownedAny = true
				if _, inClosure := closureSet[name]; inClosure {
					return true
				}
			}
		}
		return !ownedAny
	}, recordEntry, addWatch)

	// 5. Global unowned non-isolated files in T + deleted UnownedPaths tombstones.
	hashGlobalUnowned(h, part, unownedPaths, recordEntry, addWatch)

	watched := make([]string, 0, len(watchedSet))
	for p := range watchedSet {
		watched = append(watched, p)
	}
	sort.Strings(watched)

	return moduleDigest{
		Digest:         hex.EncodeToString(h.Sum(nil)),
		SubmoduleDirty: subDirty,
		WatchedPaths:   watched,
	}
}

func computeRepoVerifyDigest(
	candCfg config.RepoConfig,
	bTree gitprobe.TreeView,
	part *treePartition,
	unownedPaths []string,
	repoExtraInputs ...string,
) moduleDigest {
	return computeRepoVerifyDigestWithExtras(candCfg, bTree, part, unownedPaths, bTree, repoExtraInputs)
}

func computeRepoVerifyDigestWithExtras(
	candCfg config.RepoConfig,
	bTree gitprobe.TreeView,
	part *treePartition,
	unownedPaths []string,
	extraTree gitprobe.TreeView,
	repoExtraInputs []string,
) moduleDigest {
	rv := candCfg.Verification
	h := sha256.New()
	subDirty := false
	watchedSet := make(map[string]struct{})
	addWatch := func(p string) {
		watchedSet[p] = struct{}{}
	}
	recordEntry := func(p string, e gitprobe.TreeEntry) {
		if hashTreeEntry(h, p, e) {
			subDirty = true
		}
		addWatch(p)
	}

	hashStr(h, digestAlgoVersion)
	hashStr(h, "repo_verification")
	hashStr(h, rv.LintCmd)
	hashStr(h, rv.BuildCmd)
	hashStr(h, rv.TestCmd)
	hashStr(h, rv.CoverageCmd)
	// Threshold numbers (coverage_min / coverage_targets) are checked independently in
	// isCacheHitWithTargets so identical commands/inputs reuse across daily and release.
	if rv.ExternalState {
		hashStr(h, "external_state")
	}
	if sortedExtras := sortedUniqueStrings(repoExtraInputs); len(sortedExtras) > 0 {
		hashStr(h, "repo_extra_inputs")
		hashInt(h, len(sortedExtras))
		for _, pref := range sortedExtras {
			hashStr(h, pref)
			var matched []treeItem
			extraTree.ForEachPrefix(pref, func(p string, e gitprobe.TreeEntry) {
				if scope.ExtraInputMatches(p, pref) {
					matched = append(matched, treeItem{Path: p, Entry: e})
				}
			})
			sort.Slice(matched, func(i, j int) bool { return matched[i].Path < matched[j].Path })
			hashInt(h, len(matched))
			for _, it := range matched {
				recordEntry(it.Path, it.Entry)
			}
		}
	}

	hashVerifyGlobals(h, candCfg)

	modNames := make([]string, 0, len(candCfg.Modules))
	for name := range candCfg.Modules {
		modNames = append(modNames, name)
	}
	sort.Strings(modNames)

	hashStr(h, "all_modules")
	hashInt(h, len(modNames))
	for _, name := range modNames {
		mod := candCfg.Modules[name]
		hashStr(h, name)
		hashStr(h, mod.Path)
		if len(mod.Paths) > 1 {
			hashStr(h, "paths")
			sortedPaths := config.CollapseModulePaths(mod.Paths)
			hashInt(h, len(sortedPaths))
			for _, mp := range sortedPaths {
				hashStr(h, mp)
			}
		}
		deps := sortedUniqueStrings(mod.DependsOn)
		hashStr(h, "deps")
		hashInt(h, len(deps))
		for _, d := range deps {
			hashStr(h, d)
		}
		items := part.modFiles[name]
		hashInt(h, len(items))
		for _, it := range items {
			recordEntry(it.Path, it.Entry)
		}
		extraPrefixes := sortedUniqueStrings(mod.ExtraInputs)
		hashStr(h, "extra_inputs")
		hashInt(h, len(extraPrefixes))
		for _, pref := range extraPrefixes {
			hashStr(h, pref)
			eItems := part.extraFiles[name][pref]
			hashInt(h, len(eItems))
			for _, it := range eItems {
				recordEntry(it.Path, it.Entry)
			}
		}
	}

	hashContractsState(h, bTree, part, nil, recordEntry, addWatch)
	hashGlobalUnowned(h, part, unownedPaths, recordEntry, addWatch)

	watched := make([]string, 0, len(watchedSet))
	for p := range watchedSet {
		watched = append(watched, p)
	}
	sort.Strings(watched)

	return moduleDigest{
		Digest:         hex.EncodeToString(h.Sum(nil)),
		SubmoduleDirty: subDirty,
		WatchedPaths:   watched,
	}
}

func computeUnownedScopeDigest(
	candCfg config.RepoConfig,
	bTree gitprobe.TreeView,
	part *treePartition,
	unownedPaths []string,
) string {
	h := sha256.New()
	hashStr(h, digestAlgoVersion)
	hashStr(h, "unowned_scope")
	hashVerifyGlobals(h, candCfg)
	recordEntry := func(p string, e gitprobe.TreeEntry) {
		hashTreeEntry(h, p, e)
	}
	hashContractsState(h, bTree, part, nil, recordEntry, nil)
	hashGlobalUnowned(h, part, unownedPaths, recordEntry, nil)
	return hex.EncodeToString(h.Sum(nil))
}

func hashTreeEntry(h hash.Hash, p string, e gitprobe.TreeEntry) bool {
	hashStr(h, p)
	hashStr(h, "PRESENT")
	hashStr(h, e.Mode)
	hashStr(h, e.OID)
	if e.SubmoduleDirty {
		hashStr(h, "DIRTY")
		return true
	}
	hashStr(h, "CLEAN")
	return false
}

func hashVerifyGlobals(h hash.Hash, candCfg config.RepoConfig) {
	srcRoots := sortedUniqueStrings(candCfg.SourceRoots)
	hashStr(h, "source_roots")
	hashInt(h, len(srcRoots))
	for _, r := range srcRoots {
		hashStr(h, r)
	}
	curContracts := sortedUniqueStrings(candCfg.Contracts)
	hashStr(h, "contracts_cfg")
	hashInt(h, len(curContracts))
	for _, c := range curContracts {
		hashStr(h, c)
	}
}

func hashContractsState(
	h hash.Hash,
	bTree gitprobe.TreeView,
	part *treePartition,
	applies func(string) bool,
	recordEntry func(string, gitprobe.TreeEntry),
	onDeleted func(string),
) {
	contractPaths := make(map[string]struct{}, len(part.contractFiles))
	for p := range part.contractFiles {
		contractPaths[p] = struct{}{}
	}
	for _, cp := range part.contractPrefix {
		bTree.ForEachPrefix(cp, func(p string, _ gitprobe.TreeEntry) {
			contractPaths[p] = struct{}{}
		})
	}
	sortedContractPaths := make([]string, 0, len(contractPaths))
	for p := range contractPaths {
		sortedContractPaths = append(sortedContractPaths, p)
	}
	sort.Strings(sortedContractPaths)

	hashStr(h, "contracts_state")
	for _, cp := range sortedContractPaths {
		if applies != nil && !applies(cp) {
			continue
		}
		if e, present := part.contractFiles[cp]; present {
			recordEntry(cp, e)
		} else {
			hashStr(h, cp)
			hashStr(h, "DELETED")
			if onDeleted != nil {
				onDeleted(cp)
			}
		}
	}
}

func hashGlobalUnowned(
	h hash.Hash,
	part *treePartition,
	unownedPaths []string,
	recordEntry func(string, gitprobe.TreeEntry),
	onDeleted func(string),
) {
	hashStr(h, "global_unowned")
	hashInt(h, len(part.globalUnowned))
	unownedPresent := make(map[string]struct{}, len(part.globalUnowned))
	for _, it := range part.globalUnowned {
		unownedPresent[it.Path] = struct{}{}
		recordEntry(it.Path, it.Entry)
	}
	hashStr(h, "unowned_deleted")
	for _, up := range sortedUniqueStrings(unownedPaths) {
		if up == ".mdf/config.yaml" {
			continue
		}
		if _, present := unownedPresent[up]; !present {
			hashStr(h, up)
			hashStr(h, "DELETED")
			if onDeleted != nil {
				onDeleted(up)
			}
		}
	}
}

func hashStr(h hash.Hash, s string) {
	hashInt(h, len(s))
	_, _ = h.Write([]byte(s))
}

func hashInt(h hash.Hash, n int) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(n))
	_, _ = h.Write(buf[:])
}

func captureDiskSnap(repoRoot string, paths []string) (map[string]diskStat, error) {
	snap := make(map[string]diskStat, len(paths))
	for _, rel := range paths {
		full := filepath.Join(repoRoot, filepath.FromSlash(rel))
		info, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				snap[rel] = diskStat{Exists: false}
				continue
			}
			return nil, err
		}
		snap[rel] = diskStat{
			Exists:        true,
			Mode:          info.Mode(),
			Size:          info.Size(),
			MTimeUnixNano: info.ModTime().UnixNano(),
		}
	}
	return snap, nil
}

func equalDiskSnap(a, b map[string]diskStat) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || va != vb {
			return false
		}
	}
	return true
}
