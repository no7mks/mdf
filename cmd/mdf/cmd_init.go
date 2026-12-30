package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/check"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/dist"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/factindex"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/importv3"
	"github.com/no7mks/mdf/internal/scope"
)

func init() {
	Register(Command{
		Name:    "init",
		Group:   "maintenance",
		Summary: "初始化目标仓 MDF 配置与对称锁定薄入口（支持 --from-v3 一次性迁移）",
		Usage:   "mdf init [--from-v3 [--apply] [--repo <owner/repo>]] [--plan] [--unpinned | --version <ver|ref> [--checksums-sha256 <sum>]] [--trunk <branch>] [--merge-mode <pr|local>] [--with-ci] [--force] [--release-base-url <url>] [--source-repo <repo>]",
		Run:     runInit,
	})
}

type initCLIArgs struct {
	fromV3         bool
	apply          bool
	repo           string
	repoRef        forge.RepoRef
	plan           bool
	unpinned       bool
	version        string
	checksums      string
	trunk          string
	mergeMode      string
	withCI         bool
	force          bool
	releaseBaseURL string
	sourceRepo     string
}

func parseInitArgs(args []string) (initCLIArgs, error) {
	var out initCLIArgs
	cur := newFlagCursor(args)
	for cur.i = 0; cur.i < len(cur.args); cur.i++ {
		raw := cur.args[cur.i]
		name, inline, hasInline := splitFlag(raw)
		var err error
		switch name {
		case "--from-v3":
			if err = cur.boolFlag(name, hasInline); err != nil {
				return initCLIArgs{}, err
			}
			out.fromV3 = true
		case "--apply":
			if err = cur.boolFlag(name, hasInline); err != nil {
				return initCLIArgs{}, err
			}
			out.apply = true
		case "--repo":
			out.repo, out.repoRef, err = cur.repoFlag(inline, hasInline)
			if err != nil {
				return initCLIArgs{}, err
			}
		case "--plan":
			if err = cur.boolFlag(name, hasInline); err != nil {
				return initCLIArgs{}, err
			}
			out.plan = true
		case "--unpinned":
			if err = cur.boolFlag(name, hasInline); err != nil {
				return initCLIArgs{}, err
			}
			out.unpinned = true
		case "--with-ci":
			if err = cur.boolFlag(name, hasInline); err != nil {
				return initCLIArgs{}, err
			}
			out.withCI = true
		case "--force":
			if err = cur.boolFlag(name, hasInline); err != nil {
				return initCLIArgs{}, err
			}
			out.force = true
		case "--version":
			out.version, err = cur.valueOnce(name, inline, hasInline)
			if err != nil {
				return initCLIArgs{}, err
			}
		case "--checksums-sha256":
			out.checksums, err = cur.valueOnce(name, inline, hasInline)
			if err != nil {
				return initCLIArgs{}, err
			}
		case "--trunk":
			out.trunk, err = cur.valueOnce(name, inline, hasInline)
			if err != nil {
				return initCLIArgs{}, err
			}
		case "--merge-mode":
			out.mergeMode, err = cur.valueOnce(name, inline, hasInline)
			if err != nil {
				return initCLIArgs{}, err
			}
		case "--release-base-url":
			out.releaseBaseURL, err = cur.valueOnce(name, inline, hasInline)
			if err != nil {
				return initCLIArgs{}, err
			}
		case "--source-repo":
			out.sourceRepo, err = cur.valueOnce(name, inline, hasInline)
			if err != nil {
				return initCLIArgs{}, err
			}
		default:
			if strings.HasPrefix(raw, "-") {
				return initCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for init", raw))
			}
			return initCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unexpected positional argument %q for init", raw))
		}
	}
	if !out.fromV3 && (out.apply || out.repo != "") {
		return initCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "--apply and --repo require --from-v3")
	}
	if out.fromV3 && out.plan && out.apply {
		return initCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "--plan and --apply are mutually exclusive")
	}
	return out, nil
}

type initEnvelopeData struct {
	dist.InitResult
	CheckElapsedMS  float64 `json:"check_elapsed_ms,omitempty"`
	CheckEmptyScope bool    `json:"check_empty_scope,omitempty"`
}

func runInit(ctx *Context, args []string) error {
	return runInitWithDeps(ctx, args, workItemDeps{})
}

func runInitWithDeps(ctx *Context, args []string, deps workItemDeps) error {
	parsed, err := parseInitArgs(args)
	if err != nil {
		return err
	}

	workDir := ctx.WorkDir
	if workDir == "" {
		wd, wdErr := os.Getwd()
		if wdErr != nil {
			return errcode.Wrap(errcode.ErrInternal, "get working directory", wdErr)
		}
		workDir = wd
	}

	repo, err := gitprobe.DiscoverRepo(workDir)
	if err != nil {
		return err
	}

	relBaseURL := parsed.releaseBaseURL
	if relBaseURL == "" {
		relBaseURL = strings.TrimSpace(os.Getenv("MDF_RELEASE_BASE_URL"))
	}
	srcRepo := parsed.sourceRepo
	if srcRepo == "" {
		srcRepo = strings.TrimSpace(os.Getenv("MDF_SOURCE_REPO"))
	}

	if parsed.sourceRepo != "" && parsed.releaseBaseURL != "" && (parsed.plan || (parsed.fromV3 && !parsed.apply)) {
		return errcode.New(errcode.ErrInvalidUsage, "--source-repo and --release-base-url cannot be combined in plan mode")
	}
	var track dist.Track
	if parsed.sourceRepo != "" {
		track = dist.TrackSource
		if parsed.releaseBaseURL == "" {
			relBaseURL = ""
		}
	} else if parsed.releaseBaseURL != "" {
		track = dist.TrackRelease
		srcRepo = ""
	}

	if parsed.fromV3 {
		return runInitFromV3(ctx, repo, workDir, parsed, track, relBaseURL, srcRepo, deps)
	}

	var (
		checkWarnings   []string
		checkElapsedMS  float64
		checkEmptyScope bool
	)

	res, err := dist.Init(context.Background(), dist.InitOptions{
		RepoRoot:        repo.Root,
		Plan:            parsed.plan,
		Unpinned:        parsed.unpinned,
		Track:           track,
		Version:         parsed.version,
		ChecksumsSHA256: parsed.checksums,
		Trunk:           parsed.trunk,
		MergeMode:       parsed.mergeMode,
		WithCI:          parsed.withCI,
		Force:           parsed.force,
		ReleaseBaseURL:  relBaseURL,
		SourceRepo:      srcRepo,
		PostCommitCheck: func(repoRoot string) error {
			elapsed, empty, warns, checkErr := runManagedPostCommitCheck(repoRoot)
			checkElapsedMS = elapsed
			checkEmptyScope = empty
			checkWarnings = append(checkWarnings, warns...)
			return checkErr
		},
	})
	if err != nil {
		return err
	}

	warnings := append([]string(nil), res.Warnings...)
	warnings = append(warnings, checkWarnings...)

	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "init",
		OK:            true,
		Data: initEnvelopeData{
			InitResult:      res,
			CheckElapsedMS:  checkElapsedMS,
			CheckEmptyScope: checkEmptyScope,
		},
		Warnings: warnings,
	}
	if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}

func runInitFromV3(
	ctx *Context,
	repo gitprobe.RepoInfo,
	workDir string,
	parsed initCLIArgs,
	track dist.Track,
	relBaseURL, srcRepo string,
	deps workItemDeps,
) error {
	gitRunner := deps.Git
	if gitRunner == nil {
		gitRunner = gitprobe.ExecGitRunner{}
	}
	execRunner := deps.Runner
	if execRunner == nil {
		execRunner = forge.OSExecRunner{}
	}
	var (
		client   forge.WorkItemClient
		repoSlug string
		err      error
	)
	if parsed.apply {
		client, repoSlug, _, err = resolveWorkItemClient(deps, gitRunner, execRunner, repo.Root, workDir, parsed.repo, parsed.repoRef)
		if err != nil {
			return err
		}
	} else {
		repoSlug = parsed.repo
	}

	rawRepo := parsed.repo
	res, err := importv3.Run(context.Background(), importv3.Options{
		RepoRoot:        repo.Root,
		Plan:            parsed.plan,
		Apply:           parsed.apply,
		Unpinned:        parsed.unpinned,
		Track:           track,
		Version:         parsed.version,
		ChecksumsSHA256: parsed.checksums,
		Trunk:           parsed.trunk,
		MergeMode:       parsed.mergeMode,
		WithCI:          parsed.withCI,
		Force:           parsed.force,
		ReleaseBaseURL:  relBaseURL,
		SourceRepo:      srcRepo,
		RepoSlug:        repoSlug,
		FollowupRepo:    &rawRepo,
		Client:          client,
		GitRunner:       gitRunner,
		Now:             deps.Now,
	})
	if err != nil {
		return err
	}

	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "init",
		OK:            true,
		Data:          res,
		Warnings:      res.Warnings,
	}
	if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}

// runManagedPostCommitCheck executes ModeBranch check on repoRoot after init/upgrade commit.
// It returns a blocking error ONLY on ERR_PIN_MISMATCH, RuleThinEntryInvalid, or probe/config failures.
// Pre-existing unrelated check findings on non-managed paths are downgraded to warnings so valid
// init/upgrade commits are never rolled back by unrelated branch issues.
func runManagedPostCommitCheck(repoRoot string) (elapsedMS float64, emptyScope bool, warnings []string, retErr error) {
	t0 := time.Now()
	repo, err := gitprobe.DiscoverRepo(repoRoot)
	if err != nil {
		return 0, false, nil, err
	}
	eff, err := config.LoadEffective(repo.Root, config.Overrides{})
	if err != nil {
		return 0, false, nil, err
	}
	probeRes, err := gitprobe.Probe(repo, gitprobe.Options{
		TargetRef:       eff.TargetRef,
		ManagedPrefixes: scope.ManagedPrefixes(eff.Repo),
		HistoryPaths:    []string{".mdf/config.yaml"},
	})
	if err != nil {
		return 0, false, nil, err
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

	report, runErr := check.Run(check.Input{
		Mode:       check.ModeBranch,
		Config:     eff.Repo,
		BaseConfig: baseCfgPtr,
		BaseTree:   probeRes.B,
		TargetTree: probeRes.W,
		CheckScope: proj.Worktree.Check,
		ReadBlob:   factindex.FSBlobReader(repo.Root, probeRes.W),
	})
	elapsed := math.Round(float64(time.Since(t0).Microseconds())) / 1000.0
	if runErr != nil {
		code, _ := errcode.CodeOf(runErr)
		if code == errcode.ErrPinMismatch {
			return elapsed, false, nil, runErr
		}
		if code == errcode.ErrCheckFailed {
			var unrelated []string
			hasThinInvalid := false
			for _, f := range report.Findings {
				if f.Rule == check.RuleThinEntryInvalid {
					hasThinInvalid = true
				} else {
					unrelated = append(unrelated, fmt.Sprintf("pre-existing branch check finding (not rolled back): [%s] %s:%d: %s", f.Rule, f.Path, f.Line, f.Message))
				}
			}
			if hasThinInvalid {
				return elapsed, false, nil, runErr
			}
			return elapsed, report.EmptyScope, unrelated, nil
		}
		return elapsed, false, nil, runErr
	}
	return elapsed, report.EmptyScope, nil, nil
}
