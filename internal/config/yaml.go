package config

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/no7mks/mdf/internal/errcode"
)

type yamlKind int

const (
	yamlScalar yamlKind = iota
	yamlMap
	yamlSeq
)

type yamlNode struct {
	kind   yamlKind
	line   int
	scalar string
	quoted bool
	keys   []string
	fields map[string]*yamlNode
	items  []*yamlNode
}

// YAMLKind classifies a parsed YAMLNode (scalar, mapping, or sequence).
type YAMLKind = yamlKind

const (
	YAMLScalar YAMLKind = yamlScalar
	YAMLMap    YAMLKind = yamlMap
	YAMLSeq    YAMLKind = yamlSeq
)

// YAMLNode represents a read-only parsed YAML document node.
type YAMLNode = yamlNode

type yamlLine struct {
	num    int
	indent int
	text   string
	raw    string
}

// ParseYAML parses a general YAML subset (supporting block scalars, flow maps/lists,
// document markers, and null/~ scalars) without altering strict Repo/User config rules.
func ParseYAML(data []byte) (*YAMLNode, error) {
	return parseYAMLWithMode(data, true)
}

func parseYAML(data []byte) (*yamlNode, error) {
	return parseYAMLWithMode(data, false)
}

func parseYAMLWithMode(data []byte, relaxed bool) (*yamlNode, error) {
	rawLines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	lines := make([]yamlLine, 0, len(rawLines))
	for i, raw := range rawLines {
		lineNum := i + 1
		indent := 0
		for indent < len(raw) {
			if raw[indent] == ' ' {
				indent++
				continue
			}
			if raw[indent] == '\t' {
				return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: tab indentation is not allowed", lineNum))
			}
			break
		}
		trimmed := raw[indent:]
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if relaxed {
			if trimmed == "---" || trimmed == "..." {
				continue
			}
			lines = append(lines, yamlLine{num: lineNum, indent: indent, text: trimmed, raw: raw})
			continue
		}
		clean, err := stripYAMLComment(trimmed, lineNum)
		if err != nil {
			return nil, err
		}
		clean = strings.TrimRight(clean, " \t")
		if clean == "" {
			continue
		}
		if clean == "---" || clean == "..." || strings.HasPrefix(clean, "--- ") {
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: multi-document markers are not allowed", lineNum))
		}
		if indent%2 != 0 {
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: indentation must use multiples of 2 spaces", lineNum))
		}
		lines = append(lines, yamlLine{num: lineNum, indent: indent, text: clean})
	}

	root := &yamlNode{kind: yamlMap, line: 1, fields: make(map[string]*yamlNode)}
	if len(lines) == 0 {
		return root, nil
	}
	if relaxed {
		node, _, err := parseYAMLBlock(lines, 0, lines[0].indent, true)
		return node, err
	}
	if lines[0].indent != 0 {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unexpected leading indentation", lines[0].num))
	}
	node, next, err := parseYAMLBlock(lines, 0, 0, false)
	if err != nil {
		return nil, err
	}
	if next != len(lines) {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unexpected trailing content", lines[next].num))
	}
	return node, nil
}

type yamlQuoteState struct {
	inSingle bool
	inDouble bool
	escaped  bool
}

func (q *yamlQuoteState) open() bool {
	return q.inSingle || q.inDouble
}

func (q *yamlQuoteState) step(s string, i int) (inQuote bool, skipNext bool) {
	ch := s[i]
	if q.inDouble {
		if q.escaped {
			q.escaped = false
			return true, false
		}
		if ch == '\\' {
			q.escaped = true
			return true, false
		}
		if ch == '"' {
			q.inDouble = false
		}
		return true, false
	}
	if q.inSingle {
		if ch == '\'' {
			if i+1 < len(s) && s[i+1] == '\'' {
				return true, true
			}
			q.inSingle = false
		}
		return true, false
	}
	switch ch {
	case '"':
		q.inDouble = true
		return true, false
	case '\'':
		q.inSingle = true
		return true, false
	}
	return false, false
}

func stripYAMLComment(s string, lineNum int) (string, error) {
	var qs yamlQuoteState
	for i := 0; i < len(s); i++ {
		inQ, skip := qs.step(s, i)
		if skip {
			i++
			continue
		}
		if inQ {
			continue
		}
		if s[i] == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return s[:i], nil
		}
	}
	if qs.open() {
		return "", errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unclosed quote", lineNum))
	}
	return s, nil
}

func parseYAMLBlock(lines []yamlLine, idx, indent int, relaxed bool) (*yamlNode, int, error) {
	if lines[idx].text == "-" || strings.HasPrefix(lines[idx].text, "- ") {
		return parseYAMLSeq(lines, idx, indent, relaxed)
	}
	return parseYAMLMap(lines, idx, indent, relaxed)
}

func parseYAMLMap(lines []yamlLine, idx, indent int, relaxed bool) (*yamlNode, int, error) {
	node := &yamlNode{
		kind:   yamlMap,
		line:   lines[idx].num,
		fields: make(map[string]*yamlNode),
	}
	for idx < len(lines) {
		ln := lines[idx]
		if ln.indent < indent {
			break
		}
		if ln.indent > indent {
			return nil, idx, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unexpected indentation", ln.num))
		}
		if ln.text == "-" || strings.HasPrefix(ln.text, "- ") {
			if relaxed {
				break
			}
			return nil, idx, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unexpected sequence item in mapping", ln.num))
		}
		text := ln.text
		if relaxed {
			clean, err := stripYAMLComment(text, ln.num)
			if err != nil {
				return nil, idx, err
			}
			text = strings.TrimRight(clean, " \t")
		}
		key, valText, err := splitYAMLKeyValue(text, ln.num, relaxed)
		if err != nil {
			return nil, idx, err
		}
		if !relaxed {
			if key == "<<" {
				return nil, idx, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: YAML merge keys (<<) are not allowed", ln.num))
			}
			if _, dup := node.fields[key]; dup {
				return nil, idx, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: duplicate key %q", ln.num, key))
			}
		}
		idx++

		valNode, nextIdx, err := parseYAMLMapValue(lines, idx, indent, ln.num, valText, relaxed)
		if err != nil {
			return nil, idx, err
		}
		idx = nextIdx

		if _, dup := node.fields[key]; !dup {
			node.keys = append(node.keys, key)
		}
		node.fields[key] = valNode
	}
	return node, idx, nil
}

func parseYAMLMapValue(lines []yamlLine, idx, mapIndent, lineNum int, valText string, relaxed bool) (*yamlNode, int, error) {
	if relaxed && (valText == "|" || valText == "|-" || valText == ">" || valText == ">-") {
		sep := "\n"
		if strings.HasPrefix(valText, ">") {
			sep = " "
		}
		var blockLines []string
		blockIndent := -1
		for idx < len(lines) && lines[idx].indent > mapIndent {
			if blockIndent < 0 {
				blockIndent = lines[idx].indent
			}
			cut := min(blockIndent, len(lines[idx].raw))
			blockLines = append(blockLines, strings.TrimRight(lines[idx].raw[cut:], " \t"))
			idx++
		}
		return &yamlNode{kind: yamlScalar, line: lineNum, scalar: strings.Join(blockLines, sep), quoted: true}, idx, nil
	}
	if valText != "" {
		v, err := parseYAMLInlineValue(valText, lineNum, relaxed)
		return v, idx, err
	}
	if idx < len(lines) && lines[idx].indent > mapIndent {
		childIndent := lines[idx].indent
		if !relaxed && childIndent != mapIndent+2 {
			return nil, idx, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: expected indentation %d, got %d", lines[idx].num, mapIndent+2, childIndent))
		}
		return parseYAMLBlock(lines, idx, childIndent, relaxed)
	}
	return &yamlNode{kind: yamlScalar, line: lineNum, scalar: ""}, idx, nil
}

func parseYAMLSeq(lines []yamlLine, idx, indent int, relaxed bool) (*yamlNode, int, error) {
	node := &yamlNode{
		kind: yamlSeq,
		line: lines[idx].num,
	}
	for idx < len(lines) {
		ln := lines[idx]
		if ln.indent < indent {
			break
		}
		if ln.indent > indent {
			return nil, idx, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unexpected indentation in sequence", ln.num))
		}
		if ln.text != "-" && !strings.HasPrefix(ln.text, "- ") {
			if relaxed {
				break
			}
			return nil, idx, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: expected sequence item '-'", ln.num))
		}
		rest := ""
		if len(ln.text) > 2 {
			rest = strings.TrimSpace(ln.text[2:])
		}
		idx++

		if rest == "" {
			if idx < len(lines) && lines[idx].indent > indent {
				childIndent := lines[idx].indent
				if !relaxed && childIndent != indent+2 {
					return nil, idx, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: expected indentation %d, got %d", lines[idx].num, indent+2, childIndent))
				}
				item, nextIdx, err := parseYAMLBlock(lines, idx, childIndent, relaxed)
				if err != nil {
					return nil, idx, err
				}
				idx = nextIdx
				node.items = append(node.items, item)
			} else if !relaxed {
				node.items = append(node.items, &yamlNode{kind: yamlScalar, line: ln.num, scalar: ""})
			}
			continue
		}

		if relaxed {
			clean, err := stripYAMLComment(rest, ln.num)
			if err != nil {
				return nil, idx, err
			}
			rest = strings.TrimRight(clean, " \t")
		}
		if hasYAMLKeyValue(rest, relaxed) {
			inlineMap, nextIdx, err := parseYAMLSeqInlineMap(lines, idx, indent, ln.num, rest, relaxed)
			if err != nil {
				return nil, idx, err
			}
			idx = nextIdx
			node.items = append(node.items, inlineMap)
			continue
		}

		item, err := parseYAMLInlineValue(rest, ln.num, relaxed)
		if err != nil {
			return nil, idx, err
		}
		node.items = append(node.items, item)
	}
	return node, idx, nil
}

func parseYAMLSeqInlineMap(lines []yamlLine, idx, seqIndent, firstLineNum int, firstEntry string, relaxed bool) (*yamlNode, int, error) {
	mapIndent := seqIndent + 2
	key, valText, err := splitYAMLKeyValue(firstEntry, firstLineNum, relaxed)
	if err != nil {
		return nil, idx, err
	}
	if !relaxed && key == "<<" {
		return nil, idx, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: YAML merge keys (<<) are not allowed", firstLineNum))
	}
	m := &yamlNode{
		kind:   yamlMap,
		line:   firstLineNum,
		fields: make(map[string]*yamlNode),
	}
	firstVal, idx, err := parseYAMLMapValue(lines, idx, mapIndent, firstLineNum, valText, relaxed)
	if err != nil {
		return nil, idx, err
	}
	m.keys = append(m.keys, key)
	m.fields[key] = firstVal

	hasMore := idx < len(lines) && ((!relaxed && lines[idx].indent == mapIndent) || (relaxed && lines[idx].indent > seqIndent))
	if hasMore {
		contIndent := mapIndent
		if relaxed {
			contIndent = lines[idx].indent
		}
		restMap, nextIdx, err := parseYAMLMap(lines, idx, contIndent, relaxed)
		if err != nil {
			return nil, idx, err
		}
		for _, k := range restMap.keys {
			if _, dup := m.fields[k]; dup {
				if !relaxed {
					return nil, nextIdx, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: duplicate key %q", restMap.fields[k].line, k))
				}
			} else {
				m.keys = append(m.keys, k)
			}
			m.fields[k] = restMap.fields[k]
		}
		idx = nextIdx
	}
	return m, idx, nil
}

func findYAMLColon(s string, relaxed bool) int {
	var qs yamlQuoteState
	for i := 0; i < len(s); i++ {
		inQ, skip := qs.step(s, i)
		if skip {
			i++
			continue
		}
		if !inQ && s[i] == ':' && (i == len(s)-1 || s[i+1] == ' ' || (relaxed && s[i+1] == '\t')) {
			return i
		}
	}
	return -1
}

func hasYAMLKeyValue(s string, relaxed bool) bool {
	if strings.HasPrefix(s, "[") || strings.HasPrefix(s, "{") {
		return false
	}
	return findYAMLColon(s, relaxed) > 0
}

func splitYAMLKeyValue(s string, lineNum int, relaxed bool) (string, string, error) {
	colon := findYAMLColon(s, relaxed)
	if colon <= 0 {
		return "", "", errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: expected 'key: value' mapping entry", lineNum))
	}
	rawKey := strings.TrimSpace(s[:colon])
	key, _, err := parseYAMLScalarToken(rawKey, lineNum, relaxed)
	if err != nil {
		return "", "", err
	}
	if key == "" {
		return "", "", errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: empty mapping key", lineNum))
	}
	return key, strings.TrimSpace(s[colon+1:]), nil
}

func parseYAMLInlineValue(s string, lineNum int, relaxed bool) (*yamlNode, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return &yamlNode{kind: yamlScalar, line: lineNum, scalar: ""}, nil
	}
	if !relaxed && (strings.HasPrefix(s, "&") || strings.HasPrefix(s, "*")) {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: anchors and aliases are not allowed", lineNum))
	}
	if s == "{}" {
		return &yamlNode{kind: yamlMap, line: lineNum, fields: make(map[string]*yamlNode)}, nil
	}
	if strings.HasPrefix(s, "{") {
		if !relaxed {
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: inline mappings are not supported (except {})", lineNum))
		}
		return parseYAMLFlowMap(s, lineNum)
	}
	if strings.HasPrefix(s, "[") {
		return parseYAMLInlineArray(s, lineNum, relaxed)
	}
	val, quoted, err := parseYAMLScalarToken(s, lineNum, relaxed)
	if err != nil {
		return nil, err
	}
	return &yamlNode{kind: yamlScalar, line: lineNum, scalar: val, quoted: quoted}, nil
}

func splitYAMLFlowItems(inner string, lineNum int, relaxed bool) ([]string, error) {
	var parts []string
	start, depth := 0, 0
	var qs yamlQuoteState
	for i := 0; i < len(inner); i++ {
		inQ, skip := qs.step(inner, i)
		if skip {
			i++
			continue
		}
		if inQ {
			continue
		}
		switch inner[i] {
		case '[', ']':
			if !relaxed {
				return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: nested inline arrays are not supported", lineNum))
			}
			if inner[i] == '[' {
				depth++
			} else {
				depth--
			}
		case '{':
			if relaxed {
				depth++
			}
		case '}':
			if relaxed {
				depth--
			}
		case ',':
			if depth == 0 {
				parts = append(parts, strings.TrimSpace(inner[start:i]))
				start = i + 1
			}
		}
	}
	if qs.open() || depth != 0 {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: malformed flow collection", lineNum))
	}
	tail := strings.TrimSpace(inner[start:])
	if !relaxed || tail != "" {
		parts = append(parts, tail)
	}
	return parts, nil
}

func parseYAMLFlowMap(s string, lineNum int) (*yamlNode, error) {
	if !strings.HasSuffix(s, "}") {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unclosed flow mapping %q", lineNum, s))
	}
	m := &yamlNode{kind: yamlMap, line: lineNum, fields: make(map[string]*yamlNode)}
	inner := strings.TrimSpace(s[1 : len(s)-1])
	if inner == "" {
		return m, nil
	}
	parts, err := splitYAMLFlowItems(inner, lineNum, true)
	if err != nil {
		return nil, err
	}
	for _, p := range parts {
		k, v, err := splitYAMLKeyValue(p, lineNum, true)
		if err != nil {
			return nil, err
		}
		vn, err := parseYAMLInlineValue(v, lineNum, true)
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

func parseYAMLInlineArray(s string, lineNum int, relaxed bool) (*yamlNode, error) {
	if !strings.HasSuffix(s, "]") {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unclosed inline array", lineNum))
	}
	inner := strings.TrimSpace(s[1 : len(s)-1])
	seq := &yamlNode{kind: yamlSeq, line: lineNum}
	if inner == "" {
		return seq, nil
	}
	parts, err := splitYAMLFlowItems(inner, lineNum, relaxed)
	if err != nil {
		return nil, err
	}
	for _, part := range parts {
		if !relaxed && part == "" {
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: empty element in inline array", lineNum))
		}
		item, err := parseYAMLInlineValue(part, lineNum, relaxed)
		if err != nil {
			return nil, err
		}
		seq.items = append(seq.items, item)
	}
	return seq, nil
}

func parseYAMLScalarToken(s string, lineNum int, relaxed bool) (string, bool, error) {
	if s == "" {
		return "", false, nil
	}
	if !relaxed && (strings.HasPrefix(s, "&") || strings.HasPrefix(s, "*")) {
		return "", false, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: anchors and aliases are not allowed", lineNum))
	}
	if s[0] == '"' {
		if len(s) < 2 || s[len(s)-1] != '"' {
			return "", false, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unclosed double-quoted string", lineNum))
		}
		if relaxed {
			if uq, err := strconv.Unquote(s); err == nil {
				return uq, true, nil
			}
			return s[1 : len(s)-1], true, nil
		}
		var b strings.Builder
		escaped := false
		for i := 1; i < len(s)-1; i++ {
			ch := s[i]
			if escaped {
				switch ch {
				case '"':
					b.WriteByte('"')
				case '\\':
					b.WriteByte('\\')
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				default:
					return "", false, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unsupported escape \\%c", lineNum, ch))
				}
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				return "", false, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unexpected quote inside double-quoted string", lineNum))
			}
			b.WriteByte(ch)
		}
		if escaped {
			return "", false, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: trailing escape in double-quoted string", lineNum))
		}
		return b.String(), true, nil
	}
	if s[0] == '\'' {
		if len(s) < 2 || s[len(s)-1] != '\'' {
			return "", false, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unclosed single-quoted string", lineNum))
		}
		if relaxed {
			return strings.ReplaceAll(s[1:len(s)-1], "''", "'"), true, nil
		}
		var b strings.Builder
		for i := 1; i < len(s)-1; i++ {
			ch := s[i]
			if ch == '\'' {
				if i+1 < len(s)-1 && s[i+1] == '\'' {
					b.WriteByte('\'')
					i++
					continue
				}
				return "", false, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unexpected quote inside single-quoted string", lineNum))
			}
			b.WriteByte(ch)
		}
		return b.String(), true, nil
	}
	if !relaxed && (s == "|" || s == ">" || s == "|-" || s == ">-") {
		return "", false, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: block scalars are not supported", lineNum))
	}
	if relaxed && (s == "null" || s == "~") {
		return "", false, nil
	}
	return s, false, nil
}

// Kind returns the YAMLKind of n (YAMLScalar for nil).
func (n *YAMLNode) Kind() YAMLKind {
	if n == nil {
		return YAMLScalar
	}
	return n.kind
}

// Keys returns the mapping keys in document order (nil if n is nil or not a mapping).
func (n *YAMLNode) Keys() []string {
	if n == nil || n.kind != yamlMap {
		return nil
	}
	return n.keys
}

// Items returns the sequence items (nil if n is nil or not a sequence).
func (n *YAMLNode) Items() []*YAMLNode {
	if n == nil || n.kind != yamlSeq {
		return nil
	}
	return n.items
}

// Get traverses nested mapping keys from n and returns nil if any step is missing.
func (n *YAMLNode) Get(path ...string) *YAMLNode {
	cur := n
	for _, k := range path {
		if cur == nil || cur.kind != yamlMap {
			return nil
		}
		cur = cur.fields[k]
	}
	return cur
}

// Str returns the scalar string value of n, or "" when nil or non-scalar.
func (n *YAMLNode) Str() string {
	if n == nil || n.kind != yamlScalar {
		return ""
	}
	return n.scalar
}

// StrSlice returns non-empty scalar values for a sequence (or single-element slice for a non-empty scalar).
func (n *YAMLNode) StrSlice() []string {
	if n == nil {
		return nil
	}
	if n.kind == yamlScalar {
		if n.scalar == "" {
			return nil
		}
		return []string{n.scalar}
	}
	if n.kind != yamlSeq {
		return nil
	}
	out := make([]string, 0, len(n.items))
	for _, it := range n.items {
		if it.kind == yamlScalar && it.scalar != "" {
			out = append(out, it.scalar)
		}
	}
	return out
}

// BoolVal reports whether n is a case-insensitive "true" scalar.
func (n *YAMLNode) BoolVal() bool {
	return n != nil && n.kind == yamlScalar && strings.EqualFold(n.scalar, "true")
}

// FloatVal parses n as a float64 when it is a non-empty scalar.
func (n *YAMLNode) FloatVal() (float64, bool) {
	if n == nil || n.kind != yamlScalar || n.scalar == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(n.scalar, 64)
	return v, err == nil
}

func yamlAsString(n *yamlNode, field string) (string, error) {
	if n.kind != yamlScalar {
		return "", errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: field %q must be a string", n.line, field))
	}
	return n.scalar, nil
}

func yamlAsBool(n *yamlNode, field string) (bool, error) {
	if n.kind != yamlScalar || n.quoted {
		return false, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: field %q must be a boolean", n.line, field))
	}
	switch n.scalar {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: field %q must be true or false, got %q", n.line, field, n.scalar))
	}
}

func yamlAsInt(n *yamlNode, field string) (int, error) {
	if n.kind != yamlScalar || n.quoted {
		return 0, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: field %q must be an integer", n.line, field))
	}
	v, err := strconv.Atoi(n.scalar)
	if err != nil {
		return 0, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: field %q must be an integer, got %q", n.line, field, n.scalar))
	}
	return v, nil
}

func yamlAsFloat(n *yamlNode, field string) (float64, error) {
	if n.kind != yamlScalar || n.quoted || n.scalar == "" {
		return 0, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: field %q must be a finite number", n.line, field))
	}
	v, err := strconv.ParseFloat(n.scalar, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: field %q must be a finite number, got %q", n.line, field, n.scalar))
	}
	return v, nil
}

func yamlAsStringSlice(n *yamlNode, field string) ([]string, error) {
	if n.kind != yamlSeq {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: field %q must be a list", n.line, field))
	}
	out := make([]string, 0, len(n.items))
	for _, it := range n.items {
		if it.kind != yamlScalar {
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: element of %q must be a string", it.line, field))
		}
		out = append(out, it.scalar)
	}
	return out, nil
}
