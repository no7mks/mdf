package scope

import (
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/gitprobe"
)

// BranchKind classifies the current branch topology without ever emitting "unsupported".
type BranchKind string

const (
	BranchPermanent BranchKind = "permanent"
	BranchDeploy    BranchKind = "deploy"
	BranchDelivery  BranchKind = "delivery"
	BranchDetached  BranchKind = "detached"
	BranchUnborn    BranchKind = "unborn"
)

// ClassifyBranch determines the semantic role of the current branch/worktree.
func ClassifyBranch(branch string, detached, unborn bool, repoRoot string, cfg config.RepoConfig) BranchKind {
	if unborn {
		return BranchUnborn
	}
	if detached {
		if isDeployWorktree(repoRoot) {
			return BranchDeploy
		}
		return BranchDetached
	}
	if branch == cfg.Trunk || isSupportBranch(branch) {
		return BranchPermanent
	}
	return BranchDelivery
}

func isDeployWorktree(repoRoot string) bool {
	if repoRoot == "" {
		return false
	}
	clean := filepath.Clean(repoRoot)
	return filepath.Base(clean) == "deploy" && strings.HasSuffix(filepath.Base(filepath.Dir(clean)), "-worktrees")
}

func isSupportBranch(branch string) bool {
	if !strings.HasPrefix(branch, "support/") {
		return false
	}
	ver := strings.TrimPrefix(branch, "support/")
	parts := strings.Split(ver, ".")
	if len(parts) != 2 {
		return false
	}
	return isDigits(parts[0]) && isDigits(parts[1])
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// IsManagedThinEntryPath reports whether repo-relative POSIX path p is one of the 3 managed
// MDF v4 thin entry files under .agents/skills/mdf/.
func IsManagedThinEntryPath(p string) bool {
	switch p {
	case ".agents/skills/mdf/SKILL.md",
		".agents/skills/mdf/agents/openai.yaml",
		".agents/skills/mdf/boot.sh":
		return true
	default:
		return false
	}
}

// IsThirdPartyAgentSkillPath reports whether repo-relative POSIX path p resides under
// .agents/skills/ outside MDF's own managed .agents/skills/mdf/ directory.
func IsThirdPartyAgentSkillPath(p string) bool {
	return strings.HasPrefix(p, ".agents/skills/") &&
		p != ".agents/skills/mdf" &&
		!strings.HasPrefix(p, ".agents/skills/mdf/")
}

// IsHardIsolated reports whether repo-relative POSIX path p belongs to the
// hard-isolated narrative/maintenance domain excluded from code_digest and default verify.
// Note: only the 3 managed downstream thin entry files under ".agents/skills/mdf/" are isolated,
// keeping unknown scripts (e.g. legacy mdf_entry.py or rogue.sh) and this repo's own production
// source "skills/mdf/**" inside normal code_digest and verify boundaries.
func IsHardIsolated(p string, pinOnlyConfig bool) bool {
	if p == "docs" || strings.HasPrefix(p, "docs/") {
		return true
	}
	if p == "changes" || strings.HasPrefix(p, "changes/") {
		return true
	}
	if p == "CHANGELOG.md" {
		return true
	}
	if p == "AGENTS.md" || strings.HasSuffix(p, "/AGENTS.md") {
		return true
	}
	if IsManagedThinEntryPath(p) {
		return true
	}
	if p == ".mdf/config.yaml" && pinOnlyConfig {
		return true
	}
	return false
}

// ExtraInputMatches reports whether repo-relative path p matches a configured module
// extra_inputs prefix without letting broad non-isolated prefixes (such as "." or a
// source directory) implicitly pull in hard-isolated paths or .mdf/config.yaml.
func ExtraInputMatches(p, prefix string) bool {
	if !pathMatchesPrefix(p, prefix) {
		return false
	}
	if IsHardIsolated(p, false) {
		return IsHardIsolated(prefix, false)
	}
	if p == ".mdf/config.yaml" {
		return prefix == ".mdf/config.yaml"
	}
	return true
}

// MatchesAnyExtraInput reports whether p matches any configured extra_inputs prefix.
func MatchesAnyExtraInput(p string, prefixes []string) bool {
	for _, pref := range prefixes {
		if ExtraInputMatches(p, pref) {
			return true
		}
	}
	return false
}

// ManagedPrefixes collects the repository-relative path prefixes used to narrow
// folded untracked directory expansion in gitprobe without scanning unknown huge trees.
func ManagedPrefixes(cfg config.RepoConfig) []string {
	seen := make(map[string]struct{})
	add := func(p string) {
		p = strings.TrimSuffix(strings.TrimSpace(p), "/")
		if p == "" {
			return
		}
		seen[p] = struct{}{}
	}
	for _, p := range []string{".mdf", ".agents/skills/mdf", "docs", "changes", ".github"} {
		add(p)
	}
	for _, list := range [][]string{cfg.SourceRoots, cfg.FactRoots, cfg.Contracts, cfg.DesignRules, cfg.ReviewRules} {
		for _, p := range list {
			add(p)
		}
	}
	add(cfg.Hooks.PostStart)
	add(cfg.Hooks.PreFinish)
	for _, tb := range cfg.TrustBoundaries {
		if norm, err := config.NormalizeRepoPath(tb); err == nil && (strings.Contains(norm, "/") || strings.Contains(norm, ".")) {
			add(norm)
		}
	}
	for _, mod := range cfg.Modules {
		for _, mp := range mod.EffectivePaths() {
			add(mp)
		}
		for _, extra := range mod.ExtraInputs {
			add(extra)
		}
		if mod.Release != nil {
			for _, extra := range mod.Release.ExtraInputs {
				add(extra)
			}
		}
		for _, doc := range mod.Docs {
			add(doc)
		}
	}
	if cfg.Verification.Release != nil {
		for _, extra := range cfg.Verification.Release.ExtraInputs {
			add(extra)
		}
		for _, m := range cfg.Verification.Release.Manual {
			add(m)
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// CodeReviewEntry captures one non-isolated path delta entering P_our / code_digest.
type CodeReviewEntry struct {
	Path           string `json:"path"`
	BaseMode       string `json:"base_mode,omitempty"`
	BaseOID        string `json:"base_oid,omitempty"`
	CandMode       string `json:"cand_mode,omitempty"`
	CandOID        string `json:"cand_oid,omitempty"`
	SubmoduleDirty bool   `json:"submodule_dirty,omitempty"`
}

// TreeRef records a path and its canonical blob/tree OID from a TreeView.
type TreeRef struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	OID  string `json:"oid"`
}

// CodeReviewScope is the P_our / code_digest input projection.
type CodeReviewScope struct {
	EmptyScope    bool              `json:"empty_scope"`
	Changed       []CodeReviewEntry `json:"changed,omitempty"`
	BaseContracts []TreeRef         `json:"base_contracts,omitempty"`
	ReviewRules   []TreeRef         `json:"review_rules,omitempty"`
}

// VerifyScope is the module-level verification projection with forward/reverse dependency closures.
type VerifyScope struct {
	EmptyScope        bool     `json:"empty_scope"`
	DirectModules     []string `json:"direct_modules,omitempty"`
	RequiredModules   []string `json:"required_modules,omitempty"`
	CacheInputModules []string `json:"cache_input_modules,omitempty"`
	ConservativeAll   bool     `json:"conservative_all,omitempty"`
	UnownedPaths      []string `json:"unowned_paths,omitempty"`
}

// FactScope is the candidate projection for fact-audit / fact-update.
type FactScope struct {
	EmptyScope             bool     `json:"empty_scope"`
	ChangedFactDocs        []string `json:"changed_fact_docs,omitempty"`
	ChangedContracts       []string `json:"changed_contracts,omitempty"`
	ChangedReviewRules     []string `json:"changed_review_rules,omitempty"`
	ChangedBehaviorSources []string `json:"changed_behavior_sources,omitempty"`
}

// CheckScope is the candidate projection for mechanical mdf check.
type CheckScope struct {
	EmptyScope   bool     `json:"empty_scope"`
	ChangedPaths []string `json:"changed_paths,omitempty"`
}

// CandidateScope bundles all four domain projections for a single candidate tree (W or H).
type CandidateScope struct {
	CodeReview CodeReviewScope `json:"code_review"`
	Verify     VerifyScope     `json:"verify"`
	Fact       FactScope       `json:"fact"`
	Check      CheckScope      `json:"check"`
}

// ProjectInput supplies the facts required to compute W and H domain projections.
type ProjectInput struct {
	RepoRoot         string
	Config           config.RepoConfig
	BaseConfigBytes  []byte
	BaseConfigExists bool
	HeadConfigBytes  []byte
	HeadConfigExists bool
	Probe            gitprobe.ProbeResult
}

// Projection holds branch classification, W vs H divergence, and both W & H projections.
type Projection struct {
	BranchKind           BranchKind     `json:"branch_kind"`
	HeadMatchesWorktree  bool           `json:"head_matches_worktree"`
	WorktreeDivergedPath []string       `json:"worktree_diverged_paths,omitempty"`
	PinOnlyConfigChange  bool           `json:"pin_only_config_change"`
	BaseConfigCorrupted  bool           `json:"base_config_corrupted,omitempty"`
	Worktree             CandidateScope `json:"worktree"`
	Head                 CandidateScope `json:"head"`
}

type resolvedConfig struct {
	cfg       config.RepoConfig
	valid     bool
	corrupted bool
}

// Project computes the full multi-domain hard-isolated projections for W and H.
func Project(in ProjectInput) Projection {
	base := resolveBaseConfig(in.BaseConfigBytes, in.BaseConfigExists, in.Config, in.Probe)
	work := resolvedConfig{cfg: in.Config, valid: true}
	head := resolveHeadConfig(in.HeadConfigBytes, in.HeadConfigExists, in.Config, base, in.Probe)

	wPinOnly := isPinOnlyChange(base, work, in.Probe.B, in.Probe.W)
	hPinOnly := isPinOnlyChange(base, head, in.Probe.B, in.Probe.H)

	hwDiffs := gitprobe.DiffTree(in.Probe.H, in.Probe.W)
	diverged := make([]string, 0, len(hwDiffs))
	for _, d := range hwDiffs {
		diverged = append(diverged, d.Path)
	}

	return Projection{
		BranchKind:           ClassifyBranch(in.Probe.Branch, in.Probe.Detached, in.Probe.Unborn, in.RepoRoot, in.Config),
		HeadMatchesWorktree:  len(hwDiffs) == 0,
		WorktreeDivergedPath: diverged,
		PinOnlyConfigChange:  wPinOnly,
		BaseConfigCorrupted:  base.corrupted,
		Worktree:             projectCandidate(work, base, wPinOnly, in.Probe.B, in.Probe.W),
		Head:                 projectCandidate(head, base, hPinOnly, in.Probe.B, in.Probe.H),
	}
}

func resolveBaseConfig(baseBytes []byte, baseExists bool, curCfg config.RepoConfig, probe gitprobe.ProbeResult) resolvedConfig {
	if !baseExists {
		if blob, ok := probe.HistoryBlobs["B:.mdf/config.yaml"]; ok {
			baseBytes = blob
			baseExists = true
		}
	}
	if baseExists {
		parsed, err := config.ParseRepoConfigBytes(baseBytes)
		if err != nil {
			// Corrupted historical config in B must never block status/scope: conservatively treat as non-pin-only.
			return resolvedConfig{cfg: config.DefaultRepoConfig(), valid: false, corrupted: true}
		}
		return resolvedConfig{cfg: parsed, valid: true}
	}
	bEntry, bOK := probe.B.Get(".mdf/config.yaml")
	wEntry, wOK := probe.W.Get(".mdf/config.yaml")
	// If .mdf/config.yaml did not change between B and W (and exists), current config equals base config.
	if bOK && wOK && bEntry.OID == wEntry.OID {
		return resolvedConfig{cfg: curCfg, valid: true}
	}
	return resolvedConfig{cfg: config.DefaultRepoConfig(), valid: false}
}

func resolveHeadConfig(headBytes []byte, headExists bool, curCfg config.RepoConfig, base resolvedConfig, probe gitprobe.ProbeResult) resolvedConfig {
	if !headExists {
		if blob, ok := probe.HistoryBlobs["H:.mdf/config.yaml"]; ok {
			headBytes = blob
			headExists = true
		}
	}
	if headExists {
		parsed, err := config.ParseRepoConfigBytes(headBytes)
		if err != nil {
			return resolvedConfig{cfg: config.DefaultRepoConfig(), valid: false, corrupted: true}
		}
		return resolvedConfig{cfg: parsed, valid: true}
	}
	hEntry, hOK := probe.H.Get(".mdf/config.yaml")
	wEntry, wOK := probe.W.Get(".mdf/config.yaml")
	if (!hOK && !wOK) || (hOK && wOK && hEntry.OID == wEntry.OID) {
		return resolvedConfig{cfg: curCfg, valid: true}
	}
	bEntry, bOK := probe.B.Get(".mdf/config.yaml")
	if hOK && bOK && hEntry.OID == bEntry.OID {
		return base
	}
	if !hOK {
		return resolvedConfig{cfg: config.DefaultRepoConfig(), valid: true}
	}
	return resolvedConfig{cfg: config.DefaultRepoConfig(), valid: false}
}

func isPinOnlyChange(base, cand resolvedConfig, baseTree, candTree gitprobe.TreeView) bool {
	if !base.valid || !cand.valid {
		return false
	}
	bEntry, bOK := baseTree.Get(".mdf/config.yaml")
	cEntry, cOK := candTree.Get(".mdf/config.yaml")
	if !bOK || !cOK || bEntry.OID == cEntry.OID {
		return false
	}
	return equalIgnoringPin(base.cfg, cand.cfg)
}

func equalIgnoringPin(a, b config.RepoConfig) bool {
	a.Present = false
	b.Present = false
	a.MDFVersion = ""
	b.MDFVersion = ""
	a.MDFChecksumsSHA256 = ""
	b.MDFChecksumsSHA256 = ""
	return reflect.DeepEqual(a, b)
}

func equalModulesOnly(a, b config.RepoConfig) bool {
	a.Present, b.Present = false, false
	a.MDFVersion, b.MDFVersion = "", ""
	a.MDFChecksumsSHA256, b.MDFChecksumsSHA256 = "", ""
	a.Modules, b.Modules = nil, nil
	return reflect.DeepEqual(a, b)
}

func equalDailyVerifyGlobals(a, b config.RepoConfig) bool {
	a.Verification.Release = nil
	b.Verification.Release = nil
	return equalModulesOnly(a, b)
}

func equalDailyModule(a, b config.ModuleConfig) bool {
	a.Release = nil
	b.Release = nil
	return reflect.DeepEqual(a, b)
}

func projectCandidate(cand, base resolvedConfig, pinOnly bool, baseTree, candTree gitprobe.TreeView) CandidateScope {
	diffs := gitprobe.DiffTree(baseTree, candTree)
	return CandidateScope{
		CodeReview: projectCodeReview(cand.cfg, base.cfg, base.valid, pinOnly, diffs, baseTree, candTree),
		Verify:     projectVerify(cand.cfg, base.cfg, base.valid && cand.valid, pinOnly, diffs),
		Fact:       projectFact(cand.cfg, base.cfg, base.valid, pinOnly, diffs),
		Check:      projectCheck(cand.cfg, base.cfg, base.valid, diffs),
	}
}

func isContractPath(p string, curCfg, baseCfg config.RepoConfig, baseValid bool) bool {
	return matchesAnyPrefix(p, curCfg.Contracts) || (baseValid && matchesAnyPrefix(p, baseCfg.Contracts))
}

func isReviewRulePath(p string, curCfg, baseCfg config.RepoConfig, baseValid bool) bool {
	return matchesAnyPrefix(p, curCfg.ReviewRules) || (baseValid && matchesAnyPrefix(p, baseCfg.ReviewRules))
}

func isDesignRulePath(p string, curCfg, baseCfg config.RepoConfig, baseValid bool) bool {
	return matchesAnyPrefix(p, curCfg.DesignRules) || (baseValid && matchesAnyPrefix(p, baseCfg.DesignRules))
}

func isHookRulePath(p string, curCfg, baseCfg config.RepoConfig, baseValid bool) bool {
	if p != "" && (p == curCfg.Hooks.PostStart || p == curCfg.Hooks.PreFinish) {
		return true
	}
	return baseValid && p != "" && (p == baseCfg.Hooks.PostStart || p == baseCfg.Hooks.PreFinish)
}

// CollectTreeRefs collects sorted unique tree entries matching any of prefixes.
func CollectTreeRefs(tree gitprobe.TreeView, prefixes []string) []TreeRef {
	return collectTreeRefs(tree, prefixes)
}

func collectTreeRefs(tree gitprobe.TreeView, prefixes []string) []TreeRef {
	if len(prefixes) == 0 {
		return nil
	}
	seen := make(map[string]TreeRef)
	for _, pref := range sortedUnique(prefixes) {
		tree.ForEachPrefix(pref, func(p string, e gitprobe.TreeEntry) {
			seen[p] = TreeRef{Path: p, Mode: e.Mode, OID: e.OID}
		})
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]TreeRef, 0, len(seen))
	for _, ref := range seen {
		out = append(out, ref)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func projectCodeReview(curCfg, baseCfg config.RepoConfig, baseValid, pinOnly bool, diffs []gitprobe.TreeDiff, baseTree, candTree gitprobe.TreeView) CodeReviewScope {
	var changed []CodeReviewEntry
	for _, d := range diffs {
		if !isContractPath(d.Path, curCfg, baseCfg, baseValid) && IsHardIsolated(d.Path, pinOnly) {
			continue
		}
		changed = append(changed, CodeReviewEntry{
			Path:           d.Path,
			BaseMode:       d.From.Mode,
			BaseOID:        d.From.OID,
			CandMode:       d.To.Mode,
			CandOID:        d.To.OID,
			SubmoduleDirty: d.To.SubmoduleDirty,
		})
	}

	if len(changed) == 0 {
		return CodeReviewScope{EmptyScope: true}
	}

	contractPrefixes := curCfg.Contracts
	if baseValid && len(baseCfg.Contracts) > 0 {
		contractPrefixes = append(append([]string(nil), curCfg.Contracts...), baseCfg.Contracts...)
	}

	return CodeReviewScope{
		EmptyScope:    false,
		Changed:       changed,
		BaseContracts: collectTreeRefs(baseTree, contractPrefixes),
		ReviewRules:   collectTreeRefs(candTree, curCfg.ReviewRules),
	}
}

func projectVerify(curCfg, baseCfg config.RepoConfig, baseValid, pinOnly bool, diffs []gitprobe.TreeDiff) VerifyScope {
	directSet := make(map[string]struct{})
	propagateSet := make(map[string]struct{})
	unownedSet := make(map[string]struct{})
	conservative := false

	// Merge two-version module config diffs when .mdf/config.yaml changed (and not pin-only).
	configChanged := false
	for _, d := range diffs {
		if d.Path == ".mdf/config.yaml" && !pinOnly {
			configChanged = true
			break
		}
	}
	if configChanged {
		if !baseValid {
			conservative = true
			unownedSet[".mdf/config.yaml"] = struct{}{}
		} else {
			if !equalDailyVerifyGlobals(baseCfg, curCfg) {
				conservative = true
				unownedSet[".mdf/config.yaml"] = struct{}{}
			}
			for name, curMod := range curCfg.Modules {
				baseMod, ok := baseCfg.Modules[name]
				if !ok || !equalDailyModule(baseMod, curMod) {
					directSet[name] = struct{}{}
					propagateSet[name] = struct{}{}
				}
			}
			for name := range baseCfg.Modules {
				if _, ok := curCfg.Modules[name]; !ok {
					// A removed module may have been depended on or rearranged; conservatively verify all remaining.
					conservative = true
					unownedSet[".mdf/config.yaml"] = struct{}{}
				}
			}
		}
	}

	for _, d := range diffs {
		// 1) Explicit module extra_inputs trigger only that module's verify (even if isolated doc),
		//    matching computeModuleDigest where extra_inputs are module-exclusive.
		matchedExtra := false
		for name, mod := range curCfg.Modules {
			for _, extra := range mod.ExtraInputs {
				if ExtraInputMatches(d.Path, extra) {
					directSet[name] = struct{}{}
					matchedExtra = true
				}
			}
		}

		// 2) Contract changes trigger owning modules (or conservative all if unowned).
		if matchesAnyPrefix(d.Path, curCfg.Contracts) || (baseValid && matchesAnyPrefix(d.Path, baseCfg.Contracts)) {
			owned := matchModulesByPath(d.Path, curCfg.Modules)
			if len(owned) > 0 {
				for _, m := range owned {
					directSet[m] = struct{}{}
					propagateSet[m] = struct{}{}
				}
			} else {
				conservative = true
				unownedSet[d.Path] = struct{}{}
			}
			continue
		}

		if IsHardIsolated(d.Path, pinOnly) {
			continue
		}
		if d.Path == ".mdf/config.yaml" {
			// Already evaluated via two-version module config diff above.
			continue
		}

		matchedMods := matchModulesByPath(d.Path, curCfg.Modules)
		if len(matchedMods) > 0 {
			for _, m := range matchedMods {
				directSet[m] = struct{}{}
				propagateSet[m] = struct{}{}
			}
		} else if !matchedExtra {
			conservative = true
			unownedSet[d.Path] = struct{}{}
		}
	}

	direct := mapKeysSorted(directSet)
	unowned := mapKeysSorted(unownedSet)

	var required []string
	if conservative {
		if len(curCfg.Modules) > 0 {
			required = allModuleNamesSorted(curCfg.Modules)
		} else if len(baseCfg.Modules) > 0 {
			required = allModuleNamesSorted(baseCfg.Modules)
		}
	} else {
		reqSet := make(map[string]struct{}, len(directSet))
		for m := range directSet {
			reqSet[m] = struct{}{}
		}
		for _, m := range reverseClosure(mapKeysSorted(propagateSet), curCfg.Modules) {
			reqSet[m] = struct{}{}
		}
		required = mapKeysSorted(reqSet)
	}
	cacheInputs := forwardClosure(required, curCfg.Modules)

	return VerifyScope{
		EmptyScope:        !conservative && len(required) == 0,
		DirectModules:     direct,
		RequiredModules:   required,
		CacheInputModules: cacheInputs,
		ConservativeAll:   conservative,
		UnownedPaths:      unowned,
	}
}

func projectFact(curCfg, baseCfg config.RepoConfig, baseValid, pinOnly bool, diffs []gitprobe.TreeDiff) FactScope {
	var factDocs, contracts, rules, sources []string
	for _, d := range diffs {
		p := d.Path
		isContract := isContractPath(p, curCfg, baseCfg, baseValid)
		isRule := isReviewRulePath(p, curCfg, baseCfg, baseValid)
		defaultExcluded := isADRPath(p) || matchesAnyPrefix(p, curCfg.DisposableIgnored) || IsExcludedDirForConfig(p, curCfg)
		inFactRoots := matchesAnyPrefix(p, curCfg.FactRoots) || (baseValid && matchesAnyPrefix(p, baseCfg.FactRoots))
		if strings.HasSuffix(p, ".md") && (isExplicitModuleDocPath(p, curCfg, baseCfg, baseValid) || (inFactRoots && (isContract || isRule || !defaultExcluded))) {
			factDocs = append(factDocs, p)
		}
		if isContract {
			contracts = append(contracts, p)
		}
		if isRule {
			rules = append(rules, p)
		}
		if !strings.HasSuffix(p, ".md") && !IsHardIsolated(p, pinOnly) && !IsTestFile(p) && !IsGeneratedFileForConfig(p, curCfg) && isBehavioralSource(p, curCfg) && !matchesAnyPrefix(p, curCfg.DisposableIgnored) {
			sources = append(sources, p)
		}
	}
	empty := len(factDocs) == 0 && len(contracts) == 0 && len(rules) == 0 && len(sources) == 0
	return FactScope{
		EmptyScope:             empty,
		ChangedFactDocs:        factDocs,
		ChangedContracts:       contracts,
		ChangedReviewRules:     rules,
		ChangedBehaviorSources: sources,
	}
}

func isExplicitModuleDocPath(p string, curCfg, baseCfg config.RepoConfig, baseValid bool) bool {
	for _, mod := range curCfg.Modules {
		if matchesAnyPrefix(p, mod.Docs) {
			return true
		}
	}
	if baseValid {
		for _, mod := range baseCfg.Modules {
			if matchesAnyPrefix(p, mod.Docs) {
				return true
			}
		}
	}
	return false
}

type dirSegClass uint8

const (
	dirSegNone dirSegClass = iota
	dirSegArtifact
	dirSegStrict
)

func classifyExcludedDirSegment(p string) dirSegClass {
	slash := strings.LastIndexByte(p, '/')
	if slash < 0 {
		return dirSegNone
	}
	dir := p[:slash]
	class := dirSegNone
	for len(dir) > 0 {
		next := strings.IndexByte(dir, '/')
		var seg string
		if next < 0 {
			seg = dir
			dir = ""
		} else {
			seg = dir[:next]
			dir = dir[next+1:]
		}
		switch seg {
		case "vendor", "node_modules", "build", "gen", "generated":
			return dirSegStrict
		case "dist":
			class = dirSegArtifact
		}
	}
	return class
}

func isExplicitNonRootContractScope(p string, cfg config.RepoConfig) bool {
	for _, root := range cfg.SourceRoots {
		if root != "" && root != "." && pathMatchesPrefix(p, root) {
			return true
		}
	}
	for _, mod := range cfg.Modules {
		for _, mp := range mod.EffectivePaths() {
			if mp != "" && mp != "." && pathMatchesPrefix(p, mp) {
				return true
			}
		}
	}
	return false
}

// IsExcludedDirSegment reports whether any directory segment of p matches an excluded
// third-party or generated directory name (vendor, node_modules, dist, build, gen, generated).
// The filename segment itself is never treated as a directory segment.
func IsExcludedDirSegment(p string) bool {
	return classifyExcludedDirSegment(p) != dirSegNone
}

// IsExcludedDirForConfig reports whether p falls under a default-excluded third-party or
// artifact directory segment under cfg. Third-party, build, and generated directories (vendor,
// node_modules, build, gen, generated) remain excluded by default; dist is excluded by default
// outside explicit non-root source_roots or module paths so declared source code under dist
// directories is never silently dropped.
func IsExcludedDirForConfig(p string, cfg config.RepoConfig) bool {
	switch classifyExcludedDirSegment(p) {
	case dirSegStrict:
		return true
	case dirSegArtifact:
		return !isExplicitNonRootContractScope(p, cfg)
	default:
		return false
	}
}

func projectCheck(curCfg, baseCfg config.RepoConfig, baseValid bool, diffs []gitprobe.TreeDiff) CheckScope {
	var paths []string
	for _, d := range diffs {
		p := d.Path
		if (d.FromExist && !d.ToExist) ||
			isContractPath(p, curCfg, baseCfg, baseValid) ||
			isReviewRulePath(p, curCfg, baseCfg, baseValid) ||
			isDesignRulePath(p, curCfg, baseCfg, baseValid) ||
			isHookRulePath(p, curCfg, baseCfg, baseValid) ||
			isExplicitModuleDocPath(p, curCfg, baseCfg, baseValid) ||
			p == ".mdf/config.yaml" ||
			p == ".agents/skills/mdf" || strings.HasPrefix(p, ".agents/skills/mdf/") ||
			p == "CHANGELOG.md" || p == "changes" || strings.HasPrefix(p, "changes/") ||
			(!IsTestFile(p) && !IsGeneratedFileForConfig(p, curCfg) && isBehavioralSource(p, curCfg) && !matchesAnyPrefix(p, curCfg.DisposableIgnored)) ||
			(strings.HasSuffix(p, ".md") && !isADRPath(p) && !matchesAnyPrefix(p, curCfg.DisposableIgnored) && !IsExcludedDirForConfig(p, curCfg)) {
			paths = append(paths, p)
		}
	}
	return CheckScope{
		EmptyScope:   len(paths) == 0,
		ChangedPaths: paths,
	}
}

func isADRPath(p string) bool {
	return p == "docs/context/adr" || strings.HasPrefix(p, "docs/context/adr/")
}

// IsTestFile reports whether p is a test source file or lives under a test/tests/__tests__ directory segment.
func IsTestFile(p string) bool {
	slash := strings.LastIndexByte(p, '/')
	base := p
	if slash >= 0 {
		base = p[slash+1:]
		dir := p[:slash]
		for len(dir) > 0 {
			next := strings.IndexByte(dir, '/')
			var seg string
			if next < 0 {
				seg = dir
				dir = ""
			} else {
				seg = dir[:next]
				dir = dir[next+1:]
			}
			if seg == "test" || seg == "tests" || seg == "__tests__" {
				return true
			}
		}
	}
	if strings.HasSuffix(base, "_test.go") || strings.HasSuffix(base, "_test.py") ||
		(strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py")) {
		return true
	}
	for _, suf := range []string{".test.ts", ".test.tsx", ".test.js", ".test.jsx", ".spec.ts", ".spec.tsx", ".spec.js", ".spec.jsx"} {
		if strings.HasSuffix(base, suf) {
			return true
		}
	}
	return false
}

// IsGeneratedFile reports whether p is a generated source file or lives under an excluded directory segment.
func IsGeneratedFile(p string) bool {
	return IsExcludedDirSegment(p) || isGeneratedFilename(p)
}

// IsGeneratedFileForConfig reports whether p is a generated source file or lives under a
// default-excluded directory segment under cfg.
func IsGeneratedFileForConfig(p string, cfg config.RepoConfig) bool {
	return IsExcludedDirForConfig(p, cfg) || isGeneratedFilename(p)
}

func isGeneratedFilename(p string) bool {
	base := p
	if slash := strings.LastIndexByte(p, '/'); slash >= 0 {
		base = p[slash+1:]
	}
	if strings.HasSuffix(base, ".pb.go") || strings.HasSuffix(base, "_gen.go") ||
		strings.HasSuffix(base, ".gen.go") || strings.HasSuffix(base, "_generated.go") ||
		strings.HasSuffix(base, "_string.go") {
		return true
	}
	if (strings.HasPrefix(base, "mock_") || strings.HasPrefix(base, "zz_generated")) && strings.HasSuffix(base, ".go") {
		return true
	}
	return false
}

func isBehavioralSource(p string, cfg config.RepoConfig) bool {
	if matchesAnyPrefix(p, cfg.SourceRoots) {
		return true
	}
	for _, mod := range cfg.Modules {
		if matchesAnyPrefix(p, mod.EffectivePaths()) {
			return true
		}
	}
	return false
}

func matchModulesByPath(p string, mods map[string]config.ModuleConfig) []string {
	var out []string
	for name, mod := range mods {
		if matchesAnyPrefix(p, mod.EffectivePaths()) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// MatchesAnyPrefix reports whether p matches any normalized POSIX path prefix.
func MatchesAnyPrefix(p string, prefixes []string) bool {
	return matchesAnyPrefix(p, prefixes)
}

// PathMatchesPrefix reports whether p equals prefix or resides under prefix/.
func PathMatchesPrefix(p, prefix string) bool {
	return pathMatchesPrefix(p, prefix)
}

func matchesAnyPrefix(p string, prefixes []string) bool {
	for _, pref := range prefixes {
		if pathMatchesPrefix(p, pref) {
			return true
		}
	}
	return false
}

func pathMatchesPrefix(p, prefix string) bool {
	if prefix == "" {
		return false
	}
	if prefix == "." {
		return true
	}
	return strings.HasPrefix(p, prefix) && (len(p) == len(prefix) || p[len(prefix)] == '/')
}

func reverseClosure(seeds []string, mods map[string]config.ModuleConfig) []string {
	if len(seeds) == 0 {
		return nil
	}
	rev := make(map[string][]string, len(mods))
	for name, mod := range mods {
		for _, dep := range mod.DependsOn {
			rev[dep] = append(rev[dep], name)
		}
	}
	return traverseClosure(seeds, mods, func(cur string) []string { return rev[cur] })
}

func forwardClosure(seeds []string, mods map[string]config.ModuleConfig) []string {
	return traverseClosure(seeds, mods, func(cur string) []string { return mods[cur].DependsOn })
}

func traverseClosure(seeds []string, mods map[string]config.ModuleConfig, neighbors func(string) []string) []string {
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
		for _, next := range neighbors(cur) {
			enqueue(next)
		}
	}
	return mapKeysSorted(visited)
}

func allModuleNamesSorted(mods map[string]config.ModuleConfig) []string {
	out := make([]string, 0, len(mods))
	for name := range mods {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func mapKeysSorted(m map[string]struct{}) []string {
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

func sortedUnique(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	m := make(map[string]struct{}, len(items))
	for _, it := range items {
		m[it] = struct{}{}
	}
	return mapKeysSorted(m)
}
