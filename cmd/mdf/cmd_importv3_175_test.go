package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/importv3"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestCLIInitFromV3Issue175GeneratedSourceAndFactAudit(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)
	sandbox := t.TempDir()
	cfgHome := filepath.Join(sandbox, "cfg")
	cacheHome := filepath.Join(sandbox, "cache")
	env := []string{
		"PATH=" + os.Getenv("PATH"),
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

	repo := testutil.InitTempGitRepo(t)
	runGitInDir(t, repo, "branch", "-M", "master")
	writeRelFile(t, repo, "src/app/app.go", "package app\nfunc Ok() bool { return true }\n")
	writeRelFile(t, repo, "schema/x.json", "{\"v\":1}\n")
	writeRelFile(t, repo, "docs/unrelated.md", "# Unrelated\n")
	writeRelFile(t, repo, "docs/system/app.md", "---\ntitle: \"App\"\ngenerated:\n  source: \"schema/x.json\"\n  generator: \"scripts/gen.sh\"\n---\n# App\n")
	writeRelFile(t, repo, "docs/system/overview.md", "---\ntitle: \"Overview\"\nevidence:\n  - path: \"src/app/app.go\"\n---\n# Overview\nSee [App](app.md).\n")
	writeRelFile(t, repo, ".mdf/manifest.yaml", `schema_version: 3
workflow:
  model: github-flow
  trunk: master
implementation_roots:
  - src/**
`)
	writeRelFile(t, repo, ".mdf/modules.yaml", `modules:
  app:
    sourceset:
      - "src/app/**"
    smoke:
      command: "true"
`)
	runGitInDir(t, repo, "add", ".")
	runGitInDir(t, repo, "commit", "-m", "seed external generated.source")

	// 1) Plan discloses unreachable generated.source and does not mutate repo.
	snap := testutil.SnapshotDir(t, repo)
	code, stdout, stderr := runCLIWithEnv(t, bin, repo, env, "init", "--from-v3", "--plan", "--unpinned")
	if code != 0 || stderr != "" {
		t.Fatalf("plan failed: code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)
	var planEnv struct {
		OK   bool            `json:"ok"`
		Data importv3.Result `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &planEnv); err != nil {
		t.Fatalf("decode plan json: %v\n%s", err, stdout)
	}
	if !strings.Contains(strings.Join(planEnv.Data.UnmappedItems, "\n"), "schema/x.json") {
		t.Fatalf("plan unmapped_items missing unreachable schema/x.json: %v", planEnv.Data.UnmappedItems)
	}

	// 2) Apply unpinned writes tracks into docs/system/app.md without auto-adding schema/x.json to contracts.
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, "init", "--from-v3", "--apply", "--unpinned")
	if code != 0 || stderr != "" {
		t.Fatalf("apply failed: code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	runGitInDir(t, repo, "add", ".")
	runGitInDir(t, repo, "commit", "-m", "migrate v3 to v4")
	runGitInDir(t, repo, "checkout", "-b", "feat/gen-check")

	// 3) Before adding schema/x.json to contracts: editing ONLY schema/x.json leaves fa empty_scope=true (漏审复现).
	writeRelFile(t, repo, "schema/x.json", "{\"v\":2}\n")
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, "fa", "--against", "master")
	if code != 0 || stderr != "" {
		t.Fatalf("fa before contracts failed: code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if !strings.Contains(stdout, `"empty_scope":true`) && !strings.Contains(stdout, `"empty_scope": true`) {
		t.Fatalf("expected fa empty_scope=true before adding schema/x.json to contracts, got:\n%s", stdout)
	}

	// 4) Explicitly add schema/x.json to contracts and commit baseline on master.
	writeRelFile(t, repo, "schema/x.json", "{\"v\":1}\n")
	runGitInDir(t, repo, "checkout", "master")
	cfgBytes, err := os.ReadFile(filepath.Join(repo, ".mdf", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	updatedCfg := string(cfgBytes) + "contracts:\n  - schema/x.json\n"
	writeRelFile(t, repo, ".mdf/config.yaml", updatedCfg)
	runGitInDir(t, repo, "add", ".mdf/config.yaml")
	runGitInDir(t, repo, "commit", "-m", "explicitly add schema/x.json to contracts")
	runGitInDir(t, repo, "checkout", "-b", "feat/gen-tracked")

	// 5) Editing ONLY schema/x.json now causes fa to select docs/system/app.md!
	writeRelFile(t, repo, "schema/x.json", "{\"v\":2}\n")
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, "fa", "--against", "master")
	if code != 0 || stderr != "" {
		t.Fatalf("fa after contracts failed: code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if strings.Contains(stdout, `"empty_scope":true`) || strings.Contains(stdout, `"empty_scope": true`) {
		t.Fatalf("expected fa to trigger after adding schema/x.json to contracts, got:\n%s", stdout)
	}
	if !strings.Contains(stdout, "docs/system/app.md") {
		t.Fatalf("expected fa to select docs/system/app.md, got:\n%s", stdout)
	}

	// 6) Revert schema/x.json and edit ONLY unrelated file -> fa returns empty_scope=true!
	writeRelFile(t, repo, "schema/x.json", "{\"v\":1}\n")
	writeRelFile(t, repo, "docs/unrelated.md", "# Unrelated updated\n")
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, "fa", "--against", "master")
	if code != 0 || stderr != "" {
		t.Fatalf("fa unrelated failed: code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if !strings.Contains(stdout, `"empty_scope":true`) && !strings.Contains(stdout, `"empty_scope": true`) {
		t.Fatalf("expected fa empty_scope=true on unrelated file change, got:\n%s", stdout)
	}
}

func TestCLIInitFromV3Issue175MdfEntryDeadLinkPairedRecovery(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)
	sandbox := t.TempDir()
	cfgHome := filepath.Join(sandbox, "cfg")
	cacheHome := filepath.Join(sandbox, "cache")
	env := []string{
		"PATH=" + os.Getenv("PATH"),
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

	repo := testutil.InitTempGitRepo(t)
	runGitInDir(t, repo, "branch", "-M", "master")
	writeRelFile(t, repo, "src/app/app.go", "package app\n")
	writeRelFile(t, repo, ".agents/skills/mdf/mdf_entry.py", "# legacy\n")
	writeRelFile(t, repo, "docs/system/overview.md", "---\ntitle: \"Overview\"\nevidence:\n  - path: \"src/app/app.go\"\n---\n# Overview\n")
	writeRelFile(t, repo, "changes/1.0.0/CHANGE.md", "# Release 1.0.0\n\nSee [entry](../../.agents/skills/mdf/mdf_entry.py).\n")
	writeRelFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: master}\nimplementation_roots:\n  - src/**\n")
	writeRelFile(t, repo, ".mdf/modules.yaml", "modules:\n  app:\n    sourceset:\n      - \"src/app/**\"\n    smoke:\n      command: \"true\"\n")
	runGitInDir(t, repo, "add", ".")
	runGitInDir(t, repo, "commit", "-m", "seed archive dead link to mdf_entry.py")

	// #103 negative: stdout == "", ERR_CHECK_FAILED, exit 1, zero mutation.
	snap := testutil.SnapshotDir(t, repo)
	code, stdout, stderr := runCLIWithEnv(t, bin, repo, env, "init", "--from-v3", "--apply", "--unpinned")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrCheckFailed)
	testutil.AssertRepoUnchanged(t, repo, snap)
	if !strings.Contains(stderr, "changes/1.0.0/CHANGE.md") || !strings.Contains(stderr, "inline code") || !strings.Contains(stderr, "init --from-v3 --apply --unpinned") {
		t.Fatalf("stderr missing fix/retry details:\n%s", stderr)
	}

	// Paired recovery: replace broken link with inline code -> apply succeeds -> 2nd run noop.
	writeRelFile(t, repo, "changes/1.0.0/CHANGE.md", "# Release 1.0.0\n\nSee `.agents/skills/mdf/mdf_entry.py`.\n")
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, "init", "--from-v3", "--apply", "--unpinned")
	if code != 0 || stderr != "" {
		t.Fatalf("recovery apply failed: code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	var env1 struct {
		OK   bool            `json:"ok"`
		Data importv3.Result `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &env1); err != nil {
		t.Fatalf("decode apply json: %v\n%s", err, stdout)
	}
	if !env1.OK || !env1.Data.Applied || !env1.Data.CheckFullReady || len(env1.Data.RemovedFiles) != 1 {
		t.Fatalf("unexpected recovery apply result: %+v", env1)
	}

	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, "init", "--from-v3", "--apply", "--unpinned")
	if code != 0 || stderr != "" {
		t.Fatalf("2nd run failed: code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	var env2 struct {
		OK   bool            `json:"ok"`
		Data importv3.Result `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &env2); err != nil {
		t.Fatalf("decode noop json: %v\n%s", err, stdout)
	}
	if !env2.OK || !env2.Data.Noop || env2.Data.Applied || len(env2.Data.WrittenFiles) != 0 {
		t.Fatalf("expected noop on 2nd run, got: %+v", env2)
	}
}
