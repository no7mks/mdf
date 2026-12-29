package factindex_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/gitprobe"
)

func TestFSBlobReaderNestedSymlinkContainmentAndRecovery(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(repo, "real", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "real", "sub", "ok.md"), []byte("# ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.md"), []byte("secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repo, "real"), filepath.Join(repo, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "link", "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "notdir"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	tree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"real/sub/ok.md":      {Mode: "100644", OID: "1"},
		"link/sub/ok.md":      {Mode: "100644", OID: "1"},
		"link/escape/sec.md":  {Mode: "100644", OID: "2"},
		"notdir/child/bad.md": {Mode: "100644", OID: "3"},
	})
	reader := factindex.FSBlobReader(repo, tree)

	if data, err := reader("real/sub/ok.md"); err != nil || string(data) != "# ok\n" {
		t.Fatalf("real/sub/ok.md = %q, %v", data, err)
	}
	if data, err := reader("link/sub/ok.md"); err != nil || string(data) != "# ok\n" {
		t.Fatalf("intra-repo symlink link/sub/ok.md = %q, %v", data, err)
	}
	if _, err := reader("link/escape/sec.md"); err == nil {
		t.Fatalf("expected symlink escape error for link/escape/sec.md")
	}
	if _, err := reader("notdir/child/bad.md"); err == nil {
		t.Fatalf("expected error when parent component is a regular file")
	}

	// Replace escaping symlink with a real directory and confirm a fresh reader succeeds (zero global cache).
	if err := os.Remove(filepath.Join(repo, "link", "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "link", "escape"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "link", "escape", "sec.md"), []byte("safe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fresh := factindex.FSBlobReader(repo, tree)
	if data, err := fresh("link/escape/sec.md"); err != nil || string(data) != "safe\n" {
		t.Fatalf("recovered read = %q, %v", data, err)
	}
}

func TestShallowCloneTreeOnlyIsolatesEdgesAndDiagnostics(t *testing.T) {
	cfg := config.DefaultRepoConfig()
	cfg.Present = true
	cfg.FactRoots = []string{"docs/system"}
	cfg.SourceRoots = []string{"pkg"}
	cfg.Modules = map[string]config.ModuleConfig{
		"a": {Path: "pkg/a", Docs: []string{"docs/system/a.md"}},
	}
	tree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"pkg/a/a.go":       {Mode: "100644", OID: "1"},
		"docs/system/a.md": {Mode: "100644", OID: "2"},
	})
	blobs := map[string]string{
		"docs/system/a.md": "# A\n\nSee [broken](./missing.md).\n",
	}
	src, err := factindex.Build(cfg, tree, func(p string) ([]byte, error) {
		b, ok := blobs[p]
		if !ok {
			return nil, os.ErrNotExist
		}
		return []byte(b), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(src.DeadLinks) == 0 {
		t.Fatalf("expected source index to contain dead link diagnostic")
	}

	clone := src.ShallowCloneTreeOnly(true)
	if len(clone.DeadLinks) != 0 || len(clone.EmptyTracks) != 0 || len(clone.OrphanFactDocs) != 0 {
		t.Fatalf("clone leaked diagnostics: dl=%v et=%v orph=%v", clone.DeadLinks, clone.EmptyTracks, clone.OrphanFactDocs)
	}
	if len(clone.DocExactSources) != 0 || len(clone.SourceExactDocs) != 0 || len(clone.InboundDocs) != 0 || len(clone.OutboundFactDocs) != 0 {
		t.Fatalf("clone leaked Pass-3 edge maps")
	}
	if _, ok := clone.ParsedDocs["docs/system/a.md"]; !ok {
		t.Fatalf("expected ParsedDocs entry copied when copyParsedDocs=true")
	}
	clone.ParsedDocs["extra.md"] = factindex.ParsedMarkdown{}
	if _, ok := src.ParsedDocs["extra.md"]; ok {
		t.Fatalf("mutating clone.ParsedDocs mutated source index")
	}
	cloneEmpty := src.ShallowCloneTreeOnly(false)
	if len(cloneEmpty.ParsedDocs) != 0 {
		t.Fatalf("expected empty ParsedDocs when copyParsedDocs=false")
	}
}
