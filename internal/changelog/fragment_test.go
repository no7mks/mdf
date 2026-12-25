package changelog_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/changelog"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestNormalizeCategoryAndFragmentRelPath(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		want string
	}{
		{"added", "Added"},
		{"ADDED", "Added"},
		{"Changed", "Changed"},
		{"deprecated", "Deprecated"},
		{"removed", "Removed"},
		{"fixed", "Fixed"},
		{"security", "Security"},
		{"  Fixed  ", "Fixed"},
	}
	for _, tc := range cases {
		got, err := changelog.NormalizeCategory(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("NormalizeCategory(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "   ", "Bogus", "feat", "chore"} {
		if _, err := changelog.NormalizeCategory(bad); err == nil {
			t.Errorf("NormalizeCategory(%q) succeeded, want ERR_INVALID_USAGE", bad)
		} else {
			testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		}
	}

	okSlugs := []string{"feat-fact-audit", "mdf_115.step3b", "a"}
	for _, s := range okSlugs {
		got, err := changelog.FragmentRelPath(s)
		want := "changes/unreleased/" + s + ".md"
		if err != nil || got != want {
			t.Errorf("FragmentRelPath(%q) = (%q, %v), want (%q, nil)", s, got, err, want)
		}
	}

	badSlugs := []string{
		"", "   ", ".", "..", "../x", "a/b", `a\b`, "a..b", "README", "readme", "ReadMe",
		"README.md", "foo.md", "bad slug", "bad\nslug", "-lead", ".hidden",
	}
	for _, bad := range badSlugs {
		if _, err := changelog.FragmentRelPath(bad); err == nil {
			t.Errorf("FragmentRelPath(%q) succeeded, want ERR_INVALID_USAGE", bad)
		} else {
			testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		}
	}
}

func TestFormatParseAndSecondOrderIdempotency(t *testing.T) {
	t.Parallel()

	frag := changelog.Fragment{
		Slug:      "feat-step-3b",
		Category:  "added",
		Issues:    []string{"#115", "#35", "#115"},
		Breaking:  true,
		Summaries: []string{"Implement dual-view fact audit", "Add idempotent daily consolidate"},
	}

	raw1, err := changelog.FormatFragment(frag)
	if err != nil {
		t.Fatalf("FormatFragment failed: %v", err)
	}
	relPath, err := changelog.FragmentRelPath(frag.Slug)
	if err != nil {
		t.Fatalf("FragmentRelPath failed: %v", err)
	}
	if diags := changelog.ValidateChangeFile(relPath, raw1); len(diags) != 0 {
		t.Fatalf("ValidateChangeFile returned diagnostics: %+v\n%s", diags, raw1)
	}

	parsed, err := changelog.ParseFragment(frag.Slug, raw1)
	if err != nil {
		t.Fatalf("ParseFragment failed: %v", err)
	}
	if parsed.Category != "Added" || !parsed.Breaking {
		t.Fatalf("unexpected parsed metadata: %+v", parsed)
	}
	if len(parsed.Issues) != 2 || parsed.Issues[0] != "#115" || parsed.Issues[1] != "#35" {
		t.Fatalf("parsed issues = %v, want [#115 #35]", parsed.Issues)
	}
	if len(parsed.Summaries) != 2 || parsed.Summaries[0] != "Implement dual-view fact audit" {
		t.Fatalf("parsed summaries = %v", parsed.Summaries)
	}

	raw2, err := changelog.FormatFragment(parsed)
	if err != nil {
		t.Fatalf("second FormatFragment failed: %v", err)
	}
	if !bytes.Equal(raw1, raw2) {
		t.Fatalf("second-order idempotency mismatch:\n--- raw1 ---\n%s\n--- raw2 ---\n%s", raw1, raw2)
	}

	// Negative FormatFragment cases.
	for _, bad := range []changelog.Fragment{
		{Slug: "s", Category: "Added", Summaries: nil},
		{Slug: "s", Category: "Added", Summaries: []string{"   "}},
		{Slug: "s", Category: "Bogus", Summaries: []string{"ok"}},
		{Slug: "s", Category: "Added", Summaries: []string{"line1\nline2"}},
		{Slug: "s", Category: "Added", Issues: []string{"  "}, Summaries: []string{"ok"}},
		{Slug: "s", Category: "Added", Issues: []string{"bad\nissue"}, Summaries: []string{"ok"}},
	} {
		if _, err := changelog.FormatFragment(bad); err == nil {
			t.Errorf("FormatFragment(%+v) succeeded, want ERR_INVALID_USAGE", bad)
		} else {
			testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		}
	}

	// Negative ParseFragment cases.
	for _, bad := range [][]byte{
		[]byte(""),
		[]byte("---\ncategory: Added\n"),
		[]byte("---\ncategory: Bogus\n---\n\n- ok\n"),
		[]byte("---\ncategory: Added\nbreaking: maybe\n---\n\n- ok\n"),
		[]byte("---\ncategory: Added\n---\n\nno bullet here\n"),
		[]byte{0xff, 0xfe},
	} {
		if _, err := changelog.ParseFragment("feat-x", bad); err == nil {
			t.Errorf("ParseFragment(%q) succeeded, want ERR_CHECK_FAILED", string(bad))
		} else {
			testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
		}
	}

	// Plain bullet markdown without frontmatter defaults to Changed.
	plain, err := changelog.ParseFragment("feat-plain", []byte("- Plain summary line\n"))
	if err != nil {
		t.Fatalf("ParseFragment plain failed: %v", err)
	}
	if plain.Category != "Changed" || len(plain.Summaries) != 1 || plain.Summaries[0] != "Plain summary line" {
		t.Fatalf("unexpected plain parse: %+v", plain)
	}

	// Inline issues array, breaking: false, single-quoted scalars, default empty category in FormatFragment.
	inlineFrag, err := changelog.ParseFragment("feat-inline", []byte("---\ncategory: 'Fixed'\nbreaking: false\nissues: [\"#1\", '#2']\n---\n\n* Star bullet\n"))
	if err != nil {
		t.Fatalf("ParseFragment inline failed: %v", err)
	}
	if inlineFrag.Category != "Fixed" || inlineFrag.Breaking || len(inlineFrag.Issues) != 2 {
		t.Fatalf("unexpected inline parse: %+v", inlineFrag)
	}
	defaultCatBytes, err := changelog.FormatFragment(changelog.Fragment{Slug: "feat-def", Summaries: []string{"Default category"}})
	if err != nil || !strings.Contains(string(defaultCatBytes), "category: Changed") {
		t.Fatalf("FormatFragment default category failed: %q err=%v", defaultCatBytes, err)
	}
}

func TestWriteFragmentIdempotentAndSymlinkProtection(t *testing.T) {
	t.Parallel()

	repoRoot := t.TempDir()
	raw, err := changelog.FormatFragment(changelog.Fragment{
		Slug:      "feat-idempotent",
		Category:  "Fixed",
		Summaries: []string{"Fix cache invalidation"},
	})
	if err != nil {
		t.Fatal(err)
	}

	relPath, written, err := changelog.WriteFragmentIdempotent(repoRoot, "feat-idempotent", raw)
	if err != nil || !written || relPath != "changes/unreleased/feat-idempotent.md" {
		t.Fatalf("first write = (%q, %v, %v), want (changes/unreleased/feat-idempotent.md, true, nil)", relPath, written, err)
	}

	fullPath := filepath.Join(repoRoot, filepath.FromSlash(relPath))
	past := time.Now().Add(-5 * time.Minute).Truncate(time.Second)
	if err := os.Chtimes(fullPath, past, past); err != nil {
		t.Fatal(err)
	}
	beforeSnap := testutil.SnapshotDir(t, repoRoot)

	// Second write with identical bytes: zero write, zero mtime change, zero temp file.
	relPath2, written2, err := changelog.WriteFragmentIdempotent(repoRoot, "feat-idempotent", raw)
	if err != nil || written2 || relPath2 != relPath {
		t.Fatalf("second write = (%q, %v, %v), want (%q, false, nil)", relPath2, written2, err, relPath)
	}
	infoAfter, err := os.Stat(fullPath)
	if err != nil {
		t.Fatal(err)
	}
	if !infoAfter.ModTime().Equal(past) {
		t.Fatalf("mtime changed on idempotent no-op write: got %v, want %v", infoAfter.ModTime(), past)
	}
	testutil.AssertRepoUnchanged(t, repoRoot, beforeSnap)

	// Update with new bytes writes atomically.
	rawUpdated, err := changelog.FormatFragment(changelog.Fragment{
		Slug:      "feat-idempotent",
		Category:  "Fixed",
		Summaries: []string{"Fix cache invalidation", "Add boundary check"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, written3, err := changelog.WriteFragmentIdempotent(repoRoot, "feat-idempotent", rawUpdated)
	if err != nil || !written3 {
		t.Fatalf("third write = (%v, %v), want (true, nil)", written3, err)
	}
	diskBytes, err := os.ReadFile(fullPath)
	if err != nil || !bytes.Equal(diskBytes, rawUpdated) {
		t.Fatalf("updated bytes mismatch: err=%v", err)
	}

	// Reject invalid fragment bytes before touching disk.
	beforeBad := testutil.SnapshotDir(t, repoRoot)
	if _, _, err := changelog.WriteFragmentIdempotent(repoRoot, "feat-bad", []byte("---\nunclosed\n")); err == nil {
		t.Fatal("expected ERR_CHECK_FAILED for invalid fragment bytes")
	} else {
		testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
	}
	testutil.AssertRepoUnchanged(t, repoRoot, beforeBad)

	// Reject symlink escape under changes/.
	escapeRoot := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(escapeRoot, "changes")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := changelog.WriteFragmentIdempotent(escapeRoot, "feat-escape", raw); err == nil {
		t.Fatal("expected error when changes/ symlink escapes repo root")
	} else {
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
		if !strings.Contains(err.Error(), "escapes") {
			t.Errorf("unexpected error message: %v", err)
		}
	}

	// Reject symlink target file.
	symTargetRoot := t.TempDir()
	unrelDir := filepath.Join(symTargetRoot, "changes", "unreleased")
	if err := os.MkdirAll(unrelDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "target.md"), filepath.Join(unrelDir, "feat-sym.md")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := changelog.WriteFragmentIdempotent(symTargetRoot, "feat-sym", raw); err == nil {
		t.Fatal("expected error when target fragment is a symlink")
	} else {
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
	}
}
