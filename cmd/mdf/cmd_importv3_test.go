package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/importv3"
	"github.com/no7mks/mdf/internal/testutil"
)

func buildMinimalCLIV3Repo(t *testing.T) string {
	t.Helper()
	repo := testutil.InitTempGitRepo(t)
	runGitInDir(t, repo, "branch", "-M", "master")
	writeRelFile(t, repo, "pkg/app/app.go", "package app\nfunc Hello() string { return \"ok\" }\n")
	writeRelFile(t, repo, ".mdf/manifest.yaml", `schema_version: 3
workflow:
  model: gitflow
  trunk: master
closeout:
  mode: pr
  provider: github
implementation_roots:
  - "pkg/**"
baselines:
  system_boundary:
    status: documented
    path: "docs/system/overview.md"
`)
	writeRelFile(t, repo, ".mdf/modules.yaml", `modules:
  app:
    sourceset:
      - "pkg/app/**"
    lint: "go vet ./pkg/app"
    build: "true"
    smoke:
      command: "echo ok"
`)
	writeRelFile(t, repo, "docs/system/overview.md", "---\ntitle: \"Overview\"\nevidence:\n  - path: \"pkg/app/app.go\"\n---\n\n# Overview\n\nApp fact page.\n")
	writeRelFile(t, repo, "docs/proposals/prp-0001.md", "---\nid: prp-0001\ntype: proposal\nstatus: ready\n---\n\n# CLI Migrated Proposal\n\nReady proposal.\n")
	writeRelFile(t, repo, "docs/bugs/bug-0001.md", "---\nid: bug-0001\ntype: bug\nstatus: open\n---\n\n# CLI Migrated Bug\n\n```mdf-test-links\n[{\"module\":\"app\",\"file\":\"pkg/app/app_test.go\",\"test_id\":\"TestApp\",\"suites\":[\"smoke\"],\"state\":\"active\"}]\n```\n")
	writeRelFile(t, repo, "docs/JOTS.md", "# 随手记录\n\n<!-- jot: jot-C001 -->\n## CLI Jot\nTest jot.\n<!-- /jot -->\n")
	writeRelFile(t, repo, "changes/unreleased/init-fix/CHANGE.md", "---\nrelease_notes:\n  Fixed:\n    - \"Fixed startup bug\"\n---\n\n# Change\n")
	writeRelFile(t, repo, ".agents/skills/mdf/mdf_entry.py", "# legacy v3\n")
	runGitInDir(t, repo, "add", ".")
	runGitInDir(t, repo, "commit", "-m", "chore: seed v3 cli repo")
	runGitInDir(t, repo, "tag", "-a", "v1.0.0", "-m", "v1.0.0")
	return repo
}

// TestCLIInitFromV3FlagsAndInProcessMatrix covers N-1 paired negative flags + in-process CLI preview/apply/noop.
func TestCLIInitFromV3FlagsAndInProcessMatrix(t *testing.T) {
	t.Parallel()
	repo := buildMinimalCLIV3Repo(t)
	snap := testutil.SnapshotDir(t, repo)

	// N-1: Invalid flag combinations -> exact ERR_INVALID_USAGE, zero writes, 0 remote calls.
	for _, bad := range [][]string{
		{"--apply"},
		{"--repo", "synth/rehearsal"},
		{"--from-v3", "--plan", "--apply", "--unpinned"},
		{"--from-v3", "--apply"},
		{"--from-v3", "--apply", "--version", "v4.0.0"},
		{"--from-v3", "--from-v3"},
		{"--from-v3", "--repo", "bad-slug"},
		{"--from-v3", "--plan=true"},
	} {
		var stdout, stderr bytes.Buffer
		ctx := &Context{WorkDir: repo, Stdout: &stdout, Stderr: &stderr, Registry: defaultRegistry}
		mock := newInMemForgeClient(nil)
		err := runInitWithDeps(ctx, bad, workItemDeps{Client: mock})
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		if stdout.Len() != 0 {
			t.Fatalf("args %v wrote stdout %q on error", bad, stdout.String())
		}
		if mock.counts["createIssue"] != 0 {
			t.Fatalf("args %v unexpectedly called createIssue", bad)
		}
		testutil.AssertRepoUnchanged(t, repo, snap)
	}

	// Same-site recovery: in-process preview (0 writes, 0 remote calls).
	mock := newInMemForgeClient(nil)
	var outPlan, errPlan bytes.Buffer
	ctxPlan := &Context{WorkDir: repo, Stdout: &outPlan, Stderr: &errPlan, Registry: defaultRegistry}
	if err := runInitWithDeps(ctxPlan, []string{"--from-v3", "--repo", "synth/inproc"}, workItemDeps{Client: mock}); err != nil {
		t.Fatalf("in-process plan failed: %v", err)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)
	if mock.counts["createIssue"] != 0 {
		t.Fatalf("plan called createIssue=%d", mock.counts["createIssue"])
	}

	// In-process apply + 2nd-run noop.
	var out1, err1 bytes.Buffer
	ctx1 := &Context{WorkDir: repo, Stdout: &out1, Stderr: &err1, Registry: defaultRegistry}
	if err := runInitWithDeps(ctx1, []string{"--from-v3", "--apply", "--unpinned", "--repo", "synth/inproc"}, workItemDeps{Client: mock}); err != nil {
		t.Fatalf("in-process apply 1 failed: %v", err)
	}
	var env1 struct {
		OK   bool            `json:"ok"`
		Data importv3.Result `json:"data"`
	}
	if err := json.Unmarshal(out1.Bytes(), &env1); err != nil {
		t.Fatalf("decode apply 1 json: %v\n%s", err, out1.String())
	}
	if !env1.OK || !env1.Data.Applied || env1.Data.WorkItems.Created != 3 || !env1.Data.CheckFullReady {
		t.Fatalf("unexpected apply 1 envelope: %+v", env1)
	}

	var out2, err2 bytes.Buffer
	ctx2 := &Context{WorkDir: repo, Stdout: &out2, Stderr: &err2, Registry: defaultRegistry}
	if err := runInitWithDeps(ctx2, []string{"--from-v3", "--apply", "--unpinned", "--repo", "synth/inproc"}, workItemDeps{Client: mock}); err != nil {
		t.Fatalf("in-process apply 2 failed: %v", err)
	}
	var env2 struct {
		OK   bool            `json:"ok"`
		Data importv3.Result `json:"data"`
	}
	if err := json.Unmarshal(out2.Bytes(), &env2); err != nil {
		t.Fatalf("decode apply 2 json: %v", err)
	}
	if !env2.OK || env2.Data.Applied || !env2.Data.Noop || env2.Data.WorkItems.Created != 0 || env2.Data.WorkItems.Updated != 0 || len(env2.Data.WrittenFiles) != 0 {
		t.Fatalf("expected apply 2 noop, got: %+v", env2)
	}
}

// writePersistentFakeGH writes an offline persistent fake `gh` shim backed by a JSON state file
// so Track B real compiled CLI tests exercise github.Client -> `gh api` with zero network access.
func writePersistentFakeGH(t *testing.T, binDir, statePath string) {
	t.Helper()
	script := `#!/usr/bin/env python3
import json, os, sys

state_path = os.environ["FAKE_GH_STATE"]
if os.path.exists(state_path):
    with open(state_path, "r", encoding="utf-8") as f:
        st = json.load(f)
else:
    st = {"list_calls": 0, "create_calls": 0, "update_calls": 0, "next_num": 1, "issues": []}

def save():
    with open(state_path, "w", encoding="utf-8") as f:
        json.dump(st, f)

STATUSES = [
    {"id": "ST_DRAFT", "name": "Draft", "category": {"key": "DRAFT"}},
    {"id": "ST_BACKLOG", "name": "Backlog", "category": {"key": "BACKLOG"}},
    {"id": "ST_INPROG", "name": "In progress", "category": {"key": "IN_PROGRESS"}},
    {"id": "ST_REVIEW", "name": "In review", "category": {"key": "IN_PROGRESS"}},
    {"id": "ST_DONE", "name": "Done", "category": {"key": "DONE"}},
]
TYPES = [
    {"id": "IT_FEAT", "name": "Feature", "isEnabled": True},
    {"id": "IT_BUG", "name": "Bug", "isEnabled": True},
]
STATUS_BY_ID = {s["id"]: s for s in STATUSES}
TYPE_BY_ID = {t["id"]: t for t in TYPES}

def to_node(iss):
    blk_nodes = [{"number": n, "title": f"blk-{n}", "state": "OPEN"} for n in iss.get("blocked_by", [])]
    return {
        "id": f"I_{iss['number']}",
        "number": iss["number"],
        "title": iss["title"],
        "body": iss["body"],
        "state": iss["state"].upper(),
        "stateReason": None,
        "url": iss["html_url"],
        "updatedAt": "2026-12-26T00:00:00Z",
        "status": STATUS_BY_ID.get(iss.get("statusId")),
        "issueType": TYPE_BY_ID.get(iss.get("issueTypeId")),
        "viewerCanUpdate": True,
        "viewerCanSetStatus": True,
        "viewerCanType": True,
        "viewerCanClose": True,
        "blockedBy": {"totalCount": len(blk_nodes), "nodes": blk_nodes, "pageInfo": {"hasNextPage": False, "endCursor": None}},
        "subIssues": {"totalCount": 0, "nodes": [], "pageInfo": {"hasNextPage": False, "endCursor": None}},
    }

args = sys.argv[1:]
endpoint = ""
payload = {}
i = 0
while i < len(args):
    a = args[i]
    if a == "--input" and i + 1 < len(args):
        src = args[i+1]
        raw = sys.stdin.read() if src == "-" else open(src, "r", encoding="utf-8").read()
        if raw.strip():
            payload = json.loads(raw)
        i += 2
    elif a in ("-X", "--method", "-H", "-f", "-F", "--jq", "--template", "--cache"):
        i += 2
    elif a.startswith("-") or a == "api":
        i += 1
    else:
        if not endpoint:
            endpoint = a
        i += 1

if endpoint == "graphql":
    q = payload.get("query", "")
    v = payload.get("variables", {})
    if "createIssue(" in q:
        inp = v.get("input", {})
        st["create_calls"] += 1
        num = st["next_num"]
        st["next_num"] += 1
        iss = {
            "number": num,
            "title": inp.get("title", ""),
            "body": inp.get("body", ""),
            "state": "open",
            "statusId": inp.get("statusId"),
            "issueTypeId": inp.get("issueTypeId"),
            "html_url": f"https://github.invalid/synth/rehearsal/issues/{num}",
        }
        st["issues"].append(iss)
        save()
        print(json.dumps({"data": {"createIssue": {"issue": {"id": f"I_{num}", "number": num}}}}))
        sys.exit(0)
    if "updateIssue(" in q:
        inp = v.get("input", {})
        st["update_calls"] += 1
        target_id = inp.get("id", "")
        for iss in st["issues"]:
            if f"I_{iss['number']}" == target_id:
                if "title" in inp:
                    iss["title"] = inp["title"]
                if "body" in inp:
                    iss["body"] = inp["body"]
                if "issueTypeId" in inp:
                    iss["issueTypeId"] = inp["issueTypeId"]
                save()
                print(json.dumps({"data": {"updateIssue": {"issue": {"id": target_id, "number": iss["number"]}}}}))
                sys.exit(0)
        sys.exit(1)
    if "setIssueStatus(" in q:
        inp = v.get("input", {})
        st["update_calls"] += 1
        target_id = inp.get("issueId", "")
        for iss in st["issues"]:
            if f"I_{iss['number']}" == target_id:
                iss["statusId"] = inp.get("statusId")
                save()
                print(json.dumps({"data": {"setIssueStatus": {"issue": {"id": target_id, "number": iss["number"]}}}}))
                sys.exit(0)
        sys.exit(1)
    if "addBlockedBy(" in q:
        inp = v.get("input", {})
        st["update_calls"] += 1
        target_id = inp.get("issueId", "")
        blk_id = inp.get("blockingIssueId", "")
        blk_num = int(blk_id.split("_")[1]) if "_" in blk_id else 0
        for iss in st["issues"]:
            if f"I_{iss['number']}" == target_id:
                blks = iss.setdefault("blocked_by", [])
                if blk_num > 0 and blk_num not in blks:
                    blks.append(blk_num)
                save()
                print(json.dumps({"data": {"addBlockedBy": {"issue": {"id": target_id}}}}))
                sys.exit(0)
        sys.exit(1)
    if "issue(number:" in q:
        num = int(v.get("number", 0))
        found = next((to_node(iss) for iss in st["issues"] if iss["number"] == num), None)
        print(json.dumps({"data": {"repository": {
            "id": "R_SYNTH",
            "viewerCanCreateIssues": True,
            "planningStatuses": {"nodes": STATUSES},
            "issueTypes": {"nodes": TYPES},
            "issue": found,
        }}}))
        sys.exit(0)
    if "issues(" in q:
        st["list_calls"] += 1
        save()
        nodes = [to_node(iss) for iss in st["issues"]]
        print(json.dumps({"data": {"repository": {
            "id": "R_SYNTH",
            "viewerCanCreateIssues": True,
            "planningStatuses": {"nodes": STATUSES},
            "issueTypes": {"nodes": TYPES},
            "issues": {"totalCount": len(nodes), "nodes": nodes, "pageInfo": {"hasNextPage": False, "endCursor": None}},
        }}}))
        sys.exit(0)
    print(json.dumps({"data": {"repository": {
        "id": "R_SYNTH",
        "viewerCanCreateIssues": True,
        "planningStatuses": {"nodes": STATUSES},
        "issueTypes": {"nodes": TYPES},
    }}}))
    sys.exit(0)

print("{}")
`
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ghPath := filepath.Join(binDir, "gh")
	if err := os.WriteFile(ghPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = statePath
}

// TestGitE2EInitFromV3FakeGHAndThinEntryColdStart executes Track B real compiled `mdf` CLI +
// persistent offline fake `gh` shim (`--repo synth/rehearsal`), pinned apply, 2nd-run noop,
// and real `/bin/sh boot.sh check --full` (P-4).
func TestGitE2EInitFromV3FakeGHAndThinEntryColdStart(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)
	relURL, sum := startCLIMockReleaseServer(t, bin)
	repo := buildMinimalCLIV3Repo(t)

	sandbox := t.TempDir()
	fakeBin := filepath.Join(sandbox, "fakebin")
	statePath := filepath.Join(sandbox, "fake-gh.json")
	writePersistentFakeGH(t, fakeBin, statePath)

	cfgHome := filepath.Join(sandbox, "cfg")
	cacheHome := filepath.Join(sandbox, "cache")
	env := []string{
		"PATH=" + fakeBin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"FAKE_GH_STATE=" + statePath,
		"MDF_CONFIG_HOME=" + cfgHome,
		"MDF_CACHE_HOME=" + cacheHome,
		"XDG_CONFIG_HOME=" + cfgHome,
		"XDG_CACHE_HOME=" + cacheHome,
		"MDF_RELEASE_BASE_URL=" + relURL,
		"GH_TOKEN=",
		"GITHUB_TOKEN=",
		"GLAB_TOKEN=",
		"GITLAB_TOKEN=",
		"MDF_FEISHU_CONNECTOR=",
		"GIT_TERMINAL_PROMPT=0",
	}

	// Subprocess N-1: --apply without --from-v3 -> exit 2 ERR_INVALID_USAGE, stdout == "".
	snap0 := testutil.SnapshotDir(t, repo)
	code, stdout, stderr := runCLIWithEnv(t, bin, repo, env, "init", "--apply")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrInvalidUsage)
	testutil.AssertRepoUnchanged(t, repo, snap0)

	// Subprocess P-1: default read-only preview -> exit 0, zero writes, 0 fake-gh calls.
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, "init", "--from-v3", "--repo", "synth/rehearsal")
	if code != 0 || stderr != "" {
		t.Fatalf("CLI preview failed: code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	testutil.AssertRepoUnchanged(t, repo, snap0)
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatal("preview unexpectedly invoked fake gh")
	}

	// Subprocess P-2 run 1: pinned --apply --repo synth/rehearsal.
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env,
		"init", "--from-v3", "--apply", "--repo", "synth/rehearsal",
		"--version", "v4.0.0", "--checksums-sha256", sum, "--release-base-url", relURL,
	)
	if code != 0 || stderr != "" {
		t.Fatalf("CLI apply 1 failed: code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	var env1 struct {
		OK   bool            `json:"ok"`
		Data importv3.Result `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &env1); err != nil {
		t.Fatalf("decode CLI apply 1 json: %v\n%s", err, stdout)
	}
	if !env1.OK || !env1.Data.Applied || env1.Data.WorkItems.Created != 3 || !env1.Data.CheckFullReady {
		t.Fatalf("unexpected CLI apply 1 result: %+v", env1)
	}

	// Hard anti-fake-green assertion on fake-gh.json: list_calls > 0 && create_calls == 3.
	readGHState := func() (listCalls, createCalls, updateCalls int) {
		raw, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatalf("read fake-gh state: %v", err)
		}
		var st struct {
			ListCalls   int `json:"list_calls"`
			CreateCalls int `json:"create_calls"`
			UpdateCalls int `json:"update_calls"`
		}
		if err := json.Unmarshal(raw, &st); err != nil {
			t.Fatalf("decode fake-gh state: %v", err)
		}
		return st.ListCalls, st.CreateCalls, st.UpdateCalls
	}
	l1, c1, u1 := readGHState()
	if l1 <= 0 || c1 != 3 {
		t.Fatalf("fake gh state after run 1 = (list=%d, create=%d, update=%d), want list>0 create=3", l1, c1, u1)
	}

	// Subprocess P-2 run 2: exact noop (0 new creates, 0 updates, 0 written files).
	snapAfter1 := testutil.SnapshotDir(t, repo)
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env,
		"init", "--from-v3", "--apply", "--repo", "synth/rehearsal",
		"--version", "v4.0.0", "--checksums-sha256", sum, "--release-base-url", relURL,
	)
	if code != 0 || stderr != "" {
		t.Fatalf("CLI apply 2 failed: code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	var env2 struct {
		OK   bool            `json:"ok"`
		Data importv3.Result `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &env2); err != nil {
		t.Fatalf("decode CLI apply 2 json: %v", err)
	}
	if !env2.OK || env2.Data.Applied || !env2.Data.Noop || env2.Data.WorkItems.Created != 0 || env2.Data.WorkItems.Updated != 0 || len(env2.Data.WrittenFiles) != 0 {
		t.Fatalf("CLI apply 2 must be noop, got: %+v", env2)
	}
	testutil.AssertRepoUnchanged(t, repo, snapAfter1)
	l2, c2, u2 := readGHState()
	if l2 <= l1 || c2 != c1 || u2 != u1 {
		t.Fatalf("fake gh run 2 unexpected mutations: (%d,%d,%d) -> (%d,%d,%d)", l1, c1, u1, l2, c2, u2)
	}

	// Verify mdf check --full and mdf verify --plan on migrated repo.
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, "check", "--full")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"findings": []`) {
		t.Fatalf("mdf check --full failed: code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, "verify", "--plan")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"app"`) {
		t.Fatalf("mdf verify --plan failed: code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}

	// P-4: Real cold-start /bin/sh .agents/skills/mdf/boot.sh check --full into a fresh empty cache dir!
	coldCacheSh := filepath.Join(sandbox, "cold-sh-cache")
	shCmd := exec.Command("/bin/sh", filepath.Join(repo, ".agents", "skills", "mdf", "boot.sh"), "check", "--full")
	shCmd.Dir = repo
	shCmd.Env = mergeEnv(os.Environ(),
		"MDF_CACHE_HOME="+coldCacheSh,
		"MDF_CONFIG_HOME="+cfgHome,
		"MDF_RELEASE_BASE_URL="+relURL,
		"PATH=/usr/bin:/bin",
	)
	shOut, shErr := shCmd.CombinedOutput()
	if shErr != nil || !strings.Contains(string(shOut), `"ok": true`) || !strings.Contains(string(shOut), `"findings": []`) {
		t.Fatalf("boot.sh cold-start check --full failed: err=%v\n%s", shErr, shOut)
	}

	// Guard compile-time use of forge import if refactored.
	_ = forge.KindPRP
}

// TestGitE2EInitFromV3Issue189RetryPreservesRepoHost reproduces and verifies #189:
//  1. Explicit --repo github.com/o/r on a GitLab origin preserves host in preflight retry command,
//     so copying the retry command after fixing the blocker writes only to GitHub (never GitLab) and 2nd run is noop.
//  2. Omitting --repo omits --repo from the retry command instead of leaking the resolved origin slug.
func TestGitE2EInitFromV3Issue189RetryPreservesRepoHost(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)
	relURL, sum := startCLIMockReleaseServer(t, bin)

	extractRetryArgs := func(t *testing.T, stderr string) []string {
		t.Helper()
		for _, line := range strings.Split(stderr, "\n") {
			if idx := strings.Index(line, "then run: mdf "); idx >= 0 {
				cmd := strings.TrimSpace(line[idx+len("then run: mdf "):])
				// Parse POSIX single-quoted tokens produced by dist.FormatFollowupCommand.
				var args []string
				var cur strings.Builder
				inSingle := false
				for i := 0; i < len(cmd); i++ {
					ch := cmd[i]
					switch {
					case inSingle:
						if ch == '\'' {
							inSingle = false
						} else {
							cur.WriteByte(ch)
						}
					case ch == '\'':
						inSingle = true
					case ch == ' ' || ch == '\t':
						if cur.Len() > 0 {
							args = append(args, cur.String())
							cur.Reset()
						}
					default:
						cur.WriteByte(ch)
					}
				}
				if cur.Len() > 0 {
					args = append(args, cur.String())
				}
				return args
			}
		}
		t.Fatalf("stderr missing retry command line:\n%s", stderr)
		return nil
	}

	t.Run("explicit_github_host_on_gitlab_origin", func(t *testing.T) {
		t.Parallel()
		repo := buildMinimalCLIV3Repo(t)
		runGitInDir(t, repo, "remote", "add", "origin", "https://gitlab.example.com/o/r.git")
		writeRelFile(t, repo, "changes/1.0.0/CHANGE.md", "# Release 1.0.0\n\nSee [entry](../../.agents/skills/mdf/mdf_entry.py).\n")
		runGitInDir(t, repo, "add", ".")
		runGitInDir(t, repo, "commit", "-m", "chore: seed blocking dead link")

		sandbox := t.TempDir()
		fakeBin := filepath.Join(sandbox, "fakebin")
		ghState := filepath.Join(sandbox, "fake-gh.json")
		glabLog := filepath.Join(sandbox, "glab-calls.log")
		writePersistentFakeGH(t, fakeBin, ghState)
		glabScript := "#!/bin/sh\necho \"$@\" >> \"" + glabLog + "\"\nexit 99\n"
		if err := os.WriteFile(filepath.Join(fakeBin, "glab"), []byte(glabScript), 0o755); err != nil {
			t.Fatal(err)
		}

		cfgHome := filepath.Join(sandbox, "cfg")
		cacheHome := filepath.Join(sandbox, "cache")
		env := []string{
			"PATH=" + fakeBin + string(os.PathListSeparator) + os.Getenv("PATH"),
			"FAKE_GH_STATE=" + ghState,
			"MDF_CONFIG_HOME=" + cfgHome,
			"MDF_CACHE_HOME=" + cacheHome,
			"XDG_CONFIG_HOME=" + cfgHome,
			"XDG_CACHE_HOME=" + cacheHome,
			"GH_TOKEN=",
			"GITHUB_TOKEN=",
			"GLAB_TOKEN=",
			"GITLAB_TOKEN=",
			"MDF_FEISHU_CONNECTOR=",
			"GIT_TERMINAL_PROMPT=0",
		}

		// Step 1: Preflight blocked (#103: exact ERR_CHECK_FAILED, empty stdout, zero repo/.git mutation, zero forge calls).
		snap0 := testutil.SnapshotDir(t, repo)
		code, stdout, stderr := runCLIWithEnv(t, bin, repo, env,
			"init", "--from-v3", "--apply", "--repo", "github.com/o/r",
			"--version", "v4.0.0", "--checksums-sha256", sum, "--release-base-url", relURL,
		)
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrCheckFailed)
		testutil.AssertRepoUnchanged(t, repo, snap0)
		if _, err := os.Stat(ghState); !os.IsNotExist(err) {
			t.Fatalf("preflight failure unexpectedly called gh")
		}
		if _, err := os.Stat(glabLog); !os.IsNotExist(err) {
			t.Fatalf("preflight failure unexpectedly called glab")
		}

		retryArgs := extractRetryArgs(t, stderr)
		joinedRetry := strings.Join(retryArgs, " ")
		if !strings.Contains(joinedRetry, "--repo github.com/o/r") {
			t.Fatalf("retry command lost explicit host: got %q, want --repo github.com/o/r", joinedRetry)
		}
		for _, want := range []string{"--version v4.0.0", "--checksums-sha256 " + sum, "--release-base-url " + relURL} {
			if !strings.Contains(joinedRetry, want) {
				t.Fatalf("retry command missing %q: got %q", want, joinedRetry)
			}
		}

		// Step 2: Fix blocker and replay the EXACT retry command emitted by stderr.
		writeRelFile(t, repo, "changes/1.0.0/CHANGE.md", "# Release 1.0.0\n\nSee `.agents/skills/mdf/mdf_entry.py`.\n")
		code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, retryArgs...)
		if code != 0 || stderr != "" {
			t.Fatalf("retry apply failed: code=%d stderr=%q stdout=%q", code, stderr, stdout)
		}
		if _, err := os.Stat(glabLog); !os.IsNotExist(err) {
			raw, _ := os.ReadFile(glabLog)
			t.Fatalf("retry apply selected GitLab instead of GitHub; glab calls: %s", string(raw))
		}
		var env1 struct {
			OK   bool            `json:"ok"`
			Data importv3.Result `json:"data"`
		}
		if err := json.Unmarshal([]byte(stdout), &env1); err != nil {
			t.Fatalf("decode retry apply json: %v\n%s", err, stdout)
		}
		if !env1.OK || !env1.Data.Applied || env1.Data.WorkItems.Created != 3 || !env1.Data.CheckFullReady {
			t.Fatalf("unexpected retry apply result: %+v", env1)
		}

		readGHState := func() (listCalls, createCalls, updateCalls int) {
			raw, err := os.ReadFile(ghState)
			if err != nil {
				t.Fatalf("read fake-gh state: %v", err)
			}
			var st struct {
				ListCalls   int `json:"list_calls"`
				CreateCalls int `json:"create_calls"`
				UpdateCalls int `json:"update_calls"`
			}
			if err := json.Unmarshal(raw, &st); err != nil {
				t.Fatalf("decode fake-gh state: %v", err)
			}
			return st.ListCalls, st.CreateCalls, st.UpdateCalls
		}
		l1, c1, u1 := readGHState()
		if l1 <= 0 || c1 != 3 {
			t.Fatalf("fake gh state after retry apply = (list=%d, create=%d, update=%d), want list>0 create=3", l1, c1, u1)
		}

		// Step 3: Replay exact retry command again -> strict noop, zero repo/.git mutation, zero forge writes.
		snap1 := testutil.SnapshotDir(t, repo)
		code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, retryArgs...)
		if code != 0 || stderr != "" {
			t.Fatalf("2nd retry apply failed: code=%d stderr=%q stdout=%q", code, stderr, stdout)
		}
		var env2 struct {
			OK   bool            `json:"ok"`
			Data importv3.Result `json:"data"`
		}
		if err := json.Unmarshal([]byte(stdout), &env2); err != nil {
			t.Fatalf("decode 2nd retry json: %v\n%s", err, stdout)
		}
		if !env2.OK || env2.Data.Applied || !env2.Data.Noop || env2.Data.WorkItems.Created != 0 || env2.Data.WorkItems.Updated != 0 || len(env2.Data.WrittenFiles) != 0 {
			t.Fatalf("2nd retry must be noop, got: %+v", env2)
		}
		testutil.AssertRepoUnchanged(t, repo, snap1)
		l2, c2, u2 := readGHState()
		if l2 <= l1 || c2 != c1 || u2 != u1 {
			t.Fatalf("fake gh 2nd retry unexpected mutations: (%d,%d,%d) -> (%d,%d,%d)", l1, c1, u1, l2, c2, u2)
		}
		if _, err := os.Stat(glabLog); !os.IsNotExist(err) {
			t.Fatalf("2nd retry unexpectedly called glab")
		}
	})

	t.Run("omitted_repo_not_leaked_in_retry", func(t *testing.T) {
		t.Parallel()
		repo := buildMinimalCLIV3Repo(t)
		runGitInDir(t, repo, "remote", "add", "origin", "https://github.com/o/r.git")
		writeRelFile(t, repo, "changes/1.0.0/CHANGE.md", "# Release 1.0.0\n\nSee [entry](../../.agents/skills/mdf/mdf_entry.py).\n")
		runGitInDir(t, repo, "add", ".")
		runGitInDir(t, repo, "commit", "-m", "chore: seed blocking dead link")

		sandbox := t.TempDir()
		fakeBin := filepath.Join(sandbox, "fakebin")
		ghState := filepath.Join(sandbox, "fake-gh.json")
		writePersistentFakeGH(t, fakeBin, ghState)
		cfgHome := filepath.Join(sandbox, "cfg")
		cacheHome := filepath.Join(sandbox, "cache")
		env := []string{
			"PATH=" + fakeBin + string(os.PathListSeparator) + os.Getenv("PATH"),
			"FAKE_GH_STATE=" + ghState,
			"MDF_CONFIG_HOME=" + cfgHome,
			"MDF_CACHE_HOME=" + cacheHome,
			"XDG_CONFIG_HOME=" + cfgHome,
			"XDG_CACHE_HOME=" + cacheHome,
			"GH_TOKEN=",
			"GITHUB_TOKEN=",
			"GLAB_TOKEN=",
			"GITLAB_TOKEN=",
			"MDF_FEISHU_CONNECTOR=",
			"GIT_TERMINAL_PROMPT=0",
		}

		snap0 := testutil.SnapshotDir(t, repo)
		code, stdout, stderr := runCLIWithEnv(t, bin, repo, env,
			"init", "--from-v3", "--apply",
			"--version", "v4.0.0", "--checksums-sha256", sum, "--release-base-url", relURL,
		)
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrCheckFailed)
		testutil.AssertRepoUnchanged(t, repo, snap0)
		retryArgs := extractRetryArgs(t, stderr)
		for _, arg := range retryArgs {
			if arg == "--repo" {
				t.Fatalf("retry command leaked resolved origin slug via --repo: %v", retryArgs)
			}
		}

		// Recovery using exact emitted retry command writes cleanly to origin GitHub.
		writeRelFile(t, repo, "changes/1.0.0/CHANGE.md", "# Release 1.0.0\n\nSee `.agents/skills/mdf/mdf_entry.py`.\n")
		code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, retryArgs...)
		if code != 0 || stderr != "" {
			t.Fatalf("retry apply failed: code=%d stderr=%q stdout=%q", code, stderr, stdout)
		}
		if !strings.Contains(stdout, `"applied": true`) && !strings.Contains(stdout, `"applied":true`) {
			t.Fatalf("expected applied=true on recovery, got:\n%s", stdout)
		}
	})
}
