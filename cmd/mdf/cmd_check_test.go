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

	"github.com/no7mks/mdf/internal/check"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

type checkCLIEnvelope struct {
	SchemaVersion string       `json:"schema_version"`
	Command       string       `json:"command"`
	OK            bool         `json:"ok"`
	Data          check.Report `json:"data"`
	Warnings      []string     `json:"warnings"`
}

func TestParseCheckArgs(t *testing.T) {
	t.Parallel()
	if m, ref, err := parseCheckArgs("check", nil); err != nil || m != check.ModeBranch || ref != "" {
		t.Fatalf("parseCheckArgs(check, nil) = (%q, %q, %v)", m, ref, err)
	}
	if m, ref, err := parseCheckArgs("check", []string{"--full", "--against", "v4"}); err != nil || m != check.ModeFull || ref != "v4" {
		t.Fatalf("parseCheckArgs(check, --full --against v4) = (%q, %q, %v)", m, ref, err)
	}
	if m, ref, err := parseCheckArgs("check", []string{"--strict", "--against=origin/v4"}); err != nil || m != check.ModeFull || ref != "origin/v4" {
		t.Fatalf("parseCheckArgs(check, --strict) = (%q, %q, %v)", m, ref, err)
	}
	if m, ref, err := parseCheckArgs("validate", nil); err != nil || m != check.ModeFull || ref != "" {
		t.Fatalf("parseCheckArgs(validate, nil) = (%q, %q, %v)", m, ref, err)
	}
	if m, _, err := parseCheckArgs("validate", []string{"--full", "--strict"}); err != nil || m != check.ModeFull {
		t.Fatalf("parseCheckArgs(validate, --full --strict) = (%q, %v)", m, err)
	}

	invalid := []struct {
		cmd  string
		args []string
	}{
		{"check", []string{"--bogus"}},
		{"check", []string{"--against"}},
		{"check", []string{"--against="}},
		{"check", []string{"--against", "-inject"}},
		{"check", []string{"--against", "v4", "--against", "main"}},
		{"check", []string{"--against=v4", "--against=main"}},
		{"check", []string{"extra-pos"}},
		{"validate", []string{"--bogus"}},
	}
	for _, tc := range invalid {
		_, _, err := parseCheckArgs(tc.cmd, tc.args)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}
}

func TestRunCheckInProcessAndBrokenStdout(t *testing.T) {
	t.Parallel()
	repo := testutil.InitTempGitRepo(t)
	runGitStatusTest(t, repo, "branch", "-M", "v4")

	// Broken stdout returns ERR_INTERNAL.
	ctxBroken := &Context{Stdout: brokenWriter{err: errors.New("broken pipe")}, Stderr: &bytes.Buffer{}, WorkDir: repo, Registry: defaultRegistry}
	testutil.AssertErrCode(t, runCheck(ctxBroken, "check", []string{"--full"}), errcode.ErrInternal)

	// Invalid args in-process.
	testutil.AssertErrCode(t, runCheck(&Context{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, WorkDir: repo}, "check", []string{"--bogus"}), errcode.ErrInvalidUsage)

	// Valid in-process validate on temp repo.
	var stdout, stderr bytes.Buffer
	if err := runCheck(&Context{Stdout: &stdout, Stderr: &stderr, WorkDir: repo, Registry: defaultRegistry}, "validate", nil); err != nil {
		t.Fatalf("runCheck(validate) failed: %v", err)
	}
	var env checkCLIEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal validate output: %v\n%s", err, stdout.String())
	}
	if !env.OK || env.Command != "check" || env.Data.Mode != check.ModeFull || len(env.Data.Findings) != 0 {
		t.Fatalf("unexpected validate envelope: %+v", env)
	}

	// Non-git dir -> ERR_NOT_GIT_REPO; invalid config -> ERR_CONFIG_INVALID; execute() via defaultRegistry with WorkDir=="".
	testutil.AssertErrCode(t, runCheck(&Context{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, WorkDir: t.TempDir()}, "check", nil), errcode.ErrNotGitRepo)
	if err := os.MkdirAll(filepath.Join(repo, ".mdf"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".mdf", "config.yaml"), []byte("model: forbidden\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testutil.AssertErrCode(t, runCheck(&Context{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, WorkDir: repo}, "check", nil), errcode.ErrConfigInvalid)

	// Run check & validate through execute() with empty WorkDir (uses os.Getwd() inside this repo).
	for _, args := range [][]string{{"check"}, {"validate"}} {
		var out, errBuf bytes.Buffer
		if code := execute(args, &out, &errBuf); code != 0 || errBuf.Len() != 0 {
			t.Fatalf("execute(%v) = %d, stderr=%q", args, code, errBuf.String())
		}
	}
}

func TestSelfRepoCheckAndCheckFullZeroErrors(t *testing.T) {
	t.Parallel()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		cmd  string
		args []string
		mode check.Mode
	}{
		{"check", nil, check.ModeBranch},
		{"check", []string{"--full"}, check.ModeFull},
		{"validate", nil, check.ModeFull},
	} {
		t.Run(tc.cmd+"_"+string(tc.mode), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			ctx := &Context{Stdout: &stdout, Stderr: &stderr, WorkDir: repoRoot, Registry: defaultRegistry}
			if err := runCheck(ctx, tc.cmd, tc.args); err != nil {
				t.Fatalf("self-repo mdf %s %v failed: %v", tc.cmd, tc.args, err)
			}
			var env checkCLIEnvelope
			if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
				t.Fatalf("unmarshal: %v\n%s", err, stdout.String())
			}
			if env.SchemaVersion != "mdf.v4" || env.Command != "check" || !env.OK || env.Data.Mode != tc.mode || len(env.Data.Findings) != 0 {
				t.Fatalf("unexpected self-repo check envelope: %+v", env)
			}
		})
	}
}

func TestE2ESelfRepoCheckBootstrap(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{
		{"help", "check"},
		{"help", "validate"},
		{"check"},
		{"check", "--full"},
		{"validate"},
	} {
		code, stdout, stderr := runCLI(t, bin, repoRoot, args...)
		if code != 0 || stderr != "" || stdout == "" {
			t.Fatalf("self-repo $OUT/mdf %v failed: code=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
		if args[0] != "help" {
			var env checkCLIEnvelope
			if err := json.Unmarshal([]byte(stdout), &env); err != nil {
				t.Fatalf("unmarshal $OUT/mdf %v: %v\n%s", args, err, stdout)
			}
			if !env.OK || env.Command != "check" || len(env.Data.Findings) != 0 {
				t.Fatalf("unexpected $OUT/mdf %v envelope: %+v", args, env)
			}
		}
	}
}

func TestGitCheckPairedNegativesAndRecoveryE2E(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)

	// N-C1: Invalid CLI args -> ERR_INVALID_USAGE exit 2 + zero writes -> valid calls recover.
	t.Run("N-C1 invalid check and validate args recover", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGitE2E(t, repo, "branch", "-M", "v4")
		before := testutil.SnapshotDir(t, repo)

		for _, args := range [][]string{
			{"check", "--bogus"},
			{"check", "--against"},
			{"check", "--against", "-inject"},
			{"check", "--against", "v4", "--against", "main"},
			{"check", "extra"},
			{"validate", "--bogus"},
		} {
			code, stdout, stderr := runCLI(t, bin, repo, args...)
			testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrInvalidUsage)
			testutil.AssertRepoUnchanged(t, repo, before)
		}

		for _, okArgs := range [][]string{{"check"}, {"check", "--strict"}, {"validate", "--against", "v4"}} {
			code, stdout, stderr := runCLI(t, bin, repo, okArgs...)
			if code != 0 || stderr != "" || !strings.Contains(stdout, `"ok": true`) {
				t.Fatalf("recovery mdf %v failed: code=%d stdout=%q stderr=%q", okArgs, code, stdout, stderr)
			}
			testutil.AssertRepoUnchanged(t, repo, before)
		}
	})

	// N-C2: Non-Git empty dir -> ERR_NOT_GIT_REPO exit 1 + zero writes -> git init -b v4 -> recovers (unborn + warning).
	t.Run("N-C2 non-git dir recovers after git init", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		before := testutil.SnapshotDir(t, dir)
		for _, args := range [][]string{{"check"}, {"check", "--full"}} {
			code, stdout, stderr := runCLI(t, bin, dir, args...)
			testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrNotGitRepo)
			testutil.AssertRepoUnchanged(t, dir, before)
		}

		runGitE2E(t, dir, "init", "-b", "v4")
		for _, args := range [][]string{{"check"}, {"check", "--full"}} {
			code, stdout, stderr := runCLI(t, bin, dir, args...)
			if code != 0 || stderr != "" || !strings.Contains(stdout, "unborn HEAD") {
				t.Fatalf("recovery mdf %v failed: code=%d stdout=%q stderr=%q", args, code, stdout, stderr)
			}
		}
	})

	// N-C3: Repo/User config errors -> ERR_CONFIG_INVALID exit 1 + zero writes -> fix -> recovers.
	t.Run("N-C3 invalid repo and user config recover", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		cfgPath := filepath.Join(repo, ".mdf", "config.yaml")
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, badYAML := range []string{
			"trunk: v4\nmodel: forbidden\n",
			"trunk: v4\nsource_roots:\n  - ../x\n",
			"trunk: v4\nmodules:\n  a:\n    path: pkg/a\n    depends_on: [b]\n  b:\n    path: pkg/b\n    depends_on: [a]\n",
		} {
			if err := os.WriteFile(cfgPath, []byte(badYAML), 0o644); err != nil {
				t.Fatal(err)
			}
			before := testutil.SnapshotDir(t, repo)
			code, stdout, stderr := runCLI(t, bin, repo, "check", "--full")
			testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrConfigInvalid)
			testutil.AssertRepoUnchanged(t, repo, before)
		}

		// Fix repo config, test forbidden key in User-Scope config.
		if err := os.WriteFile(cfgPath, []byte("trunk: main\nmerge_mode: pr\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		badUserDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(badUserDir, "config.yaml"), []byte("trunk: v4\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		before2 := testutil.SnapshotDir(t, repo)
		code, stdout, stderr := runCLIWithEnv(t, bin, repo, []string{"MDF_CONFIG_HOME=" + badUserDir}, "check", "--full")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrConfigInvalid)
		testutil.AssertRepoUnchanged(t, repo, before2)

		okCode, _, okErr := runCLI(t, bin, repo, "check", "--full")
		if okCode != 0 || okErr != "" {
			t.Fatalf("recovery mdf check --full failed: code=%d stderr=%q", okCode, okErr)
		}
		testutil.AssertRepoUnchanged(t, repo, before2)
	})

	// N-C4: Symmetric pin mismatch -> ERR_PIN_MISMATCH exit 1 + zero writes -> fix -> recovers.
	t.Run("N-C4 symmetric pin mismatch recovers", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		cfgPath := filepath.Join(repo, ".mdf", "config.yaml")
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, []byte("mdf_version: v4.0.0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		before := testutil.SnapshotDir(t, repo)
		code, stdout, stderr := runCLI(t, bin, repo, "check", "--full")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrPinMismatch)
		testutil.AssertRepoUnchanged(t, repo, before)

		if err := os.WriteFile(cfgPath, []byte("trunk: main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		okCode, _, okErr := runCLI(t, bin, repo, "check", "--full")
		if okCode != 0 || okErr != "" {
			t.Fatalf("recovery mdf check --full failed: code=%d stderr=%q", okCode, okErr)
		}
	})

	// N-C5: Merge conflict + shallow clone missing merge-base -> ERR_MERGE_CONFLICT / ERR_SHALLOW_HISTORY -> recovers.
	t.Run("N-C5 merge conflict and shallow clone recover", func(t *testing.T) {
		t.Parallel()
		// 5a: Merge conflict
		repo := testutil.InitTempGitRepo(t)
		runGitE2E(t, repo, "branch", "-M", "v4")
		runGitE2E(t, repo, "checkout", "-b", "feat/conf")
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# ours\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitE2E(t, repo, "commit", "-am", "ours")
		runGitE2E(t, repo, "checkout", "v4")
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# theirs\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitE2E(t, repo, "commit", "-am", "theirs")
		runGitE2E(t, repo, "checkout", "feat/conf")
		mergeCmd := exec.Command("git", "merge", "v4")
		mergeCmd.Dir = repo
		_ = mergeCmd.Run()

		before := testutil.SnapshotDir(t, repo)
		code, stdout, stderr := runCLI(t, bin, repo, "check")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrMergeConflict)
		testutil.AssertRepoUnchanged(t, repo, before)

		runGitE2E(t, repo, "checkout", "--ours", "README.md")
		runGitE2E(t, repo, "add", "README.md")
		okCode, _, okErr := runCLI(t, bin, repo, "check", "--against", "v4")
		if okCode != 0 || okErr != "" {
			t.Fatalf("recovery after conflict resolve failed: code=%d stderr=%q", okCode, okErr)
		}

		// 5b: Shallow clone via local file:// origin remote
		origin := testutil.InitTempGitRepo(t)
		runGitE2E(t, origin, "branch", "-M", "v4")
		runGitE2E(t, origin, "checkout", "-b", "feat")
		for i := 0; i < 3; i++ {
			if err := os.WriteFile(filepath.Join(origin, "README.md"), []byte("# "+strings.Repeat("f", i+2)+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGitE2E(t, origin, "commit", "-am", "f")
		}
		runGitE2E(t, origin, "checkout", "v4")
		for i := 0; i < 3; i++ {
			if err := os.WriteFile(filepath.Join(origin, "v.txt"), []byte(strings.Repeat("v", i+2)+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGitE2E(t, origin, "add", ".")
			runGitE2E(t, origin, "commit", "-m", "v")
		}
		shallow := filepath.Join(t.TempDir(), "shallow")
		runGitE2E(t, filepath.Dir(shallow), "clone", "--depth=1", "--no-single-branch", "file://"+origin, shallow)
		runGitE2E(t, shallow, "checkout", "feat")

		beforeSh := testutil.SnapshotDir(t, shallow)
		code, stdout, stderr = runCLI(t, bin, shallow, "check", "--against", "origin/v4")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrShallowHistory)
		testutil.AssertRepoUnchanged(t, shallow, beforeSh)

		runGitE2E(t, shallow, "fetch", "--unshallow")
		okCode, _, okErr = runCLI(t, bin, shallow, "check", "--against", "origin/v4")
		if okCode != 0 || okErr != "" {
			t.Fatalf("recovery after unshallow failed: code=%d stderr=%q", okCode, okErr)
		}
	})

	// N-C6: All 7 business rule violations + branch deletion dead link -> ERR_CHECK_FAILED exit 1 + zero writes -> in-place recovery to exit 0!
	t.Run("N-C6 all 7 check rules and deletion dead link recover in place", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGitE2E(t, repo, "branch", "-M", "v4")

		write := func(rel, content string) {
			t.Helper()
			full := filepath.Join(repo, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		// Seed clean baseline on v4.
		write(".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - internal\nfact_roots:\n  - docs/system\nmodules:\n  auth:\n    path: internal/auth\n")
		write("internal/auth/login.go", "package auth\n")
		write("docs/system/auth.md", "---\ntracks:\n  - internal/auth/**\n---\n# Auth\nSee [login](../../internal/auth/login.go) and [ci](../../.github/workflows/ci.yml).\n")
		write(".github/workflows/ci.yml", "name: ci\n")
		write("GLOSSARY.md", "# Glossary\n")
		write("AGENTS.md", "# Agents\nSee [glossary](GLOSSARY.md).\n")
		write("README.md", "# Repo\nSee [glossary](GLOSSARY.md) and [assets](assets).\n")
		write("assets/logo.txt", "logo\n")
		write("CHANGELOG.md", "# Changelog\n\n## Unreleased\n\n- Seed.\n")
		runGitE2E(t, repo, "add", ".")
		runGitE2E(t, repo, "commit", "-m", "seed clean v4")

		// Create delivery branch injecting all 7 rule violations + deletion dead links.
		runGitE2E(t, repo, "checkout", "-b", "feat/nc6")
		write(".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - internal\nfact_roots:\n  - docs/system\nmodules:\n  auth:\n    path: internal/auth\n  missingdoc:\n    path: internal/missingdoc\n    docs:\n      - docs/system/missing.md\n")
		write("internal/missingdoc/m.go", "package missingdoc\n")
		write("internal/authz/p.go", "package authz\n") // unowned_source (auth must NOT swallow authz!)
		write("docs/system/auth.md", "---\ntracks: []\n---\n# Auth\n[dead](../../internal/nope.go)\n")
		write("docs/system/stray.md", "# Stray\n") // orphan_fact_doc (README/AGENTS must NOT be reported!)
		write("CHANGELOG.md", "# Changelog\n\n## v1.0.0\n\n- First\n\n## 1.0.0\n\n- Duplicate after stripping v\n")
		if err := os.Remove(filepath.Join(repo, "GLOSSARY.md")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(repo, ".github", "workflows", "ci.yml")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(repo, "assets", "logo.txt")); err != nil {
			t.Fatal(err)
		}

		before := testutil.SnapshotDir(t, repo)
		code, stdout, stderr := runCLI(t, bin, repo, "check", "--full")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrCheckFailed)
		testutil.AssertRepoUnchanged(t, repo, before)

		for _, wantRule := range []string{
			"[config.missing_ref]",
			"[unowned_source]",
			"[undocumented_module]",
			"[tracks.empty]",
			"[orphan_fact_doc]",
			"[dead_link]",
			"[changelog.invalid]",
		} {
			if !strings.Contains(stderr, wantRule) {
				t.Errorf("stderr missing expected rule %s:\n%s", wantRule, stderr)
			}
		}
		if strings.Contains(stderr, "[orphan_fact_doc] README.md") || strings.Contains(stderr, "[orphan_fact_doc] AGENTS.md") {
			t.Errorf("ordinary markdown README.md/AGENTS.md must never trigger orphan_fact_doc:\n%s", stderr)
		}

		// Branch mode must also catch the deletion dead links on unchanged AGENTS.md & README.md (GLOSSARY.md + emptied assets dir).
		codeBr, stdoutBr, stderrBr := runCLI(t, bin, repo, "check")
		testutil.AssertExitErrCode(t, codeBr, stdoutBr, stderrBr, 1, errcode.ErrCheckFailed)
		testutil.AssertRepoUnchanged(t, repo, before)
		if !strings.Contains(stderrBr, "[dead_link] AGENTS.md:") || !strings.Contains(stderrBr, "[dead_link] README.md:") {
			t.Errorf("branch check must catch deletion dead links on unchanged AGENTS.md and README.md:\n%s", stderrBr)
		}

		// Paired in-place recovery: fix all 7 issues & restore deleted targets.
		write(".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - internal\nfact_roots:\n  - docs/system\nmodules:\n  auth:\n    path: internal/auth\n  authz:\n    path: internal/authz\n  missingdoc:\n    path: internal/missingdoc\n    docs:\n      - docs/system/missingdoc.md\n")
		write("docs/system/auth.md", "---\ntracks:\n  - internal/auth/**\n---\n# Auth\nSee [login](../../internal/auth/login.go) and [ci](../../.github/workflows/ci.yml).\n")
		write("docs/system/authz.md", "# Authz\nSee [policy](../../internal/authz/p.go).\n")
		write("docs/system/missingdoc.md", "# MissingDoc\nSee [m](../../internal/missingdoc/m.go).\n")
		if err := os.Remove(filepath.Join(repo, "docs", "system", "stray.md")); err != nil {
			t.Fatal(err)
		}
		write("CHANGELOG.md", "# Changelog\n\n## Unreleased\n\n- Fixed.\n\n## v1.0.0\n\n- First\n")
		write("GLOSSARY.md", "# Glossary\n")
		write(".github/workflows/ci.yml", "name: ci\n")
		write("assets/logo.txt", "logo\n")

		snapClean := testutil.SnapshotDir(t, repo)
		for _, okArgs := range [][]string{{"check"}, {"check", "--full"}, {"validate"}} {
			okCode, okOut, okErr := runCLI(t, bin, repo, okArgs...)
			if okCode != 0 || okErr != "" {
				t.Fatalf("recovery mdf %v failed: code=%d stderr=%q", okArgs, okCode, okErr)
			}
			var env checkCLIEnvelope
			if err := json.Unmarshal([]byte(okOut), &env); err != nil {
				t.Fatalf("unmarshal recovery %v: %v", okArgs, err)
			}
			if !env.OK || len(env.Data.Findings) != 0 {
				t.Fatalf("expected 0 findings after recovery, got %+v", env)
			}
			testutil.AssertRepoUnchanged(t, repo, snapClean)
		}
	})
}

func TestE2EReleaseCheckExtendedEdgeCases(t *testing.T) {
	testutil.RequireReleaseTier(t)
	t.Parallel()
	bin := buildStaticBinary(t)
	repo := testutil.InitTempGitRepo(t)
	runGitE2E(t, repo, "branch", "-M", "v4")
	before := testutil.SnapshotDir(t, repo)

	for _, badArgs := range [][]string{
		{"check", "--against=bad ref"},
		{"validate", "--against", "-v4"},
		{"validate", "extra-arg"},
	} {
		code, stdout, stderr := runCLI(t, bin, repo, badArgs...)
		testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrInvalidUsage)
		testutil.AssertRepoUnchanged(t, repo, before)
	}
}

func TestGitDistSourceAndIgnoredArtifactsPaired(t *testing.T) {
	t.Parallel()
	repo := testutil.InitTempGitRepo(t)
	runGitStatusTest(t, repo, "branch", "-M", "v4")

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg := "trunk: v4\nmerge_mode: local\nsource_roots: [pkg]\nfact_roots: [docs/system]\nmodules:\n  dist:\n    path: pkg/dist\n  a:\n    path: pkg/a\n"
	writeFile(".mdf/config.yaml", cfg)
	writeFile(".gitignore", "/dist/\npkg/a/ignored-dist/\n")
	writeFile("pkg/dist/f.go", "package dist\n")
	writeFile("pkg/a/dist/out.go", "package dist\n")
	writeFile("docs/system/dist.md", "# Dist\n")
	writeFile("docs/system/a.md", "# A\n")
	runGitStatusTest(t, repo, "add", ".")
	runGitStatusTest(t, repo, "commit", "-m", "chore: init")
	runGitStatusTest(t, repo, "checkout", "-b", "feat/dist-e2e")

	runInProc := func(args ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		ctx := &Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo, Registry: defaultRegistry}
		cmd, ok := defaultRegistry.Lookup(args[0])
		if !ok {
			t.Fatalf("unknown command %q", args[0])
		}
		if err := cmd.Run(ctx, args[1:]); err != nil {
			return writeError(&errBuf, err), out.String(), errBuf.String()
		}
		return 0, out.String(), errBuf.String()
	}

	// 1) Real .gitignore build artifacts MUST NOT enter check/fa/status.
	writeFile("dist/bundle.js", "console.log('ignored');\n")
	writeFile("pkg/a/ignored-dist/bundle.js", "console.log('ignored');\n")
	code, out, errStr := runInProc("check")
	if code != 0 || errStr != "" {
		t.Fatalf("check with ignored artifacts failed: rc=%d err=%s", code, errStr)
	}
	var ckEnv checkCLIEnvelope
	if err := json.Unmarshal([]byte(out), &ckEnv); err != nil || !ckEnv.Data.EmptyScope {
		t.Fatalf("expected empty check scope for gitignored dist artifacts, got err=%v data=%+v", err, ckEnv.Data)
	}
	fCodeIg, fOutIg, fErrIg := runInProc("fa")
	if fCodeIg != 0 || fErrIg != "" || !strings.Contains(fOutIg, `"empty_scope": true`) {
		t.Fatalf("expected empty fa scope for gitignored dist artifacts, rc=%d err=%s out=%s", fCodeIg, fErrIg, fOutIg)
	}

	// 2) Tracked pkg/dist/f.go & pkg/a/dist/out.go changes across W and H -> check, fa & status aligned.
	writeFile("pkg/dist/f.go", "package dist\nvar V = 1\n")
	writeFile("pkg/a/dist/out.go", "package dist\nvar W = 2\n")
	for _, phase := range []string{"W", "H"} {
		if phase == "H" {
			runGitStatusTest(t, repo, "add", "pkg/dist/f.go", "pkg/a/dist/out.go")
			runGitStatusTest(t, repo, "commit", "-m", "feat: edit dist sources")
		}
		sCode, sOut, sErr := runInProc("status")
		if sCode != 0 || sErr != "" {
			t.Fatalf("%s status failed: rc=%d err=%s", phase, sCode, sErr)
		}
		var stEnv struct {
			Data struct {
				Scope struct {
					Worktree struct {
						Check struct {
							EmptyScope bool `json:"empty_scope"`
						} `json:"check"`
						Fact struct {
							EmptyScope bool `json:"empty_scope"`
						} `json:"fact"`
					} `json:"worktree"`
					Head struct {
						Check struct {
							EmptyScope bool `json:"empty_scope"`
						} `json:"check"`
						Fact struct {
							EmptyScope bool `json:"empty_scope"`
						} `json:"fact"`
					} `json:"head"`
				} `json:"scope"`
				Route struct {
					Fact struct {
						Status string `json:"status"`
					} `json:"fact"`
				} `json:"route"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(sOut), &stEnv); err != nil {
			t.Fatalf("%s status json error: %v", phase, err)
		}
		if stEnv.Data.Scope.Worktree.Check.EmptyScope || stEnv.Data.Scope.Worktree.Fact.EmptyScope || stEnv.Data.Route.Fact.Status != "pending" {
			t.Fatalf("%s status mismatch: %+v", phase, stEnv.Data)
		}
		if phase == "H" && (stEnv.Data.Scope.Head.Check.EmptyScope || stEnv.Data.Scope.Head.Fact.EmptyScope) {
			t.Fatalf("H status head scope must be non-empty: %+v", stEnv.Data.Scope.Head)
		}

		cCode, cOut, cErr := runInProc("check")
		if cCode != 0 || cErr != "" {
			t.Fatalf("%s check failed: rc=%d err=%s", phase, cCode, cErr)
		}
		var rep checkCLIEnvelope
		if err := json.Unmarshal([]byte(cOut), &rep); err != nil || rep.Data.EmptyScope || rep.Data.SourcesCount != 2 {
			t.Fatalf("%s check expected EmptyScope=false SourcesCount=2, got err=%v data=%+v", phase, err, rep.Data)
		}

		faArgs := []string{"fa"}
		if phase == "H" {
			faArgs = []string{"fa", "--candidate", "head"}
		}
		fCode, fOut, fErr := runInProc(faArgs...)
		if fCode != 0 || fErr != "" {
			t.Fatalf("%s fa failed: rc=%d err=%s", phase, fCode, fErr)
		}
		var faEnv struct {
			Data struct {
				Status          string   `json:"status"`
				EmptyScope      bool     `json:"empty_scope"`
				ImpactedSources []string `json:"impacted_sources"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(fOut), &faEnv); err != nil || faEnv.Data.EmptyScope || faEnv.Data.Status != "needs_audit" || len(faEnv.Data.ImpactedSources) != 2 {
			t.Fatalf("%s fa expected needs_audit with 2 impacted sources, got err=%v data=%+v", phase, err, faEnv.Data)
		}
	}

	// 3) #103 paired negative: unowned tracked pkg/wild/dist/u.go fails check with ERR_CHECK_FAILED,
	//    stdout == "", repo unchanged, then recovers cleanly after removing/owning it.
	writeFile("pkg/wild/dist/u.go", "package dist\nvar Wild = 1\n")
	before := testutil.SnapshotDir(t, repo)
	uCode, uOut, uErr := runInProc("check")
	testutil.AssertExitErrCode(t, uCode, uOut, uErr, 1, errcode.ErrCheckFailed)
	if !strings.Contains(uErr, "unowned_source") {
		t.Fatalf("expected unowned_source in stderr, got: %s", uErr)
	}
	testutil.AssertRepoUnchanged(t, repo, before)

	if err := os.Remove(filepath.Join(repo, "pkg", "wild", "dist", "u.go")); err != nil {
		t.Fatal(err)
	}
	recCode, recOut, recErr := runInProc("check")
	if recCode != 0 || recErr != "" {
		t.Fatalf("recovery check failed: rc=%d err=%s", recCode, recErr)
	}
	var recEnv checkCLIEnvelope
	if err := json.Unmarshal([]byte(recOut), &recEnv); err != nil || recEnv.Data.EmptyScope {
		t.Fatalf("recovery check expected non-empty pass, got err=%v data=%+v", err, recEnv.Data)
	}
}

func TestGitCheckImpactRootsAndAnchorPairedE2E(t *testing.T) {
	t.Parallel()

	newInProc := func(t *testing.T, repo string) func(args ...string) (int, string, string) {
		t.Helper()
		return func(args ...string) (int, string, string) {
			t.Helper()
			var out, errBuf bytes.Buffer
			ctx := &Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo, Registry: defaultRegistry}
			cmd, ok := defaultRegistry.Lookup(args[0])
			if !ok {
				t.Fatalf("unknown command %q", args[0])
			}
			if err := cmd.Run(ctx, args[1:]); err != nil {
				return writeError(&errBuf, err), out.String(), errBuf.String()
			}
			return 0, out.String(), errBuf.String()
		}
	}

	writeFile := func(t *testing.T, repo, rel, content string) {
		t.Helper()
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	baseCfg := "trunk: v4\nmerge_mode: local\nsource_roots: [pkg]\nfact_roots: [docs/system]\nmodules:\n" +
		"  a:\n    path: pkg/a\n    test_cmd: \"true\"\n" +
		"  b:\n    path: pkg/b\n    test_cmd: \"true\"\n"

	seedRepo := func(t *testing.T, cfg, readme string, extra map[string]string) string {
		t.Helper()
		repo := testutil.InitTempGitRepo(t)
		runGitStatusTest(t, repo, "branch", "-M", "v4")
		writeFile(t, repo, ".mdf/config.yaml", cfg)
		writeFile(t, repo, "pkg/a/f.go", "package a\n")
		writeFile(t, repo, "pkg/b/f.go", "package b\n")
		writeFile(t, repo, "docs/system/a.md", "# a\n")
		writeFile(t, repo, "docs/system/b.md", "# b\n")
		writeFile(t, repo, "other/z.md", "# Other\n\n[track](../pkg/a/f.go)\n")
		writeFile(t, repo, "docs/guide.md", "# Old\n")
		writeFile(t, repo, "README.md", readme)
		for k, v := range extra {
			writeFile(t, repo, k, v)
		}
		runGitStatusTest(t, repo, "add", ".")
		runGitStatusTest(t, repo, "commit", "-m", "chore: seed")
		runGitStatusTest(t, repo, "checkout", "-b", "feat/impact")
		return repo
	}

	// Item 23: fact_roots change losing module doc association across W, H, fa --record-clean, merge --dry-run,
	// with historical undocumented_module isolation and paired recovery.
	t.Run("item23_fact_roots_loss_wh_and_recovery", func(t *testing.T) {
		t.Parallel()
		cfgWithHist := baseCfg + "  legacy:\n    path: pkg/legacy\n    test_cmd: \"true\"\n"
		repo := seedRepo(t, cfgWithHist, "[t](docs/guide.md#old)\n", map[string]string{"pkg/legacy/f.go": "package legacy\n"})
		run := newInProc(t, repo)

		// Uncommitted W edit.
		writeFile(t, repo, ".mdf/config.yaml", strings.ReplaceAll(cfgWithHist, "docs/system", "other"))
		snapW := testutil.SnapshotDir(t, repo)
		rc, out, errStr := run("check")
		testutil.AssertExitErrCode(t, rc, out, errStr, 1, errcode.ErrCheckFailed)
		if !strings.Contains(errStr, "[undocumented_module] pkg/a:0:") || !strings.Contains(errStr, "[undocumented_module] pkg/b:0:") || strings.Contains(errStr, "pkg/legacy") {
			t.Fatalf("W check mismatch: %s", errStr)
		}
		testutil.AssertRepoUnchanged(t, repo, snapW)

		// Commit to H and complete verify/cr; fa --record-clean must also fail check with zero writes.
		runGitStatusTest(t, repo, "add", ".mdf/config.yaml")
		runGitStatusTest(t, repo, "commit", "-m", "chore: change fact_roots")
		if rc, _, errStr := run("verify"); rc != 0 || errStr != "" {
			t.Fatalf("verify failed: rc=%d err=%s", rc, errStr)
		}
		rcCR, outCR, errCR := run("cr")
		if rcCR != 0 || errCR != "" {
			t.Fatalf("cr failed: rc=%d err=%s", rcCR, errCR)
		}
		var crEnv struct {
			Data struct {
				CodeDigest string `json:"code_digest"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(outCR), &crEnv); err != nil || crEnv.Data.CodeDigest == "" {
			t.Fatalf("parse cr digest failed: err=%v out=%s", err, outCR)
		}
		recPath := filepath.Join(t.TempDir(), "rec.json")
		if err := os.WriteFile(recPath, []byte(`{"code_digest":"`+crEnv.Data.CodeDigest+`","findings":[]}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if rc, _, errStr := run("cr", "--record", recPath); rc != 0 || errStr != "" {
			t.Fatalf("cr --record failed: rc=%d err=%s", rc, errStr)
		}

		snapFA := testutil.SnapshotDir(t, repo)
		rcFA, outFA, errFA := run("fa", "--record-clean")
		testutil.AssertExitErrCode(t, rcFA, outFA, errFA, 1, errcode.ErrCheckFailed)
		testutil.AssertRepoUnchanged(t, repo, snapFA)

		// Satisfy StageFact via !sudo so merge --dry-run directly executes H final check.
		if rc, _, errStr := run("next", "--sudo", "test-h-final-check"); rc != 0 || errStr != "" {
			t.Fatalf("next --sudo failed: rc=%d err=%s", rc, errStr)
		}
		snapDry := testutil.SnapshotDir(t, repo)
		rcM, outM, errM := run("merge", "--dry-run")
		testutil.AssertExitErrCode(t, rcM, outM, errM, 1, errcode.ErrCheckFailed)
		if !strings.Contains(errM, "[undocumented_module] pkg/a:0:") || !strings.Contains(errM, "[undocumented_module] pkg/b:0:") || strings.Contains(errM, "pkg/legacy") {
			t.Fatalf("merge --dry-run H final check mismatch: %s", errM)
		}
		testutil.AssertRepoUnchanged(t, repo, snapDry)

		// W-only revert passes W check while H merge --dry-run still fails (W/H isolation).
		writeFile(t, repo, ".mdf/config.yaml", cfgWithHist)
		if rc, _, errStr := run("check"); rc != 0 || errStr != "" {
			t.Fatalf("W-reverted check should pass, got rc=%d err=%s", rc, errStr)
		}
		rcM2, outM2, errM2 := run("merge", "--dry-run")
		testutil.AssertExitErrCode(t, rcM2, outM2, errM2, 1, errcode.ErrCheckFailed)

		// Committed recovery with explicit docs/docs:none -> check & merge --dry-run recover cleanly.
		fixedCfg := "trunk: v4\nmerge_mode: local\nsource_roots: [pkg]\nfact_roots: [other]\nmodules:\n" +
			"  a:\n    path: pkg/a\n    docs: [other/z.md]\n    test_cmd: \"true\"\n" +
			"  b:\n    path: pkg/b\n    docs: none\n    test_cmd: \"true\"\n" +
			"  legacy:\n    path: pkg/legacy\n    test_cmd: \"true\"\n"
		writeFile(t, repo, ".mdf/config.yaml", fixedCfg)
		runGitStatusTest(t, repo, "add", ".mdf/config.yaml")
		runGitStatusTest(t, repo, "commit", "-m", "fix: restore module docs")
		if rc, _, errStr := run("check"); rc != 0 || errStr != "" {
			t.Fatalf("recovered branch check failed: rc=%d err=%s", rc, errStr)
		}
		if rc, _, errStr := run("verify"); rc != 0 || errStr != "" {
			t.Fatalf("recovered verify failed: rc=%d err=%s", rc, errStr)
		}
		_, outCR2, _ := run("cr")
		if err := json.Unmarshal([]byte(outCR2), &crEnv); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(recPath, []byte(`{"code_digest":"`+crEnv.Data.CodeDigest+`","findings":[]}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if rc, _, errStr := run("cr", "--record", recPath); rc != 0 || errStr != "" {
			t.Fatalf("recovered cr --record failed: rc=%d err=%s", rc, errStr)
		}
		if rc, _, errStr := run("fa", "--record-clean"); rc != 0 || errStr != "" {
			t.Fatalf("recovered fa --record-clean failed: rc=%d err=%s", rc, errStr)
		}
		snapRec := testutil.SnapshotDir(t, repo)
		rcRec, outRec, errRec := run("merge", "--dry-run")
		if rcRec != 0 || errRec != "" || !strings.Contains(outRec, `"status": "dry_run"`) {
			t.Fatalf("recovered merge --dry-run failed: rc=%d err=%s out=%s", rcRec, errRec, outRec)
		}
		testutil.AssertRepoUnchanged(t, repo, snapRec)
	})

	// Item 24: renamed heading breaks unchanged README anchor link while isolating historical dead links,
	// preserving doc hard isolation and W/H isolation, and recovering in place.
	t.Run("item24_anchor_breakage_stale_isolation_and_recovery", func(t *testing.T) {
		t.Parallel()
		repo := seedRepo(t, baseCfg, "[t](docs/guide.md#old)\n[broken](missing.md)\n[oldbad](docs/guide.md#never)\n", nil)
		run := newInProc(t, repo)

		// Uncommitted W edit.
		writeFile(t, repo, "docs/guide.md", "# New\n")
		snapW := testutil.SnapshotDir(t, repo)
		rcW, outW, errW := run("check")
		testutil.AssertExitErrCode(t, rcW, outW, errW, 1, errcode.ErrCheckFailed)
		if !strings.Contains(errW, "1 check finding(s)") || !strings.Contains(errW, "[dead_link] README.md:1:") ||
			strings.Contains(errW, "missing.md") || strings.Contains(errW, "#never") {
			t.Fatalf("W anchor check mismatch: %s", errW)
		}
		testutil.AssertRepoUnchanged(t, repo, snapW)

		// Commit to H -> doc hard isolation preserved (verify/cr/fa empty), check & merge --dry-run both reject!
		runGitStatusTest(t, repo, "add", "docs/guide.md")
		runGitStatusTest(t, repo, "commit", "-m", "docs: rename heading")
		for _, isoCmd := range [][]string{{"verify"}, {"cr"}, {"fa"}} {
			rcI, outI, errI := run(isoCmd...)
			if rcI != 0 || errI != "" || !strings.Contains(outI, `"empty_scope": true`) {
				t.Fatalf("doc hard isolation violated on %v: rc=%d err=%s out=%s", isoCmd, rcI, errI, outI)
			}
		}

		snapH := testutil.SnapshotDir(t, repo)
		rcH, outH, errH := run("check")
		testutil.AssertExitErrCode(t, rcH, outH, errH, 1, errcode.ErrCheckFailed)
		if !strings.Contains(errH, "1 check finding(s)") || !strings.Contains(errH, "[dead_link] README.md:1:") ||
			strings.Contains(errH, "missing.md") || strings.Contains(errH, "#never") {
			t.Fatalf("H anchor check mismatch: %s", errH)
		}
		testutil.AssertRepoUnchanged(t, repo, snapH)

		rcM, outM, errM := run("merge", "--dry-run")
		testutil.AssertExitErrCode(t, rcM, outM, errM, 1, errcode.ErrCheckFailed)
		if !strings.Contains(errM, "1 finding(s)") || !strings.Contains(errM, "[dead_link] README.md:1:") ||
			strings.Contains(errM, "missing.md") || strings.Contains(errM, "#never") {
			t.Fatalf("H merge --dry-run anchor check mismatch: %s", errM)
		}
		testutil.AssertRepoUnchanged(t, repo, snapH)

		// W-only restore passes W check while H merge --dry-run stays blocked!
		writeFile(t, repo, "docs/guide.md", "# Old\n")
		if rc, _, errStr := run("check"); rc != 0 || errStr != "" {
			t.Fatalf("W-restored check failed: rc=%d err=%s", rc, errStr)
		}
		rcM2, outM2, errM2 := run("merge", "--dry-run")
		testutil.AssertExitErrCode(t, rcM2, outM2, errM2, 1, errcode.ErrCheckFailed)

		// Committed recovery keeping non-empty doc diff -> branch check & merge --dry-run pass even with historical debt!
		writeFile(t, repo, "docs/guide.md", "# Old\n\n## Added\n\nProse.\n")
		runGitStatusTest(t, repo, "add", "docs/guide.md")
		runGitStatusTest(t, repo, "commit", "-m", "docs: restore heading")
		snapRec := testutil.SnapshotDir(t, repo)
		if rc, out, errStr := run("check"); rc != 0 || errStr != "" || !strings.Contains(out, `"empty_scope": false`) {
			t.Fatalf("recovered branch check failed: rc=%d err=%s out=%s", rc, errStr, out)
		}
		if rc, out, errStr := run("merge", "--dry-run"); rc != 0 || errStr != "" || !strings.Contains(out, `"status": "dry_run"`) {
			t.Fatalf("recovered merge --dry-run failed: rc=%d err=%s out=%s", rc, errStr, out)
		}
		testutil.AssertRepoUnchanged(t, repo, snapRec)
	})

	// HTML <a id>/<a name> anchors: full/branch pass for valid anchors, reject deleted anchor on unchanged doc with zero side effects, and recover.
	t.Run("html_anchor_deletion_breaks_unchanged_doc_and_recovers", func(t *testing.T) {
		t.Parallel()
		repo := seedRepo(
			t,
			baseCfg,
			"[row](docs/guide.md#row-id)\n[list](docs/guide.md#list-name)\n[atx](docs/guide.md#old)\n",
			nil,
		)
		writeFile(t, repo, "docs/guide.md", "# Old\n\n| <a id=\"row-id\"></a>Row |\n- <a name=\"list-name\"></a>Item\n<!-- <a id=\"cmt-id\"></a> -->\n")
		runGitStatusTest(t, repo, "add", "docs/guide.md")
		runGitStatusTest(t, repo, "commit", "--amend", "--no-edit")
		runGitStatusTest(t, repo, "checkout", "-b", "feat/html-anchor-check")
		run := newInProc(t, repo)

		if rc, _, errStr := run("check", "--full"); rc != 0 || errStr != "" {
			t.Fatalf("valid HTML anchor check --full failed: rc=%d err=%s", rc, errStr)
		}

		// Delete <a id="row-id"> in W -> branch & full check both fail with ERR_CHECK_FAILED, stdout=="", zero repo side effects.
		writeFile(t, repo, "docs/guide.md", "# Old\n\n| Row |\n- <a name=\"list-name\"></a>Item\n<!-- <a id=\"cmt-id\"></a> -->\n")
		snapFail := testutil.SnapshotDir(t, repo)
		rcB, outB, errB := run("check", "--against", "v4")
		testutil.AssertExitErrCode(t, rcB, outB, errB, 1, errcode.ErrCheckFailed)
		if !strings.Contains(errB, "[dead_link] README.md:1:") || !strings.Contains(errB, "#row-id") {
			t.Fatalf("expected README.md:1 #row-id dead_link, got: %s", errB)
		}
		rcF, outF, errF := run("check", "--full")
		testutil.AssertExitErrCode(t, rcF, outF, errF, 1, errcode.ErrCheckFailed)
		if !strings.Contains(errF, "#row-id") {
			t.Fatalf("expected check --full #row-id dead_link, got: %s", errF)
		}
		testutil.AssertRepoUnchanged(t, repo, snapFail)

		// Paired recovery: restore <a id="row-id"> -> both branch & full checks pass.
		writeFile(t, repo, "docs/guide.md", "# Old\n\n| <a id=\"row-id\"></a>Row |\n- <a name=\"list-name\"></a>Item\n<!-- <a id=\"cmt-id\"></a> -->\n\nNote.\n")
		snapRec := testutil.SnapshotDir(t, repo)
		if rc, _, errStr := run("check", "--against", "v4"); rc != 0 || errStr != "" {
			t.Fatalf("recovered branch check failed: rc=%d err=%s", rc, errStr)
		}
		if rc, _, errStr := run("check", "--full"); rc != 0 || errStr != "" {
			t.Fatalf("recovered full check failed: rc=%d err=%s", rc, errStr)
		}
		testutil.AssertRepoUnchanged(t, repo, snapRec)
	})
}

func TestGitCheckExplicitAgainstTargetNotFoundAndAngleBracketSpaces(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)
	repo := testutil.InitTempGitRepo(t)
	runGitE2E(t, repo, "branch", "-M", "v4")
	writeFile := func(rel, body string) {
		t.Helper()
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n")
	writeFile("pkg/a/my file.go", "package a\n")
	writeFile("docs/system/a/my spec.md", "# Spec\n")
	writeFile("docs/system/a/overview.md", "# Module A\nSee [spec](<my spec.md>) and [code](<../../../pkg/a/my file.go>).\n")
	runGitE2E(t, repo, "add", ".")
	runGitE2E(t, repo, "commit", "-m", "base")
	runGitE2E(t, repo, "checkout", "-b", "feat/space-link")

	// 1) Valid CommonMark angle-bracket links with spaces pass check --full without false dead_link / orphan_fact_doc.
	before := testutil.SnapshotDir(t, repo)
	code, _, stderr := runCLI(t, bin, repo, "check", "--full")
	if code != 0 || stderr != "" {
		t.Fatalf("valid angle-bracket space links must pass check --full: code=%d stderr=%q", code, stderr)
	}
	testutil.AssertRepoUnchanged(t, repo, before)

	// 2) #103 paired negative: explicit --against nonexistent MUST fail ERR_TARGET_NOT_FOUND with zero side effects.
	for _, args := range [][]string{
		{"check", "--against", "nonexistent"},
		{"validate", "--against", "nonexistent"},
	} {
		c, out, errS := runCLI(t, bin, repo, args...)
		testutil.AssertExitErrCode(t, c, out, errS, 1, errcode.ErrTargetNotFound)
		testutil.AssertRepoUnchanged(t, repo, before)
	}

	// Paired recovery with valid --against v4 passes.
	code, _, stderr = runCLI(t, bin, repo, "check", "--against", "v4")
	if code != 0 || stderr != "" {
		t.Fatalf("recovery check --against v4 failed: code=%d stderr=%q", code, stderr)
	}
	testutil.AssertRepoUnchanged(t, repo, before)

	// 3) Deleting linked space-named file breaks unchanged overview.md with exact full path, and restores cleanly.
	if err := os.Remove(filepath.Join(repo, "docs", "system", "a", "my spec.md")); err != nil {
		t.Fatal(err)
	}
	beforeDel := testutil.SnapshotDir(t, repo)
	code, out, stderr := runCLI(t, bin, repo, "check", "--against", "v4")
	testutil.AssertExitErrCode(t, code, out, stderr, 1, errcode.ErrCheckFailed)
	if !strings.Contains(stderr, "docs/system/a/my spec.md") {
		t.Fatalf("expected full un-truncated deleted path in stderr, got: %q", stderr)
	}
	testutil.AssertRepoUnchanged(t, repo, beforeDel)

	writeFile("docs/system/a/my spec.md", "# Spec\n")
	code, _, stderr = runCLI(t, bin, repo, "check", "--against", "v4")
	if code != 0 || stderr != "" {
		t.Fatalf("recovery after restoring my spec.md failed: code=%d stderr=%q", code, stderr)
	}
}

func TestGitCheckThirdPartyAgentSkillExclusionAndRecovery(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)
	repo := testutil.InitTempGitRepo(t)
	runGitE2E(t, repo, "branch", "-M", "v4")
	writeFile := func(rel, body string) {
		t.Helper()
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	baseCfg := "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n"
	writeFile(".mdf/config.yaml", baseCfg)
	writeFile("pkg/a/a.go", "package a\n")
	writeFile("docs/system/a/overview.md", "# Module A\nSee [code](../../../pkg/a/a.go) and [vendor](../../../.agents/skills/vendor-demo/SKILL.md#api).\n")
	writeFile(".agents/skills/vendor-demo/SKILL.md", "# Vendor\n\n## API\n\n[Guide](missing.md)\n")
	runGitE2E(t, repo, "add", ".")
	runGitE2E(t, repo, "commit", "-m", "chore: baseline with unmanaged vendor skill")
	runGitE2E(t, repo, "checkout", "-b", "feat/vendor-check")

	// 1) Baseline check --full and check pass with unmanaged vendor dead link.
	before := testutil.SnapshotDir(t, repo)
	for _, args := range [][]string{{"check", "--full"}, {"check", "--against", "v4"}} {
		code, _, stderr := runCLI(t, bin, repo, args...)
		if code != 0 || stderr != "" {
			t.Fatalf("%v must pass: code=%d stderr=%q", args, code, stderr)
		}
		testutil.AssertRepoUnchanged(t, repo, before)
	}

	// 2) Branch ONLY deletes ## API heading in unmanaged vendor SKILL.md -> project inbound dead_link only.
	writeFile(".agents/skills/vendor-demo/SKILL.md", "# Vendor\n\n## Gone\n\n[Guide](missing.md)\n")
	beforeHeadDel := testutil.SnapshotDir(t, repo)
	code, out, stderr := runCLI(t, bin, repo, "check", "--against", "v4")
	testutil.AssertExitErrCode(t, code, out, stderr, 1, errcode.ErrCheckFailed)
	if !strings.Contains(stderr, "docs/system/a/overview.md") || strings.Contains(stderr, "missing.md") {
		t.Fatalf("expected only inbound anchor dead_link on overview.md, got stderr=%q", stderr)
	}
	testutil.AssertRepoUnchanged(t, repo, beforeHeadDel)
	writeFile(".agents/skills/vendor-demo/SKILL.md", "# Vendor\n\n## API\n\n[Guide](missing.md)\n")

	// 3) Config-only explicit adoption via fact_roots / module docs / contracts / review_rules fails and recovers.
	cfgs := []struct {
		name string
		yaml string
	}{
		{"fact_roots", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\n  - .agents/skills/vendor-demo\nmodules:\n  a:\n    path: pkg/a\n"},
		{"module_docs", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n    docs:\n      - docs/system/a/overview.md\n      - .agents/skills/vendor-demo/SKILL.md\n"},
		{"contracts", baseCfg + "contracts:\n  - .agents/skills/vendor-demo/SKILL.md\n"},
		{"review_rules", baseCfg + "review_rules:\n  - .agents/skills/vendor-demo/SKILL.md\n"},
	}
	for _, tc := range cfgs {
		writeFile(".mdf/config.yaml", tc.yaml)
		snap := testutil.SnapshotDir(t, repo)
		c, o, e := runCLI(t, bin, repo, "check", "--against", "v4")
		testutil.AssertExitErrCode(t, c, o, e, 1, errcode.ErrCheckFailed)
		if !strings.Contains(e, "[dead_link] .agents/skills/vendor-demo/SKILL.md:") {
			t.Fatalf("%s: expected dead_link on vendor SKILL.md, got stderr=%q", tc.name, e)
		}
		testutil.AssertRepoUnchanged(t, repo, snap)

		// Recovery by creating missing.md (with outbound fact link so fact_roots adoption does not trigger orphan_fact_doc).
		writeFile(".agents/skills/vendor-demo/missing.md", "# Guide\nSee [overview](../../../docs/system/a/overview.md).\n")
		rc, _, re := runCLI(t, bin, repo, "check", "--against", "v4")
		if rc != 0 || re != "" {
			t.Fatalf("%s: recovery check failed: rc=%d stderr=%q", tc.name, rc, re)
		}
		if err := os.Remove(filepath.Join(repo, ".agents/skills/vendor-demo/missing.md")); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(".mdf/config.yaml", baseCfg)

	// 4) MDF own thin entry pin mismatch & SKILL.md dead link still rejected.
	sum := strings.Repeat("a", 64)
	writeFile(".mdf/config.yaml", baseCfg+"mdf_version: \"4.0.1\"\nmdf_checksums_sha256: \""+sum+"\"\n")
	writeFile(".agents/skills/mdf/boot.sh", "#!/bin/sh\nMDF_VERSION=\"4.0.0\"\nMDF_CHECKSUMS_SHA256=\""+sum+"\"\n")
	writeFile(".agents/skills/mdf/agents/openai.yaml", "display_name: \"MDF\"\n")
	writeFile(".agents/skills/mdf/SKILL.md", "# MDF\n[Broken](gone.md)\n")
	snapPin := testutil.SnapshotDir(t, repo)
	c, o, e := runCLI(t, bin, repo, "check", "--full")
	testutil.AssertExitErrCode(t, c, o, e, 1, errcode.ErrPinMismatch)
	testutil.AssertRepoUnchanged(t, repo, snapPin)

	writeFile(".agents/skills/mdf/boot.sh", "#!/bin/sh\nMDF_VERSION=\"4.0.1\"\nMDF_CHECKSUMS_SHA256=\""+sum+"\"\n")
	snapSkill := testutil.SnapshotDir(t, repo)
	c, o, e = runCLI(t, bin, repo, "check", "--full")
	testutil.AssertExitErrCode(t, c, o, e, 1, errcode.ErrCheckFailed)
	if !strings.Contains(e, ".agents/skills/mdf/SKILL.md") {
		t.Fatalf("expected dead_link on .agents/skills/mdf/SKILL.md, got stderr=%q", e)
	}
	testutil.AssertRepoUnchanged(t, repo, snapSkill)

	writeFile(".agents/skills/mdf/SKILL.md", "# MDF\n")
	rc, _, re := runCLI(t, bin, repo, "check", "--full")
	if rc != 0 || re != "" {
		t.Fatalf("recovery after fixing MDF thin entry failed: rc=%d stderr=%q", rc, re)
	}
}

func TestGitCheckThirdPartySkillReviewFixes(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)

	// Case A: First-time config added (no config on v4) adopting existing vendor skill via fact_roots / contracts / review_rules.
	repoFirst := testutil.InitTempGitRepo(t)
	runGitE2E(t, repoFirst, "branch", "-M", "v4")
	writeRelFile(t, repoFirst, "pkg/a/a.go", "package a\n")
	writeRelFile(t, repoFirst, "docs/system/a/overview.md", "# A\nSee [code](../../../pkg/a/a.go) and [vendor](../../../.agents/skills/vendor-demo/SKILL.md).\n")
	writeRelFile(t, repoFirst, ".agents/skills/vendor-demo/SKILL.md", "# Vendor\n[Guide](missing.md)\n")
	runGitE2E(t, repoFirst, "add", ".")
	runGitE2E(t, repoFirst, "commit", "-m", "base without config")
	runGitE2E(t, repoFirst, "checkout", "-b", "feat/first-cfg")
	for _, tc := range []struct {
		name string
		cfg  string
	}{
		{"fact_roots", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\n  - .agents/skills/vendor-demo\nmodules:\n  a:\n    path: pkg/a\n"},
		{"contracts", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\ncontracts:\n  - .agents/skills/vendor-demo/SKILL.md\nmodules:\n  a:\n    path: pkg/a\n"},
		{"review_rules", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nreview_rules:\n  - .agents/skills/vendor-demo/SKILL.md\nmodules:\n  a:\n    path: pkg/a\n"},
	} {
		t.Run("first_config_"+tc.name, func(t *testing.T) {
			writeRelFile(t, repoFirst, ".mdf/config.yaml", tc.cfg)
			snap := testutil.SnapshotDir(t, repoFirst)
			c, o, e := runCLI(t, bin, repoFirst, "check", "--against", "v4")
			testutil.AssertExitErrCode(t, c, o, e, 1, errcode.ErrCheckFailed)
			if !strings.Contains(e, "[dead_link] .agents/skills/vendor-demo/SKILL.md:") {
				t.Fatalf("expected dead_link on vendor SKILL.md, got stderr=%q", e)
			}
			testutil.AssertRepoUnchanged(t, repoFirst, snap)
			missingPath := filepath.Join(repoFirst, ".agents", "skills", "vendor-demo", "missing.md")
			writeRelFile(t, repoFirst, ".agents/skills/vendor-demo/missing.md", "# Guide\nSee [overview](../../../docs/system/a/overview.md).\n")
			t.Cleanup(func() { _ = os.Remove(missingPath) })
			rc, _, re := runCLI(t, bin, repoFirst, "check", "--against", "v4")
			if rc != 0 || re != "" {
				t.Fatalf("recovery failed: rc=%d stderr=%q", rc, re)
			}
			if err := os.Remove(missingPath); err != nil {
				t.Fatal(err)
			}
		})
	}

	// Case B: Unmanaged skill with valid tracks replaced by intra-repo symlink -> must NOT ERR_INTERNAL across check/check --full/fa --quick.
	repoSym := testutil.InitTempGitRepo(t)
	runGitE2E(t, repoSym, "branch", "-M", "v4")
	writeRelFile(t, repoSym, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n")
	writeRelFile(t, repoSym, "pkg/a/a.go", "package a\n")
	writeRelFile(t, repoSym, "support/target.md", "# Target\n\n## API\n")
	writeRelFile(t, repoSym, "docs/system/a/overview.md", "# A\nSee [code](../../../pkg/a/a.go) and [vendor](../../../.agents/skills/vendor-demo/SKILL.md#api).\n")
	writeRelFile(t, repoSym, ".agents/skills/vendor-demo/SKILL.md", "# Vendor\n\n## API\n\n[Guide](missing.md)\n")
	runGitE2E(t, repoSym, "add", ".")
	runGitE2E(t, repoSym, "commit", "-m", "base regular skill")
	runGitE2E(t, repoSym, "checkout", "-b", "feat/sym")
	skillPath := filepath.Join(repoSym, ".agents", "skills", "vendor-demo", "SKILL.md")
	if err := os.Remove(skillPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../../support/target.md", skillPath); err != nil {
		t.Fatal(err)
	}
	writeRelFile(t, repoSym, "README.md", "# Updated\n")
	snapSym := testutil.SnapshotDir(t, repoSym)
	for _, args := range [][]string{{"check", "--against", "v4"}, {"check", "--full"}, {"fa", "--quick", "--against", "v4"}} {
		c, _, e := runCLI(t, bin, repoSym, args...)
		if c != 0 || e != "" {
			t.Fatalf("%v on intra-repo symlink failed: code=%d stderr=%q", args, c, e)
		}
		testutil.AssertRepoUnchanged(t, repoSym, snapSym)
	}

	// Case C: fact_roots: ["."] keeps README navigation to valid vendor SKILL.md (no false orphan_fact_doc)
	//         and keeps Skill's own tracks check active.
	repoRoot := testutil.InitTempGitRepo(t)
	runGitE2E(t, repoRoot, "branch", "-M", "v4")
	writeRelFile(t, repoRoot, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - .\nmodules:\n  a:\n    path: pkg/a\n")
	writeRelFile(t, repoRoot, "pkg/a/a.go", "package a\n")
	writeRelFile(t, repoRoot, "docs/system/a/overview.md", "# Module A\nSee [code](../../../pkg/a/a.go).\n")
	writeRelFile(t, repoRoot, "README.md", "# Root\nSee [Skill](.agents/skills/vendor-demo/SKILL.md#api).\n")
	writeRelFile(t, repoRoot, ".agents/skills/vendor-demo/SKILL.md", "---\ntracks:\n  - pkg/a/a.go\n---\n# Vendor\n\n## API\n\n[Guide](missing.md)\n")
	runGitE2E(t, repoRoot, "add", ".")
	runGitE2E(t, repoRoot, "commit", "-m", "base dot fact_roots")
	runGitE2E(t, repoRoot, "checkout", "-b", "feat/readme-edit")
	writeRelFile(t, repoRoot, "README.md", "# Root Updated\nSee [Skill](.agents/skills/vendor-demo/SKILL.md#api).\n")
	for _, args := range [][]string{{"check", "--against", "v4"}, {"check", "--full"}, {"fa", "--quick", "--against", "v4"}} {
		c, _, e := runCLI(t, bin, repoRoot, args...)
		if c != 0 || e != "" {
			t.Fatalf("%v under fact_roots: ['.'] failed: code=%d stderr=%q", args, c, e)
		}
	}

	// Case D: Corrupted historical config repaired to explicitly adopt vendor skill via fact_roots / review_rules.
	repoCorrupt := testutil.InitTempGitRepo(t)
	runGitE2E(t, repoCorrupt, "branch", "-M", "v4")
	writeRelFile(t, repoCorrupt, ".mdf/config.yaml", "model: forbidden_broken_key\n")
	writeRelFile(t, repoCorrupt, "pkg/a/a.go", "package a\n")
	writeRelFile(t, repoCorrupt, "docs/system/a/overview.md", "# A\nSee [code](../../../pkg/a/a.go) and [vendor](../../../.agents/skills/vendor-demo/SKILL.md).\n")
	writeRelFile(t, repoCorrupt, ".agents/skills/vendor-demo/SKILL.md", "# Vendor\n[Guide](missing.md)\n")
	runGitE2E(t, repoCorrupt, "add", ".")
	runGitE2E(t, repoCorrupt, "commit", "-m", "base with corrupted config")
	runGitE2E(t, repoCorrupt, "checkout", "-b", "feat/fix-cfg")
	for _, tc := range []struct {
		name string
		cfg  string
	}{
		{"fact_roots", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\n  - .agents/skills/vendor-demo\nmodules:\n  a:\n    path: pkg/a\n"},
		{"review_rules", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nreview_rules:\n  - .agents/skills/vendor-demo/SKILL.md\nmodules:\n  a:\n    path: pkg/a\n"},
	} {
		t.Run("corrupted_base_config_"+tc.name, func(t *testing.T) {
			writeRelFile(t, repoCorrupt, ".mdf/config.yaml", tc.cfg)
			snap := testutil.SnapshotDir(t, repoCorrupt)
			for _, args := range [][]string{{"check", "--against", "v4"}, {"fa", "--quick", "--against", "v4"}} {
				c, o, e := runCLI(t, bin, repoCorrupt, args...)
				testutil.AssertExitErrCode(t, c, o, e, 1, errcode.ErrCheckFailed)
				if !strings.Contains(e, "[dead_link] .agents/skills/vendor-demo/SKILL.md:") {
					t.Fatalf("%v expected dead_link on vendor SKILL.md, got stderr=%q", args, e)
				}
				testutil.AssertRepoUnchanged(t, repoCorrupt, snap)
			}
			missingPath := filepath.Join(repoCorrupt, ".agents", "skills", "vendor-demo", "missing.md")
			writeRelFile(t, repoCorrupt, ".agents/skills/vendor-demo/missing.md", "# Guide\nSee [overview](../../../docs/system/a/overview.md).\n")
			t.Cleanup(func() { _ = os.Remove(missingPath) })
			for _, args := range [][]string{{"check", "--against", "v4"}, {"fa", "--quick", "--against", "v4"}} {
				rc, _, re := runCLI(t, bin, repoCorrupt, args...)
				if rc != 0 || re != "" {
					t.Fatalf("%v recovery failed: rc=%d stderr=%q", args, rc, re)
				}
			}
			if err := os.Remove(missingPath); err != nil {
				t.Fatal(err)
			}
		})
	}
}
