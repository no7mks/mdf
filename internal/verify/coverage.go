package verify

import (
	"bytes"
	"encoding/xml"
	"io"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
)

type coverageResult struct {
	HasCoverage bool
	Pct         float64
	Format      string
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

func extractModuleCoverage(covFilePath string, stdout []byte) coverageResult {
	if covFilePath != "" {
		if data, err := os.ReadFile(covFilePath); err == nil && len(bytes.TrimSpace(data)) > 0 {
			if res := ParseCoverage(data); res.HasCoverage {
				return res
			}
			// Fresh isolated file was written with invalid/empty coverage; do not fall back to loose text.
			return coverageResult{}
		}
	}
	if len(bytes.TrimSpace(stdout)) > 0 {
		return ParseCoverage(stdout)
	}
	return coverageResult{}
}

// ParseCoverage parses strictly native structured coverage formats:
// LCOV tracefile, Go coverprofile, Cobertura XML, and Go cover stdout summaries.
func ParseCoverage(data []byte) coverageResult {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return coverageResult{}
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

func parseLCOV(data []byte) coverageResult {
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	var (
		sawSF      bool
		sawEOR     bool
		inRec      bool
		recLF      int
		recLH      int
		hasRecLF   bool
		hasRecLH   bool
		sumLF      int
		sumLH      int
		recordHits int
	)
	flush := func() bool {
		if !inRec {
			return true
		}
		if hasRecLF && hasRecLH {
			if recLF < 0 || recLH < 0 || recLH > recLF {
				return false
			}
			sumLF += recLF
			sumLH += recLH
			recordHits++
		}
		inRec = false
		recLF, recLH = 0, 0
		hasRecLF, hasRecLH = false, false
		return true
	}

	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "SF:"):
			if !flush() {
				return coverageResult{}
			}
			sawSF = true
			inRec = true
		case strings.HasPrefix(line, "LF:"):
			v, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "LF:")))
			if err != nil || v < 0 {
				return coverageResult{}
			}
			recLF = v
			hasRecLF = true
			inRec = true
		case strings.HasPrefix(line, "LH:"):
			v, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "LH:")))
			if err != nil || v < 0 {
				return coverageResult{}
			}
			recLH = v
			hasRecLH = true
			inRec = true
		case line == "end_of_record":
			sawEOR = true
			if !flush() {
				return coverageResult{}
			}
		}
	}
	if !flush() {
		return coverageResult{}
	}
	if (!sawSF && !sawEOR) || recordHits == 0 || sumLF <= 0 || sumLH > sumLF {
		return coverageResult{}
	}
	return coverageResult{
		HasCoverage: true,
		Pct:         100.0 * float64(sumLH) / float64(sumLF),
		Format:      "lcov",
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
	return coverageResult{
		HasCoverage: true,
		Pct:         100.0 * float64(coveredStmt) / float64(totalStmt),
		Format:      "go_coverprofile",
	}
}

func parseCoberturaXML(data []byte) coverageResult {
	if !bytes.HasPrefix(data, []byte("<")) {
		return coverageResult{}
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err != nil {
			if err == io.EOF {
				return coverageResult{}
			}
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
			hasValid, hasCovered, hasRate bool
			validStr, coveredStr, rateStr string
		)
		for _, a := range start.Attr {
			switch a.Name.Local {
			case "lines-valid":
				hasValid = true
				validStr = strings.TrimSpace(a.Value)
			case "lines-covered":
				hasCovered = true
				coveredStr = strings.TrimSpace(a.Value)
			case "line-rate":
				hasRate = true
				rateStr = strings.TrimSpace(a.Value)
			}
		}
		if hasValid {
			lv, err := strconv.Atoi(validStr)
			if err != nil || lv <= 0 {
				return coverageResult{}
			}
			if hasCovered {
				lc, err := strconv.Atoi(coveredStr)
				if err != nil || lc < 0 || lc > lv {
					return coverageResult{}
				}
				return coverageResult{
					HasCoverage: true,
					Pct:         100.0 * float64(lc) / float64(lv),
					Format:      "cobertura_xml",
				}
			}
		}
		if hasRate {
			rate, err := strconv.ParseFloat(rateStr, 64)
			if err != nil || math.IsNaN(rate) || math.IsInf(rate, 0) || rate < 0 || rate > 1 {
				return coverageResult{}
			}
			return coverageResult{
				HasCoverage: true,
				Pct:         rate * 100.0,
				Format:      "cobertura_xml",
			}
		}
		return coverageResult{}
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
			if err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= 100 {
				return coverageResult{
					HasCoverage: true,
					Pct:         v,
					Format:      "go_cover_output",
				}
			}
		}
		if reGoTestOKLine.MatchString(line) || reGoTestNoTests.MatchString(line) {
			pkgSummaryCnt++
		}
		if m := reGoTestPkgCov.FindStringSubmatch(line); len(m) == 2 {
			v, err := strconv.ParseFloat(m[1], 64)
			if err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= 100 {
				pkgCovMatches = append(pkgCovMatches, v)
			}
		}
	}
	// Accept go test -cover only when there is a single tested package and no multi-package ambiguity.
	if len(pkgCovMatches) == 1 && pkgSummaryCnt <= 1 {
		return coverageResult{
			HasCoverage: true,
			Pct:         pkgCovMatches[0],
			Format:      "go_cover_output",
		}
	}
	return coverageResult{}
}
