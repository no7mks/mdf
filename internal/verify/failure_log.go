package verify

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const maxOutputTailBytes = 2048

// combineCommandOutput merges stdout and stderr with a separating newline when both are non-empty.
func combineCommandOutput(stdout, stderr []byte) []byte {
	switch {
	case len(stdout) > 0 && len(stderr) > 0:
		combined := make([]byte, 0, len(stdout)+1+len(stderr))
		combined = append(combined, stdout...)
		if stdout[len(stdout)-1] != '\n' {
			combined = append(combined, '\n')
		}
		combined = append(combined, stderr...)
		return combined
	case len(stderr) > 0:
		return stderr
	default:
		return stdout
	}
}

// formatFailureOutput returns the trimmed combined output, its bounded tail, and whether tail truncation occurred.
func formatFailureOutput(stdout, stderr []byte, maxTail int) (full []byte, tail string, truncated bool) {
	combined := combineCommandOutput(stdout, stderr)
	trimmed := strings.TrimSpace(string(combined))
	if trimmed == "" {
		return nil, "", false
	}
	if maxTail > 0 && len(trimmed) > maxTail {
		return []byte(trimmed), trimmed[len(trimmed)-maxTail:], true
	}
	return []byte(trimmed), trimmed, false
}

func sanitizeLogToken(raw, fallback string) string {
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return fallback
	}
	if len(out) > 32 {
		out = strings.Trim(out[:32], "-_")
		if out == "" {
			return fallback
		}
	}
	return out
}

func resolveCanonicalPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	cur := abs
	var suffix []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return filepath.Clean(resolved), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs), nil
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
	}
}

func isPathInsideDir(candidate, root string) bool {
	if candidate == "" || root == "" {
		return false
	}
	cAbs, err := resolveCanonicalPath(candidate)
	if err != nil {
		return false
	}
	rAbs, err := resolveCanonicalPath(root)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(rAbs, cAbs)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

func selectExternalFailureLogDir(baseDir, repoRoot string) (string, error) {
	dir := baseDir
	if dir == "" {
		dir = os.TempDir()
	}
	if repoRoot == "" || !isPathInsideDir(dir, repoRoot) {
		return dir, nil
	}
	if runtime.GOOS != "windows" {
		const fallback = "/tmp"
		if info, err := os.Stat(fallback); err == nil && info.IsDir() && !isPathInsideDir(fallback, repoRoot) {
			return fallback, nil
		}
	}
	return "", fmt.Errorf("failure log directory %q is inside repository worktree and no external temp directory is available", dir)
}

// writePrivateFailureLog persists full failure output to a new 0600 temp file outside the repository.
func writePrivateFailureLog(baseDir, repoRoot, targetName, stepName string, content []byte) (string, error) {
	if len(content) == 0 {
		return "", nil
	}
	dir, err := selectExternalFailureLogDir(baseDir, repoRoot)
	if err != nil {
		return "", err
	}
	safeTarget := sanitizeLogToken(targetName, "repo")
	safeStep := sanitizeLogToken(stepName, "step")
	f, err := os.CreateTemp(dir, fmt.Sprintf("mdf-verify-%s-%s-*.log", safeTarget, safeStep))
	if err != nil {
		return "", err
	}
	path := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(path)
	}
	if err := f.Chmod(0o600); err != nil {
		cleanup()
		return "", err
	}
	if _, err := f.Write(content); err != nil {
		cleanup()
		return "", err
	}
	if content[len(content)-1] != '\n' {
		if _, err := f.WriteString("\n"); err != nil {
			cleanup()
			return "", err
		}
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// isRegularFile reports whether path exists and is not a directory without opening or reading it.
func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
