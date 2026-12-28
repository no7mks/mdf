package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/dist"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
)

func init() {
	Register(Command{
		Name:    "upgrade",
		Group:   "maintenance",
		Summary: "将目标仓锁定版本原子升级至已确认的新版本",
		Usage:   "mdf upgrade [--plan] [--version <ver|ref>] [--checksums-sha256 <sum>] [--with-ci] [--release-base-url <url>] [--source-repo <repo>]",
		Run:     runUpgrade,
	})
}

type upgradeCLIArgs struct {
	plan           bool
	version        string
	checksums      string
	withCI         bool
	releaseBaseURL string
	sourceRepo     string
}

func parseUpgradeArgs(args []string) (upgradeCLIArgs, error) {
	var out upgradeCLIArgs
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
		case arg == "--with-ci":
			out.withCI = true
		case arg == "--version":
			v, err := takeVal("--version", &i)
			if err != nil {
				return upgradeCLIArgs{}, err
			}
			out.version = v
		case strings.HasPrefix(arg, "--version="):
			out.version = strings.TrimPrefix(arg, "--version=")
		case arg == "--checksums-sha256":
			v, err := takeVal("--checksums-sha256", &i)
			if err != nil {
				return upgradeCLIArgs{}, err
			}
			out.checksums = v
		case strings.HasPrefix(arg, "--checksums-sha256="):
			out.checksums = strings.TrimPrefix(arg, "--checksums-sha256=")
		case arg == "--release-base-url":
			v, err := takeVal("--release-base-url", &i)
			if err != nil {
				return upgradeCLIArgs{}, err
			}
			out.releaseBaseURL = v
		case strings.HasPrefix(arg, "--release-base-url="):
			out.releaseBaseURL = strings.TrimPrefix(arg, "--release-base-url=")
		case arg == "--source-repo":
			v, err := takeVal("--source-repo", &i)
			if err != nil {
				return upgradeCLIArgs{}, err
			}
			out.sourceRepo = v
		case strings.HasPrefix(arg, "--source-repo="):
			out.sourceRepo = strings.TrimPrefix(arg, "--source-repo=")
		case strings.HasPrefix(arg, "-"):
			return upgradeCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for upgrade", arg))
		default:
			return upgradeCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unexpected positional argument %q for upgrade", arg))
		}
	}
	return out, nil
}

type upgradeEnvelopeData struct {
	dist.UpgradeResult
	CheckElapsedMS  float64 `json:"check_elapsed_ms,omitempty"`
	CheckEmptyScope bool    `json:"check_empty_scope,omitempty"`
}

func runUpgrade(ctx *Context, args []string) error {
	parsed, err := parseUpgradeArgs(args)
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

	if parsed.sourceRepo != "" && parsed.releaseBaseURL != "" && parsed.plan {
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

	var (
		checkWarnings   []string
		checkElapsedMS  float64
		checkEmptyScope bool
	)

	res, err := dist.Upgrade(context.Background(), dist.UpgradeOptions{
		RepoRoot:        repo.Root,
		Plan:            parsed.plan,
		Track:           track,
		Version:         parsed.version,
		ChecksumsSHA256: parsed.checksums,
		WithCI:          parsed.withCI,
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
		Command:       "upgrade",
		OK:            true,
		Data: upgradeEnvelopeData{
			UpgradeResult:   res,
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
