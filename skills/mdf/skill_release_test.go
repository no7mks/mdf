package skillassets_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	skillassets "github.com/no7mks/mdf/skills/mdf"
)

func TestReleaseNotesHTMLEmbed(t *testing.T) {
	if len(skillassets.ReleaseNotesHTML) == 0 {
		t.Fatal("ReleaseNotesHTML is empty")
	}
	if !utf8.Valid(skillassets.ReleaseNotesHTML) {
		t.Fatal("ReleaseNotesHTML is not valid UTF-8")
	}
	page := string(skillassets.ReleaseNotesHTML)
	for _, want := range []string{
		`data-theme="light"`,
		`{{MDF_PAGE_TITLE}}`,
		`<!-- {{MDF_KPI_BEGIN}} -->`,
		`<!-- {{MDF_PREREQ_SECTION_BEGIN}} -->`,
		`<!-- {{MDF_EXCLUDED_SECTION_BEGIN}} -->`,
		`<!-- {{MDF_CHECK_BEGIN}} -->`,
		`data-state="pending"`,
		`data-state="pass"`,
		`data-state="fail"`,
		`data-state="skip"`,
		`id="btn-export-md"`,
		`id="btn-theme"`,
		`id="btn-reset-qa"`,
		`@media print`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("ReleaseNotesHTML missing required marker %q", want)
		}
	}
}

func TestSkillMDSlot5UserActionableOnly(t *testing.T) {
	content := string(skillassets.SkillMD)
	begin := strings.Index(content, "<!-- SLOT:5:BEGIN -->")
	end := strings.Index(content, "<!-- SLOT:5:END -->")
	if begin < 0 || end <= begin {
		t.Fatal("SLOT:5 delimiters missing in SKILL.md")
	}
	slot5 := content[begin:end]

	for _, required := range []string{
		"## 5. 冻结切点发布与维护线（Release & Support）",
		"$mdf start release",
		"$mdf consolidate",
		"$mdf release-notes",
		"$mdf publish",
		"--support",
		"--sync-tag",
		"release-notes.json",
		"annotated SemVer tag",
		"--from-commit",
		"BREAKING CHANGE",
		"[运维]",
		"项目建议",
	} {
		if !strings.Contains(slot5, required) {
			t.Errorf("SLOT:5 missing required user instruction %q", required)
		}
	}

	for _, forbidden := range []string{
		"Step ",
		"Wave",
		"方案 A",
		"预留槽位",
		"并行锚点",
		"internal/",
		"R_sync",
		"占位",
		"Category#N",
		"audience",
	} {
		if strings.Contains(slot5, forbidden) {
			t.Errorf("SLOT:5 must not contain internal maintenance/stage text %q", forbidden)
		}
	}

	if len(skillassets.SkillMD) >= skillassets.MaxSkillMDBytes {
		t.Fatalf("len(SkillMD) = %d >= %d", len(skillassets.SkillMD), skillassets.MaxSkillMDBytes)
	}
}
