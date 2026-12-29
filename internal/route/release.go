package route

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/no7mks/mdf/internal/check"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/fact"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/release"
	"github.com/no7mks/mdf/internal/review"
	"github.com/no7mks/mdf/internal/verify"
)

// evaluateRelease routes trunk release/* branches across Pre-Publish (consolidate -> full verify ->
// incremental cr -> fact -> full check -> publish) and Post-Publish (#117 R_sync recovery: locked R
// ancestry -> normal incremental verify/cr/fa -> branch check -> pr/merge -> close-out).
func evaluateRelease(
	ctx context.Context,
	in Input,
	slug string,
	loader *fact.BlobLoader,
	routeState RouteState,
	plan Plan,
) (Plan, error) {
	// Zero-network recovery from local store or branch name + local annotated tag.
	meta, hasMeta, err := release.RecoverMeta(in.Repo, in.Probe.Branch, in.EffectiveConfig.TargetRef, slug, in.GitRunner, false)
	if err != nil {
		return Plan{}, err
	}
	if !hasMeta {
		bareVer, _ := release.ParseReleaseBranch(in.Probe.Branch)
		meta = release.ReleaseMeta{
			Version:   bareVer,
			TargetRef: in.EffectiveConfig.TargetRef,
		}
	}

	plan.Flow = "release"
	plan.Release = &ReleaseRouteInfo{
		Version:         meta.Version,
		CutpointOID:     meta.CutpointOID,
		PublishedCommit: meta.PublishedCommit,
		PublishedTagOID: meta.PublishedTagOID,
	}

	// Ongoing unfinished merge (MERGE_HEAD present alongside gitprobe's unmerged-entry ERR_MERGE_CONFLICT).
	if hasMergeHead(in.Repo.GitDir) {
		if plan.Mode != ModeStatus {
			return Plan{}, errcode.New(errcode.ErrMergeConflict, "unfinished merge (MERGE_HEAD present) in release worktree; finish resolving and committing the merge before continuing")
		}
		plan.Warnings = append(plan.Warnings, "unfinished merge (MERGE_HEAD present) in release worktree")
		plan.Check = DomainGate{Status: GateBlocked, Candidate: plan.Candidate, Reason: "merge_conflict"}
		plan.NextStage = StageCheck
		plan.NextAction = "resolve_merge_conflict"
		plan.BlockReason = "merge_conflict"
		return applyUntil(plan, in.Until), nil
	}

	// Post-Publish (#117): PublishedCommit = R is locked!
	if meta.PublishedCommit != "" {
		anc, err := release.IsAncestor(in.GitRunner, in.Repo.Root, meta.PublishedCommit, in.Probe.HeadOID)
		if err != nil {
			return Plan{}, err
		}
		if !anc {
			if plan.Mode != ModeStatus {
				return Plan{}, errcode.New(release.ErrReleaseImmutable, fmt.Sprintf("HEAD %s has diverged from published commit %s for v%s; restore ancestry containing %s instead of moving the tag", in.Probe.HeadOID, meta.PublishedCommit, meta.Version, meta.PublishedCommit))
			}
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("published_commit_diverged: HEAD %s does not descend from published commit %s", in.Probe.HeadOID, meta.PublishedCommit))
			plan.Check = DomainGate{Status: GateBlocked, Candidate: plan.Candidate, Reason: "published_commit_diverged"}
			plan.NextStage = StageCheck
			plan.NextAction = "restore_published_ancestry"
			plan.BlockReason = "published_commit_diverged"
			return applyUntil(plan, in.Until), nil
		}
		// Never jump back to StageConsolidate or StagePublish; never rerun --full!
		// Pure archive R_sync passes verify/cr in 0ms (P_our empty) and runs <20ms ModeBranch check;
		// business code conflicts or --ours base_blob changes automatically trigger incremental verify+cr+fa.
		return evaluateNormalDelivery(ctx, in, slug, loader, routeState, plan)
	}

	// Pre-Publish: verify HEAD still descends from frozen cutpoint C.
	if meta.CutpointOID != "" {
		anc, err := release.IsAncestor(in.GitRunner, in.Repo.Root, meta.CutpointOID, in.Probe.HeadOID)
		if err != nil {
			return Plan{}, err
		}
		if !anc {
			if plan.Mode != ModeStatus {
				return Plan{}, errcode.New(release.ErrReleaseInvalid, fmt.Sprintf("HEAD %s no longer descends from frozen release cutpoint %s", in.Probe.HeadOID, meta.CutpointOID))
			}
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("cutpoint_diverged: HEAD %s does not descend from cutpoint %s", in.Probe.HeadOID, meta.CutpointOID))
			plan.NextStage = StageConsolidate
			plan.NextAction = "restore_cutpoint"
			plan.BlockReason = "cutpoint_diverged"
			return applyUntil(plan, in.Until), nil
		}
	}

	if plan.Mode == ModeGateH {
		return evaluateReleaseHeadGates(ctx, in, slug, loader, routeState, meta, plan)
	}

	// Edit-phase W: StageConsolidate check first.
	if consolidated, reason := isReleaseConsolidated(in.Probe.W, meta.Version, loader.WorktreeReader()); !consolidated {
		pend := DomainGate{Status: GatePending, Candidate: "worktree", Reason: reason}
		plan.Verify = pend
		plan.CodeReview = pend
		plan.Fact = pend
		plan.Check = pend
		plan.NextStage = StageConsolidate
		plan.NextAction = "run_consolidate"
		plan.BlockReason = reason
		return applyUntil(plan, in.Until), nil
	}

	// Symmetric pin check on W.
	wPinErr, _ := verifyCandidatePin(in.Probe.W, in.EffectiveConfig.Repo, loader, fact.CandidateWorktree)
	if wPinErr != nil {
		if plan.Mode != ModeStatus {
			return Plan{}, wPinErr
		}
		plan.Warnings = append(plan.Warnings, wPinErr.Error())
		plan.Check = DomainGate{Status: GateBlocked, Candidate: "worktree", Reason: "pin_mismatch"}
	}

	// Pre-Publish W gates: Release verify + incremental CR (C..W) + PreFinish + Fact.
	if _, blocked, err := evalReleaseTripleGates(ctx, in, slug, loader, routeState, false, in.EffectiveConfig.Repo.Hooks.PreFinish, &plan); err != nil {
		return Plan{}, err
	} else if blocked {
		return applyUntil(plan, in.Until), nil
	}

	// All W gates passed -> evaluate Candidate H + full check -> StagePublish!
	return evaluateReleaseHeadGates(ctx, in, slug, loader, routeState, meta, plan)
}

func evalReleaseTripleGates(
	ctx context.Context,
	in Input,
	slug string,
	loader *fact.BlobLoader,
	routeState RouteState,
	isHead bool,
	preFinishRulePath string,
	plan *Plan,
) (manualRep *verify.ReleaseManualReport, blocked bool, err error) {
	vCand, crCand, faCand, candName := verify.CandidateWorktree, review.CandidateWorktree, fact.CandidateWorktree, "worktree"
	vAct, crAct, faAct := "run_verify_release", "run_code_review", "run_fact_audit"
	pfTree, pfScope := in.Probe.W, in.Projection.Worktree
	if isHead {
		vCand, crCand, faCand, candName = verify.CandidateHead, review.CandidateHead, fact.CandidateHead, "head"
		vAct, crAct, faAct = "reconcile_head_verify", "reconcile_head_code_review", "reconcile_head_fact"
		pfTree, pfScope = in.Probe.H, in.Projection.Head
	}

	vGate, manualRep, err := evalVerifyGateWithOptions(in, vCand, routeState, true, true)
	if err != nil {
		return nil, false, err
	}
	plan.Verify = vGate
	plan.Warnings = append(plan.Warnings, collectFailureLogWarnings(vGate.FailureLogs)...)

	crGate, crHint, crWarns, err := evalReviewGate(ctx, in, slug, crCand, routeState)
	if err != nil {
		return nil, false, err
	}
	plan.CodeReview = crGate
	plan.Warnings = append(plan.Warnings, crWarns...)

	pfGate, pfHint, pfWarns := evalPreFinishGate(in.Repo.Root, preFinishRulePath, pfTree, pfScope, candName, in.PreFinishHandled)
	plan.PreFinish = pfGate
	plan.Warnings = append(plan.Warnings, pfWarns...)
	pfUnsatisfied := pfGate != nil && !pfGate.Status.IsSatisfied()

	faGate, faHint, faWarns, err := evalFactGate(in, slug, loader, faCand, routeState)
	if err != nil {
		return nil, false, err
	}
	plan.Fact = faGate
	plan.Warnings = append(plan.Warnings, faWarns...)

	if plan.Verify.Status.IsSatisfied() && plan.CodeReview.Status.IsSatisfied() && !pfUnsatisfied && plan.Fact.Status.IsSatisfied() {
		return manualRep, false, nil
	}
	if plan.Check.Status == "" {
		plan.Check = DomainGate{Status: GatePending, Candidate: candName, Reason: "deferred_until_gates_pass"}
	}
	var hint *dispatch.Hint
	switch {
	case !plan.Verify.Status.IsSatisfied():
		plan.NextStage, plan.NextAction = StageVerify, vAct
	case !plan.CodeReview.Status.IsSatisfied():
		plan.NextStage, plan.NextAction, hint = StageCodeReview, crAct, crHint
	case pfUnsatisfied:
		plan.NextStage, plan.NextAction, hint = StagePreFinish, "run_pre_finish", pfHint
		plan.BlockReason = "pre_finish_required"
	default:
		plan.NextStage, plan.NextAction, hint = StageFact, faAct, faHint
	}
	plan.DispatchHint = hint
	if isHead && plan.NextStage != StagePreFinish {
		plan.BlockReason = "head_gate_unclosed"
		if !in.Projection.HeadMatchesWorktree && len(in.Projection.WorktreeDivergedPath) > 0 {
			plan.RelevantWHDiverged = append([]string(nil), in.Projection.WorktreeDivergedPath...)
			plan.NextAction = "commit_verified_changes"
		}
	}
	return manualRep, true, nil
}

func evaluateReleaseHeadGates(
	ctx context.Context,
	in Input,
	slug string,
	loader *fact.BlobLoader,
	routeState RouteState,
	meta release.ReleaseMeta,
	plan Plan,
) (Plan, error) {
	plan.Candidate = "head"

	if err := loader.Prefetch(fact.CandidateHead); err != nil {
		return Plan{}, err
	}

	// Candidate H must itself contain consolidated CHANGELOG (and valid HTML if release-notes.json exists).
	if consolidated, reason := isReleaseConsolidated(in.Probe.H, meta.Version, loader.HeadReader()); !consolidated {
		if !in.Projection.HeadMatchesWorktree && len(in.Projection.WorktreeDivergedPath) > 0 {
			plan.RelevantWHDiverged = append([]string(nil), in.Projection.WorktreeDivergedPath...)
			plan.NextAction = "commit_verified_changes"
		} else {
			plan.NextAction = "run_consolidate"
		}
		plan.NextStage = StageConsolidate
		plan.BlockReason = reason
		plan.Check = DomainGate{Status: GatePending, Candidate: "head", Reason: reason}
		return applyUntil(plan, in.Until), nil
	}

	headCfg, baseCfg, baseValid, _, err := fact.ResolveConfigs(in.Probe, in.EffectiveConfig.Repo, fact.CandidateHead, loader)
	if err != nil {
		return Plan{}, err
	}
	if headCfg.MergeMode != "" {
		plan.MergeMode = headCfg.MergeMode
	}

	hPinErr, _ := verifyCandidatePin(in.Probe.H, headCfg, loader, fact.CandidateHead)
	if hPinErr != nil {
		if plan.Mode != ModeStatus {
			return Plan{}, hPinErr
		}
		plan.Warnings = append(plan.Warnings, hPinErr.Error())
		plan.Check = DomainGate{Status: GateBlocked, Candidate: "head", Reason: "pin_mismatch"}
	}

	manualRep, blocked, err := evalReleaseTripleGates(ctx, in, slug, loader, routeState, true, headCfg.Hooks.PreFinish, &plan)
	if err != nil {
		return Plan{}, err
	}
	if blocked {
		return applyUntil(plan, in.Until), nil
	}

	// For Pre-Publish release candidate R, uncommitted worktree changes diverging from H must be flagged.
	if !in.Projection.HeadMatchesWorktree && len(in.Projection.WorktreeDivergedPath) > 0 {
		plan.RelevantWHDiverged = append([]string(nil), in.Projection.WorktreeDivergedPath...)
		plan.NextStage = StageCheck
		plan.NextAction = "commit_verified_changes"
		plan.BlockReason = "uncommitted_release_changes"
		plan.Check = DomainGate{Status: GatePending, Candidate: "head", Reason: "uncommitted_release_changes"}
		return applyUntil(plan, in.Until), nil
	}

	if plan.Mode == ModeStatus && plan.Check.Status == GateBlocked && plan.Check.Reason == "pin_mismatch" {
		plan.NextStage = StageCheck
		plan.NextAction = "fix_pin_mismatch"
		plan.BlockReason = "pin_mismatch"
		return applyUntil(plan, in.Until), nil
	}

	// Full repository check (ModeFull) on Candidate H before publish!
	var baseCfgPtr *config.RepoConfig
	if baseValid {
		baseCfgPtr = &baseCfg
	}
	t0 := time.Now()
	chkRep, chkErr := check.Run(check.Input{
		Mode:         check.ModeFull,
		Config:       headCfg,
		BaseConfig:   baseCfgPtr,
		BaseTree:     in.Probe.B,
		TargetTree:   in.Probe.H,
		CheckScope:   in.Projection.Head.Check,
		ReadBlob:     loader.HeadReader(),
		ReadBaseBlob: loader.BaseReader(),
	})
	elapsedMs := time.Since(t0).Milliseconds()
	plan.FinalCheckMs = elapsedMs

	if chkErr != nil {
		code, ok := errcode.CodeOf(chkErr)
		if !ok || code != errcode.ErrCheckFailed {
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
	} else {
		plan.Check = DomainGate{
			Status:     GatePassed,
			Candidate:  "head",
			Digest:     in.Probe.HeadOID,
			DurationMs: elapsedMs,
		}
	}

	// Reuse candidate-bound manual confirmation evaluated by verify.CheckCache (zero duplicate disk reads).
	if manualRep != nil && len(manualRep.Items) > 0 {
		if plan.Release == nil {
			plan.Release = &ReleaseRouteInfo{Version: meta.Version}
		}
		plan.Release.ManualItems = append([]string(nil), manualRep.Items...)
		plan.Release.ManualConfirmed = manualRep.Confirmed
		plan.Release.ManualDigest = manualRep.ManualDigest
		if !manualRep.Confirmed {
			confirmCmd := manualRep.ConfirmationCommand
			if confirmCmd == "" {
				confirmCmd = "mdf verify --release --confirm-manual"
			}
			plan.Release.ManualConfirmationCommand = confirmCmd
			plan.NextStage = StagePublish
			plan.NextAction = "confirm_release_manual"
			plan.BlockReason = "release_manual_unconfirmed"
			plan.DispatchHint = &dispatch.Hint{
				Role:     "release_manual_confirmation",
				Scope:    append([]string(nil), manualRep.Items...),
				ReadOnly: true,
			}
			return applyUntil(plan, in.Until), nil
		}
	}

	plan.NextStage = StagePublish
	plan.NextAction = "publish_release"
	if plan.Mode == ModeGateH {
		plan.BlockReason = "release_not_published"
	}
	return applyUntil(plan, in.Until), nil
}

// isReleaseConsolidated checks whether tree contains a valid non-empty CHANGELOG.md section for
// bareVer (and, if release-notes.json is present, a valid audited release-notes-<ver>.html).
func isReleaseConsolidated(tree gitprobe.TreeView, bareVer string, readBlob func(string) ([]byte, error)) (bool, string) {
	if _, ok := tree.Get("CHANGELOG.md"); !ok {
		return false, "release_consolidate_required"
	}
	clBytes, err := readBlob("CHANGELOG.md")
	if err != nil {
		return false, "release_consolidate_required"
	}
	_, sec, _, err := release.ParseChangelogSection(clBytes, bareVer, release.ErrReleaseInvalid)
	if err != nil || sec == nil || !release.SectionHasItems(*sec) {
		return false, "release_consolidate_required"
	}

	jsonPath := release.ReleaseNotesJSONPath(bareVer)
	if _, hasJSON := tree.Get(jsonPath); hasJSON {
		htmlPath := release.ReleaseNotesHTMLPath(bareVer)
		if _, hasHTML := tree.Get(htmlPath); !hasHTML {
			return false, "release_notes_required"
		}
		htmlBytes, hErr := readBlob(htmlPath)
		if hErr != nil {
			return false, "release_notes_required"
		}
		entries, eErr := release.ParseChangelogEntries(*sec)
		if eErr != nil {
			return false, "release_notes_invalid"
		}
		if aErr := release.AuditRenderedHTML(string(htmlBytes), entries); aErr != nil {
			return false, "release_notes_invalid"
		}
	}
	return true, ""
}

func hasMergeHead(gitDir string) bool {
	if gitDir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(gitDir, "MERGE_HEAD"))
	return err == nil
}
