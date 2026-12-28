package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/dist"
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
	Register(newRFCCommand(deps))
	Register(newPRPCommand(deps))
}

func newRFCCommand(deps workItemDeps) Command {
	return Command{
		Name:    "rfc",
		Group:   "workitem",
		Summary: "推进 RFC 盲审落账、脱敏回填升版与当前版全票定稿（[RFC v<N>] → [FINAL]）",
		Usage:   "mdf rfc <#id> [--reviewers <id,...>] [--record-review <file|->] [--publish-round [--adjudication <t|@f>] [--revise-body <f>]] [--finalize [--owner-confirmed | --yolo]] [--repo <o/r>]",
		Run: func(ctx *Context, args []string) error {
			return runRFC(ctx, args, deps)
		},
	}
}

func newPRPCommand(deps workItemDeps) Command {
	return Command{
		Name:    "prp",
		Group:   "workitem",
		Summary: "提案快捷入口（prp review → rfc；prp tree → tree）",
		Usage:   "mdf prp review <#id> [...] | mdf prp tree [...]",
		Run: func(ctx *Context, args []string) error {
			if len(args) == 0 {
				return errcode.New(errcode.ErrInvalidUsage, "prp requires a subcommand (supported: review, tree)")
			}
			switch args[0] {
			case "review":
				return runRFC(ctx, args[1:], deps)
			case "tree":
				return runTree(ctx, args[1:], deps)
			default:
				return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown prp subcommand %q (supported: review, tree)", args[0]))
			}
		},
	}
}

type rfcCLIArgs struct {
	itemID         string
	reviewers      []string
	recordReview   string
	publishRound   bool
	adjudication   string
	reviseBodyFile string
	reviseBody     string
	hasReviseBody  bool
	finalize       bool
	ownerConfirmed bool
	explicitYolo   bool
	repoSlug       string
	repoRef        forge.RepoRef
}

func parseRFCArgs(args []string) (rfcCLIArgs, error) {
	var out rfcCLIArgs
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
		case "--reviewers":
			val, err := fc.nextVal(name, inline, hasInline)
			if err != nil {
				return rfcCLIArgs{}, err
			}
			for _, part := range strings.Split(val, ",") {
				p := strings.TrimSpace(part)
				if p == "" {
					return rfcCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --reviewers contains empty reviewer id")
				}
				out.reviewers = append(out.reviewers, p)
			}
		case "--record-review":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return rfcCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return rfcCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --record-review requires a file path or '-'")
			}
			out.recordReview = val
		case "--publish-round":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return rfcCLIArgs{}, err
			}
			out.publishRound = true
		case "--adjudication":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return rfcCLIArgs{}, err
			}
			if strings.HasPrefix(val, "@") {
				p := strings.TrimSpace(strings.TrimPrefix(val, "@"))
				if p == "" {
					return rfcCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --adjudication @<file> requires a non-empty path")
				}
				rawBytes, rErr := os.ReadFile(p)
				if rErr != nil {
					return rfcCLIArgs{}, errcode.Wrap(errcode.ErrInvalidUsage, fmt.Sprintf("read --adjudication file %q", p), rErr)
				}
				out.adjudication = string(rawBytes)
			} else {
				out.adjudication = val
			}
		case "--revise-body":
			val, err := fc.valueOnce(name, inline, hasInline)
			if err != nil {
				return rfcCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return rfcCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --revise-body requires a file path")
			}
			rawBytes, rErr := os.ReadFile(val)
			if rErr != nil {
				return rfcCLIArgs{}, errcode.Wrap(errcode.ErrInvalidUsage, fmt.Sprintf("read --revise-body file %q", val), rErr)
			}
			out.reviseBodyFile = val
			out.reviseBody = string(rawBytes)
			out.hasReviseBody = true
		case "--finalize":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return rfcCLIArgs{}, err
			}
			out.finalize = true
		case "--owner-confirmed":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return rfcCLIArgs{}, err
			}
			out.ownerConfirmed = true
		case "--yolo":
			if err := fc.boolFlag(name, hasInline); err != nil {
				return rfcCLIArgs{}, err
			}
			out.explicitYolo = true
		case "--repo":
			slug, ref, err := fc.repoFlag(inline, hasInline)
			if err != nil {
				return rfcCLIArgs{}, err
			}
			out.repoSlug = slug
			out.repoRef = ref
		default:
			return rfcCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for rfc", raw))
		}
	}

	if len(pos) != 1 {
		return rfcCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("rfc requires exactly 1 <#id> argument, got %d", len(pos)))
	}
	normID, err := workitem.NormalizeRef(pos[0])
	if err != nil {
		return rfcCLIArgs{}, err
	}
	out.itemID = normID

	modeCount := 0
	if out.recordReview != "" {
		modeCount++
	}
	if out.publishRound {
		modeCount++
	}
	if out.finalize {
		modeCount++
	}
	if modeCount > 1 {
		return rfcCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "--record-review, --publish-round, and --finalize are mutually exclusive")
	}
	if (fc.seen["--adjudication"] || out.hasReviseBody) && !out.publishRound {
		return rfcCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "--adjudication and --revise-body require --publish-round")
	}
	if (out.ownerConfirmed || out.explicitYolo) && !out.finalize {
		return rfcCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "--owner-confirmed and --yolo require --finalize")
	}
	return out, nil
}

func runRFC(ctx *Context, args []string, deps workItemDeps) error {
	parsed, err := parseRFCArgs(args)
	if err != nil {
		return err
	}
	rt, err := openWorkItemCLI(ctx, deps)
	if err != nil {
		return err
	}
	client, _, hasForge, err := resolveWorkItemClient(deps, rt.gitRunner, rt.execRunner, rt.repo.Root, rt.workDir, parsed.repoSlug, parsed.repoRef)
	if err != nil {
		return err
	}
	if !hasForge {
		return errMissingWorkItemPlatform("mdf rfc", "")
	}
	bg := context.Background()

	switch {
	case parsed.recordReview != "":
		var raw []byte
		if parsed.recordReview == "-" {
			raw, err = io.ReadAll(os.Stdin)
		} else {
			raw, err = os.ReadFile(parsed.recordReview)
		}
		if err != nil {
			return errcode.Wrap(errcode.ErrInvalidUsage, fmt.Sprintf("read --record-review %q", parsed.recordReview), err)
		}
		var rec workitem.RFCReviewRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			return errcode.Wrap(errcode.ErrInvalidUsage, "decode --record-review JSON payload", err)
		}
		st, prog, err := workitem.RFCRecordReview(bg, client, rt.repo.CommonDir, parsed.itemID, rec, parsed.reviewers, rt.eff, rt.nowFn)
		if err != nil {
			return err
		}
		attachRFCFollowup(&prog, parsed)
		return writeEnvelopeJSON(ctx.Stdout, "rfc", map[string]any{
			"action":   "recorded_local",
			"staging":  st,
			"progress": prog,
		}, nil)

	case parsed.publishRound:
		res, err := workitem.RFCPublishRound(bg, client, rt.repo.CommonDir, parsed.itemID, workitem.PublishRoundOptions{
			Adjudication:      parsed.adjudication,
			ReviseBody:        parsed.reviseBody,
			HasReviseBody:     parsed.hasReviseBody,
			ExplicitReviewers: parsed.reviewers,
			LocalPrefixes:     collectLocalSanitizePrefixes(rt),
		}, rt.eff, rt.nowFn)
		if err != nil {
			return err
		}
		prog := res.Progress
		attachRFCFollowup(&prog, parsed)
		var hint *dispatch.Hint
		if res.VersionBumped {
			hint = workitem.BuildRFCDispatchHint(res.Item.ID, res.CurrentVersion, rt.eff.User)
		}
		return writeEnvelopeWithHint(ctx.Stdout, "rfc", map[string]any{
			"action":   "published_round",
			"result":   res,
			"progress": prog,
		}, hint, res.Item.Warnings)

	case parsed.finalize:
		item, err := workitem.RFCFinalize(bg, client, rt.repo.CommonDir, parsed.itemID, parsed.ownerConfirmed, parsed.explicitYolo, parsed.reviewers, rt.eff)
		if err != nil {
			return err
		}
		return writeEnvelopeJSON(ctx.Stdout, "rfc", map[string]any{
			"action": "finalized",
			"item":   item,
		}, item.Warnings)

	default:
		item, st, prog, hint, err := workitem.RFCInspect(bg, client, rt.repo.CommonDir, parsed.itemID, parsed.reviewers, rt.eff, rt.nowFn)
		if err != nil {
			return err
		}
		attachRFCFollowup(&prog, parsed)
		return writeEnvelopeWithHint(ctx.Stdout, "rfc", map[string]any{
			"action":   "inspect",
			"item":     item,
			"staging":  st,
			"progress": prog,
		}, hint, item.Warnings)
	}
}

func attachRFCFollowup(prog *workitem.RFCProgress, parsed rfcCLIArgs) {
	if prog == nil || len(prog.FollowupArgs) == 0 {
		return
	}
	args := append([]string(nil), prog.FollowupArgs...)
	if parsed.repoSlug != "" {
		args = append(args, "--repo", parsed.repoSlug)
	}
	if len(parsed.reviewers) > 0 {
		args = append(args, "--reviewers", strings.Join(parsed.reviewers, ","))
	}
	prog.FollowupArgs = args
	prog.FollowupCommand = dist.FormatFollowupCommand(args)
}

func writeEnvelopeWithHint(w io.Writer, cmd string, data any, hint *dispatch.Hint, warnings []string) error {
	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       cmd,
		OK:            true,
		Data:          data,
		DispatchHint:  hint,
		Warnings:      warnings,
	}
	if err := dispatch.WriteJSON(w, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}
