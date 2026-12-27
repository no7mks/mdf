package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/dist"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

func buildStaticBinary(t *testing.T) string {
	t.Helper()
	return getSharedVerifyBin(t)
}

func runCLI(t *testing.T, bin, dir string, args ...string) (int, string, string) {
	t.Helper()
	return runCLIWithEnv(t, bin, dir, nil, args...)
}

func mergeEnv(base []string, overrides ...string) []string {
	keys := make(map[string]struct{}, len(overrides))
	for _, kv := range overrides {
		if eq := strings.IndexByte(kv, '='); eq > 0 {
			keys[kv[:eq]] = struct{}{}
		}
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		if eq := strings.IndexByte(kv, '='); eq > 0 {
			if _, drop := keys[kv[:eq]]; drop {
				continue
			}
		}
		out = append(out, kv)
	}
	return append(out, overrides...)
}

func runCLIWithEnv(t *testing.T, bin, dir string, extraEnv []string, args ...string) (int, string, string) {
	t.Helper()
	isoCfg := filepath.Join(t.TempDir(), "user-cfg")
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	env := mergeEnv(os.Environ(),
		"MDF_CONFIG_HOME="+isoCfg,
		"XDG_CONFIG_HOME="+isoCfg,
	)
	cmd.Env = mergeEnv(env, extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return 0, stdout.String(), stderr.String()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), stdout.String(), stderr.String()
	}
	t.Fatalf("exec %s %v failed unexpectedly: %v", bin, args, err)
	return -1, "", ""
}

func makeRepoDirty(t *testing.T, repo string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# dirty tracked file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("README.md", filepath.Join(repo, "readme-link")); err != nil {
		t.Fatal(err)
	}
}

func TestGitUnknownCommandPairedNegative(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)

	for _, dirty := range []bool{false, true} {
		dirty := dirty
		name := "clean_repo"
		if dirty {
			name = "dirty_repo"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo := testutil.InitTempGitRepo(t)
			if dirty {
				makeRepoDirty(t, repo)
			}
			before := testutil.SnapshotDir(t, repo)

			// N1 negative: unknown command must fail with exact ERR_UNKNOWN_COMMAND, exit 2, empty stdout, zero writes.
			code, stdout, stderr := runCLI(t, bin, repo, "unknown-intent")
			testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrUnknownCommand)
			testutil.AssertRepoUnchanged(t, repo, before)

			// Paired recovery: valid help succeeds immediately with zero writes.
			okCode, okOut, okErr := runCLI(t, bin, repo, "help")
			if okCode != 0 || okErr != "" || !strings.Contains(okOut, "help") {
				t.Fatalf("recovery mdf help failed: code=%d stdout=%q stderr=%q", okCode, okOut, okErr)
			}
			testutil.AssertRepoUnchanged(t, repo, before)
		})
	}
}

func TestGitInvalidFlagPairedNegative(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)
	repo := testutil.InitTempGitRepo(t)
	before := testutil.SnapshotDir(t, repo)

	// N2 negative: unknown top-level flag returns ERR_INVALID_USAGE (distinct from ERR_UNKNOWN_COMMAND).
	code, stdout, stderr := runCLI(t, bin, repo, "--bogus-flag")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrInvalidUsage)
	testutil.AssertRepoUnchanged(t, repo, before)

	// Paired recovery: --help succeeds.
	okCode, okOut, okErr := runCLI(t, bin, repo, "--help")
	if okCode != 0 || okErr != "" || !strings.Contains(okOut, "Usage:") {
		t.Fatalf("recovery mdf --help failed: code=%d stdout=%q stderr=%q", okCode, okOut, okErr)
	}
	testutil.AssertRepoUnchanged(t, repo, before)
}

func TestGitHelpUsagePairedNegative(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)
	repo := testutil.InitTempGitRepo(t)
	before := testutil.SnapshotDir(t, repo)

	// N3 negative: unknown topic and extra argument inside help return ERR_INVALID_USAGE.
	for _, args := range [][]string{{"help", "unknown-topic"}, {"help", "help", "extra"}} {
		code, stdout, stderr := runCLI(t, bin, repo, args...)
		testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrInvalidUsage)
		testutil.AssertRepoUnchanged(t, repo, before)
	}

	// Paired recovery: mdf help help shows command details.
	okCode, okOut, okErr := runCLI(t, bin, repo, "help", "help")
	if okCode != 0 || okErr != "" || !strings.Contains(okOut, "Usage: mdf help [command]") {
		t.Fatalf("recovery mdf help help failed: code=%d stdout=%q stderr=%q", okCode, okOut, okErr)
	}
	testutil.AssertRepoUnchanged(t, repo, before)
}

func TestGitMaliciousArgsPairedNegative(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)
	repo := testutil.InitTempGitRepo(t)
	before := testutil.SnapshotDir(t, repo)

	// N4 negative: empty arg, path traversal, and newline injection stay single-line escaped with zero disk access.
	for _, bad := range []string{"", "../../etc/passwd", "bad\nname"} {
		code, stdout, stderr := runCLI(t, bin, repo, bad)
		testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrUnknownCommand)
		lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n")
		if len(lines) != 1 {
			t.Errorf("expected single-line escaped stderr for %q, got %d lines: %q", bad, len(lines), stderr)
		}
		testutil.AssertRepoUnchanged(t, repo, before)
	}

	// Paired recovery: bare mdf prints help overview.
	okCode, okOut, okErr := runCLI(t, bin, repo)
	if okCode != 0 || okErr != "" || !strings.Contains(okOut, "MDF v4") {
		t.Fatalf("recovery bare mdf failed: code=%d stdout=%q stderr=%q", okCode, okOut, okErr)
	}
	testutil.AssertRepoUnchanged(t, repo, before)
}

func TestE2EStaticBinaryHelpFlow(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)
	workDir := t.TempDir()

	for _, args := range [][]string{nil, {"help"}, {"-h"}, {"--help"}, {"help", "help"}, {"help", "status"}} {
		code, stdout, stderr := runCLI(t, bin, workDir, args...)
		if code != 0 || stderr != "" || stdout == "" {
			t.Errorf("mdf %v failed: code=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
}

func runGitE2E(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
}

func TestGitStatusPairedNegativesAndRecoveryE2E(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)

	// N-S1: Non-git directory -> ERR_NOT_GIT_REPO exit 1 + zero writes -> git init -> recovery succeeds (unborn).
	t.Run("N-S1 non-git dir recovers after git init", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		before := testutil.SnapshotDir(t, dir)
		code, stdout, stderr := runCLI(t, bin, dir, "status")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrNotGitRepo)
		testutil.AssertRepoUnchanged(t, dir, before)

		runGitE2E(t, dir, "init", "-b", "v4")
		okCode, okOut, okErr := runCLI(t, bin, dir, "status")
		if okCode != 0 || okErr != "" || !strings.Contains(okOut, `"base_state": "unborn"`) {
			t.Fatalf("recovery mdf status failed: code=%d stdout=%q stderr=%q", okCode, okOut, okErr)
		}
	})

	// N-S2: Invalid CLI args -> ERR_INVALID_USAGE exit 2 + zero writes -> recovery succeeds.
	t.Run("N-S2 invalid status args recover", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		before := testutil.SnapshotDir(t, repo)
		for _, args := range [][]string{{"status", "--bogus"}, {"status", "--against", "-inject"}, {"status", "extra"}} {
			code, stdout, stderr := runCLI(t, bin, repo, args...)
			testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrInvalidUsage)
			testutil.AssertRepoUnchanged(t, repo, before)
		}
		okCode, okOut, okErr := runCLI(t, bin, repo, "status")
		if okCode != 0 || okErr != "" || !strings.Contains(okOut, `"command": "status"`) {
			t.Fatalf("recovery mdf status failed: code=%d stdout=%q stderr=%q", okCode, okOut, okErr)
		}
		testutil.AssertRepoUnchanged(t, repo, before)
	})

	// N-S3: Repo/User config errors -> ERR_CONFIG_INVALID exit 1 + zero writes -> fix -> recovery succeeds.
	t.Run("N-S3 invalid repo and user config recover", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		cfgPath := filepath.Join(repo, ".mdf", "config.yaml")
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, []byte("trunk: v4\nmodel: forbidden\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		before := testutil.SnapshotDir(t, repo)
		code, stdout, stderr := runCLI(t, bin, repo, "status")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrConfigInvalid)
		testutil.AssertRepoUnchanged(t, repo, before)

		// Fix repo config, then test invalid User-Scope config containing trunk.
		if err := os.WriteFile(cfgPath, []byte("trunk: master\nmerge_mode: pr\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		badUserDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(badUserDir, "config.yaml"), []byte("trunk: v4\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		before2 := testutil.SnapshotDir(t, repo)
		code, stdout, stderr = runCLIWithEnv(t, bin, repo, []string{"MDF_CONFIG_HOME=" + badUserDir}, "status")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrConfigInvalid)
		testutil.AssertRepoUnchanged(t, repo, before2)

		// Recovery with clean user config.
		okCode, _, okErr := runCLI(t, bin, repo, "status")
		if okCode != 0 || okErr != "" {
			t.Fatalf("recovery mdf status failed: code=%d stderr=%q", okCode, okErr)
		}
		testutil.AssertRepoUnchanged(t, repo, before2)
	})

	// N-S4: Symmetric pin mismatch -> ERR_PIN_MISMATCH exit 1 + zero writes -> fix -> recovery succeeds.
	t.Run("N-S4 pin mismatch recovers", func(t *testing.T) {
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
		code, stdout, stderr := runCLI(t, bin, repo, "status")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrPinMismatch)
		testutil.AssertRepoUnchanged(t, repo, before)

		// Remove half-pin -> silent pass recovery.
		if err := os.WriteFile(cfgPath, []byte("trunk: main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		okCode, _, okErr := runCLI(t, bin, repo, "status")
		if okCode != 0 || okErr != "" {
			t.Fatalf("recovery mdf status failed: code=%d stderr=%q", okCode, okErr)
		}
	})

	// N-S5: Merge conflict -> ERR_MERGE_CONFLICT exit 1 + zero writes -> resolve -> recovery succeeds.
	t.Run("N-S5 merge conflict recovers", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGitE2E(t, repo, "branch", "-M", "v4")
		runGitE2E(t, repo, "checkout", "-b", "feat/conf")
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("ours\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitE2E(t, repo, "commit", "-am", "ours")
		runGitE2E(t, repo, "checkout", "v4")
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("theirs\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitE2E(t, repo, "commit", "-am", "theirs")
		runGitE2E(t, repo, "checkout", "feat/conf")
		mergeCmd := exec.Command("git", "merge", "v4")
		mergeCmd.Dir = repo
		_ = mergeCmd.Run()

		before := testutil.SnapshotDir(t, repo)
		code, stdout, stderr := runCLI(t, bin, repo, "status")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrMergeConflict)
		testutil.AssertRepoUnchanged(t, repo, before)

		runGitE2E(t, repo, "checkout", "--ours", "README.md")
		runGitE2E(t, repo, "add", "README.md")
		okCode, _, okErr := runCLI(t, bin, repo, "status", "--against", "v4")
		if okCode != 0 || okErr != "" {
			t.Fatalf("recovery after conflict resolve failed: code=%d stderr=%q", okCode, okErr)
		}
	})

	// N-S6: Shallow history missing merge-base -> ERR_SHALLOW_HISTORY exit 1 + zero writes -> unshallow -> recovery succeeds.
	t.Run("N-S6 shallow clone recovers after unshallow", func(t *testing.T) {
		t.Parallel()
		origin := testutil.InitTempGitRepo(t)
		runGitE2E(t, origin, "branch", "-M", "v4")
		runGitE2E(t, origin, "checkout", "-b", "feat")
		for i := 0; i < 3; i++ {
			if err := os.WriteFile(filepath.Join(origin, "README.md"), []byte(strings.Repeat("f", i+2)+"\n"), 0o644); err != nil {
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

		before := testutil.SnapshotDir(t, shallow)
		code, stdout, stderr := runCLI(t, bin, shallow, "status", "--against", "origin/v4")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrShallowHistory)
		testutil.AssertRepoUnchanged(t, shallow, before)

		runGitE2E(t, shallow, "fetch", "--unshallow")
		okCode, _, okErr := runCLI(t, bin, shallow, "status", "--against", "origin/v4")
		if okCode != 0 || okErr != "" {
			t.Fatalf("recovery after unshallow failed: code=%d stderr=%q", okCode, okErr)
		}
	})

	// Subprocess git call count verification via isolated PATH shim (clean == 4 <= 5).
	t.Run("subprocess git call budget via PATH shim", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGitE2E(t, repo, "branch", "-M", "v4")
		if err := os.MkdirAll(filepath.Join(repo, ".mdf"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, ".mdf", "config.yaml"), []byte("trunk: v4\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitE2E(t, repo, "add", ".")
		runGitE2E(t, repo, "commit", "-m", "cfg")

		counter := testutil.NewGitCallCounter(t)
		before := testutil.SnapshotDir(t, repo)
		code, stdout, stderr := runCLIWithEnv(t, bin, repo, []string{"PATH=" + counter.EnvPath()}, "status")
		if code != 0 || stderr != "" {
			t.Fatalf("mdf status failed: code=%d stderr=%q", code, stderr)
		}
		testutil.AssertRepoUnchanged(t, repo, before)
		calls := counter.ReadAndReset()
		if len(calls) != 4 {
			t.Fatalf("expected 4 git calls on clean v4 status, got %d: %v", len(calls), calls)
		}
		var parsed struct {
			Data struct {
				BranchKind string `json:"branch_kind"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(stdout), &parsed); err != nil || parsed.Data.BranchKind != "permanent" {
			t.Fatalf("expected branch_kind=permanent on v4, got stdout=%s err=%v", stdout, err)
		}
	})
}

func TestE2EReleaseExtendedCLIAndCrossPlatformBuild(t *testing.T) {
	testutil.RequireReleaseTier(t)
	t.Parallel()

	bin := buildStaticBinary(t)
	repo := testutil.InitTempGitRepo(t)
	before := testutil.SnapshotDir(t, repo)

	extendedCases := []struct {
		args []string
		want errcode.Code
	}{
		{args: []string{"-"}, want: errcode.ErrInvalidUsage},
		{args: []string{"--"}, want: errcode.ErrInvalidUsage},
		{args: []string{"--help=unexpected"}, want: errcode.ErrInvalidUsage},
		{args: []string{"-h", "nonexistent"}, want: errcode.ErrInvalidUsage},
		{args: []string{"help", ""}, want: errcode.ErrInvalidUsage},
		{args: []string{"未知命令"}, want: errcode.ErrUnknownCommand},
	}
	for _, tc := range extendedCases {
		code, stdout, stderr := runCLI(t, bin, repo, tc.args...)
		testutil.AssertExitErrCode(t, code, stdout, stderr, 2, tc.want)
		testutil.AssertRepoUnchanged(t, repo, before)
	}

	wantRev, revOk := os.LookupEnv("MDF_DIST_WANT_REVISION")
	if revOk {
		if len(wantRev) != 40 {
			t.Fatalf("[ERR_INVALID_USAGE] invalid MDF_DIST_WANT_REVISION: %q", wantRev)
		}
	} else {
		cmd := exec.Command("git", "rev-parse", "--verify", "HEAD^{commit}")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("[ERR_INVALID_USAGE] git rev-parse HEAD failed: %v\n%s", err, out)
		}
		wantRev = strings.TrimSpace(string(out))
	}

	verifyOpts := dist.VerifyBundleOptions{
		WantRevision:   wantRev,
		WantPkgPath:    dist.DefaultMainPkgPath,
		WantModulePath: dist.DefaultModulePath,
		SelfCheck:      true,
	}

	if prebuiltDir, ok := os.LookupEnv("MDF_DIST_PREBUILT_DIR"); ok {
		if strings.TrimSpace(prebuiltDir) == "" || !filepath.IsAbs(prebuiltDir) {
			t.Fatalf("[ERR_INVALID_USAGE] MDF_DIST_PREBUILT_DIR must be a non-empty absolute path, got %q", prebuiltDir)
		}
		if _, err := dist.VerifyPrebuiltBundle(context.Background(), prebuiltDir, verifyOpts); err != nil {
			t.Fatalf("VerifyPrebuiltBundle(%q) failed: %v", prebuiltDir, err)
		}
		return
	}
	if os.Getenv("GOBCO_STATS") != "" {
		t.Fatalf("[ERR_INVALID_USAGE] release-tier gobco requires MDF_DIST_PREBUILT_DIR")
	}

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	outDir := t.TempDir()
	if _, err := dist.BuildReleaseAssets(context.Background(), dist.BuildOptions{
		RepoDir: repoRoot,
		OutDir:  outDir,
	}); err != nil {
		t.Fatalf("BuildReleaseAssets failed: %v", err)
	}
	if _, err := dist.VerifyPrebuiltBundle(context.Background(), outDir, verifyOpts); err != nil {
		t.Fatalf("VerifyPrebuiltBundle failed: %v", err)
	}
}
