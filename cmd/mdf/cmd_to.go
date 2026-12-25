package main

import (
	"fmt"
	"strings"

	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/worktree"
)

func init() {
	Register(Command{
		Name:    "to",
		Group:   "dev",
		Summary: "定位并复用已有分支/worktree 或常驻 detached deploy worktree",
		Usage:   "mdf to <target>",
		Run:     runTo,
	})
}

func parseToArgs(args []string) (string, error) {
	var pos []string
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for to", arg))
		}
		pos = append(pos, arg)
	}
	if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("to requires exactly 1 <target> argument, got %d", len(pos)))
	}
	return pos[0], nil
}

func runTo(ctx *Context, args []string) error {
	target, err := parseToArgs(args)
	if err != nil {
		return err
	}
	res, err := worktree.To(worktree.ToOptions{
		WorkDir: ctx.WorkDir,
		Target:  target,
	})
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
