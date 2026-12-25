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

func TestCLIPRWatchTransientBackoffWithFakeClock(t *testing.T) {
	isolateUserConfig(t)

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
		repo := setupGitRepo(t)
		chdirForTest(t, repo)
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
		code := executeWithRegistry(reg, []string{"pr", "watch", "--pr", "1"}, &stdout, &stderr)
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
		okCode := executeWithRegistry(reg, []string{"pr", "watch", "--pr", "1"}, &stdout, &stderr)
		if okCode != 0 || stderr.Len() != 0 {
			t.Fatalf("recovery failed: code=%d stderr=%q", okCode, stderr.String())
		}
		if !strings.Contains(stdout.String(), `"status": "checks_passed"`) || !strings.Contains(stdout.String(), `"schema_version": "mdf.v4"`) {
			t.Fatalf("unexpected recovery stdout:\n%s", stdout.String())
		}
		testutil.AssertRepoUnchanged(t, repo, before)
	})

	t.Run("3x stale_attempt via FakeClock returns ERR_FORGE_RESPONSE then recovers", func(t *testing.T) {
		repo := setupGitRepo(t)
		chdirForTest(t, repo)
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
		code := executeWithRegistry(reg, []string{"pr", "watch", "--pr", "1", "--known-run", "42:2"}, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 1, errcode.ErrForgeResponse)
		testutil.AssertRepoUnchanged(t, repo, before)
		if !reflect.DeepEqual(clk.sleeps, []time.Duration{15 * time.Second, 30 * time.Second}) {
			t.Fatalf("stale sleeps = %v, want [15s 30s]", clk.sleeps)
		}

		attemptToReturn = 2
		stdout.Reset()
		stderr.Reset()
		okCode := executeWithRegistry(reg, []string{"pr", "watch", "--pr", "1", "--known-run", "42:2"}, &stdout, &stderr)
		if okCode != 0 || stderr.Len() != 0 {
			t.Fatalf("recovery failed: code=%d stderr=%q", okCode, stderr.String())
		}
		testutil.AssertRepoUnchanged(t, repo, before)
	})

	t.Run("IG lifecycle via executeWithRegistry + FakeClock zero real sleep", func(t *testing.T) {
		repo := setupGitRepo(t)
		chdirForTest(t, repo)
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
				switch q.Get("event") {
				case "pull_request_target":
					return okJSON(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{map[string]any{
							"id": 100, "workflow_id": 500, "name": "IG Checks",
							"path": ".github/workflows/integration-gate-checks.yml",
							"event": "pull_request_target", "status": "completed", "conclusion": "success",
							"run_attempt": 1, "head_branch": "v4", "head_sha": testBaseSHA,
							"created_at": entryTime,
							"pull_requests": []any{map[string]any{"number": 1, "head": map[string]any{"sha": testHeadSHA1}}},
						}},
					}), nil
				case "workflow_dispatch":
					runs := []any{
						map[string]any{
							"id": 101, "workflow_id": 501, "name": "Label Sync",
							"path": ".github/workflows/label-sync.yml", "event": "workflow_dispatch",
							"status": "completed", "conclusion": "success", "run_attempt": 1,
							"head_sha": testBaseSHA, "created_at": afterTime,
							"pull_requests": []any{map[string]any{"number": 1, "head": map[string]any{"sha": testHeadSHA1}}},
						},
					}
					if poll == 2 {
						runs = append(runs, map[string]any{
							"id": 200, "workflow_id": 500, "name": "IG Checks",
							"path": ".github/workflows/integration-gate-checks.yml", "event": "workflow_dispatch",
							"display_title": "PR #1 → v4 · Verification Requested",
							"status": "in_progress", "conclusion": "", "run_attempt": 1,
							"head_sha": testBaseSHA, "created_at": afterTime, "pull_requests": []any{},
						})
					} else if poll >= 3 {
						runs = append(runs, map[string]any{
							"id": 200, "workflow_id": 500, "name": "IG Checks",
							"path": ".github/workflows/integration-gate-checks.yml", "event": "workflow_dispatch",
							"display_title": "PR #1 → v4 · Verification Requested",
							"status": "completed", "conclusion": "success", "run_attempt": 1,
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
					"head_sha": testBaseSHA, "created_at": afterTime,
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
					"status": st, "conclusion": concl, "run_attempt": 1,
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
		code := executeWithRegistry(reg, []string{"pr", "watch", "--pr", "1", "--origin-run", "50"}, &stdout, &stderr)
		if code != 0 || stderr.Len() != 0 || !strings.Contains(stdout.String(), `"status": "checks_passed"`) {
			t.Fatalf("IG lifecycle failed: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		if !reflect.DeepEqual(clk.sleeps, []time.Duration{15 * time.Second, 30 * time.Second}) {
			t.Fatalf("IG lifecycle sleeps = %v, want [15s 30s]", clk.sleeps)
		}
		testutil.AssertRepoUnchanged(t, repo, before)
	})

	t.Run("B1 mid-poll live transition and higher attempt resample cleanly to final pass or fail", func(t *testing.T) {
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
			t.Run(tc.name, func(t *testing.T) {
				repo := setupGitRepo(t)
				chdirForTest(t, repo)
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
				code := executeWithRegistry(reg, []string{"pr", "watch", "--pr", "1"}, &stdout, &stderr)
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
			repo := setupGitRepo(t)
			chdirForTest(t, repo)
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
			code := executeWithRegistry(reg, []string{"pr", "watch", "--pr", "1"}, &stdout, &stderr)
			testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 1, errcode.ErrForgeResponse)
			if len(clk.sleeps) != 0 {
				t.Fatalf("expected 0 sleeps on attempt rollback protocol error, got %v", clk.sleeps)
			}
			testutil.AssertRepoUnchanged(t, repo, before)
		})
	})

	t.Run("git runner error wraps as ERR_FORGE_UNAVAILABLE and in-process CLI branches", func(t *testing.T) {
		repo := setupGitRepo(t)
		chdirForTest(t, repo)

		// 1) Missing git during remote lookup
		reg := NewRegistry()
		reg.Register(newPRCommand(prWatchDeps{
			Runner: cliFakeExecRunner{fn: func(string, url.Values) (forge.ExecResult, error) { return forge.ExecResult{}, nil }},
			Git:    cliFailingGitRunner{err: errcode.New(errcode.ErrInternal, "locate git in PATH")},
			Clock:  &cliFakeClock{now: time.Now()},
		}))
		var stdout, stderr bytes.Buffer
		code := executeWithRegistry(reg, []string{"pr", "watch"}, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 1, errcode.ErrForgeUnavailable)

		// 2) Missing git during symbolic-ref lookup (when --repo is explicitly provided)
		stdout.Reset()
		stderr.Reset()
		code = executeWithRegistry(reg, []string{"pr", "watch", "--repo", "no7mks/mdf"}, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 1, errcode.ErrForgeUnavailable)

		// 3) Invalid args in-process
		stdout.Reset()
		stderr.Reset()
		code = executeWithRegistry(reg, []string{"pr", "bad"}, &stdout, &stderr)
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
		code = executeWithRegistry(regOK, []string{"pr", "watch"}, &stdout, &stderr)
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("auto-branch watch failed: code=%d stderr=%q", code, stderr.String())
		}
		stderr.Reset()
		code = executeWithRegistry(regOK, []string{"pr", "watch", "--pr", "1"}, brokenWriter{err: errors.New("pipe closed")}, &stderr)
		testutil.AssertExitErrCode(t, code, "", stderr.String(), 1, errcode.ErrInternal)

		// 5) Detached HEAD & missing origin & invalid repo config in-process
		repoNoOrigin := testutil.InitTempGitRepo(t)
		chdirForTest(t, repoNoOrigin)
		stdout.Reset()
		stderr.Reset()
		code = executeWithRegistry(regOK, []string{"pr", "watch", "--pr", "1"}, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 1, errcode.ErrForgeUnavailable)

		runGitE2E(t, repoNoOrigin, "checkout", "--detach", "HEAD")
		stdout.Reset()
		stderr.Reset()
		code = executeWithRegistry(regOK, []string{"pr", "watch", "--repo", "no7mks/mdf"}, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 2, errcode.ErrInvalidUsage)

		if err := os.MkdirAll(filepath.Join(repoNoOrigin, ".mdf"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoNoOrigin, ".mdf", "config.yaml"), []byte("model: forbidden\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		stdout.Reset()
		stderr.Reset()
		code = executeWithRegistry(regOK, []string{"pr", "watch", "--repo", "no7mks/mdf", "--pr", "1"}, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 1, errcode.ErrConfigInvalid)

		// 6) Non-Git dir in-process: missing --repo/--pr -> ERR_NOT_GIT_REPO; invalid user config -> ERR_CONFIG_INVALID; valid -> Exit 0
		nonGit := t.TempDir()
		chdirForTest(t, nonGit)
		stdout.Reset()
		stderr.Reset()
		code = executeWithRegistry(regOK, []string{"pr", "watch"}, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 1, errcode.ErrNotGitRepo)

		stdout.Reset()
		stderr.Reset()
		code = executeWithRegistry(regOK, []string{"pr", "watch", "--repo", "no7mks/mdf", "--pr", "1"}, &stdout, &stderr)
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("non-git --repo --pr failed: code=%d stderr=%q", code, stderr.String())
		}

		badUser := t.TempDir()
		if err := os.WriteFile(filepath.Join(badUser, "config.yaml"), []byte("trunk: v4\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MDF_CONFIG_HOME", badUser)
		stdout.Reset()
		stderr.Reset()
		code = executeWithRegistry(regOK, []string{"pr", "watch", "--repo", "no7mks/mdf", "--pr", "1"}, &stdout, &stderr)
		testutil.AssertExitErrCode(t, code, stdout.String(), stderr.String(), 1, errcode.ErrConfigInvalid)
	})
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

		for _, args := range [][]string{
			{"pr"},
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
