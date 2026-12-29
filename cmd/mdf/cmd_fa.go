package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/no7mks/mdf/internal/check"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/fact"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

func init() {
	const (
		summary = "执行双视图增量事实审阅、确定性快检（--quick）或审阅通过落账（--record-clean）"
		usage   = "mdf fa [--against <ref>] [--quick] [--read-only] [--record-clean [--note <text>]] [--candidate <worktree|head>] [--model <hint>] [--output <path>]"
	)
	Register(Command{
		Name:    "fa",
		Group:   "quality",
		Summary: summary,
		Usage:   usage,
		Run: func(ctx *Context, args []string) error {
			return runFA(ctx, args)
		},
	})
	Register(Command{
		Name:    "fact-audit",
		Group:   "quality",
		Summary: summary + "（fa 规范别名）",
		Usage:   strings.ReplaceAll(usage, "mdf fa", "mdf fact-audit"),
		Run: func(ctx *Context, args []string) error {
			return runFA(ctx, args)
		},
	})
}

type faCLIArgs struct {
	against         string
	explicitAgainst bool
	quick           bool
	readOnly        bool
	recordClean     bool
	note            string
	seenNote        bool
	candidate       fact.Candidate
	modelHint       string
	output          string
}

func extractFlagValue(args []string, arg, flagName string, idx *int) (string, error) {
	if arg == flagName {
		if *idx+1 >= len(args) {
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag %s requires an argument", flagName))
		}
		*idx++
		return args[*idx], nil
	}
	return strings.TrimPrefix(arg, flagName+"="), nil
}

func parseFactCandidate(raw string) (fact.Candidate, error) {
	switch raw {
	case string(fact.CandidateWorktree):
		return fact.CandidateWorktree, nil
	case string(fact.CandidateHead):
		return fact.CandidateHead, nil
	default:
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag --candidate must be 'worktree' or 'head', got %q", raw))
	}
}

func parseFAArgs(args []string) (faCLIArgs, error) {
	var (
		out         faCLIArgs
		seenAgainst bool
		seenCand    bool
		seenModel   bool
		seenOutput  bool
		rawCand     string
	)

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--quick":
			out.quick = true
		case arg == "--read-only":
			out.readOnly = true
		case arg == "--record-clean":
			out.recordClean = true
		case arg == "--against" || strings.HasPrefix(arg, "--against="):
			if seenAgainst {
				return faCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --against")
			}
			val, err := extractFlagValue(args, arg, "--against", &i)
			if err != nil {
				return faCLIArgs{}, err
			}
			out.against = val
			out.explicitAgainst = true
			seenAgainst = true
		case arg == "--note" || strings.HasPrefix(arg, "--note="):
			if out.seenNote {
				return faCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --note")
			}
			val, err := extractFlagValue(args, arg, "--note", &i)
			if err != nil {
				return faCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return faCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --note requires a non-empty value")
			}
			out.note = val
			out.seenNote = true
		case arg == "--candidate" || strings.HasPrefix(arg, "--candidate="):
			if seenCand {
				return faCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --candidate")
			}
			val, err := extractFlagValue(args, arg, "--candidate", &i)
			if err != nil {
				return faCLIArgs{}, err
			}
			rawCand = val
			seenCand = true
		case arg == "--model" || strings.HasPrefix(arg, "--model="):
			if seenModel {
				return faCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --model")
			}
			val, err := extractFlagValue(args, arg, "--model", &i)
			if err != nil {
				return faCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return faCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --model requires a non-empty value")
			}
			out.modelHint = val
			seenModel = true
		case arg == "--output" || strings.HasPrefix(arg, "--output="):
			if seenOutput {
				return faCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --output")
			}
			val, err := extractFlagValue(args, arg, "--output", &i)
			if err != nil {
				return faCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return faCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --output requires a non-empty path")
			}
			out.output = val
			seenOutput = true
		case strings.HasPrefix(arg, "-"):
			return faCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for fa", arg))
		default:
			return faCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unexpected positional argument %q for fa", arg))
		}
	}

	if seenAgainst {
		if err := config.ValidateTargetRef(out.against); err != nil {
			return faCLIArgs{}, err
		}
	}
	if seenCand {
		cand, err := parseFactCandidate(rawCand)
		if err != nil {
			return faCLIArgs{}, err
		}
		out.candidate = cand
	} else {
		out.candidate = fact.CandidateWorktree
	}
	if out.seenNote && !out.recordClean {
		return faCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --note requires --record-clean")
	}
	if out.recordClean && (out.explicitAgainst || out.quick || out.readOnly) {
		return faCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --record-clean cannot be combined with --against, --quick, or --read-only")
	}
	return out, nil
}

func runFA(ctx *Context, args []string) error {
	return runFAWithHook(ctx, args, nil)
}

func runFAWithHook(ctx *Context, args []string, afterProbe func(repoRoot string)) error {
	cliArgs, err := parseFAArgs(args)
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

	readOnly := cliArgs.readOnly || cliArgs.explicitAgainst || cliArgs.quick
	var absOutput string
	if cliArgs.output != "" {
		absOutput, err = fact.ValidateOutputPath(cliArgs.output, repo, readOnly)
		if err != nil {
			return err
		}
	}

	targetOverride := cliArgs.against
	if !cliArgs.explicitAgainst {
		targetOverride = prefetchDeliveryTargetRef(repo)
	}

	eff, err := config.LoadEffective(repo.Root, config.Overrides{
		TargetRef: targetOverride,
		ModelHint: cliArgs.modelHint,
	})
	if err != nil {
		return err
	}

	probeRes, err := gitprobe.Probe(repo, gitprobe.Options{
		TargetRef:            eff.TargetRef,
		PreferRemoteTracking: preferRemoteTrackingTarget(eff, cliArgs.explicitAgainst),
		ManagedPrefixes:      scope.ManagedPrefixes(eff.Repo),
		CommittedOnly:        cliArgs.candidate == fact.CandidateHead,
		HistoryPaths:         []string{".mdf/config.yaml"},
	})
	if err != nil {
		return err
	}
	if cliArgs.explicitAgainst {
		if err := gitprobe.BaseStateError(probeRes.BaseState, eff.TargetRef); err != nil {
			return err
		}
	}
	if afterProbe != nil {
		afterProbe(repo.Root)
	}

	// Fresh single-invocation view-isolated BlobLoader (zero global state, zero disk locks).
	loader := fact.NewBlobLoader(repo.Root, probeRes, nil)

	var (
		proj          scope.Projection
		cfgT          config.RepoConfig
		cfgB          config.RepoConfig
		baseValid     bool
		baseCorrupted bool
	)
	if cliArgs.quick || cliArgs.recordClean {
		baseCfgBytes, baseCfgExists := probeRes.HistoryBlobs["B:.mdf/config.yaml"]
		headCfgBytes, headCfgExists := probeRes.HistoryBlobs["H:.mdf/config.yaml"]
		proj = scope.Project(scope.ProjectInput{
			RepoRoot:         repo.Root,
			Config:           eff.Repo,
			BaseConfigBytes:  baseCfgBytes,
			BaseConfigExists: baseCfgExists,
			HeadConfigBytes:  headCfgBytes,
			HeadConfigExists: headCfgExists,
			Probe:            probeRes,
		})
		cfgT, cfgB, baseValid, baseCorrupted, err = fact.ResolveConfigs(probeRes, eff.Repo, cliArgs.candidate, loader)
		if err != nil {
			return err
		}
		if cErr := loader.ConcurrentErr(); cErr != nil {
			return cErr
		}
	}

	opts := fact.Options{
		Repo:            repo,
		EffectiveConfig: eff,
		Probe:           probeRes,
		Projection:      proj,
		DeliverySlug:    deriveDeliverySlug(probeRes.Branch),
		Candidate:       cliArgs.candidate,
		ReadOnly:        readOnly,
		Quick:           cliArgs.quick,
		ExplicitAgainst: cliArgs.explicitAgainst,
		ModelHint:       cliArgs.modelHint,
		Loader:          loader,
	}

	var (
		report fact.AuditReport
		hint   *dispatch.Hint
	)
	switch {
	case cliArgs.quick:
		_, chkIdx, chkErr := runCandidateModeBranchCheck(cfgT, cfgB, baseValid, probeRes, proj, cliArgs.candidate, loader)
		if chkErr != nil {
			return chkErr
		}
		opts.TargetTreeIndex = chkIdx
		report, err = fact.QuickAudit(opts)
		if err != nil {
			return err
		}
	case cliArgs.recordClean:
		_, chkIdx, chkErr := runCandidateModeBranchCheck(cfgT, cfgB, baseValid, probeRes, proj, cliArgs.candidate, loader)
		if chkErr != nil {
			return chkErr
		}
		opts.TargetTreeIndex = chkIdx
		report, err = fact.RecordClean(opts, cliArgs.note)
		if err != nil {
			return err
		}
	default:
		report, hint, err = fact.Audit(opts)
		if err != nil {
			return err
		}
	}

	warnings := mergeVerifyWarnings(
		collectStatusWarnings(probeRes.BaseState, eff.TargetRef, proj.BaseConfigCorrupted || baseCorrupted || report.BaseConfigCorrupted),
		report.Warnings,
	)
	report.Warnings = nil

	if absOutput != "" {
		fullEnv := dispatch.Envelope{
			SchemaVersion: dispatch.SchemaVersion,
			Command:       "fact-audit",
			OK:            true,
			Data:          report,
			DispatchHint:  hint,
			Warnings:      warnings,
		}
		pktSHA, wErr := fact.WriteOutputPacket(absOutput, fullEnv)
		if wErr != nil {
			return wErr
		}
		env := dispatch.Envelope{
			SchemaVersion: dispatch.SchemaVersion,
			Command:       "fact-audit",
			OK:            true,
			Data:          fact.BuildOutputSummary(report, absOutput, pktSHA),
			DispatchHint:  hint,
			Warnings:      warnings,
		}
		if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
			return errcode.Wrap(errcode.ErrInternal, "write json output", err)
		}
		return nil
	}

	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "fact-audit",
		OK:            true,
		Data:          report,
		DispatchHint:  hint,
		Warnings:      warnings,
	}
	if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}

// runCandidateModeBranchCheck runs check.Run(ModeBranch) strictly isolated to candidate W or H
// (using cfg_T, targetTree, candidate CheckScope, and loader.CandidateReader), and unconditionally
// prioritizes loader.ConcurrentErr() on return regardless of whether check.Run returned nil or an error.
func runCandidateModeBranchCheck(
	cfgT, cfgB config.RepoConfig,
	baseValid bool,
	probeRes gitprobe.ProbeResult,
	proj scope.Projection,
	cand fact.Candidate,
	loader *fact.BlobLoader,
) (check.Report, *factindex.Index, error) {
	if err := loader.Prefetch(cand); err != nil {
		return check.Report{}, nil, err
	}
	targetTree := probeRes.W
	checkScope := proj.Worktree.Check
	if cand == fact.CandidateHead {
		targetTree = probeRes.H
		checkScope = proj.Head.Check
	}
	var baseCfgPtr *config.RepoConfig
	if baseValid {
		cp := cfgB
		baseCfgPtr = &cp
	}
	var treeIdx *factindex.Index
	chkRep, chkErr := check.Run(check.Input{
		Mode:         check.ModeBranch,
		Config:       cfgT,
		BaseConfig:   baseCfgPtr,
		BaseTree:     probeRes.B,
		TargetTree:   targetTree,
		OutTreeIndex: &treeIdx,
		CheckScope:   checkScope,
		ReadBlob:     loader.CandidateReader(cand),
		ReadBaseBlob: loader.BaseReader(),
	})
	// R1 hard invariant: check loader.ConcurrentErr() FIRST even when check.Run returned nil (lookupAnchors swallow)
	// or wrapped an inner error as ERR_INTERNAL.
	if cErr := loader.ConcurrentErr(); cErr != nil {
		return check.Report{}, nil, cErr
	}
	return chkRep, treeIdx, chkErr
}
