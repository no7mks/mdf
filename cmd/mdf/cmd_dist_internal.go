package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dist"
	"github.com/no7mks/mdf/internal/errcode"
)

func init() {
	Register(Command{
		Name:    "__dist",
		Group:   "internal",
		Summary: "内部薄入口与缓存槽位分发协议",
		Usage:   "mdf __dist <export-assets|stage-slot|exec> [args...]",
		Hidden:  true,
		Run:     runDistInternal,
	})
}

func runDistInternal(ctx *Context, args []string) error {
	if len(args) == 0 {
		return errcode.New(errcode.ErrInvalidUsage, "__dist requires a subcommand: export-assets, stage-slot, or exec")
	}
	switch args[0] {
	case "export-assets":
		return runDistExportAssets(args[1:])
	case "stage-slot":
		return runDistStageSlot(args[1:])
	case "exec":
		return runDistExec(ctx, args[1:])
	default:
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown __dist subcommand %q", args[0]))
	}
}

func runDistExportAssets(args []string) error {
	var outDir, version, checksums string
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
		case arg == "--out-dir":
			v, err := takeVal("--out-dir", &i)
			if err != nil {
				return err
			}
			outDir = v
		case strings.HasPrefix(arg, "--out-dir="):
			outDir = strings.TrimPrefix(arg, "--out-dir=")
		case arg == "--version":
			v, err := takeVal("--version", &i)
			if err != nil {
				return err
			}
			version = v
		case strings.HasPrefix(arg, "--version="):
			version = strings.TrimPrefix(arg, "--version=")
		case arg == "--checksums-sha256":
			v, err := takeVal("--checksums-sha256", &i)
			if err != nil {
				return err
			}
			checksums = v
		case strings.HasPrefix(arg, "--checksums-sha256="):
			checksums = strings.TrimPrefix(arg, "--checksums-sha256=")
		default:
			return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown argument %q for __dist export-assets", arg))
		}
	}
	if strings.TrimSpace(outDir) == "" {
		return errcode.New(errcode.ErrInvalidUsage, "__dist export-assets requires --out-dir <dir>")
	}
	if (version == "") != (checksums == "") {
		return errcode.New(errcode.ErrInvalidUsage, "__dist export-assets requires both --version and --checksums-sha256 when rendering templates")
	}

	var pinPtr *dist.Pin
	if version != "" {
		pin, err := dist.ParsePin(version, checksums)
		if err != nil {
			return err
		}
		pinPtr = &pin
	}
	return dist.ExportAssetsToDir(outDir, dist.CurrentEmbeddedAssets(), pinPtr)
}

func runDistStageSlot(args []string) error {
	var opts dist.StageSlotOptions
	var goos, goarch, trackStr string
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
		case arg == "--dir":
			v, err := takeVal("--dir", &i)
			if err != nil {
				return err
			}
			opts.Dir = v
		case strings.HasPrefix(arg, "--dir="):
			opts.Dir = strings.TrimPrefix(arg, "--dir=")
		case arg == "--track":
			v, err := takeVal("--track", &i)
			if err != nil {
				return err
			}
			trackStr = v
		case strings.HasPrefix(arg, "--track="):
			trackStr = strings.TrimPrefix(arg, "--track=")
		case arg == "--version":
			v, err := takeVal("--version", &i)
			if err != nil {
				return err
			}
			opts.Version = v
		case strings.HasPrefix(arg, "--version="):
			opts.Version = strings.TrimPrefix(arg, "--version=")
		case arg == "--checksums-sha256":
			v, err := takeVal("--checksums-sha256", &i)
			if err != nil {
				return err
			}
			opts.ChecksumsSHA256 = v
		case strings.HasPrefix(arg, "--checksums-sha256="):
			opts.ChecksumsSHA256 = strings.TrimPrefix(arg, "--checksums-sha256=")
		case arg == "--binary-sha256":
			v, err := takeVal("--binary-sha256", &i)
			if err != nil {
				return err
			}
			opts.ExpectedBinarySHA256 = v
		case strings.HasPrefix(arg, "--binary-sha256="):
			opts.ExpectedBinarySHA256 = strings.TrimPrefix(arg, "--binary-sha256=")
		case arg == "--goos":
			v, err := takeVal("--goos", &i)
			if err != nil {
				return err
			}
			goos = v
		case strings.HasPrefix(arg, "--goos="):
			goos = strings.TrimPrefix(arg, "--goos=")
		case arg == "--goarch":
			v, err := takeVal("--goarch", &i)
			if err != nil {
				return err
			}
			goarch = v
		case strings.HasPrefix(arg, "--goarch="):
			goarch = strings.TrimPrefix(arg, "--goarch=")
		case arg == "--publish-to":
			v, err := takeVal("--publish-to", &i)
			if err != nil {
				return err
			}
			opts.PublishTo = v
		case strings.HasPrefix(arg, "--publish-to="):
			opts.PublishTo = strings.TrimPrefix(arg, "--publish-to=")
		default:
			return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown argument %q for __dist stage-slot", arg))
		}
	}
	if goos == "" && goarch == "" {
		opts.Target = dist.HostTarget()
	} else {
		t, err := dist.ParseTarget(goos, goarch)
		if err != nil {
			return err
		}
		opts.Target = t
	}
	if trackStr != "" {
		opts.Track = dist.Track(trackStr)
	}
	return dist.StageSlot(opts)
}

func runDistExec(ctx *Context, args []string) error {
	var repoRoot, version, checksums string
	var forwardArgs []string
	foundSep := false
	takeVal := func(flag string, idx *int) (string, error) {
		if *idx+1 >= len(args) {
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag %s requires a value", flag))
		}
		*idx++
		return args[*idx], nil
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			foundSep = true
			forwardArgs = args[i+1:]
			break
		}
		switch {
		case arg == "--repo":
			v, err := takeVal("--repo", &i)
			if err != nil {
				return err
			}
			repoRoot = v
		case strings.HasPrefix(arg, "--repo="):
			repoRoot = strings.TrimPrefix(arg, "--repo=")
		case arg == "--version":
			v, err := takeVal("--version", &i)
			if err != nil {
				return err
			}
			version = v
		case strings.HasPrefix(arg, "--version="):
			version = strings.TrimPrefix(arg, "--version=")
		case arg == "--checksums-sha256":
			v, err := takeVal("--checksums-sha256", &i)
			if err != nil {
				return err
			}
			checksums = v
		case strings.HasPrefix(arg, "--checksums-sha256="):
			checksums = strings.TrimPrefix(arg, "--checksums-sha256=")
		default:
			return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown argument %q for __dist exec", arg))
		}
	}
	if strings.TrimSpace(repoRoot) == "" || strings.TrimSpace(version) == "" || strings.TrimSpace(checksums) == "" || !foundSep {
		return errcode.New(errcode.ErrInvalidUsage, "__dist exec requires --repo <dir> --version <ver> --checksums-sha256 <sum> -- <args...>")
	}

	cfg, err := config.LoadRepoConfig(repoRoot)
	if err != nil {
		return err
	}
	thin, err := config.InspectThinEntry(repoRoot)
	if err != nil {
		return err
	}
	if err := config.ValidateSymmetricPin(cfg, thin); err != nil {
		return err
	}
	if cfg.MDFVersion != version || cfg.MDFChecksumsSHA256 != checksums {
		return errcode.New(errcode.ErrPinMismatch, "delegated pin arguments do not match repository .mdf/config.yaml")
	}

	pin, err := dist.ParsePin(version, checksums)
	if err != nil {
		return err
	}

	ensureOpts := dist.EnsureOptions{
		SelfCheck: true,
	}
	if pin.Track == dist.TrackRelease {
		baseURL := strings.TrimSpace(os.Getenv("MDF_RELEASE_BASE_URL"))
		if baseURL == "" {
			baseURL = dist.DefaultReleaseURLPrefix + "/" + pin.Version
		}
		ensureOpts.ReleaseBaseURL = baseURL
		ensureOpts.ResolveTargetDocs = dist.BinaryExportTargetDocs
	} else {
		srcRepo := strings.TrimSpace(os.Getenv("MDF_SOURCE_REPO"))
		if srcRepo == "" {
			srcRepo = dist.DefaultSourceRepoURL
		}
		ensureOpts.SourceRepo = srcRepo
	}

	ensureRes, err := dist.Ensure(context.Background(), pin, ensureOpts)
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

	cmd := exec.Command(ensureRes.BinaryPath, forwardArgs...)
	cmd.Dir = workDir
	cmd.Stdin = os.Stdin
	cmd.Stdout = ctx.Stdout
	cmd.Stderr = ctx.Stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return passthroughExitError{code: exitErr.ExitCode()}
		}
		return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("execute pinned binary %s", ensureRes.BinaryPath), err)
	}
	return nil
}
