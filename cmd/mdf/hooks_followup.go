package main

import (
	"io"
	"strconv"

	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/dist"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/route"
	"github.com/no7mks/mdf/internal/workitem"
	"github.com/no7mks/mdf/internal/worktree"
)

const preFinishHandledFlag = "--pre-finish-handled"

type fixPostStartOutput struct {
	Status          string               `json:"status"`
	Worktree        worktree.StartResult `json:"worktree"`
	FollowupArgs    []string             `json:"followup_args"`
	FollowupCommand string               `json:"followup_command"`
}

type publishPreFinishOutput struct {
	Status          string      `json:"status"`
	DryRun          bool        `json:"dry_run,omitempty"`
	NextStage       route.Stage `json:"next_stage"`
	Branch          string      `json:"branch"`
	TargetRef       string      `json:"target_ref"`
	HeadOID         string      `json:"head_oid"`
	Version         string      `json:"version,omitempty"`
	FollowupArgs    []string    `json:"followup_args"`
	FollowupCommand string      `json:"followup_command"`
	Route           route.Plan  `json:"route"`
}

func appendRegressionSpecs(args []string, specs []workitem.RegressionSpec) []string {
	for _, sp := range specs {
		args = append(args, "--require-test", workitem.FormatRegressionSpec(sp))
	}
	return args
}

func attachFollowupToHint(hint *dispatch.Hint, args []string) (*dispatch.Hint, string) {
	cmd := dist.FormatFollowupCommand(args)
	if hint == nil {
		return nil, cmd
	}
	cp := *hint
	cp.FollowupArgs = append([]string(nil), args...)
	cp.FollowupCommand = cmd
	return &cp, cmd
}

func buildFixPostStartFollowupArgs(parsed fixCLIArgs) []string {
	args := []string{"fix"}
	if parsed.once {
		args = append(args, "--once")
	}
	if parsed.until != "" {
		args = append(args, "--until", parsed.until)
	}
	if parsed.yolo {
		args = append(args, "--yolo")
	}
	if parsed.hypothesis != "" {
		args = append(args, "--hypothesis", parsed.hypothesis)
	}
	if parsed.repoSlug != "" {
		args = append(args, "--repo", parsed.repoSlug)
	}
	return args
}

func buildDeliverFollowupArgs(cmdName string, parsed deliverCLIArgs, withPreFinishHandled bool) []string {
	args := []string{cmdName}
	if cmdName != "next" {
		if parsed.once {
			args = append(args, "--once")
		}
		if parsed.until != "" {
			args = append(args, "--until", string(parsed.until))
		}
	}
	if parsed.against != "" {
		args = append(args, "--against", parsed.against)
	}
	if parsed.yolo {
		args = append(args, "--yolo")
	}
	if parsed.hypothesis != "" {
		args = append(args, "--hypothesis", parsed.hypothesis)
	}
	if parsed.repoSlug != "" {
		args = append(args, "--repo", parsed.repoSlug)
	}
	if withPreFinishHandled {
		args = append(args, preFinishHandledFlag)
	}
	return args
}

func buildConfirmActionFollowupArgs(nextStage route.Stage, parsed deliverCLIArgs, mergeMode string, withPreFinishHandled bool) []string {
	var args []string
	switch nextStage {
	case route.StagePR:
		args = []string{"pr"}
		if parsed.against != "" {
			args = append(args, "--base", parsed.against)
		}
		if parsed.repoSlug != "" {
			args = append(args, "--repo", parsed.repoSlug)
		}
	case route.StageMerge:
		args = []string{"merge"}
		if parsed.against != "" {
			args = append(args, "--into", parsed.against)
		}
		if mergeMode == "pr" && parsed.repoSlug != "" {
			args = append(args, "--repo", parsed.repoSlug)
		}
	case route.StagePublish:
		args = []string{"publish"}
		if parsed.repoSlug != "" {
			args = append(args, "--repo", parsed.repoSlug)
		}
	default:
		return nil
	}
	if withPreFinishHandled {
		args = append(args, preFinishHandledFlag)
	}
	return args
}

func attachDeliverPreFinishFollowup(cmdName string, parsed deliverCLIArgs, status string, plan *route.Plan, out *deliverOutput) {
	var args []string
	if status == "awaiting_agent" && plan.NextStage == route.StagePreFinish {
		args = buildDeliverFollowupArgs(cmdName, parsed, true)
	} else if parsed.preFinishHandled {
		switch status {
		case "awaiting_agent", "awaiting_commit", "advanced":
			args = buildDeliverFollowupArgs(cmdName, parsed, true)
		case "awaiting_confirmation":
			args = buildConfirmActionFollowupArgs(plan.NextStage, parsed, plan.MergeMode, true)
		}
	}
	if len(args) == 0 {
		return
	}
	hint, cmd := attachFollowupToHint(plan.DispatchHint, args)
	plan.DispatchHint = hint
	out.FollowupArgs = args
	out.FollowupCommand = cmd
}

func buildPRFollowupArgs(parsed prSubmitArgs) []string {
	args := []string{"pr"}
	if parsed.base != "" {
		args = append(args, "--base", parsed.base)
	}
	if parsed.explicitTitle && parsed.title != "" {
		args = append(args, "--title", parsed.title)
	}
	if parsed.bodyFile != "" {
		args = append(args, "--body-file", parsed.bodyFile)
	} else if parsed.explicitBody {
		args = append(args, "--body", parsed.body)
	}
	if parsed.draft {
		args = append(args, "--draft")
	}
	if parsed.partial {
		args = append(args, "--partial")
	}
	args = appendRegressionSpecs(args, parsed.requireTests)
	if parsed.noWatch {
		args = append(args, "--no-watch")
	}
	if parsed.waitMerge {
		args = append(args, "--wait-merge")
	}
	if parsed.requireChecks {
		args = append(args, "--require-checks")
	}
	if parsed.allowSkipped {
		args = append(args, "--allow-skipped")
	}
	if parsed.timeout > 0 {
		args = append(args, "--timeout", parsed.timeout.String())
	}
	if parsed.interval > 0 {
		args = append(args, "--interval", parsed.interval.String())
	}
	if parsed.repoSlug != "" {
		args = append(args, "--repo", parsed.repoSlug)
	}
	if parsed.dryRun {
		args = append(args, "--dry-run")
	}
	args = append(args, preFinishHandledFlag)
	return args
}

func buildMergeFollowupArgs(parsed mergeCLIArgs) []string {
	args := []string{"merge"}
	if parsed.into != "" {
		args = append(args, "--into", parsed.into)
	}
	if parsed.message != "" {
		args = append(args, "-m", parsed.message)
	}
	if parsed.prNumber > 0 {
		args = append(args, "--pr", strconv.Itoa(parsed.prNumber))
	}
	if parsed.repoSlug != "" {
		args = append(args, "--repo", parsed.repoSlug)
	}
	if parsed.method != "" {
		args = append(args, "--method", parsed.method)
	}
	if parsed.partial {
		args = append(args, "--partial")
	}
	args = appendRegressionSpecs(args, parsed.requireTests)
	if parsed.dryRun {
		args = append(args, "--dry-run")
	}
	args = append(args, preFinishHandledFlag)
	return args
}

func buildPublishFollowupArgs(parsed publishCLIArgs, bareVer string) []string {
	args := []string{"publish"}
	ver := parsed.version
	if ver == "" {
		ver = bareVer
	}
	if ver != "" {
		args = append(args, ver)
	}
	if parsed.target != "" {
		args = append(args, "--target", parsed.target)
	}
	if parsed.repoSlug != "" {
		args = append(args, "--repo", parsed.repoSlug)
	}
	if parsed.noWatch {
		args = append(args, "--no-watch")
	}
	if parsed.requireChecks {
		args = append(args, "--require-checks")
	}
	if parsed.allowSkipped {
		args = append(args, "--allow-skipped")
	}
	if parsed.timeout > 0 {
		args = append(args, "--timeout", parsed.timeout.String())
	}
	if parsed.interval > 0 {
		args = append(args, "--interval", parsed.interval.String())
	}
	if parsed.dryRun {
		args = append(args, "--dry-run")
	}
	args = append(args, preFinishHandledFlag)
	return args
}

func writePRPreFinishOutput(w io.Writer, parsed prSubmitArgs, probeRes gitprobe.ProbeResult, targetRef string, plan route.Plan) error {
	fArgs := buildPRFollowupArgs(parsed)
	hint, fCmd := attachFollowupToHint(plan.DispatchHint, fArgs)
	plan.DispatchHint = hint
	return writeEnvelopeWithHint(w, "pr", prCommandOutput{
		Status:          "awaiting_agent",
		DryRun:          parsed.dryRun,
		FetchSkipped:    true,
		NextStage:       plan.NextStage,
		Branch:          probeRes.Branch,
		TargetRef:       targetRef,
		HeadOID:         probeRes.HeadOID,
		FollowupArgs:    fArgs,
		FollowupCommand: fCmd,
		Route:           plan,
	}, hint, plan.Warnings)
}

func writeMergePreFinishOutput(w io.Writer, parsed mergeCLIArgs, mergeMode string, probeRes gitprobe.ProbeResult, targetRef string, plan route.Plan) error {
	fArgs := buildMergeFollowupArgs(parsed)
	hint, fCmd := attachFollowupToHint(plan.DispatchHint, fArgs)
	plan.DispatchHint = hint
	return writeEnvelopeWithHint(w, "merge", mergeCommandOutput{
		Status:          "awaiting_agent",
		DryRun:          parsed.dryRun,
		FetchSkipped:    mergeMode == "pr",
		NextStage:       plan.NextStage,
		Branch:          probeRes.Branch,
		TargetRef:       targetRef,
		HeadOID:         probeRes.HeadOID,
		FollowupArgs:    fArgs,
		FollowupCommand: fCmd,
		Route:           plan,
	}, hint, plan.Warnings)
}

func writePublishPreFinishOutput(w io.Writer, parsed publishCLIArgs, bareVer string, probeRes gitprobe.ProbeResult, targetRef string, plan route.Plan) error {
	fArgs := buildPublishFollowupArgs(parsed, bareVer)
	hint, fCmd := attachFollowupToHint(plan.DispatchHint, fArgs)
	plan.DispatchHint = hint
	return writeEnvelopeWithHint(w, "publish", publishPreFinishOutput{
		Status:          "awaiting_agent",
		DryRun:          parsed.dryRun,
		NextStage:       plan.NextStage,
		Branch:          probeRes.Branch,
		TargetRef:       targetRef,
		HeadOID:         probeRes.HeadOID,
		Version:         bareVer,
		FollowupArgs:    fArgs,
		FollowupCommand: fCmd,
		Route:           plan,
	}, hint, plan.Warnings)
}
