package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/dist"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/pr"
)

type prWatchDeps struct {
	Runner forge.ExecRunner
	Git    gitprobe.GitRunner
	Clock  pr.Clock
	Client forge.PRClient
}

type prWatchContext struct {
	repoSlug  string
	inGitRepo bool
	mergeMode string
	commonDir string
	branch    string
	trunk     string
}

type prWatchArgs struct {
	prNumber       int
	repoSlug       string
	repoRef        forge.RepoRef
	headSHA        string
	originRuns     []int64
	knownRuns      []pr.KnownRun
	seenComments   []string
	handledReviews []int64
	partial        bool
	timeout        time.Duration
	interval       time.Duration
	allowSkipped   bool
	waitMerge      bool
	requireChecks  bool
}

func parsePRWatchArgs(args []string) (prWatchArgs, error) {
	if len(args) == 0 {
		return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, "pr requires a subcommand (supported: watch)")
	}
	if args[0] != "watch" {
		return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown pr subcommand %q (supported: watch)", args[0]))
	}

	var out prWatchArgs
	seen := make(map[string]bool)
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
	markOnce := func(name string) error {
		if seen[name] {
			return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("duplicate flag %s", name))
		}
		seen[name] = true
		return nil
	}

	for i := 1; i < len(args); i++ {
		raw := args[i]
		if !strings.HasPrefix(raw, "-") {
			return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unexpected positional argument %q for pr watch", raw))
		}
		name, inline, hasInline := raw, "", false
		if eq := strings.IndexByte(raw, '='); eq >= 0 {
			name = raw[:eq]
			inline = raw[eq+1:]
			hasInline = true
		}

		switch name {
		case "--pr":
			if err := markOnce(name); err != nil {
				return prWatchArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prWatchArgs{}, err
			}
			n, err := strconv.Atoi(val)
			if err != nil || n <= 0 {
				return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --pr value %q (must be positive integer)", val))
			}
			out.prNumber = n
		case "--repo":
			if err := markOnce(name); err != nil {
				return prWatchArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prWatchArgs{}, err
			}
			ref, err := forge.ParseRepoArg(val)
			if err != nil {
				return prWatchArgs{}, err
			}
			out.repoSlug = val
			out.repoRef = ref
		case "--head":
			if err := markOnce(name); err != nil {
				return prWatchArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prWatchArgs{}, err
			}
			if !forge.IsValidSHA40(val) {
				return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --head SHA %q (expected 40 lowercase hex chars)", val))
			}
			out.headSHA = val
		case "--timeout":
			if err := markOnce(name); err != nil {
				return prWatchArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prWatchArgs{}, err
			}
			d, err := time.ParseDuration(val)
			if err != nil || d <= 0 {
				return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --timeout duration %q (must be > 0)", val))
			}
			out.timeout = d
		case "--interval":
			if err := markOnce(name); err != nil {
				return prWatchArgs{}, err
			}
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prWatchArgs{}, err
			}
			d, err := time.ParseDuration(val)
			if err != nil || d <= 0 {
				return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --interval duration %q (must be > 0)", val))
			}
			out.interval = d
		case "--origin-run":
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prWatchArgs{}, err
			}
			id, err := strconv.ParseInt(val, 10, 64)
			if err != nil || id <= 0 {
				return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --origin-run id %q (must be positive integer)", val))
			}
			out.originRuns = append(out.originRuns, id)
		case "--known-run":
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prWatchArgs{}, err
			}
			kr, err := parseKnownRun(val)
			if err != nil {
				return prWatchArgs{}, err
			}
			out.knownRuns = append(out.knownRuns, kr)
		case "--seen-comment":
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prWatchArgs{}, err
			}
			if strings.TrimSpace(val) == "" {
				return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --seen-comment must not be empty")
			}
			out.seenComments = append(out.seenComments, val)
		case "--handled-review":
			val, err := nextVal(name, &i, inline, hasInline)
			if err != nil {
				return prWatchArgs{}, err
			}
			id, err := strconv.ParseInt(val, 10, 64)
			if err != nil || id <= 0 {
				return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --handled-review id %q (must be positive integer)", val))
			}
			out.handledReviews = append(out.handledReviews, id)
		case "--partial":
			if hasInline {
				return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --partial does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return prWatchArgs{}, err
			}
			out.partial = true
		case "--allow-skipped":
			if hasInline {
				return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --allow-skipped does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return prWatchArgs{}, err
			}
			out.allowSkipped = true
		case "--wait-merge":
			if hasInline {
				return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --wait-merge does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return prWatchArgs{}, err
			}
			out.waitMerge = true
		case "--require-checks":
			if hasInline {
				return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --require-checks does not accept a value")
			}
			if err := markOnce(name); err != nil {
				return prWatchArgs{}, err
			}
			out.requireChecks = true
		default:
			return prWatchArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for pr watch", raw))
		}
	}
	return out, nil
}

func parseKnownRun(raw string) (pr.KnownRun, error) {
	parts := strings.Split(raw, ":")
	if len(parts) != 2 {
		return pr.KnownRun{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --known-run %q (expected <run_id>:<attempt>)", raw))
	}
	id, err1 := strconv.ParseInt(parts[0], 10, 64)
	att, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || id <= 0 || att <= 0 {
		return pr.KnownRun{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --known-run %q (expected positive <run_id>:<attempt>)", raw))
	}
	return pr.KnownRun{RunID: id, Attempt: att}, nil
}

func runPRWatch(ctx *Context, args []string, deps prWatchDeps) error {
	parsed, err := parsePRWatchArgs(args)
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

	gitRunner := deps.Git
	if gitRunner == nil {
		gitRunner = gitprobe.ExecGitRunner{}
	}
	execRunner := deps.Runner
	if execRunner == nil {
		execRunner = forge.OSExecRunner{}
	}
	clock := deps.Clock
	if clock == nil {
		clock = pr.RealClock{}
	}

	branch := ""
	repoRoot := ""
	wctx := prWatchContext{repoSlug: parsed.repoSlug}
	repoInfo, discoverErr := gitprobe.DiscoverRepo(workDir)
	if discoverErr == nil {
		repoRoot = repoInfo.Root
		wctx.inGitRepo = true
		wctx.commonDir = repoInfo.CommonDir
		eff, err := config.LoadEffective(repoInfo.Root, config.Overrides{})
		if err != nil {
			return err
		}
		wctx.mergeMode = eff.Repo.MergeMode
		wctx.trunk = eff.Repo.Trunk
		if parsed.prNumber == 0 {
			res, gErr := gitRunner.Run(repoInfo.Root, nil, "--no-optional-locks", "symbolic-ref", "--quiet", "--short", "HEAD")
			if gErr != nil {
				return errcode.Wrap(errcode.ErrForgeUnavailable, "failed to run git for current branch", gErr)
			}
			branch = strings.TrimSpace(string(res.Stdout))
			if res.ExitCode != 0 || branch == "" {
				return errcode.New(errcode.ErrInvalidUsage, "detached HEAD: pass --pr <num> explicitly")
			}
			wctx.branch = branch
		}
	} else {
		if parsed.repoSlug == "" || parsed.prNumber == 0 {
			return discoverErr
		}
		if _, err := config.LoadUserConfig(); err != nil {
			return err
		}
	}

	client, err := resolvePRClient(deps, gitRunner, execRunner, repoRoot, workDir, parsed.repoSlug, parsed.repoRef)
	if err != nil {
		return err
	}

	opts := pr.WatchOptions{
		PRNumber:       parsed.prNumber,
		Branch:         branch,
		ExpectedHead:   parsed.headSHA,
		OriginRunIDs:   parsed.originRuns,
		KnownRuns:      parsed.knownRuns,
		SeenComments:   parsed.seenComments,
		HandledReviews: parsed.handledReviews,
		Partial:        parsed.partial,
		Timeout:        parsed.timeout,
		InitialDelay:   parsed.interval,
		AllowSkipped:   parsed.allowSkipped,
		WaitMerge:      parsed.waitMerge,
		RequireChecks:  parsed.requireChecks,
		Clock:          clock,
	}
	res, err := pr.Watch(context.Background(), client, opts)
	if err != nil {
		return err
	}
	attachPRWatchFollowup(&res, wctx, opts)

	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "pr watch",
		OK:            true,
		Data:          res,
	}
	if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}

func mergeUniqueSortedInt64(groups ...[]int64) []int64 {
	seen := make(map[int64]struct{})
	var out []int64
	for _, g := range groups {
		for _, id := range g {
			if id <= 0 {
				continue
			}
			if _, dup := seen[id]; !dup {
				seen[id] = struct{}{}
				out = append(out, id)
			}
		}
	}
	slices.Sort(out)
	return out
}

func formatTargetNote(action string, res *pr.WatchResult, wctx prWatchContext, partial bool) string {
	var parts []string
	parts = append(parts, fmt.Sprintf("PR #%d", res.PRNumber))
	if res.HeadRef != "" {
		parts = append(parts, fmt.Sprintf("branch %s", res.HeadRef))
	}
	if res.BaseRef != "" {
		parts = append(parts, fmt.Sprintf("base %s", res.BaseRef))
	}
	if wctx.repoSlug != "" {
		parts = append(parts, fmt.Sprintf("repo %s", wctx.repoSlug))
	}
	if partial {
		parts = append(parts, "--partial")
	}
	where := "a pr-mode repository checkout"
	if wctx.inGitRepo && wctx.mergeMode == "local" {
		where = "a pr-mode repository checkout (current repo uses merge_mode: local)"
	}
	return fmt.Sprintf("%s requires explicit confirmation and cannot run here (%s); run %s from %s", action, strings.Join(parts, ", "), action, where)
}

func attachWatchCloseOutConfirmation(res *pr.WatchResult, wctx prWatchContext, partial bool) {
	if !wctx.inGitRepo || wctx.mergeMode != "pr" {
		res.TargetNote = formatTargetNote("close-out", res, wctx, partial)
		return
	}
	targetBranch := res.HeadRef
	if targetBranch == "" {
		targetBranch = wctx.branch
	}
	if targetBranch != "" && res.BaseRef != "" && wctx.commonDir != "" {
		expectedTarget := wctx.trunk
		if meta, hasMeta := readDeliveryMetaForBranch(wctx.commonDir, targetBranch); hasMeta && meta.TargetRef != "" && config.ValidateTargetRef(meta.TargetRef) == nil {
			expectedTarget = meta.TargetRef
		}
		if expectedTarget != "" && res.BaseRef != expectedTarget {
			var parts []string
			parts = append(parts, fmt.Sprintf("PR #%d", res.PRNumber), fmt.Sprintf("branch %s", targetBranch), fmt.Sprintf("base %s", res.BaseRef))
			if wctx.repoSlug != "" {
				parts = append(parts, fmt.Sprintf("repo %s", wctx.repoSlug))
			}
			if partial {
				parts = append(parts, "--partial")
			}
			res.TargetNote = fmt.Sprintf("close-out requires explicit confirmation and PR target differs from local close-out target %q (%s); reconcile target metadata or close out manually", expectedTarget, strings.Join(parts, ", "))
			return
		}
	}
	args := buildCloseOutArgs(res.HeadRef, res.PRNumber, wctx.repoSlug, partial, true)
	res.ConfirmationArgs = args
	res.ConfirmationCommand = dist.FormatFollowupCommand(args)
}

func attachPRWatchFollowup(res *pr.WatchResult, wctx prWatchContext, opts pr.WatchOptions) {
	if res == nil {
		return
	}
	res.FollowupArgs = nil
	res.FollowupCommand = ""
	res.ConfirmationArgs = nil
	res.ConfirmationCommand = ""
	res.TargetNote = ""

	if res.PRNumber <= 0 {
		return
	}
	prStr := strconv.Itoa(res.PRNumber)
	canRunRemoteWrite := wctx.inGitRepo && wctx.mergeMode == "pr"
	resumeHead := opts.ExpectedHead
	if resumeHead == "" {
		resumeHead = res.HeadSHA
	}

	switch res.Status {
	case pr.StatusClosedWithoutMerge:
		return
	case pr.StatusChecksPassed:
		if !canRunRemoteWrite {
			res.TargetNote = formatTargetNote("merge", res, wctx, opts.Partial)
			return
		}
		args := []string{"merge", "--pr", prStr}
		if res.BaseRef != "" {
			args = append(args, "--into", res.BaseRef)
		}
		if wctx.repoSlug != "" {
			args = append(args, "--repo", wctx.repoSlug)
		}
		if opts.Partial {
			args = append(args, "--partial")
		}
		res.ConfirmationArgs = args
		res.ConfirmationCommand = dist.FormatFollowupCommand(args)
	case pr.StatusMerged:
		attachWatchCloseOutConfirmation(res, wctx, opts.Partial)
	case pr.StatusHeadChanged:
		if res.Merged {
			attachWatchCloseOutConfirmation(res, wctx, opts.Partial)
			return
		}
		args := buildPRWatchResumeArgs(prStr, wctx.repoSlug, res.HeadSHA, nil, res.CommentCursor, opts.HandledReviews, opts)
		res.FollowupArgs = args
		res.FollowupCommand = dist.FormatFollowupCommand(args)
	case pr.StatusChangesRequested:
		mergedHandled := mergeUniqueSortedInt64(opts.HandledReviews, res.ActiveReviewIDs)
		args := buildPRWatchResumeArgs(prStr, wctx.repoSlug, resumeHead, res.KnownRuns, res.CommentCursor, mergedHandled, opts)
		res.FollowupArgs = args
		res.FollowupCommand = dist.FormatFollowupCommand(args)
	case pr.StatusCommentsUpdated, pr.StatusTimeout, pr.StatusCIFailed, pr.StatusMergeConflict:
		// Do NOT pre-populate ActiveReviewIDs on non-changes_requested pauses so unhandled reviews are never swallowed.
		args := buildPRWatchResumeArgs(prStr, wctx.repoSlug, resumeHead, res.KnownRuns, res.CommentCursor, opts.HandledReviews, opts)
		res.FollowupArgs = args
		res.FollowupCommand = dist.FormatFollowupCommand(args)
	}
}

func buildPRWatchResumeArgs(
	prStr string,
	repoSlug string,
	headSHA string,
	knownRuns []string,
	seenComments []string,
	handledReviews []int64,
	opts pr.WatchOptions,
) []string {
	args := []string{"pr", "watch", "--pr", prStr}
	if repoSlug != "" {
		args = append(args, "--repo", repoSlug)
	}
	if headSHA != "" {
		args = append(args, "--head", headSHA)
	}
	for _, id := range opts.OriginRunIDs {
		if id > 0 {
			args = append(args, "--origin-run", strconv.FormatInt(id, 10))
		}
	}
	for _, kr := range knownRuns {
		if kr != "" {
			args = append(args, "--known-run", kr)
		}
	}
	for _, sc := range seenComments {
		if sc != "" {
			args = append(args, "--seen-comment", sc)
		}
	}
	for _, id := range mergeUniqueSortedInt64(handledReviews) {
		args = append(args, "--handled-review", strconv.FormatInt(id, 10))
	}
	if opts.Partial {
		args = append(args, "--partial")
	}
	if opts.Timeout > 0 {
		args = append(args, "--timeout", opts.Timeout.String())
	}
	if opts.InitialDelay > 0 {
		args = append(args, "--interval", opts.InitialDelay.String())
	}
	if opts.AllowSkipped {
		args = append(args, "--allow-skipped")
	}
	if opts.WaitMerge {
		args = append(args, "--wait-merge")
	}
	if opts.RequireChecks {
		args = append(args, "--require-checks")
	}
	return args
}
