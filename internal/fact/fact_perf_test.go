package fact_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/fact"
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
	return fmt.Sprintf("%-60s n=%3d  min=%6.2fms  p50=%6.2fms  p95=%6.2fms  p99=%6.2fms  max=%6.2fms",
		label, n, ms(s.Min), ms(s.P50), ms(s.P95), ms(s.P99), ms(s.Max))
}

func runGitPerf(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
}

func writePerfFile(t *testing.T, fullPath string, data []byte, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(fullPath, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

type faEnvelope struct {
	SchemaVersion string           `json:"schema_version"`
	Command       string           `json:"command"`
	OK            bool             `json:"ok"`
	Data          fact.AuditReport `json:"data"`
}

func TestPerf10k360DocsFactAuditP95(t *testing.T) {
	if os.Getenv("MDF_PERF_10K") != "1" {
		t.Skip("set MDF_PERF_10K=1 (uninstrumented) to run 10k/360 hot repo fact-audit p95 benchmark")
	}

	// Strictly build isolated synthetic 10k fixture inside private t.TempDir() (NEVER touch MDF_PERF_10K_REPO).
	repoDir := filepath.Join(t.TempDir(), "repo-10k-360-fact")
	testutil.BuildSynthCheckRepo(t, repoDir, 100, 100, 360)

	// Switch to v4 baseline and overlay realistic contracts + depends_on chain (m000 <- m001 <- m002).
	runGitPerf(t, repoDir, "checkout", "v4")
	runGitPerf(t, repoDir, "branch", "-D", "feat/synth-check")

	baseMTime := time.Now().Add(-15 * time.Second).Truncate(time.Second)
	branchMTime := baseMTime.Add(time.Second)

	writePerfFile(t, filepath.Join(repoDir, "pkg", "m000", "contract.go"),
		[]byte("package m000\n\n// PublicContract defines the stable v1 contract for m000.\nfunc PublicContract() int { return 1 }\n"), baseMTime)
	writePerfFile(t, filepath.Join(repoDir, "pkg", "m001", "contract.go"),
		[]byte("package m001\n\n// ConsumerContract defines the stable v1 contract for m001.\nfunc ConsumerContract() int { return 1 }\n"), baseMTime)

	// Rebuild .mdf/config.yaml with contracts + m001->m000 & m002->m001 depends_on.
	var cfgBuf strings.Builder
	cfgBuf.WriteString("trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\ncontracts:\n  - pkg/m000/contract.go\n  - pkg/m001/contract.go\nmodules:\n")
	for m := 0; m < 100; m++ {
		modName := fmt.Sprintf("m%03d", m)
		fmt.Fprintf(&cfgBuf, "  %s:\n    path: pkg/%s\n", modName, modName)
		if m == 1 {
			cfgBuf.WriteString("    depends_on:\n      - m000\n")
		} else if m == 2 {
			cfgBuf.WriteString("    depends_on:\n      - m001\n")
		}
	}
	writePerfFile(t, filepath.Join(repoDir, ".mdf", "config.yaml"), []byte(cfgBuf.String()), baseMTime)

	// Update m000/overview.md to explicitly link contract.go + detail-01..03.md (without wildcard tracks over f050.go,
	// so f050.go exercises #35 multi-page leaf denoising cleanly).
	m000Overview := "# Module m000\n\nContract: [contract](../../../pkg/m000/contract.go).\n\n- [Detail 01](detail-01.md)\n- [Detail 02](detail-02.md)\n- [Detail 03](detail-03.md)\n"
	writePerfFile(t, filepath.Join(repoDir, "docs", "system", "m000", "overview.md"), []byte(m000Overview), baseMTime)

	for _, d := range []string{
		filepath.Join(repoDir, "pkg", "m000"),
		filepath.Join(repoDir, "pkg", "m001"),
		filepath.Join(repoDir, "docs", "system", "m000"),
		filepath.Join(repoDir, ".mdf"),
		repoDir,
	} {
		if err := os.Chtimes(d, baseMTime, baseMTime); err != nil {
			t.Fatal(err)
		}
	}

	runGitPerf(t, repoDir, "add", ".")
	runGitPerf(t, repoDir, "commit", "-m", "chore: overlay contracts and depends_on chain on v4")

	// Backdate any tracked files/dirs near current second and refresh hot untracked-cache index for strict racy=0.
	refreshHotIndex := func() {
		t.Helper()
		safeMTime := time.Now().Add(-5 * time.Second).Truncate(time.Second)
		cutoff := time.Now().Add(-2 * time.Second)
		_ = filepath.WalkDir(repoDir, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() && d.Name() == ".git" {
				return filepath.SkipDir
			}
			if info, stErr := d.Info(); stErr == nil && info.ModTime().After(cutoff) {
				_ = os.Chtimes(p, safeMTime, safeMTime)
			}
			return nil
		})
		runGitPerf(t, repoDir, "update-index", "--untracked-cache", "--refresh")
		runGitPerf(t, repoDir, "status", "--porcelain=v2", "--branch", "--untracked-files=normal")
	}
	backdatePaths := func(mtime time.Time, rels ...string) {
		t.Helper()
		for _, rel := range rels {
			p := filepath.Join(repoDir, filepath.FromSlash(rel))
			if _, err := os.Stat(p); err == nil {
				if err := os.Chtimes(p, mtime, mtime); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	verifyRacyZero := func(label string) {
		t.Helper()
		racy := testutil.InspectGitIndexRacy(t, repoDir)
		t.Logf("[%s] Index inspect: entries=%d racy_sec=%d racy_ns=%d disk_racy_sec=%d smudged=%d exts=%v",
			label, racy.Entries, racy.RacySecCount, racy.RacyNSCount, racy.DiskRacySecCount, racy.SmudgedSizeZeroCount, racy.Extensions)
		if racy.Entries < 10364 {
			t.Fatalf("[%s] entries = %d, want >= 10364", label, racy.Entries)
		}
		if racy.RacySecCount != 0 || racy.RacyNSCount != 0 || racy.DiskRacySecCount != 0 || racy.SmudgedSizeZeroCount != 0 {
			t.Fatalf("[%s] hot index is not racy=0: %+v", label, racy)
		}
		if !slices.Contains(racy.Extensions, "TREE") || !slices.Contains(racy.Extensions, "UNTR") {
			t.Fatalf("[%s] expected TREE and UNTR extensions, got %v", label, racy.Extensions)
		}
	}

	refreshHotIndex()
	verifyRacyZero("v4-baseline")

	// Build uninstrumented static binary outside repository.
	binPath := os.Getenv("MDF_PERF_BIN")
	if binPath == "" {
		binPath = filepath.Join(t.TempDir(), "mdf")
		buildCmd := exec.Command("go", "build", "-o", binPath, "../../cmd/mdf")
		buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := buildCmd.CombinedOutput(); err != nil {
			t.Fatalf("build static mdf binary failed: %v\n%s", err, out)
		}
	}

	isoUserCfg := filepath.Join(t.TempDir(), "user-cfg")
	cliEnv := append(os.Environ(), "MDF_CONFIG_HOME="+isoUserCfg, "XDG_CONFIG_HOME="+isoUserCfg)

	runCLI := func(args ...string) []byte {
		cmd := exec.Command(binPath, args...)
		cmd.Dir = repoDir
		cmd.Env = cliEnv
		out, err := cmd.Output()
		if err != nil || len(out) == 0 {
			var stderr string
			if ee, ok := err.(*exec.ExitError); ok {
				stderr = string(ee.Stderr)
			}
			t.Fatalf("external mdf %v failed: err=%v stderr=%s out=%s", args, err, stderr, out)
		}
		return out
	}

	countCLIGitCalls := func(args ...string) (int, []string, []byte) {
		counter := testutil.NewGitCallCounter(t)
		cmd := exec.Command(binPath, args...)
		cmd.Dir = repoDir
		env := make([]string, 0, len(cliEnv)+1)
		for _, kv := range cliEnv {
			if !strings.HasPrefix(kv, "PATH=") {
				env = append(env, kv)
			}
		}
		env = append(env, "PATH="+counter.EnvPath())
		cmd.Env = env
		out, err := cmd.Output()
		if err != nil || len(out) == 0 {
			var stderr string
			if ee, ok := err.(*exec.ExitError); ok {
				stderr = string(ee.Stderr)
			}
			t.Fatalf("counting mdf %v failed: err=%v stderr=%s", args, err, stderr)
		}
		calls := counter.ReadAndReset()
		return len(calls), calls, out
	}

	decodeEnv := func(raw []byte) faEnvelope {
		var env faEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatalf("unmarshal fa envelope failed: %v\n%s", err, raw)
		}
		if !env.OK || env.Command != "fact-audit" {
			t.Fatalf("unexpected fa envelope: %+v", env)
		}
		return env
	}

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

	gitPath, _ := exec.LookPath("git")
	binBytes, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("read mdf binary for sha256 failed: %v", err)
	}
	binSum := sha256.Sum256(binBytes)
	binSHA256 := hex.EncodeToString(binSum[:])
	headSHA := strings.TrimSpace(os.Getenv("MDF_PERF_HEAD"))
	cleanState := strings.TrimSpace(os.Getenv("MDF_PERF_CLEAN"))
	if headSHA == "" {
		if out, gErr := exec.Command("git", "rev-parse", "HEAD").Output(); gErr == nil {
			headSHA = strings.TrimSpace(string(out))
		}
	}
	if cleanState == "" {
		if out, gErr := exec.Command("git", "status", "--short").Output(); gErr == nil {
			if len(strings.TrimSpace(string(out))) == 0 {
				cleanState = "true"
			} else {
				cleanState = "false"
			}
		}
	}
	t.Logf("Provenance: head=%s clean=%s bin_sha256=%s", headSHA, cleanState, binSHA256)
	t.Logf("Env: goos=%s goarch=%s git=%s repo=%s bin=%s", runtime.GOOS, runtime.GOARCH, gitPath, repoDir, binPath)

	// === [A1] Clean same-base zero diff (W == H == B on v4) ===
	snapA1 := testutil.SnapshotDir(t, repoDir)
	nCallsA1, callsA1, rawA1 := countCLIGitCalls("fa", "--against", "HEAD")
	nCallsA1Q, callsA1Q, rawA1Q := countCLIGitCalls("fa", "--against", "HEAD", "--quick")
	testutil.AssertRepoUnchanged(t, repoDir, snapA1)
	envA1, envA1Q := decodeEnv(rawA1), decodeEnv(rawA1Q)
	if !envA1.Data.EmptyScope || envA1.Data.Status != fact.StatusPassed || !envA1Q.Data.EmptyScope || envA1Q.Data.Status != fact.StatusPassed {
		t.Fatalf("A1 expected empty_scope=true/passed: a1=%+v a1q=%+v", envA1.Data, envA1Q.Data)
	}
	if nCallsA1 != 4 || nCallsA1Q != 4 {
		t.Fatalf("A1 git calls = (%d, %d), want (4, 4): %v | %v", nCallsA1, nCallsA1Q, callsA1, callsA1Q)
	}
	stBareClean := measurePerf(5, 100, runBareStatus)
	stA1 := measurePerf(5, 100, func() { runCLI("fa", "--against", "HEAD") })
	stA1Q := measurePerf(5, 100, func() { runCLI("fa", "--against", "HEAD", "--quick") })
	testutil.AssertRepoUnchanged(t, repoDir, snapA1)

	// === [A2a] Committed isolated/test changes (W == H clean, != B) ===
	runGitPerf(t, repoDir, "checkout", "-b", "perf/a2a")
	writePerfFile(t, filepath.Join(repoDir, "pkg", "m000", "f000_test.go"),
		[]byte("package m000\n\nimport \"testing\"\n\nfunc TestSmoke(t *testing.T) {}\n"), branchMTime)
	writePerfFile(t, filepath.Join(repoDir, "changes", "unreleased", "note.md"),
		[]byte("---\ncategory: Changed\n---\n\n- Perf test note\n"), branchMTime)
	backdatePaths(branchMTime, "pkg/m000", "changes/unreleased", "changes")
	runGitPerf(t, repoDir, "add", "pkg/m000/f000_test.go", "changes/unreleased/note.md")
	runGitPerf(t, repoDir, "commit", "-m", "test: isolated test and daily fragment")
	refreshHotIndex()
	verifyRacyZero("A2a")

	snapA2a := testutil.SnapshotDir(t, repoDir)
	nCallsA2a, callsA2a, rawA2a := countCLIGitCalls("fa", "--against", "v4")
	nCallsA2aQ, callsA2aQ, rawA2aQ := countCLIGitCalls("fa", "--against", "v4", "--quick")
	testutil.AssertRepoUnchanged(t, repoDir, snapA2a)
	if !decodeEnv(rawA2a).Data.EmptyScope || !decodeEnv(rawA2aQ).Data.EmptyScope {
		t.Fatalf("A2a expected empty_scope=true: %s | %s", rawA2a, rawA2aQ)
	}
	if nCallsA2a != 4 || nCallsA2aQ != 4 {
		t.Fatalf("A2a git calls = (%d, %d), want (4, 4): %v | %v", nCallsA2a, nCallsA2aQ, callsA2a, callsA2aQ)
	}
	stA2a := measurePerf(5, 100, func() { runCLI("fa", "--against", "v4") })
	stA2aQ := measurePerf(5, 100, func() { runCLI("fa", "--against", "v4", "--quick") })
	testutil.AssertRepoUnchanged(t, repoDir, snapA2a)

	// === [A2b] Dirty isolated/test changes (W != H) ===
	runGitPerf(t, repoDir, "checkout", "v4")
	refreshHotIndex()
	writePerfFile(t, filepath.Join(repoDir, "pkg", "m000", "f000_test.go"),
		[]byte("package m000\n\nimport \"testing\"\n\nfunc TestDirty(t *testing.T) {}\n"), branchMTime)
	writePerfFile(t, filepath.Join(repoDir, "pkg", "m000", "extra_test.go"),
		[]byte("package m000\n\nimport \"testing\"\n\nfunc TestExtra(t *testing.T) {}\n"), branchMTime)
	snapA2b := testutil.SnapshotDir(t, repoDir)
	nCallsA2b, callsA2b, rawA2b := countCLIGitCalls("fa", "--against", "v4")
	nCallsA2bQ, callsA2bQ, rawA2bQ := countCLIGitCalls("fa", "--against", "v4", "--quick")
	testutil.AssertRepoUnchanged(t, repoDir, snapA2b)
	if !decodeEnv(rawA2b).Data.EmptyScope || !decodeEnv(rawA2bQ).Data.EmptyScope {
		t.Fatalf("A2b expected empty_scope=true: %s | %s", rawA2b, rawA2bQ)
	}
	if nCallsA2b != 5 || nCallsA2bQ != 5 {
		t.Fatalf("A2b git calls = (%d, %d), want (5, 5): %v | %v", nCallsA2b, nCallsA2bQ, callsA2b, callsA2bQ)
	}
	stA2b := measurePerf(5, 100, func() { runCLI("fa", "--against", "v4") })
	stA2bQ := measurePerf(5, 100, func() { runCLI("fa", "--against", "v4", "--quick") })
	testutil.AssertRepoUnchanged(t, repoDir, snapA2b)
	_ = os.Remove(filepath.Join(repoDir, "pkg", "m000", "f000_test.go"))
	_ = os.Remove(filepath.Join(repoDir, "pkg", "m000", "extra_test.go"))

	// === [B1] Clean non-empty delivery branch (contract + private impl -> 1-hop m001, 0 m002, omitted leaves) ===
	runGitPerf(t, repoDir, "checkout", "-b", "perf/b1", "v4")
	writePerfFile(t, filepath.Join(repoDir, "pkg", "m000", "contract.go"),
		[]byte("package m000\n\n// PublicContract defines v2.\nfunc PublicContract() int { return 2 }\n"), branchMTime)
	writePerfFile(t, filepath.Join(repoDir, "pkg", "m000", "f050.go"),
		[]byte("package m000\n\nfunc F050() int { return 505050 }\n"), branchMTime)
	backdatePaths(branchMTime, "pkg/m000")
	runGitPerf(t, repoDir, "add", "pkg/m000/contract.go", "pkg/m000/f050.go")
	runGitPerf(t, repoDir, "commit", "-m", "feat: update m000 contract and private impl")
	refreshHotIndex()
	verifyRacyZero("B1")

	snapB1 := testutil.SnapshotDir(t, repoDir)
	nCallsB1, callsB1, rawB1 := countCLIGitCalls("fa", "--against", "v4")
	nCallsB1Q, callsB1Q, rawB1Q := countCLIGitCalls("fa", "--against", "v4", "--quick")
	nCallsB1Std, _, _ := countCLIGitCalls("fa")
	testutil.AssertRepoUnchanged(t, repoDir, snapB1)

	envB1 := decodeEnv(rawB1)
	envB1Q := decodeEnv(rawB1Q)
	if envB1.Data.EmptyScope || envB1Q.Data.EmptyScope || envB1Q.Data.Status != fact.StatusPassed {
		t.Fatalf("B1 unexpected status: b1=%+v b1q=%+v", envB1.Data, envB1Q.Data)
	}
	if !slices.Contains(envB1.Data.PrimaryDocs, "docs/system/m000/overview.md") {
		t.Fatalf("B1 missing m000/overview.md in PrimaryDocs: %v", envB1.Data.PrimaryDocs)
	}
	if !slices.Contains(envB1.Data.RelatedDocs, "docs/system/m001/overview.md") {
		t.Fatalf("B1 missing 1-hop m001/overview.md in RelatedDocs: %v", envB1.Data.RelatedDocs)
	}
	for _, d := range append(append([]string(nil), envB1.Data.PrimaryDocs...), envB1.Data.RelatedDocs...) {
		if strings.Contains(d, "m002") {
			t.Fatalf("B1 2-hop m002 must not be impacted: %v", d)
		}
	}
	if len(envB1.Data.OmittedLeafDocs) == 0 {
		t.Fatalf("B1 expected m000 leaf docs folded into OmittedLeafDocs, got 0")
	}
	if nCallsB1 != 4 || nCallsB1Q != 4 || nCallsB1Std != 4 {
		t.Fatalf("B1 git calls = (%d, %d, %d), want (4, 4, 4): %v | %v", nCallsB1, nCallsB1Q, nCallsB1Std, callsB1, callsB1Q)
	}

	stB1 := measurePerf(5, 100, func() { runCLI("fa", "--against", "v4") })
	stB1Q := measurePerf(5, 100, func() { runCLI("fa", "--against", "v4", "--quick") })
	stB1Std := measurePerf(5, 100, func() { runCLI("fa") })
	testutil.AssertRepoUnchanged(t, repoDir, snapB1)

	// Diagnostic in-process fact.Audit (t.Log only, no artificial hard gate).
	info, err := gitprobe.DiscoverRepo(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	eff, err := config.LoadEffective(repoDir, config.Overrides{TargetRef: "v4"})
	if err != nil {
		t.Fatal(err)
	}
	b1Probe, err := gitprobe.Probe(info, gitprobe.Options{
		TargetRef:       "v4",
		ManagedPrefixes: scope.ManagedPrefixes(eff.Repo),
		HistoryPaths:    []string{".mdf/config.yaml"},
	})
	if err != nil {
		t.Fatal(err)
	}
	stInProcB1 := measurePerf(5, 50, func() {
		rep, _, aErr := fact.Audit(fact.Options{
			Repo:            info,
			EffectiveConfig: eff,
			Probe:           b1Probe,
			Candidate:       fact.CandidateWorktree,
			ReadOnly:        true,
			Loader:          fact.NewBlobLoader(repoDir, b1Probe, nil),
		})
		if aErr != nil || rep.EmptyScope {
			t.Fatalf("in-proc fact.Audit unexpected: rep=%+v err=%v", rep, aErr)
		}
	})

	// === [B2] Dirty worktree + untracked managed files 1 -> 1,000 O(1) scaling ===
	writePerfFile(t, filepath.Join(repoDir, "pkg", "m019", "f019.go"),
		[]byte("package m019\n\nfunc F019() int { return 191919 }\n"), branchMTime)
	writePerfFile(t, filepath.Join(repoDir, "pkg", "m042", "u0000.go"),
		[]byte("package m042\n\nfunc U0() int { return 0 }\n"), branchMTime)

	snapB2_1 := testutil.SnapshotDir(t, repoDir)
	nCallsB2_1, callsB2_1, _ := countCLIGitCalls("fa", "--against", "v4")
	nCallsB2Q_1, _, _ := countCLIGitCalls("fa", "--against", "v4", "--quick")
	testutil.AssertRepoUnchanged(t, repoDir, snapB2_1)
	if nCallsB2_1 < 5 || nCallsB2_1 > 8 || nCallsB2Q_1 < 5 || nCallsB2Q_1 > 8 {
		t.Fatalf("B2(1) git calls = (%d, %d), want in [5, 8]: %v", nCallsB2_1, nCallsB2Q_1, callsB2_1)
	}

	stBareDirty := measurePerf(5, 100, runBareStatus)
	stB2 := measurePerf(5, 100, func() { runCLI("fa", "--against", "v4") })
	stB2Q := measurePerf(5, 100, func() { runCLI("fa", "--against", "v4", "--quick") })
	testutil.AssertRepoUnchanged(t, repoDir, snapB2_1)

	// Scale untracked managed files under pkg/m042/ from 1 -> 1,000 and verify O(1) constant git call count!
	for i := 1; i < 1000; i++ {
		p := filepath.Join(repoDir, "pkg", "m042", fmt.Sprintf("u%04d.go", i))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("package m042\n\nfunc U%d() int { return %d }\n", i, i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	snapB2_1k := testutil.SnapshotDir(t, repoDir)
	nCallsB2_1k, callsB2_1k, _ := countCLIGitCalls("fa", "--against", "v4")
	nCallsB2Q_1k, _, _ := countCLIGitCalls("fa", "--against", "v4", "--quick")
	testutil.AssertRepoUnchanged(t, repoDir, snapB2_1k)
	if nCallsB2_1k != nCallsB2_1 || nCallsB2Q_1k != nCallsB2Q_1 {
		t.Fatalf("B2 scaling O(1) violated: 1->1000 git calls (%d->%d, quick %d->%d): %v",
			nCallsB2_1, nCallsB2_1k, nCallsB2Q_1, nCallsB2Q_1k, callsB2_1k)
	}

	// Report all measurements clearly.
	t.Logf("Git calls: A1=%d A1Q=%d A2a=%d A2aQ=%d A2b=%d A2bQ=%d B1=%d B1Q=%d B1Std=%d B2(1)=%d B2(1000)=%d B2Q(1000)=%d zero_writes=true",
		nCallsA1, nCallsA1Q, nCallsA2a, nCallsA2aQ, nCallsA2b, nCallsA2bQ, nCallsB1, nCallsB1Q, nCallsB1Std, nCallsB2_1, nCallsB2_1k, nCallsB2Q_1k)
	t.Log(fmtStats("Diag · In-proc fact.Audit B1 (no hard gate)", 50, stInProcB1))
	t.Log(fmtStats("Diag · Clean Bare git status", 100, stBareClean))
	t.Log(fmtStats("Diag · Dirty Bare git status", 100, stBareDirty))
	t.Log(fmtStats("A1  · Clean Empty fa --against HEAD (<20ms)", 100, stA1))
	t.Log(fmtStats("A1Q · Clean Empty fa --against HEAD --quick (<20ms)", 100, stA1Q))
	t.Log(fmtStats("A2a · Clean Isolated fa --against v4 (<20ms)", 100, stA2a))
	t.Log(fmtStats("A2aQ· Clean Isolated fa --against v4 --quick (<20ms)", 100, stA2aQ))
	t.Log(fmtStats("A2b · Dirty Isolated fa --against v4 (<20ms)", 100, stA2b))
	t.Log(fmtStats("A2bQ· Dirty Isolated fa --against v4 --quick (<20ms)", 100, stA2bQ))
	t.Log(fmtStats("B1  · Clean NonEmpty fa --against v4 (<50ms)", 100, stB1))
	t.Log(fmtStats("B1Q · Clean NonEmpty fa --against v4 --quick (<50ms)", 100, stB1Q))
	t.Log(fmtStats("B1S · Clean NonEmpty fa (<50ms)", 100, stB1Std))
	t.Log(fmtStats("B2  · Dirty NonEmpty fa --against v4 (<50ms)", 100, stB2))
	t.Log(fmtStats("B2Q · Dirty NonEmpty fa --against v4 --quick (<50ms)", 100, stB2Q))

	// Hard #115 CLI gates on Linux native Git/ext4 (record truthfully on macOS without hiding overruns).
	checks := []struct {
		name  string
		p95   time.Duration
		limit time.Duration
	}{
		{"A1", stA1.P95, 20 * time.Millisecond},
		{"A1Q", stA1Q.P95, 20 * time.Millisecond},
		{"A2a", stA2a.P95, 20 * time.Millisecond},
		{"A2aQ", stA2aQ.P95, 20 * time.Millisecond},
		{"A2b", stA2b.P95, 20 * time.Millisecond},
		{"A2bQ", stA2bQ.P95, 20 * time.Millisecond},
		{"B1", stB1.P95, 50 * time.Millisecond},
		{"B1Q", stB1Q.P95, 50 * time.Millisecond},
		{"B1Std", stB1Std.P95, 50 * time.Millisecond},
		{"B2", stB2.P95, 50 * time.Millisecond},
		{"B2Q", stB2Q.P95, 50 * time.Millisecond},
	}
	var verdicts []string
	for _, c := range checks {
		v := "PASS"
		if c.p95 >= c.limit {
			v = "UNMET"
			if runtime.GOOS == "linux" {
				t.Errorf("linux %s p95 = %v, exceeds %v budget", c.name, c.p95, c.limit)
			}
		}
		verdicts = append(verdicts, fmt.Sprintf("%s=%s(%.2fms<%dms)", c.name, v, float64(c.p95.Microseconds())/1000.0, c.limit.Milliseconds()))
	}
	t.Logf("Budget Verdicts (%s): %s", runtime.GOOS, strings.Join(verdicts, " "))
}
