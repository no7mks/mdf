package fact_test

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/no7mks/mdf/internal/check"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/fact"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/store"
	"github.com/no7mks/mdf/internal/testutil"
)

func blobOID(data []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// memGitRunner serves in-memory git cat-file --batch responses by OID, tracking call counts.
type memGitRunner struct {
	mu      sync.Mutex
	objects map[string][]byte
	calls   int
	failErr error
	exitRC  int
	stderr  string
	badOut  bool
}

func newMemGitRunner() *memGitRunner {
	return &memGitRunner{objects: make(map[string][]byte)}
}

func (r *memGitRunner) put(data []byte) string {
	oid := blobOID(data)
	r.mu.Lock()
	r.objects[oid] = append([]byte(nil), data...)
	r.mu.Unlock()
	return oid
}

func (r *memGitRunner) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func (r *memGitRunner) Run(_ string, stdin []byte, args ...string) (gitprobe.GitResult, error) {
	r.mu.Lock()
	r.calls++
	failErr := r.failErr
	exitRC := r.exitRC
	stderr := r.stderr
	badOut := r.badOut
	r.mu.Unlock()

	if failErr != nil {
		return gitprobe.GitResult{}, failErr
	}
	if exitRC != 0 {
		return gitprobe.GitResult{ExitCode: exitRC, Stderr: []byte(stderr)}, nil
	}
	if badOut {
		return gitprobe.GitResult{ExitCode: 0, Stdout: []byte("corrupted-header\n")}, nil
	}

	var out bytes.Buffer
	for _, line := range strings.Split(strings.TrimSuffix(string(stdin), "\n"), "\n") {
		q := strings.TrimSpace(line)
		if q == "" {
			continue
		}
		r.mu.Lock()
		data, ok := r.objects[q]
		r.mu.Unlock()
		if !ok {
			fmt.Fprintf(&out, "%s missing\n", q)
			continue
		}
		fmt.Fprintf(&out, "%s blob %d\n", q, len(data))
		out.Write(data)
		out.WriteByte('\n')
	}
	return gitprobe.GitResult{ExitCode: 0, Stdout: out.Bytes()}, nil
}

func (r *memGitRunner) RunStream(_ string, _ []string, _ func(io.Reader) error) (int, []byte, error) {
	return -1, nil, errors.New("RunStream unused in memGitRunner")
}

// treeBuilder constructs a gitprobe.TreeView and populates memGitRunner with blobs.
func makeTree(r *memGitRunner, files map[string]string) gitprobe.TreeView {
	entries := make(map[string]gitprobe.TreeEntry, len(files))
	for p, content := range files {
		oid := r.put([]byte(content))
		entries[p] = gitprobe.TreeEntry{Mode: "100644", OID: oid}
	}
	return gitprobe.NewTreeView(entries)
}

func mustParseCfg(t *testing.T, yamlStr string) config.RepoConfig {
	t.Helper()
	cfg, err := config.ParseRepoConfigBytes([]byte(yamlStr))
	if err != nil {
		t.Fatalf("ParseRepoConfigBytes failed: %v\n%s", err, yamlStr)
	}
	return cfg
}

func runMemAudit(t *testing.T, r *memGitRunner, cfgB, cfgT string, filesB, filesT map[string]string) (fact.AuditReport, error) {
	t.Helper()
	fb := make(map[string]string, len(filesB)+1)
	for k, v := range filesB {
		fb[k] = v
	}
	if cfgB != "" {
		fb[".mdf/config.yaml"] = cfgB
	}
	ft := make(map[string]string, len(filesT)+1)
	for k, v := range filesT {
		ft[k] = v
	}
	if cfgT != "" {
		ft[".mdf/config.yaml"] = cfgT
	}

	treeB := makeTree(r, fb)
	treeT := makeTree(r, ft)
	probe := gitprobe.ProbeResult{
		Branch:       "feat/test",
		BaseState:    gitprobe.BaseResolved,
		BaseOID:      strings.Repeat("a", 40),
		HeadOID:      strings.Repeat("b", 40),
		B:            treeB,
		H:            treeT,
		W:            treeT,
		HistoryBlobs: make(map[string][]byte),
	}
	if cfgB != "" && cfgB != cfgT {
		probe.HistoryBlobs["B:.mdf/config.yaml"] = []byte(cfgB)
	}
	repoCfg := config.DefaultRepoConfig()
	if cfgT != "" {
		repoCfg = mustParseCfg(t, cfgT)
	}

	loader := fact.NewBlobLoader("", probe, r)
	rep, _, err := fact.Audit(fact.Options{
		EffectiveConfig: config.EffectiveConfig{Repo: repoCfg, TargetRef: "v4"},
		Probe:           probe,
		Candidate:       fact.CandidateWorktree,
		ReadOnly:        true,
		Loader:          loader,
	})
	return rep, err
}

func hasSignal(signals []fact.SurfaceSignal, kind fact.SignalKind, mod, path string) bool {
	for _, s := range signals {
		if s.Kind != kind {
			continue
		}
		if mod != "" && s.Module != mod {
			continue
		}
		if path != "" && s.Path != path {
			continue
		}
		return true
	}
	return false
}

func countSignalKindForModule(signals []fact.SurfaceSignal, kind fact.SignalKind, mod string) int {
	n := 0
	for _, s := range signals {
		if s.Kind == kind && s.Module == mod {
			n++
		}
	}
	return n
}

func TestStage1EmptyScopeAndUnrelatedConfigImmunity(t *testing.T) {
	t.Parallel()

	baseCfg := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  app:
    path: pkg/app
    test_cmd: "go test ./pkg/app"
  util:
    path: pkg/util
    docs: none
`
	baseFiles := map[string]string{
		"pkg/app/app.go":              "package app\n",
		"pkg/app/app_test.go":         "package app\n",
		"pkg/util/u.go":               "package util\n",
		"docs/system/app/overview.md": "# App\n",
		"README.md":                   "# Readme\n",
		"CHANGELOG.md":                "# Changelog\n\n## Unreleased\n\n- init\n",
		"AGENTS.md":                   "# Agents\n",
	}

	t.Run("zero diff is empty scope with zero git calls", func(t *testing.T) {
		r := newMemGitRunner()
		rep, err := runMemAudit(t, r, baseCfg, baseCfg, baseFiles, baseFiles)
		if err != nil {
			t.Fatalf("Audit failed: %v", err)
		}
		if !rep.EmptyScope || rep.Status != fact.StatusPassed {
			t.Fatalf("got EmptyScope=%v Status=%q, want true/passed", rep.EmptyScope, rep.Status)
		}
		if r.callCount() != 0 {
			t.Fatalf("git calls = %d, want 0", r.callCount())
		}
	})

	t.Run("isolated docs, tests, generated, and unrelated config keys stay empty scope", func(t *testing.T) {
		r := newMemGitRunner()
		cfg2 := strings.ReplaceAll(baseCfg, `test_cmd: "go test ./pkg/app"`, `test_cmd: "go test -v ./pkg/app"`)
		cfg2 = strings.ReplaceAll(cfg2, "merge_mode: pr", "merge_mode: local\ndisposable_ignored:\n  - tmp-nonexistent")
		filesT := map[string]string{}
		for k, v := range baseFiles {
			filesT[k] = v
		}
		filesT["pkg/app/app_test.go"] = "package app\n// test edit\n"
		filesT["pkg/app/api.pb.go"] = "package app\n// generated\n"
		filesT["CHANGELOG.md"] = "# Changelog\n\n## Unreleased\n\n- edit\n"
		filesT["changes/unreleased/feat-a.md"] = "- note\n"
		filesT["AGENTS.md"] = "# Agents v2\n"
		filesT["README.md"] = "# Readme v2\n"
		filesT[".agents/skills/mdf/SKILL.md"] = "# thin\n"

		rep, err := runMemAudit(t, r, baseCfg, cfg2, baseFiles, filesT)
		if err != nil {
			t.Fatalf("Audit failed: %v", err)
		}
		if !rep.EmptyScope || rep.Status != fact.StatusPassed {
			t.Fatalf("expected EmptyScope=true for unrelated/isolated edits, got %+v", rep)
		}
		if r.callCount() != 0 {
			t.Fatalf("expected 0 cat-file calls for empty scope, got %d", r.callCount())
		}
	})

	t.Run("docs: none module private source edit resolves to empty scope", func(t *testing.T) {
		r := newMemGitRunner()
		filesT := map[string]string{}
		for k, v := range baseFiles {
			filesT[k] = v
		}
		filesT["pkg/util/u.go"] = "package util\nfunc Helper() {}\n"

		rep, err := runMemAudit(t, r, baseCfg, baseCfg, baseFiles, filesT)
		if err != nil {
			t.Fatalf("Audit failed: %v", err)
		}
		if !rep.EmptyScope || rep.Status != fact.StatusPassed {
			t.Fatalf("expected EmptyScope=true for docs:none private edit, got %+v", rep)
		}
	})
}

func TestRootModulePlusApiConsumerContractOwnershipR2_1(t *testing.T) {
	t.Parallel()

	for _, rootDocsNone := range []bool{true, false} {
		name := "root_with_docs"
		rootDocCfg := "    docs:\n      - docs/system/root.md\n"
		if rootDocsNone {
			name = "root_docs_none"
			rootDocCfg = "    docs: none\n"
		}
		t.Run(name, func(t *testing.T) {
			cfgBase := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
contracts:
  - docs/system/api/spec.md
  - proto/root.proto
  - SPEC.md
modules:
  root:
    path: .
` + rootDocCfg + `  api:
    path: pkg/api
  consumer:
    path: pkg/consumer
    depends_on:
      - api
  grandchild:
    path: pkg/grandchild
    depends_on:
      - consumer
`
			baseFiles := map[string]string{
				"main.go":                            "package main\n",
				"proto/root.proto":                   "syntax = \"proto3\";\n",
				"SPEC.md":                            "# Root Spec\n",
				"pkg/api/api.go":                     "package api\n",
				"pkg/consumer/c.go":                  "package consumer\n",
				"pkg/grandchild/g.go":                "package grandchild\n",
				"docs/system/root.md":                "# Root\n",
				"docs/system/api/overview.md":        "# API Overview\n\nSee [spec](spec.md).\n",
				"docs/system/api/spec.md":            "# API Spec\n\nContract v1.\n",
				"docs/system/consumer/overview.md":   "# Consumer\n\nUses [api spec](../api/spec.md) and [root spec](../../../SPEC.md).\n",
				"docs/system/grandchild/overview.md": "# Grandchild\n",
			}

			// 1) Modify docs/system/api/spec.md -> Tier 2 hits {"api"} (NOT swallowed by root, NOT expanded to grandchild).
			t.Run("modify module md contract hits api tier 2 and propagates 1 hop only", func(t *testing.T) {
				r := newMemGitRunner()
				filesT := mapsClone(baseFiles)
				filesT["docs/system/api/spec.md"] = "# API Spec\n\nContract v2.\n"

				rep, err := runMemAudit(t, r, cfgBase, cfgBase, baseFiles, filesT)
				if err != nil {
					t.Fatalf("Audit failed: %v", err)
				}
				if rep.EmptyScope {
					t.Fatal("expected non-empty scope even when root is docs:none")
				}
				if !slices.Contains(rep.PrimaryDocs, "docs/system/api/spec.md") {
					t.Errorf("PrimaryDocs missing api/spec.md: %v", rep.PrimaryDocs)
				}
				if !slices.Contains(rep.PrimaryDocs, "docs/system/consumer/overview.md") && !slices.Contains(rep.RelatedDocs, "docs/system/consumer/overview.md") {
					t.Errorf("consumer overview not impacted: primary=%v related=%v", rep.PrimaryDocs, rep.RelatedDocs)
				}
				if slices.Contains(rep.PrimaryDocs, "docs/system/grandchild/overview.md") || slices.Contains(rep.RelatedDocs, "docs/system/grandchild/overview.md") {
					t.Errorf("grandchild must not be impacted (strict 1-hop): primary=%v related=%v", rep.PrimaryDocs, rep.RelatedDocs)
				}
				if !hasSignal(rep.Signals, fact.SignalUpstreamContractChanged, "consumer", "docs/system/api/spec.md") {
					t.Errorf("expected UPSTREAM_CONTRACT_CHANGED for consumer, got %+v", rep.Signals)
				}
				if countSignalKindForModule(rep.Signals, fact.SignalDeletedSurface, "") != 0 {
					t.Errorf("unexpected DELETED_SURFACE on modification: %+v", rep.Signals)
				}
			})

			// 2) Delete docs/system/api/spec.md (and remove dead links in consumer & api/overview untouched) -> DELETED_SURFACE on api ONLY.
			t.Run("delete module md contract triggers DELETED_SURFACE on api only", func(t *testing.T) {
				r := newMemGitRunner()
				filesB := mapsClone(baseFiles)
				filesB["docs/system/api/overview.md"] = "# API Overview\n" // no dead link so overview stays untouched
				filesT := mapsClone(filesB)
				delete(filesT, "docs/system/api/spec.md")
				filesT["docs/system/consumer/overview.md"] = "# Consumer\n\nUses [root spec](../../../SPEC.md).\n"
				cfgT := strings.ReplaceAll(cfgBase, "  - docs/system/api/spec.md\n", "")

				rep, err := runMemAudit(t, r, cfgBase, cfgT, filesB, filesT)
				if err != nil {
					t.Fatalf("Audit failed: %v", err)
				}
				if countSignalKindForModule(rep.Signals, fact.SignalDeletedSurface, "api") == 0 {
					t.Errorf("expected DELETED_SURFACE for api, got %+v", rep.Signals)
				}
				if countSignalKindForModule(rep.Signals, fact.SignalDeletedSurface, "root") != 0 {
					t.Errorf("root must have 0 DELETED_SURFACE: %+v", rep.Signals)
				}
				if countSignalKindForModule(rep.Signals, fact.SignalDeletedSurface, "consumer") != 0 {
					t.Errorf("consumer must have 0 DELETED_SURFACE: %+v", rep.Signals)
				}
				if slices.Contains(rep.PrimaryDocs, "docs/system/grandchild/overview.md") || slices.Contains(rep.RelatedDocs, "docs/system/grandchild/overview.md") {
					t.Errorf("grandchild must not be impacted: primary=%v related=%v", rep.PrimaryDocs, rep.RelatedDocs)
				}
				// Verify api/overview.md is promoted to PrimaryDocs and untouched on branch -> QuickAudit fails with ERR_FACT_FAILED.
				if !slices.Contains(rep.PrimaryDocs, "docs/system/api/overview.md") {
					t.Errorf("expected api/overview.md in PrimaryDocs, got %v", rep.PrimaryDocs)
				}
				// Check DocTouchedOnBranch is false for api DELETED_SURFACE even though consumer/overview.md was edited!
				foundUntouched := false
				for _, s := range rep.Signals {
					if s.Kind == fact.SignalDeletedSurface && s.Module == "api" && !s.DocTouchedOnBranch {
						foundUntouched = true
					}
				}
				if !foundUntouched {
					t.Errorf("expected untouched api DELETED_SURFACE signal, got %+v", rep.Signals)
				}
				// Actually invoke QuickAudit & PrepareUpdate on this DELETED_SURFACE scenario.
				qProbe := gitprobe.ProbeResult{
					Branch:       "feat/del-md-contract",
					BaseState:    gitprobe.BaseResolved,
					BaseOID:      strings.Repeat("a", 40),
					HeadOID:      strings.Repeat("b", 40),
					B:            makeTree(r, mergeCfg(filesB, cfgBase)),
					H:            makeTree(r, mergeCfg(filesT, cfgT)),
					W:            makeTree(r, mergeCfg(filesT, cfgT)),
					HistoryBlobs: map[string][]byte{"B:.mdf/config.yaml": []byte(cfgBase)},
				}
				qOpts := fact.Options{
					EffectiveConfig: config.EffectiveConfig{Repo: mustParseCfg(t, cfgT), TargetRef: "v4"},
					Probe:           qProbe,
					Candidate:       fact.CandidateWorktree,
					Loader:          fact.NewBlobLoader("", qProbe, r),
				}
				if _, qErr := fact.QuickAudit(qOpts); qErr == nil {
					t.Fatal("expected QuickAudit to fail with ERR_FACT_FAILED on untouched api DELETED_SURFACE")
				} else {
					testutil.AssertErrCode(t, qErr, errcode.ErrFactFailed)
				}
				qOpts.Loader = fact.NewBlobLoader("", qProbe, r)
				plan, _, pErr := fact.PrepareUpdate(qOpts, nil)
				if pErr != nil {
					t.Fatalf("PrepareUpdate failed: %v", pErr)
				}
				if len(plan.DeletedSurfaces) == 0 {
					t.Errorf("expected PrepareUpdate.DeletedSurfaces populated, got 0")
				}
			})

			// 3) Config-only removal of api contract -> DELETED_SURFACE ② on api only, 0 on root/consumer/grandchild.
			t.Run("config-only removal of module md contract triggers DELETED_SURFACE on api only", func(t *testing.T) {
				r := newMemGitRunner()
				cfgT := strings.ReplaceAll(cfgBase, "  - docs/system/api/spec.md\n", "")
				rep, err := runMemAudit(t, r, cfgBase, cfgT, baseFiles, baseFiles)
				if err != nil {
					t.Fatalf("Audit failed: %v", err)
				}
				if countSignalKindForModule(rep.Signals, fact.SignalDeletedSurface, "api") == 0 {
					t.Errorf("expected DELETED_SURFACE for api on config removal, got %+v", rep.Signals)
				}
				if countSignalKindForModule(rep.Signals, fact.SignalDeletedSurface, "root") != 0 ||
					countSignalKindForModule(rep.Signals, fact.SignalDeletedSurface, "consumer") != 0 {
					t.Errorf("root/consumer must have 0 DELETED_SURFACE: %+v", rep.Signals)
				}
				if slices.Contains(rep.PrimaryDocs, "docs/system/grandchild/overview.md") || slices.Contains(rep.RelatedDocs, "docs/system/grandchild/overview.md") {
					t.Errorf("grandchild must not be impacted: primary=%v related=%v", rep.PrimaryDocs, rep.RelatedDocs)
				}
			})

			// 4) Unowned contracts (proto/root.proto and SPEC.md linked by consumer) fall back to root Tier 3 (NOT stolen by consumer).
			t.Run("unowned root contracts fall back to root tier 3 and main.go stays owned by root", func(t *testing.T) {
				r := newMemGitRunner()
				filesT := mapsClone(baseFiles)
				filesT["SPEC.md"] = "# Root Spec v2\n"
				filesT["main.go"] = "package main\nfunc main() {}\n"

				rep, err := runMemAudit(t, r, cfgBase, cfgBase, baseFiles, filesT)
				if err != nil {
					t.Fatalf("Audit failed: %v", err)
				}
				if hasSignal(rep.Signals, fact.SignalUnownedSource, "", "main.go") {
					t.Errorf("main.go should be owned by root, got SignalUnownedSource: %+v", rep.Signals)
				}
				// consumer linked SPEC.md so consumer/overview.md is in PrimaryDocs,
				// but SPEC.md is owned by root (Tier 3), NOT consumer (Tier 4), so grandchild MUST NOT be impacted!
				if slices.Contains(rep.PrimaryDocs, "docs/system/grandchild/overview.md") || slices.Contains(rep.RelatedDocs, "docs/system/grandchild/overview.md") {
					t.Errorf("SPEC.md must not be stolen by consumer to leak to grandchild: primary=%v related=%v", rep.PrimaryDocs, rep.RelatedDocs)
				}
				if !rootDocsNone {
					if !slices.Contains(rep.PrimaryDocs, "docs/system/root.md") {
						t.Errorf("expected docs/system/root.md in PrimaryDocs for root contract SPEC.md, got %v", rep.PrimaryDocs)
					}
				}
			})
		})
	}
}

func TestThreeModuleChainAndExternalContractsR2(t *testing.T) {
	t.Parallel()

	cfgChain := `trunk: v4
merge_mode: pr
source_roots:
  - api
  - consumer
  - grandchild
fact_roots:
  - docs/system
contracts:
  - api/contract.go
  - api/spec.md
  - docs/system/api/spec.md
  - consumer/sdk.go
modules:
  api:
    path: api
  consumer:
    path: consumer
    depends_on:
      - api
  grandchild:
    path: grandchild
    depends_on:
      - consumer
`
	baseChain := map[string]string{
		"api/contract.go":                    "package api\n",
		"api/private.go":                     "package api\n",
		"api/spec.md":                        "# API Spec\n",
		"consumer/sdk.go":                    "package consumer\n",
		"grandchild/g.go":                    "package grandchild\n",
		"docs/system/api/overview.md":        "# API\n",
		"docs/system/api/spec.md":            "# API Doc Spec\n",
		"docs/system/consumer/overview.md":   "# Consumer\n\nLinks [c](../../../api/contract.go) [s](../../../api/spec.md) [d](../api/spec.md).\n",
		"docs/system/grandchild/overview.md": "# Grandchild\n",
	}

	t.Run("upstream contract edits stay strictly 1-hop and keep api own docs unmasked", func(t *testing.T) {
		for _, path := range []string{"api/contract.go", "api/spec.md", "docs/system/api/spec.md"} {
			r := newMemGitRunner()
			filesT := mapsClone(baseChain)
			filesT[path] += "\n// changed\n"
			rep, err := runMemAudit(t, r, cfgChain, cfgChain, baseChain, filesT)
			if err != nil {
				t.Fatalf("path=%s Audit failed: %v", path, err)
			}
			// api own doc must not be masked by consumer's exact link.
			if !slices.Contains(rep.PrimaryDocs, "docs/system/api/overview.md") && !slices.Contains(rep.PrimaryDocs, "docs/system/api/spec.md") {
				t.Errorf("path=%s: api own docs missing from PrimaryDocs: %v", path, rep.PrimaryDocs)
			}
			if slices.Contains(rep.PrimaryDocs, "docs/system/grandchild/overview.md") || slices.Contains(rep.RelatedDocs, "docs/system/grandchild/overview.md") {
				t.Errorf("path=%s: grandchild must not be hit (strict 1-hop): primary=%v related=%v", path, rep.PrimaryDocs, rep.RelatedDocs)
			}
		}
	})

	t.Run("re-exporting consumer contract propagates legitimately to grandchild", func(t *testing.T) {
		r := newMemGitRunner()
		filesT := mapsClone(baseChain)
		filesT["api/contract.go"] += "// v2\n"
		filesT["consumer/sdk.go"] += "// re-export v2\n"
		rep, err := runMemAudit(t, r, cfgChain, cfgChain, baseChain, filesT)
		if err != nil {
			t.Fatalf("Audit failed: %v", err)
		}
		if !slices.Contains(rep.RelatedDocs, "docs/system/grandchild/overview.md") {
			t.Errorf("expected grandchild overview in RelatedDocs when consumer owns changed contract, got %v", rep.RelatedDocs)
		}
	})

	t.Run("upstream private non-contract edit has zero cross-module propagation", func(t *testing.T) {
		r := newMemGitRunner()
		filesT := mapsClone(baseChain)
		filesT["api/private.go"] += "// internal refactor\n"
		rep, err := runMemAudit(t, r, cfgChain, cfgChain, baseChain, filesT)
		if err != nil {
			t.Fatalf("Audit failed: %v", err)
		}
		if slices.Contains(rep.PrimaryDocs, "docs/system/consumer/overview.md") || slices.Contains(rep.RelatedDocs, "docs/system/consumer/overview.md") {
			t.Errorf("private impl change must not broadcast to consumer: primary=%v related=%v", rep.PrimaryDocs, rep.RelatedDocs)
		}
	})

	t.Run("config-only contract add and remove on 3-module chain", func(t *testing.T) {
		cfgNoContract := `trunk: v4
merge_mode: pr
source_roots:
  - api
  - consumer
  - grandchild
fact_roots:
  - docs/system
modules:
  api:
    path: api
  consumer:
    path: consumer
    depends_on:
      - api
  grandchild:
    path: grandchild
    depends_on:
      - consumer
`
		cfgOneContract := cfgNoContract + "contracts:\n  - api/spec.md\n"
		cfgTwoContracts := cfgOneContract + "  - api/contract.go\n"

		// Add api/spec.md via config only (0 content diff) -> 1 hop to consumer, 0 grandchild, 0 DELETED_SURFACE.
		r := newMemGitRunner()
		repAdd, err := runMemAudit(t, r, cfgNoContract, cfgOneContract, baseChain, baseChain)
		if err != nil {
			t.Fatalf("Audit(add) failed: %v", err)
		}
		if repAdd.EmptyScope {
			t.Fatal("expected non-empty scope on config-only contract addition")
		}
		if !hasSignal(repAdd.Signals, fact.SignalUpstreamContractChanged, "consumer", "api/spec.md") {
			t.Errorf("expected consumer 1-hop signal on config contract add, got %+v", repAdd.Signals)
		}
		if slices.Contains(repAdd.RelatedDocs, "docs/system/grandchild/overview.md") || slices.Contains(repAdd.PrimaryDocs, "docs/system/grandchild/overview.md") {
			t.Errorf("grandchild must not be hit: %+v", repAdd)
		}
		if countSignalKindForModule(repAdd.Signals, fact.SignalDeletedSurface, "") != 0 {
			t.Errorf("unexpected DELETED_SURFACE on add: %+v", repAdd.Signals)
		}

		// Remove sole contract via config only -> DELETED_SURFACE on api only, 0 on consumer/grandchild.
		repRem, err := runMemAudit(t, r, cfgOneContract, cfgNoContract, baseChain, baseChain)
		if err != nil {
			t.Fatalf("Audit(remove sole) failed: %v", err)
		}
		if countSignalKindForModule(repRem.Signals, fact.SignalDeletedSurface, "api") == 0 {
			t.Errorf("expected DELETED_SURFACE on api when sole contract removed: %+v", repRem.Signals)
		}
		if countSignalKindForModule(repRem.Signals, fact.SignalDeletedSurface, "consumer") != 0 {
			t.Errorf("consumer must have 0 DELETED_SURFACE: %+v", repRem.Signals)
		}
		if slices.Contains(repRem.RelatedDocs, "docs/system/grandchild/overview.md") {
			t.Errorf("grandchild must not be hit: %v", repRem.RelatedDocs)
		}

		// Remove 1 of 2 contracts -> 0 DELETED_SURFACE on api too.
		repRemOne, err := runMemAudit(t, r, cfgTwoContracts, cfgOneContract, baseChain, baseChain)
		if err != nil {
			t.Fatalf("Audit(remove 1 of 2) failed: %v", err)
		}
		if countSignalKindForModule(repRemOne.Signals, fact.SignalDeletedSurface, "api") != 0 {
			t.Errorf("api still has 1 surviving contract, want 0 DELETED_SURFACE: %+v", repRemOne.Signals)
		}
	})

	t.Run("external contract tier 4: consumer pruned, peer kept, cross-version reversal preserved, unmapped signaled", func(t *testing.T) {
		cfgExt := `trunk: v4
merge_mode: pr
source_roots:
  - api
  - consumer
  - grandchild
fact_roots:
  - docs/system
contracts:
  - proto/service.proto
modules:
  api:
    path: api
  consumer:
    path: consumer
    depends_on:
      - api
  grandchild:
    path: grandchild
    depends_on:
      - consumer
`
		filesExt := map[string]string{
			"proto/service.proto":                "syntax = \"proto3\";\n",
			"api/a.go":                           "package api\n",
			"consumer/c.go":                      "package consumer\n",
			"grandchild/g.go":                    "package grandchild\n",
			"docs/system/api/overview.md":        "# API\n\nDefines [svc](../../../proto/service.proto).\n",
			"docs/system/consumer/overview.md":   "# Consumer\n\nCalls [svc](../../../proto/service.proto).\n",
			"docs/system/grandchild/overview.md": "# Grandchild\n",
		}
		filesExtMod := mapsClone(filesExt)
		filesExtMod["proto/service.proto"] = "syntax = \"proto3\";\n// v2\n"

		// Both api and consumer link proto/service.proto -> consumer pruned in Tier 4 -> Owners={api} -> grandchild 0 hit!
		r := newMemGitRunner()
		rep, err := runMemAudit(t, r, cfgExt, cfgExt, filesExt, filesExtMod)
		if err != nil {
			t.Fatalf("Audit failed: %v", err)
		}
		if slices.Contains(rep.PrimaryDocs, "docs/system/grandchild/overview.md") || slices.Contains(rep.RelatedDocs, "docs/system/grandchild/overview.md") {
			t.Errorf("external contract consumer must be pruned from Owners, grandchild hit: primary=%v related=%v", rep.PrimaryDocs, rep.RelatedDocs)
		}
		if !slices.Contains(rep.PrimaryDocs, "docs/system/api/overview.md") || !slices.Contains(rep.PrimaryDocs, "docs/system/consumer/overview.md") {
			t.Errorf("expected both api & consumer exact docs in PrimaryDocs: %v", rep.PrimaryDocs)
		}

		// Delete external contract -> DELETED_SURFACE on api ONLY, 0 on consumer, 0 grandchild.
		filesExtDel := mapsClone(filesExt)
		delete(filesExtDel, "proto/service.proto")
		filesExtDel["docs/system/consumer/overview.md"] = "# Consumer\n"
		cfgExtDel := strings.ReplaceAll(cfgExt, "contracts:\n  - proto/service.proto\n", "")
		repDel, err := runMemAudit(t, r, cfgExt, cfgExtDel, filesExt, filesExtDel)
		if err != nil {
			t.Fatalf("Audit(del ext) failed: %v", err)
		}
		if countSignalKindForModule(repDel.Signals, fact.SignalDeletedSurface, "api") == 0 {
			t.Errorf("expected DELETED_SURFACE on api: %+v", repDel.Signals)
		}
		if countSignalKindForModule(repDel.Signals, fact.SignalDeletedSurface, "consumer") != 0 {
			t.Errorf("consumer must have 0 DELETED_SURFACE on external contract delete: %+v", repDel.Signals)
		}
		if slices.Contains(repDel.RelatedDocs, "docs/system/grandchild/overview.md") {
			t.Errorf("grandchild must not be hit: %v", repDel.RelatedDocs)
		}

		// Cross-version dependency reversal: B has b->a, T has a->b -> asymmetric merge keeps BOTH a and b (never empty)!
		cfgRevB := `trunk: v4
merge_mode: pr
contracts:
  - proto/service.proto
modules:
  a:
    path: a
  b:
    path: b
    depends_on:
      - a
  ca:
    path: ca
    depends_on:
      - a
  cb:
    path: cb
    depends_on:
      - b
`
		cfgRevT := `trunk: v4
merge_mode: pr
contracts:
  - proto/service.proto
modules:
  a:
    path: a
    depends_on:
      - b
  b:
    path: b
  ca:
    path: ca
    depends_on:
      - a
  cb:
    path: cb
    depends_on:
      - b
`
		filesRevB := map[string]string{
			"proto/service.proto":        "v1",
			"a/a.go":                     "package a\n",
			"b/b.go":                     "package b\n",
			"ca/ca.go":                   "package ca\n",
			"cb/cb.go":                   "package cb\n",
			"docs/system/a/overview.md":  "# A [svc](../../../proto/service.proto)\n",
			"docs/system/b/overview.md":  "# B [svc](../../../proto/service.proto)\n",
			"docs/system/ca/overview.md": "# CA\n",
			"docs/system/cb/overview.md": "# CB\n",
		}
		filesRevT := mapsClone(filesRevB)
		filesRevT["proto/service.proto"] = "v2"

		repRev, err := runMemAudit(t, r, cfgRevB, cfgRevT, filesRevB, filesRevT)
		if err != nil {
			t.Fatalf("Audit(reversal) failed: %v", err)
		}
		if !slices.Contains(repRev.RelatedDocs, "docs/system/ca/overview.md") || !slices.Contains(repRev.RelatedDocs, "docs/system/cb/overview.md") {
			t.Errorf("reversal must retain both a and b as owners and notify ca & cb: related=%v signals=%+v", repRev.RelatedDocs, repRev.Signals)
		}

		// Peer drop: B has b->a, T drops b->a while both still link proto/service.proto -> both a & b retained.
		cfgFlatT := `trunk: v4
merge_mode: pr
contracts:
  - proto/service.proto
modules:
  a:
    path: a
  b:
    path: b
  ca:
    path: ca
    depends_on:
      - a
  cb:
    path: cb
    depends_on:
      - b
`
		repFlat, err := runMemAudit(t, r, cfgRevB, cfgFlatT, filesRevB, filesRevT)
		if err != nil {
			t.Fatalf("Audit(flat) failed: %v", err)
		}
		if !slices.Contains(repFlat.RelatedDocs, "docs/system/ca/overview.md") || !slices.Contains(repFlat.RelatedDocs, "docs/system/cb/overview.md") {
			t.Errorf("peer drop with both linking must keep both a and b: related=%v", repFlat.RelatedDocs)
		}

		// Completely unmapped external contract -> SignalUnmappedContract.
		cfgUnmapped := `trunk: v4
merge_mode: pr
contracts:
  - proto/unmapped.proto
modules:
  api:
    path: api
`
		filesUnmappedB := map[string]string{
			"proto/unmapped.proto":        "v1",
			"api/a.go":                    "package api\n",
			"docs/system/api/overview.md": "# API\n",
		}
		filesUnmappedT := mapsClone(filesUnmappedB)
		filesUnmappedT["proto/unmapped.proto"] = "v2"
		repUnm, err := runMemAudit(t, r, cfgUnmapped, cfgUnmapped, filesUnmappedB, filesUnmappedT)
		if err != nil {
			t.Fatalf("Audit(unmapped) failed: %v", err)
		}
		if !hasSignal(repUnm.Signals, fact.SignalUnmappedContract, "", "proto/unmapped.proto") {
			t.Errorf("expected SignalUnmappedContract, got %+v", repUnm.Signals)
		}
	})
}

func TestPrivateImplDenoisingAndDeletedPrivateFallback(t *testing.T) {
	t.Parallel()

	cfg := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
contracts:
  - pkg/big/contract.go
modules:
  big:
    path: pkg/big
`
	baseFiles := map[string]string{
		"pkg/big/contract.go":              "package big\n",
		"pkg/big/helper.go":                "package big\n",
		"pkg/big/other.go":                 "package big\n",
		"docs/system/big/overview.md":      "# Big Overview\n",
		"docs/system/big/contract-page.md": "# Contract\n\nSee [c](../../../pkg/big/contract.go).\n",
	}
	for i := 1; i <= 10; i++ {
		baseFiles[fmt.Sprintf("docs/system/big/leaf-%02d.md", i)] = fmt.Sprintf("# Leaf %02d\n", i)
	}

	// Delete unlinked private helper.go -> falls back to OverviewDocs U ContractLinkedDocs, 10 leaves omitted, 0 DELETED_SURFACE!
	r := newMemGitRunner()
	filesT := mapsClone(baseFiles)
	delete(filesT, "pkg/big/helper.go")

	rep, err := runMemAudit(t, r, cfg, cfg, baseFiles, filesT)
	if err != nil {
		t.Fatalf("Audit failed: %v", err)
	}
	if !slices.Contains(rep.RelatedDocs, "docs/system/big/overview.md") || !slices.Contains(rep.RelatedDocs, "docs/system/big/contract-page.md") {
		t.Errorf("expected overview & contract-page in RelatedDocs, got %v", rep.RelatedDocs)
	}
	if len(rep.OmittedLeafDocs) != 10 {
		t.Errorf("expected 10 omitted leaf docs, got %d (%v)", len(rep.OmittedLeafDocs), rep.OmittedLeafDocs)
	}
	if countSignalKindForModule(rep.Signals, fact.SignalDeletedSurface, "") != 0 {
		t.Errorf("deleting unlinked private helper must not emit DELETED_SURFACE: %+v", rep.Signals)
	}
}

func TestFactSourceCandidatesFollowOwnership(t *testing.T) {
	t.Parallel()
	cfg := "trunk: v4\nmodules:\n  app:\n    path: pkg/app\n"
	files := map[string]string{"pkg/app/main.go": "package app", "pkg/app/keep.go": "package app"}
	// A config-only rename changes ownership even when all source blobs match.
	rep, err := runMemAudit(t, newMemGitRunner(), cfg, strings.Replace(cfg, "  app:", "  renamed:", 1), files, files)
	if err != nil || !slices.Equal(rep.ImpactedSources, []string{"pkg/app/keep.go", "pkg/app/main.go"}) {
		t.Fatalf("config-only reassignment: sources=%v err=%v", rep.ImpactedSources, err)
	}
	// A file move must keep both endpoints and exclude incidental documentation.
	moved := map[string]string{"pkg/app/new.go": "package app", "pkg/app/keep.go": "package app", "docs/guide.md": "# Guide"}
	rep, err = runMemAudit(t, newMemGitRunner(), cfg, cfg, files, moved)
	if err != nil || !slices.Equal(rep.ImpactedSources, []string{"pkg/app/main.go", "pkg/app/new.go"}) {
		t.Fatalf("source move: sources=%v err=%v", rep.ImpactedSources, err)
	}
}

func TestDeletedSurfaceWholeModuleAndSilentStrip(t *testing.T) {
	t.Parallel()

	cfgB := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  oldmod:
    path: pkg/oldmod
  keep:
    path: pkg/keep
`
	cfgT := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  keep:
    path: pkg/keep
`
	filesB := map[string]string{
		"pkg/oldmod/old.go":              "package oldmod\n",
		"pkg/keep/keep.go":               "package keep\n",
		"pkg/keep/tracked.go":            "package keep\n",
		"docs/system/oldmod/overview.md": "# Old Mod\n",
		"docs/system/keep/overview.md":   "# Keep\n\nSee [tracked](../../../pkg/keep/tracked.go).\n",
	}
	filesT := map[string]string{
		"pkg/keep/keep.go":               "package keep\n",
		"docs/system/oldmod/overview.md": "# Old Mod\n", // zombie doc survives!
		"docs/system/keep/overview.md":   "# Keep\n",    // silently stripped link to deleted tracked.go!
	}

	r := newMemGitRunner()
	rep, err := runMemAudit(t, r, cfgB, cfgT, filesB, filesT)
	if err != nil {
		t.Fatalf("Audit failed: %v", err)
	}
	if countSignalKindForModule(rep.Signals, fact.SignalDeletedSurface, "oldmod") == 0 {
		t.Errorf("expected DELETED_SURFACE ③ for removed module with surviving zombie doc: %+v", rep.Signals)
	}
	if !slices.Contains(rep.PrimaryDocs, "docs/system/oldmod/overview.md") {
		t.Errorf("zombie doc must be promoted to PrimaryDocs: %v", rep.PrimaryDocs)
	}
	if !hasSignal(rep.Signals, fact.SignalDeletedSurface, "", "docs/system/keep/overview.md") {
		t.Errorf("expected DELETED_SURFACE ④ for silently stripped exact tracked source: %+v", rep.Signals)
	}
}

func TestFactDigestCompletenessAndCrossViewInheritance(t *testing.T) {
	t.Parallel()

	cfg1 := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
review_rules:
  - docs/rules.md
modules:
  app:
    path: pkg/app
    test_cmd: "go test ./pkg/app"
  other:
    path: pkg/other
    test_cmd: "go test ./pkg/other"
`
	filesB := map[string]string{
		"pkg/app/app.go":                "package app\nfunc A() int { return 1 }\n",
		"pkg/other/o.go":                "package other\n",
		"docs/system/app/overview.md":   "# App\n",
		"docs/system/other/overview.md": "# Other\n",
		"docs/rules.md":                 "# Rules v1\n",
	}
	filesT := mapsClone(filesB)
	filesT["pkg/app/app.go"] = "package app\nfunc A() int { return 2 }\n"

	r := newMemGitRunner()
	repBase, err := runMemAudit(t, r, cfg1, cfg1, filesB, filesT)
	if err != nil {
		t.Fatalf("Audit failed: %v", err)
	}
	if repBase.FactDigest == "" {
		t.Fatal("expected non-empty FactDigest")
	}

	// Unrelated config keys & unrelated module test_cmd & isolated files MUST keep FactDigest byte-identical.
	cfgUnrelated := strings.ReplaceAll(cfg1, `test_cmd: "go test ./pkg/other"`, `test_cmd: "go test -race ./pkg/other"`)
	cfgUnrelated = strings.ReplaceAll(cfgUnrelated, "merge_mode: pr", "merge_mode: local")
	filesUnrelated := mapsClone(filesT)
	filesUnrelated["CHANGELOG.md"] = "# Changelog\n\n## Unreleased\n\n- unrelated\n"
	filesUnrelated["pkg/app/app_test.go"] = "package app\n"
	repSame, err := runMemAudit(t, r, cfg1, cfgUnrelated, filesB, filesUnrelated)
	if err != nil {
		t.Fatalf("Audit(unrelated) failed: %v", err)
	}
	if repSame.FactDigest != repBase.FactDigest {
		t.Fatalf("FactDigest drifted on unrelated config/file edits: got %q, want %q", repSame.FactDigest, repBase.FactDigest)
	}

	// Changing review_rules content MUST update FactDigest.
	filesRule := mapsClone(filesT)
	filesRule["docs/rules.md"] = "# Rules v2\n"
	repRule, err := runMemAudit(t, r, cfg1, cfg1, filesB, filesRule)
	if err != nil {
		t.Fatalf("Audit(rule) failed: %v", err)
	}
	if repRule.FactDigest == repBase.FactDigest {
		t.Fatal("FactDigest must change when review_rules content changes")
	}
	if !hasSignal(repRule.Signals, fact.SignalReviewRulesChanged, "", "") {
		t.Errorf("expected SignalReviewRulesChanged, got %+v", repRule.Signals)
	}

	// Changing base_oid (e.g. merge --ours) MUST update FactDigest.
	filesB2 := mapsClone(filesB)
	filesB2["pkg/app/app.go"] = "package app\nfunc A() int { return 999 }\n"
	repBaseOID, err := runMemAudit(t, r, cfg1, cfg1, filesB2, filesT)
	if err != nil {
		t.Fatalf("Audit(base_oid) failed: %v", err)
	}
	if repBaseOID.FactDigest == repBase.FactDigest {
		t.Fatal("FactDigest must change when base_oid changes")
	}

	// Changing SourceRoots / DisposableIgnored MUST update FactDigest.
	cfgSR := strings.ReplaceAll(cfg1, "source_roots:\n  - pkg", "source_roots:\n  - pkg\n  - cmd")
	repSR, err := runMemAudit(t, r, cfg1, cfgSR, filesB, filesT)
	if err != nil {
		t.Fatalf("Audit(source_roots) failed: %v", err)
	}
	if repSR.FactDigest == repBase.FactDigest {
		t.Fatal("FactDigest must change when source_roots changes")
	}
}

func TestBlobLoaderR1ConcurrentMismatchOrdinaryIOAndReuse(t *testing.T) {
	t.Parallel()

	t.Run("R1 unstored W concurrent modification + missing cat-file returns ERR_FACT_FAILED across PopulateDocs and lookupAnchors", func(t *testing.T) {
		dir := t.TempDir()
		docPath := filepath.Join(dir, "docs", "system", "app", "overview.md")
		targetDoc := filepath.Join(dir, "README.md")
		if err := os.MkdirAll(filepath.Dir(docPath), 0o755); err != nil {
			t.Fatal(err)
		}
		origOverview := []byte("# App\n\nSee [sec](../../../README.md#sec).\n")
		origReadme := []byte("# Readme\n\n## sec\n")
		if err := os.WriteFile(docPath, origOverview, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(targetDoc, origReadme, 0o644); err != nil {
			t.Fatal(err)
		}

		// Snapshot W OIDs before concurrent edits (unstored in memGitRunner => cat-file returns missing).
		wEntries := map[string]gitprobe.TreeEntry{
			"pkg/app/a.go":                {Mode: "100644", OID: blobOID([]byte("package app\n"))},
			"docs/system/app/overview.md": {Mode: "100644", OID: blobOID(origOverview)},
			"README.md":                   {Mode: "100644", OID: blobOID(origReadme)},
		}
		probe := gitprobe.ProbeResult{
			B: gitprobe.NewTreeView(nil),
			H: gitprobe.NewTreeView(nil),
			W: gitprobe.NewTreeView(wEntries),
		}
		cfg := mustParseCfg(t, "trunk: v4\nmodules:\n  app:\n    path: pkg/app\n")

		// Case A: overview.md modified concurrently (PopulateDocs Pass 2 wraps ErrInternal -> ConcurrentErr intercepts ErrFactFailed).
		if err := os.WriteFile(docPath, []byte("# App mutated concurrently\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		r := newMemGitRunner()
		loader := fact.NewBlobLoader(dir, probe, r)
		idx := factindex.BuildTreeOnly(cfg, probe.W)
		popErr := idx.PopulateDocs(loader.WorktreeReader(), idx.FactDocs)
		if popErr == nil {
			t.Fatal("expected PopulateDocs error on mutated overview.md")
		}
		cErr := loader.ConcurrentErr()
		if cErr == nil {
			t.Fatal("expected loader.ConcurrentErr() != nil")
		}
		testutil.AssertErrCode(t, cErr, errcode.ErrFactFailed)

		// Case B: overview.md matches disk, but anchor target README.md mutated concurrently ->
		// lookupAnchors swallows error so PopulateDocs returns nil, yet loader.ConcurrentErr() MUST catch ERR_FACT_FAILED!
		if err := os.WriteFile(docPath, origOverview, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(targetDoc, []byte("# Readme mutated concurrently\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		loader2 := fact.NewBlobLoader(dir, probe, r)
		idx2 := factindex.BuildTreeOnly(cfg, probe.W)
		popErr2 := idx2.PopulateDocs(loader2.WorktreeReader(), idx2.FactDocs)
		if popErr2 != nil {
			t.Fatalf("expected lookupAnchors to swallow error (nil), got %v", popErr2)
		}
		cErr2 := loader2.ConcurrentErr()
		if cErr2 == nil {
			t.Fatal("expected loader2.ConcurrentErr() != nil for lookupAnchors concurrent mismatch")
		}
		testutil.AssertErrCode(t, cErr2, errcode.ErrFactFailed)

		// Case C: check.Run(ModeBranch) with lookupAnchors swallow (README.md unchanged between B and W,
		// so only overview.md enters directDocs and README.md is read lazily via lookupAnchors -> check.Run returns nil!)
		probeAnchor := gitprobe.ProbeResult{
			B: gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
				"README.md": {Mode: "100644", OID: blobOID(origReadme)},
			}),
			H: gitprobe.NewTreeView(wEntries),
			W: gitprobe.NewTreeView(wEntries),
		}
		loader3 := fact.NewBlobLoader(dir, probeAnchor, r)
		_, chkErr := check.Run(check.Input{
			Mode:       check.ModeBranch,
			Config:     cfg,
			BaseTree:   probeAnchor.B,
			TargetTree: probeAnchor.W,
			CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{"docs/system/app/overview.md"}},
			ReadBlob:   loader3.WorktreeReader(),
		})
		if chkErr != nil {
			t.Fatalf("expected check.Run nil due to lookupAnchors swallow, got %v", chkErr)
		}
		if cErr3 := loader3.ConcurrentErr(); cErr3 == nil {
			t.Fatal("expected loader3.ConcurrentErr() != nil after check.Run")
		} else {
			testutil.AssertErrCode(t, cErr3, errcode.ErrFactFailed)
		}

		// Case D: Unstored file concurrently deleted -> ERR_FACT_FAILED.
		if err := os.Remove(docPath); err != nil {
			t.Fatal(err)
		}
		loader4 := fact.NewBlobLoader(dir, probe, r)
		_, readErr := loader4.WorktreeReader()("docs/system/app/overview.md")
		testutil.AssertErrCode(t, readErr, errcode.ErrFactFailed)
		testutil.AssertErrCode(t, loader4.ConcurrentErr(), errcode.ErrFactFailed)

		// Case E: Fresh loader after restoring files has ZERO cross-call residual error.
		if err := os.WriteFile(docPath, origOverview, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(targetDoc, origReadme, 0o644); err != nil {
			t.Fatal(err)
		}
		loader5 := fact.NewBlobLoader(dir, probe, r)
		idx5 := factindex.BuildTreeOnly(cfg, probe.W)
		if err := idx5.PopulateDocs(loader5.WorktreeReader(), idx5.FactDocs); err != nil {
			t.Fatalf("recovery PopulateDocs failed: %v", err)
		}
		if loader5.ConcurrentErr() != nil {
			t.Fatalf("recovery ConcurrentErr = %v, want nil", loader5.ConcurrentErr())
		}
	})

	t.Run("R1 ordinary OS/symlink/cat-file errors stay ERR_INTERNAL and never set ConcurrentErr", func(t *testing.T) {
		dir := t.TempDir()
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(outside, "secret.md"), []byte("# secret\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(dir, "docs")); err != nil {
			t.Fatal(err)
		}

		// 1) Ancestor symlink escape -> ERR_INTERNAL, ConcurrentErr == nil.
		wEntries := map[string]gitprobe.TreeEntry{
			"docs/secret.md": {Mode: "100644", OID: blobOID([]byte("# secret\n"))},
		}
		probe := gitprobe.ProbeResult{W: gitprobe.NewTreeView(wEntries)}
		r := newMemGitRunner()
		loader := fact.NewBlobLoader(dir, probe, r)
		_, err := loader.WorktreeReader()("docs/secret.md")
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
		if loader.ConcurrentErr() != nil {
			t.Fatalf("symlink escape must not set ConcurrentErr, got %v", loader.ConcurrentErr())
		}

		// 2) cat-file --batch non-zero exit after mismatch -> ERR_INTERNAL, ConcurrentErr == nil.
		dir2 := t.TempDir()
		p2 := filepath.Join(dir2, "a.md")
		if err := os.WriteFile(p2, []byte("mutated"), 0o644); err != nil {
			t.Fatal(err)
		}
		probe2 := gitprobe.ProbeResult{
			W: gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
				"a.md": {Mode: "100644", OID: blobOID([]byte("original"))},
			}),
		}
		rFail := newMemGitRunner()
		rFail.exitRC = 128
		rFail.stderr = "fatal: git object db corrupted"
		loader2 := fact.NewBlobLoader(dir2, probe2, rFail)
		_, err2 := loader2.WorktreeReader()("a.md")
		testutil.AssertErrCode(t, err2, errcode.ErrInternal)
		if loader2.ConcurrentErr() != nil {
			t.Fatalf("cat-file failure must not set ConcurrentErr, got %v", loader2.ConcurrentErr())
		}

		// 3) Permission denied (chmod 000) when not running as root -> ordinary I/O, ConcurrentErr == nil.
		if os.Geteuid() != 0 {
			dir3 := t.TempDir()
			p3 := filepath.Join(dir3, "noaccess.md")
			if err := os.WriteFile(p3, []byte("hello"), 0o000); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = os.Chmod(p3, 0o644) }()
			probe3 := gitprobe.ProbeResult{
				W: gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
					"noaccess.md": {Mode: "100644", OID: blobOID([]byte("hello"))},
				}),
			}
			loader3 := fact.NewBlobLoader(dir3, probe3, newMemGitRunner())
			_, err3 := loader3.WorktreeReader()("noaccess.md")
			if err3 == nil || !errors.Is(err3, os.ErrPermission) {
				t.Fatalf("expected os.ErrPermission, got %v", err3)
			}
			if loader3.ConcurrentErr() != nil {
				t.Fatalf("permission error must not set ConcurrentErr, got %v", loader3.ConcurrentErr())
			}
		}
	})

	t.Run("R1 race safety under concurrent workers and same (path, oid) ParsedDocs reuse", func(t *testing.T) {
		dir := t.TempDir()
		entries := make(map[string]gitprobe.TreeEntry, 16)
		for i := 0; i < 16; i++ {
			rel := fmt.Sprintf("docs/system/m/d%02d.md", i)
			full := filepath.Join(dir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte("mutated-content"), 0o644); err != nil {
				t.Fatal(err)
			}
			entries[rel] = gitprobe.TreeEntry{Mode: "100644", OID: blobOID([]byte(fmt.Sprintf("orig-%d", i)))}
		}
		probe := gitprobe.ProbeResult{W: gitprobe.NewTreeView(entries)}
		loader := fact.NewBlobLoader(dir, probe, newMemGitRunner())
		var wg sync.WaitGroup
		for p := range entries {
			p := p
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = loader.WorktreeReader()(p)
			}()
		}
		wg.Wait()
		if loader.ConcurrentErr() == nil {
			t.Fatal("expected ConcurrentErr under concurrent mismatch")
		}
		testutil.AssertErrCode(t, loader.ConcurrentErr(), errcode.ErrFactFailed)

		// Verify factindex.PopulateDocs skips re-reading pre-populated ParsedDocs.
		var reads atomic.Int32
		cfg := mustParseCfg(t, "trunk: v4\nmodules:\n  a:\n    path: pkg/a\n")
		tree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
			"docs/system/a/overview.md": {Mode: "100644", OID: blobOID([]byte("# A\n"))},
		})
		countingReader := func(p string) ([]byte, error) {
			reads.Add(1)
			return []byte("# A\n"), nil
		}
		idx1 := factindex.BuildTreeOnly(cfg, tree)
		if err := idx1.PopulateDocs(countingReader, idx1.FactDocs); err != nil {
			t.Fatal(err)
		}
		idx2 := factindex.BuildTreeOnly(cfg, tree)
		idx2.ParsedDocs["docs/system/a/overview.md"] = idx1.ParsedDocs["docs/system/a/overview.md"]
		if err := idx2.PopulateDocs(countingReader, idx2.FactDocs); err != nil {
			t.Fatal(err)
		}
		if reads.Load() != 1 {
			t.Fatalf("readBlob called %d times, want 1 (ParsedDocs pre-fill reuse)", reads.Load())
		}
	})
}

func TestCandidateHeadConfigAndBlobIsolation(t *testing.T) {
	t.Parallel()

	r := newMemGitRunner()
	badHeadCfg := "trunk: v4\nmodel: forbidden-user-key\n"
	goodWorkCfg := "trunk: v4\nmodules:\n  app:\n    path: pkg/app\n"

	hTree := makeTree(r, map[string]string{
		".mdf/config.yaml":            badHeadCfg,
		"pkg/app/app.go":              "package app\n",
		"docs/system/app/overview.md": "# App\n",
	})
	wTree := makeTree(r, map[string]string{
		".mdf/config.yaml":            goodWorkCfg,
		"pkg/app/app.go":              "package app\n",
		"docs/system/app/overview.md": "# App\n",
	})
	probe := gitprobe.ProbeResult{
		B:            wTree,
		H:            hTree,
		W:            wTree,
		HistoryBlobs: map[string][]byte{"H:.mdf/config.yaml": []byte(badHeadCfg)},
	}
	loader := fact.NewBlobLoader("", probe, r)
	_, _, _, _, err := fact.ResolveConfigs(probe, mustParseCfg(t, goodWorkCfg), fact.CandidateHead, loader)
	if err == nil {
		t.Fatal("expected ERR_CONFIG_INVALID for corrupted H:.mdf/config.yaml")
	}
	testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)

	// Historical B:.mdf/config.yaml corrupted falls back conservatively without blocking.
	probeBadB := gitprobe.ProbeResult{
		B:            hTree,
		H:            wTree,
		W:            wTree,
		HistoryBlobs: map[string][]byte{"B:.mdf/config.yaml": []byte(badHeadCfg)},
	}
	loaderB := fact.NewBlobLoader("", probeBadB, r)
	_, cfgB, baseValid, baseCorrupted, err := fact.ResolveConfigs(probeBadB, mustParseCfg(t, goodWorkCfg), fact.CandidateWorktree, loaderB)
	if err != nil {
		t.Fatalf("corrupted B config must not error: %v", err)
	}
	if baseValid || !baseCorrupted || !reflect.DeepEqual(cfgB.FactRoots, config.DefaultFactRoots) {
		t.Fatalf("unexpected base fallback: valid=%v corrupted=%v cfgB=%+v", baseValid, baseCorrupted, cfgB)
	}
}

func TestResolveConfigsHeadTOCTOUAndRepeatedWMutations(t *testing.T) {
	t.Parallel()

	headCfgA := "trunk: v4\ncontracts:\n  - pkg/api/v1.go\nmodules:\n  api:\n    path: pkg/api\n"
	staleWorkCfgB := "trunk: v4\ncontracts:\n  - pkg/dirty/stale.go\nmodules:\n  dirty:\n    path: pkg/dirty\n"
	mutatedDiskC := "trunk: v4\ncontracts:\n  - pkg/other/c.go\nmodules:\n  other:\n    path: pkg/other\n"
	mutatedDiskD := "trunk: v4\ncontracts:\n  - pkg/other/d.go\nmodules:\n  other2:\n    path: pkg/other2\n"

	parsedA := mustParseCfg(t, headCfgA)
	parsedB := mustParseCfg(t, staleWorkCfgB)
	parsedC := mustParseCfg(t, mutatedDiskC)
	parsedD := mustParseCfg(t, mutatedDiskD)

	t.Run("TOCTOU when HistoryBlobs omits H config and W reverts to H OID must parse H bytes not reuse stale workCfg", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, ".mdf", "config.yaml")
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
			t.Fatal(err)
		}
		// t1: disk already reverted to committed A before Probe.
		if err := os.WriteFile(cfgPath, []byte(headCfgA), 0o644); err != nil {
			t.Fatal(err)
		}
		r := newMemGitRunner()
		oidA := r.put([]byte(headCfgA))
		treeA := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
			".mdf/config.yaml": {Mode: "100644", OID: oidA},
		})
		// t2: Probe sees W.OID == H.OID == oidA with no HistoryBlobs["H:.mdf/config.yaml"],
		// while workCfg was parsed at t0 from stale dirty bytes B.
		probe := gitprobe.ProbeResult{
			B:            treeA,
			H:            treeA,
			W:            treeA,
			HistoryBlobs: map[string][]byte{},
		}
		loader := fact.NewBlobLoader(dir, probe, r)
		cfgT, cfgB, baseValid, baseCorrupted, err := fact.ResolveConfigs(probe, parsedB, fact.CandidateHead, loader)
		if err != nil {
			t.Fatalf("ResolveConfigs failed: %v", err)
		}
		if !baseValid || baseCorrupted {
			t.Fatalf("baseValid=%v baseCorrupted=%v, want true/false", baseValid, baseCorrupted)
		}
		if !reflect.DeepEqual(cfgT.Contracts, parsedA.Contracts) || !reflect.DeepEqual(cfgT.Modules, parsedA.Modules) {
			t.Fatalf("ResolveConfigs wrongly reused stale workCfg:\ngot  contracts=%v modules=%v\nwant contracts=%v modules=%v",
				cfgT.Contracts, cfgT.Modules, parsedA.Contracts, parsedA.Modules)
		}
		if !reflect.DeepEqual(cfgB.Contracts, parsedA.Contracts) {
			t.Fatalf("cfgB contracts = %v, want %v", cfgB.Contracts, parsedA.Contracts)
		}
	})

	t.Run("repeated W mutations while H stays fixed always resolve H real bytes", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, ".mdf", "config.yaml")
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
			t.Fatal(err)
		}
		r := newMemGitRunner()
		oidA := r.put([]byte(headCfgA))
		treeH := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
			".mdf/config.yaml": {Mode: "100644", OID: oidA},
		})

		type step struct {
			name      string
			diskBytes *string // nil => removed from disk
			wOID      string  // "" => absent in probe.W
			workCfg   config.RepoConfig
		}
		sA, sC, sD := headCfgA, mutatedDiskC, mutatedDiskD
		steps := []step{
			{name: "W=A_staleWorkB", diskBytes: &sA, wOID: oidA, workCfg: parsedB},
			{name: "W_postProbeMutatedToC_probeStillA", diskBytes: &sC, wOID: oidA, workCfg: parsedB},
			{name: "W_changedToD_diffOID", diskBytes: &sD, wOID: blobOID([]byte(mutatedDiskD)), workCfg: parsedD},
			{name: "W_deleted", diskBytes: nil, wOID: "", workCfg: config.DefaultRepoConfig()},
			{name: "W_revertedToA_staleWorkC", diskBytes: &sA, wOID: oidA, workCfg: parsedC},
		}
		for _, tc := range steps {
			if tc.diskBytes == nil {
				_ = os.Remove(cfgPath)
			} else if err := os.WriteFile(cfgPath, []byte(*tc.diskBytes), 0o644); err != nil {
				t.Fatal(err)
			}
			var wEntries map[string]gitprobe.TreeEntry
			if tc.wOID != "" {
				wEntries = map[string]gitprobe.TreeEntry{
					".mdf/config.yaml": {Mode: "100644", OID: tc.wOID},
				}
			}
			probe := gitprobe.ProbeResult{
				B:            treeH,
				H:            treeH,
				W:            gitprobe.NewTreeView(wEntries),
				HistoryBlobs: map[string][]byte{},
			}
			loader := fact.NewBlobLoader(dir, probe, r)
			cfgT, _, _, _, err := fact.ResolveConfigs(probe, tc.workCfg, fact.CandidateHead, loader)
			if err != nil {
				t.Fatalf("step %s: ResolveConfigs failed: %v", tc.name, err)
			}
			if loader.ConcurrentErr() != nil {
				t.Fatalf("step %s: HeadReader must never set ConcurrentErr, got %v", tc.name, loader.ConcurrentErr())
			}
			if !reflect.DeepEqual(cfgT.Contracts, parsedA.Contracts) || !reflect.DeepEqual(cfgT.Modules, parsedA.Modules) {
				t.Fatalf("step %s: got contracts=%v modules=%v, want H contracts=%v modules=%v",
					tc.name, cfgT.Contracts, cfgT.Modules, parsedA.Contracts, parsedA.Modules)
			}
		}
	})

	t.Run("corrupted H config with W matching H OID and valid stale workCfg still returns ERR_CONFIG_INVALID", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, ".mdf", "config.yaml")
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
			t.Fatal(err)
		}
		badHeadCfg := "trunk: v4\nmodel: forbidden-in-repo-cfg\n"
		if err := os.WriteFile(cfgPath, []byte(badHeadCfg), 0o644); err != nil {
			t.Fatal(err)
		}
		r := newMemGitRunner()
		badOID := r.put([]byte(badHeadCfg))
		treeBad := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
			".mdf/config.yaml": {Mode: "100644", OID: badOID},
		})
		probe := gitprobe.ProbeResult{
			B:            treeBad,
			H:            treeBad,
			W:            treeBad,
			HistoryBlobs: map[string][]byte{},
		}
		loader := fact.NewBlobLoader(dir, probe, r)
		_, _, _, _, err := fact.ResolveConfigs(probe, parsedA, fact.CandidateHead, loader)
		if err == nil {
			t.Fatal("expected ERR_CONFIG_INVALID for corrupted H config even when workCfg was valid")
		}
		testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
	})
}

func TestStoreSectionIsolationAndCorruptionSelfHeal(t *testing.T) {
	t.Parallel()

	commonDir := t.TempDir()
	slug := "feat-fact-store"

	// Pre-populate unrelated sections ("verify", "review", "worktree").
	st, err := store.Open(commonDir, slug)
	if err != nil {
		t.Fatal(err)
	}
	verifyRaw := json.RawMessage(`{"version":1,"passed":true}`)
	reviewRaw := json.RawMessage(`{"version":1,"code_digest":"sha256:abc"}`)
	if _, err := st.UpdateSection("verify", func(json.RawMessage, bool) (json.RawMessage, error) { return verifyRaw, nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateSection("review", func(json.RawMessage, bool) (json.RawMessage, error) { return reviewRaw, nil }); err != nil {
		t.Fatal(err)
	}
	beforeV, _, _, err := st.ReadSection("verify")
	if err != nil {
		t.Fatal(err)
	}
	beforeR, _, _, err := st.ReadSection("review")
	if err != nil {
		t.Fatal(err)
	}

	r := newMemGitRunner()
	cfg := "trunk: v4\nsource_roots:\n  - pkg\nmodules:\n  app:\n    path: pkg/app\n"
	filesB := map[string]string{
		"pkg/app/app.go":              "package app\nfunc X() int { return 1 }\n",
		"docs/system/app/overview.md": "# App\n",
	}
	filesT := mapsClone(filesB)
	filesT["pkg/app/app.go"] = "package app\nfunc X() int { return 2 }\n"
	probe := gitprobe.ProbeResult{
		Repo:      gitprobe.RepoInfo{CommonDir: commonDir},
		Branch:    "feat/fact-store",
		BaseState: gitprobe.BaseResolved,
		BaseOID:   strings.Repeat("1", 40),
		HeadOID:   strings.Repeat("2", 40),
		B:         makeTree(r, mergeCfg(filesB, cfg)),
		H:         makeTree(r, mergeCfg(filesT, cfg)),
		W:         makeTree(r, mergeCfg(filesT, cfg)),
	}
	opts := fact.Options{
		Repo:            gitprobe.RepoInfo{CommonDir: commonDir},
		EffectiveConfig: config.EffectiveConfig{Repo: mustParseCfg(t, cfg), TargetRef: "v4"},
		Probe:           probe,
		DeliverySlug:    slug,
		Candidate:       fact.CandidateWorktree,
		Loader:          fact.NewBlobLoader("", probe, r),
	}

	// First Audit -> needs_audit.
	rep1, hint1, err := fact.Audit(opts)
	if err != nil {
		t.Fatalf("Audit 1 failed: %v", err)
	}
	if rep1.Status != fact.StatusNeedsAudit || rep1.Cached || hint1 == nil || hint1.Role != "fact_audit" || !hint1.ReadOnly {
		t.Fatalf("unexpected Audit 1 result: rep=%+v hint=%+v", rep1, hint1)
	}

	// RecordClean writes "fact" section ONLY; "verify" and "review" remain byte-identical.
	opts.Loader = fact.NewBlobLoader("", probe, r)
	repRec, err := fact.RecordClean(opts, "verified semantics")
	if err != nil {
		t.Fatalf("RecordClean failed: %v", err)
	}
	if repRec.Status != fact.StatusPassed {
		t.Fatalf("RecordClean status = %q, want passed", repRec.Status)
	}

	gotV, okV, _, err := st.ReadSection("verify")
	if err != nil || !okV || !bytes.Equal(gotV, beforeV) {
		t.Fatalf("verify section mutated: got=%s want=%s err=%v", gotV, beforeV, err)
	}
	gotR, okR, _, err := st.ReadSection("review")
	if err != nil || !okR || !bytes.Equal(gotR, beforeR) {
		t.Fatalf("review section mutated: got=%s want=%s err=%v", gotR, beforeR, err)
	}

	// Second Audit on W AND on H (cross-view inheritance!) -> cached pass!
	opts.Loader = fact.NewBlobLoader("", probe, r)
	rep2, hint2, err := fact.Audit(opts)
	if err != nil {
		t.Fatalf("Audit 2 failed: %v", err)
	}
	if rep2.Status != fact.StatusPassed || !rep2.Cached || hint2 != nil {
		t.Fatalf("expected cached pass, got rep=%+v hint=%+v", rep2, hint2)
	}
	optsH := opts
	optsH.Candidate = fact.CandidateHead
	optsH.Loader = fact.NewBlobLoader("", probe, r)
	repH, _, err := fact.Audit(optsH)
	if err != nil || repH.Status != fact.StatusPassed || !repH.Cached {
		t.Fatalf("expected W->H cross-view cache inheritance, got rep=%+v err=%v", repH, err)
	}

	// Corrupt store file -> Evaluate falls back silently to needs_audit, RecordClean rebuilds safely.
	if err := os.WriteFile(st.Path(), []byte("{broken json"), 0o644); err != nil {
		t.Fatal(err)
	}
	opts.Loader = fact.NewBlobLoader("", probe, r)
	repCor, _, err := fact.Audit(opts)
	if err != nil || repCor.Status != fact.StatusNeedsAudit || repCor.Cached {
		t.Fatalf("corrupted store must fallback to needs_audit: rep=%+v err=%v", repCor, err)
	}
	opts.Loader = fact.NewBlobLoader("", probe, r)
	if _, err := fact.RecordClean(opts, "rebuilt"); err != nil {
		t.Fatalf("RecordClean rebuild failed: %v", err)
	}
}

func mapsClone(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func mergeCfg(files map[string]string, cfg string) map[string]string {
	out := mapsClone(files)
	out[".mdf/config.yaml"] = cfg
	return out
}

func TestQuickAuditPrepareUpdateImpactNoticeAndOutputPacket(t *testing.T) {
	t.Parallel()

	cfg := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
review_rules:
  - docs/system/app/rules.md
modules:
  app:
    path: pkg/app
    extra_inputs:
      - docs/system/app/overview.md
  undoc:
    path: pkg/undoc
`
	filesB := map[string]string{
		"pkg/app/a.go":                "package app\n",
		"docs/system/app/overview.md": "# App\n",
		"docs/system/app/rules.md":    "# Rules\n",
	}
	filesT := mapsClone(filesB)
	filesT["pkg/undoc/u.go"] = "package undoc\n"
	filesT["pkg/stray.go"] = "package stray\n"
	filesT["docs/system/app/overview.md"] = "# App v2\n"
	filesT["docs/system/app/rules.md"] = "# Rules v2\n"

	r := newMemGitRunner()
	probe := gitprobe.ProbeResult{
		Branch:    "feat/fu-test",
		BaseState: gitprobe.BaseResolved,
		BaseOID:   strings.Repeat("1", 40),
		HeadOID:   strings.Repeat("2", 40),
		B:         makeTree(r, mergeCfg(filesB, cfg)),
		H:         makeTree(r, mergeCfg(filesT, cfg)),
		W:         makeTree(r, mergeCfg(filesT, cfg)),
	}
	opts := fact.Options{
		EffectiveConfig: config.EffectiveConfig{
			Repo: mustParseCfg(t, cfg),
			User: config.UserConfig{
				Stages: map[string][]config.AgentPref{
					"fact_audit": {{Harness: "codex", Model: "neon", Effort: "high"}},
					"implement":  {{Harness: "codex", Model: "carbon"}},
				},
			},
			TargetRef: "v4",
		},
		Probe:     probe,
		Candidate: fact.CandidateWorktree,
		Loader:    fact.NewBlobLoader("", probe, r),
	}

	// Evaluate + QuickAudit (fails due to undocumented module undoc).
	evRep, err := fact.Evaluate(opts)
	if err != nil {
		t.Fatalf("Evaluate failed: %v", err)
	}
	if !hasSignal(evRep.Signals, fact.SignalUndocumentedModule, "undoc", "") {
		t.Errorf("expected SignalUndocumentedModule for undoc: %+v", evRep.Signals)
	}
	if !hasSignal(evRep.Signals, fact.SignalUnownedSource, "", "pkg/stray.go") {
		t.Errorf("expected SignalUnownedSource for pkg/stray.go: %+v", evRep.Signals)
	}
	if len(evRep.ImpactNotice) != 2 {
		t.Errorf("expected 2 impact notices (extra_inputs + review_rules), got %+v", evRep.ImpactNotice)
	}

	optsQ := opts
	optsQ.Loader = fact.NewBlobLoader("", probe, r)
	if _, qErr := fact.QuickAudit(optsQ); qErr == nil {
		t.Fatal("expected QuickAudit to fail with ERR_FACT_FAILED")
	} else {
		testutil.AssertErrCode(t, qErr, errcode.ErrFactFailed)
	}

	// PrepareUpdate with findings & narrow paths + model hint.
	optsU := opts
	optsU.ModelHint = "override-model"
	optsU.NarrowPaths = []string{"docs/system/app"}
	optsU.Loader = fact.NewBlobLoader("", probe, r)
	plan, hint, err := fact.PrepareUpdate(optsU, []fact.CheckFinding{
		{Rule: "dead_link", Path: "docs/system/app/overview.md", Line: 3, Message: "broken"},
		{Rule: "dead_link", Path: "docs/system/other/x.md", Line: 1, Message: "filtered out"},
	})
	if err != nil {
		t.Fatalf("PrepareUpdate failed: %v", err)
	}
	if !plan.NarrowDiagnostic || len(plan.CheckFindings) != 1 || len(plan.SuggestedNewDocs) != 1 || plan.SuggestedNewDocs[0].SuggestedPath != "docs/system/undoc/overview.md" {
		t.Fatalf("unexpected PrepareUpdate plan: %+v", plan)
	}
	if hint == nil || hint.Role != "fact_update" || hint.ReadOnly || len(hint.Agents) != 1 || hint.Agents[0].Model != "override-model" {
		t.Fatalf("unexpected PrepareUpdate hint: %+v", hint)
	}

	// ValidateOutputPath & WriteOutputPacket & BuildOutputSummary.
	repoDir := t.TempDir()
	extDir := t.TempDir()
	repoInfo := gitprobe.RepoInfo{Root: repoDir, GitDir: filepath.Join(repoDir, ".git"), CommonDir: filepath.Join(repoDir, ".git")}
	if _, err := fact.ValidateOutputPath(filepath.Join(repoDir, "out.json"), repoInfo, true); err == nil {
		t.Fatal("expected read-only ValidateOutputPath to reject repo-internal path")
	} else {
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}
	if _, err := fact.ValidateOutputPath(extDir, repoInfo, true); err == nil {
		t.Fatal("expected ValidateOutputPath to reject directory")
	} else {
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}
	outFile := filepath.Join(extDir, "audit.json")
	absOut, err := fact.ValidateOutputPath(outFile, repoInfo, true)
	if err != nil || absOut == "" {
		t.Fatalf("ValidateOutputPath external failed: %v", err)
	}
	sha, err := fact.WriteOutputPacket(absOut, dispatch.Envelope{Command: "fact-audit", OK: true, Data: evRep})
	if err != nil || len(sha) != 64 {
		t.Fatalf("WriteOutputPacket failed: sha=%q err=%v", sha, err)
	}
	sum := fact.BuildOutputSummary(evRep, absOut, sha)
	if sum.OutputPath != absOut || sum.PacketSHA256 != sha || sum.FactDigest != evRep.FactDigest {
		t.Fatalf("unexpected BuildOutputSummary: %+v", sum)
	}

	// SubmoduleDirty blocks RecordClean with ERR_FACT_FAILED.
	dirtyEntries := map[string]gitprobe.TreeEntry{
		".mdf/config.yaml":            {Mode: "100644", OID: r.put([]byte(cfg))},
		"pkg/app/a.go":                {Mode: "100644", OID: r.put([]byte("package app\n"))},
		"pkg/app/sub":                 {Mode: "160000", OID: strings.Repeat("c", 40), SubmoduleDirty: true},
		"docs/system/app/overview.md": {Mode: "100644", OID: r.put([]byte("# App\n"))},
	}
	dirtyProbe := gitprobe.ProbeResult{
		Repo:      gitprobe.RepoInfo{CommonDir: t.TempDir()},
		Branch:    "feat/dirty-sub",
		BaseState: gitprobe.BaseResolved,
		B:         makeTree(r, mergeCfg(filesB, cfg)),
		H:         gitprobe.NewTreeView(dirtyEntries),
		W:         gitprobe.NewTreeView(dirtyEntries),
	}
	optsSub := fact.Options{
		Repo:            dirtyProbe.Repo,
		EffectiveConfig: config.EffectiveConfig{Repo: mustParseCfg(t, cfg), TargetRef: "v4"},
		Probe:           dirtyProbe,
		Candidate:       fact.CandidateWorktree,
		Loader:          fact.NewBlobLoader("", dirtyProbe, r),
	}
	if _, err := fact.RecordClean(optsSub, "attempt"); err == nil {
		t.Fatal("expected ERR_FACT_FAILED on RecordClean with dirty submodule")
	} else {
		testutil.AssertErrCode(t, err, errcode.ErrFactFailed)
	}
}

func TestBlobLoaderCRLFAndPrefetchHeadIsolation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	lfBytes := []byte("# Doc\nline2\n")
	crlfBytes := []byte("# Doc\r\nline2\r\n")
	if err := os.WriteFile(filepath.Join(dir, "doc.md"), crlfBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	r := newMemGitRunner()
	headBytes := []byte("# Head version\n")
	headOID := r.put(headBytes)
	baseBytes := []byte("# Base version\n")
	baseOID := r.put(baseBytes)

	probe := gitprobe.ProbeResult{
		B: gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
			"doc.md": {Mode: "100644", OID: baseOID},
		}),
		H: gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
			"doc.md": {Mode: "100644", OID: headOID},
		}),
		W: gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
			"doc.md": {Mode: "100644", OID: blobOID(lfBytes)},
		}),
	}

	loader := fact.NewBlobLoader(dir, probe, r)
	if err := loader.Prefetch(fact.CandidateHead); err != nil {
		t.Fatalf("Prefetch failed: %v", err)
	}
	if r.callCount() != 1 {
		t.Fatalf("expected 1 batched cat-file call for B+H prefetch, got %d", r.callCount())
	}
	// Second Prefetch is idempotent (0 extra calls).
	if err := loader.Prefetch(fact.CandidateHead); err != nil {
		t.Fatal(err)
	}
	if r.callCount() != 1 {
		t.Fatalf("expected idempotent Prefetch to make 0 extra calls, got %d", r.callCount())
	}

	gotB, err := loader.BaseReader()("doc.md")
	if err != nil || !bytes.Equal(gotB, baseBytes) {
		t.Fatalf("BaseReader = (%q, %v), want %q", gotB, err, baseBytes)
	}
	gotH, err := loader.HeadReader()("doc.md")
	if err != nil || !bytes.Equal(gotH, headBytes) {
		t.Fatalf("HeadReader = (%q, %v), want %q", gotH, err, headBytes)
	}
	// WorktreeReader matches CRLF disk bytes against LF Git blob OID!
	gotW, err := loader.WorktreeReader()("doc.md")
	if err != nil || !bytes.Equal(gotW, crlfBytes) {
		t.Fatalf("WorktreeReader = (%q, %v), want %q", gotW, err, crlfBytes)
	}
	if r.callCount() != 1 {
		t.Fatalf("expected 0 extra cat-file calls after prefetch + hot-disk match, got %d", r.callCount())
	}
}

func TestFactCoverageEdgeCases(t *testing.T) {
	t.Parallel()

	// 1) DeriveDeliverySlug edge cases.
	if got := fact.DeriveDeliverySlug(""); got != "" {
		t.Errorf("DeriveDeliverySlug('') = %q, want ''", got)
	}
	if got := fact.DeriveDeliverySlug("feat/a b/c"); got != "feat-a-b-c" {
		t.Errorf("DeriveDeliverySlug('feat/a b/c') = %q, want feat-a-b-c", got)
	}
	if got := fact.DeriveDeliverySlug("..."); got != "" {
		t.Errorf("DeriveDeliverySlug('...') = %q, want ''", got)
	}

	// 2) Deleted FactDoc causing SignalUndocumentedModule + QuickAudit failure on unmapped contract + RecordClean empty scope + PrepareUpdate empty scope.
	r := newMemGitRunner()
	cfg := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  app:
    path: pkg/app
    docs:
      - docs/system/app-custom.md
  dirmod:
    path: pkg/dirmod
    docs:
      - docs/system/dirmod
`
	filesB := map[string]string{
		"pkg/app/a.go":                   "package app\n",
		"pkg/dirmod/d.go":                "package dirmod\n",
		"docs/system/app-custom.md":      "# App Custom\n",
		"docs/system/dirmod/overview.md": "# Dirmod\n",
	}
	filesT := map[string]string{
		"pkg/app/a.go":    "package app\n",
		"pkg/dirmod/d.go": "package dirmod\n",
		// Both fact docs deleted!
	}
	probe := gitprobe.ProbeResult{
		Repo:      gitprobe.RepoInfo{CommonDir: t.TempDir()},
		Branch:    "feat/del-docs",
		BaseState: gitprobe.BaseResolved,
		B:         makeTree(r, mergeCfg(filesB, cfg)),
		H:         makeTree(r, mergeCfg(filesT, cfg)),
		W:         makeTree(r, mergeCfg(filesT, cfg)),
	}
	opts := fact.Options{
		Repo:            probe.Repo,
		EffectiveConfig: config.EffectiveConfig{Repo: mustParseCfg(t, cfg), TargetRef: "v4"},
		Probe:           probe,
		Candidate:       fact.CandidateWorktree,
		Loader:          fact.NewBlobLoader("", probe, r),
	}
	plan, hint, err := fact.PrepareUpdate(opts, nil)
	if err != nil {
		t.Fatalf("PrepareUpdate failed: %v", err)
	}
	if len(plan.DeletedFactDocs) != 2 || len(plan.SuggestedNewDocs) != 2 || hint == nil {
		t.Fatalf("unexpected PrepareUpdate on deleted docs: plan=%+v hint=%+v", plan, hint)
	}

	// Empty scope RecordClean, QuickAudit, and PrepareUpdate.
	emptyProbe := gitprobe.ProbeResult{
		Repo:      gitprobe.RepoInfo{CommonDir: t.TempDir()},
		Branch:    "feat/empty",
		BaseState: gitprobe.BaseResolved,
		B:         makeTree(r, mergeCfg(filesB, cfg)),
		H:         makeTree(r, mergeCfg(filesB, cfg)),
		W:         makeTree(r, mergeCfg(filesB, cfg)),
	}
	emptyOpts := fact.Options{
		Repo:            emptyProbe.Repo,
		EffectiveConfig: config.EffectiveConfig{Repo: mustParseCfg(t, cfg), TargetRef: "v4"},
		Probe:           emptyProbe,
		Candidate:       fact.CandidateWorktree,
		Loader:          fact.NewBlobLoader("", emptyProbe, r),
	}
	if rep, err := fact.QuickAudit(emptyOpts); err != nil || !rep.EmptyScope || rep.Status != fact.StatusPassed {
		t.Fatalf("QuickAudit empty failed: rep=%+v err=%v", rep, err)
	}
	if rep, err := fact.RecordClean(emptyOpts, "nothing changed"); err != nil || !rep.EmptyScope || rep.Status != fact.StatusPassed {
		t.Fatalf("RecordClean empty failed: rep=%+v err=%v", rep, err)
	}
	if p, h, err := fact.PrepareUpdate(emptyOpts, nil); err != nil || !p.EmptyScope || h != nil {
		t.Fatalf("PrepareUpdate empty failed: plan=%+v hint=%+v err=%v", p, h, err)
	}

	// RecordClean missing slug / commonDir -> ERR_INVALID_USAGE.
	noSlugOpts := opts
	noSlugOpts.Repo = gitprobe.RepoInfo{}
	noSlugOpts.Probe.Branch = ""
	noSlugOpts.Loader = fact.NewBlobLoader("", probe, r)
	if _, err := fact.RecordClean(noSlugOpts, ""); err == nil {
		t.Fatal("expected ERR_INVALID_USAGE when commonDir/slug missing")
	} else {
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}

	// BlobLoader invalid path, missing path, non-regular mode, malformed cat-file output, and ResolveConfigs with H=W disk match & missing .mdf/config.yaml.
	loaderErr := fact.NewBlobLoader("", emptyProbe, r)
	if _, err := loaderErr.WorktreeReader()("../escape"); err == nil {
		t.Fatal("expected error for escaping path")
	}
	if _, err := loaderErr.WorktreeReader()("does/not/exist.md"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist, got %v", err)
	}
	subProbe := gitprobe.ProbeResult{
		W: gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
			"sub": {Mode: "160000", OID: strings.Repeat("d", 40)},
			"x":   {Mode: "100644", OID: strings.Repeat("e", 40)},
		}),
	}
	rBad := newMemGitRunner()
	rBad.badOut = true
	loaderBad := fact.NewBlobLoader("", subProbe, rBad)
	if _, err := loaderBad.WorktreeReader()("sub"); err == nil {
		t.Fatal("expected error for non-regular submodule mode")
	}
	if _, err := loaderBad.WorktreeReader()("x"); err == nil {
		t.Fatal("expected ERR_INTERNAL on malformed cat-file header")
	} else {
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
	}

	// ResolveConfigs when H has no .mdf/config.yaml and B has no .mdf/config.yaml.
	noCfgProbe := gitprobe.ProbeResult{
		B: gitprobe.NewTreeView(nil),
		H: gitprobe.NewTreeView(nil),
		W: gitprobe.NewTreeView(nil),
	}
	cT, cB, bVal, bCor, err := fact.ResolveConfigs(noCfgProbe, config.DefaultRepoConfig(), fact.CandidateHead, fact.NewBlobLoader("", noCfgProbe, r))
	if err != nil || !bVal || bCor || cT.Present || cB.Present {
		t.Fatalf("ResolveConfigs empty trees unexpected: cT=%+v cB=%+v bVal=%v bCor=%v err=%v", cT, cB, bVal, bCor, err)
	}
}

func TestFactNonIOBusinessEdgeBehaviors(t *testing.T) {
	t.Parallel()

	t.Run("Stage 1a+ fast-pass when config unchanged and only isolated/test/ADR files change", func(t *testing.T) {
		cfg := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  app:
    path: pkg/app
`
		filesB := map[string]string{
			"pkg/app/app.go":              "package app\n",
			"pkg/app/app_test.go":         "package app\n",
			"docs/system/app/overview.md": "# App\n",
			"docs/context/adr/001.md":     "# ADR 1\n",
			"CHANGELOG.md":                "# Changelog\n",
			"README.md":                   "# Readme\n",
		}
		filesT := mapsClone(filesB)
		filesT["pkg/app/app_test.go"] = "package app\n// edited test\n"
		filesT["docs/context/adr/001.md"] = "# ADR 1 v2\n"
		filesT["CHANGELOG.md"] = "# Changelog v2\n"
		filesT["README.md"] = "# Readme v2\n"

		r := newMemGitRunner()
		rep, err := runMemAudit(t, r, cfg, cfg, filesB, filesT)
		if err != nil {
			t.Fatalf("Audit failed: %v", err)
		}
		if !rep.EmptyScope || rep.Status != fact.StatusPassed {
			t.Fatalf("expected Stage 1a+ fast-pass EmptyScope=true, got %+v", rep)
		}
		if r.callCount() != 0 {
			t.Fatalf("expected 0 git calls on Stage 1a+ fast-pass, got %d", r.callCount())
		}
	})

	t.Run("docs:none module topology change with 0 docs on both sides stays empty scope", func(t *testing.T) {
		cfgB := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  app:
    path: pkg/app
  util:
    path: pkg/util
    docs: none
`
		cfgT := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  app:
    path: pkg/app
  util:
    path: pkg/util
    docs: none
    depends_on:
      - app
`
		files := map[string]string{
			"pkg/app/a.go":                "package app\n",
			"pkg/util/u.go":               "package util\n",
			"docs/system/app/overview.md": "# App\n",
		}
		r := newMemGitRunner()
		rep, err := runMemAudit(t, r, cfgB, cfgT, files, files)
		if err != nil {
			t.Fatalf("Audit failed: %v", err)
		}
		if !rep.EmptyScope || rep.Status != fact.StatusPassed {
			t.Fatalf("docs:none topology change with 0 docs must be immune (EmptyScope=true), got %+v", rep)
		}
	})

	t.Run("mergeContractOwners cross-view asymmetric Tier-4 prune removes B-only consumer when T upstream links contract", func(t *testing.T) {
		cfg := `trunk: v4
merge_mode: pr
source_roots:
  - api
  - consumer
  - grandchild
fact_roots:
  - docs/system
contracts:
  - proto/ext.proto
modules:
  api:
    path: api
  consumer:
    path: consumer
    depends_on:
      - api
  grandchild:
    path: grandchild
    depends_on:
      - consumer
`
		// In B: only consumer links proto/ext.proto (tierB=4, ownersB=[consumer]).
		// In T: api also links proto/ext.proto (tierT=4, ownersT=[api], since consumer is pruned in T).
		// Asymmetric cross-view merge prunes B's consumer because reachB[consumer][api] && !reachUnion[api][consumer] -> Owners={api}!
		filesB := map[string]string{
			"proto/ext.proto":                    "v1\n",
			"api/a.go":                           "package api\n",
			"consumer/c.go":                      "package consumer\n",
			"grandchild/g.go":                    "package grandchild\n",
			"docs/system/api/overview.md":        "# API\n",
			"docs/system/consumer/overview.md":   "# Consumer\n\nUses [ext](../../../proto/ext.proto).\n",
			"docs/system/grandchild/overview.md": "# Grandchild\n",
		}
		filesT := mapsClone(filesB)
		filesT["proto/ext.proto"] = "v2\n"
		filesT["docs/system/api/overview.md"] = "# API\n\nDefines [ext](../../../proto/ext.proto).\n"

		r := newMemGitRunner()
		rep, err := runMemAudit(t, r, cfg, cfg, filesB, filesT)
		if err != nil {
			t.Fatalf("Audit failed: %v", err)
		}
		if !hasSignal(rep.Signals, fact.SignalUpstreamContractChanged, "consumer", "proto/ext.proto") {
			t.Errorf("expected consumer 1-hop signal from api, got %+v", rep.Signals)
		}
		if slices.Contains(rep.PrimaryDocs, "docs/system/grandchild/overview.md") || slices.Contains(rep.RelatedDocs, "docs/system/grandchild/overview.md") {
			t.Errorf("cross-view Tier-4 prune must exclude consumer from Owners so grandchild is 0-hit: primary=%v related=%v", rep.PrimaryDocs, rep.RelatedDocs)
		}
	})

	t.Run("deleted unlinked private source under removed module falls back to surviving root module (includeRoot=true)", func(t *testing.T) {
		cfgB := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  root:
    path: .
    docs:
      - docs/system/root.md
  oldmod:
    path: pkg/oldmod
`
		cfgT := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  root:
    path: .
    docs:
      - docs/system/root.md
`
		filesB := map[string]string{
			"main.go":                        "package main\n",
			"pkg/oldmod/helper.go":           "package oldmod\n",
			"docs/system/root.md":            "# Root\n",
			"docs/system/oldmod/overview.md": "# Oldmod\n",
		}
		filesT := map[string]string{
			"main.go":             "package main\n",
			"docs/system/root.md": "# Root\n",
			// pkg/oldmod/helper.go and docs/system/oldmod/overview.md both removed -> Rule ③ len(survDocs)==0 skips,
			// and deleted helper.go falls back via longestModulePathMatch(..., includeRoot=true) to surviving root!
		}

		r := newMemGitRunner()
		rep, err := runMemAudit(t, r, cfgB, cfgT, filesB, filesT)
		if err != nil {
			t.Fatalf("Audit failed: %v", err)
		}
		if !slices.Contains(rep.RelatedDocs, "docs/system/root.md") {
			t.Errorf("expected root.md in RelatedDocs via includeRoot fallback, got related=%v primary=%v", rep.RelatedDocs, rep.PrimaryDocs)
		}
		// Since oldmod's docs were also removed (len(survDocs)==0), Rule ③ must NOT emit DELETED_SURFACE for oldmod.
		if countSignalKindForModule(rep.Signals, fact.SignalDeletedSurface, "oldmod") != 0 {
			t.Errorf("removed module with 0 surviving docs must not emit DELETED_SURFACE ③: %+v", rep.Signals)
		}
	})

	t.Run("undocumented contract owner, undocumented direct consumer, and topology change with 0 docs or non-overview docs", func(t *testing.T) {
		cfgB := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
contracts:
  - pkg/api/contract.go
modules:
  api:
    path: pkg/api
  consumer:
    path: pkg/consumer
    depends_on:
      - api
  topo0:
    path: pkg/topo0
  toponoov:
    path: pkg/toponoov
    docs:
      - docs/system/toponoov/detail.md
  topowithov:
    path: pkg/topowithov
`
		cfgT := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
contracts:
  - pkg/api/contract.go
modules:
  api:
    path: pkg/api
  consumer:
    path: pkg/consumer
    depends_on:
      - api
  topo0:
    path: pkg/topo0
    depends_on:
      - api
  toponoov:
    path: pkg/toponoov
    docs:
      - docs/system/toponoov/detail.md
    depends_on:
      - api
  topowithov:
    path: pkg/topowithov
    depends_on:
      - api
`
		filesB := map[string]string{
			"pkg/api/contract.go":                "package api\n",
			"pkg/consumer/c.go":                  "package consumer\n",
			"pkg/topo0/t.go":                     "package topo0\n",
			"pkg/toponoov/t.go":                  "package toponoov\n",
			"pkg/topowithov/t.go":                "package topowithov\n",
			"docs/system/toponoov/detail.md":     "# Topo No Overview\n",
			"docs/system/topowithov/overview.md": "# Topo With Overview\n",
		}
		filesT := mapsClone(filesB)
		filesT["pkg/api/contract.go"] = "package api\n// v2\n"

		r := newMemGitRunner()
		rep, err := runMemAudit(t, r, cfgB, cfgT, filesB, filesT)
		if err != nil {
			t.Fatalf("Audit failed: %v", err)
		}
		for _, mod := range []string{"api", "consumer", "topo0"} {
			if !hasSignal(rep.Signals, fact.SignalUndocumentedModule, mod, "") {
				t.Errorf("expected SignalUndocumentedModule for %q, got %+v", mod, rep.Signals)
			}
		}
		if !slices.Contains(rep.RelatedDocs, "docs/system/toponoov/detail.md") {
			t.Errorf("expected non-overview doc fallback in RelatedDocs for toponoov, got %v", rep.RelatedDocs)
		}
		if !slices.Contains(rep.RelatedDocs, "docs/system/topowithov/overview.md") {
			t.Errorf("expected overview doc in RelatedDocs for topowithov, got %v", rep.RelatedDocs)
		}
	})

	t.Run("config-only topology change on multi-doc module without overview + docs:none topology + QuickAudit pass after doc revision", func(t *testing.T) {
		cfgB := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  base:
    path: pkg/base
  multi:
    path: pkg/multi
  util:
    path: pkg/util
    docs: none
`
		cfgT := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  base:
    path: pkg/base
  multi:
    path: pkg/multi
    depends_on:
      - base
  util:
    path: pkg/util
    docs: none
    depends_on:
      - base
`
		filesB := map[string]string{
			"pkg/base/b.go":                "package base\n",
			"pkg/multi/m.go":               "package multi\n",
			"pkg/util/u.go":                "package util\n",
			"docs/system/base/overview.md": "# Base\n",
			"docs/system/multi/part-a.md":  "# Part A\n",
			"docs/system/multi/part-b.md":  "# Part B\n",
		}
		r := newMemGitRunner()
		// Pure config-only topology change (hits Stage 1 condition 5 false branch, docs:none mcT.DocsNone in Stage 2, and len(ov)==0 fallback).
		repTopo, err := runMemAudit(t, r, cfgB, cfgT, filesB, filesB)
		if err != nil {
			t.Fatalf("Audit(topo) failed: %v", err)
		}
		if !hasSignal(repTopo.Signals, fact.SignalModuleTopologyChanged, "multi", "") {
			t.Errorf("expected SignalModuleTopologyChanged for multi, got %+v", repTopo.Signals)
		}
		if !slices.Contains(repTopo.RelatedDocs, "docs/system/multi/part-a.md") || !slices.Contains(repTopo.RelatedDocs, "docs/system/multi/part-b.md") {
			t.Errorf("expected fallback to all ModuleFactDocs when OverviewDocs is empty, got %v", repTopo.RelatedDocs)
		}
		// QuickAudit passes when DELETED_SURFACE surviving doc IS revised on branch (and multi-doc non-overview private impl fallback).
		cfgDelB := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
contracts:
  - pkg/base/c.go
modules:
  base:
    path: pkg/base
  multi:
    path: pkg/multi
`
		cfgDelT := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
modules:
  base:
    path: pkg/base
  multi:
    path: pkg/multi
`
		fDelB := map[string]string{
			"pkg/base/c.go":                "package base\n",
			"pkg/base/b.go":                "package base\n",
			"pkg/multi/m.go":               "package multi\n",
			"pkg/multi/linked.go":          "package multi\n",
			"docs/system/base/overview.md": "# Base\n",
			"docs/system/multi/part-a.md":  "# Part A\n",
			"docs/system/multi/part-b.md":  "# Part B\n\nSee [linked](../../../pkg/multi/linked.go).\n",
		}
		fDelT := map[string]string{
			"pkg/base/b.go":                "package base\n",
			"pkg/multi/m.go":               "package multi\n// modified\n",
			"pkg/multi/linked.go":          "package multi\n// modified\n",
			"docs/system/base/overview.md": "# Base (updated after contract removal)\n",
			"docs/system/multi/part-a.md":  "# Part A\n",
			"docs/system/multi/part-b.md":  "# Part B\n\nSee [linked](../../../pkg/multi/linked.go).\n",
		}
		qProbe := gitprobe.ProbeResult{
			Branch:       "feat/revised-del",
			BaseState:    gitprobe.BaseResolved,
			B:            makeTree(r, mergeCfg(fDelB, cfgDelB)),
			H:            makeTree(r, mergeCfg(fDelT, cfgDelT)),
			W:            makeTree(r, mergeCfg(fDelT, cfgDelT)),
			HistoryBlobs: map[string][]byte{"B:.mdf/config.yaml": []byte(cfgDelB)},
		}
		qRep, qErr := fact.QuickAudit(fact.Options{
			EffectiveConfig: config.EffectiveConfig{Repo: mustParseCfg(t, cfgDelT), TargetRef: "v4"},
			Probe:           qProbe,
			Candidate:       fact.CandidateWorktree,
			Loader:          fact.NewBlobLoader("", qProbe, r),
		})
		if qErr != nil || qRep.Status != fact.StatusPassed {
			t.Fatalf("QuickAudit should pass once surviving doc is revised: rep=%+v err=%v", qRep, qErr)
		}
		if !slices.Contains(qRep.PrimaryDocs, "docs/system/multi/part-b.md") {
			t.Errorf("expected exact-linked part-b.md in PrimaryDocs, got %v", qRep.PrimaryDocs)
		}
	})

	t.Run("deleted unowned contract + global doc tracking unowned file + partial multi-file deletion + QuickAudit unmapped/path-target", func(t *testing.T) {
		cfgB := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
contracts:
  - proto/orphan.proto
  - proto/unmapped.proto
modules:
  app:
    path: pkg/app
`
		cfgT := `trunk: v4
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
contracts:
  - proto/unmapped.proto
modules:
  app:
    path: pkg/app
`
		filesB := map[string]string{
			"proto/orphan.proto":          "v1\n",
			"proto/unmapped.proto":        "v1\n",
			"pkg/unowned.go":              "package main\n",
			"pkg/app/a.go":                "package app\n",
			"pkg/app/b.go":                "package app\n",
			"docs/system/global.md":       "# Global\n\nLinks [o](../../proto/orphan.proto) and [u](../../pkg/unowned.go).\n",
			"docs/system/app/overview.md": "# App\n\nLinks [a](../../../pkg/app/a.go) and [b](../../../pkg/app/b.go).\n",
		}
		filesT := map[string]string{
			"proto/unmapped.proto":        "v2\n",
			"pkg/app/b.go":                "package app\n",
			"docs/system/global.md":       "# Global\n\nLinks [o](../../proto/orphan.proto) and [u](../../pkg/unowned.go).\n",
			"docs/system/app/overview.md": "# App\n\nLinks [a](../../../pkg/app/a.go) and [b](../../../pkg/app/b.go).\n",
		}

		r := newMemGitRunner()
		probe := gitprobe.ProbeResult{
			Branch:       "feat/edge-del",
			BaseState:    gitprobe.BaseResolved,
			BaseOID:      strings.Repeat("1", 40),
			HeadOID:      strings.Repeat("2", 40),
			B:            makeTree(r, mergeCfg(filesB, cfgB)),
			H:            makeTree(r, mergeCfg(filesT, cfgT)),
			W:            makeTree(r, mergeCfg(filesT, cfgT)),
			HistoryBlobs: map[string][]byte{"B:.mdf/config.yaml": []byte(cfgB)},
		}
		opts := fact.Options{
			EffectiveConfig: config.EffectiveConfig{Repo: mustParseCfg(t, cfgT), TargetRef: "v4"},
			Probe:           probe,
			Candidate:       fact.CandidateWorktree,
			Loader:          fact.NewBlobLoader("", probe, r),
		}
		rep, qErr := fact.QuickAudit(opts)
		if qErr == nil {
			t.Fatal("expected QuickAudit to fail with ERR_FACT_FAILED")
		}
		testutil.AssertErrCode(t, qErr, errcode.ErrFactFailed)
		if !hasSignal(rep.Signals, fact.SignalDeletedSurface, "", "proto/orphan.proto") {
			t.Errorf("expected Rule ① DELETED_SURFACE for unowned proto/orphan.proto: %+v", rep.Signals)
		}
		if !hasSignal(rep.Signals, fact.SignalDeletedSurface, "", "docs/system/global.md") {
			t.Errorf("expected Rule ④ DELETED_SURFACE for global.md tracking deleted unowned file: %+v", rep.Signals)
		}
		if !hasSignal(rep.Signals, fact.SignalDeletedSurface, "app", "docs/system/app/overview.md") {
			t.Errorf("expected Rule ④ DELETED_SURFACE for partial own-tracked deletion on app/overview.md: %+v", rep.Signals)
		}
		if !hasSignal(rep.Signals, fact.SignalUnmappedContract, "", "proto/unmapped.proto") {
			t.Errorf("expected SignalUnmappedContract for proto/unmapped.proto: %+v", rep.Signals)
		}
		if !slices.Contains(rep.PrimaryDocs, "docs/system/global.md") {
			t.Errorf("expected global.md in PrimaryDocs, got %v", rep.PrimaryDocs)
		}
	})
}

func TestFactAuditDistSourceWAndHAndExclusions(t *testing.T) {
	cfgYAML := `trunk: v4
merge_mode: local
source_roots:
  - pkg
  - internal
fact_roots:
  - docs/system
disposable_ignored:
  - pkg/a/dist/ignored
modules:
  dist:
    path: pkg/dist
  a:
    path: pkg/a
  idist:
    path: internal/dist
    docs:
      - docs/system/overview.md
`
	baseFiles := map[string]string{
		"pkg/dist/f.go":             "package dist\n",
		"pkg/dist/api.pb.go":        "package dist\n",
		"pkg/dist/f_test.go":        "package dist\n",
		"pkg/a/dist/out.go":         "package dist\n",
		"pkg/a/dist/ignored/out.js": "var x = 1;\n",
		"pkg/a/vendor/lib.go":       "package vendor\n",
		"pkg/build/out.js":          "var b = 1;\n",
		"pkg/a/build/out.js":        "var ab = 1;\n",
		"internal/dist/upgrade.go":  "package dist\n",
		"docs/system/dist.md":       "# Dist\nSee [f](../../pkg/dist/f.go).\n",
		"docs/system/dist/gen.md":   "# Gen Dist\n",
		"docs/system/build/gen.md":  "# Gen Build\n",
		"docs/system/a.md":          "# A\n",
		"docs/system/overview.md":   "# Overview\nSee [u](../../internal/dist/upgrade.go).\n",
	}

	cases := []struct {
		name    string
		edit    string
		wantMod string
		wantDoc string
	}{
		{"explicit pkg/dist module", "pkg/dist/f.go", "dist", "docs/system/dist.md"},
		{"nested pkg/a/dist source", "pkg/a/dist/out.go", "a", "docs/system/a.md"},
		{"internal/dist source", "internal/dist/upgrade.go", "idist", "docs/system/overview.md"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			filesT := map[string]string{}
			for k, v := range baseFiles {
				filesT[k] = v
			}
			filesT[tc.edit] = "package dist\nvar Changed = 1\n"

			for _, cand := range []fact.Candidate{fact.CandidateWorktree, fact.CandidateHead} {
				r := newMemGitRunner()
				commonDir := t.TempDir()
				probe := gitprobe.ProbeResult{
					Branch:    "feat/dist-fa",
					BaseState: gitprobe.BaseResolved,
					BaseOID:   strings.Repeat("1", 40),
					HeadOID:   strings.Repeat("2", 40),
					B:         makeTree(r, mergeCfg(baseFiles, cfgYAML)),
					H:         makeTree(r, mergeCfg(filesT, cfgYAML)),
					W:         makeTree(r, mergeCfg(filesT, cfgYAML)),
				}
				opts := fact.Options{
					Repo:            gitprobe.RepoInfo{CommonDir: commonDir},
					EffectiveConfig: config.EffectiveConfig{Repo: mustParseCfg(t, cfgYAML), TargetRef: "v4"},
					Probe:           probe,
					Candidate:       cand,
					Loader:          fact.NewBlobLoader("", probe, r),
				}
				rep, hint, err := fact.Audit(opts)
				if err != nil {
					t.Fatalf("Audit(%s) failed: %v", cand, err)
				}
				if rep.EmptyScope || rep.Status != fact.StatusNeedsAudit || hint == nil {
					t.Fatalf("Audit(%s) = EmptyScope=%v Status=%q hint=%v, want needs_audit", cand, rep.EmptyScope, rep.Status, hint)
				}
				if !slices.Contains(rep.ImpactedModules, tc.wantMod) || !slices.Contains(rep.ImpactedSources, tc.edit) {
					t.Errorf("Audit(%s) modules=%v sources=%v, want mod=%q src=%q", cand, rep.ImpactedModules, rep.ImpactedSources, tc.wantMod, tc.edit)
				}
				if !slices.Contains(append(rep.PrimaryDocs, rep.RelatedDocs...), tc.wantDoc) {
					t.Errorf("Audit(%s) docs primary=%v related=%v missing %q", cand, rep.PrimaryDocs, rep.RelatedDocs, tc.wantDoc)
				}

				gate, _, gErr := fact.CheckGate(opts)
				if gErr != nil || gate.Passed || gate.EmptyScope {
					t.Fatalf("CheckGate(%s) = %+v err=%v, want pending non-empty", cand, gate, gErr)
				}

				// Normal recovery: RecordClean -> subsequent Audit & CheckGate pass cached.
				if _, recErr := fact.RecordClean(opts, "audited"); recErr != nil {
					t.Fatalf("RecordClean(%s) failed: %v", cand, recErr)
				}
				repAfter, _, aErr := fact.Audit(opts)
				if aErr != nil || repAfter.Status != fact.StatusPassed || !repAfter.Cached {
					t.Fatalf("Audit after RecordClean(%s) = %+v err=%v, want cached passed", cand, repAfter, aErr)
				}
			}
		})
	}

	// Exclusions: generated, test, disposable_ignored, vendor, build, and fact-root dist/build stay empty scope;
	// editing normal FactDoc docs/system/dist.md enters Fact audit.
	t.Run("exclusions stay empty and normal dist fact doc enters audit", func(t *testing.T) {
		filesExcl := map[string]string{}
		for k, v := range baseFiles {
			filesExcl[k] = v
		}
		filesExcl["pkg/dist/api.pb.go"] = "package dist\n// pb\n"
		filesExcl["pkg/dist/f_test.go"] = "package dist\n// test\n"
		filesExcl["pkg/a/dist/ignored/out.js"] = "var x = 2;\n"
		filesExcl["pkg/a/vendor/lib.go"] = "package vendor\n// v2\n"
		filesExcl["pkg/build/out.js"] = "var b = 2;\n"
		filesExcl["pkg/a/build/out.js"] = "var ab = 2;\n"
		filesExcl["docs/system/build/gen.md"] = "# Gen Build v2\n"
		filesExcl["docs/system/dist/gen.md"] = "# Gen Dist v2\n"
		rep, err := runMemAudit(t, newMemGitRunner(), cfgYAML, cfgYAML, baseFiles, filesExcl)
		if err != nil || !rep.EmptyScope || rep.Status != fact.StatusPassed {
			t.Fatalf("excluded dist/build/vendor/gen/test edits must stay empty, got %+v err=%v", rep, err)
		}

		filesDoc := map[string]string{}
		for k, v := range baseFiles {
			filesDoc[k] = v
		}
		filesDoc["docs/system/dist.md"] = "# Dist Updated\nSee [f](../../pkg/dist/f.go).\n"
		repDoc, err := runMemAudit(t, newMemGitRunner(), cfgYAML, cfgYAML, baseFiles, filesDoc)
		if err != nil || repDoc.EmptyScope || !slices.Contains(repDoc.PrimaryDocs, "docs/system/dist.md") {
			t.Fatalf("docs/system/dist.md edit must enter audit, got %+v err=%v", repDoc, err)
		}
	})
}

func TestMultiPathFactDigestStabilityAndOneHopPropagation(t *testing.T) {
	t.Parallel()

	cfgOrderA := "trunk: v4\nsource_roots:\n  - pkg\ncontracts:\n  - pkg/b/api.go\nmodules:\n  core:\n    paths:\n      - pkg/b\n      - pkg/a\n  consumer:\n    path: pkg/consumer\n    depends_on:\n      - core\n"
	cfgOrderB := "trunk: v4\nsource_roots:\n  - pkg\ncontracts:\n  - pkg/b/api.go\nmodules:\n  core:\n    paths:\n      - pkg/a\n      - pkg/b\n  consumer:\n    path: pkg/consumer\n    depends_on:\n      - core\n"
	baseFiles := map[string]string{
		"pkg/a/a.go":              "package a\nfunc A() int { return 1 }\n",
		"pkg/b/api.go":            "package b\nfunc B() int { return 1 }\n",
		"pkg/consumer/c.go":       "package consumer\nfunc C() int { return 1 }\n",
		"docs/system/core.md":     "# Core\n",
		"docs/system/consumer.md": "# Consumer\n",
	}
	nextFiles := mapsClone(baseFiles)
	nextFiles["pkg/b/api.go"] = "package b\nfunc B() int { return 2 }\n"

	repA, err := runMemAudit(t, newMemGitRunner(), cfgOrderA, cfgOrderA, baseFiles, nextFiles)
	if err != nil || repA.EmptyScope {
		t.Fatalf("multi-path audit A failed: err=%v rep=%+v", err, repA)
	}
	repB, err := runMemAudit(t, newMemGitRunner(), cfgOrderB, cfgOrderB, baseFiles, nextFiles)
	if err != nil || repB.EmptyScope {
		t.Fatalf("multi-path audit B failed: err=%v rep=%+v", err, repB)
	}
	if repA.FactDigest != repB.FactDigest {
		t.Fatalf("reordering paths changed fact_digest: %s != %s", repA.FactDigest, repB.FactDigest)
	}
	if !slices.Contains(repA.PrimaryDocs, "docs/system/core.md") || !slices.Contains(repA.RelatedDocs, "docs/system/consumer.md") {
		t.Fatalf("2nd path contract edit must map to core (primary) and 1-hop consumer (related): primary=%v related=%v", repA.PrimaryDocs, repA.RelatedDocs)
	}
}

func TestFactReviewRulesOnlyHintScope(t *testing.T) {
	t.Parallel()

	cfgYAML := "trunk: v4\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nreview_rules:\n  - AGENTS.md\nmodules:\n  a:\n    path: pkg/a\n"
	cfg := mustParseCfg(t, cfgYAML)
	cfgOID := blobOID([]byte(cfgYAML))
	baseTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		".mdf/config.yaml": {Mode: "100644", OID: cfgOID},
		"AGENTS.md":        {Mode: "100644", OID: blobOID([]byte("# v1\n"))},
		"pkg/a/a.go":       {Mode: "100644", OID: blobOID([]byte("package a\n"))},
		"docs/system/a.md": {Mode: "100644", OID: blobOID([]byte("# A\n"))},
	})
	entries := map[string]gitprobe.TreeEntry{
		".mdf/config.yaml": {Mode: "100644", OID: cfgOID},
		"AGENTS.md":        {Mode: "100644", OID: blobOID([]byte("# v2\n"))},
		"pkg/a/a.go":       {Mode: "100644", OID: blobOID([]byte("package a\n"))},
		"docs/system/a.md": {Mode: "100644", OID: blobOID([]byte("# A\n"))},
	}

	for _, op := range []string{"edit", "delete"} {
		if op == "delete" {
			delete(entries, "AGENTS.md")
		}
		workTree := gitprobe.NewTreeView(entries)
		r := newMemGitRunner()
		r.put([]byte("# A\n"))
		optsRules := fact.Options{
			EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"},
			Probe: gitprobe.ProbeResult{
				Branch:    "feat/rules",
				BaseState: gitprobe.BaseResolved,
				BaseOID:   "1111111111111111111111111111111111111111",
				HeadOID:   "2222222222222222222222222222222222222222",
				B:         baseTree,
				H:         workTree,
				W:         workTree,
			},
			ReadOnly: true,
			Loader:   fact.NewBlobLoader("", gitprobe.ProbeResult{B: baseTree, H: workTree, W: workTree}, r),
		}
		repA, hintA, err := fact.Audit(optsRules)
		if err != nil || repA.EmptyScope || hintA == nil || !slices.Contains(hintA.Scope, "AGENTS.md") {
			t.Fatalf("review_rules-only Audit hint.Scope must include AGENTS.md: err=%v rep=%+v hint=%+v", err, repA, hintA)
		}
		planU, hintU, err := fact.PrepareUpdate(optsRules, nil)
		if err != nil || planU.EmptyScope || hintU == nil || !slices.Contains(hintU.Scope, "AGENTS.md") {
			t.Fatalf("review_rules-only PrepareUpdate hint.Scope must include AGENTS.md: err=%v plan=%+v hint=%+v", err, planU, hintU)
		}
	}
}
