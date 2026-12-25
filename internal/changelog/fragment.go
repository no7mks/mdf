package changelog

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/no7mks/mdf/internal/errcode"
)

// AllowedCategories lists the canonical Keep-a-Changelog categories supported by daily fragments.
var AllowedCategories = []string{
	"Added",
	"Changed",
	"Deprecated",
	"Removed",
	"Fixed",
	"Security",
}

// Fragment describes a daily delivery changelog fragment stored at changes/unreleased/<slug>.md.
type Fragment struct {
	Slug      string   `json:"slug"`
	Category  string   `json:"category"`
	Issues    []string `json:"issues,omitempty"`
	Breaking  bool     `json:"breaking,omitempty"`
	Summaries []string `json:"summaries"`
}

// NormalizeCategory validates and normalizes a changelog category name to canonical title case.
func NormalizeCategory(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errcode.New(errcode.ErrInvalidUsage, "category must not be empty")
	}
	for _, cat := range AllowedCategories {
		if strings.EqualFold(trimmed, cat) {
			return cat, nil
		}
	}
	return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid category %q (allowed: %s)", raw, strings.Join(AllowedCategories, ", ")))
}

// FragmentRelPath validates slug and returns the canonical relative path changes/unreleased/<slug>.md.
// It rejects path traversal, disallowed characters, trailing .md, and the reserved README name.
func FragmentRelPath(slug string) (string, error) {
	if slug == "" || strings.TrimSpace(slug) != slug {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid fragment slug %q", slug))
	}
	if slug == "." || slug == ".." || strings.Contains(slug, "..") || strings.ContainsAny(slug, `/\`) {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid fragment slug %q", slug))
	}
	if strings.HasPrefix(slug, ".") || strings.HasPrefix(slug, "-") {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("fragment slug %q must start with an alphanumeric character or '_'", slug))
	}
	if strings.HasSuffix(strings.ToLower(slug), ".md") {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("fragment slug %q must not end with '.md'", slug))
	}
	if strings.EqualFold(slug, "README") {
		return "", errcode.New(errcode.ErrInvalidUsage, "fragment slug 'README' is reserved")
	}
	for i := 0; i < len(slug); i++ {
		c := slug[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == '-'
		if !ok {
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid fragment slug %q: disallowed character %q", slug, c))
		}
	}
	return "changes/unreleased/" + slug + ".md", nil
}

// FormatFragment renders a Fragment into deterministic, ValidateChangeFile-clean Markdown bytes
// that satisfy second-order idempotency with ParseFragment.
func FormatFragment(f Fragment) ([]byte, error) {
	cat := f.Category
	if strings.TrimSpace(cat) == "" {
		cat = "Changed"
	}
	normCat, err := NormalizeCategory(cat)
	if err != nil {
		return nil, err
	}

	if len(f.Summaries) == 0 {
		return nil, errcode.New(errcode.ErrInvalidUsage, "fragment requires at least one non-empty --summary")
	}
	summaries := make([]string, 0, len(f.Summaries))
	for _, raw := range f.Summaries {
		s := strings.TrimSpace(raw)
		if s == "" {
			return nil, errcode.New(errcode.ErrInvalidUsage, "fragment summary must not be empty")
		}
		if strings.ContainsAny(s, "\r\n") {
			return nil, errcode.New(errcode.ErrInvalidUsage, "fragment summary must be a single line")
		}
		summaries = append(summaries, s)
	}

	seenIssues := make(map[string]struct{}, len(f.Issues))
	issues := make([]string, 0, len(f.Issues))
	for _, raw := range f.Issues {
		iss := strings.TrimSpace(raw)
		if iss == "" {
			return nil, errcode.New(errcode.ErrInvalidUsage, "fragment issue reference must not be empty")
		}
		if strings.ContainsAny(iss, "\r\n") {
			return nil, errcode.New(errcode.ErrInvalidUsage, "fragment issue reference must be a single line")
		}
		if _, dup := seenIssues[iss]; dup {
			continue
		}
		seenIssues[iss] = struct{}{}
		issues = append(issues, iss)
	}

	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("category: ")
	b.WriteString(normCat)
	b.WriteByte('\n')
	if f.Breaking {
		b.WriteString("breaking: true\n")
	}
	if len(issues) > 0 {
		b.WriteString("issues:\n")
		for _, iss := range issues {
			b.WriteString("  - ")
			b.WriteString(strconv.Quote(iss))
			b.WriteByte('\n')
		}
	}
	b.WriteString("---\n\n")
	for _, s := range summaries {
		b.WriteString("- ")
		b.WriteString(s)
		b.WriteByte('\n')
	}
	return []byte(b.String()), nil
}

// ParseFragment validates and parses an existing daily fragment file.
// Any format or schema violation returns ERR_CHECK_FAILED.
func ParseFragment(slug string, data []byte) (Fragment, error) {
	relPath := "changes/unreleased/" + slug + ".md"
	if diags := validateMarkdownFragment(data); len(diags) > 0 {
		return Fragment{}, ErrorFromDiagnostics(relPath, diags)
	}

	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(text, "\n")

	frag := Fragment{
		Slug:     slug,
		Category: "Changed",
	}

	bodyStart := 0
	if len(lines) > 0 && lines[0] == "---" {
		endIdx := -1
		for i := 1; i < len(lines); i++ {
			if lines[i] == "---" || lines[i] == "..." {
				endIdx = i
				break
			}
		}
		inIssues := false
		for i := 1; i < endIdx; i++ {
			raw := lines[i]
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			if inIssues && (strings.HasPrefix(raw, " ") || strings.HasPrefix(raw, "\t") || strings.HasPrefix(raw, "-")) {
				if strings.HasPrefix(trimmed, "- ") {
					val := unquoteYAMLScalar(strings.TrimSpace(trimmed[2:]))
					if val != "" {
						frag.Issues = append(frag.Issues, val)
					}
					continue
				}
			}
			inIssues = false
			colon := strings.IndexByte(raw, ':')
			if colon <= 0 {
				continue
			}
			key := strings.TrimSpace(raw[:colon])
			val := strings.TrimSpace(raw[colon+1:])
			switch key {
			case "category":
				normCat, err := NormalizeCategory(unquoteYAMLScalar(val))
				if err != nil {
					return Fragment{}, errcode.New(errcode.ErrCheckFailed, fmt.Sprintf("%s:%d: invalid category %q", relPath, i+1, val))
				}
				frag.Category = normCat
			case "breaking":
				switch strings.ToLower(unquoteYAMLScalar(val)) {
				case "true":
					frag.Breaking = true
				case "false":
					frag.Breaking = false
				default:
					return Fragment{}, errcode.New(errcode.ErrCheckFailed, fmt.Sprintf("%s:%d: invalid boolean breaking value %q", relPath, i+1, val))
				}
			case "issues":
				if val == "" {
					inIssues = true
				} else if strings.HasPrefix(val, "[") && strings.HasSuffix(val, "]") {
					inner := strings.TrimSpace(val[1 : len(val)-1])
					if inner != "" {
						for _, part := range strings.Split(inner, ",") {
							item := unquoteYAMLScalar(strings.TrimSpace(part))
							if item != "" {
								frag.Issues = append(frag.Issues, item)
							}
						}
					}
				} else {
					frag.Issues = append(frag.Issues, unquoteYAMLScalar(val))
				}
			}
		}
		bodyStart = endIdx + 1
	}

	for i := bodyStart; i < len(lines); i++ {
		raw := lines[i]
		if strings.HasPrefix(raw, "- ") || strings.HasPrefix(raw, "* ") {
			s := strings.TrimSpace(raw[2:])
			if s != "" {
				frag.Summaries = append(frag.Summaries, s)
			}
		}
	}
	if len(frag.Summaries) == 0 {
		return Fragment{}, errcode.New(errcode.ErrCheckFailed, fmt.Sprintf("%s: fragment must contain at least one bullet summary", relPath))
	}
	return frag, nil
}

func unquoteYAMLScalar(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		if uq, err := strconv.Unquote(s); err == nil {
			return uq
		}
	}
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'")
	}
	return s
}

// WriteFragmentIdempotent atomically writes a validated daily fragment to changes/unreleased/<slug>.md.
// When the target file already exists with identical bytes, it performs zero writes, zero mtime changes,
// and creates zero temporary files. Ancestor symlink escapes and non-regular targets are rejected.
func WriteFragmentIdempotent(repoRoot, slug string, data []byte) (relPath string, written bool, err error) {
	relPath, err = FragmentRelPath(slug)
	if err != nil {
		return "", false, err
	}
	if diags := ValidateChangeFile(relPath, data); len(diags) > 0 {
		return "", false, ErrorFromDiagnostics(relPath, diags)
	}

	realRoot, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		return "", false, errcode.Wrap(errcode.ErrInternal, "resolve repository root", err)
	}
	realRoot = filepath.Clean(realRoot)
	rootPrefix := realRoot + string(os.PathSeparator)

	// Verify every existing ancestor component stays strictly inside realRoot.
	for _, relDir := range []string{"changes", filepath.Join("changes", "unreleased")} {
		dirPath := filepath.Join(repoRoot, relDir)
		info, lstatErr := os.Lstat(dirPath)
		if lstatErr != nil {
			if errors.Is(lstatErr, os.ErrNotExist) {
				break
			}
			return "", false, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("stat %q", relDir), lstatErr)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			resolved, evalErr := filepath.EvalSymlinks(dirPath)
			if evalErr == nil {
				resolved = filepath.Clean(resolved)
				if resolved != realRoot && !strings.HasPrefix(resolved, rootPrefix) {
					return "", false, errcode.New(errcode.ErrInternal, fmt.Sprintf("directory %q escapes repository root via symlink", relDir))
				}
			}
			if !info.IsDir() {
				return "", false, errcode.New(errcode.ErrInternal, fmt.Sprintf("path %q is not a directory", relDir))
			}
		}
		resolved, evalErr := filepath.EvalSymlinks(dirPath)
		if evalErr != nil {
			return "", false, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("resolve %q", relDir), evalErr)
		}
		resolved = filepath.Clean(resolved)
		if resolved != realRoot && !strings.HasPrefix(resolved, rootPrefix) {
			return "", false, errcode.New(errcode.ErrInternal, fmt.Sprintf("directory %q escapes repository root via symlink", relDir))
		}
	}

	fullPath := filepath.Join(repoRoot, filepath.FromSlash(relPath))
	if info, lstatErr := os.Lstat(fullPath); lstatErr == nil {
		if !info.Mode().IsRegular() {
			return "", false, errcode.New(errcode.ErrInternal, fmt.Sprintf("target fragment %q is not a regular file", relPath))
		}
		existing, readErr := os.ReadFile(fullPath)
		if readErr != nil {
			return "", false, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("read existing fragment %q", relPath), readErr)
		}
		if bytes.Equal(existing, data) {
			return relPath, false, nil
		}
	} else if !errors.Is(lstatErr, os.ErrNotExist) {
		return "", false, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("stat target fragment %q", relPath), lstatErr)
	}

	parentDir := filepath.Dir(fullPath)
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return "", false, errcode.Wrap(errcode.ErrInternal, "create changes/unreleased directory", err)
	}
	resolvedParent, err := filepath.EvalSymlinks(parentDir)
	if err != nil {
		return "", false, errcode.Wrap(errcode.ErrInternal, "resolve changes/unreleased directory", err)
	}
	resolvedParent = filepath.Clean(resolvedParent)
	if resolvedParent != realRoot && !strings.HasPrefix(resolvedParent, rootPrefix) {
		return "", false, errcode.New(errcode.ErrInternal, "changes/unreleased escapes repository root via symlink")
	}

	tmp, err := os.CreateTemp(parentDir, ".tmp-frag-*")
	if err != nil {
		return "", false, errcode.Wrap(errcode.ErrInternal, "create temporary fragment file", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return "", false, errcode.Wrap(errcode.ErrInternal, "write temporary fragment file", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return "", false, errcode.Wrap(errcode.ErrInternal, "sync temporary fragment file", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", false, errcode.Wrap(errcode.ErrInternal, "close temporary fragment file", err)
	}
	if err := os.Rename(tmpName, fullPath); err != nil {
		_ = os.Remove(tmpName)
		return "", false, errcode.Wrap(errcode.ErrInternal, "rename temporary fragment file", err)
	}
	return relPath, true, nil
}
