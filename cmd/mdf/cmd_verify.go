package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/release"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/verify"
	"github.com/no7mks/mdf/internal/workitem"
)

func init() {
	Register(Command{
		Name:    "verify",
		Group:   "core",
		Summary: "按模块依赖与输入指纹执行增量验证、发版验收、缓存复核或失败用例精准复跑",
		Usage:   "mdf verify [--plan] [--against <ref>] [--full] [--release [--if-declared]] [--confirm-manual] [--no-cache] [--module <name>...] [--require-test <mod>:<test>...] [--jobs <n>] [--no-fail-fast] [--timeout <duration>] [--coverage-min <pct>] [--rerun-failed [--junit <path>]] [--candidate <worktree|head>]",
		Run:     runVerify,
	})
}

type verifyCLIArgs struct {
	plan           bool
	against        string
	full           bool
	release        bool
	ifDeclared     bool
	confirmManual  bool
	noCache        bool
	modules        []string
	jobs           int
	noFailFast     bool
	timeout        time.Duration
	coverageMin    float64
	hasCoverageMin bool
	rerunFailed    bool
	junitPath      string
	candidate      verify.Candidate
	requireTests   []workitem.RegressionSpec
}

func parseVerifyArgs(args []string) (verifyCLIArgs, error) {
	var (
		out          verifyCLIArgs
		seenAgainst  bool
		seenJobs     bool
		seenTimeout  bool
		seenCovMin   bool
		seenJUnit    bool
		seenCand     bool
		rawCovMin    string
		rawJobs      string
		rawTimeout   string
		rawCandidate string
	)

	readValue := func(flagName string, idx *int) (string, error) {
		if *idx+1 >= len(args) {
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag %s requires an argument", flagName))
		}
		*idx++
		return args[*idx], nil
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--plan":
			out.plan = true
		case arg == "--full":
			out.full = true
		case arg == "--release":
			out.release = true
		case arg == "--if-declared":
			out.ifDeclared = true
		case arg == "--confirm-manual":
			out.confirmManual = true
		case arg == "--no-cache":
			out.noCache = true
		case arg == "--no-fail-fast":
			out.noFailFast = true
		case arg == "--rerun-failed":
			out.rerunFailed = true
		case arg == "--against" || strings.HasPrefix(arg, "--against="):
			if seenAgainst {
				return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --against")
			}
			var val string
			var err error
			if arg == "--against" {
				val, err = readValue("--against", &i)
				if err != nil {
					return verifyCLIArgs{}, err
				}
			} else {
				val = strings.TrimPrefix(arg, "--against=")
			}
			out.against = val
			seenAgainst = true
		case arg == "--module" || strings.HasPrefix(arg, "--module="):
			var val string
			var err error
			if arg == "--module" {
				val, err = readValue("--module", &i)
				if err != nil {
					return verifyCLIArgs{}, err
				}
			} else {
				val = strings.TrimPrefix(arg, "--module=")
			}
			if strings.TrimSpace(val) == "" {
				return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --module requires a non-empty module name")
			}
			out.modules = append(out.modules, val)
		case arg == "--require-test" || strings.HasPrefix(arg, "--require-test="):
			var val string
			var err error
			if arg == "--require-test" {
				val, err = readValue("--require-test", &i)
				if err != nil {
					return verifyCLIArgs{}, err
				}
			} else {
				val = strings.TrimPrefix(arg, "--require-test=")
			}
			sp, err := workitem.ParseSingleRegressionSpec(val)
			if err != nil {
				return verifyCLIArgs{}, err
			}
			out.requireTests = append(out.requireTests, sp)
		case arg == "--jobs" || strings.HasPrefix(arg, "--jobs="):
			if seenJobs {
				return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --jobs")
			}
			var val string
			var err error
			if arg == "--jobs" {
				val, err = readValue("--jobs", &i)
				if err != nil {
					return verifyCLIArgs{}, err
				}
			} else {
				val = strings.TrimPrefix(arg, "--jobs=")
			}
			rawJobs = val
			seenJobs = true
		case arg == "--timeout" || strings.HasPrefix(arg, "--timeout="):
			if seenTimeout {
				return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --timeout")
			}
			var val string
			var err error
			if arg == "--timeout" {
				val, err = readValue("--timeout", &i)
				if err != nil {
					return verifyCLIArgs{}, err
				}
			} else {
				val = strings.TrimPrefix(arg, "--timeout=")
			}
			rawTimeout = val
			seenTimeout = true
		case arg == "--coverage-min" || strings.HasPrefix(arg, "--coverage-min="):
			if seenCovMin {
				return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --coverage-min")
			}
			var val string
			var err error
			if arg == "--coverage-min" {
				val, err = readValue("--coverage-min", &i)
				if err != nil {
					return verifyCLIArgs{}, err
				}
			} else {
				val = strings.TrimPrefix(arg, "--coverage-min=")
			}
			rawCovMin = val
			seenCovMin = true
		case arg == "--junit" || strings.HasPrefix(arg, "--junit="):
			if seenJUnit {
				return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --junit")
			}
			var val string
			var err error
			if arg == "--junit" {
				val, err = readValue("--junit", &i)
				if err != nil {
					return verifyCLIArgs{}, err
				}
			} else {
				val = strings.TrimPrefix(arg, "--junit=")
			}
			if strings.TrimSpace(val) == "" {
				return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --junit requires a non-empty path")
			}
			out.junitPath = val
			seenJUnit = true
		case arg == "--candidate" || strings.HasPrefix(arg, "--candidate="):
			if seenCand {
				return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --candidate")
			}
			var val string
			var err error
			if arg == "--candidate" {
				val, err = readValue("--candidate", &i)
				if err != nil {
					return verifyCLIArgs{}, err
				}
			} else {
				val = strings.TrimPrefix(arg, "--candidate=")
			}
			rawCandidate = val
			seenCand = true
		case strings.HasPrefix(arg, "-"):
			return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for verify", arg))
		default:
			return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unexpected positional argument %q for verify", arg))
		}
	}

	if seenAgainst {
		if err := config.ValidateTargetRef(out.against); err != nil {
			return verifyCLIArgs{}, err
		}
	}
	if seenJobs {
		n, err := strconv.Atoi(rawJobs)
		if err != nil || n < 1 {
			return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag --jobs must be an integer >= 1, got %q", rawJobs))
		}
		out.jobs = n
	}
	if seenTimeout {
		d, err := time.ParseDuration(rawTimeout)
		if err != nil || d <= 0 {
			return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag --timeout must be a positive duration, got %q", rawTimeout))
		}
		out.timeout = d
	}
	if seenCovMin {
		f, err := strconv.ParseFloat(rawCovMin, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 100 {
			return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag --coverage-min must be a finite number in [0, 100], got %q", rawCovMin))
		}
		out.coverageMin = f
		out.hasCoverageMin = true
	}
	if seenCand {
		switch rawCandidate {
		case string(verify.CandidateWorktree):
			out.candidate = verify.CandidateWorktree
		case string(verify.CandidateHead):
			out.candidate = verify.CandidateHead
		default:
			return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag --candidate must be 'worktree' or 'head', got %q", rawCandidate))
		}
	}
	if seenJUnit && !out.rerunFailed {
		return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --junit requires --rerun-failed")
	}
	if out.ifDeclared && !out.release {
		return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --if-declared requires --release")
	}
	if out.confirmManual {
		if !out.release {
			return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --confirm-manual requires --release")
		}
		if out.plan || out.rerunFailed || len(out.modules) > 0 {
			return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --confirm-manual cannot be combined with --plan, --rerun-failed, or --module")
		}
		if out.candidate == verify.CandidateWorktree {
			return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --confirm-manual cannot be combined with --candidate worktree")
		}
	}
	if out.release && out.rerunFailed {
		return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --release cannot be combined with --rerun-failed")
	}
	if out.rerunFailed {
		if out.plan || out.full || out.candidate == verify.CandidateHead {
			return verifyCLIArgs{}, errcode.New(errcode.ErrInvalidUsage, "flag --rerun-failed cannot be combined with --plan, --full, or --candidate head")
		}
	}
	return out, nil
}

func runVerify(ctx *Context, args []string) error {
	cliArgs, err := parseVerifyArgs(args)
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
	if targetOverride == "" {
		targetOverride = prefetchDeliveryTargetRef(repo)
	}
	eff, err := config.LoadEffective(repo.Root, config.Overrides{TargetRef: targetOverride})
	if err != nil {
		return err
	}

	probeRes, err := gitprobe.Probe(repo, gitprobe.Options{
		TargetRef:            eff.TargetRef,
		PreferRemoteTracking: preferRemoteTrackingTarget(eff, cliArgs.against != ""),
		ManagedPrefixes:      scope.ManagedPrefixes(eff.Repo),
		HistoryPaths:         []string{".mdf/config.yaml"},
	})
	if err != nil {
		return err
	}
	if cliArgs.against != "" {
		if err := gitprobe.BaseStateError(probeRes.BaseState, eff.TargetRef); err != nil {
			return err
		}
	}

	reqTests := resolveDeliveryRequiredTests(repo.CommonDir, deriveDeliverySlug(probeRes.Branch), cliArgs.requireTests)

	var fallbackSlugs []string
	if cliArgs.release && !probeRes.Detached && !probeRes.Unborn {
		if _, _, _, isSup := release.ParseSupportBranch(probeRes.Branch); !isSup {
			if meta, ok := readDeliveryMetaForBranch(repo.CommonDir, probeRes.Branch); ok {
				if _, _, _, isSupTarget := release.ParseSupportBranch(meta.TargetRef); isSupTarget {
					if mRes, mErr := (gitprobe.ExecGitRunner{}).Run(repo.Root, nil, "--no-optional-locks", "rev-parse", "--verify", "--quiet", "refs/heads/"+meta.TargetRef+"^{commit}"); mErr == nil && mRes.ExitCode == 0 && strings.TrimSpace(string(mRes.Stdout)) == probeRes.HeadOID {
						if ds := deriveDeliverySlug(meta.TargetRef); ds != "" {
							fallbackSlugs = append(fallbackSlugs, ds)
						}
					}
				}
			}
		}
	}

	vCtx, stopSig := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	report, runErr := verify.Run(vCtx, verify.Options{
		Repo:            repo,
		EffectiveConfig: eff,
		Probe:           probeRes,
		PlanOnly:        cliArgs.plan,
		Full:            cliArgs.full,
		Release:         cliArgs.release,
		IfDeclared:      cliArgs.ifDeclared,
		ConfirmManual:   cliArgs.confirmManual,
		NoCache:         cliArgs.noCache,
		Modules:         cliArgs.modules,
		Jobs:            cliArgs.jobs,
		NoFailFast:      cliArgs.noFailFast,
		Timeout:         cliArgs.timeout,
		CoverageMin:     cliArgs.coverageMin,
		HasCoverageMin:  cliArgs.hasCoverageMin,
		RerunFailed:     cliArgs.rerunFailed,
		JUnitPath:       cliArgs.junitPath,
		Candidate:       cliArgs.candidate,
		RequiredTests:   reqTests,
		FallbackSlugs:   fallbackSlugs,
	})
	stopSig()

	warnings := mergeVerifyWarnings(
		collectStatusWarnings(probeRes.BaseState, eff.TargetRef, false),
		report.Warnings,
	)

	if runErr != nil {
		// Strictly emit stdout JSON ONLY for business ErrVerifyFailed; all rejection/internal errors keep stdout == "".
		if code, ok := errcode.CodeOf(runErr); ok && code == verify.ErrVerifyFailed {
			env := dispatch.Envelope{
				SchemaVersion: dispatch.SchemaVersion,
				Command:       "verify",
				OK:            false,
				Data:          report,
				Warnings:      warnings,
			}
			if writeErr := dispatch.WriteJSON(ctx.Stdout, env); writeErr != nil {
				return errcode.Wrap(errcode.ErrInternal, "write json output", writeErr)
			}
		}
		return runErr
	}

	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "verify",
		OK:            true,
		Data:          report,
		Warnings:      warnings,
	}
	if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}

func mergeVerifyWarnings(a, b []string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, w := range list {
			if _, ok := seen[w]; !ok {
				seen[w] = struct{}{}
				out = append(out, w)
			}
		}
	}
	return out
}
