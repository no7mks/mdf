package forge_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestValidateRepoSlug(t *testing.T) {
	valid := []struct {
		in    string
		owner string
		name  string
	}{
		{"no7mks/mdf", "no7mks", "mdf"},
		{"Org_1/repo.go-v4", "Org_1", "repo.go-v4"},
		{"a/b", "a", "b"},
	}
	for _, tc := range valid {
		got, err := forge.ValidateRepoSlug(tc.in)
		if err != nil {
			t.Errorf("ValidateRepoSlug(%q) unexpected err: %v", tc.in, err)
			continue
		}
		if got.Host != "github.com" || got.Owner != tc.owner || got.Name != tc.name || got.Slug() != tc.in {
			t.Errorf("ValidateRepoSlug(%q) = %+v", tc.in, got)
		}
	}

	invalid := []string{
		"",
		"no7mks",
		"a/b/c",
		"/repo",
		"owner/",
		"../bad",
		"owner/..",
		"./repo",
		"owner/.",
		"-owner/repo",
		"owner/-repo",
		"owner/repo name",
		"owner/repo?x=1",
		"owner/repo#frag",
		" owner/repo",
	}
	for _, bad := range invalid {
		_, err := forge.ValidateRepoSlug(bad)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}
}

func TestParseGitHubRemote(t *testing.T) {
	valid := []struct {
		raw  string
		slug string
	}{
		{"https://github.com/no7mks/mdf.git", "no7mks/mdf"},
		{"https://github.com/no7mks/mdf", "no7mks/mdf"},
		{"https://github.com/no7mks/mdf/", "no7mks/mdf"},
		{"https://x-access-token:tok@github.com/no7mks/mdf.git", "no7mks/mdf"},
		{"HTTP://GitHub.COM/Org_1/Repo.Name.git\n", "Org_1/Repo.Name"},
		{"git@github.com:no7mks/mdf.git", "no7mks/mdf"},
		{"git@github.com:no7mks/mdf", "no7mks/mdf"},
		{"ssh://git@github.com/no7mks/mdf.git", "no7mks/mdf"},
		{"ssh://git@github.com:22/no7mks/mdf", "no7mks/mdf"},
	}
	for _, tc := range valid {
		got, ok := forge.ParseGitHubRemote(tc.raw)
		if !ok || got.Slug() != tc.slug || got.Host != "github.com" {
			t.Errorf("ParseGitHubRemote(%q) = (%+v, %v), want slug %q", tc.raw, got, ok, tc.slug)
		}
	}

	invalid := []string{
		"",
		"   ",
		"https://gitlab.com/no7mks/mdf.git",
		"git@gitlab.com:no7mks/mdf.git",
		"ssh://git@example.com/no7mks/mdf.git",
		"file:///tmp/no7mks/mdf.git",
		"https://github.com/only-owner",
		"https://github.com/a/b/c",
		"https://github.com/-bad/repo.git",
		"git@github.com:../escape.git",
		"not a url",
		"://bad-url",
	}
	for _, raw := range invalid {
		if got, ok := forge.ParseGitHubRemote(raw); ok {
			t.Errorf("ParseGitHubRemote(%q) = (%+v, true), want false", raw, got)
		}
	}
}

func TestIsValidSHA40(t *testing.T) {
	good := strings.Repeat("a1b2c3d4e5", 4)
	if !forge.IsValidSHA40(good) {
		t.Fatalf("IsValidSHA40(%q) = false, want true", good)
	}
	for _, bad := range []string{
		"",
		"deadbeef",
		strings.ToUpper(good),
		good + "0",
		good[:39] + "g",
	} {
		if forge.IsValidSHA40(bad) {
			t.Errorf("IsValidSHA40(%q) = true, want false", bad)
		}
	}
}

func TestTransientErrorMarker(t *testing.T) {
	if forge.MarkTransient(nil) != nil {
		t.Fatal("MarkTransient(nil) != nil")
	}
	base := errcode.New(errcode.ErrForgeUnavailable, "503 service unavailable")
	if forge.IsTransient(base) {
		t.Fatal("plain error reported as transient")
	}
	wrapped := forge.MarkTransient(base)
	if !forge.IsTransient(wrapped) {
		t.Fatal("marked error not detected as transient")
	}
	testutil.AssertErrCode(t, wrapped, errcode.ErrForgeUnavailable)
	if !errors.Is(wrapped, base) {
		t.Fatal("wrapped transient error does not unwrap to base")
	}
	if wrapped.Error() != base.Error() {
		t.Errorf("Error() = %q, want %q", wrapped.Error(), base.Error())
	}
}

func TestOSExecRunner(t *testing.T) {
	runner := forge.OSExecRunner{}

	t.Run("missing executable returns non-transient ERR_FORGE_UNAVAILABLE", func(t *testing.T) {
		_, err := runner.Run(context.Background(), "", nil, nil, "mdf-nonexistent-binary-2d-test")
		testutil.AssertErrCode(t, err, errcode.ErrForgeUnavailable)
		if forge.IsTransient(err) {
			t.Fatalf("missing binary error should not be transient: %v", err)
		}
	})

	t.Run("injects deterministic env and captures stdin/stdout/stderr", func(t *testing.T) {
		res, err := runner.Run(
			context.Background(),
			t.TempDir(),
			[]string{"EXTRA_TEST_VAR=ok", "LC_ALL=override-ignored"},
			[]byte("hello-stdin"),
			"sh", "-c",
			`printf '%s|%s|%s|%s|%s' "$GH_PROMPT_DISABLED" "$NO_COLOR" "$LC_ALL" "$EXTRA_TEST_VAR" "$(cat)"; printf 'err-msg' >&2`,
		)
		if err != nil {
			t.Fatalf("Run unexpected err: %v", err)
		}
		if res.ExitCode != 0 {
			t.Fatalf("ExitCode = %d, want 0", res.ExitCode)
		}
		wantOut := "1|1|C|ok|hello-stdin"
		if string(res.Stdout) != wantOut {
			t.Errorf("Stdout = %q, want %q", string(res.Stdout), wantOut)
		}
		if string(res.Stderr) != "err-msg" {
			t.Errorf("Stderr = %q, want %q", string(res.Stderr), "err-msg")
		}
	})

	t.Run("non-zero exit returns ExitCode without Go error", func(t *testing.T) {
		res, err := runner.Run(context.Background(), "", nil, nil, "sh", "-c", `printf 'out'; printf 'boom' >&2; exit 4`)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if res.ExitCode != 4 || string(res.Stdout) != "out" || string(res.Stderr) != "boom" {
			t.Errorf("unexpected res: %+v", res)
		}
	})

	t.Run("canceled context returns ERR_FORGE_UNAVAILABLE", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := runner.Run(ctx, "", nil, nil, "sh", "-c", "true")
		testutil.AssertErrCode(t, err, errcode.ErrForgeUnavailable)
		if forge.IsTransient(err) {
			t.Fatalf("canceled context should not be transient")
		}
	})
}

func TestParseGitLabRemoteAndHosts(t *testing.T) {
	t.Parallel()
	valid := []struct {
		raw       string
		extraHost string
		host      string
		owner     string
		name      string
	}{
		{"https://gitlab.com/acme/app.git", "", "gitlab.com", "acme", "app"},
		{"https://gitlab.com/org/sub/team/repo.git", "", "gitlab.com", "org/sub/team", "repo"},
		{"git@gitlab.com:org/sub/repo.git", "", "gitlab.com", "org/sub", "repo"},
		{"ssh://git@gitlab.example.com:2222/g/s/r/", "", "gitlab.example.com", "g/s", "r"},
		{"https://code.gitlab.corp.internal/a/b/c", "", "code.gitlab.corp.internal", "a/b", "c"},
		{"https://git.corp.internal/org/sub/repo.git", "git.corp.internal", "git.corp.internal", "org/sub", "repo"},
		{"git@git.corp.internal:org/repo.git", "GIT.CORP.INTERNAL.", "git.corp.internal", "org", "repo"},
	}
	for _, tc := range valid {
		got, ok := forge.ParseGitLabRemote(tc.raw, tc.extraHost)
		if !ok || got.Host != tc.host || got.Owner != tc.owner || got.Name != tc.name {
			t.Errorf("ParseGitLabRemote(%q, %q) = (%+v, %v), want host=%q owner=%q name=%q", tc.raw, tc.extraHost, got, ok, tc.host, tc.owner, tc.name)
		}
	}

	invalid := []struct {
		raw       string
		extraHost string
	}{
		{"", ""},
		{"https://github.com/acme/app.git", "github.com"},
		{"https://evil-gitlab.com/acme/app.git", ""},
		{"https://git.corp.internal/org/repo.git", ""},
		{"git@unknown.example.com:org/repo.git", ""},
		{"/tmp/local/bare/repo.git", ""},
		{"file:///tmp/gitlab.com/a/b.git", ""},
		{"https://gitlab.com/onlyone.git", ""},
		{"https://gitlab.com/org/../evil.git", ""},
		{"https://gitlab.com/-bad/repo.git", ""},
		{"https://gitlab.com/org/repo?x=1", ""},
		{"https://gitlab.com/org/repo#frag", ""},
		{"local/path@gitlab.com:a/b.git", ""},
	}
	for _, tc := range invalid {
		if got, ok := forge.ParseGitLabRemote(tc.raw, tc.extraHost); ok {
			t.Errorf("ParseGitLabRemote(%q, %q) = (%+v, true), want false", tc.raw, tc.extraHost, got)
		}
	}

	if _, ok := forge.NormalizeGitLabHost("github.com"); ok {
		t.Error("NormalizeGitLabHost(github.com) = true, want false")
	}
	if _, ok := forge.NormalizeGitLabHost("bad/host"); ok {
		t.Error("NormalizeGitLabHost(bad/host) = true, want false")
	}
	if _, ok := forge.NormalizeGitLabHost("-bad.host"); ok {
		t.Error("NormalizeGitLabHost(-bad.host) = true, want false")
	}
	if h, ok := forge.NormalizeGitLabHost("Git.Corp.Internal."); !ok || h != "git.corp.internal" {
		t.Errorf("NormalizeGitLabHost = (%q, %v)", h, ok)
	}
}

func TestParseRepoArg(t *testing.T) {
	t.Parallel()
	valid := []struct {
		in    string
		host  string
		owner string
		name  string
	}{
		{"acme/app", "", "acme", "app"},
		{"org/sub/repo", "", "org/sub", "repo"},
		{"github.com/acme/app", "github.com", "acme", "app"},
		{"gitlab.com/org/sub/repo", "gitlab.com", "org/sub", "repo"},
		{"gitlab.example.com/g/r", "gitlab.example.com", "g", "r"},
		{"git.corp.internal/a/b/c", "git.corp.internal", "a/b", "c"},
	}
	for _, tc := range valid {
		got, err := forge.ParseRepoArg(tc.in)
		if err != nil {
			t.Errorf("ParseRepoArg(%q) unexpected err: %v", tc.in, err)
			continue
		}
		if got.Host != tc.host || got.Owner != tc.owner || got.Name != tc.name {
			t.Errorf("ParseRepoArg(%q) = %+v, want host=%q owner=%q name=%q", tc.in, got, tc.host, tc.owner, tc.name)
		}
	}

	invalid := []string{
		"",
		" acme/app",
		"onlyone",
		"github.com/a/b/c",
		"gitlab.com/org/../evil",
		"-bad/repo",
		"org/-repo",
		"org/repo?x=1",
		"org/repo#frag",
		"org//repo",
	}
	for _, bad := range invalid {
		_, err := forge.ParseRepoArg(bad)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}
}

func TestVerifyWorkItemReadback(t *testing.T) {
	t.Parallel()
	wantTitle := "[Jot] test"
	okItem := forge.VerifyWorkItemReadback(
		forge.WorkItem{ID: "#1", Title: wantTitle, Status: forge.StatusDraft, IssueType: "Feature"},
		&wantTitle, forge.StatusDraft, "Feature", false, nil,
	)
	if okItem.Degraded || len(okItem.Warnings) != 0 {
		t.Fatalf("expected clean readback, got %+v", okItem)
	}

	deg := forge.VerifyWorkItemReadback(
		forge.WorkItem{ID: "#1", Title: "other", Status: "", IssueType: ""},
		&wantTitle, forge.StatusBacklog, "Bug", true, []string{"w1", "w1", " "},
	)
	if !deg.Degraded || len(deg.Warnings) != 4 {
		t.Fatalf("expected degraded with 4 unique warnings, got %+v", deg)
	}
}

func TestVerifyBlockersReadback(t *testing.T) {
	t.Parallel()
	base := forge.WorkItem{
		ID:        "#2",
		BlockedBy: []forge.BlockerRef{{ID: "#1", State: "open"}},
	}
	okItem, missing := forge.VerifyBlockersReadback(base, []string{"#1", " #1 ", ""})
	if okItem.Degraded || len(missing) != 0 || len(okItem.Warnings) != 0 {
		t.Fatalf("expected clean blocker readback, got item=%+v missing=%v", okItem, missing)
	}
	degItem, missing := forge.VerifyBlockersReadback(base, []string{"#1", "#3", "#3", "#4"})
	if !degItem.Degraded || strings.Join(missing, ",") != "#3,#4" || len(degItem.Warnings) != 1 {
		t.Fatalf("expected degraded missing=#3,#4, got item=%+v missing=%v", degItem, missing)
	}
	emptyItem, missing := forge.VerifyBlockersReadback(base, nil)
	if emptyItem.Degraded || len(missing) != 0 {
		t.Fatalf("empty wantBlockers must be noop, got item=%+v missing=%v", emptyItem, missing)
	}
}
