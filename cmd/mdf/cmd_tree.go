package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/workitem"
)

func init() {
	deps := workItemDeps{
		Runner: forge.OSExecRunner{},
		Git:    gitprobe.ExecGitRunner{},
		Now:    time.Now,
	}
	Register(newTreeCommand("tree", deps))
	Register(newTreeCommand("next?", deps))
}

func newTreeCommand(name string, deps workItemDeps) Command {
	summary := "渲染活跃 PRP / Bug / Jot 依赖树与就绪状态"
	if name == "next?" {
		summary = "tree 别名：渲染活跃工作项依赖树与就绪状态（zsh/POSIX 请加引号 \"next?\"）"
	}
	return Command{
		Name:    name,
		Group:   "workitem",
		Summary: summary,
		Usage:   "mdf " + name + " [--offline] [--kind <all|prp|bug|jot>] [--repo <o/r>]",
		Run: func(ctx *Context, args []string) error {
			return runTree(ctx, args, deps)
		},
	}
}

type treeCLIArgs struct {
	offline  bool
	kind     string
	repoSlug string
	repoRef  forge.RepoRef
}

func parseTreeArgs(args []string) (treeCLIArgs, error) {
	out := treeCLIArgs{kind: "all"}
	seen := make(map[string]bool)
	markOnce := func(name string) error {
		if seen[name] {
			return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("duplicate flag %s", name))
		}
		seen[name] = true
		return nil
	}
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

	for i := 0; i < len(args); i++ {
		raw := args[i]
		if !strings.HasPrefix(raw, "-") {
			return treeCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unexpected positional argument %q for tree", raw))
		}
		name, inline, hasInline := raw, "", false
		if eq := strings.IndexByte(raw, '='); eq >= 0 {
			name = raw[:eq]
			inline = raw[eq+1:]
			hasInline = true
		}
		switch name {
		case "--offline":
			if hasInline {
				return treeCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --offline does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return treeCLIArgs{}, err
			}
			out.offline = true
		case "--kind":
			if err := markOnce(name); err != nil {
				return treeCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return treeCLIArgs{}, err
			}
			val = strings.ToLower(strings.TrimSpace(val))
			switch val {
			case "all", "prp", "bug", "jot":
				out.kind = val
			default:
				return treeCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --kind %q (expected all, prp, bug, or jot)", val))
			}
		case "--repo":
			if err := markOnce(name); err != nil {
				return treeCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return treeCLIArgs{}, err
			}
			ref, err := forge.ValidateRepoSlug(val)
			if err != nil {
				return treeCLIArgs{}, err
			}
			out.repoSlug = val
			out.repoRef = ref
		default:
			return treeCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for tree", raw))
		}
	}
	return out, nil
}

func runTree(ctx *Context, args []string, deps workItemDeps) error {
	parsed, err := parseTreeArgs(args)
	if err != nil {
		return err
	}
	workDir, err := resolveWorkDir(ctx)
	if err != nil {
		return err
	}
	gitRunner := deps.Git
	if gitRunner == nil {
		gitRunner = gitprobe.ExecGitRunner{}
	}
	execRunner := deps.Runner
	if execRunner == nil {
		execRunner = forge.OSExecRunner{}
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	repo, err := gitprobe.DiscoverRepo(workDir)
	if err != nil {
		return err
	}
	if _, err := config.LoadEffective(repo.Root, config.Overrides{}); err != nil {
		return err
	}

	active := workitem.ListActiveDeliveries(repo.CommonDir)

	var cf workitem.CacheFile
	if parsed.offline {
		loaded, exists, rErr := workitem.ReadCache(repo.CommonDir)
		if rErr != nil {
			return rErr
		}
		cf = loaded
		if !exists {
			cf.SyncState = forge.SyncUnsynced
			cf.Warnings = append(cf.Warnings, "workitems-cache.json missing; run 'mdf tree' online to synchronize")
		}
	} else {
		client, repoSlug, hasForge, cErr := resolveWorkItemClient(deps, gitRunner, execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef)
		if cErr != nil {
			return cErr
		}
		if !hasForge {
			return errcode.New(errcode.ErrForgeUnavailable, "no valid GitHub remote.origin.url configured (pass --repo <owner/repo> or --offline)")
		}
		refreshed, rErr := workitem.RefreshCache(context.Background(), repo.CommonDir, repoSlug, client, nowFn)
		cf = refreshed
		if rErr != nil {
			// Fall back to degraded view: never mark unsynced/truncated items as ready.
			if len(cf.Items) == 0 {
				if cached, exists, _ := workitem.ReadCache(repo.CommonDir); exists {
					for i := range cached.Items {
						cached.Items[i].SyncState = cf.SyncState
						cached.Items[i].DependencyState = forge.DepUnknown
					}
					cf.Items = cached.Items
				}
			}
		}
	}

	treeRes := workitem.BuildTree(cf.Items, active, cf.SyncState, parsed.kind, parsed.offline, cf.Warnings)
	return writeEnvelopeJSON(ctx.Stdout, "tree", treeRes, treeRes.Warnings)
}
