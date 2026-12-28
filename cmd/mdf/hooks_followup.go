package main

import (
	"io"

	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/dist"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/route"
	"github.com/no7mks/mdf/internal/worktree"
)

const preFinishHandledFlag = "--pre-finish-handled"

type argSpan struct {
	set   bool
	start int
	end   int
}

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

// rebuildArgsStrippingSpan reconstructs argv from the original raw tokens, removing only
// the parser-located single-shot flag span (e.g. --sudo) without matching option values.
func rebuildArgsStrippingSpan(cmdName string, rawArgs []string, skip argSpan, hasExtra bool, extraFlag string) []string {
	out := make([]string, 0, len(rawArgs)+2)
	out = append(out, cmdName)
	for i, tok := range rawArgs {
		if skip.set && i >= skip.start && i < skip.end {
			continue
		}
		out = append(out, tok)
	}
	if extraFlag != "" && !hasExtra {
		out = append(out, extraFlag)
	}
	return out
}

func buildConfirmActionArgs(nextStage route.Stage, parsed deliverCLIArgs, mergeMode string) []string {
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
	return append(args, preFinishHandledFlag)
}

func attachDeliverPreFinishFollowup(cmdName string, rawArgs []string, parsed deliverCLIArgs, status string, plan *route.Plan, out *deliverOutput) {
	if status == "awaiting_agent" && plan.NextStage == route.StagePreFinish {
		args := rebuildArgsStrippingSpan(cmdName, rawArgs, parsed.sudoSpan, parsed.preFinishHandled, preFinishHandledFlag)
		hint, cmd := attachFollowupToHint(plan.DispatchHint, args)
		plan.DispatchHint = hint
		out.FollowupArgs = args
		out.FollowupCommand = cmd
		return
	}
	if !parsed.preFinishHandled {
		return
	}
	switch status {
	case "awaiting_agent", "awaiting_commit", "advanced":
		args := rebuildArgsStrippingSpan(cmdName, rawArgs, parsed.sudoSpan, parsed.preFinishHandled, preFinishHandledFlag)
		hint, cmd := attachFollowupToHint(plan.DispatchHint, args)
		plan.DispatchHint = hint
		out.FollowupArgs = args
		out.FollowupCommand = cmd
	case "awaiting_confirmation":
		args := buildConfirmActionArgs(plan.NextStage, parsed, plan.MergeMode)
		if len(args) > 0 {
			out.ConfirmationArgs = args
			out.ConfirmationCommand = dist.FormatFollowupCommand(args)
		}
	}
}

func writePRPreFinishOutput(w io.Writer, rawArgs []string, parsed prSubmitArgs, probeRes gitprobe.ProbeResult, targetRef string, plan route.Plan, fetchSkipped bool) error {
	fArgs := rebuildArgsStrippingSpan("pr", rawArgs, parsed.sudoSpan, parsed.preFinishHandled, preFinishHandledFlag)
	hint, fCmd := attachFollowupToHint(plan.DispatchHint, fArgs)
	plan.DispatchHint = hint
	return writeEnvelopeWithHint(w, "pr", prCommandOutput{
		Status:          "awaiting_agent",
		DryRun:          parsed.dryRun,
		FetchSkipped:    fetchSkipped,
		NextStage:       plan.NextStage,
		Branch:          probeRes.Branch,
		TargetRef:       targetRef,
		HeadOID:         probeRes.HeadOID,
		FollowupArgs:    fArgs,
		FollowupCommand: fCmd,
		Route:           plan,
	}, hint, plan.Warnings)
}

func writeMergePreFinishOutput(w io.Writer, rawArgs []string, parsed mergeCLIArgs, probeRes gitprobe.ProbeResult, targetRef string, plan route.Plan, fetchSkipped bool) error {
	fArgs := rebuildArgsStrippingSpan("merge", rawArgs, parsed.sudoSpan, parsed.preFinishHandled, preFinishHandledFlag)
	hint, fCmd := attachFollowupToHint(plan.DispatchHint, fArgs)
	plan.DispatchHint = hint
	return writeEnvelopeWithHint(w, "merge", mergeCommandOutput{
		Status:          "awaiting_agent",
		DryRun:          parsed.dryRun,
		FetchSkipped:    fetchSkipped,
		NextStage:       plan.NextStage,
		Branch:          probeRes.Branch,
		TargetRef:       targetRef,
		HeadOID:         probeRes.HeadOID,
		FollowupArgs:    fArgs,
		FollowupCommand: fCmd,
		Route:           plan,
	}, hint, plan.Warnings)
}

func writePublishPreFinishOutput(w io.Writer, rawArgs []string, parsed publishCLIArgs, bareVer string, probeRes gitprobe.ProbeResult, targetRef string, plan route.Plan) error {
	fArgs := rebuildArgsStrippingSpan("publish", rawArgs, parsed.sudoSpan, parsed.preFinishHandled, preFinishHandledFlag)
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
