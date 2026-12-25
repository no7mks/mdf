package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/store"
	"github.com/no7mks/mdf/internal/testutil"
)

func isolateUserConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("MDF_CONFIG_HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	return dir
}

func runGitStatusTest(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
}

func TestParseStatusArgsAndHelpers(t *testing.T) {
	if ref, err := parseStatusArgs(nil); err != nil || ref != "" {
		t.Fatalf("parseStatusArgs(nil) = (%q, %v)", ref, err)
	}
	if ref, err := parseStatusArgs([]string{"--against", "v4"}); err != nil || ref != "v4" {
		t.Fatalf("parseStatusArgs(--against v4) = (%q, %v)", ref, err)
	}
	if ref, err := parseStatusArgs([]string{"--against=origin/v4"}); err != nil || ref != "origin/v4" {
		t.Fatalf("parseStatusArgs(--against=origin/v4) = (%q, %v)", ref, err)
	}

	invalid := [][]string{
		{"--against"},
		{"--against="},
		{"--against", "-inject"},
		{"--against", "v4", "--against", "main"},
		{"--against=v4", "--against=main"},
		{"--bogus"},
		{"extra-pos"},
	}
	for _, args := range invalid {
		_, err := parseStatusArgs(args)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}

	if got := deriveDeliverySlug(""); got != "" {
		t.Errorf("deriveDeliverySlug('') = %q", got)
	}
	if got := deriveDeliverySlug("bad\x00branch"); got != "" {
		t.Errorf("deriveDeliverySlug(control) = %q", got)
	}
	wantKey, _ := store.BranchStateKey("no7mks/mdf-115-step-1")
	if got := deriveDeliverySlug("no7mks/mdf-115-step-1"); got != wantKey {
		t.Errorf("deriveDeliverySlug = %q, want %q", got, wantKey)
	}
	if got := inspectDeliveryState("", "feat/a"); got.Exists {
		t.Errorf("expected non-existent delivery state on empty commonDir")
	}

	ws := collectStatusWarnings(gitprobe.BaseUnborn, "v4", true)
	if len(ws) != 2 {
		t.Errorf("expected 2 warnings for unborn+corrupted, got %v", ws)
	}
	if len(collectStatusWarnings(gitprobe.BaseTargetMissing, "v4", false)) != 1 {
		t.Errorf("expected 1 warning for BaseTargetMissing")
	}
	if len(collectStatusWarnings(gitprobe.BaseDisjoint, "v4", false)) != 1 {
		t.Errorf("expected 1 warning for BaseDisjoint")
	}

	prefs := mapAgentPrefs([]config.AgentPref{{Harness: "codex", Model: "gpt-5", Effort: "high"}})
	if len(prefs) != 1 || prefs[0].Model != "gpt-5" {
		t.Errorf("mapAgentPrefs = %+v", prefs)
	}
	if mapAgentPrefs(nil) != nil {
		t.Errorf("expected nil for empty prefs")
	}
	hintFact := buildStatusHint(config.UserConfig{}, scope.CandidateScope{
		CodeReview: scope.CodeReviewScope{EmptyScope: true},
		Fact:       scope.FactScope{EmptyScope: false, ChangedFactDocs: []string{"docs/system/overview.md"}},
	})
	if hintFact == nil || hintFact.Role != "fact_audit" {
		t.Errorf("expected fact_audit hint, got %+v", hintFact)
	}
	hintFactRulesOnly := buildStatusHint(config.UserConfig{}, scope.CandidateScope{
		CodeReview: scope.CodeReviewScope{EmptyScope: true},
		Fact:       scope.FactScope{EmptyScope: false, ChangedReviewRules: []string{"docs/review/rules.md"}},
	})
	if hintFactRulesOnly == nil || hintFactRulesOnly.Role != "fact_audit" || len(hintFactRulesOnly.Scope) != 1 || hintFactRulesOnly.Scope[0] != "docs/review/rules.md" {
		t.Errorf("S4: expected non-empty fact_audit hint scope when only review_rules changed, got %+v", hintFactRulesOnly)
	}
	if hintNil := buildStatusHint(config.UserConfig{}, scope.CandidateScope{
		CodeReview: scope.CodeReviewScope{EmptyScope: true},
		Fact:       scope.FactScope{EmptyScope: true},
	}); hintNil != nil {
		t.Errorf("expected nil hint when both scopes empty, got %+v", hintNil)
	}
	if ds := inspectDeliveryState("/tmp", ""); ds.Exists || ds.Slug != "" {
		t.Errorf("expected empty delivery state for empty branch, got %+v", ds)
	}
	testutil.AssertErrCode(t, runStatus(&Context{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, []string{"--bogus"}), errcode.ErrInvalidUsage)
}

func TestRunStatusInProcessFullPaths(t *testing.T) {
	userDir := isolateUserConfig(t)
	if err := os.WriteFile(filepath.Join(userDir, "config.yaml"), []byte("stages:\n  code_review:\n    - harness: codex\n      model: gpt-5\n      effort: high\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	repo := testutil.InitTempGitRepo(t)
	runGitStatusTest(t, repo, "branch", "-M", "v4")
	if err := os.MkdirAll(filepath.Join(repo, ".mdf"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".mdf", "config.yaml"), []byte("trunk: v4\nmerge_mode: pr\nsource_roots: [pkg]\nfact_roots: [docs/system]\nmodules:\n  core:\n    path: pkg/core\n    docs: [docs/system/overview.md]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitStatusTest(t, repo, "add", ".")
	runGitStatusTest(t, repo, "commit", "-m", "add config")
	runGitStatusTest(t, repo, "checkout", "-b", "feat/status-check")
	if err := os.MkdirAll(filepath.Join(repo, "pkg", "core"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pkg", "core", "a.go"), []byte("package core\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	before := testutil.SnapshotDir(t, repo)
	var stdout, stderr bytes.Buffer
	ctx := &Context{Stdout: &stdout, Stderr: &stderr, WorkDir: repo, Registry: defaultRegistry}
	if err := runStatus(ctx, nil); err != nil {
		t.Fatalf("runStatus failed: %v", err)
	}
	testutil.AssertRepoUnchanged(t, repo, before)

	var env struct {
		SchemaVersion string           `json:"schema_version"`
		Command       string           `json:"command"`
		OK            bool             `json:"ok"`
		Data          statusOutputData `json:"data"`
		DispatchHint  *struct {
			Role   string `json:"role"`
			Agents []struct {
				Harness string `json:"harness"`
				Model   string `json:"model"`
			} `json:"agents"`
		} `json:"dispatch_hint"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal status output: %v\n%s", err, stdout.String())
	}
	if env.SchemaVersion != "mdf.v4" || env.Command != "status" || !env.OK {
		t.Fatalf("unexpected envelope: %+v", env)
	}
	if env.Data.Branch != "feat/status-check" || env.Data.BranchKind != scope.BranchDelivery || env.Data.TargetRef != "v4" {
		t.Fatalf("unexpected status data: %+v", env.Data)
	}
	if env.Data.HeadMatchesWorktree || env.Data.Scope.Worktree.CodeReview.EmptyScope {
		t.Fatalf("expected dirty code review scope, got %+v", env.Data)
	}
	if env.DispatchHint == nil || env.DispatchHint.Role != "code_review" || len(env.DispatchHint.Agents) != 1 {
		t.Fatalf("expected code_review dispatch hint with user agent pref, got %+v", env.DispatchHint)
	}

	// Broken stdout returns ERR_INTERNAL.
	ctxBroken := &Context{Stdout: brokenWriter{err: errors.New("broken pipe")}, Stderr: &stderr, WorkDir: repo, Registry: defaultRegistry}
	testutil.AssertErrCode(t, runStatus(ctxBroken, nil), errcode.ErrInternal)

	// Non-git directory returns ERR_NOT_GIT_REPO.
	nonGit := t.TempDir()
	ctxNonGit := &Context{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, WorkDir: nonGit, Registry: defaultRegistry}
	testutil.AssertErrCode(t, runStatus(ctxNonGit, nil), errcode.ErrNotGitRepo)

	// Invalid config returns ERR_CONFIG_INVALID.
	if err := os.WriteFile(filepath.Join(repo, ".mdf", "config.yaml"), []byte("model: forbidden\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testutil.AssertErrCode(t, runStatus(&Context{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, WorkDir: repo}, nil), errcode.ErrConfigInvalid)

	// Default WorkDir (os.Getwd()) succeeds inside this repo.
	var selfOut bytes.Buffer
	if err := runStatus(&Context{Stdout: &selfOut, Stderr: &bytes.Buffer{}, Registry: defaultRegistry}, nil); err != nil {
		t.Fatalf("runStatus on current repo failed: %v", err)
	}
}

func TestRunStatusHeadConfigDivergedFromWorktree(t *testing.T) {
	// B2 regression: .mdf/config.yaml modified in H, reverted to B in W -> Head.Verify MUST NOT be wiped by W.
	isolateUserConfig(t)
	repo := testutil.InitTempGitRepo(t)
	runGitStatusTest(t, repo, "branch", "-M", "v4")

	baseCfg := "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"echo v1\"\n"
	headCfg := "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"echo v2\"\n"
	if err := os.MkdirAll(filepath.Join(repo, ".mdf"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "pkg", "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".mdf", "config.yaml"), []byte(baseCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pkg", "a", "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitStatusTest(t, repo, "add", ".")
	runGitStatusTest(t, repo, "commit", "-m", "base")

	runGitStatusTest(t, repo, "checkout", "-b", "feat/cfg-revert")
	if err := os.WriteFile(filepath.Join(repo, ".mdf", "config.yaml"), []byte(headCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitStatusTest(t, repo, "add", ".")
	runGitStatusTest(t, repo, "commit", "-m", "change module a test_cmd")
	// Revert W back to B without committing.
	if err := os.WriteFile(filepath.Join(repo, ".mdf", "config.yaml"), []byte(baseCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if err := runStatus(&Context{Stdout: &stdout, Stderr: &stderr, WorkDir: repo, Registry: defaultRegistry}, nil); err != nil {
		t.Fatalf("runStatus failed: %v", err)
	}
	var env struct {
		Data statusOutputData `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, stdout.String())
	}
	if !env.Data.Scope.Worktree.Verify.EmptyScope {
		t.Errorf("expected Worktree.Verify.EmptyScope=true (W reverted to B), got %+v", env.Data.Scope.Worktree.Verify)
	}
	if env.Data.Scope.Head.Verify.EmptyScope || len(env.Data.Scope.Head.Verify.DirectModules) != 1 || env.Data.Scope.Head.Verify.DirectModules[0] != "a" {
		t.Errorf("expected Head.Verify.DirectModules=[a], got %+v", env.Data.Scope.Head.Verify)
	}
}
