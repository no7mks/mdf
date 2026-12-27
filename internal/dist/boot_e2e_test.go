package dist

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

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

func runSubprocess(t *testing.T, dir string, extraEnv []string, name string, args ...string) (int, string, string) {
	t.Helper()
	isoCfg := filepath.Join(t.TempDir(), "user-cfg")
	cmd := exec.Command(name, args...)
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
	t.Fatalf("exec %s %v failed unexpectedly: %v (stderr=%s)", name, args, err, stderr.String())
	return -1, "", ""
}

func assertBootErrCode(t *testing.T, exitCode int, stdout, stderr string, wantCode errcode.Code) {
	t.Helper()
	testutil.AssertExitErrCode(t, exitCode, stdout, stderr, 1, wantCode)
}

func initPinnedSampleRepo(t *testing.T, dir, version, checksums, releaseBaseURL, cacheRoot string) {
	t.Helper()
	if _, err := Init(context.Background(), InitOptions{
		RepoRoot:        dir,
		Version:         version,
		ChecksumsSHA256: checksums,
		ReleaseBaseURL:  releaseBaseURL,
		CacheRoot:       cacheRoot,
	}); err != nil {
		t.Fatalf("Init sample repo failed: %v", err)
	}
}

var (
	sharedRealSrcOnce sync.Once
	sharedRealSrcDir  string
	sharedRealSrcSHA  string
	sharedRealSrcErr  error
)

func getSharedRealSourceRepo(t *testing.T) (repoDir, commitSHA string) {
	t.Helper()
	sharedRealSrcOnce.Do(func() {
		srcRoot, err := findRepoRootForDist()
		if err != nil {
			sharedRealSrcErr = err
			return
		}
		if sha, clean := cleanRepoRootCommit(srcRoot); clean {
			sharedRealSrcDir = srcRoot
			sharedRealSrcSHA = sha
			return
		}
		tmpDir, err := os.MkdirTemp("", "mdf-4b-src-repo-*")
		if err != nil {
			sharedRealSrcErr = err
			return
		}
		copyTree := func(rel string) error {
			src := filepath.Join(srcRoot, filepath.FromSlash(rel))
			dst := filepath.Join(tmpDir, filepath.FromSlash(rel))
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
				sharedRealSrcErr = err
				return
			}
		}
		gitEnv := cleanGitEnv(os.Environ())
		runGit := func(args ...string) (string, error) {
			cmd := exec.Command("git", args...)
			cmd.Dir = tmpDir
			cmd.Env = gitEnv
			out, err := cmd.CombinedOutput()
			if err != nil {
				return "", fmt.Errorf("git %v failed: %w\n%s", args, err, out)
			}
			return strings.TrimSpace(string(out)), nil
		}
		for _, args := range [][]string{
			{"init"},
			{"config", "user.name", "MDF Test"},
			{"config", "user.email", "test@example.invalid"},
			{"config", "commit.gpgsign", "false"},
			{"config", "--local", "gc.auto", "0"},
			{"config", "--local", "maintenance.auto", "false"},
			{"add", "."},
			{"commit", "-m", "source track mdf snapshot"},
		} {
			if _, err := runGit(args...); err != nil {
				sharedRealSrcErr = err
				return
			}
		}
		sha, err := runGit("rev-parse", "HEAD")
		if err != nil {
			sharedRealSrcErr = err
			return
		}
		sharedRealSrcDir = tmpDir
		sharedRealSrcSHA = sha
	})
	if sharedRealSrcErr != nil {
		t.Fatalf("prepare shared real source repo: %v", sharedRealSrcErr)
	}
	return sharedRealSrcDir, sharedRealSrcSHA
}

func TestBootShRealColdStartMatrixN4B5(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX boot.sh matrix runs on POSIX hosts")
	}
	t.Parallel()

	bin40 := getSharedHostMDFBin(t)
	srv40 := startMockReleaseServer(t, bin40)
	bin41 := getSharedV41VariantBin(t)
	srv41 := startMockReleaseServer(t, bin41)

	t.Run("multi-interpreter sh/dash/bash + Level1-before-Level2 + hot-cache offline + spaces/quotes/CRLF", func(t *testing.T) {
		// Repo path intentionally includes spaces and single quote.
		parent := t.TempDir()
		repo := filepath.Join(parent, "repo 'with spaces'")
		if err := os.MkdirAll(repo, 0o755); err != nil {
			t.Fatal(err)
		}
		gitEnv := cleanGitEnv(os.Environ())
		for _, args := range [][]string{
			{"init"},
			{"config", "user.name", "MDF Test"},
			{"config", "user.email", "test@example.invalid"},
			{"config", "commit.gpgsign", "false"},
		} {
			cmd := exec.Command("git", args...)
			cmd.Dir = repo
			cmd.Env = gitEnv
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# sample\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		subDir := filepath.Join(repo, "nested dir")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"add", "."}, {"commit", "-m", "init"}} {
			cmd := exec.Command("git", args...)
			cmd.Dir = repo
			cmd.Env = gitEnv
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}

		initCache := filepath.Join(t.TempDir(), "init-cache")
		initPinnedSampleRepo(t, repo, "v4.0.0", srv40.checksumsSHA, srv40.server.URL, initCache)

		// Rewrite .mdf/config.yaml with CRLF + inline comments to verify parser resilience.
		cfgCRLF := "# header comment\r\nmdf_version: \"v4.0.0\" # pin ver\r\nmdf_checksums_sha256: '" + srv40.checksumsSHA + "' # pin sum\r\ntrunk: main\r\nmerge_mode: pr\r\n"
		if err := os.WriteFile(filepath.Join(repo, ".mdf", "config.yaml"), []byte(cfgCRLF), 0o644); err != nil {
			t.Fatal(err)
		}

		bootSh := filepath.Join(repo, ".agents", "skills", "mdf", "boot.sh")
		poisonDir, poisonMarker := makePoisonedPATH(t)

		// 1) Level 1 checksums.txt tamper -> binary download count MUST stay 0 and cacheRoot untouched!
		coldCache := filepath.Join(t.TempDir(), "cold-cache")
		srv40.binDownloads.Store(0)
		srv40.tamperSum.Store(true)
		code, stdout, stderr := runSubprocess(t, subDir, []string{
			"MDF_NO_SHIM=1",
			"MDF_CACHE_HOME=" + coldCache,
			"MDF_RELEASE_BASE_URL=" + srv40.server.URL,
			"PATH=" + poisonDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		}, "/bin/sh", bootSh, "status")
		srv40.tamperSum.Store(false)
		assertBootErrCode(t, code, stdout, stderr, ErrChecksumMismatch)
		if got := srv40.binDownloads.Load(); got != 0 {
			t.Fatalf("Level 1 tamper still downloaded binary %d times, want 0", got)
		}
		if _, err := os.Stat(coldCache); !os.IsNotExist(err) {
			t.Fatal("Level 1 tamper must not create cacheRoot")
		}
		if _, err := os.Stat(poisonMarker); !os.IsNotExist(err) {
			t.Fatal("poisoned PATH mdf was executed on Level 1 tamper")
		}

		// 2) Level 2 binary tamper -> slotDir must not be created!
		srv40.tamperBin.Store(true)
		code, stdout, stderr = runSubprocess(t, subDir, []string{
			"MDF_NO_SHIM=1",
			"MDF_CACHE_HOME=" + coldCache,
			"MDF_RELEASE_BASE_URL=" + srv40.server.URL,
			"PATH=" + poisonDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		}, "/bin/sh", bootSh, "status")
		srv40.tamperBin.Store(false)
		assertBootErrCode(t, code, stdout, stderr, ErrChecksumMismatch)
		if _, err := os.Stat(coldCache); !os.IsNotExist(err) {
			t.Fatal("Level 2 tamper must not create cacheRoot")
		}

		// 3) 404 fetch failure with poisoned PATH -> ERR_DIST_FETCH_FAILED and poisoned PATH never executed.
		srv40.force404.Store(true)
		code, stdout, stderr = runSubprocess(t, subDir, []string{
			"MDF_NO_SHIM=1",
			"MDF_CACHE_HOME=" + coldCache,
			"MDF_RELEASE_BASE_URL=" + srv40.server.URL,
			"PATH=" + poisonDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		}, "/bin/sh", bootSh, "status")
		srv40.force404.Store(false)
		assertBootErrCode(t, code, stdout, stderr, ErrAssetFetchFailed)
		if _, err := os.Stat(poisonMarker); !os.IsNotExist(err) {
			t.Fatal("poisoned PATH mdf was executed on 404")
		}

		// 4) Real cold start across /bin/sh, /bin/dash (if available), /bin/bash.
		shells := []string{"/bin/sh", "/bin/bash"}
		if _, err := os.Stat("/bin/dash"); err == nil {
			shells = append(shells, "/bin/dash")
		}
		for _, shBin := range shells {
			shCache := filepath.Join(t.TempDir(), "cache-"+filepath.Base(shBin))
			code, stdout, stderr := runSubprocess(t, subDir, []string{
				"MDF_NO_SHIM=1",
				"MDF_CACHE_HOME=" + shCache,
				"MDF_RELEASE_BASE_URL=" + srv40.server.URL,
			}, shBin, bootSh, "status")
			if code != 0 || stderr != "" || !strings.Contains(stdout, `"command": "status"`) {
				t.Fatalf("%s boot.sh status failed: code=%d stdout=%q stderr=%q", shBin, code, stdout, stderr)
			}
			// Verify slot materialized skill/ and .ready.
			pin, _ := ParsePin("v4.0.0", srv40.checksumsSHA)
			slotDir, _ := SlotDir(shCache, pin, HostTarget())
			for _, rel := range []string{".ready", "mdf", "skill/SKILL.md", "skill/agents/openai.yaml"} {
				if _, err := os.Stat(filepath.Join(slotDir, filepath.FromSlash(rel))); err != nil {
					t.Fatalf("%s cold start missing %s: %v", shBin, rel, err)
				}
			}

			// 5) Hot cache offline pass-through (server forced 404 -> still exits 0!).
			srv40.force404.Store(true)
			code, stdout, stderr = runSubprocess(t, subDir, []string{
				"MDF_NO_SHIM=1",
				"MDF_CACHE_HOME=" + shCache,
				"MDF_RELEASE_BASE_URL=" + srv40.server.URL,
			}, shBin, bootSh, "status")
			srv40.force404.Store(false)
			if code != 0 || stderr != "" || !strings.Contains(stdout, `"command": "status"`) {
				t.Fatalf("%s hot-cache offline pass-through failed: code=%d stdout=%q stderr=%q", shBin, code, stdout, stderr)
			}
		}
	})

	t.Run("minimal isolated PATH dual hash tools (shasum-only, sha256sum-only, neither)", func(t *testing.T) {
		repo := testutil.InitTempGitRepo(t)
		initCache := filepath.Join(t.TempDir(), "init-cache")
		initPinnedSampleRepo(t, repo, "v4.0.0", srv40.checksumsSHA, srv40.server.URL, initCache)
		bootSh := filepath.Join(repo, ".agents", "skills", "mdf", "boot.sh")

		makeMinimalPATH := func(includeHash string) string {
			dir := t.TempDir()
			baseTools := []string{"curl", "mktemp", "rm", "cp", "chmod", "dirname", "basename", "mkdir", "uname", "wc", "tr"}
			if includeHash != "" {
				baseTools = append(baseTools, includeHash)
			}
			for _, tool := range baseTools {
				p, err := exec.LookPath(tool)
				if err != nil {
					t.Skipf("host missing %s for minimal PATH test", tool)
				}
				if err := os.Symlink(p, filepath.Join(dir, tool)); err != nil {
					t.Fatal(err)
				}
			}
			return dir
		}

		for _, tool := range []string{"shasum", "sha256sum"} {
			if _, err := exec.LookPath(tool); err != nil {
				continue
			}
			minPath := makeMinimalPATH(tool)
			cRoot := filepath.Join(t.TempDir(), "cache-"+tool)
			code, stdout, stderr := runSubprocess(t, repo, []string{
				"MDF_NO_SHIM=1",
				"MDF_CACHE_HOME=" + cRoot,
				"MDF_RELEASE_BASE_URL=" + srv40.server.URL,
				"PATH=" + minPath,
			}, "/bin/sh", bootSh, "help")
			if code != 0 || stderr != "" || !strings.Contains(stdout, "MDF v4") {
				t.Fatalf("boot.sh with %s-only PATH failed: code=%d stdout=%q stderr=%q", tool, code, stdout, stderr)
			}
		}

		// Neither shasum nor sha256sum -> exact ERR_DIST_TOOLCHAIN_MISSING + zero cache writes.
		noHashPath := makeMinimalPATH("")
		cRootNone := filepath.Join(t.TempDir(), "cache-nohash")
		code, stdout, stderr := runSubprocess(t, repo, []string{
			"MDF_NO_SHIM=1",
			"MDF_CACHE_HOME=" + cRootNone,
			"MDF_RELEASE_BASE_URL=" + srv40.server.URL,
			"PATH=" + noHashPath,
		}, "/bin/sh", bootSh, "help")
		assertBootErrCode(t, code, stdout, stderr, ErrToolchainMissing)
		if _, err := os.Stat(cRootNone); !os.IsNotExist(err) {
			t.Fatal("missing hash tool must not create cacheRoot")
		}
	})

	t.Run("6-process concurrent cold start contention barrier", func(t *testing.T) {
		repo := testutil.InitTempGitRepo(t)
		initCache := filepath.Join(t.TempDir(), "init-cache")
		initPinnedSampleRepo(t, repo, "v4.0.0", srv40.checksumsSHA, srv40.server.URL, initCache)
		bootSh := filepath.Join(repo, ".agents", "skills", "mdf", "boot.sh")

		raceCache := filepath.Join(t.TempDir(), "race-cache")
		const workers = 6
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]string, workers)

		for i := 0; i < workers; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				code, stdout, stderr := runSubprocess(t, repo, []string{
					"MDF_NO_SHIM=1",
					"MDF_CACHE_HOME=" + raceCache,
					"MDF_RELEASE_BASE_URL=" + srv40.server.URL,
				}, "/bin/sh", bootSh, "status")
				if code != 0 || stderr != "" || !strings.Contains(stdout, `"ok": true`) {
					errs[i] = fmt.Sprintf("worker %d failed: code=%d stdout=%q stderr=%q", i, code, stdout, stderr)
				}
			}()
		}
		close(start)
		wg.Wait()
		for _, e := range errs {
			if e != "" {
				t.Fatal(e)
			}
		}

		// Verify zero .tmp.* residue under slotParent or inside slotDir.
		pin, _ := ParsePin("v4.0.0", srv40.checksumsSHA)
		slotDir, _ := SlotDir(raceCache, pin, HostTarget())
		for _, checkDir := range []string{filepath.Dir(slotDir), slotDir} {
			entries, err := os.ReadDir(checkDir)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".tmp.") {
					t.Fatalf("unexpected temp residue %s in %s", e.Name(), checkDir)
				}
			}
		}
	})

	t.Run("shim delegation v4.0.0 -> pinned v4.1.0 + zero PATH fallback + pin mismatch recovery", func(t *testing.T) {
		repo := testutil.InitTempGitRepo(t)
		initCache := filepath.Join(t.TempDir(), "init-cache")
		initPinnedSampleRepo(t, repo, "v4.1.0", srv41.checksumsSHA, srv41.server.URL, initCache)
		bootSh := filepath.Join(repo, ".agents", "skills", "mdf", "boot.sh")

		// Put v4.0.0 binary as `mdf` on PATH while repo pins v4.1.0.
		shimDir := t.TempDir()
		if err := os.Symlink(bin40, filepath.Join(shimDir, "mdf")); err != nil {
			t.Fatal(err)
		}
		shimCache := filepath.Join(t.TempDir(), "shim-cache")
		exportOut := filepath.Join(t.TempDir(), "shim-export")
		code, stdout, stderr := runSubprocess(t, repo, []string{
			"MDF_CACHE_HOME=" + shimCache,
			"MDF_RELEASE_BASE_URL=" + srv41.server.URL,
			"PATH=" + shimDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		}, "/bin/sh", bootSh, "__dist", "export-assets", "--out-dir", exportOut)
		if code != 0 || stderr != "" || stdout != "" {
			t.Fatalf("shim delegated boot.sh failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
		skillBytes, err := os.ReadFile(filepath.Join(exportOut, "SKILL.md"))
		if err != nil || !strings.Contains(string(skillBytes), "v4.1.0-variant") {
			t.Fatalf("shim did not execute pinned v4.1.0 binary (got SKILL.md len=%d)", len(skillBytes))
		}

		// When fetch 404s on empty cache, shim MUST fail ERR_DIST_FETCH_FAILED (never fall back to v4.0.0!).
		emptyCache := filepath.Join(t.TempDir(), "empty-cache")
		srv41.force404.Store(true)
		code, stdout, stderr = runSubprocess(t, repo, []string{
			"MDF_CACHE_HOME=" + emptyCache,
			"MDF_RELEASE_BASE_URL=" + srv41.server.URL,
			"PATH=" + shimDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		}, "/bin/sh", bootSh, "help")
		srv41.force404.Store(false)
		assertBootErrCode(t, code, stdout, stderr, ErrAssetFetchFailed)

		// Half-broken pin mismatch (appended duplicate anchor, subshell anchor in boot.sh, and same-line PS anchor in boot.ps1) -> ERR_PIN_MISMATCH, zero writes, then Upgrade recovers!
		rawBoot, err := os.ReadFile(bootSh)
		if err != nil {
			t.Fatal(err)
		}
		bootPs1 := filepath.Join(repo, ".agents", "skills", "mdf", "boot.ps1")
		rawPs1, err := os.ReadFile(bootPs1)
		if err != nil {
			t.Fatal(err)
		}

		// 1) Duplicate top-level assignment in boot.sh
		if err := os.WriteFile(bootSh, append(append([]byte(nil), rawBoot...), []byte("\nMDF_VERSION=\"v9.9.9\"\n")...), 0o755); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr = runSubprocess(t, repo, []string{
			"MDF_CACHE_HOME=" + emptyCache,
			"MDF_RELEASE_BASE_URL=" + srv41.server.URL,
			"PATH=" + shimDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		}, "/bin/sh", bootSh, "status")
		assertBootErrCode(t, code, stdout, stderr, errcode.ErrPinMismatch)

		// 2) Subshell assignment `(MDF_VERSION="v9.9.9")` in boot.sh with MDF_NO_SHIM=1 + warm cache + `help` (S1 alignment: `help` does not run LoadEffective, so boot.sh itself must reject)
		if err := os.WriteFile(bootSh, append(append([]byte(nil), rawBoot...), []byte("\n(MDF_VERSION=\"v9.9.9\")\n")...), 0o755); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr = runSubprocess(t, repo, []string{
			"MDF_NO_SHIM=1",
			"MDF_CACHE_HOME=" + shimCache,
			"MDF_RELEASE_BASE_URL=" + srv41.server.URL,
		}, "/bin/sh", bootSh, "help")
		assertBootErrCode(t, code, stdout, stderr, errcode.ErrPinMismatch)

		// 3) Same-line second `$MdfVersion` assignment in boot.ps1 with MDF_NO_SHIM=1 + warm cache + `help` (S1 alignment)
		if err := os.WriteFile(bootSh, rawBoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bootPs1, append(append([]byte(nil), rawPs1...), []byte("\nif ($MdfVersion -eq \"x\") { $MdfVersion = \"v9.9.9\" }\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr = runSubprocess(t, repo, []string{
			"MDF_NO_SHIM=1",
			"MDF_CACHE_HOME=" + shimCache,
			"MDF_RELEASE_BASE_URL=" + srv41.server.URL,
		}, "/bin/sh", bootSh, "help")
		assertBootErrCode(t, code, stdout, stderr, errcode.ErrPinMismatch)

		// Trusted Upgrade recovers in one step -> boot.sh succeeds again.
		if _, err := Upgrade(context.Background(), UpgradeOptions{
			RepoRoot:        repo,
			Version:         "v4.1.0",
			ChecksumsSHA256: srv41.checksumsSHA,
			ReleaseBaseURL:  srv41.server.URL,
			CacheRoot:       shimCache,
		}); err != nil {
			t.Fatalf("recovery Upgrade failed: %v", err)
		}
		code, stdout, stderr = runSubprocess(t, repo, []string{
			"MDF_CACHE_HOME=" + shimCache,
			"MDF_RELEASE_BASE_URL=" + srv41.server.URL,
		}, "/bin/sh", bootSh, "status")
		if code != 0 || stderr != "" || !strings.Contains(stdout, `"ok": true`) {
			t.Fatalf("post-recovery boot.sh failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
	})

	t.Run("source track exact 40-hex commit build and wrong SHA rejection", func(t *testing.T) {
		srcRepo, commitSHA := getSharedRealSourceRepo(t)
		repo := testutil.InitTempGitRepo(t)
		srcSum := "source:" + commitSHA

		// Write symmetric source-track pin directly into repo.
		assets := CurrentEmbeddedAssets()
		pin, err := ParsePin(commitSHA, srcSum)
		if err != nil {
			t.Fatal(err)
		}
		shBytes, err := RenderBootSh(assets.BootShTemplate, pin)
		if err != nil {
			t.Fatal(err)
		}
		psBytes, err := RenderBootPs1(assets.BootPs1Template, pin)
		if err != nil {
			t.Fatal(err)
		}
		cfgBytes, err := UpdateRepoConfigPin(nil, pin, "main", "pr")
		if err != nil {
			t.Fatal(err)
		}
		for rel, body := range map[string][]byte{
			".mdf/config.yaml":                      cfgBytes,
			".agents/skills/mdf/SKILL.md":           assets.SkillMD,
			".agents/skills/mdf/agents/openai.yaml": assets.OpenAIYAML,
			".agents/skills/mdf/boot.sh":            shBytes,
			".agents/skills/mdf/boot.ps1":           psBytes,
		} {
			full := filepath.Join(repo, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			perm := os.FileMode(0o644)
			if strings.HasSuffix(rel, ".sh") {
				perm = 0o755
			}
			if err := os.WriteFile(full, body, perm); err != nil {
				t.Fatal(err)
			}
		}

		bootSh := filepath.Join(repo, ".agents", "skills", "mdf", "boot.sh")
		srcCache := filepath.Join(t.TempDir(), "src-cache")
		code, stdout, stderr := runSubprocess(t, repo, []string{
			"MDF_NO_SHIM=1",
			"MDF_CACHE_HOME=" + srcCache,
			"MDF_SOURCE_REPO=" + srcRepo,
		}, "/bin/sh", bootSh, "status")
		if code != 0 || stderr != "" || !strings.Contains(stdout, `"ok": true`) {
			t.Fatalf("source-track boot.sh failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
		slotDir, _ := SlotDir(srcCache, pin, HostTarget())
		if _, err := os.Stat(filepath.Join(slotDir, ".ready")); err != nil {
			t.Fatalf("source slot .ready missing at %s: %v", slotDir, err)
		}

		// Wrong 40-hex commit SHA -> ERR_DIST_SOURCE_REV_MISMATCH + poisoned PATH never triggered.
		wrongSHA := strings.Repeat("e", 40)
		wrongPin, _ := ParsePin(wrongSHA, "source:"+wrongSHA)
		wSh, _ := RenderBootSh(assets.BootShTemplate, wrongPin)
		wPs, _ := RenderBootPs1(assets.BootPs1Template, wrongPin)
		wCfg, _ := UpdateRepoConfigPin(nil, wrongPin, "main", "pr")
		_ = os.WriteFile(filepath.Join(repo, ".mdf", "config.yaml"), wCfg, 0o644)
		_ = os.WriteFile(filepath.Join(repo, ".agents", "skills", "mdf", "boot.sh"), wSh, 0o755)
		_ = os.WriteFile(filepath.Join(repo, ".agents", "skills", "mdf", "boot.ps1"), wPs, 0o644)

		poisonDir, poisonMarker := makePoisonedPATH(t)
		badCache := filepath.Join(t.TempDir(), "bad-src-cache")
		code, stdout, stderr = runSubprocess(t, repo, []string{
			"MDF_NO_SHIM=1",
			"MDF_CACHE_HOME=" + badCache,
			"MDF_SOURCE_REPO=" + srcRepo,
			"PATH=" + poisonDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		}, "/bin/sh", bootSh, "status")
		assertBootErrCode(t, code, stdout, stderr, ErrSourceRevMismatch)
		if _, err := os.Stat(poisonMarker); !os.IsNotExist(err) {
			t.Fatal("poisoned PATH mdf executed on source rev mismatch")
		}
	})
}

func findPowerShellBin() string {
	for _, name := range []string{"pwsh", "powershell"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

func TestBootPs1RealColdStartMatrixN4B5(t *testing.T) {
	psBin := findPowerShellBin()
	if psBin == "" {
		t.Skip("pwsh/powershell not found in PATH; skipping real PowerShell cold-start E2E (never faked with static checks)")
	}
	t.Parallel()

	bin40 := getSharedHostMDFBin(t)
	srv40 := startMockReleaseServer(t, bin40)
	bin41 := getSharedV41VariantBin(t)
	srv41 := startMockReleaseServer(t, bin41)

	runPs1 := func(t *testing.T, dir string, extraEnv []string, ps1Path string, args ...string) (int, string, string) {
		t.Helper()
		fullArgs := append([]string{"-NoLogo", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", ps1Path}, args...)
		return runSubprocess(t, dir, extraEnv, psBin, fullArgs...)
	}

	// Scenarios: cold start, Level1/2 verify, Directory::Move contention, collision/obstruction, hot cache, spaces/quotes/CRLF.
	t.Run("matrix", func(t *testing.T) {
		parent := t.TempDir()
		repo := filepath.Join(parent, "ps repo 'with spaces'")
		if err := os.MkdirAll(repo, 0o755); err != nil {
			t.Fatal(err)
		}
		gitEnv := cleanGitEnv(os.Environ())
		for _, args := range [][]string{
			{"init"},
			{"config", "user.name", "MDF PS"},
			{"config", "user.email", "ps@example.invalid"},
			{"config", "commit.gpgsign", "false"},
		} {
			cmd := exec.Command("git", args...)
			cmd.Dir = repo
			cmd.Env = gitEnv
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("# ps sample\n"), 0o644)
		for _, args := range [][]string{{"add", "."}, {"commit", "-m", "init"}} {
			cmd := exec.Command("git", args...)
			cmd.Dir = repo
			cmd.Env = gitEnv
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}

		initCache := filepath.Join(t.TempDir(), "init-cache")
		initPinnedSampleRepo(t, repo, "v4.0.0", srv40.checksumsSHA, srv40.server.URL, initCache)
		cfgCRLF := "# ps comment\r\nmdf_version: \"v4.0.0\" # ver\r\nmdf_checksums_sha256: '" + srv40.checksumsSHA + "'\r\ntrunk: main\r\nmerge_mode: pr\r\n"
		_ = os.WriteFile(filepath.Join(repo, ".mdf", "config.yaml"), []byte(cfgCRLF), 0o644)
		bootPs1 := filepath.Join(repo, ".agents", "skills", "mdf", "boot.ps1")

		// 1) Level 1 tamper -> binary download count == 0 & cacheRoot untouched.
		coldCache := filepath.Join(t.TempDir(), "ps-cold-cache")
		srv40.binDownloads.Store(0)
		srv40.tamperSum.Store(true)
		code, stdout, stderr := runPs1(t, repo, []string{
			"MDF_NO_SHIM=1",
			"MDF_CACHE_HOME=" + coldCache,
			"MDF_RELEASE_BASE_URL=" + srv40.server.URL,
		}, bootPs1, "status")
		srv40.tamperSum.Store(false)
		assertBootErrCode(t, code, stdout, stderr, ErrChecksumMismatch)
		if got := srv40.binDownloads.Load(); got != 0 {
			t.Fatalf("boot.ps1 Level 1 tamper still downloaded binary %d times", got)
		}
		if _, err := os.Stat(coldCache); !os.IsNotExist(err) {
			t.Fatal("boot.ps1 Level 1 tamper created cacheRoot")
		}

		// 2) Level 2 tamper -> ERR_DIST_CHECKSUM_MISMATCH & cacheRoot untouched.
		srv40.tamperBin.Store(true)
		code, stdout, stderr = runPs1(t, repo, []string{
			"MDF_NO_SHIM=1",
			"MDF_CACHE_HOME=" + coldCache,
			"MDF_RELEASE_BASE_URL=" + srv40.server.URL,
		}, bootPs1, "status")
		srv40.tamperBin.Store(false)
		assertBootErrCode(t, code, stdout, stderr, ErrChecksumMismatch)
		if _, err := os.Stat(coldCache); !os.IsNotExist(err) {
			t.Fatal("boot.ps1 Level 2 tamper created cacheRoot")
		}

		// 3) 4-process concurrent cold start Directory::Move contention -> all exit 0, zero .tmp.* residue.
		raceCache := filepath.Join(t.TempDir(), "ps-race-cache")
		const workers = 4
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]string, workers)
		for i := 0; i < workers; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				code, stdout, stderr := runPs1(t, repo, []string{
					"MDF_NO_SHIM=1",
					"MDF_CACHE_HOME=" + raceCache,
					"MDF_RELEASE_BASE_URL=" + srv40.server.URL,
				}, bootPs1, "status")
				if code != 0 || stderr != "" || !strings.Contains(stdout, `"ok": true`) {
					errs[i] = fmt.Sprintf("pwsh worker %d failed: code=%d stdout=%q stderr=%q", i, code, stdout, stderr)
				}
			}()
		}
		close(start)
		wg.Wait()
		for _, e := range errs {
			if e != "" {
				t.Fatal(e)
			}
		}

		// 4) Hot cache offline pass-through.
		srv40.force404.Store(true)
		code, stdout, stderr = runPs1(t, repo, []string{
			"MDF_NO_SHIM=1",
			"MDF_CACHE_HOME=" + raceCache,
			"MDF_RELEASE_BASE_URL=" + srv40.server.URL,
		}, bootPs1, "status")
		srv40.force404.Store(false)
		if code != 0 || stderr != "" || !strings.Contains(stdout, `"ok": true`) {
			t.Fatalf("boot.ps1 hot-cache offline failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
		}

		// 5) Digest collision slot classification -> ERR_DIST_CHECKSUM_MISMATCH.
		pin40, _ := ParsePin("v4.0.0", srv40.checksumsSHA)
		collCache := filepath.Join(t.TempDir(), "ps-coll-cache")
		collSlot, _ := SlotDir(collCache, pin40, HostTarget())
		if err := os.MkdirAll(filepath.Join(collSlot, "skill", "agents"), 0o755); err != nil {
			t.Fatal(err)
		}
		otherSum := srv40.checksumsSHA[:16] + strings.Repeat("0", 48)
		if otherSum == srv40.checksumsSHA {
			otherSum = srv40.checksumsSHA[:16] + strings.Repeat("1", 48)
		}
		collMarker, _ := json.MarshalIndent(ReadyMarker{
			SchemaVersion:      1,
			Track:              TrackRelease,
			Version:            "v4.0.0",
			PinChecksumsSHA256: otherSum,
			BinarySHA256:       strings.Repeat("a", 64),
			SkillMDSHA256:      strings.Repeat("b", 64),
			OpenAIYAMLSHA256:   strings.Repeat("c", 64),
			GOOS:               HostTarget().GOOS,
			GOARCH:             HostTarget().GOARCH,
		}, "", "  ")
		_ = os.WriteFile(filepath.Join(collSlot, ".ready"), collMarker, 0o644)
		code, stdout, stderr = runPs1(t, repo, []string{
			"MDF_NO_SHIM=1",
			"MDF_CACHE_HOME=" + collCache,
			"MDF_RELEASE_BASE_URL=" + srv40.server.URL,
		}, bootPs1, "status")
		assertBootErrCode(t, code, stdout, stderr, ErrChecksumMismatch)

		// 6) Obstructed slot classification -> ERR_INTERNAL and custom file preserved untouched.
		obsCache := filepath.Join(t.TempDir(), "ps-obs-cache")
		obsSlot, _ := SlotDir(obsCache, pin40, HostTarget())
		if err := os.MkdirAll(obsSlot, 0o755); err != nil {
			t.Fatal(err)
		}
		customFile := filepath.Join(obsSlot, "keep-me.txt")
		_ = os.WriteFile(customFile, []byte("precious"), 0o644)
		code, stdout, stderr = runPs1(t, repo, []string{
			"MDF_NO_SHIM=1",
			"MDF_CACHE_HOME=" + obsCache,
			"MDF_RELEASE_BASE_URL=" + srv40.server.URL,
		}, bootPs1, "status")
		assertBootErrCode(t, code, stdout, stderr, errcode.ErrInternal)
		if raw, err := os.ReadFile(customFile); err != nil || string(raw) != "precious" {
			t.Fatalf("obstructed slot custom file not preserved: err=%v raw=%q", err, raw)
		}

		// 7) Paired negative cases (F1 / #103): valid JSON .ready with missing fields or non-object root
		// under StrictMode -> exact mdf: [ERR_INTERNAL], empty stdout, zero uncaught PS exceptions,
		// original slot & other-process temp files untouched, own WorkTmp & StageDir cleaned up,
		// and in-place recovery succeeds once obstruction is cleared.
		malformedReadyCases := []struct {
			name      string
			readyJSON string
			recover   bool
		}{
			{name: "empty-object", readyJSON: `{}`, recover: true},
			{name: "missing-pin", readyJSON: `{"schema_version":1}`, recover: false},
			{name: "missing-fields", readyJSON: `{"schema_version":1,"pin_checksums_sha256":"` + srv40.checksumsSHA + `"}`, recover: false},
			{name: "json-array", readyJSON: `[]`, recover: false},
		}
		for _, tc := range malformedReadyCases {
			tc := tc
			t.Run("malformed-ready/"+tc.name, func(t *testing.T) {
				t.Parallel()
				jsonObsCache := filepath.Join(t.TempDir(), "ps-json-obs-"+tc.name)
				psWorkTmp := filepath.Join(t.TempDir(), "ps-work-tmp-"+tc.name)
				if err := os.MkdirAll(psWorkTmp, 0o755); err != nil {
					t.Fatal(err)
				}
				jsonObsSlot, _ := SlotDir(jsonObsCache, pin40, HostTarget())
				slotParent := filepath.Dir(jsonObsSlot)
				if err := os.MkdirAll(jsonObsSlot, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(jsonObsSlot, ".ready"), []byte(tc.readyJSON), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(jsonObsSlot, "keep-me.txt"), []byte("slot-precious"), 0o644); err != nil {
					t.Fatal(err)
				}
				otherStageDir := filepath.Join(slotParent, ".tmp.999999.otherproc00000000")
				if err := os.MkdirAll(otherStageDir, 0o755); err != nil {
					t.Fatal(err)
				}
				otherStageFile := filepath.Join(otherStageDir, "in-flight.txt")
				if err := os.WriteFile(otherStageFile, []byte("other-stage"), 0o644); err != nil {
					t.Fatal(err)
				}
				otherWorkDir := filepath.Join(psWorkTmp, "mdf-boot-work-999999-otherproc0000000")
				if err := os.MkdirAll(otherWorkDir, 0o755); err != nil {
					t.Fatal(err)
				}
				otherWorkFile := filepath.Join(otherWorkDir, "keep.txt")
				if err := os.WriteFile(otherWorkFile, []byte("other-work"), 0o644); err != nil {
					t.Fatal(err)
				}

				repoSnap := testutil.SnapshotDir(t, repo)
				slotSnap := testutil.SnapshotDir(t, jsonObsSlot)
				otherStageSnap := testutil.SnapshotDir(t, otherStageDir)
				otherWorkSnap := testutil.SnapshotDir(t, otherWorkDir)

				runEnv := []string{
					"MDF_NO_SHIM=1",
					"MDF_CACHE_HOME=" + jsonObsCache,
					"MDF_RELEASE_BASE_URL=" + srv40.server.URL,
					"TMPDIR=" + psWorkTmp,
					"TMP=" + psWorkTmp,
					"TEMP=" + psWorkTmp,
				}
				code, stdout, stderr := runPs1(t, repo, runEnv, bootPs1, "status")
				assertBootErrCode(t, code, stdout, stderr, errcode.ErrInternal)
				for _, forbidden := range []string{"PropertyNotFoundException", "ParentContainsErrorRecordException", "cannot be found on this object"} {
					if strings.Contains(stderr, forbidden) {
						t.Fatalf("case %s leaked uncaught PowerShell exception (%q) in stderr:\n%s", tc.name, forbidden, stderr)
					}
				}
				testutil.AssertRepoUnchanged(t, repo, repoSnap)
				testutil.AssertRepoUnchanged(t, jsonObsSlot, slotSnap)
				testutil.AssertRepoUnchanged(t, otherStageDir, otherStageSnap)
				testutil.AssertRepoUnchanged(t, otherWorkDir, otherWorkSnap)

				// Own StageDir (.tmp.<pid>.*) in slotParent must be cleaned up while sibling remains.
				parentEntries, err := os.ReadDir(slotParent)
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range parentEntries {
					if e.Name() != filepath.Base(jsonObsSlot) && e.Name() != filepath.Base(otherStageDir) {
						t.Fatalf("case %s left unexpected entry %q in slotParent %s", tc.name, e.Name(), slotParent)
					}
				}
				// Own WorkTmp (mdf-boot-work-<pid>-*) in psWorkTmp must be cleaned up while sibling remains.
				workEntries, err := os.ReadDir(psWorkTmp)
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range workEntries {
					if strings.HasPrefix(e.Name(), "mdf-boot-work-") && e.Name() != filepath.Base(otherWorkDir) {
						t.Fatalf("case %s leaked own WorkTmp %q in %s", tc.name, e.Name(), psWorkTmp)
					}
				}

				if tc.recover {
					if err := os.RemoveAll(jsonObsSlot); err != nil {
						t.Fatal(err)
					}
					code, stdout, stderr = runPs1(t, repo, runEnv, bootPs1, "status")
					if code != 0 || stderr != "" || !strings.Contains(stdout, `"ok": true`) {
						t.Fatalf("case %s paired recovery failed: code=%d stdout=%q stderr=%q", tc.name, code, stdout, stderr)
					}
					if _, err := os.Stat(filepath.Join(jsonObsSlot, ".ready")); err != nil {
						t.Fatalf("case %s recovery missing .ready: %v", tc.name, err)
					}
					testutil.AssertRepoUnchanged(t, otherStageDir, otherStageSnap)
					testutil.AssertRepoUnchanged(t, otherWorkDir, otherWorkSnap)
				}
			})
		}
	})

	// Scenarios: shim delegation, duplicate case-variant anchor rejection, and source track.
	t.Run("tracks", func(t *testing.T) {
		repo := testutil.InitTempGitRepo(t)
		initCache := filepath.Join(t.TempDir(), "init-cache")
		initPinnedSampleRepo(t, repo, "v4.1.0", srv41.checksumsSHA, srv41.server.URL, initCache)
		bootPs1 := filepath.Join(repo, ".agents", "skills", "mdf", "boot.ps1")

		// Shim delegation: v4.0.0 shim executes pinned v4.1.0.
		shimCache := filepath.Join(t.TempDir(), "ps-shim-cache")
		exportOut := filepath.Join(t.TempDir(), "ps-shim-export")
		code, stdout, stderr := runPs1(t, repo, []string{
			"MDF_SHIM=" + bin40,
			"MDF_CACHE_HOME=" + shimCache,
			"MDF_RELEASE_BASE_URL=" + srv41.server.URL,
		}, bootPs1, "__dist", "export-assets", "--out-dir", exportOut)
		if code != 0 || stderr != "" || stdout != "" {
			t.Fatalf("boot.ps1 shim delegation failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
		skillBytes, err := os.ReadFile(filepath.Join(exportOut, "SKILL.md"))
		if err != nil || !strings.Contains(string(skillBytes), "v4.1.0-variant") {
			t.Fatalf("boot.ps1 shim did not execute v4.1.0 binary")
		}

		// Appended case-variant `$mdfversion = 'v9.9.9'` -> ERR_PIN_MISMATCH.
		rawPs, _ := os.ReadFile(bootPs1)
		_ = os.WriteFile(bootPs1, append(rawPs, []byte("\n$mdfversion = 'v9.9.9'\n")...), 0o644)
		code, stdout, stderr = runPs1(t, repo, []string{
			"MDF_NO_SHIM=1",
			"MDF_CACHE_HOME=" + shimCache,
			"MDF_RELEASE_BASE_URL=" + srv41.server.URL,
		}, bootPs1, "status")
		assertBootErrCode(t, code, stdout, stderr, errcode.ErrPinMismatch)

		// Source track via pwsh.
		srcRepo, commitSHA := getSharedRealSourceRepo(t)
		srcCache := filepath.Join(t.TempDir(), "ps-src-cache")
		if _, err := Upgrade(context.Background(), UpgradeOptions{
			RepoRoot:        repo,
			Version:         commitSHA,
			ChecksumsSHA256: "source:" + commitSHA,
			SourceRepo:      srcRepo,
			CacheRoot:       srcCache,
		}); err != nil {
			t.Fatalf("upgrade to source track failed: %v", err)
		}
		freshSrcCache := filepath.Join(t.TempDir(), "ps-src-cold-cache")
		code, stdout, stderr = runPs1(t, repo, []string{
			"MDF_NO_SHIM=1",
			"MDF_CACHE_HOME=" + freshSrcCache,
			"MDF_SOURCE_REPO=" + srcRepo,
		}, bootPs1, "status")
		if code != 0 || stderr != "" || !strings.Contains(stdout, `"ok": true`) {
			t.Fatalf("boot.ps1 source-track cold start failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
	})
}
