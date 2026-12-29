package verify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/store"
	"github.com/no7mks/mdf/internal/testutil"
)

type mockRunner struct {
	mu    sync.Mutex
	calls []CommandSpec
	fn    func(ctx context.Context, spec CommandSpec) (CommandResult, error)
}

func (m *mockRunner) Run(ctx context.Context, spec CommandSpec) (CommandResult, error) {
	m.mu.Lock()
	m.calls = append(m.calls, spec)
	m.mu.Unlock()
	if m.fn != nil {
		return m.fn(ctx, spec)
	}
	return CommandResult{ExitCode: 0}, nil
}

func (m *mockRunner) Calls() []CommandSpec {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]CommandSpec, len(m.calls))
	copy(out, m.calls)
	return out
}

func (m *mockRunner) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = nil
}

func envLookup(env []string, key string) (string, bool) {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if env[i] == key {
			return "", false
		}
		if strings.HasPrefix(env[i], prefix) {
			return strings.TrimPrefix(env[i], prefix), true
		}
	}
	return "", false
}

func makeFakeRepo(t *testing.T) gitprobe.RepoInfo {
	t.Helper()
	root := t.TempDir()
	gitDir := filepath.Join(root, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return gitprobe.RepoInfo{
		Root:      root,
		GitDir:    gitDir,
		CommonDir: gitDir,
	}
}

func writeFileRel(t *testing.T, root, rel, body string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func makeProbe(repo gitprobe.RepoInfo, branch string, b, h, w map[string]gitprobe.TreeEntry, blobs map[string][]byte) gitprobe.ProbeResult {
	if blobs == nil {
		blobs = map[string][]byte{}
	}
	return gitprobe.ProbeResult{
		Repo:         repo,
		Branch:       branch,
		HeadOID:      "1111111111111111111111111111111111111111",
		BaseState:    gitprobe.BaseResolved,
		BaseOID:      "0000000000000000000000000000000000000000",
		B:            gitprobe.NewTreeView(b),
		H:            gitprobe.NewTreeView(h),
		W:            gitprobe.NewTreeView(w),
		HistoryBlobs: blobs,
	}
}

func TestVerifyLayerDependencyBoundary(t *testing.T) {
	cmd := exec.Command("go", "list", "-f", "{{range .Imports}}{{.}}\n{{end}}", ".")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list imports failed: %v\n%s", err, out)
	}
	allowedInternal := map[string]bool{
		"github.com/no7mks/mdf/internal/errcode":  true,
		"github.com/no7mks/mdf/internal/config":   true,
		"github.com/no7mks/mdf/internal/gitprobe": true,
		"github.com/no7mks/mdf/internal/scope":    true,
		"github.com/no7mks/mdf/internal/store":    true,
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "github.com/no7mks/mdf/") && !allowedInternal[line] {
			t.Errorf("forbidden internal import in internal/verify: %q", line)
		}
	}
}

func TestVerifyTwoVersionConfigAndContractDeletion(t *testing.T) {
	t.Run("single module test_cmd or coverage_min change triggers only module and reverse closure", func(t *testing.T) {
		repo := makeFakeRepo(t)
		baseYAML := "trunk: v4\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: echo a1\n  b:\n    path: pkg/b\n    depends_on: [a]\n    test_cmd: echo b1\n  c:\n    path: pkg/c\n    test_cmd: echo c1\n"
		curYAML := "trunk: v4\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: echo a2\n    coverage_min: 50\n  b:\n    path: pkg/b\n    depends_on: [a]\n    test_cmd: echo b1\n  c:\n    path: pkg/c\n    test_cmd: echo c1\n"
		curCfg, err := config.ParseRepoConfigBytes([]byte(curYAML))
		if err != nil {
			t.Fatal(err)
		}
		bTree := map[string]gitprobe.TreeEntry{
			".mdf/config.yaml": {Mode: "100644", OID: "cfg-b"},
			"pkg/a/a.go":       {Mode: "100644", OID: "a1"},
			"pkg/b/b.go":       {Mode: "100644", OID: "b1"},
			"pkg/c/c.go":       {Mode: "100644", OID: "c1"},
		}
		wTree := map[string]gitprobe.TreeEntry{
			".mdf/config.yaml": {Mode: "100644", OID: "cfg-w"},
			"pkg/a/a.go":       {Mode: "100644", OID: "a1"},
			"pkg/b/b.go":       {Mode: "100644", OID: "b1"},
			"pkg/c/c.go":       {Mode: "100644", OID: "c1"},
		}
		probe := makeProbe(repo, "feat/cfg", bTree, wTree, wTree, map[string][]byte{
			"B:.mdf/config.yaml": []byte(baseYAML),
		})
		rep, err := Plan(Options{
			Repo:            repo,
			EffectiveConfig: config.EffectiveConfig{Repo: curCfg, TargetRef: "v4"},
			Probe:           probe,
		})
		if err != nil {
			t.Fatalf("Plan failed: %v", err)
		}
		if strings.Join(rep.RequiredModules, ",") != "a,b" {
			t.Fatalf("RequiredModules = %v, want [a b]", rep.RequiredModules)
		}
	})

	t.Run("deleting all modules does not panic and returns no_runnable_verify_commands", func(t *testing.T) {
		repo := makeFakeRepo(t)
		baseYAML := "trunk: v4\nmodules:\n  old:\n    path: pkg/old\n    test_cmd: echo old\n"
		curYAML := "trunk: v4\nmodules: {}\n"
		curCfg, err := config.ParseRepoConfigBytes([]byte(curYAML))
		if err != nil {
			t.Fatal(err)
		}
		bTree := map[string]gitprobe.TreeEntry{".mdf/config.yaml": {Mode: "100644", OID: "cfg-b"}}
		wTree := map[string]gitprobe.TreeEntry{".mdf/config.yaml": {Mode: "100644", OID: "cfg-w"}}
		probe := makeProbe(repo, "feat/del-all", bTree, wTree, wTree, map[string][]byte{
			"B:.mdf/config.yaml": []byte(baseYAML),
		})
		rep, err := Run(context.Background(), Options{
			Repo:            repo,
			EffectiveConfig: config.EffectiveConfig{Repo: curCfg, TargetRef: "v4"},
			Probe:           probe,
			Runner:          &mockRunner{},
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if rep.Reason != "no_runnable_verify_commands" {
			t.Fatalf("Reason = %q, want no_runnable_verify_commands", rep.Reason)
		}
	})

	t.Run("corrupted base config falls back conservatively with warning", func(t *testing.T) {
		repo := makeFakeRepo(t)
		curYAML := "trunk: v4\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: echo a\n  b:\n    path: pkg/b\n    test_cmd: echo b\n"
		curCfg, err := config.ParseRepoConfigBytes([]byte(curYAML))
		if err != nil {
			t.Fatal(err)
		}
		bTree := map[string]gitprobe.TreeEntry{".mdf/config.yaml": {Mode: "100644", OID: "cfg-b"}}
		wTree := map[string]gitprobe.TreeEntry{".mdf/config.yaml": {Mode: "100644", OID: "cfg-w"}}
		probe := makeProbe(repo, "feat/bad-base", bTree, wTree, wTree, map[string][]byte{
			"B:.mdf/config.yaml": []byte("invalid: [unclosed\n"),
		})
		rep, err := Plan(Options{
			Repo:            repo,
			EffectiveConfig: config.EffectiveConfig{Repo: curCfg, TargetRef: "v4"},
			Probe:           probe,
		})
		if err != nil {
			t.Fatalf("Plan failed: %v", err)
		}
		if !rep.ConservativeAll || strings.Join(rep.RequiredModules, ",") != "a,b" {
			t.Fatalf("expected conservative expansion [a b], got %+v", rep)
		}
		if len(rep.Warnings) == 0 {
			t.Fatalf("expected warning for corrupted base config")
		}
	})

	t.Run("contract v1 -> v2 -> v3 -> deleted produces 4 distinct digests and never hits stale cache", func(t *testing.T) {
		repo := makeFakeRepo(t)
		baseYAML := "trunk: v4\ncontracts:\n  - api/schema.proto\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: echo a\n"
		baseCfg, err := config.ParseRepoConfigBytes([]byte(baseYAML))
		if err != nil {
			t.Fatal(err)
		}
		noContractYAML := "trunk: v4\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: echo a\n"
		noContractCfg, err := config.ParseRepoConfigBytes([]byte(noContractYAML))
		if err != nil {
			t.Fatal(err)
		}

		bTree := map[string]gitprobe.TreeEntry{
			".mdf/config.yaml": {Mode: "100644", OID: "cfg-b"},
			"api/schema.proto": {Mode: "100644", OID: "proto-v0"},
			"pkg/a/a.go":       {Mode: "100644", OID: "a1"},
		}
		digests := make(map[string]string)
		stages := []struct {
			name     string
			cfg      config.RepoConfig
			cfgOID   string
			protoOID string // "" means deleted
		}{
			{"v1", baseCfg, "cfg-b", "proto-v1"},
			{"v2", baseCfg, "cfg-b", "proto-v2"},
			{"v3", baseCfg, "cfg-b", "proto-v3"},
			{"deleted", noContractCfg, "cfg-del", ""},
		}
		for _, st := range stages {
			wTree := map[string]gitprobe.TreeEntry{
				".mdf/config.yaml": {Mode: "100644", OID: st.cfgOID},
				"pkg/a/a.go":       {Mode: "100644", OID: "a1"},
			}
			if st.protoOID != "" {
				wTree["api/schema.proto"] = gitprobe.TreeEntry{Mode: "100644", OID: st.protoOID}
			}
			probe := makeProbe(repo, "feat/contract", bTree, wTree, wTree, map[string][]byte{
				"B:.mdf/config.yaml": []byte(baseYAML),
			})
			rep, err := Plan(Options{
				Repo:            repo,
				EffectiveConfig: config.EffectiveConfig{Repo: st.cfg, TargetRef: "v4"},
				Probe:           probe,
			})
			if err != nil {
				t.Fatalf("stage %s Plan failed: %v", st.name, err)
			}
			if len(rep.Modules) != 1 || rep.Modules[0].Name != "a" {
				t.Fatalf("stage %s unexpected modules: %+v", st.name, rep.Modules)
			}
			d := rep.Modules[0].InputDigest
			if prev, dup := digests[d]; dup {
				t.Fatalf("digest collision between %s and %s: %s", prev, st.name, d)
			}
			digests[d] = st.name
		}
	})
}

func TestVerifyTransitiveAndReverseClosures(t *testing.T) {
	repo := makeFakeRepo(t)
	writeFileRel(t, repo.Root, "pkg/a/a.go", "package a\n")
	writeFileRel(t, repo.Root, "pkg/b/b.go", "package b\n")
	writeFileRel(t, repo.Root, "pkg/c/c.go", "package c\n")

	cfgYAML := "trunk: v4\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: echo a\n    parallel: true\n  b:\n    path: pkg/b\n    depends_on: [a]\n    test_cmd: echo b\n    parallel: true\n  c:\n    path: pkg/c\n    depends_on: [b]\n    test_cmd: echo c\n    parallel: true\n"
	cfg, err := config.ParseRepoConfigBytes([]byte(cfgYAML))
	if err != nil {
		t.Fatal(err)
	}
	bTree := map[string]gitprobe.TreeEntry{
		".mdf/config.yaml": {Mode: "100644", OID: "cfg"},
		"pkg/a/a.go":       {Mode: "100644", OID: "a0"},
		"pkg/b/b.go":       {Mode: "100644", OID: "b0"},
		"pkg/c/c.go":       {Mode: "100644", OID: "c0"},
	}
	wTree := map[string]gitprobe.TreeEntry{
		".mdf/config.yaml": {Mode: "100644", OID: "cfg"},
		"pkg/a/a.go":       {Mode: "100644", OID: "a1"},
		"pkg/b/b.go":       {Mode: "100644", OID: "b0"},
		"pkg/c/c.go":       {Mode: "100644", OID: "c0"},
	}
	probe := makeProbe(repo, "feat/topo", bTree, wTree, wTree, nil)

	// First verify full topology order A -> B -> C.
	var execOrder []string
	var mu sync.Mutex
	runner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
		mu.Lock()
		execOrder = append(execOrder, spec.ShellCmd)
		mu.Unlock()
		return CommandResult{ExitCode: 0}, nil
	}}
	rep, err := Plan(Options{
		Repo:            repo,
		EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"},
		Probe:           probe,
		Runner:          runner,
	})
	if err != nil {
		t.Fatalf("Plan failed: %v", err)
	}
	if len(rep.Waves) != 3 || rep.Waves[0][0] != "a" || rep.Waves[1][0] != "b" || rep.Waves[2][0] != "c" {
		t.Fatalf("unexpected waves: %+v", rep.Waves)
	}

	// D4: Seed B as cached green (matching its current digest), while A and C are uncached.
	// Waves MUST remain [[a], [c]] (not collapsed into [[a, c]]), and A failing MUST fail-fast C.
	bDigest := ""
	for _, mr := range rep.Modules {
		if mr.Name == "b" {
			bDigest = mr.InputDigest
		}
	}
	if bDigest == "" {
		t.Fatal("missing b digest")
	}
	st, err := store.Open(repo.CommonDir, "feat-topo")
	if err != nil {
		t.Fatal(err)
	}
	seed := VerifyCache{
		Version: 1,
		Modules: map[string]ModuleCacheEntry{
			"b": {Status: "passed", Selection: "*", InputDigest: bDigest, UpdatedAt: time.Now().UTC().Format(time.RFC3339)},
		},
	}
	rawSeed, _ := json.Marshal(seed)
	if _, err := st.UpdateSection(verifySectionName, func(json.RawMessage, bool) (json.RawMessage, error) {
		return rawSeed, nil
	}); err != nil {
		t.Fatal(err)
	}

	failA := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
		if spec.ShellCmd == "echo a" {
			return CommandResult{ExitCode: 1, Stderr: []byte("a failed")}, nil
		}
		return CommandResult{ExitCode: 0}, nil
	}}
	rep2, err := Run(context.Background(), Options{
		Repo:            repo,
		EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"},
		Probe:           probe,
		Runner:          failA,
		Jobs:            4,
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if len(rep2.Waves) != 2 || strings.Join(rep2.Waves[0], ",") != "a" || strings.Join(rep2.Waves[1], ",") != "c" {
		t.Fatalf("D4 violated: expected separate waves [[a] [c]] when b cached, got %+v", rep2.Waves)
	}
	if len(failA.Calls()) != 1 || failA.Calls()[0].ShellCmd != "echo a" {
		t.Fatalf("D4 fail-fast violated: expected only [echo a] dispatched, got %+v", failA.Calls())
	}
	byName := map[string]ModuleReport{}
	for _, m := range rep2.Modules {
		byName[m.Name] = m
	}
	if byName["b"].Status != "cached" || byName["a"].Status != "failed" || byName["c"].Status != "not_run" || byName["c"].Reason != "fail_fast_aborted" {
		t.Fatalf("unexpected module statuses: a=%+v b=%+v c=%+v", byName["a"], byName["b"], byName["c"])
	}
}

func TestVerifySelfRepoSkillsNotIsolated(t *testing.T) {
	repo := makeFakeRepo(t)
	cfgYAML := "trunk: v4\nmodules:\n  skillassets:\n    path: skills/mdf\n    test_cmd: echo skill\n"
	cfg, err := config.ParseRepoConfigBytes([]byte(cfgYAML))
	if err != nil {
		t.Fatal(err)
	}
	bTree := map[string]gitprobe.TreeEntry{
		".mdf/config.yaml":    {Mode: "100644", OID: "cfg"},
		"skills/mdf/SKILL.md": {Mode: "100644", OID: "s0"},
	}
	wTree := map[string]gitprobe.TreeEntry{
		".mdf/config.yaml":    {Mode: "100644", OID: "cfg"},
		"skills/mdf/SKILL.md": {Mode: "100644", OID: "s1"},
	}
	probe := makeProbe(repo, "feat/skill", bTree, wTree, wTree, nil)
	rep, err := Plan(Options{
		Repo:            repo,
		EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"},
		Probe:           probe,
	})
	if err != nil {
		t.Fatalf("Plan failed: %v", err)
	}
	if rep.EmptyScope || strings.Join(rep.RequiredModules, ",") != "skillassets" {
		t.Fatalf("expected skillassets triggered, got %+v", rep)
	}
}

func TestVerifyFailureOverwritesGreenCache(t *testing.T) {
	repo := makeFakeRepo(t)
	writeFileRel(t, repo.Root, "pkg/a/a.go", "package a\n")
	cfgYAML := "trunk: v4\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: echo a\n"
	cfg, err := config.ParseRepoConfigBytes([]byte(cfgYAML))
	if err != nil {
		t.Fatal(err)
	}
	bTree := map[string]gitprobe.TreeEntry{".mdf/config.yaml": {Mode: "100644", OID: "cfg"}, "pkg/a/a.go": {Mode: "100644", OID: "a0"}}
	wTree := map[string]gitprobe.TreeEntry{".mdf/config.yaml": {Mode: "100644", OID: "cfg"}, "pkg/a/a.go": {Mode: "100644", OID: "a1"}}
	probe := makeProbe(repo, "feat/overwrite", bTree, wTree, wTree, nil)

	// Seed green cache directly via store matching current digest.
	planRep, err := Plan(Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe})
	if err != nil {
		t.Fatal(err)
	}
	dig := planRep.Modules[0].InputDigest
	st, err := store.Open(repo.CommonDir, "feat-overwrite")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(VerifyCache{Version: 1, Modules: map[string]ModuleCacheEntry{
		"a": {Status: "passed", Selection: "*", InputDigest: dig},
	}})
	if _, err := st.UpdateSection(verifySectionName, func(json.RawMessage, bool) (json.RawMessage, error) { return raw, nil }); err != nil {
		t.Fatal(err)
	}

	// Confirm cache hit first.
	rHit := &mockRunner{}
	repHit, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe, Runner: rHit})
	if err != nil || !repHit.OK || len(rHit.Calls()) != 0 {
		t.Fatalf("expected cache hit with 0 calls, err=%v rep=%+v calls=%d", err, repHit, len(rHit.Calls()))
	}

	// Rerun with --no-cache failing -> must overwrite green cache to failed.
	rFail := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
		return CommandResult{ExitCode: 1, Stderr: []byte("boom")}, nil
	}}
	_, err = Run(context.Background(), Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe, NoCache: true, Runner: rFail})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)

	// Subsequent normal run MUST miss cache and re-execute.
	rNext := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
		return CommandResult{ExitCode: 1}, nil
	}}
	repNext, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe, Runner: rNext})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if len(rNext.Calls()) != 1 || repNext.Modules[0].CacheHit || repNext.Modules[0].CacheMissReason != "status_failed" {
		t.Fatalf("expected cache miss status_failed after overwrite, calls=%d mod=%+v", len(rNext.Calls()), repNext.Modules[0])
	}
}

func TestVerifyEffectiveMinInvalidatesLowCache(t *testing.T) {
	repo := makeFakeRepo(t)
	writeFileRel(t, repo.Root, "pkg/a/a.go", "package a\n")
	cfgYAML := "trunk: v4\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: echo a\n    coverage_cmd: echo cov\n    coverage_min: 70\n"
	cfg, err := config.ParseRepoConfigBytes([]byte(cfgYAML))
	if err != nil {
		t.Fatal(err)
	}
	bTree := map[string]gitprobe.TreeEntry{".mdf/config.yaml": {Mode: "100644", OID: "cfg"}, "pkg/a/a.go": {Mode: "100644", OID: "a0"}}
	wTree := map[string]gitprobe.TreeEntry{".mdf/config.yaml": {Mode: "100644", OID: "cfg"}, "pkg/a/a.go": {Mode: "100644", OID: "a1"}}
	probe := makeProbe(repo, "feat/effmin", bTree, wTree, wTree, nil)

	planRep, err := Plan(Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe})
	if err != nil {
		t.Fatal(err)
	}
	dig := planRep.Modules[0].InputDigest
	st, err := store.Open(repo.CommonDir, "feat-effmin")
	if err != nil {
		t.Fatal(err)
	}
	// Seed green at 75% (passes 70%).
	raw, _ := json.Marshal(VerifyCache{Version: 1, Modules: map[string]ModuleCacheEntry{
		"a": {Status: "passed", Selection: "*", InputDigest: dig, HasCoverage: true, CoveragePct: 75.0, CoverageFormat: "lcov"},
	}})
	if _, err := st.UpdateSection(verifySectionName, func(json.RawMessage, bool) (json.RawMessage, error) { return raw, nil }); err != nil {
		t.Fatal(err)
	}

	// CheckCache at default (70) -> cached=true; at --coverage-min 80 -> cached=false!
	cc70, err := CheckCache(Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe, Candidate: CandidateHead})
	if err != nil || !cc70.AllCached {
		t.Fatalf("expected CheckCache hit at 70, got %+v err=%v", cc70, err)
	}
	cc80, err := CheckCache(Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe, Candidate: CandidateHead, CoverageMin: 80, HasCoverageMin: true})
	if err != nil || cc80.AllCached {
		t.Fatalf("D1 violated: expected CheckCache miss at 80, got %+v err=%v", cc80, err)
	}

	// Run with --coverage-min 80 on both worktree & head -> must miss, run, fail on 75% < 80%, overwrite old green.
	covRunner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
		if spec.ShellCmd == "echo cov" {
			return CommandResult{ExitCode: 0, Stdout: []byte("SF:pkg/a/a.go\nLF:100\nLH:75\nend_of_record\n")}, nil
		}
		return CommandResult{ExitCode: 0}, nil
	}}
	rep80, err := Run(context.Background(), Options{
		Repo:            repo,
		EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"},
		Probe:           probe,
		CoverageMin:     80,
		HasCoverageMin:  true,
		Runner:          covRunner,
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if rep80.Modules[0].CacheHit || rep80.Modules[0].CacheMissReason != "coverage_threshold_unmet" || rep80.Modules[0].Reason != "coverage_below_threshold" {
		t.Fatalf("D1 unexpected report: %+v", rep80.Modules[0])
	}
	// Verify old green was overwritten to failed.
	ccAfter, err := CheckCache(Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe, Candidate: CandidateWorktree})
	if err != nil || ccAfter.AllCached {
		t.Fatalf("expected old green overwritten after 80%% failure, got %+v err=%v", ccAfter, err)
	}
}

func TestVerifyBoundedConcurrencyAndSerialIsolation(t *testing.T) {
	repo := makeFakeRepo(t)
	cfgYAML := `trunk: v4
modules:
  p1:
    path: pkg/p1
    test_cmd: run-p1
    parallel: true
  p2:
    path: pkg/p2
    test_cmd: run-p2
    parallel: true
  p3:
    path: pkg/p3
    test_cmd: run-p3
    parallel: true
  p4:
    path: pkg/p4
    test_cmd: run-p4
    parallel: true
  s1:
    path: pkg/s1
    test_cmd: run-s1
    parallel: false
  s2:
    path: pkg/s2
    test_cmd: run-s2
    parallel: false
`
	cfg, err := config.ParseRepoConfigBytes([]byte(cfgYAML))
	if err != nil {
		t.Fatal(err)
	}
	wTree := map[string]gitprobe.TreeEntry{".mdf/config.yaml": {Mode: "100644", OID: "cfg"}}
	for _, m := range []string{"p1", "p2", "p3", "p4", "s1", "s2"} {
		writeFileRel(t, repo.Root, "pkg/"+m+"/x.go", "package x\n")
		wTree["pkg/"+m+"/x.go"] = gitprobe.TreeEntry{Mode: "100644", OID: m + "-1"}
	}
	probe := makeProbe(repo, "feat/conc", map[string]gitprobe.TreeEntry{".mdf/config.yaml": {Mode: "100644", OID: "cfg"}}, wTree, wTree, nil)

	var inFlight atomic.Int32
	var maxParallel atomic.Int32
	var serialOverlap atomic.Bool
	enteredTwo := make(chan struct{})
	releaseFirstTwo := make(chan struct{})
	var pEntered atomic.Int32

	runner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		if strings.HasPrefix(spec.ShellCmd, "run-s") {
			if cur != 1 {
				serialOverlap.Store(true)
			}
			return CommandResult{ExitCode: 0}, nil
		}
		for {
			old := maxParallel.Load()
			if cur <= old || maxParallel.CompareAndSwap(old, cur) {
				break
			}
		}
		n := pEntered.Add(1)
		if n == 2 {
			close(enteredTwo)
		}
		if n <= 2 {
			select {
			case <-enteredTwo:
				closeOnce := func() {}
				_ = closeOnce
			case <-ctx.Done():
				return CommandResult{ExitCode: -1}, ctx.Err()
			}
			select {
			case <-releaseFirstTwo:
			case <-ctx.Done():
				return CommandResult{ExitCode: -1}, ctx.Err()
			}
		}
		return CommandResult{ExitCode: 0}, nil
	}}
	go func() {
		<-enteredTwo
		close(releaseFirstTwo)
	}()

	rep, err := Run(context.Background(), Options{
		Repo:            repo,
		EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"},
		Probe:           probe,
		Runner:          runner,
		Jobs:            2,
		NoCache:         true,
	})
	if err != nil || !rep.OK {
		t.Fatalf("parallel/serial Run failed: err=%v rep=%+v", err, rep)
	}
	if maxParallel.Load() != 2 {
		t.Fatalf("peak parallel concurrency = %d, want exactly 2", maxParallel.Load())
	}
	if serialOverlap.Load() {
		t.Fatalf("serial module overlapped with another in-flight module")
	}

	// Test fail-fast cancellation marks in-flight & queued as not_run, genuine failure as failed.
	p2Started := make(chan struct{})
	var p2Once sync.Once
	failRunner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
		if spec.ShellCmd == "run-p1" {
			// Wait one-way until p2 is actually in flight, then fail p1.
			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			select {
			case <-p2Started:
			case <-ctx.Done():
				return CommandResult{ExitCode: -1}, ctx.Err()
			case <-timer.C:
				t.Error("timed out waiting for p2 to enter runner")
				return CommandResult{ExitCode: -1}, errors.New("timed out waiting for p2 to enter runner")
			}
			return CommandResult{ExitCode: 1, Stderr: []byte("p1 fail")}, nil
		}
		if spec.ShellCmd == "run-p2" {
			p2Once.Do(func() { close(p2Started) })
			<-ctx.Done()
			return CommandResult{ExitCode: -1}, ctx.Err()
		}
		return CommandResult{ExitCode: 0}, nil
	}}
	repFF, err := Run(context.Background(), Options{
		Repo:            repo,
		EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"},
		Probe:           probe,
		Runner:          failRunner,
		Jobs:            2,
		NoCache:         true,
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	select {
	case <-p2Started:
	default:
		t.Fatalf("expected p2 to enter runner before p1 failed")
	}
	byName := map[string]ModuleReport{}
	for _, m := range repFF.Modules {
		byName[m.Name] = m
	}
	if byName["p1"].Status != "failed" {
		t.Fatalf("expected p1 failed, got %+v", byName["p1"])
	}
	if !byName["p2"].Dispatched {
		t.Fatalf("expected in-flight p2 to have Dispatched=true, got %+v", byName["p2"])
	}
	for _, k := range []string{"p2", "p3", "p4", "s1", "s2"} {
		if byName[k].Status != "not_run" || byName[k].Reason != "fail_fast_aborted" {
			t.Fatalf("expected %s not_run/fail_fast_aborted, got %+v", k, byName[k])
		}
	}

	// Test --no-fail-fast runs all modules despite p1 failure.
	noFFRunner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
		if spec.ShellCmd == "run-p1" {
			return CommandResult{ExitCode: 1}, nil
		}
		return CommandResult{ExitCode: 0}, nil
	}}
	repNoFF, err := Run(context.Background(), Options{
		Repo:            repo,
		EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"},
		Probe:           probe,
		Runner:          noFFRunner,
		Jobs:            2,
		NoCache:         true,
		NoFailFast:      true,
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if len(noFFRunner.Calls()) != 6 {
		t.Fatalf("--no-fail-fast dispatched %d calls, want 6", len(noFFRunner.Calls()))
	}
	passedCount := 0
	for _, m := range repNoFF.Modules {
		if m.Status == "passed" {
			passedCount++
		}
	}
	if passedCount != 5 {
		t.Fatalf("expected 5 passed modules under --no-fail-fast, got %d", passedCount)
	}
}

func TestVerifyCoverageFreshIsolationAndNativeFormats(t *testing.T) {
	// Pre-inject stale 100% LCOV in parent env MDF_COVERAGE_OUT -> must NEVER be read.
	staleFile := filepath.Join(t.TempDir(), "stale.lcov")
	if err := os.WriteFile(staleFile, []byte("SF:a.go\nLF:10\nLH:10\nend_of_record\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MDF_COVERAGE_OUT", staleFile)

	runCovCase := func(t *testing.T, testCmd, covCmd string, covMin float64, fn func(context.Context, CommandSpec) (CommandResult, error)) (Report, error) {
		t.Helper()
		repo := makeFakeRepo(t)
		writeFileRel(t, repo.Root, "pkg/a/a.go", "package a\n")
		cfg := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "pr",
			Modules: map[string]config.ModuleConfig{
				"a": {Path: "pkg/a", TestCmd: testCmd, CoverageCmd: covCmd, CoverageMin: covMin},
			},
		}
		bTree := map[string]gitprobe.TreeEntry{"pkg/a/a.go": {Mode: "100644", OID: "a0"}}
		wTree := map[string]gitprobe.TreeEntry{"pkg/a/a.go": {Mode: "100644", OID: "a1"}}
		probe := makeProbe(repo, "feat/cov", bTree, wTree, wTree, nil)
		return Run(context.Background(), Options{
			Repo:            repo,
			EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"},
			Probe:           probe,
			NoCache:         true,
			Runner:          &mockRunner{fn: fn},
		})
	}

	t.Run("missing coverage_cmd with effectiveMin > 0 fails even if test_cmd prints coverage text", func(t *testing.T) {
		rep, err := runCovCase(t, "echo test", "", 80, func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
			return CommandResult{ExitCode: 0, Stdout: []byte("TOTAL 100%\ncoverage: 100.0% of statements\n")}, nil
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if rep.Modules[0].FailedStep != "coverage" || rep.Modules[0].Reason != "coverage_cmd_missing" {
			t.Fatalf("unexpected result: %+v", rep.Modules[0])
		}
	})

	t.Run("fresh MDF_COVERAGE_OUT overrides stale env and cleans up temp dir", func(t *testing.T) {
		var seenCovPath string
		rep, err := runCovCase(t, "echo test", "echo cov", 80, func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
			if spec.ShellCmd == "echo cov" {
				p, ok := envLookup(spec.Env, "MDF_COVERAGE_OUT")
				if !ok || p == staleFile {
					t.Errorf("expected fresh MDF_COVERAGE_OUT != staleFile, got (%q, %v)", p, ok)
				}
				seenCovPath = p
				// Write nothing to MDF_COVERAGE_OUT and print only loose text -> must fail coverage_missing!
				return CommandResult{ExitCode: 0, Stdout: []byte("TOTAL 100%\nAll files | 100.0%\n")}, nil
			}
			return CommandResult{ExitCode: 0}, nil
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if rep.Modules[0].Reason != "coverage_missing" {
			t.Fatalf("expected coverage_missing, got %+v", rep.Modules[0])
		}
		if seenCovPath != "" {
			if _, statErr := os.Stat(filepath.Dir(seenCovPath)); !os.IsNotExist(statErr) {
				t.Errorf("expected per-module temp dir %q to be cleaned up", filepath.Dir(seenCovPath))
			}
		}
	})

	t.Run("LCOV valid, empty LF==0, and 79.99 < 80.0 strict fail", func(t *testing.T) {
		// 7999/10000 = 79.99% < 80.0 -> fail
		rep, err := runCovCase(t, "", "echo cov", 80, func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
			p, _ := envLookup(spec.Env, "MDF_COVERAGE_OUT")
			_ = os.WriteFile(p, []byte("SF:a.go\nLF:10000\nLH:7999\nend_of_record\n"), 0o644)
			return CommandResult{ExitCode: 0}, nil
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if !rep.Modules[0].HasCoverage || rep.Modules[0].CoverageFormat != "lcov" || rep.Modules[0].Reason != "coverage_below_threshold" {
			t.Fatalf("unexpected 79.99 result: %+v", rep.Modules[0])
		}

		// LF == 0 -> coverage_missing
		rep0, err := runCovCase(t, "", "echo cov", 80, func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
			p, _ := envLookup(spec.Env, "MDF_COVERAGE_OUT")
			_ = os.WriteFile(p, []byte("SF:a.go\nLF:0\nLH:0\nend_of_record\n"), 0o644)
			return CommandResult{ExitCode: 0}, nil
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if rep0.Modules[0].Reason != "coverage_missing" {
			t.Fatalf("LF==0 must fail coverage_missing, got %+v", rep0.Modules[0])
		}
	})

	t.Run("Go coverprofile, total:, single-pkg, and multi-pkg rejection", func(t *testing.T) {
		// coverprofile
		rep, err := runCovCase(t, "", "echo cov", 80, func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
			p, _ := envLookup(spec.Env, "MDF_COVERAGE_OUT")
			_ = os.WriteFile(p, []byte("mode: count\npkg/a/a.go:1.1,5.2 4 1\npkg/a/a.go:6.1,7.2 1 0\n"), 0o644)
			return CommandResult{ExitCode: 0}, nil
		})
		if err != nil || !rep.OK || rep.Modules[0].CoverageFormat != "go_coverprofile" || rep.Modules[0].CoveragePct != 80 {
			t.Fatalf("go coverprofile failed: err=%v mod=%+v", err, rep.Modules[0])
		}

		// go tool cover -func total:
		repTot, err := runCovCase(t, "", "echo cov", 80, func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
			return CommandResult{ExitCode: 0, Stdout: []byte("pkg/a/a.go:10:\tFoo\t100.0%\ntotal:\t\t(statements)\t82.5%\n")}, nil
		})
		if err != nil || !repTot.OK || repTot.Modules[0].CoverageFormat != "go_cover_output" || repTot.Modules[0].CoveragePct != 82.5 {
			t.Fatalf("go cover total failed: err=%v mod=%+v", err, repTot.Modules[0])
		}

		// single package go test -cover
		repSingle, err := runCovCase(t, "", "echo cov", 80, func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
			return CommandResult{ExitCode: 0, Stdout: []byte("ok  \tmod/pkg/a\t0.01s\tcoverage: 85.0% of statements\n")}, nil
		})
		if err != nil || !repSingle.OK || repSingle.Modules[0].CoveragePct != 85.0 {
			t.Fatalf("single pkg go test -cover failed: err=%v mod=%+v", err, repSingle.Modules[0])
		}

		// multi-package without total: -> rejected
		repMulti, err := runCovCase(t, "", "echo cov", 80, func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
			return CommandResult{ExitCode: 0, Stdout: []byte("ok  \tmod/pkg/a\t0.01s\tcoverage: 90.0% of statements\nok  \tmod/pkg/b\t0.01s\tcoverage: 40.0% of statements\n")}, nil
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if repMulti.Modules[0].Reason != "coverage_missing" {
			t.Fatalf("multi-pkg without total must fail coverage_missing, got %+v", repMulti.Modules[0])
		}
	})

	t.Run("Cobertura XML valid and lines-valid==0 rejection", func(t *testing.T) {
		rep, err := runCovCase(t, "", "echo cov", 80, func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
			p, _ := envLookup(spec.Env, "MDF_COVERAGE_OUT")
			_ = os.WriteFile(p, []byte(`<?xml version="1.0"?><coverage lines-valid="50" lines-covered="41" line-rate="0.82"></coverage>`), 0o644)
			return CommandResult{ExitCode: 0}, nil
		})
		if err != nil || !rep.OK || rep.Modules[0].CoverageFormat != "cobertura_xml" || rep.Modules[0].CoveragePct != 82 {
			t.Fatalf("cobertura valid failed: err=%v mod=%+v", err, rep.Modules[0])
		}

		repZero, err := runCovCase(t, "", "echo cov", 80, func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
			p, _ := envLookup(spec.Env, "MDF_COVERAGE_OUT")
			_ = os.WriteFile(p, []byte(`<coverage lines-valid="0" lines-covered="0" line-rate="1.0"></coverage>`), 0o644)
			return CommandResult{ExitCode: 0}, nil
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if repZero.Modules[0].Reason != "coverage_missing" {
			t.Fatalf("cobertura lines-valid=0 must fail coverage_missing, got %+v", repZero.Modules[0])
		}
	})
}

func TestParseCoverageStrictFormatsShorthandsAndInvalid(t *testing.T) {
	goodLCOV := "SF:a.go\nLF:1\nLH:1\nend_of_record\n"
	cases := []struct {
		name    string
		input   string
		wantOK  bool
		wantPct float64
		wantFmt string
	}{
		// Valid complete formats, shorthands, precedence, boundaries
		{"lcov_complete_100", goodLCOV, true, 100, "lcov"},
		{"lcov_weighted_multi", goodLCOV + "SF:b.go\nLF:999\nLH:0\nend_of_record\n", true, 0.1, "lcov"},
		{"lcov_exact_80", "SF:a.go\nLF:10\nLH:8\nend_of_record\n", true, 80, "lcov"},
		{"lcov_tn_da_empty_decl", "TN:\nSF:a.go\nDA:1,1\nLF:10\nLH:8\nend_of_record\nSF:decl.go\nend_of_record\n", true, 80, "lcov"},
		{"lcov_shorthand_no_sf", "LF:10\nLH:8\nend_of_record\n", true, 80, "lcov"},
		{"xml_full_doctype_precedence", `<?xml version="1.0"?><!DOCTYPE coverage SYSTEM "http://cobertura.sourceforge.net/xml/coverage-04.dtd"><coverage lines-valid="50" lines-covered="41" line-rate="0.10"><packages><package name="a"><classes/></package></packages></coverage>` + "\n<!-- ok -->", true, 82, "cobertura_xml"},
		{"xml_self_closing_shorthand", `<coverage line-rate="0.85"/>`, true, 85, "cobertura_xml"},
		{"xml_lines_valid_fallback_rate", `<coverage lines-valid="10" line-rate="0.85"></coverage>`, true, 85, "cobertura_xml"},
		{"go_coverprofile_80", "mode: count\npkg/a/a.go:1.1,5.2 4 1\npkg/a/a.go:6.1,7.2 1 0\n", true, 80, "go_coverprofile"},
		{"go_total_over_multipkg", "ok \tmod/pkg/a\t0.01s\tcoverage: 90.0% of statements\nok \tmod/pkg/b\t0.01s\tcoverage: 40.0% of statements\ntotal:\t(statements)\t82.5%\n", true, 82.5, "go_cover_output"},
		{"go_total_79_99", "total: (statements) 79.99%\n", true, 79.99, "go_cover_output"},
		{"go_total_80_00", "total: (statements) 80%\n", true, 80, "go_cover_output"},
		{"go_bare_pkg_shorthand", "coverage: 85.0% of statements\n", true, 85, "go_cover_output"},
		// Invalid / truncated / contradictory rejections (no false green)
		{"lcov_unterminated_lf_only", goodLCOV + "SF:b.go\nLF:999\n", false, 0, ""},
		{"lcov_unterminated_lf_lh", goodLCOV + "SF:b.go\nLF:999\nLH:0\n", false, 0, ""},
		{"lcov_unterminated_sf_only", goodLCOV + "SF:b.go\n", false, 0, ""},
		{"lcov_missing_eor_between_sf", "SF:a.go\nLF:1\nLH:1\nSF:b.go\nLF:9\nLH:9\nend_of_record\n", false, 0, ""},
		{"lcov_missing_lh_with_eor", goodLCOV + "SF:b.go\nLF:999\nend_of_record\n", false, 0, ""},
		{"lcov_missing_lf_with_eor", goodLCOV + "SF:b.go\nLH:0\nend_of_record\n", false, 0, ""},
		{"lcov_dup_lf", "SF:a.go\nLF:10\nLF:20\nLH:8\nend_of_record\n", false, 0, ""},
		{"lcov_dup_lh", "SF:a.go\nLF:10\nLH:8\nLH:9\nend_of_record\n", false, 0, ""},
		{"lcov_stray_eor", "end_of_record\n", false, 0, ""},
		{"xml_start_tag_only", `<coverage line-rate="1">`, false, 0, ""},
		{"xml_truncated_open", `<`, false, 0, ""},
		{"xml_truncated_child", `<coverage line-rate="1"><packages>`, false, 0, ""},
		{"xml_mismatched_end_tag", `<coverage line-rate="1"><packages></wrong></coverage>`, false, 0, ""},
		{"xml_second_root", `<coverage line-rate="1"></coverage><coverage line-rate="0.2"></coverage>`, false, 0, ""},
		{"xml_trailing_text", `<coverage line-rate="1"></coverage>junk`, false, 0, ""},
		{"xml_trailing_syntax_err", `<coverage line-rate="1"></coverage><!-- unterminated`, false, 0, ""},
		{"xml_leading_text", `<!-- c -->junk<coverage line-rate="1"></coverage>`, false, 0, ""},
		{"xml_missing_attrs", `<coverage></coverage>`, false, 0, ""},
		{"xml_non_coverage_root", `<testsuite tests="1"></testsuite>`, false, 0, ""},
		{"go_total_contradict", "total: (statements) 100%\ntotal: (statements) 20%\n", false, 0, ""},
		{"go_total_duplicate_same", "total: (statements) 100%\ntotal: (statements) 100%\n", false, 0, ""},
		{"go_total_out_of_range", "total: (statements) 150%\n", false, 0, ""},
		{"go_pkg_out_of_range", "ok \tmod/pkg/a\t0.01s\tcoverage: 120.0% of statements\n", false, 0, ""},
		{"go_one_cov_one_notests", "ok \tmod/pkg/a\t0.01s\tcoverage: 90.0% of statements\n? \tmod/pkg/b\t[no test files]\n", false, 0, ""},
		{"unrecognized_junk", "junk", false, 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseCoverage([]byte(tc.input))
			if got.HasCoverage != tc.wantOK {
				t.Fatalf("ParseCoverage(%q) HasCoverage=%v, want %v (got=%+v)", tc.input, got.HasCoverage, tc.wantOK, got)
			}
			if tc.wantOK {
				if got.Format != tc.wantFmt || math.Abs(got.Pct-tc.wantPct) > 1e-6 {
					t.Fatalf("ParseCoverage(%q) = %+v, want fmt=%q pct=%v", tc.input, got, tc.wantFmt, tc.wantPct)
				}
			}
		})
	}

	// File precedence & no-fallback-on-invalid-file vs fallback-on-empty-file.
	dir := t.TempDir()
	validFile := filepath.Join(dir, "valid.lcov")
	invalidFile := filepath.Join(dir, "invalid.xml")
	emptyFile := filepath.Join(dir, "empty.out")
	_ = os.WriteFile(validFile, []byte("SF:a.go\nLF:10000\nLH:7999\nend_of_record\n"), 0o644)
	_ = os.WriteFile(invalidFile, []byte(`<coverage line-rate="1">`), 0o644)
	_ = os.WriteFile(emptyFile, []byte("  \n"), 0o644)
	stdout100 := []byte("total: (statements) 100%\n")

	if got := extractModuleCoverage(validFile, stdout100); !got.HasCoverage || math.Abs(got.Pct-79.99) > 1e-6 || got.Format != "lcov" {
		t.Fatalf("valid file must take precedence over stdout: %+v", got)
	}
	if got := extractModuleCoverage(invalidFile, stdout100); got.HasCoverage {
		t.Fatalf("non-empty invalid MDF_COVERAGE_OUT must not fall back to stdout: %+v", got)
	}
	if got := extractModuleCoverage(emptyFile, stdout100); !got.HasCoverage || got.Pct != 100 || got.Format != "go_cover_output" {
		t.Fatalf("empty MDF_COVERAGE_OUT must fall back to stdout: %+v", got)
	}
}

func TestVerifyJUnitSuiteAccountingAndEmptyScope(t *testing.T) {
	setupRepo := func(t *testing.T) (gitprobe.RepoInfo, config.RepoConfig, gitprobe.ProbeResult) {
		t.Helper()
		repo := makeFakeRepo(t)
		writeFileRel(t, repo.Root, "go.mod", "module example.com/demo\n\ngo 1.23\n")
		writeFileRel(t, repo.Root, "pkg/a/a.go", "package a\n")
		writeFileRel(t, repo.Root, "pkg/b/b.go", "package b\n")
		cfg := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "pr",
			Modules: map[string]config.ModuleConfig{
				"a": {Path: "pkg/a", TestCmd: "go test ./pkg/a"},
				"b": {Path: "pkg/b", TestCmd: "go test ./pkg/b"},
			},
		}
		tr := map[string]gitprobe.TreeEntry{
			"go.mod":     {Mode: "100644", OID: "gm"},
			"pkg/a/a.go": {Mode: "100644", OID: "a1"},
			"pkg/b/b.go": {Mode: "100644", OID: "b1"},
		}
		return repo, cfg, makeProbe(repo, "feat/junit", tr, tr, tr, nil)
	}

	t.Run("B2 mixed suite errors=1 failures=1 with only 1 failure testcase triggers suite_error fallback", func(t *testing.T) {
		repo, cfg, probe := setupRepo(t)
		junit := filepath.Join(t.TempDir(), "mixed.xml")
		xmlBody := `<testsuite name="example.com/demo/pkg/a" tests="2" errors="1" failures="1">
  <testcase classname="example.com/demo/pkg/a" name="TestOne"><failure message="boom"/></testcase>
</testsuite>`
		if err := os.WriteFile(junit, []byte(xmlBody), 0o644); err != nil {
			t.Fatal(err)
		}
		runner := &mockRunner{}
		rep, err := Run(context.Background(), Options{
			Repo:            repo,
			EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"},
			Probe:           probe,
			RerunFailed:     true,
			JUnitPath:       junit,
			Runner:          runner,
		})
		if err != nil || !rep.OK {
			t.Fatalf("mixed suite rerun failed: err=%v rep=%+v", err, rep)
		}
		if len(rep.Modules) != 1 || rep.Modules[0].RerunStrategy != "module_full_test_cmd" || rep.Modules[0].FallbackReason != "suite_level_error" {
			t.Fatalf("B2 violated: expected suite_level_error fallback, got %+v", rep.Modules)
		}
		if rep.Modules[0].PreciseFilter == nil || *rep.Modules[0].PreciseFilter {
			t.Fatalf("expected precise_filter=false, got %+v", rep.Modules[0].PreciseFilter)
		}
		if rep.SuiteComplete || !rep.FullVerifyRequired {
			t.Fatalf("rerun must never claim suite_complete: %+v", rep)
		}
	})

	t.Run("B2 nested testsuite and Go parent+subtest summaries do NOT false-trigger suite_error", func(t *testing.T) {
		repo, cfg, probe := setupRepo(t)
		junit := filepath.Join(t.TempDir(), "nested.xml")
		xmlBody := `<testsuites errors="0" failures="2">
  <testsuite name="all" errors="0" failures="2">
    <testsuite name="example.com/demo/pkg/a" errors="0" failures="2">
      <testcase classname="example.com/demo/pkg/a" name="TestParent"><failure/></testcase>
      <testcase classname="example.com/demo/pkg/a" name="TestParent/Sub"><failure/></testcase>
    </testsuite>
  </testsuite>
</testsuites>`
		if err := os.WriteFile(junit, []byte(xmlBody), 0o644); err != nil {
			t.Fatal(err)
		}
		runner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
			ev := `{"Action":"pass","Package":"example.com/demo/pkg/a","Test":"TestParent/Sub"}` + "\n" +
				`{"Action":"pass","Package":"example.com/demo/pkg/a","Test":"TestParent"}` + "\n"
			return CommandResult{ExitCode: 0, Stdout: []byte(ev)}, nil
		}}
		rep, err := Run(context.Background(), Options{
			Repo:            repo,
			EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"},
			Probe:           probe,
			RerunFailed:     true,
			JUnitPath:       junit,
			Runner:          runner,
		})
		if err != nil || !rep.OK {
			t.Fatalf("nested summary rerun failed: err=%v rep=%+v", err, rep)
		}
		if rep.Modules[0].RerunStrategy != "targeted_argv" || rep.Modules[0].PreciseFilter == nil || !*rep.Modules[0].PreciseFilter {
			t.Fatalf("B2 violated: nested summary caused false suite_error fallback: %+v", rep.Modules[0])
		}
	})

	t.Run("B2 root testsuites errors=1 without child suites fails ERR_INVALID_USAGE", func(t *testing.T) {
		repo, cfg, probe := setupRepo(t)
		junit := filepath.Join(t.TempDir(), "root-err.xml")
		_ = os.WriteFile(junit, []byte(`<testsuites errors="1"/>`), 0o644)
		_, err := Run(context.Background(), Options{
			Repo:            repo,
			EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"},
			Probe:           probe,
			RerunFailed:     true,
			JUnitPath:       junit,
			Modules:         []string{"b"}, // even with valid --module filter!
			Runner:          &mockRunner{},
		})
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	})

	t.Run("B3 legal empty zero-failure JUnit, all-passed cache, and valid --module filter empty scope succeed 0ms with zero store writes", func(t *testing.T) {
		repo, cfg, probe := setupRepo(t)
		// Case 1: Legal zero-failure JUnit
		junitZero := filepath.Join(t.TempDir(), "zero.xml")
		_ = os.WriteFile(junitZero, []byte(`<testsuite name="example.com/demo/pkg/a" tests="3" failures="0" errors="0"><testcase name="TestOK"/></testsuite>`), 0o644)
		before := testutil.SnapshotDir(t, repo.Root)
		r1 := &mockRunner{}
		rep1, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe,
			RerunFailed: true, JUnitPath: junitZero, Runner: r1,
		})
		if err != nil || !rep1.OK || !rep1.EmptyScope || rep1.DispatchedCommands != 0 || rep1.SuiteComplete || !rep1.FullVerifyRequired || len(r1.Calls()) != 0 {
			t.Fatalf("B3 zero-failure JUnit failed: err=%v rep=%+v", err, rep1)
		}
		testutil.AssertRepoUnchanged(t, repo.Root, before)

		// Case 2: Valid failure in module a, filtered with --module b -> 0ms empty scope & zero store writes
		junitA := filepath.Join(t.TempDir(), "fail-a.xml")
		_ = os.WriteFile(junitA, []byte(`<testsuite name="example.com/demo/pkg/a" failures="1"><testcase classname="example.com/demo/pkg/a" name="TestA"><failure/></testcase></testsuite>`), 0o644)
		r2 := &mockRunner{}
		rep2, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe,
			RerunFailed: true, JUnitPath: junitA, Modules: []string{"b"}, Runner: r2,
		})
		if err != nil || !rep2.OK || !rep2.EmptyScope || !rep2.NarrowDiagnostic || rep2.DispatchedCommands != 0 || rep2.SuiteComplete || !rep2.FullVerifyRequired {
			t.Fatalf("B3 filtered empty scope failed: err=%v rep=%+v", err, rep2)
		}
		testutil.AssertRepoUnchanged(t, repo.Root, before)

		// Case 3: Existing verify_cache all passed -> 0ms empty scope, cache untouched
		st, _ := store.Open(repo.CommonDir, "feat-junit")
		raw, _ := json.Marshal(VerifyCache{Version: 1, Modules: map[string]ModuleCacheEntry{
			"a": {Status: "passed", Selection: "*", InputDigest: "d1"},
		}})
		_, _ = st.UpdateSection(verifySectionName, func(json.RawMessage, bool) (json.RawMessage, error) { return raw, nil })
		beforeCache := testutil.SnapshotDir(t, repo.Root)
		rep3, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe,
			RerunFailed: true, Runner: &mockRunner{},
		})
		if err != nil || !rep3.OK || !rep3.EmptyScope || rep3.DispatchedCommands != 0 || rep3.SuiteComplete || !rep3.FullVerifyRequired {
			t.Fatalf("B3 all-passed cache failed: err=%v rep=%+v", err, rep3)
		}
		testutil.AssertRepoUnchanged(t, repo.Root, beforeCache)
	})

	t.Run("B3 unmapped failure or corrupted/missing inputs fail ERR_INVALID_USAGE even with valid --module", func(t *testing.T) {
		repo, cfg, probe := setupRepo(t)
		badCases := []struct {
			name string
			body string
		}{
			{"corrupted_xml", `<testsuite><broken`},
			{"wrong_root", `<report><testcase name="T"><failure/></testcase></report>`},
			{"negative_errors", `<testsuite name="pkg/a" errors="-1"/>`},
			{"non_int_failures", `<testsuite name="pkg/a" failures="abc"/>`},
			{"unmapped_failure", `<testsuite name="example.com/other/unknown" failures="1"><testcase classname="example.com/other/unknown" name="TestX"><failure/></testcase></testsuite>`},
		}
		for _, bc := range badCases {
			t.Run(bc.name, func(t *testing.T) {
				p := filepath.Join(t.TempDir(), bc.name+".xml")
				_ = os.WriteFile(p, []byte(bc.body), 0o644)
				_, err := Run(context.Background(), Options{
					Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe,
					RerunFailed: true, JUnitPath: p, Modules: []string{"b"}, Runner: &mockRunner{},
				})
				testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
			})
		}

		// Deleted module failed entry in verify_cache -> ERR_INVALID_USAGE even with --module b.
		st, _ := store.Open(repo.CommonDir, "feat-junit")
		raw, _ := json.Marshal(VerifyCache{Version: 1, Modules: map[string]ModuleCacheEntry{
			"deleted_mod": {Status: "failed", FailedStep: "test", SuiteError: true},
		}})
		_, _ = st.UpdateSection(verifySectionName, func(json.RawMessage, bool) (json.RawMessage, error) { return raw, nil })
		_, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe,
			RerunFailed: true, Modules: []string{"b"}, Runner: &mockRunner{},
		})
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

		// Corrupted inner verify section -> ERR_INVALID_USAGE.
		_, _ = st.UpdateSection(verifySectionName, func(json.RawMessage, bool) (json.RawMessage, error) {
			return json.RawMessage(`"not-an-object"`), nil
		})
		_, err = Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe,
			RerunFailed: true, Runner: &mockRunner{},
		})
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	})
}

func TestVerifyGoTestJSONTargetPassAndFallbacks(t *testing.T) {
	setup := func(t *testing.T, testCmd string) (gitprobe.RepoInfo, config.RepoConfig, gitprobe.ProbeResult) {
		t.Helper()
		repo := makeFakeRepo(t)
		writeFileRel(t, repo.Root, "go.mod", "module example.com/demo\n\ngo 1.23\n")
		writeFileRel(t, repo.Root, "pkg/a/a.go", "package a\n")
		cfg := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "pr",
			Modules: map[string]config.ModuleConfig{
				"a": {Path: "pkg/a", TestCmd: testCmd},
			},
		}
		tr := map[string]gitprobe.TreeEntry{"go.mod": {Mode: "100644", OID: "g"}, "pkg/a/a.go": {Mode: "100644", OID: "a1"}}
		return repo, cfg, makeProbe(repo, "feat/b1", tr, tr, tr, nil)
	}

	t.Run("B1 targeted_argv splits subtest segments, unsets MDF_RERUN_TESTS, handles >64KB JSON lines", func(t *testing.T) {
		t.Setenv("MDF_RERUN_TESTS", "stale_value")
		repo, cfg, probe := setup(t, "CGO_ENABLED=0 go test -test.count=1 ./pkg/a")
		junit := filepath.Join(t.TempDir(), "sub.xml")
		xmlBody := `<testsuite name="example.com/demo/pkg/a" failures="3">
  <testcase classname="example.com/demo/pkg/a" name="TestA"><failure/></testcase>
  <testcase classname="example.com/demo/pkg/a" name="TestB"><failure/></testcase>
  <testcase classname="example.com/demo/pkg/a" name="TestParent/Sub_[x+y]$;|^'&quot;/Leaf#01"><failure/></testcase>
</testsuite>`
		_ = os.WriteFile(junit, []byte(xmlBody), 0o644)

		bigLog := strings.Repeat("x", 80*1024)
		runner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
			if spec.ShellCmd != "" || len(spec.Argv) < 6 {
				t.Errorf("expected direct Argv execution, got %+v", spec)
			}
			if spec.Argv[0] != "go" || spec.Argv[1] != "test" || spec.Argv[2] != "-json" || spec.Argv[3] != "-count=1" || spec.Argv[4] != "-run" {
				t.Errorf("unexpected argv prefix: %v", spec.Argv)
			}
			if _, has := envLookup(spec.Env, "MDF_RERUN_TESTS"); has {
				t.Errorf("MDF_RERUN_TESTS must be unset for targeted_argv")
			}
			if strings.Contains(spec.Argv[5], "/") {
				ev := fmt.Sprintf(`{"Action":"output","Package":"example.com/demo/pkg/a","Test":"TestParent/Sub_[x+y]$;|^'\"/Leaf#01","Output":%q}`+"\n"+
					`{"Action":"pass","Package":"example.com/demo/pkg/a","Test":"TestParent/Sub_[x+y]$;|^'\"/Leaf#01"}`+"\n", bigLog)
				return CommandResult{ExitCode: 0, Stdout: []byte(ev)}, nil
			}
			ev := `{"Action":"pass","Package":"example.com/demo/pkg/a","Test":"TestA"}` + "\n" +
				`{"Action":"pass","Package":"example.com/demo/pkg/a","Test":"TestB"}` + "\n"
			return CommandResult{ExitCode: 0, Stdout: []byte(ev)}, nil
		}}
		rep, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe,
			RerunFailed: true, JUnitPath: junit, Runner: runner,
		})
		if err != nil || !rep.OK {
			t.Fatalf("targeted rerun failed: err=%v rep=%+v", err, rep)
		}
		if len(runner.Calls()) != 2 {
			t.Fatalf("expected 2 targeted calls (merged top-level + subtest), got %d", len(runner.Calls()))
		}
	})

	t.Run("B1 multi-target missing one, deleted subtest with passing parent, and t.Skip all fail rerun_target_not_passed", func(t *testing.T) {
		cases := []struct {
			name   string
			xml    string
			events string
		}{
			{
				name: "multi_target_missing_TestB",
				xml: `<testsuite name="example.com/demo/pkg/a" failures="2">
  <testcase classname="example.com/demo/pkg/a" name="TestA"><failure/></testcase>
  <testcase classname="example.com/demo/pkg/a" name="TestB"><failure/></testcase>
</testsuite>`,
				events: `{"Action":"pass","Package":"example.com/demo/pkg/a","Test":"TestA"}` + "\n",
			},
			{
				name: "deleted_subtest_only_parent_passes",
				xml: `<testsuite name="example.com/demo/pkg/a" failures="2">
  <testcase classname="example.com/demo/pkg/a" name="TestParent"><failure/></testcase>
  <testcase classname="example.com/demo/pkg/a" name="TestParent/SubDeleted"><failure/></testcase>
</testsuite>`,
				events: `{"Action":"pass","Package":"example.com/demo/pkg/a","Test":"TestParent"}` + "\n",
			},
			{
				name: "skip_spoof_pass",
				xml: `<testsuite name="example.com/demo/pkg/a" failures="1">
  <testcase classname="example.com/demo/pkg/a" name="TestSkipped"><failure/></testcase>
</testsuite>`,
				events: `{"Action":"skip","Package":"example.com/demo/pkg/a","Test":"TestSkipped"}` + "\n",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				repo, cfg, probe := setup(t, "go test ./pkg/a")
				junit := filepath.Join(t.TempDir(), tc.name+".xml")
				_ = os.WriteFile(junit, []byte(tc.xml), 0o644)
				runner := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
					return CommandResult{ExitCode: 0, Stdout: []byte(tc.events)}, nil
				}}
				rep, err := Run(context.Background(), Options{
					Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe,
					RerunFailed: true, JUnitPath: junit, Runner: runner,
				})
				testutil.AssertErrCode(t, err, ErrVerifyFailed)
				if rep.Modules[0].Reason != "rerun_target_not_passed" || len(rep.Modules[0].UnpassedTargets) == 0 {
					t.Fatalf("expected rerun_target_not_passed with unpassed targets, got %+v", rep.Modules[0])
				}
			})
		}
	})

	t.Run("B1 incompatible flags, shell metachars, and non-go commands fall back honestly to module_full_test_cmd", func(t *testing.T) {
		fallbackCmds := []string{
			"go test -run Foo ./pkg/a",
			"go test -skip Bar ./pkg/a",
			"go test -json=false ./pkg/a",
			"go test -C pkg ./pkg/a",
			"PATH=/tmp/x go test ./pkg/a",
			"go test -count=2 ./pkg/a",
			"go test -count 0 ./pkg/a",
			"go test ./pkg/a -- -v",
			"go test ./pkg/a -args -foo",
			"go test -bench . ./pkg/a",
			"go test -fuzz Fuzz ./pkg/a",
			"go test ./pkg/a && echo ok",
			"go test ./pkg/a # comment",
			"go test ./pkg/{a}",
			"pytest tests/a",
		}
		for _, cmdStr := range fallbackCmds {
			t.Run(cmdStr, func(t *testing.T) {
				repo, cfg, probe := setup(t, cmdStr)
				junit := filepath.Join(t.TempDir(), "fb.xml")
				_ = os.WriteFile(junit, []byte(`<testsuite name="example.com/demo/pkg/a" failures="1"><testcase classname="example.com/demo/pkg/a" name="TestA"><failure/></testcase></testsuite>`), 0o644)
				runner := &mockRunner{}
				rep, err := Run(context.Background(), Options{
					Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe,
					RerunFailed: true, JUnitPath: junit, Runner: runner,
				})
				if err != nil || !rep.OK {
					t.Fatalf("fallback run failed: err=%v rep=%+v", err, rep)
				}
				m := rep.Modules[0]
				if m.RerunStrategy != "module_full_test_cmd" || m.PreciseFilter == nil || *m.PreciseFilter || m.FallbackReason != "complex_or_incompatible_test_cmd" {
					t.Fatalf("expected honest fallback for %q, got %+v", cmdStr, m)
				}
				calls := runner.Calls()
				if len(calls) != 1 || calls[0].ShellCmd != cmdStr {
					t.Fatalf("expected original ShellCmd %q, got %+v", cmdStr, calls)
				}
				if v, ok := envLookup(calls[0].Env, "MDF_RERUN_TESTS"); !ok || v != "TestA" {
					t.Fatalf("expected MDF_RERUN_TESTS=TestA in env, got (%q, %v)", v, ok)
				}
			})
		}
	})
}

func TestVerifyHeadCandidateAndStoreEdgeCases(t *testing.T) {
	t.Run("CandidateHead corrupted HEAD config returns ERR_CONFIG_INVALID", func(t *testing.T) {
		repo := makeFakeRepo(t)
		curCfg := config.DefaultRepoConfig()
		hTree := map[string]gitprobe.TreeEntry{".mdf/config.yaml": {Mode: "100644", OID: "bad-h"}}
		wTree := map[string]gitprobe.TreeEntry{".mdf/config.yaml": {Mode: "100644", OID: "ok-w"}}
		probe := makeProbe(repo, "feat/bad-h", map[string]gitprobe.TreeEntry{}, hTree, wTree, map[string][]byte{
			"H:.mdf/config.yaml": []byte("modules:\n  a:\n    path: pkg/a\n    coverage_min: NaN\n"),
		})
		_, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: curCfg, TargetRef: "v4"}, Probe: probe, Candidate: CandidateHead,
		})
		testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
	})

	t.Run("CandidateHead blocks spoofing when W diverged from H on uncached module", func(t *testing.T) {
		repo := makeFakeRepo(t)
		cfg := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "pr",
			Modules: map[string]config.ModuleConfig{"a": {Path: "pkg/a", TestCmd: "echo a"}},
		}
		bTree := map[string]gitprobe.TreeEntry{".mdf/config.yaml": {Mode: "100644", OID: "cfg"}, "pkg/a/a.go": {Mode: "100644", OID: "a0"}}
		hTree := map[string]gitprobe.TreeEntry{".mdf/config.yaml": {Mode: "100644", OID: "cfg"}, "pkg/a/a.go": {Mode: "100644", OID: "a-head"}}
		wTree := map[string]gitprobe.TreeEntry{".mdf/config.yaml": {Mode: "100644", OID: "cfg"}, "pkg/a/a.go": {Mode: "100644", OID: "a-dirty"}}
		probe := makeProbe(repo, "feat/div", bTree, hTree, wTree, nil)
		runner := &mockRunner{}
		rep, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe, Candidate: CandidateHead, Runner: runner,
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if rep.Reason != "worktree_diverged_from_head" || len(runner.Calls()) != 0 {
			t.Fatalf("expected worktree_diverged_from_head with 0 calls, got rep=%+v calls=%d", rep, len(runner.Calls()))
		}
	})

	t.Run("SubmoduleDirty input denies green cache and store blocker returns ERR_INTERNAL", func(t *testing.T) {
		repo := makeFakeRepo(t)
		writeFileRel(t, repo.Root, "pkg/a/sub", "")
		cfg := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "pr",
			Modules: map[string]config.ModuleConfig{"a": {Path: "pkg/a", TestCmd: "echo a"}},
		}
		bTree := map[string]gitprobe.TreeEntry{"pkg/a/sub": {Mode: "160000", OID: "sub0"}}
		wTree := map[string]gitprobe.TreeEntry{"pkg/a/sub": {Mode: "160000", OID: "sub1", SubmoduleDirty: true}}
		probe := makeProbe(repo, "feat/sub", bTree, wTree, wTree, nil)

		rep, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe, Runner: &mockRunner{},
		})
		if err != nil || !rep.OK {
			t.Fatalf("SubmoduleDirty run should still pass business test: err=%v rep=%+v", err, rep)
		}
		if rep.Modules[0].CacheGranted || rep.Modules[0].CacheDenyReason != "dirty_submodule_input" {
			t.Fatalf("expected dirty_submodule_input deny, got %+v", rep.Modules[0])
		}

		// Block <commonDir>/mdf with a regular file -> ERR_INTERNAL.
		if err := os.WriteFile(filepath.Join(repo.CommonDir, "mdf"), []byte("blocker"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err = Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe, Runner: &mockRunner{},
		})
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
	})

	t.Run("postProbe error denies green cache", func(t *testing.T) {
		repo := makeFakeRepo(t)
		writeFileRel(t, repo.Root, "pkg/a/a.go", "package a\n")
		cfg := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "pr",
			Modules: map[string]config.ModuleConfig{"a": {Path: "pkg/a", TestCmd: "echo a"}},
		}
		bTree := map[string]gitprobe.TreeEntry{"pkg/a/a.go": {Mode: "100644", OID: "a0"}}
		wTree := map[string]gitprobe.TreeEntry{"pkg/a/a.go": {Mode: "100644", OID: "a1"}}
		probe := makeProbe(repo, "feat/posterr", bTree, wTree, wTree, nil)

		// Pass a failing GitRunner so postProbe fails deterministically.
		rep, err := Run(context.Background(), Options{
			Repo:            repo,
			EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"},
			Probe:           probe,
			Runner:          &mockRunner{},
			GitRunner:       failingGitRunner{err: errors.New("git probe failed")},
		})
		if err != nil || !rep.OK {
			t.Fatalf("run with postProbe error should report business OK but deny cache: err=%v rep=%+v", err, rep)
		}
		if rep.Modules[0].CacheGranted || rep.Modules[0].CacheDenyReason != "post_probe_error" {
			t.Fatalf("expected post_probe_error cache deny, got %+v", rep.Modules[0])
		}
	})
}

func TestVerifyLintStepJUnitCacheAndBareRerunFlow(t *testing.T) {
	repo := makeFakeRepo(t)
	writeFileRel(t, repo.Root, "go.mod", "module example.com/flow\n\ngo 1.23\n")
	writeFileRel(t, repo.Root, "pkg/a/a.go", "package a\n")
	writeFileRel(t, repo.Root, "pkg/b/b.go", "package b\n")
	cfg := config.RepoConfig{
		Present: true, Trunk: "v4", MergeMode: "pr",
		Modules: map[string]config.ModuleConfig{
			"a": {Path: "pkg/a", LintCmd: "lint-a", TestCmd: "go test ./pkg/a", CoverageCmd: "cov-a", Parallel: true},
			"b": {Path: "pkg/b", TestCmd: "go test ./pkg/b", Parallel: true},
		},
	}
	bTree := map[string]gitprobe.TreeEntry{"go.mod": {Mode: "100644", OID: "g"}, "pkg/a/a.go": {Mode: "100644", OID: "a0"}, "pkg/b/b.go": {Mode: "100644", OID: "b0"}}
	wTree := map[string]gitprobe.TreeEntry{"go.mod": {Mode: "100644", OID: "g"}, "pkg/a/a.go": {Mode: "100644", OID: "a1"}, "pkg/b/b.go": {Mode: "100644", OID: "b1"}}
	probe := makeProbe(repo, "feat/flow", bTree, wTree, wTree, nil)

	// 1. Lint failure stops test & coverage steps (marked not_run).
	lintFail := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
		if spec.ShellCmd == "lint-a" {
			return CommandResult{ExitCode: 1, Stderr: []byte("lint err")}, nil
		}
		return CommandResult{ExitCode: 0}, nil
	}}
	repLint, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe,
		Modules: []string{"a"}, Runner: lintFail,
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if len(repLint.Modules[0].Steps) != 3 || repLint.Modules[0].Steps[0].Status != "failed" || repLint.Modules[0].Steps[1].Status != "not_run" || repLint.Modules[0].Steps[2].Status != "not_run" {
		t.Fatalf("expected lint failed and test/cov not_run, got %+v", repLint.Modules[0].Steps)
	}

	// 2. Test failure writes MDF_JUNIT_XML -> saved in verify_cache -> bare --rerun-failed reads cache & targets exact test!
	testFail := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
		argvStr := strings.Join(spec.Argv, " ")
		if spec.ShellCmd == "go test ./pkg/a" || argvStr == "go test -json ./pkg/a" {
			if jp, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok {
				_ = os.WriteFile(jp, []byte(`<testsuite name="example.com/flow/pkg/a" failures="1"><testcase classname="example.com/flow/pkg/a" name="TestBroken"><failure/></testcase></testsuite>`), 0o644)
			}
			return CommandResult{ExitCode: 1, Stderr: []byte("fail")}, nil
		}
		if spec.ShellCmd == "go test ./pkg/b" || argvStr == "go test -json ./pkg/b" {
			return CommandResult{ExitCode: 1, Stderr: []byte("fail b")}, nil
		}
		return CommandResult{ExitCode: 0}, nil
	}}
	repFail, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe,
		NoFailFast: true, Runner: testFail,
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	failByMod := make(map[string]ModuleReport, len(repFail.Modules))
	for _, m := range repFail.Modules {
		failByMod[m.Name] = m
	}
	if failByMod["a"].FailedTestCount != 1 {
		t.Fatalf("expected module a FailedTestCount=1, got %d", failByMod["a"].FailedTestCount)
	}
	if failByMod["b"].FailedTestCount != 0 {
		t.Fatalf("expected module b without JUnit to have FailedTestCount=0, got %d", failByMod["b"].FailedTestCount)
	}
	if raw, mErr := json.Marshal(failByMod["a"]); mErr != nil ||
		strings.Contains(string(raw), `"failed_tests"`) || strings.Contains(string(raw), `"failed_test_count"`) || strings.Contains(string(raw), `"FailedTestCount"`) {
		t.Fatalf("ModuleReport JSON must omit failed_tests/count fields: err=%v raw=%s", mErr, raw)
	}

	// Bare --rerun-failed (no --junit) with --module a: targets TestBroken via targeted_argv, passes, and preserves failed status in verify_cache!
	rerunPass := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
		return CommandResult{ExitCode: 0, Stdout: []byte(`{"Action":"pass","Package":"example.com/flow/pkg/a","Test":"TestBroken"}` + "\n")}, nil
	}}
	repRerun, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe,
		RerunFailed: true, Modules: []string{"a"}, Runner: rerunPass,
	})
	if err != nil || !repRerun.OK || repRerun.Modules[0].RerunStrategy != "targeted_argv" {
		t.Fatalf("bare rerun from verify_cache failed: err=%v rep=%+v", err, repRerun)
	}
	// Verify verify_cache still marks a as failed (NOT promoted to passed) while recording LastRerun.
	cacheAfter, exists, corrupted, err := readVerifyCache(repo.CommonDir, "feat-flow")
	if err != nil || !exists || corrupted || cacheAfter.Modules["a"].Status != "failed" || cacheAfter.Modules["a"].LastRerun == nil || cacheAfter.Modules["a"].LastRerun.Status != "passed" {
		t.Fatalf("expected Status=failed + LastRerun=passed, got %+v", cacheAfter.Modules["a"])
	}

	// Parallel bare --rerun-failed across both a & b with fail-fast: a fails, b aborted/not_run.
	bStarted := make(chan struct{})
	var bOnce sync.Once
	rerunFF := &mockRunner{fn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
		if len(spec.Argv) > 0 { // module a targeted_argv
			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			select {
			case <-bStarted:
			case <-ctx.Done():
				return CommandResult{ExitCode: -1}, ctx.Err()
			case <-timer.C:
				t.Error("timed out waiting for b fallback runner")
				return CommandResult{ExitCode: -1}, errors.New("timed out waiting for b fallback runner")
			}
			return CommandResult{ExitCode: 1, Stdout: []byte(`{"Action":"fail","Package":"example.com/flow/pkg/a","Test":"TestBroken"}` + "\n")}, nil
		}
		// module b fallback shell cmd
		bOnce.Do(func() { close(bStarted) })
		<-ctx.Done()
		return CommandResult{ExitCode: -1}, ctx.Err()
	}}
	repRFF, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe,
		RerunFailed: true, Jobs: 2, Runner: rerunFF,
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	select {
	case <-bStarted:
	default:
		t.Fatalf("expected module b to enter fallback shell runner before module a failed")
	}
	byName := map[string]ModuleReport{}
	for _, m := range repRFF.Modules {
		byName[m.Name] = m
	}
	if byName["a"].Status != "failed" || byName["b"].Status != "not_run" || byName["b"].Reason != "fail_fast_aborted" || !byName["b"].Dispatched {
		t.Fatalf("expected rerun fail-fast a=failed b=not_run(dispatched), got a=%+v b=%+v", byName["a"], byName["b"])
	}

	// Module with empty test_cmd in --rerun-failed -> ErrVerifyFailed no_runnable_verify_commands.
	cfgNoTest := config.RepoConfig{
		Present: true, Trunk: "v4", MergeMode: "pr",
		Modules: map[string]config.ModuleConfig{
			"a": {Path: "pkg/a", LintCmd: "lint-a"},
			"b": {Path: "pkg/b", TestCmd: "go test ./pkg/b"},
		},
	}
	repNoT, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfgNoTest, TargetRef: "v4"}, Probe: probe,
		RerunFailed: true, Modules: []string{"a"}, Runner: &mockRunner{},
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if repNoT.Reason != "no_runnable_verify_commands" {
		t.Fatalf("expected no_runnable_verify_commands, got %+v", repNoT)
	}
}

func TestVerifySpecialBranchesRunnerAndEdgeParsers(t *testing.T) {
	// 1. Detached HEAD, Unborn HEAD, corrupted store JSON, selection_incomplete cache miss.
	if got := deriveVerifySlug(gitprobe.ProbeResult{Unborn: true, HeadOID: "abcdef1234567890"}); got != "" {
		t.Fatalf("unborn slug = %q, want empty", got)
	}
	if got := deriveVerifySlug(gitprobe.ProbeResult{Detached: true, HeadOID: "abcdef1234567890"}); got != "detached-abcdef123456" {
		t.Fatalf("detached slug = %q", got)
	}
	if got := deriveVerifySlug(gitprobe.ProbeResult{Detached: true, HeadOID: "short"}); got != "" {
		t.Fatalf("short detached slug = %q, want empty", got)
	}
	if got := sanitizeSlug("..."); got != "" {
		t.Fatalf("invalid slug = %q", got)
	}
	if hit, reason := isCacheHit(ModuleCacheEntry{Status: "passed", Selection: "partial"}, true, moduleDigest{Digest: "d"}, 0, false, false); hit || reason != "selection_incomplete" {
		t.Fatalf("expected selection_incomplete, got (%v, %q)", hit, reason)
	}

	// Corrupted outer JSON file on disk -> readVerifyCache reports corrupted=true, updateVerifyCache rebuilds cleanly.
	tmpGit := t.TempDir()
	delivDir := filepath.Join(tmpGit, "mdf", "deliveries")
	_ = os.MkdirAll(delivDir, 0o755)
	_ = os.WriteFile(filepath.Join(delivDir, "corrupt.json"), []byte("{not-json"), 0o644)
	if _, _, cor, err := readVerifyCache(tmpGit, "corrupt"); err != nil || !cor {
		t.Fatalf("expected corrupted=true err=nil, got cor=%v err=%v", cor, err)
	}
	if err := updateVerifyCache(tmpGit, "corrupt", func(c *VerifyCache) {
		c.Modules["x"] = ModuleCacheEntry{Status: "passed", Selection: "*", InputDigest: "d"}
	}); err != nil {
		t.Fatalf("updateVerifyCache rebuild failed: %v", err)
	}

	// 2. ExecCommandRunner real execution: shell ok, shell non-zero, direct argv, cancel, empty spec, mergeProcessEnv, tailOutput.
	r := ExecCommandRunner{}
	resOK, err := r.Run(context.Background(), CommandSpec{Dir: tmpGit, ShellCmd: "echo hello", Env: []string{"FOO=bar", "UNSET_ME"}})
	if err != nil || resOK.ExitCode != 0 || !strings.Contains(string(resOK.Stdout), "hello") {
		t.Fatalf("ExecCommandRunner shell ok failed: err=%v res=%+v", err, resOK)
	}
	resFail, err := r.Run(context.Background(), CommandSpec{Dir: tmpGit, ShellCmd: "echo err >&2; exit 3"})
	if err != nil || resFail.ExitCode != 3 {
		t.Fatalf("ExecCommandRunner shell fail failed: err=%v res=%+v", err, resFail)
	}
	resArgv, err := r.Run(context.Background(), CommandSpec{Dir: tmpGit, Argv: []string{"go", "version"}})
	if err != nil || resArgv.ExitCode != 0 {
		t.Fatalf("ExecCommandRunner argv failed: err=%v res=%+v", err, resArgv)
	}
	if _, err := r.Run(context.Background(), CommandSpec{Dir: tmpGit}); err == nil {
		t.Fatalf("expected error on empty CommandSpec")
	}
	cCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.Run(cCtx, CommandSpec{Dir: tmpGit, ShellCmd: "sleep 5"}); err == nil {
		t.Fatalf("expected context cancel error")
	}
	if tail := tailOutput([]byte("0123456789"), []byte("abcdefghij"), 8); len(tail) != 8 {
		t.Fatalf("tailOutput len = %d, want 8 (%q)", len(tail), tail)
	}

	// 3. Coverage parser edge cases (Cobertura line-rate only, LCOV LH>LF, empty/malformed coverprofile).
	if res := ParseCoverage([]byte(`<coverage line-rate="0.85"></coverage>`)); !res.HasCoverage || res.Pct != 85 || res.Format != "cobertura_xml" {
		t.Fatalf("cobertura line-rate failed: %+v", res)
	}
	if res := ParseCoverage([]byte("SF:a.go\nLF:10\nLH:12\nend_of_record\n")); res.HasCoverage {
		t.Fatalf("LCOV LH>LF must be rejected: %+v", res)
	}
	if res := ParseCoverage([]byte("mode: set\nbad-line\n")); res.HasCoverage {
		t.Fatalf("malformed coverprofile must be rejected: %+v", res)
	}
	if res := ParseCoverage(nil); res.HasCoverage {
		t.Fatalf("empty coverage must be rejected")
	}

	// 4. JUnit parser & mapping edge cases: blank testcase name -> suite_error, dotted classname, root module ".", invalid JSON event line, pkgHint == "" match.
	parsedBlank, err := ParseJUnitBytes([]byte(`<testsuite name="pkg.a" failures="1"><testcase classname="pkg.a.Suite" name="  "><failure/></testcase></testsuite>`))
	if err != nil || len(parsedBlank.SuiteErrors) != 1 {
		t.Fatalf("expected suite_error on blank testcase name, err=%v res=%+v", err, parsedBlank)
	}
	modsDot := map[string]config.ModuleConfig{"root": {Path: "."}, "a": {Path: "pkg/a"}}
	mapped, err := mapJUnitToModules(t.TempDir(), parsedBlank, modsDot)
	if err != nil || mapped["a"] == nil || !mapped["a"].SuiteError {
		t.Fatalf("expected dotted pkg.a mapped to module a with suite_error, err=%v mapped=%+v", err, mapped)
	}
	sum := newGoTestJSONSummary()
	if err := mergeGoTestJSONEvents(&sum, []byte("not json\n")); err == nil {
		t.Fatalf("expected error on non-JSON go test -json line")
	}
	sum2 := newGoTestJSONSummary()
	_ = mergeGoTestJSONEvents(&sum2, []byte(`{"Action":"pass","Package":"p","Test":"TestNoPkg"}`+"\n"))
	if unp := findUnpassedTargets([]FailedTest{{Name: "TestNoPkg"}, {Name: "TestMissing"}}, sum2); len(unp) != 1 || unp[0].Name != "TestMissing" {
		t.Fatalf("unexpected pkgHint=='' unpassed targets: %+v", unp)
	}

	// 5. validateOptions & CheckCache empty/error branches + Plan with diverged CandidateHead warning.
	testutil.AssertErrCode(t, validateOptions(Options{Candidate: "nope"}), errcode.ErrInvalidUsage)
	testutil.AssertErrCode(t, validateOptions(Options{Jobs: -1}), errcode.ErrInvalidUsage)
	testutil.AssertErrCode(t, validateOptions(Options{HasCoverageMin: true, CoverageMin: 150}), errcode.ErrInvalidUsage)
	testutil.AssertErrCode(t, validateOptions(Options{JUnitPath: "a.xml"}), errcode.ErrInvalidUsage)
	testutil.AssertErrCode(t, validateOptions(Options{RerunFailed: true, PlanOnly: true}), errcode.ErrInvalidUsage)
	testutil.AssertErrCode(t, validateOptions(Options{RerunFailed: true, Full: true}), errcode.ErrInvalidUsage)
	testutil.AssertErrCode(t, validateOptions(Options{RerunFailed: true, Candidate: CandidateHead}), errcode.ErrInvalidUsage)

	repo := makeFakeRepo(t)
	cfg := config.RepoConfig{Present: true, Trunk: "v4", MergeMode: "pr", Modules: map[string]config.ModuleConfig{"a": {Path: "pkg/a", TestCmd: "echo a"}}}
	emptyP := makeProbe(repo, "feat/empty", map[string]gitprobe.TreeEntry{}, map[string]gitprobe.TreeEntry{}, map[string]gitprobe.TreeEntry{}, nil)
	if cc, err := CheckCache(Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: emptyP}); err != nil || !cc.EmptyScope || !cc.AllCached {
		t.Fatalf("expected empty CheckCache all cached: err=%v cc=%+v", err, cc)
	}
	if _, err := CheckCache(Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: emptyP, Modules: []string{"nope"}}); err == nil {
		t.Fatalf("expected error on unknown --module in CheckCache")
	}

	divP := makeProbe(repo, "feat/divplan",
		map[string]gitprobe.TreeEntry{".mdf/config.yaml": {Mode: "100644", OID: "cfg"}, "pkg/a/a.go": {Mode: "100644", OID: "a0"}},
		map[string]gitprobe.TreeEntry{".mdf/config.yaml": {Mode: "100644", OID: "cfg"}, "pkg/a/a.go": {Mode: "100644", OID: "a-h"}},
		map[string]gitprobe.TreeEntry{".mdf/config.yaml": {Mode: "100644", OID: "cfg"}, "pkg/a/a.go": {Mode: "100644", OID: "a-w"}},
		nil,
	)
	planDiv, err := Plan(Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: divP, Candidate: CandidateHead})
	if err != nil || !planDiv.OK || len(planDiv.Warnings) == 0 {
		t.Fatalf("expected Plan with diverged CandidateHead to succeed with warning, err=%v rep=%+v", err, planDiv)
	}

	// 6. No-module & no-command-module guidance and CheckCache verify-domain input digests.
	noModCfg := config.RepoConfig{Present: true, Trunk: "v4", MergeMode: "local", Contracts: []string{"api/c.yaml"}}
	bNoMod := map[string]gitprobe.TreeEntry{
		"pkg/a/a.go": {Mode: "100644", OID: "a0"},
		"api/c.yaml": {Mode: "100644", OID: "c0"},
	}
	wNoMod1 := map[string]gitprobe.TreeEntry{
		"pkg/a/a.go": {Mode: "100644", OID: "a1"},
		"api/c.yaml": {Mode: "100644", OID: "c0"},
	}
	wNoModDoc := map[string]gitprobe.TreeEntry{
		"pkg/a/a.go":      {Mode: "100644", OID: "a1"},
		"api/c.yaml":      {Mode: "100644", OID: "c0"},
		"docs/guide.md":   {Mode: "100644", OID: "d1"},
		"changes/item.md": {Mode: "100644", OID: "f1"},
	}
	wNoModDel := map[string]gitprobe.TreeEntry{}
	ccNM1, err := CheckCache(Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: noModCfg, TargetRef: "v4"}, Probe: makeProbe(repo, "feat/nm", bNoMod, wNoMod1, wNoMod1, nil), Candidate: CandidateWorktree})
	ccNMDoc, err2 := CheckCache(Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: noModCfg, TargetRef: "v4"}, Probe: makeProbe(repo, "feat/nm", bNoMod, wNoModDoc, wNoModDoc, nil), Candidate: CandidateWorktree})
	ccNMDel, err3 := CheckCache(Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: noModCfg, TargetRef: "v4"}, Probe: makeProbe(repo, "feat/nm", bNoMod, wNoModDel, wNoModDel, nil), Candidate: CandidateWorktree})
	if err != nil || err2 != nil || err3 != nil || !ccNM1.NoRunnableCommands || ccNM1.InputDigest == "" || ccNM1.InputDigest != ccNMDoc.InputDigest || ccNMDel.InputDigest == ccNM1.InputDigest {
		t.Fatalf("unexpected no-module CheckCache digests: nm1=%+v doc=%+v del=%+v errs=(%v,%v,%v)", ccNM1, ccNMDoc, ccNMDel, err, err2, err3)
	}

	noCmdCfg := config.RepoConfig{Present: true, Trunk: "v4", MergeMode: "local", Modules: map[string]config.ModuleConfig{"a": {Path: "pkg/a"}}}
	wNoCmd2 := map[string]gitprobe.TreeEntry{"pkg/a/a.go": {Mode: "100644", OID: "a2"}, "api/c.yaml": {Mode: "100644", OID: "c0"}}
	repNC, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: noCmdCfg, TargetRef: "v4"}, Probe: makeProbe(repo, "feat/nc", bNoMod, wNoMod1, wNoMod1, nil), Runner: &mockRunner{}})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if repNC.Reason != "no_runnable_verify_commands" || !strings.Contains(err.Error(), "modules: a") || !strings.Contains(err.Error(), ".mdf/config.yaml") {
		t.Fatalf("unexpected no-cmd module error: err=%v rep=%+v", err, repNC)
	}
	ccNC1, err := CheckCache(Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: noCmdCfg, TargetRef: "v4"}, Probe: makeProbe(repo, "feat/nc", bNoMod, wNoMod1, wNoMod1, nil), Candidate: CandidateWorktree})
	ccNCDoc, err2 := CheckCache(Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: noCmdCfg, TargetRef: "v4"}, Probe: makeProbe(repo, "feat/nc", bNoMod, wNoModDoc, wNoModDoc, nil), Candidate: CandidateWorktree})
	ccNC2, err3 := CheckCache(Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: noCmdCfg, TargetRef: "v4"}, Probe: makeProbe(repo, "feat/nc", bNoMod, wNoCmd2, wNoCmd2, nil), Candidate: CandidateWorktree})
	if err != nil || err2 != nil || err3 != nil || !ccNC1.NoRunnableCommands || len(ccNC1.Modules) != 1 || ccNC1.Modules[0].InputDigest == "" || ccNC1.Modules[0].InputDigest != ccNCDoc.Modules[0].InputDigest || ccNC2.Modules[0].InputDigest == ccNC1.Modules[0].InputDigest {
		t.Fatalf("unexpected no-cmd module CheckCache digests: nc1=%+v doc=%+v nc2=%+v errs=(%v,%v,%v)", ccNC1, ccNCDoc, ccNC2, err, err2, err3)
	}
}

func TestVerifyMixedNoCommandCoverageAndGates(t *testing.T) {
	byName := func(mods []ModuleReport) map[string]ModuleReport {
		m := make(map[string]ModuleReport, len(mods))
		for _, mr := range mods {
			m[mr.Name] = mr
		}
		return m
	}

	// 1. Independent A (cmd) + B (no cmd): Plan warns, seeded valid A hits cache (0 dispatches) while B fails,
	//    stale fake-green B cache is rejected by CheckCache & purged by Run, and A-failing + B-uncovered reports verify_failed + guidance.
	t.Run("independent_mixed_and_stale_cache_purge", func(t *testing.T) {
		repo := makeFakeRepo(t)
		cfg := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "local",
			Modules: map[string]config.ModuleConfig{
				"a": {Path: "pkg/a", TestCmd: "echo a"},
				"b": {Path: "pkg/b"},
			},
		}
		bTree := map[string]gitprobe.TreeEntry{
			"pkg/a/a.go": {Mode: "100644", OID: "a0"},
			"pkg/b/b.go": {Mode: "100644", OID: "b0"},
		}
		wTree := map[string]gitprobe.TreeEntry{
			"pkg/a/a.go": {Mode: "100644", OID: "a1"},
			"pkg/b/b.go": {Mode: "100644", OID: "b1"},
		}
		probe := makeProbe(repo, "feat/mix", bTree, wTree, wTree, nil)
		eff := config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}

		plan, err := Plan(Options{Repo: repo, EffectiveConfig: eff, Probe: probe})
		if err != nil || !plan.OK || plan.Reason != "no_runnable_verify_commands" || len(plan.Waves) != 1 || len(plan.Waves[0]) != 1 || plan.Waves[0][0] != "a" || len(plan.Warnings) == 0 {
			t.Fatalf("unexpected mixed plan: err=%v plan=%+v", err, plan)
		}
		pm := byName(plan.Modules)

		// Seed both valid A cache AND stale fake-green B cache (simulating pre-fix cache).
		if err := updateVerifyCache(repo.CommonDir, "feat-mix", func(c *VerifyCache) {
			c.Modules["a"] = ModuleCacheEntry{Status: "passed", Selection: "*", InputDigest: pm["a"].InputDigest}
			c.Modules["b"] = ModuleCacheEntry{Status: "passed", Selection: "*", InputDigest: pm["b"].InputDigest}
		}); err != nil {
			t.Fatal(err)
		}
		cc, err := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateWorktree})
		if err != nil || cc.AllCached || !cc.NoRunnableCommands || strings.Join(cc.MissingModules, ",") != "b" {
			t.Fatalf("CheckCache must reject stale fake-green B while keeping A cached: err=%v cc=%+v", err, cc)
		}

		// Run: A hits cache (0 dispatches), B fails ERR_VERIFY_FAILED with config guidance, and stale fake B is purged!
		rHit := &mockRunner{}
		repHit, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Runner: rHit})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if repHit.Reason != "no_runnable_verify_commands" || repHit.DispatchedCommands != 0 || len(rHit.Calls()) != 0 || !strings.Contains(err.Error(), "modules: b") || !strings.Contains(err.Error(), ".mdf/config.yaml") {
			t.Fatalf("unexpected mixed run with cached A: err=%v rep=%+v calls=%d", err, repHit, len(rHit.Calls()))
		}
		mh := byName(repHit.Modules)
		if !mh["a"].CacheHit || mh["b"].Status != "failed" || mh["b"].CacheGranted || mh["b"].Dispatched {
			t.Fatalf("unexpected mixed modules: a=%+v b=%+v", mh["a"], mh["b"])
		}
		cachePurged, _, _, _ := readVerifyCache(repo.CommonDir, "feat-mix")
		if cachePurged.Modules["a"].Status != "passed" {
			t.Fatalf("expected valid cache for A preserved: %+v", cachePurged)
		}
		if _, stillHasB := cachePurged.Modules["b"]; stillHasB {
			t.Fatalf("Run must purge stale fake-green B from verify_cache: %+v", cachePurged.Modules["b"])
		}

		// Runnable A failing + uncovered B -> rep.Reason == "verify_failed" AND error includes config guidance for B.
		rFail := &mockRunner{fn: func(context.Context, CommandSpec) (CommandResult, error) {
			return CommandResult{ExitCode: 1, Stderr: []byte("boom")}, nil
		}}
		repFail, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, NoCache: true, Runner: rFail})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if repFail.Reason != "verify_failed" || !strings.Contains(err.Error(), "modules: b") {
			t.Fatalf("expected verify_failed + guidance for B, got err=%v rep=%+v", err, repFail)
		}
	})

	// 2. Wrong dependency direction (B depends_on A), coverage_min non-waiver, extra_inputs non-waiver,
	//    and passive container parent (catch-all root path='.' without commands) positive vs negative boundary.
	t.Run("non_covering_boundaries", func(t *testing.T) {
		mods := map[string]config.ModuleConfig{
			"a":        {Path: "pkg/a", TestCmd: "echo a"},
			"b":        {Path: "pkg/b", DependsOn: []string{"a"}},
			"c":        {Path: "pkg/c", DependsOn: []string{"d"}, TestCmd: "echo c", ExtraInputs: []string{"docs/shared.md"}},
			"d":        {Path: "pkg/d", ExtraInputs: []string{"docs/shared.md"}},
			"d_biz":    {Path: "pkg/dbiz", ExtraInputs: []string{"scripts/shared.sh"}},
			"e":        {Path: "pkg/e", ExtraInputs: []string{"docs/other.md"}},
			"c2":       {Path: "pkg/c2", DependsOn: []string{"e"}, TestCmd: "echo c2"},
			"cov":      {Path: "pkg/cov", CoverageMin: 80},
			"root":     {Path: ".", TestCmd: "echo root"},
			"root_doc": {Path: ".", TestCmd: "echo root", ExtraInputs: []string{"docs/shared.md"}},
			"root_dot": {Path: ".", TestCmd: "echo root", ExtraInputs: []string{"."}},
		}
		rcBase := resolvedContext{candCfg: config.RepoConfig{Modules: mods}}
		// B depends_on A -> A does NOT cover B!
		cov1, uncov1 := classifyTargetCoverage(Options{}, rcBase, []string{"a", "b"})
		if len(cov1) != 0 || strings.Join(uncov1, ",") != "b" {
			t.Fatalf("B depends_on A must remain uncovered: cov=%v uncov=%v", cov1, uncov1)
		}
		// C depends_on D with matching ExtraInputs -> C covers D; C2 without E's ExtraInputs -> E uncovered.
		cov2, uncov2 := classifyTargetCoverage(Options{}, rcBase, []string{"c", "c2", "d", "e"})
		if strings.Join(cov2["d"], ",") != "c" || strings.Join(uncov2, ",") != "e" {
			t.Fatalf("extra_inputs boundary unexpected: cov=%v uncov=%v", cov2, uncov2)
		}
		// Root path="." covers non-isolated extra_inputs (scripts/shared.sh) and explicit isolated extra_inputs (root_doc),
		// but MUST NOT implicitly cover isolated docs/shared.md via path="." or extra_inputs=["."] (anti-false-green).
		covRootBiz, uncovRootBiz := classifyTargetCoverage(Options{}, rcBase, []string{"d_biz", "root"})
		if strings.Join(covRootBiz["d_biz"], ",") != "root" || len(uncovRootBiz) != 0 {
			t.Fatalf("root path='.' must cover non-isolated extra_inputs: cov=%v uncov=%v", covRootBiz, uncovRootBiz)
		}
		covRootIso, uncovRootIso := classifyTargetCoverage(Options{}, rcBase, []string{"d", "root"})
		if len(covRootIso) != 0 || strings.Join(uncovRootIso, ",") != "d" {
			t.Fatalf("root path='.' without extra_inputs must not implicitly cover isolated extra_inputs: cov=%v uncov=%v", covRootIso, uncovRootIso)
		}
		covRootDot, uncovRootDot := classifyTargetCoverage(Options{}, rcBase, []string{"d", "root_dot"})
		if len(covRootDot) != 0 || strings.Join(uncovRootDot, ",") != "d" {
			t.Fatalf("extra_inputs=['.'] must not implicitly cover isolated extra_inputs: cov=%v uncov=%v", covRootDot, uncovRootDot)
		}
		covRootDoc, uncovRootDoc := classifyTargetCoverage(Options{}, rcBase, []string{"d", "root_doc"})
		if strings.Join(covRootDoc["d"], ",") != "root_doc" || len(uncovRootDoc) != 0 {
			t.Fatalf("root with explicit docs/shared.md extra_inputs must cover d: cov=%v uncov=%v", covRootDoc, uncovRootDoc)
		}
		// Positive coverage_min on cov or CLI --coverage-min > 0 must NOT be waived by root.
		cov3, uncov3 := classifyTargetCoverage(Options{}, rcBase, []string{"cov", "root"})
		if len(cov3) != 0 || strings.Join(uncov3, ",") != "cov" {
			t.Fatalf("coverage_min > 0 must not be waived: cov=%v uncov=%v", cov3, uncov3)
		}
		cov4, uncov4 := classifyTargetCoverage(Options{CoverageMin: 50, HasCoverageMin: true}, rcBase, []string{"b", "root"})
		if len(cov4) != 0 || strings.Join(uncov4, ",") != "b" {
			t.Fatalf("CLI --coverage-min > 0 must not be waived: cov=%v uncov=%v", cov4, uncov4)
		}

		// Passive catch-all root (path='.', no cmd) + runnable sub-module api (path='pkg/api'):
		//   - Editing only pkg/api/a.go (+ isolated docs) -> root is passively covered by api (no fake cache).
		//   - Editing root-only cmd/tool.go alongside pkg/api/a.go -> root is UNCOVERED and fails ERR_VERIFY_FAILED!
		repo := makeFakeRepo(t)
		parentCfg := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "local",
			Modules: map[string]config.ModuleConfig{
				"root": {Path: "."},
				"api":  {Path: "pkg/api", TestCmd: "echo api"},
			},
		}
		bP := map[string]gitprobe.TreeEntry{
			".mdf/config.yaml": {Mode: "100644", OID: "cfg"},
			"pkg/api/a.go":     {Mode: "100644", OID: "a0"},
		}
		wSubOnly := map[string]gitprobe.TreeEntry{
			".mdf/config.yaml": {Mode: "100644", OID: "cfg"},
			"pkg/api/a.go":     {Mode: "100644", OID: "a1"},
			"docs/guide.md":    {Mode: "100644", OID: "d1"},
		}
		wRootOwn := map[string]gitprobe.TreeEntry{
			".mdf/config.yaml": {Mode: "100644", OID: "cfg"},
			"pkg/api/a.go":     {Mode: "100644", OID: "a1"},
			"cmd/tool.go":      {Mode: "100644", OID: "t1"},
		}
		effP := config.EffectiveConfig{Repo: parentCfg, TargetRef: "v4"}
		repSub, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: effP, Probe: makeProbe(repo, "feat/sub", bP, wSubOnly, wSubOnly, nil), Runner: &mockRunner{}})
		if err != nil || !repSub.OK || repSub.DispatchedCommands != 1 || byName(repSub.Modules)["root"].Status != "covered" || byName(repSub.Modules)["root"].Reason != "covered_by:api" {
			t.Fatalf("passive container root with only sub-module diff failed: err=%v rep=%+v", err, repSub)
		}
		repRootOwn, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: effP, Probe: makeProbe(repo, "feat/rootown", bP, wRootOwn, wRootOwn, nil), Runner: &mockRunner{}})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if repRootOwn.Reason != "no_runnable_verify_commands" || !strings.Contains(err.Error(), "modules: root") {
			t.Fatalf("root-owned non-sub-module diff must fail uncovered root: err=%v rep=%+v", err, repRootOwn)
		}
	})

	// 3. Legitimate shared suite (root path=".") & downstream consumer (C depends_on B):
	//    pass via coverer without writing fake B cache; coverer failure marks B not_run.
	t.Run("shared_suite_and_downstream_consumer", func(t *testing.T) {
		repo := makeFakeRepo(t)
		cfg := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "local",
			Modules: map[string]config.ModuleConfig{
				"b": {Path: "pkg/b"},
				"c": {Path: "pkg/c", DependsOn: []string{"b"}, TestCmd: "echo c"},
			},
		}
		bTree := map[string]gitprobe.TreeEntry{"pkg/b/b.go": {Mode: "100644", OID: "b0"}, "pkg/c/c.go": {Mode: "100644", OID: "c0"}}
		wTree := map[string]gitprobe.TreeEntry{"pkg/b/b.go": {Mode: "100644", OID: "b1"}, "pkg/c/c.go": {Mode: "100644", OID: "c0"}}
		probe := makeProbe(repo, "feat/dep", bTree, wTree, wTree, nil)
		eff := config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}

		// Before run: CheckCache sees c missing, b covering_module_uncached, NoRunnableCommands=false.
		cc0, err := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateWorktree})
		if err != nil || cc0.AllCached || cc0.NoRunnableCommands || strings.Join(cc0.MissingModules, ",") != "c" {
			t.Fatalf("unexpected pre-run CheckCache: err=%v cc=%+v", err, cc0)
		}
		// Failing coverer c -> b must NOT be reported as covered.
		repFail, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Runner: &mockRunner{fn: func(context.Context, CommandSpec) (CommandResult, error) {
			return CommandResult{ExitCode: 1}, nil
		}}})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		mf := byName(repFail.Modules)
		if mf["b"].Status != "not_run" || mf["b"].Reason != "covering_module_not_passed" {
			t.Fatalf("failed coverer must mark b not_run: %+v", mf["b"])
		}
		// Passing coverer c -> b reported covered_by:c, never written to verify_cache!
		repOK, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Runner: &mockRunner{}})
		if err != nil || !repOK.OK || repOK.DispatchedCommands != 1 {
			t.Fatalf("downstream coverer run failed: err=%v rep=%+v", err, repOK)
		}
		mok := byName(repOK.Modules)
		if mok["b"].Status != "covered" || mok["b"].Reason != "covered_by:c" || mok["b"].CacheGranted {
			t.Fatalf("unexpected covered b report: %+v", mok["b"])
		}
		cacheDep, _, _, _ := readVerifyCache(repo.CommonDir, "feat-dep")
		if _, hasB := cacheDep.Modules["b"]; hasB {
			t.Fatalf("covered b must not write fake passed entry into verify_cache: %+v", cacheDep.Modules["b"])
		}
		// Seed valid cached c -> CheckCache AllCached=true and b reported covered_by:c!
		if err := updateVerifyCache(repo.CommonDir, "feat-dep", func(c *VerifyCache) {
			c.Modules["c"] = ModuleCacheEntry{Status: "passed", Selection: "*", InputDigest: mok["c"].InputDigest}
		}); err != nil {
			t.Fatal(err)
		}
		cc1, err := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateWorktree})
		if err != nil || !cc1.AllCached || byName(cc1.Modules)["b"].Status != "covered" {
			t.Fatalf("post-run CheckCache should pass via cached c: err=%v cc=%+v", err, cc1)
		}
		// Hot Run with cached c -> 0 dispatches and b stays covered!
		repHot, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Runner: &mockRunner{}})
		if err != nil || !repHot.OK || repHot.DispatchedCommands != 0 || byName(repHot.Modules)["b"].Status != "covered" {
			t.Fatalf("hot run with cached c failed: err=%v rep=%+v", err, repHot)
		}
		// Narrow --module b alone (without c) must fail with no_runnable_verify_commands!
		_, err = Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Modules: []string{"b"}, Runner: &mockRunner{}})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
	})

	// 4. CE1 paired regression: command-less root (a_root, sorted before b/c) + command-less lib b + runnable downstream c (depends_on: b).
	//    Editing only b covers both b and a_root via c without fake cache and hits c cache on rerun;
	//    root-exclusive business file, independent uncovered d, failing c, or uncovered b extra_inputs must all stay blocked.
	t.Run("passive_container_via_downstream_consumer", func(t *testing.T) {
		repo := makeFakeRepo(t)
		cfg := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "local",
			Modules: map[string]config.ModuleConfig{
				"a_root": {Path: "."},
				"b":      {Path: "pkg/b"},
				"c":      {Path: "pkg/c", DependsOn: []string{"b"}, TestCmd: "echo c"},
				"d":      {Path: "pkg/d"},
			},
		}
		eff := config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}
		bTree := map[string]gitprobe.TreeEntry{
			".mdf/config.yaml": {Mode: "100644", OID: "cfg"},
			"pkg/b/b.go":       {Mode: "100644", OID: "b0"},
			"pkg/c/c.go":       {Mode: "100644", OID: "c0"},
			"pkg/d/d.go":       {Mode: "100644", OID: "d0"},
			"cmd/tool.go":      {Mode: "100644", OID: "t0"},
		}
		withFile := func(src map[string]gitprobe.TreeEntry, k, oid string) map[string]gitprobe.TreeEntry {
			dst := make(map[string]gitprobe.TreeEntry, len(src)+1)
			for p, e := range src {
				dst[p] = e
			}
			dst[k] = gitprobe.TreeEntry{Mode: "100644", OID: oid}
			return dst
		}
		wBOnly := withFile(bTree, "pkg/b/b.go", "b1")
		probeB := makeProbe(repo, "feat/ce1", bTree, wBOnly, wBOnly, nil)

		// Failing c must mark both b and a_root not_run with no green cache.
		repCFail, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probeB, Runner: &mockRunner{fn: func(context.Context, CommandSpec) (CommandResult, error) {
			return CommandResult{ExitCode: 1}, nil
		}}})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		mcf := byName(repCFail.Modules)
		if mcf["b"].Status != "not_run" || mcf["a_root"].Status != "not_run" || mcf["a_root"].Reason != "covering_module_not_passed" {
			t.Fatalf("failing c must block both b and a_root: %+v", mcf)
		}

		// Passing c covers both b and a_root (independent of alphabetical order) and only caches c.
		repOK, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probeB, Runner: &mockRunner{}})
		if err != nil || !repOK.OK || repOK.DispatchedCommands != 1 {
			t.Fatalf("CE1 passing run failed: err=%v rep=%+v", err, repOK)
		}
		mok := byName(repOK.Modules)
		if mok["b"].Status != "covered" || mok["b"].Reason != "covered_by:c" || mok["b"].CacheGranted ||
			mok["a_root"].Status != "covered" || mok["a_root"].Reason != "covered_by:c" || mok["a_root"].CacheGranted {
			t.Fatalf("CE1 modules unexpected: %+v", mok)
		}
		cacheCE1, _, _, _ := readVerifyCache(repo.CommonDir, "feat-ce1")
		if _, hasRoot := cacheCE1.Modules["a_root"]; hasRoot {
			t.Fatalf("covered a_root must not write cache: %+v", cacheCE1.Modules)
		}
		if _, hasB := cacheCE1.Modules["b"]; hasB {
			t.Fatalf("covered b must not write cache: %+v", cacheCE1.Modules)
		}

		// Seed valid cached c -> CheckCache passes and hot Run hits c cache with 0 dispatches & zero repo writes.
		if err := updateVerifyCache(repo.CommonDir, "feat-ce1", func(c *VerifyCache) {
			c.Modules["c"] = ModuleCacheEntry{Status: "passed", Selection: "*", InputDigest: mok["c"].InputDigest}
		}); err != nil {
			t.Fatal(err)
		}
		cc, err := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probeB, Candidate: CandidateWorktree})
		if err != nil || !cc.AllCached || cc.NoRunnableCommands || byName(cc.Modules)["a_root"].Status != "covered" {
			t.Fatalf("CE1 hot CheckCache unexpected: err=%v cc=%+v", err, cc)
		}
		beforeHot := testutil.SnapshotDir(t, repo.Root)
		repHot, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probeB, Runner: &mockRunner{}})
		if err != nil || !repHot.OK || repHot.DispatchedCommands != 0 || byName(repHot.Modules)["a_root"].Status != "covered" {
			t.Fatalf("CE1 hot Run failed: err=%v rep=%+v", err, repHot)
		}
		testutil.AssertRepoUnchanged(t, repo.Root, beforeHot)

		// Negative 1: editing root-exclusive cmd/tool.go alongside b must reject a_root with zero writes (c cached).
		wRootOwn := withFile(wBOnly, "cmd/tool.go", "t1")
		beforeNeg1 := testutil.SnapshotDir(t, repo.Root)
		repRootOwn, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: makeProbe(repo, "feat/ce1", bTree, wRootOwn, wRootOwn, nil), Runner: &mockRunner{}})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if repRootOwn.Reason != "no_runnable_verify_commands" || repRootOwn.DispatchedCommands != 0 || !strings.Contains(err.Error(), "modules: a_root") {
			t.Fatalf("root-exclusive edit alongside b must fail a_root: err=%v rep=%+v", err, repRootOwn)
		}
		testutil.AssertRepoUnchanged(t, repo.Root, beforeNeg1)

		// Negative 2: editing independent uncovered d alongside b must reject both a_root and d with zero writes.
		wIndepD := withFile(wBOnly, "pkg/d/d.go", "d1")
		beforeNeg2 := testutil.SnapshotDir(t, repo.Root)
		repIndepD, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: makeProbe(repo, "feat/ce1", bTree, wIndepD, wIndepD, nil), Runner: &mockRunner{}})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if repIndepD.Reason != "no_runnable_verify_commands" || repIndepD.DispatchedCommands != 0 || !strings.Contains(err.Error(), "modules: a_root, d") {
			t.Fatalf("independent uncovered d alongside b must fail a_root and d: err=%v rep=%+v", err, repIndepD)
		}
		testutil.AssertRepoUnchanged(t, repo.Root, beforeNeg2)

		// Negative 3 (CE15 guard with baseValid=true): b declaring extra_inputs not hashed by c must stay uncovered.
		cfgExtra := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "local",
			Modules: map[string]config.ModuleConfig{
				"a_root": {Path: "."},
				"b":      {Path: "pkg/b", ExtraInputs: []string{"scripts/gen.sh"}},
				"c":      {Path: "pkg/c", DependsOn: []string{"b"}, TestCmd: "echo c"},
			},
		}
		repExtra, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfgExtra, TargetRef: "v4"}, Probe: makeProbe(repo, "feat/ce1-extra", bTree, wBOnly, wBOnly, nil), Runner: &mockRunner{}})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if repExtra.Reason != "no_runnable_verify_commands" || !strings.Contains(err.Error(), "modules: b") {
			t.Fatalf("uncovered b extra_inputs must remain blocked: err=%v rep=%+v", err, repExtra)
		}
	})
}

func TestVerifyHardIsolatedPathsExcludedFromModuleDigests(t *testing.T) {
	cloneEntries := func(src map[string]gitprobe.TreeEntry, extra map[string]gitprobe.TreeEntry) map[string]gitprobe.TreeEntry {
		out := make(map[string]gitprobe.TreeEntry, len(src)+len(extra))
		for k, v := range src {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}

	isolatedEdits := []string{
		"docs/spec.md",
		"changes/unreleased/n.md",
		"AGENTS.md",
		"pkg/a/AGENTS.md",
		"CHANGELOG.md",
		".agents/skills/mdf/SKILL.md",
		".agents/skills/mdf/agents/openai.yaml",
		".agents/skills/mdf/boot.sh",
		".mdf/config.yaml",
	}

	layouts := []struct {
		name      string
		mods      map[string]config.ModuleConfig
		checkMods []string
	}{
		{
			name:      "root",
			mods:      map[string]config.ModuleConfig{"a": {Path: ".", TestCmd: "echo a"}},
			checkMods: []string{"a"},
		},
		{
			name:      "nested",
			mods:      map[string]config.ModuleConfig{"a": {Path: "pkg/a", TestCmd: "echo a"}},
			checkMods: []string{"a"},
		},
		{
			name: "nested_with_dependent",
			mods: map[string]config.ModuleConfig{
				"a": {Path: "pkg/a", TestCmd: "echo a"},
				"b": {Path: "pkg/b", DependsOn: []string{"a"}, TestCmd: "echo b"},
			},
			checkMods: []string{"a", "b"},
		},
	}

	for _, tc := range layouts {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.RepoConfig{Present: true, Trunk: "v4", MergeMode: "local", Modules: tc.mods}
			base := map[string]gitprobe.TreeEntry{
				".mdf/config.yaml": {Mode: "100644", OID: "cfg0"},
				"pkg/a/f.go":       {Mode: "100644", OID: "a0"},
				"pkg/b/f.go":       {Mode: "100644", OID: "b0"},
			}
			wSrc := cloneEntries(base, map[string]gitprobe.TreeEntry{
				"pkg/a/f.go": {Mode: "100644", OID: "a1"},
			})
			bTree := gitprobe.NewTreeView(base)
			partBase := partitionTree(gitprobe.NewTreeView(wSrc), cfg, cfg, true)
			baseDigests := make(map[string]moduleDigest, len(tc.checkMods))
			for _, m := range tc.checkMods {
				baseDigests[m] = computeModuleDigest(m, cfg, cfg, true, bTree, partBase, nil)
				for _, wp := range baseDigests[m].WatchedPaths {
					if scope.IsHardIsolated(wp, false) || wp == ".mdf/config.yaml" {
						t.Fatalf("module %q WatchedPaths leaked isolated/config path %q", m, wp)
					}
				}
			}

			// Sequentially adding/mutating every isolated path (and pin-only config blob) must keep all digests identical.
			cur := cloneEntries(wSrc, nil)
			for i, rel := range isolatedEdits {
				cur[rel] = gitprobe.TreeEntry{Mode: "100644", OID: fmt.Sprintf("iso-%d", i)}
				partCur := partitionTree(gitprobe.NewTreeView(cur), cfg, cfg, true)
				for _, m := range tc.checkMods {
					got := computeModuleDigest(m, cfg, cfg, true, bTree, partCur, nil)
					if got.Digest != baseDigests[m].Digest {
						t.Fatalf("after editing %q, module %q digest drifted: %s != %s", rel, m, got.Digest, baseDigests[m].Digest)
					}
				}
			}

			// CandidateHead must NOT report false worktree_diverged_from_head when W only adds isolated docs.
			repo := makeFakeRepo(t)
			eff := config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}
			wWithDocs := cloneEntries(wSrc, map[string]gitprobe.TreeEntry{
				"docs/spec.md":    {Mode: "100644", OID: "doc1"},
				"pkg/a/AGENTS.md": {Mode: "100644", OID: "ag1"},
			})
			repHead, err := Run(context.Background(), Options{
				Repo:            repo,
				EffectiveConfig: eff,
				Probe:           makeProbe(repo, "feat/head-iso", base, wSrc, wWithDocs, nil),
				Candidate:       CandidateHead,
				Runner:          &mockRunner{},
			})
			if err != nil || !repHead.OK || repHead.Reason == "worktree_diverged_from_head" {
				t.Fatalf("uncommitted isolated docs must not break CandidateHead verify: err=%v rep=%+v", err, repHead)
			}

			// Contrast: non-managed .agents/skills/mdf/rogue.sh or skills/mdf/SKILL.md MUST change root digest.
			if tc.name == "root" {
				for _, biz := range []string{".agents/skills/mdf/rogue.sh", "skills/mdf/SKILL.md"} {
					wBiz := cloneEntries(wSrc, map[string]gitprobe.TreeEntry{biz: {Mode: "100644", OID: "biz1"}})
					got := computeModuleDigest("a", cfg, cfg, true, bTree, partitionTree(gitprobe.NewTreeView(wBiz), cfg, cfg, true), nil)
					if got.Digest == baseDigests["a"].Digest {
						t.Fatalf("non-isolated %q must invalidate root module digest", biz)
					}
				}
			}
		})
	}

	// Paired #103 negative + recovery: root path="." without extra_inputs must not cover command-less d with isolated extra_inputs;
	// adding docs/shared.md to root.ExtraInputs recovers in-place.
	t.Run("root_isolated_extra_inputs_paired_negative_and_recovery", func(t *testing.T) {
		repo := makeFakeRepo(t)
		cfgBad := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "local",
			Modules: map[string]config.ModuleConfig{
				"root": {Path: ".", TestCmd: "echo root"},
				"d":    {Path: "pkg/d", ExtraInputs: []string{"docs/shared.md"}},
			},
		}
		bTree := map[string]gitprobe.TreeEntry{
			".mdf/config.yaml": {Mode: "100644", OID: "c0"},
			"pkg/d/d.go":       {Mode: "100644", OID: "d0"},
			"docs/shared.md":   {Mode: "100644", OID: "s0"},
		}
		wDocOnly := map[string]gitprobe.TreeEntry{
			".mdf/config.yaml": {Mode: "100644", OID: "c0"},
			"pkg/d/d.go":       {Mode: "100644", OID: "d0"},
			"docs/shared.md":   {Mode: "100644", OID: "s1"},
		}
		probeDoc := makeProbe(repo, "feat/root-iso-extra", bTree, wDocOnly, wDocOnly, nil)
		before := testutil.SnapshotDir(t, repo.Root)
		rBad := &mockRunner{}
		repBad, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfgBad, TargetRef: "v4"},
			Probe: probeDoc, Runner: rBad,
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if repBad.Reason != "no_runnable_verify_commands" || len(rBad.Calls()) != 0 {
			t.Fatalf("expected uncovered d failure with 0 dispatches on doc-only edit, got err=%v rep=%+v calls=%d", err, repBad, len(rBad.Calls()))
		}
		testutil.AssertRepoUnchanged(t, repo.Root, before)

		// Also when pkg/d/d.go + docs/shared.md both change (targets=[d, root]), d must STILL be rejected (anti-false-green).
		wBoth := map[string]gitprobe.TreeEntry{
			".mdf/config.yaml": {Mode: "100644", OID: "c0"},
			"pkg/d/d.go":       {Mode: "100644", OID: "d1"},
			"docs/shared.md":   {Mode: "100644", OID: "s1"},
		}
		probeBoth := makeProbe(repo, "feat/root-iso-extra", bTree, wBoth, wBoth, nil)
		rBothBad := &mockRunner{}
		repBothBad, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfgBad, TargetRef: "v4"},
			Probe: probeBoth, Runner: rBothBad,
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if repBothBad.Reason != "no_runnable_verify_commands" {
			t.Fatalf("expected uncovered d failure when both code and isolated extra_inputs change, got err=%v rep=%+v", err, repBothBad)
		}

		cfgOK := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "local",
			Modules: map[string]config.ModuleConfig{
				"root": {Path: ".", ExtraInputs: []string{"docs/shared.md"}, TestCmd: "echo root"},
				"d":    {Path: "pkg/d", ExtraInputs: []string{"docs/shared.md"}},
			},
		}
		rOK := &mockRunner{}
		repOK, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: config.EffectiveConfig{Repo: cfgOK, TargetRef: "v4"},
			Probe: probeBoth, Runner: rOK,
		})
		if err != nil || !repOK.OK || len(rOK.Calls()) != 1 {
			t.Fatalf("in-place recovery with explicit root extra_inputs failed: err=%v rep=%+v calls=%d", err, repOK, len(rOK.Calls()))
		}
		byMod := map[string]ModuleReport{}
		for _, m := range repOK.Modules {
			byMod[m.Name] = m
		}
		if byMod["d"].Status != "covered" || byMod["d"].Reason != "covered_by:root" {
			t.Fatalf("expected d covered_by:root after recovery, got %+v", byMod["d"])
		}
	})

	// Broad extra_inputs: ["."] must ignore isolated docs/config in partitionTree while hashing non-isolated files.
	t.Run("broad_root_extra_inputs_excludes_isolated", func(t *testing.T) {
		cfg := config.RepoConfig{
			Present: true, Trunk: "v4", MergeMode: "local",
			Modules: map[string]config.ModuleConfig{
				"a": {Path: "pkg/a", ExtraInputs: []string{"."}, TestCmd: "echo a"},
			},
		}
		bMap := map[string]gitprobe.TreeEntry{
			".mdf/config.yaml": {Mode: "100644", OID: "c0"},
			"pkg/a/f.go":       {Mode: "100644", OID: "a0"},
			"scripts/gen.sh":   {Mode: "100644", OID: "s0"},
		}
		bTree := gitprobe.NewTreeView(bMap)
		d0 := computeModuleDigest("a", cfg, cfg, true, bTree, partitionTree(bTree, cfg, cfg, true), nil)
		wDoc := cloneEntries(bMap, map[string]gitprobe.TreeEntry{
			"docs/spec.md":     {Mode: "100644", OID: "doc1"},
			".mdf/config.yaml": {Mode: "100644", OID: "c1"},
		})
		dDoc := computeModuleDigest("a", cfg, cfg, true, bTree, partitionTree(gitprobe.NewTreeView(wDoc), cfg, cfg, true), nil)
		if dDoc.Digest != d0.Digest {
			t.Fatalf("extra_inputs=['.'] must not hash isolated docs or .mdf/config.yaml")
		}
		wBiz := cloneEntries(bMap, map[string]gitprobe.TreeEntry{"scripts/gen.sh": {Mode: "100644", OID: "s1"}})
		dBiz := computeModuleDigest("a", cfg, cfg, true, bTree, partitionTree(gitprobe.NewTreeView(wBiz), cfg, cfg, true), nil)
		if dBiz.Digest == d0.Digest {
			t.Fatalf("extra_inputs=['.'] must still hash non-isolated business files")
		}
	})
}

type failingGitRunner struct{ err error }

func (f failingGitRunner) Run(string, []byte, ...string) (gitprobe.GitResult, error) {
	return gitprobe.GitResult{}, f.err
}
func (f failingGitRunner) RunStream(string, []string, func(r io.Reader) error) (int, []byte, error) {
	return -1, nil, f.err
}

func TestGitVerifyRequiredTestsCollectionAndCache(t *testing.T) {
	t.Parallel()
	cfgYAML := `trunk: v4
merge_mode: pr
modules:
  a:
    path: pkg/a
    test_cmd: "go test ./pkg/a"
  b:
    path: pkg/b
    test_cmd: "sh -c 'true'"
`
	root := testutil.InitTempGitRepo(t)
	runGit := func(args ...string) {
		t.Helper()
		res, gErr := (gitprobe.ExecGitRunner{}).Run(root, nil, args...)
		if gErr != nil || res.ExitCode != 0 {
			t.Fatalf("git %v failed: err=%v exit=%d stderr=%s", args, gErr, res.ExitCode, res.Stderr)
		}
	}
	runGit("checkout", "-B", "v4")
	writeFileRel(t, root, ".mdf/config.yaml", cfgYAML)
	writeFileRel(t, root, "go.mod", "module example.com/req\n\ngo 1.23\n")
	writeFileRel(t, root, "pkg/a/a.go", "package a\n")
	writeFileRel(t, root, "pkg/b/b.go", "package b\n")
	runGit("add", ".")
	runGit("commit", "-m", "chore: base")
	runGit("checkout", "-b", "feat/req")
	writeFileRel(t, root, "pkg/a/a.go", "package a\n// changed\n")
	writeFileRel(t, root, "pkg/b/b.go", "package b\n// changed\n")
	runGit("add", ".")
	runGit("commit", "-m", "feat: change")
	repo, err := gitprobe.DiscoverRepo(root)
	if err != nil {
		t.Fatal(err)
	}
	eff, err := config.LoadEffective(repo.Root, config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	probe, err := gitprobe.Probe(repo, gitprobe.Options{
		TargetRef:    eff.TargetRef,
		HistoryPaths: []string{".mdf/config.yaml"},
	})
	if err != nil {
		t.Fatal(err)
	}

	var seenArgv []string
	goCalls := 0
	writeJUnit := true
	reqRunner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
		if len(spec.Argv) > 0 {
			goCalls++
			seenArgv = append([]string(nil), spec.Argv...)
			return CommandResult{
				ExitCode: 0,
				Stdout: []byte(
					`{"Action":"pass","Package":"example.com/req/pkg/a","Test":"TestBug/case_100"}` + "\n" +
						`{"Action":"skip","Package":"example.com/req/pkg/a","Test":"TestBug/case_skip"}` + "\n",
				),
			}, nil
		}
		if writeJUnit {
			if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
				xml := `<testsuite name="b" tests="2" failures="0" errors="0"><testcase classname="pkg.b" name="TestNonGoPass"/><testcase classname="pkg.b" name="TestNonGoSkip"><skipped/></testcase></testsuite>`
				if wErr := os.WriteFile(p, []byte(xml), 0o644); wErr != nil {
					t.Fatal(wErr)
				}
			}
		}
		return CommandResult{ExitCode: 0}, nil
	}}

	reqMap := map[string][]string{
		"a": {"TestBug/case_100", "TestBug/case_skip", "TestBug/case_missing"},
		"b": {"TestNonGoPass", "TestNonGoSkip", "TestNonGoMissing"},
	}
	repReq, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe,
		NoCache: true, RequiredTests: reqMap, Runner: reqRunner,
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if repReq.OK || repReq.Reason != "required_tests_unmet" || goCalls != 1 {
		t.Fatalf("Run with unmet RequiredTests unexpected: err=%v goCalls=%d rep=%+v", err, goCalls, repReq)
	}
	if len(repReq.UnmetRequiredTests) != 4 {
		t.Fatalf("expected 4 unmet required tests, got %+v", repReq.UnmetRequiredTests)
	}
	joined := strings.Join(seenArgv, " ")
	if !strings.Contains(joined, "go test -json") || strings.Contains(joined, "-run") || strings.Contains(joined, "-count=1") {
		t.Fatalf("unexpected simple go test argv: %v", seenArgv)
	}
	for _, m := range repReq.Modules {
		if !m.CacheGranted {
			t.Fatalf("expected suite cache to remain granted when only required tests are unmet: %+v", m)
		}
		if raw, mErr := json.Marshal(m); mErr != nil || strings.Contains(string(raw), `"recorded_tests"`) || strings.Contains(string(raw), `"RecordedTests"`) {
			t.Fatalf("ModuleReport JSON leaked recorded_tests: err=%v raw=%s", mErr, raw)
		}
	}

	rec, err := CheckRecordedTests(Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe,
		Candidate: CandidateHead, RequiredTests: reqMap,
	})
	if err != nil {
		t.Fatalf("CheckRecordedTests: %v", err)
	}
	if rec["a"]["TestBug/case_100"] != "passed" || rec["a"]["TestBug/case_skip"] != "skipped" || rec["a"]["TestBug/case_missing"] != "missing" {
		t.Fatalf("unexpected go recorded tests: %+v", rec["a"])
	}
	if rec["b"]["TestNonGoPass"] != "passed" || rec["b"]["TestNonGoSkip"] != "skipped" || rec["b"]["TestNonGoMissing"] != "missing" {
		t.Fatalf("unexpected junit recorded tests: %+v", rec["b"])
	}

	// Requiring only the passed tests must hit cache with 0 dispatches.
	repPassed, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe,
		RequiredTests: map[string][]string{"a": {"TestBug/case_100"}, "b": {"TestNonGoPass"}}, Runner: reqRunner,
	})
	if err != nil || !repPassed.OK || repPassed.DispatchedCommands != 0 || goCalls != 1 {
		t.Fatalf("expected 0-dispatch cache hit for passed required tests, err=%v goCalls=%d rep=%+v", err, goCalls, repPassed)
	}

	// Missing JUnit XML must record "missing" and fail required_tests_unmet, never fake "passed".
	writeJUnit = false
	repMiss, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe,
		NoCache: true, Modules: []string{"b"}, RequiredTests: map[string][]string{"b": {"TestNonGoPass"}}, Runner: reqRunner,
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if repMiss.OK || repMiss.Reason != "required_tests_unmet" {
		t.Fatalf("Run missing junit expected required_tests_unmet, err=%v rep=%+v", err, repMiss)
	}
	rec2, err := CheckRecordedTests(Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe,
		Candidate: CandidateHead, RequiredTests: map[string][]string{"b": {"TestNonGoPass"}},
	})
	if err != nil || rec2["b"]["TestNonGoPass"] != "missing" {
		t.Fatalf("missing JUnit must record 'missing', got (%+v, %v)", rec2, err)
	}

	// Unknown module in RequiredTests -> ErrInvalidUsage.
	_, err = Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe,
		RequiredTests: map[string][]string{"nonexistent": {"TestX"}}, Runner: reqRunner,
	})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
}

func TestGitVerifyRequiredTestsPreExistingGoTestJSON(t *testing.T) {
	t.Parallel()
	cfgYAML := `trunk: v4
merge_mode: pr
modules:
  app:
    path: pkg/app
    test_cmd: "go test -json ./pkg/app"
  filtered:
    path: pkg/filtered
    test_cmd: "go test -json -run TestOther ./pkg/filtered"
  jsonfalse:
    path: pkg/jsonfalse
    test_cmd: "go test -json=false ./pkg/jsonfalse"
`
	root := testutil.InitTempGitRepo(t)
	runGit := func(args ...string) {
		t.Helper()
		res, gErr := (gitprobe.ExecGitRunner{}).Run(root, nil, args...)
		if gErr != nil || res.ExitCode != 0 {
			t.Fatalf("git %v failed: err=%v exit=%d stderr=%s", args, gErr, res.ExitCode, res.Stderr)
		}
	}
	runGit("checkout", "-B", "v4")
	writeFileRel(t, root, ".mdf/config.yaml", cfgYAML)
	writeFileRel(t, root, "go.mod", "module example.com/reqjson\n\ngo 1.23\n")
	writeFileRel(t, root, "pkg/app/app.go", "package app\n")
	writeFileRel(t, root, "pkg/filtered/f.go", "package filtered\n")
	writeFileRel(t, root, "pkg/jsonfalse/j.go", "package jsonfalse\n")
	runGit("add", ".")
	runGit("commit", "-m", "chore: base")
	runGit("checkout", "-b", "feat/req-json")
	writeFileRel(t, root, "pkg/app/app.go", "package app\n// fixed\n")
	writeFileRel(t, root, "pkg/filtered/f.go", "package filtered\n// touched\n")
	writeFileRel(t, root, "pkg/jsonfalse/j.go", "package jsonfalse\n// touched\n")
	runGit("add", ".")
	runGit("commit", "-m", "fix: json suite")

	repo, err := gitprobe.DiscoverRepo(root)
	if err != nil {
		t.Fatal(err)
	}
	eff, err := config.LoadEffective(repo.Root, config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	probe, err := gitprobe.Probe(repo, gitprobe.Options{
		TargetRef:    eff.TargetRef,
		HistoryPaths: []string{".mdf/config.yaml"},
	})
	if err != nil {
		t.Fatal(err)
	}

	callsByCmd := map[string]int{}
	runner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
		if len(spec.Argv) > 0 {
			t.Errorf("pre-existing -json or rejected go test must execute as-is via ShellCmd, got Argv=%v", spec.Argv)
		}
		callsByCmd[spec.ShellCmd]++
		switch spec.ShellCmd {
		case "go test -json ./pkg/app":
			return CommandResult{
				ExitCode: 0,
				Stdout: []byte(
					`{"Action":"pass","Package":"example.com/reqjson/pkg/app","Test":"TestBugCase/case=1"}` + "\n" +
						`{"Action":"skip","Package":"example.com/reqjson/pkg/app","Test":"TestBugCase/skip_case"}` + "\n",
				),
			}, nil
		case "go test -json -run TestOther ./pkg/filtered":
			return CommandResult{
				ExitCode: 0,
				Stdout:   []byte(`{"Action":"pass","Package":"example.com/reqjson/pkg/filtered","Test":"TestBugCase/case=1"}` + "\n"),
			}, nil
		default:
			return CommandResult{ExitCode: 0, Stdout: []byte("PASS\n")}, nil
		}
	}}

	reqMap := map[string][]string{
		"app":       {"TestBugCase/case=1", "TestBugCase/skip_case", "TestBugCase/missing_case"},
		"filtered":  {"TestBugCase/case=1"},
		"jsonfalse": {"TestBugCase/case=1"},
	}
	rep1, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe,
		NoCache: true, RequiredTests: reqMap, Runner: runner,
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if rep1.OK || rep1.Reason != "required_tests_unmet" {
		t.Fatalf("first Run expected required_tests_unmet: err=%v rep=%+v", err, rep1)
	}
	if callsByCmd["go test -json ./pkg/app"] != 1 {
		t.Fatalf("expected app test_cmd to run exactly once as-is, got %+v", callsByCmd)
	}
	for _, m := range rep1.Modules {
		if !m.CacheGranted {
			t.Fatalf("expected suite cache to remain granted for %+v", m)
		}
		if raw, mErr := json.Marshal(m); mErr != nil || strings.Contains(string(raw), `"recorded_tests"`) || strings.Contains(string(raw), `"RecordedTests"`) {
			t.Fatalf("ModuleReport JSON leaked recorded_tests: err=%v raw=%s", mErr, raw)
		}
	}

	rec, err := CheckRecordedTests(Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe,
		Candidate: CandidateHead, RequiredTests: reqMap,
	})
	if err != nil {
		t.Fatalf("CheckRecordedTests: %v", err)
	}
	if rec["app"]["TestBugCase/case=1"] != "passed" || rec["app"]["TestBugCase/skip_case"] != "skipped" || rec["app"]["TestBugCase/missing_case"] != "missing" {
		t.Fatalf("unexpected app recorded tests: %+v", rec["app"])
	}
	if rec["filtered"]["TestBugCase/case=1"] != "missing" {
		t.Fatalf("filtered -run suite must NOT be trusted for JSON collection: %+v", rec["filtered"])
	}
	if rec["jsonfalse"]["TestBugCase/case=1"] != "missing" {
		t.Fatalf("-json=false suite must NOT be parsed as JSON: %+v", rec["jsonfalse"])
	}

	// Second run requiring only the passed parameterized subtest must hit cache with 0 dispatches.
	rep2, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe,
		Modules: []string{"app"}, RequiredTests: map[string][]string{"app": {"TestBugCase/case=1"}}, Runner: runner,
	})
	if err != nil || !rep2.OK || len(rep2.Modules) != 1 || !rep2.Modules[0].CacheHit || rep2.Modules[0].Dispatched {
		t.Fatalf("expected cache hit on second run, err=%v rep=%+v", err, rep2)
	}
	if callsByCmd["go test -json ./pkg/app"] != 1 {
		t.Fatalf("cache hit must not re-dispatch app test_cmd, got %+v", callsByCmd)
	}
	// Requiring skipped subtest must miss cache with required_tests_unmet and fail verify.
	rep3, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe,
		Modules: []string{"app"}, RequiredTests: map[string][]string{"app": {"TestBugCase/skip_case"}}, Runner: runner,
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if rep3.OK || rep3.Reason != "required_tests_unmet" || len(rep3.Modules) != 1 || rep3.Modules[0].CacheHit || rep3.Modules[0].CacheMissReason != "required_tests_unmet" {
		t.Fatalf("expected required_tests_unmet for skipped test, err=%v rep=%+v", err, rep3)
	}
}

func TestVerifyPartitionPrefixBoundariesAndNestedModules(t *testing.T) {
	cfg := config.RepoConfig{
		Present:   true,
		Trunk:     "v4",
		MergeMode: "local",
		Contracts: []string{"api/v1/schema.yaml"},
		Modules: map[string]config.ModuleConfig{
			"root":     {Path: "."},
			"auth":     {Path: "pkg/auth"},
			"shared":   {Paths: []string{"pkg/auth", "pkg/core/sub", "Makefile"}},
			"authz":    {Path: "pkg/authz"},
			"core":     {Path: "pkg/core"},
			"core_sub": {Path: "pkg/core/sub"},
			"exact":    {Path: "cmd/tool.go"},
		},
	}
	base := map[string]gitprobe.TreeEntry{
		".mdf/config.yaml":   {Mode: "100644", OID: "cfg0"},
		"docs/guide.md":      {Mode: "100644", OID: "doc0"},
		"Makefile":           {Mode: "100644", OID: "mk0"},
		"api/v1/schema.yaml": {Mode: "100644", OID: "c0"},
		"pkg/auth/a.go":      {Mode: "100644", OID: "a0"},
		"pkg/authz/z.go":     {Mode: "100644", OID: "z0"},
		"pkg/core/c.go":      {Mode: "100644", OID: "core0"},
		"pkg/core/sub/s.go":  {Mode: "100644", OID: "sub0"},
		"cmd/tool.go":        {Mode: "100644", OID: "t0"},
		"cmd/tool.go.bak":    {Mode: "100644", OID: "tbak0"},
	}
	part := partitionTree(gitprobe.NewTreeView(base), cfg, cfg, true)
	pathsOf := func(items []treeItem) []string {
		out := make([]string, len(items))
		for i, it := range items {
			out[i] = it.Path
		}
		return out
	}
	wantMod := map[string][]string{
		"auth":     {"pkg/auth/a.go"},
		"shared":   {"Makefile", "pkg/auth/a.go", "pkg/core/sub/s.go"},
		"authz":    {"pkg/authz/z.go"},
		"core":     {"pkg/core/c.go", "pkg/core/sub/s.go"},
		"core_sub": {"pkg/core/sub/s.go"},
		"exact":    {"cmd/tool.go"},
	}
	for name, want := range wantMod {
		if got := pathsOf(part.modFiles[name]); !reflect.DeepEqual(got, want) {
			t.Errorf("modFiles[%q] = %v, want %v", name, got, want)
		}
	}
	// Root module owns every non-isolated, non-config file (including cmd/tool.go.bak and Makefile),
	// leaving globalUnowned empty when a root module is declared.
	if len(part.globalUnowned) != 0 {
		t.Errorf("globalUnowned with root module = %v, want empty", pathsOf(part.globalUnowned))
	}
	for _, it := range part.modFiles["root"] {
		if it.Path == "docs/guide.md" || it.Path == ".mdf/config.yaml" {
			t.Errorf("root modFiles leaked isolated/config path %q", it.Path)
		}
	}
	if _, ok := part.contractFiles["api/v1/schema.yaml"]; !ok || len(part.contractFiles) != 1 {
		t.Errorf("contractFiles = %+v, want only api/v1/schema.yaml", part.contractFiles)
	}

	// Without root module, cmd/tool.go.bak and Makefile must be captured as globalUnowned while
	// similar-prefix edits stay isolated and skip-digest reacts only to true module inputs.
	noRootCfg := cfg
	noRootCfg.Modules = map[string]config.ModuleConfig{
		"auth":     {Path: "pkg/auth"},
		"authz":    {Path: "pkg/authz"},
		"core":     {Path: "pkg/core"},
		"core_sub": {Path: "pkg/core/sub"},
		"exact":    {Path: "cmd/tool.go"},
	}
	partNoRoot := partitionTree(gitprobe.NewTreeView(base), noRootCfg, noRootCfg, true)
	if got, want := pathsOf(partNoRoot.globalUnowned), []string{"Makefile", "cmd/tool.go.bak"}; !reflect.DeepEqual(got, want) {
		t.Errorf("globalUnowned = %v, want %v", got, want)
	}

	repo := makeFakeRepo(t)
	eff := config.EffectiveConfig{Repo: noRootCfg, TargetRef: "v4"}
	cloneWith := func(k, oid string) map[string]gitprobe.TreeEntry {
		out := make(map[string]gitprobe.TreeEntry, len(base))
		for p, e := range base {
			out[p] = e
		}
		out[k] = gitprobe.TreeEntry{Mode: "100644", OID: oid}
		return out
	}
	wAuth := cloneWith("pkg/auth/a.go", "a1")
	c1, err := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: makeProbe(repo, "feat/b", base, wAuth, wAuth, nil)})
	if err != nil || !c1.NoRunnableCommands || len(c1.Modules) != 1 || c1.Modules[0].Name != "auth" || c1.Modules[0].InputDigest == "" {
		t.Fatalf("CheckCache auth baseline failed: err=%v rep=%+v", err, c1)
	}
	// Editing hard-isolated doc keeps skip digest identical.
	wAuthDoc := cloneWith("pkg/auth/a.go", "a1")
	wAuthDoc["docs/guide.md"] = gitprobe.TreeEntry{Mode: "100644", OID: "doc1"}
	cDoc, err := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: makeProbe(repo, "feat/b", base, wAuthDoc, wAuthDoc, nil)})
	if err != nil || len(cDoc.Modules) != 1 || cDoc.Modules[0].InputDigest != c1.Modules[0].InputDigest {
		t.Fatalf("hard-isolated doc edit must preserve skip digest: got %+v want %+v (err=%v)", cDoc, c1, err)
	}
	// Editing similar-prefix module pkg/authz adds authz to scope and must change digest,
	// whereas pkg/auth's own module digest alone stays unaffected by pkg/authz.
	wAuthZ := cloneWith("pkg/auth/a.go", "a1")
	wAuthZ["pkg/authz/z.go"] = gitprobe.TreeEntry{Mode: "100644", OID: "z1"}
	bView := gitprobe.NewTreeView(base)
	dAuthBefore := computeModuleDigest("auth", noRootCfg, noRootCfg, true, bView, partitionTree(gitprobe.NewTreeView(wAuth), noRootCfg, noRootCfg, true), nil)
	dAuthAfter := computeModuleDigest("auth", noRootCfg, noRootCfg, true, bView, partitionTree(gitprobe.NewTreeView(wAuthZ), noRootCfg, noRootCfg, true), nil)
	if dAuthBefore.Digest != dAuthAfter.Digest {
		t.Fatalf("similar-prefix pkg/authz edit leaked into pkg/auth digest: %s != %s", dAuthBefore.Digest, dAuthAfter.Digest)
	}
	// Editing nested pkg/core/sub/s.go must invalidate both core and core_sub digests.
	wSub := cloneWith("pkg/core/sub/s.go", "sub1")
	dCore0 := computeModuleDigest("core", noRootCfg, noRootCfg, true, bView, partNoRoot, nil)
	dCore1 := computeModuleDigest("core", noRootCfg, noRootCfg, true, bView, partitionTree(gitprobe.NewTreeView(wSub), noRootCfg, noRootCfg, true), nil)
	if dCore0.Digest == dCore1.Digest {
		t.Fatalf("nested pkg/core/sub edit must invalidate parent core digest")
	}
}

func TestMultiPathVerifySingleDispatchDigestStabilityAndFullCoverage(t *testing.T) {
	t.Parallel()

	// 1) Reordering paths in YAML preserves VerifyDigest bit-for-bit; single-path digest unchanged;
	//    partitionTree deduplicates overlapping paths even on raw ModuleConfig.
	cfg1, err := config.ParseRepoConfigBytes([]byte("trunk: v4\nmodules:\n  app:\n    paths:\n      - pkg/b\n      - pkg/a\n    test_cmd: \"true\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg2, err := config.ParseRepoConfigBytes([]byte("trunk: v4\nmodules:\n  app:\n    paths:\n      - pkg/a\n      - pkg/b\n      - pkg/a/sub\n    test_cmd: \"true\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	tree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"pkg/a/a.go":     {Mode: "100644", OID: "a1"},
		"pkg/a/sub/s.go": {Mode: "100644", OID: "s1"},
		"pkg/b/b.go":     {Mode: "100644", OID: "b1"},
	})
	d1 := computeModuleDigest("app", cfg1, cfg1, true, tree, partitionTree(tree, cfg1, cfg1, true), nil)
	d2 := computeModuleDigest("app", cfg2, cfg2, true, tree, partitionTree(tree, cfg2, cfg2, true), nil)
	if d1.Digest != d2.Digest {
		t.Fatalf("multi-path reorder/nested path changed VerifyDigest: %s != %s", d1.Digest, d2.Digest)
	}
	// Uncollapsed overlapping raw ModuleConfig must still deduplicate modFiles.
	rawOverlap := config.RepoConfig{Present: true, Modules: map[string]config.ModuleConfig{
		"app": {Path: "pkg/a", Paths: []string{"pkg/a", "pkg/a/sub"}},
	}}
	partOverlap := partitionTree(tree, rawOverlap, rawOverlap, true)
	if len(partOverlap.modFiles["app"]) != 2 {
		t.Fatalf("partitionTree failed to deduplicate overlapping paths: %+v", partOverlap.modFiles["app"])
	}

	// 2) Single command dispatch once across multi-path edits + JUnit longestModuleMatch.
	repo := gitprobe.RepoInfo{Root: t.TempDir(), CommonDir: t.TempDir()}
	base := map[string]gitprobe.TreeEntry{
		"pkg/a/a.go": {Mode: "100644", OID: "a0"},
		"pkg/b/b.go": {Mode: "100644", OID: "b0"},
	}
	work := map[string]gitprobe.TreeEntry{
		"pkg/a/a.go": {Mode: "100644", OID: "a1"},
		"pkg/b/b.go": {Mode: "100644", OID: "b1"},
	}
	calls := 0
	runner := &mockRunner{fn: func(_ context.Context, _ CommandSpec) (CommandResult, error) {
		calls++
		return CommandResult{ExitCode: 0}, nil
	}}
	rep, err := Run(context.Background(), Options{
		Repo:            repo,
		EffectiveConfig: config.EffectiveConfig{Repo: cfg1, TargetRef: "v4"},
		Probe:           makeProbe(repo, "feat/mp", base, work, work, nil),
		Runner:          runner,
		NoCache:         true,
	})
	if err != nil || !rep.OK || calls != 1 {
		t.Fatalf("expected 1 dispatch across multi-path edits, got calls=%d err=%v rep=%+v", calls, err, rep)
	}
	if modName, _, ok := longestModuleMatch("pkg/b/b.go", cfg1.Modules); !ok || modName != "app" {
		t.Fatalf("longestModuleMatch failed on 2nd path: got (%q, %v)", modName, ok)
	}

	// 3) N-10(2): partial coverer c:[src/a] MUST NOT mark command-less m:[src/a, src/b] as covered;
	//    recovery when c covers both [src/a, src/b] marks m covered and passes.
	cfgPartial := config.RepoConfig{
		Present: true,
		Modules: map[string]config.ModuleConfig{
			"m": {Path: "src/a", Paths: []string{"src/a", "src/b"}},
			"c": {Path: "src/a", TestCmd: "true"},
		},
	}
	baseP := map[string]gitprobe.TreeEntry{"src/a/a.go": {Mode: "100644", OID: "0"}, "src/b/b.go": {Mode: "100644", OID: "0"}}
	workP := map[string]gitprobe.TreeEntry{"src/a/a.go": {Mode: "100644", OID: "1"}, "src/b/b.go": {Mode: "100644", OID: "1"}}
	_, err = Run(context.Background(), Options{
		Repo:            repo,
		EffectiveConfig: config.EffectiveConfig{Repo: cfgPartial, TargetRef: "v4"},
		Probe:           makeProbe(repo, "feat/part", baseP, workP, workP, nil),
		Runner:          runner,
		NoCache:         true,
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)

	cfgFullCover := config.RepoConfig{
		Present: true,
		Modules: map[string]config.ModuleConfig{
			"m": {Path: "src/a", Paths: []string{"src/a", "src/b"}},
			"c": {Path: "src/a", Paths: []string{"src/a", "src/b"}, TestCmd: "true"},
		},
	}
	if repOK, err := Run(context.Background(), Options{
		Repo:            repo,
		EffectiveConfig: config.EffectiveConfig{Repo: cfgFullCover, TargetRef: "v4"},
		Probe:           makeProbe(repo, "feat/part", baseP, workP, workP, nil),
		Runner:          runner,
		NoCache:         true,
	}); err != nil || !repOK.OK {
		t.Fatalf("full multi-path coverer recovery failed: err=%v rep=%+v", err, repOK)
	}
}

func TestGitVerifyJUnitExplicitFailureExitZero(t *testing.T) {
	t.Parallel()
	cfgYAML := `trunk: v4
merge_mode: pr
modules:
  app:
    path: pkg/app
    test_cmd: "sh -c true"
    coverage_cmd: "sh -c 'echo coverage: 90.0% of statements'"
`
	root := testutil.InitTempGitRepo(t)
	runGit(t, root, "checkout", "-B", "v4")
	writeFileRel(t, root, ".mdf/config.yaml", cfgYAML)
	writeFileRel(t, root, "pkg/app/app.go", "package app\n")
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "chore: base")
	runGit(t, root, "checkout", "-b", "feat/junit-exit0")
	writeFileRel(t, root, "pkg/app/app.go", "package app\n// change\n")
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "fix: app")

	repo, eff, probe := probeAndOpts(t, root)

	junitXML := ""
	covCalls := 0
	runner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
		if strings.Contains(spec.ShellCmd, "coverage:") {
			covCalls++
			return CommandResult{ExitCode: 0, Stdout: []byte("coverage: 90.0% of statements\n")}, nil
		}
		if junitXML != "" {
			if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
				if wErr := os.WriteFile(p, []byte(junitXML), 0o644); wErr != nil {
					t.Fatal(wErr)
				}
			}
		}
		return CommandResult{ExitCode: 0}, nil
	}}

	cases := []struct {
		name string
		xml  string
		req  map[string][]string
	}{
		{
			name: "failure_unmentioned",
			xml:  `<testsuite name="pkg/app" tests="2" failures="1" errors="0"><testcase classname="pkg/app" name="TestReq"/><testcase classname="pkg/app" name="TestOther"><failure message="boom"/></testcase></testsuite>`,
			req:  map[string][]string{"app": {"TestReq"}},
		},
		{
			name: "error_unmentioned_no_req",
			xml:  `<testsuite name="pkg/app" tests="1" failures="0" errors="1"><testcase classname="pkg/app" name="TestOther"><error message="panic"/></testcase></testsuite>`,
		},
		{
			name: "suite_level_errors",
			xml:  `<testsuite name="pkg/app" tests="0" failures="0" errors="1"/>`,
		},
		{
			name: "root_unowned_failure",
			xml:  `<testsuites failures="1" errors="0"><testsuite name="pkg/app" tests="1" failures="0" errors="0"><testcase classname="pkg/app" name="TestReq"/></testsuite></testsuites>`,
			req:  map[string][]string{"app": {"TestReq"}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Seed green cache first.
			junitXML = `<testsuite name="pkg/app" tests="1" failures="0" errors="0"><testcase classname="pkg/app" name="TestReq"/></testsuite>`
			if rep, err := Run(context.Background(), Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe,
				NoCache: true, RequiredTests: tc.req, Runner: runner,
			}); err != nil || !rep.OK {
				t.Fatalf("seed green failed: err=%v rep=%+v", err, rep)
			}

			covCalls = 0
			junitXML = tc.xml
			rep, err := Run(context.Background(), Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe,
				NoCache: true, RequiredTests: tc.req, Runner: runner,
			})
			testutil.AssertErrCode(t, err, ErrVerifyFailed)
			if rep.OK || rep.Reason != "junit_report_failed" {
				t.Fatalf("expected junit_report_failed, got ok=%v reason=%q rep=%+v", rep.OK, rep.Reason, rep)
			}
			if len(rep.Modules) != 1 || rep.Modules[0].Status != "failed" || rep.Modules[0].Reason != "junit_report_failed" {
				t.Fatalf("expected module failed with junit_report_failed, got %+v", rep.Modules)
			}
			if len(rep.Modules[0].Steps) < 2 || rep.Modules[0].Steps[0].Name != "test" || rep.Modules[0].Steps[0].Status != "failed" || rep.Modules[0].Steps[0].ExitCode != 0 || rep.Modules[0].Steps[1].Name != "coverage" || rep.Modules[0].Steps[1].Status != "not_run" {
				t.Fatalf("expected test step failed with exit_code=0 and coverage not_run, got %+v", rep.Modules[0].Steps)
			}
			if covCalls != 0 {
				t.Fatalf("coverage step must be skipped after JUnit failure, got %d calls", covCalls)
			}

			// Old green cache must be overwritten with failed.
			cc, cErr := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateHead, RequiredTests: tc.req})
			if cErr != nil || cc.AllCached {
				t.Fatalf("old green cache must not pass after junit failure: cc=%+v err=%v", cc, cErr)
			}
			rec, rErr := CheckRecordedTests(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateHead, RequiredTests: map[string][]string{"app": {"TestReq"}}})
			if rErr != nil || len(rec) != 0 {
				t.Fatalf("CheckRecordedTests must return empty on failed cache, got rec=%+v err=%v", rec, rErr)
			}

			// Recovery: green JUnit restores green cache.
			junitXML = `<testsuite name="pkg/app" tests="1" failures="0" errors="0"><testcase classname="pkg/app" name="TestReq"/></testsuite>`
			if repOK, err := Run(context.Background(), Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe,
				RequiredTests: tc.req, Runner: runner,
			}); err != nil || !repOK.OK {
				t.Fatalf("recovery failed: err=%v rep=%+v", err, repOK)
			}
		})
	}

	// Non-failure boundary: missing XML, empty file, malformed XML, 0-case XML, ordinary <skipped/>.
	for _, tc := range []struct {
		name string
		xml  string
	}{
		{"missing_xml", ""},
		{"empty_xml", "   \n"},
		{"malformed_xml", "<testsuite broken"},
		{"zero_case_xml", `<testsuite name="pkg/app" tests="0" failures="0" errors="0"/>`},
		{"ordinary_skip", `<testsuite name="pkg/app" tests="1" failures="0" errors="0"><testcase classname="pkg/app" name="TestSkip"><skipped/></testcase></testsuite>`},
	} {
		t.Run("non_failure_"+tc.name, func(t *testing.T) {
			junitXML = tc.xml
			rep, err := Run(context.Background(), Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe,
				NoCache: true, Runner: runner,
			})
			if err != nil || !rep.OK {
				t.Fatalf("expected non-failure %s to pass, err=%v rep=%+v", tc.name, err, rep)
			}
		})
	}
}

func TestGitVerifyRerunFailedJUnitExplicitFailure(t *testing.T) {
	t.Parallel()
	cfgYAML := `trunk: v4
merge_mode: pr
modules:
  goapp:
    path: pkg/goapp
    test_cmd: "go test ./pkg/goapp"
  shapp:
    path: pkg/shapp
    test_cmd: "sh -c true"
`
	root := testutil.InitTempGitRepo(t)
	runGit(t, root, "checkout", "-B", "v4")
	writeFileRel(t, root, ".mdf/config.yaml", cfgYAML)
	writeFileRel(t, root, "go.mod", "module example.com/rr\n\ngo 1.23\n")
	writeFileRel(t, root, "pkg/goapp/a.go", "package goapp\n")
	writeFileRel(t, root, "pkg/shapp/s.go", "package shapp\n")
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "chore: base")
	runGit(t, root, "checkout", "-b", "feat/rerun-junit")
	writeFileRel(t, root, "pkg/goapp/a.go", "package goapp\n// ch\n")
	writeFileRel(t, root, "pkg/shapp/s.go", "package shapp\n// ch\n")
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "fix: ch")

	repo, eff, probe := probeAndOpts(t, root)

	// Seed failed verify_cache for both modules (targeted_argv for goapp, module_full_test_cmd for shapp).
	seedRunner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
		if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
			if strings.Contains(spec.ShellCmd, "goapp") || strings.Contains(strings.Join(spec.Argv, " "), "goapp") {
				_ = os.WriteFile(p, []byte(`<testsuite name="example.com/rr/pkg/goapp" tests="1" failures="1" errors="0"><testcase classname="example.com/rr/pkg/goapp" name="TestA"><failure message="x"/></testcase></testsuite>`), 0o644)
			} else {
				_ = os.WriteFile(p, []byte(`<testsuite name="pkg/shapp" tests="1" failures="1" errors="0"><testcase classname="pkg/shapp" name="TestS"><failure message="x"/></testcase></testsuite>`), 0o644)
			}
		}
		return CommandResult{ExitCode: 1}, nil
	}}
	_, err := Run(context.Background(), Options{Repo: repo, EffectiveConfig: eff, Probe: probe, NoCache: true, NoFailFast: true, Runner: seedRunner})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)

	for _, tc := range []struct {
		name     string
		mod      string
		strategy string
		junitXML string
		goJSON   string
	}{
		{
			name:     "targeted_argv_exit0_junit_fail",
			mod:      "goapp",
			strategy: "targeted_argv",
			junitXML: `<testsuite name="example.com/rr/pkg/goapp" tests="1" failures="1" errors="0"><testcase classname="example.com/rr/pkg/goapp" name="TestA"><failure message="bad"/></testcase></testsuite>`,
			goJSON:   `{"Action":"pass","Package":"example.com/rr/pkg/goapp","Test":"TestA"}` + "\n",
		},
		{
			name:     "fallback_shell_exit0_junit_fail",
			mod:      "shapp",
			strategy: "module_full_test_cmd",
			junitXML: `<testsuite name="pkg/shapp" tests="1" failures="1" errors="0"><testcase classname="pkg/shapp" name="TestOther"><failure message="bad"/></testcase></testsuite>`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rRunner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
					if wErr := os.WriteFile(p, []byte(tc.junitXML), 0o644); wErr != nil {
						t.Fatal(wErr)
					}
				}
				return CommandResult{ExitCode: 0, Stdout: []byte(tc.goJSON)}, nil
			}}
			rep, err := Run(context.Background(), Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe,
				RerunFailed: true, Modules: []string{tc.mod}, Runner: rRunner,
			})
			testutil.AssertErrCode(t, err, ErrVerifyFailed)
			if rep.OK || rep.Reason != "junit_report_failed" || len(rep.Modules) != 1 || rep.Modules[0].RerunStrategy != tc.strategy || rep.Modules[0].Reason != "junit_report_failed" {
				t.Fatalf("unexpected rerun junit fail report: err=%v rep=%+v", err, rep)
			}

			// Green rerun succeeds diagnostic but MUST keep SuiteComplete=false and never promote cache.
			passRunner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
					_ = os.WriteFile(p, []byte(`<testsuite name="ok" tests="1" failures="0" errors="0"><testcase classname="ok" name="TestA"/></testsuite>`), 0o644)
				}
				return CommandResult{ExitCode: 0, Stdout: []byte(tc.goJSON)}, nil
			}}
			repPass, pErr := Run(context.Background(), Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe,
				RerunFailed: true, Modules: []string{tc.mod}, Runner: passRunner,
			})
			if pErr != nil || !repPass.OK || repPass.SuiteComplete || !repPass.FullVerifyRequired {
				t.Fatalf("green rerun must stay incomplete: err=%v rep=%+v", pErr, repPass)
			}
			cc, cErr := CheckCache(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateHead, Modules: []string{tc.mod}})
			if cErr != nil || cc.AllCached {
				t.Fatalf("green rerun must never promote cache: cc=%+v err=%v", cc, cErr)
			}
		})
	}
}

func TestGitVerifyGoSameNamePackageDisambiguation(t *testing.T) {
	t.Parallel()
	cfgYAML := `trunk: v4
merge_mode: pr
modules:
  goapp:
    path: pkg
    test_cmd: "go test ./pkg/..."
  junitapp:
    path: jpkg
    test_cmd: "sh -c true"
`
	root := testutil.InitTempGitRepo(t)
	runGit(t, root, "checkout", "-B", "v4")
	writeFileRel(t, root, ".mdf/config.yaml", cfgYAML)
	writeFileRel(t, root, "go.mod", "module example.com/dup\n\ngo 1.23\n")
	writeFileRel(t, root, "pkg/a/a.go", "package a\n")
	writeFileRel(t, root, "pkg/b/b.go", "package b\n")
	writeFileRel(t, root, "jpkg/j.go", "package jpkg\n")
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "chore: base")
	runGit(t, root, "checkout", "-b", "feat/dup")
	writeFileRel(t, root, "pkg/a/a.go", "package a\n// 1\n")
	writeFileRel(t, root, "jpkg/j.go", "package jpkg\n// 1\n")
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "fix: dup")

	repo, eff, probe := probeAndOpts(t, root)

	runner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
		if len(spec.Argv) > 0 {
			return CommandResult{
				ExitCode: 0,
				Stdout: []byte(
					`{"Action":"pass","Package":"example.com/dup/pkg/a","Test":"TestDup"}` + "\n" +
						`{"Action":"skip","Package":"example.com/dup/pkg/b","Test":"TestDup"}` + "\n",
				),
			}, nil
		}
		if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
			xml := `<testsuites>` +
				`<testsuite name="example.com/dup/pkg/a" tests="1" failures="0" errors="0"><testcase classname="example.com/dup/pkg/a" name="TestDup"/></testsuite>` +
				`<testsuite name="example.com/dup/pkg/b" tests="1" failures="0" errors="0"><testcase classname="example.com/dup/pkg/b" name="TestDup"><skipped/></testcase></testsuite>` +
				`</testsuites>`
			if wErr := os.WriteFile(p, []byte(xml), 0o644); wErr != nil {
				t.Fatal(wErr)
			}
		}
		return CommandResult{ExitCode: 0}, nil
	}}

	req := map[string][]string{
		"goapp": {
			"pkg/a::TestDup",
			"pkg/b::TestDup",
			"./pkg/b::TestDup",
			"example.com/dup/pkg/b::TestDup",
			"example.com/dup/pkg/b.TestDup",
			"TestDup",
			"pkg/c::TestDup",
		},
		"junitapp": {
			"pkg/a::TestDup",
			"pkg/b::TestDup",
			"example.com/dup/pkg/b::TestDup",
			"example.com/dup/pkg/b.TestDup",
			"TestDup",
			"pkg/c::TestDup",
		},
	}
	rep, err := Run(context.Background(), Options{
		Repo: repo, EffectiveConfig: eff, Probe: probe,
		NoCache: true, RequiredTests: req, Runner: runner,
	})
	testutil.AssertErrCode(t, err, ErrVerifyFailed)
	if rep.Reason != "required_tests_unmet" {
		t.Fatalf("expected required_tests_unmet, got rep=%+v", rep)
	}
	rec, rErr := CheckRecordedTests(Options{Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateHead, RequiredTests: req})
	if rErr != nil {
		t.Fatalf("CheckRecordedTests: %v", rErr)
	}
	for _, mod := range []string{"goapp", "junitapp"} {
		if rec[mod]["pkg/a::TestDup"] != "passed" {
			t.Errorf("%s pkg/a::TestDup = %q, want passed", mod, rec[mod]["pkg/a::TestDup"])
		}
		for _, wantSkip := range []string{"pkg/b::TestDup", "example.com/dup/pkg/b::TestDup", "example.com/dup/pkg/b.TestDup", "TestDup"} {
			if rec[mod][wantSkip] != "skipped" {
				t.Errorf("%s %s = %q, want skipped", mod, wantSkip, rec[mod][wantSkip])
			}
		}
		if rec[mod]["pkg/c::TestDup"] != "missing" {
			t.Errorf("%s pkg/c::TestDup = %q, want missing", mod, rec[mod]["pkg/c::TestDup"])
		}
	}
	if rec["goapp"]["./pkg/b::TestDup"] != "skipped" {
		t.Errorf("goapp ./pkg/b::TestDup = %q, want skipped", rec["goapp"]["./pkg/b::TestDup"])
	}
}

func TestVerifyCommandlessModuleWithRequiredTestsNotCovered(t *testing.T) {
	t.Parallel()
	root := testutil.InitTempGitRepo(t)
	repo, err := gitprobe.DiscoverRepo(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.RepoConfig{
		Present: true,
		Trunk:   "v4",
		Modules: map[string]config.ModuleConfig{
			"parent": {Path: "pkg"},
			"child":  {Path: "pkg/child", TestCmd: "true"},
		},
	}
	base := map[string]gitprobe.TreeEntry{"pkg/child/c.go": {Mode: "100644", OID: "0"}}
	work := map[string]gitprobe.TreeEntry{"pkg/child/c.go": {Mode: "100644", OID: "1"}}
	cc, err := CheckCache(Options{
		Repo:            repo,
		EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"},
		Probe:           makeProbe(repo, "feat/cmdless-req", base, work, work, nil),
		RequiredTests:   map[string][]string{"parent": {"TestParentReq"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cc.AllCached || !cc.NoRunnableCommands || len(cc.UnmetRequiredTests) != 1 || cc.UnmetRequiredTests[0].Module != "parent" {
		t.Fatalf("command-less module with RequiredTests must not be marked covered: %+v", cc)
	}
}

func TestGitVerifyReview1ReproAndRecovery_170(t *testing.T) {
	t.Parallel()
	newRepo := func(t *testing.T, cfgYAML string) (gitprobe.RepoInfo, config.EffectiveConfig, gitprobe.ProbeResult) {
		t.Helper()
		root := testutil.InitTempGitRepo(t)
		runGit(t, root, "checkout", "-B", "v4")
		writeFileRel(t, root, ".mdf/config.yaml", cfgYAML)
		writeFileRel(t, root, "go.mod", "module example.org/case\n\ngo 1.23\n")
		writeFileRel(t, root, "pkg/a/a.go", "package a\n")
		writeFileRel(t, root, "a/a.go", "package a\n")
		runGit(t, root, "add", ".")
		runGit(t, root, "commit", "-m", "chore: base")
		runGit(t, root, "checkout", "-b", "feat/r1")
		writeFileRel(t, root, "pkg/a/a.go", "package a\n// 1\n")
		runGit(t, root, "add", ".")
		runGit(t, root, "commit", "-m", "fix: a")
		return probeAndOpts(t, root)
	}

	// P1-1: new full suite must replace recorded_tests (never keep stale passed for TestA when run 2 skips A).
	t.Run("P1_no_stale_recorded_tests_merge", func(t *testing.T) {
		t.Parallel()
		repo, eff, probe := newRepo(t, "trunk: v4\nmerge_mode: pr\nmodules:\n  app:\n    paths:\n      - pkg\n      - a\n    test_cmd: \"sh -c true\"\n")
		xml := `<testsuite name="example.org/case/pkg/a" tests="1" failures="0" errors="0"><testcase classname="example.org/case/pkg/a" name="TestA"/></testsuite>`
		runner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
			if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
				_ = os.WriteFile(p, []byte(xml), 0o644)
			}
			return CommandResult{ExitCode: 0}, nil
		}}
		if rep, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe,
			RequiredTests: map[string][]string{"app": {"TestA"}}, Runner: runner,
		}); err != nil || !rep.OK {
			t.Fatalf("run1 failed: err=%v rep=%+v", err, rep)
		}
		// Run 2 executes full suite where TestA is skipped and TestB passes.
		xml = `<testsuite name="example.org/case/pkg/a" tests="2" failures="0" errors="0"><testcase classname="example.org/case/pkg/a" name="TestA"><skipped/></testcase><testcase classname="example.org/case/pkg/a" name="TestB"/></testsuite>`
		if rep, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe,
			RequiredTests: map[string][]string{"app": {"TestB"}}, Runner: runner,
		}); err != nil || !rep.OK {
			t.Fatalf("run2 failed: err=%v rep=%+v", err, rep)
		}
		// TestA MUST NOT remain passed in cache; re-checking TestA must miss as not_recorded and detect skipped on re-run.
		cc, err := CheckCache(Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateHead,
			RequiredTests: map[string][]string{"app": {"TestA"}},
		})
		if err != nil || cc.AllCached || len(cc.Modules) != 1 || cc.Modules[0].CacheMissReason != "required_tests_not_recorded" {
			t.Fatalf("stale TestA passed leaked across full suite run: cc=%+v err=%v", cc, err)
		}
		rep3, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe,
			RequiredTests: map[string][]string{"app": {"TestA"}}, Runner: runner,
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if rep3.Reason != "required_tests_unmet" {
			t.Fatalf("expected required_tests_unmet for newly skipped TestA, rep=%+v err=%v", rep3, err)
		}
	})

	// P1-2: JUnit suite with explicit full Go package must NOT expand short classname="a" into module/a.
	t.Run("P1_junit_short_classname_no_spoof", func(t *testing.T) {
		t.Parallel()
		repo, eff, probe := newRepo(t, "trunk: v4\nmerge_mode: pr\nmodules:\n  app:\n    paths:\n      - pkg\n      - a\n    test_cmd: \"sh -c true\"\n")
		xml := `<testsuite name="example.org/case/pkg/a" package="example.org/case/pkg/a" tests="1" failures="0" errors="0"><testcase classname="a" name="TestDup"/></testsuite>`
		runner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
			if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
				_ = os.WriteFile(p, []byte(xml), 0o644)
			}
			return CommandResult{ExitCode: 0}, nil
		}}
		rep, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe,
			NoCache: true, RequiredTests: map[string][]string{"app": {"example.org/case/a::TestDup"}}, Runner: runner,
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if rep.Reason != "required_tests_unmet" {
			t.Fatalf("short classname='a' in pkg/a must NOT match example.org/case/a::TestDup: rep=%+v err=%v", rep, err)
		}
		// Mix: real example.org/case/a passed, pkg/a (classname=a) skipped -> a must be passed, pkg/a must be skipped.
		xml = `<testsuites>` +
			`<testsuite name="example.org/case/a" package="example.org/case/a" tests="1"><testcase classname="a" name="TestDup"/></testsuite>` +
			`<testsuite name="example.org/case/pkg/a" package="example.org/case/pkg/a" tests="1"><testcase classname="a" name="TestDup"><skipped/></testcase></testsuite>` +
			`</testsuites>`
		_, err = Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe,
			NoCache: true, RequiredTests: map[string][]string{"app": {"example.org/case/a::TestDup", "example.org/case/pkg/a::TestDup"}}, Runner: runner,
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		rec, rErr := CheckRecordedTests(Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateHead,
			RequiredTests: map[string][]string{"app": {"example.org/case/a::TestDup", "example.org/case/pkg/a::TestDup"}},
		})
		if rErr != nil || rec["app"]["example.org/case/a::TestDup"] != "passed" || rec["app"]["example.org/case/pkg/a::TestDup"] != "skipped" {
			t.Fatalf("mix disambiguation failed: rec=%+v err=%v", rec, rErr)
		}

		// Relative package/name + file pointing to pkg/a with short classname="a" must NOT spoof example.org/case/a::TestDup.
		xml = `<testsuite package="pkg/a" name="pkg/a" tests="1"><testcase name="TestDup" classname="a" file="pkg/a/app_test.go"/></testsuite>`
		repRel, relErr := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe,
			NoCache: true, RequiredTests: map[string][]string{"app": {"example.org/case/a::TestDup"}}, Runner: runner,
		})
		testutil.AssertErrCode(t, relErr, ErrVerifyFailed)
		if repRel.Reason != "required_tests_unmet" || len(repRel.UnmetRequiredTests) != 1 || repRel.UnmetRequiredTests[0].Status != "missing" {
			t.Fatalf("relative pkg/a with short classname='a' must report example.org/case/a::TestDup missing: rep=%+v err=%v", repRel, relErr)
		}
		// Mixed relative: pkg/a skipped, real a passed -> a passed, pkg/a skipped.
		xml = `<testsuites>` +
			`<testsuite package="pkg/a" name="pkg/a" tests="1"><testcase name="TestDup" classname="a" file="pkg/a/app_test.go"><skipped/></testcase></testsuite>` +
			`<testsuite package="a" name="a" tests="1"><testcase name="TestDup" classname="a" file="a/app_test.go"/></testsuite>` +
			`</testsuites>`
		_, relErr = Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe,
			NoCache: true, RequiredTests: map[string][]string{"app": {"example.org/case/a::TestDup", "example.org/case/pkg/a::TestDup"}}, Runner: runner,
		})
		testutil.AssertErrCode(t, relErr, ErrVerifyFailed)
		recRel, rErr := CheckRecordedTests(Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateHead,
			RequiredTests: map[string][]string{"app": {"example.org/case/a::TestDup", "example.org/case/pkg/a::TestDup"}},
		})
		if rErr != nil || recRel["app"]["example.org/case/a::TestDup"] != "passed" || recRel["app"]["example.org/case/pkg/a::TestDup"] != "skipped" {
			t.Fatalf("relative mix disambiguation failed: rec=%+v err=%v", recRel, rErr)
		}
		// Recovery: only real a passed (both with directory file="a/app_test.go" and bare file="app_test.go").
		xml = `<testsuite package="a" name="a" tests="1"><testcase name="TestDup" classname="a" file="a/app_test.go"/></testsuite>`
		if repOK, rErr := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe,
			NoCache: true, RequiredTests: map[string][]string{"app": {"example.org/case/a::TestDup"}}, Runner: runner,
		}); rErr != nil || !repOK.OK {
			t.Fatalf("relative recovery failed: rep=%+v err=%v", repOK, rErr)
		}
		// Bare filename file="app_test.go" must NOT override explicit package="a" / classname="a".
		xml = `<testsuites>` +
			`<testsuite package="pkg/a" name="pkg/a" tests="1"><testcase name="TestDup" classname="a" file="app_test.go"><skipped/></testcase></testsuite>` +
			`<testsuite package="a" name="a" tests="1"><testcase name="TestDup" classname="a" file="app_test.go"/></testsuite>` +
			`</testsuites>`
		_, relErr = Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe,
			NoCache: true, RequiredTests: map[string][]string{"app": {"example.org/case/a::TestDup", "example.org/case/pkg/a::TestDup"}}, Runner: runner,
		})
		testutil.AssertErrCode(t, relErr, ErrVerifyFailed)
		recBare, rErr := CheckRecordedTests(Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateHead,
			RequiredTests: map[string][]string{"app": {"example.org/case/a::TestDup", "example.org/case/pkg/a::TestDup"}},
		})
		if rErr != nil || recBare["app"]["example.org/case/a::TestDup"] != "passed" || recBare["app"]["example.org/case/pkg/a::TestDup"] != "skipped" {
			t.Fatalf("bare filename mix disambiguation failed: rec=%+v err=%v", recBare, rErr)
		}
		xml = `<testsuite package="a" name="a" tests="1"><testcase name="TestDup" classname="a" file="app_test.go"/></testsuite>`
		if repOK, rErr := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe,
			NoCache: true, RequiredTests: map[string][]string{"app": {"example.org/case/a::TestDup"}}, Runner: runner,
		}); rErr != nil || !repOK.OK {
			t.Fatalf("bare filename recovery failed: rep=%+v err=%v", repOK, rErr)
		}
	})

	// P2-3: when required test actually fails in suite, report actual failed test name and status (never not_recorded).
	t.Run("P2_failed_required_test_reports_name_and_status", func(t *testing.T) {
		t.Parallel()
		repo, eff, probe := newRepo(t, "trunk: v4\nmerge_mode: pr\nmodules:\n  app:\n    path: pkg/a\n    test_cmd: \"sh -c true\"\n")
		xml := `<testsuite name="example.org/case/pkg/a" tests="1" failures="1" errors="0"><testcase classname="example.org/case/pkg/a" name="TestA"><failure message="boom"/></testcase></testsuite>`
		runner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
			if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
				_ = os.WriteFile(p, []byte(xml), 0o644)
			}
			return CommandResult{ExitCode: 0}, nil
		}}
		rep, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe,
			NoCache: true, RequiredTests: map[string][]string{"app": {"TestA"}}, Runner: runner,
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if rep.Reason != "junit_report_failed" || len(rep.UnmetRequiredTests) != 1 || rep.UnmetRequiredTests[0].Test != "TestA" || rep.UnmetRequiredTests[0].Status != "failed" {
			t.Fatalf("expected junit_report_failed with TestA (failed), got rep=%+v err=%v", rep, err)
		}
		if !strings.Contains(err.Error(), "app:TestA (failed)") {
			t.Fatalf("expected error message to include app:TestA (failed), got %q", err.Error())
		}
		cc, cErr := CheckCache(Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe, Candidate: CandidateHead,
			RequiredTests: map[string][]string{"app": {"TestA"}},
		})
		if cErr != nil || cc.AllCached || len(cc.UnmetRequiredTests) != 1 || cc.UnmetRequiredTests[0].Status != "failed" {
			t.Fatalf("CheckCache on failed same-digest entry must report status=failed (not not_recorded): cc=%+v err=%v", cc, cErr)
		}
		// Recovery: TestA passes.
		xml = `<testsuite name="example.org/case/pkg/a" tests="1" failures="0" errors="0"><testcase classname="example.org/case/pkg/a" name="TestA"/></testsuite>`
		if repOK, rErr := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe,
			RequiredTests: map[string][]string{"app": {"TestA"}}, Runner: runner,
		}); rErr != nil || !repOK.OK {
			t.Fatalf("recovery failed: rep=%+v err=%v", repOK, rErr)
		}
	})

	// P2-4: literal "::" inside a Go subtest name must still match exact full name (Go JSON & JUnit XML).
	t.Run("P2_literal_double_colon_in_test_name", func(t *testing.T) {
		t.Parallel()
		repo, eff, probe := newRepo(t, "trunk: v4\nmerge_mode: pr\nmodules:\n  goapp:\n    path: pkg/a\n    test_cmd: \"go test ./pkg/a\"\n  japp:\n    path: a\n    test_cmd: \"sh -c true\"\n")
		runner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
			if len(spec.Argv) > 0 {
				return CommandResult{
					ExitCode: 0,
					Stdout:   []byte(`{"Action":"pass","Package":"example.org/case/pkg/a","Test":"TestOuter/case::id"}` + "\n"),
				}, nil
			}
			if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
				_ = os.WriteFile(p, []byte(`<testsuite name="example.org/case/a" tests="1" failures="0" errors="0"><testcase classname="example.org/case/a" name="TestOuter/case::id"/></testsuite>`), 0o644)
			}
			return CommandResult{ExitCode: 0}, nil
		}}
		rep, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe,
			NoCache: true,
			Modules: []string{"goapp", "japp"},
			RequiredTests: map[string][]string{
				"goapp": {"TestOuter/case::id"},
				"japp":  {"TestOuter/case::id"},
			},
			Runner: runner,
		})
		if err != nil || !rep.OK {
			t.Fatalf("literal :: test name must match exactly in both Go JSON and JUnit: err=%v rep=%+v", err, rep)
		}
		// Never fall back to short name "id" when only "id" exists.
		_, err = Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe,
			NoCache:       true,
			Modules:       []string{"goapp"},
			RequiredTests: map[string][]string{"goapp": {"TestOuter/missing::id"}},
			Runner: &mockRunner{fn: func(_ context.Context, _ CommandSpec) (CommandResult, error) {
				return CommandResult{
					ExitCode: 0,
					Stdout:   []byte(`{"Action":"pass","Package":"example.org/case/pkg/a","Test":"id"}` + "\n"),
				}, nil
			}},
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
	})
}

func TestRequiredTestsFileQualAndUnconfirmed_177(t *testing.T) {
	t.Parallel()

	newRepo := func(t *testing.T, cfgYAML string, withGoMod bool) (gitprobe.RepoInfo, config.EffectiveConfig, gitprobe.ProbeResult) {
		t.Helper()
		root := testutil.InitTempGitRepo(t)
		runGit(t, root, "checkout", "-B", "v4")
		writeFileRel(t, root, ".mdf/config.yaml", cfgYAML)
		if withGoMod {
			writeFileRel(t, root, "go.mod", "module example.org/case\n\ngo 1.23\n")
		}
		writeFileRel(t, root, "pkg/a/a.go", "package a\n")
		writeFileRel(t, root, "pkg/b/b.go", "package b\n")
		writeFileRel(t, root, "tests/a/test_dup.py", "def test_x(): pass\n")
		runGit(t, root, "add", ".")
		runGit(t, root, "commit", "-m", "chore: base")
		runGit(t, root, "checkout", "-b", "feat/177")
		writeFileRel(t, root, "pkg/a/a.go", "package a\n// 1\n")
		writeFileRel(t, root, "tests/a/test_dup.py", "def test_x(): pass\n# 1\n")
		runGit(t, root, "add", ".")
		runGit(t, root, "commit", "-m", "fix: 177")
		return probeAndOpts(t, root)
	}

	t.Run("go_file_qualifier_json_and_junit", func(t *testing.T) {
		t.Parallel()
		repo, eff, probe := newRepo(t, "trunk: v4\nmerge_mode: pr\nmodules:\n  app:\n    paths:\n      - pkg/a\n      - pkg/b\n    test_cmd: \"go test ./pkg/...\"\n", true)
		// Only pkg/b TestDup passes in go test -json -> pkg/a/a_test.go::TestDup must be missing.
		onlyB := &mockRunner{fn: func(_ context.Context, _ CommandSpec) (CommandResult, error) {
			return CommandResult{
				ExitCode: 0,
				Stdout:   []byte(`{"Action":"pass","Package":"example.org/case/pkg/b","Test":"TestDup"}` + "\n"),
			}, nil
		}}
		rep, err := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe, NoCache: true,
			RequiredTests: map[string][]string{"app": {"pkg/a/a_test.go::TestDup"}}, Runner: onlyB,
		})
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if len(rep.UnmetRequiredTests) != 1 || rep.UnmetRequiredTests[0].Status != "missing" {
			t.Fatalf("only pkg/b passed must report pkg/a/a_test.go::TestDup missing, got %+v", rep.UnmetRequiredTests)
		}
		// Now pkg/a TestDup passes in go test -json -> must pass.
		bothPass := &mockRunner{fn: func(_ context.Context, _ CommandSpec) (CommandResult, error) {
			return CommandResult{
				ExitCode: 0,
				Stdout: []byte(`{"Action":"pass","Package":"example.org/case/pkg/b","Test":"TestDup"}` + "\n" +
					`{"Action":"pass","Package":"example.org/case/pkg/a","Test":"TestDup"}` + "\n"),
			}, nil
		}}
		if repOK, rErr := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe, NoCache: true,
			RequiredTests: map[string][]string{"app": {"pkg/a/a_test.go::TestDup"}}, Runner: bothPass,
		}); rErr != nil || !repOK.OK {
			t.Fatalf("pkg/a/a_test.go::TestDup should pass when pkg/a passes: rep=%+v err=%v", repOK, rErr)
		}

		// Go JUnit XML without file attr but with package/classname metadata.
		repoJ, effJ, probeJ := newRepo(t, "trunk: v4\nmerge_mode: pr\nmodules:\n  app:\n    paths:\n      - pkg/a\n      - pkg/b\n    test_cmd: \"sh -c true\"\n", true)
		runXML := func(xml string, req string) (Report, error) {
			runner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
					_ = os.WriteFile(p, []byte(xml), 0o644)
				}
				return CommandResult{ExitCode: 0}, nil
			}}
			return Run(context.Background(), Options{
				Repo: repoJ, EffectiveConfig: effJ, Probe: probeJ, NoCache: true,
				RequiredTests: map[string][]string{"app": {req}}, Runner: runner,
			})
		}
		repJ, errJ := runXML(`<testsuite package="example.org/case/pkg/b" name="example.org/case/pkg/b"><testcase classname="example.org/case/pkg/b" name="TestDup"/></testsuite>`, "pkg/a/a_test.go::TestDup")
		testutil.AssertErrCode(t, errJ, ErrVerifyFailed)
		if len(repJ.UnmetRequiredTests) != 1 || repJ.UnmetRequiredTests[0].Status != "missing" {
			t.Fatalf("JUnit wrong go pkg must be missing, got %+v", repJ.UnmetRequiredTests)
		}
		repBare, errBare := runXML(`<testsuite name="app"><testcase name="TestDup"/></testsuite>`, "pkg/a/a_test.go::TestDup")
		testutil.AssertErrCode(t, errBare, ErrVerifyFailed)
		if len(repBare.UnmetRequiredTests) != 1 || repBare.UnmetRequiredTests[0].Status != "unconfirmed" {
			t.Fatalf("JUnit bare Go testcase must be unconfirmed, got %+v", repBare.UnmetRequiredTests)
		}
		if repOK, rErr := runXML(`<testsuite package="example.org/case/pkg/a" name="example.org/case/pkg/a"><testcase classname="example.org/case/pkg/a" name="TestDup"/></testsuite>`, "pkg/a/a_test.go::TestDup"); rErr != nil || !repOK.OK {
			t.Fatalf("JUnit matching go pkg must pass: rep=%+v err=%v", repOK, rErr)
		}
		// Without go.mod, go test -json cannot map .go file to import path -> bare name yields unconfirmed.
		repoNoMod, effNoMod, probeNoMod := newRepo(t, "trunk: v4\nmerge_mode: pr\nmodules:\n  app:\n    paths:\n      - pkg/a\n      - pkg/b\n    test_cmd: \"go test ./pkg/...\"\n", false)
		repNoMod, errNoMod := Run(context.Background(), Options{
			Repo: repoNoMod, EffectiveConfig: effNoMod, Probe: probeNoMod, NoCache: true,
			RequiredTests: map[string][]string{"app": {"pkg/a/a_test.go::TestDup"}}, Runner: onlyB,
		})
		testutil.AssertErrCode(t, errNoMod, ErrVerifyFailed)
		if len(repNoMod.UnmetRequiredTests) != 1 || repNoMod.UnmetRequiredTests[0].Status != "unconfirmed" {
			t.Fatalf("go.mod absent must report unconfirmed when bare name seen, got %+v", repNoMod.UnmetRequiredTests)
		}
	})

	t.Run("non_go_file_qualifier_suite_file_and_unconfirmed_bare", func(t *testing.T) {
		t.Parallel()
		repo, eff, probe := newRepo(t, "trunk: v4\nmerge_mode: pr\nmodules:\n  app:\n    path: tests\n    test_cmd: \"sh -c true\"\n", true)
		runXML := func(xml string, req string) (Report, error) {
			runner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
					_ = os.WriteFile(p, []byte(xml), 0o644)
				}
				return CommandResult{ExitCode: 0}, nil
			}}
			return Run(context.Background(), Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe, NoCache: true,
				RequiredTests: map[string][]string{"app": {req}}, Runner: runner,
			})
		}

		// Wrong file tests/b/test_dup.py passed -> missing.
		rep, err := runXML(`<testsuite name="pytest" file="tests/b/test_dup.py"><testcase name="test_x[1, 2]"/></testsuite>`, "tests/a/test_dup.py::test_x[1, 2]")
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if len(rep.UnmetRequiredTests) != 1 || rep.UnmetRequiredTests[0].Status != "missing" {
			t.Fatalf("wrong suite file must be missing, got %+v", rep.UnmetRequiredTests)
		}

		// Bare testcase with no file/package/classname metadata -> unconfirmed (never pass on bare name).
		rep, err = runXML(`<testsuite name="app"><testcase name="test_x[1, 2]"/></testsuite>`, "tests/a/test_dup.py::test_x[1, 2]")
		testutil.AssertErrCode(t, err, ErrVerifyFailed)
		if len(rep.UnmetRequiredTests) != 1 || rep.UnmetRequiredTests[0].Status != "unconfirmed" {
			t.Fatalf("bare testcase without metadata must be unconfirmed, got %+v", rep.UnmetRequiredTests)
		}

		// Matching suite file (inherited by testcase) -> passed.
		if repOK, rErr := runXML(`<testsuite name="pytest" file="tests/a/test_dup.py"><testcase name="test_x[1, 2]"/></testsuite>`, "tests/a/test_dup.py::test_x[1, 2]"); rErr != nil || !repOK.OK {
			t.Fatalf("matching suite file must pass: rep=%+v err=%v", repOK, rErr)
		}

		// Matching pytest dotted classname (without file attr) -> passed.
		if repOK, rErr := runXML(`<testsuite name="pytest"><testcase classname="tests.a.test_dup" name="test_x[1, 2]"/></testsuite>`, "tests/a/test_dup.py::test_x[1, 2]"); rErr != nil || !repOK.OK {
			t.Fatalf("matching pytest dotted classname must pass: rep=%+v err=%v", repOK, rErr)
		}

		// Pytest class + method target: wrong class blocked, matching class passed.
		_, errCls := runXML(`<testsuite name="pytest"><testcase classname="tests.b.test_dup.TestCls" name="test_x[1, 2]"/></testsuite>`, "tests/a/test_dup.py::TestCls::test_x[1, 2]")
		testutil.AssertErrCode(t, errCls, ErrVerifyFailed)
		if repOK, rErr := runXML(`<testsuite name="pytest"><testcase classname="tests.a.test_dup.TestCls" name="test_x[1, 2]"/></testsuite>`, "tests/a/test_dup.py::TestCls::test_x[1, 2]"); rErr != nil || !repOK.OK {
			t.Fatalf("matching pytest class dotted classname must pass: rep=%+v err=%v", repOK, rErr)
		}

		// Review-1 Finding 1: no generalized "::" stripping inside brackets, no classname=="" bypass, no language suffix enum.
		repJSNoCls, errJSNoCls := runXML(`<testsuite name="jest"><testcase file="tests/a/demo.test.js" name="child"/></testsuite>`, "tests/a/demo.test.js::parent::child")
		testutil.AssertErrCode(t, errJSNoCls, ErrVerifyFailed)
		if len(repJSNoCls.UnmetRequiredTests) != 1 || repJSNoCls.UnmetRequiredTests[0].Status != "unconfirmed" {
			t.Fatalf("JS short child without classname must be unconfirmed, got %+v", repJSNoCls.UnmetRequiredTests)
		}
		if repOK, rErr := runXML(`<testsuite name="jest"><testcase file="tests/a/demo.test.js" name="parent::child"/></testsuite>`, "tests/a/demo.test.js::parent::child"); rErr != nil || !repOK.OK {
			t.Fatalf("JS exact parent::child must pass: rep=%+v err=%v", repOK, rErr)
		}
		if repOK, rErr := runXML(`<testsuite name="jest"><testcase file="tests/a/demo.test.js" classname="parent" name="child"/></testsuite>`, "tests/a/demo.test.js::parent::child"); rErr != nil || !repOK.OK {
			t.Fatalf("JS matching classname+method must pass: rep=%+v err=%v", repOK, rErr)
		}
		repPyNoCls, errPyNoCls := runXML(`<testsuite name="pytest"><testcase file="tests/a/test_ip.py" name="test_ip"/></testsuite>`, "tests/a/test_ip.py::TestOne::test_ip")
		testutil.AssertErrCode(t, errPyNoCls, ErrVerifyFailed)
		if len(repPyNoCls.UnmetRequiredTests) != 1 || repPyNoCls.UnmetRequiredTests[0].Status != "unconfirmed" {
			t.Fatalf("pytest method without classname must be unconfirmed, got %+v", repPyNoCls.UnmetRequiredTests)
		}
		if repOK, rErr := runXML(`<testsuite name="pytest"><testcase classname="tests.a.test_ip" name="test_ip[::1]"/></testsuite>`, "tests/a/test_ip.py::test_ip[::1]"); rErr != nil || !repOK.OK {
			t.Fatalf("literal :: inside brackets must match dotted classname: rep=%+v err=%v", repOK, rErr)
		}
		if repOK, rErr := runXML(`<testsuite name="pytest"><testcase classname="tests.a.test_ip" name="test_ip[::1, &quot;a&quot;, 'b';c]"/></testsuite>`, `tests/a/test_ip.py::test_ip[::1, "a", 'b';c]`); rErr != nil || !repOK.OK {
			t.Fatalf("literal :: with quotes/comma inside brackets must match dotted classname: rep=%+v err=%v", repOK, rErr)
		}
		repSwWrong, errSwWrong := runXML(`<testsuite name="xctest"><testcase file="tests/b/IPTests.swift" name="testIP"/></testsuite>`, "tests/a/IPTests.swift::testIP")
		testutil.AssertErrCode(t, errSwWrong, ErrVerifyFailed)
		if len(repSwWrong.UnmetRequiredTests) != 1 || repSwWrong.UnmetRequiredTests[0].Status != "missing" {
			t.Fatalf("swift wrong file must be missing, got %+v", repSwWrong.UnmetRequiredTests)
		}
		if repOK, rErr := runXML(`<testsuite name="xctest"><testcase file="tests/a/IPTests.swift" name="testIP"/></testsuite>`, "tests/a/IPTests.swift::testIP"); rErr != nil || !repOK.OK {
			t.Fatalf("swift exact file+name must pass: rep=%+v err=%v", repOK, rErr)
		}
	})

	t.Run("parameterized_short_name_no_spoof", func(t *testing.T) {
		t.Parallel()
		repo, eff, probe := newRepo(t, "trunk: v4\nmerge_mode: pr\nmodules:\n  app:\n    path: tests\n    test_cmd: \"sh -c true\"\n", true)
		xmlShort := `<testsuite name="pytest"><testcase classname="tests.a.test_dup" name="test_x[1"/></testsuite>`
		xmlFull := `<testsuite name="pytest"><testcase classname="tests.a.test_dup" name="test_x[1, 2]"/></testsuite>`
		run := func(xml string, req string) (Report, error) {
			runner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
					_ = os.WriteFile(p, []byte(xml), 0o644)
				}
				return CommandResult{ExitCode: 0}, nil
			}}
			return Run(context.Background(), Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe, NoCache: true,
				RequiredTests: map[string][]string{"app": {req}}, Runner: runner,
			})
		}
		_, errShort := run(xmlShort, "test_x[1, 2]")
		testutil.AssertErrCode(t, errShort, ErrVerifyFailed)
		if rep, err := run(xmlFull, "test_x[1, 2]"); err != nil || !rep.OK {
			t.Fatalf("exact full name must pass: rep=%+v err=%v", rep, err)
		}
	})

	// Review-1 Finding 2: directory-qualified testsuite.file must not be shadowed by bare testcase.file or short classname.
	t.Run("suite_file_precedence_and_short_classname_177", func(t *testing.T) {
		t.Parallel()
		repo, eff, probe := newRepo(t, "trunk: v4\nmerge_mode: pr\nmodules:\n  app:\n    paths:\n      - a\n      - pkg/a\n    test_cmd: \"sh -c true\"\n", true)
		runXML := func(xml string) (Report, error) {
			runner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
					_ = os.WriteFile(p, []byte(xml), 0o644)
				}
				return CommandResult{ExitCode: 0}, nil
			}}
			return Run(context.Background(), Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe, NoCache: true,
				RequiredTests: map[string][]string{"app": {"a/same_test.go::TestDup"}}, Runner: runner,
			})
		}
		repWrong, errWrong := runXML(`<testsuite file="pkg/a/same_test.go"><testcase classname="a" file="same_test.go" name="TestDup"/></testsuite>`)
		testutil.AssertErrCode(t, errWrong, ErrVerifyFailed)
		if len(repWrong.UnmetRequiredTests) != 1 || repWrong.UnmetRequiredTests[0].Status != "missing" {
			t.Fatalf("pkg/a suite file must beat bare file & short classname and report missing, got %+v", repWrong.UnmetRequiredTests)
		}
		repShort, errShort := runXML(`<testsuite name="app"><testcase classname="a" name="TestDup"/></testsuite>`)
		testutil.AssertErrCode(t, errShort, ErrVerifyFailed)
		if len(repShort.UnmetRequiredTests) != 1 || repShort.UnmetRequiredTests[0].Status != "unconfirmed" {
			t.Fatalf("ambiguous short classname alone must be unconfirmed, got %+v", repShort.UnmetRequiredTests)
		}
		if repOK, rErr := runXML(`<testsuite file="a/same_test.go"><testcase classname="a" file="same_test.go" name="TestDup"/></testsuite>`); rErr != nil || !repOK.OK {
			t.Fatalf("matching suite file must pass: rep=%+v err=%v", repOK, rErr)
		}
		if repOK, rErr := runXML(`<testsuite package="a" name="a"><testcase classname="a" name="TestDup"/></testsuite>`); rErr != nil || !repOK.OK {
			t.Fatalf("explicit package='a' must pass: rep=%+v err=%v", repOK, rErr)
		}
		// Review-2 Finding 3: conflicting full suite name must beat short package="a".
		repConflictPkg, errConflictPkg := runXML(`<testsuite package="a" name="example.org/case/pkg/a"><testcase classname="a" name="TestDup"/></testsuite>`)
		testutil.AssertErrCode(t, errConflictPkg, ErrVerifyFailed)
		if len(repConflictPkg.UnmetRequiredTests) != 1 || repConflictPkg.UnmetRequiredTests[0].Status != "missing" {
			t.Fatalf("conflicting full suite name must beat short package='a' and report missing, got %+v", repConflictPkg.UnmetRequiredTests)
		}
		if repOK, rErr := runXML(`<testsuite package="a" name="example.org/case/a"><testcase classname="a" name="TestDup"/></testsuite>`); rErr != nil || !repOK.OK {
			t.Fatalf("matching full suite name must pass: rep=%+v err=%v", repOK, rErr)
		}
	})

	// Review-2 Finding 2: dotted classname must stay exact and never be mistaken for a file path.
	t.Run("dotted_classname_exact_no_file_confusion_177", func(t *testing.T) {
		t.Parallel()
		repo, eff, probe := newRepo(t, "trunk: v4\nmerge_mode: pr\nmodules:\n  app:\n    path: tests\n    test_cmd: \"sh -c true\"\n", true)
		runXML := func(xml string) (Report, error) {
			runner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
					_ = os.WriteFile(p, []byte(xml), 0o644)
				}
				return CommandResult{ExitCode: 0}, nil
			}}
			return Run(context.Background(), Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe, NoCache: true,
				RequiredTests: map[string][]string{"app": {"tests.refunds.TestCard::test_refund"}}, Runner: runner,
			})
		}
		repShort, errShort := runXML(`<testsuite name="pytest"><testcase classname="tests.refunds" name="test_refund"/></testsuite>`)
		testutil.AssertErrCode(t, errShort, ErrVerifyFailed)
		if len(repShort.UnmetRequiredTests) != 1 || repShort.UnmetRequiredTests[0].Status != "missing" {
			t.Fatalf("short dotted classname must be missing, got %+v", repShort.UnmetRequiredTests)
		}
		if repOK, rErr := runXML(`<testsuite name="pytest"><testcase classname="tests.refunds.TestCard" name="test_refund"/></testsuite>`); rErr != nil || !repOK.OK {
			t.Fatalf("exact dotted classname must pass: rep=%+v err=%v", repOK, rErr)
		}
	})

	// Review-3 Findings 2 & 3: confirmed Go FQN/dot package targets must reject bare short classname as unconfirmed;
	// root-level files with repo or runner file evidence must match exact file/class/method.
	t.Run("go_fqn_no_short_classname_and_root_file_177", func(t *testing.T) {
		t.Parallel()
		repo, eff, probe := newRepo(t, "trunk: v4\nmerge_mode: pr\nmodules:\n  app:\n    paths:\n      - a\n      - pkg/a\n      - test_ip.py\n    test_cmd: \"sh -c true\"\n", true)
		writeFileRel(t, repo.Root, "test_ip.py", "def test_root(): pass\n")
		runXML := func(xml string, req string) (Report, error) {
			runner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
					_ = os.WriteFile(p, []byte(xml), 0o644)
				}
				return CommandResult{ExitCode: 0}, nil
			}}
			return Run(context.Background(), Options{
				Repo: repo, EffectiveConfig: eff, Probe: probe, NoCache: true,
				RequiredTests: map[string][]string{"app": {req}}, Runner: runner,
			})
		}

		for _, req := range []string{"example.org/case/a::TestDup", "example.org/case/a.TestDup"} {
			repShort, errShort := runXML(`<testsuite name="app"><testcase classname="a" name="TestDup"/></testsuite>`, req)
			testutil.AssertErrCode(t, errShort, ErrVerifyFailed)
			if len(repShort.UnmetRequiredTests) != 1 || repShort.UnmetRequiredTests[0].Status != "unconfirmed" {
				t.Fatalf("%s with bare short classname must be unconfirmed, got %+v", req, repShort.UnmetRequiredTests)
			}
			if repOK, rErr := runXML(`<testsuite name="app"><testcase classname="example.org/case/a" name="TestDup"/></testsuite>`, req); rErr != nil || !repOK.OK {
				t.Fatalf("%s with full classname must pass: rep=%+v err=%v", req, repOK, rErr)
			}
			if repOK, rErr := runXML(`<testsuite package="a" name="a"><testcase classname="a" name="TestDup"/></testsuite>`, req); rErr != nil || !repOK.OK {
				t.Fatalf("%s with explicit package='a' must pass: rep=%+v err=%v", req, repOK, rErr)
			}
		}

		// Root-level file class + method and root function.
		repBadCls, errBadCls := runXML(`<testsuite name="pytest"><testcase file="test_ip.py" classname="test_ip.TestOther" name="test_v6"/></testsuite>`, "test_ip.py::TestIP::test_v6")
		testutil.AssertErrCode(t, errBadCls, ErrVerifyFailed)
		if len(repBadCls.UnmetRequiredTests) != 1 || repBadCls.UnmetRequiredTests[0].Status != "missing" {
			t.Fatalf("root file wrong class must be missing, got %+v", repBadCls.UnmetRequiredTests)
		}
		if repOK, rErr := runXML(`<testsuite name="pytest"><testcase file="test_ip.py" classname="test_ip.TestIP" name="test_v6"/></testsuite>`, "test_ip.py::TestIP::test_v6"); rErr != nil || !repOK.OK {
			t.Fatalf("root file exact class+method must pass: rep=%+v err=%v", repOK, rErr)
		}
		repBadRoot, errBadRoot := runXML(`<testsuite name="pytest"><testcase classname="other.test_ip" name="test_root"/></testsuite>`, "test_ip.py::test_root")
		testutil.AssertErrCode(t, errBadRoot, ErrVerifyFailed)
		if len(repBadRoot.UnmetRequiredTests) != 1 || repBadRoot.UnmetRequiredTests[0].Status != "missing" {
			t.Fatalf("root file wrong func classname must be missing, got %+v", repBadRoot.UnmetRequiredTests)
		}
		if repOK, rErr := runXML(`<testsuite name="pytest"><testcase classname="test_ip" name="test_root"/></testsuite>`, "test_ip.py::test_root"); rErr != nil || !repOK.OK {
			t.Fatalf("root file exact func classname must pass: rep=%+v err=%v", repOK, rErr)
		}
	})

	// Review-1 Finding 3 & Review-2 Finding 4: cross-module file-qualified test (Go JSON and JUnit literal node ID)
	// must not let module a claim module b's file.
	t.Run("cross_module_file_ownership_177", func(t *testing.T) {
		t.Parallel()
		repo, eff, probe := newRepo(t, "trunk: v4\nmerge_mode: pr\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"go test ./pkg/...\"\n  b:\n    path: pkg/b\n    test_cmd: \"go test ./pkg/b\"\n", true)
		onlyB := &mockRunner{fn: func(_ context.Context, _ CommandSpec) (CommandResult, error) {
			return CommandResult{
				ExitCode: 0,
				Stdout:   []byte(`{"Action":"pass","Package":"example.org/case/pkg/b","Test":"TestDup"}` + "\n"),
			}, nil
		}}
		repCross, errCross := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe, NoCache: true,
			Modules:       []string{"a"},
			RequiredTests: map[string][]string{"a": {"pkg/b/same_test.go::TestDup"}},
			Runner:        onlyB,
		})
		testutil.AssertErrCode(t, errCross, ErrVerifyFailed)
		if len(repCross.UnmetRequiredTests) != 1 || repCross.UnmetRequiredTests[0].Status != "missing" {
			t.Fatalf("module a must not claim module b file, got %+v", repCross.UnmetRequiredTests)
		}
		if repB, errB := Run(context.Background(), Options{
			Repo: repo, EffectiveConfig: eff, Probe: probe, NoCache: true,
			Modules:       []string{"b"},
			RequiredTests: map[string][]string{"b": {"pkg/b/same_test.go::TestDup"}},
			Runner:        onlyB,
		}); errB != nil || !repB.OK {
			t.Fatalf("module b must pass its own file: rep=%+v err=%v", repB, errB)
		}

		// Review-2 Finding 4: JUnit literal full node ID for module b's file must NOT bypass ownership check under module a.
		repoJ, effJ, probeJ := newRepo(t, "trunk: v4\nmerge_mode: pr\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"sh -c true\"\n  b:\n    path: pkg/b\n    test_cmd: \"sh -c true\"\n", true)
		junitRunner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
			if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
				_ = os.WriteFile(p, []byte(`<testsuite name="pytest"><testcase file="pkg/b/test_api.py" name="pkg/b/test_api.py::test_dup"/></testsuite>`), 0o644)
			}
			return CommandResult{ExitCode: 0}, nil
		}}
		repCrossJ, errCrossJ := Run(context.Background(), Options{
			Repo: repoJ, EffectiveConfig: effJ, Probe: probeJ, NoCache: true,
			Modules:       []string{"a"},
			RequiredTests: map[string][]string{"a": {"pkg/b/test_api.py::test_dup"}},
			Runner:        junitRunner,
		})
		testutil.AssertErrCode(t, errCrossJ, ErrVerifyFailed)
		if len(repCrossJ.UnmetRequiredTests) != 1 || repCrossJ.UnmetRequiredTests[0].Status != "missing" {
			t.Fatalf("module a must not claim module b JUnit node ID, got %+v", repCrossJ.UnmetRequiredTests)
		}
		if repBJ, errBJ := Run(context.Background(), Options{
			Repo: repoJ, EffectiveConfig: effJ, Probe: probeJ, NoCache: true,
			Modules:       []string{"b"},
			RequiredTests: map[string][]string{"b": {"pkg/b/test_api.py::test_dup"}},
			Runner:        junitRunner,
		}); errBJ != nil || !repBJ.OK {
			t.Fatalf("module b must pass its own JUnit node ID: rep=%+v err=%v", repBJ, errBJ)
		}
	})

	// Integration with #171: two-module repo-level override (verify.test_cmd) for both Go JSON and JUnit XML.
	t.Run("repo_override_two_modules_gojson_and_junit_177", func(t *testing.T) {
		t.Parallel()
		// 1) Go JSON whole-repo override: only pkg/b passes TestDup -> a:pkg/b/same_test.go::TestDup and a:pkg/a/same_test.go::TestDup
		//    must both fail as missing; b:pkg/b/same_test.go::TestDup passes; after pkg/a also passes, a passes!
		cfgGo := "trunk: v4\nmerge_mode: pr\nverification:\n  test_cmd: \"go test ./pkg/...\"\nmodules:\n  a:\n    path: pkg/a\n  b:\n    path: pkg/b\n"
		repoG, effG, probeG := newRepo(t, cfgGo, true)
		onlyBJSON := &mockRunner{fn: func(_ context.Context, _ CommandSpec) (CommandResult, error) {
			return CommandResult{
				ExitCode: 0,
				Stdout:   []byte(`{"Action":"pass","Package":"example.org/case/pkg/b","Test":"TestDup"}` + "\n"),
			}, nil
		}}
		bothJSON := &mockRunner{fn: func(_ context.Context, _ CommandSpec) (CommandResult, error) {
			return CommandResult{
				ExitCode: 0,
				Stdout: []byte(`{"Action":"pass","Package":"example.org/case/pkg/b","Test":"TestDup"}` + "\n" +
					`{"Action":"pass","Package":"example.org/case/pkg/a","Test":"TestDup"}` + "\n"),
			}, nil
		}}
		for _, req := range []map[string][]string{
			{"a": {"pkg/b/same_test.go::TestDup"}},
			{"a": {"pkg/a/same_test.go::TestDup"}},
		} {
			rep, err := Run(context.Background(), Options{
				Repo: repoG, EffectiveConfig: effG, Probe: probeG, NoCache: true,
				RequiredTests: req, Runner: onlyBJSON,
			})
			testutil.AssertErrCode(t, err, ErrVerifyFailed)
			if len(rep.UnmetRequiredTests) != 1 || rep.UnmetRequiredTests[0].Status != "missing" {
				t.Fatalf("repo-override Go JSON %+v must fail missing when only b passes, got %+v", req, rep.UnmetRequiredTests)
			}
		}
		if repOK, errOK := Run(context.Background(), Options{
			Repo: repoG, EffectiveConfig: effG, Probe: probeG, NoCache: true,
			RequiredTests: map[string][]string{"b": {"pkg/b/same_test.go::TestDup"}}, Runner: onlyBJSON,
		}); errOK != nil || !repOK.OK {
			t.Fatalf("repo-override Go JSON b must pass: rep=%+v err=%v", repOK, errOK)
		}
		if repOK, errOK := Run(context.Background(), Options{
			Repo: repoG, EffectiveConfig: effG, Probe: probeG, NoCache: true,
			RequiredTests: map[string][]string{"a": {"pkg/a/same_test.go::TestDup"}}, Runner: bothJSON,
		}); errOK != nil || !repOK.OK {
			t.Fatalf("repo-override Go JSON a must pass once pkg/a runs: rep=%+v err=%v", repOK, errOK)
		}

		// 2) JUnit whole-repo override: only pkg/b passes (both suite.file + bare testcase.file, and literal node ID).
		cfgJ := "trunk: v4\nmerge_mode: pr\nverification:\n  test_cmd: \"sh -c true\"\nmodules:\n  a:\n    path: pkg/a\n  b:\n    path: pkg/b\n"
		repoJ, effJ, probeJ := newRepo(t, cfgJ, true)
		runJ := func(xml string, req map[string][]string) (Report, error) {
			runner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
					_ = os.WriteFile(p, []byte(xml), 0o644)
				}
				return CommandResult{ExitCode: 0}, nil
			}}
			return Run(context.Background(), Options{
				Repo: repoJ, EffectiveConfig: effJ, Probe: probeJ, NoCache: true,
				RequiredTests: req, Runner: runner,
			})
		}
		xmlOnlyB := `<testsuite file="pkg/b/same_test.go"><testcase classname="b" file="same_test.go" name="TestDup"/></testsuite>`
		repJB, errJB := runJ(xmlOnlyB, map[string][]string{"a": {"pkg/a/same_test.go::TestDup"}})
		testutil.AssertErrCode(t, errJB, ErrVerifyFailed)
		if len(repJB.UnmetRequiredTests) != 1 || repJB.UnmetRequiredTests[0].Status != "missing" {
			t.Fatalf("repo-override JUnit only B must reject A as missing, got %+v", repJB.UnmetRequiredTests)
		}
		xmlNodeB := `<testsuite name="pytest"><testcase file="pkg/b/test_api.py" name="pkg/b/test_api.py::test_dup"/></testsuite>`
		repJNode, errJNode := runJ(xmlNodeB, map[string][]string{"a": {"pkg/b/test_api.py::test_dup"}})
		testutil.AssertErrCode(t, errJNode, ErrVerifyFailed)
		if len(repJNode.UnmetRequiredTests) != 1 || repJNode.UnmetRequiredTests[0].Status != "missing" {
			t.Fatalf("repo-override JUnit B literal node ID must reject A as missing, got %+v", repJNode.UnmetRequiredTests)
		}
		if repOK, errOK := runJ(xmlNodeB, map[string][]string{"b": {"pkg/b/test_api.py::test_dup"}}); errOK != nil || !repOK.OK {
			t.Fatalf("repo-override JUnit B literal node ID must pass for B: rep=%+v err=%v", repOK, errOK)
		}
		xmlBoth := `<testsuites><testsuite file="pkg/b/same_test.go"><testcase classname="b" file="same_test.go" name="TestDup"/></testsuite><testsuite file="pkg/a/same_test.go"><testcase classname="a" file="same_test.go" name="TestDup"/></testsuite></testsuites>`
		if repOK, errOK := runJ(xmlBoth, map[string][]string{"a": {"pkg/a/same_test.go::TestDup"}, "b": {"pkg/b/same_test.go::TestDup"}}); errOK != nil || !repOK.OK {
			t.Fatalf("repo-override JUnit both must pass: rep=%+v err=%v", repOK, errOK)
		}

		// Review-4 upstream owner fix: A=a, B=pkg/a, suite package+name=example.org/case/pkg/a, testcase classname="a" (no file).
		// Strong suite package must determine owner=b (never let short classname="a" credit a:TestDup or reject b's valid FQN/file).
		cfgAB := "trunk: v4\nmerge_mode: pr\nverification:\n  test_cmd: \"sh -c true\"\nmodules:\n  a:\n    path: a\n  b:\n    path: pkg/a\n"
		repoAB, effAB, probeAB := newRepo(t, cfgAB, true)
		runAB := func(xml string, req map[string][]string) (Report, error) {
			runner := &mockRunner{fn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				if p, ok := envLookup(spec.Env, "MDF_JUNIT_XML"); ok && p != "" {
					_ = os.WriteFile(p, []byte(xml), 0o644)
				}
				return CommandResult{ExitCode: 0}, nil
			}}
			return Run(context.Background(), Options{
				Repo: repoAB, EffectiveConfig: effAB, Probe: probeAB, NoCache: true,
				RequiredTests: req, Runner: runner,
			})
		}
		xmlShortCls := `<testsuite package="example.org/case/pkg/a" name="example.org/case/pkg/a"><testcase classname="a" name="TestDup"/></testsuite>`
		for _, badReq := range []map[string][]string{
			{"a": {"TestDup"}},
			{"a": {"example.org/case/a::TestDup"}},
		} {
			rep, err := runAB(xmlShortCls, badReq)
			testutil.AssertErrCode(t, err, ErrVerifyFailed)
			if len(rep.UnmetRequiredTests) != 1 || rep.UnmetRequiredTests[0].Status != "missing" {
				t.Fatalf("strong suite pkg/a must reject %+v as missing, got %+v", badReq, rep.UnmetRequiredTests)
			}
		}
		for _, okReq := range []map[string][]string{
			{"b": {"example.org/case/pkg/a::TestDup"}},
			{"b": {"pkg/a/same_test.go::TestDup"}},
		} {
			if repOK, errOK := runAB(xmlShortCls, okReq); errOK != nil || !repOK.OK {
				t.Fatalf("strong suite pkg/a must credit %+v: rep=%+v err=%v", okReq, repOK, errOK)
			}
		}
	})
}
