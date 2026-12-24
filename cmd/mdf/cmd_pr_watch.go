package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/forge/github"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/pr"
)

type prWatchDeps struct {
	Runner forge.ExecRunner
	Git    gitprobe.GitRunner
	Clock  pr.Clock
}

func init() {
	Register(newPRCommand(prWatchDeps{
		Runner: forge.OSExecRunner{},
		Git:    gitprobe.ExecGitRunner{},
		Clock:  pr.RealClock{},
	}))
}

func newPRCommand(deps prWatchDeps) Command {
	return Command{
		Name:    "pr",
		Group:   "delivery",
		Summary: "以只读轮询方式盯盘 GitHub Pull Request 状态与评论",
		Usage:   "mdf pr watch [--pr <num>] [--repo <owner/repo>] [--head <40-hex-sha>] [--origin-run <id>]... [--known-run <id:attempt>]... [--seen-comment <version>]... [--timeout <dur>] [--interval <dur>] [--allow-skipped] [--wait-merge] [--require-checks]",
		Run: func(ctx *Context, args []string) error {
			return runPR(ctx, args, deps)
		},
	}
}

type prWatchArgs struct {
	prNumber      int
	repoSlug      string
	repoRef       forge.RepoRef
	headSHA       string
	originRuns    []int64
	knownRuns     []pr.KnownRun
	seenComments  []string
	timeout       time.Duration
	interval      time.Duration
	allowSkipped  bool
	waitMerge     bool
	requireChecks bool
}

func parsePRWatchArgs(args []string) (prWatchArgs, error) {
	if len(args) == 0 {
		return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, "pr requires a subcommand (supported: watch)")
	}
	if args[0] != "watch" {
		return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown pr subcommand %q (supported: watch)", args[0]))
	}

	var out prWatchArgs
	seen := make(map[string]bool)
	nextVal := func(name string, i *int, inline string, hasInline bool) (string, error) {
		if hasInline {
			return inline, nil
		}
		if *i+1 >= len(args) {
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag %s requires a value", name))
		}
		*i++
		return args[*i], nil
	}
	markOnce := func(name string) error {
		if seen[name] {
			return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("duplicate flag %s", name))
		}
		seen[name] = true
		return nil
	}

	for i := 1; i < len(args); i++ {
		raw := args[i]
		if !strings.HasPrefix(raw, "-") {
			return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unexpected positional argument %q for pr watch", raw))
		}
		name, inline, hasInline := raw, "", false
		if eq := strings.IndexByte(raw, '='); eq >= 0 {
			name = raw[:eq]
			inline = raw[eq+1:]
			hasInline = true
		}

		switch name {
		case "--pr":
			if err := markOnce(name); err != nil {
				return prWatchArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prWatchArgs{}, err
			}
			n, err := strconv.Atoi(val)
			if err != nil || n <= 0 {
				return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --pr value %q (must be positive integer)", val))
			}
			out.prNumber = n
		case "--repo":
			if err := markOnce(name); err != nil {
				return prWatchArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prWatchArgs{}, err
			}
			ref, err := forge.ValidateRepoSlug(val)
			if err != nil {
				return prWatchArgs{}, err
			}
			out.repoSlug = val
			out.repoRef = ref
		case "--head":
			if err := markOnce(name); err != nil {
				return prWatchArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prWatchArgs{}, err
			}
			if !forge.IsValidSHA40(val) {
				return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --head SHA %q (expected 40 lowercase hex chars)", val))
			}
			out.headSHA = val
		case "--timeout":
			if err := markOnce(name); err != nil {
				return prWatchArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prWatchArgs{}, err
			}
			d, err := time.ParseDuration(val)
			if err != nil || d <= 0 {
				return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --timeout duration %q (must be > 0)", val))
			}
			out.timeout = d
		case "--interval":
			if err := markOnce(name); err != nil {
				return prWatchArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prWatchArgs{}, err
			}
			d, err := time.ParseDuration(val)
			if err != nil || d <= 0 {
				return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --interval duration %q (must be > 0)", val))
			}
			out.interval = d
		case "--origin-run":
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prWatchArgs{}, err
			}
			id, err := strconv.ParseInt(val, 10, 64)
			if err != nil || id <= 0 {
				return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --origin-run id %q (must be positive integer)", val))
			}
			out.originRuns = append(out.originRuns, id)
		case "--known-run":
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prWatchArgs{}, err
			}
			kr, err := parseKnownRun(val)
			if err != nil {
				return prWatchArgs{}, err
			}
			out.knownRuns = append(out.knownRuns, kr)
		case "--seen-comment":
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prWatchArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --seen-comment must not be empty")
			}
			out.seenComments = append(out.seenComments, val)
		case "--allow-skipped":
			if hasInline {
				return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --allow-skipped does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return prWatchArgs{}, err
			}
			out.allowSkipped = true
		case "--wait-merge":
			if hasInline {
				return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --wait-merge does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return prWatchArgs{}, err
			}
			out.waitMerge = true
		case "--require-checks":
			if hasInline {
				return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --require-checks does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return prWatchArgs{}, err
			}
			out.requireChecks = true
		default:
			return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for pr watch", raw))
		}
	}
	return out, nil
}

func parseKnownRun(raw string) (pr.KnownRun, error) {
	parts := strings.Split(raw, ":")
	if len(parts) != 2 {
		return pr.KnownRun{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --known-run %q (expected <run_id>:<attempt>)", raw))
	}
	id, err1 := strconv.ParseInt(parts[0], 10, 64)
	att, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || id <= 0 || att <= 0 {
		return pr.KnownRun{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --known-run %q (expected positive <run_id>:<attempt>)", raw))
	}
	return pr.KnownRun{RunID: id, Attempt: att}, nil
}

func runPR(ctx *Context, args []string, deps prWatchDeps) error {
	parsed, err := parsePRWatchArgs(args)
	if err != nil {
		return err
	}

	workDir := ctx.WorkDir
	if workDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return errcode.Wrap(errcode.ErrInternal, "get working directory", err)
		}
		workDir = wd
	}

	gitRunner := deps.Git
	if gitRunner == nil {
		gitRunner = gitprobe.ExecGitRunner{}
	}
	execRunner := deps.Runner
	if execRunner == nil {
		execRunner = forge.OSExecRunner{}
	}
	clock := deps.Clock
	if clock == nil {
		clock = pr.RealClock{}
	}

	repoRef := parsed.repoRef

	branch := ""
	repoInfo, discoverErr := gitprobe.DiscoverRepo(workDir)
	if discoverErr == nil {
		if _, err := config.LoadEffective(repoInfo.Root, config.Overrides{}); err != nil {
			return err
		}
		if parsed.repoSlug == "" {
			res, gErr := gitRunner.Run(repoInfo.Root, nil, "--no-optional-locks", "config", "--get", "remote.origin.url")
			if gErr != nil {
				return errcode.Wrap(errcode.ErrForgeUnavailable, "failed to run git for remote.origin.url", gErr)
			}
			parsedRef, ok := forge.ParseGitHubRemote(string(res.Stdout))
			if res.ExitCode != 0 || !ok {
				return errcode.New(errcode.ErrForgeUnavailable, "no valid GitHub remote.origin.url configured (pass --repo <owner/repo>)")
			}
			repoRef = parsedRef
		}
		if parsed.prNumber == 0 {
			res, gErr := gitRunner.Run(repoInfo.Root, nil, "--no-optional-locks", "symbolic-ref", "--quiet", "--short", "HEAD")
			if gErr != nil {
				return errcode.Wrap(errcode.ErrForgeUnavailable, "failed to run git for current branch", gErr)
			}
			branch = strings.TrimSpace(string(res.Stdout))
			if res.ExitCode != 0 || branch == "" {
				return errcode.New(errcode.ErrInvalidUsage, "detached HEAD: pass --pr <num> explicitly")
			}
		}
	} else {
		if parsed.repoSlug == "" || parsed.prNumber == 0 {
			return discoverErr
		}
		if _, err := config.LoadUserConfig(); err != nil {
			return err
		}
	}

	client := &github.Client{
		Repo:    repoRef,
		Runner:  execRunner,
		WorkDir: workDir,
	}

	res, err := pr.Watch(context.Background(), client, pr.WatchOptions{
		PRNumber:      parsed.prNumber,
		Branch:        branch,
		ExpectedHead:  parsed.headSHA,
		OriginRunIDs:  parsed.originRuns,
		KnownRuns:     parsed.knownRuns,
		SeenComments:  parsed.seenComments,
		Timeout:       parsed.timeout,
		InitialDelay:  parsed.interval,
		AllowSkipped:  parsed.allowSkipped,
		WaitMerge:     parsed.waitMerge,
		RequireChecks: parsed.requireChecks,
		Clock:         clock,
	})
	if err != nil {
		return err
	}

	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "pr watch",
		OK:            true,
		Data:          res,
	}
	if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}
