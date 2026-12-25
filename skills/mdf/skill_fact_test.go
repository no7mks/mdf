package skillassets_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	skillassets "github.com/no7mks/mdf/skills/mdf"
)

func TestSkillFactSlotAndBudget(t *testing.T) {
	if len(skillassets.SkillMD) == 0 || len(skillassets.SkillMD) >= skillassets.MaxSkillMDBytes {
		t.Fatalf("len(SkillMD) = %d, want in (0, %d)", len(skillassets.SkillMD), skillassets.MaxSkillMDBytes)
	}
	if !utf8.Valid(skillassets.SkillMD) {
		t.Fatal("SkillMD is not valid UTF-8")
	}

	content := string(skillassets.SkillMD)
	beginMarker := "<!-- SLOT:3.3:BEGIN -->"
	endMarker := "<!-- SLOT:3.3:END -->"
	beginIdx := strings.Index(content, beginMarker)
	endIdx := strings.Index(content, endMarker)
	if beginIdx < 0 || endIdx <= beginIdx {
		t.Fatalf("SkillMD missing valid SLOT:3.3 markers (begin=%d end=%d)", beginIdx, endIdx)
	}

	slot33 := content[beginIdx+len(beginMarker) : endIdx]
	if strings.Contains(slot33, "预留子槽位") {
		t.Errorf("SLOT:3.3 still contains placeholder text")
	}

	requiredAnchors := []string{
		"### 3.3 双视图增量事实审阅与更新（fact-audit / fact-update）",
		"$mdf fa",
		"$mdf fact-audit",
		"$mdf fu",
		"$mdf fact-update",
		"$mdf consolidate",
		"--record-clean",
		"--quick",
		"--verify",
		"--close",
		"DELETED_SURFACE",
		"ERR_FACT_FAILED",
		"fact_digest",
		"changes/unreleased/<slug>.md",
	}
	for _, anchor := range requiredAnchors {
		if !strings.Contains(slot33, anchor) {
			t.Errorf("SLOT:3.3 missing required anchor %q", anchor)
		}
	}

	// Verify consecutive chapter-3 headings and chapter-4 heading maintain >= 5 lines isolation gap.
	headings := []string{
		"### 3.1 确定性检查与增量验证（check / verify）",
		"### 3.2 增量对抗代码审查（code-review / cr）",
		"### 3.3 双视图增量事实审阅与更新（fact-audit / fact-update）",
		"## 4. 交付路由与收口（Routing, PR & Close-out）",
	}
	lines := strings.Split(content, "\n")
	prev := -1
	for _, heading := range headings {
		idx := -1
		for i, line := range lines {
			if line == heading {
				idx = i
				break
			}
		}
		if idx < 0 {
			t.Fatalf("missing heading %q", heading)
		}
		if prev >= 0 && idx-prev-1 < 5 {
			t.Errorf("gap before %q is %d lines, want >= 5", heading, idx-prev-1)
		}
		prev = idx
	}
}
