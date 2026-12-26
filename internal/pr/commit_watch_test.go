package pr

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/testutil"
)

type commitTestClock struct {
	now    time.Time
	sleeps []time.Duration
}

func (c *commitTestClock) Now() time.Time { return c.now }
func (c *commitTestClock) Sleep(_ context.Context, d time.Duration) error {
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	return nil
}

type fakeCommitChecksClient struct {
	calls int
	fn    func(call int, sha string) (forge.CommitCheckSummary, error)
}

func (f *fakeCommitChecksClient) FetchCommitChecks(_ context.Context, sha string) (forge.CommitCheckSummary, error) {
	f.calls++
	return f.fn(f.calls, sha)
}

func TestWatchCommitChecksEmptyRequiredPendingAndBackoff(t *testing.T) {
	sha := strings.Repeat("c", 40)
	clk := &commitTestClock{now: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)}
	client := &fakeCommitChecksClient{
		fn: func(call int, s string) (forge.CommitCheckSummary, error) {
			switch call {
			case 1:
				// Empty checks with RequireChecks=true MUST be treated as pending!
				return forge.CommitCheckSummary{HeadSHA: s}, nil
			case 2:
				return forge.CommitCheckSummary{
					HeadSHA: s,
					Checks: []forge.CheckItem{
						{Kind: "check_run", Name: "test", Status: "in_progress", HeadSHA: s},
					},
					HasPending: true,
				}, nil
			default:
				return forge.CommitCheckSummary{
					HeadSHA: s,
					Checks: []forge.CheckItem{
						{Kind: "check_run", Name: "test", Status: "completed", Conclusion: "success", HeadSHA: s},
					},
				}, nil
			}
		},
	}

	res, err := WatchCommitChecks(context.Background(), client, CommitWatchOptions{
		CommitSHA:     sha,
		RequireChecks: true,
		Timeout:       5 * time.Minute,
		InitialDelay:  10 * time.Second,
		Clock:         clk,
	})
	if err != nil {
		t.Fatalf("WatchCommitChecks failed: %v", err)
	}
	if res.Status != StatusChecksPassed || res.Polls != 3 {
		t.Fatalf("result = %+v, want StatusChecksPassed polls=3", res)
	}
	if len(clk.sleeps) != 2 || clk.sleeps[0] != 10*time.Second || clk.sleeps[1] != 20*time.Second {
		t.Fatalf("sleeps = %v, want [10s 20s]", clk.sleeps)
	}
}

func TestWatchCommitChecksNoWatchAndErrors(t *testing.T) {
	sha := strings.Repeat("d", 40)

	t.Run("NoWatch returns pending with zero sleeps on empty required checks", func(t *testing.T) {
		clk := &commitTestClock{now: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)}
		client := &fakeCommitChecksClient{
			fn: func(_ int, s string) (forge.CommitCheckSummary, error) {
				return forge.CommitCheckSummary{HeadSHA: s}, nil
			},
		}
		res, err := WatchCommitChecks(context.Background(), client, CommitWatchOptions{
			CommitSHA:     sha,
			RequireChecks: true,
			NoWatch:       true,
			Clock:         clk,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Status != StatusPending || res.Polls != 1 || len(clk.sleeps) != 0 {
			t.Fatalf("result = %+v sleeps=%v, want pending polls=1 sleeps=[]", res, clk.sleeps)
		}
	})

	t.Run("CI failure returns ci_failed immediately", func(t *testing.T) {
		clk := &commitTestClock{now: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)}
		client := &fakeCommitChecksClient{
			fn: func(_ int, s string) (forge.CommitCheckSummary, error) {
				return forge.CommitCheckSummary{
					HeadSHA: s,
					Checks: []forge.CheckItem{
						{Kind: "check_run", Name: "test", Status: "completed", Conclusion: "failure", HeadSHA: s},
					},
				}, nil
			},
		}
		res, err := WatchCommitChecks(context.Background(), client, CommitWatchOptions{
			CommitSHA:     sha,
			RequireChecks: true,
			Clock:         clk,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Status != StatusCIFailed || len(res.Failures) != 1 || len(clk.sleeps) != 0 {
			t.Fatalf("result = %+v, want ci_failed", res)
		}
	})

	t.Run("mismatched head_sha returns ERR_FORGE_RESPONSE", func(t *testing.T) {
		client := &fakeCommitChecksClient{
			fn: func(_ int, _ string) (forge.CommitCheckSummary, error) {
				return forge.CommitCheckSummary{HeadSHA: strings.Repeat("e", 40)}, nil
			},
		}
		_, err := WatchCommitChecks(context.Background(), client, CommitWatchOptions{
			CommitSHA: sha,
			NoWatch:   true,
		})
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	})

	t.Run("forge auth error never downgrades", func(t *testing.T) {
		client := &fakeCommitChecksClient{
			fn: func(_ int, _ string) (forge.CommitCheckSummary, error) {
				return forge.CommitCheckSummary{}, errcode.New(errcode.ErrForgeAuth, "unauthorized")
			},
		}
		_, err := WatchCommitChecks(context.Background(), client, CommitWatchOptions{
			CommitSHA: sha,
		})
		testutil.AssertErrCode(t, err, errcode.ErrForgeAuth)
	})

	t.Run("required empty checks time out", func(t *testing.T) {
		clk := &commitTestClock{now: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)}
		client := &fakeCommitChecksClient{
			fn: func(_ int, s string) (forge.CommitCheckSummary, error) {
				return forge.CommitCheckSummary{HeadSHA: s}, nil
			},
		}
		res, err := WatchCommitChecks(context.Background(), client, CommitWatchOptions{
			CommitSHA:     sha,
			RequireChecks: true,
			Timeout:       25 * time.Second,
			InitialDelay:  10 * time.Second,
			Clock:         clk,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Status != StatusTimeout {
			t.Fatalf("Status = %q, want timeout", res.Status)
		}
	})
}
