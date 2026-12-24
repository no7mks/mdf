package gitprobe

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

const emptyBlobOID = "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"

func gitBlobSHA1(data []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

func resolveSubmoduleHEAD(subDir, fallback string) string {
	dotGit := filepath.Join(subDir, ".git")
	st, err := os.Lstat(dotGit)
	if err != nil {
		return fallback
	}
	gitDir, err := resolveDotGit(subDir, dotGit, st)
	if err != nil {
		return fallback
	}
	commonDir, err := resolveCommonDir(gitDir)
	if err != nil {
		commonDir = gitDir
	}
	headBytes, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return fallback
	}
	head := strings.TrimSpace(string(headBytes))
	if !strings.HasPrefix(head, "ref:") {
		if len(head) == 40 {
			return head
		}
		return fallback
	}
	ref := strings.TrimSpace(strings.TrimPrefix(head, "ref:"))
	if ref == "" {
		return fallback
	}
	for _, base := range []string{gitDir, commonDir} {
		if raw, err := os.ReadFile(filepath.Join(base, filepath.FromSlash(ref))); err == nil {
			s := strings.TrimSpace(string(raw))
			if len(s) == 40 {
				return s
			}
		}
	}
	for _, base := range []string{gitDir, commonDir} {
		if oid := lookupPackedRef(filepath.Join(base, "packed-refs"), ref); oid != "" {
			return oid
		}
	}
	return fallback
}

func lookupPackedRef(packedPath, ref string) string {
	data, err := os.ReadFile(packedPath)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "^") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == ref && len(fields[0]) == 40 {
			return fields[0]
		}
	}
	return ""
}

// readEffectiveFileMode resolves [core] filemode across global gitconfig,
// CommonDir/config, GitDir/config, and (only when extensions.worktreeConfig=true) GitDir/config.worktree.
func readEffectiveFileMode(repo RepoInfo) bool {
	val := runtime.GOOS != "windows"

	var cfgFiles []string
	if g := strings.TrimSpace(os.Getenv("GIT_CONFIG_GLOBAL")); g != "" {
		cfgFiles = append(cfgFiles, g)
	} else {
		if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
			cfgFiles = append(cfgFiles, filepath.Join(xdg, "git", "config"))
		} else if home, err := os.UserHomeDir(); err == nil && home != "" {
			cfgFiles = append(cfgFiles, filepath.Join(home, ".config", "git", "config"))
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			cfgFiles = append(cfgFiles, filepath.Join(home, ".gitconfig"))
		}
	}
	worktreeCfgEnabled := false
	if repo.CommonDir != "" {
		commonCfg := filepath.Join(repo.CommonDir, "config")
		cfgFiles = append(cfgFiles, commonCfg)
		if v, ok := parseGitConfigBool(commonCfg, "extensions", "worktreeconfig"); ok {
			worktreeCfgEnabled = v
		}
	}
	if repo.GitDir != "" && repo.GitDir != repo.CommonDir {
		gitCfg := filepath.Join(repo.GitDir, "config")
		cfgFiles = append(cfgFiles, gitCfg)
		if v, ok := parseGitConfigBool(gitCfg, "extensions", "worktreeconfig"); ok {
			worktreeCfgEnabled = v
		}
	}
	if worktreeCfgEnabled && repo.GitDir != "" {
		cfgFiles = append(cfgFiles, filepath.Join(repo.GitDir, "config.worktree"))
	}

	for _, f := range cfgFiles {
		if v, ok := parseGitConfigBool(f, "core", "filemode"); ok {
			val = v
		}
	}
	return val
}

func parseGitConfigBool(cfgPath, wantSection, wantKey string) (bool, bool) {
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return false, false
	}
	inSection := false
	found := false
	val := false
	for _, rawLine := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		line := stripGitConfigComment(rawLine)
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			sec := strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			inSection = (sec == wantSection)
			continue
		}
		if !inSection {
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq < 0 {
			if strings.EqualFold(line, wantKey) {
				found = true
				val = true
			}
			continue
		}
		key := strings.TrimSpace(line[:eq])
		if !strings.EqualFold(key, wantKey) {
			continue
		}
		v := strings.TrimSpace(line[eq+1:])
		if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
			v = v[1 : len(v)-1]
		}
		switch strings.ToLower(v) {
		case "true", "yes", "on", "1":
			found = true
			val = true
		case "false", "no", "off", "0":
			found = true
			val = false
		}
	}
	return val, found
}

func stripGitConfigComment(s string) string {
	inQuotes := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuotes {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inQuotes = false
			}
			continue
		}
		if c == '"' {
			inQuotes = true
			continue
		}
		if c == '#' || c == ';' {
			return s[:i]
		}
	}
	return s
}

func narrowFoldedDirs(repoRoot string, foldedDirs, managedPrefixes []string) []string {
	if len(foldedDirs) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(foldedDirs))
	add := func(p string) {
		p = strings.TrimSuffix(p, "/")
		if p == "" {
			return
		}
		seen[p] = struct{}{}
	}

	if len(managedPrefixes) == 0 {
		for _, d := range foldedDirs {
			add(d)
		}
	} else {
		for _, rawDir := range foldedDirs {
			d := strings.TrimSuffix(rawDir, "/")
			if d == "" {
				continue
			}
			for _, rawPrefix := range managedPrefixes {
				p := strings.TrimSuffix(rawPrefix, "/")
				if p == "" {
					continue
				}
				if p == "." || d == p || strings.HasPrefix(d, p+"/") {
					add(d)
					break
				}
				if strings.HasPrefix(p, d+"/") {
					if _, err := os.Lstat(filepath.Join(repoRoot, filepath.FromSlash(p))); err == nil {
						add(p)
					}
				}
			}
		}
	}

	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}
