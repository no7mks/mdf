package main

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/check"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/forge/github"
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
			pos = append(pos, raw)
			continue
		}
		name, inline, hasInline := raw, "", false
		if eq := strings.IndexByte(raw, '='); eq >= 0 {
			name = raw[:eq]
			inline = raw[eq+1:]
			hasInline = true
		}
		switch name {
		case "--target":
			if err := markOnce(name); err != nil {
				return out, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return out, err
			}
			if _, _, _, ok := release.ParseSupportBranch(val); !ok {
				return out, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --target %q (expected support/<major>.<minor>)", val))
			}
			out.target = val
		case "--repo":
			if err := markOnce(name); err != nil {
				return out, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return out, err
			}
			ref, err := forge.ValidateRepoSlug(val)
			if err != nil {
				return out, err
			}
			out.repoSlug = val
			out.repoRef = ref
		case "--timeout":
			if err := markOnce(name); err != nil {
				return out, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return out, err
			}
			d, err := time.ParseDuration(val)
			if err != nil || d <= 0 {
				return out, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --timeout %q", val))
			}
			out.timeout = d
		case "--interval":
			if err := markOnce(name); err != nil {
				return out, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return out, err
			}
			d, err := time.ParseDuration(val)
			if err != nil || d <= 0 {
				return out, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --interval %q", val))
			}
			out.interval = d
		case "--sudo":
			if err := markOnce(name); err != nil {
				return out, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return out, err
			}
			if strings.TrimSpace(val) == "" {
				return out, errcode.New(errcode.ErrInvalidUsage, "flag --sudo requires a non-empty reason")
			}
			out.sudo = strings.TrimSpace(val)
		case "--no-watch":
			if hasInline {
				return out, errcode.New(errcode.ErrInvalidUsage, "flag --no-watch does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return out, err
			}
			out.noWatch = true
		case "--require-checks":
			if hasInline {
				return out, errcode.New(errcode.ErrInvalidUsage, "flag --require-checks does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return out, err
			}
			out.requireChecks = true
		case "--allow-skipped":
			if hasInline {
				return out, errcode.New(errcode.ErrInvalidUsage, "flag --allow-skipped does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return out, err
			}
			out.allowSkipped = true
		case "--dry-run":
			if hasInline {
				return out, errcode.New(errcode.ErrInvalidUsage, "flag --dry-run does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return out, err
			}
			out.dryRun = true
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

func resolveCommitChecksClient(deps publishDeps, gitRunner gitprobe.GitRunner, execRunner forge.ExecRunner, repoRoot, workDir, repoSlug string, repoRef forge.RepoRef) (forge.CommitChecksClient, bool) {
	if deps.CommitsClient != nil {
		return deps.CommitsClient, true
	}
	if repoSlug != "" {
		return &github.Client{Repo: repoRef, Runner: execRunner, WorkDir: workDir}, true
	}
	res, err := gitRunner.Run(repoRoot, nil, "--no-optional-locks", "config", "--get", "remote.origin.url")
	if err != nil || res.ExitCode != 0 {
		return nil, false
	}
	parsedRef, ok := forge.ParseGitHubRemote(string(res.Stdout))
	if !ok {
		return nil, false
	}
	return &github.Client{Repo: parsedRef, Runner: execRunner, WorkDir: workDir}, true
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

	commitsClient, hasForge := resolveCommitChecksClient(deps, gitRunner, execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef)
	var watchFn func(context.Context, string, bool) (release.CommitCIOutcome, error)
	if commitsClient != nil {
		watchFn = func(c context.Context, commitSHA string, reqChecks bool) (release.CommitCIOutcome, error) {
			wRes, wErr := pr.WatchCommitChecks(c, commitsClient, pr.CommitWatchOptions{
				CommitSHA:     commitSHA,
				Timeout:       parsed.timeout,
				InitialDelay:  parsed.interval,
				RequireChecks: reqChecks,
				AllowSkipped:  parsed.allowSkipped,
				NoWatch:       parsed.noWatch,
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
		return runPublishSupport(ctx, bg, repo, eff, probeRes, supportTarget, parsed, hasForge, gitRunner, watchFn)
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
	gitRunner gitprobe.GitRunner,
	watchFn func(context.Context, string, bool) (release.CommitCIOutcome, error),
) error {
	if parsed.version == "" {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("mdf publish --target %s requires an explicit <ver> argument", supportTarget))
	}
	_, _, line, ok := release.ParseSupportBranch(supportTarget)
	if !ok {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid support target %q", supportTarget))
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

	// Verify version belongs to support/<M.m> and strictly advances over reachable tags (and no forked/dropped tag).
	if _, err := release.ResolveLastTag(release.ResolveLastTagOptions{
		RepoDir:   repo.Root,
		TargetRef: supportTarget,
		Cutpoint:  mOID,
		Version:   parsed.version,
		Runner:    gitRunner,
	}); err != nil {
		return err
	}

	// Explicitly verify M: CHANGELOG/release-notes + M^{tree} check.ModeFull + verify.CheckCache(Full: true) for support-<M.m>.
	if err := verifySupportCommitM(repo, eff, supportTarget, line, mOID, gitRunner); err != nil {
		return err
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

// verifySupportCommitM verifies M^{tree} deterministically via check.ModeFull and verify.CheckCache(Full: true)
// under the maintenance line slug `support-<M.m>`, ensuring M is fully verified before tagging.
func verifySupportCommitM(repo gitprobe.RepoInfo, baseEff config.EffectiveConfig, supportBranch, line, mOID string, gitRunner gitprobe.GitRunner) error {
	mTree, err := loadCommitTreeView(gitRunner, repo.Root, mOID)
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

	// 2) verify.CheckCache(Full: true) for slug support-<M.m> at M.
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
		GitRunner:       gitRunner,
	})
	if vErr != nil {
		return errcode.Wrap(errcode.ErrDeliveryBlocked, fmt.Sprintf("verify cache check failed for %s (%s)", supportBranch, mOID), vErr)
	}
	if !cc.EmptyScope && !cc.AllCached {
		return errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("%s (%s) has unverified modules for full verify (%s); run 'mdf verify --full' on %s before publishing", supportBranch, mOID, strings.Join(cc.MissingModules, ", "), supportBranch))
	}
	return nil
}

func loadCommitTreeView(gitRunner gitprobe.GitRunner, repoRoot, commitOID string) (gitprobe.TreeView, error) {
	res, err := gitRunner.Run(repoRoot, nil, "--no-optional-locks", "ls-tree", "-r", "-z", commitOID)
	if err != nil {
		return gitprobe.TreeView{}, err
	}
	if res.ExitCode != 0 {
		return gitprobe.TreeView{}, errcode.New(errcode.ErrInternal, fmt.Sprintf("git ls-tree %s failed: %s", commitOID, strings.TrimSpace(string(res.Stderr))))
	}
	entries := make(map[string]gitprobe.TreeEntry)
	for _, rec := range bytes.Split(res.Stdout, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		tab := bytes.IndexByte(rec, '\t')
		if tab <= 0 {
			continue
		}
		metaFields := strings.Fields(string(rec[:tab]))
		if len(metaFields) < 3 {
			continue
		}
		p := string(rec[tab+1:])
		entries[p] = gitprobe.TreeEntry{
			Mode: metaFields[0],
			OID:  metaFields[2],
		}
	}
	return gitprobe.NewTreeView(entries), nil
}
