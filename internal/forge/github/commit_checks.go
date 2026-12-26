package github

import (
	"context"
	"fmt"
	"sort"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
)

var _ forge.CommitChecksClient = (*Client)(nil)

// FetchCommitChecks retrieves paginated check-runs and commit statuses strictly bound to commitSHA.
func (c *Client) FetchCommitChecks(ctx context.Context, commitSHA string) (forge.CommitCheckSummary, error) {
	if !forge.IsValidSHA40(commitSHA) {
		return forge.CommitCheckSummary{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid commit SHA %q (expected 40-char lowercase hex)", commitSHA))
	}

	checkRunsPath := fmt.Sprintf("%s/commits/%s/check-runs", c.repoPrefix(), commitSHA)
	checkRuns, err := paginateCountWrapped[ghCheckRun](ctx, c, checkRunsPath, nil, "check_runs")
	if err != nil {
		return forge.CommitCheckSummary{}, err
	}

	statusesPath := fmt.Sprintf("%s/commits/%s/statuses", c.repoPrefix(), commitSHA)
	statuses, err := paginateArray[ghCommitStatus](ctx, c, statusesPath, nil)
	if err != nil {
		return forge.CommitCheckSummary{}, err
	}

	checks := make([]forge.CheckItem, 0, len(checkRuns)+len(statuses))
	for _, cr := range checkRuns {
		if cr.Status == "completed" && cr.Conclusion == "" {
			return forge.CommitCheckSummary{}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("completed check-run %d (%s) missing conclusion", cr.ID, cr.Name))
		}
		checks = append(checks, forge.CheckItem{
			Kind:             "check_run",
			ID:               cr.ID,
			Name:             cr.Name,
			Status:           cr.Status,
			Conclusion:       cr.Conclusion,
			HeadSHA:          commitSHA,
			CorrelatedToHead: true,
			URL:              firstNonEmpty(cr.HTMLURL, cr.DetailsURL),
		})
	}

	statusItems, err := latestCommitStatuses(statuses, commitSHA)
	if err != nil {
		return forge.CommitCheckSummary{}, err
	}
	checks = append(checks, statusItems...)

	sort.Slice(checks, func(i, j int) bool {
		if checks[i].Kind != checks[j].Kind {
			return checks[i].Kind < checks[j].Kind
		}
		if checks[i].Name != checks[j].Name {
			return checks[i].Name < checks[j].Name
		}
		return checks[i].ID < checks[j].ID
	})

	var (
		hasPending bool
		failures   []forge.CheckItem
	)
	for _, it := range checks {
		if it.Status != "completed" {
			hasPending = true
			continue
		}
		if it.Conclusion != "success" {
			failures = append(failures, it)
		}
	}

	return forge.CommitCheckSummary{
		HeadSHA:    commitSHA,
		Checks:     checks,
		HasPending: hasPending,
		Failures:   failures,
	}, nil
}
