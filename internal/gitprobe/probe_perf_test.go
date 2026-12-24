package gitprobe

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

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
	return fmt.Sprintf("%-52s n=%3d  min=%6.2fms  p50=%6.2fms  p95=%6.2fms  p99=%6.2fms  max=%6.2fms",
		label, n, ms(s.Min), ms(s.P50), ms(s.P95), ms(s.P99), ms(s.Max))
}

func TestPerf10kHotProbeP95(t *testing.T) {
	if os.Getenv("MDF_PERF_10K") != "1" {
		t.Skip("set MDF_PERF_10K=1 (uninstrumented) to run 10k hot repo p95 benchmark")
	}

	repoDir := os.Getenv("MDF_PERF_10K_REPO")
	if repoDir == "" {
		repoDir = filepath.Join(t.TempDir(), "repo-10k")
	}
	if _, err := os.Stat(filepath.Join(repoDir, ".git")); err != nil {
		testutil.BuildSynthRepo(t, repoDir, 100, 100) // 10,000 managed .go files
	}

	// Build external static binary outside repo.
	binPath := os.Getenv("MDF_PERF_BIN")
	if binPath == "" {
		binPath = filepath.Join(t.TempDir(), "mdf")
		buildCmd := exec.Command("go", "build", "-o", binPath, "../../cmd/mdf")
		buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := buildCmd.CombinedOutput(); err != nil {
			t.Fatalf("build static mdf binary failed: %v\n%s", err, out)
		}
	}

	info, err := DiscoverRepo(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{
		TargetRef:       "v4",
		ManagedPrefixes: []string{"pkg", ".mdf", "docs", "changes", ".github"},
		HistoryPaths:    []string{".mdf/config.yaml"},
	}
	isoUserCfg := filepath.Join(t.TempDir(), "user-cfg")
	cliEnv := append(os.Environ(), "MDF_CONFIG_HOME="+isoUserCfg, "XDG_CONFIG_HOME="+isoUserCfg)

	runner := ExecGitRunner{}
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
	runBareWave1 := func() {
		var wg sync.WaitGroup
		wg.Add(4)
		cmds := [][]string{
			{"--no-optional-locks", "status", "--porcelain=v2", "--branch", "--no-renames", "--ignore-submodules=none", "-z", "--untracked-files=normal"},
			{"--no-optional-locks", "ls-files", "--stage", "-z"},
			{"--no-optional-locks", "diff", "--raw", "--no-abbrev", "--no-renames", "--ignore-submodules=none", "-z", "v4...HEAD"},
			{"--no-optional-locks", "merge-base", "--all", "v4", "HEAD"},
		}
		for _, c := range cmds {
			args := c
			go func() {
				defer wg.Done()
				rc, stderr, err := runner.RunStream(repoDir, args, func(r io.Reader) error {
					_, err := io.Copy(io.Discard, r)
					return err
				})
				if err != nil || rc != 0 {
					panic(fmt.Sprintf("bare %v failed: rc=%d err=%v stderr=%s", args, rc, err, stderr))
				}
			}()
		}
		wg.Wait()
	}
	runExternalStatus := func() {
		cmd := exec.Command(binPath, "status")
		cmd.Dir = repoDir
		cmd.Env = cliEnv
		out, err := cmd.Output()
		if err != nil || len(out) == 0 {
			t.Fatalf("external mdf status failed: err=%v out=%s", err, out)
		}
	}

	gitPath, _ := exec.LookPath("git")
	t.Logf("Env: git=%s repo=%s bin=%s", gitPath, repoDir, binPath)

	// === [1] CLEAN STATE (B != HEAD, W == H) ===
	// 1a. Separate counting + zero-write check (PATH shim active here ONLY)
	counter := testutil.NewGitCallCounter(t)
	snapClean0 := testutil.SnapshotDir(t, repoDir)
	var cleanRes ProbeResult
	counter.WithPATH(t, func() {
		cleanRes, err = Probe(info, opts)
	})
	if err != nil {
		t.Fatalf("Probe(clean) failed: %v", err)
	}
	cleanCalls := counter.ReadAndReset()
	testutil.AssertRepoUnchanged(t, repoDir, snapClean0)
	if len(cleanCalls) != 4 {
		t.Fatalf("clean probe git calls = %d, want 4: %v", len(cleanCalls), cleanCalls)
	}
	t.Logf("Clean verification: git_calls=%d (<=5) entries(B=%d,H=%d,W=%d) diff(B,W)=%d zero_writes=true",
		len(cleanCalls), cleanRes.B.Len(), cleanRes.H.Len(), cleanRes.W.Len(), len(DiffTree(cleanRes.B, cleanRes.W)))

	// 1b. Clean timings (default PATH, NO shim, n=100)
	stBareClean := measurePerf(5, 100, runBareStatus)
	stWave1Clean := measurePerf(5, 100, runBareWave1)
	stProbeClean := measurePerf(5, 100, func() {
		r, pErr := Probe(info, opts)
		if pErr != nil || r.W.Len() < 10000 {
			t.Fatalf("Probe(clean) failed: %v len=%d", pErr, r.W.Len())
		}
	})
	stCLIClean := measurePerf(5, 100, runExternalStatus)
	testutil.AssertRepoUnchanged(t, repoDir, snapClean0)

	t.Log(fmtStats("Clean · Bare git status", 100, stBareClean))
	t.Log(fmtStats("Clean · Bare Wave-1 (4-way)", 100, stWave1Clean))
	t.Log(fmtStats("Clean · In-process gitprobe.Probe (budget <15ms)", 100, stProbeClean))
	t.Log(fmtStats("Clean · External $OUT/mdf status (budget <30ms)", 100, stCLIClean))

	// === [2] DIRTY + UNTRACKED STATE (B != HEAD, W != H) ===
	modPath := filepath.Join(repoDir, "pkg", "m019", "f019.go")
	origMod, err := os.ReadFile(modPath)
	if err != nil {
		t.Fatal(err)
	}
	untrackedPath := filepath.Join(repoDir, "pkg", "m042", "untracked_extra.go")
	writeFile(t, modPath, []byte("package m019\n\nfunc F019() int { return 191919 }\n"), 0o644)
	writeFile(t, untrackedPath, []byte("package m042\n\nfunc Extra() int { return 42 }\n"), 0o644)
	defer func() {
		_ = os.WriteFile(modPath, origMod, 0o644)
		_ = os.Remove(untrackedPath)
	}()

	// 2a. Separate counting + zero-write check
	snapDirty0 := testutil.SnapshotDir(t, repoDir)
	var dirtyRes ProbeResult
	counter.WithPATH(t, func() {
		dirtyRes, err = Probe(info, opts)
	})
	if err != nil {
		t.Fatalf("Probe(dirty) failed: %v", err)
	}
	dirtyCalls := counter.ReadAndReset()
	testutil.AssertRepoUnchanged(t, repoDir, snapDirty0)
	if len(dirtyCalls) != 5 {
		t.Fatalf("dirty probe git calls = %d, want 5: %v", len(dirtyCalls), dirtyCalls)
	}
	t.Logf("Dirty verification: git_calls=%d (<=5) diff(B,W)=%d diff(H,W)=%d zero_writes=true",
		len(dirtyCalls), len(DiffTree(dirtyRes.B, dirtyRes.W)), len(DiffTree(dirtyRes.H, dirtyRes.W)))

	// 2b. Dirty timings (default PATH, NO shim, n=100)
	stBareDirty := measurePerf(5, 100, runBareStatus)
	stProbeDirty := measurePerf(5, 100, func() {
		r, pErr := Probe(info, opts)
		if pErr != nil || len(DiffTree(r.B, r.W)) != 3 {
			t.Fatalf("Probe(dirty) failed: %v diffs=%d", pErr, len(DiffTree(r.B, r.W)))
		}
	})
	stCLIDirty := measurePerf(5, 100, runExternalStatus)
	testutil.AssertRepoUnchanged(t, repoDir, snapDirty0)

	t.Log(fmtStats("Dirty · Bare git status", 100, stBareDirty))
	t.Log(fmtStats("Dirty · In-process gitprobe.Probe (budget <15ms)", 100, stProbeDirty))
	t.Log(fmtStats("Dirty · External $OUT/mdf status (budget <30ms)", 100, stCLIDirty))

	// Explicit independent threshold verdicts (no exemptions or threshold relaxation).
	verdict := func(d, limit time.Duration) string {
		if d < limit {
			return "PASS"
		}
		return "UNMET"
	}
	t.Logf("Budget Verdicts: CleanProbe=%s (%.2fms < 15ms) CleanCLI=%s (%.2fms < 30ms) DirtyProbe=%s (%.2fms < 15ms) DirtyCLI=%s (%.2fms < 30ms)",
		verdict(stProbeClean.P95, 15*time.Millisecond), float64(stProbeClean.P95.Microseconds())/1000.0,
		verdict(stCLIClean.P95, 30*time.Millisecond), float64(stCLIClean.P95.Microseconds())/1000.0,
		verdict(stProbeDirty.P95, 15*time.Millisecond), float64(stProbeDirty.P95.Microseconds())/1000.0,
		verdict(stCLIDirty.P95, 30*time.Millisecond), float64(stCLIDirty.P95.Microseconds())/1000.0,
	)
}

func BenchmarkParseAndConstruct10k(b *testing.B) {
	// Pure in-memory 10k ls-files + status + diff parse & tree build benchmark (H2 isolation).
	var idxBuf bytes.Buffer
	sha := strings.Repeat("a", 40)
	sha2 := strings.Repeat("b", 40)
	for d := 0; d < 100; d++ {
		for f := 0; f < 100; f++ {
			fmt.Fprintf(&idxBuf, "100644 %s 0\tpkg/m%03d/f%03d.go\x00", sha, d, f)
		}
	}
	idxRaw := idxBuf.Bytes()
	stRaw := []byte("# branch.oid " + sha + "\x00# branch.head feat/bench\x00")
	dfRaw := []byte(":100644 100644 " + sha2 + " " + sha + " M\x00pkg/m000/f000.go\x00")
	mbRaw := []byte(sha2 + "\n")

	runner := fakeRunner{runFn: func(_ string, _ []byte, args ...string) (GitResult, error) {
		if len(args) < 2 {
			return GitResult{}, nil
		}
		switch args[1] {
		case "status":
			return GitResult{Stdout: stRaw}, nil
		case "ls-files":
			return GitResult{Stdout: idxRaw}, nil
		case "diff":
			return GitResult{Stdout: dfRaw}, nil
		case "merge-base":
			return GitResult{Stdout: mbRaw}, nil
		default:
			return GitResult{}, nil
		}
	}}
	repo := RepoInfo{Root: "/virtual"}
	opts := Options{TargetRef: "v4", Runner: runner}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := Probe(repo, opts)
		if err != nil || res.W.Len() != 10000 {
			b.Fatalf("Probe failed: %v len=%d", err, res.W.Len())
		}
		if len(DiffTree(res.B, res.W)) != 1 {
			b.Fatalf("unexpected diff count")
		}
	}
}
