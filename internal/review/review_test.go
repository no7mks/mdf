package review

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/testutil"
)

type memBatchReader struct {
	objs  map[string]BatchObject
	calls [][]string
	err   error
}

func (m *memBatchReader) ReadBatch(_ context.Context, _ string, oids []string) (map[string]BatchObject, error) {
	m.calls = append(m.calls, append([]string(nil), oids...))
	if m.err != nil {
		return nil, m.err
	}
	out := make(map[string]BatchObject, len(oids))
	for _, oid := range oids {
		if obj, ok := m.objs[oid]; ok {
			out[oid] = obj
		} else {
			out[oid] = BatchObject{OID: oid, Missing: true}
		}
	}
	return out, nil
}

func fixedNow() time.Time {
	return time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
}

func TestReviewLayer2DAGCompliance(t *testing.T) {
	const modPrefix = "github.com/no7mks/mdf/"
	cmd := exec.Command("go", "list", "-json", modPrefix+"internal/review")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -json failed: %v\n%s", err, out)
	}
	var p struct {
		Deps []string
	}
	if err := json.Unmarshal(out, &p); err != nil {
		t.Fatalf("unmarshal go list: %v", err)
	}
	allowed := map[string]bool{
		modPrefix + "internal/errcode":  true,
		modPrefix + "internal/config":   true,
		modPrefix + "internal/dispatch": true,
		modPrefix + "internal/gitprobe": true,
		modPrefix + "internal/scope":    true,
		modPrefix + "internal/store":    true,
	}
	for _, dep := range p.Deps {
		if dep == "testing" || dep == "net" || dep == modPrefix+"internal/testutil" {
			t.Errorf("internal/review has forbidden dep %q", dep)
		}
		if strings.HasPrefix(dep, modPrefix) && !allowed[dep] {
			t.Errorf("internal/review has forbidden internal dep %q (Layer 2 zero peer imports)", dep)
		}
	}
}

func TestComputeCodeDigestDeterminismAndSensitivity(t *testing.T) {
	entries := []scope.CodeReviewEntry{
		{Path: "pkg/b/b.go", BaseMode: "100644", BaseOID: "111", CandMode: "100644", CandOID: "222"},
		{Path: "pkg/a/a.go", BaseMode: "100644", BaseOID: "333", CandMode: "100644", CandOID: "444"},
	}
	reversed := []scope.CodeReviewEntry{entries[1], entries[0]}
	contracts := []scope.TreeRef{
		{Path: "pkg/sdk/contract.yaml", Mode: "100644", OID: "ccc"},
		{Path: "docs/contracts/api.yaml", Mode: "100644", OID: "ddd"},
	}
	rules := []scope.TreeRef{
		{Path: "docs/review/rules.md", Mode: "100644", OID: "rrr"},
	}
	prefixes := []string{"docs/review/rules.md"}

	d1 := ComputeCodeDigest(entries, contracts, prefixes, rules)
	d2 := ComputeCodeDigest(reversed, []scope.TreeRef{contracts[1], contracts[0]}, prefixes, rules)
	if !strings.HasPrefix(d1, "sha256:") || len(d1) != 7+64 {
		t.Fatalf("unexpected code_digest format: %q", d1)
	}
	if d1 != d2 {
		t.Fatalf("code_digest not order-invariant: %q != %q", d1, d2)
	}

	// BaseOID change (e.g. merge --ours) MUST invalidate code_digest.
	modBase := append([]scope.CodeReviewEntry(nil), entries...)
	modBase[0].BaseOID = "999"
	if ComputeCodeDigest(modBase, contracts, prefixes, rules) == d1 {
		t.Error("BaseOID change did not change code_digest")
	}

	// SubmoduleDirty MUST invalidate code_digest.
	modSub := append([]scope.CodeReviewEntry(nil), entries...)
	modSub[0].SubmoduleDirty = true
	if ComputeCodeDigest(modSub, contracts, prefixes, rules) == d1 {
		t.Error("SubmoduleDirty did not change code_digest")
	}

	// Missing review_rules file MUST hash MISSING tombstone distinct from having the file or no prefix.
	dMissing := ComputeCodeDigest(entries, contracts, prefixes, nil)
	dNoPrefix := ComputeCodeDigest(entries, contracts, nil, nil)
	if dMissing == d1 || dMissing == dNoPrefix {
		t.Errorf("MISSING rule tombstone failed: d1=%s dMissing=%s dNoPrefix=%s", d1, dMissing, dNoPrefix)
	}
}

func TestPruneRelevantBaseContractsIsolation(t *testing.T) {
	cfg := config.RepoConfig{
		Contracts: []string{"docs/contracts/global.yaml", "pkg/sdk/contract.yaml", "pkg/billing/contract.yaml"},
		Modules: map[string]config.ModuleConfig{
			"sdk":     {Path: "pkg/sdk"},
			"client":  {Path: "pkg/client", DependsOn: []string{"sdk"}},
			"billing": {Path: "pkg/billing"},
		},
	}
	allBase := []scope.TreeRef{
		{Path: "docs/contracts/global.yaml", Mode: "100644", OID: "g1"},
		{Path: "pkg/sdk/contract.yaml", Mode: "100644", OID: "s1"},
		{Path: "pkg/billing/contract.yaml", Mode: "100644", OID: "b1"},
	}

	// Changing only client keeps global + sdk (dependency), excludes unrelated billing.
	pruned := pruneRelevantBaseContracts([]scope.CodeReviewEntry{{Path: "pkg/client/app.go"}}, allBase, cfg, cfg)
	if len(pruned) != 2 || pruned[0].Path != "docs/contracts/global.yaml" || pruned[1].Path != "pkg/sdk/contract.yaml" {
		t.Fatalf("unexpected pruned contracts: %+v", pruned)
	}

	// Unowned non-contract root file (e.g. go.mod) conservatively retains all BaseContracts.
	allKept := pruneRelevantBaseContracts([]scope.CodeReviewEntry{{Path: "go.mod"}}, allBase, cfg, cfg)
	if len(allKept) != 3 {
		t.Fatalf("expected all 3 contracts retained for unowned path, got %+v", allKept)
	}
}

func TestCandidateHeadConfigAndContentIsolation(t *testing.T) {
	hCfgYAML := []byte("trunk: v4\nreview_rules:\n  - docs/review/h_rules.md\nmodules:\n  app:\n    path: pkg/app\n")
	wCfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		ReviewRules: []string{"docs/review/w_dirty_rules.md"},
		Modules:     map[string]config.ModuleConfig{"dirtymod": {Path: "pkg/app"}},
	}

	bTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		".mdf/config.yaml":       {Mode: "100644", OID: "cfgB"},
		"pkg/app/a.go":           {Mode: "100644", OID: "baseA"},
		"docs/review/h_rules.md": {Mode: "100644", OID: "ruleH"},
	})
	hTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		".mdf/config.yaml":       {Mode: "100644", OID: "cfgH"},
		"pkg/app/a.go":           {Mode: "100644", OID: "headA"},
		"docs/review/h_rules.md": {Mode: "100644", OID: "ruleH"},
	})
	wTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		".mdf/config.yaml":             {Mode: "100644", OID: "cfgW"},
		"pkg/app/a.go":                 {Mode: "100644", OID: "dirtyA"},
		"docs/review/w_dirty_rules.md": {Mode: "100644", OID: "ruleW"},
	})

	// Put dirty content on disk that must NEVER be read under CandidateHead.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "pkg", "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pkg", "app", "a.go"), []byte("DIRTY_W_BYTES\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	probe := gitprobe.ProbeResult{
		Repo:      gitprobe.RepoInfo{Root: root, CommonDir: t.TempDir()},
		Branch:    "feat/h-iso",
		HeadOID:   "headcommit",
		BaseState: gitprobe.BaseResolved,
		BaseOID:   "basecommit",
		B:         bTree,
		H:         hTree,
		W:         wTree,
		HistoryBlobs: map[string][]byte{
			"H:.mdf/config.yaml": hCfgYAML,
		},
	}
	proj := scope.Project(scope.ProjectInput{
		RepoRoot:         root,
		Config:           wCfg,
		HeadConfigBytes:  hCfgYAML,
		HeadConfigExists: true,
		Probe:            probe,
	})

	reader := &memBatchReader{objs: map[string]BatchObject{
		"baseA": {OID: "baseA", Type: "blob", Data: []byte("package app\nfunc F() int { return 1 }\n")},
		"headA": {OID: "headA", Type: "blob", Data: []byte("package app\nfunc F() int { return 2 }\n")},
		"cfgB":  {OID: "cfgB", Type: "blob", Data: []byte("trunk: v4\n")},
		"cfgH":  {OID: "cfgH", Type: "blob", Data: hCfgYAML},
	}}

	rep, _, err := Run(context.Background(), Options{
		Repo:            probe.Repo,
		EffectiveConfig: config.EffectiveConfig{Repo: wCfg, TargetRef: "v4"},
		Probe:           probe,
		Projection:      proj,
		DeliverySlug:    "feat-h-iso",
		Candidate:       CandidateHead,
		BatchReader:     reader,
		Now:             fixedNow,
	})
	if err != nil {
		t.Fatalf("Run(CandidateHead) failed: %v", err)
	}
	for _, cf := range rep.Changed {
		if strings.Contains(cf.Diff, "DIRTY_W_BYTES") {
			t.Fatalf("CandidateHead leaked dirty worktree disk bytes: %s", cf.Diff)
		}
		if cf.Path == "pkg/app/a.go" && cf.Module != "app" {
			t.Errorf("CandidateHead used W module %q instead of H module 'app'", cf.Module)
		}
	}
	// Verify cr-snapshot/ was NOT created under CandidateHead.
	if _, err := os.Stat(crSnapshotDir(probe.Repo.CommonDir, "feat-h-iso")); !os.IsNotExist(err) {
		t.Errorf("CandidateHead must not write cr-snapshot/")
	}

	// Corrupted H:.mdf/config.yaml falls back to DefaultRepoConfig with warning.
	probeBad := probe
	probeBad.HistoryBlobs = map[string][]byte{"H:.mdf/config.yaml": []byte("invalid: [yaml\n")}
	hCfg, warn := resolveHeadConfig(probeBad, wCfg, config.DefaultRepoConfig())
	if warn == "" || hCfg.Trunk != "main" {
		t.Errorf("corrupted H config fallback = (%+v, %q)", hCfg, warn)
	}
	// When .mdf/config.yaml exists ONLY in W (!hOK), Head resolves to DefaultRepoConfig (never W).
	probeOnlyW := probe
	probeOnlyW.HistoryBlobs = nil
	probeOnlyW.H = gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{"pkg/app/a.go": {Mode: "100644", OID: "headA"}})
	hCfg2, _ := resolveHeadConfig(probeOnlyW, wCfg, config.DefaultRepoConfig())
	if len(hCfg2.ReviewRules) != 0 || len(hCfg2.Modules) != 0 {
		t.Errorf("!hOK leaked W config: %+v", hCfg2)
	}
}

func TestFindingSameP2ThreeStateGateAndDecodeValidation(t *testing.T) {
	// Strict DecodeRecordInput rejections.
	badInputs := []struct {
		name string
		body string
	}{
		{"unknown expected_digest field", `{"expected_digest":"sha256:abc","findings":[]}`},
		{"syntax error", `{"code_digest":`},
		{"trailing garbage", `{"findings":[]} {"extra":1}`},
		{"empty finding id", `{"findings":[{"id":" ","status":"open","severity":"P2","path":"a.go"}]}`},
		{"duplicate finding id", `{"findings":[{"id":"F1","status":"open","severity":"P2","path":"a.go"},{"id":"F1","status":"resolved","severity":"P2","path":"a.go"}]}`},
		{"bad status", `{"findings":[{"id":"F1","status":"ignored","severity":"P2","path":"a.go"}]}`},
		{"bad severity", `{"findings":[{"id":"F1","status":"open","severity":"P9","path":"a.go"}]}`},
		{"escaping path", `{"findings":[{"id":"F1","status":"open","severity":"P2","path":"../escape.go"}]}`},
		{"negative line", `{"findings":[{"id":"F1","status":"open","severity":"P2","path":"a.go","line":-1}]}`},
	}
	for _, tc := range badInputs {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeRecordInput(strings.NewReader(tc.body))
			testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		})
	}

	// Build minimal non-empty repo context in memory.
	commonDir := t.TempDir()
	bTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{"pkg/a/a.go": {Mode: "100644", OID: "111"}})
	wTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{"pkg/a/a.go": {Mode: "100644", OID: "222"}})
	cfg := config.RepoConfig{Trunk: "v4", Modules: map[string]config.ModuleConfig{"a": {Path: "pkg/a"}}}
	probe := gitprobe.ProbeResult{
		Repo:      gitprobe.RepoInfo{Root: t.TempDir(), CommonDir: commonDir},
		Branch:    "feat/p2",
		HeadOID:   "h1",
		BaseState: gitprobe.BaseResolved,
		BaseOID:   "b1",
		B:         bTree,
		H:         wTree,
		W:         wTree,
	}
	proj := scope.Project(scope.ProjectInput{RepoRoot: probe.Repo.Root, Config: cfg, Probe: probe})
	reader := &memBatchReader{objs: map[string]BatchObject{
		"111": {OID: "111", Type: "blob", Data: []byte("package a\nfunc X() int { return 1 }\n")},
		"222": {OID: "222", Type: "blob", Data: []byte("package a\nfunc X() int { return 2 }\n")},
	}}
	opts := Options{
		Repo:            probe.Repo,
		EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"},
		Probe:           probe,
		Projection:      proj,
		DeliverySlug:    "feat-p2",
		BatchReader:     reader,
		Now:             fixedNow,
	}

	packRep, _, err := Run(context.Background(), opts)
	if err != nil || packRep.CodeDigest == "" || packRep.RecordSkeleton == nil {
		t.Fatalf("Run failed: rep=%+v err=%v", packRep, err)
	}
	digest := packRep.CodeDigest

	// State 1: same P2 finding (open, must_fix=false) -> PASS (exit 0).
	f := Finding{ID: "F-P2", Status: FindingOpen, Severity: SeverityP2, MustFix: false, Path: "pkg/a/a.go", Line: 2, Summary: "minor nit"}
	r1, _, err := Record(context.Background(), opts, RecordInput{CodeDigest: digest, Findings: []Finding{f}})
	if err != nil || !r1.PassGate || r1.BlockingOpenCount != 0 {
		t.Fatalf("State 1 (P2 open must_fix=false) failed: rep=%+v err=%v", r1, err)
	}
	if _, _, err := CheckGate(context.Background(), opts); err != nil {
		t.Fatalf("CheckGate after State 1 failed: %v", err)
	}

	// State 2: same P2 finding (open, must_fix=true) -> BLOCKED (ERR_REVIEW_BLOCKED).
	f.MustFix = true
	r2, _, err := Record(context.Background(), opts, RecordInput{CodeDigest: digest, Findings: []Finding{f}})
	testutil.AssertErrCode(t, err, ErrReviewBlocked)
	if r2.PassGate || r2.BlockingOpenCount != 1 {
		t.Fatalf("State 2 (P2 open must_fix=true) unexpected: %+v", r2)
	}
	_, _, chkErr := CheckGate(context.Background(), opts)
	testutil.AssertErrCode(t, chkErr, ErrReviewBlocked)

	// State 3: same P2 finding (resolved, must_fix=true) + deferred/disproved -> PASS.
	f.Status = FindingResolved
	fDef := Finding{ID: "F-DEF", Status: FindingDeferred, Severity: SeverityP3, Path: "pkg/a/a.go", Summary: "defer style cleanup"}
	fDis := Finding{ID: "F-DIS", Status: FindingDisproved, Severity: SeverityP2, Path: "pkg/a/a.go", Summary: "false positive"}
	r3, _, err := Record(context.Background(), opts, RecordInput{CodeDigest: digest, Findings: []Finding{f, fDef, fDis}})
	if err != nil || !r3.PassGate || r3.BlockingOpenCount != 0 {
		t.Fatalf("State 3 (P2 resolved) failed: rep=%+v err=%v", r3, err)
	}
	if !strings.Contains(r3.DeferredDisprovedSummary, "F-DEF(deferred,P3)") || !strings.Contains(r3.DeferredDisprovedSummary, "F-DIS(disproved,P2)") {
		t.Errorf("unexpected deferred_disproved_summary: %q", r3.DeferredDisprovedSummary)
	}

	// Summary truncation > 512 bytes must be UTF-8 safe and bounded.
	var many []Finding
	for i := 0; i < 30; i++ {
		many = append(many, Finding{ID: fmt.Sprintf("F-%02d", i), Status: FindingDeferred, Severity: SeverityP3, Summary: "中文测试超长摘要内容说明用于验证截断边界"})
	}
	_, _, longSum := summarizeFindings(many)
	if len(longSum) > 512 || !strings.Contains(longSum, "(30 total)") {
		t.Errorf("truncated summary invalid (len=%d): %q", len(longSum), longSum)
	}
}

func TestRecordDriftEmptyScopeHistoricalOpenAndSubmoduleDirty(t *testing.T) {
	commonDir := t.TempDir()
	bTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{"pkg/a/a.go": {Mode: "100644", OID: "111"}})
	wTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{"pkg/a/a.go": {Mode: "100644", OID: "222"}})
	cfg := config.RepoConfig{Trunk: "v4", Modules: map[string]config.ModuleConfig{"a": {Path: "pkg/a"}}}
	probe := gitprobe.ProbeResult{
		Repo:      gitprobe.RepoInfo{Root: t.TempDir(), CommonDir: commonDir},
		Branch:    "feat/r1-r3",
		HeadOID:   "h1",
		BaseState: gitprobe.BaseResolved,
		BaseOID:   "b1",
		B:         bTree,
		H:         wTree,
		W:         wTree,
	}
	proj := scope.Project(scope.ProjectInput{RepoRoot: probe.Repo.Root, Config: cfg, Probe: probe})
	reader := &memBatchReader{objs: map[string]BatchObject{
		"111": {OID: "111", Type: "blob", Data: []byte("a\n")},
		"222": {OID: "222", Type: "blob", Data: []byte("b\n")},
	}}
	opts := Options{
		Repo:            probe.Repo,
		EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"},
		Probe:           probe,
		Projection:      proj,
		DeliverySlug:    "feat-r1-r3",
		BatchReader:     reader,
		Now:             fixedNow,
	}

	packRep, _, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	// Persist a blocking open P1 first.
	p1 := Finding{ID: "F-P1", Status: FindingOpen, Severity: SeverityP1, Path: "pkg/a/a.go", Summary: "bug"}
	_, _, err = Record(context.Background(), opts, RecordInput{CodeDigest: packRep.CodeDigest, Findings: []Finding{p1}})
	testutil.AssertErrCode(t, err, ErrReviewBlocked)

	// R2: drift / missing code_digest must NOT write <slug>.json and MUST preserve P1.
	before := testutil.SnapshotDir(t, commonDir)
	for _, badDigest := range []string{"", "sha256:stale"} {
		driftRep, hint, dErr := Record(context.Background(), opts, RecordInput{CodeDigest: badDigest, Findings: []Finding{}})
		testutil.AssertErrCode(t, dErr, ErrReviewBlocked)
		testutil.AssertRepoUnchanged(t, commonDir, before)
		if driftRep.Recorded || driftRep.CodeDigest != packRep.CodeDigest || driftRep.NextAction != "review_unreviewed_delta" || hint == nil {
			t.Fatalf("unexpected R2 drift report (input=%q): rep=%+v hint=%+v", badDigest, driftRep, hint)
		}
		if driftRep.BlockingOpenCount != 1 {
			t.Errorf("R2 lost historical open P1: %+v", driftRep)
		}
	}

	// External open P1 outside P_our (e.g. scripts/check.sh) while P_our is unchanged must populate DispatchHint.Scope.
	extP1 := Finding{ID: "F-EXT", Status: FindingOpen, Severity: SeverityP1, Path: "scripts/check.sh", Line: 1, Summary: "external script issue"}
	_, _, err = Record(context.Background(), opts, RecordInput{CodeDigest: packRep.CodeDigest, Findings: []Finding{extP1}})
	testutil.AssertErrCode(t, err, ErrReviewBlocked)
	// Resolve p1 first so only external open finding remains on unchanged P_our.
	p1Res := p1
	p1Res.Status = FindingResolved
	_, _, err = Record(context.Background(), opts, RecordInput{CodeDigest: packRep.CodeDigest, Findings: []Finding{p1Res}})
	testutil.AssertErrCode(t, err, ErrReviewBlocked)
	extRun, extHint, err := Run(context.Background(), opts)
	if err != nil || extRun.Action != "review_required" || extHint == nil || len(extHint.Scope) != 1 || extHint.Scope[0] != "scripts/check.sh" {
		t.Fatalf("external open finding Run must populate DispatchHint.Scope: rep=%+v hint=%+v err=%v", extRun, extHint, err)
	}
	extP1.Status = FindingResolved
	_, _, err = Record(context.Background(), opts, RecordInput{CodeDigest: packRep.CodeDigest, Findings: []Finding{extP1, p1}})
	testutil.AssertErrCode(t, err, ErrReviewBlocked)

	// EmptyScope with historical open P1 still blocks Run / CheckGate / Record([]), until resolved via R1.
	emptyProbe := probe
	emptyProbe.W = bTree
	emptyProbe.H = bTree
	emptyProj := scope.Project(scope.ProjectInput{RepoRoot: probe.Repo.Root, Config: cfg, Probe: emptyProbe})
	emptyOpts := opts
	emptyOpts.Probe = emptyProbe
	emptyOpts.Projection = emptyProj

	eRun, eHint, err := Run(context.Background(), emptyOpts)
	if err != nil || eRun.PassGate || eRun.Action != "review_required" || eRun.BlockingOpenCount != 1 {
		t.Fatalf("EmptyScope with historical P1 should require review, got rep=%+v err=%v", eRun, err)
	}
	if eHint == nil || len(eHint.Scope) != 1 || eHint.Scope[0] != "pkg/a/a.go" {
		t.Fatalf("EmptyScope with historical P1 must populate DispatchHint.Scope: hint=%+v", eHint)
	}
	_, _, err = CheckGate(context.Background(), emptyOpts)
	testutil.AssertErrCode(t, err, ErrReviewBlocked)
	_, _, err = Record(context.Background(), emptyOpts, RecordInput{Findings: []Finding{}})
	testutil.AssertErrCode(t, err, ErrReviewBlocked)

	// Resolve P1 under EmptyScope (R1) with empty digest -> PASS!
	p1.Status = FindingResolved
	eRec, _, err := Record(context.Background(), emptyOpts, RecordInput{Findings: []Finding{p1}})
	if err != nil || !eRec.PassGate || eRec.Action != "noop_empty_scope" {
		t.Fatalf("R1 resolve under EmptyScope failed: rep=%+v err=%v", eRec, err)
	}

	// R3: SubmoduleDirty persists findings, does NOT write green last_reviewed, returns ERR_REVIEW_BLOCKED.
	subProbe := probe
	subProbe.W = gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"sub/mod": {Mode: "160000", OID: strings.Repeat("a", 40), SubmoduleDirty: true},
	})
	subProbe.H = gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"sub/mod": {Mode: "160000", OID: strings.Repeat("a", 40)},
	})
	subProbe.B = subProbe.H
	subProj := scope.Project(scope.ProjectInput{RepoRoot: probe.Repo.Root, Config: cfg, Probe: subProbe})
	subOpts := opts
	subOpts.Probe = subProbe
	subOpts.Projection = subProj
	subOpts.DeliverySlug = "feat-sub-dirty"

	subPack, _, err := Run(context.Background(), subOpts)
	if err != nil || !subPack.SubmoduleDirty {
		t.Fatalf("SubmoduleDirty pack failed: rep=%+v err=%v", subPack, err)
	}
	p2 := Finding{ID: "F-SUB", Status: FindingOpen, Severity: SeverityP2, Path: "sub/mod", Summary: "dirty sub"}
	subRec, _, err := Record(context.Background(), subOpts, RecordInput{CodeDigest: subPack.CodeDigest, Findings: []Finding{p2}})
	testutil.AssertErrCode(t, err, ErrReviewBlocked)
	if !subRec.Recorded || subRec.PassGate || subRec.Reason != "submodule_dirty" {
		t.Fatalf("R3 unexpected report: %+v", subRec)
	}
	st, _, err := loadReviewStateReadOnly(commonDir, "feat-sub-dirty")
	if err != nil || st.LastReviewed != nil || len(st.Findings) != 1 {
		t.Fatalf("R3 must persist findings and NOT write last_reviewed, got state=%+v err=%v", st, err)
	}
}

func TestParseBatchStreamBoundedDrainAndErrors(t *testing.T) {
	// Valid stream: text + binary + missing + oversized > 2 MiB drained without keeping bytes.
	var stream bytes.Buffer
	stream.WriteString("oid1 blob 5\nhello\n")
	stream.WriteString("oid2 blob 6\nab\x00def\n")
	stream.WriteString("oid3 missing\n")
	bigSize := MaxDiffFileBytes + 4096
	fmt.Fprintf(&stream, "oid4 blob %d\n", bigSize)
	stream.Write(bytes.Repeat([]byte("A"), bigSize))
	stream.WriteByte('\n')

	got, err := parseBatchStream(&stream, []string{"oid1", "oid2", "oid3", "oid4"})
	if err != nil {
		t.Fatalf("parseBatchStream valid failed: %v", err)
	}
	if string(got["oid1"].Data) != "hello" || got["oid1"].IsBinary {
		t.Errorf("oid1 = %+v", got["oid1"])
	}
	if !got["oid2"].IsBinary || got["oid2"].Data != nil {
		t.Errorf("oid2 binary must drop Data, got %+v", got["oid2"])
	}
	if !got["oid3"].Missing {
		t.Errorf("oid3 should be missing, got %+v", got["oid3"])
	}
	if !got["oid4"].Oversized || got["oid4"].Data != nil || got["oid4"].IsBinary {
		t.Errorf("oid4 oversized = %+v", got["oid4"])
	}

	// Error cases.
	badStreams := []struct {
		name string
		data string
		oids []string
	}{
		{"malformed header", "onlyonefield\n", []string{"o1"}},
		{"negative size", "o1 blob -5\n", []string{"o1"}},
		{"truncated body", "o1 blob 10\nhi", []string{"o1"}},
		{"bad frame terminator", "o1 blob 2\nhiX", []string{"o1"}},
		{"trailing bytes", "o1 blob 2\nhi\nextra", []string{"o1"}},
		{"oversized header", strings.Repeat("a", maxBatchHeaderBytes+10) + "\n", []string{"o1"}},
	}
	for _, tc := range badStreams {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseBatchStream(strings.NewReader(tc.data), tc.oids); err == nil {
				t.Errorf("expected parseBatchStream error for %s", tc.name)
			}
		})
	}
}

func TestReadBoundedRegularFileAndCRLFNormalization(t *testing.T) {
	dir := t.TempDir()

	// Missing file.
	obj, err := readBoundedRegularFile(filepath.Join(dir, "nope"), "")
	if err != nil || !obj.Missing {
		t.Fatalf("missing file = (%+v, %v)", obj, err)
	}

	// Symlink and directory must be safely skipped (Missing: true).
	subDir := filepath.Join(dir, "sub")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	obj, err = readBoundedRegularFile(subDir, "")
	if err != nil || !obj.Missing {
		t.Fatalf("directory = (%+v, %v)", obj, err)
	}
	regPath := filepath.Join(dir, "crlf.txt")
	lfBytes := []byte("line1\nline2\rkeep\n")
	crlfBytes := []byte("line1\r\nline2\rkeep\r\n")
	if err := os.WriteFile(regPath, crlfBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, "link")
	if err := os.Symlink(regPath, linkPath); err != nil {
		t.Fatal(err)
	}
	obj, err = readBoundedRegularFile(linkPath, "")
	if err != nil || !obj.Missing {
		t.Fatalf("symlink should be skipped: (%+v, %v)", obj, err)
	}

	// CRLF normalization aligns only \r\n -> \n when LF matches expectedOID (preserving standalone \r).
	lfOID := gitBlobSHA1(lfBytes)
	obj, err = readBoundedRegularFile(regPath, lfOID)
	if err != nil || !bytes.Equal(obj.Data, lfBytes) {
		t.Fatalf("CRLF normalization failed: got %q want %q err=%v", obj.Data, lfBytes, err)
	}

	// Oversized file (> 2 MiB) capped without OOM.
	bigPath := filepath.Join(dir, "big.txt")
	if err := os.WriteFile(bigPath, bytes.Repeat([]byte("x"), MaxDiffFileBytes+128), 0o644); err != nil {
		t.Fatal(err)
	}
	obj, err = readBoundedRegularFile(bigPath, "")
	if err != nil || !obj.Oversized || obj.Data != nil {
		t.Fatalf("oversized file = (%+v, %v)", obj, err)
	}
}

func TestUnifiedDiffMyersBoundsHunkIndexAndLongLine(t *testing.T) {
	// Standard diff with no trailing newline.
	d, hunks, lines, add, del := computeUnifiedDiff("a.txt", []byte("a\nb"), []byte("a\nc"))
	if !strings.Contains(d, "\\ No newline at end of file") || len(hunks) != 1 || add != 1 || del != 1 || lines == 0 {
		t.Fatalf("unexpected diff: lines=%d add=%d del=%d hunks=%+v\n%s", lines, add, del, hunks, d)
	}

	// Long line > 1024B sets long_line_hint.
	longLine := strings.Repeat("z", 1200) + "\n"
	_, lh, _, _, _ := computeUnifiedDiff("long.txt", []byte("short\n"), []byte(longLine))
	if len(lh) != 1 || !lh[0].LongLineHint {
		t.Errorf("expected LongLineHint=true, got %+v", lh)
	}

	// Myers MaxMyersEditDistance fallback (> 2000 disjoint edits) produces deterministic single replace block quickly.
	a := make([]string, 1200)
	b := make([]string, 1200)
	for i := 0; i < 1200; i++ {
		a[i] = fmt.Sprintf("old-%d", i)
		b[i] = fmt.Sprintf("new-%d", i)
	}
	ops := myersBounded(a, b, 1, 1)
	if len(ops) != 2400 {
		t.Errorf("fallback ops len = %d, want 2400", len(ops))
	}

	// Oversized single file (> 1000 lines) omits inline Diff and provides HunkIndex.
	var bigNew strings.Builder
	for i := 0; i < 1200; i++ {
		fmt.Fprintf(&bigNew, "line %d\n", i)
	}
	cf := buildChangedFile("big.go", "m", "cand_blob_changed", "", "", "100644", "oid", false, BatchObject{Missing: true}, BatchObject{Data: []byte(bigNew.String())})
	if !cf.OversizedSingleFile || cf.Diff != "" || len(cf.HunkIndex) == 0 {
		t.Fatalf("oversized single file invalid: %+v", cf)
	}
}

func TestGroupBalancedPackingOversizedHunkAndContracts(t *testing.T) {
	cfg := config.RepoConfig{
		Contracts: []string{"pkg/sdk/contract.yaml"},
		Modules: map[string]config.ModuleConfig{
			"sdk":    {Path: "pkg/sdk"},
			"api":    {Path: "pkg/api", DependsOn: []string{"sdk"}},
			"worker": {Path: "pkg/worker", DependsOn: []string{"sdk"}},
			"web":    {Path: "pkg/web", DependsOn: []string{"api"}},
		},
	}

	// Oversized file + 3 normal modules balanced across --reviewers 3.
	files := []ChangedFile{
		{Path: "pkg/web/huge.go", Module: "web", OversizedSingleFile: true, DiffLines: 1500, DiffBytes: 40000, HunkIndex: []HunkDescriptor{{Index: 1, Header: "@@ -0,0 +1,1500 @@"}}},
		{Path: "pkg/sdk/contract.yaml", Module: "sdk", DiffLines: 20, DiffBytes: 600},
		{Path: "pkg/api/handler.go", Module: "api", DiffLines: 50, DiffBytes: 1500},
		{Path: "pkg/worker/job.go", Module: "worker", DiffLines: 40, DiffBytes: 1200},
		{Path: "pkg/sdk/logo.png", Module: "sdk", IsBinary: true, DiffLines: 1, DiffBytes: 50},
	}

	groups := buildReviewGroups(files, nil, nil, cfg, 3, true)
	if len(groups) != 4 { // 1 oversized + 3 balanced
		t.Fatalf("expected 4 groups (1 oversized + 3 balanced), got %d: %+v", len(groups), groups)
	}
	if groups[0].Mode != "oversized_single_file" || len(groups[0].Paths) != 1 || groups[0].Paths[0] != "pkg/web/huge.go" {
		t.Errorf("first group should isolate oversized file, got %+v", groups[0])
	}

	// Without explicitMulti and within cap, normal files stay in 1 standard group.
	stdGroups := buildReviewGroups(files[1:], nil, nil, cfg, 3, false)
	if len(stdGroups) != 1 || stdGroups[0].Mode != "standard" {
		t.Fatalf("expected 1 standard group when within cap, got %+v", stdGroups)
	}

	// 25 text files + 5 binary files must STILL fit in 1 group (binaries don't consume text-file cap).
	var mixed []ChangedFile
	for i := 0; i < 25; i++ {
		mixed = append(mixed, ChangedFile{Path: fmt.Sprintf("pkg/sdk/t%02d.go", i), Module: "sdk", DiffLines: 5, DiffBytes: 100})
	}
	for i := 0; i < 5; i++ {
		mixed = append(mixed, ChangedFile{Path: fmt.Sprintf("pkg/sdk/b%02d.png", i), Module: "sdk", IsBinary: true, DiffLines: 1, DiffBytes: 40})
	}
	mixGroups := buildReviewGroups(mixed, nil, nil, cfg, 1, false)
	if len(mixGroups) != 1 || mixGroups[0].TextFiles != 25 {
		t.Fatalf("25 text + 5 binary should fit in 1 group, got %+v", mixGroups)
	}
	// Adding a 26th text file MUST split into 2 groups, each <= 25 text files.
	mixed = append(mixed, ChangedFile{Path: "pkg/sdk/t26.go", Module: "sdk", DiffLines: 5, DiffBytes: 100})
	splitGroups := buildReviewGroups(mixed, nil, nil, cfg, 1, false)
	if len(splitGroups) < 2 {
		t.Fatalf("26 text files must split, got %+v", splitGroups)
	}
	for _, g := range splitGroups {
		if g.TextFiles > MaxGroupTextFiles {
			t.Errorf("group %s exceeded MaxGroupTextFiles: %d", g.ID, g.TextFiles)
		}
	}

	// Static contract edges + determinism under reversed input order.
	edges1 := buildContractEdges(files, []ReferenceFile{{Path: "pkg/web/ref.go", Module: "web"}}, []string{"pkg/sdk/contract.yaml"}, cfg, cfg, groups)
	revFiles := make([]ChangedFile, len(files))
	for i := range files {
		revFiles[i] = files[len(files)-1-i]
	}
	groups2 := buildReviewGroups(revFiles, nil, nil, cfg, 3, true)
	edges2 := buildContractEdges(revFiles, []ReferenceFile{{Path: "pkg/web/ref.go", Module: "web"}}, []string{"pkg/sdk/contract.yaml"}, cfg, cfg, groups2)
	b1, _ := json.Marshal(struct {
		G []ReviewGroup
		E []ContractEdge
	}{groups, edges1})
	b2, _ := json.Marshal(struct {
		G []ReviewGroup
		E []ContractEdge
	}{groups2, edges2})
	if !bytes.Equal(b1, b2) {
		t.Errorf("grouping/edges not byte-deterministic under shuffled input")
	}
	kinds := map[string]bool{}
	for _, e := range edges1 {
		kinds[e.Kind] = true
	}
	for _, want := range []string{"contract_changed", "upstream_contract_changed", "module_dependency"} {
		if !kinds[want] {
			t.Errorf("missing contract edge kind %q in %+v", want, edges1)
		}
	}

	// Empty D + non-empty R produces focused g01-recheck.
	recheck := buildReviewGroups(nil, []ReferenceFile{{Path: "pkg/api/a.go", Module: "api"}}, nil, cfg, 1, false)
	if len(recheck) != 1 || recheck[0].ID != "g01-recheck" {
		t.Fatalf("expected g01-recheck, got %+v", recheck)
	}
}

func TestTelemetrySecretRedactionAndAssertions(t *testing.T) {
	fakeAWS := "AKIA" + "IOSFODNN7EXAMPLE"
	fakeGH := "ghp_" + "1234567890abcdef1234567890abcdef"
	fakeGeneric := `api_key = "super_secret_prod_value_999"`
	files := []ChangedFile{
		{
			Path:         "pkg/auth/auth_test.go",
			AddedLines:   4,
			DeletedLines: 2,
			Diff:         "--- a/pkg/auth/auth_test.go\n+++ b/pkg/auth/auth_test.go\n@@ -1,3 +1,5 @@\n-\tt.Errorf(\"old check\")\n-// assert comment ignored\n+\tkey := \"" + fakeAWS + "\"\n+\ttok := \"" + fakeGH + "\"\n+\t" + fakeGeneric + "\n+\tbenign := \"example_placeholder_val\"\n",
		},
		{Path: "pkg/auth/logo.png", IsBinary: true},
	}

	tel := computeTelemetry(files, []string{"pkg/auth", "pkg/other"})
	if tel.DeletedAssertions != 1 || tel.TextFiles != 1 || tel.BinaryFiles != 1 {
		t.Fatalf("unexpected telemetry counts: %+v", tel)
	}
	if len(tel.MatchedTrustBoundaries) != 1 || tel.MatchedTrustBoundaries[0] != "pkg/auth" {
		t.Errorf("unexpected trust boundaries: %+v", tel.MatchedTrustBoundaries)
	}
	if len(tel.SecretSuspects) != 3 {
		t.Fatalf("expected 3 secret suspects, got %+v", tel.SecretSuspects)
	}
	raw, _ := json.Marshal(tel)
	for _, secret := range []string{fakeAWS, fakeGH, "super_secret_prod_value_999"} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("telemetry leaked plaintext secret %q in %s", secret, raw)
		}
	}
}

func TestValidateOutputPathAndAtomicWrite(t *testing.T) {
	repoRoot := t.TempDir()
	gitDir := filepath.Join(repoRoot, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	extDir := t.TempDir()
	// Symlink inside extDir pointing into repoRoot must still be blocked under --read-only.
	escapeLink := filepath.Join(extDir, "into-repo")
	if err := os.Symlink(repoRoot, escapeLink); err != nil {
		t.Fatal(err)
	}

	repo := gitprobe.RepoInfo{Root: repoRoot, GitDir: gitDir, CommonDir: gitDir}
	bad := []struct {
		name     string
		path     string
		readOnly bool
	}{
		{"empty", "   ", false},
		{"existing dir", extDir, false},
		{"inside git dir", filepath.Join(gitDir, "pkt.json"), false},
		{"inside repo under read-only", filepath.Join(repoRoot, "pkt.json"), true},
		{"symlink escape into repo under read-only", filepath.Join(escapeLink, "pkt.json"), true},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateOutputPath(tc.path, repo, tc.readOnly)
			testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		})
	}

	goodOut := filepath.Join(extDir, "sub", "pkt.json")
	absOut, err := ValidateOutputPath(goodOut, repo, true)
	if err != nil {
		t.Fatalf("ValidateOutputPath valid failed: %v", err)
	}
	sha, err := WriteOutputPacket(absOut, dispatch.Envelope{Command: "code-review", OK: true, Data: map[string]string{"k": "v"}})
	if err != nil || len(sha) != 64 {
		t.Fatalf("WriteOutputPacket failed: sha=%q err=%v", sha, err)
	}
	data, err := os.ReadFile(absOut)
	if err != nil || !strings.Contains(string(data), `"code-review"`) {
		t.Fatalf("written packet invalid: err=%v data=%s", err, data)
	}

	// Keep unused error import clean in case helper checks need it.
	_ = errors.Is(io.EOF, io.EOF)
}

func TestCheckGateAndRunEdgeBranches(t *testing.T) {
	commonDir := t.TempDir()
	root := t.TempDir()
	cfg := config.RepoConfig{
		Trunk:        "v4",
		ReviewPolicy: config.ReviewPolicy{MinReviewers: 2, RequireIndependent: true},
		Modules:      map[string]config.ModuleConfig{"a": {Path: "pkg/a"}},
	}
	bTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{"pkg/a/a.go": {Mode: "100644", OID: "111"}})
	wTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{"pkg/a/a.go": {Mode: "100644", OID: "222"}})
	reader := &memBatchReader{objs: map[string]BatchObject{
		"111": {OID: "111", Type: "blob", Data: []byte("a\n")},
		"222": {OID: "222", Type: "blob", Data: []byte("b\n")},
	}}

	// ExplicitAgainst with each unresolved BaseState returns ERR_TARGET_NOT_FOUND.
	for _, bs := range []gitprobe.BaseState{gitprobe.BaseUnborn, gitprobe.BaseTargetMissing, gitprobe.BaseDisjoint, gitprobe.BaseState("other")} {
		p := gitprobe.ProbeResult{Repo: gitprobe.RepoInfo{Root: root, CommonDir: commonDir}, BaseState: bs, B: bTree, H: wTree, W: wTree}
		opts := Options{Repo: p.Repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: p, ExplicitAgainst: true}
		_, _, err := Run(context.Background(), opts)
		testutil.AssertErrCode(t, err, errcode.ErrTargetNotFound)
		_, _, err = CheckGate(context.Background(), opts)
		testutil.AssertErrCode(t, err, errcode.ErrTargetNotFound)
		_, _, err = Record(context.Background(), opts, RecordInput{})
		testutil.AssertErrCode(t, err, errcode.ErrTargetNotFound)
	}

	probe := gitprobe.ProbeResult{
		Repo:         gitprobe.RepoInfo{Root: root, CommonDir: commonDir},
		Branch:       "feat/edges",
		HeadOID:      "h1",
		BaseState:    gitprobe.BaseResolved,
		BaseOID:      "b1",
		B:            bTree,
		H:            wTree,
		W:            wTree,
		HistoryBlobs: map[string][]byte{"B:.mdf/config.yaml": []byte("invalid: [yaml\n")},
	}
	proj := scope.Project(scope.ProjectInput{RepoRoot: root, Config: cfg, Probe: probe})

	// CheckGate on BranchDeploy -> ERR_WORKTREE_PROTECTED; BranchDetached non-empty -> ERR_REVIEW_BLOCKED.
	projDeploy := proj
	projDeploy.BranchKind = scope.BranchDeploy
	_, _, err := CheckGate(context.Background(), Options{Repo: probe.Repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe, Projection: projDeploy})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)
	_, _, err = Record(context.Background(), Options{Repo: probe.Repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe, Projection: projDeploy}, RecordInput{})
	testutil.AssertErrCode(t, err, errcode.ErrWorktreeProtected)

	projDet := proj
	projDet.BranchKind = scope.BranchDetached
	detRep, _, detErr := CheckGate(context.Background(), Options{Repo: probe.Repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe, Projection: projDet})
	testutil.AssertErrCode(t, detErr, ErrReviewBlocked)
	if detRep.Reason != "detached_head_unreviewed" {
		t.Errorf("detached CheckGate reason = %q", detRep.Reason)
	}
	// Detached HEAD with EmptyScope passes CheckGate.
	emptyProjDet := projDet
	emptyProjDet.Worktree.CodeReview = scope.CodeReviewScope{EmptyScope: true}
	if rep, _, err := CheckGate(context.Background(), Options{Repo: probe.Repo, EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"}, Probe: probe, Projection: emptyProjDet}); err != nil || !rep.PassGate {
		t.Fatalf("detached empty CheckGate failed: rep=%+v err=%v", rep, err)
	}

	// CheckGate not_reviewed & code_digest_mismatch & submodule_dirty.
	opts := Options{
		Repo: probe.Repo,
		EffectiveConfig: config.EffectiveConfig{
			Repo: cfg,
			User: config.UserConfig{Stages: map[string][]config.AgentPref{
				"code_review": {{Harness: "codex", Model: "m1", Effort: "high"}},
			}},
			Overrides:        config.Overrides{NarrowPaths: []string{"pkg/a"}},
			TargetRef:        "v4",
			NarrowDiagnostic: true,
		},
		Probe:        probe,
		Projection:   proj,
		DeliverySlug: "feat-edges",
		ModelHint:    "override-model",
		BatchReader:  reader,
		Now:          fixedNow,
	}
	// Run with NarrowDiagnostic + User.Stages + ModelHint + corrupted B config warning.
	nRep, nHint, err := Run(context.Background(), opts)
	if err != nil || !nRep.NarrowDiagnostic || nRep.RecordSkeleton != nil || nHint == nil || nHint.Agents[0].Model != "override-model" {
		t.Fatalf("narrow Run unexpected: rep=%+v hint=%+v err=%v", nRep, nHint, err)
	}
	if !strings.Contains(nHint.DisclosureRule, "review_policy requires independent review") {
		t.Errorf("missing RequireIndependent disclosure: %q", nHint.DisclosureRule)
	}

	opts.EffectiveConfig.NarrowDiagnostic = false
	opts.EffectiveConfig.Overrides.NarrowPaths = nil
	chk1, _, err := CheckGate(context.Background(), opts)
	testutil.AssertErrCode(t, err, ErrReviewBlocked)
	if chk1.Reason != "not_reviewed" {
		t.Errorf("expected not_reviewed, got %q", chk1.Reason)
	}
	// Record then mutate tree -> CheckGate reports code_digest_mismatch.
	packRep, _, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := Record(context.Background(), opts, RecordInput{CodeDigest: packRep.CodeDigest}); err != nil {
		t.Fatal(err)
	}
	optsChanged := opts
	optsChanged.Projection.Worktree.CodeReview.Changed = []scope.CodeReviewEntry{{Path: "pkg/a/a.go", BaseMode: "100644", BaseOID: "111", CandMode: "100644", CandOID: "333"}}
	chk2, _, err := CheckGate(context.Background(), optsChanged)
	testutil.AssertErrCode(t, err, ErrReviewBlocked)
	if chk2.Reason != "code_digest_mismatch" {
		t.Errorf("expected code_digest_mismatch, got %q", chk2.Reason)
	}
	// Submodule dirty on CheckGate.
	optsSub := opts
	optsSub.Projection.Worktree.CodeReview.Changed = []scope.CodeReviewEntry{{Path: "sub/m", BaseMode: "160000", BaseOID: "111", CandMode: "160000", CandOID: "111", SubmoduleDirty: true}}
	chkSub, _, err := CheckGate(context.Background(), optsSub)
	testutil.AssertErrCode(t, err, ErrReviewBlocked)
	if chkSub.Reason != "submodule_dirty" {
		t.Errorf("expected submodule_dirty, got %q", chkSub.Reason)
	}

	// BuildOutputSummary coverage.
	sum := BuildOutputSummary(packRep, "/tmp/pkt.json", "deadbeef")
	if sum.OutputPath != "/tmp/pkt.json" || sum.PacketSHA256 != "deadbeef" || sum.CodeDigest != packRep.CodeDigest {
		t.Errorf("BuildOutputSummary unexpected: %+v", sum)
	}
}

func TestIncrementalClassificationRulesContractsAndInteractions(t *testing.T) {
	cfg := config.RepoConfig{
		Contracts:   []string{"docs/contracts/global.yaml", "pkg/sdk/contract.yaml"},
		ReviewRules: []string{"docs/review/global.md", "pkg/a/rules.md", "pkg/missing/rules.md"},
		Modules: map[string]config.ModuleConfig{
			"sdk": {Path: "pkg/sdk"},
			"a":   {Path: "pkg/a", DependsOn: []string{"sdk"}},
			"b":   {Path: "pkg/b", DependsOn: []string{"a"}},
			"c":   {Path: "pkg/c"},
		},
	}
	entries := []scope.CodeReviewEntry{
		{Path: "pkg/sdk/contract.yaml", BaseMode: "100644", BaseOID: "c1", CandMode: "100644", CandOID: "c2"},
		{Path: "pkg/a/a.go", BaseMode: "100644", BaseOID: "a1", CandMode: "100644", CandOID: "a2"},
		{Path: "pkg/b/b.go", BaseMode: "100644", BaseOID: "b1", CandMode: "100644", CandOID: "b2"},
		{Path: "pkg/c/c.go", BaseMode: "100644", BaseOID: "d1", CandMode: "100644", CandOID: "d2"},
	}
	prevSnap := &ReviewedSnapshot{
		Entries: []scope.CodeReviewEntry{
			{Path: "pkg/sdk/contract.yaml", BaseMode: "100644", BaseOID: "c1", CandMode: "100644", CandOID: "c1"}, // changed in D
			{Path: "pkg/a/a.go", BaseMode: "100644", BaseOID: "a1", CandMode: "100644", CandOID: "a2"},            // unchanged blob -> ref via contract_changed
			{Path: "pkg/b/b.go", BaseMode: "100644", BaseOID: "b1", CandMode: "100644", CandOID: "b2"},            // unchanged blob -> ref via reverseClosure contract_changed
			{Path: "pkg/c/c.go", BaseMode: "100644", BaseOID: "d1", CandMode: "100644", CandOID: "d2"},            // unchanged unrelated
		},
		BaseContracts: []scope.TreeRef{
			{Path: "docs/contracts/global.yaml", Mode: "100644", OID: "g1"},
			{Path: "pkg/sdk/contract.yaml", Mode: "100644", OID: "s1"},
		},
		RulePrefixes: []string{"docs/review/global.md", "pkg/a/rules.md"},
		ReviewRules: []scope.TreeRef{
			{Path: "docs/review/global.md", Mode: "100644", OID: "rg1"},
			{Path: "pkg/a/rules.md", Mode: "100644", OID: "ra1"},
		},
	}

	// Case 1: contract_changed in D propagates to a & b as reference; c stays unchanged.
	sameCfg := config.RepoConfig{
		Contracts:   cfg.Contracts,
		ReviewRules: prevSnap.RulePrefixes,
		Modules:     cfg.Modules,
	}
	cls := classifyIncremental(entries, entries, prevSnap.BaseContracts, sameCfg, sameCfg, prevSnap.ReviewRules, prevSnap, nil)
	if len(cls.Changed) != 1 || len(cls.Reference) != 2 || cls.UnchangedCount != 1 {
		t.Fatalf("Case 1 unexpected: changed=%+v ref=%+v unchanged=%d", cls.Changed, cls.Reference, cls.UnchangedCount)
	}

	// Case 2: upstream module contract change affects sdk consumers (a, b) via upstream_contract_changed.
	entriesUnchanged := append([]scope.CodeReviewEntry(nil), prevSnap.Entries...)
	curContracts := []scope.TreeRef{
		{Path: "docs/contracts/global.yaml", Mode: "100644", OID: "g1"},
		{Path: "pkg/sdk/contract.yaml", Mode: "100644", OID: "s2"},
	}
	cls2 := classifyIncremental(entriesUnchanged, entriesUnchanged, curContracts, sameCfg, sameCfg, prevSnap.ReviewRules, prevSnap, nil)
	if len(cls2.Changed) != 0 || len(cls2.Reference) != 3 || cls2.UnchangedCount != 1 {
		t.Fatalf("Case 2 upstream contract unexpected: changed=%+v ref=%+v unchanged=%d", cls2.Changed, cls2.Reference, cls2.UnchangedCount)
	}

	// Case 3: direct module_interaction (a changed -> b reference, sdk reference; c unchanged) + open_finding on c.
	entriesA := append([]scope.CodeReviewEntry(nil), prevSnap.Entries...)
	entriesA[1].CandOID = "a3"
	cls3 := classifyIncremental(entriesA, entriesA, prevSnap.BaseContracts, sameCfg, sameCfg, prevSnap.ReviewRules, prevSnap, []Finding{{ID: "F1", Status: FindingOpen, Severity: SeverityP2, Path: "pkg/c/c.go"}})
	if len(cls3.Changed) != 2 || len(cls3.Reference) != 2 {
		t.Fatalf("Case 3 interaction+open_finding unexpected: changed=%+v ref=%+v", cls3.Changed, cls3.Reference)
	}

	// Case 4: prefix added/removed in config.ReviewRules (global vs local).
	gCh, lMods, _ := diffReviewRules([]string{"pkg/a/old.md"}, nil, []string{"pkg/b/new.md"}, nil, cfg.Modules)
	if gCh || !hasKey(lMods, "a") || !hasKey(lMods, "b") {
		t.Errorf("local prefix delta unexpected: g=%v local=%v", gCh, lMods)
	}
	gCh2, _, _ := diffReviewRules([]string{"docs/old.md"}, nil, []string{"docs/new.md"}, nil, cfg.Modules)
	if !gCh2 {
		t.Errorf("global prefix delta should set globalChanged=true")
	}

	// Case 5: downstream module contract change (a depends_on sdk) surfaces upstream provider sdk
	// and unowned root go.mod (retainAll=true) as Reference while unrelated c stays Unchanged.
	cfgDown := config.RepoConfig{
		Contracts: []string{"pkg/a/contract.yaml"},
		Modules:   cfg.Modules,
	}
	downEntries := []scope.CodeReviewEntry{
		{Path: "pkg/sdk/s.go", BaseMode: "100644", BaseOID: "s1", CandMode: "100644", CandOID: "s2"},
		{Path: "pkg/c/c.go", BaseMode: "100644", BaseOID: "c1", CandMode: "100644", CandOID: "c2"},
		{Path: "go.mod", BaseMode: "100644", BaseOID: "m1", CandMode: "100644", CandOID: "m2"},
	}
	prevDown := &ReviewedSnapshot{
		Entries:       downEntries,
		BaseContracts: []scope.TreeRef{{Path: "pkg/a/contract.yaml", Mode: "100644", OID: "ac1"}},
	}
	curDownContracts := []scope.TreeRef{{Path: "pkg/a/contract.yaml", Mode: "100644", OID: "ac2"}}
	clsDown := classifyIncremental(downEntries, downEntries, curDownContracts, cfgDown, cfgDown, nil, prevDown, nil)
	if len(clsDown.Changed) != 0 || len(clsDown.Reference) != 2 || clsDown.UnchangedCount != 1 {
		t.Fatalf("Case 5 downstream contract + unowned fallback unexpected: changed=%+v ref=%+v unchanged=%d", clsDown.Changed, clsDown.Reference, clsDown.UnchangedCount)
	}
	if clsDown.Reference[0].Path != "go.mod" || clsDown.Reference[1].Path != "pkg/sdk/s.go" {
		t.Fatalf("Case 5 expected Reference [go.mod, pkg/sdk/s.go], got %+v", clsDown.Reference)
	}
	edgesDown := buildContractEdges(nil, clsDown.Reference, clsDown.UpstreamChangedContracts, cfgDown, cfgDown, nil)
	hasRevEdge := false
	for _, e := range edgesDown {
		if e.Kind == "upstream_contract_changed" && e.Source == "a" && e.Target == "sdk" && e.ContractPath == "pkg/a/contract.yaml" {
			hasRevEdge = true
		}
	}
	if !hasRevEdge {
		t.Fatalf("Case 5 missing upstream_contract_changed edge a->sdk: %+v", edgesDown)
	}
}

func TestDiffAnchorsOversizedBinaryAndSnapshotHelpers(t *testing.T) {
	// Patience unique anchors split multiple edits cleanly.
	oldText := "header\nold1\nunique_anchor_1\nold2\nunique_anchor_2\nold3\nfooter\n"
	newText := "header\nnew1a\nnew1b\nunique_anchor_1\nnew2\nunique_anchor_2\nnew3\nfooter\n"
	diffStr, hunks, _, add, del := computeUnifiedDiff("f.go", []byte(oldText), []byte(newText))
	if !strings.Contains(diffStr, "+new1a") || len(hunks) == 0 || add != 4 || del != 3 {
		t.Fatalf("anchored diff unexpected: add=%d del=%d hunks=%d\n%s", add, del, len(hunks), diffStr)
	}

	// Newline-only diff on identical final line.
	dNL, _, _, _, _ := computeUnifiedDiff("nl.txt", []byte("same"), []byte("same\n"))
	if !strings.Contains(dNL, "No newline at end of file") {
		t.Errorf("newline-only diff missing marker: %q", dNL)
	}

	// MaxMyersSegmentLines fallback.
	bigA := make([]string, MaxMyersSegmentLines/2+10)
	bigB := make([]string, MaxMyersSegmentLines/2+10)
	for i := range bigA {
		bigA[i] = "x"
		bigB[i] = "y"
	}
	if ops := myersBounded(bigA, bigB, 1, 1); len(ops) != len(bigA)+len(bigB) {
		t.Errorf("segment limit fallback ops = %d", len(ops))
	}

	// Binary & oversized BatchObject rendering in buildChangedFile.
	binCF := buildChangedFile("a.bin", "m", "cand_blob_changed", "100644", "1", "100644", "2", false,
		BatchObject{IsBinary: true}, BatchObject{IsBinary: true})
	if !binCF.IsBinary || !strings.Contains(binCF.Diff, "Binary files") {
		t.Errorf("binary ChangedFile unexpected: %+v", binCF)
	}
	overCF := buildChangedFile("big.txt", "m", "cand_blob_changed", "100644", "1", "100644", "2", false,
		BatchObject{Oversized: true, Size: MaxDiffFileBytes + 10}, BatchObject{Data: []byte("small")})
	if !overCF.OversizedSingleFile || len(overCF.HunkIndex) != 1 {
		t.Errorf("oversized ChangedFile unexpected: %+v", overCF)
	}

	// canComputeIncremental mode guard (symlink-to-symlink ok, cross-mode rejected).
	if !canComputeIncremental(
		scope.CodeReviewEntry{BaseOID: "b", CandOID: "c1", CandMode: "120000"},
		scope.CodeReviewEntry{BaseOID: "b", CandOID: "c2", CandMode: "120000"},
	) {
		t.Error("symlink-to-symlink incremental should be allowed")
	}
	if canComputeIncremental(
		scope.CodeReviewEntry{BaseOID: "b", CandOID: "c1", CandMode: "120000"},
		scope.CodeReviewEntry{BaseOID: "b", CandOID: "c2", CandMode: "100644"},
	) {
		t.Error("symlink-to-regular incremental must be rejected")
	}

	// execBatchObjectReader empty OIDs = zero subprocesses; cancelled context aborts cleanly without hanging.
	r := execBatchObjectReader{}
	emptyRes, err := r.ReadBatch(context.Background(), t.TempDir(), nil)
	if err != nil || len(emptyRes) != 0 {
		t.Fatalf("empty ReadBatch = (%v, %v)", emptyRes, err)
	}
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.ReadBatch(cancelCtx, t.TempDir(), []string{strings.Repeat("a", 40)}); err == nil {
		t.Errorf("expected error for cancelled context ReadBatch")
	}

	// Snapshot helpers: writeAtomicSnapshotFile, readCRSnapshot, pruneStaleSnapshots, isSafeHexOID.
	snapDir := filepath.Join(t.TempDir(), "cr-snapshot")
	if err := os.MkdirAll(snapDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oidKeep := strings.Repeat("a", 40)
	oidDrop := strings.Repeat("b", 40)
	writeAtomicSnapshotFile(snapDir, oidKeep, []byte("keep"))
	writeAtomicSnapshotFile(snapDir, oidDrop, []byte("drop"))
	if obj, ok := readCRSnapshot(snapDir, oidKeep); !ok || string(obj.Data) != "keep" {
		t.Fatalf("readCRSnapshot failed: (%+v, %v)", obj, ok)
	}
	pruneStaleSnapshots(snapDir, map[string]struct{}{oidKeep: {}})
	if _, ok := readCRSnapshot(snapDir, oidDrop); ok {
		t.Errorf("stale snapshot %s was not pruned", oidDrop)
	}
	if isSafeHexOID("not-hex") || isSafeHexOID(strings.Repeat("z", 40)) {
		t.Errorf("isSafeHexOID accepted invalid input")
	}

	// Group deep directory split + shared_overlap multi-module + Telemetry edge cases.
	cfg := config.RepoConfig{
		Contracts: []string{"docs/contracts/global.yaml"},
		Modules: map[string]config.ModuleConfig{
			"outer": {Path: "pkg"},
			"inner": {Path: "pkg/inner", DependsOn: []string{"outer"}},
		},
	}
	var manyInSameDir []ChangedFile
	for i := 0; i < 30; i++ {
		sub := "a"
		if i >= 15 {
			sub = "b"
		}
		manyInSameDir = append(manyInSameDir, ChangedFile{
			Path:      fmt.Sprintf("pkg/inner/%s/f%02d.go", sub, i),
			Module:    "inner",
			DiffLines: 10,
			DiffBytes: 200,
		})
	}
	grps := buildReviewGroups(manyInSameDir, nil, nil, cfg, 2, true)
	if len(grps) != 2 || len(grps[0].Paths) != 15 || len(grps[1].Paths) != 15 {
		t.Fatalf("expected 2 balanced groups of 15+15 across a/b subdirs, got %+v", grps)
	}
	for _, p := range grps[0].Paths {
		if !strings.HasPrefix(p, "pkg/inner/a/") {
			t.Errorf("group 0 expected pkg/inner/a/*, got %q", p)
		}
	}
	for _, p := range grps[1].Paths {
		if !strings.HasPrefix(p, "pkg/inner/b/") {
			t.Errorf("group 1 expected pkg/inner/b/*, got %q", p)
		}
	}
	edges := buildContractEdges(manyInSameDir, nil, []string{"docs/contracts/global.yaml"}, cfg, cfg, grps)
	hasOverlap := false
	for _, e := range edges {
		if e.Kind == "shared_overlap" {
			hasOverlap = true
		}
	}
	if !hasOverlap {
		t.Errorf("expected shared_overlap edge in %+v", edges)
	}

	// Private key block & non-slash test file telemetry.
	tel := computeTelemetry([]ChangedFile{{
		Path: "test_auth.py",
		Diff: "--- a/test_auth.py\n+++ b/test_auth.py\n@@ -1,2 +1,3 @@\n-assert True\n+-----BEGIN RSA PRIVATE KEY-----\n+x = 1\n",
	}}, nil)
	if tel.DeletedAssertions != 1 || len(tel.SecretSuspects) != 1 || tel.SecretSuspects[0].Kind != "private_key_block" {
		t.Errorf("private_key_block/py telemetry unexpected: %+v", tel)
	}
	if parseHunkNewStart("no-plus") != 0 {
		t.Errorf("parseHunkNewStart should return 0 on missing +")
	}
}

func TestDiffSnapshotTelemetryAdditionalBranches(t *testing.T) {
	// 1) execBatchObjectReader on a non-git dir exercises real subprocess failure + abort/cleanup path.
	nonGitDir := t.TempDir()
	if _, err := (execBatchObjectReader{}).ReadBatch(context.Background(), nonGitDir, []string{strings.Repeat("a", 40)}); err == nil {
		t.Error("expected ReadBatch error in non-git dir")
	}

	// 2) readBoundedRegularFile: binary file, >8000B text file, CRLF exact match vs mismatch.
	dir := t.TempDir()
	binFile := filepath.Join(dir, "b.bin")
	if err := os.WriteFile(binFile, []byte{0x01, 0x00, 0x02}, 0o644); err != nil {
		t.Fatal(err)
	}
	if obj, err := readBoundedRegularFile(binFile, ""); err != nil || !obj.IsBinary || obj.Data != nil {
		t.Fatalf("binary regular file unexpected: %+v %v", obj, err)
	}
	bigText := filepath.Join(dir, "bigtext.txt")
	if err := os.WriteFile(bigText, bytes.Repeat([]byte("a"), 9000), 0o644); err != nil {
		t.Fatal(err)
	}
	if obj, err := readBoundedRegularFile(bigText, ""); err != nil || obj.IsBinary || len(obj.Data) != 9000 {
		t.Fatalf(">8000B text file unexpected: len=%d bin=%v err=%v", len(obj.Data), obj.IsBinary, err)
	}
	crlfFile := filepath.Join(dir, "rawcrlf.txt")
	rawCRLF := []byte("a\r\nb\r\n")
	if err := os.WriteFile(crlfFile, rawCRLF, 0o644); err != nil {
		t.Fatal(err)
	}
	if obj, err := readBoundedRegularFile(crlfFile, gitBlobSHA1(rawCRLF)); err != nil || !bytes.Equal(obj.Data, rawCRLF) {
		t.Fatalf("exact CRLF OID should not normalize: %q %v", obj.Data, err)
	}
	if obj, err := readBoundedRegularFile(crlfFile, strings.Repeat("0", 40)); err != nil || !bytes.Equal(obj.Data, rawCRLF) {
		t.Fatalf("mismatched CRLF OID should keep raw bytes: %q %v", obj.Data, err)
	}

	// 3) buildDiffs: dirty symlink (valid + broken/missing), deleted file, committed rule delta,
	// prevSnap fallback from batchMap (hit and missing), and reader error propagation.
	wt := t.TempDir()
	if err := os.Symlink("target.txt", filepath.Join(wt, "link.txt")); err != nil {
		t.Fatal(err)
	}
	hTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"docs/rules.md": {Mode: "100644", OID: "ruleNew"},
		"comm.go":       {Mode: "100644", OID: "commNew"},
	})
	wTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"docs/rules.md": {Mode: "100644", OID: "ruleNew"},
		"comm.go":       {Mode: "100644", OID: "commNew"},
		"link.txt":      {Mode: "120000", OID: "linkNew"},
		"gone-link.txt": {Mode: "120000", OID: "linkGone"},
	})
	mem := &memBatchReader{objs: map[string]BatchObject{
		"commBase": {OID: "commBase", Type: "blob", Data: []byte("v1\n")},
		"commPrev": {OID: "commPrev", Type: "blob", Data: []byte("v2\n")},
		"commNew":  {OID: "commNew", Type: "blob", Data: []byte("v3\n")},
		"delBase":  {OID: "delBase", Type: "blob", Data: []byte("old\n")},
		"ruleOld":  {OID: "ruleOld", Type: "blob", Data: []byte("r1\n")},
		"ruleNew":  {OID: "ruleNew", Type: "blob", Data: []byte("r2\n")},
	}}
	prevSnap := &ReviewedSnapshot{
		Entries: []scope.CodeReviewEntry{
			{Path: "comm.go", BaseMode: "100644", BaseOID: "commBase", CandMode: "100644", CandOID: "commPrev"},
		},
	}
	changed := []classifiedEntry{
		{Entry: scope.CodeReviewEntry{Path: "comm.go", BaseMode: "100644", BaseOID: "commBase", CandMode: "100644", CandOID: "commNew"}, Reason: "cand_blob_changed", Module: "m"},
		{Entry: scope.CodeReviewEntry{Path: "deleted.go", BaseMode: "100644", BaseOID: "delBase"}, Reason: "cand_blob_changed", Module: "m"},
		{Entry: scope.CodeReviewEntry{Path: "link.txt", CandMode: "120000", CandOID: "linkNew"}, Reason: "cand_blob_changed", Module: "m"},
		{Entry: scope.CodeReviewEntry{Path: "gone-link.txt", CandMode: "120000", CandOID: "linkGone"}, Reason: "cand_blob_changed", Module: "m"},
	}
	ruleDeltas := []RuleDelta{{Path: "docs/rules.md", BaseMode: "100644", BaseOID: "ruleOld", CandMode: "100644", CandOID: "ruleNew"}}

	cfs, rds, _, _, _, err := buildDiffs(context.Background(), mem, wt, CandidateWorktree, hTree, wTree, "", changed, ruleDeltas, nil, prevSnap)
	if err != nil || len(cfs) != 4 || len(rds) != 1 || !strings.Contains(cfs[0].IncrementalDiff, "+v3") {
		t.Fatalf("buildDiffs branches failed: cfs=%+v rds=%+v err=%v", cfs, rds, err)
	}
	// Dirty applicable rule + ruleDelta sharing the same path:
	// 1) Editor save after hash-object -> Content empty, bogus diff omitted, single warning emitted.
	if err := os.MkdirAll(filepath.Join(wt, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "docs/dirty.md"), []byte("AFTER\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	beforeOID := gitBlobSHA1([]byte("BEFORE\n"))
	afterOID := gitBlobSHA1([]byte("AFTER\n"))
	wDirtyTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{"docs/dirty.md": {Mode: "100644", OID: beforeOID}})
	mem.objs[beforeOID] = BatchObject{OID: beforeOID, Type: "blob", Data: []byte("BEFORE\n")}
	dirtyDelta := []RuleDelta{{Path: "docs/dirty.md", BaseMode: "100644", BaseOID: beforeOID, CandMode: "100644", CandOID: beforeOID}}
	dirtyRef := []scope.TreeRef{{Path: "docs/dirty.md", Mode: "100644", OID: beforeOID}}
	_, rdsMismatch, arMismatch, warnMismatch, _, err := buildDiffs(context.Background(), mem, wt, CandidateWorktree, hTree, wDirtyTree, "", nil, dirtyDelta, dirtyRef, nil)
	if err != nil || len(rdsMismatch) != 0 || len(arMismatch) != 1 || arMismatch[0].Content != "" || len(warnMismatch) != 1 || !strings.Contains(warnMismatch[0], beforeOID) || !strings.Contains(warnMismatch[0], "Git attributes") {
		t.Fatalf("dirty rule OID mismatch failed: rds=%+v rules=%+v warns=%v err=%v", rdsMismatch, arMismatch, warnMismatch, err)
	}
	// 2) File disappeared mid-run while CandOID != "" -> bogus deletion diff omitted, single warning emitted.
	if err := os.Remove(filepath.Join(wt, "docs/dirty.md")); err != nil {
		t.Fatal(err)
	}
	_, rdsGone, arGone, warnGone, _, err := buildDiffs(context.Background(), mem, wt, CandidateWorktree, hTree, wDirtyTree, "", nil, dirtyDelta, dirtyRef, nil)
	if err != nil || len(rdsGone) != 0 || len(arGone) != 1 || arGone[0].Content != "" || len(warnGone) != 1 || !strings.Contains(warnGone[0], "unreadable") {
		t.Fatalf("disappeared dirty rule failed: rds=%+v rules=%+v warns=%v err=%v", rdsGone, arGone, warnGone, err)
	}
	// 3) Legitimate deletion (CandOID == "") -> normal deletion diff preserved, zero warnings.
	delDelta := []RuleDelta{{Path: "docs/dirty.md", BaseMode: "100644", BaseOID: beforeOID}}
	_, rdsDel, _, warnDel, _, err := buildDiffs(context.Background(), mem, wt, CandidateWorktree, hTree, hTree, "", nil, delDelta, nil, nil)
	if err != nil || len(rdsDel) != 1 || !strings.Contains(rdsDel[0].Diff, "-BEFORE") || len(warnDel) != 0 {
		t.Fatalf("legitimate rule deletion failed: rds=%+v warns=%v err=%v", rdsDel, warnDel, err)
	}
	// 4) Matching bytes recovery -> Content and diff restored, zero warnings.
	if err := os.WriteFile(filepath.Join(wt, "docs/dirty.md"), []byte("AFTER\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	matchDelta := []RuleDelta{{Path: "docs/dirty.md", BaseMode: "100644", BaseOID: beforeOID, CandMode: "100644", CandOID: afterOID}}
	matchRef := []scope.TreeRef{{Path: "docs/dirty.md", Mode: "100644", OID: afterOID}}
	_, rdsMatch, arMatch, warnMatch, _, err := buildDiffs(context.Background(), mem, wt, CandidateWorktree, hTree, wDirtyTree, "", nil, matchDelta, matchRef, nil)
	if err != nil || len(rdsMatch) != 1 || !strings.Contains(rdsMatch[0].Diff, "+AFTER") || len(arMatch) != 1 || arMatch[0].Content != "AFTER\n" || len(warnMatch) != 0 {
		t.Fatalf("dirty rule matching OID recovery failed: rds=%+v rules=%+v warns=%v err=%v", rdsMatch, arMatch, warnMatch, err)
	}
	errReader := &memBatchReader{err: errcode.New(errcode.ErrInternal, "boom")}
	if _, _, _, _, _, err := buildDiffs(context.Background(), errReader, wt, CandidateWorktree, hTree, wTree, "", changed, nil, nil, nil); err == nil {
		t.Error("expected ReadBatch error propagation")
	}

	// Oversized candObj > baseObj.
	overCand := buildChangedFile("o.txt", "m", "cand_blob_changed", "100644", "1", "100644", "2", false,
		BatchObject{Size: 10, Data: []byte("small")}, BatchObject{Oversized: true, Size: MaxDiffFileBytes + 99})
	if !overCand.OversizedSingleFile || overCand.DiffBytes != MaxDiffFileBytes+99 {
		t.Errorf("oversized cand unexpected: %+v", overCand)
	}

	// 4) Snapshot corrupted JSON fallback (both root delivery file and review section).
	cDir := t.TempDir()
	delivDir := filepath.Join(cDir, "mdf", "deliveries")
	if err := os.MkdirAll(delivDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(delivDir, "badroot.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, warns, err := loadReviewStateReadOnly(cDir, "badroot"); err != nil || len(warns) == 0 {
		t.Fatalf("corrupted root JSON should warn and fallback: warns=%v err=%v", warns, err)
	}
	if err := os.WriteFile(filepath.Join(delivDir, "badsec.json"), []byte(`{"review":"not-an-object"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, warns, err := loadReviewStateReadOnly(cDir, "badsec"); err != nil || len(warns) == 0 {
		t.Fatalf("corrupted review section should warn and fallback: warns=%v err=%v", warns, err)
	}
	// Persist over corrupted review section rebuilds cleanly.
	if _, warns, err := persistReviewUpdate(cDir, "badsec", nil, nil, fixedNow().Format(time.RFC3339)); err != nil || len(warns) == 0 {
		t.Fatalf("persist over corrupted review section failed: warns=%v err=%v", warns, err)
	}

	// 5) Telemetry generic secret edge cases (non-matches must return false).
	for _, line := range []string{
		"api_key without separator",
		"api_key = unquoted_val",
		`api_key = "short"`,
		`api_key = "dummy_example_value"`,
	} {
		if hasGenericSecretAssignment(line) {
			t.Errorf("line %q should not trigger secret suspect", line)
		}
	}
}

func TestDiffBaseContractsPrunedScopeAndNoSelfEdge(t *testing.T) {
	cfg := config.RepoConfig{
		Contracts: []string{"docs/contracts/global.yaml", "pkg/sdk/contract.yaml", "pkg/sdk/v2.yaml", "pkg/billing/contract.yaml"},
		Modules: map[string]config.ModuleConfig{
			"sdk":     {Path: "pkg/sdk"},
			"client":  {Path: "pkg/client", DependsOn: []string{"sdk"}},
			"billing": {Path: "pkg/billing"},
			"rep":     {Path: "pkg/rep", DependsOn: []string{"billing"}},
		},
	}
	allBase := []scope.TreeRef{
		{Path: "docs/contracts/global.yaml", Mode: "100644", OID: "g1"},
		{Path: "pkg/billing/contract.yaml", Mode: "100644", OID: "b1"},
		{Path: "pkg/sdk/contract.yaml", Mode: "100644", OID: "s1"},
	}

	// 1) Round 1 touches client; Round 2 adds unrelated rep (billing contract unchanged in B).
	r1Entries := []scope.CodeReviewEntry{
		{Path: "pkg/client/c.go", BaseMode: "100644", BaseOID: "c1", CandMode: "100644", CandOID: "c2"},
	}
	r1Rel := pruneRelevantBaseContracts(r1Entries, allBase, cfg, cfg)
	prevSnap := &ReviewedSnapshot{Entries: r1Entries, BaseContracts: r1Rel}

	r2Entries := []scope.CodeReviewEntry{
		{Path: "pkg/client/c.go", BaseMode: "100644", BaseOID: "c1", CandMode: "100644", CandOID: "c2"},
		{Path: "pkg/rep/r.go", BaseMode: "100644", BaseOID: "r1", CandMode: "100644", CandOID: "r2"},
	}
	r2Rel := pruneRelevantBaseContracts(r2Entries, allBase, cfg, cfg)
	clsAddMod := classifyIncremental(r2Entries, r2Entries, r2Rel, cfg, cfg, nil, prevSnap, nil)
	if len(clsAddMod.UpstreamChangedContracts) != 0 {
		t.Errorf("adding unrelated module must not falsely report upstream contract change, got %v", clsAddMod.UpstreamChangedContracts)
	}
	edgesAddMod := buildContractEdges([]ChangedFile{{Path: "pkg/rep/r.go", Module: "rep"}}, clsAddMod.Reference, clsAddMod.UpstreamChangedContracts, cfg, cfg, nil)
	for _, e := range edgesAddMod {
		if e.Kind == "upstream_contract_changed" {
			t.Errorf("unexpected false upstream_contract_changed edge: %+v", e)
		}
	}

	// 2) Reverting a previously edited module (r2 -> r1) must not report pruned contract as deleted.
	prevSnap2 := &ReviewedSnapshot{Entries: r2Entries, BaseContracts: r2Rel}
	clsRevertMod := classifyIncremental(r1Entries, r1Entries, r1Rel, cfg, cfg, nil, prevSnap2, nil)
	if len(clsRevertMod.UpstreamChangedContracts) != 0 {
		t.Errorf("reverting module must not falsely report pruned contract deletion, got %v", clsRevertMod.UpstreamChangedContracts)
	}

	// 3) Touching unowned root go.mod (full retention) and reverting it must not report false upstream changes.
	r2RootEntries := []scope.CodeReviewEntry{
		{Path: "go.mod", BaseMode: "100644", BaseOID: "m1", CandMode: "100644", CandOID: "m2"},
		{Path: "pkg/client/c.go", BaseMode: "100644", BaseOID: "c1", CandMode: "100644", CandOID: "c2"},
	}
	r2RootRel := pruneRelevantBaseContracts(r2RootEntries, allBase, cfg, cfg)
	clsRoot := classifyIncremental(r2RootEntries, r2RootEntries, r2RootRel, cfg, cfg, nil, prevSnap, nil)
	if len(clsRoot.UpstreamChangedContracts) != 0 {
		t.Errorf("touching root go.mod must not falsely report upstream contract change, got %v", clsRoot.UpstreamChangedContracts)
	}
	prevSnapRoot := &ReviewedSnapshot{Entries: r2RootEntries, BaseContracts: r2RootRel}
	clsRevertRoot := classifyIncremental(r1Entries, r1Entries, r1Rel, cfg, cfg, nil, prevSnapRoot, nil)
	if len(clsRevertRoot.UpstreamChangedContracts) != 0 {
		t.Errorf("reverting root go.mod must not falsely report upstream contract deletion, got %v", clsRevertRoot.UpstreamChangedContracts)
	}

	// 4) Genuine upstream contract addition & deletion inside interactive scope MUST still be detected.
	allBaseWithNew := append(append([]scope.TreeRef(nil), allBase...), scope.TreeRef{Path: "pkg/sdk/v2.yaml", Mode: "100644", OID: "sv2"})
	relWithNew := pruneRelevantBaseContracts(r1Entries, allBaseWithNew, cfg, cfg)
	clsRealAdd := classifyIncremental(r1Entries, r1Entries, relWithNew, cfg, cfg, nil, prevSnap, nil)
	if len(clsRealAdd.UpstreamChangedContracts) != 1 || clsRealAdd.UpstreamChangedContracts[0] != "pkg/sdk/v2.yaml" {
		t.Errorf("genuine upstream contract addition missed: got %v", clsRealAdd.UpstreamChangedContracts)
	}

	allBaseDeleted := []scope.TreeRef{
		{Path: "docs/contracts/global.yaml", Mode: "100644", OID: "g1"},
		{Path: "pkg/billing/contract.yaml", Mode: "100644", OID: "b1"},
	}
	relDeleted := pruneRelevantBaseContracts(r1Entries, allBaseDeleted, cfg, cfg)
	clsRealDel := classifyIncremental(r1Entries, r1Entries, relDeleted, cfg, cfg, nil, prevSnap, nil)
	if len(clsRealDel.UpstreamChangedContracts) != 1 || clsRealDel.UpstreamChangedContracts[0] != "pkg/sdk/contract.yaml" {
		t.Errorf("genuine upstream contract deletion missed: got %v", clsRealDel.UpstreamChangedContracts)
	}

	// 5) Genuine upstream contract change when owner module itself is touched MUST NOT produce self-loop edge,
	// while still emitting edge to touched consumer module.
	edgesSelf := buildContractEdges(
		[]ChangedFile{{Path: "pkg/sdk/sdk.go", Module: "sdk"}},
		[]ReferenceFile{{Path: "pkg/client/c.go", Module: "client", Reason: "upstream_contract_changed"}},
		[]string{"pkg/sdk/contract.yaml"},
		cfg, cfg, nil,
	)
	hasClientEdge := false
	for _, e := range edgesSelf {
		if e.Kind == "upstream_contract_changed" && e.Source == e.Target {
			t.Errorf("self-loop upstream_contract_changed edge must not be emitted: %+v", e)
		}
		if e.Kind == "upstream_contract_changed" && e.Source == "sdk" && e.Target == "client" && e.ContractPath == "pkg/sdk/contract.yaml" {
			hasClientEdge = true
		}
	}
	if !hasClientEdge {
		t.Errorf("expected sdk -> client upstream_contract_changed edge, got %+v", edgesSelf)
	}
}

func TestComputeUnifiedDiffTrailingNewlineBidirectional(t *testing.T) {
	// 1) Remove trailing newline on identical final line.
	dRem, hRem, linesRem, addRem, delRem := computeUnifiedDiff("nl.txt", []byte("same\n"), []byte("same"))
	wantRem := "--- a/nl.txt\n+++ b/nl.txt\n@@ -1,1 +1,1 @@\n-same\n+same\n\\ No newline at end of file\n"
	if dRem != wantRem || len(hRem) != 1 || linesRem != 4 || addRem != 1 || delRem != 1 {
		t.Errorf("remove-EOF-NL mismatch:\ngot (%d hunks, lines=%d, +%d/-%d):\n%q\nwant:\n%q", len(hRem), linesRem, addRem, delRem, dRem, wantRem)
	}

	// 2) Add trailing newline on identical final line.
	dAdd, hAdd, linesAdd, addAdd, delAdd := computeUnifiedDiff("nl.txt", []byte("same"), []byte("same\n"))
	wantAdd := "--- a/nl.txt\n+++ b/nl.txt\n@@ -1,1 +1,1 @@\n-same\n\\ No newline at end of file\n+same\n"
	if dAdd != wantAdd || len(hAdd) != 1 || linesAdd != 4 || addAdd != 1 || delAdd != 1 {
		t.Errorf("add-EOF-NL mismatch:\ngot (%d hunks, lines=%d, +%d/-%d):\n%q\nwant:\n%q", len(hAdd), linesAdd, addAdd, delAdd, dAdd, wantAdd)
	}

	// 3) Earlier line changed AND distant final line lost trailing newline -> both hunks emitted accurately.
	oldMulti := "l1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\nl9\nl10\n"
	newMulti := "L1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\nl9\nl10"
	dMulti, hMulti, _, addMulti, delMulti := computeUnifiedDiff("m.txt", []byte(oldMulti), []byte(newMulti))
	if len(hMulti) != 2 || addMulti != 2 || delMulti != 2 || !strings.Contains(dMulti, "-l10\n+l10\n\\ No newline at end of file\n") {
		t.Errorf("multi-hunk EOF-NL mismatch: hunks=%d +%d/-%d\n%s", len(hMulti), addMulti, delMulti, dMulti)
	}
}

func TestSplitOversizedUnitAndMultiReviewerDeepSubdirs(t *testing.T) {
	cfg := config.RepoConfig{
		Modules: map[string]config.ModuleConfig{
			"inner": {Path: "pkg/inner"},
		},
	}

	// 1) Single module within capacity, explicit --reviewers 2, nested pkg/inner/{a,b} -> 5+5 split by subdir.
	var ten []ChangedFile
	for i := 0; i < 10; i++ {
		sub := "a"
		if i >= 5 {
			sub = "b"
		}
		ten = append(ten, ChangedFile{
			Path:      fmt.Sprintf("pkg/inner/%s/f%02d.go", sub, i),
			Module:    "inner",
			DiffLines: 10,
			DiffBytes: 200,
		})
	}
	gTen := buildReviewGroups(ten, nil, nil, cfg, 2, true)
	if len(gTen) != 2 || len(gTen[0].Paths) != 5 || len(gTen[1].Paths) != 5 {
		t.Fatalf("expected 5+5 subdir split for single module with --reviewers 2, got %+v", gTen)
	}
	if !strings.HasPrefix(gTen[0].Paths[0], "pkg/inner/a/") || !strings.HasPrefix(gTen[1].Paths[0], "pkg/inner/b/") {
		t.Errorf("expected a/b subdir grouping, got %v / %v", gTen[0].Paths[0], gTen[1].Paths[0])
	}

	// 2) Nested multi-level oversized bucket: a/* (10), b/x/* (15), b/y/* (15) -> 3 groups [10, 15, 15].
	var nested []ChangedFile
	for i := 0; i < 10; i++ {
		nested = append(nested, ChangedFile{Path: fmt.Sprintf("pkg/inner/a/f%02d.go", i), Module: "inner", DiffLines: 10, DiffBytes: 200})
	}
	for i := 0; i < 15; i++ {
		nested = append(nested, ChangedFile{Path: fmt.Sprintf("pkg/inner/b/x/f%02d.go", i), Module: "inner", DiffLines: 10, DiffBytes: 200})
	}
	for i := 0; i < 15; i++ {
		nested = append(nested, ChangedFile{Path: fmt.Sprintf("pkg/inner/b/y/f%02d.go", i), Module: "inner", DiffLines: 10, DiffBytes: 200})
	}
	gNested := buildReviewGroups(nested, nil, nil, cfg, 3, true)
	if len(gNested) != 3 || len(gNested[0].Paths) != 10 || len(gNested[1].Paths) != 15 || len(gNested[2].Paths) != 15 {
		t.Fatalf("expected [10, 15, 15] nested subdir groups, got %+v", gNested)
	}

	// 3) Flat leaf directory fallback: 30 files in one leaf dir still split cleanly within MaxGroupTextFiles.
	var flat []ChangedFile
	for i := 0; i < 30; i++ {
		flat = append(flat, ChangedFile{Path: fmt.Sprintf("pkg/inner/flat/f%02d.go", i), Module: "inner", DiffLines: 10, DiffBytes: 200})
	}
	gFlat := buildReviewGroups(flat, nil, nil, cfg, 2, true)
	if len(gFlat) != 2 || gFlat[0].TextFiles > MaxGroupTextFiles || gFlat[1].TextFiles > MaxGroupTextFiles {
		t.Fatalf("flat leaf dir fallback unexpected: %+v", gFlat)
	}
}

func TestCodeDigestStableAcrossHardIsolatedEditsForRootAndNested(t *testing.T) {
	base := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"pkg/a/f.go":           {Mode: "100644", OID: "a0"},
		"docs/review/rules.md": {Mode: "100644", OID: "r0"},
	})
	srcOnly := map[string]gitprobe.TreeEntry{
		"pkg/a/f.go":           {Mode: "100644", OID: "a1"},
		"docs/review/rules.md": {Mode: "100644", OID: "r0"},
	}
	isolatedPaths := []string{
		"docs/spec.md",
		"changes/unreleased/n.md",
		"AGENTS.md",
		"pkg/a/AGENTS.md",
		"CHANGELOG.md",
		".agents/skills/mdf/SKILL.md",
	}
	for _, modPath := range []string{".", "pkg/a"} {
		cfg := config.RepoConfig{
			Present:     true,
			Trunk:       "v4",
			MergeMode:   "local",
			ReviewRules: []string{"docs/review/rules.md"},
			Modules:     map[string]config.ModuleConfig{"a": {Path: modPath}},
		}
		calc := func(entries map[string]gitprobe.TreeEntry) string {
			tv := gitprobe.NewTreeView(entries)
			proj := scope.Project(scope.ProjectInput{
				RepoRoot: "/repo",
				Config:   cfg,
				Probe:    gitprobe.ProbeResult{Branch: "feat/iso", B: base, H: tv, W: tv},
			})
			rel := pruneRelevantBaseContracts(proj.Worktree.CodeReview.Changed, proj.Worktree.CodeReview.BaseContracts, cfg, cfg)
			return ComputeCodeDigest(proj.Worktree.CodeReview.Changed, rel, cfg.ReviewRules, proj.Worktree.CodeReview.ReviewRules)
		}
		want := calc(srcOnly)
		cur := make(map[string]gitprobe.TreeEntry, len(srcOnly)+len(isolatedPaths))
		for k, v := range srcOnly {
			cur[k] = v
		}
		for i, rel := range isolatedPaths {
			cur[rel] = gitprobe.TreeEntry{Mode: "100644", OID: fmt.Sprintf("iso-%d", i)}
			if got := calc(cur); got != want {
				t.Fatalf("path=%q: isolated edit %q changed code_digest (%s != %s)", modPath, rel, got, want)
			}
		}
		// Contrast: editing configured review_rules MUST change code_digest.
		cur["docs/review/rules.md"] = gitprobe.TreeEntry{Mode: "100644", OID: "r1"}
		if got := calc(cur); got == want {
			t.Fatalf("path=%q: review_rules edit must invalidate code_digest", modPath)
		}
	}
}

func TestIncrementalClassificationPartialWithdrawal(t *testing.T) {
	cfg := config.RepoConfig{
		Contracts: []string{"docs/contracts/global.yaml", "pkg/sdk/contract.yaml"},
		Modules: map[string]config.ModuleConfig{
			"sdk": {Path: "pkg/sdk"},
			"a":   {Path: "pkg/a", DependsOn: []string{"sdk"}},
			"b":   {Path: "pkg/b", DependsOn: []string{"a"}},
			"c":   {Path: "pkg/c"},
		},
	}
	eAF := scope.CodeReviewEntry{Path: "pkg/a/f.go", BaseMode: "100644", BaseOID: "af1", CandMode: "100644", CandOID: "af2"}
	eAG := scope.CodeReviewEntry{Path: "pkg/a/g.go", BaseMode: "100644", BaseOID: "ag1", CandMode: "100644", CandOID: "ag2"}
	eBF := scope.CodeReviewEntry{Path: "pkg/b/f.go", BaseMode: "100644", BaseOID: "bf1", CandMode: "100644", CandOID: "bf2"}
	eCF := scope.CodeReviewEntry{Path: "pkg/c/f.go", BaseMode: "100644", BaseOID: "cf1", CandMode: "100644", CandOID: "cf2"}
	eSDKC := scope.CodeReviewEntry{Path: "pkg/sdk/contract.yaml", BaseMode: "100644", BaseOID: "sc1", CandMode: "100644", CandOID: "sc2"}
	eGlobC := scope.CodeReviewEntry{Path: "docs/contracts/global.yaml", BaseMode: "100644", BaseOID: "gc1", CandMode: "100644", CandOID: "gc2"}

	// 1) Tier 1: same-module sibling promoted to Changed, direct neighbor to Reference, unrelated stays Unchanged.
	prev1 := &ReviewedSnapshot{Entries: []scope.CodeReviewEntry{eAF, eAG, eBF, eCF}}
	cur1 := []scope.CodeReviewEntry{eAG, eBF, eCF}
	cls1 := classifyIncremental(cur1, cur1, nil, cfg, cfg, nil, prev1, nil)
	if len(cls1.Changed) != 1 || cls1.Changed[0].Entry.Path != "pkg/a/g.go" || cls1.Changed[0].Reason != "scope_withdrawn" {
		t.Fatalf("Tier 1 changed mismatch: %+v", cls1.Changed)
	}
	if len(cls1.Reference) != 1 || cls1.Reference[0].Path != "pkg/b/f.go" || cls1.Reference[0].Reason != "module_interaction" {
		t.Fatalf("Tier 1 reference mismatch: %+v", cls1.Reference)
	}
	if cls1.UnchangedCount != 1 {
		t.Fatalf("Tier 1 unchanged expected 1, got %d", cls1.UnchangedCount)
	}

	// 2) Tier 2: sole file in module a withdrawn -> direct neighbor b promoted to Changed, unrelated c stays Unchanged.
	prev2 := &ReviewedSnapshot{Entries: []scope.CodeReviewEntry{eAF, eBF, eCF}}
	cur2 := []scope.CodeReviewEntry{eBF, eCF}
	cls2 := classifyIncremental(cur2, cur2, nil, cfg, cfg, nil, prev2, nil)
	if len(cls2.Changed) != 1 || cls2.Changed[0].Entry.Path != "pkg/b/f.go" || cls2.Changed[0].Reason != "scope_withdrawn" || len(cls2.Reference) != 0 || cls2.UnchangedCount != 1 {
		t.Fatalf("Tier 2 unexpected: changed=%+v ref=%+v unchanged=%d", cls2.Changed, cls2.Reference, cls2.UnchangedCount)
	}

	// 3) Tier 3 fallback: cross-module unrelated (withdraw a, only c remains) -> c promoted to Changed.
	prev3 := &ReviewedSnapshot{Entries: []scope.CodeReviewEntry{eAF, eCF}}
	cur3 := []scope.CodeReviewEntry{eCF}
	cls3 := classifyIncremental(cur3, cur3, nil, cfg, cfg, nil, prev3, nil)
	if len(cls3.Changed) != 1 || cls3.Changed[0].Entry.Path != "pkg/c/f.go" || cls3.Changed[0].Reason != "scope_withdrawn" || cls3.UnchangedCount != 0 {
		t.Fatalf("Tier 3 unexpected: changed=%+v unchanged=%d", cls3.Changed, cls3.UnchangedCount)
	}

	// 4) Withdrawn module contract propagates to transitive consumers (a, b) while unrelated c stays Unchanged.
	prevModC := &ReviewedSnapshot{Entries: []scope.CodeReviewEntry{eSDKC, eAF, eBF, eCF}}
	curModC := []scope.CodeReviewEntry{eAF, eBF, eCF}
	clsModC := classifyIncremental(curModC, curModC, nil, cfg, cfg, nil, prevModC, nil)
	if len(clsModC.Changed) != 2 || clsModC.UnchangedCount != 1 {
		t.Fatalf("withdrawn module contract unexpected: changed=%+v unchanged=%d", clsModC.Changed, clsModC.UnchangedCount)
	}

	// 5) Withdrawn global contract + concurrent edit to c -> c in Changed, remaining a/b surfaced as Reference (contract_changed).
	prevGlobC := &ReviewedSnapshot{Entries: []scope.CodeReviewEntry{eGlobC, eAF, eCF}}
	eCFEdited := eCF
	eCFEdited.CandOID = "cf3"
	curGlobC := []scope.CodeReviewEntry{eAF, eCFEdited}
	clsGlobC := classifyIncremental(curGlobC, curGlobC, nil, cfg, cfg, nil, prevGlobC, nil)
	if len(clsGlobC.Changed) != 1 || clsGlobC.Changed[0].Entry.Path != "pkg/c/f.go" || len(clsGlobC.Reference) != 1 || clsGlobC.Reference[0].Reason != "contract_changed" {
		t.Fatalf("withdrawn global contract + edit unexpected: changed=%+v ref=%+v", clsGlobC.Changed, clsGlobC.Reference)
	}

	// 6) Narrow diagnostic slice WITHOUT actual withdrawal must not falsely trigger scope_withdrawn.
	full := []scope.CodeReviewEntry{eAF, eCF}
	narrow := []scope.CodeReviewEntry{eCF}
	clsNarrow := classifyIncremental(narrow, full, nil, cfg, cfg, nil, prev3, nil)
	if len(clsNarrow.Changed) != 0 || len(clsNarrow.Reference) != 0 || clsNarrow.UnchangedCount != 1 {
		t.Fatalf("narrow slice without withdrawal must stay unchanged: changed=%+v ref=%+v unchanged=%d", clsNarrow.Changed, clsNarrow.Reference, clsNarrow.UnchangedCount)
	}
}

func TestPrimaryModuleForPathMultiPathDeepestPrefix(t *testing.T) {
	t.Parallel()
	mods := map[string]config.ModuleConfig{
		"broad": {Path: "pkg", Paths: []string{"pkg", "zzz/very/long/unrelated/path"}},
		"sub":   {Path: "a", Paths: []string{"a", "pkg/sub/deep"}},
	}
	if got := primaryModuleForPath("pkg/sub/deep/file.go", mods); got != "sub" {
		t.Fatalf("expected deepest matching prefix 'sub', got %q", got)
	}
	if got := primaryModuleForPath("pkg/other.go", mods); got != "broad" {
		t.Fatalf("expected 'broad', got %q", got)
	}
}
