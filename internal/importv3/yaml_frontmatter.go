package importv3

import (
	"bytes"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/factindex"
)

// splitFrontmatter separates leading YAML frontmatter from raw Markdown body bytes, preserving exact body bytes.
func splitFrontmatter(data []byte) (fmRaw, body []byte, hasFM bool, nl, endDelim string) {
	nl = "\n"
	if bytes.Contains(data, []byte("\r\n")) {
		nl = "\r\n"
	}
	firstLineEnd := bytes.IndexByte(data, '\n')
	if firstLineEnd < 0 || !bytes.Equal(bytes.TrimSuffix(data[:firstLineEnd], []byte("\r")), []byte("---")) {
		return nil, data, false, nl, ""
	}
	for pos := firstLineEnd + 1; pos <= len(data); {
		lineEnd := bytes.IndexByte(data[pos:], '\n')
		nextPos := len(data)
		line := data[pos:]
		if lineEnd >= 0 {
			line = data[pos : pos+lineEnd]
			nextPos = pos + lineEnd + 1
		}
		trimmed := bytes.TrimSuffix(line, []byte("\r"))
		if bytes.Equal(trimmed, []byte("---")) || bytes.Equal(trimmed, []byte("...")) {
			return data[firstLineEnd+1 : pos], data[nextPos:], true, nl, string(trimmed)
		}
		if lineEnd < 0 {
			break
		}
		pos = nextPos
	}
	return nil, data, false, nl, ""
}

// escapeTracksLiteralPath escapes literal '[' to '[[]' for factindex glob matching
// so dynamic-route filenames like src/routes/[id].ts match only themselves.
func escapeTracksLiteralPath(p string) string {
	return strings.ReplaceAll(p, "[", "[[]")
}

// injectTracksFrontmatter incrementally appends a top-level `tracks:` list to a Markdown document's
// frontmatter while keeping all existing frontmatter fields and body bytes 100% untouched.
func injectTracksFrontmatter(docPath string, data []byte, tracks []string) ([]byte, bool) {
	if len(tracks) == 0 {
		return data, false
	}
	pm := factindex.ParseMarkdown(docPath, data)
	if pm.FrontmatterErr != "" || pm.HasTracks {
		return data, false
	}
	fmRaw, body, hasFM, nl, endDelim := splitFrontmatter(data)
	if !hasFM {
		return data, false
	}
	var buf bytes.Buffer
	buf.WriteString("---" + nl)
	buf.Write(fmRaw)
	if len(fmRaw) > 0 && fmRaw[len(fmRaw)-1] != '\n' {
		buf.WriteString(nl)
	}
	buf.WriteString("tracks:" + nl)
	for _, p := range tracks {
		buf.WriteString("  - " + strconv.Quote(escapeTracksLiteralPath(p)) + nl)
	}
	buf.WriteString(endDelim + nl)
	buf.Write(body)
	return buf.Bytes(), true
}

const (
	agentsBlockBegin = "<!-- MDF:BEGIN -->"
	agentsBlockEnd   = "<!-- MDF:END -->"
)

func renderV4AgentsManagedBlock(nl string) string {
	return strings.Join([]string{
		agentsBlockBegin,
		"",
		"## Mars Development Flow (MDF v4)",
		"",
		"- 通过本仓受管入口调用 MDF：`sh .agents/skills/mdf/boot.sh <cmd>`，或使用全局 `mdf` CLI；运行 `mdf help` 查看可用命令。",
		"- 事实页（`docs/system/**`、`docs/user-guide/**`）描述当前检出版本的可观察契约；一条契约只住一页，修改行为时同步核对源码与事实页。",
		"- 交付前按 `trunk` 主干流执行 `mdf status`、`mdf verify`、`mdf cr`、`mdf fa` 与 `mdf check`；需要变更记录时通过 `mdf consolidate` 维护 `changes/unreleased/<slug>.md`。",
		"- 临时文件与报告放入 `.mdf/tmp/` 或 `.test-reports/`（确保根 `.gitignore` 含 `/.mdf/tmp/` 与 `/.test-reports/`），不提交临时产物；失败先读已有日志与报告。",
		"- 沟通工作项时使用完整引用（如 `#42` 或平台短码）；历史 `docs/proposals/**`、`docs/bugs/**` 与 `docs/JOTS.md` 仅作归档参考。",
		"",
		agentsBlockEnd,
	}, nl)
}

// replaceAgentsManagedBlock idempotently replaces the unique <!-- MDF:BEGIN --> ... <!-- MDF:END --> block
// in AGENTS.md while preserving all outside content byte-for-byte.
func replaceAgentsManagedBlock(data []byte) ([]byte, bool, error) {
	text := string(data)
	beginCount, endCount := strings.Count(text, agentsBlockBegin), strings.Count(text, agentsBlockEnd)
	if beginCount == 0 && endCount == 0 {
		return data, false, nil
	}
	if beginCount != 1 || endCount != 1 {
		return nil, false, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("AGENTS.md has malformed MDF managed block markers (begin=%d, end=%d)", beginCount, endCount))
	}
	beginIdx, endIdx := strings.Index(text, agentsBlockBegin), strings.Index(text, agentsBlockEnd)
	if endIdx < beginIdx {
		return nil, false, errcode.New(errcode.ErrConfigInvalid, "AGENTS.md has inverted MDF managed block markers (MDF:END before MDF:BEGIN)")
	}
	nl := "\n"
	if strings.Contains(text, "\r\n") {
		nl = "\r\n"
	}
	updated := text[:beginIdx] + renderV4AgentsManagedBlock(nl) + text[endIdx+len(agentsBlockEnd):]
	if updated == text {
		return data, false, nil
	}
	return []byte(updated), true, nil
}

// renderV4Config renders a deterministic, ParseRepoConfigBytes-validated unpinned .mdf/config.yaml.
func renderV4Config(cfg config.RepoConfig) ([]byte, error) {
	var b strings.Builder
	writeStr := func(indent, key, val string) {
		b.WriteString(indent + key + ": " + formatYAMLScalar(val) + "\n")
	}
	writeList := func(indent, key string, items []string) {
		if len(items) == 0 {
			return
		}
		b.WriteString(indent + key + ":\n")
		for _, it := range items {
			b.WriteString(indent + "  - " + formatYAMLScalar(it) + "\n")
		}
	}

	writeStr("", "trunk", cfg.Trunk)
	writeStr("", "merge_mode", cfg.MergeMode)
	if cfg.FeishuSpaceURI != "" {
		writeStr("", "feishu_space_uri", cfg.FeishuSpaceURI)
	}
	writeList("", "source_roots", cfg.SourceRoots)
	writeList("", "fact_roots", cfg.FactRoots)
	writeList("", "contracts", cfg.Contracts)
	writeList("", "design_rules", cfg.DesignRules)
	writeList("", "review_rules", cfg.ReviewRules)
	writeList("", "disposable_ignored", cfg.DisposableIgnored)
	if !cfg.Hooks.IsEmpty() {
		b.WriteString("hooks:\n")
		if cfg.Hooks.PostStart != "" {
			writeStr("  ", "post_start", cfg.Hooks.PostStart)
		}
		if cfg.Hooks.PreFinish != "" {
			writeStr("  ", "pre_finish", cfg.Hooks.PreFinish)
		}
	}

	writeFloatMap := func(indent, key string, m map[string]float64) {
		if len(m) == 0 {
			return
		}
		b.WriteString(indent + key + ":\n")
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "%s  %s: %s\n", indent, formatYAMLScalar(k), strconv.FormatFloat(m[k], 'f', -1, 64))
		}
	}

	if !cfg.Verification.IsEmpty() {
		rv := cfg.Verification
		b.WriteString("verification:\n")
		if rv.LintCmd != "" {
			writeStr("  ", "lint_cmd", rv.LintCmd)
		}
		if rv.BuildCmd != "" {
			writeStr("  ", "build_cmd", rv.BuildCmd)
		}
		if rv.TestCmd != "" {
			writeStr("  ", "test_cmd", rv.TestCmd)
		}
		if rv.CoverageCmd != "" {
			writeStr("  ", "coverage_cmd", rv.CoverageCmd)
		}
		if rv.CoverageMin > 0 {
			fmt.Fprintf(&b, "  coverage_min: %s\n", strconv.FormatFloat(rv.CoverageMin, 'f', -1, 64))
		}
		writeFloatMap("  ", "coverage_targets", rv.CoverageTargets)
		if rv.ExternalState {
			b.WriteString("  external_state: true\n")
		}
		if rv.Release != nil && !rv.Release.IsEmpty() {
			rr := rv.Release
			b.WriteString("  release:\n")
			if rr.TestCmd != "" {
				writeStr("    ", "test_cmd", rr.TestCmd)
			}
			if rr.CoverageCmd != "" {
				writeStr("    ", "coverage_cmd", rr.CoverageCmd)
			}
			if rr.CoverageMin > 0 {
				fmt.Fprintf(&b, "    coverage_min: %s\n", strconv.FormatFloat(rr.CoverageMin, 'f', -1, 64))
			}
			writeFloatMap("    ", "coverage_targets", rr.CoverageTargets)
			writeList("    ", "extra_inputs", rr.ExtraInputs)
			if rr.ExternalState {
				b.WriteString("    external_state: true\n")
			}
			writeList("    ", "manual", rr.Manual)
		}
	}

	if len(cfg.Modules) > 0 {
		b.WriteString("modules:\n")
		names := make([]string, 0, len(cfg.Modules))
		for name := range cfg.Modules {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			mc := cfg.Modules[name]
			b.WriteString("  " + name + ":\n")
			if len(mc.Paths) > 1 {
				writeList("    ", "paths", mc.Paths)
			} else {
				writeStr("    ", "path", mc.Path)
			}
			writeList("    ", "depends_on", mc.DependsOn)
			writeList("    ", "extra_inputs", mc.ExtraInputs)
			if mc.TestCmd != "" {
				writeStr("    ", "test_cmd", mc.TestCmd)
			}
			if mc.LintCmd != "" {
				writeStr("    ", "lint_cmd", mc.LintCmd)
			}
			if mc.BuildCmd != "" {
				writeStr("    ", "build_cmd", mc.BuildCmd)
			}
			if mc.CoverageCmd != "" {
				writeStr("    ", "coverage_cmd", mc.CoverageCmd)
			}
			if mc.CoverageMin > 0 {
				fmt.Fprintf(&b, "    coverage_min: %s\n", strconv.FormatFloat(mc.CoverageMin, 'f', -1, 64))
			}
			writeFloatMap("    ", "coverage_targets", mc.CoverageTargets)
			if mc.DocsNone {
				b.WriteString("    docs: none\n")
			} else {
				writeList("    ", "docs", mc.Docs)
			}
			if mc.Parallel {
				b.WriteString("    parallel: true\n")
			}
			if mc.ExternalState {
				b.WriteString("    external_state: true\n")
			}
			if mc.Release != nil && !mc.Release.IsEmpty() {
				mr := mc.Release
				b.WriteString("    release:\n")
				if mr.TestCmd != "" {
					writeStr("      ", "test_cmd", mr.TestCmd)
				}
				if mr.CoverageCmd != "" {
					writeStr("      ", "coverage_cmd", mr.CoverageCmd)
				}
				if mr.CoverageMin > 0 {
					fmt.Fprintf(&b, "      coverage_min: %s\n", strconv.FormatFloat(mr.CoverageMin, 'f', -1, 64))
				}
				writeFloatMap("      ", "coverage_targets", mr.CoverageTargets)
				writeList("      ", "extra_inputs", mr.ExtraInputs)
				if mr.ExternalState {
					b.WriteString("      external_state: true\n")
				}
				if mr.Parallel {
					b.WriteString("      parallel: true\n")
				}
			}
		}
	}

	out := []byte(b.String())
	if _, err := config.ParseRepoConfigBytes(out); err != nil {
		return nil, err
	}
	return out, nil
}

func formatYAMLScalar(s string) string {
	if s == "" {
		return `""`
	}
	if strings.ContainsAny(s, " \t:#\"'[]{},"+"\r\n") ||
		s == "true" || s == "false" || s == "null" || s == "~" || s == "none" ||
		strings.HasPrefix(s, "-") || strings.HasPrefix(s, ".") {
		return strconv.Quote(s)
	}
	return s
}

// stripConfigPinLines removes top-level mdf_version and mdf_checksums_sha256 lines
// for conservative comparison against v3-derived unpinned config bytes.
func stripConfigPinLines(data []byte) []byte {
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.HasPrefix(line, "mdf_version:") || strings.HasPrefix(line, "mdf_checksums_sha256:") {
			continue
		}
		out = append(out, line)
	}
	return []byte(strings.Join(out, "\n"))
}
