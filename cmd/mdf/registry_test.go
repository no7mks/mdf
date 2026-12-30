package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	const modPrefix = "github.com/no7mks/mdf/"
	const testutilPkg = modPrefix + "internal/testutil"

	cmd := exec.Command("go", "list", "-json", "github.com/no7mks/mdf/...")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -json ./... failed: %v\n%s", err, out)
	}

	type goPkg struct {
		ImportPath string
		Imports    []string
		Deps       []string
	}

	dec := json.NewDecoder(bytes.NewReader(out))
	pkgs := make(map[string]goPkg)
	for {
		var p goPkg
		if err := dec.Decode(&p); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decode go list json: %v", err)
		}
		pkgs[p.ImportPath] = p
	}

	internalDeps := func(list []string) map[string]bool {
		m := make(map[string]bool)
		for _, d := range list {
			if strings.HasPrefix(d, modPrefix) {
				m[d] = true
			}
		}
		return m
	}

	for path, p := range pkgs {
		if path == testutilPkg {
			continue
		}
		// 1) No production package may depend on testing or internal/testutil.
		for _, dep := range p.Deps {
			if dep == "testing" || dep == testutilPkg {
				t.Errorf("production package %s must not depend on %q", path, dep)
			}
		}
	}

	// 2) Layer 0a: absolute zero internal module dependencies; dispatch also forbids os/exec and net.
	for _, layer0a := range []string{modPrefix + "internal/errcode", modPrefix + "internal/dispatch", modPrefix + "skills/mdf"} {
		p, ok := pkgs[layer0a]
		if !ok {
			t.Fatalf("expected package %s in go list", layer0a)
		}
		if got := internalDeps(p.Deps); len(got) != 0 {
			t.Errorf("Layer 0a package %s must have zero internal deps, got %v", layer0a, got)
		}
		if layer0a == modPrefix+"internal/dispatch" {
			for _, dep := range p.Deps {
				if dep == "os/exec" || dep == "net" {
					t.Errorf("internal/dispatch must not depend on %q", dep)
				}
			}
		}
	}

	// 3) Layer 0b & Layer 1 leaf packages: internal deps must equal {internal/errcode} exactly.
	wantErrOnly := map[string]bool{modPrefix + "internal/errcode": true}
	for _, leaf := range []string{modPrefix + "internal/config", modPrefix + "internal/gitprobe", modPrefix + "internal/store"} {
		p, ok := pkgs[leaf]
		if !ok {
			t.Fatalf("expected package %s in go list", leaf)
		}
		got := internalDeps(p.Deps)
		if len(got) != len(wantErrOnly) || !got[modPrefix+"internal/errcode"] {
			t.Errorf("package %s internal deps = %v, want exactly {internal/errcode}", leaf, got)
		}
	}

	// 4) internal/scope internal deps must be a subset of {errcode, config, gitprobe}.
	scopeAllowed := map[string]bool{
		modPrefix + "internal/errcode":  true,
		modPrefix + "internal/config":   true,
		modPrefix + "internal/gitprobe": true,
	}
	scopePkg, ok := pkgs[modPrefix+"internal/scope"]
	if !ok {
		t.Fatalf("expected package internal/scope in go list")
	}
	for dep := range internalDeps(scopePkg.Deps) {
		if !scopeAllowed[dep] {
			t.Errorf("internal/scope has forbidden internal dependency %q", dep)
		}
	}

	// 5) Step 2A layered DAG assertions: changelog (L1 leaf), factindex (L1), check (L2).
	if clPkg, ok := pkgs[modPrefix+"internal/changelog"]; !ok {
		t.Fatalf("expected package internal/changelog in go list")
	} else {
		got := internalDeps(clPkg.Deps)
		if len(got) != 1 || !got[modPrefix+"internal/errcode"] {
			t.Errorf("internal/changelog internal deps = %v, want exactly {internal/errcode}", got)
		}
	}

	fiAllowed := map[string]bool{
		modPrefix + "internal/errcode":  true,
		modPrefix + "internal/config":   true,
		modPrefix + "internal/gitprobe": true,
		modPrefix + "internal/scope":    true,
	}
	if fiPkg, ok := pkgs[modPrefix+"internal/factindex"]; !ok {
		t.Fatalf("expected package internal/factindex in go list")
	} else {
		for dep := range internalDeps(fiPkg.Deps) {
			if !fiAllowed[dep] {
				t.Errorf("internal/factindex has forbidden internal dependency %q", dep)
			}
		}
	}

	checkAllowed := map[string]bool{
		modPrefix + "internal/errcode":   true,
		modPrefix + "internal/config":    true,
		modPrefix + "internal/gitprobe":  true,
		modPrefix + "internal/scope":     true,
		modPrefix + "internal/factindex": true,
		modPrefix + "internal/changelog": true,
	}
	if chkPkg, ok := pkgs[modPrefix+"internal/check"]; !ok {
		t.Fatalf("expected package internal/check in go list")
	} else {
		for dep := range internalDeps(chkPkg.Deps) {
			if !checkAllowed[dep] {
				t.Errorf("internal/check has forbidden internal dependency %q", dep)
			}
		}
	}

	// 6) Step 2B layered DAG assertion: worktree (L2, zero peer Layer 2 imports).
	wtAllowed := map[string]bool{
		modPrefix + "internal/errcode":  true,
		modPrefix + "internal/config":   true,
		modPrefix + "internal/dispatch": true,
		modPrefix + "internal/gitprobe": true,
		modPrefix + "internal/scope":    true,
		modPrefix + "internal/store":    true,
	}
	if wtPkg, ok := pkgs[modPrefix+"internal/worktree"]; !ok {
		t.Fatalf("expected package internal/worktree in go list")
	} else {
		for dep := range internalDeps(wtPkg.Deps) {
			if !wtAllowed[dep] {
				t.Errorf("internal/worktree has forbidden internal dependency %q", dep)
			}
		}
	}

	// 7) Step 3B layered DAG assertion: fact (L2, zero peer Layer 2 imports).
	factAllowed := map[string]bool{
		modPrefix + "internal/errcode":   true,
		modPrefix + "internal/config":    true,
		modPrefix + "internal/dispatch":  true,
		modPrefix + "internal/gitprobe":  true,
		modPrefix + "internal/scope":     true,
		modPrefix + "internal/store":     true,
		modPrefix + "internal/factindex": true,
	}
	if factPkg, ok := pkgs[modPrefix+"internal/fact"]; !ok {
		t.Fatalf("expected package internal/fact in go list")
	} else {
		for dep := range internalDeps(factPkg.Deps) {
			if !factAllowed[dep] {
				t.Errorf("internal/fact has forbidden internal dependency %q", dep)
			}
		}
	}

	// 7.5) Step 5B layered DAG assertion: release (L2, zero peer Layer 2 imports).
	releaseAllowed := map[string]bool{
		modPrefix + "internal/errcode":   true,
		modPrefix + "internal/config":    true,
		modPrefix + "skills/mdf":         true,
		modPrefix + "internal/gitprobe":  true,
		modPrefix + "internal/scope":     true,
		modPrefix + "internal/store":     true,
		modPrefix + "internal/changelog": true,
		modPrefix + "internal/forge":     true,
	}
	if relPkg, ok := pkgs[modPrefix+"internal/release"]; !ok {
		t.Fatalf("expected package internal/release in go list")
	} else {
		for dep := range internalDeps(relPkg.Deps) {
			if !releaseAllowed[dep] {
				t.Errorf("internal/release has forbidden internal dependency %q", dep)
			}
		}
	}

	// 8) Step 4A/5B layered DAG assertion: route (L3, strictly L0-L2, zero L4 / testutil imports).
	routeAllowed := map[string]bool{
		modPrefix + "internal/errcode":   true,
		modPrefix + "internal/config":    true,
		modPrefix + "internal/dispatch":  true,
		modPrefix + "skills/mdf":         true,
		modPrefix + "internal/gitprobe":  true,
		modPrefix + "internal/scope":     true,
		modPrefix + "internal/store":     true,
		modPrefix + "internal/factindex": true,
		modPrefix + "internal/changelog": true,
		modPrefix + "internal/forge":     true,
		modPrefix + "internal/check":     true,
		modPrefix + "internal/worktree":  true,
		modPrefix + "internal/verify":    true,
		modPrefix + "internal/review":    true,
		modPrefix + "internal/fact":      true,
		modPrefix + "internal/pr":        true,
		modPrefix + "internal/release":   true,
	}
	if routePkg, ok := pkgs[modPrefix+"internal/route"]; !ok {
		t.Fatalf("expected package internal/route in go list")
	} else {
		for dep := range internalDeps(routePkg.Deps) {
			if !routeAllowed[dep] {
				t.Errorf("internal/route has forbidden internal dependency %q", dep)
			}
		}
	}

	// 9) Step 5A layered DAG assertions: forge (L1 leaf), forge/github (L1), workitem (L2, zero peer/provider imports).
	if forgePkg, ok := pkgs[modPrefix+"internal/forge"]; !ok {
		t.Fatalf("expected package internal/forge in go list")
	} else {
		got := internalDeps(forgePkg.Deps)
		if len(got) != 1 || !got[modPrefix+"internal/errcode"] {
			t.Errorf("internal/forge internal deps = %v, want exactly {internal/errcode}", got)
		}
	}
	ghAllowed := map[string]bool{
		modPrefix + "internal/errcode": true,
		modPrefix + "internal/forge":   true,
	}
	for _, providerPkg := range []string{
		modPrefix + "internal/forge/github",
		modPrefix + "internal/forge/gitlab",
		modPrefix + "internal/forge/feishu",
	} {
		if pPkg, ok := pkgs[providerPkg]; !ok {
			t.Fatalf("expected package %s in go list", providerPkg)
		} else {
			for dep := range internalDeps(pPkg.Deps) {
				if !ghAllowed[dep] {
					t.Errorf("%s has forbidden internal dependency %q", providerPkg, dep)
				}
			}
		}
	}
	wiAllowed := map[string]bool{
		modPrefix + "internal/errcode":  true,
		modPrefix + "internal/config":   true,
		modPrefix + "internal/dispatch": true,
		modPrefix + "internal/store":    true,
		modPrefix + "internal/forge":    true,
	}
	if wiPkg, ok := pkgs[modPrefix+"internal/workitem"]; !ok {
		t.Fatalf("expected package internal/workitem in go list")
	} else {
		for dep := range internalDeps(wiPkg.Deps) {
			if !wiAllowed[dep] {
				t.Errorf("internal/workitem has forbidden internal dependency %q (must have zero github/Layer-2 peer imports)", dep)
			}
		}
	}

	// 10) Step 6B layered DAG assertion: importv3 (L3, parallel to route, zero route/provider/cli/testutil imports).
	importV3Allowed := map[string]bool{
		modPrefix + "internal/errcode":   true,
		modPrefix + "internal/config":    true,
		modPrefix + "internal/dispatch":  true,
		modPrefix + "skills/mdf":         true,
		modPrefix + "internal/gitprobe":  true,
		modPrefix + "internal/scope":     true,
		modPrefix + "internal/store":     true,
		modPrefix + "internal/factindex": true,
		modPrefix + "internal/changelog": true,
		modPrefix + "internal/forge":     true,
		modPrefix + "internal/dist":      true,
		modPrefix + "internal/workitem":  true,
		modPrefix + "internal/check":     true,
		modPrefix + "internal/fact":      true,
		modPrefix + "internal/release":   true,
	}
	if impPkg, ok := pkgs[modPrefix+"internal/importv3"]; !ok {
		t.Fatalf("expected package internal/importv3 in go list")
	} else {
		for dep := range internalDeps(impPkg.Deps) {
			if !importV3Allowed[dep] {
				t.Errorf("internal/importv3 has forbidden internal dependency %q (must not import route, forge providers, cmd/mdf, or testutil)", dep)
			}
		}
	}
}
