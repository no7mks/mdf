package github

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
)

const (
	defaultMaxPages = 100
	perPage         = 100
	igChecksPath    = ".github/workflows/integration-gate-checks.yml"
	igCandidatePath = ".github/workflows/integration-gate-candidate.yml"
	igVerifiedCtx   = "integration-gate/verified-merge"
)

var httpStatusRe = regexp.MustCompile(`\(HTTP ([0-9]{3})\)`)

// Client implements read-only forge.PRClient via `gh api` REST endpoints.
type Client struct {
	Repo     forge.RepoRef
	Runner   forge.ExecRunner
	WorkDir  string
	MaxPages int
}

var _ forge.PRClient = (*Client)(nil)

func (c *Client) runner() forge.ExecRunner {
	if c.Runner != nil {
		return c.Runner
	}
	return forge.OSExecRunner{}
}

func (c *Client) maxPages() int {
	if c.MaxPages > 0 {
		return c.MaxPages
	}
	return defaultMaxPages
}

func (c *Client) repoPrefix() string {
	return fmt.Sprintf("/repos/%s/%s", c.Repo.Owner, c.Repo.Name)
}

func (c *Client) apiGet(ctx context.Context, path string, query url.Values) ([]byte, error) {
	endpoint := path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	res, err := c.runner().Run(
		ctx, c.WorkDir, nil, nil, "gh",
		"api",
		"-H", "Accept: application/vnd.github+json",
		"-H", "X-GitHub-Api-Version: 2022-11-28",
		endpoint,
	)
	if err != nil {
		if _, ok := errcode.CodeOf(err); ok {
			return nil, err
		}
		return nil, errcode.Wrap(errcode.ErrForgeUnavailable, fmt.Sprintf("gh api %s", path), err)
	}
	if res.ExitCode != 0 {
		return nil, classifyGHFailure(path, res)
	}
	return res.Stdout, nil
}

func (c *Client) apiJSON(ctx context.Context, method, path string, payload any) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("marshal %s %s payload", method, path), err)
	}
	res, err := c.runner().Run(
		ctx, c.WorkDir, nil, body, "gh",
		"api",
		"--method", method,
		"-H", "Accept: application/vnd.github+json",
		"-H", "X-GitHub-Api-Version: 2022-11-28",
		"--input", "-",
		path,
	)
	if err != nil {
		if _, ok := errcode.CodeOf(err); ok {
			return nil, err
		}
		return nil, errcode.Wrap(errcode.ErrForgeUnavailable, fmt.Sprintf("gh api %s %s", method, path), err)
	}
	if res.ExitCode != 0 {
		return nil, classifyGHFailure(path, res)
	}
	return res.Stdout, nil
}

func isWorkflowScopeError(combined string) bool {
	return strings.Contains(combined, ".github/workflows") ||
		strings.Contains(combined, "workflow` scope") ||
		strings.Contains(combined, "workflow scope") ||
		(strings.Contains(combined, "workflow") && (strings.Contains(combined, "scope") || strings.Contains(combined, "permission") || strings.Contains(combined, "refusing to allow")))
}

func workflowScopeGuidance(path string) string {
	// Extract PR number if path matches .../pulls/<num>/merge.
	const marker = "/pulls/"
	if idx := strings.Index(path, marker); idx >= 0 {
		rest := path[idx+len(marker):]
		if slash := strings.IndexByte(rest, '/'); slash > 0 {
			if n, err := strconv.Atoi(rest[:slash]); err == nil && n > 0 {
				return fmt.Sprintf("run 'gh pr merge %d --merge' with workflow scope", n)
			}
		}
	}
	return "run 'gh pr merge <num> --merge' with workflow scope"
}

func classifyGHFailure(path string, res forge.ExecResult) error {
	stderr := strings.TrimSpace(string(res.Stderr))
	var apiMsg struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(res.Stdout, &apiMsg)
	combined := strings.ToLower(stderr + " " + apiMsg.Message)

	status := 0
	if m := httpStatusRe.FindStringSubmatch(stderr); len(m) == 2 {
		status, _ = strconv.Atoi(m[1])
	}

	if res.ExitCode == 4 || strings.Contains(combined, "gh auth login") || strings.Contains(combined, "not logged into") {
		return errcode.New(errcode.ErrForgeAuth, fmt.Sprintf("gh CLI is not authenticated for %s (run 'gh auth login'): %s", path, stderr))
	}
	// Real `gh api graphql` exits non-zero on HTTP 200 responses that contain GraphQL errors,
	// preserving the JSON envelope on stdout. Classify those errors directly before falling back
	// to ErrForgeUnavailable.
	if strings.EqualFold(strings.TrimPrefix(path, "/"), "graphql") && status == 0 {
		var env graphQLEnvelope
		if json.Unmarshal(res.Stdout, &env) == nil && len(env.Errors) > 0 {
			return classifyGraphQLErrors(env.Errors)
		}
	}
	switch status {
	case 401:
		return errcode.New(errcode.ErrForgeAuth, fmt.Sprintf("unauthorized (HTTP 401) calling %s: %s", path, firstNonEmpty(apiMsg.Message, stderr)))
	case 403:
		if strings.Contains(combined, "rate limit") || strings.Contains(combined, "abuse detection") {
			return forge.MarkTransient(errcode.New(errcode.ErrForgeUnavailable, fmt.Sprintf("GitHub API rate limit (HTTP 403) on %s: %s", path, firstNonEmpty(apiMsg.Message, stderr))))
		}
		if isWorkflowScopeError(combined) {
			return errcode.New(errcode.ErrForgeAuth, fmt.Sprintf("insufficient workflow permissions (HTTP 403) on %s (%s): %s", path, workflowScopeGuidance(path), firstNonEmpty(apiMsg.Message, stderr)))
		}
		return errcode.New(errcode.ErrForgeAuth, fmt.Sprintf("insufficient permissions (HTTP 403) on %s (check checks:read / actions:read / pull-requests:read): %s", path, firstNonEmpty(apiMsg.Message, stderr)))
	case 404:
		return errcode.New(errcode.ErrForgeNotFound, fmt.Sprintf("resource not found (HTTP 404) at %s: %s", path, firstNonEmpty(apiMsg.Message, stderr)))
	case 405, 409:
		return errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("GitHub API merge/state conflict (HTTP %d) on %s: %s", status, path, firstNonEmpty(apiMsg.Message, stderr)))
	case 429, 500, 502, 503, 504:
		return forge.MarkTransient(errcode.New(errcode.ErrForgeUnavailable, fmt.Sprintf("transient GitHub API error (HTTP %d) on %s: %s", status, path, firstNonEmpty(apiMsg.Message, stderr))))
	case 400, 422:
		if status == 422 && isWorkflowScopeError(combined) {
			return errcode.New(errcode.ErrForgeAuth, fmt.Sprintf("insufficient workflow permissions (HTTP 422) on %s (%s): %s", path, workflowScopeGuidance(path), firstNonEmpty(apiMsg.Message, stderr)))
		}
		return errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("GitHub API rejected request (HTTP %d) on %s: %s", status, path, firstNonEmpty(apiMsg.Message, stderr)))
	}

	for _, netHint := range []string{
		"dial tcp", "no such host", "i/o timeout", "connection refused", "connection reset",
		"network is unreachable", "error connecting to", "temporary failure in name resolution",
		"tls handshake timeout", "unexpected eof",
	} {
		if strings.Contains(combined, netHint) {
			return forge.MarkTransient(errcode.New(errcode.ErrForgeUnavailable, fmt.Sprintf("network error calling %s: %s", path, stderr)))
		}
	}
	return forge.MarkTransient(errcode.New(errcode.ErrForgeUnavailable, fmt.Sprintf("gh api %s failed (exit %d): %s", path, res.ExitCode, firstNonEmpty(apiMsg.Message, stderr))))
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return strings.TrimSpace(b)
}

func decodeJSONArray[T any](raw []byte, path string) ([]T, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("expected JSON array from %s", path))
	}
	var items []T
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, errcode.Wrap(errcode.ErrForgeResponse, fmt.Sprintf("decode JSON array from %s", path), err)
	}
	return items, nil
}

func paginateArray[T any](ctx context.Context, c *Client, path string, baseQuery url.Values) ([]T, error) {
	var all []T
	limit := c.maxPages()
	for page := 1; page <= limit; page++ {
		q := cloneValues(baseQuery)
		q.Set("per_page", strconv.Itoa(perPage))
		q.Set("page", strconv.Itoa(page))
		raw, err := c.apiGet(ctx, path, q)
		if err != nil {
			return nil, err
		}
		items, err := decodeJSONArray[T](raw, path)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		if len(items) < perPage {
			return all, nil
		}
	}
	return nil, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("pagination on %s exceeded safety limit (%d pages) without converging", path, limit))
}

func paginateCountWrapped[T any](ctx context.Context, c *Client, path string, baseQuery url.Values, listField string) ([]T, error) {
	var all []T
	limit := c.maxPages()
	received := 0
	expectedTotal := 0
	converged := false

	for page := 1; page <= limit; page++ {
		q := cloneValues(baseQuery)
		q.Set("per_page", strconv.Itoa(perPage))
		q.Set("page", strconv.Itoa(page))
		raw, err := c.apiGet(ctx, path, q)
		if err != nil {
			return nil, err
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, errcode.Wrap(errcode.ErrForgeResponse, fmt.Sprintf("decode JSON object from %s", path), err)
		}
		tcRaw, hasTC := obj["total_count"]
		listRaw, hasList := obj[listField]
		if !hasTC || !hasList {
			return nil, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("missing total_count or %q in %s response", listField, path))
		}
		var tc int
		if err := json.Unmarshal(tcRaw, &tc); err != nil || tc < 0 {
			return nil, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("invalid total_count in %s response", path))
		}
		items, err := decodeJSONArray[T](listRaw, path)
		if err != nil {
			return nil, err
		}
		if tc > expectedTotal {
			expectedTotal = tc
		}
		received += len(items)
		all = append(all, items...)
		if len(items) < perPage {
			converged = true
			break
		}
	}
	if !converged {
		return nil, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("pagination on %s exceeded safety limit (%d pages) without converging", path, limit))
	}
	if received < expectedTotal {
		return nil, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("truncated pagination on %s: received %d < total_count %d", path, received, expectedTotal))
	}
	return all, nil
}

func cloneValues(in url.Values) url.Values {
	out := make(url.Values, len(in)+2)
	for k, vs := range in {
		out[k] = append([]string(nil), vs...)
	}
	return out
}

// --- Raw GitHub API wire models ---

type ghRepoRef struct {
	FullName string `json:"full_name"`
}

type ghPull struct {
	Number         int       `json:"number"`
	State          string    `json:"state"`
	Draft          bool      `json:"draft"`
	Title          string    `json:"title"`
	Body           string    `json:"body"`
	Merged         bool      `json:"merged"`
	MergedAt       *string   `json:"merged_at"`
	Mergeable      *bool     `json:"mergeable"`
	MergeableState string    `json:"mergeable_state"`
	MergeCommitSHA string    `json:"merge_commit_sha"`
	CreatedAt      time.Time `json:"created_at"`
	HTMLURL        string    `json:"html_url"`
	Head           struct {
		SHA  string     `json:"sha"`
		Ref  string     `json:"ref"`
		Repo *ghRepoRef `json:"repo"`
	} `json:"head"`
	Base struct {
		SHA  string     `json:"sha"`
		Ref  string     `json:"ref"`
		Repo *ghRepoRef `json:"repo"`
	} `json:"base"`
}

type prRepoMeta struct {
	baseSlug        string
	headRepoSlug    string
	isCrossRepoFork bool
}

func buildPRRepoMeta(gp ghPull, baseSlug string) prRepoMeta {
	m := prRepoMeta{baseSlug: strings.TrimSpace(baseSlug)}
	if gp.Head.Repo != nil && strings.TrimSpace(gp.Head.Repo.FullName) != "" {
		m.headRepoSlug = strings.TrimSpace(gp.Head.Repo.FullName)
		if m.baseSlug != "" && !strings.EqualFold(m.headRepoSlug, m.baseSlug) {
			m.isCrossRepoFork = true
		}
		return m
	}
	if (gp.Head.Repo == nil && gp.Base.Repo != nil && strings.TrimSpace(gp.Base.Repo.FullName) != "") ||
		(gp.Head.Ref != "" && gp.Head.Ref == gp.Base.Ref) {
		// Deleted fork source repo (head.repo == null, base.repo != null) or minimal fixture omitting .repo
		// where HeadRef == BaseRef (only possible on cross-repo forks).
		m.isCrossRepoFork = true
	}
	return m
}

func (m prRepoMeta) matchesHeadRepo(run ghWorkflowRun) bool {
	runRepo := ""
	if run.HeadRepository != nil {
		runRepo = strings.TrimSpace(run.HeadRepository.FullName)
	}
	if runRepo == "" {
		return true
	}
	if m.headRepoSlug != "" {
		return strings.EqualFold(runRepo, m.headRepoSlug)
	}
	if m.isCrossRepoFork {
		return m.baseSlug == "" || !strings.EqualFold(runRepo, m.baseSlug)
	}
	return m.baseSlug == "" || strings.EqualFold(runRepo, m.baseSlug)
}

func (m prRepoMeta) matchesBaseRepo(run ghWorkflowRun) bool {
	runRepo := ""
	if run.HeadRepository != nil {
		runRepo = strings.TrimSpace(run.HeadRepository.FullName)
	}
	if runRepo == "" || m.baseSlug == "" {
		return true
	}
	return strings.EqualFold(runRepo, m.baseSlug)
}

func (p ghPull) toDomain(path, baseSlug string) (forge.PullRequest, prRepoMeta, error) {
	if p.Number <= 0 {
		return forge.PullRequest{}, prRepoMeta{}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("invalid pull number %d from %s", p.Number, path))
	}
	if p.State != "open" && p.State != "closed" {
		return forge.PullRequest{}, prRepoMeta{}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("invalid pull state %q from %s", p.State, path))
	}
	if !forge.IsValidSHA40(p.Head.SHA) {
		return forge.PullRequest{}, prRepoMeta{}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("invalid pull head.sha %q from %s", p.Head.SHA, path))
	}
	if strings.TrimSpace(p.Base.Ref) == "" {
		return forge.PullRequest{}, prRepoMeta{}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("empty pull base.ref from %s", path))
	}
	meta := buildPRRepoMeta(p, baseSlug)
	merged := p.Merged || (p.MergedAt != nil && strings.TrimSpace(*p.MergedAt) != "")
	mergeability := "unknown"
	if (p.Mergeable != nil && !*p.Mergeable) || strings.EqualFold(p.MergeableState, "dirty") {
		mergeability = "conflicting"
	} else if p.Mergeable != nil && *p.Mergeable {
		mergeability = "mergeable"
	}
	return forge.PullRequest{
		Number:         p.Number,
		State:          p.State,
		Draft:          p.Draft,
		Merged:         merged,
		SameRepo:       !meta.isCrossRepoFork,
		Title:          p.Title,
		Body:           p.Body,
		HeadSHA:        p.Head.SHA,
		HeadRef:        p.Head.Ref,
		BaseRef:        p.Base.Ref,
		MergeCommitSHA: p.MergeCommitSHA,
		Mergeability:   mergeability,
		CreatedAt:      p.CreatedAt,
		URL:            p.HTMLURL,
	}, meta, nil
}

type ghCheckRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	DetailsURL string `json:"details_url"`
	HTMLURL    string `json:"html_url"`
	App        struct {
		Slug string `json:"slug"`
	} `json:"app"`
	CheckSuite struct {
		ID int64 `json:"id"`
	} `json:"check_suite"`
}

type ghCommitStatus struct {
	ID        int64     `json:"id"`
	Context   string    `json:"context"`
	State     string    `json:"state"`
	TargetURL string    `json:"target_url"`
	CreatedAt time.Time `json:"created_at"`
}

type ghRunPR struct {
	Number int `json:"number"`
	Head   struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

type ghWorkflowRun struct {
	ID             int64      `json:"id"`
	WorkflowID     int64      `json:"workflow_id"`
	Name           string     `json:"name"`
	DisplayTitle   string     `json:"display_title"`
	Path           string     `json:"path"`
	Event          string     `json:"event"`
	Status         string     `json:"status"`
	Conclusion     string     `json:"conclusion"`
	RunAttempt     int        `json:"run_attempt"`
	HeadSHA        string     `json:"head_sha"`
	HeadBranch     string     `json:"head_branch"`
	HeadRepository *ghRepoRef `json:"head_repository"`
	CheckSuiteID   int64      `json:"check_suite_id"`
	CreatedAt      time.Time  `json:"created_at"`
	HTMLURL        string     `json:"html_url"`
	PullRequests   []ghRunPR  `json:"pull_requests"`
}

type ghJob struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	HTMLURL    string `json:"html_url"`
}

type ghReview struct {
	ID   int64 `json:"id"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
	State       string    `json:"state"`
	Body        string    `json:"body"`
	SubmittedAt time.Time `json:"submitted_at"`
	HTMLURL     string    `json:"html_url"`
}

type ghComment struct {
	ID   int64 `json:"id"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	HTMLURL   string    `json:"html_url"`
}

func (c *Client) resolvePRByNumber(ctx context.Context, number int) (forge.PullRequest, prRepoMeta, error) {
	path := fmt.Sprintf("%s/pulls/%d", c.repoPrefix(), number)
	raw, err := c.apiGet(ctx, path, nil)
	if err != nil {
		return forge.PullRequest{}, prRepoMeta{}, err
	}
	var gp ghPull
	if err := json.Unmarshal(raw, &gp); err != nil {
		return forge.PullRequest{}, prRepoMeta{}, errcode.Wrap(errcode.ErrForgeResponse, fmt.Sprintf("decode pull #%d", number), err)
	}
	return gp.toDomain(path, c.Repo.Slug())
}

// CreatePR opens a new pull request via POST /repos/<owner>/<repo>/pulls using stdin JSON.
func (c *Client) CreatePR(ctx context.Context, in forge.CreatePRInput) (forge.PullRequest, error) {
	if strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Head) == "" || strings.TrimSpace(in.Base) == "" {
		return forge.PullRequest{}, errcode.New(errcode.ErrInvalidUsage, "CreatePR requires non-empty title, head, and base")
	}
	path := c.repoPrefix() + "/pulls"
	raw, err := c.apiJSON(ctx, "POST", path, in)
	if err != nil {
		return forge.PullRequest{}, err
	}
	var gp ghPull
	if err := json.Unmarshal(raw, &gp); err != nil {
		return forge.PullRequest{}, errcode.Wrap(errcode.ErrForgeResponse, "decode created pull request", err)
	}
	pull, _, err := gp.toDomain(path, c.Repo.Slug())
	return pull, err
}

// UpdatePR updates title/body/base on an existing pull request via PATCH /repos/<owner>/<repo>/pulls/<num>.
func (c *Client) UpdatePR(ctx context.Context, prNumber int, in forge.UpdatePRInput) (forge.PullRequest, error) {
	if prNumber <= 0 {
		return forge.PullRequest{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid pull request number %d", prNumber))
	}
	path := fmt.Sprintf("%s/pulls/%d", c.repoPrefix(), prNumber)
	raw, err := c.apiJSON(ctx, "PATCH", path, in)
	if err != nil {
		return forge.PullRequest{}, err
	}
	var gp ghPull
	if err := json.Unmarshal(raw, &gp); err != nil {
		return forge.PullRequest{}, errcode.Wrap(errcode.ErrForgeResponse, fmt.Sprintf("decode updated pull #%d", prNumber), err)
	}
	pull, _, err := gp.toDomain(path, c.Repo.Slug())
	return pull, err
}

// MergePR merges an open pull request pinned to HeadSHA via PUT /repos/<owner>/<repo>/pulls/<num>/merge.
func (c *Client) MergePR(ctx context.Context, prNumber int, opts forge.MergePROptions) (forge.MergePRResult, error) {
	if prNumber <= 0 {
		return forge.MergePRResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid pull request number %d", prNumber))
	}
	if !forge.IsValidSHA40(opts.HeadSHA) {
		return forge.MergePRResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid merge head SHA %q", opts.HeadSHA))
	}
	method := opts.Method
	if method == "" {
		method = "merge"
	}
	switch method {
	case "merge", "squash", "rebase":
	default:
		return forge.MergePRResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid merge method %q (expected merge, squash, or rebase)", method))
	}
	opts.Method = method
	path := fmt.Sprintf("%s/pulls/%d/merge", c.repoPrefix(), prNumber)
	raw, err := c.apiJSON(ctx, "PUT", path, opts)
	if err != nil {
		return forge.MergePRResult{}, err
	}
	var res forge.MergePRResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return forge.MergePRResult{}, errcode.Wrap(errcode.ErrForgeResponse, fmt.Sprintf("decode merge response for pull #%d", prNumber), err)
	}
	if !res.Merged {
		return forge.MergePRResult{}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("pull #%d merge returned merged=false: %s", prNumber, res.Message))
	}
	return res, nil
}

// ResolvePR resolves a pull request either directly by number or by branch name.
func (c *Client) ResolvePR(ctx context.Context, branch string, number int) (forge.PullRequest, error) {
	if number > 0 {
		pull, _, err := c.resolvePRByNumber(ctx, number)
		return pull, err
	}

	path := c.repoPrefix() + "/pulls"
	q := url.Values{}
	q.Set("state", "all")
	q.Set("head", c.Repo.Owner+":"+branch)
	pulls, err := paginateArray[ghPull](ctx, c, path, q)
	if err != nil {
		return forge.PullRequest{}, err
	}

	var bestOpen, bestClosed *forge.PullRequest
	for _, gp := range pulls {
		if gp.Head.Ref != branch {
			continue
		}
		pr, _, err := gp.toDomain(path, c.Repo.Slug())
		if err != nil {
			return forge.PullRequest{}, err
		}
		if pr.State == "open" {
			if bestOpen == nil || pr.Number > bestOpen.Number {
				cp := pr
				bestOpen = &cp
			}
		} else if bestClosed == nil || pr.Number > bestClosed.Number {
			cp := pr
			bestClosed = &cp
		}
	}
	if bestOpen != nil {
		return *bestOpen, nil
	}
	if bestClosed != nil {
		return *bestClosed, nil
	}
	return forge.PullRequest{}, errcode.New(errcode.ErrForgeNotFound, fmt.Sprintf("no pull request found for branch %q in %s", branch, c.Repo.Slug()))
}

type trackedRun struct {
	raw              ghWorkflowRun
	jobs             []ghJob
	jobsLoaded       bool
	fromHeadCheckURL bool
	fromIGTitleMatch bool
	fromMergeCommit  bool
}

type igEntryGroup struct {
	Path              string
	WorkflowID        int64
	EarliestCreatedAt time.Time
}

// FetchSnapshot retrieves the complete read-only observation snapshot for prNumber.
func (c *Client) FetchSnapshot(ctx context.Context, prNumber int, opts forge.SnapshotOptions) (forge.PRSnapshot, error) {
	if prNumber <= 0 {
		return forge.PRSnapshot{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid pull request number %d", prNumber))
	}

	pull, prMeta, err := c.resolvePRByNumber(ctx, prNumber)
	if err != nil {
		return forge.PRSnapshot{}, err
	}

	checkRunsPath := fmt.Sprintf("%s/commits/%s/check-runs", c.repoPrefix(), pull.HeadSHA)
	checkRuns, err := paginateCountWrapped[ghCheckRun](ctx, c, checkRunsPath, nil, "check_runs")
	if err != nil {
		return forge.PRSnapshot{}, err
	}

	statusesPath := fmt.Sprintf("%s/commits/%s/statuses", c.repoPrefix(), pull.HeadSHA)
	statuses, err := paginateArray[ghCommitStatus](ctx, c, statusesPath, nil)
	if err != nil {
		return forge.PRSnapshot{}, err
	}

	runsByID := make(map[int64]*trackedRun)
	singleRunCache := make(map[int64]ghWorkflowRun)

	fetchSingleRun := func(id int64) (ghWorkflowRun, error) {
		if cached, ok := singleRunCache[id]; ok {
			return cached, nil
		}
		p := fmt.Sprintf("%s/actions/runs/%d", c.repoPrefix(), id)
		raw, err := c.apiGet(ctx, p, nil)
		if err != nil {
			return ghWorkflowRun{}, err
		}
		var run ghWorkflowRun
		if err := json.Unmarshal(raw, &run); err != nil {
			return ghWorkflowRun{}, errcode.Wrap(errcode.ErrForgeResponse, fmt.Sprintf("decode workflow run %d", id), err)
		}
		if run.ID == 0 {
			run.ID = id
		}
		singleRunCache[id] = run
		return run, nil
	}

	addRun := func(run ghWorkflowRun, tag func(*trackedRun)) error {
		if run.ID <= 0 || run.RunAttempt < 0 {
			return errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("invalid workflow run metadata id=%d attempt=%d", run.ID, run.RunAttempt))
		}
		if run.RunAttempt == 0 {
			run.RunAttempt = 1
		}
		if run.Status == "completed" && run.Conclusion == "" {
			return errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("completed workflow run %d missing conclusion", run.ID))
		}
		if existing, ok := runsByID[run.ID]; ok {
			e := existing.raw
			if e.CheckSuiteID != run.CheckSuiteID || e.HeadSHA != run.HeadSHA {
				return errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("inconsistent workflow run %d identity across API channels", run.ID))
			}
			if e.RunAttempt != run.RunAttempt || e.Status != run.Status || e.Conclusion != run.Conclusion {
				if isMonotonicRunAdvance(e, run) {
					return forge.MarkTransient(errcode.New(errcode.ErrForgeUnavailable, fmt.Sprintf("workflow run %d transitioned mid-poll across API channels (attempt %d:%s -> %d:%s); retrying snapshot", run.ID, e.RunAttempt, e.Status, run.RunAttempt, run.Status)))
				}
				return errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("inconsistent workflow run %d metadata across API channels", run.ID))
			}
			if tag != nil {
				tag(existing)
			}
			return nil
		}
		tr := &trackedRun{raw: run}
		if tag != nil {
			tag(tr)
		}
		runsByID[run.ID] = tr
		return nil
	}

	runsPath := c.repoPrefix() + "/actions/runs"
	createdFilter := ""
	if !pull.CreatedAt.IsZero() {
		createdFilter = ">=" + pull.CreatedAt.UTC().Format(time.RFC3339)
	}

	// Channel 1: HeadSHA direct runs (+ MergeCommitSHA for merged PRs).
	qHead := url.Values{"head_sha": {pull.HeadSHA}}
	headRuns, err := paginateCountWrapped[ghWorkflowRun](ctx, c, runsPath, qHead, "workflow_runs")
	if err != nil {
		return forge.PRSnapshot{}, err
	}
	for _, run := range headRuns {
		if (run.HeadSHA != "" && run.HeadSHA != pull.HeadSHA) || !prMeta.matchesHeadRepo(run) || runBelongsToOtherPR(run, pull.Number) {
			continue
		}
		if err := addRun(run, nil); err != nil {
			return forge.PRSnapshot{}, err
		}
	}
	var mergeStatuses []ghCommitStatus
	if pull.Merged && pull.MergeCommitSHA != "" && pull.MergeCommitSHA != pull.HeadSHA {
		qMerge := url.Values{"head_sha": {pull.MergeCommitSHA}}
		mergeRuns, err := paginateCountWrapped[ghWorkflowRun](ctx, c, runsPath, qMerge, "workflow_runs")
		if err != nil {
			return forge.PRSnapshot{}, err
		}
		for _, run := range mergeRuns {
			if (run.HeadSHA != "" && run.HeadSHA != pull.MergeCommitSHA) || !prMeta.matchesBaseRepo(run) {
				continue
			}
			if err := addRun(run, func(tr *trackedRun) { tr.fromMergeCommit = true }); err != nil {
				return forge.PRSnapshot{}, err
			}
		}
		msPath := fmt.Sprintf("%s/commits/%s/statuses", c.repoPrefix(), pull.MergeCommitSHA)
		mergeStatuses, err = paginateArray[ghCommitStatus](ctx, c, msPath, nil)
		if err != nil {
			return forge.PRSnapshot{}, err
		}
	}

	// Channel 2 (B1): event=pull_request uses HeadRef; event=pull_request_target uses BaseRef.
	queryPRRuns := func(event, branch string) error {
		q := url.Values{"event": {event}, "branch": {branch}}
		if createdFilter != "" {
			q.Set("created", createdFilter)
		}
		runs, err := paginateCountWrapped[ghWorkflowRun](ctx, c, runsPath, q, "workflow_runs")
		if err != nil {
			return err
		}
		for _, run := range runs {
			if !runMatchesPRHead(run, pull, prMeta) {
				continue
			}
			if err := addRun(run, nil); err != nil {
				return err
			}
		}
		return nil
	}
	if pull.HeadRef != "" {
		if err := queryPRRuns("pull_request", pull.HeadRef); err != nil {
			return forge.PRSnapshot{}, err
		}
	}
	if err := queryPRRuns("pull_request_target", pull.BaseRef); err != nil {
		return forge.PRSnapshot{}, err
	}

	// Channel 3a (H2): Check Runs details_url & Commit Status target_url reverse lookup.
	for _, cr := range checkRuns {
		if cr.Status == "completed" && cr.Conclusion == "" {
			return forge.PRSnapshot{}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("completed check-run %d (%s) missing conclusion", cr.ID, cr.Name))
		}
		if cr.App.Slug != "github-actions" {
			continue
		}
		runID, ok := parseActionsRunURL(cr.DetailsURL, c.Repo)
		if !ok {
			return forge.PRSnapshot{}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("github-actions check-run %d has missing or invalid details_url %q", cr.ID, cr.DetailsURL))
		}
		run, err := fetchSingleRun(runID)
		if err != nil {
			return forge.PRSnapshot{}, err
		}
		if run.CheckSuiteID != cr.CheckSuite.ID {
			return forge.PRSnapshot{}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("check-run %d check_suite_id=%d conflicts with workflow run %d check_suite_id=%d", cr.ID, cr.CheckSuite.ID, run.ID, run.CheckSuiteID))
		}
		if err := addRun(run, func(tr *trackedRun) { tr.fromHeadCheckURL = true }); err != nil {
			return forge.PRSnapshot{}, err
		}
	}
	for _, st := range statuses {
		if runID, ok := parseActionsRunURL(st.TargetURL, c.Repo); ok {
			run, err := fetchSingleRun(runID)
			if err != nil {
				return forge.PRSnapshot{}, err
			}
			if err := addRun(run, func(tr *trackedRun) { tr.fromHeadCheckURL = true }); err != nil {
				return forge.PRSnapshot{}, err
			}
		}
	}

	// Channel 4a: Explicit --origin-run (does NOT fabricate PR/HeadSHA attribution).
	for _, id := range opts.OriginRunIDs {
		if id <= 0 {
			continue
		}
		if _, ok := runsByID[id]; ok {
			continue
		}
		run, err := fetchSingleRun(id)
		if err != nil {
			return forge.PRSnapshot{}, err
		}
		if err := addRun(run, nil); err != nil {
			return forge.PRSnapshot{}, err
		}
	}

	// Load jobs for pull_request_target runs first so IG entry identification sees ig-entry jobs across all channels.
	loadPRTJobs := func() error {
		for _, tr := range sortedTrackedRuns(runsByID) {
			if tr.raw.Event == "pull_request_target" && !tr.jobsLoaded {
				jobs, err := c.fetchStageAwareJobs(ctx, tr.raw)
				if err != nil {
					return err
				}
				tr.jobs = jobs
				tr.jobsLoaded = true
			}
		}
		return nil
	}
	if err := loadPRTJobs(); err != nil {
		return forge.PRSnapshot{}, err
	}

	igEntries := identifyIGEntries(pull, prMeta, runsByID)
	titleRe := compileIGDispatchTitleRegex(pull.Number, pull.BaseRef)

	scanIGDispatches := func() error {
		qDispatch := url.Values{"event": {"workflow_dispatch"}}
		if createdFilter != "" {
			qDispatch.Set("created", createdFilter)
		}
		dispatchRuns, err := paginateCountWrapped[ghWorkflowRun](ctx, c, runsPath, qDispatch, "workflow_runs")
		if err != nil {
			return err
		}
		for _, run := range dispatchRuns {
			if runMatchesPRHead(run, pull, prMeta) {
				if err := addRun(run, nil); err != nil {
					return err
				}
				continue
			}
			if len(run.PullRequests) == 0 && prMeta.matchesBaseRepo(run) && titleRe.MatchString(run.DisplayTitle) && matchesAnyIGEntryByPathAndTime(run, igEntries, true) {
				if err := addRun(run, func(tr *trackedRun) { tr.fromIGTitleMatch = true }); err != nil {
					return err
				}
			}
		}
		return nil
	}

	// Channel 3b: Supplementary workflow_dispatch scan only when an unmerged PR has active IG entries,
	// avoiding unconditional repo-wide history scans on merged or non-IG PRs.
	dispatchesScanned := false
	if !pull.Merged && len(igEntries) > 0 {
		if err := scanIGDispatches(); err != nil {
			return forge.PRSnapshot{}, err
		}
		dispatchesScanned = true
	}

	// Channel 4b: Tracked --known-run fallback (retains only runs with proven attribution to current PR head).
	var deferredKnownDispatches []ghWorkflowRun
	addedKnownPRT := false
	for _, id := range opts.KnownRunIDs {
		if id <= 0 {
			continue
		}
		if _, ok := runsByID[id]; ok {
			continue
		}
		run, err := fetchSingleRun(id)
		if err != nil {
			return forge.PRSnapshot{}, err
		}
		switch {
		case run.HeadSHA == pull.HeadSHA && prMeta.matchesHeadRepo(run) && !runBelongsToOtherPR(run, pull.Number):
			if err := addRun(run, nil); err != nil {
				return forge.PRSnapshot{}, err
			}
			if run.Event == "pull_request_target" {
				addedKnownPRT = true
			}
		case pull.Merged && pull.MergeCommitSHA != "" && run.HeadSHA == pull.MergeCommitSHA && prMeta.matchesBaseRepo(run):
			if err := addRun(run, func(tr *trackedRun) { tr.fromMergeCommit = true }); err != nil {
				return forge.PRSnapshot{}, err
			}
		case !pull.Merged && run.Event == "workflow_dispatch" && len(run.PullRequests) == 0 && prMeta.matchesBaseRepo(run):
			deferredKnownDispatches = append(deferredKnownDispatches, run)
		}
	}
	if addedKnownPRT {
		if err := loadPRTJobs(); err != nil {
			return forge.PRSnapshot{}, err
		}
		igEntries = identifyIGEntries(pull, prMeta, runsByID)
		if !pull.Merged && len(igEntries) > 0 && !dispatchesScanned {
			if err := scanIGDispatches(); err != nil {
				return forge.PRSnapshot{}, err
			}
		}
	}
	if !pull.Merged && len(igEntries) > 0 {
		for _, run := range deferredKnownDispatches {
			if _, ok := runsByID[run.ID]; ok {
				continue
			}
			if titleRe.MatchString(run.DisplayTitle) && matchesAnyIGEntryByPathAndTime(run, igEntries, true) {
				if err := addRun(run, func(tr *trackedRun) { tr.fromIGTitleMatch = true }); err != nil {
					return forge.PRSnapshot{}, err
				}
			}
		}
	}

	// Load jobs for all remaining runs.
	sortedRuns := sortedTrackedRuns(runsByID)
	for _, tr := range sortedRuns {
		if !tr.jobsLoaded {
			jobs, err := c.fetchStageAwareJobs(ctx, tr.raw)
			if err != nil {
				return forge.PRSnapshot{}, err
			}
			tr.jobs = jobs
			tr.jobsLoaded = true
		}
	}

	// Build Checks list: workflow runs + jobs, non-covered check-runs, latest commit statuses.
	var checks []forge.CheckItem
	workflowSuites := make(map[int64]bool, len(sortedRuns))
	mergeVerified := hasVerifiedMergeSuccess(mergeStatuses)

	for _, tr := range sortedRuns {
		if tr.raw.CheckSuiteID > 0 {
			workflowSuites[tr.raw.CheckSuiteID] = true
		}
		checks = append(checks, forge.CheckItem{
			Kind:             "workflow",
			ID:               tr.raw.ID,
			RunID:            tr.raw.ID,
			Attempt:          tr.raw.RunAttempt,
			Name:             workflowDisplayName(tr.raw),
			Event:            tr.raw.Event,
			Status:           tr.raw.Status,
			Conclusion:       tr.raw.Conclusion,
			HeadSHA:          tr.raw.HeadSHA,
			CorrelatedToHead: true,
			URL:              tr.raw.HTMLURL,
		})

		isMergedIGPush := pull.Merged && tr.fromMergeCommit && tr.raw.Event == "push" &&
			normalizeWorkflowPath(tr.raw.Path) == igChecksPath &&
			tr.raw.Status == "completed" && tr.raw.Conclusion == "success" &&
			hasSuccessJob(tr.jobs, "ig-entry") && mergeVerified

		for _, j := range tr.jobs {
			concl := j.Conclusion
			expectedSkip := false
			if j.Status == "completed" && j.Conclusion == "skipped" {
				if tr.raw.Event == "pull_request_target" {
					if tr.raw.Status != "completed" {
						concl = "" // Wait with parent run; do not early-fail or pollute ExpectedSkip.
					} else if tr.raw.Conclusion == "success" {
						expectedSkip = true
					}
				} else if isMergedIGPush {
					expectedSkip = true
				}
			}
			checks = append(checks, forge.CheckItem{
				Kind:             "job",
				ID:               j.ID,
				RunID:            tr.raw.ID,
				Attempt:          tr.raw.RunAttempt,
				Name:             j.Name,
				Event:            tr.raw.Event,
				Status:           j.Status,
				Conclusion:       concl,
				HeadSHA:          tr.raw.HeadSHA,
				CorrelatedToHead: true,
				ExpectedSkip:     expectedSkip,
				URL:              j.HTMLURL,
			})
		}
	}

	for _, cr := range checkRuns {
		if cr.App.Slug == "github-actions" && workflowSuites[cr.CheckSuite.ID] && cr.Status == "completed" {
			continue
		}
		checks = append(checks, forge.CheckItem{
			Kind:             "check",
			ID:               cr.ID,
			Name:             cr.Name,
			Status:           cr.Status,
			Conclusion:       cr.Conclusion,
			HeadSHA:          pull.HeadSHA,
			CorrelatedToHead: true,
			URL:              firstNonEmpty(cr.HTMLURL, cr.DetailsURL),
		})
	}

	statusChecks, err := latestCommitStatuses(statuses, pull.HeadSHA)
	if err != nil {
		return forge.PRSnapshot{}, err
	}
	checks = append(checks, statusChecks...)

	awaitingIG := computeAwaitingIGDownstream(pull, prMeta, igEntries, sortedRuns, titleRe)

	// Reviews & Comments.
	reviewsPath := fmt.Sprintf("%s/pulls/%d/reviews", c.repoPrefix(), prNumber)
	rawReviews, err := paginateArray[ghReview](ctx, c, reviewsPath, nil)
	if err != nil {
		return forge.PRSnapshot{}, err
	}
	issueCommentsPath := fmt.Sprintf("%s/issues/%d/comments", c.repoPrefix(), prNumber)
	rawIssueComments, err := paginateArray[ghComment](ctx, c, issueCommentsPath, nil)
	if err != nil {
		return forge.PRSnapshot{}, err
	}
	inlineCommentsPath := fmt.Sprintf("%s/pulls/%d/comments", c.repoPrefix(), prNumber)
	rawInlineComments, err := paginateArray[ghComment](ctx, c, inlineCommentsPath, nil)
	if err != nil {
		return forge.PRSnapshot{}, err
	}

	return forge.PRSnapshot{
		Pull:                 pull,
		Checks:               checks,
		AwaitingIGDownstream: awaitingIG,
		Reviews:              reduceReviews(rawReviews),
		Comments:             aggregateComments(rawIssueComments, rawInlineComments, rawReviews),
	}, nil
}

// fetchStageAwareJobs implements B3:
// - while run is not completed, only fetch current attempt (never backfill old attempt failures);
// - once completed, merge attempts run_attempt..1 with unique job-name collision guard.
func (c *Client) fetchStageAwareJobs(ctx context.Context, run ghWorkflowRun) ([]ghJob, error) {
	fetchAttempt := func(attempt int) ([]ghJob, error) {
		p := fmt.Sprintf("%s/actions/runs/%d/attempts/%d/jobs", c.repoPrefix(), run.ID, attempt)
		jobs, err := paginateCountWrapped[ghJob](ctx, c, p, nil, "jobs")
		if err != nil {
			return nil, err
		}
		for _, j := range jobs {
			if j.Status == "completed" && j.Conclusion == "" {
				return nil, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("completed job %d (%s) in run %d attempt %d missing conclusion", j.ID, j.Name, run.ID, attempt))
			}
		}
		return jobs, nil
	}

	if run.Status != "completed" || run.RunAttempt <= 1 {
		return fetchAttempt(run.RunAttempt)
	}

	attemptJobs := make([][]ghJob, run.RunAttempt)
	nameCounts := make([]map[string]int, run.RunAttempt)
	nameAppearsIn := make(map[string]int)

	for attempt := run.RunAttempt; attempt >= 1; attempt-- {
		jobs, err := fetchAttempt(attempt)
		if err != nil {
			return nil, err
		}
		idx := attempt - 1
		attemptJobs[idx] = jobs
		counts := make(map[string]int, len(jobs))
		for _, j := range jobs {
			counts[j.Name]++
		}
		nameCounts[idx] = counts
		for name := range counts {
			nameAppearsIn[name]++
		}
	}

	for name, attemptsWith := range nameAppearsIn {
		if attemptsWith < 2 {
			continue
		}
		for idx := 0; idx < run.RunAttempt; idx++ {
			if cnt := nameCounts[idx][name]; cnt > 1 {
				return nil, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("ambiguous duplicate job name %q across attempts in run %d", name, run.ID))
			}
		}
	}

	seen := make(map[string]bool)
	var merged []ghJob
	for attempt := run.RunAttempt; attempt >= 1; attempt-- {
		for _, j := range attemptJobs[attempt-1] {
			if seen[j.Name] {
				continue
			}
			merged = append(merged, j)
		}
		for name := range nameCounts[attempt-1] {
			seen[name] = true
		}
	}
	return merged, nil
}

func isMonotonicRunAdvance(prev, next ghWorkflowRun) bool {
	if next.RunAttempt > prev.RunAttempt {
		return true
	}
	if next.RunAttempt < prev.RunAttempt {
		return false
	}
	if prev.Status == "completed" {
		return false
	}
	if next.Status == "completed" {
		return true
	}
	prevRank := runStatusRank(prev.Status)
	nextRank := runStatusRank(next.Status)
	return prevRank > 0 && nextRank > prevRank && prev.Conclusion == "" && next.Conclusion == ""
}

func runStatusRank(status string) int {
	switch status {
	case "requested", "pending", "waiting":
		return 1
	case "queued":
		return 2
	case "in_progress":
		return 3
	default:
		return 0
	}
}

func runBelongsToOtherPR(run ghWorkflowRun, prNumber int) bool {
	if len(run.PullRequests) == 0 {
		return false
	}
	for _, pr := range run.PullRequests {
		if pr.Number == prNumber {
			return false
		}
	}
	return true
}

func runMatchesPRHead(run ghWorkflowRun, pull forge.PullRequest, meta prRepoMeta) bool {
	if run.HeadSHA != pull.HeadSHA || !meta.matchesHeadRepo(run) {
		return false
	}
	for _, pr := range run.PullRequests {
		if pr.Number == pull.Number && pr.Head.SHA == pull.HeadSHA {
			return true
		}
	}
	return false
}

func parseActionsRunURL(rawURL string, repo forge.RepoRef) (int64, bool) {
	if strings.TrimSpace(rawURL) == "" {
		return 0, false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0, false
	}
	if !strings.EqualFold(u.Scheme, "https") || !strings.EqualFold(u.Hostname(), repo.Host) {
		return 0, false
	}
	cleanPath := strings.TrimSuffix(u.Path, "/")
	prefix := fmt.Sprintf("/%s/%s/actions/runs/", repo.Owner, repo.Name)
	if len(cleanPath) <= len(prefix) || !strings.EqualFold(cleanPath[:len(prefix)], prefix) {
		return 0, false
	}
	rest := cleanPath[len(prefix):]
	segs := strings.Split(rest, "/")
	runID, err := strconv.ParseInt(segs[0], 10, 64)
	if err != nil || runID <= 0 {
		return 0, false
	}
	switch len(segs) {
	case 1:
		return runID, true
	case 3:
		if segs[1] != "attempts" && segs[1] != "job" {
			return 0, false
		}
		if subID, err := strconv.ParseInt(segs[2], 10, 64); err != nil || subID <= 0 {
			return 0, false
		}
		return runID, true
	default:
		return 0, false
	}
}

func normalizeWorkflowPath(p string) string {
	p = strings.TrimSpace(p)
	if at := strings.IndexByte(p, '@'); at >= 0 {
		p = p[:at]
	}
	return p
}

func isStandardIGWorkflowPath(p string) bool {
	return p == igChecksPath || p == igCandidatePath
}

func hasSuccessJob(jobs []ghJob, name string) bool {
	for _, j := range jobs {
		if j.Name == name && j.Status == "completed" && j.Conclusion == "success" {
			return true
		}
	}
	return false
}

func identifyIGEntries(pull forge.PullRequest, meta prRepoMeta, runsByID map[int64]*trackedRun) []igEntryGroup {
	if pull.Merged || meta.isCrossRepoFork {
		return nil
	}
	groups := make(map[string]*igEntryGroup)
	for _, tr := range runsByID {
		if tr.raw.Event != "pull_request_target" || tr.raw.Status != "completed" || tr.raw.Conclusion != "success" {
			continue
		}
		if runBelongsToOtherPR(tr.raw, pull.Number) {
			continue
		}
		if !(tr.fromHeadCheckURL || (tr.raw.HeadSHA == pull.HeadSHA && meta.matchesHeadRepo(tr.raw))) {
			continue
		}
		normPath := normalizeWorkflowPath(tr.raw.Path)
		if !isStandardIGWorkflowPath(normPath) && !hasSuccessJob(tr.jobs, "ig-entry") {
			continue
		}
		g, ok := groups[normPath]
		if !ok {
			g = &igEntryGroup{Path: normPath, WorkflowID: tr.raw.WorkflowID}
			groups[normPath] = g
		}
		if !tr.raw.CreatedAt.IsZero() && (g.EarliestCreatedAt.IsZero() || tr.raw.CreatedAt.Before(g.EarliestCreatedAt)) {
			g.EarliestCreatedAt = tr.raw.CreatedAt
		}
		if g.WorkflowID == 0 && tr.raw.WorkflowID > 0 {
			g.WorkflowID = tr.raw.WorkflowID
		}
	}
	// Dual caller transition: if both checks.yml and legacy candidate.yml exist, IG selects checks.yml.
	if _, hasChecks := groups[igChecksPath]; hasChecks {
		delete(groups, igCandidatePath)
	}
	out := make([]igEntryGroup, 0, len(groups))
	for _, g := range groups {
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func compileIGDispatchTitleRegex(prNumber int, baseRef string) *regexp.Regexp {
	pattern := fmt.Sprintf(`^PR #%d(?: → %s)? · Verification Requested$`, prNumber, regexp.QuoteMeta(baseRef))
	return regexp.MustCompile(pattern)
}

func matchesIGEntryPathAndTime(run ghWorkflowRun, entry igEntryGroup, requireTimestamps bool) bool {
	if run.Event != "workflow_dispatch" {
		return false
	}
	runPath := normalizeWorkflowPath(run.Path)
	if runPath == "" {
		return false
	}
	if entry.Path != "" {
		if runPath != entry.Path {
			return false
		}
	} else if !isStandardIGWorkflowPath(runPath) {
		return false
	}
	if entry.WorkflowID > 0 && run.WorkflowID > 0 && run.WorkflowID != entry.WorkflowID {
		return false
	}
	if requireTimestamps {
		if entry.EarliestCreatedAt.IsZero() || run.CreatedAt.IsZero() {
			return false
		}
		return !run.CreatedAt.Before(entry.EarliestCreatedAt)
	}
	if !entry.EarliestCreatedAt.IsZero() && !run.CreatedAt.IsZero() && run.CreatedAt.Before(entry.EarliestCreatedAt) {
		return false
	}
	return true
}

func matchesAnyIGEntryByPathAndTime(run ghWorkflowRun, entries []igEntryGroup, requireTimestamps bool) bool {
	for _, e := range entries {
		if matchesIGEntryPathAndTime(run, e, requireTimestamps) {
			return true
		}
	}
	return false
}

func computeAwaitingIGDownstream(pull forge.PullRequest, meta prRepoMeta, entries []igEntryGroup, runs []*trackedRun, titleRe *regexp.Regexp) bool {
	if pull.Merged || len(entries) == 0 {
		return false
	}
	for _, entry := range entries {
		matched := false
		for _, tr := range runs {
			if !matchesIGEntryPathAndTime(tr.raw, entry, false) {
				continue
			}
			// Attribution check (②): reject runs belonging to other PRs; reject unanchored runs relying only on drifted pull_requests.
			if runBelongsToOtherPR(tr.raw, pull.Number) {
				continue
			}
			if len(tr.raw.PullRequests) > 0 && !tr.fromHeadCheckURL && !runMatchesPRHead(tr.raw, pull, meta) {
				continue
			}
			titleMatch := tr.fromIGTitleMatch || (len(tr.raw.PullRequests) == 0 && meta.matchesBaseRepo(tr.raw) && titleRe.MatchString(tr.raw.DisplayTitle) && matchesIGEntryPathAndTime(tr.raw, entry, true))
			hasAttribution := tr.fromHeadCheckURL || (tr.raw.HeadSHA == pull.HeadSHA && meta.matchesHeadRepo(tr.raw)) || titleMatch
			if !hasAttribution {
				continue
			}
			matched = true
			break
		}
		if !matched {
			return true
		}
	}
	return false
}

func sortedTrackedRuns(m map[int64]*trackedRun) []*trackedRun {
	out := make([]*trackedRun, 0, len(m))
	for _, tr := range m {
		out = append(out, tr)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].raw.ID < out[j].raw.ID })
	return out
}

func workflowDisplayName(run ghWorkflowRun) string {
	if strings.TrimSpace(run.Name) != "" {
		return run.Name
	}
	if p := normalizeWorkflowPath(run.Path); p != "" {
		return p
	}
	return fmt.Sprintf("workflow-%d", run.ID)
}

func latestCommitStatuses(statuses []ghCommitStatus, headSHA string) ([]forge.CheckItem, error) {
	latest := make(map[string]ghCommitStatus)
	for _, st := range statuses {
		ctxName := st.Context
		if strings.EqualFold(ctxName, igVerifiedCtx) {
			ctxName = igVerifiedCtx
		}
		if cur, ok := latest[ctxName]; !ok || st.CreatedAt.After(cur.CreatedAt) || (st.CreatedAt.Equal(cur.CreatedAt) && st.ID > cur.ID) {
			cp := st
			cp.Context = ctxName
			latest[ctxName] = cp
		}
	}
	keys := make([]string, 0, len(latest))
	for k := range latest {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make([]forge.CheckItem, 0, len(keys))
	for _, k := range keys {
		st := latest[k]
		var status, concl string
		switch st.State {
		case "pending":
			status = "pending"
		case "success", "failure", "error":
			status = "completed"
			concl = st.State
		default:
			return nil, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("unexpected commit status state %q for context %q", st.State, st.Context))
		}
		out = append(out, forge.CheckItem{
			Kind:             "commit_status",
			ID:               st.ID,
			Name:             st.Context,
			Status:           status,
			Conclusion:       concl,
			HeadSHA:          headSHA,
			CorrelatedToHead: true,
			URL:              st.TargetURL,
		})
	}
	return out, nil
}

func hasVerifiedMergeSuccess(statuses []ghCommitStatus) bool {
	items, err := latestCommitStatuses(statuses, "")
	if err != nil {
		return false
	}
	for _, it := range items {
		if it.Name == igVerifiedCtx && it.Status == "completed" && it.Conclusion == "success" {
			return true
		}
	}
	return false
}

func reduceReviews(raw []ghReview) []forge.Review {
	sorted := append([]ghReview(nil), raw...)
	sort.Slice(sorted, func(i, j int) bool {
		if !sorted[i].SubmittedAt.Equal(sorted[j].SubmittedAt) {
			return sorted[i].SubmittedAt.Before(sorted[j].SubmittedAt)
		}
		return sorted[i].ID < sorted[j].ID
	})
	byAuthor := make(map[string]forge.Review)
	for _, r := range sorted {
		if r.User.Login == "" {
			continue
		}
		switch r.State {
		case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
			byAuthor[r.User.Login] = forge.Review{
				ID:          r.ID,
				Author:      r.User.Login,
				State:       r.State,
				SubmittedAt: r.SubmittedAt,
			}
		}
	}
	authors := make([]string, 0, len(byAuthor))
	for a := range byAuthor {
		authors = append(authors, a)
	}
	sort.Strings(authors)
	out := make([]forge.Review, 0, len(authors))
	for _, a := range authors {
		out = append(out, byAuthor[a])
	}
	return out
}

func commentVersion(kind string, id int64, updatedAt time.Time, body string) string {
	sum := sha256.Sum256([]byte(body))
	return fmt.Sprintf("%s:%d:%s:%s", kind, id, updatedAt.UTC().Format(time.RFC3339), hex.EncodeToString(sum[:])[:16])
}

func aggregateComments(issues, inlines []ghComment, reviews []ghReview) []forge.Comment {
	out := make([]forge.Comment, 0, len(issues)+len(inlines)+len(reviews))
	addComment := func(kind string, c ghComment) {
		ts := c.UpdatedAt
		if ts.IsZero() {
			ts = c.CreatedAt
		}
		out = append(out, forge.Comment{
			Kind:      kind,
			ID:        c.ID,
			Author:    c.User.Login,
			Body:      c.Body,
			UpdatedAt: ts,
			Version:   commentVersion(kind, c.ID, ts, c.Body),
			URL:       c.HTMLURL,
		})
	}
	for _, c := range issues {
		addComment("issue", c)
	}
	for _, c := range inlines {
		addComment("inline", c)
	}
	for _, r := range reviews {
		if r.State == "PENDING" || strings.TrimSpace(r.Body) == "" {
			continue
		}
		out = append(out, forge.Comment{
			Kind:      "review",
			ID:        r.ID,
			Author:    r.User.Login,
			Body:      r.Body,
			UpdatedAt: r.SubmittedAt,
			Version:   commentVersion("review", r.ID, r.SubmittedAt, r.Body),
			URL:       r.HTMLURL,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.Before(out[j].UpdatedAt)
		}
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].ID < out[j].ID
	})
	return out
}
