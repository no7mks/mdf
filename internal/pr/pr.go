package pr

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
)

// SubmitOptions configures non-force branch push, idempotent PR create/update, and optional pr.Watch.
type SubmitOptions struct {
	WorkDir            string
	Remote             string // default "origin"
	Branch             string
	Base               string
	LocalHeadOID       string
	InitialBase        string
	Title              string
	ExplicitTitle      bool
	Body               string
	ExplicitBody       bool
	IssueRef           string
	Draft              bool
	NoWatch            bool
	WaitMerge          bool
	RequireChecks      bool
	AllowSkipped       bool
	Timeout            time.Duration
	Interval           time.Duration
	IsShallow          bool
	DryRun             bool
	ValidateTitleBody  func(title, body string) error
	ValidateExistingPR func(prNumber int, title, body string) error
	Clock              Clock
	Exec               forge.ExecRunner
}

// SubmitResult captures the structured result of pr.Submit.
type SubmitResult struct {
	Action       string            `json:"action"` // "created", "reused", "updated", "dry_run"
	Pushed       bool              `json:"pushed"`
	Branch       string            `json:"branch"`
	Base         string            `json:"base"`
	HeadSHA      string            `json:"head_sha"`
	DryRun       bool              `json:"dry_run,omitempty"`
	Pull         forge.PullRequest `json:"pull"`
	Watch        *WatchResult      `json:"watch,omitempty"`
	Landing      *LandingState     `json:"landing,omitempty"`
	PlannedTitle string            `json:"planned_title,omitempty"`
}

// Submit checks existing open PR identity BEFORE pushing, pushes non-force, idempotently creates
// or updates the pull request, and optionally watches checks/merge and confirms landing.
func Submit(ctx context.Context, client forge.PRClient, opts SubmitOptions) (SubmitResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if client == nil {
		return SubmitResult{}, errcode.New(errcode.ErrForgeUnavailable, "pr submit requires a PRClient")
	}
	if strings.TrimSpace(opts.Branch) == "" || strings.TrimSpace(opts.Base) == "" {
		return SubmitResult{}, errcode.New(errcode.ErrInvalidUsage, "pr submit requires non-empty branch and base")
	}
	if !forge.IsValidSHA40(opts.LocalHeadOID) {
		return SubmitResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid local head OID %q", opts.LocalHeadOID))
	}
	remote := opts.Remote
	if remote == "" {
		remote = "origin"
	}

	// NB5: Resolve existing PR BEFORE pushing so cross-base, Draft+--wait-merge, or
	// forge-merged-but-unlanded mismatches never push commits or mutate the remote.
	var existing *forge.PullRequest
	resolved, resolveErr := client.ResolvePR(ctx, opts.Branch, 0)
	if resolveErr == nil {
		if resolved.State == "open" && !resolved.Merged {
			if !resolved.SameRepo {
				return SubmitResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("existing open PR #%d for branch %q belongs to a cross-repo fork", resolved.Number, opts.Branch))
			}
			if resolved.BaseRef != opts.Base {
				return SubmitResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("existing open PR #%d targets base %q instead of %q; refusing to push or silently retarget", resolved.Number, resolved.BaseRef, opts.Base))
			}
			if resolved.Draft && opts.WaitMerge {
				return SubmitResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("PR #%d is a Draft and cannot trigger auto-merge under --wait-merge", resolved.Number))
			}
			cp := resolved
			existing = &cp
		} else if resolved.SameRepo && resolved.Merged && resolved.BaseRef == opts.Base && resolved.HeadRef == opts.Branch && resolved.HeadSHA == opts.LocalHeadOID {
			return SubmitResult{}, errcode.New(errcode.ErrNotMerged, fmt.Sprintf(
				"PR #%d is marked merged on forge, but %s (%s) is not yet confirmed landed on %s; wait for target branch propagation and retry 'mdf merge' or 'mdf close-out'",
				resolved.Number, opts.Branch, opts.LocalHeadOID, opts.Base,
			))
		}
	} else if code, ok := errcode.CodeOf(resolveErr); !ok || code != errcode.ErrForgeNotFound {
		return SubmitResult{}, resolveErr
	}

	if existing == nil && opts.Draft && opts.WaitMerge {
		return SubmitResult{}, errcode.New(errcode.ErrDeliveryBlocked, "--draft cannot be combined with --wait-merge because Draft PRs do not auto-merge")
	}

	title, body := resolvePRTitleAndBody(ctx, opts)
	if existing != nil && opts.ValidateExistingPR != nil {
		if err := opts.ValidateExistingPR(existing.Number, existing.Title, existing.Body); err != nil {
			return SubmitResult{}, err
		}
	}
	if opts.ValidateTitleBody != nil {
		effTitle, effBody := title, body
		if existing != nil {
			if !opts.ExplicitTitle {
				effTitle = existing.Title
			}
			if !opts.ExplicitBody {
				effBody = existing.Body
			}
		}
		if err := opts.ValidateTitleBody(effTitle, effBody); err != nil {
			return SubmitResult{}, err
		}
	}

	if opts.DryRun {
		res := SubmitResult{
			Action:       "dry_run",
			Pushed:       false,
			Branch:       opts.Branch,
			Base:         opts.Base,
			HeadSHA:      opts.LocalHeadOID,
			DryRun:       true,
			PlannedTitle: title,
		}
		if existing != nil {
			res.Pull = *existing
		}
		return res, nil
	}

	// Non-force push of the exact verified commit OID (never movable refs/heads/<branch>, --force, or --force-with-lease).
	refspec := fmt.Sprintf("%s:refs/heads/%s", opts.LocalHeadOID, opts.Branch)
	pRes, err := runGit(ctx, opts.Exec, opts.WorkDir, false, "push", remote, refspec)
	if err != nil {
		return SubmitResult{}, err
	}
	if pRes.ExitCode != 0 {
		stderr := strings.TrimSpace(string(pRes.Stderr))
		low := strings.ToLower(stderr)
		if strings.Contains(low, "non-fast-forward") || strings.Contains(low, "[rejected]") || strings.Contains(low, "fetch first") {
			return SubmitResult{}, errcode.New(errcode.ErrDeliveryBlocked, fmt.Sprintf("non-fast-forward push rejected for %s/%s; run 'git merge' to reconcile remote commits: %s", remote, opts.Branch, stderr))
		}
		return SubmitResult{}, errcode.New(errcode.ErrForgeUnavailable, fmt.Sprintf("git push %s %s failed: %s", remote, opts.Branch, stderr))
	}

	var (
		pull   forge.PullRequest
		action string
	)
	if existing != nil {
		needUpdate := false
		var upd forge.UpdatePRInput
		if opts.ExplicitTitle && opts.Title != existing.Title {
			t := opts.Title
			upd.Title = &t
			needUpdate = true
		}
		if opts.ExplicitBody && opts.Body != existing.Body {
			b := opts.Body
			upd.Body = &b
			needUpdate = true
		}
		if needUpdate {
			updated, uErr := client.UpdatePR(ctx, existing.Number, upd)
			if uErr != nil {
				return SubmitResult{}, uErr
			}
			pull = updated
			action = "updated"
		} else {
			pull = *existing
			pull.HeadSHA = opts.LocalHeadOID
			action = "reused"
		}
	} else {
		created, cErr := client.CreatePR(ctx, forge.CreatePRInput{
			Title: title,
			Body:  body,
			Head:  opts.Branch,
			Base:  opts.Base,
			Draft: opts.Draft,
		})
		if cErr != nil {
			return SubmitResult{}, cErr
		}
		pull = created
		action = "created"
	}

	out := SubmitResult{
		Action:  action,
		Pushed:  true,
		Branch:  opts.Branch,
		Base:    opts.Base,
		HeadSHA: opts.LocalHeadOID,
		Pull:    pull,
	}

	if !opts.NoWatch {
		wRes, wErr := Watch(ctx, client, WatchOptions{
			PRNumber:      pull.Number,
			Branch:        opts.Branch,
			ExpectedHead:  opts.LocalHeadOID,
			Timeout:       opts.Timeout,
			InitialDelay:  opts.Interval,
			AllowSkipped:  opts.AllowSkipped,
			WaitMerge:     opts.WaitMerge,
			RequireChecks: opts.RequireChecks,
			Clock:         opts.Clock,
		})
		if wErr != nil {
			return SubmitResult{}, wrapSubmitWatchError(action, pull, wErr)
		}
		out.Watch = &wRes
		if wRes.Status == StatusMerged {
			landing, lErr := CheckLanding(ctx, CheckLandingOptions{
				WorkDir:      opts.WorkDir,
				MergeMode:    "pr",
				Remote:       remote,
				Branch:       opts.Branch,
				TargetRef:    opts.Base,
				LocalHeadOID: opts.LocalHeadOID,
				InitialBase:  opts.InitialBase,
				PRNumber:     pull.Number,
				IsShallow:    opts.IsShallow,
				SkipFetch:    false,
				Client:       client,
				Exec:         opts.Exec,
			})
			if lErr != nil {
				return SubmitResult{}, lErr
			}
			out.Landing = &landing
		}
	}

	return out, nil
}

func resolvePRTitleAndBody(ctx context.Context, opts SubmitOptions) (string, string) {
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		res, err := runGit(ctx, opts.Exec, opts.WorkDir, false, "--no-optional-locks", "log", "-1", "--format=%s", opts.LocalHeadOID)
		if err == nil && res.ExitCode == 0 {
			title = strings.TrimSpace(string(res.Stdout))
		}
		if title == "" {
			title = fmt.Sprintf("chore(delivery): 交付分支 %s", opts.Branch)
		}
	}

	body := opts.Body
	if !opts.ExplicitBody {
		var lines []string
		if opts.IssueRef != "" {
			lines = append(lines, "Ref "+strings.TrimSpace(opts.IssueRef))
		}
		body = strings.Join(lines, "\n")
	} else if opts.IssueRef != "" && !strings.Contains(body, strings.TrimSpace(opts.IssueRef)) {
		if body != "" && !strings.HasSuffix(body, "\n") {
			body += "\n"
		}
		body += "\nRef " + strings.TrimSpace(opts.IssueRef)
	}
	return title, body
}

func wrapSubmitWatchError(action string, pull forge.PullRequest, wErr error) error {
	if pull.Number <= 0 {
		return wErr
	}
	code, ok := errcode.CodeOf(wErr)
	if !ok {
		code = errcode.ErrInternal
	}
	ref := fmt.Sprintf("PR #%d", pull.Number)
	if u := strings.TrimSpace(pull.URL); u != "" && !strings.ContainsAny(u, "\r\n") {
		ref = fmt.Sprintf("PR #%d (%s)", pull.Number, u)
	}
	return errcode.Wrap(code, fmt.Sprintf(
		"%s %s, but watch failed (resume with 'mdf pr watch --pr %d' or rerun 'mdf pr')",
		ref, action, pull.Number,
	), wErr)
}
