package dist

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

var (
	sharedExit7Once sync.Once
	sharedExit7Bin  string
	sharedExit7Err  error
	sharedExit0Once sync.Once
	sharedExit0Bin  string
	sharedExit0Err  error
)

func buildStubGoBinary(t *testing.T, exitCode int) string {
	t.Helper()
	build := func() (string, error) {
		srcDir, err := os.MkdirTemp("", fmt.Sprintf("mdf-dist-stub-%d-*", exitCode))
		if err != nil {
			return "", err
		}
		// Initialize a clean temporary git repo so -buildvcs=true embeds vcs.revision.
		initGit := func(args ...string) error {
			cmd := exec.Command("git", args...)
			cmd.Dir = srcDir
			cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("git %v: %w\n%s", args, err, out)
			}
			return nil
		}
		if err := initGit("init"); err != nil {
			return "", err
		}
		_ = initGit("config", "user.name", "MDF Stub")
		_ = initGit("config", "user.email", "stub@example.invalid")
		_ = initGit("config", "commit.gpgsign", "false")
		_ = initGit("config", "--local", "gc.auto", "0")
		_ = initGit("config", "--local", "maintenance.auto", "false")

		if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte("module example.com/mdfstub\n\ngo 1.23\n"), 0o644); err != nil {
			return "", err
		}
		mainSrc := fmt.Sprintf("package main\nimport \"os\"\nfunc main() { os.Exit(%d) }\n", exitCode)
		if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(mainSrc), 0o644); err != nil {
			return "", err
		}
		if err := initGit("add", "."); err != nil {
			return "", err
		}
		if err := initGit("commit", "-m", "stub"); err != nil {
			return "", err
		}
		outDir, err := os.MkdirTemp("", fmt.Sprintf("mdf-dist-stub-out-%d-*", exitCode))
		if err != nil {
			return "", err
		}
		binPath := filepath.Join(outDir, HostTarget().BinaryName())
		cmd := exec.Command("go", "build", "-buildvcs=true", "-o", binPath, ".")
		cmd.Dir = srcDir
		cmd.Env = mergeEnv(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("go build stub: %w\n%s", err, out)
		}
		_ = os.RemoveAll(srcDir)
		return binPath, nil
	}

	if exitCode == 7 {
		sharedExit7Once.Do(func() { sharedExit7Bin, sharedExit7Err = build() })
		if sharedExit7Err != nil {
			t.Fatalf("build exit(7) stub: %v", sharedExit7Err)
		}
		return sharedExit7Bin
	}
	sharedExit0Once.Do(func() { sharedExit0Bin, sharedExit0Err = build() })
	if sharedExit0Err != nil {
		t.Fatalf("build exit(0) stub: %v", sharedExit0Err)
	}
	return sharedExit0Bin
}

func makePoisonedPATH(t *testing.T) (poisonDir, markerFile string) {
	t.Helper()
	poisonDir = t.TempDir()
	markerFile = filepath.Join(t.TempDir(), "path-mdf-executed")
	if runtime.GOOS == "windows" {
		script := fmt.Sprintf("@echo off\r\necho pwned > %q\r\nexit /b 99\r\n", markerFile)
		if err := os.WriteFile(filepath.Join(poisonDir, "mdf.cmd"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	} else {
		script := fmt.Sprintf("#!/bin/sh\necho pwned > %q\nexit 99\n", markerFile)
		if err := os.WriteFile(filepath.Join(poisonDir, "mdf"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return poisonDir, markerFile
}

func writeSymmetricPin(t *testing.T, repoDir, version, checksums string) {
	t.Helper()
	cfgDir := filepath.Join(repoDir, ".mdf")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := fmt.Sprintf("trunk: main\nmdf_version: %q\nmdf_checksums_sha256: %q\n", version, checksums)
	if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	thinDir := filepath.Join(repoDir, ".agents", "skills", "mdf")
	if err := os.MkdirAll(thinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bootSh := fmt.Sprintf("#!/bin/sh\nMDF_VERSION=%q\nMDF_CHECKSUMS_SHA256=%q\n", version, checksums)
	if err := os.WriteFile(filepath.Join(thinDir, "boot.sh"), []byte(bootSh), 0o755); err != nil {
		t.Fatal(err)
	}
	bootPs1 := fmt.Sprintf("$MdfVersion = %q\n$MdfChecksumsSha256 = %q\n", version, checksums)
	if err := os.WriteFile(filepath.Join(thinDir, "boot.ps1"), []byte(bootPs1), 0o644); err != nil {
		t.Fatal(err)
	}
}

func initMinimalGoSourceRepo(t *testing.T) (repoDir, commitSHA string) {
	t.Helper()
	repoDir = testutil.InitTempGitRepo(t)
	files := map[string]string{
		"go.mod": "module github.com/no7mks/mdf\n\ngo 1.23\n",
		"cmd/mdf/main.go": `package main
import (
	"fmt"
	"os"
)
func main() {
	if len(os.Args) > 1 && os.Args[1] == "help" {
		fmt.Println("MDF stub help")
		return
	}
	fmt.Println("MDF stub ok")
}
`,
		"skills/mdf/SKILL.md":           "# Source Track Skill\n",
		"skills/mdf/agents/openai.yaml": "name: mdf-source\n",
	}
	for rel, content := range files {
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("add", ".")
	runGit("commit", "-m", "add minimal go mdf source")
	commitSHA = runGit("rev-parse", "--verify", "HEAD^{commit}")
	return repoDir, commitSHA
}

func TestGitUnpinnedRepoNoopPass(t *testing.T) {
	// P-D1: Unpinned repo (no thin entry, no config pin) -> SkippedUnpinned: true, < 1ms, 0 cacheRoot touch.
	repo := testutil.InitTempGitRepo(t)
	cacheRoot := filepath.Join(t.TempDir(), "should-not-be-created")
	beforeRepo := testutil.SnapshotDir(t, repo)

	start := time.Now()
	res, err := EnsureRepo(context.Background(), repo, EnsureOptions{CacheRoot: cacheRoot})
	elapsed := time.Since(start)
	if err != nil || !res.SkippedUnpinned {
		t.Fatalf("expected SkippedUnpinned=true, got res=%+v err=%v", res, err)
	}
	if _, statErr := os.Lstat(cacheRoot); !os.IsNotExist(statErr) {
		t.Fatalf("cacheRoot must not be created for unpinned repo")
	}
	testutil.AssertRepoUnchanged(t, repo, beforeRepo)
	t.Logf("P-D1 unpinned EnsureRepo elapsed=%v", elapsed)
}

func TestGitSelfCheckFailureAndRecovery(t *testing.T) {
	// N-D5: Real statically built Go binary that exits 7 -> passes Level 1/2 & InspectBinaryFormat, fails SelfCheck with ERR_DIST_BUILD_FAILED, zero cacheRoot pollution.
	host := HostTarget()
	if err := host.Validate(); err != nil {
		t.Skipf("host %s/%s not in 6-target whitelist", host.GOOS, host.GOARCH)
	}

	exit7Path := buildStubGoBinary(t, 7)
	exit0Path := buildStubGoBinary(t, 0)
	exit7Bytes, err := os.ReadFile(exit7Path)
	if err != nil {
		t.Fatal(err)
	}
	exit0Bytes, err := os.ReadFile(exit0Path)
	if err != nil {
		t.Fatal(err)
	}

	mkSingleAssetBundle := func(binBytes []byte) (string, Pin) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, host.AssetName()), binBytes, 0o755); err != nil {
			t.Fatal(err)
		}
		sumTxt, err := FormatChecksums(map[string]string{host.AssetName(): SHA256Bytes(binBytes)})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ChecksumsFilename), []byte(sumTxt), 0o644); err != nil {
			t.Fatal(err)
		}
		pin, err := ParsePin("v4.0.0", SHA256Bytes([]byte(sumTxt)))
		if err != nil {
			t.Fatal(err)
		}
		return dir, pin
	}

	badDir, badPin := mkSingleAssetBundle(exit7Bytes)
	goodDir, goodPin := mkSingleAssetBundle(exit0Bytes)
	cacheRoot := t.TempDir()
	beforeCache := testutil.SnapshotDir(t, cacheRoot)

	_, err = Ensure(context.Background(), badPin, EnsureOptions{
		CacheRoot:         cacheRoot,
		Target:            host,
		ReleaseBaseURL:    dirFileURL(badDir),
		ResolveTargetDocs: validTestDocs(),
		SelfCheck:         true,
	})
	testutil.AssertErrCode(t, err, ErrBuildFailed)
	testutil.AssertRepoUnchanged(t, cacheRoot, beforeCache)

	// Paired recovery with exit(0) real Go static binary succeeds.
	res, err := Ensure(context.Background(), goodPin, EnsureOptions{
		CacheRoot:         cacheRoot,
		Target:            host,
		ReleaseBaseURL:    dirFileURL(goodDir),
		ResolveTargetDocs: validTestDocs(),
		SelfCheck:         true,
	})
	if err != nil || res.CacheHit {
		t.Fatalf("paired recovery with exit(0) binary failed: res=%+v err=%v", res, err)
	}
}

func TestGitConcurrentForkExecNoETXTBSY(t *testing.T) {
	t.Parallel()
	host := HostTarget()
	if err := host.Validate(); err != nil {
		t.Skipf("host %s/%s not in 6-target whitelist", host.GOOS, host.GOARCH)
	}

	exit0Path := buildStubGoBinary(t, 0)
	exit0Bytes, err := os.ReadFile(exit0Path)
	if err != nil {
		t.Fatal(err)
	}
	bundleDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(bundleDir, host.AssetName()), exit0Bytes, 0o755); err != nil {
		t.Fatal(err)
	}
	sumTxt, err := FormatChecksums(map[string]string{host.AssetName(): SHA256Bytes(exit0Bytes)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, ChecksumsFilename), []byte(sumTxt), 0o644); err != nil {
		t.Fatal(err)
	}
	pin, err := ParsePin("v4.0.0", SHA256Bytes([]byte(sumTxt)))
	if err != nil {
		t.Fatal(err)
	}

	// Hammer concurrent fork/exec (e.g. gitprobe or parallel callers) while Ensure
	// downloads, writes, and immediately self-checks the staged binary.
	forkBin := "git"
	forkArgs := []string{"--version"}
	if runtime.GOOS != "windows" {
		if p, err := exec.LookPath("true"); err == nil {
			forkBin = p
			forkArgs = nil
		}
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = exec.Command(forkBin, forkArgs...).Run()
				}
			}
		}()
	}
	defer func() {
		close(stop)
		wg.Wait()
	}()

	for i := 0; i < 12; i++ {
		cacheRoot := filepath.Join(t.TempDir(), fmt.Sprintf("cache-%d", i))
		res, err := Ensure(context.Background(), pin, EnsureOptions{
			CacheRoot:         cacheRoot,
			Target:            host,
			ReleaseBaseURL:    dirFileURL(bundleDir),
			ResolveTargetDocs: validTestDocs(),
			SelfCheck:         true,
		})
		if err != nil || res.CacheHit {
			t.Fatalf("iter %d Ensure(SelfCheck=true) under concurrent fork/exec failed: res=%+v err=%v", i, res, err)
		}
	}
}

func TestGitBuildReleaseAssetsSingleTargetAndSourceErrors(t *testing.T) {
	host := HostTarget()
	if err := host.Validate(); err != nil {
		t.Skipf("host %s/%s not in 6-target whitelist", host.GOOS, host.GOARCH)
	}
	t.Setenv("GOPROXY", "off")

	// 1) Real runGoBuild via BuildReleaseAssets on single host target in minimal Go repo + VerifyPrebuiltBundle SelfCheck=true
	srcRepo, sha := initMinimalGoSourceRepo(t)
	outDir := t.TempDir()
	res, err := BuildReleaseAssets(context.Background(), BuildOptions{
		RepoDir: srcRepo,
		OutDir:  outDir,
		Targets: []Target{host},
	})
	if err != nil {
		t.Fatalf("single-target BuildReleaseAssets failed: %v", err)
	}
	// Populate the remaining 5 synthetic targets with matching sha to test VerifyPrebuiltBundle(SelfCheck: true)
	for _, tg := range SupportedTargets() {
		if tg == host {
			continue
		}
		b := makeSynthBinary(tg, synthBuildInfoOpts{vcsRevision: sha})
		_ = os.WriteFile(filepath.Join(outDir, tg.AssetName()), b, 0o755)
		res.Assets[tg.AssetName()] = SHA256Bytes(b)
	}
	sumTxt, _ := FormatChecksums(res.Assets)
	_ = os.WriteFile(filepath.Join(outDir, ChecksumsFilename), []byte(sumTxt), 0o644)
	if _, err := VerifyPrebuiltBundle(context.Background(), outDir, VerifyBundleOptions{
		WantRevision:   sha,
		WantPkgPath:    DefaultMainPkgPath,
		WantModulePath: DefaultModulePath,
		SelfCheck:      true,
	}); err != nil {
		t.Fatalf("VerifyPrebuiltBundle(SelfCheck=true) failed: %v", err)
	}

	// 2) Add a second commit breaking cmd/mdf compilation & missing skill docs to test source-track error paths and historical-SHA clone fallback.
	runGit := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = srcRepo
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	// Commit 2: missing SKILL.md -> ERR_DIST_BUILD_FAILED
	_ = os.Remove(filepath.Join(srcRepo, "skills", "mdf", "SKILL.md"))
	runGit("add", "-A")
	runGit("commit", "-m", "remove skill md")
	noSkillSHA := runGit("rev-parse", "--verify", "HEAD^{commit}")

	// Commit 3: restore SKILL.md, break Go syntax -> ERR_DIST_BUILD_FAILED (covers runGoBuild failure)
	_ = os.WriteFile(filepath.Join(srcRepo, "skills", "mdf", "SKILL.md"), []byte("# ok\n"), 0o644)
	_ = os.WriteFile(filepath.Join(srcRepo, "cmd", "mdf", "main.go"), []byte("package main\nfunc main( { broken\n"), 0o644)
	runGit("add", "-A")
	runGit("commit", "-m", "break go syntax")
	brokenGoSHA := runGit("rev-parse", "--verify", "HEAD^{commit}")

	cacheRoot := t.TempDir()
	before := testutil.SnapshotDir(t, cacheRoot)

	noSkillPin, _ := ParsePin(noSkillSHA, "source:"+noSkillSHA)
	_, err = Ensure(context.Background(), noSkillPin, EnsureOptions{CacheRoot: cacheRoot, Target: host, SourceRepo: srcRepo})
	testutil.AssertErrCode(t, err, ErrBuildFailed)
	testutil.AssertRepoUnchanged(t, cacheRoot, before)

	brokenPin, _ := ParsePin(brokenGoSHA, "source:"+brokenGoSHA)
	_, err = Ensure(context.Background(), brokenPin, EnsureOptions{CacheRoot: cacheRoot, Target: host, SourceRepo: srcRepo})
	testutil.AssertErrCode(t, err, ErrBuildFailed)
	testutil.AssertRepoUnchanged(t, cacheRoot, before)

	// Historical non-tip commit `sha` succeeds via clone fallback when shallow fetch by SHA is unsupported!
	histPin, _ := ParsePin(sha, "source:"+sha)
	histRes, err := Ensure(context.Background(), histPin, EnsureOptions{CacheRoot: cacheRoot, Target: host, SourceRepo: srcRepo, SelfCheck: true})
	if err != nil || histRes.CacheHit {
		t.Fatalf("historical non-tip commit source build failed: res=%+v err=%v", histRes, err)
	}
}

func TestGitSourceTrackAndPairedNegatives(t *testing.T) {
	host := HostTarget()
	if err := host.Validate(); err != nil {
		t.Skipf("host %s/%s not in 6-target whitelist", host.GOOS, host.GOARCH)
	}
	srcRepo, sha := initMinimalGoSourceRepo(t)
	poisonDir, markerFile := makePoisonedPATH(t)
	t.Setenv("PATH", poisonDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GOPROXY", "off")

	targetRepo := testutil.InitTempGitRepo(t)
	cacheRoot := t.TempDir()

	// N-D1 via EnsureRepo: SemVer with +build (accepted by config.isValidSemVer, rejected by dist.ParsePin)
	writeSymmetricPin(t, targetRepo, "v4.0.0+build.1", strings.Repeat("a", 64))
	beforeRepo := testutil.SnapshotDir(t, targetRepo)
	beforeCache := testutil.SnapshotDir(t, cacheRoot)
	_, err := EnsureRepo(context.Background(), targetRepo, EnsureOptions{
		CacheRoot:         cacheRoot,
		Target:            host,
		ReleaseBaseURL:    "http://127.0.0.1:1",
		ResolveTargetDocs: validTestDocs(),
	})
	testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)
	testutil.AssertRepoUnchanged(t, targetRepo, beforeRepo)
	testutil.AssertRepoUnchanged(t, cacheRoot, beforeCache)

	// Set valid symmetric source pin on targetRepo
	writeSymmetricPin(t, targetRepo, sha, "source:"+sha)
	beforeRepo = testutil.SnapshotDir(t, targetRepo)

	// N-D1: SourceRepo starting with '-' -> ERR_INVALID_USAGE (flag injection protection)
	_, err = EnsureRepo(context.Background(), targetRepo, EnsureOptions{
		CacheRoot:  cacheRoot,
		Target:     host,
		SourceRepo: "-upload-pack=evil",
	})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	testutil.AssertRepoUnchanged(t, cacheRoot, beforeCache)

	// N-D7: Missing go or git -> ERR_DIST_TOOLCHAIN_MISSING, poisoned PATH/mdf NEVER executed!
	for _, missingTool := range []string{"go", "git"} {
		_, err = EnsureRepo(context.Background(), targetRepo, EnsureOptions{
			CacheRoot:  cacheRoot,
			Target:     host,
			SourceRepo: srcRepo,
			LookPath: func(name string) (string, error) {
				if name == missingTool {
					return "", exec.ErrNotFound
				}
				return exec.LookPath(name)
			},
		})
		testutil.AssertErrCode(t, err, ErrToolchainMissing)
		testutil.AssertRepoUnchanged(t, targetRepo, beforeRepo)
		testutil.AssertRepoUnchanged(t, cacheRoot, beforeCache)
	}

	// N-D8a: Non-existent 40-hex commit SHA -> ERR_DIST_SOURCE_REV_MISMATCH, poisoned PATH/mdf NEVER executed!
	missingSHA := strings.Repeat("9", 40)
	missingPin, _ := ParsePin(missingSHA, "source:"+missingSHA)
	_, err = Ensure(context.Background(), missingPin, EnsureOptions{
		CacheRoot:  cacheRoot,
		Target:     host,
		SourceRepo: srcRepo,
		SelfCheck:  true,
	})
	testutil.AssertErrCode(t, err, ErrSourceRevMismatch)
	testutil.AssertRepoUnchanged(t, cacheRoot, beforeCache)

	// N-D8b: Spoofed git whose rev-parse HEAD returns a different SHA -> ERR_DIST_SOURCE_REV_MISMATCH!
	if runtime.GOOS != "windows" {
		fakeGitDir := t.TempDir()
		fakeGit := filepath.Join(fakeGitDir, "git")
		script := "#!/bin/sh\nif [ \"$1\" = \"rev-parse\" ]; then echo 0000000000000000000000000000000000000000; exit 0; fi\nexit 0\n"
		if err := os.WriteFile(fakeGit, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		_, err = EnsureRepo(context.Background(), targetRepo, EnsureOptions{
			CacheRoot:  cacheRoot,
			Target:     host,
			SourceRepo: srcRepo,
			LookPath: func(name string) (string, error) {
				if name == "git" {
					return fakeGit, nil
				}
				return exec.LookPath(name)
			},
		})
		testutil.AssertErrCode(t, err, ErrSourceRevMismatch)
		testutil.AssertRepoUnchanged(t, cacheRoot, beforeCache)
	}

	// EnsureRepo with half-pin config (missing boot.{sh,ps1}) -> ERR_PIN_MISMATCH
	halfPinRepo := testutil.InitTempGitRepo(t)
	_ = os.MkdirAll(filepath.Join(halfPinRepo, ".mdf"), 0o755)
	_ = os.WriteFile(filepath.Join(halfPinRepo, ".mdf", "config.yaml"), []byte("trunk: main\nmdf_version: v4.0.0\n"), 0o644)
	_, err = EnsureRepo(context.Background(), halfPinRepo, EnsureOptions{CacheRoot: cacheRoot})
	testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)

	// Invalid config -> ERR_CONFIG_INVALID
	badCfgRepo := testutil.InitTempGitRepo(t)
	_ = os.MkdirAll(filepath.Join(badCfgRepo, ".mdf"), 0o755)
	_ = os.WriteFile(filepath.Join(badCfgRepo, ".mdf", "config.yaml"), []byte("trunk: main\nmodel: forbidden\n"), 0o644)
	_, err = EnsureRepo(context.Background(), badCfgRepo, EnsureOptions{CacheRoot: cacheRoot})
	testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)

	// Paired recovery: valid source track builds offline, caches at pure <40-hex-sha> path (no ':'), reads docs from checkout, passes help self-check.
	res, err := EnsureRepo(context.Background(), targetRepo, EnsureOptions{
		CacheRoot:  cacheRoot,
		Target:     host,
		SourceRepo: srcRepo,
		SelfCheck:  true,
	})
	if err != nil {
		t.Fatalf("source track EnsureRepo failed: %v", err)
	}
	wantSlot := filepath.Join(cacheRoot, "versions", "source", host.DirName(), sha)
	if res.SlotDir != wantSlot || res.CacheHit {
		t.Fatalf("unexpected source EnsureResult: %+v (want slot %q)", res, wantSlot)
	}
	if strings.Contains(filepath.Base(res.SlotDir), ":") {
		t.Fatalf("source slot dir leaf must not contain ':' : %q", res.SlotDir)
	}
	skillRaw, err := os.ReadFile(res.SkillMDPath)
	if err != nil || string(skillRaw) != "# Source Track Skill\n" {
		t.Fatalf("source skill doc mismatch: err=%v got=%q", err, skillRaw)
	}

	// Second call offline with missing go/git still succeeds via hot cache hit (< 1ms).
	hit, err := EnsureRepo(context.Background(), targetRepo, EnsureOptions{
		CacheRoot:  cacheRoot,
		Target:     host,
		SourceRepo: srcRepo,
		LookPath:   func(string) (string, error) { return "", exec.ErrNotFound },
	})
	if err != nil || !hit.CacheHit || hit.SlotDir != wantSlot {
		t.Fatalf("expected source hot cache hit, got res=%+v err=%v", hit, err)
	}

	// Assert poisoned PATH/mdf was NEVER executed across all negative and positive calls.
	if _, statErr := os.Stat(markerFile); !os.IsNotExist(statErr) {
		t.Fatalf("poisoned PATH/mdf was unexpectedly executed!")
	}

	// NB-3: Relative local SourceRepo path resolves against caller CWD even though git runs in tmpRoot.
	if wd, wdErr := os.Getwd(); wdErr == nil {
		if relRepo, relErr := filepath.Rel(wd, srcRepo); relErr == nil && !filepath.IsAbs(relRepo) {
			relCache := t.TempDir()
			relRes, err := EnsureRepo(context.Background(), targetRepo, EnsureOptions{
				CacheRoot:  relCache,
				Target:     host,
				SourceRepo: relRepo,
				SelfCheck:  false,
			})
			if err != nil || relRes.CacheHit {
				t.Fatalf("relative local SourceRepo %q failed: res=%+v err=%v", relRepo, relRes, err)
			}
			wantRelSlot := filepath.Join(relCache, "versions", "source", host.DirName(), sha)
			if relRes.SlotDir != wantRelSlot {
				t.Fatalf("relative SourceRepo slot = %q, want %q", relRes.SlotDir, wantRelSlot)
			}
		}
	}
}

func TestE2EReleaseSixPlatformBundleAndDualTrack(t *testing.T) {
	testutil.RequireReleaseTier(t)

	host := HostTarget()
	if err := host.Validate(); err != nil {
		t.Skipf("host %s/%s not in 6-target whitelist", host.GOOS, host.GOARCH)
	}
	repoRoot := findRepoRoot(t)
	ctx := context.Background()
	wantRev := resolveWantRevision(t, repoRoot)

	var bundleDir string
	var bundle BuildResult
	var err error

	if prebuiltDir, ok := lookupPrebuiltDir(t); ok {
		bundleDir = prebuiltDir
		bundle, err = VerifyPrebuiltBundle(ctx, bundleDir, VerifyBundleOptions{
			WantRevision:   wantRev,
			WantPkgPath:    DefaultMainPkgPath,
			WantModulePath: DefaultModulePath,
			SelfCheck:      true,
		})
		if err != nil {
			t.Fatalf("VerifyPrebuiltBundle(%q) failed: %v", bundleDir, err)
		}
	} else {
		if os.Getenv("GOBCO_STATS") != "" {
			t.Fatalf("[ERR_INVALID_USAGE] release-tier gobco requires MDF_DIST_PREBUILT_DIR")
		}
		bundleDir = t.TempDir()
		bundle, err = BuildReleaseAssets(ctx, BuildOptions{RepoDir: repoRoot, OutDir: bundleDir})
		if err != nil {
			t.Fatalf("BuildReleaseAssets failed: %v", err)
		}
		bundle, err = VerifyPrebuiltBundle(ctx, bundleDir, VerifyBundleOptions{
			WantRevision:   wantRev,
			WantPkgPath:    DefaultMainPkgPath,
			WantModulePath: DefaultModulePath,
			SelfCheck:      true,
		})
		if err != nil {
			t.Fatalf("VerifyPrebuiltBundle failed: %v", err)
		}
	}

	// Track 1: Release track offline activation via file:// + ResolveTargetDocs reading from verified commit tree.
	sampleRepo := testutil.InitTempGitRepo(t)
	writeSymmetricPin(t, sampleRepo, "v4.0.0-local", bundle.ChecksumsSHA256)
	cacheRoot := t.TempDir()

	skillBytes, err := os.ReadFile(filepath.Join(repoRoot, "skills", "mdf", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	yamlBytes, err := os.ReadFile(filepath.Join(repoRoot, "skills", "mdf", "agents", "openai.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	relRes, err := EnsureRepo(ctx, sampleRepo, EnsureOptions{
		CacheRoot:         cacheRoot,
		Target:            host,
		ReleaseBaseURL:    dirFileURL(bundleDir),
		ResolveTargetDocs: staticTargetDocs(skillBytes, yamlBytes),
		SelfCheck:         true,
	})
	if err != nil || relRes.CacheHit {
		t.Fatalf("release track EnsureRepo failed: res=%+v err=%v", relRes, err)
	}

	// Execute cached binary `mdf status` against sampleRepo.
	cmd := exec.Command(relRes.BinaryPath, "status")
	cmd.Dir = sampleRepo
	cmd.Env = mergeEnv(os.Environ(), "MDF_CONFIG_HOME="+t.TempDir(), "XDG_CONFIG_HOME="+t.TempDir())
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), `"ok": true`) {
		t.Fatalf("cached mdf status failed: err=%v out=%s", err, out)
	}

	// Hot cache hit check.
	relHit, err := EnsureRepo(ctx, sampleRepo, EnsureOptions{
		CacheRoot:         cacheRoot,
		Target:            host,
		ReleaseBaseURL:    "http://127.0.0.1:1",
		ResolveTargetDocs: staticTargetDocs(skillBytes, yamlBytes),
	})
	if err != nil || !relHit.CacheHit {
		t.Fatalf("expected release track hot hit: res=%+v err=%v", relHit, err)
	}

	// Track 2: Source track activation from local repo commit SHA.
	writeSymmetricPin(t, sampleRepo, wantRev, "source:"+wantRev)
	srcRes, err := EnsureRepo(ctx, sampleRepo, EnsureOptions{
		CacheRoot:  cacheRoot,
		Target:     host,
		SourceRepo: repoRoot,
		SelfCheck:  true,
	})
	if err != nil || srcRes.CacheHit {
		t.Fatalf("source track EnsureRepo failed: res=%+v err=%v", srcRes, err)
	}
	wantSrcSlot := filepath.Join(cacheRoot, "versions", "source", host.DirName(), wantRev)
	if srcRes.SlotDir != wantSrcSlot {
		t.Fatalf("source slot = %q, want %q", srcRes.SlotDir, wantSrcSlot)
	}
}
