package scope_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

func TestManagedThinEntryIsolationBoundaryAndS2Consistency(t *testing.T) {
	for _, p := range []string{
		".agents/skills/mdf/SKILL.md",
		".agents/skills/mdf/agents/openai.yaml",
		".agents/skills/mdf/boot.sh",
		".agents/skills/mdf/boot.ps1",
	} {
		if !scope.IsManagedThinEntryPath(p) {
			t.Errorf("IsManagedThinEntryPath(%q) = false, want true", p)
		}
		if !scope.IsHardIsolated(p, false) {
			t.Errorf("IsHardIsolated(%q, false) = false, want true", p)
		}
	}

	for _, p := range []string{
		".agents/skills/mdf/mdf_entry.py",
		".agents/skills/mdf/rogue.sh",
		".agents/skills/mdf/extra/file.txt",
		"skills/mdf/SKILL.md",
		"skills/mdf/boot.sh",
	} {
		if scope.IsManagedThinEntryPath(p) {
			t.Errorf("IsManagedThinEntryPath(%q) = true, want false", p)
		}
		if scope.IsHardIsolated(p, false) {
			t.Errorf("IsHardIsolated(%q, false) = true, want false", p)
		}
	}

	// ManagedPrefixes must include .agents/skills/mdf for folded untracked dir expansion.
	prefixes := scope.ManagedPrefixes(config.DefaultRepoConfig())
	found := false
	for _, p := range prefixes {
		if p == ".agents/skills/mdf" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("ManagedPrefixes missing .agents/skills/mdf: %v", prefixes)
	}

	// Unpinned repo modifying legacy .agents/skills/mdf/mdf_entry.py MUST NOT be isolated (N-4B-2).
	cfg := sampleConfig()
	baseTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		".mdf/config.yaml":                {Mode: "100644", OID: "cfg1"},
		".agents/skills/mdf/mdf_entry.py": {Mode: "100644", OID: "py1"},
	})
	wRogue := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		".mdf/config.yaml":                {Mode: "100644", OID: "cfg1"},
		".agents/skills/mdf/mdf_entry.py": {Mode: "100644", OID: "py2"},
	})
	proj := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo/unpinned",
		Config:   cfg,
		Probe: gitprobe.ProbeResult{
			Branch: "feat/legacy-script",
			B:      baseTree,
			H:      wRogue,
			W:      wRogue,
		},
	})
	if proj.Worktree.CodeReview.EmptyScope {
		t.Fatal("modifying .agents/skills/mdf/mdf_entry.py must enter CodeReview scope")
	}
	if len(proj.Worktree.CodeReview.Changed) != 1 || proj.Worktree.CodeReview.Changed[0].Path != ".agents/skills/mdf/mdf_entry.py" {
		t.Fatalf("unexpected CodeReview.Changed: %+v", proj.Worktree.CodeReview.Changed)
	}
	if !proj.Worktree.Verify.ConservativeAll || !reflect.DeepEqual(proj.Worktree.Verify.UnownedPaths, []string{".agents/skills/mdf/mdf_entry.py"}) {
		t.Fatalf("modifying .agents/skills/mdf/mdf_entry.py must trigger conservative Verify, got %+v", proj.Worktree.Verify)
	}

	// Pure upgrade touching only pin-only .mdf/config.yaml + 4 managed thin entry files -> EmptyScope for CR, Verify, Fact; non-empty for Check.
	sha1 := strings.Repeat("a", 64)
	sha2 := strings.Repeat("b", 64)
	baseCfgYAML := []byte("trunk: v4\nmerge_mode: pr\nmdf_version: \"v4.0.0\"\nmdf_checksums_sha256: \"" + sha1 + "\"\n")
	curCfg := config.RepoConfig{
		Present:            true,
		Trunk:              "v4",
		MergeMode:          "pr",
		FactRoots:          append([]string(nil), config.DefaultFactRoots...),
		MDFVersion:         "v4.1.0",
		MDFChecksumsSHA256: sha2,
		Modules:            map[string]config.ModuleConfig{},
	}
	bPinned := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		".mdf/config.yaml":                      {Mode: "100644", OID: "c1"},
		".agents/skills/mdf/SKILL.md":           {Mode: "100644", OID: "s1"},
		".agents/skills/mdf/agents/openai.yaml": {Mode: "100644", OID: "o1"},
		".agents/skills/mdf/boot.sh":            {Mode: "100755", OID: "b1"},
		".agents/skills/mdf/boot.ps1":           {Mode: "100644", OID: "p1"},
	})
	wUpgraded := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		".mdf/config.yaml":                      {Mode: "100644", OID: "c2"},
		".agents/skills/mdf/SKILL.md":           {Mode: "100644", OID: "s2"},
		".agents/skills/mdf/agents/openai.yaml": {Mode: "100644", OID: "o2"},
		".agents/skills/mdf/boot.sh":            {Mode: "100755", OID: "b2"},
		".agents/skills/mdf/boot.ps1":           {Mode: "100644", OID: "p2"},
	})
	projUp := scope.Project(scope.ProjectInput{
		RepoRoot:         "/repo/pinned",
		Config:           curCfg,
		BaseConfigBytes:  baseCfgYAML,
		BaseConfigExists: true,
		Probe: gitprobe.ProbeResult{
			Branch: "chore/upgrade-mdf",
			B:      bPinned,
			H:      wUpgraded,
			W:      wUpgraded,
		},
	})
	if !projUp.PinOnlyConfigChange {
		t.Fatal("expected PinOnlyConfigChange = true")
	}
	if !projUp.Worktree.CodeReview.EmptyScope || !projUp.Worktree.Verify.EmptyScope || !projUp.Worktree.Fact.EmptyScope {
		t.Fatalf("pure upgrade must have empty CR/Verify/Fact scopes: cr=%+v verify=%+v fact=%+v", projUp.Worktree.CodeReview, projUp.Worktree.Verify, projUp.Worktree.Fact)
	}
	if projUp.Worktree.Check.EmptyScope {
		t.Fatal("pure upgrade must trigger mechanical Check scope")
	}
}
