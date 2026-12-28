package worktree

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

// DesignOptions configures passive read-only `mdf design [--review] [--final <ref>] [--against <ref>] [--model <hint>] [<path>...]`.
type DesignOptions struct {
	WorkDir    string
	Review     bool
	FinalSet   bool
	FinalRef   string
	AgainstRef string
	ModelSet   bool
	ModelHint  string
	Paths      []string
	Runner     gitprobe.GitRunner
}

// DesignResult summarizes repository context for host-driven design or design-review.
type DesignResult struct {
	Mode            string             `json:"mode"`
	FinalRef        string             `json:"final_ref,omitempty"`
	Branch          string             `json:"branch"`
	BranchKind      scope.BranchKind   `json:"branch_kind"`
	TargetRef       string             `json:"target_ref"`
	BaseState       gitprobe.BaseState `json:"base_state"`
	ChangedPaths    []string           `json:"changed_paths,omitempty"`
	NarrowPaths     []string           `json:"narrow_paths,omitempty"`
	FactRoots       []string           `json:"fact_roots,omitempty"`
	Contracts       []string           `json:"contracts,omitempty"`
	DesignRules     []string           `json:"design_rules,omitempty"`
	TrustBoundaries []string           `json:"trust_boundaries,omitempty"`
	Warnings        []string           `json:"-"`
}

// ImplementOptions configures passive read-only `mdf implement [--against <ref>] [--model <hint>] [<path>...]`.
type ImplementOptions struct {
	WorkDir    string
	AgainstRef string
	ModelSet   bool
	ModelHint  string
	Paths      []string
	Runner     gitprobe.GitRunner
}

// VerificationTarget exposes repository-level verification override commands.
type VerificationTarget struct {
	LintCmd       string  `json:"lint_cmd,omitempty"`
	BuildCmd      string  `json:"build_cmd,omitempty"`
	TestCmd       string  `json:"test_cmd,omitempty"`
	CoverageCmd   string  `json:"coverage_cmd,omitempty"`
	CoverageMin   float64 `json:"coverage_min,omitempty"`
	ExternalState bool    `json:"external_state,omitempty"`
}

// ModuleTarget exposes an impacted module's verification/lint/build/coverage commands for host-driven TDD.
type ModuleTarget struct {
	Name          string   `json:"name"`
	Path          string   `json:"path"`
	Paths         []string `json:"paths,omitempty"`
	TestCmd       string   `json:"test_cmd,omitempty"`
	LintCmd       string   `json:"lint_cmd,omitempty"`
	BuildCmd      string   `json:"build_cmd,omitempty"`
	CoverageCmd   string   `json:"coverage_cmd,omitempty"`
	Parallel      bool     `json:"parallel,omitempty"`
	ExternalState bool     `json:"external_state,omitempty"`
}

// ImplementResult summarizes repository context and impacted module commands for host implementation.
type ImplementResult struct {
	Branch          string              `json:"branch"`
	BranchKind      scope.BranchKind    `json:"branch_kind"`
	TargetRef       string              `json:"target_ref"`
	BaseState       gitprobe.BaseState  `json:"base_state"`
	Verification    *VerificationTarget `json:"verification,omitempty"`
	ImpactedModules []ModuleTarget      `json:"impacted_modules,omitempty"`
	ChangedPaths    []string            `json:"changed_paths,omitempty"`
	NarrowPaths     []string            `json:"narrow_paths,omitempty"`
}

// ClarifyOptions configures passive read-only `mdf clarify [--against <ref>] [--model <hint>] <topic...>`.
type ClarifyOptions struct {
	WorkDir    string
	Topic      string
	AgainstSet bool
	AgainstRef string
	ModelSet   bool
	ModelHint  string
	Runner     gitprobe.GitRunner
}

// ClarifyResult summarizes context for host-driven requirement stress-testing.
type ClarifyResult struct {
	Topic      string             `json:"topic"`
	Standalone bool               `json:"standalone,omitempty"`
	Branch     string             `json:"branch,omitempty"`
	BranchKind scope.BranchKind   `json:"branch_kind,omitempty"`
	TargetRef  string             `json:"target_ref,omitempty"`
	BaseState  gitprobe.BaseState `json:"base_state,omitempty"`
}

type probeContext struct {
	repo  gitprobe.RepoInfo
	eff   config.EffectiveConfig
	probe gitprobe.ProbeResult
	proj  scope.Projection
}

func probeReadOnlyContext(workDir, againstRef, modelHint string, paths []string, runner gitprobe.GitRunner) (probeContext, error) {
	repo, err := gitprobe.DiscoverRepo(workDir)
	if err != nil {
		return probeContext{}, err
	}
	return probeReadOnlyContextWithRepo(repo, againstRef, modelHint, paths, runner)
}

func probeReadOnlyContextWithRepo(repo gitprobe.RepoInfo, againstRef, modelHint string, paths []string, runner gitprobe.GitRunner) (probeContext, error) {
	eff, err := config.LoadEffective(repo.Root, config.Overrides{
		TargetRef:   againstRef,
		ModelHint:   modelHint,
		NarrowPaths: paths,
	})
	if err != nil {
		return probeContext{}, err
	}
	probeRes, err := gitprobe.Probe(repo, gitprobe.Options{
		TargetRef:       eff.TargetRef,
		ManagedPrefixes: scope.ManagedPrefixes(eff.Repo),
		HistoryPaths:    []string{".mdf/config.yaml"},
		Runner:          runner,
	})
	if err != nil {
		return probeContext{}, err
	}
	baseCfgBytes, baseCfgExists := probeRes.HistoryBlobs["B:.mdf/config.yaml"]
	headCfgBytes, headCfgExists := probeRes.HistoryBlobs["H:.mdf/config.yaml"]
	proj := scope.Project(scope.ProjectInput{
		RepoRoot:         repo.Root,
		Config:           eff.Repo,
		BaseConfigBytes:  baseCfgBytes,
		BaseConfigExists: baseCfgExists,
		HeadConfigBytes:  headCfgBytes,
		HeadConfigExists: headCfgExists,
		Probe:            probeRes,
	})
	return probeContext{repo: repo, eff: eff, probe: probeRes, proj: proj}, nil
}

func applyModelOverride(in []config.AgentPref, modelHint string) []dispatch.AgentPref {
	hint := strings.TrimSpace(modelHint)
	if len(in) == 0 {
		if hint == "" {
			return nil
		}
		return []dispatch.AgentPref{{Harness: "auto", Model: hint}}
	}
	out := make([]dispatch.AgentPref, len(in))
	for i, p := range in {
		model := p.Model
		if hint != "" {
			model = hint
		}
		out[i] = dispatch.AgentPref{
			Harness: p.Harness,
			Model:   model,
			Effort:  p.Effort,
		}
	}
	return out
}

func collectChangedPaths(cand scope.CandidateScope) []string {
	seen := make(map[string]struct{})
	for _, ch := range cand.CodeReview.Changed {
		seen[ch.Path] = struct{}{}
	}
	for _, p := range cand.Check.ChangedPaths {
		seen[p] = struct{}{}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// PrepareDesign builds a 100% read-only passive dispatch hint for design, design --review, or design --final <ref>.
func PrepareDesign(opts DesignOptions) (DesignResult, *dispatch.Hint, error) {
	if opts.FinalSet && strings.TrimSpace(opts.FinalRef) == "" {
		return DesignResult{}, nil, errcode.New(errcode.ErrInvalidUsage, "flag --final requires a non-empty <ref>")
	}
	if opts.ModelSet && strings.TrimSpace(opts.ModelHint) == "" {
		return DesignResult{}, nil, errcode.New(errcode.ErrInvalidUsage, "flag --model requires a non-empty <hint>")
	}
	finalRef := strings.TrimSpace(opts.FinalRef)
	modelHint := strings.TrimSpace(opts.ModelHint)

	pc, err := probeReadOnlyContext(opts.WorkDir, opts.AgainstRef, modelHint, opts.Paths, opts.Runner)
	if err != nil {
		return DesignResult{}, nil, err
	}

	changed := collectChangedPaths(pc.proj.Worktree)
	hintScope := pc.eff.Overrides.NarrowPaths
	if len(hintScope) == 0 {
		hintScope = changed
	}
	if len(hintScope) == 0 {
		hintScope = append([]string(nil), pc.eff.Repo.SourceRoots...)
	}

	var (
		mode       string
		role       string
		readOnly   bool
		stagePrefs []config.AgentPref
		disclosure string
	)
	switch {
	case opts.Review:
		role = "design_review"
		readOnly = true
		stagePrefs = pc.eff.User.Stages["design_review"]
		if finalRef != "" {
			mode = "design_review_final"
			disclosure = fmt.Sprintf("Read-only adversarial design review anchored to finalized [FINAL] PRP %q. Dispatch an independent read-only reviewer if supported by the host; otherwise disclose single-agent execution truthfully without forging multi-model sign-off.", finalRef)
		} else {
			mode = "design_review"
			disclosure = "Read-only adversarial design review focusing on over-design, performance regression, security boundaries, and contract fidelity. Dispatch an independent read-only reviewer if supported; otherwise disclose single-agent execution truthfully."
		}
	case finalRef != "":
		mode = "design_final_map"
		role = "design_final_map"
		readOnly = true
		stagePrefs = pc.eff.User.Stages["design_review"]
		if len(stagePrefs) == 0 {
			stagePrefs = pc.eff.User.Stages["implement"]
		}
		disclosure = fmt.Sprintf("Verify current scope aligns with finalized [FINAL] PRP %q and map directly to implementation without re-authoring redundant specs; disclose any scope deviation explicitly.", finalRef)
	default:
		mode = "design"
		role = "design"
		readOnly = false
		stagePrefs = pc.eff.User.Stages["implement"]
		disclosure = "Produce a minimal, contract-aligned design for the scoped change; disclose single-agent execution if no independent design reviewer is dispatched."
	}

	designRules, designWarnings := resolveApplicableDesignRules(pc.probe.W, pc.eff.Repo.DesignRules, hintScope, pc.eff.Repo.Modules)
	trustBoundaries := append([]string(nil), pc.eff.Repo.TrustBoundaries...)

	res := DesignResult{
		Mode:            mode,
		FinalRef:        finalRef,
		Branch:          pc.probe.Branch,
		BranchKind:      pc.proj.BranchKind,
		TargetRef:       pc.eff.TargetRef,
		BaseState:       pc.probe.BaseState,
		ChangedPaths:    changed,
		NarrowPaths:     pc.eff.Overrides.NarrowPaths,
		FactRoots:       pc.eff.Repo.FactRoots,
		Contracts:       pc.eff.Repo.Contracts,
		DesignRules:     designRules,
		TrustBoundaries: trustBoundaries,
		Warnings:        designWarnings,
	}
	hint := &dispatch.Hint{
		Role:            role,
		Scope:           hintScope,
		Rules:           append([]string(nil), designRules...),
		TrustBoundaries: append([]string(nil), trustBoundaries...),
		ReadOnly:        readOnly,
		Agents:          applyModelOverride(stagePrefs, modelHint),
		DisclosureRule:  disclosure,
	}
	return res, hint, nil
}

func resolveApplicableDesignRules(tree gitprobe.TreeView, prefixes, scopePaths []string, mods map[string]config.ModuleConfig) ([]string, []string) {
	if len(prefixes) == 0 {
		return nil, nil
	}
	touched := make(map[string]struct{})
	if len(scopePaths) > 0 && len(mods) > 0 {
		for _, sp := range scopePaths {
			for name, mod := range mods {
				for _, mp := range mod.EffectivePaths() {
					if mp == "." || sp == mp || strings.HasPrefix(sp, mp+"/") || strings.HasPrefix(mp, sp+"/") {
						touched[name] = struct{}{}
						break
					}
				}
			}
		}
	}
	included := func(p string) bool {
		if len(scopePaths) == 0 || len(mods) == 0 {
			return true
		}
		var owners []string
		for name, mod := range mods {
			if scope.MatchesAnyPrefix(p, mod.EffectivePaths()) {
				owners = append(owners, name)
			}
		}
		if len(owners) == 0 {
			return true
		}
		for _, name := range owners {
			if _, ok := touched[name]; ok {
				return true
			}
		}
		return false
	}

	uniqPrefixes := make([]string, 0, len(prefixes))
	seenPref := make(map[string]struct{}, len(prefixes))
	for _, pref := range prefixes {
		if _, dup := seenPref[pref]; dup {
			continue
		}
		seenPref[pref] = struct{}{}
		uniqPrefixes = append(uniqPrefixes, pref)
	}
	sort.Strings(uniqPrefixes)

	seenFiles := make(map[string]struct{})
	var warnings []string
	for _, pref := range uniqPrefixes {
		if !included(pref) {
			continue
		}
		matched := 0
		tree.ForEachPrefix(pref, func(p string, e gitprobe.TreeEntry) {
			if (e.Mode == "100644" || e.Mode == "100755") && included(p) {
				seenFiles[p] = struct{}{}
				matched++
			}
		})
		if matched == 0 {
			warnings = append(warnings, fmt.Sprintf("design_rules entry %q matches no files", pref))
		}
	}
	if len(seenFiles) == 0 {
		return nil, warnings
	}
	files := make([]string, 0, len(seenFiles))
	for f := range seenFiles {
		files = append(files, f)
	}
	sort.Strings(files)
	return files, warnings
}

// PrepareImplement builds a 100% read-only passive dispatch hint and impacted module command map for host implementation.
func PrepareImplement(opts ImplementOptions) (ImplementResult, *dispatch.Hint, error) {
	if opts.ModelSet && strings.TrimSpace(opts.ModelHint) == "" {
		return ImplementResult{}, nil, errcode.New(errcode.ErrInvalidUsage, "flag --model requires a non-empty <hint>")
	}
	modelHint := strings.TrimSpace(opts.ModelHint)

	pc, err := probeReadOnlyContext(opts.WorkDir, opts.AgainstRef, modelHint, opts.Paths, opts.Runner)
	if err != nil {
		return ImplementResult{}, nil, err
	}
	if pc.proj.BranchKind == scope.BranchDeploy {
		return ImplementResult{}, nil, errcode.New(errcode.ErrWorktreeProtected, "cannot run implement in persistent deploy worktree; switch to a delivery worktree")
	}

	modNames := make(map[string]struct{})
	for _, m := range pc.proj.Worktree.Verify.RequiredModules {
		modNames[m] = struct{}{}
	}
	for _, np := range pc.eff.Overrides.NarrowPaths {
		for name, mod := range pc.eff.Repo.Modules {
			for _, mp := range mod.EffectivePaths() {
				if np == mp || strings.HasPrefix(np, mp+"/") || strings.HasPrefix(mp, np+"/") || mp == "." {
					modNames[name] = struct{}{}
					break
				}
			}
		}
	}
	sortedMods := make([]string, 0, len(modNames))
	for m := range modNames {
		sortedMods = append(sortedMods, m)
	}
	sort.Strings(sortedMods)

	rv := pc.eff.Repo.Verification
	var verTarget *VerificationTarget
	if !rv.IsEmpty() {
		verTarget = &VerificationTarget{
			LintCmd:       rv.LintCmd,
			BuildCmd:      rv.BuildCmd,
			TestCmd:       rv.TestCmd,
			CoverageCmd:   rv.CoverageCmd,
			CoverageMin:   rv.CoverageMin,
			ExternalState: rv.ExternalState,
		}
	}
	impacted := make([]ModuleTarget, 0, len(sortedMods))
	for _, name := range sortedMods {
		mod, ok := pc.eff.Repo.Modules[name]
		if !ok {
			continue
		}
		testCmd := mod.TestCmd
		if strings.TrimSpace(rv.TestCmd) != "" {
			testCmd = ""
		}
		lintCmd := mod.LintCmd
		if strings.TrimSpace(rv.LintCmd) != "" {
			lintCmd = ""
		}
		buildCmd := mod.BuildCmd
		if strings.TrimSpace(rv.BuildCmd) != "" {
			buildCmd = ""
		}
		covCmd := mod.CoverageCmd
		if strings.TrimSpace(rv.CoverageCmd) != "" {
			covCmd = ""
		}
		impacted = append(impacted, ModuleTarget{
			Name:          name,
			Path:          mod.Path,
			Paths:         append([]string(nil), mod.EffectivePaths()...),
			TestCmd:       testCmd,
			LintCmd:       lintCmd,
			BuildCmd:      buildCmd,
			CoverageCmd:   covCmd,
			Parallel:      mod.Parallel,
			ExternalState: mod.ExternalState,
		})
	}

	changed := collectChangedPaths(pc.proj.Worktree)
	hintScope := pc.eff.Overrides.NarrowPaths
	if len(hintScope) == 0 {
		hintScope = changed
	}
	if len(hintScope) == 0 {
		hintScope = append([]string(nil), pc.eff.Repo.SourceRoots...)
	}

	res := ImplementResult{
		Branch:          pc.probe.Branch,
		BranchKind:      pc.proj.BranchKind,
		TargetRef:       pc.eff.TargetRef,
		BaseState:       pc.probe.BaseState,
		Verification:    verTarget,
		ImpactedModules: impacted,
		ChangedPaths:    changed,
		NarrowPaths:     pc.eff.Overrides.NarrowPaths,
	}
	hint := &dispatch.Hint{
		Role:           "implement",
		Scope:          hintScope,
		ReadOnly:       false,
		Agents:         applyModelOverride(pc.eff.User.Stages["implement"], modelHint),
		DisclosureRule: "Single-worktree TDD: write effective failing assertions (Red) first, then minimal implementation (Green); CLI enforces zero historical tdd_red lock. Disclose single-agent execution truthfully when no independent subagent is used.",
	}
	return res, hint, nil
}

const clarifyDisclosureRule = "Prefer host grilling skill or an independent read-only challenger to stress-test requirements and ambiguities before coding; disclose single-agent execution truthfully when no subagent is available."

// PrepareClarify builds a 100% read-only passive dispatch hint to stress-test requirements via grilling or independent challenger.
func PrepareClarify(opts ClarifyOptions) (ClarifyResult, *dispatch.Hint, error) {
	topic := strings.TrimSpace(opts.Topic)
	if topic == "" {
		return ClarifyResult{}, nil, errcode.New(errcode.ErrInvalidUsage, "clarify requires a non-empty <topic>")
	}
	if opts.ModelSet && strings.TrimSpace(opts.ModelHint) == "" {
		return ClarifyResult{}, nil, errcode.New(errcode.ErrInvalidUsage, "flag --model requires a non-empty <hint>")
	}
	modelHint := strings.TrimSpace(opts.ModelHint)
	requireRepo := opts.AgainstSet || strings.TrimSpace(opts.AgainstRef) != ""
	if opts.AgainstSet {
		if err := config.ValidateTargetRef(opts.AgainstRef); err != nil {
			return ClarifyResult{}, nil, err
		}
	}

	var (
		pc  probeContext
		err error
	)
	if requireRepo {
		pc, err = probeReadOnlyContext(opts.WorkDir, opts.AgainstRef, modelHint, nil, opts.Runner)
		if err != nil {
			return ClarifyResult{}, nil, err
		}
	} else {
		repo, dErr := gitprobe.DiscoverRepo(opts.WorkDir)
		if dErr != nil {
			if code, ok := errcode.CodeOf(dErr); ok && code == errcode.ErrNotGitRepo && isConfirmedNonGitDir(opts.WorkDir) {
				userCfg, uErr := config.LoadUserConfig()
				if uErr != nil {
					return ClarifyResult{}, nil, uErr
				}
				return ClarifyResult{
						Topic:      topic,
						Standalone: true,
					}, &dispatch.Hint{
						Role:           "clarify",
						ReadOnly:       true,
						Agents:         applyModelOverride(userCfg.Stages["clarify"], modelHint),
						DisclosureRule: clarifyDisclosureRule,
					}, nil
			}
			return ClarifyResult{}, nil, dErr
		}
		pc, err = probeReadOnlyContextWithRepo(repo, opts.AgainstRef, modelHint, nil, opts.Runner)
		if err != nil {
			return ClarifyResult{}, nil, err
		}
	}

	hintScope := collectChangedPaths(pc.proj.Worktree)
	if len(hintScope) == 0 {
		hintScope = append([]string(nil), pc.eff.Repo.FactRoots...)
	}

	res := ClarifyResult{
		Topic:      topic,
		Branch:     pc.probe.Branch,
		BranchKind: pc.proj.BranchKind,
		TargetRef:  pc.eff.TargetRef,
		BaseState:  pc.probe.BaseState,
	}
	hint := &dispatch.Hint{
		Role:           "clarify",
		Scope:          hintScope,
		ReadOnly:       true,
		Agents:         applyModelOverride(pc.eff.User.Stages["clarify"], modelHint),
		DisclosureRule: clarifyDisclosureRule,
	}
	return res, hint, nil
}

func isConfirmedNonGitDir(workDir string) bool {
	dir := workDir
	if dir == "" {
		var err error
		dir, err = os.Getwd()
		if err != nil {
			return false
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	st, err := os.Stat(abs)
	if err != nil || !st.IsDir() {
		return false
	}
	if resolved, rErr := filepath.EvalSymlinks(abs); rErr == nil {
		abs = resolved
	}
	for cur := abs; ; {
		if _, err := os.Lstat(filepath.Join(cur, ".git")); err == nil || !errors.Is(err, os.ErrNotExist) {
			return false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return true
		}
		cur = parent
	}
}
