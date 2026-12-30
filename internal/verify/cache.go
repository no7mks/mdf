package verify

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"time"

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
	Status      string       `json:"status"`
	Strategy    string       `json:"strategy,omitempty"`
	InputDigest string       `json:"input_digest,omitempty"`
	Targets     []FailedTest `json:"targets,omitempty"`
	LogPath     string       `json:"log_path,omitempty"`
	UpdatedAt   string       `json:"updated_at"`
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
	CovOnlyLow      bool                     `json:"cov_only_low,omitempty"`
	UpdatedAt       string                   `json:"updated_at,omitempty"`
	FailedStep      string                   `json:"failed_step,omitempty"`
	FailedTests     []FailedTest             `json:"failed_tests,omitempty"`
	SuiteError      bool                     `json:"suite_error,omitempty"`
	LogPath         string                   `json:"log_path,omitempty"`
	LastRerun       *RerunRecord             `json:"last_rerun,omitempty"`
	RecordedTests   map[string]string        `json:"recorded_tests,omitempty"`
}

// VerifyCache is the JSON payload stored under the "verify" section of <slug>.json.
// RerunFailures stores at most 1 unresolved failure record per historical target key
// (deleted module keys are not swept automatically).
type VerifyCache struct {
	Version        int                         `json:"version"`
	Repo           *ModuleCacheEntry           `json:"repo,omitempty"`
	Modules        map[string]ModuleCacheEntry `json:"modules"`
	ReleaseRepo    *ModuleCacheEntry           `json:"release_repo,omitempty"`
	ReleaseModules map[string]ModuleCacheEntry `json:"release_modules,omitempty"`
	ReleaseManual  *ManualConfirmation         `json:"release_manual,omitempty"`
	RerunFailures  map[string]RerunRecord      `json:"rerun_failures,omitempty"`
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

func isManualConfirmed(cache VerifyCache, commitOID, wantDigest string) bool {
	return cache.ReleaseManual != nil &&
		cache.ReleaseManual.CommitOID == commitOID &&
		cache.ReleaseManual.ManualDigest == wantDigest
}

func checkReleaseManualInCaches(primary VerifyCache, fallbacks []VerifyCache, commitOID string, manualItems []string, candTree gitprobe.TreeView) (confirmed bool, digest string) {
	if len(manualItems) == 0 {
		return true, ""
	}
	wantDigest := ComputeManualDigest(commitOID, manualItems, candTree)
	if isManualConfirmed(primary, commitOID, wantDigest) {
		return true, wantDigest
	}
	for _, fc := range fallbacks {
		if isManualConfirmed(fc, commitOID, wantDigest) {
			return true, wantDigest
		}
	}
	return false, wantDigest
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
		if isManualConfirmed(cache, commitOID, wantDigest) {
			return true, wantDigest, nil
		}
	}
	return false, wantDigest, nil
}

func parseEntryTime(ts string) (time.Time, bool) {
	if ts == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, ts); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// isEntryNewer reports whether cand was recorded strictly later than cur.
func isEntryNewer(cand, cur ModuleCacheEntry) bool {
	ct, cOK := parseEntryTime(cand.UpdatedAt)
	ut, uOK := parseEntryTime(cur.UpdatedAt)
	if cOK && uOK {
		return ct.After(ut)
	}
	if cOK != uOK {
		return cOK
	}
	return false
}

// projectCrossTierEntry adapts a same-digest entry recorded by the opposite suite:
// a valid measurement that only missed the opposite suite's threshold (CovOnlyLow)
// is projected as "passed" so isCacheHitWithTargets re-evaluates it against the current
// suite's own thresholds, while any command/report/missing-metric failure remains failed.
func projectCrossTierEntry(e ModuleCacheEntry, fromOtherTier bool) ModuleCacheEntry {
	if fromOtherTier && e.Status == "failed" && e.CovOnlyLow && e.HasCoverage {
		e.Status = "passed"
		e.FailedStep = ""
		e.FailedTests = nil
		e.SuiteError = false
		e.CovOnlyLow = false
	}
	return e
}

// applyRerunFailureVeto lets the latest explicit --rerun-failed failure for dig.Digest
// veto an older passing entry in any slot or fallback slug, independent of whether either
// daily/release slot happens to be empty, without masking historical slots' LogPath/FailedStep.
func applyRerunFailureVeto(cache VerifyCache, key string, dig moduleDigest, entry ModuleCacheEntry, hasEntry bool) (ModuleCacheEntry, bool) {
	if dig.Digest == "" || len(cache.RerunFailures) == 0 {
		return entry, hasEntry
	}
	rf, ok := cache.RerunFailures[key]
	if !ok || rf.InputDigest != dig.Digest {
		return entry, hasEntry
	}
	failEntry := ModuleCacheEntry{
		Status:      "failed",
		InputDigest: rf.InputDigest,
		UpdatedAt:   rf.UpdatedAt,
		FailedStep:  "test",
		FailedTests: rf.Targets,
		SuiteError:  len(rf.Targets) == 0,
		LastRerun:   &rf,
	}
	if !hasEntry || entry.InputDigest != dig.Digest || isEntryNewer(failEntry, entry) {
		return failEntry, true
	}
	return entry, true
}

// selectCacheEntry picks the latest authoritative cache entry for dig.Digest across the
// primary and opposite tier slots. When both slots carry dig.Digest, the newer UpdatedAt wins
// (ties prefer primary). Different-digest entries never leak cross-tier.
func selectCacheEntry(cache VerifyCache, isRelease, isRepo bool, modName string, dig moduleDigest) (entry ModuleCacheEntry, exists bool) {
	var (
		primary    ModuleCacheEntry
		hasPrimary bool
		secondary  ModuleCacheEntry
		hasSecond  bool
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

	pMatch := hasPrimary && primary.InputDigest == dig.Digest
	sMatch := hasSecond && secondary.InputDigest == dig.Digest && (secondary.Status == "passed" || secondary.Status == "failed" || secondary.Selection == "*")
	var (
		best    ModuleCacheEntry
		hasBest bool
	)
	switch {
	case pMatch && sMatch:
		if isEntryNewer(secondary, primary) {
			best, hasBest = projectCrossTierEntry(secondary, true), true
		} else {
			best, hasBest = primary, true
		}
	case pMatch:
		best, hasBest = primary, true
	case sMatch:
		best, hasBest = projectCrossTierEntry(secondary, true), true
	case hasPrimary:
		best, hasBest = primary, true
	}
	key := modName
	if isRepo {
		key = repoCacheKey
	}
	return applyRerunFailureVeto(cache, key, dig, best, hasBest)
}

// selectCacheEntryWithFallbacks compares the latest matching dig.Digest measurement across
// primaryCache and all fallbackCaches so neither stale green nor stale red overrides a newer run
// on the exact same commit M / equivalent inputs (ties prefer primaryCache).
func selectCacheEntryWithFallbacks(primaryCache VerifyCache, fallbackCaches []VerifyCache, isRelease, isRepo bool, modName string, dig moduleDigest) (ModuleCacheEntry, bool) {
	best, hasBest := selectCacheEntry(primaryCache, isRelease, isRepo, modName, dig)
	bestMatch := hasBest && best.InputDigest == dig.Digest
	for _, fc := range fallbackCaches {
		fe, ok := selectCacheEntry(fc, isRelease, isRepo, modName, dig)
		if !ok || fe.InputDigest != dig.Digest {
			continue
		}
		if !bestMatch || isEntryNewer(fe, best) {
			best, hasBest, bestMatch = fe, true, true
		}
	}
	return best, hasBest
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
