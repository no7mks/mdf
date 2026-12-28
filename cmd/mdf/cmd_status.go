package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/dispatch"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/route"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/store"
	"github.com/no7mks/mdf/internal/worktree"
)

func init() {
	Register(Command{
		Name:    "status",
		Group:   "core",
		Summary: "以只读探针检视当前仓库状态与各域待检范围",
		Usage:   "mdf status [--against <ref>]",
		Run:     runStatus,
	})
}

type statusDeliveryState struct {
	Slug   string `json:"slug,omitempty"`
	Exists bool   `json:"exists"`
	Path   string `json:"path,omitempty"`
}

type statusScopeData struct {
	Worktree scope.CandidateScope `json:"worktree"`
	Head     scope.CandidateScope `json:"head"`
}

type statusOutputData struct {
	Repo                 gitprobe.RepoInfo   `json:"repo"`
	Branch               string              `json:"branch"`
	BranchKind           scope.BranchKind    `json:"branch_kind"`
	HeadOID              string              `json:"head_oid"`
	Detached             bool                `json:"detached"`
	Unborn               bool                `json:"unborn"`
	Trunk                string              `json:"trunk"`
	TargetRef            string              `json:"target_ref"`
	MergeMode            string              `json:"merge_mode"`
	ConfigPresent        bool                `json:"config_present"`
	BaseState            gitprobe.BaseState  `json:"base_state"`
	BaseOID              string              `json:"base_oid"`
	HeadMatchesWorktree  bool                `json:"head_matches_worktree"`
	WorktreeDivergedPath []string            `json:"worktree_diverged_paths,omitempty"`
	PinOnlyConfigChange  bool                `json:"pin_only_config_change"`
	BaseConfigCorrupted  bool                `json:"base_config_corrupted,omitempty"`
	DeliveryState        statusDeliveryState `json:"delivery_state"`
	Scope                statusScopeData     `json:"scope"`
	Route                route.Plan          `json:"route"`
}

func parseStatusArgs(args []string) (string, error) {
	var against string
	seenAgainst := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--against":
			if seenAgainst {
				return "", errcode.New(errcode.ErrInvalidUsage, "duplicate flag --against")
			}
			if i+1 >= len(args) {
				return "", errcode.New(errcode.ErrInvalidUsage, "flag --against requires a <ref> argument")
			}
			i++
			against = args[i]
			seenAgainst = true
		case strings.HasPrefix(arg, "--against="):
			if seenAgainst {
				return "", errcode.New(errcode.ErrInvalidUsage, "duplicate flag --against")
			}
			against = strings.TrimPrefix(arg, "--against=")
			seenAgainst = true
		case strings.HasPrefix(arg, "-"):
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unknown flag %q for status", arg))
		default:
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unexpected positional argument %q for status", arg))
		}
	}
	if seenAgainst {
		if err := config.ValidateTargetRef(against); err != nil {
			return "", err
		}
	}
	return against, nil
}

func runStatus(ctx *Context, args []string) error {
	againstRef, err := parseStatusArgs(args)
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

	targetOverride := againstRef
	if targetOverride == "" {
		targetOverride = prefetchDeliveryTargetRef(repo)
	}

	eff, err := config.LoadEffective(repo.Root, config.Overrides{TargetRef: targetOverride})
	if err != nil {
		return err
	}

	probeRes, err := gitprobe.Probe(repo, gitprobe.Options{
		TargetRef:            eff.TargetRef,
		PreferRemoteTracking: preferRemoteTrackingTarget(eff, againstRef != ""),
		ManagedPrefixes:      scope.ManagedPrefixes(eff.Repo),
		HistoryPaths:         []string{".mdf/config.yaml"},
	})
	if err != nil {
		return err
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

	delivery := inspectDeliveryState(repo.CommonDir, probeRes.Branch)
	var reqTests map[string][]string
	if delivery.Exists {
		reqTests = resolveDeliveryRequiredTests(repo.CommonDir, delivery.Slug, nil)
	}
	plan, err := route.Evaluate(context.Background(), route.Input{
		Mode:            route.ModeStatus,
		Repo:            repo,
		EffectiveConfig: eff,
		Probe:           probeRes,
		Projection:      proj,
		DeliverySlug:    delivery.Slug,
		RequiredTests:   reqTests,
	})
	if err != nil {
		return err
	}
	warnings := mergeUniqueWarnings(collectStatusWarnings(probeRes.BaseState, eff.TargetRef, proj.BaseConfigCorrupted), plan.Warnings)
	hint := plan.DispatchHint

	env := dispatch.Envelope{
		SchemaVersion: dispatch.SchemaVersion,
		Command:       "status",
		OK:            true,
		Data: statusOutputData{
			Repo:                 repo,
			Branch:               probeRes.Branch,
			BranchKind:           proj.BranchKind,
			HeadOID:              probeRes.HeadOID,
			Detached:             probeRes.Detached,
			Unborn:               probeRes.Unborn,
			Trunk:                eff.Repo.Trunk,
			TargetRef:            eff.TargetRef,
			MergeMode:            eff.Repo.MergeMode,
			ConfigPresent:        eff.Repo.Present,
			BaseState:            probeRes.BaseState,
			BaseOID:              probeRes.BaseOID,
			HeadMatchesWorktree:  proj.HeadMatchesWorktree,
			WorktreeDivergedPath: proj.WorktreeDivergedPath,
			PinOnlyConfigChange:  proj.PinOnlyConfigChange,
			BaseConfigCorrupted:  proj.BaseConfigCorrupted,
			DeliveryState:        delivery,
			Scope: statusScopeData{
				Worktree: proj.Worktree,
				Head:     proj.Head,
			},
			Route: plan,
		},
		DispatchHint: hint,
		Warnings:     warnings,
	}

	if err := dispatch.WriteJSON(ctx.Stdout, env); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "write json output", err)
	}
	return nil
}

func inspectDeliveryState(commonDir, branch string) statusDeliveryState {
	slug := deriveDeliverySlug(branch)
	if slug == "" {
		return statusDeliveryState{}
	}
	exists, p, err := store.StatSlug(commonDir, slug)
	if err != nil {
		return statusDeliveryState{Slug: slug}
	}
	return statusDeliveryState{
		Slug:   slug,
		Exists: exists,
		Path:   p,
	}
}

func deriveDeliverySlug(branch string) string {
	if branch == "" {
		return ""
	}
	var b strings.Builder
	for i := 0; i < len(branch); i++ {
		c := branch[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	slug := strings.Trim(b.String(), ".-")
	if err := store.ValidateSlug(slug); err != nil {
		return ""
	}
	return slug
}

func collectStatusWarnings(baseState gitprobe.BaseState, targetRef string, baseConfigCorrupted bool) []string {
	var warnings []string
	switch baseState {
	case gitprobe.BaseUnborn:
		warnings = append(warnings, "repository has an unborn HEAD (no commits yet)")
	case gitprobe.BaseTargetMissing:
		warnings = append(warnings, fmt.Sprintf("target ref %q not found locally; base tree treated as empty", targetRef))
	case gitprobe.BaseDisjoint:
		warnings = append(warnings, fmt.Sprintf("no common ancestor between %q and HEAD; base tree treated as empty", targetRef))
	}
	if baseConfigCorrupted {
		warnings = append(warnings, "historical .mdf/config.yaml at base commit is invalid; falling back to conservative scope")
	}
	return warnings
}

func buildStatusHint(userCfg config.UserConfig, cand scope.CandidateScope) *dispatch.Hint {
	if !cand.CodeReview.EmptyScope {
		paths := make([]string, 0, len(cand.CodeReview.Changed))
		for _, ch := range cand.CodeReview.Changed {
			paths = append(paths, ch.Path)
		}
		return &dispatch.Hint{
			Role:     "code_review",
			Scope:    paths,
			ReadOnly: true,
			Agents:   mapAgentPrefs(userCfg.Stages["code_review"]),
		}
	}
	if !cand.Fact.EmptyScope {
		seen := make(map[string]struct{})
		for _, list := range [][]string{
			cand.Fact.ChangedFactDocs,
			cand.Fact.ChangedContracts,
			cand.Fact.ChangedReviewRules,
			cand.Fact.ChangedBehaviorSources,
		} {
			for _, p := range list {
				seen[p] = struct{}{}
			}
		}
		factScope := make([]string, 0, len(seen))
		for p := range seen {
			factScope = append(factScope, p)
		}
		sort.Strings(factScope)
		return &dispatch.Hint{
			Role:     "fact_audit",
			Scope:    factScope,
			ReadOnly: true,
			Agents:   mapAgentPrefs(userCfg.Stages["fact_audit"]),
		}
	}
	return nil
}

func mapAgentPrefs(in []config.AgentPref) []dispatch.AgentPref {
	if len(in) == 0 {
		return nil
	}
	out := make([]dispatch.AgentPref, len(in))
	for i, p := range in {
		out[i] = dispatch.AgentPref{
			Harness: p.Harness,
			Model:   p.Model,
			Effort:  p.Effort,
		}
	}
	return out
}

func mergeUniqueWarnings(lists ...[]string) []string {
	var out []string
	seen := make(map[string]struct{})
	for _, list := range lists {
		for _, w := range list {
			if w == "" {
				continue
			}
			if _, ok := seen[w]; !ok {
				seen[w] = struct{}{}
				out = append(out, w)
			}
		}
	}
	return out
}

// readDeliveryMetaForBranch reads the optional "worktree" section for branch without invoking git.
func readDeliveryMetaForBranch(commonDir, branch string) (worktree.DeliveryMeta, bool) {
	if commonDir == "" || branch == "" {
		return worktree.DeliveryMeta{}, false
	}
	slug := deriveDeliverySlug(branch)
	if slug == "" {
		return worktree.DeliveryMeta{}, false
	}
	exists, _, err := store.StatSlug(commonDir, slug)
	if err != nil || !exists {
		return worktree.DeliveryMeta{}, false
	}
	st, err := store.Open(commonDir, slug)
	if err != nil {
		return worktree.DeliveryMeta{}, false
	}
	raw, secExists, corrupted, err := st.ReadSection("worktree")
	if err != nil || corrupted || !secExists || len(raw) == 0 {
		return worktree.DeliveryMeta{}, false
	}
	var meta worktree.DeliveryMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return worktree.DeliveryMeta{}, false
	}
	return meta, true
}
