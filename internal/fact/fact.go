package fact

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

// Candidate selects which Git tree snapshot (worktree W or HEAD H) is audited.
type Candidate string

const (
	CandidateWorktree Candidate = "worktree"
	CandidateHead     Candidate = "head"
)

// Status describes the deterministic outcome of a fact audit evaluation.
type Status string

const (
	StatusPassed     Status = "passed"
	StatusNeedsAudit Status = "needs_audit"
)

// SignalKind identifies a deterministic dual-view fact-alignment signal.
type SignalKind string

const (
	SignalDirectFactDoc           SignalKind = "DIRECT_FACT_DOC"
	SignalDeletedSurface          SignalKind = "DELETED_SURFACE"
	SignalUpstreamContractChanged SignalKind = "UPSTREAM_CONTRACT_CHANGED"
	SignalPrivateImplFallback     SignalKind = "PRIVATE_IMPL_FALLBACK"
	SignalUndocumentedModule      SignalKind = "UNDOCUMENTED_MODULE"
	SignalUnownedSource           SignalKind = "UNOWNED_SOURCE"
	SignalUnmappedContract        SignalKind = "UNMAPPED_CONTRACT"
	SignalModuleTopologyChanged   SignalKind = "MODULE_TOPOLOGY_CHANGED"
	SignalReviewRulesChanged      SignalKind = "REVIEW_RULES_CHANGED"
)

// SurfaceSignal records a structured dual-view audit signal.
type SurfaceSignal struct {
	Kind               SignalKind `json:"kind"`
	Module             string     `json:"module,omitempty"`
	Path               string     `json:"path,omitempty"`
	Upstream           string     `json:"upstream,omitempty"`
	Reason             string     `json:"reason,omitempty"`
	SurvivingDocs      []string   `json:"surviving_docs,omitempty"`
	DocTouchedOnBranch bool       `json:"doc_touched_on_branch,omitempty"`
}

// ImpactNotice passively flags when a changed fact doc is also referenced by
// a module's extra_inputs or repo review_rules (zero cross-domain execution).
type ImpactNotice struct {
	Path    string   `json:"path"`
	Kind    string   `json:"kind"` // "extra_inputs" or "review_rules"
	Modules []string `json:"modules,omitempty"`
}

// AuditReport is the deterministic payload for mdf fa / fact-audit.
type AuditReport struct {
	Mode                string           `json:"mode"`
	Candidate           Candidate        `json:"candidate"`
	TargetRef           string           `json:"target_ref"`
	Branch              string           `json:"branch"`
	BranchKind          scope.BranchKind `json:"branch_kind"`
	DeliverySlug        string           `json:"delivery_slug,omitempty"`
	BaseOID             string           `json:"base_oid,omitempty"`
	HeadOID             string           `json:"head_oid,omitempty"`
	Status              Status           `json:"status"`
	EmptyScope          bool             `json:"empty_scope"`
	Cached              bool             `json:"cached,omitempty"`
	Recorded            bool             `json:"recorded,omitempty"`
	ReadOnly            bool             `json:"read_only,omitempty"`
	SubmoduleDirty      bool             `json:"submodule_dirty,omitempty"`
	BaseConfigCorrupted bool             `json:"base_config_corrupted,omitempty"`
	FactDigest          string           `json:"fact_digest,omitempty"`
	Note                string           `json:"note,omitempty"`
	PrimaryDocs         []string         `json:"primary_docs,omitempty"`
	RelatedDocs         []string         `json:"related_docs,omitempty"`
	OmittedLeafDocs     []string         `json:"omitted_leaf_docs,omitempty"`
	DeletedFactDocs     []string         `json:"deleted_fact_docs,omitempty"`
	ImpactedModules     []string         `json:"impacted_modules,omitempty"`
	ImpactedSources     []string         `json:"impacted_sources,omitempty"`
	ReviewRules         []scope.TreeRef  `json:"review_rules,omitempty"`
	Signals             []SurfaceSignal  `json:"signals,omitempty"`
	ImpactNotice        []ImpactNotice   `json:"impact_notice,omitempty"`
	Warnings            []string         `json:"warnings,omitempty"`
	// Hint paths include deleted rules, which have no candidate TreeRef.
	changedRulePaths []string
}

// CheckFinding is a Layer-2-decoupled view of a deterministic static check finding.
type CheckFinding struct {
	Rule    string `json:"rule"`
	Path    string `json:"path"`
	Line    int    `json:"line,omitempty"`
	Message string `json:"message"`
}

// SuggestedDoc proposes a fact doc path for an undocumented module.
type SuggestedDoc struct {
	Module        string `json:"module"`
	SuggestedPath string `json:"suggested_path"`
	Reason        string `json:"reason"`
}

// UpdatePlan is the deterministic preparation payload for mdf fu / fact-update.
type UpdatePlan struct {
	Mode             string           `json:"mode"`
	Candidate        Candidate        `json:"candidate"`
	TargetRef        string           `json:"target_ref"`
	Branch           string           `json:"branch"`
	BranchKind       scope.BranchKind `json:"branch_kind"`
	DeliverySlug     string           `json:"delivery_slug,omitempty"`
	EmptyScope       bool             `json:"empty_scope"`
	NarrowDiagnostic bool             `json:"narrow_diagnostic,omitempty"`
	FactDigest       string           `json:"fact_digest,omitempty"`
	PrimaryDocs      []string         `json:"primary_docs,omitempty"`
	RelatedDocs      []string         `json:"related_docs,omitempty"`
	OmittedLeafDocs  []string         `json:"omitted_leaf_docs,omitempty"`
	DeletedFactDocs  []string         `json:"deleted_fact_docs,omitempty"`
	SuggestedNewDocs []SuggestedDoc   `json:"suggested_new_docs,omitempty"`
	DeletedSurfaces  []SurfaceSignal  `json:"deleted_surfaces,omitempty"`
	Signals          []SurfaceSignal  `json:"signals,omitempty"`
	CheckFindings    []CheckFinding   `json:"check_findings,omitempty"`
	ImpactNotice     []ImpactNotice   `json:"impact_notice,omitempty"`
	Warnings         []string         `json:"warnings,omitempty"`
}

// OutputSummary is emitted to stdout when --output writes the full audit packet to disk.
type OutputSummary struct {
	Mode         string           `json:"mode"`
	Candidate    Candidate        `json:"candidate"`
	TargetRef    string           `json:"target_ref"`
	Branch       string           `json:"branch"`
	BranchKind   scope.BranchKind `json:"branch_kind"`
	Status       Status           `json:"status"`
	EmptyScope   bool             `json:"empty_scope"`
	Cached       bool             `json:"cached,omitempty"`
	FactDigest   string           `json:"fact_digest,omitempty"`
	PrimaryCount int              `json:"primary_count"`
	RelatedCount int              `json:"related_count"`
	SignalCount  int              `json:"signal_count"`
	OutputPath   string           `json:"output_path"`
	PacketSHA256 string           `json:"packet_sha256"`
}

// Options configures a single-invocation fact evaluation, audit, quick check, record, or update plan.
type Options struct {
	Repo            gitprobe.RepoInfo
	EffectiveConfig config.EffectiveConfig
	Probe           gitprobe.ProbeResult
	Projection      scope.Projection
	DeliverySlug    string
	Candidate       Candidate
	ReadOnly        bool
	Quick           bool
	ExplicitAgainst bool
	ModelHint       string
	NarrowPaths     []string
	Loader          *BlobLoader
	// TargetTreeIndex optionally supplies a single-invocation Pass-1 Index built from
	// the exact same Config and TargetTree (cloned via ShallowCloneTreeOnly).
	TargetTreeIndex *factindex.Index
	Runner          gitprobe.GitRunner
	Now             func() time.Time
}

func normalizeCandidate(c Candidate) Candidate {
	if c == CandidateHead {
		return CandidateHead
	}
	return CandidateWorktree
}

func (o Options) ensureLoader() *BlobLoader {
	if o.Loader != nil {
		return o.Loader
	}
	return NewBlobLoader(o.Repo.Root, o.Probe, o.Runner)
}

func (o Options) slug() string {
	if o.DeliverySlug != "" {
		return o.DeliverySlug
	}
	return DeriveDeliverySlug(o.Probe.Branch)
}

func (o Options) now() time.Time {
	if o.Now != nil {
		return o.Now().UTC()
	}
	return time.Now().UTC()
}

// ResolveConfigs resolves the exact candidate config (cfgT, strict validation) and base config
// (cfgB, conservative fallback on historical corruption) for the selected candidate view.
func ResolveConfigs(
	probe gitprobe.ProbeResult,
	workCfg config.RepoConfig,
	cand Candidate,
	loader *BlobLoader,
) (cfgT config.RepoConfig, cfgB config.RepoConfig, baseValid bool, baseCorrupted bool, err error) {
	cand = normalizeCandidate(cand)

	// 1) Resolve candidate config cfgT (strict validation; corrupted H config MUST return ERR_CONFIG_INVALID).
	if cand == CandidateWorktree {
		cfgT = workCfg
	} else {
		hEntry, hOK := probe.H.Get(".mdf/config.yaml")
		if !hOK {
			cfgT = config.DefaultRepoConfig()
		} else if blob, ok := probe.HistoryBlobs["H:.mdf/config.yaml"]; ok {
			parsed, pErr := config.ParseRepoConfigBytes(blob)
			if pErr != nil {
				return config.RepoConfig{}, config.RepoConfig{}, false, false, pErr
			}
			cfgT = parsed
		} else if loader != nil {
			data, rErr := loader.HeadReader()(".mdf/config.yaml")
			if rErr != nil {
				return config.RepoConfig{}, config.RepoConfig{}, false, false, errcode.Wrap(errcode.ErrInternal, "read HEAD .mdf/config.yaml", rErr)
			}
			parsed, pErr := config.ParseRepoConfigBytes(data)
			if pErr != nil {
				return config.RepoConfig{}, config.RepoConfig{}, false, false, pErr
			}
			cfgT = parsed
		} else {
			wEntry, wOK := probe.W.Get(".mdf/config.yaml")
			if wOK && wEntry.OID == hEntry.OID {
				cfgT = workCfg
			} else {
				cfgT = config.DefaultRepoConfig()
			}
		}
	}

	// 2) Resolve base config cfgB (never blocks on historical corruption; recompute conservatively).
	bEntry, bOK := probe.B.Get(".mdf/config.yaml")
	if !bOK {
		return cfgT, config.DefaultRepoConfig(), true, false, nil
	}
	if blob, ok := probe.HistoryBlobs["B:.mdf/config.yaml"]; ok {
		parsed, pErr := config.ParseRepoConfigBytes(blob)
		if pErr != nil {
			return cfgT, config.DefaultRepoConfig(), false, true, nil
		}
		return cfgT, parsed, true, false, nil
	}
	if cand == CandidateWorktree {
		if wEntry, wOK := probe.W.Get(".mdf/config.yaml"); wOK && wEntry.OID == bEntry.OID {
			return cfgT, cfgT, true, false, nil
		}
	} else {
		if hEntry, hOK := probe.H.Get(".mdf/config.yaml"); hOK && hEntry.OID == bEntry.OID {
			return cfgT, cfgT, true, false, nil
		}
	}
	if loader != nil {
		if data, rErr := loader.BaseReader()(".mdf/config.yaml"); rErr == nil {
			parsed, pErr := config.ParseRepoConfigBytes(data)
			if pErr != nil {
				return cfgT, config.DefaultRepoConfig(), false, true, nil
			}
			return cfgT, parsed, true, false, nil
		}
	}
	return cfgT, config.DefaultRepoConfig(), false, false, nil
}

// GateResult is the read-only gate check result returned by CheckGate (100% mathematically equivalent to Audit).
type GateResult struct {
	Candidate      Candidate        `json:"candidate"`
	Passed         bool             `json:"passed"`
	EmptyScope     bool             `json:"empty_scope"`
	Cached         bool             `json:"cached,omitempty"`
	SubmoduleDirty bool             `json:"submodule_dirty,omitempty"`
	FactDigest     string           `json:"fact_digest,omitempty"`
	Reason         string           `json:"reason,omitempty"`
	Note           string           `json:"note,omitempty"`
	Warnings       []string         `json:"warnings,omitempty"`
	TargetIndex    *factindex.Index `json:"-"`
}

// CheckGate evaluates whether the fact-alignment gate is satisfied for opts.Candidate without modifying disk state.
// When no PassedDigest is cached and Stage 1 in-memory structures guarantee a non-empty Stage 2 scope, it short-circuits
// with zero document reads; all docs:none and ambiguous cases fall through to Stage 2 so CheckGate is 100% equivalent to Audit.
func CheckGate(opts Options) (GateResult, *dispatch.Hint, error) {
	var (
		st           FactState
		passedDigest string
		warns        []string
		stateLoaded  bool
	)
	loadState := func() error {
		if stateLoaded || opts.ReadOnly || opts.ExplicitAgainst || opts.Quick {
			stateLoaded = true
			return nil
		}
		stateLoaded = true
		readSt, exists, corrupted, rErr := readFactState(opts.Repo.CommonDir, opts.slug())
		if rErr != nil {
			return rErr
		}
		if corrupted {
			warns = append(warns, "delivery state file is corrupted; ignoring cached fact state and recomputing")
		} else if exists {
			st = readSt
			passedDigest = readSt.PassedDigest
		}
		return nil
	}

	var isUncached func() (bool, error)
	if !opts.ReadOnly && !opts.ExplicitAgainst && !opts.Quick {
		isUncached = func() (bool, error) {
			if err := loadState(); err != nil {
				return false, err
			}
			return passedDigest == "", nil
		}
	}

	s1, err := runStage1WithFastShortCircuit(opts, isUncached)
	if err != nil {
		return GateResult{}, nil, err
	}
	if s1.emptyScope {
		return GateResult{
			Candidate:  s1.cand,
			Passed:     true,
			EmptyScope: true,
		}, nil, nil
	}
	if s1.report.SubmoduleDirty {
		rep := s1.report
		rep.ImpactedSources = append([]string(nil), s1.dirtySubmodules...)
		return GateResult{
			Candidate:      s1.cand,
			Passed:         false,
			SubmoduleDirty: true,
			Reason:         "submodule_dirty",
			Warnings:       rep.Warnings,
		}, buildAuditHint(opts, rep), nil
	}

	if err := loadState(); err != nil {
		return GateResult{}, nil, err
	}

	if passedDigest == "" && (s1.fastGuaranteedNonEmpty || isStage2GuaranteedNonEmpty(s1)) {
		scopePaths := make([]string, 0, len(s1.diffs))
		for _, d := range s1.diffs {
			scopePaths = append(scopePaths, d.Path)
		}
		hint := &dispatch.Hint{
			Role:           "fact_audit",
			Scope:          sortedUnique(scopePaths),
			ReadOnly:       true,
			Agents:         resolveStageAgents(opts.EffectiveConfig.User, "fact_audit", opts.ModelHint),
			DisclosureRule: "If no independent subagent is available, disclose single-agent execution truthfully; never fabricate multi-model approval.",
		}
		return GateResult{
			Candidate: s1.cand,
			Passed:    false,
			Reason:    "not_audited",
			Warnings:  warns,
		}, hint, nil
	}

	res, err := runStage2(s1)
	if err != nil {
		return GateResult{}, nil, err
	}
	rep := res.report
	allWarns := append(warns, rep.Warnings...)
	if rep.EmptyScope {
		return GateResult{
			Candidate:   s1.cand,
			Passed:      true,
			EmptyScope:  true,
			Warnings:    allWarns,
			TargetIndex: res.idxT,
		}, nil, nil
	}
	if passedDigest != "" && passedDigest == rep.FactDigest {
		return GateResult{
			Candidate:   s1.cand,
			Passed:      true,
			Cached:      true,
			FactDigest:  rep.FactDigest,
			Note:        st.Note,
			Warnings:    allWarns,
			TargetIndex: res.idxT,
		}, nil, nil
	}
	reason := "not_audited"
	if passedDigest != "" {
		reason = "fact_digest_mismatch"
	}
	return GateResult{
		Candidate:   s1.cand,
		Passed:      false,
		FactDigest:  rep.FactDigest,
		Reason:      reason,
		Warnings:    allWarns,
		TargetIndex: res.idxT,
	}, buildAuditHint(opts, rep), nil
}

// Evaluate executes pure dual-view fact analysis without modifying any delivery state.
func Evaluate(opts Options) (AuditReport, error) {
	res, err := analyze(opts)
	if err != nil {
		return AuditReport{}, err
	}
	return res.report, nil
}

// Audit evaluates dual-view fact alignment, checks the "fact" section cache (unless ReadOnly),
// and builds a passive read-only dispatch_hint when semantic audit is required.
func Audit(opts Options) (AuditReport, *dispatch.Hint, error) {
	res, err := analyze(opts)
	if err != nil {
		return AuditReport{}, nil, err
	}
	rep := res.report
	rep.Mode = "audit"
	rep.ReadOnly = opts.ReadOnly || opts.ExplicitAgainst || opts.Quick

	if rep.EmptyScope {
		rep.Status = StatusPassed
		return rep, nil, nil
	}

	if !rep.ReadOnly && !rep.SubmoduleDirty {
		if st, exists, corrupted, rErr := readFactState(opts.Repo.CommonDir, opts.slug()); rErr == nil {
			if corrupted {
				rep.Warnings = append(rep.Warnings, "delivery state file is corrupted; ignoring cached fact state and recomputing")
			} else if exists && st.PassedDigest != "" && st.PassedDigest == rep.FactDigest {
				rep.Status = StatusPassed
				rep.Cached = true
				rep.Note = st.Note
				return rep, nil, nil
			}
		}
	}

	rep.Status = StatusNeedsAudit
	hint := buildAuditHint(opts, rep)
	return rep, hint, nil
}

// QuickAudit runs the deterministic zero-LLM fast check bypass (read-only, zero dispatch_hint).
// It fails with ERR_FACT_FAILED when any unrevised DELETED_SURFACE, undocumented module, or
// unmapped contract remains.
func QuickAudit(opts Options) (AuditReport, error) {
	opts.ReadOnly = true
	opts.Quick = true
	res, err := analyze(opts)
	if err != nil {
		return AuditReport{}, err
	}
	rep := res.report
	rep.Mode = "quick"
	rep.ReadOnly = true

	if rep.EmptyScope {
		rep.Status = StatusPassed
		return rep, nil
	}

	var reasons []string
	for _, sig := range rep.Signals {
		switch sig.Kind {
		case SignalDeletedSurface:
			if len(sig.SurvivingDocs) > 0 && !sig.DocTouchedOnBranch {
				target := sig.Module
				if target == "" {
					target = sig.Path
				}
				reasons = append(reasons, fmt.Sprintf("unrevised DELETED_SURFACE (%s) on %q (surviving docs untouched: %s)",
					sig.Reason, target, strings.Join(sig.SurvivingDocs, ", ")))
			}
		case SignalUndocumentedModule:
			reasons = append(reasons, fmt.Sprintf("undocumented module %q has 0 fact docs", sig.Module))
		case SignalUnmappedContract:
			reasons = append(reasons, fmt.Sprintf("contract %q has no owning module or fact doc link", sig.Path))
		}
	}
	if len(reasons) > 0 {
		rep.Status = StatusNeedsAudit
		return rep, errcode.New(errcode.ErrFactFailed, fmt.Sprintf("fact quick audit failed (%d issue(s)): %s", len(reasons), strings.Join(reasons, "; ")))
	}

	rep.Status = StatusPassed
	return rep, nil
}

// RecordClean records the current fact_digest as verified clean in <slug>.json's "fact" section.
// Callers in Layer 4 MUST run candidate-isolated check.Run(ModeBranch) and check loader.ConcurrentErr()
// BEFORE calling RecordClean.
func RecordClean(opts Options, note string) (AuditReport, error) {
	res, err := analyze(opts)
	if err != nil {
		return AuditReport{}, err
	}
	rep := res.report
	rep.Mode = "record_clean"

	if rep.SubmoduleDirty {
		return rep, errcode.New(errcode.ErrFactFailed, "cannot record clean fact audit while an impacted submodule is dirty")
	}
	if rep.EmptyScope {
		rep.Status = StatusPassed
		rep.Note = strings.TrimSpace(note)
		return rep, nil
	}

	slug := opts.slug()
	if opts.Repo.CommonDir == "" || slug == "" {
		return rep, errcode.New(errcode.ErrInvalidUsage, "cannot record fact state without a valid repository delivery slug")
	}

	st := FactState{
		Version:      1,
		PassedDigest: rep.FactDigest,
		UpdatedAt:    opts.now().Format(time.RFC3339),
		Note:         strings.TrimSpace(note),
	}
	rebuilt, err := writeFactState(opts.Repo.CommonDir, slug, st)
	if err != nil {
		return rep, err
	}
	if rebuilt {
		rep.Warnings = append(rep.Warnings, "rebuilt corrupted delivery state file while recording fact section")
	}
	rep.Status = StatusPassed
	rep.Recorded = true
	rep.Note = st.Note
	return rep, nil
}

// PrepareUpdate builds a read-only update preparation plan for mdf fu / fact-update.
func PrepareUpdate(opts Options, checkFindings []CheckFinding) (UpdatePlan, *dispatch.Hint, error) {
	res, err := analyze(opts)
	if err != nil {
		return UpdatePlan{}, nil, err
	}
	rep := res.report

	plan := UpdatePlan{
		Mode:            "prepare",
		Candidate:       rep.Candidate,
		TargetRef:       rep.TargetRef,
		Branch:          rep.Branch,
		BranchKind:      rep.BranchKind,
		DeliverySlug:    rep.DeliverySlug,
		EmptyScope:      rep.EmptyScope && len(checkFindings) == 0,
		FactDigest:      rep.FactDigest,
		PrimaryDocs:     rep.PrimaryDocs,
		RelatedDocs:     rep.RelatedDocs,
		OmittedLeafDocs: rep.OmittedLeafDocs,
		DeletedFactDocs: rep.DeletedFactDocs,
		Signals:         rep.Signals,
		CheckFindings:   checkFindings,
		ImpactNotice:    rep.ImpactNotice,
		Warnings:        rep.Warnings,
	}

	seenSuggested := make(map[string]struct{})
	for _, sig := range rep.Signals {
		if sig.Kind == SignalDeletedSurface {
			plan.DeletedSurfaces = append(plan.DeletedSurfaces, sig)
		}
		if sig.Kind == SignalUndocumentedModule && sig.Module != "" {
			if _, dup := seenSuggested[sig.Module]; !dup {
				seenSuggested[sig.Module] = struct{}{}
				plan.SuggestedNewDocs = append(plan.SuggestedNewDocs, SuggestedDoc{
					Module:        sig.Module,
					SuggestedPath: suggestDocPath(res.cfgT, sig.Module),
					Reason:        "module has 0 associated fact docs",
				})
			}
		}
	}

	if len(opts.NarrowPaths) > 0 {
		plan.NarrowDiagnostic = true
		plan.PrimaryDocs = filterPathsByPrefixes(plan.PrimaryDocs, opts.NarrowPaths)
		plan.RelatedDocs = filterPathsByPrefixes(plan.RelatedDocs, opts.NarrowPaths)
		plan.DeletedFactDocs = filterPathsByPrefixes(plan.DeletedFactDocs, opts.NarrowPaths)
		var filteredFindings []CheckFinding
		for _, f := range plan.CheckFindings {
			if matchesAnyNormalized(f.Path, opts.NarrowPaths) {
				filteredFindings = append(filteredFindings, f)
			}
		}
		plan.CheckFindings = filteredFindings
	}

	if plan.EmptyScope {
		return plan, nil, nil
	}
	hint := buildUpdateHint(opts, plan, rep.changedRulePaths)
	return plan, hint, nil
}

func suggestDocPath(cfg config.RepoConfig, mod string) string {
	if mc, ok := cfg.Modules[mod]; ok && len(mc.Docs) > 0 {
		first := mc.Docs[0]
		if strings.HasSuffix(first, ".md") {
			return first
		}
		return first + "/overview.md"
	}
	return "docs/system/" + mod + "/overview.md"
}

// ComputeImpactNotice passively detects whether any changed docs match module extra_inputs or review_rules.
func ComputeImpactNotice(cfg config.RepoConfig, changedDocs []string) []ImpactNotice {
	if len(changedDocs) == 0 {
		return nil
	}
	var out []ImpactNotice
	modNames := sortedMapKeys(cfg.Modules)
	for _, p := range sortedUnique(changedDocs) {
		var extraMods []string
		for _, m := range modNames {
			if scope.MatchesAnyPrefix(p, cfg.Modules[m].ExtraInputs) {
				extraMods = append(extraMods, m)
			}
		}
		if len(extraMods) > 0 {
			out = append(out, ImpactNotice{
				Path:    p,
				Kind:    "extra_inputs",
				Modules: extraMods,
			})
		}
		if scope.MatchesAnyPrefix(p, cfg.ReviewRules) {
			out = append(out, ImpactNotice{
				Path: p,
				Kind: "review_rules",
			})
		}
	}
	return out
}

func buildAuditHint(opts Options, rep AuditReport) *dispatch.Hint {
	scopePaths := make([]string, 0, len(rep.PrimaryDocs)+len(rep.RelatedDocs))
	scopePaths = append(scopePaths, rep.PrimaryDocs...)
	scopePaths = append(scopePaths, rep.RelatedDocs...)
	if len(scopePaths) == 0 {
		scopePaths = append(scopePaths, rep.DeletedFactDocs...)
		scopePaths = append(scopePaths, rep.ImpactedSources...)
		scopePaths = append(scopePaths, rep.changedRulePaths...)
		scopePaths = sortedUnique(scopePaths)
	}
	return &dispatch.Hint{
		Role:           "fact_audit",
		Scope:          scopePaths,
		ReadOnly:       true,
		Agents:         resolveStageAgents(opts.EffectiveConfig.User, "fact_audit", opts.ModelHint),
		DisclosureRule: "If no independent subagent is available, disclose single-agent execution truthfully; never fabricate multi-model approval.",
	}
}

func buildUpdateHint(opts Options, plan UpdatePlan, changedRulePaths []string) *dispatch.Hint {
	scopePaths := make([]string, 0, len(plan.PrimaryDocs)+len(plan.RelatedDocs)+len(plan.DeletedFactDocs)+len(plan.SuggestedNewDocs))
	scopePaths = append(scopePaths, plan.PrimaryDocs...)
	scopePaths = append(scopePaths, plan.RelatedDocs...)
	scopePaths = append(scopePaths, plan.DeletedFactDocs...)
	for _, sug := range plan.SuggestedNewDocs {
		scopePaths = append(scopePaths, sug.SuggestedPath)
	}
	if len(scopePaths) == 0 {
		scopePaths = append(scopePaths, changedRulePaths...)
	}
	return &dispatch.Hint{
		Role:     "fact_update",
		Scope:    sortedUnique(scopePaths),
		ReadOnly: false,
		Agents:   resolveStageAgents(opts.EffectiveConfig.User, "implement", opts.ModelHint),
	}
}

func resolveStageAgents(userCfg config.UserConfig, stage, modelHint string) []dispatch.AgentPref {
	base := userCfg.Stages[stage]
	if modelHint != "" {
		harness := "host"
		effort := ""
		if len(base) > 0 {
			harness = base[0].Harness
			effort = base[0].Effort
		}
		return []dispatch.AgentPref{{
			Harness: harness,
			Model:   modelHint,
			Effort:  effort,
		}}
	}
	if len(base) == 0 {
		return nil
	}
	out := make([]dispatch.AgentPref, len(base))
	for i, p := range base {
		out[i] = dispatch.AgentPref{
			Harness: p.Harness,
			Model:   p.Model,
			Effort:  p.Effort,
		}
	}
	return out
}

// ValidateOutputPath resolves and validates an explicit --output destination path.
// Under readOnly mode, it refuses paths inside the repository worktree or git directories.
func ValidateOutputPath(rawPath string, repo gitprobe.RepoInfo, readOnly bool) (string, error) {
	if strings.TrimSpace(rawPath) == "" {
		return "", errcode.New(errcode.ErrInvalidUsage, "--output path must not be empty")
	}
	absPath, err := filepath.Abs(rawPath)
	if err != nil {
		return "", errcode.Wrap(errcode.ErrInvalidUsage, "resolve --output path", err)
	}
	absPath = filepath.Clean(absPath)
	if info, statErr := os.Stat(absPath); statErr == nil && info.IsDir() {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("--output path %q is a directory", rawPath))
	}
	if readOnly {
		checkInside := func(base string) bool {
			if base == "" {
				return false
			}
			cBase := canonicalPathBestEffort(base)
			cTarget := canonicalPathBestEffort(absPath)
			return cTarget == cBase || strings.HasPrefix(cTarget, cBase+string(os.PathSeparator))
		}
		if checkInside(repo.Root) || checkInside(repo.GitDir) || checkInside(repo.CommonDir) {
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("--output path %q must be outside the repository when running in read-only mode", rawPath))
		}
	}
	return absPath, nil
}

func canonicalPathBestEffort(p string) string {
	clean := filepath.Clean(p)
	cur := clean
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// WriteOutputPacket atomically writes the JSON envelope to absPath and returns its SHA-256 hex digest.
func WriteOutputPacket(absPath string, env dispatch.Envelope) (string, error) {
	if env.SchemaVersion == "" {
		env.SchemaVersion = dispatch.SchemaVersion
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(env); err != nil {
		return "", errcode.Wrap(errcode.ErrInternal, "encode output packet", err)
	}
	payload := buf.Bytes()

	dir := filepath.Dir(absPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", errcode.Wrap(errcode.ErrInternal, "create output directory", err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-mdf-fa-*")
	if err != nil {
		return "", errcode.Wrap(errcode.ErrInternal, "create temporary output file", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(payload); err != nil {
		cleanup()
		return "", errcode.Wrap(errcode.ErrInternal, "write output file", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return "", errcode.Wrap(errcode.ErrInternal, "sync output file", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", errcode.Wrap(errcode.ErrInternal, "close output file", err)
	}
	if err := os.Rename(tmpName, absPath); err != nil {
		_ = os.Remove(tmpName)
		return "", errcode.Wrap(errcode.ErrInternal, "rename output file", err)
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

// BuildOutputSummary creates the compact stdout summary emitted when --output is set.
func BuildOutputSummary(rep AuditReport, absPath, pktSHA string) OutputSummary {
	return OutputSummary{
		Mode:         rep.Mode,
		Candidate:    rep.Candidate,
		TargetRef:    rep.TargetRef,
		Branch:       rep.Branch,
		BranchKind:   rep.BranchKind,
		Status:       rep.Status,
		EmptyScope:   rep.EmptyScope,
		Cached:       rep.Cached,
		FactDigest:   rep.FactDigest,
		PrimaryCount: len(rep.PrimaryDocs),
		RelatedCount: len(rep.RelatedDocs),
		SignalCount:  len(rep.Signals),
		OutputPath:   absPath,
		PacketSHA256: pktSHA,
	}
}

func filterPathsByPrefixes(paths, rawPrefixes []string) []string {
	if len(paths) == 0 || len(rawPrefixes) == 0 {
		return nil
	}
	var out []string
	for _, p := range paths {
		if matchesAnyNormalized(p, rawPrefixes) {
			out = append(out, p)
		}
	}
	return out
}

func matchesAnyNormalized(p string, rawPrefixes []string) bool {
	for _, raw := range rawPrefixes {
		norm, err := config.NormalizeRepoPath(raw)
		if err != nil {
			continue
		}
		if scope.PathMatchesPrefix(p, norm) {
			return true
		}
	}
	return false
}

func sortedUnique(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, it := range items {
		if it == "" {
			continue
		}
		if _, ok := seen[it]; !ok {
			seen[it] = struct{}{}
			out = append(out, it)
		}
	}
	sort.Strings(out)
	return out
}
