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

var (
	ghIssueRefRe   = regexp.MustCompile(`(?i)(?:([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+))?#([1-9][0-9]*)`)
	ghAutoCloseRe  = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\b\s*:?\s*(?:([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+))?#([1-9][0-9]*)`)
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

type ghNodeList[T any] struct {
	Present bool
	Items   []T
}

func (l *ghNodeList[T]) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		l.Present = false
		l.Items = nil
		return nil
	}
	l.Present = true
	if trimmed[0] == '[' {
		var items []T
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return err
		}
		l.Items = items
		return nil
	}
	var conn struct {
		Nodes []T `json:"nodes"`
	}
	if err := json.Unmarshal(trimmed, &conn); err != nil {
		return err
	}
	l.Items = conn.Nodes
	return nil
}

type ghRepoMeta struct {
	ID                    string                       `json:"id"`
	ViewerCanCreateIssues *bool                        `json:"viewerCanCreateIssues"`
	PlanningStatuses      ghNodeList[ghPlanningStatus] `json:"planningStatuses"`
	IssueTypes            ghNodeList[ghIssueType]      `json:"issueTypes"`
}

func (m ghRepoMeta) statusIDByName(name string) (string, bool) {
	if !m.PlanningStatuses.Present {
		return "", false
	}
	for _, s := range m.PlanningStatuses.Items {
		if strings.EqualFold(strings.TrimSpace(s.Name), name) && s.ID != "" {
			return s.ID, true
		}
	}
	return "", false
}

func (m ghRepoMeta) enabledIssueTypeIDByName(name string) (string, bool) {
	if !m.IssueTypes.Present {
		return "", false
	}
	for _, it := range m.IssueTypes.Items {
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

const repoMetaQuery = `query($owner: String!, $name: String!) {
  repository(owner: $owner, name: $name) {
    id
    viewerCanCreateIssues
    planningStatuses(first: 20) { nodes { id name category { key } } }
    issueTypes(first: 20) { nodes { id name isEnabled } }
  }
}`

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
	Number int               `json:"number"`
	Title  string            `json:"title"`
	State  string            `json:"state"`
	URL    string            `json:"url"`
	Status *ghPlanningStatus `json:"status"`
}

type ghRelatedConn struct {
	TotalCount int             `json:"totalCount"`
	PageInfo   ghPageInfo      `json:"pageInfo"`
	Nodes      []ghRelatedNode `json:"nodes"`
}

type ghIssueNode struct {
	ID                 string            `json:"id"`
	Number             int               `json:"number"`
	Title              string            `json:"title"`
	Body               string            `json:"body"`
	State              string            `json:"state"`
	StateReason        string            `json:"stateReason"`
	URL                string            `json:"url"`
	UpdatedAt          time.Time         `json:"updatedAt"`
	Status             *ghPlanningStatus `json:"status"`
	IssueType          *ghIssueType      `json:"issueType"`
	ViewerCanUpdate    *bool             `json:"viewerCanUpdate"`
	ViewerCanSetStatus *bool             `json:"viewerCanSetStatus"`
	ViewerCanType      *bool             `json:"viewerCanType"`
	ViewerCanClose     *bool             `json:"viewerCanClose"`
	BlockedBy          *ghRelatedConn    `json:"blockedBy"`
	SubIssues          *ghRelatedConn    `json:"subIssues"`
}

const getIssueQuery = `query($owner: String!, $name: String!, $number: Int!, $relFirst: Int!) {
  repository(owner: $owner, name: $name) {
    planningStatuses(first: 20) { nodes { id name category { key } } }
    issueTypes(first: 20) { nodes { id name isEnabled } }
    issue(number: $number) {
      id number title body state stateReason url updatedAt
      status { id name category { key } }
      issueType { id name isEnabled }
      viewerCanUpdate viewerCanSetStatus viewerCanType viewerCanClose
      blockedBy(first: $relFirst) {
        totalCount
        pageInfo { hasNextPage endCursor }
        nodes { number title state url status { id name } }
      }
      subIssues(first: $relFirst) {
        totalCount
        pageInfo { hasNextPage endCursor }
        nodes { number title state url status { id name } }
      }
    }
  }
}`

const issueBlockedByPageQuery = `query($owner: String!, $name: String!, $number: Int!, $first: Int!, $after: String) {
  repository(owner: $owner, name: $name) {
    issue(number: $number) {
      blockedBy(first: $first, after: $after) {
        totalCount
        pageInfo { hasNextPage endCursor }
        nodes { number title state url status { id name } }
      }
    }
  }
}`

const issueSubIssuesPageQuery = `query($owner: String!, $name: String!, $number: Int!, $first: Int!, $after: String) {
  repository(owner: $owner, name: $name) {
    issue(number: $number) {
      subIssues(first: $first, after: $after) {
        totalCount
        pageInfo { hasNextPage endCursor }
        nodes { number title state url status { id name } }
      }
    }
  }
}`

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
	t := strings.TrimSpace(title)
	switch {
	case strings.HasPrefix(t, "[Jot] "):
		return forge.KindJot
	case strings.HasPrefix(t, "[Bug] "):
		return forge.KindBug
	case strings.HasPrefix(t, "[FINAL] ") || strings.HasPrefix(t, "[RFC v"):
		return forge.KindPRP
	default:
		return ""
	}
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

func (c *Client) finishRelatedPages(
	ctx context.Context,
	number int,
	kind string,
	firstConn *ghRelatedConn,
) ([]forge.BlockerRef, bool, error) {
	if firstConn == nil {
		return nil, true, nil
	}
	var all []ghRelatedNode
	all = append(all, firstConn.Nodes...)
	expected := firstConn.TotalCount
	hasNext := firstConn.PageInfo.HasNextPage
	cursor := firstConn.PageInfo.EndCursor
	limit := c.maxPages()

	q := issueBlockedByPageQuery
	if kind == "subIssues" {
		q = issueSubIssuesPageQuery
	}

	for page := 2; hasNext && page <= limit; page++ {
		if cursor == "" {
			return nil, false, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("issue #%d %s pagination missing endCursor while hasNextPage=true", number, kind))
		}
		var resp struct {
			Repository *struct {
				Issue *struct {
					BlockedBy *ghRelatedConn `json:"blockedBy"`
					SubIssues *ghRelatedConn `json:"subIssues"`
				} `json:"issue"`
			} `json:"repository"`
		}
		if err := c.apiGraphQL(ctx, q, map[string]any{
			"owner":  c.Repo.Owner,
			"name":   c.Repo.Name,
			"number": number,
			"first":  ghGraphQLBatch,
			"after":  cursor,
		}, &resp); err != nil {
			return nil, false, err
		}
		var conn *ghRelatedConn
		if resp.Repository != nil && resp.Repository.Issue != nil {
			if kind == "subIssues" {
				conn = resp.Repository.Issue.SubIssues
			} else {
				conn = resp.Repository.Issue.BlockedBy
			}
		}
		if conn == nil {
			return nil, false, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("missing %s page %d for issue #%d", kind, page, number))
		}
		all = append(all, conn.Nodes...)
		if conn.TotalCount > expected {
			expected = conn.TotalCount
		}
		hasNext = conn.PageInfo.HasNextPage
		cursor = conn.PageInfo.EndCursor
	}

	refs := make([]forge.BlockerRef, 0, len(all))
	for _, n := range all {
		st := ""
		if n.Status != nil {
			st = n.Status.Name
		}
		state := strings.ToLower(strings.TrimSpace(n.State))
		if state == "" {
			state = "open"
		}
		refs = append(refs, forge.BlockerRef{
			ID:     fmt.Sprintf("#%d", n.Number),
			Number: n.Number,
			Title:  n.Title,
			State:  state,
			Status: normalizeGitHubStatus(st),
			URL:    n.URL,
		})
	}
	if hasNext {
		return refs, false, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("issue #%d %s pagination exceeded limit (%d pages)", number, kind, limit))
	}
	if len(all) < expected {
		return refs, false, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("issue #%d %s pagination truncated: received %d < totalCount %d", number, kind, len(all), expected))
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
			PlanningStatuses ghNodeList[ghPlanningStatus] `json:"planningStatuses"`
			IssueTypes       ghNodeList[ghIssueType]      `json:"issueTypes"`
			Issue            *ghIssueNode                 `json:"issue"`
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
	hasStatuses := resp.Repository.PlanningStatuses.Present && len(resp.Repository.PlanningStatuses.Items) > 0
	hasTypes := resp.Repository.IssueTypes.Present && len(resp.Repository.IssueTypes.Items) > 0
	return c.convertIssueNode(ctx, *resp.Repository.Issue, hasStatuses, hasTypes)
}

const listIssuesQuery = `query($owner: String!, $name: String!, $states: [IssueState!], $first: Int!, $after: String, $relFirst: Int!) {
  repository(owner: $owner, name: $name) {
    viewerCanCreateIssues
    planningStatuses(first: 20) { nodes { id name category { key } } }
    issueTypes(first: 20) { nodes { id name isEnabled } }
    issues(states: $states, first: $first, after: $after, orderBy: {field: UPDATED_AT, direction: DESC}) {
      totalCount
      pageInfo { hasNextPage endCursor }
      nodes {
        id number title body state stateReason url updatedAt
        status { id name category { key } }
        issueType { id name isEnabled }
        viewerCanUpdate viewerCanSetStatus viewerCanType viewerCanClose
        blockedBy(first: $relFirst) {
          totalCount
          pageInfo { hasNextPage endCursor }
          nodes { number title state url status { id name } }
        }
        subIssues(first: $relFirst) {
          totalCount
          pageInfo { hasNextPage endCursor }
          nodes { number title state url status { id name } }
        }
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

	limit := c.maxPages()
	var (
		all         []forge.WorkItem
		expected    int
		hasNext     = true
		cursor      any
		caps        forge.WorkItemCapabilities
		degraded    bool
		warnings    []string
		hasStatuses bool
		hasTypes    bool
		subIncomp   error
	)

	for page := 1; hasNext && page <= limit; page++ {
		var resp struct {
			Repository *struct {
				ViewerCanCreateIssues *bool                        `json:"viewerCanCreateIssues"`
				PlanningStatuses      ghNodeList[ghPlanningStatus] `json:"planningStatuses"`
				IssueTypes            ghNodeList[ghIssueType]      `json:"issueTypes"`
				Issues                *struct {
					TotalCount int           `json:"totalCount"`
					PageInfo   ghPageInfo    `json:"pageInfo"`
					Nodes      []ghIssueNode `json:"nodes"`
				} `json:"issues"`
			} `json:"repository"`
		}
		if err := c.apiGraphQL(ctx, listIssuesQuery, map[string]any{
			"owner":    c.Repo.Owner,
			"name":     c.Repo.Name,
			"states":   states,
			"first":    ghGraphQLBatch,
			"after":    cursor,
			"relFirst": ghGraphQLBatch,
		}, &resp); err != nil {
			return forge.ListWorkItemsResult{SyncState: forge.SyncUnsynced}, err
		}
		if resp.Repository == nil || resp.Repository.Issues == nil {
			return forge.ListWorkItemsResult{SyncState: forge.SyncUnsynced}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("missing issues connection for %s", c.Repo.Slug()))
		}
		if page == 1 {
			hasStatuses = resp.Repository.PlanningStatuses.Present && len(resp.Repository.PlanningStatuses.Items) > 0
			hasTypes = resp.Repository.IssueTypes.Present && len(resp.Repository.IssueTypes.Items) > 0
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
		conn := resp.Repository.Issues
		if conn.TotalCount > expected {
			expected = conn.TotalCount
		}
		for _, node := range conn.Nodes {
			item, convErr := c.convertIssueNode(ctx, node, hasStatuses, hasTypes)
			if convErr != nil {
				if subIncomp == nil {
					subIncomp = convErr
				}
				warnings = append(warnings, convErr.Error())
			}
			all = append(all, item)
		}
		hasNext = conn.PageInfo.HasNextPage
		if hasNext {
			if conn.PageInfo.EndCursor == "" {
				err := errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("issues pagination on %s missing endCursor while hasNextPage=true", c.Repo.Slug()))
				return forge.ListWorkItemsResult{Items: all, SyncState: forge.SyncPaginationIncomplete, Degraded: degraded, Warnings: append(warnings, err.Error()), Capabilities: caps}, err
			}
			cursor = conn.PageInfo.EndCursor
		}
	}

	if hasNext {
		err := errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("issues pagination on %s exceeded limit (%d pages)", c.Repo.Slug(), limit))
		return forge.ListWorkItemsResult{Items: all, SyncState: forge.SyncPaginationIncomplete, Degraded: degraded, Warnings: append(warnings, err.Error()), Capabilities: caps}, err
	}
	if len(all) < expected {
		err := errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("issues pagination on %s truncated: received %d < totalCount %d", c.Repo.Slug(), len(all), expected))
		return forge.ListWorkItemsResult{Items: all, SyncState: forge.SyncPaginationIncomplete, Degraded: degraded, Warnings: append(warnings, err.Error()), Capabilities: caps}, err
	}
	if subIncomp != nil {
		return forge.ListWorkItemsResult{Items: all, SyncState: forge.SyncPaginationIncomplete, Degraded: degraded, Warnings: warnings, Capabilities: caps}, subIncomp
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
		name, sErr := githubStatusName(in.Status)
		if sErr != nil {
			return forge.WorkItem{}, sErr
		}
		wantStatus = in.Status
		if sid, ok := meta.statusIDByName(name); ok {
			input["statusId"] = sid
		} else {
			degraded = true
			warnings = append(warnings, fmt.Sprintf("planning status %q unavailable in %s; degraded to open/closed + title prefix", name, c.Repo.Slug()))
		}
	}
	if tn := githubIssueTypeName(in.Kind); tn != "" {
		wantIssueType = tn
		if tid, ok := meta.enabledIssueTypeIDByName(tn); ok {
			input["issueTypeId"] = tid
		} else {
			degraded = true
			warnings = append(warnings, fmt.Sprintf("enabled issue type %q unavailable in %s; degraded to title prefix", tn, c.Repo.Slug()))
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
		return item, err
	}
	item = applyReadbackChecks(item, &in.Title, wantStatus, wantIssueType, degraded, warnings)
	return item, nil
}

// UpdateWorkItem updates an existing GitHub issue using UpdateIssueInput / SetIssueStatusInput
// after checking viewer capabilities, then reads back the real state.
func (c *Client) UpdateWorkItem(ctx context.Context, id string, in forge.UpdateWorkItemInput) (forge.WorkItem, error) {
	cur, err := c.GetWorkItem(ctx, id)
	if err != nil {
		return cur, err
	}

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
			if sid, ok := meta.statusIDByName(name); ok {
				statusID = sid
			} else {
				degraded = true
				warnings = append(warnings, fmt.Sprintf("planning status %q unavailable in %s; degraded to open/closed + title prefix", name, c.Repo.Slug()))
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
				if tid, ok := meta.enabledIssueTypeIDByName(tn); ok {
					issueTypeID = tid
				} else {
					degraded = true
					warnings = append(warnings, fmt.Sprintf("enabled issue type %q unavailable in %s; degraded to title prefix", tn, c.Repo.Slug()))
				}
			}
		}
	}

	needCoreUpdate := in.Title != nil || in.Body != nil || issueTypeID != ""
	if (in.Title != nil || in.Body != nil) && !cur.Capabilities.CanUpdate {
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeAuth, fmt.Sprintf("viewer lacks viewerCanUpdate permission on %s", cur.ID))
	}

	if needCoreUpdate {
		updInput := map[string]any{"id": cur.NodeID}
		if in.Title != nil {
			updInput["title"] = *in.Title
		}
		if in.Body != nil {
			updInput["body"] = *in.Body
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
	} else {
		// Nothing writable (e.g. status-only update without viewerCanSetStatus or preview).
		return applyReadbackChecks(cur, in.Title, wantStatus, wantIssueType, degraded, warnings), nil
	}

	item, err := c.GetWorkItem(ctx, cur.ID)
	if err != nil {
		return item, err
	}
	return applyReadbackChecks(item, in.Title, wantStatus, wantIssueType, degraded, warnings), nil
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
		cur.Warnings = appendUniqueWarning(cur.Warnings, fmt.Sprintf("viewer lacks viewerCanClose permission on %s; issue not closed", cur.ID))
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
		meta, mErr := c.fetchRepoMeta(ctx)
		if mErr == nil {
			name, _ := githubStatusName(targetStatus)
			if sid, ok := meta.statusIDByName(name); ok {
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
	return applyReadbackChecks(item, nil, targetStatus, "", degraded, warnings), nil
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

	limit := c.maxPages()
	var (
		matched  []int
		received int
		expected int
		hasNext  = true
		cursor   any
	)
	for page := 1; hasNext && page <= limit; page++ {
		var resp struct {
			Repository *struct {
				PullRequests *struct {
					TotalCount int        `json:"totalCount"`
					PageInfo   ghPageInfo `json:"pageInfo"`
					Nodes      []struct {
						Number int    `json:"number"`
						Title  string `json:"title"`
						Body   string `json:"body"`
					} `json:"nodes"`
				} `json:"pullRequests"`
			} `json:"repository"`
		}
		if err := c.apiGraphQL(ctx, listOpenPRsQuery, map[string]any{
			"owner": c.Repo.Owner,
			"name":  c.Repo.Name,
			"first": ghGraphQLBatch,
			"after": cursor,
		}, &resp); err != nil {
			return forge.ReferencingPRsResult{PRNumbers: matched, SyncState: forge.SyncUnsynced}, err
		}
		if resp.Repository == nil || resp.Repository.PullRequests == nil {
			err := errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("missing pullRequests connection for %s", c.Repo.Slug()))
			return forge.ReferencingPRsResult{PRNumbers: matched, SyncState: forge.SyncUnsynced}, err
		}
		conn := resp.Repository.PullRequests
		if conn.TotalCount > expected {
			expected = conn.TotalCount
		}
		received += len(conn.Nodes)
		for _, prNode := range conn.Nodes {
			if prNode.Number <= 0 || prNode.Number == excludePR {
				continue
			}
			refs := c.ExtractReferencedWorkItems(prNode.Title + "\n" + prNode.Body)
			for _, r := range refs {
				if r == targetRef {
					matched = append(matched, prNode.Number)
					break
				}
			}
		}
		hasNext = conn.PageInfo.HasNextPage
		if hasNext {
			if conn.PageInfo.EndCursor == "" {
				err := errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("open PRs pagination on %s missing endCursor while hasNextPage=true", c.Repo.Slug()))
				return forge.ReferencingPRsResult{PRNumbers: matched, SyncState: forge.SyncPaginationIncomplete, Warnings: []string{err.Error()}}, err
			}
			cursor = conn.PageInfo.EndCursor
		}
	}

	sort.Ints(matched)
	if hasNext {
		err := errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("open PRs pagination on %s exceeded limit (%d pages)", c.Repo.Slug(), limit))
		return forge.ReferencingPRsResult{PRNumbers: matched, SyncState: forge.SyncPaginationIncomplete, Warnings: []string{err.Error()}}, err
	}
	if received < expected {
		err := errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("open PRs pagination on %s truncated: received %d < totalCount %d", c.Repo.Slug(), received, expected))
		return forge.ReferencingPRsResult{PRNumbers: matched, SyncState: forge.SyncPaginationIncomplete, Warnings: []string{err.Error()}}, err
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

// HasAutoCloseKeyword reports whether text contains a GitHub auto-closing keyword targeting itemID.
func (c *Client) HasAutoCloseKeyword(text string, itemID string) bool {
	targetNum, err := parseGitHubIssueNumber(itemID)
	if err != nil {
		return false
	}
	targetStr := strconv.Itoa(targetNum)
	repoSlug := c.Repo.Slug()
	for _, idx := range ghAutoCloseRe.FindAllStringSubmatchIndex(text, -1) {
		if len(idx) < 6 {
			continue
		}
		if idx[1] < len(text) && isDigitByte(text[idx[1]]) {
			continue
		}
		numStr := text[idx[4]:idx[5]]
		if numStr != targetStr {
			continue
		}
		if idx[2] >= 0 && idx[3] >= 0 {
			slug := text[idx[2]:idx[3]]
			if repoSlug != "/" && !strings.EqualFold(slug, repoSlug) {
				continue
			}
		}
		return true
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

func applyReadbackChecks(
	item forge.WorkItem,
	wantTitle *string,
	wantStatus forge.WorkItemStatus,
	wantIssueType string,
	degraded bool,
	warnings []string,
) forge.WorkItem {
	if degraded {
		item.Degraded = true
	}
	for _, w := range warnings {
		item.Warnings = appendUniqueWarning(item.Warnings, w)
	}
	if wantTitle != nil && item.Title != *wantTitle {
		item.Degraded = true
		item.Warnings = appendUniqueWarning(item.Warnings, fmt.Sprintf("readback title mismatch on %s: got %q, wanted %q", item.ID, item.Title, *wantTitle))
	}
	if wantStatus != "" && item.Status != wantStatus {
		item.Degraded = true
		actual := string(item.Status)
		if actual == "" {
			actual = "<unset>"
		}
		item.Warnings = appendUniqueWarning(item.Warnings, fmt.Sprintf("readback status mismatch on %s: got %q (raw %q), wanted %q", item.ID, actual, item.RawStatus, wantStatus))
	}
	if wantIssueType != "" && !strings.EqualFold(item.IssueType, wantIssueType) {
		item.Degraded = true
		actual := item.IssueType
		if actual == "" {
			actual = "<unset>"
		}
		item.Warnings = appendUniqueWarning(item.Warnings, fmt.Sprintf("readback issueType mismatch on %s: got %q, wanted %q", item.ID, actual, wantIssueType))
	}
	return item
}

func appendUniqueWarning(dst []string, w string) []string {
	if strings.TrimSpace(w) == "" {
		return dst
	}
	for _, existing := range dst {
		if existing == w {
			return dst
		}
	}
	return append(dst, w)
}
