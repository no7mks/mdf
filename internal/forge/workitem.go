package forge

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// WorkItemKind classifies the canonical MDF v4 work item type.
type WorkItemKind string

const (
	KindJot WorkItemKind = "jot"
	KindPRP WorkItemKind = "prp"
	KindBug WorkItemKind = "bug"
)

// WorkItemStatus represents the normalized platform-neutral planning status.
// Read paths normalize external "Todo" into StatusBacklog; write paths never emit "Todo".
type WorkItemStatus string

const (
	StatusDraft      WorkItemStatus = "draft"
	StatusBacklog    WorkItemStatus = "backlog"
	StatusInProgress WorkItemStatus = "in_progress"
	StatusInReview   WorkItemStatus = "in_review"
	StatusDone       WorkItemStatus = "done"
	StatusNotPlanned WorkItemStatus = "not_planned"
	StatusDuplicate  WorkItemStatus = "duplicate"
)

// SyncState describes the completeness of remote work item synchronization.
type SyncState string

const (
	SyncSynced               SyncState = "synced"
	SyncUnsynced             SyncState = "unsynced"
	SyncPaginationIncomplete SyncState = "pagination_incomplete"
)

// DependencyState summarizes whether a work item's blockers are known and satisfied.
type DependencyState string

const (
	DepClear       DependencyState = "clear"
	DepBlocked     DependencyState = "blocked"
	DepUnknown     DependencyState = "unknown"
	DepUnsupported DependencyState = "unsupported"
)

// WorkItemCapabilities captures dynamic platform feature and viewer permission availability.
type WorkItemCapabilities struct {
	HasPlanningStatuses bool `json:"has_planning_statuses"`
	HasIssueTypes       bool `json:"has_issue_types"`
	HasDependencies     bool `json:"has_dependencies"`
	CanCreate           bool `json:"can_create"`
	CanUpdate           bool `json:"can_update"`
	CanSetStatus        bool `json:"can_set_status"`
	CanSetType          bool `json:"can_set_type"`
	CanClose            bool `json:"can_close"`
}

// BlockerRef identifies a blocking issue or child sub-issue.
// Repo is empty for same-repository blockers and populated for cross-repository/cross-project blockers.
type BlockerRef struct {
	ID     string         `json:"id"`
	Repo   string         `json:"repo,omitempty"`
	Number int            `json:"number,omitempty"`
	Title  string         `json:"title,omitempty"`
	State  string         `json:"state,omitempty"` // "open" | "closed"
	Status WorkItemStatus `json:"status,omitempty"`
	URL    string         `json:"url,omitempty"`
}

// WorkItem is the normalized platform-neutral representation of a work item.
type WorkItem struct {
	ID               string               `json:"id"`
	NodeID           string               `json:"node_id,omitempty"`
	Number           int                  `json:"number,omitempty"`
	Title            string               `json:"title"`
	Body             string               `json:"body,omitempty"`
	State            string               `json:"state"` // "open" | "closed"
	StateReason      string               `json:"state_reason,omitempty"`
	Kind             WorkItemKind         `json:"kind,omitempty"`
	IssueType        string               `json:"issue_type,omitempty"`
	Status           WorkItemStatus       `json:"status,omitempty"`
	RawStatus        string               `json:"raw_status,omitempty"`
	URL              string               `json:"url,omitempty"`
	UpdatedAt        time.Time            `json:"updated_at,omitempty"`
	BlockedBy        []BlockerRef         `json:"blocked_by,omitempty"`
	SubIssues        []BlockerRef         `json:"sub_issues,omitempty"`
	DependencyState  DependencyState      `json:"dependency_state"`
	SyncState        SyncState            `json:"sync_state"`
	Degraded         bool                 `json:"degraded,omitempty"`
	Warnings         []string             `json:"warnings,omitempty"`
	Capabilities     WorkItemCapabilities `json:"capabilities,omitempty"`
	DependencyWrites int                  `json:"-"` // Number of blocker-write requests accepted remotely in this call (separate from readback confirmation).
	AcceptedBlockers []string             `json:"-"` // Exact same-repo blocker IDs whose write requests were accepted remotely in this call.
}

// CreateWorkItemInput carries the fields to create a new remote work item.
type CreateWorkItemInput struct {
	Title  string         `json:"title"`
	Body   string         `json:"body,omitempty"`
	Kind   WorkItemKind   `json:"kind,omitempty"`
	Status WorkItemStatus `json:"status,omitempty"`
}

// UpdateWorkItemInput carries optional field updates for an existing remote work item.
type UpdateWorkItemInput struct {
	Title          *string                                    `json:"title,omitempty"`
	Body           *string                                    `json:"body,omitempty"`
	BodyTransform  func(latest string) (next string, ok bool) `json:"-"` // Optional patch applied directly to the adapter's pre-write GET body.
	FilterBlockers func(cur WorkItem, req []string) []string  `json:"-"` // Optional guard evaluated on the adapter's pre-write GET before sending blocker mutations.
	Kind           *WorkItemKind                              `json:"kind,omitempty"`
	Status         *WorkItemStatus                            `json:"status,omitempty"`
	AddBlockedBy   []string                                   `json:"add_blocked_by,omitempty"`
}

// CloseWorkItemInput carries the reason and optional duplicate target when closing a work item.
type CloseWorkItemInput struct {
	Status      WorkItemStatus `json:"status,omitempty"`
	DuplicateOf string         `json:"duplicate_of,omitempty"`
}

// ListWorkItemsOptions filters remote work item listings.
type ListWorkItemsOptions struct {
	State string `json:"state,omitempty"` // "open" | "closed" | "all"
	Limit int    `json:"limit,omitempty"`
}

// ListWorkItemsResult wraps listed work items together with sync completeness and capabilities.
type ListWorkItemsResult struct {
	Items        []WorkItem           `json:"items"`
	SyncState    SyncState            `json:"sync_state"`
	Degraded     bool                 `json:"degraded,omitempty"`
	Warnings     []string             `json:"warnings,omitempty"`
	Capabilities WorkItemCapabilities `json:"capabilities,omitempty"`
}

// ReferencingPRsResult holds open PR numbers referencing a work item plus pagination integrity.
type ReferencingPRsResult struct {
	PRNumbers []int     `json:"pr_numbers,omitempty"`
	SyncState SyncState `json:"sync_state"`
	Warnings  []string  `json:"warnings,omitempty"`
}

// AutoCloseMatch describes a same-repository auto-closing directive detected in text.
type AutoCloseMatch struct {
	Ref   string // Normalized same-repository work item reference, e.g. "#42"
	Match string // Matched directive snippet, e.g. "Fixes #42"
}

// AutoCloseFinder is an optional extension implemented by Git forge clients to locate
// all same-repository auto-closing directives regardless of any single bound work item.
type AutoCloseFinder interface {
	FindAutoCloseKeywords(text string) []AutoCloseMatch
}

// WorkItemClient defines the platform-neutral work item and reference contract
// (implemented by GitHub in Step 5A; GitLab and Feishu attach here in Step 6A).
type WorkItemClient interface {
	GetWorkItem(ctx context.Context, id string) (WorkItem, error)
	ListWorkItems(ctx context.Context, opts ListWorkItemsOptions) (ListWorkItemsResult, error)
	CreateWorkItem(ctx context.Context, in CreateWorkItemInput) (WorkItem, error)
	UpdateWorkItem(ctx context.Context, id string, in UpdateWorkItemInput) (WorkItem, error)
	CloseWorkItem(ctx context.Context, id string, in CloseWorkItemInput) (WorkItem, error)
	AddWorkItemComment(ctx context.Context, id string, body string) error
	ListOpenPRsReferencing(ctx context.Context, itemID string, excludePR int) (ReferencingPRsResult, error)

	FormatWorkItemRef(id string) string
	HasAutoCloseKeyword(text string, itemID string) bool
	ExtractReferencedWorkItems(text string) []string
}

// InferKindFromTitle infers WorkItemKind from the canonical MDF v4 left title prefix.
func InferKindFromTitle(title string) WorkItemKind {
	t := strings.TrimSpace(title)
	switch {
	case strings.HasPrefix(t, "[Jot] "):
		return KindJot
	case strings.HasPrefix(t, "[Bug] "):
		return KindBug
	case strings.HasPrefix(t, "[FINAL] ") || strings.HasPrefix(t, "[RFC v"):
		return KindPRP
	default:
		return ""
	}
}

// AppendUniqueWarning appends w to dst if non-empty and not already present.
func AppendUniqueWarning(dst []string, w string) []string {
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

// VerifyWorkItemReadback verifies persisted fields observed on readback against requested writes,
// marking the item degraded with descriptive warnings whenever any field did not take effect.
func VerifyWorkItemReadback(
	item WorkItem,
	wantTitle *string,
	wantStatus WorkItemStatus,
	wantIssueType string,
	degraded bool,
	warnings []string,
) WorkItem {
	if degraded {
		item.Degraded = true
	}
	for _, w := range warnings {
		item.Warnings = AppendUniqueWarning(item.Warnings, w)
	}
	if wantTitle != nil && item.Title != *wantTitle {
		item.Degraded = true
		item.Warnings = AppendUniqueWarning(item.Warnings, fmt.Sprintf("readback title mismatch on %s: got %q, wanted %q", item.ID, item.Title, *wantTitle))
	}
	if wantStatus != "" && item.Status != wantStatus {
		item.Degraded = true
		actual := string(item.Status)
		if actual == "" {
			actual = "<unset>"
		}
		item.Warnings = AppendUniqueWarning(item.Warnings, fmt.Sprintf("readback status mismatch on %s: got %q (raw %q), wanted %q", item.ID, actual, item.RawStatus, wantStatus))
	}
	if wantIssueType != "" && !strings.EqualFold(item.IssueType, wantIssueType) {
		item.Degraded = true
		actual := item.IssueType
		if actual == "" {
			actual = "<unset>"
		}
		item.Warnings = AppendUniqueWarning(item.Warnings, fmt.Sprintf("readback issueType mismatch on %s: got %q, wanted %q", item.ID, actual, wantIssueType))
	}
	return item
}

// VerifyBlockersReadback checks whether every requested same-repository blocker ID is present
// in item.BlockedBy after readback, returning the possibly-degraded item and any unconfirmed blocker IDs.
func VerifyBlockersReadback(item WorkItem, wantBlockers []string) (WorkItem, []string) {
	if len(wantBlockers) == 0 {
		return item, nil
	}
	have := make(map[string]bool, len(item.BlockedBy))
	for _, b := range item.BlockedBy {
		if b.Repo != "" {
			continue
		}
		if id := strings.TrimSpace(b.ID); id != "" {
			have[id] = true
		}
	}
	var missing []string
	seen := make(map[string]bool, len(wantBlockers))
	for _, raw := range wantBlockers {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if !have[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		item.Degraded = true
		item.Warnings = AppendUniqueWarning(item.Warnings, fmt.Sprintf("readback missing blocker(s) on %s: %s", item.ID, strings.Join(missing, ", ")))
	}
	return item, missing
}
