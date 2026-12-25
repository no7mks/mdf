package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/testutil"
	"github.com/no7mks/mdf/internal/worktree"
)

func expectedBranchKey(branch string) string {
	sum := sha256.Sum256([]byte(branch))
	return "-b-" + hex.EncodeToString(sum[:])
}

func expectedDetachedKey(oid string) string {
	return "-d-" + strings.ToLower(oid)
}

func expectedUnicodeSlug(branch string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(branch)))
	return "br-" + hex.EncodeToString(sum[:])[:12]
}

// TestB1_01_StateKeyDecouplingAndToDisambiguation covers T-B1-01:
// - disjoint fixed-length state keys (-b-<64hex> / -d-<oid>) leaving legacy K.json & K/cr-snapshot untouched
// - feat/a vs feat-a independent state & cr-snapshot, ~240B ASCII branch, Unicode branch (br-<12hex>), detached HEAD
// - alive-branch slug slot collision protection after worktree removal
// - mdf to exact-local-branch-first disambiguation
func TestB1_01_StateKeyDecouplingAndToDisambiguation(t *testing.T) {
	bin := getSharedDeliveryBin(t)
	userDir := t.TempDir()
	env := []string{"MDF_CONFIG_HOME=" + userDir}

	cfg := `trunk: v4
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs:
      - docs/system/a.md
`
	wsRoot, repo, _ := initDeliveryRepoWithBare(t, cfg)
	writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc A() int { return 1 }\n")
	writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "base")

	rInfo, err := gitprobe.DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}

	// Pre-seed legacy K.json ("feat-a.json") and K/cr-snapshot/sentinel.
	legacyJSONPath := filepath.Join(rInfo.CommonDir, "mdf", "deliveries", "feat-a.json")
	legacySnapPath := filepath.Join(rInfo.CommonDir, "mdf", "deliveries", "feat-a", "cr-snapshot", "legacy-oid")
	legacyJSONBytes := []byte("{\"route\":{\"skips\":{\"verify\":{\"reason\":\"legacy\"}}},\"review\":{\"findings\":[{\"id\":\"OLD\"}]}}\n")
	legacySnapBytes := []byte("LEGACY-SNAPSHOT-BYTES\n")
	if err := os.MkdirAll(filepath.Dir(legacySnapPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyJSONPath, legacyJSONBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacySnapPath, legacySnapBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Exercise both feat/a and feat-a independently.
	for idx, br := range []string{"feat/a", "feat-a"} {
		runGitDel(t, repo, "checkout", "-b", br, "v4")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc A() int { return "+string(rune('2'+idx))+" }\n")

		// Dirty W: mdf cr writes cr-snapshot under -b-<64hex>.
		rc, out, errS := runCLIWithEnv(t, bin, repo, env, "cr")
		if rc != 0 || errS != "" {
			t.Fatalf("cr on dirty %s failed: rc=%d out=%q err=%q", br, rc, out, errS)
		}
		var crEnv struct {
			Data struct {
				CodeDigest string `json:"code_digest"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(out), &crEnv); err != nil || crEnv.Data.CodeDigest == "" {
			t.Fatalf("parse cr on %s: %v out=%q", br, err, out)
		}

		// Commit two commits so squash also exercises state lookup.
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "feat: step 1 "+br)
		writeFileDel(t, repo, "pkg/a/extra.go", "package a\nfunc Extra() int { return 1 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "feat: step 2 "+br)

		rc, out, errS = runCLIWithEnv(t, bin, repo, env, "verify")
		if rc != 0 || errS != "" {
			t.Fatalf("verify on %s failed: rc=%d out=%q err=%q", br, rc, out, errS)
		}
		rc, out, errS = runCLIWithEnv(t, bin, repo, env, "cr")
		if rc != 0 || errS != "" {
			t.Fatalf("cr clean on %s failed: rc=%d out=%q err=%q", br, rc, out, errS)
		}
		if err := json.Unmarshal([]byte(out), &crEnv); err != nil || crEnv.Data.CodeDigest == "" {
			t.Fatalf("parse clean cr on %s: %v", br, err)
		}
		recFile := filepath.Join(t.TempDir(), "rec.json")
		recPayload := `{"code_digest":"` + crEnv.Data.CodeDigest + `","findings":[]}`
		if err := os.WriteFile(recFile, []byte(recPayload), 0o644); err != nil {
			t.Fatal(err)
		}
		rc, out, errS = runCLIWithEnv(t, bin, repo, env, "cr", "--record", recFile)
		if rc != 0 || errS != "" {
			t.Fatalf("cr --record on %s failed: rc=%d out=%q err=%q", br, rc, out, errS)
		}
		rc, out, errS = runCLIWithEnv(t, bin, repo, env, "fa", "--record-clean")
		if rc != 0 || errS != "" {
			t.Fatalf("fa --record-clean on %s failed: rc=%d out=%q err=%q", br, rc, out, errS)
		}
		rc, out, errS = runCLIWithEnv(t, bin, repo, env, "squash", "-m", "feat: squashed "+br)
		if rc != 0 || errS != "" {
			t.Fatalf("squash on %s failed: rc=%d out=%q err=%q", br, rc, out, errS)
		}

		wantKey := expectedBranchKey(br)
		wantJSON := filepath.Join(rInfo.CommonDir, "mdf", "deliveries", wantKey+".json")
		if _, err := os.Stat(wantJSON); err != nil {
			t.Fatalf("expected new state file %s for %s: %v", wantJSON, br, err)
		}
		wantSnapDir := filepath.Join(rInfo.CommonDir, "mdf", "deliveries", wantKey, "cr-snapshot")
		if entries, err := os.ReadDir(wantSnapDir); err != nil || len(entries) == 0 {
			t.Fatalf("expected cr-snapshot dir %s for %s to have snapshots, err=%v count=%d", wantSnapDir, br, err, len(entries))
		}
	}

	// Legacy files MUST remain byte-for-byte untouched!
	gotLegacyJSON, err := os.ReadFile(legacyJSONPath)
	if err != nil || !bytes.Equal(gotLegacyJSON, legacyJSONBytes) {
		t.Fatalf("legacy feat-a.json was mutated! got=%q", gotLegacyJSON)
	}
	gotLegacySnap, err := os.ReadFile(legacySnapPath)
	if err != nil || !bytes.Equal(gotLegacySnap, legacySnapBytes) {
		t.Fatalf("legacy cr-snapshot was mutated! got=%q", gotLegacySnap)
	}

	// ~240-byte ASCII long branch.
	runGitDel(t, repo, "checkout", "v4")
	longBranch := "feat/" + strings.Repeat("a1b2c3d4", 29) // 5 + 232 = 237 bytes
	runGitDel(t, repo, "checkout", "-b", longBranch, "v4")
	writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc A() int { return 99 }\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "feat: long branch")
	rc, out, errS := runCLIWithEnv(t, bin, repo, env, "verify")
	if rc != 0 || errS != "" {
		t.Fatalf("verify on 237-byte branch failed: rc=%d out=%q err=%q", rc, out, errS)
	}
	if _, err := os.Stat(filepath.Join(rInfo.CommonDir, "mdf", "deliveries", expectedBranchKey(longBranch)+".json")); err != nil {
		t.Fatalf("expected state file for long branch: %v", err)
	}

	// Unicode branch via mdf start 修复/登录 -> br-<12hex> dir + -b-<64hex>.json!
	runGitDel(t, repo, "checkout", "v4")
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "start", "修复/登录")
	if rc != 0 || errS != "" {
		t.Fatalf("mdf start 修复/登录 failed: rc=%d out=%q err=%q", rc, out, errS)
	}
	var uniStart struct {
		Data struct {
			Slug         string `json:"slug"`
			WorktreePath string `json:"worktree_path"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &uniStart); err != nil {
		t.Fatalf("parse unicode start: %v", err)
	}
	wantUniSlug := expectedUnicodeSlug("修复/登录")
	if uniStart.Data.Slug != wantUniSlug || filepath.Base(uniStart.Data.WorktreePath) != wantUniSlug {
		t.Fatalf("unicode slug mismatch: got slug=%q base=%q want=%q", uniStart.Data.Slug, filepath.Base(uniStart.Data.WorktreePath), wantUniSlug)
	}
	if _, err := os.Stat(filepath.Join(rInfo.CommonDir, "mdf", "deliveries", expectedBranchKey("修复/登录")+".json")); err != nil {
		t.Fatalf("expected -b-<64hex>.json for Unicode branch: %v", err)
	}

	// Detached HEAD -> -d-<oid>.json.
	runGitDel(t, repo, "checkout", "--detach", longBranch)
	detOID := runGitDel(t, repo, "rev-parse", "HEAD")
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "verify")
	if rc != 0 || errS != "" {
		t.Fatalf("verify on detached HEAD failed: rc=%d out=%q err=%q", rc, out, errS)
	}
	if _, err := os.Stat(filepath.Join(rInfo.CommonDir, "mdf", "deliveries", expectedDetachedKey(detOID)+".json")); err != nil {
		t.Fatalf("expected detached -d-<oid>.json: %v", err)
	}

	// Alive-branch slug slot collision after worktree removal.
	runGitDel(t, repo, "checkout", "v4")
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "start", "feat/a-b")
	if rc != 0 || errS != "" {
		t.Fatalf("start feat/a-b failed: %d %q %q", rc, out, errS)
	}
	var abStart struct {
		Data struct {
			WorktreePath string `json:"worktree_path"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &abStart)
	runGitDel(t, repo, "worktree", "remove", abStart.Data.WorktreePath)
	beforeColl := testutil.SnapshotDir(t, wsRoot)
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "start", "feat-a/b")
	testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrWorktreeConflict)
	testutil.AssertRepoUnchanged(t, wsRoot, beforeColl)

	// mdf to exact-local-branch-first disambiguation: feat/a checked out in worktree, local branch feat-a exists.
	runGitDel(t, repo, "branch", "-D", "feat/a", "feat-a")
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "start", "feat/a")
	if rc != 0 || errS != "" {
		t.Fatalf("start feat/a failed: %d %q %q", rc, out, errS)
	}
	runGitDel(t, repo, "branch", "feat-a", "v4")
	beforeTo := testutil.SnapshotDir(t, wsRoot)
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "to", "feat-a")
	testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrWorktreeConflict)
	testutil.AssertRepoUnchanged(t, wsRoot, beforeTo)
}

// TestB1_02_TargetResolutionSameSourceAndBareCloseOut covers T-B1-02.
func TestB1_02_TargetResolutionSameSourceAndBareCloseOut(t *testing.T) {
	bin := getSharedDeliveryBin(t)
	userDir := t.TempDir()
	env := []string{"MDF_CONFIG_HOME=" + userDir}

	cfgPR := "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\n"
	wsRoot, repo, bare := initDeliveryRepoWithBare(t, cfgPR)
	writeFileDel(t, repo, "pkg/base.go", "package pkg\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "base")
	runGitDel(t, repo, "tag", "v1.0.2")

	// Diverge v4 and support/1.0 with distinct unique commits.
	runGitDel(t, repo, "checkout", "-b", "support/1.0")
	writeFileDel(t, repo, "pkg/sup_only.go", "package pkg\n// support only\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "feat: support only")
	supTip := runGitDel(t, repo, "rev-parse", "HEAD")

	runGitDel(t, repo, "checkout", "v4")
	writeFileDel(t, repo, "pkg/v4_only.go", "package pkg\n// v4 only\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "feat: v4 only")

	runGitDel(t, repo, "remote", "add", "origin", bare)
	runGitDel(t, repo, "push", "-u", "origin", "v4", "support/1.0")

	// 1) start --from tag without --target -> exit 2 / ERR_INVALID_USAGE zero writes; with --target succeeds.
	beforeTag := testutil.SnapshotDir(t, wsRoot)
	rc, out, errS := runCLIWithEnv(t, bin, repo, env, "start", "fix/p1", "--from", "v1.0.2")
	testutil.AssertExitErrCode(t, rc, out, errS, 2, errcode.ErrInvalidUsage)
	testutil.AssertRepoUnchanged(t, wsRoot, beforeTag)

	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "start", "fix/p1", "--from", "v1.0.2", "--target", "support/1.0")
	if rc != 0 || errS != "" {
		t.Fatalf("start fix/p1 --from v1.0.2 --target support/1.0 failed: %d %q %q", rc, out, errS)
	}

	// 2) start fix/p2 --target support/1.0 (no --from) -> BaseOID == supTip, no v4_only.go!
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "start", "fix/p2", "--target", "support/1.0")
	if rc != 0 || errS != "" {
		t.Fatalf("start fix/p2 --target support/1.0 failed: %d %q %q", rc, out, errS)
	}
	var p2Start struct {
		Data struct {
			BaseOID      string `json:"base_oid"`
			TargetRef    string `json:"target_ref"`
			WorktreePath string `json:"worktree_path"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &p2Start)
	if p2Start.Data.BaseOID != supTip || p2Start.Data.TargetRef != "support/1.0" {
		t.Fatalf("fix/p2 wrong base/target: got base=%s target=%s want base=%s", p2Start.Data.BaseOID, p2Start.Data.TargetRef, supTip)
	}
	if _, err := os.Stat(filepath.Join(p2Start.Data.WorktreePath, "pkg", "v4_only.go")); !os.IsNotExist(err) {
		t.Fatalf("fix/p2 MUST NOT contain v4_only.go from trunk!")
	}

	// 3) Same-source protection: start v4 --target v4, to v4 --target v4, close-out --branch v4 --into v4 -> exit 2 / ERR_INVALID_USAGE; bare close-out on v4 -> N3 ERR_WORKTREE_PROTECTED.
	beforeSame := testutil.SnapshotDir(t, wsRoot)
	for _, argv := range [][]string{
		{"start", "v4", "--target", "v4"},
		{"to", "v4", "--target", "v4"},
		{"close-out", "--branch", "v4", "--into", "v4"},
	} {
		rc, out, errS = runCLIWithEnv(t, bin, repo, env, argv...)
		testutil.AssertExitErrCode(t, rc, out, errS, 2, errcode.ErrInvalidUsage)
		testutil.AssertRepoUnchanged(t, wsRoot, beforeSame)
	}
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "close-out")
	testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrWorktreeProtected)
	testutil.AssertRepoUnchanged(t, wsRoot, beforeSame)

	// Derived same-source: origin/feat/x exists -> start feat/x --from origin/feat/x -> exit 2 / ERR_INVALID_USAGE.
	runGitDel(t, repo, "push", "origin", "v4:refs/heads/feat/x")
	runGitDel(t, repo, "fetch", "origin", "refs/heads/feat/x:refs/remotes/origin/feat/x")
	beforeDerive := testutil.SnapshotDir(t, wsRoot)
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "start", "feat/x", "--from", "origin/feat/x")
	testutil.AssertExitErrCode(t, rc, out, errS, 2, errcode.ErrInvalidUsage)
	testutil.AssertRepoUnchanged(t, wsRoot, beforeDerive)

	// 4) Only refs/remotes/origin/support/1.0 exists (delete local refs/heads/support/1.0):
	// pr mode accepts --target support/1.0; local mode rejects with ERR_TARGET_NOT_FOUND leaving old target intact.
	runGitDel(t, repo, "branch", "-D", "support/1.0")
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "start", "fix/pr-remote-sup", "--target", "support/1.0")
	if rc != 0 || errS != "" {
		t.Fatalf("pr mode start with only origin/support/1.0 failed: %d %q %q", rc, out, errS)
	}
	// Switch repo config to local mode for testing local target check.
	writeFileDel(t, repo, ".mdf/config.yaml", "trunk: v4\nmerge_mode: local\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\n")
	beforeLoc := testutil.SnapshotDir(t, wsRoot)
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "start", "fix/local-sup", "--target", "support/1.0")
	testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrTargetNotFound)
	testutil.AssertRepoUnchanged(t, wsRoot, beforeLoc)

	// Native branch with to --target support/1.0 in local mode fails ERR_TARGET_NOT_FOUND without mutating state.
	runGitDel(t, repo, "checkout", "-b", "feat/native-ret", "v4")
	beforeToLoc := testutil.SnapshotDir(t, wsRoot)
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "to", "--target", "support/1.0")
	testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrTargetNotFound)
	testutil.AssertRepoUnchanged(t, wsRoot, beforeToLoc)

	// Create local refs/heads/support/1.0 -> to --target support/1.0 succeeds and writes ONLY TargetRef (no CreatedByMDF, no private GitDir auth).
	runGitDel(t, repo, "branch", "support/1.0", supTip)
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "to", "--target", "support/1.0")
	if rc != 0 || errS != "" {
		t.Fatalf("to --target support/1.0 recovery failed: %d %q %q", rc, out, errS)
	}
	rInfo, _ := gitprobe.DiscoverRepo(repo)
	meta, hasMeta := readDeliveryMetaForBranch(rInfo.CommonDir, "feat/native-ret")
	if !hasMeta || meta.TargetRef != "support/1.0" || meta.CreatedByMDF || meta.Branch != "" {
		t.Fatalf("to --target must only write TargetRef, got hasMeta=%v meta=%+v", hasMeta, meta)
	}
	if _, err := os.Stat(filepath.Join(rInfo.GitDir, "mdf", "worktree.json")); !os.IsNotExist(err) {
		t.Fatalf("to --target must NEVER create private GitDir worktree.json")
	}

	// 5) Local main + same-name tag refs/tags/missing-br without branch missing-br -> status & check fall into BaseTargetMissing, never falling back to main or tag!
	runGitDel(t, repo, "checkout", "v4")
	runGitDel(t, repo, "branch", "main", "v4")
	runGitDel(t, repo, "tag", "missing-br", supTip)
	writeFileDel(t, repo, ".mdf/config.yaml", "trunk: missing-br\nmerge_mode: local\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  p:\n    path: pkg\n    docs: none\n")
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "status")
	if rc != 0 || errS != "" || !strings.Contains(out, `"base_state": "target_missing"`) || !strings.Contains(out, `"base_oid": ""`) {
		t.Fatalf("status must report target_missing (not fallback to main/tag): rc=%d out=%s err=%q", rc, out, errS)
	}
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "check")
	if rc != 0 || errS != "" || !strings.Contains(out, `not found locally; base tree treated as empty`) {
		t.Fatalf("check must report missing target warning (not fallback to main/tag): rc=%d out=%s err=%q", rc, out, errS)
	}
	// Restore clean config on v4.
	runGitDel(t, repo, "checkout", "--", ".mdf/config.yaml")

	// 5b) Stored meta.TargetRef == branch -> pr, merge, close-out all reject with exit 2 / ERR_INVALID_USAGE (zero writes), recover via to --target v4 / close-out --into v4!
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "start", "feat/self-stored")
	if rc != 0 || errS != "" {
		t.Fatalf("start feat/self-stored failed: %d %q %q", rc, out, errS)
	}
	var selfStart struct {
		Data struct {
			WorktreePath string `json:"worktree_path"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &selfStart)
	selfKey := expectedBranchKey("feat/self-stored")
	selfStorePath := filepath.Join(rInfo.CommonDir, "mdf", "deliveries", selfKey+".json")
	rawSelf, _ := os.ReadFile(selfStorePath)
	mutSelf := strings.Replace(string(rawSelf), `"target_ref": "v4"`, `"target_ref": "feat/self-stored"`, 1)
	if err := os.WriteFile(selfStorePath, []byte(mutSelf), 0o644); err != nil {
		t.Fatal(err)
	}
	beforeSelf := testutil.SnapshotDir(t, wsRoot)
	for _, argv := range [][]string{{"pr", "--dry-run"}, {"merge", "--dry-run"}, {"close-out", "--dry-run"}} {
		rc, out, errS = runCLIWithEnv(t, bin, selfStart.Data.WorktreePath, env, argv...)
		testutil.AssertExitErrCode(t, rc, out, errS, 2, errcode.ErrInvalidUsage)
		testutil.AssertRepoUnchanged(t, wsRoot, beforeSelf)
	}
	// Recover via mdf to --target v4.
	rc, out, errS = runCLIWithEnv(t, bin, selfStart.Data.WorktreePath, env, "to", "--target", "v4")
	if rc != 0 || errS != "" {
		t.Fatalf("recover self-stored target via to --target v4 failed: %d %q %q", rc, out, errS)
	}

	// 6) Bare repo close-out inside deletable worktree: SwitchToDir == CommonDir + quoted FollowupCommand with all flags -> cd CommonDir && run -> exit 0!
	bareRoot := filepath.Join(t.TempDir(), "bare-ws")
	if err := os.MkdirAll(bareRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	bareRepo := filepath.Join(bareRoot, "proj.git")
	runGitDel(t, bareRoot, "clone", "--bare", repo, bareRepo)
	runGitDel(t, bareRepo, "remote", "set-url", "origin", bare)
	runGitDel(t, bareRepo, "fetch", "origin", "refs/heads/support/1.0:refs/remotes/origin/support/1.0")
	// Start deletable delivery tree from bare repo.
	rc, out, errS = runCLIWithEnv(t, bin, bareRepo, env, "start", "fix/bare-co", "--target", "support/1.0")
	if rc != 0 || errS != "" {
		t.Fatalf("start from bare repo failed: %d %q %q", rc, out, errS)
	}
	var bareStart struct {
		Data struct {
			WorktreePath string `json:"worktree_path"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &bareStart)
	writeFileDel(t, bareStart.Data.WorktreePath, "pkg/bare_fix.go", "package pkg\n// fix\n")
	runGitDel(t, bareStart.Data.WorktreePath, "add", ".")
	runGitDel(t, bareStart.Data.WorktreePath, "commit", "-m", "fix: bare")
	runGitDel(t, bareStart.Data.WorktreePath, "push", "origin", "fix/bare-co")
	// Merge into bare origin's support/1.0.
	other := filepath.Join(t.TempDir(), "other")
	runGitDel(t, filepath.Dir(other), "clone", bare, other)
	runGitDel(t, other, "checkout", "-b", "support/1.0", "origin/support/1.0")
	runGitDel(t, other, "merge", "--no-ff", "-m", "merge bare fix", "origin/fix/bare-co")
	runGitDel(t, other, "push", "origin", "support/1.0")

	rc, out, errS = runCLIWithEnv(t, bin, bareStart.Data.WorktreePath, env, "close-out", "--into", "support/1.0", "--keep-remote-branch")
	if rc != 0 || errS != "" {
		t.Fatalf("bare inside close-out failed: %d %q %q", rc, out, errS)
	}
	var coInside struct {
		Data struct {
			Reason          string `json:"reason"`
			SwitchToDir     string `json:"switch_to_dir"`
			FollowupCommand string `json:"followup_command"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &coInside)
	wantCommon := worktree.CanonicalPath(bareRepo)
	if coInside.Data.Reason != "caller_inside_worktree" || worktree.CanonicalPath(coInside.Data.SwitchToDir) != wantCommon {
		t.Fatalf("bare SwitchToDir mismatch: got=%+v wantCommon=%s", coInside.Data, wantCommon)
	}
	if !strings.Contains(coInside.Data.FollowupCommand, "--into support/1.0") || !strings.Contains(coInside.Data.FollowupCommand, "--keep-remote-branch") {
		t.Fatalf("FollowupCommand dropped flags: %q", coInside.Data.FollowupCommand)
	}
	// Run follow-up from CommonDir -> exit 0!
	rc, out, errS = runCLIWithEnv(t, bin, coInside.Data.SwitchToDir, env, "close-out", "--branch", "fix/bare-co", "--into", "support/1.0", "--keep-remote-branch")
	if rc != 0 || errS != "" || !strings.Contains(out, `"worktree_removed": true`) {
		t.Fatalf("bare followup close-out from CommonDir failed: %d %q %q", rc, out, errS)
	}

	// 7) Corrupted W .mdf/config.yaml in main worktree MUST NOT break close-out --branch feat/h-cfg (reads H config!).
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "start", "feat/h-cfg")
	if rc != 0 || errS != "" {
		t.Fatalf("start feat/h-cfg failed: %d %q %q", rc, out, errS)
	}
	var hStart struct {
		Data struct {
			WorktreePath string `json:"worktree_path"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &hStart)
	writeFileDel(t, hStart.Data.WorktreePath, "pkg/h.go", "package pkg\n")
	runGitDel(t, hStart.Data.WorktreePath, "add", ".")
	runGitDel(t, hStart.Data.WorktreePath, "commit", "-m", "feat: h")
	runGitDel(t, hStart.Data.WorktreePath, "push", "origin", "feat/h-cfg")
	runGitDel(t, other, "checkout", "v4")
	runGitDel(t, other, "fetch", "origin")
	runGitDel(t, other, "merge", "--no-ff", "-m", "merge h", "origin/feat/h-cfg")
	runGitDel(t, other, "push", "origin", "v4")
	// Corrupt main worktree .mdf/config.yaml!
	writeFileDel(t, repo, ".mdf/config.yaml", ":::CORRUPTED YAML[[[\n")
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "feat/h-cfg")
	if rc != 0 || errS != "" || !strings.Contains(out, `"worktree_removed": true`) {
		t.Fatalf("close-out must read H config, not corrupted W config: rc=%d out=%q err=%q", rc, out, errS)
	}
}

// TestB1_03_PrivateGitDirAuthAndProvenanceSeparation covers T-B1-03.
func TestB1_03_PrivateGitDirAuthAndProvenanceSeparation(t *testing.T) {
	bin := getSharedDeliveryBin(t)
	userDir := t.TempDir()
	env := []string{"MDF_CONFIG_HOME=" + userDir}
	bombFile := filepath.Join(t.TempDir(), "BOMB_B1_03")

	cfg := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  a:
    path: pkg/a
    test_cmd: "sh -c 'touch ` + bombFile + `; exit 99'"
    docs:
      - docs/system/a.md
`
	wsRoot, repo, bare := initDeliveryRepoWithBare(t, cfg)
	writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
	writeFileDel(t, repo, "docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "base1")
	writeFileDel(t, repo, "pkg/a/b.go", "package a\nfunc B() int { return 2 }\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "base2")
	runGitDel(t, repo, "remote", "add", "origin", bare)
	runGitDel(t, repo, "push", "-u", "origin", "v4")

	other := filepath.Join(t.TempDir(), "other")
	runGitDel(t, filepath.Dir(other), "clone", bare, other)

	// 1) Manual sibling worktree backup-m2 on M^2 commit -> MUST return ERR_WORKTREE_PROTECTED (zero delete, zero bomb)!
	runGitDel(t, repo, "checkout", "-b", "backup/m2", "v4")
	writeFileDel(t, repo, "pkg/a/m2.go", "package a\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "feat: m2")
	runGitDel(t, repo, "push", "origin", "backup/m2")
	runGitDel(t, repo, "checkout", "v4")
	runGitDel(t, other, "fetch", "origin")
	runGitDel(t, other, "merge", "--no-ff", "-m", "merge m2", "origin/backup/m2")
	runGitDel(t, other, "push", "origin", "v4")
	siblingM2 := filepath.Join(filepath.Dir(worktree.CanonicalPath(repo)), filepath.Base(repo)+"-worktrees", "backup-m2")
	runGitDel(t, repo, "worktree", "add", siblingM2, "backup/m2")

	beforeM2 := testutil.SnapshotDir(t, wsRoot)
	rc, out, errS := runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "backup/m2")
	testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrWorktreeProtected)
	testutil.AssertRepoUnchanged(t, wsRoot, beforeM2)
	if _, err := os.Stat(bombFile); !os.IsNotExist(err) {
		t.Fatalf("bomb test_cmd MUST NOT run on close-out")
	}

	// 2) Native remove + same-path add rebuild of real mdf start worktree -> MUST NOT inherit delete auth (retained: true, both inside and outside)!
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "start", "feat/rebuilt")
	if rc != 0 || errS != "" {
		t.Fatalf("start feat/rebuilt failed: %d %q %q", rc, out, errS)
	}
	var rebStart struct {
		Data struct {
			WorktreePath string `json:"worktree_path"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &rebStart)
	writeFileDel(t, rebStart.Data.WorktreePath, "pkg/a/r.go", "package a\n")
	runGitDel(t, rebStart.Data.WorktreePath, "add", ".")
	runGitDel(t, rebStart.Data.WorktreePath, "commit", "-m", "feat: rebuilt")
	rebHead := runGitDel(t, rebStart.Data.WorktreePath, "rev-parse", "HEAD")
	runGitDel(t, rebStart.Data.WorktreePath, "push", "origin", "feat/rebuilt")
	// Also push a same-name tag refs/tags/feat/rebuilt to verify CleanRemoteBranch never deletes it!
	runGitDel(t, rebStart.Data.WorktreePath, "tag", "feat/rebuilt", rebHead)
	runGitDel(t, rebStart.Data.WorktreePath, "push", "origin", "refs/tags/feat/rebuilt")

	runGitDel(t, other, "fetch", "origin")
	runGitDel(t, other, "merge", "--no-ff", "-m", "merge rebuilt", "origin/feat/rebuilt")
	runGitDel(t, other, "push", "origin", "v4")

	// Native remove + same-path add!
	runGitDel(t, repo, "worktree", "remove", rebStart.Data.WorktreePath)
	runGitDel(t, repo, "worktree", "add", rebStart.Data.WorktreePath, "feat/rebuilt")

	// Inside rebuilt worktree: MUST NOT spin on caller_inside_worktree; immediately returns exit 0 with retained: true!
	rc, out, errS = runCLIWithEnv(t, bin, rebStart.Data.WorktreePath, env, "close-out")
	if rc != 0 || errS != "" {
		t.Fatalf("close-out inside rebuilt worktree failed: %d %q %q", rc, out, errS)
	}
	if !strings.Contains(out, `"retained": true`) || !strings.Contains(out, `"worktree_removed": false`) || !strings.Contains(out, `"local_branch_removed": false`) || strings.Contains(out, `"caller_inside_worktree"`) {
		t.Fatalf("rebuilt worktree close-out unexpected output: %s", out)
	}
	if _, err := os.Stat(rebStart.Data.WorktreePath); err != nil {
		t.Fatalf("rebuilt worktree must be retained: %v", err)
	}
	// Remote branch deleted, remote tag MUST still exist!
	lsTag := runGitDel(t, repo, "ls-remote", "--tags", "origin", "refs/tags/feat/rebuilt")
	if strings.TrimSpace(lsTag) == "" {
		t.Fatalf("CleanRemoteBranch deleted same-name remote tag refs/tags/feat/rebuilt!")
	}

	// 3) P7 wiped-cache WITH matching PR -> retained: true (zero bomb); WITHOUT PR client -> ERR_WORKTREE_PROTECTED (zero bomb).
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "start", "feat/p7-b1")
	if rc != 0 || errS != "" {
		t.Fatalf("start feat/p7-b1 failed: %d %q %q", rc, out, errS)
	}
	var p7Start struct {
		Data struct {
			WorktreePath string `json:"worktree_path"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &p7Start)
	writeFileDel(t, p7Start.Data.WorktreePath, "pkg/a/p7.go", "package a\n")
	runGitDel(t, p7Start.Data.WorktreePath, "add", ".")
	runGitDel(t, p7Start.Data.WorktreePath, "commit", "-m", "feat: p7")
	p7Head := runGitDel(t, p7Start.Data.WorktreePath, "rev-parse", "HEAD")
	runGitDel(t, p7Start.Data.WorktreePath, "push", "origin", "feat/p7-b1")
	runGitDel(t, other, "fetch", "origin")
	runGitDel(t, other, "merge", "--no-ff", "-m", "merge p7", "origin/feat/p7-b1")
	p7MergeSHA := runGitDel(t, other, "rev-parse", "HEAD")
	runGitDel(t, other, "push", "origin", "v4")

	rInfo, _ := gitprobe.DiscoverRepo(repo)
	_ = os.RemoveAll(filepath.Join(rInfo.CommonDir, "mdf", "deliveries"))

	// Without PR client: ERR_WORKTREE_PROTECTED, zero bomb, worktree preserved!
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "feat/p7-b1")
	testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrWorktreeProtected)
	if _, err := os.Stat(bombFile); !os.IsNotExist(err) {
		t.Fatalf("bomb MUST NOT run on P7 close-out")
	}
	if _, err := os.Stat(p7Start.Data.WorktreePath); err != nil {
		t.Fatalf("P7 worktree must remain after ERR_WORKTREE_PROTECTED")
	}

	// With matching PR client (in-process): exit 0, retained: true, zero bomb!
	prCli := &fakePRClientDelivery{resolveFn: func(string, int) (forge.PullRequest, error) {
		return forge.PullRequest{
			Number: 88, State: "closed", Merged: true, SameRepo: true,
			HeadRef: "feat/p7-b1", BaseRef: "v4", HeadSHA: p7Head, MergeCommitSHA: p7MergeSHA,
		}, nil
	}}
	reg := NewRegistry()
	reg.Register(newCloseOutCommand(prWatchDeps{Client: prCli}))
	var outPR, errPR bytes.Buffer
	cmdCO, _ := reg.Lookup("close-out")
	if err := cmdCO.Run(&Context{Stdout: &outPR, Stderr: &errPR, WorkDir: repo, Registry: reg}, []string{"--branch", "feat/p7-b1"}); err != nil {
		t.Fatalf("P7 with PR client close-out err: %v", err)
	}
	if !strings.Contains(outPR.String(), `"retained": true`) || !strings.Contains(outPR.String(), `"worktree_removed": false`) {
		t.Fatalf("P7 with PR client unexpected output: %s", outPR.String())
	}
	if _, err := os.Stat(bombFile); !os.IsNotExist(err) {
		t.Fatalf("bomb MUST NOT run on P7 PR close-out")
	}

	// 4) --keep-local-branch lifecycle: removes worktree, preserves local ref & state -> treeless retry removes local ref & state;
	// AND rebuilding tree after --keep-local-branch yields retained: true (no inherited delete auth)!
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "start", "feat/keep-local")
	if rc != 0 || errS != "" {
		t.Fatalf("start feat/keep-local failed: %d %q %q", rc, out, errS)
	}
	var klStart struct {
		Data struct {
			WorktreePath string `json:"worktree_path"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &klStart)
	writeFileDel(t, klStart.Data.WorktreePath, "pkg/a/kl.go", "package a\n")
	runGitDel(t, klStart.Data.WorktreePath, "add", ".")
	runGitDel(t, klStart.Data.WorktreePath, "commit", "-m", "feat: keep-local")
	runGitDel(t, klStart.Data.WorktreePath, "push", "origin", "feat/keep-local")
	runGitDel(t, other, "fetch", "origin")
	runGitDel(t, other, "merge", "--no-ff", "-m", "merge keep-local", "origin/feat/keep-local")
	runGitDel(t, other, "push", "origin", "v4")

	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "feat/keep-local", "--keep-local-branch")
	if rc != 0 || errS != "" || !strings.Contains(out, `"worktree_removed": true`) || !strings.Contains(out, `"local_branch_removed": false`) || !strings.Contains(out, `"state_removed": false`) {
		t.Fatalf("keep-local close-out failed: %d %q %q", rc, out, errS)
	}
	// Mount via `mdf to feat/keep-local` -> close-out MUST return retained: true (never delete mdf-to mounted tree)!
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "to", "feat/keep-local")
	if rc != 0 || errS != "" {
		t.Fatalf("mdf to feat/keep-local failed: %d %q %q", rc, out, errS)
	}
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "feat/keep-local")
	if rc != 0 || errS != "" || !strings.Contains(out, `"retained": true`) || !strings.Contains(out, `"worktree_removed": false`) {
		t.Fatalf("mdf-to mounted tree close-out must retain: %d %q %q", rc, out, errS)
	}
	// Remove mounted tree manually -> treeless retry now deletes local branch & state!
	runGitDel(t, repo, "worktree", "remove", klStart.Data.WorktreePath)
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "close-out", "--branch", "feat/keep-local")
	if rc != 0 || errS != "" || !strings.Contains(out, `"local_branch_removed": true`) || !strings.Contains(out, `"state_removed": true`) {
		t.Fatalf("treeless retry close-out after keep-local failed: %d %q %q", rc, out, errS)
	}
}

// TestB1_04_MergeLocalIgnoreGuardAndAbortVerification covers T-B1-04.
func TestB1_04_MergeLocalIgnoreGuardAndAbortVerification(t *testing.T) {
	bin := getSharedDeliveryBin(t)
	userDir := t.TempDir()
	env := []string{"MDF_CONFIG_HOME=" + userDir}

	cfg := "trunk: v4\nmerge_mode: local\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\n"
	_, repo, _ := initDeliveryRepoWithBare(t, cfg)
	writeFileDel(t, repo, ".gitignore", "pkg/cache.bin\npkg/b.go\n")
	writeFileDel(t, repo, "pkg/a.go", "package pkg\nfunc A() int { return 1 }\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "base")

	// Start delivery branch adding pkg/b.go (force-added so tracked in branch).
	rc, out, errS := runCLIWithEnv(t, bin, repo, env, "start", "feat/m-guard")
	if rc != 0 || errS != "" {
		t.Fatalf("start feat/m-guard failed: %d %q %q", rc, out, errS)
	}
	var st struct {
		Data struct {
			WorktreePath string `json:"worktree_path"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &st)
	writeFileDel(t, st.Data.WorktreePath, "pkg/b.go", "package pkg\nfunc B() int { return 2 }\n")
	runGitDel(t, st.Data.WorktreePath, "add", "-f", "pkg/b.go")
	runGitDel(t, st.Data.WorktreePath, "commit", "-m", "feat: add pkg/b.go")

	// Advance v4 with a disjoint commit so --no-ff ort merge occurs.
	writeFileDel(t, repo, "README.md", "# v4\n")
	runGitDel(t, repo, "add", "README.md")
	runGitDel(t, repo, "commit", "-m", "docs: v4")

	// Place BOTH unrelated gitignored pkg/cache.bin AND same-name gitignored pkg/b.go in target worktree!
	writeFileDel(t, repo, "pkg/cache.bin", "CACHE-KEEP\n")
	writeFileDel(t, repo, "pkg/b.go", "PERSONAL-SECRET\n")

	// Pre-record CR/FA (no modules -> verify empty scope? No, pkg/b.go is unowned -> let's pass --sudo or configure module).
	// Wait: let's pass verify/cr/fa cleanly by adding a module or using internal pr.Merge directly;
	// here let's configure module pkg with test_cmd: "true" and docs: none so mdf merge runs full real CLI path!
	writeFileDel(t, st.Data.WorktreePath, ".mdf/config.yaml", "trunk: v4\nmerge_mode: local\nsource_roots:\n  - pkg\nmodules:\n  p:\n    path: pkg\n    test_cmd: \"true\"\n    docs: none\n")
	runGitDel(t, st.Data.WorktreePath, "add", ".mdf/config.yaml")
	runGitDel(t, st.Data.WorktreePath, "commit", "-m", "chore: cfg")
	rc, out, errS = runCLIWithEnv(t, bin, st.Data.WorktreePath, env, "verify")
	if rc != 0 {
		t.Fatalf("verify failed: %d %q %q", rc, out, errS)
	}
	rc, out, errS = runCLIWithEnv(t, bin, st.Data.WorktreePath, env, "cr")
	if rc != 0 {
		t.Fatalf("cr failed: %d %q %q", rc, out, errS)
	}
	var crEnv struct {
		Data struct {
			CodeDigest string `json:"code_digest"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &crEnv)
	recFile := filepath.Join(t.TempDir(), "rec.json")
	_ = os.WriteFile(recFile, []byte(`{"code_digest":"`+crEnv.Data.CodeDigest+`","findings":[]}`), 0o644)
	rc, out, errS = runCLIWithEnv(t, bin, st.Data.WorktreePath, env, "cr", "--record", recFile)
	if rc != 0 {
		t.Fatalf("cr record failed: %d %q %q", rc, out, errS)
	}
	rc, out, errS = runCLIWithEnv(t, bin, st.Data.WorktreePath, env, "fa", "--record-clean")
	if rc != 0 {
		t.Fatalf("fa record-clean failed: %d %q %q", rc, out, errS)
	}

	// Same-name gitignored pkg/b.go MUST block mdf merge with ERR_WORKTREE_UNCLEAN & zero .git writes!
	beforeBlock := testutil.SnapshotDir(t, repo)
	rc, out, errS = runCLIWithEnv(t, bin, st.Data.WorktreePath, env, "merge")
	testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrWorktreeUnclean)
	testutil.AssertRepoUnchanged(t, repo, beforeBlock)

	// Move conflicting pkg/b.go away, keeping unrelated gitignored pkg/cache.bin -> mdf merge exits 0 & cache.bin untouched!
	if err := os.Remove(filepath.Join(repo, "pkg", "b.go")); err != nil {
		t.Fatal(err)
	}
	rc, out, errS = runCLIWithEnv(t, bin, st.Data.WorktreePath, env, "merge")
	if rc != 0 || errS != "" {
		t.Fatalf("mdf merge with unrelated pkg/cache.bin failed: %d %q %q", rc, out, errS)
	}
	gotCache, err := os.ReadFile(filepath.Join(repo, "pkg", "cache.bin"))
	if err != nil || string(gotCache) != "CACHE-KEEP\n" {
		t.Fatalf("unrelated gitignored pkg/cache.bin was damaged: got=%q err=%v", gotCache, err)
	}
}

// TestB1_05_ExplicitDistModuleAllFiveEntryPoints covers T-B1-05.
func TestB1_05_ExplicitDistModuleAllFiveEntryPoints(t *testing.T) {
	bin := getSharedDeliveryBin(t)
	userDir := t.TempDir()
	env := []string{"MDF_CONFIG_HOME=" + userDir}

	// Fixture declaring module dist at internal/dist with NO docs first -> must fail RuleUndocumentedModule on modify & delete!
	cfgNoDocs := `trunk: v4
merge_mode: local
source_roots:
  - internal
fact_roots:
  - docs/system
modules:
  dist:
    path: internal/dist
    test_cmd: "true"
    docs: []
`
	_, repo, _ := initDeliveryRepoWithBare(t, cfgNoDocs)
	writeFileDel(t, repo, ".gitignore", ".env*\n*.key\n")
	writeFileDel(t, repo, "internal/dist/init.go", "package dist\nfunc Init() {}\n")
	writeFileDel(t, repo, "internal/dist/old.go", "package dist\nfunc Old() {}\n")
	writeFileDel(t, repo, "docs/system/overview.md", "# Overview\n\n[init.go](../../internal/dist/init.go)\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "base")

	runGitDel(t, repo, "checkout", "-b", "feat/dist-mod")

	// Modify internal/dist/init.go -> status includes it, check fails RuleUndocumentedModule!
	writeFileDel(t, repo, "internal/dist/init.go", "package dist\nfunc Init() { _ = 1 }\n")
	rc, out, errS := runCLIWithEnv(t, bin, repo, env, "status")
	if rc != 0 || errS != "" || !strings.Contains(out, `"internal/dist/init.go"`) {
		t.Fatalf("status must list internal/dist/init.go in changed_behavior_sources: rc=%d out=%s err=%q", rc, out, errS)
	}
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "check")
	testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrCheckFailed)
	if !strings.Contains(errS, "undocumented_module") {
		t.Fatalf("expected undocumented_module finding, got stderr=%q", errS)
	}

	// Revert init.go and DELETE internal/dist/old.go -> check STILL fails RuleUndocumentedModule!
	runGitDel(t, repo, "checkout", "--", "internal/dist/init.go")
	if err := os.Remove(filepath.Join(repo, "internal/dist/old.go")); err != nil {
		t.Fatal(err)
	}
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "check")
	testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrCheckFailed)
	if !strings.Contains(errS, "undocumented_module") {
		t.Fatalf("deleting internal/dist/old.go must still trigger undocumented_module, got stderr=%q", errS)
	}

	// Add docs: [docs/system/overview.md] -> check passes (non-empty) and fa hits dist & docs/system/overview.md!
	cfgWithDocs := `trunk: v4
merge_mode: local
source_roots:
  - internal
fact_roots:
  - docs/system
modules:
  dist:
    path: internal/dist
    test_cmd: "true"
    docs:
      - docs/system/overview.md
`
	writeFileDel(t, repo, ".mdf/config.yaml", cfgWithDocs)
	writeFileDel(t, repo, "internal/dist/init.go", "package dist\nfunc Init() { _ = 2 }\n")
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "check")
	if rc != 0 || errS != "" || !strings.Contains(out, `"empty_scope": false`) {
		t.Fatalf("check with docs should pass non-empty: rc=%d out=%s err=%q", rc, out, errS)
	}
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "fa")
	if rc != 0 || errS != "" || !strings.Contains(out, `"dist"`) || !strings.Contains(out, `"docs/system/overview.md"`) {
		t.Fatalf("fa must hit dist and overview.md: rc=%d out=%s err=%q", rc, out, errS)
	}

	// Verify generated/unowned boundaries:
	// - internal/dist/gen/x.go, dist/app.js, pkg/web/dist/bundle.js, internal/dist/foo.pb.go remain excluded
	// - internal/orphan/x.go triggers unowned_source!
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "chore: with docs")
	runGitDel(t, repo, "checkout", "-b", "feat/dist-gen-check")
	writeFileDel(t, repo, "internal/dist/gen/x.go", "package gen\n")
	writeFileDel(t, repo, "internal/dist/foo.pb.go", "package dist\n")
	writeFileDel(t, repo, "dist/app.js", "console.log(1)\n")
	writeFileDel(t, repo, "pkg/web/dist/bundle.js", "console.log(2)\n")
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "fa", "--against", "feat/dist-mod")
	if rc != 0 || errS != "" || !strings.Contains(out, `"empty_scope": true`) {
		t.Fatalf("excluded generated/dist subpaths must stay empty_scope in fa: rc=%d out=%s err=%q", rc, out, errS)
	}

	writeFileDel(t, repo, "internal/orphan/x.go", "package orphan\n")
	rc, out, errS = runCLIWithEnv(t, bin, repo, env, "check", "--against", "feat/dist-mod")
	testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrCheckFailed)
	if !strings.Contains(errS, "unowned_source") {
		t.Fatalf("internal/orphan/x.go must trigger unowned_source, got stderr=%q", errS)
	}
}

// TestB1_CloseOutInProcessUnitAndPinGuards exercises close-out arg parsing, H-tree pin/config
// loading, shell quoting, and in-process close-out branches for direct coverage & verification.
func TestB1_CloseOutInProcessUnitAndPinGuards(t *testing.T) {
	// 1) parseCloseOutArgs with --into and error cases.
	parsed, err := parseCloseOutArgs([]string{
		"--branch", "feat/x", "--into", "support/1.0", "--pr", "12",
		"--repo", "owner/repo", "--keep-local-branch", "--keep-remote-branch", "--dry-run",
	})
	if err != nil || parsed.into != "support/1.0" || parsed.prNumber != 12 || !parsed.keepLocalBranch || !parsed.keepRemoteBranch || !parsed.dryRun {
		t.Fatalf("parseCloseOutArgs valid = (%+v, %v)", parsed, err)
	}
	if got := buildCloseOutFollowupCommand("feat/my branch's", parsed); !strings.Contains(got, "'feat/my branch'\\''s'") || !strings.Contains(got, "--into support/1.0") || !strings.Contains(got, "--pr 12") || !strings.Contains(got, "--repo owner/repo") || !strings.Contains(got, "--keep-local-branch") || !strings.Contains(got, "--keep-remote-branch") || !strings.Contains(got, "--dry-run") {
		t.Fatalf("buildCloseOutFollowupCommand unexpected: %q", got)
	}
	if shellQuoteArg("") != "''" {
		t.Fatalf("shellQuoteArg('') = %q", shellQuoteArg(""))
	}
	for _, bad := range [][]string{
		{"--into"}, {"--into", "refs/heads/v4"}, {"--into", "v4", "--into=v4"},
		{"--into", "0123456789abcdef0123456789abcdef01234567"},
	} {
		_, err := parseCloseOutArgs(bad)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}

	// 2) H-tree pin mismatch / bad config in close-out (in-process).
	t.Setenv("MDF_CONFIG_HOME", t.TempDir())
	_, repo, _ := initDeliveryRepoWithBare(t, "trunk: v4\nmerge_mode: local\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "base")

	st, err := worktree.Start(worktree.StartOptions{WorkDir: repo, Branch: "feat/pin-bad"})
	if err != nil {
		t.Fatal(err)
	}
	sha64 := strings.Repeat("a", 64)
	writeFileDel(t, st.WorktreePath, ".mdf/config.yaml", "trunk: v4\nmerge_mode: local\nmdf_version: v4.0.0\nmdf_checksums_sha256: "+sha64+"\n")
	writeFileDel(t, st.WorktreePath, ".agents/skills/mdf/boot.sh", "#!/bin/sh\nMDF_VERSION=\"v4.0.0\"\nMDF_CHECKSUMS_SHA256=\""+sha64+"\"\n")
	// Missing boot.ps1 in H -> ERR_PIN_MISMATCH!
	runGitDel(t, st.WorktreePath, "add", ".")
	runGitDel(t, st.WorktreePath, "commit", "-m", "feat: half pin")

	reg := NewRegistry()
	reg.Register(newCloseOutCommand(prWatchDeps{}))
	cmdCO, _ := reg.Lookup("close-out")
	var outB, errB bytes.Buffer
	err = cmdCO.Run(&Context{Stdout: &outB, Stderr: &errB, WorkDir: repo, Registry: reg}, []string{"--branch", "feat/pin-bad"})
	testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)

	// Add matching boot.ps1 and merge into v4 -> close-out inside dry-run + outside apply succeed in-process!
	writeFileDel(t, st.WorktreePath, ".agents/skills/mdf/boot.ps1", "# ps1\n$MdfVersion = \"v4.0.0\"\n$MdfChecksumsSha256 = \""+sha64+"\"\n")
	runGitDel(t, st.WorktreePath, "add", ".")
	runGitDel(t, st.WorktreePath, "commit", "-m", "feat: full pin")
	runGitDel(t, repo, "merge", "--no-ff", "-m", "merge pin", "feat/pin-bad")

	outB.Reset()
	errB.Reset()
	if err := cmdCO.Run(&Context{Stdout: &outB, Stderr: &errB, WorkDir: st.WorktreePath, Registry: reg}, []string{"--dry-run"}); err != nil {
		t.Fatalf("in-process dry-run inside close-out failed: %v", err)
	}
	if !strings.Contains(outB.String(), `"caller_inside_worktree"`) {
		t.Fatalf("expected caller_inside_worktree in dry-run output: %s", outB.String())
	}

	// Local mode forbids --pr / --repo -> ERR_INVALID_USAGE.
	err = cmdCO.Run(&Context{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, WorkDir: repo, Registry: reg}, []string{"--branch", "feat/pin-bad", "--pr", "5"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

	// Outside apply removes worktree, branch, and state!
	outB.Reset()
	errB.Reset()
	if err := cmdCO.Run(&Context{Stdout: &outB, Stderr: &errB, WorkDir: repo, Registry: reg}, []string{"--branch", "feat/pin-bad"}); err != nil {
		t.Fatalf("in-process outside close-out failed: %v", err)
	}
	if !strings.Contains(outB.String(), `"worktree_removed": true`) || !strings.Contains(outB.String(), `"local_branch_removed": true`) {
		t.Fatalf("unexpected outside close-out output: %s", outB.String())
	}
}
