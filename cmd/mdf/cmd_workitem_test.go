package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
	"github.com/no7mks/mdf/internal/workitem"
)

const mockGHWorkItemScript = `#!/usr/bin/env python3
import json, os, re, sys

state_path = os.environ["MOCK_GH_STATE"]
with open(state_path, "r") as f:
    st = json.load(f)

args = sys.argv[1:]
stdin_data = sys.stdin.read() if not sys.stdin.isatty() else ""

def save():
    with open(state_path, "w") as f:
        json.dump(st, f)

if st.get("auth_fail"):
    sys.stderr.write("HTTP 401: Unauthorized (gh auth login required)\n")
    sys.exit(4)

endpoint = args[-1] if args else ""
method = "GET"
for i, a in enumerate(args):
    if a == "--method" and i + 1 < len(args):
        method = args[i + 1].upper()

def planning_statuses():
    if st.get("no_preview"):
        return None
    return {"nodes": [
        {"id": "IS_DRAFT", "name": "Draft", "category": {"key": "backlog"}},
        {"id": "IS_BACKLOG", "name": "Backlog", "category": {"key": "backlog"}},
        {"id": "IS_TODO", "name": "Todo", "category": {"key": "planned"}},
        {"id": "IS_INPROG", "name": "In progress", "category": {"key": "started"}},
        {"id": "IS_INREV", "name": "In review", "category": {"key": "started"}},
        {"id": "IS_DONE", "name": "Done", "category": {"key": "completed"}},
        {"id": "IS_NOTPL", "name": "Not planned", "category": {"key": "canceled"}},
        {"id": "IS_DUP", "name": "Duplicate", "category": {"key": "canceled"}},
    ]}

def issue_types():
    if st.get("no_preview"):
        return None
    return {"nodes": [
        {"id": "IT_FEAT", "name": "Feature", "isEnabled": True},
        {"id": "IT_BUG", "name": "Bug", "isEnabled": True},
    ]}

status_id_to_name = {
    "IS_DRAFT": "Draft", "IS_BACKLOG": "Backlog", "IS_TODO": "Todo",
    "IS_INPROG": "In progress", "IS_INREV": "In review", "IS_DONE": "Done",
    "IS_NOTPL": "Not planned", "IS_DUP": "Duplicate",
}
type_id_to_name = {"IT_FEAT": "Feature", "IT_BUG": "Bug"}

def format_issue(it):
    status_obj = None
    if not st.get("no_preview") and it.get("status"):
        status_obj = {"id": "IS_X", "name": it["status"], "category": {"key": "backlog"}}
    type_obj = None
    if not st.get("no_preview") and it.get("issue_type"):
        type_obj = {"id": "IT_X", "name": it["issue_type"], "isEnabled": True}
    blockers = it.get("blocked_by", [])
    b_total = len(blockers)
    if st.get("truncate_blocked_by"):
        b_total = len(blockers) + 2
    subs = it.get("sub_issues", [])
    return {
        "id": f"I_{it['number']}",
        "number": it["number"],
        "title": it["title"],
        "body": it.get("body", ""),
        "state": it.get("state", "OPEN"),
        "stateReason": it.get("state_reason", ""),
        "url": f"https://github.com/acme-test/synth/issues/{it['number']}",
        "updatedAt": "2026-12-26T00:00:00Z",
        "status": status_obj,
        "issueType": type_obj,
        "viewerCanUpdate": it.get("can_update", True),
        "viewerCanSetStatus": it.get("can_set_status", True),
        "viewerCanType": it.get("can_type", True),
        "viewerCanClose": False if st.get("viewer_can_close_false") else it.get("can_close", True),
        "blockedBy": {"totalCount": b_total, "pageInfo": {"hasNextPage": False}, "nodes": blockers},
        "subIssues": {"totalCount": len(subs), "pageInfo": {"hasNextPage": False}, "nodes": subs},
    }

if endpoint == "graphql":
    req = json.loads(stdin_data)
    q = req.get("query", "")
    v = req.get("variables", {})
    counts = st.setdefault("counts", {})

    if "createIssue(" in q:
        counts["createIssue"] = counts.get("createIssue", 0) + 1
        inp = v["input"]
        num = st.get("next_issue", 100)
        st["next_issue"] = num + 1
        sname = status_id_to_name.get(inp.get("statusId", ""), "Backlog")
        if st.get("degraded_draft_fallback") and sname == "Draft":
            sname = "Backlog"
        tname = type_id_to_name.get(inp.get("issueTypeId", ""), "")
        st["issues"][str(num)] = {
            "number": num, "title": inp["title"], "body": inp.get("body", ""),
            "state": "OPEN", "status": sname, "issue_type": tname,
        }
        save()
        print(json.dumps({"data": {"createIssue": {"issue": {"id": f"I_{num}", "number": num}}}}))
        sys.exit(0)

    if "updateIssue(" in q:
        counts["updateIssue"] = counts.get("updateIssue", 0) + 1
        inp = v["input"]
        num = inp["id"].split("_", 1)[1]
        it = st["issues"][num]
        if "title" in inp:
            it["title"] = inp["title"]
        if "body" in inp:
            it["body"] = inp["body"]
        if "issueTypeId" in inp:
            it["issue_type"] = type_id_to_name.get(inp["issueTypeId"], it.get("issue_type", ""))
        if "statusId" in inp:
            it["status"] = status_id_to_name.get(inp["statusId"], it.get("status", ""))
        save()
        print(json.dumps({"data": {"updateIssue": {"issue": {"id": inp["id"], "number": int(num)}}}}))
        sys.exit(0)

    if "setIssueStatus(" in q:
        counts["setIssueStatus"] = counts.get("setIssueStatus", 0) + 1
        inp = v["input"]
        num = inp["issueId"].split("_", 1)[1]
        it = st["issues"][num]
        it["status"] = status_id_to_name.get(inp["statusId"], it.get("status", ""))
        save()
        print(json.dumps({"data": {"setIssueStatus": {"issue": {"id": inp["issueId"], "number": int(num)}}}}))
        sys.exit(0)

    if "closeIssue(" in q:
        counts["closeIssue"] = counts.get("closeIssue", 0) + 1
        inp = v["input"]
        num = inp["issueId"].split("_", 1)[1]
        it = st["issues"][num]
        it["state"] = "CLOSED"
        reason = inp.get("stateReason", "COMPLETED")
        it["state_reason"] = reason
        if reason == "COMPLETED":
            it["status"] = "Done"
        elif reason == "NOT_PLANNED":
            it["status"] = "Not planned"
        elif reason == "DUPLICATE":
            it["status"] = "Duplicate"
        save()
        print(json.dumps({"data": {"closeIssue": {"issue": {"id": inp["issueId"], "number": int(num)}}}}))
        sys.exit(0)

    if "pullRequests(" in q:
        prs = [p for p in st.get("prs", []) if p.get("state") == "open"]
        total = len(prs) + (2 if st.get("truncate_prs") else 0)
        nodes = [{"number": p["number"], "title": p["title"], "body": p.get("body", "")} for p in prs]
        print(json.dumps({"data": {"repository": {"pullRequests": {
            "totalCount": total, "pageInfo": {"hasNextPage": False}, "nodes": nodes,
        }}}}))
        sys.exit(0)

    if "issue(number:" in q:
        num = str(v["number"])
        it = st["issues"].get(num)
        node = format_issue(it) if it else None
        print(json.dumps({"data": {"repository": {
            "planningStatuses": planning_statuses(),
            "issueTypes": issue_types(),
            "issue": node,
        }}}))
        sys.exit(0)

    if "issues(" in q:
        want_states = set(v.get("states", ["OPEN"]))
        nodes = [format_issue(it) for it in st["issues"].values() if it.get("state", "OPEN") in want_states]
        print(json.dumps({"data": {"repository": {
            "viewerCanCreateIssues": True,
            "planningStatuses": planning_statuses(),
            "issueTypes": issue_types(),
            "issues": {"totalCount": len(nodes), "pageInfo": {"hasNextPage": False}, "nodes": nodes},
        }}}))
        sys.exit(0)

    # Repo meta
    print(json.dumps({"data": {"repository": {
        "id": "R_SYNTH",
        "viewerCanCreateIssues": True,
        "planningStatuses": planning_statuses(),
        "issueTypes": issue_types(),
    }}}))
    sys.exit(0)

# REST endpoints
m_comment = re.search(r"/issues/(\d+)/comments$", endpoint)
if m_comment and method == "POST":
    body = json.loads(stdin_data).get("body", "")
    if st.get("comments") is None:
        st["comments"] = []
    st["comments"].append({"issue": int(m_comment.group(1)), "body": body})
    if st.get("counts") is None:
        st["counts"] = {}
    st["counts"]["addComment"] = st["counts"].get("addComment", 0) + 1
    save()
    print(json.dumps({"id": len(st["comments"])}))
    sys.exit(0)

if "/pulls" in endpoint:
    if st.get("prs") is None:
        st["prs"] = []
    if st.get("counts") is None:
        st["counts"] = {}
    base_path = endpoint.split("?", 1)[0]
    m_pr_merge = re.search(r"/pulls/(\d+)/merge$", base_path)
    m_pr_one = re.search(r"/pulls/(\d+)$", base_path)
    if m_pr_merge and method == "PUT":
        num = int(m_pr_merge.group(1))
        for p in st.setdefault("prs", []):
            if p["number"] == num:
                p["state"] = "closed"
                p["merged"] = True
                p["merge_commit_sha"] = p["head"]["sha"]
                st.setdefault("counts", {})["mergePR"] = st["counts"].get("mergePR", 0) + 1
                save()
                print(json.dumps({"sha": p["head"]["sha"], "merged": True, "message": "merged"}))
                sys.exit(0)
        sys.stderr.write("HTTP 404: not found\n")
        sys.exit(1)
    if m_pr_one and method == "GET":
        num = int(m_pr_one.group(1))
        for p in st.get("prs", []):
            if p["number"] == num:
                print(json.dumps(p))
                sys.exit(0)
        sys.stderr.write("HTTP 404: not found\n")
        sys.exit(1)
    if base_path.endswith("/pulls") and method == "GET":
        head_q = ""
        if "head=" in endpoint:
            from urllib.parse import parse_qs, urlparse
            qs = parse_qs(urlparse(endpoint).query)
            head_q = qs.get("head", [""])[0]
        res = []
        for p in st.get("prs", []):
            if not head_q or head_q.endswith(":" + p["head"]["ref"]):
                res.append(p)
        print(json.dumps(res))
        sys.exit(0)
    if base_path.endswith("/pulls") and method == "POST":
        inp = json.loads(stdin_data)
        num = st.get("next_pr", 500)
        st["next_pr"] = num + 1
        head_sha = st.get("head_sha", "0" * 40)
        pr_obj = {
            "number": num, "state": "open", "draft": inp.get("draft", False),
            "title": inp["title"], "body": inp.get("body", ""), "merged": False,
            "html_url": f"https://github.com/acme-test/synth/pull/{num}",
            "head": {"sha": head_sha, "ref": inp["head"], "repo": {"full_name": "acme-test/synth"}},
            "base": {"sha": head_sha, "ref": inp["base"], "repo": {"full_name": "acme-test/synth"}},
            "created_at": "2026-12-26T00:00:00Z",
        }
        st.setdefault("prs", []).append(pr_obj)
        st.setdefault("counts", {})["createPR"] = st["counts"].get("createPR", 0) + 1
        save()
        print(json.dumps(pr_obj))
        sys.exit(0)

sys.stderr.write(f"mock gh unhandled: {method} {endpoint}\n")
sys.exit(1)
`

type mockGHState struct {
	Issues                map[string]map[string]any `json:"issues"`
	PRs                   []map[string]any          `json:"prs"`
	Comments              []map[string]any          `json:"comments"`
	Counts                map[string]int            `json:"counts"`
	NextIssue             int                       `json:"next_issue"`
	NextPR                int                       `json:"next_pr"`
	HeadSHA               string                    `json:"head_sha"`
	AuthFail              bool                      `json:"auth_fail"`
	NoPreview             bool                      `json:"no_preview"`
	DegradedDraftFallback bool                      `json:"degraded_draft_fallback"`
	TruncateBlockedBy     bool                      `json:"truncate_blocked_by"`
	TruncatePRs           bool                      `json:"truncate_prs"`
	ViewerCanCloseFalse   bool                      `json:"viewer_can_close_false"`
}

func setupMockGH(t *testing.T, initial mockGHState) (statePath string, env []string) {
	t.Helper()
	binDir := t.TempDir()
	cfgHome := t.TempDir()
	statePath = filepath.Join(binDir, "state.json")
	if initial.Issues == nil {
		initial.Issues = map[string]map[string]any{}
	}
	if initial.PRs == nil {
		initial.PRs = []map[string]any{}
	}
	if initial.Comments == nil {
		initial.Comments = []map[string]any{}
	}
	if initial.Counts == nil {
		initial.Counts = map[string]int{}
	}
	if initial.NextIssue == 0 {
		initial.NextIssue = 100
	}
	if initial.NextPR == 0 {
		initial.NextPR = 500
	}
	writeMockGHState(t, statePath, initial)

	ghBin := filepath.Join(binDir, "gh")
	if err := os.WriteFile(ghBin, []byte(mockGHWorkItemScript), 0o755); err != nil {
		t.Fatal(err)
	}
	env = []string{
		"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"MOCK_GH_STATE=" + statePath,
		"MDF_CONFIG_HOME=" + cfgHome,
		"XDG_CONFIG_HOME=" + cfgHome,
		"HOME=" + cfgHome,
	}
	return statePath, env
}

func writeMockGHState(t *testing.T, statePath string, st mockGHState) {
	t.Helper()
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func readMockGHState(t *testing.T, statePath string) mockGHState {
	t.Helper()
	b, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var st mockGHState
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func envValue(env []string, key string) string {
	pfx := key + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, pfx) {
			return strings.TrimPrefix(kv, pfx)
		}
	}
	return ""
}

func TestWorkItemCLI_JotPromoteRFCAndTree_N5A02_N5A03(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	cfgYAML := "trunk: v4\nmerge_mode: pr\nreview_policy:\n  min_reviewers: 2\n"
	baseDir, repoDir, _ := initDeliveryRepoWithBare(t, cfgYAML)
	runGitDel(t, repoDir, "add", ".")
	runGitDel(t, repoDir, "commit", "-m", "chore: init")

	statePath, env := setupMockGH(t, mockGHState{
		Issues: map[string]map[string]any{
			"10": {"number": 10, "title": "[Jot] closed idea", "state": "CLOSED", "status": "Done"},
			"11": {"number": 11, "title": "[FINAL] done design", "state": "OPEN", "status": "Backlog", "issue_type": "Feature"},
			"12": {"number": 12, "title": "[RFC v1] half promoted", "state": "OPEN", "status": "Draft"},
			"50": {"number": 50, "title": "[RFC v1] unify api", "body": "initial v1 body", "state": "OPEN", "status": "In review", "issue_type": "Feature"},
		},
	})
	cfgHome := envValue(env, "MDF_CONFIG_HOME")
	userCfg := "stages:\n  rfc_review:\n    - harness: codex\n      model: helium\n    - harness: claude\n      model: carbon\n"
	if err := os.WriteFile(filepath.Join(cfgHome, "config.yaml"), []byte(userCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1) Local private jot & list
	code, out, errS := runCLIWithEnv(t, bin, repoDir, env, "jot", "--local", "--repo", "acme-test/synth", "clip button")
	if code != 0 || errS != "" || !strings.Contains(out, `"created_local"`) {
		t.Fatalf("jot --local failed: code=%d out=%s err=%s", code, out, errS)
	}
	code, out, errS = runCLIWithEnv(t, bin, repoDir, env, "jot", "list", "--local", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, "clip button") {
		t.Fatalf("jot list --local failed: code=%d out=%s err=%s", code, out, errS)
	}

	// 2) Remote jot
	code, out, errS = runCLIWithEnv(t, bin, repoDir, env, "jot", "--repo", "acme-test/synth", "new remote idea")
	if code != 0 || errS != "" || !strings.Contains(out, `"[Jot] new remote idea"`) {
		t.Fatalf("remote jot failed: code=%d out=%s err=%s", code, out, errS)
	}

	// 3) N-5A-02: promote rejects closed & [FINAL] with 0 writes and 0 FS side effects
	snap := testutil.SnapshotDir(t, baseDir)
	code, out, errS = runCLIWithEnv(t, bin, repoDir, env, "jot", "promote", "#10", "--to", "prp", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	code, out, errS = runCLIWithEnv(t, bin, repoDir, env, "jot", "promote", "#11", "--to", "bug", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	testutil.AssertRepoUnchanged(t, baseDir, snap)
	st := readMockGHState(t, statePath)
	if st.Counts["updateIssue"] != 0 {
		t.Fatalf("expected 0 updateIssue on rejected promote, got %d", st.Counts["updateIssue"])
	}
	// Paired recovery: promote half-promoted #12 in place (same ID, 0 new creates)
	beforeCreates := st.Counts["createIssue"]
	code, out, errS = runCLIWithEnv(t, bin, repoDir, env, "jot", "promote", "#12", "--to", "prp", "--open-review", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"#12"`) || !strings.Contains(out, `"in_review"`) {
		t.Fatalf("promote #12 recovery failed: code=%d out=%s err=%s", code, out, errS)
	}
	if readMockGHState(t, statePath).Counts["createIssue"] != beforeCreates {
		t.Fatalf("jot promote must not create duplicate issues")
	}

	// 4) N-5A-03: rfc (via prp review alias) blind review quorum, duplicate-ID guard, sanitization, version bump & finalize
	r1File := filepath.Join(t.TempDir(), "r1.json")
	_ = os.WriteFile(r1File, []byte(`{"reviewer":"codex/helium","verdict":"approve","body":"saw /Users/dev/x /private/tmp/y ghp_secret12345678 and /api/v1/items"}`), 0o644)
	r2File := filepath.Join(t.TempDir(), "r2.json")
	_ = os.WriteFile(r2File, []byte(`{"reviewer":"claude/carbon","verdict":"approve","summary":"lgtm"}`), 0o644)

	// Record r1 twice -> still 1/2 -> publish-round & finalize blocked with 0 remote writes!
	code, _, errS = runCLIWithEnv(t, bin, repoDir, env, "prp", "review", "#50", "--record-review", r1File, "--repo", "acme-test/synth")
	if code != 0 || errS != "" {
		t.Fatalf("record r1 failed: code=%d err=%s", code, errS)
	}
	code, _, errS = runCLIWithEnv(t, bin, repoDir, env, "rfc", "#50", "--record-review", r1File, "--repo", "acme-test/synth")
	if code != 0 || errS != "" {
		t.Fatalf("record r1 dup failed: code=%d err=%s", code, errS)
	}
	code, out, errS = runCLIWithEnv(t, bin, repoDir, env, "rfc", "#50", "--publish-round", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	code, out, errS = runCLIWithEnv(t, bin, repoDir, env, "rfc", "#50", "--finalize", "--owner-confirmed", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	if readMockGHState(t, statePath).Counts["addComment"] != 0 {
		t.Fatalf("expected 0 comments before quorum")
	}

	// Record r2 -> publish-round sanitizes secrets/paths
	code, _, errS = runCLIWithEnv(t, bin, repoDir, env, "rfc", "#50", "--record-review", r2File, "--repo", "acme-test/synth")
	if code != 0 || errS != "" {
		t.Fatalf("record r2 failed: code=%d err=%s", code, errS)
	}
	code, out, errS = runCLIWithEnv(t, bin, repoDir, env, "rfc", "#50", "--publish-round", "--adjudication", "ok", "--repo", "acme-test/synth")
	if code != 0 || errS != "" {
		t.Fatalf("publish-round failed: code=%d out=%s err=%s", code, out, errS)
	}
	st = readMockGHState(t, statePath)
	if len(st.Comments) != 1 {
		t.Fatalf("expected 1 comment, got %d", len(st.Comments))
	}
	cBody := st.Comments[0]["body"].(string)
	for _, leak := range []string{"/Users/dev", "/private/tmp/y", "ghp_secret12345678"} {
		if strings.Contains(cBody, leak) {
			t.Fatalf("published RFC comment leaked %q: %s", leak, cBody)
		}
	}
	if !strings.Contains(cBody, "/api/v1/items") {
		t.Fatalf("sanitization damaged normal API path: %s", cBody)
	}

	// Missing --owner-confirmed blocked; recovery with --owner-confirmed finalizes to [FINAL] + Backlog
	code, out, errS = runCLIWithEnv(t, bin, repoDir, env, "rfc", "#50", "--finalize", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	code, out, errS = runCLIWithEnv(t, bin, repoDir, env, "rfc", "#50", "--finalize", "--owner-confirmed", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"[FINAL] unify api"`) {
		t.Fatalf("finalize recovery failed: code=%d out=%s err=%s", code, out, errS)
	}

	// 5) tree, prp tree, next?, and --offline
	for _, argv := range [][]string{
		{"tree", "--repo", "acme-test/synth"},
		{"prp", "tree", "--offline"},
		{"next?", "--offline", "--kind", "prp"},
	} {
		code, out, errS = runCLIWithEnv(t, bin, repoDir, env, argv...)
		if code != 0 || errS != "" || !strings.Contains(out, `"sync_state": "synced"`) {
			t.Fatalf("cmd %v failed: code=%d out=%s err=%s", argv, code, out, errS)
		}
	}
}

func TestWorkItemCLI_StartThreeStatesAndFix_N5A04_N5A05_N5A06(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	cfgYAML := "trunk: v4\nmerge_mode: pr\n"
	baseDir, repoDir, _ := initDeliveryRepoWithBare(t, cfgYAML)
	runGitDel(t, repoDir, "add", ".")
	runGitDel(t, repoDir, "commit", "-m", "chore: init")
	runGitDel(t, repoDir, "branch", "support/1.2")

	// State 1: No Forge remote -> direct start #id / fix #id returns ERR_FORGE_UNAVAILABLE (0 side effects);
	// ordinary start <branch> --from support/1.2 --issue #115 succeeds offline with warnings in JSON and stderr=="".
	_, envNoForge := setupMockGH(t, mockGHState{})
	snapNoForge := testutil.SnapshotDir(t, baseDir)
	code, out, errS := runCLIWithEnv(t, bin, repoDir, envNoForge, "start", "#115")
	testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrForgeUnavailable)
	code, out, errS = runCLIWithEnv(t, bin, repoDir, envNoForge, "fix", "#115")
	testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrForgeUnavailable)
	testutil.AssertRepoUnchanged(t, baseDir, snapNoForge)

	code, out, errS = runCLIWithEnv(t, bin, repoDir, envNoForge, "start", "fix/sup-115", "--from", "support/1.2", "--issue", "#115")
	if code != 0 || errS != "" {
		t.Fatalf("offline start --from support/1.2 --issue #115 failed: code=%d out=%s err=%s", code, out, errS)
	}
	if !strings.Contains(out, `"target_ref": "support/1.2"`) || !strings.Contains(out, `"issue_ref": "#115"`) || !strings.Contains(out, `"warnings"`) {
		t.Fatalf("unexpected offline start output: %s", out)
	}

	// State 3: Forge repo with truncated blockedBy (DepUnknown), degraded [Jot], [RFC v2], open blocker, wrong kind for fix
	statePath, env := setupMockGH(t, mockGHState{
		TruncateBlockedBy: true,
		Issues: map[string]map[string]any{
			"20": {"number": 20, "title": "[Jot] degraded jot", "state": "OPEN", "status": "Backlog"},
			"21": {"number": 21, "title": "[RFC v2] wip", "state": "OPEN", "status": "In review", "issue_type": "Feature"},
			"22": {"number": 22, "title": "[FINAL] blocked prp", "state": "OPEN", "status": "Backlog", "issue_type": "Feature",
				"blocked_by": []map[string]any{{"number": 99, "title": "blocker", "state": "OPEN"}}},
			"23": {"number": 23, "title": "[FINAL] ready todo", "state": "OPEN", "status": "Todo", "issue_type": "Feature"},
			"24": {"number": 24, "title": "[Bug] real bug", "state": "OPEN", "status": "Backlog", "issue_type": "Bug"},
		},
	})

	// N-5A-04: truncated blockedBy -> ERR_WORKITEM_BLOCKED, zero side effects
	snap := testutil.SnapshotDir(t, baseDir)
	for _, argv := range [][]string{
		{"start", "#23", "--repo", "acme-test/synth"},
		{"fix", "#24", "--repo", "acme-test/synth"},
		{"start", "feat/x", "--issue", "#23", "--repo", "acme-test/synth"},
	} {
		code, out, errS = runCLIWithEnv(t, bin, repoDir, env, argv...)
		testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	}
	testutil.AssertRepoUnchanged(t, baseDir, snap)

	// Clear truncation; test N-5A-05 ([Jot], [RFC v2], open blocker) & N-5A-06 (fix on [FINAL]/[Jot])
	st := readMockGHState(t, statePath)
	st.TruncateBlockedBy = false
	writeMockGHState(t, statePath, st)

	snap = testutil.SnapshotDir(t, baseDir)
	for _, argv := range [][]string{
		{"start", "#20", "--repo", "acme-test/synth"},
		{"start", "#21", "--repo", "acme-test/synth"},
		{"start", "#22", "--repo", "acme-test/synth"},
		{"fix", "#23", "--repo", "acme-test/synth"},
		{"fix", "#20", "--repo", "acme-test/synth"},
	} {
		code, out, errS = runCLIWithEnv(t, bin, repoDir, env, argv...)
		testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	}
	testutil.AssertRepoUnchanged(t, baseDir, snap)

	// Paired recovery: Todo [FINAL] #23 starts cleanly with --from support/1.2; non-partial duplicate blocked!
	code, out, errS = runCLIWithEnv(t, bin, repoDir, env, "start", "feat/23-sup", "--from", "support/1.2", "--issue", "#23", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"target_ref": "support/1.2"`) {
		t.Fatalf("start #23 recovery failed: code=%d out=%s err=%s", code, out, errS)
	}
	snap = testutil.SnapshotDir(t, baseDir)
	code, out, errS = runCLIWithEnv(t, bin, repoDir, env, "start", "feat/23-dup", "--issue", "#23", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	testutil.AssertRepoUnchanged(t, baseDir, snap)

	// Ready [Bug] #24 starts via mdf fix #24 --once!
	code, out, errS = runCLIWithEnv(t, bin, repoDir, env, "fix", "#24", "--once", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"fix/24-real-bug"`) {
		t.Fatalf("fix #24 recovery failed: code=%d out=%s err=%s", code, out, errS)
	}
}

func TestWorkItemCLI_BugRegressionPartialAndCloseOut_N5A07_N5A08_N5A09(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	testCountFile := filepath.Join(t.TempDir(), "test-runs.log")
	cfgYAML := fmt.Sprintf(`trunk: v4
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
`)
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
	t.Run("case_100", func(t *testing.T) {
		t.Skip("still skipped")
	})
}
`, testCountFile))
	writeFileDel(t, repoDir, "docs/system/app.md", "# App\n\n`pkg/app/app.go` returns Val().\n")
	runGitDel(t, repoDir, "add", ".")
	runGitDel(t, repoDir, "commit", "-m", "chore: initial app")
	runGitDel(t, repoDir, "remote", "add", "origin", bareDir)
	runGitDel(t, repoDir, "push", "-u", "origin", "v4")

	readRunCount := func() int {
		b, err := os.ReadFile(testCountFile)
		if err != nil {
			return 0
		}
		return strings.Count(string(b), "run\n")
	}

	statePath, env := setupMockGH(t, mockGHState{
		Issues: map[string]map[string]any{
			"42": {"number": 42, "title": "[Bug] skipped regression", "body": "Regression: app:TestBug/case_100", "state": "OPEN", "status": "Backlog", "issue_type": "Bug"},
			"43": {"number": 43, "title": "[Bug] undeclared regression", "body": "no explicit test", "state": "OPEN", "status": "Backlog", "issue_type": "Bug"},
		},
	})

	// Create private local jot to prove close-out NEVER touches it (N-5A-09).
	code, jotOut, errS := runCLIWithEnv(t, bin, repoDir, env, "jot", "--local", "--repo", "acme-test/synth", "keep me safe")
	if code != 0 || errS != "" {
		t.Fatalf("jot --local failed: %d %s %s", code, jotOut, errS)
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
	code, out, errS := runCLIWithEnv(t, bin, repoDir, env, "fix", "#42", "--once", "--repo", "acme-test/synth")
	if code != 0 || errS != "" {
		t.Fatalf("fix #42 failed: code=%d out=%s err=%s", code, out, errS)
	}
	wt42 := filepath.Join(baseDir, "repo-worktrees", "fix-42-skipped-regression")
	writeFileDel(t, wt42, "pkg/app/app.go", "package app\n\nfunc Val() int { return 2 }\n")
	runGitDel(t, wt42, "add", ".")
	runGitDel(t, wt42, "commit", "-m", "Closes #42: partial test subject")
	passAllThreeDomains(t, bin, wt42, env)

	// Update mock HeadSHA
	head42 := runGitDel(t, wt42, "rev-parse", "HEAD")
	st := readMockGHState(t, statePath)
	st.HeadSHA = head42
	writeMockGHState(t, statePath, st)

	// N-5A-07: TestBug/case_100 was skipped (suite exited 0) -> pr, merge, and cached fix --yolo ALL blocked with 0 dispatches & 0 .git writes!
	runsBefore := readRunCount()
	snap := testutil.SnapshotDir(t, baseDir)
	code, out, errS = runCLIWithEnv(t, bin, wt42, env, "pr", "--no-watch", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	code, out, errS = runCLIWithEnv(t, bin, wt42, env, "merge", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	code, out, errS = runCLIWithEnv(t, bin, wt42, env, "fix", "#42", "--yolo", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	if readRunCount() != runsBefore {
		t.Fatalf("blocked pr/merge/cached-fix must dispatch 0 tests, got +%d", readRunCount()-runsBefore)
	}
	testutil.AssertRepoUnchanged(t, baseDir, snap)

	// Recovery for N-5A-07: unskip TestBug/case_100, run single verify (check ModuleReport omits recorded_tests), commit, pass cr/fa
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
	head42 = runGitDel(t, wt42, "rev-parse", "HEAD")
	st = readMockGHState(t, statePath)
	st.HeadSHA = head42
	writeMockGHState(t, statePath, st)

	runsBefore = readRunCount()
	code, verOut, errS := runCLIWithEnv(t, bin, wt42, env, "verify", "--no-cache")
	if code != 0 || errS != "" {
		t.Fatalf("verify recovery failed: %d %s %s", code, verOut, errS)
	}
	if readRunCount()-runsBefore != 1 {
		t.Fatalf("expected exactly 1 test_cmd run during verify, got %d", readRunCount()-runsBefore)
	}
	if strings.Contains(verOut, `"recorded_tests"`) {
		t.Fatalf("public verify JSON must NOT leak recorded_tests: %s", verOut)
	}
	// Pass cr & fa
	passAllThreeDomains(t, bin, wt42, env)

	// N-5A-08: --partial blocks auto-closing keywords in commit subject / --title / --body / merge -m (0 side effects!)
	snap = testutil.SnapshotDir(t, baseDir)
	code, out, errS = runCLIWithEnv(t, bin, wt42, env, "pr", "--partial", "--no-watch", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	code, out, errS = runCLIWithEnv(t, bin, wt42, env, "pr", "--partial", "--title", "feat: ok", "--body", "Fixes #42", "--no-watch", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	code, out, errS = runCLIWithEnv(t, bin, wt42, env, "merge", "--partial", "-m", "Resolves #42", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	testutil.AssertRepoUnchanged(t, baseDir, snap)

	// Recovery for N-5A-08 & N-5A-07: pr --partial with safe "Ref #42" succeeds with 0 extra test dispatches & syncs In review!
	runsBefore = readRunCount()
	code, out, errS = runCLIWithEnv(t, bin, wt42, env, "pr", "--partial", "--title", "fix: part 1", "--body", "Ref #42", "--no-watch", "--repo", "acme-test/synth")
	if code != 0 || errS != "" {
		t.Fatalf("pr --partial recovery failed: code=%d out=%s err=%s", code, out, errS)
	}
	if readRunCount() != runsBefore {
		t.Fatalf("pr submit with green recorded_tests must dispatch 0 extra tests")
	}
	if readMockGHState(t, statePath).Issues["42"]["status"] != "In review" {
		t.Fatalf("expected #42 status In review after pr submit, got %+v", readMockGHState(t, statePath).Issues["42"])
	}

	// Simulate landing on origin/v4 and test N-5A-09: close-out --partial cleans local tree but closeIssue == 0!
	runGitDel(t, repoDir, "fetch", "origin")
	runGitDel(t, repoDir, "merge", "--no-ff", "origin/fix/42-skipped-regression", "-m", "Merge #42 part 1")
	runGitDel(t, repoDir, "push", "origin", "v4")

	code, out, errS = runCLIWithEnv(t, bin, repoDir, env, "close-out", "--branch", "fix/42-skipped-regression", "--partial", "--repo", "acme-test/synth")
	if code != 0 || errS != "" {
		t.Fatalf("close-out --partial failed: code=%d out=%s err=%s", code, out, errS)
	}
	if !strings.Contains(out, `"worktree_removed": true`) || !strings.Contains(out, `"issue_closed": false`) || !strings.Contains(out, `"warnings"`) {
		t.Fatalf("unexpected close-out --partial output: %s", out)
	}
	if readMockGHState(t, statePath).Counts["closeIssue"] != 0 {
		t.Fatalf("close-out --partial must NOT call closeIssue")
	}

	// Control: KindBug #43 without Regression: passes with no_regression_test_declared warning, then non-partial close-out closes #43!
	code, out, errS = runCLIWithEnv(t, bin, repoDir, env, "fix", "#43", "--once", "--repo", "acme-test/synth")
	if code != 0 || errS != "" {
		t.Fatalf("fix #43 failed: code=%d out=%s err=%s", code, out, errS)
	}
	wt43 := filepath.Join(baseDir, "repo-worktrees", "fix-43-undeclared-regression")
	writeFileDel(t, wt43, "pkg/app/app.go", "package app\n\nfunc Val() int { return 3 }\n")
	writeFileDel(t, wt43, "pkg/app/app_test.go", "package app\n\nimport \"testing\"\n\nfunc TestBug(t *testing.T) { if Val() != 3 { t.Fatal() } }\n")
	runGitDel(t, wt43, "add", ".")
	runGitDel(t, wt43, "commit", "-m", "fix: undeclared bug")
	passAllThreeDomains(t, bin, wt43, env)
	st = readMockGHState(t, statePath)
	st.HeadSHA = runGitDel(t, wt43, "rev-parse", "HEAD")
	writeMockGHState(t, statePath, st)

	code, out, errS = runCLIWithEnv(t, bin, wt43, env, "pr", "--no-watch", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, "no_regression_test_declared") {
		t.Fatalf("undeclared KindBug pr failed or missing warning: code=%d out=%s err=%s", code, out, errS)
	}

	// Merge #43, mark PR merged in mock, and run non-partial close-out -> closes #43!
	runGitDel(t, repoDir, "fetch", "origin")
	runGitDel(t, repoDir, "merge", "--no-ff", "origin/fix/43-undeclared-regression", "-m", "Merge #43")
	runGitDel(t, repoDir, "push", "origin", "v4")
	st = readMockGHState(t, statePath)
	for i := range st.PRs {
		if st.PRs[i]["head"].(map[string]any)["ref"] == "fix/43-undeclared-regression" {
			st.PRs[i]["state"] = "closed"
			st.PRs[i]["merged"] = true
		}
	}
	writeMockGHState(t, statePath, st)

	code, out, errS = runCLIWithEnv(t, bin, repoDir, env, "close-out", "--branch", "fix/43-undeclared-regression", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"issue_closed": true`) || !strings.Contains(out, `"issue_status": "done"`) {
		t.Fatalf("non-partial close-out recovery failed: code=%d out=%s err=%s", code, out, errS)
	}
	if readMockGHState(t, statePath).Counts["closeIssue"] != 1 {
		t.Fatalf("expected closeIssue == 1 on final close-out")
	}

	// Verify private jots file SHA-256 is 100% untouched after close-out!
	jotAfter, _ := os.ReadFile(jotEnv.Data.Path)
	jotHashAfter := sha256.Sum256(jotAfter)
	if hex.EncodeToString(jotHashBefore[:]) != hex.EncodeToString(jotHashAfter[:]) {
		t.Fatalf("private jots file was modified by close-out!")
	}
}

func TestWorkItemCLI_InvalidUsage_N5A10(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	baseDir, repoDir, _ := initDeliveryRepoWithBare(t, "trunk: v4\nmerge_mode: pr\n")
	runGitDel(t, repoDir, "add", ".")
	runGitDel(t, repoDir, "commit", "-m", "chore: init")
	_, env := setupMockGH(t, mockGHState{})

	snap := testutil.SnapshotDir(t, baseDir)
	badCases := [][]string{
		{"jot", "--bogus"},
		{"jot", "promote", "#1", "--to", "invalid"},
		{"rfc", "#1", "--unknown"},
		{"prp", "bogus"},
		{"tree", "--kind", "invalid"},
		{"fix", "--require-test", "badformat"},
		{"start", "feat/x", "--issue", ""},
		{"close-out", "--close-reason", "bogus"},
		{"close-out", "--duplicate-of", "#2"},
	}
	for _, argv := range badCases {
		code, out, errS := runCLIWithEnv(t, bin, repoDir, env, argv...)
		testutil.AssertExitErrCode(t, code, out, errS, 2, errcode.ErrInvalidUsage)
	}
	testutil.AssertRepoUnchanged(t, baseDir, snap)

	// Immediate recovery on the same repo succeeds.
	code, out, errS := runCLIWithEnv(t, bin, repoDir, env, "help", "fix")
	if code != 0 || errS != "" || !strings.Contains(out, "mdf fix") {
		t.Fatalf("recovery 'mdf help fix' failed: code=%d out=%s err=%s", code, out, errS)
	}
}

func TestWorkItemCLI_CloseOutAntiMiscloseMatrix_N5A09(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)

	cases := []struct {
		name        string
		setupState  func(*mockGHState)
		deleteStore bool
		extraFlags  []string
		wantWarnSub string
	}{
		{
			name:        "keep_issue_open",
			extraFlags:  []string{"--keep-issue-open"},
			wantWarnSub: "--keep-issue-open",
		},
		{
			name: "other_open_pr_referencing",
			setupState: func(st *mockGHState) {
				st.PRs = append(st.PRs, map[string]any{
					"number": 502, "state": "open", "title": "Part 2", "body": "Ref #70", "merged": false,
					"head": map[string]any{"sha": st.HeadSHA, "ref": "feat/part2", "repo": map[string]any{"full_name": "acme-test/synth"}},
					"base": map[string]any{"sha": st.HeadSHA, "ref": "v4", "repo": map[string]any{"full_name": "acme-test/synth"}},
				})
			},
			wantWarnSub: "other open PR",
		},
		{
			name: "open_sub_issues",
			setupState: func(st *mockGHState) {
				st.Issues["70"]["sub_issues"] = []map[string]any{{"number": 71, "title": "sub", "state": "OPEN"}}
			},
			wantWarnSub: "open sub-issue",
		},
		{
			name: "pagination_incomplete_open_prs",
			setupState: func(st *mockGHState) {
				st.TruncatePRs = true
			},
			wantWarnSub: "query incomplete",
		},
		{
			name: "viewer_cannot_close",
			setupState: func(st *mockGHState) {
				st.ViewerCanCloseFalse = true
			},
			wantWarnSub: "permission to close",
		},
		{
			name:        "deleted_store_multi_ref_ambiguous",
			deleteStore: true,
			setupState: func(st *mockGHState) {
				st.PRs[0]["body"] = "Ref #70 and #71"
			},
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

			stInit := mockGHState{
				Issues: map[string]map[string]any{
					"70": {"number": 70, "title": "[FINAL] feature", "state": "OPEN", "status": "Backlog", "issue_type": "Feature"},
					"71": {"number": 71, "title": "[FINAL] other", "state": "OPEN", "status": "Backlog", "issue_type": "Feature"},
				},
			}
			statePath, env := setupMockGH(t, stInit)

			code, out, errS := runCLIWithEnv(t, bin, repoDir, env, "start", "feat/70-part", "--issue", "#70", "--repo", "acme-test/synth")
			if code != 0 || errS != "" {
				t.Fatalf("start failed: %d %s %s", code, out, errS)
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

			st := readMockGHState(t, statePath)
			st.HeadSHA = headOID
			st.PRs = []map[string]any{{
				"number": 501, "state": "closed", "title": "Part 1", "body": "Ref #70", "merged": true,
				"merge_commit_sha": headOID,
				"head":             map[string]any{"sha": headOID, "ref": "feat/70-part", "repo": map[string]any{"full_name": "acme-test/synth"}},
				"base":             map[string]any{"sha": headOID, "ref": "v4", "repo": map[string]any{"full_name": "acme-test/synth"}},
			}}
			if tc.setupState != nil {
				tc.setupState(&st)
			}
			writeMockGHState(t, statePath, st)

			if tc.deleteStore {
				_ = os.Remove(filepath.Join(repoDir, ".git", "mdf", "deliveries", "feat-70-part.json"))
			}

			argv := append([]string{"close-out", "--branch", "feat/70-part", "--repo", "acme-test/synth"}, tc.extraFlags...)
			code, out, errS = runCLIWithEnv(t, bin, repoDir, env, argv...)
			if code != 0 || errS != "" {
				t.Fatalf("close-out failed: code=%d out=%s err=%s", code, out, errS)
			}
			if !strings.Contains(out, `"worktree_removed": true`) || !strings.Contains(out, `"issue_closed": false`) {
				t.Fatalf("expected local cleanup + issue_closed=false, got: %s", out)
			}
			if !strings.Contains(out, tc.wantWarnSub) {
				t.Fatalf("expected warning containing %q, got: %s", tc.wantWarnSub, out)
			}
			if readMockGHState(t, statePath).Counts["closeIssue"] != 0 {
				t.Fatalf("closeIssue count must be 0 for %s", tc.name)
			}
		})
	}
}

func TestWorkItemCLI_FixYoloFirstRunDeletedBindingAndStaleMergedRace(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	testCountFile := filepath.Join(t.TempDir(), "runs.log")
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
	writeFileDel(t, repoDir, "go.mod", "module example.com/race\n\ngo 1.23\n")
	writeFileDel(t, repoDir, "pkg/app/app.go", "package app\n\nfunc V() int { return 1 }\n")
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
	t.Run("case_1", func(t *testing.T) { t.Skip("skipped") })
}
`, testCountFile))
	writeFileDel(t, repoDir, "docs/system/app.md", "# App\n\n`pkg/app/app.go`.\n")
	runGitDel(t, repoDir, "add", ".")
	runGitDel(t, repoDir, "commit", "-m", "chore: init")
	runGitDel(t, repoDir, "remote", "add", "origin", bareDir)
	runGitDel(t, repoDir, "push", "-u", "origin", "v4")

	readRuns := func() int {
		b, _ := os.ReadFile(testCountFile)
		return strings.Count(string(b), "run\n")
	}

	statePath, env := setupMockGH(t, mockGHState{
		Issues: map[string]map[string]any{
			"88": {"number": 88, "title": "[Bug] yolo race", "body": "Regression: app:TestBug/case_1", "state": "OPEN", "status": "Backlog", "issue_type": "Bug"},
		},
	})

	// Start fix #88
	code, out, errS := runCLIWithEnv(t, bin, repoDir, env, "fix", "#88", "--once", "--repo", "acme-test/synth")
	if code != 0 || errS != "" {
		t.Fatalf("fix #88 start: %d %s %s", code, out, errS)
	}
	wt := filepath.Join(baseDir, "repo-worktrees", "fix-88-yolo-race")
	writeFileDel(t, wt, "pkg/app/app.go", "package app\n\nfunc V() int { return 2 }\n")
	runGitDel(t, wt, "add", ".")
	runGitDel(t, wt, "commit", "-m", "Closes #88: fix commit")
	headOID := runGitDel(t, wt, "rev-parse", "HEAD")

	// Pass cr and fa ONLY (leave verify uncached so first fix --yolo runs test_cmd once!)
	code, crOut, errS := runCLIWithEnv(t, bin, wt, env, "cr")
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
	code, _, errS = runCLIWithEnv(t, bin, wt, env, "cr", "--record", recFile)
	if code != 0 || errS != "" {
		t.Fatalf("cr --record: %d %s", code, errS)
	}
	code, _, errS = runCLIWithEnv(t, bin, wt, env, "fa", "--record-clean")
	if code != 0 || errS != "" {
		t.Fatalf("fa --record-clean: %d %s", code, errS)
	}

	// First uncached `mdf fix #88 --yolo`: runs test_cmd once (updates verify_cache), then blocks with ERR_WORKITEM_BLOCKED.
	runs0 := readRuns()
	code, out, errS = runCLIWithEnv(t, bin, wt, env, "fix", "#88", "--yolo", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	if readRuns()-runs0 != 1 {
		t.Fatalf("first uncached fix --yolo must run test_cmd exactly once, got %d", readRuns()-runs0)
	}

	// Cached retry `mdf fix #88 --yolo`: 0 test dispatches, 0 .git/** writes!
	snap := testutil.SnapshotDir(t, baseDir)
	runs1 := readRuns()
	code, out, errS = runCLIWithEnv(t, bin, wt, env, "fix", "#88", "--yolo", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	if readRuns() != runs1 {
		t.Fatalf("cached fix --yolo retry must run 0 tests")
	}
	testutil.AssertRepoUnchanged(t, baseDir, snap)

	// N-5A-08 via fix --partial --yolo (commit subject "Closes #88"): blocked before push/PR!
	code, out, errS = runCLIWithEnv(t, bin, wt, env, "fix", "#88", "--partial", "--yolo", "--repo", "acme-test/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	if readMockGHState(t, statePath).Counts["createPR"] != 0 {
		t.Fatalf("fix --partial --yolo with Closes #88 must create 0 PRs")
	}

	// Review Observation #1: old green verify cache without passed RecordedTests + remote already merged + stale local tracking ref -> `mdf pr` succeeds with status=merged & 0 reruns!
	runGitDel(t, wt, "push", "origin", "fix/88-yolo-race")
	// Merge directly inside a separate temp clone so repoDir/wt's origin/v4 stays stale!
	otherDir := filepath.Join(t.TempDir(), "other")
	runGitDel(t, filepath.Dir(otherDir), "clone", bareDir, otherDir)
	runGitDel(t, otherDir, "config", "--local", "user.name", "Other")
	runGitDel(t, otherDir, "config", "--local", "user.email", "other@example.com")
	runGitDel(t, otherDir, "merge", "--no-ff", "origin/fix/88-yolo-race", "-m", "Remote merge #88")
	runGitDel(t, otherDir, "push", "origin", "v4")
	mergeCommit := runGitDel(t, otherDir, "rev-parse", "HEAD")

	st := readMockGHState(t, statePath)
	st.PRs = []map[string]any{{
		"number": 880, "state": "closed", "title": "Fix 88", "body": "Ref #88", "merged": true,
		"merge_commit_sha": mergeCommit,
		"head":             map[string]any{"sha": headOID, "ref": "fix/88-yolo-race", "repo": map[string]any{"full_name": "acme-test/synth"}},
		"base":             map[string]any{"sha": headOID, "ref": "v4", "repo": map[string]any{"full_name": "acme-test/synth"}},
	}}
	writeMockGHState(t, statePath, st)

	runs2 := readRuns()
	code, out, errS = runCLIWithEnv(t, bin, wt, env, "pr", "--no-watch", "--repo", "acme-test/synth")
	if code != 0 || errS != "" || !strings.Contains(out, `"status": "merged"`) {
		t.Fatalf("already-merged stale-ref pr should short-circuit to merged, got code=%d out=%s err=%s", code, out, errS)
	}
	if readRuns() != runs2 {
		t.Fatalf("already-merged branch must run 0 tests")
	}
}
