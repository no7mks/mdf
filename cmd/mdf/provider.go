package main

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/forge/github"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/verify"
	"github.com/no7mks/mdf/internal/workitem"
)

type workItemDeps struct {
	Runner forge.ExecRunner
	Git    gitprobe.GitRunner
	Client forge.WorkItemClient
	Now    func() time.Time
}

func resolvePRClient(deps prWatchDeps, gitRunner gitprobe.GitRunner, execRunner forge.ExecRunner, repoRoot, workDir, explicitSlug string, explicitRef forge.RepoRef) (forge.PRClient, error) {
	if deps.Client != nil {
		return deps.Client, nil
	}
	if explicitSlug != "" {
		return &github.Client{
			Repo:    explicitRef,
			Runner:  execRunner,
			WorkDir: workDir,
		}, nil
	}
	res, gErr := gitRunner.Run(repoRoot, nil, "--no-optional-locks", "config", "--get", "remote.origin.url")
	if gErr != nil {
		return nil, errcode.Wrap(errcode.ErrForgeUnavailable, "failed to run git for remote.origin.url", gErr)
	}
	parsedRef, ok := forge.ParseGitHubRemote(string(res.Stdout))
	if res.ExitCode != 0 || !ok {
		return nil, errcode.New(errcode.ErrForgeUnavailable, "no valid GitHub remote.origin.url configured (pass --repo <owner/repo>)")
	}
	return &github.Client{
		Repo:    parsedRef,
		Runner:  execRunner,
		WorkDir: workDir,
	}, nil
}

func resolveCloseOutPRClient(deps prWatchDeps, gitRunner gitprobe.GitRunner, execRunner forge.ExecRunner, repoRoot, workDir, explicitSlug string, explicitRef forge.RepoRef, prNumber int) (forge.PRClient, error) {
	if deps.Client != nil {
		return deps.Client, nil
	}
	if explicitSlug != "" {
		return &github.Client{
			Repo:    explicitRef,
			Runner:  execRunner,
			WorkDir: workDir,
		}, nil
	}
	res, gErr := gitRunner.Run(repoRoot, nil, "--no-optional-locks", "config", "--get", "remote.origin.url")
	if gErr != nil {
		return nil, errcode.Wrap(errcode.ErrForgeUnavailable, "failed to read remote.origin.url", gErr)
	}
	rawURL := strings.TrimSpace(string(res.Stdout))
	if res.ExitCode != 0 || rawURL == "" {
		return nil, errcode.New(errcode.ErrForgeUnavailable, "remote 'origin' is not configured")
	}
	if parsedRef, ok := forge.ParseGitHubRemote(rawURL); ok {
		return &github.Client{
			Repo:    parsedRef,
			Runner:  execRunner,
			WorkDir: workDir,
		}, nil
	}
	if prNumber > 0 {
		return nil, errcode.New(errcode.ErrForgeUnavailable, "explicit --pr requires a GitHub remote.origin.url or --repo <owner/repo>")
	}
	// Non-GitHub remote (e.g. local bare remote in isolated testing): CheckLanding still fetches
	// and checks git ancestry + merge parent without requiring GitHub API.
	return nil, nil
}

// resolveWorkItemClient is the single provider mount point for work item backends
// (GitHub in Step 5A; GitLab/Feishu attach here in Step 6A).
// Returns (nil, "", false, nil) when no Forge remote is configured and --repo is unset.
func resolveWorkItemClient(
	deps workItemDeps,
	gitRunner gitprobe.GitRunner,
	execRunner forge.ExecRunner,
	repoRoot, workDir, explicitSlug string,
	explicitRef forge.RepoRef,
) (forge.WorkItemClient, string, bool, error) {
	if deps.Client != nil {
		return deps.Client, explicitSlug, true, nil
	}
	if explicitSlug != "" {
		return &github.Client{
			Repo:    explicitRef,
			Runner:  execRunner,
			WorkDir: workDir,
		}, explicitRef.Slug(), true, nil
	}
	if gitRunner == nil {
		gitRunner = gitprobe.ExecGitRunner{}
	}
	res, gErr := gitRunner.Run(repoRoot, nil, "--no-optional-locks", "config", "--get", "remote.origin.url")
	if gErr != nil {
		return nil, "", false, errcode.Wrap(errcode.ErrForgeUnavailable, "failed to read remote.origin.url", gErr)
	}
	rawURL := strings.TrimSpace(string(res.Stdout))
	if res.ExitCode != 0 || rawURL == "" {
		return nil, "", false, nil
	}
	if parsedRef, ok := forge.ParseGitHubRemote(rawURL); ok {
		return &github.Client{
			Repo:    parsedRef,
			Runner:  execRunner,
			WorkDir: workDir,
		}, parsedRef.Slug(), true, nil
	}
	return nil, "", false, nil
}

func resolveWorkItemClientForDelivery(
	prClient forge.PRClient,
	gitRunner gitprobe.GitRunner,
	execRunner forge.ExecRunner,
	repoRoot, workDir, explicitSlug string,
	explicitRef forge.RepoRef,
) forge.WorkItemClient {
	if wi, ok := prClient.(forge.WorkItemClient); ok && wi != nil {
		return wi
	}
	wi, _, _, err := resolveWorkItemClient(workItemDeps{}, gitRunner, execRunner, repoRoot, workDir, explicitSlug, explicitRef)
	if err != nil {
		return nil
	}
	return wi
}

func syncWorkItemStatusBestEffort(ctx context.Context, client forge.WorkItemClient, itemID string, target forge.WorkItemStatus) []string {
	if client == nil || strings.TrimSpace(itemID) == "" {
		return nil
	}
	st := target
	updated, err := client.UpdateWorkItem(ctx, itemID, forge.UpdateWorkItemInput{Status: &st})
	if err != nil {
		return []string{fmt.Sprintf("work item %s status sync to %s skipped: %v", itemID, target, err)}
	}
	return updated.Warnings
}

type preWriteWorkItemInput struct {
	Repo             gitprobe.RepoInfo
	Eff              config.EffectiveConfig
	Probe            gitprobe.ProbeResult
	Slug             string
	GitRunner        gitprobe.GitRunner
	Client           forge.WorkItemClient
	CLIPartial       bool
	CLIRequireTests  []workitem.RegressionSpec
	CandidateTitle   string
	HasExplicitTitle bool
	CandidateBody    string
	CandidateMessage string
}

type preWriteWorkItemResult struct {
	ItemID            string
	Kind              forge.WorkItemKind
	Partial           bool
	Warnings          []string
	ValidateTitleBody func(title, body string) error
}

var fixBranchIssueRe = regexp.MustCompile(`^fix/([1-9][0-9]*)(?:-|$)`)

func checkWorkItemBeforeWrite(ctx context.Context, in preWriteWorkItemInput) (preWriteWorkItemResult, error) {
	binding, hasBinding, err := workitem.ReadDeliveryBinding(in.Repo.CommonDir, in.Slug)
	if err != nil {
		return preWriteWorkItemResult{}, err
	}
	meta, _ := readDeliveryMetaForBranch(in.Repo.CommonDir, in.Probe.Branch)

	itemID := strings.TrimSpace(binding.ItemID)
	if itemID == "" {
		itemID = strings.TrimSpace(meta.IssueRef)
	}
	kind := binding.Kind
	partial := binding.Partial || in.CLIPartial
	specs := workitem.MergeRegressionSpecs(binding.RegressionSpecs, in.CLIRequireTests)

	// If <slug>.json was deleted, recover remote Bug Regression specs when a unique ref is present.
	if !hasBinding && in.Client != nil {
		recID := itemID
		if recID == "" {
			if m := fixBranchIssueRe.FindStringSubmatch(in.Probe.Branch); len(m) == 2 {
				recID = "#" + m[1]
			}
		}
		if recID == "" && in.Probe.HeadOID != "" && in.GitRunner != nil {
			if logRes, gErr := in.GitRunner.Run(in.Repo.Root, nil, "--no-optional-locks", "log", "-1", "--format=%B", in.Probe.HeadOID); gErr == nil && logRes.ExitCode == 0 {
				if uID, unique, _ := workitem.RecoverUniqueItemRef(in.Client, string(logRes.Stdout)); unique {
					recID = uID
				}
			}
		}
		if recID != "" {
			itemID = recID
			if item, gErr := in.Client.GetWorkItem(ctx, recID); gErr == nil {
				if kind == "" {
					kind = item.Kind
				}
				if item.Kind == forge.KindBug {
					if parsedSpecs, pErr := workitem.ParseBugRegressionSpecs(item.Body, nil); pErr == nil {
						specs = workitem.MergeRegressionSpecs(specs, parsedSpecs)
					}
				}
			}
		}
	}

	out := preWriteWorkItemResult{
		ItemID:  itemID,
		Kind:    kind,
		Partial: partial,
	}

	if partial && itemID != "" && in.Client != nil {
		titleToCheck := in.CandidateTitle
		if !in.HasExplicitTitle && strings.TrimSpace(titleToCheck) == "" && in.Probe.HeadOID != "" && in.GitRunner != nil {
			if logRes, gErr := in.GitRunner.Run(in.Repo.Root, nil, "--no-optional-locks", "log", "-1", "--format=%s", in.Probe.HeadOID); gErr == nil && logRes.ExitCode == 0 {
				titleToCheck = strings.TrimSpace(string(logRes.Stdout))
			}
		}
		if err := workitem.ValidatePartialTitleBody(in.Client, itemID, titleToCheck, in.CandidateBody); err != nil {
			return preWriteWorkItemResult{}, err
		}
		if strings.TrimSpace(in.CandidateMessage) != "" {
			if err := workitem.ValidatePartialTitleBody(in.Client, itemID, in.CandidateMessage, ""); err != nil {
				return preWriteWorkItemResult{}, err
			}
		}
		capturedID := itemID
		capturedClient := in.Client
		out.ValidateTitleBody = func(title, body string) error {
			return workitem.ValidatePartialTitleBody(capturedClient, capturedID, title, body)
		}
	}

	if kind == forge.KindBug || len(specs) > 0 {
		if len(specs) == 0 {
			out.Warnings = append(out.Warnings, "no_regression_test_declared")
		} else {
			recorded, cErr := verify.CheckRecordedTests(verify.Options{
				Repo:            in.Repo,
				EffectiveConfig: in.Eff,
				Probe:           in.Probe,
				Candidate:       verify.CandidateHead,
				RequiredTests:   workitem.RequiredTestsMap(specs),
				GitRunner:       in.GitRunner,
			})
			if cErr != nil {
				return preWriteWorkItemResult{}, cErr
			}
			w, vErr := workitem.ValidateBugRegression(specs, recorded)
			if vErr != nil {
				return preWriteWorkItemResult{}, vErr
			}
			out.Warnings = append(out.Warnings, w...)
		}
	}

	return out, nil
}
