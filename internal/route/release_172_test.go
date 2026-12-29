package route

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/release"
	"github.com/no7mks/mdf/internal/verify"
)

func TestReleaseRouteIssue172ThresholdManualAndPostPublish(t *testing.T) {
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
verification:
  release:
    manual:
      - tests/playbooks/rel.md
modules:
  app:
    path: pkg/app
    test_cmd: "sh scripts/run.sh $MDF_COVERAGE_OUT"
    coverage_targets:
      lines: 80
    release:
      coverage_targets:
        lines: 90
    docs:
      - docs/system/app.md
`
	writeRtFile(t, repoDir, ".mdf/config.yaml", cfgYAML)
	writeRtFile(t, repoDir, "pkg/app/app.go", "package app\nfunc V() int { return 1 }\n")
	writeRtFile(t, repoDir, "docs/system/app.md", "# app\n\nTracks [app.go](../../pkg/app/app.go).\n")
	writeRtFile(t, repoDir, "tests/playbooks/rel.md", "---\nsuites: [release]\n---\n\nCheck billing.\n")
	writeRtFile(t, repoDir, "scripts/run.sh", "#!/bin/sh\nexit 0\n")
	// Add CHANGELOG section (HTML alone never counts as manual confirmation).
	writeRtFile(t, repoDir, "CHANGELOG.md", "# Changelog\n\n## [1.1.0] - 2026-12-29\n\n### Added\n\n- release item\n")
	runGitRt(t, repoDir, "add", ".")
	runGitRt(t, repoDir, "commit", "-m", "feat: init")
	c0 := runGitRt(t, repoDir, "rev-parse", "HEAD")

	runGitRt(t, repoDir, "checkout", "-b", "release/v1.1.0")
	writeRtFile(t, repoDir, "changes/1.1.0/note.md", "---\ncategory: Added\n---\n\n- release item\n")
	runGitRt(t, repoDir, "add", ".")
	runGitRt(t, repoDir, "commit", "-m", "chore: prepare release")
	r1 := runGitRt(t, repoDir, "rev-parse", "HEAD")

	repo, eff, prRes, proj := probeForRoute(t, repoDir)
	slug := "release-v1.1.0"
	if _, err := release.WriteMeta(repo.CommonDir, slug, release.ReleaseMeta{
		Version:     "1.1.0",
		TargetRef:   "v4",
		CutpointOID: c0,
	}); err != nil {
		t.Fatal(err)
	}

	// 1) Daily verify passes 85% >= 80%, yet release route blocks at StageVerify (85% < 90%)!
	covPct := 85
	runner := &mockVerifyRunner{fn: func(ctx context.Context, spec verify.CommandSpec) (verify.CommandResult, error) {
		for _, kv := range spec.Env {
			if strings.HasPrefix(kv, "MDF_COVERAGE_OUT=") {
				p := strings.TrimPrefix(kv, "MDF_COVERAGE_OUT=")
				_ = os.WriteFile(p, []byte(`{"metrics":{"lines":{"covered":`+itoa(covPct)+`,"total":100}}}`), 0o600)
			}
		}
		return verify.CommandResult{ExitCode: 0}, nil
	}}
	if _, err := verify.Run(context.Background(), verify.Options{
		Repo: repo, EffectiveConfig: eff, Probe: prRes, Runner: runner,
	}); err != nil {
		t.Fatalf("daily verify 85%% vs 80%% failed: %v", err)
	}
	plan1, err := Evaluate(context.Background(), Input{
		Mode: ModeAdvance, Repo: repo, EffectiveConfig: eff, Probe: prRes, Projection: proj, DeliverySlug: slug,
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan1.NextStage != StageVerify || plan1.NextAction != "run_verify_release" {
		t.Fatalf("expected release route to block at StageVerify/run_verify_release on 85%% < 90%%, got %+v", plan1)
	}

	// 2) Raise coverage to 92% -> auto verify passes, yet unconfirmed manual item blocks StagePublish!
	covPct = 92
	if _, err := verify.Run(context.Background(), verify.Options{
		Repo: repo, EffectiveConfig: eff, Probe: prRes, Candidate: verify.CandidateHead, Release: true, NoCache: true, Runner: runner,
	}); err != nil {
		t.Fatalf("auto release verify 92%% failed: %v", err)
	}
	plan2, err := Evaluate(context.Background(), Input{
		Mode: ModeGateH, Repo: repo, EffectiveConfig: eff, Probe: prRes, Projection: proj, DeliverySlug: slug,
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan2.NextStage != StagePublish || plan2.BlockReason != "release_manual_unconfirmed" ||
		plan2.Release == nil || plan2.Release.ManualConfirmed ||
		plan2.Release.ManualConfirmationCommand != "mdf verify --release --confirm-manual" ||
		plan2.DispatchHint == nil || len(plan2.DispatchHint.Scope) != 1 {
		t.Fatalf("expected release_manual_unconfirmed with followup command & hint, got %+v", plan2)
	}

	// 3) Confirm manual on R1 -> ready to publish!
	if _, err := verify.Run(context.Background(), verify.Options{
		Repo: repo, EffectiveConfig: eff, Probe: prRes, Candidate: verify.CandidateHead, Release: true, ConfirmManual: true, Runner: runner,
	}); err != nil {
		t.Fatalf("confirm-manual on R1 failed: %v", err)
	}
	plan3, err := Evaluate(context.Background(), Input{
		Mode: ModeGateH, Repo: repo, EffectiveConfig: eff, Probe: prRes, Projection: proj, DeliverySlug: slug,
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan3.NextStage != StagePublish || plan3.NextAction != "publish_release" || !plan3.Release.ManualConfirmed {
		t.Fatalf("expected publish_release after manual confirm, got %+v", plan3)
	}

	// 4) New commit R2 invalidates manual confirmation!
	writeRtFile(t, repoDir, "changes/1.1.0/note2.md", "---\ncategory: Added\n---\n\n- extra note\n")
	runGitRt(t, repoDir, "add", ".")
	runGitRt(t, repoDir, "commit", "-m", "docs: add note")
	repo2, eff2, prRes2, proj2 := probeForRoute(t, repoDir)
	if _, err := verify.Run(context.Background(), verify.Options{
		Repo: repo2, EffectiveConfig: eff2, Probe: prRes2, Candidate: verify.CandidateHead, Release: true, Runner: runner,
	}); err != nil {
		t.Fatalf("auto release verify on R2 failed: %v", err)
	}
	plan4, err := Evaluate(context.Background(), Input{
		Mode: ModeGateH, Repo: repo2, EffectiveConfig: eff2, Probe: prRes2, Projection: proj2, DeliverySlug: slug,
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan4.BlockReason != "release_manual_unconfirmed" || plan4.Release.ManualConfirmed {
		t.Fatalf("new commit R2 must invalidate manual confirmation, got %+v", plan4)
	}

	// 5) Post-publish R_sync (PublishedCommit locked = r1) stays on normal incremental path (EmptyScope, no --release rerun)!
	if _, err := release.WriteMeta(repo.CommonDir, slug, release.ReleaseMeta{
		Version:         "1.1.0",
		TargetRef:       "v4",
		CutpointOID:     c0,
		PublishedCommit: r1,
	}); err != nil {
		t.Fatal(err)
	}
	plan5, err := Evaluate(context.Background(), Input{
		Mode: ModeAdvance, Repo: repo2, EffectiveConfig: eff2, Probe: prRes2, Projection: proj2, DeliverySlug: slug,
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan5.Verify.Status != GateEmpty {
		t.Fatalf("post-publish pure archive R_sync should have empty verify gate, got %+v", plan5.Verify)
	}
}

type mockVerifyRunner struct {
	fn func(context.Context, verify.CommandSpec) (verify.CommandResult, error)
}

func (m *mockVerifyRunner) Run(ctx context.Context, spec verify.CommandSpec) (verify.CommandResult, error) {
	return m.fn(ctx, spec)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
