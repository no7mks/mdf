package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
)

var (
	sanitizeFileURIRe    = regexp.MustCompile(`file:///[^\s)\]"'>]+`)
	sanitizeMacHomeRe    = regexp.MustCompile(`/Users/[^/\s)\]"'>]+(?:/[^\s)\]"'>]*)?`)
	sanitizeLinuxHomeRe  = regexp.MustCompile(`/home/[^/\s)\]"'>]+(?:/[^\s)\]"'>]*)?`)
	sanitizePrivTmpRe    = regexp.MustCompile(`/private/tmp/[^\s)\]"'>]*`)
	sanitizeWinHomeRe    = regexp.MustCompile(`[A-Za-z]:\\Users\\[^\\\s)\]"'>]+(?:\\[^\s)\]"'>]*)?`)
	sanitizeGHTokenRe    = regexp.MustCompile(`\b(?:ghp|gho|ghs|ghu)_[A-Za-z0-9]{10,}\b`)
	sanitizeGHPATRe      = regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{10,}\b`)
	sanitizeAWSAccessRe  = regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)
	sanitizePrivKeyBlkRe = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	sanitizePrivKeyHdrRe = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
)

// SanitizePublicText redacts local filesystem paths and sensitive credentials before public RFC output,
// without corrupting normal API paths (e.g. /api/v1/users, /repos/owner/name).
func SanitizePublicText(text string, localPrefixes []string) string {
	out := text
	prefixes := make([]string, 0, len(localPrefixes))
	for _, p := range localPrefixes {
		clean := strings.TrimSpace(p)
		if len(clean) < 2 || clean == "/" {
			continue
		}
		clean = strings.TrimRight(clean, `/\`)
		if clean == "" {
			continue
		}
		prefixes = append(prefixes, clean)
	}
	sort.Slice(prefixes, func(i, j int) bool {
		if len(prefixes[i]) != len(prefixes[j]) {
			return len(prefixes[i]) > len(prefixes[j])
		}
		return prefixes[i] < prefixes[j]
	})
	for _, p := range prefixes {
		out = strings.ReplaceAll(out, p, "<LOCAL_PATH>")
	}
	out = sanitizeFileURIRe.ReplaceAllString(out, "<LOCAL_URI>")
	out = sanitizePrivTmpRe.ReplaceAllString(out, "<LOCAL_PATH>")
	out = sanitizeMacHomeRe.ReplaceAllString(out, "<LOCAL_PATH>")
	out = sanitizeLinuxHomeRe.ReplaceAllString(out, "<LOCAL_PATH>")
	out = sanitizeWinHomeRe.ReplaceAllString(out, "<LOCAL_PATH>")
	out = sanitizePrivKeyBlkRe.ReplaceAllString(out, "<REDACTED_PRIVATE_KEY>")
	out = sanitizePrivKeyHdrRe.ReplaceAllString(out, "<REDACTED_PRIVATE_KEY>")
	out = sanitizeGHTokenRe.ReplaceAllString(out, "<REDACTED_SECRET>")
	out = sanitizeGHPATRe.ReplaceAllString(out, "<REDACTED_SECRET>")
	out = sanitizeAWSAccessRe.ReplaceAllString(out, "<REDACTED_SECRET>")
	return out
}

// RFCReviewRecord stores a single reviewer's blind review decision for the current RFC version.
type RFCReviewRecord struct {
	Reviewer   string `json:"reviewer"`
	Verdict    string `json:"verdict"` // "approve" | "changes_requested"
	Summary    string `json:"summary,omitempty"`
	Body       string `json:"body,omitempty"`
	RecordedAt string `json:"recorded_at,omitempty"`
}

// RFCStaging persists local blind-review state under <git-common-dir>/mdf/rfc/<id>.json.
// Deleting this file is non-fatal: it rebuilds cleanly from the remote [RFC v<N>] issue.
type RFCStaging struct {
	ItemID            string            `json:"item_id"`
	Version           int               `json:"version"`
	BodySnapshot      string            `json:"body_snapshot"`
	ExpectedReviewers []string          `json:"expected_reviewers"`
	Reviews           []RFCReviewRecord `json:"reviews,omitempty"`
	PublishedRound    int               `json:"published_round,omitempty"`
	UpdatedAt         string            `json:"updated_at,omitempty"`
}

// RFCStagingPath returns <commonDir>/mdf/rfc/<safe-id>.json.
func RFCStagingPath(commonDir, itemID string) string {
	safe := strings.TrimPrefix(strings.TrimSpace(itemID), "#")
	safe = strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '-'
	}, safe)
	return filepath.Join(commonDir, "mdf", "rfc", safe+".json")
}

// ReadRFCStaging loads local RFC staging without creating directories.
func ReadRFCStaging(commonDir, itemID string) (RFCStaging, bool, error) {
	if strings.TrimSpace(commonDir) == "" {
		return RFCStaging{}, false, nil
	}
	p := RFCStagingPath(commonDir, itemID)
	mu := lockFile(p)
	mu.Lock()
	defer mu.Unlock()

	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return RFCStaging{}, false, nil
		}
		return RFCStaging{}, false, errcode.Wrap(errcode.ErrInternal, "read RFC staging", err)
	}
	var st RFCStaging
	if err := json.Unmarshal(data, &st); err != nil {
		return RFCStaging{}, false, nil
	}
	return st, true, nil
}

// WriteRFCStaging atomically writes local RFC staging.
func WriteRFCStaging(commonDir, itemID string, st RFCStaging) error {
	if strings.TrimSpace(commonDir) == "" {
		return errcode.New(errcode.ErrInvalidUsage, "commonDir must not be empty")
	}
	p := RFCStagingPath(commonDir, itemID)
	mu := lockFile(p)
	mu.Lock()
	defer mu.Unlock()

	payload, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return errcode.Wrap(errcode.ErrInternal, "marshal RFC staging", err)
	}
	return atomicWriteFile(p, append(payload, '\n'), 0o644)
}

// ResolveExpectedReviewers resolves the required non-empty expected_reviewers slot list from
// explicit CLI --reviewers or User-Scope stages.rfc_review, enforcing review_policy.min_reviewers.
func ResolveExpectedReviewers(explicit []string, userCfg config.UserConfig, policy config.ReviewPolicy) ([]string, error) {
	var list []string
	seen := make(map[string]int)
	if len(explicit) > 0 {
		for _, r := range explicit {
			id := strings.TrimSpace(r)
			if id == "" {
				return nil, errcode.New(errcode.ErrInvalidUsage, "reviewer id in --reviewers must not be empty")
			}
			if _, dup := seen[id]; !dup {
				seen[id] = 1
				list = append(list, id)
			}
		}
	} else {
		prefs := userCfg.Stages["rfc_review"]
		for _, pref := range prefs {
			base := strings.TrimSpace(pref.Harness) + "/" + strings.TrimSpace(pref.Model)
			seen[base]++
			id := base
			if seen[base] > 1 {
				id = fmt.Sprintf("%s#%d", base, seen[base])
			}
			list = append(list, id)
		}
	}
	if len(list) == 0 {
		return nil, errcode.New(ErrWorkItemBlocked, "expected_reviewers is empty: configure User-Scope stages.rfc_review or pass --reviewers <id,...>")
	}
	if policy.MinReviewers > 0 && len(list) < policy.MinReviewers {
		return nil, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("expected_reviewers count (%d) is below review_policy.min_reviewers (%d)", len(list), policy.MinReviewers))
	}
	return list, nil
}

// BuildRFCDispatchHint builds a passive read-only dispatch_hint for blind RFC review.
func BuildRFCDispatchHint(itemID string, version int, userCfg config.UserConfig) *dispatch.Hint {
	prefs := userCfg.Stages["rfc_review"]
	agents := make([]dispatch.AgentPref, len(prefs))
	for i, p := range prefs {
		agents[i] = dispatch.AgentPref{
			Harness: p.Harness,
			Model:   p.Model,
			Effort:  p.Effort,
		}
	}
	return &dispatch.Hint{
		Role:           "rfc_review",
		Scope:          []string{fmt.Sprintf("%s@v%d", itemID, version)},
		ReadOnly:       true,
		Agents:         agents,
		DisclosureRule: "dispatch independent blind reviewers in parallel and record each result locally via 'mdf rfc --record-review' before publishing; if the host lacks subagents, disclose single-agent execution honestly and never impersonate multiple reviewers",
	}
}

func validateRemoteRFCItem(item forge.WorkItem) (ParsedTitle, error) {
	if item.State != "open" {
		return ParsedTitle{}, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("work item %s is closed", item.ID))
	}
	parsed := ParseTitle(item.Title)
	if !parsed.Valid || parsed.PrefixKind != PrefixRFC {
		return ParsedTitle{}, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("work item %s title %q must have [RFC v<N>] prefix for rfc review", item.ID, item.Title))
	}
	return parsed, nil
}

func loadOrRebuildRFCStaging(
	commonDir string,
	item forge.WorkItem,
	parsed ParsedTitle,
	explicitReviewers []string,
	userCfg config.UserConfig,
	policy config.ReviewPolicy,
	now time.Time,
) (RFCStaging, error) {
	st, exists, err := ReadRFCStaging(commonDir, item.ID)
	if err != nil {
		return RFCStaging{}, err
	}
	if !exists || st.Version != parsed.RFCVersion || st.BodySnapshot != item.Body {
		reviewers, rErr := ResolveExpectedReviewers(explicitReviewers, userCfg, policy)
		if rErr != nil {
			return RFCStaging{}, rErr
		}
		st = RFCStaging{
			ItemID:            item.ID,
			Version:           parsed.RFCVersion,
			BodySnapshot:      item.Body,
			ExpectedReviewers: reviewers,
			UpdatedAt:         now.UTC().Format(time.RFC3339),
		}
		return st, nil
	}
	if len(explicitReviewers) > 0 {
		reviewers, rErr := ResolveExpectedReviewers(explicitReviewers, userCfg, policy)
		if rErr != nil {
			return RFCStaging{}, rErr
		}
		st.ExpectedReviewers = reviewers
	} else if len(st.ExpectedReviewers) == 0 || (policy.MinReviewers > 0 && len(st.ExpectedReviewers) < policy.MinReviewers) {
		reviewers, rErr := ResolveExpectedReviewers(nil, userCfg, policy)
		if rErr != nil {
			return RFCStaging{}, rErr
		}
		st.ExpectedReviewers = reviewers
	}
	return st, nil
}

func validateAllExpectedReviewsPresent(st RFCStaging, policy config.ReviewPolicy) (allApproved bool, missing []string, err error) {
	if len(st.ExpectedReviewers) == 0 {
		return false, nil, errcode.New(ErrWorkItemBlocked, "expected_reviewers is empty")
	}
	if policy.MinReviewers > 0 && len(st.ExpectedReviewers) < policy.MinReviewers {
		return false, nil, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("expected_reviewers count (%d) is below review_policy.min_reviewers (%d)", len(st.ExpectedReviewers), policy.MinReviewers))
	}
	byReviewer := make(map[string]RFCReviewRecord, len(st.Reviews))
	for _, rec := range st.Reviews {
		byReviewer[rec.Reviewer] = rec
	}
	allApproved = true
	for _, exp := range st.ExpectedReviewers {
		rec, ok := byReviewer[exp]
		if !ok {
			missing = append(missing, exp)
			allApproved = false
			continue
		}
		if rec.Verdict != "approve" {
			allApproved = false
		}
	}
	if len(missing) > 0 {
		return false, missing, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("blind review incomplete for %s v%d: missing review(s) from %s (%d/%d received)", st.ItemID, st.Version, strings.Join(missing, ", "), len(st.ExpectedReviewers)-len(missing), len(st.ExpectedReviewers)))
	}
	return allApproved, nil, nil
}

// RFCInspect loads the remote [RFC v<N>] item, reconciles local staging (rebuilding if missing),
// and returns a passive read-only dispatch_hint without making any remote writes.
func RFCInspect(
	ctx context.Context,
	client forge.WorkItemClient,
	commonDir, itemID string,
	explicitReviewers []string,
	eff config.EffectiveConfig,
	now func() time.Time,
) (forge.WorkItem, RFCStaging, *dispatch.Hint, error) {
	if now == nil {
		now = time.Now
	}
	if client == nil {
		return forge.WorkItem{}, RFCStaging{}, nil, errcode.New(errcode.ErrForgeUnavailable, "forge workitem client unavailable")
	}
	normID, err := NormalizeRef(itemID)
	if err != nil {
		return forge.WorkItem{}, RFCStaging{}, nil, err
	}
	item, err := client.GetWorkItem(ctx, normID)
	if err != nil {
		return forge.WorkItem{}, RFCStaging{}, nil, err
	}
	parsed, err := validateRemoteRFCItem(item)
	if err != nil {
		return forge.WorkItem{}, RFCStaging{}, nil, err
	}
	st, err := loadOrRebuildRFCStaging(commonDir, item, parsed, explicitReviewers, eff.User, eff.Repo.ReviewPolicy, now())
	if err != nil {
		return forge.WorkItem{}, RFCStaging{}, nil, err
	}
	return item, st, BuildRFCDispatchHint(item.ID, st.Version, eff.User), nil
}

// RFCRecordReview records a single reviewer's blind verdict locally (ZERO remote writes).
// Re-submitting with the same reviewer ID overwrites that reviewer's slot rather than faking extra votes.
func RFCRecordReview(
	ctx context.Context,
	client forge.WorkItemClient,
	commonDir, itemID string,
	rec RFCReviewRecord,
	explicitReviewers []string,
	eff config.EffectiveConfig,
	now func() time.Time,
) (RFCStaging, error) {
	if now == nil {
		now = time.Now
	}
	rec.Reviewer = strings.TrimSpace(rec.Reviewer)
	rec.Verdict = strings.ToLower(strings.TrimSpace(rec.Verdict))
	if rec.Reviewer == "" {
		return RFCStaging{}, errcode.New(errcode.ErrInvalidUsage, "review record requires non-empty reviewer")
	}
	if rec.Verdict != "approve" && rec.Verdict != "changes_requested" {
		return RFCStaging{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid review verdict %q (expected approve or changes_requested)", rec.Verdict))
	}
	if client == nil {
		return RFCStaging{}, errcode.New(errcode.ErrForgeUnavailable, "forge workitem client unavailable")
	}
	normID, err := NormalizeRef(itemID)
	if err != nil {
		return RFCStaging{}, err
	}
	item, err := client.GetWorkItem(ctx, normID)
	if err != nil {
		return RFCStaging{}, err
	}
	parsed, err := validateRemoteRFCItem(item)
	if err != nil {
		return RFCStaging{}, err
	}
	ts := now()
	st, err := loadOrRebuildRFCStaging(commonDir, item, parsed, explicitReviewers, eff.User, eff.Repo.ReviewPolicy, ts)
	if err != nil {
		return RFCStaging{}, err
	}
	allowed := false
	for _, exp := range st.ExpectedReviewers {
		if exp == rec.Reviewer {
			allowed = true
			break
		}
	}
	if !allowed {
		return RFCStaging{}, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("reviewer %q is not in expected_reviewers (%s)", rec.Reviewer, strings.Join(st.ExpectedReviewers, ", ")))
	}
	rec.RecordedAt = ts.UTC().Format(time.RFC3339)

	replaced := false
	for i := range st.Reviews {
		if st.Reviews[i].Reviewer == rec.Reviewer {
			st.Reviews[i] = rec
			replaced = true
			break
		}
	}
	if !replaced {
		st.Reviews = append(st.Reviews, rec)
	}
	st.UpdatedAt = rec.RecordedAt
	if err := WriteRFCStaging(commonDir, item.ID, st); err != nil {
		return RFCStaging{}, err
	}
	return st, nil
}

// PublishRoundOptions configures sanitized publication of a completed blind-review round.
type PublishRoundOptions struct {
	Adjudication  string
	ReviseBody    string
	HasReviseBody bool
	LocalPrefixes []string
}

// PublishRoundResult summarizes the published comment and whether the RFC bumped to v<N+1>.
type PublishRoundResult struct {
	Item           forge.WorkItem `json:"item"`
	Staging        RFCStaging     `json:"staging"`
	PublishedBody  string         `json:"published_body"`
	AllApproved    bool           `json:"all_approved"`
	VersionBumped  bool           `json:"version_bumped"`
	CurrentVersion int            `json:"current_version"`
}

// RFCPublishRound verifies all expected reviewers have submitted for the current remote (vN, body),
// sanitizes public text, posts the round summary comment, and bumps to [RFC v<N+1>] if any
// reviewer requested changes or a revised body was supplied.
func RFCPublishRound(
	ctx context.Context,
	client forge.WorkItemClient,
	commonDir, itemID string,
	opts PublishRoundOptions,
	eff config.EffectiveConfig,
	now func() time.Time,
) (PublishRoundResult, error) {
	if now == nil {
		now = time.Now
	}
	if client == nil {
		return PublishRoundResult{}, errcode.New(errcode.ErrForgeUnavailable, "forge workitem client unavailable")
	}
	normID, err := NormalizeRef(itemID)
	if err != nil {
		return PublishRoundResult{}, err
	}
	item, err := client.GetWorkItem(ctx, normID)
	if err != nil {
		return PublishRoundResult{}, err
	}
	parsed, err := validateRemoteRFCItem(item)
	if err != nil {
		return PublishRoundResult{}, err
	}
	st, exists, err := ReadRFCStaging(commonDir, item.ID)
	if err != nil {
		return PublishRoundResult{}, err
	}
	if !exists {
		return PublishRoundResult{}, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("no local blind reviews staged for %s v%d; record all expected reviews first", item.ID, parsed.RFCVersion))
	}
	if st.Version != parsed.RFCVersion || st.BodySnapshot != item.Body {
		return PublishRoundResult{}, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("remote %s content or version drifted from staged blind review (remote v%d vs staged v%d); re-review current version", item.ID, parsed.RFCVersion, st.Version))
	}
	allApproved, _, err := validateAllExpectedReviewsPresent(st, eff.Repo.ReviewPolicy)
	if err != nil {
		return PublishRoundResult{}, err
	}

	var commentBuf strings.Builder
	fmt.Fprintf(&commentBuf, "## Blind Review Round — RFC v%d\n\n", st.Version)
	byReviewer := make(map[string]RFCReviewRecord, len(st.Reviews))
	for _, r := range st.Reviews {
		byReviewer[r.Reviewer] = r
	}
	for _, exp := range st.ExpectedReviewers {
		rec := byReviewer[exp]
		fmt.Fprintf(&commentBuf, "### Reviewer `%s` — `%s`\n\n", exp, rec.Verdict)
		if strings.TrimSpace(rec.Summary) != "" {
			commentBuf.WriteString(strings.TrimSpace(rec.Summary) + "\n\n")
		}
		if strings.TrimSpace(rec.Body) != "" {
			commentBuf.WriteString(strings.TrimSpace(rec.Body) + "\n\n")
		}
	}
	if strings.TrimSpace(opts.Adjudication) != "" {
		commentBuf.WriteString("### Adjudication\n\n")
		commentBuf.WriteString(strings.TrimSpace(opts.Adjudication) + "\n")
	}

	sanitizedComment := SanitizePublicText(commentBuf.String(), opts.LocalPrefixes)
	if err := client.AddWorkItemComment(ctx, item.ID, sanitizedComment); err != nil {
		return PublishRoundResult{}, err
	}

	ts := now().UTC().Format(time.RFC3339)
	needBump := !allApproved || opts.HasReviseBody
	if needBump {
		nextVer := st.Version + 1
		nextTitle, fErr := FormatTitle(PrefixRFC, nextVer, parsed.BodyTitle)
		if fErr != nil {
			return PublishRoundResult{}, fErr
		}
		inReview := forge.StatusInReview
		upd := forge.UpdateWorkItemInput{
			Title:  &nextTitle,
			Status: &inReview,
		}
		nextBody := item.Body
		if opts.HasReviseBody {
			sanitizedBody := SanitizePublicText(opts.ReviseBody, opts.LocalPrefixes)
			upd.Body = &sanitizedBody
			nextBody = sanitizedBody
		}
		updated, uErr := client.UpdateWorkItem(ctx, item.ID, upd)
		if uErr != nil {
			return PublishRoundResult{}, uErr
		}
		st.Version = nextVer
		st.BodySnapshot = nextBody
		st.Reviews = nil
		st.PublishedRound = nextVer - 1
		st.UpdatedAt = ts
		if err := WriteRFCStaging(commonDir, item.ID, st); err != nil {
			return PublishRoundResult{}, err
		}
		return PublishRoundResult{
			Item:           updated,
			Staging:        st,
			PublishedBody:  sanitizedComment,
			AllApproved:    false,
			VersionBumped:  true,
			CurrentVersion: nextVer,
		}, nil
	}

	st.PublishedRound = st.Version
	st.UpdatedAt = ts
	if err := WriteRFCStaging(commonDir, item.ID, st); err != nil {
		return PublishRoundResult{}, err
	}
	return PublishRoundResult{
		Item:           item,
		Staging:        st,
		PublishedBody:  sanitizedComment,
		AllApproved:    true,
		VersionBumped:  false,
		CurrentVersion: st.Version,
	}, nil
}

// RFCFinalize promotes [RFC v<N>] to [FINAL] + Backlog only after live re-read confirms
// remote version and body match unanimous approvals and explicit CLI --owner-confirmed or --yolo was given.
func RFCFinalize(
	ctx context.Context,
	client forge.WorkItemClient,
	commonDir, itemID string,
	ownerConfirmed bool,
	explicitYolo bool,
	eff config.EffectiveConfig,
) (forge.WorkItem, error) {
	if !ownerConfirmed && !explicitYolo {
		return forge.WorkItem{}, errcode.New(ErrWorkItemBlocked, "finalizing RFC requires explicit --owner-confirmed (or explicit CLI --yolo)")
	}
	if client == nil {
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeUnavailable, "forge workitem client unavailable")
	}
	normID, err := NormalizeRef(itemID)
	if err != nil {
		return forge.WorkItem{}, err
	}
	item, err := client.GetWorkItem(ctx, normID)
	if err != nil {
		return forge.WorkItem{}, err
	}
	parsed, err := validateRemoteRFCItem(item)
	if err != nil {
		return forge.WorkItem{}, err
	}
	st, exists, err := ReadRFCStaging(commonDir, item.ID)
	if err != nil {
		return forge.WorkItem{}, err
	}
	if !exists {
		return forge.WorkItem{}, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("no unanimous blind reviews staged for %s v%d", item.ID, parsed.RFCVersion))
	}
	if st.Version != parsed.RFCVersion || st.BodySnapshot != item.Body {
		return forge.WorkItem{}, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("remote %s (v%d) body or version changed since blind review (staged v%d); bump version and re-review before finalizing", item.ID, parsed.RFCVersion, st.Version))
	}
	allApproved, _, err := validateAllExpectedReviewsPresent(st, eff.Repo.ReviewPolicy)
	if err != nil {
		return forge.WorkItem{}, err
	}
	if !allApproved {
		return forge.WorkItem{}, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("cannot finalize %s v%d: not all expected reviewers approved (changes_requested requires bumping to v%d)", item.ID, st.Version, st.Version+1))
	}

	finalTitle, err := FormatTitle(PrefixFINAL, 0, parsed.BodyTitle)
	if err != nil {
		return forge.WorkItem{}, err
	}
	kindPRP := forge.KindPRP
	backlog := forge.StatusBacklog
	return client.UpdateWorkItem(ctx, item.ID, forge.UpdateWorkItemInput{
		Title:  &finalTitle,
		Kind:   &kindPRP,
		Status: &backlog,
	})
}
