package skillassets_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	skillassets "github.com/no7mks/mdf/skills/mdf"
)

func TestSkillMDEmbedAndBudget(t *testing.T) {
	if skillassets.MaxSkillMDBytes != 30*1024 {
		t.Fatalf("MaxSkillMDBytes = %d, want %d", skillassets.MaxSkillMDBytes, 30*1024)
	}
	if len(skillassets.SkillMD) == 0 {
		t.Fatal("SkillMD is empty")
	}
	if len(skillassets.SkillMD) >= skillassets.MaxSkillMDBytes {
		t.Fatalf("len(SkillMD) = %d, want < %d", len(skillassets.SkillMD), skillassets.MaxSkillMDBytes)
	}
	if !utf8.Valid(skillassets.SkillMD) {
		t.Fatal("SkillMD is not valid UTF-8")
	}

	content := string(skillassets.SkillMD)
	for _, required := range []string{
		"name: mdf",
		"disable-model-invocation: true",
		"迁移排障",
		"$mdf init --from-v3",
		"[rule] path:line",
		"mdf_entry.py",
		"$mdf check --full",
		"$mdf fu",
		"upgrade --plan --version",
		"--checksums-sha256",
	} {
		if !strings.Contains(content, required) {
			t.Errorf("SkillMD missing required content %q", required)
		}
	}

	// Verify the 5 preset chapter slots and 3 chapter-3 sub-slots appear in order
	// with >= 5 lines between consecutive headings to prevent parallel merge conflicts.
	slots := []string{
		"## 1. 立项与工作项流转（Work Items & RFC）",
		"## 2. 本地工作区与开发实现（Worktree & Development）",
		"## 3. 增量验证、对抗审查与事实对齐（Verify, Review & Fact）",
		"### 3.1 确定性检查与增量验证（check / verify）",
		"### 3.2 增量对抗代码审查（code-review / cr）",
		"### 3.3 双视图增量事实审阅与更新（fact-audit / fact-update）",
		"## 4. 交付路由与收口（Routing, PR & Close-out）",
		"## 5. 冻结切点发布与维护线（Release & Support）",
	}

	lines := strings.Split(content, "\n")
	prevLine := -1
	for _, heading := range slots {
		idx := -1
		for i, line := range lines {
			if line == heading {
				idx = i
				break
			}
		}
		if idx < 0 {
			t.Fatalf("SkillMD missing required slot heading %q", heading)
		}
		if prevLine >= 0 {
			if idx <= prevLine {
				t.Fatalf("slot heading %q at line %d is not after previous line %d", heading, idx+1, prevLine+1)
			}
			// Between chapter 3 header and 3.1 intro, require >= 5 lines too for clean diff context.
			gap := idx - prevLine - 1
			if gap < 5 {
				t.Errorf("gap before %q is %d lines, want >= 5 lines for conflict isolation", heading, gap)
			}
		}
		prevLine = idx
	}

	// Verify SLOT:3 intro and SLOT:3.1 are populated with check/verify guidance and zero placeholder text.
	slot3Begin := strings.Index(content, "<!-- SLOT:3:BEGIN -->")
	slot31Begin := strings.Index(content, "<!-- SLOT:3.1:BEGIN -->")
	slot31End := strings.Index(content, "<!-- SLOT:3.1:END -->")
	if slot3Begin < 0 || slot31Begin <= slot3Begin || slot31End <= slot31Begin {
		t.Fatalf("SkillMD missing valid SLOT:3 / SLOT:3.1 markers (s3=%d s31b=%d s31e=%d)", slot3Begin, slot31Begin, slot31End)
	}
	slot3Intro := content[slot3Begin:slot31Begin]
	slot31 := content[slot31Begin:slot31End]
	for _, forbidden := range []string{"预留", "占位", "Wave", "Step ", "并行锚点", "internal/", "R_sync", "方案 A"} {
		if strings.Contains(slot3Intro, forbidden) {
			t.Errorf("SLOT:3 intro contains forbidden placeholder/internal term %q", forbidden)
		}
		if strings.Contains(slot31, forbidden) {
			t.Errorf("SLOT:3.1 contains forbidden placeholder/internal term %q", forbidden)
		}
	}
	for _, anchor := range []string{
		"$mdf check",
		"$mdf validate",
		"$mdf verify",
		"config.missing_ref",
		"dead_link",
		"changelog.invalid",
		"unowned_source",
		"undocumented_module",
		"tracks.empty",
		"orphan_fact_doc",
		"--rerun-failed",
		"--require-test",
		"extra_inputs",
	} {
		if !strings.Contains(slot31, anchor) {
			t.Errorf("SLOT:3.1 missing required anchor %q", anchor)
		}
	}
}

func TestOpenAIYAMLEmbed(t *testing.T) {
	if len(skillassets.OpenAIYAML) == 0 {
		t.Fatal("OpenAIYAML is empty")
	}
	if !utf8.Valid(skillassets.OpenAIYAML) {
		t.Fatal("OpenAIYAML is not valid UTF-8")
	}
	content := string(skillassets.OpenAIYAML)
	for _, required := range []string{
		`display_name: "MDF"`,
		`allow_implicit_invocation: false`,
		`$mdf help`,
	} {
		if !strings.Contains(content, required) {
			t.Errorf("OpenAIYAML missing %q", required)
		}
	}
}
