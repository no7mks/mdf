package fact_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/fact"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/store"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestBlobLoaderNestedSymlinkAndNotExistRecovery(t *testing.T) {
	base := t.TempDir()
	repoDir := testutil.InitTempGitRepo(t)
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.md"), []byte("secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("real/sub/doc.md", "# doc\n")
	mustWrite("docs/a.md", "# base a\n")
	runGitPerf(t, repoDir, "add", ".")
	runGitPerf(t, repoDir, "commit", "-m", "base")

	if err := os.Symlink(filepath.Join(repoDir, "real"), filepath.Join(repoDir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repoDir, "link", "esc")); err != nil {
		t.Fatal(err)
	}
	// Replace committed docs dir with escaping symlink so W fails ERR_INTERNAL while B falls back to Git.
	if err := os.RemoveAll(filepath.Join(repoDir, "docs")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repoDir, "docs")); err != nil {
		t.Fatal(err)
	}

	bOID := gitHashBlob(t, repoDir, "docs/a.md", "# base a\n")
	docOID := gitHashBlob(t, repoDir, "real/sub/doc.md", "# doc\n")
	escOID := gitHashBlob(t, repoDir, "link/esc/secret.md", "secret\n")
	treeB := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"docs/a.md":       {Mode: "100644", OID: bOID},
		"real/sub/doc.md": {Mode: "100644", OID: docOID},
	})
	treeW := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"docs/a.md":          {Mode: "100644", OID: bOID},
		"real/sub/doc.md":    {Mode: "100644", OID: docOID},
		"link/sub/doc.md":    {Mode: "100644", OID: docOID},
		"link/esc/secret.md": {Mode: "100644", OID: escOID},
	})
	pr := gitprobe.ProbeResult{B: treeB, H: treeB, W: treeW}
	loader := fact.NewBlobLoader(repoDir, pr, nil)

	// 1) Intra-repo symlink directory succeeds.
	if data, err := loader.WorktreeReader()("link/sub/doc.md"); err != nil || string(data) != "# doc\n" {
		t.Fatalf("intra-repo symlink read = %q, %v", data, err)
	}
	// 2) #103 negative: escaping symlink on existing secret.md returns ERR_INTERNAL, zero repo writes, ConcurrentErr == nil.
	snap1 := testutil.SnapshotDir(t, repoDir)
	_, escErr := loader.WorktreeReader()("link/esc/secret.md")
	testutil.AssertRepoUnchanged(t, repoDir, snap1)
	testutil.AssertErrCode(t, escErr, errcode.ErrInternal)
	if cErr := loader.ConcurrentErr(); cErr != nil {
		t.Fatalf("symlink escape must not set ConcurrentErr, got %v", cErr)
	}
	// Committed B view still safely falls back to Git object store despite W symlink escape.
	if data, err := loader.BaseReader()("docs/a.md"); err != nil || string(data) != "# base a\n" {
		t.Fatalf("base fallback read = %q, %v", data, err)
	}
	// #103 paired recovery on the exact same W path after replacing escaping symlink with a real directory.
	if err := os.Remove(filepath.Join(repoDir, "link", "esc")); err != nil {
		t.Fatal(err)
	}
	mustWrite("link/esc/secret.md", "secret\n")
	freshEsc := fact.NewBlobLoader(repoDir, pr, nil)
	if data, err := freshEsc.WorktreeReader()("link/esc/secret.md"); err != nil || string(data) != "secret\n" {
		t.Fatalf("recovered same W path link/esc/secret.md = %q, %v", data, err)
	}

	// 3) #103 negative: transient missing unstored blob (real git hash-object OID, never written to object store)
	//    returns ERR_FACT_FAILED with zero repo writes and sets sticky ConcurrentErr.
	goneBody := "# transient unstored\n"
	goneOID := gitHashBlob(t, repoDir, "real/sub/gone.md", goneBody)
	if err := os.RemoveAll(filepath.Join(repoDir, "real")); err != nil {
		t.Fatal(err)
	}
	treeW2 := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"real/sub/gone.md": {Mode: "100644", OID: goneOID},
	})
	pr2 := gitprobe.ProbeResult{B: treeB, H: treeB, W: treeW2}
	loader2 := fact.NewBlobLoader(repoDir, pr2, nil)
	snap2 := testutil.SnapshotDir(t, repoDir)
	_, err := loader2.WorktreeReader()("real/sub/gone.md")
	testutil.AssertRepoUnchanged(t, repoDir, snap2)
	testutil.AssertErrCode(t, err, errcode.ErrFactFailed)
	testutil.AssertErrCode(t, loader2.ConcurrentErr(), errcode.ErrFactFailed)

	// Restore exact bytes at the exact same path:
	// - same loader re-reads successfully (os.ErrNotExist was not cached), while its sticky ConcurrentErr stays set;
	// - fresh loader reads successfully AND reports ConcurrentErr == nil.
	mustWrite("real/sub/gone.md", goneBody)
	if data, rErr := loader2.WorktreeReader()("real/sub/gone.md"); rErr != nil || string(data) != goneBody {
		t.Fatalf("same loader re-read after restore = %q, %v", data, rErr)
	}
	testutil.AssertErrCode(t, loader2.ConcurrentErr(), errcode.ErrFactFailed)

	loader3 := fact.NewBlobLoader(repoDir, pr2, nil)
	if data, rErr := loader3.WorktreeReader()("real/sub/gone.md"); rErr != nil || string(data) != goneBody {
		t.Fatalf("fresh loader read after restore = %q, %v", data, rErr)
	}
	if cErr := loader3.ConcurrentErr(); cErr != nil {
		t.Fatalf("fresh loader must have nil ConcurrentErr, got %v", cErr)
	}
}

func gitHashBlob(t *testing.T, repoDir, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), filepath.Base(name))
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "-C", repoDir, "hash-object", p)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git hash-object failed: %v (%s)", err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestCheckGateEquivalenceAndEmptyScopeNoStateIO(t *testing.T) {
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
contracts:
  - contracts/api.json
review_rules:
  - .mdf/review.md
modules:
  core:
    path: internal/core
    docs:
      - docs/system/core.md
  util:
    path: internal/util
    docs: none
  solo:
    path: internal/solo
    docs:
      - docs/system/solo.md
`)
	mustWrite("internal/core/core.go", "package core\nfunc A() int { return 1 }\n")
	mustWrite("internal/core/del.go", "package core\nfunc D() int { return 1 }\n")
	mustWrite("internal/util/u.go", "package util\nfunc U() int { return 1 }\n")
	mustWrite("internal/solo/only.go", "package solo\nfunc S() int { return 1 }\n")
	mustWrite("contracts/api.json", "{\"v\":1}\n")
	mustWrite(".mdf/review.md", "# rule\n")
	mustWrite("docs/system/core.md", "# Core\n")
	mustWrite("docs/system/solo.md", "# Solo\n")
	runGitPerf(t, repo, "add", ".")
	runGitPerf(t, repo, "commit", "-m", "base")

	// EmptyScope: even when delivery state path is a directory (unreadable as JSON), CheckGate returns EmptyScope without touching it.
	runGitPerf(t, repo, "checkout", "-b", "feat/empty-no-io")
	optsEmpty := probeFactOpts(t, repo)
	stPath, err := store.DeliveryPath(optsEmpty.Repo.CommonDir, fact.DeriveDeliverySlug("feat/empty-no-io"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stPath, 0o755); err != nil {
		t.Fatal(err)
	}
	gEmpty, hEmpty, err := fact.CheckGate(optsEmpty)
	if err != nil || !gEmpty.EmptyScope || !gEmpty.Passed || hEmpty != nil {
		t.Fatalf("empty scope CheckGate = %+v hint=%+v err=%v", gEmpty, hEmpty, err)
	}

	cases := []struct {
		name               string
		branch             string
		mutate             func()
		wantPassed         bool
		wantEmpty          bool
		wantShortCircuited bool
	}{
		{
			name:   "docs_none_source_edit",
			branch: "feat/dn-edit",
			mutate: func() {
				mustWrite("internal/util/u.go", "package util\nfunc U() int { return 2 }\n")
			},
			wantPassed: true,
			wantEmpty:  true,
		},
		{
			name:   "modify_contract_not_deleted",
			branch: "feat/contract-mod",
			mutate: func() {
				mustWrite("contracts/api.json", "{\"v\":2}\n")
			},
			wantPassed: false,
			wantEmpty:  false,
		},
		{
			name:   "delete_contract_short_circuits_stage1b",
			branch: "feat/contract-del",
			mutate: func() {
				if err := os.Remove(filepath.Join(repo, "contracts/api.json")); err != nil {
					t.Fatal(err)
				}
			},
			wantPassed:         false,
			wantEmpty:          false,
			wantShortCircuited: true,
		},
		{
			name:   "review_rule_edit_short_circuits_stage1b",
			branch: "feat/review-rule",
			mutate: func() {
				mustWrite(".mdf/review.md", "# rule v2\n")
			},
			wantPassed:         false,
			wantEmpty:          false,
			wantShortCircuited: true,
		},
		{
			name:   "delete_source_with_surviving_sibling_short_circuits_stage1b",
			branch: "feat/src-del",
			mutate: func() {
				if err := os.Remove(filepath.Join(repo, "internal/core/del.go")); err != nil {
					t.Fatal(err)
				}
			},
			wantPassed:         false,
			wantEmpty:          false,
			wantShortCircuited: true,
		},
		{
			name:   "delete_last_source_falls_back_to_stage2",
			branch: "feat/solo-del",
			mutate: func() {
				if err := os.Remove(filepath.Join(repo, "internal/solo/only.go")); err != nil {
					t.Fatal(err)
				}
			},
			wantPassed: false,
			wantEmpty:  false,
		},
		{
			name:   "mode_change_regular_exec_short_circuits_stage1b",
			branch: "feat/mode-exec",
			mutate: func() {
				if err := os.Chmod(filepath.Join(repo, "internal/core/core.go"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			wantPassed:         false,
			wantEmpty:          false,
			wantShortCircuited: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runGitPerf(t, repo, "checkout", "-f", "v4")
			runGitPerf(t, repo, "clean", "-fd")
			runGitPerf(t, repo, "checkout", "-b", tc.branch)
			tc.mutate()

			opts := probeFactOpts(t, repo)
			gate, _, gErr := fact.CheckGate(opts)
			if gErr != nil {
				t.Fatalf("CheckGate err: %v", gErr)
			}
			audit, _, aErr := fact.Audit(opts)
			if aErr != nil {
				t.Fatalf("Audit err: %v", aErr)
			}
			if gate.Passed != tc.wantPassed || gate.EmptyScope != tc.wantEmpty {
				t.Fatalf("CheckGate = %+v, want passed=%v empty=%v", gate, tc.wantPassed, tc.wantEmpty)
			}
			if gate.EmptyScope != audit.EmptyScope {
				t.Fatalf("CheckGate.EmptyScope=%v != Audit.EmptyScope=%v", gate.EmptyScope, audit.EmptyScope)
			}
			if tc.wantShortCircuited && gate.FactDigest != "" {
				t.Fatalf("expected Stage 1b short-circuit (FactDigest==\"\"), got %q", gate.FactDigest)
			}
			if !tc.wantShortCircuited && !gate.EmptyScope && gate.FactDigest != audit.FactDigest {
				t.Fatalf("FactDigest mismatch: gate=%q audit=%q", gate.FactDigest, audit.FactDigest)
			}
		})
	}
}

func TestSameStructureReuseMarkdownAnchorIsolation(t *testing.T) {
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
      - docs/system/core.md
`)
	mustWrite("internal/core/core.go", "package core\nfunc A() int { return 1 }\n")
	mustWrite("docs/system/core.md", "# Core\n\nSee [ADR](../context/adr/001.md#decision).\n")
	mustWrite("docs/context/adr/001.md", "# ADR\n\n## Decision\n\nKeep.\n")
	runGitPerf(t, repo, "add", ".")
	runGitPerf(t, repo, "commit", "-m", "base")

	// Branch modifies ADR (non-FactDoc .md) in place and core.go.
	// Pass-3 must NOT be shared from B, so T's index observes the removed #decision anchor.
	runGitPerf(t, repo, "checkout", "-b", "feat/adr-anchor")
	mustWrite("internal/core/core.go", "package core\nfunc A() int { return 2 }\n")
	mustWrite("docs/context/adr/001.md", "# ADR\n\n## Renamed\n\nKeep.\n")

	opts := probeFactOpts(t, repo)
	rep, err := fact.Evaluate(opts)
	if err != nil {
		t.Fatalf("Evaluate err: %v", err)
	}
	if rep.EmptyScope || len(rep.PrimaryDocs)+len(rep.RelatedDocs) == 0 {
		t.Fatalf("expected non-empty core report, got %+v", rep)
	}
	// RecordClean followed by CheckGate hits cache and exposes T's populated TargetIndex.
	if _, err := fact.RecordClean(opts, "reviewed"); err != nil {
		t.Fatalf("RecordClean err: %v", err)
	}
	gate, _, err := fact.CheckGate(opts)
	if err != nil || !gate.Passed || !gate.Cached || gate.TargetIndex == nil {
		t.Fatalf("CheckGate(cached) = %+v err=%v", gate, err)
	}
	sawBrokenAnchor := false
	for _, dl := range gate.TargetIndex.DeadLinks {
		if dl.DocPath == "docs/system/core.md" && dl.Line == 3 &&
			dl.Dest == "../context/adr/001.md#decision" && strings.Contains(dl.Reason, "#decision") {
			sawBrokenAnchor = true
		}
	}
	if !sawBrokenAnchor {
		t.Fatalf("expected TargetIndex.DeadLinks to report removed #decision anchor on docs/system/core.md:3, got %+v", gate.TargetIndex.DeadLinks)
	}

	// Commit H with distinct Markdown heading and broken #decision anchor, then diverge W with
	// a distinct heading and restored #decision anchor. Verify CandidateHead reads H (not W or B).
	mustWrite("docs/system/core.md", "# Core H\n\nSee [ADR](../context/adr/001.md#decision).\n")
	runGitPerf(t, repo, "add", "internal/core/core.go", "docs/context/adr/001.md", "docs/system/core.md")
	runGitPerf(t, repo, "commit", "-m", "docs: head version")
	mustWrite("docs/system/core.md", "# Core W\n\nSee [ADR](../context/adr/001.md#decision).\n")
	mustWrite("docs/context/adr/001.md", "# ADR\n\n## Decision\n\nRestored in W.\n")

	optsH := probeFactOpts(t, repo)
	optsH.Candidate = fact.CandidateHead
	if _, err := fact.RecordClean(optsH, "reviewed head"); err != nil {
		t.Fatalf("RecordClean(head) err: %v", err)
	}
	gateH, _, err := fact.CheckGate(optsH)
	if err != nil || !gateH.Passed || !gateH.Cached || gateH.TargetIndex == nil {
		t.Fatalf("CheckGate(head cached) = %+v err=%v", gateH, err)
	}
	hAnchors := gateH.TargetIndex.ParsedDocs["docs/system/core.md"].Anchors
	if _, ok := hAnchors["core-h"]; !ok {
		t.Fatalf("expected CandidateHead anchors to contain core-h (H), got %v", hAnchors)
	}
	if _, ok := hAnchors["core-w"]; ok {
		t.Fatalf("CandidateHead leaked W heading core-w: %v", hAnchors)
	}
	if _, ok := hAnchors["core"]; ok {
		t.Fatalf("CandidateHead leaked B heading core: %v", hAnchors)
	}
	sawHeadBrokenAnchor := false
	for _, dl := range gateH.TargetIndex.DeadLinks {
		if dl.DocPath == "docs/system/core.md" && dl.Line == 3 &&
			dl.Dest == "../context/adr/001.md#decision" && strings.Contains(dl.Reason, "#decision") {
			sawHeadBrokenAnchor = true
		}
	}
	if !sawHeadBrokenAnchor {
		t.Fatalf("expected CandidateHead DeadLinks to report broken #decision anchor from H, got %+v", gateH.TargetIndex.DeadLinks)
	}

	optsW := probeFactOpts(t, repo)
	optsW.Candidate = fact.CandidateWorktree
	gateW, _, err := fact.CheckGate(optsW)
	if err != nil || gateW.Passed || gateW.Reason != "fact_digest_mismatch" || gateW.TargetIndex == nil {
		t.Fatalf("CheckGate(worktree diverged) = %+v err=%v", gateW, err)
	}
	wAnchors := gateW.TargetIndex.ParsedDocs["docs/system/core.md"].Anchors
	if _, ok := wAnchors["core-w"]; !ok {
		t.Fatalf("expected CandidateWorktree anchors to contain core-w (W), got %v", wAnchors)
	}
	if len(gateW.TargetIndex.DeadLinks) != 0 {
		t.Fatalf("expected 0 DeadLinks in restored W, got %+v", gateW.TargetIndex.DeadLinks)
	}
}
