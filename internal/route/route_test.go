package route_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/pr"
	"github.com/no7mks/mdf/internal/route"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/testutil"
)

func runGitRoute(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func makeRouteInput(t *testing.T, repoDir string, mode route.EvalMode) route.Input {
	t.Helper()
	repo, err := gitprobe.DiscoverRepo(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	repoCfg, err := config.LoadRepoConfig(repo.Root)
	if err != nil {
		t.Fatal(err)
	}
	userCfg, err := config.LoadUserConfig()
	if err != nil {
		t.Fatal(err)
	}
	eff := config.EffectiveConfig{
		Repo:      repoCfg,
		User:      userCfg,
		TargetRef: repoCfg.Trunk,
	}
	pRes, err := gitprobe.Probe(repo, gitprobe.Options{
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
		BaseConfigBytes:  pRes.HistoryBlobs["B:.mdf/config.yaml"],
		BaseConfigExists: len(pRes.HistoryBlobs["B:.mdf/config.yaml"]) > 0,
		HeadConfigBytes:  pRes.HistoryBlobs["H:.mdf/config.yaml"],
		HeadConfigExists: len(pRes.HistoryBlobs["H:.mdf/config.yaml"]) > 0,
		Probe:            pRes,
	})
	return route.Input{
		Mode:            mode,
		Repo:            repo,
		EffectiveConfig: eff,
		Probe:           pRes,
		Projection:      proj,
	}
}

func TestNormalizeStageAndStallAndSkips(t *testing.T) {
	cases := map[string]route.Stage{
		"cr":          route.StageCodeReview,
		"code-review": route.StageCodeReview,
		"fa":          route.StageFact,
		"fact-update": route.StageFact,
		"validate":    route.StageCheck,
		"closeout":    route.StageCloseOut,
		"PR":          route.StagePR,
		"merge":       route.StageMerge,
	}
	for raw, want := range cases {
		got, err := route.NormalizeStage(raw)
		if err != nil || got != want {
			t.Fatalf("NormalizeStage(%q) = (%q, %v), want %q", raw, got, err, want)
		}
	}
	_, err := route.NormalizeStage("bogus-stage")
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

	if route.StageOrdinal(route.StageVerify) >= route.StageOrdinal(route.StageCodeReview) {
		t.Fatal("expected verify < code-review")
	}

	// StallTracker P9 & N10:
	tmp := t.TempDir()
	now := func() time.Time { return time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC) }

	// P9: narrowing failure count (3 -> 2 -> 1) and hypothesis switches never trigger ERR_NO_PROGRESS.
	for i, obs := range []route.FailureObservation{
		{Stage: route.StageVerify, InputDigest: "d1", FailureSignature: "m1:test", FailureCount: 3, Hypothesis: "h1"},
		{Stage: route.StageVerify, InputDigest: "d1", FailureSignature: "m1:test", FailureCount: 2, Hypothesis: "h1"},
		{Stage: route.StageVerify, InputDigest: "d1", FailureSignature: "m1:test", FailureCount: 1, Hypothesis: "h1"},
		{Stage: route.StageVerify, InputDigest: "d1", FailureSignature: "m1:test", FailureCount: 1, Hypothesis: "h2", ExcludedPath: "tried h1"},
		{Stage: route.StageVerify, InputDigest: "d1", FailureSignature: "m1:test", FailureCount: 1, Hypothesis: "h3", ExcludedPath: "tried h2"},
	} {
		st, err := route.RecordFailure(tmp, "feat-p9", obs, now)
		if err != nil {
			t.Fatalf("P9 step %d unexpected stall err: %v", i, err)
		}
		if st.Attempts != 1 {
			t.Fatalf("P9 step %d attempts=%d, want 1", i, st.Attempts)
		}
	}

	// N10: 3 identical attempts with non-decreasing failure count -> ERR_NO_PROGRESS on attempt 3!
	sameObs := route.FailureObservation{Stage: route.StageVerify, InputDigest: "d2", FailureSignature: "m1:test", FailureCount: 2, Hypothesis: "same", ExcludedPath: "pathA"}
	if _, err := route.RecordFailure(tmp, "feat-n10", sameObs, now); err != nil {
		t.Fatalf("attempt 1 err: %v", err)
	}
	if _, err := route.RecordFailure(tmp, "feat-n10", sameObs, now); err != nil {
		t.Fatalf("attempt 2 err: %v", err)
	}
	st3, err := route.RecordFailure(tmp, "feat-n10", sameObs, now)
	testutil.AssertErrCode(t, err, errcode.ErrNoProgress)
	if st3.Attempts != 3 || !strings.Contains(err.Error(), "pathA") {
		t.Fatalf("expected 3 attempts with excluded path, got st=%+v err=%v", st3, err)
	}
	// ResetStall clears stall tracker cleanly.
	if err := route.ResetStall(tmp, "feat-n10"); err != nil {
		t.Fatal(err)
	}

	// P10 / N4: Per-stage independent Skips map.
	if _, err := route.RecordSkip(tmp, "feat-p10", route.StageVerify, "dig-v", "", now); err == nil {
		t.Fatal("expected empty --sudo reason rejected")
	}
	if _, err := route.RecordSkip(tmp, "feat-p10", route.StageVerify, "dig-v", "hotfix", now); err != nil {
		t.Fatal(err)
	}
	if _, err := route.RecordSkip(tmp, "feat-p10", route.StageCodeReview, "dig-cr", "emergency", now); err != nil {
		t.Fatal(err)
	}
	rs, exists, corrupted, err := route.ReadRouteState(tmp, "feat-p10")
	if err != nil || !exists || corrupted || len(rs.Skips) != 2 {
		t.Fatalf("expected 2 independent stage skips, got %+v", rs)
	}
}

func TestEvaluateCoreRulesAndP13ThinEntryUpgrade(t *testing.T) {
	t.Setenv("MDF_CONFIG_HOME", t.TempDir())
	repo := testutil.InitTempGitRepo(t)
	runGitRoute(t, repo, "branch", "-M", "v4")

	mustWrite := func(rel, body string) {
		t.Helper()
		p := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite(".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"false\"\n    docs:\n      - docs/system/a.md\n")
	mustWrite("pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
	mustWrite("docs/system/a.md", "# A\n\nTracks [a.go](../../pkg/a/a.go).\n")
	runGitRoute(t, repo, "add", ".")
	runGitRoute(t, repo, "commit", "-m", "base")

	// Rule 2: permanent branch -> StageStart.
	inPerm := makeRouteInput(t, repo, route.ModeStatus)
	pPerm, err := route.Evaluate(context.Background(), inPerm)
	if err != nil || pPerm.NextStage != route.StageStart {
		t.Fatalf("permanent branch plan = %+v err=%v", pPerm, err)
	}

	// Rule 3: fresh zero-commit delivery branch without <slug>.json -> StageImplement (P5b ③).
	runGitRoute(t, repo, "checkout", "-b", "feat/empty-cache")
	beforeEval := testutil.SnapshotDir(t, repo)
	inEmpty := makeRouteInput(t, repo, route.ModeAdvance)
	pEmpty, err := route.Evaluate(context.Background(), inEmpty)
	if err != nil || pEmpty.NextStage != route.StageImplement || pEmpty.DispatchHint == nil || pEmpty.DispatchHint.Role != "implement" {
		t.Fatalf("empty branch plan = %+v err=%v", pEmpty, err)
	}
	testutil.AssertRepoUnchanged(t, repo, beforeEval)

	// Rule 1: RemoteLanding.Merged -> GateBypassedRM + StageCloseOut (zero reruns).
	inMerged := inEmpty
	inMerged.RemoteLanding = &pr.LandingState{Merged: true, Mode: pr.LandingMerge}
	pMerged, err := route.Evaluate(context.Background(), inMerged)
	if err != nil || !pMerged.RemoteMerged || pMerged.NextStage != route.StageCloseOut || pMerged.Verify.Status != route.GateBypassedRM {
		t.Fatalf("remote merged plan = %+v err=%v", pMerged, err)
	}

	// Rule 2.5 + P13: Symmetric pinned thin-entry pure upgrade -> Verify/CR/Fact all GateEmpty -> StageCheck < 20ms -> StagePR!
	ver := "v4.1.0"
	sum := strings.Repeat("a", 64)
	shContent := "#!/bin/sh\nMDF_VERSION=\"" + ver + "\"\nMDF_CHECKSUMS_SHA256=\"" + sum + "\"\n"
	psContent := "$MdfVersion = \"" + ver + "\"\n$MdfChecksumsSha256 = \"" + sum + "\"\n"

	mustWrite(".mdf/config.yaml", "mdf_version: "+ver+"\nmdf_checksums_sha256: "+sum+"\ntrunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"false\"\n    docs:\n      - docs/system/a.md\n")
	mustWrite(".agents/skills/mdf/SKILL.md", "# skill\n")
	mustWrite(".agents/skills/mdf/agents/openai.yaml", "name: mdf\n")
	mustWrite(".agents/skills/mdf/boot.sh", shContent)
	mustWrite(".agents/skills/mdf/boot.ps1", psContent)
	runGitRoute(t, repo, "add", ".")
	runGitRoute(t, repo, "commit", "-m", "chore: pure thin-entry upgrade")

	inP13 := makeRouteInput(t, repo, route.ModeGateH)
	p13, err := route.Evaluate(context.Background(), inP13)
	if err != nil {
		t.Fatalf("P13 pure upgrade Evaluate err: %v", err)
	}
	if p13.Verify.Status != route.GateEmpty || p13.CodeReview.Status != route.GateEmpty || p13.Fact.Status != route.GateEmpty {
		t.Fatalf("P13 expected Verify/CR/Fact all GateEmpty, got V=%+v CR=%+v FA=%+v", p13.Verify, p13.CodeReview, p13.Fact)
	}
	if p13.NextStage != route.StagePR || p13.Check.Status == route.GateBlocked {
		t.Fatalf("P13 expected StagePR after clean check, got %+v", p13)
	}

	// Rule 2.5 negative: tamper boot.sh pin -> ModeAdvance returns ERR_PIN_MISMATCH, ModeStatus returns GateBlocked(pin_mismatch).
	mustWrite(".agents/skills/mdf/boot.sh", "#!/bin/sh\nMDF_VERSION=\"v9.9.9\"\nMDF_CHECKSUMS_SHA256=\""+sum+"\"\n")
	inBadPinAdv := makeRouteInput(t, repo, route.ModeAdvance)
	_, err = route.Evaluate(context.Background(), inBadPinAdv)
	testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)

	inBadPinStatus := makeRouteInput(t, repo, route.ModeStatus)
	pBadStatus, err := route.Evaluate(context.Background(), inBadPinStatus)
	if err != nil || pBadStatus.Check.Status != route.GateBlocked || pBadStatus.Check.Reason != "pin_mismatch" {
		t.Fatalf("ModeStatus pin mismatch = %+v err=%v", pBadStatus, err)
	}
}
