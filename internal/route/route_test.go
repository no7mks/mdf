package route_test

import (
	"context"
	"fmt"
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
	"github.com/no7mks/mdf/internal/review"
	"github.com/no7mks/mdf/internal/route"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/testutil"
	"github.com/no7mks/mdf/internal/verify"
	"github.com/no7mks/mdf/internal/worktree"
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

	mustWrite(".mdf/config.yaml", "mdf_version: "+ver+"\nmdf_checksums_sha256: "+sum+"\ntrunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"false\"\n    docs:\n      - docs/system/a.md\n")
	mustWrite(".agents/skills/mdf/SKILL.md", "# skill\n")
	mustWrite(".agents/skills/mdf/agents/openai.yaml", "name: mdf\n")
	mustWrite(".agents/skills/mdf/boot.sh", shContent)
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

func TestEvaluateAllBranchesAndSkipInvalidation(t *testing.T) {
	t.Setenv("MDF_CONFIG_HOME", t.TempDir())

	// Cover all NormalizeStage aliases & StageOrdinal fallback.
	for _, raw := range []string{"start", "design", "design-review", "design_review", "implement", "impl", "verify", "code_review", "fact", "fact-audit", "fact_audit", "fu", "fact_update", "consolidate", "check", "close-out", "close_out", "done"} {
		st, err := route.NormalizeStage(raw)
		if err != nil || route.StageOrdinal(st) < 0 {
			t.Fatalf("NormalizeStage(%q) = (%q, %v)", raw, st, err)
		}
	}
	if route.StageOrdinal(route.Stage("nonexistent")) != -1 {
		t.Fatalf("expected -1 for unknown stage ordinal")
	}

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
	mustWrite(".mdf/config.yaml", "trunk: v4\nmerge_mode: local\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n    docs:\n      - docs/system/a.md\n")
	mustWrite("pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
	mustWrite("docs/system/a.md", "# A\n\nTracks [a.go](../../pkg/a/a.go).\n")
	runGitRoute(t, repo, "add", ".")
	runGitRoute(t, repo, "commit", "-m", "base")

	// BaseState unresolved: ModeStatus returns base_unresolved; ModeAdvance returns ERR_TARGET_NOT_FOUND / ERR_SHALLOW_HISTORY.
	runGitRoute(t, repo, "checkout", "-b", "feat/branches")
	inUnres := makeRouteInput(t, repo, route.ModeStatus)
	inUnres.Probe.BaseState = gitprobe.BaseTargetMissing
	pUnres, err := route.Evaluate(context.Background(), inUnres)
	if err != nil || pUnres.Verify.Reason != "base_unresolved" {
		t.Fatalf("ModeStatus unresolved = %+v err=%v", pUnres, err)
	}
	inUnresAdv := inUnres
	inUnresAdv.Mode = route.ModeAdvance
	_, err = route.Evaluate(context.Background(), inUnresAdv)
	testutil.AssertErrCode(t, err, errcode.ErrTargetNotFound)
	inUnresAdv.Probe.BaseState = gitprobe.BaseUnborn
	_, err = route.Evaluate(context.Background(), inUnresAdv)
	testutil.AssertErrCode(t, err, errcode.ErrTargetNotFound)
	inUnresAdv.Probe.BaseState = gitprobe.BaseDisjoint
	_, err = route.Evaluate(context.Background(), inUnresAdv)
	testutil.AssertErrCode(t, err, errcode.ErrTargetNotFound)
	inUnresAdv.Repo.IsShallow = true
	_, err = route.Evaluate(context.Background(), inUnresAdv)
	testutil.AssertErrCode(t, err, errcode.ErrShallowHistory)

	// Rule 5 Step 1: B == H under ModeGateH -> empty_delivery_commits.
	inBH := makeRouteInput(t, repo, route.ModeGateH)
	pBH, err := route.Evaluate(context.Background(), inBH)
	if err != nil || pBH.BlockReason != "empty_delivery_commits" || pBH.NextStage != route.StageCheck {
		t.Fatalf("ModeGateH B==H = %+v err=%v", pBH, err)
	}

	// Dirty edit in W + commit -> evaluate ModeStatus, ModeAdvance, ModeGateH with per-stage Skips!
	mustWrite("pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
	runGitRoute(t, repo, "add", ".")
	runGitRoute(t, repo, "commit", "-m", "feat: v2")

	inW := makeRouteInput(t, repo, route.ModeAdvance)
	pW, err := route.Evaluate(context.Background(), inW)
	if err != nil || pW.NextStage != route.StageVerify {
		t.Fatalf("expected StageVerify, got %+v err=%v", pW, err)
	}

	// Skip verify -> advances to StageCodeReview.
	if _, err := route.RecordSkip(inW.Repo.CommonDir, "feat-branches", route.StageVerify, pW.Verify.Digest, "ok", nil); err != nil {
		t.Fatal(err)
	}
	pW2, err := route.Evaluate(context.Background(), inW)
	if err != nil || pW2.Verify.Status != route.GateSkipped || pW2.NextStage != route.StageCodeReview {
		t.Fatalf("expected StageCodeReview after verify skip, got %+v err=%v", pW2, err)
	}

	// Skip code-review -> advances to StageFact.
	if _, err := route.RecordSkip(inW.Repo.CommonDir, "feat-branches", route.StageCodeReview, pW2.CodeReview.Digest, "ok", nil); err != nil {
		t.Fatal(err)
	}
	pW3, err := route.Evaluate(context.Background(), inW)
	if err != nil || pW3.CodeReview.Status != route.GateSkipped || pW3.NextStage != route.StageFact {
		t.Fatalf("expected StageFact after cr skip, got %+v err=%v", pW3, err)
	}

	// Skip fact -> all 3 W domains satisfied -> transitions to Candidate H -> final check -> StageMerge (merge_mode: local)!
	if _, err := route.RecordSkip(inW.Repo.CommonDir, "feat-branches", route.StageFact, pW3.Fact.Digest, "ok", nil); err != nil {
		t.Fatal(err)
	}
	pH, err := route.Evaluate(context.Background(), inW)
	if err != nil || pH.Candidate != "head" || pH.NextStage != route.StageMerge {
		t.Fatalf("expected StageMerge on local mode after all skips, got %+v err=%v", pH, err)
	}

	// --until exclusive stop.
	inUntil := inW
	inUntil.Until = route.StageMerge
	pUntil, err := route.Evaluate(context.Background(), inUntil)
	if err != nil || !pUntil.StoppedUntil || pUntil.NextAction != "stopped_until" {
		t.Fatalf("expected StoppedUntil=true, got %+v err=%v", pUntil, err)
	}

	// Broken changelog fragment in H -> Step 3 check_failed -> skip StageCheck -> StageMerge!
	mustWrite("changes/unreleased/feat-branches.md", "---\nbroken\n")
	runGitRoute(t, repo, "add", "changes/unreleased/feat-branches.md")
	runGitRoute(t, repo, "commit", "-m", "chore: bad frag")
	inChk := makeRouteInput(t, repo, route.ModeGateH)
	// Re-record fact skip for updated tree diff digest if needed (tree diff changed due to fragment? changes/ is ignored by fact, wait: fact short-circuited so fallback digest is DiffTree(B,H)!).
	pChkPre, err := route.Evaluate(context.Background(), inChk)
	if err != nil {
		t.Fatal(err)
	}
	if pChkPre.NextStage == route.StageFact {
		_, _ = route.RecordSkip(inChk.Repo.CommonDir, "feat-branches", route.StageFact, pChkPre.Fact.Digest, "ok", nil)
	}
	pChkFail, err := route.Evaluate(context.Background(), inChk)
	if err != nil || pChkFail.BlockReason != "check_failed" || pChkFail.Check.Status != route.GateBlocked {
		t.Fatalf("expected check_failed on bad fragment, got %+v err=%v", pChkFail, err)
	}
	// Skip StageCheck bound to HeadOID -> passes to StageMerge!
	if _, err := route.RecordSkip(inChk.Repo.CommonDir, "feat-branches", route.StageCheck, inChk.Probe.HeadOID, "ok", nil); err != nil {
		t.Fatal(err)
	}
	pChkSkipped, err := route.Evaluate(context.Background(), inChk)
	if err != nil || pChkSkipped.Check.Status != route.GateSkipped || pChkSkipped.NextStage != route.StageMerge {
		t.Fatalf("expected StageCheck skipped -> StageMerge, got %+v err=%v", pChkSkipped, err)
	}

	// Corrupted route state file gracefully warns and ignores cache.
	stPath := filepath.Join(inChk.Repo.CommonDir, "mdf", "deliveries", "feat-branches.json")
	if err := os.WriteFile(stPath, []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	pCorrupt, err := route.Evaluate(context.Background(), makeRouteInput(t, repo, route.ModeStatus))
	if err != nil || len(pCorrupt.Warnings) == 0 {
		t.Fatalf("expected corrupted warning, got %+v err=%v", pCorrupt, err)
	}
}

func TestEvaluateHeadGatesUsesCommittedMergeMode(t *testing.T) {
	t.Parallel()
	cfgFor := func(mode string) string {
		return "trunk: v4\nmerge_mode: " + mode + "\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"true\"\n    docs:\n      - docs/system/a.md\n"
	}
	repo := testutil.InitTempGitRepo(t)
	runGitRoute(t, repo, "branch", "-M", "v4")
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
	mustWrite(".mdf/config.yaml", cfgFor("pr"))
	mustWrite("pkg/a/a.go", "package a\n")
	mustWrite("docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
	runGitRoute(t, repo, "add", ".")
	runGitRoute(t, repo, "commit", "-m", "chore: seed")

	runGitRoute(t, repo, "checkout", "-b", "feat/head-mode")
	mustWrite("docs/system/a.md", "# a\n\nUpdated for H.\n\n[a.go](../../pkg/a/a.go)\n")
	runGitRoute(t, repo, "add", ".")
	runGitRoute(t, repo, "commit", "-m", "docs(a): h pr")

	// Satisfy H's fact gate, then edit uncommitted W draft merge_mode -> local.
	inH := makeRouteInput(t, repo, route.ModeGateH)
	pPre, err := route.Evaluate(context.Background(), inH)
	if err != nil || pPre.NextStage != route.StageFact {
		t.Fatalf("expected StageFact on H, got %+v err=%v", pPre, err)
	}
	if _, err := route.RecordSkip(inH.Repo.CommonDir, "feat-head-mode", route.StageFact, pPre.Fact.Digest, "test", nil); err != nil {
		t.Fatal(err)
	}

	mustWrite(".mdf/config.yaml", cfgFor("local"))
	pPR, err := route.Evaluate(context.Background(), makeRouteInput(t, repo, route.ModeGateH))
	if err != nil || pPR.MergeMode != "pr" || pPR.NextStage != route.StagePR || pPR.NextAction != "submit_pr" {
		t.Fatalf("H=pr + W=local draft must route to StagePR with merge_mode=pr, got %+v err=%v", pPR, err)
	}

	// Reverse in the same repo: commit merge_mode: local in H, then edit W draft -> pr.
	runGitRoute(t, repo, "add", ".mdf/config.yaml")
	runGitRoute(t, repo, "commit", "-m", "chore: switch H to local")
	inLocal := makeRouteInput(t, repo, route.ModeGateH)
	pLocPre, err := route.Evaluate(context.Background(), inLocal)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range []struct {
		stage  route.Stage
		digest string
	}{
		{route.StageVerify, pLocPre.Verify.Digest},
		{route.StageCodeReview, pLocPre.CodeReview.Digest},
		{route.StageFact, pLocPre.Fact.Digest},
	} {
		if st.digest != "" {
			if _, err := route.RecordSkip(inLocal.Repo.CommonDir, "feat-head-mode", st.stage, st.digest, "test", nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	mustWrite(".mdf/config.yaml", cfgFor("pr"))
	pLocal, err := route.Evaluate(context.Background(), makeRouteInput(t, repo, route.ModeGateH))
	if err != nil || pLocal.MergeMode != "local" || pLocal.NextStage != route.StageMerge || pLocal.NextAction != "merge_local" {
		t.Fatalf("H=local + W=pr draft must route to StageMerge with merge_mode=local, got %+v err=%v", pLocal, err)
	}
}

func TestEvaluateNoCommandVerifySkipInvalidation(t *testing.T) {
	t.Setenv("MDF_CONFIG_HOME", t.TempDir())
	repo := testutil.InitTempGitRepo(t)
	runGitRoute(t, repo, "branch", "-M", "v4")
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
	baseHeader := "trunk: v4\nmerge_mode: local\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\n"
	mustWrite(".mdf/config.yaml", baseHeader)
	mustWrite("pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
	mustWrite("docs/system/a.md", "# a\n\n[a.go](../../pkg/a/a.go)\n")
	runGitRoute(t, repo, "add", ".")
	runGitRoute(t, repo, "commit", "-m", "base")
	runGitRoute(t, repo, "checkout", "-b", "feat/nocmd-skip")

	// Empty-scope control on no-module repo: isolated doc change passes silently (GateEmpty).
	mustWrite("docs/guide.md", "# guide\n")
	pEmpty, err := route.Evaluate(context.Background(), makeRouteInput(t, repo, route.ModeStatus))
	if err != nil || pEmpty.Verify.Status != route.GateEmpty {
		t.Fatalf("expected GateEmpty for docs-only change without modules, got %+v err=%v", pEmpty, err)
	}

	checkScenario := func(label, cfg string, edit1, edit2 string, docRel string) {
		t.Helper()
		mustWrite(".mdf/config.yaml", cfg)
		mustWrite("pkg/a/a.go", edit1)
		runGitRoute(t, repo, "add", ".")
		runGitRoute(t, repo, "commit", "-m", "feat: "+label+" v1")

		in1 := makeRouteInput(t, repo, route.ModeStatus)
		p1, err := route.Evaluate(context.Background(), in1)
		if err != nil || p1.Verify.Status != route.GatePending || p1.Verify.Reason != "no_runnable_verify_commands" || p1.Verify.Digest == "" {
			t.Fatalf("%s initial plan unexpected: %+v err=%v", label, p1.Verify, err)
		}
		if _, err := route.RecordSkip(in1.Repo.CommonDir, "feat-nocmd-skip", route.StageVerify, p1.Verify.Digest, "r3", nil); err != nil {
			t.Fatal(err)
		}
		pSame, err := route.Evaluate(context.Background(), makeRouteInput(t, repo, route.ModeStatus))
		if err != nil || pSame.Verify.Status != route.GateSkipped || pSame.NextStage != route.StageCodeReview {
			t.Fatalf("%s same input should preserve skip: %+v err=%v", label, pSame, err)
		}
		mustWrite(docRel, "---\ncategory: Added\nsummary: doc\n---\n\n- doc\n")
		runGitRoute(t, repo, "add", ".")
		runGitRoute(t, repo, "commit", "-m", "docs: "+label+" isolated")
		pDoc, err := route.Evaluate(context.Background(), makeRouteInput(t, repo, route.ModeStatus))
		if err != nil || pDoc.Verify.Status != route.GateSkipped || pDoc.Verify.Digest != p1.Verify.Digest || pDoc.NextStage != route.StageCodeReview {
			t.Fatalf("%s isolated doc must preserve skip: %+v err=%v", label, pDoc, err)
		}
		mustWrite("pkg/a/a.go", edit2)
		runGitRoute(t, repo, "add", ".")
		runGitRoute(t, repo, "commit", "-m", "feat: "+label+" v2")
		pBiz, err := route.Evaluate(context.Background(), makeRouteInput(t, repo, route.ModeStatus))
		if err != nil || pBiz.Verify.Status != route.GatePending || pBiz.Verify.Reason != "no_runnable_verify_commands" || pBiz.Verify.Digest == p1.Verify.Digest || pBiz.NextStage != route.StageVerify {
			t.Fatalf("%s business edit must invalidate skip: %+v err=%v", label, pBiz, err)
		}
	}

	// 1) No modules configured at all.
	checkScenario("no-modules", baseHeader,
		"package a\nfunc F() int { return 2 }\n",
		"package a\nfunc F() int { return 3 }\n",
		"changes/unreleased/n1.md",
	)
	// 2) Only no-command module configured (reusing the same repo).
	checkScenario("no-cmd-module", baseHeader+"modules:\n  a:\n    path: pkg/a\n    docs:\n      - docs/system/a.md\n",
		"package a\nfunc F() int { return 4 }\n",
		"package a\nfunc F() int { return 5 }\n",
		"changes/unreleased/n2.md",
	)
}

func TestEvaluateRequiredTestsSkipDigestInvalidation(t *testing.T) {
	t.Setenv("MDF_CONFIG_HOME", t.TempDir())
	repo := testutil.InitTempGitRepo(t)
	runGitRoute(t, repo, "branch", "-M", "v4")
	cfg := "trunk: v4\nmerge_mode: local\nmodules:\n  a:\n    path: pkg/a\n    docs: none\n    test_cmd: \"true\"\n"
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
	mustWrite(".mdf/config.yaml", cfg)
	mustWrite("pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
	runGitRoute(t, repo, "add", ".")
	runGitRoute(t, repo, "commit", "-m", "base")
	runGitRoute(t, repo, "checkout", "-b", "feat/req-skip")
	mustWrite("pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
	runGitRoute(t, repo, "add", ".")
	runGitRoute(t, repo, "commit", "-m", "feat: a")

	inNoReq := makeRouteInput(t, repo, route.ModeStatus)
	pNoReq, err := route.Evaluate(context.Background(), inNoReq)
	if err != nil || pNoReq.Verify.Digest == "" {
		t.Fatalf("no-req plan failed: %+v err=%v", pNoReq, err)
	}
	if _, err := route.RecordSkip(inNoReq.Repo.CommonDir, "feat-req-skip", route.StageVerify, pNoReq.Verify.Digest, "r1", nil); err != nil {
		t.Fatal(err)
	}
	inWithReq := makeRouteInput(t, repo, route.ModeStatus)
	inWithReq.RequiredTests = map[string][]string{"a": {"TestReg"}}
	pWithReq, err := route.Evaluate(context.Background(), inWithReq)
	if err != nil {
		t.Fatalf("with-req plan failed: %v", err)
	}
	if pWithReq.Verify.Status != route.GatePending || pWithReq.Verify.Reason != "verify_required" || pWithReq.Verify.Digest == pNoReq.Verify.Digest || len(pWithReq.Verify.UnmetRequiredTests) != 1 || pWithReq.Verify.UnmetRequiredTests[0].Status != "not_recorded" {
		t.Fatalf("adding required test must invalidate old !sudo skip digest: noReq=%+v withReq=%+v", pNoReq.Verify, pWithReq.Verify)
	}
}

func TestEvaluatePreFinishGateAndOrder(t *testing.T) {
	if st, err := route.NormalizeStage("pre-finish"); err != nil || st != route.StagePreFinish {
		t.Fatalf("NormalizeStage(pre-finish) = %q, %v", st, err)
	}
	if st, err := route.NormalizeStage("pre_finish"); err != nil || st != route.StagePreFinish {
		t.Fatalf("NormalizeStage(pre_finish) = %q, %v", st, err)
	}

	makeHookRepo := func(t *testing.T, docsNone bool, includeRule bool) string {
		t.Helper()
		repo := testutil.InitTempGitRepo(t)
		docsCfg := `docs:
      - docs/system/a.md`
		if docsNone {
			docsCfg = `docs: none`
		}
		cfg := fmt.Sprintf(`trunk: main
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    %s
`, docsCfg)
		writeFile := func(rel, content string) {
			p := filepath.Join(repo, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		writeFile(".mdf/config.yaml", cfg)
		writeFile("pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
		if !docsNone {
			writeFile("docs/system/a.md", "---\ntitle: A\ntracks:\n  - pkg/a/a.go\n---\n\n# A\n")
		}
		if includeRule {
			writeFile(".mdf/hooks/pre-finish.md", "# Pre Finish\n")
		}
		runGitRoute(t, repo, "add", ".")
		runGitRoute(t, repo, "commit", "-m", "base")
		runGitRoute(t, repo, "branch", "-M", "main")
		return repo
	}

	t.Run("fact empty business change stops at pre-finish then handled advances", func(t *testing.T) {
		repo := makeHookRepo(t, true, true)
		runGitRoute(t, repo, "checkout", "-b", "feat/pf-empty")
		if err := os.WriteFile(filepath.Join(repo, "pkg/a/a.go"), []byte("package a\nfunc F() int { return 2 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitRoute(t, repo, "add", ".")
		runGitRoute(t, repo, "commit", "-m", "feat: a")

		in := makeRouteInput(t, repo, route.ModeAdvance)
		if _, err := verify.Run(context.Background(), verify.Options{
			Repo:            in.Repo,
			EffectiveConfig: in.EffectiveConfig,
			Probe:           in.Probe,
			Candidate:       verify.CandidateWorktree,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := verify.Run(context.Background(), verify.Options{
			Repo:            in.Repo,
			EffectiveConfig: in.EffectiveConfig,
			Probe:           in.Probe,
			Candidate:       verify.CandidateHead,
		}); err != nil {
			t.Fatal(err)
		}
		crPack, _, err := review.CheckGate(context.Background(), review.Options{
			Repo:            in.Repo,
			EffectiveConfig: in.EffectiveConfig,
			Probe:           in.Probe,
			Projection:      in.Projection,
			DeliverySlug:    "feat-pf-empty",
			Candidate:       review.CandidateWorktree,
		})
		if err != nil {
			if code, ok := errcode.CodeOf(err); !ok || code != review.ErrReviewBlocked {
				t.Fatal(err)
			}
		}
		if _, _, err := review.Record(context.Background(), review.Options{
			Repo:            in.Repo,
			EffectiveConfig: in.EffectiveConfig,
			Probe:           in.Probe,
			Projection:      in.Projection,
			DeliverySlug:    "feat-pf-empty",
			Candidate:       review.CandidateWorktree,
		}, review.RecordInput{
			CodeDigest: crPack.CodeDigest,
			Findings:   []review.Finding{},
		}); err != nil {
			t.Fatal(err)
		}
		crHeadPack, _, err := review.CheckGate(context.Background(), review.Options{
			Repo:            in.Repo,
			EffectiveConfig: in.EffectiveConfig,
			Probe:           in.Probe,
			Projection:      in.Projection,
			DeliverySlug:    "feat-pf-empty",
			Candidate:       review.CandidateHead,
		})
		if err != nil {
			if code, ok := errcode.CodeOf(err); !ok || code != review.ErrReviewBlocked {
				t.Fatal(err)
			}
		}
		if _, _, err := review.Record(context.Background(), review.Options{
			Repo:            in.Repo,
			EffectiveConfig: in.EffectiveConfig,
			Probe:           in.Probe,
			Projection:      in.Projection,
			DeliverySlug:    "feat-pf-empty",
			Candidate:       review.CandidateHead,
		}, review.RecordInput{
			CodeDigest: crHeadPack.CodeDigest,
			Findings:   []review.Finding{},
		}); err != nil {
			t.Fatal(err)
		}

		// ModeAdvance without PreFinishHandled stops at StagePreFinish.
		p1, err := route.Evaluate(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		if p1.NextStage != route.StagePreFinish || p1.PreFinish == nil || p1.PreFinish.Status != route.GatePending {
			t.Fatalf("expected StagePreFinish pending, got %+v", p1)
		}
		if p1.DispatchHint == nil || p1.DispatchHint.Role != "pre_finish" || p1.DispatchHint.ReadOnly || len(p1.DispatchHint.Rules) != 1 || p1.DispatchHint.Rules[0] != ".mdf/hooks/pre-finish.md" {
			t.Fatalf("unexpected pre_finish hint: %+v", p1.DispatchHint)
		}
		if p1.DispatchHint.WorktreePath != worktree.CanonicalPath(repo) {
			t.Fatalf("worktree_path = %q, want %q", p1.DispatchHint.WorktreePath, worktree.CanonicalPath(repo))
		}

		// --until pre-finish stops exclusively.
		inUntil := in
		inUntil.Until = route.StagePreFinish
		pUntil, err := route.Evaluate(context.Background(), inUntil)
		if err != nil {
			t.Fatal(err)
		}
		if !pUntil.StoppedUntil || pUntil.NextAction != "stopped_until" {
			t.Fatalf("expected StoppedUntil at pre-finish, got %+v", pUntil)
		}

		// ModeGateH with unrelated dirty file in W does NOT mask StagePreFinish.
		if err := os.WriteFile(filepath.Join(repo, "pkg/a/draft.go"), []byte("package a\n// draft\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		inGateH := makeRouteInput(t, repo, route.ModeGateH)
		pH, err := route.Evaluate(context.Background(), inGateH)
		if err != nil {
			t.Fatal(err)
		}
		if pH.NextStage != route.StagePreFinish || pH.NextAction != "run_pre_finish" || pH.BlockReason != "pre_finish_required" || len(pH.RelevantWHDiverged) != 0 {
			t.Fatalf("unrelated W draft must not mask StagePreFinish on H: %+v", pH)
		}
		_ = os.Remove(filepath.Join(repo, "pkg/a/draft.go"))

		// With PreFinishHandled=true, advances cleanly past PreFinish to StagePR!
		inHandled := makeRouteInput(t, repo, route.ModeAdvance)
		inHandled.PreFinishHandled = true
		p2, err := route.Evaluate(context.Background(), inHandled)
		if err != nil {
			t.Fatal(err)
		}
		if p2.PreFinish == nil || p2.PreFinish.Status != route.GatePassed || p2.NextStage != route.StagePR {
			t.Fatalf("expected PreFinish passed and NextStage=pr, got %+v", p2)
		}

		// ModeStatus is read-only and returns pre_finish hint without consuming anything.
		snap := testutil.SnapshotDir(t, repo)
		inStatus := makeRouteInput(t, repo, route.ModeStatus)
		pSt, err := route.Evaluate(context.Background(), inStatus)
		if err != nil {
			t.Fatal(err)
		}
		testutil.AssertRepoUnchanged(t, repo, snap)
		if pSt.NextStage != route.StagePreFinish || pSt.DispatchHint == nil || pSt.DispatchHint.Role != "pre_finish" {
			t.Fatalf("expected ModeStatus to surface pre_finish hint, got stage=%q hint=%+v", pSt.NextStage, pSt.DispatchHint)
		}

		// Remote merged short-circuits pre_finish.
		inMerged := makeRouteInput(t, repo, route.ModeAdvance)
		inMerged.RemoteLanding = &pr.LandingState{Merged: true}
		pM, err := route.Evaluate(context.Background(), inMerged)
		if err != nil {
			t.Fatal(err)
		}
		if !pM.RemoteMerged || pM.NextStage != route.StageCloseOut || pM.PreFinish == nil || pM.PreFinish.Status != route.GateBypassedRM {
			t.Fatalf("expected remote merged bypass for pre_finish, got %+v", pM)
		}
	})

	t.Run("pure docs branch has empty pre_finish gate", func(t *testing.T) {
		repo := makeHookRepo(t, false, true)
		runGitRoute(t, repo, "checkout", "-b", "docs/only")
		pDoc := filepath.Join(repo, "docs/notes.md")
		if err := os.WriteFile(pDoc, []byte("# Notes\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitRoute(t, repo, "add", ".")
		runGitRoute(t, repo, "commit", "-m", "docs: notes")

		in := makeRouteInput(t, repo, route.ModeAdvance)
		p, err := route.Evaluate(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		if p.PreFinish == nil || p.PreFinish.Status != route.GateEmpty {
			t.Fatalf("expected empty pre_finish gate for pure docs, got %+v", p.PreFinish)
		}
		if p.NextStage != route.StagePR {
			t.Fatalf("expected pure docs branch to reach StagePR without pre_finish stop, got %+v", p)
		}
	})

	t.Run("pure doc listed in extra_inputs runs verify but does not trigger pre_finish", func(t *testing.T) {
		repo := testutil.InitTempGitRepo(t)
		writeFile := func(rel, content string) {
			p := filepath.Join(repo, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		writeFile(".mdf/config.yaml", `trunk: main
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    extra_inputs:
      - docs/note.md
    test_cmd: "true"
    docs: none
`)
		writeFile("pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
		writeFile("docs/note.md", "# Note\n")
		writeFile(".mdf/hooks/pre-finish.md", "# Pre Finish\n")
		runGitRoute(t, repo, "add", ".")
		runGitRoute(t, repo, "commit", "-m", "base")
		runGitRoute(t, repo, "branch", "-M", "main")

		runGitRoute(t, repo, "checkout", "-b", "docs/extra-input-note")
		writeFile("docs/note.md", "# Note Updated\n")
		runGitRoute(t, repo, "add", ".")
		runGitRoute(t, repo, "commit", "-m", "docs: update note")

		in := makeRouteInput(t, repo, route.ModeAdvance)
		if _, err := verify.Run(context.Background(), verify.Options{
			Repo:            in.Repo,
			EffectiveConfig: in.EffectiveConfig,
			Probe:           in.Probe,
			Candidate:       verify.CandidateWorktree,
		}); err != nil {
			t.Fatal(err)
		}
		p, err := route.Evaluate(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		if p.PreFinish == nil || p.PreFinish.Status != route.GateEmpty {
			t.Fatalf("extra_inputs pure doc must not trigger pre_finish, got %+v", p.PreFinish)
		}
		if p.NextStage == route.StagePreFinish {
			t.Fatalf("unexpected StagePreFinish for pure doc extra_inputs: %+v", p)
		}
	})

	t.Run("missing pre_finish rule emits warning but still stops pending", func(t *testing.T) {
		repo := makeHookRepo(t, true, false)
		runGitRoute(t, repo, "checkout", "-b", "feat/pf-missing")
		if err := os.WriteFile(filepath.Join(repo, "pkg/a/a.go"), []byte("package a\nfunc F() int { return 3 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitRoute(t, repo, "add", ".")
		runGitRoute(t, repo, "commit", "-m", "feat: a")

		in := makeRouteInput(t, repo, route.ModeAdvance)
		if _, err := verify.Run(context.Background(), verify.Options{Repo: in.Repo, EffectiveConfig: in.EffectiveConfig, Probe: in.Probe, Candidate: verify.CandidateWorktree}); err != nil {
			t.Fatal(err)
		}
		crPack, _, _ := review.CheckGate(context.Background(), review.Options{Repo: in.Repo, EffectiveConfig: in.EffectiveConfig, Probe: in.Probe, Projection: in.Projection, DeliverySlug: "feat-pf-missing", Candidate: review.CandidateWorktree})
		if _, _, err := review.Record(context.Background(), review.Options{Repo: in.Repo, EffectiveConfig: in.EffectiveConfig, Probe: in.Probe, Projection: in.Projection, DeliverySlug: "feat-pf-missing", Candidate: review.CandidateWorktree}, review.RecordInput{CodeDigest: crPack.CodeDigest, Findings: []review.Finding{}}); err != nil {
			t.Fatal(err)
		}

		p, err := route.Evaluate(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		if p.NextStage != route.StagePreFinish || len(p.Warnings) == 0 || !strings.Contains(strings.Join(p.Warnings, "\n"), "pre_finish rule") {
			t.Fatalf("expected StagePreFinish + missing rule warning, got stage=%q warnings=%v", p.NextStage, p.Warnings)
		}
	})

	t.Run("release branch with business change triggers pre_finish", func(t *testing.T) {
		repo := makeHookRepo(t, true, true)
		runGitRoute(t, repo, "checkout", "-b", "release/v1.0.0")
		cl := "# Changelog\n\n## [1.0.0] - 2026-12-29\n\n### Added\n- Feature A\n"
		if err := os.WriteFile(filepath.Join(repo, "CHANGELOG.md"), []byte(cl), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "pkg/a/a.go"), []byte("package a\nfunc F() int { return 9 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitRoute(t, repo, "add", ".")
		runGitRoute(t, repo, "commit", "-m", "chore(release): 1.0.0")

		in := makeRouteInput(t, repo, route.ModeAdvance)
		if _, err := verify.Run(context.Background(), verify.Options{Repo: in.Repo, EffectiveConfig: in.EffectiveConfig, Probe: in.Probe, Candidate: verify.CandidateWorktree, Full: true}); err != nil {
			t.Fatal(err)
		}
		crPack, _, _ := review.CheckGate(context.Background(), review.Options{Repo: in.Repo, EffectiveConfig: in.EffectiveConfig, Probe: in.Probe, Projection: in.Projection, DeliverySlug: "release-v1.0.0", Candidate: review.CandidateWorktree})
		if _, _, err := review.Record(context.Background(), review.Options{Repo: in.Repo, EffectiveConfig: in.EffectiveConfig, Probe: in.Probe, Projection: in.Projection, DeliverySlug: "release-v1.0.0", Candidate: review.CandidateWorktree}, review.RecordInput{CodeDigest: crPack.CodeDigest, Findings: []review.Finding{}}); err != nil {
			t.Fatal(err)
		}

		p, err := route.Evaluate(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		if p.Flow != "release" || p.NextStage != route.StagePreFinish || p.PreFinish == nil || p.PreFinish.Status != route.GatePending {
			t.Fatalf("expected release StagePreFinish pending, got %+v", p)
		}
	})
}
