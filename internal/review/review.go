package review

import (
	"context"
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
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

// ErrReviewBlocked is the machine error code returned when review gate checks
// or --record find blocking open findings, digest drift, or dirty submodules.
const ErrReviewBlocked errcode.Code = "ERR_REVIEW_BLOCKED"

// Candidate selects which Git tree snapshot (worktree W or HEAD H) is reviewed.
type Candidate string

const (
	CandidateWorktree Candidate = "worktree"
	CandidateHead     Candidate = "head"
)

// Options configures a review Run, Record, or CheckGate invocation.
type Options struct {
	Repo              gitprobe.RepoInfo
	EffectiveConfig   config.EffectiveConfig
	Probe             gitprobe.ProbeResult
	Projection        scope.Projection
	DeliverySlug      string
	Candidate         Candidate
	ReadOnly          bool
	Full              bool
	OutputPath        string
	Reviewers         int
	ExplicitReviewers bool
	ModelHint         string
	ExplicitAgainst   bool
	BatchReader       BatchObjectReader
	PreloadedState    *LoadedReviewState
	Now               func() time.Time
}

// RecordSkeleton is emitted alongside every non-empty review pack so host tools
// can feed code_digest directly into --record without manual copy or receipt locks.
type RecordSkeleton struct {
	CodeDigest string    `json:"code_digest"`
	Findings   []Finding `json:"findings"`
}

// OutputSummary is emitted to stdout when --output writes the full packet to disk.
type OutputSummary struct {
	Mode              string           `json:"mode"`
	Action            string           `json:"action"`
	Candidate         Candidate        `json:"candidate"`
	TargetRef         string           `json:"target_ref"`
	Branch            string           `json:"branch"`
	BranchKind        scope.BranchKind `json:"branch_kind"`
	CodeDigest        string           `json:"code_digest,omitempty"`
	PassGate          bool             `json:"pass_gate"`
	EmptyScope        bool             `json:"empty_scope"`
	NarrowDiagnostic  bool             `json:"narrow_diagnostic,omitempty"`
	SubmoduleDirty    bool             `json:"submodule_dirty,omitempty"`
	ChangedCount      int              `json:"changed_count"`
	ReferenceCount    int              `json:"reference_count"`
	UnchangedCount    int              `json:"unchanged_count"`
	GroupsCount       int              `json:"groups_count"`
	DiffBytes         int              `json:"diff_bytes"`
	BlockingOpenCount int              `json:"blocking_open_count"`
	OutputPath        string           `json:"output_path"`
	PacketSHA256      string           `json:"packet_sha256"`
	RecordSkeleton    *RecordSkeleton  `json:"record_skeleton,omitempty"`
}

// ApplicableRule describes a project review_rules file effective for the current review scope,
// loaded from the same candidate view (worktree W or HEAD H) hashed into code_digest.
type ApplicableRule struct {
	Path      string    `json:"path"`
	Mode      string    `json:"mode,omitempty"`
	OID       string    `json:"oid,omitempty"`
	Source    Candidate `json:"source,omitempty"`
	IsBinary  bool      `json:"is_binary,omitempty"`
	Oversized bool      `json:"oversized,omitempty"`
	Content   string    `json:"content,omitempty"`
}

// Report is the deterministic structured payload for mdf cr / code-review.
type Report struct {
	Mode                     string           `json:"mode"`
	Action                   string           `json:"action"`
	Candidate                Candidate        `json:"candidate"`
	TargetRef                string           `json:"target_ref"`
	Branch                   string           `json:"branch"`
	BranchKind               scope.BranchKind `json:"branch_kind"`
	DeliverySlug             string           `json:"delivery_slug,omitempty"`
	BaseOID                  string           `json:"base_oid,omitempty"`
	HeadOID                  string           `json:"head_oid,omitempty"`
	CodeDigest               string           `json:"code_digest,omitempty"`
	PassGate                 bool             `json:"pass_gate"`
	EmptyScope               bool             `json:"empty_scope"`
	NarrowDiagnostic         bool             `json:"narrow_diagnostic,omitempty"`
	SubmoduleDirty           bool             `json:"submodule_dirty,omitempty"`
	Recorded                 bool             `json:"recorded,omitempty"`
	Reason                   string           `json:"reason,omitempty"`
	NextAction               string           `json:"next_action,omitempty"`
	ChangedCount             int              `json:"changed_count"`
	ReferenceCount           int              `json:"reference_count"`
	UnchangedCount           int              `json:"unchanged_count"`
	DiffBytes                int              `json:"diff_bytes"`
	BlockingOpenCount        int              `json:"blocking_open_count"`
	Changed                  []ChangedFile    `json:"changed,omitempty"`
	Reference                []ReferenceFile  `json:"reference,omitempty"`
	ReviewRules              []ApplicableRule `json:"review_rules,omitempty"`
	ReviewRuleDiffs          []ChangedFile    `json:"review_rule_diffs,omitempty"`
	Groups                   []ReviewGroup    `json:"groups,omitempty"`
	ContractEdges            []ContractEdge   `json:"contract_edges,omitempty"`
	Telemetry                Telemetry        `json:"telemetry"`
	OpenFindings             []Finding        `json:"open_findings,omitempty"`
	Findings                 []Finding        `json:"findings,omitempty"`
	DeferredDisprovedSummary string           `json:"deferred_disproved_summary,omitempty"`
	RecordSkeleton           *RecordSkeleton  `json:"record_skeleton,omitempty"`
	Warnings                 []string         `json:"warnings,omitempty"`
}

// Run executes default or read-only incremental code review packaging.
func Run(ctx context.Context, opts Options) (Report, *dispatch.Hint, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cand := normalizeCandidate(opts.Candidate)
	if opts.ExplicitAgainst && opts.Probe.BaseState != gitprobe.BaseResolved {
		return Report{}, nil, gitprobe.BaseStateError(opts.Probe.BaseState, opts.EffectiveConfig.TargetRef)
	}

	resolved := resolveCandidateContext(opts, cand)
	rep := newBaseReport("pack", cand, opts, resolved)

	var (
		state         ReviewState
		stateWarnings []string
		err           error
	)
	if opts.PreloadedState != nil {
		state, stateWarnings, err = opts.PreloadedState.State, opts.PreloadedState.Warnings, opts.PreloadedState.Err
	} else {
		state, stateWarnings, err = loadReviewStateReadOnly(opts.Repo.CommonDir, opts.DeliverySlug)
	}
	if err != nil {
		return Report{}, nil, err
	}
	rep.Warnings = append(rep.Warnings, stateWarnings...)

	openFindings, blockingCount, deferredSummary := summarizeFindings(state.Findings)
	rep.OpenFindings = openFindings
	rep.BlockingOpenCount = blockingCount
	rep.DeferredDisprovedSummary = deferredSummary

	// EmptyScope fast path: 0ms pass when no historical blocking open findings remain.
	if resolved.candScope.EmptyScope {
		rep.EmptyScope = true
		if blockingCount == 0 {
			rep.Action = "noop_empty_scope"
			rep.PassGate = true
			return rep, nil, nil
		}
		rep.Action = "review_required"
		rep.PassGate = false
		rep.Reason = "blocking_findings"
		rep.NextAction = "fix_blocking_findings"
		openPaths := collectOpenFindingPaths(openFindings)
		allRuleRefs := collectRuleRefs(resolved.candTree, resolved.candCfg.ReviewRules)
		appPrefixes, appRules := pruneReviewRulesForPaths(openPaths, resolved.candCfg.ReviewRules, allRuleRefs, resolved.candCfg.Modules)
		rep.Warnings = append(rep.Warnings, missingRuleWarnings(appPrefixes, appRules)...)
		rep.ReviewRules = applicableRuleMetadata(appRules, cand)
		rep.Groups = []ReviewGroup{{
			ID:     "g01-recheck",
			Mode:   "recheck",
			Reason: "historical blocking open findings remain despite empty code delta",
			Paths:  openPaths,
		}}
		hint := buildDispatchHint(opts, resolved.candCfg, rep, nil)
		return rep, hint, nil
	}

	relContracts := pruneRelevantBaseContracts(resolved.candScope.Changed, resolved.candScope.BaseContracts, resolved.candCfg, resolved.baseCfg)
	relRulePrefixes, relReviewRules := pruneRelevantReviewRules(resolved.candScope.Changed, resolved.candCfg.ReviewRules, resolved.candScope.ReviewRules, resolved.candCfg.Modules)
	codeDigest := ComputeCodeDigest(resolved.candScope.Changed, relContracts, relRulePrefixes, relReviewRules)
	rep.CodeDigest = codeDigest
	rep.SubmoduleDirty = hasSubmoduleDirty(resolved.candScope.Changed)

	// Narrow diagnostic path filter (never writes store or cr-snapshot, never grants pass_gate).
	entries := resolved.candScope.Changed
	if opts.EffectiveConfig.NarrowDiagnostic {
		entries = filterNarrowEntries(entries, opts.EffectiveConfig.Overrides.NarrowPaths)
		rep.NarrowDiagnostic = true
	}

	// Fast path: already reviewed (only when full scope, not --full, not --read-only, no submodule dirty, no blocking open findings).
	if !opts.Full && !opts.ReadOnly && !opts.EffectiveConfig.NarrowDiagnostic &&
		!rep.SubmoduleDirty && blockingCount == 0 &&
		state.LastReviewed != nil && state.LastReviewed.CodeDigest == codeDigest {
		rep.Action = "already_reviewed"
		rep.PassGate = true
		rep.UnchangedCount = len(entries)
		return rep, nil, nil
	}

	var prevSnap *ReviewedSnapshot
	if !opts.Full && !opts.ReadOnly {
		prevSnap = state.LastReviewed
	}

	cls := resolved.classify(entries, relContracts, prevSnap, state.Findings, codeDigest)
	if err := populatePackDetails(ctx, opts, cand, resolved, prevSnap, cls, &rep); err != nil {
		return Report{}, nil, err
	}

	rep.Action = "review_required"
	rep.PassGate = false
	if !opts.EffectiveConfig.NarrowDiagnostic {
		rep.RecordSkeleton = &RecordSkeleton{
			CodeDigest: codeDigest,
			Findings:   []Finding{},
		}
	}

	// Write cr-snapshot/ only under strict guard conditions.
	if shouldWriteCRSnapshot(opts, cand) {
		snapDir := crSnapshotDir(opts.Repo.CommonDir, opts.DeliverySlug)
		writeDirtySnapshots(snapDir, opts.Repo.Root, opts.Probe.H, opts.Probe.W, resolved.candScope.Changed)
	}

	hint := buildDispatchHint(opts, resolved.candCfg, rep, cls.ChangedPaths())
	return rep, hint, nil
}

// CheckGate performs a read-only gate check against the recorded review state.
func CheckGate(ctx context.Context, opts Options) (Report, *dispatch.Hint, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cand := normalizeCandidate(opts.Candidate)
	if opts.Probe.BaseState != gitprobe.BaseResolved {
		return Report{}, nil, gitprobe.BaseStateError(opts.Probe.BaseState, opts.EffectiveConfig.TargetRef)
	}
	if opts.Projection.BranchKind == scope.BranchDeploy {
		return Report{}, nil, errcode.New(errcode.ErrWorktreeProtected, "cannot run mdf cr --check in protected deploy worktree")
	}

	resolved := resolveCandidateContext(opts, cand)
	rep := newBaseReport("check", cand, opts, resolved)

	state, stateWarnings, err := loadReviewStateReadOnly(opts.Repo.CommonDir, opts.DeliverySlug)
	if err != nil {
		return Report{}, nil, err
	}
	rep.Warnings = append(rep.Warnings, stateWarnings...)

	openFindings, blockingCount, deferredSummary := summarizeFindings(state.Findings)
	rep.OpenFindings = openFindings
	rep.Findings = state.Findings
	rep.BlockingOpenCount = blockingCount
	rep.DeferredDisprovedSummary = deferredSummary

	if resolved.candScope.EmptyScope {
		rep.EmptyScope = true
		if blockingCount == 0 {
			rep.Action = "noop_empty_scope"
			rep.PassGate = true
			return rep, nil, nil
		}
		rep.Action = "blocked"
		rep.PassGate = false
		rep.Reason = "blocking_findings"
		rep.NextAction = "fix_blocking_findings"
		openPaths := collectOpenFindingPaths(openFindings)
		allRuleRefs := collectRuleRefs(resolved.candTree, resolved.candCfg.ReviewRules)
		appPrefixes, appRules := pruneReviewRulesForPaths(openPaths, resolved.candCfg.ReviewRules, allRuleRefs, resolved.candCfg.Modules)
		rep.Warnings = append(rep.Warnings, missingRuleWarnings(appPrefixes, appRules)...)
		rep.ReviewRules = applicableRuleMetadata(appRules, cand)
		return rep, buildDispatchHint(opts, resolved.candCfg, rep, openPaths),
			errcode.New(ErrReviewBlocked, fmt.Sprintf("review gate blocked: %d blocking open finding(s)", blockingCount))
	}

	relContracts := pruneRelevantBaseContracts(resolved.candScope.Changed, resolved.candScope.BaseContracts, resolved.candCfg, resolved.baseCfg)
	relRulePrefixes, relReviewRules := pruneRelevantReviewRules(resolved.candScope.Changed, resolved.candCfg.ReviewRules, resolved.candScope.ReviewRules, resolved.candCfg.Modules)
	codeDigest := ComputeCodeDigest(resolved.candScope.Changed, relContracts, relRulePrefixes, relReviewRules)
	rep.CodeDigest = codeDigest
	rep.SubmoduleDirty = hasSubmoduleDirty(resolved.candScope.Changed)

	attachBlockedRules := func() {
		paths := unionPaths(entryPaths(resolved.candScope.Changed), collectOpenFindingPaths(openFindings))
		appPrefixes, appRules := pruneReviewRulesForPaths(paths, resolved.candCfg.ReviewRules, resolved.candScope.ReviewRules, resolved.candCfg.Modules)
		rep.Warnings = append(rep.Warnings, missingRuleWarnings(appPrefixes, appRules)...)
		rep.ReviewRules = applicableRuleMetadata(appRules, cand)
	}

	if opts.Projection.BranchKind == scope.BranchDetached {
		rep.Action = "blocked"
		rep.PassGate = false
		rep.Reason = "detached_head_unreviewed"
		rep.NextAction = "checkout_delivery_branch_and_review"
		attachBlockedRules()
		return rep, buildDispatchHint(opts, resolved.candCfg, rep, nil),
			errcode.New(ErrReviewBlocked, "review gate blocked: detached HEAD has non-empty changes without branch review record")
	}

	if rep.SubmoduleDirty {
		rep.Action = "blocked"
		rep.PassGate = false
		rep.Reason = "submodule_dirty"
		rep.NextAction = "clean_or_commit_submodule_then_review"
		attachBlockedRules()
		return rep, buildDispatchHint(opts, resolved.candCfg, rep, nil),
			errcode.New(ErrReviewBlocked, "review gate blocked: submodule has dirty working tree")
	}

	if state.LastReviewed == nil || state.LastReviewed.CodeDigest != codeDigest {
		rep.Action = "blocked"
		rep.PassGate = false
		if state.LastReviewed == nil {
			rep.Reason = "not_reviewed"
		} else {
			rep.Reason = "code_digest_mismatch"
		}
		rep.NextAction = "review_unreviewed_delta"
		attachBlockedRules()
		return rep, buildDispatchHint(opts, resolved.candCfg, rep, nil),
			errcode.New(ErrReviewBlocked, fmt.Sprintf("review gate blocked: %s", rep.Reason))
	}

	if blockingCount > 0 {
		rep.Action = "blocked"
		rep.PassGate = false
		rep.Reason = "blocking_findings"
		rep.NextAction = "fix_blocking_findings"
		attachBlockedRules()
		return rep, buildDispatchHint(opts, resolved.candCfg, rep, collectOpenFindingPaths(openFindings)),
			errcode.New(ErrReviewBlocked, fmt.Sprintf("review gate blocked: %d blocking open finding(s)", blockingCount))
	}

	rep.Action = "passed"
	rep.PassGate = true
	rep.UnchangedCount = len(resolved.candScope.Changed)
	return rep, nil, nil
}

// ValidateOutputPath validates --output <path> against repository and .git boundaries
// with zero filesystem writes.
func ValidateOutputPath(rawPath string, repo gitprobe.RepoInfo, readOnly bool) (string, error) {
	if strings.TrimSpace(rawPath) == "" {
		return "", errcode.New(errcode.ErrInvalidUsage, "flag --output requires a non-empty file path")
	}
	absOut, err := filepath.Abs(rawPath)
	if err != nil {
		return "", errcode.Wrap(errcode.ErrInvalidUsage, "resolve --output path", err)
	}
	if st, err := os.Stat(absOut); err == nil && st.IsDir() {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("--output path %q is an existing directory", rawPath))
	}

	canonOut := canonicalizePath(absOut)
	for _, forbidden := range []struct {
		label string
		dir   string
	}{
		{"git dir", repo.GitDir},
		{"git common dir", repo.CommonDir},
	} {
		if forbidden.dir == "" {
			continue
		}
		if pathWithinDir(canonOut, canonicalizePath(forbidden.dir)) {
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("--output path %q must not be inside %s", rawPath, forbidden.label))
		}
	}
	if readOnly && repo.Root != "" {
		if pathWithinDir(canonOut, canonicalizePath(repo.Root)) {
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("--output path %q must be outside repository root when --read-only is set", rawPath))
		}
	}
	return absOut, nil
}

// WriteOutputPacket atomically writes the JSON envelope to absOut using a same-directory temp file + Rename
// and returns the SHA-256 hex digest of the written bytes.
func WriteOutputPacket(absOut string, env dispatch.Envelope) (string, error) {
	if env.SchemaVersion == "" {
		env.SchemaVersion = dispatch.SchemaVersion
	}
	payload, err := marshalDeterministicJSON(env)
	if err != nil {
		return "", errcode.Wrap(errcode.ErrInternal, "marshal review packet", err)
	}
	dir := filepath.Dir(absOut)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", errcode.Wrap(errcode.ErrInternal, "create output directory", err)
	}
	tmp, err := os.CreateTemp(dir, ".mdf-cr-out-*")
	if err != nil {
		return "", errcode.Wrap(errcode.ErrInternal, "create output temp file", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(payload); err != nil {
		cleanup()
		return "", errcode.Wrap(errcode.ErrInternal, "write output temp file", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", errcode.Wrap(errcode.ErrInternal, "close output temp file", err)
	}
	if err := os.Rename(tmpName, absOut); err != nil {
		_ = os.Remove(tmpName)
		return "", errcode.Wrap(errcode.ErrInternal, "commit output file rename", err)
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

// BuildOutputSummary constructs the lightweight stdout summary for --output invocations.
func BuildOutputSummary(rep Report, absOut, packetSHA string) OutputSummary {
	return OutputSummary{
		Mode:              rep.Mode,
		Action:            rep.Action,
		Candidate:         rep.Candidate,
		TargetRef:         rep.TargetRef,
		Branch:            rep.Branch,
		BranchKind:        rep.BranchKind,
		CodeDigest:        rep.CodeDigest,
		PassGate:          rep.PassGate,
		EmptyScope:        rep.EmptyScope,
		NarrowDiagnostic:  rep.NarrowDiagnostic,
		SubmoduleDirty:    rep.SubmoduleDirty,
		ChangedCount:      rep.ChangedCount,
		ReferenceCount:    rep.ReferenceCount,
		UnchangedCount:    rep.UnchangedCount,
		GroupsCount:       len(rep.Groups),
		DiffBytes:         rep.DiffBytes,
		BlockingOpenCount: rep.BlockingOpenCount,
		OutputPath:        absOut,
		PacketSHA256:      packetSHA,
		RecordSkeleton:    rep.RecordSkeleton,
	}
}

type candidateContext struct {
	candTree  gitprobe.TreeView
	candScope scope.CodeReviewScope
	candCfg   config.RepoConfig
	baseCfg   config.RepoConfig
	warnings  []string
}

// When the stored digest changes without an attributable delta (e.g. after
// an upgrade), offer the current net diff instead of an empty review task.
func (r candidateContext) classify(entries []scope.CodeReviewEntry, contracts []scope.TreeRef, prev *ReviewedSnapshot, findings []Finding, digest string) classificationResult {
	cls := classifyIncremental(entries, r.candScope.Changed, contracts, r.candCfg, r.baseCfg, r.candScope.ReviewRules, prev, findings)
	if prev != nil && prev.CodeDigest != digest && len(entries) > 0 && len(cls.Changed) == 0 && len(cls.Reference) == 0 && len(entries) == len(r.candScope.Changed) {
		return classifyIncremental(entries, r.candScope.Changed, contracts, r.candCfg, r.baseCfg, r.candScope.ReviewRules, nil, findings)
	}
	return cls
}

func resolveCandidateContext(opts Options, cand Candidate) candidateContext {
	baseCfg, baseWarn := resolveBaseConfig(opts.Probe, opts.EffectiveConfig.Repo)
	var warnings []string
	if baseWarn != "" {
		warnings = append(warnings, baseWarn)
	}
	if cand == CandidateHead {
		headCfg, headWarn := resolveHeadConfig(opts.Probe, opts.EffectiveConfig.Repo, baseCfg)
		if headWarn != "" {
			warnings = append(warnings, headWarn)
		}
		return candidateContext{
			candTree:  opts.Probe.H,
			candScope: opts.Projection.Head.CodeReview,
			candCfg:   headCfg,
			baseCfg:   baseCfg,
			warnings:  warnings,
		}
	}
	return candidateContext{
		candTree:  opts.Probe.W,
		candScope: opts.Projection.Worktree.CodeReview,
		candCfg:   opts.EffectiveConfig.Repo,
		baseCfg:   baseCfg,
		warnings:  warnings,
	}
}

func resolveBaseConfig(probe gitprobe.ProbeResult, curCfg config.RepoConfig) (config.RepoConfig, string) {
	if blob, ok := probe.HistoryBlobs["B:.mdf/config.yaml"]; ok {
		parsed, err := config.ParseRepoConfigBytes(blob)
		if err != nil {
			return config.DefaultRepoConfig(), "historical .mdf/config.yaml at base commit is invalid; falling back to default config"
		}
		return parsed, ""
	}
	bEntry, bOK := probe.B.Get(".mdf/config.yaml")
	wEntry, wOK := probe.W.Get(".mdf/config.yaml")
	if bOK && wOK && bEntry.OID == wEntry.OID {
		return curCfg, ""
	}
	return config.DefaultRepoConfig(), ""
}

// resolveHeadConfig strictly isolates HEAD configuration from dirty/untracked W changes
// (matching scope.resolveHeadConfig semantics 100%).
func resolveHeadConfig(probe gitprobe.ProbeResult, curCfg, baseCfg config.RepoConfig) (config.RepoConfig, string) {
	if blob, ok := probe.HistoryBlobs["H:.mdf/config.yaml"]; ok {
		parsed, err := config.ParseRepoConfigBytes(blob)
		if err != nil {
			return config.DefaultRepoConfig(), "historical .mdf/config.yaml at HEAD is invalid; falling back to default config"
		}
		return parsed, ""
	}
	hEntry, hOK := probe.H.Get(".mdf/config.yaml")
	wEntry, wOK := probe.W.Get(".mdf/config.yaml")
	if (!hOK && !wOK) || (hOK && wOK && hEntry.OID == wEntry.OID) {
		return curCfg, ""
	}
	bEntry, bOK := probe.B.Get(".mdf/config.yaml")
	if hOK && bOK && hEntry.OID == bEntry.OID {
		return baseCfg, ""
	}
	return config.DefaultRepoConfig(), ""
}

func normalizeCandidate(c Candidate) Candidate {
	if c == CandidateHead {
		return CandidateHead
	}
	return CandidateWorktree
}

func newBaseReport(mode string, cand Candidate, opts Options, resolved candidateContext) Report {
	return Report{
		Mode:         mode,
		Candidate:    cand,
		TargetRef:    opts.EffectiveConfig.TargetRef,
		Branch:       opts.Probe.Branch,
		BranchKind:   opts.Projection.BranchKind,
		DeliverySlug: opts.DeliverySlug,
		BaseOID:      opts.Probe.BaseOID,
		HeadOID:      opts.Probe.HeadOID,
		Warnings:     append([]string(nil), resolved.warnings...),
	}
}

func filterNarrowEntries(entries []scope.CodeReviewEntry, narrowPaths []string) []scope.CodeReviewEntry {
	if len(narrowPaths) == 0 {
		return entries
	}
	out := make([]scope.CodeReviewEntry, 0, len(entries))
	for _, e := range entries {
		if scope.MatchesAnyPrefix(e.Path, narrowPaths) {
			out = append(out, e)
		}
	}
	return out
}

func hasSubmoduleDirty(entries []scope.CodeReviewEntry) bool {
	for _, e := range entries {
		if e.SubmoduleDirty {
			return true
		}
	}
	return false
}

func shouldWriteCRSnapshot(opts Options, cand Candidate) bool {
	return !opts.ReadOnly &&
		!opts.EffectiveConfig.NarrowDiagnostic &&
		cand == CandidateWorktree &&
		opts.Projection.BranchKind == scope.BranchDelivery &&
		opts.DeliverySlug != "" &&
		opts.Repo.CommonDir != ""
}

func populatePackDetails(
	ctx context.Context,
	opts Options,
	cand Candidate,
	resolved candidateContext,
	prevSnap *ReviewedSnapshot,
	cls classificationResult,
	rep *Report,
) error {
	reader := opts.BatchReader
	if reader == nil {
		reader = execBatchObjectReader{}
	}
	var snapDir string
	if cand == CandidateWorktree && opts.DeliverySlug != "" && opts.Repo.CommonDir != "" {
		snapDir = crSnapshotDir(opts.Repo.CommonDir, opts.DeliverySlug)
	}

	activePaths := activeRulePaths(cls.Changed, cls.Reference, rep.OpenFindings)
	appPrefixes, appRules := pruneReviewRulesForPaths(activePaths, resolved.candCfg.ReviewRules, resolved.candScope.ReviewRules, resolved.candCfg.Modules)
	rep.Warnings = append(rep.Warnings, missingRuleWarnings(appPrefixes, appRules)...)

	changedFiles, ruleDiffs, applicableOut, totalDiffBytes, err := buildDiffs(
		ctx,
		reader,
		opts.Repo.Root,
		cand,
		opts.Probe.H,
		opts.Probe.W,
		snapDir,
		cls.Changed,
		cls.ChangedRuleDiffs,
		appRules,
		prevSnap,
	)
	if err != nil {
		return err
	}

	rep.Changed = changedFiles
	rep.Reference = cls.Reference
	rep.ReviewRules = applicableOut
	rep.ReviewRuleDiffs = ruleDiffs
	rep.ChangedCount = len(changedFiles)
	rep.ReferenceCount = len(cls.Reference)
	rep.UnchangedCount = cls.UnchangedCount
	rep.DiffBytes = totalDiffBytes

	reviewers := resolveAvailableReviewers(opts, resolved.candCfg)
	rep.Groups = buildReviewGroups(changedFiles, cls.Reference, rep.OpenFindings, resolved.candCfg, reviewers, opts.ExplicitReviewers && opts.Reviewers > 1)
	rep.ContractEdges = buildContractEdges(changedFiles, cls.Reference, cls.UpstreamChangedContracts, resolved.candCfg, resolved.baseCfg, rep.Groups)
	rep.Telemetry = computeTelemetry(changedFiles, resolved.candCfg.TrustBoundaries)
	return nil
}

func resolveAvailableReviewers(opts Options, candCfg config.RepoConfig) int {
	if opts.Reviewers > 0 {
		return opts.Reviewers
	}
	if n := len(opts.EffectiveConfig.User.Stages["code_review"]); n > 0 {
		return n
	}
	if candCfg.ReviewPolicy.MinReviewers > 0 {
		return candCfg.ReviewPolicy.MinReviewers
	}
	return 1
}

func buildDispatchHint(opts Options, candCfg config.RepoConfig, rep Report, scopePaths []string) *dispatch.Hint {
	agents := make([]dispatch.AgentPref, 0, len(opts.EffectiveConfig.User.Stages["code_review"]))
	for _, p := range opts.EffectiveConfig.User.Stages["code_review"] {
		agents = append(agents, dispatch.AgentPref{
			Harness: p.Harness,
			Model:   p.Model,
			Effort:  p.Effort,
		})
	}
	if opts.ModelHint != "" {
		if len(agents) == 0 {
			agents = []dispatch.AgentPref{{Harness: "host", Model: opts.ModelHint}}
		} else {
			for i := range agents {
				agents[i].Model = opts.ModelHint
			}
		}
	}
	disclosure := "Independent reviewer must remain strictly read-only (no edits, no test runs). If host lacks independent subagents, disclose single-agent review honestly."
	if candCfg.ReviewPolicy.RequireIndependent {
		disclosure += " Repo review_policy requires independent review."
	}
	if rep.DeferredDisprovedSummary != "" {
		disclosure += " Prior deferred/disproved (do not re-raise without new facts): " + rep.DeferredDisprovedSummary
	}
	paths := append([]string(nil), scopePaths...)
	if len(paths) == 0 {
		seen := make(map[string]struct{}, len(rep.Reference)+len(rep.OpenFindings))
		for _, r := range rep.Reference {
			if r.Path != "" {
				seen[r.Path] = struct{}{}
			}
		}
		for _, p := range collectOpenFindingPaths(rep.OpenFindings) {
			seen[p] = struct{}{}
		}
		paths = sortedMapKeys(seen)
	} else {
		sort.Strings(paths)
	}
	return &dispatch.Hint{
		Role:           "code_review",
		Scope:          paths,
		Rules:          applicableRulePaths(rep.ReviewRules),
		ReadOnly:       true,
		Agents:         agents,
		DisclosureRule: disclosure,
	}
}

func collectRuleRefs(tree gitprobe.TreeView, prefixes []string) []scope.TreeRef {
	if len(prefixes) == 0 {
		return nil
	}
	seen := make(map[string]scope.TreeRef)
	for _, pref := range sortedUniqueStrings(prefixes) {
		tree.ForEachPrefix(pref, func(p string, e gitprobe.TreeEntry) {
			seen[p] = scope.TreeRef{Path: p, Mode: e.Mode, OID: e.OID}
		})
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]scope.TreeRef, 0, len(seen))
	for _, ref := range seen {
		out = append(out, ref)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func missingRuleWarnings(prefixes []string, rules []scope.TreeRef) []string {
	var warnings []string
	for _, pref := range sortedUniqueStrings(prefixes) {
		matched := false
		for _, r := range rules {
			if scope.PathMatchesPrefix(r.Path, pref) {
				matched = true
				break
			}
		}
		if !matched {
			warnings = append(warnings, fmt.Sprintf("review_rules entry %q matches no files", pref))
		}
	}
	return warnings
}

func activeRulePaths(changed []classifiedEntry, refs []ReferenceFile, openFindings []Finding) []string {
	seen := make(map[string]struct{}, len(changed)+len(refs)+len(openFindings))
	for _, ch := range changed {
		if ch.Entry.Path != "" {
			seen[ch.Entry.Path] = struct{}{}
		}
	}
	for _, r := range refs {
		if r.Path != "" {
			seen[r.Path] = struct{}{}
		}
	}
	for _, f := range openFindings {
		if f.Path != "" {
			seen[f.Path] = struct{}{}
		}
	}
	return sortedMapKeys(seen)
}

func entryPaths(entries []scope.CodeReviewEntry) []string {
	if len(entries) == 0 {
		return nil
	}
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Path
	}
	return out
}

func unionPaths(a, b []string) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	for _, p := range a {
		if p != "" {
			seen[p] = struct{}{}
		}
	}
	for _, p := range b {
		if p != "" {
			seen[p] = struct{}{}
		}
	}
	return sortedMapKeys(seen)
}

func applicableRuleMetadata(rules []scope.TreeRef, cand Candidate) []ApplicableRule {
	if len(rules) == 0 {
		return nil
	}
	out := make([]ApplicableRule, len(rules))
	for i, r := range rules {
		out[i] = ApplicableRule{
			Path:   r.Path,
			Mode:   r.Mode,
			OID:    r.OID,
			Source: cand,
		}
	}
	return out
}

func applicableRulePaths(rules []ApplicableRule) []string {
	if len(rules) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(rules))
	for _, r := range rules {
		if r.Path != "" {
			seen[r.Path] = struct{}{}
		}
	}
	return sortedMapKeys(seen)
}

func collectOpenFindingPaths(open []Finding) []string {
	seen := make(map[string]struct{}, len(open))
	for _, f := range open {
		if f.Path != "" {
			seen[f.Path] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func marshalDeterministicJSON(v any) ([]byte, error) {
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return []byte(buf.String()), nil
}

func canonicalizePath(absPath string) string {
	clean := filepath.Clean(absPath)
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

func pathWithinDir(target, dir string) bool {
	if target == dir {
		return true
	}
	rel, err := filepath.Rel(dir, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func nowUTC(nowFn func() time.Time) string {
	if nowFn != nil {
		return nowFn().UTC().Format(time.RFC3339)
	}
	return time.Now().UTC().Format(time.RFC3339)
}
