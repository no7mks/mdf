package review_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/review"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/store"
	"github.com/no7mks/mdf/internal/testutil"
)

func runGit(t *testing.T, dir string, args ...string) string {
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

func writeFile(t *testing.T, root, rel, body string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func probeAndOpts(t *testing.T, repoDir, slug string, cand review.Candidate) review.Options {
	t.Helper()
	repo, err := gitprobe.DiscoverRepo(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	eff, err := config.LoadEffective(repo.Root, config.Overrides{TargetRef: "v4"})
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
	bCfg, bOK := pr.HistoryBlobs["B:.mdf/config.yaml"]
	hCfg, hOK := pr.HistoryBlobs["H:.mdf/config.yaml"]
	proj := scope.Project(scope.ProjectInput{
		RepoRoot:         repo.Root,
		Config:           eff.Repo,
		BaseConfigBytes:  bCfg,
		BaseConfigExists: bOK,
		HeadConfigBytes:  hCfg,
		HeadConfigExists: hOK,
		Probe:            pr,
	})
	return review.Options{
		Repo:            repo,
		EffectiveConfig: eff,
		Probe:           pr,
		Projection:      proj,
		DeliverySlug:    slug,
		Candidate:       cand,
	}
}

func TestGitCRHardIsolationAndIncrementalOrthogonality(t *testing.T) {
	t.Parallel()
	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "branch", "-M", "v4")

	cfgYAML := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
contracts:
  - pkg/sdk/contract.yaml
review_rules:
  - docs/review/rules.md
  - pkg/billing/rules.md
modules:
  sdk:
    path: pkg/sdk
  client:
    path: pkg/client
    depends_on:
      - sdk
  billing:
    path: pkg/billing
`
	writeFile(t, repo, ".mdf/config.yaml", cfgYAML)
	writeFile(t, repo, "pkg/sdk/contract.yaml", "version: 1\n")
	writeFile(t, repo, "pkg/sdk/sdk.go", "package sdk\nfunc V() int { return 1 }\n")
	writeFile(t, repo, "pkg/client/client.go", "package client\nfunc C() int { return 1 }\n")
	for i := 0; i < 25; i++ {
		writeFile(t, repo, fmt.Sprintf("pkg/billing/b%02d.go", i), fmt.Sprintf("package billing\nfunc B%02d() int { return %d }\n", i, i))
	}
	writeFile(t, repo, "docs/review/rules.md", "# Global Review Rules v1\n")
	writeFile(t, repo, "pkg/billing/rules.md", "# Billing Rules v1\n")
	writeFile(t, repo, "AGENTS.md", "# Agents v1\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "chore: seed baseline")

	// 1) Isolated docs / AGENTS.md / CHANGELOG / changes / .agents/skills/mdf -> 0ms noop_empty_scope, zero store write.
	runGit(t, repo, "checkout", "-b", "feat/docs-only")
	writeFile(t, repo, "AGENTS.md", "# Agents v2\n")
	writeFile(t, repo, "pkg/client/AGENTS.md", "# Sub Agents\n")
	writeFile(t, repo, "docs/system/note.md", "# doc note\n")
	writeFile(t, repo, "CHANGELOG.md", "# Changelog\n")
	writeFile(t, repo, "changes/note.md", "frag\n")
	writeFile(t, repo, ".agents/skills/mdf/SKILL.md", "thin entry\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "docs: isolated only")

	opts := probeAndOpts(t, repo, "feat-docs-only", review.CandidateWorktree)
	rep, hint, err := review.Run(context.Background(), opts)
	if err != nil || !rep.EmptyScope || !rep.PassGate || rep.Action != "noop_empty_scope" || hint != nil {
		t.Fatalf("isolated docs should noop_empty_scope: rep=%+v hint=%+v err=%v", rep, hint, err)
	}
	if exists, _, _ := store.StatSlug(opts.Repo.CommonDir, "feat-docs-only"); exists {
		t.Fatalf("noop_empty_scope must not create <slug>.json")
	}

	// 2) Feature branch with 26 files (1 client + 25 billing) -> review & record -> fu docs stays already_reviewed.
	runGit(t, repo, "checkout", "v4")
	runGit(t, repo, "checkout", "-b", "feat/ortho")
	writeFile(t, repo, "pkg/client/client.go", "package client\nfunc C() int { return 2 }\n")
	for i := 0; i < 25; i++ {
		writeFile(t, repo, fmt.Sprintf("pkg/billing/b%02d.go", i), fmt.Sprintf("package billing\nfunc B%02d() int { return %d }\n", i, 100+i))
	}
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "feat: 26 files")

	opts = probeAndOpts(t, repo, "feat-ortho", review.CandidateWorktree)
	rep1, _, err := review.Run(context.Background(), opts)
	if err != nil || rep1.ChangedCount != 26 {
		t.Fatalf("initial pack failed: count=%d err=%v", rep1.ChangedCount, err)
	}
	if _, _, err := review.Record(context.Background(), opts, review.RecordInput{CodeDigest: rep1.CodeDigest}); err != nil {
		t.Fatalf("initial record failed: %v", err)
	}

	// fu modifies ordinary docs/ -> already_reviewed!
	writeFile(t, repo, "docs/system/client.md", "# Updated doc\n")
	opts = probeAndOpts(t, repo, "feat-ortho", review.CandidateWorktree)
	repDoc, hintDoc, err := review.Run(context.Background(), opts)
	if err != nil || repDoc.Action != "already_reviewed" || !repDoc.PassGate || hintDoc != nil {
		t.Fatalf("docs update should stay already_reviewed: rep=%+v hint=%+v err=%v", repDoc, hintDoc, err)
	}

	// 3) Upstream v4 modifies pkg/client/client.go (conflict -> --ours) AND pkg/sdk/contract.yaml (upstream contract)
	// plus an unrelated file pkg/sdk/sdk.go; merge v4 with --ours on client.go!
	runGit(t, repo, "checkout", "v4")
	writeFile(t, repo, "pkg/client/client.go", "package client\nfunc C() int { return 999 }\n")
	writeFile(t, repo, "pkg/sdk/contract.yaml", "version: 2\n")
	writeFile(t, repo, "pkg/sdk/sdk.go", "package sdk\nfunc V() int { return 2 }\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "feat: upstream conflict and sdk contract")

	runGit(t, repo, "checkout", "feat/ortho")
	// Perform merge allowing conflict, then resolve with --ours on pkg/client/client.go.
	mergeCmd := exec.Command("git", "merge", "--no-ff", "v4")
	mergeCmd.Dir = repo
	mergeCmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	_ = mergeCmd.Run() // expected exit 1 due to conflict on pkg/client/client.go
	runGit(t, repo, "checkout", "--ours", "pkg/client/client.go")
	runGit(t, repo, "add", "pkg/client/client.go")
	runGit(t, repo, "commit", "-m", "chore: merge v4 keeping ours on client.go")

	opts = probeAndOpts(t, repo, "feat-ortho", review.CandidateWorktree)
	repMerge, _, err := review.Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("post-merge pack failed: %v", err)
	}
	if repMerge.Action != "review_required" || repMerge.ChangedCount != 1 || repMerge.Changed[0].Path != "pkg/client/client.go" || repMerge.Changed[0].Reason != "base_blob_changed" {
		t.Fatalf("expected only client.go base_blob_changed, got changed=%+v ref=%+v unchanged=%d", repMerge.Changed, repMerge.Reference, repMerge.UnchangedCount)
	}
	if repMerge.UnchangedCount != 25 || len(repMerge.Groups) != 1 {
		t.Errorf("expected 25 billing unchanged and 1 group, got unchanged=%d groups=%d", repMerge.UnchangedCount, len(repMerge.Groups))
	}
	if _, _, err := review.Record(context.Background(), opts, review.RecordInput{CodeDigest: repMerge.CodeDigest}); err != nil {
		t.Fatalf("record after merge failed: %v", err)
	}

	// 4) Local review_rules (pkg/billing/rules.md) change triggers only billing subset;
	// global review_rules (docs/review/rules.md) triggers all P_our; deleting rule triggers tombstone.
	writeFile(t, repo, "pkg/billing/rules.md", "# Billing Rules v2\n")
	opts = probeAndOpts(t, repo, "feat-ortho", review.CandidateWorktree)
	repLocalRule, _, err := review.Run(context.Background(), opts)
	if err != nil || repLocalRule.Action != "review_required" || len(repLocalRule.ReviewRuleDiffs) == 0 {
		t.Fatalf("local review_rules should trigger billing subset: rep=%+v err=%v", repLocalRule, err)
	}
	for _, ch := range repLocalRule.Changed {
		if ch.Path == "pkg/client/client.go" {
			t.Errorf("local billing rule should not trigger client.go re-review")
		}
	}

	// Restore local rule and modify global rule -> triggers all 26.
	runGit(t, repo, "checkout", "--", "pkg/billing/rules.md")
	writeFile(t, repo, "docs/review/rules.md", "# Global Review Rules v2\n")
	opts = probeAndOpts(t, repo, "feat-ortho", review.CandidateWorktree)
	repGlobalRule, _, err := review.Run(context.Background(), opts)
	if err != nil || repGlobalRule.ChangedCount != 26 || len(repGlobalRule.ReviewRuleDiffs) != 1 {
		t.Fatalf("global review_rules should trigger all 26 files: count=%d ruleDiffs=%d err=%v", repGlobalRule.ChangedCount, len(repGlobalRule.ReviewRuleDiffs), err)
	}

	// 5) CandidateHead must remain 100% isolated from dirty W config & dirty W review_rules!
	optsHead := probeAndOpts(t, repo, "feat-ortho", review.CandidateHead)
	repHead, _, err := review.Run(context.Background(), optsHead)
	if err != nil || repHead.Action != "already_reviewed" {
		t.Fatalf("CandidateHead must ignore dirty W review_rules and remain already_reviewed: rep=%+v err=%v", repHead, err)
	}
}

func TestGitCRDirtySnapshotAndReworkMatrix(t *testing.T) {
	t.Parallel()
	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "branch", "-M", "v4")
	writeFile(t, repo, ".mdf/config.yaml", "trunk: v4\nmodules:\n  app:\n    path: pkg/app\n")
	writeFile(t, repo, "pkg/app/a.go", "package app\nfunc A() int { return 1 }\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "chore: base")

	runGit(t, repo, "checkout", "-b", "feat/rework")
	// Round 1 dirty modification -> writes cr-snapshot/<oid1> and record.
	writeFile(t, repo, "pkg/app/a.go", "package app\nfunc A() int { return 2 }\n")
	opts := probeAndOpts(t, repo, "feat-rework", review.CandidateWorktree)
	rep1, _, err := review.Run(context.Background(), opts)
	if err != nil || rep1.ChangedCount != 1 {
		t.Fatalf("round 1 pack failed: %+v %v", rep1, err)
	}
	if _, _, err := review.Record(context.Background(), opts, review.RecordInput{CodeDigest: rep1.CodeDigest}); err != nil {
		t.Fatalf("round 1 record failed: %v", err)
	}

	// Round 2 dirty modification -> must produce incremental_diff from cr-snapshot!
	writeFile(t, repo, "pkg/app/a.go", "package app\nfunc A() int { return 3 }\n")
	opts = probeAndOpts(t, repo, "feat-rework", review.CandidateWorktree)
	rep2, _, err := review.Run(context.Background(), opts)
	if err != nil || rep2.ChangedCount != 1 {
		t.Fatalf("round 2 pack failed: %+v %v", rep2, err)
	}
	if !strings.Contains(rep2.Changed[0].IncrementalDiff, "-func A() int { return 2 }") || !strings.Contains(rep2.Changed[0].IncrementalDiff, "+func A() int { return 3 }") {
		t.Errorf("expected round 2 incremental_diff from cr-snapshot, got %q", rep2.Changed[0].IncrementalDiff)
	}

	// C-CR3: corrupt <slug>.json and delete cr-snapshot -> Record(D2) rebuilds cleanly without error!
	_, storePath, _ := store.StatSlug(opts.Repo.CommonDir, "feat-rework")
	if err := os.WriteFile(storePath, []byte("{corrupted json"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.RemoveAll(filepath.Join(opts.Repo.CommonDir, "mdf", "deliveries", "feat-rework", "cr-snapshot"))
	recRebuilt, _, err := review.Record(context.Background(), opts, review.RecordInput{CodeDigest: rep2.CodeDigest})
	if err != nil || !recRebuilt.PassGate || !recRebuilt.Recorded {
		t.Fatalf("C-CR3 corrupted state recovery failed: rep=%+v err=%v", recRebuilt, err)
	}

	// C-CR4: commit + commit --amend (tree identical) -> already_reviewed + CheckGate passes!
	runGit(t, repo, "add", "pkg/app/a.go")
	runGit(t, repo, "commit", "-m", "feat: commit v3")
	runGit(t, repo, "commit", "--amend", "-m", "feat: amended commit message")
	opts = probeAndOpts(t, repo, "feat-rework", review.CandidateWorktree)
	repAmend, _, err := review.Run(context.Background(), opts)
	if err != nil || repAmend.Action != "already_reviewed" || !repAmend.PassGate {
		t.Fatalf("C-CR4 amend should stay already_reviewed: rep=%+v err=%v", repAmend, err)
	}
	if _, _, err := review.CheckGate(context.Background(), opts); err != nil {
		t.Fatalf("C-CR4 CheckGate after amend failed: %v", err)
	}

	// Concurrency smoke for -race: parallel Run + Record on same delivery slug.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = review.Run(context.Background(), opts)
			_, _, _ = review.CheckGate(context.Background(), opts)
		}()
	}
	wg.Wait()
}

func TestGitCRSubmoduleDirtyC5(t *testing.T) {
	t.Parallel()
	subSrc := testutil.InitTempGitRepo(t)
	writeFile(t, subSrc, "sub.txt", "v1\n")
	runGit(t, subSrc, "add", "sub.txt")
	runGit(t, subSrc, "commit", "-m", "init sub")

	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "branch", "-M", "v4")
	runGit(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", subSrc, "vendor/sub")
	runGit(t, repo, "commit", "-m", "add submodule")

	runGit(t, repo, "checkout", "-b", "feat/sub")
	// Make submodule dirty inside working tree.
	writeFile(t, filepath.Join(repo, "vendor", "sub"), "sub.txt", "dirty\n")

	opts := probeAndOpts(t, repo, "feat-sub", review.CandidateWorktree)
	rep, _, err := review.Run(context.Background(), opts)
	if err != nil || !rep.SubmoduleDirty || rep.PassGate {
		t.Fatalf("C-CR5 dirty submodule pack unexpected: rep=%+v err=%v", rep, err)
	}

	// Record P2 finding: saved, last_reviewed NOT written, returns ERR_REVIEW_BLOCKED.
	p2 := review.Finding{ID: "F-1", Status: review.FindingOpen, Severity: review.SeverityP2, Path: "vendor/sub", Summary: "dirty"}
	recRep, _, recErr := review.Record(context.Background(), opts, review.RecordInput{CodeDigest: rep.CodeDigest, Findings: []review.Finding{p2}})
	testutil.AssertErrCode(t, recErr, review.ErrReviewBlocked)
	if !recRep.Recorded || recRep.Reason != "submodule_dirty" {
		t.Fatalf("C-CR5 record unexpected: %+v", recRep)
	}

	// Clean submodule -> now EmptyScope -> CheckGate passes!
	runGit(t, filepath.Join(repo, "vendor", "sub"), "checkout", "--", "sub.txt")
	optsClean := probeAndOpts(t, repo, "feat-sub", review.CandidateWorktree)
	chkRep, _, err := review.CheckGate(context.Background(), optsClean)
	if err != nil || !chkRep.PassGate {
		t.Fatalf("C-CR5 clean submodule should pass: rep=%+v err=%v", chkRep, err)
	}
}

func TestGitCRCallCountConstantScale(t *testing.T) {
	runCount := func(dirs, filesPerDir int) int {
		repoDir := filepath.Join(t.TempDir(), fmt.Sprintf("synth-%dx%d", dirs, filesPerDir))
		testutil.BuildSynthRepo(t, repoDir, dirs, filesPerDir)
		// Dirty one existing file in tracked dir pkg/m001 so hash-object + cat-file both run.
		writeFile(t, repoDir, "pkg/m001/f001.go", "package m001\nfunc F001() int { return 777 }\n")
		counter := testutil.NewGitCallCounter(t)
		var calls []string
		counter.WithPATH(t, func() {
			opts := probeAndOpts(t, repoDir, "feat-synth", review.CandidateWorktree)
			opts.ReadOnly = true
			rep, _, err := review.Run(context.Background(), opts)
			if err != nil || rep.ChangedCount != 2 {
				t.Fatalf("Run(%dx%d) failed: count=%d err=%v", dirs, filesPerDir, rep.ChangedCount, err)
			}
			calls = counter.ReadAndReset()
		})
		return len(calls)
	}

	c100 := runCount(10, 10)
	c1000 := runCount(20, 50)
	if c100 != c1000 || c100 > 6 {
		t.Fatalf("git calls not constant O(1) <= 6: 100-files=%d 1000-files=%d", c100, c1000)
	}
}

func TestGitCRPartialWithdrawalPackGateAndRecovery(t *testing.T) {
	t.Parallel()
	cfgYAML := "trunk: v4\nmerge_mode: local\nsource_roots: [pkg]\nfact_roots: [docs/system]\nmodules:\n  a:\n    path: pkg/a\n  b:\n    path: pkg/b\n"

	for _, tc := range []struct {
		name       string
		secondPath string
		wantMod    string
	}{
		{name: "same_module", secondPath: "pkg/a/g.go", wantMod: "a"},
		{name: "cross_module", secondPath: "pkg/b/f.go", wantMod: "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := testutil.InitTempGitRepo(t)
			runGit(t, repo, "branch", "-M", "v4")
			writeFile(t, repo, ".mdf/config.yaml", cfgYAML)
			writeFile(t, repo, "pkg/a/f.go", "package a\n")
			writeFile(t, repo, "pkg/b/f.go", "package b\n")
			writeFile(t, repo, tc.secondPath, "package second\n")
			runGit(t, repo, "add", ".")
			runGit(t, repo, "commit", "-m", "chore: base")

			runGit(t, repo, "checkout", "-b", "feat/withdraw")
			writeFile(t, repo, "pkg/a/f.go", "package a\nvar A=1\n")
			writeFile(t, repo, tc.secondPath, "package second\nvar Helper=1\n")
			runGit(t, repo, "add", ".")
			runGit(t, repo, "commit", "-m", "feat: A and B")

			opts := probeAndOpts(t, repo, "feat-withdraw", review.CandidateWorktree)
			rep1, _, err := review.Run(context.Background(), opts)
			if err != nil || rep1.ChangedCount != 2 {
				t.Fatalf("round 1 pack failed: rep=%+v err=%v", rep1, err)
			}
			if _, _, err := review.Record(context.Background(), opts, review.RecordInput{CodeDigest: rep1.CodeDigest}); err != nil {
				t.Fatalf("round 1 record failed: %v", err)
			}

			// Withdraw A back to base B while keeping secondPath changed.
			writeFile(t, repo, "pkg/a/f.go", "package a\n")
			runGit(t, repo, "add", "pkg/a/f.go")
			runGit(t, repo, "commit", "-m", "revert: withdraw A")

			opts = probeAndOpts(t, repo, "feat-withdraw", review.CandidateWorktree)
			rep2, hint2, err := review.Run(context.Background(), opts)
			if err != nil {
				t.Fatalf("post-withdraw pack failed: %v", err)
			}
			if rep2.Action != "review_required" || rep2.PassGate || rep2.CodeDigest == rep1.CodeDigest {
				t.Fatalf("must require review on new digest without auto-approve: rep=%+v", rep2)
			}
			if rep2.ChangedCount != 1 || rep2.Changed[0].Path != tc.secondPath || rep2.Changed[0].Module != tc.wantMod || rep2.Changed[0].Reason != "scope_withdrawn" {
				t.Fatalf("expected remaining file in Changed with scope_withdrawn: %+v", rep2.Changed)
			}
			if rep2.DiffBytes <= 0 || !strings.Contains(rep2.Changed[0].Diff, "+var Helper=1") {
				t.Fatalf("expected non-empty current net diff, got bytes=%d diff=%q", rep2.DiffBytes, rep2.Changed[0].Diff)
			}
			if len(rep2.Groups) != 1 || len(rep2.Groups[0].Paths) != 1 || rep2.Groups[0].Paths[0] != tc.secondPath || rep2.Groups[0].DiffBytes != rep2.DiffBytes {
				t.Fatalf("unexpected groups after withdrawal: %+v", rep2.Groups)
			}
			if hint2 == nil || len(hint2.Scope) != 1 || hint2.Scope[0] != tc.secondPath {
				t.Fatalf("unexpected dispatch_hint scope: %+v", hint2)
			}

			// #103 paired negatives: CheckGate & stale Record(D1) must fail with ErrReviewBlocked and zero repo/.git side effects.
			before := testutil.SnapshotDir(t, repo)
			chkRep, _, chkErr := review.CheckGate(context.Background(), opts)
			testutil.AssertErrCode(t, chkErr, review.ErrReviewBlocked)
			if chkRep.PassGate || chkRep.Reason != "code_digest_mismatch" {
				t.Fatalf("CheckGate unexpected: %+v", chkRep)
			}
			staleRep, _, staleErr := review.Record(context.Background(), opts, review.RecordInput{CodeDigest: rep1.CodeDigest})
			testutil.AssertErrCode(t, staleErr, review.ErrReviewBlocked)
			if staleRep.Recorded || staleRep.ChangedCount != 1 || staleRep.Changed[0].Path != tc.secondPath || staleRep.DiffBytes <= 0 {
				t.Fatalf("stale Record drift pack must carry real net diff: %+v", staleRep)
			}
			testutil.AssertRepoUnchanged(t, repo, before)

			// In-place recovery: record D2 -> pass_gate=true, already_reviewed, CheckGate passes.
			rec2, _, err := review.Record(context.Background(), opts, review.RecordInput{CodeDigest: rep2.CodeDigest})
			if err != nil || !rec2.PassGate || !rec2.Recorded {
				t.Fatalf("record D2 failed: rep=%+v err=%v", rec2, err)
			}
			if repAgain, _, err := review.Run(context.Background(), opts); err != nil || repAgain.Action != "already_reviewed" || !repAgain.PassGate {
				t.Fatalf("post-recovery Run unexpected: rep=%+v err=%v", repAgain, err)
			}
			if chkOK, _, err := review.CheckGate(context.Background(), opts); err != nil || !chkOK.PassGate {
				t.Fatalf("post-recovery CheckGate failed: rep=%+v err=%v", chkOK, err)
			}

			// Subsequent edit preserves cand_blob_changed + incremental_diff; full withdrawal passes as noop_empty_scope.
			writeFile(t, repo, tc.secondPath, "package second\nvar Helper=2\n")
			optsEdit := probeAndOpts(t, repo, "feat-withdraw", review.CandidateWorktree)
			repEdit, _, err := review.Run(context.Background(), optsEdit)
			if err != nil || repEdit.ChangedCount != 1 || repEdit.Changed[0].Reason != "cand_blob_changed" || !strings.Contains(repEdit.Changed[0].IncrementalDiff, "+var Helper=2") {
				t.Fatalf("subsequent edit unexpected: rep=%+v err=%v", repEdit, err)
			}
			writeFile(t, repo, tc.secondPath, "package second\n")
			optsEmpty := probeAndOpts(t, repo, "feat-withdraw", review.CandidateWorktree)
			repEmpty, _, err := review.Run(context.Background(), optsEmpty)
			if err != nil || !repEmpty.EmptyScope || !repEmpty.PassGate || repEmpty.Action != "noop_empty_scope" {
				t.Fatalf("full withdrawal should noop_empty_scope: rep=%+v err=%v", repEmpty, err)
			}
		})
	}

	// Open blocking finding on withdrawn A must NOT be relaxed after withdrawing A.
	t.Run("blocking_open_finding_on_withdrawn_file", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGit(t, repo, "branch", "-M", "v4")
		writeFile(t, repo, ".mdf/config.yaml", cfgYAML)
		writeFile(t, repo, "pkg/a/f.go", "package a\n")
		writeFile(t, repo, "pkg/b/f.go", "package b\n")
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "chore: base")

		runGit(t, repo, "checkout", "-b", "feat/open-withdraw")
		writeFile(t, repo, "pkg/a/f.go", "package a\nvar A=1\n")
		writeFile(t, repo, "pkg/b/f.go", "package b\nvar B=1\n")
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "feat: A and B")

		opts := probeAndOpts(t, repo, "feat-open-withdraw", review.CandidateWorktree)
		rep1, _, err := review.Run(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		f1 := review.Finding{ID: "F-1", Status: review.FindingOpen, Severity: review.SeverityP1, Path: "pkg/a/f.go", Summary: "bug in A"}
		_, _, recErr := review.Record(context.Background(), opts, review.RecordInput{CodeDigest: rep1.CodeDigest, Findings: []review.Finding{f1}})
		testutil.AssertErrCode(t, recErr, review.ErrReviewBlocked)

		// Withdraw A: pack surfaces B's real net diff (never A), while blocking_open_count stays 1.
		writeFile(t, repo, "pkg/a/f.go", "package a\n")
		runGit(t, repo, "add", "pkg/a/f.go")
		runGit(t, repo, "commit", "-m", "revert: withdraw A")

		opts = probeAndOpts(t, repo, "feat-open-withdraw", review.CandidateWorktree)
		rep2, _, err := review.Run(context.Background(), opts)
		if err != nil || rep2.ChangedCount != 1 || rep2.Changed[0].Path != "pkg/b/f.go" || rep2.DiffBytes <= 0 || rep2.BlockingOpenCount != 1 {
			t.Fatalf("unexpected pack with open finding on withdrawn A: rep=%+v err=%v", rep2, err)
		}

		// Recording D2 without resolving F-1 remains blocked.
		recStillBlocked, _, err := review.Record(context.Background(), opts, review.RecordInput{CodeDigest: rep2.CodeDigest})
		testutil.AssertErrCode(t, err, review.ErrReviewBlocked)
		if recStillBlocked.PassGate || recStillBlocked.Reason != "blocking_findings" {
			t.Fatalf("must remain blocked on open finding: %+v", recStillBlocked)
		}

		// Resolving F-1 + recording D2 passes gate.
		f1.Status = review.FindingResolved
		recOK, _, err := review.Record(context.Background(), opts, review.RecordInput{CodeDigest: rep2.CodeDigest, Findings: []review.Finding{f1}})
		if err != nil || !recOK.PassGate {
			t.Fatalf("resolved recovery failed: rep=%+v err=%v", recOK, err)
		}
	})
}

func TestGitCRUpstreamLocalRuleAndInteractiveContractSymmetry(t *testing.T) {
	t.Parallel()
	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "branch", "-M", "v4")
	cfgYAML := `trunk: v4
merge_mode: local
source_roots:
  - pkg
contracts:
  - pkg/sdk/contract.yaml
review_rules:
  - ./pkg/billing/rules.md
  - ./docs//global_rules.md
modules:
  base:
    path: pkg/base
  sdk:
    path: pkg/sdk
    depends_on:
      - base
  other:
    path: pkg/other
  billing:
    path: pkg/billing
`
	writeFile(t, repo, ".mdf/config.yaml", cfgYAML)
	writeFile(t, repo, "pkg/base/base.go", "package base\nfunc V() int { return 1 }\n")
	writeFile(t, repo, "pkg/sdk/contract.yaml", "version: 1\n")
	writeFile(t, repo, "pkg/other/o.go", "package other\nfunc O() int { return 1 }\n")
	writeFile(t, repo, "pkg/billing/b.go", "package billing\nfunc B() int { return 1 }\n")
	writeFile(t, repo, "pkg/billing/rules.md", "# Billing v1\n")
	writeFile(t, repo, "docs/global_rules.md", "# Global v1\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "chore: seed baseline")

	runGit(t, repo, "checkout", "-b", "feat/base")
	writeFile(t, repo, "pkg/base/base.go", "package base\nfunc V() int { return 2 }\n")
	writeFile(t, repo, "pkg/other/o.go", "package other\nfunc O() int { return 2 }\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "feat: edit base and other")

	opts := probeAndOpts(t, repo, "feat-base", review.CandidateWorktree)
	rep1, _, err := review.Run(context.Background(), opts)
	if err != nil || rep1.ChangedCount != 2 {
		t.Fatalf("round 1 failed: rep=%+v err=%v", rep1, err)
	}
	if _, _, err := review.Record(context.Background(), opts, review.RecordInput{CodeDigest: rep1.CodeDigest}); err != nil {
		t.Fatalf("round 1 record failed: %v", err)
	}

	// Simulate an existing checkout with a digest from before module-local rule filtering.
	old := review.LoadReviewStateReadOnly(opts.Repo.CommonDir, opts.DeliverySlug)
	if old.Err != nil || old.State.LastReviewed == nil {
		t.Fatalf("load reviewed state: %+v", old)
	}
	old.State.LastReviewed.CodeDigest = "previous-digest"
	opts.PreloadedState = &old
	if rep, hint, err := review.Run(context.Background(), opts); err != nil || rep.PassGate || rep.ChangedCount != 2 || hint == nil || len(hint.Scope) != 2 {
		t.Fatalf("unexplained digest change must offer a usable net diff: rep=%+v hint=%+v err=%v", rep, hint, err)
	}

	// 1) Upstream edits unrelated billing-local review_rules -> code_digest stays stable (already_reviewed).
	runGit(t, repo, "checkout", "v4")
	writeFile(t, repo, "pkg/billing/rules.md", "# Billing v2\n")
	runGit(t, repo, "add", "pkg/billing/rules.md")
	runGit(t, repo, "commit", "-m", "docs(billing): local rule v2")
	runGit(t, repo, "checkout", "feat/base")
	runGit(t, repo, "merge", "--no-ff", "v4", "-m", "merge: billing local rule")

	opts = probeAndOpts(t, repo, "feat-base", review.CandidateWorktree)
	if rep, hint, err := review.Run(context.Background(), opts); err != nil || rep.Action != "already_reviewed" || rep.CodeDigest != rep1.CodeDigest || hint != nil {
		t.Fatalf("unrelated local review_rules must not invalidate code_digest: rep=%+v hint=%+v err=%v", rep, hint, err)
	}
	// Adding billing file with unchanged local rule must not emit spurious ReviewRuleDiffs.
	writeFile(t, repo, "pkg/billing/b.go", "package billing\nfunc B() int { return 2 }\n")
	if repAdd, _, err := review.Run(context.Background(), probeAndOpts(t, repo, "feat-base", review.CandidateWorktree)); err != nil || repAdd.ChangedCount != 1 || len(repAdd.ReviewRuleDiffs) != 0 {
		t.Fatalf("adding billing file with unchanged rule emitted spurious rule diffs: rep=%+v err=%v", repAdd, err)
	}
	runGit(t, repo, "checkout", "--", "pkg/billing/b.go")

	// 2) Upstream edits downstream sdk contract (sdk depends_on base) -> base surfaces as Reference, other stays Unchanged.
	runGit(t, repo, "checkout", "v4")
	writeFile(t, repo, "pkg/sdk/contract.yaml", "version: 2\n")
	runGit(t, repo, "add", "pkg/sdk/contract.yaml")
	runGit(t, repo, "commit", "-m", "feat(sdk): contract v2")
	runGit(t, repo, "checkout", "feat/base")
	runGit(t, repo, "merge", "--no-ff", "v4", "-m", "merge: sdk contract v2")

	opts = probeAndOpts(t, repo, "feat-base", review.CandidateWorktree)
	before := testutil.SnapshotDir(t, repo)
	_, chkHint, chkErr := review.CheckGate(context.Background(), opts)
	testutil.AssertErrCode(t, chkErr, review.ErrReviewBlocked)
	staleRep, staleHint, staleErr := review.Record(context.Background(), opts, review.RecordInput{CodeDigest: rep1.CodeDigest})
	testutil.AssertErrCode(t, staleErr, review.ErrReviewBlocked)
	testutil.AssertRepoUnchanged(t, repo, before)
	if chkHint == nil || len(chkHint.Scope) != 1 || chkHint.Scope[0] != "pkg/base/base.go" {
		t.Fatalf("CheckGate reference-only hint must fallback to base Reference path: hint=%+v", chkHint)
	}
	if staleRep.ReferenceCount != 1 || len(staleRep.Groups) != 1 || staleHint == nil || len(staleHint.Scope) != 1 || staleHint.Scope[0] != "pkg/base/base.go" {
		t.Fatalf("stale Record drift pack must surface base reference/group/hint: rep=%+v hint=%+v", staleRep, staleHint)
	}

	rep2, hint2, err := review.Run(context.Background(), opts)
	if err != nil || rep2.Action != "review_required" || rep2.ReferenceCount != 1 || rep2.Reference[0].Path != "pkg/base/base.go" || rep2.UnchangedCount != 1 || hint2 == nil || len(hint2.Scope) != 1 || hint2.Scope[0] != "pkg/base/base.go" {
		t.Fatalf("downstream contract change must surface only base as Reference: rep=%+v hint=%+v err=%v", rep2, hint2, err)
	}
	if strings.Join(chkHint.Rules, ",") != strings.Join(hint2.Rules, ",") {
		t.Fatalf("CheckGate reference-only rules %v != pack rules %v", chkHint.Rules, hint2.Rules)
	}
	if rec, _, err := review.Record(context.Background(), opts, review.RecordInput{CodeDigest: rep2.CodeDigest}); err != nil || !rec.PassGate {
		t.Fatalf("in-place recovery after contract v2 failed: rec=%+v err=%v", rec, err)
	}

	// 3) Contrast (#69 F2): upstream edits normalized global ./docs//global_rules.md -> invalidates both files & recovers.
	runGit(t, repo, "checkout", "v4")
	writeFile(t, repo, "docs/global_rules.md", "# Global v2\n")
	runGit(t, repo, "add", "docs/global_rules.md")
	runGit(t, repo, "commit", "-m", "docs: global rule v2")
	runGit(t, repo, "checkout", "feat/base")
	runGit(t, repo, "merge", "--no-ff", "v4", "-m", "merge: global rule v2")

	opts = probeAndOpts(t, repo, "feat-base", review.CandidateWorktree)
	beforeG := testutil.SnapshotDir(t, repo)
	_, _, chkErrG := review.CheckGate(context.Background(), opts)
	testutil.AssertErrCode(t, chkErrG, review.ErrReviewBlocked)
	testutil.AssertRepoUnchanged(t, repo, beforeG)
	repG, _, err := review.Run(context.Background(), opts)
	if err != nil || repG.ChangedCount != 2 || len(repG.ReviewRuleDiffs) != 1 {
		t.Fatalf("global rule change must re-review all P_our with rule diff: rep=%+v err=%v", repG, err)
	}
	if rec, _, err := review.Record(context.Background(), opts, review.RecordInput{CodeDigest: repG.CodeDigest}); err != nil || !rec.PassGate {
		t.Fatalf("recovery after global rule failed: rec=%+v err=%v", rec, err)
	}
}

func TestGitCRApplicableRulesHeadVsWorktreeAndIncremental(t *testing.T) {
	t.Parallel()
	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "branch", "-M", "v4")

	cfgYAML := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
design_rules:
  - docs/rules/design.md
review_rules:
  - docs/review/global.md
  - pkg/a/rules.md
  - pkg/b/rules.md
modules:
  a:
    path: pkg/a
  b:
    path: pkg/b
`
	writeFile(t, repo, ".mdf/config.yaml", cfgYAML)
	writeFile(t, repo, "docs/rules/design.md", "DESIGN_ONLY_V1\n")
	writeFile(t, repo, "docs/review/global.md", "RULE_IN_HEAD_V1\n")
	writeFile(t, repo, "pkg/a/rules.md", "PKG_A_RULE_V1\n")
	writeFile(t, repo, "pkg/b/rules.md", "PKG_B_RULE_V1\n")
	writeFile(t, repo, "pkg/a/a.go", "package a\nfunc A() int { return 1 }\n")
	writeFile(t, repo, "pkg/b/b.go", "package b\nfunc B() int { return 1 }\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "chore: baseline")

	runGit(t, repo, "checkout", "-b", "feat/rules-sync")
	// Round 1: modify only pkg/a/a.go and commit (H1).
	writeFile(t, repo, "pkg/a/a.go", "package a\nfunc A() int { return 2 }\n")
	runGit(t, repo, "add", "pkg/a/a.go")
	runGit(t, repo, "commit", "-m", "feat: update a")

	// Diverge worktree global rule from HEAD (W has RULE_IN_WT_V2, H has RULE_IN_HEAD_V1).
	writeFile(t, repo, "docs/review/global.md", "RULE_IN_WT_V2\n")
	headGlobalOID := runGit(t, repo, "rev-parse", "HEAD:docs/review/global.md")
	wtGlobalOID := runGit(t, repo, "hash-object", "docs/review/global.md")

	findRule := func(rules []review.ApplicableRule, p string) (review.ApplicableRule, bool) {
		for _, r := range rules {
			if r.Path == p {
				return r, true
			}
		}
		return review.ApplicableRule{}, false
	}

	// Round 1 HEAD view: must deliver global (H version) + pkg/a, NOT pkg/b, NOT design_rules.
	optsH1 := probeAndOpts(t, repo, "feat-rules-sync", review.CandidateHead)
	repH1, hintH1, err := review.Run(context.Background(), optsH1)
	if err != nil {
		t.Fatalf("round 1 head pack failed: %v", err)
	}
	if len(repH1.ReviewRuleDiffs) != 0 {
		t.Fatalf("round 1 should have empty ReviewRuleDiffs, got %+v", repH1.ReviewRuleDiffs)
	}
	if gr, ok := findRule(repH1.ReviewRules, "docs/review/global.md"); !ok || gr.Source != review.CandidateHead || gr.OID != headGlobalOID || strings.TrimSpace(gr.Content) != "RULE_IN_HEAD_V1" {
		t.Fatalf("round 1 HEAD global rule mismatch: found=%v rule=%+v wantOID=%s", ok, gr, headGlobalOID)
	}
	if _, ok := findRule(repH1.ReviewRules, "pkg/a/rules.md"); !ok {
		t.Fatalf("round 1 HEAD missing pkg/a/rules.md: %+v", repH1.ReviewRules)
	}
	if _, ok := findRule(repH1.ReviewRules, "pkg/b/rules.md"); ok {
		t.Fatalf("round 1 HEAD must exclude unrelated pkg/b/rules.md: %+v", repH1.ReviewRules)
	}
	if _, ok := findRule(repH1.ReviewRules, "docs/rules/design.md"); ok {
		t.Fatalf("design_rules must never enter CR ReviewRules: %+v", repH1.ReviewRules)
	}
	if hintH1 == nil || strings.Join(hintH1.Rules, ",") != "docs/review/global.md,pkg/a/rules.md" {
		t.Fatalf("round 1 HEAD hint.Rules = %+v", hintH1)
	}

	// CheckGate blocked delivers metadata-only rules (no Content), hint.Rules, and zero repo side effects.
	beforeChk := testutil.SnapshotDir(t, repo)
	chkRep, chkHint, chkErr := review.CheckGate(context.Background(), optsH1)
	testutil.AssertErrCode(t, chkErr, review.ErrReviewBlocked)
	testutil.AssertRepoUnchanged(t, repo, beforeChk)
	if chkHint == nil || strings.Join(chkHint.Rules, ",") != "docs/review/global.md,pkg/a/rules.md" {
		t.Fatalf("CheckGate hint.Rules mismatch: %+v", chkHint)
	}
	for _, r := range chkRep.ReviewRules {
		if r.Content != "" {
			t.Fatalf("CheckGate must not load rule body content, got %+v", r)
		}
	}

	// Round 1 Worktree view: must deliver W version matching W's code_digest.
	optsW1 := probeAndOpts(t, repo, "feat-rules-sync", review.CandidateWorktree)
	repW1, hintW1, err := review.Run(context.Background(), optsW1)
	if err != nil {
		t.Fatalf("round 1 worktree pack failed: %v", err)
	}
	if gr, ok := findRule(repW1.ReviewRules, "docs/review/global.md"); !ok || gr.Source != review.CandidateWorktree || gr.OID != wtGlobalOID || strings.TrimSpace(gr.Content) != "RULE_IN_WT_V2" {
		t.Fatalf("round 1 WT global rule mismatch: found=%v rule=%+v wantOID=%s", ok, gr, wtGlobalOID)
	}
	if repW1.CodeDigest == repH1.CodeDigest {
		t.Fatalf("HEAD and WT digests must differ when rule content differs")
	}
	if hintW1 == nil || strings.Join(hintW1.Rules, ",") != "docs/review/global.md,pkg/a/rules.md" {
		t.Fatalf("round 1 WT hint.Rules = %+v", hintW1)
	}

	// Record round 1 HEAD, then verify editing design_rules keeps BOTH H gate and W digest/rules isolated.
	if _, _, err := review.Record(context.Background(), optsH1, review.RecordInput{CodeDigest: repH1.CodeDigest}); err != nil {
		t.Fatalf("record round 1 HEAD failed: %v", err)
	}
	writeFile(t, repo, "docs/rules/design.md", "DESIGN_ONLY_V2\n")
	optsH1AfterDesign := probeAndOpts(t, repo, "feat-rules-sync", review.CandidateHead)
	if chkAfter, _, err := review.CheckGate(context.Background(), optsH1AfterDesign); err != nil || !chkAfter.PassGate || chkAfter.CodeDigest != repH1.CodeDigest {
		t.Fatalf("design_rules edit must not invalidate CR HEAD gate/digest: rep=%+v err=%v", chkAfter, err)
	}
	optsW1AfterDesign := probeAndOpts(t, repo, "feat-rules-sync", review.CandidateWorktree)
	repW1AfterDesign, hintW1AfterDesign, err := review.Run(context.Background(), optsW1AfterDesign)
	if err != nil || repW1AfterDesign.CodeDigest != repW1.CodeDigest || strings.Join(hintW1AfterDesign.Rules, ",") != strings.Join(hintW1.Rules, ",") {
		t.Fatalf("design_rules edit must not pollute CR worktree digest/rules: before=%s after=%s hint=%+v err=%v", repW1.CodeDigest, repW1AfterDesign.CodeDigest, hintW1AfterDesign, err)
	}

	// Round 2 incremental: modify pkg/b/b.go and commit as H2 (global rule in H2 becomes RULE_IN_HEAD_V2, W stays RULE_IN_WT_V3).
	writeFile(t, repo, "pkg/b/b.go", "package b\nfunc B() int { return 2 }\n")
	writeFile(t, repo, "docs/review/global.md", "RULE_IN_HEAD_V2\n")
	runGit(t, repo, "add", "pkg/b/b.go", "docs/review/global.md")
	runGit(t, repo, "commit", "-m", "feat: update b and head rule v2")
	head2GlobalOID := runGit(t, repo, "rev-parse", "HEAD:docs/review/global.md")

	// Delete global rule from worktree to verify CandidateHead still reads H2 object cleanly.
	if err := os.Remove(filepath.Join(repo, "docs/review/global.md")); err != nil {
		t.Fatal(err)
	}

	// R2 drift response carries applicable rules, hint.Rules, zero repo side effects, and recovers with new digest.
	optsH2 := probeAndOpts(t, repo, "feat-rules-sync", review.CandidateHead)
	beforeR2 := testutil.SnapshotDir(t, repo)
	r2Rep, r2Hint, r2Err := review.Record(context.Background(), optsH2, review.RecordInput{CodeDigest: repH1.CodeDigest})
	testutil.AssertErrCode(t, r2Err, review.ErrReviewBlocked)
	testutil.AssertRepoUnchanged(t, repo, beforeR2)
	if r2Rep.Reason != "code_digest_mismatch" || r2Hint == nil || len(r2Hint.Rules) == 0 {
		t.Fatalf("R2 drift must carry rules: rep=%+v hint=%+v", r2Rep, r2Hint)
	}
	if gr, ok := findRule(r2Rep.ReviewRules, "docs/review/global.md"); !ok || gr.Source != review.CandidateHead || gr.OID != head2GlobalOID || strings.TrimSpace(gr.Content) != "RULE_IN_HEAD_V2" {
		t.Fatalf("round 2 HEAD global rule mismatch with deleted W file: found=%v rule=%+v wantOID=%s", ok, gr, head2GlobalOID)
	}
	if _, ok := findRule(r2Rep.ReviewRules, "pkg/b/rules.md"); !ok {
		t.Fatalf("round 2 HEAD missing pkg/b/rules.md: %+v", r2Rep.ReviewRules)
	}
	if recH2, _, err := review.Record(context.Background(), optsH2, review.RecordInput{CodeDigest: r2Rep.CodeDigest}); err != nil || !recH2.PassGate {
		t.Fatalf("R2 same-site recovery failed: rep=%+v err=%v", recH2, err)
	}

	// Worktree view with deleted global rule emits missing rule warning while preserving MISSING tombstone digest.
	optsW2 := probeAndOpts(t, repo, "feat-rules-sync", review.CandidateWorktree)
	repW2, _, err := review.Run(context.Background(), optsW2)
	if err != nil {
		t.Fatalf("round 2 WT pack with deleted rule failed: %v", err)
	}
	if !strings.Contains(strings.Join(repW2.Warnings, "\n"), `review_rules entry "docs/review/global.md" matches no files`) {
		t.Fatalf("expected missing rule warning for deleted W rule, got %v", repW2.Warnings)
	}
	if len(repW2.ReviewRuleDiffs) == 0 {
		t.Fatalf("expected review_rule_diffs when W deleted rule")
	}

	// Restore W to RULE_IN_WT_V3 and confirm WT reads W content.
	writeFile(t, repo, "docs/review/global.md", "RULE_IN_WT_V3\n")
	wt3OID := runGit(t, repo, "hash-object", "docs/review/global.md")
	optsW3 := probeAndOpts(t, repo, "feat-rules-sync", review.CandidateWorktree)
	repW3, _, err := review.Run(context.Background(), optsW3)
	if err != nil {
		t.Fatalf("round 2 WT v3 pack failed: %v", err)
	}
	if gr, ok := findRule(repW3.ReviewRules, "docs/review/global.md"); !ok || gr.Source != review.CandidateWorktree || gr.OID != wt3OID || strings.TrimSpace(gr.Content) != "RULE_IN_WT_V3" {
		t.Fatalf("round 2 WT v3 global rule mismatch: found=%v rule=%+v wantOID=%s", ok, gr, wt3OID)
	}
}

func TestGitCRScopeConsistencyWithdrawAndDirtyOIDMismatch(t *testing.T) {
	t.Parallel()
	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "branch", "-M", "v4")

	cfgYAML := `trunk: v4
merge_mode: pr
source_roots:
  - src
review_rules:
  - docs/rev.md
  - docs/a/cr.md
  - docs/b/cr.md
modules:
  a:
    paths:
      - src/a
      - docs/a
  b:
    paths:
      - src/b
      - docs/b
`
	writeFile(t, repo, ".mdf/config.yaml", cfgYAML)
	writeFile(t, repo, "docs/rev.md", "GLOBAL_V1\n")
	writeFile(t, repo, "docs/a/cr.md", "A_RULE_V1\n")
	writeFile(t, repo, "docs/b/cr.md", "B_RULE_V1\n")
	writeFile(t, repo, "src/a/main", "a1\n")
	writeFile(t, repo, "src/b/main", "b1\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "chore: baseline")

	runGit(t, repo, "checkout", "-b", "feat/scope-sync")
	writeFile(t, repo, "src/a/main", "a2\n")
	writeFile(t, repo, "src/b/main", "b2\n")
	runGit(t, repo, "add", "src/a/main", "src/b/main")
	runGit(t, repo, "commit", "-m", "feat: update a and b")

	// Initial pack + record for both modules.
	opts0 := probeAndOpts(t, repo, "feat-scope-sync", review.CandidateHead)
	rep0, _, err := review.Run(context.Background(), opts0)
	if err != nil {
		t.Fatalf("initial pack failed: %v", err)
	}
	if _, _, err := review.Record(context.Background(), opts0, review.RecordInput{CodeDigest: rep0.CodeDigest}); err != nil {
		t.Fatalf("initial record failed: %v", err)
	}

	// Modify only module A's rule -> pack and CheckGate (used by next/status/cr --check) must emit identical scope & rules.
	writeFile(t, repo, "docs/a/cr.md", "A_RULE_V2\n")
	optsW := probeAndOpts(t, repo, "feat-scope-sync", review.CandidateWorktree)
	repPack, hintPack, err := review.Run(context.Background(), optsW)
	if err != nil {
		t.Fatalf("pack after A rule change failed: %v", err)
	}
	beforeGate := testutil.SnapshotDir(t, repo)
	_, hintGate, gateErr := review.CheckGate(context.Background(), optsW)
	testutil.AssertErrCode(t, gateErr, review.ErrReviewBlocked)
	testutil.AssertRepoUnchanged(t, repo, beforeGate)
	if strings.Join(hintPack.Scope, ",") != "src/a/main" || strings.Join(hintPack.Rules, ",") != "docs/a/cr.md,docs/rev.md" {
		t.Fatalf("pack hint mismatch: scope=%v rules=%v", hintPack.Scope, hintPack.Rules)
	}
	if strings.Join(hintGate.Scope, ",") != strings.Join(hintPack.Scope, ",") || strings.Join(hintGate.Rules, ",") != strings.Join(hintPack.Rules, ",") {
		t.Fatalf("CheckGate/next hint diverged from pack: gate=%+v pack=%+v", hintGate, hintPack)
	}

	// Record P1 blocking finding on A -> R4 and CheckGate blocking_findings must only emit A + global (no B rule).
	_, hintRec, recErr := review.Record(context.Background(), optsW, review.RecordInput{
		CodeDigest: repPack.CodeDigest,
		Findings:   []review.Finding{{ID: "F1", Status: review.FindingOpen, Severity: review.SeverityP1, Path: "src/a/main", Summary: "fix a"}},
	})
	testutil.AssertErrCode(t, recErr, review.ErrReviewBlocked)
	if strings.Join(hintRec.Scope, ",") != "src/a/main" || strings.Join(hintRec.Rules, ",") != "docs/a/cr.md,docs/rev.md" {
		t.Fatalf("R4 blocking hint mismatch: %+v", hintRec)
	}
	beforeBlk := testutil.SnapshotDir(t, repo)
	_, hintBlk, blkErr := review.CheckGate(context.Background(), optsW)
	testutil.AssertErrCode(t, blkErr, review.ErrReviewBlocked)
	testutil.AssertRepoUnchanged(t, repo, beforeBlk)
	if strings.Join(hintBlk.Scope, ",") != "src/a/main" || strings.Join(hintBlk.Rules, ",") != "docs/a/cr.md,docs/rev.md" {
		t.Fatalf("CheckGate blocking hint mismatch: %+v", hintBlk)
	}

	// Withdraw A's code while keeping F1 open -> CR pack must NOT send withdrawn A's rule, and editing A's rule keeps B digest stable.
	writeFile(t, repo, "src/a/main", "a1\n")
	optsWD1 := probeAndOpts(t, repo, "feat-scope-sync", review.CandidateWorktree)
	repWD1, hintWD1, err := review.Run(context.Background(), optsWD1)
	if err != nil {
		t.Fatalf("withdraw pack failed: %v", err)
	}
	if strings.Join(hintWD1.Scope, ",") != "src/b/main" || strings.Join(hintWD1.Rules, ",") != "docs/b/cr.md,docs/rev.md" {
		t.Fatalf("withdraw hint must exclude withdrawn A rule: scope=%v rules=%v", hintWD1.Scope, hintWD1.Rules)
	}
	writeFile(t, repo, "docs/a/cr.md", "A_RULE_V3\n")
	optsWD2 := probeAndOpts(t, repo, "feat-scope-sync", review.CandidateWorktree)
	repWD2, hintWD2, err := review.Run(context.Background(), optsWD2)
	if err != nil {
		t.Fatalf("withdraw pack 2 failed: %v", err)
	}
	if repWD2.CodeDigest != repWD1.CodeDigest || strings.Join(hintWD2.Rules, ",") != "docs/b/cr.md,docs/rev.md" {
		t.Fatalf("withdrawn module rule must not leak or affect digest: d1=%s d2=%s rules=%v", repWD1.CodeDigest, repWD2.CodeDigest, hintWD2.Rules)
	}
	// Resolve F1 on the same site and confirm record + CheckGate pass cleanly.
	recWD, _, err := review.Record(context.Background(), optsWD2, review.RecordInput{
		CodeDigest: repWD2.CodeDigest,
		Findings:   []review.Finding{{ID: "F1", Status: review.FindingResolved, Severity: review.SeverityP1, Path: "src/a/main", Summary: "withdrawn"}},
	})
	if err != nil || !recWD.PassGate {
		t.Fatalf("resolving F1 after withdraw failed: rep=%+v err=%v", recWD, err)
	}
	if chkWD, _, err := review.CheckGate(context.Background(), optsWD2); err != nil || !chkWD.PassGate {
		t.Fatalf("CheckGate after resolving F1 failed: rep=%+v err=%v", chkWD, err)
	}

	// Dirty rule with Git ident filter (two distinct disk contents sharing the same normalized OID):
	// must NOT attach misattributed Content and must emit an explicit warning.
	writeFile(t, repo, ".gitattributes", "docs/rev.md ident\n")
	writeFile(t, repo, "docs/rev.md", "Review $Id: OLD $\n")
	optsID := probeAndOpts(t, repo, "feat-scope-sync", review.CandidateWorktree)
	repID, _, err := review.Run(context.Background(), optsID)
	if err != nil {
		t.Fatalf("ident pack failed: %v", err)
	}
	foundRev := false
	for _, r := range repID.ReviewRules {
		if r.Path == "docs/rev.md" {
			foundRev = true
			if r.Content != "" {
				t.Fatalf("expected empty Content when dirty rule bytes differ from normalized OID %s, got %q", r.OID, r.Content)
			}
		}
	}
	if !foundRev || !strings.Contains(strings.Join(repID.Warnings, "\n"), "content changed or normalized differently from oid") {
		t.Fatalf("expected ident mismatch warning, foundRev=%v warnings=%v", foundRev, repID.Warnings)
	}
}
