package factindex

import (
	"bytes"
	"fmt"
	"net/url"
	"path"
	"strings"
	"unicode"
)

// DocLink represents a single link extracted from a Markdown document.
type DocLink struct {
	Line          int
	RawDest       string
	TargetPath    string
	Anchor        string
	IsExternal    bool
	IsLocalOnly   bool
	InvalidReason string
}

// ParsedMarkdown holds the deterministic structure extracted from one Markdown file.
type ParsedMarkdown struct {
	HasTracks      bool
	Tracks         []string
	FrontmatterErr string
	Anchors        map[string]struct{}
	Links          []DocLink
}

type refDef struct {
	dest string
	line int
}

// ParseMarkdown scans data in a single deterministic pass:
//  1. Leading YAML frontmatter (extracting top-level 'tracks' only);
//  2. Fenced code blocks (``` / ~~~ with 0-3 space indent, matching fence char & >= len);
//  3. Equal-length backtick inline code span masking;
//  4. HTML comment stripping (<!-- ... -->);
//  5. Heading and HTML <a id>/<a name> anchor collection, reference link definitions, and inline/reference links.
func ParseMarkdown(docPath string, data []byte) ParsedMarkdown {
	text := string(data)
	if strings.IndexByte(text, '\r') >= 0 {
		text = strings.ReplaceAll(text, "\r\n", "\n")
	}
	lines := strings.Split(text, "\n")

	var res ParsedMarkdown
	res.Anchors = make(map[string]struct{})

	startLine := 0
	if len(lines) > 0 && lines[0] == "---" {
		endIdx := -1
		for i := 1; i < len(lines); i++ {
			if lines[i] == "---" || lines[i] == "..." {
				endIdx = i
				break
			}
		}
		if endIdx < 0 {
			res.FrontmatterErr = "unclosed YAML frontmatter"
			startLine = len(lines)
		} else {
			parseFrontmatterTracks(lines[1:endIdx], &res)
			startLine = endIdx + 1
		}
		for i := 0; i < startLine && i < len(lines); i++ {
			lines[i] = ""
		}
	}

	// Step 2: Strip fenced code blocks while preserving exact 1-based line numbers.
	inFence := false
	var fenceChar byte
	fenceLen := 0
	anchorCounts := make(map[string]int)

	for i := startLine; i < len(lines); i++ {
		line := lines[i]
		if !inFence {
			if ch, n, ok := matchFenceOpen(line); ok {
				inFence = true
				fenceChar = ch
				fenceLen = n
				lines[i] = ""
				continue
			}
			// Extract ATX headings on non-fenced lines before masking.
			if heading, ok := extractATXHeading(line); ok {
				slug := githubAnchorSlug(heading)
				if slug != "" {
					count := anchorCounts[slug]
					anchorCounts[slug] = count + 1
					if count == 0 {
						res.Anchors[slug] = struct{}{}
					} else {
						res.Anchors[fmt.Sprintf("%s-%d", slug, count)] = struct{}{}
					}
				}
			}
		} else {
			if matchFenceClose(line, fenceChar, fenceLen) {
				inFence = false
			}
			lines[i] = ""
		}
	}

	// Step 3 & 4: Equal-length backtick inline code masking, then HTML comment stripping.
	buf := []byte(strings.Join(lines, "\n"))
	maskInlineCodeSpans(buf)
	stripHTMLComments(buf)
	extractHTMLAnchors(buf, res.Anchors)

	maskedLines := strings.Split(string(buf), "\n")

	// Step 5a: Collect reference link definitions.
	refDefs := make(map[string]refDef)
	defLines := make(map[int]bool)
	for i := startLine; i < len(maskedLines); i++ {
		if label, dest, ok := parseRefDef(maskedLines[i]); ok {
			key := normalizeRefLabel(label)
			if _, exists := refDefs[key]; !exists {
				refDefs[key] = refDef{dest: dest, line: i + 1}
			}
			defLines[i] = true
		}
	}

	// Step 5b: Extract inline links and explicit reference links.
	usedRefs := make(map[string]bool)
	for i := startLine; i < len(maskedLines); i++ {
		if defLines[i] || maskedLines[i] == "" {
			continue
		}
		extractLinksFromLine(docPath, i+1, maskedLines[i], refDefs, usedRefs, &res.Links)
	}

	// Check any unused reference definitions so broken definitions are not silently ignored.
	for i := startLine; i < len(maskedLines); i++ {
		if !defLines[i] {
			continue
		}
		label, dest, ok := parseRefDef(maskedLines[i])
		if !ok {
			continue
		}
		key := normalizeRefLabel(label)
		if !usedRefs[key] {
			res.Links = append(res.Links, ResolveLinkDest(docPath, i+1, dest))
		}
	}

	return res
}

func parseFrontmatterTracks(fmLines []string, res *ParsedMarkdown) {
	inTracks := false
	for _, raw := range fmLines {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		isIndented := raw[0] == ' ' || raw[0] == '\t'
		if !isIndented {
			if !inTracks || !isYAMLSeqItem(trimmed) {
				colon := strings.IndexByte(raw, ':')
				isMappingKey := colon > 0 && (colon+1 == len(raw) || raw[colon+1] == ' ' || raw[colon+1] == '\t' || raw[colon+1] == '[')
				if inTracks && !isMappingKey {
					res.FrontmatterErr = "invalid YAML list item under frontmatter 'tracks'"
					return
				}
				inTracks = false
				if !isMappingKey {
					continue
				}
				key := strings.TrimSpace(raw[:colon])
				if key != "tracks" {
					continue
				}
				res.HasTracks = true
				rest := stripYAMLInlineComment(strings.TrimSpace(raw[colon+1:]))
				if rest == "" {
					inTracks = true
					continue
				}
				if rest == "[]" {
					continue
				}
				if strings.HasPrefix(rest, "[") && strings.HasSuffix(rest, "]") {
					inner := strings.TrimSpace(rest[1 : len(rest)-1])
					if inner == "" {
						continue
					}
					items := splitFlowList(inner)
					for _, it := range items {
						u := unquoteYAMLScalar(strings.TrimSpace(it))
						if u != "" {
							res.Tracks = append(res.Tracks, u)
						}
					}
					continue
				}
				res.FrontmatterErr = "frontmatter 'tracks' must be a YAML list"
				return
			}
		}
		if !inTracks {
			continue
		}
		if !isYAMLSeqItem(trimmed) {
			res.FrontmatterErr = "invalid YAML list item under frontmatter 'tracks'"
			return
		}
		item := stripYAMLInlineComment(strings.TrimSpace(trimmed[1:]))
		u := unquoteYAMLScalar(item)
		if u == "" {
			res.FrontmatterErr = "empty item under frontmatter 'tracks'"
			return
		}
		res.Tracks = append(res.Tracks, u)
	}
}

func isYAMLSeqItem(trimmed string) bool {
	return trimmed == "-" || strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "-\t")
}

func stripYAMLInlineComment(s string) string {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote && (quote == '\'' || i == 0 || s[i-1] != '\\') {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return strings.TrimSpace(s[:i])
		}
	}
	return strings.TrimSpace(s)
}

func splitFlowList(s string) []string {
	var out []string
	var quote byte
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote && (quote == '\'' || i == 0 || s[i-1] != '\\') {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == ',' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	out = append(out, s[start:])
	return out
}

func unquoteYAMLScalar(s string) string {
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func countLeadingSpaces(line string) int {
	n := 0
	for n < len(line) && line[n] == ' ' {
		n++
	}
	return n
}

func matchFenceOpen(line string) (byte, int, bool) {
	spaces := countLeadingSpaces(line)
	if spaces > 3 || spaces >= len(line) {
		return 0, 0, false
	}
	ch := line[spaces]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for spaces+n < len(line) && line[spaces+n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	if ch == '`' && strings.IndexByte(line[spaces+n:], '`') >= 0 {
		return 0, 0, false
	}
	return ch, n, true
}

func matchFenceClose(line string, ch byte, minLen int) bool {
	spaces := countLeadingSpaces(line)
	if spaces > 3 || spaces >= len(line) || line[spaces] != ch {
		return false
	}
	n := 0
	for spaces+n < len(line) && line[spaces+n] == ch {
		n++
	}
	if n < minLen {
		return false
	}
	for i := spaces + n; i < len(line); i++ {
		if line[i] != ' ' && line[i] != '\t' {
			return false
		}
	}
	return true
}

func extractATXHeading(line string) (string, bool) {
	spaces := countLeadingSpaces(line)
	if spaces > 3 || spaces >= len(line) || line[spaces] != '#' {
		return "", false
	}
	n := 0
	for spaces+n < len(line) && line[spaces+n] == '#' {
		n++
	}
	if n == 0 || n > 6 {
		return "", false
	}
	rest := line[spaces+n:]
	if rest != "" && rest[0] != ' ' && rest[0] != '\t' {
		return "", false
	}
	rest = strings.TrimSpace(rest)
	// Strip optional closing ### sequence preceded by whitespace.
	trimmedRight := strings.TrimRight(rest, "#")
	if len(trimmedRight) < len(rest) && (trimmedRight == "" || trimmedRight[len(trimmedRight)-1] == ' ' || trimmedRight[len(trimmedRight)-1] == '\t') {
		rest = strings.TrimSpace(trimmedRight)
	}
	return rest, true
}

func githubAnchorSlug(heading string) string {
	// Strip inline markdown links [text](url) -> text and backticks.
	var plain strings.Builder
	plain.Grow(len(heading))
	for i := 0; i < len(heading); i++ {
		if heading[i] == '[' {
			if closeBr := strings.IndexByte(heading[i+1:], ']'); closeBr >= 0 {
				after := i + 1 + closeBr + 1
				if after < len(heading) && heading[after] == '(' {
					if closePar := strings.IndexByte(heading[after+1:], ')'); closePar >= 0 {
						plain.WriteString(heading[i+1 : i+1+closeBr])
						i = after + 1 + closePar
						continue
					}
				}
			}
		}
		if heading[i] == '`' {
			continue
		}
		plain.WriteByte(heading[i])
	}

	var slug strings.Builder
	for _, r := range strings.ToLower(plain.String()) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-':
			slug.WriteRune(r)
		case r == ' ':
			slug.WriteByte('-')
		}
	}
	return slug.String()
}

func isEscapedAt[T ~[]byte | ~string](s T, idx int) bool {
	bs := 0
	for i := idx - 1; i >= 0 && s[i] == '\\'; i-- {
		bs++
	}
	return bs%2 == 1
}

func maskInlineCodeSpans(buf []byte) {
	for i := 0; i < len(buf); {
		if buf[i] != '`' || isEscapedAt(buf, i) {
			i++
			continue
		}
		runLen := 0
		for i+runLen < len(buf) && buf[i+runLen] == '`' {
			runLen++
		}
		closePos := -1
		for j := i + runLen; j < len(buf); {
			if buf[j] == '\n' {
				k := j + 1
				for k < len(buf) && (buf[k] == ' ' || buf[k] == '\t') {
					k++
				}
				if k < len(buf) && buf[k] == '\n' {
					break
				}
				j = k
				continue
			}
			if buf[j] != '`' {
				j++
				continue
			}
			cLen := 0
			for j+cLen < len(buf) && buf[j+cLen] == '`' {
				cLen++
			}
			if cLen == runLen {
				closePos = j
				break
			}
			j += cLen
		}
		if closePos >= 0 {
			for k := i + runLen; k < closePos; k++ {
				if buf[k] != '\n' {
					buf[k] = ' '
				}
			}
			i = closePos + runLen
		} else {
			i += runLen
		}
	}
}

func stripHTMLComments(buf []byte) {
	for i := 0; i+3 < len(buf); {
		if buf[i] == '<' && buf[i+1] == '!' && buf[i+2] == '-' && buf[i+3] == '-' {
			end := len(buf)
			for j := i + 4; j+2 < len(buf); j++ {
				if buf[j] == '-' && buf[j+1] == '-' && buf[j+2] == '>' {
					end = j + 3
					break
				}
			}
			for k := i; k < end; k++ {
				if buf[k] != '\n' {
					buf[k] = ' '
				}
			}
			i = end
		} else {
			i++
		}
	}
}

func extractHTMLAnchors(buf []byte, anchors map[string]struct{}) {
	pos := bytes.IndexByte(buf, '<')
	if pos < 0 {
		return
	}
	for i := pos; i < len(buf); {
		if buf[i] != '<' {
			next := bytes.IndexByte(buf[i:], '<')
			if next < 0 {
				return
			}
			i += next
		}
		if isEscapedAt(buf, i) || i+2 >= len(buf) || (buf[i+1] != 'a' && buf[i+1] != 'A') || !isHTMLSpace(buf[i+2]) {
			i++
			continue
		}
		if end, ok := parseAnchorOpenTag(buf, i+3, anchors); ok {
			i = end
		} else {
			i++
		}
	}
}

func parseAnchorOpenTag(buf []byte, start int, anchors map[string]struct{}) (int, bool) {
	var idVal, nameVal string
	i := start
	for i < len(buf) {
		for i < len(buf) && isHTMLSpace(buf[i]) {
			i++
		}
		if i >= len(buf) {
			return 0, false
		}
		if buf[i] == '>' {
			recordHTMLAnchor(anchors, idVal)
			recordHTMLAnchor(anchors, nameVal)
			return i + 1, true
		}
		if buf[i] == '/' {
			if i+1 < len(buf) && buf[i+1] == '>' {
				recordHTMLAnchor(anchors, idVal)
				recordHTMLAnchor(anchors, nameVal)
				return i + 2, true
			}
			return 0, false
		}
		nameStart := i
		for i < len(buf) && isHTMLAttrNameByte(buf[i]) {
			i++
		}
		if i == nameStart {
			return 0, false
		}
		attrName := buf[nameStart:i]
		for i < len(buf) && isHTMLSpace(buf[i]) {
			i++
		}
		if i >= len(buf) || buf[i] != '=' {
			continue
		}
		i++
		for i < len(buf) && isHTMLSpace(buf[i]) {
			i++
		}
		if i >= len(buf) {
			return 0, false
		}
		var val []byte
		if buf[i] == '"' || buf[i] == '\'' {
			q := buf[i]
			i++
			valStart := i
			for i < len(buf) && buf[i] != q {
				i++
			}
			if i >= len(buf) {
				return 0, false
			}
			val = buf[valStart:i]
			i++
		} else {
			valStart := i
			for i < len(buf) && isHTMLUnquotedValByte(buf[i]) {
				i++
			}
			if i == valStart {
				return 0, false
			}
			val = buf[valStart:i]
		}
		if isASCIIEqualFold(attrName, "id") {
			if idVal == "" {
				idVal = string(val)
			}
		} else if isASCIIEqualFold(attrName, "name") {
			if nameVal == "" {
				nameVal = string(val)
			}
		}
	}
	return 0, false
}

func recordHTMLAnchor(anchors map[string]struct{}, val string) {
	if val == "" {
		return
	}
	for i := 0; i < len(val); i++ {
		if isHTMLSpace(val[i]) {
			return
		}
	}
	anchors[val] = struct{}{}
}

func isHTMLSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f'
}

func isHTMLAttrNameByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') ||
		b == '-' || b == '_' || b == ':' || b == '.'
}

func isHTMLUnquotedValByte(b byte) bool {
	return !isHTMLSpace(b) && b != '>' && b != '/' && b != '<' && b != '"' && b != '\'' && b != '=' && b != '`'
}

func isASCIIEqualFold(b []byte, lower string) bool {
	if len(b) != len(lower) {
		return false
	}
	for i := 0; i < len(b); i++ {
		c := b[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lower[i] {
			return false
		}
	}
	return true
}

func parseRefDef(line string) (string, string, bool) {
	spaces := countLeadingSpaces(line)
	if spaces > 3 || spaces >= len(line) || line[spaces] != '[' {
		return "", "", false
	}
	closeBr := strings.IndexByte(line[spaces+1:], ']')
	if closeBr <= 0 {
		return "", "", false
	}
	label := line[spaces+1 : spaces+1+closeBr]
	after := spaces + 1 + closeBr + 1
	if after >= len(line) || line[after] != ':' {
		return "", "", false
	}
	dest := strings.TrimSpace(line[after+1:])
	if dest == "" {
		return "", "", false
	}
	return label, dest, true
}

func normalizeRefLabel(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

func extractLinksFromLine(docPath string, lineNo int, line string, refDefs map[string]refDef, usedRefs map[string]bool, out *[]DocLink) {
	for i := 0; i < len(line); {
		if line[i] != '[' || isEscapedAt(line, i) {
			i++
			continue
		}
		closeBr := findMatchingBracket(line, i)
		if closeBr < 0 {
			i++
			continue
		}
		linkText := line[i+1 : closeBr]
		after := closeBr + 1
		if after < len(line) && line[after] == '(' {
			dest, closePar, ok := parseInlineDest(line, after)
			if ok {
				if strings.ContainsRune(linkText, '[') {
					extractLinksFromLine(docPath, lineNo, linkText, refDefs, usedRefs, out)
				}
				if dest != "" {
					*out = append(*out, ResolveLinkDest(docPath, lineNo, dest))
				}
				i = closePar + 1
				continue
			}
		} else if after < len(line) && line[after] == '[' {
			closeRef := findMatchingBracket(line, after)
			if closeRef >= 0 {
				label := line[after+1 : closeRef]
				if label == "" {
					label = linkText
				}
				key := normalizeRefLabel(label)
				if rd, exists := refDefs[key]; exists {
					usedRefs[key] = true
					*out = append(*out, ResolveLinkDest(docPath, lineNo, rd.dest))
				} else {
					*out = append(*out, DocLink{
						Line:          lineNo,
						RawDest:       label,
						InvalidReason: fmt.Sprintf("undefined reference link [%s]", label),
					})
				}
				i = closeRef + 1
				continue
			}
		}
		// Plain bracket text like [FINAL] or [→ gitprobe]: advance past '[' only so nested links still parse.
		i++
	}
}

func findMatchingBracket(s string, openIdx int) int {
	depth := 0
	for i := openIdx; i < len(s); i++ {
		if isEscapedAt(s, i) {
			continue
		}
		switch s[i] {
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func parseInlineDest(s string, openPar int) (string, int, bool) {
	i := openPar + 1
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	if i >= len(s) {
		return "", -1, false
	}
	if s[i] == '<' {
		endAngle := strings.IndexByte(s[i+1:], '>')
		if endAngle < 0 {
			return "", -1, false
		}
		dest := strings.TrimSpace(s[i+1 : i+1+endAngle])
		j := i + 1 + endAngle + 1
		for j < len(s) && s[j] != ')' {
			j++
		}
		if j >= len(s) {
			return "", -1, false
		}
		if dest == "" {
			return "", j, true
		}
		return "<" + dest + ">", j, true
	}

	depth := 0
	start := i
	destEnd := -1
	for j := i; j < len(s); j++ {
		if isEscapedAt(s, j) {
			continue
		}
		switch s[j] {
		case '(':
			depth++
		case ')':
			if depth == 0 {
				if destEnd < 0 {
					destEnd = j
				}
				return strings.TrimSpace(s[start:destEnd]), j, true
			}
			depth--
		case ' ', '\t':
			if destEnd < 0 {
				destEnd = j
			}
		}
	}
	return "", -1, false
}

// ResolveLinkDest normalizes a Markdown link destination relative to docPath.
func ResolveLinkDest(docPath string, lineNo int, raw string) DocLink {
	dest := strings.TrimSpace(raw)
	if strings.HasPrefix(dest, "<") {
		if end := strings.IndexByte(dest, '>'); end > 0 {
			dest = strings.TrimSpace(dest[1:end])
		}
	} else if sp := strings.IndexAny(dest, " \t"); sp > 0 {
		dest = dest[:sp]
	}

	link := DocLink{Line: lineNo, RawDest: dest}
	if dest == "" {
		return link
	}
	if strings.HasPrefix(dest, "#") {
		anc := strings.TrimPrefix(dest, "#")
		if unescaped, err := url.PathUnescape(anc); err == nil {
			anc = unescaped
		}
		link.IsLocalOnly = true
		link.Anchor = anc
		return link
	}

	lower := strings.ToLower(dest)
	if strings.HasPrefix(lower, "file://") {
		link.InvalidReason = "file:// URI is not allowed"
		return link
	}
	if hasExternalScheme(lower) {
		link.IsExternal = true
		return link
	}
	pathPart := dest
	if hash := strings.IndexByte(pathPart, '#'); hash >= 0 {
		anc := pathPart[hash+1:]
		if unescaped, err := url.PathUnescape(anc); err == nil {
			anc = unescaped
		}
		link.Anchor = anc
		pathPart = pathPart[:hash]
	}
	if q := strings.IndexByte(pathPart, '?'); q >= 0 {
		pathPart = pathPart[:q]
	}
	if unescaped, err := url.PathUnescape(pathPart); err == nil {
		pathPart = unescaped
	}
	if strings.HasPrefix(pathPart, "/") {
		link.InvalidReason = "local absolute path is not allowed"
		return link
	}
	if len(pathPart) >= 2 && pathPart[1] == ':' && ((pathPart[0] >= 'a' && pathPart[0] <= 'z') || (pathPart[0] >= 'A' && pathPart[0] <= 'Z')) {
		link.InvalidReason = "Windows absolute path is not allowed"
		return link
	}
	if strings.ContainsRune(pathPart, '\\') {
		link.InvalidReason = "backslash path separator is not allowed"
		return link
	}
	if pathPart == "" {
		link.IsLocalOnly = true
		return link
	}

	docDir := path.Dir(docPath)
	joined := path.Clean(path.Join(docDir, pathPart))
	if joined == ".." || strings.HasPrefix(joined, "../") {
		link.InvalidReason = "link target escapes repository root"
		return link
	}
	link.TargetPath = joined
	return link
}

func hasExternalScheme(lower string) bool {
	for _, prefix := range []string{"https://", "http://", "mailto:", "tel:", "ftp://", "ftps://", "data:", "irc://", "ssh://"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}
