package github

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/testutil"
)

type writeCapturingRunner struct {
	fn func(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) (forge.ExecResult, error)
}

func (r writeCapturingRunner) Run(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) (forge.ExecResult, error) {
	return r.fn(ctx, dir, env, stdin, name, args...)
}

func TestClientWritePRMethodsAndErrorClassification(t *testing.T) {
	const headSHA = "1111111111111111111111111111111111111111"
	const mergeSHA = "2222222222222222222222222222222222222222"

	repo := forge.RepoRef{Host: "github.com", Owner: "no7mks", Name: "mdf"}

	t.Run("CreatePR sends stdin JSON with --input - and maps Draft and SameRepo", func(t *testing.T) {
		var gotArgs []string
		var gotBody map[string]any
		c := &Client{
			Repo: repo,
			Runner: writeCapturingRunner{fn: func(_ context.Context, _ string, _ []string, stdin []byte, name string, args ...string) (forge.ExecResult, error) {
				if name != "gh" {
					t.Fatalf("unexpected binary %q", name)
				}
				gotArgs = append([]string(nil), args...)
				if err := json.Unmarshal(stdin, &gotBody); err != nil {
					t.Fatalf("unmarshal stdin json: %v", err)
				}
				resp := map[string]any{
					"number":   42,
					"state":    "open",
					"draft":    true,
					"title":    gotBody["title"],
					"body":     gotBody["body"],
					"html_url": "https://github.com/no7mks/mdf/pull/42",
					"head": map[string]any{
						"sha":  headSHA,
						"ref":  "feat/4a",
						"repo": map[string]any{"full_name": "no7mks/mdf"},
					},
					"base": map[string]any{
						"sha":  mergeSHA,
						"ref":  "v4",
						"repo": map[string]any{"full_name": "no7mks/mdf"},
					},
				}
				b, _ := json.Marshal(resp)
				return forge.ExecResult{ExitCode: 0, Stdout: b}, nil
			}},
		}
		pr, err := c.CreatePR(context.Background(), forge.CreatePRInput{
			Title: "feat(route): implement Step 4A",
			Body:  "Ref #115\n--flag-like-line",
			Head:  "feat/4a",
			Base:  "v4",
			Draft: true,
		})
		if err != nil {
			t.Fatalf("CreatePR failed: %v", err)
		}
		if pr.Number != 42 || !pr.Draft || !pr.SameRepo || pr.Title != "feat(route): implement Step 4A" {
			t.Fatalf("unexpected created PR: %+v", pr)
		}
		joined := strings.Join(gotArgs, " ")
		if !strings.Contains(joined, "--method POST") || !strings.Contains(joined, "--input -") {
			t.Fatalf("expected --method POST and --input - in args, got %v", gotArgs)
		}
		if gotBody["body"] != "Ref #115\n--flag-like-line" {
			t.Fatalf("stdin body mismatch: %+v", gotBody)
		}
	})

	t.Run("UpdatePR patches existing PR via stdin JSON", func(t *testing.T) {
		newTitle := "feat(route): updated title"
		c := &Client{
			Repo: repo,
			Runner: writeCapturingRunner{fn: func(_ context.Context, _ string, _ []string, stdin []byte, _ string, args ...string) (forge.ExecResult, error) {
				if !strings.Contains(strings.Join(args, " "), "--method PATCH") {
					t.Fatalf("expected PATCH, got %v", args)
				}
				resp := map[string]any{
					"number": 42,
					"state":  "open",
					"title":  newTitle,
					"head":   map[string]any{"sha": headSHA, "ref": "feat/4a", "repo": map[string]any{"full_name": "other/mdf"}},
					"base":   map[string]any{"sha": mergeSHA, "ref": "v4", "repo": map[string]any{"full_name": "no7mks/mdf"}},
				}
				b, _ := json.Marshal(resp)
				return forge.ExecResult{ExitCode: 0, Stdout: b}, nil
			}},
		}
		pr, err := c.UpdatePR(context.Background(), 42, forge.UpdatePRInput{Title: &newTitle})
		if err != nil {
			t.Fatalf("UpdatePR failed: %v", err)
		}
		if pr.Title != newTitle || pr.SameRepo {
			t.Fatalf("expected updated title and SameRepo=false for fork, got %+v", pr)
		}
	})

	t.Run("MergePR pins sha and defaults method to merge", func(t *testing.T) {
		var gotPayload map[string]any
		c := &Client{
			Repo: repo,
			Runner: writeCapturingRunner{fn: func(_ context.Context, _ string, _ []string, stdin []byte, _ string, args ...string) (forge.ExecResult, error) {
				if !strings.Contains(strings.Join(args, " "), "--method PUT") {
					t.Fatalf("expected PUT, got %v", args)
				}
				_ = json.Unmarshal(stdin, &gotPayload)
				return forge.ExecResult{ExitCode: 0, Stdout: []byte(`{"sha":"` + mergeSHA + `","merged":true,"message":"Pull Request successfully merged"}`)}, nil
			}},
		}
		res, err := c.MergePR(context.Background(), 42, forge.MergePROptions{HeadSHA: headSHA})
		if err != nil {
			t.Fatalf("MergePR failed: %v", err)
		}
		if !res.Merged || res.SHA != mergeSHA || gotPayload["merge_method"] != "merge" || gotPayload["sha"] != headSHA {
			t.Fatalf("unexpected MergePR result=%+v payload=%+v", res, gotPayload)
		}
	})

	t.Run("N8 HTTP 405/409 non-transient ErrForgeResponse and 403/422 workflow scope ErrForgeAuth", func(t *testing.T) {
		cases := []struct {
			name        string
			path        string
			stderr      string
			stdout      string
			wantCode    errcode.Code
			wantTrans   bool
			wantContain string
		}{
			{
				name:      "405 method not allowed / not mergeable",
				path:      "/repos/no7mks/mdf/pulls/12/merge",
				stderr:    "gh: Pull Request is not mergeable (HTTP 405)",
				wantCode:  errcode.ErrForgeResponse,
				wantTrans: false,
			},
			{
				name:      "409 head SHA mismatch",
				path:      "/repos/no7mks/mdf/pulls/12/merge",
				stderr:    "gh: Head branch was modified (HTTP 409)",
				wantCode:  errcode.ErrForgeResponse,
				wantTrans: false,
			},
			{
				name:        "403 missing workflow scope",
				path:        "/repos/no7mks/mdf/pulls/12/merge",
				stderr:      "gh: refusing to allow a GitHub App to create or update workflow `.github/workflows/ci.yml` without `workflows` permission (HTTP 403)",
				wantCode:    errcode.ErrForgeAuth,
				wantTrans:   false,
				wantContain: "gh pr merge 12 --merge",
			},
			{
				name:        "422 missing workflow scope",
				path:        "/repos/no7mks/mdf/pulls/99/merge",
				stderr:      "gh: Validation Failed (HTTP 422)",
				stdout:      `{"message":"Cannot update .github/workflows/ci.yml without workflow scope"}`,
				wantCode:    errcode.ErrForgeAuth,
				wantTrans:   false,
				wantContain: "gh pr merge 99 --merge",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := classifyGHFailure(tc.path, forge.ExecResult{
					ExitCode: 1,
					Stderr:   []byte(tc.stderr),
					Stdout:   []byte(tc.stdout),
				})
				testutil.AssertErrCode(t, err, tc.wantCode)
				if forge.IsTransient(err) != tc.wantTrans {
					t.Errorf("IsTransient = %v, want %v", forge.IsTransient(err), tc.wantTrans)
				}
				if tc.wantContain != "" && !strings.Contains(err.Error(), tc.wantContain) {
					t.Errorf("error %q missing guidance %q", err.Error(), tc.wantContain)
				}
			})
		}
	})

	t.Run("Validation errors on CreatePR/UpdatePR/MergePR", func(t *testing.T) {
		c := &Client{Repo: repo}
		_, err := c.CreatePR(context.Background(), forge.CreatePRInput{Title: "", Head: "a", Base: "v4"})
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		_, err = c.UpdatePR(context.Background(), 0, forge.UpdatePRInput{})
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		_, err = c.MergePR(context.Background(), 0, forge.MergePROptions{HeadSHA: headSHA})
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		_, err = c.MergePR(context.Background(), 1, forge.MergePROptions{HeadSHA: "short"})
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		_, err = c.MergePR(context.Background(), 1, forge.MergePROptions{HeadSHA: headSHA, Method: "fast"})
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	})
}
