package workitem

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/testutil"
)

type memWorkItemClient struct {
	mu           sync.Mutex
	items        map[string]forge.WorkItem
	nextNum      int
	createCalls  int
	updateCalls  int
	closeCalls   int
	commentCalls int
	comments     []string
	listErr      error
	listSync     forge.SyncState
}

func newMemClient() *memWorkItemClient {
	return &memWorkItemClient{
		items:    make(map[string]forge.WorkItem),
		nextNum:  100,
		listSync: forge.SyncSynced,
	}
}

func (m *memWorkItemClient) GetWorkItem(_ context.Context, id string) (forge.WorkItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	it, ok := m.items[id]
	if !ok {
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeNotFound, "not found: "+id)
	}
	return it, nil
}

func (m *memWorkItemClient) ListWorkItems(_ context.Context, _ forge.ListWorkItemsOptions) (forge.ListWorkItemsResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var list []forge.WorkItem
	for _, it := range m.items {
		list = append(list, it)
	}
	if m.listErr != nil {
		return forge.ListWorkItemsResult{Items: list, SyncState: m.listSync}, m.listErr
	}
	return forge.ListWorkItemsResult{Items: list, SyncState: m.listSync}, nil
}

func (m *memWorkItemClient) CreateWorkItem(_ context.Context, in forge.CreateWorkItemInput) (forge.WorkItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createCalls++
	m.nextNum++
	id := fmt.Sprintf("#%d", m.nextNum)
	it := forge.WorkItem{
		ID:              id,
		Number:          m.nextNum,
		Title:           in.Title,
		Body:            in.Body,
		State:           "open",
		Kind:            in.Kind,
		Status:          in.Status,
		SyncState:       forge.SyncSynced,
		DependencyState: forge.DepClear,
	}
	m.items[id] = it
	return it, nil
}

func (m *memWorkItemClient) UpdateWorkItem(_ context.Context, id string, in forge.UpdateWorkItemInput) (forge.WorkItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.updateCalls++
	it, ok := m.items[id]
	if !ok {
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeNotFound, "not found: "+id)
	}
	if in.Title != nil {
		it.Title = *in.Title
	}
	if in.Body != nil {
		it.Body = *in.Body
	}
	if in.Kind != nil {
		it.Kind = *in.Kind
		if *in.Kind == forge.KindPRP {
			it.IssueType = "Feature"
		} else if *in.Kind == forge.KindBug {
			it.IssueType = "Bug"
		}
	}
	if in.Status != nil {
		it.Status = *in.Status
	}
	m.items[id] = it
	return it, nil
}

func (m *memWorkItemClient) CloseWorkItem(_ context.Context, id string, in forge.CloseWorkItemInput) (forge.WorkItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closeCalls++
	it := m.items[id]
	it.State = "closed"
	it.Status = in.Status
	m.items[id] = it
	return it, nil
}

func (m *memWorkItemClient) AddWorkItemComment(_ context.Context, _ string, body string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.commentCalls++
	m.comments = append(m.comments, body)
	return nil
}

func (m *memWorkItemClient) ListOpenPRsReferencing(_ context.Context, _ string, _ int) (forge.ReferencingPRsResult, error) {
	return forge.ReferencingPRsResult{SyncState: forge.SyncSynced}, nil
}

func (m *memWorkItemClient) FormatWorkItemRef(id string) string {
	n, err := NormalizeRef(id)
	if err != nil {
		return ""
	}
	return n
}

var testAutoCloseRe = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\b\s*:?\s*#([1-9][0-9]*)\b`)
var testRefRe = regexp.MustCompile(`#([1-9][0-9]*)\b`)

func (m *memWorkItemClient) HasAutoCloseKeyword(text string, itemID string) bool {
	want := strings.TrimPrefix(itemID, "#")
	for _, match := range testAutoCloseRe.FindAllStringSubmatch(text, -1) {
		if len(match) == 2 && match[1] == want {
			return true
		}
	}
	return false
}

func (m *memWorkItemClient) ExtractReferencedWorkItems(text string) []string {
	seen := map[string]bool{}
	var out []string
	for _, match := range testRefRe.FindAllStringSubmatch(text, -1) {
		ref := "#" + match[1]
		if !seen[ref] {
			seen[ref] = true
			out = append(out, ref)
		}
	}
	return out
}

func TestParseAndFormatTitlePrefixes(t *testing.T) {
	t.Parallel()
	valid := []struct {
		raw  string
		kind PrefixKind
		ver  int
		body string
	}{
		{"[Jot] small idea", PrefixJot, 0, "small idea"},
		{"[Bug] crash on nil", PrefixBug, 0, "crash on nil"},
		{"[RFC v1] new engine", PrefixRFC, 1, "new engine"},
		{"[RFC v12] iterate", PrefixRFC, 12, "iterate"},
		{"[FINAL] shipped design", PrefixFINAL, 0, "shipped design"},
	}
	for _, tc := range valid {
		p := ParseTitle(tc.raw)
		if !p.Valid || p.PrefixKind != tc.kind || p.RFCVersion != tc.ver || p.BodyTitle != tc.body {
			t.Errorf("ParseTitle(%q) = %+v, want valid kind=%q ver=%d body=%q", tc.raw, p, tc.kind, tc.ver, tc.body)
		}
		f, err := FormatTitle(tc.kind, tc.ver, tc.body)
		if err != nil || f != tc.raw {
			t.Errorf("FormatTitle(%q,%d,%q) = (%q,%v), want %q", tc.kind, tc.ver, tc.body, f, err, tc.raw)
		}
	}

	invalid := []string{
		"",
		"[RFC Draft] old style",
		"[prp] lowercase",
		"[PRP] legacy",
		"[jot] lowercase",
		"[RFC v0] zero",
		"[RFC v01] leading zero",
		"[FINAL] [Bug] double prefix",
		"[Bug] trailing [FINAL]",
		"[Jot]   ",
		"no prefix at all",
	}
	for _, raw := range invalid {
		if p := ParseTitle(raw); p.Valid {
			t.Errorf("ParseTitle(%q) = valid (%+v), want invalid", raw, p)
		}
	}

	// NormalizeRef supports #42, 42, and Step 6A short codes.
	for _, pair := range [][2]string{{"42", "#42"}, {"#42", "#42"}, {"PRP-01A2", "PRP-01A2"}, {"JOT-E6F7", "JOT-E6F7"}} {
		got, err := NormalizeRef(pair[0])
		if err != nil || got != pair[1] {
			t.Errorf("NormalizeRef(%q) = (%q,%v), want %q", pair[0], got, err, pair[1])
		}
	}
	for _, bad := range []string{"", "0", "#0", "-1", "bad ref", "--flag"} {
		_, err := NormalizeRef(bad)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}
}

func TestCacheConcurrencyAndPrivateJotsProtection(t *testing.T) {
	cfgHome := t.TempDir()
	t.Setenv("MDF_CONFIG_HOME", cfgHome)

	commonDir := t.TempDir()
	client := newMemClient()
	client.items["#1"] = forge.WorkItem{ID: "#1", Title: "[FINAL] one", State: "open", Kind: forge.KindPRP, Status: forge.StatusBacklog, SyncState: forge.SyncSynced, DependencyState: forge.DepClear}

	// Private jots append & list
	repoID := RepoID("acme-test/synth", commonDir)
	jPath, _, err := AppendLocalJot(repoID, "small screen export clipped", "repro on 375px", time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("AppendLocalJot: %v", err)
	}
	beforeBytes, err := os.ReadFile(jPath)
	if err != nil {
		t.Fatal(err)
	}
	beforeHash := sha256.Sum256(beforeBytes)

	_, entries, err := ListLocalJots(repoID)
	if err != nil || len(entries) != 1 || entries[0].Title != "small screen export clipped" || entries[0].Body != "repro on 375px" {
		t.Fatalf("ListLocalJots: err=%v entries=%+v", err, entries)
	}

	// Concurrent cache refresh + reads (verified under -race)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = RefreshCache(context.Background(), commonDir, "acme-test/synth", client, time.Now)
			_, _, _ = ReadCache(commonDir)
		}()
	}
	wg.Wait()

	// N-5A-01: pagination failure must NOT write fake SyncSynced cache
	_ = os.Remove(CachePath(commonDir))
	client.listErr = errcode.New(errcode.ErrForgeResponse, "truncated")
	client.listSync = forge.SyncPaginationIncomplete
	badCF, err := RefreshCache(context.Background(), commonDir, "acme-test/synth", client, time.Now)
	testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	if badCF.SyncState != forge.SyncPaginationIncomplete || len(badCF.Items) != 1 || badCF.Items[0].DependencyState != forge.DepUnknown {
		t.Fatalf("unexpected failed RefreshCache: %+v", badCF)
	}
	if _, exists, _ := ReadCache(commonDir); exists {
		t.Fatalf("truncated RefreshCache must not persist fake synced cache")
	}

	// Private jots SHA-256 remains 100% untouched after cache reset!
	afterBytes, err := os.ReadFile(jPath)
	if err != nil {
		t.Fatal(err)
	}
	afterHash := sha256.Sum256(afterBytes)
	if hex.EncodeToString(beforeHash[:]) != hex.EncodeToString(afterHash[:]) {
		t.Fatalf("private jots file modified unexpectedly")
	}
}

func TestPromoteJotNegativeAndIdempotentRecovery_N5A02(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	client := newMemClient()
	client.items["#10"] = forge.WorkItem{ID: "#10", Number: 10, Title: "[Jot] closed idea", State: "closed", Status: forge.StatusDone, SyncState: forge.SyncSynced}
	client.items["#11"] = forge.WorkItem{ID: "#11", Number: 11, Title: "[FINAL] already done", State: "open", Kind: forge.KindPRP, Status: forge.StatusBacklog, SyncState: forge.SyncSynced}
	client.items["#12"] = forge.WorkItem{ID: "#12", Number: 12, Title: "[RFC v1] half promoted", State: "open", Status: forge.StatusDraft, SyncState: forge.SyncSynced}
	client.items["#13"] = forge.WorkItem{ID: "#13", Number: 13, Title: "[Jot] real bug", State: "open", Status: forge.StatusDraft, SyncState: forge.SyncSynced}

	// Negative: closed & [FINAL] rejected with 0 remote writes
	_, err := PromoteJot(ctx, client, "#10", PromoteOptions{To: "prp"})
	testutil.AssertErrCode(t, err, ErrWorkItemBlocked)
	_, err = PromoteJot(ctx, client, "#11", PromoteOptions{To: "prp"})
	testutil.AssertErrCode(t, err, ErrWorkItemBlocked)
	if client.createCalls != 0 || client.updateCalls != 0 {
		t.Fatalf("expected 0 writes on rejected promote, got create=%d update=%d", client.createCalls, client.updateCalls)
	}

	// Recovery 1: half-promoted #12 converges in place with same ID and 0 creates
	p12, err := PromoteJot(ctx, client, "#12", PromoteOptions{To: "rfc", OpenReview: true})
	if err != nil {
		t.Fatalf("PromoteJot half-promoted #12: %v", err)
	}
	if p12.ID != "#12" || p12.Title != "[RFC v1] half promoted" || p12.Status != forge.StatusInReview || p12.IssueType != "Feature" {
		t.Fatalf("unexpected promoted #12: %+v", p12)
	}
	if client.createCalls != 0 {
		t.Fatalf("expected 0 CreateWorkItem calls, got %d", client.createCalls)
	}

	// Recovery 2: [Jot] #13 -> [Bug] same ID
	p13, err := PromoteJot(ctx, client, "#13", PromoteOptions{To: "bug"})
	if err != nil {
		t.Fatalf("PromoteJot #13 -> bug: %v", err)
	}
	if p13.ID != "#13" || p13.Title != "[Bug] real bug" || p13.Status != forge.StatusBacklog || p13.IssueType != "Bug" || client.createCalls != 0 {
		t.Fatalf("unexpected promoted #13: %+v (creates=%d)", p13, client.createCalls)
	}
}

func TestRFCBlindReviewSanitizationAndFinalize_N5A03(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	commonDir := t.TempDir()
	client := newMemClient()
	client.items["#50"] = forge.WorkItem{
		ID: "#50", Number: 50, Title: "[RFC v1] design workitems", Body: "body v1",
		State: "open", Kind: forge.KindPRP, Status: forge.StatusInReview, SyncState: forge.SyncSynced,
	}

	emptyEff := config.EffectiveConfig{}
	// 1) Empty expected_reviewers blocked with 0 remote writes
	_, _, _, err := RFCInspect(ctx, client, commonDir, "#50", nil, emptyEff, time.Now)
	testutil.AssertErrCode(t, err, ErrWorkItemBlocked)

	eff := config.EffectiveConfig{
		Repo: config.RepoConfig{ReviewPolicy: config.ReviewPolicy{MinReviewers: 2}},
		User: config.UserConfig{Stages: map[string][]config.AgentPref{
			"rfc_review": {
				{Harness: "codex", Model: "helium"},
				{Harness: "claude", Model: "carbon"},
			},
		}},
	}

	// 2) Record 1st review locally (0 remote writes)
	_, err = RFCRecordReview(ctx, client, commonDir, "#50", RFCReviewRecord{
		Reviewer: "codex/helium", Verdict: "approve",
		Body: "checked /Users/secret/repo and /private/tmp/work and ghp_1234567890abcdef and /api/v1/users",
	}, nil, eff, time.Now)
	if err != nil {
		t.Fatalf("RFCRecordReview 1: %v", err)
	}
	// Duplicate submission by SAME reviewer ID must overwrite slot, NOT fake 2 votes!
	_, err = RFCRecordReview(ctx, client, commonDir, "#50", RFCReviewRecord{
		Reviewer: "codex/helium", Verdict: "approve",
		Body: "checked /Users/secret/repo and /private/tmp/work and ghp_1234567890abcdef and /api/v1/users",
	}, nil, eff, time.Now)
	if err != nil {
		t.Fatalf("RFCRecordReview dup: %v", err)
	}
	if client.commentCalls != 0 || client.updateCalls != 0 {
		t.Fatalf("blind review recording must do 0 remote writes")
	}

	// Publish & Finalize blocked while only 1/2 reviewers returned
	_, err = RFCPublishRound(ctx, client, commonDir, "#50", PublishRoundOptions{}, eff, time.Now)
	testutil.AssertErrCode(t, err, ErrWorkItemBlocked)
	_, err = RFCFinalize(ctx, client, commonDir, "#50", true, false, eff)
	testutil.AssertErrCode(t, err, ErrWorkItemBlocked)
	if client.commentCalls != 0 || client.updateCalls != 0 {
		t.Fatalf("blocked publish/finalize must do 0 remote writes")
	}

	// 3) 2nd reviewer requests changes -> PublishRound sanitizes & bumps to [RFC v2] clearing old votes
	_, err = RFCRecordReview(ctx, client, commonDir, "#50", RFCReviewRecord{
		Reviewer: "claude/carbon", Verdict: "changes_requested", Summary: "fix pagination",
	}, nil, eff, time.Now)
	if err != nil {
		t.Fatalf("RFCRecordReview 2: %v", err)
	}
	pub, err := RFCPublishRound(ctx, client, commonDir, "#50", PublishRoundOptions{
		Adjudication:  "adopted; saw file:///Users/secret/a.go",
		ReviseBody:    "body v2 clean",
		HasReviseBody: true,
	}, eff, time.Now)
	if err != nil {
		t.Fatalf("RFCPublishRound: %v", err)
	}
	if !pub.VersionBumped || pub.CurrentVersion != 2 || pub.Item.Title != "[RFC v2] design workitems" {
		t.Fatalf("expected bump to v2, got %+v", pub)
	}
	for _, leak := range []string{"/Users/secret", "/private/tmp/work", "ghp_1234567890abcdef", "file:///"} {
		if strings.Contains(pub.PublishedBody, leak) {
			t.Errorf("sanitized comment leaked %q:\n%s", leak, pub.PublishedBody)
		}
	}
	if !strings.Contains(pub.PublishedBody, "/api/v1/users") {
		t.Errorf("SanitizePublicText must preserve normal API path /api/v1/users")
	}

	// 4) Both reviewers approve v2
	_, err = RFCRecordReview(ctx, client, commonDir, "#50", RFCReviewRecord{Reviewer: "codex/helium", Verdict: "approve"}, nil, eff, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = RFCRecordReview(ctx, client, commonDir, "#50", RFCReviewRecord{Reviewer: "claude/carbon", Verdict: "approve"}, nil, eff, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	// Missing --owner-confirmed / --yolo blocked
	_, err = RFCFinalize(ctx, client, commonDir, "#50", false, false, eff)
	testutil.AssertErrCode(t, err, ErrWorkItemBlocked)

	// Remote body edited silently after blind review without version bump -> finalize blocked!
	edited := client.items["#50"]
	edited.Body = "body v2 stealth edit"
	client.items["#50"] = edited
	_, err = RFCFinalize(ctx, client, commonDir, "#50", true, false, eff)
	testutil.AssertErrCode(t, err, ErrWorkItemBlocked)
	if client.items["#50"].Title != "[RFC v2] design workitems" {
		t.Fatalf("remote title must remain [RFC v2] on rejected finalize")
	}

	// Paired recovery: restore reviewed body and finalize with --owner-confirmed -> [FINAL] + Backlog
	edited.Body = "body v2 clean"
	client.items["#50"] = edited
	finalItem, err := RFCFinalize(ctx, client, commonDir, "#50", true, false, eff)
	if err != nil {
		t.Fatalf("RFCFinalize recovery: %v", err)
	}
	if finalItem.Title != "[FINAL] design workitems" || finalItem.Status != forge.StatusBacklog {
		t.Fatalf("unexpected finalized item: %+v", finalItem)
	}
}

func TestTreeStartReadinessAndBugRegressionValidation(t *testing.T) {
	t.Parallel()
	items := []forge.WorkItem{
		{ID: "#1", Title: "[Jot] idea", State: "open", Kind: forge.KindJot, Status: forge.StatusBacklog, Degraded: true, SyncState: forge.SyncSynced, DependencyState: forge.DepClear},
		{ID: "#2", Title: "[RFC v2] wip", State: "open", Kind: forge.KindPRP, Status: forge.StatusInReview, SyncState: forge.SyncSynced, DependencyState: forge.DepClear},
		{ID: "#3", Title: "[FINAL] blocked", State: "open", Kind: forge.KindPRP, Status: forge.StatusBacklog, SyncState: forge.SyncSynced, DependencyState: forge.DepBlocked, BlockedBy: []forge.BlockerRef{{ID: "#9", State: "open"}}},
		{ID: "#4", Title: "[FINAL] unknown dep", State: "open", Kind: forge.KindPRP, Status: forge.StatusBacklog, SyncState: forge.SyncSynced, DependencyState: forge.DepUnknown},
		{ID: "#5", Title: "[FINAL] ready prp", State: "open", Kind: forge.KindPRP, Status: forge.StatusBacklog, RawStatus: "Todo", SyncState: forge.SyncSynced, DependencyState: forge.DepClear},
		{ID: "#6", Title: "[Bug] ready bug", State: "open", Kind: forge.KindBug, Status: forge.StatusBacklog, SyncState: forge.SyncSynced, DependencyState: forge.DepClear},
	}

	tree := BuildTree(items, map[string]string{"#5": "feat/5"}, forge.SyncSynced, "all", false, nil)
	if len(tree.ReadyIDs) != 1 || tree.ReadyIDs[0] != "#6" {
		t.Fatalf("expected only #6 ready, got ready=%v nodes=%+v", tree.ReadyIDs, tree.Nodes)
	}

	// Degraded [Jot] in Backlog is STILL blocked on start & fix!
	testutil.AssertErrCode(t, ValidateStartReadiness(items[0], StartCheckOptions{}), ErrWorkItemBlocked)
	// [RFC v2] blocked
	testutil.AssertErrCode(t, ValidateStartReadiness(items[1], StartCheckOptions{}), ErrWorkItemBlocked)
	// Open blocker blocked
	testutil.AssertErrCode(t, ValidateStartReadiness(items[2], StartCheckOptions{}), ErrWorkItemBlocked)
	// Unknown dep blocked
	testutil.AssertErrCode(t, ValidateStartReadiness(items[3], StartCheckOptions{}), ErrWorkItemBlocked)
	// Non-partial duplicate active delivery blocked; --partial allowed
	testutil.AssertErrCode(t, ValidateStartReadiness(items[4], StartCheckOptions{ActiveBranch: "feat/5"}), ErrWorkItemBlocked)
	if err := ValidateStartReadiness(items[4], StartCheckOptions{Partial: true, ActiveBranch: "feat/5"}); err != nil {
		t.Fatalf("partial start should pass: %v", err)
	}
	// fix rejects [FINAL] PRP, accepts [Bug]
	testutil.AssertErrCode(t, ValidateStartReadiness(items[4], StartCheckOptions{RequireBug: true}), ErrWorkItemBlocked)
	if err := ValidateStartReadiness(items[5], StartCheckOptions{RequireBug: true}); err != nil {
		t.Fatalf("fix on ready [Bug] failed: %v", err)
	}

	// Bug regression specs & pure read-only check
	w, err := ValidateBugRegression(nil, nil)
	if err != nil || len(w) != 1 || w[0] != "no_regression_test_declared" {
		t.Fatalf("empty regression specs = (%v, %v), want warning no_regression_test_declared", w, err)
	}
	specs, err := ParseBugRegressionSpecs("Repro\n- Regression: core:TestBug/case_100\n", []string{"api:TestAPI"})
	if err != nil || len(specs) != 2 {
		t.Fatalf("ParseBugRegressionSpecs = (%+v, %v)", specs, err)
	}
	// Skipped / missing / not_recorded blocked
	_, err = ValidateBugRegression(specs, map[string]map[string]string{
		"api":  {"TestAPI": "passed"},
		"core": {"TestBug/case_100": "skipped"},
	})
	testutil.AssertErrCode(t, err, ErrWorkItemBlocked)
	// Both passed -> nil error, 0 warnings
	w, err = ValidateBugRegression(specs, map[string]map[string]string{
		"api":  {"TestAPI": "passed"},
		"core": {"TestBug/case_100": "passed"},
	})
	if err != nil || len(w) != 0 {
		t.Fatalf("expected clean pass, got (%v, %v)", w, err)
	}

	// Partial auto-close check & unique ref recovery
	mc := newMemClient()
	testutil.AssertErrCode(t, ValidatePartialTitleBody(mc, "#42", "Closes #42", ""), ErrWorkItemBlocked)
	testutil.AssertErrCode(t, ValidatePartialTitleBody(mc, "#42", "safe", "Fixes #42"), ErrWorkItemBlocked)
	if err := ValidatePartialTitleBody(mc, "#42", "feat: part 1", "Ref #42"); err != nil {
		t.Fatalf("Ref #42 should pass partial check: %v", err)
	}
	id, ok, _ := RecoverUniqueItemRef(mc, "Part 1", "Ref #42")
	if !ok || id != "#42" {
		t.Fatalf("expected unique #42, got (%q, %v)", id, ok)
	}
	_, ok, cands := RecoverUniqueItemRef(mc, "Ref #42", "Also #43")
	if ok || len(cands) != 2 {
		t.Fatalf("multi-ref must not guess, got ok=%v cands=%v", ok, cands)
	}

	// DeliveryBinding round-trip & ListActiveDeliveries
	cDir := t.TempDir()
	bIn := DeliveryBinding{
		ItemID: "#42", Kind: forge.KindBug, Title: "[Bug] demo", Partial: true,
		RegressionSpecs: []RegressionSpec{{Module: "app", Test: "TestBug"}},
	}
	if err := WriteDeliveryBinding(cDir, "fix-42", bIn); err != nil {
		t.Fatalf("WriteDeliveryBinding: %v", err)
	}
	bOut, exists, err := ReadDeliveryBinding(cDir, "fix-42")
	if err != nil || !exists || bOut.ItemID != "#42" || !bOut.Partial || len(bOut.RegressionSpecs) != 1 {
		t.Fatalf("ReadDeliveryBinding = (%+v, %v, %v)", bOut, exists, err)
	}
	active := ListActiveDeliveries(cDir)
	if active["#42"] != "fix-42" {
		t.Fatalf("ListActiveDeliveries = %+v, want #42->fix-42", active)
	}

	// SuggestBranchName
	if got := SuggestBranchName("fix", forge.WorkItem{ID: "#42", Title: "[Bug] Export Button Clipped!"}); got != "fix/42-export-button-clipped" {
		t.Fatalf("SuggestBranchName = %q", got)
	}

	// SanitizePublicText extra patterns (Windows home, AWS key, private key, localPrefixes)
	san := SanitizePublicText(
		`path C:\Users\alice\repo and /my/custom/root/a.go and AKIA1234567890ABCDEF and github_pat_1234567890_abc and -----BEGIN RSA PRIVATE KEY-----secret-----END RSA PRIVATE KEY-----`,
		[]string{"/my/custom/root"},
	)
	for _, leak := range []string{`C:\Users\alice`, "/my/custom/root", "AKIA1234567890ABCDEF", "github_pat_1234567890_abc", "RSA PRIVATE KEY"} {
		if strings.Contains(san, leak) {
			t.Errorf("SanitizePublicText leaked %q in %q", leak, san)
		}
	}
}

func TestWorkItemEdgeBranchesAndErrorPaths(t *testing.T) {
	ctx := context.Background()
	cfgHome := t.TempDir()
	t.Setenv("MDF_CONFIG_HOME", cfgHome)

	// FormatTitle error branches
	for _, tc := range []struct {
		k PrefixKind
		v int
		b string
	}{
		{PrefixJot, 0, "  "},
		{PrefixBug, 0, "[FINAL] dup"},
		{PrefixRFC, 0, "zero ver"},
		{PrefixInvalid, 0, "bad kind"},
	} {
		_, err := FormatTitle(tc.k, tc.v, tc.b)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}

	// ReadDeliveryBinding / WriteDeliveryBinding / ListActiveDeliveries edge cases
	if _, ok, err := ReadDeliveryBinding("", ""); err != nil || ok {
		t.Fatalf("empty ReadDeliveryBinding = (%v, %v)", ok, err)
	}
	testutil.AssertErrCode(t, WriteDeliveryBinding("", "", DeliveryBinding{}), errcode.ErrInvalidUsage)
	cDir := t.TempDir()
	delDir := cDir + "/mdf/deliveries"
	_ = os.MkdirAll(delDir+"/subdir", 0o755)
	_ = os.WriteFile(delDir+"/note.txt", []byte("skip"), 0o644)
	_ = os.WriteFile(delDir+"/corrupt.json", []byte("{bad"), 0o644)
	_ = os.WriteFile(delDir+"/wt-only.json", []byte(`{"worktree":{"branch":"feat/99","issue_ref":"#99"}}`), 0o644)
	act := ListActiveDeliveries(cDir)
	if act["#99"] != "feat/99" || len(act) != 1 {
		t.Fatalf("ListActiveDeliveries = %+v", act)
	}
	if len(ListActiveDeliveries("")) != 0 {
		t.Fatalf("empty commonDir should return empty active map")
	}

	// Nil client guards
	if err := ValidatePartialTitleBody(nil, "#1", "Closes #1", ""); err != nil {
		t.Fatalf("nil client partial check: %v", err)
	}
	if _, ok, _ := RecoverUniqueItemRef(nil, "Ref #1"); ok {
		t.Fatalf("nil client RecoverUniqueItemRef should return false")
	}

	// Cache & local jots edge cases
	if cf, ok, err := ReadCache(""); err != nil || ok || cf.SyncState != forge.SyncUnsynced {
		t.Fatalf("ReadCache('') = (%+v, %v, %v)", cf, ok, err)
	}
	_ = os.MkdirAll(cDir+"/mdf", 0o755)
	_ = os.WriteFile(CachePath(cDir), []byte("{corrupt"), 0o644)
	if cf, ok, err := ReadCache(cDir); err != nil || ok || cf.SyncState != forge.SyncUnsynced {
		t.Fatalf("ReadCache(corrupt) = (%+v, %v, %v)", cf, ok, err)
	}
	testutil.AssertErrCode(t, WriteCache("", CacheFile{}), errcode.ErrInvalidUsage)
	_, err := RefreshCache(ctx, cDir, "acme-test/synth", nil, nil)
	testutil.AssertErrCode(t, err, errcode.ErrForgeUnavailable)

	// RepoID fallback & local jots multi-line append/list
	rid := RepoID("", cDir)
	if !strings.HasPrefix(rid, "local-") {
		t.Fatalf("expected local-<hash> RepoID, got %q", rid)
	}
	if _, entries, err := ListLocalJots(rid); err != nil || len(entries) != 0 {
		t.Fatalf("ListLocalJots missing = (%+v, %v)", entries, err)
	}
	_, _, err = AppendLocalJot(rid, "  ", "", time.Now())
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, _, err = AppendLocalJot(rid, "first", "line1\nline2", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = AppendLocalJot(rid, "second", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	_, entries, err := ListLocalJots(rid)
	if err != nil || len(entries) != 2 || entries[0].Body != "line1\nline2" || entries[1].Title != "second" {
		t.Fatalf("ListLocalJots = (%+v, %v)", entries, err)
	}

	// CreateJot & PromoteJot edge paths
	dj, err := CreateJot(ctx, nil, "[Jot] dry idea", "b", true)
	if err != nil || dj.Title != "[Jot] dry idea" {
		t.Fatalf("CreateJot dryRun: (%+v, %v)", dj, err)
	}
	_, err = CreateJot(ctx, nil, "live", "", false)
	testutil.AssertErrCode(t, err, errcode.ErrForgeUnavailable)

	mc := newMemClient()
	mc.items["#20"] = forge.WorkItem{ID: "#20", Title: "[Jot] idea", State: "open", Status: forge.StatusDraft, SyncState: forge.SyncSynced}
	mc.items["#21"] = forge.WorkItem{ID: "#21", Title: "[Bug] already bug", State: "open", Kind: forge.KindBug, IssueType: "Bug", Status: forge.StatusBacklog, SyncState: forge.SyncSynced}
	mc.items["#22"] = forge.WorkItem{ID: "#22", Title: "no prefix", State: "open", SyncState: forge.SyncSynced}
	_, err = PromoteJot(ctx, mc, "#20", PromoteOptions{To: "invalid"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = PromoteJot(ctx, mc, "#20", PromoteOptions{To: "bug", OpenReview: true})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = PromoteJot(ctx, nil, "#20", PromoteOptions{To: "bug"})
	testutil.AssertErrCode(t, err, errcode.ErrForgeUnavailable)
	_, err = PromoteJot(ctx, mc, "#22", PromoteOptions{To: "bug"})
	testutil.AssertErrCode(t, err, ErrWorkItemBlocked)
	_, err = PromoteJot(ctx, mc, "#21", PromoteOptions{To: "prp"})
	testutil.AssertErrCode(t, err, ErrWorkItemBlocked)
	// DryRun & idempotent no-op on already-converged bug
	prev, err := PromoteJot(ctx, mc, "#20", PromoteOptions{To: "prp", Title: "renamed", Body: "new body", HasBody: true, DryRun: true})
	if err != nil || prev.Title != "[RFC v1] renamed" || prev.Body != "new body" {
		t.Fatalf("PromoteJot dryRun: (%+v, %v)", prev, err)
	}
	same, err := PromoteJot(ctx, mc, "#21", PromoteOptions{To: "bug"})
	if err != nil || same.ID != "#21" || mc.updateCalls != 0 {
		t.Fatalf("idempotent PromoteJot should not update: (%+v, %v, calls=%d)", same, err, mc.updateCalls)
	}

	// RFC edge paths: explicit --reviewers, duplicate user stage prefs, rebuild missing staging, --yolo finalize
	exp, err := ResolveExpectedReviewers([]string{"a", "b", "a"}, config.UserConfig{}, config.ReviewPolicy{MinReviewers: 2})
	if err != nil || len(exp) != 2 {
		t.Fatalf("ResolveExpectedReviewers explicit: (%v, %v)", exp, err)
	}
	_, err = ResolveExpectedReviewers([]string{"a", "  "}, config.UserConfig{}, config.ReviewPolicy{})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	dupExp, err := ResolveExpectedReviewers(nil, config.UserConfig{Stages: map[string][]config.AgentPref{
		"rfc_review": {{Harness: "codex", Model: "h"}, {Harness: "codex", Model: "h"}},
	}}, config.ReviewPolicy{MinReviewers: 2})
	if err != nil || len(dupExp) != 2 || dupExp[1] != "codex/h#2" {
		t.Fatalf("duplicate user stage ids: (%v, %v)", dupExp, err)
	}
	_, err = ResolveExpectedReviewers([]string{"only-one"}, config.UserConfig{}, config.ReviewPolicy{MinReviewers: 2})
	testutil.AssertErrCode(t, err, ErrWorkItemBlocked)

	mc.items["#60"] = forge.WorkItem{ID: "#60", Title: "[RFC v1] yolo", Body: "v1", State: "open", Status: forge.StatusInReview, SyncState: forge.SyncSynced}
	_, st60, hint60, err := RFCInspect(ctx, mc, cDir, "#60", []string{"rev1"}, config.EffectiveConfig{}, nil)
	if err != nil || st60.Version != 1 || hint60 == nil || hint60.Role != "rfc_review" {
		t.Fatalf("RFCInspect: (%+v, %+v, %v)", st60, hint60, err)
	}
	// Unknown reviewer & bad verdict
	_, err = RFCRecordReview(ctx, mc, cDir, "#60", RFCReviewRecord{Reviewer: "stranger", Verdict: "approve"}, []string{"rev1"}, config.EffectiveConfig{}, nil)
	testutil.AssertErrCode(t, err, ErrWorkItemBlocked)
	_, err = RFCRecordReview(ctx, mc, cDir, "#60", RFCReviewRecord{Reviewer: "rev1", Verdict: "meh"}, []string{"rev1"}, config.EffectiveConfig{}, nil)
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	// Missing staging on publish / finalize
	_, err = RFCPublishRound(ctx, mc, cDir, "#60", PublishRoundOptions{}, config.EffectiveConfig{}, nil)
	testutil.AssertErrCode(t, err, ErrWorkItemBlocked)
	_, err = RFCFinalize(ctx, mc, cDir, "#60", false, true, config.EffectiveConfig{})
	testutil.AssertErrCode(t, err, ErrWorkItemBlocked)
	// Approve + publish (no bump) + finalize via explicit --yolo
	_, err = RFCRecordReview(ctx, mc, cDir, "#60", RFCReviewRecord{Reviewer: "rev1", Verdict: "approve", Summary: "ok"}, []string{"rev1"}, config.EffectiveConfig{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pub60, err := RFCPublishRound(ctx, mc, cDir, "#60", PublishRoundOptions{}, config.EffectiveConfig{}, nil)
	if err != nil || !pub60.AllApproved || pub60.VersionBumped {
		t.Fatalf("RFCPublishRound all-approved: (%+v, %v)", pub60, err)
	}
	fin60, err := RFCFinalize(ctx, mc, cDir, "#60", false, true, config.EffectiveConfig{})
	if err != nil || fin60.Title != "[FINAL] yolo" {
		t.Fatalf("RFCFinalize --yolo: (%+v, %v)", fin60, err)
	}

	// BuildTree filters, ValidateStartReadiness extra branches, ParseSingleRegressionSpec & SuggestBranchName
	tr := BuildTree([]forge.WorkItem{
		{ID: "#70", Title: "[Bug] closed", State: "closed", SyncState: forge.SyncSynced, DependencyState: forge.DepClear},
		{ID: "#71", Title: "no prefix", State: "open", SyncState: forge.SyncSynced, DependencyState: forge.DepClear},
		{ID: "#72", Title: "[Bug] running", State: "open", Status: forge.StatusInProgress, SyncState: forge.SyncSynced, DependencyState: forge.DepClear},
	}, nil, forge.SyncUnsynced, "bug", true, nil)
	if len(tr.Nodes) != 2 || len(tr.ReadyIDs) != 0 {
		t.Fatalf("filtered tree = %+v", tr)
	}
	testutil.AssertErrCode(t, ValidateStartReadiness(forge.WorkItem{ID: "#70", Title: "[Bug] c", State: "closed", SyncState: forge.SyncSynced, DependencyState: forge.DepClear}, StartCheckOptions{}), ErrWorkItemBlocked)
	testutil.AssertErrCode(t, ValidateStartReadiness(forge.WorkItem{ID: "#71", Title: "plain", State: "open", SyncState: forge.SyncSynced, DependencyState: forge.DepClear}, StartCheckOptions{}), ErrWorkItemBlocked)
	testutil.AssertErrCode(t, ValidateStartReadiness(forge.WorkItem{ID: "#72", Title: "[Bug] r", State: "open", Status: forge.StatusInProgress, SyncState: forge.SyncSynced, DependencyState: forge.DepClear}, StartCheckOptions{}), ErrWorkItemBlocked)
	if err := ValidateStartReadiness(forge.WorkItem{ID: "#73", Title: "[FINAL] deg", State: "open", Degraded: true, SyncState: forge.SyncSynced, DependencyState: forge.DepClear}, StartCheckOptions{}); err != nil {
		t.Fatalf("degraded [FINAL] should pass: %v", err)
	}
	for _, bad := range []string{"", "nocolon", ":test", "mod:", "mod x:test"} {
		_, err := ParseSingleRegressionSpec(bad)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}
	if RequiredTestsMap(nil) != nil || len(RequiredTestsMap([]RegressionSpec{{Module: "a", Test: "T"}})["a"]) != 1 {
		t.Fatalf("RequiredTestsMap mismatch")
	}
	if got := SuggestBranchName("feat", forge.WorkItem{ID: "#7", Title: "[FINAL] !!!"}); got != "feat/7" {
		t.Fatalf("SuggestBranchName empty slug = %q", got)
	}
}

func TestEvaluateDependenciesProvenanceOnlyAndProseIgnored(t *testing.T) {
	t.Parallel()
	const provBase = "<!-- mdf-v3-import: repo_id=synth source_kind=prp source_id=prp-0002 source_path=docs/proposals/prp-0002.md"

	items := []forge.WorkItem{
		// Ordinary user prose with checkbox text MUST NOT be parsed as a dependency gate!
		{
			ID: "#1", Title: "[FINAL] user prose", State: "open", Kind: forge.KindPRP, Status: forge.StatusBacklog,
			Body:            "# Desc\n\n- [ ] Unverified dependency: #99\nBlocked by #88\n\n" + provBase + " -->",
			SyncState:       forge.SyncSynced,
			DependencyState: forge.DepClear,
		},
		// Provenance unverified_deps marker blocks both tree and start.
		{
			ID: "#2", Title: "[FINAL] unverified", State: "open", Kind: forge.KindPRP, Status: forge.StatusBacklog,
			Body:            "# Desc\n\n" + provBase + " unverified_deps=prp-9999:not_found,#10:pending -->",
			SyncState:       forge.SyncSynced,
			DependencyState: forge.DepClear,
		},
		// Native BlockedBy (closed) overrides matching provenance token -> ready!
		{
			ID: "#3", Title: "[FINAL] native closed", State: "open", Kind: forge.KindPRP, Status: forge.StatusBacklog,
			Body:            "# Desc\n\n" + provBase + " unverified_deps=#10:pending -->",
			BlockedBy:       []forge.BlockerRef{{ID: "#10", State: "closed"}},
			SyncState:       forge.SyncSynced,
			DependencyState: forge.DepClear,
		},
		// Unsupported platform item WITHOUT unverified_deps stays ready!
		{
			ID: "#4", Title: "[FINAL] unsup clean", State: "open", Kind: forge.KindPRP, Status: forge.StatusBacklog,
			SyncState:       forge.SyncSynced,
			DependencyState: forge.DepUnsupported,
		},
	}

	tree := BuildTree(items, nil, forge.SyncSynced, "all", false, nil)
	if strings.Join(tree.ReadyIDs, ",") != "#1,#3,#4" {
		t.Fatalf("expected ready=#1,#3,#4, got %v (nodes=%+v)", tree.ReadyIDs, tree.Nodes)
	}
	var n2 TreeNode
	for _, n := range tree.Nodes {
		if n.ID == "#2" {
			n2 = n
		}
	}
	if n2.Ready || n2.DependencyState != forge.DepUnknown || strings.Join(n2.UnverifiedDependencies, ",") != "prp-9999:not_found,#10:pending" {
		t.Fatalf("unexpected node #2: %+v", n2)
	}

	if err := ValidateStartReadiness(items[0], StartCheckOptions{}); err != nil {
		t.Fatalf("user prose checkbox must not block start: %v", err)
	}
	err2 := ValidateStartReadiness(items[1], StartCheckOptions{})
	testutil.AssertErrCode(t, err2, ErrWorkItemBlocked)
	if !strings.Contains(err2.Error(), "prp-9999:not_found") {
		t.Fatalf("blocked error should list unverified dep, got: %v", err2)
	}
	if err := ValidateStartReadiness(items[2], StartCheckOptions{}); err != nil {
		t.Fatalf("native closed blocker should override provenance token: %v", err)
	}
	if err := ValidateStartReadiness(items[3], StartCheckOptions{}); err != nil {
		t.Fatalf("DepUnsupported without unverified_deps should pass: %v", err)
	}

	// Clearing unverified_deps in provenance immediately restores ready=true.
	cleared := items[1]
	cleared.Body = "# Desc\n\n" + provBase + " -->"
	if err := ValidateStartReadiness(cleared, StartCheckOptions{}); err != nil {
		t.Fatalf("clearing unverified_deps should unblock start: %v", err)
	}
	trCleared := BuildTree([]forge.WorkItem{cleared}, nil, forge.SyncSynced, "all", false, nil)
	if len(trCleared.ReadyIDs) != 1 || trCleared.ReadyIDs[0] != "#2" {
		t.Fatalf("clearing unverified_deps should mark #2 ready: %+v", trCleared)
	}

	// Trailing spaces/inline note after complete 4-key provenance marker are preserved cleanly;
	// incomplete marker fragments without all 4 identity keys are ignored.
	inlineBody := "Desc\r\n" + provBase + " unverified_deps=#1:pending -->  inline note\r\nfooter"
	p, ok := ParseImportProvenance(inlineBody)
	if !ok || p.SourceID != "prp-0002" || strings.Join(p.UnverifiedDeps, ",") != "#1:pending" {
		t.Fatalf("ParseImportProvenance failed on inline note: (%+v, %v)", p, ok)
	}
	patched, changed := ReplaceProvenanceUnverifiedDeps(inlineBody, nil)
	if !changed || patched != "Desc\r\n"+provBase+" -->  inline note\r\nfooter" {
		t.Fatalf("ReplaceProvenanceUnverifiedDeps altered bytes outside comment: changed=%v got=%q", changed, patched)
	}
	fakeMarker := forge.WorkItem{
		ID: "#9", Title: "[FINAL] example", State: "open", Kind: forge.KindPRP, Status: forge.StatusBacklog,
		Body:            "Docs example:\n```md\n<!-- mdf-v3-import: unverified_deps=#9:pending -->\n```\n",
		SyncState:       forge.SyncSynced,
		DependencyState: forge.DepClear,
	}
	if err := ValidateStartReadiness(fakeMarker, StartCheckOptions{}); err != nil {
		t.Fatalf("incomplete provenance fragment must not gate readiness: %v", err)
	}

	// Cross-repo closed #1 must NOT satisfy local #1:pending; cross-repo open blocker still blocks.
	crossClosed := forge.WorkItem{
		ID: "#10", Title: "[FINAL] cross closed", State: "open", Kind: forge.KindPRP, Status: forge.StatusBacklog,
		Body:            provBase + " unverified_deps=#1:pending -->",
		BlockedBy:       []forge.BlockerRef{{ID: "other/repo#1", Repo: "other/repo", Number: 1, State: "closed"}},
		SyncState:       forge.SyncSynced,
		DependencyState: forge.DepClear,
	}
	testutil.AssertErrCode(t, ValidateStartReadiness(crossClosed, StartCheckOptions{}), ErrWorkItemBlocked)
	crossOpen := forge.WorkItem{
		ID: "#11", Title: "[FINAL] cross open", State: "open", Kind: forge.KindPRP, Status: forge.StatusBacklog,
		BlockedBy:       []forge.BlockerRef{{ID: "other/repo#1", Repo: "other/repo", Number: 1, State: "open"}},
		SyncState:       forge.SyncSynced,
		DependencyState: forge.DepBlocked,
	}
	testutil.AssertErrCode(t, ValidateStartReadiness(crossOpen, StartCheckOptions{}), ErrWorkItemBlocked)
}

func TestRegressionSpecCodecAndLegacy_177(t *testing.T) {
	t.Parallel()

	// Legacy valid lists must continue parsing cleanly.
	for _, tc := range []struct {
		name string
		body string
		want []RegressionSpec
	}{
		{
			name: "comma_list",
			body: "Regression: core:TestA, api:TestB\n",
			want: []RegressionSpec{{Module: "api", Test: "TestB"}, {Module: "core", Test: "TestA"}},
		},
		{
			name: "semicolon_list",
			body: "Regression: core:TestA; api:TestB\n",
			want: []RegressionSpec{{Module: "api", Test: "TestB"}, {Module: "core", Test: "TestA"}},
		},
		{
			name: "backtick_list",
			body: "- Regression: `core:TestA`, `api:TestB`\n",
			want: []RegressionSpec{{Module: "api", Test: "TestB"}, {Module: "core", Test: "TestA"}},
		},
		{
			name: "single_quoted_with_comma_and_space",
			body: "Regression: 'app:test_x[1, 2]'\n",
			want: []RegressionSpec{{Module: "app", Test: "test_x[1, 2]"}},
		},
		{
			name: "double_quoted_escaped_quotes_and_separators",
			body: "Regression: \"app:test_q[\\\"a\\\", 'b']\", \"api:pkg/api/api_test.go::Test With Space\"\n",
			want: []RegressionSpec{
				{Module: "api", Test: "pkg/api/api_test.go::Test With Space"},
				{Module: "app", Test: `test_q["a", 'b']`},
			},
		},
		{
			name: "empty_regression_line_ignored",
			body: "Regression:   \n",
			want: nil,
		},
		{
			name: "fenced_code_block_ignored",
			body: "```md\nRegression: app:test_x[1, 2]\n```\nRegression: core:TestReal\n",
			want: []RegressionSpec{{Module: "core", Test: "TestReal"}},
		},
		{
			name: "simple_bracket_without_separators",
			body: "Regression: app:tests/a/test_x.py::test_foo[bar]\n",
			want: []RegressionSpec{{Module: "app", Test: "tests/a/test_x.py::test_foo[bar]"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseBugRegressionSpecs(tc.body, nil)
			if err != nil {
				t.Fatalf("ParseBugRegressionSpecs(%q) unexpected err: %v", tc.body, err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("got[%d]=%+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}

	// Ambiguous/truncated historical lines must fail with ErrWorkItemBlocked and quote the original line.
	for _, badLine := range []string{
		"Regression: app:test_x[1, 2]",
		"Regression: app:test_x[1,2]",
		"Regression: api:Test With Space",
		`Regression: "app:broken`,
		`Regression: app:test_q["a"]`,
		`Regression: app:test_a[1:2, 3:4]`,
		`Regression: app:test_a]b[`,
		`Regression: app:tests/a/test_ip.py::test_ip[[]`,
		`Regression: "core:TestA"trailing`,
		`Regression: 'core:TestA'trailing`,
	} {
		t.Run("reject_"+badLine, func(t *testing.T) {
			_, err := ParseBugRegressionSpecs(badLine+"\n", nil)
			testutil.AssertErrCode(t, err, ErrWorkItemBlocked)
			if err != nil && !strings.Contains(err.Error(), badLine) {
				t.Fatalf("expected error to quote original line %q, got %q", badLine, err.Error())
			}
		})
	}

	// Reversible FormatRegressionSpec round-trip (simple stays bare; special gets double-quoted).
	if got := FormatRegressionSpec(RegressionSpec{Module: "core", Test: "TestActiveA"}); got != "core:TestActiveA" {
		t.Fatalf("simple spec should stay bare, got %q", got)
	}
	if got := FormatRegressionSpec(RegressionSpec{Module: "app", Test: "pkg/a/a_test.go::TestDup"}); got != "app:pkg/a/a_test.go::TestDup" {
		t.Fatalf("file-qualified simple spec should stay bare, got %q", got)
	}
	roundTripCases := []RegressionSpec{
		{Module: "core", Test: "TestActiveA"},
		{Module: "app", Test: "pkg/a/a_test.go::TestDup"},
		{Module: "app", Test: "test_x[1, 2]"},
		{Module: "app", Test: `test_q["a", 'b']`},
		{Module: "app", Test: "test_semi[a;b]"},
		{Module: "api", Test: "pkg/api/api_test.go::Test With Space"},
		{Module: "app", Test: `pkg/a/a_test.go::TestOuter/case::id`},
		{Module: "app", Test: `test_bs\x`},
		{Module: "app", Test: `tests/a/test_ip.py::test_ip[[]`},
		{Module: "app", Test: `tests/a/test_ip.py::test_ip[::1, "a", 'b';c]`},
	}
	for _, sp := range roundTripCases {
		encoded := FormatRegressionSpec(sp)
		decoded, err := ParseBugRegressionSpecs("Regression: "+encoded+"\n", nil)
		if err != nil || len(decoded) != 1 || decoded[0] != sp {
			t.Fatalf("round-trip failed for %+v (encoded=%q): decoded=%+v err=%v", sp, encoded, decoded, err)
		}
		cliDecoded, err := ParseSingleRegressionSpec(encoded)
		if err != nil || cliDecoded != sp {
			t.Fatalf("CLI round-trip failed for %+v (encoded=%q): decoded=%+v err=%v", sp, encoded, cliDecoded, err)
		}
	}

	// CLI --require-test accepts raw shell-unquoted specs and double-quoted escaped specs.
	cliGot, err := ParseBugRegressionSpecs("", []string{
		`app:test_x[1, 2]`,
		`app:test_q["a", 'b']`,
		`"api:pkg/api/api_test.go::Test With Space"`,
		`"app:test_semi[a;b]"`,
	})
	if err != nil || len(cliGot) != 4 {
		t.Fatalf("CLI ParseBugRegressionSpecs = (%+v, %v)", cliGot, err)
	}
	// Invalid quoted CLI spec fails with ErrInvalidUsage.
	_, err = ParseSingleRegressionSpec(`"app:broken`)
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

	// ValidateBugRegression lists all unmet specs, explains unconfirmed, and quotes recovery args safely.
	unmet := []RegressionSpec{
		{Module: "app", Test: "pkg/a/a_test.go::TestDup"},
		{Module: "app", Test: `test_q["a", 'b']`},
	}
	_, err = ValidateBugRegression(unmet, map[string]map[string]string{
		"app": {"pkg/a/a_test.go::TestDup": "unconfirmed", `test_q["a", 'b']`: "missing"},
	})
	testutil.AssertErrCode(t, err, ErrWorkItemBlocked)
	for _, want := range []string{
		"app:pkg/a/a_test.go::TestDup (unconfirmed)",
		FormatRegressionSpec(unmet[1]) + " (missing)",
		"lacked file/package metadata",
		"mdf verify --no-cache --require-test app:pkg/a/a_test.go::TestDup --require-test 'app:test_q[\"a\", '\\''b'\\'']'",
	} {
		if err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("ValidateBugRegression error missing %q:\n%s", want, err.Error())
		}
	}
	if fixCmd := FormatFixRecoveryCommand("#88", "acme/repo"); fixCmd != "mdf fix '#88' --repo acme/repo" {
		t.Fatalf("FormatFixRecoveryCommand = %q", fixCmd)
	}

	// Finding 6: error summary lists only unmet tests, while recovery command carries ALL required specs.
	twoSpecs := []RegressionSpec{{Module: "app", Test: "one"}, {Module: "app", Test: "two"}}
	_, err = ValidateBugRegression(twoSpecs, map[string]map[string]string{
		"app": {"one": "passed"},
	})
	testutil.AssertErrCode(t, err, ErrWorkItemBlocked)
	if err != nil {
		if strings.Contains(err.Error(), "app:one (") {
			t.Errorf("error summary must only list unmet test, got %q", err.Error())
		}
		if !strings.Contains(err.Error(), "app:two (not_recorded)") {
			t.Errorf("error summary must list app:two (not_recorded), got %q", err.Error())
		}
		wantCmd := "mdf verify --no-cache --require-test app:one --require-test app:two"
		if !strings.Contains(err.Error(), wantCmd) {
			t.Errorf("recovery command must carry all specs %q, got %q", wantCmd, err.Error())
		}
	}
}
