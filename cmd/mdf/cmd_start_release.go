package main

import (
	"fmt"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/release"
	"github.com/no7mks/mdf/internal/worktree"
)

type startReleaseArgs struct {
	version    string
	branch     string
	fromRef    string
	fromCommit string
}

func parseStartReleaseArgs(args []string) (startReleaseArgs, error) {
	var (
		out            startReleaseArgs
		seenFrom       bool
		seenFromCommit bool
		pos            []string
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--from" || strings.HasPrefix(arg, "--from="):
			if seenFrom {
				return out, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --from")
			}
			val, err := extractFlagValue(args, arg, "--from", &i)
			if err != nil {
				return out, err
			}
			if err := config.ValidateTargetRef(val); err != nil {
				return out, err
			}
			out.fromRef = val
			seenFrom = true
		case arg == "--from-commit" || strings.HasPrefix(arg, "--from-commit="):
			if seenFromCommit {
				return out, errcode.New(errcode.ErrInvalidUsage, "duplicate flag --from-commit")
			}
			val, err := extractFlagValue(args, arg, "--from-commit", &i)
			if err != nil {
				return out, err
			}
			if err := config.ValidateTargetRef(val); err != nil {
				return out, err
			}
			out.fromCommit = val
			seenFromCommit = true
		case strings.HasPrefix(arg, "-"):
			return out, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for start release", arg))
		default:
			pos = append(pos, arg)
		}
	}

	var rawVer string
	switch {
	case len(pos) == 2 && pos[0] == "release":
		rawVer = pos[1]
	case len(pos) == 1 && strings.HasPrefix(pos[0], "release/"):
		rawVer = strings.TrimPrefix(pos[0], "release/")
		out.branch = pos[0]
	default:
		return out, errcode.New(errcode.ErrInvalidUsage, "usage: mdf start release <ver> [--from <ref>] [--from-commit <ref>]")
	}

	sv, ok := release.ParseStrictSemVer(rawVer)
	if !ok {
		return out, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid release version %q (expected strict SemVer 2.0 without +build)", rawVer))
	}
	out.version = sv.Bare
	if out.branch == "" {
		out.branch = "release/" + sv.Canonical
	}
	return out, nil
}

type startReleaseOutput struct {
	worktree.StartResult
	Release release.ReleaseMeta `json:"release"`
}

func runStartRelease(ctx *Context, args []string) error {
	parsed, err := parseStartReleaseArgs(args)
	if err != nil {
		return err
	}
	workDir, err := resolveWorkDir(ctx)
	if err != nil {
		return err
	}

	gitRunner := gitprobe.ExecGitRunner{}
	topo, err := worktree.ResolveTopology(workDir, gitRunner)
	if err != nil {
		return err
	}
	repoRoot := topo.CurrentRoot
	if repoRoot == "" {
		repoRoot = topo.MainRoot
	}
	eff, err := config.LoadEffective(repoRoot, config.Overrides{})
	if err != nil {
		return err
	}

	cutRef := eff.Repo.Trunk
	if parsed.fromRef != "" {
		cutRef = parsed.fromRef
	}

	// Read-only cutpoint topology, SemVer ordering & non-empty cutpoint preflight BEFORE creating any worktree/branch!
	lastRes, err := release.ResolveLastTag(release.ResolveLastTagOptions{
		RepoDir:    topo.CommonDir,
		TargetRef:  eff.Repo.Trunk,
		Cutpoint:   cutRef,
		Version:    parsed.version,
		FromCommit: parsed.fromCommit,
		Runner:     gitRunner,
	})
	if err != nil {
		return err
	}
	if err := release.CheckNonEmptyCutpoint(gitRunner, topo.CommonDir, lastRes.DiffBaseOID, lastRes.CutpointOID); err != nil {
		return err
	}

	// Create release branch and sibling worktree at frozen cutpoint OID.
	startRes, err := worktree.Start(worktree.StartOptions{
		WorkDir: workDir,
		Branch:  parsed.branch,
		FromRef: lastRes.CutpointOID,
		Runner:  gitRunner,
	})
	if err != nil {
		return err
	}

	meta := release.ReleaseMeta{
		Version:     parsed.version,
		TargetRef:   eff.Repo.Trunk,
		CutpointOID: lastRes.CutpointOID,
		LastTag:     lastRes.LastTag,
	}
	if parsed.fromCommit != "" {
		meta.FromCommit = lastRes.DiffBaseOID
	}
	if _, err := release.WriteMeta(startRes.CommonDir, startRes.Slug, meta); err != nil {
		return err
	}

	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "start",
		OK:            true,
		Data: startReleaseOutput{
			StartResult: startRes,
			Release:     meta,
		},
	}
	if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}
