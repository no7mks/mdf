package main

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/release"
	"github.com/no7mks/mdf/internal/workitem"
	"github.com/no7mks/mdf/internal/worktree"
)

func init() {
	Register(newStartCommand(workItemDeps{
		Runner: forge.OSExecRunner{},
		Git:    gitprobe.ExecGitRunner{},
		Now:    time.Now,
	}))
}

func newStartCommand(deps workItemDeps) Command {
	return Command{
		Name:    "start",
		Group:   "dev",
		Summary: "从基线创建独立交付分支与同级 worktree（支持单号直启 start <#id>、release <ver> 与 --support <M.m>）",
		Usage:   "mdf start <branch> [--from <ref> | --support <M.m>] [--issue <ref>] [--partial] [--require-test <mod>:<test>]... [--repo <o/r>] | mdf start <#id> [<branch>] [--from <ref> | --support <M.m>] [--partial] [--require-test <mod>:<test>]... [--repo <o/r>] | mdf start release <ver> [--from <ref>] [--from-commit <ref>]",
		Run: func(ctx *Context, args []string) error {
			return runStartWithDeps(ctx, args, deps)
		},
	}
}

var startShortCodeRe = regexp.MustCompile(`^(?:JOT|PRP|BUG)-[A-Z0-9]{2,16}$`)

type startCLIArgs struct {
	startOpts    worktree.StartOptions
	supportLine  string
	directItemID string
	partial      bool
	requireTests []workitem.RegressionSpec
	repoSlug     string
	repoRef      forge.RepoRef
}

func parseStartArgs(args []string) (worktree.StartOptions, error) {
	parsed, err := parseStartCLIArgs(args)
	if err != nil {
		return worktree.StartOptions{}, err
	}
	return parsed.startOpts, nil
}

func parseStartCLIArgs(args []string) (startCLIArgs, error) {
	var (
		out startCLIArgs
		pos []string
	)
	fc := newFlagCursor(args)
	for fc.i = 0; fc.i < len(args); fc.i++ {
		raw := args[fc.i]
		if !strings.HasPrefix(raw, "-") {
			pos = append(pos, raw)
			continue
		}
		name, inline, hasInline := splitFlag(raw)
		switch name {
		case "--from":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return out, err
			}
			out.startOpts.FromRef = val
		case "--issue":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return out, err
			}
			out.startOpts.IssueRef = val
		case "--support":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return out, err
			}
			out.supportLine = val
		case "--partial":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return out, err
			}
			out.partial = true
		case "--require-test":
			sp, err := fc.requireTestFlag(inline, hasInline)
			if err != nil {
				return out, err
			}
			out.requireTests = append(out.requireTests, sp)
		case "--repo":
			slug, ref, err := fc.repoFlag(inline, hasInline)
			if err != nil {
				return out, err
			}
			out.repoSlug = slug
			out.repoRef = ref
		default:
			return out, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for start", raw))
		}
	}

	if fc.seen["--from"] && fc.seen["--support"] {
		return out, errcode.New(errcode.ErrInvalidUsage, "flags --from and --support cannot be used together")
	}
	if fc.seen["--from"] {
		if err := config.ValidateTargetRef(out.startOpts.FromRef); err != nil {
			return out, err
		}
	}
	if fc.seen["--support"] {
		_, _, normLine, ok := release.ParseSupportLine(out.supportLine)
		if !ok {
			return out, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --support line %q (expected <major>.<minor>)", out.supportLine))
		}
		out.supportLine = normLine
	}
	if fc.seen["--issue"] {
		if strings.TrimSpace(out.startOpts.IssueRef) == "" {
			return out, errcode.New(errcode.ErrInvalidUsage, "flag --issue must not be empty")
		}
		norm, err := workitem.NormalizeRef(out.startOpts.IssueRef)
		if err != nil {
			return out, err
		}
		out.startOpts.IssueRef = norm
	}

	if len(pos) == 0 {
		return out, errcode.New(errcode.ErrInvalidUsage, "start requires <branch> or <#id> argument")
	}

	// Preserve 'release' token strictly untouched for Step 5B; #<id> or Feishu short code triggers direct work item start.
	if strings.HasPrefix(pos[0], "#") || startShortCodeRe.MatchString(pos[0]) {
		if fc.seen["--issue"] {
			return out, errcode.New(errcode.ErrInvalidUsage, "cannot combine positional <#id> with --issue")
		}
		if len(pos) > 2 {
			return out, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("start <#id> accepts at most 1 optional <branch> argument, got %d", len(pos)-1))
		}
		norm, err := workitem.NormalizeRef(pos[0])
		if err != nil {
			return out, err
		}
		out.directItemID = norm
		out.startOpts.IssueRef = norm
		if len(pos) == 2 {
			out.startOpts.Branch = pos[1]
		}
		return out, nil
	}

	if len(pos) != 1 {
		return out, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("start requires exactly 1 <branch> argument, got %d", len(pos)))
	}
	out.startOpts.Branch = pos[0]
	return out, nil
}

type startWorkItemPrep struct {
	branch   string
	issueRef string
	binding  *workitem.DeliveryBinding
	client   forge.WorkItemClient
	warnings []string
}

// prepareStartWorkItem validates work item readiness before creating any branch or worktree.
// Shared internal hook so Step 5B can reuse --issue binding without duplicating rules.
func prepareStartWorkItem(
	ctx context.Context,
	workDir string,
	deps workItemDeps,
	parsed startCLIArgs,
) (startWorkItemPrep, error) {
	prep := startWorkItemPrep{
		branch:   parsed.startOpts.Branch,
		issueRef: parsed.startOpts.IssueRef,
	}
	if parsed.directItemID == "" && parsed.startOpts.IssueRef == "" {
		if parsed.partial || len(parsed.requireTests) > 0 {
			prep.binding = &workitem.DeliveryBinding{
				Partial:         parsed.partial,
				RegressionSpecs: workitem.MergeRegressionSpecs(parsed.requireTests),
			}
		}
		return prep, nil
	}

	rt, err := openWorkItemContext(workDir, deps)
	if err != nil {
		return prep, err
	}
	repo := rt.repo

	client, _, hasForge, err := resolveWorkItemClient(deps, rt.gitRunner, rt.execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef)
	if err != nil {
		return prep, err
	}

	// State 1: No Forge remote and no explicit --repo.
	if !hasForge {
		if parsed.directItemID != "" {
			return prep, errcode.New(errcode.ErrForgeUnavailable, fmt.Sprintf("mdf start %s requires a GitHub remote.origin.url or --repo <owner/repo>", parsed.directItemID))
		}
		prep.warnings = append(prep.warnings, fmt.Sprintf("no forge remote configured; recorded issue %s offline without remote status sync", prep.issueRef))
		prep.binding = &workitem.DeliveryBinding{
			ItemID:          prep.issueRef,
			Partial:         parsed.partial,
			RegressionSpecs: workitem.MergeRegressionSpecs(parsed.requireTests),
		}
		return prep, nil
	}

	// State 2 / 3: Forge configured -> authoritative remote check before creating worktree.
	item, gErr := client.GetWorkItem(ctx, prep.issueRef)
	if gErr != nil {
		return prep, errcode.Wrap(workitem.ErrWorkItemBlocked, fmt.Sprintf("cannot verify work item %s readiness (dependency state unknown)", prep.issueRef), gErr)
	}
	active := workitem.ListActiveDeliveries(repo.CommonDir)
	if err := workitem.ValidateStartReadiness(item, workitem.StartCheckOptions{
		RequireBug:   false,
		Partial:      parsed.partial,
		ActiveBranch: active[item.ID],
	}); err != nil {
		return prep, err
	}

	if prep.branch == "" {
		pfx := "feat"
		if item.Kind == forge.KindBug {
			pfx = "fix"
		}
		prep.branch = workitem.SuggestBranchName(pfx, item)
	}
	var issueSpecs []workitem.RegressionSpec
	if item.Kind == forge.KindBug {
		parsedSpecs, sErr := workitem.ParseBugRegressionSpecs(item.Body, nil)
		if sErr != nil {
			return prep, sErr
		}
		issueSpecs = parsedSpecs
	}
	prep.issueRef = item.ID
	prep.client = client
	prep.warnings = append(prep.warnings, item.Warnings...)
	prep.binding = &workitem.DeliveryBinding{
		ItemID:          item.ID,
		Kind:            item.Kind,
		Title:           item.Title,
		Partial:         parsed.partial,
		RegressionSpecs: workitem.MergeRegressionSpecs(issueSpecs, parsed.requireTests),
		Degraded:        item.Degraded,
	}
	return prep, nil
}

func runStart(ctx *Context, args []string) error {
	return runStartWithDeps(ctx, args, workItemDeps{
		Runner: forge.OSExecRunner{},
		Git:    gitprobe.ExecGitRunner{},
		Now:    time.Now,
	})
}

func runStartWithDeps(ctx *Context, args []string, deps workItemDeps) error {
	// Dispatch ONLY release <ver> / release/<ver> here; never intercept normal --from (origin/)support/*.
	if len(args) > 0 && (args[0] == "release" || release.IsReleaseBranch(args[0])) {
		return runStartRelease(ctx, args)
	}
	parsed, err := parseStartCLIArgs(args)
	if err != nil {
		return err
	}
	workDir, err := resolveWorkDir(ctx)
	if err != nil {
		return err
	}

	bg := context.Background()
	prep, err := prepareStartWorkItem(bg, workDir, deps, parsed)
	if err != nil {
		return err
	}

	opts := parsed.startOpts
	opts.WorkDir = workDir
	opts.Branch = prep.branch
	opts.IssueRef = prep.issueRef
	gitRunner := deps.Git
	if gitRunner == nil {
		gitRunner = gitprobe.ExecGitRunner{}
	}
	opts.Runner = gitRunner

	warnings := append([]string(nil), prep.warnings...)
	if parsed.supportLine != "" {
		// 1) Read-only branch/worktree/slug conflict preflight (zero writes).
		topo, err := worktree.PreflightStart(workDir, opts.Branch, gitRunner)
		if err != nil {
			return err
		}
		// 2) Read-only support line topology & dirty-tree preflight (zero .git writes).
		supOpts := release.SupportLineOptions{
			RepoDir:   topo.CommonDir,
			CommonDir: topo.CommonDir,
			Line:      parsed.supportLine,
			Remote:    "origin",
			Runner:    gitRunner,
		}
		if topo.CurrentRoot != "" {
			supOpts.RepoDir = topo.CurrentRoot
		} else if topo.MainRoot != "" {
			supOpts.RepoDir = topo.MainRoot
		}
		supPlan, err := release.PlanSupportLine(supOpts)
		if err != nil {
			return err
		}
		if supPlan.RemoteWarning != "" {
			warnings = append(warnings, supPlan.RemoteWarning)
		}
		// 3) Only after ALL preflights (args, workitem, worktree, support line) succeed: align support/<M.m>, then start!
		if _, err := release.EnsureSupportLine(supOpts, supPlan); err != nil {
			return err
		}
		opts.FromRef = supPlan.Branch
	}

	res, err := worktree.Start(opts)
	if err != nil {
		return err
	}

	if prep.binding != nil {
		if wErr := workitem.WriteDeliveryBinding(res.CommonDir, res.Slug, *prep.binding); wErr != nil {
			return wErr
		}
		if prep.client != nil && prep.binding.ItemID != "" {
			warnings = append(warnings, syncWorkItemStatusBestEffort(bg, prep.client, prep.binding.ItemID, forge.StatusInProgress)...)
		}
	}

	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "start",
		OK:            true,
		Data:          res,
		Warnings:      mergeUniqueWarnings(warnings),
	}
	if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}
