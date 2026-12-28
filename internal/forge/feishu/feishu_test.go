package feishu_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/forge/feishu"
	"github.com/no7mks/mdf/internal/testutil"
)

type recordedReq struct {
	Bin string
	Req struct {
		Version  int            `json:"version"`
		Op       string         `json:"op"`
		SpaceURI string         `json:"space_uri"`
		ID       string         `json:"id"`
		State    string         `json:"state"`
		Input    map[string]any `json:"input"`
	}
}

type fakeConnRunner struct {
	fn   func(ctx context.Context, r recordedReq) (forge.ExecResult, error)
	reqs []recordedReq
}

func (f *fakeConnRunner) Run(ctx context.Context, _ string, _ []string, stdin []byte, name string, _ ...string) (forge.ExecResult, error) {
	var r recordedReq
	r.Bin = name
	_ = json.Unmarshal(stdin, &r.Req)
	f.reqs = append(f.reqs, r)
	return f.fn(ctx, r)
}

func jsonOut(v any) forge.ExecResult {
	b, _ := json.Marshal(v)
	return forge.ExecResult{ExitCode: 0, Stdout: b}
}

func TestFeishuAgentGuardAndMissingConnector(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, agentBin := range []string{"/usr/local/bin/claude", "codex.exe", `C:\Tools\AGY.cmd`, "orca", "gemini"} {
		t.Run("reject_agent/"+agentBin, func(t *testing.T) {
			fr := &fakeConnRunner{fn: func(context.Context, recordedReq) (forge.ExecResult, error) {
				t.Fatal("must NEVER invoke subprocess for Agent binary")
				return forge.ExecResult{}, nil
			}}
			c := &feishu.Client{
				SpaceURI:  "https://acme.feishu.cn/wiki/spc_synth",
				Connector: agentBin,
				Runner:    fr,
			}
			_, err := c.GetWorkItem(ctx, "PRP-01A2")
			testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
			if len(fr.reqs) != 0 {
				t.Fatalf("expected 0 subprocess calls, got %d", len(fr.reqs))
			}
		})
	}

	t.Run("missing connector returns ErrForgeUnavailable with actionable guidance", func(t *testing.T) {
		fr := &fakeConnRunner{fn: func(context.Context, recordedReq) (forge.ExecResult, error) {
			return forge.ExecResult{}, errcode.Wrap(errcode.ErrForgeUnavailable, "mdf-feishu-connector executable not found in PATH", exec.ErrNotFound)
		}}
		c := &feishu.Client{
			SpaceURI:  "https://acme.feishu.cn/wiki/spc_synth",
			Connector: "mdf-feishu-connector",
			Runner:    fr,
		}
		_, err := c.CreateWorkItem(ctx, forge.CreateWorkItemInput{Title: "[Jot] hello"})
		testutil.AssertErrCode(t, err, errcode.ErrForgeUnavailable)
		msg := err.Error()
		for _, want := range []string{"feishu_space_uri", "mdf jot --local", "mdf tree --offline", "未创建"} {
			if !strings.Contains(msg, want) {
				t.Errorf("error message missing %q: %s", want, msg)
			}
		}
	})
}

func TestFeishuNormalizeDocURIAndErrorCodeMapping(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	norm, tok, err := feishu.NormalizeDocURI("https://ACME.Feishu.CN/wiki/wik_abc123/?from=share#sec")
	if err != nil || norm != "https://acme.feishu.cn/wiki/wik_abc123" || tok != "wik_abc123" {
		t.Fatalf("NormalizeDocURI = (%q, %q, %v)", norm, tok, err)
	}
	for _, bad := range []string{
		"", "http://acme.feishu.cn/wiki/abc", "https://example.com/wiki/abc",
		"https://acme.feishu.cn/folder/abc", "https://acme.feishu.cn/wiki/..",
	} {
		_, _, err := feishu.NormalizeDocURI(bad)
		testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	}

	errMap := []struct {
		code string
		want errcode.Code
	}{
		{"not_found", errcode.ErrForgeNotFound},
		{"auth", errcode.ErrForgeAuth},
		{"unsupported", errcode.ErrForgeResponse},
		{"unavailable", errcode.ErrForgeUnavailable},
		{"invalid_response", errcode.ErrForgeResponse},
		{"unknown_code", errcode.ErrForgeResponse},
	}
	for _, tc := range errMap {
		t.Run("error_code/"+tc.code, func(t *testing.T) {
			c := &feishu.Client{
				SpaceURI:  "https://acme.feishu.cn/wiki/spc_synth",
				Connector: "fake-conn",
				Runner: &fakeConnRunner{fn: func(context.Context, recordedReq) (forge.ExecResult, error) {
					return jsonOut(map[string]any{"ok": false, "error_code": tc.code, "message": "detail-" + tc.code}), nil
				}},
			}
			_, err := c.GetWorkItem(ctx, "PRP-01A2")
			testutil.AssertErrCode(t, err, tc.want)
			if !strings.Contains(err.Error(), "detail-"+tc.code) {
				t.Errorf("error lost detail message: %v", err)
			}
		})
	}
}

func TestFeishuPlanACreateDistinguishRejectVsUnknownAndPartialRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const docURL = "https://acme.feishu.cn/docx/doc_synth_01"
	sum := sha256.Sum256([]byte(docURL))
	hexUpper := strings.ToUpper(hex.EncodeToString(sum[:]))
	code4 := "JOT-" + hexUpper[:4]
	code6 := "JOT-" + hexUpper[:6]

	t.Run("Plan A happy path + collision expansion + rename idempotency + title prefix stripped recovery", func(t *testing.T) {
		t.Parallel()
		storedTitle := ""
		storedCode := ""
		storedKind := "jot"
		storedStatus := "draft"

		fr := &fakeConnRunner{fn: func(_ context.Context, r recordedReq) (forge.ExecResult, error) {
			switch r.Req.Op {
			case "create":
				storedTitle, _ = r.Req.Input["title"].(string)
				return jsonOut(map[string]any{
					"ok": true,
					"item": map[string]any{
						"url":   docURL + "?from=create",
						"title": storedTitle,
					},
				}), nil
			case "list":
				// Simulate a 4-char hash collision with another document -> must expand to 6-char!
				return jsonOut(map[string]any{
					"ok":         true,
					"sync_state": "synced",
					"items": []map[string]any{
						{"short_code": code4, "url": "https://acme.feishu.cn/docx/other_doc", "title": "[Jot] other", "status": "draft", "blocked_by": []any{}},
					},
				}), nil
			case "update":
				if r.Req.Input["url"] != docURL {
					t.Fatalf("update must locate persistent url %q, got %v", docURL, r.Req.Input["url"])
				}
				if sc, ok := r.Req.Input["short_code"].(string); ok {
					storedCode = sc
				}
				if ti, ok := r.Req.Input["title"].(string); ok {
					storedTitle = ti
				}
				if ki, ok := r.Req.Input["kind"].(string); ok {
					storedKind = ki
				}
				if st, ok := r.Req.Input["status"].(string); ok {
					storedStatus = st
				}
				return jsonOut(map[string]any{"ok": true}), nil
			case "get":
				return jsonOut(map[string]any{
					"ok":         true,
					"sync_state": "synced",
					"item": map[string]any{
						"short_code": storedCode,
						"url":        docURL,
						"node_id":    "doc_synth_01",
						"title":      storedTitle,
						"state":      "open",
						"kind":       storedKind,
						"status":     storedStatus,
						"blocked_by": []any{},
					},
				}), nil
			}
			return jsonOut(map[string]any{"ok": false, "error_code": "unsupported"}), nil
		}}

		c := &feishu.Client{SpaceURI: "https://acme.feishu.cn/wiki/spc_synth", Connector: "fake-conn", Runner: fr}
		created, err := c.CreateWorkItem(ctx, forge.CreateWorkItemInput{
			Title:  "[Jot] quick note",
			Kind:   forge.KindJot,
			Status: forge.StatusDraft,
		})
		if err != nil {
			t.Fatalf("CreateWorkItem err: %v", err)
		}
		if created.ID != code6 || created.URL != docURL || created.Title != "[Jot] "+code6+": quick note" || created.Degraded {
			t.Fatalf("unexpected created item: %+v", created)
		}

		// Rename & promote: UpdateWorkItem MUST preserve birth ID/URL and persist *in.Title verbatim without re-prepending <ID>:.
		renamedTitle := "[RFC v1] 新标题"
		kPRP := forge.KindPRP
		sBacklog := forge.StatusBacklog
		updated, err := c.UpdateWorkItem(ctx, code6, forge.UpdateWorkItemInput{
			Title:  &renamedTitle,
			Kind:   &kPRP,
			Status: &sBacklog,
		})
		if err != nil {
			t.Fatalf("UpdateWorkItem err: %v", err)
		}
		if updated.ID != code6 || updated.URL != docURL || updated.Title != renamedTitle || updated.Degraded || updated.IssueType != "Feature" {
			t.Fatalf("unexpected renamed item: %+v", updated)
		}

		// Manual deletion of short code from title still resolves persistent short_code.
		storedTitle = "[RFC v1] 手删短码后"
		reRead, err := c.GetWorkItem(ctx, code6)
		if err != nil || reRead.ID != code6 {
			t.Fatalf("GetWorkItem after manual title edit = (%+v, %v)", reRead, err)
		}
	})

	t.Run("Step 1 remote rejection vs response loss distinction", func(t *testing.T) {
		t.Parallel()
		// Explicit refusal (auth) -> confirms not created.
		cRefuse := &feishu.Client{
			SpaceURI:  "https://acme.feishu.cn/wiki/spc_synth",
			Connector: "fake-conn",
			Runner: &fakeConnRunner{fn: func(context.Context, recordedReq) (forge.ExecResult, error) {
				return jsonOut(map[string]any{"ok": false, "error_code": "auth", "message": "denied"}), nil
			}},
		}
		_, err := cRefuse.CreateWorkItem(ctx, forge.CreateWorkItemInput{Title: "[Jot] x"})
		testutil.AssertErrCode(t, err, errcode.ErrForgeAuth)
		if !strings.Contains(err.Error(), "未创建") {
			t.Errorf("explicit refusal should indicate not created: %v", err)
		}

		// Response loss (corrupted stdout / crash / unavailable) -> MUST NOT claim not created, MUST warn outcome unknown!
		for _, tc := range []struct {
			name     string
			res      forge.ExecResult
			runErr   error
			wantCode errcode.Code
		}{
			{"corrupt json", forge.ExecResult{ExitCode: 0, Stdout: []byte("{broken")}, nil, errcode.ErrForgeResponse},
			{"process crash", forge.ExecResult{ExitCode: 137, Stderr: []byte("killed")}, nil, errcode.ErrForgeUnavailable},
			{"unavailable after dispatch", jsonOut(map[string]any{"ok": false, "error_code": "unavailable", "message": "timeout"}), nil, errcode.ErrForgeUnavailable},
			{"transport error", forge.ExecResult{}, errors.New("connection reset"), errcode.ErrForgeUnavailable},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cLost := &feishu.Client{
					SpaceURI:  "https://acme.feishu.cn/wiki/spc_synth",
					Connector: "fake-conn",
					Runner: &fakeConnRunner{fn: func(context.Context, recordedReq) (forge.ExecResult, error) {
						return tc.res, tc.runErr
					}},
				}
				_, err := cLost.CreateWorkItem(ctx, forge.CreateWorkItemInput{Title: "[Jot] x"})
				testutil.AssertErrCode(t, err, tc.wantCode)
				if strings.Contains(err.Error(), "未创建") {
					t.Errorf("unknown failure MUST NOT falsely claim not created: %v", err)
				}
				if !strings.Contains(err.Error(), "结果未知") || !strings.Contains(err.Error(), "避免盲目重建") {
					t.Errorf("unknown failure must warn to check space before retry: %v", err)
				}
			})
		}
	})

	t.Run("Partial success on list/update/get preserves recoverable URL and warns against blind retry", func(t *testing.T) {
		t.Parallel()
		for _, failOp := range []string{"list_incomplete", "update", "get"} {
			t.Run(failOp, func(t *testing.T) {
				fr := &fakeConnRunner{fn: func(_ context.Context, r recordedReq) (forge.ExecResult, error) {
					switch r.Req.Op {
					case "create":
						return jsonOut(map[string]any{"ok": true, "item": map[string]any{"url": docURL, "title": "[Jot] x"}}), nil
					case "list":
						if failOp == "list_incomplete" {
							return jsonOut(map[string]any{"ok": true, "sync_state": "pagination_incomplete", "items": []any{}}), nil
						}
						return jsonOut(map[string]any{"ok": true, "sync_state": "synced", "items": []any{}}), nil
					case "update":
						if failOp == "update" {
							return jsonOut(map[string]any{"ok": false, "error_code": "unavailable", "message": "network drop"}), nil
						}
						return jsonOut(map[string]any{"ok": true}), nil
					case "get":
						return jsonOut(map[string]any{"ok": false, "error_code": "unavailable", "message": "readback timeout"}), nil
					}
					return jsonOut(map[string]any{"ok": false}), nil
				}}
				c := &feishu.Client{SpaceURI: "https://acme.feishu.cn/wiki/spc_synth", Connector: "fake-conn", Runner: fr}
				partial, err := c.CreateWorkItem(ctx, forge.CreateWorkItemInput{Title: "[Jot] x", Kind: forge.KindJot})
				if err == nil {
					t.Fatal("expected partial error")
				}
				if partial.URL != docURL || partial.ID != code4 || !partial.Degraded {
					t.Fatalf("partial item lost recoverable URL/ID: %+v", partial)
				}
				if !strings.Contains(err.Error(), docURL) || !strings.Contains(err.Error(), code4) || !strings.Contains(err.Error(), "切勿盲目重建") {
					t.Errorf("error missing recoverable URL/short_code/guidance: %v", err)
				}
			})
		}
	})
}

func TestFeishuOpenPRsCheckDegradationAndRefs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// open_prs explicit array vs missing/null/unchecked.
	openCases := []struct {
		name     string
		raw      string
		wantSync forge.SyncState
		wantPRs  []int
	}{
		{"checked with open PRs", `{"ok":true,"sync_state":"synced","has_open_prs_check":true,"open_prs":[12,15,15]}`, forge.SyncSynced, []int{15}},
		{"checked empty array", `{"ok":true,"sync_state":"synced","has_open_prs_check":true,"open_prs":[]}`, forge.SyncSynced, nil},
		{"checked null array -> conservative unsynced", `{"ok":true,"sync_state":"synced","has_open_prs_check":true,"open_prs":null}`, forge.SyncUnsynced, nil},
		{"checked omitted array -> conservative unsynced", `{"ok":true,"sync_state":"synced","has_open_prs_check":true}`, forge.SyncUnsynced, nil},
		{"unchecked -> conservative unsynced", `{"ok":true,"sync_state":"synced","has_open_prs_check":false,"open_prs":[]}`, forge.SyncUnsynced, nil},
		{"unsynced -> conservative unsynced", `{"ok":true,"sync_state":"unsynced","has_open_prs_check":true,"open_prs":[]}`, forge.SyncUnsynced, nil},
	}
	for _, tc := range openCases {
		t.Run(tc.name, func(t *testing.T) {
			c := &feishu.Client{
				SpaceURI:  "https://acme.feishu.cn/wiki/spc_synth",
				Connector: "fake-conn",
				Runner: &fakeConnRunner{fn: func(context.Context, recordedReq) (forge.ExecResult, error) {
					return forge.ExecResult{ExitCode: 0, Stdout: []byte(tc.raw)}, nil
				}},
			}
			res, err := c.ListOpenPRsReferencing(ctx, "PRP-01A2", 12)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if res.SyncState != tc.wantSync || len(res.PRNumbers) != len(tc.wantPRs) {
				t.Fatalf("ListOpenPRsReferencing = %+v, want sync=%s prs=%v", res, tc.wantSync, tc.wantPRs)
			}
		})
	}

	// Missing status & missing blocked_by degrade honestly; Close & Comment work.
	c := &feishu.Client{
		SpaceURI:  "https://acme.feishu.cn/wiki/spc_synth",
		Connector: "fake-conn",
		Runner: &fakeConnRunner{fn: func(_ context.Context, r recordedReq) (forge.ExecResult, error) {
			switch r.Req.Op {
			case "get":
				return jsonOut(map[string]any{
					"ok": true,
					"item": map[string]any{
						"url":   "https://acme.feishu.cn/wiki/tok_1",
						"title": "[Bug] BUG-C4D5: crash",
						"state": "open",
					},
				}), nil
			case "close", "comment":
				return jsonOut(map[string]any{"ok": true}), nil
			}
			return jsonOut(map[string]any{"ok": false}), nil
		}},
	}
	it, err := c.GetWorkItem(ctx, "BUG-C4D5")
	if err != nil || !it.Degraded || it.DependencyState != forge.DepUnsupported || it.ID != "BUG-C4D5" || it.Kind != forge.KindBug || it.IssueType != "" {
		t.Fatalf("degraded GetWorkItem = (%+v, %v)", it, err)
	}
	if err := c.AddWorkItemComment(ctx, "BUG-C4D5", "note"); err != nil {
		t.Fatalf("AddWorkItemComment err: %v", err)
	}
	closed, err := c.CloseWorkItem(ctx, "BUG-C4D5", forge.CloseWorkItemInput{Status: forge.StatusDone})
	if err != nil || !closed.Degraded {
		t.Fatalf("CloseWorkItem readback still open should be degraded: (%+v, %v)", closed, err)
	}

	// Ref helpers.
	if c.FormatWorkItemRef("PRP-01A2") != "PRP-01A2" || c.FormatWorkItemRef("#12") != "" {
		t.Error("FormatWorkItemRef mismatch")
	}
	if c.HasAutoCloseKeyword("Closes PRP-01A2", "PRP-01A2") {
		t.Error("Feishu HasAutoCloseKeyword must always return false")
	}
	refs := c.ExtractReferencedWorkItems("Ref PRP-01A2 and BUG-C4D5 and PRP-01A2")
	if strings.Join(refs, ",") != "PRP-01A2,BUG-C4D5" {
		t.Errorf("ExtractReferencedWorkItems = %v", refs)
	}

	// Input validation and ListWorkItems branches.
	_, err = c.GetWorkItem(ctx, "#99")
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = c.ListWorkItems(ctx, forge.ListWorkItemsOptions{State: "bogus"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = c.CreateWorkItem(ctx, forge.CreateWorkItemInput{Title: "   "})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = c.CreateWorkItem(ctx, forge.CreateWorkItemInput{Title: "[Jot] x", Status: "bogus"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = c.CloseWorkItem(ctx, "BUG-C4D5", forge.CloseWorkItemInput{Status: forge.StatusBacklog})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = c.CloseWorkItem(ctx, "BUG-C4D5", forge.CloseWorkItemInput{Status: forge.StatusDone, DuplicateOf: "BUG-0001"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	err = c.AddWorkItemComment(ctx, "bad", "hi")
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	err = c.AddWorkItemComment(ctx, "BUG-C4D5", "  ")
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = c.ListOpenPRsReferencing(ctx, "bad", 0)
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

	// ListWorkItems with todo -> StatusBacklog, open blocker -> DepBlocked, and closed state.
	cList := &feishu.Client{
		SpaceURI:  "https://acme.feishu.cn/wiki/spc_synth",
		Connector: "fake-conn",
		Runner: &fakeConnRunner{fn: func(_ context.Context, r recordedReq) (forge.ExecResult, error) {
			if r.Req.Op == "list" {
				return jsonOut(map[string]any{
					"ok":         true,
					"sync_state": "synced",
					"items": []map[string]any{
						{
							"url":        "https://acme.feishu.cn/wiki/tok_2",
							"title":      "[FINAL] blocked feature",
							"state":      "open",
							"kind":       "prp",
							"status":     "todo",
							"blocked_by": []map[string]any{{"id": "PRP-0001", "state": "open"}},
						},
					},
				}), nil
			}
			return jsonOut(map[string]any{"ok": true, "item": nil}), nil
		}},
	}
	lRes, err := cList.ListWorkItems(ctx, forge.ListWorkItemsOptions{State: "open"})
	if err != nil || len(lRes.Items) != 1 || lRes.Items[0].Status != forge.StatusBacklog || lRes.Items[0].DependencyState != forge.DepBlocked {
		t.Fatalf("ListWorkItems = (%+v, %v)", lRes, err)
	}
	// GetWorkItem returning ok:true, item:null -> ErrForgeNotFound.
	_, err = cList.GetWorkItem(ctx, "PRP-9999")
	testutil.AssertErrCode(t, err, errcode.ErrForgeNotFound)

	// UpdateWorkItem(AddBlockedBy) degrades honestly per item without fabricating add_blocked_by payload key.
	updateCalls := 0
	cNoDepWrite := &feishu.Client{
		SpaceURI:  "https://acme.feishu.cn/wiki/spc_synth",
		Connector: "fake-conn",
		Runner: &fakeConnRunner{fn: func(_ context.Context, r recordedReq) (forge.ExecResult, error) {
			if r.Req.Op == "update" {
				updateCalls++
				if _, exists := r.Req.Input["add_blocked_by"]; exists {
					t.Errorf("feishu connector must not receive fabricated add_blocked_by field: %+v", r.Req.Input)
				}
			}
			return jsonOut(map[string]any{
				"ok":         true,
				"sync_state": "synced",
				"item": map[string]any{
					"short_code": "PRP-0002",
					"url":        "https://acme.feishu.cn/wiki/tok_2",
					"title":      "[FINAL] PRP-0002: item",
					"state":      "open",
					"kind":       "prp",
					"status":     "backlog",
				},
			}), nil
		}},
	}
	degOnly, err := cNoDepWrite.UpdateWorkItem(ctx, "PRP-0002", forge.UpdateWorkItemInput{AddBlockedBy: []string{"PRP-0001"}})
	if err != nil || !degOnly.Degraded || updateCalls != 0 || len(degOnly.Warnings) == 0 {
		t.Fatalf("dep-only update on Feishu must degrade with 0 connector update calls: calls=%d item=%+v err=%v", updateCalls, degOnly, err)
	}
	newBody := "updated body"
	degBoth, err := cNoDepWrite.UpdateWorkItem(ctx, "PRP-0002", forge.UpdateWorkItemInput{Body: &newBody, AddBlockedBy: []string{"PRP-0001"}})
	if err != nil || !degBoth.Degraded || updateCalls != 1 {
		t.Fatalf("body+dep update on Feishu must send body without add_blocked_by and degrade: calls=%d item=%+v err=%v", updateCalls, degBoth, err)
	}
}
