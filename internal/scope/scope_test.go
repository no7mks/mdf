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

	// 2) Editing extra_inputs doc triggers only config (+ dependents) verify without entering code_digest.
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
	if !reflect.DeepEqual(projExtra.Worktree.Verify.DirectModules, []string{"config"}) {
		t.Errorf("extra_inputs must trigger config verify, got %+v", projExtra.Worktree.Verify)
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
		".mdf/config.yaml":        {Mode: "100644", OID: "cfg1"},
		"internal/config/api.yaml": {Mode: "100644", OID: "api1"},
	})
	candTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		".mdf/config.yaml":        {Mode: "100644", OID: "cfg2"},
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
