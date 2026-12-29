package release

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/testutil"
)

var (
	relSeedOnce sync.Once
	relSeedDir  string
	relSeedBare string
	relSeedRepo string
	relSeedErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if relSeedDir != "" {
		_ = os.RemoveAll(relSeedDir)
	}
	os.Exit(code)
}

func runGitRelCmd(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
		"GIT_AUTHOR_NAME=MDF Test",
		"GIT_AUTHOR_EMAIL=mdf@example.com",
		"GIT_COMMITTER_NAME=MDF Test",
		"GIT_COMMITTER_EMAIL=mdf@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %v in %s failed: %w\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

func runGitRel(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runGitRelCmd(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func writeRelFile(t *testing.T, repo, rel, content string) {
	t.Helper()
	full := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeRelFileErr(repo, rel, content string) error {
	full := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	return os.WriteFile(full, []byte(content), 0o644)
}

func buildRelRepoSeed() (baseDir, repoDir, bareDir string, err error) {
	baseDir, err = os.MkdirTemp("", "mdf-rel-seed-*")
	if err != nil {
		return "", "", "", err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(baseDir)
		}
	}()
	bareDir = filepath.Join(baseDir, "origin.git")
	repoDir = filepath.Join(baseDir, "repo")
	if err = os.MkdirAll(bareDir, 0o755); err != nil {
		return "", "", "", err
	}
	if err = os.MkdirAll(repoDir, 0o755); err != nil {
		return "", "", "", err
	}
	steps := []struct {
		dir  string
		args []string
	}{
		{bareDir, []string{"init", "--bare", "-b", "v4"}},
		{bareDir, []string{"config", "--local", "gc.auto", "0"}},
		{repoDir, []string{"init", "-b", "v4"}},
		{repoDir, []string{"config", "--local", "user.name", "MDF Test"}},
		{repoDir, []string{"config", "--local", "user.email", "mdf@example.com"}},
		{repoDir, []string{"config", "--local", "gc.auto", "0"}},
		{repoDir, []string{"remote", "add", "origin", bareDir}},
	}
	for _, s := range steps {
		if _, err = runGitRelCmd(s.dir, s.args...); err != nil {
			return "", "", "", err
		}
	}
	if err = writeRelFileErr(repoDir, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\n"); err != nil {
		return "", "", "", err
	}
	if err = writeRelFileErr(repoDir, "app.go", "package main\nfunc v() int { return 1 }\n"); err != nil {
		return "", "", "", err
	}
	for _, args := range [][]string{
		{"add", "."},
		{"commit", "-m", "feat: initial app"},
		{"push", "-u", "origin", "v4"},
	} {
		if _, err = runGitRelCmd(repoDir, args...); err != nil {
			return "", "", "", err
		}
	}
	return baseDir, repoDir, bareDir, nil
}

func copyRelDir(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()
		if mode.IsDir() {
			return os.Mkdir(target, mode.Perm())
		}
		if !mode.IsRegular() {
			return fmt.Errorf("unexpected non-regular entry in seed %q: %s", path, mode)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, mode.Perm())
	})
	if err != nil {
		t.Fatalf("copyRelDir(%q, %q): %v", src, dst, err)
	}
}

func initRelRepoWithBare(t *testing.T) (repoDir, bareDir string) {
	t.Helper()
	relSeedOnce.Do(func() {
		relSeedDir, relSeedRepo, relSeedBare, relSeedErr = buildRelRepoSeed()
	})
	if relSeedErr != nil {
		t.Fatalf("buildRelRepoSeed failed: %v", relSeedErr)
	}
	base := t.TempDir()
	bareDir = filepath.Join(base, "origin.git")
	repoDir = filepath.Join(base, "repo")
	copyRelDir(t, relSeedBare, bareDir)
	copyRelDir(t, relSeedRepo, repoDir)
	runGitRel(t, repoDir, "remote", "set-url", "origin", bareDir)
	return repoDir, bareDir
}

func TestResolveLastTagTopologiesAndEmptyCutpoints(t *testing.T) {
	t.Parallel()
	t.Run("initial zero-tag release and explicit --from-commit", func(t *testing.T) {
		t.Parallel()
		repo, _ := initRelRepoWithBare(t)
		head := runGitRel(t, repo, "rev-parse", "HEAD")

		res, err := ResolveLastTag(ResolveLastTagOptions{
			RepoDir:   repo,
			TargetRef: "v4",
			Cutpoint:  head,
			Version:   "1.0.0",
		})
		if err != nil {
			t.Fatalf("ResolveLastTag initial failed: %v", err)
		}
		if !res.IsInitial || res.DiffBaseOID != EmptyTreeOID {
			t.Fatalf("initial result = %+v", res)
		}
		if err := CheckNonEmptyCutpoint(nil, repo, res.DiffBaseOID, head); err != nil {
			t.Fatalf("CheckNonEmptyCutpoint initial failed: %v", err)
		}

		writeRelFile(t, repo, "app.go", "package main\nfunc v() int { return 2 }\n")
		runGitRel(t, repo, "add", ".")
		runGitRel(t, repo, "commit", "-m", "feat: bump v2")
		head2 := runGitRel(t, repo, "rev-parse", "HEAD")

		resFrom, err := ResolveLastTag(ResolveLastTagOptions{
			RepoDir:    repo,
			TargetRef:  "v4",
			Cutpoint:   head2,
			Version:    "1.0.0",
			FromCommit: head,
		})
		if err != nil || resFrom.DiffBaseOID != head || resFrom.EnumBaseOID != head {
			t.Fatalf("--from-commit result = %+v err=%v", resFrom, err)
		}
	})

	t.Run("Merge vs Squash empty cutpoints, parallel X1, support/* exclusion, and multi-tag SemVer tiebreak", func(t *testing.T) {
		t.Parallel()
		repo, _ := initRelRepoWithBare(t)
		c0 := runGitRel(t, repo, "rev-parse", "HEAD")

		// Release v1.0.0 on branch release/v1.0.0 with stabilization fix F_prev.
		runGitRel(t, repo, "checkout", "-b", "release/v1.0.0")
		writeRelFile(t, repo, "CHANGELOG.md", "# Changelog\n\n## [v1.0.0] - 2026-12-25\n\n### Added\n\n- Initial release\n")
		writeRelFile(t, repo, "app.go", "package main\nfunc v() int { return 10 }\n")
		runGitRel(t, repo, "add", ".")
		runGitRel(t, repo, "commit", "-m", "fix: stabilization for v1.0.0")
		r0 := runGitRel(t, repo, "rev-parse", "HEAD")
		runGitRel(t, repo, "tag", "-a", "v1.0.0", "-m", "Release v1.0.0", r0)
		// Add second higher stable tag on same commit to test SemVer tiebreak.
		runGitRel(t, repo, "tag", "-a", "v1.0.1", "-m", "Release v1.0.1", r0)

		// Side support/1.0 patch tag off R0 (NOT merged into v4).
		runGitRel(t, repo, "checkout", "-b", "support/1.0", r0)
		writeRelFile(t, repo, "patch.go", "package main\nfunc p() {}\n")
		runGitRel(t, repo, "add", ".")
		runGitRel(t, repo, "commit", "-m", "fix: support patch")
		r0Patch := runGitRel(t, repo, "rev-parse", "HEAD")
		runGitRel(t, repo, "tag", "-a", "v1.0.2", "-m", "Release v1.0.2", r0Patch)

		// 1) Historical regression to C0 must fail ERR_RELEASE_INVALID.
		_, err := ResolveLastTag(ResolveLastTagOptions{RepoDir: repo, TargetRef: "v4", Cutpoint: c0, Version: "1.1.0"})
		testutil.AssertErrCode(t, err, ErrReleaseInvalid)

		// 2) Squash R0 into v4 without parallel X1 -> Squash S0 has empty net diff -> blocked!
		runGitRel(t, repo, "checkout", "v4")
		runGitRel(t, repo, "merge", "--squash", r0)
		runGitRel(t, repo, "commit", "-m", "chore: squash release v1.0.0")
		s0 := runGitRel(t, repo, "rev-parse", "HEAD")

		// Squash mode picks R_min = r0 (excluding side support/1.0 patch v1.0.2) and higher tag on r0 (v1.0.1)!
		resSquash, err := ResolveLastTag(ResolveLastTagOptions{RepoDir: repo, TargetRef: "v4", Cutpoint: s0, Version: "1.1.0"})
		if err != nil {
			t.Fatalf("ResolveLastTag squash S0 failed: %v", err)
		}
		if resSquash.LastTag != "v1.0.1" || resSquash.LastTagOID != r0 {
			t.Fatalf("squash winner = %+v, want v1.0.1 at %s (excluding support patch v1.0.2)", resSquash, r0)
		}
		// Empty cutpoint S0 without X1 MUST be rejected!
		err = CheckNonEmptyCutpoint(nil, repo, resSquash.DiffBaseOID, s0)
		testutil.AssertErrCode(t, err, ErrReleaseInvalid)

		// 3) Add parallel X1 on v4 -> non-empty cutpoint passes!
		writeRelFile(t, repo, "feature.go", "package main\nfunc feat() {}\n")
		runGitRel(t, repo, "add", ".")
		runGitRel(t, repo, "commit", "-m", "feat: parallel feature X1")
		c1 := runGitRel(t, repo, "rev-parse", "HEAD")
		if err := CheckNonEmptyCutpoint(nil, repo, resSquash.DiffBaseOID, c1); err != nil {
			t.Fatalf("cutpoint with X1 should pass, got: %v", err)
		}

		// Non-increasing version rejected.
		_, err = ResolveLastTag(ResolveLastTagOptions{RepoDir: repo, TargetRef: "v4", Cutpoint: c1, Version: "1.0.1"})
		testutil.AssertErrCode(t, err, ErrReleaseInvalid)
	})

	t.Run("incomparable fork baselines refuse to guess and allow explicit --from-commit", func(t *testing.T) {
		t.Parallel()
		repo, _ := initRelRepoWithBare(t)
		base := runGitRel(t, repo, "rev-parse", "HEAD")

		// Branch A -> v1.0.0
		runGitRel(t, repo, "checkout", "-b", "branch-a", base)
		writeRelFile(t, repo, "a.go", "package main\n")
		runGitRel(t, repo, "add", ".")
		runGitRel(t, repo, "commit", "-m", "feat: branch A")
		aHead := runGitRel(t, repo, "rev-parse", "HEAD")
		runGitRel(t, repo, "tag", "-a", "v1.0.0", "-m", "Release v1.0.0", aHead)

		// Branch B -> v1.1.0 (incomparable side branch sharing base)
		runGitRel(t, repo, "checkout", "-b", "branch-b", base)
		writeRelFile(t, repo, "b.go", "package main\n")
		runGitRel(t, repo, "add", ".")
		runGitRel(t, repo, "commit", "-m", "feat: branch B")
		bHead := runGitRel(t, repo, "rev-parse", "HEAD")
		runGitRel(t, repo, "tag", "-a", "v1.1.0", "-m", "Release v1.1.0", bHead)

		// Advance v4 with C1.
		runGitRel(t, repo, "checkout", "v4")
		writeRelFile(t, repo, "c.go", "package main\n")
		runGitRel(t, repo, "add", ".")
		runGitRel(t, repo, "commit", "-m", "feat: trunk C1")
		c1 := runGitRel(t, repo, "rev-parse", "HEAD")

		// Divergent side tags off same B_max -> refuse to guess!
		_, err := ResolveLastTag(ResolveLastTagOptions{RepoDir: repo, TargetRef: "v4", Cutpoint: c1, Version: "2.0.0"})
		testutil.AssertErrCode(t, err, ErrReleaseInvalid)

		// Explicit --from-commit succeeds.
		res, err := ResolveLastTag(ResolveLastTagOptions{RepoDir: repo, TargetRef: "v4", Cutpoint: c1, Version: "2.0.0", FromCommit: base})
		if err != nil || res.DiffBaseOID != base {
			t.Fatalf("--from-commit override failed: res=%+v err=%v", res, err)
		}
	})

	t.Run("explicit --from-commit enforces version ordering, cutpoint floor, support isolation, and fork floor", func(t *testing.T) {
		t.Parallel()
		repo, _ := initRelRepoWithBare(t)
		bCommit := runGitRel(t, repo, "rev-parse", "HEAD")

		writeRelFile(t, repo, "c.go", "package main\n")
		runGitRel(t, repo, "add", "c.go")
		runGitRel(t, repo, "commit", "-m", "feat: C")
		cCommit := runGitRel(t, repo, "rev-parse", "HEAD")

		writeRelFile(t, repo, "d.go", "package main\n")
		runGitRel(t, repo, "add", "d.go")
		runGitRel(t, repo, "commit", "-m", "feat: D v1.1.0")
		dCommit := runGitRel(t, repo, "rev-parse", "HEAD")
		runGitRel(t, repo, "tag", "-a", "v1.1.0", "-m", "Release v1.1.0", dCommit)

		// Side support/1.1 patch tag off D (must NOT falsely block trunk 1.2.0).
		runGitRel(t, repo, "checkout", "-b", "support/1.1", dCommit)
		writeRelFile(t, repo, "sup.go", "package main\n")
		runGitRel(t, repo, "add", "sup.go")
		runGitRel(t, repo, "commit", "-m", "fix: support 1.1.5")
		runGitRel(t, repo, "tag", "-a", "v1.1.5", "-m", "Release v1.1.5", "HEAD")

		// Trunk advances to E.
		runGitRel(t, repo, "checkout", "v4")
		writeRelFile(t, repo, "e.go", "package main\n")
		runGitRel(t, repo, "add", "e.go")
		runGitRel(t, repo, "commit", "-m", "feat: E")
		eCommit := runGitRel(t, repo, "rev-parse", "HEAD")

		snap := testutil.SnapshotDir(t, repo)

		// 1) Lower or equal version with explicit --from-commit MUST fail ERR_RELEASE_INVALID naming v1.1.0.
		for _, badVer := range []string{"1.0.9", "1.1.0"} {
			_, err := ResolveLastTag(ResolveLastTagOptions{
				RepoDir: repo, TargetRef: "v4", Cutpoint: eCommit, Version: badVer, FromCommit: dCommit,
			})
			testutil.AssertErrCode(t, err, ErrReleaseInvalid)
			if !strings.Contains(err.Error(), "v1.1.0") {
				t.Fatalf("version %s error %q should name conflicting tag v1.1.0", badVer, err.Error())
			}
		}

		// 2) Cutpoint earlier than or equal to published same-line tag with --from-commit MUST fail naming v1.1.0 & --from.
		for _, badCut := range []string{cCommit, dCommit} {
			_, err := ResolveLastTag(ResolveLastTagOptions{
				RepoDir: repo, TargetRef: "v4", Cutpoint: badCut, Version: "1.3.0", FromCommit: bCommit,
			})
			testutil.AssertErrCode(t, err, ErrReleaseInvalid)
			if !strings.Contains(err.Error(), "v1.1.0") || !strings.Contains(err.Error(), "--from") {
				t.Fatalf("cutpoint %s error %q should name v1.1.0 and --from", badCut[:8], err.Error())
			}
		}
		testutil.AssertRepoUnchanged(t, repo, snap)

		// 3) Paired recovery: trunk 1.2.0 passes (not blocked by side support/1.1 patch v1.1.5) and keeps LastTag=v1.1.0 + explicit DiffBase=dCommit.
		resOK, err := ResolveLastTag(ResolveLastTagOptions{
			RepoDir: repo, TargetRef: "v4", Cutpoint: eCommit, Version: "1.2.0", FromCommit: dCommit,
		})
		if err != nil {
			t.Fatalf("trunk 1.2.0 with --from-commit failed: %v", err)
		}
		if resOK.LastTag != "v1.1.0" || resOK.LastTagOID != dCommit || resOK.DiffBaseOID != dCommit || resOK.EnumBaseOID != dCommit {
			t.Fatalf("unexpected trunk recovery result: %+v", resOK)
		}

		// 4) Support line isolation: trunk v2.0.0 must NOT interfere with support/1.1; same-line v1.1.5 MUST block 1.1.5 and allow 1.1.6.
		writeRelFile(t, repo, "v2.go", "package main\n")
		runGitRel(t, repo, "add", "v2.go")
		runGitRel(t, repo, "commit", "-m", "feat!: trunk v2")
		runGitRel(t, repo, "tag", "-a", "v2.0.0", "-m", "Release v2.0.0", "HEAD")

		runGitRel(t, repo, "checkout", "support/1.1")
		writeRelFile(t, repo, "sup2.go", "package main\n")
		runGitRel(t, repo, "add", "sup2.go")
		runGitRel(t, repo, "commit", "-m", "fix: next support commit")
		supHead := runGitRel(t, repo, "rev-parse", "HEAD")

		supSnap := testutil.SnapshotDir(t, repo)
		_, err = ResolveLastTag(ResolveLastTagOptions{
			RepoDir: repo, TargetRef: "support/1.1", Cutpoint: supHead, Version: "1.1.5", FromCommit: dCommit,
		})
		testutil.AssertErrCode(t, err, ErrReleaseInvalid)
		if !strings.Contains(err.Error(), "v1.1.5") {
			t.Fatalf("support error %q should name v1.1.5", err.Error())
		}
		testutil.AssertRepoUnchanged(t, repo, supSnap)

		// 5) Support line cutpoint equal to or earlier than published tag MUST fail ErrReleaseInvalid naming --from (zero writes).
		_, err = ResolveLastTag(ResolveLastTagOptions{
			RepoDir: repo, TargetRef: "support/1.1", Cutpoint: runGitRel(t, repo, "rev-parse", "v1.1.5^{commit}"), Version: "1.1.6", FromCommit: dCommit,
		})
		testutil.AssertErrCode(t, err, ErrReleaseInvalid)
		if !strings.Contains(err.Error(), "v1.1.5") || !strings.Contains(err.Error(), "--from") {
			t.Fatalf("support duplicate cutpoint error %q should name v1.1.5 and --from", err.Error())
		}
		testutil.AssertRepoUnchanged(t, repo, supSnap)
		_, err = ResolveLastTag(ResolveLastTagOptions{
			RepoDir: repo, TargetRef: "support/1.1", Cutpoint: dCommit, Version: "1.1.6", FromCommit: bCommit,
		})
		testutil.AssertErrCode(t, err, ErrReleaseInvalid)
		if !strings.Contains(err.Error(), "v1.1.5") || !strings.Contains(err.Error(), "--from") {
			t.Fatalf("support regressed cutpoint error %q should name v1.1.5 and --from", err.Error())
		}
		testutil.AssertRepoUnchanged(t, repo, supSnap)

		// True support divergence (unrelated sibling commit off dCommit) stays ErrDeliveryBlocked with zero writes,
		// then recovers cleanly on the same support/1.1 line with supHead and 1.1.6.
		runGitRel(t, repo, "checkout", "-b", "support/1.1-div", dCommit)
		writeRelFile(t, repo, "div.go", "package main\n")
		runGitRel(t, repo, "add", "div.go")
		runGitRel(t, repo, "commit", "-m", "fix: diverged")
		divHead := runGitRel(t, repo, "rev-parse", "HEAD")
		divSnap := testutil.SnapshotDir(t, repo)
		_, err = ResolveLastTag(ResolveLastTagOptions{
			RepoDir: repo, TargetRef: "support/1.1", Cutpoint: divHead, Version: "1.1.6", FromCommit: dCommit,
		})
		testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
		testutil.AssertRepoUnchanged(t, repo, divSnap)

		supOK, err := ResolveLastTag(ResolveLastTagOptions{
			RepoDir: repo, TargetRef: "support/1.1", Cutpoint: supHead, Version: "1.1.6", FromCommit: dCommit,
		})
		if err != nil || supOK.LastTag != "v1.1.5" || supOK.DiffBaseOID != dCommit {
			t.Fatalf("support 1.1.6 recovery = %+v err=%v", supOK, err)
		}

		// 6) Support line initial zero-tag with explicit --from-commit still succeeds.
		supInit, err := ResolveLastTag(ResolveLastTagOptions{
			RepoDir: repo, TargetRef: "support/3.0", Cutpoint: supHead, Version: "3.0.0", FromCommit: dCommit,
		})
		if err != nil || supInit.DiffBaseOID != dCommit || supInit.LastTag != "" {
			t.Fatalf("support initial with --from-commit = %+v err=%v", supInit, err)
		}

		// 7) Fork ambiguity with explicit --from-commit still enforces floorTag (excluding side patch off branch-a),
		// even when an older reachable tag (v0.9.0) sits on forkBase's parent!
		forkRepo, _ := initRelRepoWithBare(t)
		oldCommit := runGitRel(t, forkRepo, "rev-parse", "HEAD")
		runGitRel(t, forkRepo, "tag", "-a", "v0.9.0", "-m", "Release v0.9.0", oldCommit)
		writeRelFile(t, forkRepo, "f.go", "package main\n")
		runGitRel(t, forkRepo, "add", "f.go")
		runGitRel(t, forkRepo, "commit", "-m", "feat: fork base F")
		forkBase := runGitRel(t, forkRepo, "rev-parse", "HEAD")

		runGitRel(t, forkRepo, "checkout", "-b", "branch-a", forkBase)
		writeRelFile(t, forkRepo, "a.go", "package main\n")
		runGitRel(t, forkRepo, "add", "a.go")
		runGitRel(t, forkRepo, "commit", "-m", "feat: branch A")
		aHead := runGitRel(t, forkRepo, "rev-parse", "HEAD")
		runGitRel(t, forkRepo, "tag", "-a", "v1.0.0", "-m", "Release v1.0.0", aHead)
		// Side patch off branch-a (v1.9.0) must be excluded as non-minimal root.
		writeRelFile(t, forkRepo, "apatch.go", "package main\n")
		runGitRel(t, forkRepo, "add", "apatch.go")
		runGitRel(t, forkRepo, "commit", "-m", "fix: patch off A")
		runGitRel(t, forkRepo, "tag", "-a", "v1.9.0", "-m", "Release v1.9.0", "HEAD")

		runGitRel(t, forkRepo, "checkout", "-b", "branch-b", forkBase)
		writeRelFile(t, forkRepo, "b.go", "package main\n")
		runGitRel(t, forkRepo, "add", "b.go")
		runGitRel(t, forkRepo, "commit", "-m", "feat: branch B")
		bHead := runGitRel(t, forkRepo, "rev-parse", "HEAD")
		runGitRel(t, forkRepo, "tag", "-a", "v1.1.0", "-m", "Release v1.1.0", bHead)

		runGitRel(t, forkRepo, "checkout", "v4")
		writeRelFile(t, forkRepo, "c.go", "package main\n")
		runGitRel(t, forkRepo, "add", "c.go")
		runGitRel(t, forkRepo, "commit", "-m", "feat: trunk C\n\nBREAKING CHANGE: fork breaking")
		cFork := runGitRel(t, forkRepo, "rev-parse", "HEAD")

		forkSnap := testutil.SnapshotDir(t, forkRepo)
		for _, badVer := range []string{"1.0.9", "1.1.0"} {
			_, err = ResolveLastTag(ResolveLastTagOptions{
				RepoDir: forkRepo, TargetRef: "v4", Cutpoint: cFork, Version: badVer, FromCommit: forkBase,
			})
			testutil.AssertErrCode(t, err, ErrReleaseInvalid)
			if !strings.Contains(err.Error(), "v1.1.0") {
				t.Fatalf("fork floor error for %s: %q should name v1.1.0", badVer, err.Error())
			}
			testutil.AssertRepoUnchanged(t, forkRepo, forkSnap)
		}
		forkOK, err := ResolveLastTag(ResolveLastTagOptions{
			RepoDir: forkRepo, TargetRef: "v4", Cutpoint: cFork, Version: "1.1.1", FromCommit: forkBase,
		})
		if err != nil || forkOK.DiffBaseOID != forkBase || forkOK.LastTag != "" || forkOK.FloorTag != "v1.1.0" {
			t.Fatalf("fork disambiguation 1.1.1 (with older v0.9.0 and non-minimal v1.9.0) = %+v err=%v", forkOK, err)
		}
		// Reconcile 1.1.1 must compute advice relative to FloorTag v1.1.0 (patch -> warn major), NOT v0.9.0!
		forkInfo, _ := gitprobe.DiscoverRepo(forkRepo)
		forkRec, err := Reconcile(ReconcileOptions{
			RepoRoot: forkRepo, CommonDir: forkInfo.CommonDir, Branch: "release/v1.1.1",
			TargetRef: "v4", Slug: "release-v1.1.1", Version: "1.1.1", FromCommit: forkBase, Date: "2026-12-28", DryRun: true,
		})
		if err != nil {
			t.Fatalf("fork Reconcile 1.1.1 failed: %v", err)
		}
		if forkRec.VersionAdvice == nil || forkRec.VersionAdvice.PreviousVersion != "v1.1.0" || forkRec.VersionAdvice.ActualBump != "patch" || forkRec.VersionAdvice.Sufficient {
			t.Fatalf("fork Reconcile 1.1.1 advice should compare against v1.1.0 as patch, got %+v", forkRec.VersionAdvice)
		}
	})
}

func TestReconcileCompleteVsPartialRevertAndInMemoryNotesGuard(t *testing.T) {
	t.Parallel()
	repo, _ := initRelRepoWithBare(t)
	runGitRel(t, repo, "tag", "-a", "v1.0.0", "-m", "Release v1.0.0", "HEAD")

	// Commit 1: will be completely reverted.
	writeRelFile(t, repo, "temp.go", "package main\nfunc temp() {}\n")
	runGitRel(t, repo, "add", ".")
	runGitRel(t, repo, "commit", "-m", "feat: add temporary helper")
	tempSHA := runGitRel(t, repo, "rev-parse", "HEAD")
	runGitRel(t, repo, "revert", "--no-edit", tempSHA)

	// Commit 2: two files, one later reverted -> partial revert MUST stay!
	writeRelFile(t, repo, "keep.go", "package main\nfunc keep() {}\n")
	writeRelFile(t, repo, "drop.go", "package main\nfunc drop() {}\n")
	runGitRel(t, repo, "add", ".")
	runGitRel(t, repo, "commit", "-m", "feat: add keep and drop")
	partialSHA := runGitRel(t, repo, "rev-parse", "HEAD")
	runGitRel(t, repo, "rm", "drop.go")
	runGitRel(t, repo, "commit", "-m", "Revert \"feat: add keep and drop\"\n\nThis reverts commit "+partialSHA)

	// Pending daily fragment.
	writeRelFile(t, repo, "changes/unreleased/frag-a.md", "---\ncategory: Fixed\nissues:\n  - \"#99\"\n---\n\n- Fix edge case\n")
	runGitRel(t, repo, "add", ".")
	runGitRel(t, repo, "commit", "-m", "docs: add fragment")

	runGitRel(t, repo, "checkout", "-b", "release/v1.1.0")
	// Add invalid release-notes.json -> MUST fail with ZERO disk writes!
	writeRelFile(t, repo, "changes/1.1.0/release-notes.json", `{"project":"X","unknown_key":true}`)
	snap := testutil.SnapshotDir(t, repo)

	repoInfo, err := gitprobe.DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Reconcile(ReconcileOptions{
		RepoRoot:  repo,
		CommonDir: repoInfo.CommonDir,
		Branch:    "release/v1.1.0",
		TargetRef: "v4",
		Slug:      "release-v1.1.0",
		Version:   "1.1.0",
		Date:      "2026-12-26",
	})
	testutil.AssertErrCode(t, err, ErrReleaseNotesInvalid)
	testutil.AssertRepoUnchanged(t, repo, snap)

	// Remove invalid JSON -> consolidate succeeds with zero HTML side effects, excludes complete revert, keeps partial revert & migrates fragment.
	if err := os.Remove(filepath.Join(repo, "changes/1.1.0/release-notes.json")); err != nil {
		t.Fatal(err)
	}
	res, err := Reconcile(ReconcileOptions{
		RepoRoot:  repo,
		CommonDir: repoInfo.CommonDir,
		Branch:    "release/v1.1.0",
		TargetRef: "v4",
		Slug:      "release-v1.1.0",
		Version:   "1.1.0",
		Date:      "2026-12-26",
	})
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	if !res.Written || res.Noop || res.ReleaseNotesHTML != "" || len(res.ExcludedReverts) != 1 {
		t.Fatalf("unexpected Reconcile result: %+v", res)
	}
	clBytes, err := os.ReadFile(filepath.Join(repo, "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	cl := string(clBytes)
	if strings.Contains(cl, "temporary helper") {
		t.Fatalf("complete revert leaked into CHANGELOG:\n%s", cl)
	}
	if !strings.Contains(cl, "add keep and drop") || !strings.Contains(cl, "Fix edge case (#99)") {
		t.Fatalf("expected partial revert and fragment in CHANGELOG:\n%s", cl)
	}
	if _, statErr := os.Stat(filepath.Join(repo, "changes/1.1.0/frag-a.md")); statErr != nil {
		t.Fatalf("migrated fragment missing: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(repo, "changes/unreleased/frag-a.md")); !os.IsNotExist(statErr) {
		t.Fatalf("old unreleased fragment should be removed")
	}

	// Second run is idempotent noop.
	res2, err := Reconcile(ReconcileOptions{
		RepoRoot:  repo,
		CommonDir: repoInfo.CommonDir,
		Branch:    "release/v1.1.0",
		TargetRef: "v4",
		Slug:      "release-v1.1.0",
		Version:   "1.1.0",
		Date:      "2026-12-26",
	})
	if err != nil || res2.Written || !res2.Noop {
		t.Fatalf("second Reconcile = %+v err=%v, want Written=false Noop=true", res2, err)
	}
}

func TestSupportLinePlanEnsureAndSyncTag(t *testing.T) {
	t.Parallel()
	repo, bare := initRelRepoWithBare(t)
	baseCommit := runGitRel(t, repo, "rev-parse", "HEAD")

	// 1) Empty support line -> ERR_TARGET_NOT_FOUND with zero .git writes.
	snapEmpty := testutil.SnapshotDir(t, repo)
	_, err := PlanSupportLine(SupportLineOptions{RepoDir: repo, Line: "1.2"})
	testutil.AssertErrCode(t, err, errcode.ErrTargetNotFound)
	testutil.AssertRepoUnchanged(t, repo, snapEmpty)

	// 2) Create remote-only annotated tag v1.2.0 and leading remote branch support/1.2 via second clone.
	other := filepath.Join(t.TempDir(), "other")
	runGitRel(t, filepath.Dir(other), "clone", bare, other)
	runGitRel(t, other, "config", "--local", "user.name", "MDF Test")
	runGitRel(t, other, "config", "--local", "user.email", "mdf@example.com")
	runGitRel(t, other, "checkout", "-b", "support/1.2", baseCommit)
	writeRelFile(t, other, "app.go", "package main\nfunc v() int { return 120 }\n")
	writeRelFile(t, other, "CHANGELOG.md", "# Changelog\n\n## [v1.2.0] - 2026-12-25\n\n### Fixed\n\n- Patch zero\n")
	runGitRel(t, other, "add", ".")
	runGitRel(t, other, "commit", "-m", "fix: v1.2.0")
	t120Commit := runGitRel(t, other, "rev-parse", "HEAD")
	runGitRel(t, other, "tag", "-a", "v1.2.0", "-m", "Release v1.2.0", t120Commit)

	writeRelFile(t, other, "app.go", "package main\nfunc v() int { return 121 }\n")
	writeRelFile(t, other, "CHANGELOG.md", "# Changelog\n\n## [v1.2.1] - 2026-12-26\n\n### Fixed\n\n- Patch one\n\n## [v1.2.0] - 2026-12-25\n\n### Fixed\n\n- Patch zero\n")
	writeRelFile(t, other, "changes/1.2.1/patch.md", "---\ncategory: Fixed\n---\n\n- Patch one\n")
	runGitRel(t, other, "add", ".")
	runGitRel(t, other, "commit", "-m", "fix: v1.2.1")
	oCommit := runGitRel(t, other, "rev-parse", "HEAD")
	runGitRel(t, other, "push", "origin", "support/1.2", "refs/tags/v1.2.0")

	// PlanSupportLine MUST be 100% read-only (zero .git writes) and peel annotated v1.2.0 to t120Commit!
	snapBeforePlan := testutil.SnapshotDir(t, repo)
	plan, err := PlanSupportLine(SupportLineOptions{RepoDir: repo, Line: "1.2"})
	if err != nil {
		t.Fatalf("PlanSupportLine failed: %v", err)
	}
	testutil.AssertRepoUnchanged(t, repo, snapBeforePlan)
	if plan.RemoteOID != oCommit || plan.MaxTag != "v1.2.0" || plan.MaxTagOID != t120Commit || !plan.NeedsFetch {
		t.Fatalf("unexpected plan: %+v", plan)
	}

	// EnsureSupportLine fetches on demand with --no-tags --no-write-fetch-head and aligns support/1.2 -> O!
	res, err := EnsureSupportLine(SupportLineOptions{RepoDir: repo, Line: "1.2"}, plan)
	if err != nil {
		t.Fatalf("EnsureSupportLine failed: %v", err)
	}
	if res.BaseOID != oCommit || !res.Created || !res.Fetched {
		t.Fatalf("unexpected EnsureSupportLine result: %+v", res)
	}
	// Verify local refs/tags/v1.2.0 was NOT written and FETCH_HEAD was NOT created!
	if tagsOut := runGitRel(t, repo, "tag", "-l"); tagsOut != "" {
		t.Fatalf("EnsureSupportLine must not write local tags, got: %q", tagsOut)
	}
	if _, fhErr := os.Stat(filepath.Join(repo, ".git", "FETCH_HEAD")); !os.IsNotExist(fhErr) {
		t.Fatalf("EnsureSupportLine must not write FETCH_HEAD")
	}

	// 3) Publish annotated v1.2.1 on support/1.2 in repo -> then SyncChangelogFromTag on v4!
	pubRes, err := Publish(context.Background(), PublishOptions{
		RepoRoot:     repo,
		Branch:       "support/1.2",
		TargetRef:    "support/1.2",
		Version:      "1.2.1",
		TargetCommit: oCommit,
		MergeMode:    "pr",
		Remote:       "origin",
		HasForge:     false,
	})
	if err != nil {
		t.Fatalf("Publish on support/1.2 failed: %v", err)
	}
	if pubRes.Status != "published" || pubRes.CIStatus != "skipped_non_forge_remote" {
		t.Fatalf("unexpected publish result: %+v", pubRes)
	}

	// Retry publish -> idempotent already_published.
	pubRes2, err := Publish(context.Background(), PublishOptions{
		RepoRoot:     repo,
		Branch:       "support/1.2",
		TargetRef:    "support/1.2",
		Version:      "1.2.1",
		TargetCommit: oCommit,
		MergeMode:    "pr",
		Remote:       "origin",
		HasForge:     false,
	})
	if err != nil || pubRes2.Status != "already_published" {
		t.Fatalf("idempotent publish = %+v err=%v", pubRes2, err)
	}

	// SyncChangelogFromTag on v4 branch: carries ONLY CHANGELOG.md + changes/1.2.1/patch.md, NOT app.go!
	runGitRel(t, repo, "checkout", "-b", "chore/sync-1.2.1", "v4")
	syncRes, err := SyncChangelogFromTag(SyncTagOptions{RepoRoot: repo, Tag: "v1.2.1"})
	if err != nil {
		t.Fatalf("SyncChangelogFromTag failed: %v", err)
	}
	if !syncRes.Written || syncRes.Noop {
		t.Fatalf("unexpected syncRes: %+v", syncRes)
	}
	appBytes, _ := os.ReadFile(filepath.Join(repo, "app.go"))
	if !strings.Contains(string(appBytes), "return 1") {
		t.Fatalf("SyncChangelogFromTag must not touch app.go, got:\n%s", string(appBytes))
	}
	if _, statErr := os.Stat(filepath.Join(repo, "changes/1.2.1/patch.md")); statErr != nil {
		t.Fatalf("synced archive file missing: %v", statErr)
	}
	// Second sync is noop.
	syncRes2, err := SyncChangelogFromTag(SyncTagOptions{RepoRoot: repo, Tag: "v1.2.1"})
	if err != nil || syncRes2.Written || !syncRes2.Noop {
		t.Fatalf("second sync = %+v err=%v, want noop", syncRes2, err)
	}
	// Conflicting section rejected with zero writes.
	writeRelFile(t, repo, "CHANGELOG.md", "# Changelog\n\n## [v1.2.1] - 2026-12-26\n\n### Fixed\n\n- Different entry\n")
	snapConflict := testutil.SnapshotDir(t, repo)
	_, err = SyncChangelogFromTag(SyncTagOptions{RepoRoot: repo, Tag: "v1.2.1"})
	testutil.AssertErrCode(t, err, ErrReleaseInvalid)
	testutil.AssertRepoUnchanged(t, repo, snapConflict)
}

func TestPublishTagConflictAndCIZeroDowngrade(t *testing.T) {
	t.Parallel()
	repo, _ := initRelRepoWithBare(t)
	writeRelFile(t, repo, "CHANGELOG.md", "# Changelog\n\n## [v2.0.0] - 2026-12-26\n\n### Added\n\n- Major release\n")
	writeRelFile(t, repo, ".github/workflows/ci.yml", "name: CI\non: [push]\n")
	runGitRel(t, repo, "add", ".")
	runGitRel(t, repo, "commit", "-m", "chore: release v2.0.0")
	rCommit := runGitRel(t, repo, "rev-parse", "HEAD")

	// 1) local mode + --require-checks -> ERR_INVALID_USAGE.
	_, err := Publish(context.Background(), PublishOptions{
		RepoRoot:      repo,
		Version:       "2.0.0",
		TargetCommit:  rCommit,
		MergeMode:     "local",
		RequireChecks: true,
	})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

	// 2) pr mode local bare + --require-checks (no WatchChecks) -> ERR_FORGE_UNAVAILABLE (zero downgrade).
	_, err = Publish(context.Background(), PublishOptions{
		RepoRoot:      repo,
		Branch:        "v4",
		Version:       "2.0.0",
		TargetCommit:  rCommit,
		MergeMode:     "pr",
		RequireChecks: true,
	})
	testutil.AssertErrCode(t, err, errcode.ErrForgeUnavailable)

	// 3) Forge auth error propagates verbatim, zero tag created.
	_, err = Publish(context.Background(), PublishOptions{
		RepoRoot:     repo,
		Branch:       "v4",
		Version:      "2.0.0",
		TargetCommit: rCommit,
		MergeMode:    "pr",
		HasForge:     true,
		WatchChecks: func(_ context.Context, _ string, _ bool) (CommitCIOutcome, error) {
			return CommitCIOutcome{}, errcode.New(errcode.ErrForgeAuth, "bad token")
		},
	})
	testutil.AssertErrCode(t, err, errcode.ErrForgeAuth)

	// 4) Pending (--no-watch) and ci_failed -> ERR_DELIVERY_BLOCKED, zero tag created.
	for _, st := range []string{"pending", "ci_failed", "timeout"} {
		_, err = Publish(context.Background(), PublishOptions{
			RepoRoot:     repo,
			Branch:       "v4",
			Version:      "2.0.0",
			TargetCommit: rCommit,
			MergeMode:    "pr",
			HasForge:     true,
			WatchChecks: func(_ context.Context, _ string, _ bool) (CommitCIOutcome, error) {
				return CommitCIOutcome{Status: st, Detail: st}, nil
			},
		})
		testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
	}
	if tags := runGitRel(t, repo, "tag", "-l"); tags != "" {
		t.Fatalf("no tags should exist after blocked publish, got %q", tags)
	}

	// 5) Lightweight tag conflict -> ERR_RELEASE_TAG_CONFLICT without overwriting!
	runGitRel(t, repo, "tag", "v2.0.0", rCommit)
	_, err = Publish(context.Background(), PublishOptions{
		RepoRoot:     repo,
		Version:      "2.0.0",
		TargetCommit: rCommit,
		MergeMode:    "local",
	})
	testutil.AssertErrCode(t, err, ErrReleaseTagConflict)

	// 6) Annotated tag pointing to wrong commit or wrong message body -> ERR_RELEASE_TAG_CONFLICT!
	runGitRel(t, repo, "tag", "-d", "v2.0.0")
	parent := runGitRel(t, repo, "rev-parse", rCommit+"~1")
	runGitRel(t, repo, "tag", "-a", "v2.0.0", "-m", "Release v2.0.0", parent)
	_, err = Publish(context.Background(), PublishOptions{
		RepoRoot:     repo,
		Version:      "2.0.0",
		TargetCommit: rCommit,
		MergeMode:    "local",
	})
	testutil.AssertErrCode(t, err, ErrReleaseTagConflict)

	runGitRel(t, repo, "tag", "-d", "v2.0.0")
	runGitRel(t, repo, "tag", "-a", "v2.0.0", "-m", "Wrong Tag Body", rCommit)
	_, err = Publish(context.Background(), PublishOptions{
		RepoRoot:     repo,
		Version:      "2.0.0",
		TargetCommit: rCommit,
		MergeMode:    "local",
	})
	testutil.AssertErrCode(t, err, ErrReleaseTagConflict)

	// 7) --dry-run produces dry_run with zero tag creation; local mode publishes & retries idempotently.
	runGitRel(t, repo, "tag", "-d", "v2.0.0")
	dryRes, err := Publish(context.Background(), PublishOptions{
		RepoRoot:     repo,
		Version:      "2.0.0",
		TargetCommit: rCommit,
		MergeMode:    "local",
		DryRun:       true,
	})
	if err != nil || dryRes.Status != "dry_run" || runGitRel(t, repo, "tag", "-l") != "" {
		t.Fatalf("dry-run publish = %+v err=%v", dryRes, err)
	}
	locRes, err := Publish(context.Background(), PublishOptions{
		RepoRoot:     repo,
		Version:      "2.0.0",
		TargetCommit: rCommit,
		MergeMode:    "local",
	})
	if err != nil || locRes.Status != "published" {
		t.Fatalf("local publish = %+v err=%v", locRes, err)
	}
	locRes2, err := Publish(context.Background(), PublishOptions{
		RepoRoot:     repo,
		Version:      "2.0.0",
		TargetCommit: rCommit,
		MergeMode:    "local",
	})
	if err != nil || locRes2.Status != "already_published" {
		t.Fatalf("local idempotent publish = %+v err=%v", locRes2, err)
	}

	// 8) Provider-isolated workflow detection, read-error propagation, and GitLab no-root-file check (#180):
	glRepo, _ := initRelRepoWithBare(t)
	writeRelFile(t, glRepo, "CHANGELOG.md", "# Changelog\n\n## [v2.0.0] - 2026-12-26\n\n### Added\n\n- GitLab release\n")
	writeRelFile(t, glRepo, ".gitlab-ci.yml", "stages: [test]\n")
	runGitRel(t, glRepo, "add", ".")
	runGitRel(t, glRepo, "commit", "-m", "chore: add root .gitlab-ci.yml")
	runGitRel(t, glRepo, "push", "-u", "origin", "v4")
	glCommit := runGitRel(t, glRepo, "rev-parse", "HEAD")

	if has, err := CommitHasWorkflows(nil, glRepo, glCommit, "gitlab"); err != nil || !has {
		t.Fatalf("expected gitlab provider to detect root .gitlab-ci.yml blob, got (%v, %v)", has, err)
	}
	if has, err := CommitHasWorkflows(nil, glRepo, glCommit, "github"); err != nil || has {
		t.Fatalf("github provider must ignore .gitlab-ci.yml, got (%v, %v)", has, err)
	}

	// GitLab ls-tree exit 128 MUST fail ERR_DELIVERY_BLOCKED with zero repo writes, then recover cleanly on same commit.
	failLSTree := true
	lsRunner := &lsTreeFailRunner{GitRunner: gitprobe.ExecGitRunner{}, shouldFail: &failLSTree}
	glBaseOpts := PublishOptions{
		RepoRoot:      glRepo,
		Branch:        "v4",
		Version:       "2.0.0",
		TargetCommit:  glCommit,
		MergeMode:     "pr",
		HasForge:      true,
		ForgeProvider: "gitlab",
		Runner:        lsRunner,
	}
	snapLS := testutil.SnapshotDir(t, glRepo)
	optsFail := glBaseOpts
	optsFail.WatchChecks = func(_ context.Context, _ string, _ bool) (CommitCIOutcome, error) {
		t.Fatalf("WatchChecks must not run when workflow ls-tree fails")
		return CommitCIOutcome{}, nil
	}
	_, err = Publish(context.Background(), optsFail)
	testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
	testutil.AssertRepoUnchanged(t, glRepo, snapLS)

	// GitHub-only repo with .gitlab-ci.yml skips CI (still ignores standalone .gitlab-ci.yml), checked before tagging glRepo.
	failLSTree = false
	optsGHOnly := glBaseOpts
	optsGHOnly.ForgeProvider = "github"
	optsGHOnly.WatchChecks = func(_ context.Context, _ string, _ bool) (CommitCIOutcome, error) {
		t.Fatalf("github provider must not invoke WatchChecks for .gitlab-ci.yml-only repo")
		return CommitCIOutcome{}, nil
	}
	ghOnlyRes, err := Publish(context.Background(), optsGHOnly)
	if err != nil || ghOnlyRes.CIStatus != "skipped_no_workflows" {
		t.Fatalf("github-only publish with .gitlab-ci.yml = (%+v, %v)", ghOnlyRes, err)
	}
	// Remove the tag created by the GitHub-only dry-check so the GitLab recovery runs on clean untagged glCommit.
	runGitRel(t, glRepo, "tag", "-d", "v2.0.0")
	runGitRel(t, glRepo, "push", "origin", ":refs/tags/v2.0.0")

	// Paired recovery on same commit: ls-tree readable -> WatchChecks called with requireChecks=true -> fail -> pass.
	var seenReqChecks bool
	optsGLFail := glBaseOpts
	optsGLFail.WatchChecks = func(_ context.Context, sha string, reqChecks bool) (CommitCIOutcome, error) {
		seenReqChecks = reqChecks
		if sha != glCommit {
			t.Fatalf("WatchChecks sha=%s, want %s", sha, glCommit)
		}
		return CommitCIOutcome{Status: "ci_failed", Detail: "pipeline:push"}, nil
	}
	_, err = Publish(context.Background(), optsGLFail)
	testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
	if !seenReqChecks {
		t.Fatalf("gitlab publish with root .gitlab-ci.yml must pass requireChecks=true")
	}
	if tags := runGitRel(t, glRepo, "tag", "-l"); tags != "" {
		t.Fatalf("no tags should be created on blocked gitlab publish, got %q", tags)
	}
	optsGLPass := glBaseOpts
	optsGLPass.WatchChecks = func(_ context.Context, _ string, _ bool) (CommitCIOutcome, error) {
		return CommitCIOutcome{Status: "checks_passed"}, nil
	}
	okGL, err := Publish(context.Background(), optsGLPass)
	if err != nil || okGL.Status != "published" || okGL.CIStatus != "passed" {
		t.Fatalf("gitlab publish recovery failed: (%+v, %v)", okGL, err)
	}

	// Subdirectory sub/.gitlab-ci.yml, directory .gitlab-ci.yml/, and .github/workflows/ci.yml must NOT trigger gitlab hasWorkflows;
	// yet GitLab publish without root file still invokes WatchChecks with requireChecks=false (no wait on empty, blocks on failure).
	glNegRepo, _ := initRelRepoWithBare(t)
	writeRelFile(t, glNegRepo, "CHANGELOG.md", "# Changelog\n\n## [v2.0.0] - 2026-12-26\n\n### Added\n\n- No root gitlab ci\n")
	writeRelFile(t, glNegRepo, "sub/.gitlab-ci.yml", "stages: [test]\n")
	writeRelFile(t, glNegRepo, ".gitlab-ci.yml/nested.yml", "stages: [test]\n")
	writeRelFile(t, glNegRepo, ".github/workflows/ci.yml", "name: CI\n")
	runGitRel(t, glNegRepo, "add", ".")
	runGitRel(t, glNegRepo, "commit", "-m", "chore: non-root gitlab and github workflow")
	glNegCommit := runGitRel(t, glNegRepo, "rev-parse", "HEAD")
	if has, err := CommitHasWorkflows(nil, glNegRepo, glNegCommit, "gitlab"); err != nil || has {
		t.Fatalf("gitlab provider must reject subdir, directory .gitlab-ci.yml/, and .github/workflows/*, got (%v, %v)", has, err)
	}
	if has, err := CommitHasWorkflows(nil, glNegRepo, glNegCommit, "github"); err != nil || !has {
		t.Fatalf("github provider must still detect .github/workflows/ci.yml, got (%v, %v)", has, err)
	}
	var negReqChecks bool
	_, err = Publish(context.Background(), PublishOptions{
		RepoRoot:      glNegRepo,
		Branch:        "v4",
		Version:       "2.0.0",
		TargetCommit:  glNegCommit,
		MergeMode:     "pr",
		HasForge:      true,
		ForgeProvider: "gitlab",
		WatchChecks: func(_ context.Context, _ string, reqChecks bool) (CommitCIOutcome, error) {
			negReqChecks = reqChecks
			return CommitCIOutcome{Status: "ci_failed", Detail: "pipeline:external"}, nil
		},
	})
	testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
	if negReqChecks {
		t.Fatalf("gitlab publish without root .gitlab-ci.yml must pass requireChecks=false")
	}
	if tags := runGitRel(t, glNegRepo, "tag", "-l"); tags != "" {
		t.Fatalf("no tags should be created when external pipeline fails, got %q", tags)
	}
	// Paired recovery when checks truly empty (WatchChecks returns checks_passed on first poll with reqChecks=false).
	okNoRoot, err := Publish(context.Background(), PublishOptions{
		RepoRoot:      glNegRepo,
		Branch:        "v4",
		Version:       "2.0.0",
		TargetCommit:  glNegCommit,
		MergeMode:     "pr",
		HasForge:      true,
		ForgeProvider: "gitlab",
		WatchChecks: func(_ context.Context, _ string, reqChecks bool) (CommitCIOutcome, error) {
			if reqChecks {
				t.Fatalf("expected requireChecks=false for no-root-file recovery")
			}
			return CommitCIOutcome{Status: "checks_passed"}, nil
		},
	})
	if err != nil || okNoRoot.Status != "published" {
		t.Fatalf("no-root-file recovery failed: (%+v, %v)", okNoRoot, err)
	}
}

type lsTreeFailRunner struct {
	gitprobe.GitRunner
	shouldFail *bool
}

func (r *lsTreeFailRunner) Run(dir string, stdin []byte, args ...string) (gitprobe.GitResult, error) {
	if r.shouldFail != nil && *r.shouldFail {
		for _, a := range args {
			if a == "ls-tree" {
				return gitprobe.GitResult{ExitCode: 128, Stderr: []byte("fatal: simulated ls-tree error")}, nil
			}
		}
	}
	return r.GitRunner.Run(dir, stdin, args...)
}

func TestSupportLineDivergenceDirtyTreeAndRemoteOnlyFailure(t *testing.T) {
	t.Parallel()
	repo, bare := initRelRepoWithBare(t)
	base := runGitRel(t, repo, "rev-parse", "HEAD")

	// Create local support/1.2 on base + commit L1, and push v1.2.0 on base.
	runGitRel(t, repo, "tag", "-a", "v1.2.0", "-m", "Release v1.2.0", base)
	runGitRel(t, repo, "push", "origin", "refs/tags/v1.2.0")

	// Remote has diverged commit O1 on support/1.2 via second clone.
	other := filepath.Join(t.TempDir(), "other")
	runGitRel(t, filepath.Dir(other), "clone", bare, other)
	runGitRel(t, other, "config", "--local", "user.name", "MDF Test")
	runGitRel(t, other, "config", "--local", "user.email", "mdf@example.com")
	runGitRel(t, other, "checkout", "-b", "support/1.2", base)
	writeRelFile(t, other, "remote.txt", "remote\n")
	runGitRel(t, other, "add", ".")
	runGitRel(t, other, "commit", "-m", "fix: remote commit")
	runGitRel(t, other, "push", "origin", "support/1.2")

	// Local also has a diverged commit L1 on support/1.2 (checked out in a worktree).
	supWT := filepath.Join(t.TempDir(), "sup-12")
	runGitRel(t, repo, "worktree", "add", "-b", "support/1.2", supWT, base)
	writeRelFile(t, supWT, "local.txt", "local\n")
	runGitRel(t, supWT, "add", ".")
	runGitRel(t, supWT, "commit", "-m", "fix: local diverged commit")
	localBefore := runGitRel(t, repo, "rev-parse", "refs/heads/support/1.2")
	trunkBefore := runGitRel(t, repo, "rev-parse", "refs/heads/v4")

	// PlanSupportLine succeeds read-only (remote commit O1 not fetched yet), then EnsureSupportLine
	// fetches O1 (--no-tags --no-write-fetch-head) and rejects divergence WITHOUT touching support/1.2, trunk, tags, or FETCH_HEAD!
	plan, err := PlanSupportLine(SupportLineOptions{RepoDir: repo, Line: "1.2"})
	if err != nil {
		t.Fatalf("PlanSupportLine failed: %v", err)
	}
	_, err = EnsureSupportLine(SupportLineOptions{RepoDir: repo, Line: "1.2"}, plan)
	testutil.AssertErrCode(t, err, errcode.ErrDeliveryBlocked)
	if runGitRel(t, repo, "rev-parse", "refs/heads/support/1.2") != localBefore {
		t.Fatal("EnsureSupportLine modified refs/heads/support/1.2 on divergence rejection")
	}
	if runGitRel(t, repo, "rev-parse", "refs/heads/v4") != trunkBefore {
		t.Fatal("EnsureSupportLine modified trunk on divergence rejection")
	}
	if _, fhErr := os.Stat(filepath.Join(repo, ".git", "FETCH_HEAD")); !os.IsNotExist(fhErr) {
		t.Fatal("EnsureSupportLine wrote FETCH_HEAD on divergence rejection")
	}

	// Now reset local support/1.2 to base (can FF to O1) and make supWT dirty -> PlanSupportLine rejects ERR_WORKTREE_UNCLEAN zero-write!
	runGitRel(t, supWT, "reset", "--hard", base)
	writeRelFile(t, supWT, "dirty.txt", "uncommitted\n")
	snapDirty := testutil.SnapshotDir(t, repo)
	_, err = PlanSupportLine(SupportLineOptions{RepoDir: repo, Line: "1.2"})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeUnclean)
	testutil.AssertRepoUnchanged(t, repo, snapDirty)

	// Clean supWT -> PlanSupportLine + EnsureSupportLine fast-forwards checked-out support/1.2 cleanly!
	_ = os.Remove(filepath.Join(supWT, "dirty.txt"))
	planOK, err := PlanSupportLine(SupportLineOptions{RepoDir: repo, Line: "1.2"})
	if err != nil {
		t.Fatalf("PlanSupportLine recovery failed: %v", err)
	}
	resOK, err := EnsureSupportLine(SupportLineOptions{RepoDir: repo, Line: "1.2"}, planOK)
	if err != nil || !resOK.Updated {
		t.Fatalf("EnsureSupportLine FF recovery failed: res=%+v err=%v", resOK, err)
	}

	// ResolveLastTag on support/1.2: wrong minor version, non-increasing version, and forked tag guard.
	_, err = ResolveLastTag(ResolveLastTagOptions{RepoDir: repo, TargetRef: "support/1.2", Cutpoint: resOK.BaseOID, Version: "1.3.0"})
	testutil.AssertErrCode(t, err, ErrReleaseInvalid)
	_, err = ResolveLastTag(ResolveLastTagOptions{RepoDir: repo, TargetRef: "support/1.2", Cutpoint: resOK.BaseOID, Version: "1.2.0"})
	testutil.AssertErrCode(t, err, ErrReleaseInvalid)
	if lt, err := ResolveLastTag(ResolveLastTagOptions{RepoDir: repo, TargetRef: "support/1.2", Cutpoint: resOK.BaseOID, Version: "1.2.1"}); err != nil || lt.LastTag != "v1.2.0" {
		t.Fatalf("support/1.2 ResolveLastTag = %+v err=%v", lt, err)
	}
}

func TestReconcileUnreleasedManualPolishAndDryRunCheck(t *testing.T) {
	t.Parallel()
	repo, _ := initRelRepoWithBare(t)
	writeRelFile(t, repo, "CHANGELOG.md", "# Changelog\n\n## Unreleased\n\n### Added\n\n- Manual unreleased item\n")
	runGitRel(t, repo, "add", ".")
	runGitRel(t, repo, "commit", "-m", "docs: add unreleased section")
	runGitRel(t, repo, "checkout", "-b", "release/v1.0.0")

	repoInfo, _ := gitprobe.DiscoverRepo(repo)
	// DryRun and CheckOnly do not touch disk.
	snap := testutil.SnapshotDir(t, repo)
	dryRes, err := Reconcile(ReconcileOptions{
		RepoRoot: repo, CommonDir: repoInfo.CommonDir, Branch: "release/v1.0.0",
		TargetRef: "v4", Slug: "release-v1.0.0", Version: "1.0.0", Date: "2026-12-26", DryRun: true,
	})
	if err != nil || dryRes.Status != "dry_run" || dryRes.Written {
		t.Fatalf("DryRun reconcile = %+v err=%v", dryRes, err)
	}
	chkRes, err := Reconcile(ReconcileOptions{
		RepoRoot: repo, CommonDir: repoInfo.CommonDir, Branch: "release/v1.0.0",
		TargetRef: "v4", Slug: "release-v1.0.0", Version: "1.0.0", Date: "2026-12-26", CheckOnly: true,
	})
	if err != nil || chkRes.Status != "out_of_date" {
		t.Fatalf("CheckOnly reconcile = %+v err=%v", chkRes, err)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)

	// Real consolidate -> consumes ## Unreleased.
	res, err := Reconcile(ReconcileOptions{
		RepoRoot: repo, CommonDir: repoInfo.CommonDir, Branch: "release/v1.0.0",
		TargetRef: "v4", Slug: "release-v1.0.0", Version: "1.0.0", Date: "2026-12-26",
	})
	if err != nil || !res.Written {
		t.Fatalf("Reconcile failed: %+v err=%v", res, err)
	}
	// Human polishes CHANGELOG.md & commits, then adds stabilization fix commit!
	writeRelFile(t, repo, "CHANGELOG.md", "# Changelog\n\n## Unreleased\n\n## [v1.0.0] - 2026-12-26\n\n### Added\n\n- Polished human release note\n")
	runGitRel(t, repo, "add", "CHANGELOG.md")
	runGitRel(t, repo, "commit", "-m", "docs: polish v1.0.0 changelog")
	writeRelFile(t, repo, "app.go", "package main\nfunc v() int { return 99 }\n")
	runGitRel(t, repo, "add", "app.go")
	runGitRel(t, repo, "commit", "-m", "fix(core): stabilization fix")

	// Re-run consolidate -> preserves "Polished human release note" AND appends ONLY stabilization fix!
	res2, err := Reconcile(ReconcileOptions{
		RepoRoot: repo, CommonDir: repoInfo.CommonDir, Branch: "release/v1.0.0",
		TargetRef: "v4", Slug: "release-v1.0.0", Version: "1.0.0", Date: "2026-12-26",
	})
	if err != nil || !res2.Written {
		t.Fatalf("Reconcile stabilization increment failed: %+v err=%v", res2, err)
	}
	clBytes, _ := os.ReadFile(filepath.Join(repo, "CHANGELOG.md"))
	cl := string(clBytes)
	if !strings.Contains(cl, "Polished human release note") || !strings.Contains(cl, "core: stabilization fix") {
		t.Fatalf("expected polished entry + stabilization fix in CHANGELOG:\n%s", cl)
	}

	// CheckOnly after up-to-date -> status == "valid".
	chkValid, err := Reconcile(ReconcileOptions{
		RepoRoot: repo, CommonDir: repoInfo.CommonDir, Branch: "release/v1.0.0",
		TargetRef: "v4", Slug: "release-v1.0.0", Version: "1.0.0", Date: "2026-12-26", CheckOnly: true,
	})
	if err != nil || chkValid.Status != "valid" {
		t.Fatalf("CheckOnly valid = %+v err=%v", chkValid, err)
	}
}

func TestReconcileB1SameFileCompleteRevertNoFFMergeAndPartialRevert(t *testing.T) {
	t.Parallel()
	repo, _ := initRelRepoWithBare(t)
	runGitRel(t, repo, "tag", "-a", "v1.0.0", "-m", "Release v1.0.0", "HEAD")

	// Commit A: modifies app.go (retained).
	writeRelFile(t, repo, "app.go", "package main\nfunc v() int { return 1 }\nfunc a() int { return 1 }\n")
	runGitRel(t, repo, "add", "app.go")
	runGitRel(t, repo, "commit", "-m", "feat: add a")

	// Commit B on side branch: modifies shared app.go AND adds temp.go, merged via --no-ff, then completely reverted!
	runGitRel(t, repo, "checkout", "-b", "b-revert")
	writeRelFile(t, repo, "app.go", "package main\nfunc v() int { return 1 }\nfunc a() int { return 1 }\nfunc b() int { return 2 }\n")
	writeRelFile(t, repo, "temp.go", "package main\nfunc temp() {}\n")
	runGitRel(t, repo, "add", ".")
	runGitRel(t, repo, "commit", "-m", "feat: temp b")
	bSHA := runGitRel(t, repo, "rev-parse", "HEAD")

	runGitRel(t, repo, "checkout", "v4")
	runGitRel(t, repo, "merge", "--no-ff", "b-revert", "-m", "Merge branch 'b-revert' into v4")
	runGitRel(t, repo, "revert", "--no-edit", bSHA)

	// Commit C: adds two functions in shared app.go, then partially reverted (only drop removed, keep stays).
	writeRelFile(t, repo, "app.go", "package main\nfunc v() int { return 1 }\nfunc a() int { return 1 }\nfunc keep() {}\nfunc drop() {}\n")
	runGitRel(t, repo, "add", "app.go")
	runGitRel(t, repo, "commit", "-m", "feat: add keep and drop in app")
	cSHA := runGitRel(t, repo, "rev-parse", "HEAD")
	writeRelFile(t, repo, "app.go", "package main\nfunc v() int { return 1 }\nfunc a() int { return 1 }\nfunc keep() {}\n")
	runGitRel(t, repo, "add", "app.go")
	runGitRel(t, repo, "commit", "-m", "Revert \"feat: add keep and drop in app\"\n\nThis reverts commit "+cSHA)

	runGitRel(t, repo, "checkout", "-b", "release/v1.1.0")
	repoInfo, err := gitprobe.DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Reconcile(ReconcileOptions{
		RepoRoot: repo, CommonDir: repoInfo.CommonDir, Branch: "release/v1.1.0",
		TargetRef: "v4", Slug: "release-v1.1.0", Version: "1.1.0", Date: "2026-12-26",
	})
	if err != nil {
		t.Fatalf("Reconcile B1 failed: %v", err)
	}
	if len(res.ExcludedReverts) != 1 || res.ExcludedReverts[0] != bSHA[:8] {
		t.Fatalf("ExcludedReverts = %v, want [%s]", res.ExcludedReverts, bSHA[:8])
	}
	clBytes, err := os.ReadFile(filepath.Join(repo, "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	cl := string(clBytes)
	if !strings.Contains(cl, "- add a") {
		t.Fatalf("CHANGELOG missing retained commit A:\n%s", cl)
	}
	if !strings.Contains(cl, "- add keep and drop in app") {
		t.Fatalf("CHANGELOG missing same-file partial revert commit C:\n%s", cl)
	}
	if strings.Contains(cl, "temp b") {
		t.Fatalf("CHANGELOG leaked completely reverted commit B:\n%s", cl)
	}
	if strings.Contains(cl, "Merge branch") {
		t.Fatalf("CHANGELOG leaked Merge branch noise:\n%s", cl)
	}
}

func TestReconcileB2MixedCodeAndChangelogStabilization(t *testing.T) {
	t.Parallel()
	repo, _ := initRelRepoWithBare(t)
	runGitRel(t, repo, "tag", "-a", "v1.0.0", "-m", "Release v1.0.0", "HEAD")

	writeRelFile(t, repo, "app/f1.txt", "f1\n")
	runGitRel(t, repo, "add", ".")
	runGitRel(t, repo, "commit", "-m", "feat: add f1")

	runGitRel(t, repo, "checkout", "-b", "release/v1.1.0")
	repoInfo, err := gitprobe.DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	// First consolidate + commit polished CHANGELOG.md.
	if _, err := Reconcile(ReconcileOptions{
		RepoRoot: repo, CommonDir: repoInfo.CommonDir, Branch: "release/v1.1.0",
		TargetRef: "v4", Slug: "release-v1.1.0", Version: "1.1.0", Date: "2026-12-26",
	}); err != nil {
		t.Fatalf("first Reconcile failed: %v", err)
	}
	writeRelFile(t, repo, "CHANGELOG.md", "# Changelog\n\n## [v1.1.0] - 2026-12-26\n\n### Added\n\n- Polished f1 feature\n")
	runGitRel(t, repo, "add", "CHANGELOG.md")
	runGitRel(t, repo, "commit", "-m", "chore(release): consolidate v1.1.0")

	// Stabilization commit touching BOTH business file AND CHANGELOG.md.
	writeRelFile(t, repo, "app/stab.txt", "stabilization\n")
	writeRelFile(t, repo, "CHANGELOG.md", "# Changelog\n\n## [v1.1.0] - 2026-12-26\n\n### Added\n\n- Polished f1 feature (verified)\n")
	runGitRel(t, repo, "add", ".")
	runGitRel(t, repo, "commit", "-m", "fix: stabilization touching code and changelog")

	// Second consolidate MUST preserve polished manual entry, NOT resurrect raw "add f1", AND append stabilization fix!
	res2, err := Reconcile(ReconcileOptions{
		RepoRoot: repo, CommonDir: repoInfo.CommonDir, Branch: "release/v1.1.0",
		TargetRef: "v4", Slug: "release-v1.1.0", Version: "1.1.0", Date: "2026-12-26",
	})
	if err != nil {
		t.Fatalf("second Reconcile failed: %v", err)
	}
	if !res2.Written || res2.Noop {
		t.Fatalf("second Reconcile = %+v, want Written=true Noop=false", res2)
	}
	clBytes, err := os.ReadFile(filepath.Join(repo, "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	cl := string(clBytes)
	if !strings.Contains(cl, "- Polished f1 feature (verified)") {
		t.Fatalf("CHANGELOG lost manual wording:\n%s", cl)
	}
	if strings.Contains(cl, "- add f1") {
		t.Fatalf("CHANGELOG resurrected raw pre-polish entry:\n%s", cl)
	}
	if !strings.Contains(cl, "- stabilization touching code and changelog") {
		t.Fatalf("CHANGELOG missed mixed code+changelog stabilization commit:\n%s", cl)
	}

	// Third consolidate is idempotent noop.
	res3, err := Reconcile(ReconcileOptions{
		RepoRoot: repo, CommonDir: repoInfo.CommonDir, Branch: "release/v1.1.0",
		TargetRef: "v4", Slug: "release-v1.1.0", Version: "1.1.0", Date: "2026-12-26",
	})
	if err != nil || res3.Written || !res3.Noop {
		t.Fatalf("third Reconcile = %+v err=%v, want Written=false Noop=true", res3, err)
	}
}

func TestSection5DominanceTargetArtifactsAndUnreachableOrigin(t *testing.T) {
	t.Parallel()
	t.Run("multi-tag merge-base dominance and multi-inC dominance", func(t *testing.T) {
		t.Parallel()
		repo, _ := initRelRepoWithBare(t)
		runGitRel(t, repo, "tag", "-a", "v1.0.0", "-m", "Release v1.0.0", "HEAD")

		// Advance trunk with v1.1.0 merged via --no-ff (so B(v1.0.0) < B(v1.1.0) and R1 < R2 inC).
		writeRelFile(t, repo, "f1.go", "package main\n")
		runGitRel(t, repo, "add", ".")
		runGitRel(t, repo, "commit", "-m", "feat: f1")
		c1 := runGitRel(t, repo, "rev-parse", "HEAD")
		runGitRel(t, repo, "tag", "-a", "v1.1.0", "-m", "Release v1.1.0", c1)

		// Add another release commit on side branch merged via --no-ff so both v1.1.0 and v1.2.0 are inC.
		runGitRel(t, repo, "checkout", "-b", "release/v1.2.0", c1)
		writeRelFile(t, repo, "f2.go", "package main\n")
		runGitRel(t, repo, "add", ".")
		runGitRel(t, repo, "commit", "-m", "feat: f2")
		r12 := runGitRel(t, repo, "rev-parse", "HEAD")
		runGitRel(t, repo, "tag", "-a", "v1.2.0", "-m", "Release v1.2.0", r12)
		runGitRel(t, repo, "checkout", "v4")
		runGitRel(t, repo, "merge", "--no-ff", "release/v1.2.0", "-m", "Merge release/v1.2.0")
		writeRelFile(t, repo, "f3.go", "package main\n")
		runGitRel(t, repo, "add", ".")
		runGitRel(t, repo, "commit", "-m", "feat: f3")
		head := runGitRel(t, repo, "rev-parse", "HEAD")

		res, err := ResolveLastTag(ResolveLastTagOptions{RepoDir: repo, TargetRef: "v4", Cutpoint: head, Version: "1.3.0"})
		if err != nil || res.LastTag != "v1.2.0" || res.LastTagOID != r12 {
			t.Fatalf("dominance ResolveLastTag = %+v err=%v, want v1.2.0 at %s", res, err, r12)
		}
	})

	t.Run("ValidateTargetCommitArtifacts with release-notes.json variants", func(t *testing.T) {
		t.Parallel()
		repo, _ := initRelRepoWithBare(t)
		writeRelFile(t, repo, "CHANGELOG.md", "# Changelog\n\n## [v1.0.0] - 2026-12-26\n\n### Added\n\n- Feature one\n")
		// 1) Invalid release-notes.json -> ErrDeliveryBlocked
		writeRelFile(t, repo, "changes/1.0.0/release-notes.json", `{"project":"P","unknown":1}`)
		runGitRel(t, repo, "add", ".")
		runGitRel(t, repo, "commit", "-m", "chore: bad json")
		testutil.AssertErrCode(t, ValidateTargetCommitArtifacts(nil, repo, runGitRel(t, repo, "rev-parse", "HEAD"), "1.0.0"), errcode.ErrDeliveryBlocked)

		// 2) Valid release-notes.json but missing HTML -> ErrDeliveryBlocked
		validJSON := `{"project":"P","audience":"Dev","title":"T","subtitle":"S","summary":"Sum","groups":[{"id":"core","label":"Core","cards":[{"title":"C","analogy":"a","before":"b","after":"c","tip":"t","hot":true,"entries":["Added#1"]}]}]}`
		writeRelFile(t, repo, "changes/1.0.0/release-notes.json", validJSON)
		runGitRel(t, repo, "add", ".")
		runGitRel(t, repo, "commit", "-m", "chore: missing html")
		testutil.AssertErrCode(t, ValidateTargetCommitArtifacts(nil, repo, runGitRel(t, repo, "rev-parse", "HEAD"), "1.0.0"), errcode.ErrDeliveryBlocked)

		// 3) Tampered HTML -> ErrDeliveryBlocked
		writeRelFile(t, repo, "changes/1.0.0/release-notes-1.0.0.html", "<html><body>tampered</body></html>")
		runGitRel(t, repo, "add", ".")
		runGitRel(t, repo, "commit", "-m", "chore: tampered html")
		testutil.AssertErrCode(t, ValidateTargetCommitArtifacts(nil, repo, runGitRel(t, repo, "rev-parse", "HEAD"), "1.0.0"), errcode.ErrDeliveryBlocked)

		// 4) Valid rendered HTML -> nil!
		entries := []ChangelogEntry{{ID: "Added#1", Category: "Added", Text: "Feature one"}}
		htmlPage, err := RenderReleaseNotes([]byte(validJSON), entries, RenderNotesOptions{Version: "v1.0.0", Date: "2026-12-26"})
		if err != nil {
			t.Fatal(err)
		}
		writeRelFile(t, repo, "changes/1.0.0/release-notes-1.0.0.html", htmlPage)
		runGitRel(t, repo, "add", ".")
		runGitRel(t, repo, "commit", "-m", "chore: valid html")
		if err := ValidateTargetCommitArtifacts(nil, repo, runGitRel(t, repo, "rev-parse", "HEAD"), "1.0.0"); err != nil {
			t.Fatalf("valid target artifacts failed: %v", err)
		}
	})

	t.Run("configured but unreachable origin warns instead of reporting synced", func(t *testing.T) {
		t.Parallel()
		repo, _ := initRelRepoWithBare(t)
		base := runGitRel(t, repo, "rev-parse", "HEAD")
		runGitRel(t, repo, "tag", "-a", "v1.2.0", "-m", "Release v1.2.0", base)
		runGitRel(t, repo, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "does-not-exist.git"))

		plan, err := PlanSupportLine(SupportLineOptions{RepoDir: repo, Line: "1.2"})
		if err != nil {
			t.Fatalf("PlanSupportLine offline fallback failed: %v", err)
		}
		if !plan.RemoteConfigured || plan.RemoteReachable || plan.RemoteWarning == "" {
			t.Fatalf("expected unreachable remote warning, got plan=%+v", plan)
		}
		res, err := EnsureSupportLine(SupportLineOptions{RepoDir: repo, Line: "1.2"}, plan)
		if err != nil {
			t.Fatalf("EnsureSupportLine offline fallback failed: %v", err)
		}
		if res.RemoteSynced || res.Warning == "" {
			t.Fatalf("expected RemoteSynced=false with warning, got res=%+v", res)
		}
	})
}

func TestReconcileBreakingFooterAndFalsePositiveGuards(t *testing.T) {
	t.Parallel()

	t.Run("footer-only breaking warns on stable patch/minor, clears on major, preserves on re-run", func(t *testing.T) {
		t.Parallel()
		repo, _ := initRelRepoWithBare(t)
		runGitRel(t, repo, "tag", "-a", "v1.1.0", "-m", "Release v1.1.0", "HEAD")

		writeRelFile(t, repo, "api.go", "package main\nfunc API() int { return 2 }\n")
		runGitRel(t, repo, "add", "api.go")
		runGitRel(t, repo, "commit", "-m", "feat(api): adjust response\n\nBREAKING CHANGE: drop legacy field\nSigned-off-by: Alice <a@example.com>\nFixes #42")
		apiSHA := runGitRel(t, repo, "rev-parse", "HEAD")

		runGitRel(t, repo, "checkout", "-b", "release/v1.1.1")
		info, _ := gitprobe.DiscoverRepo(repo)

		// Patch candidate -> non-blocking warning naming commit_footer & major.
		resPatch, err := Reconcile(ReconcileOptions{
			RepoRoot: repo, CommonDir: info.CommonDir, Branch: "release/v1.1.1",
			TargetRef: "v4", Slug: "release-v1.1.1", Version: "1.1.1", Date: "2026-12-28",
		})
		if err != nil {
			t.Fatalf("patch Reconcile failed: %v", err)
		}
		if resPatch.VersionAdvice == nil || resPatch.VersionAdvice.MinimumBump != "major" || resPatch.VersionAdvice.ActualBump != "patch" || resPatch.VersionAdvice.Sufficient {
			t.Fatalf("unexpected patch advice: %+v", resPatch.VersionAdvice)
		}
		if !strings.Contains(resPatch.VersionAdvice.Warning, "major") || len(resPatch.VersionAdvice.Sources) != 1 || resPatch.VersionAdvice.Sources[0].Kind != "commit_footer" || resPatch.VersionAdvice.Sources[0].Ref != apiSHA[:8] {
			t.Fatalf("unexpected patch advice warning/sources: %+v", resPatch.VersionAdvice)
		}
		clBytes, _ := os.ReadFile(filepath.Join(repo, "CHANGELOG.md"))
		if !strings.Contains(string(clBytes), "**BREAKING**: api: adjust response (#42)") {
			t.Fatalf("CHANGELOG missing BREAKING marker or footer ref:\n%s", string(clBytes))
		}

		// Commit polished CHANGELOG (pure isolated commit) -> re-run --check MUST still retain advice via changelog_breaking!
		runGitRel(t, repo, "add", "CHANGELOG.md")
		runGitRel(t, repo, "commit", "-m", "chore(release): consolidate v1.1.1")
		resChk, err := Reconcile(ReconcileOptions{
			RepoRoot: repo, CommonDir: info.CommonDir, Branch: "release/v1.1.1",
			TargetRef: "v4", Slug: "release-v1.1.1", Version: "1.1.1", Date: "2026-12-28", CheckOnly: true,
		})
		if err != nil {
			t.Fatalf("CheckOnly Reconcile failed: %v", err)
		}
		if resChk.VersionAdvice == nil || resChk.VersionAdvice.Sufficient || len(resChk.VersionAdvice.Sources) != 1 || resChk.VersionAdvice.Sources[0].Kind != "changelog_breaking" {
			t.Fatalf("expected retained changelog_breaking advice on re-run, got %+v", resChk.VersionAdvice)
		}

		// Major candidate 2.0.0 -> sufficient=true, empty warning.
		runGitRel(t, repo, "checkout", "-b", "release/v2.0.0", "v4")
		resMaj, err := Reconcile(ReconcileOptions{
			RepoRoot: repo, CommonDir: info.CommonDir, Branch: "release/v2.0.0",
			TargetRef: "v4", Slug: "release-v2.0.0", Version: "2.0.0", Date: "2026-12-28", DryRun: true,
		})
		if err != nil {
			t.Fatalf("major Reconcile failed: %v", err)
		}
		if resMaj.VersionAdvice == nil || !resMaj.VersionAdvice.Sufficient || resMaj.VersionAdvice.Warning != "" || resMaj.VersionAdvice.ActualBump != "major" {
			t.Fatalf("major candidate should have sufficient advice and empty warning, got %+v", resMaj.VersionAdvice)
		}
	})

	t.Run("0.x hyphenated footer, fragment breaking, Removed, and Unreleased", func(t *testing.T) {
		t.Parallel()
		repo, _ := initRelRepoWithBare(t)
		runGitRel(t, repo, "tag", "-a", "v0.4.0", "-m", "Release v0.4.0", "HEAD")

		writeRelFile(t, repo, "env.go", "package main\nvar Env = \"new\"\n")
		runGitRel(t, repo, "add", "env.go")
		runGitRel(t, repo, "commit", "-m", "feat: rename env\n\nBREAKING-CHANGE: drop OLD_ENV")

		writeRelFile(t, repo, "changes/unreleased/brk-frag.md", "---\ncategory: Removed\nbreaking: true\n---\n\n- Drop legacy endpoint\n")
		writeRelFile(t, repo, "CHANGELOG.md", "# Changelog\n\n## Unreleased\n\n### Removed\n\n- Remove old CLI flag\n")
		runGitRel(t, repo, "add", ".")
		runGitRel(t, repo, "commit", "-m", "docs: add fragment and unreleased removed")

		info, _ := gitprobe.DiscoverRepo(repo)
		runGitRel(t, repo, "checkout", "-b", "release/v0.4.1")
		resPatch, err := Reconcile(ReconcileOptions{
			RepoRoot: repo, CommonDir: info.CommonDir, Branch: "release/v0.4.1",
			TargetRef: "v4", Slug: "release-v0.4.1", Version: "0.4.1", Date: "2026-12-28", DryRun: true,
		})
		if err != nil {
			t.Fatalf("0.4.1 Reconcile failed: %v", err)
		}
		adv := resPatch.VersionAdvice
		if adv == nil || adv.MinimumBump != "minor" || adv.Sufficient || !strings.Contains(adv.Warning, "项目建议") || !strings.Contains(adv.Warning, "非 SemVer 强制") {
			t.Fatalf("0.4.1 advice mismatch: %+v", adv)
		}
		seenKinds := map[string]bool{}
		for _, s := range adv.Sources {
			seenKinds[s.Kind] = true
		}
		for _, want := range []string{"commit_footer", "fragment_breaking", "fragment_removed"} {
			if !seenKinds[want] {
				t.Fatalf("expected source kind %q in %+v", want, adv.Sources)
			}
		}

		// 0.5.0 (minor) and 1.0.0 (major) satisfy 0.x guidance without warning.
		for _, okVer := range []string{"0.5.0", "1.0.0"} {
			resOK, err := Reconcile(ReconcileOptions{
				RepoRoot: repo, CommonDir: info.CommonDir, Branch: "release/v" + okVer,
				TargetRef: "v4", Slug: "release-v" + okVer, Version: okVer, Date: "2026-12-28", DryRun: true,
			})
			if err != nil {
				t.Fatalf("%s Reconcile failed: %v", okVer, err)
			}
			if resOK.VersionAdvice == nil || !resOK.VersionAdvice.Sufficient || resOK.VersionAdvice.Warning != "" {
				t.Fatalf("%s should have sufficient advice and no warning, got %+v", okVer, resOK.VersionAdvice)
			}
		}
	})

	t.Run("no false positive on prose mentions, reverted breaking commit, or hard-isolated docs", func(t *testing.T) {
		t.Parallel()
		repo, _ := initRelRepoWithBare(t)
		runGitRel(t, repo, "tag", "-a", "v1.1.0", "-m", "Release v1.1.0", "HEAD")

		// 1) Breaking commit touching shared app.go, completely reverted!
		writeRelFile(t, repo, "app.go", "package main\nfunc v() int { return 999 }\n")
		runGitRel(t, repo, "add", "app.go")
		runGitRel(t, repo, "commit", "-m", "feat!: drop api\n\nBREAKING CHANGE: removed v1")
		revSHA := runGitRel(t, repo, "rev-parse", "HEAD")
		runGitRel(t, repo, "revert", "--no-edit", revSHA)

		// 2) Pure hard-isolated docs commit with ! and BREAKING CHANGE footer.
		writeRelFile(t, repo, "docs/guide.md", "# Guide\n")
		runGitRel(t, repo, "add", "docs/guide.md")
		runGitRel(t, repo, "commit", "-m", "feat!: update guide\n\nBREAKING CHANGE: doc only")

		// 3) Ordinary business commit mentioning BREAKING CHANGE in prose + lowercase + fenced code block.
		writeRelFile(t, repo, "typo.go", "package main\nfunc typo() {}\n")
		runGitRel(t, repo, "add", "typo.go")
		runGitRel(t, repo, "commit", "-m", "fix: clarify Removed behavior\n\nThis does not cause a BREAKING CHANGE.\nbreaking change: lowercase\n```\nBREAKING CHANGE: demo\n```")

		runGitRel(t, repo, "checkout", "-b", "release/v1.1.1")
		info, _ := gitprobe.DiscoverRepo(repo)
		res, err := Reconcile(ReconcileOptions{
			RepoRoot: repo, CommonDir: info.CommonDir, Branch: "release/v1.1.1",
			TargetRef: "v4", Slug: "release-v1.1.1", Version: "1.1.1", Date: "2026-12-28",
		})
		if err != nil {
			t.Fatalf("Reconcile failed: %v", err)
		}
		if res.VersionAdvice != nil {
			t.Fatalf("expected nil VersionAdvice (no false positive), got %+v", res.VersionAdvice)
		}
		clBytes, _ := os.ReadFile(filepath.Join(repo, "CHANGELOG.md"))
		cl := string(clBytes)
		if strings.Contains(cl, "drop api") || strings.Contains(cl, "update guide") || strings.Contains(cl, "**BREAKING**") {
			t.Fatalf("reverted or docs-only breaking leaked into CHANGELOG:\n%s", cl)
		}
	})

	t.Run("FloorTag beats older LastTag for advice and post-archive revert clears stale warning", func(t *testing.T) {
		t.Parallel()
		// A) Two incomparable inC tags v1.0.0 and v2.0.0 merged into v4, disambiguated with --from-commit v1.0.0.
		repo, _ := initRelRepoWithBare(t)
		base := runGitRel(t, repo, "rev-parse", "HEAD")

		runGitRel(t, repo, "checkout", "-b", "rel-1", base)
		writeRelFile(t, repo, "r1.go", "package main\n")
		runGitRel(t, repo, "add", "r1.go")
		runGitRel(t, repo, "commit", "-m", "feat: r1")
		r1 := runGitRel(t, repo, "rev-parse", "HEAD")
		runGitRel(t, repo, "tag", "-a", "v1.0.0", "-m", "Release v1.0.0", r1)

		runGitRel(t, repo, "checkout", "-b", "rel-2", base)
		writeRelFile(t, repo, "r2.go", "package main\n")
		runGitRel(t, repo, "add", "r2.go")
		runGitRel(t, repo, "commit", "-m", "feat!: r2")
		r2 := runGitRel(t, repo, "rev-parse", "HEAD")
		runGitRel(t, repo, "tag", "-a", "v2.0.0", "-m", "Release v2.0.0", r2)

		runGitRel(t, repo, "checkout", "v4")
		runGitRel(t, repo, "merge", "--no-ff", "rel-1", "-m", "Merge rel-1")
		runGitRel(t, repo, "merge", "--no-ff", "rel-2", "-m", "Merge rel-2")
		writeRelFile(t, repo, "fix.go", "package main\n")
		runGitRel(t, repo, "add", "fix.go")
		runGitRel(t, repo, "commit", "-m", "fix!: post merge breaking")

		info, _ := gitprobe.DiscoverRepo(repo)
		resPatch, err := Reconcile(ReconcileOptions{
			RepoRoot: repo, CommonDir: info.CommonDir, Branch: "release/v2.0.1",
			TargetRef: "v4", Slug: "release-v2.0.1", Version: "2.0.1", FromCommit: r1, Date: "2026-12-28", DryRun: true,
		})
		if err != nil {
			t.Fatalf("FloorTag reconcile 2.0.1 failed: %v", err)
		}
		if resPatch.LastTag != "v1.0.0" {
			t.Fatalf("LastTag = %q, want v1.0.0 (from explicit --from-commit)", resPatch.LastTag)
		}
		if resPatch.VersionAdvice == nil || resPatch.VersionAdvice.PreviousVersion != "v2.0.0" || resPatch.VersionAdvice.ActualBump != "patch" || resPatch.VersionAdvice.Sufficient {
			t.Fatalf("advice must use FloorTag v2.0.0 (not older LastTag v1.0.0), got %+v", resPatch.VersionAdvice)
		}

		// B) Post-archive complete revert must NOT re-introduce stale changelog_breaking warning.
		revRepo, _ := initRelRepoWithBare(t)
		runGitRel(t, revRepo, "tag", "-a", "v1.0.0", "-m", "Release v1.0.0", "HEAD")
		writeRelFile(t, revRepo, "brk.go", "package main\nfunc B() int { return 1 }\n")
		runGitRel(t, revRepo, "add", "brk.go")
		runGitRel(t, revRepo, "commit", "-m", "fix: temp breaking\n\nBREAKING CHANGE: temporary break")
		brkSHA := runGitRel(t, revRepo, "rev-parse", "HEAD")

		runGitRel(t, revRepo, "checkout", "-b", "release/v1.0.1")
		revInfo, _ := gitprobe.DiscoverRepo(revRepo)
		res1, err := Reconcile(ReconcileOptions{
			RepoRoot: revRepo, CommonDir: revInfo.CommonDir, Branch: "release/v1.0.1",
			TargetRef: "v4", Slug: "release-v1.0.1", Version: "1.0.1", Date: "2026-12-28",
		})
		if err != nil || res1.VersionAdvice == nil || res1.VersionAdvice.Sufficient {
			t.Fatalf("expected breaking warning before revert, got res=%+v err=%v", res1, err)
		}
		runGitRel(t, revRepo, "add", "CHANGELOG.md")
		runGitRel(t, revRepo, "commit", "-m", "chore(release): consolidate v1.0.1")

		// Completely revert the archived breaking commit and add an unrelated ordinary fix.
		runGitRel(t, revRepo, "revert", "--no-edit", brkSHA)
		writeRelFile(t, revRepo, "ok.go", "package main\nfunc OK() int { return 2 }\n")
		runGitRel(t, revRepo, "add", "ok.go")
		runGitRel(t, revRepo, "commit", "-m", "fix: ordinary follow-up")

		res2, err := Reconcile(ReconcileOptions{
			RepoRoot: revRepo, CommonDir: revInfo.CommonDir, Branch: "release/v1.0.1",
			TargetRef: "v4", Slug: "release-v1.0.1", Version: "1.0.1", Date: "2026-12-28", DryRun: true,
		})
		if err != nil {
			t.Fatalf("post-archive revert Reconcile failed: %v", err)
		}
		if len(res2.ExcludedReverts) != 1 || res2.ExcludedReverts[0] != brkSHA[:8] {
			t.Fatalf("expected excluded revert %s, got %v", brkSHA[:8], res2.ExcludedReverts)
		}
		if res2.VersionAdvice != nil {
			t.Fatalf("stale breaking warning survived complete revert after archive: %+v", res2.VersionAdvice)
		}

		// C) Distinct manual Removed entry alongside Removed fragment must still be reported as changelog_removed.
		mixRepo, _ := initRelRepoWithBare(t)
		runGitRel(t, mixRepo, "tag", "-a", "v1.0.0", "-m", "Release v1.0.0", "HEAD")
		writeRelFile(t, mixRepo, "changes/unreleased/rem-frag.md", "---\ncategory: Removed\n---\n\n- Fragment removal\n")
		writeRelFile(t, mixRepo, "CHANGELOG.md", "# Changelog\n\n## Unreleased\n\n### Removed\n\n- Manual removal\n")
		runGitRel(t, mixRepo, "add", ".")
		runGitRel(t, mixRepo, "commit", "-m", "docs: mixed removed")
		mixInfo, _ := gitprobe.DiscoverRepo(mixRepo)
		mixRes, err := Reconcile(ReconcileOptions{
			RepoRoot: mixRepo, CommonDir: mixInfo.CommonDir, Branch: "release/v1.0.1",
			TargetRef: "v4", Slug: "release-v1.0.1", Version: "1.0.1", Date: "2026-12-28", DryRun: true,
		})
		if err != nil || mixRes.VersionAdvice == nil {
			t.Fatalf("mixed removed failed: res=%+v err=%v", mixRes, err)
		}
		var sawFrag, sawCL bool
		for _, s := range mixRes.VersionAdvice.Sources {
			if s.Kind == "fragment_removed" {
				sawFrag = true
			}
			if s.Kind == "changelog_removed" {
				sawCL = true
			}
		}
		if !sawFrag || !sawCL {
			t.Fatalf("expected both fragment_removed and changelog_removed, got %+v", mixRes.VersionAdvice.Sources)
		}
	})

	t.Run("criss-cross multi merge-base with older ancestor tag and empty issue ref on digit summary", func(t *testing.T) {
		t.Parallel()
		// A) Criss-cross merge: O forks X and Y, each merges the other; one merge carries v1.1.0,
		// the other advances trunk with a footer-only breaking commit. Adding older v0.9.0 on O
		// must NOT weaken the v1.1.0 floor or mask the patch -> major warning.
		repo, _ := initRelRepoWithBare(t)
		oCommit := runGitRel(t, repo, "rev-parse", "HEAD")

		runGitRel(t, repo, "checkout", "-b", "branch-x", oCommit)
		writeRelFile(t, repo, "x.go", "package main\nfunc X() {}\n")
		runGitRel(t, repo, "add", "x.go")
		runGitRel(t, repo, "commit", "-m", "feat: X")
		xCommit := runGitRel(t, repo, "rev-parse", "HEAD")

		runGitRel(t, repo, "checkout", "-b", "branch-y", oCommit)
		writeRelFile(t, repo, "y.go", "package main\nfunc Y() {}\n")
		runGitRel(t, repo, "add", "y.go")
		runGitRel(t, repo, "commit", "-m", "feat: Y")
		yCommit := runGitRel(t, repo, "rev-parse", "HEAD")

		// Side criss-cross merge tagged v1.1.0.
		runGitRel(t, repo, "checkout", "-b", "rel-cross", xCommit)
		runGitRel(t, repo, "merge", "--no-ff", yCommit, "-m", "Merge Y into rel-cross")
		runGitRel(t, repo, "tag", "-a", "v1.1.0", "-m", "Release v1.1.0", "HEAD")

		// Trunk criss-cross merge + footer-only breaking commit.
		runGitRel(t, repo, "checkout", "v4")
		runGitRel(t, repo, "merge", "--no-ff", yCommit, "-m", "Merge Y into v4")
		runGitRel(t, repo, "merge", "--no-ff", xCommit, "-m", "Merge X into v4")
		writeRelFile(t, repo, "brk.go", "package main\nfunc Brk() {}\n")
		runGitRel(t, repo, "add", "brk.go")
		runGitRel(t, repo, "commit", "-m", "fix: modify output\n\nBREAKING CHANGE: drop field")
		headCross := runGitRel(t, repo, "rev-parse", "HEAD")

		// Verify real multi merge-base topology (X and Y).
		mbOut := runGitRel(t, repo, "merge-base", "--all", "v1.1.0", headCross)
		if len(strings.Fields(mbOut)) < 2 {
			t.Fatalf("expected criss-cross multi merge-base, got %q", mbOut)
		}

		// Without --from-commit: still refuses ambiguity.
		snapNoFrom := testutil.SnapshotDir(t, repo)
		_, err := ResolveLastTag(ResolveLastTagOptions{RepoDir: repo, TargetRef: "v4", Cutpoint: headCross, Version: "1.1.1"})
		testutil.AssertErrCode(t, err, ErrReleaseInvalid)
		testutil.AssertRepoUnchanged(t, repo, snapNoFrom)

		// Add strictly older reachable tag v0.9.0 on O.
		runGitRel(t, repo, "tag", "-a", "v0.9.0", "-m", "Release v0.9.0", oCommit)
		snapOld := testutil.SnapshotDir(t, repo)
		for _, badVer := range []string{"1.0.9", "1.1.0"} {
			_, err = ResolveLastTag(ResolveLastTagOptions{
				RepoDir: repo, TargetRef: "v4", Cutpoint: headCross, Version: badVer, FromCommit: xCommit,
			})
			testutil.AssertErrCode(t, err, ErrReleaseInvalid)
			if err != nil && !strings.Contains(err.Error(), "v1.1.0") {
				t.Fatalf("version %s error %q should name v1.1.0", badVer, err.Error())
			}
			testutil.AssertRepoUnchanged(t, repo, snapOld)
		}

		// Paired recovery on same repo: 1.1.1 passes with FloorTag=v1.1.0 and warns patch -> major.
		info, _ := gitprobe.DiscoverRepo(repo)
		resPatch, err := Reconcile(ReconcileOptions{
			RepoRoot: repo, CommonDir: info.CommonDir, Branch: "release/v1.1.1",
			TargetRef: "v4", Slug: "release-v1.1.1", Version: "1.1.1", FromCommit: xCommit, Date: "2026-12-28", DryRun: true,
		})
		if err != nil {
			t.Fatalf("criss-cross 1.1.1 Reconcile failed: %v", err)
		}
		if resPatch.VersionAdvice == nil || resPatch.VersionAdvice.PreviousVersion != "v1.1.0" || resPatch.VersionAdvice.ActualBump != "patch" || resPatch.VersionAdvice.Sufficient {
			t.Fatalf("expected patch warning against v1.1.0, got %+v", resPatch.VersionAdvice)
		}

		// Adding reachable v1.0.0 directly on X must NOT let group X mask group Y's newer v1.1.0
		// when disambiguating with explicit --from-commit Y.
		runGitRel(t, repo, "tag", "-a", "v1.0.0", "-m", "Release v1.0.0", xCommit)
		snapX := testutil.SnapshotDir(t, repo)
		for _, badVer := range []string{"1.0.9", "1.1.0"} {
			_, err = ResolveLastTag(ResolveLastTagOptions{
				RepoDir: repo, TargetRef: "v4", Cutpoint: headCross, Version: badVer, FromCommit: yCommit,
			})
			testutil.AssertErrCode(t, err, ErrReleaseInvalid)
			if err != nil && !strings.Contains(err.Error(), "v1.1.0") {
				t.Fatalf("with v1.0.0 on X, version %s error %q should name v1.1.0", badVer, err.Error())
			}
			testutil.AssertRepoUnchanged(t, repo, snapX)
		}
		resPatchY, err := Reconcile(ReconcileOptions{
			RepoRoot: repo, CommonDir: info.CommonDir, Branch: "release/v1.1.1",
			TargetRef: "v4", Slug: "release-v1.1.1", Version: "1.1.1", FromCommit: yCommit, Date: "2026-12-28", DryRun: true,
		})
		if err != nil {
			t.Fatalf("criss-cross 1.1.1 from Y Reconcile failed: %v", err)
		}
		if resPatchY.VersionAdvice == nil || resPatchY.VersionAdvice.PreviousVersion != "v1.1.0" || resPatchY.VersionAdvice.ActualBump != "patch" || resPatchY.VersionAdvice.Sufficient {
			t.Fatalf("with v1.0.0 on X, 1.1.1 from Y must warn patch against v1.1.0, got %+v", resPatchY.VersionAdvice)
		}

		// B) Fragment with empty issue ref `issues: ""` and digit-leading summary must terminate cleanly.
		fragRepo, _ := initRelRepoWithBare(t)
		runGitRel(t, fragRepo, "tag", "-a", "v1.1.0", "-m", "Release v1.1.0", "HEAD")
		writeRelFile(t, fragRepo, "changes/unreleased/empty-ref.md", "---\ncategory: Fixed\nissues: \"\"\n---\n\n- 404 页面修复\n")
		runGitRel(t, fragRepo, "add", ".")
		runGitRel(t, fragRepo, "commit", "-m", "docs: add empty-issue fragment")
		fragInfo, _ := gitprobe.DiscoverRepo(fragRepo)
		resEmpty, err := Reconcile(ReconcileOptions{
			RepoRoot: fragRepo, CommonDir: fragInfo.CommonDir, Branch: "release/v1.1.1",
			TargetRef: "v4", Slug: "release-v1.1.1", Version: "1.1.1", Date: "2026-12-28", DryRun: true,
		})
		if err != nil || resEmpty.Status != "dry_run" {
			t.Fatalf("empty issue ref on digit summary failed: res=%+v err=%v", resEmpty, err)
		}
	})
}
