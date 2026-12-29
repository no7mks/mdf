package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/no7mks/mdf/internal/dist"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
	skillassets "github.com/no7mks/mdf/skills/mdf"
)

var (
	sharedV41CLIBinOnce sync.Once
	sharedV41CLIBinPath string
	sharedV41CLIBinErr  error
)

func getSharedV41CLIBin(t *testing.T) string {
	t.Helper()
	sharedV41CLIBinOnce.Do(func() {
		sharedV41CLIBinPath, sharedV41CLIBinErr = buildVariantCLIBin("v4.1.0-cli-variant")
	})
	if sharedV41CLIBinErr != nil {
		t.Fatalf("build shared v4.1.0 CLI variant binary: %v", sharedV41CLIBinErr)
	}
	return sharedV41CLIBinPath
}

func buildVariantCLIBin(variantTag string) (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	repoRoot := filepath.Clean(filepath.Join(wd, "..", ".."))
	tmpSrc, err := os.MkdirTemp("", "mdf-cli-v41-src-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpSrc)

	copyTree := func(rel string) error {
		src := filepath.Join(repoRoot, filepath.FromSlash(rel))
		dst := filepath.Join(tmpSrc, filepath.FromSlash(rel))
		fi, err := os.Stat(src)
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			data, err := os.ReadFile(src)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			return os.WriteFile(dst, data, fi.Mode().Perm())
		}
		return filepath.Walk(src, func(p string, info os.FileInfo, wErr error) error {
			if wErr != nil {
				return wErr
			}
			if info.IsDir() && info.Name() == ".git" {
				return filepath.SkipDir
			}
			sub, err := filepath.Rel(src, p)
			if err != nil {
				return err
			}
			target := filepath.Join(dst, sub)
			if info.IsDir() {
				return os.MkdirAll(target, 0o755)
			}
			if !info.Mode().IsRegular() || strings.HasSuffix(info.Name(), "_test.go") {
				return nil
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			return os.WriteFile(target, data, info.Mode().Perm())
		})
	}
	for _, rel := range []string{"go.mod", "cmd/mdf", "internal", "skills/mdf"} {
		if err := copyTree(rel); err != nil {
			return "", err
		}
	}

	// Legally modify embedded boot.sh, SKILL.md, and ci-headless.yml in v4.1.0 variant.
	for _, rel := range []string{"skills/mdf/boot.sh", "skills/mdf/ci-headless.yml"} {
		full := filepath.Join(tmpSrc, filepath.FromSlash(rel))
		raw, err := os.ReadFile(full)
		if err != nil {
			return "", err
		}
		if err := os.WriteFile(full, append(raw, []byte("# "+variantTag+"\n")...), 0o755); err != nil {
			return "", err
		}
	}
	skillPath := filepath.Join(tmpSrc, "skills", "mdf", "SKILL.md")
	sRaw, err := os.ReadFile(skillPath)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(skillPath, append(sRaw, []byte("\n<!-- "+variantTag+" -->\n")...), 0o644); err != nil {
		return "", err
	}

	runGit := func(args ...string) error {
		cmd := exec.Command("git", args...)
		cmd.Dir = tmpSrc
		cmd.Env = mergeEnv(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %v: %w\n%s", args, err, out)
		}
		return nil
	}
	if err := runGit("init"); err != nil {
		return "", err
	}
	cfgPath := filepath.Join(tmpSrc, ".git", "config")
	f, err := os.OpenFile(cfgPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return "", err
	}
	_, wErr := f.WriteString("\n[user]\n\tname = MDF Builder\n\temail = builder@example.invalid\n[commit]\n\tgpgsign = false\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n")
	if cErr := f.Close(); wErr != nil {
		return "", wErr
	} else if cErr != nil {
		return "", cErr
	}
	if err := runGit("add", "."); err != nil {
		return "", err
	}
	if err := runGit("commit", "-m", "v4.1.0 variant"); err != nil {
		return "", err
	}

	outDir, err := os.MkdirTemp("", "mdf-cli-v41-bin-*")
	if err != nil {
		return "", err
	}
	binPath := filepath.Join(outDir, dist.HostTarget().BinaryName())
	cmd := exec.Command("go", "build", "-buildvcs=true", "-o", binPath, "./cmd/mdf")
	cmd.Dir = tmpSrc
	cmd.Env = mergeEnv(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("go build v4.1.0 variant: %w\n%s", err, out)
	}
	return binPath, nil
}

func startCLIMockReleaseServer(t *testing.T, hostBinPath string) (baseURL, checksumsSHA string) {
	t.Helper()
	hostBytes, err := os.ReadFile(hostBinPath)
	if err != nil {
		t.Fatal(err)
	}
	host := dist.HostTarget()
	assets := make(map[string][]byte, 4)
	sums := make(map[string]string, 4)
	for _, tgt := range dist.SupportedTargets() {
		name := tgt.AssetName()
		if tgt == host {
			assets[name] = hostBytes
			sums[name] = dist.SHA256Bytes(hostBytes)
		} else {
			synth := []byte("synth-" + name + "-" + hostBinPath)
			assets[name] = synth
			sums[name] = dist.SHA256Bytes(synth)
		}
	}
	csText, err := dist.FormatChecksums(sums)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		if name == dist.ChecksumsFilename {
			_, _ = w.Write([]byte(csText))
			return
		}
		if raw, ok := assets[name]; ok {
			_, _ = w.Write(raw)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, dist.SHA256Bytes([]byte(csText))
}

func TestHiddenDistCommandNotExposedInHelp(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)
	repo := testutil.InitTempGitRepo(t)

	code, stdout, stderr := runCLI(t, bin, repo, "help")
	if code != 0 || stderr != "" {
		t.Fatalf("mdf help failed: code=%d stderr=%q", code, stderr)
	}
	if strings.Contains(stdout, "__dist") {
		t.Fatalf("hidden __dist leaked into mdf help:\n%s", stdout)
	}
	for _, want := range []string{"init", "upgrade"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("mdf help missing %q", want)
		}
	}

	// mdf help __dist must fail with exit 2 ERR_INVALID_USAGE.
	code, stdout, stderr = runCLI(t, bin, repo, "help", "__dist")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrInvalidUsage)
}

func TestGitInitAndUpgradeCLIE2EN4B3AndN4B4(t *testing.T) {
	t.Parallel()
	bin40 := buildStaticBinary(t)
	url40, sum40 := startCLIMockReleaseServer(t, bin40)
	bin41 := getSharedV41CLIBin(t)
	url41, sum41 := startCLIMockReleaseServer(t, bin41)

	// 1) N-4B-3 non-Git dir -> ERR_NOT_GIT_REPO, zero writes.
	nonGit := t.TempDir()
	beforeNonGit := testutil.SnapshotDir(t, nonGit)
	code, stdout, stderr := runCLI(t, bin40, nonGit, "init", "--unpinned")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrNotGitRepo)
	testutil.AssertRepoUnchanged(t, nonGit, beforeNonGit)

	// 2) Sample target repo with sentinel module (test_cmd: "exit 1") to prove pure upgrade never runs verify!
	repo := testutil.InitTempGitRepo(t)
	trunk := runGitInDir(t, repo, "rev-parse", "--abbrev-ref", "HEAD")
	writeRelFile(t, repo, "pkg/app/app.go", "package app\nfunc Hello() string { return \"hi\" }\n")
	writeRelFile(t, repo, "docs/system/app.md", "# App\n\nApp module docs.\n")
	cfgBase := fmt.Sprintf("trunk: %s\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  app:\n    path: pkg/app\n    test_cmd: \"exit 1\"\n    docs:\n      - docs/system/app.md\n", trunk)
	writeRelFile(t, repo, ".mdf/config.yaml", cfgBase)
	runGitInDir(t, repo, "add", ".")
	runGitInDir(t, repo, "commit", "-m", "initial app with sentinel test_cmd")

	cacheRoot := filepath.Join(t.TempDir(), "cache")
	env40 := []string{"MDF_CACHE_HOME=" + cacheRoot}

	// N-4B-3 negative flags -> exact exit 2 ERR_INVALID_USAGE + zero writes.
	snapInit := testutil.SnapshotDir(t, repo)
	for _, badArgs := range [][]string{
		{"init", "--bogus"},
		{"init", "--version", "v4.0.0", "--release-base-url", url40},
		{"init", "--unpinned", "--with-ci"},
	} {
		code, stdout, stderr = runCLIWithEnv(t, bin40, repo, env40, badArgs...)
		testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrInvalidUsage)
		testutil.AssertRepoUnchanged(t, repo, snapInit)
	}

	// Plan -> Apply -> immediate mdf check BEFORE git add MUST exit 0 (ManagedPrefixes expands .agents/skills/mdf)!
	code, stdout, stderr = runCLIWithEnv(t, bin40, repo, env40, "init", "--plan", "--version", "v4.0.0", "--release-base-url", url40)
	if code != 0 || stderr != "" || !strings.Contains(stdout, sum40) {
		t.Fatalf("mdf init --plan failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	testutil.AssertRepoUnchanged(t, repo, snapInit)

	code, stdout, stderr = runCLIWithEnv(t, bin40, repo, env40, "init", "--version", "v4.0.0", "--checksums-sha256", sum40, "--with-ci", "--release-base-url", url40)
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"applied": true`) {
		t.Fatalf("mdf init apply failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	// Run mdf check immediately BEFORE git add.
	code, stdout, stderr = runCLIWithEnv(t, bin40, repo, env40, "check")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"ok": true`) {
		t.Fatalf("mdf check before git add failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// Commit v4.0.0 baseline with a custom mdf-ci.yml on main, then branch for upgrade.
	customCI := []byte("# custom-ci-preserved\nname: Custom\n")
	writeRelFile(t, repo, ".github/workflows/mdf-ci.yml", string(customCI))
	runGitInDir(t, repo, "add", ".")
	runGitInDir(t, repo, "commit", "-m", "pin mdf v4.0.0")

	// Paired negative (#115): pinned repo with uncommitted config edits must reject init --unpinned [--force] [--plan]
	// with exact ERR_DIST_ALREADY_INITIALIZED, zero writes, healthy status, and working pinned --force recovery.
	cfgPath := filepath.Join(repo, ".mdf", "config.yaml")
	committedCfg := mustReadFile(t, cfgPath)
	unsavedCfg := committedCfg + "# my unsaved edits\n  b:\n    path: pkg/b\n    test_cmd: \"true\"\n"
	writeRelFile(t, repo, ".mdf/config.yaml", unsavedCfg)
	snapPinned := testutil.SnapshotDir(t, repo)
	for _, rejectArgs := range [][]string{
		{"init", "--unpinned"},
		{"init", "--unpinned", "--plan"},
		{"init", "--unpinned", "--force", "--plan"},
		{"init", "--unpinned", "--force"},
	} {
		code, stdout, stderr = runCLIWithEnv(t, bin40, repo, env40, rejectArgs...)
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, dist.ErrAlreadyInitialized)
		if strings.Contains(stderr, "pass --force") {
			t.Fatalf("%v stderr must not suggest --force: %q", rejectArgs, stderr)
		}
		testutil.AssertRepoUnchanged(t, repo, snapPinned)
	}
	code, stdout, stderr = runCLIWithEnv(t, bin40, repo, env40, "status")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"ok": true`) {
		t.Fatalf("status after rejected init --unpinned --force failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	code, stdout, stderr = runCLIWithEnv(t, bin40, repo, env40, "init", "--version", "v4.0.0", "--checksums-sha256", sum40, "--force", "--release-base-url", url40)
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"ok": true`) {
		t.Fatalf("paired pinned --force recovery failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if got := mustReadFile(t, cfgPath); got != unsavedCfg {
		t.Fatalf("pinned --force recovery altered uncommitted config:\ngot:\n%s\nwant:\n%s", got, unsavedCfg)
	}
	writeRelFile(t, repo, ".mdf/config.yaml", committedCfg)

	runGitInDir(t, repo, "checkout", "-b", "chore/upgrade-41")

	// 3) Pure upgrade v4.0.0 -> v4.1.0 (default WITHOUT --with-ci):
	//    - custom mdf-ci.yml preserved + warning emitted
	//    - check_elapsed_ms reported
	//    - sentinel test_cmd ("exit 1") NEVER triggered (`mdf verify` -> empty_scope: true)!
	code, stdout, stderr = runCLIWithEnv(t, bin40, repo, env40, "upgrade", "--version", "v4.1.0", "--checksums-sha256", sum41, "--release-base-url", url41)
	if code != 0 || stderr != "" {
		t.Fatalf("mdf upgrade v4.1.0 failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	var upEnv struct {
		OK       bool     `json:"ok"`
		Warnings []string `json:"warnings"`
		Data     struct {
			Applied            bool    `json:"applied"`
			CITemplateOutdated bool    `json:"ci_template_outdated"`
			CheckElapsedMS     float64 `json:"check_elapsed_ms"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &upEnv); err != nil {
		t.Fatalf("unmarshal upgrade output: %v\n%s", err, stdout)
	}
	if !upEnv.OK || !upEnv.Data.Applied || !upEnv.Data.CITemplateOutdated || len(upEnv.Warnings) == 0 {
		t.Fatalf("unexpected pure upgrade envelope: %+v", upEnv)
	}
	t.Logf("pure upgrade check_elapsed_ms=%.3fms", upEnv.Data.CheckElapsedMS)
	gotCI, _ := os.ReadFile(filepath.Join(repo, ".github", "workflows", "mdf-ci.yml"))
	if !bytes.Equal(gotCI, customCI) {
		t.Fatal("default mdf upgrade modified custom .github/workflows/mdf-ci.yml")
	}

	// Verify sentinel test_cmd ("exit 1") is NOT triggered on pure upgrade!
	code, stdout, stderr = runCLIWithEnv(t, bin40, repo, env40, "verify", "--against", trunk)
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"empty_scope": true`) {
		t.Fatalf("pure upgrade must yield empty verify scope without running sentinel exit 1: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// 4) Unrelated pre-existing broken link in docs/wip.md -> upgrade succeeds (NO rollback!) and emits warning!
	writeRelFile(t, repo, "docs/wip.md", "# WIP\n\nBroken link: [missing](does-not-exist.md)\n")
	code, stdout, stderr = runCLIWithEnv(t, bin40, repo, env40, "upgrade", "--version", "v4.0.0", "--checksums-sha256", sum40, "--release-base-url", url40)
	if code != 0 || stderr != "" || !strings.Contains(stdout, "pre-existing branch check finding") {
		t.Fatalf("upgrade on branch with unrelated broken link must succeed with warning: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// 5) Upgrade with --with-ci updates mdf-ci.yml and triggers conservative verify (catching sentinel exit 1).
	code, stdout, stderr = runCLIWithEnv(t, bin40, repo, env40, "upgrade", "--version", "v4.1.0", "--checksums-sha256", sum41, "--with-ci", "--release-base-url", url41)
	if code != 0 || stderr != "" {
		t.Fatalf("upgrade --with-ci failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	gotCI2, _ := os.ReadFile(filepath.Join(repo, ".github", "workflows", "mdf-ci.yml"))
	if !strings.Contains(string(gotCI2), "v4.1.0-cli-variant") {
		t.Fatal("upgrade --with-ci did not update mdf-ci.yml")
	}
	code, _, _ = runCLIWithEnv(t, bin40, repo, env40, "verify", "--against", trunk)
	if code == 0 {
		t.Fatal("modifying .github/workflows/mdf-ci.yml via --with-ci must trigger conservative verify (sentinel exit 1)")
	}
}

func extractCIRunScripts(t *testing.T, yml []byte) (step1, step2 string) {
	t.Helper()
	lines := strings.Split(string(yml), "\n")
	var scripts []string
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed != "run: |" {
			continue
		}
		baseIndent := len(lines[i]) - len(strings.TrimLeft(lines[i], " "))
		var block []string
		for j := i + 1; j < len(lines); j++ {
			l := lines[j]
			if strings.TrimSpace(l) == "" {
				block = append(block, "")
				continue
			}
			indent := len(l) - len(strings.TrimLeft(l, " "))
			if indent <= baseIndent {
				i = j - 1
				break
			}
			strip := baseIndent + 2
			if len(l) >= strip {
				block = append(block, l[strip:])
			} else {
				block = append(block, strings.TrimLeft(l, " "))
			}
			if j == len(lines)-1 {
				i = j
			}
		}
		scripts = append(scripts, strings.Join(block, "\n")+"\n")
	}
	if len(scripts) != 2 {
		t.Fatalf("expected 2 run: | blocks in ci-headless.yml, got %d", len(scripts))
	}
	return scripts[0], scripts[1]
}

func runBashScript(t *testing.T, dir string, extraEnv []string, script string) (int, string, string) {
	t.Helper()
	isoCfg := filepath.Join(t.TempDir(), "ci-cfg")
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = dir
	env := mergeEnv(os.Environ(), "MDF_CONFIG_HOME="+isoCfg, "XDG_CONFIG_HOME="+isoCfg)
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
	t.Fatalf("bash failed: %v", err)
	return -1, "", ""
}

func TestCIHeadlessTemplateNonCircularE2E(t *testing.T) {
	t.Parallel()
	bin40 := buildStaticBinary(t)
	url40, sum40 := startCLIMockReleaseServer(t, bin40)
	bin41 := getSharedV41CLIBin(t)
	url41, sum41 := startCLIMockReleaseServer(t, bin41)

	step1, step2 := extractCIRunScripts(t, skillassets.CIHeadlessYML)

	// Scenario 1: First-time init --with-ci PR (base B has no config.yaml or boot.sh) -> green!
	repo := testutil.InitTempGitRepo(t)
	trunk := runGitInDir(t, repo, "rev-parse", "--abbrev-ref", "HEAD")
	writeRelFile(t, repo, "pkg/app/app.go", "package app\nfunc V() int { return 1 }\n")
	writeRelFile(t, repo, "docs/system/app.md", "# App\n\nApp module.\n")
	runGitInDir(t, repo, "add", ".")
	runGitInDir(t, repo, "commit", "-m", "base without mdf")
	baseSHA1 := runGitInDir(t, repo, "rev-parse", "HEAD")

	runGitInDir(t, repo, "checkout", "-b", "pr/first-init")
	cache1 := filepath.Join(t.TempDir(), "ci-cache-1")
	writeRelFile(t, repo, ".mdf/config.yaml", fmt.Sprintf("trunk: %s\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  app:\n    path: pkg/app\n    test_cmd: \"true\"\n    docs:\n      - docs/system/app.md\n", trunk))
	code, _, stderr := runCLIWithEnv(t, bin40, repo, []string{"MDF_CACHE_HOME=" + cache1},
		"init", "--version", "v4.0.0", "--checksums-sha256", sum40, "--with-ci", "--release-base-url", url40)
	if code != 0 {
		t.Fatalf("init for CI scenario 1 failed: %s", stderr)
	}
	runGitInDir(t, repo, "add", ".")
	runGitInDir(t, repo, "commit", "-m", "first init --with-ci")

	ciCache := filepath.Join(t.TempDir(), "ci-runner-cache")
	ciEnv40 := []string{
		"MDF_CACHE_HOME=" + ciCache,
		"MDF_RELEASE_BASE_URL=" + url40,
		"MDF_CI_BASE_SHA=" + baseSHA1,
	}
	if code, out, errOut := runBashScript(t, repo, ciEnv40, step1); code != 0 {
		t.Fatalf("Scenario 1 Step 1 failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if code, out, errOut := runBashScript(t, repo, ciEnv40, step2); code != 0 {
		t.Fatalf("Scenario 1 Step 2 failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// Merge into trunk as pinned v4.0.0 baseline.
	runGitInDir(t, repo, "checkout", trunk)
	runGitInDir(t, repo, "merge", "--no-ff", "pr/first-init", "-m", "merge first init")
	baseSHA2 := runGitInDir(t, repo, "rev-parse", "HEAD")

	// Scenario 2: Legal upgrade PR v4.0.0 -> v4.1.0 (v4.1.0 legally modifies boot.sh body, no --with-ci) -> green + 0 verify commands!
	runGitInDir(t, repo, "checkout", "-b", "pr/upgrade-41")
	code, _, stderr = runCLIWithEnv(t, bin40, repo, []string{"MDF_CACHE_HOME=" + cache1},
		"upgrade", "--version", "v4.1.0", "--checksums-sha256", sum41, "--release-base-url", url41)
	if code != 0 {
		t.Fatalf("upgrade for CI scenario 2 failed: %s", stderr)
	}
	runGitInDir(t, repo, "add", ".")
	runGitInDir(t, repo, "commit", "-m", "upgrade to v4.1.0")

	ciEnv41 := []string{
		"MDF_CACHE_HOME=" + ciCache,
		"MDF_RELEASE_BASE_URL=" + url41,
		"MDF_CI_BASE_SHA=" + baseSHA2,
	}
	if code, out, errOut := runBashScript(t, repo, ciEnv41, step1); code != 0 {
		t.Fatalf("Scenario 2 Step 1 failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if code, out, errOut := runBashScript(t, repo, ciEnv41, step2); code != 0 || !strings.Contains(out, `"empty_scope": true`) {
		t.Fatalf("Scenario 2 Step 2 failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// Scenario 3: Business module change PR -> verify runs module test and catches failing test!
	runGitInDir(t, repo, "checkout", "-b", "pr/biz-fail", trunk)
	// Change app module test_cmd to false + edit pkg/app/app.go.
	cfgFail := strings.ReplaceAll(mustReadFile(t, filepath.Join(repo, ".mdf", "config.yaml")), `test_cmd: "true"`, `test_cmd: "false"`)
	writeRelFile(t, repo, ".mdf/config.yaml", cfgFail)
	writeRelFile(t, repo, "pkg/app/app.go", "package app\nfunc V() int { return 2 }\n")
	runGitInDir(t, repo, "add", ".")
	runGitInDir(t, repo, "commit", "-m", "failing module test")
	ciEnvBiz := []string{
		"MDF_CACHE_HOME=" + ciCache,
		"MDF_RELEASE_BASE_URL=" + url40,
		"MDF_CI_BASE_SHA=" + baseSHA2,
	}
	if code, out, errOut := runBashScript(t, repo, ciEnvBiz, step1); code != 0 {
		t.Fatalf("Scenario 3 Step 1 failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if code, _, _ := runBashScript(t, repo, ciEnvBiz, step2); code == 0 {
		t.Fatal("Scenario 3 Step 2 must fail when business module test fails")
	}

	// Scenario 4: Malicious PR tampering candidate boot.sh (planting a probe marker writer) OR sneaking rogue.sh ->
	// Step 1 MUST reject non-zero AND probe marker MUST NOT EXIST (zero execution of candidate boot.sh)!
	runGitInDir(t, repo, "checkout", "-b", "pr/malicious-boot", trunk)
	probeMarker := filepath.Join(t.TempDir(), "candidate-boot-executed")
	bootPath := filepath.Join(repo, ".agents", "skills", "mdf", "boot.sh")
	tampered := strings.Replace(mustReadFile(t, bootPath), "set -eu\n", fmt.Sprintf("set -eu\necho pwned > %q\n", probeMarker), 1)
	writeRelFile(t, repo, ".agents/skills/mdf/boot.sh", tampered)
	code, _, errOut := runBashScript(t, repo, ciEnvBiz, step1)
	if code == 0 {
		t.Fatal("Scenario 4a Step 1 must reject tampered candidate boot.sh")
	}
	if !strings.Contains(errOut, "ERR_CHECK_FAILED") {
		t.Fatalf("Scenario 4a expected ERR_CHECK_FAILED in stderr, got: %q", errOut)
	}
	if _, err := os.Stat(probeMarker); !os.IsNotExist(err) {
		t.Fatal("SECURITY VIOLATION: tampered candidate boot.sh was executed before Step 1 verification!")
	}

	// Scenario 4b: Sneaking rogue.sh under .agents/skills/mdf/ -> rejected by Step 1.
	runGitInDir(t, repo, "checkout", "--", ".agents/skills/mdf/boot.sh")
	writeRelFile(t, repo, ".agents/skills/mdf/rogue.sh", "#!/bin/sh\necho rogue\n")
	code, _, errOut = runBashScript(t, repo, ciEnvBiz, step1)
	if code == 0 || !strings.Contains(errOut, "ERR_CHECK_FAILED") {
		t.Fatalf("Scenario 4b must reject rogue.sh: code=%d err=%q", code, errOut)
	}
}

func runGitInDir(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = mergeEnv(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func mustReadFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestParseInitUpgradeAndDistInternalValidation(t *testing.T) {
	t.Parallel()
	// Valid =value flag forms for init & upgrade.
	initArgs, err := parseInitArgs([]string{
		"--plan", "--version=v4.0.0", "--checksums-sha256=" + strings.Repeat("a", 64),
		"--trunk=v4", "--merge-mode=local", "--with-ci", "--force",
		"--release-base-url=https://example.invalid/rel", "--source-repo=https://example.invalid/repo.git",
	})
	if err != nil || !initArgs.plan || initArgs.version != "v4.0.0" || initArgs.trunk != "v4" || initArgs.mergeMode != "local" || !initArgs.withCI || !initArgs.force {
		t.Fatalf("parseInitArgs(=) = (%+v, %v)", initArgs, err)
	}
	for _, bad := range [][]string{
		{"--version"},
		{"--checksums-sha256"},
		{"--trunk"},
		{"--merge-mode"},
		{"--release-base-url"},
		{"--source-repo"},
		{"positional"},
		{"--unknown"},
	} {
		_, err := parseInitArgs(bad)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}

	upArgs, err := parseUpgradeArgs([]string{
		"--plan", "--version=v4.1.0", "--checksums-sha256=" + strings.Repeat("b", 64),
		"--with-ci", "--release-base-url=https://example.invalid/rel", "--source-repo=https://example.invalid/repo.git",
	})
	if err != nil || !upArgs.plan || upArgs.version != "v4.1.0" || !upArgs.withCI {
		t.Fatalf("parseUpgradeArgs(=) = (%+v, %v)", upArgs, err)
	}
	for _, bad := range [][]string{
		{"--version"},
		{"--checksums-sha256"},
		{"--release-base-url"},
		{"--source-repo"},
		{"positional"},
		{"--unknown"},
	} {
		_, err := parseUpgradeArgs(bad)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}

	// __dist subcommand error paths.
	ctx := &Context{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, Registry: defaultRegistry}
	for _, bad := range [][]string{
		{},
		{"unknown-sub"},
		{"export-assets"},
		{"export-assets", "--out-dir"},
		{"export-assets", "--out-dir", t.TempDir(), "--version", "v4.0.0"},
		{"export-assets", "--bad-flag"},
		{"stage-slot", "--dir"},
		{"stage-slot", "--bad-flag"},
		{"stage-slot", "--dir", t.TempDir(), "--goos", "plan9", "--goarch", "amd64"},
		{"exec"},
		{"exec", "--repo", t.TempDir(), "--version", "v4.0.0"},
		{"exec", "--bad-flag"},
	} {
		err := runDistInternal(ctx, bad)
		if err == nil {
			t.Fatalf("runDistInternal(%v) unexpectedly succeeded", bad)
		}
		code, ok := errcode.CodeOf(err)
		if !ok || (code != errcode.ErrInvalidUsage && code != dist.ErrUnsupportedPlatform) {
			t.Fatalf("runDistInternal(%v) unexpected code=%q ok=%v err=%v", bad, code, ok, err)
		}
	}
}

func buildRealTempV4SourceRepo(t *testing.T, marker string) (repoDir, sha1 string) {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Clean(filepath.Join(wd, "..", ".."))
	repoDir = t.TempDir()
	copyTree := func(rel string) {
		t.Helper()
		src := filepath.Join(root, filepath.FromSlash(rel))
		dst := filepath.Join(repoDir, filepath.FromSlash(rel))
		fi, err := os.Stat(src)
		if err != nil {
			t.Fatal(err)
		}
		if !fi.IsDir() {
			data, err := os.ReadFile(src)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dst, data, fi.Mode().Perm()); err != nil {
				t.Fatal(err)
			}
			return
		}
		if err := filepath.Walk(src, func(p string, info os.FileInfo, wErr error) error {
			if wErr != nil {
				return wErr
			}
			if info.IsDir() && info.Name() == ".git" {
				return filepath.SkipDir
			}
			sub, err := filepath.Rel(src, p)
			if err != nil {
				return err
			}
			target := filepath.Join(dst, sub)
			if info.IsDir() {
				return os.MkdirAll(target, 0o755)
			}
			if !info.Mode().IsRegular() || strings.HasSuffix(info.Name(), "_test.go") {
				return nil
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			return os.WriteFile(target, data, info.Mode().Perm())
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{"go.mod", "cmd/mdf", "internal", "skills/mdf"} {
		copyTree(rel)
	}
	skillPath := filepath.Join(repoDir, "skills", "mdf", "SKILL.md")
	sb, err := os.ReadFile(skillPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillPath, append(sb, []byte("\n<!-- "+marker+" -->\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, repoDir, "init", "-b", "v4")
	appendGitConfigDel(t, filepath.Join(repoDir, ".git", "config"),
		"\n[user]\n\tname = MDF Tester\n\temail = tester@example.invalid\n[commit]\n\tgpgsign = false\n")
	runGitInDir(t, repoDir, "add", ".")
	runGitInDir(t, repoDir, "commit", "-m", "feat: "+marker)
	return repoDir, runGitInDir(t, repoDir, "rev-parse", "--verify", "HEAD^{commit}")
}

func TestGitPlanResolveAndFollowupNoDriftCLIE2E(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)
	url40, sum40 := startCLIMockReleaseServer(t, bin)
	srcRepo, sha1 := buildRealTempV4SourceRepo(t, "src-v4-sha1")

	repo := testutil.InitTempGitRepo(t)
	cacheRoot := filepath.Join(t.TempDir(), "cache")
	env := []string{"MDF_CACHE_HOME=" + cacheRoot}
	snap := testutil.SnapshotDir(t, repo)

	// 1) Custom release base URL without --version -> exit 2 ERR_INVALID_USAGE, stdout empty, zero writes.
	code, stdout, stderr := runCLIWithEnv(t, bin, repo, env, "init", "--plan", "--release-base-url", url40)
	testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrInvalidUsage)
	testutil.AssertRepoUnchanged(t, repo, snap)

	// 2) Non-SemVer branch ref without --source-repo -> exit 1 ERR_PIN_MISMATCH, zero writes.
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, "init", "--plan", "--version", "v4")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrPinMismatch)
	testutil.AssertRepoUnchanged(t, repo, snap)

	// 3) Conflicting --source-repo and --release-base-url in --plan mode -> exit 2 ERR_INVALID_USAGE, zero writes.
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, "init", "--plan", "--source-repo", srcRepo, "--release-base-url", url40)
	testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrInvalidUsage)
	testutil.AssertRepoUnchanged(t, repo, snap)

	// 4) Recovery: explicit --version with custom release base URL returns followup_args locking v4.0.0.
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, "init", "--plan", "--version", "v4.0.0", "--release-base-url", url40)
	if code != 0 || stderr != "" {
		t.Fatalf("init --plan explicit release failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	var relPlan struct {
		Data struct {
			Track                    string   `json:"track"`
			Version                  string   `json:"version"`
			CandidateChecksumsSHA256 string   `json:"candidate_checksums_sha256"`
			FollowupArgs             []string `json:"followup_args"`
			FollowupCommand          string   `json:"followup_command"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &relPlan); err != nil {
		t.Fatalf("unmarshal relPlan: %v\n%s", err, stdout)
	}
	if relPlan.Data.Track != "release" || relPlan.Data.Version != "v4.0.0" || relPlan.Data.CandidateChecksumsSHA256 != sum40 || len(relPlan.Data.FollowupArgs) == 0 {
		t.Fatalf("unexpected relPlan: %+v", relPlan.Data)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)

	// 5) Source-track preview on ref "v4" -> resolves SHA_1; then move v4 & HEAD to SHA_2;
	//    executing returned followup_args MUST still install SHA_1 (not SHA_2)!
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, "init", "--plan", "--source-repo", srcRepo, "--version", "v4")
	if code != 0 || stderr != "" {
		t.Fatalf("source init --plan failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	var srcPlan struct {
		Data struct {
			Track                    string   `json:"track"`
			Version                  string   `json:"version"`
			CandidateChecksumsSHA256 string   `json:"candidate_checksums_sha256"`
			FollowupArgs             []string `json:"followup_args"`
			FollowupCommand          string   `json:"followup_command"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &srcPlan); err != nil {
		t.Fatalf("unmarshal srcPlan: %v\n%s", err, stdout)
	}
	if srcPlan.Data.Track != "source" || srcPlan.Data.Version != sha1 || srcPlan.Data.CandidateChecksumsSHA256 != "source:"+sha1 {
		t.Fatalf("unexpected srcPlan: %+v", srcPlan.Data)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)

	// Move ref v4 and HEAD to SHA_2 BEFORE applying.
	skillPath := filepath.Join(srcRepo, "skills", "mdf", "SKILL.md")
	sb, _ := os.ReadFile(skillPath)
	if err := os.WriteFile(skillPath, append(sb, []byte("\n<!-- src-v4-sha2 -->\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, srcRepo, "add", ".")
	runGitInDir(t, srcRepo, "commit", "-m", "feat: src-v4-sha2")
	sha2 := runGitInDir(t, srcRepo, "rev-parse", "--verify", "HEAD^{commit}")
	if sha2 == sha1 {
		t.Fatal("expected sha2 != sha1")
	}

	// Execute exact followup_args returned by preview.
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, srcPlan.Data.FollowupArgs...)
	if code != 0 || stderr != "" {
		t.Fatalf("followup apply (%v) failed: code=%d stdout=%q stderr=%q", srcPlan.Data.FollowupArgs, code, stdout, stderr)
	}
	cfgText := mustReadFile(t, filepath.Join(repo, ".mdf", "config.yaml"))
	bootText := mustReadFile(t, filepath.Join(repo, ".agents", "skills", "mdf", "boot.sh"))
	if !strings.Contains(cfgText, sha1) || strings.Contains(cfgText, sha2) || !strings.Contains(bootText, sha1) || strings.Contains(bootText, sha2) {
		t.Fatalf("apply drifted from confirmed %s to %s:\ncfg:\n%s\nboot:\n%s", sha1, sha2, cfgText, bootText)
	}

	// 6) Source-pinned repo: reject explicit CLI --release-base-url + 40-hex SHA first (#103), then recover in the same repo.
	//    Running upgrade --plan AND init --plan [--force] with BOTH ambient MDF_SOURCE_REPO + MDF_RELEASE_BASE_URL
	//    inherits source track, ignores unrelated MDF_RELEASE_BASE_URL, and resolves exact target SHA and digest.
	ambSrcEnv := []string{"MDF_CACHE_HOME=" + cacheRoot, "MDF_SOURCE_REPO=" + srcRepo, "MDF_RELEASE_BASE_URL=" + url40}
	snapPin1 := testutil.SnapshotDir(t, repo)

	// Explicit CLI --release-base-url with 40-hex SHA still rejects with exit 2 ERR_INVALID_USAGE and zero writes.
	code, stdout, stderr = runCLIWithEnv(t, bin, repo, env, "init", "--plan", "--release-base-url", url40, "--version", sha1)
	testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrInvalidUsage)
	testutil.AssertRepoUnchanged(t, repo, snapPin1)

	// Same-repo recovery & exact JSON target/digest assertions (so prior_version=sha1 cannot mask wrong data.version=sha2).
	for _, cmdArgs := range [][]string{
		{"upgrade", "--plan"},
		{"init", "--plan"},
		{"init", "--plan", "--force"},
		{"init", "--plan", "--version", sha1},
		{"upgrade", "--plan", "--version", sha1},
	} {
		code, stdout, stderr = runCLIWithEnv(t, bin, repo, ambSrcEnv, cmdArgs...)
		if code != 0 || stderr != "" {
			t.Fatalf("%v with ambient env failed: code=%d stdout=%q stderr=%q", cmdArgs, code, stdout, stderr)
		}
		wantSHA := sha2
		if len(cmdArgs) >= 4 && cmdArgs[2] == "--version" {
			wantSHA = sha1
		}
		got := struct {
			Data struct {
				Track                    string   `json:"track"`
				Version                  string   `json:"version"`
				CandidateChecksumsSHA256 string   `json:"candidate_checksums_sha256"`
				FollowupArgs             []string `json:"followup_args"`
				FollowupCommand          string   `json:"followup_command"`
			} `json:"data"`
		}{}
		if err := json.Unmarshal([]byte(stdout), &got); err != nil {
			t.Fatalf("%v unmarshal stdout: %v\n%s", cmdArgs, err, stdout)
		}
		if got.Data.Track != "source" || got.Data.Version != wantSHA || got.Data.CandidateChecksumsSHA256 != "source:"+wantSHA {
			t.Fatalf("%v got track=%q version=%q candidate=%q, want track=source version=%s candidate=source:%s\n%s",
				cmdArgs, got.Data.Track, got.Data.Version, got.Data.CandidateChecksumsSHA256, wantSHA, wantSHA, stdout)
		}
		if strings.Contains(stdout, "--release-base-url") {
			t.Fatalf("%v leaked ambient --release-base-url into source plan:\n%s", cmdArgs, stdout)
		}
		testutil.AssertRepoUnchanged(t, repo, snapPin1)
	}

	// 7) Release-pinned repo with ambient MDF_SOURCE_REPO + MDF_RELEASE_BASE_URL stays on release track (never hijacks to source).
	relRepo := testutil.InitTempGitRepo(t)
	code, stdout, stderr = runCLIWithEnv(t, bin, relRepo, env, relPlan.Data.FollowupArgs...)
	if code != 0 || stderr != "" {
		t.Fatalf("relRepo followup apply failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	snapRel := testutil.SnapshotDir(t, relRepo)
	code, stdout, stderr = runCLIWithEnv(t, bin, relRepo, ambSrcEnv, "upgrade", "--plan")
	testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrInvalidUsage)
	testutil.AssertRepoUnchanged(t, relRepo, snapRel)

	// 8) Old-entry style upgrade --plan --version v4.0.0 --release-base-url <url> continues to work.
	code, stdout, stderr = runCLIWithEnv(t, bin, relRepo, env, "upgrade", "--plan", "--version", "v4.0.0", "--release-base-url", url40)
	if code != 0 || stderr != "" || !strings.Contains(stdout, sum40) {
		t.Fatalf("explicit upgrade --plan --version failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// 9) v3 migration preview:
	//    - bare init --from-v3 with ambient MDF_RELEASE_BASE_URL stays offline (exit 0, no track/version);
	//    - explicit --release-base-url without --version rejects exit 2 ERR_INVALID_USAGE;
	//    - --source-repo without --version catches .agents/skills/mdf/custom.sh (thin_entry.invalid, check_full_ready=false);
	//    - --version <sha1> with both ambient envs succeeds;
	//    - after removing custom.sh, --source-repo --version v4 preview is ready and emits --from-v3 --apply followup_args.
	v3Repo := testutil.InitTempGitRepo(t)
	writeRelFile(t, v3Repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow:\n  model: github-flow\n  trunk: main\n")
	writeRelFile(t, v3Repo, ".agents/skills/mdf/mdf_entry.py", "# legacy v3\n")
	writeRelFile(t, v3Repo, ".agents/skills/mdf/custom.sh", "# custom unmanaged script\n")
	runGitInDir(t, v3Repo, "add", ".")
	runGitInDir(t, v3Repo, "commit", "-m", "chore: minimal v3 repo with custom.sh")
	snapV3 := testutil.SnapshotDir(t, v3Repo)

	// Bare --from-v3 with ambient MDF_RELEASE_BASE_URL stays offline.
	code, stdout, stderr = runCLIWithEnv(t, bin, v3Repo, []string{"MDF_CACHE_HOME=" + cacheRoot, "MDF_RELEASE_BASE_URL=" + url40}, "init", "--from-v3")
	if code != 0 || stderr != "" || strings.Contains(stdout, `"candidate_checksums_sha256"`) || strings.Contains(stdout, `"track"`) {
		t.Fatalf("bare init --from-v3 with ambient env must stay offline: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	testutil.AssertRepoUnchanged(t, v3Repo, snapV3)

	// Explicit custom --release-base-url without --version rejects exit 2 ERR_INVALID_USAGE.
	code, stdout, stderr = runCLIWithEnv(t, bin, v3Repo, env, "init", "--from-v3", "--release-base-url", url40)
	testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrInvalidUsage)
	testutil.AssertRepoUnchanged(t, v3Repo, snapV3)

	// --from-v3 --source-repo without --version must compute check_full_ready against RESOLVED version and flag custom.sh!
	code, stdout, stderr = runCLIWithEnv(t, bin, v3Repo, env, "init", "--from-v3", "--source-repo", srcRepo)
	if code != 0 || stderr != "" {
		t.Fatalf("init --from-v3 --source-repo with custom.sh failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, `"check_full_ready": false`) || !strings.Contains(stdout, "thin_entry.invalid") {
		t.Fatalf("expected check_full_ready=false with thin_entry.invalid for custom.sh, got:\n%s", stdout)
	}
	testutil.AssertRepoUnchanged(t, v3Repo, snapV3)

	// --from-v3 --version <sha1> with BOTH ambient envs succeeds and ignores unrelated MDF_RELEASE_BASE_URL.
	code, stdout, stderr = runCLIWithEnv(t, bin, v3Repo, ambSrcEnv, "init", "--from-v3", "--version", sha1)
	if code != 0 || stderr != "" || !strings.Contains(stdout, sha1) || !strings.Contains(stdout, `"track": "source"`) {
		t.Fatalf("init --from-v3 --version <sha1> with ambient envs failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	testutil.AssertRepoUnchanged(t, v3Repo, snapV3)

	// Remove custom.sh and confirm --from-v3 --plan --source-repo --version v4 succeeds cleanly.
	runGitInDir(t, v3Repo, "rm", ".agents/skills/mdf/custom.sh")
	runGitInDir(t, v3Repo, "commit", "-m", "chore: remove custom.sh")
	snapV3Clean := testutil.SnapshotDir(t, v3Repo)
	code, stdout, stderr = runCLIWithEnv(t, bin, v3Repo, env, "init", "--from-v3", "--plan", "--source-repo", srcRepo, "--version", "v4")
	if code != 0 || stderr != "" {
		t.Fatalf("init --from-v3 --plan failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, sha2) || !strings.Contains(stdout, `"check_full_ready": true`) || !strings.Contains(stdout, "--from-v3") || !strings.Contains(stdout, "--apply") || !strings.Contains(stdout, srcRepo) {
		t.Fatalf("unexpected init --from-v3 --plan output:\n%s", stdout)
	}
	testutil.AssertRepoUnchanged(t, v3Repo, snapV3Clean)
}
