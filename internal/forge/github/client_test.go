package github_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/forge/github"
	"github.com/no7mks/mdf/internal/testutil"
)

const (
	headSHA1  = "1111111111111111111111111111111111111111"
	headSHA2  = "2222222222222222222222222222222222222222"
	baseSHA   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	mergeSHA  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	prCreated = "2026-12-25T00:00:00Z"
)

type fakeCall struct {
	name string
	args []string
	path string
	q    url.Values
}

type fakeRunner struct {
	t       *testing.T
	calls   []fakeCall
	handler func(path string, q url.Values) (forge.ExecResult, error)
}

func (f *fakeRunner) Run(_ context.Context, _ string, _ []string, _ []byte, name string, args ...string) (forge.ExecResult, error) {
	if name != "gh" || len(args) < 2 || args[0] != "api" {
		f.t.Fatalf("unexpected exec call: %s %v", name, args)
	}
	endpoint := args[len(args)-1]
	u, err := url.Parse(endpoint)
	if err != nil {
		f.t.Fatalf("invalid gh api endpoint %q: %v", endpoint, err)
	}
	f.calls = append(f.calls, fakeCall{name: name, args: append([]string(nil), args...), path: u.Path, q: u.Query()})
	return f.handler(u.Path, u.Query())
}

func jsonOK(v any) forge.ExecResult {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return forge.ExecResult{ExitCode: 0, Stdout: b}
}

func defaultEmptyRoutes(pr map[string]any) func(path string, q url.Values) (forge.ExecResult, error) {
	return func(path string, _ url.Values) (forge.ExecResult, error) {
		switch path {
		case "/repos/no7mks/mdf/pulls/4":
			return jsonOK(pr), nil
		case "/repos/no7mks/mdf/commits/" + headSHA1 + "/check-runs":
			return jsonOK(map[string]any{"total_count": 0, "check_runs": []any{}}), nil
		case "/repos/no7mks/mdf/commits/" + headSHA1 + "/statuses",
			"/repos/no7mks/mdf/pulls/4/reviews",
			"/repos/no7mks/mdf/issues/4/comments",
			"/repos/no7mks/mdf/pulls/4/comments":
			return jsonOK([]any{}), nil
		case "/repos/no7mks/mdf/actions/runs":
			return jsonOK(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
		default:
			return forge.ExecResult{ExitCode: 1, Stderr: []byte("gh: Not Found (HTTP 404)")}, nil
		}
	}
}

func samplePR(num int, headRef, baseRef, headSHA string) map[string]any {
	return map[string]any{
		"number":          num,
		"state":           "open",
		"merged":          false,
		"mergeable":       true,
		"mergeable_state": "clean",
		"created_at":      prCreated,
		"html_url":        fmt.Sprintf("https://github.com/no7mks/mdf/pull/%d", num),
		"head":            map[string]any{"sha": headSHA, "ref": headRef},
		"base":            map[string]any{"sha": baseSHA, "ref": baseRef},
	}
}

func newTestClient(t *testing.T, r *fakeRunner) *github.Client {
	t.Helper()
	repo, err := forge.ValidateRepoSlug("no7mks/mdf")
	if err != nil {
		t.Fatal(err)
	}
	return &github.Client{Repo: repo, Runner: r}
}

func TestResolvePRAndPullValidation(t *testing.T) {
	t.Run("resolve by number maps mergeability including null unknown and dirty", func(t *testing.T) {
		cases := []struct {
			name      string
			mergeable any
			state     string
			want      string
		}{
			{"mergeable true clean", true, "clean", "mergeable"},
			{"mergeable false", false, "dirty", "conflicting"},
			{"mergeable true dirty", true, "dirty", "conflicting"},
			{"mergeable null unknown", nil, "unknown", "unknown"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				pr := samplePR(4, "feat/x", "v4", headSHA1)
				pr["mergeable"] = tc.mergeable
				pr["mergeable_state"] = tc.state
				r := &fakeRunner{t: t, handler: func(path string, _ url.Values) (forge.ExecResult, error) {
					if path != "/repos/no7mks/mdf/pulls/4" {
						t.Fatalf("unexpected path %q", path)
					}
					return jsonOK(pr), nil
				}}
				got, err := newTestClient(t, r).ResolvePR(context.Background(), "", 4)
				if err != nil {
					t.Fatalf("ResolvePR err: %v", err)
				}
				if got.Mergeability != tc.want || got.Number != 4 || got.HeadSHA != headSHA1 {
					t.Errorf("got %+v, want mergeability %q", got, tc.want)
				}
			})
		}
	})

	t.Run("resolve by branch prefers open highest number then closed highest", func(t *testing.T) {
		p1 := samplePR(10, "feat/a", "v4", headSHA1)
		p1["state"] = "closed"
		p1["merged_at"] = "2026-12-25T01:00:00Z"
		p2 := samplePR(12, "feat/a", "v4", headSHA1)
		p3 := samplePR(15, "feat/a", "v4", headSHA2)
		pOther := samplePR(99, "feat/other", "v4", headSHA1)

		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			if path != "/repos/no7mks/mdf/pulls" || q.Get("head") != "no7mks:feat/a" || q.Get("state") != "all" {
				t.Fatalf("unexpected query: %s %v", path, q)
			}
			return jsonOK([]any{p1, p2, p3, pOther}), nil
		}}
		got, err := newTestClient(t, r).ResolvePR(context.Background(), "feat/a", 0)
		if err != nil {
			t.Fatalf("ResolvePR by branch err: %v", err)
		}
		if got.Number != 15 || got.HeadSHA != headSHA2 {
			t.Errorf("got PR #%d (%s), want #15", got.Number, got.HeadSHA)
		}

		// Closed-only fallback chooses highest closed number and detects merged_at.
		rClosed := &fakeRunner{t: t, handler: func(_ string, _ url.Values) (forge.ExecResult, error) {
			c1 := samplePR(7, "feat/a", "v4", headSHA1)
			c1["state"] = "closed"
			c2 := samplePR(9, "feat/a", "v4", headSHA1)
			c2["state"] = "closed"
			c2["merged_at"] = "2026-12-25T01:00:00Z"
			return jsonOK([]any{c1, c2}), nil
		}}
		gotClosed, err := newTestClient(t, rClosed).ResolvePR(context.Background(), "feat/a", 0)
		if err != nil || gotClosed.Number != 9 || !gotClosed.Merged {
			t.Fatalf("closed fallback = (%+v, %v), want #9 merged", gotClosed, err)
		}

		// No match -> ERR_FORGE_NOT_FOUND.
		rEmpty := &fakeRunner{t: t, handler: func(_ string, _ url.Values) (forge.ExecResult, error) {
			return jsonOK([]any{pOther}), nil
		}}
		_, err = newTestClient(t, rEmpty).ResolvePR(context.Background(), "feat/missing", 0)
		testutil.AssertErrCode(t, err, errcode.ErrForgeNotFound)
	})

	t.Run("invalid Pull base fields return ERR_FORGE_RESPONSE", func(t *testing.T) {
		badCases := []struct {
			name string
			body string
		}{
			{"bad json", "{not-json"},
			{"number <= 0", `{"number":0,"state":"open","head":{"sha":"` + headSHA1 + `","ref":"a"},"base":{"ref":"v4"}}`},
			{"invalid state", `{"number":1,"state":"draft","head":{"sha":"` + headSHA1 + `","ref":"a"},"base":{"ref":"v4"}}`},
			{"invalid sha", `{"number":1,"state":"open","head":{"sha":"deadbeef","ref":"a"},"base":{"ref":"v4"}}`},
			{"empty base ref", `{"number":1,"state":"open","head":{"sha":"` + headSHA1 + `","ref":"a"},"base":{"ref":""}}`},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				r := &fakeRunner{t: t, handler: func(_ string, _ url.Values) (forge.ExecResult, error) {
					return forge.ExecResult{ExitCode: 0, Stdout: []byte(tc.body)}, nil
				}}
				_, err := newTestClient(t, r).ResolvePR(context.Background(), "", 1)
				testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
			})
		}
	})
}

func TestPaginationCompletenessAndTruncation(t *testing.T) {
	t.Run("stitches 3 pages (100+100+35=235) and finds page-3 failure", func(t *testing.T) {
		pr := samplePR(4, "feat/pag", "v4", headSHA1)
		makeCheckRuns := func(page int) []map[string]any {
			start := (page - 1) * 100
			count := 100
			if page == 3 {
				count = 35
			}
			out := make([]map[string]any, 0, count)
			for i := 0; i < count; i++ {
				id := start + i + 1
				concl := "success"
				if id == 235 {
					concl = "failure"
				}
				out = append(out, map[string]any{
					"id":          id,
					"name":        fmt.Sprintf("ext-check-%d", id),
					"status":      "completed",
					"conclusion":  concl,
					"app":         map[string]any{"slug": "external-ci"},
					"check_suite": map[string]any{"id": 9000 + id},
				})
			}
			return out
		}
		makeComments := func(page int) []map[string]any {
			start := (page - 1) * 100
			count := 100
			if page == 3 {
				count = 35
			}
			out := make([]map[string]any, 0, count)
			for i := 0; i < count; i++ {
				id := start + i + 1
				out = append(out, map[string]any{
					"id":         id,
					"user":       map[string]any{"login": "reviewer"},
					"body":       fmt.Sprintf("note %d", id),
					"updated_at": "2026-12-25T00:10:00Z",
				})
			}
			return out
		}
		makeJobs := func(page int) []map[string]any {
			start := (page - 1) * 100
			count := 100
			if page == 3 {
				count = 35
			}
			out := make([]map[string]any, 0, count)
			for i := 0; i < count; i++ {
				id := start + i + 1
				out = append(out, map[string]any{
					"id":         id,
					"name":       fmt.Sprintf("job-%d", id),
					"status":     "completed",
					"conclusion": "success",
				})
			}
			return out
		}

		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			page, _ := strconv.Atoi(q.Get("page"))
			switch path {
			case "/repos/no7mks/mdf/pulls/4":
				return jsonOK(pr), nil
			case "/repos/no7mks/mdf/commits/" + headSHA1 + "/check-runs":
				return jsonOK(map[string]any{"total_count": 235, "check_runs": makeCheckRuns(page)}), nil
			case "/repos/no7mks/mdf/commits/" + headSHA1 + "/statuses":
				return jsonOK([]any{}), nil
			case "/repos/no7mks/mdf/actions/runs":
				if q.Get("head_sha") == headSHA1 {
					return jsonOK(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{map[string]any{
							"id": 77, "name": "CI", "event": "push", "status": "completed", "conclusion": "success",
							"run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 7700,
						}},
					}), nil
				}
				return jsonOK(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
			case "/repos/no7mks/mdf/actions/runs/77/attempts/1/jobs":
				return jsonOK(map[string]any{"total_count": 235, "jobs": makeJobs(page)}), nil
			case "/repos/no7mks/mdf/issues/4/comments":
				return jsonOK(makeComments(page)), nil
			case "/repos/no7mks/mdf/pulls/4/comments", "/repos/no7mks/mdf/pulls/4/reviews":
				return jsonOK([]any{}), nil
			default:
				return forge.ExecResult{ExitCode: 1, Stderr: []byte("gh: Not Found (HTTP 404)")}, nil
			}
		}}

		snap, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		if err != nil {
			t.Fatalf("FetchSnapshot err: %v", err)
		}
		// 235 external checks + 1 workflow + 235 jobs = 471 checks.
		if len(snap.Checks) != 471 {
			t.Fatalf("len(Checks) = %d, want 471", len(snap.Checks))
		}
		foundFail := false
		for _, ch := range snap.Checks {
			if ch.Name == "ext-check-235" && ch.Conclusion == "failure" {
				foundFail = true
			}
		}
		if !foundFail {
			t.Fatalf("page-3 failure ext-check-235 not found")
		}
		if len(snap.Comments) != 235 {
			t.Fatalf("len(Comments) = %d, want 235", len(snap.Comments))
		}
	})

	t.Run("truncation received < total_count returns ERR_FORGE_RESPONSE", func(t *testing.T) {
		pr := samplePR(4, "feat/trunc", "v4", headSHA1)
		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			if path == "/repos/no7mks/mdf/pulls/4" {
				return jsonOK(pr), nil
			}
			if path == "/repos/no7mks/mdf/commits/"+headSHA1+"/check-runs" {
				if q.Get("page") == "1" {
					items := make([]map[string]any, 100)
					for i := range items {
						items[i] = map[string]any{"id": i + 1, "name": "c", "status": "completed", "conclusion": "success"}
					}
					return jsonOK(map[string]any{"total_count": 120, "check_runs": items}), nil
				}
				return jsonOK(map[string]any{"total_count": 120, "check_runs": []any{}}), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}
		_, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	})

	t.Run("hitting safety maxPages without convergence returns ERR_FORGE_RESPONSE", func(t *testing.T) {
		pr := samplePR(4, "feat/max", "v4", headSHA1)
		full100 := make([]map[string]any, 100)
		for i := range full100 {
			full100[i] = map[string]any{"id": i + 1, "state": "success", "context": "ctx", "created_at": prCreated}
		}
		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			if path == "/repos/no7mks/mdf/commits/"+headSHA1+"/statuses" {
				return jsonOK(full100), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}
		c := newTestClient(t, r)
		c.MaxPages = 2
		_, err := c.FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	})

	t.Run("non-array JSON or mid-page malformed JSON returns ERR_FORGE_RESPONSE", func(t *testing.T) {
		pr := samplePR(4, "feat/bad", "v4", headSHA1)
		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			if path == "/repos/no7mks/mdf/commits/"+headSHA1+"/statuses" {
				return forge.ExecResult{ExitCode: 0, Stdout: []byte("null")}, nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}
		_, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	})
}

func TestIGWorkflowDispatchCorrelation(t *testing.T) {
	t.Run("B1 pull_request uses HeadRef and pull_request_target uses BaseRef with strict PR+HeadSHA filter", func(t *testing.T) {
		pr := samplePR(4, "feat/b1", "release/1.0", headSHA1)
		var sawPRHead, sawPRTBase bool
		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			if path == "/repos/no7mks/mdf/commits/"+headSHA1+"/check-runs" {
				// Legitimate base-branch pull_request_target run 20 is anchored via commits/<HeadSHA>/check-runs (Channel 3a).
				return jsonOK(map[string]any{
					"total_count": 1,
					"check_runs": []any{map[string]any{
						"id": 200, "name": "cond-skip", "status": "completed", "conclusion": "skipped",
						"app":         map[string]any{"slug": "github-actions"},
						"details_url": "https://github.com/no7mks/mdf/actions/runs/20/job/201",
						"check_suite": map[string]any{"id": 2000},
					}},
				}), nil
			}
			if path == "/repos/no7mks/mdf/actions/runs" {
				switch q.Get("event") {
				case "pull_request":
					if q.Get("branch") != "feat/b1" {
						t.Errorf("pull_request queried branch=%q, want feat/b1", q.Get("branch"))
					}
					sawPRHead = true
					return jsonOK(map[string]any{
						"total_count": 3,
						"workflow_runs": []any{
							// Matching run
							map[string]any{
								"id": 10, "name": "PR CI", "event": "pull_request", "status": "completed", "conclusion": "success",
								"run_attempt": 1, "head_sha": headSHA1, "head_branch": "feat/b1",
								"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": headSHA1}}},
							},
							// Stale old head run on same branch/PR -> MUST be filtered out
							map[string]any{
								"id": 11, "name": "Stale PR CI", "event": "pull_request", "status": "completed", "conclusion": "failure",
								"run_attempt": 1, "head_sha": headSHA2, "head_branch": "feat/b1",
								"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": headSHA2}}},
							},
							// Stale old head run whose nested pull_requests[].head.sha drifted to headSHA1 -> MUST be filtered out
							map[string]any{
								"id": 12, "name": "Drifted PR CI", "event": "pull_request", "status": "completed", "conclusion": "failure",
								"run_attempt": 1, "head_sha": headSHA2, "head_branch": "feat/b1",
								"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": headSHA1}}},
							},
						},
					}), nil
				case "pull_request_target":
					if q.Get("branch") != "release/1.0" {
						t.Errorf("pull_request_target queried branch=%q, want BaseRef release/1.0", q.Get("branch"))
					}
					sawPRTBase = true
					return jsonOK(map[string]any{
						"total_count": 3,
						"workflow_runs": []any{
							// Legitimate base-branch pull_request_target anchored on commits/<headSHA1>/check-runs
							map[string]any{
								"id": 20, "name": "Triage", "path": ".github/workflows/triage.yml", "event": "pull_request_target",
								"status": "completed", "conclusion": "success", "run_attempt": 1,
								"head_branch": "release/1.0", "head_sha": baseSHA, "check_suite_id": 2000,
								"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": headSHA1}}},
							},
							// Unrelated PR #99 on same base branch -> MUST be filtered out
							map[string]any{
								"id": 21, "name": "Triage", "path": ".github/workflows/triage.yml", "event": "pull_request_target",
								"status": "completed", "conclusion": "failure", "run_attempt": 1,
								"head_branch": "release/1.0", "head_sha": baseSHA,
								"pull_requests": []any{map[string]any{"number": 99, "head": map[string]any{"sha": headSHA2}}},
							},
							// Unanchored base-branch pull_request_target with drifted pull_requests -> MUST be filtered out (CE1)
							map[string]any{
								"id": 22, "name": "Stale Base Triage", "path": ".github/workflows/triage.yml", "event": "pull_request_target",
								"status": "completed", "conclusion": "failure", "run_attempt": 1,
								"head_branch": "release/1.0", "head_sha": baseSHA,
								"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": headSHA1}}},
							},
						},
					}), nil
				}
			}
			if path == "/repos/no7mks/mdf/actions/runs/20" {
				return jsonOK(map[string]any{
					"id": 20, "name": "Triage", "path": ".github/workflows/triage.yml", "event": "pull_request_target",
					"status": "completed", "conclusion": "success", "run_attempt": 1,
					"head_branch": "release/1.0", "head_sha": baseSHA, "check_suite_id": 2000,
					"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": headSHA1}}},
				}), nil
			}
			if path == "/repos/no7mks/mdf/actions/runs/10/attempts/1/jobs" {
				return jsonOK(map[string]any{"total_count": 0, "jobs": []any{}}), nil
			}
			if path == "/repos/no7mks/mdf/actions/runs/20/attempts/1/jobs" {
				return jsonOK(map[string]any{
					"total_count": 1,
					"jobs":        []any{map[string]any{"id": 201, "name": "cond-skip", "status": "completed", "conclusion": "skipped"}},
				}), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}

		snap, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		if err != nil {
			t.Fatalf("FetchSnapshot err: %v", err)
		}
		if !sawPRHead || !sawPRTBase {
			t.Fatalf("expected both pull_request and pull_request_target queries: pr=%v prt=%v", sawPRHead, sawPRTBase)
		}
		if snap.AwaitingIGDownstream {
			t.Fatalf("normal non-IG pull_request_target must not set AwaitingIGDownstream")
		}
		var sawCondSkipExpected bool
		for _, ch := range snap.Checks {
			if ch.RunID == 11 || ch.RunID == 12 || ch.RunID == 21 || ch.RunID == 22 {
				t.Errorf("unexpected leaked run %d in Checks: %+v", ch.RunID, ch)
			}
			if ch.Kind == "job" && ch.Name == "cond-skip" && ch.ExpectedSkip {
				sawCondSkipExpected = true
			}
		}
		if !sawCondSkipExpected {
			t.Errorf("expected normal pull_request_target skipped job to have ExpectedSkip=true, got %+v", snap.Checks)
		}
	})

	t.Run("B2-R1 IG entry rejects unrelated workflow_dispatch/origin-run/status bypass and accepts exact downstream", func(t *testing.T) {
		pr := samplePR(4, "feat/ig", "release/1.0", headSHA1)
		entryCreated := "2026-12-25T00:05:00Z"
		beforeEntry := "2026-12-25T00:04:00Z"
		afterEntry := "2026-12-25T00:06:00Z"

		includeTrueDownstream := false
		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/no7mks/mdf/pulls/4":
				return jsonOK(pr), nil
			case "/repos/no7mks/mdf/commits/" + headSHA1 + "/statuses":
				// Unmerged HeadSHA verified-merge status MUST NOT bypass AwaitingIGDownstream.
				return jsonOK([]any{map[string]any{
					"id": 1, "context": "Integration-Gate/Verified-Merge", "state": "success", "created_at": afterEntry,
				}}), nil
			case "/repos/no7mks/mdf/actions/runs":
				if q.Get("head_sha") == headSHA1 {
					return jsonOK(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{map[string]any{
							"id": 100, "workflow_id": 500, "name": "Integration Gate Checks",
							"path": ".github/workflows/integration-gate-checks.yml@refs/heads/release/1.0",
							"event": "pull_request_target", "status": "completed", "conclusion": "success",
							"run_attempt": 1, "head_branch": "feat/ig", "head_sha": headSHA1,
							"created_at": entryCreated,
							"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": headSHA1}}},
						}},
					}), nil
				}
				switch q.Get("event") {
				case "workflow_dispatch":
					runs := []any{
						// Unrelated workflow path with matching HeadSHA -> retained as normal workflow, must NOT unlock IG
						map[string]any{
							"id": 101, "workflow_id": 501, "name": "Label Sync",
							"path": ".github/workflows/label-sync.yml", "event": "workflow_dispatch",
							"status": "completed", "conclusion": "success", "run_attempt": 1,
							"head_sha": headSHA1, "created_at": afterEntry,
							"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": headSHA1}}},
						},
						// Same IG path, created BEFORE entry -> must be rejected by time bound
						map[string]any{
							"id": 102, "workflow_id": 500, "name": "Integration Gate Checks",
							"path": ".github/workflows/integration-gate-checks.yml", "event": "workflow_dispatch",
							"display_title": "PR #4 → release/1.0 · Verification Requested",
							"status": "completed", "conclusion": "success", "run_attempt": 1,
							"head_sha": baseSHA, "created_at": beforeEntry, "pull_requests": []any{},
						},
						// Same IG path, PR #42 (tests integer boundary against PR #4!)
						map[string]any{
							"id": 103, "workflow_id": 500, "name": "Integration Gate Checks",
							"path": ".github/workflows/integration-gate-checks.yml", "event": "workflow_dispatch",
							"display_title": "PR #42 → release/1.0 · Verification Requested",
							"status": "completed", "conclusion": "success", "run_attempt": 1,
							"head_sha": baseSHA, "created_at": afterEntry, "pull_requests": []any{},
						},
						// Same IG path, dot meta-char mismatch (releaseX1.0 vs release/1.0)
						map[string]any{
							"id": 104, "workflow_id": 500, "name": "Integration Gate Checks",
							"path": ".github/workflows/integration-gate-checks.yml", "event": "workflow_dispatch",
							"display_title": "PR #4 → release/1X0 · Verification Requested",
							"status": "completed", "conclusion": "success", "run_attempt": 1,
							"head_sha": baseSHA, "created_at": afterEntry, "pull_requests": []any{},
						},
					}
					if includeTrueDownstream {
						runs = append(runs, map[string]any{
							"id": 200, "workflow_id": 500, "name": "Integration Gate Checks",
							"path": ".github/workflows/integration-gate-checks.yml", "event": "workflow_dispatch",
							"display_title": "PR #4 → release/1.0 · Verification Requested",
							"status": "completed", "conclusion": "success", "run_attempt": 1,
							"head_sha": baseSHA, "created_at": afterEntry, "pull_requests": []any{},
						})
					}
					return jsonOK(map[string]any{"total_count": len(runs), "workflow_runs": runs}), nil
				}
			case "/repos/no7mks/mdf/actions/runs/50":
				// Legitimate --origin-run (open-pr.yml)
				return jsonOK(map[string]any{
					"id": 50, "workflow_id": 400, "name": "Open PR", "path": ".github/workflows/open-pr.yml",
					"event": "workflow_dispatch", "status": "completed", "conclusion": "success",
					"run_attempt": 1, "head_sha": baseSHA, "created_at": beforeEntry, "pull_requests": []any{},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/105":
				// Same IG path passed ONLY via --origin-run without PR/HeadSHA attribution -> MUST NOT unlock!
				return jsonOK(map[string]any{
					"id": 105, "workflow_id": 500, "name": "Integration Gate Checks",
					"path": ".github/workflows/integration-gate-checks.yml", "event": "workflow_dispatch",
					"display_title": "Manual dispatch",
					"status": "completed", "conclusion": "success", "run_attempt": 1,
					"head_sha": baseSHA, "created_at": afterEntry, "pull_requests": []any{},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/100/attempts/1/jobs":
				return jsonOK(map[string]any{
					"total_count": 2,
					"jobs": []any{
						map[string]any{"id": 1001, "name": "ig-entry", "status": "completed", "conclusion": "success"},
						map[string]any{"id": 1002, "name": "test", "status": "completed", "conclusion": "skipped"},
					},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/200/attempts/1/jobs":
				return jsonOK(map[string]any{
					"total_count": 1,
					"jobs": []any{
						map[string]any{"id": 2001, "name": "test", "status": "completed", "conclusion": "skipped"},
					},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/50/attempts/1/jobs",
				"/repos/no7mks/mdf/actions/runs/101/attempts/1/jobs",
				"/repos/no7mks/mdf/actions/runs/105/attempts/1/jobs":
				return jsonOK(map[string]any{"total_count": 0, "jobs": []any{}}), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}

		c := newTestClient(t, r)
		opts := forge.SnapshotOptions{OriginRunIDs: []int64{50, 105}}
		snap1, err := c.FetchSnapshot(context.Background(), 4, opts)
		if err != nil {
			t.Fatalf("snap1 err: %v", err)
		}
		if !snap1.AwaitingIGDownstream {
			t.Fatalf("expected AwaitingIGDownstream=true when only unrelated/origin/early/other-PR runs exist")
		}
		// Entry's skipped job must have ExpectedSkip=true.
		for _, ch := range snap1.Checks {
			if ch.RunID == 100 && ch.Kind == "job" && ch.Name == "test" && !ch.ExpectedSkip {
				t.Errorf("IG entry skipped job must have ExpectedSkip=true")
			}
		}

		// Now enable real downstream run 200.
		includeTrueDownstream = true
		snap2, err := c.FetchSnapshot(context.Background(), 4, opts)
		if err != nil {
			t.Fatalf("snap2 err: %v", err)
		}
		if snap2.AwaitingIGDownstream {
			t.Fatalf("expected AwaitingIGDownstream=false once matching downstream run 200 is present")
		}
		// Downstream skipped job MUST have ExpectedSkip=false!
		var sawDownstreamJob bool
		for _, ch := range snap2.Checks {
			if ch.RunID == 200 && ch.Kind == "job" && ch.Name == "test" {
				sawDownstreamJob = true
				if ch.ExpectedSkip {
					t.Errorf("downstream workflow_dispatch job must have ExpectedSkip=false")
				}
			}
		}
		if !sawDownstreamJob {
			t.Fatalf("downstream run 200 job not found in Checks: %+v", snap2.Checks)
		}
	})

	t.Run("H2 details_url and target_url reverse lookup plus suite/multi-channel consistency checks", func(t *testing.T) {
		pr := samplePR(4, "feat/url", "v4", headSHA1)
		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/no7mks/mdf/pulls/4":
				return jsonOK(pr), nil
			case "/repos/no7mks/mdf/commits/" + headSHA1 + "/check-runs":
				return jsonOK(map[string]any{
					"total_count": 2,
					"check_runs": []any{
						map[string]any{
							"id": 1, "name": "test", "status": "completed", "conclusion": "success",
							"app":         map[string]any{"slug": "github-actions"},
							"details_url": "https://github.com/no7mks/mdf/actions/runs/300/job/999?check_suite_focus=true#step:1:1",
							"check_suite": map[string]any{"id": 3000},
						},
						map[string]any{
							"id": 2, "name": "lint", "status": "in_progress", "conclusion": "",
							"app":         map[string]any{"slug": "github-actions"},
							"details_url": "https://github.com/no7mks/mdf/actions/runs/301/attempts/2?x=1",
							"check_suite": map[string]any{"id": 3010},
						},
					},
				}), nil
			case "/repos/no7mks/mdf/commits/" + headSHA1 + "/statuses":
				return jsonOK([]any{
					map[string]any{
						"id": 10, "context": "ci/custom", "state": "success", "created_at": prCreated,
						"target_url": "https://github.com/No7Mks/MDF/actions/runs/302",
					},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/300":
				return jsonOK(map[string]any{
					"id": 300, "name": "WF300", "event": "workflow_dispatch", "status": "completed", "conclusion": "success",
					"run_attempt": 1, "head_sha": baseSHA, "check_suite_id": 3000,
				}), nil
			case "/repos/no7mks/mdf/actions/runs/301":
				return jsonOK(map[string]any{
					"id": 301, "name": "WF301", "event": "push", "status": "in_progress", "conclusion": "",
					"run_attempt": 2, "head_sha": headSHA1, "check_suite_id": 3010,
				}), nil
			case "/repos/no7mks/mdf/actions/runs/302":
				return jsonOK(map[string]any{
					"id": 302, "name": "WF302", "event": "workflow_dispatch", "status": "completed", "conclusion": "success",
					"run_attempt": 1, "head_sha": baseSHA, "check_suite_id": 3020,
				}), nil
			case "/repos/no7mks/mdf/actions/runs/300/attempts/1/jobs",
				"/repos/no7mks/mdf/actions/runs/301/attempts/2/jobs",
				"/repos/no7mks/mdf/actions/runs/302/attempts/1/jobs":
				return jsonOK(map[string]any{"total_count": 0, "jobs": []any{}}), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}

		snap, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		if err != nil {
			t.Fatalf("FetchSnapshot err: %v", err)
		}
		found := map[int64]bool{}
		for _, ch := range snap.Checks {
			if ch.Kind == "workflow" {
				found[ch.RunID] = true
			}
		}
		for _, id := range []int64{300, 301, 302} {
			if !found[id] {
				t.Errorf("expected workflow run %d in Checks, got %+v", id, snap.Checks)
			}
		}

		// Suite mismatch -> ERR_FORGE_RESPONSE.
		rBadSuite := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			if path == "/repos/no7mks/mdf/actions/runs/300" {
				return jsonOK(map[string]any{
					"id": 300, "name": "WF300", "event": "workflow_dispatch", "status": "completed", "conclusion": "success",
					"run_attempt": 1, "head_sha": baseSHA, "check_suite_id": 9999,
				}), nil
			}
			return r.handler(path, q)
		}}
		_, err = newTestClient(t, rBadSuite).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)

		// Missing details_url on github-actions check-run -> ERR_FORGE_RESPONSE.
		rNoURL := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			if path == "/repos/no7mks/mdf/commits/"+headSHA1+"/check-runs" {
				return jsonOK(map[string]any{
					"total_count": 1,
					"check_runs": []any{map[string]any{
						"id": 1, "name": "test", "status": "completed", "conclusion": "success",
						"app": map[string]any{"slug": "github-actions"}, "details_url": "",
					}},
				}), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}
		_, err = newTestClient(t, rNoURL).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	})

	t.Run("in-progress pull_request_target skipped child does not fail early and dual IG caller prefers checks.yml", func(t *testing.T) {
		pr := samplePR(4, "feat/dual", "v4", headSHA1)
		entryCreated := "2026-12-25T00:05:00Z"
		afterEntry := "2026-12-25T00:06:00Z"
		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/no7mks/mdf/actions/runs":
				if q.Get("head_sha") == headSHA1 {
					return jsonOK(map[string]any{
						"total_count": 3,
						"workflow_runs": []any{
							map[string]any{
								"id": 401, "path": ".github/workflows/integration-gate-checks.yml",
								"event": "pull_request_target", "status": "completed", "conclusion": "success",
								"run_attempt": 1, "head_branch": "feat/dual", "head_sha": headSHA1, "created_at": entryCreated,
								"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": headSHA1}}},
							},
							map[string]any{
								"id": 402, "path": ".github/workflows/integration-gate-candidate.yml",
								"event": "pull_request_target", "status": "completed", "conclusion": "success",
								"run_attempt": 1, "head_branch": "feat/dual", "head_sha": headSHA1, "created_at": entryCreated,
								"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": headSHA1}}},
							},
							map[string]any{
								"id": 403, "path": ".github/workflows/other.yml",
								"event": "pull_request_target", "status": "in_progress", "conclusion": "",
								"run_attempt": 1, "head_branch": "feat/dual", "head_sha": headSHA1, "created_at": entryCreated,
								"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": headSHA1}}},
							},
						},
					}), nil
				}
				switch q.Get("event") {
				case "workflow_dispatch":
					return jsonOK(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{
							map[string]any{
								"id": 410, "path": ".github/workflows/integration-gate-checks.yml",
								"event": "workflow_dispatch", "display_title": "PR #4 · Verification Requested",
								"status": "completed", "conclusion": "success", "run_attempt": 1,
								"head_sha": baseSHA, "created_at": afterEntry, "pull_requests": []any{},
							},
						},
					}), nil
				}
			case "/repos/no7mks/mdf/actions/runs/403/attempts/1/jobs":
				return jsonOK(map[string]any{
					"total_count": 1,
					"jobs":        []any{map[string]any{"id": 4031, "name": "early-skip", "status": "completed", "conclusion": "skipped"}},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/401/attempts/1/jobs",
				"/repos/no7mks/mdf/actions/runs/402/attempts/1/jobs",
				"/repos/no7mks/mdf/actions/runs/410/attempts/1/jobs":
				return jsonOK(map[string]any{"total_count": 0, "jobs": []any{}}), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}

		snap, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		if err != nil {
			t.Fatalf("FetchSnapshot err: %v", err)
		}
		if snap.AwaitingIGDownstream {
			t.Errorf("dual caller with checks.yml downstream satisfied should clear AwaitingIGDownstream")
		}
		for _, ch := range snap.Checks {
			if ch.RunID == 403 && ch.Kind == "job" && ch.Name == "early-skip" {
				if ch.Conclusion != "" || ch.ExpectedSkip {
					t.Errorf("in-progress pull_request_target skipped job should have Conclusion=\"\" and ExpectedSkip=false, got %+v", ch)
				}
			}
		}
	})

	t.Run("B4 completed workflow_run missing conclusion returns ERR_FORGE_RESPONSE", func(t *testing.T) {
		pr := samplePR(4, "feat/b4", "v4", headSHA1)
		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			if path == "/repos/no7mks/mdf/actions/runs" && q.Get("head_sha") == headSHA1 {
				return jsonOK(map[string]any{
					"total_count": 1,
					"workflow_runs": []any{map[string]any{
						"id": 90, "name": "Broken", "event": "push", "status": "completed", "conclusion": "",
						"run_attempt": 1, "head_sha": headSHA1,
					}},
				}), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}
		_, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	})

	t.Run("merged PR IG push run on MergeCommitSHA marks expected skips", func(t *testing.T) {
		pr := samplePR(4, "feat/m", "v4", headSHA1)
		pr["state"] = "closed"
		pr["merged"] = true
		pr["merge_commit_sha"] = mergeSHA
		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/no7mks/mdf/pulls/4":
				return jsonOK(pr), nil
			case "/repos/no7mks/mdf/commits/" + mergeSHA + "/statuses":
				return jsonOK([]any{map[string]any{
					"id": 1, "context": "integration-gate/verified-merge", "state": "success", "created_at": prCreated,
				}}), nil
			case "/repos/no7mks/mdf/actions/runs":
				if q.Get("head_sha") == mergeSHA {
					return jsonOK(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{map[string]any{
							"id": 500, "path": ".github/workflows/integration-gate-checks.yml", "event": "push",
							"status": "completed", "conclusion": "success", "run_attempt": 1, "head_sha": mergeSHA,
						}},
					}), nil
				}
			case "/repos/no7mks/mdf/actions/runs/500/attempts/1/jobs":
				return jsonOK(map[string]any{
					"total_count": 2,
					"jobs": []any{
						map[string]any{"id": 5001, "name": "ig-entry", "status": "completed", "conclusion": "success"},
						map[string]any{"id": 5002, "name": "deploy", "status": "completed", "conclusion": "skipped"},
					},
				}), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}
		snap, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		if err != nil {
			t.Fatalf("FetchSnapshot err: %v", err)
		}
		var sawDeploySkip bool
		for _, ch := range snap.Checks {
			if ch.RunID == 500 && ch.Name == "deploy" && ch.ExpectedSkip {
				sawDeploySkip = true
			}
		}
		if !sawDeploySkip {
			t.Errorf("expected merged IG push run skipped job to be ExpectedSkip=true")
		}
	})
}

func TestWorkflowAttemptJobMerge(t *testing.T) {
	t.Run("B3 in-progress attempt 2 does not backfill failed attempt 1", func(t *testing.T) {
		pr := samplePR(4, "feat/b3", "v4", headSHA1)
		calledAttempt1 := false
		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/no7mks/mdf/actions/runs":
				if q.Get("head_sha") == headSHA1 {
					return jsonOK(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{map[string]any{
							"id": 42, "name": "CI", "event": "push", "status": "in_progress", "conclusion": "",
							"run_attempt": 2, "head_sha": headSHA1, "check_suite_id": 4200,
						}},
					}), nil
				}
			case "/repos/no7mks/mdf/actions/runs/42/attempts/2/jobs":
				return jsonOK(map[string]any{
					"total_count": 1,
					"jobs":        []any{map[string]any{"id": 202, "name": "lint", "status": "in_progress", "conclusion": ""}},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/42/attempts/1/jobs":
				calledAttempt1 = true
				return jsonOK(map[string]any{
					"total_count": 2,
					"jobs": []any{
						map[string]any{"id": 101, "name": "lint", "status": "completed", "conclusion": "failure"},
						map[string]any{"id": 102, "name": "unit", "status": "completed", "conclusion": "success"},
					},
				}), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}

		snap, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		if err != nil {
			t.Fatalf("FetchSnapshot err: %v", err)
		}
		if calledAttempt1 {
			t.Fatalf("must NOT query attempt 1 jobs while attempt 2 is in_progress")
		}
		for _, ch := range snap.Checks {
			if ch.Conclusion == "failure" {
				t.Fatalf("stale attempt 1 failure leaked into in-progress snapshot: %+v", ch)
			}
		}
	})

	t.Run("completed attempt 2 overrides rerun job and backfills non-rerun job from attempt 1", func(t *testing.T) {
		pr := samplePR(4, "feat/b3-done", "v4", headSHA1)
		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/no7mks/mdf/actions/runs":
				if q.Get("head_sha") == headSHA1 {
					return jsonOK(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{map[string]any{
							"id": 42, "name": "CI", "event": "push", "status": "completed", "conclusion": "success",
							"run_attempt": 2, "head_sha": headSHA1,
						}},
					}), nil
				}
			case "/repos/no7mks/mdf/actions/runs/42/attempts/2/jobs":
				return jsonOK(map[string]any{
					"total_count": 1,
					"jobs":        []any{map[string]any{"id": 202, "name": "lint", "status": "completed", "conclusion": "success"}},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/42/attempts/1/jobs":
				return jsonOK(map[string]any{
					"total_count": 2,
					"jobs": []any{
						map[string]any{"id": 101, "name": "lint", "status": "completed", "conclusion": "failure"},
						map[string]any{"id": 102, "name": "unit", "status": "completed", "conclusion": "success"},
					},
				}), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}

		snap, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		if err != nil {
			t.Fatalf("FetchSnapshot err: %v", err)
		}
		jobs := map[string]forge.CheckItem{}
		for _, ch := range snap.Checks {
			if ch.Kind == "job" {
				jobs[ch.Name] = ch
			}
		}
		if len(jobs) != 2 || jobs["lint"].Conclusion != "success" || jobs["lint"].ID != 202 || jobs["unit"].Conclusion != "success" || jobs["unit"].ID != 102 {
			t.Fatalf("merged jobs mismatch: %+v", jobs)
		}
	})

	t.Run("duplicate colliding job names across attempts return ERR_FORGE_RESPONSE", func(t *testing.T) {
		pr := samplePR(4, "feat/dup", "v4", headSHA1)
		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/no7mks/mdf/actions/runs":
				if q.Get("head_sha") == headSHA1 {
					return jsonOK(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{map[string]any{
							"id": 42, "name": "CI", "event": "push", "status": "completed", "conclusion": "success",
							"run_attempt": 2, "head_sha": headSHA1,
						}},
					}), nil
				}
			case "/repos/no7mks/mdf/actions/runs/42/attempts/2/jobs":
				return jsonOK(map[string]any{
					"total_count": 1,
					"jobs":        []any{map[string]any{"id": 201, "name": "matrix", "status": "completed", "conclusion": "success"}},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/42/attempts/1/jobs":
				return jsonOK(map[string]any{
					"total_count": 2,
					"jobs": []any{
						map[string]any{"id": 101, "name": "matrix", "status": "completed", "conclusion": "failure"},
						map[string]any{"id": 102, "name": "matrix", "status": "completed", "conclusion": "success"},
					},
				}), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}

		_, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	})
}

func TestReviewsAndCommentsAggregation(t *testing.T) {
	pr := samplePR(4, "feat/rev", "v4", headSHA1)
	r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
		switch path {
		case "/repos/no7mks/mdf/pulls/4/reviews":
			return jsonOK([]any{
				map[string]any{"id": 1, "user": map[string]any{"login": "alice"}, "state": "CHANGES_REQUESTED", "body": "fix this", "submitted_at": "2026-12-25T00:01:00Z"},
				map[string]any{"id": 2, "user": map[string]any{"login": "alice"}, "state": "COMMENTED", "body": "", "submitted_at": "2026-12-25T00:02:00Z"},
				map[string]any{"id": 3, "user": map[string]any{"login": "bob"}, "state": "CHANGES_REQUESTED", "body": "wait", "submitted_at": "2026-12-25T00:01:00Z"},
				map[string]any{"id": 4, "user": map[string]any{"login": "bob"}, "state": "DISMISSED", "body": "", "submitted_at": "2026-12-25T00:03:00Z"},
				map[string]any{"id": 5, "user": map[string]any{"login": "carol"}, "state": "PENDING", "body": "draft", "submitted_at": "2026-12-25T00:04:00Z"},
			}), nil
		case "/repos/no7mks/mdf/issues/4/comments":
			return jsonOK([]any{
				map[string]any{"id": 11, "user": map[string]any{"login": "dave"}, "body": "hello issue", "updated_at": "2026-12-25T00:05:00Z"},
			}), nil
		case "/repos/no7mks/mdf/pulls/4/comments":
			return jsonOK([]any{
				map[string]any{"id": 22, "user": map[string]any{"login": "erin"}, "body": "inline nit", "updated_at": "2026-12-25T00:06:00Z"},
			}), nil
		}
		return defaultEmptyRoutes(pr)(path, q)
	}}

	snap, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
	if err != nil {
		t.Fatalf("FetchSnapshot err: %v", err)
	}
	revByAuthor := map[string]string{}
	for _, rev := range snap.Reviews {
		revByAuthor[rev.Author] = rev.State
	}
	if revByAuthor["alice"] != "CHANGES_REQUESTED" {
		t.Errorf("alice latest state = %q, want CHANGES_REQUESTED (COMMENTED must not clear it)", revByAuthor["alice"])
	}
	if revByAuthor["bob"] != "DISMISSED" {
		t.Errorf("bob latest state = %q, want DISMISSED", revByAuthor["bob"])
	}
	if _, hasCarol := revByAuthor["carol"]; hasCarol {
		t.Errorf("PENDING review should not be in effective reviews")
	}

	// Comments: review #1 ("fix this"), review #3 ("wait"), issue #11 ("hello issue"), inline #22 ("inline nit"); PENDING #5 and empty bodies excluded.
	if len(snap.Comments) != 4 {
		t.Fatalf("len(Comments) = %d, want 4: %+v", len(snap.Comments), snap.Comments)
	}
	sum := sha256.Sum256([]byte("hello issue"))
	wantVer := "issue:11:2026-12-25T00:05:00Z:" + hex.EncodeToString(sum[:])[:16]
	var sawIssue bool
	for _, cm := range snap.Comments {
		if cm.Kind == "issue" && cm.ID == 11 {
			sawIssue = true
			if cm.Version != wantVer {
				t.Errorf("comment Version = %q, want %q", cm.Version, wantVer)
			}
		}
	}
	if !sawIssue {
		t.Fatalf("issue comment #11 missing")
	}
}

func TestErrorClassificationAuthRateLimitAndOffline(t *testing.T) {
	cases := []struct {
		name          string
		res           forge.ExecResult
		runErr        error
		wantCode      errcode.Code
		wantTransient bool
		wantSubstr    string
	}{
		{
			name:          "gh not logged in exit 4",
			res:           forge.ExecResult{ExitCode: 4, Stderr: []byte("To get started with GitHub CLI, please run:  gh auth login")},
			wantCode:      errcode.ErrForgeAuth,
			wantTransient: false,
		},
		{
			name:          "HTTP 401 unauthorized",
			res:           forge.ExecResult{ExitCode: 1, Stderr: []byte("gh: Bad credentials (HTTP 401)"), Stdout: []byte(`{"message":"Bad credentials"}`)},
			wantCode:      errcode.ErrForgeAuth,
			wantTransient: false,
		},
		{
			name:          "HTTP 403 permission missing",
			res:           forge.ExecResult{ExitCode: 1, Stderr: []byte("gh: Resource not accessible by integration (HTTP 403)"), Stdout: []byte(`{"message":"Resource not accessible by integration"}`)},
			wantCode:      errcode.ErrForgeAuth,
			wantTransient: false,
			wantSubstr:    "/repos/no7mks/mdf/pulls/4",
		},
		{
			name:          "HTTP 403 rate limit is transient unavailable",
			res:           forge.ExecResult{ExitCode: 1, Stderr: []byte("gh: API rate limit exceeded for user (HTTP 403)"), Stdout: []byte(`{"message":"API rate limit exceeded"}`)},
			wantCode:      errcode.ErrForgeUnavailable,
			wantTransient: true,
		},
		{
			name:          "HTTP 403 secondary rate limit is transient unavailable",
			res:           forge.ExecResult{ExitCode: 1, Stderr: []byte("gh: You have exceeded a secondary rate limit (HTTP 403)")},
			wantCode:      errcode.ErrForgeUnavailable,
			wantTransient: true,
		},
		{
			name:          "HTTP 429 too many requests",
			res:           forge.ExecResult{ExitCode: 1, Stderr: []byte("gh: Too Many Requests (HTTP 429)")},
			wantCode:      errcode.ErrForgeUnavailable,
			wantTransient: true,
		},
		{
			name:          "HTTP 503 service unavailable",
			res:           forge.ExecResult{ExitCode: 1, Stderr: []byte("gh: Service Unavailable (HTTP 503)")},
			wantCode:      errcode.ErrForgeUnavailable,
			wantTransient: true,
		},
		{
			name:          "HTTP 502 bad gateway",
			res:           forge.ExecResult{ExitCode: 1, Stderr: []byte("gh: Bad Gateway (HTTP 502)")},
			wantCode:      errcode.ErrForgeUnavailable,
			wantTransient: true,
		},
		{
			name:          "HTTP 504 gateway timeout",
			res:           forge.ExecResult{ExitCode: 1, Stderr: []byte("gh: Gateway Timeout (HTTP 504)")},
			wantCode:      errcode.ErrForgeUnavailable,
			wantTransient: true,
		},
		{
			name:          "offline DNS error",
			res:           forge.ExecResult{ExitCode: 1, Stderr: []byte("error connecting to api.github.com: dial tcp: lookup api.github.com: no such host")},
			wantCode:      errcode.ErrForgeUnavailable,
			wantTransient: true,
		},
		{
			name:          "HTTP 404 not found",
			res:           forge.ExecResult{ExitCode: 1, Stderr: []byte("gh: Not Found (HTTP 404)")},
			wantCode:      errcode.ErrForgeNotFound,
			wantTransient: false,
		},
		{
			name:          "HTTP 422 unprocessable",
			res:           forge.ExecResult{ExitCode: 1, Stderr: []byte("gh: Validation Failed (HTTP 422)")},
			wantCode:      errcode.ErrForgeResponse,
			wantTransient: false,
		},
		{
			name:          "runner error missing gh",
			runErr:        errcode.New(errcode.ErrForgeUnavailable, "gh executable not found in PATH"),
			wantCode:      errcode.ErrForgeUnavailable,
			wantTransient: false,
		},
		{
			name:          "plain runner error wraps as unavailable",
			runErr:        errors.New("exec failed"),
			wantCode:      errcode.ErrForgeUnavailable,
			wantTransient: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &fakeRunner{t: t, handler: func(_ string, _ url.Values) (forge.ExecResult, error) {
				return tc.res, tc.runErr
			}}
			_, err := newTestClient(t, r).ResolvePR(context.Background(), "", 4)
			testutil.AssertErrCode(t, err, tc.wantCode)
			if forge.IsTransient(err) != tc.wantTransient {
				t.Errorf("IsTransient = %v, want %v (err=%v)", forge.IsTransient(err), tc.wantTransient, err)
			}
			if tc.wantSubstr != "" && !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Errorf("err %q missing %q", err.Error(), tc.wantSubstr)
			}
		})
	}
}

func TestEdgeCasesAndProtocolGuards(t *testing.T) {
	pr := samplePR(4, "feat/edge", "v4", headSHA1)

	t.Run("FetchSnapshot invalid prNumber", func(t *testing.T) {
		r := &fakeRunner{t: t, handler: defaultEmptyRoutes(pr)}
		_, err := newTestClient(t, r).FetchSnapshot(context.Background(), 0, forge.SnapshotOptions{})
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	})

	t.Run("count-wrapped bad object, missing fields, negative total_count, maxPages overflow", func(t *testing.T) {
		badBodies := []string{"not-json", `{"total_count":0}`, `{"total_count":-1,"check_runs":[]}`, `{"total_count":1,"check_runs":"bad"}`}
		for _, body := range badBodies {
			r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
				if path == "/repos/no7mks/mdf/commits/"+headSHA1+"/check-runs" {
					return forge.ExecResult{ExitCode: 0, Stdout: []byte(body)}, nil
				}
				return defaultEmptyRoutes(pr)(path, q)
			}}
			_, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
			testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
		}

		// Count-wrapped maxPages overflow
		full100 := make([]map[string]any, 100)
		for i := range full100 {
			full100[i] = map[string]any{"id": i + 1, "name": "c", "status": "completed", "conclusion": "success"}
		}
		rMax := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			if path == "/repos/no7mks/mdf/commits/"+headSHA1+"/check-runs" {
				return jsonOK(map[string]any{"total_count": 500, "check_runs": full100}), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}
		c := newTestClient(t, rMax)
		c.MaxPages = 1
		_, err := c.FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	})

	t.Run("multi-channel run conflict and invalid run metadata", func(t *testing.T) {
		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/no7mks/mdf/actions/runs":
				if q.Get("head_sha") == headSHA1 {
					return jsonOK(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{map[string]any{
							"id": 70, "event": "push", "status": "completed", "conclusion": "success",
							"run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 700,
						}},
					}), nil
				}
			case "/repos/no7mks/mdf/commits/" + headSHA1 + "/statuses":
				return jsonOK([]any{map[string]any{
					"id": 1, "context": "ci", "state": "success", "created_at": prCreated,
					"target_url": "https://github.com/no7mks/mdf/actions/runs/70",
				}}), nil
			case "/repos/no7mks/mdf/actions/runs/70":
				return jsonOK(map[string]any{
					"id": 70, "event": "push", "status": "completed", "conclusion": "failure",
					"run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 700,
				}), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}
		_, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)

		// Negative run_attempt
		rNeg := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			if path == "/repos/no7mks/mdf/actions/runs" && q.Get("head_sha") == headSHA1 {
				return jsonOK(map[string]any{
					"total_count":   1,
					"workflow_runs": []any{map[string]any{"id": 71, "run_attempt": -1, "status": "queued"}},
				}), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}
		_, err = newTestClient(t, rNeg).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	})

	t.Run("details_url bad variants and completed job missing conclusion", func(t *testing.T) {
		badURLs := []string{
			"://bad-url",
			"http://github.com/no7mks/mdf/actions/runs/1",
			"https://gitlab.com/no7mks/mdf/actions/runs/1",
			"https://github.com/other/repo/actions/runs/1",
			"https://github.com/no7mks/mdf/actions/runs/",
			"https://github.com/no7mks/mdf/actions/runs/notanint",
			"https://github.com/no7mks/mdf/actions/runs/1/badseg/2",
			"https://github.com/no7mks/mdf/actions/runs/1/job/0",
			"https://github.com/no7mks/mdf/actions/runs/1/extra",
		}
		for _, u := range badURLs {
			r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
				if path == "/repos/no7mks/mdf/commits/"+headSHA1+"/check-runs" {
					return jsonOK(map[string]any{
						"total_count": 1,
						"check_runs": []any{map[string]any{
							"id": 1, "name": "ci", "status": "completed", "conclusion": "success",
							"app": map[string]any{"slug": "github-actions"}, "details_url": u,
						}},
					}), nil
				}
				return defaultEmptyRoutes(pr)(path, q)
			}}
			_, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
			testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
		}

		// Completed job missing conclusion
		rJob := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/no7mks/mdf/actions/runs":
				if q.Get("head_sha") == headSHA1 {
					return jsonOK(map[string]any{
						"total_count":   1,
						"workflow_runs": []any{map[string]any{"id": 80, "status": "completed", "conclusion": "success", "run_attempt": 1, "head_sha": headSHA1}},
					}), nil
				}
			case "/repos/no7mks/mdf/actions/runs/80/attempts/1/jobs":
				return jsonOK(map[string]any{
					"total_count": 1,
					"jobs":        []any{map[string]any{"id": 801, "name": "j", "status": "completed", "conclusion": ""}},
				}), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}
		_, err := newTestClient(t, rJob).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	})

	t.Run("ig-entry empty-path entry, workflow_id mismatch, zero timestamp, and commit status states", func(t *testing.T) {
		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/no7mks/mdf/commits/" + headSHA1 + "/statuses":
				return jsonOK([]any{
					map[string]any{"id": 1, "context": "ctx-a", "state": "failure", "created_at": "2026-12-25T00:01:00Z"},
					map[string]any{"id": 2, "context": "ctx-a", "state": "pending", "created_at": "2026-12-25T00:01:00Z"},
					map[string]any{"id": 3, "context": "ctx-b", "state": "error", "created_at": "2026-12-25T00:01:00Z"},
					map[string]any{"id": 4, "context": "ctx-c", "state": "failure", "created_at": "2026-12-25T00:01:00Z"},
				}), nil
			case "/repos/no7mks/mdf/actions/runs":
				if q.Get("head_sha") == headSHA1 {
					return jsonOK(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{map[string]any{
							"id": 600, "workflow_id": 900, "path": "", "event": "pull_request_target",
							"status": "completed", "conclusion": "success", "run_attempt": 1,
							"head_sha": headSHA1, "created_at": "2026-12-25T00:05:00Z",
							"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": headSHA1}}},
						}},
					}), nil
				}
				switch q.Get("event") {
				case "workflow_dispatch":
					return jsonOK(map[string]any{
						"total_count": 3,
						"workflow_runs": []any{
							// Empty path -> ignored
							map[string]any{"id": 601, "workflow_id": 900, "path": "", "event": "workflow_dispatch", "display_title": "PR #4 · Verification Requested", "status": "completed", "conclusion": "success", "run_attempt": 1, "created_at": "2026-12-25T00:06:00Z"},
							// Non-standard path -> rejected when entry.Path == ""
							map[string]any{"id": 602, "workflow_id": 900, "path": ".github/workflows/custom.yml", "event": "workflow_dispatch", "display_title": "PR #4 · Verification Requested", "status": "completed", "conclusion": "success", "run_attempt": 1, "created_at": "2026-12-25T00:06:00Z"},
							// Standard path but different workflow_id -> rejected
							map[string]any{"id": 603, "workflow_id": 999, "path": ".github/workflows/integration-gate-checks.yml", "event": "workflow_dispatch", "display_title": "PR #4 · Verification Requested", "status": "completed", "conclusion": "success", "run_attempt": 1, "created_at": "2026-12-25T00:06:00Z"},
						},
					}), nil
				}
			case "/repos/no7mks/mdf/actions/runs/600/attempts/1/jobs":
				return jsonOK(map[string]any{
					"total_count": 1,
					"jobs":        []any{map[string]any{"id": 6001, "name": "ig-entry", "status": "completed", "conclusion": "success"}},
				}), nil
			case "/repos/no7mks/mdf/pulls/4/reviews":
				return jsonOK([]any{
					map[string]any{"id": 1, "user": map[string]any{"login": ""}, "state": "APPROVED", "submitted_at": "2026-12-25T00:01:00Z"},
					map[string]any{"id": 2, "user": map[string]any{"login": "zoe"}, "state": "APPROVED", "body": "lgtm", "submitted_at": "2026-12-25T00:05:00Z"},
				}), nil
			case "/repos/no7mks/mdf/issues/4/comments":
				return jsonOK([]any{
					map[string]any{"id": 1, "user": map[string]any{"login": "u"}, "body": "a", "created_at": "2026-12-25T00:05:00Z"},
				}), nil
			case "/repos/no7mks/mdf/pulls/4/comments":
				return jsonOK([]any{
					map[string]any{"id": 1, "user": map[string]any{"login": "u"}, "body": "b", "updated_at": "2026-12-25T00:05:00Z"},
				}), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}
		snap, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		if err != nil {
			t.Fatalf("FetchSnapshot err: %v", err)
		}
		if !snap.AwaitingIGDownstream {
			t.Errorf("expected AwaitingIGDownstream=true")
		}
		if len(snap.Reviews) != 1 || snap.Reviews[0].State != "APPROVED" {
			t.Errorf("unexpected reviews: %+v", snap.Reviews)
		}
		if len(snap.Comments) != 3 {
			t.Errorf("expected 3 sorted comments, got %+v", snap.Comments)
		}

		// Unknown commit status state -> ERR_FORGE_RESPONSE
		rBadSt := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			if path == "/repos/no7mks/mdf/commits/"+headSHA1+"/statuses" {
				return jsonOK([]any{map[string]any{"id": 1, "context": "x", "state": "weird", "created_at": prCreated}}), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}
		_, err = newTestClient(t, rBadSt).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	})

	t.Run("HTTP 500, HTTP 400, and generic gh exit error classification", func(t *testing.T) {
		for _, tc := range []struct {
			stderr string
			code   errcode.Code
			trans  bool
		}{
			{"gh: Internal Server Error (HTTP 500)", errcode.ErrForgeUnavailable, true},
			{"gh: Bad Request (HTTP 400)", errcode.ErrForgeResponse, false},
			{"gh: unexpected transport failure", errcode.ErrForgeUnavailable, true},
		} {
			r := &fakeRunner{t: t, handler: func(string, url.Values) (forge.ExecResult, error) {
				return forge.ExecResult{ExitCode: 1, Stderr: []byte(tc.stderr)}, nil
			}}
			_, err := newTestClient(t, r).ResolvePR(context.Background(), "", 4)
			testutil.AssertErrCode(t, err, tc.code)
			if forge.IsTransient(err) != tc.trans {
				t.Errorf("%q IsTransient=%v want %v", tc.stderr, forge.IsTransient(err), tc.trans)
			}
		}
	})
}

func TestCrossChannelRunMetadataTransitions(t *testing.T) {
	pr := samplePR(4, "feat/b1-live", "v4", headSHA1)

	makeRunner := func(ch1Run, ch3aRun map[string]any) *fakeRunner {
		return &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/no7mks/mdf/pulls/4":
				return jsonOK(pr), nil
			case "/repos/no7mks/mdf/commits/" + headSHA1 + "/statuses":
				return jsonOK([]any{map[string]any{
					"id": 1, "context": "ci", "state": "pending", "created_at": prCreated,
					"target_url": "https://github.com/no7mks/mdf/actions/runs/500",
				}}), nil
			case "/repos/no7mks/mdf/actions/runs":
				if q.Get("head_sha") == headSHA1 {
					return jsonOK(map[string]any{
						"total_count":   1,
						"workflow_runs": []any{ch1Run},
					}), nil
				}
				return jsonOK(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
			case "/repos/no7mks/mdf/actions/runs/500":
				return jsonOK(ch3aRun), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}
	}

	transientCases := []struct {
		name string
		ch1  map[string]any
		ch3a map[string]any
	}{
		{
			name: "same attempt waiting to queued",
			ch1:  map[string]any{"id": 500, "event": "pull_request", "status": "waiting", "conclusion": "", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
			ch3a: map[string]any{"id": 500, "event": "pull_request", "status": "queued", "conclusion": "", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
		},
		{
			name: "same attempt queued to in_progress",
			ch1:  map[string]any{"id": 500, "event": "pull_request", "status": "queued", "conclusion": "", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
			ch3a: map[string]any{"id": 500, "event": "pull_request", "status": "in_progress", "conclusion": "", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
		},
		{
			name: "same attempt in_progress to completed success",
			ch1:  map[string]any{"id": 500, "event": "pull_request", "status": "in_progress", "conclusion": "", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
			ch3a: map[string]any{"id": 500, "event": "pull_request", "status": "completed", "conclusion": "success", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
		},
		{
			name: "same attempt in_progress to completed failure",
			ch1:  map[string]any{"id": 500, "event": "pull_request", "status": "in_progress", "conclusion": "", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
			ch3a: map[string]any{"id": 500, "event": "pull_request", "status": "completed", "conclusion": "failure", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
		},
		{
			name: "higher attempt rerun started after failed attempt 1",
			ch1:  map[string]any{"id": 500, "event": "pull_request", "status": "completed", "conclusion": "failure", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
			ch3a: map[string]any{"id": 500, "event": "pull_request", "status": "in_progress", "conclusion": "", "run_attempt": 2, "head_sha": headSHA1, "check_suite_id": 5000},
		},
		{
			name: "higher attempt legitimately reaches different completed conclusion",
			ch1:  map[string]any{"id": 500, "event": "pull_request", "status": "completed", "conclusion": "failure", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
			ch3a: map[string]any{"id": 500, "event": "pull_request", "status": "completed", "conclusion": "success", "run_attempt": 2, "head_sha": headSHA1, "check_suite_id": 5000},
		},
	}

	for _, tc := range transientCases {
		t.Run("transient/"+tc.name, func(t *testing.T) {
			_, err := newTestClient(t, makeRunner(tc.ch1, tc.ch3a)).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
			testutil.AssertErrCode(t, err, errcode.ErrForgeUnavailable)
			if !forge.IsTransient(err) {
				t.Fatalf("expected transient ERR_FORGE_UNAVAILABLE for %s, got non-transient err=%v", tc.name, err)
			}
		})
	}

	hardProtocolCases := []struct {
		name string
		ch1  map[string]any
		ch3a map[string]any
	}{
		{
			name: "same attempt mutually exclusive completed conclusions",
			ch1:  map[string]any{"id": 500, "event": "pull_request", "status": "completed", "conclusion": "success", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
			ch3a: map[string]any{"id": 500, "event": "pull_request", "status": "completed", "conclusion": "failure", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
		},
		{
			name: "same attempt terminal regression completed to in_progress",
			ch1:  map[string]any{"id": 500, "event": "pull_request", "status": "completed", "conclusion": "success", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
			ch3a: map[string]any{"id": 500, "event": "pull_request", "status": "in_progress", "conclusion": "", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
		},
		{
			name: "same attempt non-terminal regression in_progress to queued",
			ch1:  map[string]any{"id": 500, "event": "pull_request", "status": "in_progress", "conclusion": "", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
			ch3a: map[string]any{"id": 500, "event": "pull_request", "status": "queued", "conclusion": "", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
		},
		{
			name: "same attempt unknown non-terminal status",
			ch1:  map[string]any{"id": 500, "event": "pull_request", "status": "mystery_state", "conclusion": "", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
			ch3a: map[string]any{"id": 500, "event": "pull_request", "status": "in_progress", "conclusion": "", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
		},
		{
			name: "attempt rollback 2 to 1",
			ch1:  map[string]any{"id": 500, "event": "pull_request", "status": "in_progress", "conclusion": "", "run_attempt": 2, "head_sha": headSHA1, "check_suite_id": 5000},
			ch3a: map[string]any{"id": 500, "event": "pull_request", "status": "completed", "conclusion": "success", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
		},
		{
			name: "identity conflict check_suite_id mismatch even on higher attempt",
			ch1:  map[string]any{"id": 500, "event": "pull_request", "status": "in_progress", "conclusion": "", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
			ch3a: map[string]any{"id": 500, "event": "pull_request", "status": "completed", "conclusion": "success", "run_attempt": 2, "head_sha": headSHA1, "check_suite_id": 9999},
		},
		{
			name: "identity conflict head_sha mismatch even on monotonic status advance",
			ch1:  map[string]any{"id": 500, "event": "pull_request", "status": "in_progress", "conclusion": "", "run_attempt": 1, "head_sha": headSHA1, "check_suite_id": 5000},
			ch3a: map[string]any{"id": 500, "event": "pull_request", "status": "completed", "conclusion": "success", "run_attempt": 1, "head_sha": headSHA2, "check_suite_id": 5000},
		},
	}

	for _, tc := range hardProtocolCases {
		t.Run("protocol_error/"+tc.name, func(t *testing.T) {
			_, err := newTestClient(t, makeRunner(tc.ch1, tc.ch3a)).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
			testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
			if forge.IsTransient(err) {
				t.Fatalf("expected non-transient ERR_FORGE_RESPONSE for %s, got transient err=%v", tc.name, err)
			}
		})
	}
}

func TestObservedGitHubPR114AndPR119ShapesAndDispatchScanGuard(t *testing.T) {
	t.Run("PR #119 shape pull_request head_branch=HeadRef head_sha=HeadSHA pull_requests=[] correlated without false positive or dispatch scan", func(t *testing.T) {
		const pr119SHA = "a752add9dd7277493aaf65cb5cb22a9085fd3d4a"
		pr := samplePR(119, "no7mks/mdf-115-step-2b", "v4", pr119SHA)
		dispatchScanned := false
		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/no7mks/mdf/pulls/119":
				return jsonOK(pr), nil
			case "/repos/no7mks/mdf/commits/" + pr119SHA + "/check-runs":
				return jsonOK(map[string]any{
					"total_count": 1,
					"check_runs": []any{map[string]any{
						"id": 9101, "name": "test", "status": "completed", "conclusion": "success",
						"app":         map[string]any{"slug": "github-actions"},
						"details_url": "https://github.com/no7mks/mdf/actions/runs/51688681289/job/9101",
						"check_suite": map[string]any{"id": 8119},
					}},
				}), nil
			case "/repos/no7mks/mdf/commits/" + pr119SHA + "/statuses",
				"/repos/no7mks/mdf/pulls/119/reviews",
				"/repos/no7mks/mdf/issues/119/comments",
				"/repos/no7mks/mdf/pulls/119/comments":
				return jsonOK([]any{}), nil
			case "/repos/no7mks/mdf/actions/runs":
				if q.Get("event") == "workflow_dispatch" {
					dispatchScanned = true
				}
				if q.Get("head_sha") == pr119SHA {
					return jsonOK(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{map[string]any{
							"id": 51688681289, "name": "CI", "path": ".github/workflows/ci.yml",
							"event": "pull_request", "status": "completed", "conclusion": "success",
							"run_attempt": 1, "head_branch": "no7mks/mdf-115-step-2b", "head_sha": pr119SHA,
							"check_suite_id": 8119, "pull_requests": []any{},
						}},
					}), nil
				}
				if q.Get("event") == "pull_request" {
					return jsonOK(map[string]any{
						"total_count": 2,
						"workflow_runs": []any{
							map[string]any{
								"id": 51688681289, "name": "CI", "path": ".github/workflows/ci.yml",
								"event": "pull_request", "status": "completed", "conclusion": "success",
								"run_attempt": 1, "head_branch": "no7mks/mdf-115-step-2b", "head_sha": pr119SHA,
								"check_suite_id": 8119, "pull_requests": []any{},
							},
							// Unrelated stale SHA run with pull_requests=[] must NOT leak via Channel 2.
							map[string]any{
								"id": 51688680000, "name": "Old CI", "path": ".github/workflows/ci.yml",
								"event": "pull_request", "status": "completed", "conclusion": "failure",
								"run_attempt": 1, "head_branch": "no7mks/mdf-115-step-2b", "head_sha": headSHA2,
								"check_suite_id": 8100, "pull_requests": []any{},
							},
						},
					}), nil
				}
				return jsonOK(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
			case "/repos/no7mks/mdf/actions/runs/51688681289":
				return jsonOK(map[string]any{
					"id": 51688681289, "name": "CI", "path": ".github/workflows/ci.yml",
					"event": "pull_request", "status": "completed", "conclusion": "success",
					"run_attempt": 1, "head_branch": "no7mks/mdf-115-step-2b", "head_sha": pr119SHA,
					"check_suite_id": 8119, "pull_requests": []any{},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/51688681289/attempts/1/jobs":
				return jsonOK(map[string]any{
					"total_count": 1,
					"jobs":        []any{map[string]any{"id": 9101, "name": "test", "status": "completed", "conclusion": "success"}},
				}), nil
			}
			return forge.ExecResult{ExitCode: 1, Stderr: []byte("gh: Not Found (HTTP 404)")}, nil
		}}

		snap, err := newTestClient(t, r).FetchSnapshot(context.Background(), 119, forge.SnapshotOptions{})
		if err != nil {
			t.Fatalf("FetchSnapshot PR #119 shape err: %v", err)
		}
		if dispatchScanned {
			t.Errorf("non-IG PR #119 must not scan repo-wide workflow_dispatch history")
		}
		if snap.AwaitingIGDownstream {
			t.Errorf("non-IG PR #119 must not set AwaitingIGDownstream")
		}
		var sawWorkflow, sawJob bool
		for _, ch := range snap.Checks {
			if ch.RunID == 51688680000 {
				t.Errorf("unrelated stale SHA run leaked into Checks: %+v", ch)
			}
			if ch.Kind == "workflow" && ch.RunID == 51688681289 && ch.Conclusion == "success" {
				sawWorkflow = true
			}
			if ch.Kind == "job" && ch.RunID == 51688681289 && ch.Name == "test" && ch.Conclusion == "success" {
				sawJob = true
			}
		}
		if !sawWorkflow || !sawJob {
			t.Fatalf("expected PR #119 workflow+job correlated via existing channels, got %+v", snap.Checks)
		}
	})

	t.Run("PR #114 shape pull_request_target head_branch=HeadRef head_sha=HeadSHA pull_requests=[] covers both non-IG and IG entry without miss", func(t *testing.T) {
		const pr114SHA = "b634f5ff1ad3e58aef3fef3940876dba6bc3b65b"

		for _, isIG := range []bool{false, true} {
			name := "non_ig"
			wfPath := ".github/workflows/auto-merge.yml"
			if isIG {
				name = "ig_entry"
				wfPath = ".github/workflows/integration-gate-checks.yml"
			}
			t.Run(name, func(t *testing.T) {
				pr := samplePR(114, "no7mks/mdf-104-v3-integrated", "master", pr114SHA)
				dispatchScanned := false
				r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
					switch path {
					case "/repos/no7mks/mdf/pulls/114":
						return jsonOK(pr), nil
					case "/repos/no7mks/mdf/commits/" + pr114SHA + "/check-runs":
						return jsonOK(map[string]any{"total_count": 0, "check_runs": []any{}}), nil
					case "/repos/no7mks/mdf/commits/" + pr114SHA + "/statuses",
						"/repos/no7mks/mdf/pulls/114/reviews",
						"/repos/no7mks/mdf/issues/114/comments",
						"/repos/no7mks/mdf/pulls/114/comments":
						return jsonOK([]any{}), nil
					case "/repos/no7mks/mdf/actions/runs":
						if q.Get("head_sha") == pr114SHA {
							// Observed PR #114 shape: pull_request_target with head_branch=HeadRef, head_sha=HeadSHA, pull_requests=[].
							return jsonOK(map[string]any{
								"total_count": 1,
								"workflow_runs": []any{map[string]any{
									"id": 51583561399, "workflow_id": 514, "name": "PRT", "path": wfPath,
									"event": "pull_request_target", "status": "completed", "conclusion": "success",
									"run_attempt": 1, "head_branch": "no7mks/mdf-104-v3-integrated", "head_sha": pr114SHA,
									"created_at": "2026-12-25T00:05:00Z", "pull_requests": []any{},
								}},
							}), nil
						}
						if q.Get("event") == "pull_request_target" {
							// Observed on GitHub for PR #114: branch=master returns total_count=0.
							if q.Get("branch") != "master" {
								t.Errorf("pull_request_target branch=%q, want master", q.Get("branch"))
							}
							return jsonOK(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
						}
						if q.Get("event") == "workflow_dispatch" {
							dispatchScanned = true
							return jsonOK(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
						}
						return jsonOK(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
					case "/repos/no7mks/mdf/actions/runs/51583561399/attempts/1/jobs":
						return jsonOK(map[string]any{
							"total_count": 1,
							"jobs":        []any{map[string]any{"id": 1141, "name": "cond-job", "status": "completed", "conclusion": "skipped"}},
						}), nil
					}
					return forge.ExecResult{ExitCode: 1, Stderr: []byte("gh: Not Found (HTTP 404)")}, nil
				}}

				snap, err := newTestClient(t, r).FetchSnapshot(context.Background(), 114, forge.SnapshotOptions{})
				if err != nil {
					t.Fatalf("FetchSnapshot PR #114 %s err: %v", name, err)
				}
				if snap.AwaitingIGDownstream != isIG {
					t.Errorf("AwaitingIGDownstream = %v, want %v", snap.AwaitingIGDownstream, isIG)
				}
				if dispatchScanned != isIG {
					t.Errorf("workflow_dispatch scanned = %v, want %v", dispatchScanned, isIG)
				}
				var sawExpectedSkip bool
				for _, ch := range snap.Checks {
					if ch.Kind == "job" && ch.RunID == 51583561399 && ch.Name == "cond-job" && ch.ExpectedSkip {
						sawExpectedSkip = true
					}
				}
				if !sawExpectedSkip {
					t.Errorf("expected pull_request_target skipped job ExpectedSkip=true, got %+v", snap.Checks)
				}
			})
		}
	})

	t.Run("merged PR skips repo-wide workflow_dispatch scan even with IG pull_request_target run", func(t *testing.T) {
		pr := samplePR(4, "feat/merged", "v4", headSHA1)
		pr["state"] = "closed"
		pr["merged"] = true
		pr["merge_commit_sha"] = mergeSHA
		dispatchScanned := false
		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/no7mks/mdf/pulls/4":
				return jsonOK(pr), nil
			case "/repos/no7mks/mdf/commits/" + mergeSHA + "/statuses":
				return jsonOK([]any{}), nil
			case "/repos/no7mks/mdf/actions/runs":
				if q.Get("event") == "workflow_dispatch" {
					dispatchScanned = true
				}
				if q.Get("head_sha") == headSHA1 {
					return jsonOK(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{map[string]any{
							"id": 900, "path": ".github/workflows/integration-gate-checks.yml",
							"event": "pull_request_target", "status": "completed", "conclusion": "success",
							"run_attempt": 1, "head_sha": headSHA1, "pull_requests": []any{},
						}},
					}), nil
				}
				return jsonOK(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
			case "/repos/no7mks/mdf/actions/runs/900/attempts/1/jobs":
				return jsonOK(map[string]any{"total_count": 0, "jobs": []any{}}), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}

		snap, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		if err != nil {
			t.Fatalf("FetchSnapshot merged PR err: %v", err)
		}
		if dispatchScanned {
			t.Errorf("merged PR must skip repo-wide workflow_dispatch scan")
		}
		if snap.AwaitingIGDownstream {
			t.Errorf("merged PR must have AwaitingIGDownstream=false")
		}
	})
}

func TestReleaseHighDensityPagination(t *testing.T) {
	testutil.RequireReleaseTier(t)

	pr := samplePR(4, "feat/rel", "v4", headSHA1)
	const totalItems = 355 // 4 pages: 100 + 100 + 100 + 55
	r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
		page, _ := strconv.Atoi(q.Get("page"))
		pageItems := func(kind string) []map[string]any {
			start := (page - 1) * 100
			if start >= totalItems {
				return []map[string]any{}
			}
			n := totalItems - start
			if n > 100 {
				n = 100
			}
			out := make([]map[string]any, 0, n)
			for i := 0; i < n; i++ {
				id := start + i + 1
				if kind == "check" {
					out = append(out, map[string]any{
						"id": id, "name": fmt.Sprintf("rel-check-%d", id),
						"status": "completed", "conclusion": "success",
						"app": map[string]any{"slug": "external-ci"},
					})
				} else {
					out = append(out, map[string]any{
						"id": id, "user": map[string]any{"login": "bot"},
						"body":       fmt.Sprintf("comment-%d", id),
						"updated_at": time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC).Add(time.Duration(id) * time.Second).Format(time.RFC3339),
					})
				}
			}
			return out
		}
		switch path {
		case "/repos/no7mks/mdf/commits/" + headSHA1 + "/check-runs":
			return jsonOK(map[string]any{"total_count": totalItems, "check_runs": pageItems("check")}), nil
		case "/repos/no7mks/mdf/issues/4/comments":
			return jsonOK(pageItems("comment")), nil
		}
		return defaultEmptyRoutes(pr)(path, q)
	}}

	snap, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
	if err != nil {
		t.Fatalf("FetchSnapshot err: %v", err)
	}
	if len(snap.Checks) != totalItems || len(snap.Comments) != totalItems {
		t.Fatalf("got checks=%d comments=%d, want %d each", len(snap.Checks), len(snap.Comments), totalItems)
	}
}

func TestB1CounterexamplesAndKnownRunAttribution(t *testing.T) {
	const (
		oldSHA = headSHA2
		newSHA = headSHA1
	)

	workflowIDs := func(snap forge.PRSnapshot) []int64 {
		var ids []int64
		for _, ch := range snap.Checks {
			if ch.Kind == "workflow" {
				ids = append(ids, ch.RunID)
			}
		}
		return ids
	}

	// CE1: Drifted old base-branch & source-branch PRT runs must NOT leak into Checks or poison IG EarliestCreatedAt.
	t.Run("CE1_drifted_old_PRT_neither_leaks_nor_poisons_IG_time_window", func(t *testing.T) {
		pr := samplePR(4, "feat/branch", "v4", newSHA)
		pr["head"].(map[string]any)["repo"] = map[string]any{"full_name": "no7mks/mdf"}
		pr["base"].(map[string]any)["repo"] = map[string]any{"full_name": "no7mks/mdf"}
		oldEntryTime := "2026-12-25T00:05:00Z"
		oldDispatchTime := "2026-12-25T00:06:00Z"
		newEntryTime := "2026-12-25T00:10:00Z"

		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/no7mks/mdf/pulls/4":
				return jsonOK(pr), nil
			case "/repos/no7mks/mdf/actions/runs":
				if q.Get("head_sha") == newSHA {
					// Real GitHub current-head IG entry (head_branch=HeadRef, head_sha=newSHA) plus a run belonging to another PR #99.
					return jsonOK(map[string]any{
						"total_count": 2,
						"workflow_runs": []any{
							map[string]any{
								"id": 200, "workflow_id": 500, "name": "IG",
								"path": ".github/workflows/integration-gate-checks.yml",
								"event": "pull_request_target", "status": "completed", "conclusion": "success",
								"run_attempt": 1, "head_branch": "feat/branch", "head_sha": newSHA,
								"head_repository": map[string]any{"full_name": "no7mks/mdf"},
								"created_at": newEntryTime,
								"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": newSHA}}},
							},
							// Run on same commit SHA explicitly owned by another PR #99 -> rejected by runBelongsToOtherPR.
							map[string]any{
								"id": 299, "workflow_id": 599, "name": "OtherPR",
								"event": "pull_request", "status": "completed", "conclusion": "failure",
								"run_attempt": 1, "head_branch": "feat/other", "head_sha": newSHA,
								"head_repository": map[string]any{"full_name": "no7mks/mdf"},
								"pull_requests": []any{map[string]any{"number": 99, "head": map[string]any{"sha": newSHA}}},
							},
						},
					}), nil
				}
				switch q.Get("event") {
				case "pull_request_target":
					return jsonOK(map[string]any{
						"total_count": 3,
						"workflow_runs": []any{
							// Old unanchored base-branch IG entry with drifted pull_requests -> MUST be rejected
							map[string]any{
								"id": 100, "workflow_id": 500, "name": "IG",
								"path": ".github/workflows/integration-gate-checks.yml",
								"event": "pull_request_target", "status": "completed", "conclusion": "success",
								"run_attempt": 1, "head_branch": "v4", "head_sha": baseSHA,
								"created_at": oldEntryTime,
								"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": newSHA}}},
							},
							// Old unanchored failed base-branch PRT with drifted pull_requests -> MUST be rejected
							map[string]any{
								"id": 101, "workflow_id": 501, "name": "BaseTriage",
								"path": ".github/workflows/triage.yml",
								"event": "pull_request_target", "status": "completed", "conclusion": "failure",
								"run_attempt": 1, "head_branch": "v4", "head_sha": baseSHA,
								"created_at": oldEntryTime,
								"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": newSHA}}},
							},
							// Old source-branch IG entry on oldSHA with drifted pull_requests -> MUST be rejected
							map[string]any{
								"id": 103, "workflow_id": 500, "name": "IG",
								"path": ".github/workflows/integration-gate-checks.yml",
								"event": "pull_request_target", "status": "completed", "conclusion": "success",
								"run_attempt": 1, "head_branch": "feat/branch", "head_sha": oldSHA,
								"created_at": oldEntryTime,
								"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": newSHA}}},
							},
						},
					}), nil
				case "workflow_dispatch":
					return jsonOK(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{
							// Old IG downstream run created at 00:06 (< 00:10) -> MUST be rejected
							map[string]any{
								"id": 102, "workflow_id": 500, "name": "IG",
								"path": ".github/workflows/integration-gate-checks.yml",
								"event": "workflow_dispatch",
								"display_title": "PR #4 → v4 · Verification Requested",
								"status": "completed", "conclusion": "success",
								"run_attempt": 1, "head_branch": "v4", "head_sha": baseSHA,
								"created_at": oldDispatchTime, "pull_requests": []any{},
							},
						},
					}), nil
				}
			case "/repos/no7mks/mdf/actions/runs/200/attempts/1/jobs":
				return jsonOK(map[string]any{"total_count": 1, "jobs": []any{map[string]any{"id": 1, "name": "ig-entry", "status": "completed", "conclusion": "success"}}}), nil
			case "/repos/no7mks/mdf/actions/runs/100/attempts/1/jobs",
				"/repos/no7mks/mdf/actions/runs/101/attempts/1/jobs",
				"/repos/no7mks/mdf/actions/runs/102/attempts/1/jobs",
				"/repos/no7mks/mdf/actions/runs/103/attempts/1/jobs":
				t.Fatalf("must not fetch jobs for rejected stale/unanchored run: %s", path)
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}

		snap, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		if err != nil {
			t.Fatalf("FetchSnapshot err: %v", err)
		}
		ids := workflowIDs(snap)
		if len(ids) != 1 || ids[0] != 200 {
			t.Fatalf("workflow IDs = %v, want [200]", ids)
		}
		if !snap.AwaitingIGDownstream {
			t.Fatalf("expected AwaitingIGDownstream=true when only stale downstream 102 exists")
		}
	})

	// CE2: Same-name fork PR (forker/mdf:v4 -> no7mks/mdf:v4), cross-fork collision, --known-run isolation,
	// deleted fork, and IG fork skip.
	t.Run("CE2_same_name_fork_repo_identity_and_IG_fork_contract", func(t *testing.T) {
		pr := samplePR(4, "v4", "v4", newSHA)
		pr["head"].(map[string]any)["repo"] = map[string]any{"full_name": "forker/mdf"}
		pr["base"].(map[string]any)["repo"] = map[string]any{"full_name": "no7mks/mdf"}

		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/no7mks/mdf/pulls/4":
				return jsonOK(pr), nil
			case "/repos/no7mks/mdf/actions/runs":
				if q.Get("head_sha") == newSHA {
					return jsonOK(map[string]any{
						"total_count": 3,
						"workflow_runs": []any{
							// Upstream push run at same SHA -> wrong head_repository, MUST be rejected
							map[string]any{
								"id": 301, "name": "Upstream Push", "event": "push", "status": "completed", "conclusion": "failure",
								"run_attempt": 1, "head_branch": "v4", "head_sha": newSHA,
								"head_repository": map[string]any{"full_name": "no7mks/mdf"},
							},
							// Competing fork run at same SHA -> wrong head_repository, MUST be rejected
							map[string]any{
								"id": 302, "name": "Other Fork", "event": "pull_request_target", "status": "completed", "conclusion": "failure",
								"run_attempt": 1, "head_branch": "v4", "head_sha": newSHA,
								"head_repository": map[string]any{"full_name": "otherfork/mdf"},
							},
							// Matching fork IG entry run (on real IG, fork ig-entry exits 0 without dispatching downstream!)
							map[string]any{
								"id": 303, "name": "IG Entry", "path": ".github/workflows/integration-gate-checks.yml",
								"event": "pull_request_target", "status": "completed", "conclusion": "success",
								"run_attempt": 1, "head_branch": "v4", "head_sha": newSHA,
								"head_repository": map[string]any{"full_name": "Forker/MDF"},
								"pull_requests": []any{},
							},
						},
					}), nil
				}
				if q.Get("event") == "pull_request_target" && q.Get("branch") == "v4" {
					return jsonOK(map[string]any{
						"total_count": 1,
						"workflow_runs": []any{
							// Old fork PRT on oldSHA with drifted pull_requests (exact CE2!) -> MUST be rejected
							map[string]any{
								"id": 300, "name": "PRT", "path": ".github/workflows/triage.yml",
								"event": "pull_request_target", "status": "completed", "conclusion": "failure",
								"run_attempt": 1, "head_branch": "v4", "head_sha": oldSHA,
								"head_repository": map[string]any{"full_name": "forker/mdf"},
								"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": newSHA}}},
							},
						},
					}), nil
				}
				if q.Get("event") == "workflow_dispatch" {
					t.Fatalf("cross-repo fork PR must not scan IG workflow_dispatch")
				}
			case "/repos/no7mks/mdf/actions/runs/300":
				return jsonOK(map[string]any{
					"id": 300, "name": "PRT", "path": ".github/workflows/triage.yml",
					"event": "pull_request_target", "status": "completed", "conclusion": "failure",
					"run_attempt": 1, "head_branch": "v4", "head_sha": oldSHA,
					"head_repository": map[string]any{"full_name": "forker/mdf"},
					"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": newSHA}}},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/301":
				return jsonOK(map[string]any{
					"id": 301, "name": "Upstream Push", "event": "push", "status": "completed", "conclusion": "failure",
					"run_attempt": 1, "head_branch": "v4", "head_sha": newSHA,
					"head_repository": map[string]any{"full_name": "no7mks/mdf"},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/303/attempts/1/jobs":
				return jsonOK(map[string]any{"total_count": 1, "jobs": []any{map[string]any{"id": 1, "name": "ig-entry", "status": "completed", "conclusion": "success"}}}), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}

		snap, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{
			KnownRunIDs: []int64{300, 301},
		})
		if err != nil {
			t.Fatalf("FetchSnapshot err: %v", err)
		}
		ids := workflowIDs(snap)
		if len(ids) != 1 || ids[0] != 303 {
			t.Fatalf("workflow IDs = %v, want [303]", ids)
		}
		if snap.AwaitingIGDownstream {
			t.Fatalf("cross-repo fork PR must have AwaitingIGDownstream=false per real IG contract")
		}

		// Deleted fork (head.repo == null, base.repo != null) rejects upstream repo runs while keeping fork runs.
		prDeleted := samplePR(4, "v4", "v4", newSHA)
		prDeleted["head"].(map[string]any)["repo"] = nil
		prDeleted["base"].(map[string]any)["repo"] = map[string]any{"full_name": "no7mks/mdf"}
		rDel := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/no7mks/mdf/pulls/4":
				return jsonOK(prDeleted), nil
			case "/repos/no7mks/mdf/actions/runs":
				if q.Get("head_sha") == newSHA {
					return jsonOK(map[string]any{
						"total_count": 2,
						"workflow_runs": []any{
							map[string]any{"id": 310, "event": "push", "status": "completed", "conclusion": "failure", "run_attempt": 1, "head_sha": newSHA, "head_repository": map[string]any{"full_name": "no7mks/mdf"}},
							map[string]any{"id": 311, "event": "pull_request_target", "status": "completed", "conclusion": "success", "run_attempt": 1, "head_sha": newSHA, "head_repository": nil},
						},
					}), nil
				}
			case "/repos/no7mks/mdf/actions/runs/311/attempts/1/jobs":
				return jsonOK(map[string]any{"total_count": 0, "jobs": []any{}}), nil
			}
			return defaultEmptyRoutes(prDeleted)(path, q)
		}}
		snapDel, err := newTestClient(t, rDel).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{})
		if err != nil {
			t.Fatalf("deleted fork err: %v", err)
		}
		if got := workflowIDs(snapDel); len(got) != 1 || got[0] != 311 {
			t.Fatalf("deleted fork workflow IDs = %v, want [311]", got)
		}
	})

	// CE3 (S1) + CE4 + --known-run vs --origin-run separation.
	t.Run("CE3_CE4_and_known_run_vs_origin_run_separation", func(t *testing.T) {
		pr := samplePR(4, "feat/ig", "v4", newSHA)
		dispatchScanned := false
		r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
			switch path {
			case "/repos/no7mks/mdf/pulls/4":
				return jsonOK(pr), nil
			case "/repos/no7mks/mdf/actions/runs":
				if q.Get("event") == "workflow_dispatch" {
					dispatchScanned = true
					return jsonOK(map[string]any{
						"total_count": 2,
						"workflow_runs": []any{
							// Valid downstream for recovered IG entry 401 (CE3)
							map[string]any{
								"id": 402, "workflow_id": 500, "name": "IG",
								"path": ".github/workflows/integration-gate-checks.yml",
								"event": "workflow_dispatch",
								"display_title": "PR #4 → v4 · Verification Requested",
								"status": "completed", "conclusion": "success",
								"run_attempt": 1, "head_branch": "v4", "head_sha": baseSHA,
								"created_at": "2026-12-25T00:06:00Z", "pull_requests": []any{},
							},
							// CE4: workflow_dispatch with drifted pull_requests and head_sha=baseSHA -> MUST be rejected
							map[string]any{
								"id": 502, "workflow_id": 500, "name": "IG",
								"path": ".github/workflows/integration-gate-checks.yml",
								"event": "workflow_dispatch",
								"display_title": "PR #4 → v4 · Verification Requested",
								"status": "completed", "conclusion": "failure",
								"run_attempt": 1, "head_branch": "v4", "head_sha": baseSHA,
								"created_at": "2026-12-25T00:06:00Z",
								"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": newSHA}}},
							},
						},
					}), nil
				}
				return jsonOK(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
			case "/repos/no7mks/mdf/actions/runs/50":
				return jsonOK(map[string]any{
					"id": 50, "name": "Open PR", "path": ".github/workflows/open-pr.yml",
					"event": "workflow_dispatch", "status": "completed", "conclusion": "success",
					"run_attempt": 1, "head_sha": baseSHA, "pull_requests": []any{},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/401":
				return jsonOK(map[string]any{
					"id": 401, "workflow_id": 500, "name": "IG",
					"path": ".github/workflows/integration-gate-checks.yml",
					"event": "pull_request_target", "status": "completed", "conclusion": "success",
					"run_attempt": 1, "head_branch": "feat/ig", "head_sha": newSHA,
					"created_at": "2026-12-25T00:05:00Z", "pull_requests": []any{},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/403":
				// Legacy candidate.yml downstream passed BEFORE 401 in KnownRunIDs (dropped by dual-caller rule)
				return jsonOK(map[string]any{
					"id": 403, "workflow_id": 500, "name": "IG",
					"path": ".github/workflows/integration-gate-candidate.yml",
					"event": "workflow_dispatch",
					"display_title": "PR #4 → v4 · Verification Requested",
					"status": "completed", "conclusion": "success",
					"run_attempt": 1, "head_branch": "v4", "head_sha": baseSHA,
					"created_at": "2026-12-25T00:07:00Z", "pull_requests": []any{},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/501":
				// CE4 stale base PRT via --known-run -> MUST be rejected
				return jsonOK(map[string]any{
					"id": 501, "workflow_id": 500, "name": "IG",
					"path": ".github/workflows/integration-gate-checks.yml",
					"event": "pull_request_target", "status": "completed", "conclusion": "failure",
					"run_attempt": 1, "head_branch": "v4", "head_sha": baseSHA,
					"created_at": "2026-12-25T00:01:00Z",
					"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": newSHA}}},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/502":
				return jsonOK(map[string]any{
					"id": 502, "workflow_id": 500, "name": "IG",
					"path": ".github/workflows/integration-gate-checks.yml",
					"event": "workflow_dispatch", "status": "completed", "conclusion": "failure",
					"run_attempt": 1, "head_branch": "v4", "head_sha": baseSHA,
					"created_at": "2026-12-25T00:06:00Z",
					"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": newSHA}}},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/401/attempts/1/jobs":
				return jsonOK(map[string]any{"total_count": 1, "jobs": []any{map[string]any{"id": 1, "name": "ig-entry", "status": "completed", "conclusion": "success"}}}), nil
			case "/repos/no7mks/mdf/actions/runs/50/attempts/1/jobs",
				"/repos/no7mks/mdf/actions/runs/402/attempts/1/jobs",
				"/repos/no7mks/mdf/actions/runs/405/attempts/1/jobs":
				return jsonOK(map[string]any{"total_count": 0, "jobs": []any{}}), nil
			case "/repos/no7mks/mdf/actions/runs/405":
				// Current-head pull_request run recovered via --known-run (non-PRT path).
				return jsonOK(map[string]any{
					"id": 405, "name": "CI", "event": "pull_request", "status": "completed", "conclusion": "success",
					"run_attempt": 1, "head_branch": "feat/ig", "head_sha": newSHA,
					"head_repository": map[string]any{"full_name": "no7mks/mdf"},
				}), nil
			case "/repos/no7mks/mdf/actions/runs/402":
				// Deferred dispatch 402 passed in KnownRunIDs before 401 AND also returned by scanIGDispatches (deduped).
				return jsonOK(map[string]any{
					"id": 402, "workflow_id": 500, "name": "IG",
					"path": ".github/workflows/integration-gate-checks.yml",
					"event": "workflow_dispatch",
					"display_title": "PR #4 → v4 · Verification Requested",
					"status": "completed", "conclusion": "success",
					"run_attempt": 1, "head_branch": "v4", "head_sha": baseSHA,
					"created_at": "2026-12-25T00:06:00Z", "pull_requests": []any{},
				}), nil
			}
			return defaultEmptyRoutes(pr)(path, q)
		}}

		snap, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{
			OriginRunIDs: []int64{50},
			KnownRunIDs:  []int64{0, 50, 402, 403, 401, 405, 501, 502},
		})
		if err != nil {
			t.Fatalf("FetchSnapshot err: %v", err)
		}
		if !dispatchScanned || snap.AwaitingIGDownstream {
			t.Fatalf("expected CE3 known PRT recovery to scan dispatches and clear AwaitingIGDownstream: scanned=%v awaiting=%v", dispatchScanned, snap.AwaitingIGDownstream)
		}
		// 50 (origin), 401 (known IG entry), 402 (scanned IG checks.yml downstream, deduped from deferred), 405 (known current-head PR run);
		// 403 (legacy candidate.yml dropped by dual-caller rule), 501 & 502 (CE4 rejected).
		want := []int64{50, 401, 402, 405}
		if got := workflowIDs(snap); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("workflow IDs = %v, want %v", got, want)
		}
	})

	// O3 direct counterexample: Channel 3b workflow_dispatch returns empty list (lagged), and KnownRunIDs arrives
	// in reverse order [downstream=402, ig_entry=401] (plus forward order [401, 402]) -> deferredKnownDispatches
	// must recover both [401, 402] and clear AwaitingIGDownstream; also verify merged PR --known-run keeps MergeCommitSHA
	// while rejecting stale old-SHA and drifted PRT runs.
	t.Run("deferred_known_dispatch_empty_list_reverse_order_and_merged_fallback", func(t *testing.T) {
		pr := samplePR(4, "feat/ig", "v4", newSHA)
		for _, tc := range []struct {
			name     string
			knownIDs []int64
		}{
			{name: "reverse_order_402_then_401", knownIDs: []int64{404, 402, 401}},
			{name: "forward_order_401_then_402", knownIDs: []int64{401, 402, 404}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dispatchScanned := false
				r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
					switch path {
					case "/repos/no7mks/mdf/pulls/4":
						return jsonOK(pr), nil
					case "/repos/no7mks/mdf/actions/runs":
						if q.Get("event") == "workflow_dispatch" {
							dispatchScanned = true
						}
						// Both Channel 1/2 AND Channel 3b workflow_dispatch return empty list (API replica lag).
						return jsonOK(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
					case "/repos/no7mks/mdf/actions/runs/401":
						return jsonOK(map[string]any{
							"id": 401, "workflow_id": 500, "name": "IG",
							"path": ".github/workflows/integration-gate-checks.yml",
							"event": "pull_request_target", "status": "completed", "conclusion": "success",
							"run_attempt": 1, "head_branch": "feat/ig", "head_sha": newSHA,
							"created_at": "2026-12-25T00:05:00Z", "pull_requests": []any{},
						}), nil
					case "/repos/no7mks/mdf/actions/runs/402":
						return jsonOK(map[string]any{
							"id": 402, "workflow_id": 500, "name": "IG",
							"path": ".github/workflows/integration-gate-checks.yml",
							"event": "workflow_dispatch",
							"display_title": "PR #4 → v4 · Verification Requested",
							"status": "completed", "conclusion": "success",
							"run_attempt": 1, "head_branch": "v4", "head_sha": baseSHA,
							"created_at": "2026-12-25T00:06:00Z", "pull_requests": []any{},
						}), nil
					case "/repos/no7mks/mdf/actions/runs/404":
						// Stale IG downstream created BEFORE 401 -> must be rejected by deferredKnownDispatches time bound.
						return jsonOK(map[string]any{
							"id": 404, "workflow_id": 500, "name": "IG",
							"path": ".github/workflows/integration-gate-checks.yml",
							"event": "workflow_dispatch",
							"display_title": "PR #4 → v4 · Verification Requested",
							"status": "completed", "conclusion": "failure",
							"run_attempt": 1, "head_branch": "v4", "head_sha": baseSHA,
							"created_at": "2026-12-25T00:01:00Z", "pull_requests": []any{},
						}), nil
					case "/repos/no7mks/mdf/actions/runs/401/attempts/1/jobs":
						return jsonOK(map[string]any{"total_count": 1, "jobs": []any{map[string]any{"id": 1, "name": "ig-entry", "status": "completed", "conclusion": "success"}}}), nil
					case "/repos/no7mks/mdf/actions/runs/402/attempts/1/jobs":
						return jsonOK(map[string]any{"total_count": 0, "jobs": []any{}}), nil
					}
					return defaultEmptyRoutes(pr)(path, q)
				}}

				snap, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{
					KnownRunIDs: tc.knownIDs,
				})
				if err != nil {
					t.Fatalf("FetchSnapshot err: %v", err)
				}
				if !dispatchScanned {
					t.Fatalf("expected Channel 3b dispatch scan after recovering known PRT 401")
				}
				if snap.AwaitingIGDownstream {
					t.Fatalf("expected deferredKnownDispatches to recover 402 and clear AwaitingIGDownstream")
				}
				want := []int64{401, 402}
				if got := workflowIDs(snap); fmt.Sprint(got) != fmt.Sprint(want) {
					t.Fatalf("workflow IDs = %v, want %v", got, want)
				}
			})
		}

		// Merged PR --known-run keeps MergeCommitSHA run (900) and rejects stale old-SHA (901) and drifted PRT (902).
		t.Run("merged_pr_known_run_keeps_merge_commit_and_rejects_stale", func(t *testing.T) {
			mergedPR := samplePR(4, "feat/merged", "v4", newSHA)
			mergedPR["state"] = "closed"
			mergedPR["merged"] = true
			mergedPR["merge_commit_sha"] = mergeSHA
			r := &fakeRunner{t: t, handler: func(path string, q url.Values) (forge.ExecResult, error) {
				switch path {
				case "/repos/no7mks/mdf/pulls/4":
					return jsonOK(mergedPR), nil
				case "/repos/no7mks/mdf/commits/" + mergeSHA + "/statuses":
					return jsonOK([]any{}), nil
				case "/repos/no7mks/mdf/actions/runs":
					if q.Get("head_sha") == mergeSHA {
						return jsonOK(map[string]any{
							"total_count": 1,
							"workflow_runs": []any{
								// Foreign-repo run at mergeSHA -> rejected by Channel 1b matchesBaseRepo.
								map[string]any{
									"id": 903, "name": "Foreign Push", "event": "push",
									"status": "completed", "conclusion": "failure",
									"run_attempt": 1, "head_sha": mergeSHA,
									"head_repository": map[string]any{"full_name": "otherfork/mdf"},
								},
							},
						}), nil
					}
					return jsonOK(map[string]any{"total_count": 0, "workflow_runs": []any{}}), nil
				case "/repos/no7mks/mdf/actions/runs/900":
					return jsonOK(map[string]any{
						"id": 900, "name": "Merged Push", "path": ".github/workflows/integration-gate-checks.yml",
						"event": "push", "status": "completed", "conclusion": "success",
						"run_attempt": 1, "head_branch": "v4", "head_sha": mergeSHA,
						"head_repository": map[string]any{"full_name": "no7mks/mdf"},
					}), nil
				case "/repos/no7mks/mdf/actions/runs/901":
					return jsonOK(map[string]any{
						"id": 901, "name": "Stale CI", "event": "pull_request",
						"status": "completed", "conclusion": "failure",
						"run_attempt": 1, "head_branch": "feat/merged", "head_sha": oldSHA,
					}), nil
				case "/repos/no7mks/mdf/actions/runs/902":
					return jsonOK(map[string]any{
						"id": 902, "name": "Drifted Base PRT", "event": "pull_request_target",
						"status": "completed", "conclusion": "failure",
						"run_attempt": 1, "head_branch": "v4", "head_sha": baseSHA,
						"pull_requests": []any{map[string]any{"number": 4, "head": map[string]any{"sha": newSHA}}},
					}), nil
				case "/repos/no7mks/mdf/actions/runs/900/attempts/1/jobs":
					return jsonOK(map[string]any{"total_count": 0, "jobs": []any{}}), nil
				}
				return defaultEmptyRoutes(mergedPR)(path, q)
			}}
			snap, err := newTestClient(t, r).FetchSnapshot(context.Background(), 4, forge.SnapshotOptions{
				KnownRunIDs: []int64{900, 901, 902},
			})
			if err != nil {
				t.Fatalf("FetchSnapshot merged known-run err: %v", err)
			}
			want := []int64{900}
			if got := workflowIDs(snap); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("merged PR workflow IDs = %v, want %v", got, want)
			}
		})
	})
}
