package main

import (
	"bytes"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

type brokenWriter struct {
	err error
}

func (b brokenWriter) Write([]byte) (int, error) {
	return 0, b.err
}

func TestRegistryRegisterLookupAndDeterministicOrder(t *testing.T) {
	reg := NewRegistry()
	noop := func(*Context, []string) error { return nil }

	reg.Register(Command{Name: "verify", Group: "quality", Summary: "run verify", Usage: "mdf verify", Run: noop})
	reg.Register(Command{Name: "help", Group: "core", Summary: "show help", Usage: "mdf help", Run: runHelp})
	reg.Register(Command{Name: "check", Group: "quality", Summary: "run check", Usage: "mdf check", Run: noop})

	if _, ok := reg.Lookup("missing"); ok {
		t.Fatal("Lookup(missing) = true, want false")
	}
	gotHelp, ok := reg.Lookup("help")
	if !ok || gotHelp.Name != "help" {
		t.Fatalf("Lookup(help) = (%+v, %v), want help", gotHelp, ok)
	}

	listed := reg.List()
	wantNames := []string{"help", "check", "verify"}
	if len(listed) != len(wantNames) {
		t.Fatalf("len(List()) = %d, want %d", len(listed), len(wantNames))
	}
	for i, want := range wantNames {
		if listed[i].Name != want {
			t.Errorf("List()[%d].Name = %q, want %q", i, listed[i].Name, want)
		}
	}

	var stdout, stderr bytes.Buffer
	code := executeWithRegistry(reg, []string{"help"}, &stdout, &stderr)
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("execute help = %d, stderr=%q", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"[core]", "[quality]", "help", "check", "verify"} {
		if !strings.Contains(out, want) {
			t.Errorf("help output missing %q:\n%s", want, out)
		}
	}
}

func TestRegistryRegisterPanicsOnInvalidInput(t *testing.T) {
	noop := func(*Context, []string) error { return nil }

	tests := []struct {
		name  string
		setup func(*Registry)
	}{
		{
			name: "empty command name",
			setup: func(r *Registry) {
				r.Register(Command{Name: "   ", Run: noop})
			},
		},
		{
			name: "nil Run handler",
			setup: func(r *Registry) {
				r.Register(Command{Name: "broken"})
			},
		},
		{
			name: "duplicate command name",
			setup: func(r *Registry) {
				r.Register(Command{Name: "dup", Run: noop})
				r.Register(Command{Name: "dup", Run: noop})
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("expected panic for %s", tc.name)
				}
			}()
			tc.setup(NewRegistry())
		})
	}
}

func TestExecuteHelpAndErrorRouting(t *testing.T) {
	t.Run("default help invocations succeed", func(t *testing.T) {
		for _, args := range [][]string{nil, {"help"}, {"-h"}, {"--help"}, {"help", "help"}} {
			var stdout, stderr bytes.Buffer
			code := execute(args, &stdout, &stderr)
			if code != 0 {
				t.Errorf("execute(%v) = %d, want 0 (stderr=%q)", args, code, stderr.String())
			}
			if stderr.Len() != 0 {
				t.Errorf("execute(%v) stderr = %q, want empty", args, stderr.String())
			}
			if !strings.Contains(stdout.String(), "help") {
				t.Errorf("execute(%v) stdout missing 'help': %q", args, stdout.String())
			}
		}
	})

	t.Run("unknown command returns ERR_UNKNOWN_COMMAND exit 2", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := execute([]string{"does-not-exist"}, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 2, errcode.ErrUnknownCommand)
	})

	t.Run("unknown top-level flag returns ERR_INVALID_USAGE exit 2", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := execute([]string{"--bogus-flag"}, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 2, errcode.ErrInvalidUsage)
	})

	t.Run("help unknown topic and extra args return ERR_INVALID_USAGE exit 2", func(t *testing.T) {
		for _, args := range [][]string{{"help", "unknown-topic"}, {"help", "help", "extra"}} {
			var stdout, stderr bytes.Buffer
			code := execute(args, &stdout, &stderr)
			testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 2, errcode.ErrInvalidUsage)
		}
	})

	t.Run("plain non-errcode command error wraps as ERR_INTERNAL exit 1", func(t *testing.T) {
		reg := NewRegistry()
		reg.Register(Command{
			Name:  "boom",
			Group: "core",
			Run: func(*Context, []string) error {
				return errors.New("unexpected disk failure")
			},
		})
		var stdout, stderr bytes.Buffer
		code := executeWithRegistry(reg, []string{"boom"}, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 1, errcode.ErrInternal)
	})
}

func TestExecuteBrokenStdoutReturnsInternalError(t *testing.T) {
	bw := brokenWriter{err: errors.New("broken pipe")}

	for _, args := range [][]string{{"help"}, {"help", "help"}} {
		var stderr bytes.Buffer
		code := execute(args, bw, &stderr)
		testutil.AssertExitErrCode(t, code, "", stderr.String(), 1, errcode.ErrInternal)

		// Recovery check: normal stdout succeeds immediately after error.
		var stdout, okStderr bytes.Buffer
		okCode := execute(args, &stdout, &okStderr)
		if okCode != 0 || okStderr.Len() != 0 || stdout.Len() == 0 {
			t.Fatalf("recovery execute(%v) = %d, stdout=%q, stderr=%q", args, okCode, stdout.String(), okStderr.String())
		}
	}
}

func TestProductionDepsExcludeTestutilAndTesting(t *testing.T) {
	cmd := exec.Command("go", "list", "-f", `{{join .Deps "\n"}}`, ".")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list deps failed: %v\n%s", err, out)
	}
	for _, dep := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if dep == "testing" || dep == "github.com/no7mks/mdf/internal/testutil" {
			t.Errorf("production package cmd/mdf must not depend on %q", dep)
		}
	}
}
