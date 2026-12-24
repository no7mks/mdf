package gitprobe

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/no7mks/mdf/internal/errcode"
)

// RepoInfo holds discovered filesystem locations of a Git worktree without spawning git.
type RepoInfo struct {
	Root      string `json:"root"`
	GitDir    string `json:"git_dir"`
	CommonDir string `json:"common_dir"`
	IsShallow bool   `json:"is_shallow"`
}

// DiscoverRepo walks upward from startDir to locate the Git worktree root,
// resolving gitdir files, relative or absolute commondir, HEAD validity, and shallow state.
func DiscoverRepo(startDir string) (RepoInfo, error) {
	if strings.TrimSpace(startDir) == "" {
		wd, err := os.Getwd()
		if err != nil {
			return RepoInfo{}, errcode.Wrap(errcode.ErrInternal, "get working directory", err)
		}
		startDir = wd
	}
	absDir, err := filepath.Abs(startDir)
	if err != nil {
		return RepoInfo{}, errcode.Wrap(errcode.ErrInternal, "resolve start directory", err)
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return RepoInfo{}, errcode.New(errcode.ErrNotGitRepo, fmt.Sprintf("cannot access directory %q: %v", startDir, err))
	}
	if !info.IsDir() {
		absDir = filepath.Dir(absDir)
	}

	dir := absDir
	for {
		dotGit := filepath.Join(dir, ".git")
		st, statErr := os.Lstat(dotGit)
		if statErr == nil {
			gitDir, err := resolveDotGit(dir, dotGit, st)
			if err != nil {
				return RepoInfo{}, err
			}
			commonDir, err := resolveCommonDir(gitDir)
			if err != nil {
				return RepoInfo{}, err
			}
			headPath := filepath.Join(gitDir, "HEAD")
			headInfo, headErr := os.Stat(headPath)
			if headErr != nil || headInfo.IsDir() {
				return RepoInfo{}, errcode.New(errcode.ErrNotGitRepo, fmt.Sprintf("invalid git repository: missing HEAD at %q", headPath))
			}
			return RepoInfo{
				Root:      filepath.Clean(dir),
				GitDir:    filepath.Clean(gitDir),
				CommonDir: filepath.Clean(commonDir),
				IsShallow: hasNonEmptyFile(filepath.Join(commonDir, "shallow")) || hasNonEmptyFile(filepath.Join(gitDir, "shallow")),
			}, nil
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return RepoInfo{}, errcode.New(errcode.ErrNotGitRepo, fmt.Sprintf("not a git repository (or any parent up to root): %q", absDir))
		}
		dir = parent
	}
}

func resolveDotGit(repoRoot, dotGit string, st os.FileInfo) (string, error) {
	if st.IsDir() {
		return dotGit, nil
	}
	data, err := os.ReadFile(dotGit)
	if err != nil {
		return "", errcode.New(errcode.ErrNotGitRepo, fmt.Sprintf("read .git gitfile %q: %v", dotGit, err))
	}
	firstLine := strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0])
	if !strings.HasPrefix(firstLine, "gitdir:") {
		return "", errcode.New(errcode.ErrNotGitRepo, fmt.Sprintf("malformed .git gitfile at %q", dotGit))
	}
	rawTarget := strings.TrimSpace(strings.TrimPrefix(firstLine, "gitdir:"))
	if rawTarget == "" {
		return "", errcode.New(errcode.ErrNotGitRepo, fmt.Sprintf("empty gitdir in %q", dotGit))
	}
	gitDir := rawTarget
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(repoRoot, filepath.FromSlash(gitDir))
	}
	gitDir = filepath.Clean(gitDir)
	gi, err := os.Stat(gitDir)
	if err != nil || !gi.IsDir() {
		return "", errcode.New(errcode.ErrNotGitRepo, fmt.Sprintf("gitdir target %q does not exist", gitDir))
	}
	return gitDir, nil
}

func resolveCommonDir(gitDir string) (string, error) {
	commonFile := filepath.Join(gitDir, "commondir")
	data, err := os.ReadFile(commonFile)
	if err != nil {
		if os.IsNotExist(err) {
			return gitDir, nil
		}
		return "", errcode.New(errcode.ErrNotGitRepo, fmt.Sprintf("read commondir %q: %v", commonFile, err))
	}
	rel := strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0])
	if rel == "" {
		return "", errcode.New(errcode.ErrNotGitRepo, fmt.Sprintf("empty commondir file at %q", commonFile))
	}
	commonDir := rel
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(gitDir, filepath.FromSlash(commonDir))
	}
	commonDir = filepath.Clean(commonDir)
	ci, err := os.Stat(commonDir)
	if err != nil || !ci.IsDir() {
		return "", errcode.New(errcode.ErrNotGitRepo, fmt.Sprintf("commondir target %q does not exist", commonDir))
	}
	return commonDir, nil
}

func hasNonEmptyFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir() && st.Size() > 0
}
