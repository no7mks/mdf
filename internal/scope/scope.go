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

// IsHardIsolated reports whether repo-relative POSIX path p belongs to the
// hard-isolated narrative/maintenance domain excluded from code_digest and default verify.
// Note: downstream thin entry ".agents/skills/mdf/**" IS isolated, whereas this repo's
// own production source "skills/mdf/**" is NOT isolated.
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
	if p == ".agents/skills/mdf" || strings.HasPrefix(p, ".agents/skills/mdf/") {
		return true
	}
	if p == ".mdf/config.yaml" && pinOnlyConfig {
		return true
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
	for _, p := range []string{".mdf", "docs", "changes", ".github"} {
		add(p)
	}
	for _, list := range [][]string{cfg.SourceRoots, cfg.FactRoots, cfg.Contracts, cfg.ReviewRules} {
		for _, p := range list {
			add(p)
		}
	}
	for _, tb := range cfg.TrustBoundaries {
		if norm, err := config.NormalizeRepoPath(tb); err == nil && (strings.Contains(norm, "/") || strings.Contains(norm, ".")) {
			add(norm)
		}
	}
	for _, mod := range cfg.Modules {
		add(mod.Path)
		for _, extra := range mod.ExtraInputs {
			add(extra)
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

// Project computes the full multi-domain hard-isolated projections for W and H.
func Project(in ProjectInput) Projection {
	pinOnly, baseCfg, baseValid, baseCorrupted := analyzeBaseConfig(in.BaseConfigBytes, in.BaseConfigExists, in.Config, in.Probe)
	hwDiffs := gitprobe.DiffTree(in.Probe.H, in.Probe.W)
	diverged := make([]string, 0, len(hwDiffs))
	for _, d := range hwDiffs {
		diverged = append(diverged, d.Path)
	}

	return Projection{
		BranchKind:           ClassifyBranch(in.Probe.Branch, in.Probe.Detached, in.Probe.Unborn, in.RepoRoot, in.Config),
		HeadMatchesWorktree:  len(hwDiffs) == 0,
		WorktreeDivergedPath: diverged,
		PinOnlyConfigChange:  pinOnly,
		BaseConfigCorrupted:  baseCorrupted,
		Worktree:             projectCandidate(in.Config, baseCfg, baseValid, pinOnly, in.Probe.B, in.Probe.W),
		Head:                 projectCandidate(in.Config, baseCfg, baseValid, pinOnly, in.Probe.B, in.Probe.H),
	}
}

func analyzeBaseConfig(baseBytes []byte, baseExists bool, curCfg config.RepoConfig, probe gitprobe.ProbeResult) (pinOnly bool, baseCfg config.RepoConfig, baseValid bool, baseCorrupted bool) {
	bEntry, bOK := probe.B.Get(".mdf/config.yaml")
	wEntry, wOK := probe.W.Get(".mdf/config.yaml")

	// If .mdf/config.yaml did not change between B and W (and exists), current config equals base config.
	if bOK && wOK && bEntry.OID == wEntry.OID && !baseExists {
		return false, curCfg, true, false
	}
	if !baseExists {
		return false, config.DefaultRepoConfig(), false, false
	}
	parsed, err := config.ParseRepoConfigBytes(baseBytes)
	if err != nil {
		// Corrupted historical config in B must never block status/scope: conservatively treat as non-pin-only.
		return false, config.DefaultRepoConfig(), false, true
	}
	return equalIgnoringPin(parsed, curCfg), parsed, true, false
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

func projectCandidate(curCfg, baseCfg config.RepoConfig, baseValid, pinOnly bool, baseTree, candTree gitprobe.TreeView) CandidateScope {
	diffs := gitprobe.DiffTree(baseTree, candTree)
	return CandidateScope{
		CodeReview: projectCodeReview(curCfg, pinOnly, diffs, baseTree, candTree),
		Verify:     projectVerify(curCfg, baseCfg, baseValid, pinOnly, diffs),
		Fact:       projectFact(curCfg, pinOnly, diffs),
		Check:      projectCheck(curCfg, diffs),
	}
}

func projectCodeReview(cfg config.RepoConfig, pinOnly bool, diffs []gitprobe.TreeDiff, baseTree, candTree gitprobe.TreeView) CodeReviewScope {
	var changed []CodeReviewEntry
	for _, d := range diffs {
		if IsHardIsolated(d.Path, pinOnly) {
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

	var baseContracts []TreeRef
	for _, cp := range sortedUnique(cfg.Contracts) {
		if e, ok := baseTree.Get(cp); ok {
			baseContracts = append(baseContracts, TreeRef{Path: cp, Mode: e.Mode, OID: e.OID})
		}
	}
	var reviewRules []TreeRef
	for _, rp := range sortedUnique(cfg.ReviewRules) {
		if e, ok := candTree.Get(rp); ok {
			reviewRules = append(reviewRules, TreeRef{Path: rp, Mode: e.Mode, OID: e.OID})
		}
	}

	return CodeReviewScope{
		EmptyScope:    false,
		Changed:       changed,
		BaseContracts: baseContracts,
		ReviewRules:   reviewRules,
	}
}

func projectVerify(curCfg, baseCfg config.RepoConfig, baseValid, pinOnly bool, diffs []gitprobe.TreeDiff) VerifyScope {
	directSet := make(map[string]struct{})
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
			if !equalModulesOnly(baseCfg, curCfg) {
				conservative = true
				unownedSet[".mdf/config.yaml"] = struct{}{}
			}
			for name, curMod := range curCfg.Modules {
				baseMod, ok := baseCfg.Modules[name]
				if !ok || !reflect.DeepEqual(baseMod, curMod) {
					directSet[name] = struct{}{}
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
		// 1) Explicit module extra_inputs always trigger that module's verify (even if isolated doc).
		matchedExtra := false
		for name, mod := range curCfg.Modules {
			for _, extra := range mod.ExtraInputs {
				if pathMatchesPrefix(d.Path, extra) {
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
		required = allModuleNamesSorted(curCfg.Modules)
	} else {
		required = reverseClosure(direct, curCfg.Modules)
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

func projectFact(cfg config.RepoConfig, pinOnly bool, diffs []gitprobe.TreeDiff) FactScope {
	var factDocs, contracts, rules, sources []string
	for _, d := range diffs {
		p := d.Path
		if matchesAnyPrefix(p, cfg.FactRoots) && !isADRPath(p) {
			factDocs = append(factDocs, p)
		}
		if matchesAnyPrefix(p, cfg.Contracts) {
			contracts = append(contracts, p)
		}
		if matchesAnyPrefix(p, cfg.ReviewRules) {
			rules = append(rules, p)
		}
		if !IsHardIsolated(p, pinOnly) && !isTestSourceFile(p) && isBehavioralSource(p, cfg) {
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

func projectCheck(cfg config.RepoConfig, diffs []gitprobe.TreeDiff) CheckScope {
	var paths []string
	for _, d := range diffs {
		p := d.Path
		if (matchesAnyPrefix(p, cfg.FactRoots) && !isADRPath(p)) ||
			matchesAnyPrefix(p, cfg.Contracts) ||
			matchesAnyPrefix(p, cfg.ReviewRules) ||
			p == ".mdf/config.yaml" ||
			p == ".agents/skills/mdf" || strings.HasPrefix(p, ".agents/skills/mdf/") ||
			(!isTestSourceFile(p) && isBehavioralSource(p, cfg)) {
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

func isTestSourceFile(p string) bool {
	return strings.HasSuffix(p, "_test.go")
}

func isBehavioralSource(p string, cfg config.RepoConfig) bool {
	if matchesAnyPrefix(p, cfg.SourceRoots) {
		return true
	}
	for _, mod := range cfg.Modules {
		if pathMatchesPrefix(p, mod.Path) {
			return true
		}
	}
	return false
}

func matchModulesByPath(p string, mods map[string]config.ModuleConfig) []string {
	var out []string
	for name, mod := range mods {
		if pathMatchesPrefix(p, mod.Path) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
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
	return p == prefix || strings.HasPrefix(p, prefix+"/")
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
	visited := make(map[string]struct{}, len(seeds))
	queue := make([]string, 0, len(seeds))
	for _, s := range seeds {
		if _, ok := mods[s]; !ok {
			continue
		}
		if _, seen := visited[s]; !seen {
			visited[s] = struct{}{}
			queue = append(queue, s)
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, parent := range rev[cur] {
			if _, seen := visited[parent]; !seen {
				visited[parent] = struct{}{}
				queue = append(queue, parent)
			}
		}
	}
	return mapKeysSorted(visited)
}

func forwardClosure(seeds []string, mods map[string]config.ModuleConfig) []string {
	if len(seeds) == 0 {
		return nil
	}
	visited := make(map[string]struct{}, len(seeds))
	queue := make([]string, 0, len(seeds))
	for _, s := range seeds {
		if _, ok := mods[s]; !ok {
			continue
		}
		if _, seen := visited[s]; !seen {
			visited[s] = struct{}{}
			queue = append(queue, s)
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, dep := range mods[cur].DependsOn {
			if _, ok := mods[dep]; !ok {
				continue
			}
			if _, seen := visited[dep]; !seen {
				visited[dep] = struct{}{}
				queue = append(queue, dep)
			}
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
