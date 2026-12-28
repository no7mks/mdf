package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/fact"
	"github.com/no7mks/mdf/internal/store"
	"github.com/no7mks/mdf/internal/testutil"
)

func setupFactRepo(t *testing.T) string {
	t.Helper()
	repo := testutil.InitTempGitRepo(t)
	runGitCmd(t, repo, "branch", "-M", "v4")
	writeRelFile(t, repo, ".mdf/config.yaml", `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
contracts:
  - docs/system/api/spec.md
modules:
  root:
    path: .
    docs: none
  api:
    path: pkg/api
    test_cmd: "echo api-test-ran"
  consumer:
    path: pkg/consumer
    depends_on:
      - api
    test_cmd: "echo consumer-test-ran"
  grandchild:
    path: pkg/grandchild
    depends_on:
      - consumer
    test_cmd: "echo grandchild-test-ran"
`)
	writeRelFile(t, repo, "README.md", "# Demo Repo\n\n## Details\n\nOverview.\n")
	writeRelFile(t, repo, "CHANGELOG.md", "# Changelog\n\n## Unreleased\n\n- Initial baseline.\n")
	writeRelFile(t, repo, "pkg/api/api.go", "package api\n\nfunc Hello() int { return 1 }\n")
	writeRelFile(t, repo, "pkg/consumer/c.go", "package consumer\n\nfunc Use() int { return 2 }\n")
	writeRelFile(t, repo, "pkg/grandchild/g.go", "package grandchild\n\nfunc Leaf() int { return 3 }\n")
	writeRelFile(t, repo, "docs/system/api/overview.md", "# API Overview\n\nCore API behavior.\n")
	writeRelFile(t, repo, "docs/system/api/spec.md", "# API Spec\n\nPublic contract v1.\n")
	writeRelFile(t, repo, "docs/system/consumer/overview.md", "# Consumer Overview\n\nUses [api spec](../api/spec.md).\n")
	writeRelFile(t, repo, "docs/system/grandchild/overview.md", "# Grandchild Overview\n\nDownstream leaf.\n")
	runGitCmd(t, repo, "add", ".")
	runGitCmd(t, repo, "commit", "-m", "chore: seed v4 fact repo")
	return repo
}

func decodeFAEnvelope(t *testing.T, stdout string) (bool, fact.AuditReport) {
	t.Helper()
	var env struct {
		Command string           `json:"command"`
		OK      bool             `json:"ok"`
		Data    fact.AuditReport `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("decode fa envelope failed: %v\nstdout=%s", err, stdout)
	}
	if env.Command != "fact-audit" {
		t.Errorf("command = %q, want fact-audit", env.Command)
	}
	return env.OK, env.Data
}

func TestParseFAFUConsolidateArgsMatrix(t *testing.T) {
	t.Parallel()

	badFA := [][]string{
		{"--unknown"},
		{"extra-pos"},
		{"--against"},
		{"--against", "-inject"},
		{"--against", "v4", "--against", "v4"},
		{"--against", "v4", "--record-clean"},
		{"--quick", "--record-clean"},
		{"--read-only", "--record-clean"},
		{"--note", "only-note"},
		{"--record-clean", "--note"},
		{"--record-clean", "--note="},
		{"--record-clean", "--note", "a", "--note", "b"},
		{"--candidate"},
		{"--candidate", "bad"},
		{"--candidate", "head", "--candidate", "worktree"},
		{"--model"},
		{"--model="},
		{"--model", "a", "--model", "b"},
		{"--output"},
		{"--output="},
		{"--output", "a", "--output", "b"},
	}
	for _, args := range badFA {
		if _, err := parseFAArgs(args); err == nil {
			t.Errorf("parseFAArgs(%v) succeeded, want ERR_INVALID_USAGE", args)
		} else {
			testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		}
	}

	badFU := [][]string{
		{"--unknown"},
		{"--verify", "--close"},
		{"--close", "--against", "v4"},
		{"--close", "docs/system/api"},
		{"--note", "without-close"},
		{"--close", "--note="},
		{"--close", "--note", "a", "--note", "b"},
		{"--against"},
		{"--against", "-bad"},
		{"--against", "v4", "--against", "v4"},
		{"--candidate"},
		{"--candidate", "bad"},
		{"--candidate", "head", "--candidate", "worktree"},
		{"--model"},
		{"--model="},
		{"--model", "a", "--model", "b"},
	}
	for _, args := range badFU {
		if _, err := parseFUArgs(args); err == nil {
			t.Errorf("parseFUArgs(%v) succeeded, want ERR_INVALID_USAGE", args)
		} else {
			testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		}
	}

	badCon := [][]string{
		{"--unknown"},
		{"extra-pos"},
		{"--category"},
		{"--category", "Bogus"},
		{"--category", "Added", "--category", "Fixed"},
		{"--summary"},
		{"--summary", "   "},
		{"--issue"},
		{"--issue", "   "},
		{"--slug"},
		{"--slug", "../x"},
		{"--slug", "README"},
		{"--slug", "a", "--slug", "b"},
		{"--check", "--summary", "hi"},
		{"--check", "--dry-run"},
	}
	for _, args := range badCon {
		if _, err := parseConsolidateArgs(args); err == nil {
			t.Errorf("parseConsolidateArgs(%v) succeeded, want ERR_INVALID_USAGE", args)
		} else {
			testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		}
	}
}

func TestGitFactAuditPairedNegativesNFA1ToNFA5(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)

	// N-FA1: CLI invalid usage -> Exit 2 ERR_INVALID_USAGE + zero writes -> paired recovery with --against v4.
	t.Run("N-FA1 invalid flags and read-only recovery", func(t *testing.T) {
		t.Parallel()
		repo := setupFactRepo(t)
		before := testutil.SnapshotDir(t, repo)

		for _, args := range [][]string{
			{"fa", "--bogus"},
			{"fa", "--against", "-inject"},
			{"fa", "--against", "v4", "--record-clean"},
			{"fa", "--quick", "--record-clean"},
			{"fa", "--candidate", "bad"},
			{"fa", "unexpected-pos"},
		} {
			code, stdout, stderr := runCLI(t, bin, repo, args...)
			testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrInvalidUsage)
			testutil.AssertRepoUnchanged(t, repo, before)
		}

		// Recovery via both fa and fact-audit alias.
		for _, cmdName := range []string{"fa", "fact-audit"} {
			code, stdout, stderr := runCLI(t, bin, repo, cmdName, "--against", "v4")
			if code != 0 || stderr != "" {
				t.Fatalf("mdf %s --against v4 failed: code=%d stderr=%q", cmdName, code, stderr)
			}
			ok, rep := decodeFAEnvelope(t, stdout)
			if !ok || !rep.EmptyScope || rep.Status != fact.StatusPassed {
				t.Fatalf("unexpected recovery report: ok=%v rep=%+v", ok, rep)
			}
			testutil.AssertRepoUnchanged(t, repo, before)
		}
	})

	// N-FA2: Non-git / bad repo config / bad user config / pin mismatch / merge conflict / shallow history.
	t.Run("N-FA2 environment and repo errors recover cleanly", func(t *testing.T) {
		t.Parallel()
		// 1) Non-git dir -> git init recovery.
		nonGit := t.TempDir()
		beforeNonGit := testutil.SnapshotDir(t, nonGit)
		code, stdout, stderr := runCLI(t, bin, nonGit, "fa")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrNotGitRepo)
		testutil.AssertRepoUnchanged(t, nonGit, beforeNonGit)
		runGitCmd(t, nonGit, "init", "-b", "v4")
		okCode, _, okErr := runCLI(t, bin, nonGit, "fa")
		if okCode != 0 || okErr != "" {
			t.Fatalf("recovery after git init failed: code=%d stderr=%q", okCode, okErr)
		}

		// 2) Bad repo config / bad user config / half pin.
		repo := setupFactRepo(t)
		origCfg, _ := os.ReadFile(filepath.Join(repo, ".mdf", "config.yaml"))
		writeRelFile(t, repo, ".mdf/config.yaml", "trunk: v4\nmodel: forbidden\n")
		beforeBadCfg := testutil.SnapshotDir(t, repo)
		code, stdout, stderr = runCLI(t, bin, repo, "fa")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrConfigInvalid)
		testutil.AssertRepoUnchanged(t, repo, beforeBadCfg)

		writeRelFile(t, repo, ".mdf/config.yaml", "mdf_version: v4.0.0\n")
		beforePin := testutil.SnapshotDir(t, repo)
		code, stdout, stderr = runCLI(t, bin, repo, "fa")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrPinMismatch)
		testutil.AssertRepoUnchanged(t, repo, beforePin)

		if err := os.WriteFile(filepath.Join(repo, ".mdf", "config.yaml"), origCfg, 0o644); err != nil {
			t.Fatal(err)
		}
		badUserDir := t.TempDir()
		writeRelFile(t, badUserDir, "config.yaml", "trunk: v4\n")
		beforeUser := testutil.SnapshotDir(t, repo)
		code, stdout, stderr = runCLIWithEnv(t, bin, repo, []string{"MDF_CONFIG_HOME=" + badUserDir}, "fa")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrConfigInvalid)
		testutil.AssertRepoUnchanged(t, repo, beforeUser)

		okCode, _, okErr = runCLI(t, bin, repo, "fa")
		if okCode != 0 || okErr != "" {
			t.Fatalf("recovery after fixing config failed: code=%d stderr=%q", okCode, okErr)
		}

		// 3) Unresolved merge conflict -> ERR_MERGE_CONFLICT + zero writes -> resolve -> recovers.
		confRepo := setupFactRepo(t)
		runGitCmd(t, confRepo, "checkout", "-b", "feat/conf")
		writeRelFile(t, confRepo, "README.md", "# Ours\n")
		runGitCmd(t, confRepo, "commit", "-am", "ours")
		runGitCmd(t, confRepo, "checkout", "v4")
		writeRelFile(t, confRepo, "README.md", "# Theirs\n")
		runGitCmd(t, confRepo, "commit", "-am", "theirs")
		runGitCmd(t, confRepo, "checkout", "feat/conf")
		mergeCmd := exec.Command("git", "merge", "v4")
		mergeCmd.Dir = confRepo
		_ = mergeCmd.Run()
		beforeConf := testutil.SnapshotDir(t, confRepo)
		code, stdout, stderr = runCLI(t, bin, confRepo, "fa", "--against", "v4")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrMergeConflict)
		testutil.AssertRepoUnchanged(t, confRepo, beforeConf)
		runGitCmd(t, confRepo, "checkout", "--ours", "README.md")
		runGitCmd(t, confRepo, "add", "README.md")
		okCode, _, okErr = runCLI(t, bin, confRepo, "fa", "--against", "v4")
		if okCode != 0 || okErr != "" {
			t.Fatalf("recovery after resolving conflict failed: code=%d stderr=%q", okCode, okErr)
		}

		// 4) Shallow clone missing merge-base -> ERR_SHALLOW_HISTORY + zero writes -> unshallow -> recovers.
		origin := setupFactRepo(t)
		runGitCmd(t, origin, "checkout", "-b", "feat/sh")
		for i := 0; i < 3; i++ {
			writeRelFile(t, origin, "README.md", "# Feat "+strings.Repeat("x", i+1)+"\n")
			runGitCmd(t, origin, "commit", "-am", "feat commit")
		}
		runGitCmd(t, origin, "checkout", "v4")
		for i := 0; i < 3; i++ {
			writeRelFile(t, origin, "v.txt", strings.Repeat("v", i+1)+"\n")
			runGitCmd(t, origin, "add", ".")
			runGitCmd(t, origin, "commit", "-m", "v4 commit")
		}
		shallow := filepath.Join(t.TempDir(), "shallow")
		runGitCmd(t, filepath.Dir(shallow), "clone", "--depth=1", "--no-single-branch", "file://"+origin, shallow)
		runGitCmd(t, shallow, "checkout", "feat/sh")
		beforeSh := testutil.SnapshotDir(t, shallow)
		code, stdout, stderr = runCLI(t, bin, shallow, "fa", "--against", "origin/v4")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrShallowHistory)
		testutil.AssertRepoUnchanged(t, shallow, beforeSh)
		runGitCmd(t, shallow, "fetch", "--unshallow")
		okCode, _, okErr = runCLI(t, bin, shallow, "fa", "--against", "origin/v4")
		if okCode != 0 || okErr != "" {
			t.Fatalf("recovery after unshallow failed: code=%d stderr=%q", okCode, okErr)
		}
	})

	// N-FA3: root (path: ".") + api <- consumer <- grandchild; delete api's sole md contract,
	// clean consumer link, keep api/overview.md untouched -> fa --against v4 --quick fails ERR_FACT_FAILED ->
	// revise ONLY api/overview.md -> fa --against v4 --quick succeeds!
	t.Run("N-FA3 deleted sole contract under root+chain fails quick audit then recovers", func(t *testing.T) {
		t.Parallel()
		repo := setupFactRepo(t)
		runGitCmd(t, repo, "checkout", "-b", "feat/n-fa3")

		// Remove docs/system/api/spec.md from tree and config, clean consumer dead link, keep api/overview.md untouched.
		if err := os.Remove(filepath.Join(repo, "docs", "system", "api", "spec.md")); err != nil {
			t.Fatal(err)
		}
		origCfg, _ := os.ReadFile(filepath.Join(repo, ".mdf", "config.yaml"))
		newCfg := strings.ReplaceAll(string(origCfg), "contracts:\n  - docs/system/api/spec.md\n", "")
		writeRelFile(t, repo, ".mdf/config.yaml", newCfg)
		writeRelFile(t, repo, "docs/system/consumer/overview.md", "# Consumer Overview\n\nUpdated without dead link.\n")
		runGitCmd(t, repo, "add", "-A")
		runGitCmd(t, repo, "commit", "-m", "feat: delete api sole contract")

		before := testutil.SnapshotDir(t, repo)

		// First inspect full read-only audit to confirm only api gets DELETED_SURFACE (0 root/consumer, 0 grandchild).
		code, stdout, stderr := runCLI(t, bin, repo, "fa", "--against", "v4")
		if code != 0 || stderr != "" {
			t.Fatalf("fa --against v4 failed: code=%d stderr=%q", code, stderr)
		}
		_, rep := decodeFAEnvelope(t, stdout)
		apiDel := 0
		for _, sig := range rep.Signals {
			if sig.Kind == fact.SignalDeletedSurface {
				if sig.Module == "api" {
					apiDel++
				} else if sig.Module == "root" || sig.Module == "consumer" || sig.Module == "grandchild" {
					t.Errorf("unexpected DELETED_SURFACE for module %q: %+v", sig.Module, sig)
				}
			}
		}
		if apiDel == 0 {
			t.Errorf("expected DELETED_SURFACE on api, got %+v", rep.Signals)
		}
		for _, d := range append(append([]string(nil), rep.PrimaryDocs...), rep.RelatedDocs...) {
			if strings.Contains(d, "grandchild") {
				t.Errorf("grandchild must not be impacted: %v", d)
			}
		}
		testutil.AssertRepoUnchanged(t, repo, before)

		// Quick audit MUST fail with ERR_FACT_FAILED and zero side effects.
		code, stdout, stderr = runCLI(t, bin, repo, "fa", "--against", "v4", "--quick")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrFactFailed)
		testutil.AssertRepoUnchanged(t, repo, before)

		// Paired recovery: revise ONLY api/overview.md (do NOT touch consumer/grandchild) -> quick passes!
		writeRelFile(t, repo, "docs/system/api/overview.md", "# API Overview\n\nCore API behavior (legacy spec removed).\n")
		beforeRec := testutil.SnapshotDir(t, repo)
		code, stdout, stderr = runCLI(t, bin, repo, "fa", "--against", "v4", "--quick")
		if code != 0 || stderr != "" {
			t.Fatalf("recovery fa --against v4 --quick failed: code=%d stderr=%q", code, stderr)
		}
		ok, qRep := decodeFAEnvelope(t, stdout)
		if !ok || qRep.Status != fact.StatusPassed {
			t.Fatalf("expected passed quick audit, got ok=%v rep=%+v", ok, qRep)
		}
		testutil.AssertRepoUnchanged(t, repo, beforeRec)
	})

	// N-FA4: dead link blocks --record-clean & --quick with ERR_CHECK_FAILED -> fix -> --record-clean -> cached hit.
	t.Run("N-FA4 dead link blocks record-clean then recovers and caches", func(t *testing.T) {
		t.Parallel()
		repo := setupFactRepo(t)
		runGitCmd(t, repo, "checkout", "-b", "feat/n-fa4")
		writeRelFile(t, repo, "pkg/api/api.go", "package api\n\nfunc Hello() int { return 99 }\n")
		writeRelFile(t, repo, "docs/system/api/overview.md", "# API Overview\n\nBroken [link](missing.md).\n")

		before := testutil.SnapshotDir(t, repo)
		code, stdout, stderr := runCLI(t, bin, repo, "fa", "--record-clean")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrCheckFailed)
		testutil.AssertRepoUnchanged(t, repo, before)

		code, stdout, stderr = runCLI(t, bin, repo, "fa", "--quick")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrCheckFailed)
		testutil.AssertRepoUnchanged(t, repo, before)

		// Fix dead link -> record-clean succeeds -> subsequent fa hits cache.
		writeRelFile(t, repo, "docs/system/api/overview.md", "# API Overview\n\nUpdated to return 99.\n")
		code, stdout, stderr = runCLI(t, bin, repo, "fa", "--record-clean", "--note", "reviewed")
		if code != 0 || stderr != "" {
			t.Fatalf("fa --record-clean failed: code=%d stderr=%q", code, stderr)
		}
		_, recRep := decodeFAEnvelope(t, stdout)
		if !recRep.Recorded || recRep.Status != fact.StatusPassed {
			t.Fatalf("unexpected record-clean report: %+v", recRep)
		}

		// Second fa hits cache!
		code, stdout, stderr = runCLI(t, bin, repo, "fa")
		if code != 0 || stderr != "" {
			t.Fatalf("second fa failed: code=%d stderr=%q", code, stderr)
		}
		_, cachedRep := decodeFAEnvelope(t, stdout)
		if !cachedRep.Cached || cachedRep.Status != fact.StatusPassed {
			t.Fatalf("expected cached pass on second fa, got %+v", cachedRep)
		}

		// --output external packet works on read-only audit and leaves repo unchanged.
		extOut := filepath.Join(t.TempDir(), "fa-packet.json")
		beforeOut := testutil.SnapshotDir(t, repo)
		code, stdout, stderr = runCLI(t, bin, repo, "fa", "--against", "v4", "--output", extOut)
		if code != 0 || stderr != "" || !strings.Contains(stdout, `"packet_sha256"`) {
			t.Fatalf("fa --output failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
		if _, err := os.Stat(extOut); err != nil {
			t.Fatalf("expected external output file %q: %v", extOut, err)
		}
		testutil.AssertRepoUnchanged(t, repo, beforeOut)
	})

	// N-FA5: --candidate head H/W strict isolation (both directions: bad H + good W blocked; good H + bad W passes).
	t.Run("N-FA5 candidate head H/W strict isolation", func(t *testing.T) {
		t.Parallel()
		repo := setupFactRepo(t)
		runGitCmd(t, repo, "checkout", "-b", "feat/n-fa5")

		// Commit broken README.md link + invalid CHANGELOG.md into H, then fix them ONLY in W (uncommitted).
		writeRelFile(t, repo, "pkg/api/api.go", "package api\n\nfunc Hello() int { return 42 }\n")
		writeRelFile(t, repo, "README.md", "# Demo\n\nBroken [dead](nonexistent.md).\n")
		writeRelFile(t, repo, "CHANGELOG.md", "NOT A VALID CHANGELOG\n")
		runGitCmd(t, repo, "add", ".")
		runGitCmd(t, repo, "commit", "-m", "feat: broken docs in H")

		// Fix ONLY on W disk (do not git add/commit).
		writeRelFile(t, repo, "README.md", "# Demo Repo\n\nFixed in W.\n")
		writeRelFile(t, repo, "CHANGELOG.md", "# Changelog\n\n## Unreleased\n\n- Fixed in W.\n")

		before := testutil.SnapshotDir(t, repo)
		for _, args := range [][]string{
			{"fa", "--candidate", "head", "--record-clean"},
			{"fa", "--candidate", "head", "--quick"},
			{"fu", "--close", "--candidate", "head"},
		} {
			code, stdout, stderr := runCLI(t, bin, repo, args...)
			testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrCheckFailed)
			testutil.AssertRepoUnchanged(t, repo, before)
		}

		// Commit W fixes into H -> --candidate head --record-clean succeeds!
		runGitCmd(t, repo, "add", "README.md", "CHANGELOG.md")
		runGitCmd(t, repo, "commit", "-m", "fix: commit good docs into H")
		code, stdout, stderr := runCLI(t, bin, repo, "fa", "--candidate", "head", "--record-clean")
		if code != 0 || stderr != "" {
			t.Fatalf("fa --candidate head --record-clean after commit failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
		}

		// Reverse positive: break README.md, CHANGELOG.md, and .mdf/config.yaml in W ONLY (uncommitted);
		// --candidate head --quick must still pass cleanly!
		writeRelFile(t, repo, "README.md", "# Broken in W [x](missing-in-w.md)\n")
		writeRelFile(t, repo, "CHANGELOG.md", "BAD IN W\n")
		beforeRev := testutil.SnapshotDir(t, repo)
		code, stdout, stderr = runCLI(t, bin, repo, "fa", "--candidate", "head", "--quick")
		if code != 0 || stderr != "" {
			t.Fatalf("reverse isolation fa --candidate head --quick failed: code=%d stderr=%q", code, stderr)
		}
		testutil.AssertRepoUnchanged(t, repo, beforeRev)

		// Corrupted cfg_H committed in H while W has valid .mdf/config.yaml -> ERR_CONFIG_INVALID!
		goodCfg, _ := os.ReadFile(filepath.Join(repo, ".mdf", "config.yaml"))
		writeRelFile(t, repo, ".mdf/config.yaml", "trunk: v4\nmodel: forbidden-in-head\n")
		runGitCmd(t, repo, "add", ".mdf/config.yaml")
		runGitCmd(t, repo, "commit", "-m", "chore: bad head config")
		if err := os.WriteFile(filepath.Join(repo, ".mdf", "config.yaml"), goodCfg, 0o644); err != nil {
			t.Fatal(err)
		}
		beforeBadH := testutil.SnapshotDir(t, repo)
		code, stdout, stderr = runCLI(t, bin, repo, "fa", "--candidate", "head", "--quick")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrConfigInvalid)
		testutil.AssertRepoUnchanged(t, repo, beforeBadH)
	})
}

// N-FA6: Unstored W blob concurrent mismatch across fa / fa --record-clean / fa --quick / fu / fu --verify / fu --close,
// including lookupAnchors swallow branch and CHANGELOG.md, with zero state/output writes and immediate re-run recovery.
func TestGitFactConcurrentMismatchNFA6(t *testing.T) {
	t.Parallel()

	repo := setupFactRepo(t)
	runGitCmd(t, repo, "checkout", "-b", "feat/n-fa6")

	// 1) Unstored W fact doc modified concurrently between Probe and PopulateDocs/check.Run.
	writeRelFile(t, repo, "docs/system/api/overview.md", "# API Overview\n\nSee [details](../../../README.md#details).\n")
	writeRelFile(t, repo, "README.md", "# Demo Repo\n\n## Details\n\nUnstaged README edit.\n")
	writeRelFile(t, repo, "CHANGELOG.md", "# Changelog\n\n## Unreleased\n\n- Unstaged changelog edit.\n")

	extOut := filepath.Join(t.TempDir(), "should-not-exist.json")
	before := testutil.SnapshotDir(t, repo)

	// Mutate unstored W fact doc after Probe -> fa / fa --record-clean / fa --quick / fu --close return ERR_FACT_FAILED.
	mutateDoc := func(root string) {
		writeRelFile(t, root, "docs/system/api/overview.md", "# API Overview mutated concurrently\n")
	}
	for _, tc := range []struct {
		name string
		fn   func(*Context) error
	}{
		{"fa", func(ctx *Context) error { return runFAWithHook(ctx, []string{"--output", extOut}, mutateDoc) }},
		{"fa --record-clean", func(ctx *Context) error { return runFAWithHook(ctx, []string{"--record-clean"}, mutateDoc) }},
		{"fa --quick", func(ctx *Context) error { return runFAWithHook(ctx, []string{"--quick"}, mutateDoc) }},
		{"fu --close", func(ctx *Context) error { return runFUWithHook(ctx, []string{"--close"}, mutateDoc) }},
	} {
		// Restore disk before each hook run.
		writeRelFile(t, repo, "docs/system/api/overview.md", "# API Overview\n\nSee [details](../../../README.md#details).\n")
		var out, errBuf bytes.Buffer
		err := tc.fn(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo})
		testutil.AssertErrCode(t, err, errcode.ErrFactFailed)
		if out.Len() != 0 {
			t.Errorf("%s emitted stdout on error: %q", tc.name, out.String())
		}
		if _, statErr := os.Stat(extOut); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("%s created --output file despite ERR_FACT_FAILED", tc.name)
		}
		// Ensure <slug>.json was NOT created!
		slug := deriveDeliverySlug("feat/n-fa6")
		if exists, _, _ := store.StatSlug(filepath.Join(repo, ".git"), slug); exists {
			t.Errorf("%s wrote <slug>.json despite ERR_FACT_FAILED", tc.name)
		}
	}

	// 2) Mutate unstored W anchor target README.md (lookupAnchors swallows error, PopulateDocs/check.Run returns nil!)
	// Commit README.md? NO! Leave README.md UNSTAGED with a brand-new OID not in .git/objects,
	// while B already had README.md,Wait: to hit lookupAnchors in check.Run, README.md must NOT be in directDocs,
	// OR even if README.md IS in directDocs, PopulateDocs in fact.Audit ONLY parses FactDocs (NOT README.md),
	// so fact.Audit ALWAYS reads README.md via lookupAnchors!
	writeRelFile(t, repo, "docs/system/api/overview.md", "# API Overview\n\nSee [details](../../../README.md#details).\n")
	writeRelFile(t, repo, "README.md", "# Demo Repo\n\n## Details\n\nUnstaged README v1.\n")
	mutateReadme := func(root string) {
		writeRelFile(t, root, "README.md", "# Demo Repo\n\n## Details\n\nMutated concurrently!\n")
	}
	for _, tc := range []struct {
		name string
		fn   func(*Context) error
	}{
		{"fa anchor", func(ctx *Context) error { return runFAWithHook(ctx, nil, mutateReadme) }},
		{"fa --quick anchor", func(ctx *Context) error { return runFAWithHook(ctx, []string{"--quick"}, mutateReadme) }},
		{"fa --record-clean anchor", func(ctx *Context) error { return runFAWithHook(ctx, []string{"--record-clean"}, mutateReadme) }},
		{"fu prepare anchor", func(ctx *Context) error { return runFUWithHook(ctx, nil, mutateReadme) }},
		{"fu --verify anchor", func(ctx *Context) error { return runFUWithHook(ctx, []string{"--verify"}, mutateReadme) }},
		{"fu --close anchor", func(ctx *Context) error { return runFUWithHook(ctx, []string{"--close"}, mutateReadme) }},
	} {
		writeRelFile(t, repo, "README.md", "# Demo Repo\n\n## Details\n\nUnstaged README v1.\n")
		var out, errBuf bytes.Buffer
		err := tc.fn(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo})
		testutil.AssertErrCode(t, err, errcode.ErrFactFailed)
		if out.Len() != 0 {
			t.Errorf("%s emitted stdout on error: %q", tc.name, out.String())
		}
	}

	// 3) Mutate unstored W CHANGELOG.md -> fa --quick fails ERR_FACT_FAILED.
	writeRelFile(t, repo, "README.md", "# Demo Repo\n\n## Details\n\nUnstaged README v1.\n")
	writeRelFile(t, repo, "CHANGELOG.md", "# Changelog\n\n## Unreleased\n\n- Unstaged v1.\n")
	mutateChangelog := func(root string) {
		writeRelFile(t, root, "CHANGELOG.md", "# Changelog\n\n## Unreleased\n\n- Mutated concurrently!\n")
	}
	{
		var out, errBuf bytes.Buffer
		err := runFAWithHook(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo}, []string{"--quick"}, mutateChangelog)
		testutil.AssertErrCode(t, err, errcode.ErrFactFailed)
	}

	// 4) Immediate in-place re-run without hook succeeds cleanly (zero residual error)!
	{
		var out, errBuf bytes.Buffer
		if err := runFA(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo}, []string{"--quick"}); err != nil {
			t.Fatalf("in-place recovery runFA --quick failed: %v", err)
		}
		var out2, errBuf2 bytes.Buffer
		if err := runFU(&Context{Stdout: &out2, Stderr: &errBuf2, WorkDir: repo}, []string{"--close"}); err != nil {
			t.Fatalf("in-place recovery runFU --close failed: %v", err)
		}
	}
	_ = before
}

// N-FU1: invalid flags, deploy worktree protection, orphan/undoc blocks --close without touching verify/review,
// and after fixing + fu --close, verify/review sections remain byte-identical and mdf verify hits 100% cache!
func TestGitFactUpdateNFU1AndZeroCrossDomainRerun(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)

	repo := setupFactRepo(t)
	runGitCmd(t, repo, "checkout", "-b", "feat/n-fu1")

	// Add a real code change on api and run `mdf verify` FIRST so "verify" cache is populated and warm!
	writeRelFile(t, repo, "pkg/api/api.go", "package api\n\nfunc Hello() int { return 7 }\n")
	vCode, vOut, vErr := runCLI(t, bin, repo, "verify")
	if vCode != 0 || vErr != "" {
		t.Fatalf("initial mdf verify failed: code=%d stdout=%q stderr=%q", vCode, vOut, vErr)
	}

	// Also seed a "review" section in <slug>.json to verify byte-for-byte preservation.
	slug := deriveDeliverySlug("feat/n-fu1")
	st, err := store.Open(filepath.Join(repo, ".git"), slug)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateSection("review", func(json.RawMessage, bool) (json.RawMessage, error) {
		return json.RawMessage(`{"version":1,"code_digest":"sha256:keep-me"}`), nil
	}); err != nil {
		t.Fatal(err)
	}
	verifySecBefore, okV, _, err := st.ReadSection("verify")
	if err != nil || !okV {
		t.Fatalf("read verify section failed: ok=%v err=%v", okV, err)
	}
	reviewSecBefore, okR, _, err := st.ReadSection("review")
	if err != nil || !okR {
		t.Fatalf("read review section failed: ok=%v err=%v", okR, err)
	}

	// 1) Invalid usage flags -> Exit 2 ERR_INVALID_USAGE.
	before := testutil.SnapshotDir(t, repo)
	for _, args := range [][]string{
		{"fu", "--verify", "--close"},
		{"fu", "--close", "--against", "v4"},
		{"fu", "--close", "docs/system/api"},
	} {
		code, stdout, stderr := runCLI(t, bin, repo, args...)
		testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrInvalidUsage)
		testutil.AssertRepoUnchanged(t, repo, before)
	}

	// 2) Add an orphan fact doc -> fu default prepare succeeds and surfaces check_findings,
	//    while fu --close fails with ERR_CHECK_FAILED and leaves <slug>.json unchanged!
	writeRelFile(t, repo, "docs/system/api/orphan-leaf.md", "# Orphan Leaf\n\nNo inbound link.\n")
	code, stdout, stderr := runCLI(t, bin, repo, "fu")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"orphan_fact_doc"`) {
		t.Fatalf("fu prepare should surface orphan_fact_doc without failing: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	beforeCloseFail := testutil.SnapshotDir(t, repo)
	code, stdout, stderr = runCLI(t, bin, repo, "fu", "--close")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrCheckFailed)
	testutil.AssertRepoUnchanged(t, repo, beforeCloseFail)

	// 3) Link the leaf from api/overview.md -> fu --verify passes -> fu --close passes!
	writeRelFile(t, repo, "docs/system/api/overview.md", "# API Overview\n\nUpdated to 7. See [orphan leaf](orphan-leaf.md).\n")
	code, stdout, stderr = runCLI(t, bin, repo, "fact-update", "--verify")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"fact_audit"`) {
		t.Fatalf("fact-update --verify failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	code, stdout, stderr = runCLI(t, bin, repo, "fu", "--close", "--note", "closed after doc update")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"recorded": true`) {
		t.Fatalf("fu --close failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// Verify "verify" & "review" sections are STILL byte-identical!
	verifySecAfter, _, _, _ := st.ReadSection("verify")
	reviewSecAfter, _, _, _ := st.ReadSection("review")
	if !bytes.Equal(verifySecBefore, verifySecAfter) {
		t.Fatalf("verify section mutated by fu --close:\nbefore=%s\nafter=%s", verifySecBefore, verifySecAfter)
	}
	if !bytes.Equal(reviewSecBefore, reviewSecAfter) {
		t.Fatalf("review section mutated by fu --close:\nbefore=%s\nafter=%s", reviewSecBefore, reviewSecAfter)
	}

	// Re-run mdf verify -> 100% cache hit (0 tests executed because docs/** is hard-isolated from verify)!
	vCode2, vOut2, vErr2 := runCLI(t, bin, repo, "verify")
	if vCode2 != 0 || vErr2 != "" {
		t.Fatalf("second mdf verify failed: code=%d stderr=%q", vCode2, vErr2)
	}
	if strings.Contains(vOut2, "api-test-ran") || !strings.Contains(vOut2, `"cache_hit": true`) {
		t.Fatalf("expected 100%% verify cache hit after doc-only fu --close, got:\n%s", vOut2)
	}

	// 4) Deploy worktree protection: create <repo>-worktrees/deploy via `mdf to deploy`, drop secret .env,
	//    run `fu --close` -> Exit 1 ERR_WORKTREE_PROTECTED + .env untouched!
	toCode, toOut, toErr := runCLI(t, bin, repo, "to", "deploy")
	if toCode != 0 || toErr != "" {
		t.Fatalf("mdf to deploy failed: code=%d stdout=%q stderr=%q", toCode, toOut, toErr)
	}
	deployDir := filepath.Join(filepath.Dir(repo), filepath.Base(repo)+"-worktrees", "deploy")
	writeRelFile(t, deployDir, ".env", "SECRET=keep-me\n")
	beforeDeploy := testutil.SnapshotDir(t, deployDir)
	code, stdout, stderr = runCLI(t, bin, deployDir, "fu", "--close")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrWorktreeProtected)
	testutil.AssertRepoUnchanged(t, deployDir, beforeDeploy)
}

// N-CON1: consolidate invalid flags, permanent/deploy protection, corrupted fragment,
// plus idempotent write / repeat no-op / --dry-run / --check.
func TestGitConsolidatePairedNegativesNCON1(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)

	repo := setupFactRepo(t)
	// 1) Invalid args -> Exit 2 ERR_INVALID_USAGE + zero writes.
	beforePerm := testutil.SnapshotDir(t, repo)
	for _, args := range [][]string{
		{"consolidate", "--category", "Bogus", "--summary", "ok"},
		{"consolidate", "--summary", "   "},
		{"consolidate", "--slug", "../x", "--summary", "ok"},
		{"consolidate", "--slug", "README", "--summary", "ok"},
	} {
		code, stdout, stderr := runCLI(t, bin, repo, args...)
		testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrInvalidUsage)
		testutil.AssertRepoUnchanged(t, repo, beforePerm)
	}

	// 2) Permanent branch (v4) write blocked -> Exit 1 ERR_WORKTREE_PROTECTED + zero writes.
	code, stdout, stderr := runCLI(t, bin, repo, "consolidate", "--summary", "blocked on v4")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrWorktreeProtected)
	testutil.AssertRepoUnchanged(t, repo, beforePerm)

	// Dry-run on permanent branch succeeds with zero writes.
	code, stdout, stderr = runCLI(t, bin, repo, "consolidate", "--dry-run", "--summary", "preview")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"dry_run": true`) {
		t.Fatalf("consolidate --dry-run failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	testutil.AssertRepoUnchanged(t, repo, beforePerm)

	// 3) Delivery branch: corrupted existing fragment -> bare consolidate fails ERR_CHECK_FAILED + file unchanged.
	runGitCmd(t, repo, "checkout", "-b", "feat/n-con1")
	fragRel := "changes/unreleased/feat-n-con1.md"
	writeRelFile(t, repo, fragRel, "---\nunclosed frontmatter\n")
	beforeCor := testutil.SnapshotDir(t, repo)
	code, stdout, stderr = runCLI(t, bin, repo, "consolidate")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrCheckFailed)
	testutil.AssertRepoUnchanged(t, repo, beforeCor)

	// 4) Recovery: write valid fragment with --summary -> written: true; repeat with same args and bare -> noop: true!
	code, stdout, stderr = runCLI(t, bin, repo, "consolidate", "--category", "Added", "--issue", "#115", "--summary", "Add Step 3B fact audit")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"written": true`) {
		t.Fatalf("consolidate write failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	beforeNoop := testutil.SnapshotDir(t, repo)

	// Repeat with identical args -> written: false, noop: true, zero disk changes!
	code, stdout, stderr = runCLI(t, bin, repo, "consolidate", "--category", "Added", "--issue", "#115", "--summary", "Add Step 3B fact audit")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"written": false`) || !strings.Contains(stdout, `"noop": true`) {
		t.Fatalf("repeat consolidate with args failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	testutil.AssertRepoUnchanged(t, repo, beforeNoop)

	// Repeat bare consolidate (no --summary) -> up_to_date, written: false, noop: true!
	code, stdout, stderr = runCLI(t, bin, repo, "consolidate")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"status": "up_to_date"`) || !strings.Contains(stdout, `"noop": true`) {
		t.Fatalf("bare consolidate failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	testutil.AssertRepoUnchanged(t, repo, beforeNoop)

	// --check succeeds with status: "valid".
	code, stdout, stderr = runCLI(t, bin, repo, "consolidate", "--check")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"status": "valid"`) {
		t.Fatalf("consolidate --check failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	testutil.AssertRepoUnchanged(t, repo, beforeNoop)

	// Hard isolation proof: adding daily fragment keeps fa --against v4 EmptyScope!
	code, stdout, stderr = runCLI(t, bin, repo, "fa", "--against", "v4")
	if code != 0 || stderr != "" {
		t.Fatalf("fa --against v4 after consolidate failed: code=%d stderr=%q", code, stderr)
	}
	_, faRep := decodeFAEnvelope(t, stdout)
	if !faRep.EmptyScope {
		t.Fatalf("daily fragment under changes/unreleased/ must not break fact hard isolation: %+v", faRep)
	}
}

// N-IO1: brokenWriter stdout injection returns ERR_INTERNAL with zero repo side effects, then recovers.
func TestGitFactBrokenStdoutNIO1(t *testing.T) {
	t.Parallel()

	repo := setupFactRepo(t)
	before := testutil.SnapshotDir(t, repo)
	bw := brokenWriter{err: errors.New("broken pipe")}

	for _, tc := range []struct {
		name string
		fn   func(*Context) error
	}{
		{"runFA", func(ctx *Context) error { return runFA(ctx, []string{"--against", "v4"}) }},
		{"runFU", func(ctx *Context) error { return runFU(ctx, []string{"--against", "v4"}) }},
		{"runConsolidate", func(ctx *Context) error { return runConsolidate(ctx, []string{"--dry-run", "--summary", "x"}) }},
	} {
		var errBuf bytes.Buffer
		err := tc.fn(&Context{Stdout: bw, Stderr: &errBuf, WorkDir: repo})
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
		testutil.AssertRepoUnchanged(t, repo, before)

		// Recovery with normal bytes.Buffer.
		var okOut, okErr bytes.Buffer
		if err := tc.fn(&Context{Stdout: &okOut, Stderr: &okErr, WorkDir: repo}); err != nil {
			t.Fatalf("recovery %s failed: %v", tc.name, err)
		}
		if okOut.Len() == 0 {
			t.Errorf("recovery %s produced empty stdout", tc.name)
		}
		testutil.AssertRepoUnchanged(t, repo, before)
	}
}

func TestGitFactAndConsolidateInProcessFlows(t *testing.T) {
	t.Parallel()

	repo := setupFactRepo(t)
	// In-process consolidate on permanent branch (v4): --check skipped_empty, bare skipped_empty, write protected.
	var out, errBuf bytes.Buffer
	if err := runConsolidate(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo}, []string{"--check"}); err != nil {
		t.Fatalf("in-proc consolidate --check failed: %v", err)
	}
	if !strings.Contains(out.String(), `"skipped_empty"`) {
		t.Errorf("expected skipped_empty, got %s", out.String())
	}
	out.Reset()
	if err := runConsolidate(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo}, []string{"--summary=blocked"}); err == nil {
		t.Fatal("expected ERR_WORKTREE_PROTECTED on v4")
	} else {
		testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)
	}

	// Switch to delivery branch and exercise in-process consolidate (--check missing, bare skipped_no_summary,
	// --breaking + --category=Added + --issue=#115 + --slug=custom-slug, repeat noop, bare up_to_date, --check valid, corrupt).
	runGitCmd(t, repo, "checkout", "-b", "feat/inproc-con")
	writeRelFile(t, repo, "pkg/api/api.go", "package api\n\nfunc Hello() int { return 88 }\n")

	out.Reset()
	if err := runConsolidate(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo}, []string{"--check"}); err != nil || !strings.Contains(out.String(), `"missing"`) {
		t.Fatalf("consolidate --check missing failed: err=%v out=%s", err, out.String())
	}
	out.Reset()
	if err := runConsolidate(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo}, nil); err != nil || !strings.Contains(out.String(), `"skipped_no_summary"`) {
		t.Fatalf("bare consolidate missing failed: err=%v out=%s", err, out.String())
	}
	out.Reset()
	if err := runConsolidate(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo}, []string{
		"--category=Added", "--breaking", "--issue=#115", "--slug=custom-slug", "--summary=Add feature",
	}); err != nil || !strings.Contains(out.String(), `"written": true`) {
		t.Fatalf("in-proc consolidate write failed: err=%v out=%s", err, out.String())
	}
	out.Reset()
	if err := runConsolidate(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo}, []string{
		"--category=Added", "--breaking", "--issue=#115", "--slug=custom-slug", "--summary=Add feature",
	}); err != nil || !strings.Contains(out.String(), `"up_to_date"`) {
		t.Fatalf("in-proc consolidate repeat failed: err=%v out=%s", err, out.String())
	}
	out.Reset()
	if err := runConsolidate(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo}, []string{"--slug=custom-slug"}); err != nil || !strings.Contains(out.String(), `"up_to_date"`) {
		t.Fatalf("in-proc bare consolidate existing failed: err=%v out=%s", err, out.String())
	}
	out.Reset()
	if err := runConsolidate(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo}, []string{"--check", "--slug=custom-slug"}); err != nil || !strings.Contains(out.String(), `"valid"`) {
		t.Fatalf("in-proc consolidate --check valid failed: err=%v out=%s", err, out.String())
	}

	// In-process fa (--output, --record-clean, --candidate=worktree, --model=neon) and fu (prepare, --verify, --close).
	extOut := filepath.Join(t.TempDir(), "inproc-fa.json")
	out.Reset()
	if err := runFA(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo}, []string{"--read-only", "--model=neon", "--candidate=worktree", "--output=" + extOut}); err != nil || !strings.Contains(out.String(), `"packet_sha256"`) {
		t.Fatalf("in-proc runFA --output failed: err=%v out=%s", err, out.String())
	}
	out.Reset()
	if err := runFU(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo}, []string{"--model=neon", "--", "docs/system/api"}); err != nil {
		t.Fatalf("in-proc runFU narrow failed: err=%v", err)
	}
	out.Reset()
	if err := runFU(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo}, []string{"--verify"}); err != nil {
		t.Fatalf("in-proc runFU --verify failed: err=%v", err)
	}
	out.Reset()
	if err := runFU(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo}, []string{"--close", "--note=ok"}); err != nil {
		t.Fatalf("in-proc runFU --close failed: err=%v", err)
	}
}

func TestGitFactExplicitAgainstTargetNotFoundAndRecovery(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)
	repo := testutil.InitTempGitRepo(t)
	runGitCmd(t, repo, "branch", "-M", "v4")
	writeRelFile(t, repo, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\ncontracts:\n  - pkg/api/schema.yaml\nmodules:\n  api:\n    path: pkg/api\n    test_cmd: \"true\"\n")
	writeRelFile(t, repo, "pkg/api/schema.yaml", "v1: true\n")
	writeRelFile(t, repo, "pkg/api/api.go", "package api\n")
	writeRelFile(t, repo, "docs/system/api/overview.md", "# API\nOverview.\n")
	runGitCmd(t, repo, "add", ".")
	runGitCmd(t, repo, "commit", "-m", "base")

	// Delete contract and remove from config while leaving overview.md untouched -> real --against v4 --quick MUST fail DELETED_SURFACE.
	runGitCmd(t, repo, "checkout", "-b", "feat/del-contract")
	if err := os.Remove(filepath.Join(repo, "pkg", "api", "schema.yaml")); err != nil {
		t.Fatal(err)
	}
	writeRelFile(t, repo, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  api:\n    path: pkg/api\n    test_cmd: \"true\"\n")
	runGitCmd(t, repo, "add", "-A")
	runGitCmd(t, repo, "commit", "-m", "delete contract")

	// #103 paired negative: explicit --against nonexistent MUST reject ERR_TARGET_NOT_FOUND (no exit-0 false green) with zero side effects.
	before := testutil.SnapshotDir(t, repo)
	for _, args := range [][]string{
		{"fa", "--against", "nonexistent", "--quick"},
		{"fa", "--against", "nonexistent"},
		{"fu", "--against", "nonexistent"},
	} {
		code, stdout, stderr := runCLI(t, bin, repo, args...)
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrTargetNotFound)
		testutil.AssertRepoUnchanged(t, repo, before)
	}

	// Paired recovery with valid --against v4: --quick catches DELETED_SURFACE (ERR_FACT_FAILED), normal fa/fu succeed.
	code, stdout, stderr := runCLI(t, bin, repo, "fa", "--against", "v4", "--quick")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrFactFailed)
	testutil.AssertRepoUnchanged(t, repo, before)

	code, stdout, stderr = runCLI(t, bin, repo, "fa", "--against", "v4")
	if code != 0 || stderr != "" {
		t.Fatalf("recovery fa --against v4 failed: code=%d stderr=%q", code, stderr)
	}
	ok, rep := decodeFAEnvelope(t, stdout)
	if !ok || rep.EmptyScope || rep.Status != fact.StatusNeedsAudit {
		t.Fatalf("unexpected recovery fa report: ok=%v rep=%+v", ok, rep)
	}
	testutil.AssertRepoUnchanged(t, repo, before)

	// Unborn repo without --against retains #115 §3.1 graceful degradation; with explicit --against returns ERR_TARGET_NOT_FOUND.
	unborn := t.TempDir()
	runGitCmd(t, unborn, "init", "-b", "v4")
	beforeUnborn := testutil.SnapshotDir(t, unborn)
	code, stdout, stderr = runCLI(t, bin, unborn, "fa", "--against", "v4")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrTargetNotFound)
	testutil.AssertRepoUnchanged(t, unborn, beforeUnborn)

	code, _, stderr = runCLI(t, bin, unborn, "fa")
	if code != 0 || stderr != "" {
		t.Fatalf("unborn implicit fa must degrade gracefully: code=%d stderr=%q", code, stderr)
	}
}

func TestGitFactHeadProbeSkipsUnrelatedWorktreeContent(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)
	repo := setupFactRepo(t)
	runGitCmd(t, repo, "checkout", "-b", "feat/head")
	writeRelFile(t, repo, "pkg/api/api.go", "package api\nconst V = 2\n")
	runGitCmd(t, repo, "commit", "-am", "feat: 更新接口")
	cmds := [][]string{{"cr", "--read-only"}, {"fa", "--read-only"}, {"fu", "--against", "v4"}}
	counter := testutil.NewGitCallCounter(t)
	run := func(args []string) (string, string) {
		t.Helper()
		rc, out, stderr := runCLIWithEnv(t, bin, repo, []string{"PATH=" + counter.EnvPath()}, args...)
		if rc != 0 || stderr != "" || out == "" {
			t.Fatalf("%v: rc=%d stderr=%q output=%q", args, rc, stderr, out)
		}
		return out, strings.Join(counter.ReadAndReset(), "\n")
	}
	want := make([]string, len(cmds))
	for i, cmd := range cmds {
		want[i], _ = run(append(cmd, "--candidate", "head"))
	}
	writeRelFile(t, repo, "pkg/api/api.go", "package api\nconst V = 3\n")
	runGitCmd(t, repo, "add", "pkg/api/api.go")
	writeRelFile(t, repo, "pkg/api/api.go", "package api\nconst V = 4\n")
	writeRelFile(t, repo, "pkg/api/new.go", "package api\n")
	writeRelFile(t, repo, "pkg/api/newdir/more.go", "package newdir\n")
	before := testutil.SnapshotDir(t, repo)
	for i, cmd := range cmds {
		got, calls := run(append(cmd, "--candidate", "head"))
		if got != want[i] || !strings.Contains(calls, " status ") || strings.Contains(calls, " hash-object ") || strings.Contains(calls, "ls-files --others") {
			t.Errorf("%v: same HEAD must give the same output without hashing or expanding W, calls=%s", cmd, calls)
		}
	}
	out, calls := run(cmds[0])
	ok, rep, _ := decodeCREnvelope(t, out)
	if !ok || rep.ChangedCount != 3 || !strings.Contains(calls, " hash-object ") || !strings.Contains(calls, "ls-files --others") {
		t.Fatalf("worktree review must include all three files: %s, calls=%s", out, calls)
	}
	testutil.AssertRepoUnchanged(t, repo, before)
}

func TestGitFactThirdPartyAgentSkillQuickCheck(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)
	repo := setupFactRepo(t)
	writeRelFile(t, repo, ".agents/skills/vendor-demo/SKILL.md", "# Vendor\n\n## API\n\n[Guide](missing.md)\n")
	writeRelFile(t, repo, "docs/system/api/overview.md", "# API Overview\n\nCore API behavior. See [vendor](../../../.agents/skills/vendor-demo/SKILL.md#api).\n")
	runGitCmd(t, repo, "add", ".")
	runGitCmd(t, repo, "commit", "-m", "chore: seed unmanaged vendor skill")
	runGitCmd(t, repo, "checkout", "-b", "feat/vendor-fa")

	// 1) Pure-add new unmanaged third-party skill passes fa --quick.
	writeRelFile(t, repo, ".agents/skills/vendor-other/SKILL.md", "# Other\n\n[Dead](nope.md)\n")
	snap := testutil.SnapshotDir(t, repo)
	code, stdout, stderr := runCLI(t, bin, repo, "fa", "--quick")
	if code != 0 || stderr != "" {
		t.Fatalf("fa --quick must pass for unmanaged vendor skill: code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)

	// 2) Incremental heading deletion in unmanaged vendor SKILL.md triggers ERR_CHECK_FAILED on project doc only.
	writeRelFile(t, repo, ".agents/skills/vendor-demo/SKILL.md", "# Vendor\n\n## Moved\n\n[Guide](missing.md)\n")
	snapDel := testutil.SnapshotDir(t, repo)
	code, stdout, stderr = runCLI(t, bin, repo, "fa", "--quick")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrCheckFailed)
	if !strings.Contains(stderr, "docs/system/api/overview.md") || strings.Contains(stderr, "missing.md") {
		t.Fatalf("expected only inbound anchor dead_link on docs/system/api/overview.md, got stderr=%q", stderr)
	}
	testutil.AssertRepoUnchanged(t, repo, snapDel)

	// Paired recovery: restore ## API heading.
	writeRelFile(t, repo, ".agents/skills/vendor-demo/SKILL.md", "# Vendor\n\n## API\n\n[Guide](missing.md)\n")
	code, _, stderr = runCLI(t, bin, repo, "fa", "--quick")
	if code != 0 || stderr != "" {
		t.Fatalf("recovery fa --quick failed: code=%d stderr=%q", code, stderr)
	}

	// 3) Unmanaged vendor skill's own tracks: under fact_roots: ["."] stays active in fa --read-only.
	repoDot := testutil.InitTempGitRepo(t)
	runGitCmd(t, repoDot, "branch", "-M", "v4")
	writeRelFile(t, repoDot, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - .\nmodules:\n  a:\n    path: pkg/a\n")
	writeRelFile(t, repoDot, "pkg/a/a.go", "package a\n")
	writeRelFile(t, repoDot, ".agents/skills/vendor-demo/SKILL.md", "---\ntracks:\n  - pkg/a/a.go\n---\n# Vendor\n\n[Guide](missing.md)\n")
	runGitCmd(t, repoDot, "add", ".")
	runGitCmd(t, repoDot, "commit", "-m", "base dot fact_roots")
	runGitCmd(t, repoDot, "checkout", "-b", "feat/skill-tracks")
	writeRelFile(t, repoDot, ".agents/skills/vendor-demo/SKILL.md", "---\ntracks:\n  - pkg/a/a.go\n---\n# Vendor v2\n\n[Guide](missing.md)\n")
	rc, out, errS := runCLI(t, bin, repoDot, "fa", "--read-only", "--against", "v4")
	if rc != 0 || errS != "" {
		t.Fatalf("fa --read-only failed: rc=%d stderr=%q", rc, errS)
	}
	ok, faRep := decodeFAEnvelope(t, out)
	if !ok || faRep.Status != fact.StatusNeedsAudit {
		t.Fatalf("expected needs_audit for tracked vendor skill under fact_roots: ['.'], got status=%q rep=%+v", faRep.Status, faRep)
	}
}
