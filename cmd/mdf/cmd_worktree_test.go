package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestParseWorktreeCommandArgsUnit(t *testing.T) {
	// start
	if got, err := parseStartArgs([]string{"feat/a", "--from", "v4", "--issue", "#115"}); err != nil || got.Branch != "feat/a" || got.FromRef != "v4" || got.IssueRef != "#115" {
		t.Fatalf("parseStartArgs valid failed: %+v err=%v", got, err)
	}
	if got, err := parseStartArgs([]string{"--from=v4", "--issue=#115", "feat/b"}); err != nil || got.Branch != "feat/b" || got.FromRef != "v4" || got.IssueRef != "#115" {
		t.Fatalf("parseStartArgs = syntax failed: %+v err=%v", got, err)
	}
	for _, bad := range [][]string{
		nil,
		{"feat/a", "extra"},
		{"--from"},
		{"--from="},
		{"--from", "-inject", "feat/a"},
		{"--from", "v4", "--from", "v4", "feat/a"},
		{"--from=v4", "--from=v4", "feat/a"},
		{"--issue"},
		{"--issue="},
		{"--issue", "   ", "feat/a"},
		{"--issue", "#1", "--issue", "#2", "feat/a"},
		{"--issue=#1", "--issue=#2", "feat/a"},
		{"--bogus", "feat/a"},
	} {
		_, err := parseStartArgs(bad)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}

	// to
	if got, err := parseToArgs([]string{"deploy"}); err != nil || got.Target != "deploy" || got.TargetRef != "" {
		t.Fatalf("parseToArgs(deploy) = (%+v, %v)", got, err)
	}
	if got, err := parseToArgs([]string{"--target", "support/1.0"}); err != nil || got.Target != "" || got.TargetRef != "support/1.0" {
		t.Fatalf("parseToArgs(--target support/1.0) = (%+v, %v)", got, err)
	}
	if got, err := parseToArgs([]string{"feat/a", "--target=support/1.0"}); err != nil || got.Target != "feat/a" || got.TargetRef != "support/1.0" {
		t.Fatalf("parseToArgs(feat/a --target=support/1.0) = (%+v, %v)", got, err)
	}
	for _, bad := range [][]string{nil, {"a", "b"}, {"--bogus"}, {"-bad"}, {"--target"}, {"--target="}, {"--target", "refs/heads/v4"}, {"--target", "v4", "--target", "v4"}, {"a", "b", "--target", "v4"}} {
		_, err := parseToArgs(bad)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}

	// squash
	if got, err := parseSquashArgs([]string{"--dry-run", "--against", "v4", "--base=HEAD~2", "-m", "feat: combine"}); err != nil || !got.DryRun || got.AgainstRef != "v4" || got.BaseRef != "HEAD~2" || got.Message != "feat: combine" {
		t.Fatalf("parseSquashArgs valid failed: %+v err=%v", got, err)
	}
	if got, err := parseSquashArgs([]string{"--message=hello", "--against=v4", "--base", "v4"}); err != nil || got.Message != "hello" {
		t.Fatalf("parseSquashArgs = syntax failed: %+v err=%v", got, err)
	}
	if got, err := parseSquashArgs([]string{"-m=short"}); err != nil || got.Message != "short" {
		t.Fatalf("parseSquashArgs -m= failed: %+v err=%v", got, err)
	}
	for _, bad := range [][]string{
		{"pos"},
		{"--dry-run", "--dry-run"},
		{"--against"},
		{"--against="},
		{"--against", "-bad"},
		{"--against", "v4", "--against=v4"},
		{"--against=v4", "--against", "v4"},
		{"--base"},
		{"--base="},
		{"--base", "-bad"},
		{"--base", "v4", "--base=v4"},
		{"--base=v4", "--base", "v4"},
		{"-m"},
		{"-m="},
		{"-m", "   "},
		{"--message"},
		{"--message="},
		{"-m", "a", "--message", "b"},
		{"-m=a", "-m=b"},
		{"--message=a", "--message=b"},
		{"--bogus"},
	} {
		_, err := parseSquashArgs(bad)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}

	// design
	if got, err := parseDesignArgs([]string{"--review", "--final", "#115", "--against=v4", "--model", "neon", "pkg/core"}); err != nil || !got.Review || !got.FinalSet || got.FinalRef != "#115" || got.AgainstRef != "v4" || !got.ModelSet || got.ModelHint != "neon" || len(got.Paths) != 1 {
		t.Fatalf("parseDesignArgs valid failed: %+v err=%v", got, err)
	}
	if got, err := parseDesignArgs([]string{"--final=#115", "--model=neon", "--against", "v4"}); err != nil || got.FinalRef != "#115" || got.ModelHint != "neon" || got.AgainstRef != "v4" {
		t.Fatalf("parseDesignArgs = syntax failed: %+v err=%v", got, err)
	}
	for _, bad := range [][]string{
		{"--review", "--review"},
		{"--final"},
		{"--final="},
		{"--final", "  "},
		{"--final", "#1", "--final", "#2"},
		{"--final=#1", "--final=#2"},
		{"--against"},
		{"--against", "-bad"},
		{"--against", "v4", "--against=v4"},
		{"--against=v4", "--against", "v4"},
		{"--model"},
		{"--model="},
		{"--model", "   "},
		{"--model", "a", "--model=b"},
		{"--model=a", "--model", "b"},
		{"--bogus"},
	} {
		_, err := parseDesignArgs(bad)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}

	// implement
	if got, err := parseImplementArgs([]string{"--against", "v4", "--model=neon", "pkg/core"}); err != nil || got.AgainstRef != "v4" || got.ModelHint != "neon" || len(got.Paths) != 1 {
		t.Fatalf("parseImplementArgs valid failed: %+v err=%v", got, err)
	}
	if got, err := parseImplementArgs([]string{"--against=v4", "--model", "neon"}); err != nil || got.AgainstRef != "v4" || got.ModelHint != "neon" {
		t.Fatalf("parseImplementArgs = syntax failed: %+v err=%v", got, err)
	}
	for _, bad := range [][]string{
		{"--against"},
		{"--against", "-bad"},
		{"--against", "v4", "--against=v4"},
		{"--against=v4", "--against", "v4"},
		{"--model"},
		{"--model="},
		{"--model", "  "},
		{"--model", "a", "--model", "b"},
		{"--model=a", "--model=b"},
		{"--bogus"},
	} {
		_, err := parseImplementArgs(bad)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}

	// clarify
	if got, err := parseClarifyArgs([]string{"--against=v4", "--model", "neon", "clarify", "scope"}); err != nil || got.AgainstRef != "v4" || got.ModelHint != "neon" || got.Topic != "clarify scope" {
		t.Fatalf("parseClarifyArgs valid failed: %+v err=%v", got, err)
	}
	if got, err := parseClarifyArgs([]string{"--against", "v4", "--model=neon", "scope"}); err != nil || got.AgainstRef != "v4" || got.ModelHint != "neon" {
		t.Fatalf("parseClarifyArgs = syntax failed: %+v err=%v", got, err)
	}
	for _, bad := range [][]string{
		nil,
		{"   "},
		{"--against"},
		{"--against", "-bad"},
		{"--against", "v4", "--against=v4"},
		{"--against=v4", "--against", "v4"},
		{"--model"},
		{"--model="},
		{"--model", "   ", "topic"},
		{"--model", "a", "--model=b", "topic"},
		{"--model=a", "--model", "b", "topic"},
		{"--bogus", "topic"},
	} {
		_, err := parseClarifyArgs(bad)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}
}

func TestWorktreeCommandsRegisteredAndInProcessPaths(t *testing.T) {
	isolateUserConfig(t)

	for _, name := range []string{"start", "to", "squash", "design", "implement", "clarify"} {
		cmd, ok := defaultRegistry.Lookup(name)
		if !ok || cmd.Group != "dev" {
			t.Fatalf("command %q not registered in group dev: ok=%v cmd=%+v", name, ok, cmd)
		}
	}

	wsRoot := t.TempDir()
	repo := filepath.Join(wsRoot, "demo")
	if err := os.MkdirAll(filepath.Join(repo, ".mdf"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGitStatusTest(t, repo, "init", "-b", "v4")
	runGitStatusTest(t, repo, "config", "user.name", "MDF Test")
	runGitStatusTest(t, repo, "config", "user.email", "mdf-test@example.invalid")
	runGitStatusTest(t, repo, "config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(repo, ".mdf", "config.yaml"), []byte("trunk: v4\nmerge_mode: pr\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitStatusTest(t, repo, "add", ".")
	runGitStatusTest(t, repo, "commit", "-m", "init")

	// start -> to -> design/implement/clarify -> squash (noop) + broken stdout ERR_INTERNAL checks.
	var out bytes.Buffer
	ctx := &Context{Stdout: &out, Stderr: &bytes.Buffer{}, WorkDir: repo, Registry: defaultRegistry}
	if err := runStart(ctx, []string{"feat/inproc"}); err != nil {
		t.Fatalf("runStart failed: %v", err)
	}
	var startEnv struct {
		OK   bool `json:"ok"`
		Data struct {
			WorktreePath string `json:"worktree_path"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &startEnv); err != nil || !startEnv.OK || startEnv.Data.WorktreePath == "" {
		t.Fatalf("unexpected start output: %s err=%v", out.String(), err)
	}

	wtCtx := &Context{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, WorkDir: startEnv.Data.WorktreePath, Registry: defaultRegistry}
	if err := runTo(wtCtx, []string{"deploy"}); err != nil {
		t.Fatalf("runTo(deploy) failed: %v", err)
	}
	if err := runDesign(wtCtx, []string{"--review", "--final", "#115"}); err != nil {
		t.Fatalf("runDesign failed: %v", err)
	}
	if err := runImplement(wtCtx, []string{"--model", "neon"}); err != nil {
		t.Fatalf("runImplement failed: %v", err)
	}
	if err := runClarify(wtCtx, []string{"check", "boundary"}); err != nil {
		t.Fatalf("runClarify failed: %v", err)
	}
	if err := runSquash(wtCtx, []string{"--dry-run"}); err != nil {
		t.Fatalf("runSquash failed: %v", err)
	}

	// Broken stdout returns ERR_INTERNAL.
	bw := brokenWriter{err: errors.New("pipe closed")}
	brokenCtx := &Context{Stdout: bw, Stderr: &bytes.Buffer{}, WorkDir: startEnv.Data.WorktreePath, Registry: defaultRegistry}
	testutil.AssertErrCode(t, runStart(&Context{Stdout: bw, Stderr: &bytes.Buffer{}, WorkDir: repo, Registry: defaultRegistry}, []string{"feat/broken-stdout"}), errcode.ErrInternal)
	testutil.AssertErrCode(t, runTo(brokenCtx, []string{"deploy"}), errcode.ErrInternal)
	testutil.AssertErrCode(t, runDesign(brokenCtx, nil), errcode.ErrInternal)
	testutil.AssertErrCode(t, runImplement(brokenCtx, nil), errcode.ErrInternal)
	testutil.AssertErrCode(t, runClarify(brokenCtx, []string{"topic"}), errcode.ErrInternal)
	testutil.AssertErrCode(t, runSquash(brokenCtx, nil), errcode.ErrInternal)

	// Parse error & domain error return paths in-process.
	nonGitCtx := &Context{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, WorkDir: t.TempDir(), Registry: defaultRegistry}
	testutil.AssertErrCode(t, runStart(nonGitCtx, nil), errcode.ErrInvalidUsage)
	testutil.AssertErrCode(t, runStart(nonGitCtx, []string{"feat/x"}), errcode.ErrNotGitRepo)
	testutil.AssertErrCode(t, runTo(nonGitCtx, nil), errcode.ErrInvalidUsage)
	testutil.AssertErrCode(t, runTo(nonGitCtx, []string{"deploy"}), errcode.ErrNotGitRepo)
	testutil.AssertErrCode(t, runSquash(nonGitCtx, []string{"--bogus"}), errcode.ErrInvalidUsage)
	testutil.AssertErrCode(t, runSquash(nonGitCtx, nil), errcode.ErrNotGitRepo)
	testutil.AssertErrCode(t, runDesign(nonGitCtx, []string{"--bogus"}), errcode.ErrInvalidUsage)
	testutil.AssertErrCode(t, runDesign(nonGitCtx, nil), errcode.ErrNotGitRepo)
	testutil.AssertErrCode(t, runImplement(nonGitCtx, []string{"--bogus"}), errcode.ErrInvalidUsage)
	testutil.AssertErrCode(t, runImplement(nonGitCtx, nil), errcode.ErrNotGitRepo)
	testutil.AssertErrCode(t, runClarify(nonGitCtx, nil), errcode.ErrInvalidUsage)
	testutil.AssertErrCode(t, runClarify(nonGitCtx, []string{"topic"}), errcode.ErrNotGitRepo)
}
