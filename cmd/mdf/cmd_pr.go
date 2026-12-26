package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/fact"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/forge/github"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/pr"
	"github.com/no7mks/mdf/internal/release"
	"github.com/no7mks/mdf/internal/route"
	"github.com/no7mks/mdf/internal/scope"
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
		Usage:   "mdf pr [--base <ref>] [--title <t>] [--body <b> | --body-file <p>] [--draft] [--no-watch] [--wait-merge] [--require-checks] [--allow-skipped] [--timeout <d>] [--interval <d>] [--repo <o/r>] [--sudo <reason>] [--dry-run] | mdf pr watch [...]",
		Run: func(ctx *Context, args []string) error {
			if len(args) > 0 && args[0] == "watch" {
				return runPRWatch(ctx, args, deps)
			}
			return runPRSubmit(ctx, args, deps)
		},
	}
}

type prSubmitArgs struct {
	base          string
	title         string
	explicitTitle bool
	body          string
	bodyFile      string
	explicitBody  bool
	draft         bool
	noWatch       bool
	waitMerge     bool
	requireChecks bool
	allowSkipped  bool
	timeout       time.Duration
	interval      time.Duration
	repoSlug      string
	repoRef       forge.RepoRef
	sudo          string
	dryRun        bool
}

func parsePRSubmitArgs(args []string) (prSubmitArgs, error) {
	var out prSubmitArgs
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
			return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown pr subcommand or positional argument %q (supported subcommand: watch)", raw))
		}
		name, inline, hasInline := raw, "", false
		if eq := strings.IndexByte(raw, '='); eq >= 0 {
			name = raw[:eq]
			inline = raw[eq+1:]
			hasInline = true
		}

		switch name {
		case "--base":
			if err := markOnce(name); err != nil {
				return prSubmitArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prSubmitArgs{}, err
			}
			if err := config.ValidateTargetRef(val); err != nil {
				return prSubmitArgs{}, err
			}
			out.base = val
		case "--title":
			if err := markOnce(name); err != nil {
				return prSubmitArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prSubmitArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --title must not be empty")
			}
			out.title = val
			out.explicitTitle = true
		case "--body":
			if err := markOnce(name); err != nil {
				return prSubmitArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prSubmitArgs{}, err
			}
			out.body = val
			out.explicitBody = true
		case "--body-file":
			if err := markOnce(name); err != nil {
				return prSubmitArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prSubmitArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --body-file must not be empty")
			}
			out.bodyFile = val
			out.explicitBody = true
		case "--repo":
			if err := markOnce(name); err != nil {
				return prSubmitArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prSubmitArgs{}, err
			}
			ref, err := forge.ValidateRepoSlug(val)
			if err != nil {
				return prSubmitArgs{}, err
			}
			out.repoSlug = val
			out.repoRef = ref
		case "--timeout":
			if err := markOnce(name); err != nil {
				return prSubmitArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prSubmitArgs{}, err
			}
			d, err := time.ParseDuration(val)
			if err != nil || d <= 0 {
				return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --timeout duration %q (must be > 0)", val))
			}
			out.timeout = d
		case "--interval":
			if err := markOnce(name); err != nil {
				return prSubmitArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prSubmitArgs{}, err
			}
			d, err := time.ParseDuration(val)
			if err != nil || d <= 0 {
				return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --interval duration %q (must be > 0)", val))
			}
			out.interval = d
		case "--sudo":
			if err := markOnce(name); err != nil {
				return prSubmitArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prSubmitArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --sudo requires a non-empty reason")
			}
			out.sudo = strings.TrimSpace(val)
		case "--draft":
			if hasInline {
				return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --draft does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return prSubmitArgs{}, err
			}
			out.draft = true
		case "--no-watch":
			if hasInline {
				return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --no-watch does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return prSubmitArgs{}, err
			}
			out.noWatch = true
		case "--wait-merge":
			if hasInline {
				return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --wait-merge does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return prSubmitArgs{}, err
			}
			out.waitMerge = true
		case "--require-checks":
			if hasInline {
				return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --require-checks does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return prSubmitArgs{}, err
			}
			out.requireChecks = true
		case "--allow-skipped":
			if hasInline {
				return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --allow-skipped does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return prSubmitArgs{}, err
			}
			out.allowSkipped = true
		case "--dry-run":
			if hasInline {
				return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --dry-run does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return prSubmitArgs{}, err
			}
			out.dryRun = true
		default:
			return prSubmitArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for pr", raw))
		}
	}

	if seen["--body"] && seen["--body-file"] {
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
	Status       string           `json:"status"` // "created", "reused", "updated", "merged", "dry_run"
	DryRun       bool             `json:"dry_run,omitempty"`
	FetchSkipped bool             `json:"fetch_skipped,omitempty"`
	FinalCheckMs int64            `json:"final_check_ms,omitempty"`
	NextStage    route.Stage      `json:"next_stage,omitempty"`
	Branch       string           `json:"branch"`
	TargetRef    string           `json:"target_ref"`
	HeadOID      string           `json:"head_oid"`
	Submit       *pr.SubmitResult `json:"submit,omitempty"`
	Landing      *pr.LandingState `json:"landing,omitempty"`
	Route        route.Plan       `json:"route"`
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
	meta, _ := readDeliveryMetaForBranch(repo.CommonDir, probeRes.Branch)
	if err := guardSupportBackflow(gitRunner, repo.Root, eff, probeRes, meta); err != nil {
		return err
	}
	client, clientErr := resolvePRClient(deps, gitRunner, execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef)

	bg := context.Background()

	// Step ③: --dry-run (strictly 0 git fetch, 0 push, 0 .git writes).
	if parsed.dryRun {
		dryLanding, lErr := pr.CheckLanding(bg, pr.CheckLandingOptions{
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
			return writeEnvelopeJSON(ctx.Stdout, "pr", prCommandOutput{
				Status:       "merged",
				DryRun:       true,
				FetchSkipped: true,
				NextStage:    route.StageCloseOut,
				Branch:       probeRes.Branch,
				TargetRef:    eff.TargetRef,
				HeadOID:      probeRes.HeadOID,
				Landing:      &dryLanding,
				Route:        plan,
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
		if err := gateHBlockErrorForPR(plan, parsed.draft); err != nil {
			return err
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
		}, plan.Warnings)
	}

	// Step ④: Formal mode — zero-write local fast check + ModeGateH BEFORE any git fetch (B3).
	localLanding, lErr := pr.CheckLanding(bg, pr.CheckLandingOptions{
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
	})
	if lErr == nil && localLanding.Merged {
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
		if freshLanding.Merged {
			return writeMergedPROutput(ctx, repo, eff, probeRes, proj, slug, gitRunner, loader, freshLanding)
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

	if blockErr := gateHBlockErrorForPR(plan, parsed.draft); blockErr != nil {
		// Only when cache might be absent (W == H and only missing domain cache, NOT B==H / W!=H / check_failed),
		// run zero-.git-write remote probe before deciding whether to fetch.
		if plan.BlockReason == "head_gate_unclosed" && len(plan.RelevantWHDiverged) == 0 {
			if merged, fLanding, probeErr := probeRemoteMergedZeroWrite(bg, execRunner, client, repo.Root, probeRes.Branch, eff.TargetRef, probeRes.HeadOID, meta.BaseOID, 0, repo.IsShallow); probeErr == nil && merged {
				return writeMergedPROutput(ctx, repo, eff, probeRes, proj, slug, gitRunner, loader, fLanding)
			}
		}
		return blockErr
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
		SkipFetch:    false,
		Client:       client,
		Exec:         execRunner,
	})
	if err != nil {
		return err
	}
	if freshLanding.Merged {
		return writeMergedPROutput(ctx, repo, eff, probeRes, proj, slug, gitRunner, loader, freshLanding)
	}

	if changed, cbErr := mergeBaseChanged(gitRunner, repo.Root, probeRes, freshLanding.TargetTipOID); cbErr != nil {
		return cbErr
	} else if changed {
		probeRes, proj, loader, err = probeAndProjectForConfig(repo, eff, false, gitRunner)
		if err != nil {
			return err
		}
		plan, err = route.Evaluate(bg, route.Input{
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
		if blockErr := gateHBlockErrorForPR(plan, parsed.draft); blockErr != nil {
			return blockErr
		}
	}

	subRes, err := pr.Submit(bg, client, pr.SubmitOptions{
		WorkDir:       repo.Root,
		Remote:        "origin",
		Branch:        probeRes.Branch,
		Base:          eff.TargetRef,
		LocalHeadOID:  probeRes.HeadOID,
		InitialBase:   meta.BaseOID,
		Title:         parsed.title,
		ExplicitTitle: parsed.explicitTitle,
		Body:          parsed.body,
		ExplicitBody:  parsed.explicitBody,
		IssueRef:      meta.IssueRef,
		Draft:         parsed.draft,
		NoWatch:       parsed.noWatch,
		WaitMerge:     parsed.waitMerge,
		RequireChecks: parsed.requireChecks,
		AllowSkipped:  parsed.allowSkipped,
		Timeout:       parsed.timeout,
		Interval:      parsed.interval,
		IsShallow:     repo.IsShallow,
		Clock:         clock,
		Exec:          execRunner,
	})
	if err != nil {
		return err
	}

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
	}, plan.Warnings)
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
	return writeEnvelopeJSON(ctx.Stdout, "pr", prCommandOutput{
		Status:    "merged",
		NextStage: route.StageCloseOut,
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

func resolvePRClient(deps prWatchDeps, gitRunner gitprobe.GitRunner, execRunner forge.ExecRunner, repoRoot, workDir, explicitSlug string, explicitRef forge.RepoRef) (forge.PRClient, error) {
	if deps.Client != nil {
		return deps.Client, nil
	}
	if explicitSlug != "" {
		return &github.Client{
			Repo:    explicitRef,
			Runner:  execRunner,
			WorkDir: workDir,
		}, nil
	}
	res, gErr := gitRunner.Run(repoRoot, nil, "--no-optional-locks", "config", "--get", "remote.origin.url")
	if gErr != nil {
		return nil, errcode.Wrap(errcode.ErrForgeUnavailable, "failed to run git for remote.origin.url", gErr)
	}
	parsedRef, ok := forge.ParseGitHubRemote(string(res.Stdout))
	if res.ExitCode != 0 || !ok {
		return nil, errcode.New(errcode.ErrForgeUnavailable, "no valid GitHub remote.origin.url configured (pass --repo <owner/repo>)")
	}
	return &github.Client{
		Repo:    parsedRef,
		Runner:  execRunner,
		WorkDir: workDir,
	}, nil
}

func evaluateGateHWithOptionalSudo(ctx context.Context, in route.Input, sudoReason string) (route.Plan, error) {
	plan, err := route.Evaluate(ctx, in)
	if err != nil {
		return route.Plan{}, err
	}
	if sudoReason == "" || plan.BlockReason == "" {
		return plan, nil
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

func gateHBlockErrorForPR(plan route.Plan, draft bool) error {
	if plan.Flow == "release" && plan.BlockReason == "release_not_published" {
		if draft {
			return nil
		}
		return errcode.New(errcode.ErrDeliveryBlocked, "release branch must be published before submitting a non-draft PR into trunk (pass --draft for candidate review or run 'mdf publish')")
	}
	return gateHBlockError(plan)
}

// guardSupportBackflow prevents support/* maintenance delivery branches (including after cache deletion)
// from opening PRs or merging back into trunk, while allowing trunk-based --sync-tag record sync branches.
func guardSupportBackflow(gitRunner gitprobe.GitRunner, repoRoot string, eff config.EffectiveConfig, probeRes gitprobe.ProbeResult, meta worktree.DeliveryMeta) error {
	if eff.TargetRef != eff.Repo.Trunk {
		return nil
	}
	if _, _, _, isSupTarget := release.ParseSupportBranch(meta.TargetRef); isSupTarget {
		return errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("branch %q belongs to maintenance line %s and must not be merged or opened as a PR into %s; use 'mdf consolidate --sync-tag' on a %s-based branch for changelog sync", probeRes.Branch, meta.TargetRef, eff.Repo.Trunk, eff.Repo.Trunk))
	}
	if release.IsReleaseBranch(probeRes.Branch) {
		return nil
	}
	// Cache-deleted detection: check if HEAD carries commits from any diverged local/remote support/* branch.
	trunkOIDRes, err := gitRunner.Run(repoRoot, nil, "--no-optional-locks", "rev-parse", "--verify", "--quiet", eff.Repo.Trunk+"^{commit}")
	if err != nil || trunkOIDRes.ExitCode != 0 {
		return nil
	}
	trunkOID := strings.TrimSpace(string(trunkOIDRes.Stdout))
	if !forge.IsValidSHA40(trunkOID) || !forge.IsValidSHA40(probeRes.HeadOID) {
		return nil
	}
	refRes, err := gitRunner.Run(repoRoot, nil, "--no-optional-locks", "for-each-ref",
		"--format=%(refname)\t%(objectname)",
		"refs/heads/support", "refs/remotes/origin/support",
	)
	if err != nil || refRes.ExitCode != 0 {
		return nil
	}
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
		// Only diverged support/* tips (not ancestors of trunk) can represent side maintenance history.
		supInTrunk, aErr := release.IsAncestor(gitRunner, repoRoot, supOID, trunkOID)
		if aErr != nil || supInTrunk {
			continue
		}
		mbRes, mbErr := gitRunner.Run(repoRoot, nil, "--no-optional-locks", "merge-base", probeRes.HeadOID, supOID)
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
			return errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("branch %q carries diverged %s commits and must not be merged into %s; use 'mdf consolidate --sync-tag' on a %s-based branch for changelog sync", probeRes.Branch, supBranch, eff.Repo.Trunk, eff.Repo.Trunk))
		}
	}
	return nil
}

func gateHBlockError(plan route.Plan) error {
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
