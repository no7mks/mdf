package github

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/testutil"
)

type gqlCall struct {
	Path      string
	Query     string
	Variables map[string]any
	Body      map[string]any
}

type mockGQLRunner struct {
	calls   []gqlCall
	handler func(call gqlCall, idx int) (forge.ExecResult, error)
}

func (m *mockGQLRunner) Run(_ context.Context, _ string, _ []string, stdin []byte, name string, args ...string) (forge.ExecResult, error) {
	if name != "gh" {
		return forge.ExecResult{ExitCode: 1, Stderr: []byte("unexpected binary " + name)}, nil
	}
	path := ""
	if len(args) > 0 {
		path = args[len(args)-1]
	}
	var body map[string]any
	if len(stdin) > 0 {
		_ = json.Unmarshal(stdin, &body)
	}
	call := gqlCall{Path: path, Body: body}
	if q, ok := body["query"].(string); ok {
		call.Query = q
	}
	if vars, ok := body["variables"].(map[string]any); ok {
		call.Variables = vars
	}
	idx := len(m.calls)
	m.calls = append(m.calls, call)
	return m.handler(call, idx)
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal json: %v", err)
	}
	return b
}

func defaultPlanningStatuses() map[string]any {
	return map[string]any{
		"nodes": []map[string]any{
			{"id": "IS_DRAFT", "name": "Draft", "category": map[string]any{"key": "backlog"}},
			{"id": "IS_BACKLOG", "name": "Backlog", "category": map[string]any{"key": "backlog"}},
			{"id": "IS_TODO", "name": "Todo", "category": map[string]any{"key": "planned"}},
			{"id": "IS_INPROG", "name": "In progress", "category": map[string]any{"key": "started"}},
			{"id": "IS_INREV", "name": "In review", "category": map[string]any{"key": "started"}},
			{"id": "IS_DONE", "name": "Done", "category": map[string]any{"key": "completed"}},
			{"id": "IS_NOTPL", "name": "Not planned", "category": map[string]any{"key": "canceled"}},
			{"id": "IS_DUP", "name": "Duplicate", "category": map[string]any{"key": "canceled"}},
		},
	}
}

func defaultIssueTypes() map[string]any {
	return map[string]any{
		"nodes": []map[string]any{
			{"id": "IT_FEAT", "name": "Feature", "isEnabled": true},
			{"id": "IT_BUG", "name": "Bug", "isEnabled": true},
			{"id": "IT_OLD", "name": "Task", "isEnabled": false},
		},
	}
}

func TestGitHubWorkItemDynamicStatusesAndMutations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var (
		createInput map[string]any
		updateInput map[string]any
		statusInput map[string]any
		closeInput  map[string]any
		curTitle    = "[Jot] export button"
		curStatus   = "Draft"
		curType     = ""
		curState    = "OPEN"
		curReason   = ""
		commentBody string
	)

	runner := &mockGQLRunner{
		handler: func(call gqlCall, _ int) (forge.ExecResult, error) {
			// Verify we NEVER query viewer { issueTypes } (which returns FORBIDDEN on GitHub).
			if strings.Contains(call.Query, "viewer {") || strings.Contains(call.Query, "viewer{") {
				t.Errorf("forbidden viewer { issueTypes } query detected: %s", call.Query)
			}
			if call.Path != "graphql" {
				if strings.HasSuffix(call.Path, "/issues/42/comments") {
					commentBody, _ = call.Body["body"].(string)
					return forge.ExecResult{ExitCode: 0, Stdout: []byte(`{"id":1}`)}, nil
				}
				return forge.ExecResult{ExitCode: 1, Stderr: []byte("unexpected path " + call.Path)}, nil
			}
			switch {
			case strings.Contains(call.Query, "createIssue("):
				createInput = call.Variables["input"].(map[string]any)
				curTitle = createInput["title"].(string)
				curStatus = "Draft"
				return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
					"data": map[string]any{"createIssue": map[string]any{"issue": map[string]any{"id": "I_42", "number": 42}}},
				})}, nil
			case strings.Contains(call.Query, "updateIssue("):
				updateInput = call.Variables["input"].(map[string]any)
				if _, has := updateInput["stateReason"]; has {
					t.Errorf("UpdateIssueInput must NOT contain stateReason")
				}
				if _, has := updateInput["duplicateIssueId"]; has {
					t.Errorf("UpdateIssueInput must NOT contain duplicateIssueId")
				}
				if v, ok := updateInput["title"].(string); ok {
					curTitle = v
				}
				if v, ok := updateInput["issueTypeId"].(string); ok && v == "IT_FEAT" {
					curType = "Feature"
				}
				if v, ok := updateInput["statusId"].(string); ok && v == "IS_INREV" {
					curStatus = "In review"
				}
				return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
					"data": map[string]any{"updateIssue": map[string]any{"issue": map[string]any{"id": "I_42", "number": 42}}},
				})}, nil
			case strings.Contains(call.Query, "setIssueStatus("):
				statusInput = call.Variables["input"].(map[string]any)
				if statusInput["statusId"] == "IS_INPROG" {
					curStatus = "In progress"
				} else if statusInput["statusId"] == "IS_DUP" {
					curStatus = "Duplicate"
				}
				return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
					"data": map[string]any{"setIssueStatus": map[string]any{"issue": map[string]any{"id": "I_42", "number": 42}}},
				})}, nil
			case strings.Contains(call.Query, "closeIssue("):
				closeInput = call.Variables["input"].(map[string]any)
				curState = "CLOSED"
				curReason = closeInput["stateReason"].(string)
				if curReason == "DUPLICATE" {
					curStatus = "Duplicate"
				} else {
					curStatus = "Done"
				}
				return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
					"data": map[string]any{"closeIssue": map[string]any{"issue": map[string]any{"id": "I_42", "number": 42}}},
				})}, nil
			case strings.Contains(call.Query, "issue(number:"):
				num := int(call.Variables["number"].(float64))
				if num == 99 {
					return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
						"data": map[string]any{"repository": map[string]any{
							"planningStatuses": defaultPlanningStatuses(),
							"issueTypes":       defaultIssueTypes(),
							"issue": map[string]any{
								"id": "I_99", "number": 99, "title": "[FINAL] original", "state": "OPEN",
								"status":    map[string]any{"id": "IS_TODO", "name": "Todo"},
								"issueType": map[string]any{"id": "IT_FEAT", "name": "Feature"},
								"blockedBy": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
								"subIssues": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
							},
						}},
					})}, nil
				}
				var itNode any
				if curType != "" {
					itNode = map[string]any{"id": "IT_FEAT", "name": curType}
				}
				return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
					"data": map[string]any{"repository": map[string]any{
						"planningStatuses": defaultPlanningStatuses(),
						"issueTypes":       defaultIssueTypes(),
						"issue": map[string]any{
							"id": "I_42", "number": 42, "title": curTitle, "body": "desc", "state": curState, "stateReason": curReason,
							"status":             map[string]any{"id": "IS_X", "name": curStatus},
							"issueType":          itNode,
							"viewerCanUpdate":    true,
							"viewerCanSetStatus": true,
							"viewerCanType":      true,
							"viewerCanClose":     true,
							"blockedBy":          map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
							"subIssues":          map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
						},
					}},
				})}, nil
			default:
				return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
					"data": map[string]any{"repository": map[string]any{
						"id":                    "R_1",
						"viewerCanCreateIssues": true,
						"planningStatuses":      defaultPlanningStatuses(),
						"issueTypes":            defaultIssueTypes(),
					}},
				})}, nil
			}
		},
	}

	c := &Client{Repo: forge.RepoRef{Host: "github.com", Owner: "acme-test", Name: "synth"}, Runner: runner}

	// 1) CreateWorkItem -> Draft status resolved by name (IS_DRAFT, NOT IS_BACKLOG)
	created, err := c.CreateWorkItem(ctx, forge.CreateWorkItemInput{
		Title: "[Jot] export button", Body: "details", Kind: forge.KindJot, Status: forge.StatusDraft,
	})
	if err != nil {
		t.Fatalf("CreateWorkItem: %v", err)
	}
	if createInput["statusId"] != "IS_DRAFT" || createInput["repositoryId"] != "R_1" {
		t.Fatalf("unexpected CreateIssueInput: %+v", createInput)
	}
	if created.Degraded || created.Status != forge.StatusDraft || created.ID != "#42" {
		t.Fatalf("unexpected created item: %+v", created)
	}

	// 2) UpdateWorkItem -> [RFC v1] + Feature + In review (IS_INREV, NOT IS_INPROG)
	newTitle := "[RFC v1] export button"
	kindPRP := forge.KindPRP
	inRev := forge.StatusInReview
	updated, err := c.UpdateWorkItem(ctx, "#42", forge.UpdateWorkItemInput{
		Title: &newTitle, Kind: &kindPRP, Status: &inRev,
	})
	if err != nil {
		t.Fatalf("UpdateWorkItem: %v", err)
	}
	if updateInput["statusId"] != "IS_INREV" || updateInput["issueTypeId"] != "IT_FEAT" {
		t.Fatalf("unexpected UpdateIssueInput: %+v", updateInput)
	}
	if updated.Degraded || updated.Status != forge.StatusInReview || updated.Kind != forge.KindPRP {
		t.Fatalf("unexpected updated item: %+v", updated)
	}

	// 3) Status-only update uses setIssueStatus mutation (SetIssueStatusInput)
	inProg := forge.StatusInProgress
	updated2, err := c.UpdateWorkItem(ctx, "#42", forge.UpdateWorkItemInput{Status: &inProg})
	if err != nil {
		t.Fatalf("UpdateWorkItem status-only: %v", err)
	}
	if statusInput["issueId"] != "I_42" || statusInput["statusId"] != "IS_INPROG" {
		t.Fatalf("unexpected SetIssueStatusInput: %+v", statusInput)
	}
	if updated2.Status != forge.StatusInProgress {
		t.Fatalf("expected in_progress, got %+v", updated2)
	}

	// 4) Read Todo normalizes to StatusBacklog; write Todo is forbidden
	todoItem, err := c.GetWorkItem(ctx, "#99")
	if err != nil {
		t.Fatalf("GetWorkItem #99: %v", err)
	}
	if todoItem.Status != forge.StatusBacklog || todoItem.RawStatus != "Todo" {
		t.Fatalf("expected Todo -> StatusBacklog, got status=%q raw=%q", todoItem.Status, todoItem.RawStatus)
	}
	badStatus := forge.WorkItemStatus("Todo")
	_, err = c.UpdateWorkItem(ctx, "#42", forge.UpdateWorkItemInput{Status: &badStatus})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

	// 5) AddWorkItemComment
	if err := c.AddWorkItemComment(ctx, "#42", "sanitized comment"); err != nil {
		t.Fatalf("AddWorkItemComment: %v", err)
	}
	if commentBody != "sanitized comment" {
		t.Fatalf("commentBody = %q", commentBody)
	}
	testutil.AssertErrCode(t, c.AddWorkItemComment(ctx, "#42", "   "), errcode.ErrInvalidUsage)

	// 6) CloseWorkItem as duplicate with duplicateIssueId
	closed, err := c.CloseWorkItem(ctx, "#42", forge.CloseWorkItemInput{Status: forge.StatusDuplicate, DuplicateOf: "#99"})
	if err != nil {
		t.Fatalf("CloseWorkItem: %v", err)
	}
	if closeInput["issueId"] != "I_42" || closeInput["stateReason"] != "DUPLICATE" || closeInput["duplicateIssueId"] != "I_99" {
		t.Fatalf("unexpected CloseIssueInput: %+v", closeInput)
	}
	if closed.State != "closed" || closed.Status != forge.StatusDuplicate {
		t.Fatalf("unexpected closed item: %+v", closed)
	}
}

func TestGitHubWorkItemReadbackDegradationAndPermissions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// N-5A-01 readback mismatch: CreateWorkItem asks for Draft, GitHub silently drops to Backlog.
	t.Run("create silent Draft fallback sets Degraded without faking Draft", func(t *testing.T) {
		runner := &mockGQLRunner{
			handler: func(call gqlCall, _ int) (forge.ExecResult, error) {
				switch {
				case strings.Contains(call.Query, "createIssue("):
					return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
						"data": map[string]any{"createIssue": map[string]any{"issue": map[string]any{"id": "I_7", "number": 7}}},
					})}, nil
				case strings.Contains(call.Query, "issue(number:"):
					return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
						"data": map[string]any{"repository": map[string]any{
							"planningStatuses": defaultPlanningStatuses(),
							"issueTypes":       defaultIssueTypes(),
							"issue": map[string]any{
								"id": "I_7", "number": 7, "title": "[Jot] leaky draft", "state": "OPEN",
								"status":    map[string]any{"id": "IS_BACKLOG", "name": "Backlog"},
								"blockedBy": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
								"subIssues": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
							},
						}},
					})}, nil
				default:
					return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
						"data": map[string]any{"repository": map[string]any{
							"id": "R_1", "viewerCanCreateIssues": true,
							"planningStatuses": defaultPlanningStatuses(), "issueTypes": defaultIssueTypes(),
						}},
					})}, nil
				}
			},
		}
		c := &Client{Repo: forge.RepoRef{Host: "github.com", Owner: "acme-test", Name: "synth"}, Runner: runner}
		got, err := c.CreateWorkItem(ctx, forge.CreateWorkItemInput{Title: "[Jot] leaky draft", Kind: forge.KindJot, Status: forge.StatusDraft})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Status != forge.StatusBacklog {
			t.Fatalf("must return honest readback StatusBacklog, got %q", got.Status)
		}
		if !got.Degraded || len(got.Warnings) == 0 {
			t.Fatalf("expected Degraded=true + warnings, got %+v", got)
		}
	})

	// Preview unavailable (planningStatuses == null) & viewerCanSetStatus/viewerCanClose == false.
	t.Run("missing preview and permissions degrade honestly with zero forbidden mutations", func(t *testing.T) {
		closeCalls := 0
		statusCalls := 0
		runner := &mockGQLRunner{
			handler: func(call gqlCall, _ int) (forge.ExecResult, error) {
				if strings.Contains(call.Query, "closeIssue(") {
					closeCalls++
				}
				if strings.Contains(call.Query, "setIssueStatus(") {
					statusCalls++
				}
				return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
					"data": map[string]any{"repository": map[string]any{
						"id": "R_1", "planningStatuses": nil, "issueTypes": nil,
						"issue": map[string]any{
							"id": "I_8", "number": 8, "title": "[FINAL] degraded", "state": "OPEN",
							"viewerCanUpdate": false, "viewerCanSetStatus": false, "viewerCanType": false, "viewerCanClose": false,
							"blockedBy": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
							"subIssues": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
						},
					}},
				})}, nil
			},
		}
		c := &Client{Repo: forge.RepoRef{Host: "github.com", Owner: "acme-test", Name: "synth"}, Runner: runner}

		inRev := forge.StatusInReview
		uItem, err := c.UpdateWorkItem(ctx, "#8", forge.UpdateWorkItemInput{Status: &inRev})
		if err != nil {
			t.Fatalf("status-only update without permission should degrade, got err=%v", err)
		}
		if !uItem.Degraded || len(uItem.Warnings) == 0 || statusCalls != 0 {
			t.Fatalf("expected degraded + 0 status mutations, got calls=%d item=%+v", statusCalls, uItem)
		}

		// Title update without viewerCanUpdate fails with ErrForgeAuth.
		newT := "[FINAL] edited"
		_, err = c.UpdateWorkItem(ctx, "#8", forge.UpdateWorkItemInput{Title: &newT})
		testutil.AssertErrCode(t, err, errcode.ErrForgeAuth)

		// Close without viewerCanClose does 0 closeIssue mutations and degrades.
		clItem, err := c.CloseWorkItem(ctx, "#8", forge.CloseWorkItemInput{Status: forge.StatusDone})
		if err != nil {
			t.Fatalf("CloseWorkItem without permission: %v", err)
		}
		if closeCalls != 0 || !clItem.Degraded || clItem.State != "open" {
			t.Fatalf("expected 0 close calls & open degraded item, got calls=%d item=%+v", closeCalls, clItem)
		}
	})
}

func TestGitHubWorkItemPaginationAndRecovery_N5A01(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// N-5A-01: Truncated ListWorkItems (received < totalCount) -> ERR_FORGE_RESPONSE + SyncPaginationIncomplete,
	// then paired recovery with complete pages -> SyncSynced.
	truncate := true
	runner := &mockGQLRunner{
		handler: func(call gqlCall, _ int) (forge.ExecResult, error) {
			after, _ := call.Variables["after"].(string)
			if strings.Contains(call.Query, "pullRequests(") {
				if truncate {
					return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
						"data": map[string]any{"repository": map[string]any{
							"pullRequests": map[string]any{
								"totalCount": 2,
								"pageInfo":   map[string]any{"hasNextPage": false},
								"nodes":      []map[string]any{{"number": 10, "title": "Ref #42", "body": ""}},
							},
						}},
					})}, nil
				}
				if after == "" {
					return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
						"data": map[string]any{"repository": map[string]any{
							"pullRequests": map[string]any{
								"totalCount": 2,
								"pageInfo":   map[string]any{"hasNextPage": true, "endCursor": "c1"},
								"nodes":      []map[string]any{{"number": 10, "title": "Ref #42", "body": ""}},
							},
						}},
					})}, nil
				}
				return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
					"data": map[string]any{"repository": map[string]any{
						"pullRequests": map[string]any{
							"totalCount": 2,
							"pageInfo":   map[string]any{"hasNextPage": false},
							"nodes":      []map[string]any{{"number": 11, "title": "Other", "body": "Ref #42 and #420"}},
						},
					}},
				})}, nil
			}
			// ListWorkItems
			if truncate {
				return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
					"data": map[string]any{"repository": map[string]any{
						"planningStatuses": defaultPlanningStatuses(),
						"issueTypes":       defaultIssueTypes(),
						"issues": map[string]any{
							"totalCount": 2,
							"pageInfo":   map[string]any{"hasNextPage": false},
							"nodes": []map[string]any{{
								"id": "I_1", "number": 1, "title": "[FINAL] a", "state": "OPEN",
								"status":    map[string]any{"id": "IS_BACKLOG", "name": "Backlog"},
								"blockedBy": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
								"subIssues": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
							}},
						},
					}},
				})}, nil
			}
			if after == "" {
				return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
					"data": map[string]any{"repository": map[string]any{
						"planningStatuses": defaultPlanningStatuses(),
						"issueTypes":       defaultIssueTypes(),
						"issues": map[string]any{
							"totalCount": 2,
							"pageInfo":   map[string]any{"hasNextPage": true, "endCursor": "p2"},
							"nodes": []map[string]any{{
								"id": "I_1", "number": 1, "title": "[FINAL] a", "state": "OPEN",
								"status":    map[string]any{"id": "IS_BACKLOG", "name": "Backlog"},
								"blockedBy": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
								"subIssues": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
							}},
						},
					}},
				})}, nil
			}
			return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
				"data": map[string]any{"repository": map[string]any{
					"planningStatuses": defaultPlanningStatuses(),
					"issueTypes":       defaultIssueTypes(),
					"issues": map[string]any{
						"totalCount": 2,
						"pageInfo":   map[string]any{"hasNextPage": false},
						"nodes": []map[string]any{{
							"id": "I_2", "number": 2, "title": "[Bug] b", "state": "OPEN",
							"status":    map[string]any{"id": "IS_BACKLOG", "name": "Backlog"},
							"blockedBy": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
							"subIssues": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
						}},
					},
				}},
			})}, nil
		},
	}

	c := &Client{Repo: forge.RepoRef{Host: "github.com", Owner: "acme-test", Name: "synth"}, Runner: runner, MaxPages: 3}

	// Negative: truncated ListWorkItems & ListOpenPRsReferencing
	badList, err := c.ListWorkItems(ctx, forge.ListWorkItemsOptions{State: "open"})
	testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	if badList.SyncState != forge.SyncPaginationIncomplete {
		t.Fatalf("expected SyncPaginationIncomplete, got %q", badList.SyncState)
	}

	badPRs, err := c.ListOpenPRsReferencing(ctx, "#42", 10)
	testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	if badPRs.SyncState != forge.SyncPaginationIncomplete {
		t.Fatalf("expected SyncPaginationIncomplete, got %q", badPRs.SyncState)
	}

	// Paired recovery: complete 2-page responses converge to SyncSynced
	truncate = false
	okList, err := c.ListWorkItems(ctx, forge.ListWorkItemsOptions{State: "open"})
	if err != nil || okList.SyncState != forge.SyncSynced || len(okList.Items) != 2 {
		t.Fatalf("recovery ListWorkItems failed: err=%v res=%+v", err, okList)
	}

	okPRs, err := c.ListOpenPRsReferencing(ctx, "#42", 10)
	if err != nil || okPRs.SyncState != forge.SyncSynced || len(okPRs.PRNumbers) != 1 || okPRs.PRNumbers[0] != 11 {
		t.Fatalf("recovery ListOpenPRsReferencing failed: err=%v res=%+v", err, okPRs)
	}

	// BlockedBy truncated -> SyncPaginationIncomplete + DepUnknown + ErrForgeResponse
	truncBlockRunner := &mockGQLRunner{
		handler: func(call gqlCall, _ int) (forge.ExecResult, error) {
			return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
				"data": map[string]any{"repository": map[string]any{
					"planningStatuses": defaultPlanningStatuses(),
					"issueTypes":       defaultIssueTypes(),
					"issue": map[string]any{
						"id": "I_5", "number": 5, "title": "[FINAL] x", "state": "OPEN",
						"status":    map[string]any{"id": "IS_BACKLOG", "name": "Backlog"},
						"blockedBy": map[string]any{"totalCount": 3, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
						"subIssues": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
					},
				}},
			})}, nil
		},
	}
	c2 := &Client{Repo: forge.RepoRef{Host: "github.com", Owner: "acme-test", Name: "synth"}, Runner: truncBlockRunner}
	item5, err := c2.GetWorkItem(ctx, "#5")
	testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	if item5.SyncState != forge.SyncPaginationIncomplete || item5.DependencyState != forge.DepUnknown {
		t.Fatalf("expected pagination_incomplete + unknown, got sync=%q dep=%q", item5.SyncState, item5.DependencyState)
	}

	// Malformed JSON -> ErrForgeResponse
	badJSONRunner := &mockGQLRunner{
		handler: func(gqlCall, int) (forge.ExecResult, error) {
			return forge.ExecResult{Stdout: []byte("{not-json")}, nil
		},
	}
	c3 := &Client{Repo: forge.RepoRef{Host: "github.com", Owner: "acme-test", Name: "synth"}, Runner: badJSONRunner}
	_, err = c3.GetWorkItem(ctx, "#1")
	testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
}

func TestGitHubReferenceAndAutoCloseHelpers(t *testing.T) {
	t.Parallel()
	c := &Client{Repo: forge.RepoRef{Host: "github.com", Owner: "acme-test", Name: "synth"}}

	if got := c.FormatWorkItemRef("42"); got != "#42" {
		t.Fatalf("FormatWorkItemRef(42) = %q", got)
	}
	if got := c.FormatWorkItemRef("bad"); got != "" {
		t.Fatalf("FormatWorkItemRef(bad) = %q", got)
	}

	for _, yes := range []string{
		"Closes #115",
		"fixes: #115",
		"Resolved acme-test/synth#115 in part 1",
		"Fix #115\nMore text",
		"Part 1.Closes #115",
		"Closes https://github.com/acme-test/synth/issues/115",
		"Fixes https://www.github.com/ACME-TEST/SYNTH/issues/115?from=pr",
	} {
		if !c.HasAutoCloseKeyword(yes, "#115") {
			t.Errorf("expected HasAutoCloseKeyword(%q, #115) = true", yes)
		}
	}
	for _, no := range []string{
		"Ref #115",
		"Ref acme/bug-fix#115",
		"Closes acme/bug-fix#115",
		"Closes #1150",
		"Closes other/repo#115",
		"Closes https://github.com/other/repo/issues/115",
		"Closes https://github.com/acme-test/synth/issues/1150",
		"Discusses #115 without closing",
	} {
		if c.HasAutoCloseKeyword(no, "#115") {
			t.Errorf("expected HasAutoCloseKeyword(%q, #115) = false", no)
		}
	}

	found := c.FindAutoCloseKeywords("Closes #42, fixes #42 again, resolves acme-test/synth#43, closes other/repo#99, fixes https://github.com/acme-test/synth/issues/44, ref #45")
	if len(found) != 3 || found[0].Ref != "#42" || found[1].Ref != "#43" || found[2].Ref != "#44" {
		t.Fatalf("FindAutoCloseKeywords = %+v, want [#42 #43 #44]", found)
	}

	refs := c.ExtractReferencedWorkItems("Ref #1 #2, acme-test/synth#3 and #1 and word#4 and other/repo#5")
	want := []string{"#1", "#2", "#3"}
	if len(refs) != len(want) {
		t.Fatalf("ExtractReferencedWorkItems = %v, want %v", refs, want)
	}
	for i := range want {
		if refs[i] != want[i] {
			t.Fatalf("refs[%d] = %q, want %q", i, refs[i], want[i])
		}
	}
}

func TestGitHubWorkItemEdgeCasesAndErrorClassification(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// All status normalizations & reverse mappings
	for _, tc := range []struct {
		raw  string
		want forge.WorkItemStatus
	}{
		{"Draft", forge.StatusDraft},
		{"Backlog", forge.StatusBacklog},
		{"Todo", forge.StatusBacklog},
		{"In progress", forge.StatusInProgress},
		{"In review", forge.StatusInReview},
		{"Done", forge.StatusDone},
		{"Not planned", forge.StatusNotPlanned},
		{"Duplicate", forge.StatusDuplicate},
		{"Unknown", ""},
	} {
		if got := normalizeGitHubStatus(tc.raw); got != tc.want {
			t.Errorf("normalizeGitHubStatus(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
	for _, st := range []forge.WorkItemStatus{
		forge.StatusDraft, forge.StatusBacklog, forge.StatusInProgress, forge.StatusInReview,
		forge.StatusDone, forge.StatusNotPlanned, forge.StatusDuplicate,
	} {
		if name, err := githubStatusName(st); err != nil || name == "" {
			t.Errorf("githubStatusName(%q) = (%q, %v)", st, name, err)
		}
	}
	if _, err := githubStatusName("Todo"); err == nil {
		t.Errorf("githubStatusName(Todo) must fail")
	}

	// inferKindFromGitHub & normalizeGitHubState
	if inferKindFromGitHub("Bug", "x") != forge.KindBug ||
		inferKindFromGitHub("", "[Jot] a") != forge.KindJot ||
		inferKindFromGitHub("", "[Bug] a") != forge.KindBug ||
		inferKindFromGitHub("", "[RFC v1] a") != forge.KindPRP ||
		inferKindFromGitHub("", "[FINAL] a") != forge.KindPRP ||
		inferKindFromGitHub("", "plain") != "" {
		t.Fatalf("inferKindFromGitHub mismatch")
	}
	if _, err := normalizeGitHubState("WEIRD"); err == nil {
		t.Fatalf("expected invalid state error")
	}
	if githubIssueTypeName(forge.KindBug) != "Bug" || githubIssueTypeName(forge.KindJot) != "" {
		t.Fatalf("githubIssueTypeName mismatch")
	}

	// ghNodeConn decodes GraphQL {nodes: [...]} and null -> nil cleanly.
	var nc *ghNodeConn[ghPlanningStatus]
	if err := json.Unmarshal([]byte(`{"nodes":[{"id":"IS_1","name":"Draft"}]}`), &nc); err != nil || nc == nil || len(nc.Nodes) != 1 {
		t.Fatalf("ghNodeConn unmarshal failed: err=%v nc=%+v", err, nc)
	}
	if err := json.Unmarshal([]byte(`null`), &nc); err != nil || nc != nil {
		t.Fatalf("ghNodeConn null unmarshal failed: err=%v nc=%+v", err, nc)
	}

	// GraphQL error classification: FORBIDDEN, NOT_FOUND, generic error, null data
	for _, tc := range []struct {
		name string
		out  string
		code errcode.Code
	}{
		{"forbidden", `{"errors":[{"type":"FORBIDDEN","message":"no perm"}]}`, errcode.ErrForgeAuth},
		{"not_found", `{"errors":[{"type":"NOT_FOUND","message":"Could not resolve to an Issue"}]}`, errcode.ErrForgeNotFound},
		{"generic", `{"errors":[{"type":"UNPROCESSABLE","message":"bad input"}]}`, errcode.ErrForgeResponse},
		{"null_data", `{"data":null}`, errcode.ErrForgeResponse},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{
				Repo: forge.RepoRef{Host: "github.com", Owner: "acme-test", Name: "synth"},
				Runner: &mockGQLRunner{handler: func(gqlCall, int) (forge.ExecResult, error) {
					return forge.ExecResult{Stdout: []byte(tc.out)}, nil
				}},
			}
			_, err := c.GetWorkItem(ctx, "#1")
			testutil.AssertErrCode(t, err, tc.code)
		})
	}

	// Multi-page blockedBy + subIssues + MaxPages exceeded + ListWorkItems states
	pageCalls := 0
	cMulti := &Client{
		Repo:     forge.RepoRef{Host: "github.com", Owner: "acme-test", Name: "synth"},
		MaxPages: 2,
		Runner: &mockGQLRunner{handler: func(call gqlCall, _ int) (forge.ExecResult, error) {
			pageCalls++
			after, _ := call.Variables["after"].(string)
			if strings.Contains(call.Query, "blockedBy(first: $first, after: $after)") {
				return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
					"data": map[string]any{"repository": map[string]any{"issue": map[string]any{
						"blockedBy": map[string]any{
							"totalCount": 2,
							"pageInfo":   map[string]any{"hasNextPage": false},
							"nodes":      []map[string]any{{"number": 20, "title": "b2", "state": "OPEN"}},
						},
					}}},
				})}, nil
			}
			if strings.Contains(call.Query, "subIssues(first: $first, after: $after)") {
				return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
					"data": map[string]any{"repository": map[string]any{"issue": map[string]any{
						"subIssues": map[string]any{
							"totalCount": 2,
							"pageInfo":   map[string]any{"hasNextPage": false},
							"nodes":      []map[string]any{{"number": 30, "title": "s2", "state": "CLOSED"}},
						},
					}}},
				})}, nil
			}
			if strings.Contains(call.Query, "issue(number:") {
				return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
					"data": map[string]any{"repository": map[string]any{
						"planningStatuses": defaultPlanningStatuses(),
						"issueTypes":       defaultIssueTypes(),
						"issue": map[string]any{
							"id": "I_1", "number": 1, "title": "[FINAL] multi", "state": "OPEN",
							"status": map[string]any{"id": "IS_BACKLOG", "name": "Backlog"},
							"blockedBy": map[string]any{
								"totalCount": 2, "pageInfo": map[string]any{"hasNextPage": true, "endCursor": "b1"},
								"nodes": []map[string]any{{"number": 19, "title": "b1", "state": "CLOSED"}},
							},
							"subIssues": map[string]any{
								"totalCount": 2, "pageInfo": map[string]any{"hasNextPage": true, "endCursor": "s1"},
								"nodes": []map[string]any{{"number": 29, "title": "s1", "state": "CLOSED"}},
							},
						},
					}},
				})}, nil
			}
			// ListWorkItems exceeding MaxPages=2
			nextCur := "c2"
			if after == "c2" {
				nextCur = "c3"
			}
			return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
				"data": map[string]any{"repository": map[string]any{
					"planningStatuses": defaultPlanningStatuses(),
					"issueTypes":       defaultIssueTypes(),
					"issues": map[string]any{
						"totalCount": 10,
						"pageInfo":   map[string]any{"hasNextPage": true, "endCursor": nextCur},
						"nodes":      []map[string]any{},
					},
				}},
			})}, nil
		}},
	}
	itMulti, err := cMulti.GetWorkItem(ctx, "#1")
	if err != nil || len(itMulti.BlockedBy) != 2 || len(itMulti.SubIssues) != 2 || itMulti.DependencyState != forge.DepBlocked {
		t.Fatalf("multi-page GetWorkItem failed: err=%v item=%+v", err, itMulti)
	}
	_, err = cMulti.ListWorkItems(ctx, forge.ListWorkItemsOptions{State: "all"})
	testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	_, err = cMulti.ListWorkItems(ctx, forge.ListWorkItemsOptions{State: "bogus"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

	// CreateWorkItem: empty title, viewerCanCreateIssues=false, and CloseWorkItem edge cases
	cNoCreate := &Client{
		Repo: forge.RepoRef{Host: "github.com", Owner: "acme-test", Name: "synth"},
		Runner: &mockGQLRunner{handler: func(call gqlCall, _ int) (forge.ExecResult, error) {
			if strings.Contains(call.Query, "issue(number:") {
				return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
					"data": map[string]any{"repository": map[string]any{
						"planningStatuses": defaultPlanningStatuses(),
						"issueTypes":       defaultIssueTypes(),
						"issue": map[string]any{
							"id": "I_1", "number": 1, "title": "[Bug] x", "state": "OPEN",
							"status":    map[string]any{"id": "IS_BACKLOG", "name": "Backlog"},
							"blockedBy": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
							"subIssues": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
						},
					}},
				})}, nil
			}
			return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
				"data": map[string]any{"repository": map[string]any{"id": "R_1", "viewerCanCreateIssues": false}},
			})}, nil
		}},
	}
	_, err = cNoCreate.CreateWorkItem(ctx, forge.CreateWorkItemInput{Title: "   "})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = cNoCreate.CreateWorkItem(ctx, forge.CreateWorkItemInput{Title: "[Jot] x"})
	testutil.AssertErrCode(t, err, errcode.ErrForgeAuth)
	_, err = cNoCreate.CloseWorkItem(ctx, "#1", forge.CloseWorkItemInput{Status: forge.StatusBacklog})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = cNoCreate.CloseWorkItem(ctx, "#1", forge.CloseWorkItemInput{Status: forge.StatusDone, DuplicateOf: "#2"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = cNoCreate.ListOpenPRsReferencing(ctx, "bad", 0)
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

	// VerifyWorkItemReadback title & issueType mismatch
	rb := forge.VerifyWorkItemReadback(
		forge.WorkItem{ID: "#1", Title: "actual", Status: forge.StatusBacklog, IssueType: ""},
		ptrStr("wanted"), forge.StatusDraft, "Feature", false, []string{"w1", "w1", ""},
	)
	if !rb.Degraded || len(rb.Warnings) < 3 {
		t.Fatalf("expected degraded + readback mismatch warnings, got %+v", rb)
	}
}

func TestGitHubAddBlockedByAndSingleItemIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1) UpdateWorkItem(AddBlockedBy) skips existing #1, adds #3 via addBlockedBy without calling updateIssue, and verifies readback.
	blocked := map[string][]map[string]any{
		"#2": {{"number": 1, "title": "existing", "state": "OPEN"}},
	}
	var addCalls, updCalls int
	unsupportedAdd := false
	c := &Client{
		Repo: forge.RepoRef{Host: "github.com", Owner: "acme-test", Name: "synth"},
		Runner: &mockGQLRunner{handler: func(call gqlCall, _ int) (forge.ExecResult, error) {
			if strings.Contains(call.Query, "addBlockedBy(") {
				addCalls++
				if unsupportedAdd {
					return forge.ExecResult{Stdout: []byte(`{"errors":[{"type":"UNPROCESSABLE","message":"Field 'addBlockedBy' doesn't exist on type 'Mutation'"}]}`)}, nil
				}
				inp := call.Variables["input"].(map[string]any)
				if inp["issueId"] != "I_2" || inp["blockingIssueId"] != "I_3" {
					t.Errorf("unexpected addBlockedBy input: %+v", inp)
				}
				blocked["#2"] = append(blocked["#2"], map[string]any{"number": 3, "title": "blocker", "state": "OPEN"})
				return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
					"data": map[string]any{"addBlockedBy": map[string]any{"issue": map[string]any{"id": "I_2"}}},
				})}, nil
			}
			if strings.Contains(call.Query, "updateIssue(") || strings.Contains(call.Query, "setIssueStatus(") {
				updCalls++
				return forge.ExecResult{Stdout: []byte(`{"data":{}}`)}, nil
			}
			if strings.Contains(call.Query, "issue(number:") {
				num := int(call.Variables["number"].(float64))
				key := fmt.Sprintf("#%d", num)
				nodes := blocked[key]
				if nodes == nil {
					nodes = []map[string]any{}
				}
				return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
					"data": map[string]any{"repository": map[string]any{
						"planningStatuses": defaultPlanningStatuses(),
						"issueTypes":       defaultIssueTypes(),
						"issue": map[string]any{
							"id": fmt.Sprintf("I_%d", num), "number": num, "title": fmt.Sprintf("[FINAL] item %d", num), "state": "OPEN",
							"status":    map[string]any{"id": "IS_BACKLOG", "name": "Backlog"},
							"blockedBy": map[string]any{"totalCount": len(nodes), "pageInfo": map[string]any{"hasNextPage": false}, "nodes": nodes},
							"subIssues": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
						},
					}},
				})}, nil
			}
			return forge.ExecResult{Stdout: []byte(`{"data":{}}`)}, nil
		}},
	}

	got, err := c.UpdateWorkItem(ctx, "#2", forge.UpdateWorkItemInput{AddBlockedBy: []string{"#1", "#3", "#3"}})
	if err != nil {
		t.Fatalf("UpdateWorkItem(AddBlockedBy) failed: %v", err)
	}
	if addCalls != 1 || updCalls != 0 || got.Degraded || len(got.BlockedBy) != 2 || got.DependencyState != forge.DepBlocked {
		t.Fatalf("unexpected AddBlockedBy outcome: add=%d upd=%d item=%+v", addCalls, updCalls, got)
	}

	// Unsupported addBlockedBy mutation degrades honestly per item.
	unsupportedAdd = true
	deg, err := c.UpdateWorkItem(ctx, "#2", forge.UpdateWorkItemInput{AddBlockedBy: []string{"#4"}})
	if err != nil || !deg.Degraded || len(deg.Warnings) == 0 {
		t.Fatalf("expected graceful degrade on unsupported addBlockedBy, got (%+v, %v)", deg, err)
	}

	// Real `gh api graphql` exits non-zero (exit 1) with HTTP 200 GraphQL errors on stdout.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"unsupported_exit1", `{"errors":[{"type":"UNPROCESSABLE","message":"Field 'addBlockedBy' doesn't exist on type 'Mutation'"}]}`},
		{"forbidden_exit1", `{"errors":[{"type":"FORBIDDEN","message":"Resource not accessible by integration"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cExit1 := &Client{
				Repo: forge.RepoRef{Host: "github.com", Owner: "acme-test", Name: "synth"},
				Runner: &mockGQLRunner{handler: func(call gqlCall, _ int) (forge.ExecResult, error) {
					if strings.Contains(call.Query, "addBlockedBy(") {
						return forge.ExecResult{ExitCode: 1, Stdout: []byte(tc.body), Stderr: []byte("gh: graphql error")}, nil
					}
					num := int(call.Variables["number"].(float64))
					return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
						"data": map[string]any{"repository": map[string]any{
							"planningStatuses": defaultPlanningStatuses(),
							"issueTypes":       defaultIssueTypes(),
							"issue": map[string]any{
								"id": fmt.Sprintf("I_%d", num), "number": num, "title": "[FINAL] item", "state": "OPEN",
								"status":    map[string]any{"id": "IS_BACKLOG", "name": "Backlog"},
								"blockedBy": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
								"subIssues": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
							},
						}},
					})}, nil
				}},
			}
			got, err := cExit1.UpdateWorkItem(ctx, "#2", forge.UpdateWorkItemInput{AddBlockedBy: []string{"#1"}})
			if err != nil || !got.Degraded || got.DependencyWrites != 0 {
				t.Fatalf("%s must degrade per item without ErrForgeUnavailable: item=%+v err=%v", tc.name, got, err)
			}
		})
	}

	// Cross-repo blocker (detected via URL fallback even when repository field omitted) must NOT satisfy local #1.
	addOtherCalls := 0
	cCross := &Client{
		Repo: forge.RepoRef{Host: "github.com", Owner: "acme-test", Name: "synth"},
		Runner: &mockGQLRunner{handler: func(call gqlCall, _ int) (forge.ExecResult, error) {
			if strings.Contains(call.Query, "addBlockedBy(") {
				addOtherCalls++
				return forge.ExecResult{Stdout: []byte(`{"data":{"addBlockedBy":{"issue":{"id":"I_2"}}}}`)}, nil
			}
			num := int(call.Variables["number"].(float64))
			nodes := []map[string]any{}
			if num == 2 {
				nodes = []map[string]any{{"number": 1, "title": "other", "state": "CLOSED", "url": "https://github.com/other/repo/issues/1"}}
			}
			return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
				"data": map[string]any{"repository": map[string]any{
					"planningStatuses": defaultPlanningStatuses(),
					"issueTypes":       defaultIssueTypes(),
					"issue": map[string]any{
						"id": fmt.Sprintf("I_%d", num), "number": num, "title": "[FINAL] item", "state": "OPEN",
						"status":    map[string]any{"id": "IS_BACKLOG", "name": "Backlog"},
						"blockedBy": map[string]any{"totalCount": len(nodes), "pageInfo": map[string]any{"hasNextPage": false}, "nodes": nodes},
						"subIssues": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
					},
				}},
			})}, nil
		}},
	}
	crossOut, err := cCross.UpdateWorkItem(ctx, "#2", forge.UpdateWorkItemInput{AddBlockedBy: []string{"#1"}})
	if err != nil || addOtherCalls != 1 || !crossOut.Degraded || crossOut.BlockedBy[0].Repo != "other/repo" || crossOut.BlockedBy[0].ID != "other/repo#1" {
		t.Fatalf("cross-repo closed #1 must not satisfy local #1: calls=%d item=%+v err=%v", addOtherCalls, crossOut, err)
	}

	// CreateWorkItem tolerates post-create single-item blockedBy truncation and returns the created item as incomplete.
	cCreateTrunc := &Client{
		Repo: forge.RepoRef{Host: "github.com", Owner: "acme-test", Name: "synth"},
		Runner: &mockGQLRunner{handler: func(call gqlCall, _ int) (forge.ExecResult, error) {
			if strings.Contains(call.Query, "createIssue(") {
				return forge.ExecResult{Stdout: []byte(`{"data":{"createIssue":{"issue":{"id":"I_9","number":9}}}}`)}, nil
			}
			if strings.Contains(call.Query, "issue(number:") {
				return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
					"data": map[string]any{"repository": map[string]any{
						"planningStatuses": defaultPlanningStatuses(),
						"issueTypes":       defaultIssueTypes(),
						"issue": map[string]any{
							"id": "I_9", "number": 9, "title": "[FINAL] created", "state": "OPEN",
							"status":    map[string]any{"id": "IS_BACKLOG", "name": "Backlog"},
							"blockedBy": map[string]any{"totalCount": 2, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
							"subIssues": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
						},
					}},
				})}, nil
			}
			return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
				"data": map[string]any{"repository": map[string]any{
					"id": "R_1", "viewerCanCreateIssues": true,
					"planningStatuses": defaultPlanningStatuses(),
					"issueTypes":       defaultIssueTypes(),
				}},
			})}, nil
		}},
	}
	createdTrunc, err := cCreateTrunc.CreateWorkItem(ctx, forge.CreateWorkItemInput{Title: "[FINAL] created", Kind: forge.KindPRP, Status: forge.StatusBacklog})
	if err != nil || createdTrunc.ID != "#9" || createdTrunc.SyncState != forge.SyncPaginationIncomplete || !createdTrunc.Degraded {
		t.Fatalf("CreateWorkItem with truncated readback must return created item: item=%+v err=%v", createdTrunc, err)
	}

	// UpdateWorkItem(AddBlockedBy) with truncated post-mutation readback preserves DependencyWrites=1 and SyncPaginationIncomplete.
	mutated := false
	cUpdTrunc := &Client{
		Repo: forge.RepoRef{Host: "github.com", Owner: "acme-test", Name: "synth"},
		Runner: &mockGQLRunner{handler: func(call gqlCall, _ int) (forge.ExecResult, error) {
			if strings.Contains(call.Query, "addBlockedBy(") {
				mutated = true
				return forge.ExecResult{Stdout: []byte(`{"data":{"addBlockedBy":{"issue":{"id":"I_2"}}}}`)}, nil
			}
			num := int(call.Variables["number"].(float64))
			total := 0
			if num == 2 && mutated {
				total = 1
			}
			return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
				"data": map[string]any{"repository": map[string]any{
					"planningStatuses": defaultPlanningStatuses(),
					"issueTypes":       defaultIssueTypes(),
					"issue": map[string]any{
						"id": fmt.Sprintf("I_%d", num), "number": num, "title": "[FINAL] item", "state": "OPEN",
						"status":    map[string]any{"id": "IS_BACKLOG", "name": "Backlog"},
						"blockedBy": map[string]any{"totalCount": total, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
						"subIssues": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
					},
				}},
			})}, nil
		}},
	}
	utItem, err := cUpdTrunc.UpdateWorkItem(ctx, "#2", forge.UpdateWorkItemInput{AddBlockedBy: []string{"#1"}})
	if err != nil || utItem.DependencyWrites != 1 || strings.Join(utItem.AcceptedBlockers, ",") != "#1" || utItem.SyncState != forge.SyncPaginationIncomplete || !utItem.Degraded {
		t.Fatalf("GitHub UpdateWorkItem with truncated readback must preserve DependencyWrites=1 and AcceptedBlockers=[#1]: item=%+v err=%v", utItem, err)
	}

	// Managed provenance-only BodyTransform proceeds on single-item truncated blockedBy when identity/body/permissions are intact,
	// while FilterBlockers returning nil skips addBlockedBy cleanly without false readback degradation.
	updBodyCalls := 0
	addFilteredCalls := 0
	cTruncPatch := &Client{
		Repo: forge.RepoRef{Host: "github.com", Owner: "acme-test", Name: "synth"},
		Runner: &mockGQLRunner{handler: func(call gqlCall, _ int) (forge.ExecResult, error) {
			if strings.Contains(call.Query, "addBlockedBy(") {
				addFilteredCalls++
				return forge.ExecResult{Stdout: []byte(`{"data":{"addBlockedBy":{"issue":{"id":"I_2"}}}}`)}, nil
			}
			if strings.Contains(call.Query, "updateIssue(") {
				updBodyCalls++
				return forge.ExecResult{Stdout: []byte(`{"data":{"updateIssue":{"issue":{"id":"I_2","number":2}}}}`)}, nil
			}
			return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
				"data": map[string]any{"repository": map[string]any{
					"planningStatuses": defaultPlanningStatuses(),
					"issueTypes":       defaultIssueTypes(),
					"issue": map[string]any{
						"id": "I_2", "number": 2, "title": "[FINAL] item", "body": "base\n", "state": "OPEN",
						"viewerCanUpdate": true,
						"status":          map[string]any{"id": "IS_BACKLOG", "name": "Backlog"},
						"blockedBy":       map[string]any{"totalCount": 1, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
						"subIssues":       map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
					},
				}},
			})}, nil
		}},
	}
	tpOut, err := cTruncPatch.UpdateWorkItem(ctx, "#2", forge.UpdateWorkItemInput{
		BodyTransform: func(latest string) (string, bool) { return latest + "patched", true },
	})
	if err != nil || updBodyCalls != 1 || tpOut.SyncState != forge.SyncPaginationIncomplete || !tpOut.Degraded {
		t.Fatalf("truncated BodyTransform patch must succeed with degraded readback: calls=%d item=%+v err=%v", updBodyCalls, tpOut, err)
	}
	cFilter := &Client{
		Repo: forge.RepoRef{Host: "github.com", Owner: "acme-test", Name: "synth"},
		Runner: &mockGQLRunner{handler: func(call gqlCall, _ int) (forge.ExecResult, error) {
			if strings.Contains(call.Query, "addBlockedBy(") {
				addFilteredCalls++
			}
			return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
				"data": map[string]any{"repository": map[string]any{
					"planningStatuses": defaultPlanningStatuses(),
					"issueTypes":       defaultIssueTypes(),
					"issue": map[string]any{
						"id": "I_2", "number": 2, "title": "[FINAL] item", "body": "no pending", "state": "OPEN",
						"viewerCanUpdate": true,
						"status":          map[string]any{"id": "IS_BACKLOG", "name": "Backlog"},
						"blockedBy":       map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
						"subIssues":       map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
					},
				}},
			})}, nil
		}},
	}
	fOut, err := cFilter.UpdateWorkItem(ctx, "#2", forge.UpdateWorkItemInput{
		AddBlockedBy:   []string{"#1"},
		FilterBlockers: func(forge.WorkItem, []string) []string { return nil },
	})
	if err != nil || addFilteredCalls != 0 || fOut.Degraded || len(fOut.AcceptedBlockers) != 0 {
		t.Fatalf("FilterBlockers returning nil must skip write without degradation: calls=%d item=%+v err=%v", addFilteredCalls, fOut, err)
	}

	// Blocker lookup whose own nested blockedBy is truncated (identity complete) isolates per item
	// instead of aborting the whole UpdateWorkItem batch.
	blkTruncAddCalls := 0
	cBlkTrunc := &Client{
		Repo: forge.RepoRef{Host: "github.com", Owner: "acme-test", Name: "synth"},
		Runner: &mockGQLRunner{handler: func(call gqlCall, _ int) (forge.ExecResult, error) {
			if strings.Contains(call.Query, "addBlockedBy(") {
				blkTruncAddCalls++
				return forge.ExecResult{Stdout: []byte(`{"data":{"addBlockedBy":{"issue":{"id":"I_2"}}}}`)}, nil
			}
			num := int(call.Variables["number"].(float64))
			blkTotal := 0
			if num == 1 {
				blkTotal = 1 // only blocker #1 has truncated blockedBy
			}
			return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
				"data": map[string]any{"repository": map[string]any{
					"planningStatuses": defaultPlanningStatuses(),
					"issueTypes":       defaultIssueTypes(),
					"issue": map[string]any{
						"id": fmt.Sprintf("I_%d", num), "number": num, "title": "[FINAL] item", "state": "OPEN",
						"viewerCanUpdate": true,
						"status":          map[string]any{"id": "IS_BACKLOG", "name": "Backlog"},
						"blockedBy":       map[string]any{"totalCount": blkTotal, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
						"subIssues":       map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
					},
				}},
			})}, nil
		}},
	}
	btOut, err := cBlkTrunc.UpdateWorkItem(ctx, "#2", forge.UpdateWorkItemInput{AddBlockedBy: []string{"#1"}})
	if err != nil || blkTruncAddCalls != 0 || !btOut.Degraded || len(btOut.AcceptedBlockers) != 0 || !strings.Contains(strings.Join(btOut.Warnings, "\n"), "incomplete nested relations") {
		t.Fatalf("truncated blocker NodeID lookup must degrade per item without aborting: calls=%d item=%+v err=%v", blkTruncAddCalls, btOut, err)
	}

	// 2) ListWorkItems isolates single-item blockedBy truncation without poisoning healthy items.
	cIso := &Client{
		Repo: forge.RepoRef{Host: "github.com", Owner: "acme-test", Name: "synth"},
		Runner: &mockGQLRunner{handler: func(call gqlCall, _ int) (forge.ExecResult, error) {
			return forge.ExecResult{Stdout: mustJSON(t, map[string]any{
				"data": map[string]any{"repository": map[string]any{
					"viewerCanCreateIssues": true,
					"planningStatuses":      defaultPlanningStatuses(),
					"issueTypes":            defaultIssueTypes(),
					"issues": map[string]any{
						"totalCount": 2,
						"pageInfo":   map[string]any{"hasNextPage": false},
						"nodes": []map[string]any{
							{
								"id": "I_1", "number": 1, "title": "[FINAL] healthy", "state": "OPEN",
								"status":    map[string]any{"id": "IS_BACKLOG", "name": "Backlog"},
								"blockedBy": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
								"subIssues": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
							},
							{
								"id": "I_2", "number": 2, "title": "[FINAL] truncated", "state": "OPEN",
								"status":    map[string]any{"id": "IS_BACKLOG", "name": "Backlog"},
								"blockedBy": map[string]any{"totalCount": 3, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
								"subIssues": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
							},
						},
					},
				}},
			})}, nil
		}},
	}
	res, err := cIso.ListWorkItems(ctx, forge.ListWorkItemsOptions{State: "open"})
	if err != nil || res.SyncState != forge.SyncSynced || len(res.Items) != 2 || len(res.Warnings) == 0 {
		t.Fatalf("ListWorkItems must isolate single-item truncation: res=%+v err=%v", res, err)
	}
	if res.Items[0].SyncState != forge.SyncSynced || res.Items[0].DependencyState != forge.DepClear {
		t.Fatalf("healthy item #1 was poisoned: %+v", res.Items[0])
	}
	if res.Items[1].SyncState != forge.SyncPaginationIncomplete || res.Items[1].DependencyState != forge.DepUnknown {
		t.Fatalf("truncated item #2 not marked incomplete/unknown: %+v", res.Items[1])
	}
}

func ptrStr(s string) *string { return &s }
