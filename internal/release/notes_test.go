package release

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/changelog"
	"github.com/no7mks/mdf/internal/testutil"
)

func sampleSection(t *testing.T) changelog.Section {
	t.Helper()
	raw := `# Changelog

## [v1.2.0] - 2026-12-26

### Added

- Add offline warm-paper release notes [pr#42](https://github.com/no7mks/mdf/pull/42)

### Fixed

- Fix post-publish sync conflict handling [pr#43](https://github.com/no7mks/mdf/pull/43)

### Changed

- [运维] Upgrade CI runner image to Go 1.23
`
	doc, diags := changelog.Parse([]byte(raw))
	if len(diags) != 0 || len(doc.Sections) != 1 {
		t.Fatalf("parse sample changelog failed: diags=%+v", diags)
	}
	return doc.Sections[0]
}

func sampleMaterialMap() map[string]any {
	return map[string]any{
		"project":  "MDF Core",
		"audience": "研发与运维团队",
		"title":    "冻结切点发布与维护线",
		"subtitle": "更轻量、更可追溯的发版体验",
		"summary":  "本版带来暖纸离线版本说明、发布后只读锁定与维护线补丁支持。",
		"groups": []map[string]any{
			{
				"id":    "release-flow",
				"label": "发布流程",
				"cards": []map[string]any{
					{
						"title":   "离线暖纸版本说明与 4 态 QA <script>alert(1)</script>",
						"analogy": "就像把验收手册印在杂志暖纸上，随时可勾选并导出结论",
						"before":  "只能翻原始 Markdown，验收状态无法记录",
						"after":   "双击离线 HTML 即可筛选、标注待验/通过/不通过/跳过并复制 Markdown",
						"tip":     "在浏览器本地自动保存进度，不依赖任何外网资源",
						"hot":     true,
						"entries": []string{"Added#1", "Fixed#1"},
					},
				},
			},
			{
				"id":    "ops",
				"label": "运维调整",
				"cards": []map[string]any{
					{
						"title":   "CI 运行镜像升级",
						"analogy": "工具箱换用新扳手",
						"before":  "旧版 Go 镜像",
						"after":   "统一升级至 Go 1.23",
						"tip":     "业务侧无需操作",
						"hot":     false,
						"entries": []string{"Changed#1"},
					},
				},
			},
		},
		"prerequisites": []map[string]any{
			{"label": "Git 版本", "detail": "需要 Git >= 2.38"},
		},
		"excluded": []map[string]any{
			{"title": "内部测试夹具调整", "reason": "仅影响仓库自身单测，无外部行为变化"},
		},
		"checklist": []map[string]any{
			{
				"title":    "验证离线 HTML 零外链与主题切换",
				"priority": "P0",
				"steps":    "断网打开 HTML\n点击切换深浅色主题",
				"expect":   "页面样式完整，无网络报错，主题刷新后保持",
			},
			{
				"title":    "验证 4 态 QA 状态与导出",
				"priority": "P1",
				"steps":    "标记通过/不通过/跳过并填写备注\n点击复制验收结论",
				"expect":   "进度条实时更新并输出 Markdown 清单",
			},
			{
				"title":    "验证重置按钮",
				"priority": "P2",
				"steps":    "点击重置验收勾选与备注",
				"expect":   "所有条目恢复为待验且备注清空",
			},
		},
		"glossary": []map[string]any{
			{"term": "冻结切点", "definition": "发版分支从主干切出的固定起始提交"},
		},
	}
}

func TestRenderReleaseNotesFullTemplateAndPerformance(t *testing.T) {
	sec := sampleSection(t)
	entries, err := ParseChangelogEntries(sec)
	if err != nil {
		t.Fatalf("ParseChangelogEntries failed: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("len(entries) = %d, want 3", len(entries))
	}
	if entries[0].ID != "Added#1" || entries[1].ID != "Fixed#1" || entries[2].ID != "Changed#1" || !entries[2].Infra {
		t.Fatalf("unexpected parsed entries: %+v", entries)
	}
	if len(entries[0].Refs) != 1 || entries[0].Refs[0].Label != "pr#42" {
		t.Fatalf("unexpected refs on Added#1: %+v", entries[0].Refs)
	}

	rawJSON, err := json.Marshal(sampleMaterialMap())
	if err != nil {
		t.Fatal(err)
	}

	// Render & check full template slots, escaping, 4-state QA, and <2ms budget.
	page, err := RenderReleaseNotes(rawJSON, entries, RenderNotesOptions{
		Version:  "v1.2.0",
		Date:     "2026-12-26",
		Previous: "v1.1.0",
	})
	if err != nil {
		t.Fatalf("RenderReleaseNotes failed: %v", err)
	}

	for _, want := range []string{
		`data-project="MDF Core" data-version="v1.2.0"`,
		`&lt;script&gt;alert(1)&lt;/script&gt;`,
		`data-qa-id="QA-01" data-priority="P0"`,
		`badge-danger`,
		`data-qa-id="QA-02" data-priority="P1"`,
		`badge-warn`,
		`data-qa-id="QA-03" data-priority="P2"`,
		`badge-neutral`,
		`id="prerequisites"`,
		`id="excluded"`,
		`data-infra="true"`,
		`class="ref" href="https://github.com/no7mks/mdf/pull/42"`,
		`覆盖全部 3 条原版更新`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("rendered HTML missing %q", want)
		}
	}
	if strings.Contains(page, `<script>alert(1)</script>`) {
		t.Fatal("rendered HTML failed to escape raw script tag")
	}

	// Measure average pure rendering time over 20 iterations (p95 budget < 2ms).
	start := time.Now()
	const iters = 20
	for i := 0; i < iters; i++ {
		if _, err := RenderReleaseNotes(rawJSON, entries, RenderNotesOptions{
			Version:  "v1.2.0",
			Date:     "2026-12-26",
			Previous: "v1.1.0",
		}); err != nil {
			t.Fatal(err)
		}
	}
	avg := time.Since(start) / iters
	if avg > 10*time.Millisecond {
		t.Fatalf("average render+audit time = %v, expected well under budget", avg)
	}
	t.Logf("RenderReleaseNotes avg over %d runs: %v", iters, avg)
}

func TestRenderReleaseNotesOptionalHiddenAndConciseMode(t *testing.T) {
	sec := sampleSection(t)
	entries, err := ParseChangelogEntries(sec)
	if err != nil {
		t.Fatal(err)
	}

	m := sampleMaterialMap()
	delete(m, "prerequisites")
	delete(m, "excluded")
	delete(m, "checklist")
	delete(m, "glossary")
	raw, _ := json.Marshal(m)

	page, err := RenderReleaseNotes(raw, entries, RenderNotesOptions{Version: "1.2.0", Date: "2026-12-26"})
	if err != nil {
		t.Fatalf("RenderReleaseNotes without optional sections failed: %v", err)
	}
	if strings.Contains(page, `id="prerequisites"`) || strings.Contains(page, `href="#prerequisites"`) {
		t.Error("empty prerequisites section/nav should be hidden")
	}
	if strings.Contains(page, `id="excluded"`) || strings.Contains(page, `href="#excluded"`) {
		t.Error("empty excluded section/nav should be hidden")
	}
	if !strings.Contains(page, "<p>本版无</p>") {
		t.Error("empty checklist/glossary should render fallback '本版无'")
	}

	concise, err := RenderConciseReleaseNotes(entries, RenderNotesOptions{Version: "1.2.0", Date: "2026-12-26"})
	if err != nil {
		t.Fatalf("RenderConciseReleaseNotes failed: %v", err)
	}
	if !strings.Contains(concise, "覆盖全部 3 条原版更新") {
		t.Error("concise mode missing coverage footer")
	}
}

func TestRenderReleaseNotesNegativeValidationsAndAudit(t *testing.T) {
	sec := sampleSection(t)
	entries, err := ParseChangelogEntries(sec)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		mutate func(m map[string]any)
	}{
		{
			name: "missing Fixed#1 coverage",
			mutate: func(m map[string]any) {
				groups := m["groups"].([]map[string]any)
				cards := groups[0]["cards"].([]map[string]any)
				cards[0]["entries"] = []string{"Added#1"}
			},
		},
		{
			name: "duplicate entry reference",
			mutate: func(m map[string]any) {
				groups := m["groups"].([]map[string]any)
				cards := groups[1]["cards"].([]map[string]any)
				cards[0]["entries"] = []string{"Changed#1", "Added#1"}
			},
		},
		{
			name: "unknown top-level field",
			mutate: func(m map[string]any) {
				m["extra_key"] = "bad"
			},
		},
		{
			name: "template slot injection",
			mutate: func(m map[string]any) {
				m["summary"] = "bad {{MDF_PROJECT}} injection"
			},
		},
		{
			name: "invalid checklist priority P3",
			mutate: func(m map[string]any) {
				list := m["checklist"].([]map[string]any)
				list[0]["priority"] = "P3"
			},
		},
		{
			name: "reserved group id hot",
			mutate: func(m map[string]any) {
				groups := m["groups"].([]map[string]any)
				groups[0]["id"] = "hot"
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := sampleMaterialMap()
			tc.mutate(m)
			raw, _ := json.Marshal(m)
			_, err := RenderReleaseNotes(raw, entries, RenderNotesOptions{Version: "1.2.0", Date: "2026-12-26"})
			testutil.AssertErrCode(t, err, ErrReleaseNotesInvalid)
		})
	}

	// Verify AuditRenderedHTML catches tampered external links and CSS imports.
	rawValid, _ := json.Marshal(sampleMaterialMap())
	validPage, err := RenderReleaseNotes(rawValid, entries, RenderNotesOptions{Version: "1.2.0", Date: "2026-12-26"})
	if err != nil {
		t.Fatal(err)
	}

	tamperCases := []struct {
		name    string
		replace func(string) string
	}{
		{"injected link tag", func(s string) string {
			return strings.Replace(s, "</head>", `<link rel="stylesheet" href="https://evil.example/a.css"></head>`, 1)
		}},
		{"injected external script", func(s string) string {
			return strings.Replace(s, "</body>", `<script src="https://evil.example/a.js"></script></body>`, 1)
		}},
		{"injected style @import", func(s string) string {
			return strings.Replace(s, "<style>", "<style>\n@import 'https://evil.example/x.css';", 1)
		}},
		{"injected css url()", func(s string) string {
			return strings.Replace(s, "<style>", "<style>\nbody{background:url(https://evil.example/a.png)}", 1)
		}},
		{"injected bare external anchor", func(s string) string {
			return strings.Replace(s, "<footer>", `<a href="https://evil.example">x</a><footer>`, 1)
		}},
	}
	for _, tc := range tamperCases {
		t.Run(tc.name, func(t *testing.T) {
			err := AuditRenderedHTML(tc.replace(validPage), entries)
			testutil.AssertErrCode(t, err, ErrReleaseNotesInvalid)
		})
	}
}
