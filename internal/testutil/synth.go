package testutil

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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

type synthFile struct {
	rel  string
	body []byte
}

const (
	synthParallelThreshold = 256
	synthParallelWorkers   = 4
)

func seedSynthFiles(t *testing.T, repoDir string, specs []synthFile, dirsToMk, dirsToBackdate []string, baseMTime time.Time) {
	t.Helper()
	for _, relDir := range dirsToMk {
		if err := os.MkdirAll(filepath.Join(repoDir, filepath.FromSlash(relDir)), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	workers := runtime.GOMAXPROCS(0)
	if workers > synthParallelWorkers {
		workers = synthParallelWorkers
	}
	if len(specs) < synthParallelThreshold || workers <= 1 {
		for _, sp := range specs {
			writeSynthFile(t, filepath.Join(repoDir, filepath.FromSlash(sp.rel)), sp.body, baseMTime)
		}
	} else {
		errs := make([]error, workers)
		ch := make(chan int, len(specs))
		for i := range specs {
			ch <- i
		}
		close(ch)
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func(w int) {
				defer wg.Done()
				for i := range ch {
					sp := specs[i]
					fp := filepath.Join(repoDir, filepath.FromSlash(sp.rel))
					if err := os.WriteFile(fp, sp.body, 0o644); err != nil {
						errs[w] = err
						return
					}
					if err := os.Chtimes(fp, baseMTime, baseMTime); err != nil {
						errs[w] = err
						return
					}
				}
			}(w)
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	for _, relDir := range dirsToBackdate {
		dir := filepath.Join(repoDir, filepath.FromSlash(relDir))
		if _, err := os.Stat(dir); err == nil {
			if err := os.Chtimes(dir, baseMTime, baseMTime); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Pre-populate loose blobs via real git hash-object shards before standard git add.
	if len(specs) >= synthParallelThreshold && workers > 1 {
		shards := make([][]string, workers)
		for i, sp := range specs {
			shards[i%workers] = append(shards[i%workers], sp.rel)
		}
		errs := make([]error, workers)
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func(w int) {
				defer wg.Done()
				cmd := exec.Command("git", "hash-object", "-w", "--stdin-paths")
				cmd.Dir = repoDir
				cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
				cmd.Stdin = strings.NewReader(strings.Join(shards[w], "\n") + "\n")
				cmd.Stdout = io.Discard
				var stderr bytes.Buffer
				cmd.Stderr = &stderr
				if err := cmd.Run(); err != nil {
					errs[w] = fmt.Errorf("git hash-object failed: %v\n%s", err, stderr.String())
				}
			}(w)
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	runGit(t, repoDir, "add", ".")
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
	AppendGitConfig(t, filepath.Join(repoDir, ".git", "config"),
		"\n[core]\n\tfsmonitor = false\n\tuntrackedCache = true\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n[user]\n\tname = MDF Synth\n\temail = mdf-synth@example.invalid\n[commit]\n\tgpgsign = false\n[tag]\n\tgpgsign = false\n")

	// Backdate synthetic working-tree files (and their parent directories) before
	// git add so tracked mtimes strictly precede the final .git/index mtime
	// without sleeping or mutating .git/index timestamps (avoids same-second racy-git).
	baseMTime := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	branchMTime := baseMTime.Add(time.Second)

	specs := make([]synthFile, 0, dirs*filesPerDir+3)
	specs = append(specs,
		synthFile{rel: ".gitignore", body: []byte("*.tmp\n")},
		synthFile{rel: "README.md", body: []byte("# Synth Repo\n")},
		synthFile{rel: ".mdf/config.yaml", body: []byte("trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\n")},
	)
	dirsToMk := make([]string, 0, dirs+2)
	dirsToMk = append(dirsToMk, ".mdf", "pkg")
	dirsToBackdate := make([]string, 0, dirs+3)
	for d := 0; d < dirs; d++ {
		relDir := fmt.Sprintf("pkg/m%03d", d)
		dirsToMk = append(dirsToMk, relDir)
		dirsToBackdate = append(dirsToBackdate, relDir)
		for f := 0; f < filesPerDir; f++ {
			rel := fmt.Sprintf("%s/f%03d.go", relDir, f)
			body := fmt.Sprintf("package m%03d\n\nfunc F%03d() int { return %d }\n", d, f, d*filesPerDir+f)
			specs = append(specs, synthFile{rel: rel, body: []byte(body)})
		}
	}
	dirsToBackdate = append(dirsToBackdate, ".mdf", "pkg", ".")
	seedSynthFiles(t, repoDir, specs, dirsToMk, dirsToBackdate, baseMTime)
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

// BuildSynthCheckRepo constructs a synthetic hot-cache Git repository for Step 2A
// check/status benchmarking with numModules*filesPerModule Go source files, numDocs
// valid fact docs (with frontmatter tracks, fenced code blocks, and cross-directory links),
// valid README.md and CHANGELOG.md, racy=0 backdated mtimes, and a non-empty delivery branch.
func BuildSynthCheckRepo(t *testing.T, repoDir string, numModules, filesPerModule, numDocs int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(repoDir, ".mdf"), 0o755); err != nil {
		t.Fatalf("mkdir synth check repo: %v", err)
	}
	runGit(t, repoDir, "init", "-b", "v4")
	AppendGitConfig(t, filepath.Join(repoDir, ".git", "config"),
		"\n[core]\n\tfsmonitor = false\n\tuntrackedCache = true\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n[user]\n\tname = MDF Synth\n\temail = mdf-synth@example.invalid\n[commit]\n\tgpgsign = false\n[tag]\n\tgpgsign = false\n")

	baseMTime := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	branchMTime := baseMTime.Add(time.Second)

	specs := make([]synthFile, 0, numModules*filesPerModule+numDocs+4)
	specs = append(specs,
		synthFile{rel: ".gitignore", body: []byte("*.tmp\n")},
		synthFile{rel: "README.md", body: []byte("# Synth Check Repo\n\n- [Changelog](CHANGELOG.md)\n- [Module 0](docs/system/m000/overview.md)\n")},
		synthFile{rel: "CHANGELOG.md", body: []byte("# Changelog\n\n## Unreleased\n\n- Initial synthetic baseline.\n")},
	)

	var cfgBuf strings.Builder
	cfgBuf.WriteString("trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nfact_roots:\n  - docs/system\nmodules:\n")
	dirsToMk := make([]string, 0, numModules*2+4)
	dirsToMk = append(dirsToMk, ".mdf", "pkg", "docs", "docs/system")
	dirsToBackdate := make([]string, 0, numModules*2+5)

	for m := 0; m < numModules; m++ {
		modName := fmt.Sprintf("m%03d", m)
		fmt.Fprintf(&cfgBuf, "  %s:\n    path: pkg/%s\n", modName, modName)
		relDir := "pkg/" + modName
		dirsToMk = append(dirsToMk, relDir)
		dirsToBackdate = append(dirsToBackdate, relDir)
		for f := 0; f < filesPerModule; f++ {
			rel := fmt.Sprintf("%s/f%03d.go", relDir, f)
			body := fmt.Sprintf("package %s\n\nfunc F%03d() int { return %d }\n", modName, f, m*filesPerModule+f)
			specs = append(specs, synthFile{rel: rel, body: []byte(body)})
		}
	}
	specs = append(specs, synthFile{rel: ".mdf/config.yaml", body: []byte(cfgBuf.String())})

	// Distribute numDocs across modules so every module has an overview.md plus detail leaves.
	docsRoot := filepath.Join(repoDir, "docs", "system")
	docCount := 0
	for m := 0; m < numModules && docCount < numDocs; m++ {
		modName := fmt.Sprintf("m%03d", m)
		modDocRel := "docs/system/" + modName
		dirsToMk = append(dirsToMk, modDocRel)
		perMod := numDocs / numModules
		if m < numDocs%numModules {
			perMod++
		}
		var ov strings.Builder
		fmt.Fprintf(&ov, "---\ntracks:\n  - pkg/%s/**\n---\n# Module %s\n\nSee [entry](../../../pkg/%s/f000.go) and [pkg dir](../../../pkg/%s).\n\n```go\n// [fenced-ignore](missing.go)\n```\n",
			modName, modName, modName, modName)
		for l := 1; l < perMod; l++ {
			leafName := fmt.Sprintf("detail-%02d.md", l)
			fmt.Fprintf(&ov, "- [Detail %02d](%s)\n", l, leafName)
			leafBody := fmt.Sprintf("# %s Detail %02d\n\nSee [impl](../../../pkg/%s/f%03d.go) and [overview](overview.md#module-%s).\n",
				modName, l, modName, l%filesPerModule, modName)
			specs = append(specs, synthFile{rel: modDocRel + "/" + leafName, body: []byte(leafBody)})
			docCount++
		}
		specs = append(specs, synthFile{rel: modDocRel + "/overview.md", body: []byte(ov.String())})
		docCount++
		dirsToBackdate = append(dirsToBackdate, modDocRel)
	}

	dirsToBackdate = append(dirsToBackdate, "docs/system", "docs", ".mdf", "pkg", ".")
	seedSynthFiles(t, repoDir, specs, dirsToMk, dirsToBackdate, baseMTime)
	runGit(t, repoDir, "commit", "-m", "chore: seed synth check baseline on v4")

	// Branch with real source + doc changes so ModeBranch is non-empty (empty_scope == false) and green.
	runGit(t, repoDir, "checkout", "-b", "feat/synth-check")
	writeSynthFile(t, filepath.Join(repoDir, "pkg", "m000", "f000.go"),
		[]byte("package m000\n\nfunc F000() int { return 99999 }\n"), branchMTime)
	ovPath := filepath.Join(docsRoot, "m000", "overview.md")
	ovBytes, err := os.ReadFile(ovPath)
	if err != nil {
		t.Fatal(err)
	}
	writeSynthFile(t, ovPath, append(ovBytes, []byte("\nUpdated on feat/synth-check.\n")...), branchMTime)
	runGit(t, repoDir, "add", "pkg/m000/f000.go", "docs/system/m000/overview.md")
	runGit(t, repoDir, "commit", "-m", "feat: update source and doc on branch")

	runGit(t, repoDir, "update-index", "--untracked-cache", "--refresh")
	runGit(t, repoDir, "status", "--porcelain=v2", "--branch", "--untracked-files=normal")
}
