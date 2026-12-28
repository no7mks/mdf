package verify

import (
	"crypto/sha256"
	"encoding/hex"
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
	Status string `json:"status"` // "not_recorded" | "missing" | "skipped" | "failed"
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
	UpdatedAt string       `json:"updated_at"`
}

// ManualConfirmation records an explicit candidate-bound confirmation for verification.release.manual.
type ManualConfirmation struct {
	CommitOID    string   `json:"commit_oid"`
	ManualDigest string   `json:"manual_digest"`
	Items        []string `json:"items"`
	ConfirmedAt  string   `json:"confirmed_at"`
}

// ModuleCacheEntry persists the latest full verification state for one module.
type ModuleCacheEntry struct {
	Status          string                   `json:"status"`
	Selection       string                   `json:"selection,omitempty"`
	InputDigest     string                   `json:"input_digest,omitempty"`
	HasCoverage     bool                     `json:"has_coverage,omitempty"`
	CoveragePct     float64                  `json:"coverage_pct,omitempty"`
	CoverageFormat  string                   `json:"coverage_format,omitempty"`
	CoverageMetrics map[string]float64       `json:"coverage_metrics,omitempty"`
	CoverageCounts  map[string]CoverageCount `json:"coverage_counts,omitempty"`
	UpdatedAt       string                   `json:"updated_at,omitempty"`
	FailedStep      string                   `json:"failed_step,omitempty"`
	FailedTests     []FailedTest             `json:"failed_tests,omitempty"`
	SuiteError      bool                     `json:"suite_error,omitempty"`
	LastRerun       *RerunRecord             `json:"last_rerun,omitempty"`
	RecordedTests   map[string]string        `json:"recorded_tests,omitempty"`
}

// VerifyCache is the JSON payload stored under the "verify" section of <slug>.json.
type VerifyCache struct {
	Version        int                         `json:"version"`
	Repo           *ModuleCacheEntry           `json:"repo,omitempty"`
	Modules        map[string]ModuleCacheEntry `json:"modules"`
	ReleaseRepo    *ModuleCacheEntry           `json:"release_repo,omitempty"`
	ReleaseModules map[string]ModuleCacheEntry `json:"release_modules,omitempty"`
	ReleaseManual  *ManualConfirmation         `json:"release_manual,omitempty"`
}

func newVerifyCache() VerifyCache {
	return VerifyCache{
		Version:        1,
		Modules:        make(map[string]ModuleCacheEntry),
		ReleaseModules: make(map[string]ModuleCacheEntry),
	}
}

// ComputeManualDigest deterministically binds commitOID and sorted manual item paths
// plus their blob OIDs in candTree so any new commit or playbook edit invalidates old confirmation.
func ComputeManualDigest(commitOID string, manualItems []string, candTree gitprobe.TreeView) string {
	items := sortedUniqueStrings(manualItems)
	h := sha256.New()
	hashStr(h, "mdf.release_manual.v1")
	hashStr(h, commitOID)
	hashInt(h, len(items))
	for _, p := range items {
		hashStr(h, p)
		if e, ok := candTree.Get(p); ok {
			hashStr(h, "PRESENT")
			hashStr(h, e.Mode)
			hashStr(h, e.OID)
		} else {
			hashStr(h, "MISSING")
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// CheckReleaseManual reports whether manualItems are explicitly confirmed for exact commitOID
// and candTree under slug (empty manualItems always returns confirmed=true).
func CheckReleaseManual(commonDir, slug, commitOID string, manualItems []string, candTree gitprobe.TreeView) (confirmed bool, digest string, err error) {
	if len(manualItems) == 0 {
		return true, "", nil
	}
	return CheckReleaseManualInSlugs(commonDir, []string{slug}, commitOID, manualItems, candTree)
}

// CheckReleaseManualInSlugs checks exact candidate-bound manual confirmation across ordered slugs
// (used by maintenance-line publish when checking both support-<M.m> and a merged exact-HEAD patch slug).
func CheckReleaseManualInSlugs(commonDir string, slugs []string, commitOID string, manualItems []string, candTree gitprobe.TreeView) (confirmed bool, digest string, err error) {
	if len(manualItems) == 0 {
		return true, "", nil
	}
	wantDigest := ComputeManualDigest(commitOID, manualItems, candTree)
	seen := make(map[string]struct{}, len(slugs))
	for _, slug := range slugs {
		if slug == "" {
			continue
		}
		if _, dup := seen[slug]; dup {
			continue
		}
		seen[slug] = struct{}{}
		cache, _, _, rErr := readVerifyCache(commonDir, slug)
		if rErr != nil {
			return false, wantDigest, rErr
		}
		if cache.ReleaseManual != nil &&
			cache.ReleaseManual.CommitOID == commitOID &&
			cache.ReleaseManual.ManualDigest == wantDigest {
			return true, wantDigest, nil
		}
	}
	return false, wantDigest, nil
}

// selectCacheEntry picks the authoritative cache entry for a daily or release lookup.
// Same-digest primary entries always win (preventing a known failure from falling back to the other tier);
// otherwise a full passed entry with the exact same InputDigest may be reused cross-tier.
func selectCacheEntry(cache VerifyCache, isRelease, isRepo bool, modName string, dig moduleDigest) (entry ModuleCacheEntry, exists bool) {
	var (
		primary     ModuleCacheEntry
		hasPrimary  bool
		secondary   ModuleCacheEntry
		hasSecond   bool
	)
	if isRepo {
		if isRelease {
			if cache.ReleaseRepo != nil {
				primary, hasPrimary = *cache.ReleaseRepo, true
			}
			if cache.Repo != nil {
				secondary, hasSecond = *cache.Repo, true
			}
		} else {
			if cache.Repo != nil {
				primary, hasPrimary = *cache.Repo, true
			}
			if cache.ReleaseRepo != nil {
				secondary, hasSecond = *cache.ReleaseRepo, true
			}
		}
	} else {
		if isRelease {
			primary, hasPrimary = cache.ReleaseModules[modName]
			secondary, hasSecond = cache.Modules[modName]
		} else {
			primary, hasPrimary = cache.Modules[modName]
			secondary, hasSecond = cache.ReleaseModules[modName]
		}
	}
	if hasPrimary && primary.InputDigest == dig.Digest {
		return primary, true
	}
	if hasSecond && secondary.Status == "passed" && secondary.Selection == "*" && secondary.InputDigest == dig.Digest {
		return secondary, true
	}
	if hasPrimary {
		return primary, true
	}
	return ModuleCacheEntry{}, false
}

// selectCacheEntryWithFallbacks checks the primary slug cache and all fallback slugs for the
// exact same InputDigest. Any known failure for dig.Digest across primary or fallback slugs
// immediately wins so a stale green entry can never mask a newer failure on the same commit.
func selectCacheEntryWithFallbacks(primaryCache VerifyCache, fallbackCaches []VerifyCache, isRelease, isRepo bool, modName string, dig moduleDigest) (ModuleCacheEntry, bool) {
	entry, exists := selectCacheEntry(primaryCache, isRelease, isRepo, modName, dig)
	if exists && entry.InputDigest == dig.Digest && entry.Status != "passed" {
		return entry, true
	}
	for _, fc := range fallbackCaches {
		fe, ok := selectCacheEntry(fc, isRelease, isRepo, modName, dig)
		if ok && fe.InputDigest == dig.Digest && fe.Status != "passed" {
			return fe, true
		}
	}
	if exists && entry.InputDigest == dig.Digest {
		return entry, true
	}
	for _, fc := range fallbackCaches {
		fe, ok := selectCacheEntry(fc, isRelease, isRepo, modName, dig)
		if ok && fe.Status == "passed" && fe.Selection == "*" && fe.InputDigest == dig.Digest {
			return fe, true
		}
	}
	return entry, exists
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
	if parsed.ReleaseModules == nil {
		parsed.ReleaseModules = make(map[string]ModuleCacheEntry)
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
			if err := json.Unmarshal(existing, &parsed); err == nil {
				c = parsed
			}
		}
		if c.Version == 0 {
			c.Version = 1
		}
		if c.Modules == nil {
			c.Modules = make(map[string]ModuleCacheEntry)
		}
		if c.ReleaseModules == nil {
			c.ReleaseModules = make(map[string]ModuleCacheEntry)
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
	hit, reason, _ := isCacheHitWithTargets(entry, exists, dig, effectiveMin, nil, noCache, forceExternalMiss, requiredTests...)
	return hit, reason
}

func isCacheHitWithTargets(entry ModuleCacheEntry, exists bool, dig moduleDigest, effectiveMin float64, effectiveTargets map[string]float64, noCache, forceExternalMiss bool, requiredTests ...string) (bool, string, []CoverageIssue) {
	if noCache {
		return false, "no_cache_flag", nil
	}
	if dig.SubmoduleDirty {
		return false, "dirty_submodule_input", nil
	}
	if !exists {
		return false, "missing", nil
	}
	if entry.Status != "passed" {
		return false, "status_failed", nil
	}
	if entry.Selection != "*" {
		return false, "selection_incomplete", nil
	}
	if entry.InputDigest != dig.Digest {
		return false, "digest_mismatch", nil
	}
	if len(effectiveTargets) > 0 {
		if !entry.HasCoverage {
			var issues []CoverageIssue
			for _, k := range sortedTargetMetrics(effectiveTargets) {
				issues = append(issues, CoverageIssue{
					Metric:  k,
					Target:  effectiveTargets[k],
					Status:  "missing_output",
					FixHint: coverageFixHint(k, entry.CoverageFormat, "missing_output"),
				})
			}
			return false, "coverage_threshold_unmet", issues
		}
		var issues []CoverageIssue
		hasMissing := false
		hasBelow := false
		for _, k := range sortedTargetMetrics(effectiveTargets) {
			target := effectiveTargets[k]
			actual, present, met := metricMeetsTarget(k, entry.CoverageCounts, entry.CoverageMetrics, target)
			if !present {
				hasMissing = true
				issues = append(issues, CoverageIssue{
					Metric:  k,
					Target:  target,
					Status:  "missing_metric",
					FixHint: coverageFixHint(k, entry.CoverageFormat, "missing_metric"),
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
					FixHint: coverageFixHint(k, entry.CoverageFormat, "below_threshold"),
				})
			}
		}
		if hasMissing {
			return false, "coverage_metric_missing", issues
		}
		if hasBelow {
			return false, "coverage_threshold_unmet", issues
		}
	}
	if effectiveMin > 0 && (!entry.HasCoverage || entry.CoveragePct < effectiveMin) {
		return false, "coverage_threshold_unmet", []CoverageIssue{{
			Metric:  "coverage_min",
			Actual:  entry.CoveragePct,
			Target:  effectiveMin,
			Status:  "below_threshold",
			FixHint: coverageFixHint("coverage_min", entry.CoverageFormat, "below_threshold"),
		}}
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
			return false, "required_tests_not_recorded", nil
		}
		if hasUnmet {
			return false, "required_tests_unmet", nil
		}
	}
	if forceExternalMiss {
		return false, "external_state", nil
	}
	return true, "", nil
}
