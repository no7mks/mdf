package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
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
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/forge/feishu"
	"github.com/no7mks/mdf/internal/forge/github"
	"github.com/no7mks/mdf/internal/forge/gitlab"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/store"
	"github.com/no7mks/mdf/internal/testutil"
	"github.com/no7mks/mdf/internal/worktree"
)

func prPreflightRunGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func prPreflightWriteFile(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func prPreflightRunMDF(t *testing.T, bin, dir, isoCfg, envPath string, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	env := append(os.Environ(),
		"MDF_CONFIG_HOME="+isoCfg,
		"XDG_CONFIG_HOME="+isoCfg,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
	)
	if envPath != "" {
		env = append(env, "PATH="+envPath)
	}
	cmd.Env = env
	var outB, errB strings.Builder
	cmd.Stdout = &outB
	cmd.Stderr = &errB
	err := cmd.Run()
	rc := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			rc = ee.ExitCode()
		} else {
			t.Fatalf("exec %v failed: %v", args, err)
		}
	}
	return outB.String(), errB.String(), rc
}

func prPreflightCloseGates(t *testing.T, bin, dir, isoCfg string) {
	t.Helper()
	mustRun := func(args ...string) string {
		out, stderr, rc := prPreflightRunMDF(t, bin, dir, isoCfg, "", args...)
		if rc != 0 {
			t.Fatalf("mdf %v failed rc=%d stderr=%q stdout=%q", args, rc, stderr, out)
		}
		return out
	}
	mustRun("verify")
	crOut := mustRun("cr")
	var env struct {
		Data struct {
			CodeDigest string `json:"code_digest"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(crOut), &env); err != nil || env.Data.CodeDigest == "" {
		t.Fatalf("cr parse failed: %s", crOut)
	}
	recPath := filepath.Join(t.TempDir(), "rec.json")
	prPreflightWriteFile(t, filepath.Dir(recPath), filepath.Base(recPath), `{"code_digest":"`+env.Data.CodeDigest+`","findings":[]}`)
	mustRun("cr", "--record", recPath)
	mustRun("fa", "--record-clean")
}

func prPreflightInitCompactRepo(t *testing.T, extraConfigYAML string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	isoCfg := t.TempDir()
	prPreflightRunGit(t, dir, "init", "-b", "v4")
	prPreflightRunGit(t, dir, "config", "--local", "user.name", "Test")
	prPreflightRunGit(t, dir, "config", "--local", "user.email", "test@example.com")
	prPreflightRunGit(t, dir, "config", "--local", "commit.gpgsign", "false")
	prPreflightWriteFile(t, dir, ".mdf/config.yaml",
		"trunk: v4\nmerge_mode: pr\n"+extraConfigYAML+"source_roots:\n  - pkg\nfact_roots:\n  - docs/system\n"+
			"modules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n    docs:\n      - docs/system/a.md\n")
	prPreflightWriteFile(t, dir, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
	prPreflightWriteFile(t, dir, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
	prPreflightRunGit(t, dir, "add", ".")
	prPreflightRunGit(t, dir, "commit", "-m", "base")

	prPreflightRunGit(t, dir, "checkout", "-b", "feat/g2-preflight")
	prPreflightWriteFile(t, dir, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
	prPreflightWriteFile(t, dir, "changes/unreleased/feat-g2-preflight.md", "---\ncategory: Added\nsummary: g2 preflight\n---\n\n- g2 preflight\n")
	prPreflightRunGit(t, dir, "add", ".")
	prPreflightRunGit(t, dir, "commit", "-m", "feat: g2 preflight")
	return dir, isoCfg
}

func prPreflightBuildCompactReadyRepo(t *testing.T, bin string) (string, string) {
	t.Helper()
	dir, isoCfg := prPreflightInitCompactRepo(t, "")
	prPreflightCloseGates(t, bin, dir, isoCfg)
	return dir, isoCfg
}

func assertPRDryRunJSON(t *testing.T, raw, wantBranch, wantTarget string) {
	t.Helper()
	var env struct {
		OK      bool            `json:"ok"`
		Command string          `json:"command"`
		Data    prCommandOutput `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		t.Fatalf("parse pr --dry-run JSON failed: %v\nraw=%s", err, raw)
	}
	if !env.OK || env.Command != "pr" {
		t.Fatalf("unexpected envelope: ok=%v command=%q", env.OK, env.Command)
	}
	if env.Data.Status != "dry_run" || !env.Data.DryRun || !env.Data.FetchSkipped {
		t.Fatalf("unexpected dry_run fields: %+v", env.Data)
	}
	if env.Data.Branch != wantBranch || env.Data.TargetRef != wantTarget || !forge.IsValidSHA40(env.Data.HeadOID) {
		t.Fatalf("unexpected branch/target/head: %+v", env.Data)
	}
}

func TestPRPreflight_NoOriginCallCountDryRunAnd103Recovery(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)
	dir, isoCfg := prPreflightBuildCompactReadyRepo(t, bin)

	counter := testutil.NewGitCallCounter(t)
	snap := testutil.SnapshotDir(t, dir)
	_ = counter.ReadAndReset()

	out, stderr, rc := prPreflightRunMDF(t, bin, dir, isoCfg, counter.EnvPath(), "pr", "--dry-run")
	calls := counter.ReadAndReset()
	if rc != 0 || stderr != "" {
		t.Fatalf("pr --dry-run failed rc=%d stderr=%q stdout=%q", rc, stderr, out)
	}
	testutil.AssertRepoUnchanged(t, dir, snap)
	assertPRDryRunJSON(t, out, "feat/g2-preflight", "v4")

	// Exact 7 git calls: single remote.origin.url lookup, no rev-parse v4^{commit} when support/* is empty.
	if len(calls) != 7 {
		t.Fatalf("expected 7 git calls on no-origin pr --dry-run, got %d: %v", len(calls), calls)
	}
	originCount := 0
	for _, c := range calls {
		if strings.Contains(c, "remote.origin.url") {
			originCount++
		}
		if strings.Contains(c, "rev-parse --verify --quiet v4^{commit}") {
			t.Fatalf("unexpected rev-parse v4^{commit} when support/* is empty: %v", calls)
		}
	}
	if originCount != 1 {
		t.Fatalf("expected exactly 1 remote.origin.url query, got %d (%v)", originCount, calls)
	}

	// #103 paired negative: formal `mdf pr` without origin fails with exact ErrForgeUnavailable and zero writes.
	snapFormal := testutil.SnapshotDir(t, dir)
	outF, stderrF, rcF := prPreflightRunMDF(t, bin, dir, isoCfg, "", "pr")
	testutil.AssertExitErrCode(t, rcF, outF, stderrF, 1, errcode.ErrForgeUnavailable)
	testutil.AssertRepoUnchanged(t, dir, snapFormal)

	// Paired recovery on untouched repo: --dry-run still succeeds cleanly.
	outR, stderrR, rcR := prPreflightRunMDF(t, bin, dir, isoCfg, "", "pr", "--dry-run")
	if rcR != 0 || stderrR != "" {
		t.Fatalf("paired recovery failed rc=%d stderr=%q", rcR, stderrR)
	}
	assertPRDryRunJSON(t, outR, "feat/g2-preflight", "v4")
}

func TestPRPreflight_MissingTrunkEmptySupportExactCodeAnd103Recovery(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)
	dir, isoCfg := prPreflightBuildCompactReadyRepo(t, bin)
	prPreflightRunGit(t, dir, "branch", "-D", "v4")

	snap := testutil.SnapshotDir(t, dir)
	out, stderr, rc := prPreflightRunMDF(t, bin, dir, isoCfg, "", "pr", "--dry-run")
	testutil.AssertExitErrCode(t, rc, out, stderr, 1, errcode.ErrTargetNotFound)
	testutil.AssertRepoUnchanged(t, dir, snap)

	// Paired recovery: recreate v4 at HEAD~1 -> pr --dry-run succeeds.
	prPreflightRunGit(t, dir, "branch", "v4", "HEAD~1")
	outR, stderrR, rcR := prPreflightRunMDF(t, bin, dir, isoCfg, "", "pr", "--dry-run")
	if rcR != 0 || stderrR != "" {
		t.Fatalf("paired recovery failed rc=%d stderr=%q out=%s", rcR, stderrR, outR)
	}
	assertPRDryRunJSON(t, outR, "feat/g2-preflight", "v4")
}

func TestPRPreflight_ShallowRepoErrorAnd103Recovery(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)
	src := t.TempDir()
	prPreflightRunGit(t, src, "init", "-b", "v4")
	prPreflightRunGit(t, src, "config", "--local", "user.name", "Test")
	prPreflightRunGit(t, src, "config", "--local", "user.email", "test@example.com")
	prPreflightRunGit(t, src, "config", "--local", "commit.gpgsign", "false")
	prPreflightWriteFile(t, src, ".mdf/config.yaml",
		"trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\n"+
			"modules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n    docs:\n      - docs/system/a.md\n")
	prPreflightWriteFile(t, src, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
	prPreflightWriteFile(t, src, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
	prPreflightRunGit(t, src, "add", ".")
	prPreflightRunGit(t, src, "commit", "-m", "c1")

	prPreflightRunGit(t, src, "checkout", "-b", "feat/shallow")
	prPreflightWriteFile(t, src, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
	prPreflightWriteFile(t, src, "changes/unreleased/feat-shallow.md", "---\ncategory: Added\nsummary: shallow\n---\n\n- shallow\n")
	prPreflightRunGit(t, src, "add", ".")
	prPreflightRunGit(t, src, "commit", "-m", "c2")
	prPreflightWriteFile(t, src, "pkg/a/a.go", "package a\nfunc F() int { return 3 }\n")
	prPreflightRunGit(t, src, "add", ".")
	prPreflightRunGit(t, src, "commit", "-m", "c3")

	shallow := filepath.Join(t.TempDir(), "shallow")
	prPreflightRunGit(t, filepath.Dir(shallow), "clone", "--depth=1", "--no-single-branch", "file://"+src, shallow)
	prPreflightRunGit(t, shallow, "checkout", "feat/shallow")
	prPreflightRunGit(t, shallow, "remote", "remove", "origin")

	isoCfg := t.TempDir()
	snap := testutil.SnapshotDir(t, shallow)
	out, stderr, rc := prPreflightRunMDF(t, bin, shallow, isoCfg, "", "pr", "--dry-run")
	testutil.AssertExitErrCode(t, rc, out, stderr, 1, errcode.ErrShallowHistory)
	testutil.AssertRepoUnchanged(t, shallow, snap)

	// Paired recovery: unshallow from local synthetic file:// source, remove origin, close gates -> succeeds.
	prPreflightRunGit(t, shallow, "remote", "add", "local-src", "file://"+src)
	prPreflightRunGit(t, shallow, "fetch", "--unshallow", "local-src")
	prPreflightRunGit(t, shallow, "branch", "-f", "v4", "local-src/v4")
	prPreflightRunGit(t, shallow, "remote", "remove", "local-src")
	prPreflightCloseGates(t, bin, shallow, isoCfg)
	outR, stderrR, rcR := prPreflightRunMDF(t, bin, shallow, isoCfg, "", "pr", "--dry-run")
	if rcR != 0 || stderrR != "" {
		t.Fatalf("shallow paired recovery failed rc=%d stderr=%q out=%s", rcR, stderrR, outR)
	}
	assertPRDryRunJSON(t, outR, "feat/shallow", "v4")
}

func TestPRPreflight_MergeConflictAnd103Recovery(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)
	dir, isoCfg := prPreflightBuildCompactReadyRepo(t, bin)
	prPreflightRunGit(t, dir, "checkout", "v4")
	prPreflightWriteFile(t, dir, "pkg/a/a.go", "package a\nfunc F() int { return 999 }\n")
	prPreflightRunGit(t, dir, "add", "pkg/a/a.go")
	prPreflightRunGit(t, dir, "commit", "-m", "v4 conflict")
	prPreflightRunGit(t, dir, "checkout", "feat/g2-preflight")
	c := exec.Command("git", "merge", "v4")
	c.Dir = dir
	_ = c.Run()

	snap := testutil.SnapshotDir(t, dir)
	out, stderr, rc := prPreflightRunMDF(t, bin, dir, isoCfg, "", "pr", "--dry-run")
	testutil.AssertExitErrCode(t, rc, out, stderr, 1, errcode.ErrMergeConflict)
	testutil.AssertRepoUnchanged(t, dir, snap)

	// Paired recovery: abort merge and restore v4 -> pr --dry-run succeeds.
	prPreflightRunGit(t, dir, "merge", "--abort")
	prPreflightRunGit(t, dir, "branch", "-f", "v4", "v4~1")
	outR, stderrR, rcR := prPreflightRunMDF(t, bin, dir, isoCfg, "", "pr", "--dry-run")
	if rcR != 0 || stderrR != "" {
		t.Fatalf("merge conflict paired recovery failed rc=%d stderr=%q out=%s", rcR, stderrR, outR)
	}
	assertPRDryRunJSON(t, outR, "feat/g2-preflight", "v4")
}

func TestPRPreflight_SupportBackflowCacheDeletedErrorPriorityAnd103Recovery(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)
	dir, isoCfg := prPreflightInitCompactRepo(t, "")
	prPreflightRunGit(t, dir, "checkout", "v4")
	prPreflightRunGit(t, dir, "checkout", "-b", "support/1.0")
	prPreflightWriteFile(t, dir, "pkg/a/hotfix.go", "package a\nfunc Hotfix() int { return 7 }\n")
	prPreflightRunGit(t, dir, "add", "pkg/a/hotfix.go")
	prPreflightRunGit(t, dir, "commit", "-m", "fix: support 1.0 commit")
	prPreflightRunGit(t, dir, "checkout", "-b", "fix/backflow-test")
	prPreflightWriteFile(t, dir, "pkg/a/hotfix.go", "package a\nfunc Hotfix() int { return 8 }\n")
	prPreflightRunGit(t, dir, "add", "pkg/a/hotfix.go")
	prPreflightRunGit(t, dir, "commit", "-m", "fix: backflow commit")
	_ = os.RemoveAll(filepath.Join(dir, ".git", "mdf"))

	// Invalid 3-segment subgroup `--repo a/b/c` would trigger ErrInvalidUsage,
	// but support backflow guard MUST still win with ErrDeliveryBlocked (exit 1).
	counter := testutil.NewGitCallCounter(t)
	snap := testutil.SnapshotDir(t, dir)
	_ = counter.ReadAndReset()

	out, stderr, rc := prPreflightRunMDF(t, bin, dir, isoCfg, counter.EnvPath(), "pr", "--dry-run", "--repo", "a/b/c")
	calls := counter.ReadAndReset()
	testutil.AssertExitErrCode(t, rc, out, stderr, 1, errcode.ErrDeliveryBlocked)
	testutil.AssertRepoUnchanged(t, dir, snap)

	sawRevParse := false
	for _, c := range calls {
		if strings.Contains(c, "rev-parse --verify --quiet v4^{commit}") {
			sawRevParse = true
		}
	}
	if !sawRevParse {
		t.Fatalf("expected rev-parse v4^{commit} when support/1.0 exists, calls=%v", calls)
	}

	// Paired recovery: trunk-based branch feat/g2-preflight carries no support/1.0 commits -> succeeds.
	prPreflightRunGit(t, dir, "checkout", "feat/g2-preflight")
	prPreflightCloseGates(t, bin, dir, isoCfg)
	outR, stderrR, rcR := prPreflightRunMDF(t, bin, dir, isoCfg, "", "pr", "--dry-run")
	if rcR != 0 || stderrR != "" {
		t.Fatalf("paired recovery on trunk branch failed rc=%d stderr=%q out=%s", rcR, stderrR, outR)
	}
	assertPRDryRunJSON(t, outR, "feat/g2-preflight", "v4")
}

// spyPRPreflightExecRunner fails immediately if any external exec is invoked when guard fails.
type spyPRPreflightExecRunner struct {
	calls atomic.Int64
}

func (s *spyPRPreflightExecRunner) Run(_ context.Context, _ string, _ []string, _ []byte, _ string, _ ...string) (forge.ExecResult, error) {
	s.calls.Add(1)
	return forge.ExecResult{}, errcode.New(errcode.ErrInternal, "unexpected external exec during blocked preflight")
}

// spyPRPreflightClient fails immediately if any forge API method is invoked when guard fails.
type spyPRPreflightClient struct {
	apiCalls atomic.Int64
}

func (s *spyPRPreflightClient) ResolvePR(context.Context, string, int) (forge.PullRequest, error) {
	s.apiCalls.Add(1)
	return forge.PullRequest{}, errcode.New(errcode.ErrInternal, "unexpected ResolvePR")
}
func (s *spyPRPreflightClient) FetchSnapshot(context.Context, int, forge.SnapshotOptions) (forge.PRSnapshot, error) {
	s.apiCalls.Add(1)
	return forge.PRSnapshot{}, errcode.New(errcode.ErrInternal, "unexpected FetchSnapshot")
}
func (s *spyPRPreflightClient) CreatePR(context.Context, forge.CreatePRInput) (forge.PullRequest, error) {
	s.apiCalls.Add(1)
	return forge.PullRequest{}, errcode.New(errcode.ErrInternal, "unexpected CreatePR")
}
func (s *spyPRPreflightClient) UpdatePR(context.Context, int, forge.UpdatePRInput) (forge.PullRequest, error) {
	s.apiCalls.Add(1)
	return forge.PullRequest{}, errcode.New(errcode.ErrInternal, "unexpected UpdatePR")
}
func (s *spyPRPreflightClient) MergePR(context.Context, int, forge.MergePROptions) (forge.MergePRResult, error) {
	s.apiCalls.Add(1)
	return forge.MergePRResult{}, errcode.New(errcode.ErrInternal, "unexpected MergePR")
}

// spyPRPreflightFullClient implements both PRClient and WorkItemClient.
type spyPRPreflightFullClient struct {
	spyPRPreflightClient
}

func (s *spyPRPreflightFullClient) GetWorkItem(context.Context, string) (forge.WorkItem, error) {
	return forge.WorkItem{}, nil
}
func (s *spyPRPreflightFullClient) ListWorkItems(context.Context, forge.ListWorkItemsOptions) (forge.ListWorkItemsResult, error) {
	return forge.ListWorkItemsResult{}, nil
}
func (s *spyPRPreflightFullClient) CreateWorkItem(context.Context, forge.CreateWorkItemInput) (forge.WorkItem, error) {
	return forge.WorkItem{}, nil
}
func (s *spyPRPreflightFullClient) UpdateWorkItem(context.Context, string, forge.UpdateWorkItemInput) (forge.WorkItem, error) {
	return forge.WorkItem{}, nil
}
func (s *spyPRPreflightFullClient) CloseWorkItem(context.Context, string, forge.CloseWorkItemInput) (forge.WorkItem, error) {
	return forge.WorkItem{}, nil
}
func (s *spyPRPreflightFullClient) AddWorkItemComment(context.Context, string, string) error {
	return nil
}
func (s *spyPRPreflightFullClient) ListOpenPRsReferencing(context.Context, string, int) (forge.ReferencingPRsResult, error) {
	return forge.ReferencingPRsResult{}, nil
}
func (s *spyPRPreflightFullClient) FormatWorkItemRef(id string) string         { return id }
func (s *spyPRPreflightFullClient) HasAutoCloseKeyword(string, string) bool    { return false }
func (s *spyPRPreflightFullClient) ExtractReferencedWorkItems(string) []string { return nil }

// delayedTrackingGitRunner wraps ExecGitRunner with thread-safe call tracking and
// optional delay on `for-each-ref` to verify goroutine reclamation and error priority.
type delayedTrackingGitRunner struct {
	base           gitprobe.ExecGitRunner
	forEachDelay   time.Duration
	forEachDone    atomic.Bool
	mu             sync.Mutex
	recordedArgStr []string
}

func (r *delayedTrackingGitRunner) Run(dir string, stdin []byte, args ...string) (gitprobe.GitResult, error) {
	joined := strings.Join(args, " ")
	r.mu.Lock()
	r.recordedArgStr = append(r.recordedArgStr, joined)
	r.mu.Unlock()
	if strings.Contains(joined, "for-each-ref") && r.forEachDelay > 0 {
		time.Sleep(r.forEachDelay)
		res, err := r.base.Run(dir, stdin, args...)
		r.forEachDone.Store(true)
		return res, err
	}
	return r.base.Run(dir, stdin, args...)
}

func (r *delayedTrackingGitRunner) RunStream(dir string, args []string, parse func(io.Reader) error) (int, []byte, error) {
	r.mu.Lock()
	r.recordedArgStr = append(r.recordedArgStr, strings.Join(args, " "))
	r.mu.Unlock()
	return r.base.RunStream(dir, args, parse)
}

func (r *delayedTrackingGitRunner) snapshotCalls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.recordedArgStr))
	copy(out, r.recordedArgStr)
	return out
}

func TestPRPreflight_InProcGuardNoExternalOpsReclamationAndNonSupportRef(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)
	dir, _ := prPreflightBuildCompactReadyRepo(t, bin)

	// 1) Non-maintenance support/notes ref must NOT trigger rev-parse v4^{commit}, and dry-run succeeds.
	prPreflightRunGit(t, dir, "branch", "support/notes", "v4")
	track1 := &delayedTrackingGitRunner{}
	var out1, err1 bytes.Buffer
	cmd1 := newPRCommand(prWatchDeps{Git: track1, Runner: forge.OSExecRunner{}})
	if err := cmd1.Run(&Context{Stdout: &out1, Stderr: &err1, WorkDir: dir}, []string{"--dry-run"}); err != nil {
		t.Fatalf("dry-run with non-maintenance support/notes failed: %v", err)
	}
	assertPRDryRunJSON(t, out1.String(), "feat/g2-preflight", "v4")
	for _, c := range track1.snapshotCalls() {
		if strings.Contains(c, "rev-parse --verify --quiet v4^{commit}") {
			t.Fatalf("non-maintenance support/notes must not trigger rev-parse v4^{commit}: %v", track1.snapshotCalls())
		}
	}
	prPreflightRunGit(t, dir, "branch", "-D", "support/notes")

	// 2) Slow guardSupportBackflowGit returns nil while resolveDeliveryClients fails fast with ErrInvalidUsage:
	// goroutine MUST be completely reclaimed before runPRSubmit returns, with zero external exec calls.
	spyExec2 := &spyPRPreflightExecRunner{}
	track2 := &delayedTrackingGitRunner{forEachDelay: 25 * time.Millisecond}
	var out2, err2 bytes.Buffer
	cmd2 := newPRCommand(prWatchDeps{Git: track2, Runner: spyExec2})
	err := cmd2.Run(&Context{Stdout: &out2, Stderr: &err2, WorkDir: dir}, []string{"--dry-run", "--repo", "a/b/c"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	if !track2.forEachDone.Load() {
		t.Fatalf("expected concurrent guardSupportBackflowGit goroutine to be reclaimed before return")
	}
	if spyExec2.calls.Load() != 0 || out2.Len() != 0 {
		t.Fatalf("expected 0 external exec calls and empty stdout, got calls=%d out=%q", spyExec2.calls.Load(), out2.String())
	}

	// 3) Cache-deleted support/1.0 backflow with slow guard + fast ErrInvalidUsage + spy client/exec:
	// goroutine reclaimed, ErrDeliveryBlocked strictly wins over ErrInvalidUsage, ZERO external ops triggered.
	prPreflightRunGit(t, dir, "checkout", "v4")
	prPreflightRunGit(t, dir, "checkout", "-b", "support/1.0")
	prPreflightWriteFile(t, dir, "pkg/a/hotfix.go", "package a\nfunc Hotfix() int { return 7 }\n")
	prPreflightRunGit(t, dir, "add", "pkg/a/hotfix.go")
	prPreflightRunGit(t, dir, "commit", "-m", "fix: support 1.0")
	prPreflightRunGit(t, dir, "checkout", "-b", "fix/backflow-inproc")
	prPreflightWriteFile(t, dir, "pkg/a/hotfix.go", "package a\nfunc Hotfix() int { return 8 }\n")
	prPreflightRunGit(t, dir, "add", "pkg/a/hotfix.go")
	prPreflightRunGit(t, dir, "commit", "-m", "fix: backflow inproc")
	_ = os.RemoveAll(filepath.Join(dir, ".git", "mdf"))

	spyExec3 := &spyPRPreflightExecRunner{}
	spyCli3 := &spyPRPreflightClient{}
	track3 := &delayedTrackingGitRunner{forEachDelay: 25 * time.Millisecond}
	var out3, err3 bytes.Buffer
	cmd3 := newPRCommand(prWatchDeps{Git: track3, Runner: spyExec3, Client: spyCli3})
	snap3 := testutil.SnapshotDir(t, dir)
	err = cmd3.Run(&Context{Stdout: &out3, Stderr: &err3, WorkDir: dir}, []string{"--dry-run", "--repo", "a/b/c"})
	testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
	testutil.AssertRepoUnchanged(t, dir, snap3)
	if !track3.forEachDone.Load() {
		t.Fatalf("expected backflow goroutine to be reclaimed before return")
	}
	if spyExec3.calls.Load() != 0 || spyCli3.apiCalls.Load() != 0 || out3.Len() != 0 {
		t.Fatalf("guard failure must trigger zero external ops: exec=%d api=%d out=%q", spyExec3.calls.Load(), spyCli3.apiCalls.Load(), out3.String())
	}

	// 4) Meta-based support/* guard failure short-circuits BEFORE any for-each-ref, origin lookup, or external op.
	slug := deriveDeliverySlug("fix/backflow-inproc")
	st, err := store.Open(filepath.Join(dir, ".git"), slug)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateSection("worktree", func(json.RawMessage, bool) (json.RawMessage, error) {
		return json.Marshal(worktree.DeliveryMeta{
			Branch:    "fix/backflow-inproc",
			Slug:      slug,
			TargetRef: "support/1.0",
		})
	}); err != nil {
		t.Fatal(err)
	}
	spyExec4 := &spyPRPreflightExecRunner{}
	spyCli4 := &spyPRPreflightClient{}
	track4 := &delayedTrackingGitRunner{}
	var out4, err4 bytes.Buffer
	cmd4 := newPRCommand(prWatchDeps{Git: track4, Runner: spyExec4, Client: spyCli4})
	snap4 := testutil.SnapshotDir(t, dir)
	err = cmd4.Run(&Context{Stdout: &out4, Stderr: &err4, WorkDir: dir}, []string{"--dry-run", "--base", "v4"})
	testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
	testutil.AssertRepoUnchanged(t, dir, snap4)
	if spyExec4.calls.Load() != 0 || spyCli4.apiCalls.Load() != 0 || out4.Len() != 0 {
		t.Fatalf("meta guard failure must trigger zero external ops: exec=%d api=%d out=%q", spyExec4.calls.Load(), spyCli4.apiCalls.Load(), out4.String())
	}
	for _, c := range track4.snapshotCalls() {
		if strings.Contains(c, "for-each-ref") || strings.Contains(c, "remote.origin.url") {
			t.Fatalf("meta guard failure must skip both for-each-ref and remote.origin.url: %v", track4.snapshotCalls())
		}
	}
}

func TestPRPreflight_ResolveDeliveryClientsExternalConfigFeishuAndMocks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	prPreflightRunGit(t, dir, "init", "-b", "v4")
	prPreflightRunGit(t, dir, "config", "--local", "user.name", "Test")
	prPreflightRunGit(t, dir, "config", "--local", "user.email", "test@example.com")
	prPreflightWriteFile(t, dir, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\n")

	execR := forge.OSExecRunner{}
	feishuURI := "https://acme.feishu.cn/wiki/spc_synth"

	// 1) No origin, no Feishu -> single remote.origin.url call, ErrForgeUnavailable, nil wiClient.
	tr1 := &delayedTrackingGitRunner{}
	c1, err1, wi1 := resolveDeliveryClients(prWatchDeps{}, tr1, execR, dir, dir, "", forge.RepoRef{}, "")
	if c1 != nil || wi1 != nil {
		t.Fatalf("expected nil clients without origin, got (%v, %v)", c1, wi1)
	}
	testutil.AssertErrCode(t, err1, errcode.ErrForgeUnavailable)
	if len(tr1.snapshotCalls()) != 1 {
		t.Fatalf("expected strictly 1 git call, got %v", tr1.snapshotCalls())
	}

	// 2) External .git/config mutation -> GitHub origin immediately observed (zero cross-request cache).
	prPreflightRunGit(t, dir, "remote", "add", "origin", "https://github.com/acme/demo.git")
	c2, err2, wi2 := resolveDeliveryClients(prWatchDeps{}, gitprobe.ExecGitRunner{}, execR, dir, dir, "", forge.RepoRef{}, "")
	if err2 != nil {
		t.Fatalf("unexpected err after adding GitHub origin: %v", err2)
	}
	if _, ok := c2.(*github.Client); !ok {
		t.Fatalf("expected *github.Client, got %T", c2)
	}
	if _, ok := wi2.(*github.Client); !ok {
		t.Fatalf("expected *github.Client wiClient, got %T", wi2)
	}

	// 3) GitHub origin + Feishu URI -> prClient is GitHub, wiClient is Feishu (when explicitSlug == "").
	c2f, err2f, wi2f := resolveDeliveryClients(prWatchDeps{}, gitprobe.ExecGitRunner{}, execR, dir, dir, "", forge.RepoRef{}, feishuURI)
	if err2f != nil {
		t.Fatalf("unexpected err with GitHub + Feishu: %v", err2f)
	}
	if _, ok := c2f.(*github.Client); !ok {
		t.Fatalf("expected *github.Client, got %T", c2f)
	}
	if fc, ok := wi2f.(*feishu.Client); !ok || fc.SpaceURI != feishuURI {
		t.Fatalf("expected *feishu.Client(%s), got %#v", feishuURI, wi2f)
	}

	// 4) Explicit --repo overrides Feishu for wiClient.
	explicitRef, err := forge.ParseRepoArg("acme/other")
	if err != nil {
		t.Fatal(err)
	}
	cExp, errExp, wiExp := resolveDeliveryClients(prWatchDeps{}, gitprobe.ExecGitRunner{}, execR, dir, dir, "acme/other", explicitRef, feishuURI)
	if errExp != nil {
		t.Fatalf("unexpected explicit --repo err: %v", errExp)
	}
	if _, ok := cExp.(*github.Client); !ok {
		t.Fatalf("expected *github.Client for explicit --repo, got %T", cExp)
	}
	if _, ok := wiExp.(*github.Client); !ok {
		t.Fatalf("expected *github.Client wiClient for explicit --repo, got %T", wiExp)
	}

	// 5) Invalid explicit subgroup --repo without GitLab origin -> ErrInvalidUsage, nil clients.
	badRef, err := forge.ParseRepoArg("a/b/c")
	if err != nil {
		t.Fatal(err)
	}
	cBad, errBad, wiBad := resolveDeliveryClients(prWatchDeps{}, gitprobe.ExecGitRunner{}, execR, dir, dir, "a/b/c", badRef, "")
	if cBad != nil || wiBad != nil {
		t.Fatalf("expected nil clients on invalid explicit --repo, got (%v, %v)", cBad, wiBad)
	}
	testutil.AssertErrCode(t, errBad, errcode.ErrInvalidUsage)

	// 6) External .git/config mutation -> switch to GitLab origin immediately observed.
	prPreflightRunGit(t, dir, "remote", "set-url", "origin", "https://gitlab.example.com/grp/sub/demo.git")
	c3, err3, wi3 := resolveDeliveryClients(prWatchDeps{}, gitprobe.ExecGitRunner{}, execR, dir, dir, "", forge.RepoRef{}, "")
	if err3 != nil {
		t.Fatalf("unexpected err after switching to GitLab origin: %v", err3)
	}
	if _, ok := c3.(*gitlab.Client); !ok {
		t.Fatalf("expected *gitlab.Client, got %T", c3)
	}
	if _, ok := wi3.(*gitlab.Client); !ok {
		t.Fatalf("expected *gitlab.Client wiClient, got %T", wi3)
	}

	// 7) Remove origin + Feishu URI -> prClient=nil (ErrForgeUnavailable), wiClient=*feishu.Client.
	prPreflightRunGit(t, dir, "remote", "remove", "origin")
	c4, err4, wi4 := resolveDeliveryClients(prWatchDeps{}, gitprobe.ExecGitRunner{}, execR, dir, dir, "", forge.RepoRef{}, feishuURI)
	if c4 != nil {
		t.Fatalf("expected nil prClient without origin, got %T", c4)
	}
	testutil.AssertErrCode(t, err4, errcode.ErrForgeUnavailable)
	if fc, ok := wi4.(*feishu.Client); !ok || fc.SpaceURI != feishuURI {
		t.Fatalf("expected *feishu.Client(%s), got %#v", feishuURI, wi4)
	}

	// 8) Git runner error propagates ErrForgeUnavailable while Feishu still resolves if configured.
	failGit := cliFailingGitRunner{err: errcode.New(errcode.ErrInternal, "git failed")}
	cFail, errFail, wiFail := resolveDeliveryClients(prWatchDeps{}, failGit, execR, dir, dir, "", forge.RepoRef{}, "")
	if cFail != nil || wiFail != nil {
		t.Fatalf("expected nil clients on git error, got (%v, %v)", cFail, wiFail)
	}
	testutil.AssertErrCode(t, errFail, errcode.ErrForgeUnavailable)

	// 9) Injected deps.Client cases:
	// 9a) Mock implementing WorkItemClient is preserved directly (even when Feishu is set).
	fullMock := &spyPRPreflightFullClient{}
	cm1, em1, wim1 := resolveDeliveryClients(prWatchDeps{Client: fullMock}, gitprobe.ExecGitRunner{}, execR, dir, dir, "", forge.RepoRef{}, feishuURI)
	if em1 != nil || cm1 != fullMock || wim1 != fullMock {
		t.Fatalf("expected injected full mock preserved, got (%v, %v, %v)", cm1, em1, wim1)
	}

	// 9b) Injected *github.Client respects Feishu when explicitSlug == "", else itself.
	ghInjected := &github.Client{Repo: forge.RepoRef{Host: "github.com", Owner: "acme", Name: "demo"}, Runner: execR, WorkDir: dir}
	cm2, em2, wim2 := resolveDeliveryClients(prWatchDeps{Client: ghInjected}, gitprobe.ExecGitRunner{}, execR, dir, dir, "", forge.RepoRef{}, feishuURI)
	if em2 != nil || cm2 != ghInjected {
		t.Fatalf("unexpected injected gh result: (%v, %v)", cm2, em2)
	}
	if _, ok := wim2.(*feishu.Client); !ok {
		t.Fatalf("expected Feishu wiClient for injected *github.Client, got %T", wim2)
	}
	_, _, wim2b := resolveDeliveryClients(prWatchDeps{Client: ghInjected}, gitprobe.ExecGitRunner{}, execR, dir, dir, "", forge.RepoRef{}, "")
	if wim2b != ghInjected {
		t.Fatalf("expected injected *github.Client as wiClient without Feishu, got %T", wim2b)
	}

	// 9c) Injected PR-only mock (not implementing WorkItemClient): Feishu -> explicit --repo -> origin -> nil.
	prOnlyMock := &spyPRPreflightClient{}
	_, _, wim3a := resolveDeliveryClients(prWatchDeps{Client: prOnlyMock}, gitprobe.ExecGitRunner{}, execR, dir, dir, "", forge.RepoRef{}, feishuURI)
	if _, ok := wim3a.(*feishu.Client); !ok {
		t.Fatalf("expected *feishu.Client for PR-only mock with Feishu, got %T", wim3a)
	}
	_, _, wim3b := resolveDeliveryClients(prWatchDeps{Client: prOnlyMock}, gitprobe.ExecGitRunner{}, execR, dir, dir, "acme/other", explicitRef, "")
	if _, ok := wim3b.(*github.Client); !ok {
		t.Fatalf("expected *github.Client for PR-only mock with explicit --repo, got %T", wim3b)
	}
	_, _, wim3c := resolveDeliveryClients(prWatchDeps{Client: prOnlyMock}, gitprobe.ExecGitRunner{}, execR, dir, dir, "", forge.RepoRef{}, "")
	if wim3c != nil {
		t.Fatalf("expected nil wiClient for PR-only mock without origin/feishu, got %T", wim3c)
	}
	prPreflightRunGit(t, dir, "remote", "add", "origin", "https://github.com/acme/demo.git")
	_, _, wim3d := resolveDeliveryClients(prWatchDeps{Client: prOnlyMock}, gitprobe.ExecGitRunner{}, execR, dir, dir, "", forge.RepoRef{}, "")
	if _, ok := wim3d.(*github.Client); !ok {
		t.Fatalf("expected *github.Client for PR-only mock with GitHub origin, got %T", wim3d)
	}
}

func TestPRPreflight_InProcExternalConfigReloadFeishuDryRun(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)
	dir, isoCfg := prPreflightInitCompactRepo(t, "feishu_space_uri: https://acme.feishu.cn/wiki/spc_synth\n")
	prPreflightCloseGates(t, bin, dir, isoCfg)

	// First request: no origin + Feishu configured -> dry-run succeeds with 0 external calls.
	cmd := newPRCommand(prWatchDeps{Git: gitprobe.ExecGitRunner{}, Runner: forge.OSExecRunner{}})
	var out1, err1 bytes.Buffer
	snap1 := testutil.SnapshotDir(t, dir)
	if err := cmd.Run(&Context{Stdout: &out1, Stderr: &err1, WorkDir: dir}, []string{"--dry-run"}); err != nil {
		t.Fatalf("first Feishu dry-run failed: %v", err)
	}
	testutil.AssertRepoUnchanged(t, dir, snap1)
	assertPRDryRunJSON(t, out1.String(), "feat/g2-preflight", "v4")

	// External config mutation between requests: invalid feishu_space_uri -> immediately caught on next request!
	origCfg, err := os.ReadFile(filepath.Join(dir, ".mdf", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	prPreflightWriteFile(t, dir, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nfeishu_space_uri: http://insecure.feishu.cn/wiki/bad\n")
	var out2, err2 bytes.Buffer
	err = cmd.Run(&Context{Stdout: &out2, Stderr: &err2, WorkDir: dir}, []string{"--dry-run"})
	testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)

	// Restore valid config -> immediately recovers on next request!
	if err := os.WriteFile(filepath.Join(dir, ".mdf", "config.yaml"), origCfg, 0o644); err != nil {
		t.Fatal(err)
	}
	var out3, err3 bytes.Buffer
	if err := cmd.Run(&Context{Stdout: &out3, Stderr: &err3, WorkDir: dir}, []string{"--dry-run"}); err != nil {
		t.Fatalf("post-restore dry-run failed: %v", err)
	}
	assertPRDryRunJSON(t, out3.String(), "feat/g2-preflight", "v4")
}

func TestPRPreflight_GuardSupportBackflowMetaBranches(t *testing.T) {
	t.Parallel()
	eff := config.EffectiveConfig{
		TargetRef: "v4",
		Repo:      config.RepoConfig{Trunk: "v4"},
	}
	validOID := strings.Repeat("a", 40)

	// Non-trunk target skips git.
	effNonTrunk := eff
	effNonTrunk.TargetRef = "support/1.0"
	need, err := guardSupportBackflowMeta(effNonTrunk, gitprobe.ProbeResult{Branch: "fix/x", HeadOID: validOID}, worktree.DeliveryMeta{})
	if err != nil || need {
		t.Fatalf("non-trunk target = (%v, %v), want (false, nil)", need, err)
	}

	// Release branch skips git.
	need, err = guardSupportBackflowMeta(eff, gitprobe.ProbeResult{Branch: "release/v4.1.0", HeadOID: validOID}, worktree.DeliveryMeta{})
	if err != nil || need {
		t.Fatalf("release branch = (%v, %v), want (false, nil)", need, err)
	}

	// Invalid HeadOID skips git.
	need, err = guardSupportBackflowMeta(eff, gitprobe.ProbeResult{Branch: "feat/x", HeadOID: "not-a-sha"}, worktree.DeliveryMeta{})
	if err != nil || need {
		t.Fatalf("invalid HeadOID = (%v, %v), want (false, nil)", need, err)
	}

	// Guard wrapper delegates cleanly when meta blocks (no git call).
	failGit := cliFailingGitRunner{err: errcode.New(errcode.ErrInternal, "should not run git")}
	err = guardSupportBackflow(failGit, "/nonexistent", eff, gitprobe.ProbeResult{Branch: "fix/x", HeadOID: validOID}, worktree.DeliveryMeta{TargetRef: "support/1.0"})
	testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
}

type delayedPRW3ExecRunner struct {
	base       forge.OSExecRunner
	delay      time.Duration
	updateRef  string
	updateTo   string
	updateOnce atomic.Bool
	done       atomic.Bool
	revSeen    atomic.Int32
}

func (d *delayedPRW3ExecRunner) Run(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) (forge.ExecResult, error) {
	if name == "git" && strings.Contains(strings.Join(args, " "), "rev-parse") {
		d.revSeen.Add(1)
		if d.updateRef != "" && d.updateOnce.CompareAndSwap(false, true) {
			c := exec.Command("git", "update-ref", d.updateRef, d.updateTo)
			c.Dir = dir
			if out, err := c.CombinedOutput(); err != nil {
				panic(string(out) + err.Error())
			}
		}
		if d.delay > 0 {
			time.Sleep(d.delay)
		}
		res, err := d.base.Run(ctx, dir, env, stdin, name, args...)
		d.done.Store(true)
		return res, err
	}
	return d.base.Run(ctx, dir, env, stdin, name, args...)
}

type fakeMergedPRW3Client struct {
	spyPRPreflightClient
	pull forge.PullRequest
}

func (f *fakeMergedPRW3Client) ResolvePR(context.Context, string, int) (forge.PullRequest, error) {
	return f.pull, nil
}

func TestPRW3_AlreadyMergedEarlyExitZeroCatFileAnd103Recovery(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)
	dir, isoCfg := prPreflightInitCompactRepo(t, "")
	// Modify docs/system/a.md (valid link) and close verify/cr/fa gates, then break the
	// changes/unreleased fragment (isolated from verify/cr/fa digests) in a follow-up commit
	// so un-gated route.Evaluate(ModeGateH) actually runs cat-file --batch (for
	// B:docs/system/a.md) AND fails with ERR_CHECK_FAILED if not short-circuited.
	prPreflightWriteFile(t, dir, "docs/system/a.md", "# a\n\nUpdated.\n\n[a.go](../../pkg/a/a.go)\n")
	prPreflightRunGit(t, dir, "add", "docs/system/a.md")
	prPreflightRunGit(t, dir, "commit", "-m", "docs: modify md")
	prPreflightCloseGates(t, bin, dir, isoCfg)
	prPreflightWriteFile(t, dir, "changes/unreleased/feat-g2-preflight.md", "---\nbroken\n")
	prPreflightRunGit(t, dir, "add", "changes/unreleased/feat-g2-preflight.md")
	prPreflightRunGit(t, dir, "commit", "-m", "chore: break fragment")
	headOID := prPreflightRunGit(t, dir, "rev-parse", "HEAD")
	v4OID := prPreflightRunGit(t, dir, "rev-parse", "v4")

	assertMergedNoCatFile := func(label string, track *delayedTrackingGitRunner, out string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s failed: %v", label, err)
		}
		var env struct {
			OK   bool            `json:"ok"`
			Data prCommandOutput `json:"data"`
		}
		if err := json.Unmarshal([]byte(out), &env); err != nil || !env.OK || env.Data.Status != "merged" || !env.Data.Route.RemoteMerged {
			t.Fatalf("%s: expected status=merged remote_merged=true, got: %s", label, out)
		}
		for _, c := range track.snapshotCalls() {
			if strings.Contains(c, "cat-file") {
				t.Fatalf("%s must not run speculative cat-file: %v", label, track.snapshotCalls())
			}
		}
	}

	// 1) Path A fixed already_merged (origin/v4 == HEAD): status=merged, 0 cat-file calls, #103 zero writes.
	prPreflightRunGit(t, dir, "update-ref", "refs/remotes/origin/v4", headOID)
	trackA := &delayedTrackingGitRunner{}
	var outA, errA bytes.Buffer
	snapA := testutil.SnapshotDir(t, dir)
	cmdA := newPRCommand(prWatchDeps{Git: trackA, Runner: forge.OSExecRunner{}})
	err := cmdA.Run(&Context{Stdout: &outA, Stderr: &errA, WorkDir: dir}, []string{"--dry-run"})
	testutil.AssertRepoUnchanged(t, dir, snapA)
	assertMergedNoCatFile("Path A fixed", trackA, outA.String(), err)

	// 2) Path A updated during CheckLanding rev-parse (origin/v4 advances v4 -> HEAD): still 0 cat-file calls.
	prPreflightRunGit(t, dir, "update-ref", "refs/remotes/origin/v4", v4OID)
	trackAU := &delayedTrackingGitRunner{}
	var outAU, errAU bytes.Buffer
	execAU := &delayedPRW3ExecRunner{updateRef: "refs/remotes/origin/v4", updateTo: headOID}
	err = newPRCommand(prWatchDeps{Git: trackAU, Runner: execAU}).Run(&Context{Stdout: &outAU, Stderr: &errAU, WorkDir: dir}, []string{"--dry-run"})
	assertMergedNoCatFile("Path A ref updated", trackAU, outAU.String(), err)

	// 3) Path B squash already_merged (both fixed and created during rev-parse): 0 cat-file calls.
	prPreflightRunGit(t, dir, "checkout", "v4")
	prPreflightRunGit(t, dir, "checkout", "-b", "tmp-squash")
	prPreflightWriteFile(t, dir, "pkg/a/squash.go", "package a\nfunc Squash() int { return 9 }\n")
	prPreflightRunGit(t, dir, "add", "pkg/a/squash.go")
	prPreflightRunGit(t, dir, "commit", "-m", "squash landed")
	squashOID := prPreflightRunGit(t, dir, "rev-parse", "HEAD")
	prPreflightRunGit(t, dir, "checkout", "feat/g2-preflight")
	prPreflightRunGit(t, dir, "branch", "-D", "tmp-squash")
	cliB := &fakeMergedPRW3Client{pull: forge.PullRequest{
		Number:         7,
		State:          "closed",
		Merged:         true,
		SameRepo:       true,
		BaseRef:        "v4",
		HeadRef:        "feat/g2-preflight",
		HeadSHA:        headOID,
		MergeCommitSHA: squashOID,
	}}
	prPreflightRunGit(t, dir, "update-ref", "refs/remotes/origin/v4", squashOID)
	trackB := &delayedTrackingGitRunner{}
	var outB, errB bytes.Buffer
	snapB := testutil.SnapshotDir(t, dir)
	err = newPRCommand(prWatchDeps{Git: trackB, Runner: forge.OSExecRunner{}, Client: cliB}).Run(&Context{Stdout: &outB, Stderr: &errB, WorkDir: dir}, []string{"--dry-run"})
	testutil.AssertRepoUnchanged(t, dir, snapB)
	assertMergedNoCatFile("Path B fixed", trackB, outB.String(), err)

	prPreflightRunGit(t, dir, "update-ref", "-d", "refs/remotes/origin/v4")
	trackBC := &delayedTrackingGitRunner{}
	var outBC, errBC bytes.Buffer
	execBC := &delayedPRW3ExecRunner{updateRef: "refs/remotes/origin/v4", updateTo: squashOID}
	err = newPRCommand(prWatchDeps{Git: trackBC, Runner: execBC, Client: cliB}).Run(&Context{Stdout: &outBC, Stderr: &errBC, WorkDir: dir}, []string{"--dry-run"})
	assertMergedNoCatFile("Path B ref created", trackBC, outBC.String(), err)

	// 4) Static DWIM branch refs/heads/refs/remotes/origin/v4 (no tracking ref): still 0 cat-file calls, #103 zero writes.
	prPreflightRunGit(t, dir, "update-ref", "-d", "refs/remotes/origin/v4")
	prPreflightRunGit(t, dir, "branch", "refs/remotes/origin/v4", headOID)
	trackD := &delayedTrackingGitRunner{}
	var outD, errD bytes.Buffer
	snapD := testutil.SnapshotDir(t, dir)
	err = newPRCommand(prWatchDeps{Git: trackD, Runner: forge.OSExecRunner{}}).Run(&Context{Stdout: &outD, Stderr: &errD, WorkDir: dir}, []string{"--dry-run"})
	testutil.AssertRepoUnchanged(t, dir, snapD)
	assertMergedNoCatFile("Path A DWIM branch", trackD, outD.String(), err)
	prPreflightRunGit(t, dir, "branch", "-D", "refs/remotes/origin/v4")

	// 5) Unmerged dry-run with closed verify/cr/fa gates & broken fragment fails with ErrCheckFailed
	// (empty stdout, zero writes), actually invokes cat-file (non-vacuous), and recovers once fixed.
	trackNeg := &delayedTrackingGitRunner{}
	cmdNeg := newPRCommand(prWatchDeps{Git: trackNeg, Runner: forge.OSExecRunner{}})
	var outNeg, errNeg bytes.Buffer
	snapNeg := testutil.SnapshotDir(t, dir)
	err = cmdNeg.Run(&Context{Stdout: &outNeg, Stderr: &errNeg, WorkDir: dir}, []string{"--dry-run"})
	testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
	testutil.AssertRepoUnchanged(t, dir, snapNeg)
	if outNeg.Len() != 0 {
		t.Fatalf("expected empty stdout on ErrCheckFailed, got %q", outNeg.String())
	}
	sawCatFile := false
	for _, c := range trackNeg.snapshotCalls() {
		if strings.Contains(c, "cat-file") {
			sawCatFile = true
			break
		}
	}
	if !sawCatFile {
		t.Fatalf("expected unmerged path to invoke cat-file for modified doc (calls=%v)", trackNeg.snapshotCalls())
	}

	// 6) Formal --sudo re-evaluation reuses the same BlobLoader cache (exact 1 cat-file, not 2),
	//    persists only the authorized route.skips.check entry, and leaves the rest of the repo & .git/** unchanged.
	deliveryRel := filepath.Join(".git", "mdf", "deliveries", deriveDeliverySlug("feat/g2-preflight")+".json")
	deliveryPath := filepath.Join(dir, deliveryRel)
	beforeDeliveryRaw, err := os.ReadFile(deliveryPath)
	if err != nil {
		t.Fatalf("read delivery state before --sudo: %v", err)
	}
	var beforeDelivery map[string]any
	if err := json.Unmarshal(beforeDeliveryRaw, &beforeDelivery); err != nil {
		t.Fatalf("decode delivery state before --sudo: %v", err)
	}
	if _, hasRoute := beforeDelivery["route"]; hasRoute {
		t.Fatalf("expected no pre-existing route section before --sudo, got: %s", beforeDeliveryRaw)
	}
	origEntry, ok := snapNeg.Entries[filepath.ToSlash(deliveryRel)]
	if !ok {
		t.Fatalf("delivery state %q missing from snapNeg", deliveryRel)
	}

	trackSudo := &delayedTrackingGitRunner{}
	var outSudo, errSudo bytes.Buffer
	err = newPRCommand(prWatchDeps{Git: trackSudo, Runner: forge.OSExecRunner{}}).Run(
		&Context{Stdout: &outSudo, Stderr: &errSudo, WorkDir: dir},
		[]string{"--no-watch", "--sudo", "prw3-reuse"},
	)
	testutil.AssertErrCode(t, err, errcode.ErrForgeUnavailable)
	if outSudo.Len() != 0 {
		t.Fatalf("expected empty stdout on ErrForgeUnavailable, got %q", outSudo.String())
	}
	sudoCats := 0
	for _, c := range trackSudo.snapshotCalls() {
		if strings.Contains(c, "cat-file") {
			sudoCats++
		}
	}
	if sudoCats != 1 {
		t.Fatalf("expected formal --sudo re-evaluation to reuse BlobLoader (1 cat-file), got %d: %v", sudoCats, trackSudo.snapshotCalls())
	}
	afterDeliveryRaw, err := os.ReadFile(deliveryPath)
	if err != nil {
		t.Fatalf("read delivery state after --sudo: %v", err)
	}
	var afterDelivery map[string]any
	if err := json.Unmarshal(afterDeliveryRaw, &afterDelivery); err != nil {
		t.Fatalf("decode delivery state after --sudo: %v", err)
	}
	routeSec, ok := afterDelivery["route"].(map[string]any)
	if !ok || len(routeSec) != 2 || routeSec["version"] != float64(1) {
		t.Fatalf("unexpected route section after --sudo: %#v", afterDelivery["route"])
	}
	skipsMap, ok := routeSec["skips"].(map[string]any)
	if !ok || len(skipsMap) != 1 {
		t.Fatalf("expected only route.skips.check after --sudo, got: %#v", routeSec["skips"])
	}
	checkSkip, ok := skipsMap["check"].(map[string]any)
	createdAt, _ := checkSkip["created_at"].(string)
	if !ok ||
		len(checkSkip) != 5 ||
		checkSkip["stage"] != "check" ||
		checkSkip["digest"] != headOID ||
		checkSkip["reason"] != "prw3-reuse" ||
		checkSkip["label"] != "skipped (!sudo)" ||
		strings.TrimSpace(createdAt) == "" {
		t.Fatalf("unexpected route.skips.check record after --sudo: %#v", skipsMap["check"])
	}
	if _, err := time.Parse(time.RFC3339, createdAt); err != nil {
		t.Fatalf("expected RFC3339 created_at in route.skips.check, got %q: %v", createdAt, err)
	}
	delete(afterDelivery, "route")
	if !reflect.DeepEqual(afterDelivery, beforeDelivery) {
		t.Fatalf("unexpected non-route delivery state changes after --sudo:\nbefore=%#v\nafter=%#v", beforeDelivery, afterDelivery)
	}
	afterSum := sha256.Sum256(afterDeliveryRaw)
	expectedSnap := testutil.DirSnapshot{Entries: maps.Clone(snapNeg.Entries)}
	expectedSnap.Entries[filepath.ToSlash(deliveryRel)] = testutil.Entry{
		Mode:   origEntry.Mode,
		SHA256: hex.EncodeToString(afterSum[:]),
	}
	testutil.AssertRepoUnchanged(t, dir, expectedSnap)

	prPreflightWriteFile(t, dir, "changes/unreleased/feat-g2-preflight.md", "---\ncategory: Added\nsummary: g2 preflight\n---\n\n- g2 preflight\n")
	prPreflightRunGit(t, dir, "add", "changes/unreleased/feat-g2-preflight.md")
	prPreflightRunGit(t, dir, "commit", "-m", "docs: restore valid fragment")
	prPreflightCloseGates(t, bin, dir, isoCfg)
	var outRec, errRec bytes.Buffer
	if err := cmdA.Run(&Context{Stdout: &outRec, Stderr: &errRec, WorkDir: dir}, []string{"--dry-run"}); err != nil {
		t.Fatalf("paired recovery dry-run failed: %v", err)
	}
	assertPRDryRunJSON(t, outRec.String(), "feat/g2-preflight", "v4")
}

func TestPRW3_OverlapReclamationErrorPriorityAnd103Recovery(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)
	dir, isoCfg := prPreflightInitCompactRepo(t, "")
	// No origin/v4 -> overlap active; gates unclosed -> ModeGateH fails fast with ErrDeliveryBlocked
	// while CheckLanding is delayed 30ms -> goroutine must finish before Run returns, then recover in same repo.
	delExec := &delayedPRW3ExecRunner{delay: 30 * time.Millisecond}
	var out, errB bytes.Buffer
	snap := testutil.SnapshotDir(t, dir)
	cmd := newPRCommand(prWatchDeps{Git: gitprobe.ExecGitRunner{}, Runner: delExec})
	err := cmd.Run(&Context{Stdout: &out, Stderr: &errB, WorkDir: dir}, []string{"--dry-run"})
	testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
	testutil.AssertRepoUnchanged(t, dir, snap)
	if delExec.revSeen.Load() != 1 || !delExec.done.Load() {
		t.Fatalf("expected overlapped CheckLanding goroutine reclaimed before return: seen=%d done=%v", delExec.revSeen.Load(), delExec.done.Load())
	}
	if out.Len() != 0 {
		t.Fatalf("expected empty stdout on ErrDeliveryBlocked, got %q", out.String())
	}

	// #103 paired legal recovery in the exact same repository.
	prPreflightCloseGates(t, bin, dir, isoCfg)
	var outRec, errRec bytes.Buffer
	if err := cmd.Run(&Context{Stdout: &outRec, Stderr: &errRec, WorkDir: dir}, []string{"--dry-run"}); err != nil {
		t.Fatalf("paired recovery dry-run failed: %v", err)
	}
	assertPRDryRunJSON(t, outRec.String(), "feat/g2-preflight", "v4")
}
