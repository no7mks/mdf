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
	Register(Command{
		Name:    "check",
		Group:   "quality",
		Summary: "执行确定性结构、链接、覆盖与 CHANGELOG 静态检查",
		Usage:   "mdf check [--full|--strict] [--against <ref>]",
		Run: func(ctx *Context, args []string) error {
			return runCheck(ctx, "check", args)
		},
	})
	Register(Command{
		Name:    "validate",
		Group:   "quality",
		Summary: "执行全仓确定性静态检查（等价 mdf check --full）",
		Usage:   "mdf validate [--full|--strict] [--against <ref>]",
		Run: func(ctx *Context, args []string) error {
			return runCheck(ctx, "validate", args)
		},
	})
}

func parseCheckArgs(cmdName string, args []string) (check.Mode, string, error) {
	mode := check.ModeBranch
	if cmdName == "validate" {
		mode = check.ModeFull
	}
	var against string
	seenAgainst := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--full" || arg == "--strict":
			mode = check.ModeFull
		case arg == "--against":
			if seenAgainst {
				return "", "", errcode.New(errcode.ErrInvalidUsage, "duplicate flag --against")
			}
			if i+1 >= len(args) {
				return "", "", errcode.New(errcode.ErrInvalidUsage, "flag --against requires a <ref> argument")
			}
			i++
			against = args[i]
			seenAgainst = true
		case strings.HasPrefix(arg, "--against="):
			if seenAgainst {
				return "", "", errcode.New(errcode.ErrInvalidUsage, "duplicate flag --against")
			}
			against = strings.TrimPrefix(arg, "--against=")
			seenAgainst = true
		case strings.HasPrefix(arg, "-"):
			return "", "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for %s", arg, cmdName))
		default:
			return "", "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unexpected positional argument %q for %s", arg, cmdName))
		}
	}
	if seenAgainst {
		if err := config.ValidateTargetRef(against); err != nil {
			return "", "", err
		}
	}
	return mode, against, nil
}

func runCheck(ctx *Context, cmdName string, args []string) error {
	mode, againstRef, err := parseCheckArgs(cmdName, args)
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

	targetOverride := againstRef
	if targetOverride == "" {
		targetOverride = prefetchDeliveryTargetRef(repo)
	}
	eff, err := config.LoadEffective(repo.Root, config.Overrides{TargetRef: targetOverride})
	if err != nil {
		return err
	}

	probeRes, err := gitprobe.Probe(repo, gitprobe.Options{
		TargetRef:            eff.TargetRef,
		PreferRemoteTracking: preferRemoteTrackingTarget(eff, againstRef != ""),
		ManagedPrefixes:      scope.ManagedPrefixes(eff.Repo),
		HistoryPaths:         []string{".mdf/config.yaml"},
	})
	if err != nil {
		return err
	}
	if againstRef != "" {
		if err := gitprobe.BaseStateError(probeRes.BaseState, eff.TargetRef); err != nil {
			return err
		}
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

	var baseCfgPtr *config.RepoConfig
	if baseCfgExists {
		if parsed, parseErr := config.ParseRepoConfigBytes(baseCfgBytes); parseErr == nil {
			baseCfgPtr = &parsed
		}
	} else {
		bEntry, bOK := probeRes.B.Get(".mdf/config.yaml")
		wEntry, wOK := probeRes.W.Get(".mdf/config.yaml")
		if bOK && wOK && bEntry.OID == wEntry.OID {
			cfgCopy := eff.Repo
			baseCfgPtr = &cfgCopy
		}
	}

	var (
		baseReader   factindex.BlobReader
		prefetchDone chan struct{}
		prefetchErr  error
	)
	if mode == check.ModeBranch && !proj.Worktree.Check.EmptyScope && hasModifiedCheckedMarkdown(probeRes.B, probeRes.W, eff.Repo) {
		loader := fact.NewBlobLoader(repo.Root, probeRes, nil)
		prefetchDone = make(chan struct{})
		go func() {
			defer close(prefetchDone)
			prefetchErr = loader.Prefetch(fact.CandidateWorktree)
		}()
		rawBase := loader.BaseReader()
		baseReader = func(p string) ([]byte, error) {
			<-prefetchDone
			if prefetchErr != nil {
				return nil, prefetchErr
			}
			return rawBase(p)
		}
	}

	report, err := check.Run(check.Input{
		Mode:         mode,
		Config:       eff.Repo,
		BaseConfig:   baseCfgPtr,
		BaseTree:     probeRes.B,
		TargetTree:   probeRes.W,
		CheckScope:   proj.Worktree.Check,
		ReadBlob:     factindex.FSBlobReader(repo.Root, probeRes.W),
		ReadBaseBlob: baseReader,
	})
	if prefetchDone != nil {
		<-prefetchDone
		if prefetchErr != nil {
			return prefetchErr
		}
	}
	if err != nil {
		return err
	}

	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "check",
		OK:            true,
		Data:          report,
		Warnings:      collectStatusWarnings(probeRes.BaseState, eff.TargetRef, proj.BaseConfigCorrupted),
	}
	if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}

func hasModifiedCheckedMarkdown(baseTree, targetTree gitprobe.TreeView, cfg config.RepoConfig) bool {
	for _, d := range gitprobe.DiffTree(baseTree, targetTree) {
		if d.FromExist && d.ToExist &&
			d.From.OID != d.To.OID &&
			factindex.IsRegularMode(d.From.Mode) && factindex.IsRegularMode(d.To.Mode) &&
			strings.HasSuffix(d.Path, ".md") {
			p := d.Path
			// Keep changes/** so removed anchors inside OrdinaryCheckDocs stay checked.
			if p == "docs/context/adr" || strings.HasPrefix(p, "docs/context/adr/") {
				if !scope.MatchesAnyPrefix(p, cfg.Contracts) && !scope.MatchesAnyPrefix(p, cfg.ReviewRules) {
					explicit := false
					for _, mc := range cfg.Modules {
						if scope.MatchesAnyPrefix(p, mc.Docs) {
							explicit = true
							break
						}
					}
					if !explicit {
						continue
					}
				}
			}
			return true
		}
	}
	return false
}
