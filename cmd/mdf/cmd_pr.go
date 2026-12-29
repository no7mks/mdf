package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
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
	"github.com/no7mks/mdf/internal/worktree"
)

func init() {
	Register(newPRCommand(prWatchDeps{
		Runner: forge.OSExecRunner{},
		Git:    gitprobe.ExecGitRunner{},
		Clock:  pr.RealClock{},
	}))
}

func newPRCommand(deps prWatchDeps) Command {
	return Command{
		Name:    "pr",
		Group:   "delivery",
		Summary: "在 Candidate H 门禁全绿后推送交付分支并创建/更新 Pull Request，或执行 pr watch 零 Token 盯盘",
		Usage:   "mdf pr [--base <ref>] [--title <t>] [--body <b> | --body-file <p>] [--draft] [--partial] [--require-test <mod>:<test>...] [--no-watch] [--wait-merge] [--require-checks] [--allow-skipped] [--timeout <d>] [--interval <d>] [--repo <o/r>] [--pre-finish-handled] [--sudo <reason>] [--dry-run] | mdf pr watch [...]",
		Run: func(ctx *Context, args []string) error {
			if len(args) > 0 && args[0] == "watch" {
				return runPRWatch(ctx, args, deps)
			}
			return runPRSubmit(ctx, args, deps)
		},
	}
}

type prSubmitArgs struct {
	base             string
	title            string
	explicitTitle    bool
	body             string
	bodyFile         string
	explicitBody     bool
	draft            bool
	noWatch          bool
	waitMerge        bool
	requireChecks    bool
	allowSkipped     bool
	timeout          time.Duration
	interval         time.Duration
	repoSlug         string
	repoRef          forge.RepoRef
	sudo             string
	sudoSpan         argSpan
	dryRun           bool
	preFinishHandled bool
	partial          bool
	requireTests     []workitem.RegressionSpec
}

func parsePRSubmitArgs(args []string) (prSubmitArgs, error) {
	var out prSubmitArgs
	fc := newFlagCursor(args)
	for fc.i = 0; fc.i < len(args); fc.i++ {
		raw := args[fc.i]
		if !strings.HasPrefix(raw, "-") {
			return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown pr subcommand or positional argument %q (supported subcommand: watch)", raw))
		}
		name, inline, hasInline := splitFlag(raw)
		switch name {
		case "--base":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return prSubmitArgs{}, err
			}
			if err := config.ValidateTargetRef(val); err != nil {
				return prSubmitArgs{}, err
			}
			out.base = val
		case "--title":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return prSubmitArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --title must not be empty")
			}
			out.title = val
			out.explicitTitle = true
		case "--body":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return prSubmitArgs{}, err
			}
			out.body = val
			out.explicitBody = true
		case "--body-file":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return prSubmitArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --body-file must not be empty")
			}
			out.bodyFile = val
			out.explicitBody = true
		case "--repo":
			slug, ref, err := fc.repoFlag(inline, hasInline)
			if err != nil {
				return prSubmitArgs{}, err
			}
			out.repoSlug = slug
			out.repoRef = ref
		case "--timeout":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return prSubmitArgs{}, err
			}
			d, err := time.ParseDuration(val)
			if err != nil || d <= 0 {
				return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --timeout duration %q (must be > 0)", val))
			}
			out.timeout = d
		case "--interval":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return prSubmitArgs{}, err
			}
			d, err := time.ParseDuration(val)
			if err != nil || d <= 0 {
				return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --interval duration %q (must be > 0)", val))
			}
			out.interval = d
		case "--sudo":
			start := fc.i
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return prSubmitArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --sudo requires a non-empty reason")
			}
			out.sudo = strings.TrimSpace(val)
			out.sudoSpan = argSpan{set: true, start: start, end: fc.i + 1}
		case "--draft":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return prSubmitArgs{}, err
			}
			out.draft = true
		case "--no-watch":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return prSubmitArgs{}, err
			}
			out.noWatch = true
		case "--wait-merge":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return prSubmitArgs{}, err
			}
			out.waitMerge = true
		case "--require-checks":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return prSubmitArgs{}, err
			}
			out.requireChecks = true
		case "--allow-skipped":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return prSubmitArgs{}, err
			}
			out.allowSkipped = true
		case "--dry-run":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return prSubmitArgs{}, err
			}
			out.dryRun = true
		case preFinishHandledFlag:
			if err := fc.boolFlag(name, hasInline); err != nil {
				return prSubmitArgs{}, err
			}
			out.preFinishHandled = true
		case "--partial":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return prSubmitArgs{}, err
			}
			out.partial = true
		case "--require-test":
			sp, err := fc.requireTestFlag(inline, hasInline)
			if err != nil {
				return prSubmitArgs{}, err
			}
			out.requireTests = append(out.requireTests, sp)
		default:
			return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for pr", raw))
		}
	}

	if fc.seen["--body"] && fc.seen["--body-file"] {
		return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, "--body and --body-file cannot be used together")
	}
	if out.bodyFile != "" {
		raw, err := os.ReadFile(out.bodyFile)
		if err != nil {
			return prSubmitArgs{}, errcode.Wrap(errcode.ErrInvalidUsage, fmt.Sprintf("read --body-file %q", out.bodyFile), err)
		}
		out.body = string(raw)
	}
	return out, nil
}

type prCommandOutput struct {
	Status          string           `json:"status"` // "created", "reused", "updated", "merged", "dry_run"
	DryRun          bool             `json:"dry_run,omitempty"`
	FetchSkipped    bool             `json:"fetch_skipped,omitempty"`
	FinalCheckMs    int64            `json:"final_check_ms,omitempty"`
	NextStage       route.Stage      `json:"next_stage,omitempty"`
	Branch          string           `json:"branch"`
	TargetRef       string           `json:"target_ref"`
	HeadOID         string           `json:"head_oid"`
	Submit          *pr.SubmitResult `json:"submit,omitempty"`
	Landing         *pr.LandingState `json:"landing,omitempty"`
	FollowupArgs    []string         `json:"followup_args,omitempty"`
	FollowupCommand string           `json:"followup_command,omitempty"`
	Route           route.Plan       `json:"route"`
}

func runPRSubmit(ctx *Context, args []string, deps prWatchDeps) error {
	parsed, err := parsePRSubmitArgs(args)
	if err != nil {
		return err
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

	targetOverride := parsed.base
	if targetOverride == "" {
		targetOverride = prefetchDeliveryTargetRef(repo)
	}
	eff, err := config.LoadEffective(repo.Root, config.Overrides{TargetRef: targetOverride})
	if err != nil {
		return err
	}
	diskFeishuURI := eff.Repo.FeishuSpaceURI

	probeRes, proj, loader, err := probeAndProjectForConfig(repo, eff, false, gitRunner)
	if err != nil {
		return err
	}
	headEff, err := resolveHeadEffectiveConfig(eff, probeRes, loader, targetOverride)
	if err != nil {
		return err
	}
	if headEff.Repo.MergeMode != "pr" {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("mdf pr is only valid when merge_mode is 'pr' (current merge_mode is %q; use 'mdf merge')", headEff.Repo.MergeMode))
	}
	if headEff.TargetRef != eff.TargetRef || preferRemoteTrackingTarget(headEff, false) != preferRemoteTrackingTarget(eff, false) {
		probeRes, proj, loader, err = probeAndProjectForConfig(repo, headEff, false, gitRunner)
		if err != nil {
			return err
		}
	} else if headEff.Repo.Trunk != eff.Repo.Trunk {
		proj.BranchKind = scope.ClassifyBranch(probeRes.Branch, probeRes.Detached, probeRes.Unborn, repo.Root, headEff.Repo)
	}
	eff = headEff

	if proj.BranchKind != scope.BranchDelivery {
		return errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot run mdf pr on %s branch %q", proj.BranchKind, probeRes.Branch))
	}
	if probeRes.Unborn || !forge.IsValidSHA40(probeRes.HeadOID) {
		return errcode.New(errcode.ErrTargetNotFound, "repository has an unborn HEAD (no commits yet)")
	}

	slug := deriveDeliverySlug(probeRes.Branch)
	binding, hasBinding, err := workitem.ReadDeliveryBinding(repo.CommonDir, slug)
	if err != nil {
		return err
	}
	effPartial := binding.Partial || parsed.partial
	reqTests := workitem.RequiredTestsMap(workitem.MergeRegressionSpecs(binding.RegressionSpecs, parsed.requireTests))
	meta, _ := readDeliveryMetaForBranch(repo.CommonDir, probeRes.Branch)
	unpublishedRelease := isUnpublishedReleaseBranch(repo, probeRes.Branch, eff.TargetRef, slug, gitRunner, false)
	canShortCircuit := func(l pr.LandingState) bool {
		return l.Merged && !unpublishedRelease && !isAmbiguousUncommittedBase(l, meta.BaseOID, probeRes, proj)
	}
	needBackflowGit, metaErr := guardSupportBackflowMeta(eff, probeRes, meta)
	if metaErr != nil {
		return metaErr
	}
	var (
		backflowErr error
		client      forge.PRClient
		clientErr   error
		wiClient    forge.WorkItemClient
	)
	if needBackflowGit {
		func() {
			var wg sync.WaitGroup
			wg.Add(1)
			defer wg.Wait()
			go func() {
				defer wg.Done()
				backflowErr = guardSupportBackflowGit(gitRunner, repo.Root, eff, probeRes)
			}()
			client, clientErr, wiClient = resolveDeliveryClients(deps, gitRunner, execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef, diskFeishuURI)
		}()
	} else {
		client, clientErr, wiClient = resolveDeliveryClients(deps, gitRunner, execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef, diskFeishuURI)
	}
	if backflowErr != nil {
		return backflowErr
	}
	if code, ok := errcode.CodeOf(clientErr); ok && code == errcode.ErrInvalidUsage {
		return clientErr
	}

	bg := context.Background()

	gateIn := route.Input{
		Mode:             route.ModeGateH,
		Repo:             repo,
		EffectiveConfig:  eff,
		Probe:            probeRes,
		Projection:       proj,
		DeliverySlug:     slug,
		RequiredTests:    reqTests,
		PreFinishHandled: parsed.preFinishHandled,
		GitRunner:        gitRunner,
		Loader:           loader,
	}

	// Step ③: --dry-run (strictly 0 git fetch, 0 push, 0 .git writes).
	if parsed.dryRun {
		landingOpts := pr.CheckLandingOptions{
			WorkDir:      repo.Root,
			MergeMode:    "pr",
			Remote:       "origin",
			Branch:       probeRes.Branch,
			TargetRef:    eff.TargetRef,
			LocalHeadOID: probeRes.HeadOID,
			InitialBase:  meta.BaseOID,
			IsShallow:    repo.IsShallow,
			SkipFetch:    true,
			Client:       client,
			Exec:         execRunner,
		}
		dryLanding, lErr, plan, planErr, ranGate := runPRLandingAndOptionalGateH(
			bg, landingOpts, gateIn, canShortCircuit,
			!release.IsReleaseBranch(probeRes.Branch) && probeRes.BaseOID != probeRes.HeadOID,
		)
		if lErr == nil && canShortCircuit(dryLanding) {
			mPlan, pErr := route.Evaluate(bg, route.Input{
				Mode:            route.ModeGateH,
				Repo:            repo,
				EffectiveConfig: eff,
				Probe:           probeRes,
				Projection:      proj,
				DeliverySlug:    slug,
				RemoteLanding:   &dryLanding,
				GitRunner:       gitRunner,
				Loader:          loader,
			})
			if pErr != nil {
				return pErr
			}
			if mPlan.RemoteMerged {
				return writeEnvelopeJSON(ctx.Stdout, "pr", prCommandOutput{
					Status:       "merged",
					DryRun:       true,
					FetchSkipped: true,
					NextStage:    mPlan.NextStage,
					Branch:       probeRes.Branch,
					TargetRef:    eff.TargetRef,
					HeadOID:      probeRes.HeadOID,
					Landing:      &dryLanding,
					Route:        mPlan,
				}, mPlan.Warnings)
			}
		}

		if !ranGate {
			plan, planErr = route.Evaluate(bg, gateIn)
		}
		if planErr != nil {
			return planErr
		}
		if plan.NextStage == route.StagePreFinish {
			return writePRPreFinishOutput(ctx.Stdout, args, parsed, probeRes, eff.TargetRef, plan, true)
		}
		if err := gateHBlockErrorForPR(plan, parsed.draft, reqTests); err != nil {
			return err
		}
		var (
			partialClient forge.WorkItemClient
			existingPR    *forge.PullRequest
		)
		if effPartial {
			partialClient = resolvePartialAutoCloseClient(client, wiClient, gitRunner, execRunner, repo.Root, workDir)
			existingPR = openMatchingPRForPartial(dryLanding.Pull, probeRes.Branch, eff.TargetRef)
		}
		wiCheck, wiErr := checkWorkItemBeforeWrite(bg, preWriteWorkItemInput{
			Repo:             repo,
			Eff:              eff,
			Probe:            probeRes,
			Slug:             slug,
			RepoSlug:         parsed.repoSlug,
			GitRunner:        gitRunner,
			Client:           wiClient,
			PartialClient:    partialClient,
			ExistingPR:       existingPR,
			BindingLoaded:    true,
			HasBinding:       hasBinding,
			Binding:          binding,
			CLIPartial:       parsed.partial,
			CLIRequireTests:  parsed.requireTests,
			CandidateTitle:   parsed.title,
			HasExplicitTitle: parsed.explicitTitle,
			CandidateBody:    parsed.body,
		})
		if wiErr != nil {
			return wiErr
		}
		return writeEnvelopeJSON(ctx.Stdout, "pr", prCommandOutput{
			Status:       "dry_run",
			DryRun:       true,
			FetchSkipped: true,
			FinalCheckMs: plan.FinalCheckMs,
			NextStage:    plan.NextStage,
			Branch:       probeRes.Branch,
			TargetRef:    eff.TargetRef,
			HeadOID:      probeRes.HeadOID,
			Landing:      &dryLanding,
			Route:        plan,
		}, mergeUniqueWarnings(plan.Warnings, wiCheck.Warnings))
	}

	// Step ④: Formal mode — zero-write local fast check + ModeGateH BEFORE any git fetch (B3).
	localLandingOpts := pr.CheckLandingOptions{
		WorkDir:      repo.Root,
		MergeMode:    "pr",
		Remote:       "origin",
		Branch:       probeRes.Branch,
		TargetRef:    eff.TargetRef,
		LocalHeadOID: probeRes.HeadOID,
		InitialBase:  meta.BaseOID,
		IsShallow:    repo.IsShallow,
		SkipFetch:    true,
		Client:       nil,
		Exec:         execRunner,
	}
	localLanding, lErr, prePlan, prePlanErr, ranGate := runPRLandingAndOptionalGateH(
		bg, localLandingOpts, gateIn, canShortCircuit,
		!release.IsReleaseBranch(probeRes.Branch) && probeRes.BaseOID != probeRes.HeadOID,
	)
	if lErr == nil && canShortCircuit(localLanding) {
		freshLanding, fErr := pr.CheckLanding(bg, pr.CheckLandingOptions{
			WorkDir:      repo.Root,
			MergeMode:    "pr",
			Remote:       "origin",
			Branch:       probeRes.Branch,
			TargetRef:    eff.TargetRef,
			LocalHeadOID: probeRes.HeadOID,
			InitialBase:  meta.BaseOID,
			IsShallow:    repo.IsShallow,
			SkipFetch:    false,
			Client:       client,
			Exec:         execRunner,
		})
		if fErr != nil {
			return fErr
		}
		if canShortCircuit(freshLanding) {
			return writeMergedPROutput(ctx, repo, eff, probeRes, proj, slug, gitRunner, loader, freshLanding)
		}
	}

	var plan route.Plan
	if ranGate {
		if prePlanErr != nil {
			return prePlanErr
		}
		plan, err = applyOptionalSudoGateH(bg, gateIn, prePlan, parsed.sudo)
	} else {
		plan, err = evaluateGateHWithOptionalSudo(bg, gateIn, parsed.sudo)
	}
	if err != nil {
		return err
	}

	didFresh := false
	if plan.NextStage == route.StagePreFinish {
		if len(plan.RelevantWHDiverged) == 0 && !unpublishedRelease {
			land, freshTip, fetched, _, _, lErr := detectDeliverLanding(bg, deliverLandingInput{
				WorkDir:      repo.Root,
				MergeMode:    "pr",
				Remote:       "origin",
				Branch:       probeRes.Branch,
				TargetRef:    eff.TargetRef,
				LocalHeadOID: probeRes.HeadOID,
				InitialBase:  meta.BaseOID,
				IsShallow:    repo.IsShallow,
				Probe:        probeRes,
				Projection:   proj,
				Exec:         execRunner,
				GetPRClient:  func() (forge.PRClient, error) { return client, clientErr },
			})
			didFresh = fetched
			if lErr == nil && land != nil && canShortCircuit(*land) {
				return writeMergedPROutput(ctx, repo, eff, probeRes, proj, slug, gitRunner, loader, *land)
			}
			if lErr == nil && didFresh {
				if changed, cbErr := mergeBaseChanged(gitRunner, repo.Root, probeRes, freshTip); cbErr != nil {
					return cbErr
				} else if changed {
					probeRes, proj, loader, err = probeAndProjectForConfig(repo, eff, false, gitRunner)
					if err != nil {
						return err
					}
					plan, err = route.Evaluate(bg, route.Input{
						Mode:             route.ModeGateH,
						Repo:             repo,
						EffectiveConfig:  eff,
						Probe:            probeRes,
						Projection:       proj,
						DeliverySlug:     slug,
						RequiredTests:    reqTests,
						PreFinishHandled: parsed.preFinishHandled,
						GitRunner:        gitRunner,
						Loader:           loader,
					})
					if err != nil {
						return err
					}
				}
			}
		}
		if plan.NextStage == route.StagePreFinish {
			return writePRPreFinishOutput(ctx.Stdout, args, parsed, probeRes, eff.TargetRef, plan, !didFresh)
		}
	}
	if blockErr := gateHBlockErrorForPR(plan, parsed.draft, reqTests); blockErr != nil {
		// Only when cache might be absent (W == H and only missing domain cache, NOT B==H / W!=H / check_failed),
		// run zero-.git-write remote probe before deciding whether to fetch.
		if plan.BlockReason == "head_gate_unclosed" && len(plan.RelevantWHDiverged) == 0 && !unpublishedRelease {
			if merged, fLanding, probeErr := probeRemoteMergedZeroWrite(bg, execRunner, client, repo.Root, probeRes.Branch, eff.TargetRef, probeRes.HeadOID, meta.BaseOID, 0, repo.IsShallow); probeErr == nil && merged && canShortCircuit(fLanding) {
				return writeMergedPROutput(ctx, repo, eff, probeRes, proj, slug, gitRunner, loader, fLanding)
			}
		}
		return blockErr
	}

	var (
		partialClient forge.WorkItemClient
		existingPR    *forge.PullRequest
	)
	if effPartial {
		partialClient = resolvePartialAutoCloseClient(client, wiClient, gitRunner, execRunner, repo.Root, workDir)
		var rErr error
		existingPR, rErr = resolveOpenExistingPRForPartial(bg, client, probeRes.Branch, eff.TargetRef, 0)
		if rErr != nil {
			return rErr
		}
	}

	wiCheck, wiErr := checkWorkItemBeforeWrite(bg, preWriteWorkItemInput{
		Repo:             repo,
		Eff:              eff,
		Probe:            probeRes,
		Slug:             slug,
		RepoSlug:         parsed.repoSlug,
		GitRunner:        gitRunner,
		Client:           wiClient,
		PartialClient:    partialClient,
		ExistingPR:       existingPR,
		BindingLoaded:    true,
		HasBinding:       hasBinding,
		Binding:          binding,
		CLIPartial:       parsed.partial,
		CLIRequireTests:  parsed.requireTests,
		CandidateTitle:   parsed.title,
		HasExplicitTitle: parsed.explicitTitle,
		CandidateBody:    parsed.body,
	})
	if wiErr != nil {
		if existingPR == nil {
			if code, ok := errcode.CodeOf(wiErr); ok && code == workitem.ErrWorkItemBlocked && len(plan.RelevantWHDiverged) == 0 && !unpublishedRelease {
				if merged, fLanding, probeErr := probeRemoteMergedZeroWrite(bg, execRunner, client, repo.Root, probeRes.Branch, eff.TargetRef, probeRes.HeadOID, meta.BaseOID, 0, repo.IsShallow); probeErr == nil && merged && canShortCircuit(fLanding) {
					return writeMergedPROutput(ctx, repo, eff, probeRes, proj, slug, gitRunner, loader, fLanding)
				}
			}
		}
		return wiErr
	}

	if client == nil {
		if clientErr != nil {
			return clientErr
		}
		return errcode.New(errcode.ErrForgeUnavailable, "no valid GitHub remote.origin.url configured (pass --repo <owner/repo>)")
	}

	// Step ⑤: Local gates passed -> formal fresh fetch CheckLanding -> Submit.
	freshLanding, err := pr.CheckLanding(bg, pr.CheckLandingOptions{
		WorkDir:      repo.Root,
		MergeMode:    "pr",
		Remote:       "origin",
		Branch:       probeRes.Branch,
		TargetRef:    eff.TargetRef,
		LocalHeadOID: probeRes.HeadOID,
		InitialBase:  meta.BaseOID,
		IsShallow:    repo.IsShallow,
		SkipFetch:    didFresh,
		Client:       client,
		Exec:         execRunner,
	})
	if err != nil {
		return err
	}
	if canShortCircuit(freshLanding) {
		return writeMergedPROutput(ctx, repo, eff, probeRes, proj, slug, gitRunner, loader, freshLanding)
	}

	if !didFresh {
		if changed, cbErr := mergeBaseChanged(gitRunner, repo.Root, probeRes, freshLanding.TargetTipOID); cbErr != nil {
			return cbErr
		} else if changed {
			probeRes, proj, loader, err = probeAndProjectForConfig(repo, eff, false, gitRunner)
			if err != nil {
				return err
			}
			plan, err = route.Evaluate(bg, route.Input{
				Mode:             route.ModeGateH,
				Repo:             repo,
				EffectiveConfig:  eff,
				Probe:            probeRes,
				Projection:       proj,
				DeliverySlug:     slug,
				RequiredTests:    reqTests,
				PreFinishHandled: parsed.preFinishHandled,
				GitRunner:        gitRunner,
				Loader:           loader,
			})
			if err != nil {
				return err
			}
			if plan.NextStage == route.StagePreFinish {
				return writePRPreFinishOutput(ctx.Stdout, args, parsed, probeRes, eff.TargetRef, plan, false)
			}
			if blockErr := gateHBlockErrorForPR(plan, parsed.draft, reqTests); blockErr != nil {
				return blockErr
			}
			wiCheck, wiErr = checkWorkItemBeforeWrite(bg, preWriteWorkItemInput{
				Repo:             repo,
				Eff:              eff,
				Probe:            probeRes,
				Slug:             slug,
				RepoSlug:         parsed.repoSlug,
				GitRunner:        gitRunner,
				Client:           wiClient,
				PartialClient:    partialClient,
				ExistingPR:       existingPR,
				BindingLoaded:    true,
				HasBinding:       hasBinding,
				Binding:          binding,
				CLIPartial:       parsed.partial,
				CLIRequireTests:  parsed.requireTests,
				CandidateTitle:   parsed.title,
				HasExplicitTitle: parsed.explicitTitle,
				CandidateBody:    parsed.body,
			})
			if wiErr != nil {
				return wiErr
			}
		}
	}

	issueRef := wiCheck.ItemID
	if issueRef == "" {
		issueRef = meta.IssueRef
	}
	subRes, err := pr.Submit(bg, client, pr.SubmitOptions{
		WorkDir:            repo.Root,
		Remote:             "origin",
		Branch:             probeRes.Branch,
		Base:               eff.TargetRef,
		LocalHeadOID:       probeRes.HeadOID,
		InitialBase:        meta.BaseOID,
		Title:              parsed.title,
		ExplicitTitle:      parsed.explicitTitle,
		Body:               parsed.body,
		ExplicitBody:       parsed.explicitBody,
		IssueRef:           issueRef,
		Draft:              parsed.draft,
		NoWatch:            parsed.noWatch,
		WaitMerge:          parsed.waitMerge,
		RequireChecks:      parsed.requireChecks,
		AllowSkipped:       parsed.allowSkipped,
		Timeout:            parsed.timeout,
		Interval:           parsed.interval,
		IsShallow:          repo.IsShallow,
		ValidateTitleBody:  wiCheck.ValidateTitleBody,
		ValidateExistingPR: wiCheck.ValidateExistingPR,
		Clock:              clock,
		Exec:               execRunner,
	})
	if err != nil {
		return err
	}
	if subRes.Watch != nil {
		attachPRWatchFollowup(subRes.Watch, prWatchContext{
			repoSlug:  parsed.repoSlug,
			inGitRepo: true,
			mergeMode: eff.Repo.MergeMode,
			commonDir: repo.CommonDir,
			branch:    probeRes.Branch,
			trunk:     eff.Repo.Trunk,
		}, pr.WatchOptions{
			PRNumber:      subRes.Pull.Number,
			Branch:        probeRes.Branch,
			ExpectedHead:  probeRes.HeadOID,
			Partial:       effPartial,
			Timeout:       parsed.timeout,
			InitialDelay:  parsed.interval,
			AllowSkipped:  parsed.allowSkipped,
			WaitMerge:     parsed.waitMerge,
			RequireChecks: parsed.requireChecks,
		})
	}

	inReviewWarnings := syncWorkItemStatusBestEffort(bg, wiClient, issueRef, forge.StatusInReview)

	status := subRes.Action
	nextStage := route.StagePR
	if subRes.Landing != nil && subRes.Landing.Merged {
		status = "merged"
		nextStage = route.StageCloseOut
	}
	return writeEnvelopeJSON(ctx.Stdout, "pr", prCommandOutput{
		Status:       status,
		FinalCheckMs: plan.FinalCheckMs,
		NextStage:    nextStage,
		Branch:       probeRes.Branch,
		TargetRef:    eff.TargetRef,
		HeadOID:      probeRes.HeadOID,
		Submit:       &subRes,
		Landing:      subRes.Landing,
		Route:        plan,
	}, mergeUniqueWarnings(plan.Warnings, wiCheck.Warnings, inReviewWarnings))
}

func writeMergedPROutput(
	ctx *Context,
	repo gitprobe.RepoInfo,
	eff config.EffectiveConfig,
	probeRes gitprobe.ProbeResult,
	proj scope.Projection,
	slug string,
	gitRunner gitprobe.GitRunner,
	loader *fact.BlobLoader,
	landing pr.LandingState,
) error {
	plan, err := route.Evaluate(context.Background(), route.Input{
		Mode:            route.ModeGateH,
		Repo:            repo,
		EffectiveConfig: eff,
		Probe:           probeRes,
		Projection:      proj,
		DeliverySlug:    slug,
		RemoteLanding:   &landing,
		GitRunner:       gitRunner,
		Loader:          loader,
	})
	if err != nil {
		return err
	}
	if !plan.RemoteMerged {
		return gateHBlockErrorForPR(plan, false)
	}
	return writeEnvelopeJSON(ctx.Stdout, "pr", prCommandOutput{
		Status:    "merged",
		NextStage: plan.NextStage,
		Branch:    probeRes.Branch,
		TargetRef: eff.TargetRef,
		HeadOID:   probeRes.HeadOID,
		Landing:   &landing,
		Route:     plan,
	}, plan.Warnings)
}

func resolveWorkDir(ctx *Context) (string, error) {
	if ctx != nil && ctx.WorkDir != "" {
		return ctx.WorkDir, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", errcode.Wrap(errcode.ErrInternal, "get working directory", err)
	}
	return wd, nil
}

var errPRLandingShortCircuited = errors.New("pr landing already merged")

// landingGatedGitRunner blocks any Git call from concurrent ModeGateH evaluation until
// the current SkipFetch CheckLanding finishes; if already_merged is confirmed, it aborts
// without invoking Git (zero speculative cat-file / zero extra git calls).
type landingGatedGitRunner struct {
	base         gitprobe.GitRunner
	done         <-chan struct{}
	shortCircuit *atomic.Bool
}

func (g *landingGatedGitRunner) Run(dir string, stdin []byte, args ...string) (gitprobe.GitResult, error) {
	<-g.done
	if g.shortCircuit.Load() {
		return gitprobe.GitResult{}, errPRLandingShortCircuited
	}
	return g.base.Run(dir, stdin, args...)
}

func (g *landingGatedGitRunner) RunStream(dir string, args []string, parse func(io.Reader) error) (int, []byte, error) {
	<-g.done
	if g.shortCircuit.Load() {
		return 0, nil, errPRLandingShortCircuited
	}
	return g.base.RunStream(dir, args, parse)
}

func runPRLandingAndOptionalGateH(
	ctx context.Context,
	landingOpts pr.CheckLandingOptions,
	gateIn route.Input,
	canShortCircuit func(pr.LandingState) bool,
	overlap bool,
) (pr.LandingState, error, route.Plan, error, bool) {
	if !overlap {
		landing, lErr := pr.CheckLanding(ctx, landingOpts)
		return landing, lErr, route.Plan{}, nil, false
	}
	landingDone := make(chan struct{})
	var shortCircuit atomic.Bool
	gatedRunner := &landingGatedGitRunner{
		base:         gateIn.GitRunner,
		done:         landingDone,
		shortCircuit: &shortCircuit,
	}
	gatedIn := gateIn
	gatedIn.GitRunner = gatedRunner
	gatedIn.Loader = fact.NewBlobLoader(gateIn.Repo.Root, gateIn.Probe, gatedRunner)

	var (
		landing pr.LandingState
		lErr    error
		plan    route.Plan
		planErr error
		wg      sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(landingDone)
		landing, lErr = pr.CheckLanding(ctx, landingOpts)
		if lErr == nil && canShortCircuit(landing) {
			shortCircuit.Store(true)
		}
	}()
	func() {
		defer wg.Wait()
		plan, planErr = route.Evaluate(ctx, gatedIn)
	}()
	if errors.Is(planErr, errPRLandingShortCircuited) {
		return landing, lErr, route.Plan{}, nil, false
	}
	return landing, lErr, plan, planErr, true
}

func evaluateGateHWithOptionalSudo(ctx context.Context, in route.Input, sudoReason string) (route.Plan, error) {
	plan, err := route.Evaluate(ctx, in)
	if err != nil {
		return route.Plan{}, err
	}
	return applyOptionalSudoGateH(ctx, in, plan, sudoReason)
}

func applyOptionalSudoGateH(ctx context.Context, in route.Input, plan route.Plan, sudoReason string) (route.Plan, error) {
	if sudoReason == "" || plan.BlockReason == "" {
		return plan, nil
	}
	if plan.BlockReason == "release_manual_unconfirmed" {
		return route.Plan{}, errcode.New(errcode.ErrInvalidUsage, "flag --sudo cannot bypass release manual confirmation; review manual items and run 'mdf verify --release --confirm-manual'")
	}
	// Single-stage !sudo skip (never skips empty_delivery_commits, pin_mismatch, or multiple stages at once).
	var digest string
	switch plan.NextStage {
	case route.StageVerify:
		digest = plan.Verify.Digest
	case route.StageCodeReview:
		digest = plan.CodeReview.Digest
	case route.StageFact:
		digest = plan.Fact.Digest
	case route.StageCheck:
		if plan.BlockReason == "check_failed" {
			digest = in.Probe.HeadOID
		}
	}
	if digest == "" {
		return plan, nil
	}
	if _, err := route.RecordSkip(in.Repo.CommonDir, in.DeliverySlug, plan.NextStage, digest, sudoReason, nil); err != nil {
		return route.Plan{}, err
	}
	return route.Evaluate(ctx, in)
}

func gateHBlockErrorForPR(plan route.Plan, draft bool, fullReq ...map[string][]string) error {
	if plan.Flow == "release" && (plan.BlockReason == "release_not_published" || plan.BlockReason == "release_manual_unconfirmed") {
		if draft {
			return nil
		}
		if plan.BlockReason == "release_manual_unconfirmed" {
			return gateHBlockError(plan)
		}
		return errcode.New(errcode.ErrDeliveryBlocked, "release branch must be published before submitting a non-draft PR into trunk (pass --draft for candidate review or run 'mdf publish')")
	}
	return gateHBlockError(plan, fullReq...)
}

// guardSupportBackflow prevents support/* maintenance delivery branches (including after cache deletion)
// from opening PRs or merging back into trunk, while allowing trunk-based --sync-tag record sync branches.
func guardSupportBackflow(gitRunner gitprobe.GitRunner, repoRoot string, eff config.EffectiveConfig, probeRes gitprobe.ProbeResult, meta worktree.DeliveryMeta) error {
	needGit, err := guardSupportBackflowMeta(eff, probeRes, meta)
	if err != nil || !needGit {
		return err
	}
	return guardSupportBackflowGit(gitRunner, repoRoot, eff, probeRes)
}

func guardSupportBackflowMeta(eff config.EffectiveConfig, probeRes gitprobe.ProbeResult, meta worktree.DeliveryMeta) (bool, error) {
	if eff.TargetRef != eff.Repo.Trunk {
		return false, nil
	}
	if _, _, _, isSupTarget := release.ParseSupportBranch(meta.TargetRef); isSupTarget {
		return false, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("branch %q belongs to maintenance line %s and must not be merged or opened as a PR into %s; use 'mdf consolidate --sync-tag' on a %s-based branch for changelog sync", probeRes.Branch, meta.TargetRef, eff.Repo.Trunk, eff.Repo.Trunk))
	}
	if release.IsReleaseBranch(probeRes.Branch) {
		return false, nil
	}
	if !forge.IsValidSHA40(probeRes.HeadOID) {
		return false, nil
	}
	return true, nil
}

func guardSupportBackflowGit(gitRunner gitprobe.GitRunner, repoRoot string, eff config.EffectiveConfig, probeRes gitprobe.ProbeResult) error {
	// Cache-deleted detection: enumerate local/remote support/* branches first; when no valid
	// support/<M.m> ref exists, rev-parse <trunk>^{commit} performs no validation and is skipped.
	refRes, err := gitRunner.Run(repoRoot, nil, "--no-optional-locks", "for-each-ref",
		"--format=%(refname)\t%(objectname)",
		"refs/heads/support", "refs/remotes/origin/support",
	)
	if err != nil || refRes.ExitCode != 0 {
		return nil
	}
	type supCandidate struct {
		branch string
		oid    string
	}
	var candidates []supCandidate
	for _, line := range strings.Split(strings.TrimSpace(string(refRes.Stdout)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) != 2 || !forge.IsValidSHA40(parts[1]) {
			continue
		}
		refName, supOID := parts[0], parts[1]
		supBranch := strings.TrimPrefix(refName, "refs/heads/")
		supBranch = strings.TrimPrefix(supBranch, "refs/remotes/origin/")
		if _, _, _, ok := release.ParseSupportBranch(supBranch); !ok {
			continue
		}
		candidates = append(candidates, supCandidate{branch: supBranch, oid: supOID})
	}
	if len(candidates) == 0 {
		return nil
	}

	trunkOIDRes, err := gitRunner.Run(repoRoot, nil, "--no-optional-locks", "rev-parse", "--verify", "--quiet", eff.Repo.Trunk+"^{commit}")
	if err != nil || trunkOIDRes.ExitCode != 0 {
		return nil
	}
	trunkOID := strings.TrimSpace(string(trunkOIDRes.Stdout))
	if !forge.IsValidSHA40(trunkOID) {
		return nil
	}
	for _, cand := range candidates {
		// Only diverged support/* tips (not ancestors of trunk) can represent side maintenance history.
		supInTrunk, aErr := release.IsAncestor(gitRunner, repoRoot, cand.oid, trunkOID)
		if aErr != nil || supInTrunk {
			continue
		}
		mbRes, mbErr := gitRunner.Run(repoRoot, nil, "--no-optional-locks", "merge-base", probeRes.HeadOID, cand.oid)
		if mbErr != nil || mbRes.ExitCode != 0 {
			continue
		}
		mbOID := strings.TrimSpace(string(mbRes.Stdout))
		if !forge.IsValidSHA40(mbOID) {
			continue
		}
		// If merge-base(HEAD, support/*) is NOT an ancestor of trunk, HEAD carries diverged support/* commits!
		mbInTrunk, mErr := release.IsAncestor(gitRunner, repoRoot, mbOID, trunkOID)
		if mErr == nil && !mbInTrunk {
			return errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("branch %q carries diverged %s commits and must not be merged into %s; use 'mdf consolidate --sync-tag' on a %s-based branch for changelog sync", probeRes.Branch, cand.branch, eff.Repo.Trunk, eff.Repo.Trunk))
		}
	}
	return nil
}

func specsFromRequiredMap(req map[string][]string) []workitem.RegressionSpec {
	var out []workitem.RegressionSpec
	for mod, tests := range req {
		for _, t := range tests {
			out = append(out, workitem.RegressionSpec{Module: mod, Test: t})
		}
	}
	return workitem.MergeRegressionSpecs(out)
}

func requiredTestsBlockedError(reason string, issues []verify.RequiredTestIssue, fullReq ...map[string][]string) error {
	if len(issues) == 0 {
		return errcode.New(workitem.ErrWorkItemBlocked, fmt.Sprintf("required regression test(s) blocked (%s)", reason))
	}
	sorted := slices.Clone(issues)
	slices.SortFunc(sorted, func(a, b verify.RequiredTestIssue) int {
		if a.Module != b.Module {
			return strings.Compare(a.Module, b.Module)
		}
		return strings.Compare(a.Test, b.Test)
	})
	parts := make([]string, 0, len(sorted))
	issueSpecs := make([]workitem.RegressionSpec, 0, len(sorted))
	hasUnconfirmed := false
	for _, iss := range sorted {
		st := iss.Status
		if st == "" {
			st = "not_recorded"
		}
		if st == "unconfirmed" {
			hasUnconfirmed = true
		}
		sp := workitem.RegressionSpec{Module: iss.Module, Test: iss.Test}
		issueSpecs = append(issueSpecs, sp)
		parts = append(parts, fmt.Sprintf("%s (%s)", workitem.FormatRegressionSpec(sp), st))
	}
	recoverySpecs := issueSpecs
	if len(fullReq) > 0 && len(fullReq[0]) > 0 {
		if merged := specsFromRequiredMap(fullReq[0]); len(merged) > 0 {
			recoverySpecs = merged
		}
	}
	note := ""
	if hasUnconfirmed {
		note = "; unconfirmed means runner output lacked file/package metadata to distinguish the exact test"
	}
	return errcode.New(workitem.ErrWorkItemBlocked, fmt.Sprintf(
		"required regression test(s) not verified as passed in full suite (%s): %s%s; run '%s'",
		reason, strings.Join(parts, ", "), note, workitem.FormatVerifyRecoveryCommand(recoverySpecs),
	))
}

func releaseManualBlockError(target string, items []string, followup string) error {
	if followup == "" {
		followup = "mdf verify --release --confirm-manual"
	}
	return errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("%s has unconfirmed release manual items (%s); review them and run '%s' before publishing", target, strings.Join(items, ", "), followup))
}

func gateHBlockError(plan route.Plan, fullReq ...map[string][]string) error {
	if plan.NextStage == route.StageVerify && (plan.Verify.Reason == "required_tests_unmet" || plan.Verify.Reason == "required_tests_not_recorded") {
		return requiredTestsBlockedError(plan.Verify.Reason, plan.Verify.UnmetRequiredTests, fullReq...)
	}
	switch plan.BlockReason {
	case "":
		return nil
	case "check_failed":
		var b strings.Builder
		fmt.Fprintf(&b, "final HEAD check failed with %d finding(s)", len(plan.CheckFindings))
		for _, f := range plan.CheckFindings {
			fmt.Fprintf(&b, "\n[%s] %s:%d: %s", f.Rule, f.Path, f.Line, f.Message)
		}
		return errcode.New(errcode.ErrCheckFailed, b.String())
	case "empty_delivery_commits":
		return errcode.New(errcode.ErrDeliveryBlocked, "cannot deliver branch with zero commits ahead of target (commit verified changes first)")
	case "release_manual_unconfirmed":
		var items []string
		followup := ""
		if plan.Release != nil {
			items = plan.Release.ManualItems
			followup = plan.Release.ManualConfirmationCommand
		}
		return releaseManualBlockError("release candidate", items, followup)
	default:
		msg := fmt.Sprintf("delivery blocked at stage %q on Candidate H", plan.NextStage)
		if len(plan.RelevantWHDiverged) > 0 {
			msg += fmt.Sprintf(" (uncommitted worktree changes differ from HEAD: %s)", strings.Join(plan.RelevantWHDiverged, ", "))
		} else {
			msg += " (if already merged manually on remote, run 'mdf close-out')"
		}
		return errcode.New(errcode.ErrDeliveryBlocked, msg)
	}
}

// probeRemoteMergedZeroWrite checks whether the remote already merged localHead without writing to .git/**.
// Only if an explicit merge signal is found (merged PR with matching headSHA or ls-remote tip == localHeadOID),
// it confirms with a formal fresh fetch CheckLanding.
func probeRemoteMergedZeroWrite(
	ctx context.Context,
	execRunner forge.ExecRunner,
	client forge.PRClient,
	workDir, branch, targetRef, localHeadOID, initialBase string,
	prNumber int,
	isShallow bool,
) (bool, pr.LandingState, error) {
	signaled := false
	if client != nil {
		if pull, err := client.ResolvePR(ctx, branch, prNumber); err == nil {
			if pull.SameRepo && pull.BaseRef == targetRef && (branch == "" || pull.HeadRef == branch) && pull.Merged && pull.HeadSHA == localHeadOID {
				signaled = true
			}
		}
	}
	if !signaled {
		lsRes, lsErr := execRunner.Run(ctx, workDir, []string{"GIT_TERMINAL_PROMPT=0"}, nil, "git", "--no-optional-locks", "ls-remote", "--heads", "origin", "refs/heads/"+targetRef)
		if lsErr == nil && lsRes.ExitCode == 0 {
			fields := strings.Fields(string(lsRes.Stdout))
			if len(fields) >= 1 && fields[0] == localHeadOID {
				signaled = true
			}
		}
	}
	if !signaled {
		return false, pr.LandingState{}, nil
	}
	landing, err := pr.CheckLanding(ctx, pr.CheckLandingOptions{
		WorkDir:      workDir,
		MergeMode:    "pr",
		Remote:       "origin",
		Branch:       branch,
		TargetRef:    targetRef,
		LocalHeadOID: localHeadOID,
		InitialBase:  initialBase,
		PRNumber:     prNumber,
		IsShallow:    isShallow,
		SkipFetch:    false,
		Client:       client,
		Exec:         execRunner,
	})
	if err != nil {
		return false, pr.LandingState{}, err
	}
	return landing.Merged, landing, nil
}

// mergeBaseChanged reports whether git merge-base --all <targetTipOID> <probeRes.HeadOID>
// differs from probeRes.MergeBases. Used strictly after an existing formal git fetch in pr mode;
// target tip movement that leaves merge-base unchanged returns false.
func mergeBaseChanged(runner gitprobe.GitRunner, repoRoot string, probeRes gitprobe.ProbeResult, targetTipOID string) (bool, error) {
	if targetTipOID == "" || probeRes.HeadOID == "" {
		return false, nil
	}
	res, err := runner.Run(repoRoot, nil, "--no-optional-locks", "merge-base", "--all", targetTipOID, probeRes.HeadOID)
	if err != nil {
		return false, err
	}
	if probeRes.BaseState != gitprobe.BaseResolved || res.ExitCode != 0 {
		return true, nil
	}
	bases := strings.Fields(string(res.Stdout))
	slices.Sort(bases)
	return !slices.Equal(bases, probeRes.MergeBases), nil
}

func writeEnvelopeJSON(w interface{ Write([]byte) (int, error) }, cmdName string, data any, warnings []string) error {
	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       cmdName,
		OK:            true,
		Data:          data,
		Warnings:      warnings,
	}
	if err := dispatch.WriteJSON(w, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}
