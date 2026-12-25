package fact_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/fact"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/store"
	"github.com/no7mks/mdf/internal/testutil"
)

func probeFactOpts(t *testing.T, repoDir string) fact.Options {
	t.Helper()
	repo, err := gitprobe.DiscoverRepo(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	eff, err := config.LoadEffective(repo.Root, config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	pr, err := gitprobe.Probe(repo, gitprobe.Options{
		TargetRef:       eff.TargetRef,
		ManagedPrefixes: scope.ManagedPrefixes(eff.Repo),
		HistoryPaths:    []string{".mdf/config.yaml"},
	})
	if err != nil {
		t.Fatal(err)
	}
	proj := scope.Project(scope.ProjectInput{
		RepoRoot:         repo.Root,
		Config:           eff.Repo,
		BaseConfigBytes:  pr.HistoryBlobs["B:.mdf/config.yaml"],
		BaseConfigExists: len(pr.HistoryBlobs["B:.mdf/config.yaml"]) > 0,
		HeadConfigBytes:  pr.HistoryBlobs["H:.mdf/config.yaml"],
		HeadConfigExists: len(pr.HistoryBlobs["H:.mdf/config.yaml"]) > 0,
		Probe:            pr,
	})
	return fact.Options{
		Repo:            repo,
		EffectiveConfig: eff,
		Probe:           pr,
		Projection:      proj,
		Candidate:       fact.CandidateWorktree,
	}
}

// TestCheckGateP1bDocsNoneEquivalenceWithAudit verifies B1:
// 1) Unlinked docs:none source change -> CheckGate and Audit both return EmptyScope=true, Passed=true;
// 2) Surviving overview.md explicitly links a docs:none file -> both return not_audited, and after RecordClean both return Cached=true.
func TestCheckGateP1bDocsNoneEquivalenceWithAudit(t *testing.T) {
	repo := testutil.InitTempGitRepo(t)
	runGitPerf(t, repo, "branch", "-M", "v4")

	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite(".mdf/config.yaml", `trunk: v4
merge_mode: pr
source_roots:
  - internal
fact_roots:
  - docs/system
modules:
  core:
    path: internal/core
    docs:
      - docs/system/overview.md
  testutil:
    path: internal/testutil
    docs: none
`)
	mustWrite("internal/core/core.go", "package core\nfunc A() int { return 1 }\n")
	mustWrite("internal/testutil/unlinked.go", "package testutil\nfunc Helper() int { return 1 }\n")
	mustWrite("internal/testutil/linked.go", "package testutil\nfunc API() int { return 1 }\n")
	mustWrite("docs/system/overview.md", "# Overview\n\nLinked helper: [linked](../../internal/testutil/linked.go).\n")
	runGitPerf(t, repo, "add", ".")
	runGitPerf(t, repo, "commit", "-m", "base")

	// Branch 1: modify ONLY unlinked docs:none source -> both Audit and CheckGate must return EmptyScope=true.
	runGitPerf(t, repo, "checkout", "-b", "feat/docs-none-unlinked")
	mustWrite("internal/testutil/unlinked.go", "package testutil\nfunc Helper() int { return 2 }\n")

	opts1 := probeFactOpts(t, repo)
	gate1, hint1, err := fact.CheckGate(opts1)
	if err != nil {
		t.Fatalf("CheckGate(unlinked) err: %v", err)
	}
	audit1, aHint1, err := fact.Audit(opts1)
	if err != nil {
		t.Fatalf("Audit(unlinked) err: %v", err)
	}
	if !gate1.EmptyScope || !gate1.Passed || hint1 != nil {
		t.Fatalf("CheckGate(unlinked) = %+v hint=%+v, want EmptyScope=true Passed=true", gate1, hint1)
	}
	if !audit1.EmptyScope || audit1.Status != fact.StatusPassed || aHint1 != nil {
		t.Fatalf("Audit(unlinked) = %+v, want EmptyScope=true Passed", audit1)
	}
	// RecordClean on empty scope must not write passed_digest, and subsequent CheckGate remains EmptyScope=true.
	rec1, err := fact.RecordClean(opts1, "empty")
	if err != nil || !rec1.EmptyScope || rec1.Recorded {
		t.Fatalf("RecordClean(unlinked) = %+v err=%v", rec1, err)
	}
	gate1After, _, err := fact.CheckGate(opts1)
	if err != nil || !gate1After.EmptyScope || !gate1After.Passed {
		t.Fatalf("CheckGate(unlinked after RecordClean) = %+v err=%v", gate1After, err)
	}

	// Branch 2: modify docs:none source explicitly linked by overview.md -> both must require audit, then cache.
	runGitPerf(t, repo, "checkout", "v4")
	runGitPerf(t, repo, "checkout", "-b", "feat/docs-none-linked")
	mustWrite("internal/testutil/linked.go", "package testutil\nfunc API() int { return 2 }\n")

	opts2 := probeFactOpts(t, repo)
	gate2, hint2, err := fact.CheckGate(opts2)
	if err != nil {
		t.Fatalf("CheckGate(linked) err: %v", err)
	}
	audit2, aHint2, err := fact.Audit(opts2)
	if err != nil {
		t.Fatalf("Audit(linked) err: %v", err)
	}
	if gate2.Passed || gate2.EmptyScope || gate2.Reason != "not_audited" || hint2 == nil {
		t.Fatalf("CheckGate(linked) = %+v hint=%+v, want Passed=false not_audited", gate2, hint2)
	}
	if audit2.EmptyScope || audit2.Status != fact.StatusNeedsAudit || aHint2 == nil || gate2.FactDigest != audit2.FactDigest {
		t.Fatalf("Audit(linked) = %+v vs gate=%+v", audit2, gate2)
	}

	// RecordClean -> both transition to Passed=true, Cached=true.
	if _, err := fact.RecordClean(opts2, "verified linked docs:none"); err != nil {
		t.Fatalf("RecordClean(linked) err: %v", err)
	}
	gate2Cached, hint2Cached, err := fact.CheckGate(opts2)
	if err != nil {
		t.Fatalf("CheckGate(linked cached) err: %v", err)
	}
	audit2Cached, _, err := fact.Audit(opts2)
	if err != nil {
		t.Fatalf("Audit(linked cached) err: %v", err)
	}
	if !gate2Cached.Passed || !gate2Cached.Cached || hint2Cached != nil || gate2Cached.Note != "verified linked docs:none" {
		t.Fatalf("CheckGate(linked cached) = %+v hint=%+v", gate2Cached, hint2Cached)
	}
	if audit2Cached.Status != fact.StatusPassed || !audit2Cached.Cached {
		t.Fatalf("Audit(linked cached) = %+v", audit2Cached)
	}

	// Further edit -> fact_digest_mismatch.
	mustWrite("internal/testutil/linked.go", "package testutil\nfunc API() int { return 3 }\n")
	opts2Drift := probeFactOpts(t, repo)
	gate2Drift, hint2Drift, err := fact.CheckGate(opts2Drift)
	if err != nil {
		t.Fatalf("CheckGate(drift) err: %v", err)
	}
	if gate2Drift.Passed || gate2Drift.Reason != "fact_digest_mismatch" || hint2Drift == nil {
		t.Fatalf("CheckGate(drift) = %+v hint=%+v, want fact_digest_mismatch", gate2Drift, hint2Drift)
	}

	// Corrupted delivery state file emits warning matching Audit (N7).
	stPath, err := store.DeliveryPath(opts2Drift.Repo.CommonDir, fact.DeriveDeliverySlug("feat/docs-none-linked"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stPath, []byte("{corrupted json"), 0o644); err != nil {
		t.Fatal(err)
	}
	gateCorrupt, _, err := fact.CheckGate(opts2Drift)
	if err != nil {
		t.Fatalf("CheckGate(corrupt) err: %v", err)
	}
	if gateCorrupt.Passed || gateCorrupt.Reason != "not_audited" || len(gateCorrupt.Warnings) == 0 || !strings.Contains(gateCorrupt.Warnings[0], "corrupted") {
		t.Fatalf("CheckGate(corrupt) = %+v, want not_audited with corrupted warning", gateCorrupt)
	}

	// Non-docs:none normal module source edit short-circuits Stage 1 with zero doc reads (FactDigest == "").
	runGitPerf(t, repo, "checkout", "v4")
	runGitPerf(t, repo, "checkout", "-b", "feat/core-fast")
	mustWrite("internal/core/core.go", "package core\nfunc A() int { return 2 }\n")
	opts3 := probeFactOpts(t, repo)
	gate3, hint3, err := fact.CheckGate(opts3)
	if err != nil {
		t.Fatalf("CheckGate(core-fast) err: %v", err)
	}
	if gate3.Passed || gate3.EmptyScope || gate3.Reason != "not_audited" || gate3.FactDigest != "" || hint3 == nil {
		t.Fatalf("expected Stage 1 short-circuit with empty FactDigest, got %+v hint=%+v", gate3, hint3)
	}
}
