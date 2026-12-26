package forge

import "context"

// CommitCheckSummary aggregates commit-scoped check runs and commit statuses for an exact commit SHA.
type CommitCheckSummary struct {
	HeadSHA    string      `json:"head_sha"`
	Checks     []CheckItem `json:"checks,omitempty"`
	HasPending bool        `json:"has_pending,omitempty"`
	Failures   []CheckItem `json:"failures,omitempty"`
}

// CommitChecksClient queries commit-level remote CI status strictly bound to a 40-char commit SHA.
type CommitChecksClient interface {
	FetchCommitChecks(ctx context.Context, commitSHA string) (CommitCheckSummary, error)
}
