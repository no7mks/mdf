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
	"github.com/no7mks/mdf/internal/pr"
	"github.com/no7mks/mdf/internal/route"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/workitem"
	"github.com/no7mks/mdf/internal/worktree"
)

func init() {
	Register(newFixCommand(workItemDeps{
		Runner: forge.OSExecRunner{},
		Git:    gitprobe.ExecGitRunner{},
		Now:    time.Now,
	}, prWatchDeps{
		Runner: forge.OSExecRunner{},
		Git:    gitprobe.ExecGitRunner{},
		Clock:  pr.RealClock{},
	}))
}

func newFixCommand(wiDeps workItemDeps, prDeps prWatchDeps) Command {
	return Command{
		Name:    "fix",
		Group:   "delivery",
		Summary: "面向 Bug 工作项的一站式修复入口（校验 [Bug] 与阻塞、建树/补齐绑定并委托 deliver 推进）",
		Usage:   "mdf fix [#<id>] [--branch <name>] [--from <ref>] [--require-test <mod>:<test>]... [--partial] [--until <stage>] [--once] [--yolo] [--sudo <reason>] [--hypothesis <text>] [--repo <o/r>]",
		Run: func(ctx *Context, args []string) error {
			return runFix(ctx, args, wiDeps, prDeps)
		},
	}
}

type fixCLIArgs struct {
	itemID       string
	branch       string
	fromRef      string
	requireTests []workitem.RegressionSpec
	partial      bool
	until        string
	once         bool
	yolo         bool
	sudo         string
	hypothesis   string
	repoSlug     string
	repoRef      forge.RepoRef
}

func parseFixArgs(args []string) (fixCLIArgs, error) {
	var out fixCLIArgs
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

	var pos []string
	for i := 0; i < len(args); i++ {
		raw := args[i]
		if !strings.HasPrefix(raw, "-") {
			pos = append(pos, raw)
			continue
		}
		name, inline, hasInline := raw, "", false
		if eq := strings.IndexByte(raw, '='); eq >= 0 {
			name = raw[:eq]
			inline = raw[eq+1:]
			hasInline = true
		}
		switch name {
		case "--branch":
			if err := markOnce(name); err != nil {
				return fixCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return fixCLIArgs{}, err
			}
			if err := config.ValidateTargetRef(val); err != nil {
				return fixCLIArgs{}, err
			}
			out.branch = val
		case "--from":
			if err := markOnce(name); err != nil {
				return fixCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return fixCLIArgs{}, err
			}
			if err := config.ValidateTargetRef(val); err != nil {
				return fixCLIArgs{}, err
			}
			out.fromRef = val
		case "--require-test":
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return fixCLIArgs{}, err
			}
			sp, err := workitem.ParseSingleRegressionSpec(val)
			if err != nil {
				return fixCLIArgs{}, err
			}
			out.requireTests = append(out.requireTests, sp)
		case "--partial":
			if hasInline {
				return fixCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --partial does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return fixCLIArgs{}, err
			}
			out.partial = true
		case "--until":
			if err := markOnce(name); err != nil {
				return fixCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return fixCLIArgs{}, err
			}
			if _, err := route.NormalizeStage(val); err != nil {
				return fixCLIArgs{}, err
			}
			out.until = val
		case "--once":
			if hasInline {
				return fixCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --once does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return fixCLIArgs{}, err
			}
			out.once = true
		case "--yolo":
			if hasInline {
				return fixCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --yolo does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return fixCLIArgs{}, err
			}
			out.yolo = true
		case "--sudo":
			if err := markOnce(name); err != nil {
				return fixCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return fixCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return fixCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --sudo requires a non-empty reason")
			}
			out.sudo = strings.TrimSpace(val)
		case "--hypothesis":
			if err := markOnce(name); err != nil {
				return fixCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return fixCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return fixCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --hypothesis requires a non-empty value")
			}
			out.hypothesis = strings.TrimSpace(val)
		case "--repo":
			if err := markOnce(name); err != nil {
				return fixCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return fixCLIArgs{}, err
			}
			ref, err := forge.ValidateRepoSlug(val)
			if err != nil {
				return fixCLIArgs{}, err
			}
			out.repoSlug = val
			out.repoRef = ref
		default:
			return fixCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for fix", raw))
		}
	}

	if len(pos) > 1 {
		return fixCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("fix accepts at most 1 <#id> positional argument, got %d", len(pos)))
	}
	if len(pos) == 1 {
		normID, err := workitem.NormalizeRef(pos[0])
		if err != nil {
			return fixCLIArgs{}, err
		}
		out.itemID = normID
	}
	return out, nil
}

func runFix(ctx *Context, args []string, wiDeps workItemDeps, prDeps prWatchDeps) error {
	parsed, err := parseFixArgs(args)
	if err != nil {
		return err
	}
	workDir, err := resolveWorkDir(ctx)
	if err != nil {
		return err
	}
	gitRunner := wiDeps.Git
	if gitRunner == nil {
		gitRunner = gitprobe.ExecGitRunner{}
	}
	execRunner := wiDeps.Runner
	if execRunner == nil {
		execRunner = forge.OSExecRunner{}
	}

	repo, err := gitprobe.DiscoverRepo(workDir)
	if err != nil {
		return err
	}
	eff, err := config.LoadEffective(repo.Root, config.Overrides{})
	if err != nil {
		return err
	}

	// Detect current branch to distinguish starting a new fix worktree vs resuming/restoring in place.
	curBranch := ""
	if bRes, bErr := gitRunner.Run(repo.Root, nil, "--no-optional-locks", "symbolic-ref", "--quiet", "--short", "HEAD"); bErr == nil && bRes.ExitCode == 0 {
		curBranch = strings.TrimSpace(string(bRes.Stdout))
	}
	curKind := scope.ClassifyBranch(curBranch, curBranch == "", false, repo.Root, eff.Repo)
	curSlug := deriveDeliverySlug(curBranch)

	deliverWorkDir := workDir
	var extraWarnings []string
	bg := context.Background()

	if parsed.itemID != "" {
		client, _, hasForge, cErr := resolveWorkItemClient(wiDeps, gitRunner, execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef)
		if cErr != nil {
			return cErr
		}
		if !hasForge {
			return errcode.New(errcode.ErrForgeUnavailable, "mdf fix <#id> requires a GitHub remote.origin.url or --repo <owner/repo>")
		}

		item, gErr := client.GetWorkItem(bg, parsed.itemID)
		if gErr != nil {
			// When a Forge remote is configured, auth/offline/truncated dependency errors must block with ERR_WORKITEM_BLOCKED.
			return errcode.Wrap(workitem.ErrWorkItemBlocked, fmt.Sprintf("cannot verify work item %s readiness (dependency state unknown)", parsed.itemID), gErr)
		}
		extraWarnings = append(extraWarnings, item.Warnings...)

		// Check if we are already on the delivery branch for this bug (e.g. resuming or restoring deleted <slug>.json).
		inPlaceResume := false
		if curKind == scope.BranchDelivery && curSlug != "" && (parsed.branch == "" || parsed.branch == curBranch) {
			existingBinding, hasBinding, _ := workitem.ReadDeliveryBinding(repo.CommonDir, curSlug)
			existingMeta, hasMeta := readDeliveryMetaForBranch(repo.CommonDir, curBranch)
			switch {
			case hasBinding && existingBinding.ItemID == item.ID:
				inPlaceResume = true
			case hasMeta && existingMeta.IssueRef == item.ID:
				inPlaceResume = true
			case !hasBinding && !hasMeta:
				// Deleted <slug>.json recovery: match fix/<num>-* or current delivery branch when restoring in place.
				idNum := strings.TrimPrefix(item.ID, "#")
				if strings.HasPrefix(curBranch, "fix/"+idNum+"-") || curBranch == "fix/"+idNum {
					inPlaceResume = true
				}
			}
		}

		issueSpecs, sErr := workitem.ParseBugRegressionSpecs(item.Body, nil)
		if sErr != nil {
			return sErr
		}

		if inPlaceResume {
			// Validate item is still an open [Bug] with known non-blocked dependencies (allow InProgress/InReview on own branch).
			if err := workitem.ValidateStartReadiness(item, workitem.StartCheckOptions{
				RequireBug: true,
				Partial:    true,
			}); err != nil {
				return err
			}
			prevBinding, _, _ := workitem.ReadDeliveryBinding(repo.CommonDir, curSlug)
			mergedSpecs := workitem.MergeRegressionSpecs(prevBinding.RegressionSpecs, issueSpecs, parsed.requireTests)
			binding := workitem.DeliveryBinding{
				ItemID:          item.ID,
				Kind:            forge.KindBug,
				Title:           item.Title,
				Partial:         prevBinding.Partial || parsed.partial,
				RegressionSpecs: mergedSpecs,
				Degraded:        item.Degraded,
			}
			if err := workitem.WriteDeliveryBinding(repo.CommonDir, curSlug, binding); err != nil {
				return err
			}
			if item.Status == forge.StatusBacklog {
				extraWarnings = append(extraWarnings, syncWorkItemStatusBestEffort(bg, client, item.ID, forge.StatusInProgress)...)
			}
		} else {
			active := workitem.ListActiveDeliveries(repo.CommonDir)
			if err := workitem.ValidateStartReadiness(item, workitem.StartCheckOptions{
				RequireBug:   true,
				Partial:      parsed.partial,
				ActiveBranch: active[item.ID],
			}); err != nil {
				return err
			}
			branchName := parsed.branch
			if branchName == "" {
				branchName = workitem.SuggestBranchName("fix", item)
			}
			startRes, sErr := worktree.Start(worktree.StartOptions{
				WorkDir:  workDir,
				Branch:   branchName,
				FromRef:  parsed.fromRef,
				IssueRef: item.ID,
				Runner:   gitRunner,
			})
			if sErr != nil {
				return sErr
			}
			mergedSpecs := workitem.MergeRegressionSpecs(issueSpecs, parsed.requireTests)
			binding := workitem.DeliveryBinding{
				ItemID:          item.ID,
				Kind:            forge.KindBug,
				Title:           item.Title,
				Partial:         parsed.partial,
				RegressionSpecs: mergedSpecs,
				Degraded:        item.Degraded,
			}
			if err := workitem.WriteDeliveryBinding(startRes.CommonDir, startRes.Slug, binding); err != nil {
				return err
			}
			extraWarnings = append(extraWarnings, syncWorkItemStatusBestEffort(bg, client, item.ID, forge.StatusInProgress)...)
			deliverWorkDir = startRes.WorktreePath
		}
	} else {
		if curKind != scope.BranchDelivery || curSlug == "" {
			return errcode.New(errcode.ErrInvalidUsage, "mdf fix requires <#id> when not on an active delivery branch")
		}
		if parsed.partial || len(parsed.requireTests) > 0 {
			prevBinding, _, _ := workitem.ReadDeliveryBinding(repo.CommonDir, curSlug)
			if prevBinding.ItemID == "" {
				if meta, ok := readDeliveryMetaForBranch(repo.CommonDir, curBranch); ok {
					prevBinding.ItemID = meta.IssueRef
				}
			}
			if prevBinding.Kind == "" {
				prevBinding.Kind = forge.KindBug
			}
			prevBinding.Partial = prevBinding.Partial || parsed.partial
			prevBinding.RegressionSpecs = workitem.MergeRegressionSpecs(prevBinding.RegressionSpecs, parsed.requireTests)
			if err := workitem.WriteDeliveryBinding(repo.CommonDir, curSlug, prevBinding); err != nil {
				return err
			}
		}
	}

	var deliverArgs []string
	if parsed.once {
		deliverArgs = append(deliverArgs, "--once")
	}
	if parsed.until != "" {
		deliverArgs = append(deliverArgs, "--until", parsed.until)
	}
	if parsed.yolo {
		deliverArgs = append(deliverArgs, "--yolo")
	}
	if parsed.sudo != "" {
		deliverArgs = append(deliverArgs, "--sudo", parsed.sudo)
	}
	if parsed.hypothesis != "" {
		deliverArgs = append(deliverArgs, "--hypothesis", parsed.hypothesis)
	}
	if parsed.repoSlug != "" {
		deliverArgs = append(deliverArgs, "--repo", parsed.repoSlug)
	}

	deliverCtx := &Context{
		Stdout:   ctx.Stdout,
		Stderr:   ctx.Stderr,
		WorkDir:  deliverWorkDir,
		Registry: ctx.Registry,
	}
	return runDeliverWithContext(deliverCtx, deliverArgs, false, prDeps, extraWarnings)
}
