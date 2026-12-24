package pr

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
)

const (
	// DefaultTimeout is the default total budget for mdf pr watch.
	DefaultTimeout = 15 * time.Minute
	// DefaultInterval is the default initial exponential-backoff interval.
	DefaultInterval = 15 * time.Second
	// MaxBackoff is the standard upper bound of exponential polling backoff.
	MaxBackoff = 120 * time.Second
)

// WatchStatus is the deterministic terminal or pause outcome of pr.Watch.
type WatchStatus string

const (
	StatusChecksPassed       WatchStatus = "checks_passed"
	StatusMerged             WatchStatus = "merged"
	StatusClosedWithoutMerge WatchStatus = "closed_without_merge"
	StatusHeadChanged        WatchStatus = "head_changed"
	StatusCommentsUpdated    WatchStatus = "comments_updated"
	StatusCIFailed           WatchStatus = "ci_failed"
	StatusChangesRequested   WatchStatus = "changes_requested"
	StatusMergeConflict      WatchStatus = "merge_conflict"
	StatusTimeout            WatchStatus = "timeout"
)

// Clock abstracts time observation and cancellable sleeping for zero-sleep deterministic tests.
type Clock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error
}

// RealClock implements Clock backed by the standard time package.
type RealClock struct{}

// Now returns the current local time.
func (RealClock) Now() time.Time { return time.Now() }

// Sleep waits for d or returns early if ctx is canceled.
func (RealClock) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// KnownRun records a previously observed workflow run and its maximum seen attempt.
type KnownRun struct {
	RunID   int64
	Attempt int
}

// WatchOptions configures a single pr.Watch execution.
type WatchOptions struct {
	PRNumber      int
	Branch        string
	ExpectedHead  string
	OriginRunIDs  []int64
	KnownRuns     []KnownRun
	SeenComments  []string
	Timeout       time.Duration
	InitialDelay  time.Duration
	AllowSkipped  bool
	WaitMerge     bool
	RequireChecks bool
	Clock         Clock
}

// WatchResult is the structured JSON payload emitted by mdf pr watch.
type WatchResult struct {
	Status               WatchStatus       `json:"status"`
	PRNumber             int               `json:"pr_number"`
	HeadSHA              string            `json:"head_sha"`
	MergeCommitSHA       string            `json:"merge_commit_sha,omitempty"`
	Merged               bool              `json:"merged"`
	Polls                int               `json:"polls"`
	Checks               []forge.CheckItem `json:"checks,omitempty"`
	Failures             []forge.CheckItem `json:"failures,omitempty"`
	AwaitingIGDownstream bool              `json:"awaiting_ig_downstream,omitempty"`
	NewComments          []forge.Comment   `json:"new_comments,omitempty"`
	CommentCursor        []string          `json:"comment_cursor,omitempty"`
	KnownRuns            []string          `json:"known_runs,omitempty"`
	RemainingTimeoutSec  int               `json:"remaining_timeout_sec"`
}

// Watch polls client with exponential backoff until a terminal state, comment handoff, or timeout.
func Watch(ctx context.Context, client forge.PRClient, opts WatchOptions) (WatchResult, error) {
	if client == nil {
		return WatchResult{}, errcode.New(errcode.ErrInternal, "pr watch requires a non-nil PRClient")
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
	staleDelay := initialDelay
	transientFailures := 0
	staleAttempts := 0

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

	handleCallError := func(err error) (retry bool, retErr error) {
		if ctx.Err() != nil {
			return false, err
		}
		if !forge.IsTransient(err) {
			return false, err
		}
		transientFailures++
		if transientFailures >= 3 {
			return false, err
		}
		timedOut, sleepErr := sleepCapped(&retryDelay)
		if sleepErr != nil {
			return false, sleepErr
		}
		if timedOut {
			return false, err
		}
		return true, nil
	}

	// Resolve PR number by branch if not explicitly given (benefits from transient retry).
	prNumber := opts.PRNumber
	for prNumber <= 0 {
		if opts.Branch == "" {
			return WatchResult{}, errcode.New(errcode.ErrInvalidUsage, "pr watch requires --pr <num> or a local branch")
		}
		resolved, err := client.ResolvePR(ctx, opts.Branch, 0)
		if err != nil {
			retry, retErr := handleCallError(err)
			if retry {
				continue
			}
			return WatchResult{}, retErr
		}
		transientFailures = 0
		retryDelay = initialDelay
		prNumber = resolved.Number
	}

	seenComments := make(map[string]bool, len(opts.SeenComments))
	for _, v := range opts.SeenComments {
		seenComments[v] = true
	}
	maxSeenAttempt := make(map[int64]int, len(opts.KnownRuns))
	knownRunIDs := make(map[int64]bool, len(opts.KnownRuns))
	for _, kr := range opts.KnownRuns {
		if kr.RunID > 0 {
			knownRunIDs[kr.RunID] = true
			if kr.Attempt > maxSeenAttempt[kr.RunID] {
				maxSeenAttempt[kr.RunID] = kr.Attempt
			}
		}
	}

	activeHead := ""
	polls := 0

	resetHeadCache := func(newHead string) {
		activeHead = newHead
		maxSeenAttempt = make(map[int64]int)
		knownRunIDs = make(map[int64]bool)
		staleAttempts = 0
		staleDelay = initialDelay
		pollDelay = initialDelay
	}

	for {
		snap, err := client.FetchSnapshot(ctx, prNumber, forge.SnapshotOptions{
			OriginRunIDs: opts.OriginRunIDs,
			KnownRunIDs:  sortedRunIDs(knownRunIDs),
		})
		if err != nil {
			retry, retErr := handleCallError(err)
			if retry {
				continue
			}
			return WatchResult{}, retErr
		}
		transientFailures = 0
		retryDelay = initialDelay
		polls++

		pull := snap.Pull
		remSec := remainingSeconds(deadline, clock.Now())

		// Rule #1: locked --head mismatch.
		if opts.ExpectedHead != "" && pull.HeadSHA != opts.ExpectedHead {
			return WatchResult{
				Status:              StatusHeadChanged,
				PRNumber:            pull.Number,
				HeadSHA:             pull.HeadSHA,
				Merged:              pull.Merged,
				Polls:               polls,
				CommentCursor:       commentCursor(snap.Comments),
				KnownRuns:           formatKnownRuns(maxSeenAttempt),
				RemainingTimeoutSec: remSec,
			}, nil
		}

		// Unlocked rework: head advanced -> drop old head run/attempt cache and continue cleanly.
		if activeHead != "" && pull.HeadSHA != activeHead {
			resetHeadCache(pull.HeadSHA)
		} else {
			activeHead = pull.HeadSHA
		}

		checks := filterCurrentHeadChecks(snap.Checks, pull.HeadSHA)

		// Rule #2: merged.
		if pull.Merged {
			return WatchResult{
				Status:              StatusMerged,
				PRNumber:            pull.Number,
				HeadSHA:             pull.HeadSHA,
				MergeCommitSHA:      pull.MergeCommitSHA,
				Merged:              true,
				Polls:               polls,
				Checks:              checks,
				CommentCursor:       commentCursor(snap.Comments),
				KnownRuns:           formatKnownRuns(maxSeenAttempt),
				RemainingTimeoutSec: remSec,
			}, nil
		}

		// Rule #3: closed without merge.
		if pull.State == "closed" {
			return WatchResult{
				Status:              StatusClosedWithoutMerge,
				PRNumber:            pull.Number,
				HeadSHA:             pull.HeadSHA,
				Polls:               polls,
				Checks:              checks,
				CommentCursor:       commentCursor(snap.Comments),
				KnownRuns:           formatKnownRuns(maxSeenAttempt),
				RemainingTimeoutSec: remSec,
			}, nil
		}

		// Stale attempt guard (independent counter from transient network errors).
		if hasStaleAttempt(checks, maxSeenAttempt) {
			staleAttempts++
			if staleAttempts >= 3 {
				return WatchResult{}, errcode.New(errcode.ErrForgeResponse, "stale workflow run attempt persisted for 3 consecutive polls")
			}
			timedOut, sleepErr := sleepCapped(&staleDelay)
			if sleepErr != nil {
				return WatchResult{}, sleepErr
			}
			if timedOut {
				return WatchResult{
					Status:              StatusTimeout,
					PRNumber:            pull.Number,
					HeadSHA:             pull.HeadSHA,
					Polls:               polls,
					Checks:              checks,
					CommentCursor:       commentCursor(snap.Comments),
					KnownRuns:           formatKnownRuns(maxSeenAttempt),
					RemainingTimeoutSec: 0,
				}, nil
			}
			continue
		}
		staleAttempts = 0
		staleDelay = initialDelay
		recordObservedRuns(checks, maxSeenAttempt, knownRunIDs)

		// Rule #4: comments_updated handoff.
		newComments := unseenComments(snap.Comments, seenComments)
		if len(newComments) > 0 {
			return WatchResult{
				Status:               StatusCommentsUpdated,
				PRNumber:             pull.Number,
				HeadSHA:              pull.HeadSHA,
				Polls:                polls,
				Checks:               checks,
				AwaitingIGDownstream: snap.AwaitingIGDownstream,
				NewComments:          newComments,
				CommentCursor:        commentCursor(snap.Comments),
				KnownRuns:            formatKnownRuns(maxSeenAttempt),
				RemainingTimeoutSec:  remSec,
			}, nil
		}

		// Rule #5: completed failed check short-circuit.
		failures := collectFailures(checks, opts.AllowSkipped)
		if len(failures) > 0 {
			return WatchResult{
				Status:               StatusCIFailed,
				PRNumber:             pull.Number,
				HeadSHA:              pull.HeadSHA,
				Polls:                polls,
				Checks:               checks,
				Failures:             failures,
				AwaitingIGDownstream: snap.AwaitingIGDownstream,
				CommentCursor:        commentCursor(snap.Comments),
				KnownRuns:            formatKnownRuns(maxSeenAttempt),
				RemainingTimeoutSec:  remSec,
			}, nil
		}

		// Rule #6: active CHANGES_REQUESTED review.
		if hasChangesRequested(snap.Reviews) {
			return WatchResult{
				Status:               StatusChangesRequested,
				PRNumber:             pull.Number,
				HeadSHA:              pull.HeadSHA,
				Polls:                polls,
				Checks:               checks,
				AwaitingIGDownstream: snap.AwaitingIGDownstream,
				CommentCursor:        commentCursor(snap.Comments),
				KnownRuns:            formatKnownRuns(maxSeenAttempt),
				RemainingTimeoutSec:  remSec,
			}, nil
		}

		// Rule #7: merge conflict ("unknown" does NOT trigger conflict).
		if pull.Mergeability == "conflicting" {
			return WatchResult{
				Status:               StatusMergeConflict,
				PRNumber:             pull.Number,
				HeadSHA:              pull.HeadSHA,
				Polls:                polls,
				Checks:               checks,
				AwaitingIGDownstream: snap.AwaitingIGDownstream,
				CommentCursor:        commentCursor(snap.Comments),
				KnownRuns:            formatKnownRuns(maxSeenAttempt),
				RemainingTimeoutSec:  remSec,
			}, nil
		}

		// Rule #8: pending checks, IG downstream wait, --require-checks on empty set, or --wait-merge.
		if hasPendingCheck(checks) || snap.AwaitingIGDownstream || (opts.RequireChecks && len(checks) == 0) || opts.WaitMerge {
			timedOut, sleepErr := sleepCapped(&pollDelay)
			if sleepErr != nil {
				return WatchResult{}, sleepErr
			}
			if timedOut {
				return WatchResult{
					Status:               StatusTimeout,
					PRNumber:             pull.Number,
					HeadSHA:              pull.HeadSHA,
					Polls:                polls,
					Checks:               checks,
					AwaitingIGDownstream: snap.AwaitingIGDownstream,
					CommentCursor:        commentCursor(snap.Comments),
					KnownRuns:            formatKnownRuns(maxSeenAttempt),
					RemainingTimeoutSec:  0,
				}, nil
			}
			continue
		}

		// Rule #9: checks passed (or true empty set pass-through). Recheck PR head/merge state when checks > 0.
		if len(checks) > 0 {
			rechecked, recheckErr := resolveWithRetry(ctx, client, prNumber, handleCallError)
			if recheckErr != nil {
				return WatchResult{}, recheckErr
			}
			transientFailures = 0
			retryDelay = initialDelay

			// H1: verify --head / concurrent advance BEFORE merged/closed/checks_passed.
			if opts.ExpectedHead != "" && rechecked.HeadSHA != opts.ExpectedHead {
				return WatchResult{
					Status:              StatusHeadChanged,
					PRNumber:            rechecked.Number,
					HeadSHA:             rechecked.HeadSHA,
					Merged:              rechecked.Merged,
					Polls:               polls,
					Checks:              checks,
					CommentCursor:       commentCursor(snap.Comments),
					KnownRuns:           formatKnownRuns(maxSeenAttempt),
					RemainingTimeoutSec: remainingSeconds(deadline, clock.Now()),
				}, nil
			}
			if opts.ExpectedHead == "" && rechecked.HeadSHA != pull.HeadSHA {
				resetHeadCache(rechecked.HeadSHA)
				continue
			}
			if rechecked.Merged {
				return WatchResult{
					Status:              StatusMerged,
					PRNumber:            rechecked.Number,
					HeadSHA:             rechecked.HeadSHA,
					MergeCommitSHA:      rechecked.MergeCommitSHA,
					Merged:              true,
					Polls:               polls,
					Checks:              checks,
					CommentCursor:       commentCursor(snap.Comments),
					KnownRuns:           formatKnownRuns(maxSeenAttempt),
					RemainingTimeoutSec: remainingSeconds(deadline, clock.Now()),
				}, nil
			}
			if rechecked.State == "closed" {
				return WatchResult{
					Status:              StatusClosedWithoutMerge,
					PRNumber:            rechecked.Number,
					HeadSHA:             rechecked.HeadSHA,
					Polls:               polls,
					Checks:              checks,
					CommentCursor:       commentCursor(snap.Comments),
					KnownRuns:           formatKnownRuns(maxSeenAttempt),
					RemainingTimeoutSec: remainingSeconds(deadline, clock.Now()),
				}, nil
			}
		}

		return WatchResult{
			Status:              StatusChecksPassed,
			PRNumber:            pull.Number,
			HeadSHA:             pull.HeadSHA,
			Polls:               polls,
			Checks:              checks,
			CommentCursor:       commentCursor(snap.Comments),
			KnownRuns:           formatKnownRuns(maxSeenAttempt),
			RemainingTimeoutSec: remainingSeconds(deadline, clock.Now()),
		}, nil
	}
}

func resolveWithRetry(ctx context.Context, client forge.PRClient, prNumber int, handleErr func(error) (bool, error)) (forge.PullRequest, error) {
	for {
		rechecked, err := client.ResolvePR(ctx, "", prNumber)
		if err == nil {
			return rechecked, nil
		}
		retry, retErr := handleErr(err)
		if retry {
			continue
		}
		return forge.PullRequest{}, retErr
	}
}

func filterCurrentHeadChecks(checks []forge.CheckItem, headSHA string) []forge.CheckItem {
	out := make([]forge.CheckItem, 0, len(checks))
	for _, c := range checks {
		if c.CorrelatedToHead || (c.HeadSHA != "" && c.HeadSHA == headSHA) {
			out = append(out, c)
		}
	}
	return out
}

func hasStaleAttempt(checks []forge.CheckItem, maxSeen map[int64]int) bool {
	for _, c := range checks {
		if c.RunID > 0 && c.Attempt > 0 {
			if prev, ok := maxSeen[c.RunID]; ok && c.Attempt < prev {
				return true
			}
		}
	}
	return false
}

func recordObservedRuns(checks []forge.CheckItem, maxSeen map[int64]int, known map[int64]bool) {
	for _, c := range checks {
		if c.RunID > 0 {
			known[c.RunID] = true
			if c.Attempt > maxSeen[c.RunID] {
				maxSeen[c.RunID] = c.Attempt
			}
		}
	}
}

func collectFailures(checks []forge.CheckItem, allowSkipped bool) []forge.CheckItem {
	var failures []forge.CheckItem
	for _, c := range checks {
		if c.Status != "completed" || c.Conclusion == "" {
			continue
		}
		if !isPassingConclusion(c, allowSkipped) {
			failures = append(failures, c)
		}
	}
	return failures
}

func isPassingConclusion(c forge.CheckItem, allowSkipped bool) bool {
	if c.Conclusion == "success" {
		return true
	}
	if c.ExpectedSkip && c.Conclusion == "skipped" {
		return true
	}
	if allowSkipped && (c.Conclusion == "skipped" || c.Conclusion == "neutral") {
		return true
	}
	return false
}

func hasChangesRequested(reviews []forge.Review) bool {
	for _, r := range reviews {
		if r.State == "CHANGES_REQUESTED" {
			return true
		}
	}
	return false
}

func hasPendingCheck(checks []forge.CheckItem) bool {
	for _, c := range checks {
		if c.Status != "completed" {
			return true
		}
	}
	return false
}

func unseenComments(comments []forge.Comment, seen map[string]bool) []forge.Comment {
	var out []forge.Comment
	for _, c := range comments {
		if !seen[c.Version] {
			out = append(out, c)
		}
	}
	return out
}

func commentCursor(comments []forge.Comment) []string {
	if len(comments) == 0 {
		return nil
	}
	out := make([]string, len(comments))
	for i, c := range comments {
		out[i] = c.Version
	}
	return out
}

func sortedRunIDs(known map[int64]bool) []int64 {
	if len(known) == 0 {
		return nil
	}
	out := make([]int64, 0, len(known))
	for id := range known {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func formatKnownRuns(maxSeen map[int64]int) []string {
	if len(maxSeen) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(maxSeen))
	for id := range maxSeen {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = fmt.Sprintf("%d:%d", id, maxSeen[id])
	}
	return out
}

func remainingSeconds(deadline, now time.Time) int {
	rem := deadline.Sub(now)
	if rem <= 0 {
		return 0
	}
	return int(rem / time.Second)
}
