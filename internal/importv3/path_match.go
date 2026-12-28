package importv3

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/no7mks/mdf/internal/check"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

type v3PathRecord struct {
	SourceKey      string
	Field          string // "sourceset" | "contracts" | "extra_inputs"
	Module         string
	Pattern        string
	PatternKind    string // "literal" | "recursive_prefix" | "single_level_glob" | "recursive_glob" | "mid_glob"
	V3Matched      []string
	MappedPaths    []string
	ModulePrefixes []string // effective module paths for extra_inputs coverage dedup
}

type v3GeneratedSource struct {
	DocPath    string
	SourcePath string
	Generator  string
	Invalid    bool
}

func validateV3PatternPath(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsRune(s, '\x00') || strings.ContainsRune(s, '\\') {
		return "", errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("invalid v3 path pattern %q", raw))
	}
	if strings.HasPrefix(s, "/") || (len(s) >= 2 && s[1] == ':' && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z'))) {
		return "", errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("v3 path pattern %q must be repository-relative", raw))
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." {
			return "", errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("v3 path pattern %q escapes repository root", raw))
		}
	}
	return s, nil
}

func classifyV3Pattern(raw string, tree gitprobe.TreeView, dirs map[string]struct{}) (kind, base string) {
	s := strings.TrimSpace(raw)
	if norm, err := config.NormalizeRepoPath(s); err == nil && refExists(norm, tree, dirs) {
		return "literal", norm
	}

	trimmed := s
	hadRecursiveSuffix := false
	for strings.HasSuffix(trimmed, "/**") {
		hadRecursiveSuffix = true
		trimmed = strings.TrimSuffix(trimmed, "/**")
	}
	if trimmed == "" {
		trimmed = "."
	}
	if hadRecursiveSuffix {
		if norm, err := config.NormalizeRepoPath(trimmed); err == nil {
			if !strings.ContainsAny(trimmed, "*?[") || refExists(norm, tree, dirs) {
				return "recursive_prefix", norm
			}
		}
		return "mid_glob", trimmed
	}

	if !strings.ContainsAny(s, "*?[") {
		if norm, err := config.NormalizeRepoPath(s); err == nil {
			return "literal", norm
		}
		return "literal", path.Clean(s)
	}
	if strings.Contains(s, "**") {
		return "recursive_glob", s
	}
	if sl := strings.LastIndexByte(s, '/'); sl >= 0 {
		dirPart := s[:sl]
		if !strings.ContainsAny(dirPart, "*?[") {
			return "single_level_glob", s
		}
		if norm, err := config.NormalizeRepoPath(dirPart); err == nil && refExists(norm, tree, dirs) {
			return "single_level_glob", s
		}
		return "mid_glob", s
	}
	return "single_level_glob", s
}

// compileV3Fnmatch compiles a v3 sourceset / extra_inputs / tests pattern matching
// Python's fnmatch.fnmatchcase semantics: trailing /** is a directory prefix,
// /**/ matches zero or more directory segments, and * / ? cross '/'.
// Patterns without '/' also match against the file basename.
func compileV3Fnmatch(raw string) (func(string) bool, error) {
	s, err := validateV3PatternPath(raw)
	if err != nil {
		return nil, err
	}
	checkBase := !strings.Contains(s, "/")

	trimmed := s
	hadRecursiveSuffix := false
	for strings.HasSuffix(trimmed, "/**") {
		hadRecursiveSuffix = true
		trimmed = strings.TrimSuffix(trimmed, "/**")
	}
	if hadRecursiveSuffix {
		if trimmed == "" {
			trimmed = "."
		}
		if !strings.ContainsAny(trimmed, "*?[") {
			norm, nErr := config.NormalizeRepoPath(trimmed)
			if nErr != nil {
				return nil, nErr
			}
			return func(p string) bool {
				return scope.PathMatchesPrefix(p, norm)
			}, nil
		}
	}

	clean := strings.TrimPrefix(s, "./")
	var reBuf strings.Builder
	reBuf.WriteString("(?s)^")
	for i := 0; i < len(clean); {
		switch {
		case strings.HasPrefix(clean[i:], "/**/"):
			reBuf.WriteString("(?:/|/.*/)")
			i += 4
		case strings.HasPrefix(clean[i:], "/**") && i+3 == len(clean):
			reBuf.WriteString("(?:/.*)?")
			i += 3
		case i == 0 && strings.HasPrefix(clean, "**/"):
			reBuf.WriteString("(?:.*/)?")
			i += 3
		case clean[i] == '*':
			for i+1 < len(clean) && clean[i+1] == '*' {
				i++
			}
			reBuf.WriteString(".*")
			i++
		case clean[i] == '?':
			reBuf.WriteByte('.')
			i++
		case clean[i] == '[':
			end := i + 1
			if end < len(clean) && (clean[end] == '!' || clean[end] == '^') {
				end++
			}
			if end < len(clean) && clean[end] == ']' {
				end++
			}
			for end < len(clean) && clean[end] != ']' {
				end++
			}
			if end >= len(clean) {
				reBuf.WriteString(`\[`)
				i++
				continue
			}
			content := clean[i+1 : end]
			reBuf.WriteByte('[')
			if strings.HasPrefix(content, "!") {
				reBuf.WriteByte('^')
				content = content[1:]
			} else if strings.HasPrefix(content, "^") {
				reBuf.WriteByte('^')
				content = content[1:]
			}
			for j := 0; j < len(content); j++ {
				if content[j] == '\\' {
					reBuf.WriteString(`\\`)
				} else {
					reBuf.WriteByte(content[j])
				}
			}
			reBuf.WriteByte(']')
			i = end + 1
		default:
			reBuf.WriteString(regexp.QuoteMeta(clean[i : i+1]))
			i++
		}
	}
	reBuf.WriteByte('$')

	re, rErr := regexp.Compile(reBuf.String())
	if rErr != nil {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("invalid v3 path pattern %q: %v", raw, rErr))
	}
	return func(p string) bool {
		if re.MatchString(p) {
			return true
		}
		if checkBase && re.MatchString(path.Base(p)) {
			return true
		}
		return false
	}, nil
}

func collectMatchedFiles(candFiles []string, match func(string) bool) []string {
	var out []string
	for _, f := range candFiles {
		if match(f) {
			out = append(out, f)
		}
	}
	return out
}

func collectPrefixFiles(candFiles []string, prefixes []string) []string {
	if len(prefixes) == 0 {
		return nil
	}
	var out []string
	for _, f := range candFiles {
		if scope.MatchesAnyPrefix(f, prefixes) {
			out = append(out, f)
		}
	}
	return out
}

func diffStringSlices(a, b []string) []string {
	if len(a) == 0 {
		return nil
	}
	inB := make(map[string]struct{}, len(b))
	for _, x := range b {
		inB[x] = struct{}{}
	}
	var out []string
	for _, x := range a {
		if _, ok := inB[x]; !ok {
			out = append(out, x)
		}
	}
	return out
}

func compactPathList(paths []string, limit int) string {
	if len(paths) == 0 {
		return ""
	}
	if limit <= 0 || len(paths) <= limit {
		return strings.Join(paths, ", ")
	}
	return fmt.Sprintf("%s (+%d more)", strings.Join(paths[:limit], ", "), len(paths)-limit)
}

func expandContractsPattern(raw string, tree gitprobe.TreeView, dirs map[string]struct{}, candFiles []string) (matched []string, kind string, err error) {
	s, err := validateV3PatternPath(raw)
	if err != nil {
		return nil, "", err
	}
	kind, base := classifyV3Pattern(s, tree, dirs)
	if kind == "literal" || kind == "recursive_prefix" {
		if refExists(base, tree, dirs) {
			return []string{base}, kind, nil
		}
		return nil, kind, nil
	}
	// v3 contracts: segment glob (* single segment, ** 0..N segments) — never truncate to parent directory.
	cleanPat := path.Clean(s)
	for _, f := range candFiles {
		ok, mErr := factindex.MatchSegmentGlob(cleanPat, f)
		if mErr != nil {
			return nil, kind, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("invalid v3 contract glob %q: %v", raw, mErr))
		}
		if ok {
			matched = append(matched, f)
		}
	}
	sort.Strings(matched)
	return matched, kind, nil
}

func expandInputPattern(raw string, tree gitprobe.TreeView, dirs map[string]struct{}, candFiles []string) (matched []string, kind string, nonEquiv bool, err error) {
	s, err := validateV3PatternPath(raw)
	if err != nil {
		return nil, "", false, err
	}
	kind, base := classifyV3Pattern(s, tree, dirs)
	if kind == "literal" || kind == "recursive_prefix" {
		if refExists(base, tree, dirs) {
			return []string{base}, kind, false, nil
		}
		return nil, kind, false, nil
	}
	matchFn, cErr := compileV3Fnmatch(s)
	if cErr != nil {
		return nil, kind, false, cErr
	}
	matched = collectMatchedFiles(candFiles, matchFn)
	return matched, kind, true, nil
}

func enrichWithCandidateIndex(
	an *v3Analysis,
	targetCfg config.RepoConfig,
	candTree gitprobe.TreeView,
	candIdx *factindex.Index,
	diffs []AdaptationDiff,
	unmapped []string,
	warnings []string,
) ([]AdaptationDiff, []string, []string) {
	outDiffs := append([]AdaptationDiff(nil), diffs...)
	outUnmapped := append([]string(nil), unmapped...)
	outWarnings := append([]string(nil), warnings...)

	unownedSet := make(map[string]struct{})
	if candIdx != nil {
		for _, p := range candIdx.UnownedSources {
			unownedSet[p] = struct{}{}
		}
	}

	// 1. Evaluate path match records against v3 semantics, v4 candidate coverage, and candidate index ownership.
	for _, rec := range an.PathRecords {
		isGlob := rec.PatternKind != "literal" && rec.PatternKind != "recursive_prefix"
		var (
			v4Matched      []string
			widened        []string
			omitted        []string
			ownershipDiffs []string
		)
		switch rec.Field {
		case "contracts":
			v4Matched = collectPrefixFiles(an.CandFiles, rec.MappedPaths)
			if isGlob {
				widened = diffStringSlices(v4Matched, rec.V3Matched)
				omitted = diffStringSlices(rec.V3Matched, v4Matched)
			}
			if candIdx != nil {
				for _, f := range rec.V3Matched {
					if _, ok := candIdx.Contracts[f]; !ok {
						ownershipDiffs = append(ownershipDiffs, fmt.Sprintf("%s not in v4 contracts index", f))
						continue
					}
					if owner := candIdx.SourceModule[f]; owner != "" && owner != rec.Module {
						ownershipDiffs = append(ownershipDiffs, fmt.Sprintf("%s owned by module %q (declared by %q)", f, owner, rec.Module))
					}
				}
			}
		case "sourceset":
			v4Matched = collectPrefixFiles(an.CandFiles, rec.MappedPaths)
			if isGlob {
				widened = diffStringSlices(v4Matched, rec.V3Matched)
				omitted = diffStringSlices(rec.V3Matched, v4Matched)
			}
			if candIdx != nil {
				for _, f := range rec.V3Matched {
					if owner, ok := candIdx.SourceModule[f]; ok && owner != rec.Module {
						ownershipDiffs = append(ownershipDiffs, fmt.Sprintf("%s reassigned to module %q (was %q)", f, owner, rec.Module))
					} else if _, unowned := unownedSet[f]; unowned {
						ownershipDiffs = append(ownershipDiffs, fmt.Sprintf("%s is unowned in candidate index", f))
					}
				}
			}
		case "extra_inputs":
			for _, f := range an.CandFiles {
				if scope.MatchesAnyExtraInput(f, rec.MappedPaths) {
					v4Matched = append(v4Matched, f)
					continue
				}
				if len(rec.ModulePrefixes) > 0 && !scope.IsHardIsolated(f, false) && f != ".mdf/config.yaml" && scope.MatchesAnyPrefix(f, rec.ModulePrefixes) {
					if slices.Contains(rec.V3Matched, f) {
						v4Matched = append(v4Matched, f)
					}
				}
			}
			if isGlob {
				widened = diffStringSlices(v4Matched, rec.V3Matched)
				omitted = diffStringSlices(rec.V3Matched, v4Matched)
			}
		}

		// Zero noise for equivalent literal/recursive_prefix with no range or ownership drift.
		if !isGlob && len(widened) == 0 && len(omitted) == 0 && len(ownershipDiffs) == 0 {
			continue
		}

		var parts []string
		parts = append(parts, fmt.Sprintf("pattern_kind=%s", rec.PatternKind))
		if isGlob {
			parts = append(parts, "snapshot expanded from current tree; future new files will NOT match automatically")
		}
		if len(widened) > 0 {
			parts = append(parts, fmt.Sprintf("widened: %s", compactPathList(widened, 5)))
		}
		if len(omitted) > 0 {
			parts = append(parts, fmt.Sprintf("omitted: %s", compactPathList(omitted, 5)))
		}
		if len(ownershipDiffs) > 0 {
			parts = append(parts, fmt.Sprintf("ownership: %s", compactPathList(ownershipDiffs, 5)))
		}
		switch rec.Field {
		case "contracts":
			parts = append(parts, "fix: keep exact contract paths in .mdf/config.yaml contracts: (or use a dedicated directory prefix only if all files inside are contracts); update contracts: when adding new matching files")
			outUnmapped = append(outUnmapped, fmt.Sprintf("%s non-equivalent glob (%s): %s", rec.SourceKey, rec.PatternKind, rec.Pattern))
		case "sourceset":
			parts = append(parts, fmt.Sprintf("fix: update modules.%s.paths in .mdf/config.yaml when adding new matching files (or use a directory prefix only if the whole directory belongs to %s)", rec.Module, rec.Module))
			outUnmapped = append(outUnmapped, fmt.Sprintf("%s non-equivalent glob (%s): %s", rec.SourceKey, rec.PatternKind, rec.Pattern))
		case "extra_inputs":
			parts = append(parts, fmt.Sprintf("fix: maintain modules.%s.extra_inputs manually for future matching files (non-isolated paths already covered by the module are omitted)", rec.Module))
			outUnmapped = append(outUnmapped, fmt.Sprintf("%s non-equivalent glob expanded (future matches must be added to extra_inputs): %s", rec.SourceKey, rec.Pattern))
		}

		outDiffs = append(outDiffs, AdaptationDiff{
			SourceKey:   rec.SourceKey,
			Original:    rec.Pattern,
			Replacement: strings.Join(rec.MappedPaths, ", "),
			Diff:        strings.Join(parts, "; "),
			Status:      "needs_adaptation",
		})
	}

	// 2. Verify generated.source reachability in the candidate factindex (never auto-add to contracts).
	if candIdx != nil {
		for _, gs := range an.GeneratedSources {
			if !gs.Invalid {
				_, isFact := candIdx.FactDocs[gs.DocPath]
				if isFact && slices.Contains(candIdx.SourceExactDocs[gs.SourcePath], gs.DocPath) {
					continue
				}
			}
			var reason string
			inModulePrefix := false
			for _, mc := range targetCfg.Modules {
				if scope.MatchesAnyPrefix(gs.SourcePath, mc.EffectivePaths()) {
					inModulePrefix = true
					break
				}
			}
			switch {
			case gs.Invalid:
				reason = fmt.Sprintf("generated.source %q is not a valid repo-relative path", gs.SourcePath)
			case func() bool {
				e, ok := candTree.Get(gs.SourcePath)
				return !ok || !factindex.IsRegularMode(e.Mode)
			}():
				reason = fmt.Sprintf("generated.source %q is missing or removed in candidate tree", gs.SourcePath)
			case func() bool {
				_, ok := candIdx.FactDocs[gs.DocPath]
				return !ok
			}():
				reason = fmt.Sprintf("fact doc %q is not indexed under fact_roots; tracks alone will not trigger fa", gs.DocPath)
			case func() bool {
				_, inC := candIdx.Contracts[gs.SourcePath]
				_, inM := candIdx.SourceModule[gs.SourcePath]
				return inC || inM
			}():
				reason = fmt.Sprintf("tracks in %q did not link tracked path %q in candidate index", gs.DocPath, gs.SourcePath)
			case inModulePrefix:
				reason = fmt.Sprintf("%q falls under a module path but is excluded from source indexing by default rules (generated/test/hard-isolated/disposable_ignored/.md); tracks alone will not trigger fa", gs.SourcePath)
			default:
				reason = fmt.Sprintf("%q is outside both contracts: and all modules.<name>.paths:; tracks alone will not trigger fa", gs.SourcePath)
			}

			var opts []string
			if !gs.Invalid {
				opts = append(opts, fmt.Sprintf("add %q to contracts: in .mdf/config.yaml and verify with mdf fa --quick", gs.SourcePath))
				if !inModulePrefix {
					opts = append(opts, fmt.Sprintf("or add %q to the owning modules.<name>.paths: if it is a normal source file", gs.SourcePath))
				}
			}
			opts = append(opts, "or keep manual review only (do not treat tracks injection alone as complete)")

			srcKey := fmt.Sprintf("generated.source (%s)", gs.DocPath)
			diffMsg := fmt.Sprintf("unreachable for fa: %s; options: %s", reason, strings.Join(opts, "; "))
			outUnmapped = append(outUnmapped, fmt.Sprintf("generated.source unreachable (%s: %s)", gs.DocPath, gs.SourcePath))
			outDiffs = append(outDiffs, AdaptationDiff{
				SourceKey: srcKey,
				Original:  gs.SourcePath,
				Diff:      diffMsg,
				Status:    "needs_adaptation",
			})
			outWarnings = append(outWarnings, fmt.Sprintf("%s: %s (not auto-added to contracts)", srcKey, diffMsg))
		}
	}

	return outDiffs, dedupeSortedStrings(outUnmapped), outWarnings
}

func findingFixHint(f check.Finding) string {
	switch f.Rule {
	case check.RuleDeadLink:
		if strings.Contains(f.Message, "mdf_entry.py") {
			return "replace the removed mdf_entry.py link with inline code or a pinned reference (do not leave a broken link)"
		}
		return fmt.Sprintf("fix or remove the broken link in %s", f.Path)
	case check.RuleUnownedSource:
		return "add the path to the owning module in .mdf/modules.yaml (or .mdf/config.yaml)"
	case check.RuleUndocumentedModule:
		return "add a matching fact doc under docs/system/ or declare docs: none"
	case check.RuleConfigRefMissing:
		return "fix the missing path in .mdf/modules.yaml or .mdf/config.yaml"
	case check.RuleTracksEmpty:
		return fmt.Sprintf("fix evidence/tracks in %s", f.Path)
	case check.RuleOrphanFactDoc:
		return fmt.Sprintf("link %s from a module doc, overview, or docs/README.md", f.Path)
	case check.RuleChangelogFormat:
		return fmt.Sprintf("fix changelog format in %s", f.Path)
	case check.RuleThinEntryInvalid:
		return fmt.Sprintf("move or remove unmanaged file %s under .agents/skills/mdf/", f.Path)
	default:
		return ""
	}
}

func appendFindingClassificationWarnings(warnings []string, outcome migrationCheckOutcome, retryCmd string) []string {
	out := append([]string(nil), warnings...)
	for _, f := range outcome.Blocking {
		line := fmt.Sprintf("[blocking] [%s] %s:%d: %s", f.Rule, f.Path, f.Line, f.Message)
		if hint := findingFixHint(f); hint != "" {
			line += " | fix: " + hint
		}
		out = append(out, line)
	}
	for _, f := range outcome.Preexisting {
		out = append(out, fmt.Sprintf("[preexisting] [%s] %s:%d: %s (non-blocking for --apply; standalone 'mdf check --full' remains strict)", f.Rule, f.Path, f.Line, f.Message))
	}
	if len(outcome.Blocking) > 0 {
		msg := fmt.Sprintf("check --full preview found %d blocking finding(s) (%d total) that will block --apply", len(outcome.Blocking), len(outcome.AllFindings))
		if retryCmd != "" {
			msg += "; retry after fixing: " + retryCmd
		}
		out = append(out, msg)
	} else if len(outcome.Preexisting) > 0 {
		out = append(out, fmt.Sprintf("check --full preview found %d verified preexisting historical finding(s); --apply can continue with check_full_ready=false, while standalone 'mdf check --full' remains strict", len(outcome.Preexisting)))
	}
	return out
}

func formatBlockingCheckErrorWithRetry(blocking []check.Finding, total int, retryCmd string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%d blocking check finding(s) (%d total)", len(blocking), total)
	for _, f := range blocking {
		fmt.Fprintf(&b, "\n[%s] %s:%d: %s", f.Rule, f.Path, f.Line, f.Message)
		if hint := findingFixHint(f); hint != "" {
			fmt.Fprintf(&b, " | fix: %s", hint)
		}
	}
	if retryCmd != "" {
		fmt.Fprintf(&b, "\nretry: fix the listed source path(s), then run: %s", retryCmd)
	} else {
		b.WriteString("\nretry: fix the listed source path(s), then re-run with the same init --from-v3 --apply arguments")
	}
	return errcode.New(errcode.ErrCheckFailed, b.String())
}
