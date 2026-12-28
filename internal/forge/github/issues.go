package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
)

var _ forge.WorkItemClient = (*Client)(nil)
var _ forge.AutoCloseFinder = (*Client)(nil)

var (
	ghIssueRefRe   = regexp.MustCompile(`(?i)(?:([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+))?#([1-9][0-9]*)`)
	ghAutoCloseRe  = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\b\s*:?\s*(?:([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)#([1-9][0-9]*)|#([1-9][0-9]*)|https?://([^/\s?#]+)/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)/issues/([1-9][0-9]*))`)
	ghGraphQLBatch = 50
)

type graphQLError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
}

type graphQLEnvelope struct {
	Data   json.RawMessage `json:"data"`
	Errors []graphQLError  `json:"errors"`
}

func (c *Client) apiGraphQL(ctx context.Context, query string, variables map[string]any, dst any) error {
	payload := map[string]any{"query": query}
	if len(variables) > 0 {
		payload["variables"] = variables
	}
	raw, err := c.apiJSON(ctx, "POST", "graphql", payload)
	if err != nil {
		return err
	}
	var env graphQLEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return errcode.Wrap(errcode.ErrForgeResponse, "decode GitHub GraphQL response", err)
	}
	if len(env.Errors) > 0 {
		return classifyGraphQLErrors(env.Errors)
	}
	trimmed := bytes.TrimSpace(env.Data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return errcode.New(errcode.ErrForgeResponse, "empty data in GitHub GraphQL response")
	}
	if dst != nil {
		if err := json.Unmarshal(trimmed, dst); err != nil {
			return errcode.Wrap(errcode.ErrForgeResponse, "decode GitHub GraphQL data", err)
		}
	}
	return nil
}

func classifyGraphQLErrors(errs []graphQLError) error {
	msgs := make([]string, 0, len(errs))
	for _, e := range errs {
		m := strings.TrimSpace(e.Message)
		if m != "" {
			msgs = append(msgs, m)
		}
		typ := strings.ToUpper(strings.TrimSpace(e.Type))
		low := strings.ToLower(m)
		if typ == "FORBIDDEN" || typ == "UNAUTHORIZED" || strings.Contains(low, "permission") || strings.Contains(low, "forbidden") {
			return errcode.New(errcode.ErrForgeAuth, fmt.Sprintf("GitHub GraphQL authorization error: %s", strings.Join(msgs, "; ")))
		}
		if typ == "NOT_FOUND" || strings.Contains(low, "could not resolve to an issue") || strings.Contains(low, "not found") {
			return errcode.New(errcode.ErrForgeNotFound, fmt.Sprintf("GitHub GraphQL resource not found: %s", strings.Join(msgs, "; ")))
		}
	}
	return errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("GitHub GraphQL error: %s", strings.Join(msgs, "; ")))
}

type ghPageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

type ghPlanningStatus struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Category *struct {
		Key string `json:"key"`
	} `json:"category"`
}

type ghIssueType struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	IsEnabled *bool  `json:"isEnabled"`
}

type ghNodeConn[T any] struct {
	Nodes []T `json:"nodes"`
}

type ghConn[T any] struct {
	TotalCount int        `json:"totalCount"`
	PageInfo   ghPageInfo `json:"pageInfo"`
	Nodes      []T        `json:"nodes"`
}

type ghRepoMeta struct {
	ID                    string                        `json:"id"`
	ViewerCanCreateIssues *bool                         `json:"viewerCanCreateIssues"`
	PlanningStatuses      *ghNodeConn[ghPlanningStatus] `json:"planningStatuses"`
	IssueTypes            *ghNodeConn[ghIssueType]      `json:"issueTypes"`
}

func (m ghRepoMeta) statusIDByName(name string) (string, bool) {
	if m.PlanningStatuses == nil {
		return "", false
	}
	for _, s := range m.PlanningStatuses.Nodes {
		if strings.EqualFold(strings.TrimSpace(s.Name), name) && s.ID != "" {
			return s.ID, true
		}
	}
	return "", false
}

func (m ghRepoMeta) enabledIssueTypeIDByName(name string) (string, bool) {
	if m.IssueTypes == nil {
		return "", false
	}
	for _, it := range m.IssueTypes.Nodes {
		if it.IsEnabled != nil && !*it.IsEnabled {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(it.Name), name) && it.ID != "" {
			return it.ID, true
		}
	}
	return "", false
}

func boolOrTrue(b *bool) bool {
	return b == nil || *b
}

const (
	ghRepoConfigFields = `planningStatuses(first: 20) { nodes { id name category { key } } }
    issueTypes(first: 20) { nodes { id name isEnabled } }`
	ghRelatedConnFields = `totalCount
        pageInfo { hasNextPage endCursor }
        nodes { number title state url status { id name } repository { nameWithOwner } }`
	ghIssueNodeFields = `id number title body state stateReason url updatedAt
      status { id name category { key } }
      issueType { id name isEnabled }
      viewerCanUpdate viewerCanSetStatus viewerCanType viewerCanClose
      blockedBy(first: $relFirst) {
        ` + ghRelatedConnFields + `
      }
      subIssues(first: $relFirst) {
        ` + ghRelatedConnFields + `
      }`

	repoMetaQuery = `query($owner: String!, $name: String!) {
  repository(owner: $owner, name: $name) {
    id
    viewerCanCreateIssues
    ` + ghRepoConfigFields + `
  }
}`
)

func (c *Client) fetchRepoMeta(ctx context.Context) (ghRepoMeta, error) {
	var resp struct {
		Repository *ghRepoMeta `json:"repository"`
	}
	err := c.apiGraphQL(ctx, repoMetaQuery, map[string]any{
		"owner": c.Repo.Owner,
		"name":  c.Repo.Name,
	}, &resp)
	if err != nil {
		return ghRepoMeta{}, err
	}
	if resp.Repository == nil || resp.Repository.ID == "" {
		return ghRepoMeta{}, errcode.New(errcode.ErrForgeNotFound, fmt.Sprintf("repository %s not found", c.Repo.Slug()))
	}
	return *resp.Repository, nil
}

type ghRelatedNode struct {
	Number     int               `json:"number"`
	Title      string            `json:"title"`
	State      string            `json:"state"`
	URL        string            `json:"url"`
	Status     *ghPlanningStatus `json:"status"`
	Repository *struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"repository"`
}

type ghIssueNode struct {
	ID                 string                 `json:"id"`
	Number             int                    `json:"number"`
	Title              string                 `json:"title"`
	Body               string                 `json:"body"`
	State              string                 `json:"state"`
	StateReason        string                 `json:"stateReason"`
	URL                string                 `json:"url"`
	UpdatedAt          time.Time              `json:"updatedAt"`
	Status             *ghPlanningStatus      `json:"status"`
	IssueType          *ghIssueType           `json:"issueType"`
	ViewerCanUpdate    *bool                  `json:"viewerCanUpdate"`
	ViewerCanSetStatus *bool                  `json:"viewerCanSetStatus"`
	ViewerCanType      *bool                  `json:"viewerCanType"`
	ViewerCanClose     *bool                  `json:"viewerCanClose"`
	BlockedBy          *ghConn[ghRelatedNode] `json:"blockedBy"`
	SubIssues          *ghConn[ghRelatedNode] `json:"subIssues"`
}

const getIssueQuery = `query($owner: String!, $name: String!, $number: Int!, $relFirst: Int!) {
  repository(owner: $owner, name: $name) {
    ` + ghRepoConfigFields + `
    issue(number: $number) {
      ` + ghIssueNodeFields + `
    }
  }
}`

func issueRelatedPageQuery(kind string) string {
	return `query($owner: String!, $name: String!, $number: Int!, $first: Int!, $after: String) {
  repository(owner: $owner, name: $name) {
    issue(number: $number) {
      ` + kind + `(first: $first, after: $after) {
        ` + ghRelatedConnFields + `
      }
    }
  }
}`
}

func parseGitHubIssueNumber(id string) (int, error) {
	s := strings.TrimSpace(id)
	s = strings.TrimPrefix(s, "#")
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid GitHub work item id %q (expected #<number>)", id))
	}
	return n, nil
}

func normalizeGitHubStatus(raw string) forge.WorkItemStatus {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "draft":
		return forge.StatusDraft
	case "backlog", "todo":
		return forge.StatusBacklog
	case "in progress":
		return forge.StatusInProgress
	case "in review":
		return forge.StatusInReview
	case "done":
		return forge.StatusDone
	case "not planned":
		return forge.StatusNotPlanned
	case "duplicate":
		return forge.StatusDuplicate
	default:
		return ""
	}
}

func githubStatusName(st forge.WorkItemStatus) (string, error) {
	switch st {
	case forge.StatusDraft:
		return "Draft", nil
	case forge.StatusBacklog:
		return "Backlog", nil
	case forge.StatusInProgress:
		return "In progress", nil
	case forge.StatusInReview:
		return "In review", nil
	case forge.StatusDone:
		return "Done", nil
	case forge.StatusNotPlanned:
		return "Not planned", nil
	case forge.StatusDuplicate:
		return "Duplicate", nil
	default:
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unsupported work item status %q for write", st))
	}
}

func githubIssueTypeName(k forge.WorkItemKind) string {
	switch k {
	case forge.KindPRP:
		return "Feature"
	case forge.KindBug:
		return "Bug"
	default:
		return ""
	}
}

func inferKindFromGitHub(issueType string, title string) forge.WorkItemKind {
	switch strings.ToLower(strings.TrimSpace(issueType)) {
	case "feature":
		return forge.KindPRP
	case "bug":
		return forge.KindBug
	}
	return forge.InferKindFromTitle(title)
}

func normalizeGitHubState(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "open":
		return "open", nil
	case "closed":
		return "closed", nil
	default:
		return "", errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("invalid GitHub issue state %q", raw))
	}
}

func paginateGraphQL[T any](
	limit int,
	label string,
	first *ghConn[T],
	fetch func(page int, after any) (*ghConn[T], error),
) (all []T, incomplete bool, err error) {
	var (
		expected  int
		hasNext   = true
		cursor    any
		startPage = 1
	)
	if first != nil {
		all = append(all, first.Nodes...)
		expected = first.TotalCount
		hasNext = first.PageInfo.HasNextPage
		cursor = first.PageInfo.EndCursor
		startPage = 2
	}
	for page := startPage; hasNext && page <= limit; page++ {
		if page > 1 && (cursor == nil || cursor == "") {
			return all, true, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("%s pagination missing endCursor while hasNextPage=true", label))
		}
		conn, fErr := fetch(page, cursor)
		if fErr != nil {
			return all, false, fErr
		}
		if conn == nil {
			return all, false, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("missing %s connection (page %d)", label, page))
		}
		all = append(all, conn.Nodes...)
		if conn.TotalCount > expected {
			expected = conn.TotalCount
		}
		hasNext = conn.PageInfo.HasNextPage
		cursor = conn.PageInfo.EndCursor
	}
	if hasNext {
		return all, true, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("%s pagination exceeded limit (%d pages)", label, limit))
	}
	if len(all) < expected {
		return all, true, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("%s pagination truncated: received %d < totalCount %d", label, len(all), expected))
	}
	return all, false, nil
}

func (c *Client) finishRelatedPages(
	ctx context.Context,
	number int,
	kind string,
	firstConn *ghConn[ghRelatedNode],
) ([]forge.BlockerRef, bool, error) {
	if firstConn == nil {
		return nil, true, nil
	}
	q := issueRelatedPageQuery(kind)
	label := fmt.Sprintf("issue #%d %s", number, kind)
	all, _, pErr := paginateGraphQL(c.maxPages(), label, firstConn, func(_ int, after any) (*ghConn[ghRelatedNode], error) {
		var resp struct {
			Repository *struct {
				Issue *struct {
					BlockedBy *ghConn[ghRelatedNode] `json:"blockedBy"`
					SubIssues *ghConn[ghRelatedNode] `json:"subIssues"`
				} `json:"issue"`
			} `json:"repository"`
		}
		if err := c.apiGraphQL(ctx, q, map[string]any{
			"owner":  c.Repo.Owner,
			"name":   c.Repo.Name,
			"number": number,
			"first":  ghGraphQLBatch,
			"after":  after,
		}, &resp); err != nil {
			return nil, err
		}
		if resp.Repository == nil || resp.Repository.Issue == nil {
			return nil, nil
		}
		if kind == "subIssues" {
			return resp.Repository.Issue.SubIssues, nil
		}
		return resp.Repository.Issue.BlockedBy, nil
	})

	refs := make([]forge.BlockerRef, 0, len(all))
	selfSlug := c.Repo.Slug()
	for _, n := range all {
		st := ""
		if n.Status != nil {
			st = n.Status.Name
		}
		state := strings.ToLower(strings.TrimSpace(n.State))
		if state == "" {
			state = "open"
		}
		extRepo := ""
		if n.Repository != nil && strings.TrimSpace(n.Repository.NameWithOwner) != "" {
			if !strings.EqualFold(strings.TrimSpace(n.Repository.NameWithOwner), selfSlug) {
				extRepo = strings.TrimSpace(n.Repository.NameWithOwner)
			}
		} else if slug := extractGitHubRepoFromURL(n.URL); slug != "" && selfSlug != "/" && !strings.EqualFold(slug, selfSlug) {
			extRepo = slug
		}
		id := fmt.Sprintf("#%d", n.Number)
		if extRepo != "" {
			id = fmt.Sprintf("%s#%d", extRepo, n.Number)
		}
		refs = append(refs, forge.BlockerRef{
			ID:     id,
			Repo:   extRepo,
			Number: n.Number,
			Title:  n.Title,
			State:  state,
			Status: normalizeGitHubStatus(st),
			URL:    n.URL,
		})
	}
	if pErr != nil {
		return refs, false, pErr
	}
	return refs, true, nil
}

func (c *Client) convertIssueNode(
	ctx context.Context,
	node ghIssueNode,
	hasStatuses bool,
	hasTypes bool,
) (forge.WorkItem, error) {
	if node.Number <= 0 {
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("invalid GitHub issue number %d", node.Number))
	}
	state, err := normalizeGitHubState(node.State)
	if err != nil {
		return forge.WorkItem{}, err
	}

	var rawStatus, issueType string
	if node.Status != nil {
		rawStatus = strings.TrimSpace(node.Status.Name)
	}
	if node.IssueType != nil {
		issueType = strings.TrimSpace(node.IssueType.Name)
	}

	caps := forge.WorkItemCapabilities{
		HasPlanningStatuses: hasStatuses,
		HasIssueTypes:       hasTypes,
		HasDependencies:     true,
		CanUpdate:           boolOrTrue(node.ViewerCanUpdate),
		CanSetStatus:        boolOrTrue(node.ViewerCanSetStatus),
		CanSetType:          boolOrTrue(node.ViewerCanType),
		CanClose:            boolOrTrue(node.ViewerCanClose),
	}

	item := forge.WorkItem{
		ID:           fmt.Sprintf("#%d", node.Number),
		NodeID:       node.ID,
		Number:       node.Number,
		Title:        node.Title,
		Body:         node.Body,
		State:        state,
		StateReason:  strings.ToLower(strings.TrimSpace(node.StateReason)),
		Kind:         inferKindFromGitHub(issueType, node.Title),
		IssueType:    issueType,
		Status:       normalizeGitHubStatus(rawStatus),
		RawStatus:    rawStatus,
		URL:          node.URL,
		UpdatedAt:    node.UpdatedAt,
		SyncState:    forge.SyncSynced,
		Capabilities: caps,
	}

	if !hasStatuses {
		item.Degraded = true
		item.Warnings = append(item.Warnings, "repository planningStatuses unavailable; degraded to open/closed + title prefix")
	}

	blockers, bOK, bErr := c.finishRelatedPages(ctx, node.Number, "blockedBy", node.BlockedBy)
	item.BlockedBy = blockers
	subs, sOK, sErr := c.finishRelatedPages(ctx, node.Number, "subIssues", node.SubIssues)
	item.SubIssues = subs

	if !bOK || !sOK {
		item.SyncState = forge.SyncPaginationIncomplete
		item.DependencyState = forge.DepUnknown
		if bErr != nil {
			item.Warnings = append(item.Warnings, bErr.Error())
		}
		if sErr != nil {
			item.Warnings = append(item.Warnings, sErr.Error())
		}
		firstErr := bErr
		if firstErr == nil {
			firstErr = sErr
		}
		return item, firstErr
	}

	depState := forge.DepClear
	for _, b := range blockers {
		if b.State != "closed" {
			depState = forge.DepBlocked
			break
		}
	}
	item.DependencyState = depState
	return item, nil
}

// GetWorkItem fetches a single GitHub issue with planning status, issue type, capabilities, and paginated dependencies.
func (c *Client) GetWorkItem(ctx context.Context, id string) (forge.WorkItem, error) {
	num, err := parseGitHubIssueNumber(id)
	if err != nil {
		return forge.WorkItem{}, err
	}
	var resp struct {
		Repository *struct {
			PlanningStatuses *ghNodeConn[ghPlanningStatus] `json:"planningStatuses"`
			IssueTypes       *ghNodeConn[ghIssueType]      `json:"issueTypes"`
			Issue            *ghIssueNode                  `json:"issue"`
		} `json:"repository"`
	}
	if err := c.apiGraphQL(ctx, getIssueQuery, map[string]any{
		"owner":    c.Repo.Owner,
		"name":     c.Repo.Name,
		"number":   num,
		"relFirst": ghGraphQLBatch,
	}, &resp); err != nil {
		return forge.WorkItem{}, err
	}
	if resp.Repository == nil || resp.Repository.Issue == nil {
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeNotFound, fmt.Sprintf("issue #%d not found in %s", num, c.Repo.Slug()))
	}
	hasStatuses := resp.Repository.PlanningStatuses != nil && len(resp.Repository.PlanningStatuses.Nodes) > 0
	hasTypes := resp.Repository.IssueTypes != nil && len(resp.Repository.IssueTypes.Nodes) > 0
	return c.convertIssueNode(ctx, *resp.Repository.Issue, hasStatuses, hasTypes)
}

const listIssuesQuery = `query($owner: String!, $name: String!, $states: [IssueState!], $first: Int!, $after: String, $relFirst: Int!) {
  repository(owner: $owner, name: $name) {
    viewerCanCreateIssues
    ` + ghRepoConfigFields + `
    issues(states: $states, first: $first, after: $after, orderBy: {field: UPDATED_AT, direction: DESC}) {
      totalCount
      pageInfo { hasNextPage endCursor }
      nodes {
        ` + ghIssueNodeFields + `
      }
    }
  }
}`

// ListWorkItems lists repository issues with strict GraphQL pagination and totalCount verification.
func (c *Client) ListWorkItems(ctx context.Context, opts forge.ListWorkItemsOptions) (forge.ListWorkItemsResult, error) {
	var states []string
	switch strings.ToLower(strings.TrimSpace(opts.State)) {
	case "", "open":
		states = []string{"OPEN"}
	case "closed":
		states = []string{"CLOSED"}
	case "all":
		states = []string{"OPEN", "CLOSED"}
	default:
		return forge.ListWorkItemsResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid work item list state %q", opts.State))
	}

	var (
		caps        forge.WorkItemCapabilities
		degraded    bool
		warnings    []string
		hasStatuses bool
		hasTypes    bool
	)
	nodes, incomplete, pErr := paginateGraphQL(c.maxPages(), "issues on "+c.Repo.Slug(), nil, func(page int, after any) (*ghConn[ghIssueNode], error) {
		var resp struct {
			Repository *struct {
				ViewerCanCreateIssues *bool                         `json:"viewerCanCreateIssues"`
				PlanningStatuses      *ghNodeConn[ghPlanningStatus] `json:"planningStatuses"`
				IssueTypes            *ghNodeConn[ghIssueType]      `json:"issueTypes"`
				Issues                *ghConn[ghIssueNode]          `json:"issues"`
			} `json:"repository"`
		}
		if err := c.apiGraphQL(ctx, listIssuesQuery, map[string]any{
			"owner":    c.Repo.Owner,
			"name":     c.Repo.Name,
			"states":   states,
			"first":    ghGraphQLBatch,
			"after":    after,
			"relFirst": ghGraphQLBatch,
		}, &resp); err != nil {
			return nil, err
		}
		if resp.Repository == nil || resp.Repository.Issues == nil {
			return nil, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("missing issues connection for %s", c.Repo.Slug()))
		}
		if page == 1 {
			hasStatuses = resp.Repository.PlanningStatuses != nil && len(resp.Repository.PlanningStatuses.Nodes) > 0
			hasTypes = resp.Repository.IssueTypes != nil && len(resp.Repository.IssueTypes.Nodes) > 0
			caps = forge.WorkItemCapabilities{
				HasPlanningStatuses: hasStatuses,
				HasIssueTypes:       hasTypes,
				HasDependencies:     true,
				CanCreate:           boolOrTrue(resp.Repository.ViewerCanCreateIssues),
			}
			if !hasStatuses {
				degraded = true
				warnings = append(warnings, "repository planningStatuses unavailable; degraded to open/closed + title prefix")
			}
		}
		return resp.Repository.Issues, nil
	})
	if pErr != nil && !incomplete {
		return forge.ListWorkItemsResult{SyncState: forge.SyncUnsynced}, pErr
	}

	all := make([]forge.WorkItem, 0, len(nodes))
	for _, node := range nodes {
		item, convErr := c.convertIssueNode(ctx, node, hasStatuses, hasTypes)
		if convErr != nil {
			if item.ID == "" {
				return forge.ListWorkItemsResult{SyncState: forge.SyncUnsynced}, convErr
			}
			warnings = forge.AppendUniqueWarning(warnings, convErr.Error())
		}
		all = append(all, item)
	}
	if pErr != nil {
		return forge.ListWorkItemsResult{Items: all, SyncState: forge.SyncPaginationIncomplete, Degraded: degraded, Warnings: append(warnings, pErr.Error()), Capabilities: caps}, pErr
	}
	return forge.ListWorkItemsResult{
		Items:        all,
		SyncState:    forge.SyncSynced,
		Degraded:     degraded,
		Warnings:     warnings,
		Capabilities: caps,
	}, nil
}

const createIssueMutation = `mutation($input: CreateIssueInput!) {
  createIssue(input: $input) {
    issue { id number }
  }
}`

const updateIssueMutation = `mutation($input: UpdateIssueInput!) {
  updateIssue(input: $input) {
    issue { id number }
  }
}`

const setIssueStatusMutation = `mutation($input: SetIssueStatusInput!) {
  setIssueStatus(input: $input) {
    issue { id number }
  }
}`

const closeIssueMutation = `mutation($input: CloseIssueInput!) {
  closeIssue(input: $input) {
    issue { id number }
  }
}`

const addBlockedByMutation = `mutation($input: AddBlockedByInput!) {
  addBlockedBy(input: $input) {
    issue { id }
  }
}`

func extractGitHubRepoFromURL(raw string) string {
	const marker = "://"
	idx := strings.Index(raw, marker)
	if idx < 0 {
		return ""
	}
	rest := raw[idx+len(marker):]
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		return ""
	}
	parts := strings.Split(strings.Trim(rest[slash+1:], "/"), "/")
	if len(parts) >= 4 && (parts[2] == "issues" || parts[2] == "pull") {
		return parts[0] + "/" + parts[1]
	}
	return ""
}

func isGitHubDepsUnsupportedErr(err error) bool {
	code, ok := errcode.CodeOf(err)
	if !ok || code != errcode.ErrForgeResponse {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "addblockedby") &&
		(strings.Contains(low, "doesn't exist") || strings.Contains(low, "unknown field") || strings.Contains(low, "not supported") || strings.Contains(low, "unsupported"))
}

func (c *Client) resolveStatusID(meta ghRepoMeta, st forge.WorkItemStatus) (id string, warning string, err error) {
	name, err := githubStatusName(st)
	if err != nil {
		return "", "", err
	}
	if sid, ok := meta.statusIDByName(name); ok {
		return sid, "", nil
	}
	return "", fmt.Sprintf("planning status %q unavailable in %s; degraded to open/closed + title prefix", name, c.Repo.Slug()), nil
}

func (c *Client) resolveIssueTypeID(meta ghRepoMeta, kind forge.WorkItemKind) (id, typeName, warning string) {
	tn := githubIssueTypeName(kind)
	if tn == "" {
		return "", "", ""
	}
	if tid, ok := meta.enabledIssueTypeIDByName(tn); ok {
		return tid, tn, ""
	}
	return "", tn, fmt.Sprintf("enabled issue type %q unavailable in %s; degraded to title prefix", tn, c.Repo.Slug())
}

// CreateWorkItem creates a GitHub issue using dynamically resolved statusId and issueTypeId,
// then reads back the created issue to verify effective fields without faking degraded states.
func (c *Client) CreateWorkItem(ctx context.Context, in forge.CreateWorkItemInput) (forge.WorkItem, error) {
	if strings.TrimSpace(in.Title) == "" {
		return forge.WorkItem{}, errcode.New(errcode.ErrInvalidUsage, "CreateWorkItem requires a non-empty title")
	}
	meta, err := c.fetchRepoMeta(ctx)
	if err != nil {
		return forge.WorkItem{}, err
	}
	if !boolOrTrue(meta.ViewerCanCreateIssues) {
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeAuth, fmt.Sprintf("viewer lacks permission to create issues in %s", c.Repo.Slug()))
	}

	input := map[string]any{
		"repositoryId": meta.ID,
		"title":        in.Title,
	}
	if in.Body != "" {
		input["body"] = in.Body
	}

	var (
		degraded      bool
		warnings      []string
		wantStatus    forge.WorkItemStatus
		wantIssueType string
	)
	if in.Status != "" {
		wantStatus = in.Status
		sid, warn, sErr := c.resolveStatusID(meta, in.Status)
		if sErr != nil {
			return forge.WorkItem{}, sErr
		}
		if sid != "" {
			input["statusId"] = sid
		} else {
			degraded = true
			warnings = append(warnings, warn)
		}
	}
	if tid, tn, warn := c.resolveIssueTypeID(meta, in.Kind); tn != "" {
		wantIssueType = tn
		if tid != "" {
			input["issueTypeId"] = tid
		} else {
			degraded = true
			warnings = append(warnings, warn)
		}
	}

	var resp struct {
		CreateIssue *struct {
			Issue *struct {
				ID     string `json:"id"`
				Number int    `json:"number"`
			} `json:"issue"`
		} `json:"createIssue"`
	}
	if err := c.apiGraphQL(ctx, createIssueMutation, map[string]any{"input": input}, &resp); err != nil {
		return forge.WorkItem{}, err
	}
	if resp.CreateIssue == nil || resp.CreateIssue.Issue == nil || resp.CreateIssue.Issue.Number <= 0 {
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeResponse, "createIssue returned no issue number")
	}

	// Mandatory readback to observe real persisted fields (e.g. silent Draft -> Backlog fallback).
	item, err := c.GetWorkItem(ctx, fmt.Sprintf("#%d", resp.CreateIssue.Issue.Number))
	if err != nil {
		if item.ID != "" && item.SyncState != forge.SyncSynced {
			degraded = true
			warnings = forge.AppendUniqueWarning(warnings, err.Error())
			return forge.VerifyWorkItemReadback(item, &in.Title, wantStatus, wantIssueType, degraded, warnings), nil
		}
		return item, err
	}
	item = forge.VerifyWorkItemReadback(item, &in.Title, wantStatus, wantIssueType, degraded, warnings)
	return item, nil
}

// UpdateWorkItem updates an existing GitHub issue using UpdateIssueInput / SetIssueStatusInput
// after checking viewer capabilities, then reads back the real state.
func (c *Client) UpdateWorkItem(ctx context.Context, id string, in forge.UpdateWorkItemInput) (forge.WorkItem, error) {
	var (
		meta          ghRepoMeta
		metaLoaded    bool
		degraded      bool
		warnings      []string
		wantStatus    forge.WorkItemStatus
		wantIssueType string
		statusID      string
		issueTypeID   string
	)
	cur, err := c.GetWorkItem(ctx, id)
	if err != nil {
		// Allow managed provenance-only BodyTransform when ONLY sub-relations are truncated
		// and identity, body, and update capability are intact.
		if cur.ID != "" && cur.NodeID != "" && cur.SyncState != forge.SyncSynced &&
			in.Title == nil && in.Body == nil && in.Kind == nil && in.Status == nil &&
			len(in.AddBlockedBy) == 0 && in.BodyTransform != nil {
			degraded = true
			warnings = forge.AppendUniqueWarning(warnings, err.Error())
		} else {
			return cur, err
		}
	}
	loadMeta := func() error {
		if metaLoaded {
			return nil
		}
		m, mErr := c.fetchRepoMeta(ctx)
		if mErr != nil {
			return mErr
		}
		meta = m
		metaLoaded = true
		return nil
	}

	if in.Status != nil {
		name, sErr := githubStatusName(*in.Status)
		if sErr != nil {
			return forge.WorkItem{}, sErr
		}
		wantStatus = *in.Status
		if !cur.Capabilities.CanSetStatus {
			degraded = true
			warnings = append(warnings, fmt.Sprintf("viewer lacks viewerCanSetStatus on %s; status %q not written", cur.ID, name))
		} else {
			if err := loadMeta(); err != nil {
				return forge.WorkItem{}, err
			}
			sid, warn, _ := c.resolveStatusID(meta, *in.Status)
			if sid != "" {
				statusID = sid
			} else {
				degraded = true
				warnings = append(warnings, warn)
			}
		}
	}

	if in.Kind != nil {
		if tn := githubIssueTypeName(*in.Kind); tn != "" {
			wantIssueType = tn
			if !cur.Capabilities.CanSetType {
				degraded = true
				warnings = append(warnings, fmt.Sprintf("viewer lacks viewerCanType on %s; issue type %q not written", cur.ID, tn))
			} else {
				if err := loadMeta(); err != nil {
					return forge.WorkItem{}, err
				}
				tid, _, warn := c.resolveIssueTypeID(meta, *in.Kind)
				if tid != "" {
					issueTypeID = tid
				} else {
					degraded = true
					warnings = append(warnings, warn)
				}
			}
		}
	}

	var transformedBody *string
	if in.Body == nil && in.BodyTransform != nil {
		if next, ok := in.BodyTransform(cur.Body); ok && next != cur.Body {
			transformedBody = &next
		}
	}
	effBody := in.Body
	if effBody == nil {
		effBody = transformedBody
	}
	needCoreUpdate := in.Title != nil || effBody != nil || issueTypeID != ""
	if (in.Title != nil || effBody != nil) && !cur.Capabilities.CanUpdate {
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeAuth, fmt.Sprintf("viewer lacks viewerCanUpdate permission on %s", cur.ID))
	}

	addBlockers := in.AddBlockedBy
	if in.FilterBlockers != nil && len(addBlockers) > 0 {
		addBlockers = in.FilterBlockers(cur, addBlockers)
	}
	var wantBlockers []string
	var missingBlockers []string
	if len(addBlockers) > 0 {
		existingBlockers := make(map[string]bool, len(cur.BlockedBy))
		for _, b := range cur.BlockedBy {
			if b.Repo != "" {
				continue
			}
			existingBlockers[b.ID] = true
		}
		seen := make(map[string]bool, len(addBlockers))
		for _, raw := range addBlockers {
			ref := c.FormatWorkItemRef(raw)
			if ref == "" {
				return forge.WorkItem{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid GitHub blocker work item id %q", raw))
			}
			if seen[ref] {
				continue
			}
			seen[ref] = true
			wantBlockers = append(wantBlockers, ref)
			if !existingBlockers[ref] {
				missingBlockers = append(missingBlockers, ref)
			}
		}
	}

	var acceptedBlockers []string
	if len(missingBlockers) > 0 {
		if !cur.Capabilities.CanUpdate {
			degraded = true
			warnings = append(warnings, fmt.Sprintf("viewer lacks viewerCanUpdate on %s; dependencies not written", cur.ID))
		} else {
			for _, ref := range missingBlockers {
				blocker, bErr := c.GetWorkItem(ctx, ref)
				if bErr != nil {
					if code, ok := errcode.CodeOf(bErr); ok && (code == errcode.ErrForgeNotFound || code == errcode.ErrForgeAuth) {
						degraded = true
						warnings = append(warnings, fmt.Sprintf("could not resolve blocker %s for %s: %v", ref, cur.ID, bErr))
						continue
					}
					// If the blocker's identity is complete and only its own nested relations are
					// truncated, isolate per item so unrelated work items can still proceed.
					if blocker.ID != "" && blocker.NodeID != "" && blocker.SyncState != forge.SyncSynced {
						degraded = true
						warnings = append(warnings, fmt.Sprintf("blocker %s has incomplete nested relations; skipped adding dependency on %s: %v", ref, cur.ID, bErr))
						continue
					}
					return forge.WorkItem{}, bErr
				}
				if blocker.NodeID == "" {
					degraded = true
					warnings = append(warnings, fmt.Sprintf("blocker %s on %s missing GraphQL node id", ref, cur.ID))
					continue
				}
				if aErr := c.apiGraphQL(ctx, addBlockedByMutation, map[string]any{
					"input": map[string]any{
						"issueId":         cur.NodeID,
						"blockingIssueId": blocker.NodeID,
					},
				}, nil); aErr != nil {
					if code, ok := errcode.CodeOf(aErr); ok && (code == errcode.ErrForgeAuth || isGitHubDepsUnsupportedErr(aErr)) {
						degraded = true
						warnings = append(warnings, fmt.Sprintf("failed to add blocker %s on %s: %v", ref, cur.ID, aErr))
						if isGitHubDepsUnsupportedErr(aErr) {
							break
						}
						continue
					}
					return forge.WorkItem{}, aErr
				}
				acceptedBlockers = append(acceptedBlockers, ref)
			}
		}
	}

	if needCoreUpdate {
		updInput := map[string]any{"id": cur.NodeID}
		if in.Title != nil {
			updInput["title"] = *in.Title
		}
		if effBody != nil {
			updInput["body"] = *effBody
		}
		if issueTypeID != "" {
			updInput["issueTypeId"] = issueTypeID
		}
		if statusID != "" {
			updInput["statusId"] = statusID
		}
		if err := c.apiGraphQL(ctx, updateIssueMutation, map[string]any{"input": updInput}, nil); err != nil {
			return forge.WorkItem{}, err
		}
	} else if statusID != "" {
		stInput := map[string]any{
			"issueId":  cur.NodeID,
			"statusId": statusID,
		}
		if err := c.apiGraphQL(ctx, setIssueStatusMutation, map[string]any{"input": stInput}, nil); err != nil {
			return forge.WorkItem{}, err
		}
	} else if len(acceptedBlockers) == 0 {
		// Nothing writable (e.g. status-only update without viewerCanSetStatus or preview).
		out := forge.VerifyWorkItemReadback(cur, in.Title, wantStatus, wantIssueType, degraded, warnings)
		out, _ = forge.VerifyBlockersReadback(out, wantBlockers)
		return out, nil
	}

	item, err := c.GetWorkItem(ctx, cur.ID)
	if err != nil {
		if item.ID != "" && item.SyncState != forge.SyncSynced {
			degraded = true
			warnings = forge.AppendUniqueWarning(warnings, err.Error())
			out := forge.VerifyWorkItemReadback(item, in.Title, wantStatus, wantIssueType, degraded, warnings)
			out.DependencyWrites = len(acceptedBlockers)
			out.AcceptedBlockers = acceptedBlockers
			return out, nil
		}
		return item, err
	}
	out := forge.VerifyWorkItemReadback(item, in.Title, wantStatus, wantIssueType, degraded, warnings)
	out, _ = forge.VerifyBlockersReadback(out, wantBlockers)
	out.DependencyWrites = len(acceptedBlockers)
	out.AcceptedBlockers = acceptedBlockers
	return out, nil
}

// CloseWorkItem closes a GitHub issue via CloseIssueInput (and SetIssueStatusInput if needed)
// after checking viewerCanClose, then reads back the real persisted state.
func (c *Client) CloseWorkItem(ctx context.Context, id string, in forge.CloseWorkItemInput) (forge.WorkItem, error) {
	cur, err := c.GetWorkItem(ctx, id)
	if err != nil {
		return cur, err
	}
	if !cur.Capabilities.CanClose {
		cur.Degraded = true
		cur.Warnings = forge.AppendUniqueWarning(cur.Warnings, fmt.Sprintf("viewer lacks viewerCanClose permission on %s; issue not closed", cur.ID))
		return cur, nil
	}

	targetStatus := in.Status
	if targetStatus == "" {
		targetStatus = forge.StatusDone
	}
	var stateReason string
	switch targetStatus {
	case forge.StatusDone:
		stateReason = "COMPLETED"
	case forge.StatusNotPlanned:
		stateReason = "NOT_PLANNED"
	case forge.StatusDuplicate:
		stateReason = "DUPLICATE"
	default:
		return forge.WorkItem{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid close status %q (expected done, not_planned, or duplicate)", targetStatus))
	}

	var dupNodeID string
	if strings.TrimSpace(in.DuplicateOf) != "" {
		if targetStatus != forge.StatusDuplicate {
			return forge.WorkItem{}, errcode.New(errcode.ErrInvalidUsage, "--duplicate-of requires close status 'duplicate'")
		}
		dupItem, dErr := c.GetWorkItem(ctx, in.DuplicateOf)
		if dErr != nil {
			return forge.WorkItem{}, dErr
		}
		dupNodeID = dupItem.NodeID
	}

	closeInput := map[string]any{
		"issueId":     cur.NodeID,
		"stateReason": stateReason,
	}
	if dupNodeID != "" {
		closeInput["duplicateIssueId"] = dupNodeID
	}
	if err := c.apiGraphQL(ctx, closeIssueMutation, map[string]any{"input": closeInput}, nil); err != nil {
		return forge.WorkItem{}, err
	}

	item, err := c.GetWorkItem(ctx, cur.ID)
	if err != nil {
		return item, err
	}

	var (
		degraded bool
		warnings []string
	)
	if item.Status != targetStatus && item.Capabilities.HasPlanningStatuses && item.Capabilities.CanSetStatus {
		if meta, mErr := c.fetchRepoMeta(ctx); mErr == nil {
			if sid, _, _ := c.resolveStatusID(meta, targetStatus); sid != "" {
				stInput := map[string]any{"issueId": cur.NodeID, "statusId": sid}
				if dupNodeID != "" {
					stInput["duplicateIssueId"] = dupNodeID
				}
				if sErr := c.apiGraphQL(ctx, setIssueStatusMutation, map[string]any{"input": stInput}, nil); sErr == nil {
					if reRead, rErr := c.GetWorkItem(ctx, cur.ID); rErr == nil {
						item = reRead
					}
				}
			}
		}
	}
	if item.State != "closed" {
		degraded = true
		warnings = append(warnings, fmt.Sprintf("readback after closeIssue on %s still shows state=%q", cur.ID, item.State))
	}
	return forge.VerifyWorkItemReadback(item, nil, targetStatus, "", degraded, warnings), nil
}

// AddWorkItemComment appends a comment to a GitHub issue via REST stdin JSON.
func (c *Client) AddWorkItemComment(ctx context.Context, id string, body string) error {
	num, err := parseGitHubIssueNumber(id)
	if err != nil {
		return err
	}
	if strings.TrimSpace(body) == "" {
		return errcode.New(errcode.ErrInvalidUsage, "AddWorkItemComment requires a non-empty body")
	}
	path := fmt.Sprintf("%s/issues/%d/comments", c.repoPrefix(), num)
	_, err = c.apiJSON(ctx, "POST", path, map[string]string{"body": body})
	return err
}

const listOpenPRsQuery = `query($owner: String!, $name: String!, $first: Int!, $after: String) {
  repository(owner: $owner, name: $name) {
    pullRequests(states: [OPEN], first: $first, after: $after) {
      totalCount
      pageInfo { hasNextPage endCursor }
      nodes { number title body }
    }
  }
}`

// ListOpenPRsReferencing lists open PR numbers in this repository referencing itemID
// (excluding excludePR) with strict GraphQL pagination and totalCount verification.
func (c *Client) ListOpenPRsReferencing(ctx context.Context, itemID string, excludePR int) (forge.ReferencingPRsResult, error) {
	targetRef := c.FormatWorkItemRef(itemID)
	if targetRef == "" {
		return forge.ReferencingPRsResult{SyncState: forge.SyncUnsynced}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid GitHub work item id %q", itemID))
	}

	type prRefNode struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		Body   string `json:"body"`
	}
	prNodes, incomplete, pErr := paginateGraphQL(c.maxPages(), "open PRs on "+c.Repo.Slug(), nil, func(_ int, after any) (*ghConn[prRefNode], error) {
		var resp struct {
			Repository *struct {
				PullRequests *ghConn[prRefNode] `json:"pullRequests"`
			} `json:"repository"`
		}
		if err := c.apiGraphQL(ctx, listOpenPRsQuery, map[string]any{
			"owner": c.Repo.Owner,
			"name":  c.Repo.Name,
			"first": ghGraphQLBatch,
			"after": after,
		}, &resp); err != nil {
			return nil, err
		}
		if resp.Repository == nil || resp.Repository.PullRequests == nil {
			return nil, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("missing pullRequests connection for %s", c.Repo.Slug()))
		}
		return resp.Repository.PullRequests, nil
	})

	var matched []int
	for _, prNode := range prNodes {
		if prNode.Number <= 0 || prNode.Number == excludePR {
			continue
		}
		for _, r := range c.ExtractReferencedWorkItems(prNode.Title + "\n" + prNode.Body) {
			if r == targetRef {
				matched = append(matched, prNode.Number)
				break
			}
		}
	}
	sort.Ints(matched)

	if pErr != nil {
		if incomplete {
			return forge.ReferencingPRsResult{PRNumbers: matched, SyncState: forge.SyncPaginationIncomplete, Warnings: []string{pErr.Error()}}, pErr
		}
		return forge.ReferencingPRsResult{PRNumbers: matched, SyncState: forge.SyncUnsynced}, pErr
	}
	return forge.ReferencingPRsResult{
		PRNumbers: matched,
		SyncState: forge.SyncSynced,
	}, nil
}

// FormatWorkItemRef formats a GitHub issue identifier as "#<number>".
func (c *Client) FormatWorkItemRef(id string) string {
	num, err := parseGitHubIssueNumber(id)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("#%d", num)
}

func isWordIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isDigitByte(b byte) bool {
	return b >= '0' && b <= '9'
}

func insideRefSpan(spans [][]int, pos int) bool {
	for _, s := range spans {
		if pos >= s[0] && pos < s[1] {
			return true
		}
	}
	return false
}

// FindAutoCloseKeywords returns deduplicated same-repository GitHub auto-closing directives
// found in text in order of first appearance (supports #N, owner/repo#N, and full issue URLs).
func (c *Client) FindAutoCloseKeywords(text string) []forge.AutoCloseMatch {
	if text == "" {
		return nil
	}
	repoSlug := c.Repo.Slug()
	wantHost := c.Repo.Host
	if wantHost == "" {
		wantHost = "github.com"
	}
	refSpans := ghIssueRefRe.FindAllStringIndex(text, -1)
	seen := make(map[string]struct{})
	var out []forge.AutoCloseMatch
	for _, idx := range ghAutoCloseRe.FindAllStringSubmatchIndex(text, -1) {
		if len(idx) < 14 || insideRefSpan(refSpans, idx[0]) {
			continue
		}
		if idx[1] < len(text) && isDigitByte(text[idx[1]]) {
			continue
		}
		var slug, numStr string
		switch {
		case idx[2] >= 0 && idx[4] >= 0: // owner/repo#N
			slug = text[idx[2]:idx[3]]
			numStr = text[idx[4]:idx[5]]
		case idx[6] >= 0: // #N
			numStr = text[idx[6]:idx[7]]
		case idx[8] >= 0 && idx[10] >= 0 && idx[12] >= 0: // full issue URL
			host := strings.TrimPrefix(strings.ToLower(text[idx[8]:idx[9]]), "www.")
			if !strings.EqualFold(host, strings.TrimPrefix(wantHost, "www.")) {
				continue
			}
			slug = text[idx[10]:idx[11]]
			numStr = text[idx[12]:idx[13]]
		default:
			continue
		}
		if slug != "" && repoSlug != "/" && !strings.EqualFold(slug, repoSlug) {
			continue
		}
		ref := "#" + numStr
		if _, dup := seen[ref]; dup {
			continue
		}
		seen[ref] = struct{}{}
		out = append(out, forge.AutoCloseMatch{
			Ref:   ref,
			Match: strings.TrimSpace(text[idx[0]:idx[1]]),
		})
	}
	return out
}

// HasAutoCloseKeyword reports whether text contains a GitHub auto-closing keyword targeting itemID.
func (c *Client) HasAutoCloseKeyword(text string, itemID string) bool {
	targetRef := c.FormatWorkItemRef(itemID)
	if targetRef == "" {
		return false
	}
	for _, m := range c.FindAutoCloseKeywords(text) {
		if m.Ref == targetRef {
			return true
		}
	}
	return false
}

// ExtractReferencedWorkItems extracts deduplicated "#<number>" issue references from text.
func (c *Client) ExtractReferencedWorkItems(text string) []string {
	repoSlug := c.Repo.Slug()
	seen := make(map[string]struct{})
	var out []string
	for _, idx := range ghIssueRefRe.FindAllStringSubmatchIndex(text, -1) {
		if len(idx) < 6 {
			continue
		}
		if idx[0] > 0 && isWordIdentByte(text[idx[0]-1]) {
			continue
		}
		if idx[1] < len(text) && isDigitByte(text[idx[1]]) {
			continue
		}
		if idx[2] >= 0 && idx[3] >= 0 {
			slug := text[idx[2]:idx[3]]
			if repoSlug != "/" && !strings.EqualFold(slug, repoSlug) {
				continue
			}
		}
		ref := "#" + text[idx[4]:idx[5]]
		if _, dup := seen[ref]; !dup {
			seen[ref] = struct{}{}
			out = append(out, ref)
		}
	}
	return out
}
