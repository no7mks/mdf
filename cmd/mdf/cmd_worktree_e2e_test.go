package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

func initWorktreeE2ERepo(t *testing.T, wsRoot, name string) string {
	t.Helper()
	repo := filepath.Join(wsRoot, name)
	if err := os.MkdirAll(filepath.Join(repo, ".mdf"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGitE2E(t, repo, "init", "-b", "v4")
	runGitE2E(t, repo, "config", "user.name", "MDF E2E")
	runGitE2E(t, repo, "config", "user.email", "mdf-e2e@example.invalid")
	runGitE2E(t, repo, "config", "commit.gpgsign", "false")
	runGitE2E(t, repo, "config", "tag.gpgsign", "false")
	runGitE2E(t, repo, "config", "--local", "gc.auto", "0")
	runGitE2E(t, repo, "config", "--local", "maintenance.auto", "false")

	cfg := "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nmodules:\n  core:\n    path: pkg/core\n    test_cmd: \"go test ./pkg/core\"\n    lint_cmd: \"go vet ./pkg/core\"\n"
	if err := os.WriteFile(filepath.Join(repo, ".mdf", "config.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".env\n.env.*\n*.key\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "pkg", "core"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pkg", "core", "core.go"), []byte("package core\n\nfunc V() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitE2E(t, repo, "add", ".")
	runGitE2E(t, repo, "commit", "-m", "chore: seed")
	return repo
}

func TestGitWorktreeCLIFlowsE2E(t *testing.T) {
	t.Parallel()
	// Single static binary build reused across all subtests to stay well within smoke budget.
	bin := buildStaticBinary(t)

	// N-2B-01 & N-2B-02: Invalid args & non-git dir paired negatives.
	t.Run("N-2B-01 and N-2B-02 invalid args and non-git dir recover", func(t *testing.T) {
		t.Parallel()
		nonGit := t.TempDir()
		before := testutil.SnapshotDir(t, nonGit)
		for _, args := range [][]string{
			{"start", "feat/x"},
			{"to", "deploy"},
			{"squash"},
			{"design"},
			{"implement"},
			{"clarify", "--against", "v4", "topic"},
		} {
			code, stdout, stderr := runCLI(t, bin, nonGit, args...)
			testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrNotGitRepo)
			testutil.AssertRepoUnchanged(t, nonGit, before)
		}
		// Standalone clarify without --against succeeds read-only outside Git.
		soloCode, soloOut, soloErr := runCLI(t, bin, nonGit, "clarify", "topic")
		if soloCode != 0 || soloErr != "" || !strings.Contains(soloOut, `"standalone": true`) || !strings.Contains(soloOut, `"read_only": true`) {
			t.Fatalf("standalone clarify E2E failed: code=%d stderr=%q stdout=%q", soloCode, soloErr, soloOut)
		}
		testutil.AssertRepoUnchanged(t, nonGit, before)

		// Recovery: init + commit -> design succeeds.
		runGitE2E(t, nonGit, "init", "-b", "v4")
		runGitE2E(t, nonGit, "config", "user.name", "MDF")
		runGitE2E(t, nonGit, "config", "user.email", "mdf@example.invalid")
		runGitE2E(t, nonGit, "config", "--local", "gc.auto", "0")
		runGitE2E(t, nonGit, "config", "--local", "maintenance.auto", "false")
		assertLocalAutoMaintenanceDisabled(t, nonGit)
		if err := os.WriteFile(filepath.Join(nonGit, "README.md"), []byte("hi\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitE2E(t, nonGit, "add", ".")
		runGitE2E(t, nonGit, "commit", "-m", "init")

		before2 := testutil.SnapshotDir(t, nonGit)
		// Invalid usage (exit 2) and path escape (ERR_CONFIG_INVALID, exit 1).
		for _, bad := range [][]string{
			{"start"},
			{"start", "feat/a", "--from", "-inject"},
			{"to"},
			{"squash", "-m", "   "},
			{"design", "--final", "  "},
			{"implement", "--model", ""},
			{"clarify"},
		} {
			code, stdout, stderr := runCLI(t, bin, nonGit, bad...)
			testutil.AssertExitErrCode(t, code, stdout, stderr, 2, errcode.ErrInvalidUsage)
			testutil.AssertRepoUnchanged(t, nonGit, before2)
		}
		code, stdout, stderr := runCLI(t, bin, nonGit, "design", "../escape")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrConfigInvalid)
		testutil.AssertRepoUnchanged(t, nonGit, before2)

		// Recovery with valid args.
		okCode, okOut, okErr := runCLI(t, bin, nonGit, "design")
		if okCode != 0 || okErr != "" || !strings.Contains(okOut, `"dispatch_hint"`) {
			t.Fatalf("recovery mdf design failed: code=%d stderr=%q stdout=%q", okCode, okErr, okOut)
		}
	})

	// Full start -> status -> to deploy (no drift) -> squash (tree-identical, 0 rebase/push) + N-2B-03/04/05/11/12/13.
	t.Run("start, to deploy, squash, and paired negatives E2E", func(t *testing.T) {
		t.Parallel()
		wsRoot := t.TempDir()
		repo := initWorktreeE2ERepo(t, wsRoot, "demo")

		// N-2B-03: protected branch name & reserved deploy name rejected.
		before := testutil.SnapshotDir(t, wsRoot)
		for _, bad := range []string{"v4", "support/1.2", "deploy"} {
			code, stdout, stderr := runCLI(t, bin, repo, "start", bad)
			testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrWorktreeProtected)
			testutil.AssertRepoUnchanged(t, wsRoot, before)
		}

		// N-2B-04: nonexistent --from rejected.
		code, stdout, stderr := runCLI(t, bin, repo, "start", "feat/login", "--from", "no-such-ref")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrTargetNotFound)
		testutil.AssertRepoUnchanged(t, wsRoot, before)

		// Paired recovery: valid start.
		code, stdout, stderr = runCLI(t, bin, repo, "start", "feat/login", "--from", "v4", "--issue", "#115")
		if code != 0 || stderr != "" {
			t.Fatalf("mdf start failed: code=%d stderr=%q", code, stderr)
		}
		var startEnv struct {
			OK   bool `json:"ok"`
			Data struct {
				Slug         string `json:"slug"`
				WorktreePath string `json:"worktree_path"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(stdout), &startEnv); err != nil || !startEnv.OK {
			t.Fatalf("parse start output: %v\n%s", err, stdout)
		}
		wtPath := startEnv.Data.WorktreePath

		// Verify mdf status inside new worktree recognizes delivery_state.exists == true!
		code, stOut, stderr := runCLI(t, bin, wtPath, "status")
		if code != 0 || stderr != "" || !strings.Contains(stOut, `"exists": true`) {
			t.Fatalf("mdf status in started worktree failed: code=%d stderr=%q stdout=%s", code, stderr, stOut)
		}

		// N-2B-05: Duplicate branch & slug collision rejected with zero writes.
		beforeDup := testutil.SnapshotDir(t, wsRoot)
		for _, dup := range []string{"feat/login", "feat-login"} {
			code, stdout, stderr = runCLI(t, bin, repo, "start", dup)
			testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrWorktreeConflict)
			testutil.AssertRepoUnchanged(t, wsRoot, beforeDup)
		}

		// to deploy + no drift after trunk advances.
		code, depOut1, stderr := runCLI(t, bin, repo, "to", "deploy")
		if code != 0 || stderr != "" {
			t.Fatalf("mdf to deploy failed: code=%d stderr=%q", code, stderr)
		}
		var depEnv1 struct {
			Data struct {
				WorktreePath string `json:"worktree_path"`
				HeadOID      string `json:"head_oid"`
				Detached     bool   `json:"detached"`
				Created      bool   `json:"created"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(depOut1), &depEnv1); err != nil || !depEnv1.Data.Created || !depEnv1.Data.Detached {
			t.Fatalf("unexpected deploy env1: %s err=%v", depOut1, err)
		}
		if err := os.WriteFile(filepath.Join(depEnv1.Data.WorktreePath, ".env.prod"), []byte("TOKEN=abc\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Advance trunk in main repo.
		if err := os.WriteFile(filepath.Join(repo, "pkg", "core", "core.go"), []byte("package core\n\nfunc V() int { return 2 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitE2E(t, repo, "commit", "-am", "feat: advance v4")

		// Re-enter to deploy: zero drift, zero writes.
		beforeDepRe := testutil.SnapshotDir(t, wsRoot)
		code, depOut2, stderr := runCLI(t, bin, repo, "to", "deploy")
		if code != 0 || stderr != "" {
			t.Fatalf("reenter mdf to deploy failed: code=%d stderr=%q", code, stderr)
		}
		testutil.AssertRepoUnchanged(t, wsRoot, beforeDepRe)
		if !strings.Contains(depOut2, depEnv1.Data.HeadOID) || !strings.Contains(depOut2, `"created": false`) {
			t.Fatalf("deploy drifted: %s", depOut2)
		}

		// N-2B-11: squash on trunk (permanent) & implement on deploy rejected with ERR_WORKTREE_PROTECTED.
		beforeProt := testutil.SnapshotDir(t, wsRoot)
		code, stdout, stderr = runCLI(t, bin, repo, "squash")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrWorktreeProtected)
		code, stdout, stderr = runCLI(t, bin, depEnv1.Data.WorktreePath, "squash")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrWorktreeProtected)
		code, stdout, stderr = runCLI(t, bin, depEnv1.Data.WorktreePath, "implement")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrWorktreeProtected)
		testutil.AssertRepoUnchanged(t, wsRoot, beforeProt)

		// Add 2 commits on feat/login.
		for _, val := range []string{"10", "20"} {
			if err := os.WriteFile(filepath.Join(wtPath, "feat.txt"), []byte(val+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGitE2E(t, wtPath, "add", "feat.txt")
			runGitE2E(t, wtPath, "commit", "-m", "feat: step "+val)
		}

		// N-2B-12: dirty untracked blocks squash -> remove -> squash succeeds.
		dirtyFile := filepath.Join(wtPath, "dirty.txt")
		if err := os.WriteFile(dirtyFile, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		beforeDirty := testutil.SnapshotDir(t, wsRoot)
		code, stdout, stderr = runCLI(t, bin, wtPath, "squash")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrWorktreeUnclean)
		testutil.AssertRepoUnchanged(t, wsRoot, beforeDirty)
		_ = os.Remove(dirtyFile)

		// N-2B-12 conflict: trigger conflict -> ERR_MERGE_CONFLICT -> abort -> continue.
		if err := os.WriteFile(filepath.Join(wtPath, "pkg", "core", "core.go"), []byte("package core\n\nfunc V() int { return 99 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitE2E(t, wtPath, "commit", "-am", "feat: ours core")
		mergeCmd := exec.Command("git", "merge", "v4")
		mergeCmd.Dir = wtPath
		_ = mergeCmd.Run()
		beforeConf := testutil.SnapshotDir(t, wsRoot)
		code, stdout, stderr = runCLI(t, bin, wtPath, "squash")
		testutil.AssertExitErrCode(t, code, stdout, stderr, 1, errcode.ErrMergeConflict)
		testutil.AssertRepoUnchanged(t, wsRoot, beforeConf)
		runGitE2E(t, wtPath, "merge", "--abort")

		// Real squash via CLI under PATH GitCallCounter: zero rebase, zero push!
		counter := testutil.NewGitCallCounter(t)
		code, sqOut, stderr := runCLIWithEnv(t, bin, wtPath, []string{"PATH=" + counter.EnvPath()}, "squash", "-m", "feat(login): combine commits")
		if code != 0 || stderr != "" {
			t.Fatalf("mdf squash failed: code=%d stderr=%q", code, stderr)
		}
		for _, c := range counter.ReadAndReset() {
			for _, f := range strings.Fields(c) {
				if f == "rebase" || f == "push" {
					t.Fatalf("forbidden git command %q invoked in CLI squash: %s", f, c)
				}
			}
		}
		if !strings.Contains(sqOut, `"squashed_count": 3`) || !strings.Contains(sqOut, `"noop": false`) {
			t.Fatalf("unexpected squash output: %s", sqOut)
		}
	})

	t.Run("squash CLI surfaces upstream warning in envelope", func(t *testing.T) {
		t.Parallel()
		wsRoot := t.TempDir()
		repo := initWorktreeE2ERepo(t, wsRoot, "sqwarn")
		runGitE2E(t, repo, "remote", "add", "origin", "file://"+filepath.Join(wsRoot, "nonexistent.git"))
		code, stOut, stderr := runCLI(t, bin, repo, "start", "feat/off")
		if code != 0 || stderr != "" {
			t.Fatalf("start failed: %d %s", code, stderr)
		}
		var stEnv struct {
			Data struct {
				WorktreePath string `json:"worktree_path"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(stOut), &stEnv); err != nil {
			t.Fatal(err)
		}
		wtPath := stEnv.Data.WorktreePath
		for _, v := range []string{"1", "2"} {
			if err := os.WriteFile(filepath.Join(wtPath, "a.txt"), []byte(v+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGitE2E(t, wtPath, "add", "a.txt")
			runGitE2E(t, wtPath, "commit", "-m", "feat: "+v)
		}
		code, out, stderr := runCLI(t, bin, wtPath, "squash", "--dry-run")
		if code != 0 || stderr != "" {
			t.Fatalf("squash --dry-run failed: code=%d stderr=%q", code, stderr)
		}
		var sqEnv struct {
			OK       bool     `json:"ok"`
			Warnings []string `json:"warnings"`
			Data     struct {
				Upstream struct {
					Status   string `json:"status"`
					Verified bool   `json:"verified"`
				} `json:"upstream"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(out), &sqEnv); err != nil {
			t.Fatalf("unmarshal squash output: %v\n%s", err, out)
		}
		if !sqEnv.OK || sqEnv.Data.Upstream.Status != "unavailable" || sqEnv.Data.Upstream.Verified || len(sqEnv.Warnings) == 0 {
			t.Fatalf("expected unavailable upstream warning in envelope, got: %s", out)
		}
	})
}

func TestGitHintsReadOnlyAndZeroExecE2E(t *testing.T) {
	t.Parallel()
	bin := buildStaticBinary(t)
	wsRoot := t.TempDir()
	repo := initWorktreeE2ERepo(t, wsRoot, "hints")
	runGitE2E(t, repo, "checkout", "-b", "feat/hints")
	if err := os.WriteFile(filepath.Join(repo, "pkg", "core", "core.go"), []byte("package core\n\nfunc V() int { return 7 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	userDir := t.TempDir()
	userCfg := `stages:
  design_review:
    - harness: codex
      model: gpt-5-review
      effort: high
  implement:
    - harness: claude
      model: opus-impl
      effort: high
  clarify:
    - harness: gemini
      model: pro-clarify
`
	if err := os.WriteFile(filepath.Join(userDir, "config.yaml"), []byte(userCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	// Build minimal PATH containing ONLY git (via symlink) to prove zero external agent CLI execution!
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	gitOnlyDir := t.TempDir()
	if err := os.Symlink(realGit, filepath.Join(gitOnlyDir, "git")); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"MDF_CONFIG_HOME=" + userDir,
		"XDG_CONFIG_HOME=" + userDir,
		"PATH=" + gitOnlyDir,
	}

	cases := []struct {
		name     string
		args     []string
		wantRole string
		wantRO   bool
		wantMod  string
	}{
		{name: "design default", args: []string{"design"}, wantRole: "design", wantRO: false, wantMod: "opus-impl"},
		{name: "design review", args: []string{"design", "--review"}, wantRole: "design_review", wantRO: true, wantMod: "gpt-5-review"},
		{name: "design final", args: []string{"design", "--final", "#115"}, wantRole: "design_final_map", wantRO: true, wantMod: "gpt-5-review"},
		{name: "design review final", args: []string{"design", "--review", "--final", "#115"}, wantRole: "design_review", wantRO: true, wantMod: "gpt-5-review"},
		{name: "implement", args: []string{"implement"}, wantRole: "implement", wantRO: false, wantMod: "opus-impl"},
		{name: "implement model override", args: []string{"implement", "--model", "gemini-4-neon"}, wantRole: "implement", wantRO: false, wantMod: "gemini-4-neon"},
		{name: "clarify", args: []string{"clarify", "压测", "边界"}, wantRole: "clarify", wantRO: true, wantMod: "pro-clarify"},
	}

	before := testutil.SnapshotDir(t, wsRoot)
	beforeCfg := testutil.SnapshotDir(t, userDir)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runCLIWithEnv(t, bin, repo, env, tc.args...)
			if code != 0 || stderr != "" {
				t.Fatalf("mdf %v failed: code=%d stderr=%q", tc.args, code, stderr)
			}
			var parsed struct {
				OK           bool `json:"ok"`
				DispatchHint *struct {
					Role           string `json:"role"`
					ReadOnly       bool   `json:"read_only"`
					DisclosureRule string `json:"disclosure_rule"`
					Agents         []struct {
						Harness string `json:"harness"`
						Model   string `json:"model"`
					} `json:"agents"`
				} `json:"dispatch_hint"`
			}
			if err := json.Unmarshal([]byte(stdout), &parsed); err != nil {
				t.Fatalf("unmarshal %v: %v\n%s", tc.args, err, stdout)
			}
			if !parsed.OK || parsed.DispatchHint == nil {
				t.Fatalf("expected ok + non-nil dispatch_hint: %s", stdout)
			}
			if parsed.DispatchHint.Role != tc.wantRole || parsed.DispatchHint.ReadOnly != tc.wantRO {
				t.Fatalf("hint mismatch: got role=%q ro=%v, want role=%q ro=%v", parsed.DispatchHint.Role, parsed.DispatchHint.ReadOnly, tc.wantRole, tc.wantRO)
			}
			if len(parsed.DispatchHint.Agents) == 0 || parsed.DispatchHint.Agents[0].Model != tc.wantMod {
				t.Fatalf("agent model mismatch: got %+v, want %q", parsed.DispatchHint.Agents, tc.wantMod)
			}
			if parsed.DispatchHint.DisclosureRule == "" {
				t.Errorf("expected non-empty disclosure_rule for %v", tc.args)
			}
		})
	}
	// Entire workspace (.git/** + deliveries) AND user config must be 100% untouched!
	testutil.AssertRepoUnchanged(t, wsRoot, before)
	testutil.AssertRepoUnchanged(t, userDir, beforeCfg)
}

type recordingSnapshotTB struct {
	errors []string
}

func (r *recordingSnapshotTB) Helper() {}
func (r *recordingSnapshotTB) Fatalf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}
func (r *recordingSnapshotTB) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func assertLocalAutoMaintenanceDisabled(t *testing.T, repo string) {
	t.Helper()
	for _, tc := range []struct {
		key  string
		want string
	}{
		{key: "gc.auto", want: "0"},
		{key: "maintenance.auto", want: "false"},
	} {
		cmd := exec.Command("git", "config", "--local", "--get", tc.key)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git config --local --get %s failed: %v\n%s", tc.key, err, out)
		}
		if got := strings.TrimSpace(string(out)); got != tc.want {
			t.Fatalf("local %s = %q, want %q", tc.key, got, tc.want)
		}
	}
}

func TestInitWorktreeE2ERepoDisablesLocalAutoMaintenanceAndDetectsLock(t *testing.T) {
	t.Parallel()
	wsRoot := t.TempDir()
	repo := initWorktreeE2ERepo(t, wsRoot, "demo")
	assertLocalAutoMaintenanceDisabled(t, repo)

	// Confirm SnapshotDir / AssertRepoUnchanged still detects real maintenance.lock mutations.
	lockPath := filepath.Join(repo, ".git", "objects", "maintenance.lock")
	beforeAdd := testutil.SnapshotDir(t, wsRoot)
	if err := os.WriteFile(lockPath, []byte("lock"), 0o644); err != nil {
		t.Fatal(err)
	}
	recAdd := &recordingSnapshotTB{}
	testutil.AssertRepoUnchanged(recAdd, wsRoot, beforeAdd)
	if len(recAdd.errors) == 0 || !strings.Contains(recAdd.errors[0], `added "demo/.git/objects/maintenance.lock"`) {
		t.Fatalf("expected added maintenance.lock detection, got %v", recAdd.errors)
	}

	beforeRemove := testutil.SnapshotDir(t, wsRoot)
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	recRemove := &recordingSnapshotTB{}
	testutil.AssertRepoUnchanged(recRemove, wsRoot, beforeRemove)
	if len(recRemove.errors) == 0 || !strings.Contains(recRemove.errors[0], `removed "demo/.git/objects/maintenance.lock"`) {
		t.Fatalf("expected removed maintenance.lock detection, got %v", recRemove.errors)
	}
}
