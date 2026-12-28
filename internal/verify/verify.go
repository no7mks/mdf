package verify

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

// ErrVerifyFailed is the machine error code returned on business verification failure.
const ErrVerifyFailed errcode.Code = "ERR_VERIFY_FAILED"

// Candidate selects which Git tree snapshot (worktree W or HEAD H) is verified.
type Candidate string

const (
	CandidateWorktree Candidate = "worktree"
	CandidateHead     Candidate = "head"
)

// Options configures a verify Plan, Run, or CheckCache invocation.
type Options struct {
	Repo                 gitprobe.RepoInfo
	EffectiveConfig      config.EffectiveConfig
	Probe                gitprobe.ProbeResult
	PlanOnly             bool
	Full                 bool
	NoCache              bool
	Modules              []string
	Jobs                 int
	NoFailFast           bool
	CoverageMin          float64
	HasCoverageMin       bool
	RerunFailed          bool
	JUnitPath            string
	Candidate            Candidate
	RequiredTests        map[string][]string
	RequireFreshExternal bool
	FreshExternalDigests map[string]string
	Runner               CommandRunner
	GitRunner            gitprobe.GitRunner
	Now                  func() time.Time
}

// StepResult records one command step (lint/test/coverage) inside a module execution.
type StepResult struct {
	Name       string   `json:"name"`
	Command    string   `json:"command,omitempty"`
	Argv       []string `json:"argv,omitempty"`
	Status     string   `json:"status"`
	ExitCode   int      `json:"exit_code"`
	DurationMs int64    `json:"duration_ms"`
	OutputTail string   `json:"output_tail,omitempty"`
}

// ModuleReport summarizes planning, cache status, and execution outcome for one module.
type ModuleReport struct {
	Name                 string              `json:"name"`
	Path                 string              `json:"path"`
	Status               string              `json:"status"`
	Level                int                 `json:"level"`
	Parallel             bool                `json:"parallel"`
	InputDigest          string              `json:"input_digest,omitempty"`
	EffectiveCoverageMin float64             `json:"effective_coverage_min,omitempty"`
	CacheHit             bool                `json:"cache_hit"`
	CacheMissReason      string              `json:"cache_miss_reason,omitempty"`
	CacheGranted         bool                `json:"cache_granted"`
	CacheDenyReason      string              `json:"cache_deny_reason,omitempty"`
	HasCoverage          bool                `json:"has_coverage"`
	CoveragePct          float64             `json:"coverage_pct,omitempty"`
	CoverageFormat       string              `json:"coverage_format,omitempty"`
	FailedStep           string              `json:"failed_step,omitempty"`
	FailedTestCount      int                 `json:"-"`
	Reason               string              `json:"reason,omitempty"`
	Dispatched           bool                `json:"dispatched"`
	Steps                []StepResult        `json:"steps,omitempty"`
	RerunStrategy        string              `json:"rerun_strategy,omitempty"`
	PreciseFilter        *bool               `json:"precise_filter,omitempty"`
	FallbackReason       string              `json:"fallback_reason,omitempty"`
	RerunTargets         []FailedTest        `json:"rerun_targets,omitempty"`
	UnpassedTargets      []FailedTest        `json:"unpassed_targets,omitempty"`
	UnmetRequiredTests   []RequiredTestIssue `json:"unmet_required_tests,omitempty"`
}

// Report is the structured JSON output payload emitted by mdf verify.
type Report struct {
	Mode               string              `json:"mode"`
	Candidate          Candidate           `json:"candidate"`
	TargetRef          string              `json:"target_ref"`
	Branch             string              `json:"branch"`
	DeliverySlug       string              `json:"delivery_slug,omitempty"`
	OK                 bool                `json:"ok"`
	EmptyScope         bool                `json:"empty_scope"`
	NarrowDiagnostic   bool                `json:"narrow_diagnostic,omitempty"`
	SuiteComplete      bool                `json:"suite_complete"`
	FullVerifyRequired bool                `json:"full_verify_required,omitempty"`
	ConservativeAll    bool                `json:"conservative_all,omitempty"`
	ExpansionReason    string              `json:"expansion_reason,omitempty"`
	UnownedPaths       []string            `json:"unowned_paths,omitempty"`
	DirectModules      []string            `json:"direct_modules,omitempty"`
	RequiredModules    []string            `json:"required_modules,omitempty"`
	Waves              [][]string          `json:"waves,omitempty"`
	DispatchedCommands int                 `json:"dispatched_commands"`
	RerunModules       []string            `json:"rerun_modules,omitempty"`
	RepoVerification   *ModuleReport       `json:"repo_verification,omitempty"`
	Modules            []ModuleReport      `json:"modules,omitempty"`
	UnmetRequiredTests []RequiredTestIssue `json:"unmet_required_tests,omitempty"`
	Reason             string              `json:"reason,omitempty"`
	DivergedPaths      []string            `json:"diverged_paths,omitempty"`
	Warnings           []string            `json:"warnings,omitempty"`
}

// CacheCheckResult is the read-only cache evaluation returned by CheckCache (for Step 4A).
type CacheCheckResult struct {
	Candidate          Candidate           `json:"candidate"`
	EmptyScope         bool                `json:"empty_scope"`
	AllCached          bool                `json:"all_cached"`
	NoRunnableCommands bool                `json:"no_runnable_commands,omitempty"`
	InputDigest        string              `json:"input_digest,omitempty"`
	RequiredModules    []string            `json:"required_modules,omitempty"`
	MissingModules     []string            `json:"missing_modules,omitempty"`
	UnmetRequiredTests []RequiredTestIssue `json:"unmet_required_tests,omitempty"`
	RepoVerification   *ModuleReport       `json:"repo_verification,omitempty"`
	Modules            []ModuleReport      `json:"modules,omitempty"`
}

type resolvedContext struct {
	candidate Candidate
	candCfg   config.RepoConfig
	candTree  gitprobe.TreeView
	candScope scope.VerifyScope
	baseCfg   config.RepoConfig
	baseValid bool
	proj      scope.Projection
	slug      string
	warnings  []string
	now       func() time.Time
	runner    CommandRunner
}

// Plan previews verification scope, cache hits, and topological execution waves without running commands.
func Plan(opts Options) (Report, error) {
	opts.PlanOnly = true
	return Run(context.Background(), opts)
}

// CheckCache evaluates whether all required modules for opts.Candidate satisfy verify_cache without executing commands.
func CheckCache(opts Options) (CacheCheckResult, error) {
	if opts.Candidate == "" {
		opts.Candidate = CandidateHead
	}
	if err := validateOptions(opts); err != nil {
		return CacheCheckResult{}, err
	}
	rc, err := resolveContext(opts)
	if err != nil {
		return CacheCheckResult{}, err
	}
	if len(opts.Modules) > 0 {
		if err := validateExplicitModules(opts.Modules, rc.candCfg.Modules); err != nil {
			return CacheCheckResult{}, err
		}
	}
	if len(opts.Modules) == 0 && !hasRequiredTests(opts.RequiredTests) && ((!opts.Full && rc.candScope.EmptyScope) || (opts.Full && isFullTreeEmpty(rc.candTree, rc.candCfg))) {
		return CacheCheckResult{
			Candidate:  rc.candidate,
			EmptyScope: true,
			AllCached:  true,
		}, nil
	}
	var unknownReqIssues []RequiredTestIssue
	for modName, tests := range opts.RequiredTests {
		if len(tests) == 0 {
			continue
		}
		if _, ok := rc.candCfg.Modules[modName]; !ok {
			for _, tName := range tests {
				unknownReqIssues = append(unknownReqIssues, RequiredTestIssue{Module: modName, Test: tName, Status: "not_recorded"})
			}
		}
	}
	targets := selectTargetModules(opts, rc)
	rv := rc.candCfg.Verification
	repoActive := rv.HasCommands()
	hasRepoTest := strings.TrimSpace(rv.TestCmd) != ""
	part := partitionTree(rc.candTree, rc.candCfg, rc.baseCfg, rc.baseValid)
	if !repoActive && (len(targets) == 0 || countRunnableCommandsWithRepo(targets, rc.candCfg.Modules, rv) == 0) {
		res := CacheCheckResult{
			Candidate:          rc.candidate,
			EmptyScope:         false,
			AllCached:          false,
			NoRunnableCommands: true,
			RequiredModules:    targets,
			MissingModules:     targets,
			UnmetRequiredTests: unknownReqIssues,
		}
		if len(targets) == 0 {
			res.InputDigest = computeUnownedScopeDigest(rc.candCfg, opts.Probe.B, part, rc.candScope.UnownedPaths)
			return res, nil
		}
		levels := computeTopoLevels(rc.candCfg.Modules)
		res.Modules = make([]ModuleReport, 0, len(targets))
		for _, name := range targets {
			mod := rc.candCfg.Modules[name]
			dig := computeModuleDigest(name, rc.candCfg, rc.baseCfg, rc.baseValid, opts.Probe.B, part, rc.candScope.UnownedPaths)
			issues := requiredTestsIssues(name, opts.RequiredTests[name], ModuleCacheEntry{}, false, dig)
			res.UnmetRequiredTests = append(res.UnmetRequiredTests, issues...)
			res.Modules = append(res.Modules, ModuleReport{
				Name:                 name,
				Path:                 mod.Path,
				Status:               "missing",
				Level:                levels[name],
				Parallel:             mod.Parallel,
				InputDigest:          dig.Digest,
				EffectiveCoverageMin: effectiveCoverageMin(mod.CoverageMin, opts.CoverageMin, opts.HasCoverageMin),
				CacheHit:             false,
				CacheMissReason:      "no_runnable_verify_commands",
				UnmetRequiredTests:   issues,
			})
		}
		return res, nil
	}
	coveredBy, uncovered := classifyTargetCoverage(opts, rc, targets)
	uncoveredSet := make(map[string]struct{}, len(uncovered))
	for _, name := range uncovered {
		uncoveredSet[name] = struct{}{}
	}
	cache, _, _, err := readVerifyCache(opts.Repo.CommonDir, rc.slug)
	if err != nil {
		return CacheCheckResult{}, err
	}
	var (
		repoRep    *ModuleReport
		repoDig    moduleDigest
		repoEntry  ModuleCacheEntry
		repoExists bool
		missing    []string
		allUnmet   = append([]RequiredTestIssue(nil), unknownReqIssues...)
	)
	if repoActive {
		repoDig = computeRepoVerifyDigest(rc.candCfg, opts.Probe.B, part, rc.candScope.UnownedPaths)
		if cache.Repo != nil {
			repoEntry = *cache.Repo
			repoExists = true
		}
		effRepoMin := effectiveCoverageMin(rv.CoverageMin, opts.CoverageMin, opts.HasCoverageMin)
		repoExt := repoExternalState(rv, targets, rc.candCfg.Modules)
		forceRepoExt := repoExt && opts.RequireFreshExternal && opts.FreshExternalDigests[repoCacheKey] != repoDig.Digest
		var repoReqTests []string
		if hasRepoTest {
			repoReqTests = collectCombinedRequiredTests(opts.RequiredTests, targets)
		}
		hit, missReason := isCacheHit(repoEntry, repoExists, repoDig, effRepoMin, opts.NoCache, forceRepoExt, repoReqTests...)
		rr := ModuleReport{
			Name:                 "repo_verification",
			Path:                 ".",
			InputDigest:          repoDig.Digest,
			EffectiveCoverageMin: effRepoMin,
			CacheHit:             hit,
			CacheMissReason:      missReason,
		}
		if hit {
			rr.Status = "cached"
			rr.HasCoverage = repoEntry.HasCoverage
			rr.CoveragePct = repoEntry.CoveragePct
			rr.CoverageFormat = repoEntry.CoverageFormat
		} else {
			rr.Status = "missing"
			missing = append(missing, "repo_verification")
		}
		repoRep = &rr
		if hasRepoTest && !hit {
			for _, name := range targets {
				if len(opts.RequiredTests[name]) == 0 {
					continue
				}
				issues := requiredTestsIssues(name, opts.RequiredTests[name], repoEntry, repoExists, repoDig)
				allUnmet = append(allUnmet, issues...)
				rr.UnmetRequiredTests = append(rr.UnmetRequiredTests, issues...)
			}
		}
	}
	levels := computeTopoLevels(rc.candCfg.Modules)
	modByName := make(map[string]ModuleReport, len(targets))
	for _, name := range targets {
		if _, isCovered := coveredBy[name]; isCovered {
			continue
		}
		mod := rc.candCfg.Modules[name]
		dig := computeModuleDigest(name, rc.candCfg, rc.baseCfg, rc.baseValid, opts.Probe.B, part, rc.candScope.UnownedPaths)
		effMin := effectiveCoverageMin(mod.CoverageMin, opts.CoverageMin, opts.HasCoverageMin)
		if _, isUncov := uncoveredSet[name]; isUncov {
			var issues []RequiredTestIssue
			if !hasRepoTest {
				issues = requiredTestsIssues(name, opts.RequiredTests[name], ModuleCacheEntry{}, false, dig)
				allUnmet = append(allUnmet, issues...)
			}
			modByName[name] = ModuleReport{
				Name:                 name,
				Path:                 mod.Path,
				Status:               "missing",
				Level:                levels[name],
				Parallel:             mod.Parallel,
				InputDigest:          dig.Digest,
				EffectiveCoverageMin: effMin,
				CacheHit:             false,
				CacheMissReason:      "no_runnable_verify_commands",
				UnmetRequiredTests:   issues,
			}
			missing = append(missing, name)
			continue
		}
		entry, exists := cache.Modules[name]
		modReqTests := opts.RequiredTests[name]
		if hasRepoTest {
			modReqTests = nil
		}
		modCovMin := effMin
		if strings.TrimSpace(rv.CoverageCmd) != "" {
			modCovMin = 0
		}
		forceModExt := mod.ExternalState && opts.RequireFreshExternal && opts.FreshExternalDigests[name] != dig.Digest
		hit, missReason := isCacheHit(entry, exists, dig, modCovMin, opts.NoCache, forceModExt, modReqTests...)
		var issues []RequiredTestIssue
		if !hit && len(modReqTests) > 0 {
			issues = requiredTestsIssues(name, modReqTests, entry, exists, dig)
			allUnmet = append(allUnmet, issues...)
		}
		mr := ModuleReport{
			Name:                 name,
			Path:                 mod.Path,
			Level:                levels[name],
			Parallel:             mod.Parallel,
			InputDigest:          dig.Digest,
			EffectiveCoverageMin: modCovMin,
			CacheHit:             hit,
			CacheMissReason:      missReason,
			UnmetRequiredTests:   issues,
		}
		if hit {
			mr.Status = "cached"
			mr.HasCoverage = entry.HasCoverage
			mr.CoveragePct = entry.CoveragePct
			mr.CoverageFormat = entry.CoverageFormat
		} else {
			mr.Status = "missing"
			missing = append(missing, name)
		}
		modByName[name] = mr
	}
	for _, name := range targets {
		coverers, isCovered := coveredBy[name]
		if !isCovered {
			continue
		}
		mod := rc.candCfg.Modules[name]
		dig := computeModuleDigest(name, rc.candCfg, rc.baseCfg, rc.baseValid, opts.Probe.B, part, rc.candScope.UnownedPaths)
		allCoverersCached := true
		for _, c := range coverers {
			if c == "repo_verification" {
				if repoRep == nil || !repoRep.CacheHit {
					allCoverersCached = false
					break
				}
				continue
			}
			if !modByName[c].CacheHit {
				allCoverersCached = false
				break
			}
		}
		mr := ModuleReport{
			Name:        name,
			Path:        mod.Path,
			Level:       levels[name],
			Parallel:    mod.Parallel,
			InputDigest: dig.Digest,
		}
		if allCoverersCached {
			mr.Status = "covered"
			mr.Reason = "covered_by:" + strings.Join(coverers, ",")
		} else {
			mr.Status = "missing"
			mr.CacheMissReason = "covering_module_uncached"
		}
		modByName[name] = mr
	}
	modReps := make([]ModuleReport, 0, len(targets))
	for _, name := range targets {
		modReps = append(modReps, modByName[name])
	}
	return CacheCheckResult{
		Candidate:          rc.candidate,
		EmptyScope:         false,
		AllCached:          len(missing) == 0 && len(unknownReqIssues) == 0,
		NoRunnableCommands: len(uncovered) > 0,
		RequiredModules:    targets,
		MissingModules:     missing,
		UnmetRequiredTests: allUnmet,
		RepoVerification:   repoRep,
		Modules:            modReps,
	}, nil
}

// CheckRecordedTests reads RecordedTests from verify_cache for opts.RequiredTests strictly bound
// to opts.Candidate (default CandidateHead), current InputDigest, and full suite Selection == "*".
// It performs zero command executions and zero disk writes.
func CheckRecordedTests(opts Options) (map[string]map[string]string, error) {
	if len(opts.RequiredTests) == 0 {
		return nil, nil
	}
	if opts.Candidate == "" {
		opts.Candidate = CandidateHead
	}
	if err := validateOptions(opts); err != nil {
		return nil, err
	}
	rc, err := resolveContext(opts)
	if err != nil {
		return nil, err
	}
	cache, _, _, err := readVerifyCache(opts.Repo.CommonDir, rc.slug)
	if err != nil {
		return nil, err
	}
	part := partitionTree(rc.candTree, rc.candCfg, rc.baseCfg, rc.baseValid)
	hasRepoTest := strings.TrimSpace(rc.candCfg.Verification.TestCmd) != ""
	var (
		repoDig   moduleDigest
		repoValid bool
	)
	if hasRepoTest && cache.Repo != nil {
		repoDig = computeRepoVerifyDigest(rc.candCfg, opts.Probe.B, part, rc.candScope.UnownedPaths)
		repoValid = cache.Repo.Status == "passed" && cache.Repo.Selection == "*" && cache.Repo.InputDigest == repoDig.Digest && !repoDig.SubmoduleDirty
	}
	out := make(map[string]map[string]string, len(opts.RequiredTests))
	for modName, tests := range opts.RequiredTests {
		if len(tests) == 0 {
			continue
		}
		if _, exists := rc.candCfg.Modules[modName]; !exists {
			continue
		}
		var rec map[string]string
		if hasRepoTest {
			if !repoValid {
				continue
			}
			rec = cache.Repo.RecordedTests
		} else {
			dig := computeModuleDigest(modName, rc.candCfg, rc.baseCfg, rc.baseValid, opts.Probe.B, part, rc.candScope.UnownedPaths)
			entry, ok := cache.Modules[modName]
			if !ok || entry.Status != "passed" || entry.Selection != "*" || entry.InputDigest != dig.Digest || dig.SubmoduleDirty {
				continue
			}
			rec = entry.RecordedTests
		}
		modOut := make(map[string]string, len(tests))
		for _, tName := range tests {
			if st, found := rec[tName]; found {
				modOut[tName] = st
			}
		}
		if len(modOut) > 0 {
			out[modName] = modOut
		}
	}
	return out, nil
}

// Run executes incremental/full verification, plan preview, or --rerun-failed targeted rerun.
func Run(ctx context.Context, opts Options) (Report, error) {
	if err := validateOptions(opts); err != nil {
		return Report{}, err
	}
	rc, err := resolveContext(opts)
	if err != nil {
		return Report{}, err
	}
	if opts.RerunFailed {
		return runRerunFailed(ctx, opts, rc)
	}
	return runStandardVerify(ctx, opts, rc)
}

func validateOptions(opts Options) error {
	if opts.Candidate != "" && opts.Candidate != CandidateWorktree && opts.Candidate != CandidateHead {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --candidate %q (must be 'worktree' or 'head')", opts.Candidate))
	}
	if opts.Jobs < 0 {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("--jobs must be >= 1, got %d", opts.Jobs))
	}
	if opts.HasCoverageMin {
		if math.IsNaN(opts.CoverageMin) || math.IsInf(opts.CoverageMin, 0) || opts.CoverageMin < 0 || opts.CoverageMin > 100 {
			return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("--coverage-min must be a finite number in [0, 100], got %v", opts.CoverageMin))
		}
	}
	if opts.JUnitPath != "" && !opts.RerunFailed {
		return errcode.New(errcode.ErrInvalidUsage, "--junit requires --rerun-failed")
	}
	if opts.RerunFailed {
		if opts.PlanOnly {
			return errcode.New(errcode.ErrInvalidUsage, "--rerun-failed cannot be combined with --plan")
		}
		if opts.Full {
			return errcode.New(errcode.ErrInvalidUsage, "--rerun-failed cannot be combined with --full")
		}
		if opts.Candidate == CandidateHead {
			return errcode.New(errcode.ErrInvalidUsage, "--rerun-failed cannot be combined with --candidate head")
		}
	}
	return nil
}

func resolveHeadConfigStrict(probe gitprobe.ProbeResult, worktreeCfg config.RepoConfig) (config.RepoConfig, error) {
	hEntry, hOK := probe.H.Get(".mdf/config.yaml")
	if !hOK {
		return config.DefaultRepoConfig(), nil
	}
	if blob, ok := probe.HistoryBlobs["H:.mdf/config.yaml"]; ok {
		parsed, err := config.ParseRepoConfigBytes(blob)
		if err != nil {
			return config.RepoConfig{}, err
		}
		return parsed, nil
	}
	if wEntry, wOK := probe.W.Get(".mdf/config.yaml"); wOK && wEntry.OID == hEntry.OID {
		return worktreeCfg, nil
	}
	if bEntry, bOK := probe.B.Get(".mdf/config.yaml"); bOK && bEntry.OID == hEntry.OID {
		if bBlob, ok := probe.HistoryBlobs["B:.mdf/config.yaml"]; ok {
			return config.ParseRepoConfigBytes(bBlob)
		}
	}
	return config.DefaultRepoConfig(), nil
}

func resolveBaseConfigForDigest(probe gitprobe.ProbeResult, worktreeCfg, headCfg config.RepoConfig) (config.RepoConfig, bool) {
	if blob, ok := probe.HistoryBlobs["B:.mdf/config.yaml"]; ok {
		parsed, err := config.ParseRepoConfigBytes(blob)
		if err != nil {
			return config.DefaultRepoConfig(), false
		}
		return parsed, true
	}
	bEntry, bOK := probe.B.Get(".mdf/config.yaml")
	if !bOK {
		return config.DefaultRepoConfig(), true
	}
	if wEntry, wOK := probe.W.Get(".mdf/config.yaml"); wOK && wEntry.OID == bEntry.OID {
		return worktreeCfg, true
	}
	if hEntry, hOK := probe.H.Get(".mdf/config.yaml"); hOK && hEntry.OID == bEntry.OID {
		return headCfg, true
	}
	return config.DefaultRepoConfig(), false
}

func resolveContext(opts Options) (resolvedContext, error) {
	cand := opts.Candidate
	if cand == "" {
		cand = CandidateWorktree
	}
	baseBlob, baseExists := opts.Probe.HistoryBlobs["B:.mdf/config.yaml"]
	headBlob, headExists := opts.Probe.HistoryBlobs["H:.mdf/config.yaml"]
	proj := scope.Project(scope.ProjectInput{
		RepoRoot:         opts.Repo.Root,
		Config:           opts.EffectiveConfig.Repo,
		BaseConfigBytes:  baseBlob,
		BaseConfigExists: baseExists,
		HeadConfigBytes:  headBlob,
		HeadConfigExists: headExists,
		Probe:            opts.Probe,
	})

	var (
		candCfg   config.RepoConfig
		candTree  gitprobe.TreeView
		candScope scope.VerifyScope
		headCfg   config.RepoConfig
	)
	if cand == CandidateHead {
		hc, err := resolveHeadConfigStrict(opts.Probe, opts.EffectiveConfig.Repo)
		if err != nil {
			return resolvedContext{}, err
		}
		headCfg = hc
		candCfg = hc
		candTree = opts.Probe.H
		candScope = proj.Head.Verify
	} else {
		candCfg = opts.EffectiveConfig.Repo
		candTree = opts.Probe.W
		candScope = proj.Worktree.Verify
	}
	baseCfg, baseValid := resolveBaseConfigForDigest(opts.Probe, opts.EffectiveConfig.Repo, headCfg)

	var warnings []string
	if proj.BaseConfigCorrupted {
		warnings = append(warnings, "historical .mdf/config.yaml at base commit is invalid; falling back to conservative scope")
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	runner := opts.Runner
	if runner == nil {
		runner = ExecCommandRunner{}
	}

	return resolvedContext{
		candidate: cand,
		candCfg:   candCfg,
		candTree:  candTree,
		candScope: candScope,
		baseCfg:   baseCfg,
		baseValid: baseValid,
		proj:      proj,
		slug:      deriveVerifySlug(opts.Probe),
		warnings:  warnings,
		now:       nowFn,
		runner:    runner,
	}, nil
}

func validateExplicitModules(req []string, mods map[string]config.ModuleConfig) error {
	for _, m := range req {
		if m == "" {
			return errcode.New(errcode.ErrInvalidUsage, "--module name must not be empty")
		}
		if _, ok := mods[m]; !ok {
			return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown module %q", m))
		}
	}
	return nil
}

func selectTargetModules(opts Options, rc resolvedContext) []string {
	var raw []string
	switch {
	case len(opts.Modules) > 0:
		raw = opts.Modules
	case opts.Full:
		for name := range rc.candCfg.Modules {
			raw = append(raw, name)
		}
	default:
		raw = append(raw, rc.candScope.RequiredModules...)
		for modName, tests := range opts.RequiredTests {
			if len(tests) > 0 {
				raw = append(raw, modName)
			}
		}
	}
	// Guard against stale deleted module names from baseCfg when all modules were removed (H10).
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, m := range raw {
		if _, exists := rc.candCfg.Modules[m]; !exists {
			continue
		}
		if _, dup := seen[m]; !dup {
			seen[m] = struct{}{}
			out = append(out, m)
		}
	}
	sort.Strings(out)
	return out
}

func moduleEffectiveCommands(m config.ModuleConfig, rv config.RepoVerification) (lint, build, test, cov string) {
	if strings.TrimSpace(rv.LintCmd) == "" {
		lint = m.LintCmd
	}
	if strings.TrimSpace(rv.BuildCmd) == "" {
		build = m.BuildCmd
	}
	if strings.TrimSpace(rv.TestCmd) == "" {
		test = m.TestCmd
	}
	if strings.TrimSpace(rv.CoverageCmd) == "" {
		cov = m.CoverageCmd
	}
	return lint, build, test, cov
}

func moduleHasRunnableCommands(m config.ModuleConfig) bool {
	return strings.TrimSpace(m.LintCmd) != "" ||
		strings.TrimSpace(m.BuildCmd) != "" ||
		strings.TrimSpace(m.TestCmd) != "" ||
		strings.TrimSpace(m.CoverageCmd) != ""
}

func moduleHasRunnableCommandsWithRepo(m config.ModuleConfig, rv config.RepoVerification) bool {
	lint, build, test, cov := moduleEffectiveCommands(m, rv)
	return strings.TrimSpace(lint) != "" ||
		strings.TrimSpace(build) != "" ||
		strings.TrimSpace(test) != "" ||
		strings.TrimSpace(cov) != ""
}

func countRunnableCommandsWithRepo(targets []string, mods map[string]config.ModuleConfig, rv config.RepoVerification) int {
	if rv.HasCommands() {
		return 1
	}
	n := 0
	for _, name := range targets {
		if moduleHasRunnableCommands(mods[name]) {
			n++
		}
	}
	return n
}

func repoExternalState(rv config.RepoVerification, targets []string, mods map[string]config.ModuleConfig) bool {
	if rv.ExternalState {
		return true
	}
	for _, name := range targets {
		if mods[name].ExternalState {
			return true
		}
	}
	return false
}

func collectCombinedRequiredTests(req map[string][]string, targets []string) []string {
	if len(req) == 0 {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	add := func(list []string) {
		for _, t := range list {
			if t == "" {
				continue
			}
			if _, ok := seen[t]; !ok {
				seen[t] = struct{}{}
				out = append(out, t)
			}
		}
	}
	if len(targets) > 0 {
		for _, m := range targets {
			add(req[m])
		}
	} else {
		for _, list := range req {
			add(list)
		}
	}
	sort.Strings(out)
	return out
}

func extraInputsCoveredBy(m, coverer config.ModuleConfig) bool {
	for _, extra := range m.ExtraInputs {
		covered := !scope.IsHardIsolated(extra, false) && extra != ".mdf/config.yaml" && scope.MatchesAnyPrefix(extra, coverer.EffectivePaths())
		if !covered {
			for _, ce := range coverer.ExtraInputs {
				if scope.ExtraInputMatches(extra, ce) {
					covered = true
					break
				}
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

func allPathsCoveredBy(paths, covererPaths []string) bool {
	if len(paths) == 0 {
		return false
	}
	for _, p := range paths {
		if !scope.MatchesAnyPrefix(p, covererPaths) {
			return false
		}
	}
	return true
}

func classifyTargetCoverage(
	opts Options,
	rc resolvedContext,
	targets []string,
) (coveredBy map[string][]string, uncovered []string) {
	mods := rc.candCfg.Modules
	rv := rc.candCfg.Verification
	repoActive := rv.HasCommands()
	hasRepoTest := strings.TrimSpace(rv.TestCmd) != ""
	hasRepoCov := strings.TrimSpace(rv.CoverageCmd) != ""
	targetSet := make(map[string]struct{}, len(targets))
	var runnable []string
	for _, name := range targets {
		targetSet[name] = struct{}{}
		if moduleHasRunnableCommandsWithRepo(mods[name], rv) {
			runnable = append(runnable, name)
		}
	}
	fwd := make(map[string]map[string]struct{}, len(runnable))
	for _, r := range runnable {
		deps := forwardClosureNames(r, mods)
		set := make(map[string]struct{}, len(deps))
		for _, d := range deps {
			set[d] = struct{}{}
		}
		fwd[r] = set
	}
	var (
		diffsLoaded bool
		diffs       []gitprobe.TreeDiff
	)
	loadDiffs := func() []gitprobe.TreeDiff {
		if !diffsLoaded {
			diffs = gitprobe.DiffTree(opts.Probe.B, rc.candTree)
			diffsLoaded = true
		}
		return diffs
	}
	coveredBy = make(map[string][]string)
	for _, name := range targets {
		mod := mods[name]
		if moduleHasRunnableCommandsWithRepo(mod, rv) {
			continue
		}
		if !hasRepoCov && effectiveCoverageMin(mod.CoverageMin, opts.CoverageMin, opts.HasCoverageMin) > 0 {
			uncovered = append(uncovered, name)
			continue
		}
		if !hasRepoTest && len(opts.RequiredTests[name]) > 0 {
			uncovered = append(uncovered, name)
			continue
		}
		if repoActive {
			coveredBy[name] = []string{"repo_verification"}
			continue
		}
		var coverers []string
		for _, r := range runnable {
			cMod := mods[r]
			if !extraInputsCoveredBy(mod, cMod) {
				continue
			}
			_, inFwd := fwd[r][name]
			if inFwd || allPathsCoveredBy(mod.EffectivePaths(), cMod.EffectivePaths()) {
				coverers = append(coverers, r)
			}
		}
		if len(coverers) == 0 && !opts.Full && len(opts.Modules) == 0 && !rc.candScope.ConservativeAll {
			coverers = passiveContainerCoverers(name, mod, rc, runnable, fwd, targetSet, loadDiffs())
		}
		if len(coverers) > 0 {
			coveredBy[name] = coverers
		} else {
			uncovered = append(uncovered, name)
		}
	}
	return coveredBy, uncovered
}

// passiveContainerCoverers returns sorted runnable coverers when a command-less parent module
// (e.g. catch-all root path ".") was triggered exclusively by changed files already covered by
// the input closure of runnable modules in targets, with no own config change or depends_on trigger.
func passiveContainerCoverers(
	name string,
	mod config.ModuleConfig,
	rc resolvedContext,
	runnable []string,
	fwd map[string]map[string]struct{},
	targetSet map[string]struct{},
	diffs []gitprobe.TreeDiff,
) []string {
	if !rc.baseValid {
		return nil
	}
	baseMod, existed := rc.baseCfg.Modules[name]
	if !existed || !reflect.DeepEqual(baseMod, mod) {
		return nil
	}
	for _, dep := range mod.DependsOn {
		if _, inT := targetSet[dep]; inT {
			return nil
		}
	}
	mods := rc.candCfg.Modules
	coverSet := make(map[string]struct{})
	matchedAny := false
	for _, d := range diffs {
		if d.Path == ".mdf/config.yaml" {
			continue
		}
		isExtra := scope.MatchesAnyExtraInput(d.Path, mod.ExtraInputs)
		isContract := scope.MatchesAnyPrefix(d.Path, rc.candCfg.Contracts) ||
			(rc.baseValid && scope.MatchesAnyPrefix(d.Path, rc.baseCfg.Contracts))
		triggersMod := isExtra || (scope.MatchesAnyPrefix(d.Path, mod.EffectivePaths()) && (isContract || !scope.IsHardIsolated(d.Path, false)))
		if !triggersMod {
			continue
		}
		matchedAny = true
		pathCovered := false
		for _, r := range runnable {
			if !extraInputsCoveredBy(mod, mods[r]) {
				continue
			}
			if runnableCoversPath(d.Path, r, mods, fwd, name) {
				coverSet[r] = struct{}{}
				pathCovered = true
			}
		}
		if !pathCovered {
			return nil
		}
	}
	if !matchedAny || len(coverSet) == 0 {
		return nil
	}
	out := make([]string, 0, len(coverSet))
	for r := range coverSet {
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

func runnableCoversPath(
	dPath, r string,
	mods map[string]config.ModuleConfig,
	fwd map[string]map[string]struct{},
	exclude string,
) bool {
	rm := mods[r]
	if scope.MatchesAnyPrefix(dPath, rm.EffectivePaths()) || scope.MatchesAnyExtraInput(dPath, rm.ExtraInputs) {
		return true
	}
	for dep := range fwd[r] {
		if dep == exclude {
			continue
		}
		if scope.MatchesAnyPrefix(dPath, mods[dep].EffectivePaths()) {
			return true
		}
	}
	return false
}

func noRunnableVerifyMessage(targets []string) string {
	if len(targets) == 0 {
		return "no runnable verify commands for non-empty scope: configure real verification commands under 'modules.<name>' in .mdf/config.yaml (set 'path' and 'test_cmd', 'lint_cmd', or 'coverage_cmd')"
	}
	return fmt.Sprintf("no runnable verify commands for non-empty scope (modules: %s): configure real 'test_cmd', 'lint_cmd', or 'coverage_cmd' under 'modules' in .mdf/config.yaml", strings.Join(targets, ", "))
}

func runStandardVerify(ctx context.Context, opts Options, rc resolvedContext) (Report, error) {
	if len(opts.Modules) > 0 {
		if err := validateExplicitModules(opts.Modules, rc.candCfg.Modules); err != nil {
			return Report{}, err
		}
	}
	for modName, tests := range opts.RequiredTests {
		if len(tests) == 0 {
			continue
		}
		if _, ok := rc.candCfg.Modules[modName]; !ok {
			return Report{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown module %q in --require-test", modName))
		}
	}

	mode := "verify"
	if opts.PlanOnly {
		mode = "plan"
	}
	narrow := len(opts.Modules) > 0

	rep := Report{
		Mode:               mode,
		Candidate:          rc.candidate,
		TargetRef:          opts.EffectiveConfig.TargetRef,
		Branch:             opts.Probe.Branch,
		DeliverySlug:       rc.slug,
		NarrowDiagnostic:   narrow,
		SuiteComplete:      !narrow,
		FullVerifyRequired: narrow,
		ConservativeAll:    !opts.Full && !narrow && rc.candScope.ConservativeAll,
		UnownedPaths:       rc.candScope.UnownedPaths,
		DirectModules:      rc.candScope.DirectModules,
		Warnings:           append([]string(nil), rc.warnings...),
	}
	switch {
	case narrow:
		rep.ExpansionReason = "explicit_modules"
	case opts.Full:
		rep.ExpansionReason = "full"
	case rc.candScope.ConservativeAll:
		rep.ExpansionReason = "conservative_unowned_or_config"
	default:
		rep.ExpansionReason = "scoped"
	}

	// Iron Rule 1 & 3: Empty scope -> 0ms silent pass, zero subprocesses, zero store touch.
	if !narrow && !hasRequiredTests(opts.RequiredTests) && ((!opts.Full && rc.candScope.EmptyScope) || (opts.Full && isFullTreeEmpty(rc.candTree, rc.candCfg))) {
		rep.OK = true
		rep.EmptyScope = true
		return rep, nil
	}

	targets := selectTargetModules(opts, rc)
	rep.RequiredModules = targets
	rv := rc.candCfg.Verification
	repoActive := rv.HasCommands()
	hasRepoTest := strings.TrimSpace(rv.TestCmd) != ""
	hasRepoCov := strings.TrimSpace(rv.CoverageCmd) != ""

	if countRunnableCommandsWithRepo(targets, rc.candCfg.Modules, rv) == 0 {
		msg := noRunnableVerifyMessage(targets)
		rep.OK = false
		rep.Reason = "no_runnable_verify_commands"
		rep.Warnings = append(rep.Warnings, msg)
		if opts.PlanOnly {
			rep.OK = true
			return rep, nil
		}
		return rep, errcode.New(ErrVerifyFailed, msg)
	}

	coveredBy, uncovered := classifyTargetCoverage(opts, rc, targets)
	uncoveredSet := make(map[string]struct{}, len(uncovered))
	for _, name := range uncovered {
		uncoveredSet[name] = struct{}{}
	}

	cache, _, _, err := readVerifyCache(opts.Repo.CommonDir, rc.slug)
	if err != nil {
		return Report{}, err
	}

	part := partitionTree(rc.candTree, rc.candCfg, rc.baseCfg, rc.baseValid)
	levels := computeTopoLevels(rc.candCfg.Modules)

	var (
		repoDig     moduleDigest
		repoRep     *ModuleReport
		repoPending bool
		effRepoMin  float64
		repoReq     []string
	)
	if repoActive {
		repoDig = computeRepoVerifyDigest(rc.candCfg, opts.Probe.B, part, rc.candScope.UnownedPaths)
		effRepoMin = effectiveCoverageMin(rv.CoverageMin, opts.CoverageMin, opts.HasCoverageMin)
		var repoEntry ModuleCacheEntry
		repoExists := false
		if cache.Repo != nil {
			repoEntry = *cache.Repo
			repoExists = true
		}
		repoExt := repoExternalState(rv, targets, rc.candCfg.Modules)
		forceRepoExt := repoExt && opts.FreshExternalDigests[repoCacheKey] != repoDig.Digest
		if hasRepoTest {
			repoReq = collectCombinedRequiredTests(opts.RequiredTests, targets)
		}
		hit, missReason := isCacheHit(repoEntry, repoExists, repoDig, effRepoMin, opts.NoCache, forceRepoExt, repoReq...)
		rr := ModuleReport{
			Name:                 "repo_verification",
			Path:                 ".",
			InputDigest:          repoDig.Digest,
			EffectiveCoverageMin: effRepoMin,
			CacheHit:             hit,
			CacheMissReason:      missReason,
		}
		if hit {
			rr.Status = "cached"
			rr.HasCoverage = repoEntry.HasCoverage
			rr.CoveragePct = repoEntry.CoveragePct
			rr.CoverageFormat = repoEntry.CoverageFormat
		} else {
			rr.Status = "planned"
			repoPending = true
		}
		repoRep = &rr
		rep.RepoVerification = repoRep
	}

	digests := make(map[string]moduleDigest, len(targets))
	effMins := make(map[string]float64, len(targets))
	modReports := make(map[string]*ModuleReport, len(targets))
	var pending []string

	for _, name := range targets {
		mod := rc.candCfg.Modules[name]
		dig := computeModuleDigest(name, rc.candCfg, rc.baseCfg, rc.baseValid, opts.Probe.B, part, rc.candScope.UnownedPaths)
		digests[name] = dig
		effMin := effectiveCoverageMin(mod.CoverageMin, opts.CoverageMin, opts.HasCoverageMin)
		if hasRepoCov {
			effMin = 0
		}
		effMins[name] = effMin

		if _, isUncov := uncoveredSet[name]; isUncov {
			modReports[name] = &ModuleReport{
				Name:                 name,
				Path:                 mod.Path,
				Status:               "failed",
				Level:                levels[name],
				Parallel:             mod.Parallel,
				InputDigest:          dig.Digest,
				EffectiveCoverageMin: effMin,
				CacheHit:             false,
				CacheMissReason:      "no_runnable_verify_commands",
				Reason:               "no_runnable_verify_commands",
			}
			continue
		}
		if coverers, isCovered := coveredBy[name]; isCovered {
			modReports[name] = &ModuleReport{
				Name:                 name,
				Path:                 mod.Path,
				Status:               "covered",
				Level:                levels[name],
				Parallel:             mod.Parallel,
				InputDigest:          dig.Digest,
				EffectiveCoverageMin: effMin,
				Reason:               "covered_by:" + strings.Join(coverers, ","),
			}
			continue
		}

		entry, exists := cache.Modules[name]
		modReq := opts.RequiredTests[name]
		if hasRepoTest {
			modReq = nil
		}
		forceModExt := mod.ExternalState && opts.FreshExternalDigests[name] != dig.Digest
		hit, missReason := isCacheHit(entry, exists, dig, effMin, opts.NoCache, forceModExt, modReq...)
		mr := &ModuleReport{
			Name:                 name,
			Path:                 mod.Path,
			Level:                levels[name],
			Parallel:             mod.Parallel,
			InputDigest:          dig.Digest,
			EffectiveCoverageMin: effMin,
			CacheHit:             hit,
			CacheMissReason:      missReason,
		}
		if hit {
			mr.Status = "cached"
			mr.HasCoverage = entry.HasCoverage
			mr.CoveragePct = entry.CoveragePct
			mr.CoverageFormat = entry.CoverageFormat
		} else {
			mr.Status = "planned"
			pending = append(pending, name)
		}
		modReports[name] = mr
	}

	waves := buildWaves(pending, levels)
	rep.Waves = waves

	// CandidateHead: check W vs H divergence for all uncached pending modules (and repo verification) before dispatching.
	if rc.candidate == CandidateHead && (len(pending) > 0 || repoPending) {
		wPart := partitionTree(opts.Probe.W, opts.EffectiveConfig.Repo, rc.baseCfg, rc.baseValid)
		var divergedMods []string
		if repoPending {
			wRepoDig := computeRepoVerifyDigest(opts.EffectiveConfig.Repo, opts.Probe.B, wPart, rc.proj.Worktree.Verify.UnownedPaths)
			if wRepoDig.Digest != repoDig.Digest || wRepoDig.SubmoduleDirty != repoDig.SubmoduleDirty {
				divergedMods = append(divergedMods, "repo_verification")
				repoRep.Status = "failed"
				repoRep.Reason = "worktree_diverged_from_head"
			}
		}
		for _, name := range pending {
			_, inW := opts.EffectiveConfig.Repo.Modules[name]
			diverged := !inW
			if inW {
				wDig := computeModuleDigest(name, opts.EffectiveConfig.Repo, rc.baseCfg, rc.baseValid, opts.Probe.B, wPart, rc.proj.Worktree.Verify.UnownedPaths)
				if wDig.Digest != digests[name].Digest || wDig.SubmoduleDirty != digests[name].SubmoduleDirty {
					diverged = true
				}
			}
			if diverged {
				divergedMods = append(divergedMods, name)
				modReports[name].Status = "failed"
				modReports[name].Reason = "worktree_diverged_from_head"
			}
		}
		if len(divergedMods) > 0 {
			rep.DivergedPaths = rc.proj.WorktreeDivergedPath
			rep.Reason = "worktree_diverged_from_head"
			rep.Modules = collectModuleReports(targets, modReports)
			if opts.PlanOnly {
				rep.OK = true
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("worktree diverged from HEAD for uncached modules: %s", strings.Join(divergedMods, ", ")))
				return rep, nil
			}
			rep.OK = false
			return rep, errcode.New(ErrVerifyFailed, fmt.Sprintf("worktree diverged from HEAD for uncached modules: %s", strings.Join(divergedMods, ", ")))
		}
	}

	if opts.PlanOnly {
		if len(uncovered) > 0 {
			rep.Reason = "no_runnable_verify_commands"
			rep.Warnings = append(rep.Warnings, noRunnableVerifyMessage(uncovered))
		}
		rep.OK = true
		rep.Modules = collectModuleReports(targets, modReports)
		return rep, nil
	}

	if len(pending) == 0 && !repoPending && len(uncovered) == 0 {
		rep.OK = true
		rep.Modules = collectModuleReports(targets, modReports)
		return rep, nil
	}

	// Execute waves with bounded concurrency and fail-fast.
	failFast := !opts.NoFailFast
	jobs := defaultJobs(opts.Jobs)

	type stepDef struct {
		name string
		cmd  string
		env  []string
	}
	type stepExecResult struct {
		sr            StepResult
		failed        bool
		cancelled     bool
		reason        string
		recordedTests map[string]string
		failedTests   []FailedTest
		suiteErr      bool
		covRes        coverageResult
	}
	runSingleStep := func(sCtx context.Context, st stepDef, junitOutPath, covOutPath string, reqTests []string) stepExecResult {
		spec := CommandSpec{
			Dir:      opts.Repo.Root,
			ShellCmd: st.cmd,
			Env:      st.env,
		}
		collectGoJSON := false
		if st.name == "test" && len(reqTests) > 0 {
			if envPrefix, restArgs, hasJSON, canGoJSON := parseGoTestForJSON(st.cmd); canGoJSON {
				if !hasJSON {
					argv := make([]string, 0, 3+len(restArgs))
					argv = append(argv, "go", "test", "-json")
					argv = append(argv, restArgs...)
					spec = CommandSpec{
						Dir:  opts.Repo.Root,
						Argv: argv,
						Env:  append(append([]string(nil), envPrefix...), st.env...),
					}
				}
				collectGoJSON = true
			}
		}
		res, runErr := rc.runner.Run(sCtx, spec)
		if runErr != nil && sCtx.Err() != nil {
			return stepExecResult{cancelled: true}
		}
		var summary goTestJSONSummary
		var jErr error
		if st.name == "test" && collectGoJSON {
			summary = newGoTestJSONSummary()
			jErr = mergeGoTestJSONEvents(&summary, res.Stdout)
		}
		var insp junitInspection
		if st.name == "test" {
			insp = inspectJUnitReport(opts.Repo.Root, junitOutPath)
		}
		var recordedTests map[string]string
		if st.name == "test" && len(reqTests) > 0 {
			goModPath := readGoModulePath(opts.Repo.Root)
			if collectGoJSON {
				recordedTests = extractRecordedTestsFromGoJSON(reqTests, summary, jErr, goModPath)
			} else if insp.Valid {
				recordedTests = extractRecordedTestsFromParsedJUnit(reqTests, insp.Parsed, goModPath)
			} else {
				recordedTests = make(map[string]string, len(reqTests))
				for _, t := range reqTests {
					recordedTests[t] = "missing"
				}
			}
		}
		sr := StepResult{
			Name:       st.name,
			Command:    st.cmd,
			ExitCode:   res.ExitCode,
			DurationMs: res.DurationMs,
		}
		if runErr != nil || res.ExitCode != 0 {
			sr.Status = "failed"
			sr.OutputTail = tailOutput(res.Stdout, res.Stderr, 2048)
			out := stepExecResult{
				sr:            sr,
				failed:        true,
				reason:        st.name + "_failed",
				recordedTests: recordedTests,
			}
			if st.name == "test" {
				if insp.Valid && insp.HasExplicitFailure {
					out.failedTests, out.suiteErr = insp.FailedTests, insp.SuiteError
				} else {
					out.suiteErr = true
				}
			}
			return out
		}
		if st.name == "test" && insp.HasExplicitFailure {
			sr.Status = "failed"
			sr.OutputTail = tailOutput(res.Stdout, res.Stderr, 2048)
			return stepExecResult{
				sr:            sr,
				failed:        true,
				reason:        "junit_report_failed",
				recordedTests: recordedTests,
				failedTests:   insp.FailedTests,
				suiteErr:      insp.SuiteError,
			}
		}
		if st.name == "test" && collectGoJSON && summary.SawAnyFail {
			sr.Status = "failed"
			sr.OutputTail = tailOutput(res.Stdout, res.Stderr, 2048)
			return stepExecResult{
				sr:            sr,
				failed:        true,
				reason:        "test_failed",
				recordedTests: recordedTests,
				suiteErr:      true,
			}
		}
		sr.Status = "passed"
		out := stepExecResult{sr: sr, recordedTests: recordedTests}
		if st.name == "coverage" {
			out.covRes = extractModuleCoverage(covOutPath, res.Stdout)
		}
		return out
	}

	buildStepDefs := func(lintCmd, buildCmd, testCmd, covCmd, junitOutPath, covOutPath string) []stepDef {
		var steps []stepDef
		if strings.TrimSpace(lintCmd) != "" {
			steps = append(steps, stepDef{name: "lint", cmd: lintCmd, env: []string{"MDF_COVERAGE_OUT", "MDF_JUNIT_XML", "MDF_RERUN_TESTS", "MDF_REPORT_DIR"}})
		}
		if strings.TrimSpace(buildCmd) != "" {
			steps = append(steps, stepDef{name: "build", cmd: buildCmd, env: []string{"MDF_COVERAGE_OUT", "MDF_JUNIT_XML", "MDF_RERUN_TESTS", "MDF_REPORT_DIR"}})
		}
		if strings.TrimSpace(testCmd) != "" {
			steps = append(steps, stepDef{name: "test", cmd: testCmd, env: []string{"MDF_JUNIT_XML=" + junitOutPath, "MDF_COVERAGE_OUT", "MDF_RERUN_TESTS", "MDF_REPORT_DIR"}})
		}
		if strings.TrimSpace(covCmd) != "" {
			steps = append(steps, stepDef{name: "coverage", cmd: covCmd, env: []string{"MDF_COVERAGE_OUT=" + covOutPath, "MDF_JUNIT_XML", "MDF_RERUN_TESTS", "MDF_REPORT_DIR"}})
		}
		return steps
	}

	type execOutcome struct {
		report        ModuleReport
		preSnap       map[string]diskStat
		postSnap      map[string]diskStat
		snapErr       error
		failedTests   []FailedTest
		recordedTests map[string]string
		suiteError    bool
		dispatched    int
	}

	runOneModule := func(mCtx context.Context, name string) execOutcome {
		mr := *modReports[name]
		mod := rc.candCfg.Modules[name]
		dig := digests[name]
		effMin := effMins[name]

		if mCtx.Err() != nil {
			mr.Status = "not_run"
			mr.Reason = "fail_fast_aborted"
			return execOutcome{report: mr}
		}

		preSnap, preErr := captureDiskSnap(opts.Repo.Root, dig.WatchedPaths)

		modTmp, tmpErr := os.MkdirTemp("", "mdf-verify-"+sanitizeSlug(name)+"-*")
		if tmpErr != nil {
			mr.Status = "failed"
			mr.Reason = "temp_dir_error"
			return execOutcome{report: mr}
		}
		defer func() { _ = os.RemoveAll(modTmp) }()

		covOutPath := filepath.Join(modTmp, "coverage.out")
		junitOutPath := filepath.Join(modTmp, "junit.xml")

		dispatched := 0
		var failedTests []FailedTest
		var recordedTests map[string]string
		suiteErr := false
		reqTests := opts.RequiredTests[name]

		steps := buildStepDefs(mod.LintCmd, mod.BuildCmd, mod.TestCmd, mod.CoverageCmd, junitOutPath, covOutPath)

		failed := false
		cancelled := false

		for _, st := range steps {
			if failed {
				mr.Steps = append(mr.Steps, StepResult{Name: st.name, Command: st.cmd, Status: "not_run"})
				continue
			}
			if mCtx.Err() != nil {
				cancelled = true
				break
			}
			dispatched++
			mr.Dispatched = true
			srOut := runSingleStep(mCtx, st, junitOutPath, covOutPath, reqTests)
			if srOut.cancelled {
				cancelled = true
				break
			}
			if len(srOut.recordedTests) > 0 {
				recordedTests = srOut.recordedTests
			}
			mr.Steps = append(mr.Steps, srOut.sr)
			if srOut.failed {
				mr.Status = "failed"
				mr.FailedStep = st.name
				mr.Reason = srOut.reason
				failed = true
				if st.name == "test" {
					failedTests = srOut.failedTests
					suiteErr = srOut.suiteErr
					mr.FailedTestCount = len(failedTests)
				}
				continue
			}
			if st.name == "coverage" {
				mr.HasCoverage = srOut.covRes.HasCoverage
				mr.CoveragePct = srOut.covRes.Pct
				mr.CoverageFormat = srOut.covRes.Format
			}
		}

		if cancelled {
			mr.Status = "not_run"
			mr.Reason = "fail_fast_aborted"
			return execOutcome{report: mr, dispatched: dispatched}
		}

		// Evaluate coverage threshold gate strictly bound to coverage_cmd (D1, D3).
		if !failed && effMin > 0 {
			switch {
			case strings.TrimSpace(mod.CoverageCmd) == "":
				mr.Status = "failed"
				mr.FailedStep = "coverage"
				mr.Reason = "coverage_cmd_missing"
				failed = true
			case !mr.HasCoverage:
				mr.Status = "failed"
				mr.FailedStep = "coverage"
				mr.Reason = "coverage_missing"
				failed = true
			case mr.CoveragePct < effMin:
				mr.Status = "failed"
				mr.FailedStep = "coverage"
				mr.Reason = "coverage_below_threshold"
				failed = true
			}
		}

		if !failed {
			mr.Status = "passed"
		}

		postSnap, postErr := captureDiskSnap(opts.Repo.Root, dig.WatchedPaths)
		snapErr := preErr
		if snapErr == nil {
			snapErr = postErr
		}
		return execOutcome{
			report:        mr,
			preSnap:       preSnap,
			postSnap:      postSnap,
			snapErr:       snapErr,
			failedTests:   failedTests,
			recordedTests: recordedTests,
			suiteError:    suiteErr,
			dispatched:    dispatched,
		}
	}

	var outcomes map[string]execOutcome
	var repoOutcome *execOutcome
	var (
		postPart     *treePartition
		postProbeErr error
	)
	if repoActive {
		// Phased execution (lint -> build -> test -> coverage): repo-overridden steps execute
		// once globally while non-overridden module steps execute in topological waves.
		outcomes = make(map[string]execOutcome, len(pending))
		modTmps := make(map[string]string, len(pending))
		modFailed := make(map[string]bool, len(pending))
		modCancelled := make(map[string]bool, len(pending))
		modPreSnap := make(map[string]map[string]diskStat, len(pending))
		modPreErr := make(map[string]error, len(pending))
		for _, name := range pending {
			outcomes[name] = execOutcome{report: *modReports[name]}
			modPreSnap[name], modPreErr[name] = captureDiskSnap(opts.Repo.Root, digests[name].WatchedPaths)
			if td, tErr := os.MkdirTemp("", "mdf-verify-"+sanitizeSlug(name)+"-*"); tErr == nil {
				modTmps[name] = td
				defer func(dir string) { _ = os.RemoveAll(dir) }(td)
			}
		}

		var (
			repoTmp    string
			repoPre    map[string]diskStat
			repoPreErr error
			repoFailed bool
			repoCancel bool
		)
		if repoPending {
			ro := execOutcome{report: *repoRep}
			repoOutcome = &ro
			repoPre, repoPreErr = captureDiskSnap(opts.Repo.Root, repoDig.WatchedPaths)
			if td, tErr := os.MkdirTemp("", "mdf-verify-repo-*"); tErr == nil {
				repoTmp = td
				defer func() { _ = os.RemoveAll(repoTmp) }()
			}
		}

		phaseFailed := false
		phases := []struct {
			name    string
			repoCmd string
			modCmd  func(config.ModuleConfig) string
		}{
			{"lint", rv.LintCmd, func(m config.ModuleConfig) string { return m.LintCmd }},
			{"build", rv.BuildCmd, func(m config.ModuleConfig) string { return m.BuildCmd }},
			{"test", rv.TestCmd, func(m config.ModuleConfig) string { return m.TestCmd }},
			{"coverage", rv.CoverageCmd, func(m config.ModuleConfig) string { return m.CoverageCmd }},
		}

		makeEnv := func(phase, junitOut, covOut string) []string {
			switch phase {
			case "test":
				return []string{"MDF_JUNIT_XML=" + junitOut, "MDF_COVERAGE_OUT", "MDF_RERUN_TESTS", "MDF_REPORT_DIR"}
			case "coverage":
				return []string{"MDF_COVERAGE_OUT=" + covOut, "MDF_JUNIT_XML", "MDF_RERUN_TESTS", "MDF_REPORT_DIR"}
			default:
				return []string{"MDF_COVERAGE_OUT", "MDF_JUNIT_XML", "MDF_RERUN_TESTS", "MDF_REPORT_DIR"}
			}
		}

		for _, ph := range phases {
			if strings.TrimSpace(ph.repoCmd) != "" {
				if !repoPending {
					continue
				}
				if repoFailed {
					repoOutcome.report.Steps = append(repoOutcome.report.Steps, StepResult{Name: ph.name, Command: ph.repoCmd, Status: "not_run"})
					continue
				}
				if (failFast && phaseFailed) || ctx.Err() != nil {
					repoCancel = true
					continue
				}
				junitOut := filepath.Join(repoTmp, "junit.xml")
				covOut := filepath.Join(repoTmp, "coverage.out")
				st := stepDef{name: ph.name, cmd: ph.repoCmd, env: makeEnv(ph.name, junitOut, covOut)}
				var reqTests []string
				if ph.name == "test" {
					reqTests = repoReq
				}
				repoOutcome.dispatched++
				repoOutcome.report.Dispatched = true
				srOut := runSingleStep(ctx, st, junitOut, covOut, reqTests)
				if srOut.cancelled {
					repoCancel = true
					continue
				}
				if len(srOut.recordedTests) > 0 {
					repoOutcome.recordedTests = srOut.recordedTests
				}
				repoOutcome.report.Steps = append(repoOutcome.report.Steps, srOut.sr)
				if srOut.failed {
					repoOutcome.report.Status = "failed"
					repoOutcome.report.FailedStep = ph.name
					repoOutcome.report.Reason = srOut.reason
					repoFailed = true
					phaseFailed = true
					if ph.name == "test" {
						repoOutcome.failedTests = srOut.failedTests
						repoOutcome.suiteError = srOut.suiteErr
						repoOutcome.report.FailedTestCount = len(srOut.failedTests)
					}
					continue
				}
				if ph.name == "coverage" {
					repoOutcome.report.HasCoverage = srOut.covRes.HasCoverage
					repoOutcome.report.CoveragePct = srOut.covRes.Pct
					repoOutcome.report.CoverageFormat = srOut.covRes.Format
				}
				continue
			}

			// Non-overridden module step for this phase.
			var phaseMods []string
			for _, name := range pending {
				cmd := ph.modCmd(rc.candCfg.Modules[name])
				if strings.TrimSpace(cmd) == "" {
					continue
				}
				if modFailed[name] {
					oc := outcomes[name]
					oc.report.Steps = append(oc.report.Steps, StepResult{Name: ph.name, Command: cmd, Status: "not_run"})
					outcomes[name] = oc
					continue
				}
				if failFast && phaseFailed {
					modCancelled[name] = true
					continue
				}
				phaseMods = append(phaseMods, name)
			}
			if len(phaseMods) == 0 {
				continue
			}
			phaseWaves := buildWaves(phaseMods, levels)
			type phaseRes struct {
				srOut      stepExecResult
				dispatched int
			}
			resMap := executeWaves(ctx, phaseWaves, rc.candCfg.Modules, jobs, failFast,
				func(mCtx context.Context, name string) (phaseRes, bool) {
					cmd := ph.modCmd(rc.candCfg.Modules[name])
					if mCtx.Err() != nil {
						return phaseRes{srOut: stepExecResult{cancelled: true}}, false
					}
					junitOut := filepath.Join(modTmps[name], "junit.xml")
					covOut := filepath.Join(modTmps[name], "coverage.out")
					st := stepDef{name: ph.name, cmd: cmd, env: makeEnv(ph.name, junitOut, covOut)}
					var reqTests []string
					if ph.name == "test" && !hasRepoTest {
						reqTests = opts.RequiredTests[name]
					}
					srOut := runSingleStep(mCtx, st, junitOut, covOut, reqTests)
					if srOut.cancelled {
						return phaseRes{srOut: srOut, dispatched: 1}, false
					}
					return phaseRes{srOut: srOut, dispatched: 1}, srOut.failed
				},
				func(name string) phaseRes {
					return phaseRes{srOut: stepExecResult{cancelled: true}}
				},
			)
			for _, name := range phaseMods {
				pr := resMap[name]
				oc := outcomes[name]
				oc.dispatched += pr.dispatched
				if pr.dispatched > 0 {
					oc.report.Dispatched = true
				}
				if pr.srOut.cancelled {
					modCancelled[name] = true
					outcomes[name] = oc
					continue
				}
				if len(pr.srOut.recordedTests) > 0 {
					oc.recordedTests = pr.srOut.recordedTests
				}
				oc.report.Steps = append(oc.report.Steps, pr.srOut.sr)
				if pr.srOut.failed {
					oc.report.Status = "failed"
					oc.report.FailedStep = ph.name
					oc.report.Reason = pr.srOut.reason
					modFailed[name] = true
					phaseFailed = true
					if ph.name == "test" {
						oc.failedTests = pr.srOut.failedTests
						oc.suiteError = pr.srOut.suiteErr
						oc.report.FailedTestCount = len(pr.srOut.failedTests)
					}
				} else if ph.name == "coverage" {
					oc.report.HasCoverage = pr.srOut.covRes.HasCoverage
					oc.report.CoveragePct = pr.srOut.covRes.Pct
					oc.report.CoverageFormat = pr.srOut.covRes.Format
				}
				outcomes[name] = oc
			}
		}

		// Finalize module statuses and snapshots.
		for _, name := range pending {
			oc := outcomes[name]
			if modCancelled[name] {
				oc.report.Status = "not_run"
				oc.report.Reason = "fail_fast_aborted"
				outcomes[name] = oc
				continue
			}
			if !modFailed[name] && effMins[name] > 0 {
				switch {
				case strings.TrimSpace(rc.candCfg.Modules[name].CoverageCmd) == "":
					oc.report.Status = "failed"
					oc.report.FailedStep = "coverage"
					oc.report.Reason = "coverage_cmd_missing"
				case !oc.report.HasCoverage:
					oc.report.Status = "failed"
					oc.report.FailedStep = "coverage"
					oc.report.Reason = "coverage_missing"
				case oc.report.CoveragePct < effMins[name]:
					oc.report.Status = "failed"
					oc.report.FailedStep = "coverage"
					oc.report.Reason = "coverage_below_threshold"
				}
			}
			if oc.report.Status != "failed" {
				oc.report.Status = "passed"
			}
			oc.preSnap = modPreSnap[name]
			oc.postSnap, oc.snapErr = captureDiskSnap(opts.Repo.Root, digests[name].WatchedPaths)
			if modPreErr[name] != nil {
				oc.snapErr = modPreErr[name]
			}
			outcomes[name] = oc
		}

		// Finalize repo outcome and snapshot.
		if repoPending {
			if repoCancel {
				repoOutcome.report.Status = "not_run"
				repoOutcome.report.Reason = "fail_fast_aborted"
			} else {
				if !repoFailed && effRepoMin > 0 {
					switch {
					case !hasRepoCov:
						repoOutcome.report.Status = "failed"
						repoOutcome.report.FailedStep = "coverage"
						repoOutcome.report.Reason = "coverage_cmd_missing"
					case !repoOutcome.report.HasCoverage:
						repoOutcome.report.Status = "failed"
						repoOutcome.report.FailedStep = "coverage"
						repoOutcome.report.Reason = "coverage_missing"
					case repoOutcome.report.CoveragePct < effRepoMin:
						repoOutcome.report.Status = "failed"
						repoOutcome.report.FailedStep = "coverage"
						repoOutcome.report.Reason = "coverage_below_threshold"
					}
				}
				if repoOutcome.report.Status != "failed" {
					repoOutcome.report.Status = "passed"
				}
				repoOutcome.preSnap = repoPre
				repoOutcome.postSnap, repoOutcome.snapErr = captureDiskSnap(opts.Repo.Root, repoDig.WatchedPaths)
				if repoPreErr != nil {
					repoOutcome.snapErr = repoPreErr
				}
			}
		}

		needPostProbe := repoPending && repoOutcome.report.Status == "passed" && !repoDig.SubmoduleDirty && !narrow
		if !needPostProbe {
			for _, name := range pending {
				out := outcomes[name]
				if out.report.Status == "passed" && !digests[name].SubmoduleDirty {
					needPostProbe = true
					break
				}
			}
		}
		if needPostProbe {
			postProbe, pErr := gitprobe.Probe(opts.Repo, gitprobe.Options{
				TargetRef:       opts.EffectiveConfig.TargetRef,
				ManagedPrefixes: scope.ManagedPrefixes(rc.candCfg),
				HistoryPaths:    []string{".mdf/config.yaml"},
				Runner:          opts.GitRunner,
			})
			if pErr != nil {
				postProbeErr = pErr
			} else {
				postPart = partitionTree(postProbe.W, rc.candCfg, rc.baseCfg, rc.baseValid)
			}
		}
	} else if len(pending) > 0 {
		outcomes = executeWaves(ctx, waves, rc.candCfg.Modules, jobs, failFast,
			func(mCtx context.Context, name string) (execOutcome, bool) {
				out := runOneModule(mCtx, name)
				return out, out.report.Status == "failed"
			},
			func(name string) execOutcome {
				mr := *modReports[name]
				mr.Status = "not_run"
				mr.Reason = "fail_fast_aborted"
				return execOutcome{report: mr}
			},
		)

		// Post-run probe for in-flight mutation check on any passed module that could earn green cache.
		needPostProbe := false
		for _, name := range pending {
			out := outcomes[name]
			if out.report.Status == "passed" && !digests[name].SubmoduleDirty {
				needPostProbe = true
				break
			}
		}

		if needPostProbe {
			postProbe, err := gitprobe.Probe(opts.Repo, gitprobe.Options{
				TargetRef:       opts.EffectiveConfig.TargetRef,
				ManagedPrefixes: scope.ManagedPrefixes(rc.candCfg),
				HistoryPaths:    []string{".mdf/config.yaml"},
				Runner:          opts.GitRunner,
			})
			if err != nil {
				postProbeErr = err
			} else {
				postPart = partitionTree(postProbe.W, rc.candCfg, rc.baseCfg, rc.baseValid)
			}
		}
	}

	// Decide cache updates (failures immediately overwrite old green; in-flight mutations deny green & clear old green).
	nowStr := rc.now().UTC().Format(time.RFC3339)
	anyFailed := false
	needStoreUpdate := false
	type cacheDecision struct {
		write   bool
		clearOk bool
		entry   ModuleCacheEntry
	}
	decisions := make(map[string]cacheDecision, len(pending))
	var repoDecision cacheDecision

	if repoPending && repoOutcome != nil {
		rep.DispatchedCommands += repoOutcome.dispatched
		mr := repoOutcome.report
		switch mr.Status {
		case "failed":
			anyFailed = true
			needStoreUpdate = true
			repoDecision = cacheDecision{
				write: true,
				entry: ModuleCacheEntry{
					Status:         "failed",
					Selection:      "*",
					InputDigest:    repoDig.Digest,
					HasCoverage:    mr.HasCoverage,
					CoveragePct:    mr.CoveragePct,
					CoverageFormat: mr.CoverageFormat,
					UpdatedAt:      nowStr,
					FailedStep:     mr.FailedStep,
					FailedTests:    repoOutcome.failedTests,
					SuiteError:     repoOutcome.suiteError,
					RecordedTests:  repoOutcome.recordedTests,
				},
			}
		case "passed":
			denyReason := ""
			switch {
			case narrow:
				denyReason = "narrow_diagnostic"
			case repoDig.SubmoduleDirty:
				denyReason = "dirty_submodule_input"
			case repoOutcome.snapErr != nil || postProbeErr != nil:
				denyReason = "post_probe_error"
			case !equalDiskSnap(repoOutcome.preSnap, repoOutcome.postSnap):
				denyReason = "input_changed_during_run"
			default:
				postDig := computeRepoVerifyDigest(rc.candCfg, opts.Probe.B, postPart, rc.candScope.UnownedPaths)
				if postDig.Digest != repoDig.Digest || postDig.SubmoduleDirty {
					denyReason = "input_changed_during_run"
				}
			}
			if denyReason != "" {
				mr.CacheGranted = false
				mr.CacheDenyReason = denyReason
				if denyReason != "narrow_diagnostic" && cache.Repo != nil && cache.Repo.Status == "passed" {
					needStoreUpdate = true
					repoDecision = cacheDecision{clearOk: true}
				}
			} else if rc.slug == "" {
				mr.CacheGranted = false
				mr.CacheDenyReason = "no_delivery_slug"
			} else {
				mr.CacheGranted = true
				needStoreUpdate = true
				repoDecision = cacheDecision{
					write: true,
					entry: ModuleCacheEntry{
						Status:         "passed",
						Selection:      "*",
						InputDigest:    repoDig.Digest,
						HasCoverage:    mr.HasCoverage,
						CoveragePct:    mr.CoveragePct,
						CoverageFormat: mr.CoverageFormat,
						UpdatedAt:      nowStr,
						RecordedTests:  repoOutcome.recordedTests,
					},
				}
			}
		}
		repoCopy := mr
		repoRep = &repoCopy
		rep.RepoVerification = repoRep
	}

	for _, name := range pending {
		out := outcomes[name]
		rep.DispatchedCommands += out.dispatched
		mr := out.report
		dig := digests[name]

		switch mr.Status {
		case "failed":
			anyFailed = true
			needStoreUpdate = true
			decisions[name] = cacheDecision{
				write: true,
				entry: ModuleCacheEntry{
					Status:         "failed",
					Selection:      "*",
					InputDigest:    dig.Digest,
					HasCoverage:    mr.HasCoverage,
					CoveragePct:    mr.CoveragePct,
					CoverageFormat: mr.CoverageFormat,
					UpdatedAt:      nowStr,
					FailedStep:     mr.FailedStep,
					FailedTests:    out.failedTests,
					SuiteError:     out.suiteError,
					RecordedTests:  out.recordedTests,
				},
			}
		case "passed":
			denyReason := ""
			switch {
			case dig.SubmoduleDirty:
				denyReason = "dirty_submodule_input"
			case out.snapErr != nil || postProbeErr != nil:
				denyReason = "post_probe_error"
			case !equalDiskSnap(out.preSnap, out.postSnap):
				denyReason = "input_changed_during_run"
			default:
				postDig := computeModuleDigest(name, rc.candCfg, rc.baseCfg, rc.baseValid, opts.Probe.B, postPart, rc.candScope.UnownedPaths)
				if postDig.Digest != dig.Digest || postDig.SubmoduleDirty {
					denyReason = "input_changed_during_run"
				}
			}

			if denyReason != "" {
				mr.CacheGranted = false
				mr.CacheDenyReason = denyReason
				if prev, ok := cache.Modules[name]; ok && prev.Status == "passed" {
					needStoreUpdate = true
					decisions[name] = cacheDecision{clearOk: true}
				}
			} else if rc.slug == "" {
				mr.CacheGranted = false
				mr.CacheDenyReason = "no_delivery_slug"
			} else {
				mr.CacheGranted = true
				needStoreUpdate = true
				decisions[name] = cacheDecision{
					write: true,
					entry: ModuleCacheEntry{
						Status:         "passed",
						Selection:      "*",
						InputDigest:    dig.Digest,
						HasCoverage:    mr.HasCoverage,
						CoveragePct:    mr.CoveragePct,
						CoverageFormat: mr.CoverageFormat,
						UpdatedAt:      nowStr,
						RecordedTests:  out.recordedTests,
					},
				}
			}
		}

		mrCopy := mr
		modReports[name] = &mrCopy
	}

	var allUnmet []RequiredTestIssue
	if hasRepoTest && repoPending && repoOutcome != nil {
		if repoRep.Status == "passed" || len(repoOutcome.recordedTests) > 0 {
			tmpEntry := ModuleCacheEntry{
				Status:        repoRep.Status,
				Selection:     "*",
				InputDigest:   repoDig.Digest,
				RecordedTests: repoOutcome.recordedTests,
			}
			for _, modName := range targets {
				reqTests := opts.RequiredTests[modName]
				if len(reqTests) == 0 {
					continue
				}
				issues := requiredTestsIssues(modName, reqTests, tmpEntry, true, repoDig)
				if len(issues) > 0 {
					repoRep.UnmetRequiredTests = append(repoRep.UnmetRequiredTests, issues...)
					allUnmet = append(allUnmet, issues...)
					if repoRep.Status == "passed" {
						repoRep.Status = "failed"
						repoRep.Reason = "required_tests_unmet"
					}
				}
			}
		}
	} else {
		for _, name := range pending {
			reqTests := opts.RequiredTests[name]
			if len(reqTests) == 0 {
				continue
			}
			mr := modReports[name]
			if mr.Status != "passed" && len(outcomes[name].recordedTests) == 0 {
				continue
			}
			tmpEntry := ModuleCacheEntry{
				Status:        mr.Status,
				Selection:     "*",
				InputDigest:   digests[name].Digest,
				RecordedTests: outcomes[name].recordedTests,
			}
			issues := requiredTestsIssues(name, reqTests, tmpEntry, true, digests[name])
			if len(issues) > 0 {
				mr.UnmetRequiredTests = issues
				allUnmet = append(allUnmet, issues...)
				if mr.Status == "passed" {
					mr.Status = "failed"
					mr.Reason = "required_tests_unmet"
				}
			}
		}
	}

	for name, coverers := range coveredBy {
		allOK := true
		for _, c := range coverers {
			if c == "repo_verification" {
				if repoRep == nil || (repoRep.Status != "passed" && repoRep.Status != "cached") {
					allOK = false
					break
				}
				continue
			}
			st := modReports[c].Status
			if st != "passed" && st != "cached" {
				allOK = false
				break
			}
		}
		if !allOK {
			modReports[name].Status = "not_run"
			modReports[name].Reason = "covering_module_not_passed"
		}
	}
	for _, name := range uncovered {
		if prev, ok := cache.Modules[name]; ok && prev.Status == "passed" {
			needStoreUpdate = true
			decisions[name] = cacheDecision{clearOk: true}
		}
	}

	if needStoreUpdate && rc.slug != "" {
		if err := updateVerifyCache(opts.Repo.CommonDir, rc.slug, func(c *VerifyCache) {
			if repoDecision.write {
				cp := repoDecision.entry
				c.Repo = &cp
			} else if repoDecision.clearOk && c.Repo != nil && c.Repo.Status == "passed" {
				c.Repo = nil
			}
			for name, d := range decisions {
				if d.write {
					c.Modules[name] = d.entry
				} else if d.clearOk {
					if prev, ok := c.Modules[name]; ok && prev.Status == "passed" {
						delete(c.Modules, name)
					}
				}
			}
		}); err != nil {
			return Report{}, err
		}
	}

	rep.Modules = collectModuleReports(targets, modReports)
	rep.UnmetRequiredTests = allUnmet
	if len(uncovered) > 0 {
		msg := noRunnableVerifyMessage(uncovered)
		rep.Warnings = append(rep.Warnings, msg)
		rep.OK = false
		if anyFailed {
			rep.Reason = "verify_failed"
			return rep, errcode.New(ErrVerifyFailed, "one or more modules failed verification; "+msg)
		}
		rep.Reason = "no_runnable_verify_commands"
		return rep, errcode.New(ErrVerifyFailed, msg)
	}
	formatUnmet := func(issues []RequiredTestIssue) string {
		parts := make([]string, 0, len(issues))
		for _, iss := range issues {
			parts = append(parts, fmt.Sprintf("%s:%s (%s)", iss.Module, iss.Test, iss.Status))
		}
		sort.Strings(parts)
		return strings.Join(parts, ", ")
	}
	if anyFailed {
		rep.OK = false
		rep.Reason = "verify_failed"
		if repoRep != nil && repoRep.Reason == "junit_report_failed" {
			rep.Reason = "junit_report_failed"
		}
		for _, m := range rep.Modules {
			if m.Reason == "junit_report_failed" {
				rep.Reason = "junit_report_failed"
				break
			}
		}
		msg := "one or more modules failed verification"
		if len(allUnmet) > 0 {
			msg += "; required tests unmet: " + formatUnmet(allUnmet)
		}
		return rep, errcode.New(ErrVerifyFailed, msg)
	}
	if len(allUnmet) > 0 {
		rep.OK = false
		rep.Reason = "required_tests_unmet"
		return rep, errcode.New(ErrVerifyFailed, fmt.Sprintf("required tests unmet: %s", formatUnmet(allUnmet)))
	}
	rep.OK = true
	return rep, nil
}

func runRerunFailed(ctx context.Context, opts Options, rc resolvedContext) (Report, error) {
	// Step 1 (B3): Validate explicit --module names BEFORE loading/filtering report.
	if len(opts.Modules) > 0 {
		if err := validateExplicitModules(opts.Modules, rc.candCfg.Modules); err != nil {
			return Report{}, err
		}
	}
	for modName, tests := range opts.RequiredTests {
		if len(tests) == 0 {
			continue
		}
		if _, ok := rc.candCfg.Modules[modName]; !ok {
			return Report{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown module %q in --require-test", modName))
		}
	}

	// Step 2 & 3 & 4 (B2, B3): Load source, validate structure, and map ALL failures before --module filter.
	var (
		allPlans map[string]*moduleRerunPlan
		cache    VerifyCache
	)
	if opts.JUnitPath != "" {
		parsed, err := ParseJUnitFile(opts.JUnitPath)
		if err != nil {
			return Report{}, err
		}
		mapped, err := mapJUnitToModules(opts.Repo.Root, parsed, rc.candCfg.Modules)
		if err != nil {
			return Report{}, err
		}
		allPlans = mapped
	} else {
		var (
			exists    bool
			corrupted bool
			err       error
		)
		cache, exists, corrupted, err = readVerifyCache(opts.Repo.CommonDir, rc.slug)
		if err != nil {
			return Report{}, err
		}
		if !exists || corrupted || len(cache.Modules) == 0 {
			return Report{}, errcode.New(errcode.ErrInvalidUsage, "rerun_source_missing_or_corrupted: no valid verify_cache history found (pass --junit or run mdf verify first)")
		}
		allPlans = make(map[string]*moduleRerunPlan)
		var unmapped []string
		for modName, entry := range cache.Modules {
			if entry.Status != "failed" {
				continue
			}
			if _, ok := rc.candCfg.Modules[modName]; !ok {
				unmapped = append(unmapped, modName)
				continue
			}
			allPlans[modName] = &moduleRerunPlan{
				Module:     modName,
				Targets:    append([]FailedTest(nil), entry.FailedTests...),
				SuiteError: entry.SuiteError || len(entry.FailedTests) == 0,
			}
		}
		if len(unmapped) > 0 {
			sort.Strings(unmapped)
			return Report{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unmapped_junit_failure: verify_cache contains failed modules removed from config: %s", strings.Join(unmapped, ", ")))
		}
	}

	// Apply --module filter AFTER full validation & mapping.
	filterSet := make(map[string]struct{}, len(opts.Modules))
	for _, m := range opts.Modules {
		filterSet[m] = struct{}{}
	}
	var targetModules []string
	for modName := range allPlans {
		if len(filterSet) > 0 {
			if _, ok := filterSet[modName]; !ok {
				continue
			}
		}
		targetModules = append(targetModules, modName)
	}
	sort.Strings(targetModules)

	rep := Report{
		Mode:               "rerun_failed",
		Candidate:          rc.candidate,
		TargetRef:          opts.EffectiveConfig.TargetRef,
		Branch:             opts.Probe.Branch,
		DeliverySlug:       rc.slug,
		NarrowDiagnostic:   len(opts.Modules) > 0,
		SuiteComplete:      false,
		FullVerifyRequired: true,
		RerunModules:       []string{},
		Warnings:           append([]string(nil), rc.warnings...),
	}

	// Legal empty scope (zero-failure JUnit, all-passed cache, or valid --module filter leaving empty set):
	// 0ms zero-dispatch pass, ZERO writes to <slug>.json!
	if len(targetModules) == 0 {
		rep.OK = true
		rep.EmptyScope = true
		return rep, nil
	}

	rep.RerunModules = targetModules
	rep.RequiredModules = targetModules

	levels := computeTopoLevels(rc.candCfg.Modules)
	waves := buildWaves(targetModules, levels)
	rep.Waves = waves

	// Check every target module has a non-empty test_cmd (or repo-level fallback).
	for _, name := range targetModules {
		if strings.TrimSpace(rc.candCfg.Modules[name].TestCmd) == "" && strings.TrimSpace(rc.candCfg.Verification.TestCmd) == "" {
			rep.OK = false
			rep.Reason = "no_runnable_verify_commands"
			rep.Modules = []ModuleReport{{
				Name:   name,
				Path:   rc.candCfg.Modules[name].Path,
				Status: "failed",
				Reason: "no_runnable_verify_commands",
			}}
			return rep, errcode.New(ErrVerifyFailed, fmt.Sprintf("module %q has no test_cmd for --rerun-failed", name))
		}
	}

	failFast := !opts.NoFailFast
	jobs := defaultJobs(opts.Jobs)
	modReports := make(map[string]*ModuleReport, len(targetModules))
	var warnMu sync.Mutex
	addWarn := func(w string) {
		warnMu.Lock()
		rep.Warnings = append(rep.Warnings, w)
		warnMu.Unlock()
	}

	runRerunModule := func(mCtx context.Context, name string) (ModuleReport, int) {
		mod := rc.candCfg.Modules[name]
		effectiveTestCmd := mod.TestCmd
		if strings.TrimSpace(effectiveTestCmd) == "" {
			effectiveTestCmd = rc.candCfg.Verification.TestCmd
		}
		plan := allPlans[name]
		mr := ModuleReport{
			Name:         name,
			Path:         mod.Path,
			Level:        levels[name],
			Parallel:     mod.Parallel,
			RerunTargets: append([]FailedTest(nil), plan.Targets...),
		}
		if mCtx.Err() != nil {
			mr.Status = "not_run"
			mr.Reason = "fail_fast_aborted"
			return mr, 0
		}

		modTmp, err := os.MkdirTemp("", "mdf-rerun-"+sanitizeSlug(name)+"-*")
		if err != nil {
			mr.Status = "failed"
			mr.Reason = "temp_dir_error"
			return mr, 0
		}
		defer func() { _ = os.RemoveAll(modTmp) }()
		junitOut := filepath.Join(modTmp, "junit.xml")

		envPrefix, restArgs, simpleGo := parseSimpleGoTest(effectiveTestCmd)
		useTargeted := !plan.SuiteError && simpleGo && validTargetTestNames(plan.Targets)

		if useTargeted {
			tTrue := true
			mr.RerunStrategy = "targeted_argv"
			mr.PreciseFilter = &tTrue

			invs := buildTargetedGoTestInvocations(envPrefix, restArgs, plan.Targets)
			summary := newGoTestJSONSummary()
			dispatched := 0
			anyCmdFailed := false
			anyJUnitFailed := false
			var jsonErr error

			for invIdx, inv := range invs {
				if mCtx.Err() != nil {
					mr.Status = "not_run"
					mr.Reason = "fail_fast_aborted"
					return mr, dispatched
				}
				dispatched++
				mr.Dispatched = true
				invJUnit := filepath.Join(modTmp, fmt.Sprintf("junit-%d.xml", invIdx))
				invEnv := append(append([]string(nil), inv.Env...),
					"MDF_RERUN_TESTS", // unset inherited MDF_RERUN_TESTS
					"MDF_COVERAGE_OUT",
					"MDF_REPORT_DIR",
					"MDF_JUNIT_XML="+invJUnit,
				)
				res, runErr := rc.runner.Run(mCtx, CommandSpec{
					Dir:  opts.Repo.Root,
					Argv: inv.Argv,
					Env:  invEnv,
				})
				if runErr != nil && mCtx.Err() != nil {
					mr.Status = "not_run"
					mr.Reason = "fail_fast_aborted"
					return mr, dispatched
				}
				sr := StepResult{
					Name:       "test",
					Argv:       inv.Argv,
					ExitCode:   res.ExitCode,
					DurationMs: res.DurationMs,
				}
				if err := mergeGoTestJSONEvents(&summary, res.Stdout); err != nil {
					jsonErr = err
				}
				insp := inspectJUnitReport(opts.Repo.Root, invJUnit)
				if insp.HasExplicitFailure {
					anyJUnitFailed = true
				}
				if runErr != nil || res.ExitCode != 0 || insp.HasExplicitFailure {
					sr.Status = "failed"
					sr.OutputTail = tailOutput(res.Stdout, res.Stderr, 2048)
					if runErr != nil || res.ExitCode != 0 {
						anyCmdFailed = true
					}
				} else {
					sr.Status = "passed"
				}
				mr.Steps = append(mr.Steps, sr)
			}

			unpassed := findUnpassedTargets(plan.Targets, summary)
			mr.UnpassedTargets = unpassed
			if anyCmdFailed || anyJUnitFailed || summary.SawAnyFail || jsonErr != nil || len(unpassed) > 0 {
				mr.Status = "failed"
				mr.FailedStep = "test"
				switch {
				case anyJUnitFailed && !anyCmdFailed && !summary.SawAnyFail && jsonErr == nil:
					mr.Reason = "junit_report_failed"
				case len(unpassed) > 0 || jsonErr != nil:
					mr.Reason = "rerun_target_not_passed"
				default:
					mr.Reason = "test_failed"
				}
				return mr, dispatched
			}
			mr.Status = "passed"
			return mr, dispatched
		}

		// Honest fallback to module_full_test_cmd (zero XML injected into shell command string).
		tFalse := false
		mr.RerunStrategy = "module_full_test_cmd"
		mr.PreciseFilter = &tFalse
		if plan.SuiteError {
			mr.FallbackReason = "suite_level_error"
			addWarn(fmt.Sprintf("module %q has suite-level error; falling back to full test_cmd", name))
		} else {
			mr.FallbackReason = "complex_or_incompatible_test_cmd"
			addWarn(fmt.Sprintf("module %q test_cmd is incompatible with targeted go test -json; falling back to full test_cmd", name))
		}

		var rerunNames []string
		for _, t := range plan.Targets {
			rerunNames = append(rerunNames, t.Name)
		}
		mr.Dispatched = true
		res, runErr := rc.runner.Run(mCtx, CommandSpec{
			Dir:      opts.Repo.Root,
			ShellCmd: effectiveTestCmd,
			Env: []string{
				"MDF_RERUN_TESTS=" + strings.Join(rerunNames, "\n"),
				"MDF_JUNIT_XML=" + junitOut,
				"MDF_COVERAGE_OUT",
				"MDF_REPORT_DIR",
			},
		})
		if runErr != nil && mCtx.Err() != nil {
			mr.Status = "not_run"
			mr.Reason = "fail_fast_aborted"
			return mr, 1
		}
		sr := StepResult{
			Name:       "test",
			Command:    effectiveTestCmd,
			ExitCode:   res.ExitCode,
			DurationMs: res.DurationMs,
		}
		if runErr != nil || res.ExitCode != 0 {
			sr.Status = "failed"
			sr.OutputTail = tailOutput(res.Stdout, res.Stderr, 2048)
			mr.Steps = append(mr.Steps, sr)
			mr.Status = "failed"
			mr.FailedStep = "test"
			mr.Reason = "test_failed"
			return mr, 1
		}
		if insp := inspectJUnitReport(opts.Repo.Root, junitOut); insp.HasExplicitFailure {
			sr.Status = "failed"
			sr.OutputTail = tailOutput(res.Stdout, res.Stderr, 2048)
			mr.Steps = append(mr.Steps, sr)
			mr.Status = "failed"
			mr.FailedStep = "test"
			mr.Reason = "junit_report_failed"
			return mr, 1
		}
		sr.Status = "passed"
		mr.Steps = append(mr.Steps, sr)
		mr.Status = "passed"
		return mr, 1
	}

	type rerunOutcome struct {
		mr   ModuleReport
		disp int
	}
	rerunOutcomes := executeWaves(ctx, waves, rc.candCfg.Modules, jobs, failFast,
		func(mCtx context.Context, name string) (rerunOutcome, bool) {
			mr, d := runRerunModule(mCtx, name)
			return rerunOutcome{mr: mr, disp: d}, mr.Status == "failed"
		},
		func(name string) rerunOutcome {
			return rerunOutcome{
				mr: ModuleReport{
					Name:         name,
					Path:         rc.candCfg.Modules[name].Path,
					Level:        levels[name],
					Parallel:     rc.candCfg.Modules[name].Parallel,
					Status:       "not_run",
					Reason:       "fail_fast_aborted",
					RerunTargets: append([]FailedTest(nil), allPlans[name].Targets...),
				},
			}
		},
	)
	totalDispatched := 0
	for _, name := range targetModules {
		ro := rerunOutcomes[name]
		cp := ro.mr
		modReports[name] = &cp
		totalDispatched += ro.disp
	}

	rep.DispatchedCommands = totalDispatched
	rep.Modules = collectModuleReports(targetModules, modReports)

	// Persist rerun diagnostics WITHOUT ever granting "passed" or mutating full cache verdict fields.
	// If rerun actually failed, overwrite Status = "failed" per §4.5.4 / §4.8.3.
	anyFailed := false
	hasCacheUpdate := false
	nowStr := rc.now().UTC().Format(time.RFC3339)
	for _, name := range targetModules {
		mr := modReports[name]
		if mr.Status == "failed" {
			anyFailed = true
			hasCacheUpdate = true
		} else if mr.Status == "passed" {
			if _, existed := cache.Modules[name]; existed {
				hasCacheUpdate = true
			}
		}
	}
	if hasCacheUpdate && rc.slug != "" {
		if err := updateVerifyCache(opts.Repo.CommonDir, rc.slug, func(c *VerifyCache) {
			for _, name := range targetModules {
				mr := modReports[name]
				rec := &RerunRecord{
					Status:    mr.Status,
					Strategy:  mr.RerunStrategy,
					Targets:   mr.RerunTargets,
					UpdatedAt: nowStr,
				}
				if mr.Status == "failed" {
					entry := c.Modules[name]
					entry.Status = "failed"
					entry.FailedStep = "test"
					entry.FailedTests = allPlans[name].Targets
					entry.SuiteError = allPlans[name].SuiteError
					entry.UpdatedAt = nowStr
					entry.LastRerun = rec
					c.Modules[name] = entry
				} else if mr.Status == "passed" {
					// Never promote Status to "passed" or alter InputDigest/CoveragePct/Selection!
					if entry, ok := c.Modules[name]; ok {
						entry.LastRerun = rec
						c.Modules[name] = entry
					}
				}
			}
		}); err != nil {
			return Report{}, err
		}
	}

	if anyFailed {
		rep.OK = false
		rep.Reason = "rerun_failed"
		for _, m := range rep.Modules {
			if m.Reason == "junit_report_failed" {
				rep.Reason = "junit_report_failed"
				break
			}
		}
		if rep.Reason == "rerun_failed" {
			for _, m := range rep.Modules {
				if m.Reason == "rerun_target_not_passed" {
					rep.Reason = "rerun_target_not_passed"
					break
				}
			}
		}
		return rep, errcode.New(ErrVerifyFailed, "targeted rerun failed")
	}
	if rep.DispatchedCommands < 1 {
		rep.OK = false
		rep.Reason = "no_runnable_verify_commands"
		return rep, errcode.New(ErrVerifyFailed, "no commands dispatched during non-empty rerun")
	}
	rep.OK = true
	return rep, nil
}

// isFullTreeEmpty reports whether a --full verification candidate contains zero modules and
// consists exclusively of .mdf/config.yaml and hard-isolated paths outside configured contracts.
func isFullTreeEmpty(candTree gitprobe.TreeView, candCfg config.RepoConfig) bool {
	if len(candCfg.Modules) > 0 {
		return false
	}
	nonIsolated := false
	candTree.ForEachPrefix(".", func(p string, _ gitprobe.TreeEntry) {
		if nonIsolated {
			return
		}
		if p == ".mdf/config.yaml" {
			return
		}
		if scope.IsHardIsolated(p, false) && !scope.MatchesAnyPrefix(p, candCfg.Contracts) {
			return
		}
		nonIsolated = true
	})
	return !nonIsolated
}

func collectModuleReports(names []string, m map[string]*ModuleReport) []ModuleReport {
	out := make([]ModuleReport, 0, len(names))
	for _, name := range names {
		if mr, ok := m[name]; ok {
			out = append(out, *mr)
		}
	}
	return out
}
