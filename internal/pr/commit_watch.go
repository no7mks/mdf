package pr

import (
	"context"
	"fmt"
	"time"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
)

// StatusPending indicates commit-level CI is still pending or required checks have not appeared yet under NoWatch.
const StatusPending WatchStatus = "pending"

// CommitWatchOptions configures commit-scoped CI observation pinned to an exact 40-char CommitSHA.
type CommitWatchOptions struct {
	CommitSHA     string
	Timeout       time.Duration
	InitialDelay  time.Duration
	RequireChecks bool
	AllowSkipped  bool
	NoWatch       bool
	Clock         Clock
}

// CommitWatchResult captures the structured outcome of WatchCommitChecks.
type CommitWatchResult struct {
	Status              WatchStatus       `json:"status"`
	HeadSHA             string            `json:"head_sha"`
	Polls               int               `json:"polls"`
	Checks              []forge.CheckItem `json:"checks,omitempty"`
	Failures            []forge.CheckItem `json:"failures,omitempty"`
	RemainingTimeoutSec int               `json:"remaining_timeout_sec"`
}

// WatchCommitChecks polls commit-scoped CI checks strictly bound to opts.CommitSHA.
// When RequireChecks is true and no checks are reported yet, it treats empty checks as pending
// (never passing); under NoWatch it performs a single read-only query with zero Sleep calls.
func WatchCommitChecks(ctx context.Context, client forge.CommitChecksClient, opts CommitWatchOptions) (CommitWatchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if client == nil {
		return CommitWatchResult{}, errcode.New(errcode.ErrForgeUnavailable, "commit CI watch requires a non-nil CommitChecksClient")
	}
	if !forge.IsValidSHA40(opts.CommitSHA) {
		return CommitWatchResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid commit SHA %q (expected 40-char lowercase hex)", opts.CommitSHA))
	}

	clock := opts.Clock
	if clock == nil {
		clock = RealClock{}
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	initialDelay := opts.InitialDelay
	if initialDelay <= 0 {
		initialDelay = DefaultInterval
	}
	maxDelay := MaxBackoff
	if initialDelay > maxDelay {
		maxDelay = initialDelay
	}

	deadline := clock.Now().Add(timeout)
	pollDelay := initialDelay
	retryDelay := initialDelay
	transientFailures := 0
	polls := 0

	sleepCapped := func(d *time.Duration) (timedOut bool, err error) {
		now := clock.Now()
		if !now.Before(deadline) {
			return true, nil
		}
		wait := *d
		if rem := deadline.Sub(now); wait > rem {
			wait = rem
		}
		if err := clock.Sleep(ctx, wait); err != nil {
			return false, err
		}
		next := *d * 2
		if next > maxDelay {
			next = maxDelay
		}
		*d = next
		return false, nil
	}

	for {
		summary, err := client.FetchCommitChecks(ctx, opts.CommitSHA)
		if err != nil {
			if ctx.Err() != nil || opts.NoWatch || !forge.IsTransient(err) {
				return CommitWatchResult{}, err
			}
			transientFailures++
			if transientFailures >= 3 {
				return CommitWatchResult{}, err
			}
			timedOut, sleepErr := sleepCapped(&retryDelay)
			if sleepErr != nil {
				return CommitWatchResult{}, sleepErr
			}
			if timedOut {
				return CommitWatchResult{}, err
			}
			continue
		}
		transientFailures = 0
		retryDelay = initialDelay
		polls++

		if summary.HeadSHA != opts.CommitSHA {
			return CommitWatchResult{}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("commit checks response head_sha %q does not match expected %q", summary.HeadSHA, opts.CommitSHA))
		}

		checks := make([]forge.CheckItem, 0, len(summary.Checks))
		for _, c := range summary.Checks {
			if c.HeadSHA == opts.CommitSHA {
				checks = append(checks, c)
			}
		}

		remSec := remainingSeconds(deadline, clock.Now())
		failures := collectFailures(checks, opts.AllowSkipped)
		if len(failures) > 0 {
			return CommitWatchResult{
				Status:              StatusCIFailed,
				HeadSHA:             opts.CommitSHA,
				Polls:               polls,
				Checks:              checks,
				Failures:            failures,
				RemainingTimeoutSec: remSec,
			}, nil
		}

		if hasPendingCheck(checks) || (opts.RequireChecks && len(checks) == 0) {
			if opts.NoWatch {
				return CommitWatchResult{
					Status:              StatusPending,
					HeadSHA:             opts.CommitSHA,
					Polls:               polls,
					Checks:              checks,
					RemainingTimeoutSec: remSec,
				}, nil
			}
			timedOut, sleepErr := sleepCapped(&pollDelay)
			if sleepErr != nil {
				return CommitWatchResult{}, sleepErr
			}
			if timedOut {
				return CommitWatchResult{
					Status:              StatusTimeout,
					HeadSHA:             opts.CommitSHA,
					Polls:               polls,
					Checks:              checks,
					RemainingTimeoutSec: 0,
				}, nil
			}
			continue
		}

		return CommitWatchResult{
			Status:              StatusChecksPassed,
			HeadSHA:             opts.CommitSHA,
			Polls:               polls,
			Checks:              checks,
			RemainingTimeoutSec: remSec,
		}, nil
	}
}
