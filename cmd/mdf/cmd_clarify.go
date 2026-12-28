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
		Name:    "clarify",
		Group:   "dev",
		Summary: "只读输出需求压测/澄清被动 dispatch_hint（优先委托 grilling）",
		Usage:   "mdf clarify [--against <ref>] [--model <hint>] <topic...>",
		Run:     runClarify,
	})
}

func parseClarifyArgs(args []string) (worktree.ClarifyOptions, error) {
	var (
		opts        worktree.ClarifyOptions
		seenAgainst bool
		topicParts  []string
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
			opts.AgainstSet = true
			seenAgainst = true
		case strings.HasPrefix(arg, "--against="):
			if seenAgainst {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --against")
			}
			opts.AgainstRef = strings.TrimPrefix(arg, "--against=")
			opts.AgainstSet = true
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
			return opts, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for clarify", arg))
		default:
			topicParts = append(topicParts, arg)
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
	opts.Topic = strings.TrimSpace(strings.Join(topicParts, " "))
	if opts.Topic == "" {
		return opts, errcode.New(errcode.ErrInvalidUsage, "clarify requires a non-empty <topic>")
	}
	return opts, nil
}

func runClarify(ctx *Context, args []string) error {
	opts, err := parseClarifyArgs(args)
	if err != nil {
		return err
	}
	opts.WorkDir = ctx.WorkDir
	res, hint, err := worktree.PrepareClarify(opts)
	if err != nil {
		return err
	}
	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "clarify",
		OK:            true,
		Data:          res,
		DispatchHint:  hint,
	}
	if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}
