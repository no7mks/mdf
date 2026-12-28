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
		Name:    "design",
		Group:   "dev",
		Summary: "只读输出设计/设计审查/定稿 PRP 映射的被动 dispatch_hint",
		Usage:   "mdf design [--review] [--final <ref>] [--against <ref>] [--model <hint>] [<path>...]",
		Run:     runDesign,
	})
}

func parseDesignArgs(args []string) (worktree.DesignOptions, error) {
	var (
		opts        worktree.DesignOptions
		seenReview  bool
		seenAgainst bool
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--review":
			if seenReview {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --review")
			}
			opts.Review = true
			seenReview = true
		case arg == "--final":
			if opts.FinalSet {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --final")
			}
			if i+1 >= len(args) {
				return opts, errcode.New(errcode.ErrInvalidUsage, "flag --final requires a <ref> argument")
			}
			i++
			opts.FinalRef = args[i]
			opts.FinalSet = true
		case strings.HasPrefix(arg, "--final="):
			if opts.FinalSet {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --final")
			}
			opts.FinalRef = strings.TrimPrefix(arg, "--final=")
			opts.FinalSet = true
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
			return opts, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for design", arg))
		default:
			opts.Paths = append(opts.Paths, arg)
		}
	}
	if opts.FinalSet && strings.TrimSpace(opts.FinalRef) == "" {
		return opts, errcode.New(errcode.ErrInvalidUsage, "flag --final must not be blank")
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

func runDesign(ctx *Context, args []string) error {
	opts, err := parseDesignArgs(args)
	if err != nil {
		return err
	}
	opts.WorkDir = ctx.WorkDir
	res, hint, err := worktree.PrepareDesign(opts)
	if err != nil {
		return err
	}
	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "design",
		OK:            true,
		Data:          res,
		DispatchHint:  hint,
		Warnings:      res.Warnings,
	}
	if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}
