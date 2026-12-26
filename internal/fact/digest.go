package fact

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"sort"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

const factDigestDomain = "mdf.fact.v1"

type digestInput struct {
	baseValid       bool
	cfgB            config.RepoConfig
	cfgT            config.RepoConfig
	treeB           gitprobe.TreeView
	treeT           gitprobe.TreeView
	impactedModules []string
	impactedPaths   []string // impacted behavioral sources + ContractDelta + dirty submodules
	impactedDocs    []string // PrimaryDocs U RelatedDocs U DeletedFactDocs
	rulesB          []scope.TreeRef
	rulesT          []scope.TreeRef
}

// computeFactDigest computes the deterministic content-addressed fact_digest (SHA-256 with
// 64-bit BigEndian length prefixes). It intentionally excludes the candidate label ("worktree"/"head")
// so a verified worktree audit seamlessly inherits across `git add && git commit` to HEAD, and excludes
// unrelated global/module config keys (trunk, merge_mode, test_cmd, lint_cmd, etc.).
func computeFactDigest(in digestInput) string {
	h := sha256.New()
	writeStr(h, factDigestDomain)
	writeBool(h, in.baseValid)

	// 1) Dual-end global fact config slices (explicitly excluding non-fact keys).
	writeGlobalFactCfg(h, in.cfgB)
	writeGlobalFactCfg(h, in.cfgT)

	// 2) Dual-end B U T impacted module topology tuples with "ABSENT" tombstones.
	mods := sortedUnique(in.impactedModules)
	writeCount(h, len(mods))
	for _, m := range mods {
		writeStr(h, m)
		writeModuleFactTuple(h, in.cfgB.Modules, m)
		writeModuleFactTuple(h, in.cfgT.Modules, m)
	}

	// 3) Impacted sources, ContractDelta, and dirty submodules dual-end tuples.
	paths := sortedUnique(in.impactedPaths)
	writeCount(h, len(paths))
	for _, p := range paths {
		writeStr(h, p)
		writeTreeEntry(h, in.treeB, p, false)
		writeTreeEntry(h, in.treeT, p, true)
	}

	// 4) Impacted fact docs (PrimaryDocs U RelatedDocs U DeletedFactDocs) dual-end tuples.
	docs := sortedUnique(in.impactedDocs)
	writeCount(h, len(docs))
	for _, d := range docs {
		writeStr(h, d)
		writeTreeEntry(h, in.treeB, d, false)
		writeTreeEntry(h, in.treeT, d, false)
	}

	// 5) Explicit review rules dual-end tuples.
	ruleMapB := make(map[string]scope.TreeRef, len(in.rulesB))
	ruleMapT := make(map[string]scope.TreeRef, len(in.rulesT))
	rulePathSet := make(map[string]struct{}, len(in.rulesB)+len(in.rulesT))
	for _, r := range in.rulesB {
		ruleMapB[r.Path] = r
		rulePathSet[r.Path] = struct{}{}
	}
	for _, r := range in.rulesT {
		ruleMapT[r.Path] = r
		rulePathSet[r.Path] = struct{}{}
	}
	rulePaths := make([]string, 0, len(rulePathSet))
	for p := range rulePathSet {
		rulePaths = append(rulePaths, p)
	}
	sort.Strings(rulePaths)
	writeCount(h, len(rulePaths))
	for _, p := range rulePaths {
		writeStr(h, p)
		writeRuleRef(h, ruleMapB, p)
		writeRuleRef(h, ruleMapT, p)
	}

	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func writeGlobalFactCfg(h hash.Hash, cfg config.RepoConfig) {
	writeStrList(h, sortedUnique(cfg.FactRoots))
	writeStrList(h, sortedUnique(cfg.SourceRoots))
	writeStrList(h, sortedUnique(cfg.Contracts))
	writeStrList(h, sortedUnique(cfg.ReviewRules))
	writeStrList(h, sortedUnique(cfg.DisposableIgnored))
}

func writeModuleFactTuple(h hash.Hash, mods map[string]config.ModuleConfig, name string) {
	mc, ok := mods[name]
	if !ok {
		writeStr(h, "ABSENT")
		return
	}
	writeStr(h, "PRESENT")
	writeStr(h, mc.Path)
	if len(mc.Paths) > 1 {
		writeStrList(h, config.CollapseModulePaths(mc.Paths))
	}
	writeBool(h, mc.DocsNone)
	writeStrList(h, sortedUnique(mc.Docs))
	writeStrList(h, sortedUnique(mc.DependsOn))
}

func writeTreeEntry(h hash.Hash, tree gitprobe.TreeView, p string, includeSubDirty bool) {
	e, ok := tree.Get(p)
	if !ok {
		writeStr(h, "ABSENT")
		if includeSubDirty {
			writeBool(h, false)
		}
		return
	}
	writeStr(h, "PRESENT")
	writeStr(h, e.Mode)
	writeStr(h, e.OID)
	if includeSubDirty {
		writeBool(h, e.SubmoduleDirty)
	}
}

func writeRuleRef(h hash.Hash, m map[string]scope.TreeRef, p string) {
	r, ok := m[p]
	if !ok {
		writeStr(h, "ABSENT")
		return
	}
	writeStr(h, "PRESENT")
	writeStr(h, r.Mode)
	writeStr(h, r.OID)
}

func writeCount(h hash.Hash, n int) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(n))
	_, _ = h.Write(buf[:])
}

func writeBool(h hash.Hash, b bool) {
	if b {
		_, _ = h.Write([]byte{1})
	} else {
		_, _ = h.Write([]byte{0})
	}
}

func writeStr(h hash.Hash, s string) {
	writeCount(h, len(s))
	_, _ = h.Write([]byte(s))
}

func writeStrList(h hash.Hash, list []string) {
	writeCount(h, len(list))
	for _, s := range list {
		writeStr(h, s)
	}
}
