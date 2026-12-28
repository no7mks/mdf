package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/pr"
	"github.com/no7mks/mdf/internal/release"
	"github.com/no7mks/mdf/internal/testutil"
	"github.com/no7mks/mdf/internal/workitem"
)

type fakePublishCommitChecks struct {
	fn func(sha string) (forge.CommitCheckSummary, error)
}

func (f *fakePublishCommitChecks) FetchCommitChecks(_ context.Context, sha string) (forge.CommitCheckSummary, error) {
	return f.fn(sha)
}

func noCredEnv(t *testing.T) []string {
	t.Helper()
	isoHome := t.TempDir()
	return []string{
		"HOME=" + isoHome,
		"MDF_CONFIG_HOME=" + filepath.Join(isoHome, "mdf-cfg"),
		"XDG_CONFIG_HOME=" + filepath.Join(isoHome, "xdg-cfg"),
		"XDG_CACHE_HOME=" + filepath.Join(isoHome, "xdg-cache"),
		"GH_TOKEN=",
		"GITHUB_TOKEN=",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
	}
}

func runInProc(workDir string, args ...string) (int, string, string) {
	var so, se bytes.Buffer
	if len(args) == 0 {
		return 2, "", "mdf: [ERR_INVALID_USAGE] missing command\n"
	}
	cmd, ok := defaultRegistry.Lookup(args[0])
	if !ok {
		return writeError(&se, errcode.New(errcode.ErrUnknownCommand, fmt.Sprintf("unknown command %q", args[0]))), so.String(), se.String()
	}
	ctx := &Context{
		WorkDir:  workDir,
		Stdout:   &so,
		Stderr:   &se,
		Registry: defaultRegistry,
	}
	if err := cmd.Run(ctx, args[1:]); err != nil {
		return writeError(&se, err), so.String(), se.String()
	}
	return 0, so.String(), se.String()
}

func TestReleaseE2E_V1_V2_V3_V4_LifecycleAndRSync(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	env := noCredEnv(t)

	cfg := `trunk: v4
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  app:
    path: pkg/app
    test_cmd: "sh -c 'true'"
    docs:
      - docs/system/app.md
`
	_, repo, bare := initDeliveryRepoWithBare(t, cfg)
	writeFileDel(t, repo, "pkg/app/app.go", "package app\nfunc Ver() int { return 1 }\n")
	writeFileDel(t, repo, "docs/system/app.md", "# app\n\nTracks [app.go](../../pkg/app/app.go).\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "feat(app): initial v1")
	runGitDel(t, repo, "remote", "add", "origin", bare)
	runGitDel(t, repo, "push", "-u", "origin", "v4")

	// V2 negative: +build rejected (exit 2 ERR_INVALID_USAGE), zero side effects (in-process + subprocess).
	snap0 := testutil.SnapshotDir(t, repo)
	code, out, errS := runInProc(repo, "start", "release", "1.0.0+build1")
	testutil.AssertExitErrCode(t, code, out, errS, 2, errcode.ErrInvalidUsage)
	testutil.AssertRepoUnchanged(t, repo, snap0)

	// V2 positive: start release 1.0.0 creates release/v1.0.0 worktree (in-process for coverage).
	code, out, errS = runInProc(repo, "start", "release", "1.0.0")
	if code != 0 || errS != "" {
		t.Fatalf("start release 1.0.0 failed: code=%d out=%q err=%q", code, out, errS)
	}
	var startEnv struct {
		Data struct {
			WorktreePath string `json:"worktree_path"`
			Branch       string `json:"branch"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &startEnv); err != nil {
		t.Fatalf("unmarshal start release: %v\n%s", err, out)
	}
	relWT := startEnv.Data.WorktreePath
	if startEnv.Data.Branch != "release/v1.0.0" {
		t.Fatalf("branch = %q, want release/v1.0.0", startEnv.Data.Branch)
	}

	// V1 negative (#103): invalid release-notes.json fails consolidate with ERR_RELEASE_NOTES_INVALID, stdout=="", ZERO writes!
	writeFileDel(t, relWT, "changes/1.0.0/release-notes.json", `{"project":"MDF","bad_field":1}`)
	snapV1 := testutil.SnapshotDir(t, relWT)
	code, out, errS = runInProc(relWT, "consolidate", "--date", "2026-12-26")
	testutil.AssertExitErrCode(t, code, out, errS, 1, release.ErrReleaseNotesInvalid)
	testutil.AssertRepoUnchanged(t, relWT, snapV1)

	// V1 recovery: valid release-notes.json -> consolidate generates CHANGELOG.md + audited offline HTML!
	validNotes := map[string]any{
		"project":  "SampleApp",
		"audience": "研发与测试",
		"title":    "首个正式版本",
		"subtitle": "包含基础模块",
		"summary":  "完成首个版本发布归档。",
		"groups": []map[string]any{
			{
				"id":    "core",
				"label": "核心功能",
				"cards": []map[string]any{
					{
						"title":   "初始化应用模块",
						"analogy": "打好地基",
						"before":  "空白仓库",
						"after":   "具备 app 模块与文档",
						"tip":     "可直接运行 verify",
						"hot":     true,
						"entries": []string{"Added#1"},
					},
				},
			},
		},
		"checklist": []map[string]any{
			{"title": "离线打开检查", "priority": "P0", "steps": "打开 HTML", "expect": "正常渲染"},
		},
	}
	rawNotes, _ := json.Marshal(validNotes)
	writeFileDel(t, relWT, "changes/1.0.0/release-notes.json", string(rawNotes))

	code, out, errS = runInProc(relWT, "consolidate", "--date", "2026-12-26")
	if code != 0 || errS != "" {
		t.Fatalf("consolidate recovery failed: code=%d out=%q err=%q", code, out, errS)
	}
	htmlPath := filepath.Join(relWT, "changes/1.0.0/release-notes-1.0.0.html")
	if _, statErr := os.Stat(htmlPath); statErr != nil {
		t.Fatalf("expected generated offline HTML at %s: %v", htmlPath, statErr)
	}
	// Second consolidate is idempotent noop.
	code, out, errS = runInProc(relWT, "consolidate", "--date", "2026-12-26")
	if code != 0 || errS != "" || !strings.Contains(out, `"noop": true`) {
		t.Fatalf("second consolidate = code=%d out=%q err=%q, want noop=true", code, out, errS)
	}
	// release-notes --check, --dry-run, and idempotent write (in-process).
	code, out, errS = runInProc(relWT, "release-notes", "--check", "--date", "2026-12-26")
	if code != 0 || errS != "" {
		t.Fatalf("release-notes --check failed: code=%d out=%q err=%q", code, out, errS)
	}
	code, out, errS = runInProc(relWT, "release-notes", "--dry-run", "--date", "2026-12-26")
	if code != 0 || errS != "" {
		t.Fatalf("release-notes --dry-run failed: code=%d out=%q err=%q", code, out, errS)
	}
	code, out, errS = runInProc(relWT, "release-notes", "--date", "2026-12-26")
	if code != 0 || errS != "" || !strings.Contains(out, `"noop": true`) {
		t.Fatalf("release-notes idempotent failed: code=%d out=%q err=%q", code, out, errS)
	}

	// Commit consolidated archive R.
	runGitDel(t, relWT, "add", ".")
	runGitDel(t, relWT, "commit", "-m", "chore(release): consolidate v1.0.0")
	rCommit := runGitDel(t, relWT, "rev-parse", "HEAD")

	// V3 negative: before verify --full, publish fails ERR_DELIVERY_BLOCKED (stdout=="") and zero tag created.
	snapPrePub := testutil.SnapshotDir(t, relWT)
	code, out, errS = runInProc(relWT, "publish")
	testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrDeliveryBlocked)
	testutil.AssertRepoUnchanged(t, relWT, snapPrePub)

	// V3 negative: local mode + --require-checks -> ERR_INVALID_USAGE exit 2.
	code, out, errS = runInProc(relWT, "publish", "--require-checks")
	testutil.AssertExitErrCode(t, code, out, errS, 2, errcode.ErrInvalidUsage)

	// Run verify --full on R.
	code, out, errS = runInProc(relWT, "verify", "--full", "--candidate", "head")
	if code != 0 || errS != "" {
		t.Fatalf("verify --full failed: code=%d out=%q err=%q", code, out, errS)
	}

	// V3 negative: unpublished release merge into trunk MUST fail ERR_DELIVERY_BLOCKED.
	code, out, errS = runInProc(relWT, "merge")
	testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrDeliveryBlocked)

	// V4 positive: publish creates annotated tag v1.0.0 on exact R (real subprocess binary E2E check!).
	code, out, errS = runCLIWithEnv(t, bin, relWT, env, "publish")
	if code != 0 || errS != "" || !strings.Contains(out, `"status": "published"`) {
		t.Fatalf("publish failed: code=%d out=%q err=%q", code, out, errS)
	}
	// V4 idempotent retry -> already_published (in-process).
	code, out, errS = runInProc(relWT, "publish")
	if code != 0 || errS != "" || !strings.Contains(out, `"status": "already_published"`) {
		t.Fatalf("idempotent publish failed: code=%d out=%q err=%q", code, out, errS)
	}

	// V4 negative: post-publish consolidate & release-notes MUST fail ERR_RELEASE_IMMUTABLE (stdout=="", zero writes).
	snapPostPub := testutil.SnapshotDir(t, relWT)
	code, out, errS = runInProc(relWT, "consolidate")
	testutil.AssertExitErrCode(t, code, out, errS, 1, release.ErrReleaseImmutable)
	testutil.AssertRepoUnchanged(t, relWT, snapPostPub)

	code, out, errS = runInProc(relWT, "release-notes")
	testutil.AssertExitErrCode(t, code, out, errS, 1, release.ErrReleaseImmutable)
	testutil.AssertRepoUnchanged(t, relWT, snapPostPub)

	// V4 #117 R_sync: advance trunk v4, merge v4 into release/v1.0.0, delete local cache, merge back & close-out!
	writeFileDel(t, repo, "pkg/app/app.go", "package app\nfunc Ver() int { return 2 }\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "feat(app): parallel v2 on trunk")

	runGitDel(t, relWT, "merge", "--no-ff", "v4", "-m", "chore: sync v4 into release/v1.0.0")
	// Delete delivery cache to prove tag-based self-healing!
	commonDir := runGitDel(t, relWT, "rev-parse", "--git-common-dir")
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(relWT, commonDir)
	}
	_ = os.RemoveAll(filepath.Join(commonDir, "mdf", "deliveries"))

	// Pure archive R_sync merges cleanly into trunk without rerunning verify --full or moving v1.0.0 tag!
	code, out, errS = runInProc(relWT, "merge")
	if code != 0 || errS != "" || !strings.Contains(out, `"status": "merged"`) {
		t.Fatalf("R_sync merge failed: code=%d out=%q err=%q", code, out, errS)
	}
	// Verify tag v1.0.0 still points to exact original R!
	tagTarget := runGitDel(t, repo, "rev-parse", "v1.0.0^{commit}")
	if tagTarget != rCommit {
		t.Fatalf("tag v1.0.0 moved from %s to %s", rCommit, tagTarget)
	}
	// Close-out succeeds from main repo targeting release/v1.0.0 (subprocess binary check!).
	code, out, errS = runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "release/v1.0.0")
	if code != 0 || errS != "" {
		t.Fatalf("close-out release/v1.0.0 failed: code=%d out=%q err=%q", code, out, errS)
	}
}

func TestReleaseE2E_V3_VerifyFullPureIsolatedAndPRModeCI(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	env := noCredEnv(t)

	// 1) Pure hard-isolated repo with trunk: v4 & modules: {} -> mdf verify --full passes (EmptyScope: true, 0 commands).
	_, isoRepo, _ := initDeliveryRepoWithBare(t, "trunk: v4\nmerge_mode: local\nmodules: {}\n")
	// Remove non-isolated README.md and .gitignore so tree is 100% hard-isolated + .mdf/config.yaml.
	_ = os.Remove(filepath.Join(isoRepo, "README.md"))
	_ = os.Remove(filepath.Join(isoRepo, ".gitignore"))
	writeFileDel(t, isoRepo, "docs/guide.md", "# Guide\n")
	writeFileDel(t, isoRepo, "CHANGELOG.md", "# Changelog\n\n## [v1.0.0] - 2026-12-26\n\n### Added\n\n- Docs only\n")
	runGitDel(t, isoRepo, "add", "-A")
	runGitDel(t, isoRepo, "commit", "-m", "docs: pure isolated repo")

	code, out, errS := runInProc(isoRepo, "verify", "--full", "--candidate", "head")
	if code != 0 || errS != "" || !strings.Contains(out, `"empty_scope": true`) {
		t.Fatalf("pure isolated verify --full failed: code=%d out=%q err=%q", code, out, errS)
	}

	// 2) Add non-isolated app.go without modules -> mdf verify --full MUST keep existing contract:
	// exit 1, stderr starts with mdf: [ERR_VERIFY_FAILED], stdout has ok: false & reason: no_runnable_verify_commands!
	writeFileDel(t, isoRepo, "app.go", "package main\n")
	runGitDel(t, isoRepo, "add", "app.go")
	runGitDel(t, isoRepo, "commit", "-m", "feat: add unowned app.go")
	code, out, errS = runCLIWithEnv(t, bin, isoRepo, env, "verify", "--full", "--candidate", "head")
	if code != 1 || !strings.HasPrefix(errS, "mdf: [ERR_VERIFY_FAILED]") || !strings.Contains(out, `"ok": false`) || !strings.Contains(out, `"no_runnable_verify_commands"`) {
		t.Fatalf("unowned verify --full contract mismatch: code=%d out=%q err=%q", code, out, errS)
	}

	// 3) In-process PR mode publish with fake CommitChecksClient: pending (--no-watch), ci_failed, Forge auth error -> then pass!
	_, prRepo, prBare := initDeliveryRepoWithBare(t, "trunk: v4\nmerge_mode: pr\nmodules: {}\n")
	_ = os.Remove(filepath.Join(prRepo, "README.md"))
	writeFileDel(t, prRepo, ".github/workflows/ci.yml", "name: CI\non: [push]\n")
	writeFileDel(t, prRepo, "CHANGELOG.md", "# Changelog\n\n## [v1.0.0] - 2026-12-26\n\n### Added\n\n- Release\n")
	writeFileDel(t, prRepo, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nmodules:\n  app:\n    path: pkg/app\n    test_cmd: \"sh -c 'true'\"\n    docs: none\n")
	writeFileDel(t, prRepo, "pkg/app/a.go", "package app\n")
	runGitDel(t, prRepo, "add", "-A")
	runGitDel(t, prRepo, "commit", "-m", "feat: pr mode base")
	runGitDel(t, prRepo, "remote", "add", "origin", prBare)
	runGitDel(t, prRepo, "push", "-u", "origin", "v4")

	runGitDel(t, prRepo, "checkout", "-b", "release/v1.0.0")
	writeFileDel(t, prRepo, "changes/1.0.0/note.md", "---\ncategory: Added\n---\n\n- Release\n")
	runGitDel(t, prRepo, "add", ".")
	runGitDel(t, prRepo, "commit", "-m", "chore(release): v1.0.0")
	rSHA := runGitDel(t, prRepo, "rev-parse", "HEAD")

	// Verify --full on R.
	code, out, errS = runInProc(prRepo, "verify", "--full", "--candidate", "head")
	if code != 0 || errS != "" {
		t.Fatalf("prRepo verify --full failed: code=%d out=%q err=%q", code, out, errS)
	}

	// Bare remote + --require-checks -> ERR_FORGE_UNAVAILABLE (zero downgrade!).
	code, out, errS = runInProc(prRepo, "publish", "--require-checks")
	testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrForgeUnavailable)

	// In-process publish with injected CommitChecksClient: empty checks + --no-watch -> ERR_DELIVERY_BLOCKED!
	runInProcPublish := func(client forge.CommitChecksClient, args ...string) (int, string, string) {
		reg := NewRegistry()
		reg.Register(newPublishCommand(publishDeps{
			Runner:        forge.OSExecRunner{},
			Git:           gitprobe.ExecGitRunner{},
			Clock:         pr.RealClock{},
			CommitsClient: client,
		}))
		var so, se bytes.Buffer
		cmd, _ := reg.Lookup("publish")
		err := cmd.Run(&Context{WorkDir: prRepo, Stdout: &so, Stderr: &se}, args)
		if err != nil {
			return writeError(&se, err), so.String(), se.String()
		}
		return 0, so.String(), se.String()
	}

	c, o, e := runInProcPublish(&fakePublishCommitChecks{fn: func(sha string) (forge.CommitCheckSummary, error) {
		return forge.CommitCheckSummary{HeadSHA: sha}, nil
	}}, "--no-watch", "--require-checks")
	testutil.AssertExitErrCode(t, c, o, e, 1, errcode.ErrDeliveryBlocked)

	c, o, e = runInProcPublish(&fakePublishCommitChecks{fn: func(_ string) (forge.CommitCheckSummary, error) {
		return forge.CommitCheckSummary{}, errcode.New(errcode.ErrForgeAuth, "unauthorized")
	}}, "--require-checks")
	testutil.AssertExitErrCode(t, c, o, e, 1, errcode.ErrForgeAuth)

	// Recovery: exact R checks pass -> annotated tag v1.0.0 created & pushed to bare remote!
	c, o, e = runInProcPublish(&fakePublishCommitChecks{fn: func(sha string) (forge.CommitCheckSummary, error) {
		if sha != rSHA {
			t.Fatalf("WatchCommitChecks queried %s, want exact R %s", sha, rSHA)
		}
		return forge.CommitCheckSummary{
			HeadSHA: sha,
			Checks: []forge.CheckItem{
				{Kind: "check_run", Name: "test", Status: "completed", Conclusion: "success", HeadSHA: sha},
			},
		}, nil
	}}, "--require-checks")
	if c != 0 || e != "" || !strings.Contains(o, `"ci_status": "passed"`) {
		t.Fatalf("publish recovery failed: code=%d out=%q err=%q", c, o, e)
	}
}

func TestReleaseE2E_V5_SupportMaintenanceLineAndSyncTag(t *testing.T) {
	t.Parallel()
	bin := getSharedDeliveryBin(t)
	env := noCredEnv(t)

	cfg := `trunk: v4
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  app:
    path: pkg/app
    test_cmd: "sh -c 'true'"
    docs:
      - docs/system/app.md
`
	_, repo, bare := initDeliveryRepoWithBare(t, cfg)
	writeFileDel(t, repo, "pkg/app/app.go", "package app\nfunc V() int { return 1 }\n")
	writeFileDel(t, repo, "docs/system/app.md", "# app\n\nTracks [app.go](../../pkg/app/app.go).\n")
	writeFileDel(t, repo, "CHANGELOG.md", "# Changelog\n\n## [v1.2.0] - 2026-12-25\n\n### Added\n\n- Initial 1.2.0\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "feat: v1.2.0")
	base120 := runGitDel(t, repo, "rev-parse", "HEAD")
	runGitDel(t, repo, "tag", "-a", "v1.2.0", "-m", "Release v1.2.0", base120)
	runGitDel(t, repo, "remote", "add", "origin", bare)
	runGitDel(t, repo, "push", "-u", "origin", "v4", "refs/tags/v1.2.0")

	// Advance trunk v4 ahead of v1.2.0.
	writeFileDel(t, repo, "pkg/app/app.go", "package app\nfunc V() int { return 2 }\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "feat: v2 work on trunk")
	runGitDel(t, repo, "push", "origin", "v4")

	// V2 negative: --support + --from mutually exclusive (exit 2 ERR_INVALID_USAGE).
	code, out, errS := runInProc(repo, "start", "fix/bad", "--support", "1.2", "--from", "v4")
	testutil.AssertExitErrCode(t, code, out, errS, 2, errcode.ErrInvalidUsage)

	// V5 negative: nonexistent support line 9.9 -> ERR_TARGET_NOT_FOUND, zero .git writes!
	snapEmpty := testutil.SnapshotDir(t, repo)
	code, out, errS = runInProc(repo, "start", "fix/missing", "--support", "9.9")
	testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrTargetNotFound)
	testutil.AssertRepoUnchanged(t, repo, snapEmpty)

	// V2/V5 positive: start patch branch via --support 1.2 (in-process for coverage).
	code, out, errS = runInProc(repo, "start", "fix/patch-121", "--support", "1.2")
	if code != 0 || errS != "" {
		t.Fatalf("start --support 1.2 failed: code=%d out=%q err=%q", code, out, errS)
	}
	var supStart struct {
		Data struct {
			WorktreePath string `json:"worktree_path"`
			TargetRef    string `json:"target_ref"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &supStart); err != nil {
		t.Fatal(err)
	}
	patchWT := supStart.Data.WorktreePath
	if supStart.Data.TargetRef != "support/1.2" {
		t.Fatalf("TargetRef = %q, want support/1.2", supStart.Data.TargetRef)
	}

	// Normal --from support/1.2 still works without interception (zero regression!).
	code, out, errS = runInProc(repo, "start", "fix/plain-from-support", "--from", "support/1.2")
	if code != 0 || errS != "" {
		t.Fatalf("normal start --from support/1.2 regressed: code=%d out=%q err=%q", code, out, errS)
	}

	// Make patch commit + CHANGELOG v1.2.1 on patchWT.
	writeFileDel(t, patchWT, "pkg/app/app.go", "package app\nfunc V() int { return 121 }\n")
	writeFileDel(t, patchWT, "CHANGELOG.md", "# Changelog\n\n## [v1.2.1] - 2026-12-26\n\n### Fixed\n\n- Security patch 1.2.1\n\n## [v1.2.0] - 2026-12-25\n\n### Added\n\n- Initial 1.2.0\n")
	writeFileDel(t, patchWT, "changes/1.2.1/sec.md", "---\ncategory: Fixed\n---\n\n- Security patch 1.2.1\n")
	runGitDel(t, patchWT, "add", ".")
	runGitDel(t, patchWT, "commit", "-m", "fix(app): security patch 1.2.1")

	// Pass all 3 domains on patchWT against support/1.2.
	passAllThreeDomains(t, bin, patchWT, env)

	// V5 negative: before merging patch into support/1.2, publish returns ERR_NOT_MERGED!
	code, out, errS = runInProc(patchWT, "publish", "1.2.1", "--target", "support/1.2")
	testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrNotMerged)

	// V5 negative: attempting to back-flow support/1.2 patch into trunk v4 MUST fail ERR_DELIVERY_BLOCKED!
	code, out, errS = runInProc(patchWT, "merge", "--into", "v4")
	testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrDeliveryBlocked)

	// Merge patch into support/1.2 -> M!
	code, out, errS = runInProc(patchWT, "merge")
	if code != 0 || errS != "" {
		t.Fatalf("merge into support/1.2 failed: code=%d out=%q err=%q", code, out, errS)
	}
	mCommit := runGitDel(t, repo, "rev-parse", "support/1.2")

	// V5 negative: even after deleting cache, diverged support/1.2 patch branch cannot back-flow into v4!
	commonDir := runGitDel(t, repo, "rev-parse", "--git-common-dir")
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(repo, commonDir)
	}
	_ = os.RemoveAll(filepath.Join(commonDir, "mdf", "deliveries"))
	code, out, errS = runInProc(patchWT, "merge", "--into", "v4")
	testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrDeliveryBlocked)

	// V5 negative: M has not passed verify --full under support/1.2 yet -> publish returns ERR_DELIVERY_BLOCKED!
	code, out, errS = runInProc(patchWT, "publish", "1.2.1", "--target", "support/1.2")
	testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrDeliveryBlocked)

	// Verify M on support/1.2 worktree, then publish 1.2.1 -> tags exact M!
	supWT := filepath.Join(t.TempDir(), "sup-12-wt")
	runGitDel(t, repo, "worktree", "add", supWT, "support/1.2")
	code, out, errS = runInProc(supWT, "verify", "--full", "--candidate", "head")
	if code != 0 || errS != "" {
		t.Fatalf("verify --full on support/1.2 failed: code=%d out=%q err=%q", code, out, errS)
	}
	code, out, errS = runInProc(supWT, "publish", "1.2.1", "--target", "support/1.2")
	if code != 0 || errS != "" || !strings.Contains(out, fmt.Sprintf(`"published_commit": %q`, mCommit)) {
		t.Fatalf("publish 1.2.1 on support/1.2 failed: code=%d out=%q err=%q", code, out, errS)
	}
	// B3: Idempotent retry on exact same M returns already_published with zero writes!
	snapRetry := testutil.SnapshotDir(t, repo)
	code, out, errS = runInProc(supWT, "publish", "1.2.1", "--target", "support/1.2")
	if code != 0 || errS != "" || !strings.Contains(out, `"status": "already_published"`) {
		t.Fatalf("support publish retry failed: code=%d out=%q err=%q", code, out, errS)
	}
	testutil.AssertRepoUnchanged(t, repo, snapRetry)

	// B3 conflicts: lightweight tag, wrong commit, and wrong tag body must fail ERR_RELEASE_TAG_CONFLICT with zero writes!
	for _, tc := range []struct {
		name  string
		setup func()
	}{
		{"lightweight", func() { runGitDel(t, supWT, "tag", "v1.2.2", mCommit) }},
		{"wrong_commit", func() { runGitDel(t, supWT, "tag", "-a", "v1.2.2", "-m", "Release v1.2.2", base120) }},
		{"wrong_body", func() { runGitDel(t, supWT, "tag", "-a", "v1.2.2", "-m", "Conflicting body", mCommit) }},
	} {
		tc.setup()
		snapConf := testutil.SnapshotDir(t, repo)
		code, out, errS = runInProc(supWT, "publish", "1.2.2", "--target", "support/1.2")
		testutil.AssertExitErrCode(t, code, out, errS, 1, release.ErrReleaseTagConflict)
		testutil.AssertRepoUnchanged(t, repo, snapConf)
		runGitDel(t, supWT, "tag", "-d", "v1.2.2")
	}

	// V5 positive: trunk-based --sync-tag v1.2.1 syncs ONLY CHANGELOG.md + changes/1.2.1/** and merges cleanly into v4!
	code, out, errS = runInProc(repo, "start", "chore/sync-v121")
	if code != 0 || errS != "" {
		t.Fatalf("start chore/sync-v121 failed: code=%d out=%q err=%q", code, out, errS)
	}
	var syncStart struct {
		Data struct {
			WorktreePath string `json:"worktree_path"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &syncStart)
	syncWT := syncStart.Data.WorktreePath

	code, out, errS = runInProc(syncWT, "consolidate", "--sync-tag", "v1.2.1")
	if code != 0 || errS != "" || !strings.Contains(out, `"status": "synced"`) {
		t.Fatalf("consolidate --sync-tag v1.2.1 failed: code=%d out=%q err=%q", code, out, errS)
	}
	// Verify app.go on trunk sync branch is STILL V()==2 (zero support code leakage!).
	appBytes, _ := os.ReadFile(filepath.Join(syncWT, "pkg/app/app.go"))
	if !strings.Contains(string(appBytes), "return 2") {
		t.Fatalf("sync branch leaked support code:\n%s", string(appBytes))
	}
	runGitDel(t, syncWT, "add", ".")
	runGitDel(t, syncWT, "commit", "-m", "docs(changelog): sync v1.2.1 records")
	// Pure isolated sync branch merges cleanly into v4 with 0 verify/cr (subprocess binary check!).
	code, out, errS = runCLIWithEnv(t, bin, syncWT, env, "merge")
	if code != 0 || errS != "" || !strings.Contains(out, `"status": "merged"`) {
		t.Fatalf("sync branch merge into v4 failed: code=%d out=%q err=%q", code, out, errS)
	}
}

func TestReleaseE2E_StartSupportWithWorkItemPreflight(t *testing.T) {
	t.Parallel()
	_, repo, bare := initDeliveryRepoWithBare(t, "trunk: v4\nmerge_mode: pr\nmodules: {}\n")
	writeFileDel(t, repo, "app.go", "package main\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "feat: init")
	runGitDel(t, repo, "remote", "add", "origin", bare)
	runGitDel(t, repo, "push", "-u", "origin", "v4")
	base := runGitDel(t, repo, "rev-parse", "HEAD")
	runGitDel(t, repo, "tag", "-a", "v1.2.0", "-m", "Release v1.2.0", base)
	runGitDel(t, repo, "push", "origin", "refs/tags/v1.2.0")

	runStartReg := func(client *inMemForgeClient, args ...string) (int, string, string) {
		reg := buildTestWorkItemRegistry(client)
		cmd, _ := reg.Lookup("start")
		var so, se bytes.Buffer
		err := cmd.Run(&Context{WorkDir: repo, Stdout: &so, Stderr: &se, Registry: reg}, args)
		if err != nil {
			return writeError(&se, err), so.String(), se.String()
		}
		return 0, so.String(), se.String()
	}

	// Negative (#103): blocked --issue #99 rejects BEFORE touching support/1.2 or .git/**!
	blockedClient := newInMemForgeClient(map[string]forge.WorkItem{
		"#99": {
			ID: "#99", Kind: forge.KindBug, Title: "[Bug] Patch 1.2", State: "open",
			Status: forge.StatusBacklog,
			BlockedBy: []forge.BlockerRef{
				{ID: "#10", Number: 10, Title: "blocker", State: "open"},
			},
		},
	})
	snap := testutil.SnapshotDir(t, repo)
	code, out, errS := runStartReg(blockedClient, "fix/wi-support", "--support", "1.2", "--issue", "#99")
	testutil.AssertExitErrCode(t, code, out, errS, 1, workitem.ErrWorkItemBlocked)
	testutil.AssertRepoUnchanged(t, repo, snap)

	// Recovery: unblocked --issue #99 aligns support/1.2, creates worktree, and persists workitem binding!
	readyClient := newInMemForgeClient(map[string]forge.WorkItem{
		"#99": {
			ID: "#99", Kind: forge.KindBug, Title: "[Bug] Patch 1.2", State: "open",
			Status: forge.StatusBacklog,
		},
	})
	code, out, errS = runStartReg(readyClient, "fix/wi-support", "--support", "1.2", "--issue", "#99")
	if code != 0 || errS != "" || !strings.Contains(out, `"target_ref": "support/1.2"`) {
		t.Fatalf("start --support 1.2 --issue #99 recovery failed: code=%d out=%q err=%q", code, out, errS)
	}
	commonDir := runGitDel(t, repo, "rev-parse", "--git-common-dir")
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(repo, commonDir)
	}
	if b, ok, err := workitem.ReadDeliveryBinding(commonDir, "fix-wi-support"); err != nil || !ok || b.ItemID != "#99" {
		t.Fatalf("expected persisted delivery binding for #99, got b=%+v ok=%v err=%v", b, ok, err)
	}
}

// TestReleaseUnpublishedLandingNeverShortCircuitsOrClosesOut covers #49/#78/#117:
// When a release/* branch has NOT been published (no annotated tag v<ver>, PublishedCommit==""),
// even if its local cache is wiped at cutpoint C (so CheckLanding sees is-ancestor(C, targetTip)==true),
// `mdf pr`, `mdf merge`, `mdf deliver`, and `mdf close-out` must NEVER falsely report merged/close-out
// or delete the unpublished release worktree/branch, and must recover cleanly once published & merged.
func TestReleaseUnpublishedLandingNeverShortCircuitsOrClosesOut(t *testing.T) {
	t.Parallel()
	mkCfg := func(mode string) string {
		return fmt.Sprintf(`trunk: v4
merge_mode: %s
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  app:
    path: pkg/app
    test_cmd: "sh -c 'true'"
    docs:
      - docs/system/app.md
`, mode)
	}

	// Single shared repo+bare fixture exercises both PR mode (with pre-advanced origin & remote-only tag recovery)
	// and local mode (with local publish -> merge -> close-out recovery).
	baseDir, repo, bare := initDeliveryRepoWithBare(t, mkCfg("pr"))
	writeFileDel(t, repo, "pkg/app/app.go", "package app\nfunc V() int { return 1 }\n")
	writeFileDel(t, repo, "docs/system/app.md", "# app\n\n[app.go](../../pkg/app/app.go)\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "feat(app): initial")
	runGitDel(t, repo, "remote", "add", "origin", bare)
	runGitDel(t, repo, "push", "-u", "origin", "v4")

	startRel := func(ver string) string {
		t.Helper()
		c, o, e := runInProc(repo, "start", "release", ver)
		if c != 0 || e != "" {
			t.Fatalf("start release %s failed: %d %q %q", ver, c, o, e)
		}
		var envOut struct {
			Data struct {
				WorktreePath string `json:"worktree_path"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(o), &envOut); err != nil {
			t.Fatal(err)
		}
		return envOut.Data.WorktreePath
	}

	// 1) PR mode: cache-wiped unpublished release/v1.0.0 with pre-advanced bare origin/v4.
	prRelWT := startRel("1.0.0")
	commonDir := runGitDel(t, prRelWT, "rev-parse", "--git-common-dir")
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(prRelWT, commonDir)
	}
	_ = os.RemoveAll(filepath.Join(commonDir, "mdf", "deliveries"))

	other := filepath.Join(t.TempDir(), "other")
	runGitDel(t, filepath.Dir(other), "clone", bare, other)
	writeFileDel(t, other, "adv.txt", "adv\n")
	runGitDel(t, other, "add", ".")
	runGitDel(t, other, "commit", "-m", "chore: advance origin/v4")
	runGitDel(t, other, "push", "origin", "v4")

	prReg := NewRegistry()
	prDeps := prWatchDeps{Client: &fakePRClientDelivery{}}
	prReg.Register(newPRCommand(prDeps))
	prReg.Register(newMergeCommand(prDeps))
	prReg.Register(newCloseOutCommand(prDeps))

	snapPR := testutil.SnapshotDir(t, baseDir)
	for _, tc := range []struct {
		dir  string
		args []string
	}{
		{prRelWT, []string{"pr", "--dry-run"}},
		{prRelWT, []string{"pr", "--no-watch"}},
		{prRelWT, []string{"merge", "--dry-run"}},
		{prRelWT, []string{"merge"}},
		{repo, []string{"close-out", "--branch", "release/v1.0.0", "--dry-run"}},
		{repo, []string{"close-out", "--branch", "release/v1.0.0"}},
	} {
		var outBuf, errBuf bytes.Buffer
		rc := executeWithRegistryAt(prReg, tc.dir, tc.args, &outBuf, &errBuf)
		testutil.AssertExitErrCode(t, rc, outBuf.String(), errBuf.String(), 1, errcode.ErrDeliveryBlocked)
		testutil.AssertRepoUnchanged(t, baseDir, snapPR)
	}
	if _, statErr := os.Stat(prRelWT); statErr != nil {
		t.Fatalf("unpublished release worktree was deleted: %v", statErr)
	}
	// `deliver --until consolidate` stops at consolidate without fetch or landing.merged=true.
	c, o, e := runInProc(prRelWT, "deliver", "--until", "consolidate")
	if c != 0 || e != "" || !strings.Contains(o, `"status": "stopped_until"`) || !strings.Contains(o, `"next_stage": "consolidate"`) || strings.Contains(o, `"merged": true`) {
		t.Fatalf("deliver --until consolidate unexpected: code=%d err=%q out=%s", c, e, o)
	}
	testutil.AssertRepoUnchanged(t, baseDir, snapPR)

	// PR recovery: once remote annotated tag v1.0.0 is published & merged into origin/v4,
	// deleting BOTH local delivery cache AND local tag still closes out via remote tag truth.
	c, o, e = runInProc(prRelWT, "consolidate", "--date", "2026-12-28")
	if c != 0 || e != "" {
		t.Fatalf("pr consolidate failed: %d %q %q", c, o, e)
	}
	runGitDel(t, prRelWT, "add", ".")
	runGitDel(t, prRelWT, "commit", "-m", "chore(release): consolidate v1.0.0")
	rPR := runGitDel(t, prRelWT, "rev-parse", "HEAD")
	runGitDel(t, prRelWT, "tag", "-a", "v1.0.0", "-m", "Release v1.0.0", rPR)
	runGitDel(t, prRelWT, "push", "origin", "release/v1.0.0", "refs/tags/v1.0.0")
	runGitDel(t, other, "fetch", "origin")
	runGitDel(t, other, "merge", "--no-ff", "-m", "merge release/v1.0.0", "origin/release/v1.0.0")
	runGitDel(t, other, "push", "origin", "v4")
	_ = os.RemoveAll(filepath.Join(commonDir, "mdf", "deliveries"))
	runGitDel(t, repo, "tag", "-d", "v1.0.0")

	var outCO, errCO bytes.Buffer
	rcCO := executeWithRegistryAt(prReg, repo, []string{"close-out", "--branch", "release/v1.0.0"}, &outCO, &errCO)
	if rcCO != 0 || errCO.Len() != 0 || !strings.Contains(outCO.String(), `"worktree_removed": true`) || !strings.Contains(outCO.String(), `"local_branch_removed": true`) {
		t.Fatalf("pr recovery close-out with remote-only tag failed: rc=%d err=%q out=%s", rcCO, errCO.String(), outCO.String())
	}

	// 2) Local mode on the same repo: pull v1.0.0 into local v4, switch to local mode, add v1.1.0 change.
	runGitDel(t, repo, "fetch", "origin", "v4", "refs/tags/v1.0.0:refs/tags/v1.0.0")
	runGitDel(t, repo, "merge", "--ff-only", "FETCH_HEAD")
	writeFileDel(t, repo, ".mdf/config.yaml", mkCfg("local"))
	writeFileDel(t, repo, "pkg/app/app.go", "package app\nfunc V() int { return 2 }\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "feat(app): v1.1.0 change in local mode")

	localRelWT := startRel("1.1.0")
	_ = os.RemoveAll(filepath.Join(commonDir, "mdf", "deliveries"))

	snapLocal := testutil.SnapshotDir(t, baseDir)
	for _, tc := range []struct {
		dir  string
		args []string
	}{
		{localRelWT, []string{"merge", "--dry-run"}},
		{localRelWT, []string{"merge"}},
		{repo, []string{"close-out", "--branch", "release/v1.1.0"}},
	} {
		c, o, e = runInProc(tc.dir, tc.args...)
		testutil.AssertExitErrCode(t, c, o, e, 1, errcode.ErrDeliveryBlocked)
		testutil.AssertRepoUnchanged(t, baseDir, snapLocal)
	}

	// Local recovery: consolidate -> verify --full -> publish -> merge -> close-out succeeds.
	c, o, e = runInProc(localRelWT, "consolidate", "--date", "2026-12-28")
	if c != 0 || e != "" {
		t.Fatalf("local consolidate failed: %d %q %q", c, o, e)
	}
	runGitDel(t, localRelWT, "add", ".")
	runGitDel(t, localRelWT, "commit", "-m", "chore(release): consolidate v1.1.0")
	c, o, e = runInProc(localRelWT, "verify", "--full", "--candidate", "head")
	if c != 0 || e != "" {
		t.Fatalf("local verify --full failed: %d %q %q", c, o, e)
	}
	c, o, e = runInProc(localRelWT, "publish")
	if c != 0 || e != "" {
		t.Fatalf("local publish failed: %d %q %q", c, o, e)
	}
	c, o, e = runInProc(localRelWT, "merge")
	if c != 0 || e != "" || !strings.Contains(o, `"status": "merged"`) {
		t.Fatalf("local merge failed: %d %q %q", c, o, e)
	}
	c, o, e = runInProc(repo, "close-out", "--branch", "release/v1.1.0")
	if c != 0 || e != "" || !strings.Contains(o, `"worktree_removed": true`) {
		t.Fatalf("local close-out failed: %d %q %q", c, o, e)
	}
}

func glTestResp(status int, body string) (forge.ExecResult, error) {
	return forge.ExecResult{
		ExitCode: 0,
		Stdout:   []byte(fmt.Sprintf("HTTP/1.1 %d Status\r\nX-Next-Page: \r\n\r\n%s", status, body)),
	}, nil
}

func glMatchesPipelinesSHA(ep, projectSlug, wantSHA string) bool {
	prefix := "projects/" + strings.ReplaceAll(projectSlug, "/", "%2F") + "/pipelines?"
	return strings.HasPrefix(ep, prefix) && strings.Contains(ep, "sha="+wantSHA)
}

func setupGitLabReleaseRepo(t *testing.T, withRootCI bool) (repo, rSHA string) {
	t.Helper()
	_, repo, bare := initDeliveryRepoWithBare(t, "trunk: v4\nmerge_mode: pr\nmodules:\n  app:\n    path: pkg/app\n    test_cmd: \"sh -c 'true'\"\n    docs: none\n")
	if withRootCI {
		writeFileDel(t, repo, ".gitlab-ci.yml", "stages: [test]\n")
	}
	writeFileDel(t, repo, "pkg/app/a.go", "package app\n")
	writeFileDel(t, repo, "CHANGELOG.md", "# Changelog\n\n## [v1.0.0] - 2026-12-28\n\n### Added\n\n- Initial GitLab release\n")
	runGitDel(t, repo, "add", "-A")
	runGitDel(t, repo, "commit", "-m", "feat: gitlab base")
	runGitDel(t, repo, "remote", "add", "origin", bare)
	runGitDel(t, repo, "push", "-u", "origin", "v4")

	runGitDel(t, repo, "checkout", "-b", "release/v1.0.0")
	writeFileDel(t, repo, "changes/1.0.0/note.md", "---\ncategory: Added\n---\n\n- Release\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "chore(release): v1.0.0")
	rSHA = runGitDel(t, repo, "rev-parse", "HEAD")

	c, o, e := runInProc(repo, "verify", "--full", "--candidate", "head")
	if c != 0 || e != "" {
		t.Fatalf("verify --full failed: code=%d out=%q err=%q", c, o, e)
	}
	return repo, rSHA
}

func assertNoTagsLocalAndBare(t *testing.T, repo, tagPattern, stage string) {
	t.Helper()
	args := []string{"tag", "-l"}
	remArgs := []string{"ls-remote", "--tags", "origin"}
	if tagPattern != "" {
		args = append(args, tagPattern)
		remArgs = append(remArgs, "refs/tags/"+tagPattern, "refs/tags/"+tagPattern+"^{}")
	}
	if localTags := runGitDel(t, repo, args...); localTags != "" {
		t.Fatalf("%s: expected zero local tags, got %q", stage, localTags)
	}
	if remoteTags := runGitDel(t, repo, remArgs...); remoteTags != "" {
		t.Fatalf("%s: expected zero remote tags, got %q", stage, remoteTags)
	}
}

func assertAnnotatedTagLocalAndBare(t *testing.T, repo, tagName, wantSHA string) {
	t.Helper()
	if gotCommit := runGitDel(t, repo, "rev-list", "-n", "1", tagName); gotCommit != wantSHA {
		t.Fatalf("local tag %s points to %s, want %s", tagName, gotCommit, wantSHA)
	}
	if remOut := runGitDel(t, repo, "ls-remote", "--tags", "origin", "refs/tags/"+tagName+"^{}"); !strings.HasPrefix(remOut, wantSHA+"\t") {
		t.Fatalf("remote tag %s^{} = %q, want %s", tagName, remOut, wantSHA)
	}
}

func newGLSeqRunner(t *testing.T, slug, sha string, pipeID int64, polls *int) forge.ExecRunner {
	t.Helper()
	return glabFuncExecRunner(func(name string, args ...string) (forge.ExecResult, error) {
		if name != "glab" {
			t.Fatalf("expected glab, got %q", name)
		}
		if glMatchesPipelinesSHA(args[len(args)-1], slug, sha) {
			*polls++
			switch *polls {
			case 1:
				return glTestResp(200, `[]`)
			case 2:
				return glTestResp(200, fmt.Sprintf(`[{"id":%d,"project_id":1,"sha":%q,"ref":"release/v1.0.0","status":"running","source":"push"}]`, pipeID, sha))
			default:
				return glTestResp(200, fmt.Sprintf(`[{"id":%d,"project_id":1,"sha":%q,"ref":"release/v1.0.0","status":"failed","source":"push"}]`, pipeID, sha))
			}
		}
		return glTestResp(200, `[]`)
	})
}

func newGLRetryRunner(slug, sha string, failID, okID int64) forge.ExecRunner {
	statusPrefix := "projects/" + strings.ReplaceAll(slug, "/", "%2F") + "/repository/commits/" + sha + "/statuses"
	return glabFuncExecRunner(func(_ string, args ...string) (forge.ExecResult, error) {
		ep := args[len(args)-1]
		if glMatchesPipelinesSHA(ep, slug, sha) {
			return glTestResp(200, fmt.Sprintf(`[
				{"id":%d,"project_id":1,"sha":%q,"ref":"release/v1.0.0","status":"failed","source":"push"},
				{"id":%d,"project_id":1,"sha":%q,"ref":"release/v1.0.0","status":"success","source":"push"}
			]`, failID, sha, okID, sha))
		}
		if strings.Contains(ep, statusPrefix) {
			return glTestResp(200, fmt.Sprintf(`[
				{"id":1,"name":"old-job","status":"failed","sha":%q,"pipeline_id":%d},
				{"id":2,"name":"build","status":"success","sha":%q,"pipeline_id":%d}
			]`, sha, failID, sha, okID))
		}
		return glTestResp(200, `[]`)
	})
}

func TestReleaseE2E_GitLabPublishEmptyFailRetryAndSupport(t *testing.T) {
	t.Parallel()
	const slug = "org/repo"

	repo, rSHA := setupGitLabReleaseRepo(t, true)
	runPublish := func(targetRepo string, runner forge.ExecRunner, args ...string) (int, string, string) {
		reg := NewRegistry()
		reg.Register(newPublishCommand(publishDeps{
			Runner: runner,
			Git:    gitprobe.ExecGitRunner{},
			Clock:  &cliFakeClock{now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)},
		}))
		var so, se bytes.Buffer
		cmd, _ := reg.Lookup("publish")
		err := cmd.Run(&Context{WorkDir: targetRepo, Stdout: &so, Stderr: &se, Registry: reg}, args)
		if err != nil {
			return writeError(&se, err), so.String(), se.String()
		}
		return 0, so.String(), se.String()
	}

	// 1) First poll empty -> timeout (no --require-checks flag!) -> ERR_DELIVERY_BLOCKED, zero tags on local & bare remote.
	emptyPolls := 0
	emptyRunner := glabFuncExecRunner(func(name string, args ...string) (forge.ExecResult, error) {
		if name != "glab" {
			t.Fatalf("expected glab, got %q", name)
		}
		if glMatchesPipelinesSHA(args[len(args)-1], slug, rSHA) {
			emptyPolls++
		}
		return glTestResp(200, `[]`)
	})
	c, o, e := runPublish(repo, emptyRunner, "--repo", "gitlab.com/"+slug, "--interval", "1s", "--timeout", "3s")
	testutil.AssertExitErrCode(t, c, o, e, 1, errcode.ErrDeliveryBlocked)
	if emptyPolls < 2 {
		t.Fatalf("expected publish to keep polling empty pipeline results until timeout, polls=%d", emptyPolls)
	}
	assertNoTagsLocalAndBare(t, repo, "", "empty-timeout")

	// 2) Same commit R: empty -> running -> failed -> ERR_DELIVERY_BLOCKED, zero tags on local & bare remote.
	seqPoll := 0
	c, o, e = runPublish(repo, newGLSeqRunner(t, slug, rSHA, 100, &seqPoll), "--repo", "gitlab.com/"+slug, "--interval", "1s", "--timeout", "1m")
	testutil.AssertExitErrCode(t, c, o, e, 1, errcode.ErrDeliveryBlocked)
	if seqPoll != 3 {
		t.Fatalf("expected 3 polls (empty -> running -> failed), got %d", seqPoll)
	}
	assertNoTagsLocalAndBare(t, repo, "", "empty-running-failed")

	// 3) Recovery: same commit R retried [#100 failed, #101 success] + stale pipeline_id:100 status -> published & pushed tag v1.0.0^{commit} == R.
	retryRunner := newGLRetryRunner(slug, rSHA, 100, 101)
	c, o, e = runPublish(repo, retryRunner, "--repo", "gitlab.com/"+slug, "--interval", "1s", "--timeout", "1m")
	if c != 0 || e != "" || !strings.Contains(o, `"status": "published"`) || !strings.Contains(o, `"ci_status": "passed"`) || !strings.Contains(o, `"tag_pushed": true`) {
		t.Fatalf("gitlab publish recovery failed: code=%d out=%q err=%q", c, o, e)
	}
	assertAnnotatedTagLocalAndBare(t, repo, "v1.0.0", rSHA)

	// Idempotent re-run returns already_published.
	c, o, e = runPublish(repo, retryRunner, "--repo", "gitlab.com/"+slug)
	if c != 0 || e != "" || !strings.Contains(o, `"status": "already_published"`) {
		t.Fatalf("idempotent gitlab publish failed: code=%d out=%q err=%q", c, o, e)
	}

	// 4) Maintenance line publish --target support/1.0 --repo gitlab.com/org/repo: fail (zero local+bare tags) -> retry success.
	runGitDel(t, repo, "checkout", "-b", "support/1.0", rSHA)
	writeFileDel(t, repo, "CHANGELOG.md", "# Changelog\n\n## [v1.0.1] - 2026-12-28\n\n### Fixed\n\n- Patch fix\n\n## [v1.0.0] - 2026-12-28\n\n### Added\n\n- Initial GitLab release\n")
	runGitDel(t, repo, "add", "CHANGELOG.md")
	runGitDel(t, repo, "commit", "-m", "fix: patch 1.0.1")
	mSHA := runGitDel(t, repo, "rev-parse", "HEAD")
	c, o, e = runInProc(repo, "verify", "--full", "--candidate", "head")
	if c != 0 || e != "" {
		t.Fatalf("support verify --full failed: code=%d out=%q err=%q", c, o, e)
	}
	supStatus := "failed"
	supRunner := glabFuncExecRunner(func(_ string, args ...string) (forge.ExecResult, error) {
		if glMatchesPipelinesSHA(args[len(args)-1], slug, mSHA) {
			return glTestResp(200, fmt.Sprintf(`[{"id":200,"project_id":1,"sha":%q,"ref":"support/1.0","status":%q,"source":"push"}]`, mSHA, supStatus))
		}
		return glTestResp(200, `[]`)
	})
	c, o, e = runPublish(repo, supRunner, "1.0.1", "--target", "support/1.0", "--repo", "gitlab.com/"+slug)
	testutil.AssertExitErrCode(t, c, o, e, 1, errcode.ErrDeliveryBlocked)
	assertNoTagsLocalAndBare(t, repo, "v1.0.1", "support-failed")

	supStatus = "success"
	c, o, e = runPublish(repo, supRunner, "1.0.1", "--target", "support/1.0", "--repo", "gitlab.com/"+slug)
	if c != 0 || e != "" || !strings.Contains(o, `"status": "published"`) || !strings.Contains(o, `"ci_status": "passed"`) {
		t.Fatalf("support publish recovery failed: code=%d out=%q err=%q", c, o, e)
	}
	assertAnnotatedTagLocalAndBare(t, repo, "v1.0.1", mSHA)

	// 5) GitLab repo WITHOUT root .gitlab-ci.yml and without --require-checks:
	//    failed external pipeline blocks with zero tags; empty checks pass on poll 1 without timeout wait.
	noRootRepo, noRootSHA := setupGitLabReleaseRepo(t, false)
	extPolls := 0
	extFail := true
	extRunner := glabFuncExecRunner(func(_ string, args ...string) (forge.ExecResult, error) {
		if glMatchesPipelinesSHA(args[len(args)-1], slug, noRootSHA) {
			extPolls++
			if extFail {
				return glTestResp(200, fmt.Sprintf(`[{"id":400,"project_id":1,"sha":%q,"ref":"release/v1.0.0","status":"failed","source":"external"}]`, noRootSHA))
			}
		}
		return glTestResp(200, `[]`)
	})
	c, o, e = runPublish(noRootRepo, extRunner, "--repo", "gitlab.com/"+slug, "--interval", "1s", "--timeout", "1m")
	testutil.AssertExitErrCode(t, c, o, e, 1, errcode.ErrDeliveryBlocked)
	assertNoTagsLocalAndBare(t, noRootRepo, "", "no-root-external-failed")

	extPolls, extFail = 0, false
	c, o, e = runPublish(noRootRepo, extRunner, "--repo", "gitlab.com/"+slug, "--interval", "1s", "--timeout", "1m")
	if c != 0 || e != "" || extPolls != 1 || !strings.Contains(o, `"status": "published"`) {
		t.Fatalf("no-root empty checks should pass on poll 1: code=%d polls=%d out=%q err=%q", c, extPolls, o, e)
	}
	assertAnnotatedTagLocalAndBare(t, noRootRepo, "v1.0.0", noRootSHA)

	// 6) GitHub repo with ONLY .gitlab-ci.yml keeps skipped_no_workflows (zero glab/gh calls).
	ghRepo, _ := setupGitLabReleaseRepo(t, true)
	c, o, e = runPublish(ghRepo, glabFuncExecRunner(func(name string, _ ...string) (forge.ExecResult, error) {
		t.Fatalf("github publish with only .gitlab-ci.yml must not call %s", name)
		return forge.ExecResult{}, nil
	}), "--repo", "github.com/"+slug)
	if c != 0 || e != "" || !strings.Contains(o, `"ci_status": "skipped_no_workflows"`) {
		t.Fatalf("expected skipped_no_workflows on github repo with only .gitlab-ci.yml, got code=%d out=%q err=%q", c, o, e)
	}
}

func TestReleaseE2E_FromCommitOrderingAndBreakingWarnings(t *testing.T) {
	t.Parallel()
	cfg := `trunk: v4
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  app:
    path: pkg/app
    test_cmd: "sh -c 'true'"
    docs:
      - docs/system/app.md
`
	_, repo, bare := initDeliveryRepoWithBare(t, cfg)
	writeFileDel(t, repo, "pkg/app/app.go", "package app\nfunc Ver() int { return 1 }\n")
	writeFileDel(t, repo, "docs/system/app.md", "# app\n\nTracks [app.go](../../pkg/app/app.go).\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "feat(app): base")
	bCommit := runGitDel(t, repo, "rev-parse", "HEAD")

	writeFileDel(t, repo, "pkg/app/app.go", "package app\nfunc Ver() int { return 2 }\n")
	runGitDel(t, repo, "add", "pkg/app/app.go")
	runGitDel(t, repo, "commit", "-m", "feat(app): c")
	cCommit := runGitDel(t, repo, "rev-parse", "HEAD")

	writeFileDel(t, repo, "pkg/app/app.go", "package app\nfunc Ver() int { return 3 }\n")
	runGitDel(t, repo, "add", "pkg/app/app.go")
	runGitDel(t, repo, "commit", "-m", "feat(app): v1.1.0")
	dCommit := runGitDel(t, repo, "rev-parse", "HEAD")
	runGitDel(t, repo, "tag", "-a", "v1.1.0", "-m", "Release v1.1.0", dCommit)

	writeFileDel(t, repo, "pkg/app/app.go", "package app\nfunc Ver() int { return 4 }\n")
	runGitDel(t, repo, "add", "pkg/app/app.go")
	runGitDel(t, repo, "commit", "-m", "feat(app): change response shape\n\nBREAKING CHANGE: drop legacy field")
	eCommit := runGitDel(t, repo, "rev-parse", "HEAD")
	runGitDel(t, repo, "remote", "add", "origin", bare)
	runGitDel(t, repo, "push", "-u", "origin", "v4", "refs/tags/v1.1.0")

	// 1) #103: start release with --from-commit rejects older/equal version and regressed cutpoint with zero repo writes.
	snap := testutil.SnapshotDir(t, repo)
	for _, args := range [][]string{
		{"start", "release", "1.0.9", "--from-commit", "v1.1.0"},
		{"start", "release", "1.1.0", "--from-commit", "v1.1.0"},
		{"start", "release", "1.3.0", "--from", cCommit, "--from-commit", bCommit},
	} {
		code, out, errS := runInProc(repo, args...)
		testutil.AssertExitErrCode(t, code, out, errS, 1, release.ErrReleaseInvalid)
		if !strings.Contains(errS, "v1.1.0") {
			t.Fatalf("args %v stderr %q missing conflicting tag v1.1.0", args, errS)
		}
		testutil.AssertRepoUnchanged(t, repo, snap)
	}

	// 2) #103: consolidate --release --version 1.0.9 --from-commit v1.1.0 rejects before writing.
	runGitDel(t, repo, "checkout", "-b", "chore/manual-rel")
	snapMan := testutil.SnapshotDir(t, repo)
	code, out, errS := runInProc(repo, "consolidate", "--release", "--version", "1.0.9", "--from-commit", "v1.1.0")
	testutil.AssertExitErrCode(t, code, out, errS, 1, release.ErrReleaseInvalid)
	testutil.AssertRepoUnchanged(t, repo, snapMan)

	// Recovery on same repo: consolidate --release --version 1.1.1 --from-commit v1.1.0 exits 0 with version_advice & warnings.
	code, out, errS = runInProc(repo, "consolidate", "--release", "--version", "1.1.1", "--from-commit", "v1.1.0", "--date", "2026-12-28", "--dry-run")
	if code != 0 || errS != "" {
		t.Fatalf("consolidate recovery failed: code=%d out=%q err=%q", code, out, errS)
	}
	var consEnv struct {
		OK       bool     `json:"ok"`
		Warnings []string `json:"warnings"`
		Data     struct {
			VersionAdvice *release.VersionAdvice `json:"version_advice"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &consEnv); err != nil {
		t.Fatalf("unmarshal consolidate: %v\n%s", err, out)
	}
	if !consEnv.OK || consEnv.Data.VersionAdvice == nil || consEnv.Data.VersionAdvice.MinimumBump != "major" || consEnv.Data.VersionAdvice.Sufficient || len(consEnv.Warnings) == 0 {
		t.Fatalf("expected non-blocking major advice warning, got %+v", consEnv)
	}

	// 3) Paired recovery with start release 1.2.0 --from E --from-commit v1.1.0, then deliver --once surfaces warning at StageConsolidate.
	runGitDel(t, repo, "checkout", "v4")
	code, out, errS = runInProc(repo, "start", "release", "1.2.0", "--from", eCommit, "--from-commit", "v1.1.0")
	if code != 0 || errS != "" {
		t.Fatalf("start release 1.2.0 recovery failed: code=%d out=%q err=%q", code, out, errS)
	}
	var startOut struct {
		Data struct {
			WorktreePath string `json:"worktree_path"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &startOut)
	relWT := startOut.Data.WorktreePath

	// Run deliver --once: advances StageConsolidate and emits version_advice warning in envelope warnings.
	code, out, errS = runInProc(relWT, "deliver", "--once")
	if code != 0 || errS != "" {
		t.Fatalf("deliver --once at StageConsolidate failed: code=%d out=%q err=%q", code, out, errS)
	}
	var delEnv struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(out), &delEnv); err != nil {
		t.Fatalf("unmarshal deliver: %v\n%s", err, out)
	}
	joined := strings.Join(delEnv.Warnings, "\n")
	if !strings.Contains(joined, "major") || !strings.Contains(joined, "commit_footer") {
		t.Fatalf("expected deliver warnings to surface breaking advice, got %v", delEnv.Warnings)
	}

	// Major release 2.0.0 dry-run clears warning.
	code, out, errS = runInProc(repo, "consolidate", "--release", "--version", "2.0.0", "--from-commit", "v1.1.0", "--date", "2026-12-28", "--dry-run")
	if code != 0 || errS != "" {
		t.Fatalf("consolidate 2.0.0 dry-run failed: code=%d out=%q err=%q", code, out, errS)
	}
	var majEnv struct {
		Warnings []string `json:"warnings"`
		Data     struct {
			VersionAdvice *release.VersionAdvice `json:"version_advice"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &majEnv); err != nil {
		t.Fatal(err)
	}
	if majEnv.Data.VersionAdvice == nil || !majEnv.Data.VersionAdvice.Sufficient || len(majEnv.Warnings) != 0 {
		t.Fatalf("expected no warning for 2.0.0 major bump, got %+v", majEnv)
	}
}
