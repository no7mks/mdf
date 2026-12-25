package main

import (
	"fmt"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/worktree"
)

func init() {
	Register(Command{
		Name:    "start",
		Group:   "dev",
		Summary: "从基线创建独立交付分支与同级 worktree",
		Usage:   "mdf start <branch> [--from <ref>] [--target <branch>] [--issue <ref>]",
		Run:     runStart,
	})
}

func parseStartArgs(args []string) (worktree.StartOptions, error) {
	var (
		opts       worktree.StartOptions
		seenFrom   bool
		seenTarget bool
		seenIssue  bool
		pos        []string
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
		case arg == "--target":
			if seenTarget {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --target")
			}
			if i+1 >= len(args) {
				return opts, errcode.New(errcode.ErrInvalidUsage, "flag --target requires a <branch> argument")
			}
			i++
			opts.TargetRef = args[i]
			seenTarget = true
		case strings.HasPrefix(arg, "--target="):
			if seenTarget {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --target")
			}
			opts.TargetRef = strings.TrimPrefix(arg, "--target=")
			seenTarget = true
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
	if seenFrom {
		if err := config.ValidateTargetRef(opts.FromRef); err != nil {
			return opts, err
		}
	}
	if seenTarget {
		if err := config.ValidateBareBranchName(opts.TargetRef); err != nil {
			return opts, err
		}
	}
	if seenIssue && strings.TrimSpace(opts.IssueRef) == "" {
		return opts, errcode.New(errcode.ErrInvalidUsage, "flag --issue must not be empty")
	}
	opts.Branch = pos[0]
	return opts, nil
}

func runStart(ctx *Context, args []string) error {
	opts, err := parseStartArgs(args)
	if err != nil {
		return err
	}
	opts.WorkDir = ctx.WorkDir
	res, err := worktree.Start(opts)
	if err != nil {
		return err
	}
	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "start",
		OK:            true,
		Data:          res,
	}
	if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}
