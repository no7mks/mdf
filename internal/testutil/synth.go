package testutil

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// GitCallCounter wraps the real PATH git executable inside an isolated temp
// directory shim so tests can count and inspect subprocess git invocations
// without modifying production code or global PATH.
type GitCallCounter struct {
	ShimDir string
	LogFile string
}

// NewGitCallCounter creates an isolated PATH shim directory for counting git invocations.
func NewGitCallCounter(t *testing.T) *GitCallCounter {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell PATH shim is not used on Windows")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("locate git in PATH: %v", err)
	}
	shimDir := t.TempDir()
	logFile := filepath.Join(shimDir, "git-calls.log")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\nexec %q \"$@\"\n", logFile, realGit)
	shimPath := filepath.Join(shimDir, "git")
	if err := os.WriteFile(shimPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write git shim: %v", err)
	}
	return &GitCallCounter{ShimDir: shimDir, LogFile: logFile}
}

// EnvPath returns PATH with the counter shim directory prepended.
func (c *GitCallCounter) EnvPath() string {
	return c.ShimDir + string(os.PathListSeparator) + os.Getenv("PATH")
}

// WithPATH executes fn with PATH temporarily prepended by the counter shim,
// restoring the original PATH immediately when fn returns.
func (c *GitCallCounter) WithPATH(t *testing.T, fn func()) {
	t.Helper()
	_ = os.Remove(c.LogFile)
	orig := os.Getenv("PATH")
	if err := os.Setenv("PATH", c.EnvPath()); err != nil {
		t.Fatalf("set PATH: %v", err)
	}
	defer func() {
		_ = os.Setenv("PATH", orig)
	}()
	fn()
}

// ReadAndReset returns all recorded git invocation argument lines and clears the log.
func (c *GitCallCounter) ReadAndReset() []string {
	data, err := os.ReadFile(c.LogFile)
	_ = os.Remove(c.LogFile)
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

// BuildSynthRepo constructs an isolated synthetic Git repository with
// dirs*filesPerDir managed Go files, core.fsmonitor=false, core.untrackedCache=true,
// gc.auto=0, maintenance.auto=false, and a refreshed hot index on a feature branch
// branched from v4.
func BuildSynthRepo(t *testing.T, repoDir string, dirs, filesPerDir int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(repoDir, ".mdf"), 0o755); err != nil {
		t.Fatalf("mkdir synth repo: %v", err)
	}
	runGit(t, repoDir, "init", "-b", "v4")
	runGit(t, repoDir, "config", "--local", "core.fsmonitor", "false")
	runGit(t, repoDir, "config", "--local", "core.untrackedCache", "true")
	runGit(t, repoDir, "config", "--local", "gc.auto", "0")
	runGit(t, repoDir, "config", "--local", "maintenance.auto", "false")
	runGit(t, repoDir, "config", "--local", "user.name", "MDF Synth")
	runGit(t, repoDir, "config", "--local", "user.email", "mdf-synth@example.invalid")
	runGit(t, repoDir, "config", "--local", "commit.gpgsign", "false")
	runGit(t, repoDir, "config", "--local", "tag.gpgsign", "false")

	if err := os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte("*.tmp\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# Synth Repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgYAML := "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\n"
	if err := os.WriteFile(filepath.Join(repoDir, ".mdf", "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	for d := 0; d < dirs; d++ {
		dir := filepath.Join(repoDir, "pkg", fmt.Sprintf("m%03d", d))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for f := 0; f < filesPerDir; f++ {
			file := filepath.Join(dir, fmt.Sprintf("f%03d.go", f))
			body := fmt.Sprintf("package m%03d\n\nfunc F%03d() int { return %d }\n", d, f, d*filesPerDir+f)
			if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "chore: seed baseline on v4")

	runGit(t, repoDir, "checkout", "-b", "feat/synth")
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "m000", "f000.go"),
		[]byte("package m000\n\nfunc F000() int { return 99999 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", "pkg/m000/f000.go")
	runGit(t, repoDir, "commit", "-m", "feat: update single file on branch")

	// Refresh hot index stat cache and untrackedCache extension before read-only probing.
	runGit(t, repoDir, "update-index", "--untracked-cache", "--refresh")
	runGit(t, repoDir, "status", "--porcelain=v2", "--branch", "--untracked-files=normal")
}
