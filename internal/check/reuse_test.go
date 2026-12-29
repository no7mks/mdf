package check_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/no7mks/mdf/internal/check"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestBranchCheckTargetIndexIsolationAndChangesDeadLink(t *testing.T) {
	repoDir := testutil.InitTempGitRepo(t)
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, out)
		}
	}
	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	runGit("branch", "-M", "v4")
	write(".mdf/config.yaml", `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  a:
    path: pkg/a
    docs:
      - docs/system/a.md
  b:
    path: pkg/b
    docs:
      - docs/system/b.md
  pay:
    path: pkg/pay
`)
	write("pkg/a/a.go", "package a\n")
	write("pkg/b/b.go", "package b\n")
	write("pkg/pay/pay.go", "package pay\n")
	write("docs/system/a.md", "# A\n")
	write("docs/system/b.md", "# B\n\nHistorical [dead](./gone.md).\n")
	write("docs/system/pay/overview.md", "# Pay\nTracks [pay](../../../pkg/pay/pay.go).\n")
	runGit("add", ".")
	runGit("commit", "-m", "base")

	runGit("checkout", "-b", "feat/changes-dead")
	changeRel := "changes/unreleased/x.md"
	write(changeRel, "---\ncategory: Changed\n---\n\n- ok\n\nBroken [link](./nope.md).\n")

	probeRepo := func() (config.RepoConfig, gitprobe.ProbeResult, scope.Projection) {
		t.Helper()
		repo, err := gitprobe.DiscoverRepo(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		eff, err := config.LoadEffective(repo.Root, config.Overrides{})
		if err != nil {
			t.Fatal(err)
		}
		pr, err := gitprobe.Probe(repo, gitprobe.Options{
			TargetRef:       eff.TargetRef,
			ManagedPrefixes: scope.ManagedPrefixes(eff.Repo),
			HistoryPaths:    []string{".mdf/config.yaml"},
		})
		if err != nil {
			t.Fatal(err)
		}
		proj := scope.Project(scope.ProjectInput{
			RepoRoot:         repo.Root,
			Config:           eff.Repo,
			BaseConfigBytes:  pr.HistoryBlobs["B:.mdf/config.yaml"],
			BaseConfigExists: len(pr.HistoryBlobs["B:.mdf/config.yaml"]) > 0,
			HeadConfigBytes:  pr.HistoryBlobs["H:.mdf/config.yaml"],
			HeadConfigExists: len(pr.HistoryBlobs["H:.mdf/config.yaml"]) > 0,
			Probe:            pr,
		})
		return eff.Repo, pr, proj
	}

	cfg, pr, proj := probeRepo()
	reader := factindex.FSBlobReader(repoDir, pr.W)
	preIdx, err := factindex.Build(cfg, pr.W, reader)
	if err != nil {
		t.Fatal(err)
	}
	if len(preIdx.DeadLinks) == 0 {
		t.Fatalf("expected preIdx to carry historical dead links")
	}

	// #103 negative: full repo snapshot zero side effects, historical debt isolated, changes/** dead_link reported.
	snap := testutil.SnapshotDir(t, repoDir)
	var outIdx *factindex.Index
	rep, err := check.Run(check.Input{
		Mode:         check.ModeBranch,
		Config:       cfg,
		BaseConfig:   &cfg,
		BaseTree:     pr.B,
		TargetTree:   pr.W,
		TargetIndex:  preIdx,
		OutTreeIndex: &outIdx,
		CheckScope:   proj.Worktree.Check,
		ReadBlob:     reader,
	})
	testutil.AssertRepoUnchanged(t, repoDir, snap)
	testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
	if outIdx == nil {
		t.Fatalf("expected OutTreeIndex to be returned on ModeBranch")
	}
	sawChangesDeadLink := false
	for _, f := range rep.Findings {
		if f.Path == "docs/system/b.md" {
			t.Fatalf("historical dead link from preIdx leaked into ModeBranch: %+v", f)
		}
		if f.Path == changeRel && f.Rule == check.RuleDeadLink {
			sawChangesDeadLink = true
		}
	}
	if !sawChangesDeadLink {
		t.Fatalf("expected dead_link finding on %s, got %+v", changeRel, rep.Findings)
	}

	// #103 paired recovery in the same repo: fix dead link and confirm ModeBranch succeeds.
	write(changeRel, "---\ncategory: Changed\n---\n\n- fixed\n")
	cfg2, pr2, proj2 := probeRepo()
	reader2 := factindex.FSBlobReader(repoDir, pr2.W)
	preIdx2, err := factindex.Build(cfg2, pr2.W, reader2)
	if err != nil {
		t.Fatal(err)
	}
	snap2 := testutil.SnapshotDir(t, repoDir)
	rep2, err := check.Run(check.Input{
		Mode:        check.ModeBranch,
		Config:      cfg2,
		BaseConfig:  &cfg2,
		BaseTree:    pr2.B,
		TargetTree:  pr2.W,
		TargetIndex: preIdx2,
		CheckScope:  proj2.Worktree.Check,
		ReadBlob:    reader2,
	})
	testutil.AssertRepoUnchanged(t, repoDir, snap2)
	if err != nil || len(rep2.Findings) != 0 {
		t.Fatalf("recovered ModeBranch failed: err=%v findings=%+v", err, rep2.Findings)
	}

	// #103 real-Git hot TargetIndex orphan leaf check + recovery on the same fixture:
	// - Genuine orphan leaf under affected module (linked only by README.md) fails identically on cold and hot;
	// - Repo snapshot including .git/** stays unchanged;
	// - Adding a valid code link and rebuilding the hot TargetIndex restores 0 findings on both cold and hot.
	orphanRel := "docs/system/pay/stray.md"
	write(orphanRel, "# Stray Leaf\nNo FactDoc or code links.\n")
	write("README.md", "# Root\nSee [stray]("+orphanRel+").\n")
	write("pkg/pay/pay.go", "package pay\n// touched\n")
	checkColdHot := func(wantOrphan bool) {
		t.Helper()
		c, p, pj := probeRepo()
		rd := factindex.FSBlobReader(repoDir, p.W)
		hotIdx, bErr := factindex.Build(c, p.W, rd)
		if bErr != nil {
			t.Fatal(bErr)
		}
		snap := testutil.SnapshotDir(t, repoDir)
		in := check.Input{
			Mode:       check.ModeBranch,
			Config:     c,
			BaseConfig: &c,
			BaseTree:   p.B,
			TargetTree: p.W,
			CheckScope: pj.Worktree.Check,
			ReadBlob:   rd,
		}
		coldRep, coldErr := check.Run(in)
		in.TargetIndex = hotIdx
		hotRep, hotErr := check.Run(in)
		testutil.AssertRepoUnchanged(t, repoDir, snap)
		if !reflect.DeepEqual(coldRep, hotRep) {
			t.Fatalf("cold/hot mismatch: cold=%+v hot=%+v", coldRep, hotRep)
		}
		if wantOrphan {
			testutil.AssertErrCode(t, coldErr, errcode.ErrCheckFailed)
			testutil.AssertErrCode(t, hotErr, errcode.ErrCheckFailed)
			if len(hotRep.Findings) != 1 || hotRep.Findings[0].Rule != check.RuleOrphanFactDoc || hotRep.Findings[0].Path != orphanRel {
				t.Fatalf("expected only orphan_fact_doc on %s, got %+v", orphanRel, hotRep.Findings)
			}
			return
		}
		if coldErr != nil || hotErr != nil || len(hotRep.Findings) != 0 {
			t.Fatalf("expected 0 findings after recovery: coldErr=%v hotErr=%v findings=%+v", coldErr, hotErr, hotRep.Findings)
		}
	}
	checkColdHot(true)
	write(orphanRel, "# Stray Leaf\nSee [code](../../../pkg/pay/pay.go).\n")
	checkColdHot(false)
}
