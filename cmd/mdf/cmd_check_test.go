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
	isolateUserConfig(t)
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
	isolateUserConfig(t)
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
	isolateUserConfig(t)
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
