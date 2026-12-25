package factindex_test

import (
	"os"
	"sort"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/factindex"
)

func TestPerfBuild10k360DocsInMemoryUnder10ms(t *testing.T) {
	if os.Getenv("MDF_PERF_10K") != "1" {
		t.Skip("set MDF_PERF_10K=1 (uninstrumented) to run 10k/360 in-memory index p95 benchmark")
	}

	cfg, tree, blobs := buildInMemoryScaleFixture(100, 100, 360)
	reader := memReader(blobs)

	// Warmup
	for i := 0; i < 5; i++ {
		idx, err := factindex.Build(cfg, tree, reader)
		if err != nil {
			t.Fatalf("warmup Build failed: %v", err)
		}
		if len(idx.SourceModule) != 10000 || len(idx.FactDocs) != 360 {
			t.Fatalf("unexpected scale: sources=%d factDocs=%d", len(idx.SourceModule), len(idx.FactDocs))
		}
	}

	const n = 50
	durs := make([]time.Duration, n)
	for i := 0; i < n; i++ {
		t0 := time.Now()
		idx, err := factindex.Build(cfg, tree, reader)
		durs[i] = time.Since(t0)
		if err != nil || len(idx.SourceModule) != 10000 || len(idx.FactDocs) != 360 || len(idx.DeadLinks) != 0 {
			t.Fatalf("Build run %d unexpected result: err=%v sources=%d docs=%d dead=%d",
				i, err, len(idx.SourceModule), len(idx.FactDocs), len(idx.DeadLinks))
		}
	}
	sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
	p50 := durs[(n*50)/100]
	p95 := durs[(n*95+99)/100-1]
	t.Logf("In-memory factindex.Build (10,000 sources, 360 docs) n=%d min=%.2fms p50=%.2fms p95=%.2fms max=%.2fms (budget <10ms)",
		n,
		float64(durs[0].Microseconds())/1000.0,
		float64(p50.Microseconds())/1000.0,
		float64(p95.Microseconds())/1000.0,
		float64(durs[n-1].Microseconds())/1000.0,
	)
	if p95 >= 10*time.Millisecond {
		t.Fatalf("in-memory factindex.Build p95 = %v, exceeds 10ms budget", p95)
	}
}

func BenchmarkBuild10k360Docs(b *testing.B) {
	cfg, tree, blobs := buildInMemoryScaleFixture(100, 100, 360)
	reader := memReader(blobs)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		idx, err := factindex.Build(cfg, tree, reader)
		if err != nil || len(idx.SourceModule) != 10000 || len(idx.FactDocs) != 360 {
			b.Fatalf("Build failed: err=%v sources=%d docs=%d", err, len(idx.SourceModule), len(idx.FactDocs))
		}
	}
}
