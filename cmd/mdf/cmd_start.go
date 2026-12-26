package main

import (
	"fmt"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/release"
	"github.com/no7mks/mdf/internal/worktree"
)

func init() {
	Register(Command{
		Name:    "start",
		Group:   "dev",
		Summary: "从基线创建独立交付分支与同级 worktree（支持 release <ver> 与 --support <M.m>）",
		Usage:   "mdf start <branch> [--from <ref> | --support <M.m>] [--issue <ref>] | mdf start release <ver> [--from <ref>] [--from-commit <ref>]",
		Run:     runStart,
	})
}

type startCLIOpts struct {
	worktree.StartOptions
	supportLine string
}

func parseStartArgs(args []string) (startCLIOpts, error) {
	var (
		opts        startCLIOpts
		seenFrom    bool
		seenIssue   bool
		seenSupport bool
		pos         []string
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--from":
			if seenFrom {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --from")
			}
			if i+1 >= len(args) {
				return opts, errcode.New(errcode.ErrInvalidUsage, "flag --from requires a <ref> argument")
			}
			i++
			opts.FromRef = args[i]
			seenFrom = true
		case strings.HasPrefix(arg, "--from="):
			if seenFrom {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --from")
			}
			opts.FromRef = strings.TrimPrefix(arg, "--from=")
			seenFrom = true
		case arg == "--support":
			if seenSupport {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --support")
			}
			if i+1 >= len(args) {
				return opts, errcode.New(errcode.ErrInvalidUsage, "flag --support requires a <M.m> argument")
			}
			i++
			opts.supportLine = args[i]
			seenSupport = true
		case strings.HasPrefix(arg, "--support="):
			if seenSupport {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --support")
			}
			opts.supportLine = strings.TrimPrefix(arg, "--support=")
			seenSupport = true
		case arg == "--issue":
			if seenIssue {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --issue")
			}
			if i+1 >= len(args) {
				return opts, errcode.New(errcode.ErrInvalidUsage, "flag --issue requires a <ref> argument")
			}
			i++
			opts.IssueRef = args[i]
			seenIssue = true
		case strings.HasPrefix(arg, "--issue="):
			if seenIssue {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --issue")
			}
			opts.IssueRef = strings.TrimPrefix(arg, "--issue=")
			seenIssue = true
		case strings.HasPrefix(arg, "-"):
			return opts, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for start", arg))
		default:
			pos = append(pos, arg)
		}
	}
	if len(pos) != 1 {
		return opts, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("start requires exactly 1 <branch> argument, got %d", len(pos)))
	}
	if seenFrom && seenSupport {
		return opts, errcode.New(errcode.ErrInvalidUsage, "flags --from and --support cannot be used together")
	}
	if seenFrom {
		if err := config.ValidateTargetRef(opts.FromRef); err != nil {
			return opts, err
		}
	}
	if seenSupport {
		_, _, normLine, ok := release.ParseSupportLine(opts.supportLine)
		if !ok {
			return opts, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --support line %q (expected <major>.<minor>)", opts.supportLine))
		}
		opts.supportLine = normLine
	}
	if seenIssue && strings.TrimSpace(opts.IssueRef) == "" {
		return opts, errcode.New(errcode.ErrInvalidUsage, "flag --issue must not be empty")
	}
	opts.Branch = pos[0]
	return opts, nil
}

func runStart(ctx *Context, args []string) error {
	// Dispatch ONLY release <ver> / release/<ver> here; never intercept normal --from (origin/)support/*.
	if len(args) > 0 && (args[0] == "release" || release.IsReleaseBranch(args[0])) {
		return runStartRelease(ctx, args)
	}
	parsed, err := parseStartArgs(args)
	if err != nil {
		return err
	}
	opts := parsed.StartOptions
	opts.WorkDir = ctx.WorkDir

	var warnings []string
	if parsed.supportLine != "" {
		gitRunner := gitprobe.ExecGitRunner{}
		workDir, err := resolveWorkDir(ctx)
		if err != nil {
			return err
		}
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
		// 3) Only after ALL preflights succeed: align/create support/<M.m>, then start worktree!
		if _, err := release.EnsureSupportLine(supOpts, supPlan); err != nil {
			return err
		}
		opts.FromRef = supPlan.Branch
	}

	res, err := worktree.Start(opts)
	if err != nil {
		return err
	}
	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "start",
		OK:            true,
		Data:          res,
		Warnings:      warnings,
	}
	if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}
