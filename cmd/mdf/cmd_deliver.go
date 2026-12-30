package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/no7mks/mdf/internal/check"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dist"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/fact"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/pr"
	"github.com/no7mks/mdf/internal/release"
	"github.com/no7mks/mdf/internal/route"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/verify"
	"github.com/no7mks/mdf/internal/workitem"
)

func init() {
	Register(newDeliverCommand(prWatchDeps{
		Runner: forge.OSExecRunner{},
		Git:    gitprobe.ExecGitRunner{},
		Clock:  pr.RealClock{},
	}))
}

func newDeliverCommand(deps prWatchDeps) Command {
	return Command{
		Name:    "deliver",
		Group:   "delivery",
		Summary: "按唯一路由表推进普通交付流（支持 --once / --until / --yolo / --sudo / --hypothesis；pr 模式下 --yolo 提交 PR 后以 NoWatch 返回 submitted，需后续运行 mdf pr watch 与 mdf close-out）",
		Usage:   "mdf deliver [--once] [--until <stage>] [--against <ref>] [--yolo] [--pre-finish-handled] [--sudo <reason>] [--hypothesis <text>]",
		Run: func(ctx *Context, args []string) error {
			return runDeliver(ctx, args, false, deps)
		},
	}
}

type deliverCLIArgs struct {
	once             bool
	until            route.Stage
	against          string
	yolo             bool
	preFinishHandled bool
	sudo             string
	sudoSpan         argSpan
	hypothesis       string
	repoSlug         string
	repoRef          forge.RepoRef
}

func parseDeliverArgs(args []string, forceOnce bool) (deliverCLIArgs, error) {
	out := deliverCLIArgs{once: forceOnce}
	fc := newFlagCursor(args)

	cmdName := "deliver"
	if forceOnce {
		cmdName = "next"
	}

	for fc.i = 0; fc.i < len(args); fc.i++ {
		raw := args[fc.i]
		if !strings.HasPrefix(raw, "-") {
			return deliverCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unexpected positional argument %q for %s", raw, cmdName))
		}
		name, inline, hasInline := splitFlag(raw)
		switch name {
		case "--once":
			if forceOnce {
				return deliverCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "unknown flag \"--once\" for next")
			}
			if err := fc.boolFlag(name, hasInline); err != nil {
				return deliverCLIArgs{}, err
			}
			out.once = true
		case "--until":
			if forceOnce {
				return deliverCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "unknown flag \"--until\" for next")
			}
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return deliverCLIArgs{}, err
			}
			st, err := route.NormalizeStage(val)
			if err != nil {
				return deliverCLIArgs{}, err
			}
			out.until = st
		case "--against":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return deliverCLIArgs{}, err
			}
			if err := config.ValidateTargetRef(val); err != nil {
				return deliverCLIArgs{}, err
			}
			out.against = val
		case "--yolo":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return deliverCLIArgs{}, err
			}
			out.yolo = true
		case preFinishHandledFlag:
			if err := fc.boolFlag(name, hasInline); err != nil {
				return deliverCLIArgs{}, err
			}
			out.preFinishHandled = true
		case "--sudo":
			start := fc.i
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return deliverCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return deliverCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --sudo requires a non-empty reason")
			}
			out.sudo = strings.TrimSpace(val)
			out.sudoSpan = argSpan{set: true, start: start, end: fc.i + 1}
		case "--hypothesis":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return deliverCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return deliverCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --hypothesis requires a non-empty value")
			}
			out.hypothesis = strings.TrimSpace(val)
		case "--repo":
			slug, ref, err := fc.repoFlag(inline, hasInline)
			if err != nil {
				return deliverCLIArgs{}, err
			}
			out.repoSlug = slug
			out.repoRef = ref
		default:
			return deliverCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for %s", raw, cmdName))
		}
	}
	return out, nil
}

type deliverOutput struct {
	Status              string            `json:"status"` // "advanced", "awaiting_agent", "awaiting_commit", "awaiting_confirmation", "stopped_until", "skipped", "merged", "already_merged", "submitted"
	StepsExecuted       []string          `json:"steps_executed,omitempty"`
	SkippedStage        route.Stage       `json:"skipped_stage,omitempty"`
	Skip                *route.SkipRecord `json:"skip,omitempty"`
	Verify              *verify.Report    `json:"verify,omitempty"`
	Merge               *pr.MergeResult   `json:"merge,omitempty"`
	Submit              *pr.SubmitResult  `json:"submit,omitempty"`
	Landing             *pr.LandingState  `json:"landing,omitempty"`
	FollowupArgs        []string          `json:"followup_args,omitempty"`
	FollowupCommand     string            `json:"followup_command,omitempty"`
	ConfirmationArgs    []string          `json:"confirmation_args,omitempty"`
	ConfirmationCommand string            `json:"confirmation_command,omitempty"`
	Route               route.Plan        `json:"route"`
}

func runDeliver(ctx *Context, args []string, forceOnce bool, deps prWatchDeps) error {
	return runDeliverWithContext(ctx, args, forceOnce, deps, nil)
}

type deliverRestoreHook struct {
	ShouldDeferFetch func(repo gitprobe.RepoInfo, probeRes gitprobe.ProbeResult, wiClient forge.WorkItemClient) bool
	Run              func(ctx context.Context, repo gitprobe.RepoInfo, probeRes gitprobe.ProbeResult, slug string, wiClient forge.WorkItemClient) (restored bool, warnings []string, err error)
}

func runDeliverWithContext(ctx *Context, args []string, forceOnce bool, deps prWatchDeps, initialWarnings []string) error {
	return runDeliverWithContextHook(ctx, args, forceOnce, deps, initialWarnings, nil)
}

func runDeliverWithContextHook(ctx *Context, args []string, forceOnce bool, deps prWatchDeps, initialWarnings []string, restoreBinding *deliverRestoreHook) error {
	parsed, err := parseDeliverArgs(args, forceOnce)
	if err != nil {
		return err
	}
	cmdName := "deliver"
	if forceOnce {
		cmdName = "next"
	}

	workDir, err := resolveWorkDir(ctx)
	if err != nil {
		return err
	}
	gitRunner := deps.Git
	if gitRunner == nil {
		gitRunner = gitprobe.ExecGitRunner{}
	}
	execRunner := deps.Runner
	if execRunner == nil {
		execRunner = forge.OSExecRunner{}
	}
	clock := deps.Clock
	if clock == nil {
		clock = pr.RealClock{}
	}

	repo, err := gitprobe.DiscoverRepo(workDir)
	if err != nil {
		return err
	}

	targetOverride := parsed.against
	if targetOverride == "" {
		targetOverride = prefetchDeliveryTargetRef(repo)
	}
	eff, err := config.LoadEffective(repo.Root, config.Overrides{TargetRef: targetOverride})
	if err != nil {
		return err
	}

	effectiveYolo := parsed.yolo || eff.User.Interaction.ConfirmMode == "yolo"
	pendingSudo := parsed.sudo
	bg := context.Background()

	var (
		stepsExecuted        []string
		lastVerify           *verify.Report
		freshExternalDigests = make(map[string]string)
		checkedLandHead      string
		freshLandCheckedFor  string
		cachedOpenPRHead     string
		cachedOpenPRResolved bool
		cachedOpenPR         *forge.PullRequest
		openPRAttemptedHead  string
		validatedOpenPRHead  string
		cachedClient         forge.PRClient
		cachedClientErr      error
		clientResolved       bool
	)

	canReachPreFinishHook := func(plan route.Plan, b workitem.DeliveryBinding, effCfg config.EffectiveConfig) bool {
		untilAllows := parsed.until == "" ||
			route.StageOrdinalForFlow(plan.Flow, parsed.until) > route.StageOrdinalForFlow(plan.Flow, route.StagePreFinish)
		verifyBlocked := plan.NextStage == route.StageVerify &&
			plan.Verify.Status == route.GateBlocked &&
			plan.Verify.Reason == "required_tests_unmet" &&
			(pendingSudo == "" || plan.Verify.Digest == "")
		return b.Partial &&
			effCfg.Repo.MergeMode == "pr" &&
			!plan.StoppedUntil &&
			untilAllows &&
			plan.PreFinish != nil && !plan.PreFinish.Status.IsSatisfied() &&
			(plan.NextStage == route.StagePreFinish ||
				(plan.NextStage == route.StageVerify && plan.CodeReview.Status.IsSatisfied() && !verifyBlocked) ||
				(pendingSudo != "" && plan.NextStage == route.StageCodeReview && plan.CodeReview.Digest != ""))
	}

	getPRClient := func() (forge.PRClient, error) {
		if !clientResolved {
			cachedClient, cachedClientErr = resolvePRClient(deps, gitRunner, execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef)
			clientResolved = true
		}
		return cachedClient, cachedClientErr
	}
	getWorkItemClient := func() forge.WorkItemClient {
		c, _ := getPRClient()
		return resolveWorkItemClientForDelivery(c, gitRunner, execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef)
	}

	evalRoute := func(curEff config.EffectiveConfig, mode route.EvalMode, probeRes gitprobe.ProbeResult, proj scope.Projection, slug string, binding workitem.DeliveryBinding, remoteLanding *pr.LandingState) (route.Plan, error) {
		loader := fact.NewBlobLoader(repo.Root, probeRes, gitRunner)
		return route.Evaluate(bg, route.Input{
			Mode:                 mode,
			Repo:                 repo,
			EffectiveConfig:      curEff,
			Probe:                probeRes,
			Projection:           proj,
			DeliverySlug:         slug,
			Until:                parsed.until,
			RemoteLanding:        remoteLanding,
			RequiredTests:        workitem.RequiredTestsMap(binding.RegressionSpecs),
			RequireFreshExternal: true,
			FreshExternalDigests: freshExternalDigests,
			PreFinishHandled:     parsed.preFinishHandled,
			GitRunner:            gitRunner,
			Loader:               loader,
		})
	}

	evalOnce := func(remoteLanding *pr.LandingState) (gitprobe.ProbeResult, scope.Projection, route.Plan, string, config.EffectiveConfig, config.EffectiveConfig, workitem.DeliveryBinding, bool, error) {
		probeRes, proj, loader, pErr := probeAndProjectForConfig(repo, eff, parsed.against != "", gitRunner)
		if pErr != nil {
			return gitprobe.ProbeResult{}, scope.Projection{}, route.Plan{}, "", config.EffectiveConfig{}, config.EffectiveConfig{}, workitem.DeliveryBinding{}, false, pErr
		}
		if proj.BranchKind != scope.BranchDelivery {
			return gitprobe.ProbeResult{}, scope.Projection{}, route.Plan{}, "", config.EffectiveConfig{}, config.EffectiveConfig{}, workitem.DeliveryBinding{}, false, errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot run mdf %s on %s branch %q", cmdName, proj.BranchKind, probeRes.Branch))
		}
		headEff, hErr := resolveHeadEffectiveConfig(eff, probeRes, loader, targetOverride)
		if hErr != nil {
			headEff = eff
		}
		slug := deriveDeliverySlug(probeRes.Branch)
		binding, hasBinding, bErr := workitem.ReadDeliveryBinding(repo.CommonDir, slug)
		if bErr != nil {
			return gitprobe.ProbeResult{}, scope.Projection{}, route.Plan{}, "", config.EffectiveConfig{}, config.EffectiveConfig{}, workitem.DeliveryBinding{}, false, bErr
		}
		plan, rErr := evalRoute(eff, route.ModeAdvance, probeRes, proj, slug, binding, remoteLanding)
		if rErr != nil {
			return gitprobe.ProbeResult{}, scope.Projection{}, route.Plan{}, "", config.EffectiveConfig{}, config.EffectiveConfig{}, workitem.DeliveryBinding{}, false, rErr
		}
		activeEff := eff
		if plan.Candidate == "head" && remoteLanding == nil {
			activeEff = headEff
			if headEff.TargetRef != eff.TargetRef || preferRemoteTrackingTarget(headEff, parsed.against != "") != preferRemoteTrackingTarget(eff, parsed.against != "") {
				hProbe, hProj, _, hpErr := probeAndProjectForConfig(repo, headEff, parsed.against != "", gitRunner)
				if hpErr != nil {
					return gitprobe.ProbeResult{}, scope.Projection{}, route.Plan{}, "", config.EffectiveConfig{}, config.EffectiveConfig{}, workitem.DeliveryBinding{}, false, hpErr
				}
				if hProj.BranchKind != scope.BranchDelivery {
					return gitprobe.ProbeResult{}, scope.Projection{}, route.Plan{}, "", config.EffectiveConfig{}, config.EffectiveConfig{}, workitem.DeliveryBinding{}, false, errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot run mdf %s on %s branch %q", cmdName, hProj.BranchKind, hProbe.Branch))
				}
				hPlan, hrErr := evalRoute(headEff, route.ModeGateH, hProbe, hProj, slug, binding, nil)
				if hrErr != nil {
					return gitprobe.ProbeResult{}, scope.Projection{}, route.Plan{}, "", config.EffectiveConfig{}, config.EffectiveConfig{}, workitem.DeliveryBinding{}, false, hrErr
				}
				hPlan.Mode = route.ModeAdvance
				probeRes, proj, plan = hProbe, hProj, hPlan
			}
		}
		return probeRes, proj, plan, slug, activeEff, headEff, binding, hasBinding, nil
	}

	lastMergeMode := eff.Repo.MergeMode
	lastBindingPartial := false
	writeDeliver := func(status string, plan route.Plan, out deliverOutput) error {
		if !plan.StoppedUntil && plan.NextStage == route.StagePreFinish && (status == "advanced" || status == "skipped") {
			status = "awaiting_agent"
		}
		out.Status = status
		out.StepsExecuted = stepsExecuted
		out.Verify = lastVerify
		out.Route = plan
		fArgs, cArgs := buildDeliverNextActions(cmdName, parsed, status, plan, out, lastBindingPartial, lastMergeMode)
		if (status == "awaiting_agent" && plan.NextStage == route.StagePreFinish) ||
			(parsed.preFinishHandled && len(cArgs) == 0 && (status == "awaiting_agent" || status == "awaiting_commit" || status == "advanced")) {
			fArgs = rebuildArgsStrippingSpan(cmdName, args, parsed.sudoSpan, parsed.preFinishHandled, preFinishHandledFlag)
			hint, _ := attachFollowupToHint(plan.DispatchHint, fArgs)
			plan.DispatchHint = hint
		}
		if len(fArgs) > 0 {
			out.FollowupArgs = fArgs
			out.FollowupCommand = dist.FormatFollowupCommand(fArgs)
		}
		if len(cArgs) > 0 {
			out.ConfirmationArgs = cArgs
			out.ConfirmationCommand = dist.FormatFollowupCommand(cArgs)
		}
		return writeEnvelopeWithHint(ctx.Stdout, cmdName, out, plan.DispatchHint, mergeUniqueWarnings(initialWarnings, plan.Warnings))
	}

	// Bounded deterministic advancement loop (at most 8 transitions in a single CLI invocation).
	for iter := 0; iter < 8; iter++ {
		probeRes, proj, plan, slug, activeEff, headEff, binding, hasBinding, err := evalOnce(nil)
		if err != nil {
			return err
		}
		lastMergeMode = activeEff.Repo.MergeMode
		lastBindingPartial = binding.Partial

		// B2: When W passed all 3 domains and H is missing relevant uncommitted changes,
		// pause cleanly at awaiting_commit without running verify(CandidateHead) or writing StallTracker.
		isAwaitingCommit := plan.Candidate == "head" && (plan.NextAction == "commit_verified_changes" || len(plan.RelevantWHDiverged) > 0)

		// B1 (#42/#49): Reuse pr.CheckLanding + single route.Evaluate at most once per HeadOID
		// so already-landed branches never run verify/cr/fa/push/CreatePR, without unconditional per-iteration network calls.
		unpublishedRelease := plan.Flow == "release" && (plan.Release == nil || plan.Release.PublishedCommit == "")
		var confirmedLanding *pr.LandingState
		if !isAwaitingCommit && !unpublishedRelease && checkedLandHead != probeRes.HeadOID && !probeRes.Unborn && forge.IsValidSHA40(probeRes.HeadOID) {
			checkedLandHead = probeRes.HeadOID
			deferFetch := false
			if restoreBinding != nil && restoreBinding.ShouldDeferFetch != nil {
				deferFetch = restoreBinding.ShouldDeferFetch(repo, probeRes, getWorkItemClient())
			}
			meta, _ := readDeliveryMetaForBranch(repo.CommonDir, probeRes.Branch)
			var validateOpenPR func(*forge.PullRequest) error
			if canReachPreFinishHook(plan, binding, headEff) {
				validateOpenPR = func(openPR *forge.PullRequest) error {
					wiClient := getWorkItemClient()
					prClient, _ := getPRClient()
					if err := validatePartialOpenPR(openPR, binding, meta, prClient, wiClient, gitRunner, execRunner, repo.Root, workDir); err != nil {
						return err
					}
					validatedOpenPRHead = probeRes.HeadOID
					return nil
				}
			}
			land, freshTip, didFresh, openPR, openPRResolved, lErr := detectDeliverLanding(bg, deliverLandingInput{
				WorkDir:              repo.Root,
				MergeMode:            headEff.Repo.MergeMode,
				Remote:               "origin",
				Branch:               probeRes.Branch,
				TargetRef:            headEff.TargetRef,
				LocalHeadOID:         probeRes.HeadOID,
				InitialBase:          meta.BaseOID,
				IsShallow:            repo.IsShallow,
				Probe:                probeRes,
				Projection:           proj,
				Exec:                 execRunner,
				GetPRClient:          getPRClient,
				StrictRemote:         false,
				DeferTipAdvanceFetch: deferFetch,
				BindingPartial:       binding.Partial,
				ValidateOpenPR:       validateOpenPR,
				OnPRLookup:           func() { openPRAttemptedHead = probeRes.HeadOID },
			})
			if lErr != nil {
				return lErr
			}
			if openPRResolved {
				cachedOpenPRHead = probeRes.HeadOID
				cachedOpenPRResolved = true
				cachedOpenPR = openPR
			}
			if didFresh {
				freshLandCheckedFor = probeRes.HeadOID
			}
			if land != nil && land.Merged {
				confirmedLanding = land
				mergedPlan, mErr := evalRoute(headEff, route.ModeAdvance, probeRes, proj, slug, binding, confirmedLanding)
				if mErr != nil {
					return mErr
				}
				plan = mergedPlan
				isAwaitingCommit = false
			} else if didFresh && parsed.against == "" && headEff.Repo.MergeMode == "pr" && preferRemoteTrackingTarget(activeEff, false) {
				changed, cbErr := mergeBaseChanged(gitRunner, repo.Root, probeRes, freshTip)
				if cbErr != nil {
					return cbErr
				}
				if changed {
					probeRes, proj, plan, slug, activeEff, headEff, binding, hasBinding, err = evalOnce(nil)
					if err != nil {
						return err
					}
					lastMergeMode = activeEff.Repo.MergeMode
					lastBindingPartial = binding.Partial
					isAwaitingCommit = plan.Candidate == "head" && (plan.NextAction == "commit_verified_changes" || len(plan.RelevantWHDiverged) > 0)
				}
			}
		}

		// For bare `mdf fix` on an unmerged delivery branch with missing binding, restore binding
		// strictly AFTER the landing check so already-merged branches short-circuit without GetWorkItem or reopen.
		if restoreBinding != nil && plan.NextStage != route.StageCloseOut {
			fn := restoreBinding.Run
			restoreBinding = nil
			restored, rWarnings, rErr := fn(bg, repo, probeRes, slug, getWorkItemClient())
			if rErr != nil {
				return rErr
			}
			initialWarnings = mergeUniqueWarnings(initialWarnings, rWarnings)
			if restored {
				probeRes, proj, plan, slug, activeEff, headEff, binding, hasBinding, err = evalOnce(nil)
				if err != nil {
					return err
				}
				lastMergeMode = activeEff.Repo.MergeMode
				lastBindingPartial = binding.Partial
				isAwaitingCommit = plan.Candidate == "head" && (plan.NextAction == "commit_verified_changes" || len(plan.RelevantWHDiverged) > 0)
			}
		}

		if plan.StoppedUntil {
			return writeDeliver("stopped_until", plan, deliverOutput{Landing: confirmedLanding})
		}

		if isAwaitingCommit {
			return writeDeliver("awaiting_commit", plan, deliverOutput{})
		}

		// Unified read-only partial open-PR check strictly BEFORE RecordSkip, verify.Run, or pre_finish dispatch.
		// Only executes a fallback ResolvePR when no PR lookup has been attempted for this HeadOID (so auth/read
		// failures from detectDeliverLanding preserve their single-call degradation without retrying immediately).
		if canReachPreFinishHook(plan, binding, headEff) && validatedOpenPRHead != probeRes.HeadOID {
			if openPRAttemptedHead != probeRes.HeadOID {
				prClient, _ := getPRClient()
				if prClient != nil {
					openPRAttemptedHead = probeRes.HeadOID
					openPR, rErr := resolveOpenExistingPRForPartial(bg, prClient, probeRes.Branch, headEff.TargetRef, 0)
					if rErr != nil {
						return rErr
					}
					cachedOpenPRHead = probeRes.HeadOID
					cachedOpenPRResolved = true
					cachedOpenPR = openPR
				}
			}
			if cachedOpenPRResolved && cachedOpenPRHead == probeRes.HeadOID && cachedOpenPR != nil {
				meta, _ := readDeliveryMetaForBranch(repo.CommonDir, probeRes.Branch)
				wiClient := getWorkItemClient()
				prClient, _ := getPRClient()
				if err := validatePartialOpenPR(cachedOpenPR, binding, meta, prClient, wiClient, gitRunner, execRunner, repo.Root, workDir); err != nil {
					return err
				}
				validatedOpenPRHead = probeRes.HeadOID
			}
		}

		// Handle single-stage !sudo skip (N4: consumes pendingSudo strictly once for current stage).
		if pendingSudo != "" {
			if plan.BlockReason == "release_manual_unconfirmed" {
				return errcode.New(errcode.ErrInvalidUsage, "flag --sudo cannot bypass release manual confirmation; review manual items and run 'mdf verify --release --confirm-manual'")
			}
			var skipDigest string
			switch plan.NextStage {
			case route.StageVerify:
				skipDigest = plan.Verify.Digest
			case route.StageCodeReview:
				skipDigest = plan.CodeReview.Digest
			case route.StageFact:
				skipDigest = plan.Fact.Digest
			case route.StageCheck:
				if plan.BlockReason == "check_failed" {
					skipDigest = probeRes.HeadOID
				}
			}
			if skipDigest != "" {
				skippedStage := plan.NextStage
				rec, sErr := route.RecordSkip(repo.CommonDir, slug, skippedStage, skipDigest, pendingSudo, nil)
				if sErr != nil {
					return sErr
				}
				pendingSudo = ""
				stepsExecuted = append(stepsExecuted, fmt.Sprintf("skip:%s", skippedStage))
				_, _, nextPlan, _, _, _, _, _, rErr := evalOnce(nil)
				if rErr != nil {
					return rErr
				}
				if parsed.once || nextPlan.StoppedUntil {
					st := "skipped"
					if nextPlan.StoppedUntil {
						st = "stopped_until"
					}
					return writeDeliver(st, nextPlan, deliverOutput{
						SkippedStage: skippedStage,
						Skip:         &rec,
					})
				}
				continue
			}
			pendingSudo = ""
		}

		switch plan.NextStage {
		case route.StageCloseOut:
			// Strict separation of merge confirmation vs cleanup authorization:
			// never auto-delete worktree or branch inside deliver; hand off cleanly to `mdf close-out`.
			if !effectiveYolo {
				return writeDeliver("awaiting_confirmation", plan, deliverOutput{Landing: confirmedLanding})
			}
			return writeDeliver("already_merged", plan, deliverOutput{Landing: confirmedLanding})

		case route.StageImplement, route.StageCodeReview, route.StagePreFinish, route.StageFact:
			// Passive IoC: never invoke external Agent CLIs; --yolo NEVER bypasses LLM or pre_finish gates (N11).
			return writeDeliver("awaiting_agent", plan, deliverOutput{})

		case route.StageConsolidate:
			if plan.Flow != "release" || plan.Release == nil {
				return writeDeliver("awaiting_confirmation", plan, deliverOutput{})
			}
			recRes, cErr := release.Reconcile(release.ReconcileOptions{
				RepoRoot:  repo.Root,
				CommonDir: repo.CommonDir,
				Branch:    probeRes.Branch,
				TargetRef: activeEff.TargetRef,
				Slug:      slug,
				Version:   plan.Release.Version,
				Runner:    gitRunner,
			})
			if cErr != nil {
				return cErr
			}
			if recRes.VersionAdvice != nil && recRes.VersionAdvice.Warning != "" {
				initialWarnings = mergeUniqueWarnings(initialWarnings, []string{recRes.VersionAdvice.Warning})
			}
			stepsExecuted = append(stepsExecuted, "consolidate")
			if parsed.once {
				_, _, nextPlan, _, _, _, _, _, rErr := evalOnce(nil)
				if rErr != nil {
					return rErr
				}
				return writeDeliver("advanced", nextPlan, deliverOutput{})
			}

		case route.StagePublish:
			if plan.BlockReason == "release_manual_unconfirmed" || !effectiveYolo {
				return writeDeliver("awaiting_confirmation", plan, deliverOutput{})
			}
			if plan.Release == nil {
				return errcode.New(errcode.ErrDeliveryBlocked, "missing release metadata for StagePublish")
			}
			cClient, hasForge, forgeProvider, cErr := resolveCommitChecksClient(publishDeps{Runner: execRunner, Git: gitRunner, Clock: clock}, gitRunner, execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef)
			if cErr != nil {
				return cErr
			}
			watchFn := buildCommitWatchFn(cClient, clock, 0, 0, false, false)
			if _, pErr := release.Publish(bg, release.PublishOptions{
				RepoRoot:      repo.Root,
				CommonDir:     repo.CommonDir,
				Branch:        probeRes.Branch,
				TargetRef:     activeEff.TargetRef,
				Slug:          slug,
				Version:       plan.Release.Version,
				TargetCommit:  probeRes.HeadOID,
				MergeMode:     activeEff.Repo.MergeMode,
				Remote:        "origin",
				HasForge:      hasForge,
				RepoSlug:      parsed.repoSlug,
				ForgeProvider: forgeProvider,
				PersistMeta:   true,
				Runner:        gitRunner,
				WatchChecks:   watchFn,
			}); pErr != nil {
				return pErr
			}
			stepsExecuted = append(stepsExecuted, "publish")
			if parsed.once {
				_, _, nextPlan, _, _, _, _, _, rErr := evalOnce(nil)
				if rErr != nil {
					return rErr
				}
				return writeDeliver("advanced", nextPlan, deliverOutput{})
			}

		case route.StageVerify:
			reqTests := workitem.RequiredTestsMap(binding.RegressionSpecs)
			if plan.Verify.Status == route.GateBlocked && plan.Verify.Reason == "required_tests_unmet" {
				return requiredTestsBlockedError(plan.Verify.Reason, plan.Verify.UnmetRequiredTests, reqTests)
			}
			cand := verify.CandidateWorktree
			if plan.Candidate == "head" {
				cand = verify.CandidateHead
			}
			isPrePublishRelease := plan.Flow == "release" && plan.Release != nil && plan.Release.PublishedCommit == ""
			vCtx, stopSig := signal.NotifyContext(bg, os.Interrupt, syscall.SIGTERM)
			vRep, vErr := verify.Run(vCtx, verify.Options{
				Repo:                 repo,
				EffectiveConfig:      activeEff,
				Probe:                probeRes,
				Candidate:            cand,
				Full:                 isPrePublishRelease,
				Release:              isPrePublishRelease,
				PersistFailureLogs:   true,
				RequiredTests:        reqTests,
				RequireFreshExternal: true,
				FreshExternalDigests: freshExternalDigests,
				GitRunner:            gitRunner,
			})
			vCtxErr := vCtx.Err()
			stopSig()
			lastVerify = &vRep
			if vErr != nil {
				if errors.Is(vCtxErr, context.Canceled) {
					return errcode.Wrap(verify.ErrVerifyFailed, "verification interrupted", vCtxErr)
				}
				if vRep.Reason == "required_tests_unmet" {
					return requiredTestsBlockedError(vRep.Reason, vRep.UnmetRequiredTests, reqTests)
				}
				failCount, sig, excl := summarizeVerifyFailure(vRep, vErr)
				if _, stallErr := route.RecordFailure(repo.CommonDir, slug, route.FailureObservation{
					Stage:            route.StageVerify,
					InputDigest:      plan.Verify.Digest,
					FailureSignature: sig,
					Hypothesis:       parsed.hypothesis,
					FailureCount:     failCount,
					ExcludedPath:     excl,
				}, nil); stallErr != nil {
					return enrichStallErrorWithFailureLogs(vRep, stallErr)
				}
				return enrichVerifyFailureError(vRep, vErr)
			}
			for _, m := range vRep.Modules {
				if m.Dispatched && m.Status == "passed" && m.InputDigest != "" {
					freshExternalDigests[m.Name] = m.InputDigest
				}
			}
			if vRep.RepoVerification != nil && vRep.RepoVerification.Dispatched && vRep.RepoVerification.Status == "passed" && vRep.RepoVerification.InputDigest != "" {
				freshExternalDigests["*"] = vRep.RepoVerification.InputDigest
			}
			_ = route.ResetStall(repo.CommonDir, slug)
			freshLandCheckedFor = ""
			stepsExecuted = append(stepsExecuted, "verify")
			if denyErr := verifyCacheDeniedError(vRep); denyErr != nil {
				return denyErr
			}
			externalPrecheckOnly := plan.Verify.Reason == "external_state"
			if parsed.once && !externalPrecheckOnly {
				_, _, nextPlan, _, _, _, _, _, rErr := evalOnce(nil)
				if rErr != nil {
					return rErr
				}
				return writeDeliver("advanced", nextPlan, deliverOutput{})
			}

		case route.StageCheck:
			if plan.BlockReason == "empty_delivery_commits" || plan.NextAction == "commit_verified_changes" {
				return writeDeliver("awaiting_commit", plan, deliverOutput{})
			}
			if plan.BlockReason == "check_failed" {
				sig := summarizeCheckFailure(plan.CheckFindings)
				if _, stallErr := route.RecordFailure(repo.CommonDir, slug, route.FailureObservation{
					Stage:            route.StageCheck,
					InputDigest:      probeRes.HeadOID,
					FailureSignature: sig,
					Hypothesis:       parsed.hypothesis,
					FailureCount:     len(plan.CheckFindings),
				}, nil); stallErr != nil {
					return stallErr
				}
				return gateHBlockError(plan)
			}
			return writeDeliver("awaiting_commit", plan, deliverOutput{})

		case route.StageMerge:
			meta, _ := readDeliveryMetaForBranch(repo.CommonDir, probeRes.Branch)
			if err := guardSupportBackflow(gitRunner, repo.Root, activeEff, probeRes, meta); err != nil {
				return err
			}
			if !effectiveYolo {
				return writeDeliver("awaiting_confirmation", plan, deliverOutput{})
			}
			wiClient := getWorkItemClient()
			var partialClient forge.WorkItemClient
			if binding.Partial {
				partialClient = resolvePartialAutoCloseClient(nil, wiClient, gitRunner, execRunner, repo.Root, workDir)
			}
			wiCheck, wiErr := checkWorkItemBeforeWrite(bg, preWriteWorkItemInput{
				Repo:          repo,
				Eff:           activeEff,
				Probe:         probeRes,
				RepoSlug:      parsed.repoSlug,
				GitRunner:     gitRunner,
				Client:        wiClient,
				PartialClient: partialClient,
				HasBinding:    hasBinding,
				Binding:       binding,
			})
			if wiErr != nil {
				return wiErr
			}
			plan.Warnings = mergeUniqueWarnings(plan.Warnings, wiCheck.Warnings)
			mRes, mErr := pr.Merge(bg, pr.MergeOptions{
				WorkDir:      repo.Root,
				MergeMode:    "local",
				Branch:       probeRes.Branch,
				TargetRef:    activeEff.TargetRef,
				LocalHeadOID: probeRes.HeadOID,
				InitialBase:  meta.BaseOID,
				IsShallow:    repo.IsShallow,
				Exec:         execRunner,
			})
			if mErr != nil {
				return mErr
			}
			_ = route.ResetStall(repo.CommonDir, slug)
			stepsExecuted = append(stepsExecuted, "merge")
			plan.NextStage = route.StageCloseOut
			plan.NextAction = "close_out"
			return writeDeliver("merged", plan, deliverOutput{Merge: &mRes, Landing: &mRes.Landing})

		case route.StagePR:
			meta, _ := readDeliveryMetaForBranch(repo.CommonDir, probeRes.Branch)
			if err := guardSupportBackflow(gitRunner, repo.Root, activeEff, probeRes, meta); err != nil {
				return err
			}
			if !effectiveYolo {
				return writeDeliver("awaiting_confirmation", plan, deliverOutput{})
			}
			wiClient := getWorkItemClient()
			client, cErr := getPRClient()
			var (
				partialClient forge.WorkItemClient
				existingPR    *forge.PullRequest
			)
			if binding.Partial {
				partialClient = resolvePartialAutoCloseClient(client, wiClient, gitRunner, execRunner, repo.Root, workDir)
				if cachedOpenPRResolved && cachedOpenPRHead == probeRes.HeadOID {
					existingPR = cachedOpenPR
				} else if client != nil {
					var rErr error
					existingPR, rErr = resolveOpenExistingPRForPartial(bg, client, probeRes.Branch, activeEff.TargetRef, 0)
					if rErr != nil {
						return rErr
					}
					cachedOpenPRHead = probeRes.HeadOID
					cachedOpenPRResolved = true
					cachedOpenPR = existingPR
				}
			}
			wiCheck, wiErr := checkWorkItemBeforeWrite(bg, preWriteWorkItemInput{
				Repo:          repo,
				Eff:           activeEff,
				Probe:         probeRes,
				RepoSlug:      parsed.repoSlug,
				GitRunner:     gitRunner,
				Client:        wiClient,
				PartialClient: partialClient,
				ExistingPR:    existingPR,
				HasBinding:    hasBinding,
				Binding:       binding,
			})
			if wiErr != nil {
				return wiErr
			}
			if cErr != nil {
				return cErr
			}
			if freshLandCheckedFor != probeRes.HeadOID {
				land, freshTip, _, _, _, lErr := detectDeliverLanding(bg, deliverLandingInput{
					WorkDir:      repo.Root,
					MergeMode:    "pr",
					Remote:       "origin",
					Branch:       probeRes.Branch,
					TargetRef:    activeEff.TargetRef,
					LocalHeadOID: probeRes.HeadOID,
					InitialBase:  meta.BaseOID,
					IsShallow:    repo.IsShallow,
					Probe:        probeRes,
					Projection:   proj,
					Exec:         execRunner,
					GetPRClient:  getPRClient,
					StrictRemote: true,
				})
				if lErr != nil {
					return lErr
				}
				freshLandCheckedFor = probeRes.HeadOID
				if land != nil && land.Merged {
					mergedPlan, mErr := evalRoute(activeEff, route.ModeAdvance, probeRes, proj, slug, binding, land)
					if mErr != nil {
						return mErr
					}
					if mergedPlan.RemoteMerged {
						return writeDeliver("already_merged", mergedPlan, deliverOutput{Landing: land})
					}
				}
				if parsed.against == "" {
					changed, cbErr := mergeBaseChanged(gitRunner, repo.Root, probeRes, freshTip)
					if cbErr != nil {
						return cbErr
					}
					if changed {
						continue
					}
				}
			}
			issueRef := wiCheck.ItemID
			if issueRef == "" {
				issueRef = meta.IssueRef
			}
			subRes, sErr := pr.Submit(bg, client, pr.SubmitOptions{
				WorkDir:            repo.Root,
				Remote:             "origin",
				Branch:             probeRes.Branch,
				Base:               activeEff.TargetRef,
				LocalHeadOID:       probeRes.HeadOID,
				InitialBase:        meta.BaseOID,
				IssueRef:           issueRef,
				NoWatch:            true,
				IsShallow:          repo.IsShallow,
				ValidateTitleBody:  wiCheck.ValidateTitleBody,
				ValidateExistingPR: wiCheck.ValidateExistingPR,
				Clock:              clock,
				Exec:               execRunner,
			})
			if sErr != nil {
				return sErr
			}
			inReviewWarnings := syncWorkItemStatusBestEffort(bg, wiClient, issueRef, forge.StatusInReview)
			plan.Warnings = mergeUniqueWarnings(plan.Warnings, wiCheck.Warnings, inReviewWarnings)
			_ = route.ResetStall(repo.CommonDir, slug)
			stepsExecuted = append(stepsExecuted, "pr")
			return writeDeliver("submitted", plan, deliverOutput{Submit: &subRes})

		default:
			return writeDeliver("awaiting_confirmation", plan, deliverOutput{})
		}
	}

	_, _, finalPlan, _, _, _, _, _, err := evalOnce(nil)
	if err != nil {
		return err
	}
	return writeDeliver("advanced", finalPlan, deliverOutput{})
}

func buildDeliverCloseOutArgs(landing *pr.LandingState, repoSlug string, bindingPartial bool, mergeMode string) []string {
	prNum := 0
	if landing != nil && landing.Pull != nil {
		prNum = landing.Pull.Number
	}
	return buildCloseOutArgs("", prNum, repoSlug, bindingPartial, mergeMode == "pr")
}

func buildDeliverResumeArgs(cmdName string, parsed deliverCLIArgs) []string {
	args := []string{cmdName}
	if cmdName == "deliver" && parsed.once {
		args = append(args, "--once")
	}
	if cmdName == "deliver" && parsed.until != "" {
		args = append(args, "--until", string(parsed.until))
	}
	if parsed.against != "" {
		args = append(args, "--against", parsed.against)
	}
	if parsed.repoSlug != "" {
		args = append(args, "--repo", parsed.repoSlug)
	}
	return args
}

// buildDeliverNextActions splits safe auto-runnable followup_args from confirmation-required
// write commands (confirmation_args). Write milestones (pr/merge/publish/close-out/consolidate)
// are never placed in followup_args regardless of stop status.
func buildDeliverNextActions(
	cmdName string,
	parsed deliverCLIArgs,
	status string,
	plan route.Plan,
	out deliverOutput,
	bindingPartial bool,
	mergeMode string,
) (followupArgs, confirmationArgs []string) {
	switch status {
	case "submitted":
		if out.Submit != nil && out.Submit.Pull.Number > 0 {
			args := []string{"pr", "watch", "--pr", strconv.Itoa(out.Submit.Pull.Number)}
			if parsed.repoSlug != "" {
				args = append(args, "--repo", parsed.repoSlug)
			}
			if out.Submit.HeadSHA != "" {
				args = append(args, "--head", out.Submit.HeadSHA)
			}
			if bindingPartial {
				args = append(args, "--partial")
			}
			return args, nil
		}
		return nil, nil
	case "merged", "already_merged":
		return nil, buildDeliverCloseOutArgs(out.Landing, parsed.repoSlug, bindingPartial, mergeMode)
	case "awaiting_commit":
		return buildDeliverResumeArgs(cmdName, parsed), nil
	case "awaiting_agent", "stopped_until", "advanced", "skipped", "awaiting_confirmation":
		unpublishedRelease := plan.Flow == "release" && (plan.Release == nil || plan.Release.PublishedCommit == "")
		switch plan.NextStage {
		case route.StageCodeReview:
			args := []string{"cr"}
			if parsed.against != "" {
				args = append(args, "--against", parsed.against)
			}
			if plan.Candidate == "head" {
				args = append(args, "--candidate", "head")
			}
			return args, nil
		case route.StageFact:
			args := []string{"fa"}
			if parsed.against != "" {
				args = append(args, "--against", parsed.against)
			}
			if plan.Candidate == "head" {
				args = append(args, "--candidate", "head")
			}
			return args, nil
		case route.StageImplement:
			args := []string{"implement"}
			if parsed.against != "" {
				args = append(args, "--against", parsed.against)
			}
			return args, nil
		case route.StageVerify:
			args := []string{"verify"}
			if parsed.against != "" {
				args = append(args, "--against", parsed.against)
			}
			if plan.Candidate == "head" {
				args = append(args, "--candidate", "head")
			}
			if unpublishedRelease {
				args = append(args, "--release")
			}
			return args, nil
		case route.StageCheck:
			if plan.BlockReason == "empty_delivery_commits" || plan.NextAction == "commit_verified_changes" {
				return buildDeliverResumeArgs(cmdName, parsed), nil
			}
			args := []string{"check"}
			if unpublishedRelease {
				args = append(args, "--full")
			}
			if parsed.against != "" {
				args = append(args, "--against", parsed.against)
			}
			return args, nil
		case route.StageConsolidate:
			if plan.Flow == "release" && plan.Release != nil && plan.Release.Version != "" {
				return nil, []string{"consolidate", "--release", "--version", plan.Release.Version}
			}
			return nil, []string{"consolidate"}
		case route.StagePublish:
			if plan.BlockReason == "release_manual_unconfirmed" {
				return nil, []string{"verify", "--release", "--confirm-manual"}
			}
			args := []string{"publish"}
			if plan.Release != nil && plan.Release.Version != "" {
				args = append(args, plan.Release.Version)
			}
			if mergeMode != "local" && parsed.repoSlug != "" {
				args = append(args, "--repo", parsed.repoSlug)
			}
			if parsed.preFinishHandled {
				args = append(args, preFinishHandledFlag)
			}
			return nil, args
		case route.StagePR:
			args := []string{"pr"}
			if parsed.against != "" {
				args = append(args, "--base", parsed.against)
			}
			if bindingPartial {
				args = append(args, "--partial")
			}
			if parsed.repoSlug != "" {
				args = append(args, "--repo", parsed.repoSlug)
			}
			if parsed.preFinishHandled {
				args = append(args, preFinishHandledFlag)
			}
			return nil, args
		case route.StageMerge:
			args := []string{"merge"}
			if parsed.against != "" {
				args = append(args, "--into", parsed.against)
			}
			if bindingPartial {
				args = append(args, "--partial")
			}
			if mergeMode == "pr" && parsed.repoSlug != "" {
				args = append(args, "--repo", parsed.repoSlug)
			}
			if parsed.preFinishHandled {
				args = append(args, preFinishHandledFlag)
			}
			return nil, args
		case route.StageCloseOut:
			return nil, buildDeliverCloseOutArgs(out.Landing, parsed.repoSlug, bindingPartial, mergeMode)
		default:
			return nil, nil
		}
	default:
		return nil, nil
	}
}

type deliverLandingInput struct {
	WorkDir              string
	MergeMode            string
	Remote               string
	Branch               string
	TargetRef            string
	LocalHeadOID         string
	InitialBase          string
	PRNumber             int
	IsShallow            bool
	Probe                gitprobe.ProbeResult
	Projection           scope.Projection
	Exec                 forge.ExecRunner
	GetPRClient          func() (forge.PRClient, error)
	StrictRemote         bool
	DeferTipAdvanceFetch bool
	BindingPartial       bool
	ValidateOpenPR       func(*forge.PullRequest) error
	OnPRLookup           func()
}

// isAmbiguousUncommittedBase prevents misclassifying an in-progress branch with uncommitted W edits
// sitting on B == H (and no <slug>.json cache, no target merge-parent, and no merged PR matching H)
// as an already-landed delivery.
func isAmbiguousUncommittedBase(landing pr.LandingState, initialBase string, probeRes gitprobe.ProbeResult, proj scope.Projection) bool {
	if proj.HeadMatchesWorktree {
		return false
	}
	if initialBase != "" && initialBase != probeRes.HeadOID {
		return false
	}
	if landing.HasTargetMergeParent {
		return false
	}
	if landing.Pull != nil && landing.Pull.Merged && landing.Pull.HeadSHA == probeRes.HeadOID {
		return false
	}
	return probeRes.BaseOID == probeRes.HeadOID
}

// isUnpublishedReleaseBranch reports whether branch is a release/* branch without a confirmed
// PublishedCommit (from store or annotated SemVer tag). Mirrors route.Evaluate's Rule 1 guard.
func isUnpublishedReleaseBranch(repo gitprobe.RepoInfo, branch, targetRef, slug string, gitRunner gitprobe.GitRunner, checkRemote bool) bool {
	if !release.IsReleaseBranch(branch) {
		return false
	}
	rMeta, hasRMeta, err := release.RecoverMeta(repo, branch, targetRef, slug, gitRunner, checkRemote)
	return err != nil || !hasRMeta || rMeta.PublishedCommit == ""
}

// detectDeliverLanding reuses pr.CheckLanding to confirm whether LocalHeadOID has already landed.
// It avoids unconditional network traffic: local mode performs zero network calls; pr mode checks
// local tracking refs first, skips network for zero-commit/uncommitted-base branches, and before
// StagePR only fetches when ResolvePR reports a matching merged PR or ls-remote shows a stale tracking ref
// (degrading gracefully when offline).
func detectDeliverLanding(ctx context.Context, in deliverLandingInput) (*pr.LandingState, string, bool, *forge.PullRequest, bool, error) {
	localLanding, lErr := pr.CheckLanding(ctx, pr.CheckLandingOptions{
		WorkDir:      in.WorkDir,
		MergeMode:    in.MergeMode,
		Remote:       in.Remote,
		Branch:       in.Branch,
		TargetRef:    in.TargetRef,
		LocalHeadOID: in.LocalHeadOID,
		InitialBase:  in.InitialBase,
		PRNumber:     in.PRNumber,
		IsShallow:    in.IsShallow,
		SkipFetch:    true,
		Client:       nil,
		Exec:         in.Exec,
	})

	if in.MergeMode == "local" {
		if lErr != nil {
			return nil, "", false, nil, false, lErr
		}
		if localLanding.Merged && !isAmbiguousUncommittedBase(localLanding, in.InitialBase, in.Probe, in.Projection) {
			return &localLanding, localLanding.TargetTipOID, true, nil, false, nil
		}
		return nil, "", false, nil, false, nil
	}

	var client forge.PRClient
	if in.GetPRClient != nil {
		client, _ = in.GetPRClient()
	}

	runFresh := func() (*pr.LandingState, string, error) {
		freshLanding, fErr := pr.CheckLanding(ctx, pr.CheckLandingOptions{
			WorkDir:      in.WorkDir,
			MergeMode:    "pr",
			Remote:       in.Remote,
			Branch:       in.Branch,
			TargetRef:    in.TargetRef,
			LocalHeadOID: in.LocalHeadOID,
			InitialBase:  in.InitialBase,
			PRNumber:     in.PRNumber,
			IsShallow:    in.IsShallow,
			SkipFetch:    false,
			Client:       client,
			Exec:         in.Exec,
		})
		if fErr != nil {
			return nil, "", fErr
		}
		if freshLanding.Merged && !isAmbiguousUncommittedBase(freshLanding, in.InitialBase, in.Probe, in.Projection) {
			return &freshLanding, freshLanding.TargetTipOID, nil
		}
		return nil, freshLanding.TargetTipOID, nil
	}

	if lErr == nil && localLanding.Merged && !isAmbiguousUncommittedBase(localLanding, in.InitialBase, in.Probe, in.Projection) {
		land, tip, fErr := runFresh()
		if fErr != nil {
			return nil, "", false, nil, false, fErr
		}
		return land, tip, true, nil, false, nil
	}

	if lErr == nil && localLanding.ZeroCommitBranch {
		return nil, "", false, nil, false, nil
	}
	if !in.StrictRemote && in.Probe.BaseOID == in.Probe.HeadOID && !in.Projection.HeadMatchesWorktree {
		return nil, "", false, nil, false, nil
	}

	if in.StrictRemote {
		land, tip, fErr := runFresh()
		if fErr != nil {
			return nil, "", false, nil, false, fErr
		}
		return land, tip, true, nil, false, nil
	}

	var (
		signaled       bool
		openPR         *forge.PullRequest
		openPRResolved bool
	)
	if client != nil {
		if in.OnPRLookup != nil {
			in.OnPRLookup()
		}
		pull, err := client.ResolvePR(ctx, in.Branch, in.PRNumber)
		if err == nil {
			openPRResolved = true
			if pull.SameRepo && pull.BaseRef == in.TargetRef && (in.Branch == "" || pull.HeadRef == in.Branch) && pull.Merged && pull.HeadSHA == in.LocalHeadOID {
				signaled = true
			} else if p := openMatchingPRForPartial(&pull, in.Branch, in.TargetRef); p != nil {
				openPR = p
			}
		} else if code, ok := errcode.CodeOf(err); ok && code == errcode.ErrForgeNotFound {
			openPRResolved = true
		} else if in.ValidateOpenPR != nil {
			return nil, "", false, nil, false, err
		}
	}
	// Only defer tip-advance git fetch when a matching open PR exists so StagePR validates active text
	// with zero .git writes; when no PR matches (or no Forge is configured), retain native Git landing check.
	if in.BindingPartial && !signaled && openPR != nil {
		if in.ValidateOpenPR == nil {
			return nil, "", false, openPR, openPRResolved, nil
		}
		if err := in.ValidateOpenPR(openPR); err != nil {
			return nil, "", false, openPR, openPRResolved, err
		}
	}
	if !signaled && !in.DeferTipAdvanceFetch {
		lsRes, lsErr := in.Exec.Run(ctx, in.WorkDir, []string{"GIT_TERMINAL_PROMPT=0"}, nil,
			"git", "--no-optional-locks", "ls-remote", "--heads", in.Remote, "refs/heads/"+in.TargetRef)
		if lsErr == nil && lsRes.ExitCode == 0 {
			fields := strings.Fields(string(lsRes.Stdout))
			if len(fields) >= 1 && forge.IsValidSHA40(fields[0]) && fields[0] != localLanding.TargetTipOID {
				signaled = true
			}
		}
	}
	if !signaled {
		return nil, "", false, openPR, openPRResolved, nil
	}

	land, tip, fErr := runFresh()
	if fErr != nil {
		if code, ok := errcode.CodeOf(fErr); ok && code == errcode.ErrShallowHistory {
			return nil, "", false, openPR, openPRResolved, fErr
		}
		return nil, "", false, openPR, openPRResolved, nil
	}
	return land, tip, true, openPR, openPRResolved, nil
}

func summarizeVerifyFailure(rep verify.Report, err error) (int, string, string) {
	var parts []string
	count := 0
	if rep.RepoVerification != nil && rep.RepoVerification.Status == "failed" {
		if rep.RepoVerification.FailedTestCount > 0 {
			count += rep.RepoVerification.FailedTestCount
		} else {
			count++
		}
		parts = append(parts, rep.RepoVerification.Name+":"+rep.RepoVerification.FailedStep)
	}
	for _, m := range rep.Modules {
		if m.Status == "failed" {
			if m.FailedTestCount > 0 {
				count += m.FailedTestCount
			} else {
				count++
			}
			parts = append(parts, m.Name+":"+m.FailedStep)
		}
	}
	sort.Strings(parts)
	if count == 0 {
		count = 1
		parts = append(parts, err.Error())
	}
	sig := strings.Join(parts, ",")
	return count, sig, fmt.Sprintf("verify failed (%s)", sig)
}

func summarizeCheckFailure(findings []check.Finding) string {
	parts := make([]string, 0, len(findings))
	for _, f := range findings {
		parts = append(parts, fmt.Sprintf("%s:%s:%d", f.Rule, f.Path, f.Line))
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

func verifyCacheDeniedError(rep verify.Report) error {
	var parts []string
	if rep.RepoVerification != nil && rep.RepoVerification.CacheDenyReason != "" {
		parts = append(parts, fmt.Sprintf("%s (%s)", rep.RepoVerification.Name, rep.RepoVerification.CacheDenyReason))
	}
	for _, m := range rep.Modules {
		if m.CacheDenyReason != "" {
			parts = append(parts, fmt.Sprintf("%s (%s)", m.Name, m.CacheDenyReason))
		}
	}
	if len(parts) == 0 {
		return nil
	}
	sort.Strings(parts)
	return errcode.New(
		errcode.ErrDeliveryBlocked,
		fmt.Sprintf("verify passed but could not be cached for %s; delivery remains at verify", strings.Join(parts, ", ")),
	)
}

const (
	maxVerifyErrorDetailBytes        = 512
	maxVerifyErrorDetailBytesWithLog = 768
)

func failedVerifyLogPath(m verify.ModuleReport) string {
	stepName := m.FailedStep
	for i := range m.Steps {
		if m.Steps[i].Status == "failed" && m.Steps[i].LogPath != "" {
			if stepName == "" || m.Steps[i].Name == stepName {
				return m.Steps[i].LogPath
			}
		}
	}
	return m.LogPath
}

func collectFailedVerifyModules(rep verify.Report) []verify.ModuleReport {
	var failedMods []verify.ModuleReport
	if rep.RepoVerification != nil && rep.RepoVerification.Status == "failed" &&
		rep.RepoVerification.Reason != "no_runnable_verify_commands" &&
		rep.RepoVerification.Reason != "worktree_diverged_from_head" {
		failedMods = append(failedMods, *rep.RepoVerification)
	}
	for _, m := range rep.Modules {
		if m.Status != "failed" {
			continue
		}
		if m.Reason == "no_runnable_verify_commands" || m.Reason == "worktree_diverged_from_head" {
			continue
		}
		failedMods = append(failedMods, m)
	}
	sort.Slice(failedMods, func(i, j int) bool { return failedMods[i].Name < failedMods[j].Name })
	return failedMods
}

func enrichStallErrorWithFailureLogs(rep verify.Report, err error) error {
	code, ok := errcode.CodeOf(err)
	if !ok || code != errcode.ErrNoProgress {
		return err
	}
	var logs []string
	for _, m := range collectFailedVerifyModules(rep) {
		if p := failedVerifyLogPath(m); p != "" {
			logs = append(logs, p)
		}
	}
	if len(logs) == 0 {
		return err
	}
	msg := strings.TrimPrefix(err.Error(), fmt.Sprintf("[%s] ", code))
	return errcode.New(code, msg+"; log: "+strings.Join(logs, ", "))
}

func enrichVerifyFailureError(rep verify.Report, err error) error {
	code, ok := errcode.CodeOf(err)
	if !ok || code != verify.ErrVerifyFailed {
		return err
	}

	failedMods := collectFailedVerifyModules(rep)
	if len(failedMods) == 0 {
		return err
	}

	hasLogPath := false
	for _, m := range failedMods {
		if failedVerifyLogPath(m) != "" {
			hasLogPath = true
			break
		}
	}
	budget := maxVerifyErrorDetailBytes
	if hasLogPath {
		budget = maxVerifyErrorDetailBytesWithLog
	}

	var details []string
	used := 0
	for i, m := range failedMods {
		item := formatFailedVerifyModule(m)
		addLen := len(item)
		if len(details) > 0 {
			addLen += 2 // "; "
		}
		if len(details) > 0 && used+addLen > budget {
			details = append(details, fmt.Sprintf("... (+%d more)", len(failedMods)-i))
			break
		}
		details = append(details, item)
		used += addLen
	}

	msg := "verify failed: " + strings.Join(details, "; ")
	orig := err.Error()
	if idx := strings.Index(orig, "no runnable verify commands"); idx >= 0 {
		msg += "; " + orig[idx:]
	}
	if !hasLogPath {
		if rep.ReleaseMode {
			msg += "; run 'mdf verify --release' for details"
		} else {
			msg += "; run 'mdf verify' for details"
		}
	}
	return errcode.New(verify.ErrVerifyFailed, msg)
}

func formatFailedVerifyModule(m verify.ModuleReport) string {
	stepName := m.FailedStep
	var failedStep *verify.StepResult
	for i := range m.Steps {
		if m.Steps[i].Status == "failed" {
			failedStep = &m.Steps[i]
			if stepName == "" || m.Steps[i].Name == stepName {
				break
			}
		}
	}
	if stepName == "" && failedStep != nil {
		stepName = failedStep.Name
	}

	loc := m.Name
	if stepName != "" {
		loc += ":" + stepName
	}

	var metaParts []string
	switch {
	case failedStep != nil && failedStep.ExitCode > 0:
		metaParts = append(metaParts, fmt.Sprintf("exit %d", failedStep.ExitCode))
	case len(m.UnmetCoverage) > 0:
		parts := make([]string, 0, len(m.UnmetCoverage))
		for _, iss := range m.UnmetCoverage {
			if iss.Status == "below_threshold" {
				parts = append(parts, fmt.Sprintf("%s: %.2f%% < %.2f%%", iss.Metric, iss.Actual, iss.Target))
			} else {
				parts = append(parts, fmt.Sprintf("%s (%s, target %.2f%%)", iss.Metric, iss.Status, iss.Target))
			}
		}
		metaParts = append(metaParts, m.Reason+": "+strings.Join(parts, ", "))
	case m.Reason == "coverage_below_threshold":
		metaParts = append(metaParts, fmt.Sprintf("coverage_below_threshold: %.2f%% < %.2f%%", m.CoveragePct, m.EffectiveCoverageMin))
	case m.Reason != "":
		metaParts = append(metaParts, m.Reason)
	}
	if logPath := failedVerifyLogPath(m); logPath != "" {
		metaParts = append(metaParts, "log: "+logPath)
	}
	meta := strings.Join(metaParts, ", ")
	if len(m.UnmetRequiredTests) > 0 {
		parts := make([]string, 0, len(m.UnmetRequiredTests))
		for _, iss := range m.UnmetRequiredTests {
			parts = append(parts, fmt.Sprintf("%s:%s (%s)", iss.Module, iss.Test, iss.Status))
		}
		sort.Strings(parts)
		if meta != "" {
			meta += "; " + strings.Join(parts, ", ")
		} else {
			meta = strings.Join(parts, ", ")
		}
	}

	if meta != "" {
		return loc + " (" + meta + ")"
	}
	return loc
}
