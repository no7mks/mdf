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
	PRNumber       int
	Branch         string
	ExpectedHead   string
	OriginRunIDs   []int64
	KnownRuns      []KnownRun
	SeenComments   []string
	HandledReviews []int64
	Partial        bool
	Timeout        time.Duration
	InitialDelay   time.Duration
	AllowSkipped   bool
	WaitMerge      bool
	RequireChecks  bool
	Clock          Clock
}

// WatchResult is the structured JSON payload emitted by mdf pr watch.
type WatchResult struct {
	Status               WatchStatus       `json:"status"`
	PRNumber             int               `json:"pr_number"`
	HeadRef              string            `json:"head_ref,omitempty"`
	BaseRef              string            `json:"base_ref,omitempty"`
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
	ActiveReviewIDs      []int64           `json:"active_review_ids,omitempty"`
	FollowupArgs         []string          `json:"followup_args,omitempty"`
	FollowupCommand      string            `json:"followup_command,omitempty"`
	ConfirmationArgs     []string          `json:"confirmation_args,omitempty"`
	ConfirmationCommand  string            `json:"confirmation_command,omitempty"`
	TargetNote           string            `json:"target_note,omitempty"`
	RemainingTimeoutSec  int               `json:"remaining_timeout_sec"`
}

type backoffTracker struct {
	clock             Clock
	deadline          time.Time
	initialDelay      time.Duration
	maxDelay          time.Duration
	retryDelay        time.Duration
	transientFailures int
}

func newBackoffTracker(clock Clock, timeout, initialDelay time.Duration) *backoffTracker {
	if clock == nil {
		clock = RealClock{}
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	if initialDelay <= 0 {
		initialDelay = DefaultInterval
	}
	maxDelay := MaxBackoff
	if initialDelay > maxDelay {
		maxDelay = initialDelay
	}
	return &backoffTracker{
		clock:        clock,
		deadline:     clock.Now().Add(timeout),
		initialDelay: initialDelay,
		maxDelay:     maxDelay,
		retryDelay:   initialDelay,
	}
}

func (b *backoffTracker) remainingSec() int {
	return remainingSeconds(b.deadline, b.clock.Now())
}

func (b *backoffTracker) resetTransient() {
	b.transientFailures = 0
	b.retryDelay = b.initialDelay
}

func (b *backoffTracker) sleepCapped(ctx context.Context, d *time.Duration) (timedOut bool, err error) {
	now := b.clock.Now()
	if !now.Before(b.deadline) {
		return true, nil
	}
	wait := *d
	if rem := b.deadline.Sub(now); wait > rem {
		wait = rem
	}
	if err := b.clock.Sleep(ctx, wait); err != nil {
		return false, err
	}
	next := *d * 2
	if next > b.maxDelay {
		next = b.maxDelay
	}
	*d = next
	return false, nil
}

func (b *backoffTracker) handleTransient(ctx context.Context, err error, allowRetry bool) (retry bool, retErr error) {
	if ctx.Err() != nil || !allowRetry || !forge.IsTransient(err) {
		return false, err
	}
	b.transientFailures++
	if b.transientFailures >= 3 {
		return false, err
	}
	timedOut, sleepErr := b.sleepCapped(ctx, &b.retryDelay)
	if sleepErr != nil {
		return false, sleepErr
	}
	if timedOut {
		return false, err
	}
	return true, nil
}

// Watch polls client with exponential backoff until a terminal state, comment handoff, or timeout.
func Watch(ctx context.Context, client forge.PRClient, opts WatchOptions) (WatchResult, error) {
	if client == nil {
		return WatchResult{}, errcode.New(errcode.ErrInternal, "pr watch requires a non-nil PRClient")
	}
	bt := newBackoffTracker(opts.Clock, opts.Timeout, opts.InitialDelay)
	pollDelay := bt.initialDelay
	staleDelay := bt.initialDelay
	staleAttempts := 0
	sleepCapped := func(d *time.Duration) (bool, error) { return bt.sleepCapped(ctx, d) }
	handleCallError := func(err error) (bool, error) { return bt.handleTransient(ctx, err, true) }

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
		bt.resetTransient()
		prNumber = resolved.Number
	}

	seenComments := make(map[string]bool, len(opts.SeenComments))
	for _, v := range opts.SeenComments {
		seenComments[v] = true
	}
	handledReviews := make(map[int64]bool, len(opts.HandledReviews))
	for _, id := range opts.HandledReviews {
		if id > 0 {
			handledReviews[id] = true
		}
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
		staleDelay = bt.initialDelay
		pollDelay = bt.initialDelay
	}

	preservedCursor := func() []string {
		if len(opts.SeenComments) == 0 {
			return nil
		}
		cp := make([]string, len(opts.SeenComments))
		copy(cp, opts.SeenComments)
		return cp
	}

	newResult := func(status WatchStatus, p forge.PullRequest, checks []forge.CheckItem, cursor []string, reviews []forge.Review, rem int) WatchResult {
		return WatchResult{
			Status:              status,
			PRNumber:            p.Number,
			HeadRef:             p.HeadRef,
			BaseRef:             p.BaseRef,
			HeadSHA:             p.HeadSHA,
			Polls:               polls,
			Checks:              checks,
			CommentCursor:       cursor,
			KnownRuns:           formatKnownRuns(maxSeenAttempt),
			ActiveReviewIDs:     activeReviewIDs(reviews),
			RemainingTimeoutSec: rem,
		}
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
		bt.resetTransient()
		polls++

		pull := snap.Pull
		remSec := bt.remainingSec()

		// Rule #1: locked --head mismatch (comments not handed off -> preserve SeenComments).
		if opts.ExpectedHead != "" && pull.HeadSHA != opts.ExpectedHead {
			res := newResult(StatusHeadChanged, pull, nil, preservedCursor(), snap.Reviews, remSec)
			res.Merged = pull.Merged
			return res, nil
		}

		// Unlocked rework: head advanced -> drop old head run/attempt cache and continue cleanly.
		if activeHead != "" && pull.HeadSHA != activeHead {
			resetHeadCache(pull.HeadSHA)
		} else {
			activeHead = pull.HeadSHA
		}

		checks := filterCurrentHeadChecks(snap.Checks, pull.HeadSHA)
		pruneUnobservedKnownRuns(checks, maxSeenAttempt, knownRunIDs)

		// Rule #2: merged (comments not handed off -> preserve SeenComments).
		if pull.Merged {
			res := newResult(StatusMerged, pull, checks, preservedCursor(), snap.Reviews, remSec)
			res.Merged = true
			res.MergeCommitSHA = pull.MergeCommitSHA
			return res, nil
		}

		// Rule #3: closed without merge (comments not handed off -> preserve SeenComments).
		if pull.State == "closed" {
			return newResult(StatusClosedWithoutMerge, pull, checks, preservedCursor(), snap.Reviews, remSec), nil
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
				return newResult(StatusTimeout, pull, checks, preservedCursor(), snap.Reviews, 0), nil
			}
			continue
		}
		staleAttempts = 0
		staleDelay = bt.initialDelay
		recordObservedRuns(checks, maxSeenAttempt, knownRunIDs)

		// Rule #4: comments_updated handoff (advances CommentCursor to current snapshot).
		newComments := unseenComments(snap.Comments, seenComments)
		if len(newComments) > 0 {
			res := newResult(StatusCommentsUpdated, pull, checks, commentCursor(snap.Comments), snap.Reviews, remSec)
			res.AwaitingIGDownstream = snap.AwaitingIGDownstream
			res.NewComments = newComments
			return res, nil
		}

		// Rule #5: completed failed check short-circuit.
		failures := collectFailures(checks, opts.AllowSkipped)
		if len(failures) > 0 {
			res := newResult(StatusCIFailed, pull, checks, commentCursor(snap.Comments), snap.Reviews, remSec)
			res.Failures = failures
			res.AwaitingIGDownstream = snap.AwaitingIGDownstream
			return res, nil
		}

		// Rule #6: active unhandled CHANGES_REQUESTED review.
		if hasUnhandledChangesRequested(snap.Reviews, handledReviews) {
			res := newResult(StatusChangesRequested, pull, checks, commentCursor(snap.Comments), snap.Reviews, remSec)
			res.AwaitingIGDownstream = snap.AwaitingIGDownstream
			return res, nil
		}

		// Rule #7: merge conflict ("unknown" does NOT trigger conflict).
		if pull.Mergeability == "conflicting" {
			res := newResult(StatusMergeConflict, pull, checks, commentCursor(snap.Comments), snap.Reviews, remSec)
			res.AwaitingIGDownstream = snap.AwaitingIGDownstream
			return res, nil
		}

		// Rule #8: pending checks, IG downstream wait, --require-checks on empty set, --wait-merge,
		// or handled CHANGES_REQUESTED still awaiting re-review (must NOT pass early).
		if hasPendingCheck(checks) || snap.AwaitingIGDownstream || (opts.RequireChecks && len(checks) == 0) || opts.WaitMerge || hasChangesRequested(snap.Reviews) {
			timedOut, sleepErr := sleepCapped(&pollDelay)
			if sleepErr != nil {
				return WatchResult{}, sleepErr
			}
			if timedOut {
				res := newResult(StatusTimeout, pull, checks, commentCursor(snap.Comments), snap.Reviews, 0)
				res.AwaitingIGDownstream = snap.AwaitingIGDownstream
				return res, nil
			}
			continue
		}

		// Rule #9: checks passed (or true empty set pass-through). Recheck PR head/merge state when checks > 0.
		if len(checks) > 0 {
			rechecked, recheckErr := resolveWithRetry(ctx, client, prNumber, handleCallError)
			if recheckErr != nil {
				return WatchResult{}, recheckErr
			}
			bt.resetTransient()

			recheckRem := bt.remainingSec()
			// H1: verify --head / concurrent advance BEFORE merged/closed/checks_passed.
			if opts.ExpectedHead != "" && rechecked.HeadSHA != opts.ExpectedHead {
				res := newResult(StatusHeadChanged, rechecked, checks, commentCursor(snap.Comments), snap.Reviews, recheckRem)
				res.Merged = rechecked.Merged
				return res, nil
			}
			if opts.ExpectedHead == "" && rechecked.HeadSHA != pull.HeadSHA {
				resetHeadCache(rechecked.HeadSHA)
				continue
			}
			if rechecked.Merged {
				res := newResult(StatusMerged, rechecked, checks, commentCursor(snap.Comments), snap.Reviews, recheckRem)
				res.Merged = true
				res.MergeCommitSHA = rechecked.MergeCommitSHA
				return res, nil
			}
			if rechecked.State == "closed" {
				return newResult(StatusClosedWithoutMerge, rechecked, checks, commentCursor(snap.Comments), snap.Reviews, recheckRem), nil
			}
		}

		return newResult(StatusChecksPassed, pull, checks, commentCursor(snap.Comments), snap.Reviews, bt.remainingSec()), nil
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

func pruneUnobservedKnownRuns(checks []forge.CheckItem, maxSeen map[int64]int, known map[int64]bool) {
	if len(known) == 0 && len(maxSeen) == 0 {
		return
	}
	observed := make(map[int64]bool, len(checks))
	for _, c := range checks {
		if c.RunID > 0 {
			observed[c.RunID] = true
		}
	}
	for id := range known {
		if !observed[id] {
			delete(known, id)
		}
	}
	for id := range maxSeen {
		if !observed[id] {
			delete(maxSeen, id)
		}
	}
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

func activeReviewIDs(reviews []forge.Review) []int64 {
	seen := make(map[int64]struct{})
	var ids []int64
	for _, r := range reviews {
		if r.State == "CHANGES_REQUESTED" && r.ID > 0 {
			if _, dup := seen[r.ID]; !dup {
				seen[r.ID] = struct{}{}
				ids = append(ids, r.ID)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func hasUnhandledChangesRequested(reviews []forge.Review, handled map[int64]bool) bool {
	for _, r := range reviews {
		if r.State == "CHANGES_REQUESTED" && (r.ID <= 0 || !handled[r.ID]) {
			return true
		}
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
