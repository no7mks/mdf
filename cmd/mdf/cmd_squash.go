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
		Name:    "squash",
		Group:   "dev",
		Summary: "无 rebase 整理当前交付分支的安全线性尾段提交并保证 tree 一致",
		Usage:   "mdf squash [--dry-run] [--against <ref>] [--base <ref>] [-m | --message <msg>]",
		Run:     runSquash,
	})
}

func parseSquashArgs(args []string) (worktree.SquashOptions, error) {
	var (
		opts        worktree.SquashOptions
		seenDryRun  bool
		seenAgainst bool
		seenBase    bool
		seenMsg     bool
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--dry-run":
			if seenDryRun {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --dry-run")
			}
			opts.DryRun = true
			seenDryRun = true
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
		case arg == "--base":
			if seenBase {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --base")
			}
			if i+1 >= len(args) {
				return opts, errcode.New(errcode.ErrInvalidUsage, "flag --base requires a <ref> argument")
			}
			i++
			opts.BaseRef = args[i]
			seenBase = true
		case strings.HasPrefix(arg, "--base="):
			if seenBase {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --base")
			}
			opts.BaseRef = strings.TrimPrefix(arg, "--base=")
			seenBase = true
		case arg == "-m" || arg == "--message":
			if seenMsg {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag -m/--message")
			}
			if i+1 >= len(args) {
				return opts, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag %s requires a <msg> argument", arg))
			}
			i++
			opts.Message = args[i]
			seenMsg = true
		case strings.HasPrefix(arg, "-m="):
			if seenMsg {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag -m/--message")
			}
			opts.Message = strings.TrimPrefix(arg, "-m=")
			seenMsg = true
		case strings.HasPrefix(arg, "--message="):
			if seenMsg {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag -m/--message")
			}
			opts.Message = strings.TrimPrefix(arg, "--message=")
			seenMsg = true
		case strings.HasPrefix(arg, "-"):
			return opts, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for squash", arg))
		default:
			return opts, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unexpected positional argument %q for squash", arg))
		}
	}
	if seenAgainst {
		if err := config.ValidateTargetRef(opts.AgainstRef); err != nil {
			return opts, err
		}
	}
	if seenBase {
		if err := config.ValidateTargetRef(opts.BaseRef); err != nil {
			return opts, err
		}
	}
	if seenMsg && strings.TrimSpace(opts.Message) == "" {
		return opts, errcode.New(errcode.ErrInvalidUsage, "flag -m/--message must not be blank")
	}
	return opts, nil
}

func runSquash(ctx *Context, args []string) error {
	opts, err := parseSquashArgs(args)
	if err != nil {
		return err
	}
	opts.WorkDir = ctx.WorkDir
	res, err := worktree.Squash(opts)
	if err != nil {
		return err
	}
	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "squash",
		OK:            true,
		Data:          res,
	}
	if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}
