package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/store"
)

// FindingStatus is one of the 4 allowed finding lifecycle states.
type FindingStatus string

const (
	FindingOpen      FindingStatus = "open"
	FindingResolved  FindingStatus = "resolved"
	FindingDeferred  FindingStatus = "deferred"
	FindingDisproved FindingStatus = "disproved"
)

// FindingSeverity is one of P0..P3.
type FindingSeverity string

const (
	SeverityP0 FindingSeverity = "P0"
	SeverityP1 FindingSeverity = "P1"
	SeverityP2 FindingSeverity = "P2"
	SeverityP3 FindingSeverity = "P3"
)

// Finding records one adversarial code review finding.
type Finding struct {
	ID        string          `json:"id"`
	Status    FindingStatus   `json:"status"`
	Severity  FindingSeverity `json:"severity"`
	MustFix   bool            `json:"must_fix,omitempty"`
	Path      string          `json:"path"`
	Line      int             `json:"line,omitempty"`
	Summary   string          `json:"summary"`
	Rationale string          `json:"rationale,omitempty"`
	UpdatedAt string          `json:"updated_at,omitempty"`
}

// RecordInput is the strict JSON input schema for mdf cr --record.
type RecordInput struct {
	CodeDigest string    `json:"code_digest,omitempty"`
	Findings   []Finding `json:"findings"`
}

// IsBlocking implements the sole exact blocking predicate:
// open && (P0 || P1 || must_fix).
func IsBlocking(f Finding) bool {
	return f.Status == FindingOpen && (f.Severity == SeverityP0 || f.Severity == SeverityP1 || f.MustFix)
}

// DecodeRecordInput strictly decodes and validates RecordInput (unknown fields, trailing tokens,
// invalid enums, duplicate/empty IDs, escaping paths, and negative line numbers return ERR_INVALID_USAGE).
func DecodeRecordInput(r io.Reader) (RecordInput, error) {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()

	var in RecordInput
	if err := dec.Decode(&in); err != nil {
		return RecordInput{}, errcode.Wrap(errcode.ErrInvalidUsage, "invalid --record JSON payload", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return RecordInput{}, errcode.New(errcode.ErrInvalidUsage, "invalid --record JSON payload: unexpected trailing data")
	}

	seenIDs := make(map[string]struct{}, len(in.Findings))
	for i := range in.Findings {
		f := &in.Findings[i]
		f.ID = strings.TrimSpace(f.ID)
		if f.ID == "" {
			return RecordInput{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("finding[%d]: id must not be empty", i))
		}
		if _, dup := seenIDs[f.ID]; dup {
			return RecordInput{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("finding[%d]: duplicate finding id %q", i, f.ID))
		}
		seenIDs[f.ID] = struct{}{}

		switch f.Status {
		case FindingOpen, FindingResolved, FindingDeferred, FindingDisproved:
		default:
			return RecordInput{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("finding %q: invalid status %q", f.ID, f.Status))
		}
		switch f.Severity {
		case SeverityP0, SeverityP1, SeverityP2, SeverityP3:
		default:
			return RecordInput{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("finding %q: invalid severity %q", f.ID, f.Severity))
		}
		normPath, err := config.NormalizeRepoPath(f.Path)
		if err != nil {
			return RecordInput{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("finding %q: invalid path %q", f.ID, f.Path))
		}
		f.Path = normPath
		if f.Line < 0 {
			return RecordInput{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("finding %q: line must be >= 0, got %d", f.ID, f.Line))
		}
	}
	return in, nil
}

// Record applies the 5-branch deadlock-free anti-false-green state machine (R1–R5) for mdf cr --record.
func Record(ctx context.Context, opts Options, input RecordInput) (Report, *dispatch.Hint, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cand := normalizeCandidate(opts.Candidate)
	if opts.Probe.BaseState != gitprobe.BaseResolved {
		return Report{}, nil, gitprobe.BaseStateError(opts.Probe.BaseState, opts.EffectiveConfig.TargetRef)
	}
	if opts.Projection.BranchKind == scope.BranchDeploy || opts.Projection.BranchKind == scope.BranchDetached {
		return Report{}, nil, errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot run mdf cr --record in %s worktree", opts.Projection.BranchKind))
	}
	if opts.DeliverySlug == "" {
		return Report{}, nil, errcode.New(errcode.ErrWorktreeProtected, "cannot run mdf cr --record without a named delivery branch")
	}

	resolved := resolveCandidateContext(opts, cand)
	rep := newBaseReport("record", cand, opts, resolved)
	now := nowUTC(opts.Now)

	// R1: EmptyScope == true
	if resolved.candScope.EmptyScope {
		rep.EmptyScope = true
		var finalFindings []Finding
		if len(input.Findings) == 0 {
			state, warns, err := loadReviewStateReadOnly(opts.Repo.CommonDir, opts.DeliverySlug)
			if err != nil {
				return Report{}, nil, err
			}
			rep.Warnings = append(rep.Warnings, warns...)
			finalFindings = state.Findings
		} else {
			merged, warns, err := persistReviewUpdate(opts.Repo.CommonDir, opts.DeliverySlug, input.Findings, nil, now)
			if err != nil {
				return Report{}, nil, err
			}
			rep.Warnings = append(rep.Warnings, warns...)
			rep.Recorded = true
			finalFindings = merged.Findings
		}
		open, blocking := applyFindingSummary(&rep, finalFindings)
		if blocking == 0 {
			rep.Action = "noop_empty_scope"
			rep.PassGate = true
			return rep, nil, nil
		}
		openPaths := collectOpenFindingPaths(open)
		allRuleRefs := collectRuleRefs(resolved.candTree, resolved.candCfg.ReviewRules)
		appPrefixes, appRules := pruneReviewRulesForPaths(openPaths, resolved.candCfg.ReviewRules, allRuleRefs, resolved.candCfg.Modules)
		rep.Warnings = append(rep.Warnings, missingRuleWarnings(appPrefixes, appRules)...)
		rep.ReviewRules = applicableRuleMetadata(appRules, cand)
		return blockedReport(opts, resolved.candCfg, rep, "blocking_findings", "fix_blocking_findings",
			openPaths, fmt.Sprintf("review record blocked: %d blocking open finding(s)", blocking))
	}

	relContracts := pruneRelevantBaseContracts(resolved.candScope.Changed, resolved.candScope.BaseContracts, resolved.candCfg, resolved.baseCfg)
	relRulePrefixes, relReviewRules := pruneRelevantReviewRules(resolved.candScope.Changed, resolved.candCfg.ReviewRules, resolved.candScope.ReviewRules, resolved.candCfg.Modules)
	currentDigest := ComputeCodeDigest(resolved.candScope.Changed, relContracts, relRulePrefixes, relReviewRules)
	rep.CodeDigest = currentDigest
	rep.SubmoduleDirty = hasSubmoduleDirty(resolved.candScope.Changed)

	// R2: !EmptyScope && (missing or mismatched code_digest) -> ZERO writes to <slug>.json;
	// return ERR_REVIEW_BLOCKED with current unreviewed delta for seamless continuation (SOUL §2.3).
	if input.CodeDigest == "" || input.CodeDigest != currentDigest {
		state, warns, err := loadReviewStateReadOnly(opts.Repo.CommonDir, opts.DeliverySlug)
		if err != nil {
			return Report{}, nil, err
		}
		rep.Warnings = append(rep.Warnings, warns...)
		applyFindingSummary(&rep, state.Findings)

		cls := resolved.classify(resolved.candScope.Changed, relContracts, state.LastReviewed, state.Findings, currentDigest)
		if err := populatePackDetails(ctx, opts, cand, resolved, state.LastReviewed, cls, &rep); err != nil {
			return Report{}, nil, err
		}
		rep.Action = "review_required"
		rep.Recorded = false
		rep.PassGate = false
		if input.CodeDigest == "" {
			rep.Reason = "code_digest_missing"
		} else {
			rep.Reason = "code_digest_mismatch"
		}
		rep.NextAction = "review_unreviewed_delta"
		rep.RecordSkeleton = &RecordSkeleton{
			CodeDigest: currentDigest,
			Findings:   []Finding{},
		}
		hint := buildDispatchHint(opts, resolved.candCfg, rep, cls.ChangedPaths())
		return rep, hint, errcode.New(ErrReviewBlocked, fmt.Sprintf("review record rejected drift (%s): current code_digest is %s", rep.Reason, currentDigest))
	}

	// R3: SubmoduleDirty == true -> persist findings, NEVER advance last_reviewed, return ERR_REVIEW_BLOCKED.
	if rep.SubmoduleDirty {
		merged, warns, err := persistReviewUpdate(opts.Repo.CommonDir, opts.DeliverySlug, input.Findings, nil, now)
		if err != nil {
			return Report{}, nil, err
		}
		rep.Warnings = append(rep.Warnings, warns...)
		open, _ := applyFindingSummary(&rep, merged.Findings)
		paths := unionPaths(entryPaths(resolved.candScope.Changed), collectOpenFindingPaths(open))
		appPrefixes, appRules := pruneReviewRulesForPaths(paths, resolved.candCfg.ReviewRules, resolved.candScope.ReviewRules, resolved.candCfg.Modules)
		rep.Warnings = append(rep.Warnings, missingRuleWarnings(appPrefixes, appRules)...)
		rep.ReviewRules = applicableRuleMetadata(appRules, cand)
		rep.Recorded = true
		return blockedReport(opts, resolved.candCfg, rep, "submodule_dirty", "clean_or_commit_submodule_then_review",
			nil, "review record blocked: submodule has dirty working tree")
	}

	// R4 / R5: matching code_digest & !SubmoduleDirty -> upsert findings + update last_reviewed + prune stale snapshots.
	snap := &ReviewedSnapshot{
		CodeDigest:    currentDigest,
		BaseOID:       opts.Probe.BaseOID,
		TargetRef:     opts.EffectiveConfig.TargetRef,
		Candidate:     cand,
		Entries:       append([]scope.CodeReviewEntry(nil), resolved.candScope.Changed...),
		BaseContracts: relContracts,
		ReviewRules:   relReviewRules,
		RulePrefixes:  relRulePrefixes,
		UpdatedAt:     now,
	}
	merged, warns, err := persistReviewUpdate(opts.Repo.CommonDir, opts.DeliverySlug, input.Findings, snap, now)
	if err != nil {
		return Report{}, nil, err
	}
	rep.Warnings = append(rep.Warnings, warns...)

	// Prune stale cr-snapshot files not needed by the newly recorded snapshot.
	keepOIDs := make(map[string]struct{}, len(snap.Entries))
	for _, e := range snap.Entries {
		if e.CandOID != "" {
			keepOIDs[e.CandOID] = struct{}{}
		}
	}
	pruneStaleSnapshots(crSnapshotDir(opts.Repo.CommonDir, opts.DeliverySlug), keepOIDs)

	open, blocking := applyFindingSummary(&rep, merged.Findings)
	rep.Recorded = true
	if blocking > 0 {
		openPaths := collectOpenFindingPaths(open)
		paths := unionPaths(entryPaths(resolved.candScope.Changed), openPaths)
		appPrefixes, appRules := pruneReviewRulesForPaths(paths, resolved.candCfg.ReviewRules, resolved.candScope.ReviewRules, resolved.candCfg.Modules)
		rep.Warnings = append(rep.Warnings, missingRuleWarnings(appPrefixes, appRules)...)
		rep.ReviewRules = applicableRuleMetadata(appRules, cand)
		return blockedReport(opts, resolved.candCfg, rep, "blocking_findings", "fix_blocking_findings",
			openPaths, fmt.Sprintf("review recorded with %d blocking open finding(s)", blocking))
	}

	rep.Action = "recorded"
	rep.PassGate = true
	return rep, nil, nil
}

func applyFindingSummary(rep *Report, findings []Finding) ([]Finding, int) {
	open, blocking, summary := summarizeFindings(findings)
	rep.Findings = findings
	rep.OpenFindings = open
	rep.BlockingOpenCount = blocking
	rep.DeferredDisprovedSummary = summary
	return open, blocking
}

func blockedReport(opts Options, candCfg config.RepoConfig, rep Report, reason, nextAction string, scopePaths []string, msg string) (Report, *dispatch.Hint, error) {
	rep.Action = "blocked"
	rep.PassGate = false
	rep.Reason = reason
	rep.NextAction = nextAction
	return rep, buildDispatchHint(opts, candCfg, rep, scopePaths), errcode.New(ErrReviewBlocked, msg)
}

func persistReviewUpdate(commonDir, slug string, incoming []Finding, newSnap *ReviewedSnapshot, now string) (ReviewState, []string, error) {
	st, err := store.Open(commonDir, slug)
	if err != nil {
		return ReviewState{}, nil, err
	}
	var finalState ReviewState
	var warns []string
	rebuilt, err := st.UpdateSection(reviewSectionName, func(existing json.RawMessage, existed bool) (json.RawMessage, error) {
		state := ReviewState{Version: reviewStateVersion}
		if existed && len(existing) > 0 {
			if uErr := json.Unmarshal(existing, &state); uErr != nil {
				warns = append(warns, "review section JSON corrupted; rebuilt during record")
				state = ReviewState{Version: reviewStateVersion}
			}
		}
		if state.Version == 0 {
			state.Version = reviewStateVersion
		}
		state.Findings = upsertFindings(state.Findings, incoming, now)
		if newSnap != nil {
			state.LastReviewed = newSnap
		}
		finalState = state
		raw, mErr := json.Marshal(state)
		if mErr != nil {
			return nil, errcode.Wrap(errcode.ErrInternal, "marshal review state", mErr)
		}
		return raw, nil
	})
	if err != nil {
		return ReviewState{}, nil, err
	}
	if rebuilt {
		warns = append(warns, "delivery state JSON corrupted; rebuilt during record")
	}
	return finalState, warns, nil
}

func upsertFindings(existing, incoming []Finding, now string) []Finding {
	byID := make(map[string]Finding, len(existing)+len(incoming))
	for _, f := range existing {
		byID[f.ID] = f
	}
	for _, f := range incoming {
		if f.UpdatedAt == "" {
			f.UpdatedAt = now
		}
		byID[f.ID] = f
	}
	out := make([]Finding, 0, len(byID))
	for _, f := range byID {
		out = append(out, f)
	}
	sortFindings(out)
	return out
}

func summarizeFindings(findings []Finding) (open []Finding, blockingCount int, deferredDisprovedSummary string) {
	sorted := append([]Finding(nil), findings...)
	sortFindings(sorted)
	var ddParts []string
	for _, f := range sorted {
		switch f.Status {
		case FindingOpen:
			open = append(open, f)
			if IsBlocking(f) {
				blockingCount++
			}
		case FindingDeferred, FindingDisproved:
			summaryText := strings.ReplaceAll(strings.TrimSpace(f.Summary), "\n", " ")
			ddParts = append(ddParts, fmt.Sprintf("%s(%s,%s): %s", f.ID, f.Status, f.Severity, summaryText))
		}
	}
	if len(ddParts) == 0 {
		return open, blockingCount, ""
	}
	joined := strings.Join(ddParts, "; ")
	const maxSummaryBytes = 512
	if len(joined) <= maxSummaryBytes {
		return open, blockingCount, joined
	}
	suffix := fmt.Sprintf("... (%d total)", len(ddParts))
	budget := maxSummaryBytes - len(suffix)
	if budget < 0 {
		budget = 0
	}
	cut := truncateUTF8(joined, budget)
	return open, blockingCount, cut + suffix
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}
