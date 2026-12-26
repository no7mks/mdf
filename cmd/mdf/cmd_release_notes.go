package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/release"
	"github.com/no7mks/mdf/internal/scope"
)

func init() {
	Register(Command{
		Name:    "release-notes",
		Group:   "delivery",
		Summary: "校验并渲染离线暖纸杂志风 HTML 版本说明与 4 态交互式 QA 清单",
		Usage:   "mdf release-notes [--version <ver>] [--date <YYYY-MM-DD>] [--previous <ver>] [--dry-run] [--check]",
		Run:     runReleaseNotes,
	})
}

type releaseNotesCLIArgs struct {
	version   string
	date      string
	previous  string
	dryRun    bool
	checkMode bool
}

type releaseNotesOutput struct {
	Status       string `json:"status"`
	Version      string `json:"version"`
	HTMLPath     string `json:"html_path"`
	UsedMaterial bool   `json:"used_material"`
	EntriesCount int    `json:"entries_count"`
	Written      bool   `json:"written"`
	Noop         bool   `json:"noop"`
	DryRun       bool   `json:"dry_run,omitempty"`
}

func parseReleaseNotesArgs(args []string) (releaseNotesCLIArgs, error) {
	var (
		out  releaseNotesCLIArgs
		seen = make(map[string]bool)
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") {
			return out, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unexpected positional argument %q for release-notes", arg))
		}
		switch arg {
		case "--dry-run":
			out.dryRun = true
			continue
		case "--check":
			out.checkMode = true
			continue
		}
		name := arg
		if eq := strings.IndexByte(arg, '='); eq >= 0 {
			name = arg[:eq]
		}
		switch name {
		case "--version", "--date", "--previous":
			if seen[name] {
				return out, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("duplicate flag %s", name))
			}
			val, err := extractFlagValue(args, arg, name, &i)
			if err != nil {
				return out, err
			}
			seen[name] = true
			switch name {
			case "--version":
				sv, ok := release.ParseStrictSemVer(val)
				if !ok {
					return out, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --version %q (expected strict SemVer 2.0 without +build)", val))
				}
				out.version = sv.Bare
			case "--date":
				out.date = strings.TrimSpace(val)
			case "--previous":
				out.previous = strings.TrimSpace(val)
			}
		default:
			return out, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for release-notes", arg))
		}
	}
	if out.checkMode && out.dryRun {
		return out, errcode.New(errcode.ErrInvalidUsage, "flags --check and --dry-run cannot be used together")
	}
	return out, nil
}

func runReleaseNotes(ctx *Context, args []string) error {
	cliArgs, err := parseReleaseNotesArgs(args)
	if err != nil {
		return err
	}
	workDir, err := resolveWorkDir(ctx)
	if err != nil {
		return err
	}
	repo, err := gitprobe.DiscoverRepo(workDir)
	if err != nil {
		return err
	}
	eff, err := config.LoadEffective(repo.Root, config.Overrides{
		TargetRef: prefetchDeliveryTargetRef(repo),
	})
	if err != nil {
		return err
	}
	probeRes, err := gitprobe.Probe(repo, gitprobe.Options{
		TargetRef:            eff.TargetRef,
		PreferRemoteTracking: preferRemoteTrackingTarget(eff, false),
		ManagedPrefixes:      scope.ManagedPrefixes(eff.Repo),
		HistoryPaths:         []string{".mdf/config.yaml"},
	})
	if err != nil {
		return err
	}

	slug := deriveDeliverySlug(probeRes.Branch)
	meta, hasMeta, err := release.RecoverMeta(repo, probeRes.Branch, eff.TargetRef, slug, gitprobe.ExecGitRunner{}, false)
	if err != nil {
		return err
	}

	bareVer := cliArgs.version
	if bareVer == "" {
		if hasMeta && meta.Version != "" {
			bareVer = meta.Version
		} else if v, ok := release.ParseReleaseBranch(probeRes.Branch); ok {
			bareVer = v
		}
	}
	if bareVer == "" {
		return errcode.New(errcode.ErrInvalidUsage, "release-notes requires --version <ver> when not on a release/* branch")
	}

	// Enforce Post-Publish immutability when mutating HTML for a published release.
	if !cliArgs.checkMode && !cliArgs.dryRun && hasMeta && meta.PublishedCommit != "" && meta.Version == bareVer {
		return errcode.New(release.ErrReleaseImmutable, fmt.Sprintf("release v%s is locked to published commit %s; refusing to rewrite release notes HTML", bareVer, meta.PublishedCommit))
	}

	clBytes, err := os.ReadFile(filepath.Join(repo.Root, "CHANGELOG.md"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errcode.New(release.ErrReleaseNotesInvalid, "CHANGELOG.md not found")
		}
		return errcode.Wrap(errcode.ErrInternal, "read CHANGELOG.md", err)
	}
	_, sec, _, err := release.ParseChangelogSection(clBytes, bareVer, release.ErrReleaseNotesInvalid)
	if err != nil {
		return err
	}
	if sec == nil {
		return errcode.New(release.ErrReleaseNotesInvalid, fmt.Sprintf("CHANGELOG.md has no section for version %s", bareVer))
	}
	entries, err := release.ParseChangelogEntries(*sec)
	if err != nil {
		return err
	}

	dateStr := cliArgs.date
	if dateStr == "" {
		dateStr = sec.Date
	}
	if dateStr == "" {
		dateStr = time.Now().UTC().Format("2006-01-02")
	}
	prev := cliArgs.previous
	if prev == "" && hasMeta && meta.LastTag != "" {
		prev = meta.LastTag
	}
	if prev == "" {
		prev = "无"
	}

	jsonRel := release.ReleaseNotesJSONPath(bareVer)
	jsonFull := filepath.Join(repo.Root, filepath.FromSlash(jsonRel))
	htmlRel := release.ReleaseNotesHTMLPath(bareVer)
	htmlFull := filepath.Join(repo.Root, filepath.FromSlash(htmlRel))

	var (
		rendered     string
		usedMaterial bool
	)
	if rawJSON, rErr := os.ReadFile(jsonFull); rErr == nil {
		usedMaterial = true
		rendered, err = release.RenderReleaseNotes(rawJSON, entries, release.RenderNotesOptions{
			Version:  release.TagName(bareVer),
			Date:     dateStr,
			Previous: prev,
		})
		if err != nil {
			return err
		}
	} else if errors.Is(rErr, os.ErrNotExist) {
		rendered, err = release.RenderConciseReleaseNotes(entries, release.RenderNotesOptions{
			Version:  release.TagName(bareVer),
			Date:     dateStr,
			Previous: prev,
		})
		if err != nil {
			return err
		}
	} else {
		return errcode.Wrap(errcode.ErrInternal, "read "+jsonRel, rErr)
	}

	existingHTML, readHTMLErr := os.ReadFile(htmlFull)
	htmlExists := readHTMLErr == nil
	if readHTMLErr != nil && !errors.Is(readHTMLErr, os.ErrNotExist) {
		return errcode.Wrap(errcode.ErrInternal, "read "+htmlRel, readHTMLErr)
	}
	newBytes := []byte(rendered)

	out := releaseNotesOutput{
		Version:      bareVer,
		HTMLPath:     htmlRel,
		UsedMaterial: usedMaterial,
		EntriesCount: len(entries),
		DryRun:       cliArgs.dryRun,
	}

	switch {
	case cliArgs.checkMode:
		if !htmlExists {
			return errcode.New(release.ErrReleaseNotesInvalid, fmt.Sprintf("%s does not exist", htmlRel))
		}
		if err := release.AuditRenderedHTML(string(existingHTML), entries); err != nil {
			return err
		}
		if !bytes.Equal(existingHTML, newBytes) {
			return errcode.New(release.ErrReleaseNotesInvalid, fmt.Sprintf("%s is out of date with CHANGELOG.md / release-notes.json", htmlRel))
		}
		out.Status = "valid"
		out.Noop = true
	case cliArgs.dryRun:
		out.Status = "dry_run"
		out.Noop = htmlExists && bytes.Equal(existingHTML, newBytes)
	default:
		if htmlExists && bytes.Equal(existingHTML, newBytes) {
			out.Status = "up_to_date"
			out.Written = false
			out.Noop = true
		} else {
			if err := release.WriteFileAtomic(htmlFull, newBytes, 0o644); err != nil {
				return err
			}
			out.Status = "written"
			out.Written = true
			out.Noop = false
		}
	}

	return writeEnvelopeJSON(ctx.Stdout, "release-notes", out, nil)
}
