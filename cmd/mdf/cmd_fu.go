package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/fact"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

func init() {
	const (
		summary = "准备事实文档更新计划、复核已修订文档（--verify）或闭合受影响 check+fa（--close）"
		usage   = "mdf fu [--verify | --close [--note <text>]] [--against <ref>] [--candidate <worktree|head>] [--model <hint>] [<path>...]"
	)
	Register(Command{
		Name:    "fu",
		Group:   "quality",
		Summary: summary,
		Usage:   usage,
		Run: func(ctx *Context, args []string) error {
			return runFU(ctx, args)
		},
	})
	Register(Command{
		Name:    "fact-update",
		Group:   "quality",
		Summary: summary + "（fu 规范别名）",
		Usage:   strings.ReplaceAll(usage, "mdf fu", "mdf fact-update"),
		Run: func(ctx *Context, args []string) error {
			return runFU(ctx, args)
		},
	})
}

type fuCLIArgs struct {
	verifyMode      bool
	closeMode       bool
	note            string
	seenNote        bool
	against         string
	explicitAgainst bool
	candidate       fact.Candidate
	modelHint       string
	narrowPaths     []string
}

func parseFUArgs(args []string) (fuCLIArgs, error) {
	var (
		out         fuCLIArgs
		seenAgainst bool
		seenCand    bool
		seenModel   bool
		rawCand     string
		positional  bool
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
		if positional {
			out.narrowPaths = append(out.narrowPaths, arg)
			continue
		}
		if arg == "--" {
			positional = true
			continue
		}
		switch {
		case arg == "--verify":
			out.verifyMode = true
		case arg == "--close":
			out.closeMode = true
		case arg == "--against" || strings.HasPrefix(arg, "--against="):
			if seenAgainst {
				return fuCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --against")
			}
			val, err := extract(arg, "--against", &i)
			if err != nil {
				return fuCLIArgs{}, err
			}
			out.against = val
			out.explicitAgainst = true
			seenAgainst = true
		case arg == "--note" || strings.HasPrefix(arg, "--note="):
			if out.seenNote {
				return fuCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --note")
			}
			val, err := extract(arg, "--note", &i)
			if err != nil {
				return fuCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return fuCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --note requires a non-empty value")
			}
			out.note = val
			out.seenNote = true
		case arg == "--candidate" || strings.HasPrefix(arg, "--candidate="):
			if seenCand {
				return fuCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --candidate")
			}
			val, err := extract(arg, "--candidate", &i)
			if err != nil {
				return fuCLIArgs{}, err
			}
			rawCand = val
			seenCand = true
		case arg == "--model" || strings.HasPrefix(arg, "--model="):
			if seenModel {
				return fuCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --model")
			}
			val, err := extract(arg, "--model", &i)
			if err != nil {
				return fuCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return fuCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --model requires a non-empty value")
			}
			out.modelHint = val
			seenModel = true
		case strings.HasPrefix(arg, "-"):
			return fuCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for fu", arg))
		default:
			out.narrowPaths = append(out.narrowPaths, arg)
		}
	}

	if seenAgainst {
		if err := config.ValidateTargetRef(out.against); err != nil {
			return fuCLIArgs{}, err
		}
	}
	if seenCand {
		switch rawCand {
		case string(fact.CandidateWorktree):
			out.candidate = fact.CandidateWorktree
		case string(fact.CandidateHead):
			out.candidate = fact.CandidateHead
		default:
			return fuCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag --candidate must be 'worktree' or 'head', got %q", rawCand))
		}
	} else {
		out.candidate = fact.CandidateWorktree
	}
	if out.verifyMode && out.closeMode {
		return fuCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flags --verify and --close are mutually exclusive")
	}
	if out.seenNote && !out.closeMode {
		return fuCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --note requires --close")
	}
	if out.closeMode && out.explicitAgainst {
		return fuCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --close cannot be combined with --against")
	}
	if out.closeMode && len(out.narrowPaths) > 0 {
		return fuCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --close cannot be combined with narrow path arguments")
	}
	return out, nil
}

func runFU(ctx *Context, args []string) error {
	return runFUWithHook(ctx, args, nil)
}

func runFUWithHook(ctx *Context, args []string, afterProbe func(repoRoot string)) error {
	cliArgs, err := parseFUArgs(args)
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

	targetOverride := cliArgs.against
	if !cliArgs.explicitAgainst {
		targetOverride = prefetchDeliveryTargetRef(repo)
	}

	eff, err := config.LoadEffective(repo.Root, config.Overrides{
		TargetRef:   targetOverride,
		ModelHint:   cliArgs.modelHint,
		NarrowPaths: cliArgs.narrowPaths,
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
	if afterProbe != nil {
		afterProbe(repo.Root)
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

	// Protect deploy worktree from non-read-only fact-update operations.
	if proj.BranchKind == scope.BranchDeploy && !cliArgs.explicitAgainst {
		return errcode.New(errcode.ErrWorktreeProtected, "cannot run fact-update on protected deploy worktree")
	}

	// Fresh single-invocation view-isolated BlobLoader (zero global state, zero disk locks).
	loader := fact.NewBlobLoader(repo.Root, probeRes, nil)

	cfgT, cfgB, baseValid, baseCorrupted, err := fact.ResolveConfigs(probeRes, eff.Repo, cliArgs.candidate, loader)
	if err != nil {
		return err
	}
	if cErr := loader.ConcurrentErr(); cErr != nil {
		return cErr
	}

	chkRep, chkErr := runCandidateModeBranchCheck(cfgT, cfgB, baseValid, probeRes, proj, cliArgs.candidate, loader)

	opts := fact.Options{
		Repo:            repo,
		EffectiveConfig: eff,
		Probe:           probeRes,
		Projection:      proj,
		DeliverySlug:    deriveDeliverySlug(probeRes.Branch),
		Candidate:       cliArgs.candidate,
		ReadOnly:        cliArgs.explicitAgainst || cliArgs.verifyMode,
		ExplicitAgainst: cliArgs.explicitAgainst,
		ModelHint:       cliArgs.modelHint,
		NarrowPaths:     cliArgs.narrowPaths,
		Loader:          loader,
	}

	var (
		data     any
		hint     *dispatch.Hint
		repWarns []string
	)
	switch {
	case cliArgs.verifyMode:
		if chkErr != nil {
			return chkErr
		}
		rep, h, aErr := fact.Audit(opts)
		if aErr != nil {
			return aErr
		}
		rep.Mode = "verify"
		repWarns = rep.Warnings
		rep.Warnings = nil
		data = rep
		hint = h
	case cliArgs.closeMode:
		if chkErr != nil {
			return chkErr
		}
		rep, rErr := fact.RecordClean(opts, cliArgs.note)
		if rErr != nil {
			return rErr
		}
		rep.Mode = "close"
		repWarns = rep.Warnings
		rep.Warnings = nil
		data = rep
	default:
		var findings []fact.CheckFinding
		if chkErr != nil {
			// Ordinary check violations are surfaced in UpdatePlan; concurrent mismatch (ERR_FACT_FAILED)
			// and ordinary I/O (ERR_INTERNAL) must still fail immediately.
			code, ok := errcode.CodeOf(chkErr)
			if !ok || code != errcode.ErrCheckFailed {
				return chkErr
			}
			findings = make([]fact.CheckFinding, len(chkRep.Findings))
			for i, f := range chkRep.Findings {
				findings[i] = fact.CheckFinding{
					Rule:    string(f.Rule),
					Path:    f.Path,
					Line:    f.Line,
					Message: f.Message,
				}
			}
		}
		plan, h, pErr := fact.PrepareUpdate(opts, findings)
		if pErr != nil {
			return pErr
		}
		repWarns = plan.Warnings
		plan.Warnings = nil
		data = plan
		hint = h
	}

	warnings := mergeVerifyWarnings(
		collectStatusWarnings(probeRes.BaseState, eff.TargetRef, proj.BaseConfigCorrupted || baseCorrupted),
		repWarns,
	)

	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "fact-update",
		OK:            true,
		Data:          data,
		DispatchHint:  hint,
		Warnings:      warnings,
	}
	if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}
