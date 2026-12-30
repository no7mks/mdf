package verify

import (
	"context"
	"errors"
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
	Release              bool
	IfDeclared           bool
	ConfirmManual        bool
	NoCache              bool
	Modules              []string
	Jobs                 int
	NoFailFast           bool
	Timeout              time.Duration
	PersistFailureLogs   bool
	FailureLogDir        string
	CoverageMin          float64
	HasCoverageMin       bool
	RerunFailed          bool
	JUnitPath            string
	Candidate            Candidate
	RequiredTests        map[string][]string
	RequireFreshExternal bool
	FreshExternalDigests map[string]string
	FallbackSlugs        []string
	Runner               CommandRunner
	GitRunner            gitprobe.GitRunner
	Now                  func() time.Time
}

// ReleaseManualReport exposes candidate-bound manual release item status on verify reports.
type ReleaseManualReport struct {
	CommitOID           string   `json:"commit_oid,omitempty"`
	ManualDigest        string   `json:"manual_digest,omitempty"`
	Items               []string `json:"items,omitempty"`
	Confirmed           bool     `json:"confirmed"`
	ConfirmedAt         string   `json:"confirmed_at,omitempty"`
	ConfirmationCommand string   `json:"confirmation_command,omitempty"`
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
	LogPath    string   `json:"log_path,omitempty"`
}

// FailureLogRef exposes a read-only reference to a persisted private failure log.
type FailureLogRef struct {
	Module    string `json:"module"`
	Step      string `json:"step,omitempty"`
	Path      string `json:"path"`
	Available bool   `json:"available"`
}

// ModuleReport summarizes planning, cache status, and execution outcome for one module.
type ModuleReport struct {
	Name                     string                   `json:"name"`
	Path                     string                   `json:"path"`
	Status                   string                   `json:"status"`
	Level                    int                      `json:"level"`
	Parallel                 bool                     `json:"parallel"`
	InputDigest              string                   `json:"input_digest,omitempty"`
	EffectiveCoverageMin     float64                  `json:"effective_coverage_min,omitempty"`
	EffectiveCoverageTargets map[string]float64       `json:"effective_coverage_targets,omitempty"`
	CacheHit                 bool                     `json:"cache_hit"`
	CacheMissReason          string                   `json:"cache_miss_reason,omitempty"`
	CacheGranted             bool                     `json:"cache_granted"`
	CacheDenyReason          string                   `json:"cache_deny_reason,omitempty"`
	HasCoverage              bool                     `json:"has_coverage"`
	CoveragePct              float64                  `json:"coverage_pct,omitempty"`
	CoverageFormat           string                   `json:"coverage_format,omitempty"`
	CoverageMetrics          map[string]float64       `json:"coverage_metrics,omitempty"`
	CoverageCounts           map[string]CoverageCount `json:"coverage_counts,omitempty"`
	UnmetCoverage            []CoverageIssue          `json:"unmet_coverage,omitempty"`
	FailedStep               string                   `json:"failed_step,omitempty"`
	FailedTestCount          int                      `json:"-"`
	LogPath                  string                   `json:"log_path,omitempty"`
	Reason                   string                   `json:"reason,omitempty"`
	Dispatched               bool                     `json:"dispatched"`
	Steps                    []StepResult             `json:"steps,omitempty"`
	RerunStrategy            string                   `json:"rerun_strategy,omitempty"`
	PreciseFilter            *bool                    `json:"precise_filter,omitempty"`
	FallbackReason           string                   `json:"fallback_reason,omitempty"`
	RerunTargets             []FailedTest             `json:"rerun_targets,omitempty"`
	UnpassedTargets          []FailedTest             `json:"unpassed_targets,omitempty"`
	UnmetRequiredTests       []RequiredTestIssue      `json:"unmet_required_tests,omitempty"`
}

// Report is the structured JSON output payload emitted by mdf verify.
type Report struct {
	Mode               string               `json:"mode"`
	Candidate          Candidate            `json:"candidate"`
	TargetRef          string               `json:"target_ref"`
	Branch             string               `json:"branch"`
	DeliverySlug       string               `json:"delivery_slug,omitempty"`
	ReleaseMode        bool                 `json:"release_mode,omitempty"`
	OK                 bool                 `json:"ok"`
	EmptyScope         bool                 `json:"empty_scope"`
	NarrowDiagnostic   bool                 `json:"narrow_diagnostic,omitempty"`
	SuiteComplete      bool                 `json:"suite_complete"`
	FullVerifyRequired bool                 `json:"full_verify_required,omitempty"`
	ConservativeAll    bool                 `json:"conservative_all,omitempty"`
	ExpansionReason    string               `json:"expansion_reason,omitempty"`
	UnownedPaths       []string             `json:"unowned_paths,omitempty"`
	DirectModules      []string             `json:"direct_modules,omitempty"`
	RequiredModules    []string             `json:"required_modules,omitempty"`
	Waves              [][]string           `json:"waves,omitempty"`
	DispatchedCommands int                  `json:"dispatched_commands"`
	RerunModules       []string             `json:"rerun_modules,omitempty"`
	RepoVerification   *ModuleReport        `json:"repo_verification,omitempty"`
	Modules            []ModuleReport       `json:"modules,omitempty"`
	UnmetRequiredTests []RequiredTestIssue  `json:"unmet_required_tests,omitempty"`
	ReleaseManual      *ReleaseManualReport `json:"release_manual,omitempty"`
	Reason             string               `json:"reason,omitempty"`
	DivergedPaths      []string             `json:"diverged_paths,omitempty"`
	Warnings           []string             `json:"warnings,omitempty"`
}

// CacheCheckResult is the read-only cache evaluation returned by CheckCache (for Step 4A).
type CacheCheckResult struct {
	Candidate          Candidate            `json:"candidate"`
	EmptyScope         bool                 `json:"empty_scope"`
	AllCached          bool                 `json:"all_cached"`
	NoRunnableCommands bool                 `json:"no_runnable_commands,omitempty"`
	InputDigest        string               `json:"input_digest,omitempty"`
	RequiredModules    []string             `json:"required_modules,omitempty"`
	MissingModules     []string             `json:"missing_modules,omitempty"`
	UnmetRequiredTests []RequiredTestIssue  `json:"unmet_required_tests,omitempty"`
	ReleaseManual      *ReleaseManualReport `json:"release_manual,omitempty"`
	FailureLogs        []FailureLogRef      `json:"failure_logs,omitempty"`
	RepoVerification   *ModuleReport        `json:"repo_verification,omitempty"`
	Modules            []ModuleReport       `json:"modules,omitempty"`
}

type resolvedContext struct {
	candidate       Candidate
	releaseMode     bool
	candCfg         config.RepoConfig
	modOwnTest      map[string]bool
	modOwnCov       map[string]bool
	manualItems     []string
	repoExtraInputs []string
	candTree        gitprobe.TreeView
	digestBaseTree  gitprobe.TreeView
	digestUnowned   []string
	candScope       scope.VerifyScope
	baseCfg         config.RepoConfig
	baseValid       bool
	proj            scope.Projection
	slug            string
	warnings        []string
	now             func() time.Time
	runner          CommandRunner
}

func runWithOptionalTimeout(parent context.Context, timeout time.Duration, runner CommandRunner, spec CommandSpec) (res CommandResult, runErr error, timedOut bool, cancelled bool) {
	cmdCtx := parent
	var cmdCancel context.CancelFunc
	if timeout > 0 {
		cmdCtx, cmdCancel = context.WithTimeout(parent, timeout)
	}
	res, runErr = runner.Run(cmdCtx, spec)
	cmdCtxErr := cmdCtx.Err()
	if cmdCancel != nil {
		cmdCancel()
	}
	timedOut = (timeout > 0 && errors.Is(cmdCtxErr, context.DeadlineExceeded) && parent.Err() == nil) || errors.Is(parent.Err(), context.DeadlineExceeded)
	if !timedOut && runErr != nil && parent.Err() != nil {
		cancelled = true
	}
	return res, runErr, timedOut, cancelled
}

func recordFailureOutputWithWarn(persist bool, baseDir, repoRoot, targetName string, sr *StepResult, stdout, stderr []byte, addWarn func(string)) {
	full, tail, truncated := formatFailureOutput(stdout, stderr, maxOutputTailBytes)
	sr.OutputTail = tail
	if len(full) == 0 || (!persist && !truncated) {
		return
	}
	p, wErr := writePrivateFailureLog(baseDir, repoRoot, targetName, sr.Name, full)
	if wErr != nil {
		label := targetName
		if label == "" {
			label = "repo_verification"
		}
		addWarn(fmt.Sprintf("failed to save failure log for %s:%s: %v", label, sr.Name, wErr))
		return
	}
	sr.LogPath = p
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
	if opts.Release && opts.IfDeclared {
		if cfg := peekCandidateConfig(opts); !hasDeclaredReleaseConfig(cfg) {
			opts.Release = false
		}
	}
	if opts.Release && len(opts.Modules) == 0 {
		opts.Full = true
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
	loader := verifyCacheLoader{commonDir: opts.Repo.CommonDir, slug: rc.slug, fallbackSlugs: opts.FallbackSlugs}
	var manualRep *ReleaseManualReport
	if rc.releaseMode && len(rc.manualItems) > 0 {
		if err := loader.load(); err != nil {
			return CacheCheckResult{}, err
		}
		manualRep = buildReleaseManualReport(opts.Probe.HeadOID, rc.manualItems, rc.candTree, loader.cache, loader.fallbacks)
	}
	if len(opts.Modules) == 0 && !hasRequiredTests(opts.RequiredTests) && ((!opts.Full && rc.candScope.EmptyScope) || (opts.Full && isFullTreeEmpty(rc.candTree, rc.candCfg, rc.releaseMode, rc.manualItems))) {
		return CacheCheckResult{
			Candidate:     rc.candidate,
			EmptyScope:    true,
			AllCached:     true,
			ReleaseManual: manualRep,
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
	hasRepoCovSrc := repoHasCoverageSource(rv)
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
			ReleaseManual:      manualRep,
		}
		if len(targets) == 0 {
			res.InputDigest = computeUnownedScopeDigest(rc.candCfg, rc.digestBaseTree, part, rc.digestUnowned)
			return res, nil
		}
		levels := computeTopoLevels(rc.candCfg.Modules)
		res.Modules = make([]ModuleReport, 0, len(targets))
		for _, name := range targets {
			mod := rc.candCfg.Modules[name]
			dig := computeModuleDigest(name, rc.candCfg, rc.baseCfg, rc.baseValid, rc.digestBaseTree, part, rc.digestUnowned, rc.modOwnTest[name], rc.modOwnCov[name])
			issues := requiredTestsIssues(name, opts.RequiredTests[name], ModuleCacheEntry{}, false, dig)
			res.UnmetRequiredTests = append(res.UnmetRequiredTests, issues...)
			res.Modules = append(res.Modules, ModuleReport{
				Name:                     name,
				Path:                     mod.Path,
				Status:                   "missing",
				Level:                    levels[name],
				Parallel:                 mod.Parallel,
				InputDigest:              dig.Digest,
				EffectiveCoverageMin:     effectiveCoverageMin(mod.CoverageMin, opts.CoverageMin, opts.HasCoverageMin),
				EffectiveCoverageTargets: moduleEffectiveCoverageTargets(mod, rv, rc.modOwnCov[name]),
				CacheHit:                 false,
				CacheMissReason:          "no_runnable_verify_commands",
				UnmetRequiredTests:       issues,
			})
		}
		return res, nil
	}
	coveredBy, uncovered := classifyTargetCoverage(opts, rc, targets)
	uncoveredSet := make(map[string]struct{}, len(uncovered))
	for _, name := range uncovered {
		uncoveredSet[name] = struct{}{}
	}
	if err := loader.load(); err != nil {
		return CacheCheckResult{}, err
	}
	cache, fallbackCaches := loader.cache, loader.fallbacks
	var (
		repoRep     *ModuleReport
		repoDig     moduleDigest
		repoEntry   ModuleCacheEntry
		repoExists  bool
		missing     []string
		failureLogs []FailureLogRef
		allUnmet    = append([]RequiredTestIssue(nil), unknownReqIssues...)
	)
	if repoActive {
		repoDig = computeRepoVerifyDigestWithExtras(rc.candCfg, rc.digestBaseTree, part, rc.digestUnowned, rc.candTree, rc.repoExtraInputs)
		repoEntry, repoExists = selectCacheEntryWithFallbacks(cache, fallbackCaches, rc.releaseMode, true, "", repoDig)
		if repoExists && repoEntry.Status == "failed" && repoEntry.InputDigest == repoDig.Digest && repoEntry.LogPath != "" {
			failureLogs = append(failureLogs, FailureLogRef{
				Module:    "repo_verification",
				Step:      repoEntry.FailedStep,
				Path:      repoEntry.LogPath,
				Available: isRegularFile(repoEntry.LogPath),
			})
		}
		effRepoMin := effectiveRepoCoverageMinForSuite(rv, rc.candCfg.Modules, rc.modOwnCov, opts.CoverageMin, opts.HasCoverageMin)
		effRepoTargets := effectiveRepoCoverageTargets(rv, rc.candCfg.Modules, rc.modOwnCov)
		repoExt := repoExternalState(rv, rc.candCfg.Modules)
		forceRepoExt := repoExt && opts.RequireFreshExternal && opts.FreshExternalDigests[repoCacheKey] != repoDig.Digest
		var repoReqKeys []string
		if hasRepoTest {
			repoReqKeys = collectRepoRequiredTestKeys(opts.RequiredTests, filterRepoTestTargets(targets, rc.modOwnTest))
		}
		hit, missReason, covIssues := isCacheHitWithTargets(repoEntry, repoExists, repoDig, effRepoMin, effRepoTargets, opts.NoCache, forceRepoExt, repoReqKeys...)
		rr := ModuleReport{
			Name:                     "repo_verification",
			Path:                     ".",
			InputDigest:              repoDig.Digest,
			EffectiveCoverageMin:     effRepoMin,
			EffectiveCoverageTargets: effRepoTargets,
			CacheHit:                 hit,
			CacheMissReason:          missReason,
			UnmetCoverage:            covIssues,
		}
		if hit {
			rr.Status = "cached"
			rr.HasCoverage = repoEntry.HasCoverage
			rr.CoveragePct = repoEntry.CoveragePct
			rr.CoverageFormat = repoEntry.CoverageFormat
			rr.CoverageMetrics = repoEntry.CoverageMetrics
			rr.CoverageCounts = repoEntry.CoverageCounts
		} else {
			rr.Status = "missing"
			missing = append(missing, "repo_verification")
		}
		repoRep = &rr
		if hasRepoTest && !hit {
			for _, name := range targets {
				if !moduleUsesRepoTest(rv, rc.modOwnTest, name) || len(opts.RequiredTests[name]) == 0 {
					continue
				}
				issues := requiredTestsIssues(name, opts.RequiredTests[name], repoEntry, repoExists, repoDig, true)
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
		dig := computeModuleDigest(name, rc.candCfg, rc.baseCfg, rc.baseValid, rc.digestBaseTree, part, rc.digestUnowned, rc.modOwnTest[name], rc.modOwnCov[name])
		modBaseMin := moduleEffectiveCoverageMin(mod, rv, rc.modOwnCov[name])
		effMin := 0.0
		if modBaseMin > 0 || ((!hasRepoCovSrc || rc.modOwnCov[name]) && opts.HasCoverageMin) {
			effMin = effectiveCoverageMin(modBaseMin, opts.CoverageMin, opts.HasCoverageMin)
		}
		effTargets := moduleEffectiveCoverageTargets(mod, rv, rc.modOwnCov[name])
		if _, isUncov := uncoveredSet[name]; isUncov {
			var issues []RequiredTestIssue
			if !moduleUsesRepoTest(rv, rc.modOwnTest, name) {
				issues = requiredTestsIssues(name, opts.RequiredTests[name], ModuleCacheEntry{}, false, dig)
				allUnmet = append(allUnmet, issues...)
			}
			modByName[name] = ModuleReport{
				Name:                     name,
				Path:                     mod.Path,
				Status:                   "missing",
				Level:                    levels[name],
				Parallel:                 mod.Parallel,
				InputDigest:              dig.Digest,
				EffectiveCoverageMin:     effMin,
				EffectiveCoverageTargets: effTargets,
				CacheHit:                 false,
				CacheMissReason:          "no_runnable_verify_commands",
				UnmetRequiredTests:       issues,
			}
			missing = append(missing, name)
			continue
		}
		entry, exists := selectCacheEntryWithFallbacks(cache, fallbackCaches, rc.releaseMode, false, name, dig)
		if exists && entry.Status == "failed" && entry.InputDigest == dig.Digest && entry.LogPath != "" {
			failureLogs = append(failureLogs, FailureLogRef{
				Module:    name,
				Step:      entry.FailedStep,
				Path:      entry.LogPath,
				Available: isRegularFile(entry.LogPath),
			})
		}
		modReqTests := opts.RequiredTests[name]
		if moduleUsesRepoTest(rv, rc.modOwnTest, name) {
			modReqTests = nil
		}
		forceModExt := mod.ExternalState && opts.RequireFreshExternal && opts.FreshExternalDigests[name] != dig.Digest
		hit, missReason, covIssues := isCacheHitWithTargets(entry, exists, dig, effMin, effTargets, opts.NoCache, forceModExt, modReqTests...)
		var issues []RequiredTestIssue
		if !hit && len(modReqTests) > 0 {
			issues = requiredTestsIssues(name, modReqTests, entry, exists, dig)
			allUnmet = append(allUnmet, issues...)
		}
		mr := ModuleReport{
			Name:                     name,
			Path:                     mod.Path,
			Level:                    levels[name],
			Parallel:                 mod.Parallel,
			InputDigest:              dig.Digest,
			EffectiveCoverageMin:     effMin,
			EffectiveCoverageTargets: effTargets,
			CacheHit:                 hit,
			CacheMissReason:          missReason,
			UnmetCoverage:            covIssues,
			UnmetRequiredTests:       issues,
		}
		if hit {
			mr.Status = "cached"
			mr.HasCoverage = entry.HasCoverage
			mr.CoveragePct = entry.CoveragePct
			mr.CoverageFormat = entry.CoverageFormat
			mr.CoverageMetrics = entry.CoverageMetrics
			mr.CoverageCounts = entry.CoverageCounts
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
		dig := computeModuleDigest(name, rc.candCfg, rc.baseCfg, rc.baseValid, rc.digestBaseTree, part, rc.digestUnowned, rc.modOwnTest[name], rc.modOwnCov[name])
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
		ReleaseManual:      manualRep,
		FailureLogs:        failureLogs,
		RepoVerification:   repoRep,
		Modules:            modReps,
	}, nil
}

// CheckRecordedTests reads RecordedTests from verify_cache for opts.RequiredTests strictly bound
// to opts.Candidate (default CandidateHead), current InputDigest, and full suite Selection == "*".
// It reuses selectCacheEntryWithFallbacks so cross-tier cache hits and newer failures stay consistent
// with CheckCache and Run. It performs zero command executions and zero disk writes.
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
	fallbackCaches, err := loadFallbackCaches(opts.Repo.CommonDir, rc.slug, opts.FallbackSlugs)
	if err != nil {
		return nil, err
	}
	part := partitionTree(rc.candTree, rc.candCfg, rc.baseCfg, rc.baseValid)
	rv := rc.candCfg.Verification
	hasRepoTest := strings.TrimSpace(rv.TestCmd) != ""
	var (
		repoDig   moduleDigest
		repoEntry ModuleCacheEntry
		repoValid bool
	)
	if hasRepoTest {
		repoDig = computeRepoVerifyDigestWithExtras(rc.candCfg, rc.digestBaseTree, part, rc.digestUnowned, rc.candTree, rc.repoExtraInputs)
		var ok bool
		repoEntry, ok = selectCacheEntryWithFallbacks(cache, fallbackCaches, rc.releaseMode, true, "", repoDig)
		repoValid = ok && repoEntry.Status == "passed" && repoEntry.Selection == "*" && repoEntry.InputDigest == repoDig.Digest && !repoDig.SubmoduleDirty
	}
	out := make(map[string]map[string]string, len(opts.RequiredTests))
	for modName, tests := range opts.RequiredTests {
		if len(tests) == 0 {
			continue
		}
		if _, exists := rc.candCfg.Modules[modName]; !exists {
			continue
		}
		useRepo := moduleUsesRepoTest(rv, rc.modOwnTest, modName)
		var rec map[string]string
		if useRepo {
			if !repoValid {
				continue
			}
			rec = repoEntry.RecordedTests
		} else {
			dig := computeModuleDigest(modName, rc.candCfg, rc.baseCfg, rc.baseValid, rc.digestBaseTree, part, rc.digestUnowned, rc.modOwnTest[modName], rc.modOwnCov[modName])
			entry, ok := selectCacheEntryWithFallbacks(cache, fallbackCaches, rc.releaseMode, false, modName, dig)
			if !ok || entry.Status != "passed" || entry.Selection != "*" || entry.InputDigest != dig.Digest || dig.SubmoduleDirty {
				continue
			}
			rec = entry.RecordedTests
		}
		modOut := make(map[string]string, len(tests))
		for _, tName := range tests {
			key := tName
			if useRepo {
				key = repoRecordedTestKey(modName, tName)
			}
			if st, found := rec[key]; found {
				modOut[tName] = st
			}
		}
		if len(modOut) > 0 {
			out[modName] = modOut
		}
	}
	return out, nil
}

// Run executes incremental/full/release verification, plan preview, manual confirmation, or --rerun-failed targeted rerun.
func Run(ctx context.Context, opts Options) (Report, error) {
	if opts.ConfirmManual && opts.Candidate == "" {
		opts.Candidate = CandidateHead
	}
	if opts.Release && opts.IfDeclared {
		if cfg := peekCandidateConfig(opts); !hasDeclaredReleaseConfig(cfg) {
			opts.Release = false
		}
	}
	if opts.Release && len(opts.Modules) == 0 {
		opts.Full = true
	}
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
	if opts.ConfirmManual {
		return runConfirmReleaseManual(ctx, opts, rc)
	}
	return runStandardVerify(ctx, opts, rc)
}

func runConfirmReleaseManual(ctx context.Context, opts Options, rc resolvedContext) (Report, error) {
	if len(rc.manualItems) == 0 {
		return Report{}, errcode.New(errcode.ErrInvalidUsage, "no verification.release.manual items declared in .mdf/config.yaml")
	}
	if opts.Probe.Unborn || len(opts.Probe.HeadOID) != 40 {
		return Report{}, errcode.New(errcode.ErrInvalidUsage, "cannot confirm release manual items on an unborn or invalid HEAD commit")
	}
	if !rc.proj.HeadMatchesWorktree {
		return Report{}, errcode.New(errcode.ErrInvalidUsage, "worktree has uncommitted changes differing from HEAD; commit changes before confirming release manual items")
	}
	if rc.slug == "" {
		return Report{}, errcode.New(errcode.ErrInvalidUsage, "cannot persist release manual confirmation without a valid branch or detached HEAD slug")
	}

	autoOpts := opts
	autoOpts.ConfirmManual = false
	autoOpts.Candidate = CandidateHead
	autoOpts.Full = true
	autoOpts.Release = true
	rep, err := runStandardVerify(ctx, autoOpts, rc)
	if err != nil {
		return rep, err
	}

	manualDigest := ComputeManualDigest(opts.Probe.HeadOID, rc.manualItems, opts.Probe.H)
	nowStr := rc.now().UTC().Format(time.RFC3339Nano)
	if err := updateVerifyCache(opts.Repo.CommonDir, rc.slug, func(c *VerifyCache) {
		c.ReleaseManual = &ManualConfirmation{
			CommitOID:    opts.Probe.HeadOID,
			ManualDigest: manualDigest,
			Items:        append([]string(nil), rc.manualItems...),
			ConfirmedAt:  nowStr,
		}
	}); err != nil {
		return Report{}, err
	}
	rep.ReleaseManual = &ReleaseManualReport{
		CommitOID:    opts.Probe.HeadOID,
		ManualDigest: manualDigest,
		Items:        append([]string(nil), rc.manualItems...),
		Confirmed:    true,
		ConfirmedAt:  nowStr,
	}
	return rep, nil
}

func validateOptions(opts Options) error {
	if opts.Candidate != "" && opts.Candidate != CandidateWorktree && opts.Candidate != CandidateHead {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --candidate %q (must be 'worktree' or 'head')", opts.Candidate))
	}
	if opts.Jobs < 0 {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("--jobs must be >= 1, got %d", opts.Jobs))
	}
	if opts.Timeout < 0 {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("--timeout must be > 0, got %s", opts.Timeout))
	}
	if opts.HasCoverageMin {
		if math.IsNaN(opts.CoverageMin) || math.IsInf(opts.CoverageMin, 0) || opts.CoverageMin < 0 || opts.CoverageMin > 100 {
			return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("--coverage-min must be a finite number in [0, 100], got %v", opts.CoverageMin))
		}
	}
	if opts.JUnitPath != "" && !opts.RerunFailed {
		return errcode.New(errcode.ErrInvalidUsage, "--junit requires --rerun-failed")
	}
	if opts.ConfirmManual {
		if !opts.Release {
			return errcode.New(errcode.ErrInvalidUsage, "--confirm-manual requires --release")
		}
		if opts.PlanOnly || opts.RerunFailed || len(opts.Modules) > 0 {
			return errcode.New(errcode.ErrInvalidUsage, "--confirm-manual cannot be combined with --plan, --rerun-failed, or --module")
		}
		if opts.Candidate == CandidateWorktree {
			return errcode.New(errcode.ErrInvalidUsage, "--confirm-manual cannot be combined with --candidate worktree")
		}
	}
	if opts.Release && opts.RerunFailed {
		return errcode.New(errcode.ErrInvalidUsage, "--release cannot be combined with --rerun-failed")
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

type verifyCacheLoader struct {
	commonDir     string
	slug          string
	fallbackSlugs []string
	loaded        bool
	cache         VerifyCache
	fallbacks     []VerifyCache
}

func (l *verifyCacheLoader) load() error {
	if l.loaded {
		return nil
	}
	var err error
	l.cache, _, _, err = readVerifyCache(l.commonDir, l.slug)
	if err != nil {
		return err
	}
	l.fallbacks, err = loadFallbackCaches(l.commonDir, l.slug, l.fallbackSlugs)
	if err != nil {
		return err
	}
	l.loaded = true
	return nil
}

func buildReleaseManualReport(commitOID string, manualItems []string, candTree gitprobe.TreeView, primary VerifyCache, fallbacks []VerifyCache) *ReleaseManualReport {
	confirmed, manDig := checkReleaseManualInCaches(primary, fallbacks, commitOID, manualItems, candTree)
	mr := &ReleaseManualReport{
		CommitOID:    commitOID,
		ManualDigest: manDig,
		Items:        manualItems,
		Confirmed:    confirmed,
	}
	if !confirmed {
		mr.ConfirmationCommand = "mdf verify --release --confirm-manual"
	}
	return mr
}

func applyRerunFailure(entry *ModuleCacheEntry, plan *moduleRerunPlan, failedStep string, rec *RerunRecord, nowStr string) {
	if entry.CovOnlyLow && entry.FailedStep == "coverage" && failedStep != "" {
		entry.FailedStep = failedStep
	} else if entry.FailedStep == "" {
		if failedStep != "" {
			entry.FailedStep = failedStep
		} else {
			entry.FailedStep = "test"
		}
	}
	entry.Status = "failed"
	entry.CovOnlyLow = false
	entry.FailedTests = append([]FailedTest(nil), plan.Targets...)
	entry.SuiteError = plan.SuiteError
	entry.UpdatedAt = nowStr
	entry.LastRerun = rec
}

type headDigestMatcher struct {
	probe       gitprobe.ProbeResult
	worktreeCfg config.RepoConfig
	headUnowned []string

	ready          bool
	ok             bool
	baseCfg        config.RepoConfig
	baseValid      bool
	relCfg         config.RepoConfig
	relOwnT        map[string]bool
	relOwnC        map[string]bool
	relExtraInputs []string
	relPart        *treePartition
	dailyCfg       config.RepoConfig
	dailyPart      *treePartition
}

func newHeadDigestMatcher(probe gitprobe.ProbeResult, worktreeCfg config.RepoConfig, headUnowned []string) *headDigestMatcher {
	return &headDigestMatcher{
		probe:       probe,
		worktreeCfg: worktreeCfg,
		headUnowned: headUnowned,
	}
}

func (m *headDigestMatcher) init() bool {
	if m.ready {
		return m.ok
	}
	m.ready = true
	if m.probe.Unborn || len(m.probe.HeadOID) != 40 {
		return false
	}
	raw, err := resolveHeadConfigStrict(m.probe, m.worktreeCfg)
	if err != nil {
		return false
	}
	m.baseCfg, m.baseValid = resolveBaseConfigForDigest(m.probe, m.worktreeCfg, raw)
	m.relCfg, m.relOwnT, m.relOwnC = resolveSuiteConfig(raw, true)
	if raw.Verification.Release != nil {
		m.relExtraInputs = sortedUniqueStrings(raw.Verification.Release.ExtraInputs)
	}
	m.dailyCfg = raw
	m.ok = true
	return true
}

func (m *headDigestMatcher) releaseDigest(isRepo bool, modName string) (string, bool) {
	if !isRepo {
		if _, ok := m.relCfg.Modules[modName]; !ok {
			return "", false
		}
	}
	if m.relPart == nil {
		m.relPart = partitionTree(m.probe.H, m.relCfg, m.baseCfg, m.baseValid)
	}
	if isRepo {
		return computeRepoVerifyDigestWithExtras(m.relCfg, m.probe.H, m.relPart, nil, m.probe.H, m.relExtraInputs).Digest, true
	}
	return computeModuleDigest(modName, m.relCfg, m.baseCfg, m.baseValid, m.probe.H, m.relPart, nil, m.relOwnT[modName], m.relOwnC[modName]).Digest, true
}

func (m *headDigestMatcher) dailyDigest(isRepo bool, modName string) (string, bool) {
	if !isRepo {
		if _, ok := m.dailyCfg.Modules[modName]; !ok {
			return "", false
		}
	}
	if m.dailyPart == nil {
		m.dailyPart = partitionTree(m.probe.H, m.dailyCfg, m.baseCfg, m.baseValid)
	}
	if isRepo {
		return computeRepoVerifyDigestWithExtras(m.dailyCfg, m.probe.B, m.dailyPart, m.headUnowned, m.probe.H, nil).Digest, true
	}
	return computeModuleDigest(modName, m.dailyCfg, m.baseCfg, m.baseValid, m.probe.B, m.dailyPart, m.headUnowned).Digest, true
}

// preservePrev reports whether prevDig strictly outranks curDig:
// 2 = release HEAD suite digest, 1 = daily HEAD suite digest, 0 = dirty worktree / stale commit.
func (m *headDigestMatcher) preservePrev(isRepo bool, modName, prevDig, curDig string) bool {
	if prevDig == "" || prevDig == curDig || !m.init() {
		return false
	}
	if relDig, ok := m.releaseDigest(isRepo, modName); ok {
		if curDig == relDig {
			return false
		}
		if prevDig == relDig {
			return true
		}
	}
	dailyDig, ok := m.dailyDigest(isRepo, modName)
	return ok && curDig != dailyDig && prevDig == dailyDig
}

// shouldPreserveEvicted reports whether prev (about to be overwritten by curDig) must be
// retained in RerunFailures so an older fallback/support green cannot resurface.
// It reuses effective release coverage targets/min and isCacheHitWithTargets so hard failures
// and measured coverage shortfalls (including daily passes that miss the stricter release
// threshold) share one authoritative decision while looser passing measurements stay reusable.
func (m *headDigestMatcher) shouldPreserveEvicted(isRepo bool, modName string, prev ModuleCacheEntry, curDig string) (int, bool) {
	if prev.InputDigest == "" || prev.InputDigest == curDig {
		return 0, false
	}
	isHardFail := prev.Status == "failed" && !prev.CovOnlyLow
	isMeas := prev.Selection == "*" && (prev.Status == "passed" || (prev.Status == "failed" && prev.CovOnlyLow))
	if (!isHardFail && !isMeas) || !m.init() {
		return 0, false
	}
	if isHardFail {
		if relDig, ok := m.releaseDigest(isRepo, modName); ok && prev.InputDigest == relDig {
			return 2, true
		}
		if dailyDig, ok := m.dailyDigest(isRepo, modName); ok && prev.InputDigest == dailyDig {
			return 1, true
		}
		return 0, false
	}
	var (
		effMin     float64
		effTargets map[string]float64
	)
	if isRepo {
		if !repoHasCoverageSource(m.relCfg.Verification) {
			return 0, false
		}
		effMin = effectiveRepoCoverageMinForSuite(m.relCfg.Verification, m.relCfg.Modules, m.relOwnC, 0, false)
		effTargets = effectiveRepoCoverageTargets(m.relCfg.Verification, m.relCfg.Modules, m.relOwnC)
	} else {
		mod, ok := m.relCfg.Modules[modName]
		if !ok {
			return 0, false
		}
		effMin = moduleEffectiveCoverageMin(mod, m.relCfg.Verification, m.relOwnC[modName])
		effTargets = moduleEffectiveCoverageTargets(mod, m.relCfg.Verification, m.relOwnC[modName])
	}
	if effMin == 0 && len(effTargets) == 0 {
		return 0, false
	}
	if hit, _, _ := isCacheHitWithTargets(projectCrossTierEntry(prev, true), true, moduleDigest{Digest: prev.InputDigest}, effMin, effTargets, false, false); hit {
		return 0, false
	}
	if relDig, ok := m.releaseDigest(isRepo, modName); ok && prev.InputDigest == relDig {
		return 2, true
	}
	return 0, false
}

func recordCandidateFailure(c *VerifyCache, key string, rec RerunRecord, preservePrev func(prevDigest string) bool) {
	if rec.InputDigest == "" {
		return
	}
	if c.RerunFailures == nil {
		c.RerunFailures = make(map[string]RerunRecord)
	}
	prev, hasPrev := c.RerunFailures[key]
	if hasPrev && prev.InputDigest == rec.InputDigest {
		if isEntryNewer(ModuleCacheEntry{UpdatedAt: prev.UpdatedAt}, ModuleCacheEntry{UpdatedAt: rec.UpdatedAt}) {
			return
		}
		c.RerunFailures[key] = rec
		return
	}
	if !hasPrev || prev.InputDigest == "" || preservePrev == nil || !preservePrev(prev.InputDigest) {
		c.RerunFailures[key] = rec
	}
}

func updateRerunSlot(c *VerifyCache, key string, slot **ModuleCacheEntry, other **ModuleCacheEntry, curDig string, plan *moduleRerunPlan, mr *ModuleReport, nowStr string, preservePrev func(prevDigest string) bool) {
	rec := &RerunRecord{
		Status:      mr.Status,
		Strategy:    mr.RerunStrategy,
		InputDigest: curDig,
		Targets:     append([]FailedTest(nil), mr.RerunTargets...),
		LogPath:     mr.LogPath,
		UpdatedAt:   nowStr,
	}
	if mr.Status == "failed" {
		// Record the latest explicit failure independently of slot occupancy so selectCacheEntry
		// vetoes older passing entries for curDig. On digest conflict, preserve an existing entry
		// with higher candidate rank (release HEAD > daily HEAD > dirty worktree), still bounded
		// to at most 1 entry per target key.
		recordCandidateFailure(c, key, *rec, preservePrev)
		if *slot != nil {
			entry := **slot
			if curDig != "" && entry.InputDigest == curDig {
				// Same input: invalidate verdict and clear CovOnlyLow while preserving original LogPath.
				applyRerunFailure(&entry, plan, mr.FailedStep, rec, nowStr)
			} else {
				// Different input (or empty slot digest): keep historical verdict, UpdatedAt,
				// FailedStep, CovOnlyLow, and LogPath intact; record diagnostic LastRerun only.
				entry.LastRerun = rec
			}
			*slot = &entry
		} else {
			var entry ModuleCacheEntry
			entry.InputDigest = curDig
			applyRerunFailure(&entry, plan, mr.FailedStep, rec, nowStr)
			*slot = &entry
		}
		if *other != nil && curDig != "" && (*other).InputDigest == curDig {
			oCopy := **other
			applyRerunFailure(&oCopy, plan, mr.FailedStep, rec, nowStr)
			*other = &oCopy
		}
		return
	}
	if mr.Status == "passed" && *slot != nil {
		// Never promote Status to "passed" or alter InputDigest/CoveragePct/Selection or clear RerunFailures!
		entry := **slot
		entry.LastRerun = rec
		*slot = &entry
	}
}

func loadFallbackCaches(commonDir, primarySlug string, fallbackSlugs []string) ([]VerifyCache, error) {
	if len(fallbackSlugs) == 0 {
		return nil, nil
	}
	seen := map[string]struct{}{primarySlug: {}}
	var out []VerifyCache
	for _, s := range fallbackSlugs {
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		fc, exists, corrupted, err := readVerifyCache(commonDir, s)
		if err != nil {
			return nil, err
		}
		if exists && !corrupted {
			out = append(out, fc)
		}
	}
	return out, nil
}

func hasDeclaredReleaseConfig(cfg config.RepoConfig) bool {
	if cfg.Verification.Release != nil && !cfg.Verification.Release.IsEmpty() {
		return true
	}
	for _, m := range cfg.Modules {
		if m.Release != nil && !m.Release.IsEmpty() {
			return true
		}
	}
	return false
}

func peekCandidateConfig(opts Options) config.RepoConfig {
	cand := opts.Candidate
	if cand == "" {
		cand = CandidateWorktree
	}
	if cand == CandidateHead {
		if hc, err := resolveHeadConfigStrict(opts.Probe, opts.EffectiveConfig.Repo); err == nil {
			return hc
		}
	}
	return opts.EffectiveConfig.Repo
}

// resolveSuiteConfig computes the effective repository/module configuration AND per-module
// test/coverage ownership strictly for the active suite (daily vs release).
// When releaseMode == false, .Release fields are NEVER read.
// Plan, execution, and cache digest all share this exact single source of truth.
func resolveSuiteConfig(cfg config.RepoConfig, releaseMode bool) (eff config.RepoConfig, ownTest, ownCov map[string]bool) {
	if !releaseMode {
		return cfg, nil, nil
	}
	out := cfg
	rv := cfg.Verification
	rv.CoverageTargets = mergeCoverageTargets(rv.CoverageTargets, nil)
	rvHasRelTest := rv.Release != nil && strings.TrimSpace(rv.Release.TestCmd) != ""
	rvHasRelCovCmd := rv.Release != nil && strings.TrimSpace(rv.Release.CoverageCmd) != ""
	rvHasRelCovDeclared := rv.Release != nil && (len(rv.Release.CoverageTargets) > 0 || rv.Release.CoverageMin > 0)
	if rv.Release != nil {
		rr := rv.Release
		if rvHasRelTest {
			rv.TestCmd = rr.TestCmd
			if rvHasRelCovCmd {
				rv.CoverageCmd = rr.CoverageCmd
			} else {
				// Independent release test command replaces daily coverage_cmd unless release declares one.
				rv.CoverageCmd = ""
			}
			if rvHasRelCovDeclared {
				rv.CoverageTargets = mergeCoverageTargets(rr.CoverageTargets, nil)
				rv.CoverageMin = rr.CoverageMin
			} else {
				// Independent release test command with no declared release threshold has no coverage obligation.
				rv.CoverageTargets = nil
				rv.CoverageMin = 0
			}
		} else {
			if rvHasRelCovCmd {
				rv.CoverageCmd = rr.CoverageCmd
			}
			if rvHasRelCovDeclared {
				rv.CoverageTargets = mergeCoverageTargets(rr.CoverageTargets, nil)
				rv.CoverageMin = rr.CoverageMin
			}
		}
		if rr.ExternalState {
			rv.ExternalState = true
		}
	}

	rvHadTest := strings.TrimSpace(rv.TestCmd) != ""
	rvHadCov := strings.TrimSpace(rv.CoverageCmd) != ""
	ownTest = make(map[string]bool, len(cfg.Modules))
	ownCov = make(map[string]bool, len(cfg.Modules))
	modRelCovDeclared := make(map[string]bool, len(cfg.Modules))
	mods := make(map[string]config.ModuleConfig, len(cfg.Modules))
	allModsOwnTest := len(cfg.Modules) > 0
	allModsOwnCov := len(cfg.Modules) > 0

	for name, m := range cfg.Modules {
		mc := m
		mc.CoverageTargets = mergeCoverageTargets(m.CoverageTargets, nil)
		// Always preserve module release extra_inputs / external_state / parallel even under repo override.
		if m.Release != nil {
			if len(m.Release.ExtraInputs) > 0 {
				combined := append(append([]string(nil), mc.ExtraInputs...), m.Release.ExtraInputs...)
				mc.ExtraInputs = sortedUniqueStrings(combined)
			}
			if m.Release.ExternalState {
				mc.ExternalState = true
			}
			if m.Release.Parallel {
				mc.Parallel = true
			}
		}

		if rvHasRelTest {
			// Repo-level release test_cmd overrides all modules' test/coverage commands and thresholds.
			mc.TestCmd = ""
			mc.CoverageCmd = ""
			mc.CoverageTargets = nil
			mc.CoverageMin = 0
			allModsOwnTest = false
			allModsOwnCov = false
			mods[name] = mc
			continue
		}

		modRelTest := m.Release != nil && strings.TrimSpace(m.Release.TestCmd) != ""
		modRelCovCmd := m.Release != nil && strings.TrimSpace(m.Release.CoverageCmd) != ""
		hasModRelCov := m.Release != nil && (len(m.Release.CoverageTargets) > 0 || m.Release.CoverageMin > 0)
		modRelCovDeclared[name] = hasModRelCov

		if modRelTest {
			mc.TestCmd = m.Release.TestCmd
			ownTest[name] = true
		} else {
			allModsOwnTest = false
		}

		switch {
		case rvHasRelCovCmd:
			mc.CoverageCmd = ""
			if rvHasRelCovDeclared {
				mc.CoverageTargets = nil
				mc.CoverageMin = 0
			} else if hasModRelCov {
				mc.CoverageTargets = mergeCoverageTargets(m.Release.CoverageTargets, nil)
				mc.CoverageMin = m.Release.CoverageMin
			}
			allModsOwnCov = false
		case modRelCovCmd:
			mc.CoverageCmd = m.Release.CoverageCmd
			ownCov[name] = true
			if hasModRelCov {
				mc.CoverageTargets = mergeCoverageTargets(m.Release.CoverageTargets, nil)
				mc.CoverageMin = m.Release.CoverageMin
			} else if modRelTest {
				mc.CoverageTargets = nil
				mc.CoverageMin = 0
			}
		case hasModRelCov:
			if modRelTest {
				mc.CoverageCmd = ""
			}
			mc.CoverageTargets = mergeCoverageTargets(m.Release.CoverageTargets, nil)
			mc.CoverageMin = m.Release.CoverageMin
			ownCov[name] = true
		case modRelTest:
			// Independent module release test with no declared release coverage has no coverage obligation.
			mc.CoverageCmd = ""
			mc.CoverageTargets = nil
			mc.CoverageMin = 0
			ownCov[name] = true
		default:
			allModsOwnCov = false
		}

		mods[name] = mc
	}

	if !rvHasRelTest && allModsOwnTest {
		rv.TestCmd = ""
	}
	if !rvHasRelCovCmd && allModsOwnCov {
		rv.CoverageCmd = ""
	}
	// If all modules replaced repo-level daily smoke/coverage commands and top-level release
	// did not declare its own threshold, clear replaced daily repo thresholds so lint/build
	// only repo_verification does not inherit a dead smoke threshold.
	rvClearedCmd := (rvHadTest && strings.TrimSpace(rv.TestCmd) == "") || (rvHadCov && strings.TrimSpace(rv.CoverageCmd) == "")
	if rvClearedCmd && !rvHasRelCovDeclared && !repoHasCoverageSource(rv) {
		rv.CoverageTargets = nil
		rv.CoverageMin = 0
	}
	// Propagate top-level thresholds by actual coverage source ownership (not command presence):
	// - Explicit top-level release thresholds apply to any module without its own explicit release
	//   threshold whenever repo-level coverage does not cover that module.
	// - Unreplaced daily top-level thresholds (without repo coverage source) apply only to modules
	//   that did not replace their suite with independent release commands.
	if !rvHasRelTest && !rvHasRelCovCmd && (len(rv.CoverageTargets) > 0 || rv.CoverageMin > 0) {
		hasRepoCov := repoHasCoverageSource(rv)
		for name, mc := range mods {
			if rvHasRelCovDeclared {
				if hasRepoCov && !ownCov[name] {
					continue
				}
				if modRelCovDeclared[name] {
					// Per-key inheritance within the same release suite: module overrides same key,
					// while distinct explicit top-level release metrics and scalar min are preserved.
					merged := mergeCoverageTargets(mc.CoverageTargets, nil)
					for k, v := range rv.CoverageTargets {
						if _, exists := merged[k]; !exists && v >= 0 {
							if merged == nil {
								merged = make(map[string]float64, len(rv.CoverageTargets))
							}
							merged[k] = v
						}
					}
					mc.CoverageTargets = merged
					if mc.CoverageMin == 0 && rv.CoverageMin > 0 {
						mc.CoverageMin = rv.CoverageMin
					}
				} else {
					mc.CoverageTargets = mergeCoverageTargets(rv.CoverageTargets, nil)
					mc.CoverageMin = rv.CoverageMin
				}
			} else {
				if hasRepoCov || ownCov[name] || ownTest[name] {
					continue
				}
				mc.CoverageTargets = mergeCoverageTargets(mc.CoverageTargets, rv.CoverageTargets)
				if rv.CoverageMin > mc.CoverageMin {
					mc.CoverageMin = rv.CoverageMin
				}
			}
			mods[name] = mc
		}
		if rvHasRelCovDeclared && !hasRepoCov && len(mods) > 0 {
			rv.CoverageTargets = nil
			rv.CoverageMin = 0
		}
	}

	out.Verification = rv
	if len(cfg.Modules) > 0 {
		out.Modules = mods
	}
	return out, ownTest, ownCov
}

func moduleUsesRepoTest(rv config.RepoVerification, ownTest map[string]bool, modName string) bool {
	return strings.TrimSpace(rv.TestCmd) != "" && !ownTest[modName]
}

func filterRepoTestTargets(targets []string, ownTest map[string]bool) []string {
	if len(ownTest) == 0 {
		return targets
	}
	out := make([]string, 0, len(targets))
	for _, name := range targets {
		if !ownTest[name] {
			out = append(out, name)
		}
	}
	return out
}

func repoHasCoverageSource(rv config.RepoVerification) bool {
	return strings.TrimSpace(rv.CoverageCmd) != "" || cmdReferencesCoverageOut(rv.TestCmd)
}

func moduleHasCoverageSource(m config.ModuleConfig) bool {
	return strings.TrimSpace(m.CoverageCmd) != "" || cmdReferencesCoverageOut(m.TestCmd)
}

func effectiveRepoCoverageTargets(rv config.RepoVerification, mods map[string]config.ModuleConfig, ownCov map[string]bool) map[string]float64 {
	out := mergeCoverageTargets(rv.CoverageTargets, nil)
	if repoHasCoverageSource(rv) {
		for name, m := range mods {
			if ownCov[name] {
				continue
			}
			out = mergeCoverageTargets(out, m.CoverageTargets)
		}
	}
	return out
}

func moduleEffectiveCoverageTargets(m config.ModuleConfig, rv config.RepoVerification, ownCov bool) map[string]float64 {
	if !ownCov && repoHasCoverageSource(rv) {
		return nil
	}
	return mergeCoverageTargets(m.CoverageTargets, nil)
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
		rawCandCfg config.RepoConfig
		candTree   gitprobe.TreeView
		candScope  scope.VerifyScope
		headCfg    config.RepoConfig
	)
	if cand == CandidateHead {
		hc, err := resolveHeadConfigStrict(opts.Probe, opts.EffectiveConfig.Repo)
		if err != nil {
			return resolvedContext{}, err
		}
		headCfg = hc
		rawCandCfg = hc
		candTree = opts.Probe.H
		candScope = proj.Head.Verify
	} else {
		rawCandCfg = opts.EffectiveConfig.Repo
		candTree = opts.Probe.W
		candScope = proj.Worktree.Verify
	}
	baseCfg, baseValid := resolveBaseConfigForDigest(opts.Probe, opts.EffectiveConfig.Repo, headCfg)
	candCfg, modOwnTest, modOwnCov := resolveSuiteConfig(rawCandCfg, opts.Release)

	var (
		manualItems     []string
		repoExtraInputs []string
	)
	if opts.Release && rawCandCfg.Verification.Release != nil {
		manualItems = sortedUniqueStrings(rawCandCfg.Verification.Release.Manual)
		repoExtraInputs = sortedUniqueStrings(rawCandCfg.Verification.Release.ExtraInputs)
	}
	// In --release mode, compute InputDigest purely from the candidate snapshot so identical
	// release/support commits share cache regardless of --against base or deleted tombstones.
	digestBaseTree := opts.Probe.B
	digestUnowned := candScope.UnownedPaths
	if opts.Release {
		digestBaseTree = candTree
		digestUnowned = nil
	}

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
		candidate:       cand,
		releaseMode:     opts.Release,
		candCfg:         candCfg,
		modOwnTest:      modOwnTest,
		modOwnCov:       modOwnCov,
		manualItems:     manualItems,
		repoExtraInputs: repoExtraInputs,
		candTree:        candTree,
		digestBaseTree:  digestBaseTree,
		digestUnowned:   digestUnowned,
		candScope:       candScope,
		baseCfg:         baseCfg,
		baseValid:       baseValid,
		proj:            proj,
		slug:            deriveVerifySlug(opts.Probe),
		warnings:        warnings,
		now:             nowFn,
		runner:          runner,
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

func moduleEffectiveCommands(m config.ModuleConfig, rv config.RepoVerification, ownTest, ownCov bool) (lint, build, test, cov string) {
	if strings.TrimSpace(rv.LintCmd) == "" {
		lint = m.LintCmd
	}
	if strings.TrimSpace(rv.BuildCmd) == "" {
		build = m.BuildCmd
	}
	if ownTest || strings.TrimSpace(rv.TestCmd) == "" {
		test = m.TestCmd
	}
	if ownCov || strings.TrimSpace(rv.CoverageCmd) == "" {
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

func moduleHasRunnableCommandsWithRepo(m config.ModuleConfig, rv config.RepoVerification, ownTest, ownCov bool) bool {
	lint, build, test, cov := moduleEffectiveCommands(m, rv, ownTest, ownCov)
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

func moduleEffectiveCoverageMin(m config.ModuleConfig, rv config.RepoVerification, ownCov bool) float64 {
	if !ownCov && repoHasCoverageSource(rv) {
		return 0
	}
	return m.CoverageMin
}

func effectiveRepoCoverageMin(rv config.RepoVerification, mods map[string]config.ModuleConfig, cliMin float64, hasCLI bool) float64 {
	return effectiveRepoCoverageMinForSuite(rv, mods, nil, cliMin, hasCLI)
}

func effectiveRepoCoverageMinForSuite(rv config.RepoVerification, mods map[string]config.ModuleConfig, ownCov map[string]bool, cliMin float64, hasCLI bool) float64 {
	hasRepoCov := repoHasCoverageSource(rv)
	if !hasRepoCov && rv.CoverageMin == 0 {
		return 0
	}
	min := effectiveCoverageMin(rv.CoverageMin, cliMin, hasCLI)
	if hasRepoCov {
		for name, m := range mods {
			if ownCov[name] {
				continue
			}
			if m.CoverageMin > min {
				min = m.CoverageMin
			}
		}
	}
	return min
}

func repoExternalState(rv config.RepoVerification, mods map[string]config.ModuleConfig) bool {
	if rv.ExternalState {
		return true
	}
	for _, m := range mods {
		if m.ExternalState {
			return true
		}
	}
	return false
}

func collectRepoRequiredByMod(req map[string][]string, targets []string) map[string][]string {
	if len(req) == 0 {
		return nil
	}
	out := make(map[string][]string)
	for _, m := range targets {
		if len(req[m]) > 0 {
			cp := append([]string(nil), req[m]...)
			sort.Strings(cp)
			out[m] = cp
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func collectRepoRequiredTestKeys(req map[string][]string, targets []string) []string {
	byMod := collectRepoRequiredByMod(req, targets)
	if len(byMod) == 0 {
		return nil
	}
	var keys []string
	for m, tests := range byMod {
		for _, t := range tests {
			keys = append(keys, repoRecordedTestKey(m, t))
		}
	}
	sort.Strings(keys)
	return keys
}

func prepareVerifyTmpDir(prefix string) (dir, junitOut, covOut string, cleanup func(), err error) {
	dir, err = os.MkdirTemp("", prefix)
	if err != nil {
		return "", "", "", func() {}, err
	}
	return dir, filepath.Join(dir, "junit.xml"), filepath.Join(dir, "coverage.out"), func() { _ = os.RemoveAll(dir) }, nil
}

func stepEnvForPhase(phase, junitOut, covOut string, testWritesCov ...bool) []string {
	injectTestCov := len(testWritesCov) > 0 && testWritesCov[0]
	switch phase {
	case "test":
		if injectTestCov {
			return []string{"MDF_JUNIT_XML=" + junitOut, "MDF_COVERAGE_OUT=" + covOut, "MDF_RERUN_TESTS", "MDF_REPORT_DIR"}
		}
		return []string{"MDF_JUNIT_XML=" + junitOut, "MDF_COVERAGE_OUT", "MDF_RERUN_TESTS", "MDF_REPORT_DIR"}
	case "coverage":
		return []string{"MDF_COVERAGE_OUT=" + covOut, "MDF_JUNIT_XML", "MDF_RERUN_TESTS", "MDF_REPORT_DIR"}
	default:
		return []string{"MDF_COVERAGE_OUT", "MDF_JUNIT_XML", "MDF_RERUN_TESTS", "MDF_REPORT_DIR"}
	}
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
	hasRepoCov := repoHasCoverageSource(rv)
	targetSet := make(map[string]struct{}, len(targets))
	var runnable []string
	for _, name := range targets {
		targetSet[name] = struct{}{}
		if moduleHasRunnableCommandsWithRepo(mods[name], rv, rc.modOwnTest[name], rc.modOwnCov[name]) {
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
		if moduleHasRunnableCommandsWithRepo(mod, rv, rc.modOwnTest[name], rc.modOwnCov[name]) {
			continue
		}
		if (!hasRepoCov || rc.modOwnCov[name]) && (effectiveCoverageMin(mod.CoverageMin, opts.CoverageMin, opts.HasCoverageMin) > 0 || len(mod.CoverageTargets) > 0) {
			uncovered = append(uncovered, name)
			continue
		}
		if !moduleUsesRepoTest(rv, rc.modOwnTest, name) && len(opts.RequiredTests[name]) > 0 {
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
		ReleaseMode:        rc.releaseMode,
		NarrowDiagnostic:   narrow,
		SuiteComplete:      !narrow,
		FullVerifyRequired: narrow,
		ConservativeAll:    !opts.Full && !narrow && rc.candScope.ConservativeAll,
		UnownedPaths:       rc.candScope.UnownedPaths,
		DirectModules:      rc.candScope.DirectModules,
		Warnings:           append([]string(nil), rc.warnings...),
	}
	loader := verifyCacheLoader{commonDir: opts.Repo.CommonDir, slug: rc.slug, fallbackSlugs: opts.FallbackSlugs}
	if rc.releaseMode && len(rc.manualItems) > 0 {
		if err := loader.load(); err != nil {
			return Report{}, err
		}
		rep.ReleaseManual = buildReleaseManualReport(opts.Probe.HeadOID, rc.manualItems, rc.candTree, loader.cache, loader.fallbacks)
	}
	switch {
	case narrow:
		rep.ExpansionReason = "explicit_modules"
	case rc.releaseMode:
		rep.ExpansionReason = "release"
	case opts.Full:
		rep.ExpansionReason = "full"
	case rc.candScope.ConservativeAll:
		rep.ExpansionReason = "conservative_unowned_or_config"
	default:
		rep.ExpansionReason = "scoped"
	}

	// Iron Rule 1 & 3: Empty scope -> 0ms silent pass, zero subprocesses, zero store touch.
	if !narrow && !hasRequiredTests(opts.RequiredTests) && ((!opts.Full && rc.candScope.EmptyScope) || (opts.Full && isFullTreeEmpty(rc.candTree, rc.candCfg, rc.releaseMode, rc.manualItems))) {
		rep.OK = true
		rep.EmptyScope = true
		return rep, nil
	}

	targets := selectTargetModules(opts, rc)
	rep.RequiredModules = targets
	rv := rc.candCfg.Verification
	repoActive := rv.HasCommands()
	hasRepoTest := strings.TrimSpace(rv.TestCmd) != ""
	hasRepoCov := repoHasCoverageSource(rv)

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

	if err := loader.load(); err != nil {
		return Report{}, err
	}
	cache, fallbackCaches := loader.cache, loader.fallbacks

	part := partitionTree(rc.candTree, rc.candCfg, rc.baseCfg, rc.baseValid)
	levels := computeTopoLevels(rc.candCfg.Modules)

	var (
		repoDig        moduleDigest
		repoRep        *ModuleReport
		repoPending    bool
		effRepoMin     float64
		effRepoTargets map[string]float64
		repoReqByMod   map[string][]string
	)
	if repoActive {
		repoDig = computeRepoVerifyDigestWithExtras(rc.candCfg, rc.digestBaseTree, part, rc.digestUnowned, rc.candTree, rc.repoExtraInputs)
		effRepoMin = effectiveRepoCoverageMinForSuite(rv, rc.candCfg.Modules, rc.modOwnCov, opts.CoverageMin, opts.HasCoverageMin)
		effRepoTargets = effectiveRepoCoverageTargets(rv, rc.candCfg.Modules, rc.modOwnCov)
		repoEntry, repoExists := selectCacheEntryWithFallbacks(cache, fallbackCaches, rc.releaseMode, true, "", repoDig)
		repoExt := repoExternalState(rv, rc.candCfg.Modules)
		forceRepoExt := repoExt && opts.FreshExternalDigests[repoCacheKey] != repoDig.Digest
		var repoReqKeys []string
		if hasRepoTest {
			repoReqTargets := filterRepoTestTargets(targets, rc.modOwnTest)
			repoReqByMod = collectRepoRequiredByMod(opts.RequiredTests, repoReqTargets)
			repoReqKeys = collectRepoRequiredTestKeys(opts.RequiredTests, repoReqTargets)
		}
		hit, missReason, covIssues := isCacheHitWithTargets(repoEntry, repoExists, repoDig, effRepoMin, effRepoTargets, opts.NoCache, forceRepoExt, repoReqKeys...)
		rr := ModuleReport{
			Name:                     "repo_verification",
			Path:                     ".",
			InputDigest:              repoDig.Digest,
			EffectiveCoverageMin:     effRepoMin,
			EffectiveCoverageTargets: effRepoTargets,
			CacheHit:                 hit,
			CacheMissReason:          missReason,
			UnmetCoverage:            covIssues,
		}
		if hit {
			rr.Status = "cached"
			rr.HasCoverage = repoEntry.HasCoverage
			rr.CoveragePct = repoEntry.CoveragePct
			rr.CoverageFormat = repoEntry.CoverageFormat
			rr.CoverageMetrics = repoEntry.CoverageMetrics
			rr.CoverageCounts = repoEntry.CoverageCounts
		} else {
			rr.Status = "planned"
			repoPending = true
		}
		repoRep = &rr
		rep.RepoVerification = repoRep
	}

	digests := make(map[string]moduleDigest, len(targets))
	effMins := make(map[string]float64, len(targets))
	effTargetsMap := make(map[string]map[string]float64, len(targets))
	modReports := make(map[string]*ModuleReport, len(targets))
	var pending []string

	for _, name := range targets {
		mod := rc.candCfg.Modules[name]
		dig := computeModuleDigest(name, rc.candCfg, rc.baseCfg, rc.baseValid, rc.digestBaseTree, part, rc.digestUnowned, rc.modOwnTest[name], rc.modOwnCov[name])
		digests[name] = dig
		modBaseMin := moduleEffectiveCoverageMin(mod, rv, rc.modOwnCov[name])
		effMin := 0.0
		if modBaseMin > 0 || ((!hasRepoCov || rc.modOwnCov[name]) && opts.HasCoverageMin) {
			effMin = effectiveCoverageMin(modBaseMin, opts.CoverageMin, opts.HasCoverageMin)
		}
		effMins[name] = effMin
		effTargets := moduleEffectiveCoverageTargets(mod, rv, rc.modOwnCov[name])
		effTargetsMap[name] = effTargets

		if _, isUncov := uncoveredSet[name]; isUncov {
			modReports[name] = &ModuleReport{
				Name:                     name,
				Path:                     mod.Path,
				Status:                   "failed",
				Level:                    levels[name],
				Parallel:                 mod.Parallel,
				InputDigest:              dig.Digest,
				EffectiveCoverageMin:     effMin,
				EffectiveCoverageTargets: effTargets,
				CacheHit:                 false,
				CacheMissReason:          "no_runnable_verify_commands",
				Reason:                   "no_runnable_verify_commands",
			}
			continue
		}
		if coverers, isCovered := coveredBy[name]; isCovered {
			modReports[name] = &ModuleReport{
				Name:                     name,
				Path:                     mod.Path,
				Status:                   "covered",
				Level:                    levels[name],
				Parallel:                 mod.Parallel,
				InputDigest:              dig.Digest,
				EffectiveCoverageMin:     effMin,
				EffectiveCoverageTargets: effTargets,
				Reason:                   "covered_by:" + strings.Join(coverers, ","),
			}
			continue
		}

		entry, exists := selectCacheEntryWithFallbacks(cache, fallbackCaches, rc.releaseMode, false, name, dig)
		modReq := opts.RequiredTests[name]
		if moduleUsesRepoTest(rv, rc.modOwnTest, name) {
			modReq = nil
		}
		forceModExt := mod.ExternalState && opts.FreshExternalDigests[name] != dig.Digest
		hit, missReason, covIssues := isCacheHitWithTargets(entry, exists, dig, effMin, effTargets, opts.NoCache, forceModExt, modReq...)
		mr := &ModuleReport{
			Name:                     name,
			Path:                     mod.Path,
			Level:                    levels[name],
			Parallel:                 mod.Parallel,
			InputDigest:              dig.Digest,
			EffectiveCoverageMin:     effMin,
			EffectiveCoverageTargets: effTargets,
			CacheHit:                 hit,
			CacheMissReason:          missReason,
			UnmetCoverage:            covIssues,
		}
		if hit {
			mr.Status = "cached"
			mr.HasCoverage = entry.HasCoverage
			mr.CoveragePct = entry.CoveragePct
			mr.CoverageFormat = entry.CoverageFormat
			mr.CoverageMetrics = entry.CoverageMetrics
			mr.CoverageCounts = entry.CoverageCounts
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
		wEffCfg, wOwnTest, wOwnCov := resolveSuiteConfig(opts.EffectiveConfig.Repo, rc.releaseMode)
		wPart := partitionTree(opts.Probe.W, wEffCfg, rc.baseCfg, rc.baseValid)
		wBaseTree := opts.Probe.B
		wUnowned := rc.proj.Worktree.Verify.UnownedPaths
		if rc.releaseMode {
			wBaseTree = opts.Probe.W
			wUnowned = nil
		}
		var divergedMods []string
		if repoPending {
			wRepoDig := computeRepoVerifyDigestWithExtras(wEffCfg, wBaseTree, wPart, wUnowned, opts.Probe.W, rc.repoExtraInputs)
			if wRepoDig.Digest != repoDig.Digest || wRepoDig.SubmoduleDirty != repoDig.SubmoduleDirty {
				divergedMods = append(divergedMods, "repo_verification")
				repoRep.Status = "failed"
				repoRep.Reason = "worktree_diverged_from_head"
			}
		}
		for _, name := range pending {
			_, inW := wEffCfg.Modules[name]
			diverged := !inW
			if inW {
				wDig := computeModuleDigest(name, wEffCfg, rc.baseCfg, rc.baseValid, wBaseTree, wPart, wUnowned, wOwnTest[name], wOwnCov[name])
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
	var warnMu sync.Mutex
	addWarn := func(w string) {
		warnMu.Lock()
		rep.Warnings = append(rep.Warnings, w)
		warnMu.Unlock()
	}
	recordStepFailureOutput := func(targetName string, sr *StepResult, stdout, stderr []byte) {
		recordFailureOutputWithWarn(opts.PersistFailureLogs, opts.FailureLogDir, opts.Repo.Root, targetName, sr, stdout, stderr, addWarn)
	}

	type stepDef struct {
		name          string
		cmd           string
		env           []string
		testWritesCov bool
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
	runSingleStep := func(sCtx context.Context, modName string, st stepDef, junitOutPath, covOutPath string, modReq []string, repoReq map[string][]string) stepExecResult {
		hasReq := len(modReq) > 0 || len(repoReq) > 0
		spec := CommandSpec{
			Dir:      opts.Repo.Root,
			ShellCmd: st.cmd,
			Env:      st.env,
		}
		collectGoJSON := false
		if st.name == "test" {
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
		res, runErr, timedOut, cancelled := runWithOptionalTimeout(sCtx, opts.Timeout, rc.runner, spec)
		if cancelled {
			return stepExecResult{cancelled: true}
		}
		var summary goTestJSONSummary
		var jErr error
		if st.name == "test" && collectGoJSON {
			summary = newGoTestJSONSummary()
			jErr = mergeGoTestJSONEvents(&summary, res.Stdout)
		}
		var insp junitInspection
		if st.name == "test" && junitOutPath != "" {
			insp = inspectJUnitReport(opts.Repo.Root, junitOutPath)
		}
		var recordedTests map[string]string
		if st.name == "test" && hasReq {
			goModPath := readGoModulePath(opts.Repo.Root)
			switch {
			case len(repoReq) > 0 && collectGoJSON:
				recordedTests = extractRepoRecordedTestsFromGoJSON(repoReq, summary, jErr, goModPath, rc.candCfg.Modules)
			case len(repoReq) > 0 && insp.Valid:
				recordedTests = extractRepoRecordedTestsFromParsedJUnit(repoReq, insp.Parsed, goModPath, rc.candCfg.Modules, opts.Repo.Root)
			case len(repoReq) > 0:
				recordedTests = make(map[string]string)
				for m, tests := range repoReq {
					for _, t := range tests {
						recordedTests[repoRecordedTestKey(m, t)] = "missing"
					}
				}
			case collectGoJSON:
				recordedTests = extractRecordedTestsFromGoJSON(modReq, summary, jErr, goModPath, modName, rc.candCfg.Modules)
			case insp.Valid:
				recordedTests = extractRecordedTestsFromParsedJUnit(modReq, insp.Parsed, goModPath, modName, rc.candCfg.Modules, opts.Repo.Root)
			default:
				recordedTests = make(map[string]string, len(modReq))
				for _, t := range modReq {
					recordedTests[t] = "missing"
				}
			}
		}
		effStdout := res.Stdout
		if st.name == "test" && collectGoJSON && summary.ReadableOut.Len() > 0 {
			effStdout = summary.ReadableOut.Bytes()
		}
		sr := StepResult{
			Name:       st.name,
			Command:    st.cmd,
			ExitCode:   res.ExitCode,
			DurationMs: res.DurationMs,
		}
		if timedOut || runErr != nil || res.ExitCode != 0 {
			sr.Status = "failed"
			reason := st.name + "_failed"
			if timedOut {
				sr.ExitCode = -1
				reason = "command_timeout"
			}
			recordStepFailureOutput(modName, &sr, effStdout, res.Stderr)
			out := stepExecResult{
				sr:            sr,
				failed:        true,
				reason:        reason,
				recordedTests: recordedTests,
			}
			if st.name == "test" {
				switch {
				case timedOut:
					out.suiteErr = true
				case insp.Valid && insp.HasExplicitFailure:
					out.failedTests, out.suiteErr = insp.FailedTests, insp.SuiteError
				case collectGoJSON && jErr == nil:
					out.failedTests, out.suiteErr = extractFailedTestsFromGoJSON(summary)
				default:
					out.suiteErr = true
				}
			}
			return out
		}
		if st.name == "test" && insp.HasExplicitFailure {
			sr.Status = "failed"
			recordStepFailureOutput(modName, &sr, effStdout, res.Stderr)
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
			recordStepFailureOutput(modName, &sr, effStdout, res.Stderr)
			var fTests []FailedTest
			suiteErr := true
			if jErr == nil {
				fTests, suiteErr = extractFailedTestsFromGoJSON(summary)
			}
			return stepExecResult{
				sr:            sr,
				failed:        true,
				reason:        "test_failed",
				recordedTests: recordedTests,
				failedTests:   fTests,
				suiteErr:      suiteErr,
			}
		}
		sr.Status = "passed"
		out := stepExecResult{sr: sr, recordedTests: recordedTests}
		if st.name == "coverage" && covOutPath != "" {
			out.covRes = extractModuleCoverage(covOutPath, res.Stdout)
		} else if st.name == "test" && st.testWritesCov && covOutPath != "" {
			// Single-runner reuse: read ONLY the isolated MDF_COVERAGE_OUT file (never stdout).
			out.covRes = extractModuleCoverage(covOutPath, nil, true)
		}
		return out
	}

	buildStepDefs := func(lintCmd, buildCmd, testCmd, covCmd, junitOutPath, covOutPath string) []stepDef {
		hasDedicatedCov := strings.TrimSpace(covCmd) != ""
		testWritesCov := !hasDedicatedCov && cmdReferencesCoverageOut(testCmd)
		var steps []stepDef
		for _, p := range []struct {
			name string
			cmd  string
		}{
			{"lint", lintCmd},
			{"build", buildCmd},
			{"test", testCmd},
			{"coverage", covCmd},
		} {
			if strings.TrimSpace(p.cmd) != "" {
				wCov := p.name == "test" && testWritesCov
				steps = append(steps, stepDef{
					name:          p.name,
					cmd:           p.cmd,
					env:           stepEnvForPhase(p.name, junitOutPath, covOutPath, wCov),
					testWritesCov: wCov,
				})
			}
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

	finalizeOutcome := func(oc *execOutcome, hasCovSource bool, effMin float64, effTargets map[string]float64, preErr error, watched []string, cancelled bool) {
		if cancelled {
			oc.report.Status = "not_run"
			oc.report.Reason = "fail_fast_aborted"
			return
		}
		if oc.report.Status != "failed" {
			oc.report.UnmetCoverage = nil
			covRes := coverageResult{
				HasCoverage: oc.report.HasCoverage,
				Pct:         oc.report.CoveragePct,
				Format:      oc.report.CoverageFormat,
				Metrics:     oc.report.CoverageMetrics,
				Counts:      oc.report.CoverageCounts,
			}
			if step, reason, issues := evaluateCoverageTargets(hasCovSource, covRes, effMin, effTargets); reason != "" {
				oc.report.Status = "failed"
				oc.report.FailedStep = step
				oc.report.Reason = reason
				oc.report.UnmetCoverage = issues
			} else {
				oc.report.Status = "passed"
			}
		}
		oc.postSnap, oc.snapErr = captureDiskSnap(opts.Repo.Root, watched)
		if preErr != nil {
			oc.snapErr = preErr
		}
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
		_, junitOutPath, covOutPath, cleanup, tmpErr := prepareVerifyTmpDir("mdf-verify-" + sanitizeSlug(name) + "-*")
		if tmpErr != nil {
			mr.Status = "failed"
			mr.Reason = "temp_dir_error"
			return execOutcome{report: mr}
		}
		defer cleanup()

		oc := execOutcome{report: mr, preSnap: preSnap}
		steps := buildStepDefs(mod.LintCmd, mod.BuildCmd, mod.TestCmd, mod.CoverageCmd, junitOutPath, covOutPath)
		failed := false
		cancelled := false

		for _, st := range steps {
			if failed {
				oc.report.Steps = append(oc.report.Steps, StepResult{Name: st.name, Command: st.cmd, Status: "not_run"})
				continue
			}
			if mCtx.Err() != nil {
				cancelled = true
				break
			}
			oc.dispatched++
			oc.report.Dispatched = true
			srOut := runSingleStep(mCtx, name, st, junitOutPath, covOutPath, opts.RequiredTests[name], nil)
			if srOut.cancelled {
				cancelled = true
				break
			}
			if len(srOut.recordedTests) > 0 {
				oc.recordedTests = srOut.recordedTests
			}
			oc.report.Steps = append(oc.report.Steps, srOut.sr)
			if srOut.failed {
				oc.report.Status = "failed"
				oc.report.FailedStep = st.name
				oc.report.Reason = srOut.reason
				oc.report.LogPath = srOut.sr.LogPath
				failed = true
				if st.name == "test" {
					oc.failedTests = srOut.failedTests
					oc.suiteError = srOut.suiteErr
					oc.report.FailedTestCount = len(srOut.failedTests)
				}
				continue
			}
			if st.name == "coverage" || (st.name == "test" && st.testWritesCov) {
				oc.report.HasCoverage = srOut.covRes.HasCoverage
				oc.report.CoveragePct = srOut.covRes.Pct
				oc.report.CoverageFormat = srOut.covRes.Format
				oc.report.CoverageMetrics = srOut.covRes.Metrics
				oc.report.CoverageCounts = srOut.covRes.Counts
			}
		}

		finalizeOutcome(&oc, moduleHasCoverageSource(mod), effMin, effTargetsMap[name], preErr, dig.WatchedPaths, cancelled)
		return oc
	}

	var outcomes map[string]execOutcome
	var repoOutcome *execOutcome
	if repoActive {
		// Phased execution (lint -> build -> test -> coverage): repo-overridden steps execute
		// once globally while non-overridden module steps execute in topological waves.
		outcomes = make(map[string]execOutcome, len(pending))
		type tmpPaths struct {
			junit string
			cov   string
		}
		modTmps := make(map[string]tmpPaths, len(pending))
		modFailed := make(map[string]bool, len(pending))
		modCancelled := make(map[string]bool, len(pending))
		modPreErr := make(map[string]error, len(pending))
		phaseFailed := false

		for _, name := range pending {
			preSnap, preErr := captureDiskSnap(opts.Repo.Root, digests[name].WatchedPaths)
			oc := execOutcome{report: *modReports[name], preSnap: preSnap}
			modPreErr[name] = preErr
			_, jOut, cOut, cleanup, tErr := prepareVerifyTmpDir("mdf-verify-" + sanitizeSlug(name) + "-*")
			if tErr != nil {
				oc.report.Status = "failed"
				oc.report.Reason = "temp_dir_error"
				modFailed[name] = true
				phaseFailed = true
			} else {
				defer cleanup()
				modTmps[name] = tmpPaths{junit: jOut, cov: cOut}
			}
			outcomes[name] = oc
		}

		var (
			repoTmp    tmpPaths
			repoPreErr error
			repoFailed bool
			repoCancel bool
		)
		if repoPending {
			repoPre, rPreErr := captureDiskSnap(opts.Repo.Root, repoDig.WatchedPaths)
			repoPreErr = rPreErr
			ro := execOutcome{report: *repoRep, preSnap: repoPre}
			_, jOut, cOut, cleanup, tErr := prepareVerifyTmpDir("mdf-verify-repo-*")
			if tErr != nil {
				ro.report.Status = "failed"
				ro.report.Reason = "temp_dir_error"
				repoFailed = true
				phaseFailed = true
			} else {
				defer cleanup()
				repoTmp = tmpPaths{junit: jOut, cov: cOut}
			}
			repoOutcome = &ro
		}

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

		for _, ph := range phases {
			runRepoStep := strings.TrimSpace(ph.repoCmd) != ""
			if runRepoStep && repoPending {
				if repoFailed {
					repoOutcome.report.Steps = append(repoOutcome.report.Steps, StepResult{Name: ph.name, Command: ph.repoCmd, Status: "not_run"})
				} else if (failFast && phaseFailed) || ctx.Err() != nil {
					repoCancel = true
				} else {
					repoTestWritesCov := ph.name == "test" && strings.TrimSpace(rv.CoverageCmd) == "" && cmdReferencesCoverageOut(ph.repoCmd)
					st := stepDef{name: ph.name, cmd: ph.repoCmd, env: stepEnvForPhase(ph.name, repoTmp.junit, repoTmp.cov, repoTestWritesCov), testWritesCov: repoTestWritesCov}
					var rReq map[string][]string
					if ph.name == "test" {
						rReq = repoReqByMod
					}
					repoOutcome.dispatched++
					repoOutcome.report.Dispatched = true
					srOut := runSingleStep(ctx, "", st, repoTmp.junit, repoTmp.cov, nil, rReq)
					if srOut.cancelled {
						repoCancel = true
					} else {
						if len(srOut.recordedTests) > 0 {
							repoOutcome.recordedTests = srOut.recordedTests
						}
						repoOutcome.report.Steps = append(repoOutcome.report.Steps, srOut.sr)
						if srOut.failed {
							repoOutcome.report.Status = "failed"
							repoOutcome.report.FailedStep = ph.name
							repoOutcome.report.Reason = srOut.reason
							repoOutcome.report.LogPath = srOut.sr.LogPath
							repoFailed = true
							phaseFailed = true
							if ph.name == "test" {
								repoOutcome.failedTests = srOut.failedTests
								repoOutcome.suiteError = srOut.suiteErr
								repoOutcome.report.FailedTestCount = len(srOut.failedTests)
							}
						} else if ph.name == "coverage" || repoTestWritesCov {
							repoOutcome.report.HasCoverage = srOut.covRes.HasCoverage
							repoOutcome.report.CoveragePct = srOut.covRes.Pct
							repoOutcome.report.CoverageFormat = srOut.covRes.Format
							repoOutcome.report.CoverageMetrics = srOut.covRes.Metrics
							repoOutcome.report.CoverageCounts = srOut.covRes.Counts
						}
					}
				}
			}

			// Non-overridden module step for this phase (including module release.command not shadowed by daily repo smoke).
			if runRepoStep && ph.name != "test" && ph.name != "coverage" {
				continue
			}
			var phaseMods []string
			for _, name := range pending {
				mod := rc.candCfg.Modules[name]
				if runRepoStep {
					if ph.name == "test" && !rc.modOwnTest[name] {
						continue
					}
					if ph.name == "coverage" && !rc.modOwnCov[name] {
						continue
					}
				}
				cmd := ph.modCmd(mod)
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
					tp := modTmps[name]
					modTestWritesCov := ph.name == "test" && strings.TrimSpace(rc.candCfg.Modules[name].CoverageCmd) == "" && cmdReferencesCoverageOut(cmd)
					st := stepDef{name: ph.name, cmd: cmd, env: stepEnvForPhase(ph.name, tp.junit, tp.cov, modTestWritesCov), testWritesCov: modTestWritesCov}
					var modReq []string
					if ph.name == "test" && !moduleUsesRepoTest(rv, rc.modOwnTest, name) {
						modReq = opts.RequiredTests[name]
					}
					srOut := runSingleStep(mCtx, name, st, tp.junit, tp.cov, modReq, nil)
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
					oc.report.LogPath = pr.srOut.sr.LogPath
					modFailed[name] = true
					phaseFailed = true
					if ph.name == "test" {
						oc.failedTests = pr.srOut.failedTests
						oc.suiteError = pr.srOut.suiteErr
						oc.report.FailedTestCount = len(pr.srOut.failedTests)
					}
				} else if ph.name == "coverage" || (ph.name == "test" && strings.TrimSpace(rc.candCfg.Modules[name].CoverageCmd) == "" && cmdReferencesCoverageOut(ph.modCmd(rc.candCfg.Modules[name]))) {
					oc.report.HasCoverage = pr.srOut.covRes.HasCoverage
					oc.report.CoveragePct = pr.srOut.covRes.Pct
					oc.report.CoverageFormat = pr.srOut.covRes.Format
					oc.report.CoverageMetrics = pr.srOut.covRes.Metrics
					oc.report.CoverageCounts = pr.srOut.covRes.Counts
				}
				outcomes[name] = oc
			}
		}

		for _, name := range pending {
			oc := outcomes[name]
			finalizeOutcome(&oc, moduleHasCoverageSource(rc.candCfg.Modules[name]), effMins[name], effTargetsMap[name], modPreErr[name], digests[name].WatchedPaths, modCancelled[name])
			outcomes[name] = oc
		}
		if repoPending {
			finalizeOutcome(repoOutcome, hasRepoCov, effRepoMin, effRepoTargets, repoPreErr, repoDig.WatchedPaths, repoCancel)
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
	}

	// Single shared post-run probe for in-flight mutation check on any passed target eligible for green cache.
	var (
		postPart     *treePartition
		postTree     gitprobe.TreeView
		postProbeErr error
	)
	isCacheableMeasured := func(r ModuleReport) bool {
		return r.Status == "passed" || (r.Status == "failed" && r.Reason == "coverage_below_threshold" && r.HasCoverage)
	}
	needPostProbe := repoPending && repoOutcome != nil && isCacheableMeasured(repoOutcome.report) && !repoDig.SubmoduleDirty && !narrow
	if !needPostProbe {
		for _, name := range pending {
			out := outcomes[name]
			if isCacheableMeasured(out.report) && !digests[name].SubmoduleDirty {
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
			postTree = postProbe.W
			postPart = partitionTree(postProbe.W, rc.candCfg, rc.baseCfg, rc.baseValid)
		}
	}

	// Decide cache updates using a single shared helper (failures overwrite old green; in-flight mutations deny & clear).
	nowStr := rc.now().UTC().Format(time.RFC3339Nano)
	anyFailed := false
	needStoreUpdate := false
	type cacheDecision struct {
		write   bool
		clearOk bool
		entry   ModuleCacheEntry
	}
	decideCache := func(oc execOutcome, dig moduleDigest, prev ModuleCacheEntry, hasPrev, denyNarrow bool, postDigFn func() moduleDigest) (cacheDecision, ModuleReport) {
		rep.DispatchedCommands += oc.dispatched
		mr := oc.report
		switch mr.Status {
		case "failed":
			anyFailed = true
			needStoreUpdate = true
			// Keep Status="failed" in the current tier's slot (preserving #171 coverage_below_threshold
			// cache contract), while flagging pure measured coverage_below_threshold so syncOther*
			// can refresh the other tier's measurement without masking a command/report failure.
			covOnlyLow := mr.Reason == "coverage_below_threshold" && mr.HasCoverage && !denyNarrow && !dig.SubmoduleDirty && oc.snapErr == nil && postProbeErr == nil && postPart != nil && equalDiskSnap(oc.preSnap, oc.postSnap) && postDigFn().Digest == dig.Digest
			return cacheDecision{
				write: true,
				entry: ModuleCacheEntry{
					Status:          "failed",
					Selection:       "*",
					InputDigest:     dig.Digest,
					HasCoverage:     mr.HasCoverage,
					CoveragePct:     mr.CoveragePct,
					CoverageFormat:  mr.CoverageFormat,
					CoverageMetrics: mr.CoverageMetrics,
					CoverageCounts:  mr.CoverageCounts,
					CovOnlyLow:      covOnlyLow,
					UpdatedAt:       nowStr,
					FailedStep:      mr.FailedStep,
					FailedTests:     oc.failedTests,
					SuiteError:      oc.suiteError,
					LogPath:         mr.LogPath,
					RecordedTests:   oc.recordedTests,
				},
			}, mr
		case "passed":
			denyReason := ""
			switch {
			case denyNarrow:
				denyReason = "narrow_diagnostic"
			case dig.SubmoduleDirty:
				denyReason = "dirty_submodule_input"
			case oc.snapErr != nil || postProbeErr != nil:
				denyReason = "post_probe_error"
			case !equalDiskSnap(oc.preSnap, oc.postSnap):
				denyReason = "input_changed_during_run"
			default:
				postDig := postDigFn()
				if postDig.Digest != dig.Digest || postDig.SubmoduleDirty {
					denyReason = "input_changed_during_run"
				}
			}
			if denyReason != "" {
				mr.CacheGranted = false
				mr.CacheDenyReason = denyReason
				if denyReason != "narrow_diagnostic" && hasPrev && prev.Status == "passed" {
					needStoreUpdate = true
					return cacheDecision{clearOk: true}, mr
				}
				return cacheDecision{}, mr
			}
			if rc.slug == "" {
				mr.CacheGranted = false
				mr.CacheDenyReason = "no_delivery_slug"
				return cacheDecision{}, mr
			}
			mr.CacheGranted = true
			needStoreUpdate = true
			return cacheDecision{
				write: true,
				entry: ModuleCacheEntry{
					Status:          "passed",
					Selection:       "*",
					InputDigest:     dig.Digest,
					HasCoverage:     mr.HasCoverage,
					CoveragePct:     mr.CoveragePct,
					CoverageFormat:  mr.CoverageFormat,
					CoverageMetrics: mr.CoverageMetrics,
					CoverageCounts:  mr.CoverageCounts,
					UpdatedAt:       nowStr,
					RecordedTests:   oc.recordedTests,
				},
			}, mr
		default:
			return cacheDecision{}, mr
		}
	}

	decisions := make(map[string]cacheDecision, len(pending))
	var repoDecision cacheDecision
	if repoPending && repoOutcome != nil {
		var prevRepo ModuleCacheEntry
		hasPrevRepo := false
		if rc.releaseMode {
			if cache.ReleaseRepo != nil {
				prevRepo, hasPrevRepo = *cache.ReleaseRepo, true
			}
		} else {
			if cache.Repo != nil {
				prevRepo, hasPrevRepo = *cache.Repo, true
			}
		}
		var mr ModuleReport
		repoDecision, mr = decideCache(*repoOutcome, repoDig, prevRepo, hasPrevRepo, narrow, func() moduleDigest {
			pBase := opts.Probe.B
			if rc.releaseMode {
				pBase = postTree
			}
			return computeRepoVerifyDigestWithExtras(rc.candCfg, pBase, postPart, rc.digestUnowned, postTree, rc.repoExtraInputs)
		})
		repoRep = &mr
		rep.RepoVerification = repoRep
	}
	for _, name := range pending {
		var (
			prev    ModuleCacheEntry
			hasPrev bool
		)
		if rc.releaseMode {
			prev, hasPrev = cache.ReleaseModules[name]
		} else {
			prev, hasPrev = cache.Modules[name]
		}
		modName := name
		dec, mr := decideCache(outcomes[name], digests[name], prev, hasPrev, false, func() moduleDigest {
			pBase := opts.Probe.B
			if rc.releaseMode {
				pBase = postTree
			}
			return computeModuleDigest(modName, rc.candCfg, rc.baseCfg, rc.baseValid, pBase, postPart, rc.digestUnowned, rc.modOwnTest[modName], rc.modOwnCov[modName])
		})
		decisions[name] = dec
		mrCopy := mr
		modReports[name] = &mrCopy
	}

	var allUnmet []RequiredTestIssue
	if hasRepoTest && repoPending && repoOutcome != nil && (repoRep.Status == "passed" || len(repoOutcome.recordedTests) > 0) {
		tmpEntry := ModuleCacheEntry{
			Status:        repoRep.Status,
			Selection:     "*",
			InputDigest:   repoDig.Digest,
			RecordedTests: repoOutcome.recordedTests,
		}
		for _, modName := range targets {
			if !moduleUsesRepoTest(rv, rc.modOwnTest, modName) {
				continue
			}
			reqTests := opts.RequiredTests[modName]
			if len(reqTests) == 0 {
				continue
			}
			issues := requiredTestsIssues(modName, reqTests, tmpEntry, true, repoDig, true)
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
	for _, name := range pending {
		if moduleUsesRepoTest(rv, rc.modOwnTest, name) {
			continue
		}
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
		if rc.releaseMode {
			if prev, ok := cache.ReleaseModules[name]; ok && prev.Status == "passed" {
				needStoreUpdate = true
				decisions[name] = cacheDecision{clearOk: true}
			}
		} else if prev, ok := cache.Modules[name]; ok && prev.Status == "passed" {
			needStoreUpdate = true
			decisions[name] = cacheDecision{clearOk: true}
		}
	}

	if needStoreUpdate && rc.slug != "" {
		matcher := newHeadDigestMatcher(opts.Probe, opts.EffectiveConfig.Repo, rc.proj.Head.Verify.UnownedPaths)
		if err := updateVerifyCache(opts.Repo.CommonDir, rc.slug, func(c *VerifyCache) {
			clearSupersededRerunFailure := func(key, dig string) {
				if dig == "" || len(c.RerunFailures) == 0 {
					return
				}
				if rf, ok := c.RerunFailures[key]; ok && rf.InputDigest == dig {
					delete(c.RerunFailures, key)
				}
			}
			preserveEvictedFailure := func(isRepo bool, modName, key string, prev ModuleCacheEntry, curDig string) {
				rank, block := matcher.shouldPreserveEvicted(isRepo, modName, prev, curDig)
				if !block {
					return
				}
				var targets []FailedTest
				if prev.Status == "failed" && !prev.CovOnlyLow {
					targets = append([]FailedTest(nil), prev.FailedTests...)
				}
				var preserveFn func(string) bool
				if rank == 1 {
					preserveFn = func(existingDig string) bool {
						relDig, ok := matcher.releaseDigest(isRepo, modName)
						return ok && existingDig == relDig
					}
				}
				recordCandidateFailure(c, key, RerunRecord{
					Status:      "failed",
					InputDigest: prev.InputDigest,
					Targets:     targets,
					UpdatedAt:   prev.UpdatedAt,
				}, preserveFn)
			}
			applyDecision := func(isRepo bool, modName, key string, primary, other **ModuleCacheEntry, d cacheDecision, dig string) {
				if d.write {
					if *primary != nil {
						preserveEvictedFailure(isRepo, modName, key, **primary, dig)
					}
					if d.entry.Status == "passed" || d.entry.CovOnlyLow {
						clearSupersededRerunFailure(key, dig)
					} else if d.entry.Status == "failed" && dig != "" {
						// Refresh only an existing same-digest RerunFailures entry so the full failure
						// stays in the primary slot unless evicted by a different digest (zero churn on normal runs).
						if rf, ok := c.RerunFailures[key]; ok && rf.InputDigest == dig {
							recordCandidateFailure(c, key, RerunRecord{
								Status:      "failed",
								InputDigest: dig,
								Targets:     append([]FailedTest(nil), d.entry.FailedTests...),
								UpdatedAt:   d.entry.UpdatedAt,
							}, nil)
						}
					}
					cp := d.entry
					*primary = &cp
					// Strictly sync ONLY when the opposite slot holds the exact same InputDigest.
					if *other != nil && (*other).InputDigest == dig {
						oCopy := projectCrossTierEntry(d.entry, true)
						*other = &oCopy
					}
				} else if d.clearOk {
					if *primary != nil && (*primary).Status == "passed" {
						*primary = nil
					}
					if *other != nil && (*other).InputDigest == dig && (*other).Status == "passed" {
						*other = nil
					}
				}
			}
			applyModDecision := func(primary, other map[string]ModuleCacheEntry, name string, d cacheDecision, dig string) {
				var pPtr, oPtr *ModuleCacheEntry
				if prev, ok := primary[name]; ok {
					cp := prev
					pPtr = &cp
				}
				if prev, ok := other[name]; ok {
					cp := prev
					oPtr = &cp
				}
				applyDecision(false, name, name, &pPtr, &oPtr, d, dig)
				if pPtr == nil {
					delete(primary, name)
				} else if d.write {
					primary[name] = *pPtr
				}
				if oPtr == nil {
					delete(other, name)
				} else if d.write && oPtr.InputDigest == dig {
					other[name] = *oPtr
				}
			}
			if rc.releaseMode {
				applyDecision(true, "", repoCacheKey, &c.ReleaseRepo, &c.Repo, repoDecision, repoDig.Digest)
				for name, d := range decisions {
					applyModDecision(c.ReleaseModules, c.Modules, name, d, digests[name].Digest)
				}
				return
			}
			applyDecision(true, "", repoCacheKey, &c.Repo, &c.ReleaseRepo, repoDecision, repoDig.Digest)
			for name, d := range decisions {
				applyModDecision(c.Modules, c.ReleaseModules, name, d, digests[name].Digest)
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
	if !anyFailed && ctx.Err() != nil {
		rep.OK = false
		rep.Reason = "verify_cancelled"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			rep.Reason = "command_timeout"
		}
		return rep, errcode.Wrap(ErrVerifyFailed, "verification interrupted", ctx.Err())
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

	hasRepoTest := strings.TrimSpace(rc.candCfg.Verification.TestCmd) != ""

	// Step 2 & 3 & 4 (B2, B3): Load source, validate structure, and map ALL failures before --module filter.
	var (
		allPlans  map[string]*moduleRerunPlan
		repoPlan  *moduleRerunPlan
		cache     VerifyCache
		repoAdded bool
		part      *treePartition
	)
	ensurePart := func() *treePartition {
		if part == nil {
			part = partitionTree(rc.candTree, rc.candCfg, rc.baseCfg, rc.baseValid)
		}
		return part
	}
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
		if !exists || corrupted || (len(cache.Modules) == 0 && cache.Repo == nil && len(cache.ReleaseModules) == 0 && cache.ReleaseRepo == nil && len(cache.RerunFailures) == 0) {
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
		supersededByFull := func(entry *ModuleCacheEntry, curDig, recTime string) bool {
			if entry == nil || entry.InputDigest != curDig {
				return false
			}
			return isEntryNewer(*entry, ModuleCacheEntry{UpdatedAt: recTime})
		}
		fallbackRerunPlan := func(modName, key string, daily, rel *ModuleCacheEntry, curDig string) *moduleRerunPlan {
			if rel != nil && rel.Status == "failed" && !rel.CovOnlyLow && rel.InputDigest == curDig {
				return &moduleRerunPlan{
					Module:     modName,
					Targets:    append([]FailedTest(nil), rel.FailedTests...),
					SuiteError: rel.SuiteError || len(rel.FailedTests) == 0,
				}
			}
			var candidates []RerunRecord
			if rf, ok := cache.RerunFailures[key]; ok {
				candidates = append(candidates, rf)
			}
			if daily != nil && daily.LastRerun != nil {
				candidates = append(candidates, *daily.LastRerun)
			}
			for _, rec := range candidates {
				if rec.Status != "failed" || rec.InputDigest != curDig {
					continue
				}
				if supersededByFull(daily, curDig, rec.UpdatedAt) || supersededByFull(rel, curDig, rec.UpdatedAt) {
					continue
				}
				return &moduleRerunPlan{
					Module:     modName,
					Targets:    append([]FailedTest(nil), rec.Targets...),
					SuiteError: len(rec.Targets) == 0,
				}
			}
			return nil
		}
		for modName := range rc.candCfg.Modules {
			if _, already := allPlans[modName]; already {
				continue
			}
			var dailyPtr, relPtr *ModuleCacheEntry
			if e, ok := cache.Modules[modName]; ok {
				cp := e
				dailyPtr = &cp
			}
			if e, ok := cache.ReleaseModules[modName]; ok {
				cp := e
				relPtr = &cp
			}
			hasRelFail := relPtr != nil && relPtr.Status == "failed" && !relPtr.CovOnlyLow
			hasLastFail := dailyPtr != nil && dailyPtr.LastRerun != nil && dailyPtr.LastRerun.Status == "failed"
			_, hasRF := cache.RerunFailures[modName]
			if !hasRelFail && !hasLastFail && !hasRF {
				continue
			}
			curDig := computeModuleDigest(modName, rc.candCfg, rc.baseCfg, rc.baseValid, rc.digestBaseTree, ensurePart(), rc.digestUnowned, rc.modOwnTest[modName], rc.modOwnCov[modName]).Digest
			if p := fallbackRerunPlan(modName, modName, dailyPtr, relPtr, curDig); p != nil {
				allPlans[modName] = p
			}
		}
		if hasRepoTest && cache.Repo != nil && cache.Repo.Status == "failed" {
			repoPlan = &moduleRerunPlan{
				Module:     "repo_verification",
				Targets:    append([]FailedTest(nil), cache.Repo.FailedTests...),
				SuiteError: cache.Repo.SuiteError || len(cache.Repo.FailedTests) == 0,
			}
			repoAdded = true
		} else if hasRepoTest {
			hasRelFail := cache.ReleaseRepo != nil && cache.ReleaseRepo.Status == "failed" && !cache.ReleaseRepo.CovOnlyLow
			hasLastFail := cache.Repo != nil && cache.Repo.LastRerun != nil && cache.Repo.LastRerun.Status == "failed"
			_, hasRF := cache.RerunFailures[repoCacheKey]
			if hasRelFail || hasLastFail || hasRF {
				curDig := computeRepoVerifyDigestWithExtras(rc.candCfg, rc.digestBaseTree, ensurePart(), rc.digestUnowned, rc.candTree, rc.repoExtraInputs).Digest
				if p := fallbackRerunPlan("repo_verification", repoCacheKey, cache.Repo, cache.ReleaseRepo, curDig); p != nil {
					repoPlan = p
					repoAdded = true
				}
			}
		}
	}

	// Apply --module filter AFTER full validation & mapping.
	filterSet := make(map[string]struct{}, len(opts.Modules))
	for _, m := range opts.Modules {
		filterSet[m] = struct{}{}
	}
	var (
		targetModules []string
		repoContribs  []string
		runRepoPlan   bool
	)
	mergeIntoRepoPlan := func(p *moduleRerunPlan) {
		if repoPlan == nil {
			repoPlan = &moduleRerunPlan{Module: "repo_verification"}
		}
		if p.SuiteError {
			repoPlan.SuiteError = true
		}
		seen := make(map[FailedTest]struct{}, len(repoPlan.Targets))
		for _, t := range repoPlan.Targets {
			seen[t] = struct{}{}
		}
		for _, t := range p.Targets {
			if _, ok := seen[t]; !ok {
				seen[t] = struct{}{}
				repoPlan.Targets = append(repoPlan.Targets, t)
			}
		}
		sort.Slice(repoPlan.Targets, func(i, j int) bool {
			if repoPlan.Targets[i].Pkg != repoPlan.Targets[j].Pkg {
				return repoPlan.Targets[i].Pkg < repoPlan.Targets[j].Pkg
			}
			return repoPlan.Targets[i].Name < repoPlan.Targets[j].Name
		})
	}
	for modName, p := range allPlans {
		if len(filterSet) > 0 {
			if _, ok := filterSet[modName]; !ok {
				continue
			}
		}
		if hasRepoTest {
			// Repo test_cmd owns testing for all modules even if a module retains a shadowed test_cmd.
			mergeIntoRepoPlan(p)
			repoContribs = append(repoContribs, modName)
			runRepoPlan = true
			continue
		}
		targetModules = append(targetModules, modName)
	}
	if repoAdded && repoPlan != nil {
		runRepoPlan = true
	}
	sort.Strings(targetModules)
	sort.Strings(repoContribs)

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
	if len(targetModules) == 0 && !runRepoPlan {
		rep.OK = true
		rep.EmptyScope = true
		return rep, nil
	}

	var rerunModNames []string
	rerunModNames = append(rerunModNames, targetModules...)
	rerunModNames = append(rerunModNames, repoContribs...)
	sort.Strings(rerunModNames)
	if len(rerunModNames) > 0 {
		rep.RerunModules = rerunModNames
		rep.RequiredModules = rerunModNames
	} else if runRepoPlan {
		rep.RerunModules = []string{"repo_verification"}
	}

	levels := computeTopoLevels(rc.candCfg.Modules)
	waves := buildWaves(targetModules, levels)
	rep.Waves = waves

	// Check every module-level target has a non-empty test_cmd.
	for _, name := range targetModules {
		if strings.TrimSpace(rc.candCfg.Modules[name].TestCmd) == "" {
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
	recordRerunFailureOutput := func(targetName string, sr *StepResult, stdout, stderr []byte) {
		recordFailureOutputWithWarn(opts.PersistFailureLogs, opts.FailureLogDir, opts.Repo.Root, targetName, sr, stdout, stderr, addWarn)
	}
	goModPath := readGoModulePath(opts.Repo.Root)

	runRerunTarget := func(mCtx context.Context, name, modPath string, level int, parallel bool, effectiveTestCmd string, plan *moduleRerunPlan) (ModuleReport, int) {
		mr := ModuleReport{
			Name:         name,
			Path:         modPath,
			Level:        level,
			Parallel:     parallel,
			RerunTargets: append([]FailedTest(nil), plan.Targets...),
		}
		if mCtx.Err() != nil {
			mr.Status = "not_run"
			mr.Reason = "fail_fast_aborted"
			return mr, 0
		}

		modTmp, junitOut, covOut, cleanup, err := prepareVerifyTmpDir("mdf-rerun-" + sanitizeSlug(name) + "-*")
		if err != nil {
			mr.Status = "failed"
			mr.Reason = "temp_dir_error"
			return mr, 0
		}
		defer cleanup()

		envPrefix, restArgs, simpleGo := parseGoTestForRerun(effectiveTestCmd)
		var invs []targetedInvocation
		canTarget := false
		if !plan.SuiteError && simpleGo && validTargetTestNames(plan.Targets) {
			invs, canTarget = buildTargetedGoTestInvocations(envPrefix, restArgs, plan.Targets, goModPath, opts.Repo.Root)
		}
		useTargeted := canTarget && len(invs) > 0

		if useTargeted {
			tTrue := true
			mr.RerunStrategy = "targeted_argv"
			mr.PreciseFilter = &tTrue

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
				res, runErr, timedOut, cancelled := runWithOptionalTimeout(mCtx, opts.Timeout, rc.runner, CommandSpec{
					Dir:  opts.Repo.Root,
					Argv: inv.Argv,
					Env:  invEnv,
				})
				if cancelled {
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
				summary.ReadableOut.Reset()
				if err := mergeGoTestJSONEvents(&summary, res.Stdout); err != nil {
					jsonErr = err
				}
				effStdout := res.Stdout
				if summary.ReadableOut.Len() > 0 {
					effStdout = summary.ReadableOut.Bytes()
				}
				insp := inspectJUnitReport(opts.Repo.Root, invJUnit)
				if insp.HasExplicitFailure {
					anyJUnitFailed = true
				}
				if timedOut || runErr != nil || res.ExitCode != 0 || insp.HasExplicitFailure {
					sr.Status = "failed"
					if timedOut {
						sr.ExitCode = -1
						anyCmdFailed = true
					}
					recordRerunFailureOutput(name, &sr, effStdout, res.Stderr)
					if mr.LogPath == "" && sr.LogPath != "" {
						mr.LogPath = sr.LogPath
					}
					if runErr != nil || res.ExitCode != 0 {
						anyCmdFailed = true
					}
				} else {
					sr.Status = "passed"
				}
				mr.Steps = append(mr.Steps, sr)
				if timedOut {
					mr.Status = "failed"
					mr.FailedStep = "test"
					mr.Reason = "command_timeout"
					return mr, dispatched
				}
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
		rerunEnv := "MDF_RERUN_TESTS"
		if !plan.SuiteError && len(rerunNames) > 0 {
			rerunEnv = "MDF_RERUN_TESTS=" + strings.Join(rerunNames, "\n")
		}
		covEnv := "MDF_COVERAGE_OUT"
		if cmdReferencesCoverageOut(effectiveTestCmd) {
			covEnv = "MDF_COVERAGE_OUT=" + covOut
		}
		mr.Dispatched = true
		res, runErr, timedOut, cancelled := runWithOptionalTimeout(mCtx, opts.Timeout, rc.runner, CommandSpec{
			Dir:      opts.Repo.Root,
			ShellCmd: effectiveTestCmd,
			Env: []string{
				rerunEnv,
				"MDF_JUNIT_XML=" + junitOut,
				covEnv,
				"MDF_REPORT_DIR",
			},
		})
		if cancelled {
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
		if timedOut || runErr != nil || res.ExitCode != 0 {
			sr.Status = "failed"
			reason := "test_failed"
			if timedOut {
				sr.ExitCode = -1
				reason = "command_timeout"
			}
			recordRerunFailureOutput(name, &sr, res.Stdout, res.Stderr)
			mr.LogPath = sr.LogPath
			mr.Steps = append(mr.Steps, sr)
			mr.Status = "failed"
			mr.FailedStep = "test"
			mr.Reason = reason
			return mr, 1
		}
		if insp := inspectJUnitReport(opts.Repo.Root, junitOut); insp.HasExplicitFailure {
			sr.Status = "failed"
			recordRerunFailureOutput(name, &sr, res.Stdout, res.Stderr)
			mr.LogPath = sr.LogPath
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
			mod := rc.candCfg.Modules[name]
			mr, d := runRerunTarget(mCtx, name, mod.Path, levels[name], mod.Parallel, mod.TestCmd, allPlans[name])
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

	var repoRerunRep *ModuleReport
	anyFailed := false
	for _, name := range targetModules {
		if modReports[name].Status == "failed" {
			anyFailed = true
		}
	}
	if runRepoPlan && repoPlan != nil {
		if failFast && anyFailed {
			rr := ModuleReport{
				Name:         "repo_verification",
				Path:         ".",
				Status:       "not_run",
				Reason:       "fail_fast_aborted",
				RerunTargets: append([]FailedTest(nil), repoPlan.Targets...),
			}
			repoRerunRep = &rr
		} else {
			mr, d := runRerunTarget(ctx, "repo_verification", ".", 0, false, rc.candCfg.Verification.TestCmd, repoPlan)
			repoRerunRep = &mr
			totalDispatched += d
			if mr.Status == "failed" {
				anyFailed = true
			}
		}
		rep.RepoVerification = repoRerunRep
	}

	rep.DispatchedCommands = totalDispatched
	rep.Modules = collectModuleReports(targetModules, modReports)

	// Persist rerun diagnostics WITHOUT ever granting "passed" or mutating full cache verdict fields.
	// If rerun actually failed, overwrite Status = "failed" per §4.5.4 / §4.8.3.
	hasCacheUpdate := false
	nowStr := rc.now().UTC().Format(time.RFC3339Nano)
	for _, name := range targetModules {
		mr := modReports[name]
		if mr.Status == "failed" {
			hasCacheUpdate = true
		} else if mr.Status == "passed" {
			if _, existed := cache.Modules[name]; existed {
				hasCacheUpdate = true
			}
		}
	}
	if repoRerunRep != nil {
		if repoRerunRep.Status == "failed" || (repoRerunRep.Status == "passed" && cache.Repo != nil) {
			hasCacheUpdate = true
		}
	}
	if hasCacheUpdate && rc.slug != "" {
		// Compute current rerun input digests lazily only when a target actually failed.
		if anyFailed {
			ensurePart()
		}
		modDigests := make(map[string]string, len(targetModules))
		for _, name := range targetModules {
			if modReports[name].Status == "failed" {
				modDigests[name] = computeModuleDigest(name, rc.candCfg, rc.baseCfg, rc.baseValid, rc.digestBaseTree, part, rc.digestUnowned, rc.modOwnTest[name], rc.modOwnCov[name]).Digest
			}
		}
		repoCurDig := ""
		if repoRerunRep != nil && repoRerunRep.Status == "failed" {
			repoCurDig = computeRepoVerifyDigestWithExtras(rc.candCfg, rc.digestBaseTree, part, rc.digestUnowned, rc.candTree, rc.repoExtraInputs).Digest
		}
		matcher := newHeadDigestMatcher(opts.Probe, opts.EffectiveConfig.Repo, rc.proj.Head.Verify.UnownedPaths)
		if err := updateVerifyCache(opts.Repo.CommonDir, rc.slug, func(c *VerifyCache) {
			for _, name := range targetModules {
				mr := modReports[name]
				if mr.Status != "failed" && mr.Status != "passed" {
					continue
				}
				var slot, other *ModuleCacheEntry
				if prev, ok := c.Modules[name]; ok {
					cp := prev
					slot = &cp
				}
				if prev, ok := c.ReleaseModules[name]; ok {
					cp := prev
					other = &cp
				}
				modName := name
				curDig := modDigests[name]
				updateRerunSlot(c, name, &slot, &other, curDig, allPlans[name], mr, nowStr, func(prevDig string) bool {
					return matcher.preservePrev(false, modName, prevDig, curDig)
				})
				if slot != nil {
					c.Modules[name] = *slot
				}
				if other != nil {
					c.ReleaseModules[name] = *other
				}
			}
			if repoRerunRep != nil && (repoRerunRep.Status == "failed" || repoRerunRep.Status == "passed") {
				updateRerunSlot(c, repoCacheKey, &c.Repo, &c.ReleaseRepo, repoCurDig, repoPlan, repoRerunRep, nowStr, func(prevDig string) bool {
					return matcher.preservePrev(true, "", prevDig, repoCurDig)
				})
			}
		}); err != nil {
			return Report{}, err
		}
	}

	if anyFailed {
		rep.OK = false
		rep.Reason = "rerun_failed"
		if repoRerunRep != nil && repoRerunRep.Reason == "junit_report_failed" {
			rep.Reason = "junit_report_failed"
		}
		if rep.Reason == "rerun_failed" {
			for _, m := range rep.Modules {
				if m.Reason == "junit_report_failed" {
					rep.Reason = "junit_report_failed"
					break
				}
			}
		}
		if rep.Reason == "rerun_failed" && repoRerunRep != nil && repoRerunRep.Reason == "rerun_target_not_passed" {
			rep.Reason = "rerun_target_not_passed"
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
	if !anyFailed && ctx.Err() != nil {
		rep.OK = false
		rep.Reason = "rerun_cancelled"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			rep.Reason = "command_timeout"
		}
		return rep, errcode.Wrap(ErrVerifyFailed, "targeted rerun interrupted", ctx.Err())
	}
	rep.OK = true
	return rep, nil
}

// isFullTreeEmpty reports whether a --full/--release verification candidate contains zero modules,
// zero runnable verification/release commands or coverage thresholds, and consists exclusively of
// .mdf/config.yaml, hard-isolated paths, and explicitly declared release manual files (outside
// configured contracts). Unowned source files and contracts are NEVER excluded.
func isFullTreeEmpty(candTree gitprobe.TreeView, candCfg config.RepoConfig, releaseMode bool, manualItems []string) bool {
	if len(candCfg.Modules) > 0 {
		return false
	}
	if candCfg.Verification.HasCommands() || candCfg.Verification.CoverageMin > 0 || len(candCfg.Verification.CoverageTargets) > 0 {
		return false
	}
	if releaseMode && candCfg.Verification.Release != nil &&
		(candCfg.Verification.Release.HasCommands() || candCfg.Verification.Release.CoverageMin > 0 || len(candCfg.Verification.Release.CoverageTargets) > 0) {
		return false
	}
	var manualSet map[string]struct{}
	if releaseMode && len(manualItems) > 0 {
		manualSet = make(map[string]struct{}, len(manualItems))
		for _, p := range manualItems {
			manualSet[p] = struct{}{}
		}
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
		if _, isManual := manualSet[p]; isManual && !scope.MatchesAnyPrefix(p, candCfg.Contracts) {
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
