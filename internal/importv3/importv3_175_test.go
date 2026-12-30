package importv3

import (
	"context"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/check"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dist"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/fact"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/testutil"
)

func hasDiffContaining(diffs []AdaptationDiff, sourceKeySub, status string, wants ...string) (AdaptationDiff, bool) {
	for _, d := range diffs {
		if !strings.Contains(d.SourceKey, sourceKeySub) {
			continue
		}
		if status != "" && d.Status != status {
			continue
		}
		blob := d.SourceKey + "\n" + d.Original + "\n" + d.Replacement + "\n" + d.Diff
		ok := true
		for _, w := range wants {
			if !strings.Contains(blob, w) {
				ok = false
				break
			}
		}
		if ok {
			return d, true
		}
	}
	return AdaptationDiff{}, false
}

func TestImportV3Issue175ContractsVsSourcesetAndExtraInputsSemantics(t *testing.T) {
	t.Parallel()
	// T1 + T2 + T3 + T4:
	// - contracts: single-segment * (shared/*.proto -> only shared/top.proto) and api/**/*.proto (never widen to api)
	// - sourceset: cross-dir * (shared/*.proto -> top + sub/deep; src/app/*.py -> a.py + deep/source.py)
	// - extra_inputs: cross-dir * (shared/*.proto -> top + sub/deep)
	// - single-level api/* vs recursive api/** on contracts
	// - unmatched pattern disclosure
	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "branch", "-M", "master")

	// Shared deep files for paired v3 semantics comparison (T2).
	writeFile(t, repo, "shared/top.proto", "syntax = \"proto3\";\n")
	writeFile(t, repo, "shared/sub/deep.proto", "syntax = \"proto3\";\n")
	writeFile(t, repo, "shared/note.txt", "not a proto\n")

	// T1: api/**/*.proto with sibling non-proto file.
	writeFile(t, repo, "api/v1/schema.proto", "syntax = \"proto3\";\n")
	writeFile(t, repo, "api/note.txt", "sibling note\n")
	writeFile(t, repo, "api/v1/readme.txt", "nested note\n")

	// T4: single-level api2/* vs recursive api3/**.
	writeFile(t, repo, "api2/a.proto", "syntax = \"proto3\";\n")
	writeFile(t, repo, "api2/sub/b.proto", "syntax = \"proto3\";\n")
	writeFile(t, repo, "api3/a.proto", "syntax = \"proto3\";\n")
	writeFile(t, repo, "api3/sub/b.proto", "syntax = \"proto3\";\n")

	// T3: deep python source matched by src/app/*.py in v3 sourceset.
	writeFile(t, repo, "src/app/a.py", "def a(): pass\n")
	writeFile(t, repo, "src/app/deep/source.py", "def deep(): pass\n")
	writeFile(t, repo, "src/app/note.txt", "note\n")

	// Docs so modules are documented and app explicitly links its external api3 contracts.
	writeFile(t, repo, "docs/system/app.md", "---\ntitle: App\nevidence:\n  - \"src/app/a.py\"\n  - \"api3/a.proto\"\n  - \"api3/sub/b.proto\"\n---\n\n# App\n")
	writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"src/app/a.py\"\n  - \"src/app/deep/source.py\"\n  - \"shared/top.proto\"\n  - \"shared/sub/deep.proto\"\n---\n\n# Overview\nSee [App](app.md).\n")

	writeFile(t, repo, ".mdf/manifest.yaml", `schema_version: 3
workflow:
  model: github-flow
  trunk: master
implementation_roots:
  - src/**
`)
	writeFile(t, repo, ".mdf/modules.yaml", `modules:
  app:
    sourceset:
      - "src/app/*.py"
      - "pkg/missing/**"
    contracts:
      - "api/**/*.proto"
      - "shared/*.proto"
      - "api2/*"
      - "api3/**"
    smoke:
      command: "true"
  misc:
    sourceset:
      - "src/app/note.txt"
    smoke:
      command: "true"
  proto_src:
    sourceset:
      - "shared/*.proto"
    smoke:
      command: "true"
  consumer:
    sourceset:
      - "api/v1/schema.proto"
    extra_inputs:
      - "shared/*.proto"
    smoke:
      command: "true"
`)
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "seed v3 glob semantics repo")

	snap := testutil.SnapshotDir(t, repo)
	// Single offline unpinned plan (no real GitHub network calls; covers FollowupArgs/FollowupCommand too).
	planUnpinned, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
	if err != nil {
		t.Fatalf("unpinned plan failed: %v", err)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)
	if len(planUnpinned.FollowupArgs) == 0 || planUnpinned.FollowupCommand == "" {
		t.Fatalf("expected FollowupArgs/FollowupCommand in unpinned plan, got %+v", planUnpinned.FollowupArgs)
	}

	// Check contracts disclosures: api/**/*.proto, shared/*.proto, api2/* (single_level_glob), NOT api3/** (equivalent).
	if _, ok := hasDiffContaining(planUnpinned.AdaptationDiffs, "modules.app.contracts", "needs_adaptation", "api/**/*.proto", "api/v1/schema.proto", "future"); !ok {
		t.Fatalf("missing contracts recursive_glob disclosure for api/**/*.proto: %+v", planUnpinned.AdaptationDiffs)
	}
	if _, ok := hasDiffContaining(planUnpinned.AdaptationDiffs, "modules.app.contracts", "needs_adaptation", "shared/*.proto", "single_level_glob", "shared/top.proto"); !ok {
		t.Fatalf("missing contracts single_level_glob disclosure for shared/*.proto: %+v", planUnpinned.AdaptationDiffs)
	}
	if _, ok := hasDiffContaining(planUnpinned.AdaptationDiffs, "modules.app.contracts", "needs_adaptation", "api2/*", "single_level_glob", "api2/a.proto"); !ok {
		t.Fatalf("missing contracts single_level_glob disclosure for api2/*: %+v", planUnpinned.AdaptationDiffs)
	}
	for _, d := range planUnpinned.AdaptationDiffs {
		if d.SourceKey == "modules.app.contracts" && d.Original == "api3/**" {
			t.Fatalf("equivalent recursive_prefix api3/** should not emit non-equivalent diff: %+v", d)
		}
	}

	// Check sourceset disclosures: src/app/*.py, shared/*.proto (both top and deep), pkg/missing/** unmatched.
	if _, ok := hasDiffContaining(planUnpinned.AdaptationDiffs, "modules.app.sourceset", "needs_adaptation", "src/app/*.py", "src/app/a.py", "src/app/deep/source.py", "future"); !ok {
		t.Fatalf("missing sourceset cross-dir glob disclosure for src/app/*.py: %+v", planUnpinned.AdaptationDiffs)
	}
	if _, ok := hasDiffContaining(planUnpinned.AdaptationDiffs, "modules.proto_src.sourceset", "needs_adaptation", "shared/*.proto", "shared/top.proto", "shared/sub/deep.proto"); !ok {
		t.Fatalf("missing sourceset cross-dir glob disclosure for shared/*.proto: %+v", planUnpinned.AdaptationDiffs)
	}
	if !strings.Contains(strings.Join(planUnpinned.UnmappedItems, "\n"), "pkg/missing/**") {
		t.Fatalf("missing unmatched sourceset in unmapped_items: %v", planUnpinned.UnmappedItems)
	}

	// Check extra_inputs disclosure: consumer extra_inputs shared/*.proto MUST include both top and deep proto.
	if _, ok := hasDiffContaining(planUnpinned.AdaptationDiffs, "modules.consumer.extra_inputs", "needs_adaptation", "shared/*.proto", "shared/top.proto", "shared/sub/deep.proto"); !ok {
		t.Fatalf("missing extra_inputs cross-dir glob disclosure for shared/*.proto: %+v", planUnpinned.AdaptationDiffs)
	}

	// Apply unpinned and verify exact v4 config (no silent widening!).
	applyRes, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
	if err != nil || !applyRes.Applied {
		t.Fatalf("apply failed: res=%+v err=%v", applyRes, err)
	}
	cfg, err := config.LoadRepoConfig(repo)
	if err != nil {
		t.Fatalf("LoadRepoConfig failed: %v", err)
	}

	// T1 + T2 + T4: contracts must be exact snapshots + api3 prefix (NEVER "api", "shared", "api2", or "shared/sub/deep.proto").
	wantContracts := "api/v1/schema.proto,api2/a.proto,api3,shared/top.proto"
	if got := strings.Join(cfg.Contracts, ","); got != wantContracts {
		t.Fatalf("cfg.Contracts = %q, want %q", got, wantContracts)
	}

	// T2 + T3: sourceset cross-dir * MUST include deep files and NOT note.txt.
	wantAppPaths := "src/app/a.py,src/app/deep/source.py"
	if got := strings.Join(cfg.Modules["app"].EffectivePaths(), ","); got != wantAppPaths {
		t.Fatalf("app paths = %q, want %q", got, wantAppPaths)
	}
	wantProtoPaths := "shared/sub/deep.proto,shared/top.proto"
	if got := strings.Join(cfg.Modules["proto_src"].EffectivePaths(), ","); got != wantProtoPaths {
		t.Fatalf("proto_src paths = %q, want %q", got, wantProtoPaths)
	}
	// T2: extra_inputs cross-dir * MUST include BOTH top and deep proto, NOT note.txt.
	wantConsumerExtra := "shared/sub/deep.proto,shared/top.proto"
	if got := strings.Join(cfg.Modules["consumer"].ExtraInputs, ","); got != wantConsumerExtra {
		t.Fatalf("consumer extra_inputs = %q, want %q", got, wantConsumerExtra)
	}

	// T3: adding a new file src/app/new.py after apply must NOT be auto-matched (proving snapshot != future glob).
	// #103: verify ERR_CHECK_FAILED, zero mutation, and same-site paired recovery.
	writeFile(t, repo, "src/app/new.py", "def new(): pass\n")
	snapNew := testutil.SnapshotDir(t, repo)
	ri, err := gitprobe.DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	pr, err := gitprobe.Probe(ri, gitprobe.Options{TargetRef: "master"})
	if err != nil {
		t.Fatal(err)
	}
	rep, chkErr := check.Run(check.Input{Mode: check.ModeFull, Config: cfg, TargetTree: pr.W, ReadBlob: factindex.FSBlobReader(repo, pr.W)})
	testutil.AssertErrCode(t, chkErr, errcode.ErrCheckFailed)
	testutil.AssertRepoUnchanged(t, repo, snapNew)
	foundUnowned := false
	for _, f := range rep.Findings {
		if f.Rule == check.RuleUnownedSource && f.Path == "src/app/new.py" {
			foundUnowned = true
		}
	}
	if !foundUnowned {
		t.Fatalf("expected src/app/new.py to be unowned after snapshot apply, findings=%+v", rep.Findings)
	}
	// Paired recovery: explicitly add src/app/new.py to app paths -> check --full passes.
	recoveredCfg := cfg
	appMod := recoveredCfg.Modules["app"]
	appMod.Paths = append(append([]string(nil), appMod.Paths...), "src/app/new.py")
	recoveredCfg.Modules = make(map[string]config.ModuleConfig, len(cfg.Modules))
	for k, v := range cfg.Modules {
		recoveredCfg.Modules[k] = v
	}
	recoveredCfg.Modules["app"] = appMod
	recRep, recErr := check.Run(check.Input{Mode: check.ModeFull, Config: recoveredCfg, TargetTree: pr.W, ReadBlob: factindex.FSBlobReader(repo, pr.W)})
	if recErr != nil || len(recRep.Findings) != 0 {
		t.Fatalf("paired recovery check --full failed: err=%v findings=%+v", recErr, recRep.Findings)
	}
}

func TestImportV3Issue175Review1SemanticsAndRerun(t *testing.T) {
	t.Parallel()
	// Reproduces all Astra Review 1 findings:
	// 1. contracts [!x] negation + literal dir without /** must not invert or silently widen.
	// 2. sourceset/extra_inputs basename matching (main.py, vector.txt), equivalent dir/* (src/app/*, docs/*),
	//    and strict v3 widening disclosures (lib/**/*.py -> lib/one.py, packages/*/lib/** -> packages/p1/lib/x.py).
	// 3. external contract missing declarer (app declares schema/x.json, web depends on app and links it) & unowned contract.
	// 4. extra_inputs: ["*.yaml"] rerun must NOT capture migration-generated .mdf/config.yaml -> 2nd run noop.
	// 5. generated.source recovery guidance differentiates missing file vs already-contract-missing-tracks.
	t.Run("contracts_negation_and_literal_dir", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGit(t, repo, "branch", "-M", "master")
		writeFile(t, repo, "api/a.proto", "syntax = \"proto3\";\n")
		writeFile(t, repo, "api/x.proto", "syntax = \"proto3\";\n")
		writeFile(t, repo, "api/note.txt", "note\n")
		writeFile(t, repo, "litdir/file.txt", "note\n")
		writeFile(t, repo, "src/app.go", "package app\n")
		writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"src/app.go\"\n---\n# Overview\n")
		writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: master}\nimplementation_roots:\n  - src/**\n")
		writeFile(t, repo, ".mdf/modules.yaml", `modules:
  app:
    sourceset:
      - "src/**"
    contracts:
      - "api/[!x].proto"
      - "litdir"
    smoke:
      command: "true"
`)
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "seed negation and literal dir contracts")

		plan, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
		if err != nil {
			t.Fatalf("plan failed: %v", err)
		}
		if _, ok := hasDiffContaining(plan.AdaptationDiffs, "modules.app.contracts", "needs_adaptation", "api/[!x].proto", "api/a.proto"); !ok {
			t.Fatalf("expected api/[!x].proto to match api/a.proto, got %+v", plan.AdaptationDiffs)
		}
		for _, d := range plan.AdaptationDiffs {
			if d.SourceKey == "modules.app.contracts" && d.Original == "api/[!x].proto" && strings.Contains(d.Replacement, "api/x.proto") {
				t.Fatalf("api/[!x].proto inverted and matched api/x.proto: %+v", d)
			}
		}
		if _, ok := hasDiffContaining(plan.AdaptationDiffs, "modules.app.contracts", "needs_adaptation", "litdir", "directory"); !ok {
			t.Fatalf("expected literal dir contract warning for litdir, got %+v", plan.AdaptationDiffs)
		}
		applyRes, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
		if err != nil || !applyRes.Applied {
			t.Fatalf("apply failed: res=%+v err=%v", applyRes, err)
		}
		cfg, err := config.LoadRepoConfig(repo)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(cfg.Contracts, ","); got != "api/a.proto" {
			t.Fatalf("cfg.Contracts = %q, want %q (must exclude api/x.proto and litdir)", got, "api/a.proto")
		}
	})

	t.Run("basename_equiv_dir_and_strict_widening", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGit(t, repo, "branch", "-M", "master")
		writeFile(t, repo, "src/app/a.py", "def a(): pass\n")
		writeFile(t, repo, "src/lib/main.py", "def m(): pass\n")
		writeFile(t, repo, "vector.txt", "root\n")
		writeFile(t, repo, "docs/deep/vector.txt", "deep\n")
		writeFile(t, repo, "docs/a.txt", "a\n")
		writeFile(t, repo, "lib/one.py", "one\n")
		writeFile(t, repo, "lib/sub/two.py", "two\n")
		writeFile(t, repo, "packages/p1/lib/x.py", "x\n")
		writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"src/app/a.py\"\n  - \"src/lib/main.py\"\n---\n# Overview\n")
		writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: master}\nimplementation_roots:\n  - src/**\n")
		writeFile(t, repo, ".mdf/modules.yaml", `modules:
  app:
    sourceset:
      - "src/app/*"
      - "main.py"
      - "lib/**/*.py"
      - "packages/*/lib/**"
    extra_inputs:
      - "vector.txt"
      - "docs/*"
    smoke:
      command: "true"
`)
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "seed basename equiv dir and widening")

		plan, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
		if err != nil {
			t.Fatalf("plan failed: %v", err)
		}
		// src/app/* and docs/* are equivalent dir prefixes: must NOT falsely claim future files won't match.
		for _, d := range plan.AdaptationDiffs {
			if (d.Original == "src/app/*" || d.Original == "docs/*") && strings.Contains(d.Diff, "future new files will NOT match") {
				t.Fatalf("equivalent dir glob %q falsely warned about future files: %+v", d.Original, d)
			}
		}
		// Basename matching must include docs/deep/vector.txt and src/lib/main.py.
		if _, ok := hasDiffContaining(plan.AdaptationDiffs, "modules.app.extra_inputs", "needs_adaptation", "vector.txt", "docs/deep/vector.txt"); !ok {
			t.Fatalf("extra_inputs vector.txt missed nested docs/deep/vector.txt: %+v", plan.AdaptationDiffs)
		}
		if _, ok := hasDiffContaining(plan.AdaptationDiffs, "modules.app.sourceset", "needs_adaptation", "main.py", "src/lib/main.py"); !ok {
			t.Fatalf("sourceset main.py missed nested src/lib/main.py: %+v", plan.AdaptationDiffs)
		}
		// Strict v3 widening must be disclosed for lib/**/*.py and packages/*/lib/**.
		if _, ok := hasDiffContaining(plan.AdaptationDiffs, "modules.app.sourceset", "needs_adaptation", "lib/**/*.py", "widened", "lib/one.py"); !ok {
			t.Fatalf("sourceset lib/**/*.py missing strict widening disclosure for lib/one.py: %+v", plan.AdaptationDiffs)
		}
		if _, ok := hasDiffContaining(plan.AdaptationDiffs, "modules.app.sourceset", "needs_adaptation", "packages/*/lib/**", "widened", "packages/p1/lib/x.py"); !ok {
			t.Fatalf("sourceset packages/*/lib/** missing strict widening disclosure for packages/p1/lib/x.py: %+v", plan.AdaptationDiffs)
		}
		// Apply and verify equivalent docs prefix + basename nested files landed in v4 config.
		applyRes, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
		if err != nil || !applyRes.Applied {
			t.Fatalf("apply failed: res=%+v err=%v", applyRes, err)
		}
		cfg, err := config.LoadRepoConfig(repo)
		if err != nil {
			t.Fatal(err)
		}
		app := cfg.Modules["app"]
		if !strings.Contains(strings.Join(app.EffectivePaths(), ","), "src/app") || !strings.Contains(strings.Join(app.EffectivePaths(), ","), "src/lib/main.py") {
			t.Fatalf("app paths missing src/app or src/lib/main.py: %v", app.EffectivePaths())
		}
		extras := strings.Join(app.ExtraInputs, ",")
		if !strings.Contains(extras, "docs/deep/vector.txt") || !strings.Contains(extras, "vector.txt") || !strings.Contains(extras, "docs") {
			t.Fatalf("app extra_inputs missing basename or equiv docs prefix: %v", app.ExtraInputs)
		}
		// Ensure docs/* future file is matched by extra_inputs prefix "docs".
		if got := strings.Join(app.ExtraInputs, ","); !strings.Contains(","+got+",", ",docs,") {
			t.Fatalf("expected equivalent prefix 'docs' in extra_inputs, got %v", app.ExtraInputs)
		}
	})

	t.Run("external_contract_declarer_and_unowned", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGit(t, repo, "branch", "-M", "master")
		writeFile(t, repo, "src/app/app.go", "package app\n")
		writeFile(t, repo, "src/web/web.go", "package web\n")
		writeFile(t, repo, "schema/x.json", "{\"v\":1}\n")
		writeFile(t, repo, "schema/unowned.json", "{\"v\":1}\n")
		writeFile(t, repo, "docs/system/app/overview.md", "---\ntitle: App\nevidence:\n  - \"src/app/app.go\"\n---\n# App\n")
		writeFile(t, repo, "docs/system/web/gen.md", "---\ntitle: Web\nevidence:\n  - \"src/web/web.go\"\n  - \"schema/x.json\"\n---\n# Web\n")
		writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: master}\nimplementation_roots:\n  - src/**\n")
		writeFile(t, repo, ".mdf/modules.yaml", `modules:
  app:
    sourceset:
      - "src/app/**"
    contracts:
      - "schema/x.json"
      - "schema/unowned.json"
    smoke:
      command: "true"
  web:
    sourceset:
      - "src/web/**"
    depends_on:
      - app
    smoke:
      command: "true"
`)
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "seed external contract declarer loss")

		plan, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
		if err != nil {
			t.Fatalf("plan failed: %v", err)
		}
		if _, ok := hasDiffContaining(plan.AdaptationDiffs, "modules.app.contracts", "needs_adaptation", "schema/x.json", "app", "web"); !ok {
			t.Fatalf("missing external contract lost-declarer diff for schema/x.json: %+v", plan.AdaptationDiffs)
		}
		if _, ok := hasDiffContaining(plan.AdaptationDiffs, "modules.app.contracts", "needs_adaptation", "schema/unowned.json", "UNMAPPED_CONTRACT"); !ok {
			t.Fatalf("missing unowned external contract diff for schema/unowned.json: %+v", plan.AdaptationDiffs)
		}
	})

	t.Run("extra_inputs_yaml_rerun_noop", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGit(t, repo, "branch", "-M", "master")
		writeFile(t, repo, "src/app.go", "package app\n")
		writeFile(t, repo, "ops/settings.yaml", "k: v\n")
		writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"src/app.go\"\n---\n# Overview\n")
		writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: master}\nimplementation_roots:\n  - src/**\n")
		writeFile(t, repo, ".mdf/modules.yaml", `modules:
  app:
    sourceset:
      - "src/**"
    extra_inputs:
      - "*.yaml"
    smoke:
      command: "true"
`)
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "seed extra_inputs yaml glob")

		res1, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
		if err != nil || !res1.Applied {
			t.Fatalf("apply 1 failed: res=%+v err=%v", res1, err)
		}
		res2, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
		if err != nil || !res2.Noop || res2.Applied {
			t.Fatalf("apply 2 expected noop without capturing .mdf/config.yaml: res=%+v err=%v", res2, err)
		}
		cfg, err := config.LoadRepoConfig(repo)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(cfg.Modules["app"].ExtraInputs, ","); got != ".mdf/manifest.yaml,.mdf/modules.yaml,ops/settings.yaml" {
			t.Fatalf("extra_inputs = %q, want %q (must exclude migration-generated .mdf/config.yaml)", got, ".mdf/manifest.yaml,.mdf/modules.yaml,ops/settings.yaml")
		}
		// Manual edit protection must remain intact (#103: error + zero write + same-site recovery).
		origCfg := readFileStr(t, repo, ".mdf/config.yaml")
		writeFile(t, repo, ".mdf/config.yaml", origCfg+"# manual edit\n")
		snap := testutil.SnapshotDir(t, repo)
		_, err = Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
		testutil.AssertErrCode(t, err, dist.ErrAlreadyInitialized)
		testutil.AssertRepoUnchanged(t, repo, snap)
		writeFile(t, repo, ".mdf/config.yaml", origCfg)
		rec, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
		if err != nil || !rec.Noop || rec.Applied {
			t.Fatalf("restored config rerun expected noop: res=%+v err=%v", rec, err)
		}
	})

	t.Run("generated_source_actionable_reasons", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGit(t, repo, "branch", "-M", "master")
		writeFile(t, repo, "src/app.go", "package app\n")
		writeFile(t, repo, "schema/existing.json", "{\"ok\":true}\n")
		writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"src/app.go\"\n---\n# Overview\nSee [Missing](missing_gen.md) and [Tracks](tracks_gen.md).\n")
		writeFile(t, repo, "docs/system/missing_gen.md", "---\ntitle: Missing\ngenerated:\n  source: \"schema/missing.json\"\n  generator: \"gen.sh\"\n---\n# Missing\n")
		writeFile(t, repo, "docs/system/tracks_gen.md", "---\ntitle: Tracks\ngenerated:\n  source: \"schema/existing.json\"\n  generator: \"gen.sh\"\ntracks:\n  - \"src/app.go\"\n---\n# Tracks\n")
		writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: master}\nimplementation_roots:\n  - src/**\n")
		writeFile(t, repo, ".mdf/modules.yaml", `modules:
  app:
    sourceset:
      - "src/**"
    contracts:
      - "schema/existing.json"
    smoke:
      command: "true"
`)
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "seed generated source missing vs missing tracks")

		plan, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
		if err != nil {
			t.Fatalf("plan failed: %v", err)
		}
		missDiff, ok := hasDiffContaining(plan.AdaptationDiffs, "generated.source (docs/system/missing_gen.md)", "needs_adaptation", "missing")
		if !ok {
			t.Fatalf("missing generated.source missing-file diff: %+v", plan.AdaptationDiffs)
		}
		if strings.Contains(missDiff.Diff, "to contracts:") {
			t.Fatalf("missing generated.source must NOT suggest adding missing file to contracts: %+v", missDiff)
		}
		trDiff, ok := hasDiffContaining(plan.AdaptationDiffs, "generated.source (docs/system/tracks_gen.md)", "needs_adaptation", "tracks:")
		if !ok {
			t.Fatalf("missing generated.source existing-contract missing-tracks diff: %+v", plan.AdaptationDiffs)
		}
		if strings.Contains(trDiff.Diff, "to contracts:") {
			t.Fatalf("already-contract generated.source must NOT suggest re-adding to contracts: %+v", trDiff)
		}
	})

	t.Run("review2_ops_isolated_extra_input", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGit(t, repo, "branch", "-M", "master")
		writeFile(t, repo, "src/app.go", "package app\n")
		writeFile(t, repo, "ops/ci.sh", "#!/bin/sh\necho ok\n")
		writeFile(t, repo, "ops/AGENTS.md", "# Ops rules\n")
		writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"src/app.go\"\n---\n# Overview\n")
		writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: master}\nimplementation_roots:\n  - src/**\n")
		writeFile(t, repo, ".mdf/modules.yaml", `modules:
  app:
    sourceset:
      - "src/**"
    extra_inputs:
      - "ops/*"
    smoke:
      command: "true"
`)
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "seed ops with AGENTS.md")

		res, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
		if err != nil || !res.Applied {
			t.Fatalf("apply failed: res=%+v err=%v", res, err)
		}
		cfg, err := config.LoadRepoConfig(repo)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(cfg.Modules["app"].ExtraInputs, ","); got != "ops,ops/AGENTS.md" {
			t.Fatalf("extra_inputs = %q, want %q", got, "ops,ops/AGENTS.md")
		}
	})

	t.Run("review2_contract_colliding_char_class", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGit(t, repo, "branch", "-M", "master")
		writeFile(t, repo, "src/app.go", "package app\n")
		writeFile(t, repo, "api/[id].proto", "syntax = \"proto3\";\n")
		writeFile(t, repo, "api/i.proto", "syntax = \"proto3\";\n")
		writeFile(t, repo, "api/d.proto", "syntax = \"proto3\";\n")
		writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"src/app.go\"\n  - \"api/i.proto\"\n  - \"api/d.proto\"\n---\n# Overview\n")
		writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: master}\nimplementation_roots:\n  - src/**\n")
		writeFile(t, repo, ".mdf/modules.yaml", `modules:
  app:
    sourceset:
      - "src/**"
    contracts:
      - "api/[id].proto"
    smoke:
      command: "true"
`)
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "seed colliding bracket contract filename")

		res, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
		if err != nil || !res.Applied {
			t.Fatalf("apply failed: res=%+v err=%v", res, err)
		}
		cfg, err := config.LoadRepoConfig(repo)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(cfg.Contracts, ","); got != "api/d.proto,api/i.proto" {
			t.Fatalf("cfg.Contracts = %q, want %q (must not short-circuit to literal [id].proto)", got, "api/d.proto,api/i.proto")
		}
	})

	t.Run("review2_external_contract_pruned_and_independent_doc", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGit(t, repo, "branch", "-M", "master")
		writeFile(t, repo, "src/core/core.go", "package core\n")
		writeFile(t, repo, "src/app/app.go", "package app\n")
		writeFile(t, repo, "src/web/web.go", "package web\n")
		writeFile(t, repo, "schema/x.json", "{\"v\":1}\n")
		writeFile(t, repo, "schema/shared.json", "{\"v\":1}\n")
		writeFile(t, repo, "docs/system/core/overview.md", "---\ntitle: Core\nevidence:\n  - \"src/core/core.go\"\n  - \"schema/x.json\"\n---\n# Core\n")
		writeFile(t, repo, "docs/system/app/overview.md", "---\ntitle: App\nevidence:\n  - \"src/app/app.go\"\n  - \"schema/x.json\"\n---\n# App\n")
		writeFile(t, repo, "docs/system/web/overview.md", "---\ntitle: Web\nevidence:\n  - \"src/web/web.go\"\n---\n# Web\n")
		writeFile(t, repo, "docs/system/shared_ref.md", "---\ntitle: Shared\nevidence:\n  - \"schema/shared.json\"\n---\n# Shared\n")
		writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\n---\n# Overview\nSee [Core](core/overview.md), [App](app/overview.md), [Web](web/overview.md), and [Shared](shared_ref.md).\n")
		writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: master}\nimplementation_roots:\n  - src/**\n")
		writeFile(t, repo, ".mdf/modules.yaml", `modules:
  core:
    sourceset:
      - "src/core/**"
    smoke:
      command: "true"
  app:
    sourceset:
      - "src/app/**"
    depends_on:
      - core
    contracts:
      - "schema/x.json"
      - "schema/shared.json"
    smoke:
      command: "true"
  web:
    sourceset:
      - "src/web/**"
    depends_on:
      - app
    smoke:
      command: "true"
`)
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "seed pruned external contract and independent fact doc")

		plan, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
		if err != nil {
			t.Fatalf("plan failed: %v", err)
		}
		if _, ok := hasDiffContaining(plan.AdaptationDiffs, "modules.app.contracts", "needs_adaptation", "schema/x.json", "core", "pruned"); !ok {
			t.Fatalf("missing pruned external contract warning for schema/x.json: %+v", plan.AdaptationDiffs)
		}
		sharedDiff, ok := hasDiffContaining(plan.AdaptationDiffs, "modules.app.contracts", "needs_adaptation", "schema/shared.json", "shared_ref.md")
		if !ok {
			t.Fatalf("missing independent fact doc diff for schema/shared.json: %+v", plan.AdaptationDiffs)
		}
		if strings.Contains(sharedDiff.Diff, "FA will report UNMAPPED_CONTRACT") {
			t.Fatalf("shared.json referenced by non-module fact doc must NOT claim FA reports UNMAPPED_CONTRACT: %+v", sharedDiff)
		}
	})

	t.Run("review2_generated_doc_with_other_tracks_and_other_doc_link", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGit(t, repo, "branch", "-M", "master")
		writeFile(t, repo, "src/app.go", "package app\n")
		writeFile(t, repo, "schema/x.json", "{\"v\":1}\n")
		writeFile(t, repo, "docs/system/gen.md", "---\ntitle: Gen\ngenerated:\n  source: \"schema/x.json\"\ntracks:\n  - \"src/app.go\"\n---\n# Gen\n")
		writeFile(t, repo, "docs/system/app.md", "---\ntitle: App\nevidence:\n  - \"src/app.go\"\n  - \"schema/x.json\"\n---\n# App\n")
		writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\n---\n# Overview\nSee [App](app.md) and [Gen](gen.md).\n")
		writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: master}\nimplementation_roots:\n  - src/**\n")
		writeFile(t, repo, ".mdf/modules.yaml", `modules:
  app:
    sourceset:
      - "src/**"
    smoke:
      command: "true"
`)
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "seed gen.md with other tracks and app.md linking same source")

		plan, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
		if err != nil {
			t.Fatalf("plan failed: %v", err)
		}
		if _, ok := hasDiffContaining(plan.AdaptationDiffs, "generated.source (docs/system/gen.md)", "needs_adaptation", "contracts:", "tracks:", "docs/system/gen.md"); !ok {
			t.Fatalf("generated.source advice must require both contracts: and adding source to gen.md tracks/link: %+v", plan.AdaptationDiffs)
		}
	})

	t.Run("review2_gitignore_generated_rerun_noop", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGit(t, repo, "branch", "-M", "master")
		writeFile(t, repo, "src/app.go", "package app\n")
		writeFile(t, repo, ".gitattributes", "* text=auto\n")
		writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"src/app.go\"\n---\n# Overview\n")
		writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: master}\nimplementation_roots:\n  - src/**\n")
		writeFile(t, repo, ".mdf/modules.yaml", `modules:
  app:
    sourceset:
      - "src/**"
    extra_inputs:
      - ".git*"
    smoke:
      command: "true"
`)
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "seed .gitattributes with extra_inputs .git*")

		res1, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
		if err != nil || !res1.Applied {
			t.Fatalf("apply 1 failed: res=%+v err=%v", res1, err)
		}
		res2, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
		if err != nil || !res2.Noop || res2.Applied {
			t.Fatalf("apply 2 expected noop without capturing auto-generated .gitignore: res=%+v err=%v", res2, err)
		}
		cfg, err := config.LoadRepoConfig(repo)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(cfg.Modules["app"].ExtraInputs, ","); got != ".gitattributes" {
			t.Fatalf("extra_inputs = %q, want %q", got, ".gitattributes")
		}
	})

	t.Run("review3_contract_non_translatable_class_no_widen", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGit(t, repo, "branch", "-M", "master")
		writeFile(t, repo, "src/app.go", "package app\n")
		writeFile(t, repo, "api/xy.proto", "syntax = \"proto3\";\n")
		writeFile(t, repo, "api/x/deep.proto", "syntax = \"proto3\";\n")
		writeFile(t, repo, "a.yaml", "k: 1\n")
		writeFile(t, repo, "cfg/a.yaml", "k: 2\n")
		writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"src/app.go\"\n---\n# Overview\n")
		writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: master}\nimplementation_roots:\n  - src/**\n")
		writeFile(t, repo, ".mdf/modules.yaml", `modules:
  app:
    sourceset:
      - "src/**"
    contracts:
      - "api/[^x]?*.proto"
      - "**/[^a].yaml"
    smoke:
      command: "true"
`)
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "seed literal caret contract classes")

		plan, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
		if err != nil {
			t.Fatalf("plan failed: %v", err)
		}
		if _, ok := hasDiffContaining(plan.AdaptationDiffs, "modules.app.contracts", "needs_adaptation", "api/[^x]?*.proto", "explicit"); !ok {
			t.Fatalf("expected non-translatable class disclosure for api/[^x]?*.proto: %+v", plan.AdaptationDiffs)
		}
		if _, ok := hasDiffContaining(plan.AdaptationDiffs, "modules.app.contracts", "needs_adaptation", "**/[^a].yaml", "explicit"); !ok {
			t.Fatalf("expected non-translatable class disclosure for **/[^a].yaml: %+v", plan.AdaptationDiffs)
		}
		res, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
		if err != nil || !res.Applied {
			t.Fatalf("apply failed: res=%+v err=%v", res, err)
		}
		cfg, err := config.LoadRepoConfig(repo)
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Contracts) != 0 {
			t.Fatalf("non-translatable Python class contracts must not widen or guess, got %v", cfg.Contracts)
		}
		if strings.Contains(strings.Join(plan.UnmappedItems, "\n"), "literal directory not expanded") {
			t.Fatalf("unmapped_items mislabeled non-translatable class as literal directory: %v", plan.UnmappedItems)
		}
	})

	t.Run("review4_contract_trailing_hyphen_class_degrades", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGit(t, repo, "branch", "-M", "master")
		writeFile(t, repo, "src/app.go", "package app\n")
		writeFile(t, repo, "api/a.proto", "syntax = \"proto3\";\n")
		writeFile(t, repo, "api/123.proto", "syntax = \"proto3\";\n")
		writeFile(t, repo, "api/-version.proto", "syntax = \"proto3\";\n")
		writeFile(t, repo, "api/sub/deep.proto", "syntax = \"proto3\";\n")
		writeFile(t, repo, "api/note.txt", "note\n")
		writeFile(t, repo, "api/control.json", "{\"ok\":true}\n")
		writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"src/app.go\"\n  - \"api/control.json\"\n---\n# Overview\n")
		writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: master}\nimplementation_roots:\n  - src/**\n")
		writeFile(t, repo, ".mdf/modules.yaml", `modules:
  app:
    sourceset:
      - "src/**"
    contracts:
      - "api/[a-zA-Z0-9_-]*.proto"
      - "api/[!0-9-]*.proto"
      - "api/control.json"
    smoke:
      command: "true"
`)
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "seed trailing hyphen contract classes")

		// Plan must NOT abort with ERR_CONFIG_INVALID; valid api/control.json stays mapped.
		snap := testutil.SnapshotDir(t, repo)
		plan, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
		if err != nil {
			t.Fatalf("plan failed on valid v3 trailing-hyphen contract class: %v", err)
		}
		testutil.AssertRepoUnchanged(t, repo, snap)
		for _, pat := range []string{"api/[a-zA-Z0-9_-]*.proto", "api/[!0-9-]*.proto"} {
			if _, ok := hasDiffContaining(plan.AdaptationDiffs, "modules.app.contracts", "needs_adaptation", pat, "explicit"); !ok {
				t.Fatalf("missing needs_adaptation diff for %s: %+v", pat, plan.AdaptationDiffs)
			}
			um := strings.Join(plan.UnmappedItems, "\n")
			if !strings.Contains(um, "not expanded: "+pat) || strings.Contains(um, "literal directory not expanded: "+pat) {
				t.Fatalf("unmapped_items should neutrally say 'not expanded' for %s: %v", pat, plan.UnmappedItems)
			}
		}
		// Apply succeeds keeping valid api/control.json without widening contracts; 2nd run noop.
		res1, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
		if err != nil || !res1.Applied {
			t.Fatalf("apply 1 failed: res=%+v err=%v", res1, err)
		}
		cfg, err := config.LoadRepoConfig(repo)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(cfg.Contracts, ","); got != "api/control.json" {
			t.Fatalf("cfg.Contracts = %q, want %q", got, "api/control.json")
		}
		res2, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
		if err != nil || !res2.Noop || res2.Applied {
			t.Fatalf("apply 2 expected noop: res=%+v err=%v", res2, err)
		}

		// Path-safety negative (#103): escaping path still fails with ERR_CONFIG_INVALID and zero writes.
		origMod := readFileStr(t, repo, ".mdf/modules.yaml")
		writeFile(t, repo, ".mdf/modules.yaml", strings.Replace(origMod, `"api/control.json"`, `"../escape.proto"`, 1))
		snapBad := testutil.SnapshotDir(t, repo)
		_, err = Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
		testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
		testutil.AssertRepoUnchanged(t, repo, snapBad)
		writeFile(t, repo, ".mdf/modules.yaml", origMod)
		rec, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
		if err != nil || !rec.Noop || rec.Applied {
			t.Fatalf("recovery rerun expected noop: res=%+v err=%v", rec, err)
		}
	})

	t.Run("review3_dir_with_metachar_extra_inputs", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGit(t, repo, "branch", "-M", "master")
		writeFile(t, repo, "src/app.go", "package app\n")
		writeFile(t, repo, "docs/routes/i/rules.txt", "i\n")
		writeFile(t, repo, "docs/routes/d/rules.txt", "d\n")
		writeFile(t, repo, "docs/routes/[id]/rules.txt", "lit\n")
		writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"src/app.go\"\n---\n# Overview\n")
		writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: master}\nimplementation_roots:\n  - src/**\n")
		writeFile(t, repo, ".mdf/modules.yaml", `modules:
  app:
    sourceset:
      - "src/**"
    extra_inputs:
      - "docs/routes/[id]/*"
    smoke:
      command: "true"
`)
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "seed dir with bracket metacharacter")

		res, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
		if err != nil || !res.Applied {
			t.Fatalf("apply failed: res=%+v err=%v", res, err)
		}
		cfg, err := config.LoadRepoConfig(repo)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(cfg.Modules["app"].ExtraInputs, ","); got != "docs/routes/d/rules.txt,docs/routes/i/rules.txt" {
			t.Fatalf("extra_inputs = %q, want %q", got, "docs/routes/d/rules.txt,docs/routes/i/rules.txt")
		}
	})

	t.Run("review3_empty_and_partial_gitignore_rerun_noop", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			body        string
			scope       string // "daily" | "module_release" | "repo_release"
			wantDiffKey string
		}{
			{name: "empty", body: "", scope: "daily", wantDiffKey: "modules.app.extra_inputs"},
			{name: "partial_managed", body: "/.mdf/tmp/\n", scope: "daily", wantDiffKey: "modules.app.extra_inputs"},
			{name: "module_release_empty", body: "", scope: "module_release", wantDiffKey: "modules.app.release.extra_inputs"},
			{name: "module_release_partial_managed", body: "/.mdf/tmp/\n", scope: "module_release", wantDiffKey: "modules.app.release.extra_inputs"},
			{name: "repo_release_empty", body: "", scope: "repo_release", wantDiffKey: "verification.release.extra_inputs"},
			{name: "repo_release_partial_managed", body: "/.mdf/tmp/\n", scope: "repo_release", wantDiffKey: "verification.release.extra_inputs"},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				repo := testutil.InitTempGitRepo(t)
				runGit(t, repo, "branch", "-M", "master")
				writeFile(t, repo, "src/app.go", "package app\n")
				writeFile(t, repo, ".gitattributes", "* text=auto\n")
				writeFile(t, repo, ".gitignore", tc.body)
				writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"src/app.go\"\n---\n# Overview\n")
				writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: master}\nimplementation_roots:\n  - src/**\n")
				modsYAML := `modules:
  app:
    sourceset:
      - "src/**"
    extra_inputs:
      - ".git*"
    smoke:
      command: "true"
`
				switch tc.scope {
				case "module_release":
					modsYAML = `modules:
  app:
    sourceset:
      - "src/**"
    smoke:
      command: "true"
    release:
      command: "true"
      extra_inputs:
        - ".git*"
`
				case "repo_release":
					modsYAML = `verification:
  release:
    command: "true"
    extra_inputs:
      - ".git*"
modules:
  app:
    sourceset:
      - "src/**"
    smoke:
      command: "true"
`
				}
				writeFile(t, repo, ".mdf/modules.yaml", modsYAML)
				runGit(t, repo, "add", ".")
				runGit(t, repo, "commit", "-m", "seed "+tc.name+" gitignore")

				res1, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
				if err != nil || !res1.Applied {
					t.Fatalf("apply 1 failed: res=%+v err=%v", res1, err)
				}
				res2, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
				if err != nil || !res2.Noop || res2.Applied {
					t.Fatalf("apply 2 expected noop for %s gitignore: res=%+v err=%v", tc.name, res2, err)
				}
				if _, ok := hasDiffContaining(res1.AdaptationDiffs, tc.wantDiffKey, "needs_adaptation", "maintain "+tc.wantDiffKey+" manually"); !ok {
					t.Fatalf("apply 1 expected adaptation hint referencing %q, got diffs=%+v", tc.wantDiffKey, res1.AdaptationDiffs)
				}
				cfg, err := config.LoadRepoConfig(repo)
				if err != nil {
					t.Fatal(err)
				}
				switch tc.scope {
				case "daily":
					if got := strings.Join(cfg.Modules["app"].ExtraInputs, ","); got != ".gitattributes,.gitignore" {
						t.Fatalf("extra_inputs = %q, want %q", got, ".gitattributes,.gitignore")
					}
				case "module_release":
					if len(cfg.Modules["app"].ExtraInputs) != 0 {
						t.Fatalf("module release extra_inputs leaked into daily: %+v", cfg.Modules["app"].ExtraInputs)
					}
					if cfg.Modules["app"].Release == nil || strings.Join(cfg.Modules["app"].Release.ExtraInputs, ",") != ".gitattributes,.gitignore" {
						t.Fatalf("modules.app.release.extra_inputs mismatch: %+v", cfg.Modules["app"].Release)
					}
				case "repo_release":
					if len(cfg.Modules["app"].ExtraInputs) != 0 {
						t.Fatalf("repo release extra_inputs leaked into daily: %+v", cfg.Modules["app"].ExtraInputs)
					}
					if cfg.Verification.Release == nil || strings.Join(cfg.Verification.Release.ExtraInputs, ",") != ".gitattributes,.gitignore" {
						t.Fatalf("verification.release.extra_inputs mismatch: %+v", cfg.Verification.Release)
					}
				}
				// Manual edit to .mdf/config.yaml on release cases must remain protected (no silent overwrite).
				if tc.scope != "daily" && tc.body == "" {
					writeFile(t, repo, ".mdf/config.yaml", "# manual edit\n"+readFileStr(t, repo, ".mdf/config.yaml"))
					snap := testutil.SnapshotDir(t, repo)
					_, mErr := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
					testutil.AssertErrCode(t, mErr, dist.ErrAlreadyInitialized)
					testutil.AssertRepoUnchanged(t, repo, snap)
				}
			})
		}
	})
}

func TestImportV3Issue175AllUnmatchedSourcesetPairedRecovery(t *testing.T) {
	t.Parallel()
	// #103 paired negative: module with zero matching sourceset fails with ERR_CONFIG_INVALID and zero writes.
	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "branch", "-M", "master")
	writeFile(t, repo, "src/app/a.py", "def a(): pass\n")
	writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"src/app/a.py\"\n---\n# Overview\n")
	writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: master}\nimplementation_roots:\n  - src/**\n")
	writeFile(t, repo, ".mdf/modules.yaml", "modules:\n  app:\n    sourceset:\n      - \"src/nope/*.py\"\n    smoke:\n      command: \"true\"\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "seed unmatched sourceset")

	snap := testutil.SnapshotDir(t, repo)
	_, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
	testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
	testutil.AssertRepoUnchanged(t, repo, snap)

	// Same-site paired recovery.
	writeFile(t, repo, ".mdf/modules.yaml", "modules:\n  app:\n    sourceset:\n      - \"src/app/*.py\"\n    smoke:\n      command: \"true\"\n")
	res, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
	if err != nil || !res.Applied {
		t.Fatalf("paired recovery failed: res=%+v err=%v", res, err)
	}
}

func TestImportV3Issue175GeneratedSourceReachabilityAndManifestDisclosure(t *testing.T) {
	t.Parallel()
	// T5 + T7:
	// - external generated.source (schema/x.json) injected into tracks but NOT auto-added to contracts -> flagged unreachable with options
	// - in-module excluded generated.source (src/app/types.pb.go) -> flagged unreachable
	// - manifest.logo and manifest.closeout.trivial_paths disclosed in unmapped_items & adaptation_diffs
	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "branch", "-M", "master")
	writeFile(t, repo, "src/app/app.go", "package app\n")
	writeFile(t, repo, "src/app/types.pb.go", "// Code generated by protoc-gen-go. DO NOT EDIT.\npackage app\n")
	writeFile(t, repo, "schema/x.json", "{\"ok\":true}\n")
	writeFile(t, repo, "docs/system/app.md", "---\ntitle: App\ngenerated:\n  source: \"schema/x.json\"\n  generator: \"scripts/gen.sh\"\n---\n# App\n")
	writeFile(t, repo, "docs/system/pb.md", "---\ntitle: PB\ngenerated:\n  source: \"src/app/types.pb.go\"\n  generator: \"scripts/pb.sh\"\n---\n# PB\n")
	writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"src/app/app.go\"\n---\n# Overview\nSee [App](app.md) and [PB](pb.md).\n")
	writeFile(t, repo, ".mdf/manifest.yaml", `schema_version: 3
logo: "🚀"
workflow:
  model: github-flow
  trunk: master
closeout:
  mode: pr
  trivial_paths:
    - "docs/**"
    - "*.md"
implementation_roots:
  - src/**
`)
	writeFile(t, repo, ".mdf/modules.yaml", `modules:
  app:
    sourceset:
      - "src/app/**"
    smoke:
      command: "true"
`)
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "seed generated.source + logo + trivial_paths")

	snap := testutil.SnapshotDir(t, repo)
	planRes, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
	if err != nil {
		t.Fatalf("plan failed: %v", err)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)

	// UnmappedItems & AdaptationDiffs must disclose both generated.source unreachable items + logo + trivial_paths.
	umJoined := strings.Join(planRes.UnmappedItems, "\n")
	for _, want := range []string{"manifest.logo", "manifest.closeout.trivial_paths", "schema/x.json", "src/app/types.pb.go"} {
		if !strings.Contains(umJoined, want) {
			t.Errorf("unmapped_items missing %q:\n%s", want, umJoined)
		}
	}
	if _, ok := hasDiffContaining(planRes.AdaptationDiffs, "manifest.logo", "needs_adaptation", "🚀"); !ok {
		t.Errorf("missing manifest.logo adaptation_diff: %+v", planRes.AdaptationDiffs)
	}
	if _, ok := hasDiffContaining(planRes.AdaptationDiffs, "manifest.closeout.trivial_paths", "needs_adaptation", "docs/**"); !ok {
		t.Errorf("missing manifest.closeout.trivial_paths adaptation_diff: %+v", planRes.AdaptationDiffs)
	}
	if _, ok := hasDiffContaining(planRes.AdaptationDiffs, "generated.source (docs/system/app.md)", "needs_adaptation", "schema/x.json", "contracts:"); !ok {
		t.Errorf("missing unreachable generated.source diff for schema/x.json: %+v", planRes.AdaptationDiffs)
	}
	if _, ok := hasDiffContaining(planRes.AdaptationDiffs, "generated.source (docs/system/pb.md)", "needs_adaptation", "src/app/types.pb.go", "contracts:"); !ok {
		t.Errorf("missing unreachable generated.source diff for src/app/types.pb.go: %+v", planRes.AdaptationDiffs)
	}

	// Apply succeeds, writes tracks, and does NOT auto-add schema/x.json or types.pb.go to contracts.
	applyRes, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
	if err != nil || !applyRes.Applied {
		t.Fatalf("apply failed: res=%+v err=%v", applyRes, err)
	}
	cfg, err := config.LoadRepoConfig(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Contracts) != 0 {
		t.Fatalf("must NOT auto-add generated.source to contracts, got %v", cfg.Contracts)
	}
	appDoc := readFileStr(t, repo, "docs/system/app.md")
	if !strings.Contains(appDoc, `tracks:`) || !strings.Contains(appDoc, `"schema/x.json"`) {
		t.Fatalf("expected tracks injection in docs/system/app.md, got:\n%s", appDoc)
	}
}

func TestImportV3Issue175BlockingVsPreexistingAndMdfEntryDeadLink(t *testing.T) {
	t.Parallel()
	// T6: legacy mdf_entry.py removal creates real dead_link in changes/1.0.0/CHANGE.md (blocking),
	// while docs/system/legacy.md -> missing.md is preexisting (non-blocking).
	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "branch", "-M", "master")
	writeFile(t, repo, "src/app/app.go", "package app\n")
	writeFile(t, repo, ".agents/skills/mdf/mdf_entry.py", "# legacy\n")
	writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"src/app/app.go\"\n---\n# Overview\nSee [legacy](legacy.md).\n")
	writeFile(t, repo, "docs/system/legacy.md", "---\ntitle: Legacy\nevidence:\n  - \"src/app/app.go\"\n---\n# Legacy\nBroken [old](missing.md).\n")
	writeFile(t, repo, "changes/1.0.0/CHANGE.md", "# Release 1.0.0\n\nSee [entry](../../.agents/skills/mdf/mdf_entry.py).\n")
	writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: master}\nimplementation_roots:\n  - src/**\n")
	writeFile(t, repo, ".mdf/modules.yaml", "modules:\n  app:\n    sourceset:\n      - \"src/app/**\"\n    smoke:\n      command: \"true\"\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "seed mdf_entry dead link + preexisting dead link")

	snap := testutil.SnapshotDir(t, repo)
	planRes, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
	if err != nil {
		t.Fatalf("plan failed: %v", err)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)

	if planRes.CheckFullReady || len(planRes.CheckFindings) != 2 {
		t.Fatalf("expected 2 findings (1 blocking + 1 preexisting), got ready=%v findings=%+v", planRes.CheckFullReady, planRes.CheckFindings)
	}
	warnJoined := strings.Join(planRes.Warnings, "\n")
	if !strings.Contains(warnJoined, "[blocking]") || !strings.Contains(warnJoined, "changes/1.0.0/CHANGE.md") || !strings.Contains(warnJoined, "mdf_entry.py") {
		t.Fatalf("plan warnings missing [blocking] hint for CHANGE.md mdf_entry.py:\n%s", warnJoined)
	}
	if !strings.Contains(warnJoined, "[preexisting]") || !strings.Contains(warnJoined, "docs/system/legacy.md") {
		t.Fatalf("plan warnings missing [preexisting] classification for legacy.md:\n%s", warnJoined)
	}

	// #103 negative: apply refuses with ERR_CHECK_FAILED, fix hint, retry command, and zero mutation.
	_, err = Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
	testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
	testutil.AssertRepoUnchanged(t, repo, snap)
	errMsg := err.Error()
	if !strings.Contains(errMsg, "[dead_link] changes/1.0.0/CHANGE.md:") || !strings.Contains(errMsg, "inline code") || !strings.Contains(errMsg, "init --from-v3 --apply --unpinned") {
		t.Fatalf("apply blocking error missing fix/retry guidance:\n%s", errMsg)
	}

	// Paired recovery: convert archive link to inline code, apply succeeds (non-blocking preexisting remains), 2nd run is noop.
	writeFile(t, repo, "changes/1.0.0/CHANGE.md", "# Release 1.0.0\n\nSee `.agents/skills/mdf/mdf_entry.py`.\n")
	res1, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
	if err != nil || !res1.Applied || res1.CheckFullReady || len(res1.CheckFindings) != 1 || res1.CheckFindings[0].Path != "docs/system/legacy.md" {
		t.Fatalf("apply recovery unexpected: err=%v res=%+v", err, res1)
	}
	if len(res1.RemovedFiles) != 1 || res1.RemovedFiles[0] != ".agents/skills/mdf/mdf_entry.py" {
		t.Fatalf("expected mdf_entry.py removed, got %v", res1.RemovedFiles)
	}
	res2, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
	if err != nil || !res2.Noop || res2.Applied || len(res2.WrittenFiles) != 0 || len(res2.RemovedFiles) != 0 {
		t.Fatalf("2nd run expected noop, got err=%v res=%+v", err, res2)
	}
}

// TestIssue195ContractOwnershipMatchesFA reproduces and verifies #195:
// app depends_on core, core.md references app.md, and app.md is a literal contract.
// FA classifies app.md via Tier 2 (DocModules["app.md"] = ["app"]).
// Old path_match mixed DocModules[f] and SourceExactDocs[f]'s DocModules[d], causing:
// - false positive pruning warning when app declares app.md;
// - false negative (silent) when core declares app.md.
func TestIssue195ContractOwnershipMatchesFA(t *testing.T) {
	t.Parallel()

	seedRepo := func(t *testing.T, ownerDecl string) string {
		t.Helper()
		repo := testutil.InitTempGitRepo(t)
		runGit(t, repo, "branch", "-M", "master")
		writeFile(t, repo, "src/core/core.go", "package core\n")
		writeFile(t, repo, "src/app/app.go", "package app\n")
		writeFile(t, repo, "docs/system/app.md", "---\ntitle: App\nevidence:\n  - \"src/app/app.go\"\n---\n# App\n")
		writeFile(t, repo, "docs/system/core.md", "---\ntitle: Core\nevidence:\n  - \"src/core/core.go\"\n---\n# Core\nSee [App](app.md).\n")
		writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\n---\n# Overview\nSee [Core](core.md) and [App](app.md).\n")
		writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: master}\nimplementation_roots:\n  - src/**\n")
		coreContracts := ""
		appContracts := ""
		if ownerDecl == "core" {
			coreContracts = "    contracts:\n      - \"docs/system/app.md\"\n"
		} else {
			appContracts = "    contracts:\n      - \"docs/system/app.md\"\n"
		}
		writeFile(t, repo, ".mdf/modules.yaml", "modules:\n  core:\n    sourceset:\n      - \"src/core/**\"\n"+coreContracts+"    smoke:\n      command: \"true\"\n  app:\n    sourceset:\n      - \"src/app/**\"\n    depends_on:\n      - core\n"+appContracts+"    smoke:\n      command: \"true\"\n")
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "seed literal fact-doc contract "+ownerDecl)
		return repo
	}

	assertContractTier := func(t *testing.T, repo, contractPath string, wantTier int, wantOwners []string) *factindex.Index {
		t.Helper()
		repoInfo, err := gitprobe.DiscoverRepo(repo)
		if err != nil {
			t.Fatalf("discover repo: %v", err)
		}
		probe, err := gitprobe.Probe(repoInfo, gitprobe.Options{TargetRef: "master"})
		if err != nil {
			t.Fatalf("probe repo: %v", err)
		}
		an, err := analyzeV3Repo(repoInfo, Options{RepoRoot: repo, Plan: true, Unpinned: true}, gitprobe.ExecGitRunner{})
		if err != nil {
			t.Fatalf("analyze v3 repo: %v", err)
		}
		idx, err := factindex.Build(an.TargetCfg, probe.W, factindex.FSBlobReader(repo, probe.W))
		if err != nil {
			t.Fatalf("build factindex: %v", err)
		}
		owners, tier := fact.ContractModules(contractPath, an.TargetCfg, idx, fact.BuildReachability(an.TargetCfg.Modules))
		if tier != wantTier || strings.Join(owners, ",") != strings.Join(wantOwners, ",") {
			t.Fatalf("fact.ContractModules(%q) = (owners=%v, tier=%d), want (owners=%v, tier=%d)", contractPath, owners, tier, wantOwners, wantTier)
		}
		return idx
	}

	t.Run("declared_by_app_no_false_positive_pruning", func(t *testing.T) {
		t.Parallel()
		repo := seedRepo(t, "app")
		idx := assertContractTier(t, repo, "docs/system/app.md", 2, []string{"app"})
		exactDocs := strings.Join(idx.SourceExactDocs["docs/system/app.md"], ",")
		if !strings.Contains(exactDocs, "docs/system/core.md") {
			t.Fatalf("expected core.md in SourceExactDocs[docs/system/app.md], got %q", exactDocs)
		}
		plan, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
		if err != nil {
			t.Fatalf("plan failed: %v", err)
		}
		for _, d := range plan.AdaptationDiffs {
			if strings.Contains(d.SourceKey, "modules.app.contracts") && strings.Contains(d.Original, "docs/system/app.md") {
				t.Fatalf("unexpected false-positive ownership diff when app declares its own Tier-2 doc contract: %+v", d)
			}
		}
	})

	t.Run("declared_by_core_reports_owned_by_app", func(t *testing.T) {
		t.Parallel()
		repo := seedRepo(t, "core")
		assertContractTier(t, repo, "docs/system/app.md", 2, []string{"app"})
		plan, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
		if err != nil {
			t.Fatalf("plan failed: %v", err)
		}
		if _, ok := hasDiffContaining(plan.AdaptationDiffs, "modules.core.contracts", "needs_adaptation", "docs/system/app.md", `owned by module "app"`); !ok {
			t.Fatalf("missing ownership mismatch diff when core declares app's Tier-2 doc contract (false negative): %+v", plan.AdaptationDiffs)
		}
	})

	t.Run("root_module_tier3_matches_fa", func(t *testing.T) {
		t.Parallel()
		repo := testutil.InitTempGitRepo(t)
		runGit(t, repo, "branch", "-M", "master")
		writeFile(t, repo, "root.go", "package root\n")
		writeFile(t, repo, "src/app/app.go", "package app\n")
		writeFile(t, repo, "docs/notes/root_shared.md", "# Shared Contract\n")
		writeFile(t, repo, "docs/system/root.md", "---\ntitle: Root\nevidence:\n  - \"root.go\"\n---\n# Root\n")
		writeFile(t, repo, "docs/system/app.md", "---\ntitle: App\nevidence:\n  - \"src/app/app.go\"\n---\n# App\n")
		writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\n---\n# Overview\nSee [Root](root.md) and [App](app.md).\n")
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "seed root tier3 contract")

		repoInfo, err := gitprobe.DiscoverRepo(repo)
		if err != nil {
			t.Fatalf("discover repo: %v", err)
		}
		probe, err := gitprobe.Probe(repoInfo, gitprobe.Options{TargetRef: "master"})
		if err != nil {
			t.Fatalf("probe repo: %v", err)
		}
		cfg := config.RepoConfig{
			Trunk:       "master",
			SourceRoots: []string{"."},
			FactRoots:   []string{"docs/system"},
			Contracts:   []string{"docs/notes/root_shared.md"},
			Modules: map[string]config.ModuleConfig{
				"root": {Path: ".", Docs: []string{"docs/system/root.md"}},
				"app":  {Path: "src/app", Docs: []string{"docs/system/app.md"}},
			},
		}
		idx, err := factindex.Build(cfg, probe.W, factindex.FSBlobReader(repo, probe.W))
		if err != nil {
			t.Fatalf("build factindex: %v", err)
		}
		owners, tier := fact.ContractModules("docs/notes/root_shared.md", cfg, idx, fact.BuildReachability(cfg.Modules))
		if tier != 3 || strings.Join(owners, ",") != "root" {
			t.Fatalf("fact.ContractModules(root_shared.md) = (owners=%v, tier=%d), want (owners=[root], tier=3)", owners, tier)
		}
		an := &v3Analysis{
			PathRecords: []v3PathRecord{
				{SourceKey: "modules.root.contracts", Field: "contracts", Module: "root", Pattern: "docs/notes/root_shared.md", PatternKind: "literal", V3StrictMatched: []string{"docs/notes/root_shared.md"}, MappedPaths: []string{"docs/notes/root_shared.md"}},
				{SourceKey: "modules.app.contracts", Field: "contracts", Module: "app", Pattern: "docs/notes/root_shared.md", PatternKind: "literal", V3StrictMatched: []string{"docs/notes/root_shared.md"}, MappedPaths: []string{"docs/notes/root_shared.md"}},
			},
		}
		diffs, _, _ := enrichWithCandidateIndex(an, cfg, probe.W, idx, nil, nil, nil)
		for _, d := range diffs {
			if strings.Contains(d.SourceKey, "modules.root.contracts") && strings.Contains(d.Original, "docs/notes/root_shared.md") {
				t.Fatalf("unexpected diff when root owns Tier-3 contract: %+v", d)
			}
		}
		if _, ok := hasDiffContaining(diffs, "modules.app.contracts", "needs_adaptation", "docs/notes/root_shared.md", `owned by module "root"`); !ok {
			t.Fatalf("missing Tier-3 ownership mismatch diff when app declares root-owned contract: %+v", diffs)
		}
	})
}
