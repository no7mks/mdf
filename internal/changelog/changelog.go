package changelog

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/no7mks/mdf/internal/errcode"
)

// Diagnostic reports a deterministic format invariant violation in CHANGELOG.md or changes/**.
type Diagnostic struct {
	Line    int
	Message string
}

// Subsection represents an optional ### <Category> group inside a changelog version section.
type Subsection struct {
	Name  string
	Items []string
}

// Section represents a single ## Unreleased or ## <SemVer> section in CHANGELOG.md.
type Section struct {
	Heading     string
	Unreleased  bool
	RawVersion  string
	NormVersion string
	Date        string
	DirectItems []string
	Subsections []Subsection
}

// Document represents a parsed root CHANGELOG.md.
type Document struct {
	Title    string
	Preamble []string
	Sections []Section
}

// ErrorFromDiagnostics converts non-empty diagnostics into a structured ErrCheckFailed error.
func ErrorFromDiagnostics(relPath string, diags []Diagnostic) error {
	if len(diags) == 0 {
		return nil
	}
	return errcode.New(errcode.ErrCheckFailed, fmt.Sprintf("%s:%d: %s", relPath, diags[0].Line, diags[0].Message))
}

// Parse parses root CHANGELOG.md and returns the structured Document plus any format diagnostics.
func Parse(data []byte) (Document, []Diagnostic) {
	if !utf8.Valid(data) {
		return Document{}, []Diagnostic{{Line: 1, Message: "CHANGELOG.md must be valid UTF-8"}}
	}
	text := string(data)
	if strings.IndexByte(text, '\r') >= 0 {
		text = strings.ReplaceAll(text, "\r\n", "\n")
	}
	lines := strings.Split(text, "\n")

	var (
		doc         Document
		diags       []Diagnostic
		seenTitle   bool
		seenUnrel   bool
		seenVers    = make(map[string]int)
		curSec      *Section
		curSecLine  int
		curSub      *Subsection
		seenSubs    map[string]bool
		curItemList *[]string
	)

	finalizeSection := func() {
		if curSec == nil {
			return
		}
		itemCount := len(curSec.DirectItems)
		for _, sub := range curSec.Subsections {
			itemCount += len(sub.Items)
		}
		if !curSec.Unreleased && curSec.NormVersion != "" && itemCount == 0 {
			diags = append(diags, Diagnostic{
				Line:    curSecLine,
				Message: fmt.Sprintf("released version section %q must contain at least one item", curSec.Heading),
			})
		}
		doc.Sections = append(doc.Sections, *curSec)
		curSec = nil
		curSub = nil
		curItemList = nil
	}

	for i, raw := range lines {
		lineNo := i + 1
		trimmed := strings.TrimSpace(raw)

		if !seenTitle {
			if trimmed == "" {
				continue
			}
			if !strings.HasPrefix(trimmed, "# ") || !strings.EqualFold(strings.TrimSpace(trimmed[2:]), "changelog") {
				diags = append(diags, Diagnostic{
					Line:    lineNo,
					Message: fmt.Sprintf("first non-empty line must be '# Changelog', got %q", trimmed),
				})
				doc.Title = trimmed
			} else {
				doc.Title = strings.TrimSpace(trimmed[2:])
			}
			seenTitle = true
			continue
		}

		if strings.HasPrefix(raw, "## ") {
			finalizeSection()
			heading := strings.TrimSpace(raw[3:])
			sec := Section{Heading: heading}
			curSec = &sec
			curSecLine = lineNo
			seenSubs = make(map[string]bool)
			curSub = nil
			curItemList = &curSec.DirectItems

			if isUnreleasedHeading(heading) {
				sec.Unreleased = true
				if seenUnrel {
					diags = append(diags, Diagnostic{
						Line:    lineNo,
						Message: "duplicate Unreleased section in CHANGELOG.md",
					})
				}
				seenUnrel = true
				continue
			}
			rawVer, normVer, date, ok := parseVersionHeading(heading)
			if !ok {
				diags = append(diags, Diagnostic{
					Line:    lineNo,
					Message: fmt.Sprintf("invalid section heading %q (expected 'Unreleased' or SemVer)", heading),
				})
				continue
			}
			sec.RawVersion = rawVer
			sec.NormVersion = normVer
			sec.Date = date
			if prevLine, dup := seenVers[normVer]; dup {
				diags = append(diags, Diagnostic{
					Line:    lineNo,
					Message: fmt.Sprintf("duplicate version %q (normalized %q already declared at line %d)", rawVer, normVer, prevLine),
				})
			} else {
				seenVers[normVer] = lineNo
			}
			continue
		}

		if curSec == nil {
			if trimmed != "" {
				doc.Preamble = append(doc.Preamble, raw)
			}
			continue
		}

		if strings.HasPrefix(raw, "### ") {
			cat := strings.TrimSpace(raw[4:])
			if cat == "" {
				diags = append(diags, Diagnostic{Line: lineNo, Message: "empty '###' subsection heading"})
				continue
			}
			key := strings.ToLower(cat)
			if seenSubs[key] {
				diags = append(diags, Diagnostic{
					Line:    lineNo,
					Message: fmt.Sprintf("duplicate subsection %q within section %q", cat, curSec.Heading),
				})
			} else {
				seenSubs[key] = true
			}
			curSec.Subsections = append(curSec.Subsections, Subsection{Name: cat})
			curSub = &curSec.Subsections[len(curSec.Subsections)-1]
			curItemList = &curSub.Items
			continue
		}

		// List items (- or *) and indented continuation/sub-bullet lines.
		if strings.HasPrefix(raw, "- ") || strings.HasPrefix(raw, "* ") {
			item := strings.TrimSpace(raw[2:])
			*curItemList = append(*curItemList, item)
			continue
		}
		if (strings.HasPrefix(raw, "  ") || strings.HasPrefix(raw, "\t")) && trimmed != "" && len(*curItemList) > 0 {
			idx := len(*curItemList) - 1
			(*curItemList)[idx] += "\n" + raw
		}
	}
	finalizeSection()

	if !seenTitle {
		diags = append(diags, Diagnostic{Line: 1, Message: "CHANGELOG.md is empty; expected '# Changelog'"})
	}
	return doc, diags
}

// Format renders doc into a deterministic, idempotent Markdown CHANGELOG.md byte slice.
func Format(doc Document) []byte {
	var b strings.Builder
	title := doc.Title
	if title == "" {
		title = "Changelog"
	}
	b.WriteString("# ")
	b.WriteString(title)
	b.WriteByte('\n')

	if len(doc.Preamble) > 0 {
		b.WriteByte('\n')
		for _, p := range doc.Preamble {
			b.WriteString(p)
			b.WriteByte('\n')
		}
	}

	for _, sec := range doc.Sections {
		b.WriteString("\n## ")
		if sec.Heading != "" {
			b.WriteString(sec.Heading)
		} else if sec.Unreleased {
			b.WriteString("Unreleased")
		} else {
			b.WriteString(sec.RawVersion)
			if sec.Date != "" {
				b.WriteString(" - ")
				b.WriteString(sec.Date)
			}
		}
		b.WriteByte('\n')

		if len(sec.DirectItems) > 0 {
			b.WriteByte('\n')
			for _, it := range sec.DirectItems {
				b.WriteString("- ")
				b.WriteString(it)
				b.WriteByte('\n')
			}
		}

		for _, sub := range sec.Subsections {
			b.WriteString("\n### ")
			b.WriteString(sub.Name)
			b.WriteByte('\n')
			if len(sub.Items) > 0 {
				b.WriteByte('\n')
				for _, it := range sub.Items {
					b.WriteString("- ")
					b.WriteString(it)
					b.WriteByte('\n')
				}
			}
		}
	}
	return []byte(b.String())
}

// ValidateChangeFile validates a single file under changes/** (daily fragments and <semver>/ archives).
func ValidateChangeFile(relPath string, data []byte) []Diagnostic {
	if !strings.HasPrefix(relPath, "changes/") {
		return nil
	}
	rest := strings.TrimPrefix(relPath, "changes/")
	if rest == "" || rest == "README.md" || rest == "fragments/README.md" || rest == "unreleased/README.md" {
		return nil
	}

	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		// changes/*.md daily fragment
		if strings.HasSuffix(rest, ".md") {
			return validateMarkdownFragment(data)
		}
		return nil
	}

	subdir := rest[:slash]
	subFile := rest[slash+1:]
	if subdir == "fragments" || subdir == "unreleased" {
		if strings.HasSuffix(subFile, ".md") {
			return validateMarkdownFragment(data)
		}
		return nil
	}

	// Version archive subdirectory: changes/<semver>/**
	var diags []Diagnostic
	if _, ok := NormalizeSemVer(subdir); !ok {
		diags = append(diags, Diagnostic{
			Line:    1,
			Message: fmt.Sprintf("changes archive directory %q must be a valid SemVer name", subdir),
		})
	}
	switch {
	case strings.HasSuffix(subFile, ".md"):
		diags = append(diags, validateMarkdownFragment(data)...)
	case strings.HasSuffix(subFile, ".json"):
		if !utf8.Valid(data) {
			diags = append(diags, Diagnostic{Line: 1, Message: "JSON archive file must be valid UTF-8"})
		} else if !json.Valid(data) {
			diags = append(diags, Diagnostic{Line: 1, Message: "invalid JSON syntax in archive file"})
		}
	}
	return diags
}

func validateMarkdownFragment(data []byte) []Diagnostic {
	if !utf8.Valid(data) {
		return []Diagnostic{{Line: 1, Message: "change fragment must be valid UTF-8"}}
	}
	text := string(data)
	if strings.IndexByte(text, '\r') >= 0 {
		text = strings.ReplaceAll(text, "\r\n", "\n")
	}
	if strings.TrimSpace(text) == "" {
		return []Diagnostic{{Line: 1, Message: "change fragment must not be empty"}}
	}

	lines := strings.Split(text, "\n")
	if lines[0] != "---" {
		return nil
	}

	endIdx := -1
	for i := 1; i < len(lines); i++ {
		if lines[i] == "---" || lines[i] == "..." {
			endIdx = i
			break
		}
	}
	if endIdx < 0 {
		return []Diagnostic{{Line: 1, Message: "unclosed YAML frontmatter in change fragment"}}
	}

	// Tolerant frontmatter validation: allow multiline/folded scalars (>- / | / >),
	// lists (- item), comments, blank lines, and top-level key: value lines.
	var diags []Diagnostic
	for i := 1; i < endIdx; i++ {
		raw := lines[i]
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		isIndented := raw[0] == ' ' || raw[0] == '\t'
		if isIndented {
			// Indented continuation of block scalar, list item, or nested mapping.
			continue
		}
		if raw[0] == '-' && (len(raw) == 1 || raw[1] == ' ') {
			continue
		}
		colon := strings.IndexByte(raw, ':')
		if colon <= 0 {
			diags = append(diags, Diagnostic{
				Line:    i + 1,
				Message: fmt.Sprintf("invalid frontmatter line %q (expected 'key: value')", trimmed),
			})
			continue
		}
	}
	return diags
}

func isUnreleasedHeading(h string) bool {
	s := strings.TrimSpace(h)
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	return strings.EqualFold(s, "unreleased")
}

func parseVersionHeading(h string) (rawVer, normVer, date string, ok bool) {
	s := strings.TrimSpace(h)
	if s == "" {
		return "", "", "", false
	}

	// Format 1: [v1.2.3] - YYYY-MM-DD or [1.2.3]
	if strings.HasPrefix(s, "[") {
		end := strings.IndexByte(s, ']')
		if end <= 1 {
			return "", "", "", false
		}
		rawVer = strings.TrimSpace(s[1:end])
		rest := strings.TrimSpace(s[end+1:])
		if rest != "" {
			if strings.HasPrefix(rest, "-") {
				date = strings.TrimSpace(rest[1:])
			} else if strings.HasPrefix(rest, "(") && strings.HasSuffix(rest, ")") {
				date = strings.TrimSpace(rest[1 : len(rest)-1])
			} else {
				return "", "", "", false
			}
		}
	} else {
		// Format 2: v1.2.3, v1.2.3 - YYYY-MM-DD, v1.2.3 (YYYY-MM-DD)
		fields := strings.SplitN(s, " ", 2)
		rawVer = fields[0]
		if len(fields) == 2 {
			rest := strings.TrimSpace(fields[1])
			if strings.HasPrefix(rest, "-") {
				date = strings.TrimSpace(rest[1:])
			} else if strings.HasPrefix(rest, "(") && strings.HasSuffix(rest, ")") {
				date = strings.TrimSpace(rest[1 : len(rest)-1])
			} else {
				return "", "", "", false
			}
		}
	}

	normVer, ok = NormalizeSemVer(rawVer)
	if !ok {
		return "", "", "", false
	}
	if date != "" && !isISODate(date) {
		return "", "", "", false
	}
	return rawVer, normVer, date, true
}

// NormalizeSemVer validates a SemVer 2.0 string (with optional leading 'v') and returns
// the canonical normalized version without the leading 'v'.
func NormalizeSemVer(raw string) (string, bool) {
	s := strings.TrimPrefix(strings.TrimSpace(raw), "v")
	if s == "" {
		return "", false
	}
	// Strip optional +build metadata.
	if plus := strings.IndexByte(s, '+'); plus >= 0 {
		build := s[plus+1:]
		if !isValidDotIdentifiers(build, false) {
			return "", false
		}
		s = s[:plus]
	}
	// Strip optional -prerelease.
	pre := ""
	if dash := strings.IndexByte(s, '-'); dash >= 0 {
		pre = s[dash+1:]
		if !isValidDotIdentifiers(pre, true) {
			return "", false
		}
		s = s[:dash]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return "", false
	}
	for _, p := range parts {
		if !isValidNumericIdent(p) {
			return "", false
		}
	}
	norm := strings.TrimPrefix(strings.TrimSpace(raw), "v")
	return norm, true
}

func isValidNumericIdent(s string) bool {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isValidDotIdentifiers(s string, noLeadingZeroNumeric bool) bool {
	if s == "" {
		return false
	}
	for _, part := range strings.Split(s, ".") {
		if part == "" {
			return false
		}
		allDigits := true
		for i := 0; i < len(part); i++ {
			c := part[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-') {
				return false
			}
			if c < '0' || c > '9' {
				allDigits = false
			}
		}
		if noLeadingZeroNumeric && allDigits && len(part) > 1 && part[0] == '0' {
			return false
		}
	}
	return true
}

func isISODate(s string) bool {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return false
	}
	for i := 0; i < 10; i++ {
		if i == 4 || i == 7 {
			continue
		}
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
