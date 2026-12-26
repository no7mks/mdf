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
		Usage:   "mdf merge [--into <ref>] [-m <msg>] [--pr <num>] [--repo <o/r>] [--method <merge|squash|rebase>] [--partial] [--require-test <mod>:<test>...] [--sudo <reason>] [--dry-run]",
		Run: func(ctx *Context, args []string) error {
			return runMerge(ctx, args, deps)
		},
	}
}

type mergeCLIArgs struct {
	into         string
	message      string
	prNumber     int
	repoSlug     string
	repoRef      forge.RepoRef
	method       string
	sudo         string
	dryRun       bool
	partial      bool
	requireTests []workitem.RegressionSpec
}

func parseMergeArgs(args []string) (mergeCLIArgs, error) {
	var out mergeCLIArgs
	seen := make(map[string]bool)
	markOnce := func(name string) error {
		if seen[name] {
			return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("duplicate flag %s", name))
		}
		seen[name] = true
		return nil
	}
	nextVal := func(name string, i *int, inline string, hasInline bool) (string, error) {
		if hasInline {
			return inline, nil
		}
		if *i+1 >= len(args) {
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag %s requires a value", name))
		}
		*i++
		return args[*i], nil
	}

	for i := 0; i < len(args); i++ {
		raw := args[i]
		if !strings.HasPrefix(raw, "-") {
			return mergeCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unexpected positional argument %q for merge", raw))
		}
		name, inline, hasInline := raw, "", false
		if eq := strings.IndexByte(raw, '='); eq >= 0 {
			name = raw[:eq]
			inline = raw[eq+1:]
			hasInline = true
		}

		switch name {
		case "--into":
			if err := markOnce(name); err != nil {
				return mergeCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return mergeCLIArgs{}, err
			}
			if err := config.ValidateTargetRef(val); err != nil {
				return mergeCLIArgs{}, err
			}
			out.into = val
		case "-m", "--message":
			if err := markOnce("-m"); err != nil {
				return mergeCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return mergeCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return mergeCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag -m requires a non-empty message")
			}
			out.message = val
		case "--pr":
			if err := markOnce(name); err != nil {
				return mergeCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return mergeCLIArgs{}, err
			}
			n, err := strconv.Atoi(val)
			if err != nil || n <= 0 {
				return mergeCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --pr value %q (must be positive integer)", val))
			}
			out.prNumber = n
		case "--repo":
			if err := markOnce(name); err != nil {
				return mergeCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return mergeCLIArgs{}, err
			}
			ref, err := forge.ValidateRepoSlug(val)
			if err != nil {
				return mergeCLIArgs{}, err
			}
			out.repoSlug = val
			out.repoRef = ref
		case "--method":
			if err := markOnce(name); err != nil {
				return mergeCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return mergeCLIArgs{}, err
			}
			if val != "merge" && val != "squash" && val != "rebase" {
				return mergeCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --method %q (expected merge, squash, or rebase)", val))
			}
			out.method = val
		case "--sudo":
			if err := markOnce(name); err != nil {
				return mergeCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return mergeCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return mergeCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --sudo requires a non-empty reason")
			}
			out.sudo = strings.TrimSpace(val)
		case "--dry-run":
			if hasInline {
				return mergeCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --dry-run does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return mergeCLIArgs{}, err
			}
			out.dryRun = true
		case "--partial":
			if hasInline {
				return mergeCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --partial does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return mergeCLIArgs{}, err
			}
			out.partial = true
		case "--require-test":
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return mergeCLIArgs{}, err
			}
			sp, err := workitem.ParseSingleRegressionSpec(val)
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
	Status        string           `json:"status"` // "merged", "already_merged", "dry_run"
	DryRun        bool             `json:"dry_run,omitempty"`
	FetchSkipped  bool             `json:"fetch_skipped,omitempty"`
	AlreadyMerged bool             `json:"already_merged,omitempty"`
	FinalCheckMs  int64            `json:"final_check_ms,omitempty"`
	NextStage     route.Stage      `json:"next_stage,omitempty"`
	Branch        string           `json:"branch"`
	TargetRef     string           `json:"target_ref"`
	HeadOID       string           `json:"head_oid"`
	Merge         *pr.MergeResult  `json:"merge,omitempty"`
	Landing       *pr.LandingState `json:"landing,omitempty"`
	Route         route.Plan       `json:"route"`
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
	meta, _ := readDeliveryMetaForBranch(repo.CommonDir, probeRes.Branch)

	var (
		client    forge.PRClient
		clientErr error
	)
	if eff.Repo.MergeMode == "pr" {
		client, clientErr = resolvePRClient(deps, gitRunner, execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef)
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
		if lErr == nil && dryLanding.Merged {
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
			return writeEnvelopeJSON(ctx.Stdout, "merge", mergeCommandOutput{
				Status:        "already_merged",
				DryRun:        true,
				FetchSkipped:  eff.Repo.MergeMode == "pr",
				AlreadyMerged: true,
				NextStage:     route.StageCloseOut,
				Branch:        probeRes.Branch,
				TargetRef:     eff.TargetRef,
				HeadOID:       probeRes.HeadOID,
				Landing:       &dryLanding,
				Route:         plan,
			}, plan.Warnings)
		}

		plan, err := route.Evaluate(bg, route.Input{
			Mode:            route.ModeGateH,
			Repo:            repo,
			EffectiveConfig: eff,
			Probe:           probeRes,
			Projection:      proj,
			DeliverySlug:    slug,
			GitRunner:       gitRunner,
			Loader:          loader,
		})
		if err != nil {
			return err
		}
		if err := gateHBlockError(plan); err != nil {
			return err
		}
		wiCheck, wiErr := checkWorkItemBeforeWrite(bg, preWriteWorkItemInput{
			Repo:             repo,
			Eff:              eff,
			Probe:            probeRes,
			Slug:             slug,
			GitRunner:        gitRunner,
			Client:           wiClient,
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
	if lErr == nil && localLanding.Merged {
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
		if freshLanding.Merged {
			return writeAlreadyMergedOutput(ctx, repo, eff, probeRes, proj, slug, gitRunner, loader, freshLanding)
		}
	}

	plan, err := evaluateGateHWithOptionalSudo(bg, route.Input{
		Mode:            route.ModeGateH,
		Repo:            repo,
		EffectiveConfig: eff,
		Probe:           probeRes,
		Projection:      proj,
		DeliverySlug:    slug,
		GitRunner:       gitRunner,
		Loader:          loader,
	}, parsed.sudo)
	if err != nil {
		return err
	}

	if blockErr := gateHBlockError(plan); blockErr != nil {
		if eff.Repo.MergeMode == "pr" && plan.BlockReason == "head_gate_unclosed" && len(plan.RelevantWHDiverged) == 0 {
			if merged, fLanding, probeErr := probeRemoteMergedZeroWrite(bg, execRunner, client, repo.Root, probeRes.Branch, eff.TargetRef, probeRes.HeadOID, meta.BaseOID, parsed.prNumber, repo.IsShallow); probeErr == nil && merged {
				return writeAlreadyMergedOutput(ctx, repo, eff, probeRes, proj, slug, gitRunner, loader, fLanding)
			}
		}
		return blockErr
	}

	wiCheck, wiErr := checkWorkItemBeforeWrite(bg, preWriteWorkItemInput{
		Repo:             repo,
		Eff:              eff,
		Probe:            probeRes,
		Slug:             slug,
		GitRunner:        gitRunner,
		Client:           wiClient,
		CLIPartial:       parsed.partial,
		CLIRequireTests:  parsed.requireTests,
		CandidateMessage: parsed.message,
	})
	if wiErr != nil {
		if eff.Repo.MergeMode == "pr" {
			if code, ok := errcode.CodeOf(wiErr); ok && code == workitem.ErrWorkItemBlocked && len(plan.RelevantWHDiverged) == 0 {
				if merged, fLanding, probeErr := probeRemoteMergedZeroWrite(bg, execRunner, client, repo.Root, probeRes.Branch, eff.TargetRef, probeRes.HeadOID, meta.BaseOID, parsed.prNumber, repo.IsShallow); probeErr == nil && merged {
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
			SkipFetch:    false,
			Client:       client,
			Exec:         execRunner,
		})
		if err != nil {
			return err
		}
		if freshLanding.Merged {
			return writeAlreadyMergedOutput(ctx, repo, eff, probeRes, proj, slug, gitRunner, loader, freshLanding)
		}
	}

	mRes, err := pr.Merge(bg, pr.MergeOptions{
		WorkDir:      repo.Root,
		MergeMode:    eff.Repo.MergeMode,
		Remote:       "origin",
		Branch:       probeRes.Branch,
		TargetRef:    eff.TargetRef,
		LocalHeadOID: probeRes.HeadOID,
		InitialBase:  meta.BaseOID,
		PRNumber:     parsed.prNumber,
		Method:       parsed.method,
		Message:      parsed.message,
		IsShallow:    repo.IsShallow,
		Client:       client,
		Exec:         execRunner,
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
	return writeEnvelopeJSON(ctx.Stdout, "merge", mergeCommandOutput{
		Status:        "already_merged",
		AlreadyMerged: true,
		NextStage:     route.StageCloseOut,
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
