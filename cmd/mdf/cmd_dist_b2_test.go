//go:build !windows

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestCLIB2_FirstDayOnboardingAndR3ASafety(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX CLI B2 test")
	}
	bin40 := buildStaticBinary(t)
	url40, sum40 := startCLIMockReleaseServer(t, bin40)

	t.Run("T-B2-04 first-day init --unpinned and verify map-key modules guidance enables legal onboarding", func(t *testing.T) {
		repo := testutil.InitTempGitRepo(t)
		runGitInDir(t, repo, "branch", "-M", "v4")
		writeRelFile(t, repo, "go.mod", "module example.invalid/demo\n\ngo 1.23\n")
		writeRelFile(t, repo, "pkg/app/app.go", "package app\n\nfunc Val() int { return 1 }\n")
		writeRelFile(t, repo, "pkg/app/app_test.go", "package app\n\nimport \"testing\"\n\nfunc TestVal(t *testing.T) {\n\tif Val() != 2 {\n\t\tt.Fatalf(\"got %d\", Val())\n\t}\n}\n")
		writeRelFile(t, repo, "docs/system/app.md", "# App\n\nApp module documentation.\n")
		runGitInDir(t, repo, "add", ".")
		runGitInDir(t, repo, "commit", "-m", "initial baseline")

		runGitInDir(t, repo, "checkout", "-b", "feat/first-day")

		// 1) init --unpinned on repo with empty modules emits map-key modules hint (never array syntax).
		code, stdout, stderr := runCLI(t, bin40, repo, "init", "--unpinned", "--trunk", "v4")
		if code != 0 || stderr != "" {
			t.Fatalf("init --unpinned failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
		var initEnv struct {
			OK       bool     `json:"ok"`
			Warnings []string `json:"warnings"`
		}
		if err := json.Unmarshal([]byte(stdout), &initEnv); err != nil {
			t.Fatalf("unmarshal init stdout: %v\n%s", err, stdout)
		}
		joinedInitWarns := strings.Join(initEnv.Warnings, "\n")
		if !strings.Contains(joinedInitWarns, "modules:") || !strings.Contains(joinedInitWarns, "test_cmd:") {
			t.Fatalf("init warnings missing map-key modules hint: %v", initEnv.Warnings)
		}
		if strings.Contains(joinedInitWarns, "- name:") || strings.Contains(joinedInitWarns, "- path:") {
			t.Fatalf("init hint must NOT use YAML array syntax: %v", initEnv.Warnings)
		}

		// 2) Edit source and run verify -> ERR_VERIFY_FAILED (no_runnable_verify_commands) with map-key hint.
		writeRelFile(t, repo, "pkg/app/app.go", "package app\n\nfunc Val() int { return 2 }\n")
		code, stdout, stderr = runCLI(t, bin40, repo, "verify")
		if code != 1 || !strings.Contains(stderr, "[ERR_VERIFY_FAILED]") {
			t.Fatalf("verify without modules expected exit 1 ERR_VERIFY_FAILED, got code=%d stderr=%q stdout=%q", code, stderr, stdout)
		}
		if !strings.Contains(stdout, `"no_runnable_verify_commands"`) {
			t.Fatalf("verify stdout missing no_runnable_verify_commands: %q", stdout)
		}
		if !strings.Contains(stderr, "modules:") || !strings.Contains(stderr, "test_cmd:") {
			t.Fatalf("verify stderr missing map-key modules guidance: %q", stderr)
		}
		if strings.Contains(stderr, "- name:") || strings.Contains(stderr, "- path:") {
			t.Fatalf("verify hint must NOT use YAML array syntax: %q", stderr)
		}

		// 3) Follow guidance: populate map-key modules + source_roots/fact_roots/docs -> verify & check both exit 0!
		cfgRaw := mustReadFile(t, filepath.Join(repo, ".mdf", "config.yaml"))
		cfgRaw += "source_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  app:\n    path: pkg/app\n    test_cmd: \"go test ./pkg/app\"\n    docs:\n      - docs/system/app.md\n"
		writeRelFile(t, repo, ".mdf/config.yaml", cfgRaw)

		code, stdout, stderr = runCLI(t, bin40, repo, "verify")
		if code != 0 || stderr != "" || !strings.Contains(stdout, `"ok": true`) {
			t.Fatalf("in-place recovery verify failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
		code, stdout, stderr = runCLI(t, bin40, repo, "check")
		if code != 0 || stderr != "" || !strings.Contains(stdout, `"ok": true`) {
			t.Fatalf("in-place recovery check failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
	})

	t.Run("R3 A: init --unpinned --force refuses pinned repo and preserves unsaved config edits", func(t *testing.T) {
		repo := testutil.InitTempGitRepo(t)
		runGitInDir(t, repo, "branch", "-M", "v4")
		writeRelFile(t, repo, "pkg/app/app.go", "package app\n")
		writeRelFile(t, repo, "docs/system/app.md", "# App\n")
		runGitInDir(t, repo, "add", ".")
		runGitInDir(t, repo, "commit", "-m", "base")
		runGitInDir(t, repo, "checkout", "-b", "feat/new")

		cacheRoot := filepath.Join(t.TempDir(), "cache")
		env := []string{"MDF_CACHE_HOME=" + cacheRoot}
		code, _, stderr := runCLIWithEnv(t, bin40, repo, env,
			"init", "--version", "v4.0.0", "--checksums-sha256", sum40, "--trunk", "v4", "--with-ci", "--release-base-url", url40)
		if code != 0 {
			t.Fatalf("seed pinned init failed: %s", stderr)
		}
		runGitInDir(t, repo, "add", ".")
		runGitInDir(t, repo, "commit", "-m", "pinned init")

		// Add unsaved local edits (comment + module b).
		cfgPath := filepath.Join(repo, ".mdf", "config.yaml")
		unsaved := mustReadFile(t, cfgPath) + "source_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  app:\n    path: pkg/app\n    test_cmd: \"true\"\n    docs:\n      - docs/system/app.md\n  # my unsaved edits\n  b:\n    path: pkg/b\n    test_cmd: \"true\"\n"
		writeRelFile(t, repo, ".mdf/config.yaml", unsaved)
		snap := testutil.SnapshotDir(t, repo)

		for _, args := range [][]string{
			{"init", "--unpinned"},
			{"init", "--unpinned", "--force", "--plan"},
			{"init", "--unpinned", "--force"},
		} {
			code, stdout, stderr := runCLIWithEnv(t, bin40, repo, env, args...)
			testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.Code("ERR_DIST_ALREADY_INITIALIZED"))
			testutil.AssertRepoUnchanged(t, repo, snap)
		}

		// Status must remain healthy (no half-stripped thin entry causing ERR_PIN_MISMATCH).
		code, stdout, stderr := runCLIWithEnv(t, bin40, repo, env, "status")
		if code != 0 || stderr != "" || !strings.Contains(stdout, `"ok": true`) {
			t.Fatalf("status after refused --unpinned --force failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
		if got := mustReadFile(t, cfgPath); got != unsaved {
			t.Fatalf("unsaved config bytes altered")
		}
	})

	t.Run("T-B2-01 CLI pre-read Lstat guard rejects symlink .gitignore and FIFO SKILL.md", func(t *testing.T) {
		repo := testutil.InitTempGitRepo(t)
		outside := filepath.Join(t.TempDir(), "secret.txt")
		secret := []byte("outside-secret\n")
		if err := os.WriteFile(outside, secret, 0o600); err != nil {
			t.Fatal(err)
		}
		giPath := filepath.Join(repo, ".gitignore")
		if err := os.Symlink(outside, giPath); err != nil {
			t.Fatal(err)
		}
		cacheRoot := filepath.Join(t.TempDir(), "cache")
		env := []string{"MDF_CACHE_HOME=" + cacheRoot}

		code, stdout, stderr := runCLIWithEnv(t, bin40, repo, env, "init", "--plan", "--version", "v4.0.0", "--release-base-url", url40)
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrInternal)
		if got, err := os.ReadFile(outside); err != nil || !bytes.Equal(got, secret) {
			t.Fatalf("outside secret modified: %q err=%v", got, err)
		}
		if err := os.Remove(giPath); err != nil {
			t.Fatal(err)
		}

		// FIFO at SKILL.md must fail immediately without blocking.
		skillDir := filepath.Join(repo, ".agents", "skills", "mdf")
		if err := os.MkdirAll(skillDir, 0o755); err != nil {
			t.Fatal(err)
		}
		skillPath := filepath.Join(skillDir, "SKILL.md")
		if err := syscall.Mkfifo(skillPath, 0o600); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr = runCLIWithEnv(t, bin40, repo, env, "init", "--plan", "--version", "v4.0.0", "--release-base-url", url40)
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrInternal)

		// Paired recovery after removing FIFO.
		if err := os.Remove(skillPath); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr = runCLIWithEnv(t, bin40, repo, env, "init", "--plan", "--version", "v4.0.0", "--release-base-url", url40)
		if code != 0 || stderr != "" || !strings.Contains(stdout, sum40) {
			t.Fatalf("CLI recovery init --plan failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
	})
}
