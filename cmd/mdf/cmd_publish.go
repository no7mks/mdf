package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/check"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/pr"
	"github.com/no7mks/mdf/internal/release"
	"github.com/no7mks/mdf/internal/route"
	"github.com/no7mks/mdf/internal/verify"
)

type publishDeps struct {
	Runner        forge.ExecRunner
	Git           gitprobe.GitRunner
	Clock         pr.Clock
	CommitsClient forge.CommitChecksClient
}

func init() {
	Register(newPublishCommand(publishDeps{
		Runner: forge.OSExecRunner{},
		Git:    gitprobe.ExecGitRunner{},
		Clock:  pr.RealClock{},
	}))
}

func newPublishCommand(deps publishDeps) Command {
	return Command{
		Name:    "publish",
		Group:   "delivery",
		Summary: "在全量检查与远端精确提交 CI 通过后对固定发布提交 R 或维护线落点 M 打 annotated SemVer tag 并推送",
		Usage:   "mdf publish [<ver>] [--target <support/M.m>] [--repo <o/r>] [--no-watch] [--require-checks] [--allow-skipped] [--timeout <d>] [--interval <d>] [--sudo <reason>] [--dry-run]",
		Run: func(ctx *Context, args []string) error {
			return runPublish(ctx, args, deps)
		},
	}
}

type publishCLIArgs struct {
	version       string
	target        string
	repoSlug      string
	repoRef       forge.RepoRef
	noWatch       bool
	requireChecks bool
	allowSkipped  bool
	timeout       time.Duration
	interval      time.Duration
	sudo          string
	dryRun        bool
}

func parsePublishArgs(args []string) (publishCLIArgs, error) {
	var (
		out  publishCLIArgs
		seen = make(map[string]bool)
		pos  []string
	)
	boolFlags := map[string]*bool{
		"--no-watch":       &out.noWatch,
		"--require-checks": &out.requireChecks,
		"--allow-skipped":  &out.allowSkipped,
		"--dry-run":        &out.dryRun,
	}
	parsePositiveDur := func(name, val string) (time.Duration, error) {
		d, err := time.ParseDuration(val)
		if err != nil || d <= 0 {
			return 0, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid %s %q", name, val))
		}
		return d, nil
	}

	for i := 0; i < len(args); i++ {
		raw := args[i]
		if !strings.HasPrefix(raw, "-") {
			pos = append(pos, raw)
			continue
		}
		name, hasEq := raw, false
		if eq := strings.IndexByte(raw, '='); eq >= 0 {
			name, hasEq = raw[:eq], true
		}
		if seen[name] {
			return out, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("duplicate flag %s", name))
		}
		if ptr, ok := boolFlags[name]; ok {
			if hasEq {
				return out, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag %s does not accept a value", name))
			}
			seen[name] = true
			*ptr = true
			continue
		}
		switch name {
		case "--target", "--repo", "--timeout", "--interval", "--sudo":
			seen[name] = true
			val, err := extractFlagValue(args, raw, name, &i)
			if err != nil {
				return out, err
			}
			switch name {
			case "--target":
				if _, _, _, ok := release.ParseSupportBranch(val); !ok {
					return out, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --target %q (expected support/<major>.<minor>)", val))
				}
				out.target = val
			case "--repo":
				ref, err := forge.ParseRepoArg(val)
				if err != nil {
					return out, err
				}
				out.repoSlug, out.repoRef = val, ref
			case "--timeout":
				if out.timeout, err = parsePositiveDur(name, val); err != nil {
					return out, err
				}
			case "--interval":
				if out.interval, err = parsePositiveDur(name, val); err != nil {
					return out, err
				}
			case "--sudo":
				if strings.TrimSpace(val) == "" {
					return out, errcode.New(errcode.ErrInvalidUsage, "flag --sudo requires a non-empty reason")
				}
				out.sudo = strings.TrimSpace(val)
			}
		default:
			return out, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for publish", raw))
		}
	}
	if len(pos) > 1 {
		return out, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("publish accepts at most 1 <ver> argument, got %d", len(pos)))
	}
	if len(pos) == 1 {
		sv, ok := release.ParseStrictSemVer(pos[0])
		if !ok {
			return out, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid release version %q (expected strict SemVer 2.0 without +build)", pos[0]))
		}
		out.version = sv.Bare
	}
	return out, nil
}

func buildCommitWatchFn(
	client forge.CommitChecksClient,
	clock pr.Clock,
	timeout, interval time.Duration,
	allowSkipped, noWatch bool,
) func(context.Context, string, bool) (release.CommitCIOutcome, error) {
	if client == nil {
		return nil
	}
	return func(c context.Context, commitSHA string, reqChecks bool) (release.CommitCIOutcome, error) {
		wRes, wErr := pr.WatchCommitChecks(c, client, pr.CommitWatchOptions{
			CommitSHA:     commitSHA,
			Timeout:       timeout,
			InitialDelay:  interval,
			RequireChecks: reqChecks,
			AllowSkipped:  allowSkipped,
			NoWatch:       noWatch,
			Clock:         clock,
		})
		if wErr != nil {
			return release.CommitCIOutcome{}, wErr
		}
		detail := ""
		if len(wRes.Failures) > 0 {
			names := make([]string, 0, len(wRes.Failures))
			for _, f := range wRes.Failures {
				names = append(names, f.Name)
			}
			detail = strings.Join(names, ", ")
		}
		return release.CommitCIOutcome{
			Status: string(wRes.Status),
			Detail: detail,
			Polls:  wRes.Polls,
		}, nil
	}
}

func runPublish(ctx *Context, args []string, deps publishDeps) error {
	parsed, err := parsePublishArgs(args)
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

	eff, err := config.LoadEffective(repo.Root, config.Overrides{
		TargetRef: prefetchDeliveryTargetRef(repo),
	})
	if err != nil {
		return err
	}
	probeRes, proj, loader, err := probeAndProjectForConfig(repo, eff, false, gitRunner)
	if err != nil {
		return err
	}
	headEff, err := resolveHeadEffectiveConfig(eff, probeRes, loader, prefetchDeliveryTargetRef(repo))
	if err != nil {
		return err
	}
	eff = headEff

	if eff.Repo.MergeMode == "local" && parsed.requireChecks {
		return errcode.New(errcode.ErrInvalidUsage, "flag --require-checks is forbidden when merge_mode is 'local'")
	}

	commitsClient, hasForge, forgeProvider, err := resolveCommitChecksClient(deps, gitRunner, execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef)
	if err != nil {
		return err
	}
	watchFn := buildCommitWatchFn(commitsClient, clock, parsed.timeout, parsed.interval, parsed.allowSkipped, parsed.noWatch)

	bg := context.Background()

	// Determine Support Maintenance Line mode vs Trunk Release mode.
	supportTarget := parsed.target
	if supportTarget == "" {
		if _, _, _, isSup := release.ParseSupportBranch(probeRes.Branch); isSup {
			supportTarget = probeRes.Branch
		} else if meta, ok := readDeliveryMetaForBranch(repo.CommonDir, probeRes.Branch); ok {
			if _, _, _, isSup := release.ParseSupportBranch(meta.TargetRef); isSup {
				supportTarget = meta.TargetRef
			}
		}
	}

	if supportTarget != "" {
		return runPublishSupport(ctx, bg, repo, eff, probeRes, supportTarget, parsed, hasForge, forgeProvider, gitRunner, watchFn)
	}

	// Trunk release mode: must be on a release/* branch.
	branchVer, isRel := release.ParseReleaseBranch(probeRes.Branch)
	if !isRel {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("mdf publish requires a release/* branch or --target support/<M.m> (current branch: %q)", probeRes.Branch))
	}
	bareVer := branchVer
	if parsed.version != "" && parsed.version != branchVer {
		return errcode.New(release.ErrReleaseInvalid, fmt.Sprintf("requested version %s does not match release branch %s", parsed.version, probeRes.Branch))
	}

	slug := deriveDeliverySlug(probeRes.Branch)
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

	// Already published on exact commit R -> fall through to release.Publish for idempotent already_published check!
	alreadyLockedAtHead := plan.Release != nil && plan.Release.PublishedCommit != "" && plan.Release.PublishedCommit == probeRes.HeadOID
	if !alreadyLockedAtHead && plan.BlockReason == "release_manual_unconfirmed" {
		items := ""
		followup := "mdf verify --release --confirm-manual"
		if plan.Release != nil {
			items = strings.Join(plan.Release.ManualItems, ", ")
			if plan.Release.ManualFollowupCommand != "" {
				followup = plan.Release.ManualFollowupCommand
			}
		}
		return errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("release candidate %s has unconfirmed manual items (%s); review them and run '%s' before publishing", probeRes.HeadOID, items, followup))
	}
	if !alreadyLockedAtHead && plan.NextStage != route.StagePublish {
		return errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("release candidate %s blocked at stage %q (%s) before publish", probeRes.HeadOID, plan.NextStage, plan.BlockReason))
	}

	pubRes, err := release.Publish(bg, release.PublishOptions{
		RepoRoot:      repo.Root,
		CommonDir:     repo.CommonDir,
		Branch:        probeRes.Branch,
		TargetRef:     eff.TargetRef,
		Slug:          slug,
		Version:       bareVer,
		TargetCommit:  probeRes.HeadOID,
		MergeMode:     eff.Repo.MergeMode,
		Remote:        "origin",
		RequireChecks: parsed.requireChecks,
		HasForge:      hasForge,
		RepoSlug:      parsed.repoSlug,
		ForgeProvider: forgeProvider,
		DryRun:        parsed.dryRun,
		PersistMeta:   true,
		Runner:        gitRunner,
		WatchChecks:   watchFn,
	})
	if err != nil {
		return err
	}
	return writeEnvelopeJSON(ctx.Stdout, "publish", pubRes, plan.Warnings)
}

func runPublishSupport(
	ctx *Context,
	bg context.Context,
	repo gitprobe.RepoInfo,
	eff config.EffectiveConfig,
	probeRes gitprobe.ProbeResult,
	supportTarget string,
	parsed publishCLIArgs,
	hasForge bool,
	forgeProvider string,
	gitRunner gitprobe.GitRunner,
	watchFn func(context.Context, string, bool) (release.CommitCIOutcome, error),
) error {
	if parsed.sudo != "" {
		return errcode.New(errcode.ErrInvalidUsage, "flag --sudo is not supported for maintenance line publish (--target support/<M.m>)")
	}
	if parsed.version == "" {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("mdf publish --target %s requires an explicit <ver> argument", supportTarget))
	}
	supMaj, supMin, line, ok := release.ParseSupportBranch(supportTarget)
	if !ok {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid support target %q", supportTarget))
	}
	sv, ok := release.ParseStrictSemVer(parsed.version)
	if !ok || sv.Prerelease != "" || sv.Major != supMaj || sv.Minor != supMin {
		return errcode.New(release.ErrReleaseInvalid, fmt.Sprintf("version %s does not belong to stable maintenance line %s", parsed.version, supportTarget))
	}

	// Resolve maintenance line commit M = refs/heads/support/<M.m>.
	mRes, err := gitRunner.Run(repo.Root, nil, "--no-optional-locks", "rev-parse", "--verify", "--quiet", "refs/heads/"+supportTarget+"^{commit}")
	if err != nil {
		return err
	}
	mOID := strings.TrimSpace(string(mRes.Stdout))
	if mRes.ExitCode != 0 || !forge.IsValidSHA40(mOID) {
		return errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("maintenance branch %q not found locally", supportTarget))
	}

	// If invoked from a delivery patch branch (not support/<M.m> itself), verify patch is merged into M first!
	if probeRes.Branch != supportTarget && !probeRes.Detached && !probeRes.Unborn && forge.IsValidSHA40(probeRes.HeadOID) {
		anc, aErr := release.IsAncestor(gitRunner, repo.Root, probeRes.HeadOID, mOID)
		if aErr != nil {
			return aErr
		}
		if !anc {
			return errcode.New(errcode.ErrNotMerged, fmt.Sprintf("current branch %q (%s) is not merged into %s (%s); merge into %s before publishing", probeRes.Branch, probeRes.HeadOID, supportTarget, mOID, supportTarget))
		}
	}

	// Pre-inspect target tag on exact M: idempotent retry returns already_published without rewriting,
	// while lightweight / wrong-commit / wrong-body tags fail ERR_RELEASE_TAG_CONFLICT immediately.
	insp, err := release.InspectRemoteAndLocalTag(
		gitRunner, repo.Root, "origin", sv.Canonical, mOID,
		release.DefaultTagMessage(sv.Bare), eff.Repo.MergeMode == "pr", parsed.dryRun,
	)
	if err != nil {
		return err
	}

	if !insp.AlreadyPublished {
		// Verify version strictly advances over reachable tags (and no forked/dropped tag),
		// skipping only when a matching local annotated tag on exact M is awaiting push/dry-run.
		if !insp.LocalExists {
			if _, err := release.ResolveLastTag(release.ResolveLastTagOptions{
				RepoDir:   repo.Root,
				TargetRef: supportTarget,
				Cutpoint:  mOID,
				Version:   parsed.version,
				Runner:    gitRunner,
			}); err != nil {
				return err
			}
		}

		// Explicitly verify M: CHANGELOG/release-notes + M^{tree} check.ModeFull + verify.CheckCache(Release: true) + manual confirmation.
		if err := verifySupportCommitM(repo, eff, probeRes, supportTarget, line, mOID, gitRunner); err != nil {
			return err
		}
	}

	pubRes, err := release.Publish(bg, release.PublishOptions{
		RepoRoot:      repo.Root,
		CommonDir:     repo.CommonDir,
		Branch:        supportTarget,
		TargetRef:     supportTarget,
		Version:       parsed.version,
		TargetCommit:  mOID,
		MergeMode:     eff.Repo.MergeMode,
		Remote:        "origin",
		RequireChecks: parsed.requireChecks,
		HasForge:      hasForge,
		RepoSlug:      parsed.repoSlug,
		ForgeProvider: forgeProvider,
		DryRun:        parsed.dryRun,
		PersistMeta:   false,
		Runner:        gitRunner,
		WatchChecks:   watchFn,
	})
	if err != nil {
		return err
	}
	return writeEnvelopeJSON(ctx.Stdout, "publish", pubRes, nil)
}

// verifySupportCommitM verifies M^{tree} deterministically via check.ModeFull, verify.CheckCache(Release: true),
// and exact candidate-bound manual release confirmation under `support-<M.m>` (plus the invoking patch
// branch slug strictly when probeRes.HeadOID == mOID).
func verifySupportCommitM(repo gitprobe.RepoInfo, baseEff config.EffectiveConfig, probeRes gitprobe.ProbeResult, supportBranch, line, mOID string, gitRunner gitprobe.GitRunner) error {
	mTree, err := gitprobe.LoadCommitTree(gitRunner, repo.Root, mOID)
	if err != nil {
		return err
	}
	readMBlob := func(relPath string) ([]byte, error) {
		res, err := gitRunner.Run(repo.Root, nil, "--no-optional-locks", "cat-file", "-p", mOID+":"+relPath)
		if err != nil {
			return nil, err
		}
		if res.ExitCode != 0 {
			return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("read %s at %s failed", relPath, mOID))
		}
		return res.Stdout, nil
	}

	mCfg := baseEff.Repo
	var cfgBytes []byte
	if _, hasCfg := mTree.Get(".mdf/config.yaml"); hasCfg {
		rawCfg, rErr := readMBlob(".mdf/config.yaml")
		if rErr != nil {
			return rErr
		}
		parsedCfg, pErr := config.ParseRepoConfigBytes(rawCfg)
		if pErr != nil {
			return pErr
		}
		mCfg = parsedCfg
		cfgBytes = rawCfg
	}
	mEff := baseEff
	mEff.Repo = mCfg
	mEff.TargetRef = supportBranch

	// 1) check.Run(ModeFull) on M^{tree}.
	chkRep, chkErr := check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     mCfg,
		BaseTree:   mTree,
		TargetTree: mTree,
		ReadBlob:   readMBlob,
	})
	if chkErr != nil {
		return errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("%s (%s) failed full repository check (%d finding(s)): %v", supportBranch, mOID, len(chkRep.Findings), chkErr))
	}

	var fallbackSlugs []string
	if probeRes.Branch != supportBranch && probeRes.HeadOID == mOID && !probeRes.Unborn && !probeRes.Detached {
		if ps := deriveDeliverySlug(probeRes.Branch); ps != "" {
			fallbackSlugs = append(fallbackSlugs, ps)
		}
	}

	// 2) verify.CheckCache(Release: true) for slug support-<M.m> at exact M.
	mProbe := gitprobe.ProbeResult{
		Repo:      repo,
		Branch:    supportBranch,
		HeadOID:   mOID,
		BaseState: gitprobe.BaseResolved,
		BaseOID:   mOID,
		B:         mTree,
		H:         mTree,
		W:         mTree,
		HistoryBlobs: map[string][]byte{
			"B:.mdf/config.yaml": cfgBytes,
			"H:.mdf/config.yaml": cfgBytes,
		},
	}
	cc, vErr := verify.CheckCache(verify.Options{
		Repo:            repo,
		EffectiveConfig: mEff,
		Probe:           mProbe,
		Candidate:       verify.CandidateHead,
		Full:            true,
		Release:         true,
		FallbackSlugs:   fallbackSlugs,
		GitRunner:       gitRunner,
	})
	if vErr != nil {
		return errcode.Wrap(errcode.ErrDeliveryBlocked, fmt.Sprintf("verify cache check failed for %s (%s)", supportBranch, mOID), vErr)
	}
	if !cc.EmptyScope && !cc.AllCached {
		return errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("%s (%s) has unverified modules for release verify (%s); run 'mdf verify --release' on %s before publishing", supportBranch, mOID, strings.Join(cc.MissingModules, ", "), supportBranch))
	}

	// 3) Check candidate-bound manual release items on exact M.
	if mCfg.Verification.Release != nil && len(mCfg.Verification.Release.Manual) > 0 {
		allSlugs := append([]string{deriveDeliverySlug(supportBranch)}, fallbackSlugs...)
		confirmed, _, mErr := verify.CheckReleaseManualInSlugs(repo.CommonDir, allSlugs, mOID, mCfg.Verification.Release.Manual, mTree)
		if mErr != nil {
			return errcode.Wrap(errcode.ErrDeliveryBlocked, fmt.Sprintf("release manual check failed for %s (%s)", supportBranch, mOID), mErr)
		}
		if !confirmed {
			return errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("%s (%s) has unconfirmed release manual items (%s); review them and run 'mdf verify --release --confirm-manual' on %s before publishing", supportBranch, mOID, strings.Join(mCfg.Verification.Release.Manual, ", "), supportBranch))
		}
	}
	return nil
}
