package importv3

import (
	"bytes"
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/no7mks/mdf/internal/check"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dist"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

type v3PathRecord struct {
	SourceKey             string
	Field                 string // "sourceset" | "contracts" | "extra_inputs"
	Module                string
	Pattern               string
	PatternKind           string // "literal" | "literal_dir" | "recursive_prefix" | "equiv_dir_glob" | "basename" | "single_level_glob" | "recursive_glob" | "mid_glob" | "fnmatch_glob"
	V3StrictMatched       []string
	MappedPaths           []string
	ModulePrefixes        []string // effective module paths for extra_inputs coverage dedup
	Snapshot              bool     // true only when mapped/supplemented with finite file entries
	HasIsolatedSupplement bool     // true when hard-isolated files were added alongside an equiv dir prefix
	DirNonMatchNote       string   // non-empty for contracts literal dir or non-translatable class
}

type v3GeneratedSource struct {
	DocPath    string
	SourcePath string
	Invalid    bool
}

func existingConfigReferencesPath(cfg config.RepoConfig, target string) bool {
	if !cfg.Present {
		return false
	}
	if slices.Contains(cfg.Contracts, target) {
		return true
	}
	if cfg.Verification.Release != nil && slices.Contains(cfg.Verification.Release.ExtraInputs, target) {
		return true
	}
	for _, mc := range cfg.Modules {
		if slices.Contains(mc.ExtraInputs, target) || slices.Contains(mc.EffectivePaths(), target) {
			return true
		}
		if mc.Release != nil && slices.Contains(mc.Release.ExtraInputs, target) {
			return true
		}
	}
	return false
}

func isMigrationGeneratedPath(p string, withCI, excludeManagedGI bool) bool {
	if p == ".mdf/config.yaml" || scope.IsManagedThinEntryPath(p) {
		return true
	}
	if withCI && p == ".github/workflows/mdf-ci.yml" {
		return true
	}
	return excludeManagedGI && p == ".gitignore"
}

func isPureManagedGitignore(repoRoot string, tree gitprobe.TreeView) bool {
	if !isRegularInTree(tree, ".gitignore") {
		return false
	}
	raw, err := readRegularRepoFile(repoRoot, ".gitignore", false)
	if err != nil {
		return false
	}
	normRaw := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	normManaged := bytes.ReplaceAll(dist.EnsureManagedGitignore(nil), []byte("\r\n"), []byte("\n"))
	return bytes.Equal(normRaw, normManaged)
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

// translateContractPatternForFactIndex converts Python fnmatchcase [!...] negation to Go path.Match [^...]
// so factindex.MatchSegmentGlob can be reused directly. Returns needsRE=true for classes with literal '^' or ']'
// (since factindex rejects '\' escapes).
func translateContractPatternForFactIndex(raw string) (goPat string, needsRE bool) {
	clean := path.Clean(strings.TrimPrefix(raw, "./"))
	var out strings.Builder
	for i := 0; i < len(clean); {
		if clean[i] != '[' {
			out.WriteByte(clean[i])
			i++
			continue
		}
		end := i + 1
		if end < len(clean) && clean[end] == '!' {
			end++
		}
		if end < len(clean) && clean[end] == ']' {
			return "", true
		}
		for end < len(clean) && clean[end] != ']' && clean[end] != '/' {
			end++
		}
		if end >= len(clean) || clean[end] != ']' {
			return "", true
		}
		content := clean[i+1 : end]
		if strings.HasPrefix(content, "!") {
			content = content[1:]
			if strings.ContainsAny(content, "^]") {
				return "", true
			}
			out.WriteString("[^")
			out.WriteString(content)
			out.WriteByte(']')
		} else {
			if strings.ContainsAny(content, "^]") {
				return "", true
			}
			out.WriteByte('[')
			out.WriteString(content)
			out.WriteByte(']')
		}
		i = end + 1
	}
	return out.String(), false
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

// expandContractsPattern maps v3 contracts strictly using factindex.MatchSegmentGlob after
// translating deterministic Python [!...] negation to Go [^...]. Non-translatable Python classes
// (literal '^', leading ']', or unclosed '[') are reported for explicit listing without guessing or widening.
func expandContractsPattern(raw string, tree gitprobe.TreeView, dirs map[string]struct{}, globFiles []string) (matched []string, kind string, dirNote string, err error) {
	s, err := validateV3PatternPath(raw)
	if err != nil {
		return nil, "", "", err
	}
	// True literal (no glob metacharacters): never let a colliding bracket filename short-circuit a glob!
	if !strings.ContainsAny(s, "*?[") {
		norm, nErr := config.NormalizeRepoPath(s)
		if nErr != nil {
			return nil, "literal", "", nErr
		}
		if isRegularInTree(tree, norm) {
			return []string{norm}, "literal", "", nil
		}
		if _, isDir := dirs[norm]; isDir {
			return nil, "literal_dir", fmt.Sprintf("literal %q is a directory (not a regular file); v3 contracts does not match children without /**, so it was not expanded to avoid widening; list explicit contract files or use %q only if every file inside is a contract", raw, norm+"/**"), nil
		}
		return nil, "literal", "", nil
	}
	// Explicit trailing /** on a literal (no glob chars before /**) directory.
	if trimmed, hadRec := stripRecursiveSuffix(s); hadRec && !strings.ContainsAny(trimmed, "*?[") {
		if norm, nErr := config.NormalizeRepoPath(trimmed); nErr == nil && refExists(norm, tree, dirs) {
			return []string{norm}, "recursive_prefix", "", nil
		}
		return nil, "recursive_prefix", "", nil
	}

	kind = classifyContractGlobKind(s)
	goPat, needsRE := translateContractPatternForFactIndex(s)
	if needsRE {
		return nil, kind, fmt.Sprintf("contracts pattern %q uses Python fnmatchcase character class syntax (literal '^', leading ']', or unclosed '[') that cannot be translated equivalently to Go segment glob; not expanded to avoid widening or omission—list explicit contract file paths in .mdf/config.yaml contracts:", raw), nil
	}
	if _, err := factindex.MatchSegmentGlob(goPat, ""); err != nil {
		return nil, kind, fmt.Sprintf("contracts pattern %q cannot be matched equivalently by Go segment glob (%v); not expanded to avoid widening or omission—list explicit contract file paths in .mdf/config.yaml contracts:", raw, err), nil
	}
	for _, f := range globFiles {
		if ok, mErr := factindex.MatchSegmentGlob(goPat, f); mErr == nil && ok {
			matched = append(matched, f)
		}
	}
	sort.Strings(matched)
	return matched, kind, "", nil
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
	if sl := strings.LastIndexByte(s, '/'); sl >= 0 && strings.ContainsAny(s[:sl], "*?[") {
		return "mid_glob"
	}
	return "single_level_glob"
}

// collectExtraInputDirPrefix collects v3Strict matches under prefix from candFiles and supplements
// any non-migration-generated hard-isolated files from globFiles excluded by scope.ExtraInputMatches.
func collectExtraInputDirPrefix(prefix string, candFiles, globFiles []string) (mapped, v3Strict []string, hadIsolatedSupplement bool) {
	mapped = []string{prefix}
	v3Strict = collectPrefixFiles(candFiles, []string{prefix})
	if scope.IsHardIsolated(prefix, false) {
		return mapped, v3Strict, false
	}
	for _, f := range globFiles {
		if scope.PathMatchesPrefix(f, prefix) && !scope.ExtraInputMatches(f, prefix) {
			mapped = append(mapped, f)
			hadIsolatedSupplement = true
		}
	}
	return mapped, v3Strict, hadIsolatedSupplement
}

// resolveV3ModulePattern unifies v3 sourceset and extra_inputs/tests pattern resolution in a single pass.
func resolveV3ModulePattern(
	raw string,
	field string, // "sourceset" | "extra_inputs"
	tree gitprobe.TreeView,
	dirs map[string]struct{},
	candFiles, globFiles []string,
) (mapped, v3Strict []string, kind string, snapshot, hasIsolatedSupp bool, err error) {
	s, err := validateV3PatternPath(raw)
	if err != nil {
		return nil, nil, "", false, false, err
	}
	clean := strings.TrimPrefix(s, "./")
	collapse := field == "sourceset"

	// 1. Explicit trailing /** on a literal (or existing bracket-named) directory.
	if trimmed, hadRec := stripRecursiveSuffix(clean); hadRec {
		if norm, nErr := config.NormalizeRepoPath(trimmed); nErr == nil && (!strings.ContainsAny(trimmed, "*?[") || refExists(norm, tree, dirs)) {
			if !refExists(norm, tree, dirs) {
				return nil, nil, "recursive_prefix", false, false, nil
			}
			if field == "extra_inputs" {
				out, strict, supp := collectExtraInputDirPrefix(norm, candFiles, globFiles)
				return out, strict, "recursive_prefix", supp, supp, nil
			}
			return []string{norm}, collectPrefixFiles(candFiles, []string{norm}), "recursive_prefix", false, false, nil
		}
		// Preserved P5 compatibility for sourceset <mid-glob>/** (e.g. packages/*/lib/**).
		if field == "sourceset" {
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
				return nil, nil, "mid_glob", true, false, sErr
			}
			for _, f := range globFiles {
				if matchSegs(f) {
					dirMatches = append(dirMatches, f)
				}
				if strictFn(f) {
					v3Strict = append(v3Strict, f)
				}
			}
			return config.CollapseModulePaths(dirMatches), v3Strict, "mid_glob", true, false, nil
		}
	}

	// 2. Trailing /* on an existing literal directory (no metacharacters; v3 fnmatch '*' crosses '/').
	if dirNorm, ok := literalDirForTrailingStar(clean, tree, dirs); ok {
		if field == "extra_inputs" {
			out, strict, supp := collectExtraInputDirPrefix(dirNorm, candFiles, globFiles)
			return out, strict, "equiv_dir_glob", supp, supp, nil
		}
		return []string{dirNorm}, collectPrefixFiles(candFiles, []string{dirNorm}), "equiv_dir_glob", false, false, nil
	}

	// 3. Path containing '/' with no glob chars (preserves explicit literal .mdf/config.yaml / .gitignore).
	if strings.Contains(clean, "/") && !strings.ContainsAny(clean, "*?[") {
		norm, nErr := config.NormalizeRepoPath(clean)
		if nErr != nil {
			return nil, nil, "", false, false, nErr
		}
		if isRegularInTree(tree, norm) {
			return []string{norm}, []string{norm}, "literal", false, false, nil
		}
		if _, isDir := dirs[norm]; isDir {
			return []string{norm}, nil, "literal_dir", false, false, nil
		}
		return nil, nil, "literal", false, false, nil
	}

	// 4. Bare filename without '/' and without glob chars: v3 matches basename across entire repo.
	if !strings.Contains(clean, "/") && !strings.ContainsAny(clean, "*?[") {
		norm, nErr := config.NormalizeRepoPath(clean)
		if nErr != nil {
			return nil, nil, "", false, false, nErr
		}
		if _, isDir := dirs[norm]; isDir && !isRegularInTree(tree, norm) {
			return []string{norm}, nil, "literal_dir", false, false, nil
		}
		strictFn, _, sErr := compileV3ModuleMatchers(clean)
		if sErr != nil {
			return nil, nil, "basename", true, false, sErr
		}
		for _, f := range globFiles {
			if strictFn(f) {
				v3Strict = append(v3Strict, f)
			}
		}
		if len(v3Strict) == 0 {
			return nil, nil, "basename", true, false, nil
		}
		if collapse {
			return config.CollapseModulePaths(v3Strict), v3Strict, "basename", true, false, nil
		}
		return v3Strict, v3Strict, "basename", true, false, nil
	}

	// 5. General fnmatch glob (including *.yaml, .git*, docs/routes/[id]/*, lib/**/*.py, docs/**/*.txt): single pass.
	strictFn, compatFn, sErr := compileV3ModuleMatchers(clean)
	if sErr != nil {
		return nil, nil, "fnmatch_glob", true, false, sErr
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
	if collapse {
		return config.CollapseModulePaths(matched), v3Strict, "fnmatch_glob", true, false, nil
	}
	return matched, v3Strict, "fnmatch_glob", true, false, nil
}

func buildModuleReachability(cfg config.RepoConfig) map[string]map[string]bool {
	reach := make(map[string]map[string]bool, len(cfg.Modules))
	var visit func(root, cur string)
	visit = func(root, cur string) {
		mc, ok := cfg.Modules[cur]
		if !ok {
			return
		}
		for _, dep := range mc.DependsOn {
			if reach[root][dep] || dep == root {
				continue
			}
			if _, exists := cfg.Modules[dep]; !exists {
				continue
			}
			reach[root][dep] = true
			visit(root, dep)
		}
	}
	for name := range cfg.Modules {
		reach[name] = make(map[string]bool)
		visit(name, name)
	}
	return reach
}

func docHasDirectRef(idx *factindex.Index, docPath, targetPath string) bool {
	if idx == nil {
		return false
	}
	pm, ok := idx.ParsedDocs[docPath]
	if !ok {
		return false
	}
	for _, l := range pm.Links {
		if !l.IsExternal && !l.IsLocalOnly && l.InvalidReason == "" && l.TargetPath == targetPath {
			return true
		}
	}
	for _, pat := range pm.Tracks {
		if ok, err := factindex.MatchSegmentGlob(pat, targetPath); err == nil && ok {
			return true
		}
	}
	return false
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
	var reach map[string]map[string]bool
	if candIdx != nil {
		for _, p := range candIdx.UnownedSources {
			unownedSet[p] = struct{}{}
		}
		reach = buildModuleReachability(targetCfg)
	}

	// 1. Evaluate path match records against strict v3 sets, effective v4 coverage, and candidate index ownership.
	for _, rec := range an.PathRecords {
		if rec.DirNonMatchNote != "" {
			outUnmapped = append(outUnmapped, fmt.Sprintf("%s not expanded: %s", rec.SourceKey, rec.Pattern))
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
			widened        []string
			omitted        []string
			ownershipDiffs []string
		)

		switch rec.Field {
		case "contracts":
			if !isEquiv {
				hasPrefix := false
				for _, mp := range rec.MappedPaths {
					if _, isDir := an.CandDirs[mp]; isDir {
						hasPrefix = true
						break
					}
				}
				if hasPrefix {
					v4Matched := collectPrefixFiles(an.CandFiles, rec.MappedPaths)
					widened = diffStringSlices(v4Matched, rec.V3StrictMatched)
					omitted = diffStringSlices(rec.V3StrictMatched, v4Matched)
				} else {
					widened = diffStringSlices(rec.MappedPaths, rec.V3StrictMatched)
					omitted = diffStringSlices(rec.V3StrictMatched, rec.MappedPaths)
				}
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
					// External contract (not under any module paths): mirror fact/analyze.go Tier 2 / Tier 4 pruning.
					refModsSet := make(map[string]struct{})
					for _, m := range candIdx.DocModules[f] {
						if _, exists := targetCfg.Modules[m]; exists {
							refModsSet[m] = struct{}{}
						}
					}
					exactDocs := candIdx.SourceExactDocs[f]
					for _, d := range exactDocs {
						for _, m := range candIdx.DocModules[d] {
							if _, exists := targetCfg.Modules[m]; exists {
								refModsSet[m] = struct{}{}
							}
						}
					}
					if _, hasDeclarer := refModsSet[rec.Module]; !hasDeclarer {
						switch {
						case len(refModsSet) > 0:
							refMods := make([]string, 0, len(refModsSet))
							for m := range refModsSet {
								refMods = append(refMods, m)
							}
							sort.Strings(refMods)
							ownershipDiffs = append(ownershipDiffs, fmt.Sprintf("%s external contract lost declarer %q (exact refs belong to [%s]; link/track it from a %q fact doc or place under %q paths)", f, rec.Module, strings.Join(refMods, ", "), rec.Module, rec.Module))
						case len(exactDocs) > 0:
							ownershipDiffs = append(ownershipDiffs, fmt.Sprintf("%s external contract has no owning module for declarer %q (referenced only by non-module fact doc(s) [%s]; FA selects those doc(s) without UNMAPPED_CONTRACT, but module propagation from %q is lost; link/track from a %q fact doc or place under %q paths)", f, rec.Module, compactPathList(exactDocs, 3), rec.Module, rec.Module, rec.Module))
						default:
							ownershipDiffs = append(ownershipDiffs, fmt.Sprintf("%s external contract has no owning module or fact doc link for declarer %q (FA will report UNMAPPED_CONTRACT; link/track it from a %q fact doc or place under %q paths)", f, rec.Module, rec.Module, rec.Module))
						}
						continue
					}
					// Check Tier 4 downstream pruning: if declarer depends directly/transitively on another referencing module.
					var upstreams []string
					for m := range refModsSet {
						if m != rec.Module && reach[rec.Module][m] {
							upstreams = append(upstreams, m)
						}
					}
					if len(upstreams) > 0 {
						sort.Strings(upstreams)
						ownershipDiffs = append(ownershipDiffs, fmt.Sprintf("%s external contract declarer %q is pruned as downstream of [%s] in FA (may drop downstream propagation from %q; place %q under %q paths if %q owns it)", f, rec.Module, strings.Join(upstreams, ", "), rec.Module, f, rec.Module, rec.Module))
					}
				}
			}
		case "sourceset":
			if !isEquiv {
				hasPrefix := false
				for _, mp := range rec.MappedPaths {
					if _, isDir := an.CandDirs[mp]; isDir {
						hasPrefix = true
						break
					}
				}
				if hasPrefix {
					v4Matched := collectPrefixFiles(an.CandFiles, rec.MappedPaths)
					widened = diffStringSlices(v4Matched, rec.V3StrictMatched)
					omitted = diffStringSlices(rec.V3StrictMatched, v4Matched)
				} else {
					widened = diffStringSlices(rec.MappedPaths, rec.V3StrictMatched)
					omitted = diffStringSlices(rec.V3StrictMatched, rec.MappedPaths)
				}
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
				// Pure exact-file mappings compare via sets without rescanning globFiles.
				var prefixes []string
				mappedSet := make(map[string]struct{}, len(rec.MappedPaths))
				for _, mp := range rec.MappedPaths {
					mappedSet[mp] = struct{}{}
					if _, isDir := an.CandDirs[mp]; isDir {
						prefixes = append(prefixes, mp)
					}
				}
				if len(prefixes) == 0 {
					for _, f := range rec.V3StrictMatched {
						if _, ok := mappedSet[f]; ok {
							continue
						}
						if len(rec.ModulePrefixes) > 0 && !scope.IsHardIsolated(f, false) && f != ".mdf/config.yaml" && scope.MatchesAnyPrefix(f, rec.ModulePrefixes) {
							continue
						}
						omitted = append(omitted, f)
					}
					widened = diffStringSlices(rec.MappedPaths, rec.V3StrictMatched)
				} else {
					var v4Matched []string
					strictSet := make(map[string]struct{}, len(rec.V3StrictMatched))
					for _, f := range rec.V3StrictMatched {
						strictSet[f] = struct{}{}
					}
					for _, f := range an.GlobFiles {
						if _, ok := mappedSet[f]; ok || scope.MatchesAnyExtraInput(f, prefixes) {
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
		}

		// Zero noise for equivalent patterns with zero range or ownership drift.
		if isEquiv && len(widened) == 0 && len(omitted) == 0 && len(ownershipDiffs) == 0 {
			continue
		}

		var parts []string
		parts = append(parts, fmt.Sprintf("pattern_kind=%s", rec.PatternKind))
		if rec.Snapshot {
			if rec.HasIsolatedSupplement {
				parts = append(parts, "hard-isolated files matched explicitly are preserved alongside directory prefix; only future newly added hard-isolated files need explicit entries")
			} else {
				parts = append(parts, "this expanded entry itself will not auto-match future new files")
			}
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
			targetKey := fmt.Sprintf("modules.%s.extra_inputs", rec.Module)
			if rec.Module == "" && rec.SourceKey == "verification.release.extra_inputs" {
				targetKey = "verification.release.extra_inputs"
			} else if rec.Module != "" && strings.Contains(rec.SourceKey, ".release.") {
				targetKey = fmt.Sprintf("modules.%s.release.extra_inputs", rec.Module)
			}
			parts = append(parts, fmt.Sprintf("fix: after apply, maintain %s manually for future matching files (hard-isolated files matched explicitly are preserved alongside directory prefixes; non-isolated paths already covered by the module are omitted)", targetKey))
			if rec.HasIsolatedSupplement {
				outUnmapped = append(outUnmapped, fmt.Sprintf("%s directory prefix kept with explicit hard-isolated entries (add future new hard-isolated files manually): %s", rec.SourceKey, rec.Pattern))
			} else {
				outUnmapped = append(outUnmapped, fmt.Sprintf("%s non-equivalent glob expanded (future matches must be added to extra_inputs): %s", rec.SourceKey, rec.Pattern))
			}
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
			hasDocRef := !gs.Invalid && docHasDirectRef(candIdx, gs.DocPath, gs.SourcePath)
			docRefClause := ""
			if !hasDocRef {
				docRefClause = fmt.Sprintf(" and add %q to tracks: (or link it) in %s", gs.SourcePath, gs.DocPath)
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
				action = fmt.Sprintf("after apply, add %s (or its directory) to fact_roots: in .mdf/config.yaml%s, then verify with mdf check --full && mdf fa --against HEAD --quick", gs.DocPath, docRefClause)
			case inContracts || inSourceMod:
				reason = fmt.Sprintf("%q is already indexed, but tracks in %q did not link it in candidate index", gs.SourcePath, gs.DocPath)
				action = fmt.Sprintf("add %q to tracks: (or link it) in %s, then verify with mdf fa --against HEAD --quick", gs.SourcePath, gs.DocPath)
			case inModulePrefix:
				reason = fmt.Sprintf("%q falls under a module path but is excluded from source indexing by default rules (generated/test/hard-isolated/disposable_ignored/.md); tracks alone will not trigger fa", gs.SourcePath)
				action = fmt.Sprintf("after apply, add %q to contracts: in .mdf/config.yaml%s (do not re-run init --from-v3 --apply after editing .mdf/config.yaml), then verify with mdf check --full && confirm mdf fa --against HEAD --quick selects %s when only %q changes", gs.SourcePath, docRefClause, gs.DocPath, gs.SourcePath)
			default:
				reason = fmt.Sprintf("%q is outside both contracts: and all modules.<name>.paths:; tracks alone will not trigger fa", gs.SourcePath)
				action = fmt.Sprintf("after apply, add %q to contracts: (or the owning modules.<name>.paths: if normal source) in .mdf/config.yaml%s (do not re-run init --from-v3 --apply after editing .mdf/config.yaml), then verify with mdf check --full && confirm mdf fa --against HEAD --quick selects %s when only %q changes", gs.SourcePath, docRefClause, gs.DocPath, gs.SourcePath)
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
