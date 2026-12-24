package config

import (
	"fmt"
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

type yamlLine struct {
	num    int
	indent int
	text   string
}

func parseYAML(data []byte) (*yamlNode, error) {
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
	if lines[0].indent != 0 {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unexpected leading indentation", lines[0].num))
	}
	node, next, err := parseYAMLBlock(lines, 0, 0)
	if err != nil {
		return nil, err
	}
	if next != len(lines) {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unexpected trailing content", lines[next].num))
	}
	return node, nil
}

func stripYAMLComment(s string, lineNum int) (string, error) {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			if i == 0 || s[i-1] == ' ' || s[i-1] == '\t' {
				return s[:i], nil
			}
		}
	}
	if inSingle || inDouble {
		return "", errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unclosed quote", lineNum))
	}
	return s, nil
}

func parseYAMLBlock(lines []yamlLine, idx, indent int) (*yamlNode, int, error) {
	if lines[idx].text == "-" || strings.HasPrefix(lines[idx].text, "- ") {
		return parseYAMLSeq(lines, idx, indent)
	}
	return parseYAMLMap(lines, idx, indent)
}

func parseYAMLMap(lines []yamlLine, idx, indent int) (*yamlNode, int, error) {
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
			return nil, idx, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unexpected sequence item in mapping", ln.num))
		}
		key, valText, err := splitYAMLKeyValue(ln.text, ln.num)
		if err != nil {
			return nil, idx, err
		}
		if key == "<<" {
			return nil, idx, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: YAML merge keys (<<) are not allowed", ln.num))
		}
		if _, dup := node.fields[key]; dup {
			return nil, idx, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: duplicate key %q", ln.num, key))
		}
		idx++

		var valNode *yamlNode
		if valText == "" {
			if idx < len(lines) && lines[idx].indent > indent {
				childIndent := lines[idx].indent
				if childIndent != indent+2 {
					return nil, idx, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: expected indentation %d, got %d", lines[idx].num, indent+2, childIndent))
				}
				valNode, idx, err = parseYAMLBlock(lines, idx, childIndent)
				if err != nil {
					return nil, idx, err
				}
			} else {
				valNode = &yamlNode{kind: yamlScalar, line: ln.num, scalar: ""}
			}
		} else {
			valNode, err = parseYAMLInlineValue(valText, ln.num)
			if err != nil {
				return nil, idx, err
			}
		}

		node.keys = append(node.keys, key)
		node.fields[key] = valNode
	}
	return node, idx, nil
}

func parseYAMLSeq(lines []yamlLine, idx, indent int) (*yamlNode, int, error) {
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
				if childIndent != indent+2 {
					return nil, idx, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: expected indentation %d, got %d", lines[idx].num, indent+2, childIndent))
				}
				item, nextIdx, err := parseYAMLBlock(lines, idx, childIndent)
				if err != nil {
					return nil, idx, err
				}
				idx = nextIdx
				node.items = append(node.items, item)
			} else {
				node.items = append(node.items, &yamlNode{kind: yamlScalar, line: ln.num, scalar: ""})
			}
			continue
		}

		if hasYAMLKeyValue(rest) {
			inlineMap, nextIdx, err := parseYAMLSeqInlineMap(lines, idx, indent+2, ln.num, rest)
			if err != nil {
				return nil, idx, err
			}
			idx = nextIdx
			node.items = append(node.items, inlineMap)
			continue
		}

		item, err := parseYAMLInlineValue(rest, ln.num)
		if err != nil {
			return nil, idx, err
		}
		node.items = append(node.items, item)
	}
	return node, idx, nil
}

func parseYAMLSeqInlineMap(lines []yamlLine, idx, mapIndent, firstLineNum int, firstEntry string) (*yamlNode, int, error) {
	key, valText, err := splitYAMLKeyValue(firstEntry, firstLineNum)
	if err != nil {
		return nil, idx, err
	}
	if key == "<<" {
		return nil, idx, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: YAML merge keys (<<) are not allowed", firstLineNum))
	}
	m := &yamlNode{
		kind:   yamlMap,
		line:   firstLineNum,
		fields: make(map[string]*yamlNode),
	}
	var firstVal *yamlNode
	if valText == "" {
		if idx < len(lines) && lines[idx].indent > mapIndent {
			firstVal, idx, err = parseYAMLBlock(lines, idx, lines[idx].indent)
			if err != nil {
				return nil, idx, err
			}
		} else {
			firstVal = &yamlNode{kind: yamlScalar, line: firstLineNum, scalar: ""}
		}
	} else {
		firstVal, err = parseYAMLInlineValue(valText, firstLineNum)
		if err != nil {
			return nil, idx, err
		}
	}
	m.keys = append(m.keys, key)
	m.fields[key] = firstVal

	if idx < len(lines) && lines[idx].indent == mapIndent {
		restMap, nextIdx, err := parseYAMLMap(lines, idx, mapIndent)
		if err != nil {
			return nil, idx, err
		}
		for _, k := range restMap.keys {
			if _, dup := m.fields[k]; dup {
				return nil, nextIdx, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: duplicate key %q", restMap.fields[k].line, k))
			}
			m.keys = append(m.keys, k)
			m.fields[k] = restMap.fields[k]
		}
		idx = nextIdx
	}
	return m, idx, nil
}

func hasYAMLKeyValue(s string) bool {
	if strings.HasPrefix(s, "[") || strings.HasPrefix(s, "{") || strings.HasPrefix(s, "\"") || strings.HasPrefix(s, "'") {
		return false
	}
	colon := strings.IndexByte(s, ':')
	if colon <= 0 {
		return false
	}
	return colon == len(s)-1 || s[colon+1] == ' '
}

func splitYAMLKeyValue(s string, lineNum int) (string, string, error) {
	colon := -1
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case ':':
			if i == len(s)-1 || s[i+1] == ' ' {
				colon = i
				goto found
			}
		}
	}
found:
	if colon <= 0 {
		return "", "", errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: expected 'key: value' mapping entry", lineNum))
	}
	rawKey := strings.TrimSpace(s[:colon])
	key, _, err := parseYAMLScalarToken(rawKey, lineNum)
	if err != nil {
		return "", "", err
	}
	if key == "" {
		return "", "", errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: empty mapping key", lineNum))
	}
	valText := strings.TrimSpace(s[colon+1:])
	return key, valText, nil
}

func parseYAMLInlineValue(s string, lineNum int) (*yamlNode, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return &yamlNode{kind: yamlScalar, line: lineNum, scalar: ""}, nil
	}
	if strings.HasPrefix(s, "&") || strings.HasPrefix(s, "*") {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: anchors and aliases are not allowed", lineNum))
	}
	if s == "{}" {
		return &yamlNode{kind: yamlMap, line: lineNum, fields: make(map[string]*yamlNode)}, nil
	}
	if strings.HasPrefix(s, "{") {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: inline mappings are not supported (except {})", lineNum))
	}
	if strings.HasPrefix(s, "[") {
		return parseYAMLInlineArray(s, lineNum)
	}
	val, quoted, err := parseYAMLScalarToken(s, lineNum)
	if err != nil {
		return nil, err
	}
	return &yamlNode{kind: yamlScalar, line: lineNum, scalar: val, quoted: quoted}, nil
}

func parseYAMLInlineArray(s string, lineNum int) (*yamlNode, error) {
	if !strings.HasSuffix(s, "]") {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unclosed inline array", lineNum))
	}
	inner := strings.TrimSpace(s[1 : len(s)-1])
	seq := &yamlNode{kind: yamlSeq, line: lineNum}
	if inner == "" {
		return seq, nil
	}

	var parts []string
	start := 0
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(inner); i++ {
		ch := inner[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				if i+1 < len(inner) && inner[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '[', ']':
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: nested inline arrays are not supported", lineNum))
		case ',':
			parts = append(parts, strings.TrimSpace(inner[start:i]))
			start = i + 1
		}
	}
	if inSingle || inDouble {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unclosed quote in inline array", lineNum))
	}
	parts = append(parts, strings.TrimSpace(inner[start:]))

	for _, part := range parts {
		if part == "" {
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: empty element in inline array", lineNum))
		}
		item, err := parseYAMLInlineValue(part, lineNum)
		if err != nil {
			return nil, err
		}
		seq.items = append(seq.items, item)
	}
	return seq, nil
}

func parseYAMLScalarToken(s string, lineNum int) (string, bool, error) {
	if s == "" {
		return "", false, nil
	}
	if strings.HasPrefix(s, "&") || strings.HasPrefix(s, "*") {
		return "", false, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: anchors and aliases are not allowed", lineNum))
	}
	if s[0] == '"' {
		if len(s) < 2 || s[len(s)-1] != '"' {
			return "", false, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: unclosed double-quoted string", lineNum))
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
	if s == "|" || s == ">" || s == "|-" || s == ">-" {
		return "", false, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("yaml line %d: block scalars are not supported", lineNum))
	}
	return s, false, nil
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
