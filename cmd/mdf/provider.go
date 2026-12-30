package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/forge/feishu"
	"github.com/no7mks/mdf/internal/forge/github"
	"github.com/no7mks/mdf/internal/forge/gitlab"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/verify"
	"github.com/no7mks/mdf/internal/workitem"
	"github.com/no7mks/mdf/internal/worktree"
)

type workItemDeps struct {
	Runner forge.ExecRunner
	Git    gitprobe.GitRunner
	Client forge.WorkItemClient
	Now    func() time.Time
}

type workItemRuntime struct {
	workDir    string
	gitRunner  gitprobe.GitRunner
	execRunner forge.ExecRunner
	nowFn      func() time.Time
	repo       gitprobe.RepoInfo
	eff        config.EffectiveConfig
}

func openWorkItemContext(workDir string, deps workItemDeps) (workItemRuntime, error) {
	rt := workItemRuntime{
		workDir:    workDir,
		gitRunner:  deps.Git,
		execRunner: deps.Runner,
		nowFn:      deps.Now,
	}
	if rt.gitRunner == nil {
		rt.gitRunner = gitprobe.ExecGitRunner{}
	}
	if rt.execRunner == nil {
		rt.execRunner = forge.OSExecRunner{}
	}
	if rt.nowFn == nil {
		rt.nowFn = time.Now
	}
	repo, err := gitprobe.DiscoverRepo(workDir)
	if err != nil {
		return workItemRuntime{}, err
	}
	eff, err := config.LoadEffective(repo.Root, config.Overrides{})
	if err != nil {
		return workItemRuntime{}, err
	}
	rt.repo = repo
	rt.eff = eff
	return rt, nil
}

func openWorkItemCLI(ctx *Context, deps workItemDeps) (workItemRuntime, error) {
	workDir, err := resolveWorkDir(ctx)
	if err != nil {
		return workItemRuntime{}, err
	}
	return openWorkItemContext(workDir, deps)
}

type flagCursor struct {
	args []string
	i    int
	seen map[string]bool
}

func newFlagCursor(args []string) *flagCursor {
	return &flagCursor{args: args, seen: make(map[string]bool)}
}

func splitFlag(raw string) (name, inline string, hasInline bool) {
	if eq := strings.IndexByte(raw, '='); eq >= 0 {
		return raw[:eq], raw[eq+1:], true
	}
	return raw, "", false
}

func (c *flagCursor) markOnce(name string) error {
	if c.seen[name] {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("duplicate flag %s", name))
	}
	c.seen[name] = true
	return nil
}

func (c *flagCursor) boolFlag(name string, hasInline bool) error {
	if hasInline {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag %s does not accept a value", name))
	}
	return c.markOnce(name)
}

func (c *flagCursor) nextVal(name, inline string, hasInline bool) (string, error) {
	if hasInline {
		return inline, nil
	}
	if c.i+1 >= len(c.args) {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("flag %s requires a value", name))
	}
	c.i++
	return c.args[c.i], nil
}

func (c *flagCursor) valueOnce(name, inline string, hasInline bool) (string, error) {
	if err := c.markOnce(name); err != nil {
		return "", err
	}
	return c.nextVal(name, inline, hasInline)
}

func (c *flagCursor) repoFlag(inline string, hasInline bool) (string, forge.RepoRef, error) {
	val, err := c.valueOnce("--repo", inline, hasInline)
	if err != nil {
		return "", forge.RepoRef{}, err
	}
	ref, err := forge.ParseRepoArg(val)
	if err != nil {
		return "", forge.RepoRef{}, err
	}
	return val, ref, nil
}

func (c *flagCursor) requireTestFlag(inline string, hasInline bool) (workitem.RegressionSpec, error) {
	val, err := c.nextVal("--require-test", inline, hasInline)
	if err != nil {
		return workitem.RegressionSpec{}, err
	}
	return workitem.ParseSingleRegressionSpec(val)
}

func readOriginForgeRepo(gitRunner gitprobe.GitRunner, repoRoot string) (ref forge.RepoRef, provider string, hasOrigin bool, err error) {
	if repoRoot == "" {
		return forge.RepoRef{}, "", false, nil
	}
	if gitRunner == nil {
		gitRunner = gitprobe.ExecGitRunner{}
	}
	res, gErr := gitRunner.Run(repoRoot, nil, "--no-optional-locks", "config", "--get", "remote.origin.url")
	if gErr != nil {
		return forge.RepoRef{}, "", false, errcode.Wrap(errcode.ErrForgeUnavailable, "failed to read remote.origin.url", gErr)
	}
	rawURL := strings.TrimSpace(string(res.Stdout))
	if res.ExitCode != 0 || rawURL == "" {
		return forge.RepoRef{}, "", false, nil
	}
	if parsedRef, ok := forge.ParseGitHubRemote(rawURL); ok {
		return parsedRef, "github", true, nil
	}
	if parsedRef, ok := forge.ParseGitLabRemote(rawURL, os.Getenv("GITLAB_HOST")); ok {
		return parsedRef, "gitlab", true, nil
	}
	return forge.RepoRef{}, "", true, nil
}

func finalizeExplicitRepoRef(gitRunner gitprobe.GitRunner, repoRoot, explicitSlug string, explicitRef forge.RepoRef) (forge.RepoRef, string, error) {
	if explicitRef.Owner == "" || explicitRef.Name == "" {
		parsed, err := forge.ParseRepoArg(explicitSlug)
		if err != nil {
			return forge.RepoRef{}, "", err
		}
		explicitRef = parsed
	}
	if explicitRef.Host != "" {
		if strings.EqualFold(explicitRef.Host, "github.com") {
			explicitRef.Host = "github.com"
			return explicitRef, "github", nil
		}
		return explicitRef, "gitlab", nil
	}

	isSubgroup := strings.ContainsRune(explicitRef.Owner, '/')
	if repoRoot != "" {
		originRef, originProv, _, err := readOriginForgeRepo(gitRunner, repoRoot)
		if err != nil {
			return forge.RepoRef{}, "", err
		}
		switch originProv {
		case "github":
			if isSubgroup {
				return forge.RepoRef{}, "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid GitHub repository slug %q (expected <owner>/<repo>)", explicitSlug))
			}
			explicitRef.Host = "github.com"
			return explicitRef, "github", nil
		case "gitlab":
			explicitRef.Host = originRef.Host
			return explicitRef, "gitlab", nil
		}
	}

	if envHost, ok := forge.NormalizeGitLabHost(os.Getenv("GITLAB_HOST")); ok {
		explicitRef.Host = envHost
		return explicitRef, "gitlab", nil
	}
	if isSubgroup {
		return forge.RepoRef{}, "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid repository slug %q (3+ segment subgroup requires explicit <host>/..., a GitLab origin, or GITLAB_HOST)", explicitSlug))
	}
	explicitRef.Host = "github.com"
	return explicitRef, "github", nil
}

type forgeFullClient interface {
	forge.PRClient
	forge.CommitChecksClient
	forge.WorkItemClient
}

func newForgeClient(provider string, ref forge.RepoRef, execRunner forge.ExecRunner, workDir string) forgeFullClient {
	if provider == "gitlab" {
		return &gitlab.Client{Repo: ref, Runner: execRunner, WorkDir: workDir}
	}
	return &github.Client{Repo: ref, Runner: execRunner, WorkDir: workDir}
}

func resolvePRClient(deps prWatchDeps, gitRunner gitprobe.GitRunner, execRunner forge.ExecRunner, repoRoot, workDir, explicitSlug string, explicitRef forge.RepoRef) (forge.PRClient, error) {
	if deps.Client != nil {
		return deps.Client, nil
	}
	if explicitSlug != "" {
		ref, prov, err := finalizeExplicitRepoRef(gitRunner, repoRoot, explicitSlug, explicitRef)
		if err != nil {
			return nil, err
		}
		return newForgeClient(prov, ref, execRunner, workDir), nil
	}
	parsedRef, prov, _, err := readOriginForgeRepo(gitRunner, repoRoot)
	if err != nil {
		return nil, err
	}
	if prov == "" {
		return nil, errcode.New(errcode.ErrForgeUnavailable, "no valid GitHub/GitLab remote.origin.url configured (pass --repo <owner/repo>)")
	}
	return newForgeClient(prov, parsedRef, execRunner, workDir), nil
}

func resolveCloseOutPRClient(deps prWatchDeps, gitRunner gitprobe.GitRunner, execRunner forge.ExecRunner, repoRoot, workDir, explicitSlug string, explicitRef forge.RepoRef, prNumber int) (forge.PRClient, error) {
	if deps.Client != nil {
		return deps.Client, nil
	}
	if explicitSlug != "" {
		ref, prov, err := finalizeExplicitRepoRef(gitRunner, repoRoot, explicitSlug, explicitRef)
		if err != nil {
			return nil, err
		}
		return newForgeClient(prov, ref, execRunner, workDir), nil
	}
	parsedRef, prov, hasOrigin, err := readOriginForgeRepo(gitRunner, repoRoot)
	if err != nil {
		return nil, err
	}
	if !hasOrigin {
		return nil, errcode.New(errcode.ErrForgeUnavailable, "remote 'origin' is not configured")
	}
	if prov != "" {
		return newForgeClient(prov, parsedRef, execRunner, workDir), nil
	}
	if prNumber > 0 {
		return nil, errcode.New(errcode.ErrForgeUnavailable, "explicit --pr requires a GitHub/GitLab remote.origin.url or --repo <owner/repo>")
	}
	return nil, nil
}

func resolveCommitChecksClient(deps publishDeps, gitRunner gitprobe.GitRunner, execRunner forge.ExecRunner, repoRoot, workDir, repoSlug string, repoRef forge.RepoRef) (forge.CommitChecksClient, bool, string, error) {
	if deps.CommitsClient != nil {
		return deps.CommitsClient, true, "", nil
	}
	if repoSlug != "" {
		ref, prov, err := finalizeExplicitRepoRef(gitRunner, repoRoot, repoSlug, repoRef)
		if err != nil {
			return nil, false, "", err
		}
		return newForgeClient(prov, ref, execRunner, workDir), true, prov, nil
	}
	parsedRef, prov, _, err := readOriginForgeRepo(gitRunner, repoRoot)
	if err != nil {
		return nil, false, "", err
	}
	if prov == "" {
		return nil, false, "", nil
	}
	return newForgeClient(prov, parsedRef, execRunner, workDir), true, prov, nil
}

// resolveWorkItemClient is the single provider mount point for work item backends (GitHub, GitLab, Feishu).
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
		ref, prov, err := finalizeExplicitRepoRef(gitRunner, repoRoot, explicitSlug, explicitRef)
		if err != nil {
			return nil, "", false, err
		}
		return newForgeClient(prov, ref, execRunner, workDir), ref.Slug(), true, nil
	}
	if repoRoot != "" {
		repoCfg, cfgErr := config.LoadRepoConfig(repoRoot)
		if cfgErr != nil {
			return nil, "", false, cfgErr
		}
		if repoCfg.FeishuSpaceURI != "" {
			return &feishu.Client{SpaceURI: repoCfg.FeishuSpaceURI, Runner: execRunner, WorkDir: workDir}, repoCfg.FeishuSpaceURI, true, nil
		}
	}
	parsedRef, prov, _, err := readOriginForgeRepo(gitRunner, repoRoot)
	if err != nil {
		return nil, "", false, err
	}
	if prov != "" {
		return newForgeClient(prov, parsedRef, execRunner, workDir), parsedRef.Slug(), true, nil
	}
	return nil, "", false, nil
}

func errMissingWorkItemPlatform(command, localAlternative string) error {
	msg := fmt.Sprintf(
		"%s requires a work item platform (GitHub/GitLab remote.origin.url, --repo <owner/repo> or <host>/<group>/<repo> with optional GITLAB_HOST, or .mdf/config.yaml feishu_space_uri)",
		command,
	)
	if strings.TrimSpace(localAlternative) != "" {
		msg += "; local alternative: " + localAlternative
	}
	return errcode.New(errcode.ErrForgeUnavailable, msg)
}

func collectLocalSanitizePrefixes(rt workItemRuntime) []string {
	var raw []string
	raw = append(raw, rt.repo.Root, rt.repo.CommonDir)
	if topo, err := worktree.ResolveTopology(rt.repo.Root, rt.gitRunner); err == nil && topo.WorktreesDir != "" {
		raw = append(raw, topo.WorktreesDir)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		raw = append(raw, home)
	}
	if tmp := os.TempDir(); tmp != "" {
		raw = append(raw, tmp)
	}
	if tmpEnv := os.Getenv("TMPDIR"); tmpEnv != "" {
		raw = append(raw, tmpEnv)
	}
	seen := make(map[string]bool, len(raw)*2)
	out := make([]string, 0, len(raw)*2)
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	for _, p := range raw {
		add(p)
		if resolved, err := filepath.EvalSymlinks(p); err == nil && resolved != "" {
			add(resolved)
		}
	}
	return out
}

func resolveWorkItemClientForDelivery(
	prClient forge.PRClient,
	gitRunner gitprobe.GitRunner,
	execRunner forge.ExecRunner,
	repoRoot, workDir, explicitSlug string,
	explicitRef forge.RepoRef,
) forge.WorkItemClient {
	// Preserve injected test mock clients that implement WorkItemClient.
	if prClient != nil {
		switch prClient.(type) {
		case *github.Client, *gitlab.Client:
		default:
			if wi, ok := prClient.(forge.WorkItemClient); ok && wi != nil {
				return wi
			}
		}
	}
	if explicitSlug == "" && repoRoot != "" {
		if repoCfg, err := config.LoadRepoConfig(repoRoot); err == nil && repoCfg.FeishuSpaceURI != "" {
			return &feishu.Client{
				SpaceURI: repoCfg.FeishuSpaceURI,
				Runner:   execRunner,
				WorkDir:  workDir,
			}
		}
	}
	if wi, ok := prClient.(forge.WorkItemClient); ok && wi != nil {
		return wi
	}
	wi, _, _, err := resolveWorkItemClient(workItemDeps{}, gitRunner, execRunner, repoRoot, workDir, explicitSlug, explicitRef)
	if err != nil {
		return nil
	}
	return wi
}

// resolveDeliveryClients resolves both PRClient and WorkItemClient within a single CLI request,
// reading remote.origin.url at most once (zero cross-request caching) and reusing the
// already-loaded feishuSpaceURI from LoadEffective instead of re-reading .mdf/config.yaml.
func resolveDeliveryClients(
	deps prWatchDeps,
	gitRunner gitprobe.GitRunner,
	execRunner forge.ExecRunner,
	repoRoot, workDir, explicitSlug string,
	explicitRef forge.RepoRef,
	feishuSpaceURI string,
) (forge.PRClient, error, forge.WorkItemClient) {
	var (
		prClient forge.PRClient
		prErr    error
	)
	if deps.Client != nil {
		prClient = deps.Client
		// Preserve injected test mock clients that implement WorkItemClient.
		switch deps.Client.(type) {
		case *github.Client, *gitlab.Client:
		default:
			if wi, ok := deps.Client.(forge.WorkItemClient); ok && wi != nil {
				return prClient, nil, wi
			}
		}
	} else if explicitSlug != "" {
		ref, prov, err := finalizeExplicitRepoRef(gitRunner, repoRoot, explicitSlug, explicitRef)
		if err != nil {
			return nil, err, nil
		}
		c := newForgeClient(prov, ref, execRunner, workDir)
		return c, nil, c
	} else {
		ref, prov, _, err := readOriginForgeRepo(gitRunner, repoRoot)
		if err != nil {
			prErr = err
		} else if prov == "" {
			prErr = errcode.New(errcode.ErrForgeUnavailable, "no valid GitHub/GitLab remote.origin.url configured (pass --repo <owner/repo>)")
		} else {
			prClient = newForgeClient(prov, ref, execRunner, workDir)
		}
	}

	if explicitSlug == "" && repoRoot != "" && feishuSpaceURI != "" {
		return prClient, prErr, &feishu.Client{
			SpaceURI: feishuSpaceURI,
			Runner:   execRunner,
			WorkDir:  workDir,
		}
	}
	if wi, ok := prClient.(forge.WorkItemClient); ok && wi != nil {
		return prClient, prErr, wi
	}
	if deps.Client != nil {
		if explicitSlug != "" {
			if ref, prov, err := finalizeExplicitRepoRef(gitRunner, repoRoot, explicitSlug, explicitRef); err == nil {
				return prClient, nil, newForgeClient(prov, ref, execRunner, workDir)
			}
		} else if ref, prov, _, err := readOriginForgeRepo(gitRunner, repoRoot); err == nil && prov != "" {
			return prClient, nil, newForgeClient(prov, ref, execRunner, workDir)
		}
	}
	return prClient, prErr, nil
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

// resolvePartialAutoCloseClient selects the actual Git forge client for --partial
// auto-close keyword checks (including unbound branches and Feishu paired with GitHub/GitLab).
// Pure in-memory construction: zero network calls.
func resolvePartialAutoCloseClient(
	prClient forge.PRClient,
	wiClient forge.WorkItemClient,
	gitRunner gitprobe.GitRunner,
	execRunner forge.ExecRunner,
	repoRoot, workDir string,
) forge.WorkItemClient {
	if prClient != nil {
		if wi, ok := prClient.(forge.WorkItemClient); ok && wi != nil {
			return wi
		}
	}
	if repoRoot != "" {
		if ref, prov, _, err := readOriginForgeRepo(gitRunner, repoRoot); err == nil && (prov == "github" || prov == "gitlab") {
			return newForgeClient(prov, ref, execRunner, workDir)
		}
	}
	return wiClient
}

func buildCloseOutArgs(branch string, prNumber int, repoSlug string, partial bool, includeRemote bool) []string {
	args := []string{"close-out"}
	if branch != "" {
		args = append(args, "--branch", branch)
	}
	if includeRemote {
		if prNumber > 0 {
			args = append(args, "--pr", strconv.Itoa(prNumber))
		}
		if repoSlug != "" {
			args = append(args, "--repo", repoSlug)
		}
	}
	if partial {
		args = append(args, "--partial")
	}
	return args
}

func openMatchingPRForPartial(pull *forge.PullRequest, branch, targetRef string) *forge.PullRequest {
	if pull == nil || pull.State != "open" || pull.Merged || !pull.SameRepo || pull.BaseRef != targetRef {
		return nil
	}
	if branch != "" && pull.HeadRef != branch {
		return nil
	}
	cp := *pull
	return &cp
}

func resolveOpenExistingPRForPartial(ctx context.Context, client forge.PRClient, branch, targetRef string, prNumber int) (*forge.PullRequest, error) {
	if client == nil {
		return nil, nil
	}
	resolved, err := client.ResolvePR(ctx, branch, prNumber)
	if err != nil {
		if code, ok := errcode.CodeOf(err); ok && code == errcode.ErrForgeNotFound {
			return nil, nil
		}
		return nil, err
	}
	return openMatchingPRForPartial(&resolved, branch, targetRef), nil
}

func validatePartialOpenPR(
	openPR *forge.PullRequest,
	binding workitem.DeliveryBinding,
	meta worktree.DeliveryMeta,
	prClient forge.PRClient,
	wiClient forge.WorkItemClient,
	gitRunner gitprobe.GitRunner,
	execRunner forge.ExecRunner,
	repoRoot, workDir string,
) error {
	itemID := binding.ItemID
	if itemID == "" {
		itemID = meta.IssueRef
	}
	partialClient := resolvePartialAutoCloseClient(prClient, wiClient, gitRunner, execRunner, repoRoot, workDir)
	return workitem.ValidatePartialExistingPR(partialClient, itemID, openPR.Number, openPR.Title, openPR.Body)
}

type preWriteWorkItemInput struct {
	Repo             gitprobe.RepoInfo
	Eff              config.EffectiveConfig
	Probe            gitprobe.ProbeResult
	RepoSlug         string
	GitRunner        gitprobe.GitRunner
	Client           forge.WorkItemClient
	PartialClient    forge.WorkItemClient
	ExistingPR       *forge.PullRequest
	HasBinding       bool
	Binding          workitem.DeliveryBinding
	CLIPartial       bool
	CLIRequireTests  []workitem.RegressionSpec
	CandidateTitle   string
	HasExplicitTitle bool
	CandidateBody    string
	CandidateMessage string
}

type preWriteWorkItemResult struct {
	ItemID             string
	Kind               forge.WorkItemKind
	Partial            bool
	Warnings           []string
	ValidateTitleBody  func(title, body string) error
	ValidateExistingPR func(prNumber int, title, body string) error
}

var fixBranchIssueRe = regexp.MustCompile(`^fix/([1-9][0-9]*|(?:jot|prp|bug)-[a-z0-9]{2,16})(?:-|$)`)

// recoverUniqueWorkItemRef identifies a unique associated work item ref from
// existing metadata, a fix/<id> branch name, or the HEAD commit message.
// When multiple candidates are found, ref is empty and all candidates are returned.
func recoverUniqueWorkItemRef(gitRunner gitprobe.GitRunner, repoRoot, branch, headOID, existingRef string, client forge.WorkItemClient) (string, []string) {
	if r := strings.TrimSpace(existingRef); r != "" {
		if norm, err := workitem.NormalizeRef(r); err == nil {
			return norm, []string{norm}
		}
		return r, []string{r}
	}
	if m := fixBranchIssueRe.FindStringSubmatch(strings.ToLower(branch)); len(m) == 2 {
		ref := "#" + m[1]
		if strings.ContainsRune(m[1], '-') {
			ref = strings.ToUpper(m[1])
		}
		return ref, []string{ref}
	}
	if headOID != "" && gitRunner != nil && client != nil {
		if logRes, gErr := gitRunner.Run(repoRoot, nil, "--no-optional-locks", "log", "-1", "--format=%B", headOID); gErr == nil && logRes.ExitCode == 0 {
			uID, unique, cands := workitem.RecoverUniqueItemRef(client, string(logRes.Stdout))
			if unique {
				return uID, cands
			}
			return "", cands
		}
	}
	return "", nil
}

func checkWorkItemBeforeWrite(ctx context.Context, in preWriteWorkItemInput) (preWriteWorkItemResult, error) {
	binding := in.Binding
	hasBinding := in.HasBinding
	meta, _ := readDeliveryMetaForBranch(in.Repo.CommonDir, in.Probe.Branch)

	itemID := strings.TrimSpace(binding.ItemID)
	if itemID == "" {
		itemID = strings.TrimSpace(meta.IssueRef)
	}
	kind := binding.Kind
	partial := binding.Partial || in.CLIPartial
	specs := workitem.MergeRegressionSpecs(binding.RegressionSpecs, in.CLIRequireTests)

	// If <slug>.json was deleted and a unique associated work item is identified with Forge access,
	// fail closed unless the remote work item is read completely and its Bug Regression specs parse cleanly.
	if !hasBinding && in.Client != nil {
		recID, _ := recoverUniqueWorkItemRef(in.GitRunner, in.Repo.Root, in.Probe.Branch, in.Probe.HeadOID, itemID, in.Client)
		if recID != "" {
			itemID = recID
			fixCmd := workitem.FormatFixRecoveryCommand(recID, in.RepoSlug)
			item, gErr := in.Client.GetWorkItem(ctx, recID)
			if gErr != nil {
				return preWriteWorkItemResult{}, errcode.Wrap(workitem.ErrWorkItemBlocked, fmt.Sprintf(
					"cannot verify work item %s after missing local delivery binding (remote read failed; work item kind and Bug regression obligations unknown); restore Forge access and retry or run '%s'",
					recID, fixCmd,
				), gErr)
			}
			if item.SyncState != forge.SyncSynced {
				return preWriteWorkItemResult{}, errcode.New(workitem.ErrWorkItemBlocked, fmt.Sprintf(
					"cannot verify work item %s after missing local delivery binding (sync_state=%s; work item kind and Bug regression obligations incomplete); retry once sync completes or run '%s'",
					recID, item.SyncState, fixCmd,
				))
			}
			isBug := item.Kind == forge.KindBug || workitem.ParseTitle(item.Title).PrefixKind == workitem.PrefixBug
			if kind == "" {
				if isBug {
					kind = forge.KindBug
				} else {
					kind = item.Kind
				}
			}
			if isBug {
				parsedSpecs, pErr := workitem.ParseBugRegressionSpecs(item.Body, nil)
				if pErr != nil {
					return preWriteWorkItemResult{}, pErr
				}
				specs = workitem.MergeRegressionSpecs(specs, parsedSpecs)
			}
		}
	}

	out := preWriteWorkItemResult{
		ItemID:  itemID,
		Kind:    kind,
		Partial: partial,
	}

	if partial {
		partialClient := in.PartialClient
		if partialClient == nil {
			partialClient = in.Client
		}
		if partialClient != nil {
			existingOpen := in.ExistingPR != nil && in.ExistingPR.State == "open" && !in.ExistingPR.Merged
			if existingOpen {
				if err := workitem.ValidatePartialExistingPR(partialClient, itemID, in.ExistingPR.Number, in.ExistingPR.Title, in.ExistingPR.Body); err != nil {
					return preWriteWorkItemResult{}, err
				}
			}
			titleToCheck := in.CandidateTitle
			if existingOpen && !in.HasExplicitTitle {
				titleToCheck = in.ExistingPR.Title
			} else if !in.HasExplicitTitle && strings.TrimSpace(titleToCheck) == "" && in.Probe.HeadOID != "" && in.GitRunner != nil {
				if logRes, gErr := in.GitRunner.Run(in.Repo.Root, nil, "--no-optional-locks", "log", "-1", "--format=%s", in.Probe.HeadOID); gErr == nil && logRes.ExitCode == 0 {
					titleToCheck = strings.TrimSpace(string(logRes.Stdout))
				}
			}
			if err := workitem.ValidatePartialTitleBody(partialClient, itemID, titleToCheck, in.CandidateBody); err != nil {
				return preWriteWorkItemResult{}, err
			}
			if strings.TrimSpace(in.CandidateMessage) != "" {
				if err := workitem.ValidatePartialMessage(partialClient, itemID, in.CandidateMessage); err != nil {
					return preWriteWorkItemResult{}, err
				}
			}
			capturedID := itemID
			capturedClient := partialClient
			out.ValidateTitleBody = func(title, body string) error {
				return workitem.ValidatePartialTitleBody(capturedClient, capturedID, title, body)
			}
			out.ValidateExistingPR = func(prNumber int, title, body string) error {
				return workitem.ValidatePartialExistingPR(capturedClient, capturedID, prNumber, title, body)
			}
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

func resolveDeliveryRequiredTests(commonDir, slug string, cliSpecs []workitem.RegressionSpec) map[string][]string {
	var bindingSpecs []workitem.RegressionSpec
	if slug != "" {
		if b, ok, _ := workitem.ReadDeliveryBinding(commonDir, slug); ok {
			bindingSpecs = b.RegressionSpecs
		}
	}
	return workitem.RequiredTestsMap(workitem.MergeRegressionSpecs(bindingSpecs, cliSpecs))
}
