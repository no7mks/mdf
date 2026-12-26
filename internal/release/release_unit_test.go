package release

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/changelog"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestSemVerAndBranchHelpers(t *testing.T) {
	// ParseStrictSemVer
	valid := []string{"1.2.3", "v1.2.3", "0.0.1-alpha.1", "v2.0.0-rc.10"}
	for _, s := range valid {
		if _, ok := ParseStrictSemVer(s); !ok {
			t.Errorf("ParseStrictSemVer(%q) = false, want true", s)
		}
	}
	invalid := []string{"", "1.2", "01.2.3", "1.2.3+build", "v1.2.3-", "abc"}
	for _, s := range invalid {
		if _, ok := ParseStrictSemVer(s); ok {
			t.Errorf("ParseStrictSemVer(%q) = true, want false", s)
		}
	}

	// CompareSemVer across major, minor, patch, prerelease vs stable, numeric vs alpha, length.
	ordered := []string{
		"0.9.0",
		"1.0.0-1",
		"1.0.0-2",
		"1.0.0-alpha",
		"1.0.0-alpha.1",
		"1.0.0-alpha.beta",
		"1.0.0-beta",
		"1.0.0-rc.1",
		"1.0.0",
		"1.0.1",
		"1.1.0",
		"2.0.0",
	}
	for i := 0; i < len(ordered); i++ {
		a, _ := ParseStrictSemVer(ordered[i])
		if CompareSemVer(a, a) != 0 {
			t.Fatalf("CompareSemVer(%s, %s) != 0", a.Bare, a.Bare)
		}
		for j := i + 1; j < len(ordered); j++ {
			b, _ := ParseStrictSemVer(ordered[j])
			if CompareSemVer(a, b) != -1 {
				t.Errorf("CompareSemVer(%s, %s) = %d, want -1", a.Bare, b.Bare, CompareSemVer(a, b))
			}
			if CompareSemVer(b, a) != 1 {
				t.Errorf("CompareSemVer(%s, %s) = %d, want 1", b.Bare, a.Bare, CompareSemVer(b, a))
			}
		}
	}

	// ParseSupportLine / ParseSupportBranch / ParseReleaseBranch
	if maj, min, line, ok := ParseSupportLine("support/1.2"); !ok || maj != 1 || min != 2 || line != "1.2" {
		t.Fatalf("ParseSupportLine failed: %d %d %q %v", maj, min, line, ok)
	}
	for _, bad := range []string{"", "1", "1.2.3", "01.2", "1.02", "a.b", "1.-2"} {
		if _, _, _, ok := ParseSupportLine(bad); ok {
			t.Errorf("ParseSupportLine(%q) = true, want false", bad)
		}
	}
	if _, _, _, ok := ParseSupportBranch("feat/1.2"); ok {
		t.Error("ParseSupportBranch(feat/1.2) = true, want false")
	}
	if v, ok := ParseReleaseBranch("release/v1.2.3"); !ok || v != "1.2.3" {
		t.Fatalf("ParseReleaseBranch(release/v1.2.3) = (%q, %v)", v, ok)
	}
	if _, ok := ParseReleaseBranch("feat/1.2.3"); ok {
		t.Error("ParseReleaseBranch(feat/1.2.3) = true, want false")
	}
	if _, ok := ParseReleaseBranch("release/bad"); ok {
		t.Error("ParseReleaseBranch(release/bad) = true, want false")
	}
}

func TestMetaReadWriteAndCorruptedHandling(t *testing.T) {
	commonDir := t.TempDir()
	// Empty inputs -> zero-write noop.
	if _, exists, _, err := ReadMeta("", ""); err != nil || exists {
		t.Fatalf("ReadMeta empty = (%v, %v)", exists, err)
	}
	if _, err := WriteMeta("", "slug", ReleaseMeta{}); err == nil {
		t.Fatal("WriteMeta empty commonDir should fail")
	} else {
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}

	// Write & Read roundtrip.
	want := ReleaseMeta{Version: "1.2.3", TargetRef: "v4", CutpointOID: strings.Repeat("a", 40)}
	if _, err := WriteMeta(commonDir, "release-v1.2.3", want); err != nil {
		t.Fatalf("WriteMeta failed: %v", err)
	}
	got, exists, corrupted, err := ReadMeta(commonDir, "release-v1.2.3")
	if err != nil || !exists || corrupted || got != want {
		t.Fatalf("ReadMeta = (%+v, %v, %v, %v)", got, exists, corrupted, err)
	}

	// Corrupted delivery JSON file -> ReadMeta returns corrupted=true, zero panic.
	badFile := filepath.Join(commonDir, "mdf", "deliveries", "bad-slug.json")
	if err := os.MkdirAll(filepath.Dir(badFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badFile, []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, corrupted, err = ReadMeta(commonDir, "bad-slug")
	if err != nil || !corrupted {
		t.Fatalf("corrupted ReadMeta = (%v, %v), want corrupted=true", corrupted, err)
	}
}

func TestNotesEdgeCasesAndAuditViolations(t *testing.T) {
	// ParseChangelogEntries negative cases
	_, err := ParseChangelogEntries(changelog.Section{DirectItems: []string{"orphan"}})
	testutil.AssertErrCode(t, err, ErrReleaseNotesInvalid)

	_, err = ParseChangelogEntries(changelog.Section{Subsections: []changelog.Subsection{{Name: "Custom", Items: []string{"x"}}}})
	testutil.AssertErrCode(t, err, ErrReleaseNotesInvalid)

	_, err = ParseChangelogEntries(changelog.Section{Subsections: []changelog.Subsection{{Name: "Added", Items: []string{"bad {{MDF_SLOT}}"}}}})
	testutil.AssertErrCode(t, err, ErrReleaseNotesInvalid)

	_, err = ParseChangelogEntries(changelog.Section{Subsections: []changelog.Subsection{{Name: "Added", Items: []string{"   "}}}})
	testutil.AssertErrCode(t, err, ErrReleaseNotesInvalid)

	// Empty entries to RenderReleaseNotes / RenderConciseReleaseNotes
	_, err = RenderReleaseNotes([]byte(`{}`), nil, RenderNotesOptions{})
	testutil.AssertErrCode(t, err, ErrReleaseNotesInvalid)
	_, err = RenderConciseReleaseNotes(nil, RenderNotesOptions{})
	testutil.AssertErrCode(t, err, ErrReleaseNotesInvalid)

	// Multiline entry in concise mode
	multiEntries := []ChangelogEntry{{ID: "Added#1", Category: "Added", Text: "Line one\n  Line two"}}
	if htmlPage, err := RenderConciseReleaseNotes(multiEntries, RenderNotesOptions{Version: "1.0.0"}); err != nil || !strings.Contains(htmlPage, "Line one") {
		t.Fatalf("concise multiline failed: %v", err)
	}

	// Strict JSON validation edge cases
	sec := sampleSection(t)
	entries, _ := ParseChangelogEntries(sec)
	badPayloads := []string{
		`not json`,
		`[]`,
		`{"project":123}`,
		`{"project":" ","audience":"a","title":"t","subtitle":"s","summary":"u","groups":[]}`,
		`{"project":"P","audience":"a","title":"t","subtitle":"s","summary":"u","groups":["bad"]}`,
		`{"project":"P","audience":"a","title":"t","subtitle":"s","summary":"u","groups":[{"id":"BAD_ID","label":"L","cards":[]}]}`,
		`{"project":"P","audience":"a","title":"t","subtitle":"s","summary":"u","groups":[{"id":"dup","label":"L","cards":["bad"]},{"id":"dup","label":"L2","cards":[{"title":"t","analogy":"a","before":"b","after":"a","tip":"t","hot":"yes","entries":["Unknown#1"]}]}]}`,
		`{"project":"P","audience":"a","title":"t","subtitle":"s","summary":"u","groups":[{"id":"g","label":"L","cards":[{"title":"t","analogy":"a","before":"b","after":"a","tip":"t","hot":true,"entries":["Added#1","Fixed#1","Changed#1"]}]}],"prerequisites":"bad","excluded":"bad","checklist":"bad","glossary":"bad"}`,
		`{"project":"P","audience":"a","title":"t","subtitle":"s","summary":"u","groups":[{"id":"g","label":"L","cards":[{"title":"t","analogy":"a","before":"b","after":"a","tip":"t","hot":true,"entries":["Added#1","Fixed#1","Changed#1"]}]}],"prerequisites":["bad"],"excluded":["bad"],"checklist":["bad"],"glossary":["bad"]}`,
	}
	for i, payload := range badPayloads {
		_, err := RenderReleaseNotes([]byte(payload), entries, RenderNotesOptions{Version: "1.2.0"})
		testutil.AssertErrCode(t, err, ErrReleaseNotesInvalid)
		_ = i
	}

	// Additional AuditRenderedHTML checks
	rawValid, _ := json.Marshal(sampleMaterialMap())
	validPage, err := RenderReleaseNotes(rawValid, entries, RenderNotesOptions{Version: "1.2.0", Date: "2026-12-26"})
	if err != nil {
		t.Fatal(err)
	}
	auditTampers := []struct {
		name string
		fn   func(string) string
	}{
		{"residual marker", func(s string) string { return s + "{{MDF_LEAK}}" }},
		{"iframe", func(s string) string { return strings.Replace(s, "</footer>", "</footer><iframe src='x'></iframe>", 1) }},
		{"img src", func(s string) string {
			return strings.Replace(s, "</footer>", "</footer><img src='https://x/a.png'>", 1)
		}},
		{"local anchor", func(s string) string {
			return strings.Replace(s, "</footer>", "</footer><a href='local.html'>x</a>", 1)
		}},
		{"tampered entry text", func(s string) string {
			return strings.Replace(s, "Fix post-publish sync conflict handling", "TAMPERED", 1)
		}},
		{"missing search control", func(s string) string { return strings.Replace(s, `id="search"`, `id="x"`, 1) }},
		{"missing footer count", func(s string) string { return strings.Replace(s, "覆盖全部 3 条原版更新", "覆盖 0 条", 1) }},
		{"bad card data-hot", func(s string) string { return strings.ReplaceAll(s, `data-hot="true"`, `data-hot="maybe"`) }},
	}
	for _, tc := range auditTampers {
		t.Run(tc.name, func(t *testing.T) {
			err := AuditRenderedHTML(tc.fn(validPage), entries)
			testutil.AssertErrCode(t, err, ErrReleaseNotesInvalid)
		})
	}
}

func TestFormatCommitEntryCategories(t *testing.T) {
	cases := []struct {
		subj    string
		wantCat string
		wantSub string
	}{
		{"feat(api)!: break v2", "Added", "**BREAKING**: api: break v2"},
		{"fix: handle nil", "Fixed", "handle nil"},
		{"security(auth): rotate key", "Security", "auth: rotate key"},
		{"deprecate: old flag", "Deprecated", "old flag"},
		{"remove: legacy hook", "Removed", "legacy hook"},
		{"chore: tidy", "Changed", "tidy"},
		{"Merge pull request #77 from user/feat", "Added", "PR77 title"},
		{"Merge pull request #99 from user/other", "", ""},
		{"Merge branch 'b-revert' into v4", "", ""},
		{"   ", "", ""},
	}
	lookup := func(n int) (string, bool) {
		if n == 77 {
			return "feat: PR77 title", true
		}
		return "", false
	}
	for _, tc := range cases {
		cat, sub := formatCommitEntry(commitRecord{Subject: tc.subj}, lookup)
		if cat != tc.wantCat || sub != tc.wantSub {
			t.Errorf("formatCommitEntry(%q) = (%q, %q), want (%q, %q)", tc.subj, cat, sub, tc.wantCat, tc.wantSub)
		}
	}
}
