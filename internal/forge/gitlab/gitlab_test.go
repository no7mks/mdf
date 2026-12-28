package gitlab_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/forge/gitlab"
	"github.com/no7mks/mdf/internal/testutil"
)

type fakeCall struct {
	name  string
	args  []string
	env   []string
	stdin string
}

type fakeRunner struct {
	fn    func(ctx context.Context, call fakeCall) (forge.ExecResult, error)
	calls []fakeCall
}

func (f *fakeRunner) Run(ctx context.Context, _ string, env []string, stdin []byte, name string, args ...string) (forge.ExecResult, error) {
	c := fakeCall{
		name:  name,
		args:  append([]string(nil), args...),
		env:   append([]string(nil), env...),
		stdin: string(stdin),
	}
	f.calls = append(f.calls, c)
	return f.fn(ctx, c)
}

func httpResp(status int, headers map[string]string, body string) forge.ExecResult {
	var b strings.Builder
	fmt.Fprintf(&b, "HTTP/1.1 %d Status\r\n", status)
	for k, v := range headers {
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	b.WriteString("\r\n")
	b.WriteString(body)
	return forge.ExecResult{ExitCode: 0, Stdout: []byte(b.String())}
}

func httpErrResp(exitCode, status int, body, stderr string) forge.ExecResult {
	var b strings.Builder
	if status > 0 {
		fmt.Fprintf(&b, "HTTP/1.1 %d Error\r\n\r\n%s", status, body)
	} else {
		b.WriteString(body)
	}
	return forge.ExecResult{ExitCode: exitCode, Stdout: []byte(b.String()), Stderr: []byte(stderr)}
}

func argValue(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func lastArg(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[len(args)-1]
}

const sampleSHA40 = "0123456789abcdef0123456789abcdef01234567"
const mergeSHA40 = "fedcba9876543210fedcba9876543210fedcba98"

func TestGitLabPRAndCommitChecks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("ResolvePR CreatePR UpdatePR MergePR FetchSnapshot FetchCommitChecks with subgroup and self-hosted host", func(t *testing.T) {
		t.Parallel()
		fr := &fakeRunner{
			fn: func(_ context.Context, c fakeCall) (forge.ExecResult, error) {
				if c.name != "glab" {
					t.Fatalf("unexpected binary %q", c.name)
				}
				if argValue(c.args, "--hostname") != "git.corp.internal" {
					t.Fatalf("expected hostname git.corp.internal, got args=%v", c.args)
				}
				method := argValue(c.args, "--method")
				ep := lastArg(c.args)
				if !strings.HasPrefix(ep, "projects/org%2Fsub%2Frepo/") {
					t.Fatalf("expected url-escaped subgroup path, got %q", ep)
				}
				switch {
				case method == "GET" && strings.HasPrefix(ep, "projects/org%2Fsub%2Frepo/merge_requests?"):
					if strings.HasSuffix(ep, "&page=1") || strings.Contains(ep, "?page=1&") {
						return httpResp(200, map[string]string{"X-Next-Page": "2", "X-Total": "2"},
							`[{"iid":10,"state":"closed","title":"old","source_branch":"feat/x","target_branch":"main","sha":"`+sampleSHA40+`","source_project_id":1,"target_project_id":1}]`), nil
					}
					return httpResp(200, map[string]string{"X-Next-Page": "", "X-Total": "2"},
						`[{"iid":12,"state":"opened","draft":false,"title":"new","source_branch":"feat/x","target_branch":"main","sha":"`+sampleSHA40+`","source_project_id":1,"target_project_id":1,"detailed_merge_status":"mergeable"}]`), nil

				case method == "GET" && ep == "projects/org%2Fsub%2Frepo/merge_requests/12":
					// Also test HTTP/1.1 100 Continue intermediate header stripping.
					raw := "HTTP/1.1 100 Continue\r\n\r\nHTTP/2 200\r\nContent-Type: application/json\r\n\r\n" +
						`{"iid":12,"state":"opened","work_in_progress":true,"title":"Draft: wip","description":"body","source_branch":"feat/x","target_branch":"main","diff_refs":{"head_sha":"` + sampleSHA40 + `"},"source_project_id":5,"target_project_id":5,"has_conflicts":true,"web_url":"https://git.corp.internal/org/sub/repo/-/merge_requests/12"}`
					return forge.ExecResult{ExitCode: 0, Stdout: []byte(raw)}, nil

				case method == "GET" && strings.HasPrefix(ep, "projects/org%2Fsub%2Frepo/merge_requests/12/pipelines"):
					return httpResp(200, map[string]string{"X-Next-Page": ""}, `[]`), nil

				case method == "GET" && strings.HasPrefix(ep, "projects/org%2Fsub%2Frepo/pipelines?"):
					return httpResp(200, map[string]string{"X-Next-Page": ""}, `[]`), nil

				case method == "GET" && strings.HasPrefix(ep, "projects/org%2Fsub%2Frepo/repository/commits/"+sampleSHA40+"/statuses"):
					return httpResp(200, map[string]string{"X-Next-Page": ""}, `[
						{"id":1,"name":"unit","status":"running","sha":"`+sampleSHA40+`"},
						{"id":2,"name":"unit","status":"success","sha":"`+sampleSHA40+`","target_url":"https://git.corp.internal/job/2"},
						{"id":3,"name":"deploy","status":"manual","sha":"`+sampleSHA40+`"},
						{"id":4,"name":"lint","status":"canceled","sha":"`+sampleSHA40+`"},
						{"id":5,"name":"opt","status":"skipped","sha":"`+sampleSHA40+`"},
						{"id":6,"name":"e2e","status":"failed","sha":"`+sampleSHA40+`"}
					]`), nil

				case method == "GET" && strings.HasPrefix(ep, "projects/org%2Fsub%2Frepo/merge_requests/12/notes"):
					return httpResp(200, map[string]string{"X-Next-Page": ""}, `[
						{"id":1,"system":true,"body":"assigned","created_at":"2026-12-26T00:00:00Z"},
						{"id":2,"system":false,"author":{"username":"alice"},"body":"LGTM","updated_at":"2026-12-26T01:02:03Z"}
					]`), nil

				case method == "POST" && ep == "projects/org%2Fsub%2Frepo/merge_requests":
					var p map[string]any
					_ = json.Unmarshal([]byte(c.stdin), &p)
					if p["title"] != "Draft: add feature" || p["remove_source_branch"] != false {
						t.Fatalf("unexpected CreatePR payload: %v", p)
					}
					return httpResp(201, nil, `{"iid":15,"state":"opened","draft":true,"title":"Draft: add feature","source_branch":"feat/y","target_branch":"main","sha":"`+sampleSHA40+`","source_project_id":5,"target_project_id":5}`), nil

				case method == "PUT" && ep == "projects/org%2Fsub%2Frepo/merge_requests/15":
					return httpResp(200, nil, `{"iid":15,"state":"opened","draft":false,"title":"ready","source_branch":"feat/y","target_branch":"v4","sha":"`+sampleSHA40+`","source_project_id":5,"target_project_id":5}`), nil

				case method == "PUT" && ep == "projects/org%2Fsub%2Frepo/merge_requests/15/merge":
					var p map[string]any
					_ = json.Unmarshal([]byte(c.stdin), &p)
					if p["sha"] != sampleSHA40 || p["squash"] != true {
						t.Fatalf("unexpected MergePR payload: %v", p)
					}
					return httpResp(200, nil, `{"iid":15,"state":"merged","source_branch":"feat/y","target_branch":"v4","sha":"`+sampleSHA40+`","squash_commit_sha":"`+mergeSHA40+`","source_project_id":5,"target_project_id":5}`), nil
				}
				return httpErrResp(1, 404, `{"message":"not found"}`, ""), nil
			},
		}

		client := &gitlab.Client{
			Repo:   forge.RepoRef{Host: "git.corp.internal", Owner: "org/sub", Name: "repo"},
			Runner: fr,
		}

		prByBranch, err := client.ResolvePR(ctx, "feat/x", 0)
		if err != nil || prByBranch.Number != 12 || prByBranch.State != "open" || prByBranch.Mergeability != "mergeable" {
			t.Fatalf("ResolvePR by branch = (%+v, %v)", prByBranch, err)
		}

		snap, err := client.FetchSnapshot(ctx, 12, forge.SnapshotOptions{})
		if err != nil {
			t.Fatalf("FetchSnapshot err: %v", err)
		}
		if !snap.Pull.Draft || snap.Pull.Mergeability != "conflicting" || !snap.Pull.SameRepo || snap.Pull.HeadSHA != sampleSHA40 {
			t.Fatalf("unexpected pull in snapshot: %+v", snap.Pull)
		}
		if len(snap.Checks) != 5 {
			t.Fatalf("expected 5 deduplicated checks, got %d: %+v", len(snap.Checks), snap.Checks)
		}
		byName := map[string]forge.CheckItem{}
		for _, ch := range snap.Checks {
			if !ch.CorrelatedToHead || ch.HeadSHA != sampleSHA40 {
				t.Errorf("check not correlated to head: %+v", ch)
			}
			byName[ch.Name] = ch
		}
		if byName["unit"].ID != 2 || byName["unit"].Conclusion != "success" {
			t.Errorf("unit check dedup failed: %+v", byName["unit"])
		}
		if byName["deploy"].Status != "pending" || byName["deploy"].Conclusion != "" {
			t.Errorf("manual status must stay pending (never false-green): %+v", byName["deploy"])
		}
		if byName["lint"].Conclusion != "cancelled" || byName["e2e"].Conclusion != "failure" || byName["opt"].Conclusion != "skipped" {
			t.Errorf("unexpected conclusions: %+v", byName)
		}
		if len(snap.Comments) != 1 || snap.Comments[0].Version != "note:2:2026-12-26T01:02:03Z" {
			t.Fatalf("unexpected notes: %+v", snap.Comments)
		}

		summary, err := client.FetchCommitChecks(ctx, sampleSHA40)
		if err != nil || !summary.HasPending || len(summary.Failures) != 3 {
			t.Fatalf("FetchCommitChecks = (%+v, %v)", summary, err)
		}

		created, err := client.CreatePR(ctx, forge.CreatePRInput{Title: "add feature", Body: "desc", Head: "feat/y", Base: "main", Draft: true})
		if err != nil || created.Number != 15 || !created.Draft {
			t.Fatalf("CreatePR = (%+v, %v)", created, err)
		}

		newTitle := "ready"
		updated, err := client.UpdatePR(ctx, 15, forge.UpdatePRInput{Title: &newTitle, Base: "v4"})
		if err != nil || updated.BaseRef != "v4" {
			t.Fatalf("UpdatePR = (%+v, %v)", updated, err)
		}

		// Negative: rebase forbidden.
		_, err = client.MergePR(ctx, 15, forge.MergePROptions{HeadSHA: sampleSHA40, Method: "rebase"})
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

		// Recovery: squash succeeds and extracts squash_commit_sha.
		mRes, err := client.MergePR(ctx, 15, forge.MergePROptions{HeadSHA: sampleSHA40, Method: "squash", CommitTitle: "squash msg"})
		if err != nil || !mRes.Merged || mRes.SHA != mergeSHA40 {
			t.Fatalf("MergePR = (%+v, %v)", mRes, err)
		}
	})

	t.Run("Error classification, pagination truncation, unknown status, and merge conflicts", func(t *testing.T) {
		t.Parallel()
		errCases := []struct {
			name          string
			res           forge.ExecResult
			runErr        error
			wantCode      errcode.Code
			wantTransient bool
		}{
			{"401 auth", httpErrResp(1, 401, `{"message":"401 Unauthorized"}`, ""), nil, errcode.ErrForgeAuth, false},
			{"not logged in stderr", httpErrResp(1, 0, "", "not logged in; run glab auth login"), nil, errcode.ErrForgeAuth, false},
			{"403 perm", httpErrResp(1, 403, `{"message":"403 Forbidden"}`, ""), nil, errcode.ErrForgeAuth, false},
			{"403 rate limit", httpErrResp(1, 403, `{"message":"rate limit exceeded"}`, ""), nil, errcode.ErrForgeUnavailable, true},
			{"404", httpErrResp(1, 404, `{"message":"404 Project Not Found"}`, ""), nil, errcode.ErrForgeNotFound, false},
			{"406 merge not acceptable", httpErrResp(1, 406, `{"message":"Branch cannot be merged"}`, ""), nil, errcode.ErrForgeResponse, false},
			{"409 sha mismatch", httpErrResp(1, 409, `{"message":["SHA does not match HEAD of source branch"]}`, ""), nil, errcode.ErrForgeResponse, false},
			{"422 object message", httpErrResp(1, 422, `{"message":{"title":["can't be blank"]}}`, ""), nil, errcode.ErrForgeResponse, false},
			{"429", httpErrResp(1, 429, `{"error":"too_many_requests"}`, ""), nil, errcode.ErrForgeUnavailable, true},
			{"502", httpErrResp(1, 502, `bad gateway`, ""), nil, errcode.ErrForgeUnavailable, true},
			{"network error", httpErrResp(1, 0, "", "dial tcp 10.0.0.1:443: i/o timeout"), nil, errcode.ErrForgeUnavailable, true},
			{"missing http headers", forge.ExecResult{ExitCode: 0, Stdout: []byte(`{"iid":1}`)}, nil, errcode.ErrForgeResponse, false},
			{"runner error", forge.ExecResult{}, errors.New("boom"), errcode.ErrForgeUnavailable, false},
		}
		for _, tc := range errCases {
			t.Run(tc.name, func(t *testing.T) {
				c := &gitlab.Client{
					Repo: forge.RepoRef{Host: "gitlab.com", Owner: "acme", Name: "app"},
					Runner: &fakeRunner{fn: func(context.Context, fakeCall) (forge.ExecResult, error) {
						return tc.res, tc.runErr
					}},
				}
				_, err := c.ResolvePR(ctx, "", 1)
				testutil.AssertErrCode(t, err, tc.wantCode)
				if forge.IsTransient(err) != tc.wantTransient {
					t.Errorf("IsTransient(%v) = %v, want %v", err, forge.IsTransient(err), tc.wantTransient)
				}
			})
		}

		// MaxPages exceeded & X-Total truncation & unknown status & sha mismatch & non-merged MergePR.
		var truncStatusCalls int
		cTrunc := &gitlab.Client{
			Repo:     forge.RepoRef{Host: "gitlab.com", Owner: "acme", Name: "app"},
			MaxPages: 2,
			Runner: &fakeRunner{fn: func(_ context.Context, c fakeCall) (forge.ExecResult, error) {
				ep := lastArg(c.args)
				if strings.HasPrefix(ep, "projects/acme%2Fapp/pipelines?") {
					return httpResp(200, map[string]string{"X-Next-Page": ""}, `[]`), nil
				}
				if strings.Contains(ep, "statuses") {
					truncStatusCalls++
					return httpResp(200, map[string]string{"X-Next-Page": ""}, `[{"id":1,"name":"ci","status":"bogus_status","sha":"`+sampleSHA40+`"}]`), nil
				}
				if strings.Contains(ep, "/merge") {
					return httpResp(200, nil, `{"iid":1,"state":"opened","source_branch":"a","target_branch":"b","sha":"`+sampleSHA40+`"}`), nil
				}
				return httpResp(200, map[string]string{"X-Next-Page": "", "X-Total": "5"}, `[{"iid":1,"state":"opened","source_branch":"a","target_branch":"b","sha":"`+sampleSHA40+`"}]`), nil
			}},
		}
		_, err := cTrunc.ResolvePR(ctx, "a", 0)
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
		_, err = cTrunc.FetchCommitChecks(ctx, sampleSHA40)
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
		if truncStatusCalls != 1 {
			t.Fatalf("expected cTrunc FetchCommitChecks to hit /statuses exactly once, got %d", truncStatusCalls)
		}
		_, err = cTrunc.MergePR(ctx, 1, forge.MergePROptions{HeadSHA: sampleSHA40})
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)

		// Exceeding MaxPages.
		cMax := &gitlab.Client{
			Repo:     forge.RepoRef{Host: "gitlab.com", Owner: "acme", Name: "app"},
			MaxPages: 1,
			Runner: &fakeRunner{fn: func(context.Context, fakeCall) (forge.ExecResult, error) {
				return httpResp(200, map[string]string{"X-Next-Page": "2"}, `[]`), nil
			}},
		}
		_, err = cMax.ResolvePR(ctx, "a", 0)
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)

		// SHA mismatch in commit statuses.
		var mismatchStatusCalls int
		cMismatch := &gitlab.Client{
			Repo: forge.RepoRef{Host: "gitlab.com", Owner: "acme", Name: "app"},
			Runner: &fakeRunner{fn: func(_ context.Context, c fakeCall) (forge.ExecResult, error) {
				ep := lastArg(c.args)
				if strings.HasPrefix(ep, "projects/acme%2Fapp/pipelines?") {
					return httpResp(200, map[string]string{"X-Next-Page": ""}, `[]`), nil
				}
				if strings.Contains(ep, "/statuses") {
					mismatchStatusCalls++
					return httpResp(200, nil, `[{"id":1,"name":"ci","status":"success","sha":"`+mergeSHA40+`"}]`), nil
				}
				return httpErrResp(1, 404, `{"message":"not found"}`, ""), nil
			}},
		}
		_, err = cMismatch.FetchCommitChecks(ctx, sampleSHA40)
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
		if mismatchStatusCalls != 1 {
			t.Fatalf("expected cMismatch FetchCommitChecks to hit /statuses exactly once, got %d", mismatchStatusCalls)
		}
	})

	t.Run("MR head_pipeline, merged-results, attribution, independent sources, retries, and child pipeline guards", func(t *testing.T) {
		t.Parallel()
		const (
			oldHeadSHA40  = "1111111111111111111111111111111111111111"
			mergedSHA40   = "2222222222222222222222222222222222222222"
			pipelineURL   = "https://gitlab.com/acme/app/-/pipelines/10"
			mergedPipeURL = "https://gitlab.com/acme/app/-/pipelines/11"
		)

		makeClient := func(fn func(ctx context.Context, c fakeCall) (forge.ExecResult, error)) *gitlab.Client {
			return &gitlab.Client{
				Repo:   forge.RepoRef{Host: "gitlab.com", Owner: "acme", Name: "app"},
				Runner: &fakeRunner{fn: fn},
			}
		}

		mrJSON := func(headPipeJSON string) string {
			if headPipeJSON == "" {
				headPipeJSON = "null"
			}
			return fmt.Sprintf(`{"iid":12,"state":"opened","title":"fix","source_branch":"feat/x","target_branch":"v4","sha":%q,"source_project_id":5,"target_project_id":5,"head_pipeline":%s}`, sampleSHA40, headPipeJSON)
		}

		// 1) head_pipeline failed + empty statuses -> must surface failed pipeline with source, SHA, URL (zero extra MR pipelines call).
		pipeCalls := 0
		c1 := makeClient(func(_ context.Context, c fakeCall) (forge.ExecResult, error) {
			ep := lastArg(c.args)
			switch {
			case ep == "projects/acme%2Fapp/merge_requests/12":
				return httpResp(200, nil, mrJSON(fmt.Sprintf(`{"id":10,"project_id":5,"sha":%q,"ref":"feat/x","status":"failed","source":"push","web_url":%q}`, sampleSHA40, pipelineURL))), nil
			case strings.Contains(ep, "/merge_requests/12/pipelines"):
				pipeCalls++
				return httpErrResp(1, 500, `{"message":"should not be called"}`, ""), nil
			case strings.Contains(ep, "/statuses"), strings.Contains(ep, "/notes"):
				return httpResp(200, nil, `[]`), nil
			}
			return httpErrResp(1, 404, `{"message":"not found"}`, ""), nil
		})
		snap, err := c1.FetchSnapshot(ctx, 12, forge.SnapshotOptions{})
		if err != nil {
			t.Fatalf("case 1 FetchSnapshot err: %v", err)
		}
		if pipeCalls != 0 {
			t.Fatalf("case 1 expected 0 extra MR pipelines calls, got %d", pipeCalls)
		}
		if len(snap.Checks) != 1 || snap.Checks[0].Kind != "pipeline" || snap.Checks[0].Conclusion != "failure" ||
			snap.Checks[0].Event != "push" || snap.Checks[0].HeadSHA != sampleSHA40 || snap.Checks[0].URL != pipelineURL ||
			!snap.Checks[0].CorrelatedToHead || snap.Checks[0].RunID != 0 || snap.Checks[0].Attempt != 0 {
			t.Fatalf("case 1 unexpected checks: %+v", snap.Checks)
		}

		// 2) merged-results pipeline (D != H) failed + source H status success -> failure must NOT be hidden.
		for _, tc := range []struct {
			name     string
			headPipe string
			wantEvt  string
		}{
			{
				name:     "merged ref",
				headPipe: fmt.Sprintf(`{"id":11,"project_id":5,"sha":%q,"ref":"refs/merge-requests/12/merge","status":"failed","source":"merge_request_event","web_url":%q}`, mergedSHA40, mergedPipeURL),
				wantEvt:  "merge_request_event",
			},
			{
				name:     "train ref",
				headPipe: fmt.Sprintf(`{"id":11,"project_id":5,"sha":%q,"ref":"refs/merge-requests/12/train","status":"failed","source":"merge_request_event","web_url":%q}`, mergedSHA40, mergedPipeURL),
				wantEvt:  "merge_request_event",
			},
			{
				name:     "minimal payload without ref/source",
				headPipe: fmt.Sprintf(`{"id":11,"sha":%q,"status":"failed","web_url":%q}`, mergedSHA40, mergedPipeURL),
				wantEvt:  "",
			},
		} {
			t.Run("merged-results/"+tc.name, func(t *testing.T) {
				c2 := makeClient(func(_ context.Context, c fakeCall) (forge.ExecResult, error) {
					ep := lastArg(c.args)
					switch {
					case ep == "projects/acme%2Fapp/merge_requests/12":
						return httpResp(200, nil, mrJSON(tc.headPipe)), nil
					case ep == "projects/acme%2Fapp/repository/commits/"+mergedSHA40:
						return httpResp(200, nil, fmt.Sprintf(`{"id":%q,"parent_ids":[%q,%q]}`, mergedSHA40, oldHeadSHA40, sampleSHA40)), nil
					case strings.Contains(ep, "/merge_requests/12/pipelines"):
						return httpResp(200, nil, `[]`), nil
					case strings.Contains(ep, "/repository/commits/"+sampleSHA40+"/statuses"):
						// Status on H with an older pipeline_id must NOT be dropped just because merged-results pipeline ID 11 is larger.
						return httpResp(200, nil, fmt.Sprintf(`[
							{"id":1,"name":"unit","status":"success","sha":%q,"pipeline_id":5},
							{"id":2,"name":"sec-on-h","status":"failed","sha":%q,"pipeline_id":6}
						]`, sampleSHA40, sampleSHA40)), nil
					case strings.Contains(ep, "/notes"):
						return httpResp(200, nil, `[]`), nil
					}
					return httpErrResp(1, 404, `{"message":"not found"}`, ""), nil
				})
				snap2, err := c2.FetchSnapshot(ctx, 12, forge.SnapshotOptions{})
				if err != nil {
					t.Fatalf("FetchSnapshot err: %v", err)
				}
				var sawMergedFail, sawStatusOnH bool
				for _, ch := range snap2.Checks {
					if ch.Kind == "pipeline" && ch.HeadSHA == mergedSHA40 && ch.Conclusion == "failure" && ch.Event == tc.wantEvt && ch.URL == mergedPipeURL {
						sawMergedFail = true
					}
					if ch.Kind == "commit_status" && ch.Name == "sec-on-h" && ch.Conclusion == "failure" && ch.HeadSHA == sampleSHA40 {
						sawStatusOnH = true
					}
				}
				if !sawMergedFail || !sawStatusOnH {
					t.Fatalf("expected merged-results failure and preserved H status failure, got checks=%+v", snap2.Checks)
				}
			})
		}

		// 3) waiting_for_callback & canceling map to pending.
		for _, st := range []string{"waiting_for_callback", "canceling"} {
			c3 := makeClient(func(_ context.Context, c fakeCall) (forge.ExecResult, error) {
				ep := lastArg(c.args)
				switch {
				case ep == "projects/acme%2Fapp/merge_requests/12":
					return httpResp(200, nil, mrJSON(fmt.Sprintf(`{"id":12,"project_id":5,"sha":%q,"ref":"feat/x","status":%q,"source":"push"}`, sampleSHA40, st))), nil
				case strings.Contains(ep, "/statuses"), strings.Contains(ep, "/notes"):
					return httpResp(200, nil, `[]`), nil
				}
				return httpErrResp(1, 404, `{"message":"not found"}`, ""), nil
			})
			snap3, err := c3.FetchSnapshot(ctx, 12, forge.SnapshotOptions{})
			if err != nil || len(snap3.Checks) != 1 || snap3.Checks[0].Status != "pending" || snap3.Checks[0].Conclusion != "" {
				t.Fatalf("status %q got (%+v, %v)", st, snap3.Checks, err)
			}
		}

		// 4) Stale head_pipeline / wrong MR ref / wrong project_id must NOT be attributed to current MR head.
		staleCases := []struct {
			name     string
			headPipe string
		}{
			{"stale branch ref", fmt.Sprintf(`{"id":9,"project_id":5,"sha":%q,"ref":"feat/x","status":"failed","source":"push"}`, oldHeadSHA40)},
			{"stale detached head ref", fmt.Sprintf(`{"id":9,"project_id":5,"sha":%q,"ref":"refs/merge-requests/12/head","status":"failed","source":"merge_request_event"}`, oldHeadSHA40)},
			{"stale push without ref", fmt.Sprintf(`{"id":9,"project_id":5,"sha":%q,"status":"failed","source":"push"}`, oldHeadSHA40)},
			{"wrong MR iid", fmt.Sprintf(`{"id":9,"project_id":5,"sha":%q,"ref":"refs/merge-requests/99/merge","status":"failed","source":"merge_request_event"}`, mergedSHA40)},
			{"wrong project_id", fmt.Sprintf(`{"id":9,"project_id":999,"sha":%q,"ref":"feat/x","status":"failed","source":"push"}`, sampleSHA40)},
		}
		for _, tc := range staleCases {
			t.Run("reject-stale/"+tc.name, func(t *testing.T) {
				c4 := makeClient(func(_ context.Context, c fakeCall) (forge.ExecResult, error) {
					ep := lastArg(c.args)
					switch {
					case ep == "projects/acme%2Fapp/merge_requests/12":
						return httpResp(200, nil, mrJSON(tc.headPipe)), nil
					case ep == "projects/acme%2Fapp/repository/commits/"+mergedSHA40:
						return httpResp(200, nil, fmt.Sprintf(`{"id":%q,"parent_ids":["%s",%q]}`, mergedSHA40, strings.Repeat("3", 40), oldHeadSHA40)), nil
					case strings.Contains(ep, "/merge_requests/12/pipelines"):
						// Historical list contains only old SHA / old merged-results SHA -> none attributable to sampleSHA40.
						return httpResp(200, nil, fmt.Sprintf(`[
							{"id":8,"project_id":5,"sha":%q,"ref":"feat/x","status":"failed","source":"push"},
							{"id":9,"project_id":5,"sha":%q,"ref":"refs/merge-requests/12/merge","status":"failed","source":"merge_request_event"}
						]`, oldHeadSHA40, mergedSHA40)), nil
					case strings.Contains(ep, "/statuses"), strings.Contains(ep, "/notes"):
						return httpResp(200, nil, `[]`), nil
					}
					return httpErrResp(1, 404, `{"message":"not found"}`, ""), nil
				})
				snap4, err := c4.FetchSnapshot(ctx, 12, forge.SnapshotOptions{})
				if err != nil {
					t.Fatalf("FetchSnapshot err: %v", err)
				}
				if len(snap4.Checks) != 0 {
					t.Fatalf("stale/foreign pipeline must be ignored, got checks=%+v", snap4.Checks)
				}
			})
		}

		// 5) Child head_pipeline (parent_pipeline) success must NOT suppress parent failure from MR pipelines list.
		cChildHead := makeClient(func(_ context.Context, c fakeCall) (forge.ExecResult, error) {
			ep := lastArg(c.args)
			switch {
			case ep == "projects/acme%2Fapp/merge_requests/12":
				return httpResp(200, nil, mrJSON(fmt.Sprintf(`{"id":101,"project_id":5,"sha":%q,"ref":"feat/x","status":"success","source":"parent_pipeline"}`, sampleSHA40))), nil
			case strings.Contains(ep, "/merge_requests/12/pipelines"):
				return httpResp(200, nil, fmt.Sprintf(`[
					{"id":100,"project_id":5,"sha":%q,"ref":"feat/x","status":"failed","source":"push"}
				]`, sampleSHA40)), nil
			case strings.Contains(ep, "/statuses"), strings.Contains(ep, "/notes"):
				return httpResp(200, nil, `[]`), nil
			}
			return httpErrResp(1, 404, `{"message":"not found"}`, ""), nil
		})
		snapChild, err := cChildHead.FetchSnapshot(ctx, 12, forge.SnapshotOptions{})
		if err != nil {
			t.Fatalf("child head FetchSnapshot err: %v", err)
		}
		var sawParentFail bool
		for _, ch := range snapChild.Checks {
			if ch.Kind == "pipeline" && ch.ID == 100 && ch.Conclusion == "failure" {
				sawParentFail = true
			}
		}
		if !sawParentFail {
			t.Fatalf("child head_pipeline success must not hide parent failure #100, got %+v", snapChild.Checks)
		}

		// 5b) MR status disambiguation (#180 review findings #3 & #4):
		//     - Same-name "unit" from independent push #100 (failed) vs MR #101 (success) keeps failure.
		//     - Foreign MR ref status (refs/merge-requests/99/head) is excluded.
		//     - Real same-source retry (#100 -> #101 via head_pipeline) fetches MR pipelines & drops old-only residual failure.
		//     - Unknown pipeline_id status (not in MR pipelines) is preserved.
		t.Run("mr-status-disambiguation", func(t *testing.T) {
			cases := []struct {
				name       string
				headPipe   string
				mrPipes    string
				statuses   string
				wantFailed bool
			}{
				{
					name:     "same-name unit independent push fail vs MR success",
					headPipe: fmt.Sprintf(`{"id":101,"project_id":5,"sha":%q,"ref":"refs/merge-requests/12/head","status":"success","source":"merge_request_event"}`, sampleSHA40),
					mrPipes: fmt.Sprintf(`[
						{"id":100,"project_id":5,"sha":%q,"ref":"feat/x","status":"failed","source":"push"},
						{"id":101,"project_id":5,"sha":%q,"ref":"refs/merge-requests/12/head","status":"success","source":"merge_request_event"}
					]`, sampleSHA40, sampleSHA40),
					statuses: fmt.Sprintf(`[
						{"id":1,"name":"unit","status":"failed","sha":%q,"ref":"feat/x","pipeline_id":100},
						{"id":2,"name":"unit","status":"success","sha":%q,"ref":"refs/merge-requests/12/head","pipeline_id":101}
					]`, sampleSHA40, sampleSHA40),
					wantFailed: true,
				},
				{
					name:       "foreign MR ref status excluded",
					headPipe:   fmt.Sprintf(`{"id":101,"project_id":5,"sha":%q,"ref":"refs/merge-requests/12/head","status":"success","source":"merge_request_event"}`, sampleSHA40),
					mrPipes:    `[]`,
					statuses:   fmt.Sprintf(`[{"id":1,"name":"unit","status":"failed","sha":%q,"ref":"refs/merge-requests/99/head","pipeline_id":999}]`, sampleSHA40),
					wantFailed: false,
				},
				{
					name:     "same-source retry drops old-only residual status on head_pipeline fast path",
					headPipe: fmt.Sprintf(`{"id":101,"project_id":5,"sha":%q,"ref":"feat/x","status":"success","source":"push"}`, sampleSHA40),
					mrPipes: fmt.Sprintf(`[
						{"id":100,"project_id":5,"sha":%q,"ref":"feat/x","status":"failed","source":"push"},
						{"id":101,"project_id":5,"sha":%q,"ref":"feat/x","status":"success","source":"push"}
					]`, sampleSHA40, sampleSHA40),
					statuses: fmt.Sprintf(`[
						{"id":1,"name":"old-only","status":"failed","sha":%q,"ref":"feat/x","pipeline_id":100},
						{"id":2,"name":"build","status":"success","sha":%q,"ref":"feat/x","pipeline_id":101}
					]`, sampleSHA40, sampleSHA40),
					wantFailed: false,
				},
				{
					name:       "unknown pipeline_id status preserved",
					headPipe:   fmt.Sprintf(`{"id":101,"project_id":5,"sha":%q,"ref":"feat/x","status":"success","source":"push"}`, sampleSHA40),
					mrPipes:    fmt.Sprintf(`[{"id":101,"project_id":5,"sha":%q,"ref":"feat/x","status":"success","source":"push"}]`, sampleSHA40),
					statuses:   fmt.Sprintf(`[{"id":1,"name":"ext-gate","status":"failed","sha":%q,"pipeline_id":999}]`, sampleSHA40),
					wantFailed: true,
				},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					cm := makeClient(func(_ context.Context, c fakeCall) (forge.ExecResult, error) {
						ep := lastArg(c.args)
						switch {
						case ep == "projects/acme%2Fapp/merge_requests/12":
							return httpResp(200, nil, mrJSON(tc.headPipe)), nil
						case strings.Contains(ep, "/merge_requests/12/pipelines"):
							return httpResp(200, nil, tc.mrPipes), nil
						case strings.Contains(ep, "/statuses"):
							return httpResp(200, nil, tc.statuses), nil
						case strings.Contains(ep, "/notes"):
							return httpResp(200, nil, `[]`), nil
						}
						return httpErrResp(1, 404, `{"message":"not found"}`, ""), nil
					})
					sn, err := cm.FetchSnapshot(ctx, 12, forge.SnapshotOptions{})
					if err != nil {
						t.Fatalf("FetchSnapshot err: %v", err)
					}
					hasFail := false
					for _, ch := range sn.Checks {
						if ch.Status == "completed" && ch.Conclusion == "failure" {
							hasFail = true
						}
					}
					if hasFail != tc.wantFailed {
						t.Fatalf("hasFail=%v, want %v, checks=%+v", hasFail, tc.wantFailed, sn.Checks)
					}
					if tc.name == "same-name unit independent push fail vs MR success" {
						gotStatus := map[int64]string{}
						for _, ch := range sn.Checks {
							if ch.Kind == "commit_status" && ch.Name == "unit" {
								gotStatus[ch.ID] = ch.Conclusion
							}
						}
						if gotStatus[1] != "failure" || gotStatus[2] != "success" {
							t.Fatalf("expected both unit statuses preserved (1=failure, 2=success), got %v (checks=%+v)", gotStatus, sn.Checks)
						}
					}
				})
			}
		})

		// 5c) Consistent merged-results generation check via bounded commit parent_ids lookup (#180 review finding #4).
		t.Run("merged-results-generation-consistency", func(t *testing.T) {
			const (
				baseSHA      = "3333333333333333333333333333333333333333"
				staleMerge   = "4444444444444444444444444444444444444444"
				currentMerge = "5555555555555555555555555555555555555555"
				olderMerge   = "6666666666666666666666666666666666666666"
			)
			// Stale head_pipeline merged-results success must NOT mask current H failure.
			commitLookups := 0
			cStaleDirect := makeClient(func(_ context.Context, c fakeCall) (forge.ExecResult, error) {
				ep := lastArg(c.args)
				switch {
				case ep == "projects/acme%2Fapp/merge_requests/12":
					return httpResp(200, nil, mrJSON(fmt.Sprintf(`{"id":20,"project_id":5,"sha":%q,"ref":"refs/merge-requests/12/merge","status":"success","source":"merge_request_event"}`, staleMerge))), nil
				case ep == "projects/acme%2Fapp/repository/commits/"+staleMerge:
					commitLookups++
					return httpResp(200, nil, fmt.Sprintf(`{"id":%q,"parent_ids":[%q,%q]}`, staleMerge, baseSHA, oldHeadSHA40)), nil
				case strings.Contains(ep, "/merge_requests/12/pipelines"):
					return httpResp(200, nil, fmt.Sprintf(`[
						{"id":10,"project_id":5,"sha":%q,"ref":"feat/x","status":"failed","source":"push"},
						{"id":20,"project_id":5,"sha":%q,"ref":"refs/merge-requests/12/merge","status":"success","source":"merge_request_event"}
					]`, sampleSHA40, staleMerge)), nil
				case strings.Contains(ep, "/statuses"), strings.Contains(ep, "/notes"):
					return httpResp(200, nil, `[]`), nil
				}
				return httpErrResp(1, 404, `{"message":"not found"}`, ""), nil
			})
			snStale, err := cStaleDirect.FetchSnapshot(ctx, 12, forge.SnapshotOptions{})
			if err != nil || commitLookups != 1 {
				t.Fatalf("stale direct got err=%v commitLookups=%d (want 1)", err, commitLookups)
			}
			if len(snStale.Checks) != 1 || snStale.Checks[0].ID != 10 || snStale.Checks[0].Conclusion != "failure" {
				t.Fatalf("stale direct merged-results must not hide current H failure #10, got %+v", snStale.Checks)
			}

			// Fallback list with current merged-results failure MUST be attributed, checking ONLY latest synthetic commit.
			fbLookups := 0
			cFBCurrent := makeClient(func(_ context.Context, c fakeCall) (forge.ExecResult, error) {
				ep := lastArg(c.args)
				switch {
				case ep == "projects/acme%2Fapp/merge_requests/12":
					return httpResp(200, nil, mrJSON("")), nil
				case ep == "projects/acme%2Fapp/repository/commits/"+currentMerge:
					fbLookups++
					return httpResp(200, nil, fmt.Sprintf(`{"id":%q,"parent_ids":[%q,%q]}`, currentMerge, baseSHA, sampleSHA40)), nil
				case ep == "projects/acme%2Fapp/repository/commits/"+olderMerge:
					t.Fatalf("older synthetic commit must not be scanned")
					return httpErrResp(1, 500, `{}`, ""), nil
				case strings.Contains(ep, "/merge_requests/12/pipelines"):
					return httpResp(200, nil, fmt.Sprintf(`[
						{"id":19,"project_id":5,"sha":%q,"ref":"refs/merge-requests/12/merge","status":"success","source":"merge_request_event"},
						{"id":21,"project_id":5,"sha":%q,"ref":"refs/merge-requests/12/merge","status":"failed","source":"merge_request_event"}
					]`, olderMerge, currentMerge)), nil
				case strings.Contains(ep, "/statuses"), strings.Contains(ep, "/notes"):
					return httpResp(200, nil, `[]`), nil
				}
				return httpErrResp(1, 404, `{"message":"not found"}`, ""), nil
			})
			snFB, err := cFBCurrent.FetchSnapshot(ctx, 12, forge.SnapshotOptions{})
			if err != nil || fbLookups != 1 || len(snFB.Checks) != 1 || snFB.Checks[0].ID != 21 || snFB.Checks[0].Conclusion != "failure" {
				t.Fatalf("fallback current merged-results got err=%v lookups=%d checks=%+v", err, fbLookups, snFB.Checks)
			}

			// Fallback list with stale merged-results failure is rejected.
			cFBStale := makeClient(func(_ context.Context, c fakeCall) (forge.ExecResult, error) {
				ep := lastArg(c.args)
				switch {
				case ep == "projects/acme%2Fapp/merge_requests/12":
					return httpResp(200, nil, mrJSON("")), nil
				case ep == "projects/acme%2Fapp/repository/commits/"+staleMerge:
					return httpResp(200, nil, fmt.Sprintf(`{"id":%q,"parent_ids":[%q,%q]}`, staleMerge, baseSHA, oldHeadSHA40)), nil
				case strings.Contains(ep, "/merge_requests/12/pipelines"):
					return httpResp(200, nil, fmt.Sprintf(`[{"id":22,"project_id":5,"sha":%q,"ref":"refs/merge-requests/12/merge","status":"failed","source":"merge_request_event"}]`, staleMerge)), nil
				case strings.Contains(ep, "/statuses"), strings.Contains(ep, "/notes"):
					return httpResp(200, nil, `[]`), nil
				}
				return httpErrResp(1, 404, `{"message":"not found"}`, ""), nil
			})
			snFBStale, err := cFBStale.FetchSnapshot(ctx, 12, forge.SnapshotOptions{})
			if err != nil || len(snFBStale.Checks) != 0 {
				t.Fatalf("fallback stale merged-results must be rejected, got err=%v checks=%+v", err, snFBStale.Checks)
			}

			// Unconfirmed synthetic commit (parent_ids empty) returns ERR_FORGE_RESPONSE (never silent pass/skip),
			// then recovers on the same client once parent_ids includes headSHA.
			unconfParents := `[]`
			cUnconf := makeClient(func(_ context.Context, c fakeCall) (forge.ExecResult, error) {
				ep := lastArg(c.args)
				switch {
				case ep == "projects/acme%2Fapp/merge_requests/12":
					return httpResp(200, nil, mrJSON(fmt.Sprintf(`{"id":23,"project_id":5,"sha":%q,"ref":"refs/merge-requests/12/merge","status":"success","source":"merge_request_event"}`, staleMerge))), nil
				case ep == "projects/acme%2Fapp/repository/commits/"+staleMerge:
					return httpResp(200, nil, fmt.Sprintf(`{"id":%q,"parent_ids":%s}`, staleMerge, unconfParents)), nil
				case strings.Contains(ep, "/statuses"), strings.Contains(ep, "/notes"):
					return httpResp(200, nil, `[]`), nil
				}
				return httpErrResp(1, 404, `{"message":"not found"}`, ""), nil
			})
			_, err = cUnconf.FetchSnapshot(ctx, 12, forge.SnapshotOptions{})
			testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
			unconfParents = fmt.Sprintf(`[%q,%q]`, baseSHA, sampleSHA40)
			recUnconf, err := cUnconf.FetchSnapshot(ctx, 12, forge.SnapshotOptions{})
			if err != nil || len(recUnconf.Checks) != 1 || recUnconf.Checks[0].ID != 23 || recUnconf.Checks[0].Conclusion != "success" {
				t.Fatalf("unconfirmed synthetic commit recovery failed: err=%v checks=%+v", err, recUnconf.Checks)
			}

			// Multi-generation merged-results for the SAME source HEAD (B1,H) vs (B2,H) with an independent push status on H:
			// older generation must neither veto newer success nor trigger an extra commit GET (even if older D1 is 404).
			const base2SHA = "7777777777777777777777777777777777777777"
			for _, tc := range []struct {
				name       string
				withHead   bool
				oldStatus  string
				newStatus  string
				wantFailed bool
				wantFailID int64
			}{
				{"with-head-new-success-old-fail", true, "failed", "success", false, 0},
				{"without-head-new-success-old-fail", false, "failed", "success", false, 0},
				{"with-head-new-fail-old-success", true, "success", "failed", true, 202},
			} {
				t.Run("same-head-multi-gen/"+tc.name, func(t *testing.T) {
					var commitGETs []string
					headPipe := ""
					if tc.withHead {
						headPipe = fmt.Sprintf(`{"id":202,"project_id":5,"sha":%q,"ref":"refs/merge-requests/12/merge","status":%q,"source":"merge_request_event"}`, currentMerge, tc.newStatus)
					}
					cMG := makeClient(func(_ context.Context, c fakeCall) (forge.ExecResult, error) {
						ep := lastArg(c.args)
						switch {
						case ep == "projects/acme%2Fapp/merge_requests/12":
							return httpResp(200, nil, mrJSON(headPipe)), nil
						case ep == "projects/acme%2Fapp/repository/commits/"+currentMerge:
							commitGETs = append(commitGETs, currentMerge)
							return httpResp(200, nil, fmt.Sprintf(`{"id":%q,"parent_ids":[%q,%q]}`, currentMerge, base2SHA, sampleSHA40)), nil
						case ep == "projects/acme%2Fapp/repository/commits/"+olderMerge:
							commitGETs = append(commitGETs, olderMerge)
							return httpErrResp(1, 404, `{"message":"404 Commit Not Found"}`, ""), nil
						case strings.Contains(ep, "/merge_requests/12/pipelines"):
							return httpResp(200, nil, fmt.Sprintf(`[
								{"id":150,"project_id":5,"sha":%q,"ref":"feat/x","status":"success","source":"push"},
								{"id":201,"project_id":5,"sha":%q,"ref":"refs/merge-requests/12/merge","status":%q,"source":"merge_request_event"},
								{"id":202,"project_id":5,"sha":%q,"ref":"refs/merge-requests/12/merge","status":%q,"source":"merge_request_event"}
							]`, sampleSHA40, olderMerge, tc.oldStatus, currentMerge, tc.newStatus)), nil
						case strings.Contains(ep, "/statuses"):
							return httpResp(200, nil, fmt.Sprintf(`[{"id":1,"name":"push-unit","status":"success","sha":%q,"ref":"feat/x","pipeline_id":150}]`, sampleSHA40)), nil
						case strings.Contains(ep, "/notes"):
							return httpResp(200, nil, `[]`), nil
						}
						return httpErrResp(1, 404, `{"message":"not found"}`, ""), nil
					})
					sn, err := cMG.FetchSnapshot(ctx, 12, forge.SnapshotOptions{})
					if err != nil {
						t.Fatalf("FetchSnapshot err: %v", err)
					}
					if len(commitGETs) != 1 || commitGETs[0] != currentMerge {
						t.Fatalf("expected exactly 1 commit GET for %s, got %v", currentMerge, commitGETs)
					}
					var failIDs []int64
					var sawPush, sawNew bool
					for _, ch := range sn.Checks {
						if ch.Kind == "pipeline" && ch.ID == 150 {
							sawPush = true
						}
						if ch.Kind == "pipeline" && ch.ID == 202 {
							sawNew = true
						}
						if ch.Kind == "pipeline" && ch.ID == 201 {
							t.Fatalf("older merged-results generation #201 must not appear alongside #202: %+v", sn.Checks)
						}
						if ch.Status == "completed" && ch.Conclusion == "failure" {
							failIDs = append(failIDs, ch.ID)
						}
					}
					if !sawPush || !sawNew {
						t.Fatalf("expected independent push #150 and latest merge #202, got %+v", sn.Checks)
					}
					if tc.wantFailed {
						if len(failIDs) != 1 || failIDs[0] != tc.wantFailID {
							t.Fatalf("expected failure ID [%d], got %v (checks=%+v)", tc.wantFailID, failIDs, sn.Checks)
						}
					} else if len(failIDs) != 0 {
						t.Fatalf("expected no failures, got %v (checks=%+v)", failIDs, sn.Checks)
					}
				})
			}
		})

		// 6) FetchCommitChecks: independent sources, same-(source, ref, sha) retry superseding residual statuses, order independence, and explicit parent/child grouping.
		// Note: GitLab's default /pipelines?sha= endpoint excludes child pipelines unless present in the response;
		// this verifies local grouping when both are returned, NOT default child scanning.
		commitGroupCases := []struct {
			name     string
			pipes    string
			statuses string
			wantFail []int64
			wantDrop string
			wantKeep string
		}{
			{
				name: "independent-web-and-retried-push-forward",
				pipes: fmt.Sprintf(`[
					{"id":100,"project_id":5,"sha":%q,"ref":"release/v1.0.0","status":"failed","source":"push"},
					{"id":101,"project_id":5,"sha":%q,"ref":"release/v1.0.0","status":"success","source":"push"},
					{"id":102,"project_id":5,"sha":%q,"ref":"release/v1.0.0","status":"failed","source":"web"}
				]`, sampleSHA40, sampleSHA40, sampleSHA40),
				statuses: fmt.Sprintf(`[
					{"id":1,"name":"old-push-job","status":"failed","sha":%q,"pipeline_id":100},
					{"id":2,"name":"new-push-job","status":"success","sha":%q,"pipeline_id":101},
					{"id":3,"name":"web-job","status":"failed","sha":%q,"pipeline_id":102},
					{"id":4,"name":"ext-check","status":"failed","sha":%q}
				]`, sampleSHA40, sampleSHA40, sampleSHA40, sampleSHA40),
				wantFail: []int64{102, 3, 4},
				wantDrop: "commit_status:old-push-job",
				wantKeep: "pipeline:pipeline:web",
			},
			{
				name: "independent-web-and-retried-push-reverse",
				pipes: fmt.Sprintf(`[
					{"id":102,"project_id":5,"sha":%q,"ref":"release/v1.0.0","status":"failed","source":"web"},
					{"id":101,"project_id":5,"sha":%q,"ref":"release/v1.0.0","status":"success","source":"push"},
					{"id":100,"project_id":5,"sha":%q,"ref":"release/v1.0.0","status":"failed","source":"push"}
				]`, sampleSHA40, sampleSHA40, sampleSHA40),
				statuses: fmt.Sprintf(`[
					{"id":1,"name":"old-push-job","status":"failed","sha":%q,"pipeline_id":100},
					{"id":2,"name":"new-push-job","status":"success","sha":%q,"pipeline_id":101},
					{"id":3,"name":"web-job","status":"failed","sha":%q,"pipeline_id":102},
					{"id":4,"name":"ext-check","status":"failed","sha":%q}
				]`, sampleSHA40, sampleSHA40, sampleSHA40, sampleSHA40),
				wantFail: []int64{102, 3, 4},
				wantDrop: "commit_status:old-push-job",
				wantKeep: "pipeline:pipeline:web",
			},
			{
				name: "same-source-retry-recovers",
				pipes: fmt.Sprintf(`[
					{"id":100,"project_id":5,"sha":%q,"ref":"release/v1.0.0","status":"failed","source":"push"},
					{"id":101,"project_id":5,"sha":%q,"ref":"release/v1.0.0","status":"success","source":"push"}
				]`, sampleSHA40, sampleSHA40),
				statuses: fmt.Sprintf(`[
					{"id":1,"name":"old-job","status":"failed","sha":%q,"pipeline_id":100},
					{"id":2,"name":"build","status":"success","sha":%q,"pipeline_id":101}
				]`, sampleSHA40, sampleSHA40),
				wantFail: nil,
				wantDrop: "commit_status:old-job",
			},
			{
				name: "grouping-keeps-child-failure-when-returned",
				pipes: fmt.Sprintf(`[
					{"id":100,"project_id":5,"sha":%q,"ref":"release/v1.0.0","status":"success","source":"push"},
					{"id":101,"project_id":5,"sha":%q,"ref":"release/v1.0.0","status":"failed","source":"parent_pipeline"}
				]`, sampleSHA40, sampleSHA40),
				statuses: `[]`,
				wantFail: []int64{101},
			},
			{
				name: "grouping-keeps-parent-failure-when-child-returned",
				pipes: fmt.Sprintf(`[
					{"id":100,"project_id":5,"sha":%q,"ref":"release/v1.0.0","status":"failed","source":"push"},
					{"id":101,"project_id":5,"sha":%q,"ref":"release/v1.0.0","status":"success","source":"parent_pipeline"}
				]`, sampleSHA40, sampleSHA40),
				statuses: `[]`,
				wantFail: []int64{100},
			},
		}
		for _, tc := range commitGroupCases {
			t.Run("commit-checks-grouping/"+tc.name, func(t *testing.T) {
				cg := makeClient(func(_ context.Context, c fakeCall) (forge.ExecResult, error) {
					ep := lastArg(c.args)
					switch {
					case strings.HasPrefix(ep, "projects/acme%2Fapp/pipelines?"):
						return httpResp(200, nil, tc.pipes), nil
					case strings.Contains(ep, "/statuses"):
						return httpResp(200, nil, tc.statuses), nil
					}
					return httpErrResp(1, 404, `{"message":"not found"}`, ""), nil
				})
				sum, err := cg.FetchCommitChecks(ctx, sampleSHA40)
				if err != nil {
					t.Fatalf("FetchCommitChecks err: %v", err)
				}
				byKey := map[string]forge.CheckItem{}
				for _, ch := range sum.Checks {
					byKey[ch.Kind+":"+ch.Name] = ch
				}
				if tc.wantDrop != "" {
					if _, exists := byKey[tc.wantDrop]; exists {
						t.Fatalf("expected %s to be dropped, got %+v", tc.wantDrop, sum.Checks)
					}
				}
				if tc.wantKeep != "" {
					if _, exists := byKey[tc.wantKeep]; !exists {
						t.Fatalf("expected %s to be kept, got %+v", tc.wantKeep, sum.Checks)
					}
				}
				if len(sum.Failures) != len(tc.wantFail) {
					t.Fatalf("failures=%+v, want ids %v", sum.Failures, tc.wantFail)
				}
				gotIDs := map[int64]bool{}
				for _, f := range sum.Failures {
					gotIDs[f.ID] = true
				}
				for _, id := range tc.wantFail {
					if !gotIDs[id] {
						t.Fatalf("missing expected failure id %d in %+v", id, sum.Failures)
					}
				}
			})
		}

		// 9) Unreadable / truncated / invalid SHA / unknown status must return ERR_FORGE_* (never empty set) with paired recovery.
		errMatrix := []struct {
			name string
			resp forge.ExecResult
			want errcode.Code
		}{
			{"403", httpErrResp(1, 403, `{"message":"403 Forbidden"}`, ""), errcode.ErrForgeAuth},
			{"500", httpErrResp(1, 500, `{"message":"boom"}`, ""), errcode.ErrForgeUnavailable},
			{"truncated", httpResp(200, map[string]string{"X-Total": "5"}, fmt.Sprintf(`[{"id":1,"sha":%q,"status":"success"}]`, sampleSHA40)), errcode.ErrForgeResponse},
			{"wrong sha", httpResp(200, nil, fmt.Sprintf(`[{"id":1,"sha":%q,"status":"success"}]`, oldHeadSHA40)), errcode.ErrForgeResponse},
			{"unknown status", httpResp(200, nil, fmt.Sprintf(`[{"id":1,"sha":%q,"status":"alien"}]`, sampleSHA40)), errcode.ErrForgeResponse},
		}
		for _, tc := range errMatrix {
			t.Run("commit-pipeline-err/"+tc.name, func(t *testing.T) {
				resp := tc.resp
				ce := makeClient(func(_ context.Context, c fakeCall) (forge.ExecResult, error) {
					if strings.HasPrefix(lastArg(c.args), "projects/acme%2Fapp/pipelines?") {
						return resp, nil
					}
					return httpResp(200, nil, `[]`), nil
				})
				_, err := ce.FetchCommitChecks(ctx, sampleSHA40)
				testutil.AssertErrCode(t, err, tc.want)
				resp = httpResp(200, nil, `[]`)
				okSum, okErr := ce.FetchCommitChecks(ctx, sampleSHA40)
				if okErr != nil || len(okSum.Checks) != 0 || okSum.HasPending || len(okSum.Failures) != 0 {
					t.Fatalf("paired recovery failed: (%+v, %v)", okSum, okErr)
				}
			})
		}

		// Same error boundary on MR pipelines fallback + paired recovery.
		mrResp := httpErrResp(1, 403, `{"message":"403 Forbidden"}`, "")
		cMRRec := makeClient(func(_ context.Context, c fakeCall) (forge.ExecResult, error) {
			ep := lastArg(c.args)
			switch {
			case ep == "projects/acme%2Fapp/merge_requests/12":
				return httpResp(200, nil, mrJSON("")), nil
			case strings.Contains(ep, "/merge_requests/12/pipelines"):
				return mrResp, nil
			case strings.Contains(ep, "/statuses"), strings.Contains(ep, "/notes"):
				return httpResp(200, nil, `[]`), nil
			}
			return httpErrResp(1, 404, `{"message":"not found"}`, ""), nil
		})
		_, err = cMRRec.FetchSnapshot(ctx, 12, forge.SnapshotOptions{})
		testutil.AssertErrCode(t, err, errcode.ErrForgeAuth)
		mrResp = httpResp(200, nil, `[]`)
		emptySnap, err := cMRRec.FetchSnapshot(ctx, 12, forge.SnapshotOptions{})
		if err != nil || len(emptySnap.Checks) != 0 {
			t.Fatalf("paired recovery true empty set = (%+v, %v)", emptySnap.Checks, err)
		}
	})
}

func TestGitLabWorkItemsLabelsReadbackAndBlockingBoundary(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("Controlled labels preserve custom tags, readback catches silently ignored type label, and close works", func(t *testing.T) {
		t.Parallel()
		issueLabels := []string{"Draft", "team::payments", "priority::p1"}
		issueTitle := "[Jot] payment idea"
		issueState := "opened"
		ignoreNextTypeLabel := false

		fr := &fakeRunner{
			fn: func(_ context.Context, c fakeCall) (forge.ExecResult, error) {
				method := argValue(c.args, "--method")
				ep := lastArg(c.args)
				switch {
				case method == "POST" && ep == "projects/org%2Fsub%2Frepo/issues":
					return httpResp(201, nil, `{"id":100,"iid":7,"title":"[Jot] payment idea","state":"opened","labels":["Draft","team::payments","priority::p1"]}`), nil
				case method == "GET" && ep == "projects/org%2Fsub%2Frepo/issues/7":
					lblJSON, _ := json.Marshal(issueLabels)
					return httpResp(200, nil, fmt.Sprintf(`{"id":100,"iid":7,"title":%q,"state":%q,"labels":%s,"web_url":"https://gitlab.com/org/sub/repo/-/issues/7"}`, issueTitle, issueState, string(lblJSON))), nil
				case method == "GET" && strings.HasPrefix(ep, "projects/org%2Fsub%2Frepo/issues/7/links"):
					return httpResp(200, nil, `[{"iid":3,"title":"related","state":"opened","link_type":"relates_to"},{"iid":4,"title":"downstream","state":"opened","link_type":"blocks"}]`), nil
				case method == "PUT" && ep == "projects/org%2Fsub%2Frepo/issues/7":
					var p map[string]any
					_ = json.Unmarshal([]byte(c.stdin), &p)
					if tStr, ok := p["title"].(string); ok {
						issueTitle = tStr
					}
					if se, ok := p["state_event"].(string); ok && se == "close" {
						issueState = "closed"
					}
					if rm, ok := p["remove_labels"].(string); ok && rm != "" {
						rmSet := map[string]bool{}
						for _, s := range strings.Split(rm, ",") {
							rmSet[strings.ToLower(s)] = true
						}
						var next []string
						for _, l := range issueLabels {
							if !rmSet[strings.ToLower(l)] {
								next = append(next, l)
							}
						}
						issueLabels = next
					}
					if add, ok := p["add_labels"].(string); ok && add != "" {
						for _, s := range strings.Split(add, ",") {
							if ignoreNextTypeLabel && s == "type::prp" {
								continue
							}
							issueLabels = append(issueLabels, s)
						}
					}
					return httpResp(200, nil, `{"id":100,"iid":7}`), nil
				case method == "POST" && ep == "projects/org%2Fsub%2Frepo/issues/7/notes":
					return httpResp(201, nil, `{"id":99}`), nil
				}
				return httpErrResp(1, 404, `{"message":"404 Not Found"}`, ""), nil
			},
		}

		c := &gitlab.Client{
			Repo:   forge.RepoRef{Host: "gitlab.com", Owner: "org/sub", Name: "repo"},
			Runner: fr,
		}

		created, err := c.CreateWorkItem(ctx, forge.CreateWorkItemInput{
			Title:  "[Jot] payment idea",
			Kind:   forge.KindJot,
			Status: forge.StatusDraft,
		})
		if err != nil || created.ID != "#7" || created.Degraded || created.DependencyState != forge.DepClear {
			t.Fatalf("CreateWorkItem = (%+v, %v)", created, err)
		}

		// Simulate silently ignored type::prp label on PUT -> readback MUST catch IssueType="" != "Feature" and set Degraded=true!
		ignoreNextTypeLabel = true
		newTitle := "[RFC v1] payment idea"
		kindPRP := forge.KindPRP
		stReview := forge.StatusInReview
		degItem, err := c.UpdateWorkItem(ctx, "#7", forge.UpdateWorkItemInput{
			Title:  &newTitle,
			Kind:   &kindPRP,
			Status: &stReview,
		})
		if err != nil {
			t.Fatalf("UpdateWorkItem err: %v", err)
		}
		if !degItem.Degraded || degItem.IssueType != "" || degItem.Kind != forge.KindPRP {
			t.Fatalf("expected degraded readback with empty IssueType when type::prp ignored, got %+v", degItem)
		}
		// Custom labels must be preserved.
		hasCustom := 0
		for _, l := range issueLabels {
			if l == "team::payments" || l == "priority::p1" {
				hasCustom++
			}
			if strings.EqualFold(l, "Draft") {
				t.Errorf("Draft label should have been removed: %v", issueLabels)
			}
		}
		if hasCustom != 2 {
			t.Fatalf("custom labels lost: %v", issueLabels)
		}

		// Now allow type::prp -> clean readback (Degraded == false, IssueType == "Feature").
		ignoreNextTypeLabel = false
		cleanItem, err := c.UpdateWorkItem(ctx, "#7", forge.UpdateWorkItemInput{Kind: &kindPRP})
		if err != nil || cleanItem.Degraded || cleanItem.IssueType != "Feature" {
			t.Fatalf("clean UpdateWorkItem = (%+v, %v)", cleanItem, err)
		}

		if err := c.AddWorkItemComment(ctx, "#7", "review note"); err != nil {
			t.Fatalf("AddWorkItemComment err: %v", err)
		}

		closed, err := c.CloseWorkItem(ctx, "#7", forge.CloseWorkItemInput{Status: forge.StatusDone})
		if err != nil || closed.State != "closed" || closed.Status != forge.StatusDone || closed.Degraded {
			t.Fatalf("CloseWorkItem = (%+v, %v)", closed, err)
		}

		// Close as duplicate with DuplicateOf: preserves close/readback, adds no extra external writes,
		// and honestly marks Degraded with an explicit warning naming the unlinked target.
		issueState = "opened"
		callsBeforeDup := len(fr.calls)
		dupClosed, err := c.CloseWorkItem(ctx, "#7", forge.CloseWorkItemInput{Status: forge.StatusDuplicate, DuplicateOf: "2"})
		if err != nil || dupClosed.State != "closed" || dupClosed.Status != forge.StatusDuplicate || !dupClosed.Degraded {
			t.Fatalf("CloseWorkItem(duplicate) = (%+v, %v)", dupClosed, err)
		}
		if !strings.Contains(strings.Join(dupClosed.Warnings, "\n"), "native duplicate link to #2") {
			t.Fatalf("CloseWorkItem(duplicate) missing #2 warning: %+v", dupClosed.Warnings)
		}
		writeCalls := 0
		for _, call := range fr.calls[callsBeforeDup:] {
			if m := argValue(call.args, "--method"); m != "GET" {
				writeCalls++
			}
		}
		if writeCalls != 1 {
			t.Fatalf("CloseWorkItem(duplicate) performed %d external writes, want exactly 1 PUT", writeCalls)
		}
	})

	t.Run("Blocking API strict boundary: only confirmable missing route/license degrades; auth/403/ambiguous-404/truncation fail with DepUnknown", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name         string
			linksResp    forge.ExecResult
			wantErrCode  errcode.Code
			wantDep      forge.DependencyState
			wantSync     forge.SyncState
			wantDegraded bool
		}{
			{
				name:      "open is_blocked_by -> DepBlocked",
				linksResp: httpResp(200, nil, `[{"iid":3,"title":"dep","state":"opened","link_type":"is_blocked_by"}]`),
				wantDep:   forge.DepBlocked,
				wantSync:  forge.SyncSynced,
			},
			{
				name:      "closed is_blocked_by -> DepClear",
				linksResp: httpResp(200, nil, `[{"iid":3,"title":"dep","state":"closed","link_type":"is_blocked_by"}]`),
				wantDep:   forge.DepClear,
				wantSync:  forge.SyncSynced,
			},
			{
				name:         "confirmable license unavailable -> DepUnsupported degraded",
				linksResp:    httpErrResp(1, 403, `{"message":"This feature requires a GitLab Ultimate license"}`, ""),
				wantDep:      forge.DepUnsupported,
				wantSync:     forge.SyncSynced,
				wantDegraded: true,
			},
			{
				name:         "confirmable route not found -> DepUnsupported degraded",
				linksResp:    httpErrResp(1, 404, `{"message":"404 Route Not Found"}`, ""),
				wantDep:      forge.DepUnsupported,
				wantSync:     forge.SyncSynced,
				wantDegraded: true,
			},
			{
				name:         "confirmable higher tier -> DepUnsupported degraded",
				linksResp:    httpErrResp(1, 403, `{"message":"Issue links require a higher tier"}`, ""),
				wantDep:      forge.DepUnsupported,
				wantSync:     forge.SyncSynced,
				wantDegraded: true,
			},
			{
				name:        "403 expired token + license text -> ErrForgeAuth + DepUnknown (never degraded)",
				linksResp:   httpErrResp(1, 403, `{"message":"token is expired; requires ultimate license"}`, ""),
				wantErrCode: errcode.ErrForgeAuth,
				wantDep:     forge.DepUnknown,
				wantSync:    forge.SyncUnsynced,
			},
			{
				name:        "status 0 (no HTTP status) + license text -> ErrForgeUnavailable + DepUnknown",
				linksResp:   httpErrResp(1, 0, "", "requires a GitLab Ultimate license"),
				wantErrCode: errcode.ErrForgeUnavailable,
				wantDep:     forge.DepUnknown,
				wantSync:    forge.SyncUnsynced,
			},
			{
				name:        "403 unrelated tier-root text (frontier/multiplier) -> ErrForgeAuth + DepUnknown",
				linksResp:   httpErrResp(1, 403, `{"message":"403 Forbidden: frontier multiplier policy denied"}`, ""),
				wantErrCode: errcode.ErrForgeAuth,
				wantDep:     forge.DepUnknown,
				wantSync:    forge.SyncUnsynced,
			},
			{
				name:        "403 rate limit mentioning free tier -> ErrForgeUnavailable + DepUnknown",
				linksResp:   httpErrResp(1, 403, `{"message":"rate limit exceeded on free tier"}`, ""),
				wantErrCode: errcode.ErrForgeUnavailable,
				wantDep:     forge.DepUnknown,
				wantSync:    forge.SyncUnsynced,
			},
			{
				name:        "422 non-403/404/501 + license text -> ErrForgeResponse + DepUnknown",
				linksResp:   httpErrResp(1, 422, `{"message":"requires a GitLab Ultimate license"}`, ""),
				wantErrCode: errcode.ErrForgeResponse,
				wantDep:     forge.DepUnknown,
				wantSync:    forge.SyncUnsynced,
			},
			{
				name:        "401 unauthorized -> ErrForgeAuth + DepUnknown",
				linksResp:   httpErrResp(1, 401, `{"message":"401 Unauthorized"}`, ""),
				wantErrCode: errcode.ErrForgeAuth,
				wantDep:     forge.DepUnknown,
				wantSync:    forge.SyncUnsynced,
			},
			{
				name:        "generic 403 forbidden -> ErrForgeAuth + DepUnknown",
				linksResp:   httpErrResp(1, 403, `{"message":"403 Forbidden"}`, ""),
				wantErrCode: errcode.ErrForgeAuth,
				wantDep:     forge.DepUnknown,
				wantSync:    forge.SyncUnsynced,
			},
			{
				name:        "ambiguous 404 Not Found (confidential/unauthorized) -> ErrForgeNotFound + DepUnknown",
				linksResp:   httpErrResp(1, 404, `{"message":"404 Not Found"}`, ""),
				wantErrCode: errcode.ErrForgeNotFound,
				wantDep:     forge.DepUnknown,
				wantSync:    forge.SyncUnsynced,
			},
			{
				name:        "ambiguous 404 Issue Not Found -> ErrForgeNotFound + DepUnknown",
				linksResp:   httpErrResp(1, 404, `{"message":"404 Issue Not Found"}`, ""),
				wantErrCode: errcode.ErrForgeNotFound,
				wantDep:     forge.DepUnknown,
				wantSync:    forge.SyncUnsynced,
			},
			{
				name:        "truncated links pagination -> ErrForgeResponse + SyncPaginationIncomplete + DepUnknown",
				linksResp:   httpResp(200, map[string]string{"X-Total": "10"}, `[{"iid":3,"state":"closed","link_type":"is_blocked_by"}]`),
				wantErrCode: errcode.ErrForgeResponse,
				wantDep:     forge.DepUnknown,
				wantSync:    forge.SyncPaginationIncomplete,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				c := &gitlab.Client{
					Repo: forge.RepoRef{Host: "gitlab.com", Owner: "acme", Name: "app"},
					Runner: &fakeRunner{fn: func(_ context.Context, call fakeCall) (forge.ExecResult, error) {
						ep := lastArg(call.args)
						if strings.Contains(ep, "/links") {
							return tc.linksResp, nil
						}
						return httpResp(200, nil, `{"id":1,"iid":7,"title":"[FINAL] feat","state":"opened","labels":["type::prp","Todo"]}`), nil
					}},
				}
				item, err := c.GetWorkItem(ctx, "#7")
				if tc.wantErrCode != "" {
					testutil.AssertErrCode(t, err, tc.wantErrCode)
				} else if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				if item.DependencyState != tc.wantDep || item.SyncState != tc.wantSync || item.Degraded != tc.wantDegraded {
					t.Fatalf("got dep=%s sync=%s degraded=%v, want dep=%s sync=%s degraded=%v",
						item.DependencyState, item.SyncState, item.Degraded, tc.wantDep, tc.wantSync, tc.wantDegraded)
				}
				if item.Status != forge.StatusBacklog {
					t.Errorf("read Todo label should normalize to StatusBacklog, got %q", item.Status)
				}
			})
		}

		// Paired recovery: same client transitions from 403 auth+license failure (DepUnknown) to clear links (DepClear).
		linksResp := httpErrResp(1, 403, `{"message":"token is expired; requires ultimate license"}`, "")
		cRec := &gitlab.Client{
			Repo: forge.RepoRef{Host: "gitlab.com", Owner: "acme", Name: "app"},
			Runner: &fakeRunner{fn: func(_ context.Context, call fakeCall) (forge.ExecResult, error) {
				if strings.Contains(lastArg(call.args), "/links") {
					return linksResp, nil
				}
				return httpResp(200, nil, `{"id":1,"iid":7,"title":"[FINAL] feat","state":"opened","labels":["type::prp","status::backlog"]}`), nil
			}},
		}
		blockedItem, bErr := cRec.GetWorkItem(ctx, "#7")
		testutil.AssertErrCode(t, bErr, errcode.ErrForgeAuth)
		if blockedItem.DependencyState != forge.DepUnknown || blockedItem.Degraded {
			t.Fatalf("expected DepUnknown non-degraded on expired token, got %+v", blockedItem)
		}
		linksResp = httpResp(200, nil, `[]`)
		okItem, okErr := cRec.GetWorkItem(ctx, "#7")
		if okErr != nil || okItem.DependencyState != forge.DepClear || okItem.SyncState != forge.SyncSynced || okItem.Degraded {
			t.Fatalf("paired recovery failed: (%+v, %v)", okItem, okErr)
		}
	})

	t.Run("ListWorkItems skips closed links and short-circuits unsupported; ListOpenPRsReferencing & refs", func(t *testing.T) {
		t.Parallel()
		linkCalls := 0
		c := &gitlab.Client{
			Repo: forge.RepoRef{Host: "gitlab.com", Owner: "org/sub", Name: "repo"},
			Runner: &fakeRunner{fn: func(_ context.Context, call fakeCall) (forge.ExecResult, error) {
				ep := lastArg(call.args)
				switch {
				case strings.HasPrefix(ep, "projects/org%2Fsub%2Frepo/issues?"):
					return httpResp(200, nil, `[
						{"iid":1,"title":"[FINAL] one","state":"opened","labels":["type::prp","status::backlog"]},
						{"iid":2,"title":"[FINAL] two","state":"opened","labels":["type::prp","status::backlog"]},
						{"iid":3,"title":"[Bug] old","state":"closed","labels":["bug","status::done"]}
					]`), nil
				case strings.Contains(ep, "/links"):
					linkCalls++
					return httpErrResp(1, 501, `{"message":"linked issues feature not implemented"}`, ""), nil
				case strings.HasPrefix(ep, "projects/org%2Fsub%2Frepo/merge_requests?"):
					return httpResp(200, nil, `[
						{"iid":20,"state":"opened","title":"Ref #7","description":""},
						{"iid":21,"state":"opened","title":"Implements org/sub/repo#7","description":""},
						{"iid":22,"state":"opened","title":"Ref other/repo#7","description":""}
					]`), nil
				}
				return httpErrResp(1, 404, `{"message":"404 Not Found"}`, ""), nil
			}},
		}

		res, err := c.ListWorkItems(ctx, forge.ListWorkItemsOptions{State: "all"})
		if err != nil || !res.Degraded || res.Capabilities.HasDependencies || len(res.Items) != 3 {
			t.Fatalf("ListWorkItems = (%+v, %v)", res, err)
		}
		if linkCalls != 1 {
			t.Fatalf("expected links short-circuit to 1 call (and closed skipped), got %d", linkCalls)
		}

		refs, err := c.ListOpenPRsReferencing(ctx, "#7", 20)
		if err != nil || refs.SyncState != forge.SyncSynced || len(refs.PRNumbers) != 1 || refs.PRNumbers[0] != 21 {
			t.Fatalf("ListOpenPRsReferencing = (%+v, %v)", refs, err)
		}

		if c.FormatWorkItemRef("7") != "#7" || c.FormatWorkItemRef("bad") != "" {
			t.Errorf("FormatWorkItemRef mismatch")
		}
		if !c.HasAutoCloseKeyword("Implements org/sub/repo#7", "#7") || !c.HasAutoCloseKeyword("Fixes #7", "#7") || !c.HasAutoCloseKeyword("Closes https://gitlab.com/org/sub/repo/-/issues/7", "#7") {
			t.Errorf("HasAutoCloseKeyword missed valid keyword")
		}
		for _, yes := range []string{
			"Implemented #7",
			"Closing #7",
			"Fixing #7",
			"Resolving #7",
			"Implementing #7",
			"Fixes issue #7",
			"Closes issues #5, #7",
			"Closes other/repo#5, #7",
			"Closes other/repo#5 #7",
			"Resolves other/repo#5 and #7",
			"Fixes #1 issue #7",
			"Part 1.Closes #7",
			"Fixes https://gitlab.com/org/sub/repo/-/work_items/7",
		} {
			if !c.HasAutoCloseKeyword(yes, "#7") {
				t.Errorf("HasAutoCloseKeyword missed GitLab default pattern %q", yes)
			}
		}
		if c.HasAutoCloseKeyword("Closes other/repo#7", "#7") ||
			c.HasAutoCloseKeyword("Closes other/repo#5, other/repo#7", "#7") ||
			c.HasAutoCloseKeyword("Closes other/repo#5 other/repo#7", "#7") ||
			c.HasAutoCloseKeyword("Closes other/repo#5 ordinary #7", "#7") ||
			c.HasAutoCloseKeyword("Ref acme/bug-fix#7", "#7") ||
			c.HasAutoCloseKeyword("Closes acme/bug-fix#7", "#7") ||
			c.HasAutoCloseKeyword("Ref #7", "#7") ||
			c.HasAutoCloseKeyword("Closes #70", "#7") ||
			c.HasAutoCloseKeyword("Closes https://other.example/org/sub/repo/-/issues/7", "#7") ||
			c.HasAutoCloseKeyword("Closes https://gitlab.com/org/other/repo/-/issues/7", "#7") ||
			c.HasAutoCloseKeyword("Fixes https://other.example/org/sub/repo/-/work_items/7", "#7") {
			t.Errorf("HasAutoCloseKeyword false positive")
		}
		glSelf := &gitlab.Client{Repo: forge.RepoRef{Host: "gitlab.example.com", Owner: "org/sub", Name: "repo"}}
		foundGL := glSelf.FindAutoCloseKeywords("Implements org/sub/repo#7, closes #7, fixes https://gitlab.example.com/org/sub/repo/-/issues/8, fixes https://gitlab.com/org/sub/repo/-/issues/9, ref #10")
		if len(foundGL) != 2 || foundGL[0].Ref != "#7" || foundGL[1].Ref != "#8" {
			t.Errorf("FindAutoCloseKeywords = %+v, want [#7 #8]", foundGL)
		}
		gotRefs := c.ExtractReferencedWorkItems("Ref #7, org/sub/repo#7, other/repo#8, foo#9, #10")
		if strings.Join(gotRefs, ",") != "#7,#10" {
			t.Errorf("ExtractReferencedWorkItems = %v, want [#7 #10]", gotRefs)
		}
	})
}

func TestGitLabTimestampFormatSanity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	if time.UTC == nil {
		t.Fatal("unreachable")
	}

	// Additional edge branches for high branch coverage on gitlab client & issues.
	c := &gitlab.Client{
		Repo: forge.RepoRef{Host: "", Owner: "acme", Name: "app"},
		Runner: &fakeRunner{fn: func(_ context.Context, call fakeCall) (forge.ExecResult, error) {
			ep := lastArg(call.args)
			method := argValue(call.args, "--method")
			switch {
			case method == "GET" && strings.HasPrefix(ep, "projects/acme%2Fapp/merge_requests?"):
				return httpResp(200, map[string]string{"X-Total": "bad"}, `[]`), nil
			case method == "PUT" && strings.HasSuffix(ep, "/merge"):
				return httpResp(200, nil, `{"iid":5,"state":"merged","source_branch":"a","target_branch":"main","sha":"`+sampleSHA40+`","merge_commit_sha":"`+mergeSHA40+`"}`), nil
			case method == "GET" && ep == "projects/acme%2Fapp/issues/5":
				return httpResp(200, nil, `{"id":5,"iid":5,"title":"[Bug] b","state":"opened","labels":["bug","wontfix"]}`), nil
			case method == "GET" && strings.HasPrefix(ep, "projects/acme%2Fapp/issues/5/links"):
				return httpResp(200, nil, `[]`), nil
			case method == "PUT" && ep == "projects/acme%2Fapp/issues/5":
				return httpResp(200, nil, `{"id":5,"iid":5}`), nil
			}
			return httpErrResp(1, 404, `{"message":"404 Not Found"}`, ""), nil
		}},
	}

	// Invalid X-Total header & input validation branches.
	_, err := c.ResolvePR(ctx, "feat/none", 0)
	testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	_, err = c.CreatePR(ctx, forge.CreatePRInput{})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = c.UpdatePR(ctx, 0, forge.UpdatePRInput{})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = c.MergePR(ctx, 0, forge.MergePROptions{HeadSHA: sampleSHA40})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = c.MergePR(ctx, 5, forge.MergePROptions{HeadSHA: "short"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = c.MergePR(ctx, 5, forge.MergePROptions{HeadSHA: sampleSHA40, Method: "unknown"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	if mRes, mErr := c.MergePR(ctx, 5, forge.MergePROptions{HeadSHA: sampleSHA40, Method: "merge", CommitTitle: "merge title"}); mErr != nil || !mRes.Merged {
		t.Fatalf("MergePR merge method = (%+v, %v)", mRes, mErr)
	}
	_, err = c.FetchSnapshot(ctx, 0, forge.SnapshotOptions{})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = c.FetchCommitChecks(ctx, "badsha")
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

	_, err = c.ListWorkItems(ctx, forge.ListWorkItemsOptions{State: "bogus"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = c.CreateWorkItem(ctx, forge.CreateWorkItemInput{Title: "   "})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = c.CreateWorkItem(ctx, forge.CreateWorkItemInput{Title: "[Jot] x", Status: "bogus"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = c.CloseWorkItem(ctx, "#5", forge.CloseWorkItemInput{Status: forge.StatusBacklog})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = c.CloseWorkItem(ctx, "#5", forge.CloseWorkItemInput{Status: forge.StatusDone, DuplicateOf: "#2"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = c.CloseWorkItem(ctx, "#5", forge.CloseWorkItemInput{Status: forge.StatusDuplicate, DuplicateOf: "bad"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	// Readback still open on close + DuplicateOf -> degraded with both warnings.
	if cl, cErr := c.CloseWorkItem(ctx, "#5", forge.CloseWorkItemInput{Status: forge.StatusDuplicate, DuplicateOf: "#2"}); cErr != nil || !cl.Degraded || !strings.Contains(strings.Join(cl.Warnings, "\n"), "#2") {
		t.Fatalf("CloseWorkItem degraded readback = (%+v, %v)", cl, cErr)
	}
	err = c.AddWorkItemComment(ctx, "#5", "  ")
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = c.ListOpenPRsReferencing(ctx, "bad", 0)
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	if res, rErr := c.ListOpenPRsReferencing(ctx, "#5", 0); rErr == nil || res.SyncState != forge.SyncPaginationIncomplete {
		t.Fatalf("ListOpenPRsReferencing incomplete = (%+v, %v)", res, rErr)
	}
}

func TestGitLabResolvePRSkipsCrossRepoForks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1) Cross-repo fork MR (!20, source_project_id=999) must NOT shadow same-repo merged MR (!10, source_project_id=5).
	frMixed := &fakeRunner{fn: func(_ context.Context, c fakeCall) (forge.ExecResult, error) {
		ep := lastArg(c.args)
		if strings.HasPrefix(ep, "projects/acme%2Fapp/merge_requests?") {
			return httpResp(200, map[string]string{"X-Next-Page": ""}, `[
				{"iid":10,"state":"merged","title":"same repo","source_branch":"feat/x","target_branch":"v4","sha":"`+sampleSHA40+`","squash_commit_sha":"`+mergeSHA40+`","source_project_id":5,"target_project_id":5},
				{"iid":20,"state":"opened","title":"fork shadow","source_branch":"feat/x","target_branch":"v4","sha":"`+sampleSHA40+`","source_project_id":999,"target_project_id":5}
			]`), nil
		}
		if ep == "projects/acme%2Fapp/merge_requests/20" {
			return httpResp(200, nil, `{"iid":20,"state":"opened","title":"fork shadow","source_branch":"feat/x","target_branch":"v4","sha":"`+sampleSHA40+`","source_project_id":999,"target_project_id":5}`), nil
		}
		return httpErrResp(1, 404, `{"message":"not found"}`, ""), nil
	}}
	clientMixed := &gitlab.Client{Repo: forge.RepoRef{Host: "gitlab.com", Owner: "acme", Name: "app"}, Runner: frMixed}

	got, err := clientMixed.ResolvePR(ctx, "feat/x", 0)
	if err != nil || got.Number != 10 || !got.SameRepo || !got.Merged || got.MergeCommitSHA != mergeSHA40 {
		t.Fatalf("ResolvePR by branch must skip fork MR !20 and return same-repo !10, got=(%+v, %v)", got, err)
	}

	// Explicit IID lookup MUST still return fork MR with SameRepo=false so callers enforce identity rejection.
	gotFork, err := clientMixed.ResolvePR(ctx, "", 20)
	if err != nil || gotFork.Number != 20 || gotFork.SameRepo {
		t.Fatalf("ResolvePR by explicit IID 20 must return fork MR with SameRepo=false, got=(%+v, %v)", gotFork, err)
	}

	// 2) Only cross-repo fork MR exists for branch -> ERR_FORGE_NOT_FOUND.
	frForkOnly := &fakeRunner{fn: func(_ context.Context, _ fakeCall) (forge.ExecResult, error) {
		return httpResp(200, map[string]string{"X-Next-Page": ""}, `[
			{"iid":20,"state":"opened","title":"fork only","source_branch":"feat/fork","target_branch":"v4","sha":"`+sampleSHA40+`","source_project_id":999,"target_project_id":5}
		]`), nil
	}}
	clientForkOnly := &gitlab.Client{Repo: forge.RepoRef{Host: "gitlab.com", Owner: "acme", Name: "app"}, Runner: frForkOnly}
	_, err = clientForkOnly.ResolvePR(ctx, "feat/fork", 0)
	testutil.AssertErrCode(t, err, errcode.ErrForgeNotFound)
}

func TestGitLabAddBlockedByAndSingleItemIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1) POST /links adds is_blocked_by with project_id, treats 409 as idempotent, and readback catches Free-tier relates_to downgrade.
	var (
		postCalls int
		links     = []string{`{"iid":1,"title":"existing","state":"opened","link_type":"is_blocked_by"}`}
		downgrade = false
	)
	c := &gitlab.Client{
		Repo: forge.RepoRef{Host: "gitlab.com", Owner: "acme", Name: "app"},
		Runner: &fakeRunner{fn: func(_ context.Context, call fakeCall) (forge.ExecResult, error) {
			ep := lastArg(call.args)
			method := argValue(call.args, "--method")
			switch {
			case method == "GET" && ep == "projects/acme%2Fapp/issues/2":
				return httpResp(200, nil, `{"id":20,"project_id":99,"iid":2,"title":"[FINAL] two","state":"opened","labels":["type::prp","status::backlog"]}`), nil
			case method == "GET" && strings.HasPrefix(ep, "projects/acme%2Fapp/issues/2/links"):
				return httpResp(200, nil, `[`+strings.Join(links, ",")+`]`), nil
			case method == "POST" && ep == "projects/acme%2Fapp/issues/2/links":
				postCalls++
				if strings.Contains(string(call.stdin), `"target_issue_iid":4`) {
					return httpErrResp(1, 409, `{"message":"Link already exists"}`, ""), nil
				}
				if strings.Contains(string(call.stdin), `"target_issue_iid":3`) {
					if !strings.Contains(string(call.stdin), `"target_project_id":99`) || !strings.Contains(string(call.stdin), `"link_type":"is_blocked_by"`) {
						t.Errorf("unexpected link payload: %s", string(call.stdin))
					}
					if downgrade {
						links = append(links, `{"iid":3,"title":"rel","state":"opened","link_type":"relates_to"}`)
					} else {
						links = append(links, `{"iid":3,"title":"blk","state":"opened","link_type":"is_blocked_by"}`)
					}
					return httpResp(201, nil, `{}`), nil
				}
				if strings.Contains(string(call.stdin), `"target_issue_iid":5`) {
					links = append(links, `{"iid":5,"title":"rel","state":"opened","link_type":"relates_to"}`)
					return httpResp(201, nil, `{}`), nil
				}
			}
			return httpErrResp(1, 404, `{"message":"404 Not Found"}`, ""), nil
		}},
	}

	got, err := c.UpdateWorkItem(ctx, "#2", forge.UpdateWorkItemInput{AddBlockedBy: []string{"#1", "#3", "#3"}})
	if err != nil || got.Degraded || postCalls != 1 || got.DependencyWrites != 1 || strings.Join(got.AcceptedBlockers, ",") != "#3" || len(got.BlockedBy) != 2 {
		t.Fatalf("AddBlockedBy happy path failed: postCalls=%d item=%+v err=%v", postCalls, got, err)
	}
	// 409 is idempotent (DependencyWrites==0, excluded from AcceptedBlockers), while silent relates_to downgrade for #5 records AcceptedBlockers=[#5] and is caught by readback!
	deg, err := c.UpdateWorkItem(ctx, "#2", forge.UpdateWorkItemInput{AddBlockedBy: []string{"#4", "#5"}})
	if err != nil || !deg.Degraded || deg.DependencyWrites != 1 || strings.Join(deg.AcceptedBlockers, ",") != "#5" || !strings.Contains(strings.Join(deg.Warnings, "\n"), "#5") {
		t.Fatalf("expected relates_to downgrade caught by readback with AcceptedBlockers=[#5]: item=%+v err=%v", deg, err)
	}

	// Cross-project closed #1 (project_id=77) must NOT mask local project 99 #1.
	crossPost := 0
	cCross := &gitlab.Client{
		Repo: forge.RepoRef{Host: "gitlab.com", Owner: "acme", Name: "app"},
		Runner: &fakeRunner{fn: func(_ context.Context, call fakeCall) (forge.ExecResult, error) {
			ep := lastArg(call.args)
			method := argValue(call.args, "--method")
			switch {
			case method == "GET" && ep == "projects/acme%2Fapp/issues/2":
				return httpResp(200, nil, `{"id":20,"project_id":99,"iid":2,"title":"[FINAL] two","state":"opened","labels":["type::prp","status::backlog"]}`), nil
			case method == "GET" && strings.HasPrefix(ep, "projects/acme%2Fapp/issues/2/links"):
				return httpResp(200, nil, `[{"iid":1,"project_id":77,"title":"other","state":"closed","web_url":"https://gitlab.com/other/proj/-/issues/1","link_type":"is_blocked_by"}]`), nil
			case method == "POST" && ep == "projects/acme%2Fapp/issues/2/links":
				crossPost++
				return httpResp(201, nil, `{}`), nil
			}
			return httpErrResp(1, 404, `{"message":"404 Not Found"}`, ""), nil
		}},
	}
	crossRes, err := cCross.UpdateWorkItem(ctx, "#2", forge.UpdateWorkItemInput{AddBlockedBy: []string{"#1"}})
	if err != nil || crossPost != 1 || crossRes.DependencyWrites != 1 || !crossRes.Degraded || crossRes.BlockedBy[0].Repo != "other/proj" {
		t.Fatalf("cross-project closed #1 must not satisfy local #1: post=%d item=%+v err=%v", crossPost, crossRes, err)
	}

	// CreateWorkItem tolerates post-create /links truncation and preserves created item as incomplete.
	cCreateTrunc := &gitlab.Client{
		Repo: forge.RepoRef{Host: "gitlab.com", Owner: "acme", Name: "app"},
		Runner: &fakeRunner{fn: func(_ context.Context, call fakeCall) (forge.ExecResult, error) {
			ep := lastArg(call.args)
			method := argValue(call.args, "--method")
			switch {
			case method == "POST" && ep == "projects/acme%2Fapp/issues":
				return httpResp(201, nil, `{"id":101,"project_id":99,"iid":1,"title":"[FINAL] one","state":"opened"}`), nil
			case method == "GET" && ep == "projects/acme%2Fapp/issues/1":
				return httpResp(200, nil, `{"id":101,"project_id":99,"iid":1,"title":"[FINAL] one","state":"opened","labels":["type::prp","status::backlog"]}`), nil
			case method == "GET" && strings.HasPrefix(ep, "projects/acme%2Fapp/issues/1/links"):
				return httpResp(200, map[string]string{"X-Total": "10"}, `[{"iid":9,"state":"opened","link_type":"is_blocked_by"}]`), nil
			}
			return httpErrResp(1, 404, `{"message":"404 Not Found"}`, ""), nil
		}},
	}
	crItem, err := cCreateTrunc.CreateWorkItem(ctx, forge.CreateWorkItemInput{Title: "[FINAL] one", Kind: forge.KindPRP, Status: forge.StatusBacklog})
	if err != nil || crItem.ID != "#1" || crItem.SyncState != forge.SyncPaginationIncomplete || !crItem.Degraded {
		t.Fatalf("CreateWorkItem with truncated /links must return created item: item=%+v err=%v", crItem, err)
	}

	// UpdateWorkItem(AddBlockedBy) with truncated post-POST /links readback preserves DependencyWrites=1 and SyncPaginationIncomplete.
	cUpdTrunc := &gitlab.Client{
		Repo: forge.RepoRef{Host: "gitlab.com", Owner: "acme", Name: "app"},
		Runner: &fakeRunner{fn: func(_ context.Context, call fakeCall) (forge.ExecResult, error) {
			ep := lastArg(call.args)
			method := argValue(call.args, "--method")
			switch {
			case method == "GET" && ep == "projects/acme%2Fapp/issues/2":
				return httpResp(200, nil, `{"id":20,"project_id":99,"iid":2,"title":"[FINAL] two","description":"Base\nOwner @ get","state":"opened","labels":["type::prp","status::backlog"]}`), nil
			case method == "GET" && strings.HasPrefix(ep, "projects/acme%2Fapp/issues/2/links") && postCalls == 0:
				return httpResp(200, nil, `[]`), nil
			case method == "POST" && ep == "projects/acme%2Fapp/issues/2/links":
				postCalls = 99
				return httpResp(201, nil, `{}`), nil
			case method == "GET" && strings.HasPrefix(ep, "projects/acme%2Fapp/issues/2/links"):
				return httpResp(200, map[string]string{"X-Total": "1"}, `[]`), nil
			case method == "PUT" && ep == "projects/acme%2Fapp/issues/2":
				if !strings.Contains(string(call.stdin), "Owner @ get") {
					t.Errorf("BodyTransform did not run on latest pre-PUT description: %s", string(call.stdin))
				}
				return httpResp(200, nil, `{"id":20,"project_id":99,"iid":2}`), nil
			}
			return httpErrResp(1, 404, `{"message":"404 Not Found"}`, ""), nil
		}},
	}
	postCalls = 0
	utItem, err := cUpdTrunc.UpdateWorkItem(ctx, "#2", forge.UpdateWorkItemInput{
		AddBlockedBy: []string{"#1"},
		BodyTransform: func(latest string) (string, bool) {
			return latest + "\npatched", true
		},
	})
	if err != nil || utItem.DependencyWrites != 1 || strings.Join(utItem.AcceptedBlockers, ",") != "#1" || utItem.SyncState != forge.SyncPaginationIncomplete || !utItem.Degraded {
		t.Fatalf("UpdateWorkItem with truncated post-POST readback must preserve DependencyWrites=1 and AcceptedBlockers=[#1]: item=%+v err=%v", utItem, err)
	}

	// 2) ListWorkItems isolates single-item /links truncation without poisoning healthy sibling #1.
	cIso := &gitlab.Client{
		Repo: forge.RepoRef{Host: "gitlab.com", Owner: "acme", Name: "app"},
		Runner: &fakeRunner{fn: func(_ context.Context, call fakeCall) (forge.ExecResult, error) {
			ep := lastArg(call.args)
			switch {
			case strings.HasPrefix(ep, "projects/acme%2Fapp/issues?"):
				return httpResp(200, nil, `[
					{"iid":1,"title":"[FINAL] healthy","state":"opened","labels":["type::prp","status::backlog"]},
					{"iid":2,"title":"[FINAL] truncated","state":"opened","labels":["type::prp","status::backlog"]}
				]`), nil
			case strings.HasPrefix(ep, "projects/acme%2Fapp/issues/1/links"):
				return httpResp(200, nil, `[]`), nil
			case strings.HasPrefix(ep, "projects/acme%2Fapp/issues/2/links"):
				return httpResp(200, map[string]string{"X-Total": "10"}, `[{"iid":9,"state":"opened","link_type":"is_blocked_by"}]`), nil
			}
			return httpErrResp(1, 404, `{"message":"404 Not Found"}`, ""), nil
		}},
	}
	res, err := cIso.ListWorkItems(ctx, forge.ListWorkItemsOptions{State: "open"})
	if err != nil || res.SyncState != forge.SyncSynced || len(res.Items) != 2 || len(res.Warnings) == 0 {
		t.Fatalf("ListWorkItems must isolate single-item links failure: res=%+v err=%v", res, err)
	}
	if res.Items[0].SyncState != forge.SyncSynced || res.Items[0].DependencyState != forge.DepClear {
		t.Fatalf("healthy item #1 poisoned: %+v", res.Items[0])
	}
	if res.Items[1].SyncState != forge.SyncPaginationIncomplete || res.Items[1].DependencyState != forge.DepUnknown {
		t.Fatalf("truncated item #2 not isolated: %+v", res.Items[1])
	}
}
