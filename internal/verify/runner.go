package verify

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
)

// CommandSpec describes a single verification subprocess invocation.
// Either Argv (shell-free direct execution) or ShellCmd (OS shell) must be set.
type CommandSpec struct {
	Dir      string
	ShellCmd string
	Argv     []string
	Env      []string // "KEY=VAL" sets/overrides; bare "KEY" removes inherited key
}

// CommandResult captures stdout, stderr, exit code, and duration of a command execution.
type CommandResult struct {
	ExitCode   int
	Stdout     []byte
	Stderr     []byte
	DurationMs int64
}

// CommandRunner executes module verification commands. Tests may inject deterministic mocks.
type CommandRunner interface {
	Run(ctx context.Context, spec CommandSpec) (CommandResult, error)
}

// ExecCommandRunner is the production CommandRunner backed by os/exec.
type ExecCommandRunner struct{}

// Run executes spec directly (when Argv is non-empty) or via the platform shell.
func (ExecCommandRunner) Run(ctx context.Context, spec CommandSpec) (CommandResult, error) {
	var cmd *exec.Cmd
	switch {
	case len(spec.Argv) > 0:
		cmd = exec.CommandContext(ctx, spec.Argv[0], spec.Argv[1:]...)
	case strings.TrimSpace(spec.ShellCmd) != "":
		if runtime.GOOS == "windows" {
			cmd = exec.CommandContext(ctx, "cmd.exe", "/d", "/s", "/c", spec.ShellCmd)
		} else {
			cmd = exec.CommandContext(ctx, "sh", "-c", spec.ShellCmd)
		}
	default:
		return CommandResult{ExitCode: -1}, errcode.New(errcode.ErrInternal, "empty command specification")
	}

	cmd.Dir = spec.Dir
	cmd.Env = mergeProcessEnv(os.Environ(), spec.Env)
	cmd.WaitDelay = 200 * time.Millisecond

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	t0 := time.Now()
	err := cmd.Run()
	elapsed := time.Since(t0).Milliseconds()

	if err == nil {
		return CommandResult{
			ExitCode:   0,
			Stdout:     stdout.Bytes(),
			Stderr:     stderr.Bytes(),
			DurationMs: elapsed,
		}, nil
	}
	if ctx.Err() != nil {
		return CommandResult{
			ExitCode:   -1,
			Stdout:     stdout.Bytes(),
			Stderr:     stderr.Bytes(),
			DurationMs: elapsed,
		}, ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return CommandResult{
			ExitCode:   exitErr.ExitCode(),
			Stdout:     stdout.Bytes(),
			Stderr:     stderr.Bytes(),
			DurationMs: elapsed,
		}, nil
	}
	return CommandResult{
		ExitCode:   -1,
		Stdout:     stdout.Bytes(),
		Stderr:     stderr.Bytes(),
		DurationMs: elapsed,
	}, errcode.Wrap(errcode.ErrInternal, "exec verify command", err)
}

func mergeProcessEnv(base, overrides []string) []string {
	if len(overrides) == 0 {
		return append([]string(nil), base...)
	}
	normKey := func(k string) string {
		if runtime.GOOS == "windows" {
			return strings.ToUpper(k)
		}
		return k
	}
	drop := make(map[string]struct{}, len(overrides))
	var sets []string
	for _, entry := range overrides {
		if eq := strings.IndexByte(entry, '='); eq >= 0 {
			drop[normKey(entry[:eq])] = struct{}{}
			sets = append(sets, entry)
		} else if entry != "" {
			drop[normKey(entry)] = struct{}{}
		}
	}
	out := make([]string, 0, len(base)+len(sets))
	for _, kv := range base {
		if eq := strings.IndexByte(kv, '='); eq >= 0 {
			if _, ok := drop[normKey(kv[:eq])]; ok {
				continue
			}
		}
		out = append(out, kv)
	}
	return append(out, sets...)
}

// computeTopoLevels calculates full-graph topological depths across all configured modules
// so transitive ordering is preserved even when intermediate modules hit cache (D4).
func computeTopoLevels(mods map[string]config.ModuleConfig) map[string]int {
	levels := make(map[string]int, len(mods))
	visiting := make(map[string]bool, len(mods))

	var dfs func(name string) int
	dfs = func(name string) int {
		if lv, ok := levels[name]; ok {
			return lv
		}
		if visiting[name] {
			return 0
		}
		visiting[name] = true
		maxDep := -1
		for _, dep := range mods[name].DependsOn {
			if _, exists := mods[dep]; !exists {
				continue
			}
			if dl := dfs(dep); dl > maxDep {
				maxDep = dl
			}
		}
		visiting[name] = false
		lv := maxDep + 1
		levels[name] = lv
		return lv
	}

	names := make([]string, 0, len(mods))
	for name := range mods {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		dfs(name)
	}
	return levels
}

func buildWaves(pending []string, levels map[string]int) [][]string {
	if len(pending) == 0 {
		return nil
	}
	byLevel := make(map[int][]string)
	for _, m := range pending {
		lv := levels[m]
		byLevel[lv] = append(byLevel[lv], m)
	}
	lvKeys := make([]int, 0, len(byLevel))
	for lv := range byLevel {
		lvKeys = append(lvKeys, lv)
	}
	sort.Ints(lvKeys)

	waves := make([][]string, 0, len(lvKeys))
	for _, lv := range lvKeys {
		group := byLevel[lv]
		sort.Strings(group)
		waves = append(waves, group)
	}
	return waves
}

func defaultJobs(req int) int {
	if req >= 1 {
		return req
	}
	n := runtime.NumCPU()
	if n > 4 {
		return 4
	}
	if n < 1 {
		return 1
	}
	return n
}

func tailOutput(stdout, stderr []byte, maxBytes int) string {
	var combined []byte
	if len(stderr) > 0 && len(stdout) > 0 {
		combined = append(append([]byte(nil), stdout...), '\n')
		combined = append(combined, stderr...)
	} else if len(stderr) > 0 {
		combined = stderr
	} else {
		combined = stdout
	}
	s := strings.TrimSpace(string(combined))
	if maxBytes > 0 && len(s) > maxBytes {
		s = s[len(s)-maxBytes:]
	}
	return s
}

// executeWaves schedules waves sequentially; within each wave, parallel:true modules
// run in a bounded worker pool of size jobs, while parallel:false modules run strictly
// one at a time. When failFast is true, any failing module cancels in-flight peers and
// marks remaining modules via onAborted.
func executeWaves[T any](
	ctx context.Context,
	waves [][]string,
	mods map[string]config.ModuleConfig,
	jobs int,
	failFast bool,
	runFn func(context.Context, string) (T, bool),
	onAborted func(string) T,
) map[string]T {
	results := make(map[string]T)
	aborted := false

	for _, wave := range waves {
		if aborted {
			for _, name := range wave {
				results[name] = onAborted(name)
			}
			continue
		}

		var parMods, serMods []string
		for _, name := range wave {
			if mods[name].Parallel {
				parMods = append(parMods, name)
			} else {
				serMods = append(serMods, name)
			}
		}

		if len(parMods) > 0 {
			waveCtx, waveCancel := context.WithCancel(ctx)
			var waveFailed atomic.Bool
			parRes := make([]T, len(parMods))
			jobsCh := make(chan int, len(parMods))
			for i := range parMods {
				jobsCh <- i
			}
			close(jobsCh)

			wn := jobs
			if wn > len(parMods) {
				wn = len(parMods)
			}
			var wg sync.WaitGroup
			wg.Add(wn)
			for w := 0; w < wn; w++ {
				go func() {
					defer wg.Done()
					for idx := range jobsCh {
						val, failed := runFn(waveCtx, parMods[idx])
						parRes[idx] = val
						if failed {
							waveFailed.Store(true)
							if failFast {
								waveCancel()
							}
						}
					}
				}()
			}
			wg.Wait()
			waveCancel()

			for i, name := range parMods {
				results[name] = parRes[i]
			}
			if waveFailed.Load() && failFast {
				aborted = true
			}
		}

		for _, name := range serMods {
			if aborted {
				results[name] = onAborted(name)
				continue
			}
			val, failed := runFn(ctx, name)
			results[name] = val
			if failed && failFast {
				aborted = true
			}
		}
	}
	return results
}
