package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/pr"
	"github.com/no7mks/mdf/internal/testutil"
)

const (
	testHeadSHA1 = "1111111111111111111111111111111111111111"
	testBaseSHA  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testPRTime   = "2026-12-25T00:00:00Z"
)

type cliFakeClock struct {
	now    time.Time
	sleeps []time.Duration
}

func (c *cliFakeClock) Now() time.Time { return c.now }
func (c *cliFakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	return nil
}

type cliFakeExecRunner struct {
	fn func(endpoint string, q url.Values) (forge.ExecResult, error)
}

func (r cliFakeExecRunner) Run(_ context.Context, _ string, _ []string, _ []byte, name string, args ...string) (forge.ExecResult, error) {
	if name != "gh" || len(args) < 2 || args[0] != "api" {
		return forge.ExecResult{}, fmt.Errorf("unexpected command %s %v", name, args)
	}
	u, err := url.Parse(args[len(args)-1])
	if err != nil {
		return forge.ExecResult{}, err
	}
	return r.fn(u.Path, u.Query())
}

type cliFailingGitRunner struct {
	err error
}

func (r cliFailingGitRunner) Run(string, []byte, ...string) (gitprobe.GitResult, error) {
	return gitprobe.GitResult{}, r.err
}
func (r cliFailingGitRunner) RunStream(string, []string, func(io.Reader) error) (int, []byte, error) {
	return -1, nil, r.err
}

func chdirForTest(t *testing.T, dir string) {
	t.Helper()
	orig, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(orig) })
}

func TestStep2DPkgDAGConstraints(t *testing.T) {
	t.Parallel()
	const modPrefix = "github.com/no7mks/mdf/"
	cmd := exec.Command("go", "list", "-json", modPrefix+"...")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -json failed: %v\n%s", err, out)
	}
	type goPkg struct {
		ImportPath string
		Deps       []string
	}
	pkgs := map[string]goPkg{}
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p goPkg
		if err := dec.Decode(&p); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatal(err)
		}
		pkgs[p.ImportPath] = p
	}
	internalSet := func(pkgPath string) map[string]bool {
		p, ok := pkgs[pkgPath]
		if !ok {
			t.Fatalf("missing package %s", pkgPath)
		}
		m := map[string]bool{}
		for _, d := range p.Deps {
			if strings.HasPrefix(d, modPrefix) {
				m[strings.TrimPrefix(d, modPrefix)] = true
			}
		}
		return m
	}

	checks := []struct {
		pkg  string
		want map[string]bool
	}{
		{modPrefix + "internal/forge", map[string]bool{"internal/errcode": true}},
		{modPrefix + "internal/forge/github", map[string]bool{"internal/errcode": true, "internal/forge": true}},
		{modPrefix + "internal/pr", map[string]bool{"internal/errcode": true, "internal/forge": true}},
	}
	for _, tc := range checks {
		got := internalSet(tc.pkg)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s internal deps = %v, want exact %v", tc.pkg, got, tc.want)
		}
	}
}

func TestParsePRWatchArgs(t *testing.T) {
	t.Parallel()
	cfg, err := parsePRWatchArgs([]string{
		"watch",
		"--pr", "42",
		"--repo=no7mks/mdf",
		"--head", testHeadSHA1,
		"--origin-run", "10", "--origin-run=20",
		"--known-run", "100:2", "--known-run=101:1",
		"--seen-comment", "issue:1:2026-12-25T00:00:00Z:0123456789abcdef",
		"--seen-comment=inline:2:2026-12-25T00:00:00Z:fedcba9876543210",
		"--timeout", "5m",
		"--interval=10s",
		"--allow-skipped",
		"--wait-merge",
		"--require-checks",
	})
	if err != nil {
		t.Fatalf("parsePRWatchArgs valid failed: %v", err)
	}
	if cfg.prNumber != 42 || cfg.repoSlug != "no7mks/mdf" || cfg.headSHA != testHeadSHA1 ||
		cfg.timeout != 5*time.Minute || cfg.interval != 10*time.Second ||
		!cfg.allowSkipped || !cfg.waitMerge || !cfg.requireChecks ||
		len(cfg.originRuns) != 2 || len(cfg.knownRuns) != 2 || len(cfg.seenComments) != 2 {
		t.Fatalf("unexpected parsed cfg: %+v", cfg)
	}

	invalid := [][]string{
		nil,
		{"create"},
		{"watch", "--bogus"},
		{"watch", "extra-pos"},
		{"watch", "--pr"},
		{"watch", "--pr", "0"},
		{"watch", "--pr", "-1"},
		{"watch", "--pr", "abc"},
		{"watch", "--pr", "1", "--pr", "2"},
		{"watch", "--repo"},
		{"watch", "--repo", "../bad"},
		{"watch", "--repo", "-flag/repo"},
		{"watch", "--repo", "a/b", "--repo=c/d"},
		{"watch", "--head"},
		{"watch", "--head", "deadbeef"},
		{"watch", "--head", testHeadSHA1, "--head", testHeadSHA1},
		{"watch", "--timeout"},
		{"watch", "--timeout", "0s"},
		{"watch", "--timeout", "-5s"},
		{"watch", "--timeout", "bad"},
		{"watch", "--timeout", "1m", "--timeout=2m"},
		{"watch", "--interval"},
		{"watch", "--interval", "0s"},
		{"watch", "--interval", "1s", "--interval", "2s"},
		{"watch", "--origin-run"},
		{"watch", "--origin-run", "-1"},
		{"watch", "--origin-run", "0"},
		{"watch", "--known-run"},
		{"watch", "--known-run", "bad"},
		{"watch", "--known-run", "10:0"},
		{"watch", "--known-run", "0:1"},
		{"watch", "--known-run", "10:1:2"},
		{"watch", "--seen-comment"},
		{"watch", "--seen-comment", ""},
		{"watch", "--allow-skipped", "--allow-skipped"},
		{"watch", "--allow-skipped=true"},
		{"watch", "--wait-merge", "--wait-merge"},
		{"watch", "--wait-merge=true"},
		{"watch", "--require-checks", "--require-checks"},
		{"watch", "--require-checks=true"},
	}
	for _, args := range invalid {
		if _, err := parsePRWatchArgs(args); err == nil {
			t.Errorf("parsePRWatchArgs(%v) expected error, got nil", args)
		} else {
			testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		}
	}
}

func executeWithRegistryAt(reg *Registry, workDir string, args []string, stdout, stderr io.Writer) int {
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
		WorkDir:  workDir,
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

func TestCLIPRWatchTransientBackoffWithFakeClock(t *testing.T) {
	t.Parallel()

	setupGitRepo := func(t *testing.T) string {
		t.Helper()
		repo := testutil.InitTempGitRepo(t)
		runGitE2E(t, repo, "remote", "add", "origin", "https://github.com/no7mks/mdf.git")
		runGitE2E(t, repo, "checkout", "-b", "feat/watch-2d")
		return repo
	}

	okJSON := func(v any) forge.ExecResult {
		b, _ := json.Marshal(v)
		return forge.ExecResult{ExitCode: 0, Stdout: b}
	}
	prObj := map[string]any{
		"number": 1, "state": "open", "merged": false, "mergeable": true, "mergeable_state": "clean",
		"created_at": testPRTime,
		"head":       map[string]any{"sha": testHeadSHA1, "ref": "feat/watch-2d"},
		"base":       map[string]any{"sha": testBaseSHA, "ref": "v4"},
	}

	t.Run("N-2D-5a 3x503 backoff [15s, 30s] zero real sleep then in-place recovery", func(t *testing.T) {
		t.Parallel()
		repo := setupGitRepo(t)
		before := testutil.SnapshotDir(t, repo)

		clk := &cliFakeClock{now: time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)}
		calls := 0
		runner := cliFakeExecRunner{fn: func(path string, _ url.Values) (forge.ExecResult, error) {
			calls++
			if calls <= 3 {
				return forge.ExecResult{ExitCode: 1, Stderr: []byte("gh: Service Unavailable (HTTP 503)")}, nil
			}
			switch path {
			case "/repos/no7mks/mdf/pulls/1":
				return okJSON(prObj), nil
			case "/repos/no7mks/mdf/commits/" + testHeadSHA1 + "/check-runs":
				return okJSON(map[string]any{"total_count": 0, "check_runs": []any{}}), nil
			case "/repos/no7mks/mdf/actions/runs":
				return okJSON(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
			default:
				return okJSON([]any{}), nil
			}
		}}

		reg := NewRegistry()
		reg.Register(newPRCommand(prWatchDeps{Runner: runner, Git: gitprobe.ExecGitRunner{}, Clock: clk}))

		var stdout, stderr bytes.Buffer
		code := executeWithRegistryAt(reg, repo, []string{"pr", "watch", "--pr", "1"}, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 1, errcode.ErrForgeUnavailable)
		testutil.AssertRepoUnchanged(t, repo, before)
		wantSleeps := []time.Duration{15 * time.Second, 30 * time.Second}
		if !reflect.DeepEqual(clk.sleeps, wantSleeps) {
			t.Fatalf("sleeps = %v, want %v", clk.sleeps, wantSleeps)
		}

		// Paired in-place recovery: 4th call onward succeeds.
		stdout.Reset()
		stderr.Reset()
		clk.sleeps = nil
		okCode := executeWithRegistryAt(reg, repo, []string{"pr", "watch", "--pr", "1"}, &stdout, &stderr)
		if okCode != 0 || stderr.Len() != 0 {
			t.Fatalf("recovery failed: code=%d stderr=%q", okCode, stderr.String())
		}
		if !strings.Contains(stdout.String(), `"status": "checks_passed"`) || !strings.Contains(stdout.String(), `"schema_version": "mdf.v4"`) {
			t.Fatalf("unexpected recovery stdout:\n%s", stdout.String())
		}
		testutil.AssertRepoUnchanged(t, repo, before)
	})

	t.Run("3x stale_attempt via FakeClock returns ERR_FORGE_RESPONSE then recovers", func(t *testing.T) {
		t.Parallel()
		repo := setupGitRepo(t)
		before := testutil.SnapshotDir(t, repo)

		clk := &cliFakeClock{now: time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)}
		attemptToReturn := 1
		runner := cliFakeExecRunner{fn: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/no7mks/mdf/pulls/1":
				return okJSON(prObj), nil
			case "/repos/no7mks/mdf/commits/" + testHeadSHA1 + "/check-runs":
				return okJSON(map[string]any{"total_count": 0, "check_runs": []any{}}), nil
			case "/repos/no7mks/mdf/actions/runs":
				if q.Get("head_sha") == testHeadSHA1 {
					return okJSON(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{map[string]any{
							"id": 42, "name": "CI", "event": "push", "status": "completed", "conclusion": "success",
							"run_attempt": attemptToReturn, "head_sha": testHeadSHA1,
						}},
					}), nil
				}
				return okJSON(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
			case "/repos/no7mks/mdf/actions/runs/42/attempts/1/jobs",
				"/repos/no7mks/mdf/actions/runs/42/attempts/2/jobs":
				return okJSON(map[string]any{"total_count": 0, "jobs": []any{}}), nil
			default:
				return okJSON([]any{}), nil
			}
		}}

		reg := NewRegistry()
		reg.Register(newPRCommand(prWatchDeps{Runner: runner, Git: gitprobe.ExecGitRunner{}, Clock: clk}))
		var stdout, stderr bytes.Buffer
		code := executeWithRegistryAt(reg, repo, []string{"pr", "watch", "--pr", "1", "--known-run", "42:2"}, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 1, errcode.ErrForgeResponse)
		testutil.AssertRepoUnchanged(t, repo, before)
		if !reflect.DeepEqual(clk.sleeps, []time.Duration{15 * time.Second, 30 * time.Second}) {
			t.Fatalf("stale sleeps = %v, want [15s 30s]", clk.sleeps)
		}

		attemptToReturn = 2
		stdout.Reset()
		stderr.Reset()
		okCode := executeWithRegistryAt(reg, repo, []string{"pr", "watch", "--pr", "1", "--known-run", "42:2"}, &stdout, &stderr)
		if okCode != 0 || stderr.Len() != 0 {
			t.Fatalf("recovery failed: code=%d stderr=%q", okCode, stderr.String())
		}
		testutil.AssertRepoUnchanged(t, repo, before)
	})

	t.Run("IG lifecycle via executeWithRegistry + FakeClock zero real sleep", func(t *testing.T) {
		t.Parallel()
		repo := setupGitRepo(t)
		before := testutil.SnapshotDir(t, repo)

		clk := &cliFakeClock{now: time.Date(2026, 12, 25, 0, 10, 0, 0, time.UTC)}
		entryTime := "2026-12-25T00:05:00Z"
		afterTime := "2026-12-25T00:06:00Z"
		poll := 0
		runner := cliFakeExecRunner{fn: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/no7mks/mdf/pulls/1":
				poll++
				return okJSON(prObj), nil
			case "/repos/no7mks/mdf/commits/" + testHeadSHA1 + "/check-runs":
				return okJSON(map[string]any{"total_count": 0, "check_runs": []any{}}), nil
			case "/repos/no7mks/mdf/actions/runs":
				if q.Get("head_sha") == testHeadSHA1 {
					return okJSON(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{map[string]any{
							"id": 100, "workflow_id": 500, "name": "IG Checks",
							"path":  ".github/workflows/integration-gate-checks.yml",
							"event": "pull_request_target", "status": "completed", "conclusion": "success",
							"run_attempt": 1, "head_branch": "feat/watch-2d", "head_sha": testHeadSHA1,
							"created_at":    entryTime,
							"pull_requests": []any{map[string]any{"number": 1, "head": map[string]any{"sha": testHeadSHA1}}},
						}},
					}), nil
				}
				switch q.Get("event") {
				case "workflow_dispatch":
					runs := []any{
						map[string]any{
							"id": 101, "workflow_id": 501, "name": "Label Sync",
							"path": ".github/workflows/label-sync.yml", "event": "workflow_dispatch",
							"status": "completed", "conclusion": "success", "run_attempt": 1,
							"head_sha": testHeadSHA1, "created_at": afterTime,
							"pull_requests": []any{map[string]any{"number": 1, "head": map[string]any{"sha": testHeadSHA1}}},
						},
					}
					if poll == 2 {
						runs = append(runs, map[string]any{
							"id": 200, "workflow_id": 500, "name": "IG Checks",
							"path": ".github/workflows/integration-gate-checks.yml", "event": "workflow_dispatch",
							"display_title": "PR #1 → v4 · Verification Requested",
							"status":        "in_progress", "conclusion": "", "run_attempt": 1,
							"head_sha": testBaseSHA, "created_at": afterTime, "pull_requests": []any{},
						})
					} else if poll >= 3 {
						runs = append(runs, map[string]any{
							"id": 200, "workflow_id": 500, "name": "IG Checks",
							"path": ".github/workflows/integration-gate-checks.yml", "event": "workflow_dispatch",
							"display_title": "PR #1 → v4 · Verification Requested",
							"status":        "completed", "conclusion": "success", "run_attempt": 1,
							"head_sha": testBaseSHA, "created_at": afterTime, "pull_requests": []any{},
						})
					}
					return okJSON(map[string]any{"total_count": len(runs), "workflow_runs": runs}), nil
				default:
					return okJSON(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
				}
			case "/repos/no7mks/mdf/actions/runs/50":
				return okJSON(map[string]any{
					"id": 50, "workflow_id": 400, "name": "Open PR", "path": ".github/workflows/open-pr.yml",
					"event": "workflow_dispatch", "status": "completed", "conclusion": "success",
					"run_attempt": 1, "head_sha": testBaseSHA, "created_at": testPRTime, "pull_requests": []any{},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/101":
				return okJSON(map[string]any{
					"id": 101, "workflow_id": 501, "name": "Label Sync",
					"path": ".github/workflows/label-sync.yml", "event": "workflow_dispatch",
					"status": "completed", "conclusion": "success", "run_attempt": 1,
					"head_sha": testHeadSHA1, "created_at": afterTime,
					"pull_requests": []any{map[string]any{"number": 1, "head": map[string]any{"sha": testHeadSHA1}}},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/200":
				st, concl := "in_progress", ""
				if poll >= 3 {
					st, concl = "completed", "success"
				}
				return okJSON(map[string]any{
					"id": 200, "workflow_id": 500, "name": "IG Checks",
					"path": ".github/workflows/integration-gate-checks.yml", "event": "workflow_dispatch",
					"display_title": "PR #1 → v4 · Verification Requested",
					"status":        st, "conclusion": concl, "run_attempt": 1,
					"head_sha": testBaseSHA, "created_at": afterTime, "pull_requests": []any{},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/100/attempts/1/jobs":
				return okJSON(map[string]any{
					"total_count": 2,
					"jobs": []any{
						map[string]any{"id": 1001, "name": "ig-entry", "status": "completed", "conclusion": "success"},
						map[string]any{"id": 1002, "name": "test", "status": "completed", "conclusion": "skipped"},
					},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/200/attempts/1/jobs":
				if poll == 2 {
					return okJSON(map[string]any{"total_count": 0, "jobs": []any{}}), nil
				}
				return okJSON(map[string]any{
					"total_count": 1,
					"jobs":        []any{map[string]any{"id": 2001, "name": "test", "status": "completed", "conclusion": "success"}},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/50/attempts/1/jobs",
				"/repos/no7mks/mdf/actions/runs/101/attempts/1/jobs":
				return okJSON(map[string]any{"total_count": 0, "jobs": []any{}}), nil
			default:
				return okJSON([]any{}), nil
			}
		}}

		reg := NewRegistry()
		reg.Register(newPRCommand(prWatchDeps{Runner: runner, Git: gitprobe.ExecGitRunner{}, Clock: clk}))
		var stdout, stderr bytes.Buffer
		code := executeWithRegistryAt(reg, repo, []string{"pr", "watch", "--pr", "1", "--origin-run", "50"}, &stdout, &stderr)
		if code != 0 || stderr.Len() != 0 || !strings.Contains(stdout.String(), `"status": "checks_passed"`) {
			t.Fatalf("IG lifecycle failed: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		if !reflect.DeepEqual(clk.sleeps, []time.Duration{15 * time.Second, 30 * time.Second}) {
			t.Fatalf("IG lifecycle sleeps = %v, want [15s 30s]", clk.sleeps)
		}
		testutil.AssertRepoUnchanged(t, repo, before)
	})

	t.Run("B1 mid-poll live transition and higher attempt resample cleanly to final pass or fail", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name         string
			ch1Poll1     map[string]any
			ch3aPoll1    map[string]any
			poll2Run     map[string]any
			poll2Jobs    []any
			poll2Att1Job []any
			poll3Run     map[string]any
			poll3Jobs    []any
			wantStatus   string
			wantSleeps   []time.Duration
		}{
			{
				name:       "same attempt in_progress to completed success",
				ch1Poll1:   map[string]any{"id": 500, "name": "CI", "event": "pull_request", "status": "in_progress", "conclusion": "", "run_attempt": 1, "head_sha": testHeadSHA1, "check_suite_id": 5000},
				ch3aPoll1:  map[string]any{"id": 500, "name": "CI", "event": "pull_request", "status": "completed", "conclusion": "success", "run_attempt": 1, "head_sha": testHeadSHA1, "check_suite_id": 5000},
				poll2Run:   map[string]any{"id": 500, "name": "CI", "event": "pull_request", "status": "completed", "conclusion": "success", "run_attempt": 1, "head_sha": testHeadSHA1, "check_suite_id": 5000},
				poll2Jobs:  []any{map[string]any{"id": 5001, "name": "test", "status": "completed", "conclusion": "success"}},
				wantStatus: `"status": "checks_passed"`,
				wantSleeps: []time.Duration{15 * time.Second},
			},
			{
				name:       "same attempt in_progress to completed failure",
				ch1Poll1:   map[string]any{"id": 500, "name": "CI", "event": "pull_request", "status": "in_progress", "conclusion": "", "run_attempt": 1, "head_sha": testHeadSHA1, "check_suite_id": 5000},
				ch3aPoll1:  map[string]any{"id": 500, "name": "CI", "event": "pull_request", "status": "completed", "conclusion": "failure", "run_attempt": 1, "head_sha": testHeadSHA1, "check_suite_id": 5000},
				poll2Run:   map[string]any{"id": 500, "name": "CI", "event": "pull_request", "status": "completed", "conclusion": "failure", "run_attempt": 1, "head_sha": testHeadSHA1, "check_suite_id": 5000},
				poll2Jobs:  []any{map[string]any{"id": 5001, "name": "test", "status": "completed", "conclusion": "failure"}},
				wantStatus: `"status": "ci_failed"`,
				wantSleeps: []time.Duration{15 * time.Second},
			},
			{
				name:         "higher attempt 1 failure to attempt 2 completed success",
				ch1Poll1:     map[string]any{"id": 500, "name": "CI", "event": "pull_request", "status": "completed", "conclusion": "failure", "run_attempt": 1, "head_sha": testHeadSHA1, "check_suite_id": 5000},
				ch3aPoll1:    map[string]any{"id": 500, "name": "CI", "event": "pull_request", "status": "completed", "conclusion": "success", "run_attempt": 2, "head_sha": testHeadSHA1, "check_suite_id": 5000},
				poll2Run:     map[string]any{"id": 500, "name": "CI", "event": "pull_request", "status": "completed", "conclusion": "success", "run_attempt": 2, "head_sha": testHeadSHA1, "check_suite_id": 5000},
				poll2Jobs:    []any{map[string]any{"id": 5002, "name": "lint", "status": "completed", "conclusion": "success"}},
				poll2Att1Job: []any{map[string]any{"id": 5001, "name": "lint", "status": "completed", "conclusion": "failure"}, map[string]any{"id": 5003, "name": "unit", "status": "completed", "conclusion": "success"}},
				wantStatus:   `"status": "checks_passed"`,
				wantSleeps:   []time.Duration{15 * time.Second},
			},
			{
				name:         "higher attempt 1 failure to attempt 2 in_progress then final failure",
				ch1Poll1:     map[string]any{"id": 500, "name": "CI", "event": "pull_request", "status": "completed", "conclusion": "failure", "run_attempt": 1, "head_sha": testHeadSHA1, "check_suite_id": 5000},
				ch3aPoll1:    map[string]any{"id": 500, "name": "CI", "event": "pull_request", "status": "in_progress", "conclusion": "", "run_attempt": 2, "head_sha": testHeadSHA1, "check_suite_id": 5000},
				poll2Run:     map[string]any{"id": 500, "name": "CI", "event": "pull_request", "status": "in_progress", "conclusion": "", "run_attempt": 2, "head_sha": testHeadSHA1, "check_suite_id": 5000},
				poll2Jobs:    []any{map[string]any{"id": 5002, "name": "lint", "status": "in_progress", "conclusion": ""}},
				poll2Att1Job: []any{map[string]any{"id": 5001, "name": "lint", "status": "completed", "conclusion": "failure"}},
				poll3Run:     map[string]any{"id": 500, "name": "CI", "event": "pull_request", "status": "completed", "conclusion": "failure", "run_attempt": 2, "head_sha": testHeadSHA1, "check_suite_id": 5000},
				poll3Jobs:    []any{map[string]any{"id": 5002, "name": "lint", "status": "completed", "conclusion": "failure"}},
				wantStatus:   `"status": "ci_failed"`,
				wantSleeps:   []time.Duration{15 * time.Second, 15 * time.Second},
			},
		}

		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				repo := setupGitRepo(t)
				before := testutil.SnapshotDir(t, repo)

				clk := &cliFakeClock{now: time.Date(2026, 12, 25, 0, 10, 0, 0, time.UTC)}
				poll := 0
				runner := cliFakeExecRunner{fn: func(path string, q url.Values) (forge.ExecResult, error) {
					switch path {
					case "/repos/no7mks/mdf/pulls/1":
						poll++
						return okJSON(prObj), nil
					case "/repos/no7mks/mdf/commits/" + testHeadSHA1 + "/check-runs":
						return okJSON(map[string]any{
							"total_count": 1,
							"check_runs": []any{map[string]any{
								"id": 1, "name": "test", "status": "completed", "conclusion": "success",
								"app":         map[string]any{"slug": "github-actions"},
								"details_url": "https://github.com/no7mks/mdf/actions/runs/500/job/1",
								"check_suite": map[string]any{"id": 5000},
							}},
						}), nil
					case "/repos/no7mks/mdf/actions/runs":
						if q.Get("head_sha") == testHeadSHA1 {
							run := tc.ch1Poll1
							if poll == 2 {
								run = tc.poll2Run
							} else if poll >= 3 && tc.poll3Run != nil {
								run = tc.poll3Run
							}
							return okJSON(map[string]any{"total_count": 1, "workflow_runs": []any{run}}), nil
						}
						return okJSON(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
					case "/repos/no7mks/mdf/actions/runs/500":
						run := tc.ch3aPoll1
						if poll == 2 {
							run = tc.poll2Run
						} else if poll >= 3 && tc.poll3Run != nil {
							run = tc.poll3Run
						}
						return okJSON(run), nil
					case "/repos/no7mks/mdf/actions/runs/500/attempts/1/jobs":
						if tc.poll2Att1Job != nil {
							return okJSON(map[string]any{"total_count": len(tc.poll2Att1Job), "jobs": tc.poll2Att1Job}), nil
						}
						return okJSON(map[string]any{"total_count": len(tc.poll2Jobs), "jobs": tc.poll2Jobs}), nil
					case "/repos/no7mks/mdf/actions/runs/500/attempts/2/jobs":
						jobs := tc.poll2Jobs
						if poll >= 3 && tc.poll3Jobs != nil {
							jobs = tc.poll3Jobs
						}
						return okJSON(map[string]any{"total_count": len(jobs), "jobs": jobs}), nil
					default:
						return okJSON([]any{}), nil
					}
				}}

				reg := NewRegistry()
				reg.Register(newPRCommand(prWatchDeps{Runner: runner, Git: gitprobe.ExecGitRunner{}, Clock: clk}))
				var stdout, stderr bytes.Buffer
				code := executeWithRegistryAt(reg, repo, []string{"pr", "watch", "--pr", "1"}, &stdout, &stderr)
				if code != 0 || stderr.Len() != 0 || !strings.Contains(stdout.String(), tc.wantStatus) {
					t.Fatalf("unexpected CLI result: code=%d stdout=%q stderr=%q want=%s", code, stdout.String(), stderr.String(), tc.wantStatus)
				}
				if !reflect.DeepEqual(clk.sleeps, tc.wantSleeps) {
					t.Fatalf("sleeps = %v, want %v", clk.sleeps, tc.wantSleeps)
				}
				testutil.AssertRepoUnchanged(t, repo, before)
			})
		}

		t.Run("protocol conflict still aborts immediately with 0 sleeps and ERR_FORGE_RESPONSE", func(t *testing.T) {
			t.Parallel()
			repo := setupGitRepo(t)
			before := testutil.SnapshotDir(t, repo)

			clk := &cliFakeClock{now: time.Date(2026, 12, 25, 0, 10, 0, 0, time.UTC)}
			runner := cliFakeExecRunner{fn: func(path string, q url.Values) (forge.ExecResult, error) {
				switch path {
				case "/repos/no7mks/mdf/pulls/1":
					return okJSON(prObj), nil
				case "/repos/no7mks/mdf/commits/" + testHeadSHA1 + "/check-runs":
					return okJSON(map[string]any{
						"total_count": 1,
						"check_runs": []any{map[string]any{
							"id": 1, "name": "test", "status": "completed", "conclusion": "success",
							"app":         map[string]any{"slug": "github-actions"},
							"details_url": "https://github.com/no7mks/mdf/actions/runs/500/job/1",
							"check_suite": map[string]any{"id": 5000},
						}},
					}), nil
				case "/repos/no7mks/mdf/actions/runs":
					if q.Get("head_sha") == testHeadSHA1 {
						return okJSON(map[string]any{
							"total_count": 1,
							"workflow_runs": []any{map[string]any{
								"id": 500, "name": "CI", "event": "pull_request",
								"status": "in_progress", "conclusion": "",
								"run_attempt": 2, "head_sha": testHeadSHA1, "check_suite_id": 5000,
							}},
						}), nil
					}
					return okJSON(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
				case "/repos/no7mks/mdf/actions/runs/500":
					// Attempt rollback 2 -> 1 must remain a hard protocol error with 0 retries.
					return okJSON(map[string]any{
						"id": 500, "name": "CI", "event": "pull_request",
						"status": "completed", "conclusion": "success",
						"run_attempt": 1, "head_sha": testHeadSHA1, "check_suite_id": 5000,
					}), nil
				default:
					return okJSON([]any{}), nil
				}
			}}

			reg := NewRegistry()
			reg.Register(newPRCommand(prWatchDeps{Runner: runner, Git: gitprobe.ExecGitRunner{}, Clock: clk}))
			var stdout, stderr bytes.Buffer
			code := executeWithRegistryAt(reg, repo, []string{"pr", "watch", "--pr", "1"}, &stdout, &stderr)
			testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 1, errcode.ErrForgeResponse)
			if len(clk.sleeps) != 0 {
				t.Fatalf("expected 0 sleeps on attempt rollback protocol error, got %v", clk.sleeps)
			}
			testutil.AssertRepoUnchanged(t, repo, before)
		})
	})

	t.Run("git runner error wraps as ERR_FORGE_UNAVAILABLE and in-process CLI branches", func(t *testing.T) {
		t.Parallel()
		repo := setupGitRepo(t)

		// 1) Missing git during remote lookup
		reg := NewRegistry()
		reg.Register(newPRCommand(prWatchDeps{
			Runner: cliFakeExecRunner{fn: func(string, url.Values) (forge.ExecResult, error) { return forge.ExecResult{}, nil }},
			Git:    cliFailingGitRunner{err: errcode.New(errcode.ErrInternal, "locate git in PATH")},
			Clock:  &cliFakeClock{now: time.Now()},
		}))
		var stdout, stderr bytes.Buffer
		code := executeWithRegistryAt(reg, repo, []string{"pr", "watch"}, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 1, errcode.ErrForgeUnavailable)

		// 2) Missing git during symbolic-ref lookup (when --repo is explicitly provided)
		stdout.Reset()
		stderr.Reset()
		code = executeWithRegistryAt(reg, repo, []string{"pr", "watch", "--repo", "no7mks/mdf"}, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 1, errcode.ErrForgeUnavailable)

		// 3) Invalid args in-process
		stdout.Reset()
		stderr.Reset()
		code = executeWithRegistryAt(reg, repo, []string{"pr", "bad"}, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 2, errcode.ErrInvalidUsage)

		// 4) Auto-detect branch + broken stdout WriteJSON -> ERR_INTERNAL
		okRunner := cliFakeExecRunner{fn: func(path string, _ url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/no7mks/mdf/pulls":
				return okJSON([]any{prObj}), nil
			case "/repos/no7mks/mdf/pulls/1":
				return okJSON(prObj), nil
			case "/repos/no7mks/mdf/commits/" + testHeadSHA1 + "/check-runs":
				return okJSON(map[string]any{"total_count": 0, "check_runs": []any{}}), nil
			case "/repos/no7mks/mdf/actions/runs":
				return okJSON(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
			default:
				return okJSON([]any{}), nil
			}
		}}
		regOK := NewRegistry()
		regOK.Register(newPRCommand(prWatchDeps{Runner: okRunner, Git: gitprobe.ExecGitRunner{}, Clock: &cliFakeClock{now: time.Now()}}))
		stdout.Reset()
		stderr.Reset()
		code = executeWithRegistryAt(regOK, repo, []string{"pr", "watch"}, &stdout, &stderr)
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("auto-branch watch failed: code=%d stderr=%q", code, stderr.String())
		}
		stderr.Reset()
		code = executeWithRegistryAt(regOK, repo, []string{"pr", "watch", "--pr", "1"}, brokenWriter{err: errors.New("pipe closed")}, &stderr)
		testutil.AssertExitErrCode(t, code, "", stderr.String(), 1, errcode.ErrInternal)

		// 5) Detached HEAD & missing origin & invalid repo config in-process
		repoNoOrigin := testutil.InitTempGitRepo(t)
		stdout.Reset()
		stderr.Reset()
		code = executeWithRegistryAt(regOK, repoNoOrigin, []string{"pr", "watch", "--pr", "1"}, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 1, errcode.ErrForgeUnavailable)

		runGitE2E(t, repoNoOrigin, "checkout", "--detach", "HEAD")
		stdout.Reset()
		stderr.Reset()
		code = executeWithRegistryAt(regOK, repoNoOrigin, []string{"pr", "watch", "--repo", "no7mks/mdf"}, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 2, errcode.ErrInvalidUsage)

		if err := os.MkdirAll(filepath.Join(repoNoOrigin, ".mdf"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoNoOrigin, ".mdf", "config.yaml"), []byte("model: forbidden\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		stdout.Reset()
		stderr.Reset()
		code = executeWithRegistryAt(regOK, repoNoOrigin, []string{"pr", "watch", "--repo", "no7mks/mdf", "--pr", "1"}, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 1, errcode.ErrConfigInvalid)

		// 6) Non-Git dir in-process: missing --repo/--pr -> ERR_NOT_GIT_REPO; valid -> Exit 0
		nonGit := t.TempDir()
		stdout.Reset()
		stderr.Reset()
		code = executeWithRegistryAt(regOK, nonGit, []string{"pr", "watch"}, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 1, errcode.ErrNotGitRepo)

		stdout.Reset()
		stderr.Reset()
		code = executeWithRegistryAt(regOK, nonGit, []string{"pr", "watch", "--repo", "no7mks/mdf", "--pr", "1"}, &stdout, &stderr)
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("non-git --repo --pr failed: code=%d stderr=%q", code, stderr.String())
		}
	})
}

// TestCLIPRWatchInvalidUserConfigAndDefaultWorkDir stays serial because it exercises
// process-level os.Chdir (default empty WorkDir -> os.Getwd() on a temp non-Git dir,
// never touching the real workspace) and t.Setenv("MDF_CONFIG_HOME", ...).
func TestCLIPRWatchInvalidUserConfigAndDefaultWorkDir(t *testing.T) {
	nonGit := t.TempDir()
	chdirForTest(t, nonGit)
	before := testutil.SnapshotDir(t, nonGit)

	reg := NewRegistry()
	reg.Register(newPRCommand(prWatchDeps{
		Runner: cliFakeExecRunner{fn: func(string, url.Values) (forge.ExecResult, error) { return forge.ExecResult{}, nil }},
		Git:    gitprobe.ExecGitRunner{},
		Clock:  &cliFakeClock{now: time.Now()},
	}))

	// Empty WorkDir (os.Getwd()) on pr submit & pr watch -> deterministic ERR_NOT_GIT_REPO with zero writes.
	var stdout, stderr bytes.Buffer
	code := executeWithRegistry(reg, []string{"pr"}, &stdout, &stderr)
	testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 1, errcode.ErrNotGitRepo)
	testutil.AssertRepoUnchanged(t, nonGit, before)

	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistry(reg, []string{"pr", "watch"}, &stdout, &stderr)
	testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 1, errcode.ErrNotGitRepo)
	testutil.AssertRepoUnchanged(t, nonGit, before)

	// Invalid user config via MDF_CONFIG_HOME -> ERR_CONFIG_INVALID with zero writes.
	badUser := t.TempDir()
	if err := os.WriteFile(filepath.Join(badUser, "config.yaml"), []byte("trunk: v4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MDF_CONFIG_HOME", badUser)
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistry(reg, []string{"pr", "watch", "--repo", "no7mks/mdf", "--pr", "1"}, &stdout, &stderr)
	testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 1, errcode.ErrConfigInvalid)
	testutil.AssertRepoUnchanged(t, nonGit, before)
}

// writeGHShim creates a fast pure POSIX sh fake `gh` shim backed by fixtureDir files (0 python startup, 0 network, 0 sleep).
func writeGHShim(t *testing.T, fixtureDir string) string {
	t.Helper()
	binDir := t.TempDir()
	shim := filepath.Join(binDir, "gh")
	script := `#!/bin/sh
FIXTURE_DIR="` + fixtureDir + `"
if [ -f "$FIXTURE_DIR/global.exit" ]; then
  [ -f "$FIXTURE_DIR/global.stdout" ] && cat "$FIXTURE_DIR/global.stdout"
  [ -f "$FIXTURE_DIR/global.stderr" ] && cat "$FIXTURE_DIR/global.stderr" >&2
  exit "$(cat "$FIXTURE_DIR/global.exit")"
fi
endpoint=""
for arg in "$@"; do
  endpoint="$arg"
done
path="${endpoint%%\?*}"
key="$(printf '%s' "$path" | tr '/' '_')"
if [ -f "$FIXTURE_DIR/r_${key}.exit" ]; then
  [ -f "$FIXTURE_DIR/r_${key}.stdout" ] && cat "$FIXTURE_DIR/r_${key}.stdout"
  [ -f "$FIXTURE_DIR/r_${key}.stderr" ] && cat "$FIXTURE_DIR/r_${key}.stderr" >&2
  exit "$(cat "$FIXTURE_DIR/r_${key}.exit")"
fi
case "$path" in
  */check-runs) printf '{"total_count":0,"check_runs":[]}' ;;
  */actions/runs) printf '{"total_count":0,"workflow_runs":[]}' ;;
  */attempts/*/jobs) printf '{"total_count":0,"jobs":[]}' ;;
  */statuses|*/reviews|*/comments) printf '[]' ;;
  *) printf 'gh: Not Found (HTTP 404)\n' >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binDir
}

func writeRoutes(t *testing.T, fixtureDir string, data map[string]any) {
	t.Helper()
	entries, err := os.ReadDir(fixtureDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		_ = os.RemoveAll(filepath.Join(fixtureDir, e.Name()))
	}
	writeOne := func(prefix string, rec map[string]any) {
		exitCode := 0
		if v, ok := rec["exit"].(int); ok {
			exitCode = v
		}
		if err := os.WriteFile(filepath.Join(fixtureDir, prefix+".exit"), []byte(fmt.Sprintf("%d", exitCode)), 0o644); err != nil {
			t.Fatal(err)
		}
		if v, ok := rec["stdout"]; ok && v != nil {
			var b []byte
			if s, ok := v.(string); ok {
				b = []byte(s)
			} else {
				b, err = json.Marshal(v)
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(fixtureDir, prefix+".stdout"), b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if v, ok := rec["stderr"].(string); ok && v != "" {
			if err := os.WriteFile(filepath.Join(fixtureDir, prefix+".stderr"), []byte(v), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if g, ok := data["global"].(map[string]any); ok {
		writeOne("global", g)
	}
	if routes, ok := data["routes"].(map[string]any); ok {
		for path, raw := range routes {
			key := strings.ReplaceAll(path, "/", "_")
			writeOne("r_"+key, raw.(map[string]any))
		}
	}
}

func defaultE2ERoutes(prNum int, headRef string) map[string]any {
	return map[string]any{
		"routes": map[string]any{
			fmt.Sprintf("/repos/no7mks/mdf/pulls/%d", prNum): map[string]any{
				"stdout": map[string]any{
					"number": prNum, "state": "open", "merged": false, "mergeable": true, "mergeable_state": "clean",
					"created_at": testPRTime,
					"head":       map[string]any{"sha": testHeadSHA1, "ref": headRef},
					"base":       map[string]any{"sha": testBaseSHA, "ref": "v4"},
				},
			},
			"/repos/no7mks/mdf/pulls": map[string]any{
				"stdout": []any{map[string]any{
					"number": prNum, "state": "open", "merged": false, "mergeable": true, "mergeable_state": "clean",
					"created_at": testPRTime,
					"head":       map[string]any{"sha": testHeadSHA1, "ref": headRef},
					"base":       map[string]any{"sha": testBaseSHA, "ref": "v4"},
				}},
			},
		},
	}
}

func TestGitPRWatchE2EHandoffFlow(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)
	fixtureDir := t.TempDir()
	ghBinDir := writeGHShim(t, fixtureDir)
	env := []string{"PATH=" + ghBinDir + string(os.PathListSeparator) + os.Getenv("PATH")}

	repo := testutil.InitTempGitRepo(t)
	runGitE2E(t, repo, "remote", "add", "origin", "https://github.com/no7mks/mdf.git")
	runGitE2E(t, repo, "checkout", "-b", "feat/handoff")
	before := testutil.SnapshotDir(t, repo)

	routes := defaultE2ERoutes(5, "feat/handoff")
	routes["routes"].(map[string]any)["/repos/no7mks/mdf/issues/5/comments"] = map[string]any{
		"stdout": []any{map[string]any{
			"id": 77, "user": map[string]any{"login": "reviewer"},
			"body": "please rename var", "updated_at": "2026-12-25T00:02:00Z",
		}},
	}
	writeRoutes(t, fixtureDir, routes)

	// Step 1: immediate comments_updated handoff (0 real sleep).
	code, stdout, stderr := runCLIWithEnv(t, bin, repo, env, "pr", "watch", "--timeout", "120s")
	if code != 0 || stderr != "" {
		t.Fatalf("step 1 failed: code=%d stderr=%q", code, stderr)
	}
	testutil.AssertRepoUnchanged(t, repo, before)

	var env1 struct {
		SchemaVersion string         `json:"schema_version"`
		Command       string         `json:"command"`
		OK            bool           `json:"ok"`
		Data          pr.WatchResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &env1); err != nil {
		t.Fatalf("unmarshal step 1 stdout: %v\n%s", err, stdout)
	}
	if env1.SchemaVersion != "mdf.v4" || env1.Command != "pr watch" || !env1.OK ||
		env1.Data.Status != pr.StatusCommentsUpdated || len(env1.Data.CommentCursor) != 1 {
		t.Fatalf("unexpected step 1 envelope: %+v", env1)
	}

	// Step 2: resume with cursor -> immediate checks_passed (0 real sleep).
	code2, stdout2, stderr2 := runCLIWithEnv(t, bin, repo, env,
		"pr", "watch", "--pr", "5", "--seen-comment", env1.Data.CommentCursor[0],
	)
	if code2 != 0 || stderr2 != "" || !strings.Contains(stdout2, `"status": "checks_passed"`) {
		t.Fatalf("step 2 resume failed: code=%d stdout=%q stderr=%q", code2, stdout2, stderr2)
	}
	testutil.AssertRepoUnchanged(t, repo, before)
}

func TestGitPRWatchPairedNegativesE2E(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)
	newFixture := func(t *testing.T) (string, []string) {
		t.Helper()
		dir := t.TempDir()
		ghDir := writeGHShim(t, dir)
		return dir, []string{"PATH=" + ghDir + string(os.PathListSeparator) + os.Getenv("PATH")}
	}

	// N-2D-1: Invalid usage including detached HEAD without --pr -> ERR_INVALID_USAGE exit 2 -> recover.
	t.Run("N-2D-1 invalid args and detached HEAD recover", func(t *testing.T) {
		t.Parallel()
		fixtureDir, envWithGH := newFixture(t)
		repo := testutil.InitTempGitRepo(t)
		runGitE2E(t, repo, "remote", "add", "origin", "https://github.com/no7mks/mdf.git")
		runGitE2E(t, repo, "checkout", "--detach", "HEAD")
		writeRoutes(t, fixtureDir, defaultE2ERoutes(1, "main"))
		before := testutil.SnapshotDir(t, repo)

		// Step 4A: bare `mdf pr` on detached HEAD is rejected as protected worktree (not invalid usage).
		{
			code, stdout, stderr := runCLIWithEnv(t, bin, repo, envWithGH, "pr")
			testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrWorktreeProtected)
			testutil.AssertRepoUnchanged(t, repo, before)
		}
		for _, args := range [][]string{
			{"pr", "create"},
			{"pr", "watch", "--bogus"},
			{"pr", "watch", "--repo", "../bad"},
			{"pr", "watch", "--repo", "-flag"},
			{"pr", "watch", "--pr", "0"},
			{"pr", "watch", "--head", "deadbeef"},
			{"pr", "watch", "--timeout", "0s"},
			{"pr", "watch", "--interval", "0s"},
			{"pr", "watch", "--origin-run", "-1"},
			{"pr", "watch", "--known-run", "bad"},
			{"pr", "watch"}, // detached HEAD without --pr
		} {
			code, stdout, stderr := runCLIWithEnv(t, bin, repo, envWithGH, args...)
			testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrInvalidUsage)
			testutil.AssertRepoUnchanged(t, repo, before)
		}

		okCode, okOut, okErr := runCLIWithEnv(t, bin, repo, envWithGH, "pr", "watch", "--pr", "1")
		if okCode != 0 || okErr != "" || !strings.Contains(okOut, `"status": "checks_passed"`) {
			t.Fatalf("N-2D-1 recovery failed: code=%d out=%q err=%q", okCode, okOut, okErr)
		}
		testutil.AssertRepoUnchanged(t, repo, before)
	})

	// N-2D-2: Non-Git empty directory -> ERR_NOT_GIT_REPO -> recover with explicit --repo --pr.
	t.Run("N-2D-2 non-git dir recovers with explicit --repo --pr", func(t *testing.T) {
		t.Parallel()
		fixtureDir, envWithGH := newFixture(t)
		dir := t.TempDir()
		writeRoutes(t, fixtureDir, defaultE2ERoutes(1, "main"))
		before := testutil.SnapshotDir(t, dir)

		for _, args := range [][]string{{"pr", "watch"}, {"pr", "watch", "--pr", "1"}} {
			code, stdout, stderr := runCLIWithEnv(t, bin, dir, envWithGH, args...)
			testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrNotGitRepo)
			testutil.AssertRepoUnchanged(t, dir, before)
		}

		// Also verify User-Scope config is validated outside Git repo.
		badUser := t.TempDir()
		if err := os.WriteFile(filepath.Join(badUser, "config.yaml"), []byte("trunk: v4\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr := runCLIWithEnv(t, bin, dir, append(envWithGH, "MDF_CONFIG_HOME="+badUser), "pr", "watch", "--repo", "no7mks/mdf", "--pr", "1")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrConfigInvalid)
		testutil.AssertRepoUnchanged(t, dir, before)

		okCode, okOut, okErr := runCLIWithEnv(t, bin, dir, envWithGH, "pr", "watch", "--repo", "no7mks/mdf", "--pr", "1")
		if okCode != 0 || okErr != "" || !strings.Contains(okOut, `"status": "checks_passed"`) {
			t.Fatalf("N-2D-2 recovery failed: code=%d out=%q err=%q", okCode, okOut, okErr)
		}
		testutil.AssertRepoUnchanged(t, dir, before)
	})

	// N-2D-3: Invalid repo config & half pin -> ERR_CONFIG_INVALID / ERR_PIN_MISMATCH -> fix -> recover.
	t.Run("N-2D-3 config invalid and pin mismatch recover", func(t *testing.T) {
		t.Parallel()
		fixtureDir, envWithGH := newFixture(t)
		repo := testutil.InitTempGitRepo(t)
		runGitE2E(t, repo, "remote", "add", "origin", "https://github.com/no7mks/mdf.git")
		cfgPath := filepath.Join(repo, ".mdf", "config.yaml")
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
			t.Fatal(err)
		}
		writeRoutes(t, fixtureDir, defaultE2ERoutes(1, "main"))

		if err := os.WriteFile(cfgPath, []byte("trunk: v4\nmodel: forbidden\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		before := testutil.SnapshotDir(t, repo)
		code, stdout, stderr := runCLIWithEnv(t, bin, repo, envWithGH, "pr", "watch", "--pr", "1")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrConfigInvalid)
		testutil.AssertRepoUnchanged(t, repo, before)

		if err := os.WriteFile(cfgPath, []byte("mdf_version: v4.0.0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		before2 := testutil.SnapshotDir(t, repo)
		code, stdout, stderr = runCLIWithEnv(t, bin, repo, envWithGH, "pr", "watch", "--pr", "1")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrPinMismatch)
		testutil.AssertRepoUnchanged(t, repo, before2)

		if err := os.WriteFile(cfgPath, []byte("trunk: v4\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		okCode, _, okErr := runCLIWithEnv(t, bin, repo, envWithGH, "pr", "watch", "--pr", "1")
		if okCode != 0 || okErr != "" {
			t.Fatalf("N-2D-3 recovery failed: code=%d err=%q", okCode, okErr)
		}
	})

	// N-2D-4: Unauthenticated / 401 / 403 permission denied -> ERR_FORGE_AUTH (0 retries) -> recover.
	t.Run("N-2D-4 auth errors recover", func(t *testing.T) {
		t.Parallel()
		fixtureDir, envWithGH := newFixture(t)
		repo := testutil.InitTempGitRepo(t)
		runGitE2E(t, repo, "remote", "add", "origin", "https://github.com/no7mks/mdf.git")
		before := testutil.SnapshotDir(t, repo)

		for _, g := range []map[string]any{
			{"exit": 4, "stderr": "please run gh auth login\n"},
			{"exit": 1, "stderr": "gh: Bad credentials (HTTP 401)\n"},
			{"exit": 1, "stderr": "gh: Resource not accessible by integration (HTTP 403)\n"},
		} {
			writeRoutes(t, fixtureDir, map[string]any{"global": g})
			code, stdout, stderr := runCLIWithEnv(t, bin, repo, envWithGH, "pr", "watch", "--pr", "1")
			testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrForgeAuth)
			testutil.AssertRepoUnchanged(t, repo, before)
		}

		writeRoutes(t, fixtureDir, defaultE2ERoutes(1, "main"))
		okCode, _, okErr := runCLIWithEnv(t, bin, repo, envWithGH, "pr", "watch", "--pr", "1")
		if okCode != 0 || okErr != "" {
			t.Fatalf("N-2D-4 recovery failed: code=%d err=%q", okCode, okErr)
		}
		testutil.AssertRepoUnchanged(t, repo, before)
	})

	// N-2D-5b: Missing gh in PATH or missing valid GitHub origin -> ERR_FORGE_UNAVAILABLE (0 sleeps) -> recover.
	t.Run("N-2D-5b missing gh and invalid origin recover", func(t *testing.T) {
		t.Parallel()
		fixtureDir, envWithGH := newFixture(t)
		repo := testutil.InitTempGitRepo(t)
		writeRoutes(t, fixtureDir, defaultE2ERoutes(1, "main"))
		beforeNoOrigin := testutil.SnapshotDir(t, repo)

		// No origin remote yet -> ERR_FORGE_UNAVAILABLE.
		code, stdout, stderr := runCLIWithEnv(t, bin, repo, envWithGH, "pr", "watch", "--pr", "1")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrForgeUnavailable)
		testutil.AssertRepoUnchanged(t, repo, beforeNoOrigin)

		// Configure GitHub origin, then run with isolated PATH containing only git (no gh).
		runGitE2E(t, repo, "remote", "add", "origin", "git@github.com:no7mks/mdf.git")
		gitOnlyDir := t.TempDir()
		realGit, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realGit, filepath.Join(gitOnlyDir, "git")); err != nil {
			t.Fatal(err)
		}
		beforeWithOrigin := testutil.SnapshotDir(t, repo)
		code, stdout, stderr = runCLIWithEnv(t, bin, repo, []string{"PATH=" + gitOnlyDir}, "pr", "watch", "--pr", "1")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrForgeUnavailable)
		testutil.AssertRepoUnchanged(t, repo, beforeWithOrigin)

		// Recovery with gh in PATH.
		okCode, _, okErr := runCLIWithEnv(t, bin, repo, envWithGH, "pr", "watch", "--pr", "1")
		if okCode != 0 || okErr != "" {
			t.Fatalf("N-2D-5b recovery failed: code=%d err=%q", okCode, okErr)
		}
		testutil.AssertRepoUnchanged(t, repo, beforeWithOrigin)
	})

	// N-2D-6: 404 PR / 404 --origin-run / no PR for branch -> ERR_FORGE_NOT_FOUND -> recover.
	t.Run("N-2D-6 not found recovers", func(t *testing.T) {
		t.Parallel()
		fixtureDir, envWithGH := newFixture(t)
		repo := testutil.InitTempGitRepo(t)
		runGitE2E(t, repo, "remote", "add", "origin", "https://github.com/no7mks/mdf.git")
		runGitE2E(t, repo, "checkout", "-b", "feat/n2d6")
		before := testutil.SnapshotDir(t, repo)

		writeRoutes(t, fixtureDir, map[string]any{"routes": map[string]any{"/repos/no7mks/mdf/pulls": map[string]any{"stdout": []any{}}}})
		for _, args := range [][]string{{"pr", "watch", "--pr", "999"}, {"pr", "watch"}} {
			code, stdout, stderr := runCLIWithEnv(t, bin, repo, envWithGH, args...)
			testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrForgeNotFound)
			testutil.AssertRepoUnchanged(t, repo, before)
		}

		writeRoutes(t, fixtureDir, defaultE2ERoutes(1, "feat/n2d6"))
		// Valid PR #1, missing --origin-run 999 -> ERR_FORGE_NOT_FOUND.
		code, stdout, stderr := runCLIWithEnv(t, bin, repo, envWithGH, "pr", "watch", "--pr", "1", "--origin-run", "999")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrForgeNotFound)
		testutil.AssertRepoUnchanged(t, repo, before)

		okCode, _, okErr := runCLIWithEnv(t, bin, repo, envWithGH, "pr", "watch")
		if okCode != 0 || okErr != "" {
			t.Fatalf("N-2D-6 recovery failed: code=%d err=%q", okCode, okErr)
		}
		testutil.AssertRepoUnchanged(t, repo, before)
	})

	// N-2D-7: Truncated pagination & completed check missing conclusion -> ERR_FORGE_RESPONSE -> recover.
	t.Run("N-2D-7 protocol response errors recover", func(t *testing.T) {
		t.Parallel()
		fixtureDir, envWithGH := newFixture(t)
		repo := testutil.InitTempGitRepo(t)
		runGitE2E(t, repo, "remote", "add", "origin", "https://github.com/no7mks/mdf.git")
		before := testutil.SnapshotDir(t, repo)

		// Truncated pagination: total_count 120, only 0 items returned.
		truncRoutes := defaultE2ERoutes(1, "main")
		truncRoutes["routes"].(map[string]any)["/repos/no7mks/mdf/commits/"+testHeadSHA1+"/check-runs"] = map[string]any{
			"stdout": map[string]any{"total_count": 120, "check_runs": []any{}},
		}
		writeRoutes(t, fixtureDir, truncRoutes)
		code, stdout, stderr := runCLIWithEnv(t, bin, repo, envWithGH, "pr", "watch", "--pr", "1")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrForgeResponse)
		testutil.AssertRepoUnchanged(t, repo, before)

		// Completed check-run missing conclusion.
		noConclRoutes := defaultE2ERoutes(1, "main")
		noConclRoutes["routes"].(map[string]any)["/repos/no7mks/mdf/commits/"+testHeadSHA1+"/check-runs"] = map[string]any{
			"stdout": map[string]any{
				"total_count": 1,
				"check_runs":  []any{map[string]any{"id": 1, "name": "broken", "status": "completed", "conclusion": ""}},
			},
		}
		writeRoutes(t, fixtureDir, noConclRoutes)
		code, stdout, stderr = runCLIWithEnv(t, bin, repo, envWithGH, "pr", "watch", "--pr", "1")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrForgeResponse)
		testutil.AssertRepoUnchanged(t, repo, before)

		// Recovery with clean fixture.
		writeRoutes(t, fixtureDir, defaultE2ERoutes(1, "main"))
		okCode, _, okErr := runCLIWithEnv(t, bin, repo, envWithGH, "pr", "watch", "--pr", "1")
		if okCode != 0 || okErr != "" {
			t.Fatalf("N-2D-7 recovery failed: code=%d err=%q", okCode, okErr)
		}
		testutil.AssertRepoUnchanged(t, repo, before)
	})
}

func TestPRWatchStaleHeadRegressionMatrix(t *testing.T) {
	isolateUserConfig(t)

	const (
		oldSHA   = "1111111111111111111111111111111111111101"
		newSHA   = "2222222222222222222222222222222222222202"
		mergeSHA = "3333333333333333333333333333333333333303"
	)

	okJSON := func(v any) forge.ExecResult {
		b, _ := json.Marshal(v)
		return forge.ExecResult{ExitCode: 0, Stdout: b}
	}

	// 1) PR #122 + CE1/S5: Stale failed pull_request (1000), stale source-branch PRT (1001), AND stale unanchored
	// base-branch PRT (1002) with drifted pull_requests must be rejected, while Channel 3a-anchored base-branch PRT (2005)
	// is preserved across ALL polls (including Poll 3 post-merge).
	for _, withKnown := range []bool{false, true} {
		name := "stale_failure_drifted_pr_head_without_known_run"
		if withKnown {
			name = "stale_failure_drifted_pr_head_with_known_run"
		}
		t.Run(name, func(t *testing.T) {
			work := t.TempDir()
			chdirForTest(t, work)
			before := testutil.SnapshotDir(t, work)

			clk := &cliFakeClock{now: time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)}
			poll := 0
			oldRunLookupCount := 0
			runner := cliFakeExecRunner{fn: func(path string, q url.Values) (forge.ExecResult, error) {
				switch path {
				case "/repos/example/repo/pulls/122":
					poll++
					merged := poll >= 3
					state := "open"
					mc := ""
					if merged {
						state = "closed"
						mc = mergeSHA
					}
					return okJSON(map[string]any{
						"number": 122, "state": state, "merged": merged, "merge_commit_sha": mc,
						"mergeable": true, "mergeable_state": "clean", "created_at": testPRTime,
						"head": map[string]any{"sha": newSHA, "ref": "feat/branch", "repo": map[string]any{"full_name": "example/repo"}},
						"base": map[string]any{"sha": testBaseSHA, "ref": "v4", "repo": map[string]any{"full_name": "example/repo"}},
					}), nil
				case "/repos/example/repo/commits/" + newSHA + "/check-runs":
					st, concl := "queued", ""
					if poll >= 2 {
						st, concl = "completed", "success"
					}
					return okJSON(map[string]any{
						"total_count": 3,
						"check_runs": []any{
							map[string]any{
								"id": 201, "name": "test", "status": "completed", "conclusion": "success",
								"app":         map[string]any{"slug": "github-actions"},
								"details_url": "https://github.com/example/repo/actions/runs/2000/job/201",
								"check_suite": map[string]any{"id": 9200},
							},
							map[string]any{
								"id": 202, "name": "auto-merge", "status": st, "conclusion": concl,
								"app":         map[string]any{"slug": "github-actions"},
								"details_url": "https://github.com/example/repo/actions/runs/2000/job/202",
								"check_suite": map[string]any{"id": 9200},
							},
							// Legitimate base-branch PRT 2005 is anchored on commits/<newSHA>/check-runs (Channel 3a).
							map[string]any{
								"id": 205, "name": "base-triage", "status": "completed", "conclusion": "success",
								"app":         map[string]any{"slug": "github-actions"},
								"details_url": "https://github.com/example/repo/actions/runs/2005/job/205",
								"check_suite": map[string]any{"id": 9205},
							},
						},
					}), nil
				case "/repos/example/repo/actions/runs":
					newRunStatus, newRunConcl := "queued", ""
					if poll >= 2 {
						newRunStatus, newRunConcl = "completed", "success"
					}
					driftedPRs := []any{map[string]any{"number": 122, "head": map[string]any{"sha": newSHA}}}
					if poll >= 3 {
						driftedPRs = []any{}
					}
					newRun := map[string]any{
						"id": 2000, "name": "CI", "path": ".github/workflows/ci.yml",
						"event": "pull_request", "status": newRunStatus, "conclusion": newRunConcl,
						"run_attempt": 1, "head_branch": "feat/branch", "head_sha": newSHA,
						"check_suite_id": 9200, "pull_requests": driftedPRs,
					}
					oldFailedRun := map[string]any{
						"id": 1000, "name": "CI", "path": ".github/workflows/ci.yml",
						"event": "pull_request", "status": "completed", "conclusion": "failure",
						"run_attempt": 1, "head_branch": "feat/branch", "head_sha": oldSHA,
						"check_suite_id": 9100, "pull_requests": driftedPRs,
					}
					oldHeadBranchPRT := map[string]any{
						"id": 1001, "name": "Triage", "path": ".github/workflows/triage.yml",
						"event": "pull_request_target", "status": "completed", "conclusion": "failure",
						"run_attempt": 1, "head_branch": "feat/branch", "head_sha": oldSHA,
						"check_suite_id": 9101, "pull_requests": driftedPRs,
					}
					staleUnanchoredBasePRT := map[string]any{
						"id": 1002, "name": "StaleBaseTriage", "path": ".github/workflows/base-triage.yml",
						"event": "pull_request_target", "status": "completed", "conclusion": "failure",
						"run_attempt": 1, "head_branch": "v4", "head_sha": testBaseSHA,
						"check_suite_id": 9102, "pull_requests": driftedPRs,
					}
					anchoredBaseBranchPRT := map[string]any{
						"id": 2005, "name": "BaseTriage", "path": ".github/workflows/base-triage.yml",
						"event": "pull_request_target", "status": "completed", "conclusion": "success",
						"run_attempt": 1, "head_branch": "v4", "head_sha": testBaseSHA,
						"check_suite_id": 9205, "pull_requests": driftedPRs,
					}
					if q.Get("head_sha") == newSHA {
						return okJSON(map[string]any{"total_count": 1, "workflow_runs": []any{newRun}}), nil
					}
					if q.Get("event") == "pull_request" && q.Get("branch") == "feat/branch" {
						return okJSON(map[string]any{"total_count": 2, "workflow_runs": []any{oldFailedRun, newRun}}), nil
					}
					if q.Get("event") == "pull_request_target" && q.Get("branch") == "v4" {
						if poll >= 3 {
							return okJSON(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
						}
						return okJSON(map[string]any{"total_count": 3, "workflow_runs": []any{oldHeadBranchPRT, staleUnanchoredBasePRT, anchoredBaseBranchPRT}}), nil
					}
					return okJSON(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
				case "/repos/example/repo/actions/runs/1000", "/repos/example/repo/actions/runs/1002":
					oldRunLookupCount++
					id := 1000
					ev, hb, hs := "pull_request", "feat/branch", oldSHA
					if strings.HasSuffix(path, "/1002") {
						id, ev, hb, hs = 1002, "pull_request_target", "v4", testBaseSHA
					}
					return okJSON(map[string]any{
						"id": id, "name": "Stale", "event": ev, "status": "completed", "conclusion": "failure",
						"run_attempt": 1, "head_branch": hb, "head_sha": hs,
						"pull_requests": []any{map[string]any{"number": 122, "head": map[string]any{"sha": newSHA}}},
					}), nil
				case "/repos/example/repo/actions/runs/2000":
					newRunStatus, newRunConcl := "queued", ""
					if poll >= 2 {
						newRunStatus, newRunConcl = "completed", "success"
					}
					return okJSON(map[string]any{
						"id": 2000, "name": "CI", "path": ".github/workflows/ci.yml",
						"event": "pull_request", "status": newRunStatus, "conclusion": newRunConcl,
						"run_attempt": 1, "head_branch": "feat/branch", "head_sha": newSHA,
						"check_suite_id": 9200, "pull_requests": []any{},
					}), nil
				case "/repos/example/repo/actions/runs/2000/attempts/1/jobs":
					st, concl := "queued", ""
					if poll >= 2 {
						st, concl = "completed", "success"
					}
					return okJSON(map[string]any{
						"total_count": 2,
						"jobs": []any{
							map[string]any{"id": 201, "name": "test", "status": "completed", "conclusion": "success"},
							map[string]any{"id": 202, "name": "auto-merge", "status": st, "conclusion": concl},
						},
					}), nil
				case "/repos/example/repo/actions/runs/2005":
					return okJSON(map[string]any{
						"id": 2005, "name": "BaseTriage", "path": ".github/workflows/base-triage.yml",
						"event": "pull_request_target", "status": "completed", "conclusion": "success",
						"run_attempt": 1, "head_branch": "v4", "head_sha": testBaseSHA,
						"check_suite_id": 9205, "pull_requests": []any{},
					}), nil
				case "/repos/example/repo/actions/runs/2005/attempts/1/jobs":
					return okJSON(map[string]any{
						"total_count": 1,
						"jobs":        []any{map[string]any{"id": 205, "name": "base-triage", "status": "completed", "conclusion": "success"}},
					}), nil
				case "/repos/example/repo/actions/runs/1000/attempts/1/jobs",
					"/repos/example/repo/actions/runs/1001/attempts/1/jobs",
					"/repos/example/repo/actions/runs/1002/attempts/1/jobs":
					return okJSON(map[string]any{
						"total_count": 1,
						"jobs":        []any{map[string]any{"id": 101, "name": "stale-fail", "status": "completed", "conclusion": "failure"}},
					}), nil
				default:
					return okJSON([]any{}), nil
				}
			}}

			reg := NewRegistry()
			reg.Register(newPRCommand(prWatchDeps{Runner: runner, Git: gitprobe.ExecGitRunner{}, Clock: clk}))
			args := []string{"pr", "watch", "--pr", "122", "--repo", "example/repo", "--head", newSHA, "--wait-merge", "--require-checks"}
			if withKnown {
				args = append(args, "--known-run", "1000:1", "--known-run", "1002:1")
			}
			var stdout, stderr bytes.Buffer
			code := executeWithRegistry(reg, args, &stdout, &stderr)
			if code != 0 || stderr.Len() != 0 {
				t.Fatalf("watch failed: code=%d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
			}
			var env struct {
				Data pr.WatchResult `json:"data"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
				t.Fatal(err)
			}
			if env.Data.Status != pr.StatusMerged || env.Data.Polls != 3 {
				t.Fatalf("got status=%q polls=%d, want merged/3 (full=%+v)", env.Data.Status, env.Data.Polls, env.Data)
			}
			for _, ch := range env.Data.Checks {
				if ch.RunID == 1000 || ch.RunID == 1001 || ch.RunID == 1002 {
					t.Fatalf("stale run %d leaked into Checks: %+v", ch.RunID, ch)
				}
			}
			if !reflect.DeepEqual(env.Data.KnownRuns, []string{"2000:1", "2005:1"}) {
				t.Fatalf("KnownRuns = %v, want [2000:1 2005:1]", env.Data.KnownRuns)
			}
			if withKnown && oldRunLookupCount != 2 {
				t.Fatalf("expected stale --known-run 1000 & 1002 to be looked up once on poll 1 then pruned (got %d lookups)", oldRunLookupCount)
			}
			testutil.AssertRepoUnchanged(t, work, before)
		})
	}

	// 2) FakeClock Counterexample for CE1 & CE4: Old IG entry (00:05) + old downstream dispatch (00:06) must NOT
	// unlock current IG entry (00:10); watch waits [15s, 30s] via FakeClock until new downstream (00:11) finishes,
	// while keeping --origin-run 50 and pruning stale --known-run 100:1 / 102:1.
	t.Run("CE1_CE4_IG_window_waits_for_current_downstream_via_FakeClock", func(t *testing.T) {
		work := t.TempDir()
		chdirForTest(t, work)
		before := testutil.SnapshotDir(t, work)

		clk := &cliFakeClock{now: time.Date(2026, 12, 25, 0, 10, 5, 0, time.UTC)}
		poll := 0
		runner := cliFakeExecRunner{fn: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/example/repo/pulls/124":
				poll++
				return okJSON(map[string]any{
					"number": 124, "state": "open", "merged": false,
					"mergeable": true, "mergeable_state": "clean", "created_at": testPRTime,
					"head": map[string]any{"sha": newSHA, "ref": "feat/ig", "repo": map[string]any{"full_name": "example/repo"}},
					"base": map[string]any{"sha": testBaseSHA, "ref": "v4", "repo": map[string]any{"full_name": "example/repo"}},
				}), nil
			case "/repos/example/repo/commits/" + newSHA + "/check-runs":
				return okJSON(map[string]any{"total_count": 0, "check_runs": []any{}}), nil
			case "/repos/example/repo/actions/runs":
				if q.Get("head_sha") == newSHA {
					return okJSON(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{map[string]any{
							"id": 200, "workflow_id": 500, "name": "IG",
							"path":  ".github/workflows/integration-gate-checks.yml",
							"event": "pull_request_target", "status": "completed", "conclusion": "success",
							"run_attempt": 1, "head_branch": "feat/ig", "head_sha": newSHA,
							"created_at": "2026-12-25T00:10:00Z", "pull_requests": []any{},
						}},
					}), nil
				}
				if q.Get("event") == "pull_request_target" {
					return okJSON(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{map[string]any{
							"id": 100, "workflow_id": 500, "name": "IG",
							"path":  ".github/workflows/integration-gate-checks.yml",
							"event": "pull_request_target", "status": "completed", "conclusion": "success",
							"run_attempt": 1, "head_branch": "v4", "head_sha": testBaseSHA,
							"created_at":    "2026-12-25T00:05:00Z",
							"pull_requests": []any{map[string]any{"number": 124, "head": map[string]any{"sha": newSHA}}},
						}},
					}), nil
				}
				if q.Get("event") == "workflow_dispatch" {
					runs := []any{
						map[string]any{
							"id": 102, "workflow_id": 500, "name": "IG",
							"path": ".github/workflows/integration-gate-checks.yml", "event": "workflow_dispatch",
							"display_title": "PR #124 → v4 · Verification Requested",
							"status":        "completed", "conclusion": "success",
							"run_attempt": 1, "head_branch": "v4", "head_sha": testBaseSHA,
							"created_at": "2026-12-25T00:06:00Z", "pull_requests": []any{},
						},
					}
					if poll == 2 {
						runs = append(runs, map[string]any{
							"id": 201, "workflow_id": 500, "name": "IG",
							"path": ".github/workflows/integration-gate-checks.yml", "event": "workflow_dispatch",
							"display_title": "PR #124 → v4 · Verification Requested",
							"status":        "in_progress", "conclusion": "",
							"run_attempt": 1, "head_branch": "v4", "head_sha": testBaseSHA,
							"created_at": "2026-12-25T00:11:00Z", "pull_requests": []any{},
						})
					} else if poll >= 3 {
						runs = append(runs, map[string]any{
							"id": 201, "workflow_id": 500, "name": "IG",
							"path": ".github/workflows/integration-gate-checks.yml", "event": "workflow_dispatch",
							"display_title": "PR #124 → v4 · Verification Requested",
							"status":        "completed", "conclusion": "success",
							"run_attempt": 1, "head_branch": "v4", "head_sha": testBaseSHA,
							"created_at": "2026-12-25T00:11:00Z", "pull_requests": []any{},
						})
					}
					return okJSON(map[string]any{"total_count": len(runs), "workflow_runs": runs}), nil
				}
				return okJSON(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
			case "/repos/example/repo/actions/runs/50":
				return okJSON(map[string]any{
					"id": 50, "name": "Open PR", "path": ".github/workflows/open-pr.yml",
					"event": "workflow_dispatch", "status": "completed", "conclusion": "success",
					"run_attempt": 1, "head_sha": testBaseSHA, "pull_requests": []any{},
				}), nil
			case "/repos/example/repo/actions/runs/100":
				return okJSON(map[string]any{
					"id": 100, "workflow_id": 500, "path": ".github/workflows/integration-gate-checks.yml",
					"event": "pull_request_target", "status": "completed", "conclusion": "success",
					"run_attempt": 1, "head_branch": "v4", "head_sha": testBaseSHA,
					"created_at":    "2026-12-25T00:05:00Z",
					"pull_requests": []any{map[string]any{"number": 124, "head": map[string]any{"sha": newSHA}}},
				}), nil
			case "/repos/example/repo/actions/runs/102":
				return okJSON(map[string]any{
					"id": 102, "workflow_id": 500, "path": ".github/workflows/integration-gate-checks.yml",
					"event": "workflow_dispatch", "display_title": "PR #124 → v4 · Verification Requested",
					"status": "completed", "conclusion": "success",
					"run_attempt": 1, "head_branch": "v4", "head_sha": testBaseSHA,
					"created_at": "2026-12-25T00:06:00Z", "pull_requests": []any{},
				}), nil
			case "/repos/example/repo/actions/runs/100/attempts/1/jobs",
				"/repos/example/repo/actions/runs/200/attempts/1/jobs":
				return okJSON(map[string]any{"total_count": 1, "jobs": []any{map[string]any{"id": 1, "name": "ig-entry", "status": "completed", "conclusion": "success"}}}), nil
			case "/repos/example/repo/actions/runs/50/attempts/1/jobs",
				"/repos/example/repo/actions/runs/102/attempts/1/jobs",
				"/repos/example/repo/actions/runs/201/attempts/1/jobs":
				return okJSON(map[string]any{"total_count": 0, "jobs": []any{}}), nil
			default:
				return okJSON([]any{}), nil
			}
		}}

		reg := NewRegistry()
		reg.Register(newPRCommand(prWatchDeps{Runner: runner, Git: gitprobe.ExecGitRunner{}, Clock: clk}))
		var stdout, stderr bytes.Buffer
		code := executeWithRegistry(reg, []string{
			"pr", "watch", "--pr", "124", "--repo", "example/repo", "--origin-run", "50", "--known-run", "100:1", "--known-run", "102:1",
		}, &stdout, &stderr)
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("unexpected error: code=%d stderr=%q", code, stderr.String())
		}
		var env struct {
			Data pr.WatchResult `json:"data"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		if env.Data.Status != pr.StatusChecksPassed || env.Data.Polls != 3 {
			t.Fatalf("got status=%q polls=%d, want checks_passed/3", env.Data.Status, env.Data.Polls)
		}
		if !reflect.DeepEqual(clk.sleeps, []time.Duration{15 * time.Second, 30 * time.Second}) {
			t.Fatalf("sleeps = %v, want [15s 30s]", clk.sleeps)
		}
		if !reflect.DeepEqual(env.Data.KnownRuns, []string{"50:1", "200:1", "201:1"}) {
			t.Fatalf("KnownRuns = %v, want [50:1 200:1 201:1]", env.Data.KnownRuns)
		}
		testutil.AssertRepoUnchanged(t, work, before)
	})

	// 3) FakeClock Counterexample for CE2: Same-name fork PR (forker/repo:v4 -> example/repo:v4) rejects drifted
	// old fork PRT AND upstream same-SHA run, waiting via FakeClock until fork's current-head run completes.
	t.Run("CE2_same_name_fork_waits_and_rejects_drifted_and_upstream_runs_via_FakeClock", func(t *testing.T) {
		work := t.TempDir()
		chdirForTest(t, work)
		before := testutil.SnapshotDir(t, work)

		clk := &cliFakeClock{now: time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)}
		poll := 0
		runner := cliFakeExecRunner{fn: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/example/repo/pulls/125":
				poll++
				return okJSON(map[string]any{
					"number": 125, "state": "open", "merged": false,
					"mergeable": true, "mergeable_state": "clean", "created_at": testPRTime,
					"head": map[string]any{"sha": newSHA, "ref": "v4", "repo": map[string]any{"full_name": "forker/repo"}},
					"base": map[string]any{"sha": testBaseSHA, "ref": "v4", "repo": map[string]any{"full_name": "example/repo"}},
				}), nil
			case "/repos/example/repo/commits/" + newSHA + "/check-runs":
				return okJSON(map[string]any{"total_count": 0, "check_runs": []any{}}), nil
			case "/repos/example/repo/actions/runs":
				if q.Get("head_sha") == newSHA {
					runs := []any{
						// Upstream push run at same SHA -> wrong repo, MUST NOT false-green poll 1!
						map[string]any{
							"id": 301, "name": "Upstream", "event": "push", "status": "completed", "conclusion": "success",
							"run_attempt": 1, "head_branch": "v4", "head_sha": newSHA,
							"head_repository": map[string]any{"full_name": "example/repo"},
						},
					}
					if poll >= 2 {
						runs = append(runs, map[string]any{
							"id": 302, "name": "ForkCI", "event": "pull_request_target", "status": "completed", "conclusion": "success",
							"run_attempt": 1, "head_branch": "v4", "head_sha": newSHA,
							"head_repository": map[string]any{"full_name": "forker/repo"},
						})
					}
					return okJSON(map[string]any{"total_count": len(runs), "workflow_runs": runs}), nil
				}
				if q.Get("event") == "pull_request_target" {
					return okJSON(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{map[string]any{
							"id": 300, "name": "OldForkPRT", "event": "pull_request_target", "status": "completed", "conclusion": "failure",
							"run_attempt": 1, "head_branch": "v4", "head_sha": oldSHA,
							"head_repository": map[string]any{"full_name": "forker/repo"},
							"pull_requests":   []any{map[string]any{"number": 125, "head": map[string]any{"sha": newSHA}}},
						}},
					}), nil
				}
				return okJSON(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
			case "/repos/example/repo/actions/runs/300/attempts/1/jobs",
				"/repos/example/repo/actions/runs/301/attempts/1/jobs",
				"/repos/example/repo/actions/runs/302/attempts/1/jobs":
				return okJSON(map[string]any{"total_count": 0, "jobs": []any{}}), nil
			default:
				return okJSON([]any{}), nil
			}
		}}

		reg := NewRegistry()
		reg.Register(newPRCommand(prWatchDeps{Runner: runner, Git: gitprobe.ExecGitRunner{}, Clock: clk}))
		var stdout, stderr bytes.Buffer
		code := executeWithRegistry(reg, []string{"pr", "watch", "--pr", "125", "--repo", "example/repo", "--require-checks"}, &stdout, &stderr)
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("unexpected error: code=%d stderr=%q", code, stderr.String())
		}
		var env struct {
			Data pr.WatchResult `json:"data"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		if env.Data.Status != pr.StatusChecksPassed || env.Data.Polls != 2 {
			t.Fatalf("got status=%q polls=%d, want checks_passed/2", env.Data.Status, env.Data.Polls)
		}
		if !reflect.DeepEqual(clk.sleeps, []time.Duration{15 * time.Second}) {
			t.Fatalf("sleeps = %v, want [15s]", clk.sleeps)
		}
		if !reflect.DeepEqual(env.Data.KnownRuns, []string{"302:1"}) {
			t.Fatalf("KnownRuns = %v, want [302:1]", env.Data.KnownRuns)
		}
		testutil.AssertRepoUnchanged(t, work, before)
	})

	// 4) Stale green check (drifted in Channel 2 AND passed via --known-run) must NOT cause false green
	// when new head has no checks yet under --require-checks, must NOT mask new head failure, and without
	// --require-checks true empty set passes through in 0ms without stale KnownRuns.
	t.Run("stale_green_window_protection_and_true_empty_set_passthrough", func(t *testing.T) {
		work := t.TempDir()
		chdirForTest(t, work)
		before := testutil.SnapshotDir(t, work)

		clk := &cliFakeClock{now: time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)}
		poll := 0
		runner := cliFakeExecRunner{fn: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/example/repo/pulls/123":
				poll++
				return okJSON(map[string]any{
					"number": 123, "state": "open", "merged": false,
					"mergeable": true, "mergeable_state": "clean", "created_at": testPRTime,
					"head": map[string]any{"sha": newSHA, "ref": "feat/branch"},
					"base": map[string]any{"sha": testBaseSHA, "ref": "v4"},
				}), nil
			case "/repos/example/repo/commits/" + newSHA + "/check-runs":
				return okJSON(map[string]any{"total_count": 0, "check_runs": []any{}}), nil
			case "/repos/example/repo/actions/runs":
				oldGreen := map[string]any{
					"id": 1000, "name": "CI", "event": "pull_request", "status": "completed", "conclusion": "success",
					"run_attempt": 1, "head_branch": "feat/branch", "head_sha": oldSHA,
					"pull_requests": []any{map[string]any{"number": 123, "head": map[string]any{"sha": newSHA}}},
				}
				if q.Get("head_sha") == newSHA {
					if poll == 1 {
						return okJSON(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
					}
					st, concl := "in_progress", ""
					if poll >= 3 {
						st, concl = "completed", "failure"
					}
					return okJSON(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{map[string]any{
							"id": 2001, "name": "CI", "event": "pull_request", "status": st, "conclusion": concl,
							"run_attempt": 1, "head_branch": "feat/branch", "head_sha": newSHA,
						}},
					}), nil
				}
				if q.Get("event") == "pull_request" {
					return okJSON(map[string]any{"total_count": 1, "workflow_runs": []any{oldGreen}}), nil
				}
				return okJSON(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
			case "/repos/example/repo/actions/runs/1000":
				return okJSON(map[string]any{
					"id": 1000, "name": "CI", "event": "pull_request", "status": "completed", "conclusion": "success",
					"run_attempt": 1, "head_branch": "feat/branch", "head_sha": oldSHA,
					"pull_requests": []any{map[string]any{"number": 123, "head": map[string]any{"sha": newSHA}}},
				}), nil
			case "/repos/example/repo/actions/runs/2001/attempts/1/jobs":
				if poll == 2 {
					return okJSON(map[string]any{"total_count": 0, "jobs": []any{}}), nil
				}
				return okJSON(map[string]any{
					"total_count": 1,
					"jobs":        []any{map[string]any{"id": 2011, "name": "unit", "status": "completed", "conclusion": "failure"}},
				}), nil
			case "/repos/example/repo/actions/runs/1000/attempts/1/jobs":
				return okJSON(map[string]any{"total_count": 0, "jobs": []any{}}), nil
			default:
				return okJSON([]any{}), nil
			}
		}}

		reg := NewRegistry()
		reg.Register(newPRCommand(prWatchDeps{Runner: runner, Git: gitprobe.ExecGitRunner{}, Clock: clk}))
		var stdout, stderr bytes.Buffer
		code := executeWithRegistry(reg, []string{
			"pr", "watch", "--pr", "123", "--repo", "example/repo", "--require-checks", "--known-run", "1000:1",
		}, &stdout, &stderr)
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("unexpected error: code=%d stderr=%q", code, stderr.String())
		}
		var env struct {
			Data pr.WatchResult `json:"data"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		if env.Data.Status != pr.StatusCIFailed || env.Data.Polls != 3 {
			t.Fatalf("got status=%q polls=%d, want ci_failed/3 (sleeps=%v)", env.Data.Status, env.Data.Polls, clk.sleeps)
		}
		if !reflect.DeepEqual(clk.sleeps, []time.Duration{15 * time.Second, 30 * time.Second}) {
			t.Fatalf("sleeps = %v, want [15s 30s]", clk.sleeps)
		}

		// True empty set pass-through (no --require-checks) when poll=1 returns 0 current-head checks: 0 sleeps, KnownRuns=nil.
		poll = 0
		clk.sleeps = nil
		stdout.Reset()
		stderr.Reset()
		codeEmpty := executeWithRegistry(reg, []string{
			"pr", "watch", "--pr", "123", "--repo", "example/repo", "--known-run", "1000:1",
		}, &stdout, &stderr)
		if codeEmpty != 0 || stderr.Len() != 0 {
			t.Fatalf("empty pass-through error: code=%d stderr=%q", codeEmpty, stderr.String())
		}
		var envEmpty struct {
			Data pr.WatchResult `json:"data"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &envEmpty); err != nil {
			t.Fatal(err)
		}
		if envEmpty.Data.Status != pr.StatusChecksPassed || envEmpty.Data.Polls != 1 || len(clk.sleeps) != 0 || len(envEmpty.Data.KnownRuns) != 0 {
			t.Fatalf("empty set pass-through mismatch: %+v sleeps=%v", envEmpty.Data, clk.sleeps)
		}
		testutil.AssertRepoUnchanged(t, work, before)
	})

	// 5) Same-head rerun (attempt 1 -> attempt 2) succeeds via FakeClock while stale old-head --known-run is pruned on poll 1.
	t.Run("rerun_higher_attempt_succeeds_while_pruning_stale_old_head_known_run", func(t *testing.T) {
		work := t.TempDir()
		chdirForTest(t, work)
		before := testutil.SnapshotDir(t, work)

		clk := &cliFakeClock{now: time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)}
		poll := 0
		oldLookups := 0
		runner := cliFakeExecRunner{fn: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/example/repo/pulls/126":
				poll++
				return okJSON(map[string]any{
					"number": 126, "state": "open", "merged": false,
					"mergeable": true, "mergeable_state": "clean", "created_at": testPRTime,
					"head": map[string]any{"sha": newSHA, "ref": "feat/rerun", "repo": map[string]any{"full_name": "example/repo"}},
					"base": map[string]any{"sha": testBaseSHA, "ref": "v4", "repo": map[string]any{"full_name": "example/repo"}},
				}), nil
			case "/repos/example/repo/commits/" + newSHA + "/check-runs":
				return okJSON(map[string]any{"total_count": 0, "check_runs": []any{}}), nil
			case "/repos/example/repo/actions/runs":
				if q.Get("head_sha") == newSHA {
					attempt, st, concl := 2, "in_progress", ""
					if poll >= 2 {
						st, concl = "completed", "success"
					}
					return okJSON(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{map[string]any{
							"id": 2002, "name": "CI", "event": "pull_request", "status": st, "conclusion": concl,
							"run_attempt": attempt, "head_branch": "feat/rerun", "head_sha": newSHA,
						}},
					}), nil
				}
				return okJSON(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
			case "/repos/example/repo/actions/runs/1000":
				oldLookups++
				return okJSON(map[string]any{
					"id": 1000, "name": "OldCI", "event": "pull_request", "status": "completed", "conclusion": "failure",
					"run_attempt": 1, "head_branch": "feat/rerun", "head_sha": oldSHA,
					"pull_requests": []any{map[string]any{"number": 126, "head": map[string]any{"sha": newSHA}}},
				}), nil
			case "/repos/example/repo/actions/runs/2002/attempts/2/jobs":
				if poll == 1 {
					return okJSON(map[string]any{"total_count": 1, "jobs": []any{map[string]any{"id": 22, "name": "unit", "status": "in_progress", "conclusion": ""}}}), nil
				}
				return okJSON(map[string]any{"total_count": 1, "jobs": []any{map[string]any{"id": 22, "name": "unit", "status": "completed", "conclusion": "success"}}}), nil
			case "/repos/example/repo/actions/runs/2002/attempts/1/jobs":
				return okJSON(map[string]any{"total_count": 1, "jobs": []any{map[string]any{"id": 21, "name": "unit", "status": "completed", "conclusion": "failure"}}}), nil
			case "/repos/example/repo/actions/runs/1000/attempts/1/jobs":
				return okJSON(map[string]any{"total_count": 1, "jobs": []any{map[string]any{"id": 11, "name": "old", "status": "completed", "conclusion": "failure"}}}), nil
			default:
				return okJSON([]any{}), nil
			}
		}}

		reg := NewRegistry()
		reg.Register(newPRCommand(prWatchDeps{Runner: runner, Git: gitprobe.ExecGitRunner{}, Clock: clk}))
		var stdout, stderr bytes.Buffer
		code := executeWithRegistry(reg, []string{
			"pr", "watch", "--pr", "126", "--repo", "example/repo", "--known-run", "1000:1", "--known-run", "2002:1",
		}, &stdout, &stderr)
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("unexpected error: code=%d stderr=%q", code, stderr.String())
		}
		var env struct {
			Data pr.WatchResult `json:"data"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		if env.Data.Status != pr.StatusChecksPassed || env.Data.Polls != 2 {
			t.Fatalf("got status=%q polls=%d, want checks_passed/2", env.Data.Status, env.Data.Polls)
		}
		if !reflect.DeepEqual(env.Data.KnownRuns, []string{"2002:2"}) {
			t.Fatalf("KnownRuns = %v, want [2002:2]", env.Data.KnownRuns)
		}
		if oldLookups != 1 {
			t.Fatalf("old --known-run 1000 lookups = %d, want 1", oldLookups)
		}
		testutil.AssertRepoUnchanged(t, work, before)
	})
}

type glabFuncExecRunner func(name string, args ...string) (forge.ExecResult, error)

func (f glabFuncExecRunner) Run(_ context.Context, _ string, _ []string, _ []byte, name string, args ...string) (forge.ExecResult, error) {
	return f(name, args...)
}

func TestCLIPRWatchGitLabPipelines(t *testing.T) {
	t.Parallel()
	const (
		headSHA   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		mergedSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		pipeURL   = "https://gitlab.com/org/app/-/pipelines/42"
	)

	glResp := func(status int, body string) (forge.ExecResult, error) {
		return forge.ExecResult{
			ExitCode: 0,
			Stdout:   []byte(fmt.Sprintf("HTTP/1.1 %d Status\r\nX-Next-Page: \r\n\r\n%s", status, body)),
		}, nil
	}

	runWatch := func(runner forge.ExecRunner, clk *cliFakeClock, extra ...string) (int, pr.WatchResult, string) {
		reg := NewRegistry()
		reg.Register(newPRCommand(prWatchDeps{Runner: runner, Git: gitprobe.ExecGitRunner{}, Clock: clk}))
		var stdout, stderr bytes.Buffer
		args := append([]string{"pr", "watch", "--repo", "gitlab.com/org/app", "--pr", "12"}, extra...)
		code := executeWithRegistryAt(reg, t.TempDir(), args, &stdout, &stderr)
		if code != 0 {
			if stdout.Len() != 0 {
				t.Fatalf("error path must keep stdout empty, got %q", stdout.String())
			}
			return code, pr.WatchResult{}, stderr.String()
		}
		var env struct {
			Data pr.WatchResult `json:"data"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatalf("unmarshal watch result: %v\nraw:\n%s", err, stdout.String())
		}
		return code, env.Data, stderr.String()
	}

	// 1) head_pipeline failed + empty statuses without --require-checks -> ci_failed.
	t.Run("head_pipeline_failed_empty_statuses", func(t *testing.T) {
		t.Parallel()
		runner := glabFuncExecRunner(func(name string, args ...string) (forge.ExecResult, error) {
			if name != "glab" {
				t.Fatalf("expected glab, got %q", name)
			}
			ep := args[len(args)-1]
			switch {
			case ep == "projects/org%2Fapp/merge_requests/12":
				return glResp(200, fmt.Sprintf(`{"iid":12,"state":"opened","source_branch":"feat/gl","target_branch":"v4","sha":%q,"source_project_id":1,"target_project_id":1,"head_pipeline":{"id":42,"project_id":1,"sha":%q,"ref":"feat/gl","status":"failed","source":"push","web_url":%q}}`, headSHA, headSHA, pipeURL))
			default:
				return glResp(200, `[]`)
			}
		})
		code, res, errS := runWatch(runner, &cliFakeClock{now: time.Now()})
		if code != 0 || errS != "" || res.Status != pr.StatusCIFailed || len(res.Failures) != 1 ||
			res.Failures[0].Kind != "pipeline" || res.Failures[0].Event != "push" || res.Failures[0].HeadSHA != headSHA || res.Failures[0].URL != pipeURL {
			t.Fatalf("got code=%d err=%q res=%+v", code, errS, res)
		}
		if len(res.KnownRuns) != 0 {
			t.Fatalf("KnownRuns must not contain pipeline :0 entries, got %v", res.KnownRuns)
		}
	})

	// 2) merged-results pipeline (D != H) failed + H status success -> ci_failed (with and without --require-checks).
	for _, req := range []bool{false, true} {
		t.Run(fmt.Sprintf("merged_results_failed_req=%v", req), func(t *testing.T) {
			t.Parallel()
			runner := glabFuncExecRunner(func(_ string, args ...string) (forge.ExecResult, error) {
				ep := args[len(args)-1]
				switch {
				case ep == "projects/org%2Fapp/merge_requests/12":
					return glResp(200, fmt.Sprintf(`{"iid":12,"state":"opened","source_branch":"feat/gl","target_branch":"v4","sha":%q,"source_project_id":1,"target_project_id":1,"head_pipeline":{"id":42,"project_id":1,"sha":%q,"ref":"refs/merge-requests/12/merge","status":"failed","source":"merge_request_event","web_url":%q}}`, headSHA, mergedSHA, pipeURL))
				case ep == "projects/org%2Fapp/repository/commits/"+mergedSHA:
					return glResp(200, fmt.Sprintf(`{"id":%q,"parent_ids":["%s",%q]}`, mergedSHA, strings.Repeat("c", 40), headSHA))
				case strings.Contains(ep, "/statuses"):
					return glResp(200, fmt.Sprintf(`[{"id":1,"name":"unit","status":"success","sha":%q}]`, headSHA))
				default:
					return glResp(200, `[]`)
				}
			})
			var extra []string
			if req {
				extra = []string{"--require-checks"}
			}
			code, res, errS := runWatch(runner, &cliFakeClock{now: time.Now()}, extra...)
			if code != 0 || errS != "" || res.Status != pr.StatusCIFailed || len(res.Failures) != 1 || res.Failures[0].HeadSHA != mergedSHA {
				t.Fatalf("got code=%d err=%q res=%+v", code, errS, res)
			}
		})
	}

	// 3) waiting_for_callback -> canceling -> success via FakeClock (zero real sleep).
	t.Run("pending_to_success_recovery", func(t *testing.T) {
		t.Parallel()
		poll := 0
		states := []string{"waiting_for_callback", "canceling", "success"}
		runner := glabFuncExecRunner(func(_ string, args ...string) (forge.ExecResult, error) {
			ep := args[len(args)-1]
			if ep == "projects/org%2Fapp/merge_requests/12" {
				idx := poll
				if idx >= len(states) {
					idx = len(states) - 1
				}
				st := states[idx]
				poll++
				return glResp(200, fmt.Sprintf(`{"iid":12,"state":"opened","source_branch":"feat/gl","target_branch":"v4","sha":%q,"source_project_id":1,"target_project_id":1,"head_pipeline":{"id":42,"project_id":1,"sha":%q,"ref":"feat/gl","status":%q,"source":"push"}}`, headSHA, headSHA, st))
			}
			return glResp(200, `[]`)
		})
		code, res, errS := runWatch(runner, &cliFakeClock{now: time.Now()}, "--interval", "1s", "--timeout", "1m")
		if code != 0 || errS != "" || res.Status != pr.StatusChecksPassed || res.Polls != 3 {
			t.Fatalf("got code=%d err=%q res=%+v", code, errS, res)
		}
	})

	// 4) True empty set: default passes immediately; explicit --require-checks waits until timeout.
	t.Run("true_empty_set", func(t *testing.T) {
		t.Parallel()
		runner := glabFuncExecRunner(func(_ string, args ...string) (forge.ExecResult, error) {
			ep := args[len(args)-1]
			if ep == "projects/org%2Fapp/merge_requests/12" {
				return glResp(200, fmt.Sprintf(`{"iid":12,"state":"opened","source_branch":"feat/gl","target_branch":"v4","sha":%q,"source_project_id":1,"target_project_id":1,"head_pipeline":null}`, headSHA))
			}
			return glResp(200, `[]`)
		})
		code, res, errS := runWatch(runner, &cliFakeClock{now: time.Now()})
		if code != 0 || errS != "" || res.Status != pr.StatusChecksPassed || res.Polls != 1 || len(res.Checks) != 0 {
			t.Fatalf("default empty set got code=%d err=%q res=%+v", code, errS, res)
		}
		code2, res2, errS2 := runWatch(runner, &cliFakeClock{now: time.Now()}, "--require-checks", "--interval", "10s", "--timeout", "20s")
		if code2 != 0 || errS2 != "" || res2.Status != pr.StatusTimeout || res2.Polls < 2 {
			t.Fatalf("--require-checks empty set got code=%d err=%q res=%+v", code2, errS2, res2)
		}
	})
}

func TestParsePRWatchHandledReview_182(t *testing.T) {
	t.Parallel()
	repo := testutil.InitTempGitRepo(t)
	runGitE2E(t, repo, "remote", "add", "origin", "https://github.com/acme/demo.git")
	before := testutil.SnapshotDir(t, repo)

	okJSON := func(v any) forge.ExecResult {
		b, _ := json.Marshal(v)
		return forge.ExecResult{ExitCode: 0, Stdout: b}
	}
	allowForge := false
	reg := NewRegistry()
	reg.Register(newPRCommand(prWatchDeps{
		Runner: cliFakeExecRunner{fn: func(path string, _ url.Values) (forge.ExecResult, error) {
			if !allowForge {
				t.Fatal("invalid --handled-review/--partial must not invoke forge")
			}
			switch path {
			case "/repos/acme/demo/pulls/42":
				return okJSON(map[string]any{
					"number": 42, "state": "open", "merged": false, "mergeable": true, "mergeable_state": "clean",
					"created_at": testPRTime,
					"head":       map[string]any{"sha": testHeadSHA1, "ref": "feat/x"},
					"base":       map[string]any{"sha": testBaseSHA, "ref": "v4"},
				}), nil
			case "/repos/acme/demo/commits/" + testHeadSHA1 + "/check-runs":
				return okJSON(map[string]any{"total_count": 0, "check_runs": []any{}}), nil
			case "/repos/acme/demo/actions/runs":
				return okJSON(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
			default:
				return okJSON([]any{}), nil
			}
		}},
		Git:   gitprobe.ExecGitRunner{},
		Clock: &cliFakeClock{now: time.Now()},
	}))

	// Negative calls first with zero forge calls and zero repo mutations.
	for _, bad := range [][]string{
		{"pr", "watch", "--pr", "42", "--handled-review"},
		{"pr", "watch", "--pr", "42", "--handled-review", "0"},
		{"pr", "watch", "--pr", "42", "--handled-review", "-1"},
		{"pr", "watch", "--pr", "42", "--handled-review", "abc"},
		{"pr", "watch", "--pr", "42", "--partial=true"},
	} {
		var stdout, stderr bytes.Buffer
		code := executeWithRegistryAt(reg, repo, bad, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 2, errcode.ErrInvalidUsage)
	}
	testutil.AssertRepoUnchanged(t, repo, before)

	// Paired valid CLI recovery in the same repo scene.
	allowForge = true
	var stdout, stderr bytes.Buffer
	code := executeWithRegistryAt(reg, repo, []string{"pr", "watch", "--pr", "42", "--handled-review", "99", "--handled-review=120", "--partial"}, &stdout, &stderr)
	if code != 0 || stderr.Len() != 0 || !strings.Contains(stdout.String(), `"status": "checks_passed"`) || !strings.Contains(stdout.String(), `"confirmation_command": "mdf merge --pr 42 --into v4 --partial"`) {
		t.Fatalf("paired valid recovery failed: code=%d out=%s err=%s", code, stdout.String(), stderr.String())
	}
	testutil.AssertRepoUnchanged(t, repo, before)
}

func TestCLIPRWatchFollowupAndHandledReview_182(t *testing.T) {
	t.Parallel()
	repo := testutil.InitTempGitRepo(t)
	runGitE2E(t, repo, "remote", "add", "origin", "https://github.com/acme/demo.git")
	runGitE2E(t, repo, "checkout", "-b", "feat/followup")
	before := testutil.SnapshotDir(t, repo)

	head2 := "2222222222222222222222222222222222222222"
	okJSON := func(v any) forge.ExecResult {
		b, _ := json.Marshal(v)
		return forge.ExecResult{ExitCode: 0, Stdout: b}
	}
	runWatchArgs := func(runner forge.ExecRunner, clk *cliFakeClock, args ...string) (int, pr.WatchResult, string) {
		reg := NewRegistry()
		reg.Register(newPRCommand(prWatchDeps{Runner: runner, Git: gitprobe.ExecGitRunner{}, Clock: clk}))
		var stdout, stderr bytes.Buffer
		code := executeWithRegistryAt(reg, repo, args, &stdout, &stderr)
		if code != 0 {
			return code, pr.WatchResult{}, stderr.String()
		}
		var env struct {
			Data pr.WatchResult `json:"data"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatalf("decode json: %v\n%s", err, stdout.String())
		}
		return code, env.Data, stderr.String()
	}

	assertNoEscalation := func(t *testing.T, args []string, cmd string) {
		t.Helper()
		for _, bad := range []string{"--yolo", "--sudo", "--owner-confirmed"} {
			for _, a := range args {
				if a == bad {
					t.Errorf("args contains forbidden flag %q: %v", bad, args)
				}
			}
			if strings.Contains(cmd, bad) {
				t.Errorf("command contains forbidden flag %q: %q", bad, cmd)
			}
		}
	}

	// 1) Unset --head initially + special char comment + active review 99 + --partial ->
	//    comments_updated pins observed head, preserves --partial, does NOT pre-add --handled-review 99.
	curHead := testHeadSHA1
	curBase := "stable"
	reviews := []any{map[string]any{"id": 99, "user": map[string]any{"login": "alice"}, "state": "CHANGES_REQUESTED", "body": "fix it", "submitted_at": testPRTime}}
	comments := []any{map[string]any{"id": 1, "user": map[string]any{"login": "alice"}, "body": "note with 'quote' $var", "created_at": testPRTime, "updated_at": testPRTime}}
	runner := cliFakeExecRunner{fn: func(path string, _ url.Values) (forge.ExecResult, error) {
		switch path {
		case "/repos/acme/demo/pulls/42":
			return okJSON(map[string]any{
				"number": 42, "state": "open", "merged": false, "mergeable": true, "mergeable_state": "clean",
				"created_at": testPRTime,
				"head":       map[string]any{"sha": curHead, "ref": "feat/followup"},
				"base":       map[string]any{"sha": testBaseSHA, "ref": curBase},
			}), nil
		case "/repos/acme/demo/commits/" + curHead + "/check-runs":
			return okJSON(map[string]any{"total_count": 1, "check_runs": []any{
				map[string]any{"id": 1, "name": "CI", "status": "completed", "conclusion": "success", "head_sha": curHead},
			}}), nil
		case "/repos/acme/demo/actions/runs":
			return okJSON(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
		case "/repos/acme/demo/actions/runs/10":
			return okJSON(map[string]any{
				"id": 10, "workflow_id": 400, "name": "Open PR", "path": ".github/workflows/open-pr.yml",
				"event": "workflow_dispatch", "status": "completed", "conclusion": "success",
				"run_attempt": 1, "head_sha": testBaseSHA, "created_at": testPRTime, "pull_requests": []any{},
			}), nil
		case "/repos/acme/demo/actions/runs/10/attempts/1/jobs":
			return okJSON(map[string]any{"total_count": 0, "jobs": []any{}}), nil
		case "/repos/acme/demo/actions/runs/100":
			return okJSON(map[string]any{
				"id": 100, "workflow_id": 401, "name": "CI", "path": ".github/workflows/ci.yml",
				"event": "pull_request", "status": "completed", "conclusion": "success",
				"run_attempt": 1, "head_sha": testHeadSHA1, "created_at": testPRTime, "pull_requests": []any{},
			}), nil
		case "/repos/acme/demo/actions/runs/100/attempts/1/jobs":
			return okJSON(map[string]any{"total_count": 0, "jobs": []any{}}), nil
		case "/repos/acme/demo/pulls/42/reviews":
			return okJSON(reviews), nil
		case "/repos/acme/demo/issues/42/comments":
			return okJSON(comments), nil
		default:
			return okJSON([]any{}), nil
		}
	}}

	code, res1, errS := runWatchArgs(runner, &cliFakeClock{now: time.Now()},
		"pr", "watch", "--repo", "acme/demo", "--pr", "42", "--partial",
		"--origin-run", "10", "--timeout", "30s", "--interval", "10s",
	)
	if code != 0 || errS != "" || res1.Status != pr.StatusCommentsUpdated || !reflect.DeepEqual(res1.ActiveReviewIDs, []int64{99}) {
		t.Fatalf("step 1 got code=%d err=%q res=%+v", code, errS, res1)
	}
	assertNoEscalation(t, res1.FollowupArgs, res1.FollowupCommand)
	if strings.Contains(strings.Join(res1.FollowupArgs, " "), "--handled-review") {
		t.Fatalf("comments_updated must NOT pre-populate --handled-review: %v", res1.FollowupArgs)
	}
	if !strings.Contains(res1.FollowupCommand, "mdf pr watch --pr 42 --repo acme/demo --head "+testHeadSHA1) || !strings.Contains(res1.FollowupCommand, "--partial") {
		t.Fatalf("step 1 followup must pin observed head and carry --partial: %q", res1.FollowupCommand)
	}

	// 2) Execute generated followup_args directly -> lands on changes_requested with --handled-review 99 and --partial!
	code, res2, errS := runWatchArgs(runner, &cliFakeClock{now: time.Now()}, res1.FollowupArgs...)
	if code != 0 || errS != "" || res2.Status != pr.StatusChangesRequested || !reflect.DeepEqual(res2.ActiveReviewIDs, []int64{99}) {
		t.Fatalf("step 2 got code=%d err=%q res=%+v", code, errS, res2)
	}
	assertNoEscalation(t, res2.FollowupArgs, res2.FollowupCommand)
	if !strings.Contains(res2.FollowupCommand, "--handled-review 99") || !strings.Contains(res2.FollowupCommand, "--partial") {
		t.Fatalf("changes_requested followup must include --handled-review 99 and --partial: %q", res2.FollowupCommand)
	}

	// 3) Execute generated followup_args directly -> waits until timeout and retains --handled-review 99 and --partial.
	code, res3, errS := runWatchArgs(runner, &cliFakeClock{now: time.Now()}, res2.FollowupArgs...)
	if code != 0 || errS != "" || res3.Status != pr.StatusTimeout || !reflect.DeepEqual(res3.ActiveReviewIDs, []int64{99}) {
		t.Fatalf("step 3 got code=%d err=%q res=%+v", code, errS, res3)
	}
	assertNoEscalation(t, res3.FollowupArgs, res3.FollowupCommand)
	if !strings.Contains(res3.FollowupCommand, "--handled-review 99") || !strings.Contains(res3.FollowupCommand, "--partial") {
		t.Fatalf("timeout followup must retain --handled-review 99 and --partial: %q", res3.FollowupCommand)
	}

	// 4) Head changed (testHeadSHA1 -> head2) WITH new comment 53 on same snapshot ->
	//    updates --head to head2, drops old --known-run, AND preserves prior cursor so comment 53 surfaces!
	curHead = head2
	comments = append(comments, map[string]any{"id": 53, "user": map[string]any{"login": "bob"}, "body": "new on head2", "created_at": testPRTime, "updated_at": testPRTime})
	code, res4, errS := runWatchArgs(runner, &cliFakeClock{now: time.Now()}, res3.FollowupArgs...)
	if code != 0 || errS != "" || res4.Status != pr.StatusHeadChanged {
		t.Fatalf("step 4 got code=%d err=%q res=%+v", code, errS, res4)
	}
	assertNoEscalation(t, res4.FollowupArgs, res4.FollowupCommand)
	if !strings.Contains(res4.FollowupCommand, "--head "+head2) || strings.Contains(res4.FollowupCommand, "--known-run") {
		t.Fatalf("head_changed followup must update head and drop known-run: %q", res4.FollowupCommand)
	}

	// 5) Approval with body "lgtm" -> surfaces BOTH unsurfaced comment 53 and lgtm comment (not swallowed!),
	//    then executing generated followup_args directly -> checks_passed puts merge into confirmation_command (NOT followup_command!)
	//    with --into stable and --partial!
	reviews = []any{map[string]any{"id": 130, "user": map[string]any{"login": "alice"}, "state": "APPROVED", "body": "lgtm", "submitted_at": testPRTime}}
	code, res5a, errS := runWatchArgs(runner, &cliFakeClock{now: time.Now()}, res4.FollowupArgs...)
	if code != 0 || errS != "" || res5a.Status != pr.StatusCommentsUpdated || len(res5a.ActiveReviewIDs) != 0 {
		t.Fatalf("step 5a got code=%d err=%q res=%+v", code, errS, res5a)
	}
	saw53 := false
	for _, c := range res5a.NewComments {
		if c.ID == 53 {
			saw53 = true
		}
	}
	if !saw53 {
		t.Fatalf("comment 53 from head_changed snapshot was swallowed! new_comments=%+v", res5a.NewComments)
	}
	assertNoEscalation(t, res5a.FollowupArgs, res5a.FollowupCommand)
	code, res5, errS := runWatchArgs(runner, &cliFakeClock{now: time.Now()}, res5a.FollowupArgs...)
	if code != 0 || errS != "" || res5.Status != pr.StatusChecksPassed {
		t.Fatalf("step 5 got code=%d err=%q res=%+v", code, errS, res5)
	}
	if res5.FollowupCommand != "" || len(res5.FollowupArgs) != 0 {
		t.Fatalf("checks_passed must NOT place write command in followup: %q", res5.FollowupCommand)
	}
	assertNoEscalation(t, res5.ConfirmationArgs, res5.ConfirmationCommand)
	if res5.ConfirmationCommand != "mdf merge --pr 42 --into stable --repo acme/demo --partial" {
		t.Fatalf("checks_passed confirmation_command = %q", res5.ConfirmationCommand)
	}

	// 6) Merged, merged head_changed, cross-branch/target close-out checks, local/non-git context guards, closed_without_merge, POSIX escaping.
	prCtx := prWatchContext{repoSlug: "acme/demo", inGitRepo: true, mergeMode: "pr", commonDir: filepath.Join(repo, ".git"), trunk: "v4"}
	mergedRes := pr.WatchResult{Status: pr.StatusMerged, PRNumber: 42, Merged: true, HeadRef: "feat/watch", BaseRef: "v4"}
	attachPRWatchFollowup(&mergedRes, prCtx, pr.WatchOptions{PRNumber: 42, Partial: true})
	if mergedRes.FollowupCommand != "" || mergedRes.ConfirmationCommand != "mdf close-out --branch feat/watch --pr 42 --repo acme/demo --partial" {
		t.Fatalf("merged mismatch: followup=%q confirm=%q note=%q", mergedRes.FollowupCommand, mergedRes.ConfirmationCommand, mergedRes.TargetNote)
	}
	headMerged := pr.WatchResult{Status: pr.StatusHeadChanged, PRNumber: 42, Merged: true, HeadRef: "feat/watch", BaseRef: "v4", HeadSHA: head2}
	attachPRWatchFollowup(&headMerged, prCtx, pr.WatchOptions{PRNumber: 42, ExpectedHead: testHeadSHA1})
	if headMerged.FollowupCommand != "" || headMerged.ConfirmationCommand != "mdf close-out --branch feat/watch --pr 42 --repo acme/demo" {
		t.Fatalf("merged head_changed mismatch: followup=%q confirm=%q note=%q", headMerged.FollowupCommand, headMerged.ConfirmationCommand, headMerged.TargetNote)
	}
	// Explicit PR merged into "stable" while local delivery target is "v4" -> omit close-out command & emit TargetNote.
	mismatchMerged := pr.WatchResult{Status: pr.StatusMerged, PRNumber: 42, Merged: true, HeadRef: "feat/watch", BaseRef: "stable"}
	attachPRWatchFollowup(&mismatchMerged, prCtx, pr.WatchOptions{PRNumber: 42, Partial: true})
	if mismatchMerged.FollowupCommand != "" || mismatchMerged.ConfirmationCommand != "" || !strings.Contains(mismatchMerged.TargetNote, "stable") || !strings.Contains(mismatchMerged.TargetNote, "v4") || !strings.Contains(mismatchMerged.TargetNote, "feat/watch") {
		t.Fatalf("target-mismatched merged must omit close-out and emit clear TargetNote: %+v", mismatchMerged)
	}
	// Matching metadata target_ref "stable" -> emits close-out --branch feat/watch --pr 42 --repo acme/demo --partial.
	metaDir := filepath.Join(repo, ".git", "mdf", "deliveries")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(metaDir, "feat-watch.json"), []byte(`{"worktree":{"branch":"feat/watch","target_ref":"stable"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	stableMerged := pr.WatchResult{Status: pr.StatusMerged, PRNumber: 42, Merged: true, HeadRef: "feat/watch", BaseRef: "stable"}
	attachPRWatchFollowup(&stableMerged, prCtx, pr.WatchOptions{PRNumber: 42, Partial: true})
	if stableMerged.ConfirmationCommand != "mdf close-out --branch feat/watch --pr 42 --repo acme/demo --partial" || stableMerged.TargetNote != "" {
		t.Fatalf("matching stable target metadata should emit close-out --branch: confirm=%q note=%q", stableMerged.ConfirmationCommand, stableMerged.TargetNote)
	}
	_ = os.RemoveAll(filepath.Join(repo, ".git", "mdf"))
	// merge_mode: local and non-git dir must NOT emit doomed merge/close-out --pr commands.
	for _, badCtx := range []prWatchContext{
		{repoSlug: "acme/demo", inGitRepo: true, mergeMode: "local"},
		{repoSlug: "acme/demo", inGitRepo: false},
	} {
		chk := pr.WatchResult{Status: pr.StatusChecksPassed, PRNumber: 42, BaseRef: "stable"}
		attachPRWatchFollowup(&chk, badCtx, pr.WatchOptions{PRNumber: 42, Partial: true})
		if chk.FollowupCommand != "" || chk.ConfirmationCommand != "" || chk.TargetNote == "" {
			t.Fatalf("ctx %+v checks_passed must omit commands and emit TargetNote: %+v", badCtx, chk)
		}
		mg := pr.WatchResult{Status: pr.StatusMerged, PRNumber: 42, Merged: true}
		attachPRWatchFollowup(&mg, badCtx, pr.WatchOptions{PRNumber: 42})
		if mg.FollowupCommand != "" || mg.ConfirmationCommand != "" || mg.TargetNote == "" {
			t.Fatalf("ctx %+v merged must omit commands and emit TargetNote: %+v", badCtx, mg)
		}
	}
	closedRes := pr.WatchResult{Status: pr.StatusClosedWithoutMerge, PRNumber: 42}
	attachPRWatchFollowup(&closedRes, prCtx, pr.WatchOptions{PRNumber: 42})
	if closedRes.FollowupCommand != "" || closedRes.ConfirmationCommand != "" || closedRes.TargetNote != "" {
		t.Fatalf("closed_without_merge must be completely empty, got %+v", closedRes)
	}
	escRes := pr.WatchResult{
		Status:        pr.StatusCommentsUpdated,
		PRNumber:      42,
		HeadSHA:       testHeadSHA1,
		CommentCursor: []string{"issue:1:t:a'b $c"},
	}
	attachPRWatchFollowup(&escRes, prWatchContext{repoSlug: "acme/demo repo", inGitRepo: true, mergeMode: "pr"}, pr.WatchOptions{PRNumber: 42})
	if !strings.Contains(escRes.FollowupCommand, `'acme/demo repo'`) || !strings.Contains(escRes.FollowupCommand, `'issue:1:t:a'\''b $c'`) {
		t.Fatalf("POSIX escaping missing in followup_command: %q", escRes.FollowupCommand)
	}
	testutil.AssertRepoUnchanged(t, repo, before)
}
