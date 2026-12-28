package worktree_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/no7mks/mdf/internal/testutil"
	"github.com/no7mks/mdf/internal/worktree"
)

func TestPrepareImplement171EffectiveCommandsAndRepoOverride(t *testing.T) {
	isolateUserCfgWT(t)
	repo := testutil.InitTempGitRepo(t)
	runGitWT(t, repo, "branch", "-M", "master")
	write := func(rel, content string) {
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("mod-a/a.go", "package moda\n")
	write("mod-b/b.go", "package modb\n")
	write(".mdf/config.yaml", `trunk: master
merge_mode: local
verification:
  test_cmd: "echo repo-test"
modules:
  mod-a:
    path: mod-a
    lint_cmd: "echo lint-a"
    build_cmd: "echo build-a"
    coverage_cmd: "echo cov-a"
    test_cmd: "echo shadowed-a"
    external_state: true
  mod-b:
    path: mod-b
    test_cmd: "echo shadowed-b"
`)
	runGitWT(t, repo, "add", ".")
	runGitWT(t, repo, "commit", "-m", "init")
	runGitWT(t, repo, "checkout", "-b", "feat/hints-171")
	write("mod-a/a.go", "package moda\n// edit\n")

	res, _, err := worktree.PrepareImplement(worktree.ImplementOptions{WorkDir: repo})
	if err != nil {
		t.Fatalf("PrepareImplement failed: %v", err)
	}
	if res.Verification == nil || res.Verification.TestCmd != "echo repo-test" {
		t.Fatalf("expected Verification.TestCmd='echo repo-test', got %+v", res.Verification)
	}
	if len(res.ImpactedModules) != 1 {
		t.Fatalf("expected 1 impacted module, got %+v", res.ImpactedModules)
	}
	m := res.ImpactedModules[0]
	if m.Name != "mod-a" || m.LintCmd != "echo lint-a" || m.BuildCmd != "echo build-a" || m.CoverageCmd != "echo cov-a" || m.TestCmd != "" || !m.ExternalState {
		t.Fatalf("unexpected module target: %+v", m)
	}
}
