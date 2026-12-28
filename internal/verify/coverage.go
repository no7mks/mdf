package verify

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"math/big"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// CoverageCount stores exact integer covered/total counts for a coverage metric.
type CoverageCount struct {
	Covered int64 `json:"covered"`
	Total   int64 `json:"total"`
}

// CoverageIssue reports one missing or unmet coverage requirement and its fix hint.
type CoverageIssue struct {
	Metric  string  `json:"metric"`
	Actual  float64 `json:"actual,omitempty"`
	Target  float64 `json:"target"`
	Status  string  `json:"status"` // "missing_cmd" | "missing_output" | "missing_metric" | "below_threshold"
	FixHint string  `json:"fix_hint,omitempty"`
}

type coverageResult struct {
	HasCoverage bool
	Pct         float64
	Format      string
	Metrics     map[string]float64
	Counts      map[string]CoverageCount
}

func cmdReferencesCoverageOut(cmd string) bool {
	return strings.Contains(cmd, "MDF_COVERAGE_OUT")
}

func mergeCoverageTargets(a, b map[string]float64) map[string]float64 {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	out := make(map[string]float64, len(a)+len(b))
	for k, v := range a {
		if v > 0 {
			out[k] = v
		}
	}
	for k, v := range b {
		if v > out[k] {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func metricMeetsTarget(metric string, counts map[string]CoverageCount, metrics map[string]float64, target float64) (actual float64, present bool, met bool) {
	if c, ok := counts[metric]; ok && c.Total > 0 {
		actual = 100.0 * float64(c.Covered) / float64(c.Total)
		num := new(big.Rat).SetFrac(big.NewInt(c.Covered*100), big.NewInt(c.Total))
		wantStr := strconv.FormatFloat(target, 'f', -1, 64)
		want, ok := new(big.Rat).SetString(wantStr)
		if !ok {
			want = new(big.Rat).SetFloat64(target)
		}
		return actual, true, num.Cmp(want) >= 0
	}
	if v, ok := metrics[metric]; ok {
		return v, true, v >= target
	}
	return 0, false, false
}

func sortedTargetMetrics(targets map[string]float64) []string {
	keys := make([]string, 0, len(targets))
	for k, v := range targets {
		if v > 0 {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

func coverageFixHint(metric, format, status string) string {
	switch status {
	case "missing_cmd":
		return "configure coverage_cmd in .mdf/config.yaml, or have test_cmd write LCOV/Cobertura/coverage.json to $MDF_COVERAGE_OUT (or enforce via required CI with publish --require-checks)"
	case "missing_output":
		return "ensure coverage_cmd (or test_cmd referencing $MDF_COVERAGE_OUT) writes a valid coverage.json, LCOV, Cobertura XML, or Go coverprofile to $MDF_COVERAGE_OUT"
	case "missing_metric":
		if (metric == "lines" || metric == "branches" || metric == "functions") && (format == "go_coverprofile" || format == "go_cover_output") {
			return fmt.Sprintf("Go statements coverage cannot substitute for %s; emit %s via LCOV, Cobertura XML, or coverage.json to $MDF_COVERAGE_OUT (or enforce via required CI)", metric, metric)
		}
		return fmt.Sprintf("coverage output format %q lacks metric %q; emit %q via LCOV, Cobertura XML, or coverage.json to $MDF_COVERAGE_OUT", format, metric, metric)
	default:
		return fmt.Sprintf("increase %s coverage to meet the declared threshold (do not lower or remove the threshold)", metric)
	}
}

func effectiveCoverageMin(modMin, cliMin float64, hasCLI bool) float64 {
	eff := modMin
	if hasCLI && cliMin > eff {
		eff = cliMin
	}
	if eff < 0 {
		return 0
	}
	return eff
}

func extractModuleCoverage(covFilePath string, stdout []byte, fileOnly ...bool) coverageResult {
	strictFile := len(fileOnly) > 0 && fileOnly[0]
	if covFilePath != "" {
		if data, err := os.ReadFile(covFilePath); err == nil && len(bytes.TrimSpace(data)) > 0 {
			if res := ParseCoverage(data); res.HasCoverage {
				return res
			}
			// Fresh isolated file was written with invalid/empty coverage; do not fall back to loose text.
			return coverageResult{}
		}
	}
	if strictFile {
		return coverageResult{}
	}
	if len(bytes.TrimSpace(stdout)) > 0 {
		return ParseCoverage(stdout)
	}
	return coverageResult{}
}

// ParseCoverage parses strictly native structured coverage formats:
// native coverage.json, LCOV tracefile, Go coverprofile, Cobertura XML, and Go cover stdout summaries.
func ParseCoverage(data []byte) coverageResult {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return coverageResult{}
	}
	if res := parseCoverageJSON(trimmed); res.HasCoverage {
		return res
	}
	if res := parseGoCoverProfile(trimmed); res.HasCoverage {
		return res
	}
	if res := parseLCOV(trimmed); res.HasCoverage {
		return res
	}
	if res := parseCoberturaXML(trimmed); res.HasCoverage {
		return res
	}
	if res := parseGoCoverOutput(trimmed); res.HasCoverage {
		return res
	}
	return coverageResult{}
}

func parseCoverageJSON(data []byte) coverageResult {
	if !bytes.HasPrefix(data, []byte("{")) {
		return coverageResult{}
	}
	type jsonMetric struct {
		Covered *int64 `json:"covered"`
		Total   *int64 `json:"total"`
	}
	type jsonPayload struct {
		Metrics map[string]jsonMetric `json:"metrics"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var p jsonPayload
	if err := dec.Decode(&p); err != nil {
		return coverageResult{}
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return coverageResult{}
	}
	if len(p.Metrics) == 0 {
		return coverageResult{}
	}
	metrics := make(map[string]float64, len(p.Metrics))
	counts := make(map[string]CoverageCount, len(p.Metrics))
	keys := make([]string, 0, len(p.Metrics))
	for rawKey, m := range p.Metrics {
		key := strings.TrimSpace(rawKey)
		if key == "" || key != rawKey || m.Covered == nil || m.Total == nil {
			return coverageResult{}
		}
		if *m.Total <= 0 || *m.Covered < 0 || *m.Covered > *m.Total {
			return coverageResult{}
		}
		metrics[key] = 100.0 * float64(*m.Covered) / float64(*m.Total)
		counts[key] = CoverageCount{Covered: *m.Covered, Total: *m.Total}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var pct float64
	if v, ok := metrics["lines"]; ok {
		pct = v
	} else if v, ok := metrics["statements"]; ok {
		pct = v
	} else {
		pct = metrics[keys[0]]
	}
	return coverageResult{
		HasCoverage: true,
		Pct:         pct,
		Format:      "coverage_json",
		Metrics:     metrics,
		Counts:      counts,
	}
}

func parseLCOV(data []byte) coverageResult {
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	var (
		inRec       bool
		recLF       int64
		recLH       int64
		hasRecLF    bool
		hasRecLH    bool
		recBRF      int64
		recBRH      int64
		hasRecBRF   bool
		hasRecBRH   bool
		recFNF      int64
		recFNH      int64
		hasRecFNF   bool
		hasRecFNH   bool
		sumLF       int64
		sumLH       int64
		sumBRF      int64
		sumBRH      int64
		sumFNF      int64
		sumFNH      int64
		recordHits  int
	)
	parseCount := func(line, pref string) (int64, bool) {
		v, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, pref)), 10, 64)
		if err != nil || v < 0 {
			return 0, false
		}
		return v, true
	}

	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "SF:"):
			if inRec {
				return coverageResult{}
			}
			inRec = true
		case strings.HasPrefix(line, "LF:"):
			v, ok := parseCount(line, "LF:")
			if !ok || hasRecLF {
				return coverageResult{}
			}
			recLF, hasRecLF, inRec = v, true, true
		case strings.HasPrefix(line, "LH:"):
			v, ok := parseCount(line, "LH:")
			if !ok || hasRecLH {
				return coverageResult{}
			}
			recLH, hasRecLH, inRec = v, true, true
		case strings.HasPrefix(line, "BRF:"):
			v, ok := parseCount(line, "BRF:")
			if !ok || hasRecBRF {
				return coverageResult{}
			}
			recBRF, hasRecBRF, inRec = v, true, true
		case strings.HasPrefix(line, "BRH:"):
			v, ok := parseCount(line, "BRH:")
			if !ok || hasRecBRH {
				return coverageResult{}
			}
			recBRH, hasRecBRH, inRec = v, true, true
		case strings.HasPrefix(line, "FNF:"):
			v, ok := parseCount(line, "FNF:")
			if !ok || hasRecFNF {
				return coverageResult{}
			}
			recFNF, hasRecFNF, inRec = v, true, true
		case strings.HasPrefix(line, "FNH:"):
			v, ok := parseCount(line, "FNH:")
			if !ok || hasRecFNH {
				return coverageResult{}
			}
			recFNH, hasRecFNH, inRec = v, true, true
		case line == "end_of_record":
			if !inRec || hasRecLF != hasRecLH || hasRecBRF != hasRecBRH || hasRecFNF != hasRecFNH {
				return coverageResult{}
			}
			hitAny := false
			if hasRecLF {
				if recLH > recLF {
					return coverageResult{}
				}
				sumLF += recLF
				sumLH += recLH
				hitAny = true
			}
			if hasRecBRF {
				if recBRH > recBRF {
					return coverageResult{}
				}
				sumBRF += recBRF
				sumBRH += recBRH
				hitAny = true
			}
			if hasRecFNF {
				if recFNH > recFNF {
					return coverageResult{}
				}
				sumFNF += recFNF
				sumFNH += recFNH
				hitAny = true
			}
			if hitAny {
				recordHits++
			}
			inRec = false
			recLF, recLH, hasRecLF, hasRecLH = 0, 0, false, false
			recBRF, recBRH, hasRecBRF, hasRecBRH = 0, 0, false, false
			recFNF, recFNH, hasRecFNF, hasRecFNH = 0, 0, false, false
		}
	}
	if inRec || recordHits == 0 || (sumLF <= 0 && sumBRF <= 0 && sumFNF <= 0) {
		return coverageResult{}
	}
	metrics := make(map[string]float64)
	counts := make(map[string]CoverageCount)
	if sumLF > 0 {
		metrics["lines"] = 100.0 * float64(sumLH) / float64(sumLF)
		counts["lines"] = CoverageCount{Covered: sumLH, Total: sumLF}
	}
	if sumBRF > 0 {
		metrics["branches"] = 100.0 * float64(sumBRH) / float64(sumBRF)
		counts["branches"] = CoverageCount{Covered: sumBRH, Total: sumBRF}
	}
	if sumFNF > 0 {
		metrics["functions"] = 100.0 * float64(sumFNH) / float64(sumFNF)
		counts["functions"] = CoverageCount{Covered: sumFNH, Total: sumFNF}
	}
	var pct float64
	if v, ok := metrics["lines"]; ok {
		pct = v
	} else if v, ok := metrics["branches"]; ok {
		pct = v
	} else {
		pct = metrics["functions"]
	}
	return coverageResult{
		HasCoverage: true,
		Pct:         pct,
		Format:      "lcov",
		Metrics:     metrics,
		Counts:      counts,
	}
}

func parseGoCoverProfile(data []byte) coverageResult {
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	idx := 0
	for idx < len(lines) && strings.TrimSpace(lines[idx]) == "" {
		idx++
	}
	if idx >= len(lines) {
		return coverageResult{}
	}
	header := strings.TrimSpace(lines[idx])
	if header != "mode: set" && header != "mode: count" && header != "mode: atomic" {
		return coverageResult{}
	}
	idx++

	var totalStmt, coveredStmt int64
	for ; idx < len(lines); idx++ {
		line := strings.TrimSpace(lines[idx])
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return coverageResult{}
		}
		if !strings.Contains(fields[0], ":") || !strings.Contains(fields[0], ",") {
			return coverageResult{}
		}
		numStmt, err1 := strconv.ParseInt(fields[1], 10, 64)
		count, err2 := strconv.ParseInt(fields[2], 10, 64)
		if err1 != nil || err2 != nil || numStmt < 0 || count < 0 {
			return coverageResult{}
		}
		totalStmt += numStmt
		if count > 0 {
			coveredStmt += numStmt
		}
	}
	if totalStmt <= 0 {
		return coverageResult{}
	}
	pct := 100.0 * float64(coveredStmt) / float64(totalStmt)
	return coverageResult{
		HasCoverage: true,
		Pct:         pct,
		Format:      "go_coverprofile",
		// Strictly record statements ONLY — never substitute for lines/branches/functions.
		Metrics: map[string]float64{"statements": pct},
		Counts:  map[string]CoverageCount{"statements": {Covered: coveredStmt, Total: totalStmt}},
	}
}

func parseCoberturaXML(data []byte) coverageResult {
	if !bytes.HasPrefix(data, []byte("<")) {
		return coverageResult{}
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	var res coverageResult
	for {
		tok, err := dec.Token()
		if err != nil {
			return coverageResult{}
		}
		if cd, ok := tok.(xml.CharData); ok && len(bytes.TrimSpace(cd)) > 0 {
			return coverageResult{}
		}
		start, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if start.Name.Local != "coverage" {
			return coverageResult{}
		}
		var (
			hasLinesValid, hasLinesCovered, hasLineRate         bool
			linesValidStr, linesCoveredStr, lineRateStr         string
			hasBranchValid, hasBranchCovered, hasBranchRate     bool
			branchValidStr, branchCoveredStr, branchRateStr     string
		)
		for _, a := range start.Attr {
			switch a.Name.Local {
			case "lines-valid":
				hasLinesValid, linesValidStr = true, strings.TrimSpace(a.Value)
			case "lines-covered":
				hasLinesCovered, linesCoveredStr = true, strings.TrimSpace(a.Value)
			case "line-rate":
				hasLineRate, lineRateStr = true, strings.TrimSpace(a.Value)
			case "branches-valid":
				hasBranchValid, branchValidStr = true, strings.TrimSpace(a.Value)
			case "branches-covered":
				hasBranchCovered, branchCoveredStr = true, strings.TrimSpace(a.Value)
			case "branch-rate":
				hasBranchRate, branchRateStr = true, strings.TrimSpace(a.Value)
			}
		}
		metrics := make(map[string]float64)
		counts := make(map[string]CoverageCount)
		if hasLinesValid {
			lv, err := strconv.ParseInt(linesValidStr, 10, 64)
			if err != nil || lv <= 0 {
				return coverageResult{}
			}
			if hasLinesCovered {
				lc, err := strconv.ParseInt(linesCoveredStr, 10, 64)
				if err != nil || lc < 0 || lc > lv {
					return coverageResult{}
				}
				metrics["lines"] = 100.0 * float64(lc) / float64(lv)
				counts["lines"] = CoverageCount{Covered: lc, Total: lv}
			}
		}
		if _, hasLines := metrics["lines"]; !hasLines && hasLineRate {
			rate, err := strconv.ParseFloat(lineRateStr, 64)
			if err != nil || math.IsNaN(rate) || math.IsInf(rate, 0) || rate < 0 || rate > 1 {
				return coverageResult{}
			}
			metrics["lines"] = rate * 100.0
		}
		if hasBranchValid && hasBranchCovered {
			bv, err1 := strconv.ParseInt(branchValidStr, 10, 64)
			bc, err2 := strconv.ParseInt(branchCoveredStr, 10, 64)
			if err1 == nil && err2 == nil && bv > 0 && bc >= 0 && bc <= bv {
				metrics["branches"] = 100.0 * float64(bc) / float64(bv)
				counts["branches"] = CoverageCount{Covered: bc, Total: bv}
			}
		}
		if _, hasBranches := metrics["branches"]; !hasBranches && hasBranchRate {
			rate, err := strconv.ParseFloat(branchRateStr, 64)
			if err == nil && !math.IsNaN(rate) && !math.IsInf(rate, 0) && rate >= 0 && rate <= 1 {
				metrics["branches"] = rate * 100.0
			}
		}
		if len(metrics) == 0 {
			return coverageResult{}
		}
		var pct float64
		if v, ok := metrics["lines"]; ok {
			pct = v
		} else {
			pct = metrics["branches"]
		}
		if len(counts) == 0 {
			counts = nil
		}
		res = coverageResult{
			HasCoverage: true,
			Pct:         pct,
			Format:      "cobertura_xml",
			Metrics:     metrics,
			Counts:      counts,
		}
		if dec.Skip() != nil {
			return coverageResult{}
		}
		for {
			tok, err := dec.Token()
			if err == io.EOF {
				return res
			}
			if err != nil {
				return coverageResult{}
			}
			switch t := tok.(type) {
			case xml.CharData:
				if len(bytes.TrimSpace(t)) > 0 {
					return coverageResult{}
				}
			case xml.Comment:
			default:
				return coverageResult{}
			}
		}
	}
}

var (
	reGoCoverTotal  = regexp.MustCompile(`^total:\s+\(statements\)\s+([0-9]+(?:\.[0-9]+)?)%$`)
	reGoTestPkgCov  = regexp.MustCompile(`\bcoverage:\s+([0-9]+(?:\.[0-9]+)?)%\s+of statements\b`)
	reGoTestOKLine  = regexp.MustCompile(`^ok\s+\S+`)
	reGoTestNoTests = regexp.MustCompile(`^\?\s+\S+`)
)

func parseGoCoverOutput(data []byte) coverageResult {
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	var (
		totalMatches  []float64
		pkgCovMatches []float64
		pkgSummaryCnt int
	)
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if m := reGoCoverTotal.FindStringSubmatch(line); len(m) == 2 {
			v, err := strconv.ParseFloat(m[1], 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 100 {
				return coverageResult{}
			}
			totalMatches = append(totalMatches, v)
			if len(totalMatches) > 1 {
				return coverageResult{}
			}
			continue
		}
		if reGoTestOKLine.MatchString(line) || reGoTestNoTests.MatchString(line) {
			pkgSummaryCnt++
		}
		if m := reGoTestPkgCov.FindStringSubmatch(line); len(m) == 2 {
			v, err := strconv.ParseFloat(m[1], 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 100 {
				return coverageResult{}
			}
			pkgCovMatches = append(pkgCovMatches, v)
		}
	}
	if len(totalMatches) == 1 {
		return coverageResult{
			HasCoverage: true,
			Pct:         totalMatches[0],
			Format:      "go_cover_output",
			// Strictly record statements ONLY — never substitute for lines/branches/functions.
			Metrics: map[string]float64{"statements": totalMatches[0]},
		}
	}
	// Accept go test -cover only when there is a single tested package and no multi-package ambiguity.
	if len(pkgCovMatches) == 1 && pkgSummaryCnt <= 1 {
		return coverageResult{
			HasCoverage: true,
			Pct:         pkgCovMatches[0],
			Format:      "go_cover_output",
			Metrics:     map[string]float64{"statements": pkgCovMatches[0]},
		}
	}
	return coverageResult{}
}

func evaluateCoverageTargets(hasCovSource bool, cov coverageResult, effMin float64, effTargets map[string]float64) (failedStep, reason string, issues []CoverageIssue) {
	metricKeys := sortedTargetMetrics(effTargets)
	if effMin <= 0 && len(metricKeys) == 0 {
		return "", "", nil
	}
	if !hasCovSource {
		hint := coverageFixHint("", "", "missing_cmd")
		for _, k := range metricKeys {
			issues = append(issues, CoverageIssue{Metric: k, Target: effTargets[k], Status: "missing_cmd", FixHint: hint})
		}
		if len(issues) == 0 && effMin > 0 {
			issues = append(issues, CoverageIssue{Metric: "coverage_min", Target: effMin, Status: "missing_cmd", FixHint: hint})
		}
		return "coverage", "coverage_cmd_missing", issues
	}
	if !cov.HasCoverage {
		hint := coverageFixHint("", "", "missing_output")
		for _, k := range metricKeys {
			issues = append(issues, CoverageIssue{Metric: k, Target: effTargets[k], Status: "missing_output", FixHint: hint})
		}
		if len(issues) == 0 && effMin > 0 {
			issues = append(issues, CoverageIssue{Metric: "coverage_min", Target: effMin, Status: "missing_output", FixHint: hint})
		}
		return "coverage", "coverage_missing", issues
	}
	hasMissingMetric := false
	hasBelow := false
	for _, k := range metricKeys {
		target := effTargets[k]
		actual, present, met := metricMeetsTarget(k, cov.Counts, cov.Metrics, target)
		if !present {
			hasMissingMetric = true
			issues = append(issues, CoverageIssue{
				Metric:  k,
				Target:  target,
				Status:  "missing_metric",
				FixHint: coverageFixHint(k, cov.Format, "missing_metric"),
			})
			continue
		}
		if !met {
			hasBelow = true
			issues = append(issues, CoverageIssue{
				Metric:  k,
				Actual:  actual,
				Target:  target,
				Status:  "below_threshold",
				FixHint: coverageFixHint(k, cov.Format, "below_threshold"),
			})
		}
	}
	if hasMissingMetric {
		return "coverage", "coverage_metric_missing", issues
	}
	if hasBelow {
		return "coverage", "coverage_below_threshold", issues
	}
	if effMin > 0 && cov.Pct < effMin {
		issues = append(issues, CoverageIssue{
			Metric:  "coverage_min",
			Actual:  cov.Pct,
			Target:  effMin,
			Status:  "below_threshold",
			FixHint: coverageFixHint("coverage_min", cov.Format, "below_threshold"),
		})
		return "coverage", "coverage_below_threshold", issues
	}
	return "", "", nil
}
