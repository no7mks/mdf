package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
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
		Summary: "从基线创建独立交付分支与同级 worktree（支持单号直启 start <#id> 或 --issue 绑定）",
		Usage:   "mdf start <branch> [--from <ref>] [--issue <ref>] [--partial] [--require-test <mod>:<test>]... [--repo <o/r>] | mdf start <#id> [<branch>] [--from <ref>] [--partial] [--require-test <mod>:<test>]... [--repo <o/r>]",
		Run: func(ctx *Context, args []string) error {
			return runStartWithDeps(ctx, args, deps)
		},
	}
}

type startCLIArgs struct {
	startOpts    worktree.StartOptions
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
		out       startCLIArgs
		seenFrom  bool
		seenIssue bool
		seenPart  bool
		seenRepo  bool
		pos       []string
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--from":
			if seenFrom {
				return out, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --from")
			}
			if i+1 >= len(args) {
				return out, errcode.New(errcode.ErrInvalidUsage, "flag --from requires a <ref> argument")
			}
			i++
			out.startOpts.FromRef = args[i]
			seenFrom = true
		case strings.HasPrefix(arg, "--from="):
			if seenFrom {
				return out, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --from")
			}
			out.startOpts.FromRef = strings.TrimPrefix(arg, "--from=")
			seenFrom = true
		case arg == "--issue":
			if seenIssue {
				return out, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --issue")
			}
			if i+1 >= len(args) {
				return out, errcode.New(errcode.ErrInvalidUsage, "flag --issue requires a <ref> argument")
			}
			i++
			out.startOpts.IssueRef = args[i]
			seenIssue = true
		case strings.HasPrefix(arg, "--issue="):
			if seenIssue {
				return out, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --issue")
			}
			out.startOpts.IssueRef = strings.TrimPrefix(arg, "--issue=")
			seenIssue = true
		case arg == "--partial":
			if seenPart {
				return out, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --partial")
			}
			out.partial = true
			seenPart = true
		case arg == "--require-test" || strings.HasPrefix(arg, "--require-test="):
			var val string
			if arg == "--require-test" {
				if i+1 >= len(args) {
					return out, errcode.New(errcode.ErrInvalidUsage, "flag --require-test requires a <module>:<test> argument")
				}
				i++
				val = args[i]
			} else {
				val = strings.TrimPrefix(arg, "--require-test=")
			}
			sp, err := workitem.ParseSingleRegressionSpec(val)
			if err != nil {
				return out, err
			}
			out.requireTests = append(out.requireTests, sp)
		case arg == "--repo" || strings.HasPrefix(arg, "--repo="):
			if seenRepo {
				return out, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --repo")
			}
			var val string
			if arg == "--repo" {
				if i+1 >= len(args) {
					return out, errcode.New(errcode.ErrInvalidUsage, "flag --repo requires an <owner>/<repo> argument")
				}
				i++
				val = args[i]
			} else {
				val = strings.TrimPrefix(arg, "--repo=")
			}
			ref, err := forge.ValidateRepoSlug(val)
			if err != nil {
				return out, err
			}
			out.repoSlug = val
			out.repoRef = ref
			seenRepo = true
		case strings.HasPrefix(arg, "-"):
			return out, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for start", arg))
		default:
			pos = append(pos, arg)
		}
	}

	if seenFrom {
		if err := config.ValidateTargetRef(out.startOpts.FromRef); err != nil {
			return out, err
		}
	}
	if seenIssue {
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

	// Preserve 'release' token strictly untouched for Step 5B; only #<id> triggers direct work item start.
	if strings.HasPrefix(pos[0], "#") {
		if seenIssue {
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
		return prep, err
	}
	if _, err := config.LoadEffective(repo.Root, config.Overrides{}); err != nil {
		return prep, err
	}

	client, _, hasForge, err := resolveWorkItemClient(deps, gitRunner, execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef)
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
	if deps.Git != nil {
		opts.Runner = deps.Git
	}

	res, err := worktree.Start(opts)
	if err != nil {
		return err
	}

	warnings := append([]string(nil), prep.warnings...)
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
