package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/workitem"
	"github.com/no7mks/mdf/internal/worktree"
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
		case "--reviewers":
			val, err := nextVal(name, &i, inline, hasInline)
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
			if err := markOnce(name); err != nil {
				return rfcCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return rfcCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return rfcCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --record-review requires a file path or '-'")
			}
			out.recordReview = val
		case "--publish-round":
			if hasInline {
				return rfcCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --publish-round does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return rfcCLIArgs{}, err
			}
			out.publishRound = true
		case "--adjudication":
			if err := markOnce(name); err != nil {
				return rfcCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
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
			if err := markOnce(name); err != nil {
				return rfcCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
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
			if hasInline {
				return rfcCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --finalize does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return rfcCLIArgs{}, err
			}
			out.finalize = true
		case "--owner-confirmed":
			if hasInline {
				return rfcCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --owner-confirmed does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return rfcCLIArgs{}, err
			}
			out.ownerConfirmed = true
		case "--yolo":
			if hasInline {
				return rfcCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --yolo does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return rfcCLIArgs{}, err
			}
			out.explicitYolo = true
		case "--repo":
			if err := markOnce(name); err != nil {
				return rfcCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return rfcCLIArgs{}, err
			}
			ref, err := forge.ValidateRepoSlug(val)
			if err != nil {
				return rfcCLIArgs{}, err
			}
			out.repoSlug = val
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
	if (seen["--adjudication"] || out.hasReviseBody) && !out.publishRound {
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
	eff, err := config.LoadEffective(repo.Root, config.Overrides{})
	if err != nil {
		return err
	}
	client, _, hasForge, err := resolveWorkItemClient(deps, gitRunner, execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef)
	if err != nil {
		return err
	}
	if !hasForge {
		return errcode.New(errcode.ErrForgeUnavailable, "no valid GitHub remote.origin.url configured (pass --repo <owner/repo>)")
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
		st, err := workitem.RFCRecordReview(bg, client, repo.CommonDir, parsed.itemID, rec, parsed.reviewers, eff, nowFn)
		if err != nil {
			return err
		}
		return writeEnvelopeJSON(ctx.Stdout, "rfc", map[string]any{
			"action":  "recorded_local",
			"staging": st,
		}, nil)

	case parsed.publishRound:
		var prefixes []string
		prefixes = append(prefixes, repo.Root, repo.CommonDir)
		if topo, tErr := worktree.ResolveTopology(repo.Root, gitRunner); tErr == nil && topo.WorktreesDir != "" {
			prefixes = append(prefixes, topo.WorktreesDir)
		}
		if home, hErr := os.UserHomeDir(); hErr == nil && home != "" {
			prefixes = append(prefixes, home)
		}
		if tmp := os.TempDir(); tmp != "" {
			prefixes = append(prefixes, tmp)
		}
		if tmpEnv := os.Getenv("TMPDIR"); tmpEnv != "" {
			prefixes = append(prefixes, tmpEnv)
		}
		res, err := workitem.RFCPublishRound(bg, client, repo.CommonDir, parsed.itemID, workitem.PublishRoundOptions{
			Adjudication:  parsed.adjudication,
			ReviseBody:    parsed.reviseBody,
			HasReviseBody: parsed.hasReviseBody,
			LocalPrefixes: prefixes,
		}, eff, nowFn)
		if err != nil {
			return err
		}
		var hint *dispatch.Hint
		if res.VersionBumped {
			hint = workitem.BuildRFCDispatchHint(res.Item.ID, res.CurrentVersion, eff.User)
		}
		env := dispatch.Envelope{
			SchemaVersion: dispatch.SchemaVersion,
			Command:       "rfc",
			OK:            true,
			Data: map[string]any{
				"action": "published_round",
				"result": res,
			},
			DispatchHint: hint,
			Warnings:     res.Item.Warnings,
		}
		if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
			return errcode.Wrap(errcode.ErrInternal, "write json output", err)
		}
		return nil

	case parsed.finalize:
		item, err := workitem.RFCFinalize(bg, client, repo.CommonDir, parsed.itemID, parsed.ownerConfirmed, parsed.explicitYolo, eff)
		if err != nil {
			return err
		}
		return writeEnvelopeJSON(ctx.Stdout, "rfc", map[string]any{
			"action": "finalized",
			"item":   item,
		}, item.Warnings)

	default:
		item, st, hint, err := workitem.RFCInspect(bg, client, repo.CommonDir, parsed.itemID, parsed.reviewers, eff, nowFn)
		if err != nil {
			return err
		}
		env := dispatch.Envelope{
			SchemaVersion: dispatch.SchemaVersion,
			Command:       "rfc",
			OK:            true,
			Data: map[string]any{
				"action":  "inspect",
				"item":    item,
				"staging": st,
			},
			DispatchHint: hint,
			Warnings:     item.Warnings,
		}
		if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
			return errcode.Wrap(errcode.ErrInternal, "write json output", err)
		}
		return nil
	}
}
