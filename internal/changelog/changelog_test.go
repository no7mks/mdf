package changelog_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/changelog"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestParseFormatAndValidateChangelogAndChanges(t *testing.T) {
	t.Run("parses repo style CHANGELOG and formats idempotently", func(t *testing.T) {
		raw := `# Changelog

## Unreleased

- Top-level item without category:
  - Nested sub-item

## [v1.2.3] - 2026-12-25

### Breaking Changes

- Removed legacy lock files.

### Highlights

- Added bidirectional index.

## 1.2.0 (2026-12-01)

- Direct item under released version.
`
		doc, diags := changelog.Parse([]byte(raw))
		if len(diags) != 0 {
			t.Fatalf("unexpected diagnostics: %+v", diags)
		}
		if len(doc.Sections) != 3 {
			t.Fatalf("len(Sections) = %d, want 3", len(doc.Sections))
		}
		if !doc.Sections[0].Unreleased {
			t.Errorf("section 0 should be Unreleased")
		}
		if doc.Sections[1].NormVersion != "1.2.3" || doc.Sections[1].Date != "2026-12-25" {
			t.Errorf("section 1 = %+v, want NormVersion=1.2.3 Date=2026-12-25", doc.Sections[1])
		}
		if doc.Sections[2].NormVersion != "1.2.0" || doc.Sections[2].Date != "2026-12-01" {
			t.Errorf("section 2 = %+v, want NormVersion=1.2.0 Date=2026-12-01", doc.Sections[2])
		}

		// Format must be idempotent.
		fmt1 := changelog.Format(doc)
		doc2, diags2 := changelog.Parse(fmt1)
		if len(diags2) != 0 {
			t.Fatalf("re-parse formatted changelog failed: %+v\n%s", diags2, fmt1)
		}
		fmt2 := changelog.Format(doc2)
		if !bytes.Equal(fmt1, fmt2) {
			t.Fatalf("Format is not idempotent:\n--- fmt1 ---\n%s\n--- fmt2 ---\n%s", fmt1, fmt2)
		}
	})

	t.Run("parses actual repository CHANGELOG.md cleanly", func(t *testing.T) {
		data, err := os.ReadFile(filepath.Join("..", "..", "CHANGELOG.md"))
		if err != nil {
			t.Fatalf("read repo CHANGELOG.md: %v", err)
		}
		_, diags := changelog.Parse(data)
		if len(diags) != 0 {
			t.Fatalf("repo CHANGELOG.md diagnostics: %+v", diags)
		}
	})

	t.Run("detects invalid UTF-8, bad title, duplicate normalized versions, duplicate subheadings, empty release", func(t *testing.T) {
		_, diagsUTF8 := changelog.Parse([]byte{0xff, 0xfe, 0xfd})
		if len(diagsUTF8) == 0 {
			t.Errorf("expected diagnostic for invalid UTF-8")
		}

		badTitle := "# Notes\n\n## Unreleased\n"
		_, diagsTitle := changelog.Parse([]byte(badTitle))
		if len(diagsTitle) == 0 {
			t.Errorf("expected diagnostic for non-Changelog title")
		}

		dupVer := `# Changelog

## Unreleased

## Unreleased

## v1.0.0

### Added
- One

### added
- Two

## 1.0.0

- Duplicate version after stripping v

## v2.0.0-rc.1

## not-a-semver

- Bad heading
`
		_, diags := changelog.Parse([]byte(dupVer))
		joined := ""
		for _, d := range diags {
			joined += d.Message + "\n"
		}
		for _, wantSub := range []string{"duplicate Unreleased", "duplicate subsection", "duplicate version", "at least one item", "invalid section heading"} {
			if !strings.Contains(joined, wantSub) {
				t.Errorf("expected diagnostic containing %q, got:\n%s", wantSub, joined)
			}
		}

		err := changelog.ErrorFromDiagnostics("CHANGELOG.md", diags)
		testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
		if changelog.ErrorFromDiagnostics("CHANGELOG.md", nil) != nil {
			t.Errorf("expected nil error for empty diagnostics")
		}
	})

	t.Run("validates changes fragments and version archives with multiline frontmatter tolerance", func(t *testing.T) {
		// Valid fragment with folded scalar >- and list frontmatter (P2-4).
		validFrag := `---
category: Added
summary: >-
  Multiline folded summary
  spanning two lines.
issues:
  - "#115"
---
- Added new feature.
`
		if diags := changelog.ValidateChangeFile("changes/unreleased/feat-115.md", []byte(validFrag)); len(diags) != 0 {
			t.Errorf("valid fragment under changes/unreleased failed: %+v", diags)
		}
		if diags := changelog.ValidateChangeFile("changes/fragments/fix.md", []byte("- Fix bug\n")); len(diags) != 0 {
			t.Errorf("valid fragment under changes/fragments failed: %+v", diags)
		}
		if diags := changelog.ValidateChangeFile("changes/README.md", []byte("")); len(diags) != 0 {
			t.Errorf("changes/README.md should be skipped")
		}
		if diags := changelog.ValidateChangeFile("changes/v4.0.0/release-notes.json", []byte(`{"version":"v4.0.0","items":[]}`)); len(diags) != 0 {
			t.Errorf("valid archive release-notes.json failed: %+v", diags)
		}
		if diags := changelog.ValidateChangeFile("changes/4.0.0-rc.1/notes.md", []byte("# v4.0.0-rc.1\n\n- RC\n")); len(diags) != 0 {
			t.Errorf("valid prerelease archive md failed: %+v", diags)
		}

		// Invalid cases
		if diags := changelog.ValidateChangeFile("changes/unreleased/empty.md", []byte("   \n\t\n")); len(diags) == 0 {
			t.Errorf("expected diagnostic for empty fragment")
		}
		if diags := changelog.ValidateChangeFile("changes/unreleased/bad-fm.md", []byte("---\ncategory: Added\n# unclosed")); len(diags) == 0 {
			t.Errorf("expected diagnostic for unclosed frontmatter")
		}
		if diags := changelog.ValidateChangeFile("changes/unreleased/bad-yaml.md", []byte("---\nnot a valid key line\n---\nbody\n")); len(diags) == 0 {
			t.Errorf("expected diagnostic for invalid frontmatter line")
		}
		if diags := changelog.ValidateChangeFile("changes/not-semver/notes.md", []byte("- ok\n")); len(diags) == 0 {
			t.Errorf("expected diagnostic for non-SemVer archive directory")
		}
		if diags := changelog.ValidateChangeFile("changes/v4.0.0/release-notes.json", []byte(`{"broken":`)); len(diags) == 0 {
			t.Errorf("expected diagnostic for invalid JSON in archive")
		}
		if diags := changelog.ValidateChangeFile("changes/v4.0.0/bad-utf8.md", []byte{0xff, 0xfe}); len(diags) == 0 {
			t.Errorf("expected diagnostic for invalid UTF-8 fragment")
		}
		if diags := changelog.ValidateChangeFile("other/file.md", []byte("ignored")); len(diags) != 0 {
			t.Errorf("non-changes path should be ignored")
		}
		if diags := changelog.ValidateChangeFile("changes/direct.md", []byte("---\r\n# comment\r\n- item\r\ntitle: ok\r\n---\r\nbody\r\n")); len(diags) != 0 {
			t.Errorf("valid direct CRLF fragment failed: %+v", diags)
		}
		if diags := changelog.ValidateChangeFile("changes/direct.txt", []byte("plain")); len(diags) != 0 {
			t.Errorf("non-md direct file should be ignored")
		}
		if diags := changelog.ValidateChangeFile("changes/fragments/data.txt", []byte("plain")); len(diags) != 0 {
			t.Errorf("non-md fragments file should be ignored")
		}
		if diags := changelog.ValidateChangeFile("changes/v4.0.0/note.txt", []byte("plain")); len(diags) != 0 {
			t.Errorf("non-md/json archive file should be ignored")
		}
		if diags := changelog.ValidateChangeFile("changes/v4.0.0/bad.json", []byte{0xff, 0xfe}); len(diags) == 0 {
			t.Errorf("invalid UTF-8 json should fail")
		}
	})

	t.Run("handles CRLF, preamble, bracketed Unreleased, build metadata, empty doc, and synthetic Format", func(t *testing.T) {
		raw := "\r\n# Changelog\r\n\r\nIntro preamble line.\r\n\r\n## [Unreleased]\r\n\r\n### Added\r\n\r\n## [1.0.0+build.1]\r\n\r\n- Build meta\r\n\r\n## [1.0.1] (2026-12-25)\r\n\r\n- Paren date\r\n\r\n## 1.0.2 - 2026-12-26\r\n\r\n- Dash date\r\n"
		doc, diags := changelog.Parse([]byte(raw))
		if len(diags) != 0 {
			t.Fatalf("unexpected diagnostics: %+v", diags)
		}
		if len(doc.Preamble) != 1 || len(doc.Sections) != 4 {
			t.Fatalf("unexpected doc structure: preamble=%v sections=%d", doc.Preamble, len(doc.Sections))
		}
		formatted := changelog.Format(doc)
		if !strings.Contains(string(formatted), "Intro preamble line.") {
			t.Errorf("Format dropped preamble:\n%s", formatted)
		}

		// Empty changelog and synthetic Document formatting without explicit Heading/Title.
		if _, emptyDiags := changelog.Parse([]byte("   \n\n")); len(emptyDiags) == 0 {
			t.Errorf("expected diagnostic for empty CHANGELOG.md")
		}
		synthOut := changelog.Format(changelog.Document{
			Sections: []changelog.Section{
				{Unreleased: true},
				{RawVersion: "v1.0.0", Date: "2026-12-25", DirectItems: []string{"Init"}},
				{RawVersion: "v0.9.0", DirectItems: []string{"Beta"}},
			},
		})
		if !strings.Contains(string(synthOut), "# Changelog") || !strings.Contains(string(synthOut), "## Unreleased") || !strings.Contains(string(synthOut), "## v1.0.0 - 2026-12-25") {
			t.Errorf("unexpected synthetic Format:\n%s", synthOut)
		}

		// Bad heading / SemVer edge cases
		badHeadings := "# Changelog\n\n## []\n\n## [1.0.0] badtail\n\n## 1.0.0 badtail\n\n## 1.0.0 - not-a-date\n\n## 01.2.3\n\n## 1.2.3-01\n\n## 1.2.3+\n\n## 1.2.3-bad!\n\n## v1.0.0\n\n### \n- x\n"
		_, badDiags := changelog.Parse([]byte(badHeadings))
		if len(badDiags) < 8 {
			t.Errorf("expected >= 8 bad heading/semver diagnostics, got %d: %+v", len(badDiags), badDiags)
		}
	})
}
