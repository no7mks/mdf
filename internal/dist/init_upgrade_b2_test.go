//go:build !windows

package dist

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

func fileInode(t *testing.T, path string) uint64 {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("unsupported Stat_t for %s", path)
	}
	return st.Ino
}

func TestB2_01_PreReadLstatGuardAndHalfBrokenSymlinkRepair(t *testing.T) {
	ctx := context.Background()
	bin40 := getSharedHostMDFBin(t)
	srv40 := startMockReleaseServer(t, bin40)

	t.Run("pre-read Lstat guard blocks symlinks dirs and FIFOs with ERR_INTERNAL and zero side effects", func(t *testing.T) {
		outsideDir := t.TempDir()
		sentinelPath := filepath.Join(outsideDir, "secret.txt")
		sentinelBody := []byte("TOP-SECRET-OUTSIDE-CONTENT\n")
		if err := os.WriteFile(sentinelPath, sentinelBody, 0o600); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name   string
			rel    string
			target string // non-empty => symlink to target; empty => FIFO
		}{
			{name: "symlink .gitignore", rel: ".gitignore", target: sentinelPath},
			{name: "symlink .mdf/config.yaml", rel: ".mdf/config.yaml", target: sentinelPath},
			{name: "symlink .github/workflows/mdf-ci.yml", rel: ".github/workflows/mdf-ci.yml", target: sentinelPath},
			{name: "symlink parent .agents/skills", rel: ".agents/skills", target: outsideDir},
			{name: "FIFO .agents/skills/mdf/SKILL.md", rel: ".agents/skills/mdf/SKILL.md"},
			{name: "FIFO .agents/skills/mdf/boot.sh", rel: ".agents/skills/mdf/boot.sh"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				repo := testutil.InitTempGitRepo(t)
				cacheRoot := filepath.Join(t.TempDir(), "cache")
				p := filepath.Join(repo, filepath.FromSlash(tc.rel))
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if tc.target != "" {
					if err := os.Symlink(tc.target, p); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := syscall.Mkfifo(p, 0o600); err != nil {
						t.Fatal(err)
					}
				}

				// Snapshot skipping FIFOs would hang if ReadFile ran; assert sentinel & cache & Lstat.
				assertAllRejected := func() {
					t.Helper()
					_, err := Init(ctx, InitOptions{RepoRoot: repo, Plan: true, Version: "v4.0.0", ReleaseBaseURL: srv40.server.URL, CacheRoot: cacheRoot})
					testutil.AssertErrCode(t, err, errcode.ErrInternal)

					_, err = Init(ctx, InitOptions{RepoRoot: repo, Version: "v4.0.0", ChecksumsSHA256: srv40.checksumsSHA, ReleaseBaseURL: srv40.server.URL, CacheRoot: cacheRoot, Force: true})
					testutil.AssertErrCode(t, err, errcode.ErrInternal)

					_, err = Init(ctx, InitOptions{RepoRoot: repo, Unpinned: true, Force: true})
					testutil.AssertErrCode(t, err, errcode.ErrInternal)

					_, err = Upgrade(ctx, UpgradeOptions{RepoRoot: repo, Plan: true, Version: "v4.0.0", ReleaseBaseURL: srv40.server.URL, CacheRoot: cacheRoot})
					testutil.AssertErrCode(t, err, errcode.ErrInternal)

					_, err = Upgrade(ctx, UpgradeOptions{RepoRoot: repo, Version: "v4.0.0", ChecksumsSHA256: srv40.checksumsSHA, ReleaseBaseURL: srv40.server.URL, CacheRoot: cacheRoot})
					testutil.AssertErrCode(t, err, errcode.ErrInternal)

					if _, sErr := os.Lstat(cacheRoot); !os.IsNotExist(sErr) {
						t.Fatalf("cacheRoot must not be created on pre-read guard failure, stat err=%v", sErr)
					}
					gotSent, rErr := os.ReadFile(sentinelPath)
					if rErr != nil || !bytes.Equal(gotSent, sentinelBody) {
						t.Fatalf("outside sentinel modified: err=%v body=%q", rErr, gotSent)
					}
				}
				assertAllRejected()

				// Paired recovery: remove abnormal node and run Init successfully.
				_ = os.Remove(p)
				res, err := Init(ctx, InitOptions{
					RepoRoot:        repo,
					Version:         "v4.0.0",
					ChecksumsSHA256: srv40.checksumsSHA,
					WithCI:          true,
					ReleaseBaseURL:  srv40.server.URL,
					CacheRoot:       cacheRoot,
				})
				if err != nil || !res.Applied {
					t.Fatalf("paired recovery Init failed: res=%+v err=%v", res, err)
				}
			})
		}
	})

	t.Run("half-broken pinned thin-entry symlink rejected by init without force, preserved on rollback, repaired atomically by upgrade", func(t *testing.T) {
		repo := testutil.InitTempGitRepo(t)
		cacheRoot := filepath.Join(t.TempDir(), "cache")
		if _, err := Init(ctx, InitOptions{
			RepoRoot:        repo,
			Version:         "v4.0.0",
			ChecksumsSHA256: srv40.checksumsSHA,
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       cacheRoot,
		}); err != nil {
			t.Fatalf("seed init failed: %v", err)
		}

		outsideSentinel := filepath.Join(t.TempDir(), "sentinel-boot.sh")
		sentinelContent := []byte("#!/bin/sh\n# OUTSIDE SENTINEL MUST NEVER CHANGE\n")
		if err := os.WriteFile(outsideSentinel, sentinelContent, 0o600); err != nil {
			t.Fatal(err)
		}

		bootShPath := filepath.Join(repo, ".agents", "skills", "mdf", "boot.sh")
		if err := os.Remove(bootShPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideSentinel, bootShPath); err != nil {
			t.Fatal(err)
		}

		assertSymlinkIntact := func(label string) {
			t.Helper()
			fi, err := os.Lstat(bootShPath)
			if err != nil || fi.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("%s: boot.sh should remain symlink, fi=%v err=%v", label, fi, err)
			}
			tgt, err := os.Readlink(bootShPath)
			if err != nil || tgt != outsideSentinel {
				t.Fatalf("%s: boot.sh target=%q err=%v, want %q", label, tgt, err, outsideSentinel)
			}
			got, err := os.ReadFile(outsideSentinel)
			if err != nil || !bytes.Equal(got, sentinelContent) {
				t.Fatalf("%s: outside sentinel altered: %q err=%v", label, got, err)
			}
		}

		// 1) Non-force Init (plan & apply) must report ERR_PIN_MISMATCH.
		_, err := Init(ctx, InitOptions{RepoRoot: repo, Plan: true, Version: "v4.0.0", ChecksumsSHA256: srv40.checksumsSHA, ReleaseBaseURL: srv40.server.URL, CacheRoot: cacheRoot})
		testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)
		assertSymlinkIntact("init --plan")

		_, err = Init(ctx, InitOptions{RepoRoot: repo, Version: "v4.0.0", ChecksumsSHA256: srv40.checksumsSHA, ReleaseBaseURL: srv40.server.URL, CacheRoot: cacheRoot})
		testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)
		assertSymlinkIntact("init apply")

		// 2) Upgrade fault BEFORE renaming boot.sh -> symlink untouched (same inode!).
		origIno := fileInode(t, bootShPath)
		_, err = Upgrade(ctx, UpgradeOptions{
			RepoRoot:        repo,
			Version:         "v4.0.0",
			ChecksumsSHA256: srv40.checksumsSHA,
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       cacheRoot,
			txCommitHook: func(idx int, relPath string) error {
				if relPath == ".agents/skills/mdf/boot.sh" {
					return errors.New("fail before boot.sh rename")
				}
				return nil
			},
		})
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
		assertSymlinkIntact("fault before boot.sh")
		if gotIno := fileInode(t, bootShPath); gotIno != origIno {
			t.Fatalf("boot.sh symlink was rewritten even though rename failed before it: got ino=%d want=%d", gotIno, origIno)
		}

		// 3) Upgrade fault on the NEXT item after boot.sh rename -> boot.sh symlink restored, uncommitted item untouched.
		bin41 := getSharedV41VariantBin(t)
		srv41 := startMockReleaseServer(t, bin41)
		cfgInoBefore := fileInode(t, filepath.Join(repo, ".mdf", "config.yaml"))
		_, err = Upgrade(ctx, UpgradeOptions{
			RepoRoot:        repo,
			Version:         "v4.1.0",
			ChecksumsSHA256: srv41.checksumsSHA,
			ReleaseBaseURL:  srv41.server.URL,
			CacheRoot:       cacheRoot,
			txCommitHook: func(idx int, relPath string) error {
				if relPath == ".mdf/config.yaml" {
					return errors.New("fail on item after boot.sh")
				}
				return nil
			},
		})
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
		assertSymlinkIntact("fault on next item after boot.sh")
		if gotIno := fileInode(t, filepath.Join(repo, ".mdf", "config.yaml")); gotIno != cfgInoBefore {
			t.Fatalf(".mdf/config.yaml was rewritten despite failing before its rename: got=%d want=%d", gotIno, cfgInoBefore)
		}

		// 4) Upgrade fault on PostCommitCheck -> boot.sh symlink restored & sentinel untouched.
		_, err = Upgrade(ctx, UpgradeOptions{
			RepoRoot:        repo,
			Version:         "v4.0.0",
			ChecksumsSHA256: srv40.checksumsSHA,
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       cacheRoot,
			PostCommitCheck: func(string) error {
				return errcode.New(errcode.ErrCheckFailed, "injected post-commit check failure")
			},
		})
		testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
		assertSymlinkIntact("fault on PostCommitCheck")

		// 5) Normal trusted Upgrade atomically replaces symlink with 0755 regular file without touching sentinel.
		upRes, err := Upgrade(ctx, UpgradeOptions{
			RepoRoot:        repo,
			Version:         "v4.0.0",
			ChecksumsSHA256: srv40.checksumsSHA,
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       cacheRoot,
		})
		if err != nil || !upRes.Applied || !upRes.PriorPinBroken {
			t.Fatalf("trusted upgrade repair failed: res=%+v err=%v", upRes, err)
		}
		fi, err := os.Lstat(bootShPath)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
			t.Fatalf("repaired boot.sh must be executable regular file, mode=%v err=%v", fi.Mode(), err)
		}
		got, err := os.ReadFile(outsideSentinel)
		if err != nil || !bytes.Equal(got, sentinelContent) {
			t.Fatalf("outside sentinel modified during symlink repair: %q err=%v", got, err)
		}

		// Also verify SKILL.md symlink on an otherwise valid pinned repo -> non-force Init returns ERR_PIN_MISMATCH, Upgrade repairs.
		skillPath := filepath.Join(repo, ".agents", "skills", "mdf", "SKILL.md")
		if err := os.Remove(skillPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideSentinel, skillPath); err != nil {
			t.Fatal(err)
		}
		_, err = Init(ctx, InitOptions{RepoRoot: repo, Version: "v4.0.0", ChecksumsSHA256: srv40.checksumsSHA, ReleaseBaseURL: srv40.server.URL, CacheRoot: cacheRoot})
		testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)
		upSkill, err := Upgrade(ctx, UpgradeOptions{RepoRoot: repo, Version: "v4.0.0", ChecksumsSHA256: srv40.checksumsSHA, ReleaseBaseURL: srv40.server.URL, CacheRoot: cacheRoot})
		if err != nil || !upSkill.Applied || !upSkill.PriorPinBroken {
			t.Fatalf("upgrade repair of symlink SKILL.md failed: res=%+v err=%v", upSkill, err)
		}
		if sfi, err := os.Lstat(skillPath); err != nil || !sfi.Mode().IsRegular() {
			t.Fatalf("SKILL.md not repaired to regular file: fi=%v err=%v", sfi, err)
		}
	})
}

func TestB2_02_UnmanagedAssetProtectionUnpinnedSafetyAndExecBitRepair(t *testing.T) {
	ctx := context.Background()
	bin40 := getSharedHostMDFBin(t)
	srv40 := startMockReleaseServer(t, bin40)

	t.Run("unpinned repo protects custom SKILL.md and mdf-ci.yml while allowing empty dir", func(t *testing.T) {
		// 1) Custom SKILL.md blocks both --plan and apply without --force.
		repo := testutil.InitTempGitRepo(t)
		cacheRoot := filepath.Join(t.TempDir(), "cache")
		skillPath := filepath.Join(repo, ".agents", "skills", "mdf", "SKILL.md")
		if err := os.MkdirAll(filepath.Dir(skillPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(skillPath, []byte("# user custom skill\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		snap := testutil.SnapshotDir(t, repo)

		_, err := Init(ctx, InitOptions{RepoRoot: repo, Unpinned: true, WithCI: true})
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		testutil.AssertRepoUnchanged(t, repo, snap)

		_, err = Init(ctx, InitOptions{RepoRoot: repo, Plan: true, WithCI: true, Version: "v4.0.0", ReleaseBaseURL: srv40.server.URL, CacheRoot: cacheRoot})
		testutil.AssertErrCode(t, err, ErrAlreadyInitialized)
		testutil.AssertRepoUnchanged(t, repo, snap)

		_, err = Init(ctx, InitOptions{RepoRoot: repo, WithCI: true, Version: "v4.0.0", ChecksumsSHA256: srv40.checksumsSHA, ReleaseBaseURL: srv40.server.URL, CacheRoot: cacheRoot})
		testutil.AssertErrCode(t, err, ErrAlreadyInitialized)
		testutil.AssertRepoUnchanged(t, repo, snap)
		if _, sErr := os.Lstat(cacheRoot); !os.IsNotExist(sErr) {
			t.Fatal("cacheRoot must remain untouched on unmanaged file conflict")
		}

		// Recovery with --force succeeds.
		res, err := Init(ctx, InitOptions{RepoRoot: repo, WithCI: true, Force: true, Version: "v4.0.0", ChecksumsSHA256: srv40.checksumsSHA, ReleaseBaseURL: srv40.server.URL, CacheRoot: cacheRoot})
		if err != nil || !res.Applied {
			t.Fatalf("force recovery over custom SKILL.md failed: res=%+v err=%v", res, err)
		}

		// 2) Custom mdf-ci.yml blocks --with-ci plan and apply without --force.
		repoCI := testutil.InitTempGitRepo(t)
		cacheCI := filepath.Join(t.TempDir(), "cache-ci")
		ciPath := filepath.Join(repoCI, ".github", "workflows", "mdf-ci.yml")
		if err := os.MkdirAll(filepath.Dir(ciPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ciPath, []byte("name: custom\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		snapCI := testutil.SnapshotDir(t, repoCI)

		_, err = Init(ctx, InitOptions{RepoRoot: repoCI, Plan: true, WithCI: true, Version: "v4.0.0", ReleaseBaseURL: srv40.server.URL, CacheRoot: cacheCI})
		testutil.AssertErrCode(t, err, ErrAlreadyInitialized)
		testutil.AssertRepoUnchanged(t, repoCI, snapCI)

		_, err = Init(ctx, InitOptions{RepoRoot: repoCI, WithCI: true, Version: "v4.0.0", ChecksumsSHA256: srv40.checksumsSHA, ReleaseBaseURL: srv40.server.URL, CacheRoot: cacheCI})
		testutil.AssertErrCode(t, err, ErrAlreadyInitialized)
		testutil.AssertRepoUnchanged(t, repoCI, snapCI)
		if _, sErr := os.Lstat(cacheCI); !os.IsNotExist(sErr) {
			t.Fatal("cacheCI must remain untouched on unmanaged mdf-ci.yml conflict")
		}

		// 3) Empty .agents/skills/mdf/ directory does NOT block first init.
		repoEmptyDir := testutil.InitTempGitRepo(t)
		if err := os.MkdirAll(filepath.Join(repoEmptyDir, ".agents", "skills", "mdf", "agents"), 0o755); err != nil {
			t.Fatal(err)
		}
		resEmpty, err := Init(ctx, InitOptions{RepoRoot: repoEmptyDir, Version: "v4.0.0", ChecksumsSHA256: srv40.checksumsSHA, ReleaseBaseURL: srv40.server.URL, CacheRoot: cacheRoot})
		if err != nil || !resEmpty.Applied {
			t.Fatalf("empty .agents/skills/mdf dir should not block init: res=%+v err=%v", resEmpty, err)
		}
	})

	t.Run("init --unpinned never corrupts pinned repo even with --force and preserves modules and comments in unpinned repo", func(t *testing.T) {
		// 1) Pinned repo refuses --unpinned even with --force (both plan and apply).
		pinned := testutil.InitTempGitRepo(t)
		cacheRoot := filepath.Join(t.TempDir(), "cache")
		if _, err := Init(ctx, InitOptions{RepoRoot: pinned, Version: "v4.0.0", ChecksumsSHA256: srv40.checksumsSHA, ReleaseBaseURL: srv40.server.URL, CacheRoot: cacheRoot}); err != nil {
			t.Fatal(err)
		}
		snapPinned := testutil.SnapshotDir(t, pinned)
		for _, opt := range []InitOptions{
			{RepoRoot: pinned, Unpinned: true},
			{RepoRoot: pinned, Unpinned: true, Force: true, Plan: true},
			{RepoRoot: pinned, Unpinned: true, Force: true},
		} {
			_, err := Init(ctx, opt)
			testutil.AssertErrCode(t, err, ErrAlreadyInitialized)
			testutil.AssertRepoUnchanged(t, pinned, snapPinned)
		}

		// 2) Pure unpinned repo with user modules & inline comments.
		unpinned := testutil.InitTempGitRepo(t)
		origCfg := "# top user comment\ntrunk: main # default branch\nmerge_mode: pr\nsource_roots:\n  - pkg\ncontracts:\n  - docs/api.md\n# module list\nmodules:\n  app:\n    path: pkg/app\n    test_cmd: \"go test ./...\"\n"
		if err := os.MkdirAll(filepath.Join(unpinned, ".mdf"), 0o755); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(unpinned, ".mdf", "config.yaml")
		if err := os.WriteFile(cfgPath, []byte(origCfg), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(unpinned, ".gitignore"), EnsureManagedGitignore(nil), 0o644); err != nil {
			t.Fatal(err)
		}
		snapUnp := testutil.SnapshotDir(t, unpinned)

		// Matching values without --force -> Noop.
		noopRes, err := Init(ctx, InitOptions{RepoRoot: unpinned, Unpinned: true, Trunk: "main", MergeMode: "pr"})
		if err != nil || !noopRes.Noop || noopRes.Applied {
			t.Fatalf("matching unpinned init should noop: res=%+v err=%v", noopRes, err)
		}
		testutil.AssertRepoUnchanged(t, unpinned, snapUnp)

		// Different --trunk without --force -> ERR_DIST_ALREADY_INITIALIZED (both plan & apply).
		for _, plan := range []bool{true, false} {
			_, err := Init(ctx, InitOptions{RepoRoot: unpinned, Unpinned: true, Plan: plan, Trunk: "dev"})
			testutil.AssertErrCode(t, err, ErrAlreadyInitialized)
			testutil.AssertRepoUnchanged(t, unpinned, snapUnp)
		}

		// With --force --trunk dev --merge-mode local -> updates trunk/merge_mode in-place, preserves modules/contracts/source_roots/comments, warns missing trunk dev.
		forceRes, err := Init(ctx, InitOptions{RepoRoot: unpinned, Unpinned: true, Force: true, Trunk: "dev", MergeMode: "local"})
		if err != nil || !forceRes.Applied {
			t.Fatalf("unpinned --force update failed: res=%+v err=%v", forceRes, err)
		}
		updatedRaw, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		updatedStr := string(updatedRaw)
		for _, want := range []string{"# top user comment", "# default branch", "# module list", "source_roots:", "contracts:", "test_cmd: \"go test ./...\""} {
			if !strings.Contains(updatedStr, want) {
				t.Fatalf("updated config lost %q:\n%s", want, updatedStr)
			}
		}
		parsedCfg, err := config.ParseRepoConfigBytes(updatedRaw)
		if err != nil || parsedCfg.Trunk != "dev" || parsedCfg.MergeMode != "local" || parsedCfg.Modules["app"].Path != "pkg/app" {
			t.Fatalf("parsed updated config mismatch: cfg=%+v err=%v", parsedCfg, err)
		}
		foundTrunkWarn := false
		for _, w := range forceRes.Warnings {
			if strings.Contains(w, "dev") {
				foundTrunkWarn = true
				break
			}
		}
		if !foundTrunkWarn {
			t.Fatalf("expected non-blocking warning about missing trunk 'dev', got warnings=%v", forceRes.Warnings)
		}
	})

	t.Run("boot.sh degraded to 0644 is repaired back to 0755 by same-version upgrade", func(t *testing.T) {
		repo := testutil.InitTempGitRepo(t)
		cacheRoot := filepath.Join(t.TempDir(), "cache")
		if _, err := Init(ctx, InitOptions{RepoRoot: repo, Version: "v4.0.0", ChecksumsSHA256: srv40.checksumsSHA, ReleaseBaseURL: srv40.server.URL, CacheRoot: cacheRoot}); err != nil {
			t.Fatal(err)
		}
		bootShPath := filepath.Join(repo, ".agents", "skills", "mdf", "boot.sh")
		if err := os.Chmod(bootShPath, 0o644); err != nil {
			t.Fatal(err)
		}
		upRes, err := Upgrade(ctx, UpgradeOptions{RepoRoot: repo, Version: "v4.0.0", ChecksumsSHA256: srv40.checksumsSHA, ReleaseBaseURL: srv40.server.URL, CacheRoot: cacheRoot})
		if err != nil || !upRes.Applied || upRes.Noop {
			t.Fatalf("same-version upgrade should repair 0644 boot.sh: res=%+v err=%v", upRes, err)
		}
		fi, err := os.Lstat(bootShPath)
		if err != nil || fi.Mode().Perm()&0o111 == 0 {
			t.Fatalf("boot.sh exec bit not repaired: mode=%v err=%v", fi.Mode(), err)
		}
		noopRes, err := Upgrade(ctx, UpgradeOptions{RepoRoot: repo, Version: "v4.0.0", ChecksumsSHA256: srv40.checksumsSHA, ReleaseBaseURL: srv40.server.URL, CacheRoot: cacheRoot})
		if err != nil || !noopRes.Noop {
			t.Fatalf("repeat upgrade after repair should noop: res=%+v err=%v", noopRes, err)
		}
	})
}

func TestB2_03_SameVersionWithCIIdempotencyAndSourcePlanZeroHTTP(t *testing.T) {
	ctx := context.Background()
	bin40 := getSharedHostMDFBin(t)
	srv40 := startMockReleaseServer(t, bin40)
	bin41 := getSharedV41VariantBin(t)
	srv41 := startMockReleaseServer(t, bin41)

	t.Run("same-version init --plan and apply --with-ci idempotency across cold and hot cache", func(t *testing.T) {
		repo := testutil.InitTempGitRepo(t)
		seedCache := filepath.Join(t.TempDir(), "seed-cache")
		// Seed pinned v4.0.0 WITHOUT --with-ci.
		if _, err := Init(ctx, InitOptions{
			RepoRoot:        repo,
			Version:         "v4.0.0",
			ChecksumsSHA256: srv40.checksumsSHA,
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       seedCache,
		}); err != nil {
			t.Fatalf("seed init failed: %v", err)
		}

		// Cold cache: init --plan --version v4.0.0 --checksums-sha256 <sum> --with-ci -> exit 0, zero repo & cache writes!
		coldCache := filepath.Join(t.TempDir(), "cold-cache")
		snapBeforePlan := testutil.SnapshotDir(t, repo)
		planCreate, err := Init(ctx, InitOptions{
			RepoRoot:        repo,
			Plan:            true,
			Version:         "v4.0.0",
			ChecksumsSHA256: srv40.checksumsSHA,
			WithCI:          true,
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       coldCache,
		})
		if err != nil || planCreate.Applied || planCreate.Noop {
			t.Fatalf("same-version --plan --with-ci (missing mdf-ci.yml) failed: res=%+v err=%v", planCreate, err)
		}
		if planCreate.PlannedActions[".github/workflows/mdf-ci.yml"] != "create" {
			t.Fatalf("expected planned action 'create' for missing mdf-ci.yml, got %+v", planCreate.PlannedActions)
		}

		// Also verify same-version --plan --with-ci WITHOUT --checksums-sha256 fetches checksums in memory with zero cache writes.
		planNoSum, err := Init(ctx, InitOptions{
			RepoRoot:       repo,
			Plan:           true,
			Version:        "v4.0.0",
			WithCI:         true,
			ReleaseBaseURL: srv40.server.URL,
			CacheRoot:      coldCache,
		})
		if err != nil || planNoSum.CandidateChecksumsSHA256 != srv40.checksumsSHA || planNoSum.PlannedActions[".github/workflows/mdf-ci.yml"] != "create" {
			t.Fatalf("same-version --plan without --checksums-sha256 failed: res=%+v err=%v", planNoSum, err)
		}
		testutil.AssertRepoUnchanged(t, repo, snapBeforePlan)
		if _, sErr := os.Lstat(coldCache); !os.IsNotExist(sErr) {
			t.Fatal("coldCache must not be created by --plan")
		}

		// Apply same-version --with-ci -> creates mdf-ci.yml.
		applyCI, err := Init(ctx, InitOptions{
			RepoRoot:        repo,
			Version:         "v4.0.0",
			ChecksumsSHA256: srv40.checksumsSHA,
			WithCI:          true,
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       coldCache,
		})
		if err != nil || !applyCI.Applied || applyCI.Noop {
			t.Fatalf("same-version apply --with-ci failed: res=%+v err=%v", applyCI, err)
		}
		ciPath := filepath.Join(repo, ".github", "workflows", "mdf-ci.yml")
		if _, err := os.Stat(ciPath); err != nil {
			t.Fatalf("mdf-ci.yml not created: %v", err)
		}

		// Repeat apply -> Noop: true.
		noopCI, err := Init(ctx, InitOptions{
			RepoRoot:        repo,
			Version:         "v4.0.0",
			ChecksumsSHA256: srv40.checksumsSHA,
			WithCI:          true,
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       coldCache,
		})
		if err != nil || !noopCI.Noop || noopCI.Applied {
			t.Fatalf("repeat apply --with-ci should noop: res=%+v err=%v", noopCI, err)
		}

		// Hot cache plan when mdf-ci.yml matches -> offline comparison yields Noop: true.
		hotPlan, err := Init(ctx, InitOptions{
			RepoRoot:        repo,
			Plan:            true,
			Version:         "v4.0.0",
			ChecksumsSHA256: srv40.checksumsSHA,
			WithCI:          true,
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       coldCache,
		})
		if err != nil || !hotPlan.Noop || hotPlan.Applied {
			t.Fatalf("hot cache --plan --with-ci on matching mdf-ci.yml should noop: res=%+v err=%v", hotPlan, err)
		}

		// Cold cache plan when mdf-ci.yml already exists -> does NOT download, returns verify_or_noop + warning.
		coldCache2 := filepath.Join(t.TempDir(), "cold-cache-2")
		coldPlanExisting, err := Init(ctx, InitOptions{
			RepoRoot:        repo,
			Plan:            true,
			Version:         "v4.0.0",
			ChecksumsSHA256: srv40.checksumsSHA,
			WithCI:          true,
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       coldCache2,
		})
		if err != nil || coldPlanExisting.Applied {
			t.Fatalf("cold cache --plan --with-ci on existing mdf-ci.yml failed: res=%+v err=%v", coldPlanExisting, err)
		}
		if coldPlanExisting.PlannedActions[".github/workflows/mdf-ci.yml"] != "verify_or_noop" || len(coldPlanExisting.Warnings) == 0 {
			t.Fatalf("expected verify_or_noop + warning, got %+v", coldPlanExisting)
		}
		if _, sErr := os.Lstat(coldCache2); !os.IsNotExist(sErr) {
			t.Fatal("coldCache2 must not be created by --plan")
		}

		// Custom edit to mdf-ci.yml: hot plan & apply without --force return ERR_DIST_ALREADY_INITIALIZED with zero repo writes!
		customCI := []byte("# user customized CI\nname: Custom\n")
		if err := os.WriteFile(ciPath, customCI, 0o644); err != nil {
			t.Fatal(err)
		}
		snapCustom := testutil.SnapshotDir(t, repo)

		_, err = Init(ctx, InitOptions{
			RepoRoot:        repo,
			Plan:            true,
			Version:         "v4.0.0",
			ChecksumsSHA256: srv40.checksumsSHA,
			WithCI:          true,
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       coldCache, // hot slot ready
		})
		testutil.AssertErrCode(t, err, ErrAlreadyInitialized)
		testutil.AssertRepoUnchanged(t, repo, snapCustom)

		_, err = Init(ctx, InitOptions{
			RepoRoot:        repo,
			Version:         "v4.0.0",
			ChecksumsSHA256: srv40.checksumsSHA,
			WithCI:          true,
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       coldCache2,
		})
		testutil.AssertErrCode(t, err, ErrAlreadyInitialized)
		testutil.AssertRepoUnchanged(t, repo, snapCustom)

		// Different version v4.1.0 without --force -> --plan returns ERR_DIST_ALREADY_INITIALIZED guiding mdf upgrade.
		_, err = Init(ctx, InitOptions{
			RepoRoot:        repo,
			Plan:            true,
			Version:         "v4.1.0",
			ChecksumsSHA256: srv41.checksumsSHA,
			WithCI:          true,
			ReleaseBaseURL:  srv41.server.URL,
			CacheRoot:       coldCache,
		})
		testutil.AssertErrCode(t, err, ErrAlreadyInitialized)
		if !strings.Contains(err.Error(), "mdf upgrade") {
			t.Fatalf("expected 'mdf upgrade' guidance, got: %v", err)
		}
		testutil.AssertRepoUnchanged(t, repo, snapCustom)
	})

	t.Run("Probe 3: hot-slot same-version plan --with-ci missing CI reports boot.sh exec-bit drift identically to apply", func(t *testing.T) {
		repo := testutil.InitTempGitRepo(t)
		hotCache := filepath.Join(t.TempDir(), "hot-cache")
		if _, err := Init(ctx, InitOptions{
			RepoRoot:        repo,
			Version:         "v4.0.0",
			ChecksumsSHA256: srv40.checksumsSHA,
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       hotCache,
		}); err != nil {
			t.Fatalf("seed init failed: %v", err)
		}

		bootShPath := filepath.Join(repo, ".agents", "skills", "mdf", "boot.sh")
		if err := os.Chmod(bootShPath, 0o644); err != nil {
			t.Fatal(err)
		}
		snapRepo := testutil.SnapshotDir(t, repo)
		snapHotCache := testutil.SnapshotDir(t, hotCache)

		// Cold-slot plan still performs zero repo/cache writes and reports CI create.
		coldCache := filepath.Join(t.TempDir(), "cold-cache")
		coldPlan, err := Init(ctx, InitOptions{
			RepoRoot:        repo,
			Plan:            true,
			Version:         "v4.0.0",
			ChecksumsSHA256: srv40.checksumsSHA,
			WithCI:          true,
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       coldCache,
		})
		if err != nil || coldPlan.Applied || coldPlan.Noop || !coldPlan.RequiresConfirmation {
			t.Fatalf("cold-slot plan failed: res=%+v err=%v", coldPlan, err)
		}
		if coldPlan.PlannedActions[".github/workflows/mdf-ci.yml"] != "create" {
			t.Fatalf("cold-slot plan actions = %+v, want create", coldPlan.PlannedActions)
		}
		if _, sErr := os.Lstat(coldCache); !os.IsNotExist(sErr) {
			t.Fatalf("coldCache must not be created during --plan, stat err=%v", sErr)
		}
		testutil.AssertRepoUnchanged(t, repo, snapRepo)

		// Hot-slot plan must share the exact diff calculation with apply: report both boot.sh exec-bit repair and CI create.
		hotPlan, err := Init(ctx, InitOptions{
			RepoRoot:        repo,
			Plan:            true,
			Version:         "v4.0.0",
			ChecksumsSHA256: srv40.checksumsSHA,
			WithCI:          true,
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       hotCache,
		})
		if err != nil || hotPlan.Applied || hotPlan.Noop || !hotPlan.RequiresConfirmation {
			t.Fatalf("hot-slot plan failed: res=%+v err=%v", hotPlan, err)
		}
		wantFiles := []string{".agents/skills/mdf/boot.sh", ".github/workflows/mdf-ci.yml"}
		if !reflect.DeepEqual(hotPlan.PlannedFiles, wantFiles) {
			t.Fatalf("hot-slot plan PlannedFiles = %v, want %v", hotPlan.PlannedFiles, wantFiles)
		}
		if hotPlan.PlannedActions[".github/workflows/mdf-ci.yml"] != "create" {
			t.Fatalf("hot-slot plan PlannedActions = %+v, want create for mdf-ci.yml", hotPlan.PlannedActions)
		}
		testutil.AssertRepoUnchanged(t, repo, snapRepo)
		testutil.AssertRepoUnchanged(t, hotCache, snapHotCache)

		// Apply must write the exact same file list, restore boot.sh 0755, and create mdf-ci.yml.
		applyRes, err := Init(ctx, InitOptions{
			RepoRoot:        repo,
			Version:         "v4.0.0",
			ChecksumsSHA256: srv40.checksumsSHA,
			WithCI:          true,
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       hotCache,
		})
		if err != nil || !applyRes.Applied || applyRes.Noop {
			t.Fatalf("hot-slot apply failed: res=%+v err=%v", applyRes, err)
		}
		if !reflect.DeepEqual(applyRes.WrittenFiles, hotPlan.PlannedFiles) {
			t.Fatalf("apply WrittenFiles %v != plan PlannedFiles %v", applyRes.WrittenFiles, hotPlan.PlannedFiles)
		}
		fi, err := os.Lstat(bootShPath)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
			t.Fatalf("boot.sh exec bit not repaired: mode=%v err=%v", fi.Mode(), err)
		}
		if _, err := os.Stat(filepath.Join(repo, ".github", "workflows", "mdf-ci.yml")); err != nil {
			t.Fatalf("mdf-ci.yml missing after apply: %v", err)
		}

		// Repeat plan and apply are both idempotent Noop.
		repeatPlan, err := Init(ctx, InitOptions{
			RepoRoot:        repo,
			Plan:            true,
			Version:         "v4.0.0",
			ChecksumsSHA256: srv40.checksumsSHA,
			WithCI:          true,
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       hotCache,
		})
		if err != nil || !repeatPlan.Noop || repeatPlan.Applied || len(repeatPlan.PlannedFiles) != 0 {
			t.Fatalf("repeat hot-slot plan should noop: res=%+v err=%v", repeatPlan, err)
		}
		repeatApply, err := Init(ctx, InitOptions{
			RepoRoot:        repo,
			Version:         "v4.0.0",
			ChecksumsSHA256: srv40.checksumsSHA,
			WithCI:          true,
			ReleaseBaseURL:  srv40.server.URL,
			CacheRoot:       hotCache,
		})
		if err != nil || !repeatApply.Noop || repeatApply.Applied || len(repeatApply.WrittenFiles) != 0 {
			t.Fatalf("repeat apply should noop: res=%+v err=%v", repeatApply, err)
		}
	})

	t.Run("source-track init --plan issues zero HTTP requests and zero writes", func(t *testing.T) {
		var reqCount atomic.Int32
		strictSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqCount.Add(1)
			http.Error(w, "no HTTP allowed in source-track --plan", http.StatusTeapot)
		}))
		t.Cleanup(strictSrv.Close)

		repo := testutil.InitTempGitRepo(t)
		coldCache := filepath.Join(t.TempDir(), "src-plan-cache")
		snap := testutil.SnapshotDir(t, repo)
		sha40 := strings.Repeat("a", 40)

		res, err := Init(ctx, InitOptions{
			RepoRoot:       repo,
			Plan:           true,
			Version:        sha40,
			SourceRepo:     filepath.Join(t.TempDir(), "bare.git"),
			ReleaseBaseURL: strictSrv.URL,
			HTTPClient:     strictSrv.Client(),
			CacheRoot:      coldCache,
		})
		if err != nil || res.Track != TrackSource || res.CandidateChecksumsSHA256 != "source:"+sha40 {
			t.Fatalf("source --plan = (%+v, %v)", res, err)
		}
		if reqCount.Load() != 0 {
			t.Fatalf("expected 0 HTTP requests for source-track --plan, got %d", reqCount.Load())
		}
		testutil.AssertRepoUnchanged(t, repo, snap)
		if _, sErr := os.Lstat(coldCache); !os.IsNotExist(sErr) {
			t.Fatal("source --plan must not create cacheRoot")
		}
	})
}

func TestB2_04_TransactionSliceRollbackAndErrorSurfacing(t *testing.T) {
	t.Run("committed==2 failure restores snaps[:2] only and never rewrites snaps[2:]", func(t *testing.T) {
		root := t.TempDir()
		ops := []txFileOp{
			{RelPath: "a/f0.txt", Data: []byte("new-0"), Perm: 0o644},
			{RelPath: "a/f1.txt", Data: []byte("new-1"), Perm: 0o644},
			{RelPath: "b/f2.txt", Data: []byte("new-2"), Perm: 0o644},
			{RelPath: "b/f3.txt", Data: []byte("new-3"), Perm: 0o644},
			{RelPath: "b/f4.txt", Data: []byte("new-4"), Perm: 0o644},
		}
		origInos := make(map[string]uint64, len(ops))
		for i, op := range ops {
			full := filepath.Join(root, filepath.FromSlash(op.RelPath))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte("orig-"+string(rune('0'+i))), 0o644); err != nil {
				t.Fatal(err)
			}
			origInos[op.RelPath] = fileInode(t, full)
		}
		before := testutil.SnapshotDir(t, root)

		_, err := commitFileTransaction(root, ops, func(idx int, relPath string) error {
			if idx == 2 {
				return errors.New("injected failure at committed==2")
			}
			return nil
		})
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
		testutil.AssertRepoUnchanged(t, root, before)

		// Crucially: snaps[2:] (f2, f3, f4) must NEVER have been touched/rewritten (exact same inode!).
		for _, untouched := range []string{"b/f2.txt", "b/f3.txt", "b/f4.txt"} {
			gotIno := fileInode(t, filepath.Join(root, filepath.FromSlash(untouched)))
			if gotIno != origInos[untouched] {
				t.Fatalf("uncommitted file %s was rewritten during rollback: got ino=%d want=%d", untouched, gotIno, origInos[untouched])
			}
		}

		// Paired recovery without hook succeeds.
		if _, err := commitFileTransaction(root, ops, nil); err != nil {
			t.Fatalf("paired recovery commitFileTransaction failed: %v", err)
		}
	})

	t.Run("committed==0 failure cleans staged temps and newly created empty dirs without touching snaps", func(t *testing.T) {
		root := t.TempDir()
		existingFile := filepath.Join(root, "existing.txt")
		if err := os.WriteFile(existingFile, []byte("keep-me"), 0o644); err != nil {
			t.Fatal(err)
		}
		origIno := fileInode(t, existingFile)
		ops := []txFileOp{
			{RelPath: "existing.txt", Data: []byte("new-val"), Perm: 0o644},
			{RelPath: "newdir/sub/fresh.txt", Data: []byte("fresh"), Perm: 0o644},
		}
		before := testutil.SnapshotDir(t, root)
		_, err := commitFileTransaction(root, ops, func(idx int, relPath string) error {
			if idx == 0 {
				return errors.New("fail at committed==0")
			}
			return nil
		})
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
		testutil.AssertRepoUnchanged(t, root, before)
		if gotIno := fileInode(t, existingFile); gotIno != origIno {
			t.Fatalf("existing.txt rewritten when committed==0: got=%d want=%d", gotIno, origIno)
		}
		if _, sErr := os.Lstat(filepath.Join(root, "newdir")); !os.IsNotExist(sErr) {
			t.Fatalf("newly created empty dir newdir was not cleaned up: %v", sErr)
		}
	})

	t.Run("UpdateRepoConfigDefaults preserves comments CRLF modules and validates inputs", func(t *testing.T) {
		// Nil existing -> delegates to RenderUnpinnedRepoConfig.
		fresh, err := UpdateRepoConfigDefaults(nil, "v4", "local")
		if err != nil || string(fresh) != "trunk: v4\nmerge_mode: local\n" {
			t.Fatalf("UpdateRepoConfigDefaults(nil) = (%q, %v)", fresh, err)
		}
		// Existing missing trunk/merge_mode -> inserts at top after leading comments and preserves CRLF & modules.
		srcCRLF := "# header\r\nmodules:\r\n  app:\r\n    path: .\r\n    test_cmd: \"go test ./...\"\r\n"
		outCRLF, err := UpdateRepoConfigDefaults([]byte(srcCRLF), "v4", "pr")
		if err != nil {
			t.Fatalf("UpdateRepoConfigDefaults insert failed: %v", err)
		}
		if !strings.Contains(string(outCRLF), "\r\n") || !strings.Contains(string(outCRLF), "# header") {
			t.Fatalf("expected CRLF & header preserved:\n%q", outCRLF)
		}
		parsed, err := config.ParseRepoConfigBytes(outCRLF)
		if err != nil || parsed.Trunk != "v4" || parsed.MergeMode != "pr" || parsed.Modules["app"].Path != "." {
			t.Fatalf("parsed CRLF config = (%+v, %v)", parsed, err)
		}
		// Invalid bare branch or merge_mode rejected.
		_, err = UpdateRepoConfigDefaults(outCRLF, "refs/heads/v4", "")
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		_, err = UpdateRepoConfigDefaults(outCRLF, "", "rebase")
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		// MinimalModulesYAMLHint itself must parse cleanly as valid RepoConfig.
		hintCfg, err := config.ParseRepoConfigBytes([]byte("trunk: main\nmerge_mode: pr\n" + config.MinimalModulesYAMLHint + "\n"))
		if err != nil || hintCfg.Modules["app"].Path != "." || hintCfg.Modules["app"].TestCmd != "go test ./..." {
			t.Fatalf("MinimalModulesYAMLHint failed ParseRepoConfigBytes: cfg=%+v err=%v", hintCfg, err)
		}
		// Quoted scalar containing '#' and escaped quotes + inline comment preservation.
		quotedCfg := "trunk: \"main\" # keep quoted comment\nmerge_mode: 'pr' # keep mode comment\n"
		updatedQ, err := UpdateRepoConfigDefaults([]byte(quotedCfg), "v4", "local")
		if err != nil || !strings.Contains(string(updatedQ), "# keep quoted comment") || !strings.Contains(string(updatedQ), "# keep mode comment") {
			t.Fatalf("quoted inline comments lost: %q err=%v", updatedQ, err)
		}
		if got := splitYAMLInlineComment(` "val\"#still-in-quotes" # real-comment`); got != " # real-comment" {
			t.Fatalf("splitYAMLInlineComment = %q", got)
		}
		// Invalid YAML rejected.
		_, err = UpdateRepoConfigDefaults([]byte("modules: [bad\n"), "v4", "")
		testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
	})

	t.Run("missing trunk warning reuses gitprobe across normal linked packed refs with zero git calls and atomicity", func(t *testing.T) {
		// Empty PATH proves zero git subprocesses are spawned under standard files ref storage.
		t.Setenv("PATH", t.TempDir())

		// 1) Non-git dir & empty trunk emit no warning.
		nonGit := t.TempDir()
		if got := appendMissingTrunkWarning(nil, nonGit, ""); len(got) != 0 {
			t.Fatalf("empty trunk warning = %v, want empty", got)
		}
		if got := appendMissingTrunkWarning(nil, nonGit, "main"); len(got) != 0 {
			t.Fatalf("non-git warning = %v, want empty", got)
		}

		// 2) Standard .git dir with HEAD, loose ref, packed remote ref, and comment mentioning refstorage/reftable.
		gRoot := t.TempDir()
		dotGit := filepath.Join(gRoot, ".git")
		if err := os.MkdirAll(filepath.Join(dotGit, "refs", "heads"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dotGit, "HEAD"), []byte("ref: refs/heads/v4\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dotGit, "config"), []byte("[core]\n\trepositoryformatversion = 0\n# comment mentioning refstorage and reftable must not fool files detection\n[remote \"origin\"]\n\turl = https://example.invalid/refstorage-reftable.git\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dotGit, "refs", "heads", "v4"), []byte("0123456789abcdef0123456789abcdef01234567\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dotGit, "packed-refs"), []byte("# pack-refs\n0123456789abcdef0123456789abcdef01234567 refs/remotes/origin/release/1.0\n^0123456789abcdef0123456789abcdef01234567\nmalformed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := appendMissingTrunkWarning(nil, gRoot, "v4"); len(got) != 0 {
			t.Fatalf("loose ref v4 unexpected warning: %v", got)
		}
		if got := appendMissingTrunkWarning(nil, gRoot, "release/1.0"); len(got) != 0 {
			t.Fatalf("packed remote ref unexpected warning: %v", got)
		}
		if got := appendMissingTrunkWarning(nil, gRoot, "missing"); len(got) != 1 || !strings.Contains(got[0], `"missing"`) {
			t.Fatalf("missing ref warning = %v, want 1 warning for missing", got)
		}

		// 3) Linked worktree (.git file + relative commondir) + atomicity on plan/reject + paired recovery.
		wtRoot := t.TempDir()
		wtGitDir := filepath.Join(dotGit, "worktrees", "wt1")
		if err := os.MkdirAll(wtGitDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wtGitDir, "HEAD"), []byte("ref: refs/heads/feat/wt\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wtRoot, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := appendMissingTrunkWarning(nil, wtRoot, "v4"); len(got) != 0 {
			t.Fatalf("linked wt loose ref v4 unexpected warning: %v", got)
		}
		if got := appendMissingTrunkWarning(nil, wtRoot, "release/1.0"); len(got) != 0 {
			t.Fatalf("linked wt packed remote ref unexpected warning: %v", got)
		}

		snapWT := testutil.SnapshotDir(t, wtRoot)
		snapCommon := testutil.SnapshotDir(t, dotGit)
		planWT, err := Init(context.Background(), InitOptions{RepoRoot: wtRoot, Unpinned: true, Plan: true, Trunk: "missing-wt"})
		if err != nil || planWT.Applied || len(planWT.Warnings) != 1 || !strings.Contains(planWT.Warnings[0], `"missing-wt"`) {
			t.Fatalf("linked wt plan missing trunk = (%+v, %v)", planWT, err)
		}
		testutil.AssertRepoUnchanged(t, wtRoot, snapWT)
		testutil.AssertRepoUnchanged(t, dotGit, snapCommon)

		// Apply on linked worktree succeeds non-blockingly with missing-trunk warning, then conflicting non-force rejects atomically.
		applyWT, err := Init(context.Background(), InitOptions{RepoRoot: wtRoot, Unpinned: true, Trunk: "missing-wt"})
		if err != nil || !applyWT.Applied || !strings.Contains(strings.Join(applyWT.Warnings, "\n"), `"missing-wt"`) {
			t.Fatalf("linked wt apply missing trunk = (%+v, %v)", applyWT, err)
		}
		snapAfter := testutil.SnapshotDir(t, wtRoot)
		_, err = Init(context.Background(), InitOptions{RepoRoot: wtRoot, Unpinned: true, Trunk: "v4"})
		testutil.AssertErrCode(t, err, ErrAlreadyInitialized)
		testutil.AssertRepoUnchanged(t, wtRoot, snapAfter)
		testutil.AssertRepoUnchanged(t, dotGit, snapCommon)

		// Paired recovery switching trunk to existing v4 clears the missing-trunk warning.
		recWT, err := Init(context.Background(), InitOptions{RepoRoot: wtRoot, Unpinned: true, Force: true, Trunk: "v4"})
		if err != nil || !recWT.Applied || strings.Contains(strings.Join(recWT.Warnings, "\n"), "not found in refs/heads/") {
			t.Fatalf("linked wt recovery to existing v4 = (%+v, %v)", recWT, err)
		}

		// 4) guardManagedRepoPaths: regular file obstructing parent dir & dir obstructing leaf.
		obstructed := t.TempDir()
		if err := os.WriteFile(filepath.Join(obstructed, ".agents"), []byte("file-not-dir"), 0o644); err != nil {
			t.Fatal(err)
		}
		testutil.AssertErrCode(t, guardManagedRepoPaths(obstructed), errcode.ErrInternal)
		_ = os.Remove(filepath.Join(obstructed, ".agents"))
		if err := os.MkdirAll(filepath.Join(obstructed, ".agents", "skills", "mdf", "SKILL.md"), 0o755); err != nil {
			t.Fatal(err)
		}
		testutil.AssertErrCode(t, guardManagedRepoPaths(obstructed), errcode.ErrInternal)

		// 5) Fast unpinned edge cases: missing keys inserted without --force, merge_mode conflict rejected, invalid flags.
		uRepo := t.TempDir()
		if err := os.MkdirAll(filepath.Join(uRepo, ".mdf"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(uRepo, ".mdf", "config.yaml"), []byte("modules:\n  app:\n    path: .\n    test_cmd: \"true\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		resU, err := Init(context.Background(), InitOptions{RepoRoot: uRepo, Unpinned: true})
		if err != nil || !resU.Applied {
			t.Fatalf("unpinned insert missing keys = (%+v, %v)", resU, err)
		}
		// Non-empty modules should NOT emit MinimalModulesYAMLHint.
		for _, w := range resU.Warnings {
			if strings.Contains(w, "no modules configured") {
				t.Fatalf("unexpected empty-modules hint when modules configured: %v", resU.Warnings)
			}
		}
		// Conflicting merge_mode without --force -> ERR_DIST_ALREADY_INITIALIZED.
		_, err = Init(context.Background(), InitOptions{RepoRoot: uRepo, Unpinned: true, MergeMode: "local"})
		testutil.AssertErrCode(t, err, ErrAlreadyInitialized)
		// Invalid options fast checks.
		_, err = Init(context.Background(), InitOptions{RepoRoot: uRepo, Unpinned: true, MergeMode: "bad"})
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		_, err = Init(context.Background(), InitOptions{RepoRoot: uRepo, Unpinned: true, Trunk: "refs/heads/v4"})
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		_, err = Init(context.Background(), InitOptions{RepoRoot: uRepo, Unpinned: true, Version: "v4.0.0"})
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		_, err = Init(context.Background(), InitOptions{RepoRoot: uRepo, Plan: true, Version: "not-a-semver"})
		testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)
		sha40 := strings.Repeat("c", 40)
		_, err = Init(context.Background(), InitOptions{RepoRoot: uRepo, Plan: true, Version: sha40, ChecksumsSHA256: "source:" + strings.Repeat("d", 40)})
		testutil.AssertErrCode(t, err, ErrChecksumMismatch)
	})

	t.Run("rollback IO error surfaces ERR_INTERNAL listing affected path and recovers when permissions restored", func(t *testing.T) {
		root := t.TempDir()
		dirA := filepath.Join(root, "a")
		if err := os.MkdirAll(dirA, 0o755); err != nil {
			t.Fatal(err)
		}
		f0 := filepath.Join(dirA, "f0.txt")
		if err := os.WriteFile(f0, []byte("orig-0"), 0o644); err != nil {
			t.Fatal(err)
		}
		ops := []txFileOp{
			{RelPath: "a/f0.txt", Data: []byte("new-0"), Perm: 0o644},
			{RelPath: "b/f1.txt", Data: []byte("new-1"), Perm: 0o644},
			{RelPath: "b/f2.txt", Data: []byte("new-2"), Perm: 0o644},
		}
		t.Cleanup(func() { _ = os.Chmod(dirA, 0o755) })

		_, err := commitFileTransaction(root, ops, func(idx int, relPath string) error {
			if idx == 2 {
				// Make dirA read-only so rollback cannot write temp file or rename back a/f0.txt!
				if cErr := os.Chmod(dirA, 0o555); cErr != nil {
					t.Fatal(cErr)
				}
				return errcode.New(errcode.ErrCheckFailed, "trigger rollback with read-only dirA")
			}
			return nil
		})
		// Because rollback itself failed with I/O error, the error MUST surface ERR_INTERNAL naming a/f0.txt!
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
		if !strings.Contains(err.Error(), "a/f0.txt") {
			t.Fatalf("expected rollback error to list affected path a/f0.txt, got: %v", err)
		}

		// Restore dir permissions and recover in-place.
		if err := os.Chmod(dirA, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := commitFileTransaction(root, ops, nil); err != nil {
			t.Fatalf("in-place recovery after restoring dirA permissions failed: %v", err)
		}
	})
}
