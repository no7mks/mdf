package route

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/pr"
	"github.com/no7mks/mdf/internal/release"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/testutil"
	"github.com/no7mks/mdf/internal/verify"
)

func runGitRt(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
		"GIT_AUTHOR_NAME=MDF Test",
		"GIT_AUTHOR_EMAIL=mdf@example.com",
		"GIT_COMMITTER_NAME=MDF Test",
		"GIT_COMMITTER_EMAIL=mdf@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeRtFile(t *testing.T, repo, rel, content string) {
	t.Helper()
	full := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func probeForRoute(t *testing.T, repoDir string) (gitprobe.RepoInfo, config.EffectiveConfig, gitprobe.ProbeResult, scope.Projection) {
	t.Helper()
	repo, err := gitprobe.DiscoverRepo(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	eff, err := config.LoadEffective(repo.Root, config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	prRes, err := gitprobe.Probe(repo, gitprobe.Options{
		TargetRef:       eff.TargetRef,
		ManagedPrefixes: scope.ManagedPrefixes(eff.Repo),
		HistoryPaths:    []string{".mdf/config.yaml"},
	})
	if err != nil {
		t.Fatal(err)
	}
	bCfg, bOK := prRes.HistoryBlobs["B:.mdf/config.yaml"]
	hCfg, hOK := prRes.HistoryBlobs["H:.mdf/config.yaml"]
	proj := scope.Project(scope.ProjectInput{
		RepoRoot:         repo.Root,
		Config:           eff.Repo,
		BaseConfigBytes:  bCfg,
		BaseConfigExists: bOK,
		HeadConfigBytes:  hCfg,
		HeadConfigExists: hOK,
		Probe:            prRes,
	})
	return repo, eff, prRes, proj
}

func TestReleaseRoutePrePublishAndPostPublishRSync(t *testing.T) {
	t.Parallel()
	repoDir := t.TempDir()
	runGitRt(t, repoDir, "init", "-b", "v4")
	runGitRt(t, repoDir, "config", "--local", "user.name", "MDF Test")
	runGitRt(t, repoDir, "config", "--local", "user.email", "mdf@example.com")

	cfgYAML := `trunk: v4
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  app:
    path: pkg/app
    test_cmd: "sh -c 'true'"
    docs:
      - docs/system/app.md
`
	writeRtFile(t, repoDir, ".mdf/config.yaml", cfgYAML)
	writeRtFile(t, repoDir, "pkg/app/app.go", "package app\nfunc V() int { return 1 }\n")
	writeRtFile(t, repoDir, "docs/system/app.md", "# app\n\nTracks [app.go](../../pkg/app/app.go).\n")
	runGitRt(t, repoDir, "add", ".")
	runGitRt(t, repoDir, "commit", "-m", "feat: init")
	c0 := runGitRt(t, repoDir, "rev-parse", "HEAD")

	// Start release/v1.0.0 at C0.
	runGitRt(t, repoDir, "checkout", "-b", "release/v1.0.0")
	repo, eff, prRes, proj := probeForRoute(t, repoDir)
	if _, err := release.WriteMeta(repo.CommonDir, "release-v1.0.0", release.ReleaseMeta{
		Version:     "1.0.0",
		TargetRef:   "v4",
		CutpointOID: c0,
	}); err != nil {
		t.Fatal(err)
	}

	// 1) Before consolidate -> NextStage == StageConsolidate.
	plan, err := Evaluate(context.Background(), Input{
		Mode:            ModeAdvance,
		Repo:            repo,
		EffectiveConfig: eff,
		Probe:           prRes,
		Projection:      proj,
		DeliverySlug:    "release-v1.0.0",
	})
	if err != nil {
		t.Fatalf("Evaluate pre-consolidate failed: %v", err)
	}
	if plan.Flow != "release" || plan.NextStage != StageConsolidate {
		t.Fatalf("plan = %+v, want flow=release next_stage=consolidate", plan)
	}

	// 2) Consolidate pure archive commit R -> requires verify --full (cr is GateEmpty 0ms!).
	writeRtFile(t, repoDir, "CHANGELOG.md", "# Changelog\n\n## [v1.0.0] - 2026-12-26\n\n### Added\n\n- Initial release\n")
	runGitRt(t, repoDir, "add", ".")
	runGitRt(t, repoDir, "commit", "-m", "chore(release): consolidate v1.0.0")
	rCommit := runGitRt(t, repoDir, "rev-parse", "HEAD")

	repo, eff, prRes, proj = probeForRoute(t, repoDir)
	plan, err = Evaluate(context.Background(), Input{
		Mode:            ModeAdvance,
		Repo:            repo,
		EffectiveConfig: eff,
		Probe:           prRes,
		Projection:      proj,
		DeliverySlug:    "release-v1.0.0",
	})
	if err != nil {
		t.Fatalf("Evaluate post-consolidate failed: %v", err)
	}
	if plan.NextStage != StageVerify || plan.CodeReview.Status != GateEmpty {
		t.Fatalf("plan = %+v, want next_stage=verify and cr=empty", plan)
	}

	// Verify --until verify stops cleanly on release flow.
	planUntil, err := Evaluate(context.Background(), Input{
		Mode:            ModeAdvance,
		Repo:            repo,
		EffectiveConfig: eff,
		Probe:           prRes,
		Projection:      proj,
		DeliverySlug:    "release-v1.0.0",
		Until:           StageVerify,
	})
	if err != nil || !planUntil.StoppedUntil {
		t.Fatalf("planUntil = %+v err=%v, want StoppedUntil=true", planUntil, err)
	}

	// 3) Run verify --full on CandidateHead -> routes to StagePublish!
	if _, err := verify.Run(context.Background(), verify.Options{
		Repo:            repo,
		EffectiveConfig: eff,
		Probe:           prRes,
		Candidate:       verify.CandidateHead,
		Full:            true,
	}); err != nil {
		t.Fatalf("verify --full failed: %v", err)
	}
	plan, err = Evaluate(context.Background(), Input{
		Mode:            ModeAdvance,
		Repo:            repo,
		EffectiveConfig: eff,
		Probe:           prRes,
		Projection:      proj,
		DeliverySlug:    "release-v1.0.0",
	})
	if err != nil {
		t.Fatalf("Evaluate ready-to-publish failed: %v", err)
	}
	if plan.NextStage != StagePublish {
		t.Fatalf("plan.NextStage = %q, want publish (plan=%+v)", plan.NextStage, plan)
	}

	// 4) Publish annotated tag on R, then DELETE local cache to prove zero-network recovery from tag (#117)!
	runGitRt(t, repoDir, "tag", "-a", "v1.0.0", "-m", "Release v1.0.0", rCommit)
	_ = os.RemoveAll(filepath.Join(repo.CommonDir, "mdf", "deliveries"))

	// Advance trunk v4 with an unrelated commit, then merge v4 into release/v1.0.0 -> R_sync (pure archive)!
	runGitRt(t, repoDir, "checkout", "v4")
	writeRtFile(t, repoDir, "pkg/app/app.go", "package app\nfunc V() int { return 2 }\n")
	runGitRt(t, repoDir, "add", ".")
	runGitRt(t, repoDir, "commit", "-m", "feat: advance v4 after cutpoint")

	runGitRt(t, repoDir, "checkout", "release/v1.0.0")
	runGitRt(t, repoDir, "merge", "--no-ff", "v4", "-m", "chore: merge v4 into release/v1.0.0")

	repo, eff, prRes, proj = probeForRoute(t, repoDir)
	plan, err = Evaluate(context.Background(), Input{
		Mode:            ModeAdvance,
		Repo:            repo,
		EffectiveConfig: eff,
		Probe:           prRes,
		Projection:      proj,
		DeliverySlug:    "release-v1.0.0",
	})
	if err != nil {
		t.Fatalf("Evaluate Post-Publish R_sync failed: %v", err)
	}
	// #117 proof: PublishedCommit recovered from local tag, pure archive R_sync skips verify/cr/fa (0ms),
	// NEVER returns to consolidate or publish, goes straight to StageMerge (local mode)!
	if plan.Release == nil || plan.Release.PublishedCommit != rCommit {
		t.Fatalf("Release meta not recovered from local tag: %+v", plan.Release)
	}
	if plan.Verify.Status != GateEmpty || plan.CodeReview.Status != GateEmpty || plan.NextStage != StageMerge {
		t.Fatalf("Post-Publish pure archive R_sync = %+v, want verify=empty cr=empty next_stage=merge", plan)
	}

	// 5) Confirmed RemoteLanding after publish -> StageCloseOut (zero reruns).
	planMerged, err := Evaluate(context.Background(), Input{
		Mode:            ModeAdvance,
		Repo:            repo,
		EffectiveConfig: eff,
		Probe:           prRes,
		Projection:      proj,
		DeliverySlug:    "release-v1.0.0",
		RemoteLanding:   &pr.LandingState{Merged: true},
	})
	if err != nil || planMerged.NextStage != StageCloseOut {
		t.Fatalf("planMerged = %+v err=%v, want StageCloseOut", planMerged, err)
	}

	// 6) Diverge HEAD from R (reset --hard to v4, dropping R from ancestry) -> ERR_RELEASE_IMMUTABLE!
	savedRSync := runGitRt(t, repoDir, "rev-parse", "HEAD")
	runGitRt(t, repoDir, "reset", "--hard", "v4")
	repo, eff, prRes, proj = probeForRoute(t, repoDir)
	_, err = Evaluate(context.Background(), Input{
		Mode:            ModeAdvance,
		Repo:            repo,
		EffectiveConfig: eff,
		Probe:           prRes,
		Projection:      proj,
		DeliverySlug:    "release-v1.0.0",
	})
	testutil.AssertErrCode(t, err, release.ErrReleaseImmutable)

	// ModeStatus surfaces published_commit_diverged warning instead of crashing.
	stPlan, err := Evaluate(context.Background(), Input{
		Mode:            ModeStatus,
		Repo:            repo,
		EffectiveConfig: eff,
		Probe:           prRes,
		Projection:      proj,
		DeliverySlug:    "release-v1.0.0",
	})
	if err != nil || stPlan.BlockReason != "published_commit_diverged" {
		t.Fatalf("ModeStatus diverged = %+v err=%v, want BlockReason=published_commit_diverged", stPlan, err)
	}

	// Restore R ancestry -> resumes cleanly!
	runGitRt(t, repoDir, "reset", "--hard", savedRSync)
	// Modify business code on R_sync -> triggers incremental verify + cr!
	writeRtFile(t, repoDir, "pkg/app/app.go", "package app\nfunc V() int { return 3 }\n")
	runGitRt(t, repoDir, "add", ".")
	runGitRt(t, repoDir, "commit", "-m", "fix: resolve code conflict in R_sync")
	repo, eff, prRes, proj = probeForRoute(t, repoDir)
	planBiz, err := Evaluate(context.Background(), Input{
		Mode:            ModeAdvance,
		Repo:            repo,
		EffectiveConfig: eff,
		Probe:           prRes,
		Projection:      proj,
		DeliverySlug:    "release-v1.0.0",
	})
	if err != nil {
		t.Fatalf("Evaluate business-code R_sync failed: %v", err)
	}
	if planBiz.NextStage != StageVerify || planBiz.Verify.Status == GateEmpty {
		t.Fatalf("business-code R_sync must trigger incremental verify, got %+v", planBiz)
	}

	// 7) Unfinished MERGE_HEAD on Post-Publish release -> ERR_MERGE_CONFLICT (restored cleanly after removal).
	mergeHeadPath := filepath.Join(repo.GitDir, "MERGE_HEAD")
	if err := os.WriteFile(mergeHeadPath, []byte(rCommit+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = Evaluate(context.Background(), Input{
		Mode:            ModeAdvance,
		Repo:            repo,
		EffectiveConfig: eff,
		Probe:           prRes,
		Projection:      proj,
		DeliverySlug:    "release-v1.0.0",
	})
	testutil.AssertErrCode(t, err, errcode.ErrMergeConflict)
	_ = os.Remove(mergeHeadPath)
}

func TestReleaseRouteSection5KeyBranches(t *testing.T) {
	t.Parallel()
	repoDir := t.TempDir()
	runGitRt(t, repoDir, "init", "-b", "v4")
	runGitRt(t, repoDir, "config", "--local", "user.name", "MDF Test")
	runGitRt(t, repoDir, "config", "--local", "user.email", "mdf@example.com")

	cfgYAML := `trunk: v4
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  app:
    path: pkg/app
    test_cmd: "sh -c 'true'"
    docs:
      - docs/system/app.md
`
	writeRtFile(t, repoDir, ".mdf/config.yaml", cfgYAML)
	writeRtFile(t, repoDir, "pkg/app/app.go", "package app\nfunc V() int { return 1 }\n")
	writeRtFile(t, repoDir, "docs/system/app.md", "# app\n\nTracks [app.go](../../pkg/app/app.go).\n")
	runGitRt(t, repoDir, "add", ".")
	runGitRt(t, repoDir, "commit", "-m", "feat: init")
	c0 := runGitRt(t, repoDir, "rev-parse", "HEAD")

	runGitRt(t, repoDir, "checkout", "-b", "release/v1.0.0")
	writeRtFile(t, repoDir, "CHANGELOG.md", "# Changelog\n\n## [v1.0.0] - 2026-12-26\n\n### Added\n\n- Initial release\n")
	runGitRt(t, repoDir, "add", ".")
	runGitRt(t, repoDir, "commit", "-m", "chore(release): consolidate v1.0.0")
	rBase := runGitRt(t, repoDir, "rev-parse", "HEAD")

	repo, eff, prRes, proj := probeForRoute(t, repoDir)
	const slug = "release-v1.0.0"

	// 1) cutpoint_diverged: set CutpointOID to an unrelated commit not in HEAD's ancestry.
	runGitRt(t, repoDir, "checkout", "-b", "unrelated", c0)
	writeRtFile(t, repoDir, "other.txt", "x\n")
	runGitRt(t, repoDir, "add", ".")
	runGitRt(t, repoDir, "commit", "-m", "chore: unrelated")
	unrelatedOID := runGitRt(t, repoDir, "rev-parse", "HEAD")
	runGitRt(t, repoDir, "checkout", "release/v1.0.0")

	if _, err := release.WriteMeta(repo.CommonDir, slug, release.ReleaseMeta{
		Version: "1.0.0", TargetRef: "v4", CutpointOID: unrelatedOID,
	}); err != nil {
		t.Fatal(err)
	}
	stDiv, err := Evaluate(context.Background(), Input{
		Mode: ModeStatus, Repo: repo, EffectiveConfig: eff, Probe: prRes, Projection: proj, DeliverySlug: slug,
	})
	if err != nil || stDiv.BlockReason != "cutpoint_diverged" || stDiv.NextStage != StageConsolidate {
		t.Fatalf("ModeStatus cutpoint_diverged = %+v err=%v", stDiv, err)
	}
	_, err = Evaluate(context.Background(), Input{
		Mode: ModeAdvance, Repo: repo, EffectiveConfig: eff, Probe: prRes, Projection: proj, DeliverySlug: slug,
	})
	testutil.AssertErrCode(t, err, release.ErrReleaseInvalid)

	// Restore valid CutpointOID = c0.
	if _, err := release.WriteMeta(repo.CommonDir, slug, release.ReleaseMeta{
		Version: "1.0.0", TargetRef: "v4", CutpointOID: c0,
	}); err != nil {
		t.Fatal(err)
	}

	// 2) isReleaseConsolidated with release-notes.json: missing HTML, invalid HTML, valid HTML.
	notesJSON := `{"project":"Sample","audience":"Dev","title":"v1","subtitle":"sub","summary":"sum","groups":[{"id":"core","label":"Core","cards":[{"title":"Init","analogy":"a","before":"b","after":"c","tip":"t","hot":true,"entries":["Added#1"]}]}]}`
	writeRtFile(t, repoDir, "changes/1.0.0/release-notes.json", notesJSON)
	repo, eff, prRes, proj = probeForRoute(t, repoDir)
	pMissingHTML, err := Evaluate(context.Background(), Input{
		Mode: ModeAdvance, Repo: repo, EffectiveConfig: eff, Probe: prRes, Projection: proj, DeliverySlug: slug,
	})
	if err != nil || pMissingHTML.NextStage != StageConsolidate || pMissingHTML.BlockReason != "release_notes_required" {
		t.Fatalf("missing HTML = %+v err=%v, want release_notes_required", pMissingHTML, err)
	}

	writeRtFile(t, repoDir, "changes/1.0.0/release-notes-1.0.0.html", "<html><body>bad</body></html>")
	repo, eff, prRes, proj = probeForRoute(t, repoDir)
	pBadHTML, err := Evaluate(context.Background(), Input{
		Mode: ModeAdvance, Repo: repo, EffectiveConfig: eff, Probe: prRes, Projection: proj, DeliverySlug: slug,
	})
	if err != nil || pBadHTML.NextStage != StageConsolidate || pBadHTML.BlockReason != "release_notes_invalid" {
		t.Fatalf("bad HTML = %+v err=%v, want release_notes_invalid", pBadHTML, err)
	}

	_ = os.Remove(filepath.Join(repoDir, "changes/1.0.0/release-notes-1.0.0.html"))
	_ = os.Remove(filepath.Join(repoDir, "changes/1.0.0/release-notes.json"))
	// Re-generate valid HTML via Reconcile and commit it cleanly.
	writeRtFile(t, repoDir, "changes/1.0.0/release-notes.json", notesJSON)
	if _, err := release.Reconcile(release.ReconcileOptions{
		RepoRoot: repoDir, CommonDir: repo.CommonDir, Branch: "release/v1.0.0",
		TargetRef: "v4", Slug: slug, Version: "1.0.0", Date: "2026-12-26",
	}); err != nil {
		t.Fatalf("Reconcile with notesJSON failed: %v", err)
	}
	runGitRt(t, repoDir, "add", ".")
	runGitRt(t, repoDir, "commit", "-m", "docs(release): add release notes html")

	// 3) ModeGateH before verify --full -> head_gate_unclosed (StageVerify).
	repo, eff, prRes, proj = probeForRoute(t, repoDir)
	pHeadBlocked, err := Evaluate(context.Background(), Input{
		Mode: ModeGateH, Repo: repo, EffectiveConfig: eff, Probe: prRes, Projection: proj, DeliverySlug: slug,
	})
	if err != nil || pHeadBlocked.NextStage != StageVerify || pHeadBlocked.BlockReason != "head_gate_unclosed" {
		t.Fatalf("ModeGateH before verify = %+v err=%v, want head_gate_unclosed", pHeadBlocked, err)
	}

	// Run verify --full on HEAD -> ModeGateH succeeds to StagePublish with BlockReason=release_not_published!
	if _, err := verify.Run(context.Background(), verify.Options{
		Repo: repo, EffectiveConfig: eff, Probe: prRes, Candidate: verify.CandidateHead, Full: true,
	}); err != nil {
		t.Fatalf("verify --full failed: %v", err)
	}
	pGateH, err := Evaluate(context.Background(), Input{
		Mode: ModeGateH, Repo: repo, EffectiveConfig: eff, Probe: prRes, Projection: proj, DeliverySlug: slug,
	})
	if err != nil || pGateH.NextStage != StagePublish || pGateH.BlockReason != "release_not_published" {
		t.Fatalf("ModeGateH ready = %+v err=%v, want StagePublish/release_not_published", pGateH, err)
	}

	// 4) Uncommitted release changes (W != H) after H gates pass -> uncommitted_release_changes.
	writeRtFile(t, repoDir, "docs/system/app.md", "# app\n\nTracks [app.go](../../pkg/app/app.go) (uncommitted edit).\n")
	repo, eff, prRes, proj = probeForRoute(t, repoDir)
	pUncomm, err := Evaluate(context.Background(), Input{
		Mode: ModeGateH, Repo: repo, EffectiveConfig: eff, Probe: prRes, Projection: proj, DeliverySlug: slug,
	})
	if err != nil || pUncomm.NextStage != StageCheck || pUncomm.BlockReason != "uncommitted_release_changes" || pUncomm.NextAction != "commit_verified_changes" {
		t.Fatalf("ModeGateH uncommitted = %+v err=%v, want uncommitted_release_changes", pUncomm, err)
	}

	// 5) Pre-Publish ModeFull check failure (broken doc link in HEAD) -> check_failed, then !sudo skip reaches StagePublish!
	writeRtFile(t, repoDir, "docs/system/app.md", "# app\n\nBroken [missing.go](../../pkg/app/missing.go).\n")
	runGitRt(t, repoDir, "add", "docs/system/app.md")
	runGitRt(t, repoDir, "commit", "-m", "docs: introduce broken link for ModeFull check test")
	brokenHead := runGitRt(t, repoDir, "rev-parse", "HEAD")
	repo, eff, prRes, proj = probeForRoute(t, repoDir)
	// Satisfy verify --full on the new commit (fact/cr are unaffected or let's verify).
	if _, err := verify.Run(context.Background(), verify.Options{
		Repo: repo, EffectiveConfig: eff, Probe: prRes, Candidate: verify.CandidateHead, Full: true,
	}); err != nil {
		t.Fatalf("verify --full on brokenHead failed: %v", err)
	}
	pChkFail, err := Evaluate(context.Background(), Input{
		Mode: ModeGateH, Repo: repo, EffectiveConfig: eff, Probe: prRes, Projection: proj, DeliverySlug: slug,
	})
	if err != nil {
		t.Fatalf("Evaluate ModeFull check fail err=%v", err)
	}
	if pChkFail.NextStage == StageFact {
		// Record fact pass or skip so we reach ModeFull check cleanly.
		if _, sErr := RecordSkip(repo.CommonDir, slug, StageFact, pChkFail.Fact.Digest, "test check reach", nil); sErr != nil {
			t.Fatal(sErr)
		}
		pChkFail, err = Evaluate(context.Background(), Input{
			Mode: ModeGateH, Repo: repo, EffectiveConfig: eff, Probe: prRes, Projection: proj, DeliverySlug: slug,
		})
		if err != nil {
			t.Fatalf("Evaluate ModeFull check fail after fact skip err=%v", err)
		}
	}
	if pChkFail.NextStage != StageCheck || pChkFail.BlockReason != "check_failed" || pChkFail.Check.Status != GateBlocked {
		t.Fatalf("ModeFull check fail = %+v, want StageCheck/check_failed", pChkFail)
	}
	// Record !sudo skip on StageCheck for brokenHead -> GateSkipped -> StagePublish!
	if _, err := RecordSkip(repo.CommonDir, slug, StageCheck, brokenHead, "emergency override", nil); err != nil {
		t.Fatal(err)
	}
	pChkSkip, err := Evaluate(context.Background(), Input{
		Mode: ModeGateH, Repo: repo, EffectiveConfig: eff, Probe: prRes, Projection: proj, DeliverySlug: slug,
	})
	if err != nil || pChkSkip.NextStage != StagePublish || pChkSkip.Check.Status != GateSkipped {
		t.Fatalf("ModeFull check skipped = %+v err=%v, want StagePublish/GateSkipped", pChkSkip, err)
	}
	_ = rBase
}
