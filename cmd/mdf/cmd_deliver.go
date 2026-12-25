package main

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/no7mks/mdf/internal/check"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/fact"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/pr"
	"github.com/no7mks/mdf/internal/route"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/verify"
)

func init() {
	Register(newDeliverCommand(prWatchDeps{
		Runner: forge.OSExecRunner{},
		Git:    gitprobe.ExecGitRunner{},
		Clock:  pr.RealClock{},
	}))
}

func newDeliverCommand(deps prWatchDeps) Command {
	return Command{
		Name:    "deliver",
		Group:   "delivery",
		Summary: "按唯一路由表推进普通交付流（支持 --once / --until / --yolo / --sudo / --hypothesis）",
		Usage:   "mdf deliver [--once] [--until <stage>] [--against <ref>] [--yolo] [--sudo <reason>] [--hypothesis <text>]",
		Run: func(ctx *Context, args []string) error {
			return runDeliver(ctx, args, false, deps)
		},
	}
}

type deliverCLIArgs struct {
	once       bool
	until      route.Stage
	against    string
	yolo       bool
	sudo       string
	hypothesis string
}

func parseDeliverArgs(args []string, forceOnce bool) (deliverCLIArgs, error) {
	out := deliverCLIArgs{once: forceOnce}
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

	cmdName := "deliver"
	if forceOnce {
		cmdName = "next"
	}

	for i := 0; i < len(args); i++ {
		raw := args[i]
		if !strings.HasPrefix(raw, "-") {
			return deliverCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unexpected positional argument %q for %s", raw, cmdName))
		}
		name, inline, hasInline := raw, "", false
		if eq := strings.IndexByte(raw, '='); eq >= 0 {
			name = raw[:eq]
			inline = raw[eq+1:]
			hasInline = true
		}

		switch name {
		case "--once":
			if forceOnce {
				return deliverCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "unknown flag \"--once\" for next")
			}
			if hasInline {
				return deliverCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --once does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return deliverCLIArgs{}, err
			}
			out.once = true
		case "--until":
			if forceOnce {
				return deliverCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "unknown flag \"--until\" for next")
			}
			if err := markOnce(name); err != nil {
				return deliverCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return deliverCLIArgs{}, err
			}
			st, err := route.NormalizeStage(val)
			if err != nil {
				return deliverCLIArgs{}, err
			}
			out.until = st
		case "--against":
			if err := markOnce(name); err != nil {
				return deliverCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return deliverCLIArgs{}, err
			}
			if err := config.ValidateTargetRef(val); err != nil {
				return deliverCLIArgs{}, err
			}
			out.against = val
		case "--yolo":
			if hasInline {
				return deliverCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --yolo does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return deliverCLIArgs{}, err
			}
			out.yolo = true
		case "--sudo":
			if err := markOnce(name); err != nil {
				return deliverCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return deliverCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return deliverCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --sudo requires a non-empty reason")
			}
			out.sudo = strings.TrimSpace(val)
		case "--hypothesis":
			if err := markOnce(name); err != nil {
				return deliverCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return deliverCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return deliverCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --hypothesis requires a non-empty value")
			}
			out.hypothesis = strings.TrimSpace(val)
		default:
			return deliverCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for %s", raw, cmdName))
		}
	}
	return out, nil
}

type deliverOutput struct {
	Status        string            `json:"status"` // "advanced", "awaiting_agent", "awaiting_commit", "awaiting_confirmation", "stopped_until", "skipped", "merged", "submitted"
	StepsExecuted []string          `json:"steps_executed,omitempty"`
	SkippedStage  route.Stage       `json:"skipped_stage,omitempty"`
	Skip          *route.SkipRecord `json:"skip,omitempty"`
	Verify        *verify.Report    `json:"verify,omitempty"`
	Merge         *pr.MergeResult   `json:"merge,omitempty"`
	Submit        *pr.SubmitResult  `json:"submit,omitempty"`
	Route         route.Plan        `json:"route"`
}

func runDeliver(ctx *Context, args []string, forceOnce bool, deps prWatchDeps) error {
	parsed, err := parseDeliverArgs(args, forceOnce)
	if err != nil {
		return err
	}
	cmdName := "deliver"
	if forceOnce {
		cmdName = "next"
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
	clock := deps.Clock
	if clock == nil {
		clock = pr.RealClock{}
	}

	repo, err := gitprobe.DiscoverRepo(workDir)
	if err != nil {
		return err
	}

	targetOverride := parsed.against
	if targetOverride == "" {
		targetOverride = prefetchDeliveryTargetRef(repo)
	}
	eff, err := config.LoadEffective(repo.Root, config.Overrides{TargetRef: targetOverride})
	if err != nil {
		return err
	}

	effectiveYolo := parsed.yolo || eff.User.Interaction.ConfirmMode == "yolo"
	pendingSudo := parsed.sudo
	bg := context.Background()

	var (
		stepsExecuted []string
		lastVerify    *verify.Report
	)

	evalOnce := func() (gitprobe.ProbeResult, scope.Projection, route.Plan, string, error) {
		probeRes, pErr := gitprobe.Probe(repo, gitprobe.Options{
			TargetRef:       eff.TargetRef,
			ManagedPrefixes: scope.ManagedPrefixes(eff.Repo),
			HistoryPaths:    []string{".mdf/config.yaml"},
			Runner:          gitRunner,
		})
		if pErr != nil {
			return gitprobe.ProbeResult{}, scope.Projection{}, route.Plan{}, "", pErr
		}
		baseCfgBytes, baseCfgExists := probeRes.HistoryBlobs["B:.mdf/config.yaml"]
		headCfgBytes, headCfgExists := probeRes.HistoryBlobs["H:.mdf/config.yaml"]
		proj := scope.Project(scope.ProjectInput{
			RepoRoot:         repo.Root,
			Config:           eff.Repo,
			BaseConfigBytes:  baseCfgBytes,
			BaseConfigExists: baseCfgExists,
			HeadConfigBytes:  headCfgBytes,
			HeadConfigExists: headCfgExists,
			Probe:            probeRes,
		})
		if proj.BranchKind != scope.BranchDelivery {
			return gitprobe.ProbeResult{}, scope.Projection{}, route.Plan{}, "", errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot run mdf %s on %s branch %q", cmdName, proj.BranchKind, probeRes.Branch))
		}
		slug := deriveDeliverySlug(probeRes.Branch)
		loader := fact.NewBlobLoader(repo.Root, probeRes, gitRunner)
		plan, rErr := route.Evaluate(bg, route.Input{
			Mode:            route.ModeAdvance,
			Repo:            repo,
			EffectiveConfig: eff,
			Probe:           probeRes,
			Projection:      proj,
			DeliverySlug:    slug,
			Until:           parsed.until,
			GitRunner:       gitRunner,
			Loader:          loader,
		})
		return probeRes, proj, plan, slug, rErr
	}

	writeDeliver := func(status string, plan route.Plan, out deliverOutput) error {
		out.Status = status
		out.StepsExecuted = stepsExecuted
		out.Verify = lastVerify
		out.Route = plan
		env := dispatch.Envelope{
			SchemaVersion: dispatch.SchemaVersion,
			Command:       cmdName,
			OK:            true,
			Data:          out,
			DispatchHint:  plan.DispatchHint,
			Warnings:      plan.Warnings,
		}
		if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
			return errcode.Wrap(errcode.ErrInternal, "write json output", err)
		}
		return nil
	}

	// Bounded deterministic advancement loop (at most 8 transitions in a single CLI invocation).
	for iter := 0; iter < 8; iter++ {
		probeRes, _, plan, slug, err := evalOnce()
		if err != nil {
			return err
		}

		if plan.StoppedUntil {
			return writeDeliver("stopped_until", plan, deliverOutput{})
		}

		// Handle single-stage !sudo skip (N4: consumes pendingSudo strictly once for current stage).
		if pendingSudo != "" {
			var skipDigest string
			switch plan.NextStage {
			case route.StageVerify:
				skipDigest = plan.Verify.Digest
			case route.StageCodeReview:
				skipDigest = plan.CodeReview.Digest
			case route.StageFact:
				skipDigest = plan.Fact.Digest
			case route.StageCheck:
				if plan.BlockReason == "check_failed" {
					skipDigest = probeRes.HeadOID
				}
			}
			if skipDigest != "" {
				skippedStage := plan.NextStage
				rec, sErr := route.RecordSkip(repo.CommonDir, slug, skippedStage, skipDigest, pendingSudo, nil)
				if sErr != nil {
					return sErr
				}
				pendingSudo = ""
				stepsExecuted = append(stepsExecuted, fmt.Sprintf("skip:%s", skippedStage))
				_, _, nextPlan, _, rErr := evalOnce()
				if rErr != nil {
					return rErr
				}
				if parsed.once || nextPlan.StoppedUntil {
					st := "skipped"
					if nextPlan.StoppedUntil {
						st = "stopped_until"
					}
					return writeDeliver(st, nextPlan, deliverOutput{
						SkippedStage: skippedStage,
						Skip:         &rec,
					})
				}
				continue
			}
			pendingSudo = ""
		}

		switch plan.NextStage {
		case route.StageImplement, route.StageCodeReview, route.StageFact:
			// Passive IoC: never invoke external Agent CLIs; --yolo NEVER bypasses LLM gates (N11).
			return writeDeliver("awaiting_agent", plan, deliverOutput{})

		case route.StageVerify:
			cand := verify.CandidateWorktree
			if plan.Candidate == "head" {
				cand = verify.CandidateHead
			}
			vRep, vErr := verify.Run(bg, verify.Options{
				Repo:            repo,
				EffectiveConfig: eff,
				Probe:           probeRes,
				Candidate:       cand,
				GitRunner:       gitRunner,
			})
			lastVerify = &vRep
			if vErr != nil {
				failCount, sig, excl := summarizeVerifyFailure(vRep, vErr)
				if _, stallErr := route.RecordFailure(repo.CommonDir, slug, route.FailureObservation{
					Stage:            route.StageVerify,
					InputDigest:      plan.Verify.Digest,
					FailureSignature: sig,
					Hypothesis:       parsed.hypothesis,
					FailureCount:     failCount,
					ExcludedPath:     excl,
				}, nil); stallErr != nil {
					return stallErr
				}
				return vErr
			}
			_ = route.ResetStall(repo.CommonDir, slug)
			stepsExecuted = append(stepsExecuted, "verify")
			if parsed.once {
				_, _, nextPlan, _, rErr := evalOnce()
				if rErr != nil {
					return rErr
				}
				return writeDeliver("advanced", nextPlan, deliverOutput{})
			}

		case route.StageCheck:
			if plan.BlockReason == "empty_delivery_commits" || plan.NextAction == "commit_verified_changes" {
				return writeDeliver("awaiting_commit", plan, deliverOutput{})
			}
			if plan.BlockReason == "check_failed" {
				sig := summarizeCheckFailure(plan.CheckFindings)
				if _, stallErr := route.RecordFailure(repo.CommonDir, slug, route.FailureObservation{
					Stage:            route.StageCheck,
					InputDigest:      probeRes.HeadOID,
					FailureSignature: sig,
					Hypothesis:       parsed.hypothesis,
					FailureCount:     len(plan.CheckFindings),
				}, nil); stallErr != nil {
					return stallErr
				}
				return gateHBlockError(plan)
			}
			return writeDeliver("awaiting_commit", plan, deliverOutput{})

		case route.StageMerge:
			if !effectiveYolo {
				return writeDeliver("awaiting_confirmation", plan, deliverOutput{})
			}
			meta, _ := readDeliveryMetaForBranch(repo.CommonDir, probeRes.Branch)
			mRes, mErr := pr.Merge(bg, pr.MergeOptions{
				WorkDir:      repo.Root,
				MergeMode:    "local",
				Branch:       probeRes.Branch,
				TargetRef:    eff.TargetRef,
				LocalHeadOID: probeRes.HeadOID,
				InitialBase:  meta.BaseOID,
				IsShallow:    repo.IsShallow,
				Exec:         execRunner,
			})
			if mErr != nil {
				return mErr
			}
			_ = route.ResetStall(repo.CommonDir, slug)
			stepsExecuted = append(stepsExecuted, "merge")
			plan.NextStage = route.StageCloseOut
			plan.NextAction = "close_out"
			return writeDeliver("merged", plan, deliverOutput{Merge: &mRes})

		case route.StagePR:
			if !effectiveYolo {
				return writeDeliver("awaiting_confirmation", plan, deliverOutput{})
			}
			client, cErr := resolvePRClient(deps, gitRunner, execRunner, repo.Root, workDir, "", forge.RepoRef{})
			if cErr != nil {
				return cErr
			}
			meta, _ := readDeliveryMetaForBranch(repo.CommonDir, probeRes.Branch)
			subRes, sErr := pr.Submit(bg, client, pr.SubmitOptions{
				WorkDir:      repo.Root,
				Remote:       "origin",
				Branch:       probeRes.Branch,
				Base:         eff.TargetRef,
				LocalHeadOID: probeRes.HeadOID,
				InitialBase:  meta.BaseOID,
				IssueRef:     meta.IssueRef,
				NoWatch:      true,
				IsShallow:    repo.IsShallow,
				Clock:        clock,
				Exec:         execRunner,
			})
			if sErr != nil {
				return sErr
			}
			_ = route.ResetStall(repo.CommonDir, slug)
			stepsExecuted = append(stepsExecuted, "pr")
			return writeDeliver("submitted", plan, deliverOutput{Submit: &subRes})

		default:
			return writeDeliver("awaiting_confirmation", plan, deliverOutput{})
		}
	}

	_, _, finalPlan, _, err := evalOnce()
	if err != nil {
		return err
	}
	return writeDeliver("advanced", finalPlan, deliverOutput{})
}

func summarizeVerifyFailure(rep verify.Report, err error) (int, string, string) {
	var parts []string
	count := 0
	for _, m := range rep.Modules {
		if m.Status == "failed" {
			count++
			parts = append(parts, m.Name+":"+m.FailedStep)
		}
	}
	sort.Strings(parts)
	if count == 0 {
		count = 1
		parts = append(parts, err.Error())
	}
	sig := strings.Join(parts, ",")
	return count, sig, fmt.Sprintf("verify failed (%s)", sig)
}

func summarizeCheckFailure(findings []check.Finding) string {
	parts := make([]string, 0, len(findings))
	for _, f := range findings {
		parts = append(parts, fmt.Sprintf("%s:%s:%d", f.Rule, f.Path, f.Line))
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}
