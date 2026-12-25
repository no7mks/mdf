package skillassets_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	skillassets "github.com/no7mks/mdf/skills/mdf"
)

func TestSkillCRSlotAndBudget(t *testing.T) {
	if len(skillassets.SkillMD) == 0 || len(skillassets.SkillMD) >= skillassets.MaxSkillMDBytes {
		t.Fatalf("len(SkillMD) = %d, want in (0, %d)", len(skillassets.SkillMD), skillassets.MaxSkillMDBytes)
	}
	if !utf8.Valid(skillassets.SkillMD) {
		t.Fatal("SkillMD is not valid UTF-8")
	}

	content := string(skillassets.SkillMD)
	beginMarker := "<!-- SLOT:3.2:BEGIN -->"
	endMarker := "<!-- SLOT:3.2:END -->"
	beginIdx := strings.Index(content, beginMarker)
	endIdx := strings.Index(content, endMarker)
	if beginIdx < 0 || endIdx <= beginIdx {
		t.Fatalf("SkillMD missing valid SLOT:3.2 markers (begin=%d end=%d)", beginIdx, endIdx)
	}

	slot32 := content[beginIdx+len(beginMarker) : endIdx]
	if strings.Contains(slot32, "预留子槽位") {
		t.Errorf("SLOT:3.2 still contains placeholder text")
	}

	requiredAnchors := []string{
		"### 3.2 增量对抗代码审查（code-review / cr）",
		"$mdf cr",
		"$mdf code-review",
		"--record",
		"--check",
		"code_digest",
		"base_blob",
		"review_rules",
		"hunk_index",
		"contract_edges",
		"must_fix",
		"deferred/disproved",
		"--read-only",
	}
	for _, anchor := range requiredAnchors {
		if !strings.Contains(slot32, anchor) {
			t.Errorf("SLOT:3.2 missing required anchor %q", anchor)
		}
	}

	// Verify consecutive chapter-3 headings still maintain >= 5 lines isolation gap.
	slots := []string{
		"### 3.1 确定性检查与增量验证（check / verify）",
		"### 3.2 增量对抗代码审查（code-review / cr）",
		"### 3.3 双视图增量事实审阅与更新（fact-audit / fact-update）",
	}
	lines := strings.Split(content, "\n")
	prev := -1
	for _, heading := range slots {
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
