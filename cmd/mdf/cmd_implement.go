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
		Name:    "implement",
		Group:   "dev",
		Summary: "只读输出受波及模块命令与 TDD 开发被动 dispatch_hint",
		Usage:   "mdf implement [--against <ref>] [--model <hint>] [<path>...]",
		Run:     runImplement,
	})
}

func parseImplementArgs(args []string) (worktree.ImplementOptions, error) {
	var (
		opts        worktree.ImplementOptions
		seenAgainst bool
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--against":
			if seenAgainst {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --against")
			}
			if i+1 >= len(args) {
				return opts, errcode.New(errcode.ErrInvalidUsage, "flag --against requires a <ref> argument")
			}
			i++
			opts.AgainstRef = args[i]
			seenAgainst = true
		case strings.HasPrefix(arg, "--against="):
			if seenAgainst {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --against")
			}
			opts.AgainstRef = strings.TrimPrefix(arg, "--against=")
			seenAgainst = true
		case arg == "--model":
			if opts.ModelSet {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --model")
			}
			if i+1 >= len(args) {
				return opts, errcode.New(errcode.ErrInvalidUsage, "flag --model requires a <hint> argument")
			}
			i++
			opts.ModelHint = args[i]
			opts.ModelSet = true
		case strings.HasPrefix(arg, "--model="):
			if opts.ModelSet {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --model")
			}
			opts.ModelHint = strings.TrimPrefix(arg, "--model=")
			opts.ModelSet = true
		case strings.HasPrefix(arg, "-"):
			return opts, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for implement", arg))
		default:
			opts.Paths = append(opts.Paths, arg)
		}
	}
	if opts.ModelSet && strings.TrimSpace(opts.ModelHint) == "" {
		return opts, errcode.New(errcode.ErrInvalidUsage, "flag --model must not be blank")
	}
	if seenAgainst {
		if err := config.ValidateTargetRef(opts.AgainstRef); err != nil {
			return opts, err
		}
	}
	return opts, nil
}

func runImplement(ctx *Context, args []string) error {
	opts, err := parseImplementArgs(args)
	if err != nil {
		return err
	}
	opts.WorkDir = ctx.WorkDir
	res, hint, err := worktree.PrepareImplement(opts)
	if err != nil {
		return err
	}
	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "implement",
		OK:            true,
		Data:          res,
		DispatchHint:  hint,
	}
	if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}
