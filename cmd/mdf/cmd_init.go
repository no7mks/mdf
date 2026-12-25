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
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

func init() {
	Register(Command{
		Name:    "init",
		Group:   "maintenance",
		Summary: "初始化目标仓 MDF 配置与对称锁定薄入口",
		Usage:   "mdf init [--plan] [--unpinned | --version <ver> [--checksums-sha256 <sum>]] [--trunk <branch>] [--merge-mode <pr|local>] [--with-ci] [--force] [--release-base-url <url>] [--source-repo <repo>]",
		Run:     runInit,
	})
}

type initCLIArgs struct {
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
	takeVal := func(flag string, idx *int) (string, error) {
		if *idx+1 >= len(args) {
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag %s requires a value", flag))
		}
		*idx++
		return args[*idx], nil
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--plan":
			out.plan = true
		case arg == "--unpinned":
			out.unpinned = true
		case arg == "--with-ci":
			out.withCI = true
		case arg == "--force":
			out.force = true
		case arg == "--version":
			v, err := takeVal("--version", &i)
			if err != nil {
				return initCLIArgs{}, err
			}
			out.version = v
		case strings.HasPrefix(arg, "--version="):
			out.version = strings.TrimPrefix(arg, "--version=")
		case arg == "--checksums-sha256":
			v, err := takeVal("--checksums-sha256", &i)
			if err != nil {
				return initCLIArgs{}, err
			}
			out.checksums = v
		case strings.HasPrefix(arg, "--checksums-sha256="):
			out.checksums = strings.TrimPrefix(arg, "--checksums-sha256=")
		case arg == "--trunk":
			v, err := takeVal("--trunk", &i)
			if err != nil {
				return initCLIArgs{}, err
			}
			out.trunk = v
		case strings.HasPrefix(arg, "--trunk="):
			out.trunk = strings.TrimPrefix(arg, "--trunk=")
		case arg == "--merge-mode":
			v, err := takeVal("--merge-mode", &i)
			if err != nil {
				return initCLIArgs{}, err
			}
			out.mergeMode = v
		case strings.HasPrefix(arg, "--merge-mode="):
			out.mergeMode = strings.TrimPrefix(arg, "--merge-mode=")
		case arg == "--release-base-url":
			v, err := takeVal("--release-base-url", &i)
			if err != nil {
				return initCLIArgs{}, err
			}
			out.releaseBaseURL = v
		case strings.HasPrefix(arg, "--release-base-url="):
			out.releaseBaseURL = strings.TrimPrefix(arg, "--release-base-url=")
		case arg == "--source-repo":
			v, err := takeVal("--source-repo", &i)
			if err != nil {
				return initCLIArgs{}, err
			}
			out.sourceRepo = v
		case strings.HasPrefix(arg, "--source-repo="):
			out.sourceRepo = strings.TrimPrefix(arg, "--source-repo=")
		case strings.HasPrefix(arg, "-"):
			return initCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for init", arg))
		default:
			return initCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unexpected positional argument %q for init", arg))
		}
	}
	return out, nil
}

type initEnvelopeData struct {
	dist.InitResult
	CheckElapsedMS  float64 `json:"check_elapsed_ms,omitempty"`
	CheckEmptyScope bool    `json:"check_empty_scope,omitempty"`
}

func runInit(ctx *Context, args []string) error {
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

	var (
		checkWarnings   []string
		checkElapsedMS  float64
		checkEmptyScope bool
	)

	res, err := dist.Init(context.Background(), dist.InitOptions{
		RepoRoot:        repo.Root,
		Plan:            parsed.plan,
		Unpinned:        parsed.unpinned,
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
