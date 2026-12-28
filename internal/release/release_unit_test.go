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

func TestParseCommitFootersAndVersionAdvice(t *testing.T) {
	// True positives: trailing BREAKING CHANGE / BREAKING-CHANGE with co-trailers, continuation, and explicit #N refs.
	posCases := []struct {
		name     string
		body     string
		wantDesc string
		wantRefs []string
	}{
		{
			name:     "standard breaking change",
			body:     "Adjust response envelope.\n\nBREAKING CHANGE: drop legacy field",
			wantDesc: "drop legacy field",
		},
		{
			name:     "hyphenated with co-trailers and issue refs",
			body:     "Switch env naming.\r\n\r\nBREAKING-CHANGE: drop OLD_ENV\r\nSigned-off-by: Alice <a@example.com>\r\nFixes #42\r\nCloses #42\r\nRef #99",
			wantDesc: "drop OLD_ENV",
			wantRefs: []string{"#42", "#99"},
		},
		{
			name:     "multiline continuation stopped by next trailer",
			body:     "BREAKING CHANGE: drop v1\nendpoint completely\nReviewed-by: Bob <b@example.com>",
			wantDesc: "drop v1 endpoint completely",
		},
		{
			name:     "multiple trailing trailer blocks",
			body:     "Details here.\n\nBREAKING CHANGE: rename option\n\nSigned-off-by: Carol <c@example.com>",
			wantDesc: "rename option",
		},
	}
	for _, tc := range posCases {
		t.Run(tc.name, func(t *testing.T) {
			gotDesc, gotRefs := parseCommitFooters(tc.body)
			if gotDesc != tc.wantDesc {
				t.Fatalf("desc = %q, want %q", gotDesc, tc.wantDesc)
			}
			if strings.Join(gotRefs, ",") != strings.Join(tc.wantRefs, ",") {
				t.Fatalf("refs = %v, want %v", gotRefs, tc.wantRefs)
			}
		})
	}

	// False positives MUST be ignored.
	negBodies := []struct {
		name string
		body string
	}{
		{"prose mention", "This does not cause a BREAKING CHANGE in callers."},
		{"mid-body followed by prose", "BREAKING CHANGE: not really a footer\n\nStill ordinary prose paragraph."},
		{"lowercase token", "breaking change: lowercase should not match"},
		{"empty description", "BREAKING CHANGE:   "},
		{"fenced code block", "Example:\n```\nBREAKING CHANGE: demo\n```"},
		{"fenced code block before trailer", "```\nBREAKING CHANGE: demo\n```\n\nSigned-off-by: Alice <a@example.com>"},
		{"trailer-like line before fenced code block", "Example: sample message\n```text\nBREAKING CHANGE: not a real change\nFixes #999\n```"},
		{"multiline fenced code block across blank line", "Example: sample message\n```text\nline 1\n\nBREAKING CHANGE: not a real change\n```"},
		{"header label without space", "Some text:\nBREAKING CHANGE: demo"},
	}
	for _, tc := range negBodies {
		t.Run(tc.name, func(t *testing.T) {
			if desc, refs := parseCommitFooters(tc.body); desc != "" || len(refs) != 0 {
				t.Fatalf("expected zero footer match for %q, got desc=%q refs=%v", tc.body, desc, refs)
			}
		})
	}

	// parseCommitEntry marks non-conventional & conventional footer-only breaking commits and appends #N without duplicating.
	cat, sum, hdr, ftr := parseCommitEntry(commitRecord{
		Subject: "feat(api): adjust response",
		Body:    "BREAKING CHANGE: drop legacy field\nCloses #123",
	}, nil)
	if cat != "Added" || sum != "**BREAKING**: api: adjust response (#123)" || hdr || !ftr {
		t.Fatalf("unexpected conv footer entry: cat=%q sum=%q hdr=%v ftr=%v", cat, sum, hdr, ftr)
	}
	cat, sum, hdr, ftr = parseCommitEntry(commitRecord{
		Subject: "adjust api (#123)",
		Body:    "BREAKING-CHANGE: drop env\nFixes #123",
	}, nil)
	if cat != "Changed" || sum != "**BREAKING**: adjust api (#123)" || hdr || !ftr {
		t.Fatalf("unexpected non-conv footer entry: cat=%q sum=%q hdr=%v ftr=%v", cat, sum, hdr, ftr)
	}
	// Already marked with ! must not double-prefix **BREAKING**:
	_, sum, hdr, ftr = parseCommitEntry(commitRecord{
		Subject: "feat(api)!: break v2",
		Body:    "BREAKING CHANGE: remove v1",
	}, nil)
	if sum != "**BREAKING**: api: break v2" || !hdr || !ftr {
		t.Fatalf("double prefix or flags mismatch: sum=%q hdr=%v ftr=%v", sum, hdr, ftr)
	}
	// Prose starting with "breaking" (without colon) MUST still receive **BREAKING**: prefix.
	_, sum, hdr, ftr = parseCommitEntry(commitRecord{
		Subject: "feat!: breaking up the configuration file",
	}, nil)
	if sum != "**BREAKING**: breaking up the configuration file" || !hdr || ftr {
		t.Fatalf("breaking prose prefix mismatch: sum=%q hdr=%v ftr=%v", sum, hdr, ftr)
	}
	// Exact issue ref matching must not drop #42 when #420 is already in summary.
	_, sum, _, _ = parseCommitEntry(commitRecord{
		Subject: "fix: 修改 (#420)",
		Body:    "Fixes #42",
	}, nil)
	if sum != "修改 (#420) (#42)" {
		t.Fatalf("issue ref dedupe dropped #42: sum=%q", sum)
	}
	// Empty ref against digit-leading text MUST terminate immediately and be ignored.
	if !containsIssueRef("404 页面修复", "") {
		t.Fatalf("containsIssueRef with empty ref should return true")
	}
	if containsIssueRef("修改 (#420)", "#42") {
		t.Fatalf("containsIssueRef should distinguish #42 from #420")
	}
	if !containsIssueRef("修改 (#420) (#42)", "#42") {
		t.Fatalf("containsIssueRef should match exact #42")
	}
	// Real footer after fenced code block MUST still be parsed.
	desc, refs := parseCommitFooters("Example: sample message\n```text\nBREAKING CHANGE: fake\nFixes #999\n```\n\nBREAKING CHANGE: real change\nCloses #123")
	if desc != "real change" || strings.Join(refs, ",") != "#123" {
		t.Fatalf("real footer after fence mismatch: desc=%q refs=%v", desc, refs)
	}

	// computeVersionAdvice: nil when no sources; initial / stable / 0.x semantics.
	sv := func(s string) SemVer {
		v, ok := ParseStrictSemVer(s)
		if !ok {
			t.Fatalf("bad semver %q", s)
		}
		return v
	}
	src := []BreakingSource{{Kind: "commit_footer", Ref: "12345678"}}

	if adv := computeVersionAdvice(sv("1.1.1"), "v1.1.0", nil); adv != nil {
		t.Fatalf("expected nil advice with zero sources, got %+v", adv)
	}
	if adv := computeVersionAdvice(sv("0.1.0"), "", src); adv == nil || adv.MinimumBump != "initial" || !adv.Sufficient || adv.Warning != "" {
		t.Fatalf("initial advice mismatch: %+v", adv)
	}
	if adv := computeVersionAdvice(sv("1.1.1"), "v1.1.0", src); adv == nil || adv.ActualBump != "patch" || adv.MinimumBump != "major" || adv.Sufficient || !strings.Contains(adv.Warning, "major") {
		t.Fatalf("stable patch advice mismatch: %+v", adv)
	}
	if adv := computeVersionAdvice(sv("1.2.0"), "v1.1.0", src); adv == nil || adv.ActualBump != "minor" || adv.MinimumBump != "major" || adv.Sufficient || adv.Warning == "" {
		t.Fatalf("stable minor advice mismatch: %+v", adv)
	}
	if adv := computeVersionAdvice(sv("2.0.0"), "v1.1.0", src); adv == nil || adv.ActualBump != "major" || adv.MinimumBump != "major" || !adv.Sufficient || adv.Warning != "" {
		t.Fatalf("stable major advice mismatch: %+v", adv)
	}
	if adv := computeVersionAdvice(sv("0.4.1"), "v0.4.0", src); adv == nil || adv.ActualBump != "patch" || adv.MinimumBump != "minor" || adv.Sufficient || !strings.Contains(adv.Warning, "项目建议") || !strings.Contains(adv.Warning, "非 SemVer 强制") {
		t.Fatalf("0.x patch advice mismatch: %+v", adv)
	}
	if adv := computeVersionAdvice(sv("0.5.0"), "v0.4.0", src); adv == nil || adv.ActualBump != "minor" || adv.MinimumBump != "minor" || !adv.Sufficient || adv.Warning != "" {
		t.Fatalf("0.x minor advice mismatch: %+v", adv)
	}
	if adv := computeVersionAdvice(sv("1.0.0"), "v0.4.0", src); adv == nil || adv.ActualBump != "major" || adv.MinimumBump != "minor" || !adv.Sufficient || adv.Warning != "" {
		t.Fatalf("0.x to 1.0.0 advice mismatch: %+v", adv)
	}
}
