package check_test

import (
	"os"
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
	cfg := config.DefaultRepoConfig()
	cfg.Present = true
	cfg.FactRoots = []string{"docs/system"}
	cfg.SourceRoots = []string{"pkg"}
	cfg.Modules = map[string]config.ModuleConfig{
		"a": {Path: "pkg/a", Docs: []string{"docs/system/a.md"}},
		"b": {Path: "pkg/b", Docs: []string{"docs/system/b.md"}},
	}

	baseFiles := map[string]string{
		"pkg/a/a.go":       "package a\n",
		"pkg/b/b.go":       "package b\n",
		"docs/system/a.md": "# A\n",
		"docs/system/b.md": "# B\n\nHistorical [dead](./gone.md).\n",
	}
	targetFiles := map[string]string{
		"pkg/a/a.go":              "package a\n",
		"pkg/b/b.go":              "package b\n",
		"docs/system/a.md":        "# A\n",
		"docs/system/b.md":        "# B\n\nHistorical [dead](./gone.md).\n",
		"changes/unreleased/x.md": "- ok\n\nBroken [link](./nope.md).\n",
	}

	toTree := func(m map[string]string) gitprobe.TreeView {
		entries := make(map[string]gitprobe.TreeEntry, len(m))
		for p, c := range m {
			entries[p] = gitprobe.TreeEntry{Mode: "100644", OID: c}
		}
		return gitprobe.NewTreeView(entries)
	}
	readTarget := func(p string) ([]byte, error) {
		c, ok := targetFiles[p]
		if !ok {
			return nil, os.ErrNotExist
		}
		return []byte(c), nil
	}
	baseTree := toTree(baseFiles)
	targetTree := toTree(targetFiles)

	// Pre-populate full TargetIndex containing historical dead_link on docs/system/b.md.
	preIdx, err := factindex.Build(cfg, targetTree, readTarget)
	if err != nil {
		t.Fatal(err)
	}
	if len(preIdx.DeadLinks) == 0 {
		t.Fatalf("expected preIdx to carry historical dead links")
	}

	var outIdx *factindex.Index
	rep, err := check.Run(check.Input{
		Mode:         check.ModeBranch,
		Config:       cfg,
		BaseConfig:   &cfg,
		BaseTree:     baseTree,
		TargetTree:   targetTree,
		TargetIndex:  preIdx,
		OutTreeIndex: &outIdx,
		CheckScope: scope.CheckScope{
			EmptyScope:   false,
			ChangedPaths: []string{"changes/unreleased/x.md"},
		},
		ReadBlob: readTarget,
	})
	testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
	if outIdx == nil {
		t.Fatalf("expected OutTreeIndex to be returned on ModeBranch")
	}
	sawChangesDeadLink := false
	for _, f := range rep.Findings {
		if f.Path == "docs/system/b.md" {
			t.Fatalf("historical dead link from preIdx leaked into ModeBranch: %+v", f)
		}
		if f.Path == "changes/unreleased/x.md" && f.Rule == check.RuleDeadLink {
			sawChangesDeadLink = true
		}
	}
	if !sawChangesDeadLink {
		t.Fatalf("expected dead_link finding on changes/unreleased/x.md, got %+v", rep.Findings)
	}
}
