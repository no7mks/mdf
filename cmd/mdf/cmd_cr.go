package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/review"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/store"
)

func init() {
	const (
		summary = "执行增量对抗代码审查打包、结果落账（--record）或只读门禁核验（--check）"
		usage   = "mdf cr [--against <ref>] [--read-only] [--output <path>] [--candidate <worktree|head>] [--reviewers <n>] [--model <hint>] [--full] [<path>...]\n" +
			"mdf cr --record <file|-> [--against <ref>] [--candidate <worktree|head>]\n" +
			"mdf cr --check [--against <ref>] [--candidate <worktree|head>]"
	)
	Register(Command{
		Name:    "cr",
		Group:   "quality",
		Summary: summary,
		Usage:   usage,
		Run: func(ctx *Context, args []string) error {
			return runCR(ctx, args)
		},
	})
	Register(Command{
		Name:    "code-review",
		Group:   "quality",
		Summary: summary + "（cr 规范别名）",
		Usage:   strings.ReplaceAll(usage, "mdf cr", "mdf code-review"),
		Run: func(ctx *Context, args []string) error {
			return runCR(ctx, args)
		},
	})
}

type crCLIArgs struct {
	against           string
	explicitAgainst   bool
	readOnly          bool
	output            string
	candidate         review.Candidate
	reviewers         int
	explicitReviewers bool
	modelHint         string
	full              bool
	recordPath        string
	recordMode        bool
	checkMode         bool
	narrowPaths       []string
}

func parseCRArgs(args []string) (crCLIArgs, error) {
	var (
		out         crCLIArgs
		seenAgainst bool
		seenOutput  bool
		seenCand    bool
		seenRev     bool
		seenModel   bool
		seenRecord  bool
		rawCand     string
		rawRev      string
		positional  bool
	)

	readValue := func(flagName string, idx *int) (string, error) {
		if *idx+1 >= len(args) {
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag %s requires an argument", flagName))
		}
		*idx++
		return args[*idx], nil
	}

	extract := func(arg, flagName string, idx *int) (string, error) {
		if arg == flagName {
			return readValue(flagName, idx)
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
		case arg == "--read-only":
			out.readOnly = true
		case arg == "--full":
			out.full = true
		case arg == "--check":
			out.checkMode = true
		case arg == "--against" || strings.HasPrefix(arg, "--against="):
			if seenAgainst {
				return crCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --against")
			}
			val, err := extract(arg, "--against", &i)
			if err != nil {
				return crCLIArgs{}, err
			}
			out.against = val
			out.explicitAgainst = true
			seenAgainst = true
		case arg == "--output" || strings.HasPrefix(arg, "--output="):
			if seenOutput {
				return crCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --output")
			}
			val, err := extract(arg, "--output", &i)
			if err != nil {
				return crCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return crCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --output requires a non-empty path")
			}
			out.output = val
			seenOutput = true
		case arg == "--candidate" || strings.HasPrefix(arg, "--candidate="):
			if seenCand {
				return crCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --candidate")
			}
			val, err := extract(arg, "--candidate", &i)
			if err != nil {
				return crCLIArgs{}, err
			}
			rawCand = val
			seenCand = true
		case arg == "--reviewers" || strings.HasPrefix(arg, "--reviewers="):
			if seenRev {
				return crCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --reviewers")
			}
			val, err := extract(arg, "--reviewers", &i)
			if err != nil {
				return crCLIArgs{}, err
			}
			rawRev = val
			seenRev = true
		case arg == "--model" || strings.HasPrefix(arg, "--model="):
			if seenModel {
				return crCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --model")
			}
			val, err := extract(arg, "--model", &i)
			if err != nil {
				return crCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return crCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --model requires a non-empty value")
			}
			out.modelHint = val
			seenModel = true
		case arg == "--record" || strings.HasPrefix(arg, "--record="):
			if seenRecord {
				return crCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --record")
			}
			val, err := extract(arg, "--record", &i)
			if err != nil {
				return crCLIArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return crCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --record requires a file path or '-'")
			}
			out.recordPath = val
			out.recordMode = true
			seenRecord = true
		case strings.HasPrefix(arg, "-"):
			return crCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for cr", arg))
		default:
			out.narrowPaths = append(out.narrowPaths, arg)
		}
	}

	if seenAgainst {
		if err := config.ValidateTargetRef(out.against); err != nil {
			return crCLIArgs{}, err
		}
	}
	if seenCand {
		switch rawCand {
		case string(review.CandidateWorktree):
			out.candidate = review.CandidateWorktree
		case string(review.CandidateHead):
			out.candidate = review.CandidateHead
		default:
			return crCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag --candidate must be 'worktree' or 'head', got %q", rawCand))
		}
	} else {
		out.candidate = review.CandidateWorktree
	}
	if seenRev {
		n, err := strconv.Atoi(rawRev)
		if err != nil || n < 1 {
			return crCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag --reviewers must be an integer >= 1, got %q", rawRev))
		}
		out.reviewers = n
		out.explicitReviewers = true
	}

	if out.recordMode && out.checkMode {
		return crCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flags --record and --check are mutually exclusive")
	}
	if out.recordMode || out.checkMode {
		if out.readOnly || seenOutput || out.full || seenRev || seenModel || len(out.narrowPaths) > 0 {
			return crCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "--record and --check cannot be combined with --read-only, --output, --full, --reviewers, --model, or path arguments")
		}
	}
	return out, nil
}

func runCR(ctx *Context, args []string) error {
	return runCRWithStdin(ctx, args, os.Stdin)
}

func runCRWithStdin(ctx *Context, args []string, stdin io.Reader) error {
	cliArgs, err := parseCRArgs(args)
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

	var absOutput string
	if cliArgs.output != "" {
		absOutput, err = review.ValidateOutputPath(cliArgs.output, repo, cliArgs.readOnly)
		if err != nil {
			return err
		}
	}

	var recordInput review.RecordInput
	if cliArgs.recordMode {
		recordInput, err = loadRecordInput(cliArgs.recordPath, stdin)
		if err != nil {
			return err
		}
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

	runCtx := context.Background()
	var (
		prewarmed         *review.PrewarmedBatchReader
		preloadedState    *review.LoadedReviewState
		onBeforeWave2Hash func(gitprobe.Wave1Snapshot)
	)
	if !cliArgs.recordMode && !cliArgs.checkMode && cliArgs.candidate != review.CandidateHead {
		prewarmed = review.NewPrewarmedBatchReader()
		defer prewarmed.Close()
		onBeforeWave2Hash = func(snap gitprobe.Wave1Snapshot) {
			if !hasGuaranteedBatchObject(snap, eff) {
				return
			}
			if !cliArgs.readOnly && !cliArgs.full {
				loaded := review.LoadReviewStateReadOnly(repo.CommonDir, deriveDeliverySlug(snap.Branch))
				preloadedState = &loaded
				if loaded.Err != nil || loaded.State.LastReviewed != nil {
					return
				}
			}
			_ = prewarmed.Start(runCtx, repo.Root)
		}
	}

	probeRes, err := gitprobe.Probe(repo, gitprobe.Options{
		TargetRef:            eff.TargetRef,
		PreferRemoteTracking: preferRemoteTrackingTarget(eff, cliArgs.explicitAgainst),
		ManagedPrefixes:      scope.ManagedPrefixes(eff.Repo),
		CommittedOnly:        cliArgs.candidate == review.CandidateHead,
		HistoryPaths:         []string{".mdf/config.yaml"},
		OnBeforeWave2Hash:    onBeforeWave2Hash,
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

	opts := review.Options{
		Repo:              repo,
		EffectiveConfig:   eff,
		Probe:             probeRes,
		Projection:        proj,
		DeliverySlug:      deriveDeliverySlug(probeRes.Branch),
		Candidate:         cliArgs.candidate,
		ReadOnly:          cliArgs.readOnly,
		Full:              cliArgs.full,
		OutputPath:        absOutput,
		Reviewers:         cliArgs.reviewers,
		ExplicitReviewers: cliArgs.explicitReviewers,
		ModelHint:         cliArgs.modelHint,
		ExplicitAgainst:   cliArgs.explicitAgainst,
		PreloadedState:    preloadedState,
	}
	if prewarmed != nil {
		opts.BatchReader = prewarmed
	}

	var (
		report review.Report
		hint   *dispatch.Hint
		runErr error
	)
	switch {
	case cliArgs.recordMode:
		report, hint, runErr = review.Record(runCtx, opts, recordInput)
	case cliArgs.checkMode:
		report, hint, runErr = review.CheckGate(runCtx, opts)
	default:
		report, hint, runErr = review.Run(runCtx, opts)
	}

	warnings := mergeVerifyWarnings(
		collectStatusWarnings(probeRes.BaseState, eff.TargetRef, proj.BaseConfigCorrupted),
		report.Warnings,
	)
	report.Warnings = nil

	if runErr != nil {
		// Emit structured stdout JSON ONLY for business ERR_REVIEW_BLOCKED; all rejection/internal errors keep stdout == "".
		if code, ok := errcode.CodeOf(runErr); ok && code == review.ErrReviewBlocked {
			if writeErr := writeCREnvelope(ctx.Stdout, false, report, hint, warnings); writeErr != nil {
				return writeErr
			}
		}
		return runErr
	}

	if absOutput != "" {
		fullEnv := dispatch.Envelope{
			SchemaVersion: dispatch.SchemaVersion,
			Command:       "code-review",
			OK:            true,
			Data:          report,
			DispatchHint:  hint,
			Warnings:      warnings,
		}
		pktSHA, err := review.WriteOutputPacket(absOutput, fullEnv)
		if err != nil {
			return err
		}
		return writeCREnvelope(ctx.Stdout, true, review.BuildOutputSummary(report, absOutput, pktSHA), hint, warnings)
	}

	return writeCREnvelope(ctx.Stdout, true, report, hint, warnings)
}

func writeCREnvelope(w io.Writer, ok bool, data any, hint *dispatch.Hint, warnings []string) error {
	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "code-review",
		OK:            ok,
		Data:          data,
		DispatchHint:  hint,
		Warnings:      warnings,
	}
	if err := dispatch.WriteJSON(w, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}

func loadRecordInput(path string, stdin io.Reader) (review.RecordInput, error) {
	if path == "-" {
		return review.DecodeRecordInput(stdin)
	}
	st, err := os.Stat(path)
	if err != nil {
		return review.RecordInput{}, errcode.Wrap(errcode.ErrInvalidUsage, fmt.Sprintf("cannot access --record file %q", path), err)
	}
	if st.IsDir() {
		return review.RecordInput{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("--record path %q is a directory", path))
	}
	f, err := os.Open(path)
	if err != nil {
		return review.RecordInput{}, errcode.Wrap(errcode.ErrInvalidUsage, fmt.Sprintf("cannot open --record file %q", path), err)
	}
	defer f.Close()
	return review.DecodeRecordInput(f)
}

// prefetchDeliveryTargetRef reads <GitDir>/HEAD in pure Go (zero extra git calls) and looks up
// "worktree".target_ref from <CommonDir>/mdf/deliveries/<slug>.json when present and valid.
// Missing or corrupted state silently falls back to empty (letting RepoConfig.Trunk take effect).
func prefetchDeliveryTargetRef(repo gitprobe.RepoInfo) string {
	if repo.GitDir == "" || repo.CommonDir == "" {
		return ""
	}
	rawHead, err := os.ReadFile(filepath.Join(repo.GitDir, "HEAD"))
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(strings.SplitN(string(rawHead), "\n", 2)[0])
	if !strings.HasPrefix(line, "ref:") {
		return ""
	}
	ref := strings.TrimSpace(strings.TrimPrefix(line, "ref:"))
	if !strings.HasPrefix(ref, "refs/heads/") {
		return ""
	}
	branch := strings.TrimPrefix(ref, "refs/heads/")
	slug := deriveDeliverySlug(branch)
	if slug == "" {
		return ""
	}
	exists, _, err := store.StatSlug(repo.CommonDir, slug)
	if err != nil || !exists {
		return ""
	}
	st, err := store.Open(repo.CommonDir, slug)
	if err != nil {
		return ""
	}
	raw, sectionExists, corrupted, err := st.ReadSection("worktree")
	if err != nil || corrupted || !sectionExists || len(raw) == 0 {
		return ""
	}
	var wt struct {
		TargetRef string `json:"target_ref"`
	}
	if err := json.Unmarshal(raw, &wt); err != nil {
		return ""
	}
	if wt.TargetRef == "" || config.ValidateTargetRef(wt.TargetRef) != nil {
		return ""
	}
	return wt.TargetRef
}

// preferRemoteTrackingTarget reports whether read-only/delivery probes should prefer
// local refs/remotes/origin/<target_ref> over local refs/heads/<target_ref>.
func preferRemoteTrackingTarget(eff config.EffectiveConfig, explicitAgainst bool) bool {
	return !explicitAgainst && eff.Repo.MergeMode == "pr"
}

// hasGuaranteedBatchObject proves from Wave-1 facts alone that buildDiffs will require
// git cat-file --batch for at least one valid non-zero blob object when prevSnap == nil.
func hasGuaranteedBatchObject(snap gitprobe.Wave1Snapshot, eff config.EffectiveConfig) bool {
	if snap.BaseState != gitprobe.BaseResolved || snap.NeedMultiBase || snap.AmbiguousEmptyDeletes {
		return false
	}
	if _, cfgDirty := snap.StatusPaths[".mdf/config.yaml"]; cfgDirty {
		return false
	}
	for _, d := range snap.DiffRecords {
		if d.Path == ".mdf/config.yaml" {
			return false
		}
	}
	for _, d := range snap.DiffRecords {
		if _, dirty := snap.StatusPaths[d.Path]; dirty {
			continue
		}
		if !scope.MatchesAnyPrefix(d.Path, eff.Repo.Contracts) && scope.IsHardIsolated(d.Path, false) {
			continue
		}
		if eff.NarrowDiagnostic && !scope.MatchesAnyPrefix(d.Path, eff.Overrides.NarrowPaths) {
			continue
		}
		if isValidNonZeroBatchObject(d.BaseMode, d.BaseOID) || isValidNonZeroBatchObject(d.HeadMode, d.HeadOID) {
			return true
		}
	}
	return false
}

func isValidNonZeroBatchObject(mode, oid string) bool {
	if mode == "" || mode == "000000" || mode == "160000" || oid == "" {
		return false
	}
	for i := 0; i < len(oid); i++ {
		if oid[i] != '0' {
			return true
		}
	}
	return false
}
