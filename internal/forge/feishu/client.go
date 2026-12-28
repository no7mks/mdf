package feishu

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
)

const (
	connectorEnvVar  = "MDF_FEISHU_CONNECTOR"
	defaultConnector = "mdf-feishu-connector"
)

var (
	shortCodeExactRe = regexp.MustCompile(`^(?:JOT|PRP|BUG)-[A-Z0-9]{2,16}$`)
	shortCodeFindRe  = regexp.MustCompile(`\b(?:JOT|PRP|BUG)-[A-Z0-9]{2,16}\b`)
	titlePrefixRe    = regexp.MustCompile(`^(\[(?:Jot|Bug|FINAL|RFC v[1-9][0-9]*)\]) (.+)$`)

	blockedAgentNames = map[string]bool{
		"claude": true, "claude-code": true, "codex": true, "codex-cli": true,
		"agy": true, "orca": true, "gemini": true, "cursor": true,
		"aider": true, "copilot": true, "cline": true, "opencode": true, "windsurf": true,
	}
	readStatusMap = map[string]forge.WorkItemStatus{
		"draft": forge.StatusDraft, "backlog": forge.StatusBacklog, "todo": forge.StatusBacklog,
		"in_progress": forge.StatusInProgress, "in progress": forge.StatusInProgress,
		"in_review": forge.StatusInReview, "in review": forge.StatusInReview,
		"done": forge.StatusDone, "not_planned": forge.StatusNotPlanned,
		"not planned": forge.StatusNotPlanned, "duplicate": forge.StatusDuplicate,
	}
	validWriteStatuses = map[forge.WorkItemStatus]bool{
		forge.StatusDraft: true, forge.StatusBacklog: true, forge.StatusInProgress: true,
		forge.StatusInReview: true, forge.StatusDone: true, forge.StatusNotPlanned: true, forge.StatusDuplicate: true,
	}
)

// Client implements forge.WorkItemClient via an external non-Agent stdio JSON connector.
type Client struct {
	SpaceURI  string
	Connector string
	Runner    forge.ExecRunner
	WorkDir   string
}

var _ forge.WorkItemClient = (*Client)(nil)

func (c *Client) runner() forge.ExecRunner {
	if c.Runner != nil {
		return c.Runner
	}
	return forge.OSExecRunner{}
}

func (c *Client) resolveConnector() (string, error) {
	bin := strings.TrimSpace(c.Connector)
	if bin == "" {
		bin = strings.TrimSpace(os.Getenv(connectorEnvVar))
	}
	if bin == "" {
		bin = defaultConnector
	}
	base := bin
	if idx := strings.LastIndexAny(base, `/\`); idx >= 0 {
		base = base[idx+1:]
	}
	base = strings.ToLower(base)
	for _, ext := range []string{".exe", ".cmd", ".bat", ".sh", ".ps1"} {
		base = strings.TrimSuffix(base, ext)
	}
	if blockedAgentNames[base] {
		return "", errcode.New(errcode.ErrConfigInvalid,
			fmt.Sprintf("%s=%q points to external Agent CLI %q, which MDF CLI strictly refuses to invoke; provide a non-Agent connector or use 'mdf jot --local' / host Feishu skill + 'mdf tree --offline'", connectorEnvVar, bin, base))
	}
	return bin, nil
}

type connectorRequest struct {
	Version  int            `json:"version"`
	Op       string         `json:"op"`
	SpaceURI string         `json:"space_uri"`
	ID       string         `json:"id,omitempty"`
	State    string         `json:"state,omitempty"`
	Input    map[string]any `json:"input,omitempty"`
}

type connectorItem struct {
	ShortCode string             `json:"short_code,omitempty"`
	URL       string             `json:"url,omitempty"`
	NodeID    string             `json:"node_id,omitempty"`
	Title     string             `json:"title,omitempty"`
	Body      string             `json:"body,omitempty"`
	State     string             `json:"state,omitempty"`
	Kind      string             `json:"kind,omitempty"`
	Status    string             `json:"status,omitempty"`
	BlockedBy []forge.BlockerRef `json:"blocked_by,omitempty"`
	Degraded  bool               `json:"degraded,omitempty"`
}

type connectorResponse struct {
	OK              bool            `json:"ok"`
	SyncState       string          `json:"sync_state,omitempty"`
	Item            *connectorItem  `json:"item,omitempty"`
	Items           []connectorItem `json:"items,omitempty"`
	OpenPRs         json.RawMessage `json:"open_prs,omitempty"`
	HasOpenPRsCheck bool            `json:"has_open_prs_check,omitempty"`
	Warnings        []string        `json:"warnings,omitempty"`
	ErrorCode       string          `json:"error_code,omitempty"`
	Message         string          `json:"message,omitempty"`
}

func isPreLaunchMissing(err error) bool {
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "not found in path") || strings.Contains(low, "no such file or directory") || strings.Contains(low, "permission denied")
}

// call invokes the external non-Agent connector. definiteReject==true means no remote document could have been created.
func (c *Client) call(ctx context.Context, req connectorRequest) (resp connectorResponse, definiteReject bool, err error) {
	bin, err := c.resolveConnector()
	if err != nil {
		return resp, true, err
	}
	req.Version, req.SpaceURI = 1, c.SpaceURI
	payload, err := json.Marshal(req)
	if err != nil {
		return resp, true, errcode.Wrap(errcode.ErrInternal, "marshal feishu connector request", err)
	}
	res, rErr := c.runner().Run(ctx, c.WorkDir, nil, payload, bin)
	if rErr != nil {
		if isPreLaunchMissing(rErr) {
			msg := fmt.Sprintf("feishu_space_uri=%q is configured, but non-Agent connector %q is unavailable (MDF CLI does not bundle a Feishu connector and never invokes external Agent CLIs; use 'mdf jot --local' or sync cache via your host Feishu skill and run 'mdf tree --offline')", c.SpaceURI, bin)
			return resp, true, errcode.Wrap(errcode.ErrForgeUnavailable, msg, rErr)
		}
		if _, ok := errcode.CodeOf(rErr); ok {
			return resp, false, rErr
		}
		return resp, false, errcode.Wrap(errcode.ErrForgeUnavailable, fmt.Sprintf("feishu connector %q failed on op=%s", bin, req.Op), rErr)
	}
	trimmed := bytes.TrimSpace(res.Stdout)
	if len(trimmed) == 0 || json.Unmarshal(trimmed, &resp) != nil {
		if res.ExitCode != 0 {
			return resp, false, errcode.New(errcode.ErrForgeUnavailable, fmt.Sprintf("feishu connector %q exited %d on op=%s: %s", bin, res.ExitCode, req.Op, strings.TrimSpace(string(res.Stderr))))
		}
		return resp, false, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("feishu connector %q returned malformed JSON on op=%s", bin, req.Op))
	}
	if !resp.OK {
		msg := strings.TrimSpace(resp.Message)
		if msg == "" {
			msg = strings.TrimSpace(string(res.Stderr))
		}
		if msg == "" {
			msg = fmt.Sprintf("feishu connector op=%s failed", req.Op)
		}
		switch strings.ToLower(strings.TrimSpace(resp.ErrorCode)) {
		case "not_found":
			return resp, true, errcode.New(errcode.ErrForgeNotFound, msg)
		case "auth":
			return resp, true, errcode.New(errcode.ErrForgeAuth, msg)
		case "unsupported":
			return resp, true, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("feishu connector unsupported operation (%s): %s", req.Op, msg))
		case "unavailable":
			return resp, false, errcode.New(errcode.ErrForgeUnavailable, msg)
		default:
			return resp, false, errcode.New(errcode.ErrForgeResponse, msg)
		}
	}
	if res.ExitCode != 0 {
		return resp, false, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("feishu connector %q returned ok=true with exit %d", bin, res.ExitCode))
	}
	return resp, false, nil
}

// NormalizeDocURI validates and normalizes a persistent Feishu/Lark /<docx|wiki>/<token> URI.
func NormalizeDocURI(raw string) (string, string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil || u.Host == "" {
		return "", "", errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("invalid feishu document url %q", raw))
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	allowed := false
	for _, dom := range []string{"feishu.cn", "larksuite.com", "larkoffice.com"} {
		if host == dom || strings.HasSuffix(host, "."+dom) {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", "", errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("feishu document url host %q is not a Feishu/Lark domain", host))
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(segs) < 2 {
		return "", "", errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("feishu document url %q must contain /<docx|wiki>/<token>", raw))
	}
	docType, token := strings.ToLower(segs[len(segs)-2]), segs[len(segs)-1]
	if (docType != "docx" && docType != "wiki") || token == "" || token == "." || token == ".." || strings.ContainsAny(token, " \t\r\n") {
		return "", "", errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("feishu document url %q has invalid path", raw))
	}
	return fmt.Sprintf("https://%s/%s/%s", host, docType, token), token, nil
}

func uriHashHexUpper(normURL string) string {
	sum := sha256.Sum256([]byte(normURL))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func shortCodePrefix(kind forge.WorkItemKind, title string) string {
	if kind == "" {
		kind = forge.InferKindFromTitle(title)
	}
	switch kind {
	case forge.KindPRP:
		return "PRP"
	case forge.KindBug:
		return "BUG"
	default:
		return "JOT"
	}
}

func normalizeSyncState(raw string) (forge.SyncState, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "synced":
		return forge.SyncSynced, nil
	case "unsynced":
		return forge.SyncUnsynced, nil
	case "pagination_incomplete":
		return forge.SyncPaginationIncomplete, nil
	default:
		return "", errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("invalid feishu sync_state %q", raw))
	}
}

func convertConnectorItem(ci connectorItem, syncState forge.SyncState, respWarnings []string) (forge.WorkItem, error) {
	normURL, token, degraded, warnings := "", "", ci.Degraded, []string(nil)
	for _, w := range respWarnings {
		warnings = forge.AppendUniqueWarning(warnings, w)
	}
	if strings.TrimSpace(ci.URL) != "" {
		var err error
		if normURL, token, err = NormalizeDocURI(ci.URL); err != nil {
			return forge.WorkItem{}, err
		}
	}
	nodeID := strings.TrimSpace(ci.NodeID)
	if nodeID == "" {
		nodeID = token
	}
	kind, issueType := forge.InferKindFromTitle(ci.Title), ""
	switch strings.ToLower(strings.TrimSpace(ci.Kind)) {
	case "prp", "feature":
		kind, issueType = forge.KindPRP, "Feature"
	case "bug":
		kind, issueType = forge.KindBug, "Bug"
	case "jot":
		kind = forge.KindJot
	}
	id := ""
	switch {
	case shortCodeExactRe.MatchString(strings.TrimSpace(ci.ShortCode)):
		id = strings.TrimSpace(ci.ShortCode)
	case shortCodeFindRe.FindString(ci.Title) != "":
		id = shortCodeFindRe.FindString(ci.Title)
	case normURL != "":
		id = shortCodePrefix(kind, ci.Title) + "-" + uriHashHexUpper(normURL)[:4]
	default:
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeResponse, "feishu work item missing short_code and persistent url")
	}
	state := "open"
	switch strings.ToLower(strings.TrimSpace(ci.State)) {
	case "", "open", "opened":
	case "closed":
		state = "closed"
	default:
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("invalid feishu work item state %q", ci.State))
	}
	rawStatus := strings.TrimSpace(ci.Status)
	status := readStatusMap[strings.ToLower(rawStatus)]
	if status == "" {
		degraded = true
		warnings = forge.AppendUniqueWarning(warnings, fmt.Sprintf("feishu work item %s has no structured status column; degraded", id))
	}
	depState, hasDeps := forge.DepUnknown, false
	var blockers []forge.BlockerRef
	if syncState == forge.SyncSynced {
		if ci.BlockedBy == nil {
			depState, degraded = forge.DepUnsupported, true
			warnings = forge.AppendUniqueWarning(warnings, fmt.Sprintf("feishu work item %s lacks dependency metadata; degraded to DepUnsupported", id))
		} else {
			hasDeps, depState = true, forge.DepClear
			for _, b := range ci.BlockedBy {
				if strings.EqualFold(strings.TrimSpace(b.State), "closed") {
					b.State = "closed"
				} else {
					b.State, depState = "open", forge.DepBlocked
				}
				blockers = append(blockers, b)
			}
		}
	}
	return forge.WorkItem{
		ID: id, NodeID: nodeID, Title: ci.Title, Body: ci.Body, State: state,
		Kind: kind, IssueType: issueType, Status: status, RawStatus: rawStatus,
		URL: normURL, BlockedBy: blockers, DependencyState: depState, SyncState: syncState,
		Degraded: degraded, Warnings: warnings,
		Capabilities: forge.WorkItemCapabilities{
			HasPlanningStatuses: status != "", HasIssueTypes: issueType != "", HasDependencies: hasDeps,
			CanCreate: true, CanUpdate: true, CanSetStatus: true, CanSetType: true, CanClose: true,
		},
	}, nil
}

// GetWorkItem fetches a single Feishu work item by short code via op="get".
func (c *Client) GetWorkItem(ctx context.Context, id string) (forge.WorkItem, error) {
	ref := c.FormatWorkItemRef(id)
	if ref == "" {
		return forge.WorkItem{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid Feishu work item id %q", id))
	}
	resp, _, err := c.call(ctx, connectorRequest{Op: "get", ID: ref})
	if err != nil {
		return forge.WorkItem{}, err
	}
	syncState, err := normalizeSyncState(resp.SyncState)
	if err != nil {
		return forge.WorkItem{}, err
	}
	if resp.Item == nil {
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeNotFound, fmt.Sprintf("feishu work item %s not found", ref))
	}
	return convertConnectorItem(*resp.Item, syncState, resp.Warnings)
}

// ListWorkItems lists Feishu work items in the configured space via op="list".
func (c *Client) ListWorkItems(ctx context.Context, opts forge.ListWorkItemsOptions) (forge.ListWorkItemsResult, error) {
	st := map[string]string{"": "open", "open": "open", "closed": "closed", "all": "all"}[strings.ToLower(strings.TrimSpace(opts.State))]
	if st == "" {
		return forge.ListWorkItemsResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid work item list state %q", opts.State))
	}
	resp, _, err := c.call(ctx, connectorRequest{Op: "list", State: st})
	if err != nil {
		return forge.ListWorkItemsResult{SyncState: forge.SyncUnsynced}, err
	}
	syncState, err := normalizeSyncState(resp.SyncState)
	if err != nil {
		return forge.ListWorkItemsResult{SyncState: forge.SyncUnsynced}, err
	}
	items := make([]forge.WorkItem, 0, len(resp.Items))
	degraded := false
	for _, raw := range resp.Items {
		it, cErr := convertConnectorItem(raw, syncState, nil)
		if cErr != nil {
			return forge.ListWorkItemsResult{SyncState: forge.SyncUnsynced}, cErr
		}
		degraded = degraded || it.Degraded
		items = append(items, it)
	}
	res := forge.ListWorkItemsResult{Items: items, SyncState: syncState, Degraded: degraded, Warnings: resp.Warnings}
	if syncState != forge.SyncSynced {
		return res, errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("feishu space listing incomplete (sync_state=%s)", syncState))
	}
	return res, nil
}

func partialCreateError(step, normURL, nodeID, shortCode, title string, kind forge.WorkItemKind, cause error) (forge.WorkItem, error) {
	code, ok := errcode.CodeOf(cause)
	if !ok {
		code = errcode.ErrForgeUnavailable
	}
	warn := fmt.Sprintf("远端文档已创建 (%s, short_code=%s)，但 %s 失败；请凭该 URL/短码原位更新恢复，切勿盲目重建以免产生重复文档", normURL, shortCode, step)
	return forge.WorkItem{
		ID: shortCode, NodeID: nodeID, Title: title, State: "open", Kind: kind, URL: normURL,
		SyncState: forge.SyncUnsynced, DependencyState: forge.DepUnknown, Degraded: true, Warnings: []string{warn},
	}, errcode.Wrap(code, warn, cause)
}

func kindToIssueType(k forge.WorkItemKind) string {
	if k == forge.KindPRP {
		return "Feature"
	}
	if k == forge.KindBug {
		return "Bug"
	}
	return ""
}

// CreateWorkItem implements Plan A two-step creation with explicit rejection vs unknown-outcome distinction
// and recoverable URL/short_code preservation on any partial failure after step 1.
func (c *Client) CreateWorkItem(ctx context.Context, in forge.CreateWorkItemInput) (forge.WorkItem, error) {
	if strings.TrimSpace(in.Title) == "" {
		return forge.WorkItem{}, errcode.New(errcode.ErrInvalidUsage, "CreateWorkItem requires a non-empty title")
	}
	createInput := map[string]any{"title": in.Title}
	if in.Body != "" {
		createInput["body"] = in.Body
	}
	if in.Kind != "" {
		createInput["kind"] = string(in.Kind)
	}
	if in.Status != "" {
		if !validWriteStatuses[in.Status] {
			return forge.WorkItem{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unsupported work item status %q for write", in.Status))
		}
		createInput["status"] = string(in.Status)
	}

	cResp, definiteReject, err := c.call(ctx, connectorRequest{Op: "create", Input: createInput})
	if err != nil {
		code, ok := errcode.CodeOf(err)
		if !ok {
			code = errcode.ErrForgeUnavailable
		}
		if definiteReject {
			return forge.WorkItem{}, errcode.Wrap(code, "远端拒绝建单（未创建飞书文档）", err)
		}
		return forge.WorkItem{}, errcode.Wrap(code, "远端建单结果未知（响应丢失或连接异常），请先在飞书空间核查是否已落单后再重试，避免盲目重建", err)
	}
	if cResp.Item == nil || strings.TrimSpace(cResp.Item.URL) == "" {
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeResponse, "远端建单响应缺少持久 url，建单结果未知，请先在飞书空间核查是否已落单后再重试，避免盲目重建")
	}
	normURL, token, err := NormalizeDocURI(cResp.Item.URL)
	if err != nil {
		return forge.WorkItem{}, errcode.Wrap(errcode.ErrForgeResponse, "远端建单返回非法持久 url，请先在飞书空间核查是否已落单后再重试", err)
	}
	nodeID := strings.TrimSpace(cResp.Item.NodeID)
	if nodeID == "" {
		nodeID = token
	}
	prefix, hexUpper := shortCodePrefix(in.Kind, in.Title), uriHashHexUpper(normURL)
	shortCode := prefix + "-" + hexUpper[:4]

	listRes, lErr := c.ListWorkItems(ctx, forge.ListWorkItemsOptions{State: "all"})
	if lErr != nil || listRes.SyncState != forge.SyncSynced {
		if lErr == nil {
			lErr = errcode.New(errcode.ErrForgeResponse, fmt.Sprintf("space list sync_state=%s", listRes.SyncState))
		}
		return partialCreateError("同空间短码查重 (op=list)", normURL, nodeID, shortCode, in.Title, in.Kind, lErr)
	}
	used := make(map[string]bool, len(listRes.Items))
	for _, it := range listRes.Items {
		if it.URL != normURL && it.ID != "" {
			used[strings.ToUpper(it.ID)] = true
		}
	}
	for _, n := range []int{4, 6, 8} {
		if cand := prefix + "-" + hexUpper[:n]; !used[cand] {
			shortCode = cand
			break
		}
	}

	formattedTitle := in.Title
	if m := titlePrefixRe.FindStringSubmatch(strings.TrimSpace(in.Title)); len(m) == 3 {
		body := strings.TrimSpace(m[2])
		if !strings.HasPrefix(body, shortCode+":") && !strings.HasPrefix(body, shortCode+" ") {
			formattedTitle = fmt.Sprintf("%s %s: %s", m[1], shortCode, body)
		}
	}

	updInput := map[string]any{"url": normURL, "node_id": nodeID, "short_code": shortCode, "title": formattedTitle}
	if in.Kind != "" {
		updInput["kind"] = string(in.Kind)
	}
	if in.Status != "" {
		updInput["status"] = string(in.Status)
	}
	if _, _, uErr := c.call(ctx, connectorRequest{Op: "update", ID: shortCode, Input: updInput}); uErr != nil {
		return partialCreateError("写入持久短码与标题 (op=update)", normURL, nodeID, shortCode, formattedTitle, in.Kind, uErr)
	}
	item, gErr := c.GetWorkItem(ctx, shortCode)
	if gErr != nil {
		return partialCreateError("写后回读核验 (op=get)", normURL, nodeID, shortCode, formattedTitle, in.Kind, gErr)
	}
	return forge.VerifyWorkItemReadback(item, &formattedTitle, in.Status, kindToIssueType(in.Kind), false, nil), nil
}

// UpdateWorkItem updates an existing Feishu work item in-place at its persistent URL,
// preserving birth short_code and persisting *in.Title verbatim for idempotent rename/promote readback.
// The external connector protocol does not define a dependency-write field; AddBlockedBy requests
// degrade honestly per item without fabricating unsupported connector payload keys.
func (c *Client) UpdateWorkItem(ctx context.Context, id string, in forge.UpdateWorkItemInput) (forge.WorkItem, error) {
	cur, err := c.GetWorkItem(ctx, id)
	if err != nil {
		return cur, err
	}
	var (
		wantStatus forge.WorkItemStatus
		wantType   string
		degraded   bool
		warnings   []string
	)
	hasCoreUpdate := false
	updInput := map[string]any{"url": cur.URL, "node_id": cur.NodeID, "short_code": cur.ID}
	if in.Title != nil {
		updInput["title"] = *in.Title
		hasCoreUpdate = true
	}
	if in.Body != nil {
		updInput["body"] = *in.Body
		hasCoreUpdate = true
	} else if in.BodyTransform != nil {
		if next, ok := in.BodyTransform(cur.Body); ok && next != cur.Body {
			updInput["body"] = next
			hasCoreUpdate = true
		}
	}
	if in.Kind != nil {
		updInput["kind"], wantType = string(*in.Kind), kindToIssueType(*in.Kind)
		hasCoreUpdate = true
	}
	if in.Status != nil {
		if !validWriteStatuses[*in.Status] {
			return forge.WorkItem{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unsupported work item status %q for write", *in.Status))
		}
		updInput["status"], wantStatus = string(*in.Status), *in.Status
		hasCoreUpdate = true
	}
	if len(in.AddBlockedBy) > 0 {
		degraded = true
		warnings = append(warnings, fmt.Sprintf("feishu connector does not support writing native dependencies on %s; skipped add_blocked_by (%s)", cur.ID, strings.Join(in.AddBlockedBy, ", ")))
	}
	if !hasCoreUpdate {
		out := forge.VerifyWorkItemReadback(cur, in.Title, wantStatus, wantType, degraded, warnings)
		out, _ = forge.VerifyBlockersReadback(out, in.AddBlockedBy)
		return out, nil
	}
	if _, _, err := c.call(ctx, connectorRequest{Op: "update", ID: cur.ID, Input: updInput}); err != nil {
		return forge.WorkItem{}, err
	}
	item, err := c.GetWorkItem(ctx, cur.ID)
	if err != nil {
		return item, err
	}
	out := forge.VerifyWorkItemReadback(item, in.Title, wantStatus, wantType, degraded, warnings)
	out, _ = forge.VerifyBlockersReadback(out, in.AddBlockedBy)
	return out, nil
}

// CloseWorkItem closes a Feishu work item and performs mandatory readback.
func (c *Client) CloseWorkItem(ctx context.Context, id string, in forge.CloseWorkItemInput) (forge.WorkItem, error) {
	targetStatus := in.Status
	if targetStatus == "" {
		targetStatus = forge.StatusDone
	}
	if targetStatus != forge.StatusDone && targetStatus != forge.StatusNotPlanned && targetStatus != forge.StatusDuplicate {
		return forge.WorkItem{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid close status %q", targetStatus))
	}
	if strings.TrimSpace(in.DuplicateOf) != "" && targetStatus != forge.StatusDuplicate {
		return forge.WorkItem{}, errcode.New(errcode.ErrInvalidUsage, "--duplicate-of requires close status 'duplicate'")
	}
	cur, err := c.GetWorkItem(ctx, id)
	if err != nil {
		return cur, err
	}
	closeInput := map[string]any{"url": cur.URL, "node_id": cur.NodeID, "short_code": cur.ID, "status": string(targetStatus)}
	if strings.TrimSpace(in.DuplicateOf) != "" {
		closeInput["duplicate_of"] = strings.TrimSpace(in.DuplicateOf)
	}
	if _, _, err := c.call(ctx, connectorRequest{Op: "close", ID: cur.ID, Input: closeInput}); err != nil {
		return forge.WorkItem{}, err
	}
	item, err := c.GetWorkItem(ctx, cur.ID)
	if err != nil {
		return item, err
	}
	degraded, warnings := false, []string(nil)
	if item.State != "closed" {
		degraded = true
		warnings = append(warnings, fmt.Sprintf("readback after close on %s still shows state=%q", item.ID, item.State))
	}
	return forge.VerifyWorkItemReadback(item, nil, targetStatus, "", degraded, warnings), nil
}

// AddWorkItemComment appends a comment to a Feishu work item via op="comment".
func (c *Client) AddWorkItemComment(ctx context.Context, id string, body string) error {
	ref := c.FormatWorkItemRef(id)
	if ref == "" || strings.TrimSpace(body) == "" {
		return errcode.New(errcode.ErrInvalidUsage, "AddWorkItemComment requires valid Feishu id and non-empty body")
	}
	_, _, err := c.call(ctx, connectorRequest{Op: "comment", ID: ref, Input: map[string]any{"body": body}})
	return err
}

// ListOpenPRsReferencing returns SyncSynced ONLY when op="get" returns ok=true, sync_state="synced",
// has_open_prs_check=true, and an explicit JSON array open_prs; otherwise conservatively returns SyncUnsynced.
func (c *Client) ListOpenPRsReferencing(ctx context.Context, itemID string, excludePR int) (forge.ReferencingPRsResult, error) {
	ref := c.FormatWorkItemRef(itemID)
	if ref == "" {
		return forge.ReferencingPRsResult{SyncState: forge.SyncUnsynced}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid Feishu work item id %q", itemID))
	}
	resp, _, err := c.call(ctx, connectorRequest{Op: "get", ID: ref})
	if err != nil {
		return forge.ReferencingPRsResult{SyncState: forge.SyncUnsynced}, err
	}
	syncState, err := normalizeSyncState(resp.SyncState)
	if err != nil {
		return forge.ReferencingPRsResult{SyncState: forge.SyncUnsynced}, err
	}
	trimmed := bytes.TrimSpace(resp.OpenPRs)
	var rawPRs []int
	if syncState != forge.SyncSynced || !resp.HasOpenPRsCheck || len(trimmed) == 0 || trimmed[0] != '[' || json.Unmarshal(trimmed, &rawPRs) != nil {
		return forge.ReferencingPRsResult{
			SyncState: forge.SyncUnsynced,
			Warnings:  []string{fmt.Sprintf("feishu connector did not provide verified open_prs array for %s; keeping work item open conservatively", ref)},
		}, nil
	}
	seen := map[int]bool{}
	var matched []int
	for _, n := range rawPRs {
		if n > 0 && n != excludePR && !seen[n] {
			seen[n] = true
			matched = append(matched, n)
		}
	}
	sort.Ints(matched)
	return forge.ReferencingPRsResult{PRNumbers: matched, SyncState: forge.SyncSynced}, nil
}

// FormatWorkItemRef returns the validated Feishu short code verbatim, or "" if invalid.
func (c *Client) FormatWorkItemRef(id string) string {
	if s := strings.TrimSpace(id); shortCodeExactRe.MatchString(s) {
		return s
	}
	return ""
}

// HasAutoCloseKeyword always returns false because Feishu has no Git auto-close hook.
func (c *Client) HasAutoCloseKeyword(string, string) bool { return false }

// ExtractReferencedWorkItems extracts deduplicated <JOT|PRP|BUG>-<CODE> references from text.
func (c *Client) ExtractReferencedWorkItems(text string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range shortCodeFindRe.FindAllString(text, -1) {
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	return out
}
