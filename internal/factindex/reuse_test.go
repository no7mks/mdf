package factindex_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestFSBlobReaderNestedSymlinkContainmentAndRecovery(t *testing.T) {
	base := t.TempDir()
	repo := testutil.InitTempGitRepo(t)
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
	notdirPath := filepath.Join(repo, "notdir")
	if err := os.WriteFile(notdirPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	tree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"real/sub/ok.md":        {Mode: "100644", OID: "1"},
		"link/sub/ok.md":        {Mode: "100644", OID: "1"},
		"link/escape/secret.md": {Mode: "100644", OID: "2"},
		"notdir/child/bad.md":   {Mode: "100644", OID: "3"},
	})
	buildOne := func(p string) error {
		_, err := factindex.BuildSubset(config.DefaultRepoConfig(), tree, factindex.FSBlobReader(repo, tree), map[string]struct{}{p: {}})
		return err
	}

	reader := factindex.FSBlobReader(repo, tree)
	if data, err := reader("real/sub/ok.md"); err != nil || string(data) != "# ok\n" {
		t.Fatalf("real/sub/ok.md = %q, %v", data, err)
	}
	if data, err := reader("link/sub/ok.md"); err != nil || string(data) != "# ok\n" {
		t.Fatalf("intra-repo symlink link/sub/ok.md = %q, %v", data, err)
	}

	// #103 negative 1: symlink escape on existing secret.md -> ERR_INTERNAL + zero repo writes.
	snapEsc := testutil.SnapshotDir(t, repo)
	escErr := buildOne("link/escape/secret.md")
	testutil.AssertRepoUnchanged(t, repo, snapEsc)
	testutil.AssertErrCode(t, escErr, errcode.ErrInternal)
	if !strings.Contains(escErr.Error(), "escapes repository root via symlink") {
		t.Fatalf("expected symlink escape reason for link/escape/secret.md, got %v", escErr)
	}

	// #103 negative 2: regular file parent component -> ERR_INTERNAL + syscall.ENOTDIR + zero repo writes.
	snapND := testutil.SnapshotDir(t, repo)
	ndErr := buildOne("notdir/child/bad.md")
	testutil.AssertRepoUnchanged(t, repo, snapND)
	testutil.AssertErrCode(t, ndErr, errcode.ErrInternal)
	if !errors.Is(ndErr, syscall.ENOTDIR) {
		t.Fatalf("expected syscall.ENOTDIR for notdir/child/bad.md, got %v", ndErr)
	}

	// #103 paired recovery 1: replace escaping symlink with a real directory and re-read same path.
	if err := os.Remove(filepath.Join(repo, "link", "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "link", "escape"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "link", "escape", "secret.md"), []byte("safe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := buildOne("link/escape/secret.md"); err != nil {
		t.Fatalf("recovered BuildSubset(link/escape/secret.md) failed: %v", err)
	}
	fresh := factindex.FSBlobReader(repo, tree)
	if data, err := fresh("link/escape/secret.md"); err != nil || string(data) != "safe\n" {
		t.Fatalf("recovered read = %q, %v", data, err)
	}

	// #103 paired recovery 2: replace regular file notdir with directory and re-read same path.
	if err := os.Remove(notdirPath); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, "notdir/child/bad.md")), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "notdir/child/bad.md"), []byte("# OK\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := buildOne("notdir/child/bad.md"); err != nil {
		t.Fatalf("recovered BuildSubset(notdir/child/bad.md) failed: %v", err)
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
