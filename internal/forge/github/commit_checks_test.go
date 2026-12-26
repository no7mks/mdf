package github

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/testutil"
)

type fakeCommitExec struct {
	handler func(args []string) (forge.ExecResult, error)
}

func (f *fakeCommitExec) Run(_ context.Context, _ string, _ []string, _ []byte, _ string, args ...string) (forge.ExecResult, error) {
	return f.handler(args)
}

func TestFetchCommitChecksPaginationAndExactHeadSHA(t *testing.T) {
	sha := strings.Repeat("a", 40)
	client := &Client{
		Repo: forge.RepoRef{Host: "github.com", Owner: "no7mks", Name: "mdf"},
		Runner: &fakeCommitExec{handler: func(args []string) (forge.ExecResult, error) {
			ep := args[len(args)-1]
			switch {
			case strings.Contains(ep, "/commits/"+sha+"/check-runs") && (strings.HasSuffix(ep, "page=1") || strings.Contains(ep, "page=1&")):
				runs := make([]map[string]any, 100)
				for i := 0; i < 100; i++ {
					runs[i] = map[string]any{
						"id":         int64(i + 1),
						"name":       fmt.Sprintf("job-%03d", i+1),
						"status":     "completed",
						"conclusion": "success",
						"html_url":   "https://github.com/no7mks/mdf/runs/1",
					}
				}
				raw, _ := json.Marshal(map[string]any{"total_count": 101, "check_runs": runs})
				return forge.ExecResult{ExitCode: 0, Stdout: raw}, nil
			case strings.Contains(ep, "/commits/"+sha+"/check-runs") && strings.Contains(ep, "page=2"):
				raw, _ := json.Marshal(map[string]any{
					"total_count": 101,
					"check_runs": []map[string]any{
						{"id": int64(101), "name": "job-101", "status": "in_progress", "conclusion": ""},
					},
				})
				return forge.ExecResult{ExitCode: 0, Stdout: raw}, nil
			case strings.Contains(ep, "/commits/"+sha+"/statuses"):
				raw, _ := json.Marshal([]map[string]any{
					{"id": int64(1), "context": "ci/build", "state": "failure", "created_at": "2026-12-25T10:00:00Z"},
					{"id": int64(2), "context": "ci/build", "state": "success", "created_at": "2026-12-25T10:05:00Z"},
					{"id": int64(3), "context": "ci/lint", "state": "failure", "created_at": "2026-12-25T10:06:00Z"},
				})
				return forge.ExecResult{ExitCode: 0, Stdout: raw}, nil
			default:
				return forge.ExecResult{ExitCode: 1, Stderr: []byte("unexpected endpoint: " + ep)}, nil
			}
		}},
	}

	sum, err := client.FetchCommitChecks(context.Background(), sha)
	if err != nil {
		t.Fatalf("FetchCommitChecks failed: %v", err)
	}
	if sum.HeadSHA != sha {
		t.Fatalf("HeadSHA = %q, want %q", sum.HeadSHA, sha)
	}
	if len(sum.Checks) != 103 {
		t.Fatalf("len(Checks) = %d, want 103", len(sum.Checks))
	}
	if !sum.HasPending {
		t.Fatalf("HasPending = false, want true")
	}
	if len(sum.Failures) != 1 || sum.Failures[0].Name != "ci/lint" {
		t.Fatalf("Failures = %+v, want [ci/lint]", sum.Failures)
	}
	for _, c := range sum.Checks {
		if c.HeadSHA != sha || !c.CorrelatedToHead {
			t.Fatalf("check %+v not bound to exact sha %s", c, sha)
		}
	}
}

func TestFetchCommitChecksErrors(t *testing.T) {
	sha := strings.Repeat("b", 40)

	t.Run("invalid SHA returns ERR_INVALID_USAGE", func(t *testing.T) {
		client := &Client{Repo: forge.RepoRef{Host: "github.com", Owner: "o", Name: "r"}}
		_, err := client.FetchCommitChecks(context.Background(), "shortsha")
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	})

	t.Run("401 returns ERR_FORGE_AUTH", func(t *testing.T) {
		client := &Client{
			Repo: forge.RepoRef{Host: "github.com", Owner: "o", Name: "r"},
			Runner: &fakeCommitExec{handler: func(_ []string) (forge.ExecResult, error) {
				return forge.ExecResult{ExitCode: 1, Stderr: []byte("gh: Bad credentials (HTTP 401)")}, nil
			}},
		}
		_, err := client.FetchCommitChecks(context.Background(), sha)
		testutil.AssertErrCode(t, err, errcode.ErrForgeAuth)
	})

	t.Run("completed check-run missing conclusion returns ERR_FORGE_RESPONSE", func(t *testing.T) {
		client := &Client{
			Repo: forge.RepoRef{Host: "github.com", Owner: "o", Name: "r"},
			Runner: &fakeCommitExec{handler: func(args []string) (forge.ExecResult, error) {
				ep := args[len(args)-1]
				if strings.Contains(ep, "check-runs") {
					return forge.ExecResult{ExitCode: 0, Stdout: []byte(`{"total_count":1,"check_runs":[{"id":1,"name":"test","status":"completed","conclusion":""}]}`)}, nil
				}
				return forge.ExecResult{ExitCode: 0, Stdout: []byte(`[]`)}, nil
			}},
		}
		_, err := client.FetchCommitChecks(context.Background(), sha)
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	})
}
