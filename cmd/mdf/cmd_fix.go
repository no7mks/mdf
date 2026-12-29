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
		Usage:   "mdf fix [#<id>] [--branch <name>] [--from <ref>] [--require-test <mod>:<test>]... [--partial] [--until <stage>] [--once] [--yolo] [--pre-finish-handled] [--sudo <reason>] [--hypothesis <text>] [--repo <o/r>]",
		Run: func(ctx *Context, args []string) error {
			return runFix(ctx, args, wiDeps, prDeps)
		},
	}
}

type fixCLIArgs struct {
	itemID           string
	branch           string
	fromRef          string
	requireTests     []workitem.RegressionSpec
	partial          bool
	until            string
	once             bool
	yolo             bool
	preFinishHandled bool
	sudo             string
	sudoSpan         argSpan
	hypothesis       string
	repoSlug         string
	repoRef          forge.RepoRef
}

func parseFixArgs(args []string) (fixCLIArgs, error) {
	var out fixCLIArgs
	fc := newFlagCursor(args)
	var pos []string
	for fc.i = 0; fc.i < len(args); fc.i++ {
		raw := args[fc.i]
		if !strings.HasPrefix(raw, "-") {
			pos = append(pos, raw)
			continue
		}
		name, inline, hasInline := splitFlag(raw)
		switch name {
		case "--branch":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return fixCLIArgs{}, err
			}
			if err := config.ValidateTargetRef(val); err != nil {
				return fixCLIArgs{}, err
			}
			out.branch = val
		case "--from":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return fixCLIArgs{}, err
			}
			if err := config.ValidateTargetRef(val); err != nil {
				return fixCLIArgs{}, err
			}
			out.fromRef = val
		case "--require-test":
			sp, err := fc.requireTestFlag(inline, hasInline)
			if err != nil {
				return fixCLIArgs{}, err
			}
			out.requireTests = append(out.requireTests, sp)
		case "--partial":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return fixCLIArgs{}, err
			}
			out.partial = true
		case "--until":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return fixCLIArgs{}, err
			}
			if _, err := route.NormalizeStage(val); err != nil {
				return fixCLIArgs{}, err
			}
			out.until = val
		case "--once":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return fixCLIArgs{}, err
			}
			out.once = true
		case "--yolo":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return fixCLIArgs{}, err
			}
			out.yolo = true
		case preFinishHandledFlag:
			if err := fc.boolFlag(name, hasInline); err != nil {
				return fixCLIArgs{}, err
			}
			out.preFinishHandled = true
		case "--sudo":
			start := fc.i
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return fixCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return fixCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --sudo requires a non-empty reason")
			}
			out.sudo = strings.TrimSpace(val)
			out.sudoSpan = argSpan{set: true, start: start, end: fc.i + 1}
		case "--hypothesis":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return fixCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return fixCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --hypothesis requires a non-empty value")
			}
			out.hypothesis = strings.TrimSpace(val)
		case "--repo":
			slug, ref, err := fc.repoFlag(inline, hasInline)
			if err != nil {
				return fixCLIArgs{}, err
			}
			out.repoSlug = slug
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
	rt, err := openWorkItemCLI(ctx, wiDeps)
	if err != nil {
		return err
	}
	workDir, gitRunner, execRunner, repo, eff := rt.workDir, rt.gitRunner, rt.execRunner, rt.repo, rt.eff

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

	readHeadOID := func() string {
		if hRes, hErr := gitRunner.Run(repo.Root, nil, "--no-optional-locks", "rev-parse", "--verify", "HEAD"); hErr == nil && hRes.ExitCode == 0 {
			return strings.TrimSpace(string(hRes.Stdout))
		}
		return ""
	}

	var restoreHook *deliverRestoreHook
	if parsed.itemID == "" && curKind == scope.BranchDelivery && curSlug != "" {
		if _, hasBinding, _ := workitem.ReadDeliveryBinding(repo.CommonDir, curSlug); !hasBinding {
			if parsed.repoSlug != "" {
				if _, _, _, cErr := resolveWorkItemClient(wiDeps, gitRunner, execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef); cErr != nil {
					return cErr
				}
			}
			var (
				cachedRefHead string
				cachedRecID   string
				cachedCands   []string
			)
			lookupRef := func(rRepo gitprobe.RepoInfo, probeRes gitprobe.ProbeResult, wiClient forge.WorkItemClient) (string, []string) {
				if wiClient == nil {
					return "", nil
				}
				if cachedRefHead == probeRes.HeadOID && cachedRefHead != "" {
					return cachedRecID, cachedCands
				}
				existingMeta, _ := readDeliveryMetaForBranch(rRepo.CommonDir, probeRes.Branch)
				cachedRecID, cachedCands = recoverUniqueWorkItemRef(gitRunner, rRepo.Root, probeRes.Branch, probeRes.HeadOID, existingMeta.IssueRef, wiClient)
				cachedRefHead = probeRes.HeadOID
				return cachedRecID, cachedCands
			}
			restoreHook = &deliverRestoreHook{
				ShouldDeferFetch: func(rRepo gitprobe.RepoInfo, probeRes gitprobe.ProbeResult, wiClient forge.WorkItemClient) bool {
					// Defer ls-remote -> fetch ONLY when HEAD carries multiple candidate refs so refusal stays zero-write
					// without delaying Git-only already-merged short-circuit for single/no-ref deliveries.
					_, cands := lookupRef(rRepo, probeRes, wiClient)
					return len(cands) > 1
				},
				Run: func(rCtx context.Context, rRepo gitprobe.RepoInfo, probeRes gitprobe.ProbeResult, rSlug string, wiClient forge.WorkItemClient) (bool, []string, error) {
					if _, ok, _ := workitem.ReadDeliveryBinding(rRepo.CommonDir, rSlug); ok {
						return false, nil, nil
					}
					if wiClient != nil {
						recID, cands := lookupRef(rRepo, probeRes, wiClient)
						if len(cands) > 1 {
							return false, nil, errcode.New(workitem.ErrWorkItemBlocked, fmt.Sprintf(
								"multiple work item references found on branch %q (%s); refusing to guess — leave a single reference in HEAD commit or start an explicit branch",
								probeRes.Branch, strings.Join(cands, ", "),
							))
						}
						if recID != "" {
							item, gErr := wiClient.GetWorkItem(rCtx, recID)
							if gErr != nil {
								return false, nil, errcode.Wrap(workitem.ErrWorkItemBlocked, fmt.Sprintf("cannot verify work item %s readiness (dependency state unknown)", recID), gErr)
							}
							if err := workitem.ValidateStartReadiness(item, workitem.StartCheckOptions{
								RequireBug: true,
								Partial:    true,
							}); err != nil {
								return false, nil, err
							}
							issueSpecs, sErr := workitem.ParseBugRegressionSpecs(item.Body, nil)
							if sErr != nil {
								return false, nil, sErr
							}
							binding := workitem.DeliveryBinding{
								ItemID:          item.ID,
								Kind:            forge.KindBug,
								Title:           item.Title,
								Partial:         parsed.partial,
								RegressionSpecs: workitem.MergeRegressionSpecs(issueSpecs, parsed.requireTests),
								Degraded:        item.Degraded,
							}
							if err := workitem.WriteDeliveryBinding(rRepo.CommonDir, rSlug, binding); err != nil {
								return false, nil, err
							}
							var warns []string
							warns = append(warns, item.Warnings...)
							if item.Status == forge.StatusBacklog {
								warns = append(warns, syncWorkItemStatusBestEffort(rCtx, wiClient, item.ID, forge.StatusInProgress)...)
							}
							return true, warns, nil
						}
					}
					if parsed.partial || len(parsed.requireTests) > 0 {
						var prevBinding workitem.DeliveryBinding
						if meta, ok := readDeliveryMetaForBranch(rRepo.CommonDir, probeRes.Branch); ok {
							prevBinding.ItemID = meta.IssueRef
						}
						prevBinding.Kind = forge.KindBug
						prevBinding.Partial = parsed.partial
						prevBinding.RegressionSpecs = workitem.MergeRegressionSpecs(parsed.requireTests)
						if err := workitem.WriteDeliveryBinding(rRepo.CommonDir, rSlug, prevBinding); err != nil {
							return false, nil, err
						}
						return true, nil, nil
					}
					return false, nil, nil
				},
			}
		}
	}

	if parsed.itemID != "" {
		client, _, hasForge, cErr := resolveWorkItemClient(wiDeps, gitRunner, execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef)
		if cErr != nil {
			return cErr
		}
		if !hasForge {
			return errMissingWorkItemPlatform("mdf fix <#id>", "mdf start <branch> --issue <#id> or run 'mdf fix' on an existing delivery branch without <#id>")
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
			case !hasBinding && (!hasMeta || existingMeta.IssueRef == ""):
				// Deleted <slug>.json recovery: match fix/<id> branch or unique HEAD commit reference on custom delivery branch.
				idToken := strings.ToLower(strings.TrimPrefix(item.ID, "#"))
				curLower := strings.ToLower(curBranch)
				if strings.HasPrefix(curLower, "fix/"+idToken+"-") || curLower == "fix/"+idToken {
					inPlaceResume = true
				} else {
					recID, cands := recoverUniqueWorkItemRef(gitRunner, repo.Root, curBranch, readHeadOID(), "", client)
					switch {
					case recID == item.ID && len(cands) == 1:
						inPlaceResume = true
					case len(cands) > 1:
						containsTarget := false
						for _, c := range cands {
							if c == item.ID {
								containsTarget = true
								break
							}
						}
						if containsTarget || parsed.branch == curBranch {
							return errcode.New(workitem.ErrWorkItemBlocked, fmt.Sprintf(
								"multiple work item references found in HEAD commit on branch %q (%s); refusing to guess for %s",
								curBranch, strings.Join(cands, ", "), item.ID,
							))
						}
					}
				}
			}
		}

		if inPlaceResume {
			// Validate item is still an open [Bug] with known non-blocked dependencies (allow InProgress/InReview on own branch)
			// before parsing Regression: specs so readiness errors take precedence.
			if err := workitem.ValidateStartReadiness(item, workitem.StartCheckOptions{
				RequireBug: true,
				Partial:    true,
			}); err != nil {
				return err
			}
			issueSpecs, sErr := workitem.ParseBugRegressionSpecs(item.Body, nil)
			if sErr != nil {
				return sErr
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
			issueSpecs, sErr := workitem.ParseBugRegressionSpecs(item.Body, nil)
			if sErr != nil {
				return sErr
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
			if postStartHint, psWarns := worktree.BuildPostStartHint(startRes); postStartHint != nil {
				extraWarnings = append(extraWarnings, psWarns...)
				fArgs := rebuildArgsStrippingSpan("fix", args, parsed.sudoSpan, true, "")
				hint, fCmd := attachFollowupToHint(postStartHint, fArgs)
				return writeEnvelopeWithHint(ctx.Stdout, "fix", fixPostStartOutput{
					Status:          "awaiting_agent",
					Worktree:        startRes,
					FollowupArgs:    fArgs,
					FollowupCommand: fCmd,
				}, hint, mergeUniqueWarnings(extraWarnings))
			}
			deliverWorkDir = startRes.WorktreePath
		}
	} else {
		if curKind != scope.BranchDelivery || curSlug == "" {
			return errcode.New(errcode.ErrInvalidUsage, "mdf fix requires <#id> when not on an active delivery branch")
		}
		if restoreHook == nil && (parsed.partial || len(parsed.requireTests) > 0) {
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
	if parsed.preFinishHandled {
		deliverArgs = append(deliverArgs, preFinishHandledFlag)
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
	return runDeliverWithContextHook(deliverCtx, deliverArgs, false, prDeps, extraWarnings, restoreHook)
}
