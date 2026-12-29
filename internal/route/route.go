package route

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/check"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/fact"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/pr"
	"github.com/no7mks/mdf/internal/release"
	"github.com/no7mks/mdf/internal/review"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/verify"
	"github.com/no7mks/mdf/internal/worktree"
)

// Stage identifies one canonical stage in the single MDF v4 delivery sequence (§8.2).
type Stage string

const (
	StageStart        Stage = "start"
	StageDesign       Stage = "design"
	StageDesignReview Stage = "design-review"
	StageImplement    Stage = "implement"
	StageVerify       Stage = "verify"
	StageCodeReview   Stage = "code-review"
	StagePreFinish    Stage = "pre-finish"
	StageFact         Stage = "fact"
	StageConsolidate  Stage = "consolidate"
	StageCheck        Stage = "check"
	StagePublish      Stage = "publish"
	StagePR           Stage = "pr"
	StageMerge        Stage = "merge"
	StageCloseOut     Stage = "close-out"
	StageDone         Stage = "done"
)

var stageOrder = map[Stage]int{
	StageStart:        0,
	StageDesign:       1,
	StageDesignReview: 2,
	StageImplement:    3,
	StageVerify:       4,
	StageCodeReview:   5,
	StagePreFinish:    6,
	StageFact:         7,
	StageConsolidate:  8,
	StageCheck:        9,
	StagePublish:      10,
	StagePR:           10,
	StageMerge:        10,
	StageCloseOut:     11,
	StageDone:         12,
}

var releaseStageOrder = map[Stage]int{
	StageStart:       0,
	StageConsolidate: 1,
	StageVerify:      2,
	StageCodeReview:  3,
	StagePreFinish:   4,
	StageFact:        5,
	StageCheck:       6,
	StagePublish:     7,
	StagePR:          8,
	StageMerge:       8,
	StageCloseOut:    9,
	StageDone:        10,
}

// NormalizeStage maps canonical stage names and familiar aliases to a Stage constant.
func NormalizeStage(raw string) (Stage, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "start":
		return StageStart, nil
	case "design":
		return StageDesign, nil
	case "design-review", "design_review":
		return StageDesignReview, nil
	case "implement", "impl":
		return StageImplement, nil
	case "verify":
		return StageVerify, nil
	case "code-review", "code_review", "cr":
		return StageCodeReview, nil
	case "pre-finish", "pre_finish":
		return StagePreFinish, nil
	case "fact", "fa", "fact-audit", "fact_audit", "fu", "fact-update", "fact_update":
		return StageFact, nil
	case "consolidate":
		return StageConsolidate, nil
	case "check", "validate":
		return StageCheck, nil
	case "publish":
		return StagePublish, nil
	case "pr":
		return StagePR, nil
	case "merge":
		return StageMerge, nil
	case "close-out", "close_out", "closeout":
		return StageCloseOut, nil
	case "done":
		return StageDone, nil
	default:
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown stage %q", raw))
	}
}

// StageOrdinal returns the monotonic ordinal of s for --until exclusive comparisons.
func StageOrdinal(s Stage) int {
	if ord, ok := stageOrder[s]; ok {
		return ord
	}
	return -1
}

// StageOrdinalForFlow returns the monotonic ordinal of s under flow ("normal" or "release").
func StageOrdinalForFlow(flow string, s Stage) int {
	if flow == "release" {
		if ord, ok := releaseStageOrder[s]; ok {
			return ord
		}
		return -1
	}
	return StageOrdinal(s)
}

// EvalMode selects the evaluation contract of route.Evaluate.
type EvalMode string

const (
	// ModeStatus powers `mdf status`: zero doc scan before all 3 domains pass; pin mismatch
	// and unresolved base surface as non-fatal gate states/warnings.
	ModeStatus EvalMode = "status"
	// ModeAdvance powers `mdf next` and `mdf deliver`: strict BaseState & pin enforcement,
	// evaluates W first then transitions to H when W is green.
	ModeAdvance EvalMode = "advance"
	// ModeGateH powers `mdf pr` and `mdf merge`: strictly evaluates Candidate H + final check.
	ModeGateH EvalMode = "gate_h"
)

// GateStatus summarizes the deterministic status of one quality gate domain.
type GateStatus string

const (
	GateEmpty      GateStatus = "empty"
	GatePassed     GateStatus = "passed"
	GatePending    GateStatus = "pending"
	GateBlocked    GateStatus = "blocked"
	GateSkipped    GateStatus = "skipped"
	GateBypassedRM GateStatus = "bypassed_remote_merged"
)

// IsSatisfied reports whether the gate does not block advancing past this domain.
func (g GateStatus) IsSatisfied() bool {
	return g == GateEmpty || g == GatePassed || g == GateSkipped || g == GateBypassedRM
}

// DomainGate captures one domain's evaluated gate state.
type DomainGate struct {
	Status             GateStatus                 `json:"status"`
	Candidate          string                     `json:"candidate,omitempty"`
	Cached             bool                       `json:"cached,omitempty"`
	Digest             string                     `json:"digest,omitempty"`
	Reason             string                     `json:"reason,omitempty"`
	MissingModules     []string                   `json:"missing_modules,omitempty"`
	UnmetRequiredTests []verify.RequiredTestIssue `json:"unmet_required_tests,omitempty"`
	FailureLogs        []verify.FailureLogRef     `json:"failure_logs,omitempty"`
	FindingsCount      int                        `json:"findings_count,omitempty"`
	DurationMs         int64                      `json:"duration_ms,omitempty"`
	Skip               *SkipRecord                `json:"skip,omitempty"`
}

// Input configures a single pure read-only route.Evaluate call.
type Input struct {
	Mode                 EvalMode
	Repo                 gitprobe.RepoInfo
	EffectiveConfig      config.EffectiveConfig
	Probe                gitprobe.ProbeResult
	Projection           scope.Projection
	DeliverySlug         string
	Until                Stage
	RemoteLanding        *pr.LandingState
	RequiredTests        map[string][]string
	RequireFreshExternal bool
	FreshExternalDigests map[string]string
	PreFinishHandled     bool
	GitRunner            gitprobe.GitRunner
	Loader               *fact.BlobLoader
}

// ReleaseRouteInfo exposes release-branch cutpoint, publish-lock, and manual confirmation metadata on Plan.
type ReleaseRouteInfo struct {
	Version               string   `json:"version"`
	CutpointOID           string   `json:"cutpoint_oid,omitempty"`
	PublishedCommit       string   `json:"published_commit,omitempty"`
	PublishedTagOID       string   `json:"published_tag_oid,omitempty"`
	ManualItems           []string `json:"manual_items,omitempty"`
	ManualConfirmed       bool     `json:"manual_confirmed,omitempty"`
	ManualDigest          string   `json:"manual_digest,omitempty"`
	ManualConfirmationCommand string   `json:"manual_confirmation_command,omitempty"`
}

// Plan is the unified deterministic routing output consumed by status, next, deliver, pr, and merge.
type Plan struct {
	Mode               EvalMode          `json:"mode"`
	Flow               string            `json:"flow"`
	Release            *ReleaseRouteInfo `json:"release,omitempty"`
	Candidate          string            `json:"candidate"`
	Branch             string            `json:"branch"`
	BranchKind         scope.BranchKind  `json:"branch_kind"`
	TargetRef          string            `json:"target_ref"`
	MergeMode          string            `json:"merge_mode"`
	RemoteMerged       bool              `json:"remote_merged,omitempty"`
	NextStage          Stage             `json:"next_stage"`
	NextAction         string            `json:"next_action,omitempty"`
	BlockReason        string            `json:"block_reason,omitempty"`
	StoppedUntil       bool              `json:"stopped_until,omitempty"`
	FinalCheckMs       int64             `json:"final_check_ms,omitempty"`
	RelevantWHDiverged []string          `json:"relevant_wh_diverged,omitempty"`
	Verify             DomainGate        `json:"verify"`
	CodeReview         DomainGate        `json:"code_review"`
	PreFinish          *DomainGate       `json:"pre_finish,omitempty"`
	Fact               DomainGate        `json:"fact"`
	Check              DomainGate        `json:"check"`
	CheckFindings      []check.Finding   `json:"check_findings,omitempty"`
	Stall              *StallTracker     `json:"stall,omitempty"`
	DispatchHint       *dispatch.Hint    `json:"dispatch_hint,omitempty"`
	Warnings           []string          `json:"warnings,omitempty"`
}

// Evaluate is the single pure read-only routing function shared by status, next, deliver, pr, and merge.
// It performs ZERO disk writes (StallTracker and SkipRecord persistence remain strictly in the CLI layer).
func Evaluate(ctx context.Context, in Input) (Plan, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	mode := in.Mode
	if mode == "" {
		mode = ModeStatus
	}

	slug := in.DeliverySlug
	if slug == "" && in.Probe.Branch != "" {
		if s, err := worktree.DeriveSlug(in.Probe.Branch); err == nil {
			slug = s
		}
	}

	mergeMode := in.EffectiveConfig.Repo.MergeMode
	if mergeMode == "" {
		mergeMode = "pr"
	}

	branchKind := in.Projection.BranchKind
	if branchKind == "" {
		branchKind = scope.ClassifyBranch(in.Probe.Branch, in.Probe.Detached, in.Probe.Unborn, in.Repo.Root, in.EffectiveConfig.Repo)
	}

	plan := Plan{
		Mode:       mode,
		Flow:       "normal",
		Candidate:  "worktree",
		Branch:     in.Probe.Branch,
		BranchKind: branchKind,
		TargetRef:  in.EffectiveConfig.TargetRef,
		MergeMode:  mergeMode,
	}
	if mode == ModeGateH {
		plan.Candidate = "head"
	}

	// Rule 1: Confirmed remote/local landing short-circuit (#42 — zero local reruns, zero doc reads).
	// For release/* branches, only short-circuit when PublishedCommit is confirmed.
	if in.RemoteLanding != nil && in.RemoteLanding.Merged {
		allowShortCircuit := true
		if release.IsReleaseBranch(in.Probe.Branch) {
			if rMeta, hasRMeta, rErr := release.RecoverMeta(in.Repo, in.Probe.Branch, in.EffectiveConfig.TargetRef, slug, in.GitRunner, false); rErr == nil && hasRMeta {
				plan.Flow = "release"
				plan.Release = &ReleaseRouteInfo{
					Version:         rMeta.Version,
					CutpointOID:     rMeta.CutpointOID,
					PublishedCommit: rMeta.PublishedCommit,
					PublishedTagOID: rMeta.PublishedTagOID,
				}
				allowShortCircuit = rMeta.PublishedCommit != ""
			} else {
				allowShortCircuit = false
			}
		}
		if allowShortCircuit {
			plan.RemoteMerged = true
			plan.Candidate = "head"
			bypass := DomainGate{Status: GateBypassedRM, Candidate: "head", Reason: "remote_merged"}
			plan.Verify = bypass
			plan.CodeReview = bypass
			if in.EffectiveConfig.Repo.Hooks.PreFinish != "" {
				pfBypass := bypass
				plan.PreFinish = &pfBypass
			}
			plan.Fact = bypass
			plan.Check = bypass
			plan.NextStage = StageCloseOut
			plan.NextAction = "close_out"
			return applyUntil(plan, in.Until), nil
		}
	}

	// Read route state read-only (zero directory creation).
	routeState, _, routeCorrupted, rErr := ReadRouteState(in.Repo.CommonDir, slug)
	if rErr != nil {
		return Plan{}, rErr
	}
	if routeCorrupted {
		plan.Warnings = append(plan.Warnings, "delivery state file is corrupted; ignoring cached route state")
		routeState = RouteState{}
	}
	if routeState.Stall != nil {
		cp := *routeState.Stall
		plan.Stall = &cp
	}

	// Rule 2: Non-delivery branch & BaseState pre-guard (#45, N6).
	if branchKind != scope.BranchDelivery {
		plan.NextStage = StageStart
		plan.NextAction = "start_delivery_branch"
		empty := DomainGate{Status: GateEmpty}
		plan.Verify = empty
		plan.CodeReview = empty
		plan.Fact = empty
		plan.Check = empty
		return applyUntil(plan, in.Until), nil
	}
	if in.Probe.BaseState != gitprobe.BaseResolved {
		if mode != ModeStatus {
			return Plan{}, baseStateError(in.Probe.BaseState, in.EffectiveConfig.TargetRef, in.Repo.IsShallow)
		}
		unres := DomainGate{Status: GatePending, Reason: "base_unresolved"}
		plan.Verify = unres
		plan.CodeReview = unres
		plan.Fact = unres
		plan.Check = unres
		plan.NextStage = StageImplement
		plan.NextAction = "resolve_base_ref"
		return applyUntil(plan, in.Until), nil
	}

	loader := in.Loader
	if loader == nil {
		loader = fact.NewBlobLoader(in.Repo.Root, in.Probe, in.GitRunner)
	}

	// Trunk release branch routing (Pre-Publish full gates + Post-Publish #117 R_sync incremental recovery).
	if release.IsReleaseBranch(in.Probe.Branch) {
		return evaluateRelease(ctx, in, slug, loader, routeState, plan)
	}

	return evaluateNormalDelivery(ctx, in, slug, loader, routeState, plan)
}

func evaluateNormalDelivery(
	ctx context.Context,
	in Input,
	slug string,
	loader *fact.BlobLoader,
	routeState RouteState,
	plan Plan,
) (Plan, error) {
	mode := plan.Mode

	// Rule 5 direct entry for ModeGateH.
	if mode == ModeGateH {
		return evaluateHeadGates(ctx, in, slug, loader, routeState, plan)
	}

	// Rule 2.5 (W): O(1) symmetric pin check on Worktree view.
	wPinErr, wPinActive := verifyCandidatePin(in.Probe.W, in.EffectiveConfig.Repo, loader, fact.CandidateWorktree)
	if wPinErr != nil {
		if mode != ModeStatus {
			return Plan{}, wPinErr
		}
		plan.Warnings = append(plan.Warnings, wPinErr.Error())
		plan.Check = DomainGate{Status: GateBlocked, Candidate: "worktree", Reason: "pin_mismatch"}
	}

	// Rule 3: Zero-commit empty branch routing (including absent <slug>.json cache).
	wDiffs := gitprobe.DiffTree(in.Probe.B, in.Probe.W)
	hDiffs := gitprobe.DiffTree(in.Probe.B, in.Probe.H)
	if in.Probe.BaseOID == in.Probe.HeadOID && len(wDiffs) == 0 && len(hDiffs) == 0 {
		plan.Verify = DomainGate{Status: GateEmpty, Candidate: "worktree"}
		plan.CodeReview = DomainGate{Status: GateEmpty, Candidate: "worktree"}
		plan.Fact = DomainGate{Status: GateEmpty, Candidate: "worktree"}
		if plan.Check.Status == "" {
			plan.Check = DomainGate{Status: GateEmpty, Candidate: "worktree"}
		}
		plan.NextStage = StageImplement
		plan.NextAction = "implement"
		plan.DispatchHint = &dispatch.Hint{
			Role:     "implement",
			ReadOnly: false,
			Agents:   mapAgentPrefs(in.EffectiveConfig.User.Stages["implement"]),
		}
		return applyUntil(plan, in.Until), nil
	}

	// Rule 4: Edit-phase W three-domain sequential evaluation (Fact strictly separated from check!).
	vGate, err := evalVerifyGate(in, verify.CandidateWorktree, routeState)
	if err != nil {
		return Plan{}, err
	}
	plan.Verify = vGate
	plan.Warnings = append(plan.Warnings, collectFailureLogWarnings(vGate.FailureLogs)...)

	crGate, crHint, crWarns, err := evalReviewGate(ctx, in, slug, review.CandidateWorktree, routeState)
	if err != nil {
		return Plan{}, err
	}
	plan.CodeReview = crGate
	plan.Warnings = append(plan.Warnings, crWarns...)

	pfGate, pfHint, pfWarns := evalPreFinishGate(in.Repo.Root, in.EffectiveConfig.Repo.Hooks.PreFinish, in.Probe.W, in.Projection.Worktree, "worktree", in.PreFinishHandled)
	plan.PreFinish = pfGate
	plan.Warnings = append(plan.Warnings, pfWarns...)
	pfUnsatisfied := pfGate != nil && !pfGate.Status.IsSatisfied()

	faGate, faHint, faWarns, err := evalFactGate(in, slug, loader, fact.CandidateWorktree, routeState)
	if err != nil {
		return Plan{}, err
	}
	plan.Fact = faGate
	plan.Warnings = append(plan.Warnings, faWarns...)

	// If any of the W domains is unsatisfied:
	if !plan.Verify.Status.IsSatisfied() || !plan.CodeReview.Status.IsSatisfied() || pfUnsatisfied || !plan.Fact.Status.IsSatisfied() {
		// ModeStatus hot-path zero-doc-scan guard: NEVER call check.Run before all gates pass!
		if plan.Check.Status == "" {
			if in.Projection.Worktree.Check.EmptyScope && !hasDeletedTreeDiff(wDiffs) && !wPinActive {
				plan.Check = DomainGate{Status: GateEmpty, Candidate: "worktree"}
			} else {
				plan.Check = DomainGate{Status: GatePending, Candidate: "worktree", Reason: "deferred_until_gates_pass"}
			}
		}

		switch {
		case !plan.Verify.Status.IsSatisfied():
			plan.NextStage = StageVerify
			plan.NextAction = "run_verify"
		case !plan.CodeReview.Status.IsSatisfied():
			plan.NextStage = StageCodeReview
			plan.NextAction = "run_code_review"
		case pfUnsatisfied:
			plan.NextStage = StagePreFinish
			plan.NextAction = "run_pre_finish"
			plan.BlockReason = "pre_finish_required"
		default:
			plan.NextStage = StageFact
			plan.NextAction = "run_fact_audit"
		}

		// N1: ModeStatus DispatchHint points to first pending host/agent role (compatible with cmd_status_test.go:176).
		if mode == ModeStatus {
			if !plan.CodeReview.Status.IsSatisfied() {
				plan.DispatchHint = crHint
			} else if pfUnsatisfied {
				plan.DispatchHint = pfHint
			} else if !plan.Fact.Status.IsSatisfied() {
				plan.DispatchHint = faHint
			}
		} else {
			switch plan.NextStage {
			case StageCodeReview:
				plan.DispatchHint = crHint
			case StagePreFinish:
				plan.DispatchHint = pfHint
			case StageFact:
				plan.DispatchHint = faHint
			}
		}
		return applyUntil(plan, in.Until), nil
	}

	// Rule 5: All 3 W domains passed -> evaluate Candidate H + final check!
	return evaluateHeadGates(ctx, in, slug, loader, routeState, plan)
}

func evaluateHeadGates(
	ctx context.Context,
	in Input,
	slug string,
	loader *fact.BlobLoader,
	routeState RouteState,
	plan Plan,
) (Plan, error) {
	plan.Candidate = "head"

	// Rule 5 Step 1: Empty delivery commits (B == H).
	if in.Probe.BaseOID == in.Probe.HeadOID {
		plan.NextStage = StageCheck
		plan.NextAction = "commit_verified_changes"
		plan.BlockReason = "empty_delivery_commits"
		plan.RelevantWHDiverged = append([]string(nil), in.Projection.WorktreeDivergedPath...)
		if plan.Check.Status == "" {
			plan.Check = DomainGate{Status: GatePending, Candidate: "head", Reason: "uncommitted_changes"}
		}
		return applyUntil(plan, in.Until), nil
	}

	// Resolve strict H config (corrupted H config returns ERR_CONFIG_INVALID).
	headCfg, baseCfg, baseValid, _, err := fact.ResolveConfigs(in.Probe, in.EffectiveConfig.Repo, fact.CandidateHead, loader)
	if err != nil {
		return Plan{}, err
	}
	if headCfg.MergeMode != "" {
		plan.MergeMode = headCfg.MergeMode
	}

	// Rule 2.5 (H): Symmetric pin check on H (never skippable by !sudo).
	hPinErr, _ := verifyCandidatePin(in.Probe.H, headCfg, loader, fact.CandidateHead)
	if hPinErr != nil {
		if plan.Mode != ModeStatus {
			return Plan{}, hPinErr
		}
		plan.Warnings = append(plan.Warnings, hPinErr.Error())
		plan.Check = DomainGate{Status: GateBlocked, Candidate: "head", Reason: "pin_mismatch"}
	}

	// Rule 5 Step 2: Recompute Verify(H), CodeReview(H), Fact(H).
	vGate, err := evalVerifyGate(in, verify.CandidateHead, routeState)
	if err != nil {
		return Plan{}, err
	}
	plan.Verify = vGate
	plan.Warnings = append(plan.Warnings, collectFailureLogWarnings(vGate.FailureLogs)...)

	crGate, crHint, crWarns, err := evalReviewGate(ctx, in, slug, review.CandidateHead, routeState)
	if err != nil {
		return Plan{}, err
	}
	plan.CodeReview = crGate
	plan.Warnings = append(plan.Warnings, crWarns...)

	pfGate, pfHint, pfWarns := evalPreFinishGate(in.Repo.Root, headCfg.Hooks.PreFinish, in.Probe.H, in.Projection.Head, "head", in.PreFinishHandled)
	plan.PreFinish = pfGate
	plan.Warnings = append(plan.Warnings, pfWarns...)
	pfUnsatisfied := pfGate != nil && !pfGate.Status.IsSatisfied()

	faGate, faHint, faWarns, faIdx, err := evalFactGateWithIndex(in, slug, loader, fact.CandidateHead, routeState)
	if err != nil {
		return Plan{}, err
	}
	plan.Fact = faGate
	plan.Warnings = append(plan.Warnings, faWarns...)

	if !plan.Verify.Status.IsSatisfied() || !plan.CodeReview.Status.IsSatisfied() || pfUnsatisfied || !plan.Fact.Status.IsSatisfied() {
		if plan.Check.Status == "" {
			plan.Check = DomainGate{Status: GatePending, Candidate: "head", Reason: "deferred_until_gates_pass"}
		}
		switch {
		case !plan.Verify.Status.IsSatisfied():
			plan.NextStage = StageVerify
			plan.NextAction = "reconcile_head_verify"
		case !plan.CodeReview.Status.IsSatisfied():
			plan.NextStage = StageCodeReview
			plan.NextAction = "reconcile_head_code_review"
			plan.DispatchHint = crHint
		case pfUnsatisfied:
			plan.NextStage = StagePreFinish
			plan.NextAction = "run_pre_finish"
			plan.BlockReason = "pre_finish_required"
			plan.DispatchHint = pfHint
		default:
			plan.NextStage = StageFact
			plan.NextAction = "reconcile_head_fact"
			plan.DispatchHint = faHint
		}
		if plan.NextStage != StagePreFinish {
			plan.BlockReason = "head_gate_unclosed"
			if !in.Projection.HeadMatchesWorktree && len(in.Projection.WorktreeDivergedPath) > 0 {
				plan.RelevantWHDiverged = append([]string(nil), in.Projection.WorktreeDivergedPath...)
				plan.NextAction = "commit_verified_changes"
			}
		}
		return applyUntil(plan, in.Until), nil
	}

	// Unrelated dirty draft files in W while H passed all 3 domains -> warn only, never block or clean!
	if !in.Projection.HeadMatchesWorktree && len(in.Projection.WorktreeDivergedPath) > 0 {
		plan.Warnings = append(plan.Warnings, fmt.Sprintf("uncommitted worktree changes not included in HEAD: %s", strings.Join(in.Projection.WorktreeDivergedPath, ", ")))
	}

	// If ModeStatus already flagged pin_mismatch on H, stop here without crashing.
	if plan.Mode == ModeStatus && plan.Check.Status == GateBlocked && plan.Check.Reason == "pin_mismatch" {
		plan.NextStage = StageCheck
		plan.NextAction = "fix_pin_mismatch"
		plan.BlockReason = "pin_mismatch"
		return applyUntil(plan, in.Until), nil
	}

	// Rule 5 Step 3: Independent final <20ms deterministic check.Run(ModeBranch, H).
	if err := loader.Prefetch(fact.CandidateHead); err != nil {
		return Plan{}, err
	}
	var baseCfgPtr *config.RepoConfig
	if baseValid {
		baseCfgPtr = &baseCfg
	}
	t0 := time.Now()
	chkRep, chkErr := check.Run(check.Input{
		Mode:         check.ModeBranch,
		Config:       headCfg,
		BaseConfig:   baseCfgPtr,
		BaseTree:     in.Probe.B,
		TargetTree:   in.Probe.H,
		TargetIndex:  faIdx,
		CheckScope:   in.Projection.Head.Check,
		ReadBlob:     loader.HeadReader(),
		ReadBaseBlob: loader.BaseReader(),
	})
	elapsedMs := time.Since(t0).Milliseconds()
	plan.FinalCheckMs = elapsedMs

	if chkErr != nil {
		code, ok := errcode.CodeOf(chkErr)
		if !ok || code != errcode.ErrCheckFailed {
			// Pass through ERR_PIN_MISMATCH or system errors verbatim.
			return Plan{}, chkErr
		}
		if skip, matched := matchSkip(routeState, StageCheck, in.Probe.HeadOID); matched {
			plan.Check = DomainGate{
				Status:        GateSkipped,
				Candidate:     "head",
				Digest:        in.Probe.HeadOID,
				Reason:        "skipped (!sudo)",
				FindingsCount: len(chkRep.Findings),
				DurationMs:    elapsedMs,
				Skip:          &skip,
			}
		} else {
			plan.Check = DomainGate{
				Status:        GateBlocked,
				Candidate:     "head",
				Digest:        in.Probe.HeadOID,
				Reason:        "check_failed",
				FindingsCount: len(chkRep.Findings),
				DurationMs:    elapsedMs,
			}
			plan.CheckFindings = chkRep.Findings
			plan.NextStage = StageCheck
			plan.NextAction = "fix_check_findings"
			plan.BlockReason = "check_failed"
			return applyUntil(plan, in.Until), nil
		}
	} else if chkRep.EmptyScope {
		plan.Check = DomainGate{
			Status:     GateEmpty,
			Candidate:  "head",
			Digest:     in.Probe.HeadOID,
			DurationMs: elapsedMs,
		}
	} else {
		plan.Check = DomainGate{
			Status:     GatePassed,
			Candidate:  "head",
			Digest:     in.Probe.HeadOID,
			DurationMs: elapsedMs,
		}
	}

	if plan.MergeMode == "local" {
		plan.NextStage = StageMerge
		plan.NextAction = "merge_local"
	} else {
		plan.NextStage = StagePR
		plan.NextAction = "submit_pr"
	}
	return applyUntil(plan, in.Until), nil
}

func collectFailureLogWarnings(refs []verify.FailureLogRef) []string {
	var warns []string
	for _, ref := range refs {
		if ref.Available {
			continue
		}
		loc := ref.Module
		if ref.Step != "" {
			loc += ":" + ref.Step
		}
		warns = append(warns, fmt.Sprintf("verify failure log for %s is unavailable (cleaned up or missing): %s", loc, ref.Path))
	}
	return warns
}

func evalVerifyGate(in Input, cand verify.Candidate, st RouteState) (DomainGate, error) {
	g, _, err := evalVerifyGateWithOptions(in, cand, st, false, false)
	return g, err
}

func evalVerifyGateWithOptions(in Input, cand verify.Candidate, st RouteState, full, releaseMode bool) (DomainGate, *verify.ReleaseManualReport, error) {
	vRes, err := verify.CheckCache(verify.Options{
		Repo:                 in.Repo,
		EffectiveConfig:      in.EffectiveConfig,
		Probe:                in.Probe,
		Candidate:            cand,
		Full:                 full,
		Release:              releaseMode,
		RequiredTests:        in.RequiredTests,
		RequireFreshExternal: in.RequireFreshExternal,
		FreshExternalDigests: in.FreshExternalDigests,
		GitRunner:            in.GitRunner,
	})
	if err != nil {
		return DomainGate{}, nil, err
	}
	if vRes.EmptyScope {
		return DomainGate{Status: GateEmpty, Candidate: string(cand)}, vRes.ReleaseManual, nil
	}
	dig := computeVerifySkipDigest(vRes, in.RequiredTests)
	if vRes.AllCached {
		return DomainGate{Status: GatePassed, Candidate: string(cand), Cached: true, Digest: dig}, vRes.ReleaseManual, nil
	}
	if skip, ok := matchSkip(st, StageVerify, dig); ok {
		return DomainGate{
			Status:             GateSkipped,
			Candidate:          string(cand),
			Digest:             dig,
			Reason:             "skipped (!sudo)",
			MissingModules:     vRes.MissingModules,
			UnmetRequiredTests: vRes.UnmetRequiredTests,
			FailureLogs:        vRes.FailureLogs,
			Skip:               &skip,
		}, vRes.ReleaseManual, nil
	}
	if vRes.NoRunnableCommands {
		return DomainGate{
			Status:             GatePending,
			Candidate:          string(cand),
			Digest:             dig,
			Reason:             "no_runnable_verify_commands",
			MissingModules:     vRes.MissingModules,
			UnmetRequiredTests: vRes.UnmetRequiredTests,
			FailureLogs:        vRes.FailureLogs,
		}, vRes.ReleaseManual, nil
	}
	forEachRealMiss := func(fn func(miss string)) {
		if vRes.RepoVerification != nil && !vRes.RepoVerification.CacheHit && vRes.RepoVerification.Status != "covered" {
			if vRes.RepoVerification.CacheMissReason != "covering_module_uncached" {
				fn(vRes.RepoVerification.CacheMissReason)
			}
		}
		for _, m := range vRes.Modules {
			if m.CacheHit || m.Status == "covered" || m.CacheMissReason == "covering_module_uncached" {
				continue
			}
			fn(m.CacheMissReason)
		}
	}
	if len(vRes.UnmetRequiredTests) > 0 {
		hasNotRecorded := false
		hasUnmet := false
		hasOtherMiss := false
		forEachRealMiss(func(miss string) {
			switch miss {
			case "required_tests_not_recorded":
				hasNotRecorded = true
			case "required_tests_unmet":
				hasUnmet = true
			default:
				hasOtherMiss = true
			}
		})
		if hasUnmet && !hasNotRecorded && !hasOtherMiss {
			return DomainGate{
				Status:             GateBlocked,
				Candidate:          string(cand),
				Digest:             dig,
				Reason:             "required_tests_unmet",
				MissingModules:     vRes.MissingModules,
				UnmetRequiredTests: vRes.UnmetRequiredTests,
				FailureLogs:        vRes.FailureLogs,
			}, vRes.ReleaseManual, nil
		}
		if hasNotRecorded && !hasOtherMiss {
			return DomainGate{
				Status:             GatePending,
				Candidate:          string(cand),
				Digest:             dig,
				Reason:             "required_tests_not_recorded",
				MissingModules:     vRes.MissingModules,
				UnmetRequiredTests: vRes.UnmetRequiredTests,
				FailureLogs:        vRes.FailureLogs,
			}, vRes.ReleaseManual, nil
		}
	}
	reason := "verify_required"
	sawExternal := false
	sawNonExternal := false
	forEachRealMiss(func(miss string) {
		if miss == "external_state" {
			sawExternal = true
		} else {
			sawNonExternal = true
		}
	})
	if sawExternal && !sawNonExternal {
		reason = "external_state"
	}
	return DomainGate{
		Status:             GatePending,
		Candidate:          string(cand),
		Digest:             dig,
		Reason:             reason,
		MissingModules:     vRes.MissingModules,
		UnmetRequiredTests: vRes.UnmetRequiredTests,
		FailureLogs:        vRes.FailureLogs,
	}, vRes.ReleaseManual, nil
}

func evalReviewGate(ctx context.Context, in Input, slug string, cand review.Candidate, st RouteState) (DomainGate, *dispatch.Hint, []string, error) {
	rep, hint, err := review.CheckGate(ctx, review.Options{
		Repo:            in.Repo,
		EffectiveConfig: in.EffectiveConfig,
		Probe:           in.Probe,
		Projection:      in.Projection,
		DeliverySlug:    slug,
		Candidate:       cand,
	})
	if err != nil {
		code, ok := errcode.CodeOf(err)
		if !ok || code != review.ErrReviewBlocked {
			return DomainGate{}, nil, nil, err
		}
	}
	if rep.EmptyScope && rep.BlockingOpenCount == 0 {
		return DomainGate{Status: GateEmpty, Candidate: string(cand)}, nil, rep.Warnings, nil
	}
	if rep.PassGate {
		return DomainGate{Status: GatePassed, Candidate: string(cand), Cached: true, Digest: rep.CodeDigest}, nil, rep.Warnings, nil
	}
	if skip, ok := matchSkip(st, StageCodeReview, rep.CodeDigest); ok {
		return DomainGate{
			Status:        GateSkipped,
			Candidate:     string(cand),
			Digest:        rep.CodeDigest,
			Reason:        "skipped (!sudo)",
			FindingsCount: rep.BlockingOpenCount,
			Skip:          &skip,
		}, nil, rep.Warnings, nil
	}
	status := GatePending
	if rep.Reason == "blocking_findings" || rep.Reason == "submodule_dirty" {
		status = GateBlocked
	}
	return DomainGate{
		Status:        status,
		Candidate:     string(cand),
		Digest:        rep.CodeDigest,
		Reason:        rep.Reason,
		FindingsCount: rep.BlockingOpenCount,
	}, hint, rep.Warnings, nil
}

func evalPreFinishGate(
	repoRoot string,
	rulePath string,
	tree gitprobe.TreeView,
	cand scope.CandidateScope,
	candName string,
	handled bool,
) (*DomainGate, *dispatch.Hint, []string) {
	if rulePath == "" {
		return nil, nil, nil
	}
	hasBusiness := !cand.CodeReview.EmptyScope
	if !hasBusiness {
		return &DomainGate{Status: GateEmpty, Candidate: candName}, nil, nil
	}
	if handled {
		return &DomainGate{Status: GatePassed, Candidate: candName, Reason: "pre_finish_handled"}, nil, nil
	}
	var warnings []string
	if e, ok := tree.Get(rulePath); !ok || !factindex.IsRegularMode(e.Mode) {
		warnings = append(warnings, fmt.Sprintf("pre_finish rule %q is missing or not a regular file", rulePath))
	}
	wtPath := worktree.CanonicalPath(repoRoot)
	hint := &dispatch.Hint{
		Role:           "pre_finish",
		Rules:          []string{rulePath},
		WorktreePath:   wtPath,
		ReadOnly:       false,
		DisclosureRule: "Read and follow the pre_finish rule in the host agent at worktree_path; Core does not read private files or execute rules; on failure keep the workspace for retry. If the rule makes intended delivery changes, incorporate them into the candidate (re-run affected checks and commit) before replaying direct pr/merge/publish. After handling, resume with the CLI-provided --pre-finish-handled flag for this delivery only.",
	}
	return &DomainGate{Status: GatePending, Candidate: candName, Reason: "pre_finish_required"}, hint, warnings
}

func evalFactGate(in Input, slug string, loader *fact.BlobLoader, cand fact.Candidate, st RouteState) (DomainGate, *dispatch.Hint, []string, error) {
	g, h, w, _, err := evalFactGateWithIndex(in, slug, loader, cand, st)
	return g, h, w, err
}

func evalFactGateWithIndex(in Input, slug string, loader *fact.BlobLoader, cand fact.Candidate, st RouteState) (DomainGate, *dispatch.Hint, []string, *factindex.Index, error) {
	res, hint, err := fact.CheckGate(fact.Options{
		Repo:            in.Repo,
		EffectiveConfig: in.EffectiveConfig,
		Probe:           in.Probe,
		Projection:      in.Projection,
		DeliverySlug:    slug,
		Candidate:       cand,
		Loader:          loader,
		Runner:          in.GitRunner,
	})
	if err != nil {
		return DomainGate{}, nil, nil, nil, err
	}
	if res.EmptyScope {
		return DomainGate{Status: GateEmpty, Candidate: string(cand)}, nil, res.Warnings, res.TargetIndex, nil
	}
	dig := res.FactDigest
	if dig == "" {
		treeT := in.Probe.W
		if cand == fact.CandidateHead {
			treeT = in.Probe.H
		}
		dig = computeTreeDiffDigest(in.Probe.B, treeT)
	}
	if res.Passed {
		return DomainGate{Status: GatePassed, Candidate: string(cand), Cached: res.Cached, Digest: dig}, nil, res.Warnings, res.TargetIndex, nil
	}
	if skip, ok := matchSkip(st, StageFact, dig); ok {
		return DomainGate{
			Status:    GateSkipped,
			Candidate: string(cand),
			Digest:    dig,
			Reason:    "skipped (!sudo)",
			Skip:      &skip,
		}, nil, res.Warnings, res.TargetIndex, nil
	}
	status := GatePending
	if res.SubmoduleDirty {
		status = GateBlocked
	}
	return DomainGate{
		Status:    status,
		Candidate: string(cand),
		Digest:    dig,
		Reason:    res.Reason,
	}, hint, res.Warnings, res.TargetIndex, nil
}

func verifyCandidatePin(tree gitprobe.TreeView, cfg config.RepoConfig, loader *fact.BlobLoader, cand fact.Candidate) (error, bool) {
	shEntry, shOK := tree.Get(".agents/skills/mdf/boot.sh")
	pinActive := cfg.MDFVersion != "" || cfg.MDFChecksumsSHA256 != "" || shOK
	if !pinActive {
		return nil, false
	}
	if cand == fact.CandidateHead && loader != nil {
		if err := loader.Prefetch(fact.CandidateHead); err != nil {
			return err, true
		}
	}
	reader := loader.CandidateReader(cand)
	var thin config.ThinEntryState
	if shOK {
		thin.BootShPresent = true
		if !factindex.IsRegularMode(shEntry.Mode) {
			thin.BootShNonRegular = true
		} else if data, err := reader(".agents/skills/mdf/boot.sh"); err != nil {
			return errcode.Wrap(errcode.ErrInternal, "read .agents/skills/mdf/boot.sh", err), true
		} else if ver, sum, ok := config.ExtractBootShPin(string(data)); ok {
			thin.BootShVersion = ver
			thin.BootShChecksums = sum
		} else {
			thin.BootShInvalidAnchor = true
		}
	}
	return config.ValidateSymmetricPin(cfg, thin), true
}

func applyUntil(plan Plan, until Stage) Plan {
	if until == "" {
		return plan
	}
	curOrd := StageOrdinalForFlow(plan.Flow, plan.NextStage)
	untilOrd := StageOrdinalForFlow(plan.Flow, until)
	if curOrd >= 0 && untilOrd >= 0 && curOrd >= untilOrd {
		plan.StoppedUntil = true
		plan.NextAction = "stopped_until"
	}
	return plan
}

func baseStateError(bs gitprobe.BaseState, targetRef string, isShallow bool) error {
	if isShallow {
		return errcode.New(errcode.ErrShallowHistory, fmt.Sprintf("shallow repository cannot compute merge-base against %q; run 'git fetch --unshallow'", targetRef))
	}
	switch bs {
	case gitprobe.BaseUnborn:
		return errcode.New(errcode.ErrTargetNotFound, "repository has an unborn HEAD (no commits yet)")
	case gitprobe.BaseDisjoint:
		return errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("no common ancestor between %q and HEAD", targetRef))
	default:
		return errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("target ref %q not found locally", targetRef))
	}
}

func computeVerifySkipDigest(res verify.CacheCheckResult, requiredTests map[string][]string) string {
	h := sha256.New()
	h.Write([]byte("verify-skip-v1\n"))
	if res.RepoVerification != nil {
		fmt.Fprintf(h, "repo=%s\n", res.RepoVerification.InputDigest)
	}
	if len(res.Modules) > 0 {
		mods := append([]verify.ModuleReport(nil), res.Modules...)
		sort.Slice(mods, func(i, j int) bool { return mods[i].Name < mods[j].Name })
		for _, m := range mods {
			fmt.Fprintf(h, "%s=%s\n", m.Name, m.InputDigest)
		}
	} else {
		fmt.Fprintf(h, "scope=%s\n", res.InputDigest)
	}
	if len(requiredTests) > 0 {
		modNames := make([]string, 0, len(requiredTests))
		for m, tests := range requiredTests {
			if len(tests) > 0 {
				modNames = append(modNames, m)
			}
		}
		sort.Strings(modNames)
		for _, m := range modNames {
			ts := append([]string(nil), requiredTests[m]...)
			sort.Strings(ts)
			fmt.Fprintf(h, "req:%s=%s\n", m, strings.Join(ts, ","))
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func computeTreeDiffDigest(treeB, treeT gitprobe.TreeView) string {
	h := sha256.New()
	h.Write([]byte("tree-diff-v1\n"))
	for _, d := range gitprobe.DiffTree(treeB, treeT) {
		fmt.Fprintf(h, "%s:%s:%s->%s:%s\n", d.Path, d.From.Mode, d.From.OID, d.To.Mode, d.To.OID)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func hasDeletedTreeDiff(diffs []gitprobe.TreeDiff) bool {
	for _, d := range diffs {
		if d.FromExist && !d.ToExist {
			return true
		}
	}
	return false
}

func mapAgentPrefs(in []config.AgentPref) []dispatch.AgentPref {
	if len(in) == 0 {
		return nil
	}
	out := make([]dispatch.AgentPref, len(in))
	for i, p := range in {
		out[i] = dispatch.AgentPref{
			Harness: p.Harness,
			Model:   p.Model,
			Effort:  p.Effort,
		}
	}
	return out
}
