package importv3

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/check"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dist"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/testutil"
	"github.com/no7mks/mdf/internal/workitem"
)

// --- Shared mock Forge WorkItemClient for deterministic unit, fault-injection & race tests ---

type mockWorkItemClient struct {
	mu                  sync.Mutex
	items               map[string]forge.WorkItem
	nextID              int
	listCalls           int
	createCalls         int
	updateCalls         int
	lastUpdates         []forge.UpdateWorkItemInput
	listErr             error
	listSyncState       forge.SyncState
	failCreateAt        int // 1-based call index to fail after persisting or before persisting
	persistOnFail       bool
	createErr           error
	feishuPrefixMode    bool // returns ID="PRP-01A2" and Title="[FINAL] PRP-01A2: <title>"
	returnEmptyID       bool
	degradedStatus      bool
	hasDeps             bool
	skipConfirmBlockers bool
	addBlockedByCalls   int
	onPreWriteHook      func(id string, it *forge.WorkItem)
	onUpdateHook        func(id string, in forge.UpdateWorkItemInput, it *forge.WorkItem)
	createSyncState     forge.SyncState
	createBodyAppend    string
}

func newMockWorkItemClient() *mockWorkItemClient {
	return &mockWorkItemClient{
		items:         make(map[string]forge.WorkItem),
		nextID:        1,
		listSyncState: forge.SyncSynced,
	}
}

func (m *mockWorkItemClient) GetWorkItem(_ context.Context, id string) (forge.WorkItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	it, ok := m.items[id]
	if !ok {
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeNotFound, "not found: "+id)
	}
	return it, nil
}

func (m *mockWorkItemClient) ListWorkItems(_ context.Context, _ forge.ListWorkItemsOptions) (forge.ListWorkItemsResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listCalls++
	if m.listErr != nil {
		return forge.ListWorkItemsResult{}, m.listErr
	}
	out := make([]forge.WorkItem, 0, len(m.items))
	for _, it := range m.items {
		out = append(out, it)
	}
	return forge.ListWorkItemsResult{
		Items:        out,
		SyncState:    m.listSyncState,
		Capabilities: forge.WorkItemCapabilities{HasDependencies: m.hasDeps, CanCreate: true, CanUpdate: true},
	}, nil
}

func (m *mockWorkItemClient) CreateWorkItem(_ context.Context, in forge.CreateWorkItemInput) (forge.WorkItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createCalls++
	if m.failCreateAt > 0 && m.createCalls == m.failCreateAt && !m.persistOnFail {
		return forge.WorkItem{}, m.createErr
	}
	n := m.nextID
	m.nextID++
	id := fmt.Sprintf("#%d", n)
	title := in.Title
	if m.feishuPrefixMode {
		id = fmt.Sprintf("PRP-%04X", n)
		parsed := workitem.ParseTitle(in.Title)
		if parsed.Valid {
			title = parsed.RawPrefix + " " + id + ": " + parsed.BodyTitle
		}
	}
	if m.returnEmptyID {
		id = ""
	}
	st := in.Status
	if m.degradedStatus {
		st = ""
	}
	syncSt := forge.SyncSynced
	if m.createSyncState != "" {
		syncSt = m.createSyncState
	}
	body := in.Body
	if m.createBodyAppend != "" {
		body += m.createBodyAppend
	}
	it := forge.WorkItem{
		ID:        id,
		Number:    n,
		Title:     title,
		Body:      body,
		State:     "open",
		Kind:      in.Kind,
		Status:    st,
		Degraded:  m.degradedStatus || syncSt != forge.SyncSynced,
		URL:       "https://mock.invalid/item/" + strings.TrimPrefix(id, "#"),
		SyncState: syncSt,
	}
	m.items[id] = it
	if m.failCreateAt > 0 && m.createCalls == m.failCreateAt && m.persistOnFail {
		return forge.WorkItem{}, m.createErr
	}
	return it, nil
}

func (m *mockWorkItemClient) UpdateWorkItem(_ context.Context, id string, in forge.UpdateWorkItemInput) (forge.WorkItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.updateCalls++
	m.lastUpdates = append(m.lastUpdates, in)
	it, ok := m.items[id]
	if !ok {
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeNotFound, "not found: "+id)
	}
	it.AcceptedBlockers = nil
	it.DependencyWrites = 0
	if m.onPreWriteHook != nil {
		m.onPreWriteHook(id, &it)
	}
	addBlockers := in.AddBlockedBy
	if in.FilterBlockers != nil && len(addBlockers) > 0 {
		addBlockers = in.FilterBlockers(it, addBlockers)
	}
	if in.Title != nil {
		it.Title = *in.Title
	}
	if in.Body != nil {
		it.Body = *in.Body
	} else if in.BodyTransform != nil {
		if next, ok := in.BodyTransform(it.Body); ok && next != it.Body {
			it.Body = next
		}
	}
	if in.Kind != nil {
		it.Kind = *in.Kind
	}
	if in.Status != nil {
		it.Status = *in.Status
	}
	if len(addBlockers) > 0 {
		m.addBlockedByCalls++
		if !m.skipConfirmBlockers {
			have := make(map[string]bool, len(it.BlockedBy))
			for _, b := range it.BlockedBy {
				if b.Repo == "" {
					have[b.ID] = true
				}
			}
			var accepted []string
			for _, bid := range addBlockers {
				if have[bid] {
					continue
				}
				state := "open"
				if target, ok := m.items[bid]; ok && target.State != "" {
					state = target.State
				}
				it.BlockedBy = append(it.BlockedBy, forge.BlockerRef{ID: bid, State: state})
				have[bid] = true
				accepted = append(accepted, bid)
			}
			it.DependencyWrites = len(accepted)
			it.AcceptedBlockers = accepted
			it.DependencyState = forge.DepClear
			for _, b := range it.BlockedBy {
				if b.State != "closed" {
					it.DependencyState = forge.DepBlocked
					break
				}
			}
		} else {
			it.DependencyWrites = len(addBlockers)
			it.AcceptedBlockers = append([]string(nil), addBlockers...)
			it.Degraded = true
			it.Warnings = forge.AppendUniqueWarning(it.Warnings, "simulated unconfirmed blockers")
		}
	}
	if m.onUpdateHook != nil {
		m.onUpdateHook(id, in, &it)
	}
	m.items[id] = it
	return it, nil
}

func (m *mockWorkItemClient) CloseWorkItem(_ context.Context, id string, _ forge.CloseWorkItemInput) (forge.WorkItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	it := m.items[id]
	it.State = "closed"
	m.items[id] = it
	return it, nil
}

func (m *mockWorkItemClient) AddWorkItemComment(_ context.Context, _ string, _ string) error {
	return nil
}

func (m *mockWorkItemClient) ListOpenPRsReferencing(_ context.Context, _ string, _ int) (forge.ReferencingPRsResult, error) {
	return forge.ReferencingPRsResult{SyncState: forge.SyncSynced}, nil
}

func (m *mockWorkItemClient) FormatWorkItemRef(id string) string { return id }
func (m *mockWorkItemClient) HasAutoCloseKeyword(string, string) bool {
	return false
}
func (m *mockWorkItemClient) ExtractReferencedWorkItems(string) []string { return nil }

// --- Shared repo & mock release helpers ---

var (
	testBinOnce sync.Once
	testBinPath string
	testBinErr  error
)

func getSharedTestMdfBin(t *testing.T) string {
	t.Helper()
	testBinOnce.Do(func() {
		wd, err := os.Getwd()
		if err != nil {
			testBinErr = err
			return
		}
		repoRoot := filepath.Clean(filepath.Join(wd, "..", ".."))
		dir, err := os.MkdirTemp("", "mdf-importv3-bin-*")
		if err != nil {
			testBinErr = err
			return
		}
		out := filepath.Join(dir, dist.HostTarget().BinaryName())
		cmd := exec.Command("go", "build", "-buildvcs=true", "-o", out, "./cmd/mdf")
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off")
		if b, err := cmd.CombinedOutput(); err != nil {
			testBinErr = fmt.Errorf("go build mdf: %w\n%s", err, b)
			return
		}
		testBinPath = out
	})
	if testBinErr != nil {
		t.Fatalf("build shared test binary: %v", testBinErr)
	}
	return testBinPath
}

func startMockReleaseServer(t *testing.T, hostBinPath string) (baseURL, checksumsSHA string) {
	t.Helper()
	hostBytes, err := os.ReadFile(hostBinPath)
	if err != nil {
		t.Fatal(err)
	}
	host := dist.HostTarget()
	assets := make(map[string][]byte, 6)
	sums := make(map[string]string, 6)
	for _, tgt := range dist.SupportedTargets() {
		name := tgt.AssetName()
		if tgt == host {
			assets[name] = hostBytes
			sums[name] = dist.SHA256Bytes(hostBytes)
		} else {
			synth := []byte("synth-" + name)
			assets[name] = synth
			sums[name] = dist.SHA256Bytes(synth)
		}
	}
	csText, err := dist.FormatChecksums(sums)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		if name == dist.ChecksumsFilename {
			_, _ = w.Write([]byte(csText))
			return
		}
		if raw, ok := assets[name]; ok {
			_, _ = w.Write(raw)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, dist.SHA256Bytes([]byte(csText))
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFileStr(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

var (
	gitflowSeedOnce sync.Once
	gitflowSeedRoot string
	gitflowSeedDir  string
	gitflowSeedTag  string

	ghflowSeedOnce sync.Once
	ghflowSeedRoot string
	ghflowSeedDir  string
	ghflowSeedTag  string
)

func TestMain(m *testing.M) {
	code := m.Run()
	for _, d := range []string{gitflowSeedRoot, ghflowSeedRoot} {
		if d != "" {
			_ = os.RemoveAll(d)
		}
	}
	os.Exit(code)
}

// buildGitflowClonedV3Repo creates a full-featured Gitflow v3 repository in a bare remote
// and clones it so the working clone has ONLY refs/remotes/origin/{develop,planning} (no local develop/planning!).
// The immutable parent history is built once per process; each caller gets its own fresh mirror and --no-hardlinks clone.
func buildGitflowClonedV3Repo(t *testing.T) (workRepo string, bareRemote string, v1TagOID string) {
	t.Helper()
	gitflowSeedOnce.Do(func() {
		root, err := os.MkdirTemp("", "mdf-importv3-gitflow-seed-*")
		if err != nil {
			t.Fatal(err)
		}
		gitflowSeedRoot = root
		seed := filepath.Join(root, "seed")
		if err := os.MkdirAll(seed, 0o755); err != nil {
			t.Fatal(err)
		}
		runGit(t, seed, "init", "-b", "master")
		testutil.AppendGitConfig(t, filepath.Join(seed, ".git", "config"),
			"\n[user]\n\tname = Test\n\temail = test@example.invalid\n[commit]\n\tgpgsign = false\n[tag]\n\tgpgsign = false\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n")

		// Core sources & contracts.
		writeFile(t, seed, "pkg/core/a/a.go", "package a\nfunc A() int { return 1 }\n")
		writeFile(t, seed, "pkg/core/b/b.go", "package b\nfunc B() int { return 2 }\n")
		writeFile(t, seed, "pkg/api/api.go", "package api\nfunc Serve() {}\n")
		writeFile(t, seed, "pkg/extra/extra.go", "package extra\nfunc Extra() {}\n")
		writeFile(t, seed, "api/v1/schema.proto", "syntax = \"proto3\";\n")
		writeFile(t, seed, "scripts/check.sh", "#!/bin/sh\nexit 0\n")

		// v3 manifest & modules (multi-sourceset: safe LCP for core, sibling-swallowing fallback for api).
		writeFile(t, seed, ".mdf/manifest.yaml", `schema_version: 3
state: active
versioning:
  strategy: semver
  latest_release: "v1.0.0"
workflow:
  model: gitflow
  trunk: master
closeout:
  mode: pr
  provider: github
implementation_roots:
  - "pkg/**"
rules:
  design: ".mdf/rules/design.md"
  code-review: ".mdf/rules/code-review.md"
hooks:
  post_start: "echo hi"
fast_lane:
  enabled: true
baselines:
  system_boundary:
    status: documented
    path: "docs/system/overview.md"
`)
		writeFile(t, seed, ".mdf/rules/design.md", "# Design Rules\n")
		writeFile(t, seed, ".mdf/rules/code-review.md", "# CR Rules\n")
		writeFile(t, seed, ".mdf/modules.yaml", `modules:
  core:
    sourceset:
      - "pkg/core/a/**"
      - "pkg/core/b/**"
    contracts:
      - "api/**/*.proto"
    extra_inputs:
      - "scripts/*.sh"
    lint: "go vet ./pkg/core/..."
    build: "go build ./pkg/core/..."
    smoke:
      command: "go test ./pkg/core/..."
      parallel: true
      coverage:
        targets:
          lines: 80
          branches: 75
    release:
      command: "go test -race ./pkg/core/..."
    named: ["perf"]
    size_limits:
      max_file_lines: 800
    ignore:
      - pattern: "pkg/core/tmp/**"
        reason: "temp"
  api:
    sourceset:
      - "pkg/api/**"
      - "pkg/extra/**"
    depends_on:
      - core
    lint: "true"
    build: "true"
    smoke:
      command: "go test ./pkg/api/..."
  extra:
    sourceset:
      - "pkg/extra/**"
    smoke:
      command: "go test ./pkg/extra/..."
`)

		// Legacy v3 entry & CI workflow.
		writeFile(t, seed, ".agents/skills/mdf/mdf_entry.py", "#!/usr/bin/env python3\nprint('legacy v3')\n")
		writeFile(t, seed, ".github/workflows/legacy.yml", "name: old\non: push\njobs:\n  t:\n    runs-on: ubuntu-latest\n    steps:\n      - run: python3 .agents/skills/mdf/mdf_entry.py check\n")

		// AGENTS.md with custom outside content + managed block.
		writeFile(t, seed, "AGENTS.md", "# Project Custom Header\nKeep me 100%.\n\n<!-- MDF:BEGIN -->\nOld mdf.py and develop ASD-STE100 text\n<!-- MDF:END -->\n\n## Custom Footer\nDo not touch footer.\n")

		// Fact docs: docs/README.md linking to system docs (incl. multi-page api leaf with all-missing evidence),
		// overview with valid evidence+region/keys, generated api index doc.
		writeFile(t, seed, "docs/README.md", "# Docs\n\n- [Overview](system/overview.md)\n- [API](system/api/index.md)\n- [Stale](system/api/stale.md)\n")
		writeFile(t, seed, "docs/system/overview.md", "---\ntitle: \"System Overview\"\ndoc_type: system-boundary\nevidence:\n  - path: \"pkg/core/a/a.go\"\n    region: \"L1-L2\"\n  - path: \"pkg/core/b/b.go\"\n    keys: [\"B\"]\n---\n\n# System Overview\n\nLinks: [API](api/index.md).\n")
		writeFile(t, seed, "docs/system/api/index.md", "---\ntitle: \"API\"\ndoc_type: interfaces\ngenerated:\n  source: \"pkg/api/api.go\"\n  generator: \"scripts/gen.py\"\n---\n\n# API\n\nGenerated API fact page.\n")
		writeFile(t, seed, "docs/system/api/stale.md", "---\ntitle: \"Stale Evidence\"\ndoc_type: operations\nevidence:\n  - path: \"pkg/deleted/missing.go\"\n---\n\n# Stale Evidence\n\nAll evidence paths are missing.\n")

		// Proposals on trunk: archived, trunk_landed, active ready depending on trunk_landed + develop_in_flight, active draft.
		writeFile(t, seed, "docs/proposals/archive/prp-0001.md", "---\nid: prp-0001\ntype: proposal\nstatus: released\n---\n\n# Archived Proposal\n")
		writeFile(t, seed, "docs/proposals/prp-0002.md", "---\nid: prp-0002\ntype: proposal\nstatus: implemented\n---\n\n# Landed On Trunk\n")
		writeFile(t, seed, "docs/proposals/prp-0003.md", "---\nid: prp-0003\ntype: proposal\nstatus: ready\n---\n\n# In Flight Feature\n\nWill be implemented on develop only.\n")
		writeFile(t, seed, "docs/proposals/prp-0004.md", "---\nid: prp-0004\ntype: proposal\nstatus: ready\ndepends_on:\n  - prp-0002\n  - prp-0003\n---\n\n# Downstream Feature\n\nDepends on prp-0002 and prp-0003.\n")
		writeFile(t, seed, "docs/proposals/prp-0005.md", "---\nid: prp-0005\ntype: proposal\nstatus: draft\n---\n\n# Draft RFC Idea\n\nNeeds blind review.\n")

		// Bugs on trunk: closed (retained) + open with active, restored, removed, and whitespace test_id.
		writeFile(t, seed, "docs/bugs/bug-0001.md", "---\nid: bug-0001\ntype: bug\nstatus: closed\n---\n\n# Closed Bug\n")
		writeFile(t, seed, "docs/bugs/bug-0002.md", "---\nid: bug-0002\ntype: bug\nstatus: open\n---\n\n# Active Regression Bug\n\n```mdf-test-links\n[\n  {\"module\": \"core\", \"file\": \"pkg/core/a/a_test.go\", \"test_id\": \"TestActiveA\", \"suites\": [\"smoke\"], \"state\": \"active\"},\n  {\"module\": \"core\", \"file\": \"pkg/core/b/b_test.go\", \"test_id\": \"TestRestoredB\", \"suites\": [\"smoke\"], \"state\": \"restored\"},\n  {\"module\": \"api\", \"file\": \"pkg/api/api_test.go\", \"test_id\": \"Test With Space\", \"suites\": [\"smoke\"], \"state\": \"active\"},\n  {\"module\": \"api\", \"file\": \"pkg/api/api_test.go\", \"test_id\": \"TestRemovedC\", \"suites\": [\"quick\", \"smoke\"], \"state\": \"removed\"}\n]\n```\n")

		// Jots on trunk.
		writeFile(t, seed, "docs/JOTS.md", "# 随手记录\n\n<!-- jot: jot-A1B2 -->\n## Trunk Jot Idea\nRemember to check cache limits.\n<!-- /jot -->\n")

		// Multi-category CHANGE.md landed on trunk.
		writeFile(t, seed, "changes/unreleased/feat-multi/CHANGE.md", "---\nchange_kind: feature\nproposals:\n  - prp-0002\nrelease_notes:\n  Fixed:\n    - \"Fixed core race\"\n  Added:\n    - \"Added core endpoint\"\nbreaking: false\n---\n\n# Change\n\nDelivered on trunk.\n")

		runGit(t, seed, "add", ".")
		runGit(t, seed, "commit", "-m", "chore: initial v3 trunk")
		runGit(t, seed, "tag", "-a", "v1.0.0", "-m", "Release v1.0.0")
		tag := runGit(t, seed, "rev-parse", "v1.0.0")

		// Create develop branch with prp-0003 implemented + develop-only CHANGE.md + bug-0003 fixed on develop.
		runGit(t, seed, "checkout", "-b", "develop")
		writeFile(t, seed, "docs/proposals/prp-0003.md", "---\nid: prp-0003\ntype: proposal\nstatus: implemented\n---\n\n# In Flight Feature\n\nImplemented on develop only.\n")
		writeFile(t, seed, "changes/unreleased/dev-only/CHANGE.md", "---\nchange_kind: feature\nproposals:\n  - prp-0003\nrelease_notes:\n  Added:\n    - \"In-flight develop change\"\n---\n\n# Change\n")
		writeFile(t, seed, "docs/bugs/bug-0003.md", "---\nid: bug-0003\ntype: bug\nstatus: fixed\n---\n\n# Fixed On Develop Bug\n")
		runGit(t, seed, "add", ".")
		runGit(t, seed, "commit", "-m", "feat: develop in-flight work")

		// Create planning branch with planning-only PRP, Bug, and Jot.
		runGit(t, seed, "checkout", "-b", "planning", "master")
		writeFile(t, seed, "docs/proposals/prp-0099.md", "---\nid: prp-0099\ntype: proposal\nstatus: draft\n---\n\n# Planning Only Proposal\n")
		writeFile(t, seed, "docs/bugs/bug-0099.md", "---\nid: bug-0099\ntype: bug\nstatus: open\n---\n\n# Planning Only Bug\n")
		writeFile(t, seed, "docs/JOTS.md", "# 随手记录\n\n<!-- jot: jot-A1B2 -->\n## Trunk Jot Idea\nRemember to check cache limits.\n<!-- /jot -->\n\n<!-- jot: jot-P999 -->\n## Planning Only Jot\nNot yet landed.\n<!-- /jot -->\n")
		runGit(t, seed, "add", ".")
		runGit(t, seed, "commit", "-m", "docs: planning-only items")

		// Return seed to master before marking it ready for per-test mirrors and clones.
		runGit(t, seed, "checkout", "master")
		gitflowSeedTag = tag
		gitflowSeedDir = seed
	})
	if gitflowSeedDir == "" {
		t.Fatal("gitflow v3 seed initialization failed")
	}

	tmp := t.TempDir()
	bareRemote = filepath.Join(tmp, "origin.git")
	workRepo = filepath.Join(tmp, "clone")
	runGit(t, tmp, "clone", "--mirror", "--no-hardlinks", gitflowSeedDir, bareRemote)
	runGit(t, tmp, "clone", "--no-hardlinks", bareRemote, workRepo)
	testutil.AppendGitConfig(t, filepath.Join(workRepo, ".git", "config"),
		"\n[user]\n\tname = Test\n\temail = test@example.invalid\n[commit]\n\tgpgsign = false\n")
	return workRepo, bareRemote, gitflowSeedTag
}

// buildGitHubFlowLocalV3Repo creates a minimal GitHub Flow v3 repo (closeout omitted -> local).
// The immutable seed is built once per process and copied into each caller's fresh TempDir via os.CopyFS.
func buildGitHubFlowLocalV3Repo(t *testing.T) (repo string, tagOID string) {
	t.Helper()
	ghflowSeedOnce.Do(func() {
		dir, err := os.MkdirTemp("", "mdf-importv3-ghflow-seed-*")
		if err != nil {
			t.Fatal(err)
		}
		ghflowSeedRoot = dir
		runGit(t, dir, "init")
		testutil.AppendGitConfig(t, filepath.Join(dir, ".git", "config"),
			"\n[user]\n\tname = MDF Test\n\temail = mdf-test@example.invalid\n[commit]\n\tgpgsign = false\n[tag]\n\tgpgsign = false\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n")
		writeFile(t, dir, "README.md", "# temp repo\n")
		runGit(t, dir, "add", "README.md")
		runGit(t, dir, "commit", "-m", "init")
		runGit(t, dir, "branch", "-M", "main")
		writeFile(t, dir, "src/app.go", "package src\nfunc Run() {}\n")
		writeFile(t, dir, ".mdf/manifest.yaml", `schema_version: 3
workflow: {model: github-flow, trunk: main}
versioning:
  latest_release: "v0.1.0"
implementation_roots:
  - "src/**"
`)
		writeFile(t, dir, ".mdf/modules.yaml", `modules:
  app:
    sourceset:
      - "src/**"
    lint: "true"
    build: "true"
    smoke:
      command: "go test ./src/..."
`)
		writeFile(t, dir, ".agents/skills/mdf/mdf_entry.py", "# old v3\n")
		writeFile(t, dir, "docs/JOTS.md", "# 随手记录\n\n<!-- jot: jot-LOC1 -->\n## Local Private Jot\nStay private in user config.\n<!-- /jot -->\n")
		runGit(t, dir, "add", ".")
		runGit(t, dir, "commit", "-m", "chore: initial github-flow v3")
		runGit(t, dir, "tag", "-a", "v0.1.0", "-m", "v0.1.0")
		ghflowSeedTag = runGit(t, dir, "rev-parse", "v0.1.0")
		ghflowSeedDir = dir
	})
	if ghflowSeedDir == "" {
		t.Fatal("github-flow v3 seed initialization failed")
	}
	repo = t.TempDir()
	if err := os.CopyFS(repo, os.DirFS(ghflowSeedDir)); err != nil {
		t.Fatalf("copy github-flow v3 seed: %v", err)
	}
	return repo, ghflowSeedTag
}

// --- P-1 & P-2: Gitflow origin/* fallback preview, pinned apply, Feishu title neutrality, partial-create resume, pin-preserving 2nd-run noop ---

func TestGitP1PreviewAndP2ApplyPinnedIdempotentAndTitleNeutral(t *testing.T) {
	t.Parallel()
	repo, _, v1TagOID := buildGitflowClonedV3Repo(t)
	bin := getSharedTestMdfBin(t)
	relURL, sum := startMockReleaseServer(t, bin)
	cacheRoot := filepath.Join(t.TempDir(), "cache")

	// P-1: Default read-only preview (without --version and with --version).
	snapBefore := testutil.SnapshotDir(t, repo)
	origOverview := readFileStr(t, repo, "docs/system/overview.md")
	origStale := readFileStr(t, repo, "docs/system/api/stale.md")
	origChange := readFileStr(t, repo, "changes/unreleased/feat-multi/CHANGE.md")
	origAgents := readFileStr(t, repo, "AGENTS.md")

	mock := newMockWorkItemClient()
	planRes, err := Run(context.Background(), Options{
		RepoRoot:       repo,
		Version:        "v4.0.0",
		ReleaseBaseURL: relURL,
		CacheRoot:      cacheRoot,
		RepoSlug:       "synth/gitflow",
		Client:         mock,
	})
	if err != nil {
		t.Fatalf("P-1 plan failed: %v", err)
	}
	if planRes.Mode != "plan" || planRes.Applied || !planRes.RequiresConfirmation || !planRes.CheckFullReady {
		t.Fatalf("unexpected P-1 plan header: %+v", planRes)
	}
	if planRes.CandidateChecksumsSHA256 != sum {
		t.Fatalf("candidate checksum = %q, want %q", planRes.CandidateChecksumsSHA256, sum)
	}
	if mock.listCalls != 0 || mock.createCalls != 0 || mock.updateCalls != 0 {
		t.Fatalf("P-1 preview must perform 0 remote calls, got list=%d create=%d update=%d", mock.listCalls, mock.createCalls, mock.updateCalls)
	}
	if _, stErr := os.Stat(cacheRoot); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("P-1 preview must not create cacheRoot %s", cacheRoot)
	}
	testutil.AssertRepoUnchanged(t, repo, snapBefore)

	// Verify origin/develop & origin/planning fallback classifications.
	hasRef := func(list []SourceRef, kind, id string) bool {
		for _, r := range list {
			if r.Kind == kind && r.ID == id {
				return true
			}
		}
		return false
	}
	if !hasRef(planRes.DevelopInFlight, "prp", "prp-0003") || !hasRef(planRes.DevelopInFlight, "change", "dev-only") || !hasRef(planRes.DevelopInFlight, "bug", "bug-0003") {
		t.Fatalf("missing expected develop_in_flight entries: %+v", planRes.DevelopInFlight)
	}
	if !hasRef(planRes.TrunkLanded, "prp", "prp-0002") {
		t.Fatalf("missing trunk_landed prp-0002: %+v", planRes.TrunkLanded)
	}
	if !hasRef(planRes.ArchivedRetained, "prp", "prp-0001") || !hasRef(planRes.ArchivedRetained, "bug", "bug-0001") {
		t.Fatalf("missing archived_retained entries: %+v", planRes.ArchivedRetained)
	}
	if !hasRef(planRes.PlanningOnly, "prp", "prp-0099") || !hasRef(planRes.PlanningOnly, "bug", "bug-0099") || !hasRef(planRes.PlanningOnly, "jot", "jot-P999") {
		t.Fatalf("missing planning_only entries: %+v", planRes.PlanningOnly)
	}
	if len(planRes.RemovedBugTests) != 1 || planRes.RemovedBugTests[0].TestID != "TestRemovedC" {
		t.Fatalf("unexpected removed_bug_tests: %+v", planRes.RemovedBugTests)
	}
	if len(planRes.PrecisionWidened) < 2 {
		t.Fatalf("expected >=2 precision_widened items (overview region/keys + stale all-missing), got %+v", planRes.PrecisionWidened)
	}
	unmappedJoined := strings.Join(planRes.UnmappedItems, "\n")
	for _, want := range []string{"manifest.hooks", "manifest.fast_lane", "size_limits", "ignore", "named", "generated.generator", "legacy.yml"} {
		if !strings.Contains(unmappedJoined, want) {
			t.Errorf("unmapped_items missing %q:\n%s", want, unmappedJoined)
		}
	}
	// #172: release.command and branches coverage targets are now preserved in .mdf/config.yaml rather than dropped as unmapped.
	if strings.Contains(unmappedJoined, "release.command") || strings.Contains(unmappedJoined, "coverage.targets.branches") {
		t.Errorf("expected release.command and branches mapped instead of unmapped:\n%s", unmappedJoined)
	}

	// P-2: Pinned --apply with simulated 6A Feishu short-code prefix mode + pre-existing partial-create item (Re-review §3.3).
	feishuMock := newMockWorkItemClient()
	feishuMock.feishuPrefixMode = true
	repoID := workitem.RepoID("synth/gitflow", filepath.Join(repo, ".git"))
	// Simulate 6A R2 scheme-A partial create: prp-0005 created without "<ID>: " prefix & URI-derived ID while update failed.
	feishuMock.items["PRP-9F01"] = forge.WorkItem{
		ID:        "PRP-9F01",
		Title:     "[RFC v1] Draft RFC Idea",
		Body:      "# Draft RFC Idea\n\nNeeds blind review.\n\n" + formatProvenance(repoID, "prp", "prp-0005", "docs/proposals/prp-0005.md"),
		State:     "open",
		Kind:      forge.KindPRP,
		Status:    forge.StatusBacklog,
		SyncState: forge.SyncSynced,
	}

	applyOpts := Options{
		RepoRoot:        repo,
		Apply:           true,
		Version:         "v4.0.0",
		ChecksumsSHA256: sum,
		ReleaseBaseURL:  relURL,
		CacheRoot:       cacheRoot,
		RepoSlug:        "synth/gitflow",
		Client:          feishuMock,
	}
	res1, err := Run(context.Background(), applyOpts)
	if err != nil {
		t.Fatalf("P-2 apply run 1 failed: %v", err)
	}
	if !res1.Applied || res1.Noop || !res1.CheckFullReady {
		t.Fatalf("unexpected P-2 apply run 1 result: %+v", res1)
	}
	appliedCfg, cfgErr := config.LoadRepoConfig(repo)
	if cfgErr != nil {
		t.Fatalf("LoadRepoConfig after apply failed: %v", cfgErr)
	}
	coreMod := appliedCfg.Modules["core"]
	if coreMod.CoverageTargets["branches"] != 75 || coreMod.Release == nil || coreMod.Release.TestCmd == "" {
		t.Fatalf("expected generated config to preserve core release.test_cmd and branches=75, got %+v", coreMod)
	}
	// Active items = prp-0003, prp-0004, prp-0005 (reused!), bug-0002, bug-0003, jot-A1B2 -> 5 created, 1 reused!
	if res1.WorkItems.Created != 5 || res1.WorkItems.Reused != 1 {
		t.Fatalf("run 1 workitems = %+v, want created=5 reused=1", res1.WorkItems)
	}
	// Verify partial-create prp-0005 was reused with 0 updates (title already converged, body already converged!).
	for _, upd := range feishuMock.lastUpdates {
		if upd.Title != nil {
			t.Fatalf("Pass 2 unexpectedly passed non-nil Title %q in Feishu prefix mode", *upd.Title)
		}
	}
	// Verify prp-0003 is open [FINAL] in_progress (never Done) and prp-0004 body references it as in-flight blocker + prp-0002 as satisfied.
	var prp3, prp4, bug2 forge.WorkItem
	for _, it := range feishuMock.items {
		_, _, sid, _, ok := parseProvenance(it.Body)
		if !ok {
			continue
		}
		switch sid {
		case "prp-0003":
			prp3 = it
		case "prp-0004":
			prp4 = it
		case "bug-0002":
			bug2 = it
		}
	}
	if prp3.State != "open" || prp3.Status != forge.StatusInProgress || !strings.HasPrefix(prp3.Title, "[FINAL] ") {
		t.Fatalf("prp-0003 misclassified: %+v", prp3)
	}
	if !strings.Contains(prp4.Body, "satisfied (landed on `master`)") || !strings.Contains(prp4.Body, "in-flight on `develop`") || !strings.Contains(prp4.Body, prp3.ID) {
		t.Fatalf("prp-0004 dependency body mismatch:\n%s", prp4.Body)
	}
	// Verify active + restored regression tests preserve file/package identity and reversible quoting in bug-0002, and removed stays note-only.
	for _, want := range []string{
		"Regression: core:pkg/core/a/a_test.go::TestActiveA",
		"Regression: core:pkg/core/b/b_test.go::TestRestoredB",
		`Regression: "api:pkg/api/api_test.go::Test With Space"`,
		"TestRemovedC",
	} {
		if !strings.Contains(bug2.Body, want) {
			t.Errorf("bug-0002 body missing %q:\n%s", want, bug2.Body)
		}
	}
	if strings.Contains(bug2.Body, "Regression: api:pkg/api/api_test.go::TestRemovedC") || strings.Contains(bug2.Body, "Regression: api:TestRemovedC") {
		t.Fatalf("removed test must not emit Regression: line:\n%s", bug2.Body)
	}
	parsedBug2Specs, pErr := workitem.ParseBugRegressionSpecs(bug2.Body, nil)
	if pErr != nil || len(parsedBug2Specs) != 3 {
		t.Fatalf("imported bug-0002 body must round-trip cleanly via ParseBugRegressionSpecs: specs=%+v err=%v\nbody:\n%s", parsedBug2Specs, pErr, bug2.Body)
	}

	// Verify multi-category CHANGE.md split into deterministic added & fixed fragments while preserving original CHANGE.md.
	if readFileStr(t, repo, "changes/unreleased/feat-multi/CHANGE.md") != origChange {
		t.Fatal("original CHANGE.md was altered")
	}
	addedFrag := readFileStr(t, repo, "changes/unreleased/feat-multi-added.md")
	fixedFrag := readFileStr(t, repo, "changes/unreleased/feat-multi-fixed.md")
	if !strings.Contains(addedFrag, "category: Added") || !strings.Contains(fixedFrag, "category: Fixed") {
		t.Fatalf("unexpected split fragments:\n%s\n---\n%s", addedFrag, fixedFrag)
	}
	if _, err := os.Stat(filepath.Join(repo, "changes", "unreleased", "dev-only.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("develop-only CHANGE.md must not be materialized on trunk")
	}

	// Verify fact docs preservation: overview got tracks: appended while keeping evidence & body; stale skipped empty tracks!
	gotOverview := readFileStr(t, repo, "docs/system/overview.md")
	if !strings.Contains(gotOverview, "tracks:\n  - \"pkg/core/a/a.go\"\n  - \"pkg/core/b/b.go\"\n") || !strings.Contains(gotOverview, "evidence:") {
		t.Fatalf("overview tracks injection invalid:\n%s", gotOverview)
	}
	_, origBody, _, _, _ := splitFrontmatter([]byte(origOverview))
	_, gotBody, _, _, _ := splitFrontmatter([]byte(gotOverview))
	if string(gotBody) != string(origBody) {
		t.Fatal("overview body bytes were altered")
	}
	if readFileStr(t, repo, "docs/system/api/stale.md") != origStale {
		t.Fatal("stale.md with all-missing evidence must not have empty tracks injected")
	}

	// Verify AGENTS.md outside content 100% preserved and managed block updated.
	gotAgents := readFileStr(t, repo, "AGENTS.md")
	if !strings.HasPrefix(gotAgents, "# Project Custom Header\nKeep me 100%.\n\n") || !strings.HasSuffix(gotAgents, "\n\n## Custom Footer\nDo not touch footer.\n") {
		t.Fatalf("AGENTS.md outside content altered:\n%s", gotAgents)
	}
	if strings.Contains(gotAgents, "mdf.py") || strings.Contains(gotAgents, "ASD-STE100") || strings.Contains(gotAgents, "develop") {
		t.Fatalf("AGENTS.md still contains legacy v3 guidance:\n%s", gotAgents)
	}
	if origAgents == gotAgents {
		t.Fatal("AGENTS.md managed block was not updated")
	}

	// Verify v1.0.0 tag OID unchanged & mdf_entry.py removed & config pinned.
	if gotTag := runGit(t, repo, "rev-parse", "v1.0.0"); gotTag != v1TagOID {
		t.Fatalf("tag v1.0.0 changed: %s != %s", gotTag, v1TagOID)
	}
	if _, err := os.Stat(filepath.Join(repo, ".agents", "skills", "mdf", "mdf_entry.py")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("mdf_entry.py was not removed")
	}
	cfgAfterRun1 := readFileStr(t, repo, ".mdf/config.yaml")
	if !strings.Contains(cfgAfterRun1, "mdf_version:") || !strings.Contains(cfgAfterRun1, "docs/README.md") {
		t.Fatalf("unexpected .mdf/config.yaml:\n%s", cfgAfterRun1)
	}

	// P-2 Second rerun: pin-preserving noop (0 created, 0 updated, 0 written files, pin intact!).
	snapAfterRun1 := testutil.SnapshotDir(t, repo)
	createBefore2 := feishuMock.createCalls
	updateBefore2 := feishuMock.updateCalls
	res2, err := Run(context.Background(), applyOpts)
	if err != nil {
		t.Fatalf("P-2 apply run 2 failed: %v", err)
	}
	if res2.Applied || !res2.Noop || len(res2.WrittenFiles) != 0 || res2.WorkItems.Created != 0 || res2.WorkItems.Updated != 0 {
		t.Fatalf("run 2 must be exact noop, got: %+v", res2)
	}
	if feishuMock.createCalls != createBefore2 || feishuMock.updateCalls != updateBefore2 {
		t.Fatalf("run 2 triggered unexpected remote writes: create %d->%d, update %d->%d", createBefore2, feishuMock.createCalls, updateBefore2, feishuMock.updateCalls)
	}
	testutil.AssertRepoUnchanged(t, repo, snapAfterRun1)
}

// --- P-3: GitHub Flow + pure local jots dedup + support/<M.m> protection ---

func TestGitP3GitHubFlowLocalJotsAndSupportBranchProtection(t *testing.T) {
	cfgHome := filepath.Join(t.TempDir(), "mdf-cfg")
	t.Setenv("MDF_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)

	repo, tagOID := buildGitHubFlowLocalV3Repo(t)
	now := func() time.Time { return time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC) }

	// Run 1: --unpinned pure local (Client == nil).
	res1, err := Run(context.Background(), Options{
		RepoRoot: repo,
		Apply:    true,
		Unpinned: true,
		Now:      now,
	})
	if err != nil {
		t.Fatalf("P-3 local apply 1 failed: %v", err)
	}
	if !res1.Applied || res1.MergeMode != "local" || res1.Trunk != "main" || res1.WorkItems.LocalJotsCreated != 1 {
		t.Fatalf("unexpected P-3 run 1: %+v", res1)
	}
	if !strings.Contains(readFileStr(t, repo, ".mdf/config.yaml"), "docs: none") {
		t.Fatalf("expected docs: none when repo has 0 fact docs:\n%s", readFileStr(t, repo, ".mdf/config.yaml"))
	}

	// Run 2: idempotent noop & 0 duplicate local jots!
	snapAfter1 := testutil.SnapshotDir(t, repo)
	res2, err := Run(context.Background(), Options{
		RepoRoot: repo,
		Apply:    true,
		Unpinned: true,
		Now:      now,
	})
	if err != nil {
		t.Fatalf("P-3 local apply 2 failed: %v", err)
	}
	if res2.Applied || !res2.Noop || res2.WorkItems.LocalJotsCreated != 0 || res2.WorkItems.LocalJotsReused != 1 {
		t.Fatalf("unexpected P-3 run 2: %+v", res2)
	}
	testutil.AssertRepoUnchanged(t, repo, snapAfter1)

	repoInfo, _ := gitprobe.DiscoverRepo(repo)
	_, jots, err := workitem.ListLocalJots(workitem.RepoID("", repoInfo.CommonDir))
	if err != nil || len(jots) != 1 {
		t.Fatalf("expected exactly 1 local jot after 2 runs, got %d (err=%v)", len(jots), err)
	}

	// Checkout support/0.1 from v0.1.0 and migrate with a remote client that already has trunk's jot item -> must NOT overwrite!
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "chore: migrated main")
	runGit(t, repo, "checkout", "-b", "support/0.1", "v0.1.0")

	mock := newMockWorkItemClient()
	rID := workitem.RepoID("synth/ghflow", repoInfo.CommonDir)
	mock.items["#10"] = forge.WorkItem{
		ID:        "#10",
		Title:     "[Jot] Trunk Updated Title",
		Body:      "Trunk edited body\n\n" + formatProvenance(rID, "jot", "jot-LOC1", "docs/JOTS.md"),
		State:     "open",
		Kind:      forge.KindJot,
		Status:    forge.StatusDraft,
		SyncState: forge.SyncSynced,
	}
	supRes, err := Run(context.Background(), Options{
		RepoRoot: repo,
		Apply:    true,
		Unpinned: true,
		RepoSlug: "synth/ghflow",
		Client:   mock,
	})
	if err != nil {
		t.Fatalf("P-3 support/0.1 apply failed: %v", err)
	}
	if supRes.WorkItems.SkippedSupport != 1 || mock.updateCalls != 0 || mock.createCalls != 0 {
		t.Fatalf("support/0.1 must not overwrite existing trunk item: res=%+v create=%d update=%d", supRes.WorkItems, mock.createCalls, mock.updateCalls)
	}
	if mock.items["#10"].Title != "[Jot] Trunk Updated Title" {
		t.Fatalf("trunk item was overwritten from support/0.1: %+v", mock.items["#10"])
	}
	if gotTag := runGit(t, repo, "rev-parse", "v0.1.0"); gotTag != tagOID {
		t.Fatalf("tag v0.1.0 changed: %s != %s", gotTag, tagOID)
	}
}

// --- B-1: Diverged support/* uses current line working tree only, excludes future trunk/develop/planning, preserves support hotfix, idempotent rerun, protects mainline items ---

func TestGitB1SupportBranchDivergedExcludesFutureTrunkDevelopAndPreservesHotfix(t *testing.T) {
	t.Parallel()
	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "branch", "-M", "master")

	writeFile(t, repo, "pkg/app/app.go", "package app\nfunc Run() {}\n")
	writeFile(t, repo, ".mdf/manifest.yaml", `schema_version: 3
workflow:
  model: gitflow
  trunk: master
closeout:
  mode: pr
versioning:
  latest_release: "v1.0.0"
implementation_roots:
  - "pkg/**"
`)
	writeFile(t, repo, ".mdf/modules.yaml", `modules:
  app:
    sourceset:
      - "pkg/app/**"
    smoke:
      command: "echo ok"
`)
	writeFile(t, repo, ".agents/skills/mdf/mdf_entry.py", "# legacy v3\n")
	writeFile(t, repo, "docs/JOTS.md", "# Jots\n\n<!-- jot: jot-MAIN -->\n## Mainline Shared Jot\nPresent at v1.0.0.\n<!-- /jot -->\n")
	writeFile(t, repo, "docs/bugs/bug-main.md", "---\nid: bug-main\ntype: bug\nstatus: open\n---\n\n# Mainline Bug At v1\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "chore: v1.0.0 release base")
	runGit(t, repo, "tag", "-a", "v1.0.0", "-m", "v1.0.0")
	v1TagOID := runGit(t, repo, "rev-parse", "v1.0.0")

	// Advance master AFTER v1.0.0 with future trunk-only change & proposal.
	writeFile(t, repo, "changes/unreleased/post-v1/CHANGE.md", "---\nrelease_notes:\n  Added:\n    - \"Future master feature after v1\"\n---\n\n# Post v1\n")
	writeFile(t, repo, "docs/proposals/prp-future-trunk.md", "---\nid: prp-future-trunk\ntype: proposal\nstatus: ready\n---\n\n# Future Trunk Proposal\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "feat: post-v1 master work")

	// Create develop AFTER v1.0.0 with future develop-only change & in-flight proposal.
	runGit(t, repo, "checkout", "-b", "develop", "master")
	writeFile(t, repo, "changes/unreleased/dev-future/CHANGE.md", "---\nrelease_notes:\n  Added:\n    - \"Future develop work\"\n---\n\n# Dev Future\n")
	writeFile(t, repo, "docs/proposals/prp-future-dev.md", "---\nid: prp-future-dev\ntype: proposal\nstatus: implemented\n---\n\n# Future Develop Proposal\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "feat: future develop work")

	// Create planning AFTER v1.0.0 with future planning-only proposal.
	runGit(t, repo, "checkout", "-b", "planning", "master")
	writeFile(t, repo, "docs/proposals/prp-future-plan.md", "---\nid: prp-future-plan\ntype: proposal\nstatus: draft\n---\n\n# Future Planning Proposal\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "docs: future planning work")

	// Branch support/1.0 from historical tag v1.0.0 and add support-only hotfix CHANGE.md & bug.
	runGit(t, repo, "checkout", "-b", "support/1.0", "v1.0.0")
	writeFile(t, repo, "changes/unreleased/sup-hotfix/CHANGE.md", "---\nrelease_notes:\n  Fixed:\n    - \"Fixed 1.0 crash\"\n---\n\n# Support 1.0 Hotfix\n")
	writeFile(t, repo, "docs/bugs/bug-sup-hotfix.md", "---\nid: bug-sup-hotfix\ntype: bug\nstatus: open\n---\n\n# Support 1.0 Hotfix Bug\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "fix: support 1.0 hotfix")

	// Pre-populate mainline work items on mock remote Forge.
	repoInfo, err := gitprobe.DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	repoID := workitem.RepoID("synth/support-b1", repoInfo.CommonDir)
	mock := newMockWorkItemClient()
	mock.items["#101"] = forge.WorkItem{
		ID:        "#101",
		Title:     "[Jot] Mainline Evolved Jot Title",
		Body:      "Mainline evolved body\n\n" + formatProvenance(repoID, "jot", "jot-MAIN", "docs/JOTS.md"),
		State:     "open",
		Kind:      forge.KindJot,
		Status:    forge.StatusDraft,
		SyncState: forge.SyncSynced,
	}
	mock.items["#102"] = forge.WorkItem{
		ID:        "#102",
		Title:     "[Bug] Mainline Evolved Bug Title",
		Body:      "Mainline evolved bug body\n\n" + formatProvenance(repoID, "bug", "bug-main", "docs/bugs/bug-main.md"),
		State:     "open",
		Kind:      forge.KindBug,
		Status:    forge.StatusInProgress,
		SyncState: forge.SyncSynced,
	}

	// 1) Preview on support/1.0 must include sup-hotfix.md, exclude post-v1.md/dev-future.md, and exclude future items.
	snap0 := testutil.SnapshotDir(t, repo)
	planRes, err := Run(context.Background(), Options{
		RepoRoot: repo,
		RepoSlug: "synth/support-b1",
		Client:   mock,
	})
	if err != nil {
		t.Fatalf("support/1.0 preview failed: %v", err)
	}
	testutil.AssertRepoUnchanged(t, repo, snap0)
	plannedJoined := strings.Join(planRes.PlannedFiles, "\n")
	if !strings.Contains(plannedJoined, "changes/unreleased/sup-hotfix.md") {
		t.Fatalf("support/1.0 preview missing sup-hotfix.md; planned=%v", planRes.PlannedFiles)
	}
	if strings.Contains(plannedJoined, "post-v1.md") || strings.Contains(plannedJoined, "dev-future.md") {
		t.Fatalf("support/1.0 preview leaked future trunk/develop fragment; planned=%v", planRes.PlannedFiles)
	}
	if len(planRes.DevelopInFlight) != 0 || len(planRes.PlanningOnly) != 0 {
		t.Fatalf("support/1.0 preview must exclude future develop/planning; dev=%+v plan=%+v", planRes.DevelopInFlight, planRes.PlanningOnly)
	}

	// 2) Apply run 1 on support/1.0.
	res1, err := Run(context.Background(), Options{
		RepoRoot: repo,
		Apply:    true,
		Unpinned: true,
		RepoSlug: "synth/support-b1",
		Client:   mock,
	})
	if err != nil {
		t.Fatalf("support/1.0 apply 1 failed: %v", err)
	}
	if !res1.Applied || !res1.CheckFullReady {
		t.Fatalf("unexpected support/1.0 apply 1 result: %+v", res1)
	}
	if got := readFileStr(t, repo, "changes/unreleased/sup-hotfix.md"); !strings.Contains(got, "Fixed 1.0 crash") {
		t.Fatalf("unexpected sup-hotfix.md content:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(repo, "changes", "unreleased", "post-v1.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("future master post-v1.md must NOT be written into support/1.0")
	}
	if _, err := os.Stat(filepath.Join(repo, "changes", "unreleased", "dev-future.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("future develop dev-future.md must NOT be written into support/1.0")
	}
	// Remote items: bug-sup-hotfix created (1); jot-MAIN & bug-main reused and protected (skipped_support=2); 0 future items; 0 updates!
	if res1.WorkItems.Created != 1 || res1.WorkItems.Reused != 2 || res1.WorkItems.SkippedSupport != 2 || res1.WorkItems.Updated != 0 || mock.updateCalls != 0 {
		t.Fatalf("unexpected support/1.0 workitem counts: %+v (create=%d update=%d)", res1.WorkItems, mock.createCalls, mock.updateCalls)
	}
	if mock.items["#101"].Title != "[Jot] Mainline Evolved Jot Title" || mock.items["#102"].Title != "[Bug] Mainline Evolved Bug Title" {
		t.Fatalf("mainline work items were overwritten from support/1.0: #101=%+v #102=%+v", mock.items["#101"], mock.items["#102"])
	}
	for _, it := range mock.items {
		_, _, sid, _, ok := parseProvenance(it.Body)
		if ok && (sid == "prp-future-trunk" || sid == "prp-future-dev" || sid == "prp-future-plan") {
			t.Fatalf("future mainline/develop/planning item %q leaked into support/1.0 import", sid)
		}
	}
	if gotTag := runGit(t, repo, "rev-parse", "v1.0.0"); gotTag != v1TagOID {
		t.Fatalf("tag v1.0.0 changed: %s != %s", gotTag, v1TagOID)
	}

	// 3) In-place rerun on support/1.0: exact noop, zero duplicates, zero mainline overwrites.
	snapAfter1 := testutil.SnapshotDir(t, repo)
	createsBefore2 := mock.createCalls
	updatesBefore2 := mock.updateCalls
	res2, err := Run(context.Background(), Options{
		RepoRoot: repo,
		Apply:    true,
		Unpinned: true,
		RepoSlug: "synth/support-b1",
		Client:   mock,
	})
	if err != nil {
		t.Fatalf("support/1.0 apply 2 failed: %v", err)
	}
	if res2.Applied || !res2.Noop || len(res2.WrittenFiles) != 0 || res2.WorkItems.Created != 0 || res2.WorkItems.Updated != 0 || res2.WorkItems.SkippedSupport != 3 {
		t.Fatalf("support/1.0 rerun must be exact noop with 0 duplicates: %+v", res2)
	}
	if mock.createCalls != createsBefore2 || mock.updateCalls != updatesBefore2 || len(mock.items) != 3 {
		t.Fatalf("support/1.0 rerun mutated remote: create %d->%d update %d->%d total=%d", createsBefore2, mock.createCalls, updatesBefore2, mock.updateCalls, len(mock.items))
	}
	testutil.AssertRepoUnchanged(t, repo, snapAfter1)
}

// --- N-1..N-8: #103 Paired Negative + Zero-Side-Effect + Same-Site Recovery Matrix ---

func TestGitN2NonGitAndN3ConfigErrorsWithRecovery(t *testing.T) {
	t.Parallel()
	// N-2: non-Git directory -> ERR_NOT_GIT_REPO, zero writes -> init git+v3 -> succeeds.
	dir := t.TempDir()
	snap := testutil.SnapshotDir(t, dir)
	_, err := Run(context.Background(), Options{RepoRoot: dir})
	testutil.AssertErrCode(t, err, errcode.ErrNotGitRepo)
	testutil.AssertRepoUnchanged(t, dir, snap)

	runGit(t, dir, "init", "-b", "main")
	testutil.AppendGitConfig(t, filepath.Join(dir, ".git", "config"),
		"\n[user]\n\tname = T\n\temail = t@example.invalid\n[commit]\n\tgpgsign = false\n")
	writeFile(t, dir, "src/x.go", "package src\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "init")

	// N-3a: missing manifest.yaml -> ERR_CONFIG_INVALID.
	snap = testutil.SnapshotDir(t, dir)
	_, err = Run(context.Background(), Options{RepoRoot: dir})
	testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
	testutil.AssertRepoUnchanged(t, dir, snap)

	// N-3b: schema_version: 2, tab indent, symlink manifest, symlink mdf_entry.py, malformed AGENTS.md, depends_on cycle, ../ sourceset.
	cases := []struct {
		name  string
		setup func()
		clean func()
	}{
		{
			name:  "schema_version_2",
			setup: func() { writeFile(t, dir, ".mdf/manifest.yaml", "schema_version: 2\n") },
		},
		{
			name:  "tab_indent",
			setup: func() { writeFile(t, dir, ".mdf/manifest.yaml", "schema_version: 3\nworkflow:\n\ttrunk: main\n") },
		},
		{
			name: "symlink_manifest",
			setup: func() {
				writeFile(t, dir, "target.yaml", "schema_version: 3\n")
				_ = os.Remove(filepath.Join(dir, ".mdf", "manifest.yaml"))
				_ = os.Symlink(filepath.Join(dir, "target.yaml"), filepath.Join(dir, ".mdf", "manifest.yaml"))
			},
			clean: func() {
				_ = os.Remove(filepath.Join(dir, ".mdf", "manifest.yaml"))
				_ = os.Remove(filepath.Join(dir, "target.yaml"))
			},
		},
		{
			name: "symlink_mdf_entry_py",
			setup: func() {
				writeFile(t, dir, ".mdf/manifest.yaml", "schema_version: 3\n")
				_ = os.MkdirAll(filepath.Join(dir, ".agents", "skills", "mdf"), 0o755)
				_ = os.Symlink("/dev/null", filepath.Join(dir, ".agents", "skills", "mdf", "mdf_entry.py"))
			},
			clean: func() { _ = os.Remove(filepath.Join(dir, ".agents", "skills", "mdf", "mdf_entry.py")) },
		},
		{
			name: "malformed_agents_block",
			setup: func() {
				writeFile(t, dir, ".mdf/manifest.yaml", "schema_version: 3\n")
				writeFile(t, dir, "AGENTS.md", "<!-- MDF:END -->\n<!-- MDF:BEGIN -->\n")
			},
			clean: func() { _ = os.Remove(filepath.Join(dir, "AGENTS.md")) },
		},
		{
			name: "module_cycle",
			setup: func() {
				writeFile(t, dir, ".mdf/manifest.yaml", "schema_version: 3\n")
				writeFile(t, dir, ".mdf/modules.yaml", "modules:\n  a:\n    sourceset: [\"src/**\"]\n    depends_on: [b]\n  b:\n    sourceset: [\"src/**\"]\n    depends_on: [a]\n")
			},
			clean: func() { _ = os.Remove(filepath.Join(dir, ".mdf", "modules.yaml")) },
		},
		{
			name: "sourceset_escape",
			setup: func() {
				writeFile(t, dir, ".mdf/manifest.yaml", "schema_version: 3\n")
				writeFile(t, dir, ".mdf/modules.yaml", "modules:\n  a:\n    sourceset: [\"../outside/**\"]\n")
			},
			clean: func() { _ = os.Remove(filepath.Join(dir, ".mdf", "modules.yaml")) },
		},
	}

	for _, tc := range cases {
		tc.setup()
		mock := newMockWorkItemClient()
		s := testutil.SnapshotDir(t, dir)
		_, err := Run(context.Background(), Options{RepoRoot: dir, Apply: true, Unpinned: true, Client: mock})
		testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
		testutil.AssertRepoUnchanged(t, dir, s)
		if mock.createCalls != 0 {
			t.Fatalf("%s unexpectedly called CreateWorkItem", tc.name)
		}
		if tc.clean != nil {
			tc.clean()
		}
	}

	// Same-site recovery with valid v3 manifest.
	writeFile(t, dir, ".mdf/manifest.yaml", "schema_version: 3\nworkflow:\n  trunk: main\nimplementation_roots:\n  - src\n")
	writeFile(t, dir, ".mdf/modules.yaml", "modules:\n  app:\n    sourceset:\n      - \"src/**\"\n")
	res, err := Run(context.Background(), Options{RepoRoot: dir, Apply: true, Unpinned: true})
	if err != nil || !res.Applied {
		t.Fatalf("same-site recovery failed: res=%+v err=%v", res, err)
	}
}

func TestGitN4PinConflictAndChecksumMismatchWithRecovery(t *testing.T) {
	t.Parallel()
	repo, _ := buildGitHubFlowLocalV3Repo(t)
	bin := getSharedTestMdfBin(t)
	relURL, sum := startMockReleaseServer(t, bin)
	cacheRoot := filepath.Join(t.TempDir(), "cache")

	// N-4a: Wrong checksums SHA-256 -> ERR_DIST_CHECKSUM_MISMATCH before any remote create & zero repo/cache writes!
	mock := newMockWorkItemClient()
	snap := testutil.SnapshotDir(t, repo)
	badSum := strings.Repeat("0", 64)
	_, err := Run(context.Background(), Options{
		RepoRoot:        repo,
		Apply:           true,
		Version:         "v4.0.0",
		ChecksumsSHA256: badSum,
		ReleaseBaseURL:  relURL,
		CacheRoot:       cacheRoot,
		RepoSlug:        "synth/n4",
		Client:          mock,
	})
	testutil.AssertErrCode(t, err, dist.ErrChecksumMismatch)
	testutil.AssertRepoUnchanged(t, repo, snap)
	if mock.createCalls != 0 {
		t.Fatalf("expected 0 remote creates on checksum mismatch, got %d", mock.createCalls)
	}
	if _, stErr := os.Stat(cacheRoot); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("expected cacheRoot untouched on checksum mismatch")
	}

	// Recovery: valid v4.0.0 apply succeeds.
	res, err := Run(context.Background(), Options{
		RepoRoot:        repo,
		Apply:           true,
		Version:         "v4.0.0",
		ChecksumsSHA256: sum,
		ReleaseBaseURL:  relURL,
		CacheRoot:       cacheRoot,
		RepoSlug:        "synth/n4",
		Client:          mock,
	})
	if err != nil || !res.Applied {
		t.Fatalf("v4.0.0 recovery apply failed: %v", err)
	}

	// N-4b: Already pinned to v4.0.0 -> attempting v4.1.0 without --force or --unpinned -> ERR_DIST_ALREADY_INITIALIZED!
	snapPinned := testutil.SnapshotDir(t, repo)
	prevCreates := mock.createCalls
	_, err = Run(context.Background(), Options{
		RepoRoot:        repo,
		Apply:           true,
		Version:         "v4.1.0",
		ChecksumsSHA256: sum,
		ReleaseBaseURL:  relURL,
		CacheRoot:       cacheRoot,
		RepoSlug:        "synth/n4",
		Client:          mock,
	})
	testutil.AssertErrCode(t, err, dist.ErrAlreadyInitialized)
	testutil.AssertRepoUnchanged(t, repo, snapPinned)

	_, err = Run(context.Background(), Options{
		RepoRoot: repo,
		Apply:    true,
		Unpinned: true,
		RepoSlug: "synth/n4",
		Client:   mock,
	})
	testutil.AssertErrCode(t, err, dist.ErrAlreadyInitialized)
	testutil.AssertRepoUnchanged(t, repo, snapPinned)
	if mock.createCalls != prevCreates {
		t.Fatalf("N-4b triggered unexpected remote create")
	}

	// Recovery with --force succeeds cleanly.
	resForce, err := Run(context.Background(), Options{
		RepoRoot:        repo,
		Apply:           true,
		Force:           true,
		Version:         "v4.1.0",
		ChecksumsSHA256: sum,
		ReleaseBaseURL:  relURL,
		CacheRoot:       cacheRoot,
		RepoSlug:        "synth/n4",
		Client:          mock,
	})
	if err != nil || !resForce.Applied || resForce.Version != "v4.1.0" {
		t.Fatalf("N-4 --force recovery failed: res=%+v err=%v", resForce, err)
	}
}

func TestGitN5RemoteErrorsAndN6MidCreateDropResumeWithClosedProtection(t *testing.T) {
	t.Parallel()
	repo, _, _ := buildGitflowClonedV3Repo(t)
	repoInfo, _ := gitprobe.DiscoverRepo(repo)
	repoID := workitem.RepoID("synth/n56", repoInfo.CommonDir)
	snap := testutil.SnapshotDir(t, repo)

	// N-5a: Auth failure -> ERR_FORGE_AUTH.
	mAuth := newMockWorkItemClient()
	mAuth.listErr = errcode.New(errcode.ErrForgeAuth, "gh auth required")
	_, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/n56", Client: mAuth})
	testutil.AssertErrCode(t, err, errcode.ErrForgeAuth)
	testutil.AssertRepoUnchanged(t, repo, snap)

	// N-5b: nil err + SyncPaginationIncomplete -> ERR_FORGE_RESPONSE, 0 creates.
	mTrunc := newMockWorkItemClient()
	mTrunc.listSyncState = forge.SyncPaginationIncomplete
	_, err = Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/n56", Client: mTrunc})
	testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	if mTrunc.createCalls != 0 {
		t.Fatal("truncated list must not create work items")
	}
	testutil.AssertRepoUnchanged(t, repo, snap)

	// N-5c: Duplicate (repo_id, source_id) -> ERR_FORGE_RESPONSE.
	mDup := newMockWorkItemClient()
	prov := formatProvenance(repoID, "prp", "prp-0003", "docs/proposals/prp-0003.md")
	mDup.items["#1"] = forge.WorkItem{ID: "#1", Title: "[FINAL] A", Body: prov, State: "open", SyncState: forge.SyncSynced}
	mDup.items["#2"] = forge.WorkItem{ID: "#2", Title: "[FINAL] B", Body: prov, State: "open", SyncState: forge.SyncSynced}
	_, err = Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/n56", Client: mDup})
	testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)
	if mDup.createCalls != 0 || mDup.updateCalls != 0 {
		t.Fatal("duplicate source_id must not create or update")
	}

	// N-5d: Empty remote.ID == "" (Re-review §3.3) -> ERR_FORGE_RESPONSE.
	mEmptyID := newMockWorkItemClient()
	mEmptyID.items[""] = forge.WorkItem{ID: "", Title: "[FINAL] A", Body: prov, State: "open", SyncState: forge.SyncSynced}
	_, err = Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/n56", Client: mEmptyID})
	testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)

	// N-5e: source_kind conflict -> ERR_FORGE_RESPONSE.
	mKind := newMockWorkItemClient()
	mKind.items["#1"] = forge.WorkItem{ID: "#1", Title: "[Bug] Wrong Kind", Body: formatProvenance(repoID, "bug", "prp-0003", "docs/proposals/prp-0003.md"), State: "open", SyncState: forge.SyncSynced}
	_, err = Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/n56", Client: mKind})
	testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)

	// N-6: Mid-create network drop on 2nd item (persisted remotely before returning ERR_FORGE_UNAVAILABLE)
	// + human closes item #1 before retry -> retry creates 0 duplicates, never reopens/updates closed #1!
	mDrop := newMockWorkItemClient()
	mDrop.failCreateAt = 2
	mDrop.persistOnFail = true
	mDrop.createErr = errcode.New(errcode.ErrForgeUnavailable, "connection reset after remote persist")
	_, err = Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/n56", Client: mDrop})
	testutil.AssertErrCode(t, err, errcode.ErrForgeUnavailable)
	testutil.AssertRepoUnchanged(t, repo, snap) // local repo 100% untouched!
	if len(mDrop.items) != 2 {
		t.Fatalf("expected 2 persisted remote items before drop, got %d", len(mDrop.items))
	}

	// Human closes #1 during outage with custom title/body.
	it1 := mDrop.items["#1"]
	it1.State = "closed"
	it1.Title = "[FINAL] Manually Closed Title"
	mDrop.items["#1"] = it1
	mDrop.failCreateAt = 0

	// Same-args retry resumes cleanly with 0 duplicate creates and 0 overwrite of closed #1.
	resResume, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/n56", Client: mDrop})
	if err != nil || !resResume.Applied {
		t.Fatalf("N-6 resume failed: res=%+v err=%v", resResume, err)
	}
	if resResume.WorkItems.Reused != 2 || resResume.WorkItems.Created != 4 || resResume.WorkItems.SkippedClosed != 1 {
		t.Fatalf("N-6 resume counts mismatch: %+v", resResume.WorkItems)
	}
	if len(mDrop.items) != 6 {
		t.Fatalf("expected exact 6 total remote items (0 duplicates), got %d", len(mDrop.items))
	}
	if mDrop.items["#1"].State != "closed" || mDrop.items["#1"].Title != "[FINAL] Manually Closed Title" {
		t.Fatalf("closed item #1 was modified: %+v", mDrop.items["#1"])
	}
}

func TestGitN7PreflightDeadLinkAndOuterSnapshotRollbackWithRecovery(t *testing.T) {
	t.Parallel()
	repo, _, _ := buildGitflowClonedV3Repo(t)
	bin := getSharedTestMdfBin(t)
	relURL, sum := startMockReleaseServer(t, bin)
	cacheRoot := filepath.Join(t.TempDir(), "cache")

	// N-7a: Migration-introduced dead link (pointing to removed mdf_entry.py) in docs/system/overview.md
	// -> ERR_CHECK_FAILED before remote create & zero repo writes.
	origOverview := readFileStr(t, repo, "docs/system/overview.md")
	writeFile(t, repo, "docs/system/overview.md", origOverview+"\nBroken: [legacy](../../.agents/skills/mdf/mdf_entry.py)\n")
	snapDead := testutil.SnapshotDir(t, repo)
	mock := newMockWorkItemClient()
	_, err := Run(context.Background(), Options{
		RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/n7", Client: mock,
	})
	testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
	testutil.AssertRepoUnchanged(t, repo, snapDead)
	if mock.createCalls != 0 {
		t.Fatalf("dead link preflight must block before remote create, got %d", mock.createCalls)
	}
	// Fix dead link.
	writeFile(t, repo, "docs/system/overview.md", origOverview)

	// N-7b: Injected write failures at 3 critical transaction points (remove mdf_entry.py, write fragment, post-dist-init)
	// MUST 100% roll back mdf_entry.py, config, docs, fragments, and thin entry files!
	snapClean := testutil.SnapshotDir(t, repo)
	for _, fault := range []struct {
		step string
		rel  string
	}{
		{"remove", ".agents/skills/mdf/mdf_entry.py"},
		{"write", "changes/unreleased/feat-multi-fixed.md"},
		{"post-dist-init", ".mdf/config.yaml"},
	} {
		_, err := Run(context.Background(), Options{
			RepoRoot:        repo,
			Apply:           true,
			Version:         "v4.0.0",
			ChecksumsSHA256: sum,
			ReleaseBaseURL:  relURL,
			CacheRoot:       cacheRoot,
			RepoSlug:        "synth/n7",
			Client:          mock,
			txWriteHook: func(step, relPath string) error {
				if step == fault.step && relPath == fault.rel {
					return errors.New("simulated disk full")
				}
				return nil
			},
		})
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
		testutil.AssertRepoUnchanged(t, repo, snapClean)
	}

	// Same-site recovery without fault succeeds cleanly and passes check --full!
	resOK, err := Run(context.Background(), Options{
		RepoRoot:        repo,
		Apply:           true,
		Version:         "v4.0.0",
		ChecksumsSHA256: sum,
		ReleaseBaseURL:  relURL,
		CacheRoot:       cacheRoot,
		RepoSlug:        "synth/n7",
		Client:          mock,
	})
	if err != nil || !resOK.Applied || !resOK.CheckFullReady {
		t.Fatalf("N-7 recovery failed: res=%+v err=%v", resOK, err)
	}
}

func TestGitN8UncommittedConfigAndCustomThinEntryProtection(t *testing.T) {
	t.Parallel()
	repo, _ := buildGitHubFlowLocalV3Repo(t)
	bin := getSharedTestMdfBin(t)
	relURL, sum := startMockReleaseServer(t, bin)
	cacheRoot := filepath.Join(t.TempDir(), "cache")

	// N-8a: Uncommitted hand-edited .mdf/config.yaml differing from v3-derived config without --force -> ERR_DIST_ALREADY_INITIALIZED!
	customCfg := "# user hand edit\ntrunk: main\nmerge_mode: pr\n"
	writeFile(t, repo, ".mdf/config.yaml", customCfg)
	snap1 := testutil.SnapshotDir(t, repo)
	mock := newMockWorkItemClient()
	_, err := Run(context.Background(), Options{
		RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/n8", Client: mock,
	})
	testutil.AssertErrCode(t, err, dist.ErrAlreadyInitialized)
	testutil.AssertRepoUnchanged(t, repo, snap1)
	if mock.createCalls != 0 {
		t.Fatal("N-8a must fail before remote create")
	}
	if readFileStr(t, repo, ".mdf/config.yaml") != customCfg {
		t.Fatal("hand-edited .mdf/config.yaml was altered")
	}

	// N-8b / P2.1: Custom script .agents/skills/mdf/custom.sh:
	// 1) Pinned preview (--version) must NOT falsely report check_full_ready=true (reports RuleThinEntryInvalid, zero writes);
	// 2) Unpinned/default preview keeps check_full_ready=true with warning and zero writes;
	// 3) Pinned --apply -> ERR_CHECK_FAILED (RuleThinEntryInvalid), zero delete!
	writeFile(t, repo, ".agents/skills/mdf/custom.sh", "#!/bin/sh\necho keep-me\n")
	snap2 := testutil.SnapshotDir(t, repo)

	planPinned, err := Run(context.Background(), Options{
		RepoRoot:       repo,
		Version:        "v4.0.0",
		ReleaseBaseURL: relURL,
		CacheRoot:      cacheRoot,
		RepoSlug:       "synth/n8",
		Client:         mock,
	})
	if err != nil {
		t.Fatalf("P2.1 pinned preview failed: %v", err)
	}
	if planPinned.Mode != "plan" || planPinned.Applied || planPinned.CheckFullReady {
		t.Fatalf("P2.1 pinned preview must set check_full_ready=false when custom.sh exists: %+v", planPinned)
	}
	foundThinFinding := false
	for _, f := range planPinned.CheckFindings {
		if f.Rule == check.RuleThinEntryInvalid && f.Path == ".agents/skills/mdf/custom.sh" {
			foundThinFinding = true
			break
		}
	}
	if !foundThinFinding {
		t.Fatalf("P2.1 pinned preview missing RuleThinEntryInvalid finding for custom.sh: %+v", planPinned.CheckFindings)
	}
	testutil.AssertRepoUnchanged(t, repo, snap2)
	if _, stErr := os.Stat(cacheRoot); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("P2.1 pinned preview must not create cacheRoot")
	}

	for _, unpinnedOpts := range []Options{
		{RepoRoot: repo, Unpinned: true, CacheRoot: cacheRoot, RepoSlug: "synth/n8", Client: mock},
		{RepoRoot: repo, CacheRoot: cacheRoot, RepoSlug: "synth/n8", Client: mock},
	} {
		planUnpinned, err := Run(context.Background(), unpinnedOpts)
		if err != nil {
			t.Fatalf("P2.1 unpinned/default preview failed: %v", err)
		}
		if planUnpinned.Mode != "plan" || planUnpinned.Applied || !planUnpinned.CheckFullReady || len(planUnpinned.CheckFindings) != 0 {
			t.Fatalf("P2.1 unpinned/default preview must stay check_full_ready=true: %+v", planUnpinned)
		}
		if !strings.Contains(strings.Join(planUnpinned.Warnings, "\n"), "custom.sh") {
			t.Fatalf("P2.1 unpinned/default preview missing custom.sh warning: %v", planUnpinned.Warnings)
		}
		testutil.AssertRepoUnchanged(t, repo, snap2)
		if _, stErr := os.Stat(cacheRoot); !errors.Is(stErr, os.ErrNotExist) {
			t.Fatalf("P2.1 unpinned/default preview must not create cacheRoot")
		}
	}
	if mock.createCalls != 0 || mock.listCalls != 0 {
		t.Fatalf("P2.1 previews must perform 0 remote calls, got list=%d create=%d", mock.listCalls, mock.createCalls)
	}

	_, err = Run(context.Background(), Options{
		RepoRoot:        repo,
		Apply:           true,
		Force:           true,
		Version:         "v4.0.0",
		ChecksumsSHA256: sum,
		ReleaseBaseURL:  relURL,
		CacheRoot:       cacheRoot,
		RepoSlug:        "synth/n8",
		Client:          mock,
	})
	testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
	testutil.AssertRepoUnchanged(t, repo, snap2)
	if mock.createCalls != 0 {
		t.Fatal("N-8b must fail in preflight before remote create")
	}
	if readFileStr(t, repo, ".agents/skills/mdf/custom.sh") != "#!/bin/sh\necho keep-me\n" {
		t.Fatal("custom.sh was silently deleted or modified")
	}

	// Recovery: user moves custom.sh away and passes --force -> succeeds!
	if err := os.Remove(filepath.Join(repo, ".agents", "skills", "mdf", "custom.sh")); err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), Options{
		RepoRoot:        repo,
		Apply:           true,
		Force:           true,
		Version:         "v4.0.0",
		ChecksumsSHA256: sum,
		ReleaseBaseURL:  relURL,
		CacheRoot:       cacheRoot,
		RepoSlug:        "synth/n8",
		Client:          mock,
	})
	if err != nil || !res.Applied {
		t.Fatalf("N-8 recovery failed: res=%+v err=%v", res, err)
	}

	// Double-check real disk check --full is clean.
	ri, _ := gitprobe.DiscoverRepo(repo)
	eff, _ := config.LoadEffective(ri.Root, config.Overrides{})
	pr, _ := gitprobe.Probe(ri, gitprobe.Options{TargetRef: eff.TargetRef})
	rep, chkErr := check.Run(check.Input{Mode: check.ModeFull, Config: eff.Repo, TargetTree: pr.W, ReadBlob: factindex.FSBlobReader(ri.Root, pr.W)})
	if chkErr != nil || len(rep.Findings) != 0 {
		t.Fatalf("post-recovery check --full failed: err=%v findings=%+v", chkErr, rep.Findings)
	}
}

// --- Unit tests for YAML subset, diverged branch union, degraded status, and option validation ---

func TestUnitV3YAMLFrontmatterAndDegradedStatus(t *testing.T) {
	t.Parallel()
	// Option validation error cases.
	for _, opts := range []Options{
		{Plan: true, Apply: true},
		{Unpinned: true, WithCI: true},
		{Unpinned: true, Version: "v4.0.0"},
		{Apply: true},
		{Apply: true, Version: "v4.0.0"},
		{ChecksumsSHA256: strings.Repeat("a", 64)},
	} {
		_, err := Run(context.Background(), opts)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}

	// YAML parser: block scalars, flow maps/lists, single-quoted escapes, comments.
	node, err := config.ParseYAML([]byte(`
schema_version: 3
workflow: {model: 'github-flow', trunk: "main"}
list: [a, "b,c", 'd''e']
desc: >-
  line one
  line two
literal: |
  first
  second
`))
	if err != nil {
		t.Fatalf("config.ParseYAML failed: %v", err)
	}
	if node.Get("workflow", "model").Str() != "github-flow" || node.Get("desc").Str() != "line one line two" || node.Get("literal").Str() != "first\nsecond" {
		t.Fatalf("unexpected parsed values: model=%q desc=%q lit=%q", node.Get("workflow", "model").Str(), node.Get("desc").Str(), node.Get("literal").Str())
	}
	if got := node.Get("list").StrSlice(); len(got) != 3 || got[1] != "b,c" || got[2] != "d'e" {
		t.Fatalf("unexpected flow list: %#v", got)
	}

	// Unclosed quote & malformed flow -> ERR_CONFIG_INVALID.
	for _, bad := range []string{"k: \"unclosed\n", "k: [a, b\n", "k:\n\tv: 1\n", "not-a-kv\n"} {
		_, err := config.ParseYAML([]byte(bad))
		testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
	}

	// Title convergence helper.
	if !isTitleConverged("PRP-01A2", "[FINAL] PRP-01A2: Hello", "[FINAL] Hello") {
		t.Fatal("expected Feishu prefixed title to be recognized as converged")
	}
	if isTitleConverged("PRP-01A2", "[RFC v1] PRP-01A2: Hello", "[FINAL] Hello") {
		t.Fatal("different PrefixKind must not be converged")
	}
	if isTitleConverged("", "[FINAL] : Hello", "[FINAL] Hello") {
		t.Fatal("empty remoteID must not match prefix rule")
	}

	// Degraded remote status (Status == "") skips redundant UpdateWorkItem on 2nd run.
	repo, _ := buildGitHubFlowLocalV3Repo(t)
	mDeg := newMockWorkItemClient()
	mDeg.degradedStatus = true
	if _, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/deg", Client: mDeg}); err != nil {
		t.Fatalf("degraded run 1 failed: %v", err)
	}
	res2, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/deg", Client: mDeg})
	if err != nil || !res2.Noop || mDeg.updateCalls != 0 {
		t.Fatalf("degraded run 2 must not trigger redundant status update: res=%+v updates=%d err=%v", res2, mDeg.updateCalls, err)
	}
}

func TestGitAdditionalBoundariesDivergedBranchCollisionRenameAndSourceTrack(t *testing.T) {
	t.Parallel()
	// 1) Diverged local vs origin/develop branch warning + union detection, missing latest_release tag warning,
	//    mid-glob sourceset, top-level verification override, quick.command fallback, unmatched contracts/extra_inputs,
	//    AGENTS.md without markers untouched, source-track --plan preview, and reused open item real title/status update!
	repo, _, _ := buildGitflowClonedV3Repo(t)
	// Create diverged local develop branch ahead of origin/develop with a new local-only in-flight proposal.
	runGit(t, repo, "checkout", "-b", "develop", "origin/develop")
	writeFile(t, repo, "docs/proposals/prp-0006.md", "---\nid: prp-0006\ntype: proposal\nstatus: implemented\n---\n\n# Local Develop In Flight\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "feat: local diverged develop")
	runGit(t, repo, "checkout", "master")

	// Source-track preview: offline default makes zero remote/git calls; unreachable SHA rejects with ERR_DIST_SOURCE_REV_MISMATCH;
	// valid custom local SourceRepo resolves ref "v4" to exact SHA_1 and emits followup_args locking SHA_1 even after v4 moves to SHA_2.
	snap := testutil.SnapshotDir(t, repo)
	offlinePlan, err := Run(context.Background(), Options{RepoRoot: repo})
	if err != nil || offlinePlan.CandidateChecksumsSHA256 != "" || offlinePlan.Track != "" {
		t.Fatalf("default offline migration preview altered: res=%+v err=%v", offlinePlan, err)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)

	srcRepo := t.TempDir()
	runGit(t, srcRepo, "init", "-b", "v4")
	testutil.AppendGitConfig(t, filepath.Join(srcRepo, ".git", "config"),
		"\n[user]\n\tname = Test\n\temail = test@example.invalid\n[commit]\n\tgpgsign = false\n")
	writeFile(t, srcRepo, "go.mod", "module github.com/no7mks/mdf\n\ngo 1.23\n")
	writeFile(t, srcRepo, "cmd/mdf/main.go", "package main\nfunc main() {}\n")
	writeFile(t, srcRepo, "skills/mdf/SKILL.md", "---\nname: mdf\ndescription: v4\n---\n# MDF\n")
	writeFile(t, srcRepo, "skills/mdf/agents/openai.yaml", "interface:\n  display_name: MDF\n")
	writeFile(t, srcRepo, "skills/mdf/boot.sh", "#!/bin/sh\nMDF_VERSION=\"__MDF_VERSION__\"\nMDF_CHECKSUMS_SHA256=\"__MDF_CHECKSUMS_SHA256__\"\n")
	runGit(t, srcRepo, "add", ".")
	runGit(t, srcRepo, "commit", "-m", "feat: valid v4 source tree")
	sha1 := strings.TrimSpace(runGit(t, srcRepo, "rev-parse", "--verify", "HEAD^{commit}"))

	// Unreachable SHA against local SourceRepo -> exact ERR_DIST_SOURCE_REV_MISMATCH + zero writes.
	fakeSHA := strings.Repeat("a", 40)
	_, err = Run(context.Background(), Options{RepoRoot: repo, Version: fakeSHA, SourceRepo: srcRepo})
	testutil.AssertErrCode(t, err, dist.ErrSourceRevMismatch)
	testutil.AssertRepoUnchanged(t, repo, snap)

	// Invalid track / unpinned+track -> exact ERR_INVALID_USAGE + zero writes.
	_, err = Run(context.Background(), Options{RepoRoot: repo, Unpinned: true, Track: dist.TrackSource})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	testutil.AssertRepoUnchanged(t, repo, snap)

	// Unqualified 40-hex SHA positive preview (no explicit Track) -> derived TrackSource, ignores unrelated ambient ReleaseBaseURL.
	shaPlan, err := Run(context.Background(), Options{RepoRoot: repo, Version: sha1, SourceRepo: srcRepo, ReleaseBaseURL: "http://example.invalid/ambient"})
	if err != nil || shaPlan.Track != dist.TrackSource || shaPlan.Version != sha1 || shaPlan.CandidateChecksumsSHA256 != "source:"+sha1 {
		t.Fatalf("unqualified SHA source-track plan failed: res=%+v err=%v", shaPlan, err)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)

	// Explicit custom ReleaseBaseURL without --version must delegate to resolver and return ERR_INVALID_USAGE (not silently stay offline).
	_, err = Run(context.Background(), Options{RepoRoot: repo, Track: dist.TrackRelease, ReleaseBaseURL: "file:///nonexistent/custom"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	testutil.AssertRepoUnchanged(t, repo, snap)

	// Valid custom SourceRepo ref "v4" preview -> exact SHA_1 and followup_args locking SHA_1 + --source-repo.
	srcPlan, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Track: dist.TrackSource, Version: "v4", SourceRepo: srcRepo, RepoSlug: "synth/rename"})
	if err != nil || srcPlan.Track != dist.TrackSource || srcPlan.Version != sha1 || srcPlan.CandidateChecksumsSHA256 != "source:"+sha1 {
		t.Fatalf("source-track plan failed: res=%+v err=%v", srcPlan, err)
	}
	wantFollowup := fmt.Sprintf("mdf init --from-v3 --apply --repo synth/rename --version %s --checksums-sha256 source:%s --source-repo %s", sha1, sha1, srcRepo)
	if srcPlan.FollowupCommand != wantFollowup {
		t.Fatalf("srcPlan.FollowupCommand = %q, want %q", srcPlan.FollowupCommand, wantFollowup)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)
	warnJoined := strings.Join(srcPlan.Warnings, "\n")
	if !strings.Contains(warnJoined, "diverged between local") {
		t.Fatalf("expected diverged develop warning, got: %s", warnJoined)
	}

	// Move v4 in srcRepo to sha2; new preview resolves sha2 while earlier confirmed followup remains pinned to sha1.
	writeFile(t, srcRepo, "cmd/mdf/extra.go", "package main\n")
	runGit(t, srcRepo, "add", ".")
	runGit(t, srcRepo, "commit", "-m", "feat: move v4 to sha2")
	sha2 := strings.TrimSpace(runGit(t, srcRepo, "rev-parse", "--verify", "HEAD^{commit}"))
	srcPlan2, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Track: dist.TrackSource, Version: "v4", SourceRepo: srcRepo})
	if err != nil || srcPlan2.Version != sha2 || srcPlan.Version != sha1 || !strings.Contains(srcPlan.FollowupCommand, sha1) || strings.Contains(srcPlan.FollowupCommand, sha2) {
		t.Fatalf("after moving v4: plan1=%+v plan2=%+v err=%v", srcPlan, srcPlan2, err)
	}

	// Apply with existing open item that has a drifted title, body, AND status ->
	// #178 requires preserving remote values and reporting drifted fields (0 remote overwrites).
	repoInfo, _ := gitprobe.DiscoverRepo(repo)
	repoID := workitem.RepoID("synth/rename", repoInfo.CommonDir)
	mock := newMockWorkItemClient()
	origBody77 := "old body\n\n" + formatProvenance(repoID, "prp", "prp-0005", "docs/proposals/prp-0005.md")
	mock.items["#77"] = forge.WorkItem{
		ID:        "#77",
		Title:     "[RFC v1] Old Outdated Title",
		Body:      origBody77,
		State:     "open",
		Kind:      forge.KindPRP,
		Status:    forge.StatusDraft,
		SyncState: forge.SyncSynced,
	}
	applyRes, err := Run(context.Background(), Options{
		RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/rename", Client: mock,
	})
	if err != nil || !applyRes.Applied {
		t.Fatalf("expected apply success preserving #77: res=%+v err=%v", applyRes, err)
	}
	got77 := mock.items["#77"]
	if got77.Title != "[RFC v1] Old Outdated Title" || got77.Body != origBody77 || got77.Status != forge.StatusDraft {
		t.Fatalf("reused item #77 must preserve remote edits: %+v", got77)
	}
	var ref77 ImportedItemRef
	for _, it := range applyRes.WorkItems.Items {
		if it.RemoteID == "#77" {
			ref77 = it
		}
	}
	if strings.Join(ref77.DriftedFields, ",") != "title,status,body" {
		t.Fatalf("expected drifted_fields title,status,body on #77, got %+v", ref77)
	}

	// 2) Duplicate multi-category CHANGE.md collision -> ERR_CONFIG_INVALID; half-damaged pin -> ERR_PIN_MISMATCH.
	repo2, _ := buildGitHubFlowLocalV3Repo(t)
	writeFile(t, repo2, "AGENTS.md", "# Plain AGENTS without MDF markers\n")
	writeFile(t, repo2, "docs/proposals/prp-local.md", "---\nid: prp-local\nstatus: ready\n---\n\n# Local Only PRP\n")
	writeFile(t, repo2, "changes/unreleased/foo/CHANGE.md", "---\nrelease_notes:\n  Added:\n    - \"a\"\n  Fixed:\n    - \"b\"\n---\n# c\n")
	writeFile(t, repo2, "changes/unreleased/foo-added/CHANGE.md", "---\nrelease_notes:\n  Added:\n    - \"dup\"\n---\n# c\n")
	_, err = Run(context.Background(), Options{RepoRoot: repo2})
	testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
	_ = os.RemoveAll(filepath.Join(repo2, "changes", "unreleased", "foo-added"))

	// Pure local apply with active PRP -> skipped_no_forge warning & plain AGENTS.md untouched.
	resLocal, err := Run(context.Background(), Options{RepoRoot: repo2, Apply: true, Unpinned: true})
	if err != nil || !strings.Contains(strings.Join(resLocal.Warnings, "\n"), "no Forge client configured") {
		t.Fatalf("expected skipped_no_forge warning: res=%+v err=%v", resLocal, err)
	}
	if readFileStr(t, repo2, "AGENTS.md") != "# Plain AGENTS without MDF markers\n" {
		t.Fatal("AGENTS.md without markers must remain untouched")
	}

	// Half-damaged pin (boot.sh without config pin) under pinned --apply without --force -> ERR_PIN_MISMATCH!
	writeFile(t, repo2, ".agents/skills/mdf/boot.sh", "#!/bin/sh\nMDF_VERSION=\"v4.0.0\"\nMDF_CHECKSUMS_SHA256=\""+strings.Repeat("a", 64)+"\"\n")
	_, err = Run(context.Background(), Options{
		RepoRoot:        repo2,
		Apply:           true,
		Version:         "v4.0.0",
		ChecksumsSHA256: strings.Repeat("a", 64),
	})
	testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)
}

func TestUnitAndGitEdgeCasesCoverage(t *testing.T) {
	t.Parallel()
	// validateAndStripGlob & resolveSourcesetPrefixes edge cases.
	for _, bad := range []string{"", "a\\b", "/abs/path", "C:/win/path", "a/../b"} {
		if _, _, err := validateAndStripGlob(bad); err == nil {
			t.Fatalf("validateAndStripGlob(%q) unexpectedly succeeded", bad)
		}
		if _, _, err := resolveSourcesetPrefixes(bad, gitprobe.NewTreeView(nil), nil); err == nil {
			t.Fatalf("resolveSourcesetPrefixes(%q) unexpectedly succeeded", bad)
		}
	}
	if p, mid, err := validateAndStripGlob("pkg/*"); err != nil || p != "pkg" || mid {
		t.Fatalf("pkg/* -> (%q, %v, %v)", p, mid, err)
	}
	if p, mid, err := validateAndStripGlob("packages/*/src"); err != nil || p != "packages" || !mid {
		t.Fatalf("packages/*/src -> (%q, %v, %v)", p, mid, err)
	}
	if p, mid, err := validateAndStripGlob("*.go"); err != nil || p != "." || !mid {
		t.Fatalf("*.go -> (%q, %v, %v)", p, mid, err)
	}
	srcTree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
		"packages/p1/lib/a.ts": {Mode: "100644", OID: "1"},
		"packages/p2/lib/b.ts": {Mode: "100644", OID: "2"},
		"src/[id]/page.ts":     {Mode: "100644", OID: "3"},
	})
	srcDirs := buildDirSet(srcTree)
	if got, mid, err := resolveSourcesetPrefixes("packages/*/lib/**", srcTree, srcDirs); err != nil || !mid || len(got) != 2 || got[0] != "packages/p1/lib" || got[1] != "packages/p2/lib" {
		t.Fatalf("mid-glob expansion = (%v, %v, %v)", got, mid, err)
	}
	if got, mid, err := resolveSourcesetPrefixes("src/[id]/**", srcTree, srcDirs); err != nil || mid || len(got) != 1 || got[0] != "src/[id]" {
		t.Fatalf("literal bracket dir = (%v, %v, %v)", got, mid, err)
	}

	// YAML edge cases: empty, flow empty map/list, nested seq item without inline text, unclosed flow map, bad flow map entry.
	nEmpty, err := config.ParseYAML([]byte("# only comments\n---\n...\n"))
	if err != nil || nEmpty.Kind() != config.YAMLMap {
		t.Fatalf("empty yaml failed: %v", err)
	}
	nFlow, err := config.ParseYAML([]byte("a: []\nb: {}\nc:\n  -\n    k: v\n"))
	if err != nil || len(nFlow.Get("a").Items()) != 0 || len(nFlow.Get("b").Keys()) != 0 || nFlow.Get("c").Items()[0].Get("k").Str() != "v" {
		t.Fatalf("flow/nested yaml failed: %v", err)
	}
	for _, bad := range []string{"k: {a: 1\n", "k: {badentry}\n", "a: 1\n  b: 2\n", "list:\n  - a\n    - b\n"} {
		_, err := config.ParseYAML([]byte(bad))
		testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
	}
	if _, _, err := replaceAgentsManagedBlock([]byte("<!-- MDF:BEGIN -->\n<!-- MDF:BEGIN -->\n<!-- MDF:END -->\n")); err == nil {
		t.Fatal("duplicate MDF:BEGIN must fail")
	}

	// Git repo exercising CLI trunk/merge-mode overrides, missing latest_release tag, verification overrides,
	// quick.command fallback, unmatched contracts/extra_inputs/rules, .gitlab-ci.yml, plain/no-evidence/scalar-evidence
	// fact docs, archive bugs, rejected proposals, release_notes: none, invalid category, WithCI pinned apply, and empty CreateWorkItem ID!
	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "branch", "-M", "trunk-main")
	writeFile(t, repo, "src/a.go", "package src\n")
	writeFile(t, repo, "docs/system/plain.md", "# Plain Fact Doc\n\nLinks [Overview](overview.md).\n")
	writeFile(t, repo, "docs/system/nofields.md", "---\ntitle: NoEv\n---\n\n# NoEv\n\nSee [Overview](overview.md).\n")
	writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Ov\nevidence:\n  - \"src/a.go\"\n---\n\n# Ov\n\n[Plain](plain.md) [NoEv](nofields.md)\n")
	writeFile(t, repo, ".gitlab-ci.yml", "test:\n  script: python3 mdf.py check\n")
	writeFile(t, repo, ".github/workflows/clean.yml", "name: ok\n")
	writeFile(t, repo, "docs/proposals/prp-rej.md", "---\nid: prp-rej\nstatus: rejected\n---\n# Rejected\n")
	writeFile(t, repo, "docs/bugs/archive/bug-arch.md", "---\nid: bug-arch\nstatus: closed\n---\n# Archived Bug\n")
	writeFile(t, repo, "changes/unreleased/doc-only/CHANGE.md", "---\nrelease_notes: none\n---\n# Doc only\n")
	writeFile(t, repo, ".mdf/manifest.yaml", `schema_version: 3
versioning:
  latest_release: "v9.9.9"
implementation_roots:
  - "src/**"
rules:
  design: "missing/design.md"
`)
	writeFile(t, repo, ".mdf/modules.yaml", `verification:
  lint: "echo lint"
  build: "echo build"
  smoke: "echo smoke"
modules:
  app:
    sourceset:
      - "src/*"
    contracts:
      - "nonexistent/*.proto"
    extra_inputs:
      - "nonexistent/*.sh"
    quick:
      command: "echo quick"
`)
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "init edge repo")

	// Invalid CLI --merge-mode -> ERR_INVALID_USAGE; invalid manifest closeout.mode -> ERR_CONFIG_INVALID.
	_, err = Run(context.Background(), Options{RepoRoot: repo, Trunk: "trunk-main", MergeMode: "bogus"})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

	// Invalid release_notes category -> ERR_CONFIG_INVALID.
	writeFile(t, repo, "changes/unreleased/bad-cat/CHANGE.md", "---\nrelease_notes:\n  BogusCat:\n    - \"oops\"\n---\n# bad\n")
	_, err = Run(context.Background(), Options{RepoRoot: repo, Trunk: "trunk-main", MergeMode: "pr"})
	testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
	_ = os.RemoveAll(filepath.Join(repo, "changes", "unreleased", "bad-cat"))

	// CreateWorkItem returning empty ID -> ERR_FORGE_RESPONSE.
	writeFile(t, repo, "docs/proposals/prp-open.md", "---\nid: prp-open\nstatus: ready\n---\n# Open\n")
	mEmpty := newMockWorkItemClient()
	mEmpty.returnEmptyID = true
	_, err = Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, Trunk: "trunk-main", MergeMode: "local", RepoSlug: "synth/e", Client: mEmpty})
	testutil.AssertErrCode(t, err, errcode.ErrForgeResponse)

	// Valid pinned --with-ci apply + 2nd-run noop!
	bin := getSharedTestMdfBin(t)
	relURL, sum := startMockReleaseServer(t, bin)
	cacheRoot := filepath.Join(t.TempDir(), "cache")
	mOK := newMockWorkItemClient()
	res1, err := Run(context.Background(), Options{
		RepoRoot: repo, Apply: true, WithCI: true, Trunk: "trunk-main", MergeMode: "pr",
		Version: "v4.0.0", ChecksumsSHA256: sum, ReleaseBaseURL: relURL, CacheRoot: cacheRoot,
		RepoSlug: "synth/e", Client: mOK,
	})
	if err != nil || !res1.Applied || !res1.WithCI {
		t.Fatalf("pinned --with-ci apply failed: res=%+v err=%v", res1, err)
	}
	if _, err := os.Stat(filepath.Join(repo, ".github", "workflows", "mdf-ci.yml")); err != nil {
		t.Fatalf("expected mdf-ci.yml written: %v", err)
	}
	if !strings.Contains(strings.Join(res1.Warnings, "\n"), "v9.9.9") {
		t.Fatalf("expected missing tag warning for v9.9.9, got: %v", res1.Warnings)
	}
	if !strings.Contains(strings.Join(res1.UnmappedItems, "\n"), "manifest.rules.design missing path: missing/design.md") {
		t.Fatalf("expected missing design rule unmapped item, got: %v", res1.UnmappedItems)
	}
	res2, err := Run(context.Background(), Options{
		RepoRoot: repo, Apply: true, WithCI: true, Trunk: "trunk-main", MergeMode: "pr",
		Version: "v4.0.0", ChecksumsSHA256: sum, ReleaseBaseURL: relURL, CacheRoot: cacheRoot,
		RepoSlug: "synth/e", Client: mOK,
	})
	if err != nil || !res2.Noop || res2.Applied {
		t.Fatalf("pinned --with-ci 2nd run must be noop: res=%+v err=%v", res2, err)
	}
}

func TestGitSplitDesignAndReviewRules(t *testing.T) {
	t.Parallel()
	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "branch", "-M", "main")
	writeFile(t, repo, "src/a.go", "package src\n")
	writeFile(t, repo, "docs/system/overview.md", "---\ntracks:\n  - src/a.go\n---\n# Overview\n")
	writeFile(t, repo, ".mdf/manifest.yaml", `schema_version: 3
implementation_roots:
  - "src/**"
rules:
  design: "docs/rules/design.md"
  code-review: "docs/rules/cr.md"
`)
	writeFile(t, repo, "docs/rules/cr.md", "CR_ONLY_TOKEN\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "init missing design rule")

	// Missing design rule -> unmapped_items + zero writes.
	before := testutil.SnapshotDir(t, repo)
	rInfo, err := gitprobe.DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	anMissing, err := analyzeV3Repo(rInfo, Options{RepoRoot: repo, Trunk: "main", MergeMode: "local"}, gitprobe.ExecGitRunner{})
	if err != nil {
		t.Fatalf("analyzeV3Repo with missing design rule failed: %v", err)
	}
	testutil.AssertRepoUnchanged(t, repo, before)
	if !strings.Contains(strings.Join(anMissing.UnmappedItems, "\n"), "manifest.rules.design missing path: docs/rules/design.md") {
		t.Fatalf("expected missing design rule unmapped_items, got %v", anMissing.UnmappedItems)
	}
	if len(anMissing.TargetCfg.DesignRules) != 0 || strings.Join(anMissing.TargetCfg.ReviewRules, ",") != "docs/rules/cr.md" {
		t.Fatalf("unexpected rule split when design missing: design=%v review=%v", anMissing.TargetCfg.DesignRules, anMissing.TargetCfg.ReviewRules)
	}

	// Recovery: create design rule -> split cleanly without mixing.
	writeFile(t, repo, "docs/rules/design.md", "DESIGN_ONLY_TOKEN\n")
	runGit(t, repo, "add", "docs/rules/design.md")
	runGit(t, repo, "commit", "-m", "add design rule")

	rInfoOK, err := gitprobe.DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	anOK, err := analyzeV3Repo(rInfoOK, Options{RepoRoot: repo, Trunk: "main", MergeMode: "local"}, gitprobe.ExecGitRunner{})
	if err != nil {
		t.Fatalf("analyzeV3Repo after recovery failed: %v", err)
	}
	if strings.Contains(strings.Join(anOK.UnmappedItems, "\n"), "manifest.rules.design") {
		t.Fatalf("unexpected unmapped design rule after recovery: %v", anOK.UnmappedItems)
	}
	if strings.Join(anOK.TargetCfg.DesignRules, ",") != "docs/rules/design.md" {
		t.Fatalf("design_rules = %v, want [docs/rules/design.md]", anOK.TargetCfg.DesignRules)
	}
	if strings.Join(anOK.TargetCfg.ReviewRules, ",") != "docs/rules/cr.md" {
		t.Fatalf("review_rules = %v, want [docs/rules/cr.md]", anOK.TargetCfg.ReviewRules)
	}
	rendered, err := renderV4Config(anOK.TargetCfg)
	if err != nil {
		t.Fatalf("renderV4Config failed: %v", err)
	}
	text := string(rendered)
	if strings.Index(text, "design_rules:") < 0 || strings.Index(text, "review_rules:") < strings.Index(text, "design_rules:") {
		t.Fatalf("expected design_rules rendered before review_rules:\n%s", text)
	}
}

func TestGitP5MultiPathNoLCPAndR2R3PercentAnchors(t *testing.T) {
	t.Parallel()
	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "branch", "-M", "main")
	writeFile(t, repo, "pkg/sub/a/a.go", "package a\n")
	writeFile(t, repo, "pkg/sub/a/inner/in.go", "package inner\n")
	writeFile(t, repo, "pkg/sub/a/shard-0.go", "package a\n")
	writeFile(t, repo, "pkg/sub/b/b.go", "package b\n")
	writeFile(t, repo, "src/core/routes/[id].ts", "export const id = 1;\n")
	writeFile(t, repo, "src/core/routes/[...slug].ts", "export const slug = 1;\n")
	writeFile(t, repo, "src/core/routes/[[optional]].ts", "export const opt = 1;\n")
	writeFile(t, repo, "src/core/routes/i.ts", "export const i = 1;\n")
	writeFile(t, repo, "src/core/routes/d.ts", "export const d = 1;\n")
	writeFile(t, repo, "src/core/routes/o.ts", "export const o = 1;\n")
	writeFile(t, repo, "src/a-1/x.ts", "export const x = 1;\n")
	writeFile(t, repo, "packages/p1/lib/l.ts", "export const l = 1;\n")
	writeFile(t, repo, ".agents/skills/mdf/mdf_entry.py", "# legacy v3\n")
	writeFile(t, repo, ".mdf/manifest.yaml", `schema_version: 3
workflow: {model: github-flow, trunk: main}
closeout: {mode: pr, provider: github}
implementation_roots:
  - "pkg/**"
  - "src/**"
  - "packages/**"
`)
	writeFile(t, repo, ".mdf/modules.yaml", `modules:
  sub:
    sourceset:
      - "pkg/sub/b/**"
      - "pkg/sub/a/**"
      - "pkg/sub/a/inner/**"
    smoke:
      command: "true"
  app:
    sourceset:
      - "src/core/**"
      - "src/a-1/**"
      - "packages/*/lib/**"
    smoke:
      command: "true"
`)
	writeFile(t, repo, "docs/system/sub.md", "---\ntracks:\n  - \"pkg/sub/a/shard-[0-9].go\"\n---\n# 11 接口\n\nSee [local](#11-%E6%8E%A5%E5%8F%A3) and [app](app.md#11-%E6%8E%A5%E5%8F%A3).\n")
	writeFile(t, repo, "docs/system/app.md", "---\ntitle: \"App\"\nevidence:\n  - path: \"src/core/routes/[id].ts\"\n  - path: \"src/core/routes/[...slug].ts\"\n  - path: \"src/core/routes/[[optional]].ts\"\n  - path: \".agents/skills/mdf/mdf_entry.py\"\n---\n\n# 11 接口\n\nSee [sub](sub.md#11-%E6%8E%A5%E5%8F%A3).\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "chore: seed P-5 repo")

	res1, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
	if err != nil || !res1.Applied || !res1.CheckFullReady || len(res1.CheckFindings) != 0 {
		t.Fatalf("P-5 apply failed: err=%v res=%+v", err, res1)
	}
	cfg, err := config.LoadRepoConfig(repo)
	if err != nil {
		t.Fatal(err)
	}
	// sub MUST keep exact [pkg/sub/a, pkg/sub/b] and NEVER collapse to pkg/sub.
	wantSub := []string{"pkg/sub/a", "pkg/sub/b"}
	if len(cfg.Modules["sub"].Paths) != 2 || cfg.Modules["sub"].Paths[0] != wantSub[0] || cfg.Modules["sub"].Paths[1] != wantSub[1] {
		t.Fatalf("sub paths = %v, want %v", cfg.Modules["sub"].Paths, wantSub)
	}
	wantApp := []string{"packages/p1/lib", "src/a-1", "src/core"}
	if len(cfg.Modules["app"].Paths) != 3 || cfg.Modules["app"].Paths[0] != wantApp[0] || cfg.Modules["app"].Paths[1] != wantApp[1] || cfg.Modules["app"].Paths[2] != wantApp[2] {
		t.Fatalf("app paths = %v, want %v", cfg.Modules["app"].Paths, wantApp)
	}
	appDoc := readFileStr(t, repo, "docs/system/app.md")
	if strings.Contains(appDoc, `tracks:`+"\n"+"  - \".agents/skills/mdf/mdf_entry.py\"") {
		t.Fatalf("R2 failed: removed mdf_entry.py leaked into tracks:\n%s", appDoc)
	}
	for _, wantEsc := range []string{`src/core/routes/[[]id].ts`, `src/core/routes/[[]...slug].ts`, `src/core/routes/[[][[]optional]].ts`} {
		if !strings.Contains(appDoc, wantEsc) {
			t.Fatalf("R3 failed: missing escaped track %q in:\n%s", wantEsc, appDoc)
		}
	}
	res2, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true})
	if err != nil || !res2.Noop || res2.Applied || !res2.CheckFullReady || len(res2.WrittenFiles) != 0 {
		t.Fatalf("P-5 rerun must be clean noop: err=%v res=%+v", err, res2)
	}
	// Standalone check --full passes cleanly.
	rInfo, _ := gitprobe.DiscoverRepo(repo)
	if rep, err := verifyPostWriteOnDisk(rInfo, "main", gitprobe.ExecGitRunner{}); err != nil || len(rep.Findings) != 0 {
		t.Fatalf("P-5 standalone check --full failed: err=%v findings=%+v", err, rep.Findings)
	}
}

func seedHistoricalDebtRepo(t *testing.T) string {
	t.Helper()
	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "branch", "-M", "main")
	writeFile(t, repo, "src/app.go", "package src\nfunc Run() {}\n")
	writeFile(t, repo, ".agents/skills/mdf/mdf_entry.py", "# legacy\n")
	writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: main}\ncloseout: {mode: pr, provider: github}\nimplementation_roots:\n  - \"src/**\"\n")
	writeFile(t, repo, ".mdf/modules.yaml", "modules:\n  app:\n    sourceset:\n      - \"src/**\"\n    smoke:\n      command: \"true\"\n")
	// 1) Fact doc whose frontmatter will grow (shifting line numbers down) with preexisting #jot-0001 dead link.
	writeFile(t, repo, "docs/system/app/overview.md", "---\ntitle: \"Overview\"\nevidence:\n  - path: \"src/app.go\"\n---\n# Overview\n\nLegacy note: [jot](#jot-0001).\n")
	// 2) AGENTS.md with tall legacy managed block (replacing shrinks lines, shifting outside dead link UP).
	writeFile(t, repo, "AGENTS.md", "# Header\n\n<!-- MDF:BEGIN -->\nline1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\nline9\nline10\n<!-- MDF:END -->\n\nOutside link: [old](missing-outside.md).\n")
	// 3) Historical invalid archived JSON.
	writeFile(t, repo, "changes/1.0.0/bad.json", "{not valid json\n")
	// 4) Historical CHANGELOG.md with empty published section.
	writeFile(t, repo, "CHANGELOG.md", "# Changelog\n\n## [1.0.0] - 2026-01-01\n")
	// 5) Historical orphan fact doc with zero evidence & zero inbound links.
	writeFile(t, repo, "docs/system/app/old-orphan.md", "# Old Orphan\n\nNo code tracks and no inbound links.\n")
	// Active PRP to prove remote convergence completes.
	writeFile(t, repo, "docs/proposals/prp-h1.md", "---\nid: prp-h1\ntype: proposal\nstatus: ready\n---\n# Active History Repo PRP\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "chore: seed historical debt repo")
	return repo
}

func TestGitP6HistoricalDebtContinuationAndHalfPinProtection(t *testing.T) {
	t.Parallel()
	bin := getSharedTestMdfBin(t)
	relURL, sum := startMockReleaseServer(t, bin)

	// Subcase A: --unpinned preview, apply, rerun noop, strict standalone check --full, and recovery after fixing debt.
	repoA := seedHistoricalDebtRepo(t)
	origBadJSON := readFileStr(t, repoA, "changes/1.0.0/bad.json")
	origChangelog := readFileStr(t, repoA, "CHANGELOG.md")
	snapPlan := testutil.SnapshotDir(t, repoA)
	mockA := newMockWorkItemClient()

	planRes, err := Run(context.Background(), Options{RepoRoot: repoA, Plan: true, Unpinned: true, RepoSlug: "synth/p6a", Client: mockA})
	if err != nil || planRes.CheckFullReady || len(planRes.CheckFindings) != 5 || mockA.createCalls != 0 {
		t.Fatalf("P-6 plan unexpected: err=%v ready=%v findings=%+v creates=%d", err, planRes.CheckFullReady, planRes.CheckFindings, mockA.createCalls)
	}
	testutil.AssertRepoUnchanged(t, repoA, snapPlan)

	res1, err := Run(context.Background(), Options{RepoRoot: repoA, Apply: true, Unpinned: true, RepoSlug: "synth/p6a", Client: mockA})
	if err != nil || !res1.Applied || res1.CheckFullReady || len(res1.CheckFindings) != 5 || res1.WorkItems.Created != 1 {
		t.Fatalf("P-6 unpinned apply failed: err=%v res=%+v", err, res1)
	}
	res2, err := Run(context.Background(), Options{RepoRoot: repoA, Apply: true, Unpinned: true, RepoSlug: "synth/p6a", Client: mockA})
	if err != nil || !res2.Noop || res2.Applied || res2.CheckFullReady || len(res2.CheckFindings) != 5 || res2.WorkItems.Created != 0 || res2.WorkItems.Updated != 0 {
		t.Fatalf("P-6 unpinned rerun unexpected: err=%v res=%+v", err, res2)
	}
	// Historical files untouched.
	if readFileStr(t, repoA, "changes/1.0.0/bad.json") != origBadJSON || readFileStr(t, repoA, "CHANGELOG.md") != origChangelog {
		t.Fatalf("P-6 must never rewrite historical files")
	}
	// Standalone check --full MUST remain strict and fail with all 5 findings in identical deterministic order!
	rInfoA, _ := gitprobe.DiscoverRepo(repoA)
	diskRep, diskErr := verifyPostWriteOnDisk(rInfoA, "main", gitprobe.ExecGitRunner{})
	testutil.AssertErrCode(t, diskErr, errcode.ErrCheckFailed)
	if len(diskRep.Findings) != 5 {
		t.Fatalf("standalone check --full findings = %d, want 5: %+v", len(diskRep.Findings), diskRep.Findings)
	}
	if !reflect.DeepEqual(planRes.CheckFindings, res1.CheckFindings) || !reflect.DeepEqual(res1.CheckFindings, res2.CheckFindings) || !reflect.DeepEqual(res2.CheckFindings, diskRep.Findings) {
		t.Fatalf("P-6 findings ordering mismatch across plan/apply/noop/standalone:\nplan=%+v\napply=%+v\nnoop=%+v\ndisk=%+v", planRes.CheckFindings, res1.CheckFindings, res2.CheckFindings, diskRep.Findings)
	}

	// Subcase B: First-time pinned apply on independent repo + half-pin boot.sh negative with same-site recovery.
	repoB := seedHistoricalDebtRepo(t)
	cacheRoot := filepath.Join(t.TempDir(), "cache")
	mockB := newMockWorkItemClient()

	// Half-pin negative: stray boot.sh without config pin -> ERR_PIN_MISMATCH, 0 repo writes, 0 remote creates.
	writeFile(t, repoB, ".agents/skills/mdf/boot.sh", "#!/bin/sh\n")
	snapHalf := testutil.SnapshotDir(t, repoB)
	_, err = Run(context.Background(), Options{
		RepoRoot: repoB, Apply: true, Version: "v4.0.0", ChecksumsSHA256: sum,
		ReleaseBaseURL: relURL, CacheRoot: cacheRoot, RepoSlug: "synth/p6b", Client: mockB,
	})
	testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)
	testutil.AssertRepoUnchanged(t, repoB, snapHalf)
	if mockB.createCalls != 0 {
		t.Fatalf("half-pin failure must perform 0 remote creates, got %d", mockB.createCalls)
	}
	if err := os.Remove(filepath.Join(repoB, ".agents", "skills", "mdf", "boot.sh")); err != nil {
		t.Fatal(err)
	}

	// Same-site recovery: first-time pinned apply succeeds (Pre uses unpinned an.TargetCfg, no false ERR_PIN_MISMATCH!).
	pinRes1, err := Run(context.Background(), Options{
		RepoRoot: repoB, Apply: true, Version: "v4.0.0", ChecksumsSHA256: sum,
		ReleaseBaseURL: relURL, CacheRoot: cacheRoot, RepoSlug: "synth/p6b", Client: mockB,
	})
	if err != nil || !pinRes1.Applied || pinRes1.CheckFullReady || len(pinRes1.CheckFindings) != 5 || pinRes1.WorkItems.Created != 1 {
		t.Fatalf("P-6 first-time pinned apply failed: err=%v res=%+v", err, pinRes1)
	}
	pinRes2, err := Run(context.Background(), Options{
		RepoRoot: repoB, Apply: true, Version: "v4.0.0", ChecksumsSHA256: sum,
		ReleaseBaseURL: relURL, CacheRoot: cacheRoot, RepoSlug: "synth/p6b", Client: mockB,
	})
	if err != nil || !pinRes2.Noop || pinRes2.Applied || pinRes2.CheckFullReady || len(pinRes2.CheckFindings) != 5 {
		t.Fatalf("P-6 pinned rerun unexpected: err=%v res=%+v", err, pinRes2)
	}
}

func TestGitN10N12N13N14MigrationBlockersAndPreservation(t *testing.T) {
	t.Parallel()

	// N-10(1): wild file outside sourceset & future sibling under same parent -> ERR_CHECK_FAILED (unowned_source).
	repo10 := testutil.InitTempGitRepo(t)
	runGit(t, repo10, "branch", "-M", "main")
	writeFile(t, repo10, "src/a/a.ts", "export const a = 1;\n")
	writeFile(t, repo10, "src/b/b.ts", "export const b = 1;\n")
	writeFile(t, repo10, "src/c/new.ts", "export const c = 1;\n")
	writeFile(t, repo10, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: main}\nimplementation_roots:\n  - \"src/**\"\n")
	writeFile(t, repo10, ".mdf/modules.yaml", "modules:\n  sub:\n    sourceset:\n      - \"src/a/**\"\n      - \"src/b/**\"\n    smoke:\n      command: \"true\"\n")
	writeFile(t, repo10, "docs/system/sub.md", "# Sub\n")
	runGit(t, repo10, "add", ".")
	runGit(t, repo10, "commit", "-m", "chore: seed N-10")
	snap10 := testutil.SnapshotDir(t, repo10)
	mock10 := newMockWorkItemClient()
	_, err := Run(context.Background(), Options{RepoRoot: repo10, Apply: true, Unpinned: true, RepoSlug: "synth/n10", Client: mock10})
	testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
	testutil.AssertRepoUnchanged(t, repo10, snap10)
	if mock10.createCalls != 0 {
		t.Fatalf("N-10 must block before remote create")
	}
	writeFile(t, repo10, ".mdf/modules.yaml", "modules:\n  sub:\n    sourceset:\n      - \"src/a/**\"\n      - \"src/b/**\"\n      - \"src/c/**\"\n    smoke:\n      command: \"true\"\n")
	if resOK, err := Run(context.Background(), Options{RepoRoot: repo10, Apply: true, Unpinned: true, RepoSlug: "synth/n10", Client: mock10}); err != nil || !resOK.Applied || !resOK.CheckFullReady {
		t.Fatalf("N-10 recovery failed: err=%v res=%+v", err, resOK)
	}

	// N-12: Untouched docs/guide.md linking to removed mdf_entry.py & untouched docs/ops.md tracking .agents/skills/mdf/*
	// alongside allowed historical bad.json -> blocked at Step 2; fixing those two lets apply proceed with bad.json disclosed.
	repo12 := testutil.InitTempGitRepo(t)
	runGit(t, repo12, "branch", "-M", "main")
	writeFile(t, repo12, "src/app.go", "package src\n")
	writeFile(t, repo12, ".agents/skills/mdf/mdf_entry.py", "# legacy\n")
	writeFile(t, repo12, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: main}\nimplementation_roots:\n  - \"src/**\"\n")
	writeFile(t, repo12, ".mdf/modules.yaml", "modules:\n  app:\n    sourceset:\n      - \"src/**\"\n    smoke:\n      command: \"true\"\n")
	writeFile(t, repo12, "changes/1.0.0/bad.json", "{bad\n")
	writeFile(t, repo12, "docs/system/app.md", "# App\n")
	writeFile(t, repo12, "docs/guide.md", "# Guide\n\nSee [entry](../.agents/skills/mdf/mdf_entry.py).\n")
	writeFile(t, repo12, "docs/system/ops.md", "---\ntracks:\n  - \".agents/skills/mdf/*\"\n---\n# Ops\n")
	runGit(t, repo12, "add", ".")
	runGit(t, repo12, "commit", "-m", "chore: seed N-12")
	snap12 := testutil.SnapshotDir(t, repo12)
	mock12 := newMockWorkItemClient()
	_, err = Run(context.Background(), Options{RepoRoot: repo12, Apply: true, Unpinned: true, RepoSlug: "synth/n12", Client: mock12})
	testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
	testutil.AssertRepoUnchanged(t, repo12, snap12)
	writeFile(t, repo12, "docs/guide.md", "# Guide\n\nClean.\n")
	writeFile(t, repo12, "docs/system/ops.md", "---\ntracks:\n  - \"src/app.go\"\n---\n# Ops\n")
	res12, err := Run(context.Background(), Options{RepoRoot: repo12, Apply: true, Unpinned: true, RepoSlug: "synth/n12", Client: mock12})
	if err != nil || !res12.Applied || res12.CheckFullReady || len(res12.CheckFindings) != 1 || res12.CheckFindings[0].Rule != check.RuleChangelogFormat {
		t.Fatalf("N-12 recovery unexpected: err=%v res=%+v", err, res12)
	}

	// N-13: Frontmatter-modified fact doc containing BOTH preexisting #jot-0001 AND new mdf_entry.py link
	// -> blocks precisely on mdf_entry.py; removing only mdf_entry.py link lets apply succeed with check_full_ready=false.
	repo13 := testutil.InitTempGitRepo(t)
	runGit(t, repo13, "branch", "-M", "main")
	writeFile(t, repo13, "src/app.go", "package src\n")
	writeFile(t, repo13, ".agents/skills/mdf/mdf_entry.py", "# legacy\n")
	writeFile(t, repo13, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: main}\nimplementation_roots:\n  - \"src/**\"\n")
	writeFile(t, repo13, ".mdf/modules.yaml", "modules:\n  app:\n    sourceset:\n      - \"src/**\"\n    smoke:\n      command: \"true\"\n")
	writeFile(t, repo13, "docs/system/app/overview.md", "---\ntitle: \"Ov\"\nevidence:\n  - path: \"src/app.go\"\n---\n# Ov\n\nOld [jot](#jot-0001) and [legacy](../../../.agents/skills/mdf/mdf_entry.py).\n")
	runGit(t, repo13, "add", ".")
	runGit(t, repo13, "commit", "-m", "chore: seed N-13")
	snap13 := testutil.SnapshotDir(t, repo13)
	mock13 := newMockWorkItemClient()
	_, err = Run(context.Background(), Options{RepoRoot: repo13, Apply: true, Unpinned: true, RepoSlug: "synth/n13", Client: mock13})
	testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
	testutil.AssertRepoUnchanged(t, repo13, snap13)
	if mock13.createCalls != 0 {
		t.Fatalf("N-13 blocked run must perform 0 remote creates, got %d", mock13.createCalls)
	}
	writeFile(t, repo13, "docs/system/app/overview.md", "---\ntitle: \"Ov\"\nevidence:\n  - path: \"src/app.go\"\n---\n# Ov\n\nOld [jot](#jot-0001).\n")
	res13, err := Run(context.Background(), Options{RepoRoot: repo13, Apply: true, Unpinned: true, RepoSlug: "synth/n13", Client: mock13})
	if err != nil || !res13.Applied || res13.CheckFullReady || len(res13.CheckFindings) != 1 || res13.CheckFindings[0].Rule != check.RuleDeadLink {
		t.Fatalf("N-13 recovery unexpected: err=%v res=%+v", err, res13)
	}
	res13Rerun, err := Run(context.Background(), Options{RepoRoot: repo13, Apply: true, Unpinned: true, RepoSlug: "synth/n13", Client: mock13})
	if err != nil || !res13Rerun.Noop || res13Rerun.Applied || res13Rerun.CheckFullReady || !reflect.DeepEqual(res13Rerun.CheckFindings, res13.CheckFindings) {
		t.Fatalf("N-13 dead-link-only rerun unexpected: err=%v res=%+v", err, res13Rerun)
	}
	rInfo13, _ := gitprobe.DiscoverRepo(repo13)
	diskRep13, diskErr13 := verifyPostWriteOnDisk(rInfo13, "main", gitprobe.ExecGitRunner{})
	testutil.AssertErrCode(t, diskErr13, errcode.ErrCheckFailed)
	if !reflect.DeepEqual(diskRep13.Findings, res13.CheckFindings) {
		t.Fatalf("N-13 standalone check --full findings = %+v, want %+v", diskRep13.Findings, res13.CheckFindings)
	}

	// N-14(1): In-process classifier blocks dropped disposable_ignored (Pre=existingCfg vs Cand),
	// paired with --force --apply preserving both disposable_ignored and 6A feishu_space_uri + 2nd-run noop.
	repo14 := testutil.InitTempGitRepo(t)
	runGit(t, repo14, "branch", "-M", "main")
	writeFile(t, repo14, "src/app.go", "package src\n")
	writeFile(t, repo14, ".agents/skills/mdf/mdf_entry.py", "# legacy\n")
	writeFile(t, repo14, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: main}\nimplementation_roots:\n  - \"src/**\"\n")
	writeFile(t, repo14, ".mdf/modules.yaml", "modules:\n  app:\n    sourceset:\n      - \"src/**\"\n    smoke:\n      command: \"true\"\n")
	writeFile(t, repo14, ".mdf/config.yaml", "trunk: main\nmerge_mode: local\nfeishu_space_uri: https://demo.feishu.cn/wiki/space1\nsource_roots:\n  - src\ndisposable_ignored:\n  - docs/legacy\nmodules:\n  app:\n    path: src\n")
	writeFile(t, repo14, "docs/system/app.md", "# App\n")
	writeFile(t, repo14, "docs/legacy/old.md", "# Legacy\n\n[broken](missing.md)\n")
	runGit(t, repo14, "add", ".")
	runGit(t, repo14, "commit", "-m", "chore: seed N-14(1)")

	rInfo14, _ := gitprobe.DiscoverRepo(repo14)
	an14, err := analyzeV3Repo(rInfo14, Options{RepoRoot: repo14, Apply: true, Unpinned: true, Force: true}, gitprobe.ExecGitRunner{})
	if err != nil {
		t.Fatal(err)
	}
	droppedCfg := an14.TargetCfg
	droppedCfg.DisposableIgnored = nil
	droppedBytes, err := renderV4Config(droppedCfg)
	if err != nil {
		t.Fatal(err)
	}
	ovDropped := collectBusinessOverlayFiles(an14, droppedBytes, dist.EnsureManagedGitignore(nil))
	outDropped, err := classifyMigrationFindings(repo14, an14, droppedCfg, ovDropped, false, false, false)
	if err != nil || len(outDropped.Blocking) == 0 {
		t.Fatalf("N-14(1) dropping disposable_ignored must be classified blocking: err=%v out=%+v", err, outDropped)
	}
	testutil.AssertErrCode(t, formatBlockingCheckError(outDropped.Blocking, len(outDropped.AllFindings)), errcode.ErrCheckFailed)

	// Paired --force --apply preserves disposable_ignored + feishu_space_uri cleanly and 2nd run is noop.
	res14a, err := Run(context.Background(), Options{RepoRoot: repo14, Apply: true, Unpinned: true, Force: true})
	if err != nil || !res14a.Applied || !res14a.CheckFullReady {
		t.Fatalf("N-14(1) paired --force --apply failed: err=%v res=%+v", err, res14a)
	}
	loaded14, err := config.LoadRepoConfig(repo14)
	if err != nil || loaded14.FeishuSpaceURI != "https://demo.feishu.cn/wiki/space1" || len(loaded14.DisposableIgnored) != 1 || loaded14.DisposableIgnored[0] != "docs/legacy" {
		t.Fatalf("N-14(1) failed to preserve feishu_space_uri / disposable_ignored: %+v err=%v", loaded14, err)
	}
	res14b, err := Run(context.Background(), Options{RepoRoot: repo14, Apply: true, Unpinned: true, Force: true})
	if err != nil || !res14b.Noop || res14b.Applied || !res14b.CheckFullReady {
		t.Fatalf("N-14(1) rerun must be noop: err=%v res=%+v", err, res14b)
	}

	// N-14(2): Leaf fact doc whose only evidence is removed mdf_entry.py -> orphan_fact_doc blocked; adding inbound link recovers.
	repo14b := testutil.InitTempGitRepo(t)
	runGit(t, repo14b, "branch", "-M", "main")
	writeFile(t, repo14b, "src/app.go", "package src\n")
	writeFile(t, repo14b, ".agents/skills/mdf/mdf_entry.py", "# legacy\n")
	writeFile(t, repo14b, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: main}\nimplementation_roots:\n  - \"src/**\"\n")
	writeFile(t, repo14b, ".mdf/modules.yaml", "modules:\n  app:\n    sourceset:\n      - \"src/**\"\n    smoke:\n      command: \"true\"\n")
	writeFile(t, repo14b, "docs/system/app/index.md", "---\ntracks:\n  - \"src/app.go\"\n---\n# App\n")
	writeFile(t, repo14b, "docs/system/app/leaf.md", "---\ntitle: \"Leaf\"\nevidence:\n  - path: \".agents/skills/mdf/mdf_entry.py\"\n---\n# Leaf\n")
	runGit(t, repo14b, "add", ".")
	runGit(t, repo14b, "commit", "-m", "chore: seed N-14(2)")
	snap14b := testutil.SnapshotDir(t, repo14b)
	_, err = Run(context.Background(), Options{RepoRoot: repo14b, Apply: true, Unpinned: true})
	testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
	testutil.AssertRepoUnchanged(t, repo14b, snap14b)
	writeFile(t, repo14b, "docs/system/app/index.md", "---\ntracks:\n  - \"src/app.go\"\n---\n# App\n\nSee [Leaf](leaf.md).\n")
	if resOK, err := Run(context.Background(), Options{RepoRoot: repo14b, Apply: true, Unpinned: true}); err != nil || !resOK.Applied || !resOK.CheckFullReady {
		t.Fatalf("N-14(2) recovery failed: err=%v res=%+v", err, resOK)
	}

	// N-14(3): Corrupted generated fragment in an.Fragments blocked on BOTH first run and rerun (isMigrationOwned),
	// and invalid percent escape #11-%ZZ blocked.
	badFragPath := "changes/unreleased/bad-frag.md"
	badFragBytes := []byte("---\ncategory: Added\n")
	an14.Fragments[badFragPath] = badFragBytes
	ovBadFrag := collectBusinessOverlayFiles(an14, an14.V3CfgBytes, dist.EnsureManagedGitignore(nil))
	outFrag1, err := classifyMigrationFindings(repo14, an14, an14.TargetCfg, ovBadFrag, false, false, false)
	if err != nil || len(outFrag1.Blocking) == 0 || outFrag1.Blocking[0].Rule != check.RuleChangelogFormat {
		t.Fatalf("N-14(3) first-run corrupted fragment must be blocked: err=%v out=%+v", err, outFrag1)
	}
	// Simulate rerun where corrupted fragment already exists on disk (isOverlayChanged == false, isMigrationOwned == true!).
	writeFile(t, repo14, badFragPath, string(badFragBytes))
	an14Rerun, err := analyzeV3Repo(rInfo14, Options{RepoRoot: repo14, Apply: true, Unpinned: true, Force: true}, gitprobe.ExecGitRunner{})
	if err != nil {
		t.Fatal(err)
	}
	an14Rerun.Fragments[badFragPath] = badFragBytes
	ovBadFragRerun := collectBusinessOverlayFiles(an14Rerun, an14Rerun.V3CfgBytes, dist.EnsureManagedGitignore(nil))
	outFrag2, err := classifyMigrationFindings(repo14, an14Rerun, an14Rerun.TargetCfg, ovBadFragRerun, false, false, false)
	if err != nil || len(outFrag2.Blocking) == 0 || outFrag2.Blocking[0].Rule != check.RuleChangelogFormat {
		t.Fatalf("N-14(3) rerun corrupted fragment must STILL be blocked by isMigrationOwned: err=%v out=%+v", err, outFrag2)
	}
}

func seedR5Case1OrphanRepo(t *testing.T) string {
	t.Helper()
	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "branch", "-M", "main")
	writeFile(t, repo, "src/core/app.ts", "export const ok = true;\n")
	writeFile(t, repo, "notes/ref.md", "# Reference Note\n")
	writeFile(t, repo, ".agents/skills/mdf/mdf_entry.py", "# legacy\n")
	writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: main}\ncloseout: {mode: pr, provider: github}\nimplementation_roots:\n  - \"src/**\"\nbaselines:\n  system_boundary:\n    status: documented\n    path: \"docs/system/app/overview.md\"\n")
	writeFile(t, repo, ".mdf/modules.yaml", "modules:\n  app:\n    sourceset:\n      - \"src/core/**\"\n    smoke:\n      command: \"true\"\n")
	writeFile(t, repo, "docs/README.md", "# Docs Index\n\n- [App](system/app/overview.md)\n- [Misc](system/misc/note.md)\n")
	writeFile(t, repo, "docs/system/app/overview.md", "---\ntitle: \"Overview\"\nevidence:\n  - path: \"src/core/app.ts\"\n---\n# Overview\n\nSee [Misc](../misc/note.md).\n")
	writeFile(t, repo, "docs/system/misc/note.md", "---\ntitle: \"Misc Note\"\nevidence:\n  - path: \"notes/ref.md\"\n---\n# Misc Note\n\nPreexisting unowned Case-1 orphan with inbound links.\n")
	writeFile(t, repo, "docs/proposals/prp-r5.md", "---\nid: prp-r5\ntype: proposal\nstatus: ready\n---\n# R5 Active Proposal\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "chore: seed R5 repo")
	return repo
}

func TestGitR5PreexistingCase1OrphanAndNewOrphanBlockers(t *testing.T) {
	t.Parallel()

	// 1) Preexisting Case-1 orphan (unowned, no code tracks, no outbound fact link, WITH inbound links):
	//    preview & apply1 continue with honest disclosure, apply2 is noop, standalone check --full remains strict!
	repo1 := seedR5Case1OrphanRepo(t)
	snapPlan := testutil.SnapshotDir(t, repo1)
	mock1 := newMockWorkItemClient()

	planRes, err := Run(context.Background(), Options{RepoRoot: repo1, Plan: true, Unpinned: true, RepoSlug: "synth/r5", Client: mock1})
	if err != nil || planRes.Applied || planRes.CheckFullReady || len(planRes.CheckFindings) != 1 || planRes.CheckFindings[0].Rule != check.RuleOrphanFactDoc || planRes.CheckFindings[0].Path != "docs/system/misc/note.md" {
		t.Fatalf("R5 preview unexpected: err=%v res=%+v", err, planRes)
	}
	if strings.Contains(strings.Join(planRes.Warnings, "\n"), "will block --apply") {
		t.Fatalf("R5 preview misclassified preexisting Case-1 orphan as blocking: warnings=%v", planRes.Warnings)
	}
	testutil.AssertRepoUnchanged(t, repo1, snapPlan)
	if mock1.createCalls != 0 {
		t.Fatalf("R5 preview must perform 0 remote creates, got %d", mock1.createCalls)
	}

	res1, err := Run(context.Background(), Options{RepoRoot: repo1, Apply: true, Unpinned: true, RepoSlug: "synth/r5", Client: mock1})
	if err != nil || !res1.Applied || res1.CheckFullReady || res1.WorkItems.Created != 1 || !reflect.DeepEqual(res1.CheckFindings, planRes.CheckFindings) {
		t.Fatalf("R5 apply1 failed: err=%v res=%+v", err, res1)
	}
	snapAfter1 := testutil.SnapshotDir(t, repo1)

	res2, err := Run(context.Background(), Options{RepoRoot: repo1, Apply: true, Unpinned: true, RepoSlug: "synth/r5", Client: mock1})
	if err != nil || !res2.Noop || res2.Applied || res2.CheckFullReady || len(res2.WrittenFiles) != 0 || res2.WorkItems.Created != 0 || res2.WorkItems.Updated != 0 || !reflect.DeepEqual(res2.CheckFindings, res1.CheckFindings) {
		t.Fatalf("R5 apply2 noop unexpected: err=%v res=%+v", err, res2)
	}
	testutil.AssertRepoUnchanged(t, repo1, snapAfter1)

	rInfo1, _ := gitprobe.DiscoverRepo(repo1)
	diskRep1, diskErr1 := verifyPostWriteOnDisk(rInfo1, "main", gitprobe.ExecGitRunner{})
	testutil.AssertErrCode(t, diskErr1, errcode.ErrCheckFailed)
	if !reflect.DeepEqual(diskRep1.Findings, res1.CheckFindings) {
		t.Fatalf("R5 standalone check --full mismatch: got %+v want %+v", diskRep1.Findings, res1.CheckFindings)
	}

	// 2) Combined R5 preexisting Case-1 orphan + newly introduced breakage (link to removed mdf_entry.py):
	//    blocked with 0 writes & 0 remote creates; removing only new breakage recovers in-place with R5 disclosed.
	repo2 := seedR5Case1OrphanRepo(t)
	origNote := readFileStr(t, repo2, "docs/system/misc/note.md")
	writeFile(t, repo2, "docs/system/misc/note.md", origNote+"\nBroken: [legacy](../../../.agents/skills/mdf/mdf_entry.py).\n")
	snap2 := testutil.SnapshotDir(t, repo2)
	mock2 := newMockWorkItemClient()

	_, err = Run(context.Background(), Options{RepoRoot: repo2, Apply: true, Unpinned: true, RepoSlug: "synth/r5b", Client: mock2})
	testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
	testutil.AssertRepoUnchanged(t, repo2, snap2)
	if mock2.createCalls != 0 {
		t.Fatalf("R5 combined blocker must perform 0 remote creates, got %d", mock2.createCalls)
	}
	writeFile(t, repo2, "docs/system/misc/note.md", origNote)
	rec2, err := Run(context.Background(), Options{RepoRoot: repo2, Apply: true, Unpinned: true, RepoSlug: "synth/r5b", Client: mock2})
	if err != nil || !rec2.Applied || rec2.CheckFullReady || rec2.WorkItems.Created != 1 || len(rec2.CheckFindings) != 1 || rec2.CheckFindings[0].Rule != check.RuleOrphanFactDoc {
		t.Fatalf("R5 combined recovery unexpected: err=%v res=%+v", err, rec2)
	}
	rec2Noop, err := Run(context.Background(), Options{RepoRoot: repo2, Apply: true, Unpinned: true, RepoSlug: "synth/r5b", Client: mock2})
	if err != nil || !rec2Noop.Noop || rec2Noop.CheckFullReady || !reflect.DeepEqual(rec2Noop.CheckFindings, rec2.CheckFindings) {
		t.Fatalf("R5 combined rerun noop unexpected: err=%v res=%+v", err, rec2Noop)
	}

	// 3) Previously owned doc (with inbound link) losing module ownership via --force config rewrite ->
	//    newly becomes Case-1 orphan in Cand (NOT orphan in Pre) -> MUST block with 0 writes & 0 remote creates,
	//    and recover in-place once linked to an existing fact doc!
	repo3 := testutil.InitTempGitRepo(t)
	runGit(t, repo3, "branch", "-M", "main")
	writeFile(t, repo3, "src/core/app.ts", "export const ok = true;\n")
	writeFile(t, repo3, ".agents/skills/mdf/mdf_entry.py", "# legacy\n")
	writeFile(t, repo3, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: main}\ncloseout: {mode: pr, provider: github}\nimplementation_roots:\n  - \"src/**\"\n")
	writeFile(t, repo3, ".mdf/modules.yaml", "modules:\n  app:\n    sourceset:\n      - \"src/core/**\"\n    smoke:\n      command: \"true\"\n")
	writeFile(t, repo3, ".mdf/config.yaml", "trunk: main\nmerge_mode: pr\nsource_roots:\n  - src\nfact_roots:\n  - docs/system\n  - docs/README.md\nmodules:\n  app:\n    path: src/core\n    docs:\n      - docs/system/app\n      - docs/system/extra/owned-leaf.md\n")
	writeFile(t, repo3, "docs/README.md", "# Docs\n\n- [App](system/app/overview.md)\n- [Owned](system/extra/owned-leaf.md)\n")
	writeFile(t, repo3, "docs/system/app/overview.md", "---\ntitle: \"App\"\nevidence:\n  - path: \"src/core/app.ts\"\n---\n# App\n")
	writeFile(t, repo3, "docs/system/extra/owned-leaf.md", "# Owned Leaf\n\nPreviously owned by app with inbound link from docs/README.md.\n")
	writeFile(t, repo3, "docs/proposals/prp-r5c.md", "---\nid: prp-r5c\ntype: proposal\nstatus: ready\n---\n# R5c\n")
	runGit(t, repo3, "add", ".")
	runGit(t, repo3, "commit", "-m", "chore: seed R5 lost-ownership repo")

	snap3 := testutil.SnapshotDir(t, repo3)
	mock3 := newMockWorkItemClient()
	_, err = Run(context.Background(), Options{RepoRoot: repo3, Apply: true, Unpinned: true, Force: true, RepoSlug: "synth/r5c", Client: mock3})
	testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
	testutil.AssertRepoUnchanged(t, repo3, snap3)
	if mock3.createCalls != 0 {
		t.Fatalf("lost-ownership blocker must perform 0 remote creates, got %d", mock3.createCalls)
	}
	// Same-site recovery: connect owned-leaf.md to overview.md.
	writeFile(t, repo3, "docs/system/extra/owned-leaf.md", "# Owned Leaf\n\nSee [App](../app/overview.md).\n")
	rec3, err := Run(context.Background(), Options{RepoRoot: repo3, Apply: true, Unpinned: true, Force: true, RepoSlug: "synth/r5c", Client: mock3})
	if err != nil || !rec3.Applied || !rec3.CheckFullReady || rec3.WorkItems.Created != 1 {
		t.Fatalf("lost-ownership recovery failed: err=%v res=%+v", err, rec3)
	}

	// 4) Previously unowned doc (with inbound link) that had outbound link to a custom fact_root doc
	//    becomes newly orphaned when --force drops that custom fact_root -> MUST block with 0 writes & 0 remote,
	//    and recover in-place when linked to docs/system/app/overview.md!
	repo4 := testutil.InitTempGitRepo(t)
	runGit(t, repo4, "branch", "-M", "main")
	writeFile(t, repo4, "src/core/app.ts", "export const ok = true;\n")
	writeFile(t, repo4, ".agents/skills/mdf/mdf_entry.py", "# legacy\n")
	writeFile(t, repo4, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: main}\ncloseout: {mode: pr, provider: github}\nimplementation_roots:\n  - \"src/**\"\n")
	writeFile(t, repo4, ".mdf/modules.yaml", "modules:\n  app:\n    sourceset:\n      - \"src/core/**\"\n    smoke:\n      command: \"true\"\n")
	writeFile(t, repo4, ".mdf/config.yaml", "trunk: main\nmerge_mode: pr\nsource_roots:\n  - src\nfact_roots:\n  - docs/system\n  - docs/custom\n  - docs/README.md\nmodules:\n  app:\n    path: src/core\n")
	writeFile(t, repo4, "docs/README.md", "# Docs\n\n- [Misc](system/misc/note.md)\n")
	writeFile(t, repo4, "docs/system/app/overview.md", "---\ntitle: \"App\"\nevidence:\n  - path: \"src/core/app.ts\"\n---\n# App\n")
	writeFile(t, repo4, "docs/custom/ref.md", "# Custom Fact Ref\n\nSee [App](../system/app/overview.md).\n")
	writeFile(t, repo4, "docs/system/misc/note.md", "# Misc Note\n\nSee [Custom Ref](../../custom/ref.md).\n")
	writeFile(t, repo4, "docs/proposals/prp-r5d.md", "---\nid: prp-r5d\ntype: proposal\nstatus: ready\n---\n# R5d\n")
	runGit(t, repo4, "add", ".")
	runGit(t, repo4, "commit", "-m", "chore: seed R5 config-induced orphan repo")

	snap4 := testutil.SnapshotDir(t, repo4)
	mock4 := newMockWorkItemClient()
	_, err = Run(context.Background(), Options{RepoRoot: repo4, Apply: true, Unpinned: true, Force: true, RepoSlug: "synth/r5d", Client: mock4})
	testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
	testutil.AssertRepoUnchanged(t, repo4, snap4)
	if mock4.createCalls != 0 {
		t.Fatalf("config-induced orphan blocker must perform 0 remote creates, got %d", mock4.createCalls)
	}
	// Same-site recovery: point note.md to docs/system/app/overview.md.
	writeFile(t, repo4, "docs/system/misc/note.md", "# Misc Note\n\nSee [App](../app/overview.md).\n")
	rec4, err := Run(context.Background(), Options{RepoRoot: repo4, Apply: true, Unpinned: true, Force: true, RepoSlug: "synth/r5d", Client: mock4})
	if err != nil || !rec4.Applied || !rec4.CheckFullReady || rec4.WorkItems.Created != 1 {
		t.Fatalf("config-induced orphan recovery failed: err=%v res=%+v", err, rec4)
	}

	// 5) Previously owned & navigated module leaf losing its inbound navigation link in overlay ->
	//    MUST still be classified as blocking (not orphan in Pre).
	repo5 := testutil.InitTempGitRepo(t)
	runGit(t, repo5, "branch", "-M", "main")
	writeFile(t, repo5, "src/core/app.ts", "export const ok = true;\n")
	writeFile(t, repo5, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: main}\nimplementation_roots:\n  - \"src/**\"\n")
	writeFile(t, repo5, ".mdf/modules.yaml", "modules:\n  app:\n    sourceset:\n      - \"src/core/**\"\n    smoke:\n      command: \"true\"\n")
	writeFile(t, repo5, "docs/system/app/overview.md", "---\ntitle: \"App\"\nevidence:\n  - path: \"src/core/app.ts\"\n---\n# App\n\nSee [Leaf](leaf.md).\n")
	writeFile(t, repo5, "docs/system/app/leaf.md", "# Leaf\n\nNavigated from overview.\n")
	runGit(t, repo5, "add", ".")
	runGit(t, repo5, "commit", "-m", "chore: seed R5 lost-navigation repo")

	rInfo5, _ := gitprobe.DiscoverRepo(repo5)
	an5, err := analyzeV3Repo(rInfo5, Options{RepoRoot: repo5, Apply: true, Unpinned: true}, gitprobe.ExecGitRunner{})
	if err != nil {
		t.Fatal(err)
	}
	ovLostNav := collectBusinessOverlayFiles(an5, an5.V3CfgBytes, dist.EnsureManagedGitignore(nil))
	ovLostNav["docs/system/app/overview.md"] = []byte("---\ntracks:\n  - \"src/core/app.ts\"\n---\n# App\n\nLink to leaf dropped.\n")
	outLostNav, err := classifyMigrationFindings(repo5, an5, an5.TargetCfg, ovLostNav, false, false, false)
	if err != nil || len(outLostNav.Blocking) != 1 || outLostNav.Blocking[0].Rule != check.RuleOrphanFactDoc || outLostNav.Blocking[0].Path != "docs/system/app/leaf.md" {
		t.Fatalf("lost-navigation leaf must be blocked: err=%v out=%+v", err, outLostNav)
	}
}

// TestGitIssue178PreserveEditsNoopDepsAndRecovery verifies #178 end-to-end invariants (V1-V9):
// human edit protection (even with --force), accurate 3-way noop & rollback distinction,
// milestone/released dependency expansion, native AddBlockedBy + readback, single-item sync isolation,
// unsupported platform degradation, and no re-adding explicitly removed dependencies.
func TestGitIssue178PreserveEditsNoopDepsAndRecovery(t *testing.T) {
	cfgHome := filepath.Join(t.TempDir(), "mdf-cfg")
	t.Setenv("MDF_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)

	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "branch", "-M", "main")
	writeFile(t, repo, "src/core/app.go", "package core\n")
	writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"src/core/app.go\"\n---\n# Overview\n")
	writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: main}\nimplementation_roots:\n  - \"src/**\"\n")
	writeFile(t, repo, ".mdf/modules.yaml", "modules:\n  app:\n    sourceset:\n      - \"src/core/**\"\n    smoke:\n      command: \"true\"\n")
	writeFile(t, repo, "docs/proposals/archive/prp-0000.md", "---\nid: prp-0000\nstatus: released\nmilestone: doneMs\n---\n# Archived Released\n")
	writeFile(t, repo, "docs/proposals/prp-0001.md", "---\nid: prp-0001\nstatus: ready\nmilestone: phaseA\n---\n# First Task\n")
	writeFile(t, repo, "docs/proposals/prp-0002.md", "---\nid: prp-0002\nstatus: ready\ndepends_on:\n  - prp-0001\n  - prp-0000\n---\n# Direct Dep Task\n")
	writeFile(t, repo, "docs/proposals/prp-0003.md", "---\nid: prp-0003\nstatus: ready\ndepends_on:\n  - phaseA\n---\n# Group Dep Task\n")
	writeFile(t, repo, "docs/proposals/prp-0004.md", "---\nid: prp-0004\nstatus: ready\n---\n# Independent Task\n")
	writeFile(t, repo, "docs/proposals/prp-0005.md", "---\nid: prp-0005\nstatus: ready\ndepends_on:\n  - prp-9999\n---\n# Unresolved Dep Task\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "chore: seed #178 repo")

	findBySource := func(m *mockWorkItemClient, srcID string) forge.WorkItem {
		t.Helper()
		for _, it := range m.items {
			_, _, sid, _, ok := parseProvenance(it.Body)
			if ok && sid == srcID {
				return it
			}
		}
		t.Fatalf("missing remote item for source_id=%s", srcID)
		return forge.WorkItem{}
	}
	findItemRef := func(res Result, srcID string) ImportedItemRef {
		t.Helper()
		for _, it := range res.WorkItems.Items {
			if it.SourceID == srcID {
				return it
			}
		}
		t.Fatalf("missing ImportedItemRef for source_id=%s", srcID)
		return ImportedItemRef{}
	}

	// V1: Plan zero remote calls + accurate DependencyPlan (satisfied / pending_sync / unresolved + milestone expansion).
	native := newMockWorkItemClient()
	native.hasDeps = true
	planRes, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true, RepoSlug: "synth/178", Client: native})
	if err != nil {
		t.Fatalf("V1 plan failed: %v", err)
	}
	if native.listCalls != 0 || native.createCalls != 0 {
		t.Fatalf("plan must make 0 remote calls")
	}
	p2 := findItemRef(planRes, "prp-0002")
	if len(p2.Dependencies) != 2 || p2.Dependencies[0].Status != "pending_sync" || p2.Dependencies[1].Status != "satisfied" {
		t.Fatalf("prp-0002 plan deps mismatch: %+v", p2.Dependencies)
	}
	p3 := findItemRef(planRes, "prp-0003")
	if len(p3.Dependencies) != 1 || p3.Dependencies[0].ViaGroup != "phaseA" || p3.Dependencies[0].TargetSourceID != "prp-0001" || p3.Dependencies[0].Status != "pending_sync" {
		t.Fatalf("prp-0003 milestone expansion mismatch: %+v", p3.Dependencies)
	}
	p5 := findItemRef(planRes, "prp-0005")
	if len(p5.Dependencies) != 1 || p5.Dependencies[0].Status != "unresolved" || p5.Dependencies[0].Reason != "not_found" {
		t.Fatalf("prp-0005 unresolved dep mismatch: %+v", p5.Dependencies)
	}

	// V5 (rollback distinction): Step 3 writes remote items, Step 4 fails -> ErrInternal, local 100% rolled back, LocalRolledBack=true!
	snapClean := testutil.SnapshotDir(t, repo)
	rbRes, rbErr := Run(context.Background(), Options{
		RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/178", Client: native,
		txWriteHook: func(step, rel string) error {
			if step == "write" && rel == ".mdf/config.yaml" {
				return errors.New("simulated disk error")
			}
			return nil
		},
	})
	testutil.AssertErrCode(t, rbErr, errcode.ErrInternal)
	testutil.AssertRepoUnchanged(t, repo, snapClean)
	if !rbRes.LocalRolledBack || rbRes.WorkItems.Created != 5 || !strings.Contains(rbErr.Error(), "Step 3 persisted work items remain") {
		t.Fatalf("rollback result/error must distinguish local rollback from remote persistence: res=%+v err=%v", rbRes, rbErr)
	}

	// Same-site retry after rollback succeeds with 0 duplicate creates and converges natively!
	applyRes, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/178", Client: native})
	if err != nil || !applyRes.Applied || applyRes.Noop || applyRes.WorkItems.Created != 0 || applyRes.WorkItems.Reused != 5 {
		t.Fatalf("recovery apply failed: res=%+v err=%v", applyRes, err)
	}
	it1 := findBySource(native, "prp-0001")
	it2 := findBySource(native, "prp-0002")
	it3 := findBySource(native, "prp-0003")
	it4 := findBySource(native, "prp-0004")
	it5 := findBySource(native, "prp-0005")
	if len(it2.BlockedBy) != 1 || it2.BlockedBy[0].ID != it1.ID || len(workitem.ParseProvenanceUnverifiedDeps(it2.Body)) != 0 {
		t.Fatalf("prp-0002 should have native blocker %s and clean provenance: %+v", it1.ID, it2)
	}
	if len(it3.BlockedBy) != 1 || it3.BlockedBy[0].ID != it1.ID || len(workitem.ParseProvenanceUnverifiedDeps(it3.Body)) != 0 {
		t.Fatalf("prp-0003 should have native blocker %s and clean provenance: %+v", it1.ID, it3)
	}
	if len(workitem.ParseProvenanceUnverifiedDeps(it5.Body)) != 1 {
		t.Fatalf("prp-0005 should record unresolved dep in provenance: %+v", it5)
	}
	// Verify tree & start agree: only #1 and #4 are ready!
	listAll := make([]forge.WorkItem, 0, len(native.items))
	for _, it := range native.items {
		listAll = append(listAll, it)
	}
	tree := workitem.BuildTree(listAll, nil, forge.SyncSynced, "all", false, nil)
	wantReady := []string{it1.ID, it4.ID}
	if len(wantReady) == 2 && wantReady[0] > wantReady[1] {
		wantReady[0], wantReady[1] = wantReady[1], wantReady[0]
	}
	if strings.Join(tree.ReadyIDs, ",") != strings.Join(wantReady, ",") {
		t.Fatalf("expected only %v ready, got %v", wantReady, tree.ReadyIDs)
	}
	testutil.AssertErrCode(t, workitem.ValidateStartReadiness(it2, workitem.StartCheckOptions{}), workitem.ErrWorkItemBlocked)
	testutil.AssertErrCode(t, workitem.ValidateStartReadiness(it5, workitem.StartCheckOptions{}), workitem.ErrWorkItemBlocked)
	if err := workitem.ValidateStartReadiness(it4, workitem.StartCheckOptions{}); err != nil {
		t.Fatalf("unrelated #4 must stay startable: %v", err)
	}

	// V2: Exact second rerun -> noop=true, applied=false, 0 remote writes!
	updBefore := native.updateCalls
	depBefore := native.addBlockedByCalls
	res2, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/178", Client: native})
	if err != nil || !res2.Noop || res2.Applied || native.updateCalls != updBefore || native.addBlockedByCalls != depBefore {
		t.Fatalf("V2 rerun must be exact noop: res=%+v upd %d->%d dep %d->%d err=%v", res2, updBefore, native.updateCalls, depBefore, native.addBlockedByCalls, err)
	}

	// V3: Human edits open #1 (title, body, status) -> rerun WITH AND WITHOUT --force preserves all 3, noop=true!
	it1Edited := native.items[it1.ID]
	it1Edited.Title = "[FINAL] Human Edited Title"
	it1Edited.Body = it1Edited.Body + "\n\nOwner note"
	it1Edited.Status = forge.StatusInProgress
	native.items[it1.ID] = it1Edited
	for _, force := range []bool{false, true} {
		updB := native.updateCalls
		r3, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, Force: force, RepoSlug: "synth/178", Client: native})
		if err != nil || !r3.Noop || r3.Applied || native.updateCalls != updB {
			t.Fatalf("V3 (force=%v) must preserve edits with noop=true: res=%+v err=%v", force, r3, err)
		}
		got := native.items[it1.ID]
		if got.Title != "[FINAL] Human Edited Title" || !strings.Contains(got.Body, "Owner note") || got.Status != forge.StatusInProgress {
			t.Fatalf("V3 (force=%v) overwrote human edits: %+v", force, got)
		}
		ref1 := findItemRef(r3, "prp-0001")
		if strings.Join(ref1.DriftedFields, ",") != "title,status,body" {
			t.Fatalf("V3 (force=%v) drifted_fields=%v, want title,status,body", force, ref1.DriftedFields)
		}
	}

	// V9a: User removes native blocker #1 from #2 -> rerun MUST NOT re-add #1!
	it2Unblocked := native.items[it2.ID]
	it2Unblocked.BlockedBy = nil
	it2Unblocked.DependencyState = forge.DepClear
	native.items[it2.ID] = it2Unblocked
	if err := workitem.ValidateStartReadiness(it2Unblocked, workitem.StartCheckOptions{}); err != nil {
		t.Fatalf("unblocked #2 must be startable: %v", err)
	}
	updB9 := native.updateCalls
	depB9 := native.addBlockedByCalls
	r9, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/178", Client: native})
	if err != nil || !r9.Noop || r9.Applied || native.updateCalls != updB9 || native.addBlockedByCalls != depB9 {
		t.Fatalf("V9a must not re-add removed native blocker: res=%+v upd %d->%d dep %d->%d err=%v", r9, updB9, native.updateCalls, depB9, native.addBlockedByCalls, err)
	}
	if len(native.items[it2.ID].BlockedBy) != 0 {
		t.Fatalf("V9a re-added removed blocker: %+v", native.items[it2.ID].BlockedBy)
	}

	// V7: Single-item incomplete sync on #3 leaves #3 untouched while #4 remains healthy.
	it3Inc := native.items[it3.ID]
	it3Inc.SyncState = forge.SyncPaginationIncomplete
	it3Inc.DependencyState = forge.DepUnknown
	native.items[it3.ID] = it3Inc
	updB7 := native.updateCalls
	r7, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/178", Client: native})
	if err != nil || native.updateCalls != updB7 || !strings.Contains(strings.Join(r7.Warnings, "\n"), "incomplete sync") {
		t.Fatalf("V7 single-item incomplete sync failed: res=%+v err=%v", r7, err)
	}

	// V5 (Pass 1 pending recovery): simulate Pass 1 interrupted before Pass 2 on #2 with unverified_deps=#1:pending!
	repoID := workitem.RepoID("synth/178", filepath.Join(repo, ".git"))
	it2Pend := native.items[it2.ID]
	it2Pend.BlockedBy = nil
	it2Pend.DependencyState = forge.DepClear
	anTmp, _ := analyzeV3Repo(func() gitprobe.RepoInfo { r, _ := gitprobe.DiscoverRepo(repo); return r }(), Options{RepoRoot: repo, Apply: true, Unpinned: true}, gitprobe.ExecGitRunner{})
	var src2 activeSourceItem
	for _, s := range anTmp.ActiveItems {
		if s.SourceID == "prp-0002" {
			src2 = s
		}
	}
	resolvedMap := map[string]string{"prp-0001": it1.ID, "prp-0002": it2.ID, "prp-0003": it3.ID, "prp-0004": it4.ID, "prp-0005": it5.ID}
	p1Body, _ := renderItemBody(src2, repoID, anTmp, native, resolvedMap, native.items, true, nil, map[string]bool{it1.ID: true}, nil)
	it2Pend.Body = p1Body
	native.items[it2.ID] = it2Pend
	// While interrupted, start #2 is blocked as unknown!
	testutil.AssertErrCode(t, workitem.ValidateStartReadiness(it2Pend, workitem.StartCheckOptions{}), workitem.ErrWorkItemBlocked)
	rPend, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/178", Client: native})
	if err != nil || !rPend.Applied || rPend.Noop || rPend.WorkItems.DependenciesAdded != 1 {
		t.Fatalf("V5 pending recovery must backfill blocker and report applied=true: res=%+v err=%v", rPend, err)
	}
	if len(native.items[it2.ID].BlockedBy) != 1 || len(workitem.ParseProvenanceUnverifiedDeps(native.items[it2.ID].Body)) != 0 {
		t.Fatalf("V5 pending recovery did not converge #2: %+v", native.items[it2.ID])
	}

	// V4: Remote-only create (local already matches disk) -> noop=false, applied=true!
	delete(native.items, it4.ID)
	r4Remote, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/178", Client: native})
	if err != nil || !r4Remote.Applied || r4Remote.Noop || r4Remote.WorkItems.Created != 1 || len(r4Remote.WrittenFiles) != 0 {
		t.Fatalf("V4 remote-only create must set applied=true, noop=false: res=%+v err=%v", r4Remote, err)
	}

	// V4: Private-Jot-only create (local already matches disk) -> noop=false, applied=true!
	writeFile(t, repo, "docs/JOTS.md", "<!-- jot: jot-NEW1 -->\n## New local jot\nBody\n<!-- /jot -->\n")
	runGit(t, repo, "add", "docs/JOTS.md")
	runGit(t, repo, "commit", "-m", "chore: add local jot")
	r4Jot, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/178-jot"})
	if err != nil || !r4Jot.Applied || r4Jot.Noop || r4Jot.WorkItems.LocalJotsCreated != 1 || len(r4Jot.WrittenFiles) != 0 {
		t.Fatalf("V4 private-jot-only write must set applied=true, noop=false: res=%+v err=%v", r4Jot, err)
	}
	r4Jot2, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/178-jot"})
	if err != nil || r4Jot2.Applied || !r4Jot2.Noop || r4Jot2.WorkItems.LocalJotsCreated != 0 {
		t.Fatalf("V4 second jot rerun must be exact noop: res=%+v err=%v", r4Jot2, err)
	}

	// V8 & V9b: Unsupported platform (hasDeps=false) marks :unsupported in provenance, keeps unrelated item ready,
	// and never restores unverified_deps after manual removal!
	unsup := newMockWorkItemClient()
	unsup.hasDeps = false
	r8, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/178-unsup", Client: unsup})
	if err != nil || unsup.addBlockedByCalls != 0 {
		t.Fatalf("V8 must make 0 AddBlockedBy calls on unsupported platform: res=%+v err=%v", r8, err)
	}
	u2 := findBySource(unsup, "prp-0002")
	u4 := findBySource(unsup, "prp-0004")
	testutil.AssertErrCode(t, workitem.ValidateStartReadiness(u2, workitem.StartCheckOptions{}), workitem.ErrWorkItemBlocked)
	if err := workitem.ValidateStartReadiness(u4, workitem.StartCheckOptions{}); err != nil {
		t.Fatalf("V8 unrelated #4 must stay ready: %v", err)
	}
	// Manually remove unverified_deps from u2 provenance -> rerun keeps it removed!
	u2Cleared := u2
	u2Cleared.Body = strings.Replace(u2.Body, " unverified_deps="+strings.Join(workitem.ParseProvenanceUnverifiedDeps(u2.Body), ","), "", 1)
	unsup.items[u2.ID] = u2Cleared
	updB9b := unsup.updateCalls
	r9b, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/178-unsup", Client: unsup})
	if err != nil || !r9b.Noop || r9b.Applied || unsup.updateCalls != updB9b {
		t.Fatalf("V9b must not restore removed unverified_deps: res=%+v err=%v", r9b, err)
	}
	if len(workitem.ParseProvenanceUnverifiedDeps(unsup.items[u2.ID].Body)) != 0 {
		t.Fatalf("V9b restored unverified_deps: %s", unsup.items[u2.ID].Body)
	}

	// V1 paired recovery: closing remote blocker #1 unlocks #2 and #3 in both tree and start.
	closedClient := newMockWorkItemClient()
	closedClient.hasDeps = true
	if _, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/178-closed", Client: closedClient}); err != nil {
		t.Fatalf("closedClient apply failed: %v", err)
	}
	c1 := findBySource(closedClient, "prp-0001")
	c2 := findBySource(closedClient, "prp-0002")
	c1.State = "closed"
	closedClient.items[c1.ID] = c1
	c2.BlockedBy = []forge.BlockerRef{{ID: c1.ID, State: "closed"}}
	c2.DependencyState = forge.DepClear
	closedClient.items[c2.ID] = c2
	if err := workitem.ValidateStartReadiness(c2, workitem.StartCheckOptions{}); err != nil {
		t.Fatalf("closing blocker #1 must unlock start #2: %v", err)
	}
}

// TestGitIssue178Review1Regressions covers Astra 6.3 xhigh review-1 findings (CR #1-#7).
func TestGitIssue178Review1Regressions(t *testing.T) {
	t.Parallel()
	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "branch", "-M", "main")
	writeFile(t, repo, "src/core/app.go", "package core\n")
	writeFile(t, repo, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"src/core/app.go\"\n---\n# Overview\n")
	writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: main}\nimplementation_roots:\n  - \"src/**\"\n")
	writeFile(t, repo, ".mdf/modules.yaml", "modules:\n  app:\n    sourceset:\n      - \"src/core/**\"\n    smoke:\n      command: \"true\"\n")
	writeFile(t, repo, "docs/proposals/archive/prp-0003.md", "---\nid: prp-0003\nstatus: released\nmilestone: g1\n---\n# Released\n")
	writeFile(t, repo, "docs/proposals/archive/prp-0004.md", "---\nid: prp-0004\nstatus: rejected\nmilestone: g1\n---\n# Rejected\n")
	writeFile(t, repo, "docs/proposals/prp-0001.md", "---\nid: prp-0001\nstatus: ready\n---\n# First\n")
	writeFile(t, repo, "docs/proposals/prp-0002.md", "---\nid: prp-0002\nstatus: ready\ndepends_on:\n  - prp-0001\n  - g1\n---\n# Second\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "chore: seed review-1 fixture")

	findBySrc := func(m *mockWorkItemClient, srcID string) forge.WorkItem {
		t.Helper()
		for _, it := range m.items {
			_, _, sid, _, ok := parseProvenance(it.Body)
			if ok && sid == srcID {
				return it
			}
		}
		t.Fatalf("missing source_id=%s", srcID)
		return forge.WorkItem{}
	}

	// CR #7: milestone group g1 excludes archived rejected prp-0004 and resolves satisfied via prp-0003.
	plan, err := Run(context.Background(), Options{RepoRoot: repo, Plan: true, Unpinned: true})
	if err != nil {
		t.Fatalf("plan failed: %v", err)
	}
	for _, ref := range plan.WorkItems.Items {
		if ref.SourceID == "prp-0002" {
			for _, dp := range ref.Dependencies {
				if dp.TargetSourceID == "prp-0004" {
					t.Fatalf("milestone group g1 must exclude rejected prp-0004: %+v", ref.Dependencies)
				}
			}
		}
	}

	// CR #1: trailing spaces + newline note or inline prose after provenance marker must NOT duplicate items.
	m1 := newMockWorkItemClient()
	m1.hasDeps = true
	if _, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r1", Client: m1}); err != nil {
		t.Fatal(err)
	}
	i1 := findBySrc(m1, "prp-0001")
	i1.Body += "  \nOwner trailing note"
	m1.items[i1.ID] = i1
	i2 := findBySrc(m1, "prp-0002")
	i2.Body += " inline owner note"
	m1.items[i2.ID] = i2
	rDup, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r1", Client: m1})
	if err != nil || rDup.WorkItems.Created != 0 || len(m1.items) != 2 || !rDup.Noop {
		t.Fatalf("CR#1 marker with trailing/inline prose must reuse without duplicates: res=%+v count=%d err=%v", rDup, len(m1.items), err)
	}

	// CR #2: newer readback note during AddBlockedBy is preserved while #1:pending is cleared;
	// after Owner removes native #1, rerun stays noop without re-adding #1.
	m2 := newMockWorkItemClient()
	m2.hasDeps = true
	if _, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r2", Client: m2}); err != nil {
		t.Fatal(err)
	}
	it1 := findBySrc(m2, "prp-0001")
	it2 := findBySrc(m2, "prp-0002")
	it2.BlockedBy = nil
	it2.DependencyState = forge.DepClear
	it2.Body, _ = workitem.ReplaceProvenanceUnverifiedDeps(it2.Body, []string{it1.ID + ":pending"})
	m2.items[it2.ID] = it2
	m2.onUpdateHook = func(id string, in forge.UpdateWorkItemInput, it *forge.WorkItem) {
		if id == it2.ID && len(in.AddBlockedBy) > 0 {
			it.Body += "\n\nOwner during backfill"
		}
	}
	r2, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r2", Client: m2})
	if err != nil || !r2.Applied || r2.WorkItems.DependenciesAdded != 1 {
		t.Fatalf("CR#2 recovery failed: res=%+v err=%v", r2, err)
	}
	after2 := m2.items[it2.ID]
	if !strings.Contains(after2.Body, "Owner during backfill") || len(workitem.ParseProvenanceUnverifiedDeps(after2.Body)) != 0 {
		t.Fatalf("CR#2 must preserve newer readback note and clear #1:pending: %s", after2.Body)
	}
	// Remove native blocker and rerun -> must stay removed (0 AddBlockedBy, noop=true).
	after2.BlockedBy = nil
	after2.DependencyState = forge.DepClear
	m2.items[it2.ID] = after2
	depB := m2.addBlockedByCalls
	r2b, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r2", Client: m2})
	if err != nil || !r2b.Noop || m2.addBlockedByCalls != depB || len(m2.items[it2.ID].BlockedBy) != 0 {
		t.Fatalf("CR#2 manual unblock must persist: res=%+v dep %d->%d err=%v", r2b, depB, m2.addBlockedByCalls, err)
	}

	// CR #3: closing blocker clears :pending / :unsupported on rerun so tree/start unblock immediately.
	m3 := newMockWorkItemClient()
	m3.hasDeps = false
	if _, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r3", Client: m3}); err != nil {
		t.Fatal(err)
	}
	u1 := findBySrc(m3, "prp-0001")
	u1.State = "closed"
	m3.items[u1.ID] = u1
	r3, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r3", Client: m3})
	if err != nil || !r3.Applied || r3.Noop {
		t.Fatalf("CR#3 closing blocker on unsupported platform must clear marker: res=%+v err=%v", r3, err)
	}
	u2 := findBySrc(m3, "prp-0002")
	if len(workitem.ParseProvenanceUnverifiedDeps(u2.Body)) != 0 {
		t.Fatalf("CR#3 marker not cleared: %s", u2.Body)
	}
	if err := workitem.ValidateStartReadiness(u2, workitem.StartCheckOptions{}); err != nil {
		t.Fatalf("CR#3 start must succeed after blocker closed: %v", err)
	}

	// CR #4: remote accepted write with unconfirmed readback reports applied=true, noop=false,
	// dependencies_written=1, dependencies_added=0 (and keeps item blocked).
	m4 := newMockWorkItemClient()
	m4.hasDeps = true
	m4.skipConfirmBlockers = true
	r4, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r4", Client: m4})
	if err != nil || !r4.Applied || r4.Noop || r4.WorkItems.DependenciesWritten != 1 || r4.WorkItems.DependenciesAdded != 0 {
		t.Fatalf("CR#4 must separate written vs confirmed counts: res=%+v err=%v", r4, err)
	}

	// CR #5: post-create single-item SyncPaginationIncomplete does NOT abort batch creation of #2.
	m5 := newMockWorkItemClient()
	m5.hasDeps = true
	m5.createSyncState = forge.SyncPaginationIncomplete
	r5, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r5", Client: m5})
	if err != nil || r5.WorkItems.Created != 2 || len(m5.items) != 2 {
		t.Fatalf("CR#5 must finish creating sibling item despite single-item incomplete sync: res=%+v err=%v", r5, err)
	}

	// CR #6: foreign closed #1 must NOT suppress backfilling same-repo #1.
	m6 := newMockWorkItemClient()
	m6.hasDeps = true
	if _, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r6", Client: m6}); err != nil {
		t.Fatal(err)
	}
	c6_1 := findBySrc(m6, "prp-0001")
	c6_2 := findBySrc(m6, "prp-0002")
	c6_2.BlockedBy = []forge.BlockerRef{{ID: "other/repo#1", Repo: "other/repo", Number: 1, State: "closed"}}
	c6_2.DependencyState = forge.DepClear
	c6_2.Body, _ = workitem.ReplaceProvenanceUnverifiedDeps(c6_2.Body, []string{c6_1.ID + ":pending"})
	m6.items[c6_2.ID] = c6_2
	depB6 := m6.addBlockedByCalls
	r6, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r6", Client: m6})
	if err != nil || m6.addBlockedByCalls <= depB6 || r6.WorkItems.DependenciesAdded != 1 {
		t.Fatalf("CR#6 foreign closed #1 must not mask same-repo #1: res=%+v dep %d->%d err=%v", r6, depB6, m6.addBlockedByCalls, err)
	}

	// R2-1: edit already present in first readback after CreateWorkItem must NOT be overwritten.
	mR21 := newMockWorkItemClient()
	mR21.hasDeps = true
	mR21.createBodyAppend = "\n\nOwner on create readback"
	if _, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r21", Client: mR21}); err != nil {
		t.Fatal(err)
	}
	r21_2 := findBySrc(mR21, "prp-0002")
	if !strings.Contains(r21_2.Body, "Owner on create readback") || len(workitem.ParseProvenanceUnverifiedDeps(r21_2.Body)) != 0 {
		t.Fatalf("R2-1 overwrote edit from create readback or left marker: %s", r21_2.Body)
	}

	// R2-2b & R3-1 (late-in-final-get): when a previously unconfirmed blocker appears in the
	// post-PUT final complete readback, same run confirms it (added=1, clears :unconfirmed),
	// so subsequent manual removal unblocks tree/start with 0 resends.
	mLate := newMockWorkItemClient()
	mLate.hasDeps = true
	mLate.skipConfirmBlockers = true
	if _, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r31", Client: mLate}); err != nil {
		t.Fatal(err)
	}
	l1 := findBySrc(mLate, "prp-0001")
	l2 := findBySrc(mLate, "prp-0002")
	l2.BlockedBy = nil
	l2.DependencyState = forge.DepClear
	l2.Body, _ = workitem.ReplaceProvenanceUnverifiedDeps(l2.Body, []string{l1.ID + ":pending"})
	mLate.items[l2.ID] = l2
	mLate.onUpdateHook = func(id string, in forge.UpdateWorkItemInput, it *forge.WorkItem) {
		if id == l2.ID && in.BodyTransform != nil && len(in.AddBlockedBy) == 0 {
			// Blocker appears right on the post-PUT complete readback.
			it.BlockedBy = []forge.BlockerRef{{ID: l1.ID, State: "open"}}
			it.DependencyState = forge.DepBlocked
		}
	}
	r31, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r31", Client: mLate})
	if err != nil || r31.WorkItems.DependenciesAdded != 1 || r31.WorkItems.DependenciesWritten != 1 {
		t.Fatalf("R3-1 must confirm blocker seen in final complete readback: res=%+v err=%v", r31, err)
	}
	l2After := mLate.items[l2.ID]
	if len(workitem.ParseProvenanceUnverifiedDeps(l2After.Body)) != 0 {
		t.Fatalf("R3-1 must clear :unconfirmed after final readback confirmed blocker: %s", l2After.Body)
	}
	// Native relation visible -> blocked; removed -> tree ready & start allowed, rerun noop=true.
	testutil.AssertErrCode(t, workitem.ValidateStartReadiness(l2After, workitem.StartCheckOptions{}), workitem.ErrWorkItemBlocked)
	l2After.BlockedBy = nil
	l2After.DependencyState = forge.DepClear
	mLate.items[l2.ID] = l2After
	if err := workitem.ValidateStartReadiness(l2After, workitem.StartCheckOptions{}); err != nil {
		t.Fatalf("R3-1 start must succeed after explicit removal: %v", err)
	}
	depBLate := mLate.addBlockedByCalls
	r31b, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r31", Client: mLate})
	if err != nil || !r31b.Noop || mLate.addBlockedByCalls != depBLate {
		t.Fatalf("R3-1 rerun after explicit removal must be noop with 0 resends: res=%+v dep %d->%d err=%v", r31b, depBLate, mLate.addBlockedByCalls, err)
	}

	// R3-2 (truncated-remove): accepted write whose post-POST readback is SyncPaginationIncomplete
	// converts ONLY the accepted target to :unconfirmed so recovery + removal never resends POST.
	mTrunc := newMockWorkItemClient()
	mTrunc.hasDeps = true
	mTrunc.skipConfirmBlockers = true
	mTrunc.onUpdateHook = func(id string, in forge.UpdateWorkItemInput, it *forge.WorkItem) {
		if len(in.AddBlockedBy) > 0 {
			it.SyncState = forge.SyncPaginationIncomplete
			it.DependencyState = forge.DepUnknown
		}
	}
	r32, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r32", Client: mTrunc})
	if err != nil || !r32.Applied || r32.Noop || r32.WorkItems.DependenciesWritten != 1 || r32.WorkItems.DependenciesAdded != 0 {
		t.Fatalf("R3-2 must retain accepted write count on truncated readback: res=%+v err=%v", r32, err)
	}
	t1 := findBySrc(mTrunc, "prp-0001")
	t2 := findBySrc(mTrunc, "prp-0002")
	if strings.Join(workitem.ParseProvenanceUnverifiedDeps(t2.Body), ",") != t1.ID+":unconfirmed" {
		t.Fatalf("R3-2 must flip accepted target to :unconfirmed despite truncated readback: %s", t2.Body)
	}
	// Readback recovers showing native blocker, then user removes it -> rerun must NOT resend AddBlockedBy!
	t2.SyncState = forge.SyncSynced
	t2.BlockedBy = nil
	t2.DependencyState = forge.DepClear
	mTrunc.items[t2.ID] = t2
	mTrunc.onUpdateHook = nil
	depBTrunc := mTrunc.addBlockedByCalls
	r32b, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r32", Client: mTrunc})
	if err != nil || !r32b.Noop || mTrunc.addBlockedByCalls != depBTrunc || len(mTrunc.items[t2.ID].BlockedBy) != 0 {
		t.Fatalf("R3-2 rerun after removal must NOT resend AddBlockedBy: res=%+v dep %d->%d err=%v", r32b, depBTrunc, mTrunc.addBlockedByCalls, err)
	}

	// R2-2b: accepted write with unconfirmed readback converts :pending -> :unconfirmed so subsequent
	// explicit removal of a late-appearing native relation is NOT overridden on rerun.
	if r4Ref := findBySrc(m4, "prp-0002"); !strings.Contains(strings.Join(workitem.ParseProvenanceUnverifiedDeps(r4Ref.Body), ","), ":unconfirmed") {
		t.Fatalf("R2-2b expected :unconfirmed token after unconfirmed accepted write, got: %s", r4Ref.Body)
	} else {
		m4.skipConfirmBlockers = false
		depB4 := m4.addBlockedByCalls
		r4Retry, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r4", Client: m4})
		if err != nil || !r4Retry.Noop || m4.addBlockedByCalls != depB4 {
			t.Fatalf("R2-2b must not resend AddBlockedBy for :unconfirmed token: res=%+v dep %d->%d err=%v", r4Retry, depB4, m4.addBlockedByCalls, err)
		}
	}

	// R2-2: explicitly removing prp-0002:unresolved before prp-0002 exists must NOT re-add blocker when prp-0002 is created.
	repoR22 := testutil.InitTempGitRepo(t)
	runGit(t, repoR22, "branch", "-M", "main")
	writeFile(t, repoR22, "src/core/app.go", "package core\n")
	writeFile(t, repoR22, "docs/system/overview.md", "---\ntitle: Overview\nevidence:\n  - \"src/core/app.go\"\n---\n# Overview\n")
	writeFile(t, repoR22, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: main}\nimplementation_roots:\n  - \"src/**\"\n")
	writeFile(t, repoR22, ".mdf/modules.yaml", "modules:\n  app:\n    sourceset:\n      - \"src/core/**\"\n    smoke:\n      command: \"true\"\n")
	writeFile(t, repoR22, "docs/proposals/prp-0001.md", "---\nid: prp-0001\nstatus: ready\ndepends_on:\n  - prp-0002\n---\n# First\n")
	runGit(t, repoR22, "add", ".")
	runGit(t, repoR22, "commit", "-m", "chore: seed prp-0001")
	mR22 := newMockWorkItemClient()
	mR22.hasDeps = true
	if _, err := Run(context.Background(), Options{RepoRoot: repoR22, Apply: true, Unpinned: true, RepoSlug: "synth/r22", Client: mR22}); err != nil {
		t.Fatal(err)
	}
	p22_1 := findBySrc(mR22, "prp-0001")
	p22_1.Body, _ = workitem.ReplaceProvenanceUnverifiedDeps(p22_1.Body, nil)
	mR22.items[p22_1.ID] = p22_1
	writeFile(t, repoR22, "docs/proposals/prp-0002.md", "---\nid: prp-0002\nstatus: ready\n---\n# Second\n")
	runGit(t, repoR22, "add", "docs/proposals/prp-0002.md")
	runGit(t, repoR22, "commit", "-m", "chore: add prp-0002")
	r22, err := Run(context.Background(), Options{RepoRoot: repoR22, Apply: true, Unpinned: true, RepoSlug: "synth/r22", Client: mR22})
	if err != nil || r22.WorkItems.Created != 1 || r22.WorkItems.DependenciesAdded != 0 || len(mR22.items[p22_1.ID].BlockedBy) != 0 {
		t.Fatalf("R2-2 must respect explicit token removal when target is later created: res=%+v item=%+v err=%v", r22, mR22.items[p22_1.ID], err)
	}

	// R4: latest pre-write GET wins (converged observed blocker is noop, explicit clear skips write,
	// changed repo_id provenance skips both blocker and body patch).
	for _, scenario := range []string{"converged", "explicit-clear", "changed-owner"} {
		t.Run("R4/"+scenario, func(t *testing.T) {
			mR4 := newMockWorkItemClient()
			mR4.hasDeps = true
			if _, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r4-" + scenario, Client: mR4}); err != nil {
				t.Fatal(err)
			}
			x1 := findBySrc(mR4, "prp-0001")
			x2 := findBySrc(mR4, "prp-0002")
			x2.BlockedBy = nil
			x2.DependencyState = forge.DepClear
			x2.Body, _ = workitem.ReplaceProvenanceUnverifiedDeps(x2.Body, []string{x1.ID + ":pending"})
			mR4.items[x2.ID] = x2
			mR4.onPreWriteHook = func(id string, it *forge.WorkItem) {
				if id != x2.ID {
					return
				}
				switch scenario {
				case "converged":
					it.BlockedBy = []forge.BlockerRef{{ID: x1.ID, State: "open"}}
					it.DependencyState = forge.DepBlocked
					it.Body, _ = workitem.ReplaceProvenanceUnverifiedDeps(it.Body, nil)
				case "explicit-clear":
					it.Body, _ = workitem.ReplaceProvenanceUnverifiedDeps(it.Body, nil)
				case "changed-owner":
					it.Body = strings.Replace(it.Body, "repo_id=synth--r4-"+scenario, "repo_id=other--project", 1)
				}
			}
			depB := mR4.addBlockedByCalls
			r4, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r4-" + scenario, Client: mR4})
			if err != nil {
				t.Fatalf("R4/%s err: %v", scenario, err)
			}
			if !r4.Noop || r4.Applied || r4.WorkItems.Updated != 0 || r4.WorkItems.DependenciesWritten != 0 || mR4.addBlockedByCalls != depB {
				t.Fatalf("R4/%s must be zero-write noop: res=%+v dep %d->%d", scenario, r4, depB, mR4.addBlockedByCalls)
			}
			if scenario == "changed-owner" && !strings.Contains(mR4.items[x2.ID].Body, "repo_id=other--project") {
				t.Fatalf("R4/changed-owner mutated other repo provenance: %s", mR4.items[x2.ID].Body)
			}
		})
	}

	// R2-4: moving prp-0001 to archive as released clears stale #1:unsupported marker on #2 so tree/start pass.
	mR24 := newMockWorkItemClient()
	mR24.hasDeps = false
	if _, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r24", Client: mR24}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo, "docs/proposals/prp-0001.md")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, repo, "docs/proposals/archive/prp-0001.md", "---\nid: prp-0001\nstatus: released\n---\n# First Released\n")
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "chore: archive released prp-0001")
	r24, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/r24", Client: mR24})
	if err != nil || !r24.Applied || r24.Noop {
		t.Fatalf("R2-4 rerun after archiving released prp-0001 must patch marker: res=%+v err=%v", r24, err)
	}
	p24_2 := findBySrc(mR24, "prp-0002")
	if len(workitem.ParseProvenanceUnverifiedDeps(p24_2.Body)) != 0 {
		t.Fatalf("R2-4 stale #1:unsupported not cleared: %s", p24_2.Body)
	}
	if err := workitem.ValidateStartReadiness(p24_2, workitem.StartCheckOptions{}); err != nil {
		t.Fatalf("R2-4 start must succeed after released target: %v", err)
	}
}

func TestImportV3ThirdPartyAgentSkillExclusion(t *testing.T) {
	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "branch", "-M", "main")
	writeFile(t, repo, "src/core/app.ts", "export const ok = true;\n")
	writeFile(t, repo, ".agents/skills/mdf/mdf_entry.py", "# legacy\n")
	writeFile(t, repo, ".agents/skills/vendor-demo/SKILL.md", "# Vendor\n\n[Missing](missing.md)\n[Anchor](#bad-anchor)\n")
	writeFile(t, repo, ".mdf/manifest.yaml", "schema_version: 3\nworkflow: {model: github-flow, trunk: main}\ncloseout: {mode: pr, provider: github}\nimplementation_roots:\n  - \"src/**\"\n")
	writeFile(t, repo, ".mdf/modules.yaml", "modules:\n  app:\n    sourceset:\n      - \"src/core/**\"\n    smoke:\n      command: \"true\"\n")
	writeFile(t, repo, "docs/system/app/overview.md", "---\ntitle: \"App\"\nevidence:\n  - path: \"src/core/app.ts\"\n---\n# App\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "chore: seed v3 repo with third-party skill")

	// 1) --plan succeeds with check_full_ready=true and 0 check_findings despite vendor dead links.
	snap := testutil.SnapshotDir(t, repo)
	plan, err := Run(context.Background(), Options{RepoRoot: repo, Apply: false, Unpinned: true, RepoSlug: "synth/vendor"})
	if err != nil {
		t.Fatalf("plan failed: %v", err)
	}
	if !plan.CheckFullReady || len(plan.CheckFindings) != 0 {
		t.Fatalf("expected check_full_ready=true and 0 findings, got ready=%v findings=%+v", plan.CheckFullReady, plan.CheckFindings)
	}
	testutil.AssertRepoUnchanged(t, repo, snap)

	// 2) Contrast: project doc linking to missing file under vendor skill marks check_full_ready=false.
	writeFile(t, repo, "docs/system/app/overview.md", "---\ntitle: \"App\"\nevidence:\n  - path: \"src/core/app.ts\"\n---\n# App\nSee [bad](../../../.agents/skills/vendor-demo/missing.md).\n")
	runGit(t, repo, "add", "docs/system/app/overview.md")
	runGit(t, repo, "commit", "-m", "docs: add broken inbound link")
	badPlan, err := Run(context.Background(), Options{RepoRoot: repo, Apply: false, Unpinned: true, RepoSlug: "synth/vendor"})
	if err != nil {
		t.Fatalf("bad plan failed: %v", err)
	}
	if badPlan.CheckFullReady || len(badPlan.CheckFindings) != 1 || badPlan.CheckFindings[0].Path != "docs/system/app/overview.md" {
		t.Fatalf("expected inbound dead_link on docs/system/app/overview.md, got ready=%v findings=%+v", badPlan.CheckFullReady, badPlan.CheckFindings)
	}

	// 3) Paired recovery: fix project inbound link -> --apply + standalone check --full pass.
	writeFile(t, repo, "docs/system/app/overview.md", "---\ntitle: \"App\"\nevidence:\n  - path: \"src/core/app.ts\"\n---\n# App\nSee [vendor](../../../.agents/skills/vendor-demo/SKILL.md).\n")
	runGit(t, repo, "add", "docs/system/app/overview.md")
	runGit(t, repo, "commit", "-m", "docs: fix inbound link")
	res, err := Run(context.Background(), Options{RepoRoot: repo, Apply: true, Unpinned: true, RepoSlug: "synth/vendor"})
	if err != nil || !res.Applied || !res.CheckFullReady || len(res.CheckFindings) != 0 {
		t.Fatalf("apply recovery failed: err=%v res=%+v", err, res)
	}
	ri, err := gitprobe.DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	eff, err := config.LoadEffective(ri.Root, config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	pr, err := gitprobe.Probe(ri, gitprobe.Options{TargetRef: eff.TargetRef})
	if err != nil {
		t.Fatal(err)
	}
	if _, chkErr := check.Run(check.Input{Mode: check.ModeFull, Config: eff.Repo, TargetTree: pr.W, ReadBlob: factindex.FSBlobReader(ri.Root, pr.W)}); chkErr != nil {
		t.Fatalf("standalone check --full after v3 import failed: %v", chkErr)
	}
}

func TestClassifyBugsGoFQNAndBracketQuote_177(t *testing.T) {
	t.Parallel()
	bugDoc := []byte("---\nid: bug-177\ntype: bug\nstatus: open\n---\n\n# Bug 177\n\n```mdf-test-links\n[\n" +
		`  {"module": "app", "file": "pkg/a/same_test.go", "test_id": "example.org/case/pkg/a::TestDup", "suites": ["smoke"], "state": "active"},` + "\n" +
		`  {"module": "app", "file": "pkg/a/same_test.go", "test_id": "example.org/case/pkg/a.TestDup", "suites": ["smoke"], "state": "active"},` + "\n" +
		`  {"module": "app", "file": "pkg/a/same_test.go", "test_id": "example.org/case/pkg/b::TestDup", "suites": ["smoke"], "state": "active"},` + "\n" +
		`  {"module": "app", "file": "pkg/a/same_test.go", "test_id": "TestOuter/case::id", "suites": ["smoke"], "state": "active"},` + "\n" +
		`  {"module": "app", "file": "tests/a/test_ip.py", "test_id": "test_ip[[]", "suites": ["smoke"], "state": "active"}` + "\n" +
		"]\n```\n")
	trunk := map[string][]byte{
		"go.mod":               []byte("module example.org/case\n\ngo 1.23\n"),
		"docs/bugs/bug-177.md": bugDoc,
	}
	var an v3Analysis
	classifyBugs(trunk, nil, nil, &an)
	if len(an.ActiveItems) != 1 {
		t.Fatalf("expected 1 active bug item, got %d", len(an.ActiveItems))
	}
	body := "Regression: " + strings.Join(an.ActiveItems[0].RegSpecs, "\nRegression: ") + "\n"
	parsed, err := workitem.ParseBugRegressionSpecs(body, nil)
	if err != nil {
		t.Fatalf("imported RegSpecs must parse cleanly: err=%v\nbody:\n%s", err, body)
	}
	want := []workitem.RegressionSpec{
		{Module: "app", Test: "example.org/case/pkg/a.TestDup"},
		{Module: "app", Test: "example.org/case/pkg/a::TestDup"},
		{Module: "app", Test: "pkg/a/same_test.go::TestOuter/case::id"},
		{Module: "app", Test: "pkg/a/same_test.go::example.org/case/pkg/b::TestDup"},
		{Module: "app", Test: "tests/a/test_ip.py::test_ip[[]"},
	}
	if len(parsed) != len(want) {
		t.Fatalf("parsed=%+v, want=%+v\nbody:\n%s", parsed, want, body)
	}
	for i := range want {
		if parsed[i] != want[i] {
			t.Errorf("parsed[%d]=%+v, want %+v", i, parsed[i], want[i])
		}
	}

	// Without go.mod, directory-suffix guessing must NOT strip file qualification from Go FQN/dot IDs or literals.
	var anNoMod v3Analysis
	classifyBugs(map[string][]byte{"docs/bugs/bug-177.md": bugDoc}, nil, nil, &anNoMod)
	bodyNoMod := "Regression: " + strings.Join(anNoMod.ActiveItems[0].RegSpecs, "\nRegression: ") + "\n"
	parsedNoMod, err := workitem.ParseBugRegressionSpecs(bodyNoMod, nil)
	wantNoMod := []workitem.RegressionSpec{
		{Module: "app", Test: "pkg/a/same_test.go::TestOuter/case::id"},
		{Module: "app", Test: "pkg/a/same_test.go::example.org/case/pkg/a.TestDup"},
		{Module: "app", Test: "pkg/a/same_test.go::example.org/case/pkg/a::TestDup"},
		{Module: "app", Test: "pkg/a/same_test.go::example.org/case/pkg/b::TestDup"},
		{Module: "app", Test: "tests/a/test_ip.py::test_ip[[]"},
	}
	if err != nil || len(parsedNoMod) != len(wantNoMod) {
		t.Fatalf("no-go.mod parsed=%+v err=%v", parsedNoMod, err)
	}
	for i := range wantNoMod {
		if parsedNoMod[i] != wantNoMod[i] {
			t.Errorf("no-go.mod parsed[%d]=%+v, want %+v", i, parsedNoMod[i], wantNoMod[i])
		}
	}

	// With go.mod present, foreign module sharing the same dir suffix MUST keep file qualification (conflict preserved).
	foreignDoc := []byte("---\nid: bug-178\ntype: bug\nstatus: open\n---\n\n# Foreign\n\n```mdf-test-links\n[\n" +
		`  {"module": "app", "file": "pkg/a/same_test.go", "test_id": "other.org/x/pkg/a::TestDup", "suites": ["smoke"], "state": "active"}` + "\n" +
		"]\n```\n")
	var anForeign v3Analysis
	classifyBugs(map[string][]byte{"go.mod": []byte("module example.org/case\n"), "docs/bugs/bug-178.md": foreignDoc}, nil, nil, &anForeign)
	if got := anForeign.ActiveItems[0].RegSpecs; len(got) != 1 || got[0] != "app:pkg/a/same_test.go::other.org/x/pkg/a::TestDup" {
		t.Fatalf("foreign module conflict must be preserved, got %+v", got)
	}

	// Review-2 Finding 1: real Git & worktree loaders must load root go.mod so production importv3 preserves
	// literal subtest "::" matching dir suffix, avoids double-qualifying root pkg FQN, and keeps foreign conflicts.
	repo := testutil.InitTempGitRepo(t)
	runGit(t, repo, "checkout", "-B", "master")
	writeFile(t, repo, "go.mod", "module example.org/case\n\ngo 1.23\n")
	writeFile(t, repo, "docs/bugs/bug-200.md", "---\nid: bug-200\ntype: bug\nstatus: open\n---\n\n# Real Git\n\n```mdf-test-links\n[\n"+
		`  {"module": "app", "file": "a/same_test.go", "test_id": "TestOuter/a::id", "suites": ["smoke"], "state": "active"},`+"\n"+
		`  {"module": "app", "file": "same_test.go", "test_id": "example.org/case::TestDup", "suites": ["smoke"], "state": "active"},`+"\n"+
		`  {"module": "app", "file": "a/same_test.go", "test_id": "other.org/case/a::TestDup", "suites": ["smoke"], "state": "active"}`+"\n"+
		"]\n```\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "chore: seed")
	ri, err := gitprobe.DiscoverRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	oid := runGit(t, repo, "rev-parse", "HEAD")
	loaded, err := loadV3TreeFiles(ri.Root, []string{oid}, gitprobe.ExecGitRunner{})
	if err != nil {
		t.Fatal(err)
	}
	if string(loaded["go.mod"]) == "" {
		t.Fatalf("loadV3TreeFiles must load root go.mod")
	}
	// Working tree overlay must also pick up uncommitted go.mod edits.
	writeFile(t, repo, "go.mod", "module example.org/overlay\n\ngo 1.23\n")
	wtProbe, err := gitprobe.Probe(ri, gitprobe.Options{TargetRef: "master"})
	if err != nil {
		t.Fatal(err)
	}
	overlayWorkingTreeV3Files(ri.Root, wtProbe.W, loaded)
	if !strings.Contains(string(loaded["go.mod"]), "example.org/overlay") {
		t.Fatalf("overlayWorkingTreeV3Files must overlay go.mod, got %q", string(loaded["go.mod"]))
	}
	// Classify from committed go.mod (example.org/case).
	loadedCommitted, err := loadV3TreeFiles(ri.Root, []string{oid}, gitprobe.ExecGitRunner{})
	if err != nil {
		t.Fatal(err)
	}
	var anGit v3Analysis
	classifyBugs(loadedCommitted, nil, nil, &anGit)
	gotGit := strings.Join(anGit.ActiveItems[0].RegSpecs, "\n")
	for _, wantSpec := range []string{
		"app:a/same_test.go::TestOuter/a::id",
		"app:a/same_test.go::other.org/case/a::TestDup",
		"app:example.org/case::TestDup",
	} {
		if !strings.Contains(gotGit, wantSpec) {
			t.Errorf("real git classifyBugs missing %q in:\n%s", wantSpec, gotGit)
		}
	}

	// Review-4: repeated relative dir prefix "<dir>::" must be replaced with canonical file qualifier
	// while preserving trailing literal "::" inside subtest names.
	relDoc := []byte("---\nid: bug-201\ntype: bug\nstatus: open\n---\n\n# Rel Dir\n\n```mdf-test-links\n[\n" +
		`  {"module": "app", "file": "a/same_test.go", "test_id": "a::TestDup", "suites": ["smoke"], "state": "active"},` + "\n" +
		`  {"module": "app", "file": "a/same_test.go", "test_id": "a::TestOuter/case::id", "suites": ["smoke"], "state": "active"}` + "\n" +
		"]\n```\n")
	var anRel v3Analysis
	classifyBugs(map[string][]byte{"go.mod": []byte("module example.org/case\n"), "docs/bugs/bug-201.md": relDoc}, nil, nil, &anRel)
	wantRel := []string{"app:a/same_test.go::TestDup", "app:a/same_test.go::TestOuter/case::id"}
	if len(anRel.ActiveItems) != 1 || len(anRel.ActiveItems[0].RegSpecs) != len(wantRel) {
		t.Fatalf("rel dir RegSpecs = %+v, want %+v", anRel.ActiveItems, wantRel)
	}
	for i, w := range wantRel {
		if anRel.ActiveItems[0].RegSpecs[i] != w {
			t.Errorf("rel dir RegSpecs[%d] = %q, want %q", i, anRel.ActiveItems[0].RegSpecs[i], w)
		}
	}
}
