package workitem

import (
	"context"
	"fmt"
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
	sanitizeFileURIRe     = regexp.MustCompile("file:///[^\\s)\\]\"'>`]+")
	sanitizeMacHomeRe     = regexp.MustCompile("(^|[^\\w/.\\-])(/Users/[^/\\s)\\]\"'>`]+(?:/[^\\s)\\]\"'>`]*)?)")
	sanitizeLinuxHomeRe   = regexp.MustCompile("(^|[^\\w/.\\-])(/home/[^/\\s)\\]\"'>`]+(?:/[^\\s)\\]\"'>`]*)?)")
	sanitizePrivTmpRe     = regexp.MustCompile("(^|[^\\w/.\\-])(/private/tmp/[^\\s)\\]\"'>`]*)")
	sanitizeWinHomeRe     = regexp.MustCompile("[A-Za-z]:\\\\Users\\\\[^\\\\\\s)\\]\"'>`]+(?:\\\\[^\\s)\\]\"'>`]*)?")
	sanitizeGHTokenRe     = regexp.MustCompile(`\b(?:ghp|gho|ghs|ghu)_[A-Za-z0-9]{10,}\b`)
	sanitizeGHPATRe       = regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{10,}\b`)
	sanitizeGLTokenRe     = regexp.MustCompile(`\b(?:glpat|glrt|gldt|gloas|glptt|glcbt|glimt|glft|glsoat|glagent)-[A-Za-z0-9._-]{9,}[A-Za-z0-9_-]`)
	sanitizeAWSAccessRe   = regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)
	sanitizeURLUserInfoRe = regexp.MustCompile("(?i)(https?://)([^/\\s:@\"'<>`]+):([^/\\s@\"'<>`]+)@")
	sanitizePrivTokenRe   = regexp.MustCompile("(?i)\\b((?:private|job)-token[\"'`]?\\s*[:=]\\s*[\"'`]?)([A-Za-z0-9._~+/=!@#$%^&*:-]*[A-Za-z0-9_~+/=!@#$%^&*-])")
	sanitizeAuthHdrRe     = regexp.MustCompile("(?i)\\b(authorization[\"'`]?\\s*[:=]\\s*[\"'`]?(?:bearer|basic)\\s+[\"'`]?)([A-Za-z0-9._~+/=!@#$%^&*:-]*[A-Za-z0-9_~+/=!@#$%^&*-])")
	sanitizeBearerBasicRe = regexp.MustCompile("(?i)\\b((?:bearer|basic)\\s+[\"'`]?)([A-Za-z0-9._~+/-]{7,}[A-Za-z0-9_~+/=-]=*)")
	sanitizePlainWordRe   = regexp.MustCompile(`^[A-Za-z][a-z]+$`)
	sanitizePrivKeyBlkRe  = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	sanitizePrivKeyHdrRe  = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
)

// SanitizePublicText redacts local filesystem paths, private keys, and common credentials/auth
// headers (GitHub/GitLab tokens, AWS access keys, URL userinfo, PRIVATE-TOKEN/JOB-TOKEN,
// Authorization Bearer/Basic, and standalone Bearer/Basic token values) before public output,
// while preserving normal Markdown links, inline code closing backticks, URL/API path segments
// (e.g. https://example.test/home/guide, /api/v1/home/feed), Chinese prose, and plain English
// words (e.g. "Basic Authentication").
// Automatic redaction only covers these common patterns and local prefixes; callers must still
// review public output before posting.
func SanitizePublicText(text string, localPrefixes []string) string {
	out := text
	// Run full-path regexes before localPrefixes so e.g. HOME=/Users/alice doesn't leave /repo/a.go behind.
	out = sanitizeFileURIRe.ReplaceAllString(out, "<LOCAL_URI>")
	out = sanitizePrivTmpRe.ReplaceAllString(out, "${1}<LOCAL_PATH>")
	out = sanitizeMacHomeRe.ReplaceAllString(out, "${1}<LOCAL_PATH>")
	out = sanitizeLinuxHomeRe.ReplaceAllString(out, "${1}<LOCAL_PATH>")
	out = sanitizeWinHomeRe.ReplaceAllString(out, "<LOCAL_PATH>")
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
	out = sanitizePrivKeyBlkRe.ReplaceAllString(out, "<REDACTED_PRIVATE_KEY>")
	out = sanitizePrivKeyHdrRe.ReplaceAllString(out, "<REDACTED_PRIVATE_KEY>")
	out = sanitizeURLUserInfoRe.ReplaceAllString(out, "${1}<REDACTED_SECRET>@")
	out = sanitizePrivTokenRe.ReplaceAllString(out, "${1}<REDACTED_SECRET>")
	out = sanitizeAuthHdrRe.ReplaceAllString(out, "${1}<REDACTED_SECRET>")
	out = sanitizeBearerBasicRe.ReplaceAllStringFunc(out, func(m string) string {
		parts := sanitizeBearerBasicRe.FindStringSubmatch(m)
		if len(parts) != 3 || sanitizePlainWordRe.MatchString(parts[2]) {
			return m
		}
		return parts[1] + "<REDACTED_SECRET>"
	})
	out = sanitizeGHTokenRe.ReplaceAllString(out, "<REDACTED_SECRET>")
	out = sanitizeGHPATRe.ReplaceAllString(out, "<REDACTED_SECRET>")
	out = sanitizeGLTokenRe.ReplaceAllString(out, "<REDACTED_SECRET>")
	out = sanitizeAWSAccessRe.ReplaceAllString(out, "<REDACTED_SECRET>")
	return out
}

// RFCNextStep names the single mutually exclusive next action derived from RFC staging.
type RFCNextStep string

const (
	RFCNextRecordReview RFCNextStep = "record_review"
	RFCNextPublishRound RFCNextStep = "publish_round"
	RFCNextFinalize     RFCNextStep = "finalize"
)

// RFCProgress is the pure derived view of blind-review progress, missing reviewers,
// and the single non-authorizing next step shared by inspect, record-review, publish-round, and finalize.
type RFCProgress struct {
	Version              int         `json:"version"`
	MissingReviewers     []string    `json:"missing_reviewers"`
	RecordedCount        int         `json:"recorded_count"`
	ExpectedCount        int         `json:"expected_count"`
	AllApproved          bool        `json:"all_approved"`
	ChangesRequestedBy   []string    `json:"changes_requested_by,omitempty"`
	RoundPublished       bool        `json:"round_published"`
	ReadyToFinalize      bool        `json:"ready_to_finalize"`
	RequiresConfirmation bool        `json:"requires_confirmation,omitempty"`
	NextStep             RFCNextStep `json:"next_step"`
	NextReason           string      `json:"next_reason"`
	FollowupArgs         []string    `json:"followup_args,omitempty"`
	FollowupCommand      string      `json:"followup_command,omitempty"`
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
	return readJSONFile[RFCStaging](RFCStagingPath(commonDir, itemID), "RFC staging")
}

// WriteRFCStaging atomically writes local RFC staging.
func WriteRFCStaging(commonDir, itemID string, st RFCStaging) error {
	if strings.TrimSpace(commonDir) == "" {
		return errcode.New(errcode.ErrInvalidUsage, "commonDir must not be empty")
	}
	return writeJSONFile(RFCStagingPath(commonDir, itemID), "RFC staging", st)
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

func sameReviewerSet(a, b []string) bool {
	setA := make(map[string]struct{}, len(a))
	for _, r := range a {
		if r = strings.TrimSpace(r); r != "" {
			setA[r] = struct{}{}
		}
	}
	setB := make(map[string]struct{}, len(b))
	for _, r := range b {
		if r = strings.TrimSpace(r); r != "" {
			setB[r] = struct{}{}
		}
	}
	if len(setA) != len(setB) {
		return false
	}
	for r := range setA {
		if _, ok := setB[r]; !ok {
			return false
		}
	}
	return true
}

func isSubstantiveReviewChange(prev, next RFCReviewRecord) bool {
	return prev.Verdict != next.Verdict ||
		strings.TrimSpace(prev.Summary) != strings.TrimSpace(next.Summary) ||
		strings.TrimSpace(prev.Body) != strings.TrimSpace(next.Body)
}

func filterReviewsToExpected(reviews []RFCReviewRecord, expected []string) []RFCReviewRecord {
	allowed := make(map[string]struct{}, len(expected))
	for _, exp := range expected {
		allowed[exp] = struct{}{}
	}
	var out []RFCReviewRecord
	for _, rec := range reviews {
		if _, ok := allowed[rec.Reviewer]; ok {
			out = append(out, rec)
		}
	}
	return out
}

func errSameVersionBodyDrift(itemID string, version int) error {
	return errcode.New(
		ErrWorkItemBlocked,
		fmt.Sprintf(
			"remote %s body changed while title stayed [RFC v%d]; verify the substantive edit and bump the remote title to [RFC v%d] before re-recording reviews (or restore the v%d body)",
			itemID, version, version+1, version,
		),
	)
}

func loadOrRebuildRFCStaging(
	commonDir string,
	item forge.WorkItem,
	parsed ParsedTitle,
	explicitReviewers []string,
	userCfg config.UserConfig,
	policy config.ReviewPolicy,
	now time.Time,
) (st RFCStaging, exists bool, reviewersChanged bool, err error) {
	st, exists, err = ReadRFCStaging(commonDir, item.ID)
	if err != nil {
		return RFCStaging{}, false, false, err
	}
	if exists && st.Version == parsed.RFCVersion && strings.TrimSpace(st.BodySnapshot) != strings.TrimSpace(item.Body) {
		return RFCStaging{}, true, false, errSameVersionBodyDrift(item.ID, st.Version)
	}
	if !exists || st.Version != parsed.RFCVersion {
		reviewers, rErr := ResolveExpectedReviewers(explicitReviewers, userCfg, policy)
		if rErr != nil {
			return RFCStaging{}, false, false, rErr
		}
		st = RFCStaging{
			ItemID:            item.ID,
			Version:           parsed.RFCVersion,
			BodySnapshot:      item.Body,
			ExpectedReviewers: reviewers,
			UpdatedAt:         now.UTC().Format(time.RFC3339),
		}
		return st, false, false, nil
	}
	if len(explicitReviewers) > 0 {
		reviewers, rErr := ResolveExpectedReviewers(explicitReviewers, userCfg, policy)
		if rErr != nil {
			return RFCStaging{}, true, false, rErr
		}
		if !sameReviewerSet(st.ExpectedReviewers, reviewers) {
			st.PublishedRound = 0
			st.Reviews = filterReviewsToExpected(st.Reviews, reviewers)
			reviewersChanged = true
		}
		st.ExpectedReviewers = reviewers
	} else if len(st.ExpectedReviewers) == 0 || (policy.MinReviewers > 0 && len(st.ExpectedReviewers) < policy.MinReviewers) {
		reviewers, rErr := ResolveExpectedReviewers(nil, userCfg, policy)
		if rErr != nil {
			return RFCStaging{}, true, false, rErr
		}
		if !sameReviewerSet(st.ExpectedReviewers, reviewers) {
			st.PublishedRound = 0
			st.Reviews = filterReviewsToExpected(st.Reviews, reviewers)
			reviewersChanged = true
		}
		st.ExpectedReviewers = reviewers
	}
	return st, true, reviewersChanged, nil
}

// EvaluateRFCProgress computes the authoritative blind-review progress and next step
// from existing RFCStaging fields (no extra state file or digest).
func EvaluateRFCProgress(st RFCStaging, policy config.ReviewPolicy) (RFCProgress, error) {
	if len(st.ExpectedReviewers) == 0 {
		return RFCProgress{}, errcode.New(ErrWorkItemBlocked, "expected_reviewers is empty")
	}
	seenExp := make(map[string]bool, len(st.ExpectedReviewers))
	expected := make([]string, 0, len(st.ExpectedReviewers))
	for _, exp := range st.ExpectedReviewers {
		if exp == "" || seenExp[exp] {
			continue
		}
		seenExp[exp] = true
		expected = append(expected, exp)
	}
	if len(expected) == 0 {
		return RFCProgress{}, errcode.New(ErrWorkItemBlocked, "expected_reviewers is empty")
	}
	if policy.MinReviewers > 0 && len(expected) < policy.MinReviewers {
		return RFCProgress{}, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("expected_reviewers count (%d) is below review_policy.min_reviewers (%d)", len(expected), policy.MinReviewers))
	}

	byReviewer := make(map[string]RFCReviewRecord, len(st.Reviews))
	for _, rec := range st.Reviews {
		byReviewer[rec.Reviewer] = rec
	}

	missing := make([]string, 0)
	var changesReq []string
	recorded := 0
	for _, exp := range expected {
		rec, ok := byReviewer[exp]
		if !ok {
			missing = append(missing, exp)
			continue
		}
		recorded++
		if rec.Verdict != "approve" {
			changesReq = append(changesReq, exp)
		}
	}

	allReceived := len(missing) == 0
	allApproved := allReceived && len(changesReq) == 0
	roundPublished := allReceived && st.Version > 0 && st.PublishedRound == st.Version
	readyToFinalize := allApproved && roundPublished

	prog := RFCProgress{
		Version:            st.Version,
		MissingReviewers:   missing,
		RecordedCount:      recorded,
		ExpectedCount:      len(expected),
		AllApproved:        allApproved,
		ChangesRequestedBy: changesReq,
		RoundPublished:     roundPublished,
		ReadyToFinalize:    readyToFinalize,
	}

	switch {
	case !allReceived:
		prog.NextStep = RFCNextRecordReview
		prog.NextReason = fmt.Sprintf("blind review incomplete for %s v%d: missing review(s) from %s (%d/%d received); record locally via --record-review <file|-> before publishing", st.ItemID, st.Version, strings.Join(missing, ", "), recorded, len(expected))
		prog.FollowupArgs = []string{"rfc", st.ItemID, "--record-review", "-"}
	case !allApproved:
		prog.NextStep = RFCNextPublishRound
		prog.NextReason = fmt.Sprintf("changes requested by %s for %s v%d; publish sanitized round summary and bump to v%d (clears prior votes)", strings.Join(changesReq, ", "), st.ItemID, st.Version, st.Version+1)
		prog.FollowupArgs = []string{"rfc", st.ItemID, "--publish-round"}
	case !roundPublished:
		prog.NextStep = RFCNextPublishRound
		prog.NextReason = fmt.Sprintf("all %d reviewers approved %s v%d, but this round has not been published yet; publish sanitized summary and review before requesting Owner confirmation", len(expected), st.ItemID, st.Version)
		prog.FollowupArgs = []string{"rfc", st.ItemID, "--publish-round"}
	default:
		prog.NextStep = RFCNextFinalize
		prog.RequiresConfirmation = true
		prog.NextReason = fmt.Sprintf("all %d reviewers approved %s v%d and round is published; obtain explicit Owner confirmation before finalizing (next step does not grant write authority)", len(expected), st.ItemID, st.Version)
		prog.FollowupArgs = []string{"rfc", st.ItemID, "--finalize"}
	}
	return prog, nil
}

func fetchRemoteRFCItem(ctx context.Context, client forge.WorkItemClient, itemID string) (forge.WorkItem, ParsedTitle, error) {
	if client == nil {
		return forge.WorkItem{}, ParsedTitle{}, errcode.New(errcode.ErrForgeUnavailable, "forge workitem client unavailable")
	}
	normID, err := NormalizeRef(itemID)
	if err != nil {
		return forge.WorkItem{}, ParsedTitle{}, err
	}
	item, err := client.GetWorkItem(ctx, normID)
	if err != nil {
		return forge.WorkItem{}, ParsedTitle{}, err
	}
	parsed, err := validateRemoteRFCItem(item)
	if err != nil {
		return forge.WorkItem{}, ParsedTitle{}, err
	}
	return item, parsed, nil
}

func loadVerifiedRFCStaging(commonDir string, item forge.WorkItem, parsed ParsedTitle, explicitReviewers []string, userCfg config.UserConfig, policy config.ReviewPolicy) (RFCStaging, RFCProgress, error) {
	st, exists, err := ReadRFCStaging(commonDir, item.ID)
	if err != nil {
		return RFCStaging{}, RFCProgress{}, err
	}
	if !exists {
		return RFCStaging{}, RFCProgress{}, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("no local blind reviews staged for %s v%d; record all expected reviews first", item.ID, parsed.RFCVersion))
	}
	if st.Version == parsed.RFCVersion && strings.TrimSpace(st.BodySnapshot) != strings.TrimSpace(item.Body) {
		return RFCStaging{}, RFCProgress{}, errSameVersionBodyDrift(item.ID, st.Version)
	}
	if st.Version != parsed.RFCVersion {
		return RFCStaging{}, RFCProgress{}, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("remote %s content or version drifted from staged blind review (remote v%d vs staged v%d); re-review current version", item.ID, parsed.RFCVersion, st.Version))
	}
	if len(explicitReviewers) > 0 {
		reviewers, rErr := ResolveExpectedReviewers(explicitReviewers, userCfg, policy)
		if rErr != nil {
			return RFCStaging{}, RFCProgress{}, rErr
		}
		if !sameReviewerSet(st.ExpectedReviewers, reviewers) {
			st.PublishedRound = 0
			st.Reviews = filterReviewsToExpected(st.Reviews, reviewers)
		}
		st.ExpectedReviewers = reviewers
	}
	prog, err := EvaluateRFCProgress(st, policy)
	if err != nil {
		return RFCStaging{}, RFCProgress{}, err
	}
	if len(prog.MissingReviewers) > 0 {
		return RFCStaging{}, RFCProgress{}, errcode.New(ErrWorkItemBlocked, prog.NextReason)
	}
	return st, prog, nil
}

// RFCInspect loads the remote [RFC v<N>] item, reconciles local staging (rebuilding if missing),
// computes derived review progress, and returns a passive read-only dispatch_hint only while
// reviews are still missing.
func RFCInspect(
	ctx context.Context,
	client forge.WorkItemClient,
	commonDir, itemID string,
	explicitReviewers []string,
	eff config.EffectiveConfig,
	now func() time.Time,
) (forge.WorkItem, RFCStaging, RFCProgress, *dispatch.Hint, error) {
	if now == nil {
		now = time.Now
	}
	item, parsed, err := fetchRemoteRFCItem(ctx, client, itemID)
	if err != nil {
		return forge.WorkItem{}, RFCStaging{}, RFCProgress{}, nil, err
	}
	st, _, _, err := loadOrRebuildRFCStaging(commonDir, item, parsed, explicitReviewers, eff.User, eff.Repo.ReviewPolicy, now())
	if err != nil {
		return forge.WorkItem{}, RFCStaging{}, RFCProgress{}, nil, err
	}
	prog, err := EvaluateRFCProgress(st, eff.Repo.ReviewPolicy)
	if err != nil {
		return forge.WorkItem{}, RFCStaging{}, RFCProgress{}, nil, err
	}
	var hint *dispatch.Hint
	if prog.NextStep == RFCNextRecordReview {
		hint = BuildRFCDispatchHint(item.ID, st.Version, eff.User)
	}
	return item, st, prog, hint, nil
}

// RFCRecordReview records a single reviewer's blind verdict locally (ZERO remote writes).
// Re-submitting with the same reviewer ID overwrites that reviewer's slot rather than faking extra votes.
// Adding a new slot, changing the reviewer list, or making a substantive edit clears PublishedRound;
// re-submitting identical (verdict, summary, body) preserves PublishedRound.
func RFCRecordReview(
	ctx context.Context,
	client forge.WorkItemClient,
	commonDir, itemID string,
	rec RFCReviewRecord,
	explicitReviewers []string,
	eff config.EffectiveConfig,
	now func() time.Time,
) (RFCStaging, RFCProgress, error) {
	if now == nil {
		now = time.Now
	}
	rec.Reviewer = strings.TrimSpace(rec.Reviewer)
	rec.Verdict = strings.ToLower(strings.TrimSpace(rec.Verdict))
	if rec.Reviewer == "" {
		return RFCStaging{}, RFCProgress{}, errcode.New(errcode.ErrInvalidUsage, "review record requires non-empty reviewer")
	}
	if rec.Verdict != "approve" && rec.Verdict != "changes_requested" {
		return RFCStaging{}, RFCProgress{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid review verdict %q (expected approve or changes_requested)", rec.Verdict))
	}
	item, parsed, err := fetchRemoteRFCItem(ctx, client, itemID)
	if err != nil {
		return RFCStaging{}, RFCProgress{}, err
	}
	ts := now()
	st, exists, reviewersChanged, err := loadOrRebuildRFCStaging(commonDir, item, parsed, explicitReviewers, eff.User, eff.Repo.ReviewPolicy, ts)
	if err != nil {
		return RFCStaging{}, RFCProgress{}, err
	}
	allowed := false
	for _, exp := range st.ExpectedReviewers {
		if exp == rec.Reviewer {
			allowed = true
			break
		}
	}
	if !allowed {
		return RFCStaging{}, RFCProgress{}, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("reviewer %q is not in expected_reviewers (%s)", rec.Reviewer, strings.Join(st.ExpectedReviewers, ", ")))
	}
	rec.RecordedAt = ts.UTC().Format(time.RFC3339)

	replaced := false
	substantive := false
	for i := range st.Reviews {
		if st.Reviews[i].Reviewer == rec.Reviewer {
			substantive = isSubstantiveReviewChange(st.Reviews[i], rec)
			st.Reviews[i] = rec
			replaced = true
			break
		}
	}
	if !replaced {
		st.Reviews = append(st.Reviews, rec)
		substantive = true
	}
	if substantive || reviewersChanged {
		st.PublishedRound = 0
	}
	if !exists || substantive || reviewersChanged {
		st.UpdatedAt = rec.RecordedAt
		if err := WriteRFCStaging(commonDir, item.ID, st); err != nil {
			return RFCStaging{}, RFCProgress{}, err
		}
	}
	prog, err := EvaluateRFCProgress(st, eff.Repo.ReviewPolicy)
	if err != nil {
		return RFCStaging{}, RFCProgress{}, err
	}
	return st, prog, nil
}

// PublishRoundOptions configures sanitized publication of a completed blind-review round.
type PublishRoundOptions struct {
	Adjudication      string
	ReviseBody        string
	HasReviseBody     bool
	ExplicitReviewers []string
	LocalPrefixes     []string
}

// PublishRoundResult summarizes the published comment and whether the RFC bumped to v<N+1>.
// Progress is exposed with json:"-" so CLI callers emit a single top-level data.progress field.
type PublishRoundResult struct {
	Item             forge.WorkItem `json:"item"`
	Staging          RFCStaging     `json:"staging"`
	PublishedBody    string         `json:"published_body,omitempty"`
	AlreadyPublished bool           `json:"already_published,omitempty"`
	AllApproved      bool           `json:"all_approved"`
	VersionBumped    bool           `json:"version_bumped"`
	CurrentVersion   int            `json:"current_version"`
	Progress         RFCProgress    `json:"-"`
}

// RFCPublishRound verifies all expected reviewers have submitted for the current remote (vN, body),
// skips duplicate remote comments when the unanimous round is already published with no body change,
// sanitizes public text, posts the round summary comment, and bumps to [RFC v<N+1>] if any
// reviewer requested changes or the revised body differs from the current remote body.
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
	item, parsed, err := fetchRemoteRFCItem(ctx, client, itemID)
	if err != nil {
		return PublishRoundResult{}, err
	}
	st, prog, err := loadVerifiedRFCStaging(commonDir, item, parsed, opts.ExplicitReviewers, eff.User, eff.Repo.ReviewPolicy)
	if err != nil {
		return PublishRoundResult{}, err
	}

	var sanitizedBody string
	bodyChanged := false
	if opts.HasReviseBody {
		sanitizedBody = SanitizePublicText(opts.ReviseBody, opts.LocalPrefixes)
		bodyChanged = strings.TrimSpace(sanitizedBody) != strings.TrimSpace(item.Body)
	}
	needBump := !prog.AllApproved || bodyChanged
	if !needBump && st.PublishedRound == st.Version {
		return PublishRoundResult{
			Item:             item,
			Staging:          st,
			AlreadyPublished: true,
			AllApproved:      true,
			VersionBumped:    false,
			CurrentVersion:   st.Version,
			Progress:         prog,
		}, nil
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
		if bodyChanged {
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
		postProg, pErr := EvaluateRFCProgress(st, eff.Repo.ReviewPolicy)
		if pErr != nil {
			return PublishRoundResult{}, pErr
		}
		return PublishRoundResult{
			Item:           updated,
			Staging:        st,
			PublishedBody:  sanitizedComment,
			AllApproved:    false,
			VersionBumped:  true,
			CurrentVersion: nextVer,
			Progress:       postProg,
		}, nil
	}

	st.PublishedRound = st.Version
	st.UpdatedAt = ts
	if err := WriteRFCStaging(commonDir, item.ID, st); err != nil {
		return PublishRoundResult{}, err
	}
	postProg, pErr := EvaluateRFCProgress(st, eff.Repo.ReviewPolicy)
	if pErr != nil {
		return PublishRoundResult{}, pErr
	}
	return PublishRoundResult{
		Item:           item,
		Staging:        st,
		PublishedBody:  sanitizedComment,
		AllApproved:    true,
		VersionBumped:  false,
		CurrentVersion: st.Version,
		Progress:       postProg,
	}, nil
}

// RFCFinalize promotes [RFC v<N>] to [FINAL] + Backlog only after live re-read confirms
// remote version and body match unanimous approvals, the current round is published
// (reusing EvaluateRFCProgress), and explicit CLI --owner-confirmed or --yolo was given.
func RFCFinalize(
	ctx context.Context,
	client forge.WorkItemClient,
	commonDir, itemID string,
	ownerConfirmed bool,
	explicitYolo bool,
	explicitReviewers []string,
	eff config.EffectiveConfig,
) (forge.WorkItem, error) {
	if !ownerConfirmed && !explicitYolo {
		return forge.WorkItem{}, errcode.New(ErrWorkItemBlocked, "finalizing RFC requires explicit --owner-confirmed (or explicit CLI --yolo)")
	}
	item, parsed, err := fetchRemoteRFCItem(ctx, client, itemID)
	if err != nil {
		return forge.WorkItem{}, err
	}
	st, prog, err := loadVerifiedRFCStaging(commonDir, item, parsed, explicitReviewers, eff.User, eff.Repo.ReviewPolicy)
	if err != nil {
		return forge.WorkItem{}, err
	}
	if !prog.AllApproved {
		return forge.WorkItem{}, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("cannot finalize %s v%d: not all expected reviewers approved (changes_requested requires bumping to v%d)", item.ID, st.Version, st.Version+1))
	}
	if !prog.ReadyToFinalize {
		return forge.WorkItem{}, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("cannot finalize %s v%d: %s", item.ID, st.Version, prog.NextReason))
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
