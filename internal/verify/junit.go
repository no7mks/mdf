package verify

import (
	"bufio"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/scope"
)

type junitTestCase struct {
	Name       string
	Classname  string
	File       string
	HasError   bool
	HasFailure bool
	HasSkipped bool
}

type junitTestSuite struct {
	Name     string
	Package  string
	File     string
	Errors   int
	Failures int
	Cases    []junitTestCase
	Suites   []*junitTestSuite
}

type junitFailure struct {
	Name         string
	Classname    string
	File         string
	SuiteName    string
	SuitePackage string
	SuiteFile    string
}

type junitSuiteError struct {
	SuiteName string
	Package   string
	File      string
}

type junitCaseStatus struct {
	Name         string
	Classname    string
	File         string
	SuiteName    string
	SuitePackage string
	SuiteFile    string
	Status       string // "passed" | "skipped" | "failed"
}

type junitInspection struct {
	Valid              bool
	Parsed             junitParseResult
	HasExplicitFailure bool
	FailedTests        []FailedTest
	SuiteError         bool
}

type junitParseResult struct {
	Failures         []junitFailure
	SuiteErrors      []junitSuiteError
	Cases            []junitCaseStatus
	RootUnownedError bool
}

type moduleRerunPlan struct {
	Module     string
	Targets    []FailedTest
	SuiteError bool
}

type targetedInvocation struct {
	Argv []string
	Env  []string
}

type goTestEvent struct {
	Action  string `json:"Action"`
	Package string `json:"Package"`
	Test    string `json:"Test"`
	Output  string `json:"Output"`
}

type pkgTestKey struct {
	Pkg  string
	Test string
}

type goTestJSONSummary struct {
	SawAnyFail       bool
	FailedPkgs       map[string]bool
	ReadableOut      bytes.Buffer
	PassedByPkgTest  map[pkgTestKey]bool
	BadByPkgTest     map[pkgTestKey]bool
	SkippedByPkgTest map[pkgTestKey]bool
	FailedByPkgTest  map[pkgTestKey]bool
	PassedByName     map[string]bool
	BadByName        map[string]bool
	SkippedByName    map[string]bool
	FailedByName     map[string]bool
}

func newGoTestJSONSummary() goTestJSONSummary {
	return goTestJSONSummary{
		FailedPkgs:       make(map[string]bool),
		PassedByPkgTest:  make(map[pkgTestKey]bool),
		BadByPkgTest:     make(map[pkgTestKey]bool),
		SkippedByPkgTest: make(map[pkgTestKey]bool),
		FailedByPkgTest:  make(map[pkgTestKey]bool),
		PassedByName:     make(map[string]bool),
		BadByName:        make(map[string]bool),
		SkippedByName:    make(map[string]bool),
		FailedByName:     make(map[string]bool),
	}
}

// ParseJUnitFile reads and validates a JUnit XML file from disk.
func ParseJUnitFile(p string) (junitParseResult, error) {
	info, err := os.Stat(p)
	if err != nil || info.IsDir() {
		return junitParseResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("junit_report_missing_or_corrupted: cannot read JUnit report %q", p))
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return junitParseResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("junit_report_missing_or_corrupted: read %q: %v", p, err))
	}
	return ParseJUnitBytes(data)
}

// ParseJUnitBytes parses JUnit XML and performs bottom-up per-testsuite error/failure accounting.
func ParseJUnitBytes(data []byte) (junitParseResult, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return junitParseResult{}, errcode.New(errcode.ErrInvalidUsage, "junit_report_missing_or_corrupted: empty JUnit XML")
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	var rootStart *xml.StartElement
	for {
		tok, err := dec.Token()
		if err != nil {
			return junitParseResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("junit_report_missing_or_corrupted: invalid XML: %v", err))
		}
		if se, ok := tok.(xml.StartElement); ok {
			cp := se
			rootStart = &cp
			break
		}
	}

	var res junitParseResult
	switch rootStart.Name.Local {
	case "testsuite":
		s, err := parseSuiteElement(dec, *rootStart)
		if err != nil {
			return junitParseResult{}, err
		}
		accountSuite(s, &res)
	case "testsuites":
		rootErrs, rootFails, err := parseCountAttrs(rootStart.Attr)
		if err != nil {
			return junitParseResult{}, err
		}
		var topSuites []*junitTestSuite
		for {
			tok, err := dec.Token()
			if err != nil {
				return junitParseResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("junit_report_missing_or_corrupted: invalid XML: %v", err))
			}
			switch t := tok.(type) {
			case xml.StartElement:
				if t.Name.Local == "testsuite" {
					s, err := parseSuiteElement(dec, t)
					if err != nil {
						return junitParseResult{}, err
					}
					topSuites = append(topSuites, s)
				} else if err := skipElement(dec); err != nil {
					return junitParseResult{}, err
				}
			case xml.EndElement:
				goto doneRoot
			}
		}
	doneRoot:
		var sumTopErr, sumTopFail int
		for _, s := range topSuites {
			ae, af := accountSuite(s, &res)
			sumTopErr += ae
			sumTopFail += af
		}
		if rootErrs > sumTopErr || rootFails > sumTopFail {
			res.RootUnownedError = true
		}
	default:
		return junitParseResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("junit_report_missing_or_corrupted: unexpected root element <%s>", rootStart.Name.Local))
	}

	// Ensure no trailing broken XML syntax after root element.
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return junitParseResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("junit_report_missing_or_corrupted: trailing XML error: %v", err))
		}
		if _, isStart := tok.(xml.StartElement); isStart {
			return junitParseResult{}, errcode.New(errcode.ErrInvalidUsage, "junit_report_missing_or_corrupted: multiple root elements")
		}
	}

	return res, nil
}

func parseCountAttrs(attrs []xml.Attr) (errs int, fails int, err error) {
	for _, a := range attrs {
		switch a.Name.Local {
		case "errors":
			if strings.TrimSpace(a.Value) != "" {
				v, convErr := strconv.Atoi(strings.TrimSpace(a.Value))
				if convErr != nil || v < 0 {
					return 0, 0, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("junit_report_missing_or_corrupted: invalid errors attribute %q", a.Value))
				}
				errs = v
			}
		case "failures":
			if strings.TrimSpace(a.Value) != "" {
				v, convErr := strconv.Atoi(strings.TrimSpace(a.Value))
				if convErr != nil || v < 0 {
					return 0, 0, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("junit_report_missing_or_corrupted: invalid failures attribute %q", a.Value))
				}
				fails = v
			}
		}
	}
	return errs, fails, nil
}

func parseSuiteElement(dec *xml.Decoder, start xml.StartElement) (*junitTestSuite, error) {
	errs, fails, err := parseCountAttrs(start.Attr)
	if err != nil {
		return nil, err
	}
	s := &junitTestSuite{Errors: errs, Failures: fails}
	for _, a := range start.Attr {
		switch a.Name.Local {
		case "name":
			s.Name = a.Value
		case "package":
			s.Package = a.Value
		case "file":
			s.File = a.Value
		}
	}
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("junit_report_missing_or_corrupted: invalid XML inside <testsuite>: %v", err))
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "testsuite":
				child, err := parseSuiteElement(dec, t)
				if err != nil {
					return nil, err
				}
				s.Suites = append(s.Suites, child)
			case "testcase":
				tc, err := parseTestCaseElement(dec, t)
				if err != nil {
					return nil, err
				}
				s.Cases = append(s.Cases, tc)
			default:
				if err := skipElement(dec); err != nil {
					return nil, err
				}
			}
		case xml.EndElement:
			return s, nil
		}
	}
}

func parseTestCaseElement(dec *xml.Decoder, start xml.StartElement) (junitTestCase, error) {
	var tc junitTestCase
	for _, a := range start.Attr {
		switch a.Name.Local {
		case "name":
			tc.Name = a.Value
		case "classname":
			tc.Classname = a.Value
		case "file":
			tc.File = a.Value
		}
	}
	for {
		tok, err := dec.Token()
		if err != nil {
			return junitTestCase{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("junit_report_missing_or_corrupted: invalid XML inside <testcase>: %v", err))
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "error":
				tc.HasError = true
			case "failure":
				tc.HasFailure = true
			case "skipped":
				tc.HasSkipped = true
			}
			if err := skipElement(dec); err != nil {
				return junitTestCase{}, err
			}
		case xml.EndElement:
			return tc, nil
		}
	}
}

func skipElement(dec *xml.Decoder) error {
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("junit_report_missing_or_corrupted: invalid XML: %v", err))
		}
		switch tok.(type) {
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
		}
	}
	return nil
}

// accountSuite performs post-order bottom-up accounting per <testsuite> (B2).
func accountSuite(s *junitTestSuite, out *junitParseResult) (accountedErr int, accountedFail int) {
	var childErr, childFail int
	for _, child := range s.Suites {
		ce, cf := accountSuite(child, out)
		childErr += ce
		childFail += cf
	}

	var directErr, directFail int
	hasBlankFailure := false
	for _, tc := range s.Cases {
		if tc.HasError {
			directErr++
		}
		if tc.HasFailure {
			directFail++
		}
		if tc.HasError || tc.HasFailure {
			if strings.TrimSpace(tc.Name) == "" {
				hasBlankFailure = true
			} else {
				out.Cases = append(out.Cases, junitCaseStatus{
					Name:         tc.Name,
					Classname:    tc.Classname,
					File:         tc.File,
					SuiteName:    s.Name,
					SuitePackage: s.Package,
					SuiteFile:    s.File,
					Status:       "failed",
				})
				out.Failures = append(out.Failures, junitFailure{
					Name:         tc.Name,
					Classname:    tc.Classname,
					File:         tc.File,
					SuiteName:    s.Name,
					SuitePackage: s.Package,
					SuiteFile:    s.File,
				})
			}
		} else if strings.TrimSpace(tc.Name) != "" {
			st := "passed"
			if tc.HasSkipped {
				st = "skipped"
			}
			out.Cases = append(out.Cases, junitCaseStatus{
				Name:         tc.Name,
				Classname:    tc.Classname,
				File:         tc.File,
				SuiteName:    s.Name,
				SuitePackage: s.Package,
				SuiteFile:    s.File,
				Status:       st,
			})
		}
	}

	ownSuiteErr := s.Errors > directErr+childErr || s.Failures > directFail+childFail || hasBlankFailure
	if ownSuiteErr {
		out.SuiteErrors = append(out.SuiteErrors, junitSuiteError{
			SuiteName: s.Name,
			Package:   s.Package,
			File:      s.File,
		})
	}

	accountedErr = max(s.Errors, directErr+childErr)
	accountedFail = max(s.Failures, directFail+childFail)
	return accountedErr, accountedFail
}

func readGoModulePath(repoRoot string) string {
	data, err := os.ReadFile(filepath.Join(repoRoot, "go.mod"))
	if err != nil {
		return ""
	}
	for _, raw := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if strings.HasPrefix(line, "module ") {
			mod := strings.TrimSpace(strings.TrimPrefix(line, "module "))
			mod = strings.Trim(mod, `"`)
			return mod
		}
	}
	return ""
}

func mapJUnitToModules(repoRoot string, parsed junitParseResult, mods map[string]config.ModuleConfig) (map[string]*moduleRerunPlan, error) {
	goModPath := readGoModulePath(repoRoot)
	plans := make(map[string]*moduleRerunPlan)
	var unmapped []string

	if parsed.RootUnownedError {
		unmapped = append(unmapped, "<testsuites> root-level unaccounted error/failure")
	}

	ensurePlan := func(mod string) *moduleRerunPlan {
		p, ok := plans[mod]
		if !ok {
			p = &moduleRerunPlan{Module: mod}
			plans[mod] = p
		}
		return p
	}

	for _, se := range parsed.SuiteErrors {
		mod, _, ok := matchIdentifiersToModule([]string{se.File, se.Package, se.SuiteName}, goModPath, mods)
		if !ok {
			unmapped = append(unmapped, fmt.Sprintf("suite_error(name=%q, pkg=%q, file=%q)", se.SuiteName, se.Package, se.File))
			continue
		}
		ensurePlan(mod).SuiteError = true
	}

	seenTarget := make(map[string]map[FailedTest]struct{})
	for _, f := range parsed.Failures {
		mod, pkgHint, ok := matchIdentifiersToModule([]string{f.File, f.Classname, f.SuitePackage, f.SuiteName, f.SuiteFile}, goModPath, mods)
		if !ok {
			unmapped = append(unmapped, fmt.Sprintf("testcase(name=%q, class=%q, file=%q, suite=%q)", f.Name, f.Classname, f.File, f.SuiteName))
			continue
		}
		p := ensurePlan(mod)
		ft := FailedTest{Pkg: pkgHint, Name: f.Name}
		if seenTarget[mod] == nil {
			seenTarget[mod] = make(map[FailedTest]struct{})
		}
		if _, dup := seenTarget[mod][ft]; !dup {
			seenTarget[mod][ft] = struct{}{}
			p.Targets = append(p.Targets, ft)
		}
	}

	if len(unmapped) > 0 {
		sort.Strings(unmapped)
		return nil, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unmapped_junit_failure: cannot map JUnit failures to configured modules: %s", strings.Join(unmapped, "; ")))
	}

	for _, p := range plans {
		sort.Slice(p.Targets, func(i, j int) bool {
			if p.Targets[i].Pkg != p.Targets[j].Pkg {
				return p.Targets[i].Pkg < p.Targets[j].Pkg
			}
			return p.Targets[i].Name < p.Targets[j].Name
		})
	}
	return plans, nil
}

func matchIdentifiersToModule(rawIDs []string, goModPath string, mods map[string]config.ModuleConfig) (modName string, pkgHint string, ok bool) {
	// Extract best Go package hint across identifiers first.
	for _, raw := range rawIDs {
		s := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
		if s == "" || goModPath == "" {
			continue
		}
		if s == goModPath || (strings.HasPrefix(s, goModPath+"/") && !strings.ContainsAny(s, " \t")) {
			pkgHint = s
			break
		}
	}

	bestMod := ""
	bestLen := -1
	bestCand := ""
	bestRaw := ""
	for _, raw := range rawIDs {
		s := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
		if s == "" {
			continue
		}
		candidates := candidateRepoPaths(s, goModPath)
		for _, cand := range candidates {
			if m, mlen, matched := longestModuleMatch(cand, mods); matched {
				if mlen > bestLen || (mlen == bestLen && (bestMod == "" || m < bestMod)) {
					bestMod = m
					bestLen = mlen
					bestCand = cand
					bestRaw = s
				}
			}
		}
	}
	if bestLen >= 0 {
		if pkgHint == "" && goModPath != "" {
			pkgHint = deriveGoPkgHint(bestCand, bestRaw, goModPath)
		}
		return bestMod, pkgHint, true
	}
	return "", "", false
}

func candidateRepoPaths(raw, goModPath string) []string {
	var out []string
	add := func(s string) {
		s = strings.TrimPrefix(s, "./")
		s = strings.Trim(s, "/")
		if s == "" {
			s = "."
		}
		out = append(out, s)
	}
	if goModPath != "" {
		if raw == goModPath {
			add(".")
		} else if strings.HasPrefix(raw, goModPath+"/") {
			add(strings.TrimPrefix(raw, goModPath+"/"))
		}
	}
	add(raw)
	if !strings.Contains(raw, "/") && strings.Contains(raw, ".") {
		// Support dotted classnames (e.g. pkg.mod.TestSuite).
		add(strings.ReplaceAll(raw, ".", "/"))
	}
	return out
}

func deriveGoPkgHint(relPath, raw, goModPath string) string {
	if strings.HasSuffix(raw, ".go") {
		dir := path.Dir(relPath)
		if dir == "." || dir == "" {
			return goModPath
		}
		return goModPath + "/" + dir
	}
	if relPath == "." {
		return goModPath
	}
	if !strings.ContainsAny(relPath, " \t") && !strings.Contains(path.Base(relPath), ".") {
		return goModPath + "/" + relPath
	}
	return ""
}

func longestModuleMatch(relPath string, mods map[string]config.ModuleConfig) (string, int, bool) {
	bestName := ""
	bestLen := -1
	for name, m := range mods {
		for _, mp := range m.EffectivePaths() {
			if !scope.PathMatchesPrefix(relPath, mp) {
				continue
			}
			mlen := len(mp)
			if mp == "." {
				mlen = 0
			}
			if mlen > bestLen || (mlen == bestLen && (bestName == "" || name < bestName)) {
				bestName = name
				bestLen = mlen
			}
		}
	}
	return bestName, bestLen, bestLen >= 0
}

const forbiddenShellChars = "|&;<>$()`'\"\\*?[]{}~#\r\n"

var incompatibleGoTestFlags = map[string]bool{
	"-run":        true,
	"-test.run":   true,
	"-skip":       true,
	"-test.skip":  true,
	"-json":       true,
	"-test.json":  true,
	"-list":       true,
	"-test.list":  true,
	"-c":          true,
	"-i":          true,
	"-o":          true,
	"-exec":       true,
	"-bench":      true,
	"-test.bench": true,
	"-fuzz":       true,
	"-test.fuzz":  true,
}

func isValidEnvAssignment(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	key := tok[:eq]
	for i := 0; i < len(key); i++ {
		c := key[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

// parseSimpleGoTest verifies whether testCmd is eligible for shell-free targeted_argv execution (B1).
func parseSimpleGoTest(testCmd string) (env []string, rest []string, ok bool) {
	env, rest, _, ok = parseGoTestCmd(testCmd, false)
	return env, rest, ok
}

// parseGoTestForJSON verifies whether testCmd is a plain, unfiltered `go test` command
// suitable for JSON test-event collection (either already emitting -json or safe to append -json).
func parseGoTestForJSON(testCmd string) (env []string, rest []string, hasJSON bool, ok bool) {
	return parseGoTestCmd(testCmd, true)
}

// parseGoTestForRerun verifies whether testCmd is eligible for targeted `go test -json -count=1` rerun,
// sharing the exact PATH/-C/shell-metachar safety rules as parseGoTestForJSON while rejecting non-1 -count.
func parseGoTestForRerun(testCmd string) (env []string, rest []string, ok bool) {
	env, rest, _, ok = parseGoTestCmd(testCmd, true)
	if !ok {
		return nil, nil, false
	}
	for j := 0; j < len(rest); j++ {
		tok := rest[j]
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			continue
		}
		norm := tok
		if strings.HasPrefix(norm, "--") {
			norm = norm[1:]
		}
		flagName, flagVal, hasEq := norm, "", false
		if eq := strings.IndexByte(norm, '='); eq >= 0 {
			flagName, flagVal, hasEq = norm[:eq], norm[eq+1:], true
		}
		if flagName == "-count" || flagName == "-test.count" {
			if hasEq {
				if flagVal != "1" {
					return nil, nil, false
				}
			} else {
				if j+1 >= len(rest) || rest[j+1] != "1" {
					return nil, nil, false
				}
				j++
			}
		}
	}
	return env, rest, true
}

func isPathEnvOverride(entry string) bool {
	eq := strings.IndexByte(entry, '=')
	if eq <= 0 {
		return false
	}
	key := entry[:eq]
	if runtime.GOOS == "windows" {
		return strings.EqualFold(key, "PATH")
	}
	return key == "PATH"
}

func parseGoTestCmd(testCmd string, allowJSON bool) (env []string, rest []string, hasJSON bool, ok bool) {
	if strings.TrimSpace(testCmd) == "" || strings.ContainsAny(testCmd, forbiddenShellChars) {
		return nil, nil, false, false
	}
	fields := strings.Fields(testCmd)
	i := 0
	for i < len(fields) && isValidEnvAssignment(fields[i]) {
		if isPathEnvOverride(fields[i]) {
			// exec.Command resolves "go" via host PATH, so PATH overrides must stay in the original shell.
			return nil, nil, false, false
		}
		env = append(env, fields[i])
		i++
	}
	if i+2 > len(fields) || fields[i] != "go" || fields[i+1] != "test" {
		return nil, nil, false, false
	}
	rest = fields[i+2:]
	for j := 0; j < len(rest); j++ {
		tok := rest[j]
		if tok == "--" || tok == "-args" || tok == "--args" {
			return nil, nil, false, false
		}
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			continue
		}
		norm := tok
		if strings.HasPrefix(norm, "--") {
			norm = norm[1:]
		}
		flagName := norm
		flagVal := ""
		hasEq := false
		if eq := strings.IndexByte(norm, '='); eq >= 0 {
			flagName = norm[:eq]
			flagVal = norm[eq+1:]
			hasEq = true
		}
		if flagName == "-C" {
			// -C must remain the first flag and changes package resolution base directory.
			return nil, nil, false, false
		}
		if flagName == "-json" || flagName == "-test.json" {
			if !allowJSON {
				return nil, nil, false, false
			}
			if hasEq {
				b, err := strconv.ParseBool(flagVal)
				if err != nil || !b {
					return nil, nil, false, false
				}
			}
			hasJSON = true
			continue
		}
		if incompatibleGoTestFlags[flagName] {
			return nil, nil, false, false
		}
		if !allowJSON && (flagName == "-count" || flagName == "-test.count") {
			if hasEq {
				if flagVal != "1" {
					return nil, nil, false, false
				}
			} else {
				if j+1 >= len(rest) || rest[j+1] != "1" {
					return nil, nil, false, false
				}
				j++
			}
		}
	}
	return env, rest, hasJSON, true
}

func validTargetTestNames(targets []FailedTest) bool {
	if len(targets) == 0 {
		return false
	}
	for _, t := range targets {
		if t.Name == "" {
			return false
		}
		for _, r := range t.Name {
			if unicode.IsSpace(r) || !unicode.IsPrint(r) {
				return false
			}
		}
	}
	return true
}

var goTestBoolFlags = map[string]bool{
	"-a":          true,
	"-n":          true,
	"-x":          true,
	"-v":          true,
	"-race":       true,
	"-msan":       true,
	"-asan":       true,
	"-cover":      true,
	"-short":      true,
	"-failfast":   true,
	"-fullpath":   true,
	"-json":       true,
	"-linkshared": true,
	"-trimpath":   true,
	"-work":       true,
	"-buildvcs":   true,
	"-i":          true,
	"-c":          true,
	"-benchmem":   true,
	"-modcacherw": true,
	"-artifacts":  true,
	// test. prefixed boolean flags
	"-test.v":        true,
	"-test.short":    true,
	"-test.failfast": true,
	"-test.fullpath": true,
	"-test.json":     true,
	"-test.benchmem": true,
}

var goTestValueFlags = map[string]bool{
	"-C":                    true,
	"-p":                    true,
	"-asmflags":             true,
	"-buildmode":            true,
	"-compiler":             true,
	"-gccgoflags":           true,
	"-gcflags":              true,
	"-installsuffix":        true,
	"-ldflags":              true,
	"-mod":                  true,
	"-modfile":              true,
	"-overlay":              true,
	"-pgo":                  true,
	"-pkgdir":               true,
	"-tags":                 true,
	"-toolexec":             true,
	"-count":                true,
	"-timeout":              true,
	"-cpu":                  true,
	"-parallel":             true,
	"-shuffle":              true,
	"-vet":                  true,
	"-covermode":            true,
	"-coverpkg":             true,
	"-coverprofile":         true,
	"-outputdir":            true,
	"-benchtime":            true,
	"-fuzztime":             true,
	"-fuzzminimizetime":     true,
	"-blockprofile":         true,
	"-blockprofilerate":     true,
	"-cpuprofile":           true,
	"-memprofile":           true,
	"-memprofilerate":       true,
	"-mutexprofile":         true,
	"-mutexprofilefraction": true,
	"-trace":                true,
	// test. prefixed value flags
	"-test.count":                true,
	"-test.timeout":              true,
	"-test.cpu":                  true,
	"-test.parallel":             true,
	"-test.shuffle":              true,
	"-test.coverprofile":         true,
	"-test.outputdir":            true,
	"-test.blockprofile":         true,
	"-test.blockprofilerate":     true,
	"-test.cpuprofile":           true,
	"-test.memprofile":           true,
	"-test.memprofilerate":       true,
	"-test.mutexprofile":         true,
	"-test.mutexprofilefraction": true,
	"-test.trace":                true,
}

func splitGoTestFlagsAndPkgs(rest []string) (flags []string, origPkgs []string, canReplace bool) {
	canReplace = true
	for i := 0; i < len(rest); i++ {
		tok := rest[i]
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			if strings.HasSuffix(tok, ".go") {
				// File-list invocations emit synthetic package "command-line-arguments"; keep original command.
				return nil, nil, false
			}
			origPkgs = append(origPkgs, tok)
			continue
		}
		norm := tok
		if strings.HasPrefix(norm, "--") {
			norm = norm[1:]
		}
		if eq := strings.IndexByte(norm, '='); eq >= 0 {
			flagName := norm[:eq]
			flagVal := norm[eq+1:]
			if (flagName == "-json" || flagName == "-test.json") && flagVal == "true" {
				continue
			}
			if (flagName == "-count" || flagName == "-test.count") && flagVal == "1" {
				continue
			}
			flags = append(flags, tok)
			continue
		}
		if norm == "-json" || norm == "-test.json" {
			continue
		}
		if goTestBoolFlags[norm] {
			flags = append(flags, tok)
			continue
		}
		if goTestValueFlags[norm] {
			if (norm == "-count" || norm == "-test.count") && i+1 < len(rest) && rest[i+1] == "1" {
				i++
				continue
			}
			flags = append(flags, tok)
			if i+1 < len(rest) {
				i++
				flags = append(flags, rest[i])
			}
			continue
		}
		// Unknown flag without '=': if followed by a non-flag token, conservatively refuse rewrite.
		if i+1 < len(rest) && !strings.HasPrefix(rest[i+1], "-") {
			return nil, nil, false
		}
		flags = append(flags, tok)
	}
	return flags, origPkgs, canReplace
}

func resolveGoTestPkgArg(pkg, goModPath, repoRoot string) (string, bool) {
	if pkg == "" || pkg == "command-line-arguments" || strings.HasPrefix(pkg, "-") || strings.ContainsAny(pkg, " \t\r\n") {
		return "", false
	}
	if goModPath != "" {
		if pkg == goModPath {
			return ".", true
		}
		if strings.HasPrefix(pkg, goModPath+"/") {
			rel := strings.TrimPrefix(pkg, goModPath+"/")
			if repoRoot == "" {
				return "./" + rel, true
			}
			if info, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(rel))); err == nil && info.IsDir() {
				return "./" + rel, true
			}
		}
	}
	return pkg, true
}

func extractFailedTestsFromGoJSON(summary goTestJSONSummary) (targets []FailedTest, suiteErr bool) {
	if len(summary.FailedByPkgTest) == 0 {
		return nil, true
	}
	countByPkg := make(map[string]int)
	hasSyntheticPkg := false
	targets = make([]FailedTest, 0, len(summary.FailedByPkgTest))
	for k := range summary.FailedByPkgTest {
		if k.Pkg == "command-line-arguments" {
			hasSyntheticPkg = true
		}
		targets = append(targets, FailedTest{Pkg: k.Pkg, Name: k.Test})
		countByPkg[k.Pkg]++
	}
	sort.Slice(targets, func(i, j int) bool {
		if targets[i].Pkg != targets[j].Pkg {
			return targets[i].Pkg < targets[j].Pkg
		}
		return targets[i].Name < targets[j].Name
	})
	if hasSyntheticPkg {
		return targets, true
	}
	for pkg := range summary.FailedPkgs {
		if countByPkg[pkg] == 0 {
			return targets, true
		}
	}
	return targets, false
}

func buildTargetedGoTestInvocations(env, rest []string, targets []FailedTest, goModPath, repoRoot string) ([]targetedInvocation, bool) {
	// Fold ancestor tests only when constructing -run patterns (retaining all original targets for pass verification).
	var runTargets []FailedTest
	for _, t := range targets {
		isAncestor := false
		prefix := t.Name + "/"
		for _, other := range targets {
			if other.Pkg == t.Pkg && strings.HasPrefix(other.Name, prefix) {
				isAncestor = true
				break
			}
		}
		if !isAncestor {
			runTargets = append(runTargets, t)
		}
	}

	flags, origPkgs, canReplace := splitGoTestFlagsAndPkgs(rest)
	if !canReplace {
		return nil, false
	}

	// Group by package (sorted for deterministic execution).
	type pkgGroup struct {
		top map[string]struct{}
		sub map[string]struct{}
	}
	byPkg := make(map[string]*pkgGroup)
	for _, t := range runTargets {
		g := byPkg[t.Pkg]
		if g == nil {
			g = &pkgGroup{top: make(map[string]struct{}), sub: make(map[string]struct{})}
			byPkg[t.Pkg] = g
		}
		if strings.Contains(t.Name, "/") {
			g.sub[t.Name] = struct{}{}
		} else {
			g.top[t.Name] = struct{}{}
		}
	}
	pkgs := make([]string, 0, len(byPkg))
	for pkg := range byPkg {
		pkgs = append(pkgs, pkg)
	}
	sort.Strings(pkgs)

	var invs []targetedInvocation
	for _, pkg := range pkgs {
		g := byPkg[pkg]
		var tailArgs []string
		if pkg != "" {
			pkgArg, ok := resolveGoTestPkgArg(pkg, goModPath, repoRoot)
			if !ok {
				return nil, false
			}
			tailArgs = make([]string, 0, len(flags)+1)
			tailArgs = append(tailArgs, flags...)
			tailArgs = append(tailArgs, pkgArg)
		} else {
			tailArgs = make([]string, 0, len(flags)+len(origPkgs))
			tailArgs = append(tailArgs, flags...)
			tailArgs = append(tailArgs, origPkgs...)
		}

		makeInv := func(pattern string) targetedInvocation {
			argv := make([]string, 0, 6+len(tailArgs))
			argv = append(argv, "go", "test", "-json", "-count=1", "-run", pattern)
			argv = append(argv, tailArgs...)
			cpEnv := append([]string(nil), env...)
			return targetedInvocation{Argv: argv, Env: cpEnv}
		}

		var topNames []string
		for n := range g.top {
			topNames = append(topNames, n)
		}
		sort.Strings(topNames)

		var subNames []string
		for n := range g.sub {
			subNames = append(subNames, n)
		}
		sort.Strings(subNames)

		if len(topNames) > 0 {
			var pattern string
			if len(topNames) == 1 {
				pattern = "^" + regexp.QuoteMeta(topNames[0]) + "$"
			} else {
				escaped := make([]string, len(topNames))
				for i, n := range topNames {
					escaped[i] = regexp.QuoteMeta(n)
				}
				pattern = "^(?:" + strings.Join(escaped, "|") + ")$"
			}
			invs = append(invs, makeInv(pattern))
		}

		for _, sub := range subNames {
			segs := strings.Split(sub, "/")
			for i, seg := range segs {
				segs[i] = "^" + regexp.QuoteMeta(seg) + "$"
			}
			invs = append(invs, makeInv(strings.Join(segs, "/")))
		}
	}

	if len(invs) == 0 {
		return nil, false
	}
	return invs, true
}

func mergeGoTestJSONEvents(dst *goTestJSONSummary, stdout []byte) error {
	rd := bufio.NewReader(bytes.NewReader(stdout))
	var firstErr error
	for {
		line, err := rd.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var ev goTestEvent
			if uErr := json.Unmarshal(trimmed, &ev); uErr != nil {
				dst.ReadableOut.Write(line)
				if firstErr == nil {
					firstErr = fmt.Errorf("invalid go test -json event line: %w", uErr)
				}
			} else {
				switch ev.Action {
				case "output", "build-output":
					dst.ReadableOut.WriteString(ev.Output)
				case "build-fail":
					dst.SawAnyFail = true
					dst.FailedPkgs[ev.Package] = true
				case "fail":
					dst.SawAnyFail = true
					if ev.Test != "" {
						key := pkgTestKey{Pkg: ev.Package, Test: ev.Test}
						dst.BadByPkgTest[key] = true
						dst.FailedByPkgTest[key] = true
						dst.BadByName[ev.Test] = true
						dst.FailedByName[ev.Test] = true
					} else {
						dst.FailedPkgs[ev.Package] = true
					}
				case "skip":
					if ev.Test != "" {
						key := pkgTestKey{Pkg: ev.Package, Test: ev.Test}
						dst.BadByPkgTest[key] = true
						dst.SkippedByPkgTest[key] = true
						dst.BadByName[ev.Test] = true
						dst.SkippedByName[ev.Test] = true
					}
				case "pass":
					if ev.Test != "" {
						dst.PassedByPkgTest[pkgTestKey{Pkg: ev.Package, Test: ev.Test}] = true
						dst.PassedByName[ev.Test] = true
					}
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			if firstErr == nil {
				firstErr = err
			}
			break
		}
	}
	return firstErr
}

func findUnpassedTargets(targets []FailedTest, summary goTestJSONSummary) []FailedTest {
	var unpassed []FailedTest
	for _, t := range targets {
		if t.Pkg != "" {
			key := pkgTestKey{Pkg: t.Pkg, Test: t.Name}
			if !summary.PassedByPkgTest[key] || summary.BadByPkgTest[key] {
				unpassed = append(unpassed, t)
			}
		} else {
			if !summary.PassedByName[t.Name] || summary.BadByName[t.Name] {
				unpassed = append(unpassed, t)
			}
		}
	}
	return unpassed
}

// inspectJUnitReport parses junitPath once and surfaces explicit failures/errors/suite errors
// regardless of process exit code. Missing, empty, or malformed reports return Valid=false.
func inspectJUnitReport(repoRoot, junitPath string) junitInspection {
	info, err := os.Stat(junitPath)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return junitInspection{}
	}
	parsed, err := ParseJUnitFile(junitPath)
	if err != nil {
		return junitInspection{}
	}
	hasExplicitFailure := len(parsed.Failures) > 0 || len(parsed.SuiteErrors) > 0 || parsed.RootUnownedError
	res := junitInspection{
		Valid:              true,
		Parsed:             parsed,
		HasExplicitFailure: hasExplicitFailure,
	}
	if !hasExplicitFailure {
		return res
	}
	if len(parsed.SuiteErrors) > 0 || parsed.RootUnownedError || len(parsed.Failures) == 0 {
		res.SuiteError = true
		return res
	}
	goModPath := readGoModulePath(repoRoot)
	seen := make(map[FailedTest]struct{}, len(parsed.Failures))
	for _, f := range parsed.Failures {
		pkgHint := ""
		if goModPath != "" {
			for _, id := range []string{f.Classname, f.SuitePackage, f.SuiteName} {
				s := strings.TrimSpace(strings.ReplaceAll(id, "\\", "/"))
				if s == goModPath || (strings.HasPrefix(s, goModPath+"/") && !strings.ContainsAny(s, " \t")) {
					pkgHint = s
					break
				}
			}
		}
		ft := FailedTest{Pkg: pkgHint, Name: f.Name}
		if _, dup := seen[ft]; !dup {
			seen[ft] = struct{}{}
			res.FailedTests = append(res.FailedTests, ft)
		}
	}
	return res
}

type testTargetQualifier struct {
	RawQual   string
	NormFile  string
	PkgImport string
	TestName  string
	HasColon  bool
	IsGoFile  bool
	IsFile    bool
	IsGoDot   bool
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isLikelyFileExt(norm string) bool {
	ext := path.Ext(norm)
	if ext == "" || len(ext) == 1 {
		return false
	}
	suf := ext[1:]
	if isDigits(suf) || (suf[0] == 'v' && isDigits(suf[1:])) {
		return false
	}
	return true
}

func normJUnitFile(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	if s == "" {
		return ""
	}
	clean := path.Clean(strings.TrimPrefix(s, "./"))
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return ""
	}
	return clean
}

// effectiveJUnitCaseFile prefers a directory-qualified path from either testcase.file or
// testsuite.file so a bare testcase basename never shadows a directory-qualified suite file.
func effectiveJUnitCaseFile(c junitCaseStatus) string {
	cf := normJUnitFile(c.File)
	sf := normJUnitFile(c.SuiteFile)
	if strings.Contains(cf, "/") {
		return cf
	}
	if strings.Contains(sf, "/") {
		return sf
	}
	if cf != "" {
		return cf
	}
	return sf
}

func junitCaseHasIdentity(c junitCaseStatus) bool {
	if effectiveJUnitCaseFile(c) != "" {
		return true
	}
	if strings.TrimSpace(c.Classname) != "" || strings.TrimSpace(c.SuitePackage) != "" {
		return true
	}
	sn := strings.TrimSpace(strings.ReplaceAll(c.SuiteName, "\\", "/"))
	return strings.ContainsAny(sn, "/.")
}

// splitClassAndMethodOutsideBrackets splits "Class::method" or "A::B::method" ONLY when "::"
// appears before the first '[' so literal "::" inside parameterized IDs (e.g. test_ip[::1]) is never split.
func splitClassAndMethodOutsideBrackets(testName string) (cls, method string, ok bool) {
	limit := len(testName)
	if br := strings.IndexByte(testName, '['); br >= 0 {
		limit = br
	}
	idx := strings.LastIndex(testName[:limit], "::")
	if idx <= 0 || idx+2 >= len(testName) {
		return "", "", false
	}
	return testName[:idx], testName[idx+2:], true
}

func fileOwnedByOtherModule(modName, normFile string, mods map[string]config.ModuleConfig) bool {
	if modName == "" || normFile == "" || len(mods) == 0 {
		return false
	}
	owner, _, ok := longestModuleMatch(normFile, mods)
	return ok && owner != modName
}

func matchGoPkgQualifier(target, goModPath string) testTargetQualifier {
	if left, right, ok := strings.Cut(target, "::"); ok && strings.TrimSpace(left) != "" && right != "" {
		rawQual := strings.TrimSpace(strings.ReplaceAll(left, "\\", "/"))
		norm := normJUnitFile(rawQual)
		if norm != "" && strings.HasSuffix(strings.ToLower(norm), ".go") {
			pkgImport := ""
			if goModPath != "" {
				dir := strings.Trim(path.Dir(norm), "/")
				if dir == "" || dir == "." {
					pkgImport = goModPath
				} else {
					pkgImport = goModPath + "/" + dir
				}
			}
			return testTargetQualifier{
				RawQual:   rawQual,
				NormFile:  norm,
				PkgImport: pkgImport,
				TestName:  right,
				HasColon:  true,
				IsGoFile:  true,
			}
		}
		isGoModPkg := goModPath != "" && (norm == goModPath || strings.HasPrefix(norm, goModPath+"/"))
		if norm != "" && !isGoModPkg && strings.Contains(norm, "/") && isLikelyFileExt(norm) {
			return testTargetQualifier{
				RawQual:  rawQual,
				NormFile: norm,
				TestName: right,
				HasColon: true,
				IsFile:   true,
			}
		}
		pkgImport := rawQual
		if goModPath != "" {
			clean := strings.TrimPrefix(rawQual, "./")
			clean = strings.Trim(clean, "/")
			switch {
			case clean == "" || clean == ".":
				pkgImport = goModPath
			case rawQual == goModPath || strings.HasPrefix(rawQual, goModPath+"/"):
				pkgImport = strings.TrimRight(rawQual, "/")
			default:
				pkgImport = goModPath + "/" + clean
			}
		}
		return testTargetQualifier{
			RawQual:   rawQual,
			PkgImport: pkgImport,
			TestName:  right,
			HasColon:  true,
		}
	}
	if goModPath != "" && (strings.HasPrefix(target, goModPath+".") || strings.HasPrefix(target, goModPath+"/")) {
		return testTargetQualifier{
			IsGoDot: true,
		}
	}
	return testTargetQualifier{TestName: target}
}

func worstTestStatus(cur, next string) string {
	rank := map[string]int{"": 0, "missing": 1, "unconfirmed": 2, "passed": 3, "skipped": 4, "failed": 5}
	if rank[next] > rank[cur] {
		return next
	}
	return cur
}

func extractRecordedTestsFromGoJSON(targets []string, summary goTestJSONSummary, parseErr error, goModPath, modName string, mods map[string]config.ModuleConfig) map[string]string {
	out := make(map[string]string, len(targets))
	if parseErr != nil {
		for _, t := range targets {
			out[t] = "missing"
		}
		return out
	}
	statusForKey := func(key pkgTestKey) string {
		switch {
		case summary.FailedByPkgTest[key]:
			return "failed"
		case summary.SkippedByPkgTest[key]:
			return "skipped"
		case summary.PassedByPkgTest[key] && !summary.BadByPkgTest[key]:
			return "passed"
		default:
			return "missing"
		}
	}
	sawBareName := func(name string) bool {
		return summary.FailedByName[name] || summary.SkippedByName[name] || summary.PassedByName[name]
	}
	for _, t := range targets {
		q := matchGoPkgQualifier(t, goModPath)
		if (q.IsFile || q.IsGoFile) && fileOwnedByOtherModule(modName, q.NormFile, mods) {
			out[t] = "missing"
			continue
		}
		// Preserve literal full test names (including "::" inside Go subtest names) before package-qualifier parsing.
		if sawBareName(t) {
			switch {
			case summary.FailedByName[t]:
				out[t] = "failed"
			case summary.SkippedByName[t]:
				out[t] = "skipped"
			case summary.PassedByName[t] && !summary.BadByName[t]:
				out[t] = "passed"
			default:
				out[t] = "missing"
			}
			continue
		}
		switch {
		case q.IsFile:
			if sawBareName(q.TestName) {
				out[t] = "unconfirmed"
			} else {
				out[t] = "missing"
			}
		case q.IsGoFile:
			if q.PkgImport == "" {
				if sawBareName(q.TestName) {
					out[t] = "unconfirmed"
				} else {
					out[t] = "missing"
				}
				continue
			}
			out[t] = statusForKey(pkgTestKey{Pkg: q.PkgImport, Test: q.TestName})
		case q.HasColon:
			out[t] = statusForKey(pkgTestKey{Pkg: q.PkgImport, Test: q.TestName})
		case q.IsGoDot:
			best := "missing"
			for k := range summary.FailedByPkgTest {
				if k.Pkg+"."+k.Test == t {
					best = worstTestStatus(best, "failed")
				}
			}
			for k := range summary.SkippedByPkgTest {
				if k.Pkg+"."+k.Test == t {
					best = worstTestStatus(best, "skipped")
				}
			}
			for k := range summary.PassedByPkgTest {
				if k.Pkg+"."+k.Test == t && !summary.BadByPkgTest[k] {
					best = worstTestStatus(best, "passed")
				}
			}
			out[t] = best
		default:
			out[t] = "missing"
		}
	}
	return out
}

func fullGoPkgID(raw, goModPath string) string {
	if goModPath == "" {
		return ""
	}
	s := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	if s == goModPath || (strings.HasPrefix(s, goModPath+"/") && !strings.ContainsAny(s, " \t")) {
		return s
	}
	return ""
}

func relGoPkgID(raw, goModPath string) string {
	if goModPath == "" {
		return ""
	}
	s := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	if s == "" || strings.ContainsAny(s, " \t") {
		return ""
	}
	rel := strings.Trim(strings.TrimPrefix(s, "./"), "/")
	if rel == "" || rel == "." {
		return goModPath
	}
	if strings.Contains(rel, "/") {
		return goModPath + "/" + rel
	}
	return ""
}

func goFilePkgID(raw, goModPath string) string {
	if goModPath == "" {
		return ""
	}
	s := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	if !strings.HasSuffix(s, ".go") || strings.ContainsAny(s, " \t") || !strings.Contains(s, "/") {
		return ""
	}
	dir := strings.Trim(path.Dir(strings.TrimPrefix(s, "./")), "/")
	if dir == "" || dir == "." {
		return goModPath
	}
	return goModPath + "/" + dir
}

func junitCasePkgIDs(c junitCaseStatus, goModPath string) []string {
	for _, cand := range []string{c.Classname, c.SuitePackage, c.SuiteName} {
		if full := fullGoPkgID(cand, goModPath); full != "" {
			return []string{full}
		}
	}
	for _, cand := range []string{
		relGoPkgID(c.Classname, goModPath),
		relGoPkgID(c.SuitePackage, goModPath),
		goFilePkgID(effectiveJUnitCaseFile(c), goModPath),
		relGoPkgID(c.SuiteName, goModPath),
	} {
		if cand != "" {
			return []string{cand}
		}
	}
	norm := func(raw string) string {
		return strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	}
	addGoOrRaw := func(out *[]string, raw string) {
		s := norm(raw)
		if s == "" {
			return
		}
		*out = append(*out, s)
		if goModPath != "" && !strings.HasPrefix(s, goModPath+"/") && s != goModPath {
			rel := strings.Trim(strings.TrimPrefix(s, "./"), "/")
			if rel == "" || rel == "." {
				*out = append(*out, goModPath)
			} else if !strings.ContainsAny(rel, " \t") {
				*out = append(*out, goModPath+"/"+rel)
			}
		}
	}
	var ids []string
	addGoOrRaw(&ids, c.Classname)
	addGoOrRaw(&ids, c.SuitePackage)
	addGoOrRaw(&ids, c.SuiteName)
	return ids
}

func isRootRepoFile(repoRoot, norm string) bool {
	if repoRoot == "" || norm == "" || strings.Contains(norm, "/") || norm == "." || norm == ".." {
		return false
	}
	info, err := os.Stat(filepath.Join(repoRoot, norm))
	return err == nil && !info.IsDir()
}

func strongGoPkgID(c junitCaseStatus, goModPath string) string {
	for _, cand := range []string{c.Classname, c.SuitePackage, c.SuiteName} {
		if full := fullGoPkgID(cand, goModPath); full != "" {
			return full
		}
	}
	for _, cand := range []string{
		relGoPkgID(c.Classname, goModPath),
		relGoPkgID(c.SuitePackage, goModPath),
		goFilePkgID(effectiveJUnitCaseFile(c), goModPath),
		relGoPkgID(c.SuiteName, goModPath),
	} {
		if cand != "" {
			return cand
		}
	}
	return ""
}

func isConfirmedGoPkgTarget(q testTargetQualifier, goModPath string) bool {
	if goModPath == "" {
		return false
	}
	if q.IsGoDot {
		return true
	}
	if q.HasColon && !q.IsFile && !q.IsGoFile {
		return q.RawQual == goModPath || strings.HasPrefix(q.RawQual, goModPath+"/")
	}
	return false
}

func goPkgRelDir(pkgImport, goModPath string) string {
	if goModPath == "" || pkgImport == "" || pkgImport == goModPath {
		return ""
	}
	return strings.TrimPrefix(pkgImport, goModPath+"/")
}

func explicitGoPkgMatch(c junitCaseStatus, goModPath, pkgImport, relDir string) (matched bool, hasStrong bool) {
	// Follow junitCasePkgIDs full/dir-qualified priority: never let a short package override a conflicting full path.
	if strong := strongGoPkgID(c, goModPath); strong != "" {
		return pkgImport != "" && strong == pkgImport, true
	}
	// Only fall back to explicit relative suite package when no strong package identity is present.
	if relDir != "" && relDir != "." {
		sp := strings.Trim(strings.TrimPrefix(strings.TrimSpace(strings.ReplaceAll(c.SuitePackage, "\\", "/")), "./"), "/")
		if sp == relDir {
			return true, false
		}
	}
	return false, false
}

func extractRecordedTestsFromParsedJUnit(targets []string, parsed junitParseResult, goModPath, modName string, mods map[string]config.ModuleConfig, repoRoot ...string) map[string]string {
	rootDir := ""
	if len(repoRoot) > 0 {
		rootDir = repoRoot[0]
	}
	out := make(map[string]string, len(targets))
	for _, t := range targets {
		q := matchGoPkgQualifier(t, goModPath)
		if !q.IsFile && !q.IsGoFile && q.HasColon && !strings.Contains(q.RawQual, "/") && !isConfirmedGoPkgTarget(q, goModPath) {
			norm := normJUnitFile(q.RawQual)
			if norm != "" && norm != "." && norm != ".." {
				isRootFile := isRootRepoFile(rootDir, norm)
				if !isRootFile {
					for _, c := range parsed.Cases {
						if effectiveJUnitCaseFile(c) == norm {
							isRootFile = true
							break
						}
					}
				}
				if isRootFile {
					q.IsFile = true
					q.NormFile = norm
				}
			}
		}
		if (q.IsFile || q.IsGoFile) && fileOwnedByOtherModule(modName, q.NormFile, mods) {
			out[t] = "missing"
			continue
		}
		// Preserve literal full test names (including "::" inside Go subtest names) before package-qualifier parsing.
		literalMatched := false
		best := "missing"
		for _, c := range parsed.Cases {
			if c.Name == t {
				literalMatched = true
				best = worstTestStatus(best, c.Status)
			}
		}
		if literalMatched {
			out[t] = best
			continue
		}
		anyMatched := false
		sawUnconfirmed := false
		clsPart, methodPart, hasClsMethod := "", "", false
		baseDotted := ""
		if q.IsFile {
			clsPart, methodPart, hasClsMethod = splitClassAndMethodOutsideBrackets(q.TestName)
			baseDotted = strings.ReplaceAll(strings.TrimSuffix(q.NormFile, path.Ext(q.NormFile)), "/", ".")
		}
		for _, c := range parsed.Cases {
			matched := false
			caseFile := effectiveJUnitCaseFile(c)
			switch {
			case q.IsFile:
				dottedCls := strings.ReplaceAll(clsPart, "::", ".")
				// Priority 1: exact verbatim name comparison (never strip "::" inside "[...]").
				if c.Name == q.TestName {
					if caseFile != "" {
						if caseFile == q.NormFile {
							matched = true
						} else if strings.Contains(caseFile, "/") || !strings.Contains(q.NormFile, "/") {
							continue
						} else if c.Classname == baseDotted {
							matched = true
						} else if c.Classname == "" && c.SuitePackage == "" {
							sawUnconfirmed = true
						}
					} else if c.Classname == baseDotted {
						matched = true
					} else if !junitCaseHasIdentity(c) {
						sawUnconfirmed = true
					}
					break
				}
				// Priority 2: class + method ONLY when "::" sits outside "[...]" and explicit classname confirms it.
				if !hasClsMethod || c.Name != methodPart {
					continue
				}
				if caseFile != "" {
					if caseFile == q.NormFile {
						switch {
						case c.Classname == clsPart || c.Classname == dottedCls || c.Classname == baseDotted+"."+dottedCls:
							matched = true
						case c.Classname == "":
							sawUnconfirmed = true
						}
					} else if strings.Contains(caseFile, "/") || !strings.Contains(q.NormFile, "/") {
						continue
					} else if c.Classname == baseDotted+"."+dottedCls {
						matched = true
					} else if c.Classname == "" && c.SuitePackage == "" {
						sawUnconfirmed = true
					}
				} else if c.Classname == baseDotted+"."+dottedCls {
					matched = true
				} else if !junitCaseHasIdentity(c) {
					sawUnconfirmed = true
				}
			case q.IsGoFile:
				if c.Name != q.TestName {
					continue
				}
				if caseFile != "" && strings.Contains(caseFile, "/") {
					if caseFile == q.NormFile {
						matched = true
					} else {
						continue
					}
				} else {
					relDir := strings.Trim(path.Dir(q.NormFile), "/")
					if ok, hasStrong := explicitGoPkgMatch(c, goModPath, q.PkgImport, relDir); ok {
						matched = true
					} else if !hasStrong && strings.TrimSpace(c.SuitePackage) == "" {
						sawUnconfirmed = true
					}
				}
			case q.HasColon:
				if c.Name != q.TestName {
					continue
				}
				if isConfirmedGoPkgTarget(q, goModPath) {
					relDir := goPkgRelDir(q.PkgImport, goModPath)
					if ok, hasStrong := explicitGoPkgMatch(c, goModPath, q.PkgImport, relDir); ok {
						matched = true
					} else if !hasStrong && strings.TrimSpace(c.SuitePackage) == "" {
						sawUnconfirmed = true
					}
					break
				}
				for _, id := range junitCasePkgIDs(c, goModPath) {
					if id == q.PkgImport || id == q.RawQual {
						matched = true
						break
					}
				}
				if !matched && !junitCaseHasIdentity(c) {
					sawUnconfirmed = true
				}
			case q.IsGoDot:
				if !strings.HasSuffix(t, "."+c.Name) {
					continue
				}
				pkgPart := strings.TrimSuffix(t, "."+c.Name)
				if goModPath != "" && (pkgPart == goModPath || strings.HasPrefix(pkgPart, goModPath+"/")) {
					relDir := goPkgRelDir(pkgPart, goModPath)
					if ok, hasStrong := explicitGoPkgMatch(c, goModPath, pkgPart, relDir); ok {
						matched = true
					} else if !hasStrong && strings.TrimSpace(c.SuitePackage) == "" {
						sawUnconfirmed = true
					}
					break
				}
				for _, id := range junitCasePkgIDs(c, goModPath) {
					if id+"."+c.Name == t {
						matched = true
						break
					}
				}
			default:
				matched = c.Name == t ||
					(c.Classname != "" && (c.Classname+"."+c.Name == t || c.Classname+"::"+c.Name == t))
			}
			if matched {
				anyMatched = true
				best = worstTestStatus(best, c.Status)
			}
		}
		if !anyMatched && sawUnconfirmed {
			best = "unconfirmed"
		}
		out[t] = best
	}
	return out
}

func repoRecordedTestKey(modName, testName string) string {
	return modName + "\x00" + testName
}

func pkgOwnerModule(rawPkg, goModPath string, mods map[string]config.ModuleConfig) string {
	bestMod := ""
	bestLen := -1
	s := strings.TrimSpace(strings.ReplaceAll(rawPkg, "\\", "/"))
	if s == "" {
		return ""
	}
	for _, cand := range candidateRepoPaths(s, goModPath) {
		if m, mlen, matched := longestModuleMatch(cand, mods); matched {
			if mlen > bestLen || (mlen == bestLen && (bestMod == "" || m < bestMod)) {
				bestMod = m
				bestLen = mlen
			}
		}
	}
	return bestMod
}

func junitCaseOwnerModule(c junitCaseStatus, goModPath string, mods map[string]config.ModuleConfig) string {
	// Prefer unambiguous full/dir-qualified Go package or file identity over a short classname.
	if strong := strongGoPkgID(c, goModPath); strong != "" {
		if owner := pkgOwnerModule(strong, goModPath, mods); owner != "" {
			return owner
		}
	}
	for _, raw := range []string{effectiveJUnitCaseFile(c), c.Classname, c.SuitePackage, c.SuiteName} {
		if owner := pkgOwnerModule(raw, goModPath, mods); owner != "" {
			return owner
		}
	}
	return ""
}

func extractRepoRecordedTestsFromGoJSON(
	reqByMod map[string][]string,
	summary goTestJSONSummary,
	parseErr error,
	goModPath string,
	mods map[string]config.ModuleConfig,
) map[string]string {
	out := make(map[string]string)
	sawBareName := func(name string) bool {
		return summary.FailedByName[name] || summary.SkippedByName[name] || summary.PassedByName[name]
	}
	for modName, tests := range reqByMod {
		for _, t := range tests {
			if parseErr != nil {
				out[repoRecordedTestKey(modName, t)] = "missing"
				continue
			}
			q := matchGoPkgQualifier(t, goModPath)
			// Check explicit file ownership BEFORE literal/name matching so module A never claims module B's file.
			if (q.IsFile || q.IsGoFile) && fileOwnedByOtherModule(modName, q.NormFile, mods) {
				out[repoRecordedTestKey(modName, t)] = "missing"
				continue
			}
			ownedByOther := func(pkg string) bool {
				owner := pkgOwnerModule(pkg, goModPath, mods)
				return owner != "" && owner != modName
			}
			litFound := false
			best := "missing"
			for k := range summary.FailedByPkgTest {
				if k.Test == t && !ownedByOther(k.Pkg) {
					litFound = true
					best = worstTestStatus(best, "failed")
				}
			}
			for k := range summary.SkippedByPkgTest {
				if k.Test == t && !ownedByOther(k.Pkg) {
					litFound = true
					best = worstTestStatus(best, "skipped")
				}
			}
			for k := range summary.PassedByPkgTest {
				if k.Test == t && !summary.BadByPkgTest[k] && !ownedByOther(k.Pkg) {
					litFound = true
					best = worstTestStatus(best, "passed")
				}
			}
			if litFound {
				out[repoRecordedTestKey(modName, t)] = best
				continue
			}
			switch {
			case q.IsFile:
				if sawBareName(q.TestName) {
					best = "unconfirmed"
				}
			case q.IsGoFile:
				if q.PkgImport == "" {
					if sawBareName(q.TestName) {
						best = "unconfirmed"
					}
					break
				}
				if !ownedByOther(q.PkgImport) {
					key := pkgTestKey{Pkg: q.PkgImport, Test: q.TestName}
					switch {
					case summary.FailedByPkgTest[key]:
						best = "failed"
					case summary.SkippedByPkgTest[key]:
						best = "skipped"
					case summary.PassedByPkgTest[key] && !summary.BadByPkgTest[key]:
						best = "passed"
					}
				}
			case q.HasColon:
				if !ownedByOther(q.PkgImport) {
					key := pkgTestKey{Pkg: q.PkgImport, Test: q.TestName}
					switch {
					case summary.FailedByPkgTest[key]:
						best = "failed"
					case summary.SkippedByPkgTest[key]:
						best = "skipped"
					case summary.PassedByPkgTest[key] && !summary.BadByPkgTest[key]:
						best = "passed"
					}
				}
			case q.IsGoDot:
				for k := range summary.FailedByPkgTest {
					if k.Pkg+"."+k.Test == t && !ownedByOther(k.Pkg) {
						best = worstTestStatus(best, "failed")
					}
				}
				for k := range summary.SkippedByPkgTest {
					if k.Pkg+"."+k.Test == t && !ownedByOther(k.Pkg) {
						best = worstTestStatus(best, "skipped")
					}
				}
				for k := range summary.PassedByPkgTest {
					if k.Pkg+"."+k.Test == t && !summary.BadByPkgTest[k] && !ownedByOther(k.Pkg) {
						best = worstTestStatus(best, "passed")
					}
				}
			}
			out[repoRecordedTestKey(modName, t)] = best
		}
	}
	return out
}

func extractRepoRecordedTestsFromParsedJUnit(
	reqByMod map[string][]string,
	parsed junitParseResult,
	goModPath string,
	mods map[string]config.ModuleConfig,
	repoRoot ...string,
) map[string]string {
	out := make(map[string]string)
	for modName, tests := range reqByMod {
		if len(tests) == 0 {
			continue
		}
		var eligible []junitCaseStatus
		for _, c := range parsed.Cases {
			owner := junitCaseOwnerModule(c, goModPath, mods)
			if owner == "" || owner == modName {
				eligible = append(eligible, c)
			}
		}
		modRes := extractRecordedTestsFromParsedJUnit(tests, junitParseResult{Cases: eligible}, goModPath, modName, mods, repoRoot...)
		for _, t := range tests {
			out[repoRecordedTestKey(modName, t)] = modRes[t]
		}
	}
	return out
}
