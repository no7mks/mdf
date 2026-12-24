package testutil

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// GitCallCounter wraps the real PATH git executable inside an isolated temp
// directory shim so tests can count and inspect subprocess git invocations
// without modifying production code or global PATH.
type GitCallCounter struct {
	ShimDir string
	LogFile string
}

// NewGitCallCounter creates an isolated PATH shim directory for counting git invocations.
func NewGitCallCounter(t *testing.T) *GitCallCounter {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell PATH shim is not used on Windows")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("locate git in PATH: %v", err)
	}
	shimDir := t.TempDir()
	logFile := filepath.Join(shimDir, "git-calls.log")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\nexec %q \"$@\"\n", logFile, realGit)
	shimPath := filepath.Join(shimDir, "git")
	if err := os.WriteFile(shimPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write git shim: %v", err)
	}
	return &GitCallCounter{ShimDir: shimDir, LogFile: logFile}
}

// EnvPath returns PATH with the counter shim directory prepended.
func (c *GitCallCounter) EnvPath() string {
	return c.ShimDir + string(os.PathListSeparator) + os.Getenv("PATH")
}

// WithPATH executes fn with PATH temporarily prepended by the counter shim,
// restoring the original PATH immediately when fn returns.
func (c *GitCallCounter) WithPATH(t *testing.T, fn func()) {
	t.Helper()
	_ = os.Remove(c.LogFile)
	orig := os.Getenv("PATH")
	if err := os.Setenv("PATH", c.EnvPath()); err != nil {
		t.Fatalf("set PATH: %v", err)
	}
	defer func() {
		_ = os.Setenv("PATH", orig)
	}()
	fn()
}

// ReadAndReset returns all recorded git invocation argument lines and clears the log.
func (c *GitCallCounter) ReadAndReset() []string {
	data, err := os.ReadFile(c.LogFile)
	_ = os.Remove(c.LogFile)
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func writeSynthFile(t *testing.T, path string, data []byte, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

// BuildSynthRepo constructs an isolated synthetic Git repository with
// dirs*filesPerDir managed Go files, core.fsmonitor=false, core.untrackedCache=true,
// gc.auto=0, maintenance.auto=false, and a refreshed hot index on a feature branch
// branched from v4.
func BuildSynthRepo(t *testing.T, repoDir string, dirs, filesPerDir int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(repoDir, ".mdf"), 0o755); err != nil {
		t.Fatalf("mkdir synth repo: %v", err)
	}
	runGit(t, repoDir, "init", "-b", "v4")
	runGit(t, repoDir, "config", "--local", "core.fsmonitor", "false")
	runGit(t, repoDir, "config", "--local", "core.untrackedCache", "true")
	runGit(t, repoDir, "config", "--local", "gc.auto", "0")
	runGit(t, repoDir, "config", "--local", "maintenance.auto", "false")
	runGit(t, repoDir, "config", "--local", "user.name", "MDF Synth")
	runGit(t, repoDir, "config", "--local", "user.email", "mdf-synth@example.invalid")
	runGit(t, repoDir, "config", "--local", "commit.gpgsign", "false")
	runGit(t, repoDir, "config", "--local", "tag.gpgsign", "false")

	// Backdate synthetic working-tree files (and their parent directories) before
	// git add so tracked mtimes strictly precede the final .git/index mtime
	// without sleeping or mutating .git/index timestamps (avoids same-second racy-git).
	baseMTime := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	branchMTime := baseMTime.Add(time.Second)

	writeSynthFile(t, filepath.Join(repoDir, ".gitignore"), []byte("*.tmp\n"), baseMTime)
	writeSynthFile(t, filepath.Join(repoDir, "README.md"), []byte("# Synth Repo\n"), baseMTime)
	cfgYAML := "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\n"
	writeSynthFile(t, filepath.Join(repoDir, ".mdf", "config.yaml"), []byte(cfgYAML), baseMTime)

	for d := 0; d < dirs; d++ {
		dir := filepath.Join(repoDir, "pkg", fmt.Sprintf("m%03d", d))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for f := 0; f < filesPerDir; f++ {
			file := filepath.Join(dir, fmt.Sprintf("f%03d.go", f))
			body := fmt.Sprintf("package m%03d\n\nfunc F%03d() int { return %d }\n", d, f, d*filesPerDir+f)
			writeSynthFile(t, file, []byte(body), baseMTime)
		}
		if err := os.Chtimes(dir, baseMTime, baseMTime); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{
		filepath.Join(repoDir, ".mdf"),
		filepath.Join(repoDir, "pkg"),
		repoDir,
	} {
		if _, err := os.Stat(dir); err == nil {
			if err := os.Chtimes(dir, baseMTime, baseMTime); err != nil {
				t.Fatal(err)
			}
		}
	}

	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "chore: seed baseline on v4")

	runGit(t, repoDir, "checkout", "-b", "feat/synth")
	writeSynthFile(t, filepath.Join(repoDir, "pkg", "m000", "f000.go"),
		[]byte("package m000\n\nfunc F000() int { return 99999 }\n"), branchMTime)
	runGit(t, repoDir, "add", "pkg/m000/f000.go")
	runGit(t, repoDir, "commit", "-m", "feat: update single file on branch")

	// Refresh hot index stat cache and untrackedCache extension before read-only probing.
	runGit(t, repoDir, "update-index", "--untracked-cache", "--refresh")
	runGit(t, repoDir, "status", "--porcelain=v2", "--branch", "--untracked-files=normal")
}

// IndexRacyReport summarizes .git/index timestamps, racy-git entry counts, and
// extensions parsed directly from the DIRC v2/v3 binary index without mutating the repo.
type IndexRacyReport struct {
	Entries              int
	IndexMTime           time.Time
	MaxEntryMTime        time.Time
	RacySecCount         int
	RacyNSCount          int
	DiskRacySecCount     int
	SmudgedSizeZeroCount int
	Extensions           []string
}

// InspectGitIndexRacy parses repoDir/.git/index (DIRC v2/v3) and compares every
// tracked entry's mtime and on-disk mtime against the .git/index file mtime.
func InspectGitIndexRacy(t *testing.T, repoDir string) IndexRacyReport {
	t.Helper()
	idxPath := filepath.Join(repoDir, ".git", "index")
	idxInfo, err := os.Stat(idxPath)
	if err != nil {
		t.Fatalf("stat .git/index: %v", err)
	}
	data, err := os.ReadFile(idxPath)
	if err != nil {
		t.Fatalf("read .git/index: %v", err)
	}
	if len(data) < 12 || string(data[:4]) != "DIRC" {
		t.Fatalf("invalid .git/index header")
	}
	ver := binary.BigEndian.Uint32(data[4:8])
	count := int(binary.BigEndian.Uint32(data[8:12]))
	idxMTime := idxInfo.ModTime()
	idxSec := idxMTime.Unix()

	rep := IndexRacyReport{
		Entries:    count,
		IndexMTime: idxMTime,
	}

	pos := 12
	for i := 0; i < count; i++ {
		start := pos
		if pos+62 > len(data) {
			t.Fatalf("truncated .git/index at entry %d", i)
		}
		mtimeSec := int64(binary.BigEndian.Uint32(data[pos+8 : pos+12]))
		mtimeNSec := int64(binary.BigEndian.Uint32(data[pos+12 : pos+16]))
		fileSize := binary.BigEndian.Uint32(data[pos+36 : pos+40])
		flags := binary.BigEndian.Uint16(data[pos+60 : pos+62])
		pos += 62
		if ver >= 3 && (flags&0x4000) != 0 {
			pos += 2
		}
		nul := bytes.IndexByte(data[pos:], 0)
		if nul < 0 {
			t.Fatalf("unterminated path in .git/index at entry %d", i)
		}
		relPath := string(data[pos : pos+nul])
		pos += nul + 1
		if rem := (pos - start) % 8; rem != 0 {
			pos += 8 - rem
		}

		entryMTime := time.Unix(mtimeSec, mtimeNSec)
		if i == 0 || entryMTime.After(rep.MaxEntryMTime) {
			rep.MaxEntryMTime = entryMTime
		}
		if mtimeSec >= idxSec {
			rep.RacySecCount++
		}
		if !entryMTime.Before(idxMTime) {
			rep.RacyNSCount++
		}

		diskInfo, err := os.Lstat(filepath.Join(repoDir, filepath.FromSlash(relPath)))
		if err != nil {
			t.Fatalf("lstat tracked path %q: %v", relPath, err)
		}
		if diskInfo.ModTime().Unix() >= idxSec {
			rep.DiskRacySecCount++
		}
		if fileSize == 0 && diskInfo.Size() > 0 {
			rep.SmudgedSizeZeroCount++
		}
	}

	// Parse extension headers before the trailing checksum (20 bytes for SHA-1 / 32 for SHA-256).
	for pos+8 <= len(data)-20 {
		sig := string(data[pos : pos+4])
		extLen := int(binary.BigEndian.Uint32(data[pos+4 : pos+8]))
		if pos+8+extLen > len(data)-20 {
			break
		}
		rep.Extensions = append(rep.Extensions, sig)
		pos += 8 + extLen
	}
	return rep
}
