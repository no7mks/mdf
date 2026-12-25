package skillassets_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	skillassets "github.com/no7mks/mdf/skills/mdf"
)

func TestSkillWorktreeSlotAndBudget(t *testing.T) {
	if len(skillassets.SkillMD) == 0 || len(skillassets.SkillMD) >= skillassets.MaxSkillMDBytes {
		t.Fatalf("len(SkillMD) = %d, want in (0, %d)", len(skillassets.SkillMD), skillassets.MaxSkillMDBytes)
	}
	if !utf8.Valid(skillassets.SkillMD) {
		t.Fatal("SkillMD is not valid UTF-8")
	}

	content := string(skillassets.SkillMD)
	beginMarker := "<!-- SLOT:2:BEGIN -->"
	endMarker := "<!-- SLOT:2:END -->"
	beginIdx := strings.Index(content, beginMarker)
	endIdx := strings.Index(content, endMarker)
	if beginIdx < 0 || endIdx <= beginIdx {
		t.Fatalf("SkillMD missing valid SLOT:2 markers (begin=%d end=%d)", beginIdx, endIdx)
	}

	slot2 := content[beginIdx+len(beginMarker) : endIdx]
	if strings.Contains(slot2, "预留槽位") {
		t.Errorf("SLOT:2 still contains placeholder text")
	}

	requiredAnchors := []string{
		"## 2. 本地工作区与开发实现（Worktree & Development）",
		"start",
		"to deploy",
		"design",
		"implement",
		"clarify",
		"squash",
		"dispatch_hint",
		"rebase",
		"force-push",
	}
	for _, anchor := range requiredAnchors {
		if !strings.Contains(slot2, anchor) {
			t.Errorf("SLOT:2 missing required anchor %q", anchor)
		}
	}

	// Verify consecutive headings still maintain >= 5 lines isolation gap.
	slots := []string{
		"## 1. 立项与工作项流转（Work Items & RFC）",
		"## 2. 本地工作区与开发实现（Worktree & Development）",
		"## 3. 增量验证、对抗审查与事实对齐（Verify, Review & Fact）",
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
