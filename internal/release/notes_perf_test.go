package release

import (
	"encoding/json"
	"os"
	"sort"
	"testing"
	"time"
)

// TestPerfRenderReleaseNotes verifies uninstrumented RenderReleaseNotes latency
// on the same full-template fixture as TestRenderReleaseNotesFullTemplateAndPerformance.
// Run without -race or coverage instrumentation:
//
//	CGO_ENABLED=0 MDF_PERF_10K=1 go test -count=1 -timeout=60s -v -run '^TestPerfRenderReleaseNotes$' ./internal/release
func TestPerfRenderReleaseNotes(t *testing.T) {
	if os.Getenv("MDF_PERF_10K") != "1" {
		t.Skip("set MDF_PERF_10K=1 (uninstrumented) to run release notes render timing check")
	}

	sec := sampleSection(t)
	entries, err := ParseChangelogEntries(sec)
	if err != nil {
		t.Fatalf("ParseChangelogEntries failed: %v", err)
	}
	rawJSON, err := json.Marshal(sampleMaterialMap())
	if err != nil {
		t.Fatal(err)
	}
	opts := RenderNotesOptions{
		Version:  "v1.2.0",
		Date:     "2026-12-26",
		Previous: "v1.1.0",
	}

	// One initial full render+audit call before the timed loop, matching
	// TestRenderReleaseNotesFullTemplateAndPerformance.
	if _, err := RenderReleaseNotes(rawJSON, entries, opts); err != nil {
		t.Fatalf("RenderReleaseNotes warmup failed: %v", err)
	}

	const iters = 20
	durs := make([]time.Duration, iters)
	start := time.Now()
	for i := 0; i < iters; i++ {
		t0 := time.Now()
		if _, err := RenderReleaseNotes(rawJSON, entries, opts); err != nil {
			t.Fatal(err)
		}
		durs[i] = time.Since(t0)
	}
	avg := time.Since(start) / iters

	sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
	p50 := durs[(iters*50)/100]
	p95 := durs[(iters*95+99)/100-1]
	over2ms := 0
	for _, d := range durs {
		if d >= 2*time.Millisecond {
			over2ms++
		}
	}
	t.Logf("RenderReleaseNotes full call (uninstrumented, n=%d): avg=%v min=%v p50=%v p95=%v max=%v ge_2ms=%d (regression avg <=10ms; #115 target <2ms observed)",
		iters, avg, durs[0], p50, p95, durs[iters-1], over2ms)
	if avg > 10*time.Millisecond {
		t.Fatalf("average render+audit time = %v, expected well under budget", avg)
	}
}
