package scope_test

import (
	"reflect"
	"testing"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

func sampleConfig() config.RepoConfig {
	return config.RepoConfig{
		Present:         true,
		Trunk:           "v4",
		MergeMode:       "pr",
		SourceRoots:     []string{"cmd", "internal", "skills"},
		FactRoots:       []string{"docs/system"},
		Contracts:       []string{"docs/contracts/api.yaml"},
		TrustBoundaries: []string{"cli-args", "internal/config/yaml.go"},
		ReviewRules:     []string{"docs/review/rules.md"},
		Modules: map[string]config.ModuleConfig{
			"errcode":     {Path: "internal/errcode", Docs: []string{"docs/system/overview.md"}},
			"config":      {Path: "internal/config", DependsOn: []string{"errcode"}, ExtraInputs: []string{"docs/extra-input.md"}},
			"gitprobe":    {Path: "internal/gitprobe", DependsOn: []string{"errcode"}},
			"scope":       {Path: "internal/scope", DependsOn: []string{"errcode", "config", "gitprobe"}},
			"skillassets": {Path: "skills/mdf", Docs: []string{"docs/system/overview.md"}},
			"cli":         {Path: "cmd/mdf", DependsOn: []string{"errcode", "config", "gitprobe", "scope"}},
		},
	}
}

func TestScopePermanentBranches(t *testing.T) {
	cfg := sampleConfig()
	tests := []struct {
		name     string
		branch   string
		detached bool
		unborn   bool
		repoRoot string
		want     scope.BranchKind
	}{
		{"trunk v4", "v4", false, false, "/repo/mdf", scope.BranchPermanent},
		{"support 4.0", "support/4.0", false, false, "/repo/mdf", scope.BranchPermanent},
		{"support invalid non-digits", "support/4.x", false, false, "/repo/mdf", scope.BranchDelivery},
		{"support invalid 3 parts", "support/4.0.1", false, false, "/repo/mdf", scope.BranchDelivery},
		{"delivery feature branch", "no7mks/mdf-115-step-1", false, false, "/repo/mdf", scope.BranchDelivery},
		{"deploy worktree detached", "", true, false, "/work/mdf-worktrees/deploy", scope.BranchDeploy},
		{"regular detached", "", true, false, "/repo/mdf", scope.BranchDetached},
		{"unborn repo", "v4", false, true, "/repo/mdf", scope.BranchUnborn},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := scope.ClassifyBranch(tc.branch, tc.detached, tc.unborn, tc.repoRoot, cfg); got != tc.want {
				t.Errorf("ClassifyBranch = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestScopeThinEntryVsSelfRepoSkills(t *testing.T) {
	cfg := sampleConfig()
	baseTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		".mdf/config.yaml":            {Mode: "100644", OID: "111"},
		".agents/skills/mdf/SKILL.md": {Mode: "100644", OID: "222"},
		"skills/mdf/SKILL.md":         {Mode: "100644", OID: "333"},
		"docs/system/overview.md":     {Mode: "100644", OID: "444"},
		"CHANGELOG.md":                {Mode: "100644", OID: "555"},
		"AGENTS.md":                   {Mode: "100644", OID: "666"},
		"sub/AGENTS.md":               {Mode: "100644", OID: "777"},
		"changes/frag.md":             {Mode: "100644", OID: "888"},
	})

	// 1) Modifying only isolated docs + downstream .agents/skills/mdf/** + pin-only .mdf/config.yaml -> EmptyScope for code_review & verify!
	baseCfgYAML := []byte("trunk: v4\nmerge_mode: pr\nmdf_version: v4.0.0\nmdf_checksums_sha256: " + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + "\n")
	curPinCfg := config.RepoConfig{
		Present:            true,
		Trunk:              "v4",
		MergeMode:          "pr",
		FactRoots:          append([]string(nil), config.DefaultFactRoots...),
		MDFVersion:         "v4.0.1",
		MDFChecksumsSHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		Modules:            map[string]config.ModuleConfig{},
	}
	wIsolated := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		".mdf/config.yaml":            {Mode: "100644", OID: "111-new"},
		".agents/skills/mdf/SKILL.md": {Mode: "100644", OID: "222-new"},
		"skills/mdf/SKILL.md":         {Mode: "100644", OID: "333"},
		"docs/system/overview.md":     {Mode: "100644", OID: "444-new"},
		"CHANGELOG.md":                {Mode: "100644", OID: "555-new"},
		"AGENTS.md":                   {Mode: "100644", OID: "666-new"},
		"sub/AGENTS.md":               {Mode: "100644", OID: "777-new"},
		"changes/frag.md":             {Mode: "100644", OID: "888-new"},
		"docs/context/adr/0001.md":    {Mode: "100644", OID: "999"},
	})
	projIso := scope.Project(scope.ProjectInput{
		RepoRoot:         "/repo/target",
		Config:           curPinCfg,
		BaseConfigBytes:  baseCfgYAML,
		BaseConfigExists: true,
		Probe: gitprobe.ProbeResult{
			Branch: "feat/upgrade-pin",
			B:      baseTree,
			H:      wIsolated,
			W:      wIsolated,
		},
	})
	if !projIso.PinOnlyConfigChange {
		t.Errorf("expected PinOnlyConfigChange = true")
	}
	if !projIso.Worktree.CodeReview.EmptyScope || !projIso.Worktree.Verify.EmptyScope {
		t.Errorf("expected empty CodeReview & Verify scopes for isolated/pin-only edits, got cr=%+v verify=%+v", projIso.Worktree.CodeReview, projIso.Worktree.Verify)
	}
	if projIso.Worktree.Fact.EmptyScope || !reflect.DeepEqual(projIso.Worktree.Fact.ChangedFactDocs, []string{"docs/system/overview.md"}) {
		t.Errorf("expected docs/system/overview.md in FactScope (excluding ADR), got %+v", projIso.Worktree.Fact)
	}

	// 2) Modifying MDF source repo's own skills/mdf/SKILL.md MUST enter P_our and skillassets verify!
	wSelfSkill := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		".mdf/config.yaml":            {Mode: "100644", OID: "111"},
		".agents/skills/mdf/SKILL.md": {Mode: "100644", OID: "222"},
		"skills/mdf/SKILL.md":         {Mode: "100644", OID: "333-edited"},
		"docs/system/overview.md":     {Mode: "100644", OID: "444"},
		"CHANGELOG.md":                {Mode: "100644", OID: "555"},
		"AGENTS.md":                   {Mode: "100644", OID: "666"},
		"sub/AGENTS.md":               {Mode: "100644", OID: "777"},
		"changes/frag.md":             {Mode: "100644", OID: "888"},
	})
	projSelf := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo/mdf",
		Config:   cfg,
		Probe: gitprobe.ProbeResult{
			Branch: "feat/skill-edit",
			B:      baseTree,
			H:      baseTree,
			W:      wSelfSkill,
		},
	})
	if projSelf.HeadMatchesWorktree {
		t.Errorf("expected HeadMatchesWorktree = false")
	}
	if projSelf.Worktree.CodeReview.EmptyScope || len(projSelf.Worktree.CodeReview.Changed) != 1 || projSelf.Worktree.CodeReview.Changed[0].Path != "skills/mdf/SKILL.md" {
		t.Errorf("expected skills/mdf/SKILL.md in P_our, got %+v", projSelf.Worktree.CodeReview)
	}
	if projSelf.Worktree.Verify.EmptyScope || !reflect.DeepEqual(projSelf.Worktree.Verify.RequiredModules, []string{"skillassets"}) {
		t.Errorf("expected skillassets in VerifyScope, got %+v", projSelf.Worktree.Verify)
	}

	// 3) Corrupted historical .mdf/config.yaml in B must NOT fail; degrades to conservative non-pin-only.
	wFixCfg := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		".mdf/config.yaml":            {Mode: "100644", OID: "111-fixed"},
		".agents/skills/mdf/SKILL.md": {Mode: "100644", OID: "222"},
		"skills/mdf/SKILL.md":         {Mode: "100644", OID: "333"},
		"docs/system/overview.md":     {Mode: "100644", OID: "444"},
		"CHANGELOG.md":                {Mode: "100644", OID: "555"},
		"AGENTS.md":                   {Mode: "100644", OID: "666"},
		"sub/AGENTS.md":               {Mode: "100644", OID: "777"},
		"changes/frag.md":             {Mode: "100644", OID: "888"},
	})
	projCorrupt := scope.Project(scope.ProjectInput{
		RepoRoot:         "/repo/mdf",
		Config:           cfg,
		BaseConfigBytes:  []byte(":::corrupted\t\tyaml"),
		BaseConfigExists: true,
		Probe: gitprobe.ProbeResult{
			Branch: "fix/config",
			B:      baseTree,
			H:      wFixCfg,
			W:      wFixCfg,
		},
	})
	if !projCorrupt.BaseConfigCorrupted || projCorrupt.PinOnlyConfigChange || !projCorrupt.Worktree.Verify.ConservativeAll {
		t.Errorf("expected corrupted historical config to degrade conservatively, got %+v", projCorrupt)
	}
}

func TestScopeVerifyClosuresExtraInputsAndUnownedRoot(t *testing.T) {
	cfg := sampleConfig()
	baseTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"internal/config/config.go": {Mode: "100644", OID: "c1"},
		"docs/contracts/api.yaml":   {Mode: "100644", OID: "ct1"},
		"docs/review/rules.md":      {Mode: "100644", OID: "rr1"},
		"go.mod":                    {Mode: "100644", OID: "gm1"},
	})

	// 1) Editing internal/config/config.go -> reverse closure {config, scope, cli}, forward closure {errcode, config, gitprobe, scope, cli}.
	wConfig := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"internal/config/config.go": {Mode: "100644", OID: "c2"},
		"docs/contracts/api.yaml":   {Mode: "100644", OID: "ct1"},
		"docs/review/rules.md":      {Mode: "100644", OID: "rr1"},
		"go.mod":                    {Mode: "100644", OID: "gm1"},
	})
	proj := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo/mdf",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/cfg", B: baseTree, H: wConfig, W: wConfig},
	})
	wantReq := []string{"cli", "config", "scope"}
	wantCache := []string{"cli", "config", "errcode", "gitprobe", "scope"}
	if !reflect.DeepEqual(proj.Worktree.Verify.RequiredModules, wantReq) {
		t.Errorf("RequiredModules = %v, want %v", proj.Worktree.Verify.RequiredModules, wantReq)
	}
	if !reflect.DeepEqual(proj.Worktree.Verify.CacheInputModules, wantCache) {
		t.Errorf("CacheInputModules = %v, want %v", proj.Worktree.Verify.CacheInputModules, wantCache)
	}
	if len(proj.Worktree.CodeReview.BaseContracts) != 1 || len(proj.Worktree.CodeReview.ReviewRules) != 1 {
		t.Errorf("expected contracts & review_rules attached to CodeReviewScope, got %+v", proj.Worktree.CodeReview)
	}

	// 2) Editing extra_inputs doc triggers ONLY config verify (no reverse closure) without entering code_digest.
	wExtra := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"internal/config/config.go": {Mode: "100644", OID: "c1"},
		"docs/extra-input.md":       {Mode: "100644", OID: "e1"},
		"docs/contracts/api.yaml":   {Mode: "100644", OID: "ct1"},
		"docs/review/rules.md":      {Mode: "100644", OID: "rr1"},
		"go.mod":                    {Mode: "100644", OID: "gm1"},
	})
	projExtra := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo/mdf",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/extra", B: baseTree, H: wExtra, W: wExtra},
	})
	if !projExtra.Worktree.CodeReview.EmptyScope {
		t.Errorf("extra_inputs doc must not pollute code_digest, got %+v", projExtra.Worktree.CodeReview)
	}
	if !reflect.DeepEqual(projExtra.Worktree.Verify.DirectModules, []string{"config"}) ||
		!reflect.DeepEqual(projExtra.Worktree.Verify.RequiredModules, []string{"config"}) ||
		!reflect.DeepEqual(projExtra.Worktree.Verify.CacheInputModules, []string{"config", "errcode"}) {
		t.Errorf("extra_inputs must trigger only config verify without reverse closure, got %+v", projExtra.Worktree.Verify)
	}

	// 3) Unowned root file go.mod triggers ConservativeAll=true (#81) and excludes *_test.go from FactScope.
	wRoot := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"internal/config/config.go":      {Mode: "100644", OID: "c1"},
		"internal/config/config_test.go": {Mode: "100644", OID: "t1"},
		"docs/contracts/api.yaml":        {Mode: "100644", OID: "ct2"},
		"docs/review/rules.md":           {Mode: "100644", OID: "rr2"},
		"go.mod":                         {Mode: "100644", OID: "gm2"},
	})
	projRoot := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo/mdf",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/gomod", B: baseTree, H: wRoot, W: wRoot},
	})
	if !projRoot.Worktree.Verify.ConservativeAll || len(projRoot.Worktree.Verify.RequiredModules) != len(cfg.Modules) {
		t.Errorf("expected ConservativeAll on go.mod/contract change, got %+v", projRoot.Worktree.Verify)
	}
	if len(projRoot.Worktree.Fact.ChangedBehaviorSources) != 0 {
		t.Errorf("expected *_test.go excluded from ChangedBehaviorSources, got %v", projRoot.Worktree.Fact.ChangedBehaviorSources)
	}
	if len(projRoot.Worktree.Fact.ChangedContracts) != 1 || len(projRoot.Worktree.Fact.ChangedReviewRules) != 1 {
		t.Errorf("expected contract & review rule in FactScope, got %+v", projRoot.Worktree.Fact)
	}

	// 4) ManagedPrefixes includes source_roots, fact_roots, contracts, review_rules, module paths, extra_inputs, .mdf/.github/docs/changes.
	prefixes := scope.ManagedPrefixes(cfg)
	if len(prefixes) == 0 {
		t.Fatal("expected non-empty ManagedPrefixes")
	}
}

func TestScopeDesignRulesIsolationAndManagedPrefixes(t *testing.T) {
	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		DesignRules: []string{"docs/rules/design.md", "rules/design.txt"},
		ReviewRules: []string{"docs/rules/cr.md"},
		Modules: map[string]config.ModuleConfig{
			"a": {Path: "pkg/a"},
		},
	}

	// ManagedPrefixes includes design_rules.
	foundDesignDoc, foundDesignTxt := false, false
	for _, p := range scope.ManagedPrefixes(cfg) {
		if p == "docs/rules/design.md" {
			foundDesignDoc = true
		}
		if p == "rules/design.txt" {
			foundDesignTxt = true
		}
	}
	if !foundDesignDoc || !foundDesignTxt {
		t.Fatalf("ManagedPrefixes missing design_rules: %v", scope.ManagedPrefixes(cfg))
	}

	baseTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"docs/rules/design.md": {Mode: "100644", OID: "d1"},
		"docs/rules/cr.md":     {Mode: "100644", OID: "c1"},
		"rules/design.txt":     {Mode: "100644", OID: "t1"},
		"pkg/a/a.go":           {Mode: "100644", OID: "a1"},
	})

	// 1) Modifying only docs/rules/design.md -> verify/cr/fa empty, check triggered.
	wDoc := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"docs/rules/design.md": {Mode: "100644", OID: "d2"},
		"docs/rules/cr.md":     {Mode: "100644", OID: "c1"},
		"rules/design.txt":     {Mode: "100644", OID: "t1"},
		"pkg/a/a.go":           {Mode: "100644", OID: "a1"},
	})
	projDoc := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/d", B: baseTree, H: wDoc, W: wDoc},
	})
	if !projDoc.Worktree.Verify.EmptyScope || !projDoc.Worktree.CodeReview.EmptyScope || !projDoc.Worktree.Fact.EmptyScope {
		t.Fatalf("docs design_rules edit must stay isolated: verify=%+v cr=%+v fact=%+v",
			projDoc.Worktree.Verify, projDoc.Worktree.CodeReview, projDoc.Worktree.Fact)
	}
	if projDoc.Worktree.Check.EmptyScope {
		t.Fatalf("docs design_rules edit must trigger check")
	}

	// 2) Modifying non-.md design_rules triggers check, does not enter ReviewRules/ChangedReviewRules.
	wTxt := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"docs/rules/design.md": {Mode: "100644", OID: "d1"},
		"docs/rules/cr.md":     {Mode: "100644", OID: "c1"},
		"rules/design.txt":     {Mode: "100644", OID: "t2"},
		"pkg/a/a.go":           {Mode: "100644", OID: "a1"},
	})
	projTxt := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/d", B: baseTree, H: wTxt, W: wTxt},
	})
	if projTxt.Worktree.Check.EmptyScope {
		t.Fatalf("non-.md design_rules edit must trigger check")
	}
	if len(projTxt.Worktree.CodeReview.ReviewRules) != 1 || projTxt.Worktree.CodeReview.ReviewRules[0].Path != "docs/rules/cr.md" {
		t.Fatalf("design_rules must never enter CodeReview.ReviewRules: %+v", projTxt.Worktree.CodeReview.ReviewRules)
	}
	if len(projTxt.Worktree.Fact.ChangedReviewRules) != 0 {
		t.Fatalf("design_rules must never enter Fact.ChangedReviewRules: %+v", projTxt.Worktree.Fact.ChangedReviewRules)
	}

	// 3) Reverse control: design rule explicitly declared as extra_inputs still triggers module verify.
	cfgExtra := cfg
	cfgExtra.Modules = map[string]config.ModuleConfig{
		"a": {Path: "pkg/a", ExtraInputs: []string{"docs/rules/design.md"}},
	}
	projExtra := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfgExtra,
		Probe:    gitprobe.ProbeResult{Branch: "feat/d", B: baseTree, H: wDoc, W: wDoc},
	})
	if projExtra.Worktree.Verify.EmptyScope || len(projExtra.Worktree.Verify.RequiredModules) != 1 || projExtra.Worktree.Verify.RequiredModules[0] != "a" {
		t.Fatalf("design rule in extra_inputs must still trigger verify for module a: %+v", projExtra.Worktree.Verify)
	}
}

func TestScopeTwoVersionConfigDiffAndEdgeBranches(t *testing.T) {
	baseYAML := []byte(`trunk: v4
merge_mode: pr
source_roots: [internal]
fact_roots: [docs/system]
contracts: [internal/config/api.yaml]
modules:
  errcode:
    path: internal/errcode
  config:
    path: internal/config
    depends_on: [errcode]
    test_cmd: "go test ./internal/config"
  extra:
    path: internal/extra
`)
	baseCfg, err := config.ParseRepoConfigBytes(baseYAML)
	if err != nil {
		t.Fatal(err)
	}
	baseTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		".mdf/config.yaml":         {Mode: "100644", OID: "cfg1"},
		"internal/config/api.yaml": {Mode: "100644", OID: "api1"},
	})
	candTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		".mdf/config.yaml":         {Mode: "100644", OID: "cfg2"},
		"internal/config/api.yaml": {Mode: "100644", OID: "api2"},
	})

	// 1) Modifying only config module test_cmd + owned contract triggers ONLY config (not extra, not ConservativeAll).
	modCfg := baseCfg
	modCfg.Modules = map[string]config.ModuleConfig{
		"errcode": baseCfg.Modules["errcode"],
		"config":  {Path: "internal/config", DependsOn: []string{"errcode"}, TestCmd: "go test -v ./internal/config"},
		"extra":   baseCfg.Modules["extra"],
	}
	projMod := scope.Project(scope.ProjectInput{
		RepoRoot:         "",
		Config:           modCfg,
		BaseConfigBytes:  baseYAML,
		BaseConfigExists: true,
		Probe:            gitprobe.ProbeResult{Branch: "support/", Detached: true, B: baseTree, H: candTree, W: candTree},
	})
	if projMod.Worktree.Verify.ConservativeAll || !reflect.DeepEqual(projMod.Worktree.Verify.RequiredModules, []string{"config"}) {
		t.Errorf("module-only config diff should only require [config], got %+v", projMod.Worktree.Verify)
	}
	if projMod.BranchKind != scope.BranchDetached {
		t.Errorf("expected detached branch kind for empty repoRoot, got %q", projMod.BranchKind)
	}

	// 2) Removing a module triggers ConservativeAll.
	rmCfg := baseCfg
	rmCfg.Modules = map[string]config.ModuleConfig{
		"errcode": baseCfg.Modules["errcode"],
		"config":  baseCfg.Modules["config"],
	}
	projRm := scope.Project(scope.ProjectInput{
		RepoRoot:         "/repo",
		Config:           rmCfg,
		BaseConfigBytes:  baseYAML,
		BaseConfigExists: true,
		Probe:            gitprobe.ProbeResult{Branch: "feat/rm-mod", B: baseTree, H: candTree, W: candTree},
	})
	if !projRm.Worktree.Verify.ConservativeAll {
		t.Errorf("removing a module must trigger ConservativeAll, got %+v", projRm.Worktree.Verify)
	}

	// 3) Changing top-level source_roots triggers ConservativeAll.
	topCfg := baseCfg
	topCfg.SourceRoots = []string{"internal", "cmd"}
	projTop := scope.Project(scope.ProjectInput{
		RepoRoot:         "/repo",
		Config:           topCfg,
		BaseConfigBytes:  baseYAML,
		BaseConfigExists: true,
		Probe:            gitprobe.ProbeResult{Branch: "feat/top", B: baseTree, H: candTree, W: candTree},
	})
	if !projTop.Worktree.Verify.ConservativeAll {
		t.Errorf("top-level config change must trigger ConservativeAll, got %+v", projTop.Worktree.Verify)
	}

	// 4) Module with path "." and empty SourceRoots covers root prefix and module-based behavioral source check.
	rootModCfg := config.RepoConfig{
		Present: true,
		Trunk:   "v4",
		Modules: map[string]config.ModuleConfig{
			"root": {Path: "."},
		},
	}
	projRootMod := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   rootModCfg,
		Probe: gitprobe.ProbeResult{
			Branch: "support/4.",
			B:      gitprobe.NewTreeView(nil),
			H:      gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{"main.go": {Mode: "100644", OID: "1"}}),
			W:      gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{"main.go": {Mode: "100644", OID: "1"}}),
		},
	})
	if projRootMod.BranchKind != scope.BranchDelivery || len(projRootMod.Worktree.Fact.ChangedBehaviorSources) != 1 {
		t.Errorf("unexpected root module projection: %+v", projRootMod)
	}
}

func TestScopeContractsInDocsAndDirectoryPrefixes(t *testing.T) {
	// B3 regression:
	// 1) Explicit contract under docs/ MUST enter CodeReview.Changed while normal docs stay isolated.
	// 2) Directory-prefix contracts & review_rules cover add, modify, and delete.
	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		MergeMode:   "pr",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Contracts:   []string{"docs/contracts"},
		ReviewRules: []string{"docs/review"},
		Modules: map[string]config.ModuleConfig{
			"api": {Path: "pkg/api"},
		},
	}

	baseTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"pkg/api/a.go":            {Mode: "100644", OID: "a1"},
		"docs/contracts/api.yaml": {Mode: "100644", OID: "ct1"},
		"docs/review/r1.md":       {Mode: "100644", OID: "rr1"},
		"docs/guide/intro.md":     {Mode: "100644", OID: "g1"},
	})

	// 1) Modify explicit contract under docs/ -> enters CodeReview, Verify, Fact.
	wModContract := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"pkg/api/a.go":            {Mode: "100644", OID: "a1"},
		"docs/contracts/api.yaml": {Mode: "100644", OID: "ct2"},
		"docs/review/r1.md":       {Mode: "100644", OID: "rr1"},
		"docs/guide/intro.md":     {Mode: "100644", OID: "g1"},
	})
	projMod := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/contract-mod", B: baseTree, H: wModContract, W: wModContract},
	})
	if projMod.Worktree.CodeReview.EmptyScope || len(projMod.Worktree.CodeReview.Changed) != 1 || projMod.Worktree.CodeReview.Changed[0].Path != "docs/contracts/api.yaml" {
		t.Errorf("modified contract under docs/ must enter CodeReview.Changed, got %+v", projMod.Worktree.CodeReview)
	}
	if len(projMod.Worktree.CodeReview.BaseContracts) != 1 || projMod.Worktree.CodeReview.BaseContracts[0].Path != "docs/contracts/api.yaml" || projMod.Worktree.CodeReview.BaseContracts[0].OID != "ct1" {
		t.Errorf("directory-prefix BaseContracts mismatch: %+v", projMod.Worktree.CodeReview.BaseContracts)
	}
	if len(projMod.Worktree.CodeReview.ReviewRules) != 1 || projMod.Worktree.CodeReview.ReviewRules[0].Path != "docs/review/r1.md" || projMod.Worktree.CodeReview.ReviewRules[0].OID != "rr1" {
		t.Errorf("directory-prefix ReviewRules mismatch: %+v", projMod.Worktree.CodeReview.ReviewRules)
	}

	// 2) Add new contract + add new review rule under directory prefixes.
	wAdd := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"pkg/api/a.go":            {Mode: "100644", OID: "a1"},
		"docs/contracts/api.yaml": {Mode: "100644", OID: "ct1"},
		"docs/contracts/new.yaml": {Mode: "100644", OID: "ct-new"},
		"docs/review/r1.md":       {Mode: "100644", OID: "rr1"},
		"docs/review/r2.md":       {Mode: "100644", OID: "rr2"},
		"docs/guide/intro.md":     {Mode: "100644", OID: "g1"},
	})
	projAdd := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/contract-add", B: baseTree, H: wAdd, W: wAdd},
	})
	if projAdd.Worktree.CodeReview.EmptyScope || len(projAdd.Worktree.CodeReview.Changed) != 1 || projAdd.Worktree.CodeReview.Changed[0].Path != "docs/contracts/new.yaml" {
		t.Errorf("added contract under docs/ must enter CodeReview.Changed, got %+v", projAdd.Worktree.CodeReview)
	}
	if len(projAdd.Worktree.CodeReview.ReviewRules) != 2 || projAdd.Worktree.CodeReview.ReviewRules[1].Path != "docs/review/r2.md" {
		t.Errorf("added review rule under dir prefix must appear in ReviewRules, got %+v", projAdd.Worktree.CodeReview.ReviewRules)
	}
	if !reflect.DeepEqual(projAdd.Worktree.Fact.ChangedContracts, []string{"docs/contracts/new.yaml"}) || !reflect.DeepEqual(projAdd.Worktree.Fact.ChangedReviewRules, []string{"docs/review/r2.md"}) {
		t.Errorf("FactScope add mismatch: %+v", projAdd.Worktree.Fact)
	}

	// 3) Delete contract + delete review rule under directory prefixes.
	wDel := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"pkg/api/a.go":        {Mode: "100644", OID: "a1"},
		"docs/guide/intro.md": {Mode: "100644", OID: "g1"},
	})
	projDel := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/contract-del", B: baseTree, H: wDel, W: wDel},
	})
	if projDel.Worktree.CodeReview.EmptyScope || len(projDel.Worktree.CodeReview.Changed) != 1 || projDel.Worktree.CodeReview.Changed[0].Path != "docs/contracts/api.yaml" || projDel.Worktree.CodeReview.Changed[0].CandOID != "" {
		t.Errorf("deleted contract under docs/ must enter CodeReview.Changed, got %+v", projDel.Worktree.CodeReview)
	}
	if len(projDel.Worktree.CodeReview.BaseContracts) != 1 || projDel.Worktree.CodeReview.BaseContracts[0].OID != "ct1" {
		t.Errorf("deleted contract must still appear in BaseContracts, got %+v", projDel.Worktree.CodeReview.BaseContracts)
	}
	if len(projDel.Worktree.CodeReview.ReviewRules) != 0 {
		t.Errorf("deleted review rule must be absent from ReviewRules, got %+v", projDel.Worktree.CodeReview.ReviewRules)
	}
	if !reflect.DeepEqual(projDel.Worktree.Fact.ChangedContracts, []string{"docs/contracts/api.yaml"}) || !reflect.DeepEqual(projDel.Worktree.Fact.ChangedReviewRules, []string{"docs/review/r1.md"}) {
		t.Errorf("FactScope delete mismatch: %+v", projDel.Worktree.Fact)
	}

	// 4) Ordinary doc under docs/ (not contract) remains hard-isolated.
	wNormalDoc := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"pkg/api/a.go":            {Mode: "100644", OID: "a1"},
		"docs/contracts/api.yaml": {Mode: "100644", OID: "ct1"},
		"docs/review/r1.md":       {Mode: "100644", OID: "rr1"},
		"docs/guide/intro.md":     {Mode: "100644", OID: "g2"},
	})
	projDoc := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/normal-doc", B: baseTree, H: wNormalDoc, W: wNormalDoc},
	})
	if !projDoc.Worktree.CodeReview.EmptyScope || !projDoc.Worktree.Verify.EmptyScope {
		t.Errorf("ordinary docs must stay hard-isolated, got cr=%+v verify=%+v", projDoc.Worktree.CodeReview, projDoc.Worktree.Verify)
	}
}

func TestScopeHeadAndWorktreeIndependentConfigPinAndDeps(t *testing.T) {
	// B2 unit regression: B->H and B->W compute config, pinOnly, and depends_on independently.
	sha1 := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sha2 := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	baseYAML := []byte("trunk: v4\nmerge_mode: pr\nmdf_version: v4.0.0\nmdf_checksums_sha256: " + sha1 + "\nsource_roots:\n  - pkg\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"echo v1\"\n  b:\n    path: pkg/b\n")
	pinOnlyYAML := []byte("trunk: v4\nmerge_mode: pr\nmdf_version: v4.0.1\nmdf_checksums_sha256: " + sha2 + "\nsource_roots:\n  - pkg\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"echo v1\"\n  b:\n    path: pkg/b\n")
	modAYAML := []byte("trunk: v4\nmerge_mode: pr\nmdf_version: v4.0.0\nmdf_checksums_sha256: " + sha1 + "\nsource_roots:\n  - pkg\nmodules:\n  a:\n    path: pkg/a\n    test_cmd: \"echo v2\"\n  b:\n    path: pkg/b\n")
	depYAML := []byte("trunk: v4\nmerge_mode: pr\nmdf_version: v4.0.0\nmdf_checksums_sha256: " + sha1 + "\nsource_roots:\n  - pkg\nmodules:\n  a:\n    path: pkg/a\n    depends_on: [b]\n    test_cmd: \"echo v1\"\n  b:\n    path: pkg/b\n")

	baseCfg, err := config.ParseRepoConfigBytes(baseYAML)
	if err != nil {
		t.Fatal(err)
	}
	pinOnlyCfg, err := config.ParseRepoConfigBytes(pinOnlyYAML)
	if err != nil {
		t.Fatal(err)
	}
	modACfg, err := config.ParseRepoConfigBytes(modAYAML)
	if err != nil {
		t.Fatal(err)
	}

	bTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		".mdf/config.yaml": {Mode: "100644", OID: "cfg-b"},
		"pkg/b/b.go":       {Mode: "100644", OID: "b1"},
	})

	// Case 1: H is pin-only, W changes module a test_cmd -> H isolated, W triggers a.
	hPinTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		".mdf/config.yaml": {Mode: "100644", OID: "cfg-pin"},
		"pkg/b/b.go":       {Mode: "100644", OID: "b1"},
	})
	wModTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		".mdf/config.yaml": {Mode: "100644", OID: "cfg-mod"},
		"pkg/b/b.go":       {Mode: "100644", OID: "b1"},
	})
	p1 := scope.Project(scope.ProjectInput{
		RepoRoot:         "/repo",
		Config:           modACfg,
		BaseConfigBytes:  baseYAML,
		BaseConfigExists: true,
		HeadConfigBytes:  pinOnlyYAML,
		HeadConfigExists: true,
		Probe:            gitprobe.ProbeResult{Branch: "feat/div1", B: bTree, H: hPinTree, W: wModTree},
	})
	if !p1.Head.CodeReview.EmptyScope || !p1.Head.Verify.EmptyScope {
		t.Errorf("Case 1: H is pin-only so Head CR/Verify must be empty, got %+v", p1.Head)
	}
	if p1.Worktree.CodeReview.EmptyScope || !reflect.DeepEqual(p1.Worktree.Verify.DirectModules, []string{"a"}) {
		t.Errorf("Case 1: W changed module a, got %+v", p1.Worktree)
	}

	// Case 2: W is pin-only, H changes module a test_cmd -> W isolated, H triggers a.
	p2 := scope.Project(scope.ProjectInput{
		RepoRoot:         "/repo",
		Config:           pinOnlyCfg,
		BaseConfigBytes:  baseYAML,
		BaseConfigExists: true,
		HeadConfigBytes:  modAYAML,
		HeadConfigExists: true,
		Probe:            gitprobe.ProbeResult{Branch: "feat/div2", B: bTree, H: wModTree, W: hPinTree},
	})
	if !p2.PinOnlyConfigChange || !p2.Worktree.CodeReview.EmptyScope || !p2.Worktree.Verify.EmptyScope {
		t.Errorf("Case 2: W is pin-only so Worktree CR/Verify must be empty, got %+v", p2.Worktree)
	}
	if p2.Head.CodeReview.EmptyScope || !reflect.DeepEqual(p2.Head.Verify.DirectModules, []string{"a"}) {
		t.Errorf("Case 2: H changed module a, got %+v", p2.Head)
	}

	// Case 3: H adds depends_on:[b] to module a & both H and W edit pkg/b/b.go, while W reverts config to B.
	hDepTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		".mdf/config.yaml": {Mode: "100644", OID: "cfg-dep"},
		"pkg/b/b.go":       {Mode: "100644", OID: "b2"},
	})
	wRevertTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		".mdf/config.yaml": {Mode: "100644", OID: "cfg-b"},
		"pkg/b/b.go":       {Mode: "100644", OID: "b2"},
	})
	p3 := scope.Project(scope.ProjectInput{
		RepoRoot:         "/repo",
		Config:           baseCfg,
		BaseConfigBytes:  baseYAML,
		BaseConfigExists: true,
		HeadConfigBytes:  depYAML,
		HeadConfigExists: true,
		Probe:            gitprobe.ProbeResult{Branch: "feat/div3", B: bTree, H: hDepTree, W: wRevertTree},
	})
	if !reflect.DeepEqual(p3.Head.Verify.RequiredModules, []string{"a", "b"}) {
		t.Errorf("Case 3: H has a->b dep so Head.Verify.RequiredModules must be [a b], got %v", p3.Head.Verify.RequiredModules)
	}
	if !reflect.DeepEqual(p3.Worktree.Verify.RequiredModules, []string{"b"}) {
		t.Errorf("Case 3: W reverted config so Worktree.Verify.RequiredModules must be [b], got %v", p3.Worktree.Verify.RequiredModules)
	}

	// Case 4: Corrupted HeadConfigBytes degrades Head.Verify to ConservativeAll without failing.
	p4 := scope.Project(scope.ProjectInput{
		RepoRoot:         "/repo",
		Config:           baseCfg,
		BaseConfigBytes:  baseYAML,
		BaseConfigExists: true,
		HeadConfigBytes:  []byte(":::corrupted\t\tyaml"),
		HeadConfigExists: true,
		Probe:            gitprobe.ProbeResult{Branch: "feat/div4", B: bTree, H: hDepTree, W: wRevertTree},
	})
	if !p4.Head.Verify.ConservativeAll || p4.Head.Verify.EmptyScope {
		t.Errorf("Case 4: corrupted H config must trigger ConservativeAll on Head.Verify, got %+v", p4.Head.Verify)
	}

	// Case 5: HeadConfigExists=false fallback paths (H==B while W changed; !hOK && wOK; H!=B && H!=W without bytes).
	p5 := scope.Project(scope.ProjectInput{
		RepoRoot:         "/repo",
		Config:           modACfg,
		BaseConfigBytes:  baseYAML,
		BaseConfigExists: true,
		Probe:            gitprobe.ProbeResult{Branch: "feat/div5", B: bTree, H: bTree, W: wModTree},
	})
	if !p5.Head.Verify.EmptyScope || !reflect.DeepEqual(p5.Worktree.Verify.DirectModules, []string{"a"}) {
		t.Errorf("Case 5 (H==B, W changed): unexpected projections H=%+v W=%+v", p5.Head.Verify, p5.Worktree.Verify)
	}

	noCfgTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{"pkg/b/b.go": {Mode: "100644", OID: "b1"}})
	p6 := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   baseCfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/div6", B: noCfgTree, H: noCfgTree, W: bTree},
	})
	if !p6.Head.Verify.EmptyScope {
		t.Errorf("Case 6 (!hOK && wOK): expected empty Head.Verify, got %+v", p6.Head.Verify)
	}

	p7 := scope.Project(scope.ProjectInput{
		RepoRoot:         "/repo",
		Config:           modACfg,
		BaseConfigBytes:  baseYAML,
		BaseConfigExists: true,
		Probe:            gitprobe.ProbeResult{Branch: "feat/div7", B: bTree, H: hDepTree, W: wModTree},
	})
	if !p7.Head.Verify.ConservativeAll {
		t.Errorf("Case 7 (H!=B!=W without HeadConfigBytes): expected ConservativeAll on Head, got %+v", p7.Head.Verify)
	}

	// Case 8: Non-isolated unowned root file listed in module extra_inputs triggers ONLY that module (not ConservativeAll).
	extraCfg := config.RepoConfig{
		Present: true,
		Trunk:   "v4",
		Modules: map[string]config.ModuleConfig{
			"a": {Path: "pkg/a", ExtraInputs: []string{"custom.cfg"}},
			"b": {Path: "pkg/b"},
		},
	}
	p8 := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   extraCfg,
		Probe: gitprobe.ProbeResult{
			Branch: "feat/extra-root",
			B:      gitprobe.NewTreeView(nil),
			H:      gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{"custom.cfg": {Mode: "100644", OID: "1"}}),
			W:      gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{"custom.cfg": {Mode: "100644", OID: "1"}}),
		},
	})
	if p8.Worktree.Verify.ConservativeAll || !reflect.DeepEqual(p8.Worktree.Verify.RequiredModules, []string{"a"}) {
		t.Errorf("Case 8: extra_inputs root file must trigger only [a] without ConservativeAll, got %+v", p8.Worktree.Verify)
	}

	// Case 9: Automatic fallback to Probe.HistoryBlobs["B:.mdf/config.yaml"] and ["H:.mdf/config.yaml"]
	// when BaseConfigExists/HeadConfigExists are omitted by caller.
	p9 := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   baseCfg,
		Probe: gitprobe.ProbeResult{
			Branch: "feat/history-fallback",
			B:      bTree,
			H:      wModTree,
			W:      bTree,
			HistoryBlobs: map[string][]byte{
				"B:.mdf/config.yaml": baseYAML,
				"H:.mdf/config.yaml": modAYAML,
			},
		},
	})
	if !p9.Worktree.Verify.EmptyScope || !reflect.DeepEqual(p9.Head.Verify.DirectModules, []string{"a"}) {
		t.Errorf("Case 9: HistoryBlobs fallback mismatch: W=%+v H=%+v", p9.Worktree.Verify, p9.Head.Verify)
	}
}

func TestScopeCheckIncludesDeletionsWithoutExpandingVerifyCRFA(t *testing.T) {
	cfg := config.RepoConfig{
		Present:           true,
		Trunk:             "v4",
		MergeMode:         "pr",
		SourceRoots:       []string{"pkg"},
		FactRoots:         []string{"docs/system"},
		Contracts:         []string{"gen/contract.md"},
		ReviewRules:       []string{"vendor/rules.md"},
		DisposableIgnored: []string{"tmp/ignored"},
		Modules: map[string]config.ModuleConfig{
			"auth": {Path: "pkg/auth", Docs: []string{"docs/custom/auth.md"}},
		},
	}

	baseTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"pkg/auth/auth.go":         {Mode: "100644", OID: "a1"},
		"pkg/auth/auth_test.go":    {Mode: "100644", OID: "t1"},
		".github/workflows/ci.yml": {Mode: "100644", OID: "ci1"},
		"GLOSSARY.md":              {Mode: "100644", OID: "g1"},
		"README.md":                {Mode: "100644", OID: "r1"},
		"AGENTS.md":                {Mode: "100644", OID: "ag1"},
		"CHANGELOG.md":             {Mode: "100644", OID: "cl1"},
		"docs/context/adr/0001.md": {Mode: "100644", OID: "adr1"},
		"docs/custom/auth.md":      {Mode: "100644", OID: "cd1"},
		"docs/system/build.md":     {Mode: "100644", OID: "bd1"},
		"gen/contract.md":          {Mode: "100644", OID: "gc1"},
		"vendor/rules.md":          {Mode: "100644", OID: "vr1"},
		"vendor/thirdparty.md":     {Mode: "100644", OID: "vt1"},
		"tmp/ignored/notes.md":     {Mode: "100644", OID: "ti1"},
		".gitignore":               {Mode: "100644", OID: "gi1"},
	})

	// 1) Deleting non-source / test / root doc enters CheckScope (EmptyScope=false),
	//    while deleting docs/GLOSSARY.md does NOT expand Verify/CR/FA and deleting *_test.go does NOT expand FA.
	wDelDocs := baseTree.Entries()
	delete(wDelDocs, "GLOSSARY.md")
	projDelDoc := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/del-doc", B: baseTree, H: gitprobe.NewTreeView(wDelDocs), W: gitprobe.NewTreeView(wDelDocs)},
	})
	if projDelDoc.Worktree.Check.EmptyScope || !reflect.DeepEqual(projDelDoc.Worktree.Check.ChangedPaths, []string{"GLOSSARY.md"}) {
		t.Errorf("deleting GLOSSARY.md must enter CheckScope, got %+v", projDelDoc.Worktree.Check)
	}
	if !projDelDoc.Worktree.Fact.EmptyScope {
		t.Errorf("deleting GLOSSARY.md must not expand FactScope, got %+v", projDelDoc.Worktree.Fact)
	}

	// Deleting isolated docs/context/adr/0001.md enters CheckScope (for dead-link check) without expanding Verify/CR/FA!
	wDelADR := baseTree.Entries()
	delete(wDelADR, "docs/context/adr/0001.md")
	projDelADR := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/del-adr", B: baseTree, H: gitprobe.NewTreeView(wDelADR), W: gitprobe.NewTreeView(wDelADR)},
	})
	if projDelADR.Worktree.Check.EmptyScope || !reflect.DeepEqual(projDelADR.Worktree.Check.ChangedPaths, []string{"docs/context/adr/0001.md"}) {
		t.Errorf("deleting ADR must enter CheckScope for link checking, got %+v", projDelADR.Worktree.Check)
	}
	if !projDelADR.Worktree.Verify.EmptyScope || !projDelADR.Worktree.CodeReview.EmptyScope || !projDelADR.Worktree.Fact.EmptyScope {
		t.Errorf("deleting ADR must NOT expand Verify/CR/FA, got V=%+v CR=%+v FA=%+v", projDelADR.Worktree.Verify, projDelADR.Worktree.CodeReview, projDelADR.Worktree.Fact)
	}

	// Deleting .github/workflows/ci.yml and *_test.go enters CheckScope; deleting *_test.go does NOT expand FactScope.
	wDelNonSrc := baseTree.Entries()
	delete(wDelNonSrc, ".github/workflows/ci.yml")
	delete(wDelNonSrc, "pkg/auth/auth_test.go")
	projDelNonSrc := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/del-nonsrc", B: baseTree, H: gitprobe.NewTreeView(wDelNonSrc), W: gitprobe.NewTreeView(wDelNonSrc)},
	})
	wantDel := []string{".github/workflows/ci.yml", "pkg/auth/auth_test.go"}
	if projDelNonSrc.Worktree.Check.EmptyScope || !reflect.DeepEqual(projDelNonSrc.Worktree.Check.ChangedPaths, wantDel) {
		t.Errorf("deleting non-source & test must enter CheckScope, got %+v", projDelNonSrc.Worktree.Check)
	}
	if !projDelNonSrc.Worktree.Fact.EmptyScope {
		t.Errorf("deleting non-source & test must not expand FactScope, got %+v", projDelNonSrc.Worktree.Fact)
	}

	// 2) Modifying/adding only *_test.go, .gitignore, ADR, vendor/*.md, disposable_ignored stays Check.EmptyScope == true!
	wNoop := baseTree.Entries()
	wNoop["pkg/auth/auth_test.go"] = gitprobe.TreeEntry{Mode: "100644", OID: "t2"}
	wNoop[".gitignore"] = gitprobe.TreeEntry{Mode: "100644", OID: "gi2"}
	wNoop["docs/context/adr/0001.md"] = gitprobe.TreeEntry{Mode: "100644", OID: "adr2"}
	wNoop["vendor/thirdparty.md"] = gitprobe.TreeEntry{Mode: "100644", OID: "vt2"}
	wNoop["tmp/ignored/notes.md"] = gitprobe.TreeEntry{Mode: "100644", OID: "ti2"}
	projNoop := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/noop", B: baseTree, H: gitprobe.NewTreeView(wNoop), W: gitprobe.NewTreeView(wNoop)},
	})
	if !projNoop.Worktree.Check.EmptyScope {
		t.Errorf("test/gitignore/adr/vendor/ignored edits must keep Check.EmptyScope=true, got %+v", projNoop.Worktree.Check)
	}

	// 3) Explicit contract/review_rule/module.docs under excluded dirs, CHANGELOG, changes, README, AGENTS, docs/system/build.md enter CheckScope.
	wChecked := baseTree.Entries()
	wChecked["gen/contract.md"] = gitprobe.TreeEntry{Mode: "100644", OID: "gc2"}
	wChecked["vendor/rules.md"] = gitprobe.TreeEntry{Mode: "100644", OID: "vr2"}
	wChecked["docs/custom/auth.md"] = gitprobe.TreeEntry{Mode: "100644", OID: "cd2"}
	wChecked["docs/system/build.md"] = gitprobe.TreeEntry{Mode: "100644", OID: "bd2"}
	wChecked["CHANGELOG.md"] = gitprobe.TreeEntry{Mode: "100644", OID: "cl2"}
	wChecked["changes/unreleased/item.md"] = gitprobe.TreeEntry{Mode: "100644", OID: "ch1"}
	wChecked["README.md"] = gitprobe.TreeEntry{Mode: "100644", OID: "r2"}
	wChecked["AGENTS.md"] = gitprobe.TreeEntry{Mode: "100644", OID: "ag2"}
	projChecked := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/checked", B: baseTree, H: gitprobe.NewTreeView(wChecked), W: gitprobe.NewTreeView(wChecked)},
	})
	wantChecked := []string{
		"AGENTS.md",
		"CHANGELOG.md",
		"README.md",
		"changes/unreleased/item.md",
		"docs/custom/auth.md",
		"docs/system/build.md",
		"gen/contract.md",
		"vendor/rules.md",
	}
	if projChecked.Worktree.Check.EmptyScope || !reflect.DeepEqual(projChecked.Worktree.Check.ChangedPaths, wantChecked) {
		t.Errorf("Check.ChangedPaths = %v, want %v", projChecked.Worktree.Check.ChangedPaths, wantChecked)
	}

	// 4) ManagedPrefixes includes explicit module.Docs.
	prefixes := scope.ManagedPrefixes(cfg)
	foundCustomDoc := false
	for _, pref := range prefixes {
		if pref == "docs/custom/auth.md" {
			foundCustomDoc = true
		}
	}
	if !foundCustomDoc {
		t.Errorf("ManagedPrefixes missing explicit module.Docs: %v", prefixes)
	}
}

func TestScopeExtraInputMatchingAndIsolation(t *testing.T) {
	// 1) ExtraInputMatches / MatchesAnyExtraInput truth table.
	matchCases := []struct {
		path   string
		prefix string
		want   bool
	}{
		{"docs/spec.md", "docs/spec.md", true},
		{"docs/specs/v1.md", "docs/specs", true},
		{"docs/spec.md", "docs", true},
		{"changes/unreleased/n.md", "changes", true},
		{"AGENTS.md", "AGENTS.md", true},
		{"pkg/a/AGENTS.md", "pkg/a/AGENTS.md", true},
		{".agents/skills/mdf/SKILL.md", ".agents/skills/mdf/SKILL.md", true},
		{"docs/spec.md", ".", false},
		{"pkg/shared/AGENTS.md", "pkg/shared", false},
		{"pkg/shared/data.json", "pkg/shared", true},
		{"scripts/gen.sh", ".", true},
		{".mdf/config.yaml", ".", false},
		{".mdf/config.yaml", ".mdf/config.yaml", true},
		{"pkg/a/f.go", "pkg/b", false},
	}
	for _, tc := range matchCases {
		if got := scope.ExtraInputMatches(tc.path, tc.prefix); got != tc.want {
			t.Errorf("ExtraInputMatches(%q, %q) = %v, want %v", tc.path, tc.prefix, got, tc.want)
		}
	}
	if !scope.MatchesAnyExtraInput("docs/specs/v1.md", []string{".", "docs/specs"}) {
		t.Error("MatchesAnyExtraInput should match explicit docs/specs")
	}
	if scope.MatchesAnyExtraInput("docs/spec.md", []string{".", "pkg/a"}) {
		t.Error("MatchesAnyExtraInput must not match isolated doc via broad prefixes")
	}

	// 2) B depends_on A: extra_inputs-only edits stay local to A (file & dir), broad "." ignores isolated docs,
	//    dual opt-in runs A+B, and source/contract edits keep reverse closure.
	base := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"pkg/a/a.go":       {Mode: "100644", OID: "a1"},
		"pkg/b/b.go":       {Mode: "100644", OID: "b1"},
		"docs/spec.md":     {Mode: "100644", OID: "d1"},
		"docs/specs/v1.md": {Mode: "100644", OID: "ds1"},
	})
	withDelta := func(changes map[string]string) gitprobe.TreeView {
		m := base.Entries()
		for k, oid := range changes {
			m[k] = gitprobe.TreeEntry{Mode: "100644", OID: oid}
		}
		return gitprobe.NewTreeView(m)
	}
	runProj := func(aExtra, bExtra, contracts []string, changes map[string]string) scope.Projection {
		w := withDelta(changes)
		return scope.Project(scope.ProjectInput{
			RepoRoot: "/repo",
			Config: config.RepoConfig{
				Present:   true,
				Trunk:     "v4",
				MergeMode: "local",
				Contracts: contracts,
				Modules: map[string]config.ModuleConfig{
					"a": {Path: "pkg/a", ExtraInputs: aExtra},
					"b": {Path: "pkg/b", DependsOn: []string{"a"}, ExtraInputs: bExtra},
				},
			},
			Probe: gitprobe.ProbeResult{Branch: "feat/iso", B: base, H: w, W: w},
		})
	}

	// Explicit file extra_inputs on A -> RequiredModules=[a] only, CR empty.
	pFile := runProj([]string{"docs/spec.md"}, nil, nil, map[string]string{"docs/spec.md": "d2"})
	if !pFile.Worktree.CodeReview.EmptyScope || !reflect.DeepEqual(pFile.Worktree.Verify.RequiredModules, []string{"a"}) {
		t.Fatalf("isolated extra_inputs file must select only [a]: %+v", pFile.Worktree)
	}
	// Legal directory extra_inputs on A -> RequiredModules=[a] only.
	pDir := runProj([]string{"docs/specs"}, nil, nil, map[string]string{"docs/specs/v1.md": "ds2"})
	if !reflect.DeepEqual(pDir.Worktree.Verify.RequiredModules, []string{"a"}) {
		t.Fatalf("isolated extra_inputs dir must select only [a]: %+v", pDir.Worktree.Verify)
	}
	// Broad "." extra_inputs ignores isolated doc but catches non-isolated file without ConservativeAll.
	pDotDoc := runProj([]string{"."}, nil, nil, map[string]string{"docs/spec.md": "d2"})
	if !pDotDoc.Worktree.Verify.EmptyScope {
		t.Fatalf("broad extra_inputs '.' must ignore isolated doc: %+v", pDotDoc.Worktree.Verify)
	}
	pDotBiz := runProj([]string{"."}, nil, nil, map[string]string{"scripts/gen.sh": "s1"})
	if pDotBiz.Worktree.Verify.ConservativeAll || !reflect.DeepEqual(pDotBiz.Worktree.Verify.RequiredModules, []string{"a"}) {
		t.Fatalf("broad extra_inputs '.' should match non-isolated file for [a] only: %+v", pDotBiz.Worktree.Verify)
	}
	// Both A and B opt into docs/spec.md -> [a b].
	pBoth := runProj([]string{"docs/spec.md"}, []string{"docs/spec.md"}, nil, map[string]string{"docs/spec.md": "d2"})
	if !reflect.DeepEqual(pBoth.Worktree.Verify.RequiredModules, []string{"a", "b"}) {
		t.Fatalf("both opting into docs/spec.md must select [a b]: %+v", pBoth.Worktree.Verify)
	}
	// Source change alongside extra_inputs keeps reverse closure [a b].
	pSrc := runProj([]string{"docs/spec.md"}, nil, nil, map[string]string{"docs/spec.md": "d2", "pkg/a/a.go": "a2"})
	if !reflect.DeepEqual(pSrc.Worktree.Verify.RequiredModules, []string{"a", "b"}) {
		t.Fatalf("source edit must preserve reverse closure [a b]: %+v", pSrc.Worktree.Verify)
	}
	// Global contract change preserves ConservativeAll [a b].
	pContract := runProj([]string{"docs/spec.md"}, nil, []string{"docs/spec.md"}, map[string]string{"docs/spec.md": "d2"})
	if !pContract.Worktree.Verify.ConservativeAll || !reflect.DeepEqual(pContract.Worktree.Verify.RequiredModules, []string{"a", "b"}) {
		t.Fatalf("contract edit must preserve ConservativeAll [a b]: %+v", pContract.Worktree.Verify)
	}
}

func TestScopeDistSourceAndArtifactExclusion(t *testing.T) {
	cfg := config.RepoConfig{
		Present:           true,
		Trunk:             "v4",
		MergeMode:         "local",
		SourceRoots:       []string{"pkg", "internal"},
		FactRoots:         []string{"docs/system"},
		DisposableIgnored: []string{"pkg/a/dist/ignored"},
		Modules: map[string]config.ModuleConfig{
			"dist":  {Path: "pkg/dist"},
			"a":     {Path: "pkg/a"},
			"idist": {Path: "internal/dist"},
		},
	}
	rootOnlyCfg := config.RepoConfig{
		Present: true,
		Trunk:   "v4",
		Modules: map[string]config.ModuleConfig{"root": {Path: "."}},
	}
	modOnlyCfg := config.RepoConfig{
		Present: true,
		Trunk:   "v4",
		Modules: map[string]config.ModuleConfig{"dist": {Path: "pkg/dist"}},
	}
	defaultCfg := config.RepoConfig{Present: false}

	cases := []struct {
		name string
		cfg  config.RepoConfig
		path string
		want bool
	}{
		{"explicit pkg/dist source", cfg, "pkg/dist/f.go", false},
		{"module-only pkg/dist without source_roots", modOnlyCfg, "pkg/dist/f.go", false},
		{"nested pkg/a/dist source", cfg, "pkg/a/dist/out.go", false},
		{"internal/dist source", cfg, "internal/dist/upgrade.go", false},
		{"build dir under source_root stays excluded", cfg, "pkg/build/out.js", true},
		{"build dir under module stays excluded", cfg, "pkg/a/build/out.js", true},
		{"fact doc under build dir stays excluded", cfg, "docs/system/build/gen.md", true},
		{"fact doc under dist dir stays excluded", cfg, "docs/system/dist/gen.md", true},
		{"default fact root dist dir stays excluded", defaultCfg, "docs/system/dist/gen.md", true},
		{"no slash filename", cfg, "dist.go", false},
		{"top-level dist outside contract", cfg, "dist/out.md", true},
		{"top-level build outside contract", cfg, "build/out.md", true},
		{"root-only module keeps dist excluded", rootOnlyCfg, "dist/bundle.js", true},
		{"vendor inside module stays excluded", cfg, "pkg/a/vendor/lib.go", true},
		{"vendor inside dist stays excluded", cfg, "pkg/dist/vendor/lib.go", true},
		{"node_modules stays excluded", cfg, "pkg/a/node_modules/x/index.js", true},
		{"gen stays excluded", cfg, "pkg/a/gen/foo.go", true},
		{"generated stays excluded", cfg, "pkg/a/generated/bar.go", true},
	}
	for _, tc := range cases {
		if got := scope.IsExcludedDirForConfig(tc.path, tc.cfg); got != tc.want {
			t.Errorf("%s: IsExcludedDirForConfig(%q) = %v, want %v", tc.name, tc.path, got, tc.want)
		}
	}
	if !scope.IsExcludedDirSegment("pkg/dist/f.go") || scope.IsExcludedDirSegment("dist.go") {
		t.Errorf("context-free IsExcludedDirSegment contract drifted")
	}

	// Projection W & H consistency: tracked dist sources enter Check/Fact/Verify/CR;
	// disposable_ignored, vendor, build, and fact-root dist/build stay empty across both Check and Fact.
	base := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"pkg/dist/f.go":             {Mode: "100644", OID: "d1"},
		"pkg/a/dist/out.go":         {Mode: "100644", OID: "o1"},
		"pkg/a/dist/ignored/out.js": {Mode: "100644", OID: "i1"},
		"pkg/a/vendor/lib.go":       {Mode: "100644", OID: "v1"},
		"pkg/build/out.js":          {Mode: "100644", OID: "b1"},
		"pkg/a/build/out.js":        {Mode: "100644", OID: "ab1"},
		"docs/system/build/gen.md":  {Mode: "100644", OID: "db1"},
		"docs/system/dist/gen.md":   {Mode: "100644", OID: "dd1"},
	})
	wSrc := base.Entries()
	wSrc["pkg/dist/f.go"] = gitprobe.TreeEntry{Mode: "100644", OID: "d2"}
	wSrc["pkg/a/dist/out.go"] = gitprobe.TreeEntry{Mode: "100644", OID: "o2"}
	pSrc := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/dist", B: base, H: gitprobe.NewTreeView(wSrc), W: gitprobe.NewTreeView(wSrc)},
	})
	wantPaths := []string{"pkg/a/dist/out.go", "pkg/dist/f.go"}
	for label, cand := range map[string]scope.CandidateScope{"W": pSrc.Worktree, "H": pSrc.Head} {
		if cand.Check.EmptyScope || !reflect.DeepEqual(cand.Check.ChangedPaths, wantPaths) {
			t.Errorf("%s Check = %+v, want %v", label, cand.Check, wantPaths)
		}
		if cand.Fact.EmptyScope || !reflect.DeepEqual(cand.Fact.ChangedBehaviorSources, wantPaths) {
			t.Errorf("%s Fact = %+v, want %v", label, cand.Fact, wantPaths)
		}
		if cand.Verify.EmptyScope || cand.CodeReview.EmptyScope {
			t.Errorf("%s Verify/CR must remain non-empty: V=%+v CR=%+v", label, cand.Verify, cand.CodeReview)
		}
	}

	wExcl := base.Entries()
	wExcl["pkg/a/dist/ignored/out.js"] = gitprobe.TreeEntry{Mode: "100644", OID: "i2"}
	wExcl["pkg/a/vendor/lib.go"] = gitprobe.TreeEntry{Mode: "100644", OID: "v2"}
	wExcl["pkg/build/out.js"] = gitprobe.TreeEntry{Mode: "100644", OID: "b2"}
	wExcl["pkg/a/build/out.js"] = gitprobe.TreeEntry{Mode: "100644", OID: "ab2"}
	wExcl["docs/system/build/gen.md"] = gitprobe.TreeEntry{Mode: "100644", OID: "db2"}
	wExcl["docs/system/dist/gen.md"] = gitprobe.TreeEntry{Mode: "100644", OID: "dd2"}
	pExcl := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/excl", B: base, H: gitprobe.NewTreeView(wExcl), W: gitprobe.NewTreeView(wExcl)},
	})
	if !pExcl.Worktree.Check.EmptyScope || !pExcl.Worktree.Fact.EmptyScope || !pExcl.Head.Check.EmptyScope || !pExcl.Head.Fact.EmptyScope {
		t.Errorf("disposable_ignored/vendor/build/fact-root dist must keep Check & Fact empty, got W=(%+v,%+v) H=(%+v,%+v)",
			pExcl.Worktree.Check, pExcl.Worktree.Fact, pExcl.Head.Check, pExcl.Head.Fact)
	}
}

func TestPathMatchesPrefixBoundaries(t *testing.T) {
	cases := []struct {
		p, prefix string
		want      bool
	}{
		{"", "", false},
		{"a", "", false},
		{"a/b", "", false},
		{"", ".", true},
		{".", ".", true},
		{"a", ".", true},
		{"pkg/a/f.go", ".", true},
		{"a", "a", true},
		{"a/b", "a", true},
		{"a/b/c", "a/b", true},
		{"pkg/auth", "pkg/auth", true},
		{"pkg/auth/x.go", "pkg/auth", true},
		{"pkg/authz/x.go", "pkg/auth", false},
		{"pkg/auth2", "pkg/auth", false},
		{"pkg/m0000/f.go", "pkg/m000", false},
		{"a2", "a", false},
		{"a/bc", "a/b", false},
		{"pkg", "pkg/auth", false},
		{"", "pkg/auth", false},
		{"a/", "a/", true},
		{"a//b", "a/", true},
		{"a/b", "a/", false},
		{"x/界", "x/界", true},
		{"x/界/a", "x/界", true},
		{"x/界二", "x/界", false},
		{"x/界二/a", "x/界", false},
	}
	for _, tc := range cases {
		if got := scope.PathMatchesPrefix(tc.p, tc.prefix); got != tc.want {
			t.Errorf("PathMatchesPrefix(%q, %q) = %v, want %v", tc.p, tc.prefix, got, tc.want)
		}
	}
}

func TestScopeFactAndCheckAlignedWithFactIndex(t *testing.T) {
	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		MergeMode:   "pr",
		SourceRoots: []string{"src", "pkg"},
		FactRoots:   []string{"docs/system"},
		Modules: map[string]config.ModuleConfig{
			"py": {Path: "src/a", Docs: []string{"guides/a.md"}},
			"go": {Path: "pkg/b"},
		},
	}
	base := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"src/a/app.py":         {Mode: "100644", OID: "1"},
		"src/a/test_app.py":    {Mode: "100644", OID: "2"},
		"src/a/app.spec.ts":    {Mode: "100644", OID: "3"},
		"pkg/b/api.pb.go":      {Mode: "100644", OID: "4"},
		"guides/a.md":          {Mode: "100644", OID: "5"},
		"docs/system/arch.png": {Mode: "100644", OID: "6"},
		"pkg/b/README.md":      {Mode: "100644", OID: "7"},
	})

	// 1) Pure Python/TS test files + generated *.pb.go + non-Markdown asset under fact_roots keep Fact & Check empty.
	wNoise := base.Entries()
	wNoise["src/a/test_app.py"] = gitprobe.TreeEntry{Mode: "100644", OID: "2b"}
	wNoise["src/a/app.spec.ts"] = gitprobe.TreeEntry{Mode: "100644", OID: "3b"}
	wNoise["pkg/b/api.pb.go"] = gitprobe.TreeEntry{Mode: "100644", OID: "4b"}
	wNoise["docs/system/arch.png"] = gitprobe.TreeEntry{Mode: "100644", OID: "6b"}
	pNoise := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/noise", B: base, H: gitprobe.NewTreeView(wNoise), W: gitprobe.NewTreeView(wNoise)},
	})
	if !pNoise.Worktree.Fact.EmptyScope || !pNoise.Head.Fact.EmptyScope {
		t.Errorf("non-Go tests, generated files, and non-.md assets must keep FactScope empty, got W=%+v H=%+v", pNoise.Worktree.Fact, pNoise.Head.Fact)
	}
	if !pNoise.Worktree.Check.EmptyScope || !pNoise.Head.Check.EmptyScope {
		t.Errorf("non-Go tests, generated files, and non-.md assets must keep CheckScope empty, got W=%+v H=%+v", pNoise.Worktree.Check, pNoise.Head.Check)
	}

	// 2) Explicit module doc outside fact_roots enters FactScope.ChangedFactDocs (aligning with factindex).
	wDoc := base.Entries()
	wDoc["guides/a.md"] = gitprobe.TreeEntry{Mode: "100644", OID: "5b"}
	pDoc := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/doc", B: base, H: gitprobe.NewTreeView(wDoc), W: gitprobe.NewTreeView(wDoc)},
	})
	if pDoc.Worktree.Fact.EmptyScope || !reflect.DeepEqual(pDoc.Worktree.Fact.ChangedFactDocs, []string{"guides/a.md"}) {
		t.Errorf("explicit module doc outside fact_roots must enter FactScope.ChangedFactDocs, got %+v", pDoc.Worktree.Fact)
	}

	// 3) Ordinary .md file under source_roots enters CheckScope (as Markdown) but NOT FactScope.ChangedBehaviorSources.
	wModMD := base.Entries()
	wModMD["pkg/b/README.md"] = gitprobe.TreeEntry{Mode: "100644", OID: "7b"}
	pModMD := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/mod-md", B: base, H: gitprobe.NewTreeView(wModMD), W: gitprobe.NewTreeView(wModMD)},
	})
	if !pModMD.Worktree.Fact.EmptyScope {
		t.Errorf("ordinary .md under source_roots must not enter FactScope.ChangedBehaviorSources, got %+v", pModMD.Worktree.Fact)
	}
	if pModMD.Worktree.Check.EmptyScope {
		t.Errorf("ordinary .md under source_roots must still enter CheckScope")
	}
}

func TestScopeThirdPartyAgentSkillNoVerifyOrCRExemption(t *testing.T) {
	cfg := config.RepoConfig{
		Present:     true,
		Trunk:       "v4",
		MergeMode:   "pr",
		SourceRoots: []string{"pkg"},
		FactRoots:   []string{"docs/system"},
		Modules:     map[string]config.ModuleConfig{"app": {Path: "pkg/app"}},
	}
	base := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"pkg/app/app.go": {Mode: "100644", OID: "1"},
	})
	work := base.Entries()
	work[".agents/skills/vendor-demo/run.sh"] = gitprobe.TreeEntry{Mode: "100755", OID: "2"}
	work[".agents/skills/vendor-demo/SKILL.md"] = gitprobe.TreeEntry{Mode: "100644", OID: "3"}
	workTree := gitprobe.NewTreeView(work)
	proj := scope.Project(scope.ProjectInput{
		RepoRoot: "/repo",
		Config:   cfg,
		Probe:    gitprobe.ProbeResult{Branch: "feat/vendor", B: base, H: workTree, W: workTree},
	})
	if proj.Worktree.Verify.EmptyScope || !proj.Worktree.Verify.ConservativeAll {
		t.Errorf("third-party skill script must NOT be exempted from verify: %+v", proj.Worktree.Verify)
	}
	if proj.Worktree.CodeReview.EmptyScope || len(proj.Worktree.CodeReview.Changed) != 2 {
		t.Errorf("third-party skill files must NOT be exempted from code review: %+v", proj.Worktree.CodeReview)
	}
}
