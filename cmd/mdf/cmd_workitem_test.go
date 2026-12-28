package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/pr"
	"github.com/no7mks/mdf/internal/testutil"
	"github.com/no7mks/mdf/internal/workitem"
)

// inMemForgeClient implements both forge.PRClient and forge.WorkItemClient in memory
// so CLI tests exercise full cmd/mdf code paths in-process with zero gh/python subprocess overhead.
type inMemForgeClient struct {
	mu                  sync.Mutex
	issues              map[string]forge.WorkItem
	prs                 []forge.PullRequest
	comments            []string
	counts              map[string]int
	nextIssue           int
	nextPR              int
	headSHA             string
	truncateBlockedBy   bool
	truncatePRs         bool
	viewerCanCloseFalse bool
	getSyncIncomplete   bool
}

func newInMemForgeClient(issues map[string]forge.WorkItem) *inMemForgeClient {
	cp := make(map[string]forge.WorkItem, len(issues))
	for k, v := range issues {
		if v.SyncState == "" {
			v.SyncState = forge.SyncSynced
		}
		if v.DependencyState == "" {
			v.DependencyState = forge.DepClear
			for _, b := range v.BlockedBy {
				if b.State != "closed" {
					v.DependencyState = forge.DepBlocked
					break
				}
			}
		}
		if v.Capabilities == (forge.WorkItemCapabilities{}) {
			v.Capabilities = forge.WorkItemCapabilities{
				HasPlanningStatuses: true, HasIssueTypes: true, HasDependencies: true,
				CanCreate: true, CanUpdate: true, CanSetStatus: true, CanSetType: true, CanClose: true,
			}
		}
		cp[k] = v
	}
	return &inMemForgeClient{
		issues:    cp,
		counts:    make(map[string]int),
		nextIssue: 100,
		nextPR:    500,
		headSHA:   strings.Repeat("0", 40),
	}
}

func (m *inMemForgeClient) GetWorkItem(_ context.Context, id string) (forge.WorkItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counts["getWorkItem"]++
	it, ok := m.issues[id]
	if !ok {
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeNotFound, "issue not found: "+id)
	}
	if m.truncateBlockedBy {
		it.SyncState = forge.SyncPaginationIncomplete
		it.DependencyState = forge.DepUnknown
		return it, errcode.New(errcode.ErrForgeResponse, "truncated blockedBy")
	}
	if m.getSyncIncomplete {
		it.SyncState = forge.SyncPaginationIncomplete
		it.DependencyState = forge.DepUnknown
		return it, nil
	}
	if m.viewerCanCloseFalse {
		it.Capabilities.CanClose = false
	}
	return it, nil
}

func (m *inMemForgeClient) ListWorkItems(_ context.Context, opts forge.ListWorkItemsOptions) (forge.ListWorkItemsResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var items []forge.WorkItem
	for _, it := range m.issues {
		if opts.State == "" || opts.State == "open" {
			if it.State != "open" {
				continue
			}
		}
		items = append(items, it)
	}
	return forge.ListWorkItemsResult{Items: items, SyncState: forge.SyncSynced}, nil
}

func (m *inMemForgeClient) CreateWorkItem(_ context.Context, in forge.CreateWorkItemInput) (forge.WorkItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counts["createIssue"]++
	num := m.nextIssue
	m.nextIssue++
	id := fmt.Sprintf("#%d", num)
	it := forge.WorkItem{
		ID: id, Number: num, Title: in.Title, Body: in.Body,
		State: "open", Kind: in.Kind, Status: in.Status,
		SyncState: forge.SyncSynced, DependencyState: forge.DepClear,
		Capabilities: forge.WorkItemCapabilities{
			HasPlanningStatuses: true, HasIssueTypes: true, HasDependencies: true,
			CanCreate: true, CanUpdate: true, CanSetStatus: true, CanSetType: true, CanClose: true,
		},
	}
	m.issues[id] = it
	return it, nil
}

func (m *inMemForgeClient) UpdateWorkItem(_ context.Context, id string, in forge.UpdateWorkItemInput) (forge.WorkItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counts["updateIssue"]++
	it, ok := m.issues[id]
	if !ok {
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeNotFound, "issue not found: "+id)
	}
	if in.Title != nil {
		it.Title = *in.Title
	}
	if in.Body != nil {
		it.Body = *in.Body
	}
	if in.Kind != nil {
		it.Kind = *in.Kind
		switch *in.Kind {
		case forge.KindPRP:
			it.IssueType = "Feature"
		case forge.KindBug:
			it.IssueType = "Bug"
		}
	}
	if in.Status != nil {
		it.Status = *in.Status
	}
	m.issues[id] = it
	return it, nil
}

func (m *inMemForgeClient) CloseWorkItem(_ context.Context, id string, in forge.CloseWorkItemInput) (forge.WorkItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counts["closeIssue"]++
	it, ok := m.issues[id]
	if !ok {
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeNotFound, "issue not found: "+id)
	}
	it.State = "closed"
	st := in.Status
	if st == "" {
		st = forge.StatusDone
	}
	it.Status = st
	m.issues[id] = it
	return it, nil
}

func (m *inMemForgeClient) AddWorkItemComment(_ context.Context, _ string, body string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counts["addComment"]++
	m.comments = append(m.comments, body)
	return nil
}

func (m *inMemForgeClient) ListOpenPRsReferencing(_ context.Context, itemID string, excludePR int) (forge.ReferencingPRsResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var nums []int
	for _, p := range m.prs {
		if p.State != "open" || p.Number == excludePR {
			continue
		}
		for _, ref := range m.ExtractReferencedWorkItems(p.Title + "\n" + p.Body) {
			if ref == itemID {
				nums = append(nums, p.Number)
				break
			}
		}
	}
	sort.Ints(nums)
	if m.truncatePRs {
		return forge.ReferencingPRsResult{PRNumbers: nums, SyncState: forge.SyncPaginationIncomplete}, errcode.New(errcode.ErrForgeResponse, "truncated PR list")
	}
	return forge.ReferencingPRsResult{PRNumbers: nums, SyncState: forge.SyncSynced}, nil
}

var (
	inMemAutoCloseRe = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\b\s*:?\s*#([1-9][0-9]*)\b`)
	inMemRefRe       = regexp.MustCompile(`#([1-9][0-9]*)\b`)
)

func (m *inMemForgeClient) FormatWorkItemRef(id string) string {
	n, err := workitem.NormalizeRef(id)
	if err != nil {
		return ""
	}
	return n
}

func (m *inMemForgeClient) HasAutoCloseKeyword(text string, itemID string) bool {
	want := strings.TrimPrefix(itemID, "#")
	for _, match := range inMemAutoCloseRe.FindAllStringSubmatch(text, -1) {
		if len(match) == 2 && match[1] == want {
			return true
		}
	}
	return false
}

func (m *inMemForgeClient) ExtractReferencedWorkItems(text string) []string {
	seen := map[string]bool{}
	var out []string
	for _, match := range inMemRefRe.FindAllStringSubmatch(text, -1) {
		ref := "#" + match[1]
		if !seen[ref] {
			seen[ref] = true
			out = append(out, ref)
		}
	}
	return out
}

// forge.PRClient methods
func (m *inMemForgeClient) ResolvePR(_ context.Context, branch string, number int) (forge.PullRequest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.prs) - 1; i >= 0; i-- {
		p := m.prs[i]
		if number > 0 && p.Number == number {
			return p, nil
		}
		if number == 0 && p.HeadRef == branch {
			return p, nil
		}
	}
	return forge.PullRequest{}, errcode.New(errcode.ErrForgeNotFound, "pr not found")
}

func (m *inMemForgeClient) FetchSnapshot(ctx context.Context, prNumber int, _ forge.SnapshotOptions) (forge.PRSnapshot, error) {
	p, err := m.ResolvePR(ctx, "", prNumber)
	if err != nil {
		return forge.PRSnapshot{}, err
	}
	return forge.PRSnapshot{Pull: p}, nil
}

func (m *inMemForgeClient) CreatePR(_ context.Context, in forge.CreatePRInput) (forge.PullRequest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counts["createPR"]++
	num := m.nextPR
	m.nextPR++
	p := forge.PullRequest{
		Number: num, State: "open", Draft: in.Draft, SameRepo: true,
		Title: in.Title, Body: in.Body, HeadSHA: m.headSHA, HeadRef: in.Head, BaseRef: in.Base,
		CreatedAt: time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC),
		URL:       fmt.Sprintf("https://github.com/acme-test/synth/pull/%d", num),
	}
	m.prs = append(m.prs, p)
	return p, nil
}

func (m *inMemForgeClient) UpdatePR(_ context.Context, prNumber int, in forge.UpdatePRInput) (forge.PullRequest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counts["updatePR"]++
	for i := range m.prs {
		if m.prs[i].Number == prNumber {
			if in.Title != nil {
				m.prs[i].Title = *in.Title
			}
			if in.Body != nil {
				m.prs[i].Body = *in.Body
			}
			return m.prs[i], nil
		}
	}
	return forge.PullRequest{}, errcode.New(errcode.ErrForgeNotFound, "pr not found")
}

func (m *inMemForgeClient) MergePR(_ context.Context, prNumber int, opts forge.MergePROptions) (forge.MergePRResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counts["mergePR"]++
	for i := range m.prs {
		if m.prs[i].Number == prNumber {
			m.prs[i].State = "closed"
			m.prs[i].Merged = true
			m.prs[i].MergeCommitSHA = opts.HeadSHA
			return forge.MergePRResult{SHA: opts.HeadSHA, Merged: true}, nil
		}
	}
	return forge.MergePRResult{}, errcode.New(errcode.ErrForgeNotFound, "pr not found")
}

func buildTestWorkItemRegistry(client *inMemForgeClient) *Registry {
	reg := NewRegistry()
	var wiClient forge.WorkItemClient
	var prClient forge.PRClient
	if client != nil {
		wiClient = client
		prClient = client
	}
	wiDeps := workItemDeps{Runner: forge.OSExecRunner{}, Git: gitprobe.ExecGitRunner{}, Client: wiClient, Now: time.Now}
	prDeps := prWatchDeps{Runner: forge.OSExecRunner{}, Git: gitprobe.ExecGitRunner{}, Clock: pr.RealClock{}, Client: prClient}

	reg.Register(Command{Name: "help", Group: "core", Summary: "help", Usage: "mdf help", Run: runHelp})
	reg.Register(Command{Name: "verify", Group: "core", Summary: "verify", Usage: "mdf verify", Run: runVerify})
	reg.Register(Command{Name: "cr", Group: "quality", Summary: "cr", Usage: "mdf cr", Run: runCR})
	reg.Register(Command{Name: "fa", Group: "quality", Summary: "fa", Usage: "mdf fa", Run: runFA})
	reg.Register(newJotCommand(wiDeps))
	reg.Register(newRFCCommand(wiDeps))
	reg.Register(newPRPCommand(wiDeps))
	reg.Register(newTreeCommand("tree", wiDeps))
	reg.Register(newTreeCommand("next?", wiDeps))
	reg.Register(newStartCommand(wiDeps))
	reg.Register(newFixCommand(wiDeps, prDeps))
	reg.Register(newPRCommand(prDeps))
	reg.Register(newMergeCommand(prDeps))
	reg.Register(newDeliverCommand(prDeps))
	reg.Register(newCloseOutCommand(prDeps))
	return reg
}

func runInProcCLI(reg *Registry, workDir string, args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	ctx := &Context{Stdout: &stdout, Stderr: &stderr, WorkDir: workDir, Registry: reg}
	if len(args) == 0 {
		return executeWithRegistry(reg, args, &stdout, &stderr), stdout.String(), stderr.String()
	}
	cmd, ok := reg.Lookup(args[0])
	if !ok {
		return executeWithRegistry(reg, args, &stdout, &stderr), stdout.String(), stderr.String()
	}
	err := cmd.Run(ctx, args[1:])
	if err == nil {
		return 0, stdout.String(), stderr.String()
	}
	code, ok := errcode.CodeOf(err)
	if !ok {
		err = errcode.Wrap(errcode.ErrInternal, "internal error", err)
		code = errcode.ErrInternal
	}
	fmt.Fprintf(&stderr, "mdf: %s\n", err.Error())
	exitCode := 1
	if code == errcode.ErrUnknownCommand || code == errcode.ErrInvalidUsage {
		exitCode = 2
	}
	return exitCode, stdout.String(), stderr.String()
}

func passAllThreeInProc(t *testing.T, reg *Registry, workDir string) {
	t.Helper()
	code, out, errS := runInProcCLI(reg, workDir, "verify")
	if code != 0 || errS != "" {
		t.Fatalf("in-proc verify failed: code=%d out=%q err=%q", code, out, errS)
	}
	code, out, errS = runInProcCLI(reg, workDir, "cr")
	if code != 0 || errS != "" {
		t.Fatalf("in-proc cr failed: code=%d out=%q err=%q", code, out, errS)
	}
	var crEnv struct {
		Data struct {
			CodeDigest string `json:"code_digest"`
			EmptyScope bool   `json:"empty_scope"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &crEnv)
	if !crEnv.Data.EmptyScope && crEnv.Data.CodeDigest != "" {
		recFile := filepath.Join(t.TempDir(), "cr.json")
		_ = os.WriteFile(recFile, []byte(fmt.Sprintf(`{"code_digest":%q,"findings":[]}`, crEnv.Data.CodeDigest)), 0o644)
		code, out, errS = runInProcCLI(reg, workDir, "cr", "--record", recFile)
		if code != 0 || errS != "" {
			t.Fatalf("in-proc cr --record failed: code=%d out=%q err=%q", code, out, errS)
		}
	}
	code, out, errS = runInProcCLI(reg, workDir, "fa", "--record-clean")
	if code != 0 || errS != "" {
		t.Fatalf("in-proc fa --record-clean failed: code=%d out=%q err=%q", code, out, errS)
	}
}

func TestWorkItemCLI_JotPromoteRFCAndTree_N5A02_N5A03(t *testing.T) {
	// Not parallel because t.Setenv isolates MDF_CONFIG_HOME for private jots and user config.
	cfgHome := t.TempDir()
	t.Setenv("MDF_CONFIG_HOME", cfgHome)
	userCfg := "stages:\n  rfc_review:\n    - harness: codex\n      model: helium\n    - harness: claude\n      model: carbon\n"
	if err := os.WriteFile(filepath.Join(cfgHome, "config.yaml"), []byte(userCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgYAML := "trunk: v4\nmerge_mode: pr\nreview_policy:\n  min_reviewers: 2\n"
	baseDir, repoDir, _ := initDeliveryRepoWithBare(t, cfgYAML)
	runGitDel(t, repoDir, "add", ".")
	runGitDel(t, repoDir, "commit", "-m", "chore: init")

	mc := newInMemForgeClient(map[string]forge.WorkItem{
		"#10": {ID: "#10", Number: 10, Title: "[Jot] closed idea", State: "closed", Status: forge.StatusDone},
		"#11": {ID: "#11", Number: 11, Title: "[FINAL] done design", State: "open", Kind: forge.KindPRP, IssueType: "Feature", Status: forge.StatusBacklog},
		"#12": {ID: "#12", Number: 12, Title: "[RFC v1] half promoted", State: "open", Status: forge.StatusDraft},
		"#50": {ID: "#50", Number: 50, Title: "[RFC v1] unify api", Body: "initial v1 body", State: "open", Kind: forge.KindPRP, IssueType: "Feature", Status: forge.StatusInReview},
	})
	reg := buildTestWorkItemRegistry(mc)

	// 1) Local private jot (dry-run + create + list)
	code, out, errS := runInProcCLI(reg, repoDir, "jot", "--local", "--dry-run", "--repo", "acme-test/synth", "preview")
	if code != 0 || errS != "" || !strings.Contains(out, `"dry_run_local"`) {
		t.Fatalf("jot --local --dry-run failed: %d %s %s", code, out, errS)
	}
	code, out, errS = runInProcCLI(reg, repoDir, "jot", "--local", "--body", "on 375px", "--repo", "acme-test/synth", "clip button")
	if code != 0 || errS != "" || !strings.Contains(out, `"created_local"`) {
		t.Fatalf("jot --local failed: %d %s %s", code, out, errS)
	}
	code, out, errS = runInProcCLI(reg, repoDir, "jot", "list", "--local", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, "clip button") {
		t.Fatalf("jot list --local failed: %d %s %s", code, out, errS)
	}

	// 2) Remote jot (dry-run + live)
	code, out, errS = runInProcCLI(reg, repoDir, "jot", "--dry-run", "--repo", "acme-test/synth", "remote idea")
	if code != 0 || errS != "" || !strings.Contains(out, `"dry_run"`) {
		t.Fatalf("jot --dry-run failed: %d %s %s", code, out, errS)
	}
	code, out, errS = runInProcCLI(reg, repoDir, "jot", "--repo", "acme-test/synth", "remote idea")
	if code != 0 || errS != "" || !strings.Contains(out, `"[Jot] remote idea"`) {
		t.Fatalf("remote jot failed: %d %s %s", code, out, errS)
	}

	// 3) N-5A-02: promote rejects closed & [FINAL] with 0 remote writes and 0 FS side effects
	snap := testutil.SnapshotDir(t, baseDir)
	code, out, errS = runInProcCLI(reg, repoDir, "jot", "promote", "#10", "--to", "prp", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	code, out, errS = runInProcCLI(reg, repoDir, "jot", "promote", "#11", "--to", "bug", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	testutil.AssertRepoUnchanged(t, baseDir, snap)
	if mc.counts["updateIssue"] != 0 {
		t.Fatalf("expected 0 updateIssue on rejected promote, got %d", mc.counts["updateIssue"])
	}
	// Paired recovery: promote half-promoted #12 in place (same ID, 0 new creates)
	beforeCreates := mc.counts["createIssue"]
	code, out, errS = runInProcCLI(reg, repoDir, "jot", "promote", "#12", "--to", "prp", "--open-review", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"#12"`) || !strings.Contains(out, `"in_review"`) {
		t.Fatalf("promote #12 recovery failed: %d %s %s", code, out, errS)
	}
	if mc.counts["createIssue"] != beforeCreates {
		t.Fatalf("jot promote must not create duplicate issues")
	}

	// 4) N-5A-03: rfc (inspect + prp review alias + quorum + duplicate-ID guard + sanitize + v1->v2 + finalize)
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#50", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"rfc_review"`) || !strings.Contains(out, `"progress"`) {
		t.Fatalf("rfc inspect failed: %d %s %s", code, out, errS)
	}
	var inspEnv struct {
		DispatchHint any `json:"dispatch_hint"`
		Data         struct {
			Progress struct {
				NextStep         string   `json:"next_step"`
				MissingReviewers []string `json:"missing_reviewers"`
				FollowupArgs     []string `json:"followup_args"`
				FollowupCommand  string   `json:"followup_command"`
			} `json:"progress"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &inspEnv); err != nil {
		t.Fatalf("decode inspect json: %v\n%s", err, out)
	}
	if inspEnv.DispatchHint == nil || inspEnv.Data.Progress.NextStep != "record_review" || len(inspEnv.Data.Progress.MissingReviewers) != 2 {
		t.Fatalf("unexpected inspect progress/hint: %+v", inspEnv)
	}
	if !strings.Contains(inspEnv.Data.Progress.FollowupCommand, "--repo acme-test/synth") {
		t.Fatalf("inspect followup_command should preserve --repo: %q", inspEnv.Data.Progress.FollowupCommand)
	}
	r1File := filepath.Join(t.TempDir(), "r1.json")
	_ = os.WriteFile(r1File, []byte(`{"reviewer":"codex/helium","verdict":"approve","body":"saw `+"`/Users/dev/x`"+` /private/tmp/y ghp_secret12345678 glpat-synth1234567890 Authorization: Bearer eyJsynth.payload.sig PRIVATE-TOKEN: synth_priv_12345 https://bot:synthpass@gitlab.example.com/g/r Basic Authentication and /api/v1/items"}`), 0o644)
	r2ChgFile := filepath.Join(t.TempDir(), "r2chg.json")
	_ = os.WriteFile(r2ChgFile, []byte(`{"reviewer":"claude/carbon","verdict":"changes_requested","summary":"tighten pagination"}`), 0o644)
	r2OkFile := filepath.Join(t.TempDir(), "r2ok.json")
	_ = os.WriteFile(r2OkFile, []byte(`{"reviewer":"claude/carbon","verdict":"approve","summary":"lgtm"}`), 0o644)
	r2OkRevisedFile := filepath.Join(t.TempDir(), "r2ok2.json")
	_ = os.WriteFile(r2OkRevisedFile, []byte(`{"reviewer":"claude/carbon","verdict":"approve","summary":"lgtm updated"}`), 0o644)
	revBodyFile := filepath.Join(t.TempDir(), "v2.md")
	_ = os.WriteFile(revBodyFile, []byte("revised v2 body with glrt-synth1234567890"), 0o644)
	adjFile := filepath.Join(t.TempDir(), "adj.md")
	_ = os.WriteFile(adjFile, []byte("adopted fixes"), 0o644)

	// Record r1 twice -> still 1/2 -> publish-round & finalize blocked with 0 remote writes!
	code, out, errS = runInProcCLI(reg, repoDir, "prp", "review", "#50", "--record-review", r1File, "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"recorded_count": 1`) || !strings.Contains(out, `"next_step": "record_review"`) {
		t.Fatalf("record r1 failed: %d %s %s", code, out, errS)
	}
	code, _, errS = runInProcCLI(reg, repoDir, "rfc", "#50", "--record-review", r1File, "--repo", "acme-test/synth")
	if code != 0 || errS != "" {
		t.Fatalf("record r1 dup failed: %d %s", code, errS)
	}
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#50", "--publish-round", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#50", "--finalize", "--owner-confirmed", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	if mc.counts["addComment"] != 0 {
		t.Fatalf("expected 0 comments before quorum")
	}

	// Record r2 changes_requested -> publish-round sanitizes & bumps to v2
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#50", "--record-review", r2ChgFile, "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"next_step": "publish_round"`) {
		t.Fatalf("record r2 chg failed: %d %s %s", code, out, errS)
	}
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#50", "--publish-round", "--adjudication", "@"+adjFile, "--revise-body", revBodyFile, "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"version_bumped": true`) {
		t.Fatalf("publish-round v1->v2 failed: %d %s %s", code, out, errS)
	}
	// Verify NO duplicate progress inside data.result.
	var pubEnv struct {
		Data struct {
			Result   map[string]any `json:"result"`
			Progress struct {
				NextStep         string   `json:"next_step"`
				MissingReviewers []string `json:"missing_reviewers"`
			} `json:"progress"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &pubEnv); err != nil {
		t.Fatalf("decode publish json: %v\n%s", err, out)
	}
	if _, dup := pubEnv.Data.Result["progress"]; dup {
		t.Fatalf("data.result must not duplicate data.progress: %s", out)
	}
	if pubEnv.Data.Progress.NextStep != "record_review" || len(pubEnv.Data.Progress.MissingReviewers) != 2 {
		t.Fatalf("bumped publish progress mismatch: %+v", pubEnv.Data.Progress)
	}
	cBody := mc.comments[0]
	for _, leak := range []string{"/Users/dev", "/private/tmp/y", "ghp_secret12345678", "glpat-synth1234567890", "eyJsynth.payload.sig", "synth_priv_12345", "synthpass"} {
		if strings.Contains(cBody, leak) {
			t.Fatalf("published RFC comment leaked %q: %s", leak, cBody)
		}
	}
	for _, keep := range []string{"`<LOCAL_PATH>`", "Basic Authentication", "/api/v1/items"} {
		if !strings.Contains(cBody, keep) {
			t.Fatalf("sanitization damaged %q in: %s", keep, cBody)
		}
	}
	if strings.Contains(mc.issues["#50"].Body, "glrt-synth1234567890") {
		t.Fatalf("revise-body leaked GitLab token: %s", mc.issues["#50"].Body)
	}

	// Unanimous approve on v2: inspect has nil dispatch_hint; unpublished round blocks finalize;
	// publish-round returns non-authorizing followup_args; bare followup_args is blocked;
	// duplicate resubmit & re-publish are idempotent; substantive edit invalidates publish;
	// re-publish + --owner-confirmed succeeds.
	runInProcCLI(reg, repoDir, "rfc", "#50", "--record-review", r1File, "--repo", "acme-test/synth")
	runInProcCLI(reg, repoDir, "rfc", "#50", "--record-review", r2OkFile, "--repo", "acme-test/synth")
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#50", "--repo", "acme-test/synth")
	if code != 0 || errS != "" {
		t.Fatalf("inspect complete v2 failed: %d %s %s", code, out, errS)
	}
	var inspFull struct {
		DispatchHint any `json:"dispatch_hint"`
		Data         struct {
			Progress struct {
				NextStep string `json:"next_step"`
			} `json:"progress"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &inspFull)
	if inspFull.DispatchHint != nil || inspFull.Data.Progress.NextStep != "publish_round" {
		t.Fatalf("complete unpublished inspect should omit dispatch_hint and point to publish_round: %s", out)
	}
	snapUnpub := testutil.SnapshotDir(t, baseDir)
	cUnpub, uUnpub := mc.counts["addComment"], mc.counts["updateIssue"]
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#50", "--finalize", "--owner-confirmed", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	testutil.AssertRepoUnchanged(t, baseDir, snapUnpub)
	if mc.counts["addComment"] != cUnpub || mc.counts["updateIssue"] != uUnpub {
		t.Fatalf("unpublished finalize mutated remote")
	}

	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#50", "--publish-round", "--adjudication", "unanimous", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"all_approved": true`) {
		t.Fatalf("publish-round v2 failed: %d %s %s", code, out, errS)
	}
	var pubFinEnv struct {
		Data struct {
			Progress struct {
				NextStep             string   `json:"next_step"`
				RequiresConfirmation bool     `json:"requires_confirmation"`
				FollowupArgs         []string `json:"followup_args"`
			} `json:"progress"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &pubFinEnv)
	if pubFinEnv.Data.Progress.NextStep != "finalize" || !pubFinEnv.Data.Progress.RequiresConfirmation {
		t.Fatalf("expected finalize with requires_confirmation: %s", out)
	}
	// Running returned followup_args verbatim MUST still fail without Owner confirmation!
	snapBare := testutil.SnapshotDir(t, baseDir)
	cBare, uBare := mc.counts["addComment"], mc.counts["updateIssue"]
	code, out, errS = runInProcCLI(reg, repoDir, pubFinEnv.Data.Progress.FollowupArgs...)
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	testutil.AssertRepoUnchanged(t, baseDir, snapBare)
	if mc.counts["addComment"] != cBare || mc.counts["updateIssue"] != uBare {
		t.Fatalf("bare followup finalize mutated remote")
	}

	// Identical resubmit + second publish-round do not add comments.
	commentsBefore := mc.counts["addComment"]
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#50", "--record-review", r2OkFile, "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"round_published": true`) {
		t.Fatalf("identical resubmit should preserve round_published: %d %s %s", code, out, errS)
	}
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#50", "--publish-round", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"already_published": true`) || mc.counts["addComment"] != commentsBefore {
		t.Fatalf("duplicate publish-round should skip remote write: %d %s %s comments=%d", code, out, errS, mc.counts["addComment"])
	}

	// Substantive edit after publish invalidates round_published and blocks finalize until re-published.
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#50", "--record-review", r2OkRevisedFile, "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"round_published": false`) || !strings.Contains(out, `"next_step": "publish_round"`) {
		t.Fatalf("substantive edit must invalidate round_published: %d %s %s", code, out, errS)
	}
	snapEdit := testutil.SnapshotDir(t, baseDir)
	cEdit, uEdit := mc.counts["addComment"], mc.counts["updateIssue"]
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#50", "--finalize", "--owner-confirmed", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	testutil.AssertRepoUnchanged(t, baseDir, snapEdit)
	if mc.counts["addComment"] != cEdit || mc.counts["updateIssue"] != uEdit {
		t.Fatalf("blocked finalize after substantive edit mutated remote")
	}
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#50", "--publish-round", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"ready_to_finalize": true`) || mc.counts["addComment"] != commentsBefore+1 {
		t.Fatalf("re-publish after edit failed: %d %s %s", code, out, errS)
	}

	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#50", "--finalize", "--owner-confirmed", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"[FINAL] unify api"`) {
		t.Fatalf("finalize recovery failed: %d %s %s", code, out, errS)
	}

	// 5) tree, prp tree, next?, and --offline (missing cache & synced cache)
	for _, argv := range [][]string{
		{"tree", "--offline"},
		{"tree", "--repo", "acme-test/synth"},
		{"prp", "tree", "--offline"},
		{"next?", "--offline", "--kind", "prp"},
	} {
		code, out, errS = runInProcCLI(reg, repoDir, argv...)
		if code != 0 || errS != "" || !strings.Contains(out, `"command": "tree"`) {
			t.Fatalf("cmd %v failed: %d %s %s", argv, code, out, errS)
		}
	}
}

func TestWorkItemCLI_StartThreeStatesAndFix_N5A04_N5A05_N5A06(t *testing.T) {
	t.Parallel()
	baseDir, repoDir, _ := initDeliveryRepoWithBare(t, "trunk: v4\nmerge_mode: pr\n")
	runGitDel(t, repoDir, "add", ".")
	runGitDel(t, repoDir, "commit", "-m", "chore: init")
	runGitDel(t, repoDir, "branch", "support/1.2")

	// State 1: No Forge remote -> direct start #id / fix #id returns ERR_FORGE_UNAVAILABLE (0 side effects);
	// ordinary start <branch> --from support/1.2 --issue #115 succeeds offline with warnings in JSON and stderr=="".
	regNoForge := buildTestWorkItemRegistry(nil)
	snapNoForge := testutil.SnapshotDir(t, baseDir)
	code, out, errS := runInProcCLI(regNoForge, repoDir, "start", "#115")
	testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrForgeUnavailable)
	code, out, errS = runInProcCLI(regNoForge, repoDir, "fix", "#115")
	testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrForgeUnavailable)
	testutil.AssertRepoUnchanged(t, baseDir, snapNoForge)

	code, out, errS = runInProcCLI(regNoForge, repoDir, "start", "fix/sup-115", "--from", "support/1.2", "--issue", "#115")
	if code != 0 || errS != "" {
		t.Fatalf("offline start --from support/1.2 --issue #115 failed: %d %s %s", code, out, errS)
	}
	if !strings.Contains(out, `"target_ref": "support/1.2"`) || !strings.Contains(out, `"issue_ref": "#115"`) || !strings.Contains(out, `"warnings"`) {
		t.Fatalf("unexpected offline start output: %s", out)
	}

	// State 3: Forge repo with truncated blockedBy (DepUnknown), degraded [Jot], [RFC v2], open blocker, wrong kind for fix
	mc := newInMemForgeClient(map[string]forge.WorkItem{
		"#20": {ID: "#20", Number: 20, Title: "[Jot] degraded jot", State: "open", Kind: forge.KindJot, Status: forge.StatusBacklog, Degraded: true},
		"#21": {ID: "#21", Number: 21, Title: "[RFC v2] wip", State: "open", Kind: forge.KindPRP, IssueType: "Feature", Status: forge.StatusInReview},
		"#22": {ID: "#22", Number: 22, Title: "[FINAL] blocked prp", State: "open", Kind: forge.KindPRP, IssueType: "Feature", Status: forge.StatusBacklog,
			BlockedBy: []forge.BlockerRef{{ID: "#99", Number: 99, Title: "blocker", State: "open"}}},
		"#23": {ID: "#23", Number: 23, Title: "[FINAL] ready todo", State: "open", Kind: forge.KindPRP, IssueType: "Feature", Status: forge.StatusBacklog, RawStatus: "Todo"},
		"#24": {ID: "#24", Number: 24, Title: "[Bug] real bug", State: "open", Kind: forge.KindBug, IssueType: "Bug", Status: forge.StatusBacklog},
	})
	mc.truncateBlockedBy = true
	reg := buildTestWorkItemRegistry(mc)

	// N-5A-04: truncated blockedBy -> ERR_WORKITEM_BLOCKED, zero side effects
	snap := testutil.SnapshotDir(t, baseDir)
	for _, argv := range [][]string{
		{"start", "#23", "--repo", "acme-test/synth"},
		{"fix", "#24", "--repo", "acme-test/synth"},
		{"start", "feat/x", "--issue", "#23", "--repo", "acme-test/synth"},
	} {
		code, out, errS = runInProcCLI(reg, repoDir, argv...)
		testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	}
	testutil.AssertRepoUnchanged(t, baseDir, snap)

	// Clear truncation; test N-5A-05 & N-5A-06
	mc.truncateBlockedBy = false
	snap = testutil.SnapshotDir(t, baseDir)
	for _, argv := range [][]string{
		{"start", "#20", "--repo", "acme-test/synth"},
		{"start", "#21", "--repo", "acme-test/synth"},
		{"start", "#22", "--repo", "acme-test/synth"},
		{"fix", "#23", "--repo", "acme-test/synth"},
		{"fix", "#20", "--repo", "acme-test/synth"},
	} {
		code, out, errS = runInProcCLI(reg, repoDir, argv...)
		testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	}
	testutil.AssertRepoUnchanged(t, baseDir, snap)

	// Paired recovery: Todo [FINAL] #23 starts cleanly with --from support/1.2; non-partial duplicate blocked!
	code, out, errS = runInProcCLI(reg, repoDir, "start", "feat/23-sup", "--from", "support/1.2", "--issue", "#23", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"target_ref": "support/1.2"`) {
		t.Fatalf("start #23 recovery failed: %d %s %s", code, out, errS)
	}
	snap = testutil.SnapshotDir(t, baseDir)
	code, out, errS = runInProcCLI(reg, repoDir, "start", "feat/23-dup", "--issue", "#23", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	testutil.AssertRepoUnchanged(t, baseDir, snap)

	// Ready [Bug] #24 starts via mdf fix #24 --once!
	code, out, errS = runInProcCLI(reg, repoDir, "fix", "#24", "--once", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"fix/24-real-bug"`) {
		t.Fatalf("fix #24 recovery failed: %d %s %s", code, out, errS)
	}
}

func assertVerifyFailJSON(t *testing.T, code int, out, errS, wantReason string) {
	t.Helper()
	if code != 1 || !strings.HasPrefix(errS, "mdf: [ERR_VERIFY_FAILED]") {
		t.Fatalf("expected exit 1 ERR_VERIFY_FAILED prefix: code=%d out=%s err=%s", code, out, errS)
	}
	var env struct {
		OK   bool `json:"ok"`
		Data struct {
			Reason string `json:"reason"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil || env.OK || env.Data.Reason != wantReason {
		t.Fatalf("expected ok=false reason=%q, got err=%v out=%s", wantReason, err, out)
	}
}

func TestWorkItemCLI_BugRegressionPartialAndCloseOut_N5A07_N5A08_N5A09(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	cfgHome := t.TempDir()
	env := []string{"MDF_CONFIG_HOME=" + cfgHome, "XDG_CONFIG_HOME=" + cfgHome, "HOME=" + cfgHome}

	testCountFile := filepath.Join(t.TempDir(), "test-runs.log")
	cfgYAML := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  app:
    path: pkg/app
    test_cmd: "go test ./pkg/app"
    docs:
      - docs/system/app.md
`
	baseDir, repoDir, bareDir := initDeliveryRepoWithBare(t, cfgYAML)
	writeFileDel(t, repoDir, "go.mod", "module example.com/synth\n\ngo 1.23\n")
	writeFileDel(t, repoDir, "pkg/app/app.go", "package app\n\nfunc Val() int { return 1 }\n")
	writeFileDel(t, repoDir, "pkg/app/app_test.go", fmt.Sprintf(`package app

import (
	"os"
	"testing"
)

func TestBug(t *testing.T) {
	if f, err := os.OpenFile(%q, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		_, _ = f.WriteString("run\n")
		_ = f.Close()
	}
	t.Run("case_100", func(t *testing.T) { t.Skip("still skipped") })
}
`, testCountFile))
	writeFileDel(t, repoDir, "docs/system/app.md", "# App\n\n`pkg/app/app.go` returns Val().\n")
	runGitDel(t, repoDir, "add", ".")
	runGitDel(t, repoDir, "commit", "-m", "chore: initial app")
	runGitDel(t, repoDir, "remote", "add", "origin", bareDir)
	runGitDel(t, repoDir, "push", "-u", "origin", "v4")

	readRunCount := func() int {
		b, _ := os.ReadFile(testCountFile)
		return strings.Count(string(b), "run\n")
	}

	mc := newInMemForgeClient(map[string]forge.WorkItem{
		"#42": {ID: "#42", Number: 42, Title: "[Bug] skipped regression", Body: "Regression: app:TestBug/case_100", State: "open", Kind: forge.KindBug, IssueType: "Bug", Status: forge.StatusBacklog},
		"#43": {ID: "#43", Number: 43, Title: "[Bug] undeclared regression", Body: "no explicit test", State: "open", Kind: forge.KindBug, IssueType: "Bug", Status: forge.StatusBacklog},
	})
	reg := buildTestWorkItemRegistry(mc)

	// Private jot created in isolated MDF_CONFIG_HOME before close-out to verify zero touch on close-out
	code, jotOut, errS := runCLIWithEnv(t, bin, repoDir, env, "jot", "--local", "--repo", "acme-test/synth", "keep me safe")
	if code != 0 || errS != "" {
		t.Fatalf("jot --local: %d %s %s", code, jotOut, errS)
	}
	var jotEnv struct {
		Data struct {
			Path string `json:"path"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(jotOut), &jotEnv)
	jotBefore, _ := os.ReadFile(jotEnv.Data.Path)
	jotHashBefore := sha256.Sum256(jotBefore)

	// Start fix #42
	code, out, errS := runInProcCLI(reg, repoDir, "fix", "#42", "--once", "--repo", "acme-test/synth")
	if code != 0 || errS != "" {
		t.Fatalf("fix #42: %d %s %s", code, out, errS)
	}
	wt42 := filepath.Join(baseDir, "repo-worktrees", "fix-42-skipped-regression")
	writeFileDel(t, wt42, "pkg/app/app.go", "package app\n\nfunc Val() int { return 2 }\n")
	runGitDel(t, wt42, "add", ".")
	runGitDel(t, wt42, "commit", "-m", "Closes #42: partial test subject")
	// Under #170, verify itself fails with ERR_VERIFY_FAILED (required_tests_unmet) while storing recorded skipped state.
	code, verSkipOut, verSkipErr := runInProcCLI(reg, wt42, "verify")
	assertVerifyFailJSON(t, code, verSkipOut, verSkipErr, "required_tests_unmet")
	if !strings.Contains(verSkipOut, `"cache_granted": true`) {
		t.Fatalf("verify with skipped regression test must grant suite cache: out=%s", verSkipOut)
	}
	if strings.Contains(verSkipOut, `"recorded_tests"`) {
		t.Fatalf("public verify JSON must NOT leak recorded_tests")
	}
	code, crOut, errS := runInProcCLI(reg, wt42, "cr")
	if code != 0 || errS != "" {
		t.Fatalf("in-proc cr failed: code=%d out=%q err=%q", code, crOut, errS)
	}
	var crEnv struct {
		Data struct {
			CodeDigest string `json:"code_digest"`
			EmptyScope bool   `json:"empty_scope"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(crOut), &crEnv)
	if !crEnv.Data.EmptyScope && crEnv.Data.CodeDigest != "" {
		recFile := filepath.Join(t.TempDir(), "cr.json")
		_ = os.WriteFile(recFile, []byte(fmt.Sprintf(`{"code_digest":%q,"findings":[]}`, crEnv.Data.CodeDigest)), 0o644)
		code, out, errS = runInProcCLI(reg, wt42, "cr", "--record", recFile)
		if code != 0 || errS != "" {
			t.Fatalf("in-proc cr --record failed: code=%d out=%q err=%q", code, out, errS)
		}
	}
	code, out, errS = runInProcCLI(reg, wt42, "fa", "--record-clean")
	if code != 0 || errS != "" {
		t.Fatalf("in-proc fa --record-clean failed: code=%d out=%q err=%q", code, out, errS)
	}
	mc.headSHA = runGitDel(t, wt42, "rev-parse", "HEAD")

	// N-5A-07: skipped subtest -> pr, merge, and cached fix --yolo ALL blocked with 0 dispatches & 0 .git writes!
	runsBefore := readRunCount()
	snap := testutil.SnapshotDir(t, baseDir)
	code, out, errS = runInProcCLI(reg, wt42, "pr", "--no-watch", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	code, out, errS = runInProcCLI(reg, wt42, "merge", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	code, out, errS = runInProcCLI(reg, wt42, "fix", "#42", "--yolo", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	if readRunCount() != runsBefore {
		t.Fatalf("blocked pr/merge/cached-fix must dispatch 0 tests, got +%d", readRunCount()-runsBefore)
	}
	testutil.AssertRepoUnchanged(t, baseDir, snap)

	// Recovery: unskip TestBug/case_100, run single verify (verify ModuleReport omits recorded_tests), commit, pass cr/fa
	writeFileDel(t, wt42, "pkg/app/app_test.go", fmt.Sprintf(`package app

import (
	"os"
	"testing"
)

func TestBug(t *testing.T) {
	if f, err := os.OpenFile(%q, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		_, _ = f.WriteString("run\n")
		_ = f.Close()
	}
	t.Run("case_100", func(t *testing.T) {
		if Val() != 2 {
			t.Fatal("expected 2")
		}
	})
}
`, testCountFile))
	runGitDel(t, wt42, "add", ".")
	runGitDel(t, wt42, "commit", "-m", "Closes #42: fixed bug")
	mc.headSHA = runGitDel(t, wt42, "rev-parse", "HEAD")

	runsBefore = readRunCount()
	code, verOut, errS := runInProcCLI(reg, wt42, "verify", "--no-cache")
	if code != 0 || errS != "" {
		t.Fatalf("verify recovery: %d %s %s", code, verOut, errS)
	}
	if readRunCount()-runsBefore != 1 {
		t.Fatalf("expected 1 test_cmd run during verify, got %d", readRunCount()-runsBefore)
	}
	if strings.Contains(verOut, `"recorded_tests"`) {
		t.Fatalf("public verify JSON must NOT leak recorded_tests")
	}
	passAllThreeInProc(t, reg, wt42)

	// N-5A-08: --partial blocks auto-closing keywords in commit subject / --title / --body / merge -m (0 side effects)
	snap = testutil.SnapshotDir(t, baseDir)
	code, out, errS = runInProcCLI(reg, wt42, "pr", "--partial", "--no-watch", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	code, out, errS = runInProcCLI(reg, wt42, "pr", "--partial", "--title", "feat: ok", "--body", "Fixes #42", "--no-watch", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	code, out, errS = runInProcCLI(reg, wt42, "merge", "--partial", "-m", "Resolves #42", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	testutil.AssertRepoUnchanged(t, baseDir, snap)

	// Recovery: pr --partial with safe "Ref #42" -> 0 extra test dispatches & syncs In review!
	runsBefore = readRunCount()
	code, out, errS = runInProcCLI(reg, wt42, "pr", "--partial", "--title", "fix: part 1", "--body", "Ref #42", "--no-watch", "--repo", "acme-test/synth")
	if code != 0 || errS != "" {
		t.Fatalf("pr --partial recovery: %d %s %s", code, out, errS)
	}
	if readRunCount() != runsBefore {
		t.Fatalf("pr submit with green recorded_tests must dispatch 0 extra tests")
	}
	if mc.issues["#42"].Status != forge.StatusInReview {
		t.Fatalf("expected #42 status in_review, got %q", mc.issues["#42"].Status)
	}

	// Land on bare origin & test N-5A-09: close-out --partial cleans local tree with closeIssue == 0!
	runGitDel(t, repoDir, "fetch", "origin")
	runGitDel(t, repoDir, "merge", "--no-ff", "origin/fix/42-skipped-regression", "-m", "Merge #42 part 1")
	runGitDel(t, repoDir, "push", "origin", "v4")
	code, out, errS = runInProcCLI(reg, repoDir, "close-out", "--branch", "fix/42-skipped-regression", "--partial", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"worktree_removed": true`) || !strings.Contains(out, `"issue_closed": false`) {
		t.Fatalf("close-out --partial: %d %s %s", code, out, errS)
	}
	if mc.counts["closeIssue"] != 0 {
		t.Fatalf("close-out --partial must NOT call closeIssue")
	}

	// Control: KindBug #43 without Regression: passes with no_regression_test_declared warning, then non-partial close-out closes #43!
	code, out, errS = runInProcCLI(reg, repoDir, "fix", "#43", "--once", "--repo", "acme-test/synth")
	if code != 0 || errS != "" {
		t.Fatalf("fix #43: %d %s %s", code, out, errS)
	}
	wt43 := filepath.Join(baseDir, "repo-worktrees", "fix-43-undeclared-regression")
	writeFileDel(t, wt43, "pkg/app/app.go", "package app\n\nfunc Val() int { return 3 }\n")
	writeFileDel(t, wt43, "pkg/app/app_test.go", "package app\n\nimport \"testing\"\n\nfunc TestBug(t *testing.T) { if Val() != 3 { t.Fatal() } }\n")
	runGitDel(t, wt43, "add", ".")
	runGitDel(t, wt43, "commit", "-m", "fix: undeclared bug")
	passAllThreeInProc(t, reg, wt43)
	mc.headSHA = runGitDel(t, wt43, "rev-parse", "HEAD")

	code, out, errS = runInProcCLI(reg, wt43, "pr", "--no-watch", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, "no_regression_test_declared") {
		t.Fatalf("undeclared KindBug pr: %d %s %s", code, out, errS)
	}
	runGitDel(t, repoDir, "fetch", "origin")
	runGitDel(t, repoDir, "merge", "--no-ff", "origin/fix/43-undeclared-regression", "-m", "Merge #43")
	runGitDel(t, repoDir, "push", "origin", "v4")
	for i := range mc.prs {
		if mc.prs[i].HeadRef == "fix/43-undeclared-regression" {
			mc.prs[i].State = "closed"
			mc.prs[i].Merged = true
		}
	}
	code, out, errS = runInProcCLI(reg, repoDir, "close-out", "--branch", "fix/43-undeclared-regression", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"issue_closed": true`) || !strings.Contains(out, `"issue_status": "done"`) {
		t.Fatalf("non-partial close-out recovery: %d %s %s", code, out, errS)
	}
	if mc.counts["closeIssue"] != 1 {
		t.Fatalf("expected closeIssue == 1")
	}
	jotAfter, _ := os.ReadFile(jotEnv.Data.Path)
	jotHashAfter := sha256.Sum256(jotAfter)
	if hex.EncodeToString(jotHashBefore[:]) != hex.EncodeToString(jotHashAfter[:]) {
		t.Fatalf("private jots file modified by close-out!")
	}
}

func TestWorkItemCLI_CloseOutAntiMiscloseMatrix_N5A09(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		setup       func(*inMemForgeClient, string)
		deleteStore bool
		extraFlags  []string
		wantWarnSub string
	}{
		{name: "keep_issue_open", extraFlags: []string{"--keep-issue-open"}, wantWarnSub: "--keep-issue-open"},
		{
			name: "other_open_pr_referencing",
			setup: func(mc *inMemForgeClient, head string) {
				mc.prs = append(mc.prs, forge.PullRequest{
					Number: 502, State: "open", SameRepo: true, Title: "Part 2", Body: "Ref #70",
					HeadSHA: head, HeadRef: "feat/part2", BaseRef: "v4",
				})
			},
			wantWarnSub: "other open PR",
		},
		{
			name: "open_sub_issues",
			setup: func(mc *inMemForgeClient, _ string) {
				it := mc.issues["#70"]
				it.SubIssues = []forge.BlockerRef{{ID: "#71", Number: 71, Title: "sub", State: "open"}}
				mc.issues["#70"] = it
			},
			wantWarnSub: "open sub-issue",
		},
		{
			name:        "pagination_incomplete_open_prs",
			setup:       func(mc *inMemForgeClient, _ string) { mc.truncatePRs = true },
			wantWarnSub: "query incomplete",
		},
		{
			name:        "viewer_cannot_close",
			setup:       func(mc *inMemForgeClient, _ string) { mc.viewerCanCloseFalse = true },
			wantWarnSub: "permission to close",
		},
		{
			name:        "deleted_store_multi_ref_ambiguous",
			deleteStore: true,
			setup:       func(mc *inMemForgeClient, _ string) { mc.prs[0].Body = "Ref #70 and #71" },
			wantWarnSub: "multiple work items referenced",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			baseDir, repoDir, bareDir := initDeliveryRepoWithBare(t, "trunk: v4\nmerge_mode: pr\n")
			runGitDel(t, repoDir, "add", ".")
			runGitDel(t, repoDir, "commit", "-m", "chore: init")
			runGitDel(t, repoDir, "remote", "add", "origin", bareDir)
			runGitDel(t, repoDir, "push", "-u", "origin", "v4")

			mc := newInMemForgeClient(map[string]forge.WorkItem{
				"#70": {ID: "#70", Number: 70, Title: "[FINAL] feature", State: "open", Kind: forge.KindPRP, IssueType: "Feature", Status: forge.StatusBacklog},
				"#71": {ID: "#71", Number: 71, Title: "[FINAL] other", State: "open", Kind: forge.KindPRP, IssueType: "Feature", Status: forge.StatusBacklog},
			})
			reg := buildTestWorkItemRegistry(mc)

			code, out, errS := runInProcCLI(reg, repoDir, "start", "feat/70-part", "--issue", "#70", "--repo", "acme-test/synth")
			if code != 0 || errS != "" {
				t.Fatalf("start: %d %s %s", code, out, errS)
			}
			wt := filepath.Join(baseDir, "repo-worktrees", "feat-70-part")
			writeFileDel(t, wt, "README.md", "# updated\n")
			runGitDel(t, wt, "add", ".")
			runGitDel(t, wt, "commit", "-m", "docs: update")
			headOID := runGitDel(t, wt, "rev-parse", "HEAD")
			runGitDel(t, wt, "push", "origin", "feat/70-part")
			runGitDel(t, repoDir, "fetch", "origin")
			runGitDel(t, repoDir, "merge", "--no-ff", "origin/feat/70-part", "-m", "Merge feat/70-part")
			runGitDel(t, repoDir, "push", "origin", "v4")

			mc.headSHA = headOID
			mc.prs = []forge.PullRequest{{
				Number: 501, State: "closed", SameRepo: true, Merged: true, MergeCommitSHA: headOID,
				Title: "Part 1", Body: "Ref #70", HeadSHA: headOID, HeadRef: "feat/70-part", BaseRef: "v4",
			}}
			if tc.setup != nil {
				tc.setup(mc, headOID)
			}
			if tc.deleteStore {
				_ = os.Remove(filepath.Join(repoDir, ".git", "mdf", "deliveries", "feat-70-part.json"))
			}

			argv := append([]string{"close-out", "--branch", "feat/70-part", "--repo", "acme-test/synth"}, tc.extraFlags...)
			code, out, errS = runInProcCLI(reg, repoDir, argv...)
			if code != 0 || errS != "" || !strings.Contains(out, `"worktree_removed": true`) || !strings.Contains(out, `"issue_closed": false`) || !strings.Contains(out, tc.wantWarnSub) {
				t.Fatalf("close-out %s unexpected: code=%d out=%s err=%s", tc.name, code, out, errS)
			}
			if mc.counts["closeIssue"] != 0 {
				t.Fatalf("closeIssue must be 0 for %s", tc.name)
			}
		})
	}
}

func TestWorkItemCLI_FixYoloFirstRunDeletedBindingAndStaleMergedRace(t *testing.T) {
	t.Parallel()
	// Fast shell+JUnit module exercises non-Go JUnit XML collection & Review Observations #1 and #2 in <1s!
	testCountFile := filepath.Join(t.TempDir(), "runs.log")
	cfgYAML := fmt.Sprintf(`trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  app:
    path: pkg/app
    test_cmd: "sh -c 'echo run >> %s; printf \"<testsuite name=app><testcase name=TestBug/case_1><skipped/></testcase></testsuite>\" > \"$MDF_JUNIT_XML\"'"
    docs:
      - docs/system/app.md
`, testCountFile)
	baseDir, repoDir, bareDir := initDeliveryRepoWithBare(t, cfgYAML)
	writeFileDel(t, repoDir, "pkg/app/app.txt", "v1\n")
	writeFileDel(t, repoDir, "docs/system/app.md", "# App\n\n`pkg/app/app.txt`.\n")
	runGitDel(t, repoDir, "add", ".")
	runGitDel(t, repoDir, "commit", "-m", "chore: init")
	runGitDel(t, repoDir, "remote", "add", "origin", bareDir)
	runGitDel(t, repoDir, "push", "-u", "origin", "v4")

	readRuns := func() int {
		b, _ := os.ReadFile(testCountFile)
		return strings.Count(string(b), "run\n")
	}

	mc := newInMemForgeClient(map[string]forge.WorkItem{
		"#88": {ID: "#88", Number: 88, Title: "[Bug] yolo race", Body: "Regression: app:TestBug/case_1", State: "open", Kind: forge.KindBug, IssueType: "Bug", Status: forge.StatusBacklog},
	})
	reg := buildTestWorkItemRegistry(mc)

	code, out, errS := runInProcCLI(reg, repoDir, "fix", "#88", "--once", "--repo", "acme-test/synth")
	if code != 0 || errS != "" {
		t.Fatalf("fix #88 start: %d %s %s", code, out, errS)
	}
	wt := filepath.Join(baseDir, "repo-worktrees", "fix-88-yolo-race")
	writeFileDel(t, wt, "pkg/app/app.txt", "v2\n")
	runGitDel(t, wt, "add", ".")
	runGitDel(t, wt, "commit", "-m", "Closes #88: fix commit")
	headOID := runGitDel(t, wt, "rev-parse", "HEAD")

	// Pass cr and fa ONLY (leave verify uncached so first fix --yolo runs test_cmd once!)
	code, crOut, errS := runInProcCLI(reg, wt, "cr")
	if code != 0 || errS != "" {
		t.Fatalf("cr: %d %s %s", code, crOut, errS)
	}
	var crEnv struct {
		Data struct {
			CodeDigest string `json:"code_digest"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(crOut), &crEnv)
	recFile := filepath.Join(t.TempDir(), "cr.json")
	_ = os.WriteFile(recFile, []byte(fmt.Sprintf(`{"code_digest":%q,"findings":[]}`, crEnv.Data.CodeDigest)), 0o644)
	runInProcCLI(reg, wt, "cr", "--record", recFile)
	runInProcCLI(reg, wt, "fa", "--record-clean")

	// First uncached `mdf fix #88 --yolo`: runs test_cmd once (writes verify_cache), then blocks with ERR_WORKITEM_BLOCKED.
	runs0 := readRuns()
	code, out, errS = runInProcCLI(reg, wt, "fix", "#88", "--yolo", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	if readRuns()-runs0 != 1 {
		t.Fatalf("first uncached fix --yolo must run test_cmd once, got %d", readRuns()-runs0)
	}

	// Cached retry `mdf fix #88 --yolo`: 0 test dispatches, 0 .git/** writes (Review Observation #2)!
	snap := testutil.SnapshotDir(t, baseDir)
	runs1 := readRuns()
	code, out, errS = runInProcCLI(reg, wt, "fix", "#88", "--yolo", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	if readRuns() != runs1 {
		t.Fatalf("cached fix --yolo retry must run 0 tests")
	}
	testutil.AssertRepoUnchanged(t, baseDir, snap)

	// N-5A-08 via fix --partial --yolo (H subject "Closes #88"): blocked with 0 PRs created!
	code, out, errS = runInProcCLI(reg, wt, "fix", "#88", "--partial", "--yolo", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	if mc.counts["createPR"] != 0 {
		t.Fatalf("fix --partial --yolo with Closes #88 must create 0 PRs")
	}

	// Review Observation #1: old green verify cache without passed RecordedTests + remote merged + stale local tracking ref -> `mdf pr` returns status=merged & 0 reruns!
	runGitDel(t, wt, "push", "origin", "fix/88-yolo-race")
	otherDir := filepath.Join(t.TempDir(), "other")
	runGitDel(t, filepath.Dir(otherDir), "clone", bareDir, otherDir)
	runGitDel(t, otherDir, "config", "--local", "user.name", "Other")
	runGitDel(t, otherDir, "config", "--local", "user.email", "other@example.com")
	runGitDel(t, otherDir, "merge", "--no-ff", "origin/fix/88-yolo-race", "-m", "Remote merge #88")
	runGitDel(t, otherDir, "push", "origin", "v4")
	mergeCommit := runGitDel(t, otherDir, "rev-parse", "HEAD")

	mc.prs = []forge.PullRequest{{
		Number: 880, State: "closed", SameRepo: true, Merged: true, MergeCommitSHA: mergeCommit,
		Title: "Fix 88", Body: "Ref #88", HeadSHA: headOID, HeadRef: "fix/88-yolo-race", BaseRef: "v4",
	}}
	runs2 := readRuns()
	code, out, errS = runInProcCLI(reg, wt, "pr", "--no-watch", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"status": "merged"`) {
		t.Fatalf("already-merged stale-ref pr failed: %d %s %s", code, out, errS)
	}
	if readRuns() != runs2 {
		t.Fatalf("already-merged branch must run 0 tests")
	}
}

func TestWorkItemCLI_InvalidUsageAndSubprocessE2E_N5A10(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	baseDir, repoDir, _ := initDeliveryRepoWithBare(t, "trunk: v4\nmerge_mode: pr\n")
	runGitDel(t, repoDir, "add", ".")
	runGitDel(t, repoDir, "commit", "-m", "chore: init")

	reg := buildTestWorkItemRegistry(nil)
	snap := testutil.SnapshotDir(t, baseDir)
	badCases := [][]string{
		{"jot"},
		{"jot", "--bogus"},
		{"jot", "list"},
		{"jot", "promote", "#1", "--to", "invalid"},
		{"jot", "promote", "#1", "--to", "bug", "--open-review"},
		{"rfc", "#1", "--unknown"},
		{"rfc", "#1", "--finalize", "--publish-round"},
		{"rfc", "#1", "--owner-confirmed"},
		{"prp"},
		{"prp", "bogus"},
		{"tree", "extra"},
		{"tree", "--kind", "invalid"},
		{"fix", "--require-test", "badformat"},
		{"fix", "#1", "#2"},
		{"start", "feat/x", "--issue", ""},
		{"start", "#1", "--issue", "#2"},
		{"close-out", "--close-reason", "bogus"},
		{"close-out", "--duplicate-of", "#2"},
	}
	for _, argv := range badCases {
		code, out, errS := runInProcCLI(reg, repoDir, argv...)
		testutil.AssertExitErrCode(t, code, out, errS, 2, errcode.ErrInvalidUsage)
	}
	testutil.AssertRepoUnchanged(t, baseDir, snap)

	// Subprocess E2E on compiled static binary: help fix + invalid usage + offline recovery
	cfgHome := t.TempDir()
	env := []string{"MDF_CONFIG_HOME=" + cfgHome, "XDG_CONFIG_HOME=" + cfgHome, "HOME=" + cfgHome}
	code, out, errS := runCLIWithEnv(t, bin, repoDir, env, "prp", "bogus")
	testutil.AssertExitErrCode(t, code, out, errS, 2, errcode.ErrInvalidUsage)
	testutil.AssertRepoUnchanged(t, baseDir, snap)

	code, out, errS = runCLIWithEnv(t, bin, repoDir, env, "help", "fix")
	if code != 0 || errS != "" || !strings.Contains(out, "mdf fix") {
		t.Fatalf("subprocess 'mdf help fix' failed: %d %s %s", code, out, errS)
	}
	code, out, errS = runCLIWithEnv(t, bin, repoDir, env, "jot", "--local", "subprocess jot")
	if code != 0 || errS != "" || !strings.Contains(out, `"created_local"`) {
		t.Fatalf("subprocess 'mdf jot --local' failed: %d %s %s", code, out, errS)
	}
}

func TestWorkItemCLI_FlagParsersAndProviderResolution(t *testing.T) {
	t.Parallel()

	// Exercise provider.go remote.origin.url resolution (GitHub URL vs non-GitHub bare URL vs missing origin)
	_, repoGH, _ := initDeliveryRepoWithBare(t, "trunk: v4\nmerge_mode: pr\n")
	runGitDel(t, repoGH, "add", ".")
	runGitDel(t, repoGH, "commit", "-m", "chore: init")
	gitR := gitprobe.ExecGitRunner{}
	execR := forge.OSExecRunner{}

	// No origin -> resolveWorkItemClient returns (nil, "", false, nil); resolvePRClient & resolveCloseOutPRClient fail
	if c, _, has, err := resolveWorkItemClient(workItemDeps{}, gitR, execR, repoGH, repoGH, "", forge.RepoRef{}); err != nil || has || c != nil {
		t.Fatalf("no origin resolveWorkItemClient = (%v, %v, %v)", c, has, err)
	}
	_, err := resolvePRClient(prWatchDeps{}, gitR, execR, repoGH, repoGH, "", forge.RepoRef{})
	testutil.AssertErrCode(t, err, errcode.ErrForgeUnavailable)
	_, err = resolveCloseOutPRClient(prWatchDeps{}, gitR, execR, repoGH, repoGH, "", forge.RepoRef{}, 0)
	testutil.AssertErrCode(t, err, errcode.ErrForgeUnavailable)

	// Non-GitHub remote -> resolveCloseOutPRClient returns (nil, nil) without --pr, errors with --pr
	runGitDel(t, repoGH, "remote", "add", "origin", "/tmp/non-gh-bare.git")
	if c, cErr := resolveCloseOutPRClient(prWatchDeps{}, gitR, execR, repoGH, repoGH, "", forge.RepoRef{}, 0); cErr != nil || c != nil {
		t.Fatalf("non-gh resolveCloseOutPRClient = (%v, %v)", c, cErr)
	}
	_, err = resolveCloseOutPRClient(prWatchDeps{}, gitR, execR, repoGH, repoGH, "", forge.RepoRef{}, 12)
	testutil.AssertErrCode(t, err, errcode.ErrForgeUnavailable)

	// GitHub remote -> all 3 resolvers return *github.Client
	runGitDel(t, repoGH, "remote", "set-url", "origin", "https://github.com/acme-test/synth.git")
	if c, slug, has, wErr := resolveWorkItemClient(workItemDeps{}, gitR, execR, repoGH, repoGH, "", forge.RepoRef{}); wErr != nil || !has || c == nil || slug != "acme-test/synth" {
		t.Fatalf("gh resolveWorkItemClient = (%v, %q, %v, %v)", c, slug, has, wErr)
	}
	if c, pErr := resolvePRClient(prWatchDeps{}, gitR, execR, repoGH, repoGH, "", forge.RepoRef{}); pErr != nil || c == nil {
		t.Fatalf("gh resolvePRClient = (%v, %v)", c, pErr)
	}
	if c, coErr := resolveCloseOutPRClient(prWatchDeps{}, gitR, execR, repoGH, repoGH, "", forge.RepoRef{}, 0); coErr != nil || c == nil {
		t.Fatalf("gh resolveCloseOutPRClient = (%v, %v)", c, coErr)
	}
	// Explicit --repo slug path
	explicitRef, _ := forge.ValidateRepoSlug("acme-test/other")
	if c, slug, has, wErr := resolveWorkItemClient(workItemDeps{}, gitR, execR, repoGH, repoGH, "acme-test/other", explicitRef); wErr != nil || !has || c == nil || slug != "acme-test/other" {
		t.Fatalf("explicit resolveWorkItemClient = (%v, %q, %v, %v)", c, slug, has, wErr)
	}
	if c, coErr := resolveCloseOutPRClient(prWatchDeps{}, gitR, execR, repoGH, repoGH, "acme-test/other", explicitRef, 1); coErr != nil || c == nil {
		t.Fatalf("explicit resolveCloseOutPRClient = (%v, %v)", c, coErr)
	}

	// Inline --flag=val, duplicate flag, and missing-value parser coverage across jot/rfc/tree/fix/start
	bf := filepath.Join(t.TempDir(), "body.md")
	_ = os.WriteFile(bf, []byte("hello"), 0o644)

	if _, err := parseJotArgs([]string{"--body-file=" + bf, "--repo=acme-test/synth", "idea"}); err != nil {
		t.Fatalf("parseJotArgs inline: %v", err)
	}
	if _, err := parseJotArgs([]string{"promote", "#1", "--to=bug", "--title=new", "--dry-run"}); err != nil {
		t.Fatalf("parseJotArgs promote inline: %v", err)
	}
	for _, bad := range [][]string{
		{"--local=true", "x"},
		{"--dry-run=1", "x"},
		{"--local", "--local", "x"},
		{"--body", "a", "--body-file", bf, "x"},
		{"--body-file", "", "x"},
		{"--body"},
		{"promote", "--local", "#1", "--to", "bug"},
		{"promote", "#1", "--to", "bug", "--title", "  "},
		{"list", "--local", "extra"},
		{"list", "--body", "x", "--local"},
		{"list", "--dry-run", "--local"},
		{"--open-review", "x"},
		{"--to", "bug", "x"},
		{"--title", "a", "x"},
	} {
		if _, err := parseJotArgs(bad); err == nil {
			t.Errorf("parseJotArgs(%v) expected error", bad)
		}
	}

	if _, err := parseRFCArgs([]string{"#1", "--reviewers=a,b", "--finalize", "--yolo", "--repo=acme-test/synth"}); err != nil {
		t.Fatalf("parseRFCArgs inline: %v", err)
	}
	for _, bad := range [][]string{
		{},
		{"#1", "#2"},
		{"#1", "--reviewers", "a,"},
		{"#1", "--record-review", ""},
		{"#1", "--publish-round=1"},
		{"#1", "--finalize=1"},
		{"#1", "--owner-confirmed=1"},
		{"#1", "--yolo=1"},
		{"#1", "--adjudication", "@"},
		{"#1", "--revise-body", ""},
		{"#1", "--adjudication", "ok"},
		{"#1", "--record-review", bf, "--record-review", bf},
		{"#1", "--repo", "bad"},
	} {
		if _, err := parseRFCArgs(bad); err == nil {
			t.Errorf("parseRFCArgs(%v) expected error", bad)
		}
	}

	if _, err := parseTreeArgs([]string{"--offline", "--kind=bug", "--repo=acme-test/synth"}); err != nil {
		t.Fatalf("parseTreeArgs inline: %v", err)
	}
	for _, bad := range [][]string{{"--offline=1"}, {"--offline", "--offline"}, {"--kind"}, {"--repo"}, {"--bogus"}} {
		if _, err := parseTreeArgs(bad); err == nil {
			t.Errorf("parseTreeArgs(%v) expected error", bad)
		}
	}

	if _, err := parseFixArgs([]string{"#5", "--branch=fix/5", "--from=v4", "--require-test=a:T", "--partial", "--until=pr", "--once", "--yolo", "--sudo=reason", "--hypothesis=h", "--repo=acme-test/synth"}); err != nil {
		t.Fatalf("parseFixArgs inline: %v", err)
	}
	for _, bad := range [][]string{
		{"--branch"}, {"--from"}, {"--require-test"}, {"--partial=1"}, {"--once=1"}, {"--yolo=1"},
		{"--until", "bogus"}, {"--sudo", "  "}, {"--hypothesis", "  "}, {"--repo", "bad"}, {"--bogus"},
		{"--branch", "a", "--branch", "b"}, {"--partial", "--partial"},
	} {
		if _, err := parseFixArgs(bad); err == nil {
			t.Errorf("parseFixArgs(%v) expected error", bad)
		}
	}

	if _, err := parseStartCLIArgs([]string{"#5", "feat/5", "--from=v4", "--partial", "--require-test=a:T", "--repo=acme-test/synth"}); err != nil {
		t.Fatalf("parseStartCLIArgs inline: %v", err)
	}
	for _, bad := range [][]string{
		{}, {"#1", "b1", "b2"}, {"b1", "b2"}, {"--partial", "--partial", "b1"},
		{"--require-test"}, {"--repo"}, {"--repo", "acme-test/synth", "--repo", "acme-test/synth", "b1"},
	} {
		if _, err := parseStartCLIArgs(bad); err == nil {
			t.Errorf("parseStartCLIArgs(%v) expected error", bad)
		}
	}
}

func TestWorkItemCLI_RequiredTestsUnifiedAndJUnitExitZero_170(t *testing.T) {
	t.Parallel()

	newReg := func() *Registry {
		r := buildTestWorkItemRegistry(newInMemForgeClient(nil))
		r.Register(Command{Name: "status", Group: "core", Summary: "status", Usage: "mdf status", Run: runStatus})
		r.Register(newNextCommand(prWatchDeps{Runner: forge.OSExecRunner{}, Git: gitprobe.ExecGitRunner{}, Clock: pr.RealClock{}}))
		return r
	}

	// V1 CLI: green cache -> exit 0 with unmentioned JUnit failure -> verify fails, cache overwritten, status/merge/pr block -> recovery.
	t.Run("V1_junit_exit0_cli_blocks_delivery", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		junitModeFile := filepath.Join(tmp, "junit-mode")
		_ = os.WriteFile(junitModeFile, []byte("pass"), 0o644)
		scriptPath := filepath.Join(tmp, "run-test.sh")
		script := fmt.Sprintf(`#!/bin/sh
mode=$(cat %q)
if [ "$mode" = "pass" ]; then
  cat > "$MDF_JUNIT_XML" <<'EOF'
<testsuite name="pkg/app" tests="1" failures="0" errors="0"><testcase classname="pkg/app" name="TestReq"/></testsuite>
EOF
else
  cat > "$MDF_JUNIT_XML" <<'EOF'
<testsuite name="pkg/app" tests="2" failures="1" errors="0"><testcase classname="pkg/app" name="TestReq"/><testcase classname="pkg/app" name="TestOther"><failure message="boom"/></testcase></testsuite>
EOF
fi
exit 0
`, junitModeFile)
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		cfgYAML := fmt.Sprintf("trunk: v4\nmerge_mode: local\nmodules:\n  app:\n    path: pkg/app\n    docs: none\n    test_cmd: \"sh %s\"\n", scriptPath)
		baseDir, repoDir, _ := initDeliveryRepoWithBare(t, cfgYAML)
		writeFileDel(t, repoDir, "pkg/app/app.go", "package app\n")
		runGitDel(t, repoDir, "add", ".")
		runGitDel(t, repoDir, "commit", "-m", "chore: base")
		runGitDel(t, repoDir, "checkout", "-b", "feat/v1-junit")
		writeFileDel(t, repoDir, "pkg/app/app.go", "package app\n// 1\n")
		runGitDel(t, repoDir, "add", ".")
		runGitDel(t, repoDir, "commit", "-m", "fix: app")

		reg := newReg()
		passAllThreeInProc(t, reg, repoDir)

		// Inject exit-0 JUnit failure for unmentioned TestOther.
		_ = os.WriteFile(junitModeFile, []byte("fail"), 0o644)
		code, vOut, vErr := runInProcCLI(reg, repoDir, "verify", "--no-cache", "--require-test", "app:TestReq")
		assertVerifyFailJSON(t, code, vOut, vErr, "junit_report_failed")

		// status shows pending; merge --dry-run blocks with ERR_DELIVERY_BLOCKED and zero side effects.
		snap := testutil.SnapshotDir(t, baseDir)
		code, sOut, sErr := runInProcCLI(reg, repoDir, "status")
		if code != 0 || sErr != "" || !strings.Contains(sOut, `"status": "pending"`) {
			t.Fatalf("expected pending status after junit fail: code=%d out=%s err=%s", code, sOut, sErr)
		}
		code, mOut, mErr := runInProcCLI(reg, repoDir, "merge", "--dry-run")
		testutil.AssertExitErrCode(t, code, mOut, mErr, 1, errcode.ErrDeliveryBlocked)
		testutil.AssertRepoUnchanged(t, baseDir, snap)

		// Recovery: green JUnit restores verify, status, and merge --dry-run.
		_ = os.WriteFile(junitModeFile, []byte("pass"), 0o644)
		passAllThreeInProc(t, reg, repoDir)
		code, mOut, mErr = runInProcCLI(reg, repoDir, "merge", "--dry-run")
		if code != 0 || mErr != "" || !strings.Contains(mOut, `"status": "dry_run"`) {
			t.Fatalf("recovery merge --dry-run failed: code=%d out=%s err=%s", code, mOut, mErr)
		}
	})

	// V3, V4, V5, V7: empty code diff + old cache missing collection + single backfill + stop repeat dispatch + single-shot --require-test.
	t.Run("V3_V4_V5_V7_unified_required_tests", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		appCountFile := filepath.Join(tmp, "app-runs.log")
		libCountFile := filepath.Join(tmp, "lib-runs.log")
		cfgYAML := `trunk: v4
merge_mode: local
source_roots:
  - pkg
modules:
  app:
    path: pkg/app
    docs: none
    test_cmd: "go test ./pkg/app"
  lib:
    path: pkg/lib
    docs: none
    test_cmd: "go test ./pkg/lib"
`
		baseDir, repoDir, _ := initDeliveryRepoWithBare(t, cfgYAML)
		writeFileDel(t, repoDir, "go.mod", "module example.com/u170\n\ngo 1.23\n")
		writeFileDel(t, repoDir, "pkg/app/app.go", "package app\n")
		writeFileDel(t, repoDir, "pkg/app/app_test.go", fmt.Sprintf(`package app

import (
	"os"
	"testing"
)

func TestReq(t *testing.T) {
	if f, err := os.OpenFile(%q, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		_, _ = f.WriteString("run\n")
		_ = f.Close()
	}
}
func TestSkip(t *testing.T) { t.Skip("not fixed yet") }
`, appCountFile))
		writeFileDel(t, repoDir, "pkg/lib/lib.go", "package lib\n")
		writeFileDel(t, repoDir, "pkg/lib/lib_test.go", fmt.Sprintf(`package lib

import (
	"os"
	"testing"
)

func TestLib(t *testing.T) {
	if f, err := os.OpenFile(%q, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		_, _ = f.WriteString("run\n")
		_ = f.Close()
	}
}
`, libCountFile))
		runGitDel(t, repoDir, "add", ".")
		runGitDel(t, repoDir, "commit", "-m", "chore: base")
		runGitDel(t, repoDir, "checkout", "-b", "fix/170-docs")
		writeFileDel(t, repoDir, "docs/note.md", "# Note\n")
		runGitDel(t, repoDir, "add", ".")
		runGitDel(t, repoDir, "commit", "-m", "docs: note only")

		countRuns := func(p string) int {
			b, _ := os.ReadFile(p)
			return strings.Count(string(b), "run\n")
		}
		reg := newReg()

		// V7: docs-only commit with NO required tests -> empty verify scope, 0 dispatches.
		code, sOut, sErr := runInProcCLI(reg, repoDir, "status")
		if code != 0 || sErr != "" || !strings.Contains(sOut, `"status": "empty"`) {
			t.Fatalf("V7 expected empty verify status: code=%d out=%s err=%s", code, sOut, sErr)
		}
		code, vOut, vErr := runInProcCLI(reg, repoDir, "verify")
		if code != 0 || vErr != "" || !strings.Contains(vOut, `"empty_scope": true`) {
			t.Fatalf("V7 expected empty verify: code=%d out=%s err=%s", code, vOut, vErr)
		}
		if countRuns(appCountFile) != 0 || countRuns(libCountFile) != 0 {
			t.Fatalf("V7 docs-only with no required tests must dispatch 0 tests")
		}

		// Seed old green cache for app & lib (no RecordedTests).
		code, out, errS := runInProcCLI(reg, repoDir, "verify", "--module", "app", "--module", "lib")
		if code != 0 || errS != "" {
			t.Fatalf("seed green cache: code=%d out=%s err=%s", code, out, errS)
		}
		if countRuns(appCountFile) != 1 || countRuns(libCountFile) != 1 {
			t.Fatalf("seed expected app=1 lib=1, got app=%d lib=%d", countRuns(appCountFile), countRuns(libCountFile))
		}

		// V5: single-shot --require-test app:TestSkip fails verify, does NOT lock subsequent plain status/merge --dry-run,
		// and DOES block merge --dry-run --require-test app:TestSkip with 0 dispatches.
		code, vOut, vErr = runInProcCLI(reg, repoDir, "verify", "--require-test", "app:TestSkip")
		assertVerifyFailJSON(t, code, vOut, vErr, "required_tests_unmet")
		appAfterV5 := countRuns(appCountFile)
		code, sOut, sErr = runInProcCLI(reg, repoDir, "status")
		if code != 0 || sErr != "" || !strings.Contains(sOut, `"status": "empty"`) {
			t.Fatalf("V5 plain status must stay unaffected: code=%d out=%s err=%s", code, sOut, sErr)
		}
		code, mOut, mErr := runInProcCLI(reg, repoDir, "merge", "--dry-run")
		if code != 0 || mErr != "" || !strings.Contains(mOut, `"status": "dry_run"`) {
			t.Fatalf("V5 plain merge --dry-run must stay unaffected: code=%d out=%s err=%s", code, mOut, mErr)
		}
		snap := testutil.SnapshotDir(t, baseDir)
		code, mOut, mErr = runInProcCLI(reg, repoDir, "merge", "--dry-run", "--require-test", "app:TestSkip")
		testutil.AssertExitErrCode(t, code, mOut, mErr, 1, workitem.ErrWorkItemBlocked)
		if countRuns(appCountFile) != appAfterV5 {
			t.Fatalf("V5 blocked merge --dry-run must dispatch 0 tests")
		}
		testutil.AssertRepoUnchanged(t, baseDir, snap)

		// V3: bind app:TestReq (not recorded in cache yet) -> status pending (0 dispatch), merge --dry-run blocked (0 dispatch),
		// single deliver --once dispatches ONLY app once (lib 0 dispatches) and passes!
		repo, err := gitprobe.DiscoverRepo(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		slug := deriveDeliverySlug("fix/170-docs")
		if err := workitem.WriteDeliveryBinding(repo.CommonDir, slug, workitem.DeliveryBinding{
			ItemID:          "#170",
			Kind:            forge.KindBug,
			Title:           "[Bug] docs+req",
			RegressionSpecs: []workitem.RegressionSpec{{Module: "app", Test: "TestReq"}},
		}); err != nil {
			t.Fatal(err)
		}
		appBeforeV3 := countRuns(appCountFile)
		libBeforeV3 := countRuns(libCountFile)
		snap = testutil.SnapshotDir(t, baseDir)
		code, sOut, sErr = runInProcCLI(reg, repoDir, "status")
		if code != 0 || sErr != "" || !strings.Contains(sOut, `"required_tests_not_recorded"`) || !strings.Contains(sOut, `"next_stage": "verify"`) {
			t.Fatalf("V3 status expected required_tests_not_recorded: code=%d out=%s err=%s", code, sOut, sErr)
		}
		code, mOut, mErr = runInProcCLI(reg, repoDir, "merge", "--dry-run")
		testutil.AssertExitErrCode(t, code, mOut, mErr, 1, workitem.ErrWorkItemBlocked)
		if countRuns(appCountFile) != appBeforeV3 || countRuns(libCountFile) != libBeforeV3 {
			t.Fatalf("V3 read-only status/merge --dry-run must dispatch 0 tests")
		}
		testutil.AssertRepoUnchanged(t, baseDir, snap)

		code, dOut, dErr := runInProcCLI(reg, repoDir, "deliver", "--once")
		if code != 0 || dErr != "" {
			t.Fatalf("V3 deliver --once backfill failed: code=%d out=%s err=%s", code, dOut, dErr)
		}
		var v3Env struct {
			Data struct {
				Verify struct {
					DispatchedCommands int        `json:"dispatched_commands"`
					Waves              [][]string `json:"waves"`
				} `json:"verify"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(dOut), &v3Env); err != nil {
			t.Fatalf("V3 parse deliver output: %v out=%s", err, dOut)
		}
		if v3Env.Data.Verify.DispatchedCommands != 1 || len(v3Env.Data.Verify.Waves) != 1 || len(v3Env.Data.Verify.Waves[0]) != 1 || v3Env.Data.Verify.Waves[0][0] != "app" {
			t.Fatalf("V3 deliver must dispatch ONLY app once (lib 0), got verify=%+v out=%s", v3Env.Data.Verify, dOut)
		}
		if countRuns(libCountFile)-libBeforeV3 != 0 {
			t.Fatalf("V3 deliver must not run lib, got +lib=%d", countRuns(libCountFile)-libBeforeV3)
		}

		// V4: bind app:TestSkip on a new commit (so old recorded TestSkip is cleared by InputDigest change)
		// -> status pending (not_recorded) -> single deliver dispatches ONCE and stops with ERR_WORKITEM_BLOCKED
		// -> repeat status shows blocked (required_tests_unmet) -> repeat deliver/next/merge --dry-run ALL 0 dispatches & 0 writes!
		writeFileDel(t, repoDir, "pkg/app/app.go", "package app\n\nfunc V() int { return 2 }\n")
		runGitDel(t, repoDir, "add", ".")
		runGitDel(t, repoDir, "commit", "-m", "fix: app change")
		if err := workitem.WriteDeliveryBinding(repo.CommonDir, slug, workitem.DeliveryBinding{
			ItemID:          "#170",
			Kind:            forge.KindBug,
			Title:           "[Bug] skipped",
			RegressionSpecs: []workitem.RegressionSpec{{Module: "app", Test: "TestSkip"}},
		}); err != nil {
			t.Fatal(err)
		}
		appBeforeV4 := countRuns(appCountFile)
		code, dOut, dErr = runInProcCLI(reg, repoDir, "deliver")
		testutil.AssertExitErrCode(t, code, dOut, dErr, 1, workitem.ErrWorkItemBlocked)
		if !strings.Contains(dErr, "app:TestSkip (skipped)") {
			t.Fatalf("V4 expected app:TestSkip (skipped) in error, got %q", dErr)
		}
		if countRuns(appCountFile)-appBeforeV4 != 1 {
			t.Fatalf("V4 first deliver must dispatch app exactly once, got +%d", countRuns(appCountFile)-appBeforeV4)
		}

		snap = testutil.SnapshotDir(t, baseDir)
		code, sOut, sErr = runInProcCLI(reg, repoDir, "status")
		if code != 0 || sErr != "" || !strings.Contains(sOut, `"status": "blocked"`) || !strings.Contains(sOut, `"required_tests_unmet"`) {
			t.Fatalf("V4 status expected blocked/required_tests_unmet: code=%d out=%s err=%s", code, sOut, sErr)
		}
		code, dOut, dErr = runInProcCLI(reg, repoDir, "deliver")
		testutil.AssertExitErrCode(t, code, dOut, dErr, 1, workitem.ErrWorkItemBlocked)
		code, nOut, nErr := runInProcCLI(reg, repoDir, "next")
		testutil.AssertExitErrCode(t, code, nOut, nErr, 1, workitem.ErrWorkItemBlocked)
		code, mOut, mErr = runInProcCLI(reg, repoDir, "merge", "--dry-run")
		testutil.AssertExitErrCode(t, code, mOut, mErr, 1, workitem.ErrWorkItemBlocked)
		if countRuns(appCountFile)-appBeforeV4 != 1 {
			t.Fatalf("V4 repeat deliver/next/merge must dispatch 0 extra tests, got total +%d", countRuns(appCountFile)-appBeforeV4)
		}
		testutil.AssertRepoUnchanged(t, baseDir, snap)

		// Recovery: unskip TestSkip and commit -> InputDigest changes -> deliver runs once and succeeds!
		writeFileDel(t, repoDir, "pkg/app/app_test.go", fmt.Sprintf(`package app

import (
	"os"
	"testing"
)

func TestReq(t *testing.T) {}
func TestSkip(t *testing.T) {
	if f, err := os.OpenFile(%q, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		_, _ = f.WriteString("run\n")
		_ = f.Close()
	}
}
`, appCountFile))
		runGitDel(t, repoDir, "add", ".")
		runGitDel(t, repoDir, "commit", "-m", "test: unskip TestSkip")
		appBeforeRec := countRuns(appCountFile)
		code, dOut, dErr = runInProcCLI(reg, repoDir, "deliver", "--once")
		if code != 0 || dErr != "" {
			t.Fatalf("V4 recovery deliver --once failed: code=%d out=%s err=%s", code, dOut, dErr)
		}
		if countRuns(appCountFile)-appBeforeRec != 1 {
			t.Fatalf("V4 recovery must dispatch app once, got +%d", countRuns(appCountFile)-appBeforeRec)
		}
	})

	// P2-3 CLI: bound required test actually fails (exit 0 + JUnit failure) -> deliver & status both report app:TestReq (failed), never not_recorded.
	t.Run("P2_failed_required_test_status_and_deliver", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		junitModeFile := filepath.Join(tmp, "mode")
		_ = os.WriteFile(junitModeFile, []byte("fail"), 0o644)
		scriptPath := filepath.Join(tmp, "run.sh")
		script := fmt.Sprintf(`#!/bin/sh
mode=$(cat %q)
if [ "$mode" = "fail" ]; then
  cat > "$MDF_JUNIT_XML" <<'EOF'
<testsuite name="pkg/app" tests="1" failures="1" errors="0"><testcase classname="pkg/app" name="TestReq"><failure message="boom"/></testcase></testsuite>
EOF
else
  cat > "$MDF_JUNIT_XML" <<'EOF'
<testsuite name="pkg/app" tests="1" failures="0" errors="0"><testcase classname="pkg/app" name="TestReq"/></testsuite>
EOF
fi
exit 0
`, junitModeFile)
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		cfgYAML := fmt.Sprintf("trunk: v4\nmerge_mode: local\nmodules:\n  app:\n    path: pkg/app\n    docs: none\n    test_cmd: \"sh %s\"\n", scriptPath)
		_, repoDir, _ := initDeliveryRepoWithBare(t, cfgYAML)
		writeFileDel(t, repoDir, "pkg/app/app.go", "package app\n")
		runGitDel(t, repoDir, "add", ".")
		runGitDel(t, repoDir, "commit", "-m", "chore: base")
		runGitDel(t, repoDir, "checkout", "-b", "fix/170-reqfail")
		writeFileDel(t, repoDir, "pkg/app/app.go", "package app\n// 1\n")
		runGitDel(t, repoDir, "add", ".")
		runGitDel(t, repoDir, "commit", "-m", "fix: app")

		repo, err := gitprobe.DiscoverRepo(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := workitem.WriteDeliveryBinding(repo.CommonDir, deriveDeliverySlug("fix/170-reqfail"), workitem.DeliveryBinding{
			ItemID:          "#170",
			Kind:            forge.KindBug,
			Title:           "[Bug] reqfail",
			RegressionSpecs: []workitem.RegressionSpec{{Module: "app", Test: "TestReq"}},
		}); err != nil {
			t.Fatal(err)
		}
		reg := newReg()
		code, dOut, dErr := runInProcCLI(reg, repoDir, "deliver", "--once")
		if code != 1 || dOut != "" || !strings.HasPrefix(dErr, "mdf: [ERR_VERIFY_FAILED]") || !strings.Contains(dErr, "app:TestReq (failed)") {
			t.Fatalf("expected deliver to report app:TestReq (failed): code=%d out=%q err=%q", code, dOut, dErr)
		}
		code, sOut, sErr := runInProcCLI(reg, repoDir, "status")
		if code != 0 || sErr != "" || !strings.Contains(sOut, `"status": "failed"`) || !strings.Contains(sOut, `"TestReq"`) || strings.Contains(sOut, `"not_recorded"`) {
			t.Fatalf("expected status to report TestReq failed (never not_recorded): code=%d out=%s err=%s", code, sOut, sErr)
		}
		// Recovery: TestReq passes and deliver --once succeeds.
		_ = os.WriteFile(junitModeFile, []byte("pass"), 0o644)
		code, dOut, dErr = runInProcCLI(reg, repoDir, "deliver", "--once")
		if code != 0 || dErr != "" {
			t.Fatalf("recovery deliver --once failed: code=%d out=%s err=%s", code, dOut, dErr)
		}
	})
}

func TestWorkItemCLI_BindingLossFailClosedCustomFixAndDupPkg_177(t *testing.T) {
	t.Parallel()

	passAllCRFA := func(t *testing.T, reg *Registry, dir string) {
		t.Helper()
		code, crOut, errS := runInProcCLI(reg, dir, "cr")
		if code != 0 || errS != "" {
			t.Fatalf("cr: %d %s %s", code, crOut, errS)
		}
		var crEnv struct {
			Data struct {
				CodeDigest string `json:"code_digest"`
			} `json:"data"`
		}
		_ = json.Unmarshal([]byte(crOut), &crEnv)
		recFile := filepath.Join(t.TempDir(), "cr.json")
		_ = os.WriteFile(recFile, []byte(fmt.Sprintf(`{"code_digest":%q,"findings":[]}`, crEnv.Data.CodeDigest)), 0o644)
		if code, out, errS := runInProcCLI(reg, dir, "cr", "--record", recFile); code != 0 || errS != "" {
			t.Fatalf("cr --record: %d %s %s", code, out, errS)
		}
		if code, out, errS := runInProcCLI(reg, dir, "fa", "--record-clean"); code != 0 || errS != "" {
			t.Fatalf("fa --record-clean: %d %s %s", code, out, errS)
		}
	}

	// Scenario 1 + 6 + 8: Standard branch & two-pkg TestDup, deleted <slug>.json, fail-closed on Forge error/truncation, recovery, and already-merged shortcut.
	t.Run("standard_deleted_binding_fail_closed_dup_pkg_and_controls", func(t *testing.T) {
		t.Parallel()
		cfgYAML := "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nmodules:\n  app:\n    paths:\n      - pkg/a\n      - pkg/b\n    docs: none\n    test_cmd: \"go test ./pkg/...\"\n"
		baseDir, repoDir, bareDir := initDeliveryRepoWithBare(t, cfgYAML)
		writeFileDel(t, repoDir, "go.mod", "module example.org/dup\n\ngo 1.23\n")
		writeFileDel(t, repoDir, "pkg/a/a.go", "package a\n")
		writeFileDel(t, repoDir, "pkg/a/a_test.go", "package a\nimport \"testing\"\nfunc TestDup(t *testing.T) {}\n")
		writeFileDel(t, repoDir, "pkg/b/b.go", "package b\n")
		writeFileDel(t, repoDir, "pkg/b/b_test.go", "package b\nimport \"testing\"\nfunc TestDup(t *testing.T) {}\n")
		runGitDel(t, repoDir, "add", ".")
		runGitDel(t, repoDir, "commit", "-m", "chore: init")
		runGitDel(t, repoDir, "remote", "add", "origin", bareDir)
		runGitDel(t, repoDir, "push", "-u", "origin", "v4")

		mc := newInMemForgeClient(map[string]forge.WorkItem{
			"#88": {ID: "#88", Number: 88, Title: "[Bug] dup pkg", Body: "Regression: app:pkg/a/a_test.go::TestDup\n", State: "open", Kind: forge.KindBug, IssueType: "Bug", Status: forge.StatusBacklog},
		})
		reg := buildTestWorkItemRegistry(mc)

		code, out, errS := runInProcCLI(reg, repoDir, "fix", "#88", "--once", "--repo", "acme-test/synth")
		if code != 0 || errS != "" {
			t.Fatalf("fix #88 start: %d %s %s", code, out, errS)
		}
		wt := filepath.Join(baseDir, "repo-worktrees", "fix-88-dup-pkg")
		writeFileDel(t, wt, "pkg/a/a.go", "package a\n// fixed\n")
		runGitDel(t, wt, "add", ".")
		runGitDel(t, wt, "commit", "-m", "fix: dup pkg")
		headOID := runGitDel(t, wt, "rev-parse", "HEAD")

		// Run full suite verify (with binding active, so RecordedTests is captured) + cr + fa.
		if code, out, errS := runInProcCLI(reg, wt, "verify", "--no-cache"); code != 0 || errS != "" {
			t.Fatalf("verify: %d %s %s", code, out, errS)
		}
		passAllCRFA(t, reg, wt)

		// Control: with binding present, pr --dry-run makes 0 GetWorkItem calls!
		mc.counts["getWorkItem"] = 0
		code, out, errS = runInProcCLI(reg, wt, "pr", "--dry-run", "--repo", "acme-test/synth")
		if code != 0 || errS != "" || mc.counts["getWorkItem"] != 0 {
			t.Fatalf("expected pr --dry-run with binding to succeed with 0 GetWorkItem calls: code=%d gets=%d out=%s err=%s", code, mc.counts["getWorkItem"], out, errS)
		}

		// Delete <slug>.json to simulate lost local delivery binding, then re-run ordinary verify/cr/fa
		// (leaving no "workitem" section so ModeGateH passes and checkWorkItemBeforeWrite must guard pre-write).
		repo, err := gitprobe.DiscoverRepo(wt)
		if err != nil {
			t.Fatal(err)
		}
		bindingPath := filepath.Join(repo.CommonDir, "mdf", "deliveries", deriveDeliverySlug("fix/88-dup-pkg")+".json")
		if err := os.Remove(bindingPath); err != nil {
			t.Fatal(err)
		}
		if code, out, errS := runInProcCLI(reg, wt, "verify", "--no-cache"); code != 0 || errS != "" {
			t.Fatalf("ordinary verify after deleted binding: %d %s %s", code, out, errS)
		}
		passAllCRFA(t, reg, wt)

		// Fail-closed on Forge read error AND SyncPaginationIncomplete (with nil err).
		for _, tc := range []struct {
			name     string
			truncErr bool
			syncInc  bool
		}{
			{name: "read_error", truncErr: true},
			{name: "sync_incomplete_nil_err", syncInc: true},
		} {
			mc.truncateBlockedBy = tc.truncErr
			mc.getSyncIncomplete = tc.syncInc
			snap := testutil.SnapshotDir(t, baseDir)
			for _, cmdArgs := range [][]string{
				{"pr", "--dry-run", "--repo", "acme-test/synth"},
				{"pr", "--no-watch", "--repo", "acme-test/synth"},
				{"merge", "--dry-run", "--repo", "acme-test/synth"},
				{"deliver", "--yolo", "--repo", "acme-test/synth"},
			} {
				code, out, errS = runInProcCLI(reg, wt, cmdArgs...)
				testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
				if !strings.Contains(errS, "#88") || !strings.Contains(errS, "mdf fix '#88'") {
					t.Errorf("[%s %v] error must reference #88 and mdf fix recovery cmd, got %q", tc.name, cmdArgs, errS)
				}
			}
			if mc.counts["createPR"] != 0 {
				t.Fatalf("[%s] fail-closed must create 0 PRs", tc.name)
			}
			testutil.AssertRepoUnchanged(t, baseDir, snap)
		}
		mc.truncateBlockedBy = false
		mc.getSyncIncomplete = false

		// Control: remote already merged + deleted binding + Forge GetWorkItem failure -> still short-circuits to status=merged!
		otherDir := filepath.Join(t.TempDir(), "other")
		runGitDel(t, wt, "push", "origin", "fix/88-dup-pkg")
		runGitDel(t, filepath.Dir(otherDir), "clone", bareDir, otherDir)
		runGitDel(t, otherDir, "config", "--local", "user.name", "Other")
		runGitDel(t, otherDir, "config", "--local", "user.email", "other@example.com")
		runGitDel(t, otherDir, "merge", "--no-ff", "origin/fix/88-dup-pkg", "-m", "Remote merge #88")
		runGitDel(t, otherDir, "push", "origin", "v4")
		mergeCommit := runGitDel(t, otherDir, "rev-parse", "HEAD")
		mc.prs = []forge.PullRequest{{
			Number: 881, State: "closed", SameRepo: true, Merged: true, MergeCommitSHA: mergeCommit,
			Title: "Fix 88", Body: "Ref #88", HeadSHA: headOID, HeadRef: "fix/88-dup-pkg", BaseRef: "v4",
		}}
		mc.truncateBlockedBy = true
		code, out, errS = runInProcCLI(reg, wt, "pr", "--no-watch", "--repo", "acme-test/synth")
		if code != 0 || errS != "" || !strings.Contains(out, `"status": "merged"`) {
			t.Fatalf("already-merged with deleted binding and Forge read error must short-circuit to merged: code=%d out=%s err=%s", code, out, errS)
		}
		// Review-1 Finding 4: bare `mdf fix --once --yolo` and `mdf fix --once` must also short-circuit without GetWorkItem or ERR_WORKITEM_BLOCKED.
		mc.counts["getWorkItem"] = 0
		code, out, errS = runInProcCLI(reg, wt, "fix", "--once", "--yolo", "--repo", "acme-test/synth")
		if code != 0 || errS != "" || !strings.Contains(out, `"status": "already_merged"`) {
			t.Fatalf("already-merged bare fix --once --yolo must short-circuit to already_merged: code=%d out=%s err=%s", code, out, errS)
		}
		code, out, errS = runInProcCLI(reg, wt, "fix", "--once", "--repo", "acme-test/synth")
		if code != 0 || errS != "" || !strings.Contains(out, `"status": "awaiting_confirmation"`) {
			t.Fatalf("already-merged bare fix --once must short-circuit to awaiting_confirmation: code=%d out=%s err=%s", code, out, errS)
		}
		if mc.counts["getWorkItem"] != 0 {
			t.Fatalf("already-merged bare fix must make 0 GetWorkItem calls, got %d", mc.counts["getWorkItem"])
		}
		// Review-3 Finding 1: Git-only already-merged (no matching PR) with deleted binding and stale tracking ref
		// must also short-circuit to already_merged with 0 GetWorkItem calls (both no-PR truncated Forge & nil client).
		mc.prs = nil
		mc.counts["getWorkItem"] = 0
		code, out, errS = runInProcCLI(reg, wt, "fix", "--once", "--yolo", "--repo", "acme-test/synth")
		if code != 0 || errS != "" || !strings.Contains(out, `"status": "already_merged"`) {
			t.Fatalf("Git-only merged bare fix --once --yolo with truncated issue must short-circuit to already_merged: code=%d out=%s err=%s", code, out, errS)
		}
		if mc.counts["getWorkItem"] != 0 {
			t.Fatalf("Git-only merged bare fix must make 0 GetWorkItem calls, got %d", mc.counts["getWorkItem"])
		}
		mc.truncateBlockedBy = false
		mc.prs = nil

		// Two-pkg TestDup: only pkg/b passes (pkg/a skipped) with deleted binding -> pr --no-watch must block (0 PRs, #103 zero side effects)!
		writeFileDel(t, wt, "pkg/a/a_test.go", "package a\nimport \"testing\"\nfunc TestDup(t *testing.T) { t.Skip(\"skip a\") }\n")
		runGitDel(t, wt, "add", ".")
		runGitDel(t, wt, "commit", "-m", "test: only pkg/b passes")
		if code, out, errS := runInProcCLI(reg, wt, "verify", "--no-cache"); code != 0 || errS != "" {
			t.Fatalf("verify go only pkg/b: %d %s %s", code, out, errS)
		}
		passAllCRFA(t, reg, wt)
		// Run `verify --no-cache --require-test app:pkg/a/a_test.go::TestDup` -> must fail (pkg/a skipped, even though pkg/b passed!).
		code, vOut, vErr := runInProcCLI(reg, wt, "verify", "--no-cache", "--require-test", "app:pkg/a/a_test.go::TestDup")
		assertVerifyFailJSON(t, code, vOut, vErr, "required_tests_unmet")
		snapDup := testutil.SnapshotDir(t, baseDir)
		code, out, errS = runInProcCLI(reg, wt, "pr", "--no-watch", "--repo", "acme-test/synth")
		testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
		if mc.counts["createPR"] != 0 {
			t.Fatalf("only pkg/b TestDup passing must create 0 PRs")
		}
		testutil.AssertRepoUnchanged(t, baseDir, snapDup)
		// Now fix pkg/a TestDup, commit, verify full suite + cr + fa, then `pr --no-watch` succeeds!
		writeFileDel(t, wt, "pkg/a/a_test.go", "package a\nimport \"testing\"\nfunc TestDup(t *testing.T) {}\n")
		runGitDel(t, wt, "add", ".")
		runGitDel(t, wt, "commit", "-m", "test: fix pkg/a TestDup")
		if code, out, errS := runInProcCLI(reg, wt, "verify", "--no-cache", "--require-test", "app:pkg/a/a_test.go::TestDup"); code != 0 || errS != "" {
			t.Fatalf("verify pkg/a fixed failed: %d %s %s", code, out, errS)
		}
		passAllCRFA(t, reg, wt)
		code, out, errS = runInProcCLI(reg, wt, "pr", "--no-watch", "--repo", "acme-test/synth")
		if code != 0 || errS != "" || mc.counts["createPR"] != 1 {
			t.Fatalf("expected pr --no-watch to succeed once pkg/a TestDup passes: code=%d out=%s err=%s prs=%d", code, out, errS, mc.counts["createPR"])
		}
	})

	// Scenario 2 & 3 & 5 & 8: Custom branch unique ref in-place recovery, multi-candidate refusal, [FINAL]/blocked readiness, corrupt Regression: line, and controls.
	t.Run("custom_branch_inplace_recovery_multicand_and_controls", func(t *testing.T) {
		t.Parallel()
		cfgYAML := "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nmodules:\n  app:\n    path: pkg/a\n    docs: none\n    test_cmd: \"sh -c true\"\n"
		baseDir, repoDir, bareDir := initDeliveryRepoWithBare(t, cfgYAML)
		writeFileDel(t, repoDir, "pkg/a/a.txt", "v1\n")
		runGitDel(t, repoDir, "add", ".")
		runGitDel(t, repoDir, "commit", "-m", "chore: init")
		runGitDel(t, repoDir, "remote", "add", "origin", bareDir)
		runGitDel(t, repoDir, "push", "-u", "origin", "v4")

		// Create custom delivery branch with unique Ref #88.
		runGitDel(t, repoDir, "checkout", "-b", "custom/repair")
		writeFileDel(t, repoDir, "pkg/a/a.txt", "v2\n")
		runGitDel(t, repoDir, "add", ".")
		runGitDel(t, repoDir, "commit", "-m", "fix: repair Ref #88")

		mc := newInMemForgeClient(map[string]forge.WorkItem{
			"#88": {ID: "#88", Number: 88, Title: "[Bug] custom", Body: "No regression declared", State: "open", Kind: forge.KindBug, IssueType: "Bug", Status: forge.StatusBacklog},
			"#89": {ID: "#89", Number: 89, Title: "[Bug] other", Body: "", State: "open", Kind: forge.KindBug, IssueType: "Bug", Status: forge.StatusBacklog},
		})
		reg := buildTestWorkItemRegistry(mc)

		// Corrupt Regression: line blocks fix with original line quoted & zero side effects.
		it88 := mc.issues["#88"]
		it88.Body = "Regression: app:test_x[1, 2]\n"
		mc.issues["#88"] = it88
		snap := testutil.SnapshotDir(t, baseDir)
		code, out, errS := runInProcCLI(reg, repoDir, "fix", "#88", "--once", "--repo", "acme-test/synth")
		testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
		if !strings.Contains(errS, "Regression: app:test_x[1, 2]") {
			t.Fatalf("expected corrupt line quoted in error, got %q", errS)
		}
		testutil.AssertRepoUnchanged(t, baseDir, snap)

		// [FINAL] non-bug item on custom branch must fail ValidateStartReadiness (not parse error).
		it88.Title = "[FINAL] not a bug"
		it88.Kind = forge.KindPRP
		mc.issues["#88"] = it88
		snap = testutil.SnapshotDir(t, baseDir)
		code, out, errS = runInProcCLI(reg, repoDir, "fix", "#88", "--once", "--repo", "acme-test/synth")
		testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
		if !strings.Contains(errS, "requires a [Bug]") {
			t.Fatalf("expected [Bug] readiness error before Regression parse, got %q", errS)
		}
		testutil.AssertRepoUnchanged(t, baseDir, snap)

		// Blocked [Bug] must also be refused with zero new worktree.
		it88.Title = "[Bug] custom"
		it88.Kind = forge.KindBug
		it88.Body = ""
		it88.BlockedBy = []forge.BlockerRef{{ID: "#89", Number: 89, State: "open"}}
		it88.DependencyState = forge.DepBlocked
		mc.issues["#88"] = it88
		snap = testutil.SnapshotDir(t, baseDir)
		code, out, errS = runInProcCLI(reg, repoDir, "fix", "#88", "--once", "--repo", "acme-test/synth")
		testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
		testutil.AssertRepoUnchanged(t, baseDir, snap)

		// Restore legal open unblocked [Bug] without Regression:.
		it88.BlockedBy = nil
		it88.DependencyState = forge.DepClear
		mc.issues["#88"] = it88

		// Multi-candidate HEAD commit must refuse to guess (both `mdf fix #88` and bare `mdf fix`),
		// including when origin/v4 has unrelated new commits (zero fetch / zero .git writes!).
		otherDir := filepath.Join(t.TempDir(), "other_adv")
		runGitDel(t, filepath.Dir(otherDir), "clone", bareDir, otherDir)
		runGitDel(t, otherDir, "config", "--local", "user.name", "Other")
		runGitDel(t, otherDir, "config", "--local", "user.email", "other@example.com")
		writeFileDel(t, otherDir, "unrelated.txt", "advance v4\n")
		runGitDel(t, otherDir, "add", ".")
		runGitDel(t, otherDir, "commit", "-m", "chore: unrelated advance on v4")
		runGitDel(t, otherDir, "push", "origin", "v4")

		writeFileDel(t, repoDir, "pkg/a/a.txt", "v3\n")
		runGitDel(t, repoDir, "add", ".")
		runGitDel(t, repoDir, "commit", "-m", "fix: Ref #88 and Ref #89")
		snap = testutil.SnapshotDir(t, baseDir)
		for _, args := range [][]string{
			{"fix", "#88", "--once", "--repo", "acme-test/synth"},
			{"fix", "--once", "--repo", "acme-test/synth"},
		} {
			code, out, errS = runInProcCLI(reg, repoDir, args...)
			testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
			if !strings.Contains(errS, "#88") || !strings.Contains(errS, "#89") {
				t.Errorf("multi-candidate error must list both #88 and #89, got %q", errS)
			}
		}
		if !strings.Contains(errS, "leave a single reference") {
			t.Errorf("bare fix multi-candidate hint should avoid suggesting doomed explicit fix <#id>, got %q", errS)
		}
		testutil.AssertRepoUnchanged(t, baseDir, snap)

		// Single candidate HEAD commit -> bare `mdf fix --once` restores binding IN PLACE (no new worktree!).
		writeFileDel(t, repoDir, "pkg/a/a.txt", "v4\n")
		runGitDel(t, repoDir, "add", ".")
		runGitDel(t, repoDir, "commit", "-m", "fix: unique Ref #88")
		code, out, errS = runInProcCLI(reg, repoDir, "fix", "--once", "--repo", "acme-test/synth")
		if code != 0 || errS != "" {
			t.Fatalf("bare fix in-place recovery failed: %d %s %s", code, out, errS)
		}
		if _, statErr := os.Stat(filepath.Join(baseDir, "repo-worktrees")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("in-place recovery must not create new worktree, statErr=%v", statErr)
		}
		repo, _ := gitprobe.DiscoverRepo(repoDir)
		b, hasB, _ := workitem.ReadDeliveryBinding(repo.CommonDir, deriveDeliverySlug("custom/repair"))
		if !hasB || b.ItemID != "#88" || b.Kind != forge.KindBug {
			t.Fatalf("expected restored binding for #88, got (%+v, %v)", b, hasB)
		}
		// Control: Bug without Regression: passes pr --dry-run with no_regression_test_declared warning!
		passAllCRFA(t, reg, repoDir)
		code, out, errS = runInProcCLI(reg, repoDir, "pr", "--dry-run", "--repo", "acme-test/synth")
		if code != 0 || errS != "" || !strings.Contains(out, "no_regression_test_declared") {
			t.Fatalf("bug without Regression: must pass with no_regression_test_declared warning: code=%d out=%s err=%s", code, out, errS)
		}

		// Control: unassociated normal delivery branch calls GetWorkItem 0 times.
		runGitDel(t, repoDir, "checkout", "-b", "feat/unrelated", "v4")
		writeFileDel(t, repoDir, "pkg/a/a.txt", "unrelated\n")
		runGitDel(t, repoDir, "add", ".")
		runGitDel(t, repoDir, "commit", "-m", "feat: unrelated")
		if code, out, errS := runInProcCLI(reg, repoDir, "verify", "--no-cache"); code != 0 || errS != "" {
			t.Fatalf("verify unrelated: %d %s %s", code, out, errS)
		}
		passAllCRFA(t, reg, repoDir)
		mc.counts["getWorkItem"] = 0
		code, out, errS = runInProcCLI(reg, repoDir, "pr", "--dry-run", "--repo", "acme-test/synth")
		if code != 0 || errS != "" || mc.counts["getWorkItem"] != 0 {
			t.Fatalf("unassociated branch must succeed with 0 GetWorkItem calls: code=%d gets=%d out=%s err=%s", code, mc.counts["getWorkItem"], out, errS)
		}

		// Control: pure offline repo (no remote, no --repo, nil client) succeeds on pr --dry-run.
		_, offDir, _ := initDeliveryRepoWithBare(t, cfgYAML)
		writeFileDel(t, offDir, "pkg/a/a.txt", "off1\n")
		runGitDel(t, offDir, "add", ".")
		runGitDel(t, offDir, "commit", "-m", "chore: init")
		runGitDel(t, offDir, "checkout", "-b", "fix/88-offline")
		writeFileDel(t, offDir, "pkg/a/a.txt", "off2\n")
		runGitDel(t, offDir, "add", ".")
		runGitDel(t, offDir, "commit", "-m", "fix: offline")
		offReg := buildTestWorkItemRegistry(nil)
		if code, out, errS := runInProcCLI(offReg, offDir, "verify", "--no-cache"); code != 0 || errS != "" {
			t.Fatalf("verify offline: %d %s %s", code, out, errS)
		}
		passAllCRFA(t, offReg, offDir)
		code, out, errS = runInProcCLI(offReg, offDir, "pr", "--dry-run")
		if code != 0 || errS != "" {
			t.Fatalf("pure offline pr --dry-run must succeed: code=%d out=%s err=%s", code, out, errS)
		}
	})

	// Review-1 Finding 6: error summary lists only unmet test while recovery command carries ALL specs (one-shot recovery).
	t.Run("recovery_command_carries_full_specs_no_alternation_177", func(t *testing.T) {
		t.Parallel()
		cfgYAML := "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nmodules:\n  app:\n    path: pkg/a\n    docs: none\n    test_cmd: \"go test ./pkg/a\"\n"
		baseDir, repoDir, bareDir := initDeliveryRepoWithBare(t, cfgYAML)
		writeFileDel(t, repoDir, "go.mod", "module example.org/two\n\ngo 1.23\n")
		writeFileDel(t, repoDir, "pkg/a/a_test.go", "package a\nimport \"testing\"\nfunc TestOne(t *testing.T) {}\nfunc TestTwo(t *testing.T) {}\n")
		runGitDel(t, repoDir, "add", ".")
		runGitDel(t, repoDir, "commit", "-m", "chore: init")
		runGitDel(t, repoDir, "remote", "add", "origin", bareDir)
		runGitDel(t, repoDir, "push", "-u", "origin", "v4")
		runGitDel(t, repoDir, "checkout", "-b", "custom/two")
		writeFileDel(t, repoDir, "pkg/a/a.go", "package a\n")
		runGitDel(t, repoDir, "add", ".")
		runGitDel(t, repoDir, "commit", "-m", "fix: Ref #88")

		mc := newInMemForgeClient(map[string]forge.WorkItem{
			"#88": {ID: "#88", Number: 88, Title: "[Bug] two tests", Body: "Regression: app:TestOne, app:TestTwo\n", State: "open", Kind: forge.KindBug, IssueType: "Bug", Status: forge.StatusBacklog},
		})
		reg := buildTestWorkItemRegistry(mc)

		if code, out, errS := runInProcCLI(reg, repoDir, "verify", "--no-cache", "--require-test", "app:TestOne"); code != 0 || errS != "" {
			t.Fatalf("verify TestOne: %d %s %s", code, out, errS)
		}
		passAllCRFA(t, reg, repoDir)
		snap := testutil.SnapshotDir(t, baseDir)
		code, out, errS := runInProcCLI(reg, repoDir, "pr", "--no-watch", "--repo", "acme-test/synth")
		testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
		if strings.Contains(errS, "app:TestOne (") || !strings.Contains(errS, "app:TestTwo (not_recorded)") {
			t.Fatalf("error summary must list only unmet app:TestTwo: %q", errS)
		}
		wantCmd := "mdf verify --no-cache --require-test app:TestOne --require-test app:TestTwo"
		if !strings.Contains(errS, wantCmd) {
			t.Fatalf("recovery command must carry full specs %q, got %q", wantCmd, errS)
		}
		if mc.counts["createPR"] != 0 {
			t.Fatalf("blocked pr must create 0 PRs")
		}
		testutil.AssertRepoUnchanged(t, baseDir, snap)
		// Executing the recovery command resolves BOTH in a single pass.
		if code, out, errS := runInProcCLI(reg, repoDir, "verify", "--no-cache", "--require-test", "app:TestOne", "--require-test", "app:TestTwo"); code != 0 || errS != "" {
			t.Fatalf("full recovery verify failed: %d %s %s", code, out, errS)
		}
		code, out, errS = runInProcCLI(reg, repoDir, "pr", "--no-watch", "--repo", "acme-test/synth")
		if code != 0 || errS != "" || mc.counts["createPR"] != 1 {
			t.Fatalf("expected pr --no-watch to succeed in one pass after full recovery cmd: code=%d out=%s err=%s prs=%d", code, out, errS, mc.counts["createPR"])
		}
	})
}

func TestWorkItemCLI_JotSanitizeAndPlatformHints_179(t *testing.T) {
	cfgHome := t.TempDir()
	t.Setenv("MDF_CONFIG_HOME", cfgHome)

	baseDir, repoDir, _ := initDeliveryRepoWithBare(t, "trunk: v4\nmerge_mode: pr\n")
	runGitDel(t, repoDir, "add", ".")
	runGitDel(t, repoDir, "commit", "-m", "chore: init")

	// V8: All 6 missing-platform entrypoints return ERR_FORGE_UNAVAILABLE, stdout=="", 0 FS side effects,
	// mention GitHub/GitLab/GITLAB_HOST/feishu_space_uri, and list only real local alternatives.
	regNoForge := buildTestWorkItemRegistry(nil)
	snap := testutil.SnapshotDir(t, baseDir)
	cases := []struct {
		argv    []string
		wantAlt []string
		banAlt  []string
	}{
		{[]string{"rfc", "#50"}, nil, []string{"--local", "--offline"}},
		{[]string{"jot", "idea"}, []string{"--local", "--dry-run"}, nil},
		{[]string{"jot", "promote", "#50", "--to", "bug"}, nil, []string{"--local", "--offline"}},
		{[]string{"tree"}, []string{"--offline"}, nil},
		{[]string{"start", "#50"}, []string{"mdf start <branch> --issue #50"}, nil},
		{[]string{"fix", "#50"}, []string{"mdf start <branch> --issue <#id>", "without <#id>"}, nil},
	}
	for _, tc := range cases {
		code, out, errS := runInProcCLI(regNoForge, repoDir, tc.argv...)
		testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrForgeUnavailable)
		for _, must := range []string{"GitHub", "GitLab", "GITLAB_HOST", "feishu_space_uri"} {
			if !strings.Contains(errS, must) {
				t.Errorf("%v stderr missing %q: %s", tc.argv, must, errS)
			}
		}
		for _, must := range tc.wantAlt {
			if !strings.Contains(errS, must) {
				t.Errorf("%v stderr missing local alternative %q: %s", tc.argv, must, errS)
			}
		}
		for _, ban := range tc.banAlt {
			if strings.Contains(errS, ban) {
				t.Errorf("%v stderr must not invent %q: %s", tc.argv, ban, errS)
			}
		}
	}
	testutil.AssertRepoUnchanged(t, baseDir, snap)

	// Paired recovery: local alternatives succeed and private jot --local keeps raw user text untouched.
	rawSecret := "check `/Users/alice/priv.go` glpat-synth1234567890 PRIVATE-TOKEN: synth_priv_12345"
	code, out, errS := runInProcCLI(regNoForge, repoDir, "jot", "--local", "--body", rawSecret, "private note")
	if code != 0 || errS != "" || !strings.Contains(out, rawSecret) {
		// Note: json.Marshal escapes quotes/backticks normally? Backticks are not escaped by encoding/json.
		t.Fatalf("jot --local should preserve private text: code=%d out=%s err=%s", code, out, errS)
	}
	code, out, errS = runInProcCLI(regNoForge, repoDir, "tree", "--offline")
	if code != 0 || errS != "" {
		t.Fatalf("tree --offline recovery failed: code=%d out=%s err=%s", code, out, errS)
	}
	code, out, errS = runInProcCLI(regNoForge, repoDir, "start", "feat/50", "--issue", "#50")
	if code != 0 || errS != "" {
		t.Fatalf("offline start --issue recovery failed: code=%d out=%s err=%s", code, out, errS)
	}

	// V7: Remote jot (dry-run & live) and jot promote sanitize public title/body while preserving Markdown & API paths.
	mc := newInMemForgeClient(map[string]forge.WorkItem{
		"#70": {ID: "#70", Number: 70, Title: "[Jot] raw", Body: "old", State: "open", Kind: forge.KindJot, Status: forge.StatusDraft},
		"#71": {ID: "#71", Number: 71, Title: "[RFC v1] explicit reviewers", Body: "body", State: "open", Kind: forge.KindPRP, IssueType: "Feature", Status: forge.StatusInReview},
	})
	reg := buildTestWorkItemRegistry(mc)
	pubInput := "fix `/Users/alice/a.go` glpat-synth1234567890 PRIVATE-TOKEN: `demo_PRIVATE_12345` Authorization: Bearer `demo_AUTH_012345` {\"PRIVATE-TOKEN\": \"demo_JSON_12345\"} Authorization: Bearer demo_BEARER_123，必须修复鉴权后再合并。 https://bot:synthpass@gitlab.example.com/g/r https://example.test/home/guide GET /api/v1/home/feed Basic Authentication /api/v4/projects/1"

	code, out, errS = runInProcCLI(reg, repoDir, "jot", "--dry-run", "--body", pubInput, "title glrt-synth1234567890")
	if code != 0 || errS != "" {
		t.Fatalf("jot --dry-run failed: code=%d out=%s err=%s", code, out, errS)
	}
	for _, leak := range []string{"/Users/alice", "glpat-synth1234567890", "glrt-synth1234567890", "demo_PRIVATE_12345", "demo_AUTH_012345", "demo_JSON_12345", "demo_BEARER_123", "synthpass"} {
		if strings.Contains(out, leak) {
			t.Fatalf("jot --dry-run leaked %q: %s", leak, out)
		}
	}
	for _, keep := range []string{"`<LOCAL_PATH>`", "Basic Authentication", "/api/v4/projects/1", "https://example.test/home/guide", "GET /api/v1/home/feed", "必须修复鉴权后再合并。"} {
		if !strings.Contains(out, keep) {
			t.Fatalf("jot --dry-run lost %q: %s", keep, out)
		}
	}

	code, out, errS = runInProcCLI(reg, repoDir, "jot", "--repo", "acme-test/synth", "--body", pubInput, "title glrt-synth1234567890")
	if code != 0 || errS != "" {
		t.Fatalf("remote jot failed: code=%d out=%s err=%s", code, out, errS)
	}
	created := mc.issues["#100"]
	for _, leak := range []string{"/Users/alice", "glpat-synth1234567890", "glrt-synth1234567890", "demo_PRIVATE_12345", "demo_AUTH_012345", "demo_JSON_12345", "demo_BEARER_123", "synthpass"} {
		if strings.Contains(created.Title+"\n"+created.Body, leak) {
			t.Fatalf("remote jot stored secret %q: title=%q body=%q", leak, created.Title, created.Body)
		}
	}
	for _, keep := range []string{"https://example.test/home/guide", "GET /api/v1/home/feed", "必须修复鉴权后再合并。"} {
		if !strings.Contains(created.Body, keep) {
			t.Fatalf("remote jot damaged %q: body=%q", keep, created.Body)
		}
	}

	code, out, errS = runInProcCLI(reg, repoDir, "jot", "promote", "#70", "--to", "bug", "--repo", "acme-test/synth", "--title", "bug PRIVATE-TOKEN: synth_priv_12345", "--body", pubInput)
	if code != 0 || errS != "" {
		t.Fatalf("jot promote failed: code=%d out=%s err=%s", code, out, errS)
	}
	promoted := mc.issues["#70"]
	for _, leak := range []string{"/Users/alice", "glpat-synth1234567890", "synth_priv_12345", "demo_PRIVATE_12345", "demo_AUTH_012345", "demo_JSON_12345", "demo_BEARER_123", "synthpass"} {
		if strings.Contains(promoted.Title+"\n"+promoted.Body, leak) {
			t.Fatalf("jot promote leaked %q: title=%q body=%q", leak, promoted.Title, promoted.Body)
		}
	}

	// Explicit --reviewers preserved across record_review, publish_round, finalize followup_args,
	// and shrinking a 3-reviewer published round drops the removed reviewer instead of publishing stale votes.
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#71", "--reviewers", "one,two,three", "--repo", "acme-test/synth")
	if code != 0 || errS != "" {
		t.Fatalf("rfc explicit reviewers inspect failed: code=%d out=%s err=%s", code, out, errS)
	}
	if !strings.Contains(out, `"--reviewers"`) || !strings.Contains(out, `"one,two,three"`) {
		t.Fatalf("inspect followup_args should preserve explicit --reviewers: %s", out)
	}
	for _, id := range []string{"one", "two", "three"} {
		rf := filepath.Join(t.TempDir(), id+".json")
		_ = os.WriteFile(rf, []byte(fmt.Sprintf(`{"reviewer":%q,"verdict":"approve","summary":"ok %s"}`, id, id)), 0o644)
		code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#71", "--record-review", rf, "--reviewers", "one,two,three", "--repo", "acme-test/synth")
		if code != 0 || errS != "" {
			t.Fatalf("record %s failed: code=%d out=%s err=%s", id, code, out, errS)
		}
		if !strings.Contains(out, `"one,two,three"`) {
			t.Fatalf("record %s followup_args lost explicit --reviewers: %s", id, out)
		}
	}
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#71", "--publish-round", "--reviewers", "one,two,three", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"one,two,three"`) {
		t.Fatalf("publish 3 reviewers failed or lost --reviewers: code=%d out=%s err=%s", code, out, errS)
	}
	// Shrink to one,two via read-only inspect -> followup_args points to publish_round with --reviewers one,two.
	snapInsp := testutil.SnapshotDir(t, baseDir)
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#71", "--reviewers", "one,two", "--repo", "acme-test/synth")
	if code != 0 || errS != "" {
		t.Fatalf("shrink inspect failed: code=%d out=%s err=%s", code, out, errS)
	}
	testutil.AssertRepoUnchanged(t, baseDir, snapInsp)
	var shrinkEnv struct {
		Data struct {
			Progress struct {
				NextStep     string   `json:"next_step"`
				FollowupArgs []string `json:"followup_args"`
			} `json:"progress"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &shrinkEnv)
	if shrinkEnv.Data.Progress.NextStep != "publish_round" {
		t.Fatalf("shrink inspect should require publish_round: %s", out)
	}
	commentsPreShrink := len(mc.comments)
	code, out, errS = runInProcCLI(reg, repoDir, shrinkEnv.Data.Progress.FollowupArgs...)
	if code != 0 || errS != "" || len(mc.comments) != commentsPreShrink+1 {
		t.Fatalf("shrink publish failed: code=%d out=%s err=%s", code, out, errS)
	}
	if strings.Contains(mc.comments[len(mc.comments)-1], "Reviewer `three`") {
		t.Fatalf("shrunk publish must NOT include removed reviewer three: %s", mc.comments[len(mc.comments)-1])
	}

	// Same-version body drift blocks inspect/record-review/publish-round/finalize with zero writes and guides bump to [RFC v2].
	it71 := mc.issues["#71"]
	it71.Body = "edited body without version bump"
	mc.issues["#71"] = it71
	rfOne := filepath.Join(t.TempDir(), "one.json")
	_ = os.WriteFile(rfOne, []byte(`{"reviewer":"one","verdict":"approve","summary":"re-review"}`), 0o644)
	snapDrift := testutil.SnapshotDir(t, baseDir)
	cDrift, uDrift := mc.counts["addComment"], mc.counts["updateIssue"]
	for _, argv := range [][]string{
		{"rfc", "#71", "--reviewers", "one,two", "--repo", "acme-test/synth"},
		{"rfc", "#71", "--record-review", rfOne, "--reviewers", "one,two", "--repo", "acme-test/synth"},
		{"rfc", "#71", "--publish-round", "--reviewers", "one,two", "--repo", "acme-test/synth"},
		{"rfc", "#71", "--finalize", "--owner-confirmed", "--reviewers", "one,two", "--repo", "acme-test/synth"},
	} {
		code, out, errS = runInProcCLI(reg, repoDir, argv...)
		testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
		if !strings.Contains(errS, "[RFC v2]") {
			t.Errorf("%v should suggest bumping to [RFC v2]: %s", argv, errS)
		}
	}
	testutil.AssertRepoUnchanged(t, baseDir, snapDrift)
	if mc.counts["addComment"] != cDrift || mc.counts["updateIssue"] != uDrift {
		t.Fatalf("same-version drift mutated remote")
	}

	// Paired recovery: host bumps remote title to [RFC v2] -> inspect rebuilds clean v2 staging.
	it71.Title = "[RFC v2] explicit reviewers"
	mc.issues["#71"] = it71
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#71", "--reviewers", "one,two", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"version": 2`) || !strings.Contains(out, `"recorded_count": 0`) {
		t.Fatalf("v2 recovery inspect failed: code=%d out=%s err=%s", code, out, errS)
	}
	// Trailing newline alone on an already-staged v2 round must not block inspect/second vote/publish/finalize.
	rfOneV2 := filepath.Join(t.TempDir(), "one-v2.json")
	_ = os.WriteFile(rfOneV2, []byte(`{"reviewer":"one","verdict":"approve","summary":"v2 ok"}`), 0o644)
	rfTwoV2 := filepath.Join(t.TempDir(), "two-v2.json")
	_ = os.WriteFile(rfTwoV2, []byte(`{"reviewer":"two","verdict":"approve","summary":"v2 ok"}`), 0o644)
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#71", "--record-review", rfOneV2, "--reviewers", "one,two", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"recorded_count": 1`) {
		t.Fatalf("v2 first vote failed: code=%d out=%s err=%s", code, out, errS)
	}
	it71.Body = it71.Body + "\n"
	mc.issues["#71"] = it71
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#71", "--reviewers", "one,two", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"recorded_count": 1`) {
		t.Fatalf("trailing newline blocked v2 inspect: code=%d out=%s err=%s", code, out, errS)
	}
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#71", "--record-review", rfTwoV2, "--reviewers", "one,two", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"recorded_count": 2`) {
		t.Fatalf("trailing newline blocked v2 second vote: code=%d out=%s err=%s", code, out, errS)
	}
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#71", "--publish-round", "--reviewers", "one,two", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"ready_to_finalize": true`) {
		t.Fatalf("trailing newline blocked v2 publish: code=%d out=%s err=%s", code, out, errS)
	}
	code, out, errS = runInProcCLI(reg, repoDir, "rfc", "#71", "--finalize", "--owner-confirmed", "--reviewers", "one,two", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"[FINAL] explicit reviewers"`) {
		t.Fatalf("trailing newline blocked v2 finalize: code=%d out=%s err=%s", code, out, errS)
	}
}

type countingExecRunner struct {
	mu      sync.Mutex
	fetches int
	pushes  int
	base    forge.ExecRunner
}

func (c *countingExecRunner) Run(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) (forge.ExecResult, error) {
	if name == "git" {
		c.mu.Lock()
		for _, a := range args {
			if a == "fetch" {
				c.fetches++
				break
			}
			if a == "push" {
				c.pushes++
				break
			}
		}
		c.mu.Unlock()
	}
	return c.base.Run(ctx, dir, env, stdin, name, args...)
}

func (c *countingExecRunner) reset() {
	c.mu.Lock()
	c.fetches, c.pushes = 0, 0
	c.mu.Unlock()
}

func TestWorkItemCLI_PartialAutoCloseMatrix_182(t *testing.T) {
	t.Parallel()

	cfgYAML := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  app:
    path: pkg/app
    test_cmd: "go test ./pkg/app"
    docs:
      - docs/system/app.md
`
	baseDir, repoDir, bareDir := initDeliveryRepoWithBare(t, cfgYAML)
	writeFileDel(t, repoDir, "go.mod", "module example.com/synth\n\ngo 1.23\n")
	testCountFile := filepath.Join(t.TempDir(), "test-runs.log")
	writeFileDel(t, repoDir, "pkg/app/app.go", "package app\n\nfunc Val() int { return 1 }\n")
	writeFileDel(t, repoDir, "pkg/app/app_test.go", fmt.Sprintf("package app\nimport (\n\t\"os\"\n\t\"testing\"\n)\nfunc TestVal(t *testing.T) {\n\tif f, err := os.OpenFile(%q, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil { _, _ = f.WriteString(\"run\\n\"); _ = f.Close() }\n\tif Val() < 1 { t.Fatal() }\n}\n", testCountFile))
	readRunCount := func() int {
		b, _ := os.ReadFile(testCountFile)
		return strings.Count(string(b), "run\n")
	}
	writeFileDel(t, repoDir, "docs/system/app.md", "# App\n\n`pkg/app/app.go` exposes Val().\n")
	runGitDel(t, repoDir, "add", ".")
	runGitDel(t, repoDir, "commit", "-m", "chore: initial app")
	runGitDel(t, repoDir, "remote", "add", "origin", bareDir)
	runGitDel(t, repoDir, "push", "-u", "origin", "v4")

	mc := newInMemForgeClient(map[string]forge.WorkItem{
		"#42": {ID: "#42", Number: 42, Title: "[FINAL] main task", State: "open", Kind: forge.KindPRP, Status: forge.StatusBacklog},
		"#43": {ID: "#43", Number: 43, Title: "[FINAL] other task", State: "open", Kind: forge.KindPRP, Status: forge.StatusBacklog},
	})
	execSpy := &countingExecRunner{base: forge.OSExecRunner{}}
	prDeps := prWatchDeps{Runner: execSpy, Git: gitprobe.ExecGitRunner{}, Clock: pr.RealClock{}, Client: mc}
	reg := NewRegistry()
	reg.Register(newStartCommand(workItemDeps{Runner: execSpy, Git: gitprobe.ExecGitRunner{}, Client: mc}))
	reg.Register(Command{Name: "verify", Group: "core", Summary: "verify", Usage: "mdf verify", Run: runVerify})
	reg.Register(Command{Name: "cr", Group: "quality", Summary: "cr", Usage: "mdf cr", Run: runCR})
	reg.Register(Command{Name: "fa", Group: "quality", Summary: "fa", Usage: "mdf fa", Run: runFA})
	reg.Register(newPRCommand(prDeps))
	reg.Register(newMergeCommand(prDeps))
	reg.Register(newDeliverCommand(prDeps))

	// --- P1-1: Bound #42 cross-issue + unbound branch + merge message ---
	code, out, errS := runInProcCLI(reg, repoDir, "start", "#42", "feat/42-p1", "--repo", "acme-test/synth")
	if code != 0 || errS != "" {
		t.Fatalf("start #42: %d %s %s", code, out, errS)
	}
	wt42 := filepath.Join(baseDir, "repo-worktrees", "feat-42-p1")
	writeFileDel(t, wt42, "pkg/app/app.go", "package app\n\nfunc Val() int { return 2 }\n")
	runGitDel(t, wt42, "add", ".")
	runGitDel(t, wt42, "commit", "-m", "feat: part 1")
	passAllThreeInProc(t, reg, wt42)
	h42 := runGitDel(t, wt42, "rev-parse", "HEAD")

	snap42 := testutil.SnapshotDir(t, baseDir)
	execSpy.reset()
	code, out, errS = runInProcCLI(reg, wt42, "pr", "--partial", "--title", "feat: part 1", "--body", "Fixes #43", "--no-watch", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	if !strings.Contains(errS, "#43") || !strings.Contains(errS, "Ref #43") {
		t.Fatalf("cross-issue error missing details: %s", errS)
	}
	testutil.AssertRepoUnchanged(t, baseDir, snap42)
	if execSpy.fetches != 0 || execSpy.pushes != 0 || mc.counts["createPR"] != 0 || mc.counts["updatePR"] != 0 {
		t.Fatalf("cross-issue partial wrote externally: fetches=%d pushes=%d create=%d update=%d", execSpy.fetches, execSpy.pushes, mc.counts["createPR"], mc.counts["updatePR"])
	}

	// Merge message with cross-issue keyword.
	code, out, errS = runInProcCLI(reg, wt42, "merge", "--partial", "-m", "Resolves #43", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	testutil.AssertRepoUnchanged(t, baseDir, snap42)
	if execSpy.fetches != 0 || execSpy.pushes != 0 || mc.counts["mergePR"] != 0 {
		t.Fatalf("merge --partial wrote externally")
	}

	// --- P1-2: Existing open PR #10 active body closes #42 while draft body uses Ref #42 ---
	mc.prs = append(mc.prs, forge.PullRequest{
		Number: 10, State: "open", SameRepo: true, HeadRef: "feat/42-p1", BaseRef: "v4",
		HeadSHA: h42, Title: "feat: part 1", Body: "Closes #42",
	})
	execSpy.reset()
	code, out, errS = runInProcCLI(reg, wt42, "pr", "--partial", "--title", "feat: p2", "--body", "Ref #42", "--no-watch", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	if !strings.Contains(errS, "PR #10") || !strings.Contains(errS, "Ref #42") {
		t.Fatalf("existing PR error missing PR #10 guidance: %s", errS)
	}
	testutil.AssertRepoUnchanged(t, baseDir, snap42)
	if execSpy.fetches != 0 || execSpy.pushes != 0 || mc.counts["updatePR"] != 0 || mc.counts["createPR"] != 0 {
		t.Fatalf("existing PR partial wrote externally: fetches=%d pushes=%d update=%d create=%d", execSpy.fetches, execSpy.pushes, mc.counts["updatePR"], mc.counts["createPR"])
	}
	// Also --dry-run and merge --partial must block with zero fetch/write.
	code, out, errS = runInProcCLI(reg, wt42, "pr", "--dry-run", "--partial", "--title", "feat: p2", "--body", "Ref #42", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	code, out, errS = runInProcCLI(reg, wt42, "merge", "--partial", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	testutil.AssertRepoUnchanged(t, baseDir, snap42)
	if execSpy.fetches != 0 || execSpy.pushes != 0 || mc.counts["mergePR"] != 0 {
		t.Fatalf("dry-run/merge existing PR partial wrote externally")
	}

	// Paired recovery: update PR #10 body to Ref #42 -> same command pushes & updates!
	mc.prs[0].Body = "Ref #42"
	code, out, errS = runInProcCLI(reg, wt42, "pr", "--partial", "--title", "feat: p2", "--body", "Ref #42", "--no-watch", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"status": "updated"`) {
		t.Fatalf("paired recovery pr --partial failed: %d %s %s", code, out, errS)
	}
	if mc.counts["updatePR"] != 1 {
		t.Fatalf("expected UpdatePR count == 1 after recovery, got %d", mc.counts["updatePR"])
	}

	// --- #182 Finding 6: binding.Partial + stale refs/remotes/origin/v4 -> deliver --yolo MUST NOT fetch before rejecting ---
	b42, ok42, bErr42 := workitem.ReadDeliveryBinding(filepath.Join(repoDir, ".git"), "feat-42-p1")
	if bErr42 != nil || !ok42 {
		t.Fatalf("read binding feat-42-p1: ok=%v err=%v", ok42, bErr42)
	}
	b42.Partial = true
	if err := workitem.WriteDeliveryBinding(filepath.Join(repoDir, ".git"), "feat-42-p1", b42); err != nil {
		t.Fatal(err)
	}
	// Advance bare origin/v4 by an unrelated commit without fetching in wt42.
	advDir := t.TempDir()
	runGitDel(t, advDir, "clone", "-b", "v4", bareDir, "adv")
	advRepo := filepath.Join(advDir, "adv")
	writeFileDel(t, advRepo, "UNRELATED.txt", "target moved\n")
	runGitDel(t, advRepo, "add", "UNRELATED.txt")
	runGitDel(t, advRepo, "commit", "-m", "chore: advance v4")
	runGitDel(t, advRepo, "push", "origin", "v4")

	mc.prs[0].Body = "Closes #42"
	snapStale := testutil.SnapshotDir(t, baseDir)
	execSpy.reset()
	updBefore := mc.counts["updatePR"]
	code, out, errS = runInProcCLI(reg, wt42, "deliver", "--yolo", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	testutil.AssertRepoUnchanged(t, baseDir, snapStale)
	if execSpy.fetches != 0 || execSpy.pushes != 0 || mc.counts["updatePR"] != updBefore {
		t.Fatalf("binding.Partial deliver with stale tracking ref wrote externally: fetches=%d pushes=%d updatePR=%d (before %d)", execSpy.fetches, execSpy.pushes, mc.counts["updatePR"], updBefore)
	}
	// Paired recovery: fix PR #10 body -> deliver --yolo succeeds with followup pr watch --partial.
	mc.prs[0].Body = "Ref #42"
	code, out, errS = runInProcCLI(reg, wt42, "deliver", "--yolo", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"status": "submitted"`) || !strings.Contains(out, `"--partial"`) {
		t.Fatalf("paired recovery deliver --yolo partial failed: %d %s %s", code, out, errS)
	}

	// Unbound branch with commit subject "Closes #42: part 1".
	code, out, errS = runInProcCLI(reg, repoDir, "start", "feat/unbound-partial")
	if code != 0 || errS != "" {
		t.Fatalf("start unbound: %d %s %s", code, out, errS)
	}
	wtUnbound := filepath.Join(baseDir, "repo-worktrees", "feat-unbound-partial")
	writeFileDel(t, wtUnbound, "pkg/app/app.go", "package app\n\nfunc Val() int { return 3 }\n")
	runGitDel(t, wtUnbound, "add", ".")
	runGitDel(t, wtUnbound, "commit", "-m", "Closes #42: unbound part 1")
	passAllThreeInProc(t, reg, wtUnbound)

	snapUnb := testutil.SnapshotDir(t, baseDir)
	execSpy.reset()
	code, out, errS = runInProcCLI(reg, wtUnbound, "pr", "--partial", "--body", "Ref #42", "--no-watch", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	testutil.AssertRepoUnchanged(t, baseDir, snapUnb)
	if execSpy.fetches != 0 || execSpy.pushes != 0 || mc.counts["createPR"] != 0 {
		t.Fatalf("unbound partial wrote externally")
	}
	// Paired recovery: explicit safe title passes!
	code, out, errS = runInProcCLI(reg, wtUnbound, "pr", "--partial", "--title", "feat: unbound part 1", "--body", "Ref #42", "--no-watch", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"status": "created"`) {
		t.Fatalf("unbound recovery failed: %d %s %s", code, out, errS)
	}

	// --- P1-3: Feishu work item config + GitHub / GitLab subgroup origin through real resolveDeliveryClients & partial path ---
	for _, tc := range []struct {
		name      string
		originURL string
		badBody   string
		safeBody  string
	}{
		{"feishu_plus_github", "https://github.com/acme/demo.git", "Ref PRP-1A2B\nCloses #42", "Ref PRP-1A2B\nRef #42"},
		{"feishu_plus_github_slug_ref", "https://github.com/acme/demo.git", "Closes #42", "Ref acme/bug-fix#42"},
		{"feishu_plus_gitlab_subgroup", "https://gitlab.example.com/org/sub/repo.git", "Ref PRP-1A2B\nImplemented #7", "Ref PRP-1A2B\nRef #7"},
		{"feishu_plus_gitlab_multiref", "https://gitlab.example.com/org/sub/repo.git", "Closes other/repo#5, #7", "Closes other/repo#5, other/repo#7"},
		{"feishu_plus_gitlab_space_multiref", "https://gitlab.example.com/org/sub/repo.git", "Closes other/repo#5 #7", "Closes other/repo#5 other/repo#7"},
		{"feishu_plus_gitlab_slug_ref", "https://gitlab.example.com/org/sub/repo.git", "Closes other/repo#5 #7", "Ref acme/bug-fix#7"},
		{"feishu_plus_gitlab_url", "https://gitlab.example.com/org/sub/repo.git", "Fixes https://gitlab.example.com/org/sub/repo/-/work_items/7", "Ref https://gitlab.example.com/org/sub/repo/-/work_items/7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fRepo := testutil.InitTempGitRepo(t)
			writeFileDel(t, fRepo, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nfeishu_space_uri: https://acme.feishu.cn/wiki/space\n")
			runGitDel(t, fRepo, "add", ".mdf/config.yaml")
			runGitDel(t, fRepo, "commit", "-m", "chore: feishu config")
			runGitDel(t, fRepo, "remote", "add", "origin", tc.originURL)
			prCli, _, wiCli := resolveDeliveryClients(prWatchDeps{}, gitprobe.ExecGitRunner{}, forge.OSExecRunner{}, fRepo, fRepo, "", forge.RepoRef{}, "https://acme.feishu.cn/wiki/space")
			if wiCli == nil || wiCli.HasAutoCloseKeyword("Closes #42", "#42") {
				t.Fatalf("expected Feishu wiClient to ignore git auto-close keywords, got %T", wiCli)
			}
			partialCli := resolvePartialAutoCloseClient(prCli, wiCli, gitprobe.ExecGitRunner{}, forge.OSExecRunner{}, fRepo, fRepo)
			err := workitem.ValidatePartialTitleBody(partialCli, "PRP-1A2B", "feat: part 1", tc.badBody)
			testutil.AssertErrCode(t, err, workitem.ErrWorkItemBlocked)
			if err := workitem.ValidatePartialTitleBody(partialCli, "PRP-1A2B", "feat: part 1", tc.safeBody); err != nil {
				t.Fatalf("safe body %q rejected: %v", tc.safeBody, err)
			}
			// Local merge_mode (prClient == nil): message rejected then safe message recovers cleanly.
			localCli := resolvePartialAutoCloseClient(nil, wiCli, gitprobe.ExecGitRunner{}, forge.OSExecRunner{}, fRepo, fRepo)
			testutil.AssertErrCode(t, workitem.ValidatePartialMessage(localCli, "PRP-1A2B", tc.badBody), workitem.ErrWorkItemBlocked)
			if err := workitem.ValidatePartialMessage(localCli, "PRP-1A2B", tc.safeBody); err != nil {
				t.Fatalf("safe local message %q rejected: %v", tc.safeBody, err)
			}
		})
	}

	// --- P1-4: Already-merged PR short-circuits cleanly even if old PR text contained Closes #42 ---
	mc.prs[0].State = "closed"
	mc.prs[0].Merged = true
	mc.prs[0].Body = "Closes #42"
	runGitDel(t, repoDir, "fetch", "origin")
	runGitDel(t, repoDir, "merge", "--no-ff", "origin/v4", "-m", "chore: sync v4")
	runGitDel(t, repoDir, "merge", "--no-ff", h42, "-m", "Merge feat/42-p1")
	runGitDel(t, repoDir, "push", "origin", "v4")
	code, out, errS = runInProcCLI(reg, wt42, "pr", "--partial", "--title", "feat: p2", "--body", "Ref #42", "--no-watch", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"status": "merged"`) {
		t.Fatalf("already-merged PR must short-circuit cleanly under --partial: %d %s %s", code, out, errS)
	}

	// --- #182 Round-2 Finding 2: binding.Partial with NO matching PR (and with NO Forge) still short-circuits stale bare merge with 0 test runs ---
	for _, tc := range []struct {
		name      string
		useClient bool
	}{
		{"empty_forge_prs", true},
		{"no_forge_bare_only", false},
	} {
		t.Run("partial_stale_landed_"+tc.name, func(t *testing.T) {
			branch := "feat/land-" + tc.name
			code, out, errS := runInProcCLI(reg, repoDir, "start", "#42", branch, "--partial", "--repo", "acme-test/synth")
			if code != 0 || errS != "" {
				t.Fatalf("start %s: %d %s %s", branch, code, out, errS)
			}
			slug := strings.ReplaceAll(branch, "/", "-")
			wtLand := filepath.Join(baseDir, "repo-worktrees", slug)
			writeFileDel(t, wtLand, "pkg/app/app.go", "package app\n\nfunc Val() int { return 9 }\n")
			runGitDel(t, wtLand, "add", ".")
			runGitDel(t, wtLand, "commit", "-m", "feat: landed "+tc.name)
			hLand := runGitDel(t, wtLand, "rev-parse", "HEAD")

			// Merge hLand into bare origin/v4 from an external clone WITHOUT fetching in wtLand (stale tracking ref).
			extDir := t.TempDir()
			runGitDel(t, extDir, "clone", "-b", "v4", bareDir, "ext")
			extRepo := filepath.Join(extDir, "ext")
			runGitDel(t, extRepo, "fetch", wtLand, hLand)
			runGitDel(t, extRepo, "merge", "--no-ff", hLand, "-m", "Merge "+branch)
			runGitDel(t, extRepo, "push", "origin", "v4")

			localReg := reg
			deliverArgs := []string{"deliver", "--yolo", "--repo", "acme-test/synth"}
			if !tc.useClient {
				localReg = NewRegistry()
				noClientDeps := prWatchDeps{Runner: forge.OSExecRunner{}, Git: gitprobe.ExecGitRunner{}, Clock: pr.RealClock{}}
				localReg.Register(newDeliverCommand(noClientDeps))
				deliverArgs = []string{"deliver", "--yolo"}
			}
			runsBefore := readRunCount()
			code, out, errS = runInProcCLI(localReg, wtLand, deliverArgs...)
			if code != 0 || errS != "" || !strings.Contains(out, `"status": "already_merged"`) {
				t.Fatalf("%s expected already_merged, got code=%d out=%s err=%s", tc.name, code, out, errS)
			}
			if got := readRunCount() - runsBefore; got != 0 {
				t.Fatalf("%s expected 0 test_cmd runs on landed partial branch, got %d", tc.name, got)
			}
		})
	}
}
