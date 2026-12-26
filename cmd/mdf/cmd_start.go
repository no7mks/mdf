package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/release"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/store"
	"github.com/no7mks/mdf/internal/worktree"
)

func init() {
	Register(Command{
		Name:    "start",
		Group:   "dev",
		Summary: "从基线创建独立交付分支与同级 worktree（支持 release <ver> 与 --support <M.m>）",
		Usage:   "mdf start <branch> [--from <ref> | --support <M.m>] [--issue <ref>] | mdf start release <ver> [--from <ref>] [--from-commit <ref>]",
		Run:     runStart,
	})
}

type startCLIOpts struct {
	worktree.StartOptions
	supportLine string
}

func parseStartArgs(args []string) (startCLIOpts, error) {
	var (
		opts        startCLIOpts
		seenFrom    bool
		seenIssue   bool
		seenSupport bool
		pos         []string
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--from":
			if seenFrom {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --from")
			}
			if i+1 >= len(args) {
				return opts, errcode.New(errcode.ErrInvalidUsage, "flag --from requires a <ref> argument")
			}
			i++
			opts.FromRef = args[i]
			seenFrom = true
		case strings.HasPrefix(arg, "--from="):
			if seenFrom {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --from")
			}
			opts.FromRef = strings.TrimPrefix(arg, "--from=")
			seenFrom = true
		case arg == "--support":
			if seenSupport {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --support")
			}
			if i+1 >= len(args) {
				return opts, errcode.New(errcode.ErrInvalidUsage, "flag --support requires a <M.m> argument")
			}
			i++
			opts.supportLine = args[i]
			seenSupport = true
		case strings.HasPrefix(arg, "--support="):
			if seenSupport {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --support")
			}
			opts.supportLine = strings.TrimPrefix(arg, "--support=")
			seenSupport = true
		case arg == "--issue":
			if seenIssue {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --issue")
			}
			if i+1 >= len(args) {
				return opts, errcode.New(errcode.ErrInvalidUsage, "flag --issue requires a <ref> argument")
			}
			i++
			opts.IssueRef = args[i]
			seenIssue = true
		case strings.HasPrefix(arg, "--issue="):
			if seenIssue {
				return opts, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --issue")
			}
			opts.IssueRef = strings.TrimPrefix(arg, "--issue=")
			seenIssue = true
		case strings.HasPrefix(arg, "-"):
			return opts, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for start", arg))
		default:
			pos = append(pos, arg)
		}
	}
	if len(pos) != 1 {
		return opts, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("start requires exactly 1 <branch> argument, got %d", len(pos)))
	}
	if seenFrom && seenSupport {
		return opts, errcode.New(errcode.ErrInvalidUsage, "flags --from and --support cannot be used together")
	}
	if seenFrom {
		if err := config.ValidateTargetRef(opts.FromRef); err != nil {
			return opts, err
		}
	}
	if seenSupport {
		_, _, normLine, ok := release.ParseSupportLine(opts.supportLine)
		if !ok {
			return opts, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --support line %q (expected <major>.<minor>)", opts.supportLine))
		}
		opts.supportLine = normLine
	}
	if seenIssue && strings.TrimSpace(opts.IssueRef) == "" {
		return opts, errcode.New(errcode.ErrInvalidUsage, "flag --issue must not be empty")
	}
	opts.Branch = pos[0]
	return opts, nil
}

// preflightStartSupport validates branch/worktree/slug conflicts strictly read-only BEFORE
// PlanSupportLine / EnsureSupportLine touch any support/<M.m> ref or fetch objects.
func preflightStartSupport(workDir, branch string, gitRunner gitprobe.GitRunner) (worktree.Topology, error) {
	topo, err := worktree.ResolveTopology(workDir, gitRunner)
	if err != nil {
		return worktree.Topology{}, err
	}
	chkRes, err := gitRunner.Run(topo.CommonDir, nil, "--no-optional-locks", "check-ref-format", "--branch", branch)
	if err != nil {
		return worktree.Topology{}, err
	}
	if chkRes.ExitCode != 0 {
		return worktree.Topology{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid git branch name %q", branch))
	}
	repoRoot := topo.CurrentRoot
	if repoRoot == "" {
		repoRoot = topo.MainRoot
	}
	eff, err := config.LoadEffective(repoRoot, config.Overrides{})
	if err != nil {
		return worktree.Topology{}, err
	}
	slug, err := worktree.DeriveSlug(branch)
	if err != nil {
		return worktree.Topology{}, err
	}
	if scope.ClassifyBranch(branch, false, false, "", eff.Repo) == scope.BranchPermanent || strings.EqualFold(slug, "deploy") {
		return worktree.Topology{}, errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot start protected or reserved branch/slot %q", branch))
	}
	if rRes, rErr := gitRunner.Run(topo.CommonDir, nil, "--no-optional-locks", "show-ref", "--verify", "--quiet", "refs/heads/"+branch); rErr != nil {
		return worktree.Topology{}, rErr
	} else if rRes.ExitCode == 0 {
		return worktree.Topology{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("branch %q already exists; use 'mdf to %s'", branch, branch))
	}
	wtPath := worktree.CanonicalPath(filepath.Join(topo.WorktreesDir, slug))
	if _, statErr := os.Lstat(wtPath); statErr == nil {
		return worktree.Topology{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("worktree path %q already exists", wtPath))
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return worktree.Topology{}, errcode.Wrap(errcode.ErrInternal, "stat target worktree path", statErr)
	}
	for _, wt := range topo.Worktrees {
		if worktree.CanonicalPath(wt.Path) == wtPath {
			if wt.Prunable {
				return worktree.Topology{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("stale prunable worktree record at %q; run 'git worktree prune' first", wtPath))
			}
			return worktree.Topology{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("worktree path %q is already registered", wtPath))
		}
	}
	st, err := store.Open(topo.CommonDir, slug)
	if err != nil {
		return worktree.Topology{}, err
	}
	if rawSec, secExists, corrupted, readErr := st.ReadSection("worktree"); readErr != nil {
		return worktree.Topology{}, readErr
	} else if secExists && !corrupted {
		var prev worktree.DeliveryMeta
		if json.Unmarshal(rawSec, &prev) == nil && prev.Branch != "" && prev.Branch != branch {
			if oRes, oErr := gitRunner.Run(topo.CommonDir, nil, "--no-optional-locks", "show-ref", "--verify", "--quiet", "refs/heads/"+prev.Branch); oErr == nil && oRes.ExitCode == 0 {
				return worktree.Topology{}, errcode.New(errcode.ErrWorktreeConflict, fmt.Sprintf("slug %q collides with existing branch %q", slug, prev.Branch))
			}
		}
	}
	return topo, nil
}

func runStart(ctx *Context, args []string) error {
	// Dispatch ONLY release <ver> / release/<ver> here; never intercept normal --from (origin/)support/*.
	if len(args) > 0 && (args[0] == "release" || release.IsReleaseBranch(args[0])) {
		return runStartRelease(ctx, args)
	}
	parsed, err := parseStartArgs(args)
	if err != nil {
		return err
	}
	opts := parsed.StartOptions
	opts.WorkDir = ctx.WorkDir

	if parsed.supportLine != "" {
		gitRunner := gitprobe.ExecGitRunner{}
		workDir, err := resolveWorkDir(ctx)
		if err != nil {
			return err
		}
		// 1) Read-only branch/worktree/slug conflict preflight (zero writes).
		topo, err := preflightStartSupport(workDir, opts.Branch, gitRunner)
		if err != nil {
			return err
		}
		// 2) Read-only support line topology & dirty-tree preflight (zero .git writes).
		supOpts := release.SupportLineOptions{
			RepoDir:   topo.CommonDir,
			CommonDir: topo.CommonDir,
			Line:      parsed.supportLine,
			Remote:    "origin",
			Runner:    gitRunner,
		}
		if topo.CurrentRoot != "" {
			supOpts.RepoDir = topo.CurrentRoot
		} else if topo.MainRoot != "" {
			supOpts.RepoDir = topo.MainRoot
		}
		supPlan, err := release.PlanSupportLine(supOpts)
		if err != nil {
			return err
		}
		// 3) Only after ALL preflights succeed: align/create support/<M.m>, then start worktree!
		if _, err := release.EnsureSupportLine(supOpts, supPlan); err != nil {
			return err
		}
		opts.FromRef = supPlan.Branch
	}

	res, err := worktree.Start(opts)
	if err != nil {
		return err
	}
	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "start",
		OK:            true,
		Data:          res,
	}
	if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}
