package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/pr"
	"github.com/no7mks/mdf/internal/route"
	"github.com/no7mks/mdf/internal/testutil"
	"github.com/no7mks/mdf/internal/verify"
	"github.com/no7mks/mdf/internal/workitem"
	"github.com/no7mks/mdf/internal/worktree"
)

func setupHookCLIOriginRepo(t *testing.T, cfgYAML string, withHookFiles bool) (origin, repo string) {
	t.Helper()
	_, repo, origin = initDeliveryRepoWithBare(t, cfgYAML)
	writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 1 }\n")
	if withHookFiles {
		writeFileDel(t, repo, ".mdf/hooks/post-start.md", "# Post Start\nCopy example local config.\n")
		writeFileDel(t, repo, ".mdf/hooks/pre-finish.md", "# Pre Finish\nPrepare local state.\n")
	}
	runGitDel(t, repo, "remote", "add", "origin", origin)
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "base")
	runGitDel(t, repo, "branch", "-M", "main")
	runGitDel(t, repo, "push", "-u", "origin", "main")
	return origin, repo
}

func buildHookTestRegistry(client *inMemForgeClient) *Registry {
	reg := buildTestWorkItemRegistry(client)
	reg.Register(Command{Name: "status", Group: "core", Summary: "status", Usage: "mdf status", Run: runStatus})
	reg.Register(Command{Name: "to", Group: "dev", Summary: "to", Usage: "mdf to", Run: runTo})
	reg.Register(newPublishCommand(publishDeps{Runner: forge.OSExecRunner{}, Git: gitprobe.ExecGitRunner{}, Clock: pr.RealClock{}}))
	reg.Register(newNextCommand(prWatchDeps{Runner: forge.OSExecRunner{}, Git: gitprobe.ExecGitRunner{}, Clock: pr.RealClock{}, Client: client}))
	return reg
}

func decodeHintEnvelope(t *testing.T, out string) (dispatch.Envelope, map[string]any) {
	t.Helper()
	var env dispatch.Envelope
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out)
	}
	data, _ := env.Data.(map[string]any)
	return env, data
}

func jsonStrSlice(v any) []string {
	arr, _ := v.([]any)
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func passVerifyAndCRInProc(t *testing.T, reg *Registry, workDir string) {
	t.Helper()
	if code, out, errS := runInProcCLI(reg, workDir, "verify"); code != 0 || errS != "" {
		t.Fatalf("verify failed: code=%d out=%q err=%q", code, out, errS)
	}
	code, out, errS := runInProcCLI(reg, workDir, "cr")
	if code != 0 || errS != "" {
		t.Fatalf("cr failed: code=%d out=%q err=%q", code, out, errS)
	}
	var crEnv struct {
		Data struct {
			CodeDigest string `json:"code_digest"`
			EmptyScope bool   `json:"empty_scope"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &crEnv)
	if !crEnv.Data.EmptyScope && crEnv.Data.CodeDigest != "" {
		rec := filepath.Join(t.TempDir(), "cr.json")
		_ = os.WriteFile(rec, []byte(fmt.Sprintf(`{"code_digest":%q,"findings":[]}`, crEnv.Data.CodeDigest)), 0o644)
		if code, out, errS = runInProcCLI(reg, workDir, "cr", "--record", rec); code != 0 || errS != "" {
			t.Fatalf("cr --record failed: code=%d out=%q err=%q", code, out, errS)
		}
	}
}

func TestHooksCLI_PostStartAllTriggersAndBoundaries(t *testing.T) {
	t.Parallel()
	cfg := `trunk: main
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  post_start: .mdf/hooks/post-start.md
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs: none
`
	_, repo := setupHookCLIOriginRepo(t, cfg, true)
	canonRepo := worktree.CanonicalPath(repo)

	client := newInMemForgeClient(map[string]forge.WorkItem{
		"#42": {ID: "#42", Title: "[FINAL] Add widget", Kind: forge.KindPRP, State: "open", Status: forge.StatusBacklog},
		"#43": {ID: "#43", Title: "[FINAL] Add gizmo", Kind: forge.KindPRP, State: "open", Status: forge.StatusBacklog},
	})
	reg := buildHookTestRegistry(client)

	assertPostStart := func(t *testing.T, out string, wantSrc string) string {
		t.Helper()
		env, data := decodeHintEnvelope(t, out)
		if !env.OK || env.DispatchHint == nil {
			t.Fatalf("expected post_start dispatch_hint, got %s", out)
		}
		h := env.DispatchHint
		wtPath, _ := data["worktree_path"].(string)
		if h.Role != "post_start" || h.ReadOnly || !slices.Equal(h.Rules, []string{".mdf/hooks/post-start.md"}) {
			t.Fatalf("unexpected post_start hint: %+v", h)
		}
		if h.SourceWorktree != wantSrc || h.WorktreePath != worktree.CanonicalPath(wtPath) || wtPath == "" {
			t.Fatalf("bad paths: hint.src=%q want=%q hint.wt=%q data.wt=%q", h.SourceWorktree, wantSrc, h.WorktreePath, wtPath)
		}
		return wtPath
	}

	// T4(1): start from subdirectory still reports canonical repo root.
	subdir := filepath.Join(repo, "pkg", "a")
	code, out, errS := runInProcCLI(reg, subdir, "start", "feat/a")
	if code != 0 || errS != "" {
		t.Fatalf("start feat/a failed: code=%d out=%q err=%q", code, out, errS)
	}
	wtA := assertPostStart(t, out, canonRepo)

	// T4(2): start #42 and start feat/b --issue #43.
	code, out, errS = runInProcCLI(reg, repo, "start", "#42")
	if code != 0 || errS != "" {
		t.Fatalf("start #42 failed: code=%d out=%q err=%q", code, out, errS)
	}
	assertPostStart(t, out, canonRepo)

	code, out, errS = runInProcCLI(reg, repo, "start", "feat/b", "--issue", "#43")
	if code != 0 || errS != "" {
		t.Fatalf("start feat/b --issue #43 failed: code=%d out=%q err=%q", code, out, errS)
	}
	assertPostStart(t, out, canonRepo)

	// T4(3): start --support 1.0 and start --from support/1.0.
	runGitDel(t, repo, "branch", "support/1.0", "main")
	runGitDel(t, repo, "push", "origin", "support/1.0")
	code, out, errS = runInProcCLI(reg, repo, "start", "fix/s1", "--support", "1.0")
	if code != 0 || errS != "" {
		t.Fatalf("start --support failed: code=%d out=%q err=%q", code, out, errS)
	}
	assertPostStart(t, out, canonRepo)

	code, out, errS = runInProcCLI(reg, repo, "start", "fix/s2", "--from", "support/1.0")
	if code != 0 || errS != "" {
		t.Fatalf("start --from support/1.0 failed: code=%d out=%q err=%q", code, out, errS)
	}
	assertPostStart(t, out, canonRepo)

	// T4(4): start release 1.2.0 (needs a commit ahead of v1.0.0 or no tag).
	code, out, errS = runInProcCLI(reg, repo, "start", "release", "1.2.0")
	if code != 0 || errS != "" {
		t.Fatalf("start release 1.2.0 failed: code=%d out=%q err=%q", code, out, errS)
	}
	assertPostStart(t, out, canonRepo)

	// T6: failed start (#103 exact code + empty stdout + zero side effects).
	snap := testutil.SnapshotDir(t, repo)
	code, out, errS = runInProcCLI(reg, repo, "start", "feat/a")
	testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrWorktreeConflict)
	testutil.AssertRepoUnchanged(t, repo, snap)

	// T6: `to` existing wt, `to` local branch without wt, `to deploy` NEVER emit post_start.
	runGitDel(t, repo, "branch", "feat/no-wt", "main")
	for _, target := range []string{"feat/a", "feat/no-wt", "deploy"} {
		code, out, errS = runInProcCLI(reg, repo, "to", target)
		if code != 0 || errS != "" {
			t.Fatalf("to %s failed: code=%d out=%q err=%q", target, code, out, errS)
		}
		env, _ := decodeHintEnvelope(t, out)
		if env.DispatchHint != nil && env.DispatchHint.Role == "post_start" {
			t.Fatalf("mdf to %s must never emit post_start hint: %s", target, out)
		}
	}

	// T6: unconfigured hooks.post_start emits nil hint.
	writeFileDel(t, wtA, ".mdf/config.yaml", strings.ReplaceAll(cfg, "hooks:\n  post_start: .mdf/hooks/post-start.md\n", ""))
	runGitDel(t, wtA, "add", ".mdf/config.yaml")
	runGitDel(t, wtA, "commit", "-m", "drop hook")
	noHookBase := runGitDel(t, wtA, "rev-parse", "HEAD")
	code, out, errS = runInProcCLI(reg, wtA, "start", "feat/no-hook", "--from", noHookBase)
	if code != 0 || errS != "" {
		t.Fatalf("start feat/no-hook failed: code=%d out=%q err=%q", code, out, errS)
	}
	envNoHook, _ := decodeHintEnvelope(t, out)
	if envNoHook.DispatchHint != nil {
		t.Fatalf("expected nil dispatch_hint when unconfigured, got %+v", envNoHook.DispatchHint)
	}
}

func TestHooksCLI_FixPostStartPreservesTreeAndResumes(t *testing.T) {
	t.Parallel()
	cfg := `trunk: main
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  post_start: .mdf/hooks/post-start.md
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs: none
`
	_, repo := setupHookCLIOriginRepo(t, cfg, true)
	canonRepo := worktree.CanonicalPath(repo)

	client := newInMemForgeClient(map[string]forge.WorkItem{
		"#55": {ID: "#55", Title: "[Bug] Broken widget", Kind: forge.KindBug, State: "open", Status: forge.StatusBacklog},
	})
	reg := buildHookTestRegistry(client)

	// T5(1): fix #55 --yolo returns awaiting_agent + post_start hint BEFORE delegating deliver.
	code, out, errS := runInProcCLI(reg, repo, "fix", "#55", "--yolo", "--sudo", "must-not-leak")
	if code != 0 || errS != "" {
		t.Fatalf("fix #55 failed: code=%d out=%q err=%q", code, out, errS)
	}
	env, data := decodeHintEnvelope(t, out)
	if data["status"] != "awaiting_agent" || env.DispatchHint == nil || env.DispatchHint.Role != "post_start" {
		t.Fatalf("expected awaiting_agent + post_start hint, got %s", out)
	}
	if env.DispatchHint.SourceWorktree != canonRepo {
		t.Fatalf("source_worktree = %q, want %q", env.DispatchHint.SourceWorktree, canonRepo)
	}
	wtMap, _ := data["worktree"].(map[string]any)
	wtPath, _ := wtMap["worktree_path"].(string)
	slug, _ := wtMap["slug"].(string)
	fArgs := jsonStrSlice(data["followup_args"])
	if len(fArgs) == 0 || fArgs[0] != "fix" || slices.Contains(fArgs, "--sudo") {
		t.Fatalf("unexpected fix followup_args (must not contain --sudo): %v", fArgs)
	}

	// T5(2): simulate host rule failure — created worktree & delivery binding remain intact.
	if _, err := os.Stat(wtPath); err != nil {
		t.Fatalf("worktree must be preserved: %v", err)
	}
	bindingPath := filepath.Join(repo, ".git", "mdf", "deliveries", slug+".json")
	if _, err := os.Stat(bindingPath); err != nil {
		t.Fatalf("delivery binding must be preserved: %v", err)
	}

	// T5(3): run returned followup_args in new tree -> resumes in-place without re-emitting post_start!
	code, out, errS = runInProcCLI(reg, wtPath, fArgs...)
	if code != 0 || errS != "" {
		t.Fatalf("followup fix failed: code=%d out=%q err=%q", code, out, errS)
	}
	env2, data2 := decodeHintEnvelope(t, out)
	if env2.DispatchHint != nil && env2.DispatchHint.Role == "post_start" {
		t.Fatalf("in-place fix resume must not re-emit post_start: %s", out)
	}
	if data2["status"] != "awaiting_agent" {
		t.Fatalf("expected implement awaiting_agent on clean new branch, got %s", out)
	}
}

func TestHooksCLI_PreFinishFactEmptyYoloAndIncrementalRerun(t *testing.T) {
	t.Parallel()
	t.Run("fact empty yolo stops once then zero reruns completes delivery", func(t *testing.T) {
		t.Parallel()
		countFile := filepath.Join(t.TempDir(), "modA.count")
		cfg := fmt.Sprintf(`trunk: main
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "sh -c 'echo x >> %s'"
    docs: none
`, countFile)
		_, repo := setupHookCLIOriginRepo(t, cfg, true)
		reg := buildHookTestRegistry(nil)

		runGitDel(t, repo, "checkout", "-b", "feat/pf-yolo")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "feat: a")

		passVerifyAndCRInProc(t, reg, repo)
		beforeCount, _ := os.ReadFile(countFile)
		if strings.Count(string(beforeCount), "x") != 1 {
			t.Fatalf("expected 1 verify run before pre_finish, got %q", string(beforeCount))
		}

		// First `next --yolo` stops at pre-finish with awaiting_agent.
		code, out, errS := runInProcCLI(reg, repo, "next", "--yolo")
		if code != 0 || errS != "" {
			t.Fatalf("next --yolo failed: code=%d out=%q err=%q", code, out, errS)
		}
		envN, dataN := decodeHintEnvelope(t, out)
		if dataN["status"] != "awaiting_agent" || envN.DispatchHint == nil || envN.DispatchHint.Role != "pre_finish" {
			t.Fatalf("next --yolo must stop at pre_finish, got %s", out)
		}
		nextArgs := jsonStrSlice(dataN["followup_args"])
		if len(nextArgs) == 0 || nextArgs[0] != "next" || !slices.Contains(nextArgs, "--pre-finish-handled") {
			t.Fatalf("unexpected next followup_args: %v", nextArgs)
		}

		// First `deliver --yolo` stops at pre-finish with zero merge/push!
		code, out, errS = runInProcCLI(reg, repo, "deliver", "--yolo", "--sudo", "no-skip-pf")
		if code != 0 || errS != "" {
			t.Fatalf("deliver --yolo failed: code=%d out=%q err=%q", code, out, errS)
		}
		envD, dataD := decodeHintEnvelope(t, out)
		if dataD["status"] != "awaiting_agent" || envD.DispatchHint == nil || envD.DispatchHint.Role != "pre_finish" {
			t.Fatalf("deliver --yolo must stop at pre_finish, got %s", out)
		}
		if envD.DispatchHint.WorktreePath != worktree.CanonicalPath(repo) {
			t.Fatalf("bad worktree_path: %+v", envD.DispatchHint)
		}
		fArgs := jsonStrSlice(dataD["followup_args"])
		if len(fArgs) == 0 || fArgs[0] != "deliver" || !slices.Contains(fArgs, "--pre-finish-handled") || slices.Contains(fArgs, "--sudo") {
			t.Fatalf("unexpected deliver followup_args: %v", fArgs)
		}

		// T11: Repeated `status` is read-only and does NOT consume the pre_finish hint.
		snap := testutil.SnapshotDir(t, repo)
		for i := 0; i < 2; i++ {
			code, out, errS = runInProcCLI(reg, repo, "status")
			if code != 0 || errS != "" {
				t.Fatalf("status failed: code=%d out=%q err=%q", code, out, errS)
			}
			sEnv, _ := decodeHintEnvelope(t, out)
			if sEnv.DispatchHint == nil || sEnv.DispatchHint.Role != "pre_finish" {
				t.Fatalf("status #%d must still surface pre_finish hint: %s", i, out)
			}
		}
		testutil.AssertRepoUnchanged(t, repo, snap)

		// Rule makes NO changes: running returned followup_args finishes with ZERO verify reruns!
		code, out, errS = runInProcCLI(reg, repo, fArgs...)
		if code != 0 || errS != "" {
			t.Fatalf("followup deliver failed: code=%d out=%q err=%q", code, out, errS)
		}
		_, dataDone := decodeHintEnvelope(t, out)
		if dataDone["status"] != "merged" {
			t.Fatalf("expected merged after followup deliver, got %s", out)
		}
		afterCount, _ := os.ReadFile(countFile)
		if strings.Count(string(afterCount), "x") != 1 {
			t.Fatalf("expected 0 verify reruns when rule made no changes, got %q", string(afterCount))
		}
	})

	t.Run("dual module rule editing isolated docs vs modA business code", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		cntA := filepath.Join(tmp, "a.cnt")
		cntB := filepath.Join(tmp, "b.cnt")
		cfg := fmt.Sprintf(`trunk: main
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "sh -c 'echo x >> %s'"
    docs: none
  b:
    path: pkg/b
    test_cmd: "sh -c 'echo x >> %s'"
    docs: none
`, cntA, cntB)
		_, repo := setupHookCLIOriginRepo(t, cfg, true)
		writeFileDel(t, repo, "pkg/b/b.go", "package b\nfunc G() int { return 1 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "add mod b")
		reg := buildHookTestRegistry(nil)

		runGitDel(t, repo, "checkout", "-b", "feat/pf-inc")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "feat: a")

		passVerifyAndCRInProc(t, reg, repo)

		// 1) Rule touches only hard-isolated docs & changes -> zero reruns!
		writeFileDel(t, repo, "docs/notes.md", "# Notes\n")
		writeFileDel(t, repo, "changes/unreleased/demo.md", "---\ncategory: feat\nsummary: demo\n---\n\n- demo\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "docs: notes")
		code, out, errS := runInProcCLI(reg, repo, "deliver", "--pre-finish-handled", "--yolo")
		if code != 0 || errS != "" {
			t.Fatalf("docs-only pre_finish resume failed: code=%d out=%q err=%q", code, out, errS)
		}
		aCnt, _ := os.ReadFile(cntA)
		bCnt, _ := os.ReadFile(cntB)
		if strings.Count(string(aCnt), "x") != 1 || strings.Count(string(bCnt), "x") != 0 {
			t.Fatalf("isolated doc edits must trigger 0 reruns: a=%d b=%d", strings.Count(string(aCnt), "x"), strings.Count(string(bCnt), "x"))
		}

		// 2) Second branch: rule modifies modA business code -> ONLY modA reruns, modB==0, followup keeps --pre-finish-handled!
		runGitDel(t, repo, "checkout", "-b", "feat/pf-code", "main")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 3 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "feat: a3")
		passVerifyAndCRInProc(t, reg, repo)

		// Simulate pre_finish rule modifying pkg/a/a.go.
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 4 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "chore: pre_finish tweak a")
		beforeA, _ := os.ReadFile(cntA)
		code, out, errS = runInProcCLI(reg, repo, "deliver", "--pre-finish-handled", "--yolo")
		if code != 0 || errS != "" {
			t.Fatalf("code-edit pre_finish resume failed: code=%d out=%q err=%q", code, out, errS)
		}
		_, dataCR := decodeHintEnvelope(t, out)
		if dataCR["status"] != "awaiting_agent" {
			t.Fatalf("expected awaiting_agent at code-review after modA edit, got %s", out)
		}
		crFollow := jsonStrSlice(dataCR["followup_args"])
		if !slices.Contains(crFollow, "--pre-finish-handled") {
			t.Fatalf("followup_args must keep --pre-finish-handled across CR rerun: %v", crFollow)
		}
		afterA, _ := os.ReadFile(cntA)
		afterB, _ := os.ReadFile(cntB)
		if strings.Count(string(afterA), "x") != strings.Count(string(beforeA), "x")+1 || strings.Count(string(afterB), "x") != 0 {
			t.Fatalf("expected only modA rerun (modB==0): beforeA=%d afterA=%d afterB=%d",
				strings.Count(string(beforeA), "x"), strings.Count(string(afterA), "x"), strings.Count(string(afterB), "x"))
		}

		// Record CR and rerun followup -> finishes without second pre_finish stop!
		passVerifyAndCRInProc(t, reg, repo)
		code, out, errS = runInProcCLI(reg, repo, crFollow...)
		if code != 0 || errS != "" {
			t.Fatalf("final followup failed: code=%d out=%q err=%q", code, out, errS)
		}
		_, dataFin := decodeHintEnvelope(t, out)
		if dataFin["status"] != "merged" {
			t.Fatalf("expected merged without second pre_finish stop, got %s", out)
		}
	})
}

func TestHooksCLI_FactCarryConfirmAndNoCrossDeliveryLeak(t *testing.T) {
	t.Parallel()
	cfg := `trunk: main
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs:
      - docs/system/a.md
`
	_, repo := setupHookCLIOriginRepo(t, cfg, true)
	writeFileDel(t, repo, "docs/system/a.md", "---\ntitle: A\ntracks:\n  - pkg/a/a.go\n---\n\n# A\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "add doc")
	reg := buildHookTestRegistry(nil)

	runGitDel(t, repo, "checkout", "-b", "feat/pf-fact")
	writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "feat: a")

	// Strong-pass --pre-finish-handled while verify/CR missing MUST NOT skip checks (#103).
	snapBlocked := testutil.SnapshotDir(t, repo)
	code, out, errS := runInProcCLI(reg, repo, "merge", "--pre-finish-handled")
	testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrDeliveryBlocked)
	testutil.AssertRepoUnchanged(t, repo, snapBlocked)

	passVerifyAndCRInProc(t, reg, repo)

	// 1) Stops at pre-finish first.
	code, out, errS = runInProcCLI(reg, repo, "deliver")
	if code != 0 || errS != "" {
		t.Fatalf("deliver failed: code=%d out=%q err=%q", code, out, errS)
	}
	_, d1 := decodeHintEnvelope(t, out)
	if d1["status"] != "awaiting_agent" || d1["route"].(map[string]any)["next_stage"] != string(route.StagePreFinish) {
		t.Fatalf("expected pre-finish stop, got %s", out)
	}

	// 2) Resume -> stops at fact keeping --pre-finish-handled.
	code, out, errS = runInProcCLI(reg, repo, jsonStrSlice(d1["followup_args"])...)
	if code != 0 || errS != "" {
		t.Fatalf("deliver resume to fact failed: code=%d out=%q err=%q", code, out, errS)
	}
	_, d2 := decodeHintEnvelope(t, out)
	if d2["status"] != "awaiting_agent" || d2["route"].(map[string]any)["next_stage"] != string(route.StageFact) {
		t.Fatalf("expected fact stop, got %s", out)
	}
	factFollow := jsonStrSlice(d2["followup_args"])
	if !slices.Contains(factFollow, "--pre-finish-handled") {
		t.Fatalf("expected --pre-finish-handled preserved at fact stop: %v", factFollow)
	}

	// 3) Record clean fact -> stops at awaiting_confirmation with confirmation_args (NOT followup_args), no --yolo/--sudo!
	if code, out, errS = runInProcCLI(reg, repo, "fa", "--record-clean"); code != 0 || errS != "" {
		t.Fatalf("fa --record-clean failed: code=%d out=%q err=%q", code, out, errS)
	}
	code, out, errS = runInProcCLI(reg, repo, factFollow...)
	if code != 0 || errS != "" {
		t.Fatalf("deliver after fact failed: code=%d out=%q err=%q", code, out, errS)
	}
	_, d3 := decodeHintEnvelope(t, out)
	if d3["status"] != "awaiting_confirmation" {
		t.Fatalf("expected awaiting_confirmation, got %s", out)
	}
	if len(jsonStrSlice(d3["followup_args"])) != 0 {
		t.Fatalf("awaiting_confirmation must use confirmation_args, not followup_args: %s", out)
	}
	confirmArgs := jsonStrSlice(d3["confirmation_args"])
	if len(confirmArgs) == 0 || confirmArgs[0] != "merge" || !slices.Contains(confirmArgs, "--pre-finish-handled") || slices.Contains(confirmArgs, "--yolo") || slices.Contains(confirmArgs, "--sudo") {
		t.Fatalf("unexpected confirm confirmation_args: %v", confirmArgs)
	}
	code, out, errS = runInProcCLI(reg, repo, confirmArgs...)
	if code != 0 || errS != "" {
		t.Fatalf("confirm merge failed: code=%d out=%q err=%q", code, out, errS)
	}

	// 4) Second delivery branch does NOT inherit --pre-finish-handled!
	runGitDel(t, repo, "checkout", "-b", "feat/pf-second", "main")
	writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 5 }\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "feat: a5")
	passVerifyAndCRInProc(t, reg, repo)
	code, out, errS = runInProcCLI(reg, repo, "deliver", "--yolo")
	if code != 0 || errS != "" {
		t.Fatalf("second deliver failed: code=%d out=%q err=%q", code, out, errS)
	}
	env2, dSecond := decodeHintEnvelope(t, out)
	if dSecond["status"] != "awaiting_agent" || env2.DispatchHint == nil || env2.DispatchHint.Role != "pre_finish" {
		t.Fatalf("second delivery must NOT inherit --pre-finish-handled: %s", out)
	}
}

func TestHooksCLI_DirectPRMergePublishPreFinishAndZeroWrite(t *testing.T) {
	t.Parallel()
	t.Run("direct pr preserves body-file and zero writes before handled", func(t *testing.T) {
		t.Parallel()
		cfg := `trunk: main
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs: none
`
		_, repo := setupHookCLIOriginRepo(t, cfg, true)
		client := newInMemForgeClient(nil)
		reg := buildHookTestRegistry(client)

		runGitDel(t, repo, "checkout", "-b", "feat/pf-pr")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 7 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "feat: a7")
		passVerifyAndCRInProc(t, reg, repo)

		bodyFile := filepath.Join(t.TempDir(), "pr body.md")
		_ = os.WriteFile(bodyFile, []byte("hello world\n"), 0o644)

		snap := testutil.SnapshotDir(t, repo)
		code, out, errS := runInProcCLI(reg, repo, "pr", "--dry-run", "--title", "My Title", "--body-file", bodyFile, "--draft", "--base", "main", "--sudo", "ignore-me")
		if code != 0 || errS != "" {
			t.Fatalf("pr --dry-run failed: code=%d out=%q err=%q", code, out, errS)
		}
		testutil.AssertRepoUnchanged(t, repo, snap)

		env, data := decodeHintEnvelope(t, out)
		if data["status"] != "awaiting_agent" || data["fetch_skipped"] != true || env.DispatchHint == nil || env.DispatchHint.Role != "pre_finish" {
			t.Fatalf("expected awaiting_agent pre_finish on pr --dry-run, got %s", out)
		}
		fArgs := jsonStrSlice(data["followup_args"])
		if !slices.Contains(fArgs, "--body-file") || !slices.Contains(fArgs, bodyFile) || slices.Contains(fArgs, "--body") || !slices.Contains(fArgs, "--pre-finish-handled") || slices.Contains(fArgs, "--sudo") {
			t.Fatalf("unexpected pr followup_args: %v", fArgs)
		}

		// Execute returned followup_args -> proceeds to dry_run!
		code, out, errS = runInProcCLI(reg, repo, fArgs...)
		if code != 0 || errS != "" {
			t.Fatalf("pr followup failed: code=%d out=%q err=%q", code, out, errS)
		}
		_, dDry := decodeHintEnvelope(t, out)
		if dDry["status"] != "dry_run" {
			t.Fatalf("expected dry_run after followup, got %s", out)
		}
	})

	t.Run("direct merge local zero write then recovers", func(t *testing.T) {
		t.Parallel()
		cfg := `trunk: main
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs: none
`
		_, repo := setupHookCLIOriginRepo(t, cfg, true)
		reg := buildHookTestRegistry(nil)

		runGitDel(t, repo, "checkout", "-b", "feat/pf-merge")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 8 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "feat: a8")
		passVerifyAndCRInProc(t, reg, repo)

		snap := testutil.SnapshotDir(t, repo)
		code, out, errS := runInProcCLI(reg, repo, "merge", "--into", "main", "-m", "merge msg")
		if code != 0 || errS != "" {
			t.Fatalf("merge failed: code=%d out=%q err=%q", code, out, errS)
		}
		testutil.AssertRepoUnchanged(t, repo, snap)

		env, data := decodeHintEnvelope(t, out)
		if data["status"] != "awaiting_agent" || env.DispatchHint == nil || env.DispatchHint.Role != "pre_finish" {
			t.Fatalf("expected awaiting_agent pre_finish on merge, got %s", out)
		}
		fArgs := jsonStrSlice(data["followup_args"])
		if !slices.Contains(fArgs, "--pre-finish-handled") || !slices.Contains(fArgs, "merge msg") {
			t.Fatalf("unexpected merge followup_args: %v", fArgs)
		}
		code, out, errS = runInProcCLI(reg, repo, fArgs...)
		if code != 0 || errS != "" {
			t.Fatalf("merge followup failed: code=%d out=%q err=%q", code, out, errS)
		}
		_, dMerged := decodeHintEnvelope(t, out)
		if dMerged["status"] != "merged" {
			t.Fatalf("expected merged after followup, got %s", out)
		}
	})

	t.Run("direct publish release branch with business change stops before tag", func(t *testing.T) {
		t.Parallel()
		cfg := `trunk: main
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs: none
`
		_, repo := setupHookCLIOriginRepo(t, cfg, true)
		reg := buildHookTestRegistry(nil)

		runGitDel(t, repo, "checkout", "-b", "release/v1.2.0")
		writeFileDel(t, repo, "CHANGELOG.md", "# Changelog\n\n## [1.2.0] - 2026-12-29\n\n### Added\n- A\n")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 12 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "chore(release): 1.2.0")

		if code, out, errS := runInProcCLI(reg, repo, "verify", "--release"); code != 0 || errS != "" {
			t.Fatalf("verify --release failed: code=%d out=%q err=%q", code, out, errS)
		}
		passVerifyAndCRInProc(t, reg, repo)

		snap := testutil.SnapshotDir(t, repo)
		code, out, errS := runInProcCLI(reg, repo, "publish", "--dry-run")
		if code != 0 || errS != "" {
			t.Fatalf("publish --dry-run failed: code=%d out=%q err=%q", code, out, errS)
		}
		testutil.AssertRepoUnchanged(t, repo, snap)

		env, data := decodeHintEnvelope(t, out)
		if data["status"] != "awaiting_agent" || env.DispatchHint == nil || env.DispatchHint.Role != "pre_finish" {
			t.Fatalf("expected awaiting_agent pre_finish on publish, got %s", out)
		}
		fArgs := jsonStrSlice(data["followup_args"])
		if !slices.Contains(fArgs, "--pre-finish-handled") || !slices.Contains(fArgs, "--dry-run") {
			t.Fatalf("unexpected publish followup_args: %v", fArgs)
		}
		code, out, errS = runInProcCLI(reg, repo, fArgs...)
		if code != 0 || errS != "" {
			t.Fatalf("publish followup failed: code=%d out=%q err=%q", code, out, errS)
		}
		envPub, dataPub := decodeHintEnvelope(t, out)
		if dataPub["status"] != "dry_run" || envPub.DispatchHint != nil {
			t.Fatalf("expected publish followup status=dry_run with no repeated hint, got %s", out)
		}
	})
}

func TestHooksCLI_Review1Regressions(t *testing.T) {
	t.Parallel()
	t.Run("stale tracking ref no-ff merge short-circuits direct pr and merge", func(t *testing.T) {
		t.Parallel()
		cntFile := filepath.Join(t.TempDir(), "verify.cnt")
		cfg := fmt.Sprintf(`trunk: main
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "sh -c 'echo x >> %s'"
    docs: none
`, cntFile)
		origin, repo := setupHookCLIOriginRepo(t, cfg, true)
		client := newInMemForgeClient(nil)
		reg := buildHookTestRegistry(client)

		runGitDel(t, repo, "checkout", "-b", "feat/stale-merged")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 21 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "feat: a21")
		runGitDel(t, repo, "push", "-u", "origin", "feat/stale-merged")
		passVerifyAndCRInProc(t, reg, repo)

		// Anti-case: unmerged local-ahead branch still stops at pre_finish!
		code, out, errS := runInProcCLI(reg, repo, "pr", "--no-watch")
		if code != 0 || errS != "" {
			t.Fatalf("pr unmerged failed: code=%d out=%q err=%q", code, out, errS)
		}
		envUn, dataUn := decodeHintEnvelope(t, out)
		if dataUn["status"] != "awaiting_agent" || envUn.DispatchHint == nil || envUn.DispatchHint.Role != "pre_finish" {
			t.Fatalf("unmerged branch must still stop at pre_finish, got %s", out)
		}

		// Another clone performs real --no-ff merge into bare origin; no PR record exists; local tracking ref stays stale!
		other := filepath.Join(t.TempDir(), "clone")
		runGitDel(t, filepath.Dir(other), "clone", "-b", "main", origin, other)
		runGitDel(t, other, "merge", "--no-ff", "origin/feat/stale-merged", "-m", "merge feat")
		runGitDel(t, other, "push", "origin", "main")

		// Direct `pr --no-watch` and `merge` must short-circuit without dispatching pre_finish or rerunning verify.
		code, out, errS = runInProcCLI(reg, repo, "pr", "--no-watch")
		if code != 0 || errS != "" {
			t.Fatalf("pr stale merged failed: code=%d out=%q err=%q", code, out, errS)
		}
		_, dPR := decodeHintEnvelope(t, out)
		if dPR["status"] != "merged" {
			t.Fatalf("expected direct pr merged on stale tracking ref, got %s", out)
		}
		code, out, errS = runInProcCLI(reg, repo, "merge")
		if code != 0 || errS != "" {
			t.Fatalf("merge stale merged failed: code=%d out=%q err=%q", code, out, errS)
		}
		_, dMerge := decodeHintEnvelope(t, out)
		if dMerge["status"] != "already_merged" {
			t.Fatalf("expected direct merge already_merged on stale tracking ref, got %s", out)
		}
		cnt, _ := os.ReadFile(cntFile)
		if strings.Count(string(cnt), "x") != 1 {
			t.Fatalf("expected verify count == 1, got %q", string(cnt))
		}
	})

	t.Run("next arriving at pre_finish after verify returns awaiting_agent and followup_args", func(t *testing.T) {
		t.Parallel()
		cfg := `trunk: main
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs: none
`
		_, repo := setupHookCLIOriginRepo(t, cfg, true)
		reg := buildHookTestRegistry(nil)

		runGitDel(t, repo, "checkout", "-b", "feat/next-pf")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 33 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "feat: a33")

		// Record CR first so verify is the only missing step before pre_finish.
		code, out, errS := runInProcCLI(reg, repo, "cr")
		if code != 0 || errS != "" {
			t.Fatalf("cr failed: code=%d out=%q err=%q", code, out, errS)
		}
		var crEnv struct {
			Data struct {
				CodeDigest string `json:"code_digest"`
			} `json:"data"`
		}
		_ = json.Unmarshal([]byte(out), &crEnv)
		rec := filepath.Join(t.TempDir(), "cr.json")
		_ = os.WriteFile(rec, []byte(fmt.Sprintf(`{"code_digest":%q,"findings":[]}`, crEnv.Data.CodeDigest)), 0o644)
		if code, out, errS = runInProcCLI(reg, repo, "cr", "--record", rec); code != 0 || errS != "" {
			t.Fatalf("cr --record failed: code=%d out=%q err=%q", code, out, errS)
		}

		code, out, errS = runInProcCLI(reg, repo, "next", "--yolo")
		if code != 0 || errS != "" {
			t.Fatalf("next --yolo failed: code=%d out=%q err=%q", code, out, errS)
		}
		env, data := decodeHintEnvelope(t, out)
		if data["status"] != "awaiting_agent" || env.DispatchHint == nil || env.DispatchHint.Role != "pre_finish" {
			t.Fatalf("next arriving at pre_finish must return awaiting_agent + pre_finish hint, got %s", out)
		}
		steps := jsonStrSlice(data["steps_executed"])
		if !slices.Contains(steps, "verify") {
			t.Fatalf("expected steps_executed to retain verify, got %v", steps)
		}
		fArgs := jsonStrSlice(data["followup_args"])
		if len(fArgs) == 0 || fArgs[0] != "next" || !slices.Contains(fArgs, "--pre-finish-handled") {
			t.Fatalf("expected next followup_args with --pre-finish-handled, got %v", fArgs)
		}
		code, out, errS = runInProcCLI(reg, repo, fArgs...)
		if code != 0 || errS != "" {
			t.Fatalf("next followup failed: code=%d out=%q err=%q", code, out, errS)
		}
		_, dMerged := decodeHintEnvelope(t, out)
		if dMerged["status"] != "merged" {
			t.Fatalf("expected merged on next followup, got %s", out)
		}
	})

	t.Run("fix post_start followup preserves partial and require-test across binding loss", func(t *testing.T) {
		t.Parallel()
		cfg := `trunk: main
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  post_start: .mdf/hooks/post-start.md
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs: none
`
		_, repo := setupHookCLIOriginRepo(t, cfg, true)
		client := newInMemForgeClient(map[string]forge.WorkItem{
			"#42": {ID: "#42", Title: "[Bug] Widget glitch", Kind: forge.KindBug, State: "open", Status: forge.StatusBacklog},
		})
		reg := buildHookTestRegistry(client)

		code, out, errS := runInProcCLI(reg, repo, "fix", "#42", "--partial", "--require-test", "a:TestWidget", "--repo", "acme-test/synth", "--sudo", "dropme")
		if code != 0 || errS != "" {
			t.Fatalf("fix #42 failed: code=%d out=%q err=%q", code, out, errS)
		}
		_, data := decodeHintEnvelope(t, out)
		fArgs := jsonStrSlice(data["followup_args"])
		for _, want := range []string{"fix", "#42", "--partial", "--require-test", "a:TestWidget", "--repo", "acme-test/synth"} {
			if !slices.Contains(fArgs, want) {
				t.Fatalf("fix followup_args missing %q: %v", want, fArgs)
			}
		}
		if slices.Contains(fArgs, "--sudo") || slices.Contains(fArgs, "dropme") {
			t.Fatalf("fix followup_args must strip --sudo: %v", fArgs)
		}

		wtMap, _ := data["worktree"].(map[string]any)
		wtPath, _ := wtMap["worktree_path"].(string)
		slug, _ := wtMap["slug"].(string)
		writeFileDel(t, wtPath, "pkg/a/a.go", "package a\nfunc F() int { return 42 }\n")
		runGitDel(t, wtPath, "add", ".")
		runGitDel(t, wtPath, "commit", "-m", "fix: #42 widget")

		// Remove binding cache to confirm replay restores partial + required test!
		bindingFile := filepath.Join(repo, ".git", "mdf", "deliveries", slug+".json")
		_ = os.Remove(bindingFile)
		code, out, errS = runInProcCLI(reg, wtPath, fArgs...)
		testutil.AssertExitErrCode(t, code, out, errS, 1, "ERR_WORKITEM_BLOCKED")
		if !strings.Contains(errS, "a:TestWidget") {
			t.Fatalf("expected missing required test a:TestWidget in error, got %q", errS)
		}
		// Explicitly assert restored delivery binding kept partial=true and required test.
		rawBinding, rErr := os.ReadFile(bindingFile)
		if rErr != nil {
			t.Fatalf("expected restored binding file: %v", rErr)
		}
		if !strings.Contains(string(rawBinding), `"partial":true`) && !strings.Contains(string(rawBinding), `"partial": true`) {
			t.Fatalf("expected restored binding partial=true, got %s", rawBinding)
		}
		if !strings.Contains(string(rawBinding), "TestWidget") {
			t.Fatalf("expected restored binding required test TestWidget, got %s", rawBinding)
		}
	})

	t.Run("direct disclosure and parser-position sudo stripping", func(t *testing.T) {
		t.Parallel()
		cfg := `trunk: main
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs: none
`
		_, repo := setupHookCLIOriginRepo(t, cfg, true)
		client := newInMemForgeClient(nil)
		reg := buildHookTestRegistry(client)

		runGitDel(t, repo, "checkout", "-b", "feat/sudo-pos")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 10 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "feat: a10")
		passVerifyAndCRInProc(t, reg, repo)

		// Literal "--sudo" inside --body must NOT be stripped; real --sudo must be stripped.
		code, out, errS := runInProcCLI(reg, repo, "pr", "--dry-run", "--body", "--sudo", "--sudo", "drop-real")
		if code != 0 || errS != "" {
			t.Fatalf("pr failed: code=%d out=%q err=%q", code, out, errS)
		}
		env, data := decodeHintEnvelope(t, out)
		if env.DispatchHint == nil || !strings.Contains(env.DispatchHint.DisclosureRule, "incorporate them into the candidate") {
			t.Fatalf("missing candidate-update disclosure rule in hint: %+v", env.DispatchHint)
		}
		wantArgs := []string{"pr", "--dry-run", "--body", "--sudo", "--pre-finish-handled"}
		if got := jsonStrSlice(data["followup_args"]); !slices.Equal(got, wantArgs) {
			t.Fatalf("followup_args = %v, want %v", got, wantArgs)
		}

		// Literal "--pre-finish-handled" as --body value must still append real --pre-finish-handled flag.
		code, out, errS = runInProcCLI(reg, repo, "pr", "--dry-run", "--body", "--pre-finish-handled")
		if code != 0 || errS != "" {
			t.Fatalf("pr literal flag value failed: code=%d out=%q err=%q", code, out, errS)
		}
		_, dataLit := decodeHintEnvelope(t, out)
		wantLit := []string{"pr", "--dry-run", "--body", "--pre-finish-handled", "--pre-finish-handled"}
		if got := jsonStrSlice(dataLit["followup_args"]); !slices.Equal(got, wantLit) {
			t.Fatalf("followup_args = %v, want %v", got, wantLit)
		}

		// Rule edits committed into new H -> direct command blocks on missing verify -> re-verify & replay succeeds!
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 11 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "chore: pre_finish edit")
		snap := testutil.SnapshotDir(t, repo)
		code, out, errS = runInProcCLI(reg, repo, wantArgs...)
		testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrDeliveryBlocked)
		testutil.AssertRepoUnchanged(t, repo, snap)

		passVerifyAndCRInProc(t, reg, repo)
		code, out, errS = runInProcCLI(reg, repo, wantArgs...)
		if code != 0 || errS != "" {
			t.Fatalf("recovery pr failed: code=%d out=%q err=%q", code, out, errS)
		}
		_, dataRec := decodeHintEnvelope(t, out)
		if dataRec["status"] != "dry_run" {
			t.Fatalf("expected dry_run after committing and re-verifying rule edit, got %s", out)
		}
	})

	t.Run("partial merge-base refresh recomputes plan for direct pr and merge", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name    string
			cmdArgs []string
			editDoc bool
		}{
			{name: "pr_docs_only_after_A", cmdArgs: []string{"pr", "--no-watch"}, editDoc: true},
			{name: "merge_docs_only_after_A", cmdArgs: []string{"merge"}, editDoc: true},
			{name: "pr_code_edit_after_A", cmdArgs: []string{"pr", "--no-watch"}, editDoc: false},
			{name: "merge_code_edit_after_A", cmdArgs: []string{"merge"}, editDoc: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				cntFile := filepath.Join(t.TempDir(), "verify.cnt")
				cfg := fmt.Sprintf(`trunk: main
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "sh -c 'echo x >> %s'"
    docs: none
`, cntFile)
				origin, repo := setupHookCLIOriginRepo(t, cfg, true)
				client := newInMemForgeClient(nil)
				reg := buildHookTestRegistry(client)

				// B -> A (business edit) -> H (either pure doc or another code edit).
				runGitDel(t, repo, "checkout", "-b", "feat/refresh-base")
				writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
				runGitDel(t, repo, "add", ".")
				runGitDel(t, repo, "commit", "-m", "feat: A")
				commitA := runGitDel(t, repo, "rev-parse", "HEAD")

				if tc.editDoc {
					writeFileDel(t, repo, "docs/note.md", "# Note after A\n")
				} else {
					writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 3 }\n")
				}
				runGitDel(t, repo, "add", ".")
				runGitDel(t, repo, "commit", "-m", "feat: H")
				runGitDel(t, repo, "push", "-u", "origin", "feat/refresh-base")

				// Verify + CR pass against stale B.
				passVerifyAndCRInProc(t, reg, repo)

				// Another clone merges ONLY A into main (not H); local tracking ref stays stale at B.
				other := filepath.Join(t.TempDir(), "clone")
				runGitDel(t, filepath.Dir(other), "clone", "-b", "main", origin, other)
				runGitDel(t, other, "fetch", "origin", "feat/refresh-base")
				runGitDel(t, other, "merge", "--no-ff", commitA, "-m", "merge A")
				runGitDel(t, other, "push", "origin", "main")

				code, out, errS := runInProcCLI(reg, repo, tc.cmdArgs...)
				if tc.editDoc {
					// After refreshing merge-base to A, net diff is only docs/note.md -> no pre_finish, no CR mismatch!
					if tc.cmdArgs[0] == "pr" {
						if code != 0 || errS != "" {
							t.Fatalf("expected pr to proceed past empty pre_finish on docs-only net diff: code=%d out=%q err=%q", code, out, errS)
						}
						env, data := decodeHintEnvelope(t, out)
						if data["status"] == "awaiting_agent" || (env.DispatchHint != nil && env.DispatchHint.Role == "pre_finish") {
							t.Fatalf("docs-only net diff after base refresh must not dispatch pre_finish: %s", out)
						}
					} else {
						// Direct merge in pr mode without an open PR fails at platform PR lookup (#103 exact code), NOT at pre_finish!
						testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrForgeNotFound)
						// Recovery: adding matching open PR allows dry-run cleanly with no pre_finish hint.
						headSHA := runGitDel(t, repo, "rev-parse", "HEAD")
						client.mu.Lock()
						client.prs = append(client.prs, forge.PullRequest{
							Number:   77,
							State:    "open",
							BaseRef:  "main",
							HeadRef:  "feat/refresh-base",
							HeadSHA:  headSHA,
							Title:    "feat: docs only",
							Body:     "docs update",
							SameRepo: true,
						})
						client.mu.Unlock()
						codeRec, outRec, errRec := runInProcCLI(reg, repo, "merge", "--dry-run", "--pr", "77")
						if codeRec != 0 || errRec != "" {
							t.Fatalf("merge recovery dry-run failed: code=%d out=%q err=%q", codeRec, outRec, errRec)
						}
						envRec, dataRec := decodeHintEnvelope(t, outRec)
						if dataRec["status"] != "dry_run" || envRec.DispatchHint != nil {
							t.Fatalf("expected dry_run without pre_finish hint after recovery, got %s", outRec)
						}
					}
				} else {
					// After refreshing merge-base to A, CR is stale (code_digest_mismatch) -> blocked BEFORE pre_finish!
					testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrDeliveryBlocked)
				}
				cnt, _ := os.ReadFile(cntFile)
				if strings.Count(string(cnt), "x") != 1 {
					t.Fatalf("expected verify count == 1, got %q", string(cnt))
				}
			})
		}

		// Unrelated target advance still emits pre_finish AND reports fetch_skipped=false when fetch actually ran.
		cfg := `trunk: main
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs: none
`
		origin, repo := setupHookCLIOriginRepo(t, cfg, true)
		client := newInMemForgeClient(nil)
		reg := buildHookTestRegistry(client)
		runGitDel(t, repo, "checkout", "-b", "feat/unrelated-tip")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 99 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "feat: 99")
		passVerifyAndCRInProc(t, reg, repo)

		other := filepath.Join(t.TempDir(), "clone-unrelated")
		runGitDel(t, filepath.Dir(other), "clone", "-b", "main", origin, other)
		writeFileDel(t, other, "README.md", "# Unrelated\n")
		runGitDel(t, other, "add", "README.md")
		runGitDel(t, other, "commit", "-m", "unrelated")
		runGitDel(t, other, "push", "origin", "main")

		code, out, errS := runInProcCLI(reg, repo, "pr", "--no-watch")
		if code != 0 || errS != "" {
			t.Fatalf("pr unrelated tip failed: code=%d out=%q err=%q", code, out, errS)
		}
		env, data := decodeHintEnvelope(t, out)
		if data["status"] != "awaiting_agent" || env.DispatchHint == nil || env.DispatchHint.Role != "pre_finish" {
			t.Fatalf("expected pre_finish stop on unrelated target advance, got %s", out)
		}
		if fs, ok := data["fetch_skipped"].(bool); ok && fs {
			t.Fatalf("expected fetch_skipped=false when fetch ran for unrelated tip advance, got %s", out)
		}
	})
}

type realMergePRClient struct {
	*inMemForgeClient
	bareDir string
	t       *testing.T
	calls   int
}

func (c *realMergePRClient) MergePR(_ context.Context, prNumber int, opts forge.MergePROptions) (forge.MergePRResult, error) {
	c.calls++
	clone := filepath.Join(c.t.TempDir(), "merge-clone")
	runGitDel(c.t, filepath.Dir(clone), "clone", "-b", "main", c.bareDir, clone)
	runGitDel(c.t, clone, "merge", "--no-ff", opts.HeadSHA, "-m", fmt.Sprintf("merge PR #%d", prNumber))
	runGitDel(c.t, clone, "push", "origin", "main")
	sha := runGitDel(c.t, clone, "rev-parse", "HEAD")
	return forge.MergePRResult{SHA: sha, Merged: true}, nil
}

func TestHooksCLI_Review3Regressions(t *testing.T) {
	t.Parallel()
	t.Run("merge handled recomputes GateH after target advances during pre_finish pause", func(t *testing.T) {
		t.Parallel()
		cntFile := filepath.Join(t.TempDir(), "verify.cnt")
		cfg := fmt.Sprintf(`trunk: main
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "sh -c 'echo x >> %s'"
    docs: none
`, cntFile)
		origin, repo := setupHookCLIOriginRepo(t, cfg, true)
		baseClient := newInMemForgeClient(map[string]forge.WorkItem{
			"#43": {ID: "#43", Title: "[FINAL] Part feature", Kind: forge.KindPRP, State: "open", Status: forge.StatusBacklog},
		})
		rc := &realMergePRClient{inMemForgeClient: baseClient, bareDir: origin, t: t}
		reg := NewRegistry()
		wiDeps := workItemDeps{Runner: forge.OSExecRunner{}, Git: gitprobe.ExecGitRunner{}, Client: rc, Now: time.Now}
		prDeps := prWatchDeps{Runner: forge.OSExecRunner{}, Git: gitprobe.ExecGitRunner{}, Clock: pr.RealClock{}, Client: rc}
		reg.Register(Command{Name: "verify", Group: "core", Summary: "verify", Usage: "mdf verify", Run: runVerify})
		reg.Register(Command{Name: "cr", Group: "quality", Summary: "cr", Usage: "mdf cr", Run: runCR})
		reg.Register(newStartCommand(wiDeps))
		reg.Register(newMergeCommand(prDeps))

		code, out, errS := runInProcCLI(reg, repo, "start", "#43", "feat/part")
		if code != 0 || errS != "" {
			t.Fatalf("start failed: code=%d out=%q err=%q", code, out, errS)
		}
		_, dStart := decodeHintEnvelope(t, out)
		wtPath, _ := dStart["worktree_path"].(string)

		// B -> A -> H on same business file.
		writeFileDel(t, wtPath, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
		runGitDel(t, wtPath, "add", ".")
		runGitDel(t, wtPath, "commit", "-m", "feat: A")
		commitA := runGitDel(t, wtPath, "rev-parse", "HEAD")

		writeFileDel(t, wtPath, "pkg/a/a.go", "package a\nfunc F() int { return 3 }\n")
		runGitDel(t, wtPath, "add", ".")
		runGitDel(t, wtPath, "commit", "-m", "feat: H")
		commitH := runGitDel(t, wtPath, "rev-parse", "HEAD")
		runGitDel(t, wtPath, "push", "-u", "origin", "feat/part")

		baseClient.prs = append(baseClient.prs, forge.PullRequest{
			Number:   43,
			State:    "open",
			BaseRef:  "main",
			HeadRef:  "feat/part",
			HeadSHA:  commitH,
			Title:    "feat: part",
			Body:     "Ref #43",
			SameRepo: true,
		})
		passVerifyAndCRInProc(t, reg, wtPath)

		// 1) Initial direct merge stops at pre_finish.
		code, out, errS = runInProcCLI(reg, wtPath, "merge", "--repo", "acme-test/synth", "--pr", "43")
		if code != 0 || errS != "" {
			t.Fatalf("initial merge failed: code=%d out=%q err=%q", code, out, errS)
		}
		_, dPF := decodeHintEnvelope(t, out)
		if dPF["status"] != "awaiting_agent" {
			t.Fatalf("expected awaiting_agent, got %s", out)
		}
		fArgs := jsonStrSlice(dPF["followup_args"])

		// 2) While paused at pre_finish, another clone merges ONLY A into main.
		other := filepath.Join(t.TempDir(), "other")
		runGitDel(t, filepath.Dir(other), "clone", "-b", "main", origin, other)
		runGitDel(t, other, "fetch", "origin", "feat/part")
		runGitDel(t, other, "merge", "--no-ff", commitA, "-m", "merge A")
		runGitDel(t, other, "push", "origin", "main")

		// 3) Replay handled merge command -> MUST block BEFORE MergePR (0 calls, remote does NOT contain H)!
		code, out, errS = runInProcCLI(reg, wtPath, fArgs...)
		testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrDeliveryBlocked)
		if !strings.Contains(errS, string(route.StageCodeReview)) {
			t.Fatalf("expected code-review block after base refresh, got %q", errS)
		}
		if rc.calls != 0 {
			t.Fatalf("expected 0 MergePR calls before fresh CR, got %d", rc.calls)
		}

		// 4) Record fresh CR and replay EXACT SAME handled args -> merges once without re-stopping at pre_finish!
		passVerifyAndCRInProc(t, reg, wtPath)
		code, out, errS = runInProcCLI(reg, wtPath, fArgs...)
		if code != 0 || errS != "" {
			t.Fatalf("recovery merge failed: code=%d out=%q err=%q", code, out, errS)
		}
		_, dMerged := decodeHintEnvelope(t, out)
		if dMerged["status"] != "merged" || rc.calls != 1 {
			t.Fatalf("expected merged with exactly 1 MergePR call, got calls=%d out=%s", rc.calls, out)
		}
		cnt, _ := os.ReadFile(cntFile)
		if strings.Count(string(cnt), "x") != 1 {
			t.Fatalf("expected verify count == 1, got %q", string(cnt))
		}
	})

	t.Run("partial binding with safe open PR refreshes base before pre_finish and blocks unsafe Closes", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name          string
			body          string
			editDoc       bool
			externalState bool
			wantErr       bool
		}{
			{name: "safe_docs_only", body: "Ref #43", editDoc: true},
			{name: "safe_code_edit", body: "Ref #43", editDoc: false},
			{name: "unsafe_closes_blocked_zero_fetch", body: "Closes #43", editDoc: true, externalState: true, wantErr: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				cntFile := filepath.Join(t.TempDir(), "verify.cnt")
				extLine := ""
				if tc.externalState {
					extLine = "\n    external_state: true"
				}
				cfg := fmt.Sprintf(`trunk: main
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "sh -c 'echo x >> %s'"%s
    docs: none
`, cntFile, extLine)
				origin, repo := setupHookCLIOriginRepo(t, cfg, true)
				client := newInMemForgeClient(map[string]forge.WorkItem{
					"#43": {ID: "#43", Title: "[FINAL] Partial item", Kind: forge.KindPRP, State: "open", Status: forge.StatusBacklog},
				})
				reg := buildHookTestRegistry(client)

				code, out, errS := runInProcCLI(reg, repo, "start", "#43", "feat/part", "--partial")
				if code != 0 || errS != "" {
					t.Fatalf("start --partial failed: code=%d out=%q err=%q", code, out, errS)
				}
				_, dStart := decodeHintEnvelope(t, out)
				wtPath, _ := dStart["worktree_path"].(string)

				writeFileDel(t, wtPath, "pkg/a/a.go", "package a\nfunc F() int { return 2 }\n")
				runGitDel(t, wtPath, "add", ".")
				runGitDel(t, wtPath, "commit", "-m", "feat: A")
				commitA := runGitDel(t, wtPath, "rev-parse", "HEAD")

				if tc.editDoc {
					writeFileDel(t, wtPath, "docs/note.md", "# Note\n")
				} else {
					writeFileDel(t, wtPath, "pkg/a/a.go", "package a\nfunc F() int { return 3 }\n")
				}
				runGitDel(t, wtPath, "add", ".")
				runGitDel(t, wtPath, "commit", "-m", "feat: H")
				commitH := runGitDel(t, wtPath, "rev-parse", "HEAD")
				runGitDel(t, wtPath, "push", "-u", "origin", "feat/part")

				client.prs = append(client.prs, forge.PullRequest{
					Number:   43,
					State:    "open",
					BaseRef:  "main",
					HeadRef:  "feat/part",
					HeadSHA:  commitH,
					Title:    "feat: part",
					Body:     tc.body,
					SameRepo: true,
				})
				passVerifyAndCRInProc(t, reg, wtPath)

				// Merge only A on remote; local tracking ref stays stale.
				other := filepath.Join(t.TempDir(), "other")
				runGitDel(t, filepath.Dir(other), "clone", "-b", "main", origin, other)
				runGitDel(t, other, "fetch", "origin", "feat/part")
				runGitDel(t, other, "merge", "--no-ff", commitA, "-m", "merge A")
				runGitDel(t, other, "push", "origin", "main")

				if tc.wantErr {
					// --until stopping at or before pre-finish must NOT prematurely reject on Closes; local verify still runs!
					for i, untilStage := range []string{"code-review", "pre-finish"} {
						uCode, uOut, uErr := runInProcCLI(reg, wtPath, "deliver", "--until", untilStage)
						if uCode != 0 || uErr != "" {
							t.Fatalf("deliver --until %s must not prematurely block on Closes: code=%d out=%q err=%q", untilStage, uCode, uOut, uErr)
						}
						_, uData := decodeHintEnvelope(t, uOut)
						if uData["status"] != "stopped_until" {
							t.Fatalf("deliver --until %s expected stopped_until, got %s", untilStage, uOut)
						}
						cntNow, _ := os.ReadFile(cntFile)
						if got := strings.Count(string(cntNow), "x"); got != 2+i {
							t.Fatalf("deliver --until %s expected verify count %d, got %d", untilStage, 2+i, got)
						}
					}

					// Snapshot common parent directory (covers repo, linked worktree, shared .git, and bare origin).
					snap := testutil.SnapshotDir(t, filepath.Dir(repo))
					// --until fact strictly passes pre-finish -> must reject Closes before running verify!
					code, out, errS = runInProcCLI(reg, wtPath, "deliver", "--until", "fact")
					testutil.AssertExitErrCode(t, code, out, errS, 1, "ERR_WORKITEM_BLOCKED")
					testutil.AssertRepoUnchanged(t, filepath.Dir(repo), snap)
					cntAfterFact, _ := os.ReadFile(cntFile)
					if got := strings.Count(string(cntAfterFact), "x"); got != 3 {
						t.Fatalf("deliver --until fact must block before verify (count=3), got %d", got)
					}

					code, out, errS = runInProcCLI(reg, wtPath, "deliver")
					testutil.AssertExitErrCode(t, code, out, errS, 1, "ERR_WORKITEM_BLOCKED")
					testutil.AssertRepoUnchanged(t, filepath.Dir(repo), snap)

					// Paired recovery: update PR body to safe "Ref #43" -> refreshes base and enters PR confirmation with --partial.
					client.mu.Lock()
					for i := range client.prs {
						if client.prs[i].Number == 43 {
							client.prs[i].Body = "Ref #43"
						}
					}
					client.mu.Unlock()
					code, out, errS = runInProcCLI(reg, wtPath, "deliver")
					if code != 0 || errS != "" {
						t.Fatalf("recovery deliver failed: code=%d out=%q err=%q", code, out, errS)
					}
					envRec, dataRec := decodeHintEnvelope(t, out)
					if dataRec["status"] != "awaiting_confirmation" || (envRec.DispatchHint != nil && envRec.DispatchHint.Role == "pre_finish") {
						t.Fatalf("expected recovery PR confirmation without pre_finish, got %s", out)
					}
					if !slices.Contains(jsonStrSlice(dataRec["confirmation_args"]), "--partial") {
						t.Fatalf("expected recovery confirmation_args to keep --partial: %s", out)
					}
					return
				}

				code, out, errS = runInProcCLI(reg, wtPath, "deliver")
				if code != 0 || errS != "" {
					t.Fatalf("deliver failed: code=%d out=%q err=%q", code, out, errS)
				}
				env, data := decodeHintEnvelope(t, out)
				if tc.editDoc {
					if data["status"] != "awaiting_confirmation" || (env.DispatchHint != nil && env.DispatchHint.Role == "pre_finish") {
						t.Fatalf("docs-only net diff after base refresh must enter PR confirmation without pre_finish: %s", out)
					}
					if !slices.Contains(jsonStrSlice(data["confirmation_args"]), "--partial") {
						t.Fatalf("confirmation_args must preserve --partial: %s", out)
					}
				} else {
					routeMap, _ := data["route"].(map[string]any)
					if routeMap["next_stage"] != string(route.StageCodeReview) || (env.DispatchHint != nil && env.DispatchHint.Role == "pre_finish") {
						t.Fatalf("code-edit net diff after base refresh must stop at code-review before pre_finish: %s", out)
					}
				}
				cnt, _ := os.ReadFile(cntFile)
				if strings.Count(string(cnt), "x") != 1 {
					t.Fatalf("expected verify count == 1, got %q", string(cnt))
				}
			})
		}
	})
}

func TestHooksCLI_Release172Integration(t *testing.T) {
	t.Parallel()
	recordCRAndFA := func(t *testing.T, reg *Registry, dir string) {
		t.Helper()
		c, o, e := runInProcCLI(reg, dir, "cr", "--candidate", "head")
		if c != 0 || e != "" {
			t.Fatalf("cr --candidate head failed: code=%d out=%q err=%q", c, o, e)
		}
		var crEnv struct {
			Data struct {
				CodeDigest string `json:"code_digest"`
				EmptyScope bool   `json:"empty_scope"`
			} `json:"data"`
		}
		_ = json.Unmarshal([]byte(o), &crEnv)
		if !crEnv.Data.EmptyScope && crEnv.Data.CodeDigest != "" {
			rec := filepath.Join(t.TempDir(), "cr.json")
			if err := os.WriteFile(rec, []byte(fmt.Sprintf(`{"code_digest":%q,"findings":[]}`, crEnv.Data.CodeDigest)), 0o600); err != nil {
				t.Fatal(err)
			}
			if c, o, e = runInProcCLI(reg, dir, "cr", "--candidate", "head", "--record", rec); c != 0 || e != "" {
				t.Fatalf("cr --record failed: code=%d out=%q err=%q", c, o, e)
			}
		}
		if c, o, e = runInProcCLI(reg, dir, "fa", "--candidate", "head", "--record-clean"); c != 0 || e != "" {
			t.Fatalf("fa --record-clean failed: code=%d out=%q err=%q", c, o, e)
		}
	}

	t.Run("release pre_finish and manual order plus new candidate H invalidation", func(t *testing.T) {
		t.Parallel()
		cfg := `trunk: main
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
verification:
  release:
    manual:
      - tests/playbooks/rel.md
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs: none
`
		origin, repo := setupHookCLIOriginRepo(t, cfg, true)
		writeFileDel(t, repo, "tests/playbooks/rel.md", "---\nsuites: [release]\n---\n\nManual check.\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "chore: add manual playbook")
		runGitDel(t, repo, "push", "origin", "main")
		reg := buildHookTestRegistry(nil)

		runGitDel(t, repo, "checkout", "-b", "release/v1.2.0")
		writeFileDel(t, repo, "CHANGELOG.md", "# Changelog\n\n## [1.2.0] - 2026-12-29\n\n### Added\n- A\n")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 12 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "chore(release): 1.2.0")

		if c, o, e := runInProcCLI(reg, repo, "verify", "--release"); c != 0 || e != "" {
			t.Fatalf("verify --release failed: code=%d out=%q err=%q", c, o, e)
		}
		recordCRAndFA(t, reg, repo)

		// 1) Un-handled publish --dry-run and deliver --yolo must stop at StagePreFinish FIRST (zero tag/push).
		snapRepo := testutil.SnapshotDir(t, repo)
		snapOrigin := testutil.SnapshotDir(t, origin)
		code, out, errS := runInProcCLI(reg, repo, "publish", "--dry-run")
		if code != 0 || errS != "" {
			t.Fatalf("publish --dry-run pre_finish failed: code=%d out=%q err=%q", code, out, errS)
		}
		testutil.AssertRepoUnchanged(t, repo, snapRepo)
		testutil.AssertRepoUnchanged(t, origin, snapOrigin)
		envP, dataP := decodeHintEnvelope(t, out)
		if dataP["status"] != "awaiting_agent" || envP.DispatchHint == nil || envP.DispatchHint.Role != "pre_finish" {
			t.Fatalf("expected publish to stop at pre_finish first, got %s", out)
		}

		code, out, errS = runInProcCLI(reg, repo, "deliver", "--yolo")
		if code != 0 || errS != "" {
			t.Fatalf("deliver --yolo pre_finish failed: code=%d out=%q err=%q", code, out, errS)
		}
		testutil.AssertRepoUnchanged(t, repo, snapRepo)
		testutil.AssertRepoUnchanged(t, origin, snapOrigin)
		envD, dataD := decodeHintEnvelope(t, out)
		if dataD["status"] != "awaiting_agent" || envD.DispatchHint == nil || envD.DispatchHint.Role != "pre_finish" {
			t.Fatalf("expected deliver --yolo to stop at pre_finish first, got %s", out)
		}
		fDeliver := jsonStrSlice(dataD["followup_args"])
		if !slices.Contains(fDeliver, "--pre-finish-handled") {
			t.Fatalf("expected deliver followup_args to contain --pre-finish-handled: %v", fDeliver)
		}

		// 2) Handled but NOT confirmed -> release_manual_unconfirmed, confirmation_args has NO --pre-finish-handled/--yolo/--sudo.
		code, out, errS = runInProcCLI(reg, repo, "publish", "--dry-run", "--pre-finish-handled")
		testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrDeliveryBlocked)
		if !strings.Contains(errS, "mdf verify --release --confirm-manual") {
			t.Fatalf("expected manual confirm guidance in publish error, got %q", errS)
		}
		testutil.AssertRepoUnchanged(t, repo, snapRepo)
		testutil.AssertRepoUnchanged(t, origin, snapOrigin)

		code, out, errS = runInProcCLI(reg, repo, "publish", "--dry-run", "--sudo", "dropme", "--pre-finish-handled")
		testutil.AssertExitErrCode(t, code, out, errS, 2, errcode.ErrInvalidUsage)
		testutil.AssertRepoUnchanged(t, repo, snapRepo)

		code, out, errS = runInProcCLI(reg, repo, "deliver", "--yolo", "--sudo", "dropme", "--pre-finish-handled")
		testutil.AssertExitErrCode(t, code, out, errS, 2, errcode.ErrInvalidUsage)
		testutil.AssertRepoUnchanged(t, repo, snapRepo)

		code, out, errS = runInProcCLI(reg, repo, fDeliver...)
		if code != 0 || errS != "" {
			t.Fatalf("deliver --yolo --pre-finish-handled failed: code=%d out=%q err=%q", code, out, errS)
		}
		_, dataM := decodeHintEnvelope(t, out)
		routeM, _ := dataM["route"].(map[string]any)
		if dataM["status"] != "awaiting_confirmation" || routeM["block_reason"] != "release_manual_unconfirmed" {
			t.Fatalf("expected release_manual_unconfirmed awaiting_confirmation, got %s", out)
		}
		if len(jsonStrSlice(dataM["followup_args"])) != 0 {
			t.Fatalf("release_manual_unconfirmed must not set followup_args: %s", out)
		}
		wantManualConfirm := []string{"verify", "--release", "--confirm-manual"}
		if got := jsonStrSlice(dataM["confirmation_args"]); !slices.Equal(got, wantManualConfirm) {
			t.Fatalf("confirmation_args = %v, want %v", got, wantManualConfirm)
		}

		// 3) Confirm manual -> resume with same --pre-finish-handled reaches publish confirmation / dry_run with no second pre_finish.
		if c, o, e := runInProcCLI(reg, repo, "verify", "--release", "--confirm-manual"); c != 0 || e != "" {
			t.Fatalf("verify --release --confirm-manual failed: code=%d out=%q err=%q", c, o, e)
		}
		code, out, errS = runInProcCLI(reg, repo, "deliver", "--pre-finish-handled")
		if code != 0 || errS != "" {
			t.Fatalf("deliver --pre-finish-handled after confirm failed: code=%d out=%q err=%q", code, out, errS)
		}
		envPubConf, dataPubConf := decodeHintEnvelope(t, out)
		if dataPubConf["status"] != "awaiting_confirmation" || envPubConf.DispatchHint != nil {
			t.Fatalf("expected publish awaiting_confirmation without second pre_finish, got %s", out)
		}
		pubConfArgs := jsonStrSlice(dataPubConf["confirmation_args"])
		if len(pubConfArgs) < 2 || pubConfArgs[0] != "publish" || !slices.Contains(pubConfArgs, "--pre-finish-handled") ||
			slices.Contains(pubConfArgs, "--yolo") || slices.Contains(pubConfArgs, "--sudo") {
			t.Fatalf("unexpected publish confirmation_args: %v", pubConfArgs)
		}
		code, out, errS = runInProcCLI(reg, repo, "publish", "--dry-run", "--pre-finish-handled")
		if code != 0 || errS != "" {
			t.Fatalf("publish --dry-run --pre-finish-handled after confirm failed: code=%d out=%q err=%q", code, out, errS)
		}
		envDry, dataDry := decodeHintEnvelope(t, out)
		if dataDry["status"] != "dry_run" || envDry.DispatchHint != nil {
			t.Fatalf("expected dry_run with no repeated hint, got %s", out)
		}

		// 4) pre_finish rule edits business code -> new candidate H2 invalidates BOTH verify --release cache and manual confirmation.
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 120 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "chore: pre_finish edit H2")
		snapH2 := testutil.SnapshotDir(t, repo)

		code, out, errS = runInProcCLI(reg, repo, "publish", "--dry-run", "--pre-finish-handled")
		testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrDeliveryBlocked)
		if !strings.Contains(errS, `"verify"`) {
			t.Fatalf("expected H2 publish blocked at verify, got %q", errS)
		}
		testutil.AssertRepoUnchanged(t, repo, snapH2)

		if c, o, e := runInProcCLI(reg, repo, "verify", "--release"); c != 0 || e != "" {
			t.Fatalf("H2 verify --release failed: code=%d out=%q err=%q", c, o, e)
		}
		recordCRAndFA(t, reg, repo)
		snapH2AfterV := testutil.SnapshotDir(t, repo)
		code, out, errS = runInProcCLI(reg, repo, "publish", "--dry-run", "--pre-finish-handled")
		testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrDeliveryBlocked)
		if !strings.Contains(errS, "mdf verify --release --confirm-manual") {
			t.Fatalf("expected H2 publish blocked at manual confirmation after old confirm invalidated, got %q", errS)
		}
		testutil.AssertRepoUnchanged(t, repo, snapH2AfterV)

		if c, o, e := runInProcCLI(reg, repo, "verify", "--release", "--confirm-manual"); c != 0 || e != "" {
			t.Fatalf("H2 verify --release --confirm-manual failed: code=%d out=%q err=%q", c, o, e)
		}
		code, out, errS = runInProcCLI(reg, repo, "publish", "--dry-run", "--pre-finish-handled")
		if code != 0 || errS != "" {
			t.Fatalf("H2 publish --dry-run recovery failed: code=%d out=%q err=%q", code, out, errS)
		}
		if _, d := decodeHintEnvelope(t, out); d["status"] != "dry_run" {
			t.Fatalf("expected dry_run on H2 recovery, got %s", out)
		}
	})

	t.Run("pure archive release runs 172 checks without pre_finish stop", func(t *testing.T) {
		t.Parallel()
		covPctFile := filepath.Join(t.TempDir(), "pct.txt")
		writeFileDel(t, filepath.Dir(covPctFile), filepath.Base(covPctFile), "85\n")
		script := "#!/bin/sh\nset -eu\npct=$(cat \"" + covPctFile + "\")\n" +
			"if [ -n \"${MDF_COVERAGE_OUT:-}\" ]; then printf '{\"metrics\":{\"lines\":{\"covered\":%s,\"total\":100}}}\\n' \"$pct\" > \"$MDF_COVERAGE_OUT\"; fi\n"
		cfg := `trunk: main
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
verification:
  release:
    coverage_targets:
      lines: 90
    manual:
      - tests/playbooks/rel.md
modules:
  a:
    path: pkg/a
    test_cmd: "sh scripts/cov.sh $MDF_COVERAGE_OUT"
    docs: none
`
		_, repo := setupHookCLIOriginRepo(t, cfg, true)
		writeFileDel(t, repo, "scripts/cov.sh", script)
		writeFileDel(t, repo, "tests/playbooks/rel.md", "---\nsuites: [release]\n---\n\nManual check.\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "chore: add cov and playbook")
		runGitDel(t, repo, "push", "origin", "main")
		reg := buildHookTestRegistry(nil)

		runGitDel(t, repo, "checkout", "-b", "release/v1.3.0")
		writeFileDel(t, repo, "CHANGELOG.md", "# Changelog\n\n## [1.3.0] - 2026-12-29\n\n### Added\n- Archive\n")
		writeFileDel(t, repo, "changes/1.3.0/item.md", "---\ncategory: Added\n---\n\n- archive item\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "chore(release): 1.3.0 archive")

		code, out, errS := runInProcCLI(reg, repo, "verify", "--release")
		if code != 1 || !strings.Contains(errS, string(verify.ErrVerifyFailed)) || !strings.Contains(out, `"coverage_below_threshold"`) {
			t.Fatalf("expected 85%% coverage_below_threshold verify --release failure, got code=%d out=%q err=%q", code, out, errS)
		}
		writeFileDel(t, filepath.Dir(covPctFile), filepath.Base(covPctFile), "92\n")
		if c, o, e := runInProcCLI(reg, repo, "verify", "--release"); c != 0 || e != "" {
			t.Fatalf("92%% verify --release recovery failed: code=%d out=%q err=%q", c, o, e)
		}

		// Without --pre-finish-handled, pure archive release must show pre_finish=empty and stop at manual confirmation.
		code, out, errS = runInProcCLI(reg, repo, "deliver", "--yolo")
		if code != 0 || errS != "" {
			t.Fatalf("deliver --yolo pure archive failed: code=%d out=%q err=%q", code, out, errS)
		}
		_, data := decodeHintEnvelope(t, out)
		routeMap, _ := data["route"].(map[string]any)
		pfMap, _ := routeMap["pre_finish"].(map[string]any)
		if pfMap["status"] != "empty" || routeMap["block_reason"] != "release_manual_unconfirmed" {
			t.Fatalf("expected pure archive pre_finish=empty and block_reason=release_manual_unconfirmed, got %s", out)
		}
		if c, o, e := runInProcCLI(reg, repo, "verify", "--release", "--confirm-manual"); c != 0 || e != "" {
			t.Fatalf("verify --release --confirm-manual failed: code=%d out=%q err=%q", c, o, e)
		}
		code, out, errS = runInProcCLI(reg, repo, "publish", "--dry-run")
		if code != 0 || errS != "" {
			t.Fatalf("pure archive publish --dry-run failed: code=%d out=%q err=%q", code, out, errS)
		}
		if env, d := decodeHintEnvelope(t, out); d["status"] != "dry_run" || env.DispatchHint != nil {
			t.Fatalf("expected dry_run without pre_finish hint, got %s", out)
		}
	})

	t.Run("support maintenance line ignores pre_finish and enforces 172 guards", func(t *testing.T) {
		t.Parallel()
		cfg := `trunk: main
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs: none
`
		origin, repo := setupHookCLIOriginRepo(t, cfg, true)
		writeFileDel(t, repo, "CHANGELOG.md", "# Changelog\n\n## [1.1.0] - 2026-12-29\n\n### Added\n- init\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "chore: changelog 1.1.0")
		runGitDel(t, repo, "push", "origin", "main")
		runGitDel(t, repo, "checkout", "-b", "support/1.1")
		writeFileDel(t, repo, "CHANGELOG.md", "# Changelog\n\n## [1.1.1] - 2026-12-29\n\n### Fixed\n- patch\n\n## [1.1.0] - 2026-12-29\n\n### Added\n- init\n")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 111 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "fix: patch 1.1.1")
		runGitDel(t, repo, "push", "-u", "origin", "support/1.1")
		supHead := strings.TrimSpace(runGitDel(t, repo, "rev-parse", "HEAD"))
		reg := buildHookTestRegistry(nil)

		// Unmerged patch branch must be rejected with ERR_NOT_MERGED (zero tag/bare mutation).
		runGitDel(t, repo, "checkout", "-b", "fix/unmerged-111")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 112 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "fix: unmerged")
		snapPatch := testutil.SnapshotDir(t, repo)
		snapOrigin := testutil.SnapshotDir(t, origin)
		code, out, errS := runInProcCLI(reg, repo, "publish", "1.1.1", "--target", "support/1.1")
		testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrNotMerged)
		testutil.AssertRepoUnchanged(t, repo, snapPatch)
		testutil.AssertRepoUnchanged(t, origin, snapOrigin)

		// Switch back to support/1.1 (M): --sudo must be rejected by #172; verified M publishes dry_run without pre_finish!
		runGitDel(t, repo, "checkout", "support/1.1")
		if got := strings.TrimSpace(runGitDel(t, repo, "rev-parse", "HEAD")); got != supHead {
			t.Fatalf("unexpected support HEAD %s != %s", got, supHead)
		}
		snapSup := testutil.SnapshotDir(t, repo)
		code, out, errS = runInProcCLI(reg, repo, "publish", "1.1.1", "--target", "support/1.1", "--sudo", "nope")
		testutil.AssertExitErrCode(t, code, out, errS, 2, errcode.ErrInvalidUsage)
		testutil.AssertRepoUnchanged(t, repo, snapSup)
		testutil.AssertRepoUnchanged(t, origin, snapOrigin)

		if c, o, e := runInProcCLI(reg, repo, "verify", "--release"); c != 0 || e != "" {
			t.Fatalf("support verify --release failed: code=%d out=%q err=%q", c, o, e)
		}
		code, out, errS = runInProcCLI(reg, repo, "publish", "1.1.1", "--target", "support/1.1", "--dry-run")
		if code != 0 || errS != "" {
			t.Fatalf("support publish --dry-run failed: code=%d out=%q err=%q", code, out, errS)
		}
		if env, d := decodeHintEnvelope(t, out); d["status"] != "dry_run" || env.DispatchHint != nil {
			t.Fatalf("support publish must not trigger pre_finish hook, got %s", out)
		}
	})

	t.Run("until stage ordinals on release and daily flows", func(t *testing.T) {
		t.Parallel()
		if !(route.StageOrdinalForFlow("release", route.StagePreFinish) < route.StageOrdinalForFlow("release", route.StageFact) &&
			route.StageOrdinalForFlow("release", route.StageFact) < route.StageOrdinalForFlow("release", route.StagePublish)) {
			t.Fatalf("expected release ordinals pre-finish < fact < publish")
		}
		cfg := `trunk: main
merge_mode: local
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
verification:
  release:
    manual:
      - tests/playbooks/rel.md
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs:
      - docs/system/a.md
`
		_, repo := setupHookCLIOriginRepo(t, cfg, true)
		writeFileDel(t, repo, "docs/system/a.md", "# a\n\nTracks [a.go](../../pkg/a/a.go).\n")
		writeFileDel(t, repo, "tests/playbooks/rel.md", "---\nsuites: [release]\n---\n\nManual check.\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "chore: playbook")
		runGitDel(t, repo, "push", "origin", "main")
		reg := buildHookTestRegistry(nil)

		// Daily flow --until verify / code-review / pre-finish / fact
		runGitDel(t, repo, "checkout", "-b", "feat/until-daily")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 21 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "feat: daily until")

		for _, tc := range []struct {
			until string
			extra []string
			want  route.Stage
		}{
			{until: "verify", want: route.StageVerify},
			{until: "code-review", want: route.StageCodeReview},
			{until: "pre-finish", want: route.StagePreFinish},
			{until: "fact", extra: []string{"--pre-finish-handled"}, want: route.StageFact},
		} {
			if tc.until == "code-review" {
				if c, o, e := runInProcCLI(reg, repo, "verify"); c != 0 || e != "" {
					t.Fatalf("daily verify failed: code=%d out=%q err=%q", c, o, e)
				}
			}
			if tc.until == "pre-finish" {
				passVerifyAndCRInProc(t, reg, repo)
			}
			args := append([]string{"deliver", "--until", tc.until}, tc.extra...)
			code, out, errS := runInProcCLI(reg, repo, args...)
			if code != 0 || errS != "" {
				t.Fatalf("daily deliver %v failed: code=%d out=%q err=%q", args, code, out, errS)
			}
			_, d := decodeHintEnvelope(t, out)
			rm, _ := d["route"].(map[string]any)
			if rm["stopped_until"] != true || rm["next_stage"] != string(tc.want) {
				t.Fatalf("daily deliver %v expected stopped_until=true next_stage=%s, got %s", args, tc.want, out)
			}
		}

		// Release flow --until pre-finish and --until fact
		runGitDel(t, repo, "checkout", "-b", "release/v1.4.0", "main")
		writeFileDel(t, repo, "CHANGELOG.md", "# Changelog\n\n## [1.4.0] - 2026-12-29\n\n### Added\n- R\n")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 24 }\n")
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "chore(release): 1.4.0")
		if c, o, e := runInProcCLI(reg, repo, "verify", "--release"); c != 0 || e != "" {
			t.Fatalf("release verify --release failed: code=%d out=%q err=%q", c, o, e)
		}
		// Record CR on W so pre-finish is reached.
		c, o, e := runInProcCLI(reg, repo, "cr")
		if c != 0 || e != "" {
			t.Fatalf("release cr failed: code=%d out=%q err=%q", c, o, e)
		}
		var crEnv struct {
			Data struct {
				CodeDigest string `json:"code_digest"`
			} `json:"data"`
		}
		_ = json.Unmarshal([]byte(o), &crEnv)
		rec := filepath.Join(t.TempDir(), "cr.json")
		_ = os.WriteFile(rec, []byte(fmt.Sprintf(`{"code_digest":%q,"findings":[]}`, crEnv.Data.CodeDigest)), 0o600)
		if c, o, e = runInProcCLI(reg, repo, "cr", "--record", rec); c != 0 || e != "" {
			t.Fatalf("release cr --record failed: code=%d out=%q err=%q", c, o, e)
		}

		code, out, errS := runInProcCLI(reg, repo, "deliver", "--until", "pre-finish")
		if code != 0 || errS != "" {
			t.Fatalf("release deliver --until pre-finish failed: code=%d out=%q err=%q", code, out, errS)
		}
		_, dr1 := decodeHintEnvelope(t, out)
		rm1, _ := dr1["route"].(map[string]any)
		if rm1["stopped_until"] != true || rm1["next_stage"] != string(route.StagePreFinish) {
			t.Fatalf("release --until pre-finish expected stopped_until=true next_stage=pre-finish, got %s", out)
		}

		code, out, errS = runInProcCLI(reg, repo, "deliver", "--until", "fact", "--pre-finish-handled")
		if code != 0 || errS != "" {
			t.Fatalf("release deliver --until fact failed: code=%d out=%q err=%q", code, out, errS)
		}
		_, dr2 := decodeHintEnvelope(t, out)
		rm2, _ := dr2["route"].(map[string]any)
		if rm2["stopped_until"] != true || rm2["next_stage"] != string(route.StageFact) {
			t.Fatalf("release --until fact expected stopped_until=true next_stage=fact, got %s", out)
		}
	})
}

func TestHooksCLI_DirectPRMergePartialPreFinishZeroFetchAndDryRun_193(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		bindingPartial bool
		cliPartial     bool
	}{
		{name: "binding_partial", bindingPartial: true},
		{name: "cli_partial", cliPartial: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := `trunk: main
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs: none
`
			origin, repo := setupHookCLIOriginRepo(t, cfg, true)
			client := newInMemForgeClient(map[string]forge.WorkItem{
				"#43": {ID: "#43", Title: "[FINAL] Partial direct", Kind: forge.KindPRP, State: "open", Status: forge.StatusBacklog},
			})
			execSpy := &countingExecRunner{base: forge.OSExecRunner{}}
			deps := prWatchDeps{Runner: execSpy, Git: gitprobe.ExecGitRunner{}, Clock: pr.RealClock{}, Client: client}
			reg := NewRegistry()
			reg.Register(newStartCommand(workItemDeps{Runner: execSpy, Git: gitprobe.ExecGitRunner{}, Client: client}))
			reg.Register(Command{Name: "verify", Group: "core", Summary: "verify", Usage: "mdf verify", Run: runVerify})
			reg.Register(Command{Name: "cr", Group: "quality", Summary: "cr", Usage: "mdf cr", Run: runCR})
			reg.Register(Command{Name: "fa", Group: "quality", Summary: "fa", Usage: "mdf fa", Run: runFA})
			reg.Register(newPRCommand(deps))
			reg.Register(newMergeCommand(deps))
			reg.Register(newDeliverCommand(deps))

			startArgs := []string{"start", "#43", "feat/direct-part"}
			if tc.bindingPartial {
				startArgs = append(startArgs, "--partial")
			}
			code, out, errS := runInProcCLI(reg, repo, startArgs...)
			if code != 0 || errS != "" {
				t.Fatalf("start failed: code=%d out=%q err=%q", code, out, errS)
			}
			_, dStart := decodeHintEnvelope(t, out)
			wtPath, _ := dStart["worktree_path"].(string)

			writeFileDel(t, wtPath, "pkg/a/a.go", "package a\nfunc F() int { return 9 }\n")
			runGitDel(t, wtPath, "add", ".")
			runGitDel(t, wtPath, "commit", "-m", "feat: part")
			commitH := runGitDel(t, wtPath, "rev-parse", "HEAD")
			runGitDel(t, wtPath, "push", "-u", "origin", "feat/direct-part")

			client.prs = append(client.prs, forge.PullRequest{
				Number:   43,
				State:    "open",
				BaseRef:  "main",
				HeadRef:  "feat/direct-part",
				HeadSHA:  commitH,
				Title:    "feat: part",
				Body:     "Closes #43",
				SameRepo: true,
			})
			passVerifyAndCRInProc(t, reg, wtPath)

			// Advance bare origin/main so local tracking ref is stale.
			other := filepath.Join(t.TempDir(), "other")
			runGitDel(t, filepath.Dir(other), "clone", "-b", "main", origin, other)
			writeFileDel(t, other, "UNRELATED.txt", "target moved\n")
			runGitDel(t, other, "add", "UNRELATED.txt")
			runGitDel(t, other, "commit", "-m", "chore: advance main")
			runGitDel(t, other, "push", "origin", "main")

			extra := []string{}
			if tc.cliPartial {
				extra = append(extra, "--partial")
			}
			parentDir := filepath.Dir(repo)
			snap := testutil.SnapshotDir(t, parentDir)

			// 1) pr --dry-run (reuses already-read Pull: ResolvePR count == 1)
			execSpy.reset()
			client.mu.Lock()
			resBefore := client.counts["resolvePR"]
			client.mu.Unlock()
			args := append([]string{"pr", "--dry-run"}, extra...)
			code, out, errS = runInProcCLI(reg, wtPath, args...)
			testutil.AssertExitErrCode(t, code, out, errS, 1, "ERR_WORKITEM_BLOCKED")
			testutil.AssertRepoUnchanged(t, parentDir, snap)
			client.mu.Lock()
			resDiff := client.counts["resolvePR"] - resBefore
			client.mu.Unlock()
			if resDiff != 1 {
				t.Fatalf("pr --dry-run expected 1 ResolvePR call (reusing dryLanding.Pull), got %d", resDiff)
			}
			if execSpy.fetches != 0 || execSpy.pushes != 0 {
				t.Fatalf("pr --dry-run violated zero fetch/push: fetches=%d pushes=%d", execSpy.fetches, execSpy.pushes)
			}

			// 2) merge --dry-run (reuses already-read Pull: ResolvePR count == 1)
			execSpy.reset()
			client.mu.Lock()
			resBefore = client.counts["resolvePR"]
			client.mu.Unlock()
			args = append([]string{"merge", "--dry-run"}, extra...)
			code, out, errS = runInProcCLI(reg, wtPath, args...)
			testutil.AssertExitErrCode(t, code, out, errS, 1, "ERR_WORKITEM_BLOCKED")
			testutil.AssertRepoUnchanged(t, parentDir, snap)
			client.mu.Lock()
			resDiff = client.counts["resolvePR"] - resBefore
			client.mu.Unlock()
			if resDiff != 1 {
				t.Fatalf("merge --dry-run expected 1 ResolvePR call (reusing dryLanding.Pull), got %d", resDiff)
			}
			if execSpy.fetches != 0 || execSpy.pushes != 0 {
				t.Fatalf("merge --dry-run violated zero fetch/push: fetches=%d pushes=%d", execSpy.fetches, execSpy.pushes)
			}

			// 3) direct pr formal -> ERR_WORKITEM_BLOCKED before fetch or pre_finish hook
			execSpy.reset()
			args = append([]string{"pr"}, extra...)
			code, out, errS = runInProcCLI(reg, wtPath, args...)
			testutil.AssertExitErrCode(t, code, out, errS, 1, "ERR_WORKITEM_BLOCKED")
			testutil.AssertRepoUnchanged(t, parentDir, snap)
			if execSpy.fetches != 0 || execSpy.pushes != 0 || client.counts["updatePR"] != 0 || client.counts["createPR"] != 0 {
				t.Fatalf("direct pr violated zero fetch/write: fetches=%d pushes=%d", execSpy.fetches, execSpy.pushes)
			}

			// 4) direct merge formal -> ERR_WORKITEM_BLOCKED before fetch or pre_finish hook
			execSpy.reset()
			args = append([]string{"merge"}, extra...)
			code, out, errS = runInProcCLI(reg, wtPath, args...)
			testutil.AssertExitErrCode(t, code, out, errS, 1, "ERR_WORKITEM_BLOCKED")
			testutil.AssertRepoUnchanged(t, parentDir, snap)
			if execSpy.fetches != 0 || execSpy.pushes != 0 || client.counts["mergePR"] != 0 {
				t.Fatalf("direct merge violated zero fetch/write: fetches=%d pushes=%d", execSpy.fetches, execSpy.pushes)
			}

			// 5) Paired recovery: fix PR body to safe "Ref #43" -> dry-run and formal proceed cleanly to pre_finish hook.
			client.mu.Lock()
			client.prs[0].Body = "Ref #43"
			client.mu.Unlock()
			for _, cmdArgs := range [][]string{
				append([]string{"pr", "--dry-run"}, extra...),
				append([]string{"merge", "--dry-run"}, extra...),
				append([]string{"pr"}, extra...),
			} {
				code, out, errS = runInProcCLI(reg, wtPath, cmdArgs...)
				if code != 0 || errS != "" {
					t.Fatalf("paired recovery %v failed: code=%d out=%q err=%q", cmdArgs, code, out, errS)
				}
				envRec, dataRec := decodeHintEnvelope(t, out)
				if dataRec["status"] != "awaiting_agent" || envRec.DispatchHint == nil || envRec.DispatchHint.Role != "pre_finish" {
					t.Fatalf("paired recovery %v expected pre_finish awaiting_agent, got %s", cmdArgs, out)
				}
			}
			// merge formal after origin/main was already refreshed should also cleanly return pre_finish awaiting_agent.
			code, out, errS = runInProcCLI(reg, wtPath, append([]string{"merge"}, extra...)...)
			if code != 0 || errS != "" {
				t.Fatalf("paired recovery merge failed: code=%d out=%q err=%q", code, out, errS)
			}
			envM, dataM := decodeHintEnvelope(t, out)
			if dataM["status"] != "awaiting_agent" || envM.DispatchHint == nil || envM.DispatchHint.Role != "pre_finish" {
				t.Fatalf("paired recovery merge expected pre_finish awaiting_agent, got %s", out)
			}
		})
	}
}

func TestHooksCLI_NextPreFinishHandledConfirmOnly_196(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		mergeMode string
		wantCmd   string
		extraArgs []string
	}{
		{name: "pr_ask", mergeMode: "pr", wantCmd: "pr"},
		{name: "pr_yolo", mergeMode: "pr", wantCmd: "pr", extraArgs: []string{"--yolo"}},
		{name: "merge_ask", mergeMode: "local", wantCmd: "merge"},
		{name: "merge_yolo", mergeMode: "local", wantCmd: "merge", extraArgs: []string{"--yolo"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := fmt.Sprintf(`trunk: main
merge_mode: %s
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs: none
`, tc.mergeMode)
			_, repo := setupHookCLIOriginRepo(t, cfg, true)
			client := newInMemForgeClient(nil)
			reg := buildHookTestRegistry(client)

			runGitDel(t, repo, "checkout", "-b", "feat/next-pf-confirm")
			writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 11 }\n")
			runGitDel(t, repo, "add", ".")
			runGitDel(t, repo, "commit", "-m", "feat: a")

			// Record CR without running verify so `next` runs verify and advances directly to PR/merge.
			code, out, errS := runInProcCLI(reg, repo, "cr")
			if code != 0 || errS != "" {
				t.Fatalf("cr failed: code=%d out=%q err=%q", code, out, errS)
			}
			var crEnv struct {
				Data struct {
					CodeDigest string `json:"code_digest"`
				} `json:"data"`
			}
			_ = json.Unmarshal([]byte(out), &crEnv)
			rec := filepath.Join(t.TempDir(), "cr.json")
			_ = os.WriteFile(rec, []byte(fmt.Sprintf(`{"code_digest":%q,"findings":[]}`, crEnv.Data.CodeDigest)), 0o644)
			if code, out, errS = runInProcCLI(reg, repo, "cr", "--record", rec); code != 0 || errS != "" {
				t.Fatalf("cr --record failed: code=%d out=%q err=%q", code, out, errS)
			}

			// Replay with --pre-finish-handled (ask and explicit --yolo): verify completes straight to PR/merge confirmation.
			nextArgs := append([]string{"next", "--pre-finish-handled"}, tc.extraArgs...)
			code, out, errS = runInProcCLI(reg, repo, nextArgs...)
			if code != 0 || errS != "" {
				t.Fatalf("next %v failed: code=%d out=%q err=%q", nextArgs, code, out, errS)
			}
			_, data := decodeHintEnvelope(t, out)
			if data["status"] != "advanced" {
				t.Fatalf("expected status=advanced, got %s", out)
			}
			cArgs := jsonStrSlice(data["confirmation_args"])
			if len(cArgs) == 0 || cArgs[0] != tc.wantCmd || !slices.Contains(cArgs, "--pre-finish-handled") ||
				slices.Contains(cArgs, "--yolo") || slices.Contains(cArgs, "--sudo") {
				t.Fatalf("unexpected confirmation_args=%v in %s", cArgs, out)
			}
			if _, hasFArgs := data["followup_args"]; hasFArgs {
				t.Fatalf("must NOT emit followup_args when confirmation_args is present: %s", out)
			}
			if _, hasFCmd := data["followup_command"]; hasFCmd {
				t.Fatalf("must NOT emit followup_command when confirmation_args is present: %s", out)
			}
		})
	}
}

func TestHooksCLI_UnpublishedReleasePartialPreFinish_R1(t *testing.T) {
	t.Parallel()
	cfg := `trunk: main
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs: none
`
	_, repo := setupHookCLIOriginRepo(t, cfg, true)
	client := newInMemForgeClient(map[string]forge.WorkItem{
		"#71": {ID: "#71", Title: "[FINAL] Release partial", Kind: forge.KindPRP, State: "open", Status: forge.StatusBacklog},
	})
	execSpy := &countingExecRunner{base: forge.OSExecRunner{}}
	deps := prWatchDeps{Runner: execSpy, Git: gitprobe.ExecGitRunner{}, Clock: pr.RealClock{}, Client: client}
	reg := NewRegistry()
	reg.Register(Command{Name: "verify", Group: "core", Summary: "verify", Usage: "mdf verify", Run: runVerify})
	reg.Register(Command{Name: "cr", Group: "quality", Summary: "cr", Usage: "mdf cr", Run: runCR})
	reg.Register(Command{Name: "fa", Group: "quality", Summary: "fa", Usage: "mdf fa", Run: runFA})
	reg.Register(newPRCommand(deps))
	reg.Register(newMergeCommand(deps))
	reg.Register(newDeliverCommand(deps))
	reg.Register(newNextCommand(deps))

	runGitDel(t, repo, "checkout", "-b", "release/v1.2.0")
	writeFileDel(t, repo, "CHANGELOG.md", "# Changelog\n\n## [1.2.0] - 2026-12-30\n\n### Added\n- R\n")
	writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 71 }\n")
	runGitDel(t, repo, "add", ".")
	runGitDel(t, repo, "commit", "-m", "chore(release): 1.2.0")
	headOID := runGitDel(t, repo, "rev-parse", "HEAD")

	if c, o, e := runInProcCLI(reg, repo, "verify", "--release"); c != 0 || e != "" {
		t.Fatalf("verify --release failed: code=%d out=%q err=%q", c, o, e)
	}
	passVerifyAndCRInProc(t, reg, repo)

	client.prs = append(client.prs, forge.PullRequest{
		Number:   82,
		State:    "open",
		Draft:    true,
		BaseRef:  "main",
		HeadRef:  "release/v1.2.0",
		HeadSHA:  headOID,
		Title:    "Closes #71",
		Body:     "Draft release notes",
		SameRepo: true,
	})

	parentDir := filepath.Dir(repo)
	directCases := [][]string{
		{"pr", "--draft", "--no-watch", "--title", "Ref #71", "--partial", "--repo", "acme/synth"},
		{"pr", "--draft", "--dry-run", "--no-watch", "--title", "Ref #71", "--partial", "--repo", "acme/synth"},
		{"merge", "--pr", "82", "--partial", "--repo", "acme/synth"},
		{"merge", "--pr", "82", "--dry-run", "--partial", "--repo", "acme/synth"},
	}

	snap := testutil.SnapshotDir(t, parentDir)
	for _, cmdArgs := range directCases {
		execSpy.reset()
		client.mu.Lock()
		resBefore := client.counts["resolvePR"]
		client.mu.Unlock()
		code, out, errS := runInProcCLI(reg, repo, cmdArgs...)
		testutil.AssertExitErrCode(t, code, out, errS, 1, "ERR_WORKITEM_BLOCKED")
		testutil.AssertRepoUnchanged(t, parentDir, snap)
		client.mu.Lock()
		resDiff := client.counts["resolvePR"] - resBefore
		client.mu.Unlock()
		if resDiff != 1 {
			t.Fatalf("%v expected exactly 1 ResolvePR call, got %d", cmdArgs, resDiff)
		}
		if execSpy.fetches != 0 || execSpy.pushes != 0 {
			t.Fatalf("%v violated zero fetch/push: fetches=%d pushes=%d", cmdArgs, execSpy.fetches, execSpy.pushes)
		}
	}

	// Paired recovery for direct commands strictly WITHOUT any local delivery binding.
	client.mu.Lock()
	client.prs[0].Title = "Ref #71"
	client.mu.Unlock()
	for _, cmdArgs := range directCases {
		execSpy.reset()
		client.mu.Lock()
		resBefore := client.counts["resolvePR"]
		client.mu.Unlock()
		code, out, errS := runInProcCLI(reg, repo, cmdArgs...)
		if code != 0 || errS != "" {
			t.Fatalf("unbound recovery %v failed: code=%d out=%q err=%q", cmdArgs, code, out, errS)
		}
		envRec, dataRec := decodeHintEnvelope(t, out)
		if dataRec["status"] != "awaiting_agent" || envRec.DispatchHint == nil || envRec.DispatchHint.Role != "pre_finish" {
			t.Fatalf("unbound recovery %v expected awaiting_agent/pre_finish, got %s", cmdArgs, out)
		}
		client.mu.Lock()
		resDiff := client.counts["resolvePR"] - resBefore
		client.mu.Unlock()
		if resDiff != 1 {
			t.Fatalf("unbound recovery %v expected 1 ResolvePR call, got %d", cmdArgs, resDiff)
		}
	}

	// deliver/next with persisted DeliveryBinding{Partial:true} on unpublished release.
	client.mu.Lock()
	client.prs[0].Title = "Closes #71"
	client.mu.Unlock()
	commonDir := runGitDel(t, repo, "rev-parse", "--git-common-dir")
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(repo, commonDir)
	}
	if err := workitem.WriteDeliveryBinding(commonDir, deriveDeliverySlug("release/v1.2.0"), workitem.DeliveryBinding{
		ItemID:  "#71",
		Kind:    forge.KindPRP,
		Partial: true,
	}); err != nil {
		t.Fatalf("write delivery binding: %v", err)
	}
	deliverCases := [][]string{
		{"deliver", "--yolo", "--repo", "acme/synth"},
		{"next", "--yolo", "--repo", "acme/synth"},
	}
	snapWithBinding := testutil.SnapshotDir(t, parentDir)
	for _, cmdArgs := range deliverCases {
		execSpy.reset()
		client.mu.Lock()
		resBefore := client.counts["resolvePR"]
		client.mu.Unlock()
		code, out, errS := runInProcCLI(reg, repo, cmdArgs...)
		testutil.AssertExitErrCode(t, code, out, errS, 1, "ERR_WORKITEM_BLOCKED")
		testutil.AssertRepoUnchanged(t, parentDir, snapWithBinding)
		client.mu.Lock()
		resDiff := client.counts["resolvePR"] - resBefore
		client.mu.Unlock()
		if resDiff != 1 {
			t.Fatalf("%v expected exactly 1 ResolvePR call, got %d", cmdArgs, resDiff)
		}
		if execSpy.fetches != 0 || execSpy.pushes != 0 {
			t.Fatalf("%v violated zero fetch/push: fetches=%d pushes=%d", cmdArgs, execSpy.fetches, execSpy.pushes)
		}
	}

	// Paired recovery for deliver/next: change PR #82 title to safe "Ref #71".
	client.mu.Lock()
	client.prs[0].Title = "Ref #71"
	client.mu.Unlock()
	for _, cmdArgs := range deliverCases {
		execSpy.reset()
		client.mu.Lock()
		resBefore := client.counts["resolvePR"]
		client.mu.Unlock()
		code, out, errS := runInProcCLI(reg, repo, cmdArgs...)
		if code != 0 || errS != "" {
			t.Fatalf("recovery %v failed: code=%d out=%q err=%q", cmdArgs, code, out, errS)
		}
		envRec, dataRec := decodeHintEnvelope(t, out)
		if dataRec["status"] != "awaiting_agent" || envRec.DispatchHint == nil || envRec.DispatchHint.Role != "pre_finish" {
			t.Fatalf("recovery %v expected awaiting_agent/pre_finish, got %s", cmdArgs, out)
		}
		client.mu.Lock()
		resDiff := client.counts["resolvePR"] - resBefore
		client.mu.Unlock()
		if resDiff != 1 {
			t.Fatalf("recovery %v expected 1 ResolvePR call, got %d", cmdArgs, resDiff)
		}
	}

	// No matching PR still reaches pre_finish cleanly.
	client.mu.Lock()
	client.prs = nil
	client.mu.Unlock()
	code, out, errS := runInProcCLI(reg, repo, "pr", "--draft", "--no-watch", "--title", "Ref #71", "--partial", "--repo", "acme/synth")
	if code != 0 || errS != "" {
		t.Fatalf("no-PR pr --draft failed: code=%d out=%q err=%q", code, out, errS)
	}
	envNoPR, dataNoPR := decodeHintEnvelope(t, out)
	if dataNoPR["status"] != "awaiting_agent" || envNoPR.DispatchHint == nil || envNoPR.DispatchHint.Role != "pre_finish" {
		t.Fatalf("no-PR pr --draft expected awaiting_agent/pre_finish, got %s", out)
	}

	// No Forge client degrades cleanly to pre_finish hook (zero fetch/push).
	noForgeReg := NewRegistry()
	noForgeReg.Register(newPRCommand(prWatchDeps{Runner: execSpy, Git: gitprobe.ExecGitRunner{}, Clock: pr.RealClock{}}))
	noForgeReg.Register(newMergeCommand(prWatchDeps{Runner: execSpy, Git: gitprobe.ExecGitRunner{}, Clock: pr.RealClock{}}))
	noForgeReg.Register(newDeliverCommand(prWatchDeps{Runner: execSpy, Git: gitprobe.ExecGitRunner{}, Clock: pr.RealClock{}}))
	for _, nfArgs := range [][]string{
		{"pr", "--draft", "--no-watch", "--title", "Ref #71", "--partial"},
		{"merge", "--partial"},
		{"deliver", "--yolo"},
	} {
		code, out, errS = runInProcCLI(noForgeReg, repo, nfArgs...)
		if code != 0 || errS != "" {
			t.Fatalf("no-Forge %v failed: code=%d out=%q err=%q", nfArgs, code, out, errS)
		}
		envNF, dataNF := decodeHintEnvelope(t, out)
		if dataNF["status"] != "awaiting_agent" || envNF.DispatchHint == nil || envNF.DispatchHint.Role != "pre_finish" {
			t.Fatalf("no-Forge %v expected awaiting_agent/pre_finish, got %s", nfArgs, out)
		}
	}
}

func TestHooksCLI_DeliverSudoSkipCRPartialPreFinishZeroWrite(t *testing.T) {
	t.Parallel()
	cfg := `trunk: main
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs: none
`
	_, repo := setupHookCLIOriginRepo(t, cfg, true)
	client := newInMemForgeClient(map[string]forge.WorkItem{
		"#43": {ID: "#43", Title: "[FINAL] Skip CR partial", Kind: forge.KindPRP, State: "open", Status: forge.StatusBacklog},
	})
	execSpy := &countingExecRunner{base: forge.OSExecRunner{}}
	deps := prWatchDeps{Runner: execSpy, Git: gitprobe.ExecGitRunner{}, Clock: pr.RealClock{}, Client: client}
	reg := NewRegistry()
	reg.Register(newStartCommand(workItemDeps{Runner: execSpy, Git: gitprobe.ExecGitRunner{}, Client: client}))
	reg.Register(Command{Name: "verify", Group: "core", Summary: "verify", Usage: "mdf verify", Run: runVerify})
	reg.Register(Command{Name: "cr", Group: "quality", Summary: "cr", Usage: "mdf cr", Run: runCR})
	reg.Register(Command{Name: "fa", Group: "quality", Summary: "fa", Usage: "mdf fa", Run: runFA})
	reg.Register(newDeliverCommand(deps))

	code, out, errS := runInProcCLI(reg, repo, "start", "#43", "feat/skip-cr-part", "--partial")
	if code != 0 || errS != "" {
		t.Fatalf("start --partial failed: code=%d out=%q err=%q", code, out, errS)
	}
	_, dStart := decodeHintEnvelope(t, out)
	wtPath, _ := dStart["worktree_path"].(string)

	writeFileDel(t, wtPath, "pkg/a/a.go", "package a\nfunc F() int { return 43 }\n")
	runGitDel(t, wtPath, "add", ".")
	runGitDel(t, wtPath, "commit", "-m", "feat: skip cr partial")
	headOID := runGitDel(t, wtPath, "rev-parse", "HEAD")
	if code, out, errS = runInProcCLI(reg, wtPath, "verify"); code != 0 || errS != "" {
		t.Fatalf("verify failed: code=%d out=%q err=%q", code, out, errS)
	}

	client.prs = append(client.prs, forge.PullRequest{
		Number:   43,
		State:    "open",
		BaseRef:  "main",
		HeadRef:  "feat/skip-cr-part",
		HeadSHA:  headOID,
		Title:    "feat: part",
		Body:     "Closes #43",
		SameRepo: true,
	})

	parentDir := filepath.Dir(repo)
	snap := testutil.SnapshotDir(t, parentDir)
	execSpy.reset()
	client.mu.Lock()
	resBefore := client.counts["resolvePR"]
	client.mu.Unlock()

	code, out, errS = runInProcCLI(reg, wtPath, "deliver", "--sudo", "allow CR skip once", "--repo", "acme/synth")
	testutil.AssertExitErrCode(t, code, out, errS, 1, "ERR_WORKITEM_BLOCKED")
	testutil.AssertRepoUnchanged(t, parentDir, snap)
	client.mu.Lock()
	resDiff := client.counts["resolvePR"] - resBefore
	client.mu.Unlock()
	if resDiff != 1 {
		t.Fatalf("deliver --sudo expected 1 ResolvePR call (reusing cachedOpenPR), got %d", resDiff)
	}
	if execSpy.fetches != 0 || execSpy.pushes != 0 {
		t.Fatalf("deliver --sudo violated zero fetch/push: fetches=%d pushes=%d", execSpy.fetches, execSpy.pushes)
	}

	// Paired recovery: change PR body to safe "Ref #43" -> records skip:code-review and reaches pre_finish hook.
	client.mu.Lock()
	client.prs[0].Body = "Ref #43"
	client.mu.Unlock()
	code, out, errS = runInProcCLI(reg, wtPath, "deliver", "--sudo", "allow CR skip once", "--repo", "acme/synth")
	if code != 0 || errS != "" {
		t.Fatalf("recovery deliver --sudo failed: code=%d out=%q err=%q", code, out, errS)
	}
	envRec, dataRec := decodeHintEnvelope(t, out)
	if dataRec["status"] != "awaiting_agent" || envRec.DispatchHint == nil || envRec.DispatchHint.Role != "pre_finish" {
		t.Fatalf("recovery deliver --sudo expected awaiting_agent/pre_finish, got %s", out)
	}
}

type authFailPRClient struct {
	*inMemForgeClient
	failAuth bool
	calls    int
}

func (c *authFailPRClient) ResolvePR(ctx context.Context, branch string, number int) (forge.PullRequest, error) {
	c.calls++
	if c.failAuth {
		return forge.PullRequest{}, errcode.New(errcode.ErrForgeAuth, "not logged in")
	}
	return c.inMemForgeClient.ResolvePR(ctx, branch, number)
}

func TestHooksCLI_UnpublishedReleaseTransitionsAndAuthSingleLookup_R1_R2(t *testing.T) {
	t.Parallel()
	newRelFixture := func(t *testing.T) (repo, wtPath, headOID, cntFile string, client *inMemForgeClient, execSpy *countingExecRunner, reg *Registry) {
		t.Helper()
		cntFile = filepath.Join(t.TempDir(), "verify.cnt")
		cfg := fmt.Sprintf(`trunk: main
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "sh -c 'echo x >> %s'"
    docs: none
`, cntFile)
		_, repo = setupHookCLIOriginRepo(t, cfg, true)
		client = newInMemForgeClient(map[string]forge.WorkItem{
			"#9":  {ID: "#9", Title: "[FINAL] Release owner", Kind: forge.KindPRP, State: "open", Status: forge.StatusBacklog},
			"#71": {ID: "#71", Title: "[FINAL] Cross item", Kind: forge.KindPRP, State: "open", Status: forge.StatusBacklog},
		})
		execSpy = &countingExecRunner{base: forge.OSExecRunner{}}
		deps := prWatchDeps{Runner: execSpy, Git: gitprobe.ExecGitRunner{}, Clock: pr.RealClock{}, Client: client}
		reg = NewRegistry()
		reg.Register(newStartCommand(workItemDeps{Runner: execSpy, Git: gitprobe.ExecGitRunner{}, Client: client}))
		reg.Register(Command{Name: "verify", Group: "core", Summary: "verify", Usage: "mdf verify", Run: runVerify})
		reg.Register(Command{Name: "cr", Group: "quality", Summary: "cr", Usage: "mdf cr", Run: runCR})
		reg.Register(Command{Name: "fa", Group: "quality", Summary: "fa", Usage: "mdf fa", Run: runFA})
		reg.Register(newDeliverCommand(deps))
		reg.Register(newNextCommand(deps))

		code, out, errS := runInProcCLI(reg, repo, "start", "#9", "release/v1.2.0", "--partial")
		if code != 0 || errS != "" {
			t.Fatalf("start release --partial failed: code=%d out=%q err=%q", code, out, errS)
		}
		_, dStart := decodeHintEnvelope(t, out)
		wtPath, _ = dStart["worktree_path"].(string)

		writeFileDel(t, wtPath, "CHANGELOG.md", "# Changelog\n\n## [1.2.0] - 2026-12-30\n\n### Added\n- R\n")
		writeFileDel(t, wtPath, "pkg/a/a.go", "package a\nfunc F() int { return 71 }\n")
		runGitDel(t, wtPath, "add", ".")
		runGitDel(t, wtPath, "commit", "-m", "chore(release): 1.2.0")
		headOID = runGitDel(t, wtPath, "rev-parse", "HEAD")
		runGitDel(t, wtPath, "push", "-u", "origin", "release/v1.2.0")

		client.prs = append(client.prs, forge.PullRequest{
			Number:   82,
			State:    "open",
			Draft:    true,
			BaseRef:  "main",
			HeadRef:  "release/v1.2.0",
			HeadSHA:  headOID,
			Title:    "chore: release 1.2.0",
			Body:     "Closes #71",
			SameRepo: true,
		})
		return repo, wtPath, headOID, cntFile, client, execSpy, reg
	}

	t.Run("cr_skip_next_and_deliver", func(t *testing.T) {
		t.Parallel()
		repo, wtPath, _, _, client, execSpy, reg := newRelFixture(t)
		if c, o, e := runInProcCLI(reg, wtPath, "verify", "--release"); c != 0 || e != "" {
			t.Fatalf("verify --release failed: code=%d out=%q err=%q", c, o, e)
		}
		parentDir := filepath.Dir(repo)
		snap := testutil.SnapshotDir(t, parentDir)

		for _, cmdArgs := range [][]string{
			{"next", "--sudo", "allow CR skip once", "--yolo", "--repo", "acme/synth"},
			{"deliver", "--sudo", "allow CR skip once", "--yolo", "--repo", "acme/synth"},
		} {
			execSpy.reset()
			client.mu.Lock()
			resBefore := client.counts["resolvePR"]
			client.mu.Unlock()
			code, out, errS := runInProcCLI(reg, wtPath, cmdArgs...)
			testutil.AssertExitErrCode(t, code, out, errS, 1, "ERR_WORKITEM_BLOCKED")
			testutil.AssertRepoUnchanged(t, parentDir, snap)
			client.mu.Lock()
			resDiff := client.counts["resolvePR"] - resBefore
			client.mu.Unlock()
			if resDiff != 1 {
				t.Fatalf("%v expected 1 ResolvePR call, got %d", cmdArgs, resDiff)
			}
			if execSpy.fetches != 0 || execSpy.pushes != 0 {
				t.Fatalf("%v violated zero fetch/push: fetches=%d pushes=%d", cmdArgs, execSpy.fetches, execSpy.pushes)
			}
		}

		// Paired recovery: change PR #82 body to safe "Ref #71" -> single call records skip:code-review and hits hook.
		client.mu.Lock()
		client.prs[0].Body = "Ref #71"
		resBefore := client.counts["resolvePR"]
		client.mu.Unlock()
		code, out, errS := runInProcCLI(reg, wtPath, "next", "--sudo", "allow CR skip once", "--yolo", "--repo", "acme/synth")
		if code != 0 || errS != "" {
			t.Fatalf("recovery next --sudo failed: code=%d out=%q err=%q", code, out, errS)
		}
		client.mu.Lock()
		resDiff := client.counts["resolvePR"] - resBefore
		client.mu.Unlock()
		if resDiff != 1 {
			t.Fatalf("recovery next --sudo expected 1 ResolvePR call, got %d", resDiff)
		}
		envRec, dataRec := decodeHintEnvelope(t, out)
		if dataRec["status"] != "awaiting_agent" || envRec.DispatchHint == nil || envRec.DispatchHint.Role != "pre_finish" {
			t.Fatalf("recovery next --sudo expected awaiting_agent/pre_finish, got %s", out)
		}
		if steps := jsonStrSlice(dataRec["steps_executed"]); !slices.Equal(steps, []string{"skip:code-review"}) {
			t.Fatalf("recovery next --sudo expected steps_executed=[skip:code-review], got %v", steps)
		}
	})

	t.Run("cr_skip_until_pre_finish_preserves_stop", func(t *testing.T) {
		t.Parallel()
		_, wtPath, _, _, _, _, reg := newRelFixture(t)
		if c, o, e := runInProcCLI(reg, wtPath, "verify", "--release"); c != 0 || e != "" {
			t.Fatalf("verify --release failed: code=%d out=%q err=%q", c, o, e)
		}
		code, out, errS := runInProcCLI(reg, wtPath, "deliver", "--sudo", "allow CR skip once", "--until", "pre-finish", "--repo", "acme/synth")
		if code != 0 || errS != "" {
			t.Fatalf("deliver --until pre-finish failed: code=%d out=%q err=%q", code, out, errS)
		}
		_, data := decodeHintEnvelope(t, out)
		rm, _ := data["route"].(map[string]any)
		if data["status"] != "stopped_until" || rm["next_stage"] != string(route.StagePreFinish) {
			t.Fatalf("expected stopped_until/pre-finish, got %s", out)
		}
	})

	t.Run("verify_rerun_next_and_deliver", func(t *testing.T) {
		t.Parallel()
		repo, wtPath, _, cntFile, client, execSpy, reg := newRelFixture(t)
		code, out, errS := runInProcCLI(reg, wtPath, "cr")
		if code != 0 || errS != "" {
			t.Fatalf("cr failed: code=%d out=%q err=%q", code, out, errS)
		}
		var crEnv struct {
			Data struct {
				CodeDigest string `json:"code_digest"`
			} `json:"data"`
		}
		_ = json.Unmarshal([]byte(out), &crEnv)
		rec := filepath.Join(t.TempDir(), "cr.json")
		_ = os.WriteFile(rec, []byte(fmt.Sprintf(`{"code_digest":%q,"findings":[]}`, crEnv.Data.CodeDigest)), 0o644)
		if code, out, errS = runInProcCLI(reg, wtPath, "cr", "--record", rec); code != 0 || errS != "" {
			t.Fatalf("cr --record failed: code=%d out=%q err=%q", code, out, errS)
		}

		parentDir := filepath.Dir(repo)
		snap := testutil.SnapshotDir(t, parentDir)
		for _, cmdArgs := range [][]string{
			{"next", "--yolo", "--repo", "acme/synth"},
			{"deliver", "--yolo", "--repo", "acme/synth"},
		} {
			execSpy.reset()
			client.mu.Lock()
			resBefore := client.counts["resolvePR"]
			client.mu.Unlock()
			code, out, errS = runInProcCLI(reg, wtPath, cmdArgs...)
			testutil.AssertExitErrCode(t, code, out, errS, 1, "ERR_WORKITEM_BLOCKED")
			testutil.AssertRepoUnchanged(t, parentDir, snap)
			if cntNow, _ := os.ReadFile(cntFile); len(cntNow) != 0 {
				t.Fatalf("%v must reject BEFORE running verify (got %q)", cmdArgs, string(cntNow))
			}
			client.mu.Lock()
			resDiff := client.counts["resolvePR"] - resBefore
			client.mu.Unlock()
			if resDiff != 1 {
				t.Fatalf("%v expected 1 ResolvePR call, got %d", cmdArgs, resDiff)
			}
			if execSpy.fetches != 0 || execSpy.pushes != 0 {
				t.Fatalf("%v violated zero fetch/push: fetches=%d pushes=%d", cmdArgs, execSpy.fetches, execSpy.pushes)
			}
		}

		// Paired recovery: change PR #82 body to safe "Ref #71" -> runs verify once and stops at pre_finish hook.
		client.mu.Lock()
		client.prs[0].Body = "Ref #71"
		resBefore := client.counts["resolvePR"]
		client.mu.Unlock()
		code, out, errS = runInProcCLI(reg, wtPath, "next", "--yolo", "--repo", "acme/synth")
		if code != 0 || errS != "" {
			t.Fatalf("recovery next --yolo failed: code=%d out=%q err=%q", code, out, errS)
		}
		client.mu.Lock()
		resDiff := client.counts["resolvePR"] - resBefore
		client.mu.Unlock()
		if resDiff != 1 {
			t.Fatalf("recovery next --yolo expected 1 ResolvePR call, got %d", resDiff)
		}
		if cntNow, _ := os.ReadFile(cntFile); strings.Count(string(cntNow), "x") != 1 {
			t.Fatalf("recovery next --yolo expected 1 verify run, got %q", string(cntNow))
		}
		envRec, dataRec := decodeHintEnvelope(t, out)
		if dataRec["status"] != "awaiting_agent" || envRec.DispatchHint == nil || envRec.DispatchHint.Role != "pre_finish" {
			t.Fatalf("recovery next --yolo expected awaiting_agent/pre_finish, got %s", out)
		}
		if steps := jsonStrSlice(dataRec["steps_executed"]); !slices.Equal(steps, []string{"verify"}) {
			t.Fatalf("recovery next --yolo expected steps_executed=[verify], got %v", steps)
		}
	})

	t.Run("normal_branch_auth_error_fails_fast_single_lookup", func(t *testing.T) {
		t.Parallel()
		for _, staleTarget := range []bool{false, true} {
			name := "fresh_target"
			if staleTarget {
				name = "stale_target"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				cfg := `trunk: main
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs: none
`
				origin, repo := setupHookCLIOriginRepo(t, cfg, true)
				baseClient := newInMemForgeClient(map[string]forge.WorkItem{
					"#43": {ID: "#43", Title: "[FINAL] Auth test", Kind: forge.KindPRP, State: "open", Status: forge.StatusBacklog},
				})
				authClient := &authFailPRClient{inMemForgeClient: baseClient, failAuth: true}
				execSpy := &countingExecRunner{base: forge.OSExecRunner{}}
				deps := prWatchDeps{Runner: execSpy, Git: gitprobe.ExecGitRunner{}, Clock: pr.RealClock{}, Client: authClient}
				reg := NewRegistry()
				reg.Register(newStartCommand(workItemDeps{Runner: execSpy, Git: gitprobe.ExecGitRunner{}, Client: baseClient}))
				reg.Register(Command{Name: "verify", Group: "core", Summary: "verify", Usage: "mdf verify", Run: runVerify})
				reg.Register(Command{Name: "cr", Group: "quality", Summary: "cr", Usage: "mdf cr", Run: runCR})
				reg.Register(Command{Name: "fa", Group: "quality", Summary: "fa", Usage: "mdf fa", Run: runFA})
				reg.Register(newDeliverCommand(deps))
				reg.Register(newNextCommand(deps))

				code, out, errS := runInProcCLI(reg, repo, "start", "#43", "feat/auth-single", "--partial")
				if code != 0 || errS != "" {
					t.Fatalf("start --partial failed: code=%d out=%q err=%q", code, out, errS)
				}
				_, dStart := decodeHintEnvelope(t, out)
				wtPath, _ := dStart["worktree_path"].(string)
				writeFileDel(t, wtPath, "pkg/a/a.go", "package a\nfunc F() int { return 44 }\n")
				runGitDel(t, wtPath, "add", ".")
				runGitDel(t, wtPath, "commit", "-m", "feat: auth single")
				headOID := runGitDel(t, wtPath, "rev-parse", "HEAD")
				passVerifyAndCRInProc(t, reg, wtPath)

				if staleTarget {
					other := filepath.Join(t.TempDir(), "other")
					runGitDel(t, filepath.Dir(other), "clone", "-b", "main", origin, other)
					writeFileDel(t, other, "UNRELATED.txt", "target moved\n")
					runGitDel(t, other, "add", "UNRELATED.txt")
					runGitDel(t, other, "commit", "-m", "chore: advance main")
					runGitDel(t, other, "push", "origin", "main")
				}

				parentDir := filepath.Dir(repo)
				snap := testutil.SnapshotDir(t, parentDir)
				authClient.calls = 0
				execSpy.reset()
				cmdArgs := []string{"deliver", "--yolo", "--repo", "acme/synth"}
				if staleTarget {
					cmdArgs = []string{"next", "--repo", "acme/synth"}
				}
				code, out, errS = runInProcCLI(reg, wtPath, cmdArgs...)
				testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrForgeAuth)
				testutil.AssertRepoUnchanged(t, parentDir, snap)
				if authClient.calls != 1 {
					t.Fatalf("expected exactly 1 ResolvePR call on auth failure (before fresh fetch), got %d", authClient.calls)
				}
				if execSpy.fetches != 0 || execSpy.pushes != 0 {
					t.Fatalf("auth failure path violated zero fetch/push: fetches=%d pushes=%d", execSpy.fetches, execSpy.pushes)
				}

				// Recovery once auth succeeds with safe Ref PR -> reaches hook cleanly.
				baseClient.prs = append(baseClient.prs, forge.PullRequest{
					Number: 43, State: "open", BaseRef: "main", HeadRef: "feat/auth-single", HeadSHA: headOID,
					Title: "feat: auth", Body: "Ref #43", SameRepo: true,
				})
				authClient.failAuth = false
				authClient.calls = 0
				code, out, errS = runInProcCLI(reg, wtPath, cmdArgs...)
				if code != 0 || errS != "" {
					t.Fatalf("recovery %v failed: code=%d out=%q err=%q", cmdArgs, code, out, errS)
				}
				envRec, dataRec := decodeHintEnvelope(t, out)
				if dataRec["status"] != "awaiting_agent" || envRec.DispatchHint == nil || envRec.DispatchHint.Role != "pre_finish" {
					t.Fatalf("recovery expected awaiting_agent/pre_finish, got %s", out)
				}
				wantCalls := 1
				if staleTarget {
					wantCalls = 2 // initial ResolvePR + fresh landing ResolvePR after tracking ref update
				}
				if authClient.calls != wantCalls {
					t.Fatalf("recovery expected %d ResolvePR call(s), got %d", wantCalls, authClient.calls)
				}
			})
		}
	})

	t.Run("unpublished_release_required_tests_unmet_zero_pr_lookup", func(t *testing.T) {
		t.Parallel()
		passFile := filepath.Join(t.TempDir(), "pass")
		cfg := `trunk: main
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "go test -count=1 ./pkg/a"
    docs: none
`
		_, repo := setupHookCLIOriginRepo(t, cfg, true)
		client := newInMemForgeClient(map[string]forge.WorkItem{
			"#9": {ID: "#9", Title: "[Bug] Skip test", Kind: forge.KindBug, State: "open", Status: forge.StatusBacklog},
		})
		execSpy := &countingExecRunner{base: forge.OSExecRunner{}}
		deps := prWatchDeps{Runner: execSpy, Git: gitprobe.ExecGitRunner{}, Clock: pr.RealClock{}, Client: client}
		reg := NewRegistry()
		reg.Register(Command{Name: "verify", Group: "core", Summary: "verify", Usage: "mdf verify", Run: runVerify})
		reg.Register(Command{Name: "cr", Group: "quality", Summary: "cr", Usage: "mdf cr", Run: runCR})
		reg.Register(Command{Name: "fa", Group: "quality", Summary: "fa", Usage: "mdf fa", Run: runFA})
		reg.Register(newNextCommand(deps))

		runGitDel(t, repo, "checkout", "-b", "release/v1.2.0")
		writeFileDel(t, repo, "CHANGELOG.md", "# Changelog\n\n## [1.2.0] - 2026-12-30\n\n### Added\n- R\n")
		writeFileDel(t, repo, "go.mod", "module example.org/fixture\n\ngo 1.23\n")
		writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 12 }\n")
		writeFileDel(t, repo, "pkg/a/a_test.go", fmt.Sprintf("package a\nimport (\n\t\"os\"\n\t\"testing\"\n)\nfunc TestSkip(t *testing.T){if _,err:=os.Stat(%q);err!=nil{t.Skip()}}\n", passFile))
		runGitDel(t, repo, "add", ".")
		runGitDel(t, repo, "commit", "-m", "feat: release")
		headOID := runGitDel(t, repo, "rev-parse", "HEAD")

		if err := workitem.WriteDeliveryBinding(filepath.Join(repo, ".git"), deriveDeliverySlug("release/v1.2.0"), workitem.DeliveryBinding{
			ItemID:          "#9",
			Kind:            forge.KindBug,
			Partial:         true,
			RegressionSpecs: []workitem.RegressionSpec{{Module: "a", Test: "TestSkip"}},
		}); err != nil {
			t.Fatal(err)
		}

		// Record required_tests_unmet via verify --release --no-cache.
		rc, out, e := runInProcCLI(reg, repo, "verify", "--release", "--no-cache")
		assertVerifyFailJSON(t, rc, out, e, "required_tests_unmet")

		// Record CR without running verify again.
		rc, out, e = runInProcCLI(reg, repo, "cr")
		if rc != 0 || e != "" {
			t.Fatalf("cr failed: %d %s %s", rc, out, e)
		}
		_, dCR := decodeHintEnvelope(t, out)
		rec := filepath.Join(t.TempDir(), "cr.json")
		if err := os.WriteFile(rec, []byte(fmt.Sprintf(`{"code_digest":%q,"findings":[]}`, dCR["code_digest"])), 0o644); err != nil {
			t.Fatal(err)
		}
		if rc, out, e = runInProcCLI(reg, repo, "cr", "--record", rec); rc != 0 || e != "" {
			t.Fatalf("cr --record failed: %d %s %s", rc, out, e)
		}

		client.prs = []forge.PullRequest{{
			Number: 82, State: "open", SameRepo: true, HeadRef: "release/v1.2.0", HeadSHA: headOID,
			BaseRef: "main", Title: "draft", Body: "Closes #71",
		}}
		parentDir := filepath.Dir(repo)
		snap := testutil.SnapshotDir(t, parentDir)
		for _, body := range []string{"Closes #71", "Ref #71"} {
			client.mu.Lock()
			client.prs[0].Body = body
			resBefore := client.counts["resolvePR"]
			client.mu.Unlock()
			rc, out, e = runInProcCLI(reg, repo, "next", "--repo", "acme/synth")
			testutil.AssertExitErrCode(t, rc, out, e, 1, workitem.ErrWorkItemBlocked)
			testutil.AssertRepoUnchanged(t, parentDir, snap)
			client.mu.Lock()
			resDiff := client.counts["resolvePR"] - resBefore
			client.mu.Unlock()
			if resDiff != 0 {
				t.Fatalf("body=%s expected 0 ResolvePR calls while required_tests_unmet blocks StageVerify, got %d", body, resDiff)
			}
			if !strings.Contains(e, "a:TestSkip (skipped)") || !strings.Contains(e, "--require-test a:TestSkip") {
				t.Fatalf("body=%s lost required-test recovery message: %q", body, e)
			}
		}

		// Paired recovery: make TestSkip actually pass in full suite -> now next queries PR once and hits hook.
		if err := os.WriteFile(passFile, []byte("ready\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if rc, out, e = runInProcCLI(reg, repo, "verify", "--release", "--no-cache"); rc != 0 || e != "" {
			t.Fatalf("recovery verify --release failed: %d %s %s", rc, out, e)
		}
		client.mu.Lock()
		resBefore := client.counts["resolvePR"]
		client.mu.Unlock()
		rc, out, e = runInProcCLI(reg, repo, "next", "--repo", "acme/synth")
		if rc != 0 || e != "" {
			t.Fatalf("recovery next failed: %d %s %s", rc, out, e)
		}
		client.mu.Lock()
		resDiff := client.counts["resolvePR"] - resBefore
		client.mu.Unlock()
		if resDiff != 1 {
			t.Fatalf("recovery next expected 1 ResolvePR call, got %d", resDiff)
		}
		envRec, dataRec := decodeHintEnvelope(t, out)
		if dataRec["status"] != "awaiting_agent" || envRec.DispatchHint == nil || envRec.DispatchHint.Role != "pre_finish" {
			t.Fatalf("recovery next expected awaiting_agent/pre_finish, got %s", out)
		}
	})
}

func TestHooksCLI_DirectDryRunAuthError_R2(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		branch    string
		isRelease bool
	}{
		{name: "normal_branch", branch: "feat/one", isRelease: false},
		{name: "unpublished_release", branch: "release/v1.2.0", isRelease: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := `trunk: main
merge_mode: pr
source_roots:
  - pkg
fact_roots:
  - docs/system
hooks:
  pre_finish: .mdf/hooks/pre-finish.md
modules:
  a:
    path: pkg/a
    test_cmd: "true"
    docs: none
`
			_, repo := setupHookCLIOriginRepo(t, cfg, true)
			baseClient := newInMemForgeClient(nil)
			authClient := &authFailPRClient{inMemForgeClient: baseClient, failAuth: true}
			execSpy := &countingExecRunner{base: forge.OSExecRunner{}}
			deps := prWatchDeps{Runner: execSpy, Git: gitprobe.ExecGitRunner{}, Clock: pr.RealClock{}, Client: authClient}
			reg := NewRegistry()
			reg.Register(Command{Name: "verify", Group: "core", Summary: "verify", Usage: "mdf verify", Run: runVerify})
			reg.Register(Command{Name: "cr", Group: "quality", Summary: "cr", Usage: "mdf cr", Run: runCR})
			reg.Register(Command{Name: "fa", Group: "quality", Summary: "fa", Usage: "mdf fa", Run: runFA})
			reg.Register(newPRCommand(deps))
			reg.Register(newMergeCommand(deps))

			runGitDel(t, repo, "checkout", "-b", tc.branch)
			if tc.isRelease {
				writeFileDel(t, repo, "CHANGELOG.md", "# Changelog\n\n## [1.2.0] - 2026-12-30\n\n### Added\n- R\n")
			}
			writeFileDel(t, repo, "pkg/a/a.go", "package a\nfunc F() int { return 82 }\n")
			runGitDel(t, repo, "add", ".")
			runGitDel(t, repo, "commit", "-m", "feat: auth dry-run")
			headOID := runGitDel(t, repo, "rev-parse", "HEAD")

			if tc.isRelease {
				if c, o, e := runInProcCLI(reg, repo, "verify", "--release"); c != 0 || e != "" {
					t.Fatalf("verify --release failed: code=%d out=%q err=%q", c, o, e)
				}
			}
			passVerifyAndCRInProc(t, reg, repo)

			cases := [][]string{
				{"pr", "--draft", "--no-watch", "--partial", "--dry-run", "--repo", "acme/synth"},
				{"merge", "--pr", "82", "--partial", "--dry-run", "--repo", "acme/synth"},
			}
			parentDir := filepath.Dir(repo)
			snap := testutil.SnapshotDir(t, parentDir)
			for _, cmdArgs := range cases {
				authClient.calls = 0
				execSpy.reset()
				code, out, errS := runInProcCLI(reg, repo, cmdArgs...)
				testutil.AssertExitErrCode(t, code, out, errS, 1, errcode.ErrForgeAuth)
				testutil.AssertRepoUnchanged(t, parentDir, snap)
				if authClient.calls != 1 {
					t.Fatalf("%v expected 1 ResolvePR call on auth failure, got %d", cmdArgs, authClient.calls)
				}
				if execSpy.fetches != 0 || execSpy.pushes != 0 {
					t.Fatalf("%v violated zero fetch/push: fetches=%d pushes=%d", cmdArgs, execSpy.fetches, execSpy.pushes)
				}
			}

			// Paired recovery: restore auth with safe Ref PR -> both dry-run calls reach pre_finish hook (1 call each).
			baseClient.prs = []forge.PullRequest{{
				Number: 82, State: "open", Draft: true, BaseRef: "main", HeadRef: tc.branch, HeadSHA: headOID,
				Title: "Ref #71", Body: "draft", SameRepo: true,
			}}
			authClient.failAuth = false
			for _, cmdArgs := range cases {
				authClient.calls = 0
				execSpy.reset()
				code, out, errS := runInProcCLI(reg, repo, cmdArgs...)
				if code != 0 || errS != "" {
					t.Fatalf("recovery %v failed: code=%d out=%q err=%q", cmdArgs, code, out, errS)
				}
				if authClient.calls != 1 {
					t.Fatalf("recovery %v expected 1 ResolvePR call, got %d", cmdArgs, authClient.calls)
				}
				envRec, dataRec := decodeHintEnvelope(t, out)
				if dataRec["status"] != "awaiting_agent" || envRec.DispatchHint == nil || envRec.DispatchHint.Role != "pre_finish" {
					t.Fatalf("recovery %v expected awaiting_agent/pre_finish, got %s", cmdArgs, out)
				}
				if execSpy.fetches != 0 || execSpy.pushes != 0 {
					t.Fatalf("recovery %v violated zero fetch/push: fetches=%d pushes=%d", cmdArgs, execSpy.fetches, execSpy.pushes)
				}
			}
		})
	}
}
