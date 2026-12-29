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
	if err := os.WriteFile(filepath.Join(outside, "escape.md"), []byte("secret\n"), 0o644); err != nil {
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
	treeB := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"docs/a.md":       {Mode: "100644", OID: bOID},
		"real/sub/doc.md": {Mode: "100644", OID: docOID},
	})
	treeW := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"docs/a.md":       {Mode: "100644", OID: bOID},
		"real/sub/doc.md": {Mode: "100644", OID: docOID},
		"link/sub/doc.md": {Mode: "100644", OID: docOID},
		"link/esc/x.md":   {Mode: "100644", OID: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"},
	})
	pr := gitprobe.ProbeResult{B: treeB, H: treeB, W: treeW}
	loader := fact.NewBlobLoader(repoDir, pr, nil)

	// 1) Intra-repo symlink directory succeeds.
	if data, err := loader.WorktreeReader()("link/sub/doc.md"); err != nil || string(data) != "# doc\n" {
		t.Fatalf("intra-repo symlink read = %q, %v", data, err)
	}
	// 2) Escaping symlink on W returns ERR_INTERNAL without poisoning ConcurrentErr.
	if _, err := loader.WorktreeReader()("link/esc/x.md"); err == nil {
		t.Fatalf("expected symlink escape error on W")
	} else {
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
	}
	if cErr := loader.ConcurrentErr(); cErr != nil {
		t.Fatalf("symlink escape must not set ConcurrentErr, got %v", cErr)
	}
	// 3) Committed B view safely falls back to Git object store despite W symlink escape.
	if data, err := loader.BaseReader()("docs/a.md"); err != nil || string(data) != "# base a\n" {
		t.Fatalf("base fallback read = %q, %v", data, err)
	}

	// 4) Transient missing directory on W is not cached as fatal OS error; missing unstored blob triggers ERR_FACT_FAILED.
	if err := os.RemoveAll(filepath.Join(repoDir, "real")); err != nil {
		t.Fatal(err)
	}
	missingOID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	treeW2 := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"real/sub/gone.md": {Mode: "100644", OID: missingOID},
	})
	loader2 := fact.NewBlobLoader(repoDir, gitprobe.ProbeResult{B: treeB, H: treeB, W: treeW2}, nil)
	_, err := loader2.WorktreeReader()("real/sub/gone.md")
	testutil.AssertErrCode(t, err, errcode.ErrFactFailed)
	testutil.AssertErrCode(t, loader2.ConcurrentErr(), errcode.ErrFactFailed)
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

func TestCheckGateFastShortCircuitAndEmptyScopeNoStateIO(t *testing.T) {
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

	// 1) EmptyScope: even when delivery state path is a directory (unreadable as JSON), CheckGate returns EmptyScope without touching it.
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
		name         string
		branch       string
		mutate       func()
		wantPassed   bool
		wantEmpty    bool
		wantFastPath bool
	}{
		{
			name:   "docs_none_source_edit_not_short_circuited",
			branch: "feat/dn-edit",
			mutate: func() {
				mustWrite("internal/util/u.go", "package util\nfunc U() int { return 2 }\n")
			},
			wantPassed: true,
			wantEmpty:  true,
		},
		{
			name:   "modify_contract_not_deleted_falls_back_to_audit_equiv",
			branch: "feat/contract-mod",
			mutate: func() {
				mustWrite("contracts/api.json", "{\"v\":2}\n")
			},
			wantPassed: false,
			wantEmpty:  false,
		},
		{
			name:   "delete_contract_fast_short_circuits",
			branch: "feat/contract-del",
			mutate: func() {
				if err := os.Remove(filepath.Join(repo, "contracts/api.json")); err != nil {
					t.Fatal(err)
				}
			},
			wantPassed:   false,
			wantEmpty:    false,
			wantFastPath: true,
		},
		{
			name:   "review_rule_edit_fast_short_circuits",
			branch: "feat/review-rule",
			mutate: func() {
				mustWrite(".mdf/review.md", "# rule v2\n")
			},
			wantPassed:   false,
			wantEmpty:    false,
			wantFastPath: true,
		},
		{
			name:   "delete_source_with_surviving_sibling_short_circuits_stage1b",
			branch: "feat/src-del",
			mutate: func() {
				if err := os.Remove(filepath.Join(repo, "internal/core/del.go")); err != nil {
					t.Fatal(err)
				}
			},
			wantPassed:   false,
			wantEmpty:    false,
			wantFastPath: true,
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
			name:   "mode_change_regular_exec_keeps_equivalence",
			branch: "feat/mode-exec",
			mutate: func() {
				if err := os.Chmod(filepath.Join(repo, "internal/core/core.go"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			wantPassed:   false,
			wantEmpty:    false,
			wantFastPath: true,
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
			if tc.wantFastPath && gate.FactDigest != "" {
				t.Fatalf("expected fast short-circuit (FactDigest==\"\"), got %q", gate.FactDigest)
			}
			if !tc.wantFastPath && !gate.EmptyScope && gate.FactDigest != audit.FactDigest {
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
	// RecordClean followed by CheckGate must hit cache cleanly.
	if _, err := fact.RecordClean(opts, "reviewed"); err != nil {
		t.Fatalf("RecordClean err: %v", err)
	}
	gate, _, err := fact.CheckGate(opts)
	if err != nil || !gate.Passed || !gate.Cached || gate.TargetIndex == nil {
		t.Fatalf("CheckGate(cached) = %+v err=%v", gate, err)
	}
}
