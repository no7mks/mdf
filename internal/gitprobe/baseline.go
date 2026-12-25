package gitprobe

import (
	"os"
	"path/filepath"
	"strings"
)

// ResolveDefaultBaselineRef resolves targetBranch to a full Git ref without spawning git
// subprocesses under standard files ref storage (falling back to a single read-only
// for-each-ref only when extensions.refStorage = reftable).
//
// In "pr" mode it prefers refs/remotes/origin/<targetBranch> before refs/heads/<targetBranch>.
// In "local" mode it accepts ONLY refs/heads/<targetBranch>.
// When missing (found == false), it ALWAYS returns the non-empty full ref
// "refs/heads/" + targetBranch so Probe never falls back to "main" or matches a tag.
func ResolveDefaultBaselineRef(repo RepoInfo, targetBranch, mergeMode string, runner GitRunner) (baselineRef string, usedRemote bool, found bool) {
	if targetBranch == "" {
		return "", false, false
	}
	localRef := "refs/heads/" + targetBranch
	remoteRef := "refs/remotes/origin/" + targetBranch

	if repo.CommonDir == "" {
		return localRef, false, false
	}

	if isReftableStorage(repo.CommonDir) {
		return resolveBaselineRefReftable(repo.CommonDir, localRef, remoteRef, mergeMode, runner)
	}

	if mergeMode == "local" {
		if filesRefExists(repo.CommonDir, localRef) {
			return localRef, false, true
		}
		return localRef, false, false
	}

	if filesRefExists(repo.CommonDir, remoteRef) {
		return remoteRef, true, true
	}
	if filesRefExists(repo.CommonDir, localRef) {
		return localRef, false, true
	}
	return localRef, false, false
}

func isReftableStorage(commonDir string) bool {
	data, err := os.ReadFile(filepath.Join(commonDir, "config"))
	if err != nil {
		return false
	}
	inExtensions := false
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			sec := strings.TrimSpace(line[1 : len(line)-1])
			inExtensions = strings.EqualFold(sec, "extensions")
			continue
		}
		if !inExtensions {
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq < 0 {
			continue
		}
		k := strings.TrimSpace(line[:eq])
		v := strings.TrimSpace(line[eq+1:])
		if idx := strings.IndexAny(v, "#;"); idx >= 0 {
			v = strings.TrimSpace(v[:idx])
		}
		v = strings.Trim(v, "\"'")
		if strings.EqualFold(k, "refStorage") && strings.EqualFold(v, "reftable") {
			return true
		}
	}
	return false
}

func filesRefExists(commonDir, fullRef string) bool {
	// 1) Loose ref check: non-empty regular file at <CommonDir>/<fullRef>.
	loosePath := filepath.Join(commonDir, filepath.FromSlash(fullRef))
	if st, err := os.Stat(loosePath); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
		if b, rErr := os.ReadFile(loosePath); rErr == nil && len(strings.TrimSpace(string(b))) > 0 {
			return true
		}
	}

	// 2) packed-refs check (skip '#' comments and '^' peeled lines).
	packed, err := os.ReadFile(filepath.Join(commonDir, "packed-refs"))
	if err != nil {
		return false
	}
	for _, rawLine := range strings.Split(string(packed), "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if line == "" || line[0] == '#' || line[0] == '^' {
			continue
		}
		sp := strings.IndexAny(line, " \t")
		if sp <= 0 {
			continue
		}
		refName := strings.TrimSpace(line[sp+1:])
		if refName == fullRef {
			return true
		}
	}
	return false
}

func resolveBaselineRefReftable(commonDir, localRef, remoteRef, mergeMode string, runner GitRunner) (string, bool, bool) {
	if runner == nil {
		runner = ExecGitRunner{}
	}
	var args []string
	if mergeMode == "local" {
		args = []string{"--no-optional-locks", "for-each-ref", "--format=%(refname)", localRef}
	} else {
		args = []string{"--no-optional-locks", "for-each-ref", "--format=%(refname)", remoteRef, localRef}
	}
	res, err := runner.Run(commonDir, nil, args...)
	if err != nil || res.ExitCode != 0 {
		return localRef, false, false
	}
	var hasRemote, hasLocal bool
	for _, line := range strings.Split(strings.TrimSpace(string(res.Stdout)), "\n") {
		switch strings.TrimSpace(line) {
		case remoteRef:
			hasRemote = true
		case localRef:
			hasLocal = true
		}
	}
	if mergeMode == "local" {
		if hasLocal {
			return localRef, false, true
		}
		return localRef, false, false
	}
	if hasRemote {
		return remoteRef, true, true
	}
	if hasLocal {
		return localRef, false, true
	}
	return localRef, false, false
}
