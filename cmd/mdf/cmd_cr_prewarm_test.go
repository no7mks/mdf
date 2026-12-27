package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/testutil"
)

// newRecordingGitShim creates a PATH shim wrapping real git that logs every
// git invocation's args AND exact stdin bytes (for cat-file --batch) to logDir.
func newRecordingGitShim(t *testing.T) (envPath string, logDir string) {
	t.Helper()
	return newRecordingGitShimWithFailOp(t, "")
}

// newRecordingGitShimWithFailOp creates a PATH shim like newRecordingGitShim, optionally
// failing any git invocation containing failSubcmd with exit 128 on stderr.
func newRecordingGitShimWithFailOp(t *testing.T, failSubcmd string) (envPath string, logDir string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("locate real git: %v", err)
	}
	shimDir := t.TempDir()
	logDir = t.TempDir()
	shim := filepath.Join(shimDir, "git")
	failBlock := ""
	catFileBlock := `    tee "$SEQ.stdin" | exec "$REALGIT" "$@"`
	if failSubcmd != "" {
		failBlock = `case " $* " in
  *" ` + failSubcmd + ` "*)
    i=0
    while [ ! -f "$LOGDIR/cat-file.pid" ] && [ "$i" -lt 200 ]; do
      sleep 0.01
      i=$((i + 1))
    done
    printf 'simulated ` + failSubcmd + ` failure\n' >&2
    exit 128
    ;;
esac
`
		catFileBlock = `    : > "$SEQ.stdin"
    mkfifo "$SEQ.fifo"
    exec 3<&0
    (
      exec 4>"$SEQ.fifo"
      printf '%s\n' "$$" > "$LOGDIR/cat-file.pid.tmp" && mv "$LOGDIR/cat-file.pid.tmp" "$LOGDIR/cat-file.pid"
      trap '' PIPE
      exec tee "$SEQ.stdin" <&3 3<&- >&4 4>&-
    ) &
    printf '%s\n' "$!" > "$LOGDIR/cat-file.teepid.tmp" && mv "$LOGDIR/cat-file.teepid.tmp" "$LOGDIR/cat-file.teepid"
    exec 3<&-
    exec "$REALGIT" "$@" < "$SEQ.fifo"`
	}
	script := `#!/bin/sh
LOGDIR="` + logDir + `"
REALGIT="` + realGit + `"
SEQ=$(mktemp "$LOGDIR/call.XXXXXX")
printf '%s\n' "$*" > "$SEQ.args"
` + failBlock + `case " $* " in
  *" cat-file --batch "*)
` + catFileBlock + `
    ;;
  *)
    exec "$REALGIT" "$@"
    ;;
esac
`
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return shimDir + string(os.PathListSeparator) + os.Getenv("PATH"), logDir
}

func readRecordedCalls(t *testing.T, logDir string) (allArgs []string, catFileStdins []string) {
	t.Helper()
	ents, err := os.ReadDir(logDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, de := range ents {
		name := de.Name()
		full := filepath.Join(logDir, name)
		if strings.HasSuffix(name, ".args") {
			b, _ := os.ReadFile(full)
			allArgs = append(allArgs, strings.TrimSpace(string(b)))
		} else if strings.HasSuffix(name, ".stdin") {
			b, _ := os.ReadFile(full)
			catFileStdins = append(catFileStdins, string(b))
		}
	}
	return allArgs, catFileStdins
}

func assertPrewarmReaped(t *testing.T, logDir string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for _, name := range []string{"cat-file.pid", "cat-file.teepid"} {
		raw, err := os.ReadFile(filepath.Join(logDir, name))
		if err != nil {
			t.Fatalf("missing prewarm %s (prewarm did not start or become ready): %v", name, err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil || pid <= 0 {
			t.Fatalf("invalid %s: %q", name, string(raw))
		}
		for {
			err := syscall.Kill(pid, 0)
			if errors.Is(err, syscall.ESRCH) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("prewarm process %s (pid=%d) still alive after Close() reap", name, pid)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func clearRecordedCalls(t *testing.T, logDir string) {
	t.Helper()
	ents, _ := os.ReadDir(logDir)
	for _, de := range ents {
		_ = os.Remove(filepath.Join(logDir, de.Name()))
	}
}

func initCRPrewarmTestRepo(t *testing.T) string {
	t.Helper()
	dir := testutil.InitTempGitRepo(t)
	runGitCmd(t, dir, "branch", "-M", "v4")
	writeRelFile(t, dir, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nmodules:\n  m0:\n    path: pkg/m0\n")
	writeRelFile(t, dir, "pkg/m0/keep.go", "package m0\nfunc Keep() int { return 1 }\n")
	writeRelFile(t, dir, "pkg/m0/del.go", "package m0\nfunc Del() int { return 2 }\n")
	writeRelFile(t, dir, "docs/note.md", "# Note\n")
	runGitCmd(t, dir, "add", ".")
	runGitCmd(t, dir, "commit", "-m", "base")
	return dir
}

func runCRWithShim(t *testing.T, bin, dir, envPath string, args ...string) (int, string, string) {
	t.Helper()
	return runCLIWithEnv(t, bin, dir, []string{
		"PATH=" + envPath,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
	}, args...)
}

func TestHasGuaranteedBatchObjectMatrix(t *testing.T) {
	t.Parallel()
	validOID := "1111111111111111111111111111111111111111"
	zeroOID := strings.Repeat("0", 40)

	eff := config.EffectiveConfig{
		Repo: config.RepoConfig{
			Contracts: []string{"docs/api"},
		},
	}

	// Unit matrix for isValidNonZeroBatchObject.
	for _, tc := range []struct {
		mode, oid string
		want      bool
	}{
		{"", validOID, false},
		{"000000", validOID, false},
		{"160000", validOID, false},
		{"100644", "", false},
		{"100644", zeroOID, false},
		{"100644", validOID, true},
		{"100755", validOID, true},
		{"120000", validOID, true},
	} {
		if got := isValidNonZeroBatchObject(tc.mode, tc.oid); got != tc.want {
			t.Errorf("isValidNonZeroBatchObject(%q, %q) = %v, want %v", tc.mode, tc.oid, got, tc.want)
		}
	}

	baseSnap := func() gitprobe.Wave1Snapshot {
		return gitprobe.Wave1Snapshot{
			BaseState:   gitprobe.BaseResolved,
			Branch:      "feat/x",
			StatusPaths: map[string]struct{}{"pkg/dirty.go": {}},
			DiffRecords: []gitprobe.Wave1DiffRecord{
				{Path: "pkg/clean.go", BaseMode: "100644", BaseOID: validOID, HeadMode: "100644", HeadOID: validOID},
			},
		}
	}

	if !hasGuaranteedBatchObject(baseSnap(), eff) {
		t.Fatal("expected clean committed diff to satisfy hasGuaranteedBatchObject")
	}

	// Guard rejections.
	sUnresolved := baseSnap()
	sUnresolved.BaseState = gitprobe.BaseTargetMissing
	if hasGuaranteedBatchObject(sUnresolved, eff) {
		t.Fatal("unresolved BaseState must return false")
	}

	sMulti := baseSnap()
	sMulti.NeedMultiBase = true
	if hasGuaranteedBatchObject(sMulti, eff) {
		t.Fatal("NeedMultiBase must return false")
	}

	sAmbig := baseSnap()
	sAmbig.AmbiguousEmptyDeletes = true
	if hasGuaranteedBatchObject(sAmbig, eff) {
		t.Fatal("AmbiguousEmptyDeletes must return false")
	}

	sCfgDirty := baseSnap()
	sCfgDirty.StatusPaths[".mdf/config.yaml"] = struct{}{}
	if hasGuaranteedBatchObject(sCfgDirty, eff) {
		t.Fatal("dirty .mdf/config.yaml must return false")
	}

	sCfgDiff := baseSnap()
	sCfgDiff.DiffRecords = append(sCfgDiff.DiffRecords, gitprobe.Wave1DiffRecord{
		Path: ".mdf/config.yaml", BaseMode: "100644", BaseOID: validOID, HeadMode: "100644", HeadOID: validOID,
	})
	if hasGuaranteedBatchObject(sCfgDiff, eff) {
		t.Fatal("committed .mdf/config.yaml diff must return false")
	}

	// Only dirty path in DiffRecords -> false.
	sOnlyDirty := baseSnap()
	sOnlyDirty.DiffRecords = []gitprobe.Wave1DiffRecord{
		{Path: "pkg/dirty.go", BaseMode: "100644", BaseOID: validOID, HeadMode: "100644", HeadOID: validOID},
	}
	if hasGuaranteedBatchObject(sOnlyDirty, eff) {
		t.Fatal("dirty-only DiffRecords must return false")
	}

	// Hard-isolated docs path excluded, but managed contract under docs/api allowed.
	sDoc := baseSnap()
	sDoc.DiffRecords = []gitprobe.Wave1DiffRecord{
		{Path: "docs/note.md", BaseMode: "100644", BaseOID: validOID, HeadMode: "100644", HeadOID: validOID},
	}
	if hasGuaranteedBatchObject(sDoc, eff) {
		t.Fatal("hard-isolated docs/note.md must return false")
	}
	sContract := baseSnap()
	sContract.DiffRecords = []gitprobe.Wave1DiffRecord{
		{Path: "docs/api/spec.md", BaseMode: "000000", BaseOID: zeroOID, HeadMode: "100644", HeadOID: validOID},
	}
	if !hasGuaranteedBatchObject(sContract, eff) {
		t.Fatal("managed contract docs/api/spec.md with valid HeadOID must return true")
	}

	// NarrowDiagnostic filtering (normalized POSIX prefixes without trailing slash, matching config.LoadEffective).
	effNarrow := eff
	effNarrow.NarrowDiagnostic = true
	effNarrow.Overrides.NarrowPaths = []string{"other"}
	if hasGuaranteedBatchObject(baseSnap(), effNarrow) {
		t.Fatal("unmatched NarrowPaths must return false")
	}
	effNarrow.Overrides.NarrowPaths = []string{"pkg"}
	if !hasGuaranteedBatchObject(baseSnap(), effNarrow) {
		t.Fatal("matched NarrowPaths must return true")
	}

	// Submodule-only and all-zero-only records -> false.
	sSub := baseSnap()
	sSub.DiffRecords = []gitprobe.Wave1DiffRecord{
		{Path: "sub/mod", BaseMode: "160000", BaseOID: validOID, HeadMode: "160000", HeadOID: validOID},
		{Path: "pkg/zero.go", BaseMode: "000000", BaseOID: zeroOID, HeadMode: "000000", HeadOID: zeroOID},
	}
	if hasGuaranteedBatchObject(sSub, eff) {
		t.Fatal("submodule-only / all-zero records must return false")
	}
}

func TestCRPrewarm_AddedDeletedNoAllZeroOID_DefaultAndReadOnly(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)

	for _, tc := range []struct {
		name     string
		readOnly bool
		args     []string
	}{
		{name: "read_only", readOnly: true, args: []string{"cr", "--against", "v4", "--read-only"}},
		{name: "default_pack", readOnly: false, args: []string{"cr", "--against", "v4"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := initCRPrewarmTestRepo(t)
			runGitCmd(t, dir, "checkout", "-b", "feat/add-del-"+tc.name)
			// 1 committed Added file, 1 committed Deleted file, plus 1 dirty tracked edit so Wave-2 hash-object runs.
			writeRelFile(t, dir, "pkg/m0/added.go", "package m0\nfunc Added() int { return 3 }\n")
			runGitCmd(t, dir, "rm", "pkg/m0/del.go")
			runGitCmd(t, dir, "add", "pkg/m0/added.go")
			runGitCmd(t, dir, "commit", "-m", "feat: add and delete files")
			writeRelFile(t, dir, "pkg/m0/keep.go", "package m0\nfunc Keep() int { return 99 }\n")

			before := testutil.SnapshotDir(t, dir)
			envPath, logDir := newRecordingGitShim(t)
			rc, out, stderr := runCRWithShim(t, bin, dir, envPath, tc.args...)
			if rc != 0 || stderr != "" {
				t.Fatalf("cr (%s) failed rc=%d stderr=%q", tc.name, rc, stderr)
			}
			var env struct {
				OK   bool `json:"ok"`
				Data struct {
					ChangedCount int    `json:"changed_count"`
					CodeDigest   string `json:"code_digest"`
				} `json:"data"`
			}
			if err := json.Unmarshal([]byte(out), &env); err != nil || !env.OK || env.Data.ChangedCount != 3 || env.Data.CodeDigest == "" {
				t.Fatalf("unexpected cr (%s) output: %s", tc.name, out)
			}
			if tc.readOnly {
				testutil.AssertRepoUnchanged(t, dir, before)
			}

			allArgs, catStdins := readRecordedCalls(t, logDir)
			if len(allArgs) != 6 {
				t.Fatalf("(%s) expected exactly 6 git calls, got %d: %v", tc.name, len(allArgs), allArgs)
			}
			if len(catStdins) != 1 {
				t.Fatalf("(%s) expected exactly 1 cat-file --batch call, got %d", tc.name, len(catStdins))
			}
			zeros := strings.Repeat("0", 40)
			if strings.Contains(catStdins[0], zeros) {
				t.Fatalf("(%s) cat-file --batch stdin MUST NOT contain all-zero OID:\n%s", tc.name, catStdins[0])
			}
			// Exact 3 OIDs: added.go HeadOID, del.go BaseOID, keep.go BaseOID.
			lines := strings.Split(strings.TrimSpace(catStdins[0]), "\n")
			if len(lines) != 3 {
				t.Fatalf("(%s) expected exactly 3 valid non-zero OIDs (added H, del B, keep B), got %d: %v", tc.name, len(lines), lines)
			}
		})
	}
}

func TestCRPrewarm_ZeroCatFileAndPrevSnapPaths(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)

	// 1. EmptyScope (hard-isolated docs committed + dirty doc so hash-object runs, yet P_our is empty -> 0 cat-file).
	dirEmpty := initCRPrewarmTestRepo(t)
	runGitCmd(t, dirEmpty, "checkout", "-b", "feat/docs-only")
	writeRelFile(t, dirEmpty, "docs/note.md", "# Updated\n")
	runGitCmd(t, dirEmpty, "add", "docs/note.md")
	runGitCmd(t, dirEmpty, "commit", "-m", "docs: update note")
	writeRelFile(t, dirEmpty, "docs/extra.md", "# Dirty doc\n")

	envPath, logDir := newRecordingGitShim(t)
	beforeEmpty := testutil.SnapshotDir(t, dirEmpty)
	rc, out, stderr := runCRWithShim(t, bin, dirEmpty, envPath, "cr", "--against", "v4", "--read-only")
	if rc != 0 || stderr != "" || !strings.Contains(out, `"noop_empty_scope"`) {
		t.Fatalf("empty scope cr failed rc=%d stderr=%q out=%s", rc, stderr, out)
	}
	testutil.AssertRepoUnchanged(t, dirEmpty, beforeEmpty)
	allArgs, catStdins := readRecordedCalls(t, logDir)
	if len(catStdins) != 0 {
		t.Fatalf("EmptyScope MUST spawn 0 cat-file processes, got %d (calls=%v)", len(catStdins), allArgs)
	}

	// 2. already_reviewed, --record, --check, prevSnap incremental, --candidate head, --full.
	dirRev := initCRPrewarmTestRepo(t)
	runGitCmd(t, dirRev, "checkout", "-b", "feat/reviewed")
	writeRelFile(t, dirRev, "pkg/m0/keep.go", "package m0\nfunc Keep() int { return 10 }\n")
	runGitCmd(t, dirRev, "add", "pkg/m0/keep.go")
	runGitCmd(t, dirRev, "commit", "-m", "feat: commit change")
	writeRelFile(t, dirRev, "pkg/m0/del.go", "package m0\nfunc Del() int { return 20 }\n")

	clearRecordedCalls(t, logDir)
	rc1, out1, stderr1 := runCRWithShim(t, bin, dirRev, envPath, "cr")
	if rc1 != 0 || stderr1 != "" {
		t.Fatalf("initial cr failed rc=%d stderr=%q", rc1, stderr1)
	}
	var env1 struct {
		OK   bool `json:"ok"`
		Data struct {
			CodeDigest string `json:"code_digest"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out1), &env1); err != nil || !env1.OK || env1.Data.CodeDigest == "" {
		t.Fatalf("bad initial pack: %s", out1)
	}

	// Record clean approval -> LastReviewed != nil.
	recFile := filepath.Join(t.TempDir(), "record.json")
	writeRelFile(t, filepath.Dir(recFile), filepath.Base(recFile), `{"code_digest":"`+env1.Data.CodeDigest+`","findings":[]}`)
	clearRecordedCalls(t, logDir)
	rcRec, _, stderrRec := runCRWithShim(t, bin, dirRev, envPath, "cr", "--record", recFile)
	if rcRec != 0 || stderrRec != "" {
		t.Fatalf("record failed rc=%d stderr=%q", rcRec, stderrRec)
	}
	if _, catRec := readRecordedCalls(t, logDir); len(catRec) != 0 {
		t.Fatalf("--record must not spawn cat-file, got %d", len(catRec))
	}

	// Re-run cr -> already_reviewed MUST spawn 0 cat-file processes.
	clearRecordedCalls(t, logDir)
	rc2, out2, stderr2 := runCRWithShim(t, bin, dirRev, envPath, "cr")
	if rc2 != 0 || stderr2 != "" || !strings.Contains(out2, `"already_reviewed"`) {
		t.Fatalf("expected already_reviewed rc=%d stderr=%q out=%s", rc2, stderr2, out2)
	}
	if allArgs2, cat2 := readRecordedCalls(t, logDir); len(cat2) != 0 {
		t.Fatalf("already_reviewed MUST spawn 0 cat-file processes, got %d (calls=%v)", len(cat2), allArgs2)
	}

	// --check MUST spawn 0 cat-file processes.
	clearRecordedCalls(t, logDir)
	rcChk, _, stderrChk := runCRWithShim(t, bin, dirRev, envPath, "cr", "--check")
	if rcChk != 0 || stderrChk != "" {
		t.Fatalf("cr --check failed rc=%d stderr=%q", rcChk, stderrChk)
	}
	if _, catChk := readRecordedCalls(t, logDir); len(catChk) != 0 {
		t.Fatalf("cr --check MUST spawn 0 cat-file processes, got %d", len(catChk))
	}

	// --full ignores LastReviewed and runs full pack with exactly 6 git calls and 1 cat-file.
	clearRecordedCalls(t, logDir)
	rcFull, outFull, stderrFull := runCRWithShim(t, bin, dirRev, envPath, "cr", "--full")
	if rcFull != 0 || stderrFull != "" || !strings.Contains(outFull, `"review_required"`) {
		t.Fatalf("cr --full failed rc=%d stderr=%q out=%s", rcFull, stderrFull, outFull)
	}
	if allFull, catFull := readRecordedCalls(t, logDir); len(allFull) != 6 || len(catFull) != 1 {
		t.Fatalf("cr --full expected 6 git calls and 1 cat-file, got total=%d cat=%d (%v)", len(allFull), len(catFull), allFull)
	}

	// --candidate head skips prewarm and succeeds with <= 1 cat-file.
	clearRecordedCalls(t, logDir)
	rcHead, outHead, stderrHead := runCRWithShim(t, bin, dirRev, envPath, "cr", "--candidate", "head", "--read-only")
	if rcHead != 0 || stderrHead != "" || !strings.Contains(outHead, `"review_required"`) {
		t.Fatalf("cr --candidate head failed rc=%d stderr=%q out=%s", rcHead, stderrHead, outHead)
	}
	if _, catHead := readRecordedCalls(t, logDir); len(catHead) != 1 {
		t.Fatalf("cr --candidate head expected 1 cat-file, got %d", len(catHead))
	}

	// Mutate dirty file after review -> prevSnap incremental pack must use <= 1 cat-file and <= 6 total calls
	// and preserve incremental_diff.
	writeRelFile(t, dirRev, "pkg/m0/del.go", "package m0\nfunc Del() int { return 21 }\n")
	clearRecordedCalls(t, logDir)
	rc3, out3, stderr3 := runCRWithShim(t, bin, dirRev, envPath, "cr")
	if rc3 != 0 || stderr3 != "" || !strings.Contains(out3, `"review_required"`) || !strings.Contains(out3, `"incremental_diff"`) {
		t.Fatalf("incremental cr failed rc=%d stderr=%q out=%s", rc3, stderr3, out3)
	}
	allArgs3, catStdins3 := readRecordedCalls(t, logDir)
	if len(catStdins3) > 1 || len(allArgs3) > 6 {
		t.Fatalf("incremental prevSnap cr must have <=1 cat-file and <=6 total calls, got cat=%d total=%d (%v)", len(catStdins3), len(allArgs3), allArgs3)
	}
}

func TestCRPrewarm_NegativePathsAnd103Recovery(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)

	// 1. Merge conflict -> exact ERR_MERGE_CONFLICT, empty stdout, zero side effects, 0 cat-file, paired recovery.
	t.Run("merge_conflict_zero_cat_file", func(t *testing.T) {
		t.Parallel()
		dir := initCRPrewarmTestRepo(t)
		runGitCmd(t, dir, "checkout", "-b", "feat/conf")
		writeRelFile(t, dir, "pkg/m0/keep.go", "package m0\nfunc Keep() int { return 111 }\n")
		runGitCmd(t, dir, "add", "pkg/m0/keep.go")
		runGitCmd(t, dir, "commit", "-m", "feat side")
		runGitCmd(t, dir, "checkout", "v4")
		writeRelFile(t, dir, "pkg/m0/keep.go", "package m0\nfunc Keep() int { return 222 }\n")
		runGitCmd(t, dir, "add", "pkg/m0/keep.go")
		runGitCmd(t, dir, "commit", "-m", "v4 side")
		runGitCmd(t, dir, "checkout", "feat/conf")
		mergeCmd := exec.Command("git", "merge", "v4")
		mergeCmd.Dir = dir
		mergeCmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
		_ = mergeCmd.Run()

		snap := testutil.SnapshotDir(t, dir)
		envPath, logDir := newRecordingGitShim(t)
		rc, out, stderr := runCRWithShim(t, bin, dir, envPath, "cr", "--against", "v4", "--read-only")
		testutil.AssertExitErrCode(t, rc, out, stderr, 1, errcode.ErrMergeConflict)
		testutil.AssertRepoUnchanged(t, dir, snap)
		if _, catStdins := readRecordedCalls(t, logDir); len(catStdins) != 0 {
			t.Fatalf("merge conflict MUST spawn 0 cat-file processes, got %d", len(catStdins))
		}

		// Paired #103 recovery: abort merge and re-run cr.
		runGitCmd(t, dir, "merge", "--abort")
		clearRecordedCalls(t, logDir)
		rcRec, outRec, stderrRec := runCRWithShim(t, bin, dir, envPath, "cr", "--against", "v4", "--read-only")
		if rcRec != 0 || stderrRec != "" || !strings.Contains(outRec, `"ok": true`) {
			t.Fatalf("paired merge conflict recovery failed rc=%d stderr=%q out=%s", rcRec, stderrRec, outRec)
		}
	})

	// 2. Missing --against target ref -> exact ERR_TARGET_NOT_FOUND, zero side effects, 0 cat-file, paired recovery.
	t.Run("target_not_found_zero_cat_file", func(t *testing.T) {
		t.Parallel()
		dir := initCRPrewarmTestRepo(t)
		runGitCmd(t, dir, "checkout", "-b", "feat/missing-target")
		writeRelFile(t, dir, "pkg/m0/keep.go", "package m0\nfunc Keep() int { return 55 }\n")
		runGitCmd(t, dir, "add", "pkg/m0/keep.go")
		runGitCmd(t, dir, "commit", "-m", "feat: commit")
		writeRelFile(t, dir, "pkg/m0/del.go", "package m0\nfunc Del() int { return 66 }\n")

		snap := testutil.SnapshotDir(t, dir)
		envPath, logDir := newRecordingGitShim(t)
		rc, out, stderr := runCRWithShim(t, bin, dir, envPath, "cr", "--against", "does-not-exist", "--read-only")
		testutil.AssertExitErrCode(t, rc, out, stderr, 1, errcode.ErrTargetNotFound)
		testutil.AssertRepoUnchanged(t, dir, snap)
		if _, catStdins := readRecordedCalls(t, logDir); len(catStdins) != 0 {
			t.Fatalf("missing target MUST spawn 0 cat-file processes, got %d", len(catStdins))
		}

		// Paired #103 recovery with valid target ref.
		clearRecordedCalls(t, logDir)
		rcRec, outRec, stderrRec := runCRWithShim(t, bin, dir, envPath, "cr", "--against", "v4", "--read-only")
		if rcRec != 0 || stderrRec != "" || !strings.Contains(outRec, `"ok": true`) {
			t.Fatalf("paired target recovery failed rc=%d stderr=%q out=%s", rcRec, stderrRec, outRec)
		}
		testutil.AssertRepoUnchanged(t, dir, snap)
	})

	// 3. Wave-2 hash-object failure after prewarm Start -> exact ERR_INTERNAL, clean process reap, zero side effects, paired recovery.
	t.Run("wave2_hash_object_failure_reaps_prewarm", func(t *testing.T) {
		t.Parallel()
		dir := initCRPrewarmTestRepo(t)
		runGitCmd(t, dir, "checkout", "-b", "feat/hash-fail")
		writeRelFile(t, dir, "pkg/m0/keep.go", "package m0\nfunc Keep() int { return 77 }\n")
		runGitCmd(t, dir, "add", "pkg/m0/keep.go")
		runGitCmd(t, dir, "commit", "-m", "feat: commit")
		writeRelFile(t, dir, "pkg/m0/del.go", "package m0\nfunc Del() int { return 88 }\n")

		snap := testutil.SnapshotDir(t, dir)
		failEnvPath, failLogDir := newRecordingGitShimWithFailOp(t, "hash-object")
		rc, out, stderr := runCRWithShim(t, bin, dir, failEnvPath, "cr", "--against", "v4", "--read-only")
		testutil.AssertExitErrCode(t, rc, out, stderr, 1, errcode.ErrInternal)
		testutil.AssertRepoUnchanged(t, dir, snap)
		// Prewarmed cat-file signaled reader readiness, exited after Close(), and received 0 bytes on stdin.
		assertPrewarmReaped(t, failLogDir)
		_, catStdins := readRecordedCalls(t, failLogDir)
		if len(catStdins) != 1 || catStdins[0] != "" {
			t.Fatalf("expected 1 prewarmed idle cat-file with empty stdin on hash-object failure, got %q", catStdins)
		}

		// Paired #103 recovery with normal git shim.
		okEnvPath, okLogDir := newRecordingGitShim(t)
		rcRec, outRec, stderrRec := runCRWithShim(t, bin, dir, okEnvPath, "cr", "--against", "v4", "--read-only")
		if rcRec != 0 || stderrRec != "" || !strings.Contains(outRec, `"ok": true`) {
			t.Fatalf("paired hash-object recovery failed rc=%d stderr=%q out=%s", rcRec, stderrRec, outRec)
		}
		testutil.AssertRepoUnchanged(t, dir, snap)
		allArgs, okCats := readRecordedCalls(t, okLogDir)
		if len(allArgs) != 6 || len(okCats) != 1 {
			t.Fatalf("expected 6 git calls and 1 cat-file on recovery, got total=%d cat=%d", len(allArgs), len(okCats))
		}
	})
}
