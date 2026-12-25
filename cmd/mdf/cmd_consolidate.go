package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/no7mks/mdf/internal/changelog"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

func init() {
	Register(Command{
		Name:    "consolidate",
		Group:   "delivery",
		Summary: "在交付分支幂等生成或校验日常变更片段（changes/unreleased/<slug>.md）",
		Usage:   "mdf consolidate [--summary <text>]... [--category <Added|Changed|Deprecated|Removed|Fixed|Security>] [--issue <ref>]... [--breaking] [--slug <slug>] [--dry-run] [--check]",
		Run:     runConsolidate,
	})
}

type consolidateCLIArgs struct {
	summaries []string
	category  string
	issues    []string
	breaking  bool
	slug      string
	dryRun    bool
	checkMode bool
}

type consolidateReport struct {
	Status     string           `json:"status"`
	Branch     string           `json:"branch"`
	BranchKind scope.BranchKind `json:"branch_kind"`
	Slug       string           `json:"slug"`
	Path       string           `json:"path"`
	Category   string           `json:"category,omitempty"`
	Written    bool             `json:"written"`
	Noop       bool             `json:"noop"`
	DryRun     bool             `json:"dry_run,omitempty"`
	Content    string           `json:"content,omitempty"`
}

func parseConsolidateArgs(args []string) (consolidateCLIArgs, error) {
	var (
		out          consolidateCLIArgs
		seenCategory bool
		seenSlug     bool
	)

	extract := func(arg, flagName string, idx *int) (string, error) {
		if arg == flagName {
			if *idx+1 >= len(args) {
				return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag %s requires an argument", flagName))
			}
			*idx++
			return args[*idx], nil
		}
		return strings.TrimPrefix(arg, flagName+"="), nil
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--breaking":
			out.breaking = true
		case arg == "--dry-run":
			out.dryRun = true
		case arg == "--check":
			out.checkMode = true
		case arg == "--summary" || strings.HasPrefix(arg, "--summary="):
			val, err := extract(arg, "--summary", &i)
			if err != nil {
				return consolidateCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return consolidateCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --summary requires a non-empty value")
			}
			out.summaries = append(out.summaries, val)
		case arg == "--category" || strings.HasPrefix(arg, "--category="):
			if seenCategory {
				return consolidateCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --category")
			}
			val, err := extract(arg, "--category", &i)
			if err != nil {
				return consolidateCLIArgs{}, err
			}
			norm, err := changelog.NormalizeCategory(val)
			if err != nil {
				return consolidateCLIArgs{}, err
			}
			out.category = norm
			seenCategory = true
		case arg == "--issue" || strings.HasPrefix(arg, "--issue="):
			val, err := extract(arg, "--issue", &i)
			if err != nil {
				return consolidateCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return consolidateCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --issue requires a non-empty value")
			}
			out.issues = append(out.issues, val)
		case arg == "--slug" || strings.HasPrefix(arg, "--slug="):
			if seenSlug {
				return consolidateCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --slug")
			}
			val, err := extract(arg, "--slug", &i)
			if err != nil {
				return consolidateCLIArgs{}, err
			}
			if _, err := changelog.FragmentRelPath(val); err != nil {
				return consolidateCLIArgs{}, err
			}
			out.slug = val
			seenSlug = true
		case strings.HasPrefix(arg, "-"):
			return consolidateCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for consolidate", arg))
		default:
			return consolidateCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unexpected positional argument %q for consolidate", arg))
		}
	}

	if !seenCategory {
		out.category = "Changed"
	}
	if out.checkMode && (len(out.summaries) > 0 || out.dryRun) {
		return consolidateCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --check cannot be combined with --summary or --dry-run")
	}
	return out, nil
}

func runConsolidate(ctx *Context, args []string) error {
	cliArgs, err := parseConsolidateArgs(args)
	if err != nil {
		return err
	}

	workDir := ctx.WorkDir
	if workDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return errcode.Wrap(errcode.ErrInternal, "get working directory", err)
		}
		workDir = wd
	}

	repo, err := gitprobe.DiscoverRepo(workDir)
	if err != nil {
		return err
	}

	eff, err := config.LoadEffective(repo.Root, config.Overrides{
		TargetRef: prefetchDeliveryTargetRef(repo),
	})
	if err != nil {
		return err
	}

	probeRes, err := gitprobe.Probe(repo, gitprobe.Options{
		TargetRef:       eff.TargetRef,
		ManagedPrefixes: scope.ManagedPrefixes(eff.Repo),
		HistoryPaths:    []string{".mdf/config.yaml"},
	})
	if err != nil {
		return err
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

	slug := cliArgs.slug
	if slug == "" {
		slug = deriveDeliverySlug(probeRes.Branch)
	}
	relPath, err := changelog.FragmentRelPath(slug)
	if err != nil {
		return err
	}

	// Refuse non-read-only writes on permanent (trunk/support) or deploy worktrees.
	if !cliArgs.dryRun && !cliArgs.checkMode {
		if proj.BranchKind == scope.BranchPermanent || proj.BranchKind == scope.BranchDeploy {
			return errcode.New(errcode.ErrWorktreeProtected, fmt.Sprintf("cannot write daily change fragment on %s branch/worktree", proj.BranchKind))
		}
	}

	fullPath := filepath.Join(repo.Root, filepath.FromSlash(relPath))
	existing, readErr := os.ReadFile(fullPath)
	exists := readErr == nil
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("read existing fragment %q", relPath), readErr)
	}

	rep := consolidateReport{
		Branch:     probeRes.Branch,
		BranchKind: proj.BranchKind,
		Slug:       slug,
		Path:       relPath,
		DryRun:     cliArgs.dryRun,
	}

	switch {
	case cliArgs.checkMode:
		if !exists {
			if len(gitprobe.DiffTree(probeRes.B, probeRes.W)) == 0 {
				rep.Status = "skipped_empty"
			} else {
				rep.Status = "missing"
			}
			rep.Noop = true
		} else {
			if diags := changelog.ValidateChangeFile(relPath, existing); len(diags) > 0 {
				return changelog.ErrorFromDiagnostics(relPath, diags)
			}
			parsed, pErr := changelog.ParseFragment(slug, existing)
			if pErr != nil {
				return pErr
			}
			rep.Status = "valid"
			rep.Category = parsed.Category
			rep.Noop = true
		}
	case len(cliArgs.summaries) == 0:
		if exists {
			if diags := changelog.ValidateChangeFile(relPath, existing); len(diags) > 0 {
				return changelog.ErrorFromDiagnostics(relPath, diags)
			}
			parsed, pErr := changelog.ParseFragment(slug, existing)
			if pErr != nil {
				return pErr
			}
			rep.Status = "up_to_date"
			rep.Category = parsed.Category
			rep.Written = false
			rep.Noop = true
		} else if len(gitprobe.DiffTree(probeRes.B, probeRes.W)) == 0 {
			rep.Status = "skipped_empty"
			rep.Written = false
			rep.Noop = true
		} else {
			rep.Status = "skipped_no_summary"
			rep.Written = false
			rep.Noop = true
		}
	default:
		frag := changelog.Fragment{
			Slug:      slug,
			Category:  cliArgs.category,
			Issues:    cliArgs.issues,
			Breaking:  cliArgs.breaking,
			Summaries: cliArgs.summaries,
		}
		formatted, fErr := changelog.FormatFragment(frag)
		if fErr != nil {
			return fErr
		}
		if diags := changelog.ValidateChangeFile(relPath, formatted); len(diags) > 0 {
			return changelog.ErrorFromDiagnostics(relPath, diags)
		}
		rep.Category = cliArgs.category
		if cliArgs.dryRun {
			rep.Status = "dry_run"
			rep.Written = false
			rep.Noop = exists && bytes.Equal(existing, formatted)
			rep.Content = string(formatted)
		} else {
			writtenRel, written, wErr := changelog.WriteFragmentIdempotent(repo.Root, slug, formatted)
			if wErr != nil {
				return wErr
			}
			rep.Path = writtenRel
			rep.Written = written
			rep.Noop = !written
			if written {
				rep.Status = "written"
			} else {
				rep.Status = "up_to_date"
			}
		}
	}

	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "consolidate",
		OK:            true,
		Data:          rep,
		Warnings:      collectStatusWarnings(probeRes.BaseState, eff.TargetRef, proj.BaseConfigCorrupted),
	}
	if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}
