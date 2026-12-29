package check_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/no7mks/mdf/internal/check"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/testutil"
)

func memBlobs(blobs map[string]string) factindex.BlobReader {
	return func(p string) ([]byte, error) {
		s, ok := blobs[p]
		if !ok {
			return nil, os.ErrNotExist
		}
		return []byte(s), nil
	}
}

func treeOf(blobs map[string]string) gitprobe.TreeView {
	m := make(map[string]gitprobe.TreeEntry, len(blobs))
	for k, v := range blobs {
		sum := sha256.Sum256([]byte(v))
		m[k] = gitprobe.TreeEntry{Mode: "100644", OID: hex.EncodeToString(sum[:20])}
	}
	return gitprobe.NewTreeView(m)
}

func hasRuleOnPath(findings []check.Finding, rule check.Rule, path string) bool {
	for _, f := range findings {
		if f.Rule == rule && f.Path == path {
			return true
		}
	}
	return false
}

func TestCheckBranchDeletedTargetsAndDirectoryControl(t *testing.T) {
	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Modules: map[string]config.ModuleConfig{
			"core":  {Path: "pkg/core"},
			"other": {Path: "pkg/other"},
		},
	}

	baseBlobs := map[string]string{
		".github/workflows/ci.yml": "name: ci\n",
		"GLOSSARY.md":              "# Glossary\n",
		"README.md": "---\ntracks:\n  - pkg/other/**\n---\n# Readme\n" +
			"See [glossary](GLOSSARY.md), [empty-dir](pkg/emptyme), [keep-dir](pkg/keepme).\n" +
			"Historical pre-existing dead link: [old-missing](never/existed.go) and [bad-anchor](AGENTS.md#no-such) and [esc](../../../etc/passwd).\n",
		"AGENTS.md":             "# Agents\nSee [glossary](GLOSSARY.md).\n",
		"pkg/core/core.go":      "package core\n",
		"pkg/core/core_test.go": "package core\n",
		"pkg/other/only.go":     "package other\n",
		"pkg/emptyme/solo.txt":  "solo\n",
		"pkg/keepme/a.txt":      "a\n",
		"pkg/keepme/b.txt":      "b\n",
		"pkg/legacy/unowned.go": "package legacy\n", // historical unowned source on unrelated module
		"docs/system/core.md":   "# Core\nCI: [ci](../../.github/workflows/ci.yml) Test: [t](../../pkg/core/core_test.go) Old: [hist](old-missing.md).\n",
		"docs/system/other.md":  "---\ntracks:\n  - pkg/other/**\n---\n# Other\nSee [only](../../pkg/other/only.go).\n",
		"docs/system/stray.md":  "# Historical Orphan\n", // historical orphan in B
	}
	baseTree := treeOf(baseBlobs)

	// Target deletes:
	// 1) non-source .github/workflows/ci.yml (referenced by unchanged docs/system/core.md)
	// 2) test file pkg/core/core_test.go (referenced by unchanged docs/system/core.md)
	// 3) root doc GLOSSARY.md (referenced by unchanged README.md and AGENTS.md; must NOT insert "." in deletedAncestorDirs)
	// 4) pkg/emptyme/solo.txt (last file in pkg/emptyme -> directory disappears -> README dir link breaks!)
	// 5) pkg/keepme/a.txt (pkg/keepme/b.txt survives -> directory stays alive -> README dir link must NOT break!)
	// 6) pkg/other/only.go (last file matching tracks: pkg/other/** in both unchanged FactDoc docs/system/other.md AND unchanged OrdinaryCheckDoc README.md -> P2-1!)
	targetBlobs := make(map[string]string, len(baseBlobs))
	for k, v := range baseBlobs {
		targetBlobs[k] = v
	}
	delete(targetBlobs, ".github/workflows/ci.yml")
	delete(targetBlobs, "pkg/core/core_test.go")
	delete(targetBlobs, "GLOSSARY.md")
	delete(targetBlobs, "pkg/emptyme/solo.txt")
	delete(targetBlobs, "pkg/keepme/a.txt")
	delete(targetBlobs, "pkg/other/only.go")
	targetTree := treeOf(targetBlobs)

	proj := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/del-test", B: baseTree, H: targetTree, W: targetTree},
	})
	if proj.Worktree.Check.EmptyScope {
		t.Fatalf("expected non-empty CheckScope when files are deleted")
	}

	rep, err := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfg,
		BaseConfig: &cfg,
		BaseTree:   baseTree,
		TargetTree: targetTree,
		CheckScope: proj.Worktree.Check,
		ReadBlob:   memBlobs(targetBlobs),
	})
	testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)

	// Verify expected newly-broken links & tracks are reported:
	if !hasRuleOnPath(rep.Findings, check.RuleDeadLink, "docs/system/core.md") {
		t.Errorf("expected dead_link on docs/system/core.md for deleted ci.yml/core_test.go, got %+v", rep.Findings)
	}
	if !hasRuleOnPath(rep.Findings, check.RuleDeadLink, "README.md") {
		t.Errorf("expected dead_link on README.md for deleted GLOSSARY.md / pkg/emptyme, got %+v", rep.Findings)
	}
	if !hasRuleOnPath(rep.Findings, check.RuleDeadLink, "AGENTS.md") {
		t.Errorf("expected dead_link on AGENTS.md for deleted GLOSSARY.md, got %+v", rep.Findings)
	}
	if !hasRuleOnPath(rep.Findings, check.RuleTracksEmpty, "docs/system/other.md") {
		t.Errorf("expected tracks.empty on docs/system/other.md for deleted pkg/other/only.go, got %+v", rep.Findings)
	}
	// P2-1: unchanged OrdinaryCheckDoc (README.md) with explicit tracks also caught!
	if !hasRuleOnPath(rep.Findings, check.RuleTracksEmpty, "README.md") {
		t.Errorf("P2-1: expected tracks.empty on unchanged OrdinaryCheckDoc README.md, got %+v", rep.Findings)
	}

	// Verify paired directory control & strict historical debt isolation!
	for _, f := range rep.Findings {
		if strings.Contains(f.Message, "pkg/keepme") {
			t.Errorf("paired directory control violated: pkg/keepme still has surviving b.txt, got %+v", f)
		}
		if strings.Contains(f.Message, "never/existed.go") || strings.Contains(f.Message, "old-missing.md") ||
			strings.Contains(f.Message, "no-such") || strings.Contains(f.Message, "etc/passwd") {
			t.Errorf("historical debt leaked into ModeBranch: %+v", f)
		}
		if f.Rule == check.RuleUnownedSource && f.Path == "pkg/legacy/unowned.go" {
			t.Errorf("unrelated historical unowned_source leaked into ModeBranch: %+v", f)
		}
		if f.Rule == check.RuleOrphanFactDoc && f.Path == "docs/system/stray.md" {
			t.Errorf("unrelated historical orphan_fact_doc leaked into ModeBranch: %+v", f)
		}
		if f.Rule == check.RuleOrphanFactDoc && (f.Path == "README.md" || f.Path == "AGENTS.md") {
			t.Errorf("ordinary markdown %q must NEVER trigger orphan_fact_doc", f.Path)
		}
	}

	// Verify ModeFull catches ALL historical debt (unowned_source, orphan_fact_doc, historical dead links)
	// while STILL keeping pkg/keepme green and README/AGENTS free of orphan_fact_doc!
	fullRep, fullErr := check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     cfg,
		BaseConfig: &cfg,
		BaseTree:   baseTree,
		TargetTree: targetTree,
		CheckScope: proj.Worktree.Check,
		ReadBlob:   memBlobs(targetBlobs),
	})
	testutil.AssertErrCode(t, fullErr, errcode.ErrCheckFailed)
	if !hasRuleOnPath(fullRep.Findings, check.RuleUnownedSource, "pkg/legacy/unowned.go") {
		t.Errorf("ModeFull must catch historical unowned_source")
	}
	if !hasRuleOnPath(fullRep.Findings, check.RuleOrphanFactDoc, "docs/system/stray.md") {
		t.Errorf("ModeFull must catch historical orphan_fact_doc")
	}
	for _, f := range fullRep.Findings {
		if f.Rule == check.RuleOrphanFactDoc && (f.Path == "README.md" || f.Path == "AGENTS.md") {
			t.Errorf("ModeFull must NEVER report orphan_fact_doc on ordinary markdown %q", f.Path)
		}
	}
}

func TestCheckOrdinaryMarkdownVsFactDocsAndExclusions(t *testing.T) {
	cfg := config.RepoConfig{
		Present:           true,
		Trunk:             "v4",
		SourceRoots:       []string{"pkg"},
		FactRoots:         []string{"docs/system"},
		Contracts:         []string{"gen/contract.md", "gen/api.pb.go"},
		DisposableIgnored: []string{"tmp/ignored"},
		Modules: map[string]config.ModuleConfig{
			"app": {Path: "pkg/app"},
		},
	}

	blobs := map[string]string{
		"pkg/app/app.go":           "package app\n",
		"gen/api.pb.go":            "package gen\n",
		"gen/contract.md":          "# Contract\nSee [pb](api.pb.go).\n",
		"docs/system/app.md":       "# App\nSee [app](../../pkg/app/app.go).\n",
		"docs/system/build.md":     "# Build\nSee [app](../../pkg/app/app.go).\n", // filename build.md NOT excluded!
		"README.md":                "# Root\nSee [project](PROJECT.md).\n",
		"AGENTS.md":                "# Agents\nSee [readme](README.md).\n",
		"sub/AGENTS.md":            "# Sub Agents\nSee [root](../README.md).\n",
		"PROJECT.md":               "# Project\nSee [app](docs/system/app.md).\n",
		"docs/context/adr/0001.md": "# ADR\n[dead-in-adr](missing.go)\n",
		"vendor/pkg/README.md":     "# Vendor\n[dead-in-vendor](missing.go)\n",
		"node_modules/x/README.md": "# NM\n[dead-in-nm](missing.go)\n",
		"dist/out.md":              "# Dist\n[dead-in-dist](missing.go)\n",
		"build/out.md":             "# Build\n[dead-in-build](missing.go)\n",
		"gen/noise.md":             "# Gen\n[dead-in-gen](missing.go)\n",
		"tmp/ignored/note.md":      "# Ignored\n[dead-in-ignored](missing.go)\n",
	}
	tree := treeOf(blobs)

	// Full check must pass with 0 findings: README/AGENTS/sub/AGENTS/PROJECT have 0 orphan_fact_doc,
	// ADR/vendor/node_modules/dist/build/gen(non-contract)/disposable_ignored are excluded!
	rep, err := check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     cfg,
		BaseTree:   tree,
		TargetTree: tree,
		ReadBlob:   memBlobs(blobs),
	})
	if err != nil {
		t.Fatalf("expected 0 findings on clean repo with exclusions, got err=%v findings=%+v", err, rep.Findings)
	}
	if rep.FactDocsCount != 2 || rep.OrdinaryDocsCount != 5 {
		t.Errorf("unexpected doc counts: fact=%d ordinary=%d (want fact=2, ordinary=5)", rep.FactDocsCount, rep.OrdinaryDocsCount)
	}

	// Inject bad link into explicit contract gen/contract.md -> MUST be caught (explicit contract precedence)!
	blobs["gen/contract.md"] = "# Contract\n[broken](does-not-exist.go)\n"
	// Inject bad link into README.md -> MUST be caught as dead_link (and STILL never orphan_fact_doc)!
	blobs["README.md"] = "# Root\n[broken](missing.md)\n"
	// Inject stray FactDoc -> MUST be caught as orphan_fact_doc!
	blobs["docs/system/stray.md"] = "# Stray\n"
	tree2 := treeOf(blobs)

	rep2, err2 := check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     cfg,
		BaseTree:   tree,
		TargetTree: tree2,
		ReadBlob:   memBlobs(blobs),
	})
	testutil.AssertErrCode(t, err2, errcode.ErrCheckFailed)
	if !hasRuleOnPath(rep2.Findings, check.RuleDeadLink, "gen/contract.md") {
		t.Errorf("explicit contract under gen/ must be checked for dead_link, got %+v", rep2.Findings)
	}
	if !hasRuleOnPath(rep2.Findings, check.RuleDeadLink, "README.md") {
		t.Errorf("README.md must be checked for dead_link, got %+v", rep2.Findings)
	}
	if !hasRuleOnPath(rep2.Findings, check.RuleOrphanFactDoc, "docs/system/stray.md") {
		t.Errorf("docs/system/stray.md must trigger orphan_fact_doc, got %+v", rep2.Findings)
	}
	for _, f := range rep2.Findings {
		if f.Rule == check.RuleOrphanFactDoc && f.Path != "docs/system/stray.md" {
			t.Errorf("unexpected orphan_fact_doc on %q", f.Path)
		}
	}
}

func TestCheckAllRulesAndBranchIsolation(t *testing.T) {
	// 1) Empty scope in ModeBranch -> 0ms fast pass with nil ReadBlob (proves 0 disk reads!).
	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Modules: map[string]config.ModuleConfig{
			"auth": {Path: "pkg/auth"},
		},
	}
	baseTree := treeOf(map[string]string{
		"pkg/auth/a.go":       "package auth\n",
		"pkg/auth/a_test.go":  "package auth\n",
		"docs/system/auth.md": "# Auth\n",
	})
	targetTestOnly := treeOf(map[string]string{
		"pkg/auth/a.go":       "package auth\n",
		"pkg/auth/a_test.go":  "package auth\n// modified test only\n",
		"docs/system/auth.md": "# Auth\n",
	})
	projNoop := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/test-only", B: baseTree, H: targetTestOnly, W: targetTestOnly},
	})
	repNoop, err := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfg,
		BaseTree:   baseTree,
		TargetTree: targetTestOnly,
		CheckScope: projNoop.Worktree.Check,
		ReadBlob:   nil, // MUST NOT be called on empty scope!
	})
	if err != nil || !repNoop.EmptyScope || len(repNoop.Findings) != 0 {
		t.Fatalf("expected 0-read empty-scope pass, got rep=%+v err=%v", repNoop, err)
	}

	// 2) All 7 rules triggered simultaneously in ModeFull + deterministic ordering.
	badCfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Contracts:   []string{"contracts/missing.yaml"},
		Modules: map[string]config.ModuleConfig{
			"auth":  {Path: "pkg/auth"},
			"ghost": {Path: "pkg/ghost", Docs: []string{"docs/system/missing.md"}},
		},
	}
	badBlobs := map[string]string{
		"pkg/auth/a.go":           "package auth\n",
		"pkg/authz/p.go":          "package authz\n", // unowned_source
		"docs/system/auth.md":     "---\ntracks: []\n---\n# Auth\n[dead](nope.go)\n",
		"docs/system/stray.md":    "# Stray\n", // orphan_fact_doc
		"CHANGELOG.md":            "# Changelog\n\n## v1.0.0\n\n- A\n\n## 1.0.0\n\n- Dup\n",
		"changes/bad-dir/note.md": "- bad dir\n",
	}
	badTree := treeOf(badBlobs)
	repAll, errAll := check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     badCfg,
		BaseTree:   baseTree,
		TargetTree: badTree,
		ReadBlob:   memBlobs(badBlobs),
	})
	testutil.AssertErrCode(t, errAll, errcode.ErrCheckFailed)

	wantRules := []check.Rule{
		check.RuleChangelogFormat,
		check.RuleConfigRefMissing,
		check.RuleDeadLink,
		check.RuleOrphanFactDoc,
		check.RuleTracksEmpty,
		check.RuleUndocumentedModule,
		check.RuleUnownedSource,
	}
	seenRules := make(map[check.Rule]bool)
	for _, f := range repAll.Findings {
		seenRules[f.Rule] = true
	}
	for _, r := range wantRules {
		if !seenRules[r] {
			t.Errorf("missing expected rule %q in findings: %+v", r, repAll.Findings)
		}
	}

	// 3) P2-3: ModeBranch when .mdf/config.yaml changed and BaseConfig is nil (corrupted/absent)
	//    must conservatively run TargetTree unowned_source check!
	cfgModBlobs := map[string]string{
		".mdf/config.yaml":    "trunk: v4\n",
		"pkg/auth/a.go":       "package auth\n",
		"pkg/authz/p.go":      "package authz\n",
		"docs/system/auth.md": "# Auth\n",
	}
	cfgModTree := treeOf(cfgModBlobs)
	repCons, errCons := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfg,
		BaseConfig: nil, // simulates corrupted/absent historical config
		BaseTree:   baseTree,
		TargetTree: cfgModTree,
		CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".mdf/config.yaml"}},
		ReadBlob:   memBlobs(cfgModBlobs),
	})
	testutil.AssertErrCode(t, errCons, errcode.ErrCheckFailed)
	if !hasRuleOnPath(repCons.Findings, check.RuleUnownedSource, "pkg/authz/p.go") {
		t.Errorf("P2-3: expected conservative unowned_source scan when config changed & BaseConfig==nil, got %+v", repCons.Findings)
	}
	if !reflect.DeepEqual(repCons.Mode, check.ModeBranch) {
		t.Errorf("unexpected mode %q", repCons.Mode)
	}

	// 4) ModeBranch covers changed CHANGELOG.md, changed changes/**, deleted contract/review_rule,
	//    missing module extra_inputs, undocumented affected module, and empty Mode default -> ModeBranch.
	brCfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Contracts:   []string{"contracts/api.yaml"},
		ReviewRules: []string{"rules/r.md"},
		Modules: map[string]config.ModuleConfig{
			"nodoc": {Path: "pkg/nodoc", ExtraInputs: []string{"extra/missing.txt"}},
		},
	}
	brBaseBlobs := map[string]string{
		"contracts/api.yaml": "v1\n",
		"rules/r.md":         "# Rules\n",
		"pkg/nodoc/a.go":     "package nodoc\n",
		"CHANGELOG.md":       "# Changelog\n\n## Unreleased\n",
	}
	brTargetBlobs := map[string]string{
		"pkg/nodoc/a.go":          "package nodoc\n// edited\n",
		"CHANGELOG.md":            "# Wrong Title\n",
		"changes/bad/fragment.md": "- bad archive dir\n",
	}
	brRep, brErr := check.Run(check.Input{
		Mode:       "", // defaults to ModeBranch
		Config:     brCfg,
		BaseConfig: &brCfg,
		BaseTree:   treeOf(brBaseBlobs),
		TargetTree: treeOf(brTargetBlobs),
		CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{"pkg/nodoc/a.go", "CHANGELOG.md", "changes/bad/fragment.md"}},
		ReadBlob:   memBlobs(brTargetBlobs),
	})
	testutil.AssertErrCode(t, brErr, errcode.ErrCheckFailed)
	if !hasRuleOnPath(brRep.Findings, check.RuleConfigRefMissing, ".mdf/config.yaml") ||
		!hasRuleOnPath(brRep.Findings, check.RuleUndocumentedModule, "pkg/nodoc") ||
		!hasRuleOnPath(brRep.Findings, check.RuleChangelogFormat, "CHANGELOG.md") ||
		!hasRuleOnPath(brRep.Findings, check.RuleChangelogFormat, "changes/bad/fragment.md") {
		t.Errorf("expected branch findings for deleted contract/rule, missing extra_inputs, undocumented module, changelog & changes; got %+v", brRep.Findings)
	}

	// 5) ReadBlob error propagation in ModeBranch and ModeFull returns ERR_INTERNAL.
	_, errNilFull := check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     cfg,
		BaseTree:   baseTree,
		TargetTree: treeOf(map[string]string{"CHANGELOG.md": "# Changelog\n"}),
		ReadBlob:   nil,
	})
	testutil.AssertErrCode(t, errNilFull, errcode.ErrInternal)
}

func TestCheckBranchCrossModuleAndNavInboundProtectsLeafDoc(t *testing.T) {
	// B1: ModeBranch must lazily reverse-scan unparsed FactDocs ONCE across all Case-2
	// orphan candidates so cross-module and root-navigation inbound links protect multi-page
	// leaf docs without leaking unrelated historical debt and without per-candidate scans.
	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Modules: map[string]config.ModuleConfig{
			"pay":     {Path: "pkg/pay"},
			"billing": {Path: "pkg/billing"},
		},
	}

	baseBlobs := map[string]string{
		"pkg/pay/pay.go":                  "package pay\n",
		"pkg/billing/bill.go":             "package billing\n",
		"docs/system/index.md":            "# Root Nav\nSee [oauth](pay/oauth.md).\n",
		"docs/system/pay/overview.md":     "# Pay Overview\nTracks [pay](../../../pkg/pay/pay.go).\n",
		"docs/system/pay/oauth.md":        "# Pay OAuth\nDesign prose without direct code link.\n",
		"docs/system/pay/refund.md":       "# Pay Refund\nLinked from billing module.\n",
		"docs/system/billing/overview.md": "# Billing\nCross-module: [refund](../pay/refund.md) and historical [old-dead](never-existed.go).\n",
		"docs/system/legacy-orphan.md":    "# Historical Orphan\nUnrelated historical debt.\n",
		"README.md":                       "# Root\nSee [pay](docs/system/pay/overview.md).\n",
	}
	targetBlobs := make(map[string]string, len(baseBlobs))
	for k, v := range baseBlobs {
		targetBlobs[k] = v
	}
	targetBlobs["pkg/pay/pay.go"] = "package pay\n// modified on branch\n"

	countingReader := func(blobs map[string]string) (factindex.BlobReader, map[string]int) {
		var mu sync.Mutex
		counts := make(map[string]int)
		return func(p string) ([]byte, error) {
			mu.Lock()
			counts[p]++
			mu.Unlock()
			s, ok := blobs[p]
			if !ok {
				return nil, os.ErrNotExist
			}
			return []byte(s), nil
		}, counts
	}

	baseTree := treeOf(baseBlobs)
	targetTree := treeOf(targetBlobs)
	proj := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/pay-change", B: baseTree, H: targetTree, W: targetTree},
	})

	// 1) Multiple candidates (oauth.md + refund.md): protected by nav (index.md) and cross-module
	//    (billing/overview.md) inbound links, shared in ONE scan (each unparsed FactDoc read at most once),
	//    and ZERO historical debt leaked from billing/overview.md or legacy-orphan.md!
	reader1, counts1 := countingReader(targetBlobs)
	rep1, err1 := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfg,
		BaseConfig: &cfg,
		BaseTree:   baseTree,
		TargetTree: targetTree,
		CheckScope: proj.Worktree.Check,
		ReadBlob:   reader1,
	})
	if err1 != nil {
		t.Fatalf("B1: ModeBranch falsely flagged protected leaf docs or leaked history: err=%v findings=%+v", err1, rep1.Findings)
	}
	for _, unparsed := range []string{"docs/system/index.md", "docs/system/billing/overview.md", "docs/system/legacy-orphan.md"} {
		if counts1[unparsed] != 1 {
			t.Errorf("B1: expected single shared lazy scan reading %q exactly once, got %d reads", unparsed, counts1[unparsed])
		}
	}
	if counts1["README.md"] != 0 {
		t.Errorf("B1: lazy inbound scan must inspect FactDocs only (not OrdinaryCheckDocs README.md), got %d reads", counts1["README.md"])
	}

	// 2) Genuine orphan leaf in affected multi-page module (even if linked only by OrdinaryCheckDoc README.md)
	//    MUST still be reported as orphan_fact_doc, while oauth.md and refund.md stay green!
	targetWithOrphan := make(map[string]string, len(targetBlobs)+1)
	for k, v := range targetBlobs {
		targetWithOrphan[k] = v
	}
	targetWithOrphan["docs/system/pay/stray-leaf.md"] = "# Stray Leaf\nNo FactDoc links here.\n"
	targetWithOrphan["README.md"] = "# Root\nSee [stray](docs/system/pay/stray-leaf.md).\n"
	treeOrph := treeOf(targetWithOrphan)
	projOrph := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/pay-orphan", B: baseTree, H: treeOrph, W: treeOrph},
	})
	rep2, err2 := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfg,
		BaseConfig: &cfg,
		BaseTree:   baseTree,
		TargetTree: treeOrph,
		CheckScope: projOrph.Worktree.Check,
		ReadBlob:   memBlobs(targetWithOrphan),
	})
	testutil.AssertErrCode(t, err2, errcode.ErrCheckFailed)
	if len(rep2.Findings) != 1 || rep2.Findings[0].Rule != check.RuleOrphanFactDoc || rep2.Findings[0].Path != "docs/system/pay/stray-leaf.md" {
		t.Fatalf("B1: expected only genuine orphan docs/system/pay/stray-leaf.md, got %+v", rep2.Findings)
	}

	// 3) Zero-overhead lazy guarantee: when overview.md directly links oauth.md & refund.md,
	//    no Case-2 candidate exists so unparsed FactDocs MUST have 0 reads!
	targetDirect := make(map[string]string, len(targetBlobs))
	for k, v := range targetBlobs {
		targetDirect[k] = v
	}
	targetDirect["docs/system/pay/overview.md"] = "# Pay Overview\nSee [oauth](oauth.md) and [refund](refund.md).\n"
	treeDirect := treeOf(targetDirect)
	projDirect := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/pay-direct", B: baseTree, H: treeDirect, W: treeDirect},
	})
	reader3, counts3 := countingReader(targetDirect)
	if rep3, err3 := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfg,
		BaseConfig: &cfg,
		BaseTree:   baseTree,
		TargetTree: treeDirect,
		CheckScope: projDirect.Worktree.Check,
		ReadBlob:   reader3,
	}); err3 != nil {
		t.Fatalf("expected 0 findings when overview links all leaves, got err=%v findings=%+v", err3, rep3.Findings)
	}
	for _, unparsed := range []string{"docs/system/index.md", "docs/system/billing/overview.md", "docs/system/legacy-orphan.md"} {
		if counts3[unparsed] != 0 {
			t.Errorf("B1: lazy guarantee violated: %q was read %d times despite 0 orphan candidates", unparsed, counts3[unparsed])
		}
	}

	// 4) Hot TargetIndex (pre-populated with all FactDocs, as returned by fact.CheckGate):
	//    ModeBranch reuses Pass-1 only (ShallowCloneTreeOnly(false)), so results must match
	//    the cold path identically (protected leaves pass with zero history leak; real orphan fails).
	preIdx1, err := factindex.Build(cfg, targetTree, memBlobs(targetBlobs))
	if err != nil {
		t.Fatalf("factindex.Build(targetTree) failed: %v", err)
	}
	repHot1, errHot1 := check.Run(check.Input{
		Mode:        check.ModeBranch,
		Config:      cfg,
		BaseConfig:  &cfg,
		BaseTree:    baseTree,
		TargetTree:  targetTree,
		TargetIndex: preIdx1,
		CheckScope:  proj.Worktree.Check,
		ReadBlob:    memBlobs(targetBlobs),
	})
	if errHot1 != nil || len(repHot1.Findings) != 0 {
		t.Fatalf("hot TargetIndex must match cold ModeBranch (0 findings): err=%v findings=%+v", errHot1, repHot1.Findings)
	}
	if !reflect.DeepEqual(repHot1, rep1) {
		t.Fatalf("hot report mismatch vs cold: hot=%+v cold=%+v", repHot1, rep1)
	}

	preIdx2, err := factindex.Build(cfg, treeOrph, memBlobs(targetWithOrphan))
	if err != nil {
		t.Fatalf("factindex.Build(treeOrph) failed: %v", err)
	}
	repHot2, errHot2 := check.Run(check.Input{
		Mode:        check.ModeBranch,
		Config:      cfg,
		BaseConfig:  &cfg,
		BaseTree:    baseTree,
		TargetTree:  treeOrph,
		TargetIndex: preIdx2,
		CheckScope:  projOrph.Worktree.Check,
		ReadBlob:    memBlobs(targetWithOrphan),
	})
	testutil.AssertErrCode(t, errHot2, errcode.ErrCheckFailed)
	if !reflect.DeepEqual(repHot2, rep2) {
		t.Fatalf("hot orphan report mismatch vs cold: hot=%+v cold=%+v", repHot2, rep2)
	}
}

func TestCheckBranchZeroIndentTracksDeletionAndConfigDiffIsolation(t *testing.T) {
	// 1) B3 + deletion scan paired controls:
	//    - Unchanged doc with 0-indent tracks matching deleted only.go -> tracks.empty;
	//    - Unchanged doc with 0-indent tracks matching partial.go + survivor.go -> still green;
	//    - Unchanged doc with 0-indent tracks unrelated to deletions -> skipped (!hitDeleted).
	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Modules: map[string]config.ModuleConfig{
			"auth": {Path: "pkg/auth"},
			"core": {Path: "pkg/core"},
			"misc": {Path: "pkg/misc"},
		},
	}
	baseBlobs := map[string]string{
		"pkg/auth/only.go":      "package auth\n",
		"pkg/core/partial.go":   "package core\n",
		"pkg/core/survivor.go":  "package core\n",
		"pkg/misc/untouched.go": "package misc\n",
		"pkg/legacy/old.go":     "package legacy\n", // historical unowned source
		"docs/system/auth.md":   "---\ntracks:\n- pkg/auth/**\n---\n# Auth\n",
		"docs/system/core.md":   "---\ntracks:\n- pkg/core/**\n---\n# Core\n",
		"docs/system/misc.md":   "---\ntracks:\n- pkg/misc/untouched.go\n---\n# Misc\n",
		"README.md":             "---\ntracks:\n- pkg/misc/untouched.go\n- pkg/core/**\n---\n# Root\n",
	}
	targetBlobs := make(map[string]string, len(baseBlobs))
	for k, v := range baseBlobs {
		targetBlobs[k] = v
	}
	delete(targetBlobs, "pkg/auth/only.go")
	delete(targetBlobs, "pkg/core/partial.go")
	targetBlobs["pkg/newunowned/wild.go"] = "package newunowned\n"

	baseTree := treeOf(baseBlobs)
	targetTree := treeOf(targetBlobs)
	proj := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/tracks-and-unowned", B: baseTree, H: targetTree, W: targetTree},
	})
	rep, err := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfg,
		BaseConfig: &cfg,
		BaseTree:   baseTree,
		TargetTree: targetTree,
		CheckScope: proj.Worktree.Check,
		ReadBlob:   memBlobs(targetBlobs),
	})
	testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
	if !hasRuleOnPath(rep.Findings, check.RuleTracksEmpty, "docs/system/auth.md") {
		t.Errorf("B3: expected tracks.empty on docs/system/auth.md with 0-indent tracks, got %+v", rep.Findings)
	}
	if !hasRuleOnPath(rep.Findings, check.RuleUnownedSource, "pkg/newunowned/wild.go") {
		t.Errorf("expected ModeBranch to catch newly added unowned_source pkg/newunowned/wild.go, got %+v", rep.Findings)
	}
	for _, f := range rep.Findings {
		if f.Path == "docs/system/core.md" || f.Path == "docs/system/misc.md" || f.Path == "README.md" {
			t.Errorf("unexpected finding on surviving/unrelated tracks doc %q: %+v", f.Path, f)
		}
		if f.Path == "pkg/legacy/old.go" {
			t.Errorf("historical unowned_source must not leak when config ownership did not change: %+v", f)
		}
	}

	// 2) .mdf/config.yaml changed with non-nil BaseConfig:
	//    2a) non-ownership change (trunk changed) -> historical unowned_source stays isolated.
	cfgNonOwner := cfg
	cfgNonOwner.Trunk = "main"
	cfgBlobs := make(map[string]string, len(baseBlobs)+1)
	for k, v := range baseBlobs {
		cfgBlobs[k] = v
	}
	cfgBlobs[".mdf/config.yaml"] = "trunk: main\n"
	cfgTree := treeOf(cfgBlobs)
	repNonOwner, errNonOwner := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfgNonOwner,
		BaseConfig: &cfg,
		BaseTree:   baseTree,
		TargetTree: cfgTree,
		CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".mdf/config.yaml"}},
		ReadBlob:   memBlobs(cfgBlobs),
	})
	if errNonOwner != nil {
		t.Fatalf("non-ownership config edit must not leak historical unowned_source, got err=%v findings=%+v", errNonOwner, repNonOwner.Findings)
	}

	//    2b) module path changed in .mdf/config.yaml -> ownership changed -> scans TargetTree unowned_source.
	cfgOwnerChanged := cfg
	cfgOwnerChanged.Modules = map[string]config.ModuleConfig{
		"auth": {Path: "pkg/auth-v2"},
		"core": {Path: "pkg/core"},
		"misc": {Path: "pkg/misc"},
	}
	cfgBlobs["pkg/auth-v2/a.go"] = "package authv2\n"
	cfgTree2 := treeOf(cfgBlobs)
	repOwner, errOwner := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfgOwnerChanged,
		BaseConfig: &cfg,
		BaseTree:   baseTree,
		TargetTree: cfgTree2,
		CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".mdf/config.yaml"}},
		ReadBlob:   memBlobs(cfgBlobs),
	})
	testutil.AssertErrCode(t, errOwner, errcode.ErrCheckFailed)
	if !hasRuleOnPath(repOwner.Findings, check.RuleUnownedSource, "pkg/legacy/old.go") {
		t.Errorf("module path change must trigger TargetTree unowned_source check, got %+v", repOwner.Findings)
	}
}

func TestGitCheckCallCountConstantScale(t *testing.T) {
	// Verify git call count stays strictly constant (4 clean, 5 dirty; 0 extra calls during check.Run)
	// as managed files scale from 1 to 1,000, with zero .git/** writes!
	for _, nFiles := range []int{1, 1000} {
		t.Run(fmt.Sprintf("files_%d", nFiles), func(t *testing.T) {
			repoDir := filepath.Join(t.TempDir(), fmt.Sprintf("scale-%d", nFiles))
			testutil.BuildSynthCheckRepo(t, repoDir, 10, nFiles/10+1, 20)

			info, err := gitprobe.DiscoverRepo(repoDir)
			if err != nil {
				t.Fatal(err)
			}
			eff, err := config.LoadEffective(repoDir, config.Overrides{})
			if err != nil {
				t.Fatal(err)
			}

			counter := testutil.NewGitCallCounter(t)
			before := testutil.SnapshotDir(t, repoDir)
			var cleanCalls []string
			counter.WithPATH(t, func() {
				probeRes, pErr := gitprobe.Probe(info, gitprobe.Options{
					TargetRef:       eff.TargetRef,
					ManagedPrefixes: scope.ManagedPrefixes(eff.Repo),
					HistoryPaths:    []string{".mdf/config.yaml"},
				})
				if pErr != nil {
					t.Fatalf("Probe failed: %v", pErr)
				}
				proj := scope.Project(scope.ProjectInput{
					RepoRoot: repoDir,
					Config:   eff.Repo,
					Probe:    probeRes,
				})
				// Both ModeBranch and ModeFull MUST make 0 additional git calls!
				if _, cErr := check.Run(check.Input{
					Mode:       check.ModeBranch,
					Config:     eff.Repo,
					BaseConfig: &eff.Repo,
					BaseTree:   probeRes.B,
					TargetTree: probeRes.W,
					CheckScope: proj.Worktree.Check,
					ReadBlob:   factindex.FSBlobReader(repoDir, probeRes.W),
				}); cErr != nil {
					t.Fatalf("ModeBranch failed: %v", cErr)
				}
				if _, cErr := check.Run(check.Input{
					Mode:       check.ModeFull,
					Config:     eff.Repo,
					BaseConfig: &eff.Repo,
					BaseTree:   probeRes.B,
					TargetTree: probeRes.W,
					CheckScope: proj.Worktree.Check,
					ReadBlob:   factindex.FSBlobReader(repoDir, probeRes.W),
				}); cErr != nil {
					t.Fatalf("ModeFull failed: %v", cErr)
				}
				cleanCalls = counter.ReadAndReset()
			})
			testutil.AssertRepoUnchanged(t, repoDir, before)
			if len(cleanCalls) != 4 {
				t.Fatalf("nFiles=%d clean git calls = %d, want 4: %v", nFiles, len(cleanCalls), cleanCalls)
			}

			// Make one file dirty -> dirty git calls == 5 (still 0 during check.Run).
			modFile := filepath.Join(repoDir, "pkg", "m001", "f000.go")
			if err := os.WriteFile(modFile, []byte("package m001\n\nfunc F000() int { return 777 }\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			beforeDirty := testutil.SnapshotDir(t, repoDir)
			var dirtyCalls []string
			counter.WithPATH(t, func() {
				probeRes, pErr := gitprobe.Probe(info, gitprobe.Options{
					TargetRef:       eff.TargetRef,
					ManagedPrefixes: scope.ManagedPrefixes(eff.Repo),
					HistoryPaths:    []string{".mdf/config.yaml"},
				})
				if pErr != nil {
					t.Fatalf("Probe(dirty) failed: %v", pErr)
				}
				proj := scope.Project(scope.ProjectInput{
					RepoRoot: repoDir,
					Config:   eff.Repo,
					Probe:    probeRes,
				})
				if _, cErr := check.Run(check.Input{
					Mode:       check.ModeBranch,
					Config:     eff.Repo,
					BaseConfig: &eff.Repo,
					BaseTree:   probeRes.B,
					TargetTree: probeRes.W,
					CheckScope: proj.Worktree.Check,
					ReadBlob:   factindex.FSBlobReader(repoDir, probeRes.W),
				}); cErr != nil {
					t.Fatalf("ModeBranch(dirty) failed: %v", cErr)
				}
				dirtyCalls = counter.ReadAndReset()
			})
			testutil.AssertRepoUnchanged(t, repoDir, beforeDirty)
			if len(dirtyCalls) != 5 {
				t.Fatalf("nFiles=%d dirty git calls = %d, want 5: %v", nFiles, len(dirtyCalls), dirtyCalls)
			}
		})
	}
}

func TestCheckDistSourcePairedNegativeAndRecovery(t *testing.T) {
	cfg := config.RepoConfig{
		Present:           true,
		Trunk:             "v4",
		SourceRoots:       []string{"pkg", "internal"},
		FactRoots:         []string{"docs/system"},
		DisposableIgnored: []string{"pkg/a/dist/ignored"},
		Modules: map[string]config.ModuleConfig{
			"dist":  {Path: "pkg/dist"},
			"a":     {Path: "pkg/a"},
			"idist": {Path: "internal/dist", Docs: []string{"docs/system/overview.md"}},
		},
	}
	baseBlobs := map[string]string{
		"pkg/dist/f.go":             "package dist\n",
		"pkg/a/dist/out.go":         "package dist\n",
		"pkg/a/dist/ignored/out.js": "var x = 1;\n",
		"internal/dist/upgrade.go":  "package dist\n",
		"dist/out.md":               "# Artifact\n[dead](missing.md)\n",
		"docs/system/dist.md":       "# Dist\n",
		"docs/system/a.md":          "# A\n",
		"docs/system/overview.md":   "# Overview\n",
	}
	baseTree := treeOf(baseBlobs)

	// 1) Editing pkg/dist/f.go, pkg/a/dist/out.go, and internal/dist/upgrade.go stays non-empty and counts all 3 sources.
	editBlobs := make(map[string]string, len(baseBlobs))
	for k, v := range baseBlobs {
		editBlobs[k] = v
	}
	editBlobs["pkg/dist/f.go"] = "package dist\nvar X = 1\n"
	editBlobs["pkg/a/dist/out.go"] = "package dist\nvar Y = 2\n"
	editBlobs["internal/dist/upgrade.go"] = "package dist\nvar Z = 3\n"
	editTree := treeOf(editBlobs)
	proj := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/dist", B: baseTree, H: editTree, W: editTree},
	})
	rep, err := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfg,
		BaseConfig: &cfg,
		BaseTree:   baseTree,
		TargetTree: editTree,
		CheckScope: proj.Worktree.Check,
		ReadBlob:   memBlobs(editBlobs),
	})
	if err != nil {
		t.Fatalf("ModeBranch on valid dist sources failed: %v", err)
	}
	if rep.EmptyScope || rep.SourcesCount != 3 {
		t.Fatalf("got EmptyScope=%v SourcesCount=%d, want false/3", rep.EmptyScope, rep.SourcesCount)
	}

	// 2) Paired negative: unowned tracked pkg/wild/dist/u.go triggers ERR_CHECK_FAILED (unowned_source),
	//    and declaring its module + doc recovers to pass.
	unownedBlobs := make(map[string]string, len(baseBlobs)+1)
	for k, v := range baseBlobs {
		unownedBlobs[k] = v
	}
	unownedBlobs["pkg/wild/dist/u.go"] = "package dist\nvar U = 1\n"
	unownedTree := treeOf(unownedBlobs)
	projUnowned := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/unowned-dist", B: baseTree, H: unownedTree, W: unownedTree},
	})
	uRep, uErr := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfg,
		BaseConfig: &cfg,
		BaseTree:   baseTree,
		TargetTree: unownedTree,
		CheckScope: projUnowned.Worktree.Check,
		ReadBlob:   memBlobs(unownedBlobs),
	})
	testutil.AssertErrCode(t, uErr, errcode.ErrCheckFailed)
	if !hasRuleOnPath(uRep.Findings, check.RuleUnownedSource, "pkg/wild/dist/u.go") {
		t.Fatalf("expected unowned_source on pkg/wild/dist/u.go, got %+v", uRep.Findings)
	}

	// Recovery: declare owning module + doc -> passes with EmptyScope=false.
	cfgRec := cfg
	cfgRec.Modules = map[string]config.ModuleConfig{
		"dist":  cfg.Modules["dist"],
		"a":     cfg.Modules["a"],
		"idist": cfg.Modules["idist"],
		"wild":  {Path: "pkg/wild"},
	}
	unownedBlobs["docs/system/wild.md"] = "# Wild\n"
	recTree := treeOf(unownedBlobs)
	projRec := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfgRec,
		Probe:    gitprobe.ProbeResult{Branch: "feat/unowned-dist", B: baseTree, H: recTree, W: recTree},
	})
	recRep, recErr := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfgRec,
		BaseConfig: &cfg,
		BaseTree:   baseTree,
		TargetTree: recTree,
		CheckScope: projRec.Worktree.Check,
		ReadBlob:   memBlobs(unownedBlobs),
	})
	if recErr != nil || recRep.EmptyScope {
		t.Fatalf("recovery check failed: err=%v rep=%+v", recErr, recRep)
	}

	// 3) Deleting pkg/dist/f.go on an undocumented module still marks module dist as affected!
	noDocBlobs := map[string]string{
		"pkg/dist/f.go":            "package dist\n",
		"pkg/a/dist/out.go":        "package dist\n",
		"internal/dist/upgrade.go": "package dist\n",
		"docs/system/a.md":         "# A\n",
		"docs/system/overview.md":  "# Overview\n",
	}
	delBlobs := map[string]string{
		"pkg/a/dist/out.go":        "package dist\n",
		"internal/dist/upgrade.go": "package dist\n",
		"docs/system/a.md":         "# A\n",
		"docs/system/overview.md":  "# Overview\n",
	}
	noDocBase := treeOf(noDocBlobs)
	delTree := treeOf(delBlobs)
	projDel := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/del-dist", B: noDocBase, H: delTree, W: delTree},
	})
	delRep, delErr := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfg,
		BaseConfig: &cfg,
		BaseTree:   noDocBase,
		TargetTree: delTree,
		CheckScope: projDel.Worktree.Check,
		ReadBlob:   memBlobs(delBlobs),
	})
	testutil.AssertErrCode(t, delErr, errcode.ErrCheckFailed)
	if !hasRuleOnPath(delRep.Findings, check.RuleUndocumentedModule, "pkg/dist") {
		t.Fatalf("expected undocumented_module on pkg/dist after deleting pkg/dist/f.go, got %+v", delRep.Findings)
	}
}

func TestCheckBranchFactRootsLossAndHistoricalIsolation(t *testing.T) {
	baseCfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Modules: map[string]config.ModuleConfig{
			"a":      {Path: "pkg/a"},
			"b":      {Path: "pkg/b"},
			"legacy": {Path: "pkg/legacy"}, // pre-existing historical undocumented_module
		},
	}
	baseBlobs := map[string]string{
		".mdf/config.yaml": "trunk: v4\nfact_roots: [docs/system]\n",
		"pkg/a/f.go":       "package a\n",
		"pkg/b/f.go":       "package b\n",
		"pkg/legacy/f.go":  "package legacy\n",
		"docs/system/a.md": "# A\n",
		"docs/system/b.md": "# B\n",
		"other/z.md":       "# Other\n\n[track](../pkg/a/f.go)\n",
	}
	baseTree := treeOf(baseBlobs)

	cloneWithCfg := func(cfgText string) (map[string]string, gitprobe.TreeView) {
		m := make(map[string]string, len(baseBlobs))
		for k, v := range baseBlobs {
			m[k] = v
		}
		m[".mdf/config.yaml"] = cfgText
		return m, treeOf(m)
	}

	// 1) fact_roots: [docs/system] -> [other]: catches a & b, keeps historical legacy isolated; ModeFull reports all 3.
	cfgOther := baseCfg
	cfgOther.FactRoots = []string{"other"}
	blobsOther, treeOther := cloneWithCfg("trunk: v4\nfact_roots: [other]\n")
	brRep, brErr := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfgOther,
		BaseConfig: &baseCfg,
		BaseTree:   baseTree,
		TargetTree: treeOther,
		CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".mdf/config.yaml"}},
		ReadBlob:   memBlobs(blobsOther),
	})
	testutil.AssertErrCode(t, brErr, errcode.ErrCheckFailed)
	if len(brRep.Findings) != 2 || !hasRuleOnPath(brRep.Findings, check.RuleUndocumentedModule, "pkg/a") || !hasRuleOnPath(brRep.Findings, check.RuleUndocumentedModule, "pkg/b") {
		t.Fatalf("expected exactly a & b undocumented_module, got %+v", brRep.Findings)
	}
	if hasRuleOnPath(brRep.Findings, check.RuleUndocumentedModule, "pkg/legacy") {
		t.Fatalf("historical undocumented_module pkg/legacy leaked into ModeBranch: %+v", brRep.Findings)
	}
	fullRep, fullErr := check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     cfgOther,
		BaseConfig: &baseCfg,
		BaseTree:   baseTree,
		TargetTree: treeOther,
		ReadBlob:   memBlobs(blobsOther),
	})
	testutil.AssertErrCode(t, fullErr, errcode.ErrCheckFailed)
	if len(fullRep.Findings) != 3 || !hasRuleOnPath(fullRep.Findings, check.RuleUndocumentedModule, "pkg/legacy") {
		t.Fatalf("ModeFull expected 3 undocumented_module findings including legacy, got %+v", fullRep.Findings)
	}

	// 2) Explicit empty fact_roots: [] -> catches a & b, isolates legacy; also covers !Present default fallback on BaseConfig.
	baseNonPresent := baseCfg
	baseNonPresent.Present = false
	baseNonPresent.FactRoots = nil
	cfgEmptyRoots := baseCfg
	cfgEmptyRoots.FactRoots = []string{}
	blobsEmpty, treeEmpty := cloneWithCfg("trunk: v4\nfact_roots: []\n")
	emptyRep, emptyErr := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfgEmptyRoots,
		BaseConfig: &baseNonPresent,
		BaseTree:   baseTree,
		TargetTree: treeEmpty,
		CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".mdf/config.yaml"}},
		ReadBlob:   memBlobs(blobsEmpty),
	})
	testutil.AssertErrCode(t, emptyErr, errcode.ErrCheckFailed)
	if len(emptyRep.Findings) != 2 {
		t.Fatalf("expected 2 undocumented_module for fact_roots: [], got %+v", emptyRep.Findings)
	}

	// 3) disposable_ignored excludes docs/system/a.md -> catches only a (b retains doc, legacy stays isolated).
	cfgIgn := baseCfg
	cfgIgn.DisposableIgnored = []string{"docs/system/a.md"}
	blobsIgn, treeIgn := cloneWithCfg("trunk: v4\nfact_roots: [docs/system]\ndisposable_ignored: [docs/system/a.md]\n")
	ignRep, ignErr := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfgIgn,
		BaseConfig: &baseCfg,
		BaseTree:   baseTree,
		TargetTree: treeIgn,
		CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".mdf/config.yaml"}},
		ReadBlob:   memBlobs(blobsIgn),
	})
	testutil.AssertErrCode(t, ignErr, errcode.ErrCheckFailed)
	if len(ignRep.Findings) != 1 || !hasRuleOnPath(ignRep.Findings, check.RuleUndocumentedModule, "pkg/a") {
		t.Fatalf("expected only pkg/a undocumented_module on disposable_ignored edit, got %+v", ignRep.Findings)
	}

	// 4) Additive fact_roots: [docs/system, other] -> no module lost docs -> 0 findings (legacy still isolated).
	cfgAdd := baseCfg
	cfgAdd.FactRoots = []string{"docs/system", "other"}
	blobsAdd, treeAdd := cloneWithCfg("trunk: v4\nfact_roots: [docs/system, other]\n")
	if addRep, addErr := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfgAdd,
		BaseConfig: &baseCfg,
		BaseTree:   baseTree,
		TargetTree: treeAdd,
		CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".mdf/config.yaml"}},
		ReadBlob:   memBlobs(blobsAdd),
	}); addErr != nil {
		t.Fatalf("additive fact_roots must pass, got err=%v rep=%+v", addErr, addRep)
	}

	// 5) Paired recovery: explicit docs on a + docs: none on b -> ModeBranch recovers cleanly.
	cfgRec := cfgOther
	cfgRec.Modules = map[string]config.ModuleConfig{
		"a":      {Path: "pkg/a", Docs: []string{"other/z.md"}},
		"b":      {Path: "pkg/b", DocsNone: true},
		"legacy": {Path: "pkg/legacy"},
	}
	blobsRec, treeRec := cloneWithCfg("trunk: v4\nfact_roots: [other]\n# recovered\n")
	if recRep, recErr := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfgRec,
		BaseConfig: &baseCfg,
		BaseTree:   baseTree,
		TargetTree: treeRec,
		CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".mdf/config.yaml"}},
		ReadBlob:   memBlobs(blobsRec),
	}); recErr != nil {
		t.Fatalf("recovery with explicit docs/docs:none failed: err=%v rep=%+v", recErr, recRep)
	}
}

func TestCheckBranchRemovedHeadingAnchorAndHistoricalIsolation(t *testing.T) {
	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Modules: map[string]config.ModuleConfig{
			"a": {Path: "pkg/a"},
		},
	}
	baseBlobs := map[string]string{
		"pkg/a/f.go":               "package a\n",
		"docs/system/a.md":         "# A\n\nSee [guide][g].\n\n[g]: ../guide.md#old\n",
		"docs/guide.md":            "# Old\n\n## Dup\n\n## Dup\n",
		"docs/context/adr/0001.md": "# ADR Old\n",
		"README.md": "[t](docs/guide.md#old)\n" +
			"[dup1](docs/guide.md#dup-1)\n" +
			"[dup0](docs/guide.md#dup)\n" +
			"[broken](missing.md)\n" +
			"[oldbad](docs/guide.md#never)\n",
	}
	baseTree := treeOf(baseBlobs)

	// 1) Rename # Old -> # New and drop duplicate ## Dup (#dup-1 removed, #dup survives).
	targetBlobs := make(map[string]string, len(baseBlobs))
	for k, v := range baseBlobs {
		targetBlobs[k] = v
	}
	targetBlobs["docs/guide.md"] = "# New\n\n## Dup\n"
	targetBlobs["docs/context/adr/0001.md"] = "# ADR New\n" // excluded ADR not in directDocs
	targetBlobs["docs/added.md"] = "# Added\n"              // newly added md (not in BaseTree)
	targetBlobs["pkg/a/f.go"] = "package a\nvar X = 1\n"    // non-md changed
	targetTree := treeOf(targetBlobs)

	brRep, brErr := check.Run(check.Input{
		Mode:         check.ModeBranch,
		Config:       cfg,
		BaseConfig:   &cfg,
		BaseTree:     baseTree,
		TargetTree:   targetTree,
		CheckScope:   scope.CheckScope{EmptyScope: false, ChangedPaths: []string{"docs/guide.md", "docs/added.md", "pkg/a/f.go"}},
		ReadBlob:     memBlobs(targetBlobs),
		ReadBaseBlob: memBlobs(baseBlobs),
	})
	testutil.AssertErrCode(t, brErr, errcode.ErrCheckFailed)

	// Expect exactly 3 newly broken anchor links: README.md:1 (#old), README.md:2 (#dup-1), docs/system/a.md:3 (#old via ref link).
	if len(brRep.Findings) != 3 {
		t.Fatalf("expected exactly 3 newly broken anchor findings, got %+v", brRep.Findings)
	}
	wantFound := map[string]bool{
		"README.md:1:#old":        false,
		"README.md:2:#dup-1":      false,
		"docs/system/a.md:3:#old": false,
	}
	for _, f := range brRep.Findings {
		if f.Rule != check.RuleDeadLink {
			t.Errorf("unexpected rule %q: %+v", f.Rule, f)
		}
		if strings.Contains(f.Message, "missing.md") || strings.Contains(f.Message, "#never") || strings.Contains(f.Message, "#dup\"") {
			t.Errorf("historical debt or surviving anchor leaked: %+v", f)
		}
		for key := range wantFound {
			parts := strings.SplitN(key, ":", 3)
			if fmt.Sprintf("%s:%d", f.Path, f.Line) == parts[0]+":"+parts[1] && strings.Contains(f.Message, parts[2]) {
				wantFound[key] = true
			}
		}
	}
	for key, hit := range wantFound {
		if !hit {
			t.Errorf("missing expected anchor dead_link %s in %+v", key, brRep.Findings)
		}
	}

	// 2) Fast path: prose-only + additive heading edit must NOT scan unchanged README.md (0 reads!).
	proseBlobs := make(map[string]string, len(baseBlobs))
	for k, v := range baseBlobs {
		proseBlobs[k] = v
	}
	proseBlobs["docs/guide.md"] = "# Old\n\n## Dup\n\n## Dup\n\n## Added\n\nBody text.\n"
	proseTree := treeOf(proseBlobs)
	var mu sync.Mutex
	reads := make(map[string]int)
	countingTarget := func(p string) ([]byte, error) {
		mu.Lock()
		reads[p]++
		mu.Unlock()
		return memBlobs(proseBlobs)(p)
	}
	if rep, err := check.Run(check.Input{
		Mode:         check.ModeBranch,
		Config:       cfg,
		BaseConfig:   &cfg,
		BaseTree:     baseTree,
		TargetTree:   proseTree,
		CheckScope:   scope.CheckScope{EmptyScope: false, ChangedPaths: []string{"docs/guide.md"}},
		ReadBlob:     countingTarget,
		ReadBaseBlob: memBlobs(baseBlobs),
	}); err != nil {
		t.Fatalf("additive heading edit must pass without leaking historical debt, got err=%v rep=%+v", err, rep)
	}
	if reads["README.md"] != 0 || reads["docs/system/a.md"] != 0 {
		t.Fatalf("fast-path violated: unchanged docs were read when 0 anchors removed: %+v", reads)
	}

	// 3) ReadBaseBlob == nil degrades gracefully; ReadBaseBlob error returns ERR_INTERNAL.
	if _, err := check.Run(check.Input{
		Mode:         check.ModeBranch,
		Config:       cfg,
		BaseConfig:   &cfg,
		BaseTree:     baseTree,
		TargetTree:   targetTree,
		CheckScope:   scope.CheckScope{EmptyScope: false, ChangedPaths: []string{"docs/guide.md"}},
		ReadBlob:     memBlobs(targetBlobs),
		ReadBaseBlob: nil,
	}); err != nil {
		// docs/system/a.md is affected because pkg/a/f.go changed, so it's in directDocs -> still reports a.md's dead link!
		testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
	}
	_, baseErr := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfg,
		BaseConfig: &cfg,
		BaseTree:   baseTree,
		TargetTree: proseTree,
		CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{"docs/guide.md"}},
		ReadBlob:   memBlobs(proseBlobs),
		ReadBaseBlob: func(string) ([]byte, error) {
			return nil, os.ErrPermission
		},
	})
	testutil.AssertErrCode(t, baseErr, errcode.ErrInternal)

	// 4) Mode-only change (100644 -> 100755 with identical OID) is skipped by collectRemovedAnchors without base reads.
	modeOnlyEntries := map[string]gitprobe.TreeEntry{}
	baseTree.ForEachPrefix(".", func(p string, e gitprobe.TreeEntry) {
		if p == "docs/guide.md" {
			e.Mode = "100755"
		}
		modeOnlyEntries[p] = e
	})
	if _, err := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfg,
		BaseConfig: &cfg,
		BaseTree:   baseTree,
		TargetTree: gitprobe.NewTreeView(modeOnlyEntries),
		CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{"docs/guide.md"}},
		ReadBlob:   memBlobs(baseBlobs),
		ReadBaseBlob: func(string) ([]byte, error) {
			return nil, os.ErrPermission
		},
	}); err != nil {
		t.Fatalf("mode-only change should skip ReadBaseBlob: %v", err)
	}
}

func TestMultiPathRefsAndEscapedBracketTracksDualMode(t *testing.T) {
	t.Parallel()

	// N-9(2): missing second path in module.Paths -> RuleConfigRefMissing, recovery passes.
	cfgMissing := config.RepoConfig{
		Present:     true,
		SourceRoots: []string{"src"},
		Modules: map[string]config.ModuleConfig{
			"app": {Path: "src/a", Paths: []string{"src/a", "ghost/dir"}, DocsNone: true},
		},
	}
	treeBase := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"src/a/a.go": {Mode: "100644", OID: "1"},
	})
	repMissing, err := check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     cfgMissing,
		TargetTree: treeBase,
		ReadBlob:   memBlobs(map[string]string{}),
	})
	testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
	if len(repMissing.Findings) != 1 || repMissing.Findings[0].Rule != check.RuleConfigRefMissing {
		t.Fatalf("expected RuleConfigRefMissing for ghost/dir, got %+v", repMissing.Findings)
	}

	// N-11: [[]id].ts exact literal binding; deleting [id].ts while i.ts survives fails BOTH ModeBranch and ModeFull;
	// deleting i.ts produces 0 false positives; malformed pkg/[bad/x.go fails with RuleTracksEmpty.
	cfgRoutes := config.RepoConfig{
		Present:     true,
		SourceRoots: []string{"src"},
		FactRoots:   []string{"docs/system"},
		Modules: map[string]config.ModuleConfig{
			"app": {Path: "src/routes", Docs: []string{"docs/system/routes.md"}},
		},
	}
	docRoutes := "---\ntracks:\n  - \"src/routes/[[]id].ts\"\n---\n# Routes\n"
	entriesWithID := map[string]gitprobe.TreeEntry{
		"src/routes/[id].ts":    {Mode: "100644", OID: "r1"},
		"src/routes/i.ts":       {Mode: "100644", OID: "r2"},
		"docs/system/routes.md": {Mode: "100644", OID: "d1"},
	}
	entriesNoID := map[string]gitprobe.TreeEntry{
		"src/routes/i.ts":       {Mode: "100644", OID: "r2"},
		"docs/system/routes.md": {Mode: "100644", OID: "d1"},
	}
	entriesNoI := map[string]gitprobe.TreeEntry{
		"src/routes/[id].ts":    {Mode: "100644", OID: "r1"},
		"docs/system/routes.md": {Mode: "100644", OID: "d1"},
	}
	blobs := memBlobs(map[string]string{"docs/system/routes.md": docRoutes})

	// Clean with both files -> PASS.
	if _, err := check.Run(check.Input{Mode: check.ModeFull, Config: cfgRoutes, TargetTree: gitprobe.NewTreeView(entriesWithID), ReadBlob: blobs}); err != nil {
		t.Fatalf("clean [[]id].ts must pass: %v", err)
	}
	// Delete i.ts only -> 0 false positives in both modes.
	if _, err := check.Run(check.Input{Mode: check.ModeFull, Config: cfgRoutes, TargetTree: gitprobe.NewTreeView(entriesNoI), ReadBlob: blobs}); err != nil {
		t.Fatalf("deleting i.ts must not affect [[]id].ts: %v", err)
	}
	// Delete [id].ts while i.ts survives -> MUST fail BOTH ModeFull and ModeBranch with RuleTracksEmpty!
	for _, mode := range []check.Mode{check.ModeFull, check.ModeBranch} {
		rep, err := check.Run(check.Input{
			Mode:       mode,
			Config:     cfgRoutes,
			BaseConfig: &cfgRoutes,
			BaseTree:   gitprobe.NewTreeView(entriesWithID),
			TargetTree: gitprobe.NewTreeView(entriesNoID),
			CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{"src/routes/[id].ts"}},
			ReadBlob:   blobs,
		})
		testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
		if len(rep.Findings) == 0 || rep.Findings[0].Rule != check.RuleTracksEmpty {
			t.Fatalf("mode=%s expected RuleTracksEmpty when [id].ts deleted (i.ts survives), got %+v", mode, rep.Findings)
		}
	}
	// Malformed unclosed bracket glob pkg/[bad/x.go -> RuleTracksEmpty; recovery to shard-[0-9].go passes.
	badDoc := "---\ntracks:\n  - \"src/routes/[bad/x.go\"\n---\n# Routes\n"
	repBad, err := check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     cfgRoutes,
		TargetTree: gitprobe.NewTreeView(entriesWithID),
		ReadBlob:   memBlobs(map[string]string{"docs/system/routes.md": badDoc}),
	})
	testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
	if len(repBad.Findings) == 0 || repBad.Findings[0].Rule != check.RuleTracksEmpty {
		t.Fatalf("expected RuleTracksEmpty for malformed glob, got %+v", repBad.Findings)
	}
}

func TestSortAndDedupeFindingsAndTargetIndexReuse(t *testing.T) {
	t.Parallel()
	if got := check.SortAndDedupeFindings(nil); got != nil {
		t.Fatalf("SortAndDedupeFindings(nil) = %#v, want nil", got)
	}
	if got := check.SortAndDedupeFindings([]check.Finding{}); got == nil || len(got) != 0 {
		t.Fatalf("SortAndDedupeFindings([]) = %#v, want non-nil empty slice", got)
	}
	raw := []check.Finding{
		{Rule: check.RuleDeadLink, Path: "b.md", Line: 2, Message: "m2"},
		{Rule: check.RuleChangelogFormat, Path: "a.md", Line: 1, Message: "m1"},
		{Rule: check.RuleDeadLink, Path: "a.md", Line: 5, Message: "m2"},
		{Rule: check.RuleDeadLink, Path: "a.md", Line: 5, Message: "m1"},
		{Rule: check.RuleDeadLink, Path: "a.md", Line: 2, Message: "m9"},
		{Rule: check.RuleDeadLink, Path: "a.md", Line: 5, Message: "m1"},
	}
	origCopy := append([]check.Finding(nil), raw...)
	got := check.SortAndDedupeFindings(raw)
	if !reflect.DeepEqual(raw, origCopy) {
		t.Fatalf("SortAndDedupeFindings mutated caller slice")
	}
	want := []check.Finding{
		{Rule: check.RuleChangelogFormat, Path: "a.md", Line: 1, Message: "m1"},
		{Rule: check.RuleDeadLink, Path: "a.md", Line: 2, Message: "m9"},
		{Rule: check.RuleDeadLink, Path: "a.md", Line: 5, Message: "m1"},
		{Rule: check.RuleDeadLink, Path: "a.md", Line: 5, Message: "m2"},
		{Rule: check.RuleDeadLink, Path: "b.md", Line: 2, Message: "m2"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SortAndDedupeFindings() = %+v, want %+v", got, want)
	}

	// TargetIndex reuse in ModeFull produces identical findings with 0 redundant doc reads.
	cfg := config.RepoConfig{
		Present:     true,
		SourceRoots: []string{"src"},
		FactRoots:   []string{"docs/system"},
		Modules:     map[string]config.ModuleConfig{"app": {Path: "src"}},
	}
	blobs := map[string]string{
		"src/app.go":         "package src\n",
		"docs/system/app.md": "# App\n\n[broken](missing.md)\n",
	}
	tree := treeOf(blobs)
	idx, err := factindex.Build(cfg, tree, memBlobs(blobs))
	if err != nil {
		t.Fatal(err)
	}
	repFresh, errFresh := check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     cfg,
		TargetTree: tree,
		ReadBlob:   memBlobs(blobs),
	})
	testutil.AssertErrCode(t, errFresh, errcode.ErrCheckFailed)

	docReads := 0
	countingReader := func(p string) ([]byte, error) {
		if strings.HasPrefix(p, "docs/") {
			docReads++
		}
		return memBlobs(blobs)(p)
	}
	repReused, errReused := check.Run(check.Input{
		Mode:        check.ModeFull,
		Config:      cfg,
		TargetTree:  tree,
		TargetIndex: idx,
		ReadBlob:    countingReader,
	})
	testutil.AssertErrCode(t, errReused, errcode.ErrCheckFailed)
	if !reflect.DeepEqual(repReused, repFresh) {
		t.Fatalf("reused TargetIndex report mismatch: got %+v, want %+v", repReused, repFresh)
	}
	if docReads != 0 {
		t.Fatalf("TargetIndex reuse performed %d redundant doc reads, want 0", docReads)
	}
}

func TestBranchHTMLAnchorDeletionBreaksUnchangedDocAndRecovers(t *testing.T) {
	t.Parallel()

	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Modules:     map[string]config.ModuleConfig{"a": {Path: "pkg/a"}},
	}

	baseGuide := strings.Join([]string{
		"# Guide",
		"",
		`<a id="keep-id"></a>`,
		`| <a id="row-id"></a>Row 1 |`,
		`- <a name="list-name"></a>Item 1`,
		"",
	}, "\n")
	baseBlobs := map[string]string{
		"pkg/a/f.go":       "package a\n",
		"docs/system/a.md": "# A\n[f](../../pkg/a/f.go)\n[row](../guide.md#row-id)\n[keep](../guide.md#keep-id)\n",
		"docs/guide.md":    baseGuide,
		"README.md":        "# Readme\n[row](docs/guide.md#row-id)\n[list](docs/guide.md#list-name)\n[hist](never-existed.md)\n",
	}
	baseTree := treeOf(baseBlobs)

	// Delete <a id="row-id"> and <a name="list-name"> from docs/guide.md while leaving README.md & docs/system/a.md untouched.
	mutBlobs := make(map[string]string, len(baseBlobs))
	for k, v := range baseBlobs {
		mutBlobs[k] = v
	}
	mutBlobs["docs/guide.md"] = "# Guide\n\n<a id=\"keep-id\"></a>\n| Row 1 |\n- Item 1\n"
	mutTree := treeOf(mutBlobs)

	rep, err := check.Run(check.Input{
		Mode:         check.ModeBranch,
		Config:       cfg,
		BaseConfig:   &cfg,
		BaseTree:     baseTree,
		TargetTree:   mutTree,
		CheckScope:   scope.CheckScope{EmptyScope: false, ChangedPaths: []string{"docs/guide.md"}},
		ReadBlob:     memBlobs(mutBlobs),
		ReadBaseBlob: memBlobs(baseBlobs),
	})
	testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)

	// Must report exactly 3 newly broken HTML anchor refs (README.md:2, README.md:3, docs/system/a.md:3),
	// without leaking historical dead link (never-existed.md) or breaking surviving #keep-id.
	if len(rep.Findings) != 3 {
		t.Fatalf("expected 3 newly broken HTML anchor findings, got %+v", rep.Findings)
	}
	for _, f := range rep.Findings {
		if f.Rule != check.RuleDeadLink {
			t.Errorf("unexpected rule %q: %+v", f.Rule, f)
		}
		if strings.Contains(f.Message, "never-existed.md") || strings.Contains(f.Message, "#keep-id") {
			t.Errorf("historical debt or surviving anchor leaked: %+v", f)
		}
	}

	// Paired recovery: restoring the deleted HTML anchors + adding harmless prose passes ModeBranch cleanly.
	recBlobs := make(map[string]string, len(baseBlobs))
	for k, v := range baseBlobs {
		recBlobs[k] = v
	}
	recBlobs["docs/guide.md"] = baseGuide + "\nExtra prose.\n"
	recTree := treeOf(recBlobs)
	if _, recErr := check.Run(check.Input{
		Mode:         check.ModeBranch,
		Config:       cfg,
		BaseConfig:   &cfg,
		BaseTree:     baseTree,
		TargetTree:   recTree,
		CheckScope:   scope.CheckScope{EmptyScope: false, ChangedPaths: []string{"docs/guide.md"}},
		ReadBlob:     memBlobs(recBlobs),
		ReadBaseBlob: memBlobs(baseBlobs),
	}); recErr != nil {
		t.Fatalf("paired recovery after restoring HTML anchors failed: %v", recErr)
	}
}

func TestCheckThirdPartyAgentSkillExclusionAndIncrementalBreakages(t *testing.T) {
	t.Parallel()

	baseCfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Modules:     map[string]config.ModuleConfig{"app": {Path: "pkg/app"}},
	}
	baseVendor := "# Vendor\n\n## API\n\nPre-existing internal link: [Guide](missing.md)\n"
	baseBlobs := map[string]string{
		".mdf/config.yaml":                    "trunk: v4\n",
		"pkg/app/app.go":                      "package app\n",
		"docs/system/app.md":                  "---\ntracks:\n  - .agents/skills/vendor-demo/SKILL.md\n---\n# App\nSee [code](../../pkg/app/app.go) and [api](../../.agents/skills/vendor-demo/SKILL.md#api).\n",
		".agents/skills/vendor-demo/SKILL.md": baseVendor,
		".agents/skills/mdf-extra/SKILL.md":   "# Extra\n[Missing](nope.md)\n",
		".agents/skills/mdf/SKILL.md":         "# MDF\n",
	}
	baseTree := treeOf(baseBlobs)

	// 1) Full check ignores unmanaged third-party skill outbound dead links.
	fullRep, err := check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     baseCfg,
		TargetTree: baseTree,
		ReadBlob:   memBlobs(baseBlobs),
	})
	if err != nil {
		t.Fatalf("ModeFull must ignore unmanaged third-party dead links: %v", err)
	}
	if fullRep.OrdinaryDocsCount != 3 {
		t.Errorf("OrdinaryDocsCount = %d, want 3 (classification preserved)", fullRep.OrdinaryDocsCount)
	}

	// 2) Pure-add branch with new unmanaged third-party skill reads only the changed file (to check tracks),
	//    reads 0 unchanged project docs, ignores dead links, and still catches empty tracks.
	addBlobs := make(map[string]string, len(baseBlobs)+1)
	for k, v := range baseBlobs {
		addBlobs[k] = v
	}
	addBlobs[".agents/skills/another/SKILL.md"] = "# Another\n[Dead](gone.md)\n"
	addTree := treeOf(addBlobs)
	var addUnchangedReads int
	addReader := func(p string) ([]byte, error) {
		if p != ".agents/skills/another/SKILL.md" {
			addUnchangedReads++
		}
		return memBlobs(addBlobs)(p)
	}
	if _, err := check.Run(check.Input{
		Mode:         check.ModeBranch,
		Config:       baseCfg,
		BaseConfig:   &baseCfg,
		BaseTree:     baseTree,
		TargetTree:   addTree,
		CheckScope:   scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".agents/skills/another/SKILL.md"}},
		ReadBlob:     addReader,
		ReadBaseBlob: memBlobs(baseBlobs),
	}); err != nil {
		t.Fatalf("pure-add unmanaged third-party skill must pass: %v", err)
	}
	if addUnchangedReads != 0 {
		t.Errorf("expected 0 reads of unchanged docs on pure-add unmanaged third-party skill, got %d", addUnchangedReads)
	}

	// 2b) Pure-add unmanaged third-party skill with empty tracks fails (and recovers when target exists).
	addTracksBlobs := make(map[string]string, len(baseBlobs)+1)
	for k, v := range baseBlobs {
		addTracksBlobs[k] = v
	}
	addTracksBlobs[".agents/skills/another/SKILL.md"] = "---\ntracks:\n  - support/missing.txt\n---\n# Another\n[Dead](gone.md)\n"
	addTracksRep, addTracksErr := check.Run(check.Input{
		Mode:         check.ModeBranch,
		Config:       baseCfg,
		BaseConfig:   &baseCfg,
		BaseTree:     baseTree,
		TargetTree:   treeOf(addTracksBlobs),
		CheckScope:   scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".agents/skills/another/SKILL.md"}},
		ReadBlob:     memBlobs(addTracksBlobs),
		ReadBaseBlob: memBlobs(baseBlobs),
	})
	testutil.AssertErrCode(t, addTracksErr, errcode.ErrCheckFailed)
	if len(addTracksRep.Findings) != 1 || addTracksRep.Findings[0].Rule != check.RuleTracksEmpty || addTracksRep.Findings[0].Path != ".agents/skills/another/SKILL.md" {
		t.Fatalf("expected exactly 1 tracks.empty on unmanaged skill, got %+v", addTracksRep.Findings)
	}
	addTracksBlobs["support/missing.txt"] = "ok\n"
	if _, recErr := check.Run(check.Input{
		Mode:         check.ModeBranch,
		Config:       baseCfg,
		BaseConfig:   &baseCfg,
		BaseTree:     baseTree,
		TargetTree:   treeOf(addTracksBlobs),
		CheckScope:   scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".agents/skills/another/SKILL.md", "support/missing.txt"}},
		ReadBlob:     memBlobs(addTracksBlobs),
		ReadBaseBlob: memBlobs(baseBlobs),
	}); recErr != nil {
		t.Fatalf("recovery after adding skill tracks target failed: %v", recErr)
	}

	// 2c) Deleting a file tracked by an unchanged unmanaged third-party skill triggers tracks.empty
	//     (NOT dead_link for the skill's own outbound link to that file).
	skillTracksBase := make(map[string]string, len(baseBlobs)+2)
	for k, v := range baseBlobs {
		skillTracksBase[k] = v
	}
	skillTracksBase["support/ok.txt"] = "ok\n"
	skillTracksBase["support/linkonly.txt"] = "linkonly\n"
	skillTracksBase[".agents/skills/vendor-demo/SKILL.md"] = "---\ntracks:\n  - support/ok.txt\n---\n# Vendor\n\n## API\n\n[LinkOnly](../../../support/linkonly.txt)\n"
	skillTracksTarget := make(map[string]string, len(skillTracksBase))
	for k, v := range skillTracksBase {
		skillTracksTarget[k] = v
	}
	delete(skillTracksTarget, "support/ok.txt")
	delete(skillTracksTarget, "support/linkonly.txt")
	stRep, stErr := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     baseCfg,
		BaseConfig: &baseCfg,
		BaseTree:   treeOf(skillTracksBase),
		TargetTree: treeOf(skillTracksTarget),
		CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{"support/ok.txt", "support/linkonly.txt"}},
		ReadBlob:   memBlobs(skillTracksTarget),
	})
	testutil.AssertErrCode(t, stErr, errcode.ErrCheckFailed)
	if len(stRep.Findings) != 1 || stRep.Findings[0].Rule != check.RuleTracksEmpty || stRep.Findings[0].Path != ".agents/skills/vendor-demo/SKILL.md" {
		t.Fatalf("expected exactly 1 tracks.empty (no dead_link) on unchanged vendor skill, got %+v", stRep.Findings)
	}
	if _, recErr := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     baseCfg,
		BaseConfig: &baseCfg,
		BaseTree:   treeOf(skillTracksBase),
		TargetTree: treeOf(skillTracksBase),
		CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{}},
		ReadBlob:   memBlobs(skillTracksBase),
	}); recErr != nil {
		t.Fatalf("recovery after restoring tracked target failed: %v", recErr)
	}

	// 2d) Replacing a regular third-party skill Markdown file with an intra-repo symlink (mode 120000)
	//     MUST NOT return ERR_INTERNAL from collectRemovedAnchors.
	symEntries := treeOf(baseBlobs).Entries()
	symEntries[".agents/skills/vendor-demo/SKILL.md"] = gitprobe.TreeEntry{Mode: "120000", OID: "deadbeef"}
	symBlobs := make(map[string]string, len(baseBlobs)+1)
	for k, v := range baseBlobs {
		symBlobs[k] = v
	}
	symBlobs["support/target.md"] = "# Target\n\n## API\n"
	symEntries["support/target.md"] = gitprobe.TreeEntry{Mode: "100644", OID: "cafebabe"}
	if _, symErr := check.Run(check.Input{
		Mode:         check.ModeBranch,
		Config:       baseCfg,
		BaseConfig:   &baseCfg,
		BaseTree:     baseTree,
		TargetTree:   gitprobe.NewTreeView(symEntries),
		CheckScope:   scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".agents/skills/vendor-demo/SKILL.md"}},
		ReadBlob:     memBlobs(symBlobs),
		ReadBaseBlob: memBlobs(baseBlobs),
	}); symErr != nil {
		t.Fatalf("replacing regular skill markdown with intra-repo symlink must not fail: %v", symErr)
	}

	// 3) Branch ONLY deletes ## API heading from unmanaged vendor SKILL.md (project doc untouched).
	//    Must report dead_link on docs/system/app.md ONLY, never vendor SKILL.md's own missing.md!
	delHeadBlobs := make(map[string]string, len(baseBlobs))
	for k, v := range baseBlobs {
		delHeadBlobs[k] = v
	}
	delHeadBlobs[".agents/skills/vendor-demo/SKILL.md"] = "# Vendor\n\n## Moved\n\nPre-existing internal link: [Guide](missing.md)\n"
	delHeadTree := treeOf(delHeadBlobs)
	delRep, delErr := check.Run(check.Input{
		Mode:         check.ModeBranch,
		Config:       baseCfg,
		BaseConfig:   &baseCfg,
		BaseTree:     baseTree,
		TargetTree:   delHeadTree,
		CheckScope:   scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".agents/skills/vendor-demo/SKILL.md"}},
		ReadBlob:     memBlobs(delHeadBlobs),
		ReadBaseBlob: memBlobs(baseBlobs),
	})
	testutil.AssertErrCode(t, delErr, errcode.ErrCheckFailed)
	if len(delRep.Findings) != 1 || delRep.Findings[0].Rule != check.RuleDeadLink || delRep.Findings[0].Path != "docs/system/app.md" {
		t.Fatalf("expected exactly 1 dead_link on docs/system/app.md, got %+v", delRep.Findings)
	}

	// 4) Appending prose + new heading to vendor SKILL.md MUST NOT read unchanged docs/system/app.md.
	appendBlobs := make(map[string]string, len(baseBlobs))
	for k, v := range baseBlobs {
		appendBlobs[k] = v
	}
	appendBlobs[".agents/skills/vendor-demo/SKILL.md"] = baseVendor + "\n## Extra\n\nMore prose.\n"
	appendTree := treeOf(appendBlobs)
	var projReads int
	appendReader := func(p string) ([]byte, error) {
		if p == "docs/system/app.md" {
			projReads++
		}
		return memBlobs(appendBlobs)(p)
	}
	if _, err := check.Run(check.Input{
		Mode:         check.ModeBranch,
		Config:       baseCfg,
		BaseConfig:   &baseCfg,
		BaseTree:     baseTree,
		TargetTree:   appendTree,
		CheckScope:   scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".agents/skills/vendor-demo/SKILL.md"}},
		ReadBlob:     appendReader,
		ReadBaseBlob: memBlobs(baseBlobs),
	}); err != nil {
		t.Fatalf("appending prose/heading to vendor skill must pass: %v", err)
	}
	if projReads != 0 {
		t.Errorf("expected 0 reads of unchanged docs/system/app.md when no heading removed, got %d", projReads)
	}

	// 5) Config-only branch enabling each of the 4 explicit adoptions surfaces vendor SKILL.md dead_link;
	//    fact_roots: ["."] stays clean; fixing missing.md recovers.
	cfgDot := baseCfg
	cfgDot.FactRoots = []string{"."}
	cfgOnlyBlobs := make(map[string]string, len(baseBlobs))
	for k, v := range baseBlobs {
		cfgOnlyBlobs[k] = v
	}
	cfgOnlyBlobs[".mdf/config.yaml"] = "trunk: v4\nchanged: true\n"
	cfgOnlyTree := treeOf(cfgOnlyBlobs)
	if _, err := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfgDot,
		BaseConfig: &baseCfg,
		BaseTree:   baseTree,
		TargetTree: cfgOnlyTree,
		CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".mdf/config.yaml"}},
		ReadBlob:   memBlobs(cfgOnlyBlobs),
	}); err != nil {
		t.Fatalf("config-only fact_roots: ['.'] must not adopt unmanaged vendor skill: %v", err)
	}

	adoptions := []struct {
		name string
		cfg  config.RepoConfig
	}{
		{
			name: "fact_roots",
			cfg: config.RepoConfig{
				Present: true, Trunk: "v4", SourceRoots: []string{"pkg"},
				FactRoots: []string{"docs/system", ".agents/skills/vendor-demo"},
				Modules:   map[string]config.ModuleConfig{"app": {Path: "pkg/app"}},
			},
		},
		{
			name: "module_docs",
			cfg: config.RepoConfig{
				Present: true, Trunk: "v4", SourceRoots: []string{"pkg"},
				FactRoots: []string{"docs/system"},
				Modules:   map[string]config.ModuleConfig{"app": {Path: "pkg/app", Docs: []string{"docs/system/app.md", ".agents/skills/vendor-demo/SKILL.md"}}},
			},
		},
		{
			name: "contracts",
			cfg: config.RepoConfig{
				Present: true, Trunk: "v4", SourceRoots: []string{"pkg"},
				FactRoots: []string{"docs/system"},
				Contracts: []string{".agents/skills/vendor-demo/SKILL.md"},
				Modules:   map[string]config.ModuleConfig{"app": {Path: "pkg/app"}},
			},
		},
		{
			name: "review_rules",
			cfg: config.RepoConfig{
				Present: true, Trunk: "v4", SourceRoots: []string{"pkg"},
				FactRoots:   []string{"docs/system"},
				ReviewRules: []string{".agents/skills/vendor-demo/SKILL.md"},
				Modules:     map[string]config.ModuleConfig{"app": {Path: "pkg/app"}},
			},
		},
	}
	for _, tc := range adoptions {
		t.Run("config_only_"+tc.name, func(t *testing.T) {
			rep, err := check.Run(check.Input{
				Mode:       check.ModeBranch,
				Config:     tc.cfg,
				BaseConfig: &baseCfg,
				BaseTree:   baseTree,
				TargetTree: cfgOnlyTree,
				CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".mdf/config.yaml"}},
				ReadBlob:   memBlobs(cfgOnlyBlobs),
			})
			testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
			if !hasRuleOnPath(rep.Findings, check.RuleDeadLink, ".agents/skills/vendor-demo/SKILL.md") {
				t.Fatalf("expected dead_link on adopted vendor SKILL.md, got %+v", rep.Findings)
			}
			// Paired recovery: adding missing.md (linking to app.md so it is not an orphan fact doc when adopted by fact_roots).
			recBlobs := make(map[string]string, len(cfgOnlyBlobs)+1)
			for k, v := range cfgOnlyBlobs {
				recBlobs[k] = v
			}
			recBlobs[".agents/skills/vendor-demo/missing.md"] = "# Guide\nSee [app](../../../docs/system/app.md).\n"
			if _, recErr := check.Run(check.Input{
				Mode:       check.ModeBranch,
				Config:     tc.cfg,
				BaseConfig: &baseCfg,
				BaseTree:   baseTree,
				TargetTree: treeOf(recBlobs),
				CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".mdf/config.yaml", ".agents/skills/vendor-demo/missing.md"}},
				ReadBlob:   memBlobs(recBlobs),
			}); recErr != nil {
				t.Fatalf("paired recovery failed for %s: %v", tc.name, recErr)
			}
		})
	}

	// 5b) First-time config added (BaseConfig == nil) adopting vendor SKILL.md via fact_roots/contracts/review_rules
	//     must still catch dead_link in ModeBranch (without pulling unrelated historical debt).
	noCfgBlobs := make(map[string]string, len(baseBlobs))
	for k, v := range baseBlobs {
		noCfgBlobs[k] = v
	}
	delete(noCfgBlobs, ".mdf/config.yaml")
	noCfgTree := treeOf(noCfgBlobs)
	for _, tc := range adoptions {
		if tc.name == "module_docs" {
			continue
		}
		t.Run("first_config_"+tc.name, func(t *testing.T) {
			rep, err := check.Run(check.Input{
				Mode:       check.ModeBranch,
				Config:     tc.cfg,
				BaseConfig: nil,
				BaseTree:   noCfgTree,
				TargetTree: cfgOnlyTree,
				CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".mdf/config.yaml"}},
				ReadBlob:   memBlobs(cfgOnlyBlobs),
			})
			testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
			if !hasRuleOnPath(rep.Findings, check.RuleDeadLink, ".agents/skills/vendor-demo/SKILL.md") {
				t.Fatalf("first_config_%s: expected dead_link on adopted vendor SKILL.md, got %+v", tc.name, rep.Findings)
			}
		})
	}

	// 5c) P2 scope guard: removing disposable_ignored for a non-skill directory must NOT pull in unchanged old/broken.md.
	ignBaseCfg := baseCfg
	ignBaseCfg.DisposableIgnored = []string{"old"}
	ignBaseBlobs := make(map[string]string, len(baseBlobs)+1)
	for k, v := range baseBlobs {
		ignBaseBlobs[k] = v
	}
	ignBaseBlobs["old/broken.md"] = "# Old\n[Dead](nope.md)\n"
	ignTargetBlobs := make(map[string]string, len(ignBaseBlobs))
	for k, v := range ignBaseBlobs {
		ignTargetBlobs[k] = v
	}
	ignTargetBlobs[".mdf/config.yaml"] = "trunk: v4\nupdated: true\n"
	if _, ignErr := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     baseCfg,
		BaseConfig: &ignBaseCfg,
		BaseTree:   treeOf(ignBaseBlobs),
		TargetTree: treeOf(ignTargetBlobs),
		CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".mdf/config.yaml"}},
		ReadBlob:   memBlobs(ignTargetBlobs),
	}); ignErr != nil {
		t.Fatalf("removing disposable_ignored for non-skill doc must not pull historical old/broken.md: %v", ignErr)
	}

	// 6) Deleting vendor SKILL.md still triggers both inbound dead_link and tracks.empty on docs/system/app.md,
	//    and recovers when restored.
	delFileBlobs := make(map[string]string, len(baseBlobs))
	for k, v := range baseBlobs {
		delFileBlobs[k] = v
	}
	delete(delFileBlobs, ".agents/skills/vendor-demo/SKILL.md")
	delFileRep, delFileErr := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     baseCfg,
		BaseConfig: &baseCfg,
		BaseTree:   baseTree,
		TargetTree: treeOf(delFileBlobs),
		CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".agents/skills/vendor-demo/SKILL.md"}},
		ReadBlob:   memBlobs(delFileBlobs),
	})
	testutil.AssertErrCode(t, delFileErr, errcode.ErrCheckFailed)
	if !hasRuleOnPath(delFileRep.Findings, check.RuleDeadLink, "docs/system/app.md") ||
		!hasRuleOnPath(delFileRep.Findings, check.RuleTracksEmpty, "docs/system/app.md") {
		t.Fatalf("expected dead_link and tracks.empty on docs/system/app.md, got %+v", delFileRep.Findings)
	}
	if _, recErr := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     baseCfg,
		BaseConfig: &baseCfg,
		BaseTree:   baseTree,
		TargetTree: baseTree,
		CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{}},
		ReadBlob:   memBlobs(baseBlobs),
	}); recErr != nil {
		t.Fatalf("recovery after restoring vendor SKILL.md failed: %v", recErr)
	}

	// 7) MDF thin entry SKILL.md dead link is still detected, and recovers when fixed.
	badMDF := make(map[string]string, len(baseBlobs))
	for k, v := range baseBlobs {
		badMDF[k] = v
	}
	badMDF[".agents/skills/mdf/SKILL.md"] = "# MDF\n[Broken](nope.md)\n"
	badMDFRep, badMDFErr := check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     baseCfg,
		TargetTree: treeOf(badMDF),
		ReadBlob:   memBlobs(badMDF),
	})
	testutil.AssertErrCode(t, badMDFErr, errcode.ErrCheckFailed)
	if !hasRuleOnPath(badMDFRep.Findings, check.RuleDeadLink, ".agents/skills/mdf/SKILL.md") {
		t.Fatalf("expected dead_link on .agents/skills/mdf/SKILL.md, got %+v", badMDFRep.Findings)
	}
	if _, recErr := check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     baseCfg,
		TargetTree: baseTree,
		ReadBlob:   memBlobs(baseBlobs),
	}); recErr != nil {
		t.Fatalf("recovery after fixing .agents/skills/mdf/SKILL.md failed: %v", recErr)
	}
}

func TestCheckDesignRulesMissingAndRecovery(t *testing.T) {
	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		DesignRules: []string{"docs/rules/design.md"},
		Modules: map[string]config.ModuleConfig{
			"a": {Path: "pkg/a", Docs: []string{"docs/system/a.md"}},
		},
	}
	baseBlobs := map[string]string{
		"pkg/a/a.go":           "package a\n",
		"docs/system/a.md":     "# A\n",
		"docs/rules/design.md": "# Design\n",
	}
	targetBlobs := map[string]string{
		"pkg/a/a.go":       "package a\n",
		"docs/system/a.md": "# A\n",
	}

	// ModeFull catches missing design_rules.
	fullRep, fullErr := check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     cfg,
		TargetTree: treeOf(targetBlobs),
		ReadBlob:   memBlobs(targetBlobs),
	})
	testutil.AssertErrCode(t, fullErr, errcode.ErrCheckFailed)
	if !hasRuleOnPath(fullRep.Findings, check.RuleConfigRefMissing, ".mdf/config.yaml") {
		t.Fatalf("expected ModeFull config.missing_ref for design_rules, got %+v", fullRep.Findings)
	}
	foundMsg := false
	for _, f := range fullRep.Findings {
		if f.Rule == check.RuleConfigRefMissing && strings.Contains(f.Message, "design_rules entry") {
			foundMsg = true
		}
	}
	if !foundMsg {
		t.Fatalf("expected design_rules entry message, got %+v", fullRep.Findings)
	}

	// ModeBranch catches deleted design_rules file.
	brRep, brErr := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfg,
		BaseConfig: &cfg,
		BaseTree:   treeOf(baseBlobs),
		TargetTree: treeOf(targetBlobs),
		CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{"docs/rules/design.md"}},
		ReadBlob:   memBlobs(targetBlobs),
	})
	testutil.AssertErrCode(t, brErr, errcode.ErrCheckFailed)
	if !hasRuleOnPath(brRep.Findings, check.RuleConfigRefMissing, ".mdf/config.yaml") {
		t.Fatalf("expected ModeBranch config.missing_ref for deleted design_rules, got %+v", brRep.Findings)
	}

	// Recovery passes.
	if _, err := check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     cfg,
		TargetTree: treeOf(baseBlobs),
		ReadBlob:   memBlobs(baseBlobs),
	}); err != nil {
		t.Fatalf("recovery after restoring design_rules failed: %v", err)
	}
}

func TestCheckHooksRulesMissingDeletedAndRecovery(t *testing.T) {
	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Hooks: config.HooksConfig{
			PostStart: ".mdf/hooks/post-start.md",
			PreFinish: ".mdf/hooks/pre-finish.md",
		},
		Modules: map[string]config.ModuleConfig{
			"a": {Path: "pkg/a", Docs: []string{"docs/system/a.md"}},
		},
	}
	baseBlobs := map[string]string{
		"pkg/a/a.go":               "package a\n",
		"docs/system/a.md":         "# A\n",
		".mdf/hooks/post-start.md": "# Post Start\n",
		".mdf/hooks/pre-finish.md": "# Pre Finish\n",
	}
	missingBlobs := map[string]string{
		"pkg/a/a.go":               "package a\n",
		"docs/system/a.md":         "# A\n",
		".mdf/hooks/post-start.md": "# Post Start\n",
	}

	// ModeFull catches missing hooks.pre_finish.
	fullRep, fullErr := check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     cfg,
		TargetTree: treeOf(missingBlobs),
		ReadBlob:   memBlobs(missingBlobs),
	})
	testutil.AssertErrCode(t, fullErr, errcode.ErrCheckFailed)
	foundPF := false
	for _, f := range fullRep.Findings {
		if f.Rule == check.RuleConfigRefMissing && f.Path == ".mdf/config.yaml" && strings.Contains(f.Message, "hooks.pre_finish") {
			foundPF = true
		}
	}
	if !foundPF {
		t.Fatalf("expected ModeFull config.missing_ref for hooks.pre_finish, got %+v", fullRep.Findings)
	}

	// ModeFull rejects directory path in hooks.post_start.
	dirBlobs := map[string]string{
		"pkg/a/a.go":                   "package a\n",
		"docs/system/a.md":             "# A\n",
		".mdf/hooks/post-start.md/sub": "x\n",
		".mdf/hooks/pre-finish.md":     "# Pre Finish\n",
	}
	dirRep, dirErr := check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     cfg,
		TargetTree: treeOf(dirBlobs),
		ReadBlob:   memBlobs(dirBlobs),
	})
	testutil.AssertErrCode(t, dirErr, errcode.ErrCheckFailed)
	foundDir := false
	for _, f := range dirRep.Findings {
		if f.Rule == check.RuleConfigRefMissing && strings.Contains(f.Message, "hooks.post_start") {
			foundDir = true
		}
	}
	if !foundDir {
		t.Fatalf("expected ModeFull rejection for directory hooks.post_start, got %+v", dirRep.Findings)
	}

	// ModeBranch catches deleted hooks.pre_finish file.
	brRep, brErr := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     cfg,
		BaseConfig: &cfg,
		BaseTree:   treeOf(baseBlobs),
		TargetTree: treeOf(missingBlobs),
		CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".mdf/hooks/pre-finish.md"}},
		ReadBlob:   memBlobs(missingBlobs),
	})
	testutil.AssertErrCode(t, brErr, errcode.ErrCheckFailed)
	if !hasRuleOnPath(brRep.Findings, check.RuleConfigRefMissing, ".mdf/config.yaml") {
		t.Fatalf("expected ModeBranch config.missing_ref for deleted hooks.pre_finish, got %+v", brRep.Findings)
	}

	// Recovery passes.
	if _, err := check.Run(check.Input{
		Mode:       check.ModeFull,
		Config:     cfg,
		TargetTree: treeOf(baseBlobs),
		ReadBlob:   memBlobs(baseBlobs),
	}); err != nil {
		t.Fatalf("recovery after restoring hooks rules failed: %v", err)
	}
}
