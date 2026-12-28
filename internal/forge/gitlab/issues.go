package gitlab

import (
	"context"
	"encoding/json"
	"errors"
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

var _ forge.WorkItemClient = (*Client)(nil)
var _ forge.AutoCloseFinder = (*Client)(nil)

var (
	glIssueRefRe           = regexp.MustCompile(`(?i)(?:([A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)+))?#([1-9][0-9]*)`)
	glAutoCloseLeadRe      = regexp.MustCompile(`(?i)\b(?:clos(?:e[sd]?|ing)|fix(?:e[sd]|ing)?|resolv(?:e[sd]?|ing)|implement(?:s|ed|ing)?)\b\s*:?\s*(?:issues?\b\s+)?`)
	glAutoCloseRefPrefixRe = regexp.MustCompile(`^(?i)(?:([A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)+)#([1-9][0-9]*)|#([1-9][0-9]*)|https?://([^/\s?#]+)/([A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)+)/-/(?:issues|work_items)/([1-9][0-9]*))`)
	glAutoCloseSepPrefixRe = regexp.MustCompile(`(?i)^(?:\s*(?:,\s*(?:(?:and|&)\s+)?|\band\b\s+|&\s*)|\s+)(?:issues?\b\s+)?`)

	statusToLabel = map[forge.WorkItemStatus]string{
		forge.StatusDraft:      "Draft",
		forge.StatusBacklog:    "status::backlog",
		forge.StatusInProgress: "status::in-progress",
		forge.StatusInReview:   "status::in-review",
		forge.StatusDone:       "status::done",
		forge.StatusNotPlanned: "status::not-planned",
		forge.StatusDuplicate:  "status::duplicate",
	}
	labelToStatus = map[string]forge.WorkItemStatus{
		"draft":               forge.StatusDraft,
		"status::backlog":     forge.StatusBacklog,
		"backlog":             forge.StatusBacklog,
		"status::todo":        forge.StatusBacklog,
		"todo":                forge.StatusBacklog,
		"status::in-progress": forge.StatusInProgress,
		"status::in-review":   forge.StatusInReview,
		"status::done":        forge.StatusDone,
		"status::not-planned": forge.StatusNotPlanned,
		"wontfix":             forge.StatusNotPlanned,
		"status::duplicate":   forge.StatusDuplicate,
		"duplicate":           forge.StatusDuplicate,
	}
)

type glIssue struct {
	ID          int64     `json:"id"`
	ProjectID   int64     `json:"project_id"`
	IID         int       `json:"iid"`
	Title       string    `json:"title"`
	Description string    `json:"description"`
	State       string    `json:"state"`
	Labels      []string  `json:"labels"`
	WebURL      string    `json:"web_url"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type glIssueLink struct {
	IID       int    `json:"iid"`
	ProjectID int64  `json:"project_id"`
	Title     string `json:"title"`
	State     string `json:"state"`
	WebURL    string `json:"web_url"`
	LinkType  string `json:"link_type"`
}

func extractGitLabProjectFromURL(raw string) string {
	const marker = "/-/issues/"
	idx := strings.Index(raw, marker)
	if idx < 0 {
		return ""
	}
	prefix := raw[:idx]
	schemeIdx := strings.Index(prefix, "://")
	if schemeIdx < 0 {
		return ""
	}
	rest := prefix[schemeIdx+len("://"):]
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		return ""
	}
	return strings.Trim(rest[slash+1:], "/")
}

func parseGitLabIssueNumber(id string) (int, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(id), "#"))
	if err != nil || n <= 0 {
		return 0, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid GitLab work item id %q (expected #<iid>)", id))
	}
	return n, nil
}

func normalizeGitLabIssueState(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "opened", "open":
		return "open", nil
	case "closed":
		return "closed", nil
	default:
		return "", errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("invalid GitLab issue state %q", raw))
	}
}

func gitlabTypeLabel(kind forge.WorkItemKind) (string, string) {
	switch kind {
	case forge.KindPRP:
		return "type::prp", "Feature"
	case forge.KindBug:
		return "bug", "Bug"
	default:
		return "", ""
	}
}

func inferGitLabKindAndType(labels []string, title string) (forge.WorkItemKind, string) {
	for _, lbl := range labels {
		switch strings.ToLower(strings.TrimSpace(lbl)) {
		case "type::prp":
			return forge.KindPRP, "Feature"
		case "bug":
			return forge.KindBug, "Bug"
		}
	}
	// Fallback to title left prefix keeps IssueType strictly empty so silently ignored label writes fail readback.
	return forge.InferKindFromTitle(title), ""
}

func computeControlledLabelDiff(existing []string, wantKind *forge.WorkItemKind, wantStatus *forge.WorkItemStatus) (addLabels, removeLabels []string, err error) {
	have := make(map[string]bool, len(existing))
	for _, lbl := range existing {
		have[strings.ToLower(strings.TrimSpace(lbl))] = true
	}
	if wantKind != nil {
		targetLbl, _ := gitlabTypeLabel(*wantKind)
		targetLow := strings.ToLower(targetLbl)
		for _, lbl := range existing {
			low := strings.ToLower(strings.TrimSpace(lbl))
			if (low == "type::prp" || low == "bug") && low != targetLow {
				removeLabels = append(removeLabels, lbl)
			}
		}
		if targetLbl != "" && !have[targetLow] {
			addLabels = append(addLabels, targetLbl)
		}
	}
	if wantStatus != nil {
		targetLbl, ok := statusToLabel[*wantStatus]
		if !ok {
			return nil, nil, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unsupported work item status %q for write", *wantStatus))
		}
		targetLow := strings.ToLower(targetLbl)
		for _, lbl := range existing {
			low := strings.ToLower(strings.TrimSpace(lbl))
			if _, isCtrl := labelToStatus[low]; isCtrl && low != targetLow {
				removeLabels = append(removeLabels, lbl)
			}
		}
		if !have[targetLow] {
			addLabels = append(addLabels, targetLbl)
		}
	}
	sort.Strings(addLabels)
	sort.Strings(removeLabels)
	return addLabels, removeLabels, nil
}

// isConfirmableLinksUnsupported returns true ONLY for explicit 403/404/501 route/license/tier
// unavailability after GET .../issues/<iid> succeeded; auth/missing-status/rate-limit/generic-403/
// ambiguous-404/5xx/truncation MUST return false.
func isConfirmableLinksUnsupported(err error) bool {
	var apiErr glabAPIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.status != 403 && apiErr.status != 404 && apiErr.status != 501 {
		return false
	}
	if hasGLABAuthHint(apiErr.msg) || (apiErr.status == 403 && forge.IsTransient(err)) {
		return false
	}
	for _, h := range []string{
		"license", "paid tier", "gitlab tier", "free tier", "higher tier",
		"ultimate", "premium", "starter",
		"feature is disabled", "feature not available", "feature flag",
		"issue links are not available", "linked issues feature",
		"does not support issue links", "requires a paid", "requires gitlab",
	} {
		if strings.Contains(apiErr.msg, h) {
			return true
		}
	}
	if apiErr.status == 404 || apiErr.status == 501 {
		for _, h := range []string{"route not found", "no route matches", "endpoint not found", "unknown api route", "api endpoint is not available", "not implemented"} {
			if strings.Contains(apiErr.msg, h) {
				return true
			}
		}
	}
	return false
}

func (c *Client) getRawIssue(ctx context.Context, num int) (glIssue, error) {
	path := fmt.Sprintf("%s/issues/%d", c.projectPrefix(), num)
	body, _, err := c.apiCall(ctx, "GET", path, nil, nil)
	if err != nil {
		return glIssue{}, err
	}
	var iss glIssue
	if err := json.Unmarshal(body, &iss); err != nil || iss.IID <= 0 {
		return glIssue{}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("invalid GitLab issue payload from %s", path))
	}
	return iss, nil
}

func (c *Client) fetchIssueLinks(ctx context.Context, num int, selfProjectID int64) ([]forge.BlockerRef, forge.DependencyState, bool, bool, string, error) {
	links, inc, err := paginateArray[glIssueLink](ctx, c, fmt.Sprintf("%s/issues/%d/links", c.projectPrefix(), num), nil)
	if err != nil {
		if isConfirmableLinksUnsupported(err) {
			return nil, forge.DepUnsupported, true, false, fmt.Sprintf("GitLab issue links API unavailable on %s; dependency checks degraded", c.Repo.Slug()), nil
		}
		return nil, forge.DepUnknown, false, inc, "", err
	}
	depState := forge.DepClear
	selfSlug := c.Repo.Slug()
	var blockers []forge.BlockerRef
	for _, lk := range links {
		if !strings.EqualFold(strings.TrimSpace(lk.LinkType), "is_blocked_by") {
			continue
		}
		st := "open"
		if strings.EqualFold(strings.TrimSpace(lk.State), "closed") {
			st = "closed"
		} else {
			depState = forge.DepBlocked
		}
		extRepo := ""
		if selfProjectID > 0 && lk.ProjectID > 0 && lk.ProjectID != selfProjectID {
			if slug := extractGitLabProjectFromURL(lk.WebURL); slug != "" {
				extRepo = slug
			} else {
				extRepo = fmt.Sprintf("project:%d", lk.ProjectID)
			}
		} else if slug := extractGitLabProjectFromURL(lk.WebURL); slug != "" && selfSlug != "/" && !strings.EqualFold(slug, selfSlug) {
			extRepo = slug
		}
		id := fmt.Sprintf("#%d", lk.IID)
		if extRepo != "" {
			id = fmt.Sprintf("%s#%d", extRepo, lk.IID)
		}
		blockers = append(blockers, forge.BlockerRef{ID: id, Repo: extRepo, Number: lk.IID, Title: lk.Title, State: st, URL: lk.WebURL})
	}
	return blockers, depState, false, false, "", nil
}

func (c *Client) buildWorkItem(iss glIssue, blockers []forge.BlockerRef, depState forge.DependencyState, hasDeps bool, syncState forge.SyncState, degraded bool, warnings []string) (forge.WorkItem, error) {
	state, err := normalizeGitLabIssueState(iss.State)
	if err != nil {
		return forge.WorkItem{}, err
	}
	kind, issueType := inferGitLabKindAndType(iss.Labels, iss.Title)
	var status forge.WorkItemStatus
	rawStatus := ""
	for _, lbl := range iss.Labels {
		if st, ok := labelToStatus[strings.ToLower(strings.TrimSpace(lbl))]; ok {
			status, rawStatus = st, strings.TrimSpace(lbl)
			break
		}
	}
	nodeID := ""
	if iss.ID > 0 {
		nodeID = strconv.FormatInt(iss.ID, 10)
	}
	return forge.WorkItem{
		ID: fmt.Sprintf("#%d", iss.IID), NodeID: nodeID, Number: iss.IID,
		Title: iss.Title, Body: iss.Description, State: state,
		Kind: kind, IssueType: issueType, Status: status, RawStatus: rawStatus,
		URL: iss.WebURL, UpdatedAt: iss.UpdatedAt, BlockedBy: blockers,
		DependencyState: depState, SyncState: syncState, Degraded: degraded, Warnings: warnings,
		Capabilities: forge.WorkItemCapabilities{
			HasPlanningStatuses: true, HasIssueTypes: true, HasDependencies: hasDeps,
			CanCreate: true, CanUpdate: true, CanSetStatus: true, CanSetType: true, CanClose: true,
		},
	}, nil
}

// GetWorkItem fetches a single GitLab issue and bounded-paginated blocking links.
func (c *Client) GetWorkItem(ctx context.Context, id string) (forge.WorkItem, error) {
	num, err := parseGitLabIssueNumber(id)
	if err != nil {
		return forge.WorkItem{}, err
	}
	iss, err := c.getRawIssue(ctx, num)
	if err != nil {
		return forge.WorkItem{}, err
	}
	blockers, depState, unsup, inc, warn, lErr := c.fetchIssueLinks(ctx, num, iss.ProjectID)
	var warnings []string
	if warn != "" {
		warnings = forge.AppendUniqueWarning(warnings, warn)
	}
	if lErr != nil {
		syncSt := forge.SyncUnsynced
		if inc {
			syncSt = forge.SyncPaginationIncomplete
		}
		item, bErr := c.buildWorkItem(iss, nil, forge.DepUnknown, false, syncSt, false, forge.AppendUniqueWarning(warnings, lErr.Error()))
		if bErr != nil {
			return forge.WorkItem{}, bErr
		}
		return item, lErr
	}
	return c.buildWorkItem(iss, blockers, depState, !unsup, forge.SyncSynced, unsup, warnings)
}

// ListWorkItems lists GitLab issues with bounded pagination and blocking links for opened items.
func (c *Client) ListWorkItems(ctx context.Context, opts forge.ListWorkItemsOptions) (forge.ListWorkItemsResult, error) {
	glState := map[string]string{"": "opened", "open": "opened", "closed": "closed", "all": "all"}[strings.ToLower(strings.TrimSpace(opts.State))]
	if glState == "" {
		return forge.ListWorkItemsResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid work item list state %q", opts.State))
	}
	issues, inc, pErr := paginateArray[glIssue](ctx, c, c.projectPrefix()+"/issues", url.Values{"state": {glState}})
	if pErr != nil && !inc {
		return forge.ListWorkItemsResult{SyncState: forge.SyncUnsynced}, pErr
	}

	all := make([]forge.WorkItem, 0, len(issues))
	var (
		linksUnsupported, degraded bool
		warnings                   []string
	)
	for _, iss := range issues {
		st, sErr := normalizeGitLabIssueState(iss.State)
		if sErr != nil {
			return forge.ListWorkItemsResult{SyncState: forge.SyncUnsynced}, sErr
		}
		var blockers []forge.BlockerRef
		depState, itemSync, itemWarns := forge.DepClear, forge.SyncSynced, []string(nil)
		if linksUnsupported {
			depState = forge.DepUnsupported
		} else if st == "open" {
			b, ds, unsup, lInc, warn, lErr := c.fetchIssueLinks(ctx, iss.IID, iss.ProjectID)
			warnings = forge.AppendUniqueWarning(warnings, warn)
			itemWarns = forge.AppendUniqueWarning(itemWarns, warn)
			switch {
			case unsup:
				linksUnsupported, degraded, depState = true, true, forge.DepUnsupported
			case lErr != nil:
				depState, itemSync = forge.DepUnknown, forge.SyncUnsynced
				if lInc {
					itemSync = forge.SyncPaginationIncomplete
				}
				warnings = forge.AppendUniqueWarning(warnings, lErr.Error())
				itemWarns = forge.AppendUniqueWarning(itemWarns, lErr.Error())
			default:
				blockers, depState = b, ds
			}
		}
		item, bErr := c.buildWorkItem(iss, blockers, depState, !linksUnsupported, itemSync, linksUnsupported, itemWarns)
		if bErr != nil {
			return forge.ListWorkItemsResult{SyncState: forge.SyncUnsynced}, bErr
		}
		all = append(all, item)
	}

	res := forge.ListWorkItemsResult{
		Items: all, SyncState: forge.SyncSynced, Degraded: degraded, Warnings: warnings,
		Capabilities: forge.WorkItemCapabilities{
			HasPlanningStatuses: true, HasIssueTypes: true, HasDependencies: !linksUnsupported,
			CanCreate: true, CanUpdate: true, CanSetStatus: true, CanSetType: true, CanClose: true,
		},
	}
	if pErr != nil {
		for i := range res.Items {
			res.Items[i].SyncState, res.Items[i].DependencyState = forge.SyncPaginationIncomplete, forge.DepUnknown
		}
		res.SyncState = forge.SyncPaginationIncomplete
		res.Warnings = forge.AppendUniqueWarning(res.Warnings, pErr.Error())
		return res, pErr
	}
	return res, nil
}

// CreateWorkItem creates a GitLab issue with controlled labels and mandatory readback.
func (c *Client) CreateWorkItem(ctx context.Context, in forge.CreateWorkItemInput) (forge.WorkItem, error) {
	if strings.TrimSpace(in.Title) == "" {
		return forge.WorkItem{}, errcode.New(errcode.ErrInvalidUsage, "CreateWorkItem requires a non-empty title")
	}
	var labels []string
	wantStatus, wantType := forge.WorkItemStatus(""), ""
	if lbl, tn := gitlabTypeLabel(in.Kind); lbl != "" {
		labels, wantType = append(labels, lbl), tn
	}
	if in.Status != "" {
		lbl, ok := statusToLabel[in.Status]
		if !ok {
			return forge.WorkItem{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unsupported work item status %q for write", in.Status))
		}
		labels, wantStatus = append(labels, lbl), in.Status
	}
	payload := map[string]any{"title": in.Title}
	if in.Body != "" {
		payload["description"] = in.Body
	}
	if len(labels) > 0 {
		payload["labels"] = strings.Join(labels, ",")
	}
	body, _, err := c.apiCall(ctx, "POST", c.projectPrefix()+"/issues", nil, payload)
	if err != nil {
		return forge.WorkItem{}, err
	}
	var created glIssue
	if err := json.Unmarshal(body, &created); err != nil || created.IID <= 0 {
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeResponse, "created GitLab issue returned invalid iid")
	}
	item, err := c.GetWorkItem(ctx, fmt.Sprintf("#%d", created.IID))
	if err != nil {
		if item.ID != "" && item.SyncState != forge.SyncSynced {
			return forge.VerifyWorkItemReadback(item, &in.Title, wantStatus, wantType, true, []string{err.Error()}), nil
		}
		return item, err
	}
	return forge.VerifyWorkItemReadback(item, &in.Title, wantStatus, wantType, false, nil), nil
}

// UpdateWorkItem updates title/description and controlled label diffs (preserving custom labels) with readback.
func (c *Client) UpdateWorkItem(ctx context.Context, id string, in forge.UpdateWorkItemInput) (forge.WorkItem, error) {
	num, err := parseGitLabIssueNumber(id)
	if err != nil {
		return forge.WorkItem{}, err
	}
	rawCur, err := c.getRawIssue(ctx, num)
	if err != nil {
		return forge.WorkItem{}, err
	}
	addLabels, removeLabels, err := computeControlledLabelDiff(rawCur.Labels, in.Kind, in.Status)
	if err != nil {
		return forge.WorkItem{}, err
	}
	payload := map[string]any{}
	if in.Title != nil {
		payload["title"] = *in.Title
	}
	if in.Body != nil {
		payload["description"] = *in.Body
	} else if in.BodyTransform != nil {
		if next, ok := in.BodyTransform(rawCur.Description); ok && next != rawCur.Description {
			payload["description"] = next
		}
	}
	if len(addLabels) > 0 {
		payload["add_labels"] = strings.Join(addLabels, ",")
	}
	if len(removeLabels) > 0 {
		payload["remove_labels"] = strings.Join(removeLabels, ",")
	}
	if len(payload) > 0 {
		if _, _, err := c.apiCall(ctx, "PUT", fmt.Sprintf("%s/issues/%d", c.projectPrefix(), num), nil, payload); err != nil {
			return forge.WorkItem{}, err
		}
	}

	var (
		wantBlockers     []string
		degraded         bool
		warnings         []string
		acceptedBlockers []string
	)
	addBlockers := in.AddBlockedBy
	if in.FilterBlockers != nil && len(addBlockers) > 0 {
		addBlockers = in.FilterBlockers(forge.WorkItem{ID: fmt.Sprintf("#%d", rawCur.IID), Body: rawCur.Description}, addBlockers)
	}
	if len(addBlockers) > 0 {
		var targetIIDs []int
		seen := make(map[int]bool, len(addBlockers))
		for _, raw := range addBlockers {
			tNum, pErr := parseGitLabIssueNumber(raw)
			if pErr != nil {
				return forge.WorkItem{}, pErr
			}
			if seen[tNum] {
				continue
			}
			seen[tNum] = true
			targetIIDs = append(targetIIDs, tNum)
			wantBlockers = append(wantBlockers, fmt.Sprintf("#%d", tNum))
		}
		curBlockers, _, unsup, _, lWarn, lErr := c.fetchIssueLinks(ctx, num, rawCur.ProjectID)
		if lWarn != "" {
			warnings = forge.AppendUniqueWarning(warnings, lWarn)
		}
		switch {
		case unsup:
			degraded = true
		case lErr != nil:
			if code, ok := errcode.CodeOf(lErr); ok && (code == errcode.ErrForgeAuth || code == errcode.ErrForgeResponse || code == errcode.ErrForgeNotFound) {
				degraded = true
				warnings = forge.AppendUniqueWarning(warnings, fmt.Sprintf("could not read existing issue links on #%d: %v", num, lErr))
			} else {
				return forge.WorkItem{}, lErr
			}
		default:
			have := make(map[int]bool, len(curBlockers))
			for _, b := range curBlockers {
				if b.Repo != "" {
					continue
				}
				have[b.Number] = true
			}
			targetProjectID := any(c.Repo.Slug())
			if rawCur.ProjectID > 0 {
				targetProjectID = rawCur.ProjectID
			}
			for _, tNum := range targetIIDs {
				if have[tNum] {
					continue
				}
				linkPayload := map[string]any{
					"target_project_id": targetProjectID,
					"target_issue_iid":  tNum,
					"link_type":         "is_blocked_by",
				}
				if _, _, lkErr := c.apiCall(ctx, "POST", fmt.Sprintf("%s/issues/%d/links", c.projectPrefix(), num), nil, linkPayload); lkErr != nil {
					var apiErr glabAPIError
					if errors.As(lkErr, &apiErr) && apiErr.status == 409 {
						continue
					}
					if isConfirmableLinksUnsupported(lkErr) {
						degraded = true
						warnings = forge.AppendUniqueWarning(warnings, fmt.Sprintf("GitLab issue links API unavailable on %s; dependency checks degraded", c.Repo.Slug()))
						break
					}
					if code, ok := errcode.CodeOf(lkErr); ok && code == errcode.ErrForgeAuth {
						degraded = true
						warnings = forge.AppendUniqueWarning(warnings, fmt.Sprintf("failed to add blocker #%d on #%d: %v", tNum, num, lkErr))
						break
					}
					return forge.WorkItem{}, lkErr
				}
				acceptedBlockers = append(acceptedBlockers, fmt.Sprintf("#%d", tNum))
			}
		}
	}

	var wantStatus forge.WorkItemStatus
	if in.Status != nil {
		wantStatus = *in.Status
	}
	wantType := ""
	if in.Kind != nil {
		_, wantType = gitlabTypeLabel(*in.Kind)
	}
	item, err := c.GetWorkItem(ctx, fmt.Sprintf("#%d", num))
	if err != nil {
		if item.ID != "" && item.SyncState != forge.SyncSynced {
			degraded = true
			warnings = forge.AppendUniqueWarning(warnings, err.Error())
			out := forge.VerifyWorkItemReadback(item, in.Title, wantStatus, wantType, degraded, warnings)
			out.DependencyWrites = len(acceptedBlockers)
			out.AcceptedBlockers = acceptedBlockers
			return out, nil
		}
		return item, err
	}
	out := forge.VerifyWorkItemReadback(item, in.Title, wantStatus, wantType, degraded, warnings)
	out, _ = forge.VerifyBlockersReadback(out, wantBlockers)
	out.DependencyWrites = len(acceptedBlockers)
	out.AcceptedBlockers = acceptedBlockers
	return out, nil
}

// CloseWorkItem closes a GitLab issue with state_event="close" and controlled status label diff, then reads back.
func (c *Client) CloseWorkItem(ctx context.Context, id string, in forge.CloseWorkItemInput) (forge.WorkItem, error) {
	num, err := parseGitLabIssueNumber(id)
	if err != nil {
		return forge.WorkItem{}, err
	}
	targetStatus := in.Status
	if targetStatus == "" {
		targetStatus = forge.StatusDone
	}
	if targetStatus != forge.StatusDone && targetStatus != forge.StatusNotPlanned && targetStatus != forge.StatusDuplicate {
		return forge.WorkItem{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid close status %q", targetStatus))
	}
	dupRef := ""
	if strings.TrimSpace(in.DuplicateOf) != "" {
		if targetStatus != forge.StatusDuplicate {
			return forge.WorkItem{}, errcode.New(errcode.ErrInvalidUsage, "--duplicate-of requires close status 'duplicate'")
		}
		dupNum, err := parseGitLabIssueNumber(in.DuplicateOf)
		if err != nil {
			return forge.WorkItem{}, err
		}
		dupRef = fmt.Sprintf("#%d", dupNum)
	}
	rawCur, err := c.getRawIssue(ctx, num)
	if err != nil {
		return forge.WorkItem{}, err
	}
	addLabels, removeLabels, err := computeControlledLabelDiff(rawCur.Labels, nil, &targetStatus)
	if err != nil {
		return forge.WorkItem{}, err
	}
	payload := map[string]any{"state_event": "close"}
	if len(addLabels) > 0 {
		payload["add_labels"] = strings.Join(addLabels, ",")
	}
	if len(removeLabels) > 0 {
		payload["remove_labels"] = strings.Join(removeLabels, ",")
	}
	if _, _, err := c.apiCall(ctx, "PUT", fmt.Sprintf("%s/issues/%d", c.projectPrefix(), num), nil, payload); err != nil {
		return forge.WorkItem{}, err
	}
	item, err := c.GetWorkItem(ctx, fmt.Sprintf("#%d", num))
	if err != nil {
		return item, err
	}
	degraded, warnings := false, []string(nil)
	if item.State != "closed" {
		degraded = true
		warnings = append(warnings, fmt.Sprintf("readback after close on %s still shows state=%q", item.ID, item.State))
	}
	if dupRef != "" {
		degraded = true
		warnings = append(warnings, fmt.Sprintf("GitLab REST close cannot attach native duplicate link to %s; record manually", dupRef))
	}
	return forge.VerifyWorkItemReadback(item, nil, targetStatus, "", degraded, warnings), nil
}

// AddWorkItemComment appends a note to a GitLab issue.
func (c *Client) AddWorkItemComment(ctx context.Context, id string, body string) error {
	num, err := parseGitLabIssueNumber(id)
	if err != nil {
		return err
	}
	if strings.TrimSpace(body) == "" {
		return errcode.New(errcode.ErrInvalidUsage, "AddWorkItemComment requires a non-empty body")
	}
	_, _, err = c.apiCall(ctx, "POST", fmt.Sprintf("%s/issues/%d/notes", c.projectPrefix(), num), nil, map[string]string{"body": body})
	return err
}

// ListOpenPRsReferencing bounded-paginates opened MRs and returns IIDs referencing itemID.
func (c *Client) ListOpenPRsReferencing(ctx context.Context, itemID string, excludePR int) (forge.ReferencingPRsResult, error) {
	targetRef := c.FormatWorkItemRef(itemID)
	if targetRef == "" {
		return forge.ReferencingPRsResult{SyncState: forge.SyncUnsynced}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid GitLab work item id %q", itemID))
	}
	mrs, inc, err := paginateArray[glMergeRequest](ctx, c, c.projectPrefix()+"/merge_requests", url.Values{"state": {"opened"}})
	var matched []int
	for _, mr := range mrs {
		if mr.IID <= 0 || mr.IID == excludePR {
			continue
		}
		for _, r := range c.ExtractReferencedWorkItems(mr.Title + "\n" + mr.Description) {
			if r == targetRef {
				matched = append(matched, mr.IID)
				break
			}
		}
	}
	sort.Ints(matched)
	if err != nil {
		if inc {
			return forge.ReferencingPRsResult{PRNumbers: matched, SyncState: forge.SyncPaginationIncomplete, Warnings: []string{err.Error()}}, err
		}
		return forge.ReferencingPRsResult{PRNumbers: matched, SyncState: forge.SyncUnsynced}, err
	}
	return forge.ReferencingPRsResult{PRNumbers: matched, SyncState: forge.SyncSynced}, nil
}

// FormatWorkItemRef formats a GitLab issue ID as "#<iid>".
func (c *Client) FormatWorkItemRef(id string) string {
	num, err := parseGitLabIssueNumber(id)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("#%d", num)
}

func isWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func insideRefSpan(spans [][]int, pos int) bool {
	for _, s := range spans {
		if pos >= s[0] && pos < s[1] {
			return true
		}
	}
	return false
}

// FindAutoCloseKeywords returns deduplicated same-project GitLab auto-closing directives
// found in text in order of first appearance using GitLab's default closing pattern
// (supports all verb forms, optional "issue(s)", space/comma/"and"/"&" lists, #IID, subgroups,
// and full /-/issues/<IID> or /-/work_items/<IID> URLs).
func (c *Client) FindAutoCloseKeywords(text string) []forge.AutoCloseMatch {
	if text == "" {
		return nil
	}
	slug := c.Repo.Slug()
	wantHost := c.Repo.Host
	if wantHost == "" {
		wantHost = "gitlab.com"
	}
	refSpans := glIssueRefRe.FindAllStringIndex(text, -1)
	seen := make(map[string]struct{})
	var out []forge.AutoCloseMatch
	for _, lead := range glAutoCloseLeadRe.FindAllStringIndex(text, -1) {
		if insideRefSpan(refSpans, lead[0]) {
			continue
		}
		leadStart := lead[0]
		pos := lead[1]
		for pos < len(text) {
			idx := glAutoCloseRefPrefixRe.FindStringSubmatchIndex(text[pos:])
			if len(idx) < 14 {
				break
			}
			refEnd := pos + idx[1]
			if refEnd < len(text) && text[refEnd] >= '0' && text[refEnd] <= '9' {
				break
			}
			var host, proj, numStr string
			switch {
			case idx[2] >= 0 && idx[4] >= 0: // group/sub/repo#IID
				proj = text[pos+idx[2] : pos+idx[3]]
				numStr = text[pos+idx[4] : pos+idx[5]]
			case idx[6] >= 0: // #IID
				numStr = text[pos+idx[6] : pos+idx[7]]
			case idx[8] >= 0 && idx[10] >= 0 && idx[12] >= 0: // full issues / work_items URL
				host = text[pos+idx[8] : pos+idx[9]]
				proj = text[pos+idx[10] : pos+idx[11]]
				numStr = text[pos+idx[12] : pos+idx[13]]
			default:
				break
			}
			sameTarget := (host == "" || strings.EqualFold(host, wantHost)) &&
				(proj == "" || slug == "/" || strings.EqualFold(proj, slug))
			if sameTarget && numStr != "" {
				ref := "#" + numStr
				if _, dup := seen[ref]; !dup {
					seen[ref] = struct{}{}
					out = append(out, forge.AutoCloseMatch{
						Ref:   ref,
						Match: strings.TrimSpace(text[leadStart:refEnd]),
					})
				}
			}
			sep := glAutoCloseSepPrefixRe.FindStringIndex(text[refEnd:])
			if len(sep) < 2 {
				break
			}
			pos = refEnd + sep[1]
		}
	}
	return out
}

// HasAutoCloseKeyword reports whether text contains a GitLab auto-closing keyword targeting itemID.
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

// ExtractReferencedWorkItems extracts deduplicated "#<iid>" references targeting this GitLab project.
func (c *Client) ExtractReferencedWorkItems(text string) []string {
	slug, seen := c.Repo.Slug(), map[string]bool{}
	var out []string
	for _, idx := range glIssueRefRe.FindAllStringSubmatchIndex(text, -1) {
		if len(idx) < 6 || (idx[0] > 0 && isWordByte(text[idx[0]-1])) || (idx[1] < len(text) && text[idx[1]] >= '0' && text[idx[1]] <= '9') {
			continue
		}
		if idx[2] >= 0 && slug != "/" && !strings.EqualFold(text[idx[2]:idx[3]], slug) {
			continue
		}
		ref := "#" + text[idx[4]:idx[5]]
		if !seen[ref] {
			seen[ref] = true
			out = append(out, ref)
		}
	}
	return out
}
