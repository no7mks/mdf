package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/no7mks/mdf/internal/errcode"
)

// passthroughExitError lets delegated subcommands (e.g. `__dist exec`) return
// the child process's exact exit code without duplicating stderr error output.
type passthroughExitError struct {
	code int
}

func (e passthroughExitError) Error() string {
	return fmt.Sprintf("exit status %d", e.code)
}

func main() { os.Exit(execute(os.Args[1:], os.Stdout, os.Stderr)) }

func execute(args []string, stdout, stderr io.Writer) int {
	return executeWithRegistry(defaultRegistry, args, stdout, stderr)
}

func executeWithRegistry(reg *Registry, args []string, stdout, stderr io.Writer) int {
	var (
		name    string
		subArgs []string
	)
	switch {
	case len(args) == 0:
		name = "help"
	case args[0] == "-h" || args[0] == "--help":
		name = "help"
		subArgs = args[1:]
	case strings.HasPrefix(args[0], "-"):
		return writeError(stderr, errcode.New(
			errcode.ErrInvalidUsage,
			fmt.Sprintf("unknown flag %q", args[0]),
		))
	default:
		name = args[0]
		subArgs = args[1:]
	}

	cmd, ok := reg.Lookup(name)
	if !ok {
		return writeError(stderr, errcode.New(
			errcode.ErrUnknownCommand,
			fmt.Sprintf("unknown command %q (run 'mdf help' for usage)", name),
		))
	}

	ctx := &Context{
		Stdout:   stdout,
		Stderr:   stderr,
		Registry: reg,
	}
	if err := cmd.Run(ctx, subArgs); err != nil {
		var pe passthroughExitError
		if errors.As(err, &pe) {
			return pe.code
		}
		return writeError(stderr, err)
	}
	return 0
}

func writeError(stderr io.Writer, err error) int {
	code, ok := errcode.CodeOf(err)
	if !ok {
		err = errcode.Wrap(errcode.ErrInternal, "internal error", err)
		code = errcode.ErrInternal
	}
	_, _ = fmt.Fprintf(stderr, "mdf: %s\n", err.Error())

	switch code {
	case errcode.ErrUnknownCommand, errcode.ErrInvalidUsage:
		return 2
	default:
		return 1
	}
}
