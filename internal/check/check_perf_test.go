package check_test

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/check"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/testutil"
)

type perfStats struct {
	Min, P50, P95, P99, Max time.Duration
}

func measurePerf(warmup, n int, fn func()) perfStats {
	for i := 0; i < warmup; i++ {
		fn()
	}
	durs := make([]time.Duration, n)
	for i := 0; i < n; i++ {
		t0 := time.Now()
		fn()
		durs[i] = time.Since(t0)
	}
	sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
	return perfStats{
		Min: durs[0],
		P50: durs[(n*50)/100],
		P95: durs[(n*95+99)/100-1],
		P99: durs[(n*99+99)/100-1],
		Max: durs[n-1],
	}
}

func fmtStats(label string, n int, s perfStats) string {
	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000.0 }
	return fmt.Sprintf("%-56s n=%3d  min=%6.2fms  p50=%6.2fms  p95=%6.2fms  p99=%6.2fms  max=%6.2fms",
		label, n, ms(s.Min), ms(s.P50), ms(s.P95), ms(s.P99), ms(s.Max))
}

type checkEnvelope struct {
	SchemaVersion string       `json:"schema_version"`
	Command       string       `json:"command"`
	OK            bool         `json:"ok"`
	Data          check.Report `json:"data"`
}

func TestPerf10k360DocsCheckAndStatusP95(t *testing.T) {
	if os.Getenv("MDF_PERF_10K") != "1" {
		t.Skip("set MDF_PERF_10K=1 (uninstrumented) to run 10k/360 hot repo check & status p95 benchmark")
	}

	repoDir := os.Getenv("MDF_PERF_10K_REPO")
	if repoDir == "" {
		repoDir = filepath.Join(t.TempDir(), "repo-10k-360")
	}
	if _, err := os.Stat(filepath.Join(repoDir, ".git")); err != nil {
		testutil.BuildSynthCheckRepo(t, repoDir, 100, 100, 360) // 10,000 .go + 360 fact docs + 4 root files = 10,364 tracked files
	}

	// Hard racy=0 verification on freshly built hot index.
	racy := testutil.InspectGitIndexRacy(t, repoDir)
	t.Logf("Index inspect: entries=%d racy_sec=%d racy_ns=%d disk_racy_sec=%d smudged=%d exts=%v",
		racy.Entries, racy.RacySecCount, racy.RacyNSCount, racy.DiskRacySecCount, racy.SmudgedSizeZeroCount, racy.Extensions)
	if racy.Entries < 10360 {
		t.Fatalf("entries = %d, want >= 10360", racy.Entries)
	}
	if racy.RacySecCount != 0 || racy.RacyNSCount != 0 || racy.DiskRacySecCount != 0 || racy.SmudgedSizeZeroCount != 0 {
		t.Fatalf("hot index is not racy=0: %+v", racy)
	}
	if !slices.Contains(racy.Extensions, "TREE") || !slices.Contains(racy.Extensions, "UNTR") {
		t.Fatalf("expected TREE and UNTR extensions, got %v", racy.Extensions)
	}

	// Build uninstrumented static binary outside repo.
	binPath := os.Getenv("MDF_PERF_BIN")
	if binPath == "" {
		binPath = filepath.Join(t.TempDir(), "mdf")
		buildCmd := exec.Command("go", "build", "-o", binPath, "../../cmd/mdf")
		buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := buildCmd.CombinedOutput(); err != nil {
			t.Fatalf("build static mdf binary failed: %v\n%s", err, out)
		}
	}

	info, err := gitprobe.DiscoverRepo(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	eff, err := config.LoadEffective(repoDir, config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	opts := gitprobe.Options{
		TargetRef:       eff.TargetRef,
		ManagedPrefixes: scope.ManagedPrefixes(eff.Repo),
		HistoryPaths:    []string{".mdf/config.yaml"},
	}

	isoUserCfg := filepath.Join(t.TempDir(), "user-cfg")
	cliEnv := append(os.Environ(), "MDF_CONFIG_HOME="+isoUserCfg, "XDG_CONFIG_HOME="+isoUserCfg)

	runner := gitprobe.ExecGitRunner{}
	runBareStatus := func() {
		rc, stderr, err := runner.RunStream(repoDir, []string{
			"--no-optional-locks", "status", "--porcelain=v2", "--branch", "--no-renames",
			"--ignore-submodules=none", "-z", "--untracked-files=normal",
		}, func(r io.Reader) error {
			_, err := io.Copy(io.Discard, r)
			return err
		})
		if err != nil || rc != 0 {
			t.Fatalf("bare status failed: rc=%d err=%v stderr=%s", rc, err, stderr)
		}
	}

	runCLI := func(args ...string) []byte {
		cmd := exec.Command(binPath, args...)
		cmd.Dir = repoDir
		cmd.Env = cliEnv
		out, err := cmd.Output()
		if err != nil || len(out) == 0 {
			t.Fatalf("external mdf %v failed: err=%v out=%s", args, err, out)
		}
		return out
	}

	verifyCheckOut := func(raw []byte, wantMode check.Mode, wantEmpty bool, minFactDocs int) {
		var env checkEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatalf("unmarshal check output failed: %v\n%s", err, raw)
		}
		if !env.OK || env.Command != "check" || env.Data.Mode != wantMode || env.Data.EmptyScope != wantEmpty {
			t.Fatalf("unexpected check envelope: %+v", env)
		}
		if len(env.Data.Findings) != 0 {
			t.Fatalf("expected 0 findings, got %+v", env.Data.Findings)
		}
		if env.Data.FactDocsCount < minFactDocs {
			t.Fatalf("fact_docs_count = %d, want >= %d", env.Data.FactDocsCount, minFactDocs)
		}
	}

	gitPath, _ := exec.LookPath("git")
	t.Logf("Env: git=%s repo=%s bin=%s", gitPath, repoDir, binPath)

	// === [1] CLEAN STATE (B != HEAD, W == H) ===
	// 1a. Separate git call counting + zero-write check (PATH shim active here ONLY).
	counter := testutil.NewGitCallCounter(t)
	snapClean0 := testutil.SnapshotDir(t, repoDir)
	var cleanProbe gitprobe.ProbeResult
	counter.WithPATH(t, func() {
		cleanProbe, err = gitprobe.Probe(info, opts)
	})
	if err != nil {
		t.Fatalf("Probe(clean) failed: %v", err)
	}
	cleanCalls := counter.ReadAndReset()
	testutil.AssertRepoUnchanged(t, repoDir, snapClean0)
	if len(cleanCalls) != 4 {
		t.Fatalf("clean git calls = %d, want 4: %v", len(cleanCalls), cleanCalls)
	}

	// Verify CLI output correctness & non-empty anti-fake-fast invariants before timing loop.
	verifyCheckOut(runCLI("check"), check.ModeBranch, false, 360)
	verifyCheckOut(runCLI("check", "--full"), check.ModeFull, false, 360)
	verifyCheckOut(runCLI("validate"), check.ModeFull, false, 360)

	// 1b. Hot-disk FSBlobReader factindex.Build < 10ms (n=50).
	stHotIdx := measurePerf(5, 50, func() {
		idx, bErr := factindex.Build(eff.Repo, cleanProbe.W, factindex.FSBlobReader(repoDir, cleanProbe.W))
		if bErr != nil || len(idx.SourceModule) != 10000 || len(idx.FactDocs) < 360 || len(idx.DeadLinks) != 0 {
			t.Fatalf("hot-disk factindex.Build unexpected result: err=%v sources=%d docs=%d dead=%d",
				bErr, len(idx.SourceModule), len(idx.FactDocs), len(idx.DeadLinks))
		}
	})

	// 1c. Clean external CLI timings (default PATH, NO shim, n=100).
	stBareClean := measurePerf(5, 100, runBareStatus)
	stStatusClean := measurePerf(5, 100, func() { runCLI("status") })
	stCheckClean := measurePerf(5, 100, func() { runCLI("check") })
	stFullClean := measurePerf(5, 100, func() { runCLI("check", "--full") })
	stValidateClean := measurePerf(5, 100, func() { runCLI("validate") })
	testutil.AssertRepoUnchanged(t, repoDir, snapClean0)

	t.Logf("Clean verification: git_calls=%d (<=5) entries(B=%d,H=%d,W=%d) zero_writes=true",
		len(cleanCalls), cleanProbe.B.Len(), cleanProbe.H.Len(), cleanProbe.W.Len())
	t.Log(fmtStats("Hot-disk · factindex.Build FSBlobReader (<10ms)", 50, stHotIdx))
	t.Log(fmtStats("Clean · Bare git status", 100, stBareClean))
	t.Log(fmtStats("Clean · External $OUT/mdf status (<30ms)", 100, stStatusClean))
	t.Log(fmtStats("Clean · External $OUT/mdf check (<30ms)", 100, stCheckClean))
	t.Log(fmtStats("Clean · External $OUT/mdf check --full (<50ms)", 100, stFullClean))
	t.Log(fmtStats("Clean · External $OUT/mdf validate (<50ms)", 100, stValidateClean))

	// === [2] DIRTY + UNTRACKED STATE (B != HEAD, W != H) ===
	modPath := filepath.Join(repoDir, "pkg", "m019", "f019.go")
	origMod, err := os.ReadFile(modPath)
	if err != nil {
		t.Fatal(err)
	}
	untrackedPath := filepath.Join(repoDir, "pkg", "m042", "untracked_extra.go")
	if err := os.WriteFile(modPath, []byte("package m019\n\nfunc F019() int { return 191919 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(untrackedPath, []byte("package m042\n\nfunc Extra() int { return 42 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = os.WriteFile(modPath, origMod, 0o644)
		_ = os.Remove(untrackedPath)
	}()

	// 2a. Separate counting + zero-write check.
	snapDirty0 := testutil.SnapshotDir(t, repoDir)
	counter.WithPATH(t, func() {
		_, err = gitprobe.Probe(info, opts)
	})
	if err != nil {
		t.Fatalf("Probe(dirty) failed: %v", err)
	}
	dirtyCalls := counter.ReadAndReset()
	testutil.AssertRepoUnchanged(t, repoDir, snapDirty0)
	if len(dirtyCalls) != 5 {
		t.Fatalf("dirty git calls = %d, want 5: %v", len(dirtyCalls), dirtyCalls)
	}

	verifyCheckOut(runCLI("check"), check.ModeBranch, false, 360)
	verifyCheckOut(runCLI("check", "--full"), check.ModeFull, false, 360)
	verifyCheckOut(runCLI("validate"), check.ModeFull, false, 360)

	// 2b. Dirty external CLI timings (default PATH, NO shim, n=100).
	stBareDirty := measurePerf(5, 100, runBareStatus)
	stStatusDirty := measurePerf(5, 100, func() { runCLI("status") })
	stCheckDirty := measurePerf(5, 100, func() { runCLI("check") })
	stFullDirty := measurePerf(5, 100, func() { runCLI("check", "--full") })
	stValidateDirty := measurePerf(5, 100, func() { runCLI("validate") })
	testutil.AssertRepoUnchanged(t, repoDir, snapDirty0)

	t.Logf("Dirty verification: git_calls=%d (<=5) zero_writes=true", len(dirtyCalls))
	t.Log(fmtStats("Dirty · Bare git status", 100, stBareDirty))
	t.Log(fmtStats("Dirty · External $OUT/mdf status (<30ms)", 100, stStatusDirty))
	t.Log(fmtStats("Dirty · External $OUT/mdf check (<30ms)", 100, stCheckDirty))
	t.Log(fmtStats("Dirty · External $OUT/mdf check --full (<50ms)", 100, stFullDirty))
	t.Log(fmtStats("Dirty · External $OUT/mdf validate (<50ms)", 100, stValidateDirty))

	verdict := func(d, limit time.Duration) string {
		if d < limit {
			return "PASS"
		}
		return "UNMET"
	}
	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000.0 }
	t.Logf("Budget Verdicts: HotIdx=%s(%.2fms<10ms) CleanStatus=%s(%.2fms<30ms) CleanCheck=%s(%.2fms<30ms) CleanFull=%s(%.2fms<50ms) CleanValidate=%s(%.2fms<50ms) DirtyStatus=%s(%.2fms<30ms) DirtyCheck=%s(%.2fms<30ms) DirtyFull=%s(%.2fms<50ms) DirtyValidate=%s(%.2fms<50ms)",
		verdict(stHotIdx.P95, 10*time.Millisecond), ms(stHotIdx.P95),
		verdict(stStatusClean.P95, 30*time.Millisecond), ms(stStatusClean.P95),
		verdict(stCheckClean.P95, 30*time.Millisecond), ms(stCheckClean.P95),
		verdict(stFullClean.P95, 50*time.Millisecond), ms(stFullClean.P95),
		verdict(stValidateClean.P95, 50*time.Millisecond), ms(stValidateClean.P95),
		verdict(stStatusDirty.P95, 30*time.Millisecond), ms(stStatusDirty.P95),
		verdict(stCheckDirty.P95, 30*time.Millisecond), ms(stCheckDirty.P95),
		verdict(stFullDirty.P95, 50*time.Millisecond), ms(stFullDirty.P95),
		verdict(stValidateDirty.P95, 50*time.Millisecond), ms(stValidateDirty.P95),
	)

	// Hot-disk factindex.Build < 10ms MUST pass on both macOS and Linux!
	if stHotIdx.P95 >= 10*time.Millisecond {
		t.Errorf("hot-disk factindex.Build p95 = %v, exceeds 10ms budget", stHotIdx.P95)
	}
	// On Linux native Git/ext4, ALL CLI budgets MUST strictly pass without relaxation.
	if runtime.GOOS == "linux" {
		for _, tc := range []struct {
			name  string
			p95   time.Duration
			limit time.Duration
		}{
			{"CleanStatus", stStatusClean.P95, 30 * time.Millisecond},
			{"CleanCheck", stCheckClean.P95, 30 * time.Millisecond},
			{"CleanFull", stFullClean.P95, 50 * time.Millisecond},
			{"CleanValidate", stValidateClean.P95, 50 * time.Millisecond},
			{"DirtyStatus", stStatusDirty.P95, 30 * time.Millisecond},
			{"DirtyCheck", stCheckDirty.P95, 30 * time.Millisecond},
			{"DirtyFull", stFullDirty.P95, 50 * time.Millisecond},
			{"DirtyValidate", stValidateDirty.P95, 50 * time.Millisecond},
		} {
			if tc.p95 >= tc.limit {
				t.Errorf("linux %s p95 = %v, exceeds %v budget", tc.name, tc.p95, tc.limit)
			}
		}
	}
}
