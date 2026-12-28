package verify

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/store"
)

const (
	verifySectionName = "verify"
	repoCacheKey      = "*"
)

// RequiredTestIssue describes one required test that is not currently verified as passed.
type RequiredTestIssue struct {
	Module string `json:"module"`
	Test   string `json:"test"`
	Status string `json:"status"` // "not_recorded" | "missing" | "unconfirmed" | "skipped" | "failed"
}

// FailedTest identifies a single failing test target (with optional Go package import path).
type FailedTest struct {
	Pkg  string `json:"pkg,omitempty"`
	Name string `json:"name"`
}

// RerunRecord stores diagnostic metadata from the most recent --rerun-failed execution.
type RerunRecord struct {
	Status    string       `json:"status"`
	Strategy  string       `json:"strategy,omitempty"`
	Targets   []FailedTest `json:"targets,omitempty"`
	LogPath   string       `json:"log_path,omitempty"`
	UpdatedAt string       `json:"updated_at"`
}

// ModuleCacheEntry persists the latest full verification state for one module.
type ModuleCacheEntry struct {
	Status         string            `json:"status"`
	Selection      string            `json:"selection,omitempty"`
	InputDigest    string            `json:"input_digest,omitempty"`
	HasCoverage    bool              `json:"has_coverage,omitempty"`
	CoveragePct    float64           `json:"coverage_pct,omitempty"`
	CoverageFormat string            `json:"coverage_format,omitempty"`
	UpdatedAt      string            `json:"updated_at,omitempty"`
	FailedStep     string            `json:"failed_step,omitempty"`
	FailedTests    []FailedTest      `json:"failed_tests,omitempty"`
	SuiteError     bool              `json:"suite_error,omitempty"`
	LogPath        string            `json:"log_path,omitempty"`
	LastRerun      *RerunRecord      `json:"last_rerun,omitempty"`
	RecordedTests  map[string]string `json:"recorded_tests,omitempty"`
}

// VerifyCache is the JSON payload stored under the "verify" section of <slug>.json.
type VerifyCache struct {
	Version int                         `json:"version"`
	Repo    *ModuleCacheEntry           `json:"repo,omitempty"`
	Modules map[string]ModuleCacheEntry `json:"modules"`
}

func newVerifyCache() VerifyCache {
	return VerifyCache{
		Version: 1,
		Modules: make(map[string]ModuleCacheEntry),
	}
}

// deriveVerifySlug maps named branches to delivery slugs, detached HEAD to detached-<oid[:12]>,
// and unborn/empty branches to "" (memory-only mode).
func deriveVerifySlug(probe gitprobe.ProbeResult) string {
	if probe.Unborn {
		return ""
	}
	if !probe.Detached && probe.Branch != "" {
		return sanitizeSlug(probe.Branch)
	}
	if len(probe.HeadOID) >= 12 {
		slug := "detached-" + probe.HeadOID[:12]
		if err := store.ValidateSlug(slug); err == nil {
			return slug
		}
	}
	return ""
}

func sanitizeSlug(branch string) string {
	var b strings.Builder
	for i := 0; i < len(branch); i++ {
		c := branch[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	slug := strings.Trim(b.String(), ".-")
	if err := store.ValidateSlug(slug); err != nil {
		return ""
	}
	return slug
}

func readVerifyCache(commonDir, slug string) (cache VerifyCache, exists bool, corrupted bool, err error) {
	if commonDir == "" || slug == "" {
		return newVerifyCache(), false, false, nil
	}
	st, err := store.Open(commonDir, slug)
	if err != nil {
		return newVerifyCache(), false, false, err
	}
	raw, secExists, fileCorrupted, err := st.ReadSection(verifySectionName)
	if err != nil {
		return newVerifyCache(), false, false, err
	}
	if fileCorrupted {
		return newVerifyCache(), false, true, nil
	}
	if !secExists {
		return newVerifyCache(), false, false, nil
	}
	var parsed VerifyCache
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return newVerifyCache(), true, true, nil
	}
	if parsed.Modules == nil {
		parsed.Modules = make(map[string]ModuleCacheEntry)
	}
	if parsed.Version == 0 {
		parsed.Version = 1
	}
	return parsed, true, false, nil
}

func updateVerifyCache(commonDir, slug string, mutate func(c *VerifyCache)) error {
	if commonDir == "" || slug == "" || mutate == nil {
		return nil
	}
	st, err := store.Open(commonDir, slug)
	if err != nil {
		return err
	}
	_, err = st.UpdateSection(verifySectionName, func(existing json.RawMessage, existed bool) (json.RawMessage, error) {
		c := newVerifyCache()
		if existed && len(existing) > 0 {
			var parsed VerifyCache
			if err := json.Unmarshal(existing, &parsed); err == nil && parsed.Modules != nil {
				c = parsed
			}
		}
		if c.Version == 0 {
			c.Version = 1
		}
		if c.Modules == nil {
			c.Modules = make(map[string]ModuleCacheEntry)
		}
		mutate(&c)
		return json.Marshal(c)
	})
	return err
}

func hasRequiredTests(req map[string][]string) bool {
	for _, tests := range req {
		if len(tests) > 0 {
			return true
		}
	}
	return false
}

func requiredTestsIssues(modName string, required []string, entry ModuleCacheEntry, exists bool, dig moduleDigest, repoKeyed ...bool) []RequiredTestIssue {
	if len(required) == 0 {
		return nil
	}
	useRepoKey := len(repoKeyed) > 0 && repoKeyed[0]
	sorted := append([]string(nil), required...)
	sort.Strings(sorted)
	sameSuiteEntry := exists && (entry.Status == "passed" || entry.Status == "failed") && entry.Selection == "*" && entry.InputDigest == dig.Digest && !dig.SubmoduleDirty
	var issues []RequiredTestIssue
	for _, tName := range sorted {
		if !sameSuiteEntry {
			issues = append(issues, RequiredTestIssue{Module: modName, Test: tName, Status: "not_recorded"})
			continue
		}
		lookupKey := tName
		if useRepoKey {
			lookupKey = repoRecordedTestKey(modName, tName)
		}
		st, ok := entry.RecordedTests[lookupKey]
		if !ok || st == "" {
			issues = append(issues, RequiredTestIssue{Module: modName, Test: tName, Status: "not_recorded"})
		} else if st != "passed" {
			issues = append(issues, RequiredTestIssue{Module: modName, Test: tName, Status: st})
		}
	}
	return issues
}

func isCacheHit(entry ModuleCacheEntry, exists bool, dig moduleDigest, effectiveMin float64, noCache, forceExternalMiss bool, requiredTests ...string) (bool, string) {
	if noCache {
		return false, "no_cache_flag"
	}
	if dig.SubmoduleDirty {
		return false, "dirty_submodule_input"
	}
	if !exists {
		return false, "missing"
	}
	if entry.Status != "passed" {
		return false, "status_failed"
	}
	if entry.Selection != "*" {
		return false, "selection_incomplete"
	}
	if entry.InputDigest != dig.Digest {
		return false, "digest_mismatch"
	}
	if effectiveMin > 0 && (!entry.HasCoverage || entry.CoveragePct < effectiveMin) {
		return false, "coverage_threshold_unmet"
	}
	if len(requiredTests) > 0 {
		hasNotRecorded := false
		hasUnmet := false
		for _, tName := range requiredTests {
			st, ok := entry.RecordedTests[tName]
			if !ok || st == "" {
				hasNotRecorded = true
			} else if st != "passed" {
				hasUnmet = true
			}
		}
		if hasNotRecorded {
			return false, "required_tests_not_recorded"
		}
		if hasUnmet {
			return false, "required_tests_unmet"
		}
	}
	if forceExternalMiss {
		return false, "external_state"
	}
	return true, ""
}
