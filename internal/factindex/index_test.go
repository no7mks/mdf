package factindex_test

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/gitprobe"
)

func memReader(blobs map[string]string) factindex.BlobReader {
	return func(p string) ([]byte, error) {
		s, ok := blobs[p]
		if !ok {
			return nil, os.ErrNotExist
		}
		return []byte(s), nil
	}
}

func makeTree(paths ...string) gitprobe.TreeView {
	m := make(map[string]gitprobe.TreeEntry, len(paths))
	for i, p := range paths {
		m[p] = gitprobe.TreeEntry{Mode: "100644", OID: fmt.Sprintf("%040x", i+1)}
	}
	return gitprobe.NewTreeView(m)
}

func TestThreeLayerIndexAuthVsAuthzBoundary(t *testing.T) {
	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"internal"},
		FactRoots:   []string{"docs/system"},
		Modules: map[string]config.ModuleConfig{
			"auth":   {Path: "internal/auth"},
			"helper": {Path: "internal/helper", DocsNone: true},
		},
	}

	tree := makeTree(
		"internal/auth/login.go",
		"internal/auth/login_test.go",
		"internal/auth/types_gen.go",
		"internal/authz/policy.go",
		"internal/helper/util.go",
		"docs/system/auth.md",
		"docs/system/authz.md",
		"docs/system/authz/extra.md",
	)
	blobs := map[string]string{
		"docs/system/auth.md":        "---\ntracks:\n  - internal/auth/**\n---\n# Auth\nSee [login](../../internal/auth/login.go).\n",
		"docs/system/authz.md":       "# Authz\nNo code links.\n",
		"docs/system/authz/extra.md": "# Authz Extra\n",
	}

	idx, err := factindex.Build(cfg, tree, memReader(blobs))
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	// 1) Module ownership: internal/auth/login.go -> auth; internal/authz/policy.go -> unowned_source!
	if got := idx.SourceModule["internal/auth/login.go"]; got != "auth" {
		t.Errorf("SourceModule[login.go] = %q, want auth", got)
	}
	if _, ok := idx.SourceModule["internal/authz/policy.go"]; ok {
		t.Errorf("internal/authz/policy.go must NOT belong to auth module")
	}
	if !reflect.DeepEqual(idx.UnownedSources, []string{"internal/authz/policy.go"}) {
		t.Errorf("UnownedSources = %v, want [internal/authz/policy.go]", idx.UnownedSources)
	}
	// Test & generated files must be filtered out of behavioral sources.
	if _, ok := idx.SourceModule["internal/auth/login_test.go"]; ok {
		t.Errorf("test file must not enter SourceModule")
	}
	if _, ok := idx.SourceModule["internal/auth/types_gen.go"]; ok {
		t.Errorf("generated file must not enter SourceModule")
	}

	// 2) Layer 1 exact segment mapping: auth module ONLY maps to docs/system/auth.md (NOT authz.md / authz/extra.md).
	if !reflect.DeepEqual(idx.ModuleFactDocs["auth"], []string{"docs/system/auth.md"}) {
		t.Errorf("ModuleFactDocs[auth] = %v, want [docs/system/auth.md]", idx.ModuleFactDocs["auth"])
	}
	// helper has docs: none -> NOT undocumented.
	if len(idx.UndocumentedModules) != 0 {
		t.Errorf("UndocumentedModules = %v, want empty", idx.UndocumentedModules)
	}

	// 3) Layer 3 segment-safe tracks: internal/auth/** MUST NOT match internal/authz/policy.go!
	if targets := idx.ResolveSourceTargets("internal/auth/login.go"); !reflect.DeepEqual(targets, []string{"docs/system/auth.md"}) {
		t.Errorf("ResolveSourceTargets(login.go) = %v, want [docs/system/auth.md]", targets)
	}
	if targets := idx.ResolveSourceTargets("internal/authz/policy.go"); len(targets) != 0 {
		t.Errorf("ResolveSourceTargets(authz/policy.go) = %v, want empty", targets)
	}

	// 4) docs/system/authz.md and docs/system/authz/extra.md have no module/code links -> orphan_fact_doc.
	wantOrphans := []string{"docs/system/authz.md", "docs/system/authz/extra.md"}
	if !reflect.DeepEqual(idx.OrphanFactDocs, wantOrphans) {
		t.Errorf("OrphanFactDocs = %v, want %v", idx.OrphanFactDocs, wantOrphans)
	}

	// 5) Module auth with ONLY docs/system/authz.md must be undocumented!
	treeOnlyAuthz := makeTree("internal/auth/login.go", "docs/system/authz.md")
	idxUndoc, err := factindex.Build(cfg, treeOnlyAuthz, memReader(map[string]string{
		"docs/system/authz.md": "# Authz\n",
	}))
	if err != nil {
		t.Fatalf("Build undoc failed: %v", err)
	}
	if !reflect.DeepEqual(idxUndoc.UndocumentedModules, []string{"auth"}) {
		t.Errorf("UndocumentedModules = %v, want [auth]", idxUndoc.UndocumentedModules)
	}
}

func TestMarkdownFenceInlineCodeAndDirLinkIsolation(t *testing.T) {
	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"internal"},
		FactRoots:   []string{"docs/system"},
		Modules: map[string]config.ModuleConfig{
			"core": {Path: "internal/core"},
		},
	}

	doc := `---
name: core-doc
description: >-
  Multiline non-tracks metadata should be ignored gracefully.
---
# Core Overview

Here is a valid inline-code wrapped link: [` + "`core.go`" + `](../../internal/core/core.go).
Here is a directory link (must check existence, NOT broadcast to children): [core dir](../../internal/core).
Here is a nested list link (4-space indent must NOT be treated as code block):
    - [sub item](../../internal/core/sub.go)
Here is an anchor link to self: [Overview](#core-overview).
Plain CommonMark brackets: [FINAL] [已落位 · Step 1] [→ gitprobe].
Inline code with fake link & comment start: ` + "`[fake](missing.go) <!--`" + ` and double ticks ` + "`` `inner` [fake2](nope.md) ``" + `.
<!-- HTML comment with fake link [hidden](does/not/exist.go)
and multiline comment -->
` + "```markdown\n[fenced-fake](missing-in-fence.go)\n```\n" +
		"````markdown\n```go\n[nested-fence-fake](missing-nested.go)\n```\n````\n" +
		"~~~\n[tilde-fence-fake](missing-tilde.go)\n~~~\n" +
		"External link: [Go](https://go.dev/doc).\n" +
		"Reference link: [ref target][core-ref].\n\n" +
		"[core-ref]: ../../internal/core/ref.go\n"

	tree := makeTree(
		"internal/core/core.go",
		"internal/core/sub.go",
		"internal/core/ref.go",
		"internal/core/unlinked.go",
		"docs/system/core.md",
		"docs/system/nav.md",
	)
	blobs := map[string]string{
		"docs/system/core.md": doc,
		// nav.md only links to directory internal/core (must NOT broadcast to unlinked.go) and links to core.md (root nav).
		"docs/system/nav.md": "# Nav\nDir: [dir](../../internal/core) and [core](core.md#core-overview).\n",
	}

	idx, err := factindex.Build(cfg, tree, memReader(blobs))
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if len(idx.DeadLinks) != 0 {
		t.Fatalf("expected 0 dead links, got %+v", idx.DeadLinks)
	}
	if len(idx.EmptyTracks) != 0 {
		t.Fatalf("expected 0 empty tracks, got %+v", idx.EmptyTracks)
	}
	// nav.md links to valid managed FactDoc core.md -> root navigation page, NOT orphan!
	if len(idx.OrphanFactDocs) != 0 {
		t.Fatalf("expected 0 orphan fact docs, got %v", idx.OrphanFactDocs)
	}
	// Directory link in nav.md MUST NOT create Layer 2 edge to internal/core/unlinked.go!
	if targets := idx.ResolveSourceTargets("internal/core/unlinked.go"); !reflect.DeepEqual(targets, []string{"docs/system/core.md"}) {
		t.Errorf("unlinked.go must resolve via Layer 1 to [docs/system/core.md] only (not nav.md), got %v", targets)
	}

	// Negative markdown cases: escaped path, absolute path, file://, bad anchor, undefined ref link, unclosed frontmatter.
	badDoc := "# Bad\n" +
		"[escape](../../../etc/passwd)\n" +
		"[abs](/etc/passwd)\n" +
		"[win](C:/windows/win.ini)\n" +
		"[fileuri](file:///etc/passwd)\n" +
		"[badanchor](core.md#no-such-heading)\n" +
		"[undef][missing-ref]\n"
	parsedBad := factindex.ParseMarkdown("docs/system/bad.md", []byte(badDoc))
	if len(parsedBad.Links) != 6 {
		t.Fatalf("expected 6 links in badDoc, got %d: %+v", len(parsedBad.Links), parsedBad.Links)
	}
	// Check exact line numbers (2..7)
	for i, l := range parsedBad.Links {
		if l.Line != i+2 {
			t.Errorf("link %d line = %d, want %d (%+v)", i, l.Line, i+2, l)
		}
	}

	unclosedFM := factindex.ParseMarkdown("docs/system/broken.md", []byte("---\ntracks:\n  - a.go\n# no close"))
	if unclosedFM.FrontmatterErr == "" {
		t.Errorf("expected FrontmatterErr for unclosed frontmatter")
	}
}

func TestExplicitContractPrecedenceAndFSBlobReaderSymlinkGuard(t *testing.T) {
	cfg := config.RepoConfig{
		Present:           true,
		Trunk:             "v4",
		SourceRoots:       []string{"pkg", "gen"},
		FactRoots:         []string{"docs/system"},
		Contracts:         []string{"gen/contract.md", "gen/api.pb.go"},
		ReviewRules:       []string{"vendor/rules.md"},
		DisposableIgnored: []string{"tmp/ignored"},
		Modules: map[string]config.ModuleConfig{
			"api": {Path: "pkg/api", Docs: []string{"docs/context/adr/pinned-spec.md"}},
		},
	}

	tree := makeTree(
		"pkg/api/handler.go",
		"gen/api.pb.go",
		"gen/other_gen.go",
		"gen/contract.md",
		"vendor/rules.md",
		"vendor/ignored.md",
		"docs/context/adr/0001.md",
		"docs/context/adr/pinned-spec.md",
		"docs/system/build.md",
		"tmp/ignored/doc.md",
		"README.md",
		"AGENTS.md",
	)
	blobs := map[string]string{
		"gen/contract.md":                 "# Contract\nLinks [pb](api.pb.go) and [broken](missing.go).\n",
		"vendor/rules.md":                 "# Rules\n[ok](../pkg/api/handler.go)\n",
		"vendor/ignored.md":               "# Ignored\n[broken](missing.go)\n",
		"docs/context/adr/0001.md":        "# ADR\n[historical-broken](missing.go)\n",
		"docs/context/adr/pinned-spec.md": "# Spec\n[api](../../../pkg/api/handler.go)\n",
		"docs/system/build.md":            "# Build Guide\n[api](../../pkg/api/handler.go)\n",
		"tmp/ignored/doc.md":              "# Ignored\n[broken](missing.go)\n",
		"README.md":                       "# Readme\n[agents](AGENTS.md)\n",
		"AGENTS.md":                       "# Agents\n",
	}

	idx, err := factindex.Build(cfg, tree, memReader(blobs))
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	// Explicit contract gen/api.pb.go MUST be retained in Contracts even though it is under gen/ and *.pb.go!
	if _, ok := idx.Contracts["gen/api.pb.go"]; !ok {
		t.Errorf("explicit contract gen/api.pb.go must be retained in Index.Contracts")
	}
	if _, ok := idx.Contracts["gen/contract.md"]; !ok {
		t.Errorf("explicit contract gen/contract.md must be retained in Index.Contracts")
	}
	// Non-contract gen/other_gen.go must NOT become unowned_source.
	if len(idx.UnownedSources) != 0 {
		t.Errorf("UnownedSources = %v, want empty", idx.UnownedSources)
	}
	// Explicit module.Docs under ADR is in FactDocs, while ordinary ADR 0001.md is excluded!
	if _, ok := idx.FactDocs["docs/context/adr/pinned-spec.md"]; !ok {
		t.Errorf("explicit module.Docs under ADR must be in FactDocs")
	}
	if _, ok := idx.FactDocs["docs/context/adr/0001.md"]; ok {
		t.Errorf("normal ADR must not be in FactDocs")
	}
	if _, ok := idx.OrdinaryCheckDocs["docs/context/adr/0001.md"]; ok {
		t.Errorf("normal ADR must not be in OrdinaryCheckDocs")
	}
	// docs/system/build.md must NOT be excluded by directory segment "build"!
	if _, ok := idx.FactDocs["docs/system/build.md"]; !ok {
		t.Errorf("docs/system/build.md must NOT be excluded by 'build' directory segment rule")
	}
	// README.md and AGENTS.md are OrdinaryCheckDocs, NEVER FactDocs and NEVER OrphanFactDocs!
	if _, ok := idx.OrdinaryCheckDocs["README.md"]; !ok {
		t.Errorf("README.md must be in OrdinaryCheckDocs")
	}
	if _, ok := idx.OrdinaryCheckDocs["AGENTS.md"]; !ok {
		t.Errorf("AGENTS.md must be in OrdinaryCheckDocs")
	}
	for _, orph := range idx.OrphanFactDocs {
		if orph == "README.md" || orph == "AGENTS.md" {
			t.Errorf("ordinary markdown %q must never be reported as orphan_fact_doc", orph)
		}
	}
	// Only gen/contract.md's broken link should appear (ADR, vendor/ignored.md, tmp/ignored/doc.md excluded).
	if len(idx.DeadLinks) != 1 || idx.DeadLinks[0].DocPath != "gen/contract.md" {
		t.Errorf("DeadLinks = %+v, want single dead link in gen/contract.md", idx.DeadLinks)
	}

	// FSBlobReader symlink & prefix boundary security test (including P2-2 repo vs repo2 check).
	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	repo2 := filepath.Join(parent, "repo2")
	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repo2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "docs", "ok.md"), []byte("# OK\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo2, "secret.md"), []byte("SECRET\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repo2, "secret.md"), filepath.Join(repo, "docs", "leaf-escape.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repo2, filepath.Join(repo, "docs", "dir-escape")); err != nil {
		t.Fatal(err)
	}

	fsTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"docs/ok.md":                {Mode: "100644", OID: "1"},
		"docs/leaf-escape.md":       {Mode: "100644", OID: "2"},
		"docs/dir-escape/secret.md": {Mode: "100644", OID: "3"},
		"docs/gitlink":              {Mode: "160000", OID: "4"},
	})
	reader := factindex.FSBlobReader(repo, fsTree)
	data, err := reader("docs/ok.md")
	if err != nil || string(data) != "# OK\n" {
		t.Fatalf("read valid file failed: data=%q err=%v", data, err)
	}
	if _, err := reader("docs/leaf-escape.md"); err == nil {
		t.Errorf("expected error for leaf symlink escaping repo")
	}
	if _, err := reader("docs/dir-escape/secret.md"); err == nil {
		t.Errorf("expected error for ancestor symlink escaping into sibling prefix repo2")
	}
	if _, err := reader("docs/gitlink"); err == nil {
		t.Errorf("expected error for non-regular mode 160000")
	}
	if _, err := reader("../repo2/secret.md"); err == nil {
		t.Errorf("expected error for traversal path")
	}
	// Missing repoRoot must fail on read rather than silently swallowing EvalSymlinks error.
	badReader := factindex.FSBlobReader(filepath.Join(parent, "does-not-exist"), fsTree)
	if _, err := badReader("docs/ok.md"); err == nil {
		t.Errorf("expected error when FSBlobReader initialized on non-existent repoRoot")
	}
}

func TestLayer1FallbackAndOverviewPrioritization(t *testing.T) {
	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Contracts:   []string{"pkg/pay/contract.go"},
		Modules: map[string]config.ModuleConfig{
			"pay": {Path: "pkg/pay"},
		},
	}

	tree := makeTree(
		"pkg/pay/contract.go",
		"pkg/pay/exact.go",
		"pkg/pay/private.go",
		"docs/system/pay/overview.md",
		"docs/system/pay/contract-doc.md",
		"docs/system/pay/leaf-linked.md",
		"docs/system/pay/leaf-orphan.md",
	)
	blobs := map[string]string{
		"docs/system/pay/overview.md":     "# Pay Overview\nSee [contract](contract-doc.md) and [leaf](leaf-linked.md).\n",
		"docs/system/pay/contract-doc.md": "# Contract\nTracks [contract](../../../pkg/pay/contract.go).\n",
		"docs/system/pay/leaf-linked.md":  "# Leaf\nTracks [exact](../../../pkg/pay/exact.go).\n",
		"docs/system/pay/leaf-orphan.md":  "# Stray Leaf\nNo inbound links and no code links.\n",
	}

	idx, err := factindex.Build(cfg, tree, memReader(blobs))
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	// Exact Layer 2 hit takes precedence over Layer 1 fallback.
	if got := idx.ResolveSourceTargets("pkg/pay/exact.go"); !reflect.DeepEqual(got, []string{"docs/system/pay/leaf-linked.md"}) {
		t.Errorf("exact.go targets = %v, want [docs/system/pay/leaf-linked.md]", got)
	}
	// Private unlinked file falls back to Layer 1 overview + contract-linked docs (reducing noise vs leaf pages).
	wantFallback := []string{"docs/system/pay/contract-doc.md", "docs/system/pay/overview.md"}
	if got := idx.ResolveSourceTargets("pkg/pay/private.go"); !reflect.DeepEqual(got, wantFallback) {
		t.Errorf("private.go Layer 1 fallback = %v, want %v", got, wantFallback)
	}
	// Multi-page module with overview: leaf-orphan has inbound==0 and no L2/L3 links -> orphan_fact_doc!
	if !reflect.DeepEqual(idx.OrphanFactDocs, []string{"docs/system/pay/leaf-orphan.md"}) {
		t.Errorf("OrphanFactDocs = %v, want [docs/system/pay/leaf-orphan.md]", idx.OrphanFactDocs)
	}
}

func TestBuildScaleDeterminismAndCompleteness(t *testing.T) {
	// Regular test (runs under default go test, -race, and gobco coverage — NO wall-clock assertion!).
	cfg, tree, blobs := buildInMemoryScaleFixture(60, 20, 360)

	first, err := factindex.Build(cfg, tree, memReader(blobs))
	if err != nil {
		t.Fatalf("first Build failed: %v", err)
	}
	if len(first.SourceModule) != 1200 {
		t.Fatalf("SourceModule count = %d, want 1200", len(first.SourceModule))
	}
	if len(first.FactDocs) != 360 {
		t.Fatalf("FactDocs count = %d, want 360", len(first.FactDocs))
	}
	if len(first.DeadLinks) != 0 || len(first.EmptyTracks) != 0 || len(first.OrphanFactDocs) != 0 || len(first.UndocumentedModules) != 0 || len(first.UnownedSources) != 0 {
		t.Fatalf("expected clean scale index, got dead=%d tracks=%d orphan=%d undoc=%d unowned=%d",
			len(first.DeadLinks), len(first.EmptyTracks), len(first.OrphanFactDocs), len(first.UndocumentedModules), len(first.UnownedSources))
	}

	// Verify concurrent runs produce 100% deterministic identical outputs.
	for run := 0; run < 3; run++ {
		again, err := factindex.Build(cfg, tree, memReader(blobs))
		if err != nil {
			t.Fatalf("run %d Build failed: %v", run, err)
		}
		for mod := 0; mod < 60; mod++ {
			name := fmt.Sprintf("m%03d", mod)
			if !reflect.DeepEqual(first.ModuleFactDocs[name], again.ModuleFactDocs[name]) {
				t.Fatalf("non-deterministic ModuleFactDocs[%s]", name)
			}
			src := fmt.Sprintf("pkg/m%03d/f000.go", mod)
			if !reflect.DeepEqual(first.ResolveSourceTargets(src), again.ResolveSourceTargets(src)) {
				t.Fatalf("non-deterministic ResolveSourceTargets(%s)", src)
			}
		}
	}
}

func TestMarkdownAndGlobEdgeCases(t *testing.T) {
	// CRLF, flow tracks with quotes/comments, invalid tracks scalar/item, angle-bracket dest,
	// query string, title, escaped brackets, collapsed ref link, unused broken ref def, duplicate headings.
	doc := "---\r\ntracks: [\"pkg/a/*.go\", 'pkg/a/x.go'] # inline comment\r\n---\r\n" +
		"# Dup Heading ###\r\n" +
		"## Dup Heading\r\n" +
		"## [Link Heading](https://example.com) `code`\r\n" +
		"Escaped \\[not a link](missing.go) and [nested ![img](pkg/a/i.png)](pkg/a/x.go?v=1 \"title\").\r\n" +
		"Angle: [ang](<pkg/a/x.go>) and parens [p](pkg/a/f(1).go) and empty [e]() and backslash [bs](pkg\\a.go).\r\n" +
		"Encoded invalid: [enc-abs](%2Fetc%2Fpasswd) and [enc-bs](pkg%5Ca.go).\r\n" +
		"Collapsed ref: [ref1][] and [dup](#dup-heading-1) and [missing-local](#nope) and [dir-anchor](pkg/a#sec).\r\n\r\n" +
		"[ref1]: pkg/a/x.go\r\n" +
		"[unused-broken]: pkg/a/missing.go\r\n"

	parsed := factindex.ParseMarkdown("README.md", []byte(doc))
	if !parsed.HasTracks || len(parsed.Tracks) != 2 {
		t.Fatalf("expected 2 flow tracks, got HasTracks=%v Tracks=%v err=%q", parsed.HasTracks, parsed.Tracks, parsed.FrontmatterErr)
	}
	if _, ok := parsed.Anchors["dup-heading-1"]; !ok {
		t.Errorf("expected duplicate heading anchor dup-heading-1, got %v", parsed.Anchors)
	}
	if _, ok := parsed.Anchors["link-heading-code"]; !ok {
		t.Errorf("expected link-heading-code anchor, got %v", parsed.Anchors)
	}

	// Bad frontmatter tracks shapes
	for _, fm := range []string{
		"---\ntracks: not-a-list\n---\n",
		"---\ntracks:\n  not-a-dash\n---\n",
		"---\ntracks:\n  - \n---\n",
	} {
		pm := factindex.ParseMarkdown("a.md", []byte(fm))
		if pm.FrontmatterErr == "" {
			t.Errorf("expected FrontmatterErr for %q", fm)
		}
	}

	// Glob matching & validation edge cases
	validGlobs := []struct {
		pat, path string
		want      bool
	}{
		{"pkg/auth/**", "pkg/auth/a/b.go", true},
		{"pkg/auth/**", "pkg/authz/a.go", false},
		{"pkg/**/login.go", "pkg/a/b/login.go", true},
		{"pkg/**/login.go", "pkg/login.go", true},
		{"pkg/*/*.go", "pkg/a/b.go", true},
		{"pkg/*/*.go", "pkg/a/b/c.go", false},
		{"pkg/a/x.go", "pkg/a/x.go", true},
	}
	for _, tc := range validGlobs {
		got, err := factindex.MatchSegmentGlob(tc.pat, tc.path)
		if err != nil || got != tc.want {
			t.Errorf("MatchSegmentGlob(%q, %q) = (%v, %v), want (%v, nil)", tc.pat, tc.path, got, err, tc.want)
		}
	}
	for _, badPat := range []string{"", " pkg/a", "pkg\\a", "/etc/passwd", "C:/win", "../escape", ".", "pkg/a**b/x.go", "pkg/[bad/x.go"} {
		if _, err := factindex.MatchSegmentGlob(badPat, "pkg/a/x.go"); err == nil {
			t.Errorf("expected error for invalid tracks glob %q", badPat)
		}
	}

	// IsTestFile & IsGeneratedFile & IsExcludedDirSegment coverage
	for _, p := range []string{"pkg/tests/a.go", "pkg/__tests__/a.ts", "pkg/a.spec.tsx", "pkg/test_auth.py"} {
		if !factindex.IsTestFile(p) {
			t.Errorf("expected IsTestFile(%q) == true", p)
		}
	}
	if factindex.IsTestFile("internal/testutil/testutil.go") {
		t.Errorf("internal/testutil must NOT be treated as test file")
	}
	for _, p := range []string{"pkg/a.pb.go", "pkg/mock_store.go", "pkg/zz_generated.go", "pkg/dist/a.go"} {
		if !factindex.IsGeneratedFile(p) {
			t.Errorf("expected IsGeneratedFile(%q) == true", p)
		}
	}

	// Verify Build error on nil BlobReader & ReadBlob error, plus anchor on directory & missing local anchor & zero-match tracks.
	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Modules:     map[string]config.ModuleConfig{"a": {Path: "pkg/a"}},
	}
	tree := makeTree("pkg/a/x.go", "pkg/a/i.png", "pkg/a/f(1).go", "README.md", "docs/system/a.md")
	if _, err := factindex.Build(cfg, tree, nil); err == nil {
		t.Errorf("expected error on nil BlobReader")
	}
	if _, err := factindex.Build(cfg, tree, memReader(map[string]string{})); err == nil {
		t.Errorf("expected error when ReadBlob fails")
	}
	idx, err := factindex.Build(cfg, tree, memReader(map[string]string{
		"README.md":        doc,
		"docs/system/a.md": "---\ntracks:\n  - pkg/a/x.go\n  - pkg/nope/**\n  - ../bad\n---\n# A\n",
	}))
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if len(idx.DeadLinks) < 6 {
		t.Errorf("expected >= 6 dead links from README.md edge cases, got %+v", idx.DeadLinks)
	}
	if len(idx.EmptyTracks) < 2 {
		t.Errorf("expected >= 2 empty/invalid tracks, got %+v", idx.EmptyTracks)
	}
}

func TestMarkdownStrayBacktickDoesNotCrossBlankLine(t *testing.T) {
	// B2: Stray backticks must NOT span across blank lines (CommonMark §6.1 block boundary)
	// and silently swallow real broken links, while intra-paragraph multi-line inline code
	// spans still mask fake links.
	doc := "# Title\n\n" +
		"Prose with a stray backtick `oops in paragraph 1.\n\n" +
		"Paragraph 2 has a real broken link [dead](does-not-exist.md).\n\n" +
		"Paragraph 3 has another stray backtick `end.\n\n" +
		"Paragraph 4 opens stray `ws1.\n   \t \n" +
		"Paragraph 5 after whitespace blank line has [dead2](missing-ws.md).\n   \t \n" +
		"Paragraph 6 closes `ws2.\n\n" +
		"Paragraph 7 has stray double backtick ``oops.\n\n" +
		"Paragraph 8 has [dead3](missing-double.md) and another ``end.\n\n" +
		"Paragraph 9 has a valid multi-line inline code `line1\n[not-a-link](ignored.md) line2` in one paragraph.\n"

	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Modules:     map[string]config.ModuleConfig{"a": {Path: "pkg/a"}},
	}
	tree := makeTree("pkg/a/a.go", "docs/system/a.md")
	idx, err := factindex.Build(cfg, tree, memReader(map[string]string{
		"docs/system/a.md": doc,
	}))
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	gotDests := make(map[string]bool, len(idx.DeadLinks))
	for _, dl := range idx.DeadLinks {
		gotDests[dl.Dest] = true
	}
	for _, want := range []string{"does-not-exist.md", "missing-ws.md", "missing-double.md"} {
		if !gotDests[want] {
			t.Errorf("B2: expected dead link %q to be detected, got DeadLinks=%+v", want, idx.DeadLinks)
		}
	}
	if gotDests["ignored.md"] {
		t.Errorf("intra-paragraph multi-line inline code span must mask fake link, got DeadLinks=%+v", idx.DeadLinks)
	}
}

func TestFrontmatterZeroIndentTracksAndNegatives(t *testing.T) {
	// B3: Valid YAML 1.2 zero-indent sequence items under 'tracks:' must be parsed,
	// without swallowing sibling keys' zero-indent lists, and malformed items must fail.
	doc := "---\n" +
		"tags:\n" +
		"- pre-ignored\n" +
		"tracks:\n" +
		"- pkg/auth/** # comment\n" +
		"- \"pkg/core/a.go\"\n" +
		"other:\n" +
		"- post-ignored\n" +
		"---\n" +
		"# Auth\n"

	pm := factindex.ParseMarkdown("docs/system/auth.md", []byte(doc))
	if pm.FrontmatterErr != "" {
		t.Fatalf("B3: unexpected FrontmatterErr for valid 0-indent tracks: %q", pm.FrontmatterErr)
	}
	if !pm.HasTracks || !reflect.DeepEqual(pm.Tracks, []string{"pkg/auth/**", "pkg/core/a.go"}) {
		t.Fatalf("B3: got HasTracks=%v Tracks=%v, want [pkg/auth/** pkg/core/a.go]", pm.HasTracks, pm.Tracks)
	}

	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Modules: map[string]config.ModuleConfig{
			"auth": {Path: "pkg/auth"},
			"core": {Path: "pkg/core"},
		},
	}
	tree := makeTree("pkg/auth/login.go", "pkg/core/a.go", "docs/system/auth.md", "docs/system/core.md")
	idx, err := factindex.Build(cfg, tree, memReader(map[string]string{
		"docs/system/auth.md": doc,
		"docs/system/core.md": "# Core\n",
	}))
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if len(idx.EmptyTracks) != 0 {
		t.Fatalf("B3: expected 0 EmptyTracks for valid 0-indent tracks, got %+v", idx.EmptyTracks)
	}
	if targets := idx.ResolveSourceTargets("pkg/core/a.go"); !reflect.DeepEqual(targets, []string{"docs/system/auth.md"}) {
		t.Errorf("B3: expected 0-indent tracks to build Layer 3 edge for pkg/core/a.go, got %v", targets)
	}

	// Negative cases (反例) for 0-indent and indented malformed YAML list items.
	for _, tc := range []struct {
		name string
		fm   string
	}{
		{"zero-indent missing space after dash", "---\ntracks:\n-pkg/auth/**\n---\n"},
		{"indented missing space after dash", "---\ntracks:\n  -pkg/auth/**\n---\n"},
		{"zero-indent empty dash", "---\ntracks:\n-\n---\n"},
		{"zero-indent empty dash with comment", "---\ntracks:\n-   # comment\n---\n"},
		{"zero-indent bare scalar under tracks", "---\ntracks:\npkg/auth/**\n---\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := factindex.ParseMarkdown("docs/system/auth.md", []byte(tc.fm))
			if got.FrontmatterErr == "" {
				t.Errorf("expected FrontmatterErr for %s (%q), got HasTracks=%v Tracks=%v", tc.name, tc.fm, got.HasTracks, got.Tracks)
			}
		})
	}

	// Empty 0-indent tracks immediately followed by next key -> HasTracks=true, Tracks empty -> tracks.empty.
	emptyThenKey := factindex.ParseMarkdown("docs/system/auth.md", []byte("---\ntracks:\nother: val\n---\n"))
	if emptyThenKey.FrontmatterErr != "" || !emptyThenKey.HasTracks || len(emptyThenKey.Tracks) != 0 {
		t.Errorf("expected empty tracks when followed immediately by next key, got %+v", emptyThenKey)
	}
}

func TestFactIndexConfigAwareDistSourceAndExclusions(t *testing.T) {
	cfg := config.RepoConfig{
		Present:           true,
		Trunk:             "v4",
		SourceRoots:       []string{"pkg", "internal"},
		FactRoots:         []string{"docs/system"},
		DisposableIgnored: []string{"pkg/a/dist/ignored"},
		Modules: map[string]config.ModuleConfig{
			"dist":  {Path: "pkg/dist"},
			"a":     {Path: "pkg/a"},
			"idist": {Path: "internal/dist", Docs: []string{"docs/system/overview.md"}},
		},
	}

	tree := makeTree(
		"pkg/dist/f.go",
		"pkg/dist/api.pb.go",
		"pkg/dist/f_test.go",
		"pkg/a/dist/out.go",
		"pkg/a/dist/ignored/out.js",
		"pkg/a/vendor/lib.go",
		"pkg/build/out.js",
		"pkg/a/build/out.js",
		"pkg/other/dist/wild.go",
		"internal/dist/upgrade.go",
		"dist/out.md",
		"build/out.md",
		"docs/system/dist.md",
		"docs/system/dist/gen.md",
		"docs/system/build/gen.md",
		"docs/system/a.md",
		"docs/system/overview.md",
	)
	blobs := map[string]string{
		"dist/out.md":              "# Dist\n[broken](missing.md)\n",
		"build/out.md":             "# Build\n[broken](missing.md)\n",
		"docs/system/dist/gen.md":  "# Gen Dist\n[broken](missing.md)\n",
		"docs/system/build/gen.md": "# Gen Build\n[broken](missing.md)\n",
		"docs/system/dist.md":      "# Dist\nSee [f](../../pkg/dist/f.go).\n",
		"docs/system/a.md":         "# A\nSee [out](../../pkg/a/dist/out.go).\n",
		"docs/system/overview.md":  "# Overview\nSee [upgrade](../../internal/dist/upgrade.go).\n",
	}

	idx, err := factindex.Build(cfg, tree, memReader(blobs))
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	if got := idx.SourceModule["pkg/dist/f.go"]; got != "dist" {
		t.Errorf("SourceModule[pkg/dist/f.go] = %q, want dist", got)
	}
	if got := idx.SourceModule["pkg/a/dist/out.go"]; got != "a" {
		t.Errorf("SourceModule[pkg/a/dist/out.go] = %q, want a", got)
	}
	if got := idx.SourceModule["internal/dist/upgrade.go"]; got != "idist" {
		t.Errorf("SourceModule[internal/dist/upgrade.go] = %q, want idist", got)
	}
	for _, excluded := range []string{
		"pkg/dist/api.pb.go",
		"pkg/dist/f_test.go",
		"pkg/a/dist/ignored/out.js",
		"pkg/a/vendor/lib.go",
		"pkg/build/out.js",
		"pkg/a/build/out.js",
	} {
		if _, ok := idx.SourceModule[excluded]; ok {
			t.Errorf("excluded path %q must not enter SourceModule", excluded)
		}
	}
	if !reflect.DeepEqual(idx.UnownedSources, []string{"pkg/other/dist/wild.go"}) {
		t.Errorf("UnownedSources = %v, want [pkg/other/dist/wild.go]", idx.UnownedSources)
	}
	if _, ok := idx.FactDocs["docs/system/dist.md"]; !ok {
		t.Errorf("docs/system/dist.md must enter FactDocs")
	}
	for _, exclDoc := range []string{"docs/system/dist/gen.md", "docs/system/build/gen.md"} {
		if _, ok := idx.FactDocs[exclDoc]; ok {
			t.Errorf("excluded doc %q must not enter FactDocs", exclDoc)
		}
		if _, ok := idx.OrdinaryCheckDocs[exclDoc]; ok {
			t.Errorf("excluded doc %q must not enter OrdinaryCheckDocs", exclDoc)
		}
	}
	if len(idx.DeadLinks) != 0 {
		t.Errorf("default-excluded dist/build docs must not produce dead links, got %+v", idx.DeadLinks)
	}
	if factindex.IsGeneratedFileForConfig("pkg/dist/f.go", cfg) {
		t.Errorf("explicit pkg/dist/f.go must not be treated as generated under cfg")
	}
	if !factindex.IsGeneratedFileForConfig("pkg/dist/api.pb.go", cfg) ||
		!factindex.IsGeneratedFileForConfig("dist/bundle.js", cfg) ||
		!factindex.IsGeneratedFileForConfig("pkg/build/out.js", cfg) ||
		!factindex.IsGeneratedFileForConfig("pkg/a/build/out.js", cfg) {
		t.Errorf("generated filename, unconfigured top-level dist, or build dir must remain excluded")
	}
}

func buildInMemoryScaleFixture(numModules, filesPerModule, numDocs int) (config.RepoConfig, gitprobe.TreeView, map[string]string) {
	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Modules:     make(map[string]config.ModuleConfig, numModules),
	}
	entries := make(map[string]gitprobe.TreeEntry, numModules*filesPerModule+numDocs+2)
	blobs := make(map[string]string, numDocs+2)

	for m := 0; m < numModules; m++ {
		modName := fmt.Sprintf("m%03d", m)
		cfg.Modules[modName] = config.ModuleConfig{Path: "pkg/" + modName}
		for f := 0; f < filesPerModule; f++ {
			p := fmt.Sprintf("pkg/%s/f%03d.go", modName, f)
			entries[p] = gitprobe.TreeEntry{Mode: "100644", OID: "a"}
		}
	}

	// Distribute numDocs across numModules: each module gets overview.md + leaf docs linked from overview.md.
	docCount := 0
	for m := 0; m < numModules && docCount < numDocs; m++ {
		modName := fmt.Sprintf("m%03d", m)
		perMod := numDocs / numModules
		if m < numDocs%numModules {
			perMod++
		}
		var ov strings.Builder
		fmt.Fprintf(&ov, "---\ntracks:\n  - pkg/%s/**\n---\n# Module %s\n\nSee [entry](../../../pkg/%s/f000.go).\n", modName, modName, modName)
		for l := 1; l < perMod; l++ {
			leafName := fmt.Sprintf("detail-%02d.md", l)
			fmt.Fprintf(&ov, "- [Detail %02d](%s)\n", l, leafName)
			leafPath := fmt.Sprintf("docs/system/%s/%s", modName, leafName)
			entries[leafPath] = gitprobe.TreeEntry{Mode: "100644", OID: "b"}
			blobs[leafPath] = fmt.Sprintf("# %s Detail %02d\n\n```go\n// [ignored](missing.go)\n```\nSee [file](../../../pkg/%s/f%03d.go).\n",
				modName, l, modName, l%filesPerModule)
			docCount++
		}
		ovPath := fmt.Sprintf("docs/system/%s/overview.md", modName)
		entries[ovPath] = gitprobe.TreeEntry{Mode: "100644", OID: "b"}
		blobs[ovPath] = ov.String()
		docCount++
	}
	entries["README.md"] = gitprobe.TreeEntry{Mode: "100644", OID: "c"}
	blobs["README.md"] = "# Scale Repo\n\nSee [m000](docs/system/m000/overview.md).\n"

	return cfg, gitprobe.NewTreeView(entries), blobs
}

func TestMultiPathOwnershipAndPercentEncodedAnchors(t *testing.T) {
	t.Parallel()

	cfg := config.RepoConfig{
		Present:     true,
		SourceRoots: []string{"src", "pkg"},
		Modules: map[string]config.ModuleConfig{
			"app": {Path: "pkg/ext", Paths: []string{"pkg/ext", "src/core"}},
		},
	}
	tree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"src/core/app.ts":    {Mode: "100644", OID: "1"},
		"pkg/ext/helper.ts":  {Mode: "100644", OID: "2"},
		"pkg/wild/orphan.ts": {Mode: "100644", OID: "3"},
		"docs/system/app.md": {Mode: "100644", OID: "4"},
	})
	idx := factindex.BuildTreeOnly(cfg, tree)
	if idx.SourceModule["src/core/app.ts"] != "app" || idx.SourceModule["pkg/ext/helper.ts"] != "app" {
		t.Fatalf("multi-path ownership failed: %+v", idx.SourceModule)
	}
	if len(idx.UnownedSources) != 1 || idx.UnownedSources[0] != "pkg/wild/orphan.ts" {
		t.Fatalf("unowned sources = %v, want [pkg/wild/orphan.ts]", idx.UnownedSources)
	}

	// Percent-encoded UTF-8 local & cross-file anchors decode symmetrically; invalid %ZZ preserved.
	doc := factindex.ParseMarkdown("docs/a.md", []byte("# 11 接口\n\n[local](#11-%E6%8E%A5%E5%8F%A3) [bad](#11-%ZZ) [cross](b.md#11-%E6%8E%A5%E5%8F%A3)\n"))
	if _, ok := doc.Anchors[doc.Links[0].Anchor]; !ok || doc.Links[0].Anchor != "11-接口" {
		t.Fatalf("local percent-encoded anchor failed: %+v anchors=%+v", doc.Links[0], doc.Anchors)
	}
	if _, ok := doc.Anchors[doc.Links[1].Anchor]; ok || doc.Links[1].Anchor != "11-%ZZ" {
		t.Fatalf("invalid percent escape must not match: %+v", doc.Links[1])
	}
	if doc.Links[2].Anchor != "11-接口" || doc.Links[2].TargetPath != "docs/b.md" {
		t.Fatalf("cross-file percent-encoded anchor failed: %+v", doc.Links[2])
	}
}

func TestMarkdownHTMLAnchorExtractionAndExclusions(t *testing.T) {
	t.Parallel()

	targetDoc := strings.Join([]string{
		"---",
		"tracks:",
		"  - pkg/core/**",
		"---",
		"# Core System",
		"",
		"## Real Heading",
		"## Real Heading",
		"",
		`<a id="standalone-id"></a>`,
		`<a id='single-quoted'></a>`,
		`<a id=unquoted-id></a>`,
		`<a id="self-closed" />`,
		`<A ID="upper-id" NAME="upper-name"></A>`,
		`<a hidden class="btn" id = "spaced-eq" name="also-named" id="dup-ignored" name="dup-name-ignored">text</a>`,
		"<a\n  id=\"multiline-id\"></a>",
		`<a id="first-on-line"></a><a id="second-on-line"></a>`,
		`<a id="节-1"></a>`,
		"",
		"| Col A | Col B |",
		"| --- | --- |",
		`| <a id="table-row-id"></a>Row 1 | <a name="table-row-name"></a>Val 1 |`,
		"",
		`- <a id="list-item-id"></a>Item 1`,
		`    - <a id="nested-list-id"></a>Nested Item`,
		"",
		// Negative constructs that MUST NOT be extracted as anchors.
		"```html",
		`<a id="fenced-backtick-id"></a>`,
		"```",
		"~~~html",
		`<a id="fenced-tilde-id"></a>`,
		"~~~",
		"Inline single: `<a id=\"inline-single-id\"></a>` and double `` `<a id=\"inline-double-id\"></a>` ``.",
		`<!-- <a id="comment-single-id"></a> -->`,
		"<!-- multi",
		`<a id="comment-multi-id"></a>`,
		"-->",
		`Escaped: \<a id="escaped-id"></a>`,
		`Non-id attrs: <a href="#href-only" data-id="data-id-only" class="class-only" title="id='title-fake' > still-title">x</a>`,
		`Other tags: <div id="div-id"></div> <aside id="aside-id"></aside> <span id="span-id"></span> <a>empty</a>`,
		`Malformed: <a id=""></a> <a id="has space"></a> <a id="unclosed-quote> <a id=bad"val> <a id=> <a / id="bad-slash"> <a + id="bad-attr"> <a id="unclosed-eof"`,
		"",
		"See [core.go](../../pkg/core/core.go) and [ang](<../../pkg/core/core.go>).",
		"",
	}, "\n")

	pm := factindex.ParseMarkdown("docs/system/core.md", []byte(targetDoc))

	wantPresent := []string{
		"core-system",
		"real-heading",
		"real-heading-1",
		"standalone-id",
		"single-quoted",
		"unquoted-id",
		"self-closed",
		"upper-id",
		"upper-name",
		"spaced-eq",
		"also-named",
		"multiline-id",
		"first-on-line",
		"second-on-line",
		"节-1",
		"table-row-id",
		"table-row-name",
		"list-item-id",
		"nested-list-id",
	}
	for _, a := range wantPresent {
		if _, ok := pm.Anchors[a]; !ok {
			t.Errorf("expected anchor %q to be extracted, got anchors=%v", a, pm.Anchors)
		}
	}

	wantAbsent := []string{
		"",
		"dup-ignored",
		"dup-name-ignored",
		"fenced-backtick-id",
		"fenced-tilde-id",
		"inline-single-id",
		"inline-double-id",
		"comment-single-id",
		"comment-multi-id",
		"escaped-id",
		"href-only",
		"data-id-only",
		"class-only",
		"title-fake",
		"div-id",
		"aside-id",
		"span-id",
		"has space",
		"unclosed-quote",
		"bad",
		"bad-slash",
		"bad-attr",
		"unclosed-eof",
	}
	for _, a := range wantAbsent {
		if _, ok := pm.Anchors[a]; ok {
			t.Errorf("unexpected anchor %q extracted into anchors=%v", a, pm.Anchors)
		}
	}

	// Trailing unclosed tag with trailing space / EOF and unclosed <a at very end of buffer.
	for _, edge := range []string{
		"<a id=",
		"<a   ",
		`<a id="unclosed-eof`,
		`<a hidden`,
		`<a id="ok" /`,
		"<a",
		"plain markdown with no angle brackets at all",
		"angle link [p](<a/b.md>)",
	} {
		epm := factindex.ParseMarkdown("edge.md", []byte(edge))
		if len(epm.Anchors) != 0 {
			t.Errorf("edge %q unexpectedly extracted anchors %v", edge, epm.Anchors)
		}
	}
	if eofPM := factindex.ParseMarkdown("eof.md", []byte(`<a id="at-eof">`)); len(eofPM.Anchors) != 1 {
		t.Errorf("expected at-eof anchor at exact EOF, got %v", eofPM.Anchors)
	}

	// End-to-end index link resolution: all valid HTML/ATX/percent-encoded anchors pass; invalid/missing anchors fail.
	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Modules:     map[string]config.ModuleConfig{"core": {Path: "pkg/core"}},
	}
	tree := makeTree("pkg/core/core.go", "docs/system/core.md", "README.md", "NEG.md")
	readme := "# Index\n" +
		"[atx](docs/system/core.md#real-heading-1)\n" +
		"[standalone](docs/system/core.md#standalone-id)\n" +
		"[table-id](docs/system/core.md#table-row-id)\n" +
		"[table-name](docs/system/core.md#table-row-name)\n" +
		"[list](docs/system/core.md#list-item-id)\n" +
		"[nested](docs/system/core.md#nested-list-id)\n" +
		"[encoded](docs/system/core.md#%E8%8A%82-1)\n"
	neg := "# Neg\n" +
		"[fenced](docs/system/core.md#fenced-backtick-id)\n" +
		"[inline](docs/system/core.md#inline-single-id)\n" +
		"[comment](docs/system/core.md#comment-single-id)\n" +
		"[non-id](docs/system/core.md#data-id-only)\n" +
		"[div](docs/system/core.md#div-id)\n" +
		"[missing](docs/system/core.md#no-such-anchor)\n"

	idx, err := factindex.Build(cfg, tree, memReader(map[string]string{
		"docs/system/core.md": targetDoc,
		"README.md":           readme,
		"NEG.md":              neg,
	}))
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if len(idx.DeadLinks) != 6 {
		t.Fatalf("expected exactly 6 dead links (from NEG.md only), got %d: %+v", len(idx.DeadLinks), idx.DeadLinks)
	}
	for _, dl := range idx.DeadLinks {
		if dl.DocPath != "NEG.md" {
			t.Errorf("unexpected dead link outside NEG.md: %+v", dl)
		}
	}
}

func TestMarkdownInlineAngleBracketLinksWithSpaces(t *testing.T) {
	t.Parallel()

	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Modules:     map[string]config.ModuleConfig{"a": {Path: "pkg/a"}},
	}
	tree := makeTree(
		"pkg/a/my file.go",
		"docs/system/a/overview.md",
		"docs/system/a/my spec.md",
		"docs/system/a/broken.md",
	)
	blobs := map[string]string{
		"docs/system/a/my spec.md": "# Spec\n\n## My Section\n",
		"docs/system/a/overview.md": strings.Join([]string{
			"# Module A",
			`See [spec](<my spec.md>), [sec](<my spec.md#my-section> "Title"), [code](<../../../pkg/a/my file.go>), [broken](broken.md), [empty](<>), and [ext](<https://example.com/a b>).`,
		}, "\n"),
		"docs/system/a/broken.md": "# Broken\nSee [missing](<missing file.md>).\n",
	}

	idx, err := factindex.Build(cfg, tree, memReader(blobs))
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if len(idx.OrphanFactDocs) != 0 {
		t.Errorf("expected my spec.md protected by inbound angle-bracket link, got orphans=%v", idx.OrphanFactDocs)
	}
	if got := idx.SourceExactDocs["pkg/a/my file.go"]; len(got) != 1 || got[0] != "docs/system/a/overview.md" {
		t.Errorf("Layer-2 SourceExactDocs[pkg/a/my file.go] = %v, want [docs/system/a/overview.md]", got)
	}
	if len(idx.DeadLinks) != 1 {
		t.Fatalf("expected exactly 1 dead link (broken.md), got %d: %+v", len(idx.DeadLinks), idx.DeadLinks)
	}
	dl := idx.DeadLinks[0]
	if dl.DocPath != "docs/system/a/broken.md" || dl.Dest != "missing file.md" || !strings.Contains(dl.Reason, "docs/system/a/missing file.md") {
		t.Errorf("unexpected dead link detail (must not truncate at space): %+v", dl)
	}
}

func TestThirdPartyAgentSkillMarkdownExclusionAndExplicitAdoption(t *testing.T) {
	t.Parallel()

	baseFiles := []string{
		"pkg/app/app.go",
		"docs/system/app.md",
		".agents/skills/vendor-demo/SKILL.md",
		".agents/skills/vendor-demo/run.sh",
		".agents/skills/mdf-extra/SKILL.md",
		".agents/skills/orphan.md",
		".agents/skills/mdf/SKILL.md",
		"skills/mdf/SKILL.md",
	}
	baseBlobs := map[string]string{
		"docs/system/app.md":                  "---\ntracks:\n  - .agents/skills/vendor-demo/SKILL.md\n---\n# App\nSee [code](../../pkg/app/app.go) and [vendor](../../.agents/skills/vendor-demo/SKILL.md#api).\n",
		".agents/skills/vendor-demo/SKILL.md": "# Vendor\n\n## API\n\n[Guide](missing.md) and [Bad](#no-such)\n",
		".agents/skills/vendor-demo/run.sh":   "#!/bin/sh\necho hi\n",
		".agents/skills/mdf-extra/SKILL.md":   "# Extra\n\n[Missing](nope.md)\n",
		".agents/skills/orphan.md":            "# Top\n\n[Missing](nope.md)\n",
		".agents/skills/mdf/SKILL.md":         "# MDF\n",
		"skills/mdf/SKILL.md":                 "# Src\n",
	}
	tree := makeTree(baseFiles...)
	defaultCfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Modules:     map[string]config.ModuleConfig{"app": {Path: "pkg/app"}},
	}

	idx, err := factindex.Build(defaultCfg, tree, memReader(baseBlobs))
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	for _, p := range []string{".agents/skills/vendor-demo/SKILL.md", ".agents/skills/mdf-extra/SKILL.md", ".agents/skills/orphan.md"} {
		if _, ok := idx.OrdinaryCheckDocs[p]; !ok {
			t.Errorf("unmanaged third-party %s must stay in OrdinaryCheckDocs to preserve tracks and navigation", p)
		}
	}
	for _, p := range []string{".agents/skills/mdf/SKILL.md", "skills/mdf/SKILL.md"} {
		if _, ok := idx.OrdinaryCheckDocs[p]; !ok {
			t.Errorf("MDF-owned %s must stay in OrdinaryCheckDocs", p)
		}
	}
	if _, ok := idx.DirSet[".agents/skills/vendor-demo"]; !ok {
		t.Errorf("third-party directory must remain in DirSet for inbound target lookup")
	}
	if len(idx.DeadLinks) != 0 {
		t.Errorf("expected 0 dead links when third-party skills are unmanaged, got %+v", idx.DeadLinks)
	}
	if len(idx.EmptyTracks) != 0 {
		t.Errorf("expected 0 empty tracks for existing vendor SKILL.md, got %+v", idx.EmptyTracks)
	}

	// Unmanaged third-party skill's OWN frontmatter tracks: must still be validated even alongside dead links!
	tracksBad := make(map[string]string, len(baseBlobs))
	for k, v := range baseBlobs {
		tracksBad[k] = v
	}
	tracksBad[".agents/skills/vendor-demo/SKILL.md"] = "---\ntracks:\n  - support/missing.txt\n---\n# Vendor\n\n## API\n\n[Guide](missing.md)\n"
	idxTrk, err := factindex.Build(defaultCfg, tree, memReader(tracksBad))
	if err != nil {
		t.Fatalf("Build skill tracks failed: %v", err)
	}
	if len(idxTrk.DeadLinks) != 0 {
		t.Errorf("unmanaged skill dead link must still be suppressed alongside tracks, got %+v", idxTrk.DeadLinks)
	}
	if len(idxTrk.EmptyTracks) != 1 || idxTrk.EmptyTracks[0].DocPath != ".agents/skills/vendor-demo/SKILL.md" {
		t.Fatalf("expected 1 empty_tracks on vendor SKILL.md, got %+v", idxTrk.EmptyTracks)
	}

	// Inbound project link to missing file & missing anchor still fails.
	inboundBad := make(map[string]string, len(baseBlobs))
	for k, v := range baseBlobs {
		inboundBad[k] = v
	}
	inboundBad["docs/system/app.md"] = "# App\n[Code](../../pkg/app/app.go) [MissFile](../../.agents/skills/vendor-demo/missing.md) [MissAnchor](../../.agents/skills/vendor-demo/SKILL.md#missing)\n"
	idxIn, err := factindex.Build(defaultCfg, tree, memReader(inboundBad))
	if err != nil {
		t.Fatalf("Build inbound failed: %v", err)
	}
	if len(idxIn.DeadLinks) != 2 {
		t.Fatalf("expected 2 inbound dead links on docs/system/app.md, got %+v", idxIn.DeadLinks)
	}

	// MDF own thin entry and repo source skills/mdf stay checked.
	mdfBad := make(map[string]string, len(baseBlobs))
	for k, v := range baseBlobs {
		mdfBad[k] = v
	}
	mdfBad[".agents/skills/mdf/SKILL.md"] = "# MDF\n[Broken](gone.md)\n"
	mdfBad["skills/mdf/SKILL.md"] = "# Src\n[Broken](gone.md)\n"
	idxMDF, err := factindex.Build(defaultCfg, tree, memReader(mdfBad))
	if err != nil {
		t.Fatalf("Build MDF failed: %v", err)
	}
	if len(idxMDF.DeadLinks) != 2 {
		t.Fatalf("expected 2 dead links for MDF-owned skills, got %+v", idxMDF.DeadLinks)
	}

	// fact_roots: ["."] keeps third-party skill in FactDocs for valid navigation/tracks,
	// but MUST NOT enable outbound dead_link checks on unmanaged third-party skills.
	rootCfg := defaultCfg
	rootCfg.FactRoots = []string{"."}
	rootBlobs := make(map[string]string, len(baseBlobs)+1)
	for k, v := range baseBlobs {
		rootBlobs[k] = v
	}
	rootBlobs["README.md"] = "# Root\nSee [Skill](.agents/skills/vendor-demo/SKILL.md#api).\n"
	rootBlobs[".agents/skills/vendor-demo/SKILL.md"] = "---\ntracks:\n  - pkg/app/app.go\n---\n# Vendor\n\n## API\n\n[Guide](missing.md) and [Bad](#no-such)\n"
	rootTree := makeTree(append(append([]string(nil), baseFiles...), "README.md")...)
	idxRoot, err := factindex.Build(rootCfg, rootTree, memReader(rootBlobs))
	if err != nil {
		t.Fatalf("Build root fact_roots failed: %v", err)
	}
	if _, ok := idxRoot.FactDocs[".agents/skills/vendor-demo/SKILL.md"]; !ok {
		t.Errorf("fact_roots: ['.'] must preserve FactDocs classification for valid navigation/tracks")
	}
	if len(idxRoot.DeadLinks) != 0 {
		t.Errorf("fact_roots: ['.'] must report 0 dead links for unmanaged third-party skills, got %+v", idxRoot.DeadLinks)
	}
	for _, orph := range idxRoot.OrphanFactDocs {
		if orph == "README.md" {
			t.Errorf("README.md linking to valid vendor SKILL.md under fact_roots: ['.'] must NOT become orphan_fact_doc")
		}
	}

	// disposable_ignored overrides explicit fact_roots.
	ignoredCfg := defaultCfg
	ignoredCfg.FactRoots = []string{"docs/system", ".agents/skills/vendor-demo"}
	ignoredCfg.DisposableIgnored = []string{".agents/skills/vendor-demo"}
	idxIgn, err := factindex.Build(ignoredCfg, tree, memReader(baseBlobs))
	if err != nil {
		t.Fatalf("Build ignored failed: %v", err)
	}
	if _, ok := idxIgn.FactDocs[".agents/skills/vendor-demo/SKILL.md"]; ok {
		t.Errorf("disposable_ignored must still override explicit fact_roots")
	}

	// All 4 explicit adoptions re-admit .agents/skills/vendor-demo/SKILL.md and surface its 2 dead links.
	adoptions := []struct {
		name     string
		cfg      config.RepoConfig
		wantFact bool
	}{
		{
			name: "fact_roots",
			cfg: config.RepoConfig{
				Present: true, Trunk: "v4", SourceRoots: []string{"pkg"},
				FactRoots: []string{"docs/system", ".agents/skills/vendor-demo"},
				Modules:   map[string]config.ModuleConfig{"app": {Path: "pkg/app"}},
			},
			wantFact: true,
		},
		{
			name: "fact_roots_with_dot",
			cfg: config.RepoConfig{
				Present: true, Trunk: "v4", SourceRoots: []string{"pkg"},
				FactRoots: []string{".", ".agents/skills/vendor-demo"},
				Modules:   map[string]config.ModuleConfig{"app": {Path: "pkg/app"}},
			},
			wantFact: true,
		},
		{
			name: "module_docs",
			cfg: config.RepoConfig{
				Present: true, Trunk: "v4", SourceRoots: []string{"pkg"},
				FactRoots: []string{"docs/system"},
				Modules:   map[string]config.ModuleConfig{"app": {Path: "pkg/app", Docs: []string{"docs/system/app.md", ".agents/skills/vendor-demo/SKILL.md"}}},
			},
			wantFact: true,
		},
		{
			name: "contracts",
			cfg: config.RepoConfig{
				Present: true, Trunk: "v4", SourceRoots: []string{"pkg"},
				FactRoots: []string{"docs/system"},
				Contracts: []string{".agents/skills/vendor-demo/SKILL.md"},
				Modules:   map[string]config.ModuleConfig{"app": {Path: "pkg/app"}},
			},
			wantFact: false,
		},
		{
			name: "review_rules",
			cfg: config.RepoConfig{
				Present: true, Trunk: "v4", SourceRoots: []string{"pkg"},
				FactRoots:   []string{"docs/system"},
				ReviewRules: []string{".agents/skills/vendor-demo/SKILL.md"},
				Modules:     map[string]config.ModuleConfig{"app": {Path: "pkg/app"}},
			},
			wantFact: false,
		},
	}
	for _, tc := range adoptions {
		t.Run(tc.name, func(t *testing.T) {
			adIdx, err := factindex.Build(tc.cfg, tree, memReader(baseBlobs))
			if err != nil {
				t.Fatalf("Build failed: %v", err)
			}
			_, inFact := adIdx.FactDocs[".agents/skills/vendor-demo/SKILL.md"]
			_, inOrd := adIdx.OrdinaryCheckDocs[".agents/skills/vendor-demo/SKILL.md"]
			if inFact != tc.wantFact || inOrd == tc.wantFact {
				t.Fatalf("classification mismatch: inFact=%v inOrd=%v wantFact=%v", inFact, inOrd, tc.wantFact)
			}
			if len(adIdx.DeadLinks) != 2 {
				t.Fatalf("expected 2 dead links on adopted vendor SKILL.md, got %+v", adIdx.DeadLinks)
			}
		})
	}
}
