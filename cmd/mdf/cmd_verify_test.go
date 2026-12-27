package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dist"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
	"github.com/no7mks/mdf/internal/verify"
)

var (
	sharedVerifyBinOnce sync.Once
	sharedVerifyBinDir  string
	sharedVerifyBinPath string
	sharedVerifyBinErr  error
)

func TestMain(m *testing.M) {
	isoCfgDir, err := os.MkdirTemp("", "mdf-cmd-test-cfg-*")
	if err == nil {
		_ = os.Setenv("MDF_CONFIG_HOME", isoCfgDir)
		_ = os.Setenv("XDG_CONFIG_HOME", isoCfgDir)
	}
	code := m.Run()
	if isoCfgDir != "" {
		_ = os.RemoveAll(isoCfgDir)
	}
	if sharedVerifyBinDir != "" {
		_ = os.RemoveAll(sharedVerifyBinDir)
	}
	os.Exit(code)
}

func resolveVerifyWantRevision() (string, error) {
	if raw, ok := os.LookupEnv("MDF_DIST_WANT_REVISION"); ok {
		if !config.IsLowerHexLen(raw, 40) {
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("MDF_DIST_WANT_REVISION must be 40-char lowercase hex, got %q", raw))
		}
		return raw, nil
	}
	cmd := exec.Command("git", "rev-parse", "--verify", "HEAD^{commit}")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("MDF_DIST_WANT_REVISION unset and git rev-parse HEAD failed: %v\n%s", err, out))
	}
	rev := strings.TrimSpace(string(out))
	if !config.IsLowerHexLen(rev, 40) {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("git rev-parse returned invalid revision %q", rev))
	}
	return rev, nil
}

// resolvePrebuiltVerifyBin strictly verifies a prebuilt 4-platform release bundle against wantRev
// and returns the read-only host binary path without falling back to local compilation.
func resolvePrebuiltVerifyBin(ctx context.Context, prebuiltDir, wantRev string, host dist.Target) (string, error) {
	if strings.TrimSpace(prebuiltDir) == "" || !filepath.IsAbs(prebuiltDir) {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("MDF_DIST_PREBUILT_DIR must be a non-empty absolute path, got %q", prebuiltDir))
	}
	if !config.IsLowerHexLen(wantRev, 40) {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("wantRev must be 40-char lowercase hex, got %q", wantRev))
	}
	if err := host.Validate(); err != nil {
		return "", err
	}
	if _, err := dist.VerifyPrebuiltBundle(ctx, prebuiltDir, dist.VerifyBundleOptions{
		WantRevision:   wantRev,
		WantPkgPath:    dist.DefaultMainPkgPath,
		WantModulePath: dist.DefaultModulePath,
		SelfCheck:      false,
	}); err != nil {
		return "", err
	}
	return filepath.Join(prebuiltDir, host.AssetName()), nil
}

func getSharedVerifyBin(t *testing.T) string {
	t.Helper()
	sharedVerifyBinOnce.Do(func() {
		if os.Getenv("GOBCO_STATS") == "" {
			if prebuiltDir, ok := os.LookupEnv("MDF_DIST_PREBUILT_DIR"); ok {
				wantRev, err := resolveVerifyWantRevision()
				if err != nil {
					sharedVerifyBinErr = err
					return
				}
				assetPath, err := resolvePrebuiltVerifyBin(context.Background(), prebuiltDir, wantRev, dist.HostTarget())
				if err != nil {
					sharedVerifyBinErr = err
					return
				}
				// Expose the verified read-only prebuilt asset as `mdf` in an isolated temp dir
				// so PATH-based tests (e.g. `sh -c "mdf close-out ..."`) resolve `mdf` without
				// touching or cleaning the external prebuiltDir.
				linkDir, err := os.MkdirTemp("", "mdf-verify-e2e-bin-*")
				if err != nil {
					sharedVerifyBinErr = err
					return
				}
				sharedVerifyBinDir = linkDir
				linkPath := filepath.Join(linkDir, dist.HostTarget().BinaryName())
				if err := os.Symlink(assetPath, linkPath); err != nil {
					sharedVerifyBinErr = fmt.Errorf("symlink prebuilt mdf binary: %w", err)
					return
				}
				sharedVerifyBinPath = linkPath
				return
			}
		}
		dir, err := os.MkdirTemp("", "mdf-verify-e2e-bin-*")
		if err != nil {
			sharedVerifyBinErr = err
			return
		}
		sharedVerifyBinDir = dir
		binName := "mdf"
		if runtime.GOOS == "windows" {
			binName = "mdf.exe"
		}
		outPath := filepath.Join(dir, binName)
		cmd := exec.Command("go", "build", "-o", outPath, ".")
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			sharedVerifyBinErr = fmt.Errorf("go build failed: %w\n%s", err, out)
			return
		}
		sharedVerifyBinPath = outPath
	})
	if sharedVerifyBinErr != nil {
		t.Fatalf("resolve/build shared mdf binary: %v", sharedVerifyBinErr)
	}
	return sharedVerifyBinPath
}

func TestResolvePrebuiltVerifyBinRejectsWrongRevisionAndRecovers(t *testing.T) {
	t.Parallel()
	host := dist.HostTarget()
	if err := host.Validate(); err != nil {
		t.Skipf("host %s/%s not in 4-target whitelist", host.GOOS, host.GOARCH)
	}

	var (
		bundleDir string
		wantRev   string
	)
	if prebuiltDir, ok := os.LookupEnv("MDF_DIST_PREBUILT_DIR"); ok {
		if strings.TrimSpace(prebuiltDir) == "" || !filepath.IsAbs(prebuiltDir) {
			t.Fatalf("[ERR_INVALID_USAGE] MDF_DIST_PREBUILT_DIR must be a non-empty absolute path, got %q", prebuiltDir)
		}
		var err error
		wantRev, err = resolveVerifyWantRevision()
		if err != nil {
			t.Fatalf("resolve wantRev: %v", err)
		}
		bundleDir = prebuiltDir
	} else {
		// Build a minimal zero-dep stub bundle inside a clean temporary Git repo so
		// bare `go test ./cmd/mdf` never builds the full MDF release tree or fails on
		// a developer's dirty working tree.
		srcRepo := testutil.InitTempGitRepo(t)
		writeRelFile(t, srcRepo, "go.mod", "module "+dist.DefaultModulePath+"\n\ngo 1.23\n")
		writeRelFile(t, srcRepo, "cmd/mdf/main.go", "package main\nfunc main() {}\n")
		runGitStatusTest(t, srcRepo, "add", ".")
		runGitStatusTest(t, srcRepo, "commit", "-m", "seed stub module")
		revCmd := exec.Command("git", "rev-parse", "--verify", "HEAD^{commit}")
		revCmd.Dir = srcRepo
		revOut, err := revCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git rev-parse stub repo HEAD failed: %v\n%s", err, revOut)
		}
		wantRev = strings.TrimSpace(string(revOut))

		bundleDir = t.TempDir()
		if _, err := dist.BuildReleaseAssets(context.Background(), dist.BuildOptions{
			RepoDir: srcRepo,
			OutDir:  bundleDir,
		}); err != nil {
			t.Fatalf("BuildReleaseAssets(stub) failed: %v", err)
		}
	}

	before := testutil.SnapshotDir(t, bundleDir)

	// Negative 1 (#103): relative prebuiltDir or malformed wantRev -> ERR_INVALID_USAGE, zero side effects.
	gotPath, err := resolvePrebuiltVerifyBin(context.Background(), "relative/bundle", wantRev, host)
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	if gotPath != "" {
		t.Fatalf("expected empty path on relative dir, got %q", gotPath)
	}
	gotPath, err = resolvePrebuiltVerifyBin(context.Background(), bundleDir, "not-a-sha", host)
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	if gotPath != "" {
		t.Fatalf("expected empty path on malformed wantRev, got %q", gotPath)
	}
	testutil.AssertRepoUnchanged(t, bundleDir, before)

	// Negative 2 (#103): wrong 40-hex revision -> exact dist.ErrBuildFailed, zero side effects, no fallback.
	wrongRev := strings.Repeat("0", 40)
	if wrongRev == wantRev {
		wrongRev = strings.Repeat("1", 40)
	}
	gotPath, err = resolvePrebuiltVerifyBin(context.Background(), bundleDir, wrongRev, host)
	testutil.AssertErrCode(t, err, dist.ErrBuildFailed)
	if gotPath != "" {
		t.Fatalf("expected empty path on revision mismatch, got %q", gotPath)
	}
	testutil.AssertRepoUnchanged(t, bundleDir, before)

	// Paired in-place recovery: matching revision succeeds and returns read-only host asset path.
	gotPath, err = resolvePrebuiltVerifyBin(context.Background(), bundleDir, wantRev, host)
	if err != nil {
		t.Fatalf("resolvePrebuiltVerifyBin recovery failed: %v", err)
	}
	wantPath := filepath.Join(bundleDir, host.AssetName())
	if gotPath != wantPath {
		t.Fatalf("resolvePrebuiltVerifyBin = %q, want %q", gotPath, wantPath)
	}
	testutil.AssertRepoUnchanged(t, bundleDir, before)
}

func writeRelFile(t *testing.T, root, rel, body string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func decodeVerifyEnvelope(t *testing.T, stdout string) (ok bool, rep verify.Report, warnings []string) {
	t.Helper()
	var env struct {
		SchemaVersion string        `json:"schema_version"`
		Command       string        `json:"command"`
		OK            bool          `json:"ok"`
		Data          verify.Report `json:"data"`
		Warnings      []string      `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("unmarshal verify envelope failed: %v\nstdout=%s", err, stdout)
	}
	if env.SchemaVersion != "mdf.v4" || env.Command != "verify" {
		t.Fatalf("unexpected envelope header: %+v", env)
	}
	return env.OK, env.Data, env.Warnings
}

func TestParseVerifyArgsValidAndInvalid(t *testing.T) {
	t.Parallel()
	opts, err := parseVerifyArgs([]string{
		"--plan",
		"--against", "origin/v4",
		"--full",
		"--no-cache",
		"--module", "a",
		"--module=b",
		"--jobs", "3",
		"--no-fail-fast",
		"--coverage-min=82.5",
		"--candidate", "head",
	})
	if err != nil {
		t.Fatalf("parseVerifyArgs valid failed: %v", err)
	}
	if !opts.plan || opts.against != "origin/v4" || !opts.full || !opts.noCache || len(opts.modules) != 2 || opts.jobs != 3 || !opts.noFailFast || !opts.hasCoverageMin || opts.coverageMin != 82.5 || opts.candidate != verify.CandidateHead {
		t.Fatalf("unexpected parsed opts: %+v", opts)
	}

	optsRerun, err := parseVerifyArgs([]string{"--rerun-failed", "--junit=/tmp/r.xml", "--against=v4", "--jobs=2", "--coverage-min", "0", "--candidate=worktree"})
	if err != nil {
		t.Fatalf("parseVerifyArgs rerun valid failed: %v", err)
	}
	if !optsRerun.rerunFailed || optsRerun.junitPath != "/tmp/r.xml" || optsRerun.candidate != verify.CandidateWorktree {
		t.Fatalf("unexpected rerun opts: %+v", optsRerun)
	}

	invalidCases := [][]string{
		{"--bogus"},
		{"extra-pos"},
		{"--against"},
		{"--against="},
		{"--against", "-inject"},
		{"--against", "v4", "--against", "main"},
		{"--against=v4", "--against=main"},
		{"--module"},
		{"--module="},
		{"--jobs"},
		{"--jobs", "0"},
		{"--jobs", "-1"},
		{"--jobs", "abc"},
		{"--jobs=2", "--jobs=3"},
		{"--coverage-min"},
		{"--coverage-min", "-1"},
		{"--coverage-min", "101"},
		{"--coverage-min", "NaN"},
		{"--coverage-min", "Inf"},
		{"--coverage-min", "-Inf"},
		{"--coverage-min", "abc"},
		{"--coverage-min=80", "--coverage-min=90"},
		{"--candidate"},
		{"--candidate", "bad"},
		{"--candidate=worktree", "--candidate=head"},
		{"--junit"},
		{"--junit="},
		{"--junit", "a.xml"},
		{"--rerun-failed", "--junit", "a.xml", "--junit=b.xml"},
		{"--plan", "--rerun-failed"},
		{"--full", "--rerun-failed"},
		{"--candidate", "head", "--rerun-failed"},
	}
	for _, args := range invalidCases {
		_, err := parseVerifyArgs(args)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}
}

func TestRunVerifyInProcessPaths(t *testing.T) {
	t.Parallel()
	repo := testutil.InitTempGitRepo(t)
	runGitStatusTest(t, repo, "branch", "-M", "v4")
	writeRelFile(t, repo, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n  b:\n    path: pkg/b\n    test_cmd: \"false\"\n")
	writeRelFile(t, repo, "pkg/a/a.go", "package a\n")
	writeRelFile(t, repo, "pkg/b/b.go", "package b\n")
	runGitStatusTest(t, repo, "add", ".")
	runGitStatusTest(t, repo, "commit", "-m", "base")
	runGitStatusTest(t, repo, "checkout", "-b", "feat/inproc")

	// Empty scope -> OK, stdout JSON, zero side effects.
	var out, errBuf bytes.Buffer
	if err := runVerify(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo}, nil); err != nil {
		t.Fatalf("empty scope runVerify failed: %v", err)
	}
	ok, rep, _ := decodeVerifyEnvelope(t, out.String())
	if !ok || !rep.EmptyScope {
		t.Fatalf("expected empty scope ok, got ok=%v rep=%+v", ok, rep)
	}

	// Failing module -> writes structured JSON envelope to stdout AND returns ErrVerifyFailed.
	out.Reset()
	err := runVerify(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo}, []string{"--module", "b"})
	testutil.AssertErrCode(t, err, verify.ErrVerifyFailed)
	okFail, repFail, _ := decodeVerifyEnvelope(t, out.String())
	if okFail || repFail.OK || !repFail.NarrowDiagnostic || repFail.SuiteComplete {
		t.Fatalf("expected failed narrow envelope, got ok=%v rep=%+v", okFail, repFail)
	}

	// Broken stdout on pass & fail -> ERR_INTERNAL.
	testutil.AssertErrCode(t, runVerify(&Context{Stdout: brokenWriter{err: errors.New("pipe")}, Stderr: &errBuf, WorkDir: repo}, nil), errcode.ErrInternal)
	testutil.AssertErrCode(t, runVerify(&Context{Stdout: brokenWriter{err: errors.New("pipe")}, Stderr: &errBuf, WorkDir: repo}, []string{"--module", "b"}), errcode.ErrInternal)

	// Invalid arg -> ERR_INVALID_USAGE with empty stdout.
	out.Reset()
	testutil.AssertErrCode(t, runVerify(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo}, []string{"--bogus"}), errcode.ErrInvalidUsage)
	if out.Len() != 0 {
		t.Fatalf("expected empty stdout on ERR_INVALID_USAGE, got %q", out.String())
	}

	// Non-git dir -> ERR_NOT_GIT_REPO.
	testutil.AssertErrCode(t, runVerify(&Context{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, WorkDir: t.TempDir()}, nil), errcode.ErrNotGitRepo)

	// Default WorkDir (os.Getwd()) --plan only (NEVER non-plan on self repo to avoid recursion!).
	var selfOut bytes.Buffer
	if err := runVerify(&Context{Stdout: &selfOut, Stderr: &bytes.Buffer{}}, []string{"--plan"}); err != nil {
		t.Fatalf("self repo --plan failed: %v", err)
	}

	// Non-ErrVerifyFailed error from verify.Run (unknown module) keeps stdout empty.
	out.Reset()
	testutil.AssertErrCode(t, runVerify(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo}, []string{"--module", "missing"}), errcode.ErrInvalidUsage)
	if out.Len() != 0 {
		t.Fatalf("expected empty stdout on unknown module error, got %q", out.String())
	}

	// Invalid config returns ERR_CONFIG_INVALID with empty stdout.
	writeRelFile(t, repo, ".mdf/config.yaml", "modules:\n  a:\n    path: pkg/a\n    coverage_min: NaN\n")
	out.Reset()
	testutil.AssertErrCode(t, runVerify(&Context{Stdout: &out, Stderr: &errBuf, WorkDir: repo}, nil), errcode.ErrConfigInvalid)
	if out.Len() != 0 {
		t.Fatalf("expected empty stdout on config error, got %q", out.String())
	}

	// mergeVerifyWarnings deduplication.
	merged := mergeVerifyWarnings([]string{"w1", "w2"}, []string{"w2", "w3"})
	if strings.Join(merged, ",") != "w1,w2,w3" {
		t.Fatalf("mergeVerifyWarnings = %v", merged)
	}
}

func TestGitVerifyPairedNegatives103(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)

	initBase := func(t *testing.T) string {
		t.Helper()
		dir := testutil.InitTempGitRepo(t)
		runGitStatusTest(t, dir, "branch", "-M", "v4")
		writeRelFile(t, dir, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n  b:\n    path: pkg/b\n    test_cmd: \"true\"\n")
		writeRelFile(t, dir, "pkg/a/a.go", "package a\n")
		writeRelFile(t, dir, "pkg/b/b.go", "package b\n")
		runGitStatusTest(t, dir, "add", ".")
		runGitStatusTest(t, dir, "commit", "-m", "base")
		runGitStatusTest(t, dir, "checkout", "-b", "feat/neg")
		return dir
	}

	t.Run("N-V1 invalid CLI flags on dirty repo + recovery", func(t *testing.T) {
		t.Parallel()
		dir := initBase(t)
		makeRepoDirty(t, dir)
		before := testutil.SnapshotDir(t, dir)
		badInvocations := [][]string{
			{"verify", "--bogus"},
			{"verify", "pos-arg"},
			{"verify", "--against", "-inject"},
			{"verify", "--against", "v4", "--against", "main"},
			{"verify", "--coverage-min", "NaN"},
			{"verify", "--coverage-min", "Inf"},
			{"verify", "--coverage-min", "-1"},
			{"verify", "--coverage-min", "101"},
			{"verify", "--jobs", "0"},
			{"verify", "--candidate", "bad"},
			{"verify", "--junit", "x.xml"},
			{"verify", "--plan", "--rerun-failed"},
			{"verify", "--candidate", "head", "--rerun-failed"},
		}
		for _, args := range badInvocations {
			rc, stdout, stderr := runCLI(t, bin, dir, args...)
			testutil.AssertExitErrCode(t, rc, stdout, stderr, 2, errcode.ErrInvalidUsage)
		}
		testutil.AssertRepoUnchanged(t, dir, before)

		rc, stdout, stderr := runCLI(t, bin, dir, "verify", "--plan")
		if rc != 0 || stderr != "" {
			t.Fatalf("N-V1 recovery failed: rc=%d stderr=%q stdout=%q", rc, stderr, stdout)
		}
	})

	t.Run("N-V2 unknown --module (regular & rerun-failed) + recovery", func(t *testing.T) {
		t.Parallel()
		dir := initBase(t)
		zeroXML := filepath.Join(t.TempDir(), "zero.xml")
		_ = os.WriteFile(zeroXML, []byte(`<testsuite name="pkg/a" tests="1" failures="0" errors="0"/>`), 0o644)
		before := testutil.SnapshotDir(t, dir)

		rc, out, errS := runCLI(t, bin, dir, "verify", "--module", "unknown_mod")
		testutil.AssertExitErrCode(t, rc, out, errS, 2, errcode.ErrInvalidUsage)
		rc, out, errS = runCLI(t, bin, dir, "verify", "--rerun-failed", "--junit", zeroXML, "--module", "unknown_mod")
		testutil.AssertExitErrCode(t, rc, out, errS, 2, errcode.ErrInvalidUsage)
		testutil.AssertRepoUnchanged(t, dir, before)

		rc, _, errS = runCLI(t, bin, dir, "verify", "--module", "a")
		if rc != 0 || errS != "" {
			t.Fatalf("N-V2 recovery failed: rc=%d stderr=%q", rc, errS)
		}
	})

	t.Run("N-V3 missing/corrupted/unmapped rerun sources + recovery", func(t *testing.T) {
		t.Parallel()
		dir := initBase(t)
		before := testutil.SnapshotDir(t, dir)

		// Bare --rerun-failed with no history cache
		rc, out, errS := runCLI(t, bin, dir, "verify", "--rerun-failed")
		testutil.AssertExitErrCode(t, rc, out, errS, 2, errcode.ErrInvalidUsage)

		// Missing --junit path and directory path
		rc, out, errS = runCLI(t, bin, dir, "verify", "--rerun-failed", "--junit", filepath.Join(dir, "missing.xml"))
		testutil.AssertExitErrCode(t, rc, out, errS, 2, errcode.ErrInvalidUsage)
		rc, out, errS = runCLI(t, bin, dir, "verify", "--rerun-failed", "--junit", dir)
		testutil.AssertExitErrCode(t, rc, out, errS, 2, errcode.ErrInvalidUsage)

		// Unmapped failure paired with clean --module b
		unmappedXML := filepath.Join(t.TempDir(), "unmapped.xml")
		_ = os.WriteFile(unmappedXML, []byte(`<testsuite name="other/mod" failures="1"><testcase name="TestX"><failure/></testcase></testsuite>`), 0o644)
		rc, out, errS = runCLI(t, bin, dir, "verify", "--rerun-failed", "--junit", unmappedXML, "--module", "b")
		testutil.AssertExitErrCode(t, rc, out, errS, 2, errcode.ErrInvalidUsage)

		testutil.AssertRepoUnchanged(t, dir, before)

		// Paired recovery: valid zero-failure JUnit passes 0ms without touching repo.
		validZero := filepath.Join(t.TempDir(), "ok.xml")
		_ = os.WriteFile(validZero, []byte(`<testsuite name="pkg/a" tests="1" failures="0" errors="0"/>`), 0o644)
		rc, out, errS = runCLI(t, bin, dir, "verify", "--rerun-failed", "--junit", validZero)
		if rc != 0 || errS != "" {
			t.Fatalf("N-V3 recovery failed: rc=%d stderr=%q", rc, errS)
		}
		ok, rep, _ := decodeVerifyEnvelope(t, out)
		if !ok || !rep.EmptyScope || rep.DispatchedCommands != 0 || rep.SuiteComplete {
			t.Fatalf("N-V3 recovery unexpected report: %+v", rep)
		}
		testutil.AssertRepoUnchanged(t, dir, before)
	})

	t.Run("N-V4 non-git directory + recovery", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		before := testutil.SnapshotDir(t, dir)
		rc, out, errS := runCLI(t, bin, dir, "verify")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrNotGitRepo)
		testutil.AssertRepoUnchanged(t, dir, before)

		runGitStatusTest(t, dir, "init", "-b", "v4")
		rc, out, errS = runCLI(t, bin, dir, "verify")
		if rc != 0 || errS != "" {
			t.Fatalf("N-V4 unborn recovery failed: rc=%d stderr=%q stdout=%q", rc, errS, out)
		}
	})

	t.Run("N-V5 invalid repo/user config + recovery", func(t *testing.T) {
		t.Parallel()
		dir := initBase(t)
		writeRelFile(t, dir, ".mdf/config.yaml", "trunk: v4\nmodules:\n  a:\n    path: pkg/a\n    coverage_min: 120\n")
		before := testutil.SnapshotDir(t, dir)
		rc, out, errS := runCLI(t, bin, dir, "verify")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrConfigInvalid)
		testutil.AssertRepoUnchanged(t, dir, before)

		// User config with forbidden trunk key
		writeRelFile(t, dir, ".mdf/config.yaml", "trunk: v4\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n")
		badUserDir := t.TempDir()
		writeRelFile(t, badUserDir, "config.yaml", "trunk: v4\n")
		before2 := testutil.SnapshotDir(t, dir)
		rc, out, errS = runCLIWithEnv(t, bin, dir, []string{"MDF_CONFIG_HOME=" + badUserDir}, "verify")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrConfigInvalid)
		testutil.AssertRepoUnchanged(t, dir, before2)

		// Recovery
		rc, _, errS = runCLI(t, bin, dir, "verify")
		if rc != 0 || errS != "" {
			t.Fatalf("N-V5 recovery failed: rc=%d stderr=%q", rc, errS)
		}
	})

	t.Run("N-V6 symmetric pin mismatch + recovery", func(t *testing.T) {
		t.Parallel()
		dir := initBase(t)
		writeRelFile(t, dir, ".mdf/config.yaml", "mdf_version: v4.0.0\ntrunk: v4\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n")
		before := testutil.SnapshotDir(t, dir)
		rc, out, errS := runCLI(t, bin, dir, "verify")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrPinMismatch)
		testutil.AssertRepoUnchanged(t, dir, before)

		writeRelFile(t, dir, ".mdf/config.yaml", "trunk: v4\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n")
		rc, _, errS = runCLI(t, bin, dir, "verify")
		if rc != 0 || errS != "" {
			t.Fatalf("N-V6 recovery failed: rc=%d stderr=%q", rc, errS)
		}
	})

	t.Run("N-V7 unresolved merge conflict + recovery", func(t *testing.T) {
		t.Parallel()
		dir := initBase(t)
		writeRelFile(t, dir, "pkg/a/a.go", "package a // branch\n")
		runGitStatusTest(t, dir, "add", "pkg/a/a.go")
		runGitStatusTest(t, dir, "commit", "-m", "branch edit")
		runGitStatusTest(t, dir, "checkout", "v4")
		writeRelFile(t, dir, "pkg/a/a.go", "package a // trunk\n")
		runGitStatusTest(t, dir, "add", "pkg/a/a.go")
		runGitStatusTest(t, dir, "commit", "-m", "trunk edit")
		runGitStatusTest(t, dir, "checkout", "feat/neg")
		mergeCmd := exec.Command("git", "merge", "v4")
		mergeCmd.Dir = dir
		_ = mergeCmd.Run() // expected conflict

		before := testutil.SnapshotDir(t, dir)
		rc, out, errS := runCLI(t, bin, dir, "verify", "--against", "v4")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrMergeConflict)
		testutil.AssertRepoUnchanged(t, dir, before)

		runGitStatusTest(t, dir, "checkout", "--ours", "pkg/a/a.go")
		runGitStatusTest(t, dir, "add", "pkg/a/a.go")
		rc, _, errS = runCLI(t, bin, dir, "verify", "--against", "v4")
		if rc != 0 || errS != "" {
			t.Fatalf("N-V7 recovery failed: rc=%d stderr=%q", rc, errS)
		}
	})

	t.Run("N-V8 shallow clone missing merge-base + recovery", func(t *testing.T) {
		t.Parallel()
		origin := initBase(t)
		runGitStatusTest(t, origin, "checkout", "v4")
		writeRelFile(t, origin, "pkg/a/a.go", "package a // v2\n")
		runGitStatusTest(t, origin, "add", "pkg/a/a.go")
		runGitStatusTest(t, origin, "commit", "-m", "v4-2")
		writeRelFile(t, origin, "pkg/a/a.go", "package a // v3\n")
		runGitStatusTest(t, origin, "add", "pkg/a/a.go")
		runGitStatusTest(t, origin, "commit", "-m", "v4-3")

		runGitStatusTest(t, origin, "checkout", "feat/neg")
		writeRelFile(t, origin, "pkg/b/b.go", "package b // feat1\n")
		runGitStatusTest(t, origin, "add", "pkg/b/b.go")
		runGitStatusTest(t, origin, "commit", "-m", "feat-1")

		cloneDir := filepath.Join(t.TempDir(), "shallow")
		runGitStatusTest(t, filepath.Dir(cloneDir), "clone", "--depth=1", "--no-single-branch", "file://"+origin, cloneDir)
		runGitStatusTest(t, cloneDir, "checkout", "feat/neg")

		before := testutil.SnapshotDir(t, cloneDir)
		rc, out, errS := runCLI(t, bin, cloneDir, "verify", "--against", "origin/v4")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrShallowHistory)
		testutil.AssertRepoUnchanged(t, cloneDir, before)

		runGitStatusTest(t, cloneDir, "fetch", "--unshallow")
		rc, _, errS = runCLI(t, bin, cloneDir, "verify", "--against", "origin/v4")
		if rc != 0 || errS != "" {
			t.Fatalf("N-V8 recovery failed: rc=%d stderr=%q", rc, errS)
		}
	})

	t.Run("N-V9 store blocked by regular file -> ERR_INTERNAL with empty stdout + recovery", func(t *testing.T) {
		t.Parallel()
		dir := initBase(t)
		writeRelFile(t, dir, "pkg/a/a.go", "package a // edit\n")
		blocker := filepath.Join(dir, ".git", "mdf")
		if err := os.WriteFile(blocker, []byte("block"), 0o644); err != nil {
			t.Fatal(err)
		}
		rc, out, errS := runCLI(t, bin, dir, "verify")
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrInternal)
		// Verify no leftover .tmp-* files.
		entries, _ := os.ReadDir(filepath.Join(dir, ".git"))
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".tmp-") {
				t.Errorf("leftover temp file %q", e.Name())
			}
		}

		if err := os.Remove(blocker); err != nil {
			t.Fatal(err)
		}
		rc, out, errS = runCLI(t, bin, dir, "verify")
		if rc != 0 || errS != "" {
			t.Fatalf("N-V9 recovery failed: rc=%d stderr=%q stdout=%q", rc, errS, out)
		}
		if _, err := os.Stat(filepath.Join(dir, ".git", "mdf", "deliveries", "feat-neg.json")); err != nil {
			t.Fatalf("expected delivery cache created after recovery: %v", err)
		}
	})
}

func TestGitVerifyRerunFailedSubtestAndNoSpoof(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)
	dir := testutil.InitTempGitRepo(t)
	runGitStatusTest(t, dir, "branch", "-M", "v4")

	counterDir := t.TempDir()
	counterTarget := filepath.Join(counterDir, "target.cnt")
	counterHealthy := filepath.Join(counterDir, "healthy.cnt")
	counterModB := filepath.Join(counterDir, "modb.cnt")
	counterLint := filepath.Join(counterDir, "lint.cnt")
	injectedMarker := filepath.Join(counterDir, "INJECTED")

	writeRelFile(t, dir, "go.mod", "module example.com/reruntest\n\ngo 1.23\n")
	writeRelFile(t, dir, ".mdf/config.yaml", fmt.Sprintf(`trunk: v4
merge_mode: pr
modules:
  moda:
    path: pkg/a
    lint_cmd: "printf x >> %s"
    test_cmd: "go test ./pkg/a"
  modb:
    path: pkg/b
    test_cmd: "go test ./pkg/b"
`, counterLint))

	testASrc := fmt.Sprintf(`package a

import (
	"os"
	"testing"
)

func bump(p string) {
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err == nil {
		_, _ = f.WriteString("1")
		_ = f.Close()
	}
}

func TestParent(t *testing.T) {
	t.Run("Sub_[x+y]$;|^'\"", func(t *testing.T) {
		bump(%q)
		if os.Getenv("FAIL_TARGET") == "1" {
			t.Fatal("target fail")
		}
	})
	t.Run("Sub_Healthy", func(t *testing.T) {
		bump(%q)
	})
	t.Run("Sub", func(t *testing.T) {
		t.Run("Leaf", func(t *testing.T) {
			bump(%q)
		})
	})
}

func TestHealthy(t *testing.T) {
	bump(%q)
}

func TestDup(t *testing.T) {
	t.Run("same", func(t *testing.T) { bump(%q) })
	t.Run("same", func(t *testing.T) { bump(%q) })
}

func TestMultiA(t *testing.T) { bump(%q) }

func TestSkipCase(t *testing.T) {
	t.Skip("skipped")
}
`, counterTarget, counterHealthy, counterTarget, counterHealthy, counterHealthy, counterTarget, counterTarget)

	testBSrc := fmt.Sprintf(`package b

import (
	"os"
	"testing"
)

func TestBOnly(t *testing.T) {
	f, err := os.OpenFile(%q, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err == nil {
		_, _ = f.WriteString("1")
		_ = f.Close()
	}
}
`, counterModB)

	writeRelFile(t, dir, "pkg/a/a_test.go", testASrc)
	writeRelFile(t, dir, "pkg/b/b_test.go", testBSrc)
	runGitStatusTest(t, dir, "add", ".")
	runGitStatusTest(t, dir, "commit", "-m", "base")
	runGitStatusTest(t, dir, "checkout", "-b", "feat/rerun")
	writeRelFile(t, dir, "pkg/a/a.go", "package a\n")

	// 1. Precise targeted rerun of metacharacter subtest, nested subtest, and #01 duplicate suffix + GOCACHE bypass!
	junitSub := filepath.Join(t.TempDir(), "sub.xml")
	xmlSub := fmt.Sprintf(`<testsuite name="example.com/reruntest/pkg/a" failures="4">
  <testcase classname="example.com/reruntest/pkg/a" name="TestParent"><failure/></testcase>
  <testcase classname="example.com/reruntest/pkg/a" name="TestParent/Sub_[x+y]$;|^'&quot;"><failure/></testcase>
  <testcase classname="example.com/reruntest/pkg/a" name="TestParent/Sub/Leaf"><failure/></testcase>
  <testcase classname="example.com/reruntest/pkg/a" name="TestDup/same#01"><failure/></testcase>
</testsuite>`)
	_ = os.WriteFile(junitSub, []byte(xmlSub), 0o644)

	// Run twice to prove -count=1 bypasses Go GOCACHE (target counter increments both times!).
	for iter := 1; iter <= 2; iter++ {
		rc, out, errS := runCLI(t, bin, dir, "verify", "--rerun-failed", "--junit", junitSub)
		if rc != 0 || errS != "" {
			t.Fatalf("iter %d targeted rerun failed: rc=%d stderr=%q stdout=%q", iter, rc, errS, out)
		}
		ok, rep, _ := decodeVerifyEnvelope(t, out)
		if !ok || rep.SuiteComplete || !rep.FullVerifyRequired || rep.Modules[0].RerunStrategy != "targeted_argv" {
			t.Fatalf("iter %d unexpected rerun report: %+v", iter, rep)
		}
	}
	targetBytes, _ := os.ReadFile(counterTarget)
	if len(targetBytes) != 6 { // 3 subtests * 2 runs = 6 (proves GOCACHE bypassed!)
		t.Fatalf("expected 6 targeted subtest executions across 2 runs (bypassing GOCACHE), got %d", len(targetBytes))
	}
	if b, _ := os.ReadFile(counterHealthy); len(b) != 0 {
		t.Fatalf("healthy sibling/tests ran unexpectedly (%d times)", len(b))
	}
	if b, _ := os.ReadFile(counterModB); len(b) != 0 {
		t.Fatalf("healthy modb ran unexpectedly (%d times)", len(b))
	}
	if _, err := os.Stat(injectedMarker); !os.IsNotExist(err) {
		t.Fatalf("shell injection marker created!")
	}

	// 2. Multi-target missing TestMultiB (deleted/renamed) -> MUST fail rerun_target_not_passed!
	junitMissing := filepath.Join(t.TempDir(), "missing-one.xml")
	_ = os.WriteFile(junitMissing, []byte(`<testsuite name="example.com/reruntest/pkg/a" failures="2">
  <testcase classname="example.com/reruntest/pkg/a" name="TestMultiA"><failure/></testcase>
  <testcase classname="example.com/reruntest/pkg/a" name="TestMultiB_Deleted"><failure/></testcase>
</testsuite>`), 0o644)
	rc, out, errS := runCLI(t, bin, dir, "verify", "--rerun-failed", "--junit", junitMissing)
	if rc != 1 || !strings.HasPrefix(errS, "mdf: [ERR_VERIFY_FAILED]") {
		t.Fatalf("expected ERR_VERIFY_FAILED on missing target, rc=%d stderr=%q", rc, errS)
	}
	okM, repM, _ := decodeVerifyEnvelope(t, out)
	if okM || repM.Reason != "rerun_target_not_passed" {
		t.Fatalf("expected rerun_target_not_passed, got ok=%v rep=%+v", okM, repM)
	}

	// 3. Surviving TestParent with deleted subtest -> MUST fail rerun_target_not_passed!
	junitDelSub := filepath.Join(t.TempDir(), "del-sub.xml")
	_ = os.WriteFile(junitDelSub, []byte(`<testsuite name="example.com/reruntest/pkg/a" failures="2">
  <testcase classname="example.com/reruntest/pkg/a" name="TestParent"><failure/></testcase>
  <testcase classname="example.com/reruntest/pkg/a" name="TestParent/Sub_Deleted"><failure/></testcase>
</testsuite>`), 0o644)
	rc, out, _ = runCLI(t, bin, dir, "verify", "--rerun-failed", "--junit", junitDelSub)
	if rc != 1 {
		t.Fatalf("deleted subtest under surviving parent must fail, got rc=%d", rc)
	}
	_, repDel, _ := decodeVerifyEnvelope(t, out)
	if repDel.Reason != "rerun_target_not_passed" {
		t.Fatalf("expected rerun_target_not_passed for deleted subtest, got %+v", repDel)
	}

	// 4. Target calling t.Skip -> MUST fail rerun_target_not_passed!
	junitSkip := filepath.Join(t.TempDir(), "skip.xml")
	_ = os.WriteFile(junitSkip, []byte(`<testsuite name="example.com/reruntest/pkg/a" failures="1">
  <testcase classname="example.com/reruntest/pkg/a" name="TestSkipCase"><failure/></testcase>
</testsuite>`), 0o644)
	rc, out, _ = runCLI(t, bin, dir, "verify", "--rerun-failed", "--junit", junitSkip)
	if rc != 1 {
		t.Fatalf("skipped target must fail rerun, got rc=%d", rc)
	}
	_, repSkip, _ := decodeVerifyEnvelope(t, out)
	if repSkip.Reason != "rerun_target_not_passed" {
		t.Fatalf("expected rerun_target_not_passed for skipped test, got %+v", repSkip)
	}

	// 5. Passing --rerun-failed MUST NOT spoof full verify cache: subsequent `mdf verify` must still run lint_cmd + test_cmd!
	rc, _, errS = runCLI(t, bin, dir, "verify", "--rerun-failed", "--junit", junitSub)
	if rc != 0 || errS != "" {
		t.Fatalf("rerun pass failed: rc=%d stderr=%q", rc, errS)
	}
	if b, _ := os.ReadFile(counterLint); len(b) != 0 {
		t.Fatalf("lint_cmd must not run during --rerun-failed")
	}
	rc, out, errS = runCLI(t, bin, dir, "verify")
	if rc != 0 || errS != "" {
		t.Fatalf("full verify after rerun failed: rc=%d stderr=%q stdout=%q", rc, errS, out)
	}
	if b, _ := os.ReadFile(counterLint); len(b) != 1 {
		t.Fatalf("expected full verify to run lint_cmd (rerun must not spoof green cache), lint runs=%d", len(b))
	}
}

func TestGitVerifyExplicitAgainstTargetNotFoundAndRecovery(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)
	repo := testutil.InitTempGitRepo(t)
	runGitStatusTest(t, repo, "branch", "-M", "v4")
	writeRelFile(t, repo, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n")
	writeRelFile(t, repo, "pkg/a/a.go", "package a\n")
	runGitStatusTest(t, repo, "add", ".")
	runGitStatusTest(t, repo, "commit", "-m", "base")
	runGitStatusTest(t, repo, "checkout", "-b", "feat/ver")

	// #103 paired negative: explicit --against nonexistent MUST return ERR_TARGET_NOT_FOUND with stdout=="" and zero writes.
	before := testutil.SnapshotDir(t, repo)
	for _, args := range [][]string{
		{"verify", "--against", "nonexistent", "--plan"},
		{"verify", "--against", "nonexistent"},
	} {
		rc, out, errS := runCLI(t, bin, repo, args...)
		testutil.AssertExitErrCode(t, rc, out, errS, 1, errcode.ErrTargetNotFound)
		testutil.AssertRepoUnchanged(t, repo, before)
	}

	// Paired recovery with valid --against v4 succeeds with empty scope.
	rc, out, errS := runCLI(t, bin, repo, "verify", "--against", "v4", "--plan")
	if rc != 0 || errS != "" {
		t.Fatalf("recovery verify --against v4 --plan failed: rc=%d stderr=%q", rc, errS)
	}
	ok, rep, _ := decodeVerifyEnvelope(t, out)
	if !ok || !rep.EmptyScope {
		t.Fatalf("expected empty scope ok on recovery, got ok=%v rep=%+v", ok, rep)
	}
	testutil.AssertRepoUnchanged(t, repo, before)

	// Unborn repo without --against keeps #115 §3.1 graceful degradation.
	unborn := t.TempDir()
	runGitStatusTest(t, unborn, "init", "-b", "v4")
	rc, out, errS = runCLI(t, bin, unborn, "verify", "--plan")
	if rc != 0 || errS != "" {
		t.Fatalf("unborn implicit verify --plan must degrade gracefully: rc=%d stderr=%q out=%q", rc, errS, out)
	}
}
