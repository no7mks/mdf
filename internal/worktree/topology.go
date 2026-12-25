package worktree

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/store"
)

// WorktreeEntry represents one parsed record from `git worktree list --porcelain -z`.
type WorktreeEntry struct {
	Path        string `json:"path"`
	HeadOID     string `json:"head_oid,omitempty"`
	Branch      string `json:"branch,omitempty"`
	BranchRef   string `json:"branch_ref,omitempty"`
	Bare        bool   `json:"bare,omitempty"`
	Detached    bool   `json:"detached,omitempty"`
	Locked      bool   `json:"locked,omitempty"`
	LockReason  string `json:"lock_reason,omitempty"`
	Prunable    bool   `json:"prunable,omitempty"`
	PruneReason string `json:"prune_reason,omitempty"`
}

// Topology captures the canonical linked/bare repository layout and sibling worktrees directory.
type Topology struct {
	CurrentRoot   string          `json:"current_root,omitempty"`
	CurrentGitDir string          `json:"current_git_dir"`
	CommonDir     string          `json:"common_dir"`
	IsShallow     bool            `json:"is_shallow"`
	CurrentIsBare bool            `json:"current_is_bare"`
	MainRoot      string          `json:"main_root,omitempty"`
	MainIsBare    bool            `json:"main_is_bare"`
	WorktreesDir  string          `json:"worktrees_dir"`
	Worktrees     []WorktreeEntry `json:"worktrees"`
}

func defaultRunner(r gitprobe.GitRunner) gitprobe.GitRunner {
	if r != nil {
		return r
	}
	return gitprobe.ExecGitRunner{}
}

// CanonicalPath converts p to a clean absolute path and resolves symlinks on its
// longest existing ancestor, preventing /var vs /private/var or relative cwd drift.
func CanonicalPath(p string) string {
	if strings.TrimSpace(p) == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	clean := filepath.Clean(abs)
	cur := clean
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// DeriveSlug converts a branch name into the deterministic delivery/worktree slug
// matching cmd_status.go's deriveDeliverySlug mapping.
func DeriveSlug(branch string) (string, error) {
	if branch == "" {
		return "", errcode.New(errcode.ErrInvalidUsage, "branch name must not be empty")
	}
	var b strings.Builder
	b.Grow(len(branch))
	for i := 0; i < len(branch); i++ {
		c := branch[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	slug := strings.Trim(b.String(), ".-")
	if err := store.ValidateSlug(slug); err != nil {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("cannot derive valid slug from branch %q", branch))
	}
	return slug, nil
}

// isZeroOID reports whether oid is an all-zero Git placeholder OID (e.g. unborn/orphan worktree).
func isZeroOID(oid string) bool {
	return oid != "" && strings.Trim(oid, "0") == ""
}

// ongoingGitOps lists the worktree-local gitDir markers indicating an unfinished Git operation.
var ongoingGitOps = []string{
	"rebase-merge",
	"rebase-apply",
	"MERGE_HEAD",
	"CHERRY_PICK_HEAD",
	"REVERT_HEAD",
	"BISECT_LOG",
	"BISECT_START",
	"sequencer",
}

// HasOngoingGitOp inspects a worktree's specific gitDir using pure Lstat for unfinished Git state.
func HasOngoingGitOp(gitDir string) (string, bool) {
	if strings.TrimSpace(gitDir) == "" {
		return "", false
	}
	for _, name := range ongoingGitOps {
		if _, err := os.Lstat(filepath.Join(gitDir, name)); err == nil {
			return name, true
		}
	}
	return "", false
}

// ResolveTopology resolves the repository common-dir, worktree list, and canonical
// sibling <repo>-worktrees absolute path from any cwd (normal repo, linked worktree, or bare repo).
func ResolveTopology(startDir string, runner gitprobe.GitRunner) (Topology, error) {
	r := defaultRunner(runner)
	if strings.TrimSpace(startDir) == "" {
		wd, err := os.Getwd()
		if err != nil {
			return Topology{}, errcode.Wrap(errcode.ErrInternal, "get working directory", err)
		}
		startDir = wd
	}
	absStart := CanonicalPath(startDir)
	st, statErr := os.Stat(absStart)
	if statErr != nil {
		return Topology{}, errcode.New(errcode.ErrNotGitRepo, fmt.Sprintf("cannot access directory %q: %v", startDir, statErr))
	}
	if !st.IsDir() {
		absStart = filepath.Dir(absStart)
	}

	var topo Topology
	repo, discErr := gitprobe.DiscoverRepo(absStart)
	if discErr == nil {
		topo.CurrentRoot = CanonicalPath(repo.Root)
		topo.CurrentGitDir = CanonicalPath(repo.GitDir)
		topo.CommonDir = CanonicalPath(repo.CommonDir)
		topo.IsShallow = repo.IsShallow
	} else {
		// Fallback for bare repositories (or direct .git dir entry): single read-only rev-parse.
		res, err := r.Run(absStart, nil, "--no-optional-locks", "rev-parse", "--git-dir", "--git-common-dir", "--is-bare-repository")
		if err != nil {
			return Topology{}, err
		}
		if res.ExitCode != 0 {
			return Topology{}, errcode.New(errcode.ErrNotGitRepo, fmt.Sprintf("not a git repository: %q", absStart))
		}
		lines := strings.Split(strings.TrimSpace(string(res.Stdout)), "\n")
		if len(lines) < 3 {
			return Topology{}, errcode.New(errcode.ErrInternal, "unexpected rev-parse output while resolving topology")
		}
		resolveRel := func(raw string) string {
			p := filepath.FromSlash(strings.TrimSpace(raw))
			if !filepath.IsAbs(p) {
				p = filepath.Join(absStart, p)
			}
			return CanonicalPath(p)
		}
		topo.CurrentGitDir = resolveRel(lines[0])
		topo.CommonDir = resolveRel(lines[1])
		topo.CurrentIsBare = strings.TrimSpace(lines[2]) == "true"
		topo.IsShallow = hasNonEmptyFile(filepath.Join(topo.CommonDir, "shallow")) || hasNonEmptyFile(filepath.Join(topo.CurrentGitDir, "shallow"))
	}

	wtRes, err := r.Run(topo.CommonDir, nil, "--no-optional-locks", "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return Topology{}, err
	}
	if wtRes.ExitCode != 0 {
		return Topology{}, classifyGitErr("git worktree list", wtRes)
	}
	entries := parseWorktreeListPorcelain(wtRes.Stdout)
	topo.Worktrees = entries

	if len(entries) > 0 && !entries[0].Bare {
		mainRoot := CanonicalPath(entries[0].Path)
		topo.MainRoot = mainRoot
		topo.MainIsBare = false
		topo.WorktreesDir = filepath.Join(filepath.Dir(mainRoot), filepath.Base(mainRoot)+"-worktrees")
	} else {
		cd := CanonicalPath(topo.CommonDir)
		name := strings.TrimSuffix(filepath.Base(cd), ".git")
		if name == "" || name == "." {
			name = filepath.Base(cd)
		}
		topo.MainIsBare = true
		topo.WorktreesDir = filepath.Join(filepath.Dir(cd), name+"-worktrees")
	}

	return topo, nil
}

func parseWorktreeListPorcelain(raw []byte) []WorktreeEntry {
	tokens := bytes.Split(raw, []byte{0})
	var (
		entries []WorktreeEntry
		cur     WorktreeEntry
		hasCur  bool
	)
	flush := func() {
		if hasCur && cur.Path != "" {
			entries = append(entries, cur)
		}
		cur = WorktreeEntry{}
		hasCur = false
	}
	for _, tok := range tokens {
		line := string(tok)
		if line == "" {
			flush()
			continue
		}
		switch {
		case strings.HasPrefix(line, "worktree "):
			if hasCur {
				flush()
			}
			cur.Path = CanonicalPath(strings.TrimPrefix(line, "worktree "))
			hasCur = true
		case strings.HasPrefix(line, "HEAD "):
			cur.HeadOID = strings.TrimSpace(strings.TrimPrefix(line, "HEAD "))
		case strings.HasPrefix(line, "branch "):
			ref := strings.TrimSpace(strings.TrimPrefix(line, "branch "))
			cur.BranchRef = ref
			cur.Branch = strings.TrimPrefix(ref, "refs/heads/")
		case line == "bare":
			cur.Bare = true
		case line == "detached":
			cur.Detached = true
		case line == "locked":
			cur.Locked = true
		case strings.HasPrefix(line, "locked "):
			cur.Locked = true
			cur.LockReason = strings.TrimPrefix(line, "locked ")
		case line == "prunable":
			cur.Prunable = true
		case strings.HasPrefix(line, "prunable "):
			cur.Prunable = true
			cur.PruneReason = strings.TrimPrefix(line, "prunable ")
		}
	}
	flush()
	return entries
}

func hasNonEmptyFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir() && st.Size() > 0
}

func classifyGitErr(op string, res gitprobe.GitResult) error {
	msg := strings.TrimSpace(string(res.Stderr))
	if msg == "" {
		return errcode.New(errcode.ErrInternal, fmt.Sprintf("%s failed with exit code %d", op, res.ExitCode))
	}
	return errcode.New(errcode.ErrInternal, fmt.Sprintf("%s failed (rc=%d): %s", op, res.ExitCode, msg))
}

// loadEffectiveForTopology loads Repo+User config, falling back to `cat-file blob HEAD:.mdf/config.yaml`
// when invoked from a bare repository without a checked-out worktree (skipping thin-entry pin checks).
func loadEffectiveForTopology(topo Topology, ov config.Overrides, r gitprobe.GitRunner) (config.EffectiveConfig, error) {
	cfgRoot := topo.CurrentRoot
	if cfgRoot == "" && !topo.MainIsBare {
		cfgRoot = topo.MainRoot
	}
	if cfgRoot != "" && !topo.CurrentIsBare {
		return config.LoadEffective(cfgRoot, ov)
	}

	if ov.TargetRef != "" {
		if err := config.ValidateTargetRef(ov.TargetRef); err != nil {
			return config.EffectiveConfig{}, err
		}
	}
	repoCfg := config.DefaultRepoConfig()
	res, err := r.Run(topo.CommonDir, nil, "--no-optional-locks", "cat-file", "blob", "HEAD:.mdf/config.yaml")
	if err != nil {
		return config.EffectiveConfig{}, err
	}
	if res.ExitCode == 0 {
		parsed, err := config.ParseRepoConfigBytes(res.Stdout)
		if err != nil {
			return config.EffectiveConfig{}, err
		}
		repoCfg = parsed
	}
	userCfg, err := config.LoadUserConfig()
	if err != nil {
		return config.EffectiveConfig{}, err
	}
	target := repoCfg.Trunk
	if ov.TargetRef != "" {
		target = ov.TargetRef
	}
	return config.EffectiveConfig{
		Repo:             repoCfg,
		User:             userCfg,
		Overrides:        ov,
		TargetRef:        target,
		NarrowDiagnostic: len(ov.NarrowPaths) > 0,
	}, nil
}
