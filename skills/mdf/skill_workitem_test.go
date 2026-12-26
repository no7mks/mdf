package skillassets_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	skillassets "github.com/no7mks/mdf/skills/mdf"
)

func TestSkillWorkItemSlotAndBoundaries(t *testing.T) {
	if len(skillassets.SkillMD) == 0 || len(skillassets.SkillMD) >= skillassets.MaxSkillMDBytes {
		t.Fatalf("len(SkillMD) = %d, want in (0, %d)", len(skillassets.SkillMD), skillassets.MaxSkillMDBytes)
	}
	if !utf8.Valid(skillassets.SkillMD) {
		t.Fatal("SkillMD is not valid UTF-8")
	}

	content := string(skillassets.SkillMD)
	beginMarker := "<!-- SLOT:1:BEGIN -->"
	endMarker := "<!-- SLOT:1:END -->"
	beginIdx := strings.Index(content, beginMarker)
	endIdx := strings.Index(content, endMarker)
	if beginIdx < 0 || endIdx <= beginIdx {
		t.Fatalf("SkillMD missing valid SLOT:1 markers (begin=%d end=%d)", beginIdx, endIdx)
	}

	intro := content[:beginIdx]
	slot1 := content[beginIdx+len(beginMarker) : endIdx]

	// Must remove skeleton phase wording from intro and placeholder/internal terms from SLOT:1.
	if strings.Contains(intro, "骨架阶段") {
		t.Errorf("SKILL.md intro still contains removed skeleton wording '骨架阶段'")
	}
	for _, forbidden := range []string{
		"预留槽位",
		"占位",
		"待实现",
		"Step 5A",
		"Step 6A",
		"Wave",
		"internal/workitem",
		"WorkItemClient",
	} {
		if strings.Contains(slot1, forbidden) {
			t.Errorf("SLOT:1 contains forbidden maintenance/internal wording %q", forbidden)
		}
	}

	requiredAnchors := []string{
		"## 1. 立项与工作项流转（Work Items & RFC）",
		"[Jot]",
		"[Bug]",
		"[RFC v1]",
		"[FINAL]",
		"Todo",
		"Backlog",
		"$mdf jot",
		"jot promote",
		"jots/<repo-id>.md",
		"$mdf rfc",
		"prp review",
		"--record-review",
		"--publish-round",
		"--finalize",
		"--owner-confirmed",
		"$mdf tree",
		"prp tree",
		"next?",
		"$mdf fix",
		"Regression:",
		"--require-test",
		"no_regression_test_declared",
		"support/<M.m>",
		"--partial",
		"$mdf close-out",
		"glab",
		"GITLAB_HOST",
		"--method merge|squash",
		"feishu_space_uri",
		"MDF_FEISHU_CONNECTOR",
		"$mdf jot --local",
		"$mdf tree --offline",
	}
	for _, anchor := range requiredAnchors {
		if !strings.Contains(slot1, anchor) {
			t.Errorf("SLOT:1 missing required user-facing anchor %q", anchor)
		}
	}
}
