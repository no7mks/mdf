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
		Name:    "to",
		Group:   "dev",
		Summary: "定位并复用已有分支/worktree、切换交付目标线或进入常驻 detached deploy worktree",
		Usage:   "mdf to [<target>] [--target <branch>]",
		Run:     runTo,
	})
}

func parseToArgs(args []string) (worktree.ToOptions, error) {
	var (
		opts       worktree.ToOptions
		seenTarget bool
		pos        []string
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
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
		case strings.HasPrefix(arg, "-"):
			return opts, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for to", arg))
		default:
			pos = append(pos, arg)
		}
	}
	if seenTarget {
		if err := config.ValidateBareBranchName(opts.TargetRef); err != nil {
			return opts, err
		}
		if len(pos) > 1 {
			return opts, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("to accepts at most 1 <target> argument with --target, got %d", len(pos)))
		}
		if len(pos) == 1 {
			if strings.TrimSpace(pos[0]) == "" {
				return opts, errcode.New(errcode.ErrInvalidUsage, "to <target> must not be empty")
			}
			opts.Target = pos[0]
		}
		return opts, nil
	}
	if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
		return opts, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("to requires exactly 1 <target> argument, got %d", len(pos)))
	}
	opts.Target = pos[0]
	return opts, nil
}

func runTo(ctx *Context, args []string) error {
	opts, err := parseToArgs(args)
	if err != nil {
		return err
	}
	opts.WorkDir = ctx.WorkDir
	res, err := worktree.To(opts)
	if err != nil {
		return err
	}
	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "to",
		OK:            true,
		Data:          res,
	}
	if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}
