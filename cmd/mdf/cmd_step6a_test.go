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
	"github.com/no7mks/mdf/internal/testutil"
	"github.com/no7mks/mdf/internal/workitem"
)

func writeExecutableScript(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
		t.Fatalf("write script %s: %v", name, err)
	}
	return p
}

func initStep6ATempRepo(t *testing.T, originURL, repoConfigYAML string) string {
	t.Helper()
	dir := testutil.InitTempGitRepo(t)
	if out, err := exec.Command("git", "-C", dir, "branch", "-M", "main").CombinedOutput(); err != nil {
		t.Fatalf("git branch -M main: %v\n%s", err, out)
	}
	if repoConfigYAML != "" {
		cfgDir := filepath.Join(dir, ".mdf")
		if err := os.MkdirAll(cfgDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte(repoConfigYAML), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("git", "add", ".mdf/config.yaml")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git add config: %v\n%s", err, out)
		}
		cmd = exec.Command("git", "commit", "-m", "chore: init config")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git commit config: %v\n%s", err, out)
		}
	}
	if originURL != "" {
		cmd := exec.Command("git", "remote", "add", "origin", originURL)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git remote add origin: %v\n%s", err, out)
		}
	}
	return dir
}

// TestStep6AV1RepoArgAndDeferredHostBoundaries covers V1 (#103 paired negatives + zero side effects + recovery).
func TestStep6AV1RepoArgAndDeferredHostBoundaries(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)
	isoHome := t.TempDir()
	fakeBin := t.TempDir()

	const headSHA = "0123456789abcdef0123456789abcdef01234567"
	writeExecutableScript(t, fakeBin, "glab", `#!/bin/sh
# Minimal credential-free fake glab for V1/V4 CLI verification
if [ "$1" != "api" ] || [ "$2" != "-i" ]; then
  printf 'unexpected glab invocation: %s\n' "$*" >&2
  exit 2
fi
host=""
ep=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--hostname" ]; then host="$a"; fi
  prev="$a"
  ep="$a"
done
if [ "$host" != "git.corp.internal" ]; then
  printf 'unexpected hostname: %s\n' "$host" >&2
  exit 2
fi
case "$ep" in
  projects/org%2Fsub%2Frepo/merge_requests/42)
    printf 'HTTP/1.1 200 OK\r\n\r\n{"iid":42,"state":"opened","draft":false,"title":"gl mr","source_branch":"feat/gl","target_branch":"main","sha":"`+headSHA+`","source_project_id":1,"target_project_id":1,"detailed_merge_status":"mergeable","web_url":"https://%s/org/sub/repo/-/merge_requests/42"}\n' "$host"
    ;;
  projects/org%2Fsub%2Frepo/merge_requests/42/pipelines*)
    printf 'HTTP/1.1 200 OK\r\nX-Next-Page: \r\n\r\n[]\n'
    ;;
  projects/org%2Fsub%2Frepo/repository/commits/*/statuses*)
    printf 'HTTP/1.1 200 OK\r\n\r\n[{"id":1,"name":"ci","status":"success","sha":"`+headSHA+`"}]\n'
    ;;
  projects/org%2Fsub%2Frepo/merge_requests/42/notes*)
    printf 'HTTP/1.1 200 OK\r\n\r\n[]\n'
    ;;
  *)
    printf 'HTTP/1.1 404 Not Found\r\n\r\n{"message":"404 Not Found"}\n'
    exit 1
    ;;
esac
`)

	baseEnv := []string{
		"PATH=" + fakeBin + ":" + os.Getenv("PATH"),
		"MDF_CACHE_HOME=" + filepath.Join(isoHome, "cache"),
		"GITLAB_HOST=",
	}

	// 1) Inside a GitHub-origin repo: 3-segment hostless --repo a/b/c MUST fail ERR_INVALID_USAGE across jot/publish/merge --dry-run/pr --dry-run.
	ghRepo := initStep6ATempRepo(t, "https://github.com/acme/app.git", "trunk: main\nmerge_mode: pr\n")
	// Switch to a delivery branch for merge/pr --dry-run checks.
	for _, gitArgs := range [][]string{
		{"checkout", "-b", "feat/v1-test"},
		{"commit", "--allow-empty", "-m", "feat: delivery commit"},
	} {
		c := exec.Command("git", gitArgs...)
		c.Dir = ghRepo
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", gitArgs, err, out)
		}
	}

	snap := testutil.SnapshotDir(t, ghRepo)
	for _, badCmd := range [][]string{
		{"jot", "hello", "--repo", "github.com/a/b/c"},
		{"jot", "hello", "--repo", "a/b/c"},
		{"publish", "--dry-run", "--repo", "a/b/c"},
		{"merge", "--dry-run", "--repo", "a/b/c"},
		{"pr", "--dry-run", "--repo", "a/b/c"},
		{"jot", "hello", "--repo", "gitlab.com/org/../evil"},
		{"jot", "hello", "--repo", "-bad/repo"},
		{"jot", "hello", "--repo", "onlyone"},
	} {
		code, stdout, stderr := runCLIWithEnv(t, bin, ghRepo, baseEnv, badCmd...)
		testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrInvalidUsage)
	}
	testutil.AssertRepoUnchanged(t, ghRepo, snap)

	// 2) Outside any Git repo: pr watch --repo org/sub/repo --pr 42 fails without GITLAB_HOST, recovers with GITLAB_HOST=git.corp.internal!
	outsideDir := t.TempDir()
	outSnap := testutil.SnapshotDir(t, outsideDir)
	code, stdout, stderr := runCLIWithEnv(t, bin, outsideDir, baseEnv, "pr", "watch", "--repo", "org/sub/repo", "--pr", "42", "--timeout", "1s")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrInvalidUsage)
	testutil.AssertRepoUnchanged(t, outsideDir, outSnap)

	// Paired recovery with GITLAB_HOST=git.corp.internal -> succeeds via fake glab!
	glEnv := mergeEnv(baseEnv, "GITLAB_HOST=git.corp.internal")
	code, stdout, stderr = runCLIWithEnv(t, bin, outsideDir, glEnv, "pr", "watch", "--repo", "org/sub/repo", "--pr", "42", "--timeout", "5s")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"status": "checks_passed"`) {
		t.Fatalf("outside-repo GITLAB_HOST recovery failed: code=%d stderr=%q stdout=%s", code, stderr, stdout)
	}
	testutil.AssertRepoUnchanged(t, outsideDir, outSnap)
}

// TestStep6AGitLabE2E covers V2 and V3 (including Bug start) with a credential-free fake glab script.
func TestStep6AGitLabE2E(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)
	isoHome := t.TempDir()
	fakeBin := t.TempDir()
	stateFile := filepath.Join(t.TempDir(), "glab-state.json")

	// Stateful python3 fake glab implementing issues, links, promote, and blocking modes.
	writeExecutableScript(t, fakeBin, "glab", `#!/usr/bin/env python3
import json, os, sys
from pathlib import Path

args = sys.argv[1:]
if args[:2] != ["api", "-i"]:
    sys.stderr.write(f"unexpected glab args: {args}\n")
    sys.exit(2)
method = "GET"
host = ""
endpoint = ""
for i, a in enumerate(args):
    if a == "--method" and i + 1 < len(args):
        method = args[i + 1]
    if a == "--hostname" and i + 1 < len(args):
        host = args[i + 1]
    endpoint = a
if host != "gitlab.com":
    sys.stderr.write(f"unexpected hostname: {host}\n")
    sys.exit(2)

stdin_data = sys.stdin.read().strip() if "--input" in args else ""
state_path = Path(os.environ["FAKE_GLAB_STATE"])
if state_path.exists():
    st = json.loads(state_path.read_text())
else:
    st = {
        "writes": 0,
        "links_mode": "blocked",
        "put_403": False,
        "issues": {
            "7": {"id": 107, "iid": 7, "title": "[Jot] gl idea", "description": "", "state": "opened", "labels": ["Draft", "biz::core"], "web_url": "https://gitlab.com/org/sub/repo/-/issues/7"},
            "9": {"id": 109, "iid": 9, "title": "[Bug] crash on nil", "description": "", "state": "opened", "labels": ["bug", "status::backlog"], "web_url": "https://gitlab.com/org/sub/repo/-/issues/9"},
            "10": {"id": 110, "iid": 10, "title": "[FINAL] ready feat", "description": "", "state": "opened", "labels": ["type::prp", "status::backlog"], "web_url": "https://gitlab.com/org/sub/repo/-/issues/10"},
        },
    }

def out(code, obj, hdrs=None):
    sys.stdout.write(f"HTTP/1.1 {code} Status\r\n")
    for k, v in (hdrs or {}).items():
        sys.stdout.write(f"{k}: {v}\r\n")
    sys.stdout.write("\r\n" + json.dumps(obj))
    sys.exit(0 if 200 <= code < 300 else 1)

base = "projects/org%2Fsub%2Frepo/"
if not endpoint.startswith(base):
    out(404, {"message": "404 Project Not Found"})
sub = endpoint[len(base):]
sub_path = sub.split("?")[0]

if method == "POST" and sub_path == "issues":
    st["writes"] += 1
    body = json.loads(stdin_data)
    st["issues"]["7"]["title"] = body["title"]
    st["issues"]["7"]["labels"] = [x for x in body.get("labels", "").split(",") if x] + ["biz::core"]
    state_path.write_text(json.dumps(st))
    out(201, st["issues"]["7"])

if method == "GET" and sub_path.startswith("issues/") and sub_path.endswith("/links"):
    mode = st.get("links_mode", "clear")
    if mode == "blocked":
        out(200, [{"iid": 3, "title": "blocker", "state": "opened", "link_type": "is_blocked_by"}])
    elif mode == "ambiguous_404":
        out(404, {"message": "404 Not Found"})
    elif mode == "auth_401":
        out(401, {"message": "401 Unauthorized"})
    elif mode == "perm_403":
        out(403, {"message": "403 Forbidden"})
    elif mode == "auth_403_license":
        out(403, {"message": "token is expired; requires ultimate license"})
    elif mode == "no_status_license":
        sys.stderr.write("requires a GitLab Ultimate license\n")
        sys.exit(1)
    elif mode == "tier_word_403":
        out(403, {"message": "403 Forbidden: frontier project access denied"})
    elif mode == "truncated":
        out(200, [], {"X-Total": "5"})
    elif mode == "unsupported_license":
        out(403, {"message": "This feature requires a GitLab Ultimate license"})
    else:
        out(200, [{"iid": 3, "title": "blocker", "state": "closed", "link_type": "is_blocked_by"}])

if method == "GET" and sub_path.startswith("issues/"):
    iid = sub_path.split("/")[1]
    if iid in st["issues"]:
        out(200, st["issues"][iid])
    out(404, {"message": "404 Issue Not Found"})

if method == "PUT" and sub_path.startswith("issues/"):
    if st.get("put_403"):
        out(403, {"message": "403 Forbidden"})
    iid = sub_path.split("/")[1]
    iss = st["issues"][iid]
    body = json.loads(stdin_data)
    st["writes"] += 1
    if "title" in body:
        iss["title"] = body["title"]
    if body.get("state_event") == "close":
        iss["state"] = "closed"
    rm = set(x.lower() for x in body.get("remove_labels", "").split(",") if x)
    iss["labels"] = [l for l in iss["labels"] if l.lower() not in rm]
    for a in body.get("add_labels", "").split(","):
        if a and a not in iss["labels"]:
            iss["labels"].append(a)
    state_path.write_text(json.dumps(st))
    out(200, iss)

out(404, {"message": "404 Not Found"})
`)

	repo := initStep6ATempRepo(t, "https://gitlab.com/org/sub/repo.git", "trunk: main\nmerge_mode: pr\n")
	env := []string{
		"PATH=" + fakeBin + ":" + os.Getenv("PATH"),
		"FAKE_GLAB_STATE=" + stateFile,
		"MDF_CACHE_HOME=" + filepath.Join(isoHome, "cache"),
	}

	writeState := func(mutate func(m map[string]any)) {
		raw, _ := os.ReadFile(stateFile)
		var st map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &st)
		} else {
			st = map[string]any{
				"writes":     0,
				"links_mode": "clear",
				"put_403":    false,
				"issues": map[string]any{
					"7":  map[string]any{"id": 107, "iid": 7, "title": "[Jot] gl idea", "description": "", "state": "opened", "labels": []string{"Draft", "biz::core"}, "web_url": "https://gitlab.com/org/sub/repo/-/issues/7"},
					"9":  map[string]any{"id": 109, "iid": 9, "title": "[Bug] crash on nil", "description": "", "state": "opened", "labels": []string{"bug", "status::backlog"}, "web_url": "https://gitlab.com/org/sub/repo/-/issues/9"},
					"10": map[string]any{"id": 110, "iid": 10, "title": "[FINAL] ready feat", "description": "", "state": "opened", "labels": []string{"type::prp", "status::backlog"}, "web_url": "https://gitlab.com/org/sub/repo/-/issues/10"},
				},
			}
		}
		mutate(st)
		b, _ := json.Marshal(st)
		if err := os.WriteFile(stateFile, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// V2: jot promote with 403 -> ERR_FORGE_AUTH, then recover & verify 0-write idempotent rerun!
	writeState(func(m map[string]any) { m["links_mode"] = "clear"; m["put_403"] = true })
	snap := testutil.SnapshotDir(t, repo)
	code, stdout, stderr := runCLIWithEnv(t, bin, repo, env, "jot", "promote", "#7", "--to", "prp", "--open-review")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrForgeAuth)
	testutil.AssertRepoUnchanged(t, repo, snap)

	// Recovery: allow PUT -> promote succeeds preserving custom label "biz::core" and #7.
	writeState(func(m map[string]any) { m["put_403"] = false })
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, "jot", "promote", "#7", "--to", "prp", "--open-review")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"[RFC v1] gl idea"`) || !strings.Contains(stdout, `"in_review"`) {
		t.Fatalf("jot promote failed: code=%d stderr=%q stdout=%s", code, stderr, stdout)
	}
	// Second rerun must perform 0 writes!
	rawBefore, _ := os.ReadFile(stateFile)
	var stBefore map[string]any
	_ = json.Unmarshal(rawBefore, &stBefore)
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, "jot", "promote", "#7", "--to", "prp", "--open-review")
	if code != 0 || stderr != "" {
		t.Fatalf("idempotent jot promote rerun failed: code=%d stderr=%q", code, stderr)
	}
	rawAfter, _ := os.ReadFile(stateFile)
	var stAfter map[string]any
	_ = json.Unmarshal(rawAfter, &stAfter)
	if stBefore["writes"] != stAfter["writes"] {
		t.Fatalf("idempotent promote performed extra writes: before=%v after=%v", stBefore["writes"], stAfter["writes"])
	}

	// V2 negative: promoting [FINAL] #10 -> ERR_WORKITEM_BLOCKED.
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, "jot", "promote", "#10", "--to", "prp")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, workitem.ErrWorkItemBlocked)

	// V3: blocked / 401 / generic 403 / 403 auth+license / no-HTTP-status / unrelated tier-root / ambiguous 404 / truncated pagination MUST block start #10 with ERR_WORKITEM_BLOCKED + zero repo mutation!
	for _, mode := range []string{"blocked", "auth_401", "perm_403", "auth_403_license", "no_status_license", "tier_word_403", "ambiguous_404", "truncated"} {
		writeState(func(m map[string]any) { m["links_mode"] = mode })
		snapV3 := testutil.SnapshotDir(t, repo)
		code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, "start", "#10")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, workitem.ErrWorkItemBlocked)
		testutil.AssertRepoUnchanged(t, repo, snapV3)
	}

	// V3 recovery: confirmable license unavailable -> degrades honestly and creates worktree!
	writeState(func(m map[string]any) { m["links_mode"] = "unsupported_license" })
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, "start", "#10")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"ok": true`) || !strings.Contains(stdout, "degraded") {
		t.Fatalf("start #10 under confirmable unsupported links failed: code=%d stderr=%q stdout=%s", code, stderr, stdout)
	}

	// V3 recovery (Bug): verify mdf start #9 succeeds when links are clear (GitLab MergePR --method rebase rejection is verified in internal/forge/gitlab/gitlab_test.go).
	writeState(func(m map[string]any) { m["links_mode"] = "clear" })
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, "start", "#9")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"ok": true`) {
		t.Fatalf("start #9 under clear links failed: code=%d stderr=%q stdout=%s", code, stderr, stdout)
	}
}

// TestStep6AFeishuE2E covers V5 and V6 including zero-Agent guard, decoy counting, Plan A, partial recovery, and offline fallback.
func TestStep6AFeishuE2E(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)
	isoHome := t.TempDir()
	decoyDir := t.TempDir()
	decoyLog := filepath.Join(t.TempDir(), "decoy.log")

	// Install claude & codex decoys on PATH: they must NEVER be executed (0 lines in decoyLog).
	for _, decoy := range []string{"claude", "codex"} {
		writeExecutableScript(t, decoyDir, decoy, "#!/bin/sh\necho "+decoy+" >> \""+decoyLog+"\"\nexit 99\n")
	}

	// 1) V5 negative: invalid feishu_space_uri in .mdf/config.yaml -> ERR_CONFIG_INVALID + zero side effects.
	badRepo := initStep6ATempRepo(t, "", "trunk: main\nmerge_mode: local\nfeishu_space_uri: http://evil-feishu.cn/wiki/bad\n")
	badSnap := testutil.SnapshotDir(t, badRepo)
	baseEnv := []string{
		"PATH=" + decoyDir + ":" + os.Getenv("PATH"),
		"MDF_CACHE_HOME=" + filepath.Join(isoHome, "cache"),
		"MDF_FEISHU_CONNECTOR=",
	}
	code, stdout, stderr := runCLIWithEnv(t, bin, badRepo, baseEnv, "tree")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrConfigInvalid)
	testutil.AssertRepoUnchanged(t, badRepo, badSnap)

	// 2) V6: valid feishu_space_uri, NO connector installed + claude/codex decoys in PATH.
	repo := initStep6ATempRepo(t, "", "trunk: main\nmerge_mode: local\nfeishu_space_uri: https://acme.feishu.cn/wiki/spc_synth\n")
	snap := testutil.SnapshotDir(t, repo)

	// V6 negative 1: MDF_FEISHU_CONNECTOR pointing to claude -> ERR_CONFIG_INVALID, decoy calls == 0.
	agentEnv := mergeEnv(baseEnv, "MDF_FEISHU_CONNECTOR="+filepath.Join(decoyDir, "claude"))
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, agentEnv, "jot", "hello")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrConfigInvalid)
	testutil.AssertRepoUnchanged(t, repo, snap)

	// V6 negative 2: missing connector -> ERR_FORGE_UNAVAILABLE on jot, ERR_WORKITEM_BLOCKED on start, decoy calls == 0.
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, baseEnv, "jot", "hello")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrForgeUnavailable)
	if !strings.Contains(stderr, "feishu_space_uri") || !strings.Contains(stderr, "mdf jot --local") {
		t.Errorf("missing connector stderr lacks actionable guidance: %q", stderr)
	}
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, baseEnv, "start", "PRP-01A2")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, workitem.ErrWorkItemBlocked)
	testutil.AssertRepoUnchanged(t, repo, snap)

	// V6 positive offline: jot --local and tree --offline succeed without connector!
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, baseEnv, "jot", "private idea", "--local")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"created_local"`) {
		t.Fatalf("jot --local failed: code=%d stderr=%q stdout=%s", code, stderr, stdout)
	}
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, baseEnv, "tree", "--offline")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"ok": true`) {
		t.Fatalf("tree --offline failed: code=%d stderr=%q stdout=%s", code, stderr, stdout)
	}

	// 3) V5 & V6 recovery: provide synthetic non-Agent connector script!
	connState := filepath.Join(t.TempDir(), "feishu-state.json")
	connBin := writeExecutableScript(t, t.TempDir(), "synth-feishu-conn", `#!/usr/bin/env python3
import json, os, sys
from pathlib import Path

req = json.loads(sys.stdin.read())
if req.get("version") != 1 or req.get("space_uri") != "https://acme.feishu.cn/wiki/spc_synth":
    print(json.dumps({"ok": False, "error_code": "invalid_response", "message": "unexpected version or space_uri"}))
    sys.exit(0)
p = Path(os.environ["FAKE_FEISHU_STATE"])
st = json.loads(p.read_text()) if p.exists() else {"writes": 0, "fail_update": False, "items": {}}

op = req["op"]
inp = req.get("input") or {}
if op == "create":
    url = "https://acme.feishu.cn/docx/doc_cli_01"
    st["writes"] += 1
    st["items"][url] = {"url": url, "node_id": "doc_cli_01", "title": inp.get("title", ""), "state": "open", "kind": inp.get("kind", "jot"), "status": inp.get("status", "draft"), "blocked_by": []}
    p.write_text(json.dumps(st))
    print(json.dumps({"ok": True, "item": st["items"][url]}))
elif op == "list":
    print(json.dumps({"ok": True, "sync_state": "synced", "items": list(st["items"].values())}))
elif op == "update":
    if st.get("fail_update"):
        print(json.dumps({"ok": False, "error_code": "unavailable", "message": "simulated update drop"}))
        sys.exit(0)
    url = inp.get("url")
    it = st["items"].get(url)
    if not it:
        for v in st["items"].values():
            if v.get("short_code") == req.get("id"):
                it = v
                break
    if not it:
        print(json.dumps({"ok": False, "error_code": "not_found", "message": "doc not found"}))
        sys.exit(0)
    st["writes"] += 1
    for k in ("short_code", "title", "body", "kind", "status"):
        if k in inp:
            it[k] = inp[k]
    p.write_text(json.dumps(st))
    print(json.dumps({"ok": True}))
elif op == "get":
    target = req.get("id")
    for v in st["items"].values():
        if target and v.get("short_code") == target:
            print(json.dumps({"ok": True, "sync_state": "synced", "item": v}))
            sys.exit(0)
    print(json.dumps({"ok": False, "error_code": "not_found", "message": "not found"}))
else:
    print(json.dumps({"ok": False, "error_code": "unsupported", "message": "unsupported op"}))
`)

	connEnv := mergeEnv(baseEnv,
		"MDF_FEISHU_CONNECTOR="+connBin,
		"FAKE_FEISHU_STATE="+connState,
	)

	// V5 partial success negative: fail op="update" after op="create" returns URL -> stderr MUST disclose recoverable URL & warning, local repo unchanged!
	_ = os.WriteFile(connState, []byte(`{"writes":0,"fail_update":true,"items":{}}`), 0o644)
	snapPartial := testutil.SnapshotDir(t, repo)
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, connEnv, "jot", "partial test")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrForgeUnavailable)
	if !strings.Contains(stderr, "https://acme.feishu.cn/docx/doc_cli_01") || !strings.Contains(stderr, "切勿盲目重建") {
		t.Fatalf("partial create stderr missing recoverable URL/guidance: %q", stderr)
	}
	testutil.AssertRepoUnchanged(t, repo, snapPartial)

	// Reset and run full Plan A create -> promote with rename -> idempotent 0-write rerun!
	_ = os.WriteFile(connState, []byte(`{"writes":0,"fail_update":false,"items":{}}`), 0o644)
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, connEnv, "jot", "feishu idea")
	if code != 0 || stderr != "" {
		t.Fatalf("feishu jot create failed: code=%d stderr=%q stdout=%s", code, stderr, stdout)
	}
	var envObj struct {
		Data struct {
			Item struct {
				ID       string `json:"id"`
				Title    string `json:"title"`
				URL      string `json:"url"`
				Degraded bool   `json:"degraded"`
			} `json:"item"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &envObj); err != nil {
		t.Fatalf("unmarshal jot output: %v\n%s", err, stdout)
	}
	shortID := envObj.Data.Item.ID
	if !strings.HasPrefix(shortID, "JOT-") || envObj.Data.Item.Degraded || envObj.Data.Item.URL != "https://acme.feishu.cn/docx/doc_cli_01" {
		t.Fatalf("unexpected feishu created item: %+v", envObj.Data.Item)
	}

	// Promote with --title rename -> preserves ID & URL, Degraded == false!
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, connEnv, "jot", "promote", shortID, "--to", "prp", "--title", "新标题")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"[RFC v1] 新标题"`) || strings.Contains(stdout, `"degraded": true`) {
		t.Fatalf("feishu jot promote rename failed: code=%d stderr=%q stdout=%s", code, stderr, stdout)
	}

	// Second rerun must execute 0 writes!
	stRaw1, _ := os.ReadFile(connState)
	var st1 map[string]any
	_ = json.Unmarshal(stRaw1, &st1)
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, connEnv, "jot", "promote", shortID, "--to", "prp", "--title", "新标题")
	if code != 0 || stderr != "" {
		t.Fatalf("feishu idempotent promote rerun failed: code=%d stderr=%q", code, stderr)
	}
	stRaw2, _ := os.ReadFile(connState)
	var st2 map[string]any
	_ = json.Unmarshal(stRaw2, &st2)
	if st1["writes"] != st2["writes"] {
		t.Fatalf("feishu idempotent promote performed extra writes: before=%v after=%v", st1["writes"], st2["writes"])
	}

	// V5: Feishu short-code direct start + fix deleted-<slug>.json recovery + close-out conservative no-misclose when has_open_prs_check absent.
	_ = os.WriteFile(connState, []byte(`{"writes":0,"fail_update":false,"items":{"https://acme.feishu.cn/docx/bug_01":{"short_code":"BUG-C4D5","url":"https://acme.feishu.cn/docx/bug_01","node_id":"bug_01","title":"[Bug] BUG-C4D5: nil pointer","state":"open","kind":"bug","status":"backlog","blocked_by":[]}}}`), 0o644)
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, connEnv, "start", "BUG-C4D5")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"ok": true`) {
		t.Fatalf("feishu start BUG-C4D5 failed: code=%d stderr=%q stdout=%s", code, stderr, stdout)
	}
	var startEnv struct {
		Data struct {
			WorktreePath string `json:"worktree_path"`
			Branch       string `json:"branch"`
			CommonDir    string `json:"common_dir"`
			Slug         string `json:"slug"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &startEnv); err != nil {
		t.Fatalf("unmarshal start output: %v", err)
	}
	// Delete <slug>.json and verify mdf fix BUG-C4D5 --once resumes in place on fix/bug-c4d5-*!
	_ = os.Remove(filepath.Join(startEnv.Data.CommonDir, "mdf", "deliveries", startEnv.Data.Slug+".json"))
	code, stdout, stderr = runCLIWithEnv(t, bin, startEnv.Data.WorktreePath, connEnv, "fix", "BUG-C4D5", "--once")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"ok": true`) {
		t.Fatalf("feishu fix BUG-C4D5 in-place recovery failed: code=%d stderr=%q stdout=%s", code, stderr, stdout)
	}
	// Commit on fix branch, merge locally into main, then run close-out from main -> cleans local worktree/branch AND conservatively keeps Feishu doc open!
	if err := os.WriteFile(filepath.Join(startEnv.Data.WorktreePath, "fix.txt"), []byte("fixed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, g := range [][]string{
		{"-C", startEnv.Data.WorktreePath, "add", "fix.txt"},
		{"-C", startEnv.Data.WorktreePath, "commit", "-m", "fix: resolve BUG-C4D5"},
		{"-C", repo, "merge", "--no-ff", startEnv.Data.Branch, "-m", "merge fix"},
	} {
		if out, err := exec.Command("git", g...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", g, err, out)
		}
	}
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, connEnv, "close-out", "--branch", startEnv.Data.Branch)
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"issue_closed": false`) || !strings.Contains(stdout, "keeping work item open") {
		t.Fatalf("feishu close-out should clean local but conservatively keep item open: code=%d stderr=%q stdout=%s", code, stderr, stdout)
	}

	// Verify 0 external Agent decoy invocations across entire test!
	if data, err := os.ReadFile(decoyLog); err == nil && len(bytes.TrimSpace(data)) > 0 {
		t.Fatalf("external Agent decoy was invoked! log=%q", string(data))
	}
}
