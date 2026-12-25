package dist

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
)

// BuildRunner executes a single `go build` invocation (injectable for fast unit tests).
type BuildRunner func(ctx context.Context, env []string, dir string, args ...string) error

// BuildOptions configures BuildReleaseAssets.
type BuildOptions struct {
	RepoDir         string
	OutDir          string
	Package         string      // defaults to "./cmd/mdf"
	Targets         []Target    // defaults to SupportedTargets()
	Concurrency     int         // defaults to min(len(targets), NumCPU); negative -> ERR_INVALID_USAGE
	AllowMissingVCS bool        // zero value false enforces -buildvcs=true & non-empty 40-hex vcs.revision
	Runner          BuildRunner // nil defaults to shared runGoBuild
}

// BuildResult summarizes a verified 6-platform bundle and its checksums.txt manifest.
type BuildResult struct {
	OutDir          string            `json:"out_dir"`
	ChecksumsPath   string            `json:"checksums_path"`
	ChecksumsSHA256 string            `json:"checksums_sha256"`
	Assets          map[string]string `json:"assets"`
}

// VerifyBundleOptions configures VerifyPrebuiltBundle.
type VerifyBundleOptions struct {
	WantRevision   string // required 40-char lowercase hex commit SHA
	WantPkgPath    string // required main package path (e.g. DefaultMainPkgPath)
	WantModulePath string // required Go module path (e.g. DefaultModulePath)
	SelfCheck      bool   // when true, runs host platform binary `help` with isolated MDF_CONFIG_HOME
}

func runGoBuild(ctx context.Context, env []string, dir string, args ...string) error {
	return runGoBuildWithBin(ctx, "go", env, dir, args...)
}

func runGoBuildWithBin(ctx context.Context, goBin string, env []string, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, goBin, args...)
	cmd.Dir = dir
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		return errcode.Wrap(ErrBuildFailed, fmt.Sprintf("%s %s failed: %s", goBin, strings.Join(args, " "), strings.TrimSpace(string(out))), err)
	}
	return nil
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

// BuildReleaseAssets cross-builds all target static binaries with bounded concurrency,
// inspects each produced binary's Go buildinfo and native static header, and writes
// a deterministic checksums.txt manifest. Partial outputs are removed on any error.
func BuildReleaseAssets(ctx context.Context, opts BuildOptions) (BuildResult, error) {
	if strings.TrimSpace(opts.RepoDir) == "" || strings.TrimSpace(opts.OutDir) == "" {
		return BuildResult{}, errcode.New(errcode.ErrInvalidUsage, "RepoDir and OutDir must be non-empty")
	}
	if opts.Concurrency < 0 {
		return BuildResult{}, errcode.New(errcode.ErrInvalidUsage, "Concurrency must be >= 0")
	}
	pkg := opts.Package
	if strings.TrimSpace(pkg) == "" {
		pkg = "./cmd/mdf"
	}
	targets := opts.Targets
	if len(targets) == 0 {
		targets = SupportedTargets()
	}
	for _, t := range targets {
		if err := t.Validate(); err != nil {
			return BuildResult{}, err
		}
	}
	runner := opts.Runner
	if runner == nil {
		runner = runGoBuild
	}
	conc := opts.Concurrency
	if conc == 0 {
		conc = runtime.NumCPU()
	}
	if conc > len(targets) {
		conc = len(targets)
	}

	if err := ctx.Err(); err != nil {
		return BuildResult{}, errcode.Wrap(ErrBuildFailed, "build release assets canceled", err)
	}

	if err := os.MkdirAll(opts.OutDir, 0o755); err != nil {
		return BuildResult{}, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("create out dir %s", opts.OutDir), err)
	}

	vcsFlag := "-buildvcs=true"
	if opts.AllowMissingVCS {
		vcsFlag = "-buildvcs=auto"
	}

	var (
		mu               sync.Mutex
		assets           = make(map[string]string, len(targets))
		created          = make([]string, 0, len(targets))
		firstErr         error
		firstErrIsCancel bool
	)

	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	buildCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	for _, t := range targets {
		t := t
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-buildCtx.Done():
				return
			}
			defer func() { <-sem }()
			if buildCtx.Err() != nil {
				return
			}

			outPath := filepath.Join(opts.OutDir, t.AssetName())
			if _, statErr := os.Lstat(outPath); errors.Is(statErr, os.ErrNotExist) {
				mu.Lock()
				created = append(created, outPath)
				mu.Unlock()
			}

			env := mergeEnv(os.Environ(),
				"CGO_ENABLED=0",
				"GOOS="+t.GOOS,
				"GOARCH="+t.GOARCH,
			)
			args := []string{"build", "-trimpath", vcsFlag, "-ldflags=-s -w", "-o", outPath, pkg}
			err := runner(buildCtx, env, opts.RepoDir, args...)
			if err == nil {
				err = InspectBinaryFormat(outPath, BinaryExpectation{
					Target:          t,
					AllowMissingVCS: opts.AllowMissingVCS,
				})
			}
			var sum string
			if err == nil {
				sum, _, err = SHA256File(outPath)
			}
			if err != nil {
				isCancelErr := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
				mu.Lock()
				if firstErr == nil || (firstErrIsCancel && !isCancelErr) {
					if _, ok := errcode.CodeOf(err); !ok {
						firstErr = errcode.Wrap(ErrBuildFailed, fmt.Sprintf("build %s/%s failed", t.GOOS, t.GOARCH), err)
					} else {
						firstErr = err
					}
					firstErrIsCancel = isCancelErr
					cancel()
				}
				mu.Unlock()
				return
			}
			mu.Lock()
			assets[t.AssetName()] = sum
			mu.Unlock()
		}()
	}
	wg.Wait()

	cleanup := func() {
		for _, p := range created {
			_ = os.Remove(p)
		}
	}

	if firstErr == nil {
		if err := ctx.Err(); err != nil {
			firstErr = errcode.Wrap(ErrBuildFailed, "build release assets canceled", err)
		} else if len(assets) != len(targets) {
			firstErr = errcode.New(ErrBuildFailed, fmt.Sprintf("incomplete release bundle: built %d/%d targets", len(assets), len(targets)))
		}
	}
	if firstErr != nil {
		cleanup()
		return BuildResult{}, firstErr
	}

	body, err := FormatChecksums(assets)
	if err != nil {
		cleanup()
		return BuildResult{}, err
	}
	sumPath := filepath.Join(opts.OutDir, ChecksumsFilename)
	_, sumStatErr := os.Lstat(sumPath)
	sumCreated := errors.Is(sumStatErr, os.ErrNotExist)
	if err := os.WriteFile(sumPath, []byte(body), 0o644); err != nil {
		cleanup()
		if sumCreated {
			_ = os.Remove(sumPath)
		}
		return BuildResult{}, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("write %s", sumPath), err)
	}

	return BuildResult{
		OutDir:          opts.OutDir,
		ChecksumsPath:   sumPath,
		ChecksumsSHA256: SHA256Bytes([]byte(body)),
		Assets:          assets,
	}, nil
}

// VerifyPrebuiltBundle strictly verifies a prebuilt 6-platform bundle directory without modifying it.
// WantRevision (40-hex lowercase), WantPkgPath, and WantModulePath are mandatory (fail-fast ERR_INVALID_USAGE).
func VerifyPrebuiltBundle(ctx context.Context, dir string, opts VerifyBundleOptions) (BuildResult, error) {
	if strings.TrimSpace(dir) == "" {
		return BuildResult{}, errcode.New(errcode.ErrInvalidUsage, "prebuilt bundle dir must be non-empty")
	}
	if !config.IsLowerHexLen(opts.WantRevision, 40) {
		return BuildResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("WantRevision must be 40-char lowercase hex, got %q", opts.WantRevision))
	}
	if strings.TrimSpace(opts.WantPkgPath) == "" || strings.TrimSpace(opts.WantModulePath) == "" {
		return BuildResult{}, errcode.New(errcode.ErrInvalidUsage, "WantPkgPath and WantModulePath must be non-empty")
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return BuildResult{}, errcode.Wrap(ErrAssetFetchFailed, fmt.Sprintf("read prebuilt bundle dir %s", dir), err)
	}

	targets := SupportedTargets()
	expectedFiles := make(map[string]struct{}, len(targets)+1)
	expectedFiles[ChecksumsFilename] = struct{}{}
	for _, t := range targets {
		expectedFiles[t.AssetName()] = struct{}{}
	}

	seen := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		name := e.Name()
		if _, ok := expectedFiles[name]; !ok {
			return BuildResult{}, errcode.New(ErrAssetFetchFailed, fmt.Sprintf("unexpected extra file %q in prebuilt bundle dir %s", name, dir))
		}
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			return BuildResult{}, errcode.Wrap(ErrAssetFetchFailed, fmt.Sprintf("stat %s", name), err)
		}
		if !info.Mode().IsRegular() || info.Size() <= 0 {
			return BuildResult{}, errcode.New(ErrAssetFetchFailed, fmt.Sprintf("prebuilt bundle entry %q must be a non-empty regular file", name))
		}
		seen[name] = struct{}{}
	}
	for name := range expectedFiles {
		if _, ok := seen[name]; !ok {
			return BuildResult{}, errcode.New(ErrAssetFetchFailed, fmt.Sprintf("missing required file %q in prebuilt bundle dir %s", name, dir))
		}
	}

	sumPath := filepath.Join(dir, ChecksumsFilename)
	sumFile, err := os.Open(sumPath)
	if err != nil {
		return BuildResult{}, errcode.Wrap(ErrAssetFetchFailed, fmt.Sprintf("open %s", sumPath), err)
	}
	rawChecksums, readErr := ReadAllLimited(sumFile, MaxChecksumsBytes)
	_ = sumFile.Close()
	if readErr != nil {
		return BuildResult{}, readErr
	}
	parsed, err := ParseChecksums(rawChecksums)
	if err != nil {
		return BuildResult{}, err
	}
	if len(parsed) != len(targets) {
		return BuildResult{}, errcode.New(ErrChecksumMismatch, fmt.Sprintf("checksums.txt has %d entries, want %d", len(parsed), len(targets)))
	}

	actualAssets := make(map[string]string, len(targets))
	host := HostTarget()
	var hostBinPath string
	for _, t := range targets {
		name := t.AssetName()
		wantSum, ok := parsed[name]
		if !ok {
			return BuildResult{}, errcode.New(ErrChecksumMismatch, fmt.Sprintf("checksums.txt missing entry for %s", name))
		}
		assetPath := filepath.Join(dir, name)
		gotSum, _, err := SHA256File(assetPath)
		if err != nil {
			return BuildResult{}, err
		}
		if gotSum != wantSum {
			return BuildResult{}, errcode.New(ErrChecksumMismatch, fmt.Sprintf("asset %s sha256 %s != checksums.txt %s", name, gotSum, wantSum))
		}
		actualAssets[name] = gotSum
		if err := InspectBinaryFormat(assetPath, BinaryExpectation{
			Target:          t,
			AllowMissingVCS: false,
			WantPkgPath:     opts.WantPkgPath,
			WantModulePath:  opts.WantModulePath,
			WantRevision:    opts.WantRevision,
			RequireCleanVCS: true,
		}); err != nil {
			return BuildResult{}, err
		}
		if t == host {
			hostBinPath = assetPath
		}
	}

	canonical, err := FormatChecksums(actualAssets)
	if err != nil {
		return BuildResult{}, err
	}
	if canonical != string(rawChecksums) {
		return BuildResult{}, errcode.New(ErrChecksumMismatch, "checksums.txt is not byte-identical to deterministic FormatChecksums")
	}

	if opts.SelfCheck && hostBinPath != "" {
		if err := runSelfCheck(ctx, hostBinPath); err != nil {
			return BuildResult{}, err
		}
	}

	return BuildResult{
		OutDir:          dir,
		ChecksumsPath:   sumPath,
		ChecksumsSHA256: SHA256Bytes(rawChecksums),
		Assets:          actualAssets,
	}, nil
}

func runSelfCheck(ctx context.Context, binPath string) error {
	isoCfg, err := os.MkdirTemp("", "mdf-selfcheck-cfg-*")
	if err != nil {
		return errcode.Wrap(errcode.ErrInternal, "create isolated self-check config dir", err)
	}
	defer os.RemoveAll(isoCfg)

	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(runCtx, binPath, "help")
	cmd.Env = mergeEnv(os.Environ(),
		"MDF_CONFIG_HOME="+isoCfg,
		"XDG_CONFIG_HOME="+isoCfg,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return errcode.Wrap(ErrBuildFailed, fmt.Sprintf("self-check '%s help' failed: %s", binPath, strings.TrimSpace(string(out))), err)
	}
	return nil
}
