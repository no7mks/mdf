package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/no7mks/mdf/internal/errcode"
)

func init() {
	Register(Command{
		Name:    "help",
		Group:   "core",
		Summary: "显示命令目录或单个命令用法",
		Usage:   "mdf help [command]",
		Run:     runHelp,
	})
}

func runHelp(ctx *Context, args []string) error {
	if len(args) > 1 {
		return errcode.New(
			errcode.ErrInvalidUsage,
			fmt.Sprintf("help accepts at most 1 argument, got %d", len(args)),
		)
	}
	if len(args) == 1 {
		cmd, ok := ctx.Registry.Lookup(args[0])
		if !ok || cmd.Hidden {
			return errcode.New(
				errcode.ErrInvalidUsage,
				fmt.Sprintf("unknown help topic %q", args[0]),
			)
		}
		out := fmt.Sprintf("Command: %s\nUsage: %s\nSummary: %s\n", cmd.Name, cmd.Usage, cmd.Summary)
		if _, err := io.WriteString(ctx.Stdout, out); err != nil {
			return errcode.Wrap(errcode.ErrInternal, "write help output", err)
		}
		return nil
	}

	var b strings.Builder
	b.WriteString("MDF v4 (Go Core)\n\nUsage:\n  mdf <command> [args...]\n\nCommands:\n")
	lastGroup := ""
	for _, cmd := range ctx.Registry.List() {
		if cmd.Group != lastGroup {
			fmt.Fprintf(&b, "\n[%s]\n", cmd.Group)
			lastGroup = cmd.Group
		}
		fmt.Fprintf(&b, "  %-12s %s\n", cmd.Name, cmd.Summary)
	}
	b.WriteString("\nRun 'mdf help <command>' for details.\n")

	if _, err := io.WriteString(ctx.Stdout, b.String()); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write help output", err)
	}
	return nil
}
