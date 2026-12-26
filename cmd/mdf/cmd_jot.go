package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/workitem"
)

func init() {
	Register(newJotCommand(workItemDeps{
		Runner: forge.OSExecRunner{},
		Git:    gitprobe.ExecGitRunner{},
		Now:    time.Now,
	}))
}

func newJotCommand(deps workItemDeps) Command {
	return Command{
		Name:    "jot",
		Group:   "workitem",
		Summary: "秒记 Draft [Jot] 随手记（支持 --local 本机私有记录）、列出私有随手记或同号原位升格为 PRP/Bug",
		Usage:   "mdf jot <text> [--body <t>|--body-file <p>] [--local] [--repo <o/r>] [--dry-run] | mdf jot list --local [--repo <o/r>] | mdf jot promote <#id> --to <prp|rfc|bug> [--open-review] [--title <t>] [--body <t>|--body-file <p>] [--repo <o/r>] [--dry-run]",
		Run: func(ctx *Context, args []string) error {
			return runJot(ctx, args, deps)
		},
	}
}

type jotCLIArgs struct {
	subcmd     string // "create" | "list" | "promote"
	text       string
	itemID     string
	to         string
	openReview bool
	title      string
	body       string
	bodyFile   string
	hasBody    bool
	local      bool
	repoSlug   string
	repoRef    forge.RepoRef
	dryRun     bool
}

func parseJotArgs(args []string) (jotCLIArgs, error) {
	if len(args) == 0 {
		return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "jot requires <text>, 'list --local', or 'promote <#id> --to <prp|rfc|bug>'")
	}
	out := jotCLIArgs{subcmd: "create"}
	startIdx := 0
	if args[0] == "list" || args[0] == "promote" {
		out.subcmd = args[0]
		startIdx = 1
	}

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
	for i := startIdx; i < len(args); i++ {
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
		case "--local":
			if out.subcmd == "promote" {
				return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --local is not valid for 'jot promote'")
			}
			if hasInline {
				return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --local does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return jotCLIArgs{}, err
			}
			out.local = true
		case "--dry-run":
			if out.subcmd == "list" {
				return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --dry-run is not valid for 'jot list'")
			}
			if hasInline {
				return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --dry-run does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return jotCLIArgs{}, err
			}
			out.dryRun = true
		case "--open-review":
			if out.subcmd != "promote" {
				return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --open-review is only valid for 'jot promote'")
			}
			if hasInline {
				return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --open-review does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return jotCLIArgs{}, err
			}
			out.openReview = true
		case "--to":
			if out.subcmd != "promote" {
				return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --to is only valid for 'jot promote'")
			}
			if err := markOnce(name); err != nil {
				return jotCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return jotCLIArgs{}, err
			}
			out.to = val
		case "--title":
			if out.subcmd != "promote" {
				return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --title is only valid for 'jot promote'")
			}
			if err := markOnce(name); err != nil {
				return jotCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return jotCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --title must not be empty")
			}
			out.title = val
		case "--body":
			if out.subcmd == "list" {
				return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --body is not valid for 'jot list'")
			}
			if err := markOnce(name); err != nil {
				return jotCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return jotCLIArgs{}, err
			}
			out.body = val
			out.hasBody = true
		case "--body-file":
			if out.subcmd == "list" {
				return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --body-file is not valid for 'jot list'")
			}
			if err := markOnce(name); err != nil {
				return jotCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return jotCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --body-file must not be empty")
			}
			out.bodyFile = val
			out.hasBody = true
		case "--repo":
			if err := markOnce(name); err != nil {
				return jotCLIArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return jotCLIArgs{}, err
			}
			ref, err := forge.ValidateRepoSlug(val)
			if err != nil {
				return jotCLIArgs{}, err
			}
			out.repoSlug = val
			out.repoRef = ref
		default:
			return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for jot", raw))
		}
	}

	if seen["--body"] && seen["--body-file"] {
		return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "--body and --body-file cannot be used together")
	}
	if out.bodyFile != "" {
		raw, err := os.ReadFile(out.bodyFile)
		if err != nil {
			return jotCLIArgs{}, errcode.Wrap(errcode.ErrInvalidUsage, fmt.Sprintf("read --body-file %q", out.bodyFile), err)
		}
		out.body = string(raw)
	}

	switch out.subcmd {
	case "list":
		if !out.local {
			return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "'mdf jot list' requires --local (use 'mdf tree --kind jot' for remote jots)")
		}
		if len(pos) > 0 {
			return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unexpected positional argument %q for 'jot list'", pos[0]))
		}
	case "promote":
		if len(pos) != 1 {
			return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("'jot promote' requires exactly 1 <#id> argument, got %d", len(pos)))
		}
		normID, err := workitem.NormalizeRef(pos[0])
		if err != nil {
			return jotCLIArgs{}, err
		}
		out.itemID = normID
		switch strings.ToLower(strings.TrimSpace(out.to)) {
		case "prp", "rfc", "bug":
		default:
			return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("'jot promote' requires --to <prp|rfc|bug>, got %q", out.to))
		}
		if out.openReview && strings.EqualFold(out.to, "bug") {
			return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "--open-review is only valid when promoting to prp/rfc")
		}
	case "create":
		out.text = strings.TrimSpace(strings.Join(pos, " "))
		if out.text == "" {
			return jotCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "jot requires non-empty <text>")
		}
	}
	return out, nil
}

func runJot(ctx *Context, args []string, deps workItemDeps) error {
	parsed, err := parseJotArgs(args)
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

	client, repoSlug, hasForge, err := resolveWorkItemClient(deps, gitRunner, execRunner, repo.Root, workDir, parsed.repoSlug, parsed.repoRef)
	if err != nil {
		return err
	}
	repoID := workitem.RepoID(repoSlug, repo.CommonDir)

	switch parsed.subcmd {
	case "list":
		p, entries, err := workitem.ListLocalJots(repoID)
		if err != nil {
			return err
		}
		return writeEnvelopeJSON(ctx.Stdout, "jot", map[string]any{
			"action":  "list_local",
			"repo_id": repoID,
			"path":    p,
			"entries": entries,
		}, nil)

	case "create":
		if parsed.local {
			if parsed.dryRun {
				p, err := workitem.LocalJotsPath(repoID)
				if err != nil {
					return err
				}
				return writeEnvelopeJSON(ctx.Stdout, "jot", map[string]any{
					"action":  "dry_run_local",
					"dry_run": true,
					"repo_id": repoID,
					"path":    p,
					"title":   parsed.text,
					"body":    parsed.body,
				}, nil)
			}
			p, entry, err := workitem.AppendLocalJot(repoID, parsed.text, parsed.body, nowFn())
			if err != nil {
				return err
			}
			return writeEnvelopeJSON(ctx.Stdout, "jot", map[string]any{
				"action":  "created_local",
				"repo_id": repoID,
				"path":    p,
				"entry":   entry,
			}, nil)
		}
		if !parsed.dryRun && !hasForge {
			return errcode.New(errcode.ErrForgeUnavailable, "no valid GitHub remote.origin.url configured (pass --repo <owner/repo> or --local)")
		}
		item, err := workitem.CreateJot(context.Background(), client, parsed.text, parsed.body, parsed.dryRun)
		if err != nil {
			return err
		}
		action := "created"
		if parsed.dryRun {
			action = "dry_run"
		}
		return writeEnvelopeJSON(ctx.Stdout, "jot", map[string]any{
			"action":  action,
			"dry_run": parsed.dryRun,
			"item":    item,
		}, item.Warnings)

	case "promote":
		if !hasForge {
			return errcode.New(errcode.ErrForgeUnavailable, "no valid GitHub remote.origin.url configured (pass --repo <owner/repo>)")
		}
		item, err := workitem.PromoteJot(context.Background(), client, parsed.itemID, workitem.PromoteOptions{
			To:         parsed.to,
			OpenReview: parsed.openReview,
			Title:      parsed.title,
			Body:       parsed.body,
			HasBody:    parsed.hasBody,
			DryRun:     parsed.dryRun,
		})
		if err != nil {
			return err
		}
		action := "promoted"
		if parsed.dryRun {
			action = "dry_run"
		}
		return writeEnvelopeJSON(ctx.Stdout, "jot", map[string]any{
			"action":  action,
			"dry_run": parsed.dryRun,
			"item":    item,
		}, item.Warnings)
	}
	return errcode.New(errcode.ErrInvalidUsage, "unsupported jot subcommand")
}
