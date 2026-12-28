package gitlab

import (
	"bytes"
	"context"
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
)

var (
	glabEnv       = []string{"GLAB_CHECK_UPDATE=false", "NO_PROMPT=1"}
	glabAuthHints = []string{"glab auth login", "not logged in", "no token", "missing token", "authentication required", "invalid_token", "token is expired"}
	httpCodeRe    = regexp.MustCompile(`(?i)(?:HTTP/[0-9.]+\s+|HTTP\s+|status(?:\s+code)?[:\s]+)([45][0-9]{2})\b`)
	bare4xx5xxRe  = regexp.MustCompile(`(?:^|\s)(401|403|404|405|406|409|422|429|500|501|502|503|504)(?:\s|$|:)`)
)

func hasGLABAuthHint(lower string) bool {
	for _, hint := range glabAuthHints {
		if strings.Contains(lower, hint) {
			return true
		}
	}
	return false
}

// Client implements forge.PRClient, forge.CommitChecksClient, and forge.WorkItemClient via `glab api -i`.
type Client struct {
	Repo     forge.RepoRef
	Runner   forge.ExecRunner
	WorkDir  string
	MaxPages int
}

var (
	_ forge.PRClient           = (*Client)(nil)
	_ forge.CommitChecksClient = (*Client)(nil)
)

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

func (c *Client) host() string {
	if h := strings.TrimSpace(c.Repo.Host); h != "" {
		return h
	}
	return "gitlab.com"
}

func (c *Client) projectPrefix() string {
	return "projects/" + url.PathEscape(c.Repo.Slug())
}

type glabAPIError struct {
	status int
	msg    string
	err    error
}

func (e glabAPIError) Error() string { return e.err.Error() }
func (e glabAPIError) Unwrap() error { return e.err }

func parseGLABResponse(raw []byte) (int, map[string]string, []byte, bool) {
	for rem := raw; bytes.HasPrefix(rem, []byte("HTTP/")); {
		sepIdx, sepLen := bytes.Index(rem, []byte("\r\n\r\n")), 4
		if lf := bytes.Index(rem, []byte("\n\n")); lf >= 0 && (sepIdx < 0 || lf < sepIdx) {
			sepIdx, sepLen = lf, 2
		}
		if sepIdx < 0 {
			return 0, nil, nil, false
		}
		lines := strings.Split(strings.ReplaceAll(string(rem[:sepIdx]), "\r\n", "\n"), "\n")
		fields := strings.Fields(lines[0])
		if len(fields) < 2 {
			return 0, nil, nil, false
		}
		code, err := strconv.Atoi(fields[1])
		if err != nil || code < 100 || code > 599 {
			return 0, nil, nil, false
		}
		hdrs := make(map[string]string, len(lines)-1)
		for _, ln := range lines[1:] {
			if col := strings.IndexByte(ln, ':'); col > 0 {
				hdrs[strings.ToLower(strings.TrimSpace(ln[:col]))] = strings.TrimSpace(ln[col+1:])
			}
		}
		nextBody := rem[sepIdx+sepLen:]
		if (code < 200 || (code >= 300 && code < 400)) && bytes.HasPrefix(nextBody, []byte("HTTP/")) {
			rem = nextBody
			continue
		}
		return code, hdrs, nextBody, true
	}
	return 0, nil, nil, false
}

func (c *Client) apiCall(ctx context.Context, method, path string, query url.Values, payload any) ([]byte, map[string]string, error) {
	endpoint := path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	args := []string{"api", "-i", "--hostname", c.host(), "--method", method}
	var stdin []byte
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("marshal %s %s payload", method, path), err)
		}
		stdin = b
		args = append(args, "-H", "Content-Type: application/json", "--input", "-")
	}
	args = append(args, endpoint)

	res, err := c.runner().Run(ctx, c.WorkDir, glabEnv, stdin, "glab", args...)
	if err != nil {
		if _, ok := errcode.CodeOf(err); ok {
			return nil, nil, err
		}
		return nil, nil, errcode.Wrap(errcode.ErrForgeUnavailable, fmt.Sprintf("glab api %s %s", method, path), err)
	}
	status, hdrs, body, hasHTTP := parseGLABResponse(res.Stdout)
	if res.ExitCode != 0 {
		if !hasHTTP {
			body = res.Stdout
		}
		return nil, hdrs, classifyGLABFailure(path, status, body, res)
	}
	if !hasHTTP {
		return nil, nil, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("glab api -i %s missing HTTP headers", path))
	}
	if status < 200 || status >= 300 {
		return nil, hdrs, classifyGLABFailure(path, status, body, res)
	}
	return body, hdrs, nil
}

func extractGLABMessage(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ""
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(trimmed, &obj) != nil {
		return ""
	}
	for _, key := range []string{"message", "error_description", "error"} {
		v, ok := obj[key]
		if !ok {
			continue
		}
		var s string
		if json.Unmarshal(v, &s) == nil && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
		var arr []string
		if json.Unmarshal(v, &arr) == nil && len(arr) > 0 {
			return strings.Join(arr, "; ")
		}
		var m map[string]any
		if json.Unmarshal(v, &m) == nil && len(m) > 0 {
			return string(bytes.TrimSpace(v))
		}
	}
	return ""
}

func classifyGLABFailure(path string, status int, body []byte, res forge.ExecResult) error {
	stderr := strings.TrimSpace(string(res.Stderr))
	apiMsg := firstNonEmpty(extractGLABMessage(body), extractGLABMessage(res.Stdout))
	detail := firstNonEmpty(apiMsg, stderr)
	combined := strings.ToLower(stderr + " " + apiMsg + " " + string(body))

	if status == 0 {
		if m := httpCodeRe.FindStringSubmatch(stderr + " " + string(body)); len(m) == 2 {
			status, _ = strconv.Atoi(m[1])
		} else if m := bare4xx5xxRe.FindStringSubmatch(stderr + " " + apiMsg); len(m) == 2 {
			status, _ = strconv.Atoi(m[1])
		}
	}
	wrap := func(err error) error { return glabAPIError{status: status, msg: combined, err: err} }

	if hasGLABAuthHint(combined) {
		return wrap(errcode.New(errcode.ErrForgeAuth, fmt.Sprintf("glab CLI not authenticated for %s: %s", path, detail)))
	}
	switch status {
	case 401:
		return wrap(errcode.New(errcode.ErrForgeAuth, fmt.Sprintf("unauthorized (HTTP 401) calling %s: %s", path, detail)))
	case 403:
		if strings.Contains(combined, "rate limit") || strings.Contains(combined, "too many requests") || strings.Contains(combined, "retry later") {
			return wrap(forge.MarkTransient(errcode.New(errcode.ErrForgeUnavailable, fmt.Sprintf("GitLab API rate limit (HTTP 403) on %s: %s", path, detail))))
		}
		return wrap(errcode.New(errcode.ErrForgeAuth, fmt.Sprintf("insufficient permissions (HTTP 403) on %s: %s", path, detail)))
	case 404:
		return wrap(errcode.New(errcode.ErrForgeNotFound, fmt.Sprintf("resource not found (HTTP 404) at %s: %s", path, detail)))
	case 400, 405, 406, 409, 422:
		return wrap(errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("GitLab API rejected request (HTTP %d) on %s: %s", status, path, detail)))
	case 429, 500, 501, 502, 503, 504:
		return wrap(forge.MarkTransient(errcode.New(errcode.ErrForgeUnavailable, fmt.Sprintf("transient GitLab API error (HTTP %d) on %s: %s", status, path, detail))))
	}
	return wrap(forge.MarkTransient(errcode.New(errcode.ErrForgeUnavailable, fmt.Sprintf("glab api %s failed (exit %d): %s", path, res.ExitCode, detail))))
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func firstValidSHA40(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); forge.IsValidSHA40(s) {
			return s
		}
	}
	return ""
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

func paginateArray[T any](ctx context.Context, c *Client, path string, baseQuery url.Values) (all []T, incomplete bool, err error) {
	limit := c.maxPages()
	expectedTotal := 0
	converged := false
	for page := 1; page <= limit; page++ {
		q := make(url.Values, len(baseQuery)+2)
		for k, vs := range baseQuery {
			q[k] = append([]string(nil), vs...)
		}
		q.Set("per_page", strconv.Itoa(perPage))
		q.Set("page", strconv.Itoa(page))
		body, hdrs, aErr := c.apiCall(ctx, "GET", path, q, nil)
		if aErr != nil {
			return all, false, aErr
		}
		items, dErr := decodeJSONArray[T](body, path)
		if dErr != nil {
			return all, false, dErr
		}
		if xtRaw := strings.TrimSpace(hdrs["x-total"]); xtRaw != "" {
			xt, pErr := strconv.Atoi(xtRaw)
			if pErr != nil || xt < 0 {
				return all, true, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("invalid X-Total header %q from %s", xtRaw, path))
			}
			if xt > expectedTotal {
				expectedTotal = xt
			}
		}
		all = append(all, items...)
		if strings.TrimSpace(hdrs["x-next-page"]) == "" && len(items) < perPage {
			converged = true
			break
		}
	}
	if !converged {
		return all, true, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("pagination on %s exceeded safety limit (%d pages)", path, limit))
	}
	if expectedTotal > 0 && len(all) < expectedTotal {
		return all, true, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("truncated pagination on %s: received %d < X-Total %d", path, len(all), expectedTotal))
	}
	return all, false, nil
}

type glPipeline struct {
	ID        int64  `json:"id"`
	ProjectID int64  `json:"project_id"`
	SHA       string `json:"sha"`
	Ref       string `json:"ref"`
	Status    string `json:"status"`
	Source    string `json:"source"`
	WebURL    string `json:"web_url"`
}

type glMergeRequest struct {
	IID                 int         `json:"iid"`
	State               string      `json:"state"`
	Draft               bool        `json:"draft"`
	WorkInProgress      bool        `json:"work_in_progress"`
	Title               string      `json:"title"`
	Description         string      `json:"description"`
	SHA                 string      `json:"sha"`
	SourceBranch        string      `json:"source_branch"`
	TargetBranch        string      `json:"target_branch"`
	SourceProjectID     int64       `json:"source_project_id"`
	TargetProjectID     int64       `json:"target_project_id"`
	MergeCommitSHA      string      `json:"merge_commit_sha"`
	SquashCommitSHA     string      `json:"squash_commit_sha"`
	HasConflicts        bool        `json:"has_conflicts"`
	DetailedMergeStatus string      `json:"detailed_merge_status"`
	CreatedAt           time.Time   `json:"created_at"`
	WebURL              string      `json:"web_url"`
	HeadPipeline        *glPipeline `json:"head_pipeline"`
	DiffRefs            *struct {
		HeadSHA string `json:"head_sha"`
	} `json:"diff_refs"`
}

func (mr glMergeRequest) toDomain(path string) (forge.PullRequest, error) {
	if mr.IID <= 0 {
		return forge.PullRequest{}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("invalid merge request iid %d from %s", mr.IID, path))
	}
	state, merged := "", false
	switch strings.ToLower(strings.TrimSpace(mr.State)) {
	case "opened":
		state = "open"
	case "merged":
		state, merged = "merged", true
	case "closed":
		state = "closed"
	default:
		return forge.PullRequest{}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("invalid GitLab merge request state %q from %s", mr.State, path))
	}
	diffHead := ""
	if mr.DiffRefs != nil {
		diffHead = mr.DiffRefs.HeadSHA
	}
	headSHA := firstValidSHA40(mr.SHA, diffHead)
	if headSHA == "" || strings.TrimSpace(mr.TargetBranch) == "" {
		return forge.PullRequest{}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("invalid head SHA or target_branch on %s", path))
	}
	mergeability := "unknown"
	if mr.HasConflicts || strings.EqualFold(strings.TrimSpace(mr.DetailedMergeStatus), "conflict") {
		mergeability = "conflicting"
	} else if strings.EqualFold(strings.TrimSpace(mr.DetailedMergeStatus), "mergeable") {
		mergeability = "mergeable"
	}
	return forge.PullRequest{
		Number:         mr.IID,
		State:          state,
		Draft:          mr.Draft || mr.WorkInProgress,
		Merged:         merged,
		SameRepo:       mr.SourceProjectID > 0 && mr.SourceProjectID == mr.TargetProjectID,
		Title:          mr.Title,
		Body:           mr.Description,
		HeadSHA:        headSHA,
		HeadRef:        mr.SourceBranch,
		BaseRef:        mr.TargetBranch,
		MergeCommitSHA: firstValidSHA40(mr.MergeCommitSHA, mr.SquashCommitSHA),
		Mergeability:   mergeability,
		CreatedAt:      mr.CreatedAt,
		URL:            mr.WebURL,
	}, nil
}

func decodeMR(body []byte, path string) (glMergeRequest, forge.PullRequest, error) {
	var mr glMergeRequest
	if err := json.Unmarshal(body, &mr); err != nil {
		return glMergeRequest{}, forge.PullRequest{}, errcode.Wrap(errcode.ErrForgeResponse, fmt.Sprintf("decode merge request from %s", path), err)
	}
	pull, err := mr.toDomain(path)
	if err != nil {
		return glMergeRequest{}, forge.PullRequest{}, err
	}
	return mr, pull, nil
}

func (c *Client) fetchMR(ctx context.Context, prNumber int) (glMergeRequest, forge.PullRequest, error) {
	path := fmt.Sprintf("%s/merge_requests/%d", c.projectPrefix(), prNumber)
	body, _, err := c.apiCall(ctx, "GET", path, nil, nil)
	if err != nil {
		return glMergeRequest{}, forge.PullRequest{}, err
	}
	return decodeMR(body, path)
}

// ResolvePR resolves a GitLab merge request by IID or source branch name.
func (c *Client) ResolvePR(ctx context.Context, branch string, number int) (forge.PullRequest, error) {
	if number > 0 {
		_, pull, err := c.fetchMR(ctx, number)
		return pull, err
	}
	path := c.projectPrefix() + "/merge_requests"
	mrs, _, err := paginateArray[glMergeRequest](ctx, c, path, url.Values{"state": {"all"}, "source_branch": {branch}})
	if err != nil {
		return forge.PullRequest{}, err
	}
	var bestOpen, bestOther *forge.PullRequest
	for _, raw := range mrs {
		if raw.SourceBranch != branch {
			continue
		}
		pr, err := raw.toDomain(path)
		if err != nil {
			return forge.PullRequest{}, err
		}
		if !pr.SameRepo {
			continue
		}
		if pr.State == "open" {
			if bestOpen == nil || pr.Number > bestOpen.Number {
				cp := pr
				bestOpen = &cp
			}
		} else if bestOther == nil || pr.Number > bestOther.Number {
			cp := pr
			bestOther = &cp
		}
	}
	if bestOpen != nil {
		return *bestOpen, nil
	}
	if bestOther != nil {
		return *bestOther, nil
	}
	return forge.PullRequest{}, errcode.New(errcode.ErrForgeNotFound, fmt.Sprintf("no merge request found for branch %q in %s", branch, c.Repo.Slug()))
}

// CreatePR opens a new GitLab merge request.
func (c *Client) CreatePR(ctx context.Context, in forge.CreatePRInput) (forge.PullRequest, error) {
	if strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Head) == "" || strings.TrimSpace(in.Base) == "" {
		return forge.PullRequest{}, errcode.New(errcode.ErrInvalidUsage, "CreatePR requires non-empty title, head, and base")
	}
	title := in.Title
	if in.Draft && !strings.HasPrefix(title, "Draft: ") && !strings.HasPrefix(title, "WIP: ") {
		title = "Draft: " + title
	}
	path := c.projectPrefix() + "/merge_requests"
	body, _, err := c.apiCall(ctx, "POST", path, nil, map[string]any{
		"title": title, "description": in.Body, "source_branch": in.Head, "target_branch": in.Base, "remove_source_branch": false,
	})
	if err != nil {
		return forge.PullRequest{}, err
	}
	_, pull, err := decodeMR(body, path)
	return pull, err
}

// UpdatePR updates an existing GitLab merge request.
func (c *Client) UpdatePR(ctx context.Context, prNumber int, in forge.UpdatePRInput) (forge.PullRequest, error) {
	if prNumber <= 0 {
		return forge.PullRequest{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid merge request number %d", prNumber))
	}
	payload := map[string]any{}
	if in.Title != nil {
		payload["title"] = *in.Title
	}
	if in.Body != nil {
		payload["description"] = *in.Body
	}
	if in.Base != "" {
		payload["target_branch"] = in.Base
	}
	path := fmt.Sprintf("%s/merge_requests/%d", c.projectPrefix(), prNumber)
	body, _, err := c.apiCall(ctx, "PUT", path, nil, payload)
	if err != nil {
		return forge.PullRequest{}, err
	}
	_, pull, err := decodeMR(body, path)
	return pull, err
}

// MergePR merges an open GitLab merge request pinned to HeadSHA (supports merge and squash; rejects rebase).
func (c *Client) MergePR(ctx context.Context, prNumber int, opts forge.MergePROptions) (forge.MergePRResult, error) {
	if prNumber <= 0 || !forge.IsValidSHA40(opts.HeadSHA) {
		return forge.MergePRResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid merge request %d or head SHA %q", prNumber, opts.HeadSHA))
	}
	method := firstNonEmpty(opts.Method, "merge")
	if method != "merge" && method != "squash" {
		return forge.MergePRResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("GitLab merge requests do not support --method %q (use merge or squash)", method))
	}
	payload := map[string]any{"sha": opts.HeadSHA}
	if method == "squash" {
		payload["squash"] = true
		if strings.TrimSpace(opts.CommitTitle) != "" {
			payload["squash_commit_message"] = opts.CommitTitle
		}
	} else if strings.TrimSpace(opts.CommitTitle) != "" {
		payload["merge_commit_message"] = opts.CommitTitle
	}
	path := fmt.Sprintf("%s/merge_requests/%d/merge", c.projectPrefix(), prNumber)
	body, _, err := c.apiCall(ctx, "PUT", path, nil, payload)
	if err != nil {
		return forge.MergePRResult{}, err
	}
	var mr glMergeRequest
	if err := json.Unmarshal(body, &mr); err != nil {
		return forge.MergePRResult{}, errcode.Wrap(errcode.ErrForgeResponse, fmt.Sprintf("decode merge response for !%d", prNumber), err)
	}
	if !strings.EqualFold(strings.TrimSpace(mr.State), "merged") {
		return forge.MergePRResult{}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("merge request !%d returned state=%q instead of merged", prNumber, mr.State))
	}
	return forge.MergePRResult{Merged: true, SHA: firstValidSHA40(mr.MergeCommitSHA, mr.SquashCommitSHA, mr.SHA)}, nil
}

var mrPipelineRefRe = regexp.MustCompile(`^refs/merge-requests/([1-9][0-9]*)/(head|merge|train)$`)

type glCommit struct {
	ID        string   `json:"id"`
	ParentIDs []string `json:"parent_ids"`
}

type glCommitStatus struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	SHA        string `json:"sha"`
	Ref        string `json:"ref"`
	PipelineID int64  `json:"pipeline_id"`
	TargetURL  string `json:"target_url"`
}

func mapGitLabCIStatus(raw string) (string, string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "created", "waiting_for_resource", "waiting_for_callback", "preparing", "pending", "running", "scheduled", "manual", "canceling":
		return "pending", "", nil
	case "success":
		return "completed", "success", nil
	case "failed":
		return "completed", "failure", nil
	case "canceled":
		return "completed", "cancelled", nil
	case "skipped":
		return "completed", "skipped", nil
	default:
		return "", "", errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("unknown GitLab CI status %q", raw))
	}
}

func validatePipelineIdentity(p glPipeline, path string) error {
	if p.ID <= 0 || !forge.IsValidSHA40(p.SHA) {
		return errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("invalid pipeline id/sha on %s", path))
	}
	return nil
}

func mrRefIID(ref string) (iid int, refKind string, matched bool) {
	m := mrPipelineRefRe.FindStringSubmatch(strings.TrimSpace(ref))
	if len(m) != 3 {
		return 0, "", false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, "", false
	}
	return n, m[2], true
}

func isMRPipelineStructurallyEligible(p glPipeline, mr glMergeRequest, headSHA string) bool {
	if p.ProjectID > 0 && mr.TargetProjectID > 0 && p.ProjectID != mr.TargetProjectID && p.ProjectID != mr.SourceProjectID {
		return false
	}
	ref := strings.TrimSpace(p.Ref)
	source := strings.ToLower(strings.TrimSpace(p.Source))
	refKind := ""
	if refIID, kind, matched := mrRefIID(ref); matched {
		if refIID != mr.IID {
			return false
		}
		refKind = kind
	}
	if p.SHA == headSHA {
		return true
	}
	// Reject provably non-merged-results stale pipelines (branch ref, detached head ref, or push source).
	if refKind == "head" || (ref != "" && refKind == "") || source == "push" {
		return false
	}
	return true
}

// verifySyntheticCommitForHead checks whether a different-SHA merged-results/train commit
// includes headSHA in its parent_ids. Both head_pipeline and MR pipeline fallback use this
// single helper so direct and fallback attribution never disagree.
// Returns (true, nil) when headSHA is a parent, (false, nil) for a confirmed stale merge commit
// (>=2 parents without headSHA), and an error when attribution cannot be confirmed.
func (c *Client) verifySyntheticCommitForHead(ctx context.Context, sha, headSHA string, cache map[string]bool) (bool, error) {
	if attributed, cached := cache[sha]; cached {
		return attributed, nil
	}
	path := fmt.Sprintf("%s/repository/commits/%s", c.projectPrefix(), sha)
	body, _, err := c.apiCall(ctx, "GET", path, nil, nil)
	if err != nil {
		return false, err
	}
	var cm glCommit
	if err := json.Unmarshal(body, &cm); err != nil {
		return false, errcode.Wrap(errcode.ErrForgeResponse, fmt.Sprintf("decode commit %s from %s", sha, path), err)
	}
	if cm.ID != "" && cm.ID != sha {
		return false, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("mismatched commit id %q on %s", cm.ID, path))
	}
	for _, pid := range cm.ParentIDs {
		if pid == headSHA {
			cache[sha] = true
			return true, nil
		}
	}
	if len(cm.ParentIDs) >= 2 {
		cache[sha] = false
		return false, nil
	}
	return false, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("cannot confirm whether pipeline commit %s belongs to MR head %s (parent_ids count=%d)", sha, headSHA, len(cm.ParentIDs)))
}

func pipelineToCheckItem(p glPipeline, status, conclusion string) forge.CheckItem {
	src := strings.TrimSpace(p.Source)
	name := "pipeline"
	if src != "" {
		name = "pipeline:" + src
	}
	return forge.CheckItem{
		Kind:             "pipeline",
		ID:               p.ID,
		Name:             name,
		Event:            src,
		Status:           status,
		Conclusion:       conclusion,
		HeadSHA:          p.SHA,
		CorrelatedToHead: true,
		URL:              p.WebURL,
	}
}

type pipelineGroupKey struct {
	projectID int64
	sha       string
	source    string
	ref       string
}

// selectEffectivePipelines retains the latest pipeline per independent (project, sha, source, ref)
// and returns superseded IDs only when a strictly newer pipeline shares the exact same group key.
// Different sources (including parent_pipeline children, web, schedule, push, merge_request_event)
// never discard each other solely due to a larger pipeline ID.
func selectEffectivePipelines(pipelines []glPipeline) ([]forge.CheckItem, map[int64]bool, error) {
	if len(pipelines) == 0 {
		return nil, nil, nil
	}
	type chosen struct {
		p    glPipeline
		item forge.CheckItem
	}
	byKey := make(map[pipelineGroupKey]chosen, len(pipelines))
	superseded := make(map[int64]bool)
	for _, p := range pipelines {
		ns, nc, err := mapGitLabCIStatus(p.Status)
		if err != nil {
			return nil, nil, err
		}
		key := pipelineGroupKey{
			projectID: p.ProjectID,
			sha:       p.SHA,
			source:    strings.ToLower(strings.TrimSpace(p.Source)),
			ref:       strings.TrimSpace(p.Ref),
		}
		it := pipelineToCheckItem(p, ns, nc)
		if prev, exists := byKey[key]; exists {
			if p.ID > prev.p.ID {
				superseded[prev.p.ID] = true
				byKey[key] = chosen{p: p, item: it}
			} else if p.ID < prev.p.ID {
				superseded[p.ID] = true
			}
		} else {
			byKey[key] = chosen{p: p, item: it}
		}
	}
	items := make([]forge.CheckItem, 0, len(byKey))
	for _, c := range byKey {
		items = append(items, c.item)
	}
	return items, superseded, nil
}

func sortCheckItems(checks []forge.CheckItem) {
	sort.Slice(checks, func(i, j int) bool {
		if checks[i].Kind != checks[j].Kind {
			return checks[i].Kind < checks[j].Kind
		}
		if checks[i].Name != checks[j].Name {
			return checks[i].Name < checks[j].Name
		}
		return checks[i].ID < checks[j].ID
	})
}

func (c *Client) fetchMRPipelines(ctx context.Context, mr glMergeRequest, headSHA string, rawStatuses []glCommitStatus) ([]forge.CheckItem, map[int64]bool, error) {
	type sourceRefKey struct {
		projectID int64
		source    string
		ref       string
	}
	srkOf := func(p glPipeline) sourceRefKey {
		return sourceRefKey{
			projectID: p.ProjectID,
			source:    strings.ToLower(strings.TrimSpace(p.Source)),
			ref:       strings.TrimSpace(p.Ref),
		}
	}

	commitCache := make(map[string]bool)
	var candidates []glPipeline
	latestSynthetic := make(map[sourceRefKey]glPipeline)

	if mr.HeadPipeline != nil {
		mrPath := fmt.Sprintf("%s/merge_requests/%d", c.projectPrefix(), mr.IID)
		if err := validatePipelineIdentity(*mr.HeadPipeline, mrPath); err != nil {
			return nil, nil, err
		}
		if _, _, err := mapGitLabCIStatus(mr.HeadPipeline.Status); err != nil {
			return nil, nil, err
		}
		if isMRPipelineStructurallyEligible(*mr.HeadPipeline, mr, headSHA) {
			attributed := mr.HeadPipeline.SHA == headSHA
			if !attributed {
				var vErr error
				attributed, vErr = c.verifySyntheticCommitForHead(ctx, mr.HeadPipeline.SHA, headSHA, commitCache)
				if vErr != nil {
					return nil, nil, vErr
				}
			}
			if attributed {
				isChild := strings.EqualFold(strings.TrimSpace(mr.HeadPipeline.Source), "parent_pipeline")
				hasOtherPipelineStatus := false
				for _, st := range rawStatuses {
					if refIID, _, matched := mrRefIID(st.Ref); matched && refIID != mr.IID {
						continue
					}
					if st.PipelineID > 0 && st.PipelineID != mr.HeadPipeline.ID {
						hasOtherPipelineStatus = true
						break
					}
				}
				if !isChild && !hasOtherPipelineStatus {
					items, superseded, err := selectEffectivePipelines([]glPipeline{*mr.HeadPipeline})
					return items, superseded, err
				}
				if mr.HeadPipeline.SHA == headSHA {
					candidates = append(candidates, *mr.HeadPipeline)
				} else {
					// Seed the synthetic (project, source, ref) race so older generations in the list cannot beat or trigger GETs behind head_pipeline.
					latestSynthetic[srkOf(*mr.HeadPipeline)] = *mr.HeadPipeline
				}
				// Still fetch MR pipelines list to disambiguate child or other pipeline_id statuses.
			}
		}
	}

	path := fmt.Sprintf("%s/merge_requests/%d/pipelines", c.projectPrefix(), mr.IID)
	rawPipes, _, err := paginateArray[glPipeline](ctx, c, path, nil)
	if err != nil {
		return nil, nil, err
	}
	seenID := make(map[int64]bool, len(candidates))
	for _, p := range candidates {
		seenID[p.ID] = true
	}

	// Same-SHA pipelines are added directly; for different-SHA merged-results/train candidates,
	// pick only the latest (highest ID) per (project, source, ref) to avoid unbounded per-item commit lookups.
	for _, p := range rawPipes {
		if err := validatePipelineIdentity(p, path); err != nil {
			return nil, nil, err
		}
		if seenID[p.ID] || !isMRPipelineStructurallyEligible(p, mr, headSHA) {
			continue
		}
		if p.SHA == headSHA {
			seenID[p.ID] = true
			candidates = append(candidates, p)
			continue
		}
		srk := srkOf(p)
		if prev, ok := latestSynthetic[srk]; !ok || p.ID > prev.ID {
			latestSynthetic[srk] = p
		}
	}

	synKeys := make([]sourceRefKey, 0, len(latestSynthetic))
	for k := range latestSynthetic {
		synKeys = append(synKeys, k)
	}
	sort.Slice(synKeys, func(i, j int) bool {
		if synKeys[i].projectID != synKeys[j].projectID {
			return synKeys[i].projectID < synKeys[j].projectID
		}
		if synKeys[i].source != synKeys[j].source {
			return synKeys[i].source < synKeys[j].source
		}
		return synKeys[i].ref < synKeys[j].ref
	})
	for _, k := range synKeys {
		p := latestSynthetic[k]
		if seenID[p.ID] {
			continue
		}
		attributed, vErr := c.verifySyntheticCommitForHead(ctx, p.SHA, headSHA, commitCache)
		if vErr != nil {
			return nil, nil, vErr
		}
		if attributed {
			seenID[p.ID] = true
			candidates = append(candidates, p)
		}
	}
	return selectEffectivePipelines(candidates)
}

func (c *Client) fetchRawCommitStatuses(ctx context.Context, targetSHA string) ([]glCommitStatus, string, error) {
	if !forge.IsValidSHA40(targetSHA) {
		return nil, "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid commit SHA %q", targetSHA))
	}
	path := fmt.Sprintf("%s/repository/commits/%s/statuses", c.projectPrefix(), targetSHA)
	rawStatuses, _, err := paginateArray[glCommitStatus](ctx, c, path, nil)
	if err != nil {
		return nil, path, err
	}
	return rawStatuses, path, nil
}

func filterCommitStatuses(rawStatuses []glCommitStatus, targetSHA, path string, mrIID int, supersededPipelineIDs map[int64]bool) ([]forge.CheckItem, error) {
	type statusKey struct {
		name       string
		pipelineID int64
	}
	latest := make(map[statusKey]forge.CheckItem, len(rawStatuses))
	for _, st := range rawStatuses {
		if strings.TrimSpace(st.Name) == "" || (st.SHA != "" && st.SHA != targetSHA) {
			return nil, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("invalid commit status name/sha on %s", path))
		}
		if mrIID > 0 {
			if refIID, _, matched := mrRefIID(st.Ref); matched && refIID != mrIID {
				continue
			}
		}
		if st.PipelineID > 0 && supersededPipelineIDs[st.PipelineID] {
			continue
		}
		ns, nc, mErr := mapGitLabCIStatus(st.Status)
		if mErr != nil {
			return nil, mErr
		}
		it := forge.CheckItem{Kind: "commit_status", ID: st.ID, Name: st.Name, Status: ns, Conclusion: nc, HeadSHA: targetSHA, CorrelatedToHead: true, URL: st.TargetURL}
		key := statusKey{name: st.Name, pipelineID: st.PipelineID}
		if prev, exists := latest[key]; !exists || st.ID > prev.ID {
			latest[key] = it
		}
	}
	checks := make([]forge.CheckItem, 0, len(latest))
	for _, it := range latest {
		checks = append(checks, it)
	}
	return checks, nil
}

type glNote struct {
	ID     int64 `json:"id"`
	System bool  `json:"system"`
	Author struct {
		Username string `json:"username"`
	} `json:"author"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// FetchSnapshot retrieves the MR details, attributable pipelines merged with exact-SHA commit statuses, and non-system notes.
func (c *Client) FetchSnapshot(ctx context.Context, prNumber int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
	if prNumber <= 0 {
		return forge.PRSnapshot{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid merge request number %d", prNumber))
	}
	mr, pull, err := c.fetchMR(ctx, prNumber)
	if err != nil {
		return forge.PRSnapshot{}, err
	}
	rawStatuses, statusPath, err := c.fetchRawCommitStatuses(ctx, pull.HeadSHA)
	if err != nil {
		return forge.PRSnapshot{}, err
	}
	pipeChecks, superseded, err := c.fetchMRPipelines(ctx, mr, pull.HeadSHA, rawStatuses)
	if err != nil {
		return forge.PRSnapshot{}, err
	}
	statusChecks, err := filterCommitStatuses(rawStatuses, pull.HeadSHA, statusPath, mr.IID, superseded)
	if err != nil {
		return forge.PRSnapshot{}, err
	}
	checks := make([]forge.CheckItem, 0, len(pipeChecks)+len(statusChecks))
	checks = append(checks, pipeChecks...)
	checks = append(checks, statusChecks...)
	sortCheckItems(checks)
	rawNotes, _, err := paginateArray[glNote](ctx, c, fmt.Sprintf("%s/merge_requests/%d/notes", c.projectPrefix(), prNumber), nil)
	if err != nil {
		return forge.PRSnapshot{}, err
	}
	comments := make([]forge.Comment, 0, len(rawNotes))
	for _, n := range rawNotes {
		if n.System || strings.TrimSpace(n.Body) == "" {
			continue
		}
		ts := n.UpdatedAt
		if ts.IsZero() {
			ts = n.CreatedAt
		}
		comments = append(comments, forge.Comment{
			Kind: "note", ID: n.ID, Author: n.Author.Username, Body: n.Body,
			UpdatedAt: ts, Version: fmt.Sprintf("note:%d:%s", n.ID, ts.UTC().Format(time.RFC3339)),
		})
	}
	sort.Slice(comments, func(i, j int) bool {
		if !comments[i].UpdatedAt.Equal(comments[j].UpdatedAt) {
			return comments[i].UpdatedAt.Before(comments[j].UpdatedAt)
		}
		return comments[i].ID < comments[j].ID
	})
	return forge.PRSnapshot{Pull: pull, Checks: checks, Comments: comments}, nil
}

// FetchCommitChecks retrieves exact-SHA pipelines merged with commit statuses for release/support publish gates.
func (c *Client) FetchCommitChecks(ctx context.Context, commitSHA string) (forge.CommitCheckSummary, error) {
	if !forge.IsValidSHA40(commitSHA) {
		return forge.CommitCheckSummary{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid commit SHA %q", commitSHA))
	}
	path := c.projectPrefix() + "/pipelines"
	rawPipes, _, err := paginateArray[glPipeline](ctx, c, path, url.Values{"sha": {commitSHA}})
	if err != nil {
		return forge.CommitCheckSummary{}, err
	}
	for _, p := range rawPipes {
		if err := validatePipelineIdentity(p, path); err != nil || p.SHA != commitSHA {
			return forge.CommitCheckSummary{}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("invalid or mismatched pipeline sha on %s", path))
		}
	}
	pipeChecks, superseded, err := selectEffectivePipelines(rawPipes)
	if err != nil {
		return forge.CommitCheckSummary{}, err
	}
	rawStatuses, statusPath, err := c.fetchRawCommitStatuses(ctx, commitSHA)
	if err != nil {
		return forge.CommitCheckSummary{}, err
	}
	statusChecks, err := filterCommitStatuses(rawStatuses, commitSHA, statusPath, 0, superseded)
	if err != nil {
		return forge.CommitCheckSummary{}, err
	}
	checks := make([]forge.CheckItem, 0, len(pipeChecks)+len(statusChecks))
	checks = append(checks, pipeChecks...)
	checks = append(checks, statusChecks...)
	sortCheckItems(checks)
	var hasPending bool
	var failures []forge.CheckItem
	for _, it := range checks {
		if it.Status != "completed" {
			hasPending = true
		} else if it.Conclusion != "success" {
			failures = append(failures, it)
		}
	}
	return forge.CommitCheckSummary{HeadSHA: commitSHA, Checks: checks, HasPending: hasPending, Failures: failures}, nil
}
