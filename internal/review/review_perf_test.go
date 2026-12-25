package review_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/review"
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
	return fmt.Sprintf("%-58s n=%3d  min=%6.2fms  p50=%6.2fms  p95=%6.2fms  p99=%6.2fms  max=%6.2fms",
		label, n, ms(s.Min), ms(s.P50), ms(s.P95), ms(s.P99), ms(s.Max))
}

func writeTimedFile(t *testing.T, p string, body []byte, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

// buildCRSynthRepo builds isomorphic 100-file (10x10) and 10,000-file (100x100) hot-index repos:
//   - Seeds complete .mdf/config.yaml + contracts + review_rules on v4 baseline (B==H==W config OID -> Wave 2 Slot 4 = 0).
//   - Creates feat/cr-bench with 6 non-empty P_our files in common tracked dirs pkg/m000..m004:
//     3 committed + 2 dirty tracked + 1 untracked (0o644 inside tracked dir -> Wave 2 Slot 2 = 0).
func buildCRSynthRepo(t *testing.T, repoDir string, dirs, filesPerDir int) {
	t.Helper()
	testutil.BuildSynthRepo(t, repoDir, dirs, filesPerDir)

	runGit(t, repoDir, "checkout", "v4")
	baseMTime := time.Now().Add(-8 * time.Second).Truncate(time.Second)
	branchMTime := baseMTime.Add(time.Second)

	var cfg strings.Builder
	cfg.WriteString("trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\ncontracts:\n  - pkg/m000/contract.yaml\n  - docs/contracts/api.yaml\nreview_rules:\n  - docs/review/rules.md\ntrust_boundaries:\n  - pkg/m000\nmodules:\n")
	for d := 0; d < dirs; d++ {
		mod := fmt.Sprintf("m%03d", d)
		fmt.Fprintf(&cfg, "  %s:\n    path: pkg/%s\n", mod, mod)
		if d == 1 {
			cfg.WriteString("    depends_on:\n      - m000\n")
		} else if d == 2 {
			cfg.WriteString("    depends_on:\n      - m001\n")
		}
	}
	writeTimedFile(t, filepath.Join(repoDir, ".mdf", "config.yaml"), []byte(cfg.String()), baseMTime)
	writeTimedFile(t, filepath.Join(repoDir, "pkg", "m000", "contract.yaml"), []byte("version: 1\n"), baseMTime)
	writeTimedFile(t, filepath.Join(repoDir, "docs", "contracts", "api.yaml"), []byte("openapi: 3.1.0\n"), baseMTime)
	writeTimedFile(t, filepath.Join(repoDir, "docs", "review", "rules.md"), []byte("# Review Rules\n"), baseMTime)
	for _, d := range []string{
		filepath.Join(repoDir, ".mdf"),
		filepath.Join(repoDir, "pkg", "m000"),
		filepath.Join(repoDir, "docs", "contracts"),
		filepath.Join(repoDir, "docs", "review"),
		filepath.Join(repoDir, "docs"),
	} {
		_ = os.Chtimes(d, baseMTime, baseMTime)
	}
	runGit(t, repoDir, "add", ".mdf/config.yaml", "pkg/m000/contract.yaml", "docs/contracts/api.yaml", "docs/review/rules.md")
	runGit(t, repoDir, "commit", "-m", "chore: seed full cr config and contracts on v4")

	// Branch feat/cr-bench from updated v4 with 3 committed edits in pkg/m000..m002.
	runGit(t, repoDir, "checkout", "-b", "feat/cr-bench")
	writeTimedFile(t, filepath.Join(repoDir, "pkg", "m000", "f000.go"), []byte("package m000\n\nfunc F000() int { return 10001 }\n"), branchMTime)
	writeTimedFile(t, filepath.Join(repoDir, "pkg", "m001", "f001.go"), []byte("package m001\n\nfunc F001() int { return 10002 }\n"), branchMTime)
	writeTimedFile(t, filepath.Join(repoDir, "pkg", "m002", "f002.go"), []byte("package m002\n\nfunc F002() int { return 10003 }\n"), branchMTime)
	runGit(t, repoDir, "add", "pkg/m000/f000.go", "pkg/m001/f001.go", "pkg/m002/f002.go")
	runGit(t, repoDir, "commit", "-m", "feat: 3 committed files")

	// Refresh hot index stat cache + untracked cache while still clean so racy=0 holds.
	runGit(t, repoDir, "update-index", "--untracked-cache", "--refresh")
	runGit(t, repoDir, "status", "--porcelain=v2", "--branch", "--untracked-files=normal")

	// Verify racy=0 before adding dirty/untracked files.
	racy := testutil.InspectGitIndexRacy(t, repoDir)
	if racy.RacySecCount != 0 || racy.RacyNSCount != 0 || racy.DiskRacySecCount != 0 || racy.SmudgedSizeZeroCount != 0 {
		t.Fatalf("hot index is not racy=0: %+v", racy)
	}
	if !slices.Contains(racy.Extensions, "TREE") || !slices.Contains(racy.Extensions, "UNTR") {
		t.Fatalf("expected TREE and UNTR extensions, got %v", racy.Extensions)
	}

	// Add 2 dirty tracked edits (pkg/m003) + 1 untracked 0o644 file inside tracked dir (pkg/m004).
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "m003", "f001.go"), []byte("package m003\n\nfunc F001() int { return 20001 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "m003", "f002.go"), []byte("package m003\n\nfunc F002() int { return 20002 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "m004", "untracked_extra.go"), []byte("package m004\n\nfunc Extra() int { return 30001 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPerf10kHotCRPackP95(t *testing.T) {
	if os.Getenv("MDF_PERF_10K") != "1" {
		t.Skip("set MDF_PERF_10K=1 (uninstrumented) to run 10k hot repo cr pack p95 benchmark")
	}

	binPath := os.Getenv("MDF_PERF_BIN")
	if binPath == "" {
		binPath = filepath.Join(t.TempDir(), "mdf")
		buildCmd := exec.Command("go", "build", "-o", binPath, "../../cmd/mdf")
		buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := buildCmd.CombinedOutput(); err != nil {
			t.Fatalf("build static mdf binary failed: %v\n%s", err, out)
		}
	}

	repo100 := filepath.Join(t.TempDir(), "repo-100")
	buildCRSynthRepo(t, repo100, 10, 10)
	repo10k := os.Getenv("MDF_PERF_10K_REPO")
	if repo10k == "" {
		repo10k = filepath.Join(t.TempDir(), "repo-10k")
	}
	if _, err := os.Stat(filepath.Join(repo10k, ".git")); err != nil {
		buildCRSynthRepo(t, repo10k, 100, 100)
	}

	isoUserCfg := filepath.Join(t.TempDir(), "user-cfg")
	baseEnv := append(os.Environ(), "MDF_CONFIG_HOME="+isoUserCfg, "XDG_CONFIG_HOME="+isoUserCfg)

	runExternal := func(dir string, env []string, args ...string) []byte {
		cmd := exec.Command(binPath, args...)
		cmd.Dir = dir
		cmd.Env = env
		out, err := cmd.Output()
		if err != nil || len(out) == 0 {
			t.Fatalf("external mdf %v in %s failed: err=%v out=%s", args, dir, err, out)
		}
		return out
	}

	// Stage 1: O(1) git call count check (100 vs 10k == 6) + zero-write verification on --read-only --output.
	counter := testutil.NewGitCallCounter(t)
	extOut := filepath.Join(t.TempDir(), "pkt.json")
	shimEnv := append(append([]string(nil), baseEnv...), "PATH="+counter.EnvPath())

	snap100 := testutil.SnapshotDir(t, repo100)
	_ = counter.ReadAndReset()
	_ = runExternal(repo100, shimEnv, "cr", "--against", "v4", "--read-only", "--output", extOut)
	calls100 := counter.ReadAndReset()
	testutil.AssertRepoUnchanged(t, repo100, snap100)

	snap10k := testutil.SnapshotDir(t, repo10k)
	_ = runExternal(repo10k, shimEnv, "cr", "--against", "v4", "--read-only", "--output", extOut)
	calls10k := counter.ReadAndReset()
	testutil.AssertRepoUnchanged(t, repo10k, snap10k)

	t.Logf("O(1) git call count: calls_100=%d calls_10k=%d (want equal == 6)", len(calls100), len(calls10k))
	if len(calls100) != 6 || len(calls10k) != 6 {
		t.Fatalf("git call count mismatch: calls_100=%d (%v) calls_10k=%d (%v)", len(calls100), calls100, len(calls10k), calls10k)
	}

	// Stage 2: Uninstrumented pure external CLI timings (default PATH, NO shim, warmup=5, n=100).
	verifySummary := func(raw []byte) {
		var env struct {
			OK   bool                 `json:"ok"`
			Data review.OutputSummary `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatalf("unmarshal summary: %v", err)
		}
		if !env.OK || env.Data.ChangedCount != 6 || env.Data.GroupsCount < 1 || env.Data.DiffBytes <= 0 {
			t.Fatalf("anti-fake-fast summary assertion failed: %+v", env)
		}
	}
	verifyPack := func(raw []byte) {
		var env struct {
			OK   bool          `json:"ok"`
			Data review.Report `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatalf("unmarshal pack: %v", err)
		}
		if !env.OK || env.Data.ChangedCount != 6 || len(env.Data.Groups) < 1 || env.Data.DiffBytes <= 0 {
			t.Fatalf("anti-fake-fast pack assertion failed: %+v", env)
		}
	}

	gitPath, _ := exec.LookPath("git")
	t.Logf("Env: os=%s arch=%s git=%s repo=%s bin=%s", runtime.GOOS, runtime.GOARCH, gitPath, repo10k, binPath)

	stReadOnlyOut := measurePerf(5, 100, func() {
		raw := runExternal(repo10k, baseEnv, "cr", "--against", "v4", "--read-only", "--output", extOut)
		verifySummary(raw)
	})
	testutil.AssertRepoUnchanged(t, repo10k, snap10k)

	stDirtyPack := measurePerf(5, 100, func() {
		raw := runExternal(repo10k, baseEnv, "cr")
		verifyPack(raw)
	})

	t.Log(fmtStats("10k · External $OUT/mdf cr --against v4 --read-only --output", 100, stReadOnlyOut))
	t.Log(fmtStats("10k · External $OUT/mdf cr (dirty + cr-snapshot)", 100, stDirtyPack))

	verdict := func(d, limit time.Duration) string {
		if d < limit {
			return "PASS"
		}
		return "UNMET"
	}
	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000.0 }
	const budget = 50 * time.Millisecond
	t.Logf("Budget Verdicts (<50ms): ReadOnlyOutput=%s(%.2fms) DirtyPack=%s(%.2fms)",
		verdict(stReadOnlyOut.P95, budget), ms(stReadOnlyOut.P95),
		verdict(stDirtyPack.P95, budget), ms(stDirtyPack.P95),
	)

	if stReadOnlyOut.P95 >= budget {
		t.Errorf("%s/%s cr --read-only --output p95 = %v >= %v", runtime.GOOS, runtime.GOARCH, stReadOnlyOut.P95, budget)
	}
	if stDirtyPack.P95 >= budget {
		t.Errorf("%s/%s cr (dirty) p95 = %v >= %v", runtime.GOOS, runtime.GOARCH, stDirtyPack.P95, budget)
	}
}
