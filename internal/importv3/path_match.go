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
	SourceKey       string
	Field           string // "sourceset" | "contracts" | "extra_inputs"
	Module          string
	Pattern         string
	PatternKind     string // "literal" | "literal_dir" | "recursive_prefix" | "equiv_dir_glob" | "basename" | "single_level_glob" | "recursive_glob" | "mid_glob" | "fnmatch_glob"
	V3StrictMatched []string
	MappedPaths     []string
	ModulePrefixes  []string // effective module paths for extra_inputs coverage dedup
	Snapshot        bool     // true only when mapped to a finite snapshot (future new files won't auto-match)
	DirNonMatchNote string   // non-empty for contracts literal dir without /**
}

type v3GeneratedSource struct {
	DocPath    string
	SourcePath string
	Invalid    bool
}

func isMigrationGeneratedPath(p string, withCI bool) bool {
	return p == ".mdf/config.yaml" || scope.IsManagedThinEntryPath(p) || (withCI && p == ".github/workflows/mdf-ci.yml")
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

// appendFnmatchClass translates Python fnmatch.fnmatchcase character class content
// ([!...] negates; [^...] matches literal '^'; leading ']' is literal ']').
func appendFnmatchClass(reBuf *strings.Builder, content string) {
	reBuf.WriteByte('[')
	if strings.HasPrefix(content, "!") {
		reBuf.WriteByte('^')
		content = content[1:]
	}
	for j := 0; j < len(content); j++ {
		c := content[j]
		if c == '\\' || c == '^' || c == ']' {
			reBuf.WriteByte('\\')
		}
		reBuf.WriteByte(c)
	}
	reBuf.WriteByte(']')
}

// compileFnmatchRE translates a Python fnmatchcase pattern into an anchored RE2 regexp.
// When allowZeroDir is true, "/**/" may match zero or more directory segments (compat mode for #171).
func compileFnmatchRE(pat string, allowZeroDir bool) (*regexp.Regexp, error) {
	var reBuf strings.Builder
	reBuf.WriteString("(?s)^")
	for i := 0; i < len(pat); {
		if allowZeroDir && strings.HasPrefix(pat[i:], "/**/") {
			reBuf.WriteString("(?:/|/.*/)")
			i += 4
			continue
		}
		switch pat[i] {
		case '*':
			for i+1 < len(pat) && pat[i+1] == '*' {
				i++
			}
			reBuf.WriteString(".*")
			i++
		case '?':
			reBuf.WriteByte('.')
			i++
		case '[':
			end := i + 1
			if end < len(pat) && pat[end] == '!' {
				end++
			}
			if end < len(pat) && pat[end] == ']' {
				end++
			}
			for end < len(pat) && pat[end] != ']' {
				end++
			}
			if end >= len(pat) {
				reBuf.WriteString(`\[`)
				i++
				continue
			}
			appendFnmatchClass(&reBuf, pat[i+1:end])
			i = end + 1
		default:
			reBuf.WriteString(regexp.QuoteMeta(pat[i : i+1]))
			i++
		}
	}
	reBuf.WriteByte('$')
	return regexp.Compile(reBuf.String())
}

// compileV3ContractGlob compiles a v3 contracts segment glob matching mdf_core/foundation/globutil.py:
// splits on '/', '**' matches 0..N segments, other segments use Python fnmatchcase semantics.
func compileV3ContractGlob(raw string) (func(string) bool, error) {
	type segMatcher struct {
		isStarStar bool
		lit        string
		re         *regexp.Regexp
	}
	clean := path.Clean(strings.TrimPrefix(raw, "./"))
	rawTokens := strings.Split(clean, "/")
	tokens := make([]segMatcher, 0, len(rawTokens))
	for _, tok := range rawTokens {
		if tok == "**" {
			if len(tokens) > 0 && tokens[len(tokens)-1].isStarStar {
				continue
			}
			tokens = append(tokens, segMatcher{isStarStar: true})
			continue
		}
		if !strings.ContainsAny(tok, "*?[") {
			tokens = append(tokens, segMatcher{lit: tok})
			continue
		}
		re, err := compileFnmatchRE(tok, false)
		if err != nil {
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("invalid v3 contract glob %q: %v", raw, err))
		}
		tokens = append(tokens, segMatcher{re: re})
	}
	return func(filePath string) bool {
		parts := strings.Split(filePath, "/")
		var match func(i, j int) bool
		match = func(i, j int) bool {
			for j < len(tokens) {
				tok := tokens[j]
				if tok.isStarStar {
					if j == len(tokens)-1 {
						return true
					}
					for k := i; k <= len(parts); k++ {
						if match(k, j+1) {
							return true
						}
					}
					return false
				}
				if i >= len(parts) {
					return false
				}
				if tok.re != nil {
					if !tok.re.MatchString(parts[i]) {
						return false
					}
				} else if parts[i] != tok.lit {
					return false
				}
				i++
				j++
			}
			return i == len(parts)
		}
		return match(0, 0)
	}, nil
}

// compileV3ModuleMatchers compiles strict (mdf_core/execution/modules.py:314-322) and optional
// compat (allowing /**/ to match 0 directory segments for #171) matchers for sourceset / extra_inputs.
func compileV3ModuleMatchers(raw string) (strictFn, compatFn func(string) bool, err error) {
	s, err := validateV3PatternPath(raw)
	if err != nil {
		return nil, nil, err
	}
	clean := strings.TrimPrefix(s, "./")
	if strings.HasSuffix(clean, "/**") {
		prefix := strings.TrimSuffix(clean, "/**")
		prefixSlash := strings.TrimRight(prefix, "/") + "/"
		strictFn = func(p string) bool {
			return p == prefix || strings.HasPrefix(p, prefixSlash)
		}
		return strictFn, strictFn, nil
	}
	checkBase := !strings.Contains(clean, "/")
	strictRE, rErr := compileFnmatchRE(clean, false)
	if rErr != nil {
		return nil, nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("invalid v3 path pattern %q: %v", raw, rErr))
	}
	strictFn = func(p string) bool {
		return strictRE.MatchString(p) || (checkBase && strictRE.MatchString(path.Base(p)))
	}
	compatFn = strictFn
	if strings.Contains(clean, "/**/") {
		compatRE, cErr := compileFnmatchRE(clean, true)
		if cErr != nil {
			return nil, nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("invalid v3 path pattern %q: %v", raw, cErr))
		}
		compatFn = func(p string) bool {
			return compatRE.MatchString(p) || (checkBase && compatRE.MatchString(path.Base(p)))
		}
	}
	return strictFn, compatFn, nil
}

func isRegularInTree(tree gitprobe.TreeView, p string) bool {
	e, ok := tree.Get(p)
	return ok && factindex.IsRegularMode(e.Mode)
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

func stripRecursiveSuffix(s string) (trimmed string, hadRecursive bool) {
	trimmed = s
	for strings.HasSuffix(trimmed, "/**") {
		hadRecursive = true
		trimmed = strings.TrimSuffix(trimmed, "/**")
	}
	if trimmed == "" {
		trimmed = "."
	}
	return trimmed, hadRecursive
}

func literalDirForTrailingStar(s string, tree gitprobe.TreeView, dirs map[string]struct{}) (string, bool) {
	if !strings.HasSuffix(s, "/*") {
		return "", false
	}
	dirPart := strings.TrimSuffix(s, "/*")
	if dirPart == "" {
		dirPart = "."
	}
	if strings.ContainsAny(dirPart, "*?[") {
		norm, err := config.NormalizeRepoPath(dirPart)
		if err != nil {
			return "", false
		}
		if _, ok := dirs[norm]; ok && !isRegularInTree(tree, norm) {
			return norm, true
		}
		return "", false
	}
	norm, err := config.NormalizeRepoPath(dirPart)
	if err != nil {
		return "", false
	}
	if _, ok := dirs[norm]; ok || (norm == "." && tree.Len() > 0) {
		return norm, true
	}
	return "", false
}

func classifyContractGlobKind(s string) string {
	if strings.Contains(s, "**") {
		return "recursive_glob"
	}
	if sl := strings.LastIndexByte(s, '/'); sl >= 0 {
		if strings.ContainsAny(s[:sl], "*?[") {
			return "mid_glob"
		}
	}
	return "single_level_glob"
}

func expandContractsPattern(raw string, tree gitprobe.TreeView, dirs map[string]struct{}, globFiles []string) (matched []string, kind string, dirNote string, err error) {
	s, err := validateV3PatternPath(raw)
	if err != nil {
		return nil, "", "", err
	}
	// Literal regular file (including bracket dirs/files like src/[id]).
	if norm, nErr := config.NormalizeRepoPath(s); nErr == nil && isRegularInTree(tree, norm) {
		return []string{norm}, "literal", "", nil
	}
	// Explicit trailing /** on a literal (or existing) directory.
	if trimmed, hadRec := stripRecursiveSuffix(s); hadRec {
		if norm, nErr := config.NormalizeRepoPath(trimmed); nErr == nil && (!strings.ContainsAny(trimmed, "*?[") || refExists(norm, tree, dirs)) {
			if refExists(norm, tree, dirs) {
				return []string{norm}, "recursive_prefix", "", nil
			}
			return nil, "recursive_prefix", "", nil
		}
	}
	// Literal directory without /** — v3 globutil.py does NOT recurse into directory children!
	if !strings.ContainsAny(s, "*?[") {
		if norm, nErr := config.NormalizeRepoPath(s); nErr == nil {
			if _, isDir := dirs[norm]; isDir {
				return nil, "literal_dir", fmt.Sprintf("literal %q is a directory (not a regular file); v3 contracts does not match children without /**, so it was not expanded to avoid widening; list explicit contract files or use %q only if every file inside is a contract", raw, norm+"/**"), nil
			}
		}
		return nil, "literal", "", nil
	}

	kind = classifyContractGlobKind(s)
	matchFn, cErr := compileV3ContractGlob(s)
	if cErr != nil {
		return nil, kind, "", cErr
	}
	for _, f := range globFiles {
		if matchFn(f) {
			matched = append(matched, f)
		}
	}
	sort.Strings(matched)
	return matched, kind, "", nil
}

// resolveSourcesetPattern resolves a v3 sourceset entry in a single pass over globFiles/candFiles.
func resolveSourcesetPattern(
	raw string,
	tree gitprobe.TreeView,
	dirs map[string]struct{},
	candFiles, globFiles []string,
) (mapped, v3Strict []string, kind string, snapshot bool, err error) {
	s, err := validateV3PatternPath(raw)
	if err != nil {
		return nil, nil, "", false, err
	}
	clean := strings.TrimPrefix(s, "./")

	// 1. Explicit trailing /** on a literal (or existing bracket-named) directory.
	if trimmed, hadRec := stripRecursiveSuffix(clean); hadRec {
		if norm, nErr := config.NormalizeRepoPath(trimmed); nErr == nil && (!strings.ContainsAny(trimmed, "*?[") || refExists(norm, tree, dirs)) {
			if refExists(norm, tree, dirs) {
				return []string{norm}, collectPrefixFiles(candFiles, []string{norm}), "recursive_prefix", false, nil
			}
			return nil, nil, "recursive_prefix", false, nil
		}
		// Preserved P5 compatibility: directory-level expansion for <mid-glob>/** (e.g. packages/*/lib/**).
		cleanPat := path.Clean(trimmed)
		patSegs := strings.Split(cleanPat, "/")
		matchSegs := func(candidate string) bool {
			segs := strings.Split(candidate, "/")
			if len(segs) != len(patSegs) {
				return false
			}
			for i, ps := range patSegs {
				ok, mErr := path.Match(ps, segs[i])
				if mErr != nil || !ok {
					return false
				}
			}
			return true
		}
		var dirMatches []string
		for d := range dirs {
			if matchSegs(d) {
				dirMatches = append(dirMatches, d)
			}
		}
		strictFn, _, sErr := compileV3ModuleMatchers(clean)
		if sErr != nil {
			return nil, nil, "mid_glob", true, sErr
		}
		for _, f := range globFiles {
			if matchSegs(f) {
				dirMatches = append(dirMatches, f)
			}
			if strictFn(f) {
				v3Strict = append(v3Strict, f)
			}
		}
		return config.CollapseModulePaths(dirMatches), v3Strict, "mid_glob", true, nil
	}

	// 2. Trailing /* on an existing literal directory (v3 fnmatch '*' crosses '/' -> equivalent to v4 prefix).
	if dirNorm, ok := literalDirForTrailingStar(clean, tree, dirs); ok {
		return []string{dirNorm}, collectPrefixFiles(candFiles, []string{dirNorm}), "equiv_dir_glob", false, nil
	}

	// 3. Pattern containing '/' with no glob characters.
	if strings.Contains(clean, "/") && !strings.ContainsAny(clean, "*?[") {
		norm, nErr := config.NormalizeRepoPath(clean)
		if nErr != nil {
			return nil, nil, "", false, nErr
		}
		if isRegularInTree(tree, norm) {
			return []string{norm}, []string{norm}, "literal", false, nil
		}
		if _, isDir := dirs[norm]; isDir {
			// Literal directory without /** (legacy compatibility prefix).
			return []string{norm}, nil, "literal_dir", false, nil
		}
		return nil, nil, "literal", false, nil
	}

	// 4. Bare filename without '/' and without glob chars: v3 matches basename across entire repo!
	if !strings.Contains(clean, "/") && !strings.ContainsAny(clean, "*?[") {
		norm, nErr := config.NormalizeRepoPath(clean)
		if nErr != nil {
			return nil, nil, "", false, nErr
		}
		if _, isDir := dirs[norm]; isDir && !isRegularInTree(tree, norm) {
			return []string{norm}, nil, "literal_dir", false, nil
		}
		strictFn, _, sErr := compileV3ModuleMatchers(clean)
		if sErr != nil {
			return nil, nil, "basename", true, sErr
		}
		for _, f := range globFiles {
			if strictFn(f) {
				v3Strict = append(v3Strict, f)
			}
		}
		if len(v3Strict) == 0 {
			return nil, nil, "basename", true, nil
		}
		return config.CollapseModulePaths(v3Strict), v3Strict, "basename", true, nil
	}

	// 5. General fnmatch glob (including *.py, src/app/*.py, lib/**/*.py): single pass over globFiles.
	strictFn, compatFn, sErr := compileV3ModuleMatchers(clean)
	if sErr != nil {
		return nil, nil, "fnmatch_glob", true, sErr
	}
	var matched []string
	sameMatcher := !strings.Contains(clean, "/**/")
	for _, f := range globFiles {
		if compatFn(f) {
			matched = append(matched, f)
			if sameMatcher || strictFn(f) {
				v3Strict = append(v3Strict, f)
			}
		} else if !sameMatcher && strictFn(f) {
			v3Strict = append(v3Strict, f)
		}
	}
	return config.CollapseModulePaths(matched), v3Strict, "fnmatch_glob", true, nil
}

// expandInputPattern resolves a v3 extra_inputs or active-suite tests entry in a single pass.
func expandInputPattern(
	raw string,
	tree gitprobe.TreeView,
	dirs map[string]struct{},
	candFiles, globFiles []string,
) (matched, v3Strict []string, kind string, snapshot bool, err error) {
	s, err := validateV3PatternPath(raw)
	if err != nil {
		return nil, nil, "", false, err
	}
	clean := strings.TrimPrefix(s, "./")

	// 1. Explicit trailing /** on a literal (or existing bracket-named) directory.
	if trimmed, hadRec := stripRecursiveSuffix(clean); hadRec {
		if norm, nErr := config.NormalizeRepoPath(trimmed); nErr == nil && (!strings.ContainsAny(trimmed, "*?[") || refExists(norm, tree, dirs)) {
			if refExists(norm, tree, dirs) {
				return []string{norm}, collectPrefixFiles(candFiles, []string{norm}), "recursive_prefix", false, nil
			}
			return nil, nil, "recursive_prefix", false, nil
		}
	}

	// 2. Trailing /* on an existing literal directory (v3 fnmatch '*' crosses '/' -> equivalent to v4 prefix).
	if dirNorm, ok := literalDirForTrailingStar(clean, tree, dirs); ok {
		return []string{dirNorm}, collectPrefixFiles(candFiles, []string{dirNorm}), "equiv_dir_glob", false, nil
	}

	// 3. Path containing '/' with no glob characters (preserves explicit literal .mdf/config.yaml).
	if strings.Contains(clean, "/") && !strings.ContainsAny(clean, "*?[") {
		norm, nErr := config.NormalizeRepoPath(clean)
		if nErr != nil {
			return nil, nil, "", false, nErr
		}
		if isRegularInTree(tree, norm) {
			return []string{norm}, []string{norm}, "literal", false, nil
		}
		if _, isDir := dirs[norm]; isDir {
			return []string{norm}, nil, "literal_dir", false, nil
		}
		return nil, nil, "literal", false, nil
	}

	// 4. Bare filename without '/' and without glob chars: v3 matches basename across repo!
	if !strings.Contains(clean, "/") && !strings.ContainsAny(clean, "*?[") {
		norm, nErr := config.NormalizeRepoPath(clean)
		if nErr != nil {
			return nil, nil, "", false, nErr
		}
		if _, isDir := dirs[norm]; isDir && !isRegularInTree(tree, norm) {
			return []string{norm}, nil, "literal_dir", false, nil
		}
		strictFn, _, sErr := compileV3ModuleMatchers(clean)
		if sErr != nil {
			return nil, nil, "basename", true, sErr
		}
		for _, f := range globFiles {
			if strictFn(f) {
				v3Strict = append(v3Strict, f)
			}
		}
		if len(v3Strict) == 0 {
			return nil, nil, "basename", true, nil
		}
		return v3Strict, v3Strict, "basename", true, nil
	}

	// 5. General fnmatch glob (including *.yaml, shared/*.proto, docs/**/*.txt): single pass over globFiles.
	strictFn, compatFn, sErr := compileV3ModuleMatchers(clean)
	if sErr != nil {
		return nil, nil, "fnmatch_glob", true, sErr
	}
	sameMatcher := !strings.Contains(clean, "/**/")
	for _, f := range globFiles {
		if compatFn(f) {
			matched = append(matched, f)
			if sameMatcher || strictFn(f) {
				v3Strict = append(v3Strict, f)
			}
		} else if !sameMatcher && strictFn(f) {
			v3Strict = append(v3Strict, f)
		}
	}
	return matched, v3Strict, "fnmatch_glob", true, nil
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

	// 1. Evaluate path match records against strict v3 sets, effective v4 coverage, and candidate index ownership.
	for _, rec := range an.PathRecords {
		if rec.DirNonMatchNote != "" {
			outUnmapped = append(outUnmapped, fmt.Sprintf("%s literal directory not expanded: %s", rec.SourceKey, rec.Pattern))
			outDiffs = append(outDiffs, AdaptationDiff{
				SourceKey: rec.SourceKey,
				Original:  rec.Pattern,
				Diff:      fmt.Sprintf("pattern_kind=%s; %s", rec.PatternKind, rec.DirNonMatchNote),
				Status:    "needs_adaptation",
			})
			continue
		}

		isEquiv := (rec.PatternKind == "literal" || rec.PatternKind == "recursive_prefix" || rec.PatternKind == "equiv_dir_glob") && !rec.Snapshot
		var (
			v4Matched      []string
			widened        []string
			omitted        []string
			ownershipDiffs []string
		)

		switch rec.Field {
		case "contracts":
			if !isEquiv {
				v4Matched = collectPrefixFiles(an.CandFiles, rec.MappedPaths)
				widened = diffStringSlices(v4Matched, rec.V3StrictMatched)
				omitted = diffStringSlices(rec.V3StrictMatched, v4Matched)
			}
			if candIdx != nil {
				for _, f := range rec.V3StrictMatched {
					if _, ok := candIdx.Contracts[f]; !ok {
						ownershipDiffs = append(ownershipDiffs, fmt.Sprintf("%s not in v4 contracts index", f))
						continue
					}
					if owner := candIdx.SourceModule[f]; owner != "" {
						if owner != rec.Module {
							ownershipDiffs = append(ownershipDiffs, fmt.Sprintf("%s owned by module %q (declared by %q)", f, owner, rec.Module))
						}
						continue
					}
					// External contract (not under any module paths): verify declarer still owns it via DocModules or SourceExactDocs.
					refModsSet := make(map[string]struct{})
					for _, m := range candIdx.DocModules[f] {
						if _, exists := targetCfg.Modules[m]; exists {
							refModsSet[m] = struct{}{}
						}
					}
					for _, d := range candIdx.SourceExactDocs[f] {
						for _, m := range candIdx.DocModules[d] {
							if _, exists := targetCfg.Modules[m]; exists {
								refModsSet[m] = struct{}{}
							}
						}
					}
					if _, hasDeclarer := refModsSet[rec.Module]; !hasDeclarer {
						if len(refModsSet) > 0 {
							refMods := make([]string, 0, len(refModsSet))
							for m := range refModsSet {
								refMods = append(refMods, m)
							}
							sort.Strings(refMods)
							ownershipDiffs = append(ownershipDiffs, fmt.Sprintf("%s external contract lost declarer %q (exact refs belong to [%s]; link/track it from a %q fact doc or place under %q paths)", f, rec.Module, strings.Join(refMods, ", "), rec.Module, rec.Module))
						} else {
							ownershipDiffs = append(ownershipDiffs, fmt.Sprintf("%s external contract has no owning module or fact doc link for declarer %q (FA will report UNMAPPED_CONTRACT; link/track it from a %q fact doc or place under %q paths)", f, rec.Module, rec.Module, rec.Module))
						}
					}
				}
			}
		case "sourceset":
			if !isEquiv {
				v4Matched = collectPrefixFiles(an.CandFiles, rec.MappedPaths)
				widened = diffStringSlices(v4Matched, rec.V3StrictMatched)
				omitted = diffStringSlices(rec.V3StrictMatched, v4Matched)
			}
			if candIdx != nil {
				for _, f := range rec.V3StrictMatched {
					if owner, ok := candIdx.SourceModule[f]; ok && owner != rec.Module {
						ownershipDiffs = append(ownershipDiffs, fmt.Sprintf("%s reassigned to module %q (was %q)", f, owner, rec.Module))
					} else if _, unowned := unownedSet[f]; unowned {
						ownershipDiffs = append(ownershipDiffs, fmt.Sprintf("%s is unowned in candidate index", f))
					}
				}
			}
		case "extra_inputs":
			if !isEquiv {
				mappedSet := make(map[string]struct{}, len(rec.MappedPaths))
				for _, mp := range rec.MappedPaths {
					mappedSet[mp] = struct{}{}
				}
				strictSet := make(map[string]struct{}, len(rec.V3StrictMatched))
				for _, f := range rec.V3StrictMatched {
					strictSet[f] = struct{}{}
				}
				for _, f := range an.GlobFiles {
					if _, ok := mappedSet[f]; ok || scope.MatchesAnyExtraInput(f, rec.MappedPaths) {
						v4Matched = append(v4Matched, f)
						continue
					}
					if len(rec.ModulePrefixes) > 0 && !scope.IsHardIsolated(f, false) && f != ".mdf/config.yaml" && scope.MatchesAnyPrefix(f, rec.ModulePrefixes) {
						if _, ok := strictSet[f]; ok {
							v4Matched = append(v4Matched, f)
						}
					}
				}
				widened = diffStringSlices(v4Matched, rec.V3StrictMatched)
				omitted = diffStringSlices(rec.V3StrictMatched, v4Matched)
			}
		}

		// Zero noise for equivalent patterns with zero range or ownership drift.
		if isEquiv && len(widened) == 0 && len(omitted) == 0 && len(ownershipDiffs) == 0 {
			continue
		}

		var parts []string
		parts = append(parts, fmt.Sprintf("pattern_kind=%s", rec.PatternKind))
		if rec.Snapshot {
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
			if len(ownershipDiffs) > 0 {
				outWarnings = append(outWarnings, fmt.Sprintf("%s (%s): %s", rec.SourceKey, rec.Pattern, compactPathList(ownershipDiffs, 5)))
			}
			parts = append(parts, "fix: keep exact contract paths in .mdf/config.yaml contracts: (or use a dedicated directory prefix only if all files inside are contracts); after apply, edit .mdf/config.yaml when adding new matching files and run mdf check --full")
			outUnmapped = append(outUnmapped, fmt.Sprintf("%s (%s): %s", rec.SourceKey, rec.PatternKind, rec.Pattern))
		case "sourceset":
			parts = append(parts, fmt.Sprintf("fix: after apply, update modules.%s.paths in .mdf/config.yaml when adding new matching files (or use a directory prefix only if the whole directory belongs to %s)", rec.Module, rec.Module))
			outUnmapped = append(outUnmapped, fmt.Sprintf("%s (%s): %s", rec.SourceKey, rec.PatternKind, rec.Pattern))
		case "extra_inputs":
			parts = append(parts, fmt.Sprintf("fix: after apply, maintain modules.%s.extra_inputs manually for future matching files (non-isolated paths already covered by the module are omitted)", rec.Module))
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
			var (
				reason string
				action string
			)
			_, inContracts := candIdx.Contracts[gs.SourcePath]
			_, inSourceMod := candIdx.SourceModule[gs.SourcePath]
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
				action = fmt.Sprintf("fix generated.source in %s to a valid repo-relative path, then re-run init --from-v3 --apply", gs.DocPath)
			case !isRegularInTree(candTree, gs.SourcePath):
				reason = fmt.Sprintf("generated.source %q is missing or removed in candidate tree", gs.SourcePath)
				action = fmt.Sprintf("restore %q or correct generated.source (and tracks if present) in %s, then re-run init --from-v3 --apply", gs.SourcePath, gs.DocPath)
			case func() bool {
				_, ok := candIdx.FactDocs[gs.DocPath]
				return !ok
			}():
				reason = fmt.Sprintf("fact doc %q is not indexed under fact_roots; tracks alone will not trigger fa", gs.DocPath)
				action = fmt.Sprintf("after apply, add %s (or its directory) to fact_roots: in .mdf/config.yaml and verify with mdf check --full && mdf fa --quick", gs.DocPath)
			case inContracts || inSourceMod:
				reason = fmt.Sprintf("%q is already indexed, but tracks in %q did not link it in candidate index", gs.SourcePath, gs.DocPath)
				action = fmt.Sprintf("add %q to tracks: (or link it) in %s, then verify with mdf fa --quick", gs.SourcePath, gs.DocPath)
			case inModulePrefix:
				reason = fmt.Sprintf("%q falls under a module path but is excluded from source indexing by default rules (generated/test/hard-isolated/disposable_ignored/.md); tracks alone will not trigger fa", gs.SourcePath)
				action = fmt.Sprintf("after apply, add %q to contracts: in .mdf/config.yaml (do not re-run init --from-v3 --apply after editing .mdf/config.yaml), then verify with mdf check --full && mdf fa --quick", gs.SourcePath)
			default:
				reason = fmt.Sprintf("%q is outside both contracts: and all modules.<name>.paths:; tracks alone will not trigger fa", gs.SourcePath)
				action = fmt.Sprintf("after apply, add %q to contracts: (or the owning modules.<name>.paths: if normal source) in .mdf/config.yaml (do not re-run init --from-v3 --apply after editing .mdf/config.yaml), then verify with mdf check --full && mdf fa --quick", gs.SourcePath)
			}

			srcKey := fmt.Sprintf("generated.source (%s)", gs.DocPath)
			diffMsg := fmt.Sprintf("unreachable for fa: %s; action: %s (or keep manual review only; tracks injection alone is not complete)", reason, action)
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
		return "add the path to the owning module in .mdf/modules.yaml before apply (or .mdf/config.yaml after apply)"
	case check.RuleUndocumentedModule:
		return "add a matching fact doc under docs/system/ or declare docs: none"
	case check.RuleConfigRefMissing:
		return "fix the missing path in .mdf/modules.yaml before apply (or .mdf/config.yaml after apply)"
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
