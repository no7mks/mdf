package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/fact"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/pr"
	"github.com/no7mks/mdf/internal/route"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/workitem"
)

func init() {
	Register(newMergeCommand(prWatchDeps{
		Runner: forge.OSExecRunner{},
		Git:    gitprobe.ExecGitRunner{},
		Clock:  pr.RealClock{},
	}))
}

func newMergeCommand(deps prWatchDeps) Command {
	return Command{
		Name:    "merge",
		Group:   "delivery",
		Summary: "在 Candidate H 门禁全绿后执行本地 --no-ff 合入（local）或经 6 项身份核验的远端 PR 合入（pr）",
		Usage:   "mdf merge [--into <ref>] [-m <msg>] [--pr <num>] [--repo <o/r>] [--method <merge|squash|rebase>] [--partial] [--require-test <mod>:<test>...] [--pre-finish-handled] [--sudo <reason>] [--dry-run]",
		Run: func(ctx *Context, args []string) error {
			return runMerge(ctx, args, deps)
		},
	}
}

type mergeCLIArgs struct {
	into             string
	message          string
	prNumber         int
	repoSlug         string
	repoRef          forge.RepoRef
	method           string
	sudo             string
	sudoSpan         argSpan
	dryRun           bool
	preFinishHandled bool
	partial          bool
	requireTests     []workitem.RegressionSpec
}

func parseMergeArgs(args []string) (mergeCLIArgs, error) {
	var out mergeCLIArgs
	fc := newFlagCursor(args)
	for fc.i = 0; fc.i < len(args); fc.i++ {
		raw := args[fc.i]
		if !strings.HasPrefix(raw, "-") {
			return mergeCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unexpected positional argument %q for merge", raw))
		}
		name, inline, hasInline := splitFlag(raw)
		switch name {
		case "--into":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return mergeCLIArgs{}, err
			}
			if err := config.ValidateTargetRef(val); err != nil {
				return mergeCLIArgs{}, err
			}
			out.into = val
		case "-m", "--message":
			if err := fc.markOnce("-m"); err != nil {
				return mergeCLIArgs{}, err
			}
			val, err := fc.nextVal(name, inline, hasInline)
			if err != nil {
				return mergeCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return mergeCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag -m requires a non-empty message")
			}
			out.message = val
		case "--pr":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return mergeCLIArgs{}, err
			}
			n, err := strconv.Atoi(val)
			if err != nil || n <= 0 {
				return mergeCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --pr value %q (must be positive integer)", val))
			}
			out.prNumber = n
		case "--repo":
			slug, ref, err := fc.repoFlag(inline, hasInline)
			if err != nil {
				return mergeCLIArgs{}, err
			}
			out.repoSlug = slug
			out.repoRef = ref
		case "--method":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return mergeCLIArgs{}, err
			}
			if val != "merge" && val != "squash" && val != "rebase" {
				return mergeCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --method %q (expected merge, squash, or rebase)", val))
			}
			out.method = val
		case "--sudo":
			start := fc.i
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return mergeCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return mergeCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --sudo requires a non-empty reason")
			}
			out.sudo = strings.TrimSpace(val)
			out.sudoSpan = argSpan{set: true, start: start, end: fc.i + 1}
		case "--dry-run":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return mergeCLIArgs{}, err
			}
			out.dryRun = true
		case preFinishHandledFlag:
			if err := fc.boolFlag(name, hasInline); err != nil {
				return mergeCLIArgs{}, err
			}
			out.preFinishHandled = true
		case "--partial":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return mergeCLIArgs{}, err
			}
			out.partial = true
		case "--require-test":
			sp, err := fc.requireTestFlag(inline, hasInline)
			if err != nil {
				return mergeCLIArgs{}, err
			}
			out.requireTests = append(out.requireTests, sp)
		default:
			return mergeCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for merge", raw))
		}
	}
	return out, nil
}

type mergeCommandOutput struct {
	Status          string           `json:"status"` // "merged", "already_merged", "dry_run"
	DryRun          bool             `json:"dry_run,omitempty"`
	FetchSkipped    bool             `json:"fetch_skipped,omitempty"`
	AlreadyMerged   bool             `json:"already_merged,omitempty"`
	FinalCheckMs    int64            `json:"final_check_ms,omitempty"`
	NextStage       route.Stage      `json:"next_stage,omitempty"`
	Branch          string           `json:"branch"`
	TargetRef       string           `json:"target_ref"`
	HeadOID         string           `json:"head_oid"`
	Merge           *pr.MergeResult  `json:"merge,omitempty"`
	Landing         *pr.LandingState `json:"landing,omitempty"`
	FollowupArgs    []string         `json:"followup_args,omitempty"`
	FollowupCommand string           `json:"followup_command,omitempty"`
	Route           route.Plan       `json:"route"`
}

func runMerge(ctx *Context, args []string, deps prWatchDeps) error {
	parsed, err := parseMergeArgs(args)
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

	repo, err := gitprobe.DiscoverRepo(workDir)
	if err != nil {
		return err
	}

	targetOverride := parsed.into
	if targetOverride == "" {
		targetOverride = prefetchDeliveryTargetRef(repo)
	}
	eff, err := config.LoadEffective(repo.Root, config.Overrides{TargetRef: targetOverride})
	if err != nil {
		return err
	}

	probeRes, proj, loader, err := probeAndProjectForConfig(repo, eff, false, gitRunner)
	if err != nil {
		return err
	}
	headEff, err := resolveHeadEffectiveConfig(eff, probeRes, loader, targetOverride)
	if err != nil {
		return err
	}

	// Orthogonal merge_mode check (N17) strictly follows committed Candidate H config.
	if headEff.Repo.MergeMode == "local" {
		if parsed.prNumber > 0 || parsed.repoSlug != "" || parsed.method != "" {
			return errcode.New(errcode.ErrInvalidUsage, "flags --pr, --repo, and --method are forbidden when merge_mode is 'local'")
		}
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
		return errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot run mdf merge on %s branch %q", proj.BranchKind, probeRes.Branch))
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
	if err := guardSupportBackflow(gitRunner, repo.Root, eff, probeRes, meta); err != nil {
		return err
	}

	var (
		client    forge.PRClient
		clientErr error
	)
	if eff.Repo.MergeMode == "pr" {
		client, clientErr = resolvePRClient(deps, gitRunner, execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef)
		if code, ok := errcode.CodeOf(clientErr); ok && code == errcode.ErrInvalidUsage {
			return clientErr
		}
	}
	wiClient := resolveWorkItemClientForDelivery(client, gitRunner, execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef)

	bg := context.Background()

	// --dry-run: strictly zero git fetch, zero merge, zero .git writes (B3).
	if parsed.dryRun {
		dryLanding, lErr := pr.CheckLanding(bg, pr.CheckLandingOptions{
			WorkDir:      repo.Root,
			MergeMode:    eff.Repo.MergeMode,
			Remote:       "origin",
			Branch:       probeRes.Branch,
			TargetRef:    eff.TargetRef,
			LocalHeadOID: probeRes.HeadOID,
			InitialBase:  meta.BaseOID,
			PRNumber:     parsed.prNumber,
			IsShallow:    repo.IsShallow,
			SkipFetch:    true,
			Client:       client,
			Exec:         execRunner,
		})
		if lErr == nil && canShortCircuit(dryLanding) {
			plan, pErr := route.Evaluate(bg, route.Input{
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
			if plan.RemoteMerged {
				return writeEnvelopeJSON(ctx.Stdout, "merge", mergeCommandOutput{
					Status:        "already_merged",
					DryRun:        true,
					FetchSkipped:  eff.Repo.MergeMode == "pr",
					AlreadyMerged: true,
					NextStage:     plan.NextStage,
					Branch:        probeRes.Branch,
					TargetRef:     eff.TargetRef,
					HeadOID:       probeRes.HeadOID,
					Landing:       &dryLanding,
					Route:         plan,
				}, plan.Warnings)
			}
		}

		plan, err := route.Evaluate(bg, route.Input{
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
			if effPartial && eff.Repo.MergeMode == "pr" {
				if code, ok := errcode.CodeOf(lErr); ok && code == errcode.ErrForgeAuth {
					return lErr
				}
				if openPR := openMatchingPRForPartial(dryLanding.Pull, probeRes.Branch, eff.TargetRef); openPR != nil {
					if err := validatePartialOpenPR(openPR, binding, meta, client, wiClient, gitRunner, execRunner, repo.Root, workDir); err != nil {
						return err
					}
				}
			}
			return writeMergePreFinishOutput(ctx.Stdout, args, parsed, probeRes, eff.TargetRef, plan, eff.Repo.MergeMode == "pr")
		}
		if err := gateHBlockError(plan, reqTests); err != nil {
			return err
		}
		var (
			partialClient forge.WorkItemClient
			existingPR    *forge.PullRequest
		)
		if effPartial {
			partialClient = resolvePartialAutoCloseClient(client, wiClient, gitRunner, execRunner, repo.Root, workDir)
			if eff.Repo.MergeMode == "pr" {
				existingPR = openMatchingPRForPartial(dryLanding.Pull, probeRes.Branch, eff.TargetRef)
			}
		}
		wiCheck, wiErr := checkWorkItemBeforeWrite(bg, preWriteWorkItemInput{
			Repo:             repo,
			Eff:              eff,
			Probe:            probeRes,
			RepoSlug:         parsed.repoSlug,
			GitRunner:        gitRunner,
			Client:           wiClient,
			PartialClient:    partialClient,
			ExistingPR:       existingPR,
			HasBinding:       hasBinding,
			Binding:          binding,
			CLIPartial:       parsed.partial,
			CLIRequireTests:  parsed.requireTests,
			CandidateMessage: parsed.message,
		})
		if wiErr != nil {
			return wiErr
		}
		return writeEnvelopeJSON(ctx.Stdout, "merge", mergeCommandOutput{
			Status:       "dry_run",
			DryRun:       true,
			FetchSkipped: eff.Repo.MergeMode == "pr",
			FinalCheckMs: plan.FinalCheckMs,
			NextStage:    plan.NextStage,
			Branch:       probeRes.Branch,
			TargetRef:    eff.TargetRef,
			HeadOID:      probeRes.HeadOID,
			Landing:      &dryLanding,
			Route:        plan,
		}, mergeUniqueWarnings(plan.Warnings, wiCheck.Warnings))
	}

	// Formal mode: zero-write local check + ModeGateH BEFORE any git fetch (B3).
	localLanding, lErr := pr.CheckLanding(bg, pr.CheckLandingOptions{
		WorkDir:      repo.Root,
		MergeMode:    eff.Repo.MergeMode,
		Remote:       "origin",
		Branch:       probeRes.Branch,
		TargetRef:    eff.TargetRef,
		LocalHeadOID: probeRes.HeadOID,
		InitialBase:  meta.BaseOID,
		IsShallow:    repo.IsShallow,
		SkipFetch:    true,
		Client:       nil,
		Exec:         execRunner,
	})
	if lErr == nil && canShortCircuit(localLanding) {
		if eff.Repo.MergeMode == "local" {
			return writeAlreadyMergedOutput(ctx, repo, eff, probeRes, proj, slug, gitRunner, loader, localLanding)
		}
		freshLanding, fErr := pr.CheckLanding(bg, pr.CheckLandingOptions{
			WorkDir:      repo.Root,
			MergeMode:    "pr",
			Remote:       "origin",
			Branch:       probeRes.Branch,
			TargetRef:    eff.TargetRef,
			LocalHeadOID: probeRes.HeadOID,
			InitialBase:  meta.BaseOID,
			PRNumber:     parsed.prNumber,
			IsShallow:    repo.IsShallow,
			SkipFetch:    false,
			Client:       client,
			Exec:         execRunner,
		})
		if fErr != nil {
			return fErr
		}
		if canShortCircuit(freshLanding) {
			return writeAlreadyMergedOutput(ctx, repo, eff, probeRes, proj, slug, gitRunner, loader, freshLanding)
		}
	}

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
	plan, err := evaluateGateHWithOptionalSudo(bg, gateIn, parsed.sudo)
	if err != nil {
		return err
	}

	var (
		didFresh       bool
		openPR         *forge.PullRequest
		openPRResolved bool
	)
	if plan.NextStage == route.StagePreFinish {
		if eff.Repo.MergeMode == "pr" {
			if len(plan.RelevantWHDiverged) == 0 && !unpublishedRelease {
				var validateOpenPR func(*forge.PullRequest) error
				if effPartial {
					validateOpenPR = func(p *forge.PullRequest) error {
						return validatePartialOpenPR(p, binding, meta, client, wiClient, gitRunner, execRunner, repo.Root, workDir)
					}
				}
				var (
					land     *pr.LandingState
					freshTip string
					fetched  bool
					lErr     error
				)
				land, freshTip, fetched, openPR, openPRResolved, lErr = detectDeliverLanding(bg, deliverLandingInput{
					WorkDir:        repo.Root,
					MergeMode:      "pr",
					Remote:         "origin",
					Branch:         probeRes.Branch,
					TargetRef:      eff.TargetRef,
					LocalHeadOID:   probeRes.HeadOID,
					InitialBase:    meta.BaseOID,
					PRNumber:       parsed.prNumber,
					IsShallow:      repo.IsShallow,
					Probe:          probeRes,
					Projection:     proj,
					Exec:           execRunner,
					GetPRClient:    func() (forge.PRClient, error) { return client, clientErr },
					BindingPartial: effPartial,
					ValidateOpenPR: validateOpenPR,
				})
				didFresh = fetched
				if code, ok := errcode.CodeOf(lErr); ok && (code == workitem.ErrWorkItemBlocked || (validateOpenPR != nil && code == errcode.ErrForgeAuth)) {
					return lErr
				}
				if lErr == nil && land != nil && canShortCircuit(*land) {
					return writeAlreadyMergedOutput(ctx, repo, eff, probeRes, proj, slug, gitRunner, loader, *land)
				}
				if lErr == nil && didFresh {
					if changed, cbErr := mergeBaseChanged(gitRunner, repo.Root, probeRes, freshTip); cbErr != nil {
						return cbErr
					} else if changed {
						probeRes, proj, loader, err = probeAndProjectForConfig(repo, eff, false, gitRunner)
						if err != nil {
							return err
						}
						gateIn.Probe, gateIn.Projection, gateIn.Loader = probeRes, proj, loader
						plan, err = route.Evaluate(bg, gateIn)
						if err != nil {
							return err
						}
					}
				}
			} else if effPartial && client != nil {
				var rErr error
				openPR, rErr = resolveOpenExistingPRForPartial(bg, client, probeRes.Branch, eff.TargetRef, parsed.prNumber)
				if rErr != nil {
					return rErr
				}
				openPRResolved = true
				if openPR != nil {
					if err := validatePartialOpenPR(openPR, binding, meta, client, wiClient, gitRunner, execRunner, repo.Root, workDir); err != nil {
						return err
					}
				}
			}
		}
		if plan.NextStage == route.StagePreFinish {
			return writeMergePreFinishOutput(ctx.Stdout, args, parsed, probeRes, eff.TargetRef, plan, eff.Repo.MergeMode == "pr" && !didFresh)
		}
	}
	if blockErr := gateHBlockError(plan, reqTests); blockErr != nil {
		if eff.Repo.MergeMode == "pr" && plan.BlockReason == "head_gate_unclosed" && len(plan.RelevantWHDiverged) == 0 && !unpublishedRelease {
			if merged, fLanding, probeErr := probeRemoteMergedZeroWrite(bg, execRunner, client, repo.Root, probeRes.Branch, eff.TargetRef, probeRes.HeadOID, meta.BaseOID, parsed.prNumber, repo.IsShallow); probeErr == nil && merged && canShortCircuit(fLanding) {
				return writeAlreadyMergedOutput(ctx, repo, eff, probeRes, proj, slug, gitRunner, loader, fLanding)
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
		if eff.Repo.MergeMode == "pr" {
			if openPRResolved {
				existingPR = openPR
			} else {
				var rErr error
				existingPR, rErr = resolveOpenExistingPRForPartial(bg, client, probeRes.Branch, eff.TargetRef, parsed.prNumber)
				if rErr != nil {
					return rErr
				}
			}
		}
	}

	wiIn := preWriteWorkItemInput{
		Repo:             repo,
		Eff:              eff,
		Probe:            probeRes,
		RepoSlug:         parsed.repoSlug,
		GitRunner:        gitRunner,
		Client:           wiClient,
		PartialClient:    partialClient,
		ExistingPR:       existingPR,
		HasBinding:       hasBinding,
		Binding:          binding,
		CLIPartial:       parsed.partial,
		CLIRequireTests:  parsed.requireTests,
		CandidateMessage: parsed.message,
	}
	wiCheck, wiErr := checkWorkItemBeforeWrite(bg, wiIn)
	if wiErr != nil {
		if eff.Repo.MergeMode == "pr" && existingPR == nil {
			if code, ok := errcode.CodeOf(wiErr); ok && code == workitem.ErrWorkItemBlocked && len(plan.RelevantWHDiverged) == 0 && !unpublishedRelease {
				if merged, fLanding, probeErr := probeRemoteMergedZeroWrite(bg, execRunner, client, repo.Root, probeRes.Branch, eff.TargetRef, probeRes.HeadOID, meta.BaseOID, parsed.prNumber, repo.IsShallow); probeErr == nil && merged && canShortCircuit(fLanding) {
					return writeAlreadyMergedOutput(ctx, repo, eff, probeRes, proj, slug, gitRunner, loader, fLanding)
				}
			}
		}
		return wiErr
	}

	if eff.Repo.MergeMode == "pr" {
		if client == nil {
			if clientErr != nil {
				return clientErr
			}
			return errcode.New(errcode.ErrForgeUnavailable, "no valid GitHub remote.origin.url configured (pass --repo <owner/repo>)")
		}
		// Formal fresh fetch check before invoking MergePR (idempotent if already merged).
		freshLanding, err := pr.CheckLanding(bg, pr.CheckLandingOptions{
			WorkDir:      repo.Root,
			MergeMode:    "pr",
			Remote:       "origin",
			Branch:       probeRes.Branch,
			TargetRef:    eff.TargetRef,
			LocalHeadOID: probeRes.HeadOID,
			InitialBase:  meta.BaseOID,
			PRNumber:     parsed.prNumber,
			IsShallow:    repo.IsShallow,
			SkipFetch:    didFresh,
			Client:       client,
			Exec:         execRunner,
		})
		if err != nil {
			return err
		}
		if canShortCircuit(freshLanding) {
			return writeAlreadyMergedOutput(ctx, repo, eff, probeRes, proj, slug, gitRunner, loader, freshLanding)
		}
		if !didFresh {
			if changed, cbErr := mergeBaseChanged(gitRunner, repo.Root, probeRes, freshLanding.TargetTipOID); cbErr != nil {
				return cbErr
			} else if changed {
				probeRes, proj, loader, err = probeAndProjectForConfig(repo, eff, false, gitRunner)
				if err != nil {
					return err
				}
				gateIn.Probe, gateIn.Projection, gateIn.Loader = probeRes, proj, loader
				plan, err = route.Evaluate(bg, gateIn)
				if err != nil {
					return err
				}
				if plan.NextStage == route.StagePreFinish {
					return writeMergePreFinishOutput(ctx.Stdout, args, parsed, probeRes, eff.TargetRef, plan, false)
				}
				if blockErr := gateHBlockError(plan, reqTests); blockErr != nil {
					return blockErr
				}
				wiIn.Probe = probeRes
				wiCheck, wiErr = checkWorkItemBeforeWrite(bg, wiIn)
				if wiErr != nil {
					return wiErr
				}
			}
		}
	}

	mRes, err := pr.Merge(bg, pr.MergeOptions{
		WorkDir:            repo.Root,
		MergeMode:          eff.Repo.MergeMode,
		Remote:             "origin",
		Branch:             probeRes.Branch,
		TargetRef:          eff.TargetRef,
		LocalHeadOID:       probeRes.HeadOID,
		InitialBase:        meta.BaseOID,
		PRNumber:           parsed.prNumber,
		Method:             parsed.method,
		Message:            parsed.message,
		IsShallow:          repo.IsShallow,
		ValidateExistingPR: wiCheck.ValidateExistingPR,
		Client:             client,
		Exec:               execRunner,
	})
	if err != nil {
		return err
	}

	plan.NextStage = route.StageCloseOut
	plan.NextAction = "close_out"
	return writeEnvelopeJSON(ctx.Stdout, "merge", mergeCommandOutput{
		Status:       "merged",
		FinalCheckMs: plan.FinalCheckMs,
		NextStage:    route.StageCloseOut,
		Branch:       probeRes.Branch,
		TargetRef:    eff.TargetRef,
		HeadOID:      probeRes.HeadOID,
		Merge:        &mRes,
		Landing:      &mRes.Landing,
		Route:        plan,
	}, mergeUniqueWarnings(plan.Warnings, wiCheck.Warnings))
}

func writeAlreadyMergedOutput(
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
		return gateHBlockError(plan)
	}
	return writeEnvelopeJSON(ctx.Stdout, "merge", mergeCommandOutput{
		Status:        "already_merged",
		AlreadyMerged: true,
		NextStage:     plan.NextStage,
		Branch:        probeRes.Branch,
		TargetRef:     eff.TargetRef,
		HeadOID:       probeRes.HeadOID,
		Landing:       &landing,
		Route:         plan,
	}, plan.Warnings)
}

// resolveHeadEffectiveConfig derives Candidate H's EffectiveConfig from committed HEAD
// .mdf/config.yaml while preserving User-Scope preferences, CLI overrides, and explicit/metadata targetRef.
func resolveHeadEffectiveConfig(
	eff config.EffectiveConfig,
	probeRes gitprobe.ProbeResult,
	loader *fact.BlobLoader,
	targetOverride string,
) (config.EffectiveConfig, error) {
	if probeRes.Unborn {
		return eff, nil
	}
	headCfg, _, _, _, err := fact.ResolveConfigs(probeRes, eff.Repo, fact.CandidateHead, loader)
	if err != nil {
		return config.EffectiveConfig{}, err
	}
	headEff := eff
	headEff.Repo = headCfg
	if targetOverride == "" {
		headEff.TargetRef = headCfg.Trunk
	}
	return headEff, nil
}

func probeAndProjectForConfig(
	repo gitprobe.RepoInfo,
	curEff config.EffectiveConfig,
	explicitAgainst bool,
	gitRunner gitprobe.GitRunner,
) (gitprobe.ProbeResult, scope.Projection, *fact.BlobLoader, error) {
	pRes, err := gitprobe.Probe(repo, gitprobe.Options{
		TargetRef:            curEff.TargetRef,
		PreferRemoteTracking: preferRemoteTrackingTarget(curEff, explicitAgainst),
		ManagedPrefixes:      scope.ManagedPrefixes(curEff.Repo),
		HistoryPaths:         []string{".mdf/config.yaml"},
		Runner:               gitRunner,
	})
	if err != nil {
		return gitprobe.ProbeResult{}, scope.Projection{}, nil, err
	}
	baseCfgBytes, baseCfgExists := pRes.HistoryBlobs["B:.mdf/config.yaml"]
	headCfgBytes, headCfgExists := pRes.HistoryBlobs["H:.mdf/config.yaml"]
	pProj := scope.Project(scope.ProjectInput{
		RepoRoot:         repo.Root,
		Config:           curEff.Repo,
		BaseConfigBytes:  baseCfgBytes,
		BaseConfigExists: baseCfgExists,
		HeadConfigBytes:  headCfgBytes,
		HeadConfigExists: headCfgExists,
		Probe:            pRes,
	})
	return pRes, pProj, fact.NewBlobLoader(repo.Root, pRes, gitRunner), nil
}
