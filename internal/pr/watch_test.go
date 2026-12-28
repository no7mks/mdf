package pr_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/pr"
	"github.com/no7mks/mdf/internal/testutil"
)

const (
	sha1 = "1111111111111111111111111111111111111111"
	sha2 = "2222222222222222222222222222222222222222"
	mSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type fakeClock struct {
	now     time.Time
	sleeps  []time.Duration
	onSleep func(d time.Duration) error
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time { return c.now }

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	if c.onSleep != nil {
		return c.onSleep(d)
	}
	return nil
}

type fakeClient struct {
	resolveFn  func(branch string, number int) (forge.PullRequest, error)
	snapshotFn func(prNumber int, opts forge.SnapshotOptions) (forge.PRSnapshot, error)
	createFn   func(in forge.CreatePRInput) (forge.PullRequest, error)
	updateFn   func(prNumber int, in forge.UpdatePRInput) (forge.PullRequest, error)
	mergeFn    func(prNumber int, opts forge.MergePROptions) (forge.MergePRResult, error)
	resolveN   int
	snapshotN  int
	createN    int
	updateN    int
	mergeN     int
	lastOpts   forge.SnapshotOptions
}

func (f *fakeClient) ResolvePR(_ context.Context, branch string, number int) (forge.PullRequest, error) {
	f.resolveN++
	if f.resolveFn != nil {
		return f.resolveFn(branch, number)
	}
	return openPull(number, sha1), nil
}

func (f *fakeClient) FetchSnapshot(_ context.Context, prNumber int, opts forge.SnapshotOptions) (forge.PRSnapshot, error) {
	f.snapshotN++
	f.lastOpts = opts
	return f.snapshotFn(prNumber, opts)
}

func (f *fakeClient) CreatePR(_ context.Context, in forge.CreatePRInput) (forge.PullRequest, error) {
	f.createN++
	if f.createFn != nil {
		return f.createFn(in)
	}
	return openPull(1, sha1), nil
}

func (f *fakeClient) UpdatePR(_ context.Context, prNumber int, in forge.UpdatePRInput) (forge.PullRequest, error) {
	f.updateN++
	if f.updateFn != nil {
		return f.updateFn(prNumber, in)
	}
	return openPull(prNumber, sha1), nil
}

func (f *fakeClient) MergePR(_ context.Context, prNumber int, opts forge.MergePROptions) (forge.MergePRResult, error) {
	f.mergeN++
	if f.mergeFn != nil {
		return f.mergeFn(prNumber, opts)
	}
	return forge.MergePRResult{SHA: sha2, Merged: true}, nil
}

func openPull(num int, head string) forge.PullRequest {
	return forge.PullRequest{
		Number:       num,
		State:        "open",
		SameRepo:     true,
		HeadSHA:      head,
		HeadRef:      "feat/watch",
		BaseRef:      "v4",
		Mergeability: "mergeable",
	}
}

func TestWatchExponentialBackoffAndTimeout(t *testing.T) {
	t.Run("default backoff sequence truncates final sleep to deadline (400s)", func(t *testing.T) {
		clk := newFakeClock()
		cli := &fakeClient{
			snapshotFn: func(prNum int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{
					Pull: openPull(prNum, sha1),
					Checks: []forge.CheckItem{{
						Kind: "workflow", ID: 1, RunID: 1, Attempt: 1, Name: "CI",
						Status: "in_progress", HeadSHA: sha1, CorrelatedToHead: true,
					}},
				}, nil
			},
		}
		res, err := pr.Watch(context.Background(), cli, pr.WatchOptions{
			PRNumber: 7,
			Timeout:  400 * time.Second,
			Clock:    clk,
		})
		if err != nil {
			t.Fatalf("Watch err: %v", err)
		}
		if res.Status != pr.StatusTimeout || res.RemainingTimeoutSec != 0 {
			t.Fatalf("got status=%q rem=%d, want timeout/0", res.Status, res.RemainingTimeoutSec)
		}
		wantSleeps := []time.Duration{
			15 * time.Second, 30 * time.Second, 60 * time.Second,
			120 * time.Second, 120 * time.Second, 55 * time.Second,
		}
		if !reflect.DeepEqual(clk.sleeps, wantSleeps) {
			t.Errorf("sleeps = %v, want %v", clk.sleeps, wantSleeps)
		}
	})

	t.Run("custom interval overrides initial delay and cap scales if interval > 120s", func(t *testing.T) {
		clk := newFakeClock()
		cli := &fakeClient{
			snapshotFn: func(prNum int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{
					Pull:   openPull(prNum, sha1),
					Checks: []forge.CheckItem{{Kind: "check", Name: "c", Status: "queued", CorrelatedToHead: true}},
				}, nil
			},
		}
		res, err := pr.Watch(context.Background(), cli, pr.WatchOptions{
			PRNumber:     7,
			Timeout:      20 * time.Second,
			InitialDelay: 5 * time.Second,
			Clock:        clk,
		})
		if err != nil || res.Status != pr.StatusTimeout {
			t.Fatalf("got (%+v, %v), want timeout", res, err)
		}
		want := []time.Duration{5 * time.Second, 10 * time.Second, 5 * time.Second}
		if !reflect.DeepEqual(clk.sleeps, want) {
			t.Errorf("sleeps = %v, want %v", clk.sleeps, want)
		}

		// interval > 120s keeps initial delay as cap.
		clk2 := newFakeClock()
		_, err = pr.Watch(context.Background(), cli, pr.WatchOptions{
			PRNumber:     7,
			Timeout:      300 * time.Second,
			InitialDelay: 180 * time.Second,
			Clock:        clk2,
		})
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		want2 := []time.Duration{180 * time.Second, 120 * time.Second}
		if !reflect.DeepEqual(clk2.sleeps, want2) {
			t.Errorf("sleeps2 = %v, want %v", clk2.sleeps, want2)
		}
	})

	t.Run("transient 503 resets counter on recovery and fails after 3 consecutive", func(t *testing.T) {
		clk := newFakeClock()
		call := 0
		transient503 := forge.MarkTransient(errcode.New(errcode.ErrForgeUnavailable, "HTTP 503"))
		cli := &fakeClient{
			snapshotFn: func(prNum int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				call++
				// Fail 1, 2 -> recover on 3 (in_progress) -> fail 4, 5, 6 -> abort!
				if call == 1 || call == 2 || call >= 4 {
					return forge.PRSnapshot{}, transient503
				}
				return forge.PRSnapshot{
					Pull:   openPull(prNum, sha1),
					Checks: []forge.CheckItem{{Kind: "check", Name: "c", Status: "in_progress", CorrelatedToHead: true}},
				}, nil
			},
		}
		_, err := pr.Watch(context.Background(), cli, pr.WatchOptions{
			PRNumber: 7,
			Timeout:  10 * time.Minute,
			Clock:    clk,
		})
		testutil.AssertErrCode(t, err, errcode.ErrForgeUnavailable)
		// Call 1(503)->15s, Call 2(503)->30s, Call 3(in_progress)->15s, Call 4(503)->15s, Call 5(503)->30s, Call 6(503)->fail!
		want := []time.Duration{15 * time.Second, 30 * time.Second, 15 * time.Second, 15 * time.Second, 30 * time.Second}
		if !reflect.DeepEqual(clk.sleeps, want) {
			t.Errorf("sleeps = %v, want %v", clk.sleeps, want)
		}
	})

	t.Run("non-transient error fails immediately with 0 sleeps", func(t *testing.T) {
		clk := newFakeClock()
		cli := &fakeClient{
			snapshotFn: func(_ int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{}, errcode.New(errcode.ErrForgeAuth, "401")
			},
		}
		_, err := pr.Watch(context.Background(), cli, pr.WatchOptions{PRNumber: 7, Clock: clk})
		testutil.AssertErrCode(t, err, errcode.ErrForgeAuth)
		if len(clk.sleeps) != 0 {
			t.Errorf("expected 0 sleeps on non-transient error, got %v", clk.sleeps)
		}
	})

	t.Run("context cancel stops sleep cleanly", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		clk := newFakeClock()
		clk.onSleep = func(_ time.Duration) error {
			cancel()
			return context.Canceled
		}
		cli := &fakeClient{
			snapshotFn: func(prNum int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{
					Pull:   openPull(prNum, sha1),
					Checks: []forge.CheckItem{{Kind: "check", Name: "c", Status: "in_progress", CorrelatedToHead: true}},
				}, nil
			},
		}
		_, err := pr.Watch(ctx, cli, pr.WatchOptions{PRNumber: 7, Clock: clk})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

func TestWatchIGEntryAndDispatchLifecycle(t *testing.T) {
	t.Run("normal non-IG empty checks passes immediately in 0ms", func(t *testing.T) {
		clk := newFakeClock()
		cli := &fakeClient{
			snapshotFn: func(prNum int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{Pull: openPull(prNum, sha1)}, nil
			},
		}
		res, err := pr.Watch(context.Background(), cli, pr.WatchOptions{PRNumber: 4, Clock: clk})
		if err != nil || res.Status != pr.StatusChecksPassed || len(clk.sleeps) != 0 || cli.resolveN != 0 {
			t.Fatalf("empty pass-through mismatch: res=%+v err=%v sleeps=%v resolveN=%d", res, err, clk.sleeps, cli.resolveN)
		}
	})

	t.Run("normal non-IG pull_request_target ExpectedSkip passes immediately", func(t *testing.T) {
		clk := newFakeClock()
		cli := &fakeClient{
			snapshotFn: func(prNum int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{
					Pull: openPull(prNum, sha1),
					Checks: []forge.CheckItem{
						{Kind: "workflow", ID: 20, RunID: 20, Attempt: 1, Event: "pull_request_target", Status: "completed", Conclusion: "success", CorrelatedToHead: true},
						{Kind: "job", ID: 201, RunID: 20, Attempt: 1, Event: "pull_request_target", Name: "cond", Status: "completed", Conclusion: "skipped", ExpectedSkip: true, CorrelatedToHead: true},
					},
				}, nil
			},
		}
		res, err := pr.Watch(context.Background(), cli, pr.WatchOptions{PRNumber: 4, Clock: clk})
		if err != nil || res.Status != pr.StatusChecksPassed || len(clk.sleeps) != 0 {
			t.Fatalf("non-IG ExpectedSkip mismatch: res=%+v err=%v sleeps=%v", res, err, clk.sleeps)
		}
	})

	t.Run("IG entry waits while AwaitingIGDownstream then evaluates true downstream strictly", func(t *testing.T) {
		for _, finalConcl := range []string{"success", "failure", "skipped"} {
			t.Run("downstream_"+finalConcl, func(t *testing.T) {
				clk := newFakeClock()
				poll := 0
				cli := &fakeClient{
					snapshotFn: func(prNum int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
						poll++
						entryChecks := []forge.CheckItem{
							{Kind: "workflow", ID: 50, RunID: 50, Attempt: 1, Name: "open-pr.yml", Event: "workflow_dispatch", Status: "completed", Conclusion: "success", CorrelatedToHead: true},
							{Kind: "workflow", ID: 100, RunID: 100, Attempt: 1, Name: "ig-checks", Event: "pull_request_target", Status: "completed", Conclusion: "success", CorrelatedToHead: true},
							{Kind: "job", ID: 1001, RunID: 100, Attempt: 1, Name: "ig-entry", Event: "pull_request_target", Status: "completed", Conclusion: "success", CorrelatedToHead: true},
							{Kind: "job", ID: 1002, RunID: 100, Attempt: 1, Name: "test", Event: "pull_request_target", Status: "completed", Conclusion: "skipped", ExpectedSkip: true, CorrelatedToHead: true},
						}
						switch poll {
						case 1:
							return forge.PRSnapshot{Pull: openPull(prNum, sha1), Checks: entryChecks, AwaitingIGDownstream: true}, nil
						case 2:
							return forge.PRSnapshot{
								Pull: openPull(prNum, sha1),
								Checks: append(entryChecks,
									forge.CheckItem{Kind: "workflow", ID: 200, RunID: 200, Attempt: 1, Name: "ig-checks", Event: "workflow_dispatch", Status: "in_progress", CorrelatedToHead: true},
								),
								AwaitingIGDownstream: false,
							}, nil
						default:
							wfConcl := "success"
							if finalConcl == "failure" {
								wfConcl = "failure"
							}
							return forge.PRSnapshot{
								Pull: openPull(prNum, sha1),
								Checks: append(entryChecks,
									forge.CheckItem{Kind: "workflow", ID: 200, RunID: 200, Attempt: 1, Name: "ig-checks", Event: "workflow_dispatch", Status: "completed", Conclusion: wfConcl, CorrelatedToHead: true},
									forge.CheckItem{Kind: "job", ID: 2001, RunID: 200, Attempt: 1, Name: "test", Event: "workflow_dispatch", Status: "completed", Conclusion: finalConcl, ExpectedSkip: false, CorrelatedToHead: true},
								),
								AwaitingIGDownstream: false,
							}, nil
						}
					},
				}

				res, err := pr.Watch(context.Background(), cli, pr.WatchOptions{PRNumber: 4, Clock: clk})
				if err != nil {
					t.Fatalf("Watch err: %v", err)
				}
				wantStatus := pr.StatusCIFailed
				if finalConcl == "success" {
					wantStatus = pr.StatusChecksPassed
				}
				if res.Status != wantStatus {
					t.Fatalf("status = %q, want %q (res=%+v)", res.Status, wantStatus, res)
				}
				wantSleeps := []time.Duration{15 * time.Second, 30 * time.Second}
				if !reflect.DeepEqual(clk.sleeps, wantSleeps) {
					t.Errorf("sleeps = %v, want %v", clk.sleeps, wantSleeps)
				}
			})
		}
	})

	t.Run("failed origin-run still short-circuits ci_failed even when AwaitingIGDownstream", func(t *testing.T) {
		clk := newFakeClock()
		cli := &fakeClient{
			snapshotFn: func(prNum int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{
					Pull: openPull(prNum, sha1),
					Checks: []forge.CheckItem{
						{Kind: "workflow", ID: 50, RunID: 50, Attempt: 1, Name: "open-pr", Status: "completed", Conclusion: "failure", CorrelatedToHead: true},
					},
					AwaitingIGDownstream: true,
				}, nil
			},
		}
		res, err := pr.Watch(context.Background(), cli, pr.WatchOptions{PRNumber: 4, Clock: clk})
		if err != nil || res.Status != pr.StatusCIFailed || len(clk.sleeps) != 0 {
			t.Fatalf("expected immediate ci_failed, got res=%+v err=%v sleeps=%v", res, err, clk.sleeps)
		}
	})
}

func TestWatchZeroJobWorkflowRun(t *testing.T) {
	t.Run("0-job queued workflow waits until timeout (never false green)", func(t *testing.T) {
		clk := newFakeClock()
		cli := &fakeClient{
			snapshotFn: func(prNum int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{
					Pull: openPull(prNum, sha1),
					Checks: []forge.CheckItem{
						{Kind: "workflow", ID: 10, RunID: 10, Attempt: 1, Name: "CI", Status: "queued", CorrelatedToHead: true},
					},
				}, nil
			},
		}
		res, err := pr.Watch(context.Background(), cli, pr.WatchOptions{PRNumber: 4, Timeout: 15 * time.Second, Clock: clk})
		if err != nil || res.Status != pr.StatusTimeout {
			t.Fatalf("got (%+v, %v), want timeout", res, err)
		}
	})

	t.Run("0-job startup_failure returns ci_failed immediately", func(t *testing.T) {
		clk := newFakeClock()
		cli := &fakeClient{
			snapshotFn: func(prNum int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{
					Pull: openPull(prNum, sha1),
					Checks: []forge.CheckItem{
						{Kind: "workflow", ID: 11, RunID: 11, Attempt: 1, Name: "BadYAML", Status: "completed", Conclusion: "startup_failure", CorrelatedToHead: true},
					},
				}, nil
			},
		}
		res, err := pr.Watch(context.Background(), cli, pr.WatchOptions{PRNumber: 4, Clock: clk})
		if err != nil || res.Status != pr.StatusCIFailed || len(res.Failures) != 1 {
			t.Fatalf("got (%+v, %v), want ci_failed with 1 failure", res, err)
		}
	})

	t.Run("--require-checks waits when checks empty", func(t *testing.T) {
		clk := newFakeClock()
		cli := &fakeClient{
			snapshotFn: func(prNum int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{Pull: openPull(prNum, sha1)}, nil
			},
		}
		res, err := pr.Watch(context.Background(), cli, pr.WatchOptions{PRNumber: 4, Timeout: 15 * time.Second, RequireChecks: true, Clock: clk})
		if err != nil || res.Status != pr.StatusTimeout {
			t.Fatalf("got (%+v, %v), want timeout", res, err)
		}
	})
}

func TestWatchRejectsStaleHeadGreenAndFollowsRework(t *testing.T) {
	t.Run("filters out uncorrelated stale-head success check", func(t *testing.T) {
		clk := newFakeClock()
		cli := &fakeClient{
			snapshotFn: func(prNum int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{
					Pull: openPull(prNum, sha2),
					Checks: []forge.CheckItem{
						{Kind: "workflow", ID: 1, RunID: 1, Attempt: 1, Name: "old", Status: "completed", Conclusion: "success", HeadSHA: sha1, CorrelatedToHead: false},
						{Kind: "workflow", ID: 2, RunID: 2, Attempt: 1, Name: "new", Status: "completed", Conclusion: "failure", HeadSHA: sha2, CorrelatedToHead: true},
					},
				}, nil
			},
		}
		res, err := pr.Watch(context.Background(), cli, pr.WatchOptions{PRNumber: 4, Clock: clk})
		if err != nil || res.Status != pr.StatusCIFailed || len(res.Checks) != 1 {
			t.Fatalf("got (%+v, %v), want ci_failed with 1 correlated check", res, err)
		}
	})

	t.Run("H1 locked --head returns head_changed both on poll and on Rule #9 recheck even if merged", func(t *testing.T) {
		clk := newFakeClock()
		cli := &fakeClient{
			snapshotFn: func(prNum int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{
					Pull:   openPull(prNum, sha1),
					Checks: []forge.CheckItem{{Kind: "check", Name: "ok", Status: "completed", Conclusion: "success", CorrelatedToHead: true}},
				}, nil
			},
			resolveFn: func(_ string, num int) (forge.PullRequest, error) {
				p := openPull(num, sha2)
				p.State = "closed"
				p.Merged = true
				p.MergeCommitSHA = mSHA
				return p, nil
			},
		}
		res, err := pr.Watch(context.Background(), cli, pr.WatchOptions{PRNumber: 4, ExpectedHead: sha1, Clock: clk})
		if err != nil || res.Status != pr.StatusHeadChanged || res.HeadSHA != sha2 {
			t.Fatalf("H1 recheck mismatch: got (%+v, %v), want head_changed with sha2", res, err)
		}

		// Direct poll mismatch
		cli2 := &fakeClient{
			snapshotFn: func(prNum int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{Pull: openPull(prNum, sha2)}, nil
			},
		}
		res2, err := pr.Watch(context.Background(), cli2, pr.WatchOptions{PRNumber: 4, ExpectedHead: sha1, Clock: clk})
		if err != nil || res2.Status != pr.StatusHeadChanged {
			t.Fatalf("direct head_changed mismatch: got (%+v, %v)", res2, err)
		}
	})

	t.Run("unlocked rework H1->H2 mid-poll and on Rule #9 recheck resets cache and follows new head", func(t *testing.T) {
		clk := newFakeClock()
		poll := 0
		cli := &fakeClient{
			snapshotFn: func(prNum int, opts forge.SnapshotOptions) (forge.PRSnapshot, error) {
				poll++
				switch poll {
				case 1:
					// H1 with run 10 attempt 2 in_progress
					return forge.PRSnapshot{
						Pull: openPull(prNum, sha1),
						Checks: []forge.CheckItem{
							{Kind: "workflow", ID: 10, RunID: 10, Attempt: 2, Name: "CI", Status: "in_progress", CorrelatedToHead: true},
						},
					}, nil
				case 2:
					// H1 passes, will trigger Rule #9 ResolvePR recheck returning sha2!
					return forge.PRSnapshot{
						Pull: openPull(prNum, sha1),
						Checks: []forge.CheckItem{
							{Kind: "workflow", ID: 10, RunID: 10, Attempt: 2, Name: "CI", Status: "completed", Conclusion: "success", CorrelatedToHead: true},
						},
					}, nil
				default:
					// Now on H2: knownRunIDs must have been reset!
					if len(opts.KnownRunIDs) != 0 {
						t.Errorf("expected KnownRunIDs reset after H1->H2 rework, got %v", opts.KnownRunIDs)
					}
					return forge.PRSnapshot{
						Pull: openPull(prNum, sha2),
						Checks: []forge.CheckItem{
							{Kind: "workflow", ID: 20, RunID: 20, Attempt: 1, Name: "CI", Status: "completed", Conclusion: "success", CorrelatedToHead: true},
						},
					}, nil
				}
			},
			resolveFn: func(_ string, num int) (forge.PullRequest, error) {
				return openPull(num, sha2), nil
			},
		}
		res, err := pr.Watch(context.Background(), cli, pr.WatchOptions{PRNumber: 4, Clock: clk})
		if err != nil || res.Status != pr.StatusChecksPassed || res.HeadSHA != sha2 {
			t.Fatalf("rework follow mismatch: res=%+v err=%v", res, err)
		}
		// Only 1 sleep (between poll 1 and poll 2); Rule #9 recheck H1->H2 re-evaluates without extra sleep!
		if len(clk.sleeps) != 1 || clk.sleeps[0] != 15*time.Second {
			t.Errorf("expected 1 sleep [15s], got %v", clk.sleeps)
		}
	})
}

func TestWatchStaleAttemptAndInProgressRerun(t *testing.T) {
	t.Run("stale attempt retries and succeeds when replica catches up", func(t *testing.T) {
		clk := newFakeClock()
		poll := 0
		cli := &fakeClient{
			snapshotFn: func(prNum int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				poll++
				att := 1
				if poll >= 2 {
					att = 2
				}
				return forge.PRSnapshot{
					Pull: openPull(prNum, sha1),
					Checks: []forge.CheckItem{
						{Kind: "workflow", ID: 42, RunID: 42, Attempt: att, Name: "CI", Status: "completed", Conclusion: "success", CorrelatedToHead: true},
					},
				}, nil
			},
		}
		res, err := pr.Watch(context.Background(), cli, pr.WatchOptions{
			PRNumber:  4,
			KnownRuns: []pr.KnownRun{{RunID: 42, Attempt: 2}},
			Clock:     clk,
		})
		if err != nil || res.Status != pr.StatusChecksPassed {
			t.Fatalf("got (%+v, %v), want checks_passed", res, err)
		}
		if len(clk.sleeps) != 1 || clk.sleeps[0] != 15*time.Second {
			t.Errorf("sleeps = %v, want [15s]", clk.sleeps)
		}
	})

	t.Run("3 consecutive stale attempts return ERR_FORGE_RESPONSE", func(t *testing.T) {
		clk := newFakeClock()
		cli := &fakeClient{
			snapshotFn: func(prNum int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{
					Pull: openPull(prNum, sha1),
					Checks: []forge.CheckItem{
						{Kind: "workflow", ID: 42, RunID: 42, Attempt: 1, Name: "CI", Status: "completed", Conclusion: "success", CorrelatedToHead: true},
					},
				}, nil
			},
		}
		_, err := pr.Watch(context.Background(), cli, pr.WatchOptions{
			PRNumber:  4,
			KnownRuns: []pr.KnownRun{{RunID: 42, Attempt: 2}},
			Clock:     clk,
		})
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
		want := []time.Duration{15 * time.Second, 30 * time.Second}
		if !reflect.DeepEqual(clk.sleeps, want) {
			t.Errorf("sleeps = %v, want %v", clk.sleeps, want)
		}
	})
}

func TestWatchCommentsUpdatedHandoffAndResume(t *testing.T) {
	clk := newFakeClock()
	c1 := forge.Comment{Kind: "issue", ID: 1, Body: "please add test", Version: "issue:1:2026-12-25T00:01:00Z:0123456789abcdef"}
	cli := &fakeClient{
		snapshotFn: func(prNum int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
			return forge.PRSnapshot{
				Pull: openPull(prNum, sha1),
				Checks: []forge.CheckItem{
					{Kind: "workflow", ID: 88, RunID: 88, Attempt: 2, Name: "CI", Status: "completed", Conclusion: "success", CorrelatedToHead: true},
				},
				Comments: []forge.Comment{c1},
			}, nil
		},
	}

	res1, err := pr.Watch(context.Background(), cli, pr.WatchOptions{
		PRNumber: 4,
		Timeout:  100 * time.Second,
		Clock:    clk,
	})
	if err != nil {
		t.Fatalf("Watch step 1 err: %v", err)
	}
	if res1.Status != pr.StatusCommentsUpdated || len(res1.NewComments) != 1 || len(res1.CommentCursor) != 1 || res1.RemainingTimeoutSec != 100 {
		t.Fatalf("unexpected handoff res1: %+v", res1)
	}
	if !reflect.DeepEqual(res1.KnownRuns, []string{"88:2"}) {
		t.Errorf("KnownRuns = %v, want [88:2]", res1.KnownRuns)
	}

	// Resume with seen comment cursor -> proceeds immediately to checks_passed.
	res2, err := pr.Watch(context.Background(), cli, pr.WatchOptions{
		PRNumber:     4,
		SeenComments: res1.CommentCursor,
		KnownRuns:    []pr.KnownRun{{RunID: 88, Attempt: 2}},
		Timeout:      time.Duration(res1.RemainingTimeoutSec) * time.Second,
		Clock:        clk,
	})
	if err != nil || res2.Status != pr.StatusChecksPassed {
		t.Fatalf("resume failed: res2=%+v err=%v", res2, err)
	}
}

func TestWatchPriorityRulesAndOutcomes(t *testing.T) {
	t.Run("merged and closed_without_merge", func(t *testing.T) {
		clk := newFakeClock()
		cliMerged := &fakeClient{snapshotFn: func(n int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
			p := openPull(n, sha1)
			p.State = "closed"
			p.Merged = true
			p.MergeCommitSHA = mSHA
			return forge.PRSnapshot{Pull: p}, nil
		}}
		res, err := pr.Watch(context.Background(), cliMerged, pr.WatchOptions{PRNumber: 4, Clock: clk})
		if err != nil || res.Status != pr.StatusMerged || !res.Merged || res.MergeCommitSHA != mSHA {
			t.Fatalf("merged mismatch: %+v %v", res, err)
		}

		cliClosed := &fakeClient{snapshotFn: func(n int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
			p := openPull(n, sha1)
			p.State = "closed"
			return forge.PRSnapshot{Pull: p}, nil
		}}
		res, err = pr.Watch(context.Background(), cliClosed, pr.WatchOptions{PRNumber: 4, Clock: clk})
		if err != nil || res.Status != pr.StatusClosedWithoutMerge {
			t.Fatalf("closed mismatch: %+v %v", res, err)
		}
	})

	t.Run("allow-skipped, changes_requested, merge_conflict vs unknown, wait-merge, branch resolve", func(t *testing.T) {
		clk := newFakeClock()
		cli := &fakeClient{
			resolveFn: func(branch string, num int) (forge.PullRequest, error) {
				if num == 0 && branch == "feat/auto" {
					return openPull(9, sha1), nil
				}
				return openPull(num, sha1), nil
			},
			snapshotFn: func(n int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				p := openPull(n, sha1)
				p.Mergeability = "unknown" // H3: must NOT report merge_conflict
				return forge.PRSnapshot{
					Pull: p,
					Checks: []forge.CheckItem{
						{Kind: "check", Name: "opt", Status: "completed", Conclusion: "neutral", CorrelatedToHead: true},
					},
				}, nil
			},
		}
		res, err := pr.Watch(context.Background(), cli, pr.WatchOptions{Branch: "feat/auto", AllowSkipped: true, Clock: clk})
		if err != nil || res.Status != pr.StatusChecksPassed || res.PRNumber != 9 {
			t.Fatalf("allow-skipped + unknown mergeability + branch resolve failed: %+v %v", res, err)
		}

		// changes_requested
		cliCR := &fakeClient{snapshotFn: func(n int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
			return forge.PRSnapshot{
				Pull:    openPull(n, sha1),
				Reviews: []forge.Review{{Author: "alice", State: "CHANGES_REQUESTED"}},
			}, nil
		}}
		res, err = pr.Watch(context.Background(), cliCR, pr.WatchOptions{PRNumber: 4, Clock: clk})
		if err != nil || res.Status != pr.StatusChangesRequested {
			t.Fatalf("changes_requested mismatch: %+v %v", res, err)
		}

		// merge_conflict
		cliConf := &fakeClient{snapshotFn: func(n int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
			p := openPull(n, sha1)
			p.Mergeability = "conflicting"
			return forge.PRSnapshot{Pull: p}, nil
		}}
		res, err = pr.Watch(context.Background(), cliConf, pr.WatchOptions{PRNumber: 4, Clock: clk})
		if err != nil || res.Status != pr.StatusMergeConflict {
			t.Fatalf("merge_conflict mismatch: %+v %v", res, err)
		}

		// --wait-merge waits until merged
		clkWM := newFakeClock()
		step := 0
		cliWM := &fakeClient{snapshotFn: func(n int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
			step++
			p := openPull(n, sha1)
			if step >= 2 {
				p.State = "closed"
				p.Merged = true
				p.MergeCommitSHA = mSHA
			}
			return forge.PRSnapshot{Pull: p}, nil
		}}
		res, err = pr.Watch(context.Background(), cliWM, pr.WatchOptions{PRNumber: 4, WaitMerge: true, Clock: clkWM})
		if err != nil || res.Status != pr.StatusMerged || len(clkWM.sleeps) != 1 {
			t.Fatalf("wait-merge mismatch: %+v %v sleeps=%v", res, err, clkWM.sleeps)
		}

		// Rule #9 recheck sees merged / closed / retry / error
		cliR9M := &fakeClient{
			snapshotFn: func(n int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{
					Pull:   openPull(n, sha1),
					Checks: []forge.CheckItem{{Kind: "check", Name: "ok", Status: "completed", Conclusion: "success", CorrelatedToHead: true}},
				}, nil
			},
			resolveFn: func(_ string, n int) (forge.PullRequest, error) {
				p := openPull(n, sha1)
				p.State = "closed"
				p.Merged = true
				p.MergeCommitSHA = mSHA
				return p, nil
			},
		}
		res, err = pr.Watch(context.Background(), cliR9M, pr.WatchOptions{PRNumber: 4, Clock: newFakeClock()})
		if err != nil || res.Status != pr.StatusMerged {
			t.Fatalf("Rule #9 merged mismatch: %+v %v", res, err)
		}

		// Rule #9 recheck sees closed without merge after 1 transient retry.
		r9Calls := 0
		cliR9Closed := &fakeClient{
			snapshotFn: func(n int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{
					Pull:   openPull(n, sha1),
					Checks: []forge.CheckItem{{Kind: "check", Name: "ok", Status: "completed", Conclusion: "success", CorrelatedToHead: true}},
				}, nil
			},
			resolveFn: func(_ string, n int) (forge.PullRequest, error) {
				r9Calls++
				if r9Calls == 1 {
					return forge.PullRequest{}, forge.MarkTransient(errcode.New(errcode.ErrForgeUnavailable, "503"))
				}
				p := openPull(n, sha1)
				p.State = "closed"
				return p, nil
			},
		}
		res, err = pr.Watch(context.Background(), cliR9Closed, pr.WatchOptions{PRNumber: 4, Clock: newFakeClock()})
		if err != nil || res.Status != pr.StatusClosedWithoutMerge {
			t.Fatalf("Rule #9 closed mismatch: %+v %v", res, err)
		}

		// Rule #9 non-transient error returns error.
		cliR9Err := &fakeClient{
			snapshotFn: func(n int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{
					Pull:   openPull(n, sha1),
					Checks: []forge.CheckItem{{Kind: "check", Name: "ok", Status: "completed", Conclusion: "success", CorrelatedToHead: true}},
				}, nil
			},
			resolveFn: func(_ string, _ int) (forge.PullRequest, error) {
				return forge.PullRequest{}, errcode.New(errcode.ErrForgeAuth, "401")
			},
		}
		_, err = pr.Watch(context.Background(), cliR9Err, pr.WatchOptions{PRNumber: 4, Clock: newFakeClock()})
		testutil.AssertErrCode(t, err, errcode.ErrForgeAuth)
	})

	t.Run("defensive guards, branch transient retry, mid-poll rework, deadline exhaustion, and RealClock zero sleep", func(t *testing.T) {
		// nil client & missing pr/branch
		_, err := pr.Watch(context.Background(), nil, pr.WatchOptions{PRNumber: 1, Clock: newFakeClock()})
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
		_, err = pr.Watch(context.Background(), &fakeClient{}, pr.WatchOptions{Clock: newFakeClock()})
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

		// Branch resolve retries transient 503 then succeeds; non-transient fails immediately.
		bCalls := 0
		cliB := &fakeClient{
			resolveFn: func(branch string, num int) (forge.PullRequest, error) {
				bCalls++
				if num == 0 && bCalls == 1 {
					return forge.PullRequest{}, forge.MarkTransient(errcode.New(errcode.ErrForgeUnavailable, "503"))
				}
				return openPull(12, sha1), nil
			},
			snapshotFn: func(n int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{Pull: openPull(n, sha1)}, nil
			},
		}
		res, err := pr.Watch(context.Background(), cliB, pr.WatchOptions{Branch: "feat/retry", Clock: newFakeClock()})
		if err != nil || res.PRNumber != 12 {
			t.Fatalf("branch retry failed: %+v %v", res, err)
		}
		cliBFail := &fakeClient{
			resolveFn: func(string, int) (forge.PullRequest, error) {
				return forge.PullRequest{}, errcode.New(errcode.ErrForgeNotFound, "404")
			},
		}
		_, err = pr.Watch(context.Background(), cliBFail, pr.WatchOptions{Branch: "feat/missing", Clock: newFakeClock()})
		testutil.AssertErrCode(t, err, errcode.ErrForgeNotFound)

		// Mid-poll unlocked head advance (activeHead != "" && pull.HeadSHA != activeHead)
		midPoll := 0
		cliMid := &fakeClient{
			snapshotFn: func(n int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				midPoll++
				if midPoll == 1 {
					return forge.PRSnapshot{
						Pull:   openPull(n, sha1),
						Checks: []forge.CheckItem{{Kind: "workflow", ID: 1, RunID: 1, Attempt: 1, Status: "in_progress", CorrelatedToHead: true}},
					}, nil
				}
				return forge.PRSnapshot{Pull: openPull(n, sha2)}, nil
			},
		}
		res, err = pr.Watch(context.Background(), cliMid, pr.WatchOptions{PRNumber: 4, Clock: newFakeClock()})
		if err != nil || res.Status != pr.StatusChecksPassed || res.HeadSHA != sha2 {
			t.Fatalf("mid-poll rework failed: %+v %v", res, err)
		}

		// Stale attempt hitting deadline -> timeout
		clkStaleTO := newFakeClock()
		cliStale := &fakeClient{
			snapshotFn: func(n int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{
					Pull:   openPull(n, sha1),
					Checks: []forge.CheckItem{{Kind: "workflow", ID: 42, RunID: 42, Attempt: 1, Status: "completed", Conclusion: "success", CorrelatedToHead: true}},
				}, nil
			},
		}
		res, err = pr.Watch(context.Background(), cliStale, pr.WatchOptions{
			PRNumber:  4,
			KnownRuns: []pr.KnownRun{{RunID: 42, Attempt: 2}, {RunID: 42, Attempt: 1}, {RunID: 0, Attempt: 1}},
			Timeout:   10 * time.Second,
			Clock:     clkStaleTO,
		})
		if err != nil || res.Status != pr.StatusTimeout {
			t.Fatalf("stale deadline timeout mismatch: %+v %v", res, err)
		}

		// Transient error hitting deadline -> returns ERR_FORGE_UNAVAILABLE
		clkTransTO := newFakeClock()
		cliTrans := &fakeClient{
			snapshotFn: func(int, forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{}, forge.MarkTransient(errcode.New(errcode.ErrForgeUnavailable, "503"))
			},
		}
		_, err = pr.Watch(context.Background(), cliTrans, pr.WatchOptions{PRNumber: 4, Timeout: 10 * time.Second, Clock: clkTransTO})
		testutil.AssertErrCode(t, err, errcode.ErrForgeUnavailable)

		// RealClock Now() & zero-duration Sleep (0 real wait)
		rc := pr.RealClock{}
		if rc.Now().IsZero() {
			t.Fatal("RealClock.Now() returned zero")
		}
		if err := rc.Sleep(context.Background(), 0); err != nil {
			t.Fatalf("RealClock.Sleep(0) err: %v", err)
		}
		cctx, cancel := context.WithCancel(context.Background())
		cancel()
		if !errors.Is(rc.Sleep(cctx, time.Minute), context.Canceled) {
			t.Fatal("RealClock.Sleep canceled ctx should return context.Canceled")
		}
	})

	t.Run("prunes unobserved stale KnownRuns on poll 1 while keeping current-head and origin runs", func(t *testing.T) {
		clk := newFakeClock()
		var seenKnownOpts [][]int64
		poll := 0
		cli := &fakeClient{
			snapshotFn: func(n int, opts forge.SnapshotOptions) (forge.PRSnapshot, error) {
				poll++
				seenKnownOpts = append(seenKnownOpts, append([]int64(nil), opts.KnownRunIDs...))
				st, concl := "in_progress", ""
				if poll >= 2 {
					st, concl = "completed", "success"
				}
				return forge.PRSnapshot{
					Pull: openPull(n, sha1),
					Checks: []forge.CheckItem{
						{Kind: "workflow", ID: 50, RunID: 50, Attempt: 1, Name: "OpenPR", Status: "completed", Conclusion: "success", CorrelatedToHead: true},
						{Kind: "workflow", ID: 200, RunID: 200, Attempt: 1, Name: "CI", Status: st, Conclusion: concl, HeadSHA: sha1, CorrelatedToHead: true},
						{Kind: "commit_status", ID: 9, Name: "external/status", Status: "completed", Conclusion: "success", HeadSHA: sha1, CorrelatedToHead: true},
					},
				}, nil
			},
		}
		res, err := pr.Watch(context.Background(), cli, pr.WatchOptions{
			PRNumber:     4,
			OriginRunIDs: []int64{50},
			KnownRuns:    []pr.KnownRun{{RunID: 100, Attempt: 3}, {RunID: 200, Attempt: 1}},
			Clock:        clk,
		})
		if err != nil || res.Status != pr.StatusChecksPassed {
			t.Fatalf("Watch err=%v res=%+v", err, res)
		}
		if len(seenKnownOpts) != 2 || !reflect.DeepEqual(seenKnownOpts[0], []int64{100, 200}) || !reflect.DeepEqual(seenKnownOpts[1], []int64{50, 200}) {
			t.Fatalf("KnownRunIDs across polls = %v, want [[100 200] [50 200]]", seenKnownOpts)
		}
		if !reflect.DeepEqual(res.KnownRuns, []string{"50:1", "200:1"}) {
			t.Fatalf("res.KnownRuns = %v, want [50:1 200:1]", res.KnownRuns)
		}
	})

	t.Run("preserves same-head stale-attempt guard while pruning unobserved old-head KnownRuns", func(t *testing.T) {
		clk := newFakeClock()
		var seenKnownOpts [][]int64
		poll := 0
		cli := &fakeClient{
			snapshotFn: func(n int, opts forge.SnapshotOptions) (forge.PRSnapshot, error) {
				poll++
				seenKnownOpts = append(seenKnownOpts, append([]int64(nil), opts.KnownRunIDs...))
				attempt := 1
				if poll >= 2 {
					attempt = 2
				}
				return forge.PRSnapshot{
					Pull: openPull(n, sha1),
					Checks: []forge.CheckItem{
						{Kind: "workflow", ID: 200, RunID: 200, Attempt: attempt, Name: "CI", Status: "completed", Conclusion: "success", HeadSHA: sha1, CorrelatedToHead: true},
					},
				}, nil
			},
		}
		res, err := pr.Watch(context.Background(), cli, pr.WatchOptions{
			PRNumber:  4,
			KnownRuns: []pr.KnownRun{{RunID: 100, Attempt: 1}, {RunID: 200, Attempt: 2}},
			Clock:     clk,
		})
		if err != nil || res.Status != pr.StatusChecksPassed || res.Polls != 2 {
			t.Fatalf("Watch err=%v res=%+v", err, res)
		}
		if !reflect.DeepEqual(clk.sleeps, []time.Duration{15 * time.Second}) {
			t.Fatalf("sleeps = %v, want [15s]", clk.sleeps)
		}
		if len(seenKnownOpts) != 2 || !reflect.DeepEqual(seenKnownOpts[0], []int64{100, 200}) || !reflect.DeepEqual(seenKnownOpts[1], []int64{200}) {
			t.Fatalf("KnownRunIDs across polls = %v, want [[100 200] [200]]", seenKnownOpts)
		}
		if !reflect.DeepEqual(res.KnownRuns, []string{"200:2"}) {
			t.Fatalf("res.KnownRuns = %v, want [200:2]", res.KnownRuns)
		}
	})
}

func TestWatchHandledReviewsContinueWaiting_182(t *testing.T) {
	greenChecks := func(head string) []forge.CheckItem {
		return []forge.CheckItem{
			{Kind: "check", ID: 1, Name: "CI", Status: "completed", Conclusion: "success", HeadSHA: head, CorrelatedToHead: true},
		}
	}

	t.Run("old changes_requested yields comment cursor then active_review_ids then waits until timeout", func(t *testing.T) {
		clk := newFakeClock()
		cli := &fakeClient{
			snapshotFn: func(n int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{
					Pull:    openPull(n, sha2),
					Checks:  greenChecks(sha2),
					Reviews: []forge.Review{{ID: 99, Author: "alice", State: "CHANGES_REQUESTED"}},
					Comments: []forge.Comment{
						{Version: "review:99:2026-12-28T00:00:00Z:abcd", Author: "alice", Body: "please fix nil check"},
					},
				}, nil
			},
		}

		// 1) First call surfaces new comment and exposes active_review_ids: [99].
		res1, err := pr.Watch(context.Background(), cli, pr.WatchOptions{
			PRNumber: 12, ExpectedHead: sha2, Timeout: 30 * time.Second, InitialDelay: 10 * time.Second, Clock: clk,
		})
		if err != nil || res1.Status != pr.StatusCommentsUpdated || !reflect.DeepEqual(res1.ActiveReviewIDs, []int64{99}) {
			t.Fatalf("step 1 got (%+v, %v)", res1, err)
		}

		// 2) Second call passes SeenComments -> hits Rule #6 changes_requested with active_review_ids: [99].
		res2, err := pr.Watch(context.Background(), cli, pr.WatchOptions{
			PRNumber: 12, ExpectedHead: sha2, SeenComments: res1.CommentCursor, Timeout: 30 * time.Second, InitialDelay: 10 * time.Second, Clock: clk,
		})
		if err != nil || res2.Status != pr.StatusChangesRequested || !reflect.DeepEqual(res2.ActiveReviewIDs, []int64{99}) {
			t.Fatalf("step 2 got (%+v, %v)", res2, err)
		}

		// 3) Third call passes HandledReviews: [99] (without WaitMerge) -> suppresses duplicate handoff
		//    yet MUST keep waiting (never checks_passed early) until timeout, preserving active_review_ids.
		res3, err := pr.Watch(context.Background(), cli, pr.WatchOptions{
			PRNumber: 12, ExpectedHead: sha2, SeenComments: res1.CommentCursor, HandledReviews: []int64{99},
			Timeout: 25 * time.Second, InitialDelay: 10 * time.Second, Clock: clk,
		})
		if err != nil || res3.Status != pr.StatusTimeout || res3.Polls < 2 || !reflect.DeepEqual(res3.ActiveReviewIDs, []int64{99}) {
			t.Fatalf("step 3 got (%+v, %v), want timeout waiting for re-review", res3, err)
		}
		if len(clk.sleeps) == 0 {
			t.Fatalf("step 3 must sleep and wait for re-review rather than returning immediately")
		}
	})

	t.Run("handled review still responds to new review, comment, ci_failed, conflict, merged, closed, and final approve", func(t *testing.T) {
		cases := []struct {
			name        string
			poll2       func(n int) forge.PRSnapshot
			wantStatus  pr.WatchStatus
			wantReviews []int64
		}{
			{
				name: "new changes_requested id",
				poll2: func(n int) forge.PRSnapshot {
					return forge.PRSnapshot{
						Pull:    openPull(n, sha2),
						Checks:  greenChecks(sha2),
						Reviews: []forge.Review{{ID: 120, Author: "alice", State: "CHANGES_REQUESTED"}},
					}
				},
				wantStatus:  pr.StatusChangesRequested,
				wantReviews: []int64{120},
			},
			{
				name: "new comment",
				poll2: func(n int) forge.PRSnapshot {
					return forge.PRSnapshot{
						Pull:     openPull(n, sha2),
						Checks:   greenChecks(sha2),
						Reviews:  []forge.Review{{ID: 99, Author: "alice", State: "CHANGES_REQUESTED"}},
						Comments: []forge.Comment{{Version: "issue:2:t:h", Author: "bob", Body: "new note"}},
					}
				},
				wantStatus:  pr.StatusCommentsUpdated,
				wantReviews: []int64{99},
			},
			{
				name: "ci failed",
				poll2: func(n int) forge.PRSnapshot {
					return forge.PRSnapshot{
						Pull: openPull(n, sha2),
						Checks: []forge.CheckItem{
							{Kind: "check", ID: 1, Name: "CI", Status: "completed", Conclusion: "failure", HeadSHA: sha2, CorrelatedToHead: true},
						},
						Reviews: []forge.Review{{ID: 99, Author: "alice", State: "CHANGES_REQUESTED"}},
					}
				},
				wantStatus:  pr.StatusCIFailed,
				wantReviews: []int64{99},
			},
			{
				name: "merge conflict",
				poll2: func(n int) forge.PRSnapshot {
					p := openPull(n, sha2)
					p.Mergeability = "conflicting"
					return forge.PRSnapshot{
						Pull:    p,
						Checks:  greenChecks(sha2),
						Reviews: []forge.Review{{ID: 99, Author: "alice", State: "CHANGES_REQUESTED"}},
					}
				},
				wantStatus:  pr.StatusMergeConflict,
				wantReviews: []int64{99},
			},
			{
				name: "merged",
				poll2: func(n int) forge.PRSnapshot {
					p := openPull(n, sha2)
					p.State = "closed"
					p.Merged = true
					p.MergeCommitSHA = mSHA
					return forge.PRSnapshot{
						Pull:    p,
						Checks:  greenChecks(sha2),
						Reviews: []forge.Review{{ID: 99, Author: "alice", State: "CHANGES_REQUESTED"}},
					}
				},
				wantStatus:  pr.StatusMerged,
				wantReviews: []int64{99},
			},
			{
				name: "closed without merge",
				poll2: func(n int) forge.PRSnapshot {
					p := openPull(n, sha2)
					p.State = "closed"
					return forge.PRSnapshot{
						Pull:    p,
						Checks:  greenChecks(sha2),
						Reviews: []forge.Review{{ID: 99, Author: "alice", State: "CHANGES_REQUESTED"}},
					}
				},
				wantStatus:  pr.StatusClosedWithoutMerge,
				wantReviews: []int64{99},
			},
			{
				name: "final approval passes",
				poll2: func(n int) forge.PRSnapshot {
					return forge.PRSnapshot{
						Pull:    openPull(n, sha2),
						Checks:  greenChecks(sha2),
						Reviews: []forge.Review{{ID: 130, Author: "alice", State: "APPROVED"}},
					}
				},
				wantStatus:  pr.StatusChecksPassed,
				wantReviews: nil,
			},
		}

		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				clk := newFakeClock()
				poll := 0
				cli := &fakeClient{
					resolveFn: func(_ string, num int) (forge.PullRequest, error) {
						return openPull(num, sha2), nil
					},
					snapshotFn: func(n int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
						poll++
						if poll == 1 {
							return forge.PRSnapshot{
								Pull:    openPull(n, sha2),
								Checks:  greenChecks(sha2),
								Reviews: []forge.Review{{ID: 99, Author: "alice", State: "CHANGES_REQUESTED"}},
							}, nil
						}
						return tc.poll2(n), nil
					},
				}
				res, err := pr.Watch(context.Background(), cli, pr.WatchOptions{
					PRNumber: 12, ExpectedHead: sha2, HandledReviews: []int64{99},
					Timeout: 1 * time.Minute, InitialDelay: 10 * time.Second, Clock: clk,
				})
				if err != nil || res.Status != tc.wantStatus || res.Polls != 2 || !reflect.DeepEqual(res.ActiveReviewIDs, tc.wantReviews) {
					t.Fatalf("%s got (%+v, %v), want status=%s reviews=%v", tc.name, res, err, tc.wantStatus, tc.wantReviews)
				}
			})
		}
	})

	t.Run("zero review ID can never be suppressed by handled list", func(t *testing.T) {
		clk := newFakeClock()
		cli := &fakeClient{
			snapshotFn: func(n int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{
					Pull:    openPull(n, sha1),
					Reviews: []forge.Review{{ID: 0, Author: "alice", State: "CHANGES_REQUESTED"}},
				}, nil
			},
		}
		res, err := pr.Watch(context.Background(), cli, pr.WatchOptions{
			PRNumber: 12, HandledReviews: []int64{0, 99}, Clock: clk,
		})
		if err != nil || res.Status != pr.StatusChangesRequested || res.Polls != 1 {
			t.Fatalf("ID=0 must never be suppressed: got (%+v, %v)", res, err)
		}
	})

	t.Run("unlocked head advance preserves handledReviews while resetting run cache", func(t *testing.T) {
		clk := newFakeClock()
		poll := 0
		cli := &fakeClient{
			resolveFn: func(_ string, num int) (forge.PullRequest, error) {
				return openPull(num, sha2), nil
			},
			snapshotFn: func(n int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				poll++
				if poll == 1 {
					return forge.PRSnapshot{
						Pull:    openPull(n, sha1),
						Checks:  greenChecks(sha1),
						Reviews: []forge.Review{{ID: 99, Author: "alice", State: "CHANGES_REQUESTED"}},
					}, nil
				}
				return forge.PRSnapshot{
					Pull:    openPull(n, sha2),
					Checks:  greenChecks(sha2),
					Reviews: []forge.Review{{ID: 99, Author: "alice", State: "CHANGES_REQUESTED"}},
				}, nil
			},
		}
		res, err := pr.Watch(context.Background(), cli, pr.WatchOptions{
			PRNumber: 12, HandledReviews: []int64{99}, Timeout: 25 * time.Second, InitialDelay: 10 * time.Second, Clock: clk,
		})
		if err != nil || res.Status != pr.StatusTimeout || !reflect.DeepEqual(res.ActiveReviewIDs, []int64{99}) {
			t.Fatalf("head advance lost handledReviews: got (%+v, %v)", res, err)
		}
	})

	t.Run("head_changed and stale attempt timeout must not mark unsurfaced comments as read", func(t *testing.T) {
		clk := newFakeClock()
		seenInit := []string{"issue:1:t:old"}
		curHead := sha2
		cli := &fakeClient{
			resolveFn: func(_ string, num int) (forge.PullRequest, error) {
				return openPull(num, curHead), nil
			},
			snapshotFn: func(n int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{
					Pull:   openPull(n, curHead),
					Checks: greenChecks(curHead),
					Comments: []forge.Comment{
						{Version: "issue:1:t:old", Author: "alice", Body: "old"},
						{Version: "issue:53:t:new", Author: "bob", Body: "new on head2"},
					},
				}, nil
			},
		}

		// Locked sha1, remote already on sha2 with new comment 53 -> head_changed must preserve seenInit only.
		res1, err := pr.Watch(context.Background(), cli, pr.WatchOptions{
			PRNumber: 12, ExpectedHead: sha1, SeenComments: seenInit, Timeout: 30 * time.Second, InitialDelay: 10 * time.Second, Clock: clk,
		})
		if err != nil || res1.Status != pr.StatusHeadChanged || res1.BaseRef != "v4" {
			t.Fatalf("expected head_changed with base_ref=v4, got (%+v, %v)", res1, err)
		}
		if !reflect.DeepEqual(res1.CommentCursor, seenInit) {
			t.Fatalf("head_changed leaked unsurfaced comment into cursor: got %v, want %v", res1.CommentCursor, seenInit)
		}
		// Replay on sha2 with res1.CommentCursor -> comment 53 MUST surface!
		res2, err := pr.Watch(context.Background(), cli, pr.WatchOptions{
			PRNumber: 12, ExpectedHead: res1.HeadSHA, SeenComments: res1.CommentCursor, Timeout: 30 * time.Second, InitialDelay: 10 * time.Second, Clock: clk,
		})
		if err != nil || res2.Status != pr.StatusCommentsUpdated || len(res2.NewComments) != 1 || res2.NewComments[0].Version != "issue:53:t:new" {
			t.Fatalf("replayed watch swallowed comment 53: got (%+v, %v)", res2, err)
		}

		// Stale attempt timeout before Rule #4 must also preserve SeenComments only.
		clkStale := newFakeClock()
		cliStale := &fakeClient{
			snapshotFn: func(n int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
				return forge.PRSnapshot{
					Pull: openPull(n, sha2),
					Checks: []forge.CheckItem{
						{Kind: "workflow", ID: 200, RunID: 200, Attempt: 1, Name: "CI", Status: "completed", Conclusion: "success", HeadSHA: sha2, CorrelatedToHead: true},
					},
					Comments: []forge.Comment{
						{Version: "issue:1:t:old", Author: "alice", Body: "old"},
						{Version: "issue:54:t:stale", Author: "bob", Body: "new during stale"},
					},
				}, nil
			},
		}
		resStale, err := pr.Watch(context.Background(), cliStale, pr.WatchOptions{
			PRNumber: 12, ExpectedHead: sha2, KnownRuns: []pr.KnownRun{{RunID: 200, Attempt: 2}},
			SeenComments: seenInit, Timeout: 10 * time.Second, InitialDelay: 10 * time.Second, Clock: clkStale,
		})
		if err != nil || resStale.Status != pr.StatusTimeout {
			t.Fatalf("expected stale timeout, got (%+v, %v)", resStale, err)
		}
		if !reflect.DeepEqual(resStale.CommentCursor, seenInit) {
			t.Fatalf("stale timeout leaked unsurfaced comment into cursor: got %v, want %v", resStale.CommentCursor, seenInit)
		}
	})
}
