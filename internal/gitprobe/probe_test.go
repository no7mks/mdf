package gitprobe

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return string(out)
}

func initRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	mustGit(t, dir, "init", "-b", "v4")
	mustGit(t, dir, "config", "--local", "core.fsmonitor", "false")
	mustGit(t, dir, "config", "--local", "gc.auto", "0")
	mustGit(t, dir, "config", "--local", "maintenance.auto", "false")
	mustGit(t, dir, "config", "--local", "user.name", "MDF Test")
	mustGit(t, dir, "config", "--local", "user.email", "mdf-test@example.invalid")
	mustGit(t, dir, "config", "--local", "commit.gpgsign", "false")
	mustGit(t, dir, "config", "--local", "tag.gpgsign", "false")
	return dir
}

func writeFile(t *testing.T, path string, data []byte, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, perm); err != nil {
		t.Fatal(err)
	}
}

func lsTreeTruth(t *testing.T, repo, ref string) map[string]TreeEntry {
	t.Helper()
	raw := mustGit(t, repo, "ls-tree", "-r", "-z", ref)
	m, err := parseLsTree(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("parseLsTree(%s): %v", ref, err)
	}
	return m
}

func TestDiscoverRepoWorktreeAndErrors(t *testing.T) {
	// Non-git temp dir returns ERR_NOT_GIT_REPO with zero side effects, then recovers after git init.
	plain := t.TempDir()
	before := testutil.SnapshotDir(t, plain)
	_, err := DiscoverRepo(plain)
	testutil.AssertErrCode(t, err, errcode.ErrNotGitRepo)
	testutil.AssertRepoUnchanged(t, plain, before)

	// Missing directory returns ERR_NOT_GIT_REPO.
	_, err = DiscoverRepo(filepath.Join(plain, "does-not-exist"))
	testutil.AssertErrCode(t, err, errcode.ErrNotGitRepo)

	// Corrupted .git gitfile cases.
	badGitfile := t.TempDir()
	writeFile(t, filepath.Join(badGitfile, ".git"), []byte("not-a-gitdir-line\n"), 0o644)
	_, err = DiscoverRepo(badGitfile)
	testutil.AssertErrCode(t, err, errcode.ErrNotGitRepo)

	emptyGitdir := t.TempDir()
	writeFile(t, filepath.Join(emptyGitdir, ".git"), []byte("gitdir:\n"), 0o644)
	_, err = DiscoverRepo(emptyGitdir)
	testutil.AssertErrCode(t, err, errcode.ErrNotGitRepo)

	missingTarget := t.TempDir()
	writeFile(t, filepath.Join(missingTarget, ".git"), []byte("gitdir: ./nope\n"), 0o644)
	_, err = DiscoverRepo(missingTarget)
	testutil.AssertErrCode(t, err, errcode.ErrNotGitRepo)

	missingHead := t.TempDir()
	if err := os.MkdirAll(filepath.Join(missingHead, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = DiscoverRepo(missingHead)
	testutil.AssertErrCode(t, err, errcode.ErrNotGitRepo)

	// Bad commondir file.
	badCommon := t.TempDir()
	if err := os.MkdirAll(filepath.Join(badCommon, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(badCommon, ".git", "HEAD"), []byte("ref: refs/heads/v4\n"), 0o644)
	writeFile(t, filepath.Join(badCommon, ".git", "commondir"), []byte("\n"), 0o644)
	_, err = DiscoverRepo(badCommon)
	testutil.AssertErrCode(t, err, errcode.ErrNotGitRepo)
	writeFile(t, filepath.Join(badCommon, ".git", "commondir"), []byte("./missing-common\n"), 0o644)
	_, err = DiscoverRepo(badCommon)
	testutil.AssertErrCode(t, err, errcode.ErrNotGitRepo)

	// Real repo + subdirectory + file path + linked worktree (relative commondir) + relative gitdir file.
	repo := initRepo(t)
	writeFile(t, filepath.Join(repo, "sub", "file.txt"), []byte("hi\n"), 0o644)
	mustGit(t, repo, "add", ".")
	mustGit(t, repo, "commit", "-m", "init")

	infoSub, err := DiscoverRepo(filepath.Join(repo, "sub"))
	if err != nil {
		t.Fatalf("DiscoverRepo(sub): %v", err)
	}
	infoFile, err := DiscoverRepo(filepath.Join(repo, "sub", "file.txt"))
	if err != nil {
		t.Fatalf("DiscoverRepo(file): %v", err)
	}
	if infoSub.Root != repo || infoFile.Root != repo || infoSub.GitDir != infoSub.CommonDir || infoSub.IsShallow {
		t.Fatalf("unexpected repo info: sub=%+v file=%+v", infoSub, infoFile)
	}

	// Linked worktree has gitfile and relative commondir (../..).
	wtDir := filepath.Join(t.TempDir(), "wt-feature")
	mustGit(t, repo, "worktree", "add", "-b", "feat/wt", wtDir)
	wtInfo, err := DiscoverRepo(wtDir)
	if err != nil {
		t.Fatalf("DiscoverRepo(worktree): %v", err)
	}
	wantCommon, _ := filepath.EvalSymlinks(filepath.Join(repo, ".git"))
	gotCommon, _ := filepath.EvalSymlinks(wtInfo.CommonDir)
	if gotCommon != wantCommon || wtInfo.GitDir == wtInfo.CommonDir {
		t.Fatalf("worktree commonDir mismatch: got=%+v wantCommon=%s", wtInfo, wantCommon)
	}

	// Relative gitdir gitfile (common in submodules).
	relBase := t.TempDir()
	realGitDir := filepath.Join(relBase, "actual-git")
	if err := os.MkdirAll(realGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(realGitDir, "HEAD"), []byte("ref: refs/heads/v4\n"), 0o644)
	workDir := filepath.Join(relBase, "submod")
	writeFile(t, filepath.Join(workDir, ".git"), []byte("gitdir: ../actual-git\n"), 0o644)
	relInfo, err := DiscoverRepo(workDir)
	if err != nil || relInfo.GitDir != realGitDir {
		t.Fatalf("relative gitdir failed: info=%+v err=%v", relInfo, err)
	}
}

func TestGitBranchOIDNoRevParseAndBaseEqualsHead(t *testing.T) {
	repo := initRepo(t)
	writeFile(t, filepath.Join(repo, "a.go"), []byte("package a\n"), 0o644)
	mustGit(t, repo, "add", ".")
	mustGit(t, repo, "commit", "-m", "init")
	wantHEAD := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))

	info, err := DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	counter := testutil.NewGitCallCounter(t)
	before := testutil.SnapshotDir(t, repo)

	// Case 1: Clean HEAD == v4 (0 ls-tree, 0 rev-parse, 4 calls).
	var res ProbeResult
	counter.WithPATH(t, func() {
		res, err = Probe(info, Options{TargetRef: "v4"})
	})
	if err != nil {
		t.Fatalf("Probe(clean HEAD==v4) failed: %v", err)
	}
	calls := counter.ReadAndReset()
	testutil.AssertRepoUnchanged(t, repo, before)
	if res.HeadOID != wantHEAD || res.BaseOID != wantHEAD || res.Branch != "v4" || res.BaseState != BaseResolved {
		t.Fatalf("unexpected header: %+v", res)
	}
	if len(calls) != 4 {
		t.Fatalf("expected 4 git calls on clean HEAD==v4, got %d: %v", len(calls), calls)
	}
	for _, c := range calls {
		if strings.Contains(c, "rev-parse") || strings.Contains(c, "ls-tree") {
			t.Errorf("unexpected git subcommand in call %q", c)
		}
	}
	if !maps.Equal(res.B.Entries(), res.H.Entries()) || len(DiffTree(res.B, res.W)) != 0 {
		t.Fatalf("expected B == H == W on clean v4")
	}

	// Case 2: Staged change on HEAD == v4 still uses 0 ls-tree and keeps B == H == ls-tree HEAD.
	writeFile(t, filepath.Join(repo, "staged.go"), []byte("package a\n"), 0o644)
	mustGit(t, repo, "add", "staged.go")
	beforeStaged := testutil.SnapshotDir(t, repo)
	counter.WithPATH(t, func() {
		res, err = Probe(info, Options{TargetRef: "v4"})
	})
	if err != nil {
		t.Fatalf("Probe(staged HEAD==v4) failed: %v", err)
	}
	calls = counter.ReadAndReset()
	testutil.AssertRepoUnchanged(t, repo, beforeStaged)
	if len(calls) != 4 {
		t.Fatalf("expected 4 calls for staged-only HEAD==v4, got %d: %v", len(calls), calls)
	}
	wantTree := lsTreeTruth(t, repo, "HEAD")
	if !maps.Equal(res.H.Entries(), wantTree) || !maps.Equal(res.B.Entries(), wantTree) {
		t.Fatalf("B/H mismatch with ls-tree HEAD on staged HEAD==v4: B=%v H=%v want=%v", res.B.Entries(), res.H.Entries(), wantTree)
	}
	if diffs := DiffTree(res.H, res.W); len(diffs) != 1 || diffs[0].Path != "staged.go" {
		t.Fatalf("expected staged.go in DiffTree(H,W), got %+v", diffs)
	}
}

func TestGitCallBudgetAndO1Scaling(t *testing.T) {
	// 1,000 managed files verifies O(1) scaling count(1) == count(1000) == 5 quickly inside smoke/release.
	repo := filepath.Join(t.TempDir(), "synth-1k")
	testutil.BuildSynthRepo(t, repo, 20, 50) // 1,000 .go files
	info, err := DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	counter := testutil.NewGitCallCounter(t)

	// 1) Clean branch: 4 calls (<= 5), zero writes.
	beforeClean := testutil.SnapshotDir(t, repo)
	var resClean ProbeResult
	counter.WithPATH(t, func() {
		resClean, err = Probe(info, Options{TargetRef: "v4", ManagedPrefixes: []string{"pkg"}})
	})
	if err != nil {
		t.Fatalf("Probe(clean) failed: %v", err)
	}
	cleanCalls := counter.ReadAndReset()
	testutil.AssertRepoUnchanged(t, repo, beforeClean)
	if len(cleanCalls) != 4 {
		t.Fatalf("clean git calls = %d, want 4: %v", len(cleanCalls), cleanCalls)
	}
	if len(DiffTree(resClean.B, resClean.W)) != 1 {
		t.Fatalf("expected 1 committed diff on clean branch, got %d", len(DiffTree(resClean.B, resClean.W)))
	}

	// 2) Dirty 1 tracked + 1 untracked in existing managed dir: 5 calls (<= 5), zero writes.
	writeFile(t, filepath.Join(repo, "pkg", "m001", "f001.go"), []byte("package m001\n// dirty\n"), 0o644)
	writeFile(t, filepath.Join(repo, "pkg", "m002", "u000.go"), []byte("package m002\n"), 0o644)
	before1 := testutil.SnapshotDir(t, repo)
	var res1 ProbeResult
	counter.WithPATH(t, func() {
		res1, err = Probe(info, Options{TargetRef: "v4", ManagedPrefixes: []string{"pkg"}})
	})
	if err != nil {
		t.Fatalf("Probe(dirty 1) failed: %v", err)
	}
	calls1 := counter.ReadAndReset()
	testutil.AssertRepoUnchanged(t, repo, before1)
	if len(calls1) != 5 {
		t.Fatalf("dirty(1) git calls = %d, want 5: %v", len(calls1), calls1)
	}
	if len(DiffTree(res1.B, res1.W)) != 3 {
		t.Fatalf("expected 3 diffs for dirty(1), got %d", len(DiffTree(res1.B, res1.W)))
	}

	// 3) Scale to 1,000 dirty/untracked files (500 modified + 500 untracked): calls STILL == 5 (delta == 0)!
	for i := 0; i < 500; i++ {
		d := i / 25
		f := i % 25
		writeFile(t, filepath.Join(repo, "pkg", fmt.Sprintf("m%03d", d), fmt.Sprintf("f%03d.go", f)),
			[]byte(fmt.Sprintf("package m%03d\n// mod %d\n", d, i)), 0o644)
		writeFile(t, filepath.Join(repo, "pkg", fmt.Sprintf("m%03d", d), fmt.Sprintf("u%03d.go", f)),
			[]byte(fmt.Sprintf("package m%03d\n// new %d\n", d, i)), 0o644)
	}
	before1000 := testutil.SnapshotDir(t, repo)
	var res1000 ProbeResult
	counter.WithPATH(t, func() {
		res1000, err = Probe(info, Options{TargetRef: "v4", ManagedPrefixes: []string{"pkg"}})
	})
	if err != nil {
		t.Fatalf("Probe(dirty 1000) failed: %v", err)
	}
	calls1000 := counter.ReadAndReset()
	testutil.AssertRepoUnchanged(t, repo, before1000)
	if len(calls1000) != len(calls1) || len(calls1000) != 5 {
		t.Fatalf("O(1) scaling violated: count(1)=%d count(1000)=%d calls=%v", len(calls1), len(calls1000), calls1000)
	}
	if len(DiffTree(res1000.B, res1000.W)) < 1000 {
		t.Fatalf("expected >= 1000 diffs in B..W, got %d", len(DiffTree(res1000.B, res1000.W)))
	}

	// 4) All-combination extreme upper bound: criss-cross multi-base + folded untracked dir + dirty regular file + modified .mdf/config.yaml -> 8 <= 8 calls!
	extreme := initRepo(t)
	writeFile(t, filepath.Join(extreme, ".mdf", "config.yaml"), []byte("trunk: v4\n"), 0o644)
	mustGit(t, extreme, "add", ".")
	mustGit(t, extreme, "commit", "-m", "root")
	mustGit(t, extreme, "checkout", "-b", "side")
	writeFile(t, filepath.Join(extreme, "side.go"), []byte("package side\n"), 0o644)
	mustGit(t, extreme, "add", ".")
	mustGit(t, extreme, "commit", "-m", "side-1")
	side1 := strings.TrimSpace(mustGit(t, extreme, "rev-parse", "HEAD"))
	mustGit(t, extreme, "checkout", "v4")
	writeFile(t, filepath.Join(extreme, "v4.go"), []byte("package v4\n"), 0o644)
	mustGit(t, extreme, "add", ".")
	mustGit(t, extreme, "commit", "-m", "v4-1")
	v41 := strings.TrimSpace(mustGit(t, extreme, "rev-parse", "HEAD"))
	mustGit(t, extreme, "merge", "--no-ff", "-m", "m-v4", side1)
	mustGit(t, extreme, "checkout", "side")
	mustGit(t, extreme, "merge", "--no-ff", "-m", "m-side", v41)
	// Modify .mdf/config.yaml (triggers cat-file --batch) + add folded untracked dir pkg/newmod/a.go (triggers ls-files --others + hash-object)
	writeFile(t, filepath.Join(extreme, ".mdf", "config.yaml"), []byte("trunk: v4\nmerge_mode: local\n"), 0o644)
	writeFile(t, filepath.Join(extreme, "pkg", "newmod", "a.go"), []byte("package newmod\n"), 0o644)

	extInfo, err := DiscoverRepo(extreme)
	if err != nil {
		t.Fatal(err)
	}
	beforeExt := testutil.SnapshotDir(t, extreme)
	var resExt ProbeResult
	counter.WithPATH(t, func() {
		resExt, err = Probe(extInfo, Options{
			TargetRef:       "v4",
			ManagedPrefixes: []string{"pkg"},
			HistoryPaths:    []string{".mdf/config.yaml"},
		})
	})
	if err != nil {
		t.Fatalf("Probe(extreme) failed: %v", err)
	}
	extCalls := counter.ReadAndReset()
	testutil.AssertRepoUnchanged(t, extreme, beforeExt)
	if len(extCalls) != 8 {
		t.Fatalf("extreme upper bound git calls = %d, want 8: %v", len(extCalls), extCalls)
	}
	if len(resExt.MergeBases) != 2 || string(resExt.HistoryBlobs["B:.mdf/config.yaml"]) != "trunk: v4\n" {
		t.Fatalf("unexpected extreme result: bases=%v history=%q", resExt.MergeBases, resExt.HistoryBlobs)
	}
}

func TestGitModesNestedAttrsAndSubmodules(t *testing.T) {
	// 1) Nested .gitattributes + .git/info/attributes + core.safecrlf=true + control char & quote filenames + symlink.
	repo := initRepo(t)
	mustGit(t, repo, "config", "--local", "core.safecrlf", "true")
	writeFile(t, filepath.Join(repo, ".gitattributes"), []byte("*.dat text eol=lf\n"), 0o644)
	writeFile(t, filepath.Join(repo, "sub", ".gitattributes"), []byte("*.dat -text\n"), 0o644)
	writeFile(t, filepath.Join(repo, ".git", "info", "attributes"), []byte("*.raw -text\n"), 0o644)
	writeFile(t, filepath.Join(repo, "f2d"), []byte("originally a file\n"), 0o644)
	mustGit(t, repo, "add", ".gitattributes", "sub/.gitattributes", "f2d")
	mustGit(t, repo, "commit", "-m", "attrs")

	crlf := []byte("alpha\r\nbeta\r\n")
	lf := []byte("alpha\nbeta\n")
	specialQuote := `sub/space "quote".dat`
	specialCtrl := "sub/a\x01b.dat"
	writeFile(t, filepath.Join(repo, "root.dat"), crlf, 0o644)
	writeFile(t, filepath.Join(repo, "sub", "x.dat"), crlf, 0o644)
	writeFile(t, filepath.Join(repo, "info.raw"), crlf, 0o644)
	writeFile(t, filepath.Join(repo, filepath.FromSlash(specialQuote)), crlf, 0o644)
	writeFile(t, filepath.Join(repo, filepath.FromSlash(specialCtrl)), crlf, 0o644)
	if err := os.Symlink("nonexistent-target", filepath.Join(repo, "dangling.link")); err != nil {
		t.Fatal(err)
	}
	// File -> Dir replacement (Helium suggestion #2): remove tracked file f2d and create dir f2d/inner.txt.
	if err := os.Remove(filepath.Join(repo, "f2d")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "f2d", "inner.txt"), []byte("inside replaced dir\n"), 0o644)

	info, err := DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	before := testutil.SnapshotDir(t, repo)
	res, err := Probe(info, Options{TargetRef: "v4", ManagedPrefixes: []string{"sub", "f2d"}})
	if err != nil {
		t.Fatalf("Probe(attrs) failed: %v", err)
	}
	testutil.AssertRepoUnchanged(t, repo, before)

	wantLF := gitBlobSHA1(lf)
	wantCRLF := gitBlobSHA1(crlf)
	for path, wantOID := range map[string]string{
		"root.dat":      wantLF,
		"sub/x.dat":     wantCRLF,
		"info.raw":      wantCRLF,
		specialQuote:    wantCRLF,
		specialCtrl:     wantCRLF,
		"dangling.link": gitBlobSHA1([]byte("nonexistent-target")),
	} {
		got, ok := res.W.Get(path)
		if !ok || got.OID != wantOID {
			t.Errorf("W[%q] = (%+v, %v), want OID %s", path, got, ok, wantOID)
		}
	}
	if _, ok := res.W.Get("f2d"); ok {
		t.Errorf("expected replaced file f2d removed from W")
	}
	if got, ok := res.W.Get("f2d/inner.txt"); !ok || got.OID != gitBlobSHA1([]byte("inside replaced dir\n")) {
		t.Errorf("expected File->Dir replacement f2d/inner.txt in W, got (%+v, %v)", got, ok)
	}

	// 2) core.fileMode=false (tracked + untracked chmod +x stay 100644) + nested git repo trailing '/'.
	repoMode := initRepo(t)
	writeFile(t, filepath.Join(repoMode, "tracked.sh"), []byte("#!/bin/sh\necho v1\n"), 0o644)
	mustGit(t, repoMode, "add", "tracked.sh")
	mustGit(t, repoMode, "commit", "-m", "base")
	mustGit(t, repoMode, "config", "--local", "core.fileMode", "false")
	writeFile(t, filepath.Join(repoMode, "tracked.sh"), []byte("#!/bin/sh\necho v2\n"), 0o755)
	_ = os.Chmod(filepath.Join(repoMode, "tracked.sh"), 0o755)
	writeFile(t, filepath.Join(repoMode, "pkg", "untracked.sh"), []byte("#!/bin/sh\necho u\n"), 0o755)
	_ = os.Chmod(filepath.Join(repoMode, "pkg", "untracked.sh"), 0o755)

	nested := filepath.Join(repoMode, "pkg", "subrepo")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, nested, "init", "-b", "v4")
	mustGit(t, nested, "config", "--local", "user.name", "T")
	mustGit(t, nested, "config", "--local", "user.email", "t@e.invalid")
	mustGit(t, nested, "config", "--local", "commit.gpgsign", "false")
	writeFile(t, filepath.Join(nested, "inner.go"), []byte("package inner\n"), 0o644)
	mustGit(t, nested, "add", ".")
	mustGit(t, nested, "commit", "-m", "inner")
	wantNestedOID := strings.TrimSpace(mustGit(t, nested, "rev-parse", "HEAD"))

	modeInfo, err := DiscoverRepo(repoMode)
	if err != nil {
		t.Fatal(err)
	}
	resMode, err := Probe(modeInfo, Options{TargetRef: "v4", ManagedPrefixes: []string{"pkg"}})
	if err != nil {
		t.Fatalf("Probe(fileMode=false) failed: %v", err)
	}
	if e, ok := resMode.W.Get("tracked.sh"); !ok || e.Mode != "100644" {
		t.Errorf("tracked.sh mode = %+v, want 100644", e)
	}
	if e, ok := resMode.W.Get("pkg/untracked.sh"); !ok || e.Mode != "100644" {
		t.Errorf("pkg/untracked.sh mode = %+v, want 100644", e)
	}
	if e, ok := resMode.W.Get("pkg/subrepo"); !ok || e.Mode != "160000" || e.OID != wantNestedOID {
		t.Errorf("pkg/subrepo = (%+v, %v), want 160000 %s", e, ok, wantNestedOID)
	}

	// 3) Submodule ignore=all override + SubmoduleDirty + uninitialized submodule fallback.
	subSrc := initRepo(t)
	writeFile(t, filepath.Join(subSrc, "lib.go"), []byte("package lib // v1\n"), 0o644)
	mustGit(t, subSrc, "add", ".")
	mustGit(t, subSrc, "commit", "-m", "c1")
	c1 := strings.TrimSpace(mustGit(t, subSrc, "rev-parse", "HEAD"))
	writeFile(t, filepath.Join(subSrc, "lib.go"), []byte("package lib // v2\n"), 0o644)
	mustGit(t, subSrc, "add", ".")
	mustGit(t, subSrc, "commit", "-m", "c2")
	c2 := strings.TrimSpace(mustGit(t, subSrc, "rev-parse", "HEAD"))

	parent := initRepo(t)
	mustGit(t, parent, "-c", "protocol.file.allow=always", "submodule", "add", subSrc, "sub")
	mustGit(t, parent, "-C", "sub", "checkout", c1)
	mustGit(t, parent, "add", ".")
	mustGit(t, parent, "commit", "-m", "base sub@c1")
	mustGit(t, parent, "checkout", "-b", "feat/sub")
	mustGit(t, parent, "-C", "sub", "checkout", c2)
	mustGit(t, parent, "add", "sub")
	mustGit(t, parent, "commit", "-m", "bump sub@c2")
	mustGit(t, parent, "config", "--local", "diff.ignoreSubmodules", "all")
	mustGit(t, parent, "config", "--local", "submodule.sub.ignore", "all")
	writeFile(t, filepath.Join(parent, "sub", "dirty.txt"), []byte("dirty\n"), 0o644)

	parentInfo, err := DiscoverRepo(parent)
	if err != nil {
		t.Fatal(err)
	}
	resSub, err := Probe(parentInfo, Options{TargetRef: "v4"})
	if err != nil {
		t.Fatalf("Probe(submodule) failed: %v", err)
	}
	bSub, _ := resSub.B.Get("sub")
	hSub, _ := resSub.H.Get("sub")
	wSub, _ := resSub.W.Get("sub")
	if bSub.Mode != "160000" || bSub.OID != c1 || hSub.OID != c2 || wSub.OID != c2 || !wSub.SubmoduleDirty {
		t.Fatalf("submodule entries mismatch: B=%+v H=%+v W=%+v", bSub, hSub, wSub)
	}
	// Uninitialized submodule preserves fallback OID safely.
	if got := resolveSubmoduleHEAD(filepath.Join(parent, "missing-sub"), c1); got != c1 {
		t.Errorf("uninitialized submodule fallback = %q, want %q", got, c1)
	}
}

func TestGitIntentToAddAndStagedCancellation(t *testing.T) {
	// 1) git add -N across 3 states + committed 0-byte file deleted on disk.
	repo := initRepo(t)
	writeFile(t, filepath.Join(repo, "tracked.txt"), []byte("base\n"), 0o644)
	writeFile(t, filepath.Join(repo, "committed_empty_deleted.txt"), nil, 0o644)
	mustGit(t, repo, "add", ".")
	mustGit(t, repo, "commit", "-m", "base")

	_ = os.Remove(filepath.Join(repo, "committed_empty_deleted.txt"))
	writeFile(t, filepath.Join(repo, "nonempty.txt"), []byte("hello\n"), 0o644)
	writeFile(t, filepath.Join(repo, "empty.txt"), nil, 0o644)
	writeFile(t, filepath.Join(repo, "deleted_after_intent.txt"), []byte("gone\n"), 0o644)
	mustGit(t, repo, "add", "-N", "nonempty.txt", "empty.txt", "deleted_after_intent.txt")
	_ = os.Remove(filepath.Join(repo, "deleted_after_intent.txt"))

	info, err := DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	before := testutil.SnapshotDir(t, repo)
	res, err := Probe(info, Options{TargetRef: "v4"})
	if err != nil {
		t.Fatalf("Probe(intent-to-add) failed: %v", err)
	}
	testutil.AssertRepoUnchanged(t, repo, before)

	wantHead := lsTreeTruth(t, repo, "HEAD")
	if !maps.Equal(res.H.Entries(), wantHead) {
		t.Fatalf("H mismatch with ls-tree HEAD:\ngot:  %v\nwant: %v", res.H.Entries(), wantHead)
	}
	if !maps.Equal(res.B.Entries(), wantHead) {
		t.Fatalf("B mismatch with ls-tree HEAD when B==HEAD:\ngot:  %v\nwant: %v", res.B.Entries(), wantHead)
	}
	if e, ok := res.W.Get("nonempty.txt"); !ok || e.OID != gitBlobSHA1([]byte("hello\n")) {
		t.Errorf("W[nonempty.txt] = (%+v, %v)", e, ok)
	}
	if e, ok := res.W.Get("empty.txt"); !ok || e.OID != emptyBlobOID {
		t.Errorf("W[empty.txt] = (%+v, %v)", e, ok)
	}
	if _, ok := res.W.Get("deleted_after_intent.txt"); ok {
		t.Errorf("expected deleted_after_intent.txt absent from W")
	}
	if _, ok := res.W.Get("committed_empty_deleted.txt"); ok {
		t.Errorf("expected committed_empty_deleted.txt absent from W")
	}

	// 2) Staged cancellation across edit revert, new-staged rm, and branch-committed revert to B.
	cancel := initRepo(t)
	writeFile(t, filepath.Join(cancel, "a.txt"), []byte("v1\n"), 0o644)
	mustGit(t, cancel, "add", ".")
	mustGit(t, cancel, "commit", "-m", "v4 base")
	mustGit(t, cancel, "checkout", "-b", "feat/cancel")
	writeFile(t, filepath.Join(cancel, "b_committed.txt"), []byte("branch\n"), 0o644)
	mustGit(t, cancel, "add", ".")
	mustGit(t, cancel, "commit", "-m", "add b_committed")

	writeFile(t, filepath.Join(cancel, "a.txt"), []byte("staged-edit\n"), 0o644)
	writeFile(t, filepath.Join(cancel, "new_staged.txt"), []byte("staged-new\n"), 0o644)
	mustGit(t, cancel, "add", "a.txt", "new_staged.txt")
	writeFile(t, filepath.Join(cancel, "a.txt"), []byte("v1\n"), 0o644)
	_ = os.Remove(filepath.Join(cancel, "new_staged.txt"))
	_ = os.Remove(filepath.Join(cancel, "b_committed.txt"))

	cInfo, err := DiscoverRepo(cancel)
	if err != nil {
		t.Fatal(err)
	}
	cRes, err := Probe(cInfo, Options{TargetRef: "v4"})
	if err != nil {
		t.Fatalf("Probe(cancel) failed: %v", err)
	}
	if diffBW := DiffTree(cRes.B, cRes.W); len(diffBW) != 0 {
		t.Fatalf("expected empty DiffTree(B,W) after cancellation, got %+v", diffBW)
	}
	if diffBH := DiffTree(cRes.B, cRes.H); len(diffBH) != 1 || diffBH[0].Path != "b_committed.txt" {
		t.Fatalf("expected b_committed.txt in DiffTree(B,H), got %+v", diffBH)
	}
	if diffHW := DiffTree(cRes.H, cRes.W); len(diffHW) != 1 || diffHW[0].Path != "b_committed.txt" {
		t.Fatalf("expected W!=H preserved on b_committed.txt, got %+v", diffHW)
	}
}

func TestGitIntentToAddDeletedOnFeatureBranchDoesNotPolluteBase(t *testing.T) {
	// B1 regression: B != HEAD, git add -N + rm for (a) brand-new ghost.go and (b) deleted_from_b.go
	// which existed in B, was deleted in a commit on the feature branch, then add -N + rm.
	repo := initRepo(t)
	writeFile(t, filepath.Join(repo, "base.go"), []byte("package p\n"), 0o644)
	writeFile(t, filepath.Join(repo, "deleted_from_b.go"), []byte("package p\n// was in B\n"), 0o644)
	mustGit(t, repo, "add", ".")
	mustGit(t, repo, "commit", "-m", "base")

	mustGit(t, repo, "checkout", "-b", "feat/b1-ghost")
	writeFile(t, filepath.Join(repo, "feat.go"), []byte("package p\n"), 0o644)
	mustGit(t, repo, "rm", "deleted_from_b.go")
	mustGit(t, repo, "add", "feat.go")
	mustGit(t, repo, "commit", "-m", "feat commit")

	writeFile(t, filepath.Join(repo, "ghost.go"), []byte("package p\n"), 0o644)
	writeFile(t, filepath.Join(repo, "deleted_from_b.go"), []byte("package p\n"), 0o644)
	mustGit(t, repo, "add", "-N", "ghost.go", "deleted_from_b.go")
	if err := os.Remove(filepath.Join(repo, "ghost.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo, "deleted_from_b.go")); err != nil {
		t.Fatal(err)
	}

	info, err := DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	before := testutil.SnapshotDir(t, repo)
	res, err := Probe(info, Options{TargetRef: "v4"})
	if err != nil {
		t.Fatalf("Probe failed: %v", err)
	}
	testutil.AssertRepoUnchanged(t, repo, before)

	if res.BaseOID == res.HeadOID {
		t.Fatalf("expected B != HEAD")
	}
	wantB := lsTreeTruth(t, repo, "v4")
	wantH := lsTreeTruth(t, repo, "HEAD")
	if !maps.Equal(res.B.Entries(), wantB) {
		t.Fatalf("B polluted vs ls-tree v4:\ngot:  %v\nwant: %v", res.B.Entries(), wantB)
	}
	if !maps.Equal(res.H.Entries(), wantH) {
		t.Fatalf("H mismatch vs ls-tree HEAD:\ngot:  %v\nwant: %v", res.H.Entries(), wantH)
	}
	if _, ok := res.W.Get("ghost.go"); ok {
		t.Errorf("ghost.go must not exist in W")
	}
	if _, ok := res.W.Get("deleted_from_b.go"); ok {
		t.Errorf("deleted_from_b.go must not exist in W")
	}
	for _, d := range DiffTree(res.B, res.W) {
		if d.Path == "ghost.go" {
			t.Errorf("ghost.go must not appear in DiffTree(B, W): %+v", d)
		}
	}
}

func TestGitWorktreeConfigRequiresExtension(t *testing.T) {
	// S1 regression: config.worktree must only apply when extensions.worktreeConfig = true.
	repo := initRepo(t)
	mustGit(t, repo, "config", "--local", "core.fileMode", "true")
	writeFile(t, filepath.Join(repo, "base.txt"), []byte("x\n"), 0o644)
	mustGit(t, repo, "add", ".")
	mustGit(t, repo, "commit", "-m", "base")

	writeFile(t, filepath.Join(repo, ".git", "config.worktree"), []byte("[core]\n\tfilemode = false\n"), 0o644)
	execPath := filepath.Join(repo, "run.sh")
	writeFile(t, execPath, []byte("#!/bin/sh\necho hi\n"), 0o755)
	_ = os.Chmod(execPath, 0o755)

	info, err := DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	res1, err := Probe(info, Options{TargetRef: "v4"})
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := res1.W.Get("run.sh"); !ok || e.Mode != "100755" {
		t.Errorf("without extensions.worktreeConfig, W[run.sh].Mode = %q, want 100755", e.Mode)
	}

	// Now enable extensions.worktreeConfig = true -> config.worktree takes effect.
	mustGit(t, repo, "config", "--local", "extensions.worktreeConfig", "true")
	res2, err := Probe(info, Options{TargetRef: "v4"})
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := res2.W.Get("run.sh"); !ok || e.Mode != "100644" {
		t.Errorf("with extensions.worktreeConfig=true, W[run.sh].Mode = %q, want 100644", e.Mode)
	}
}

func TestGitFoldedUntrackedDirNarrowing(t *testing.T) {
	repo := initRepo(t)
	writeFile(t, filepath.Join(repo, ".gitignore"), []byte("*.ignored\n"), 0o644)
	mustGit(t, repo, "add", ".gitignore")
	mustGit(t, repo, "commit", "-m", "base")

	writeFile(t, filepath.Join(repo, "parent", "src", "app.go"), []byte("package src\n"), 0o644)
	writeFile(t, filepath.Join(repo, "parent", "src", "skip.ignored"), []byte("ignored\n"), 0o644)
	writeFile(t, filepath.Join(repo, "parent", "unmanaged_big", "blob.bin"), []byte("huge\n"), 0o644)

	info, err := DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	counter := testutil.NewGitCallCounter(t)
	var res ProbeResult
	counter.WithPATH(t, func() {
		res, err = Probe(info, Options{TargetRef: "v4", ManagedPrefixes: []string{"parent/src"}})
	})
	if err != nil {
		t.Fatalf("Probe(folded) failed: %v", err)
	}
	calls := counter.ReadAndReset()
	foundNarrow := false
	for _, c := range calls {
		if strings.Contains(c, "ls-files --others") {
			if !strings.HasSuffix(c, "-- parent/src") {
				t.Errorf("expected narrowed ls-files --others -- parent/src, got %q", c)
			}
			foundNarrow = true
		}
	}
	if !foundNarrow {
		t.Fatalf("expected ls-files --others call, got %v", calls)
	}
	if _, ok := res.W.Get("parent/src/app.go"); !ok {
		t.Errorf("expected parent/src/app.go in W")
	}
	if _, ok := res.W.Get("parent/src/skip.ignored"); ok {
		t.Errorf("ignored file must not appear in W")
	}
	if _, ok := res.W.Get("parent/unmanaged_big/blob.bin"); ok {
		t.Errorf("unmanaged_big must not be scanned into W")
	}
}

func TestGitBoundaryTopologiesAndPairedNegatives(t *testing.T) {
	// 1) Unborn empty repo.
	unborn := initRepo(t)
	uInfo, err := DiscoverRepo(unborn)
	if err != nil {
		t.Fatal(err)
	}
	uRes, err := Probe(uInfo, Options{TargetRef: "v4"})
	if err != nil || !uRes.Unborn || uRes.BaseState != BaseUnborn || uRes.B.Len() != 0 || uRes.H.Len() != 0 {
		t.Fatalf("unborn probe = (%+v, %v)", uRes, err)
	}

	// 2) Missing <target> ref.
	miss := initRepo(t)
	writeFile(t, filepath.Join(miss, "a.txt"), []byte("a\n"), 0o644)
	mustGit(t, miss, "add", ".")
	mustGit(t, miss, "commit", "-m", "init")
	mInfo, _ := DiscoverRepo(miss)
	mRes, err := Probe(mInfo, Options{TargetRef: "nonexistent-trunk"})
	if err != nil || mRes.BaseState != BaseTargetMissing || mRes.BaseOID != "" || mRes.B.Len() != 0 {
		t.Fatalf("missing target probe = (%+v, %v)", mRes, err)
	}

	// 3) Disjoint non-shallow orphan branch.
	orphan := initRepo(t)
	writeFile(t, filepath.Join(orphan, "a.txt"), []byte("a\n"), 0o644)
	mustGit(t, orphan, "add", ".")
	mustGit(t, orphan, "commit", "-m", "v4")
	mustGit(t, orphan, "checkout", "--orphan", "disconnected")
	writeFile(t, filepath.Join(orphan, "b.txt"), []byte("b\n"), 0o644)
	mustGit(t, orphan, "add", ".")
	mustGit(t, orphan, "commit", "-m", "orphan")
	oInfo, _ := DiscoverRepo(orphan)
	oRes, err := Probe(oInfo, Options{TargetRef: "v4"})
	if err != nil || oRes.BaseState != BaseDisjoint || oRes.B.Len() != 0 {
		t.Fatalf("disjoint orphan probe = (%+v, %v)", oRes, err)
	}

	// 4) Shallow clone missing merge-base -> ERR_SHALLOW_HISTORY + zero writes + paired recovery after --unshallow.
	origin := initRepo(t)
	writeFile(t, filepath.Join(origin, "f.txt"), []byte("0\n"), 0o644)
	mustGit(t, origin, "add", ".")
	mustGit(t, origin, "commit", "-m", "root")
	mustGit(t, origin, "checkout", "-b", "feat")
	for i := 1; i <= 3; i++ {
		writeFile(t, filepath.Join(origin, "f.txt"), []byte(fmt.Sprintf("feat-%d\n", i)), 0o644)
		mustGit(t, origin, "commit", "-am", fmt.Sprintf("f%d", i))
	}
	mustGit(t, origin, "checkout", "v4")
	for i := 1; i <= 3; i++ {
		writeFile(t, filepath.Join(origin, "v.txt"), []byte(fmt.Sprintf("v4-%d\n", i)), 0o644)
		mustGit(t, origin, "add", ".")
		mustGit(t, origin, "commit", "-m", fmt.Sprintf("v%d", i))
	}
	shallow := filepath.Join(t.TempDir(), "shallow-clone")
	mustGit(t, filepath.Dir(shallow), "clone", "--depth=1", "--no-single-branch", "file://"+origin, shallow)
	mustGit(t, shallow, "config", "--local", "core.fsmonitor", "false")
	mustGit(t, shallow, "checkout", "feat")

	sInfo, err := DiscoverRepo(shallow)
	if err != nil || !sInfo.IsShallow {
		t.Fatalf("expected shallow repo, info=%+v err=%v", sInfo, err)
	}
	beforeShallow := testutil.SnapshotDir(t, shallow)
	_, err = Probe(sInfo, Options{TargetRef: "origin/v4"})
	testutil.AssertErrCode(t, err, errcode.ErrShallowHistory)
	testutil.AssertRepoUnchanged(t, shallow, beforeShallow)

	// Shallow clone with reachable common ancestor (HEAD == origin/feat) succeeds.
	okShallow, err := Probe(sInfo, Options{TargetRef: "origin/feat"})
	if err != nil || okShallow.BaseState != BaseResolved {
		t.Fatalf("reachable shallow probe failed: (%+v, %v)", okShallow, err)
	}

	// Paired recovery: unshallow restores merge-base resolution against origin/v4.
	mustGit(t, shallow, "fetch", "--unshallow")
	sInfo2, err := DiscoverRepo(shallow)
	if err != nil || sInfo2.IsShallow {
		t.Fatalf("expected non-shallow after --unshallow, info=%+v err=%v", sInfo2, err)
	}
	recShallow, err := Probe(sInfo2, Options{TargetRef: "origin/v4"})
	if err != nil || recShallow.BaseState != BaseResolved {
		t.Fatalf("recovery after unshallow failed: (%+v, %v)", recShallow, err)
	}

	// 5) Unresolved merge conflict -> ERR_MERGE_CONFLICT + zero writes + paired recovery.
	conf := initRepo(t)
	writeFile(t, filepath.Join(conf, "c.txt"), []byte("base\n"), 0o644)
	mustGit(t, conf, "add", ".")
	mustGit(t, conf, "commit", "-m", "base")
	mustGit(t, conf, "checkout", "-b", "branch-a")
	writeFile(t, filepath.Join(conf, "c.txt"), []byte("ours\n"), 0o644)
	mustGit(t, conf, "commit", "-am", "ours")
	mustGit(t, conf, "checkout", "v4")
	writeFile(t, filepath.Join(conf, "c.txt"), []byte("theirs\n"), 0o644)
	mustGit(t, conf, "commit", "-am", "theirs")
	mustGit(t, conf, "checkout", "branch-a")
	cmd := exec.Command("git", "merge", "v4")
	cmd.Dir = conf
	_ = cmd.Run() // Expected merge conflict exit code 1.

	confInfo, err := DiscoverRepo(conf)
	if err != nil {
		t.Fatal(err)
	}
	beforeConf := testutil.SnapshotDir(t, conf)
	_, err = Probe(confInfo, Options{TargetRef: "v4"})
	testutil.AssertErrCode(t, err, errcode.ErrMergeConflict)
	testutil.AssertRepoUnchanged(t, conf, beforeConf)

	// Paired recovery: resolve conflict and probe succeeds.
	mustGit(t, conf, "checkout", "--ours", "c.txt")
	mustGit(t, conf, "add", "c.txt")
	recConf, err := Probe(confInfo, Options{TargetRef: "v4"})
	if err != nil || recConf.BaseState != BaseResolved {
		t.Fatalf("recovery after conflict resolution failed: (%+v, %v)", recConf, err)
	}
}

type fakeRunner struct {
	runFn func(dir string, stdin []byte, args ...string) (GitResult, error)
}

func (f fakeRunner) Run(dir string, stdin []byte, args ...string) (GitResult, error) {
	return f.runFn(dir, stdin, args...)
}

func (f fakeRunner) RunStream(dir string, args []string, parse func(r io.Reader) error) (int, []byte, error) {
	res, err := f.runFn(dir, nil, args...)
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

func TestParseHelpersAndRunnerErrorPaths(t *testing.T) {
	// Git C-style quoting (including control byte < 0x20 and 0x7f).
	if got := quoteGitStdinPath("plain/path.go"); got != "plain/path.go" {
		t.Errorf("plain path quoted unexpectedly: %q", got)
	}
	gotQuoted := quoteGitStdinPath("a\"b\\c\x01\x7f\a\b\f\n\r\t\v")
	wantQuoted := `"a\"b\\c\001\177\a\b\f\n\r\t\v"`
	if gotQuoted != wantQuoted {
		t.Errorf("quoteGitStdinPath = %q, want %q", gotQuoted, wantQuoted)
	}

	// Strict cat-file --batch binary framing (payload containing "HEAD:x missing\n" must not fool parser).
	trickPayload := []byte("HEAD:a missing\nsecond line\n")
	sha := strings.Repeat("a", 40)
	var batchBuf bytes.Buffer
	fmt.Fprintf(&batchBuf, "%s blob %d\n%s\nHEAD:b missing\n", sha, len(trickPayload), trickPayload)
	items, err := parseCatFileBatch(&batchBuf, []string{"HEAD:a", "HEAD:b"})
	if err != nil {
		t.Fatalf("parseCatFileBatch failed: %v", err)
	}
	if items["HEAD:a"].Missing || !bytes.Equal(items["HEAD:a"].Data, trickPayload) || !items["HEAD:b"].Missing {
		t.Fatalf("unexpected cat-file batch items: %+v", items)
	}

	// Malformed parser error cases.
	for _, badBatch := range []string{"", "bad-header\n", sha + " blob notanint\n", sha + " blob 10\nshort", sha + " blob 2\nabX"} {
		_, err := parseCatFileBatch(strings.NewReader(badBatch), []string{"q"})
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
	}
	if _, err := parseStatusV2(bytes.NewReader([]byte("1 bad\x00"))); err == nil {
		t.Error("expected error for malformed status 1 record")
	}
	if _, err := parseStatusV2(bytes.NewReader([]byte("u bad\x00"))); err == nil {
		t.Error("expected error for malformed status u record")
	}
	for _, badStage := range []string{"no-tab\x00", "nospace\tpath\x00", "100644 onespace\tpath\x00"} {
		if _, _, err := parseLsFilesStage(bytes.NewReader([]byte(badStage))); err == nil {
			t.Errorf("expected error for malformed ls-files --stage %q", badStage)
		}
	}
	for _, badDiff := range []string{"nocolon\x00", ":a b\x00", ":100644 100644 " + sha + " " + sha + " M\x00"} {
		if _, err := parseDiffRaw(bytes.NewReader([]byte(badDiff))); err == nil {
			t.Errorf("expected error for malformed diff --raw %q", badDiff)
		}
	}
	for _, badTree := range []string{"no-tab\x00", "100644 blob\tpath\x00"} {
		if _, err := parseLsTree(bytes.NewReader([]byte(badTree))); err == nil {
			t.Errorf("expected error for malformed ls-tree %q", badTree)
		}
	}

	// Effective core.fileMode precedence: config.worktree is ignored unless extensions.worktreeConfig=true.
	cfgDir := t.TempDir()
	wtGitDir := filepath.Join(cfgDir, "worktrees", "wt1")
	writeFile(t, filepath.Join(cfgDir, "config"), []byte("[core]\n\tfilemode = false # comment\n"), 0o644)
	writeFile(t, filepath.Join(wtGitDir, "config.worktree"), []byte("[core]\n\tfilemode = true ; override\n"), 0o644)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(cfgDir, "missing-global"))
	if readEffectiveFileMode(RepoInfo{CommonDir: cfgDir, GitDir: wtGitDir}) {
		t.Errorf("config.worktree must be ignored when extensions.worktreeConfig is not enabled")
	}
	writeFile(t, filepath.Join(cfgDir, "config"), []byte("[core]\n\tfilemode = false # comment\n[extensions]\n\tworktreeConfig = true\n"), 0o644)
	if !readEffectiveFileMode(RepoInfo{CommonDir: cfgDir, GitDir: wtGitDir}) {
		t.Errorf("expected config.worktree filemode=true to override CommonDir/config false when extensions.worktreeConfig=true")
	}

	// Packed-refs lookup in resolveSubmoduleHEAD.
	packedSub := t.TempDir()
	writeFile(t, filepath.Join(packedSub, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)
	writeFile(t, filepath.Join(packedSub, ".git", "packed-refs"), []byte("# pack-refs\n"+sha+" refs/heads/main\n^"+sha+"\n"), 0o644)
	if got := resolveSubmoduleHEAD(packedSub, "fallback"); got != sha {
		t.Errorf("resolveSubmoduleHEAD(packed-refs) = %q, want %q", got, sha)
	}

	// Concurrent race retry in batchHashRegularFiles: one file disappears -> succeeds on retry;
	// if all files remain regular and hash-object still fails -> ERR_INTERNAL.
	raceDir := t.TempDir()
	writeFile(t, filepath.Join(raceDir, "keep.txt"), []byte("ok\n"), 0o644)
	calls := 0
	retryRunner := fakeRunner{runFn: func(_ string, stdin []byte, _ ...string) (GitResult, error) {
		calls++
		if calls == 1 {
			return GitResult{ExitCode: 128, Stderr: []byte("fatal: cannot open gone.txt")}, nil
		}
		return GitResult{ExitCode: 0, Stdout: []byte(sha + "\n")}, nil
	}}
	oids, err := batchHashRegularFiles(retryRunner, raceDir, []string{"keep.txt", "gone.txt"})
	if err != nil || calls != 2 || oids["keep.txt"] != sha || oids["gone.txt"] != "" {
		t.Fatalf("race retry failed: calls=%d oids=%v err=%v", calls, oids, err)
	}

	alwaysFailRunner := fakeRunner{runFn: func(string, []byte, ...string) (GitResult, error) {
		return GitResult{ExitCode: 128, Stderr: []byte("fatal: unexpected")}, nil
	}}
	_, err = batchHashRegularFiles(alwaysFailRunner, raceDir, []string{"keep.txt"})
	testutil.AssertErrCode(t, err, errcode.ErrInternal)

	// Fake runner Wave 1 failure classification (not a git repository -> ERR_NOT_GIT_REPO; unexpected rc -> ERR_INTERNAL).
	_, err = Probe(RepoInfo{Root: raceDir}, Options{
		Runner: fakeRunner{runFn: func(_ string, _ []byte, args ...string) (GitResult, error) {
			if len(args) > 1 && args[1] == "status" {
				return GitResult{ExitCode: 128, Stderr: []byte("fatal: not a git repository")}, nil
			}
			return GitResult{ExitCode: 0}, nil
		}},
	})
	testutil.AssertErrCode(t, err, errcode.ErrNotGitRepo)

	_, err = Probe(RepoInfo{Root: raceDir}, Options{
		Runner: fakeRunner{runFn: func(_ string, _ []byte, args ...string) (GitResult, error) {
			if len(args) > 1 && args[1] == "status" {
				return GitResult{ExitCode: 0, Stdout: []byte("# branch.oid " + sha + "\x00# branch.head v4\x00")}, nil
			}
			if len(args) > 1 && args[1] == "merge-base" {
				return GitResult{ExitCode: 2, Stderr: []byte("weird error")}, nil
			}
			return GitResult{ExitCode: 0}, nil
		}},
	})
	testutil.AssertErrCode(t, err, errcode.ErrInternal)

	// Transport error propagation.
	_, err = Probe(RepoInfo{Root: raceDir}, Options{
		Runner: fakeRunner{runFn: func(string, []byte, ...string) (GitResult, error) {
			return GitResult{}, errcode.Wrap(errcode.ErrInternal, "boom", errors.New("io"))
		}},
	})
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
}

func TestGitprobeAdditionalCoverageBranches(t *testing.T) {
	// 1) DiscoverRepo("") uses cwd, and absolute commondir path works.
	cwdInfo, err := DiscoverRepo("")
	if err != nil || cwdInfo.Root == "" {
		t.Fatalf("DiscoverRepo('') failed: (%+v, %v)", cwdInfo, err)
	}
	absCommonBase := t.TempDir()
	commonTarget := filepath.Join(absCommonBase, "common-git")
	if err := os.MkdirAll(commonTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	wtRepo := filepath.Join(absCommonBase, "wt")
	writeFile(t, filepath.Join(wtRepo, ".git", "HEAD"), []byte("ref: refs/heads/v4\n"), 0o644)
	writeFile(t, filepath.Join(wtRepo, ".git", "commondir"), []byte(commonTarget+"\n"), 0o644)
	absInfo, err := DiscoverRepo(wtRepo)
	if err != nil || absInfo.CommonDir != commonTarget {
		t.Fatalf("DiscoverRepo(abs commondir) = (%+v, %v)", absInfo, err)
	}

	// 2) TreeView zero-value, overlay Len (+/-), and non-shared DiffTree fallback.
	var emptyTV TreeView
	if _, ok := emptyTV.Get("x"); ok || emptyTV.Len() != 0 || len(emptyTV.Entries()) != 0 {
		t.Fatalf("unexpected zero TreeView behavior")
	}
	baseM := map[string]TreeEntry{"a": {Mode: "100644", OID: "1"}, "b": {Mode: "100644", OID: "2"}}
	ovTV := newOverlayTreeView(&baseM, map[string]treeDelta{
		"a": {present: false},
		"c": {present: true, entry: TreeEntry{Mode: "100644", OID: "3"}},
	})
	if ovTV.Len() != 2 {
		t.Errorf("ovTV.Len() = %d, want 2", ovTV.Len())
	}
	standaloneA := NewTreeView(map[string]TreeEntry{"a": {Mode: "100644", OID: "1"}, "same": {Mode: "100644", OID: "s"}})
	standaloneB := NewTreeView(map[string]TreeEntry{"b": {Mode: "100644", OID: "2"}, "same": {Mode: "100644", OID: "s"}})
	if diffs := DiffTree(standaloneA, standaloneB); len(diffs) != 2 || diffs[0].Path != "a" || diffs[1].Path != "b" {
		t.Errorf("non-shared DiffTree = %+v", diffs)
	}

	// 3) Dirty tracked symlink (120000), core.fileMode=true untracked +x (100755), detached HEAD.
	repo := initRepo(t)
	mustGit(t, repo, "config", "--local", "core.fileMode", "true")
	if err := os.Symlink("target-v1", filepath.Join(repo, "link.sym")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "exec.sh"), []byte("#!/bin/sh\necho 1\n"), 0o755)
	_ = os.Chmod(filepath.Join(repo, "exec.sh"), 0o755)
	mustGit(t, repo, "add", ".")
	mustGit(t, repo, "commit", "-m", "base")
	mustGit(t, repo, "checkout", "--detach", "HEAD")

	_ = os.Remove(filepath.Join(repo, "link.sym"))
	if err := os.Symlink("target-v2", filepath.Join(repo, "link.sym")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "exec.sh"), []byte("#!/bin/sh\necho 2\n"), 0o755)
	_ = os.Chmod(filepath.Join(repo, "exec.sh"), 0o755)
	writeFile(t, filepath.Join(repo, "u1.sh"), []byte("#!/bin/sh\n"), 0o755)
	_ = os.Chmod(filepath.Join(repo, "u1.sh"), 0o755)
	writeFile(t, filepath.Join(repo, "u2.sh"), []byte("#!/bin/sh\n"), 0o755)
	_ = os.Chmod(filepath.Join(repo, "u2.sh"), 0o755)

	info, err := DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Probe(info, Options{TargetRef: "v4"})
	if err != nil {
		t.Fatalf("Probe(detached+symlink+exec) failed: %v", err)
	}
	if !res.Detached {
		t.Errorf("expected Detached=true")
	}
	if e, ok := res.W.Get("link.sym"); !ok || e.Mode != "120000" || e.OID != gitBlobSHA1([]byte("target-v2")) {
		t.Errorf("dirty symlink W[link.sym] = (%+v, %v)", e, ok)
	}
	if e, ok := res.W.Get("u1.sh"); !ok || e.Mode != "100755" {
		t.Errorf("untracked exec W[u1.sh] = (%+v, %v)", e, ok)
	}

	// 4) parseCoreFileModeFromFile variants + narrowFoldedDirs edge cases + readNulRecord >64KB & EOF.
	cfgDir := t.TempDir()
	for _, tc := range []struct {
		body string
		want bool
		ok   bool
	}{
		{"[core]\nfilemode\n", true, true},
		{"[core]\nfilemode = \"yes\" # c\n", true, true},
		{"[core]\nfilemode = on\n", true, true},
		{"[core]\nfilemode = 1\n", true, true},
		{"[core]\nfilemode = no\n", false, true},
		{"[core]\nfilemode = off\n", false, true},
		{"[core]\nfilemode = 0\n", false, true},
		{"[core]\nother = \"a\\\"b\\\\c\" ; comment\n", false, false},
	} {
		p := filepath.Join(cfgDir, "cfg")
		writeFile(t, p, []byte(tc.body), 0o644)
		got, ok := parseGitConfigBool(p, "core", "filemode")
		if got != tc.want || ok != tc.ok {
			t.Errorf("parseGitConfigBool(%q) = (%v, %v), want (%v, %v)", tc.body, got, ok, tc.want, tc.ok)
		}
	}
	if got := narrowFoldedDirs(cfgDir, []string{"a/", ""}, nil); len(got) != 1 || got[0] != "a" {
		t.Errorf("narrowFoldedDirs(empty prefixes) = %v", got)
	}
	if got := narrowFoldedDirs(cfgDir, []string{"unmanaged/"}, []string{"", "pkg"}); len(got) != 0 {
		t.Errorf("narrowFoldedDirs(no match) = %v", got)
	}

	// Long >64KB NUL record + EOF without trailing NUL.
	longRec := strings.Repeat("x", 70*1024)
	gotStrings, err := parseNulStrings(strings.NewReader(longRec + "\x00tail-no-nul"))
	if err != nil || len(gotStrings) != 2 || len(gotStrings[0]) != len(longRec) || gotStrings[1] != "tail-no-nul" {
		t.Fatalf("parseNulStrings(long+eof) = (len=%d, err=%v)", len(gotStrings), err)
	}
	if got := internGitMode([]byte("100755")); got != "100755" {
		t.Errorf("internGitMode(100755) = %q", got)
	}
	if got := internGitMode([]byte("120000")); got != "120000" {
		t.Errorf("internGitMode(120000) = %q", got)
	}
	if got := internGitMode([]byte("040000")); got != "040000" {
		t.Errorf("internGitMode(040000) = %q", got)
	}
	if bases := parseMergeBases([]byte("notasha " + strings.Repeat("a", 40) + "\n")); len(bases) != 1 {
		t.Errorf("parseMergeBases = %v", bases)
	}

	// 5) Fake runner Wave 1 & Wave 2 error branches.
	sha := strings.Repeat("a", 40)
	sha2 := strings.Repeat("b", 40)
	baseOK := func(args []string) (GitResult, error) {
		switch args[1] {
		case "status":
			return GitResult{Stdout: []byte("# branch.oid " + sha + "\x00# branch.head feat\x00")}, nil
		case "ls-files":
			return GitResult{Stdout: []byte("100644 " + sha + " 0\ta.txt\x00")}, nil
		case "diff":
			return GitResult{Stdout: nil}, nil
		case "merge-base":
			return GitResult{Stdout: []byte(sha + "\n")}, nil
		default:
			return GitResult{}, nil
		}
	}

	for _, tc := range []struct {
		name string
		fn   func(dir string, stdin []byte, args ...string) (GitResult, error)
	}{
		{"ls-files rc!=0", func(d string, in []byte, args ...string) (GitResult, error) {
			if args[1] == "ls-files" {
				return GitResult{ExitCode: 2}, nil
			}
			return baseOK(args)
		}},
		{"merge-base rc=0 empty", func(d string, in []byte, args ...string) (GitResult, error) {
			if args[1] == "merge-base" {
				return GitResult{ExitCode: 0, Stdout: nil}, nil
			}
			return baseOK(args)
		}},
		{"single-base diff rc!=0", func(d string, in []byte, args ...string) (GitResult, error) {
			if args[1] == "diff" {
				return GitResult{ExitCode: 128, Stderr: []byte("bad diff")}, nil
			}
			return baseOK(args)
		}},
		{"multi-base ls-tree rc!=0", func(d string, in []byte, args ...string) (GitResult, error) {
			if args[1] == "merge-base" {
				return GitResult{Stdout: []byte(sha2 + "\n" + strings.Repeat("c", 40) + "\n")}, nil
			}
			if args[1] == "ls-tree" {
				return GitResult{ExitCode: 128, Stderr: []byte("bad tree")}, nil
			}
			return baseOK(args)
		}},
		{"ls-files --others rc!=0", func(d string, in []byte, args ...string) (GitResult, error) {
			if args[1] == "status" {
				return GitResult{Stdout: []byte("# branch.oid " + sha + "\x00# branch.head feat\x00? dir/\x00")}, nil
			}
			if args[1] == "ls-files" && len(args) > 2 && args[2] == "--others" {
				return GitResult{ExitCode: 128, Stderr: []byte("others fail")}, nil
			}
			return baseOK(args)
		}},
		{"cat-file --batch rc!=0", func(d string, in []byte, args ...string) (GitResult, error) {
			if args[1] == "status" {
				return GitResult{Stdout: []byte("# branch.oid " + sha + "\x00# branch.head feat\x001 .D N... 100644 100644 000000 " + emptyBlobOID + " " + emptyBlobOID + " gone.txt\x00")}, nil
			}
			if args[1] == "cat-file" {
				return GitResult{ExitCode: 128, Stderr: []byte("cat fail")}, nil
			}
			return baseOK(args)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Probe(RepoInfo{Root: cfgDir}, Options{TargetRef: "v4", Runner: fakeRunner{runFn: tc.fn}})
			testutil.AssertErrCode(t, err, errcode.ErrInternal)
		})
	}

	// batchHashRegularFiles: count mismatch, all disappeared, retry failure.
	_, err = batchHashRegularFiles(fakeRunner{runFn: func(string, []byte, ...string) (GitResult, error) {
		return GitResult{ExitCode: 0, Stdout: []byte("")}, nil
	}}, cfgDir, []string{"only.txt"})
	testutil.AssertErrCode(t, err, errcode.ErrInternal)

	emptyOids, err := batchHashRegularFiles(fakeRunner{runFn: func(string, []byte, ...string) (GitResult, error) {
		return GitResult{ExitCode: 128, Stderr: []byte("missing")}, nil
	}}, cfgDir, []string{"nonexistent.txt"})
	if err != nil || len(emptyOids) != 0 {
		t.Fatalf("expected empty map when all files disappeared, got (%v, %v)", emptyOids, err)
	}

	writeFile(t, filepath.Join(cfgDir, "stay.txt"), []byte("ok\n"), 0o644)
	_, err = batchHashRegularFiles(fakeRunner{runFn: func(string, []byte, ...string) (GitResult, error) {
		return GitResult{ExitCode: 128, Stderr: []byte("always fail")}, nil
	}}, cfgDir, []string{"stay.txt", "vanished.txt"})
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestGitprobeMeaningfulEdgeBehaviors(t *testing.T) {
	sha := strings.Repeat("a", 40)
	sha2 := strings.Repeat("b", 40)

	// 1) TreeView.ForEachPrefix across empty prefix, exact hit, dir prefix, "." match-all, overlay overrides, nil base.
	baseM := map[string]TreeEntry{
		"docs/contracts/a.yaml": {Mode: "100644", OID: "a1"},
		"docs/contracts/b.yaml": {Mode: "100644", OID: "b1"},
		"pkg/x.go":              {Mode: "100644", OID: "x1"},
	}
	ov := map[string]treeDelta{
		"docs/contracts/b.yaml": {present: false},
		"docs/contracts/c.yaml": {present: true, entry: TreeEntry{Mode: "100644", OID: "c1"}},
		"pkg/y.go":              {present: true, entry: TreeEntry{Mode: "100644", OID: "y1"}},
	}
	tv := newOverlayTreeView(&baseM, ov)
	collect := func(v TreeView, pref string) map[string]string {
		out := make(map[string]string)
		v.ForEachPrefix(pref, func(p string, e TreeEntry) { out[p] = e.OID })
		return out
	}
	if len(collect(tv, "")) != 0 {
		t.Errorf("empty prefix must yield nothing")
	}
	if got := collect(tv, "docs/contracts/a.yaml"); len(got) != 1 || got["docs/contracts/a.yaml"] != "a1" {
		t.Errorf("exact match failed: %v", got)
	}
	if got := collect(tv, "docs/contracts"); len(got) != 2 || got["docs/contracts/a.yaml"] != "a1" || got["docs/contracts/c.yaml"] != "c1" {
		t.Errorf("dir prefix over base+overlay failed: %v", got)
	}
	if got := collect(tv, "."); len(got) != 4 {
		t.Errorf("match-all '.' failed: %v", got)
	}
	nilBaseTV := newOverlayTreeView(nil, map[string]treeDelta{
		"docs/contracts/d.yaml": {present: true, entry: TreeEntry{Mode: "100644", OID: "d1"}},
	})
	if got := collect(nilBaseTV, "docs/contracts"); len(got) != 1 || got["docs/contracts/d.yaml"] != "d1" {
		t.Errorf("nil-base ForEachPrefix failed: %v", got)
	}
	if nilBaseTV.Len() != 1 {
		t.Errorf("nilBaseTV.Len() = %d, want 1", nilBaseTV.Len())
	}

	// 2) Streaming parser I/O error propagation & long record without trailing NUL & leading-quote path.
	ioErr := errors.New("stream read failed")
	if _, err := parseStatusV2(errReader{err: ioErr}); err == nil {
		t.Error("expected parseStatusV2 reader error")
	}
	if _, _, err := parseLsFilesStage(errReader{err: ioErr}); err == nil {
		t.Error("expected parseLsFilesStage reader error")
	}
	if _, err := parseDiffRaw(errReader{err: ioErr}); err == nil {
		t.Error("expected parseDiffRaw reader error")
	}
	if _, err := parseDiffRaw(io.MultiReader(strings.NewReader(":100644 100644 "+sha+" "+sha+" M\x00"), errReader{err: ioErr})); err == nil {
		t.Error("expected parseDiffRaw path reader error")
	}
	if _, err := parseLsTree(errReader{err: ioErr}); err == nil {
		t.Error("expected parseLsTree reader error")
	}
	if _, err := parseNulStrings(errReader{err: ioErr}); err == nil {
		t.Error("expected parseNulStrings reader error")
	}
	longNoNul := strings.Repeat("z", 70*1024)
	if recs, err := parseNulStrings(strings.NewReader(longNoNul)); err != nil || len(recs) != 1 || len(recs[0]) != len(longNoNul) {
		t.Fatalf("long record EOF without NUL failed: len=%d err=%v", len(recs), err)
	}
	if _, err := parseNulStrings(io.MultiReader(strings.NewReader(strings.Repeat("z", 70*1024)), errReader{err: ioErr})); err == nil {
		t.Error("expected long record stream error")
	}
	if got := quoteGitStdinPath(`"leading`); got != `"\"leading"` {
		t.Errorf("quoteGitStdinPath leading quote = %q", got)
	}

	// 3) resolveSubmoduleHEAD boundary states (broken gitfile, bad commondir, missing HEAD, bad detached/ref, unborn).
	subBase := t.TempDir()
	badGF := filepath.Join(subBase, "bad-gf")
	writeFile(t, filepath.Join(badGF, ".git"), []byte("garbage\n"), 0o644)
	if got := resolveSubmoduleHEAD(badGF, "fb"); got != "fb" {
		t.Errorf("bad gitfile fallback = %q", got)
	}
	badCommonSub := filepath.Join(subBase, "bad-common")
	writeFile(t, filepath.Join(badCommonSub, ".git", "commondir"), []byte("./nope\n"), 0o644)
	if got := resolveSubmoduleHEAD(badCommonSub, "fb"); got != "fb" {
		t.Errorf("missing HEAD fallback = %q", got)
	}
	badDetached := filepath.Join(subBase, "bad-detached")
	writeFile(t, filepath.Join(badDetached, ".git", "HEAD"), []byte("not-40-hex\n"), 0o644)
	if got := resolveSubmoduleHEAD(badDetached, "fb"); got != "fb" {
		t.Errorf("bad detached HEAD fallback = %q", got)
	}
	emptyRef := filepath.Join(subBase, "empty-ref")
	writeFile(t, filepath.Join(emptyRef, ".git", "HEAD"), []byte("ref:   \n"), 0o644)
	if got := resolveSubmoduleHEAD(emptyRef, "fb"); got != "fb" {
		t.Errorf("empty ref fallback = %q", got)
	}
	unbornSub := filepath.Join(subBase, "unborn-sub")
	writeFile(t, filepath.Join(unbornSub, ".git", "HEAD"), []byte("ref: refs/heads/v4\n"), 0o644)
	writeFile(t, filepath.Join(unbornSub, ".git", "refs", "heads", "v4"), []byte("short\n"), 0o644)
	writeFile(t, filepath.Join(unbornSub, ".git", "packed-refs"), []byte(sha+" refs/heads/other\n"), 0o644)
	if got := resolveSubmoduleHEAD(unbornSub, "fb"); got != "fb" {
		t.Errorf("unborn/bad-ref submodule fallback = %q", got)
	}

	// 4) readEffectiveFileMode via XDG_CONFIG_HOME, GitDir/config extensions.worktreeConfig, and unknown keys/values.
	xdgDir := t.TempDir()
	writeFile(t, filepath.Join(xdgDir, "git", "config"), []byte("[core]\n\tbare\n\tfilemode = maybe\n\tfilemode = false\n"), 0o644)
	t.Setenv("GIT_CONFIG_GLOBAL", "")
	t.Setenv("XDG_CONFIG_HOME", xdgDir)
	if readEffectiveFileMode(RepoInfo{}) {
		t.Errorf("expected XDG git config filemode=false to apply")
	}
	commonCfgDir := t.TempDir()
	gitCfgDir := t.TempDir()
	writeFile(t, filepath.Join(gitCfgDir, "config"), []byte("[extensions]\n\tworktreeConfig = true\n"), 0o644)
	writeFile(t, filepath.Join(gitCfgDir, "config.worktree"), []byte("[core]\n\tfilemode = true\n"), 0o644)
	if !readEffectiveFileMode(RepoInfo{CommonDir: commonCfgDir, GitDir: gitCfgDir}) {
		t.Errorf("expected GitDir/config extensions.worktreeConfig to activate config.worktree")
	}

	// 5) narrowFoldedDirs non-existent narrowed target + empty dir entry.
	if got := narrowFoldedDirs(subBase, []string{"", "parent/"}, []string{"parent/nonexistent"}); len(got) != 0 {
		t.Errorf("non-existent narrowed prefix must yield empty, got %v", got)
	}

	// 6) repo.go: commondir being a directory causes non-IsNotExist ReadFile error -> ERR_NOT_GIT_REPO.
	badCommonDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(badCommonDir, ".git", "commondir"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(badCommonDir, ".git", "HEAD"), []byte("ref: refs/heads/v4\n"), 0o644)
	_, err := DiscoverRepo(badCommonDir)
	testutil.AssertErrCode(t, err, errcode.ErrNotGitRepo)

	// 7) ExecGitRunner zero-value, missing PATH git, invalid dir, and RunStream parse error.
	zeroRunner := ExecGitRunner{}
	resVer, err := zeroRunner.Run(subBase, nil, "--version")
	if err != nil || resVer.ExitCode != 0 {
		t.Fatalf("ExecGitRunner{}.Run(--version) failed: (%+v, %v)", resVer, err)
	}
	_, err = zeroRunner.Run(filepath.Join(subBase, "no-such-dir"), nil, "--version")
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
	_, _, err = zeroRunner.RunStream(filepath.Join(subBase, "no-such-dir"), []string{"--version"}, func(io.Reader) error { return nil })
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
	_, _, err = zeroRunner.RunStream(subBase, []string{"--version"}, func(io.Reader) error { return errcode.New(errcode.ErrInternal, "parse boom") })
	testutil.AssertErrCode(t, err, errcode.ErrInternal)

	origPath := os.Getenv("PATH")
	t.Setenv("PATH", t.TempDir())
	_, err = zeroRunner.Run(subBase, nil, "--version")
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
	_, _, err = zeroRunner.RunStream(subBase, []string{"--version"}, func(io.Reader) error { return nil })
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
	_, err = Probe(RepoInfo{Root: subBase}, Options{})
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
	t.Setenv("PATH", origPath)

	// 8) Probe transport/edge paths via fakeRunner: unborn staged file, multi-base BaseOID==HeadOID,
	// HistoryPaths unchanged/missing, submodule dirty without commit change, vanished/non-regular tracked/untracked,
	// unborn nested repo, and transport errors on Wave 1 & Wave 2 slots.
	workDir := t.TempDir()
	unbornNested := filepath.Join(workDir, "nested-unborn")
	writeFile(t, filepath.Join(unbornNested, ".git", "HEAD"), []byte("ref: refs/heads/v4\n"), 0o644)
	if err := os.MkdirAll(filepath.Join(workDir, "not-regular-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workDir, "untracked-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	// FIFO/directory or missing file for tracked regular/symlink vanished paths.
	baseRun := func(args []string) (GitResult, error) {
		switch args[1] {
		case "status":
			return GitResult{Stdout: []byte("# branch.oid " + sha + "\x00# branch.head feat\x00")}, nil
		case "ls-files":
			return GitResult{Stdout: []byte("100644 " + sha + " 0\t.mdf/config.yaml\x00")}, nil
		case "diff":
			return GitResult{}, nil
		case "merge-base":
			return GitResult{Stdout: []byte(sha + "\n")}, nil
		default:
			return GitResult{}, nil
		}
	}

	// Unborn repo with staged file & .D intent-to-add (BaseOID == "").
	resUnborn, err := Probe(RepoInfo{Root: workDir}, Options{
		HistoryPaths: []string{".mdf/config.yaml", "missing.yaml"},
		Runner: fakeRunner{runFn: func(_ string, _ []byte, args ...string) (GitResult, error) {
			if args[1] == "status" {
				st := "# branch.oid (initial)\x00# branch.head v4\x00" +
					"1 A. N... 000000 100644 100644 " + strings.Repeat("0", 40) + " " + sha + " staged.go\x00" +
					"1 .M N... 100644 100644 100644 " + sha + " " + sha + " vanished.go\x00" +
					"1 .M N... 120000 120000 120000 " + sha + " " + sha + " vanished.link\x00" +
					"1 .M S.M. 160000 160000 160000 " + sha + " " + sha + " dirty-sub\x00" +
					"? /\x00" +
					"? vanished-untracked.go\x00" +
					"? nested-unborn/\x00"
				return GitResult{Stdout: []byte(st)}, nil
			}
			return baseRun(args)
		}},
	})
	if err != nil || !resUnborn.Unborn || resUnborn.H.Len() != 0 {
		t.Fatalf("unborn complex probe failed: (%+v, %v)", resUnborn, err)
	}
	if sub, ok := resUnborn.W.Get("dirty-sub"); !ok || !sub.SubmoduleDirty || sub.OID != sha {
		t.Errorf("dirty-sub without commit change mismatch: (%+v, %v)", sub, ok)
	}

	// HistoryPaths unchanged + multi-base where BaseOID == HeadOID + cat-file missing history blob.
	resMultiSame, err := Probe(RepoInfo{Root: workDir}, Options{
		HistoryPaths: []string{".mdf/config.yaml", "missing.yaml"},
		Runner: fakeRunner{runFn: func(_ string, _ []byte, args ...string) (GitResult, error) {
			if args[1] == "merge-base" {
				return GitResult{Stdout: []byte(sha + "\n" + sha2 + "\n")}, nil
			}
			return baseRun(args)
		}},
	})
	if err != nil || resMultiSame.BaseOID != sha || len(resMultiSame.HistoryBlobs) != 0 {
		t.Fatalf("multi-base BaseOID==HeadOID failed: (%+v, %v)", resMultiSame, err)
	}

	// Missing history blob in cat-file --batch + ambiguous .D in disjoint repo (BaseOID == "").
	resMissBlob, err := Probe(RepoInfo{Root: workDir}, Options{
		HistoryPaths: []string{".mdf/config.yaml"},
		Runner: fakeRunner{runFn: func(_ string, _ []byte, args ...string) (GitResult, error) {
			switch args[1] {
			case "status":
				return GitResult{Stdout: []byte("# branch.oid " + sha + "\x00# branch.head feat\x001 .D N... 100644 100644 000000 " + emptyBlobOID + " " + emptyBlobOID + " gone.txt\x001 .D N... 100644 100644 000000 " + sha + " " + sha + " .mdf/config.yaml\x00")}, nil
			case "merge-base":
				return GitResult{ExitCode: 1}, nil
			case "cat-file":
				return GitResult{Stdout: []byte("HEAD:gone.txt missing\n" + sha + " missing\n")}, nil
			default:
				return baseRun(args)
			}
		}},
	})
	if err != nil || resMissBlob.BaseState != BaseDisjoint || len(resMissBlob.HistoryBlobs) != 0 {
		t.Fatalf("missing history blob + disjoint .D failed: (%+v, %v)", resMissBlob, err)
	}

	// Transport & parse errors across Wave 1 & Wave 2 slots.
	transportErr := errcode.New(errcode.ErrInternal, "transport")
	for _, tc := range []struct {
		name string
		fn   func(dir string, stdin []byte, args ...string) (GitResult, error)
	}{
		{"ls-files transport err", func(d string, in []byte, args ...string) (GitResult, error) {
			if args[1] == "ls-files" {
				return GitResult{}, transportErr
			}
			return baseRun(args)
		}},
		{"merge-base transport err", func(d string, in []byte, args ...string) (GitResult, error) {
			if args[1] == "merge-base" {
				return GitResult{}, transportErr
			}
			return baseRun(args)
		}},
		{"diff transport err", func(d string, in []byte, args ...string) (GitResult, error) {
			if args[1] == "diff" {
				return GitResult{}, transportErr
			}
			return baseRun(args)
		}},
		{"ls-files --others transport err", func(d string, in []byte, args ...string) (GitResult, error) {
			if args[1] == "status" {
				return GitResult{Stdout: []byte("# branch.oid " + sha + "\x00# branch.head feat\x00? dir/\x00")}, nil
			}
			if args[1] == "ls-files" && len(args) > 2 && args[2] == "--others" {
				return GitResult{}, transportErr
			}
			return baseRun(args)
		}},
		{"ls-tree transport err", func(d string, in []byte, args ...string) (GitResult, error) {
			if args[1] == "merge-base" {
				return GitResult{Stdout: []byte(sha2 + "\n" + strings.Repeat("c", 40) + "\n")}, nil
			}
			if args[1] == "ls-tree" {
				return GitResult{}, transportErr
			}
			return baseRun(args)
		}},
		{"cat-file transport err", func(d string, in []byte, args ...string) (GitResult, error) {
			if args[1] == "status" {
				return GitResult{Stdout: []byte("# branch.oid " + sha + "\x00# branch.head feat\x001 .D N... 100644 100644 000000 " + emptyBlobOID + " " + emptyBlobOID + " g.txt\x00")}, nil
			}
			if args[1] == "cat-file" {
				return GitResult{}, transportErr
			}
			return baseRun(args)
		}},
		{"cat-file malformed output", func(d string, in []byte, args ...string) (GitResult, error) {
			if args[1] == "status" {
				return GitResult{Stdout: []byte("# branch.oid " + sha + "\x00# branch.head feat\x001 .D N... 100644 100644 000000 " + emptyBlobOID + " " + emptyBlobOID + " g.txt\x00")}, nil
			}
			if args[1] == "cat-file" {
				return GitResult{Stdout: []byte("bad-batch-header\n")}, nil
			}
			return baseRun(args)
		}},
		{"hash-object transport err", func(d string, in []byte, args ...string) (GitResult, error) {
			writeFile(t, filepath.Join(workDir, "hashme.txt"), []byte("x\n"), 0o644)
			if args[1] == "status" {
				return GitResult{Stdout: []byte("# branch.oid " + sha + "\x00# branch.head feat\x00? hashme.txt\x00")}, nil
			}
			if len(args) > 3 && args[3] == "hash-object" {
				return GitResult{}, transportErr
			}
			return baseRun(args)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, pErr := Probe(RepoInfo{Root: workDir}, Options{TargetRef: "v4", Runner: fakeRunner{runFn: tc.fn}})
			testutil.AssertErrCode(t, pErr, errcode.ErrInternal)
		})
	}

	// batchHashRegularFiles retry transport error.
	retryCall := 0
	writeFile(t, filepath.Join(workDir, "stay2.txt"), []byte("ok\n"), 0o644)
	_, err = batchHashRegularFiles(fakeRunner{runFn: func(string, []byte, ...string) (GitResult, error) {
		retryCall++
		if retryCall == 1 {
			return GitResult{ExitCode: 128, Stderr: []byte("vanished")}, nil
		}
		return GitResult{}, transportErr
	}}, workDir, []string{"stay2.txt", "gone2.txt"})
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
}

func TestGitSynthRepoHotIndexAndMutations(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "synth-hot")
	testutil.BuildSynthRepo(t, repo, 4, 5) // 20 .go + 3 root/config files = 23 tracked entries

	rep := testutil.InspectGitIndexRacy(t, repo)
	if rep.Entries != 23 {
		t.Fatalf("index entries = %d, want 23", rep.Entries)
	}
	if rep.RacySecCount != 0 || rep.RacyNSCount != 0 || rep.DiskRacySecCount != 0 || rep.SmudgedSizeZeroCount != 0 {
		t.Fatalf("BuildSynthRepo left racy/smudged entries: %+v", rep)
	}

	info, err := DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{
		TargetRef:       "v4",
		ManagedPrefixes: []string{"pkg", ".mdf"},
	}

	snapClean := testutil.SnapshotDir(t, repo)
	cleanRes, err := Probe(info, opts)
	if err != nil {
		t.Fatalf("Probe(clean) failed: %v", err)
	}
	testutil.AssertRepoUnchanged(t, repo, snapClean)
	if cleanRes.W.Len() != 23 {
		t.Fatalf("clean W.Len() = %d, want 23", cleanRes.W.Len())
	}
	if diffs := DiffTree(cleanRes.B, cleanRes.W); len(diffs) != 1 || diffs[0].Path != "pkg/m000/f000.go" {
		t.Fatalf("clean DiffTree(B,W) = %+v, want only pkg/m000/f000.go", diffs)
	}
	if diffs := DiffTree(cleanRes.H, cleanRes.W); len(diffs) != 0 {
		t.Fatalf("clean DiffTree(H,W) = %+v, want empty", diffs)
	}

	// Real dirty (equal-size + size-changing) and real untracked (existing dir + new dir).
	writeFile(t, filepath.Join(repo, "pkg", "m000", "f000.go"),
		[]byte("package m000\n\nfunc F000() int { return 77777 }\n"), 0o644)
	writeFile(t, filepath.Join(repo, "pkg", "m001", "f002.go"),
		[]byte("package m001\n// extra line\nfunc F002() int { return 123456 }\n"), 0o644)
	writeFile(t, filepath.Join(repo, "pkg", "m002", "untracked.go"),
		[]byte("package m002\n\nfunc Untracked() {}\n"), 0o644)
	writeFile(t, filepath.Join(repo, "pkg", "m_added", "untracked2.go"),
		[]byte("package m_added\n\nfunc Untracked2() {}\n"), 0o644)

	snapDirty := testutil.SnapshotDir(t, repo)
	dirtyRes, err := Probe(info, opts)
	if err != nil {
		t.Fatalf("Probe(dirty) failed: %v", err)
	}
	testutil.AssertRepoUnchanged(t, repo, snapDirty)

	wantChanged := []string{
		"pkg/m000/f000.go",
		"pkg/m001/f002.go",
		"pkg/m002/untracked.go",
		"pkg/m_added/untracked2.go",
	}
	diffsHW := DiffTree(dirtyRes.H, dirtyRes.W)
	if len(diffsHW) != len(wantChanged) {
		t.Fatalf("DiffTree(H,W) len = %d (%+v), want %d (%v)", len(diffsHW), diffsHW, len(wantChanged), wantChanged)
	}
	for i, p := range wantChanged {
		if diffsHW[i].Path != p {
			t.Fatalf("diffsHW[%d].Path = %q, want %q", i, diffsHW[i].Path, p)
		}
		wantOID := strings.TrimSpace(mustGit(t, repo, "hash-object", p))
		got, ok := dirtyRes.W.Get(p)
		if !ok || got.OID != wantOID {
			t.Fatalf("W[%q] = %+v (ok=%v), want OID %s", p, got, ok, wantOID)
		}
	}
}

func TestGitSameSecondEqualSizeModificationRegression(t *testing.T) {
	t.Run("exact_index_mtime_equal_size", func(t *testing.T) {
		repo := initRepo(t)
		// Disable trustctime locally so detection cannot rely on ctime drift and must
		// genuinely exercise Git's same-second racy-git content recheck.
		mustGit(t, repo, "config", "--local", "core.trustctime", "false")
		target := filepath.Join(repo, "pkg", "racy.go")
		origContent := []byte("package pkg\n\nvar V = 1111\n")
		newContent := []byte("package pkg\n\nvar V = 2222\n")
		if len(origContent) != len(newContent) {
			t.Fatalf("test setup error: content lengths differ")
		}

		// Commit within the same wall-clock second as .git/index so entry_mtime.sec == index_mtime.sec.
		var origMTime time.Time
		sameSec := false
		for attempt := 0; attempt < 3; attempt++ {
			writeFile(t, target, origContent, 0o644)
			st, err := os.Lstat(target)
			if err != nil {
				t.Fatal(err)
			}
			origMTime = st.ModTime()
			mustGit(t, repo, "add", "pkg/racy.go")
			if attempt == 0 {
				mustGit(t, repo, "commit", "-m", "seed racy file")
			} else {
				mustGit(t, repo, "commit", "--amend", "--no-edit")
			}
			idxInfo, err := os.Stat(filepath.Join(repo, ".git", "index"))
			if err != nil {
				t.Fatalf("stat .git/index: %v", err)
			}
			if origMTime.Unix() == idxInfo.ModTime().Unix() {
				sameSec = true
				break
			}
		}
		if !sameSec {
			t.Fatalf("failed to land seed commit and .git/index within the same second after 3 attempts")
		}

		// Overwrite with identical byte length and restore exact origMTime so size and mtime
		// both match the index entry (pure racy-git boundary without touching .git/index).
		writeFile(t, target, newContent, 0o644)
		if err := os.Chtimes(target, origMTime, origMTime); err != nil {
			t.Fatalf("chtimes racy target: %v", err)
		}

		info, err := DiscoverRepo(repo)
		if err != nil {
			t.Fatal(err)
		}
		snap := testutil.SnapshotDir(t, repo)
		res, err := Probe(info, Options{TargetRef: "v4", ManagedPrefixes: []string{"pkg"}})
		if err != nil {
			t.Fatalf("Probe(racy same-second) failed: %v", err)
		}
		testutil.AssertRepoUnchanged(t, repo, snap)

		diffsHW := DiffTree(res.H, res.W)
		if len(diffsHW) != 1 || diffsHW[0].Path != "pkg/racy.go" {
			t.Fatalf("expected pkg/racy.go detected in DiffTree(H,W), got %+v", diffsHW)
		}
		wantNewOID := strings.TrimSpace(mustGit(t, repo, "hash-object", "pkg/racy.go"))
		gotW, ok := res.W.Get("pkg/racy.go")
		gotH, okH := res.H.Get("pkg/racy.go")
		if !ok || !okH || gotW.OID != wantNewOID || gotW.OID == gotH.OID {
			t.Fatalf("same-second modification mismatch: W=%+v H=%+v wantNewOID=%s", gotW, gotH, wantNewOID)
		}
	})

	t.Run("immediate_unadjusted_same_second_write", func(t *testing.T) {
		repo := initRepo(t)
		target := filepath.Join(repo, "pkg", "live.go")
		writeFile(t, target, []byte("package pkg\n\nvar Live = 1001\n"), 0o644)
		mustGit(t, repo, "add", "pkg/live.go")
		mustGit(t, repo, "commit", "-m", "seed live file")

		// Immediately overwrite with same byte length without sleeping or touching mtime.
		writeFile(t, target, []byte("package pkg\n\nvar Live = 2002\n"), 0o644)

		info, err := DiscoverRepo(repo)
		if err != nil {
			t.Fatal(err)
		}
		snap := testutil.SnapshotDir(t, repo)
		res, err := Probe(info, Options{TargetRef: "v4", ManagedPrefixes: []string{"pkg"}})
		if err != nil {
			t.Fatalf("Probe(immediate same-second) failed: %v", err)
		}
		testutil.AssertRepoUnchanged(t, repo, snap)

		wantNewOID := strings.TrimSpace(mustGit(t, repo, "hash-object", "pkg/live.go"))
		gotW, ok := res.W.Get("pkg/live.go")
		if !ok || gotW.OID != wantNewOID {
			t.Fatalf("immediate same-second modification missed: W=%+v want=%s", gotW, wantNewOID)
		}
	})
}

func TestGitProbePreferRemoteTracking(t *testing.T) {
	repo := initRepo(t)
	writeFile(t, filepath.Join(repo, "pkg", "seed.go"), []byte("package pkg\n"), 0o644)
	mustGit(t, repo, "add", ".")
	mustGit(t, repo, "commit", "-m", "chore: seed")
	bare := filepath.Join(t.TempDir(), "bare.git")
	mustGit(t, filepath.Dir(bare), "init", "--bare", "-b", "v4", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	mustGit(t, repo, "push", "-u", "origin", "v4")
	seedOID := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))

	// Local v4 advances ahead of origin/v4 with X; candidate branch adds A on top of X.
	writeFile(t, filepath.Join(repo, "pkg", "x.go"), []byte("package pkg\nvar X = 1\n"), 0o644)
	mustGit(t, repo, "add", ".")
	mustGit(t, repo, "commit", "-m", "feat: local only X")
	xOID := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))

	// Remote-only support/1.0 (no local refs/heads/support/1.0).
	mustGit(t, repo, "checkout", "-b", "support/1.0", seedOID)
	writeFile(t, filepath.Join(repo, "pkg", "sup.go"), []byte("package pkg\nvar Sup = 1\n"), 0o644)
	mustGit(t, repo, "add", ".")
	mustGit(t, repo, "commit", "-m", "chore: support base")
	supOID := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
	mustGit(t, repo, "push", "origin", "support/1.0")
	mustGit(t, repo, "checkout", "-b", "feat/a", xOID)
	mustGit(t, repo, "branch", "-D", "support/1.0")
	writeFile(t, filepath.Join(repo, "pkg", "a.go"), []byte("package pkg\nvar A = 1\n"), 0o644)
	mustGit(t, repo, "add", ".")
	mustGit(t, repo, "commit", "-m", "feat: change A")

	info, err := DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}

	// 1) Loose remote tracking ref: PreferRemoteTracking=true picks origin/v4 (seedOID) in exact 4 git calls & zero writes;
	//    PreferRemoteTracking=false (explicit --against / local mode) keeps local v4 (xOID).
	counter := testutil.NewGitCallCounter(t)
	snap := testutil.SnapshotDir(t, repo)
	var resRemote, resLocal ProbeResult
	counter.WithPATH(t, func() {
		resRemote, err = Probe(info, Options{TargetRef: "v4", PreferRemoteTracking: true})
	})
	if err != nil || resRemote.BaseState != BaseResolved || resRemote.BaseOID != seedOID {
		t.Fatalf("PreferRemoteTracking(loose) = (%+v, %v), want BaseOID=%s", resRemote, err, seedOID)
	}
	if calls := counter.ReadAndReset(); len(calls) != 4 {
		t.Fatalf("PreferRemoteTracking(loose) git calls = %d, want 4: %v", len(calls), calls)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)

	resLocal, err = Probe(info, Options{TargetRef: "v4", PreferRemoteTracking: false})
	if err != nil || resLocal.BaseState != BaseResolved || resLocal.BaseOID != xOID {
		t.Fatalf("PreferRemoteTracking(false) = (%+v, %v), want BaseOID=%s", resLocal, err, xOID)
	}

	// 2) Packed refs: after pack-refs --all (no loose file), still resolves refs/remotes/origin/v4 in exact 4 calls.
	mustGit(t, repo, "pack-refs", "--all")
	snap = testutil.SnapshotDir(t, repo)
	counter.WithPATH(t, func() {
		resRemote, err = Probe(info, Options{TargetRef: "v4", PreferRemoteTracking: true})
	})
	if err != nil || resRemote.BaseState != BaseResolved || resRemote.BaseOID != seedOID {
		t.Fatalf("PreferRemoteTracking(packed) = (%+v, %v), want BaseOID=%s", resRemote, err, seedOID)
	}
	if calls := counter.ReadAndReset(); len(calls) != 4 {
		t.Fatalf("PreferRemoteTracking(packed) git calls = %d, want 4: %v", len(calls), calls)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)

	// 3) Remote-only origin/support/1.0 (no local branch): PreferRemoteTracking resolves; false reports target_missing.
	mustGit(t, repo, "checkout", "-b", "fix/sup", supOID)
	resSup, err := Probe(info, Options{TargetRef: "support/1.0", PreferRemoteTracking: true})
	if err != nil || resSup.BaseState != BaseResolved || resSup.BaseOID != supOID {
		t.Fatalf("PreferRemoteTracking(remote-only support/1.0) = (%+v, %v), want BaseOID=%s", resSup, err, supOID)
	}
	resSupMiss, err := Probe(info, Options{TargetRef: "support/1.0", PreferRemoteTracking: false})
	if err != nil || resSupMiss.BaseState != BaseTargetMissing {
		t.Fatalf("PreferRemoteTracking=false(remote-only support/1.0) = (%+v, %v), want BaseTargetMissing", resSupMiss, err)
	}

	// 4) Non-branch expressions and missing remote-tracking ref fall back verbatim.
	for _, expr := range []string{"HEAD", "refs/heads/v4", "origin/v4", "HEAD~1", "../bad", "no-such-remote"} {
		if got := resolveRemoteTrackingRef(info, expr); got != expr {
			t.Fatalf("resolveRemoteTrackingRef(%q) = %q, want verbatim fallback", expr, got)
		}
	}
	if got := resolveRemoteTrackingRef(RepoInfo{}, "v4"); got != "v4" {
		t.Fatalf("resolveRemoteTrackingRef(empty CommonDir) = %q, want v4", got)
	}
}

func TestGitLoadCommitTreeSubtreeAndReadBlobsBatch(t *testing.T) {
	t.Parallel()
	repo := testutil.InitTempGitRepo(t)
	writeFile(t, filepath.Join(repo, "docs", "a.md"), []byte("hello\n"), 0o644)
	writeFile(t, filepath.Join(repo, "docs", "b.md"), []byte("hello\n"), 0o644) // same blob OID as a.md
	writeFile(t, filepath.Join(repo, "src", "c.go"), []byte("package src\n"), 0o644)
	mustGit(t, repo, "add", ".")
	mustGit(t, repo, "commit", "-m", "seed")
	headOID := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))

	// Path-narrowed LoadCommitTree returns only docs/**.
	subTree, err := LoadCommitTree(nil, repo, headOID, "docs")
	if err != nil {
		t.Fatalf("LoadCommitTree(docs) failed: %v", err)
	}
	if subTree.Len() != 2 {
		t.Fatalf("subTree.Len() = %d, want 2", subTree.Len())
	}
	eA, okA := subTree.Get("docs/a.md")
	eB, okB := subTree.Get("docs/b.md")
	if !okA || !okB || eA.OID != eB.OID {
		t.Fatalf("unexpected docs entries: a=%+v b=%+v", eA, eB)
	}

	// ReadBlobsBatch deduplicates duplicate OIDs, ignores empty/missing OIDs, and returns exact bytes.
	emptyRes, err := ReadBlobsBatch(nil, repo, nil)
	if err != nil || len(emptyRes) != 0 {
		t.Fatalf("ReadBlobsBatch(nil) = (%v, %v)", emptyRes, err)
	}
	onlyEmpty, err := ReadBlobsBatch(nil, repo, []string{""})
	if err != nil || len(onlyEmpty) != 0 {
		t.Fatalf("ReadBlobsBatch(['']) = (%v, %v)", onlyEmpty, err)
	}
	blobs, err := ReadBlobsBatch(nil, repo, []string{eA.OID, eB.OID, strings.Repeat("0", 40)})
	if err != nil {
		t.Fatalf("ReadBlobsBatch failed: %v", err)
	}
	if len(blobs) != 1 || string(blobs[eA.OID]) != "hello\n" {
		t.Fatalf("unexpected blobs: %+v", blobs)
	}

	// Error propagation on bad exit code.
	_, err = ReadBlobsBatch(fakeRunner{runFn: func(string, []byte, ...string) (GitResult, error) {
		return GitResult{ExitCode: 128, Stderr: []byte("boom")}, nil
	}}, repo, []string{eA.OID})
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
}

func TestProbeOnBeforeWave2HashSnapshot(t *testing.T) {
	t.Parallel()
	dir := testutil.InitTempGitRepo(t)
	mustGit(t, dir, "branch", "-M", "v4")
	writeFile(t, filepath.Join(dir, "keep.go"), []byte("package p\nfunc Keep() int { return 1 }\n"), 0o644)
	writeFile(t, filepath.Join(dir, "dirty.go"), []byte("package p\nfunc Dirty() int { return 1 }\n"), 0o644)
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "commit", "-m", "base")

	mustGit(t, dir, "checkout", "-b", "feat/wave1-cb")
	writeFile(t, filepath.Join(dir, "keep.go"), []byte("package p\nfunc Keep() int { return 2 }\n"), 0o644)
	mustGit(t, dir, "add", "keep.go")
	mustGit(t, dir, "commit", "-m", "feat: update keep")
	writeFile(t, filepath.Join(dir, "dirty.go"), []byte("package p\nfunc Dirty() int { return 9 }\n"), 0o644)
	writeFile(t, filepath.Join(dir, "untracked.go"), []byte("package p\nfunc Untracked() int { return 3 }\n"), 0o644)

	repo, err := DiscoverRepo(dir)
	if err != nil {
		t.Fatalf("DiscoverRepo failed: %v", err)
	}

	var got Wave1Snapshot
	calls := 0
	_, err = Probe(repo, Options{
		TargetRef: "v4",
		OnBeforeWave2Hash: func(snap Wave1Snapshot) {
			calls++
			got = snap
		},
	})
	if err != nil {
		t.Fatalf("Probe failed: %v", err)
	}
	if calls != 1 {
		t.Fatalf("OnBeforeWave2Hash calls = %d, want 1", calls)
	}
	if got.BaseState != BaseResolved || got.Branch != "feat/wave1-cb" || got.NeedMultiBase || got.AmbiguousEmptyDeletes {
		t.Fatalf("unexpected Wave1Snapshot metadata: %+v", got)
	}
	if _, ok := got.StatusPaths["dirty.go"]; !ok {
		t.Fatalf("expected dirty.go in StatusPaths, got %v", got.StatusPaths)
	}
	if _, ok := got.StatusPaths["untracked.go"]; !ok {
		t.Fatalf("expected untracked.go in StatusPaths, got %v", got.StatusPaths)
	}
	if len(got.DiffRecords) != 1 || got.DiffRecords[0].Path != "keep.go" || got.DiffRecords[0].BaseOID == "" || got.DiffRecords[0].HeadOID == "" {
		t.Fatalf("unexpected DiffRecords: %+v", got.DiffRecords)
	}
}

func TestBaseStateError(t *testing.T) {
	if err := BaseStateError(BaseResolved, "v4"); err != nil {
		t.Fatalf("BaseResolved must return nil, got %v", err)
	}
	for _, tc := range []struct {
		state BaseState
		want  string
	}{
		{BaseUnborn, "unborn"},
		{BaseTargetMissing, `"v4" not found locally`},
		{BaseDisjoint, `no common ancestor between "v4" and HEAD`},
		{BaseState("unknown"), "unresolved (unknown)"},
	} {
		err := BaseStateError(tc.state, "v4")
		testutil.AssertErrCode(t, err, errcode.ErrTargetNotFound)
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("BaseStateError(%q) = %q, want substring %q", tc.state, err.Error(), tc.want)
		}
	}
}
