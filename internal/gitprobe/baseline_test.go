package gitprobe

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

type panicGitRunner struct{}

func (panicGitRunner) Run(string, []byte, ...string) (GitResult, error) {
	panic("unexpected git subprocess in files refStorage")
}

func (panicGitRunner) RunStream(string, []string, func(io.Reader) error) (int, []byte, error) {
	panic("unexpected git stream subprocess in files refStorage")
}

type fakeReftableRunner struct {
	stdout string
	calls  int
}

func (f *fakeReftableRunner) Run(string, []byte, ...string) (GitResult, error) {
	f.calls++
	return GitResult{ExitCode: 0, Stdout: []byte(f.stdout)}, nil
}

func (f *fakeReftableRunner) RunStream(string, []string, func(io.Reader) error) (int, []byte, error) {
	return 0, nil, nil
}

func TestResolveDefaultBaselineRef(t *testing.T) {
	common := t.TempDir()
	repo := RepoInfo{CommonDir: common}

	// Empty target -> empty, false, false.
	if ref, rem, found := ResolveDefaultBaselineRef(repo, "", "pr", panicGitRunner{}); ref != "" || rem || found {
		t.Fatalf("empty target = (%q, %v, %v)", ref, rem, found)
	}

	// Missing target under both modes -> non-empty "refs/heads/<target>", false, false (zero git calls!).
	for _, mode := range []string{"pr", "local"} {
		ref, rem, found := ResolveDefaultBaselineRef(repo, "support/1.0", mode, panicGitRunner{})
		if ref != "refs/heads/support/1.0" || rem || found {
			t.Fatalf("missing (%s) = (%q, %v, %v), want (refs/heads/support/1.0, false, false)", mode, ref, rem, found)
		}
	}

	// Loose remote tracking ref only: pr finds remote, local reports missing!
	remLoose := filepath.Join(common, "refs", "remotes", "origin", "support", "1.0")
	if err := os.MkdirAll(filepath.Dir(remLoose), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(remLoose, []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ref, rem, found := ResolveDefaultBaselineRef(repo, "support/1.0", "pr", panicGitRunner{}); ref != "refs/remotes/origin/support/1.0" || !rem || !found {
		t.Fatalf("pr loose remote = (%q, %v, %v)", ref, rem, found)
	}
	if ref, rem, found := ResolveDefaultBaselineRef(repo, "support/1.0", "local", panicGitRunner{}); ref != "refs/heads/support/1.0" || rem || found {
		t.Fatalf("local with only remote = (%q, %v, %v)", ref, rem, found)
	}

	// packed-refs (with '#' comments and '^' peeled tag lines) + local fallback in pr mode.
	packed := "# pack-refs with: peeled fully-peeled sorted\n" +
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb refs/heads/v4\n" +
		"cccccccccccccccccccccccccccccccccccccccc refs/tags/support/2.0\n" +
		"^dddddddddddddddddddddddddddddddddddddddd\n" +
		"eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee refs/remotes/origin/release/1.0\n"
	if err := os.WriteFile(filepath.Join(common, "packed-refs"), []byte(packed), 0o644); err != nil {
		t.Fatal(err)
	}
	if ref, rem, found := ResolveDefaultBaselineRef(repo, "v4", "pr", panicGitRunner{}); ref != "refs/heads/v4" || rem || !found {
		t.Fatalf("pr packed local fallback = (%q, %v, %v)", ref, rem, found)
	}
	if ref, rem, found := ResolveDefaultBaselineRef(repo, "v4", "local", panicGitRunner{}); ref != "refs/heads/v4" || rem || !found {
		t.Fatalf("local packed local = (%q, %v, %v)", ref, rem, found)
	}
	if ref, rem, found := ResolveDefaultBaselineRef(repo, "release/1.0", "pr", panicGitRunner{}); ref != "refs/remotes/origin/release/1.0" || !rem || !found {
		t.Fatalf("pr packed remote = (%q, %v, %v)", ref, rem, found)
	}
	// Tag-only refs/tags/support/2.0 MUST NOT match!
	if ref, rem, found := ResolveDefaultBaselineRef(repo, "support/2.0", "pr", panicGitRunner{}); ref != "refs/heads/support/2.0" || rem || found {
		t.Fatalf("tag-only must not match = (%q, %v, %v)", ref, rem, found)
	}

	// Reftable fallback invokes runner exactly once.
	rtCommon := t.TempDir()
	if err := os.WriteFile(filepath.Join(rtCommon, "config"), []byte("[extensions]\n\trefStorage = reftable\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fr := &fakeReftableRunner{stdout: "refs/remotes/origin/v4\nrefs/heads/v4\n"}
	if ref, rem, found := ResolveDefaultBaselineRef(RepoInfo{CommonDir: rtCommon}, "v4", "pr", fr); ref != "refs/remotes/origin/v4" || !rem || !found || fr.calls != 1 {
		t.Fatalf("reftable pr = (%q, %v, %v, calls=%d)", ref, rem, found, fr.calls)
	}
	frLocal := &fakeReftableRunner{stdout: "refs/heads/v4\n"}
	if ref, rem, found := ResolveDefaultBaselineRef(RepoInfo{CommonDir: rtCommon}, "v4", "local", frLocal); ref != "refs/heads/v4" || rem || !found || frLocal.calls != 1 {
		t.Fatalf("reftable local = (%q, %v, %v, calls=%d)", ref, rem, found, frLocal.calls)
	}
}
