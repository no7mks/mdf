package dist

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

var (
	sharedHostMDFOnce    sync.Once
	sharedHostMDFBin     string
	sharedHostMDFErr     error
	sharedV41VariantOnce sync.Once
	sharedV41VariantBin  string
	sharedV41VariantErr  error
)

// resolvePrebuiltHostMDFBin verifies a prebuilt 4-platform release bundle against wantRev
// and returns the read-only host binary asset path without falling back to local compilation.
func resolvePrebuiltHostMDFBin(ctx context.Context, prebuiltDir, wantRev string, host Target) (string, error) {
	if err := host.Validate(); err != nil {
		return "", err
	}
	if _, err := VerifyPrebuiltBundle(ctx, prebuiltDir, VerifyBundleOptions{
		WantRevision:   wantRev,
		WantPkgPath:    DefaultMainPkgPath,
		WantModulePath: DefaultModulePath,
		SelfCheck:      false,
	}); err != nil {
		return "", err
	}
	return filepath.Join(prebuiltDir, host.AssetName()), nil
}

// getSharedHostMDFBin reuses the verified prebuilt host binary when MDF_DIST_PREBUILT_DIR is set
// (failing fast without silent fallback on any verification error), or otherwise builds the
// current repo's cmd/mdf binary once per test process with -trimpath -buildvcs=true.
func getSharedHostMDFBin(t *testing.T) string {
	t.Helper()
	if prebuiltDir, ok := lookupPrebuiltDir(t); ok {
		repoRoot := findRepoRoot(t)
		wantRev := resolveWantRevision(t, repoRoot)
		sharedHostMDFOnce.Do(func() {
			sharedHostMDFBin, sharedHostMDFErr = resolvePrebuiltHostMDFBin(context.Background(), prebuiltDir, wantRev, HostTarget())
		})
		if sharedHostMDFErr != nil {
			t.Fatalf("verify prebuilt host mdf binary (%q): %v", prebuiltDir, sharedHostMDFErr)
		}
		return sharedHostMDFBin
	}
	sharedHostMDFOnce.Do(func() {
		sharedHostMDFBin, sharedHostMDFErr = buildMDFBinaryFromRepoCopy("")
	})
	if sharedHostMDFErr != nil {
		t.Fatalf("build shared host mdf binary: %v", sharedHostMDFErr)
	}
	return sharedHostMDFBin
}

// getSharedV41VariantBin builds a v4.1.0 variant mdf binary once per test process inside a
// clean temp git repo with modified embedded SKILL.md and boot.sh comment markers.
func getSharedV41VariantBin(t *testing.T) string {
	t.Helper()
	sharedV41VariantOnce.Do(func() {
		sharedV41VariantBin, sharedV41VariantErr = buildMDFBinaryFromRepoCopy("v4.1.0-variant")
	})
	if sharedV41VariantErr != nil {
		t.Fatalf("build shared v4.1.0 variant binary: %v", sharedV41VariantErr)
	}
	return sharedV41VariantBin
}

func findRepoRootForDist() (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	cur := wd
	for {
		if _, err := os.Stat(filepath.Join(cur, "go.mod")); err == nil {
			return cur, nil
		}
		next := filepath.Dir(cur)
		if next == cur {
			return "", fmt.Errorf("go.mod not found above %s", wd)
		}
		cur = next
	}
}

func cleanRepoRootCommit(repoRoot string) (string, bool) {
	gitEnv := cleanGitEnv(os.Environ())
	stCmd := exec.Command("git", "status", "--porcelain=v1")
	stCmd.Dir = repoRoot
	stCmd.Env = gitEnv
	stOut, err := stCmd.Output()
	if err != nil || len(bytes.TrimSpace(stOut)) != 0 {
		return "", false
	}
	revCmd := exec.Command("git", "rev-parse", "--verify", "HEAD^{commit}")
	revCmd.Dir = repoRoot
	revCmd.Env = gitEnv
	revOut, err := revCmd.Output()
	if err != nil {
		return "", false
	}
	sha := strings.TrimSpace(string(revOut))
	if !config.IsLowerHexLen(sha, 40) {
		return "", false
	}
	return sha, true
}

func buildMDFBinaryFromRepoCopy(variantTag string) (string, error) {
	repoRoot, err := findRepoRootForDist()
	if err != nil {
		return "", err
	}
	if variantTag == "" {
		if _, clean := cleanRepoRootCommit(repoRoot); clean {
			outDir, err := os.MkdirTemp("", "mdf-4b-bin-*")
			if err != nil {
				return "", err
			}
			binPath := filepath.Join(outDir, HostTarget().BinaryName())
			cmd := exec.Command("go", "build", "-buildvcs=true", "-o", binPath, "./cmd/mdf")
			cmd.Dir = repoRoot
			cmd.Env = mergeEnv(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off")
			if out, err := cmd.CombinedOutput(); err != nil {
				return "", fmt.Errorf("go build clean host: %w\n%s", err, out)
			}
			return binPath, nil
		}
	}
	tmpSrc, err := os.MkdirTemp("", "mdf-4b-src-*")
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
			if !info.Mode().IsRegular() {
				return nil
			}
			if strings.HasSuffix(info.Name(), "_test.go") {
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
			return "", fmt.Errorf("copy %s: %w", rel, err)
		}
	}

	if variantTag != "" {
		// Modify embedded SKILL.md and boot.sh comment so cross-version upgrade and legal boot.sh body changes are real.
		skillPath := filepath.Join(tmpSrc, "skills", "mdf", "SKILL.md")
		sb, err := os.ReadFile(skillPath)
		if err != nil {
			return "", err
		}
		sb = append(sb, []byte("\n<!-- variant: "+variantTag+" -->\n")...)
		if err := os.WriteFile(skillPath, sb, 0o644); err != nil {
			return "", err
		}

		bootShPath := filepath.Join(tmpSrc, "skills", "mdf", "boot.sh")
		bb, err := os.ReadFile(bootShPath)
		if err != nil {
			return "", err
		}
		bb = append(bb, []byte("# variant: "+variantTag+"\n")...)
		if err := os.WriteFile(bootShPath, bb, 0o755); err != nil {
			return "", err
		}

		ciPath := filepath.Join(tmpSrc, "skills", "mdf", "ci-headless.yml")
		cb, err := os.ReadFile(ciPath)
		if err != nil {
			return "", err
		}
		cb = append(cb, []byte("# variant: "+variantTag+"\n")...)
		if err := os.WriteFile(ciPath, cb, 0o644); err != nil {
			return "", err
		}
	}

	gitEnv := cleanGitEnv(os.Environ())
	runGit := func(args ...string) error {
		cmd := exec.Command("git", args...)
		cmd.Dir = tmpSrc
		cmd.Env = gitEnv
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %v: %w\n%s", args, err, out)
		}
		return nil
	}
	if err := runGit("init"); err != nil {
		return "", err
	}
	_ = runGit("config", "user.name", "MDF Builder")
	_ = runGit("config", "user.email", "builder@example.invalid")
	_ = runGit("config", "commit.gpgsign", "false")
	_ = runGit("config", "--local", "gc.auto", "0")
	_ = runGit("config", "--local", "maintenance.auto", "false")
	if err := runGit("add", "."); err != nil {
		return "", err
	}
	if err := runGit("commit", "-m", "fixture build "+variantTag); err != nil {
		return "", err
	}

	outDir, err := os.MkdirTemp("", "mdf-4b-bin-*")
	if err != nil {
		return "", err
	}
	binPath := filepath.Join(outDir, HostTarget().BinaryName())
	cmd := exec.Command("go", "build", "-buildvcs=true", "-o", binPath, "./cmd/mdf")
	cmd.Dir = tmpSrc
	cmd.Env = mergeEnv(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("go build %s: %w\n%s", variantTag, err, out)
	}
	return binPath, nil
}

type mockReleaseServer struct {
	server        *httptest.Server
	checksumsText string
	checksumsSHA  string
	binDownloads  atomic.Int32
	sumDownloads  atomic.Int32
	tamperSum     atomic.Bool
	tamperBin     atomic.Bool
	force404      atomic.Bool
}

func startMockReleaseServer(t *testing.T, hostBinPath string) *mockReleaseServer {
	t.Helper()
	hostBytes, err := os.ReadFile(hostBinPath)
	if err != nil {
		t.Fatal(err)
	}
	return startMockReleaseServerFromBytes(t, hostBytes, hostBinPath)
}

func startMockReleaseServerFromBytes(t *testing.T, hostBytes []byte, label string) *mockReleaseServer {
	t.Helper()
	hostTarget := HostTarget()
	assets := make(map[string][]byte, 4)
	sums := make(map[string]string, 4)
	for _, tgt := range SupportedTargets() {
		name := tgt.AssetName()
		if tgt == hostTarget {
			assets[name] = hostBytes
			sums[name] = SHA256Bytes(hostBytes)
		} else {
			synth := []byte("synth-non-host-" + name + "-" + label)
			assets[name] = synth
			sums[name] = SHA256Bytes(synth)
		}
	}
	csText, err := FormatChecksums(sums)
	if err != nil {
		t.Fatal(err)
	}
	m := &mockReleaseServer{
		checksumsText: csText,
		checksumsSHA:  SHA256Bytes([]byte(csText)),
	}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m.force404.Load() {
			http.NotFound(w, r)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/")
		if name == ChecksumsFilename {
			m.sumDownloads.Add(1)
			body := []byte(m.checksumsText)
			if m.tamperSum.Load() {
				body[0] ^= 0x01
			}
			_, _ = w.Write(body)
			return
		}
		if raw, ok := assets[name]; ok {
			m.binDownloads.Add(1)
			body := append([]byte(nil), raw...)
			if m.tamperBin.Load() {
				body[len(body)-1] ^= 0x01
			}
			_, _ = w.Write(body)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(m.server.Close)
	return m
}

func TestResolvePrebuiltHostMDFBinRejectsWrongRevisionAndRecovers(t *testing.T) {
	t.Parallel()
	host := HostTarget()
	if err := host.Validate(); err != nil {
		t.Skipf("host %s/%s not in 4-target whitelist", host.GOOS, host.GOARCH)
	}
	bundleDir := t.TempDir()
	makeSynthBundle(t, bundleDir, testRevA, nil)
	before := testutil.SnapshotDir(t, bundleDir)

	// Paired negative (#103): mismatched revision rejects with exact ErrBuildFailed and zero side effects.
	gotPath, err := resolvePrebuiltHostMDFBin(context.Background(), bundleDir, testRevB, host)
	testutil.AssertErrCode(t, err, ErrBuildFailed)
	if gotPath != "" {
		t.Fatalf("expected empty binary path on revision mismatch, got %q", gotPath)
	}
	testutil.AssertRepoUnchanged(t, bundleDir, before)

	// Paired recovery: matching revision succeeds in place and returns the read-only host asset path.
	gotPath, err = resolvePrebuiltHostMDFBin(context.Background(), bundleDir, testRevA, host)
	if err != nil {
		t.Fatalf("resolvePrebuiltHostMDFBin recovery failed: %v", err)
	}
	wantPath := filepath.Join(bundleDir, host.AssetName())
	if gotPath != wantPath {
		t.Fatalf("resolvePrebuiltHostMDFBin = %q, want %q", gotPath, wantPath)
	}
	testutil.AssertRepoUnchanged(t, bundleDir, before)
}

func TestEmbedRenderConfigPinAndGitignore(t *testing.T) {
	assets := CurrentEmbeddedAssets()
	if err := ValidateTargetAssets(assets); err != nil {
		t.Fatalf("CurrentEmbeddedAssets invalid: %v", err)
	}

	sha64 := strings.Repeat("a", 64)
	pin, err := ParsePin("4.0.0", sha64)
	if err != nil {
		t.Fatal(err)
	}

	// RenderBootSh self-verifies via ExtractBootShPin.
	shBytes, err := RenderBootSh(assets.BootShTemplate, pin)
	if err != nil {
		t.Fatalf("RenderBootSh failed: %v", err)
	}
	if strings.Contains(string(shBytes), bootVersionPlaceholder) || strings.Contains(string(shBytes), bootChecksumsPlaceholder) {
		t.Fatal("rendered boot script still contains placeholder")
	}

	// UpdateRepoConfigPin preserves comments, blank lines, and modules while keeping PinOnlyConfigChange true.
	existingYAML := "# top comment\n\ntrunk: v4\nmerge_mode: pr\n# modules comment\nmodules:\n  core:\n    path: internal/core\n    test_cmd: \"go test ./...\"\n"
	updated, err := UpdateRepoConfigPin([]byte(existingYAML), pin, "", "")
	if err != nil {
		t.Fatalf("UpdateRepoConfigPin insert failed: %v", err)
	}
	if !strings.Contains(string(updated), "# top comment") || !strings.Contains(string(updated), "# modules comment") {
		t.Fatalf("UpdateRepoConfigPin lost comments:\n%s", updated)
	}
	sha64b := strings.Repeat("b", 64)
	pin2, _ := ParsePin("v4.1.0", sha64b)
	updated2, err := UpdateRepoConfigPin(updated, pin2, "", "")
	if err != nil {
		t.Fatalf("UpdateRepoConfigPin replace failed: %v", err)
	}
	cfg2, err := config.ParseRepoConfigBytes(updated2)
	if err != nil || cfg2.MDFVersion != "v4.1.0" || cfg2.MDFChecksumsSHA256 != sha64b || cfg2.Modules["core"].Path != "internal/core" {
		t.Fatalf("unexpected updated config: %+v err=%v", cfg2, err)
	}

	// RenderUnpinnedRepoConfig must NOT emit empty pin keys.
	unpinned, err := RenderUnpinnedRepoConfig("v4", "local")
	if err != nil {
		t.Fatalf("RenderUnpinnedRepoConfig failed: %v", err)
	}
	if strings.Contains(string(unpinned), "mdf_version") || strings.Contains(string(unpinned), "mdf_checksums_sha256") {
		t.Fatalf("RenderUnpinnedRepoConfig leaked pin keys:\n%s", unpinned)
	}

	// EnsureManagedGitignore preserves rules and is idempotent.
	gi1 := EnsureManagedGitignore([]byte("*.log\n"))
	if !strings.Contains(string(gi1), "*.log") || !strings.Contains(string(gi1), "/.mdf/tmp/") || !strings.Contains(string(gi1), "/.test-reports/") {
		t.Fatalf("unexpected gitignore:\n%s", gi1)
	}
	gi2 := EnsureManagedGitignore(gi1)
	if !bytes.Equal(gi1, gi2) {
		t.Fatal("EnsureManagedGitignore is not idempotent")
	}

	// ExportAssetsToDir with nil pin vs non-nil pin.
	rawOut := t.TempDir()
	if err := ExportAssetsToDir(rawOut, assets, nil); err != nil {
		t.Fatalf("ExportAssetsToDir(nil) failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rawOut, "ci-headless.yml")); err != nil {
		t.Fatalf("raw export missing ci-headless.yml: %v", err)
	}
	pinOut := t.TempDir()
	if err := ExportAssetsToDir(pinOut, assets, &pin); err != nil {
		t.Fatalf("ExportAssetsToDir(pin) failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(pinOut, "ci-headless.yml")); !os.IsNotExist(err) {
		t.Fatal("pinned export must emit only the 3 managed thin entry files")
	}
}

func TestInitPairedNegativeAndLifecycleN4B3(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	bin40 := getSharedHostMDFBin(t)
	bin40Bytes, err := os.ReadFile(bin40)
	if err != nil {
		t.Fatal(err)
	}
	bin41 := getSharedV41VariantBin(t)
	bin41Bytes, err := os.ReadFile(bin41)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("unpinned conflicts and idempotent apply", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		before := testutil.SnapshotDir(t, repo)

		// Negative: --unpinned + --with-ci -> ERR_INVALID_USAGE, zero writes.
		_, err := Init(ctx, InitOptions{RepoRoot: repo, Unpinned: true, WithCI: true})
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		testutil.AssertRepoUnchanged(t, repo, before)

		// Plan unpinned -> zero writes.
		planRes, err := Init(ctx, InitOptions{RepoRoot: repo, Unpinned: true, Plan: true})
		if err != nil || planRes.Applied || !planRes.Unpinned || len(planRes.PlannedFiles) != 2 || planRes.PlannedFiles[0] != ".gitignore" || planRes.PlannedFiles[1] != ".mdf/config.yaml" {
			t.Fatalf("unpinned plan = (%+v, %v)", planRes, err)
		}
		testutil.AssertRepoUnchanged(t, repo, before)

		// Apply unpinned -> writes config + .gitignore, second run noop.
		applyRes, err := Init(ctx, InitOptions{RepoRoot: repo, Unpinned: true, Trunk: "main", MergeMode: "pr"})
		if err != nil || !applyRes.Applied || applyRes.Noop {
			t.Fatalf("unpinned apply = (%+v, %v)", applyRes, err)
		}
		noopRes, err := Init(ctx, InitOptions{RepoRoot: repo, Unpinned: true, Trunk: "main", MergeMode: "pr"})
		if err != nil || noopRes.Applied || !noopRes.Noop {
			t.Fatalf("unpinned noop = (%+v, %v)", noopRes, err)
		}

		// Existing unpinned config with uncommitted comments, modules, and extra fields:
		// --unpinned --force only fills missing .gitignore entries and preserves config bytes.
		cfgPath := filepath.Join(repo, ".mdf", "config.yaml")
		richCfg := []byte("# user comment\ntrunk: main\nmerge_mode: pr\ndisposable_ignored:\n  - tmp/\nmodules:\n  app:\n    path: pkg/app\n    test_cmd: \"true\"\n# unsaved module\n  b:\n    path: pkg/b\n    test_cmd: \"true\"\n")
		if err := os.WriteFile(cfgPath, richCfg, 0o644); err != nil {
			t.Fatal(err)
		}
		giPath := filepath.Join(repo, ".gitignore")
		if err := os.WriteFile(giPath, []byte("*.log\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		snapRich := testutil.SnapshotDir(t, repo)

		forcePlan, err := Init(ctx, InitOptions{RepoRoot: repo, Unpinned: true, Force: true, Plan: true})
		if err != nil || forcePlan.Applied || forcePlan.Noop || len(forcePlan.PlannedFiles) != 1 || forcePlan.PlannedFiles[0] != ".gitignore" {
			t.Fatalf("unpinned --force --plan on existing config = (%+v, %v)", forcePlan, err)
		}
		testutil.AssertRepoUnchanged(t, repo, snapRich)

		forceApply, err := Init(ctx, InitOptions{RepoRoot: repo, Unpinned: true, Force: true})
		if err != nil || !forceApply.Applied || len(forceApply.WrittenFiles) != 1 || forceApply.WrittenFiles[0] != ".gitignore" {
			t.Fatalf("unpinned --force on existing config = (%+v, %v)", forceApply, err)
		}
		gotCfg, err := os.ReadFile(cfgPath)
		if err != nil || !bytes.Equal(gotCfg, richCfg) {
			t.Fatalf("existing unpinned config was altered:\ngot:\n%s\nwant:\n%s", gotCfg, richCfg)
		}
		snapAfterGI := testutil.SnapshotDir(t, repo)
		noopPlan, err := Init(ctx, InitOptions{RepoRoot: repo, Unpinned: true, Force: true, Plan: true})
		if err != nil || noopPlan.Applied || !noopPlan.Noop || len(noopPlan.PlannedFiles) != 0 {
			t.Fatalf("unpinned --force --plan noop = (%+v, %v)", noopPlan, err)
		}
		noopForce, err := Init(ctx, InitOptions{RepoRoot: repo, Unpinned: true, Force: true})
		if err != nil || noopForce.Applied || !noopForce.Noop {
			t.Fatalf("unpinned --force noop = (%+v, %v)", noopForce, err)
		}
		testutil.AssertRepoUnchanged(t, repo, snapAfterGI)
	})

	t.Run("pinned plan, negative confirmation/tamper, apply, noop, conflict, force", func(t *testing.T) {
		t.Parallel()
		srv40 := startMockReleaseServerFromBytes(t, bin40Bytes, bin40)
		srv41 := startMockReleaseServerFromBytes(t, bin41Bytes, bin41)
		repo := testutil.InitTempGitRepo(t)
		cacheRoot := filepath.Join(t.TempDir(), "cache")
		before := testutil.SnapshotDir(t, repo)

		// Negative: missing --checksums-sha256 in non-plan -> ERR_INVALID_USAGE.
		_, err := Init(ctx, InitOptions{RepoRoot: repo, Version: "v4.0.0", ReleaseBaseURL: srv40.server.URL, CacheRoot: cacheRoot})
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		testutil.AssertRepoUnchanged(t, repo, before)

		// Plan: fetches checksums.txt only, zero writes to repo and cacheRoot.
		planRes, err := Init(ctx, InitOptions{RepoRoot: repo, Plan: true, Version: "v4.0.0", ReleaseBaseURL: srv40.server.URL, CacheRoot: cacheRoot})
		if err != nil || planRes.Applied || !planRes.RequiresConfirmation || planRes.CandidateChecksumsSHA256 != srv40.checksumsSHA {
			t.Fatalf("init --plan = (%+v, %v)", planRes, err)
		}
		testutil.AssertRepoUnchanged(t, repo, before)
		if _, err := os.Stat(cacheRoot); !os.IsNotExist(err) {
			t.Fatal("init --plan must not create cacheRoot")
		}

		// Negative: wrong checksums digest -> ERR_DIST_CHECKSUM_MISMATCH, zero writes.
		_, err = Init(ctx, InitOptions{
			RepoRoot:        repo,
			Version:         "v4.0.0",
			ChecksumsSHA256: strings.Repeat("0", 64),
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       cacheRoot,
		})
		testutil.AssertErrCode(t, err, ErrChecksumMismatch)
		testutil.AssertRepoUnchanged(t, repo, before)
		if _, err := os.Stat(cacheRoot); !os.IsNotExist(err) {
			t.Fatal("failed init must leave cacheRoot untouched")
		}

		// Paired recovery: valid init with confirmed digest + --with-ci succeeds.
		res, err := Init(ctx, InitOptions{
			RepoRoot:        repo,
			Version:         "v4.0.0",
			ChecksumsSHA256: srv40.checksumsSHA,
			WithCI:          true,
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       cacheRoot,
		})
		if err != nil || !res.Applied || res.Version != "v4.0.0" {
			t.Fatalf("valid init = (%+v, %v)", res, err)
		}

		// Idempotent repeat -> noop.
		noopRes, err := Init(ctx, InitOptions{
			RepoRoot:        repo,
			Version:         "v4.0.0",
			ChecksumsSHA256: srv40.checksumsSHA,
			WithCI:          true,
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       cacheRoot,
		})
		if err != nil || noopRes.Applied || !noopRes.Noop {
			t.Fatalf("repeat init = (%+v, %v)", noopRes, err)
		}

		// Add uncommitted user comments, modules, and extra fields on pinned repo:
		// --unpinned (with/without --force, --plan/apply) must reject with ERR_DIST_ALREADY_INITIALIZED and zero writes.
		cfgPath := filepath.Join(repo, ".mdf", "config.yaml")
		origCfg, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		unsavedSuffix := "# my unsaved edits\ndisposable_ignored:\n  - tmp/\nmodules:\n  b:\n    path: pkg/b\n    test_cmd: \"true\"\n"
		if err := os.WriteFile(cfgPath, append(append([]byte(nil), origCfg...), []byte(unsavedSuffix)...), 0o644); err != nil {
			t.Fatal(err)
		}
		snapV40 := testutil.SnapshotDir(t, repo)
		for _, uOpts := range []InitOptions{
			{RepoRoot: repo, Unpinned: true},
			{RepoRoot: repo, Unpinned: true, Plan: true},
			{RepoRoot: repo, Unpinned: true, Force: true, Plan: true},
			{RepoRoot: repo, Unpinned: true, Force: true},
		} {
			_, err = Init(ctx, uOpts)
			testutil.AssertErrCode(t, err, ErrAlreadyInitialized)
			if strings.Contains(err.Error(), "pass --force") {
				t.Fatalf("rejection hint must not suggest --force: %v", err)
			}
			testutil.AssertRepoUnchanged(t, repo, snapV40)
		}

		// Different version without --force -> ERR_DIST_ALREADY_INITIALIZED, zero writes.
		_, err = Init(ctx, InitOptions{
			RepoRoot:        repo,
			Version:         "v4.1.0",
			ChecksumsSHA256: srv41.checksumsSHA,
			ReleaseBaseURL:  srv41.server.URL,
			CacheRoot:       cacheRoot,
		})
		testutil.AssertErrCode(t, err, ErrAlreadyInitialized)
		testutil.AssertRepoUnchanged(t, repo, snapV40)

		// Paired recovery: pinned --force succeeds and preserves uncommitted comments, modules, and extra fields.
		forceRes, err := Init(ctx, InitOptions{
			RepoRoot:        repo,
			Version:         "v4.1.0",
			ChecksumsSHA256: srv41.checksumsSHA,
			Force:           true,
			ReleaseBaseURL:  srv41.server.URL,
			CacheRoot:       cacheRoot,
		})
		if err != nil || !forceRes.Applied || forceRes.Version != "v4.1.0" {
			t.Fatalf("force init = (%+v, %v)", forceRes, err)
		}
		gotAfterForce, err := os.ReadFile(cfgPath)
		if err != nil || !strings.Contains(string(gotAfterForce), unsavedSuffix) {
			t.Fatalf("pinned --force lost uncommitted config content:\n%s", gotAfterForce)
		}
	})
}

func TestUpgradeRollbackHalfBrokenRecoveryAndPreserveCIN4B4(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	bin40 := getSharedHostMDFBin(t)
	srv40 := startMockReleaseServer(t, bin40)
	bin41 := getSharedV41VariantBin(t)
	srv41 := startMockReleaseServer(t, bin41)
	binExit7 := buildStubGoBinary(t, 7)
	srvExit7 := startMockReleaseServer(t, binExit7)

	// S4: unpinned repo (config exists without pin, no boot scripts) -> ERR_PIN_MISMATCH.
	unpinnedRepo := testutil.InitTempGitRepo(t)
	if _, err := Init(ctx, InitOptions{RepoRoot: unpinnedRepo, Unpinned: true}); err != nil {
		t.Fatal(err)
	}
	unpinnedSnap := testutil.SnapshotDir(t, unpinnedRepo)
	_, err := Upgrade(ctx, UpgradeOptions{
		RepoRoot:        unpinnedRepo,
		Version:         "v4.1.0",
		ChecksumsSHA256: srv41.checksumsSHA,
		ReleaseBaseURL:  srv41.server.URL,
	})
	testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)
	testutil.AssertRepoUnchanged(t, unpinnedRepo, unpinnedSnap)

	// Initialize pinned v4.0.0 repo with custom .github/workflows/mdf-ci.yml.
	repo := testutil.InitTempGitRepo(t)
	cacheRoot := filepath.Join(t.TempDir(), "cache")
	if _, err := Init(ctx, InitOptions{
		RepoRoot:        repo,
		Version:         "v4.0.0",
		ChecksumsSHA256: srv40.checksumsSHA,
		WithCI:          true,
		ReleaseBaseURL:  srv40.server.URL,
		CacheRoot:       cacheRoot,
	}); err != nil {
		t.Fatalf("init v4.0.0 failed: %v", err)
	}
	ciPath := filepath.Join(repo, ".github", "workflows", "mdf-ci.yml")
	customCI := []byte("# custom-ci-workflow-must-not-be-overwritten-by-default\nname: Custom\n")
	if err := os.WriteFile(ciPath, customCI, 0o644); err != nil {
		t.Fatal(err)
	}
	snapV40 := testutil.SnapshotDir(t, repo)

	// Negative 1: missing --checksums-sha256 without --plan -> ERR_INVALID_USAGE, 100% preserved.
	_, err = Upgrade(ctx, UpgradeOptions{RepoRoot: repo, Version: "v4.1.0", ReleaseBaseURL: srv41.server.URL, CacheRoot: cacheRoot})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	testutil.AssertRepoUnchanged(t, repo, snapV40)

	// Negative 2: self-check exit(7) -> ERR_DIST_BUILD_FAILED, 100% preserved.
	_, err = Upgrade(ctx, UpgradeOptions{
		RepoRoot:        repo,
		Version:         "v4.2.0",
		ChecksumsSHA256: srvExit7.checksumsSHA,
		ReleaseBaseURL:  srvExit7.server.URL,
		CacheRoot:       cacheRoot,
	})
	testutil.AssertErrCode(t, err, ErrBuildFailed)
	testutil.AssertRepoUnchanged(t, repo, snapV40)

	// Negative 3: injected Rename I/O fault on 3rd file triggers full atomic rollback -> ERR_INTERNAL, 100% preserved.
	_, err = Upgrade(ctx, UpgradeOptions{
		RepoRoot:        repo,
		Version:         "v4.1.0",
		ChecksumsSHA256: srv41.checksumsSHA,
		ReleaseBaseURL:  srv41.server.URL,
		CacheRoot:       cacheRoot,
		txCommitHook: func(idx int, relPath string) error {
			if idx == 2 {
				return errors.New("injected disk I/O error on 3rd file")
			}
			return nil
		},
	})
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
	testutil.AssertRepoUnchanged(t, repo, snapV40)

	// Negative 4: PostCommitCheck failure triggers full atomic rollback -> 100% preserved.
	_, err = Upgrade(ctx, UpgradeOptions{
		RepoRoot:        repo,
		Version:         "v4.1.0",
		ChecksumsSHA256: srv41.checksumsSHA,
		ReleaseBaseURL:  srv41.server.URL,
		CacheRoot:       cacheRoot,
		PostCommitCheck: func(string) error {
			return errcode.New(errcode.ErrCheckFailed, "[thin_entry.invalid] injected managed check failure")
		},
	})
	testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
	testutil.AssertRepoUnchanged(t, repo, snapV40)

	// Positive 1: Upgrade v4.0.0 -> v4.1.0 WITHOUT --with-ci preserves custom mdf-ci.yml and emits warning (B2).
	upRes, err := Upgrade(ctx, UpgradeOptions{
		RepoRoot:        repo,
		Version:         "v4.1.0",
		ChecksumsSHA256: srv41.checksumsSHA,
		ReleaseBaseURL:  srv41.server.URL,
		CacheRoot:       cacheRoot,
	})
	if err != nil || !upRes.Applied || !upRes.CITemplateOutdated || len(upRes.Warnings) == 0 {
		t.Fatalf("upgrade without --with-ci = (%+v, %v)", upRes, err)
	}
	gotCI, err := os.ReadFile(ciPath)
	if err != nil || !bytes.Equal(gotCI, customCI) {
		t.Fatalf("custom mdf-ci.yml was modified by default upgrade: %q", gotCI)
	}
	gotSkill, err := os.ReadFile(filepath.Join(repo, ".agents", "skills", "mdf", "SKILL.md"))
	if err != nil || !strings.Contains(string(gotSkill), "v4.1.0-variant") {
		t.Fatalf("expected v4.1.0 variant SKILL.md, got len=%d", len(gotSkill))
	}

	// Positive 2: Upgrade WITH --with-ci updates mdf-ci.yml.
	upCI, err := Upgrade(ctx, UpgradeOptions{
		RepoRoot:        repo,
		Version:         "v4.1.0",
		ChecksumsSHA256: srv41.checksumsSHA,
		WithCI:          true,
		ReleaseBaseURL:  srv41.server.URL,
		CacheRoot:       cacheRoot,
	})
	if err != nil || !upCI.Applied {
		t.Fatalf("upgrade --with-ci = (%+v, %v)", upCI, err)
	}
	gotCI2, _ := os.ReadFile(ciPath)
	if !strings.Contains(string(gotCI2), "v4.1.0-variant") {
		t.Fatalf("upgrade --with-ci did not update mdf-ci.yml")
	}

	// Positive 3: Half-broken recovery (corrupt boot.sh) -> unpinned --force still rejects cleanly, Upgrade converges in one step (B4).
	if err := os.WriteFile(filepath.Join(repo, ".agents", "skills", "mdf", "boot.sh"), []byte("#!/bin/sh\nMDF_VERSION=\"v0.0.1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	snapHalfBroken := testutil.SnapshotDir(t, repo)
	for _, planFlag := range []bool{true, false} {
		_, err = Init(ctx, InitOptions{RepoRoot: repo, Unpinned: true, Force: true, Plan: planFlag})
		testutil.AssertErrCode(t, err, ErrAlreadyInitialized)
		testutil.AssertRepoUnchanged(t, repo, snapHalfBroken)
	}
	planBroken, err := Upgrade(ctx, UpgradeOptions{
		RepoRoot:       repo,
		Plan:           true,
		Version:        "v4.0.0",
		ReleaseBaseURL: srv40.server.URL,
		CacheRoot:      cacheRoot,
	})
	if err != nil || !planBroken.PriorPinBroken || planBroken.CandidateChecksumsSHA256 != srv40.checksumsSHA {
		t.Fatalf("half-broken upgrade --plan = (%+v, %v)", planBroken, err)
	}
	recRes, err := Upgrade(ctx, UpgradeOptions{
		RepoRoot:        repo,
		Version:         "v4.0.0",
		ChecksumsSHA256: srv40.checksumsSHA,
		ReleaseBaseURL:  srv40.server.URL,
		CacheRoot:       cacheRoot,
	})
	if err != nil || !recRes.Applied || !recRes.PriorPinBroken {
		t.Fatalf("half-broken upgrade recovery = (%+v, %v)", recRes, err)
	}
	if _, err := config.LoadEffective(repo, config.Overrides{}); err != nil {
		t.Fatalf("LoadEffective after half-broken recovery failed: %v", err)
	}
}

func TestSnapshotRepoPathsAtomicRollbackAndFileMatchesBytes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()

	// Seed existing regular file (custom perm 0o755), symlink, and directory.
	origFile := filepath.Join(root, "keep.sh")
	if err := os.WriteFile(origFile, []byte("#!/bin/sh\necho orig\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	symPath := filepath.Join(root, "link.txt")
	if err := os.Symlink("keep.sh", symPath); err != nil {
		t.Fatal(err)
	}
	dirPath := filepath.Join(root, "adir")
	if err := os.MkdirAll(dirPath, 0o755); err != nil {
		t.Fatal(err)
	}

	// FileMatchesBytes checks regular files only and rejects symlinks/missing/mismatch.
	if !FileMatchesBytes(origFile, []byte("#!/bin/sh\necho orig\n")) {
		t.Fatal("FileMatchesBytes should match identical regular file")
	}
	if FileMatchesBytes(origFile, []byte("other")) || FileMatchesBytes(symPath, []byte("#!/bin/sh\necho orig\n")) || FileMatchesBytes(filepath.Join(root, "missing"), nil) {
		t.Fatal("FileMatchesBytes returned true for mismatch/symlink/missing")
	}

	// SnapshotRepoPaths refuses overwriting a directory.
	if _, err := SnapshotRepoPaths(root, []string{"adir"}); err == nil {
		t.Fatal("SnapshotRepoPaths must reject directory target")
	}

	// Snapshot existing regular file, existing symlink, and non-existent nested path.
	rollback, err := SnapshotRepoPaths(root, []string{"keep.sh", "link.txt", "nested/deep/new.txt"})
	if err != nil {
		t.Fatalf("SnapshotRepoPaths failed: %v", err)
	}

	// Mutate all three paths on disk.
	if err := os.WriteFile(origFile, []byte("mutated"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(symPath); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "nested", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "nested", "deep", "new.txt"), []byte("created"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Rollback must atomically restore keep.sh (bytes + perm), restore link.txt symlink, and remove new.txt + empty nested/deep dirs.
	rollback()

	if !FileMatchesBytes(origFile, []byte("#!/bin/sh\necho orig\n")) {
		t.Fatal("keep.sh bytes not restored")
	}
	fi, err := os.Lstat(origFile)
	if err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("keep.sh perm = %v (err=%v), want 0755", fi.Mode().Perm(), err)
	}
	target, err := os.Readlink(symPath)
	if err != nil || target != "keep.sh" {
		t.Fatalf("link.txt target = %q (err=%v), want keep.sh", target, err)
	}
	if _, err := os.Lstat(filepath.Join(root, "nested")); !os.IsNotExist(err) {
		t.Fatalf("expected newly created empty ancestor dir 'nested' removed on rollback, got err=%v", err)
	}
}
