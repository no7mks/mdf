package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

func buildStaticBinary(t *testing.T) string {
	t.Helper()
	binName := "mdf"
	if runtime.GOOS == "windows" {
		binName = "mdf.exe"
	}
	outPath := filepath.Join(t.TempDir(), binName)
	cmd := exec.Command("go", "build", "-o", outPath, ".")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}
	return outPath
}

func runCLI(t *testing.T, bin, dir string, args ...string) (int, string, string) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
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
	bin := buildStaticBinary(t)

	for _, dirty := range []bool{false, true} {
		name := "clean_repo"
		if dirty {
			name = "dirty_repo"
		}
		t.Run(name, func(t *testing.T) {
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
	bin := buildStaticBinary(t)
	workDir := t.TempDir()

	for _, args := range [][]string{nil, {"help"}, {"-h"}, {"--help"}, {"help", "help"}} {
		code, stdout, stderr := runCLI(t, bin, workDir, args...)
		if code != 0 || stderr != "" || !strings.Contains(stdout, "help") {
			t.Errorf("mdf %v failed: code=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
}

func TestE2EReleaseExtendedCLIAndCrossPlatformBuild(t *testing.T) {
	testutil.RequireReleaseTier(t)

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

	targets := []struct {
		goos   string
		goarch string
		ext    string
	}{
		{"darwin", "arm64", ""},
		{"darwin", "amd64", ""},
		{"linux", "arm64", ""},
		{"linux", "amd64", ""},
		{"windows", "arm64", ".exe"},
		{"windows", "amd64", ".exe"},
	}

	outDir := t.TempDir()
	for _, target := range targets {
		outFile := filepath.Join(outDir, "mdf-"+target.goos+"-"+target.goarch+target.ext)
		cmd := exec.Command("go", "build", "-o", outFile, ".")
		cmd.Env = append(os.Environ(),
			"CGO_ENABLED=0",
			"GOOS="+target.goos,
			"GOARCH="+target.goarch,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("cross-build %s/%s failed: %v\n%s", target.goos, target.goarch, err, out)
		}
		info, err := os.Stat(outFile)
		if err != nil || info.Size() == 0 {
			t.Fatalf("cross-build %s/%s produced invalid binary: err=%v", target.goos, target.goarch, err)
		}
	}
}
