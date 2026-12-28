package importv3

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestImportV3Issue173BudgetsDisclosure(t *testing.T) {
	t.Parallel()
	repo := buildTwoModuleV3VerifyRepo(t, `budgets:
  quick: 30
  smoke: 120
  release: 600
verification:
  budgets:
    quick: 20
    smoke: 90
modules:
  mod-a:
    sourceset:
      - mod-a/**
    smoke:
      command: "echo ok"
  mod-b:
    sourceset:
      - mod-b/**
    smoke:
      command: "echo ok"
`)
	writeFile(t, repo, ".mdf/manifest.yaml", `schema_version: 3
workflow:
  model: github-flow
  trunk: master
implementation_roots:
  - mod-a/**
  - mod-b/**
budgets:
  release: 900
`)
	runGit(t, repo, "add", ".mdf/manifest.yaml")
	runGit(t, repo, "commit", "-m", "add manifest budgets")

	snap := testutil.SnapshotDir(t, repo)
	planRes, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
	if err != nil {
		t.Fatalf("plan failed: %v", err)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)

	unmapped := make(map[string]bool, len(planRes.UnmappedItems))
	for _, item := range planRes.UnmappedItems {
		unmapped[item] = true
	}
	diffs := make(map[string]AdaptationDiff, len(planRes.AdaptationDiffs))
	for _, d := range planRes.AdaptationDiffs {
		diffs[d.SourceKey] = d
	}
	for _, key := range []string{"budgets", "verification.budgets", "manifest.budgets"} {
		if !unmapped[key] {
			t.Fatalf("expected %q in unmapped_items, got %v", key, planRes.UnmappedItems)
		}
		d, ok := diffs[key]
		if !ok || d.Status != "needs_adaptation" || !strings.Contains(d.Diff, "--timeout") {
			t.Fatalf("expected needs_adaptation diff referencing --timeout for %q, got %+v", key, d)
		}
	}
	if diffs["budgets"].Original != "quick=30, release=600, smoke=120" {
		t.Fatalf("unexpected budgets summary: %q", diffs["budgets"].Original)
	}

	applyRes, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
	if err != nil || !applyRes.Applied {
		t.Fatalf("apply failed: res=%+v err=%v", applyRes, err)
	}
	cfgRaw, err := os.ReadFile(filepath.Join(repo, ".mdf/config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.ParseRepoConfigBytes(cfgRaw); err != nil {
		t.Fatalf("generated config.yaml invalid: %v\n%s", err, string(cfgRaw))
	}
	if strings.Contains(string(cfgRaw), "budgets") {
		t.Fatalf("v4 config.yaml must not restore v3 budgets:\n%s", string(cfgRaw))
	}
}
