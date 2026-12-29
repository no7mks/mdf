package importv3

import (
	"context"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestImportV3Issue168HooksMigrationAndErrors(t *testing.T) {
	t.Parallel()

	t.Run("valid rule aliases migrate and rerun is noop", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGit(t, repo, "branch", "-M", "master")
		writeFile(t, repo, "pkg/a/a.go", "package a\n")
		writeFile(t, repo, "docs/system/a.md", "---\ntitle: A\nevidence:\n  - pkg/a/a.go\n---\n\n# A\n")
		writeFile(t, repo, ".mdf/hooks/post-start.md", "# Post Start\n")
		writeFile(t, repo, ".mdf/hooks/pre-finish.md", "# Pre Finish\n")
		writeFile(t, repo, ".mdf/manifest.yaml", `schema_version: 3
workflow:
  model: gitflow
  trunk: master
implementation_roots:
  - pkg/**
hooks:
  post-gitflow-start:
    type: rule
    path: ".mdf/hooks/post-start.md"
  pre-gitflow-finish:
    type: rule
    path: ".mdf/hooks/pre-finish.md"
`)
		writeFile(t, repo, ".mdf/modules.yaml", `modules:
  a:
    sourceset:
      - pkg/a/**
    smoke:
      command: "true"
`)
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "v3 hooks base")

		applyRes, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
		if err != nil {
			t.Fatalf("apply failed: %v", err)
		}
		if !applyRes.CheckFullReady {
			t.Fatalf("expected check_full_ready=true, got findings=%+v warnings=%v", applyRes.CheckFindings, applyRes.Warnings)
		}
		cfg, err := config.LoadRepoConfig(repo)
		if err != nil {
			t.Fatalf("LoadRepoConfig failed: %v", err)
		}
		if cfg.Hooks.PostStart != ".mdf/hooks/post-start.md" || cfg.Hooks.PreFinish != ".mdf/hooks/pre-finish.md" {
			t.Fatalf("unexpected migrated hooks: %+v", cfg.Hooks)
		}

		// Rerun --apply is idempotent noop.
		rerun, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
		if err != nil {
			t.Fatalf("rerun apply failed: %v", err)
		}
		if !rerun.Noop {
			t.Fatalf("expected rerun noop=true, got noop=%v written=%v removed=%v", rerun.Noop, rerun.WrittenFiles, rerun.RemovedFiles)
		}
	})

	t.Run("conflicting aliases, missing, dir, command, scalar, unknown, rule+command reported without writing", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGit(t, repo, "branch", "-M", "master")
		writeFile(t, repo, "pkg/a/a.go", "package a\n")
		writeFile(t, repo, ".mdf/hooks/a.md", "# A\n")
		writeFile(t, repo, ".mdf/hooks/b.md", "# B\n")
		writeFile(t, repo, ".mdf/hooks/dir/file.md", "# Dir\n")
		writeFile(t, repo, ".mdf/modules.yaml", `modules:
  a:
    sourceset:
      - pkg/a/**
    docs: none
    smoke:
      command: "true"
`)

		manifestCases := []struct {
			name     string
			hooks    string
			wantSub  []string
			wantHook config.HooksConfig
		}{
			{
				name: "conflicting post_start aliases (different paths)",
				hooks: `
hooks:
  post-start:
    type: rule
    path: ".mdf/hooks/a.md"
  post-gitflow-start:
    type: rule
    path: ".mdf/hooks/b.md"
`,
				wantSub: []string{"conflicting aliases (post-gitflow-start, post-start) for hooks.post_start"},
			},
			{
				name: "conflicting pre_finish aliases (rule + command)",
				hooks: `
hooks:
  pre-finish:
    type: rule
    path: ".mdf/hooks/a.md"
  pre-gitflow-finish:
    type: command
    command: "echo hi"
`,
				wantSub: []string{"conflicting aliases (pre-finish, pre-gitflow-finish) for hooks.pre_finish"},
			},
			{
				name: "missing, dir, command, scalar, unknown, rule+command",
				hooks: `
hooks:
  post-start:
    type: rule
    path: ".mdf/hooks/missing.md"
  pre-finish:
    type: rule
    path: ".mdf/hooks/dir"
  pre-push: "echo hi"
`,
				wantSub: []string{
					"manifest.hooks.post-start: missing or non-regular rule path .mdf/hooks/missing.md",
					"manifest.hooks.pre-finish: missing or non-regular rule path .mdf/hooks/dir",
					"manifest.hooks.pre-push: unsupported hook name",
				},
			},
			{
				name: "type command and rule with command",
				hooks: `
hooks:
  post-start:
    type: command
    command: "echo hi"
  pre-finish:
    type: rule
    path: ".mdf/hooks/a.md"
    command: "echo nope"
`,
				wantSub: []string{
					`manifest.hooks.post-start: unsupported hook type "command"`,
					"manifest.hooks.pre-finish: command field is not auto-executed in v4",
				},
			},
			{
				name: "scalar entry",
				hooks: `
hooks:
  post-start: "echo scalar"
`,
				wantSub: []string{"manifest.hooks.post-start: unsupported non-mapping hook entry"},
			},
		}

		for _, tc := range manifestCases {
			manifest := "schema_version: 3\nworkflow:\n  model: github-flow\n  trunk: master\nimplementation_roots:\n  - pkg/**\n" + tc.hooks
			writeFile(t, repo, ".mdf/manifest.yaml", manifest)
			res, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
			if err != nil {
				t.Fatalf("%s: plan failed: %v", tc.name, err)
			}
			joined := strings.Join(res.UnmappedItems, "\n")
			for _, want := range tc.wantSub {
				if !strings.Contains(joined, want) {
					t.Errorf("%s: unmapped_items missing %q:\n%s", tc.name, want, joined)
				}
			}
		}

		// Mixed slot apply: valid post_start is persisted, invalid pre_finish is NOT written.
		writeFile(t, repo, ".mdf/manifest.yaml", `schema_version: 3
workflow:
  model: github-flow
  trunk: master
implementation_roots:
  - pkg/**
hooks:
  post-start:
    type: rule
    path: ".mdf/hooks/a.md"
  pre-finish:
    type: command
    command: "echo skip"
`)
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "mixed hooks")
		mixedRes, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
		if err != nil {
			t.Fatalf("mixed apply failed: %v", err)
		}
		if !mixedRes.CheckFullReady {
			t.Fatalf("expected mixed apply check_full_ready=true, got %+v", mixedRes.CheckFindings)
		}
		mixedCfg, err := config.LoadRepoConfig(repo)
		if err != nil {
			t.Fatalf("LoadRepoConfig mixed failed: %v", err)
		}
		if mixedCfg.Hooks.PostStart != ".mdf/hooks/a.md" || mixedCfg.Hooks.PreFinish != "" {
			t.Fatalf("unexpected mixed migrated hooks: %+v", mixedCfg.Hooks)
		}

		// Path traversal returns ERR_CONFIG_INVALID with zero repo side effects (#103).
		writeFile(t, repo, ".mdf/manifest.yaml", `schema_version: 3
workflow:
  model: github-flow
  trunk: master
implementation_roots:
  - pkg/**
hooks:
  post-start:
    type: rule
    path: "../escape.md"
`)
		snap := testutil.SnapshotDir(t, repo)
		_, err = Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
		testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
		testutil.AssertRepoUnchanged(t, repo, snap)

		// Recovery in the same fixture with valid rule succeeds.
		writeFile(t, repo, ".mdf/manifest.yaml", `schema_version: 3
workflow:
  model: github-flow
  trunk: master
implementation_roots:
  - pkg/**
hooks:
  post-start:
    type: rule
    path: ".mdf/hooks/a.md"
`)
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "recover valid hook")
		applyRes, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
		if err != nil {
			t.Fatalf("recovery apply failed: %v", err)
		}
		if !applyRes.CheckFullReady {
			t.Fatalf("expected recovery check_full_ready=true, got %+v", applyRes.CheckFindings)
		}
		cfg, err := config.LoadRepoConfig(repo)
		if err != nil {
			t.Fatalf("LoadRepoConfig failed: %v", err)
		}
		if cfg.Hooks.PostStart != ".mdf/hooks/a.md" {
			t.Fatalf("expected recovered hooks.post_start=.mdf/hooks/a.md, got %+v", cfg.Hooks)
		}
	})
}
