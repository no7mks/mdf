package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/review"
	"github.com/no7mks/mdf/internal/store"
	"github.com/no7mks/mdf/internal/testutil"
)

func runGitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func setupCRRepo(t *testing.T) string {
	t.Helper()
	repo := testutil.InitTempGitRepo(t)
	runGitCmd(t, repo, "branch", "-M", "v4")
	writeRelFile(t, repo, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nmodules:\n  app:\n    path: pkg/app\n")
	writeRelFile(t, repo, "pkg/app/app.go", "package app\n\nfunc Run() int { return 1 }\n")
	runGitCmd(t, repo, "add", ".")
	runGitCmd(t, repo, "commit", "-m", "chore: seed v4")
	runGitCmd(t, repo, "checkout", "-b", "feat/cr-e2e")
	writeRelFile(t, repo, "pkg/app/app.go", "package app\n\nfunc Run() int { return 2 }\n")
	runGitCmd(t, repo, "add", "pkg/app/app.go")
	runGitCmd(t, repo, "commit", "-m", "feat: update app")
	return repo
}

func decodeCREnvelope(t *testing.T, stdout string) (ok bool, rep review.Report, warnings []string) {
	t.Helper()
	var env struct {
		SchemaVersion string        `json:"schema_version"`
		Command       string        `json:"command"`
		OK            bool          `json:"ok"`
		Data          review.Report `json:"data"`
		Warnings      []string      `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("decode cr envelope failed: %v\nstdout=%s", err, stdout)
	}
	if env.Command != "code-review" {
		t.Errorf("command = %q, want code-review", env.Command)
	}
	return env.OK, env.Data, env.Warnings
}

func TestParseCRArgsMatrix(t *testing.T) {
	t.Parallel()
	badArgs := [][]string{
		{"--unknown"},
		{"--against"},
		{"--against", "v4", "--against", "v4"},
		{"--against=-bad"},
		{"--output"},
		{"--output="},
		{"--output", "a", "--output", "b"},
		{"--candidate"},
		{"--candidate", "bogus"},
		{"--candidate", "head", "--candidate", "worktree"},
		{"--reviewers"},
		{"--reviewers", "0"},
		{"--reviewers", "abc"},
		{"--reviewers", "2", "--reviewers", "3"},
		{"--model"},
		{"--model="},
		{"--model", "a", "--model", "b"},
		{"--record"},
		{"--record="},
		{"--record", "a", "--record", "b"},
		{"--record", "a.json", "--check"},
		{"--record", "a.json", "--read-only"},
		{"--record", "a.json", "--output", "/tmp/x"},
		{"--record", "a.json", "--full"},
		{"--record", "a.json", "--reviewers", "2"},
		{"--record", "a.json", "--model", "neon"},
		{"--record", "a.json", "pkg/app"},
		{"--check", "--read-only"},
		{"--check", "pkg/app"},
	}
	for _, args := range badArgs {
		if _, err := parseCRArgs(args); err == nil {
			t.Errorf("parseCRArgs(%v) succeeded, want ERR_INVALID_USAGE", args)
		} else {
			testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		}
	}

	got, err := parseCRArgs([]string{"--against=v4", "--read-only", "--output=/tmp/p.json", "--candidate=head", "--reviewers=3", "--model=neon", "--full", "--", "pkg/app"})
	if err != nil {
		t.Fatalf("valid parseCRArgs failed: %v", err)
	}
	if got.against != "v4" || !got.readOnly || got.candidate != review.CandidateHead || got.reviewers != 3 || !got.explicitReviewers || got.modelHint != "neon" || !got.full || len(got.narrowPaths) != 1 {
		t.Fatalf("unexpected parsed args: %+v", got)
	}
}

func TestGitCRPairedNegativesN1ToN10(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)
	// Shared strictly read-only fixture repo reused by N-CR1/N-CR2/N-CR8;
	// each subtest still performs its own independent SnapshotDir + AssertRepoUnchanged check.
	readOnlyRepo := setupCRRepo(t)

	// N-CR1: invalid CLI flags / mutual exclusion + recovery.
	t.Run("N-CR1_invalid_usage", func(t *testing.T) {
		t.Parallel()
		before := testutil.SnapshotDir(t, readOnlyRepo)
		code, out, errOut := runCLI(t, bin, readOnlyRepo, "cr", "--record", "x.json", "--read-only")
		testutil.AssertExitErrCode(t, code, out, errOut, 2, errcode.ErrInvalidUsage)
		testutil.AssertRepoUnchanged(t, readOnlyRepo, before)

		code, out, errOut = runCLI(t, bin, readOnlyRepo, "cr", "--against", "v4", "--read-only")
		if code != 0 || errOut != "" {
			t.Fatalf("N-CR1 recovery failed: code=%d err=%s", code, errOut)
		}
		testutil.AssertRepoUnchanged(t, readOnlyRepo, before)
	})

	// N-CR2: invalid --output inside repo / .git / existing dir + recovery outside repo.
	t.Run("N-CR2_output_boundary", func(t *testing.T) {
		t.Parallel()
		extDir := t.TempDir()
		before := testutil.SnapshotDir(t, readOnlyRepo)
		for _, badOut := range []string{
			filepath.Join(readOnlyRepo, "in-repo.json"),
			filepath.Join(readOnlyRepo, ".git", "in-git.json"),
			extDir,
		} {
			code, out, errOut := runCLI(t, bin, readOnlyRepo, "cr", "--against", "v4", "--read-only", "--output", badOut)
			testutil.AssertExitErrCode(t, code, out, errOut, 2, errcode.ErrInvalidUsage)
			testutil.AssertRepoUnchanged(t, readOnlyRepo, before)
		}
		goodOut := filepath.Join(extDir, "out.json")
		code, out, errOut := runCLI(t, bin, readOnlyRepo, "cr", "--against", "v4", "--read-only", "--output", goodOut)
		if code != 0 || errOut != "" || !strings.Contains(out, goodOut) {
			t.Fatalf("N-CR2 recovery failed: code=%d out=%s err=%s", code, out, errOut)
		}
		testutil.AssertRepoUnchanged(t, readOnlyRepo, before)
	})

	// N-CR3: non-git directory + recovery via git init.
	t.Run("N-CR3_not_git_repo", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		before := testutil.SnapshotDir(t, dir)
		code, out, errOut := runCLI(t, bin, dir, "cr")
		testutil.AssertExitErrCode(t, code, out, errOut, 1, errcode.ErrNotGitRepo)
		testutil.AssertRepoUnchanged(t, dir, before)

		runGitCmd(t, dir, "init", "-b", "v4")
		code, out, errOut = runCLI(t, bin, dir, "cr")
		if code != 0 || errOut != "" {
			t.Fatalf("N-CR3 recovery failed: code=%d out=%s err=%s", code, out, errOut)
		}
		ok, rep, warns := decodeCREnvelope(t, out)
		if !ok || !rep.EmptyScope || len(warns) == 0 {
			t.Fatalf("N-CR3 unborn recovery unexpected: ok=%v rep=%+v warns=%v", ok, rep, warns)
		}
	})

	// N-CR4: invalid config / escaping narrow path + recovery.
	t.Run("N-CR4_config_invalid", func(t *testing.T) {
		t.Parallel()
		repo := setupCRRepo(t)
		before := testutil.SnapshotDir(t, repo)
		code, out, errOut := runCLI(t, bin, repo, "cr", "../escape")
		testutil.AssertExitErrCode(t, code, out, errOut, 1, errcode.ErrConfigInvalid)
		testutil.AssertRepoUnchanged(t, repo, before)

		writeRelFile(t, repo, ".mdf/config.yaml", "trunk: v4\nmodel: forbidden-in-repo\n")
		beforeBad := testutil.SnapshotDir(t, repo)
		code, out, errOut = runCLI(t, bin, repo, "cr")
		testutil.AssertExitErrCode(t, code, out, errOut, 1, errcode.ErrConfigInvalid)
		testutil.AssertRepoUnchanged(t, repo, beforeBad)

		runGitCmd(t, repo, "checkout", "--", ".mdf/config.yaml")
		code, _, errOut = runCLI(t, bin, repo, "cr", "--read-only", "pkg/app")
		if code != 0 || errOut != "" {
			t.Fatalf("N-CR4 recovery failed: code=%d err=%s", code, errOut)
		}
	})

	// N-CR5: half-side symmetric pin mismatch + recovery.
	t.Run("N-CR5_pin_mismatch", func(t *testing.T) {
		t.Parallel()
		repo := setupCRRepo(t)
		writeRelFile(t, repo, ".mdf/config.yaml", "trunk: v4\nmdf_version: v4.0.0\n")
		before := testutil.SnapshotDir(t, repo)
		code, out, errOut := runCLI(t, bin, repo, "cr")
		testutil.AssertExitErrCode(t, code, out, errOut, 1, errcode.ErrPinMismatch)
		testutil.AssertRepoUnchanged(t, repo, before)

		runGitCmd(t, repo, "checkout", "--", ".mdf/config.yaml")
		code, _, errOut = runCLI(t, bin, repo, "cr", "--read-only")
		if code != 0 || errOut != "" {
			t.Fatalf("N-CR5 recovery failed: code=%d err=%s", code, errOut)
		}
	})

	// N-CR6: unresolved merge conflict after prior snapshot -> ERR_MERGE_CONFLICT, then --ours recovery detects base_blob_changed.
	t.Run("N-CR6_merge_conflict", func(t *testing.T) {
		t.Parallel()
		repo := setupCRRepo(t)
		// Record round 1 first.
		code, out, _ := runCLI(t, bin, repo, "cr", "--against", "v4")
		if code != 0 {
			t.Fatalf("round 1 pack failed: %d", code)
		}
		_, rep1, _ := decodeCREnvelope(t, out)
		recFile := filepath.Join(t.TempDir(), "rec.json")
		writeRelFile(t, filepath.Dir(recFile), filepath.Base(recFile), `{"code_digest":"`+rep1.CodeDigest+`","findings":[]}`)
		if c, _, e := runCLI(t, bin, repo, "cr", "--record", recFile, "--against", "v4"); c != 0 {
			t.Fatalf("round 1 record failed: %d %s", c, e)
		}

		// Create conflicting change on v4 and start merge.
		runGitCmd(t, repo, "checkout", "v4")
		writeRelFile(t, repo, "pkg/app/app.go", "package app\n\nfunc Run() int { return 99 }\n")
		runGitCmd(t, repo, "add", "pkg/app/app.go")
		runGitCmd(t, repo, "commit", "-m", "feat: upstream conflict")
		runGitCmd(t, repo, "checkout", "feat/cr-e2e")
		mCmd := exec.Command("git", "merge", "--no-ff", "v4")
		mCmd.Dir = repo
		mCmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
		_ = mCmd.Run()

		before := testutil.SnapshotDir(t, repo)
		code, out, errOut := runCLI(t, bin, repo, "cr", "--against", "v4")
		testutil.AssertExitErrCode(t, code, out, errOut, 1, errcode.ErrMergeConflict)
		testutil.AssertRepoUnchanged(t, repo, before)

		// Recovery: resolve --ours and commit.
		runGitCmd(t, repo, "checkout", "--ours", "pkg/app/app.go")
		runGitCmd(t, repo, "add", "pkg/app/app.go")
		runGitCmd(t, repo, "commit", "-m", "chore: resolve ours")
		code, out, errOut = runCLI(t, bin, repo, "cr", "--against", "v4")
		if code != 0 || errOut != "" {
			t.Fatalf("N-CR6 recovery failed: code=%d err=%s", code, errOut)
		}
		_, repAfter, _ := decodeCREnvelope(t, out)
		if repAfter.ChangedCount != 1 || repAfter.Changed[0].Reason != "base_blob_changed" {
			t.Fatalf("expected base_blob_changed after --ours recovery, got %+v", repAfter.Changed)
		}
	})

	// N-CR7: shallow clone missing merge-base -> ERR_SHALLOW_HISTORY + unshallow recovery.
	t.Run("N-CR7_shallow_history", func(t *testing.T) {
		t.Parallel()
		origin := testutil.InitTempGitRepo(t)
		runGitCmd(t, origin, "branch", "-M", "v4")
		writeRelFile(t, origin, "a.go", "package a\nfunc A() int { return 1 }\n")
		runGitCmd(t, origin, "add", ".")
		runGitCmd(t, origin, "commit", "-m", "c1")
		writeRelFile(t, origin, "a.go", "package a\nfunc A() int { return 2 }\n")
		runGitCmd(t, origin, "add", ".")
		runGitCmd(t, origin, "commit", "-m", "c2")
		runGitCmd(t, origin, "checkout", "-b", "feat/sh", "HEAD~1")
		writeRelFile(t, origin, "b.go", "package a\nfunc B() int { return 3 }\n")
		runGitCmd(t, origin, "add", ".")
		runGitCmd(t, origin, "commit", "-m", "b1")

		cloneDir := filepath.Join(t.TempDir(), "shallow")
		runGitCmd(t, filepath.Dir(cloneDir), "clone", "--depth=1", "--no-single-branch", "file://"+origin, cloneDir)
		runGitCmd(t, cloneDir, "checkout", "feat/sh")

		before := testutil.SnapshotDir(t, cloneDir)
		code, out, errOut := runCLI(t, bin, cloneDir, "cr", "--against", "origin/v4", "--read-only")
		testutil.AssertExitErrCode(t, code, out, errOut, 1, errcode.ErrShallowHistory)
		testutil.AssertRepoUnchanged(t, cloneDir, before)

		runGitCmd(t, cloneDir, "fetch", "--unshallow")
		code, _, errOut = runCLI(t, bin, cloneDir, "cr", "--against", "origin/v4", "--read-only")
		if code != 0 || errOut != "" {
			t.Fatalf("N-CR7 recovery failed: code=%d err=%s", code, errOut)
		}
	})

	// N-CR8: missing --against target ref or unresolved base under --check/--record + recovery.
	t.Run("N-CR8_target_not_found", func(t *testing.T) {
		t.Parallel()
		before := testutil.SnapshotDir(t, readOnlyRepo)
		code, out, errOut := runCLI(t, bin, readOnlyRepo, "cr", "--against", "nonexistent-ref", "--read-only")
		testutil.AssertExitErrCode(t, code, out, errOut, 1, errcode.ErrTargetNotFound)
		testutil.AssertRepoUnchanged(t, readOnlyRepo, before)

		code, out, errOut = runCLI(t, bin, readOnlyRepo, "cr", "--check", "--against", "nonexistent-ref")
		testutil.AssertExitErrCode(t, code, out, errOut, 1, errcode.ErrTargetNotFound)
		testutil.AssertRepoUnchanged(t, readOnlyRepo, before)

		code, _, errOut = runCLI(t, bin, readOnlyRepo, "cr", "--against", "v4", "--read-only")
		if code != 0 || errOut != "" {
			t.Fatalf("N-CR8 recovery failed: code=%d err=%s", code, errOut)
		}
		testutil.AssertRepoUnchanged(t, readOnlyRepo, before)
	})

	// N-CR9: --record missing file / dir / unknown expected_digest / malformed JSON + recovery.
	t.Run("N-CR9_record_invalid_input", func(t *testing.T) {
		t.Parallel()
		repo := setupCRRepo(t)
		badDir := t.TempDir()
		badFile := filepath.Join(badDir, "bad.json")
		writeRelFile(t, badDir, "bad.json", `{"expected_digest":"sha256:123","findings":[]}`)
		before := testutil.SnapshotDir(t, repo)

		for _, target := range []string{filepath.Join(badDir, "missing.json"), badDir, badFile} {
			code, out, errOut := runCLI(t, bin, repo, "cr", "--record", target, "--against", "v4")
			testutil.AssertExitErrCode(t, code, out, errOut, 2, errcode.ErrInvalidUsage)
			testutil.AssertRepoUnchanged(t, repo, before)
		}

		// Recovery with valid code_digest.
		code, out, _ := runCLI(t, bin, repo, "cr", "--against", "v4", "--read-only")
		if code != 0 {
			t.Fatal(code)
		}
		_, rep, _ := decodeCREnvelope(t, out)
		goodFile := filepath.Join(badDir, "good.json")
		writeRelFile(t, badDir, "good.json", `{"code_digest":"`+rep.CodeDigest+`","findings":[]}`)
		code, _, errOut := runCLI(t, bin, repo, "cr", "--record", goodFile, "--against", "v4")
		if code != 0 || errOut != "" {
			t.Fatalf("N-CR9 recovery failed: code=%d err=%s", code, errOut)
		}
	})

	// N-CR10: protected deploy worktree (--record/--check) & detached HEAD (--record) + recovery.
	t.Run("N-CR10_worktree_protected", func(t *testing.T) {
		t.Parallel()
		parent := t.TempDir()
		repo := filepath.Join(parent, "demo")
		if err := os.MkdirAll(repo, 0o755); err != nil {
			t.Fatal(err)
		}
		runGitCmd(t, repo, "init", "-b", "v4")
		runGitCmd(t, repo, "config", "user.name", "T")
		runGitCmd(t, repo, "config", "user.email", "t@e.invalid")
		runGitCmd(t, repo, "config", "commit.gpgsign", "false")
		runGitCmd(t, repo, "config", "--local", "gc.auto", "0")
		runGitCmd(t, repo, "config", "--local", "maintenance.auto", "false")
		if got := runGitCmd(t, repo, "config", "--local", "--get", "gc.auto"); got != "0" {
			t.Fatalf("local gc.auto = %q, want %q", got, "0")
		}
		if got := runGitCmd(t, repo, "config", "--local", "--get", "maintenance.auto"); got != "false" {
			t.Fatalf("local maintenance.auto = %q, want %q", got, "false")
		}
		writeRelFile(t, repo, ".mdf/config.yaml", "trunk: v4\n")
		writeRelFile(t, repo, "a.go", "package a\n")
		runGitCmd(t, repo, "add", ".")
		runGitCmd(t, repo, "commit", "-m", "init")

		deployDir := filepath.Join(parent, "demo-worktrees", "deploy")
		runGitCmd(t, repo, "worktree", "add", "--detach", deployDir, "HEAD")

		recFile := filepath.Join(t.TempDir(), "r.json")
		writeRelFile(t, filepath.Dir(recFile), filepath.Base(recFile), `{"findings":[]}`)
		beforeDeploy := testutil.SnapshotDir(t, deployDir)
		code, out, errOut := runCLI(t, bin, deployDir, "cr", "--record", recFile, "--against", "v4")
		testutil.AssertExitErrCode(t, code, out, errOut, 1, errcode.ErrWorktreeProtected)
		testutil.AssertRepoUnchanged(t, deployDir, beforeDeploy)

		code, out, errOut = runCLI(t, bin, deployDir, "cr", "--check", "--against", "v4")
		testutil.AssertExitErrCode(t, code, out, errOut, 1, errcode.ErrWorktreeProtected)
		testutil.AssertRepoUnchanged(t, deployDir, beforeDeploy)

		// Recovery in deploy tree: read-only pack succeeds!
		code, _, errOut = runCLI(t, bin, deployDir, "cr", "--against", "v4", "--read-only")
		if code != 0 || errOut != "" {
			t.Fatalf("N-CR10 deploy read-only recovery failed: code=%d err=%s", code, errOut)
		}
		testutil.AssertRepoUnchanged(t, deployDir, beforeDeploy)

		// Detached HEAD (non-deploy) rejects --record.
		runGitCmd(t, repo, "checkout", "--detach", "HEAD")
		beforeDet := testutil.SnapshotDir(t, repo)
		code, out, errOut = runCLI(t, bin, repo, "cr", "--record", recFile, "--against", "v4")
		testutil.AssertExitErrCode(t, code, out, errOut, 1, errcode.ErrWorktreeProtected)
		testutil.AssertRepoUnchanged(t, repo, beforeDet)
	})
}

func TestE2ECRReadOnlyOutputZeroSideEffects(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)
	repo := setupCRRepo(t)
	// Add dirty tracked edit, untracked file, symlink, and oversized >2 MiB binary file.
	writeRelFile(t, repo, "pkg/app/app.go", "package app\n\nfunc Run() int { return 3 }\n")
	writeRelFile(t, repo, "pkg/app/untracked.go", "package app\n\nfunc Extra() int { return 4 }\n")
	if err := os.Symlink("app.go", filepath.Join(repo, "pkg", "app", "link.go")); err != nil {
		t.Fatal(err)
	}
	binData := append([]byte{0x00, 0x01, 0x02}, bytes.Repeat([]byte{0xab}, review.MaxDiffFileBytes+256)...)
	if err := os.WriteFile(filepath.Join(repo, "pkg", "app", "big.bin"), binData, 0o644); err != nil {
		t.Fatal(err)
	}

	extDir := t.TempDir()
	outCR := filepath.Join(extDir, "packet-cr.json")
	outAlias := filepath.Join(extDir, "packet-alias.json")

	beforeRepo := testutil.SnapshotDir(t, repo)
	beforeGit := testutil.SnapshotDir(t, filepath.Join(repo, ".git"))

	c1, stdout1, stderr1 := runCLI(t, bin, repo, "cr", "--against", "v4", "--read-only", "--output", outCR)
	if c1 != 0 || stderr1 != "" {
		t.Fatalf("cr --read-only --output failed: code=%d stderr=%s", c1, stderr1)
	}
	c2, stdout2, stderr2 := runCLI(t, bin, repo, "code-review", "--against", "v4", "--read-only", "--output", outAlias)
	if c2 != 0 || stderr2 != "" {
		t.Fatalf("code-review --read-only --output failed: code=%d stderr=%s", c2, stderr2)
	}

	testutil.AssertRepoUnchanged(t, repo, beforeRepo)
	testutil.AssertRepoUnchanged(t, filepath.Join(repo, ".git"), beforeGit)

	b1, err := os.ReadFile(outCR)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := os.ReadFile(outAlias)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b1, b2) {
		t.Fatalf("cr and code-review packets differ")
	}

	var sumEnv struct {
		OK   bool                 `json:"ok"`
		Data review.OutputSummary `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout1), &sumEnv); err != nil {
		t.Fatalf("unmarshal stdout summary: %v", err)
	}
	_, pktRep, _ := decodeCREnvelope(t, string(b1))
	if !sumEnv.OK || sumEnv.Data.CodeDigest != pktRep.CodeDigest || sumEnv.Data.RecordSkeleton == nil || sumEnv.Data.PacketSHA256 == "" {
		t.Fatalf("stdout summary mismatch: summary=%+v packetDigest=%s", sumEnv.Data, pktRep.CodeDigest)
	}
	if stdout2 == "" {
		t.Fatal("empty alias stdout")
	}
}

func TestE2ECRSameP2ThreeStateDriftAndWorktreeTargetPrefetch(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)
	repo := setupCRRepo(t)

	// Verify pure-Go prefetchDeliveryTargetRef picks up "worktree".target_ref and ignores corrupted JSON.
	st, err := store.Open(filepath.Join(repo, ".git"), "feat-cr-e2e")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateSection("worktree", func(_ json.RawMessage, _ bool) (json.RawMessage, error) {
		return json.RawMessage(`{"target_ref":"v4"}`), nil
	}); err != nil {
		t.Fatal(err)
	}

	// Pack without --against (uses prefetched target_ref=v4).
	c, out, errOut := runCLI(t, bin, repo, "cr")
	if c != 0 || errOut != "" {
		t.Fatalf("cr pack failed: code=%d err=%s", c, errOut)
	}
	_, rep, _ := decodeCREnvelope(t, out)

	// 1) Same P2: open, must_fix=false -> PASS.
	recPath := filepath.Join(t.TempDir(), "rec.json")
	writeJSON := func(v any) {
		raw, _ := json.Marshal(v)
		if err := os.WriteFile(recPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f := review.Finding{ID: "F-P2", Status: review.FindingOpen, Severity: review.SeverityP2, MustFix: false, Path: "pkg/app/app.go", Line: 3, Summary: "style"}
	writeJSON(review.RecordInput{CodeDigest: rep.CodeDigest, Findings: []review.Finding{f}})
	if c, _, e := runCLI(t, bin, repo, "cr", "--record", recPath); c != 0 {
		t.Fatalf("State 1 record failed: %d %s", c, e)
	}
	if c, _, e := runCLI(t, bin, repo, "cr", "--check"); c != 0 {
		t.Fatalf("State 1 check failed: %d %s", c, e)
	}

	// 2) Same P2: open, must_fix=true -> ERR_REVIEW_BLOCKED (exit 1 + JSON envelope on stdout).
	f.MustFix = true
	writeJSON(review.RecordInput{CodeDigest: rep.CodeDigest, Findings: []review.Finding{f}})
	c, out, errOut = runCLI(t, bin, repo, "cr", "--record", recPath)
	if c != 1 || !strings.Contains(errOut, "ERR_REVIEW_BLOCKED") {
		t.Fatalf("State 2 expected exit 1 ERR_REVIEW_BLOCKED: code=%d err=%s", c, errOut)
	}
	ok, r2, _ := decodeCREnvelope(t, out)
	if ok || r2.BlockingOpenCount != 1 {
		t.Fatalf("State 2 envelope unexpected: ok=%v rep=%+v", ok, r2)
	}

	// 3) Drift (W changes) -> Record with old digest returns ERR_REVIEW_BLOCKED with new digest & delta!
	writeRelFile(t, repo, "pkg/app/app.go", "package app\n\nfunc Run() int { return 42 }\n")
	c, out, errOut = runCLI(t, bin, repo, "cr", "--record", recPath)
	if c != 1 || !strings.Contains(errOut, "ERR_REVIEW_BLOCKED") {
		t.Fatalf("drift record expected exit 1 ERR_REVIEW_BLOCKED: code=%d err=%s", c, errOut)
	}
	ok, rDrift, _ := decodeCREnvelope(t, out)
	if ok || rDrift.Recorded || rDrift.NextAction != "review_unreviewed_delta" || rDrift.CodeDigest == rep.CodeDigest {
		t.Fatalf("drift envelope unexpected: ok=%v rep=%+v", ok, rDrift)
	}

	// 4) Resolve same P2 with new digest via --record - (in-process stdin test) -> exit 0!
	f.Status = review.FindingResolved
	fDef := review.Finding{ID: "F-DEF", Status: review.FindingDeferred, Severity: review.SeverityP3, Path: "pkg/app/app.go", Summary: "later"}
	payload, _ := json.Marshal(review.RecordInput{CodeDigest: rDrift.CodeDigest, Findings: []review.Finding{f, fDef}})
	var stdoutBuf, stderrBuf bytes.Buffer
	ctx := &Context{Stdout: &stdoutBuf, Stderr: &stderrBuf, WorkDir: repo, Registry: defaultRegistry}
	if err := runCRWithStdin(ctx, []string{"--record", "-"}, bytes.NewReader(payload)); err != nil {
		t.Fatalf("--record - recovery failed: %v", err)
	}
	ok, rDone, _ := decodeCREnvelope(t, stdoutBuf.String())
	if !ok || !rDone.PassGate || !strings.Contains(rDone.DeferredDisprovedSummary, "F-DEF") {
		t.Fatalf("--record - final envelope unexpected: ok=%v rep=%+v", ok, rDone)
	}
}

func TestRunCRInProcessPaths(t *testing.T) {
	t.Parallel()
	repo := setupCRRepo(t)
	extDir := t.TempDir()

	// Exercise registered cr and code-review handlers, --output, --check, --record file,
	// error paths, prefetchDeliveryTargetRef fallbacks, and broken stdout in-process.
	runInProc := func(dir string, args ...string) (string, error) {
		var out, errBuf bytes.Buffer
		ctx := &Context{Stdout: &out, Stderr: &errBuf, WorkDir: dir, Registry: defaultRegistry}
		err := runCR(ctx, args)
		return out.String(), err
	}

	// Default pack + --candidate worktree + --output.
	pktPath := filepath.Join(extDir, "inproc.json")
	out, err := runInProc(repo, "--against", "v4", "--read-only", "--candidate", "worktree", "--output", pktPath)
	if err != nil || !strings.Contains(out, pktPath) {
		t.Fatalf("in-process pack --output failed: out=%s err=%v", out, err)
	}

	// Default pack without --output.
	outPack, err := runInProc(repo, "--against", "v4", "--read-only")
	if err != nil {
		t.Fatalf("in-process pack failed: %v", err)
	}
	_, rep, _ := decodeCREnvelope(t, outPack)

	// --check before record -> ERR_REVIEW_BLOCKED with JSON on stdout.
	outChk, err := runInProc(repo, "--check", "--against", "v4")
	testutil.AssertErrCode(t, err, review.ErrReviewBlocked)
	if !strings.Contains(outChk, `"ok": false`) {
		t.Errorf("in-process --check missing blocked envelope: %s", outChk)
	}

	// --record from file -> success, then --check passes.
	recFile := filepath.Join(extDir, "rec.json")
	if err := os.WriteFile(recFile, []byte(`{"code_digest":"`+rep.CodeDigest+`","findings":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runInProc(repo, "--record", recFile, "--against", "v4"); err != nil {
		t.Fatalf("in-process --record file failed: %v", err)
	}
	if _, err := runInProc(repo, "--check", "--against", "v4"); err != nil {
		t.Fatalf("in-process --check after record failed: %v", err)
	}

	// Invalid arg, non-git dir, bad --output, bad --record file/dir, missing ref.
	if _, err := runInProc(repo, "--bogus"); err == nil {
		t.Error("expected error for --bogus")
	}
	if _, err := runInProc(t.TempDir()); err == nil {
		t.Error("expected ERR_NOT_GIT_REPO")
	}
	if _, err := runInProc(repo, "--read-only", "--output", filepath.Join(repo, "x.json")); err == nil {
		t.Error("expected ERR_INVALID_USAGE for in-repo --output")
	}
	if _, err := runInProc(repo, "--record", filepath.Join(extDir, "missing.json")); err == nil {
		t.Error("expected ERR_INVALID_USAGE for missing --record file")
	}
	if _, err := runInProc(repo, "--record", extDir); err == nil {
		t.Error("expected ERR_INVALID_USAGE for directory --record")
	}
	if _, err := runInProc(repo, "--against", "no-such-ref", "--read-only"); err == nil {
		t.Error("expected ERR_TARGET_NOT_FOUND")
	}

	// Broken stdout writer returns ERR_INTERNAL on normal, --output, and ERR_REVIEW_BLOCKED paths.
	bw := brokenWriter{err: os.ErrClosed}
	if err := runCR(&Context{Stdout: bw, Stderr: &bytes.Buffer{}, WorkDir: repo}, []string{"--against", "v4", "--read-only"}); err == nil {
		t.Error("expected broken stdout error on pack")
	} else {
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
	}
	if err := runCR(&Context{Stdout: bw, Stderr: &bytes.Buffer{}, WorkDir: repo}, []string{"--against", "v4", "--read-only", "--output", filepath.Join(extDir, "bw.json")}); err == nil {
		t.Error("expected broken stdout error on --output")
	}
	// Broken stdout on blocked check path (change file so digest mismatches).
	writeRelFile(t, repo, "pkg/app/app.go", "package app\n\nfunc Run() int { return 99 }\n")
	if err := runCR(&Context{Stdout: bw, Stderr: &bytes.Buffer{}, WorkDir: repo}, []string{"--check", "--against", "v4"}); err == nil {
		t.Error("expected broken stdout error on blocked check")
	}

	// Exercise registered "cr" and "code-review" Run closures via defaultRegistry.
	for _, name := range []string{"cr", "code-review"} {
		cmd, ok := defaultRegistry.Lookup(name)
		if !ok {
			t.Fatalf("command %q not registered", name)
		}
		var outBuf, errBuf bytes.Buffer
		if err := cmd.Run(&Context{Stdout: &outBuf, Stderr: &errBuf, WorkDir: repo, Registry: defaultRegistry}, []string{"--against", "v4", "--read-only"}); err != nil {
			t.Fatalf("registered %q Run failed: %v", name, err)
		}
	}

	// Corrupted delivery JSON in prefetchDeliveryTargetRef falls back cleanly to empty.
	_, storePath, _ := store.StatSlug(filepath.Join(repo, ".git"), "feat-cr-e2e")
	if err := os.WriteFile(storePath, []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runInProc(repo, "--read-only"); err != nil {
		t.Fatalf("corrupted store prefetch fallback failed: %v", err)
	}
}

func TestE2ECRPartialWithdrawalPackGateAndRecovery(t *testing.T) {
	t.Parallel()
	bin := getSharedVerifyBin(t)
	repo := testutil.InitTempGitRepo(t)
	runGitCmd(t, repo, "branch", "-M", "v4")
	writeRelFile(t, repo, ".mdf/config.yaml", "trunk: v4\nmerge_mode: local\nsource_roots: [pkg]\nfact_roots: [docs/system]\nmodules:\n  a:\n    path: pkg/a\n  b:\n    path: pkg/b\n")
	writeRelFile(t, repo, "pkg/a/f.go", "package a\n")
	writeRelFile(t, repo, "pkg/b/f.go", "package b\n")
	runGitCmd(t, repo, "add", ".")
	runGitCmd(t, repo, "commit", "-m", "chore: base")

	runGitCmd(t, repo, "checkout", "-b", "feat/e2e-withdraw")
	writeRelFile(t, repo, "pkg/a/f.go", "package a\nvar A=1\n")
	writeRelFile(t, repo, "pkg/b/f.go", "package b\nvar B=1\n")
	runGitCmd(t, repo, "add", ".")
	runGitCmd(t, repo, "commit", "-m", "feat: A and B")

	// Review and record A+B (D1).
	c, out1, errOut := runCLI(t, bin, repo, "cr")
	if c != 0 || errOut != "" {
		t.Fatalf("round 1 cr failed: code=%d err=%s", c, errOut)
	}
	_, rep1, _ := decodeCREnvelope(t, out1)
	recFile := filepath.Join(t.TempDir(), "rec.json")
	writeRec := func(digest string) {
		raw, _ := json.Marshal(review.RecordInput{CodeDigest: digest, Findings: []review.Finding{}})
		if err := os.WriteFile(recFile, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeRec(rep1.CodeDigest)
	if c, _, e := runCLI(t, bin, repo, "cr", "--record", recFile); c != 0 {
		t.Fatalf("round 1 record failed: %d %s", c, e)
	}

	// Withdraw A only; B remains changed relative to base v4.
	writeRelFile(t, repo, "pkg/a/f.go", "package a\n")
	runGitCmd(t, repo, "add", "pkg/a/f.go")
	runGitCmd(t, repo, "commit", "-m", "revert: withdraw A")

	c, out2, errOut := runCLI(t, bin, repo, "cr")
	if c != 0 || errOut != "" {
		t.Fatalf("post-withdraw cr failed: code=%d err=%s", c, errOut)
	}
	_, rep2, _ := decodeCREnvelope(t, out2)
	var envHint struct {
		DispatchHint struct {
			Scope []string `json:"scope"`
		} `json:"dispatch_hint"`
	}
	if err := json.Unmarshal([]byte(out2), &envHint); err != nil {
		t.Fatalf("decode dispatch_hint failed: %v", err)
	}
	if rep2.Action != "review_required" || rep2.PassGate || rep2.CodeDigest == rep1.CodeDigest {
		t.Fatalf("unexpected post-withdraw report: %+v", rep2)
	}
	if rep2.ChangedCount != 1 || rep2.Changed[0].Path != "pkg/b/f.go" || rep2.DiffBytes <= 0 || !strings.Contains(rep2.Changed[0].Diff, "+var B=1") {
		t.Fatalf("expected non-empty current net diff for pkg/b/f.go: %+v", rep2.Changed)
	}
	if len(rep2.Groups) != 1 || len(rep2.Groups[0].Paths) != 1 || rep2.Groups[0].Paths[0] != "pkg/b/f.go" {
		t.Fatalf("unexpected post-withdraw groups: %+v", rep2.Groups)
	}
	if len(envHint.DispatchHint.Scope) != 1 || envHint.DispatchHint.Scope[0] != "pkg/b/f.go" {
		t.Fatalf("unexpected post-withdraw dispatch scope: %+v", envHint.DispatchHint.Scope)
	}

	// #103 paired negatives: cr --check and stale --record D1 fail with ERR_REVIEW_BLOCKED and zero repo/.git side effects.
	snap := testutil.SnapshotDir(t, repo)
	c, _, errChk := runCLI(t, bin, repo, "cr", "--check")
	if c != 1 || !strings.Contains(errChk, string(review.ErrReviewBlocked)) {
		t.Fatalf("expected ERR_REVIEW_BLOCKED from cr --check: code=%d err=%s", c, errChk)
	}
	c, outStale, errStale := runCLI(t, bin, repo, "cr", "--record", recFile)
	if c != 1 || !strings.Contains(errStale, string(review.ErrReviewBlocked)) {
		t.Fatalf("expected ERR_REVIEW_BLOCKED from stale --record: code=%d err=%s", c, errStale)
	}
	_, repStale, _ := decodeCREnvelope(t, outStale)
	if repStale.ChangedCount != 1 || repStale.Changed[0].Path != "pkg/b/f.go" || repStale.DiffBytes <= 0 {
		t.Fatalf("stale --record drift pack missing real net diff: %+v", repStale)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)

	// In-place recovery with D2 succeeds and unblocks cr --check.
	writeRec(rep2.CodeDigest)
	if c, _, e := runCLI(t, bin, repo, "cr", "--record", recFile); c != 0 {
		t.Fatalf("recovery --record D2 failed: %d %s", c, e)
	}
	if c, _, e := runCLI(t, bin, repo, "cr", "--check"); c != 0 {
		t.Fatalf("post-recovery cr --check failed: %d %s", c, e)
	}

	// Withdrawing remaining B restores full empty scope pass.
	writeRelFile(t, repo, "pkg/b/f.go", "package b\n")
	c, outEmpty, errOut := runCLI(t, bin, repo, "cr")
	if c != 0 || errOut != "" {
		t.Fatalf("full withdraw cr failed: code=%d err=%s", c, errOut)
	}
	_, repEmpty, _ := decodeCREnvelope(t, outEmpty)
	if !repEmpty.EmptyScope || !repEmpty.PassGate || repEmpty.Action != "noop_empty_scope" {
		t.Fatalf("full withdraw expected noop_empty_scope: %+v", repEmpty)
	}
}
