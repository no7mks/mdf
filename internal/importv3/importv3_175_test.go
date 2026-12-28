package importv3

import (
	"context"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/check"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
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

	// Docs so modules are documented.
	writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"src/app/a.py\"\n  - \"src/app/deep/source.py\"\n  - \"shared/top.proto\"\n  - \"shared/sub/deep.proto\"\n---\n\n# Overview\n")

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
	planRes, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: false})
	if err != nil {
		t.Fatalf("plan failed: %v", err)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)

	// Unpinned plan so FollowupArgs/FollowupCommand are also populated.
	planUnpinned, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
	if err != nil {
		t.Fatalf("unpinned plan failed: %v", err)
	}
	if len(planUnpinned.FollowupArgs) == 0 || planUnpinned.FollowupCommand == "" {
		t.Fatalf("expected FollowupArgs/FollowupCommand in unpinned plan, got %+v", planUnpinned.FollowupArgs)
	}
	_ = planRes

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
	writeFile(t, repo, "src/app/new.py", "def new(): pass\n")
	ri, err := gitprobe.DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	pr, err := gitprobe.Probe(ri, gitprobe.Options{TargetRef: "master"})
	if err != nil {
		t.Fatal(err)
	}
	rep, _ := check.Run(check.Input{Mode: check.ModeFull, Config: cfg, TargetTree: pr.W, ReadBlob: factindex.FSBlobReader(repo, pr.W)})
	foundUnowned := false
	for _, f := range rep.Findings {
		if f.Rule == check.RuleUnownedSource && f.Path == "src/app/new.py" {
			foundUnowned = true
		}
	}
	if !foundUnowned {
		t.Fatalf("expected src/app/new.py to be unowned after snapshot apply, findings=%+v", rep.Findings)
	}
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
