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

type yKind int

const (
	yScalar yKind = iota
	yMap
	ySeq
)

type yNode struct {
	kind   yKind
	line   int
	scalar string
	quoted bool
	keys   []string
	fields map[string]*yNode
	items  []*yNode
}

type yLine struct {
	num    int
	indent int
	text   string
	raw    string
}

// scanOutsideQuotes walks s, invoking fn(i, s[i]) only for characters outside single/double quotes.
// Returning true from fn stops scanning early. Returns an error on unclosed quotes.
func scanOutsideQuotes(s string, lineNum int, fn func(i int, ch byte) bool) error {
	inSingle, inDouble, escaped := false, false, false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inDouble {
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
				} else {
					inSingle = false
				}
			}
			continue
		}
		if ch == '"' {
			inDouble = true
			continue
		}
		if ch == '\'' {
			inSingle = true
			continue
		}
		if fn(i, ch) {
			return nil
		}
	}
	if inSingle || inDouble {
		return errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unclosed quote", lineNum))
	}
	return nil
}

func parseV3YAML(data []byte) (*yNode, error) {
	rawLines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	lines := make([]yLine, 0, len(rawLines))
	for i, raw := range rawLines {
		lineNum := i + 1
		indent := 0
		for indent < len(raw) && raw[indent] == ' ' {
			indent++
		}
		if indent < len(raw) && raw[indent] == '\t' {
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: tab indentation is not allowed", lineNum))
		}
		trimmed := raw[indent:]
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || trimmed == "---" || trimmed == "..." {
			continue
		}
		lines = append(lines, yLine{num: lineNum, indent: indent, text: trimmed, raw: raw})
	}
	if len(lines) == 0 {
		return &yNode{kind: yMap, line: 1, fields: make(map[string]*yNode)}, nil
	}
	node, _, err := parseYBlock(lines, 0, lines[0].indent)
	return node, err
}

func stripYComment(s string, lineNum int) (string, error) {
	cut := len(s)
	err := scanOutsideQuotes(s, lineNum, func(i int, ch byte) bool {
		if ch == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			cut = i
			return true
		}
		return false
	})
	if err != nil {
		return "", err
	}
	return strings.TrimRight(s[:cut], " \t"), nil
}

func parseYBlock(lines []yLine, idx, baseIndent int) (*yNode, int, error) {
	if lines[idx].text == "-" || strings.HasPrefix(lines[idx].text, "- ") {
		return parseYSeq(lines, idx, baseIndent)
	}
	return parseYMap(lines, idx, baseIndent)
}

func parseYSeq(lines []yLine, idx, baseIndent int) (*yNode, int, error) {
	seq := &yNode{kind: ySeq, line: lines[idx].num}
	for idx < len(lines) && lines[idx].indent >= baseIndent {
		ln := lines[idx]
		if ln.indent > baseIndent {
			return nil, idx, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unexpected sequence indentation", ln.num))
		}
		if ln.text != "-" && !strings.HasPrefix(ln.text, "- ") {
			break
		}
		rest := strings.TrimSpace(strings.TrimPrefix(ln.text, "-"))
		if rest == "" {
			idx++
			if idx < len(lines) && lines[idx].indent > baseIndent {
				child, next, err := parseYBlock(lines, idx, lines[idx].indent)
				if err != nil {
					return nil, idx, err
				}
				seq.items = append(seq.items, child)
				idx = next
			}
			continue
		}
		cleanRest, err := stripYComment(rest, ln.num)
		if err != nil {
			return nil, idx, err
		}
		if key, val, isKV := splitYKeyValue(cleanRest); isKV {
			m := &yNode{kind: yMap, line: ln.num, fields: make(map[string]*yNode)}
			valNode, nextIdx, err := parseYValue(lines, idx, ln.indent+2, val, ln.num)
			if err != nil {
				return nil, idx, err
			}
			m.keys = append(m.keys, key)
			m.fields[key] = valNode
			idx = nextIdx
			if idx < len(lines) && lines[idx].indent > baseIndent {
				more, next2, err := parseYMap(lines, idx, lines[idx].indent)
				if err != nil {
					return nil, idx, err
				}
				for _, mk := range more.keys {
					if _, dup := m.fields[mk]; !dup {
						m.keys = append(m.keys, mk)
					}
					m.fields[mk] = more.fields[mk]
				}
				idx = next2
			}
			seq.items = append(seq.items, m)
			continue
		}
		valNode, err := parseYInlineValue(cleanRest, ln.num)
		if err != nil {
			return nil, idx, err
		}
		seq.items = append(seq.items, valNode)
		idx++
	}
	return seq, idx, nil
}

func parseYMap(lines []yLine, idx, baseIndent int) (*yNode, int, error) {
	m := &yNode{kind: yMap, line: lines[idx].num, fields: make(map[string]*yNode)}
	for idx < len(lines) && lines[idx].indent >= baseIndent {
		ln := lines[idx]
		if ln.indent > baseIndent {
			return nil, idx, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unexpected mapping indentation", ln.num))
		}
		if ln.text == "-" || strings.HasPrefix(ln.text, "- ") {
			break
		}
		clean, err := stripYComment(ln.text, ln.num)
		if err != nil {
			return nil, idx, err
		}
		key, val, ok := splitYKeyValue(clean)
		if !ok {
			return nil, idx, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: expected 'key: value', got %q", ln.num, ln.text))
		}
		valNode, nextIdx, err := parseYValue(lines, idx, baseIndent, val, ln.num)
		if err != nil {
			return nil, idx, err
		}
		if _, dup := m.fields[key]; !dup {
			m.keys = append(m.keys, key)
		}
		m.fields[key] = valNode
		idx = nextIdx
	}
	return m, idx, nil
}

func parseYValue(lines []yLine, idx, parentIndent int, rawVal string, lineNum int) (*yNode, int, error) {
	val := strings.TrimSpace(rawVal)
	if val == "" {
		next := idx + 1
		if next < len(lines) && lines[next].indent > parentIndent {
			return parseYBlock(lines, next, lines[next].indent)
		}
		return &yNode{kind: yScalar, line: lineNum}, next, nil
	}
	if val == "|" || val == "|-" || val == ">" || val == ">-" {
		sep := "\n"
		if strings.HasPrefix(val, ">") {
			sep = " "
		}
		next := idx + 1
		var blockLines []string
		blockIndent := -1
		for next < len(lines) && lines[next].indent > parentIndent {
			if blockIndent < 0 {
				blockIndent = lines[next].indent
			}
			cut := min(blockIndent, len(lines[next].raw))
			blockLines = append(blockLines, strings.TrimRight(lines[next].raw[cut:], " \t"))
			next++
		}
		return &yNode{kind: yScalar, line: lineNum, scalar: strings.Join(blockLines, sep), quoted: true}, next, nil
	}
	node, err := parseYInlineValue(val, lineNum)
	if err != nil {
		return nil, idx, err
	}
	return node, idx + 1, nil
}

func splitYKeyValue(s string) (key, val string, ok bool) {
	colon := -1
	_ = scanOutsideQuotes(s, 0, func(i int, ch byte) bool {
		if ch == ':' && (i+1 == len(s) || s[i+1] == ' ' || s[i+1] == '\t') {
			colon = i
			return true
		}
		return false
	})
	if colon <= 0 {
		return "", "", false
	}
	k := strings.TrimSpace(s[:colon])
	if k == "" {
		return "", "", false
	}
	uk, _ := unquoteYScalar(k)
	return uk, strings.TrimSpace(s[colon+1:]), true
}

func parseYInlineValue(val string, lineNum int) (*yNode, error) {
	if strings.HasPrefix(val, "[") {
		if !strings.HasSuffix(val, "]") {
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unclosed flow sequence %q", lineNum, val))
		}
		seq := &yNode{kind: ySeq, line: lineNum}
		inner := strings.TrimSpace(val[1 : len(val)-1])
		if inner == "" {
			return seq, nil
		}
		parts, err := splitFlowItems(inner, lineNum)
		if err != nil {
			return nil, err
		}
		for _, p := range parts {
			item, err := parseYInlineValue(strings.TrimSpace(p), lineNum)
			if err != nil {
				return nil, err
			}
			seq.items = append(seq.items, item)
		}
		return seq, nil
	}
	if strings.HasPrefix(val, "{") {
		if !strings.HasSuffix(val, "}") {
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unclosed flow mapping %q", lineNum, val))
		}
		m := &yNode{kind: yMap, line: lineNum, fields: make(map[string]*yNode)}
		inner := strings.TrimSpace(val[1 : len(val)-1])
		if inner == "" {
			return m, nil
		}
		parts, err := splitFlowItems(inner, lineNum)
		if err != nil {
			return nil, err
		}
		for _, p := range parts {
			k, v, ok := splitYKeyValue(strings.TrimSpace(p))
			if !ok {
				return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: invalid flow mapping entry %q", lineNum, p))
			}
			vn, err := parseYInlineValue(v, lineNum)
			if err != nil {
				return nil, err
			}
			if _, dup := m.fields[k]; !dup {
				m.keys = append(m.keys, k)
			}
			m.fields[k] = vn
		}
		return m, nil
	}
	s, q := unquoteYScalar(val)
	if !q && (s == "null" || s == "~") {
		s = ""
	}
	return &yNode{kind: yScalar, line: lineNum, scalar: s, quoted: q}, nil
}

func splitFlowItems(s string, lineNum int) ([]string, error) {
	var out []string
	start, depth := 0, 0
	err := scanOutsideQuotes(s, lineNum, func(i int, ch byte) bool {
		switch ch {
		case '[', '{':
			depth++
		case ']', '}':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
		return false
	})
	if err != nil || depth != 0 {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: malformed flow collection", lineNum))
	}
	if tail := s[start:]; strings.TrimSpace(tail) != "" {
		out = append(out, tail)
	}
	return out, nil
}

func unquoteYScalar(s string) (string, bool) {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		if uq, err := strconv.Unquote(s); err == nil {
			return uq, true
		}
		return s[1 : len(s)-1], true
	}
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'"), true
	}
	return s, false
}

func (n *yNode) get(path ...string) *yNode {
	cur := n
	for _, k := range path {
		if cur == nil || cur.kind != yMap {
			return nil
		}
		cur = cur.fields[k]
	}
	return cur
}

func (n *yNode) str() string {
	if n == nil || n.kind != yScalar {
		return ""
	}
	return n.scalar
}

func (n *yNode) strSlice() []string {
	if n == nil {
		return nil
	}
	if n.kind == yScalar {
		if n.scalar == "" {
			return nil
		}
		return []string{n.scalar}
	}
	if n.kind != ySeq {
		return nil
	}
	out := make([]string, 0, len(n.items))
	for _, it := range n.items {
		if it.kind == yScalar && it.scalar != "" {
			out = append(out, it.scalar)
		}
	}
	return out
}

func (n *yNode) boolVal() bool {
	return n != nil && n.kind == yScalar && strings.EqualFold(n.scalar, "true")
}

func (n *yNode) floatVal() (float64, bool) {
	if n == nil || n.kind != yScalar || n.scalar == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(n.scalar, 64)
	return v, err == nil
}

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
		buf.WriteString("  - " + strconv.Quote(p) + nl)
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
		"- 通过本仓受管入口调用 MDF：`sh .agents/skills/mdf/boot.sh <cmd>`（Windows 使用 `boot.ps1`），或使用全局 `mdf` CLI；运行 `mdf help` 查看可用命令。",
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
	writeList("", "source_roots", cfg.SourceRoots)
	writeList("", "fact_roots", cfg.FactRoots)
	writeList("", "contracts", cfg.Contracts)
	writeList("", "review_rules", cfg.ReviewRules)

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
			writeStr("    ", "path", mc.Path)
			writeList("    ", "depends_on", mc.DependsOn)
			writeList("    ", "extra_inputs", mc.ExtraInputs)
			if mc.TestCmd != "" {
				writeStr("    ", "test_cmd", mc.TestCmd)
			}
			if mc.LintCmd != "" {
				writeStr("    ", "lint_cmd", mc.LintCmd)
			}
			if mc.CoverageMin > 0 {
				fmt.Fprintf(&b, "    coverage_min: %s\n", strconv.FormatFloat(mc.CoverageMin, 'f', -1, 64))
			}
			if mc.DocsNone {
				b.WriteString("    docs: none\n")
			} else {
				writeList("    ", "docs", mc.Docs)
			}
			if mc.Parallel {
				b.WriteString("    parallel: true\n")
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
