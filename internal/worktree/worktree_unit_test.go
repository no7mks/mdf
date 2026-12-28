package worktree

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/testutil"
)

type fakeGitCall struct {
	dir   string
	stdin string
	args  []string
}

type fakeGitRunner struct {
	calls   []fakeGitCall
	handler func(dir string, stdin []byte, args []string) (gitprobe.GitResult, error)
}

func (f *fakeGitRunner) Run(dir string, stdin []byte, args ...string) (gitprobe.GitResult, error) {
	cp := append([]string(nil), args...)
	f.calls = append(f.calls, fakeGitCall{dir: dir, stdin: string(stdin), args: cp})
	if f.handler == nil {
		return gitprobe.GitResult{}, nil
	}
	return f.handler(dir, stdin, cp)
}

func (f *fakeGitRunner) RunStream(dir string, args []string, parse func(r io.Reader) error) (int, []byte, error) {
	res, err := f.Run(dir, nil, args...)
	if err != nil {
		return -1, nil, err
	}
	if res.ExitCode != 0 {
		return res.ExitCode, res.Stderr, nil
	}
	if err := parse(bytes.NewReader(res.Stdout)); err != nil {
		return 0, res.Stderr, err
	}
	return 0, res.Stderr, nil
}

func TestCanonicalPathAndDeriveSlug(t *testing.T) {
	if got := CanonicalPath(""); got != "" {
		t.Errorf("CanonicalPath('') = %q, want empty", got)
	}

	tmp := t.TempDir()
	realDir := filepath.Join(tmp, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	symDir := filepath.Join(tmp, "sym")
	if err := os.Symlink(realDir, symDir); err != nil {
		t.Fatal(err)
	}

	gotExisting := CanonicalPath(symDir)
	wantExisting := CanonicalPath(realDir)
	if gotExisting != wantExisting {
		t.Errorf("CanonicalPath(symDir) = %q, want %q", gotExisting, wantExisting)
	}

	// Non-existent nested path under symlink should still resolve symlink ancestor.
	gotNested := CanonicalPath(filepath.Join(symDir, "future", "child"))
	wantNested := filepath.Join(wantExisting, "future", "child")
	if gotNested != wantNested {
		t.Errorf("CanonicalPath(nested) = %q, want %q", gotNested, wantNested)
	}

	// Slug derivation must match cmd_status.go deriveDeliverySlug identically.
	slugCases := []struct {
		branch  string
		want    string
		wantErr bool
	}{
		{branch: "feat/login", want: "feat-login"},
		{branch: "no7mks/mdf-115-step-2b", want: "no7mks-mdf-115-step-2b"},
		{branch: "release/v4.0_rc1", want: "release-v4.0_rc1"},
		{branch: ".lead/trail-", want: "lead-trail"},
		{branch: "", wantErr: true},
		{branch: "...", wantErr: true},
		{branch: "///", wantErr: true},
	}
	for _, tc := range slugCases {
		got, err := DeriveSlug(tc.branch)
		if tc.wantErr {
			testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("DeriveSlug(%q) = (%q, %v), want (%q, nil)", tc.branch, got, err, tc.want)
		}
	}
}

func TestHasOngoingGitOp(t *testing.T) {
	gitDir := t.TempDir()
	if op, active := HasOngoingGitOp(gitDir); active || op != "" {
		t.Fatalf("clean gitDir reported ongoing op %q", op)
	}
	if op, active := HasOngoingGitOp(""); active || op != "" {
		t.Fatalf("empty gitDir reported ongoing op %q", op)
	}

	for _, name := range []string{
		"rebase-merge",
		"rebase-apply",
		"MERGE_HEAD",
		"CHERRY_PICK_HEAD",
		"REVERT_HEAD",
		"BISECT_LOG",
		"BISECT_START",
		"sequencer",
	} {
		dir := t.TempDir()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		op, active := HasOngoingGitOp(dir)
		if !active || op != name {
			t.Errorf("HasOngoingGitOp(%s) = (%q, %v), want (%q, true)", name, op, active, name)
		}
	}
}

func TestParseWorktreeListPorcelain(t *testing.T) {
	raw := strings.Join([]string{
		"worktree /tmp/repo.git",
		"bare",
		"",
		"worktree /tmp/repo-worktrees/feat-a",
		"HEAD 1111111111111111111111111111111111111111",
		"branch refs/heads/feat/a",
		"locked reason with spaces",
		"",
		"worktree /tmp/repo-worktrees/deploy",
		"HEAD 2222222222222222222222222222222222222222",
		"detached",
		"",
		"worktree /tmp/repo-worktrees/stale",
		"HEAD 0000000000000000000000000000000000000000",
		"branch refs/heads/feat/orphan",
		"prunable gitdir file points to non-existent location",
		"",
	}, "\x00")

	entries := parseWorktreeListPorcelain([]byte(raw))
	if len(entries) != 4 {
		t.Fatalf("len(entries) = %d, want 4: %+v", len(entries), entries)
	}
	if !entries[0].Bare {
		t.Errorf("entry 0 expected Bare=true")
	}
	if entries[1].Branch != "feat/a" || !entries[1].Locked || entries[1].LockReason != "reason with spaces" {
		t.Errorf("entry 1 unexpected: %+v", entries[1])
	}
	if !entries[2].Detached || entries[2].Branch != "" {
		t.Errorf("entry 2 unexpected: %+v", entries[2])
	}
	if !entries[3].Prunable || !isZeroOID(entries[3].HeadOID) {
		t.Errorf("entry 3 unexpected: %+v", entries[3])
	}
}

func TestResolveTopologyUnitEdgeCases(t *testing.T) {
	// Non-existent startDir must return ERR_NOT_GIT_REPO without invoking git runner.
	runner := &fakeGitRunner{
		handler: func(dir string, stdin []byte, args []string) (gitprobe.GitResult, error) {
			t.Fatalf("runner should not be invoked for non-existent startDir")
			return gitprobe.GitResult{}, nil
		},
	}
	_, err := ResolveTopology(filepath.Join(t.TempDir(), "does-not-exist"), runner)
	testutil.AssertErrCode(t, err, errcode.ErrNotGitRepo)

	// Simulated bare repo fallback: relative '.' from rev-parse resolves to absolute sibling WorktreesDir.
	bareDir := filepath.Join(t.TempDir(), "demo.git")
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	canonBare := CanonicalPath(bareDir)
	bareRunner := &fakeGitRunner{
		handler: func(dir string, stdin []byte, args []string) (gitprobe.GitResult, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "rev-parse --git-dir --git-common-dir --is-bare-repository"):
				return gitprobe.GitResult{Stdout: []byte(".\n.\ntrue\n")}, nil
			case strings.Contains(joined, "worktree list --porcelain -z"):
				return gitprobe.GitResult{Stdout: []byte("worktree " + canonBare + "\x00bare\x00\x00")}, nil
			default:
				return gitprobe.GitResult{ExitCode: 1}, nil
			}
		},
	}
	topo, err := ResolveTopology(bareDir, bareRunner)
	if err != nil {
		t.Fatalf("ResolveTopology(bare) failed: %v", err)
	}
	if !topo.CurrentIsBare || !topo.MainIsBare {
		t.Errorf("expected bare flags true, got %+v", topo)
	}
	wantWTDir := filepath.Join(filepath.Dir(canonBare), "demo-worktrees")
	if topo.WorktreesDir != wantWTDir {
		t.Errorf("WorktreesDir = %q, want %q", topo.WorktreesDir, wantWTDir)
	}

	// Simulated .git directory inside normal repo: is-bare-repository returns false.
	normalRoot := filepath.Join(t.TempDir(), "app")
	dotGitDir := filepath.Join(normalRoot, ".git")
	if err := os.MkdirAll(dotGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	canonNormal := CanonicalPath(normalRoot)
	canonDotGit := CanonicalPath(dotGitDir)
	dotGitRunner := &fakeGitRunner{
		handler: func(dir string, stdin []byte, args []string) (gitprobe.GitResult, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "rev-parse --git-dir --git-common-dir --is-bare-repository"):
				return gitprobe.GitResult{Stdout: []byte(".\n.\nfalse\n")}, nil
			case strings.Contains(joined, "worktree list --porcelain -z"):
				return gitprobe.GitResult{Stdout: []byte("worktree " + canonNormal + "\x00HEAD 1111111111111111111111111111111111111111\x00branch refs/heads/v4\x00\x00")}, nil
			default:
				return gitprobe.GitResult{ExitCode: 1}, nil
			}
		},
	}
	topo2, err := ResolveTopology(dotGitDir, dotGitRunner)
	if err != nil {
		t.Fatalf("ResolveTopology(.git) failed: %v", err)
	}
	if topo2.CurrentIsBare || topo2.MainIsBare || topo2.CommonDir != canonDotGit {
		t.Errorf("unexpected .git topology: %+v", topo2)
	}
	if topo2.WorktreesDir != filepath.Join(filepath.Dir(canonNormal), "app-worktrees") {
		t.Errorf("WorktreesDir = %q, want sibling app-worktrees", topo2.WorktreesDir)
	}
}

func TestSecretAndDisposableIgnoredMatchers(t *testing.T) {
	secrets := []string{
		".env", ".ENV", ".env.local", ".Env.Production",
		"server.key", "TLS.KEY", "ca.pem", "cert.PEM",
		"bundle.p12", "bundle.PFX", "app.keystore", "trust.JKS",
		"id_rsa", "id_rsa.pub", "ID_ED25519", "id_ecdsa_prod",
	}
	for _, s := range secrets {
		if !isSecretFilename(s) {
			t.Errorf("isSecretFilename(%q) = false, want true", s)
		}
	}
	nonSecrets := []string{"cache.tmp", "env.go", "mykey.txt", "README.md", "build", "keyfile.json"}
	for _, s := range nonSecrets {
		if isSecretFilename(s) {
			t.Errorf("isSecretFilename(%q) = true, want false", s)
		}
	}

	patterns := []string{"build", "dist/*.tmp"}
	if !matchesDisposableIgnored("build", patterns) || !matchesDisposableIgnored("build/sub/out.o", patterns) {
		t.Errorf("expected build prefix to match")
	}
	if matchesDisposableIgnored("build-extra/out.o", patterns) {
		t.Errorf("build prefix must not match sibling build-extra")
	}
	if !matchesDisposableIgnored("dist/a.tmp", patterns) || matchesDisposableIgnored("dist/a.key", patterns) {
		t.Errorf("glob pattern matching mismatch")
	}
	if matchesDisposableIgnored("build/a", nil) {
		t.Errorf("empty disposable_ignored must not match")
	}

	// CallerDir path segment boundary check.
	base := "/tmp/ws/repo-worktrees/feat-a"
	if !isWithinDir(base, base) || !isWithinDir(base, base+"/sub/dir") {
		t.Errorf("expected self and subdir to be within dir")
	}
	if isWithinDir(base, "/tmp/ws/repo-worktrees/feat-a-2") || isWithinDir(base, "/tmp/ws/repo-worktrees") {
		t.Errorf("sibling prefix feat-a-2 or parent must NOT be within feat-a")
	}
}

func TestSquashHelpersAndProtectionParsing(t *testing.T) {
	// for-each-ref parsing: commits, peeled annotated tags, ignored blob/tree tags, current branch excluded.
	rawRefs := strings.Join([]string{
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\t\tcommit\t\trefs/heads/feat/cur",
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\t\tcommit\t\trefs/heads/feat/side",
		"cccccccccccccccccccccccccccccccccccccccc\t\tcommit\t\trefs/remotes/origin/feat/cur",
		"dddddddddddddddddddddddddddddddddddddddd\teeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee\ttag\tcommit\trefs/tags/v1.0",
		"1111111111111111111111111111111111111111\t2222222222222222222222222222222222222222\ttag\tblob\trefs/tags/blob-tag",
		"0000000000000000000000000000000000000000\t\tcommit\t\trefs/heads/orphan",
	}, "\n") + "\n"

	pub, loc := parseProtectedRefs([]byte(rawRefs), "feat/cur")
	if _, ok := pub["cccccccccccccccccccccccccccccccccccccccc"]; !ok {
		t.Errorf("missing remote ref in publishedOIDs: %v", pub)
	}
	if _, ok := pub["eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"]; !ok {
		t.Errorf("missing peeled annotated tag commit in publishedOIDs: %v", pub)
	}
	if len(pub) != 2 {
		t.Errorf("unexpected publishedOIDs size: %v", pub)
	}
	if _, ok := loc["bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"]; !ok || len(loc) != 1 {
		t.Errorf("unexpected localOIDs: %v", loc)
	}

	// Spine parser
	spine := parseRevListParents([]byte(
		"h0 p1\n" +
			"p1 p2 p3\n" +
			"p2 b0\n",
	))
	if len(spine) != 3 || len(spine[0].Parents) != 1 || len(spine[1].Parents) != 2 {
		t.Fatalf("unexpected spine: %+v", spine)
	}
}

func TestPrepareHintsUnit(t *testing.T) {
	// Test applyModelOverride in-memory copy behavior.
	basePrefs := []config.AgentPref{
		{Harness: "codex", Model: "gpt-5", Effort: "high"},
		{Harness: "claude", Model: "opus", Effort: "high"},
	}
	copied := applyModelOverride(basePrefs, "gemini-4-neon")
	if len(copied) != 2 || copied[0].Model != "gemini-4-neon" || copied[1].Model != "gemini-4-neon" {
		t.Fatalf("applyModelOverride failed: %+v", copied)
	}
	if basePrefs[0].Model != "gpt-5" {
		t.Fatalf("applyModelOverride mutated input slice!")
	}
	fallback := applyModelOverride(nil, "gemini-4-neon")
	if len(fallback) != 1 || fallback[0] != (dispatch.AgentPref{Harness: "auto", Model: "gemini-4-neon"}) {
		t.Fatalf("unexpected fallback agent pref: %+v", fallback)
	}
	if got := applyModelOverride(nil, ""); got != nil {
		t.Fatalf("expected nil when no prefs and no hint, got %+v", got)
	}

	// Validation errors (zero git calls).
	_, _, err := PrepareDesign(DesignOptions{FinalSet: true, FinalRef: "   "})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

	_, _, err = PrepareDesign(DesignOptions{ModelSet: true, ModelHint: "   "})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

	_, _, err = PrepareImplement(ImplementOptions{ModelSet: true, ModelHint: ""})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

	_, _, err = PrepareClarify(ClarifyOptions{Topic: "   "})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

	_, _, err = PrepareClarify(ClarifyOptions{Topic: "valid", ModelSet: true, ModelHint: "\t"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

	// Start/To/Squash/Clean invalid argument validation.
	_, err = Start(StartOptions{Branch: ""})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = Start(StartOptions{Branch: "-bad"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = Start(StartOptions{Branch: "feat/a", FromRef: "-inject"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = To(ToOptions{Target: ""})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = To(ToOptions{Target: "-bad"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = Squash(SquashOptions{BaseRef: "-inject"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = Squash(SquashOptions{AgainstRef: "-inject"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = CleanWorktree(CleanOptions{WorktreePath: ""})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = CleanWorktree(CleanOptions{WorktreePath: "/tmp/x", RequireMergedInto: "-inject"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

	// verifyWorktreeOwnership unit edges: shared commonDir, missing, non-regular, invalid/mismatched JSON, valid.
	ownDir := t.TempDir()
	testutil.AssertErrCode(t, verifyWorktreeOwnership(ownDir, ownDir, "feat-x", "feat/x", "/wt"), errcode.ErrWorktreeProtected)
	wtGitDir := filepath.Join(ownDir, "wt-git")
	if err := os.MkdirAll(wtGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	testutil.AssertErrCode(t, verifyWorktreeOwnership(wtGitDir, ownDir, "feat-x", "feat/x", "/wt"), errcode.ErrWorktreeProtected)
	if err := os.Mkdir(filepath.Join(wtGitDir, worktreeOwnershipFile), 0o755); err != nil {
		t.Fatal(err)
	}
	testutil.AssertErrCode(t, verifyWorktreeOwnership(wtGitDir, ownDir, "feat-x", "feat/x", "/wt"), errcode.ErrWorktreeProtected)
	_ = os.Remove(filepath.Join(wtGitDir, worktreeOwnershipFile))
	if err := writeWorktreeOwnership(wtGitDir, worktreeOwnership{Slug: "feat-x", Branch: "feat/other", WorktreePath: "/wt", CreatedByMDF: true}); err != nil {
		t.Fatal(err)
	}
	testutil.AssertErrCode(t, verifyWorktreeOwnership(wtGitDir, ownDir, "feat-x", "feat/x", "/wt"), errcode.ErrWorktreeProtected)
	if err := writeWorktreeOwnership(wtGitDir, worktreeOwnership{Slug: "feat-x", Branch: "feat/x", WorktreePath: "/wt", CreatedByMDF: true}); err != nil {
		t.Fatal(err)
	}
	if err := verifyWorktreeOwnership(wtGitDir, ownDir, "feat-x", "feat/x", CanonicalPath("/wt")); err != nil {
		t.Fatalf("expected valid worktree ownership, got %v", err)
	}

	// Runner error propagation & helper branch coverage (0ms, no subprocesses).
	boom := errors.New("boom")

	// classifyGitErr empty vs non-empty stderr.
	testutil.AssertErrCode(t, classifyGitErr("git op", gitprobe.GitResult{ExitCode: 1}), errcode.ErrInternal)
	testutil.AssertErrCode(t, classifyGitErr("git op", gitprobe.GitResult{ExitCode: 128, Stderr: []byte("fatal: bad\n")}), errcode.ErrInternal)

	// buildDefaultSquashMessage 0, 1, many subjects.
	if got := buildDefaultSquashMessage(nil); got != "chore: squash commits" {
		t.Errorf("buildDefaultSquashMessage(nil) = %q", got)
	}
	if got := buildDefaultSquashMessage([]string{"single"}); got != "single" {
		t.Errorf("buildDefaultSquashMessage([single]) = %q", got)
	}
	if got := buildDefaultSquashMessage([]string{"first", "second"}); !strings.Contains(got, "- first") || !strings.Contains(got, "- second") {
		t.Errorf("buildDefaultSquashMessage(many) = %q", got)
	}

	// parseSquashStatus all record types.
	stRaw := strings.Join([]string{
		"# branch.oid (initial)",
		"# branch.head (detached)",
		"u UU N... 100644 100644 100644 100644 a b c conflict.go",
		"u short-conflict",
		"1 .M N... 100644 100644 100644 a b tracked.go",
		"2 R. N... 100644 100644 100644 a b R100 new.go",
		"? untracked.txt",
	}, "\x00")
	stParsed := parseSquashStatus([]byte(stRaw))
	if !stParsed.Unborn || !stParsed.Detached || !stParsed.Dirty || len(stParsed.Conflicts) != 2 {
		t.Fatalf("unexpected parseSquashStatus: %+v", stParsed)
	}

	// parseWorktreeListPorcelain edge cases: consecutive worktree without blank separator, bare locked/prunable.
	wtRaw := strings.Join([]string{
		"worktree /tmp/a",
		"locked",
		"worktree /tmp/b",
		"prunable",
	}, "\x00")
	wtParsed := parseWorktreeListPorcelain([]byte(wtRaw))
	if len(wtParsed) != 2 || !wtParsed[0].Locked || !wtParsed[1].Prunable {
		t.Fatalf("unexpected parseWorktreeListPorcelain edge: %+v", wtParsed)
	}

	// parseProtectedRefs malformed/empty lines.
	pub2, loc2 := parseProtectedRefs([]byte("\nshort\tline\n"), "feat/a")
	if len(pub2) != 0 || len(loc2) != 0 {
		t.Fatalf("expected empty maps for malformed lines")
	}

	// inspectCleanStatus edge records: u, 2, empty ! /, empty disposable pattern, missing path Lstat fail-closed.
	tmpRoot := t.TempDir()
	testutil.AssertErrCode(t, inspectCleanStatus(tmpRoot, []byte("u conflict\x00"), nil), errcode.ErrWorktreeUnclean)
	testutil.AssertErrCode(t, inspectCleanStatus(tmpRoot, []byte("2 rename\x00"), nil), errcode.ErrWorktreeUnclean)
	if err := inspectCleanStatus(tmpRoot, []byte("! /\x00# comment\x00"), []string{"", "build"}); err != nil {
		t.Fatalf("unexpected error for empty ! /: %v", err)
	}
	testutil.AssertErrCode(t, inspectCleanStatus(tmpRoot, []byte("! build/missing\x00"), []string{"", "build"}), errcode.ErrWorktreeUnclean)

	// ResolveTopology with file startDir, rev-parse runner error, short rev-parse output, worktree list error, and ".git" bare dir name.
	tmpFile := filepath.Join(tmpRoot, "f.txt")
	if err := os.WriteFile(tmpFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = ResolveTopology(tmpFile, &fakeGitRunner{
		handler: func(dir string, stdin []byte, args []string) (gitprobe.GitResult, error) {
			return gitprobe.GitResult{}, boom
		},
	})
	if !errors.Is(err, boom) {
		t.Fatalf("expected boom from rev-parse, got %v", err)
	}
	_, err = ResolveTopology(tmpRoot, &fakeGitRunner{
		handler: func(dir string, stdin []byte, args []string) (gitprobe.GitResult, error) {
			return gitprobe.GitResult{Stdout: []byte("only-one-line\n")}, nil
		},
	})
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
	_, err = ResolveTopology(tmpRoot, &fakeGitRunner{
		handler: func(dir string, stdin []byte, args []string) (gitprobe.GitResult, error) {
			if strings.Contains(strings.Join(args, " "), "worktree list") {
				return gitprobe.GitResult{ExitCode: 128, Stderr: []byte("err")}, nil
			}
			return gitprobe.GitResult{Stdout: []byte(".\n.\ntrue\n")}, nil
		},
	})
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
	_, err = ResolveTopology(tmpRoot, &fakeGitRunner{
		handler: func(dir string, stdin []byte, args []string) (gitprobe.GitResult, error) {
			if strings.Contains(strings.Join(args, " "), "worktree list") {
				return gitprobe.GitResult{}, boom
			}
			return gitprobe.GitResult{Stdout: []byte(".\n.\ntrue\n")}, nil
		},
	})
	if !errors.Is(err, boom) {
		t.Fatalf("expected boom from worktree list, got %v", err)
	}

	// Empty startDir falls back to os.Getwd() (valid inside this repo).
	if _, err := ResolveTopology("", nil); err != nil {
		t.Fatalf("ResolveTopology('') inside repo failed: %v", err)
	}

	// Bare repo whose basename is literally ".git" (name == "" fallback) + loadEffectiveForTopology branches.
	dotBare := filepath.Join(t.TempDir(), ".git")
	if err := os.MkdirAll(dotBare, 0o755); err != nil {
		t.Fatal(err)
	}
	canonDotBare := CanonicalPath(dotBare)
	topoDotBare, err := ResolveTopology(dotBare, &fakeGitRunner{
		handler: func(dir string, stdin []byte, args []string) (gitprobe.GitResult, error) {
			if strings.Contains(strings.Join(args, " "), "worktree list") {
				return gitprobe.GitResult{Stdout: []byte("worktree " + canonDotBare + "\x00bare\x00\x00")}, nil
			}
			return gitprobe.GitResult{Stdout: []byte(".\n.\ntrue\n")}, nil
		},
	})
	if err != nil || !strings.HasSuffix(topoDotBare.WorktreesDir, ".git-worktrees") {
		t.Fatalf("unexpected .git bare topology: %+v err=%v", topoDotBare, err)
	}

	// loadEffectiveForTopology on bare repo: invalid TargetRef, missing config (default), invalid YAML, runner error, valid TargetRef override.
	_, err = loadEffectiveForTopology(topoDotBare, config.Overrides{TargetRef: "-bad"}, &fakeGitRunner{})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = loadEffectiveForTopology(topoDotBare, config.Overrides{}, &fakeGitRunner{
		handler: func(dir string, stdin []byte, args []string) (gitprobe.GitResult, error) {
			return gitprobe.GitResult{}, boom
		},
	})
	if !errors.Is(err, boom) {
		t.Fatalf("expected boom from cat-file, got %v", err)
	}
	_, err = loadEffectiveForTopology(topoDotBare, config.Overrides{}, &fakeGitRunner{
		handler: func(dir string, stdin []byte, args []string) (gitprobe.GitResult, error) {
			return gitprobe.GitResult{ExitCode: 0, Stdout: []byte("model: forbidden\n")}, nil
		},
	})
	testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
	effBare, err := loadEffectiveForTopology(topoDotBare, config.Overrides{TargetRef: "release/1"}, &fakeGitRunner{
		handler: func(dir string, stdin []byte, args []string) (gitprobe.GitResult, error) {
			return gitprobe.GitResult{ExitCode: 128}, nil
		},
	})
	if err != nil || effBare.TargetRef != "release/1" || effBare.Repo.Trunk != "main" {
		t.Fatalf("unexpected bare default effective config: %+v err=%v", effBare, err)
	}

	// classifyProtectionFloor unit cases: local only, published only, mixed->published, mixed->local, error/rc!=0.
	pubSet := map[string]struct{}{"p1": {}}
	locSet := map[string]struct{}{"l1": {}}
	if r, err := classifyProtectionFloor(&fakeGitRunner{}, ".", "c1", nil, locSet); err != nil || r != "local_ref" {
		t.Fatalf("classifyProtectionFloor(local only) = (%q, %v)", r, err)
	}
	if r, err := classifyProtectionFloor(&fakeGitRunner{}, ".", "c1", pubSet, nil); err != nil || r != "published_ref" {
		t.Fatalf("classifyProtectionFloor(pub only) = (%q, %v)", r, err)
	}
	if r, err := classifyProtectionFloor(&fakeGitRunner{
		handler: func(dir string, stdin []byte, args []string) (gitprobe.GitResult, error) {
			return gitprobe.GitResult{Stdout: []byte("")}, nil
		},
	}, ".", "c1", pubSet, locSet); err != nil || r != "published_ref" {
		t.Fatalf("classifyProtectionFloor(mixed->pub) = (%q, %v)", r, err)
	}
	if r, err := classifyProtectionFloor(&fakeGitRunner{
		handler: func(dir string, stdin []byte, args []string) (gitprobe.GitResult, error) {
			return gitprobe.GitResult{Stdout: []byte("c1\n")}, nil
		},
	}, ".", "c1", pubSet, locSet); err != nil || r != "local_ref" {
		t.Fatalf("classifyProtectionFloor(mixed->loc) = (%q, %v)", r, err)
	}
	_, err = classifyProtectionFloor(&fakeGitRunner{
		handler: func(dir string, stdin []byte, args []string) (gitprobe.GitResult, error) {
			return gitprobe.GitResult{ExitCode: 128, Stderr: []byte("bad")}, nil
		},
	}, ".", "c1", pubSet, locSet)
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
	_, err = classifyProtectionFloor(&fakeGitRunner{
		handler: func(dir string, stdin []byte, args []string) (gitprobe.GitResult, error) {
			return gitprobe.GitResult{}, boom
		},
	}, ".", "c1", pubSet, locSet)
	if !errors.Is(err, boom) {
		t.Fatalf("expected boom, got %v", err)
	}

	// validateNameArg whitespace/control character check.
	testutil.AssertErrCode(t, validateNameArg("branch", "a b"), errcode.ErrInvalidUsage)
	testutil.AssertErrCode(t, validateNameArg("branch", "a\x7fb"), errcode.ErrInvalidUsage)
	testutil.AssertErrCode(t, validateNameArg("branch", " lead"), errcode.ErrInvalidUsage)

	// applyModelOverride without modelHint preserves original model.
	preserved := applyModelOverride(basePrefs, "")
	if len(preserved) != 2 || preserved[0].Model != "gpt-5" {
		t.Fatalf("expected preserved model, got %+v", preserved)
	}
}

func TestSquashUpstreamHelpersAndMockCheck(t *testing.T) {
	// 1) Config parsing & remote resolution priority.
	cfgRaw := strings.Join([]string{
		"core.sshcommand\nssh -i /custom",
		"remote.pushdefault\nfork",
		"remote.origin.url\nhttps://example.invalid/origin.git",
		"remote.fork.pushurl\nhttps://example.invalid/fork.git",
		"branch.feat/a.b+c.remote\norigin",
		"branch.feat/a.b+c.pushremote\nfork",
		"branch.feat/only-rem.remote\norigin",
	}, "\x00") + "\x00"
	cfg := parseUpstreamConfig([]byte(cfgRaw))
	if !cfg.hasSSHCommand || cfg.pushDefault != "fork" || len(cfg.remotes) != 2 {
		t.Fatalf("unexpected parsed upstreamConfig: %+v", cfg)
	}
	if got, st := resolveUpstreamRemote(cfg, "feat/a.b+c", nil); got != "fork" || st != "" {
		t.Fatalf("pushRemote should win, got (%q, %q)", got, st)
	}
	if got, st := resolveUpstreamRemote(cfg, "feat/only-rem", nil); got != "fork" || st != "" {
		t.Fatalf("pushDefault should beat branch.remote, got (%q, %q)", got, st)
	}
	if got, st := resolveUpstreamRemote(cfg, "feat/default", nil); got != "fork" || st != "" {
		t.Fatalf("pushDefault should win, got (%q, %q)", got, st)
	}
	// No pushDefault -> branch.remote beats origin.
	cfgNoPD := upstreamConfig{
		remotes:       map[string]struct{}{"origin": {}, "fork": {}},
		branchRemotes: map[string]string{"feat/br": "fork"},
	}
	if got, st := resolveUpstreamRemote(cfgNoPD, "feat/br", nil); got != "fork" || st != "" {
		t.Fatalf("branch.remote should beat origin, got (%q, %q)", got, st)
	}
	if got, st := resolveUpstreamRemote(cfgNoPD, "feat/x", nil); got != "origin" || st != "" {
		t.Fatalf("origin fallback failed, got (%q, %q)", got, st)
	}
	// No remotes -> no_remote.
	if got, st := resolveUpstreamRemote(upstreamConfig{}, "feat/x", nil); got != "" || st != "no_remote" {
		t.Fatalf("no_remote failed, got (%q, %q)", got, st)
	}
	// Non-origin remotes: unique refs/remotes/<r>/<branch> matches; multiple -> ambiguous_remote.
	cfgNonOrigin := upstreamConfig{remotes: map[string]struct{}{"r1": {}, "r2": {}}}
	ferOne := []byte("1111111111111111111111111111111111111111\t\tcommit\t\trefs/remotes/r1/feat/x\n")
	if got, st := resolveUpstreamRemote(cfgNonOrigin, "feat/x", ferOne); got != "r1" || st != "" {
		t.Fatalf("unique non-origin match failed, got (%q, %q)", got, st)
	}
	ferTwo := append(ferOne, []byte("2222222222222222222222222222222222222222\t\tcommit\t\trefs/remotes/r2/feat/x\n")...)
	if got, st := resolveUpstreamRemote(cfgNonOrigin, "feat/x", ferTwo); got != "" || st != "ambiguous_remote" {
		t.Fatalf("ambiguous_remote failed, got (%q, %q)", got, st)
	}
	if isSafeRemoteName("-inject") || isSafeRemoteName(".") || isSafeRemoteName("a b") || !isSafeRemoteName("origin") {
		t.Fatalf("isSafeRemoteName check failed")
	}

	// 2) Strict ls-remote parsing.
	oidA := strings.Repeat("a", 40)
	oidB := strings.Repeat("b", 40)
	lsOut := strings.Join([]string{
		strings.Repeat("0", 40) + "\trefs/heads/feat/x",
		"not-a-sha\trefs/heads/feat/x",
		oidB + "\trefs/heads/feat/x-extra",
		oidA + "\trefs/heads/feat/x",
	}, "\n")
	if got, ok := parseLSRemoteBranchTip([]byte(lsOut), "refs/heads/feat/x"); !ok || got != oidA {
		t.Fatalf("parseLSRemoteBranchTip got (%q, %v), want (%q, true)", got, ok, oidA)
	}

	// 3) Mock runner coverage for checkSameNameUpstream branches.
	headOID := strings.Repeat("c", 40)
	mbOID := strings.Repeat("d", 40)
	mkCfgRunner := func(extra func(args []string) (gitprobe.GitResult, error)) *fakeGitRunner {
		return &fakeGitRunner{
			handler: func(dir string, stdin []byte, args []string) (gitprobe.GitResult, error) {
				joined := strings.Join(args, " ")
				if strings.Contains(joined, "config --null --get-regexp") {
					return gitprobe.GitResult{Stdout: []byte("remote.origin.url\nhttps://example.invalid/r.git\x00")}, nil
				}
				return extra(args)
			},
		}
	}

	// verified_absent
	pub := map[string]struct{}{}
	up, warns, err := checkSameNameUpstream(mkCfgRunner(func(args []string) (gitprobe.GitResult, error) {
		return gitprobe.GitResult{}, nil
	}), ".", "feat/x", headOID, nil, pub, 0)
	if err != nil || up.Status != "verified_absent" || !up.Verified || len(warns) != 0 {
		t.Fatalf("verified_absent failed: up=%+v warns=%v err=%v", up, warns, err)
	}

	// remoteOID == headOID -> verified_ancestor
	pub = map[string]struct{}{}
	up, warns, err = checkSameNameUpstream(mkCfgRunner(func(args []string) (gitprobe.GitResult, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "ls-remote") {
			return gitprobe.GitResult{Stdout: []byte(headOID + "\trefs/heads/feat/x\n")}, nil
		}
		if strings.Contains(joined, "rev-parse --verify") {
			return gitprobe.GitResult{Stdout: []byte(headOID + "\n")}, nil
		}
		return gitprobe.GitResult{}, nil
	}), ".", "feat/x", headOID, nil, pub, 0)
	if err != nil || up.Status != "verified_ancestor" || !up.Verified || len(warns) != 0 {
		t.Fatalf("remote==head failed: up=%+v warns=%v err=%v", up, warns, err)
	}
	if _, ok := pub[headOID]; !ok {
		t.Fatalf("expected headOID in publishedOIDs")
	}

	// verified_remote_ahead
	pub = map[string]struct{}{}
	up, warns, err = checkSameNameUpstream(mkCfgRunner(func(args []string) (gitprobe.GitResult, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "ls-remote"):
			return gitprobe.GitResult{Stdout: []byte(oidA + "\trefs/heads/feat/x\n")}, nil
		case strings.Contains(joined, "rev-parse --verify"):
			return gitprobe.GitResult{Stdout: []byte(oidA + "\n")}, nil
		case strings.Contains(joined, "is-ancestor "+oidA+" "+headOID):
			return gitprobe.GitResult{ExitCode: 1}, nil
		case strings.Contains(joined, "is-ancestor "+headOID+" "+oidA):
			return gitprobe.GitResult{ExitCode: 0}, nil
		}
		return gitprobe.GitResult{}, nil
	}), ".", "feat/x", headOID, nil, pub, 0)
	if err != nil || up.Status != "verified_remote_ahead" || !up.Verified || len(warns) != 1 {
		t.Fatalf("verified_remote_ahead failed: up=%+v warns=%v err=%v", up, warns, err)
	}
	if _, ok := pub[oidA]; !ok {
		t.Fatalf("expected remoteOID in publishedOIDs when remote ahead")
	}

	// diverged WITH no common ancestor (shallow/disjoint) -> must NOT add remoteOID to publishedOIDs.
	pub = map[string]struct{}{}
	up, warns, err = checkSameNameUpstream(mkCfgRunner(func(args []string) (gitprobe.GitResult, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "ls-remote"):
			return gitprobe.GitResult{Stdout: []byte(oidA + "\trefs/heads/feat/x\n")}, nil
		case strings.Contains(joined, "rev-parse --verify"):
			return gitprobe.GitResult{Stdout: []byte(oidA + "\n")}, nil
		case strings.Contains(joined, "is-ancestor"):
			return gitprobe.GitResult{ExitCode: 1}, nil
		case strings.Contains(joined, "merge-base "+oidA+" "+headOID):
			return gitprobe.GitResult{ExitCode: 1}, nil
		}
		return gitprobe.GitResult{}, nil
	}), ".", "feat/x", headOID, nil, pub, 0)
	if err != nil || up.Status != "diverged" || up.Verified || len(warns) != 1 || len(pub) != 0 {
		t.Fatalf("diverged disjoint failed: up=%+v warns=%v pub=%v err=%v", up, warns, pub, err)
	}
	if !strings.Contains(warns[0], "no common ancestor") {
		t.Fatalf("expected disjoint warning, got %q", warns[0])
	}

	// diverged WITH common ancestor -> MUST add remoteOID to publishedOIDs.
	pub = map[string]struct{}{}
	up, warns, err = checkSameNameUpstream(mkCfgRunner(func(args []string) (gitprobe.GitResult, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "ls-remote"):
			return gitprobe.GitResult{Stdout: []byte(oidA + "\trefs/heads/feat/x\n")}, nil
		case strings.Contains(joined, "rev-parse --verify"):
			return gitprobe.GitResult{Stdout: []byte(oidA + "\n")}, nil
		case strings.Contains(joined, "is-ancestor"):
			return gitprobe.GitResult{ExitCode: 1}, nil
		case strings.Contains(joined, "merge-base "+oidA+" "+headOID):
			return gitprobe.GitResult{Stdout: []byte(mbOID + "\n")}, nil
		}
		return gitprobe.GitResult{}, nil
	}), ".", "feat/x", headOID, nil, pub, 0)
	if err != nil || up.Status != "diverged" || up.Verified || len(warns) != 1 {
		t.Fatalf("diverged with mb failed: up=%+v warns=%v err=%v", up, warns, err)
	}
	if _, ok := pub[oidA]; !ok {
		t.Fatalf("expected remoteOID in publishedOIDs when common ancestor exists")
	}

	// missing_local_object when merge-base exits > 1.
	pub = map[string]struct{}{}
	up, warns, err = checkSameNameUpstream(mkCfgRunner(func(args []string) (gitprobe.GitResult, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "ls-remote"):
			return gitprobe.GitResult{Stdout: []byte(oidA + "\trefs/heads/feat/x\n")}, nil
		case strings.Contains(joined, "rev-parse --verify"):
			return gitprobe.GitResult{Stdout: []byte(oidA + "\n")}, nil
		case strings.Contains(joined, "is-ancestor"):
			return gitprobe.GitResult{ExitCode: 128}, nil
		}
		return gitprobe.GitResult{}, nil
	}), ".", "feat/x", headOID, nil, pub, 0)
	if err != nil || up.Status != "missing_local_object" || up.Verified || len(warns) != 1 || len(pub) != 0 {
		t.Fatalf("merge-base rc>1 failed: up=%+v warns=%v pub=%v err=%v", up, warns, pub, err)
	}

	// invalid remote name rejected without running ls-remote.
	badRunner := &fakeGitRunner{
		handler: func(dir string, stdin []byte, args []string) (gitprobe.GitResult, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "config --null --get-regexp") {
				return gitprobe.GitResult{Stdout: []byte("branch.feat/x.remote\n-bad\x00")}, nil
			}
			t.Fatalf("unexpected git call for invalid remote: %v", args)
			return gitprobe.GitResult{}, nil
		},
	}
	up, warns, err = checkSameNameUpstream(badRunner, ".", "feat/x", headOID, nil, pub, 0)
	if err != nil || up.Status != "unavailable" || up.Verified || len(warns) != 1 {
		t.Fatalf("invalid remote failed: up=%+v warns=%v err=%v", up, warns, err)
	}
}

func TestWorktreeLayerDAGImports(t *testing.T) {
	const modPrefix = "github.com/no7mks/mdf/"
	cmd := exec.Command("go", "list", "-json", modPrefix+"internal/worktree")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list internal/worktree failed: %v\n%s", err, out)
	}
	var p struct {
		Imports []string
		Deps    []string
	}
	if err := json.Unmarshal(out, &p); err != nil {
		t.Fatalf("unmarshal go list: %v", err)
	}

	allowed := map[string]bool{
		modPrefix + "internal/errcode":  true,
		modPrefix + "internal/config":   true,
		modPrefix + "internal/dispatch": true,
		modPrefix + "internal/gitprobe": true,
		modPrefix + "internal/scope":    true,
		modPrefix + "internal/store":    true,
	}
	for _, dep := range p.Deps {
		if dep == "testing" || dep == modPrefix+"internal/testutil" {
			t.Errorf("internal/worktree must not depend on %q", dep)
		}
		if strings.HasPrefix(dep, modPrefix) && !allowed[dep] {
			t.Errorf("internal/worktree has forbidden internal dependency %q (violates Layer 2 DAG)", dep)
		}
	}
}
