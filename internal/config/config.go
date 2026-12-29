package config

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/no7mks/mdf/internal/errcode"
)

// DefaultFactRoots is the default fact documentation roots when fact_roots is omitted.
var DefaultFactRoots = []string{"docs/system", "docs/user-guide"}

// ReviewPolicy holds repository-level team review settings (never personal model prefs).
type ReviewPolicy struct {
	MinReviewers       int  `json:"min_reviewers,omitempty"`
	RequireIndependent bool `json:"require_independent,omitempty"`
}

// ReleaseVerification declares optional repository-level release verification settings
// under Repo-Scope .mdf/config.yaml (verification.release).
type ReleaseVerification struct {
	TestCmd         string             `json:"test_cmd,omitempty"`
	CoverageCmd     string             `json:"coverage_cmd,omitempty"`
	CoverageMin     float64            `json:"coverage_min,omitempty"`
	CoverageTargets map[string]float64 `json:"coverage_targets,omitempty"`
	ExtraInputs     []string           `json:"extra_inputs,omitempty"`
	ExternalState   bool               `json:"external_state,omitempty"`
	Manual          []string           `json:"manual,omitempty"`
}

// IsEmpty reports whether no repository-level release verification field is configured.
func (r ReleaseVerification) IsEmpty() bool {
	return strings.TrimSpace(r.TestCmd) == "" &&
		strings.TrimSpace(r.CoverageCmd) == "" &&
		r.CoverageMin == 0 &&
		len(r.CoverageTargets) == 0 &&
		len(r.ExtraInputs) == 0 &&
		!r.ExternalState &&
		len(r.Manual) == 0
}

// HasCommands reports whether at least one repository-level release command is configured.
func (r ReleaseVerification) HasCommands() bool {
	return strings.TrimSpace(r.TestCmd) != "" ||
		strings.TrimSpace(r.CoverageCmd) != ""
}

// ModuleReleaseVerification declares optional module-level release verification overrides
// under Repo-Scope .mdf/config.yaml (modules.<name>.release).
type ModuleReleaseVerification struct {
	TestCmd         string             `json:"test_cmd,omitempty"`
	CoverageCmd     string             `json:"coverage_cmd,omitempty"`
	CoverageMin     float64            `json:"coverage_min,omitempty"`
	CoverageTargets map[string]float64 `json:"coverage_targets,omitempty"`
	ExtraInputs     []string           `json:"extra_inputs,omitempty"`
	ExternalState   bool               `json:"external_state,omitempty"`
	Parallel        bool               `json:"parallel,omitempty"`
}

// IsEmpty reports whether no module-level release verification field is configured.
func (r ModuleReleaseVerification) IsEmpty() bool {
	return strings.TrimSpace(r.TestCmd) == "" &&
		strings.TrimSpace(r.CoverageCmd) == "" &&
		r.CoverageMin == 0 &&
		len(r.CoverageTargets) == 0 &&
		len(r.ExtraInputs) == 0 &&
		!r.ExternalState &&
		!r.Parallel
}

// RepoVerification declares optional repository-level verification step overrides
// under Repo-Scope .mdf/config.yaml.
type RepoVerification struct {
	LintCmd         string               `json:"lint_cmd,omitempty"`
	BuildCmd        string               `json:"build_cmd,omitempty"`
	TestCmd         string               `json:"test_cmd,omitempty"`
	CoverageCmd     string               `json:"coverage_cmd,omitempty"`
	CoverageMin     float64              `json:"coverage_min,omitempty"`
	CoverageTargets map[string]float64   `json:"coverage_targets,omitempty"`
	ExternalState   bool                 `json:"external_state,omitempty"`
	Release         *ReleaseVerification `json:"release,omitempty"`
}

// IsEmpty reports whether no repository-level verification field is configured.
func (v RepoVerification) IsEmpty() bool {
	return strings.TrimSpace(v.LintCmd) == "" &&
		strings.TrimSpace(v.BuildCmd) == "" &&
		strings.TrimSpace(v.TestCmd) == "" &&
		strings.TrimSpace(v.CoverageCmd) == "" &&
		v.CoverageMin == 0 &&
		len(v.CoverageTargets) == 0 &&
		!v.ExternalState &&
		(v.Release == nil || v.Release.IsEmpty())
}

// HasCommands reports whether at least one repository-level verification command is configured.
func (v RepoVerification) HasCommands() bool {
	return strings.TrimSpace(v.LintCmd) != "" ||
		strings.TrimSpace(v.BuildCmd) != "" ||
		strings.TrimSpace(v.TestCmd) != "" ||
		strings.TrimSpace(v.CoverageCmd) != ""
}

// ModuleConfig declares a single repository module under Repo-Scope .mdf/config.yaml.
type ModuleConfig struct {
	Path            string                     `json:"path"`
	Paths           []string                   `json:"paths,omitempty"`
	DependsOn       []string                   `json:"depends_on,omitempty"`
	ExtraInputs     []string                   `json:"extra_inputs,omitempty"`
	TestCmd         string                     `json:"test_cmd,omitempty"`
	LintCmd         string                     `json:"lint_cmd,omitempty"`
	BuildCmd        string                     `json:"build_cmd,omitempty"`
	CoverageCmd     string                     `json:"coverage_cmd,omitempty"`
	CoverageMin     float64                    `json:"coverage_min,omitempty"`
	CoverageTargets map[string]float64         `json:"coverage_targets,omitempty"`
	DocsNone        bool                       `json:"docs_none,omitempty"`
	Docs            []string                   `json:"docs,omitempty"`
	Parallel        bool                       `json:"parallel,omitempty"`
	ExternalState   bool                       `json:"external_state,omitempty"`
	Release         *ModuleReleaseVerification `json:"release,omitempty"`
}

// EffectivePaths returns the normalized module path prefixes (single or multi-path).
func (m ModuleConfig) EffectivePaths() []string {
	if len(m.Paths) > 0 {
		return m.Paths
	}
	if m.Path != "" {
		return []string{m.Path}
	}
	return nil
}

// CollapseModulePaths deduplicates, collapses ancestor/nested prefixes (guarding '-' < '/'),
// and lexicographically sorts normalized repository-relative module paths.
func CollapseModulePaths(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	uniq := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, p := range raw {
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		uniq = append(uniq, p)
	}
	sort.Slice(uniq, func(i, j int) bool {
		if len(uniq[i]) != len(uniq[j]) {
			return len(uniq[i]) < len(uniq[j])
		}
		return uniq[i] < uniq[j]
	})
	kept := make([]string, 0, len(uniq))
	for _, cand := range uniq {
		covered := false
		for _, k := range kept {
			if k == "." || strings.HasPrefix(cand, k+"/") {
				covered = true
				break
			}
		}
		if !covered {
			kept = append(kept, cand)
		}
	}
	sort.Strings(kept)
	return kept
}

// HooksConfig declares optional repository-relative project rule paths for passive
// host-agent handoff at worktree creation and pre-finish delivery boundaries.
type HooksConfig struct {
	PostStart string `json:"post_start,omitempty"`
	PreFinish string `json:"pre_finish,omitempty"`
}

// IsEmpty reports whether no project hook rule path is configured.
func (h HooksConfig) IsEmpty() bool {
	return h.PostStart == "" && h.PreFinish == ""
}

// RepoConfig represents the repository-scoped configuration loaded from .mdf/config.yaml.
type RepoConfig struct {
	Present            bool                    `json:"present"`
	MDFVersion         string                  `json:"mdf_version,omitempty"`
	MDFChecksumsSHA256 string                  `json:"mdf_checksums_sha256,omitempty"`
	Trunk              string                  `json:"trunk"`
	MergeMode          string                  `json:"merge_mode"`
	FeishuSpaceURI     string                  `json:"feishu_space_uri,omitempty"`
	SourceRoots        []string                `json:"source_roots,omitempty"`
	FactRoots          []string                `json:"fact_roots,omitempty"`
	Contracts          []string                `json:"contracts,omitempty"`
	TrustBoundaries    []string                `json:"trust_boundaries,omitempty"`
	DesignRules        []string                `json:"design_rules,omitempty"`
	ReviewRules        []string                `json:"review_rules,omitempty"`
	DisposableIgnored  []string                `json:"disposable_ignored,omitempty"`
	Hooks              HooksConfig             `json:"hooks,omitempty"`
	ReviewPolicy       ReviewPolicy            `json:"review_policy,omitempty"`
	Verification       RepoVerification        `json:"verification,omitempty"`
	Modules            map[string]ModuleConfig `json:"modules,omitempty"`
}

// AgentPref represents a user-scoped agent execution preference for a stage.
type AgentPref struct {
	Harness string `json:"harness"`
	Model   string `json:"model"`
	Effort  string `json:"effort,omitempty"`
}

// InteractionPrefs holds optional user-scoped interaction preferences.
type InteractionPrefs struct {
	Language    string `json:"language,omitempty"`
	ConfirmMode string `json:"confirm_mode,omitempty"`
}

// UserConfig represents the user-private configuration loaded from User-Scope config.yaml.
type UserConfig struct {
	Present     bool                   `json:"present"`
	Path        string                 `json:"path,omitempty"`
	Stages      map[string][]AgentPref `json:"stages,omitempty"`
	Interaction InteractionPrefs       `json:"interaction,omitempty"`
}

// Overrides carries one-shot CLI overrides applied in memory only.
type Overrides struct {
	TargetRef   string   `json:"target_ref,omitempty"`
	ModelHint   string   `json:"model_hint,omitempty"`
	NarrowPaths []string `json:"narrow_paths,omitempty"`
}

// EffectiveConfig is the merged read-only configuration view for a single invocation.
type EffectiveConfig struct {
	Repo             RepoConfig     `json:"repo"`
	User             UserConfig     `json:"user"`
	Overrides        Overrides      `json:"overrides"`
	ThinEntry        ThinEntryState `json:"thin_entry"`
	TargetRef        string         `json:"target_ref"`
	NarrowDiagnostic bool           `json:"narrow_diagnostic"`
}

// DefaultRepoConfig returns the default RepoConfig when .mdf/config.yaml does not exist.
func DefaultRepoConfig() RepoConfig {
	return RepoConfig{
		Present:   false,
		Trunk:     "main",
		MergeMode: "pr",
		FactRoots: append([]string(nil), DefaultFactRoots...),
		Modules:   map[string]ModuleConfig{},
	}
}

// NormalizeRepoPath validates and normalizes a repository-relative POSIX path.
func NormalizeRepoPath(raw string) (string, error) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return "", errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("invalid repo path %q", raw))
	}
	if strings.ContainsRune(raw, '\x00') || strings.ContainsRune(raw, '\\') {
		return "", errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("repo path %q must use POSIX '/' separators without NUL", raw))
	}
	if strings.HasPrefix(raw, "/") || (len(raw) >= 2 && raw[1] == ':' && isASCIIAlpha(raw[0])) {
		return "", errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("repo path %q must be relative", raw))
	}
	clean := path.Clean(raw)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("repo path %q escapes repository root", raw))
	}
	return clean, nil
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isValidFeishuHost(host string) bool {
	if host == "" {
		return false
	}
	allowed := false
	for _, dom := range []string{"feishu.cn", "larksuite.com", "larkoffice.com"} {
		if host == dom || strings.HasSuffix(host, "."+dom) {
			allowed = true
			break
		}
	}
	if !allowed {
		return false
	}
	for _, lbl := range strings.Split(host, ".") {
		if len(lbl) == 0 || len(lbl) > 63 || lbl[0] == '-' || lbl[len(lbl)-1] == '-' {
			return false
		}
		for i := 0; i < len(lbl); i++ {
			b := lbl[i]
			if !((b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-') {
				return false
			}
		}
	}
	return true
}

func validateFeishuSpaceURI(raw string, line int) error {
	if raw == "" {
		return errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: feishu_space_uri must not be empty when set", line))
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] == 0x7f {
			return errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: feishu_space_uri %q contains whitespace or control characters", line, raw))
		}
	}
	if !strings.HasPrefix(raw, "https://") {
		return errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: feishu_space_uri %q must use https://", line, raw))
	}
	if strings.ContainsAny(raw, "?#") {
		return errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: feishu_space_uri %q must not contain query or fragment parameters", line, raw))
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Host == "" {
		return errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: invalid feishu_space_uri %q", line, raw))
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if !isValidFeishuHost(host) {
		return errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: feishu_space_uri host %q must be a Feishu/Lark domain (*.feishu.cn, *.larksuite.com, *.larkoffice.com)", line, u.Hostname()))
	}
	trimmedPath := strings.Trim(u.Path, "/")
	if trimmedPath == "" {
		return errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: feishu_space_uri %q must include a space path", line, raw))
	}
	for _, seg := range strings.Split(trimmedPath, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: feishu_space_uri %q contains invalid path segment", line, raw))
		}
	}
	return nil
}

// ValidateTargetRef validates a CLI --against <ref> override to prevent flag injection.
func ValidateTargetRef(ref string) error {
	if ref == "" {
		return errcode.New(errcode.ErrInvalidUsage, "--against ref must not be empty")
	}
	if strings.HasPrefix(ref, "-") {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("--against ref %q must not start with '-'", ref))
	}
	for i := 0; i < len(ref); i++ {
		b := ref[i]
		if b <= 0x20 || b == 0x7f {
			return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("--against ref %q contains whitespace or control characters", ref))
		}
	}
	return nil
}

// ParseRepoConfigBytes parses and validates Repo-Scope YAML bytes.
func ParseRepoConfigBytes(data []byte) (RepoConfig, error) {
	root, err := parseYAML(data)
	if err != nil {
		return RepoConfig{}, err
	}
	if root.kind != yamlMap {
		return RepoConfig{}, errcode.New(errcode.ErrConfigInvalid, "repo config root must be a YAML mapping")
	}

	cfg := DefaultRepoConfig()
	cfg.Present = true
	factRootsSet := false

	strFields := map[string]*string{
		"mdf_version":          &cfg.MDFVersion,
		"mdf_checksums_sha256": &cfg.MDFChecksumsSHA256,
		"trunk":                &cfg.Trunk,
		"merge_mode":           &cfg.MergeMode,
		"feishu_space_uri":     &cfg.FeishuSpaceURI,
	}
	pathListFields := map[string]*[]string{
		"source_roots":       &cfg.SourceRoots,
		"fact_roots":         &cfg.FactRoots,
		"contracts":          &cfg.Contracts,
		"design_rules":       &cfg.DesignRules,
		"review_rules":       &cfg.ReviewRules,
		"disposable_ignored": &cfg.DisposableIgnored,
	}

	for _, k := range root.keys {
		v := root.fields[k]
		if dst, ok := strFields[k]; ok {
			s, err := yamlAsString(v, k)
			if err != nil {
				return RepoConfig{}, err
			}
			if k == "trunk" && (s == "" || strings.HasPrefix(s, "-") || strings.ContainsAny(s, " \t\r\n")) {
				return RepoConfig{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: invalid trunk branch %q", v.line, s))
			}
			if k == "merge_mode" && s != "pr" && s != "local" {
				return RepoConfig{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: merge_mode must be 'pr' or 'local', got %q", v.line, s))
			}
			if k == "feishu_space_uri" {
				if err := validateFeishuSpaceURI(s, v.line); err != nil {
					return RepoConfig{}, err
				}
			}
			*dst = s
			continue
		}
		if dst, ok := pathListFields[k]; ok {
			list, err := parseRepoPathList(v, k)
			if err != nil {
				return RepoConfig{}, err
			}
			*dst = list
			if k == "fact_roots" {
				factRootsSet = true
			}
			continue
		}
		switch k {
		case "harness", "model", "effort", "stages", "interaction":
			return RepoConfig{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: user-scope key %q is forbidden in Repo-Scope config", v.line, k))
		case "trust_boundaries":
			list, err := yamlAsStringSlice(v, k)
			if err != nil {
				return RepoConfig{}, err
			}
			cfg.TrustBoundaries = list
		case "review_policy":
			rp, err := parseReviewPolicy(v)
			if err != nil {
				return RepoConfig{}, err
			}
			cfg.ReviewPolicy = rp
		case "verification":
			rv, err := parseRepoVerification(v)
			if err != nil {
				return RepoConfig{}, err
			}
			cfg.Verification = rv
		case "hooks":
			hc, err := parseHooks(v)
			if err != nil {
				return RepoConfig{}, err
			}
			cfg.Hooks = hc
		case "modules":
			mods, err := parseModules(v)
			if err != nil {
				return RepoConfig{}, err
			}
			cfg.Modules = mods
		default:
			return RepoConfig{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: unknown Repo-Scope key %q", v.line, k))
		}
	}

	if !factRootsSet {
		cfg.FactRoots = append([]string(nil), DefaultFactRoots...)
	}
	if err := validateModuleDependencies(cfg.Modules); err != nil {
		return RepoConfig{}, err
	}
	return cfg, nil
}

func parseRepoPathList(n *yamlNode, field string) ([]string, error) {
	raw, err := yamlAsStringSlice(n, field)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		norm, err := NormalizeRepoPath(p)
		if err != nil {
			return nil, err
		}
		out = append(out, norm)
	}
	return out, nil
}

func parseReviewPolicy(n *yamlNode) (ReviewPolicy, error) {
	if n.kind != yamlMap {
		return ReviewPolicy{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: review_policy must be a mapping", n.line))
	}
	var rp ReviewPolicy
	for _, k := range n.keys {
		v := n.fields[k]
		switch k {
		case "harness", "model", "effort":
			return ReviewPolicy{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: user-scope key %q is forbidden in review_policy", v.line, k))
		case "min_reviewers":
			val, err := yamlAsInt(v, "review_policy.min_reviewers")
			if err != nil {
				return ReviewPolicy{}, err
			}
			if val < 0 {
				return ReviewPolicy{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: review_policy.min_reviewers must be >= 0", v.line))
			}
			rp.MinReviewers = val
		case "require_independent":
			val, err := yamlAsBool(v, "review_policy.require_independent")
			if err != nil {
				return ReviewPolicy{}, err
			}
			rp.RequireIndependent = val
		default:
			return ReviewPolicy{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: unknown review_policy key %q", v.line, k))
		}
	}
	return rp, nil
}

func parseHooks(n *yamlNode) (HooksConfig, error) {
	if n.kind != yamlMap {
		return HooksConfig{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: hooks must be a mapping", n.line))
	}
	var hc HooksConfig
	for _, k := range n.keys {
		v := n.fields[k]
		switch k {
		case "harness", "model", "effort":
			return HooksConfig{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: user-scope key %q is forbidden in hooks", v.line, k))
		case "post_start", "pre_finish":
			s, err := yamlAsString(v, "hooks."+k)
			if err != nil {
				return HooksConfig{}, err
			}
			norm, err := NormalizeRepoPath(s)
			if err != nil {
				return HooksConfig{}, err
			}
			if norm == "." {
				return HooksConfig{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: hooks.%s must be a file path, not '.'", v.line, k))
			}
			if k == "post_start" {
				hc.PostStart = norm
			} else {
				hc.PreFinish = norm
			}
		default:
			return HooksConfig{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: unknown hooks key %q", v.line, k))
		}
	}
	return hc, nil
}

func parseCoverageTargets(n *yamlNode, fieldPath string) (map[string]float64, error) {
	if n.kind != yamlMap {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: %s must be a mapping", n.line, fieldPath))
	}
	if len(n.keys) == 0 {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: %s must not be empty", n.line, fieldPath))
	}
	out := make(map[string]float64, len(n.keys))
	for _, k := range n.keys {
		v := n.fields[k]
		metric := strings.TrimSpace(k)
		if metric == "" || metric != k || strings.ContainsAny(metric, " \t\r\n") {
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: invalid coverage metric name %q in %s", v.line, k, fieldPath))
		}
		f, err := yamlAsFloat(v, fieldPath+"."+k)
		if err != nil {
			return nil, err
		}
		if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 100 {
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: field %q must be a finite number in [0, 100], got %v", v.line, fieldPath+"."+k, f))
		}
		out[metric] = f
	}
	return out, nil
}

func parseReleaseVerification(n *yamlNode) (*ReleaseVerification, error) {
	if n.kind != yamlMap {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: verification.release must be a mapping", n.line))
	}
	rv := &ReleaseVerification{}
	strFields := map[string]*string{
		"test_cmd":     &rv.TestCmd,
		"coverage_cmd": &rv.CoverageCmd,
	}
	for _, k := range n.keys {
		v := n.fields[k]
		fieldPath := "verification.release." + k
		if dst, ok := strFields[k]; ok {
			s, err := yamlAsString(v, fieldPath)
			if err != nil {
				return nil, err
			}
			*dst = s
			continue
		}
		switch k {
		case "harness", "model", "effort":
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: user-scope key %q is forbidden in verification.release", v.line, k))
		case "coverage_min":
			f, err := yamlAsFloat(v, fieldPath)
			if err != nil {
				return nil, err
			}
			if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 100 {
				return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: field %q must be in [0, 100], got %v", v.line, fieldPath, f))
			}
			rv.CoverageMin = f
		case "coverage_targets":
			ct, err := parseCoverageTargets(v, fieldPath)
			if err != nil {
				return nil, err
			}
			rv.CoverageTargets = ct
		case "extra_inputs", "manual":
			list, err := parseRepoPathList(v, fieldPath)
			if err != nil {
				return nil, err
			}
			if k == "extra_inputs" {
				rv.ExtraInputs = list
			} else {
				rv.Manual = list
			}
		case "external_state":
			b, err := yamlAsBool(v, fieldPath)
			if err != nil {
				return nil, err
			}
			rv.ExternalState = b
		default:
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: unknown verification.release key %q", v.line, k))
		}
	}
	return rv, nil
}

func parseModuleReleaseVerification(n *yamlNode, modName string) (*ModuleReleaseVerification, error) {
	if n.kind != yamlMap {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: modules.%s.release must be a mapping", n.line, modName))
	}
	rv := &ModuleReleaseVerification{}
	strFields := map[string]*string{
		"test_cmd":     &rv.TestCmd,
		"coverage_cmd": &rv.CoverageCmd,
	}
	for _, k := range n.keys {
		v := n.fields[k]
		fieldPath := "modules." + modName + ".release." + k
		if dst, ok := strFields[k]; ok {
			s, err := yamlAsString(v, fieldPath)
			if err != nil {
				return nil, err
			}
			*dst = s
			continue
		}
		switch k {
		case "harness", "model", "effort":
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: user-scope key %q is forbidden in modules.%s.release", v.line, k, modName))
		case "coverage_min":
			f, err := yamlAsFloat(v, fieldPath)
			if err != nil {
				return nil, err
			}
			if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 100 {
				return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: field %q must be in [0, 100], got %v", v.line, fieldPath, f))
			}
			rv.CoverageMin = f
		case "coverage_targets":
			ct, err := parseCoverageTargets(v, fieldPath)
			if err != nil {
				return nil, err
			}
			rv.CoverageTargets = ct
		case "extra_inputs":
			list, err := parseRepoPathList(v, fieldPath)
			if err != nil {
				return nil, err
			}
			rv.ExtraInputs = list
		case "external_state":
			b, err := yamlAsBool(v, fieldPath)
			if err != nil {
				return nil, err
			}
			rv.ExternalState = b
		case "parallel":
			b, err := yamlAsBool(v, fieldPath)
			if err != nil {
				return nil, err
			}
			rv.Parallel = b
		default:
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: unknown key %q in modules.%s.release", v.line, k, modName))
		}
	}
	return rv, nil
}

func parseRepoVerification(n *yamlNode) (RepoVerification, error) {
	if n.kind != yamlMap {
		return RepoVerification{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: verification must be a mapping", n.line))
	}
	var rv RepoVerification
	strFields := map[string]*string{
		"lint_cmd":     &rv.LintCmd,
		"build_cmd":    &rv.BuildCmd,
		"test_cmd":     &rv.TestCmd,
		"coverage_cmd": &rv.CoverageCmd,
	}
	for _, k := range n.keys {
		v := n.fields[k]
		fieldPath := "verification." + k
		if dst, ok := strFields[k]; ok {
			s, err := yamlAsString(v, fieldPath)
			if err != nil {
				return RepoVerification{}, err
			}
			*dst = s
			continue
		}
		switch k {
		case "harness", "model", "effort":
			return RepoVerification{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: user-scope key %q is forbidden in verification", v.line, k))
		case "coverage_min":
			f, err := yamlAsFloat(v, fieldPath)
			if err != nil {
				return RepoVerification{}, err
			}
			if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 100 {
				return RepoVerification{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: field %q must be in [0, 100], got %v", v.line, fieldPath, f))
			}
			rv.CoverageMin = f
		case "coverage_targets":
			ct, err := parseCoverageTargets(v, fieldPath)
			if err != nil {
				return RepoVerification{}, err
			}
			rv.CoverageTargets = ct
		case "external_state":
			b, err := yamlAsBool(v, fieldPath)
			if err != nil {
				return RepoVerification{}, err
			}
			rv.ExternalState = b
		case "release":
			rel, err := parseReleaseVerification(v)
			if err != nil {
				return RepoVerification{}, err
			}
			rv.Release = rel
		default:
			return RepoVerification{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: unknown verification key %q", v.line, k))
		}
	}
	return rv, nil
}

func parseModules(n *yamlNode) (map[string]ModuleConfig, error) {
	if n.kind != yamlMap {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: modules must be a mapping", n.line))
	}
	mods := make(map[string]ModuleConfig, len(n.keys))
	for _, modName := range n.keys {
		mv := n.fields[modName]
		if mv.kind != yamlMap {
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: module %q must be a mapping", mv.line, modName))
		}
		var mc ModuleConfig
		hasPath := false
		hasPaths := false
		var rawPaths []string
		modStrFields := map[string]*string{
			"path":         &mc.Path,
			"test_cmd":     &mc.TestCmd,
			"lint_cmd":     &mc.LintCmd,
			"build_cmd":    &mc.BuildCmd,
			"coverage_cmd": &mc.CoverageCmd,
		}
		for _, k := range mv.keys {
			v := mv.fields[k]
			fieldPath := "modules." + modName + "." + k
			if dst, ok := modStrFields[k]; ok {
				s, err := yamlAsString(v, fieldPath)
				if err != nil {
					return nil, err
				}
				if k == "path" {
					hasPath = true
					s, err = NormalizeRepoPath(s)
					if err != nil {
						return nil, err
					}
				}
				*dst = s
				continue
			}
			switch k {
			case "harness", "model", "effort":
				return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: user-scope key %q is forbidden in module %q", v.line, k, modName))
			case "paths":
				hasPaths = true
				list, err := parseRepoPathList(v, fieldPath)
				if err != nil {
					return nil, err
				}
				if len(list) == 0 {
					return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: module %q 'paths' must not be empty", v.line, modName))
				}
				rawPaths = list
			case "depends_on":
				list, err := yamlAsStringSlice(v, fieldPath)
				if err != nil {
					return nil, err
				}
				mc.DependsOn = list
			case "extra_inputs":
				list, err := parseRepoPathList(v, fieldPath)
				if err != nil {
					return nil, err
				}
				mc.ExtraInputs = list
			case "docs":
				if v.kind == yamlScalar {
					if v.scalar != "none" {
						return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: module %q docs scalar must be 'none', got %q", v.line, modName, v.scalar))
					}
					mc.DocsNone = true
				} else {
					list, err := parseRepoPathList(v, fieldPath)
					if err != nil {
						return nil, err
					}
					mc.Docs = list
				}
			case "parallel":
				b, err := yamlAsBool(v, fieldPath)
				if err != nil {
					return nil, err
				}
				mc.Parallel = b
			case "external_state":
				b, err := yamlAsBool(v, fieldPath)
				if err != nil {
					return nil, err
				}
				mc.ExternalState = b
			case "coverage_min":
				f, err := yamlAsFloat(v, fieldPath)
				if err != nil {
					return nil, err
				}
				if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 100 {
					return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: field %q must be in [0, 100], got %v", v.line, fieldPath, f))
				}
				mc.CoverageMin = f
			case "coverage_targets":
				ct, err := parseCoverageTargets(v, fieldPath)
				if err != nil {
					return nil, err
				}
				mc.CoverageTargets = ct
			case "release":
				rel, err := parseModuleReleaseVerification(v, modName)
				if err != nil {
					return nil, err
				}
				mc.Release = rel
			default:
				return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: unknown key %q in module %q", v.line, k, modName))
			}
		}
		if hasPath && hasPaths {
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: module %q cannot declare both 'path' and 'paths'", mv.line, modName))
		}
		if hasPaths {
			collapsed := CollapseModulePaths(rawPaths)
			if len(collapsed) == 1 {
				mc.Path = collapsed[0]
				mc.Paths = nil
			} else {
				mc.Paths = collapsed
				mc.Path = collapsed[0]
			}
		}
		if mc.Path == "" {
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: module %q must declare non-empty 'path' or 'paths'", mv.line, modName))
		}
		mods[modName] = mc
	}
	return mods, nil
}

func validateModuleDependencies(mods map[string]ModuleConfig) error {
	names := make([]string, 0, len(mods))
	for name := range mods {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		for _, dep := range mods[name].DependsOn {
			if _, ok := mods[dep]; !ok {
				return errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("module %q depends_on unknown module %q", name, dep))
			}
		}
	}

	// 3-color DFS: 0=unvisited, 1=visiting, 2=done
	color := make(map[string]int, len(mods))
	var stack []string
	var dfs func(u string) error
	dfs = func(u string) error {
		color[u] = 1
		stack = append(stack, u)
		for _, dep := range mods[u].DependsOn {
			switch color[dep] {
			case 1:
				start := 0
				for i, s := range stack {
					if s == dep {
						start = i
						break
					}
				}
				cycle := append(append([]string(nil), stack[start:]...), dep)
				return errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("module depends_on cycle detected: %s", strings.Join(cycle, " -> ")))
			case 0:
				if err := dfs(dep); err != nil {
					return err
				}
			}
		}
		stack = stack[:len(stack)-1]
		color[u] = 2
		return nil
	}

	for _, name := range names {
		if color[name] == 0 {
			if err := dfs(name); err != nil {
				return err
			}
		}
	}
	return nil
}

// LoadRepoConfig loads <repoRoot>/.mdf/config.yaml; when absent, returns DefaultRepoConfig().
func LoadRepoConfig(repoRoot string) (RepoConfig, error) {
	cfgPath := filepath.Join(repoRoot, ".mdf", "config.yaml")
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return DefaultRepoConfig(), nil
		}
		return RepoConfig{}, errcode.Wrap(errcode.ErrInternal, "read .mdf/config.yaml", err)
	}
	return ParseRepoConfigBytes(data)
}

var allowedUserStages = map[string]struct{}{
	"rfc_review":    {},
	"design_review": {},
	"code_review":   {},
	"implement":     {},
	"fact_audit":    {},
	"clarify":       {},
}

var repoOnlyKeys = map[string]struct{}{
	"mdf_version":          {},
	"mdf_checksums_sha256": {},
	"trunk":                {},
	"merge_mode":           {},
	"feishu_space_uri":     {},
	"source_roots":         {},
	"fact_roots":           {},
	"contracts":            {},
	"trust_boundaries":     {},
	"design_rules":         {},
	"review_rules":         {},
	"disposable_ignored":   {},
	"hooks":                {},
	"review_policy":        {},
	"verification":         {},
	"modules":              {},
}

// ParseUserConfigBytes parses and validates User-Scope YAML bytes.
func ParseUserConfigBytes(data []byte) (UserConfig, error) {
	root, err := parseYAML(data)
	if err != nil {
		return UserConfig{}, err
	}
	if root.kind != yamlMap {
		return UserConfig{}, errcode.New(errcode.ErrConfigInvalid, "user config root must be a YAML mapping")
	}

	uc := UserConfig{
		Present: true,
		Stages:  map[string][]AgentPref{},
	}

	for _, k := range root.keys {
		v := root.fields[k]
		if _, forbidden := repoOnlyKeys[k]; forbidden {
			return UserConfig{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: repo-scope key %q is forbidden in User-Scope config", v.line, k))
		}
		switch k {
		case "stages":
			stages, err := parseUserStages(v)
			if err != nil {
				return UserConfig{}, err
			}
			uc.Stages = stages
		case "interaction":
			inter, err := parseInteractionPrefs(v)
			if err != nil {
				return UserConfig{}, err
			}
			uc.Interaction = inter
		default:
			return UserConfig{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: unknown User-Scope key %q", v.line, k))
		}
	}
	return uc, nil
}

func parseUserStages(n *yamlNode) (map[string][]AgentPref, error) {
	if n.kind != yamlMap {
		return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: stages must be a mapping", n.line))
	}
	out := make(map[string][]AgentPref, len(n.keys))
	for _, stage := range n.keys {
		if _, ok := allowedUserStages[stage]; !ok {
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: unknown user stage %q", n.fields[stage].line, stage))
		}
		sv := n.fields[stage]
		if sv.kind != yamlSeq {
			return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: stage %q must be a sequence of agent preferences", sv.line, stage))
		}
		prefs := make([]AgentPref, 0, len(sv.items))
		for _, item := range sv.items {
			if item.kind != yamlMap {
				return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: stage %q entry must be a mapping", item.line, stage))
			}
			var pref AgentPref
			prefFields := map[string]*string{
				"harness": &pref.Harness,
				"model":   &pref.Model,
				"effort":  &pref.Effort,
			}
			for _, pk := range item.keys {
				pv := item.fields[pk]
				dst, ok := prefFields[pk]
				if !ok {
					return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: unknown agent pref key %q in stage %q", pv.line, pk, stage))
				}
				s, err := yamlAsString(pv, "stages."+stage+"."+pk)
				if err != nil {
					return nil, err
				}
				*dst = s
			}
			if pref.Harness == "" || pref.Model == "" {
				return nil, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: stage %q agent preference requires non-empty harness and model", item.line, stage))
			}
			prefs = append(prefs, pref)
		}
		out[stage] = prefs
	}
	return out, nil
}

func parseInteractionPrefs(n *yamlNode) (InteractionPrefs, error) {
	if n.kind != yamlMap {
		return InteractionPrefs{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: interaction must be a mapping", n.line))
	}
	var p InteractionPrefs
	interFields := map[string]*string{
		"language":     &p.Language,
		"confirm_mode": &p.ConfirmMode,
	}
	for _, k := range n.keys {
		v := n.fields[k]
		dst, ok := interFields[k]
		if !ok {
			return InteractionPrefs{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: unknown interaction key %q", v.line, k))
		}
		s, err := yamlAsString(v, "interaction."+k)
		if err != nil {
			return InteractionPrefs{}, err
		}
		if k == "confirm_mode" && s != "ask" && s != "yolo" {
			return InteractionPrefs{}, errcode.New(errcode.ErrConfigInvalid, fmt.Sprintf("line %d: interaction.confirm_mode must be 'ask' or 'yolo', got %q", v.line, s))
		}
		*dst = s
	}
	return p, nil
}

// ResolveUserConfigDir computes the User-Scope configuration directory
// (MDF_CONFIG_HOME -> XDG_CONFIG_HOME/mdf -> %APPDATA%\mdf -> ~/.config/mdf).
func ResolveUserConfigDir() string {
	return resolveUserConfigDir(runtime.GOOS, os.Getenv, os.UserHomeDir)
}

func resolveUserConfigDir(goos string, getenv func(string) string, userHome func() (string, error)) string {
	if v := strings.TrimSpace(getenv("MDF_CONFIG_HOME")); v != "" {
		return v
	}
	if v := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); v != "" {
		return filepath.Join(v, "mdf")
	}
	if goos == "windows" {
		if v := strings.TrimSpace(getenv("APPDATA")); v != "" {
			return filepath.Join(v, "mdf")
		}
	}
	if home, err := userHome(); err == nil && home != "" {
		return filepath.Join(home, ".config", "mdf")
	}
	return ""
}

// ResolveUserConfigPath computes the User-Scope config.yaml lookup path.
func ResolveUserConfigPath() string {
	return resolveUserConfigPath(runtime.GOOS, os.Getenv, os.UserHomeDir)
}

func resolveUserConfigPath(goos string, getenv func(string) string, userHome func() (string, error)) string {
	dir := resolveUserConfigDir(goos, getenv, userHome)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "config.yaml")
}

// LoadUserConfig loads the User-Scope config.yaml; when absent, returns an empty UserConfig.
func LoadUserConfig() (UserConfig, error) {
	p := ResolveUserConfigPath()
	if p == "" {
		return UserConfig{Stages: map[string][]AgentPref{}}, nil
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return UserConfig{Path: p, Stages: map[string][]AgentPref{}}, nil
		}
		return UserConfig{}, errcode.Wrap(errcode.ErrInternal, "read user config", err)
	}
	uc, err := ParseUserConfigBytes(data)
	if err != nil {
		return UserConfig{}, err
	}
	uc.Path = p
	return uc, nil
}

// LoadEffective loads Repo-Scope and User-Scope configurations, verifies symmetric
// pin consistency, and applies one-shot CLI overrides in memory.
func LoadEffective(repoRoot string, ov Overrides) (EffectiveConfig, error) {
	if ov.TargetRef != "" {
		if err := ValidateTargetRef(ov.TargetRef); err != nil {
			return EffectiveConfig{}, err
		}
	}
	normNarrow := make([]string, 0, len(ov.NarrowPaths))
	for _, p := range ov.NarrowPaths {
		norm, err := NormalizeRepoPath(p)
		if err != nil {
			return EffectiveConfig{}, err
		}
		normNarrow = append(normNarrow, norm)
	}
	ov.NarrowPaths = normNarrow

	repoCfg, err := LoadRepoConfig(repoRoot)
	if err != nil {
		return EffectiveConfig{}, err
	}
	thin, err := InspectThinEntry(repoRoot)
	if err != nil {
		return EffectiveConfig{}, err
	}
	if err := ValidateSymmetricPin(repoCfg, thin); err != nil {
		return EffectiveConfig{}, err
	}
	userCfg, err := LoadUserConfig()
	if err != nil {
		return EffectiveConfig{}, err
	}

	target := repoCfg.Trunk
	if ov.TargetRef != "" {
		target = ov.TargetRef
	}

	return EffectiveConfig{
		Repo:             repoCfg,
		User:             userCfg,
		Overrides:        ov,
		ThinEntry:        thin,
		TargetRef:        target,
		NarrowDiagnostic: len(ov.NarrowPaths) > 0,
	}, nil
}
