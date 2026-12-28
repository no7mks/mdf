package workitem

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
)

// TreeNode describes one work item and its computed readiness in `mdf tree`.
type TreeNode struct {
	ID                     string                `json:"id"`
	Title                  string                `json:"title"`
	Kind                   forge.WorkItemKind    `json:"kind,omitempty"`
	PrefixKind             PrefixKind            `json:"prefix_kind"`
	RFCVersion             int                   `json:"rfc_version,omitempty"`
	State                  string                `json:"state"`
	Status                 forge.WorkItemStatus  `json:"status,omitempty"`
	RawStatus              string                `json:"raw_status,omitempty"`
	DependencyState        forge.DependencyState `json:"dependency_state"`
	SyncState              forge.SyncState       `json:"sync_state"`
	Degraded               bool                  `json:"degraded,omitempty"`
	BlockedBy              []forge.BlockerRef    `json:"blocked_by,omitempty"`
	UnverifiedDependencies []string              `json:"unverified_dependencies,omitempty"`
	SubIssues              []forge.BlockerRef    `json:"sub_issues,omitempty"`
	ActiveBranch           string                `json:"active_branch,omitempty"`
	Ready                  bool                  `json:"ready"`
	BlockReasons           []string              `json:"block_reasons,omitempty"`
	URL                    string                `json:"url,omitempty"`
}

// TreeResult is the structured payload emitted by `mdf tree` / `mdf prp tree` / `mdf next?`.
type TreeResult struct {
	SyncState forge.SyncState `json:"sync_state"`
	Offline   bool            `json:"offline,omitempty"`
	Kind      string          `json:"kind"`
	Nodes     []TreeNode      `json:"nodes"`
	ReadyIDs  []string        `json:"ready_ids,omitempty"`
	Warnings  []string        `json:"warnings,omitempty"`
}

// BuildTree evaluates readiness for work items using active local deliveries and sync state.
// [Jot], unfinalized [RFC vN], DepBlocked, DepUnknown, and unsynced items are never marked ready.
func BuildTree(items []forge.WorkItem, activeDeliveries map[string]string, cacheSync forge.SyncState, kindFilter string, offline bool, warnings []string) TreeResult {
	if kindFilter == "" {
		kindFilter = "all"
	}
	res := TreeResult{
		SyncState: cacheSync,
		Offline:   offline,
		Kind:      kindFilter,
		Nodes:     make([]TreeNode, 0, len(items)),
		Warnings:  append([]string(nil), warnings...),
	}
	for _, it := range items {
		parsed := ParseTitle(it.Title)
		effKind := it.Kind
		if effKind == "" && parsed.Valid {
			switch parsed.PrefixKind {
			case PrefixJot:
				effKind = forge.KindJot
			case PrefixBug:
				effKind = forge.KindBug
			case PrefixRFC, PrefixFINAL:
				effKind = forge.KindPRP
			}
		}
		if kindFilter != "all" && string(effKind) != kindFilter {
			continue
		}

		activeBranch := ""
		if activeDeliveries != nil {
			activeBranch = activeDeliveries[it.ID]
		}
		depEval := EvaluateDependencies(it)
		var reasons []string
		if it.State != "open" {
			reasons = append(reasons, "closed")
		}
		if cacheSync != forge.SyncSynced || it.SyncState != forge.SyncSynced {
			reasons = append(reasons, "sync_incomplete")
		}
		if depEval.State == forge.DepUnknown {
			reasons = append(reasons, "dependency_unknown")
		}
		if depEval.State == forge.DepBlocked {
			reasons = append(reasons, "blocked_by_open_issue")
		}
		if !parsed.Valid {
			reasons = append(reasons, "invalid_title_prefix")
		} else {
			switch parsed.PrefixKind {
			case PrefixJot:
				reasons = append(reasons, "jot_not_promoted")
			case PrefixRFC:
				reasons = append(reasons, "rfc_not_final")
			case PrefixFINAL, PrefixBug:
				if !it.Degraded && it.Status != "" && it.Status != forge.StatusBacklog {
					reasons = append(reasons, fmt.Sprintf("status_%s", it.Status))
				}
			}
		}
		if activeBranch != "" {
			reasons = append(reasons, "already_in_progress_locally")
		}

		ready := len(reasons) == 0
		node := TreeNode{
			ID:                     it.ID,
			Title:                  it.Title,
			Kind:                   effKind,
			PrefixKind:             parsed.PrefixKind,
			RFCVersion:             parsed.RFCVersion,
			State:                  it.State,
			Status:                 it.Status,
			RawStatus:              it.RawStatus,
			DependencyState:        depEval.State,
			SyncState:              it.SyncState,
			Degraded:               it.Degraded,
			BlockedBy:              it.BlockedBy,
			UnverifiedDependencies: depEval.Unverified,
			SubIssues:              it.SubIssues,
			ActiveBranch:           activeBranch,
			Ready:                  ready,
			BlockReasons:           reasons,
			URL:                    it.URL,
		}
		res.Nodes = append(res.Nodes, node)
		if ready {
			res.ReadyIDs = append(res.ReadyIDs, it.ID)
		}
	}
	sort.Slice(res.Nodes, func(i, j int) bool {
		if res.Nodes[i].Ready != res.Nodes[j].Ready {
			return res.Nodes[i].Ready
		}
		return res.Nodes[i].ID < res.Nodes[j].ID
	})
	sort.Strings(res.ReadyIDs)
	return res
}

var provenanceMarkerRe = regexp.MustCompile(`<!-- mdf-v3-import: repo_id=([^\s>]+) source_kind=([^\s>]+) source_id=([^\s>]+) source_path=([^\s>]+)(?: unverified_deps=([^\s>]+))? -->`)

// ImportProvenance captures the validated identity keys and optional unverified dependency tokens
// from an imported work item's `<!-- mdf-v3-import: ... -->` provenance marker.
type ImportProvenance struct {
	RepoID         string
	SourceKind     string
	SourceID       string
	SourcePath     string
	UnverifiedDeps []string
	Start          int
	End            int
}

func dedupePreservingOrder(tokens []string) []string {
	seen := make(map[string]bool, len(tokens))
	var out []string
	for _, tok := range tokens {
		tok = strings.TrimSpace(tok)
		if tok == "" || seen[tok] {
			continue
		}
		seen[tok] = true
		out = append(out, tok)
	}
	return out
}

// ParseImportProvenance locates the last complete provenance marker containing all four identity
// keys (repo_id, source_kind, source_id, source_path). Trailing spaces or user prose outside the
// comment are permitted; incomplete comment fragments lacking identity keys are ignored.
func ParseImportProvenance(body string) (ImportProvenance, bool) {
	if !strings.Contains(body, "<!-- mdf-v3-import:") {
		return ImportProvenance{}, false
	}
	idxs := provenanceMarkerRe.FindAllStringSubmatchIndex(body, -1)
	if len(idxs) == 0 {
		return ImportProvenance{}, false
	}
	m := idxs[len(idxs)-1]
	p := ImportProvenance{
		RepoID:     body[m[2]:m[3]],
		SourceKind: body[m[4]:m[5]],
		SourceID:   body[m[6]:m[7]],
		SourcePath: body[m[8]:m[9]],
		Start:      m[0],
		End:        m[1],
	}
	if m[10] >= 0 && m[11] > m[10] {
		p.UnverifiedDeps = dedupePreservingOrder(strings.Split(body[m[10]:m[11]], ","))
	}
	return p, true
}

// FormatImportProvenance formats the canonical single-comment provenance marker.
func FormatImportProvenance(repoID, kind, id, srcPath string, unverified []string) string {
	clean := dedupePreservingOrder(unverified)
	sort.Strings(clean)
	if len(clean) == 0 {
		return fmt.Sprintf("<!-- mdf-v3-import: repo_id=%s source_kind=%s source_id=%s source_path=%s -->", repoID, kind, id, srcPath)
	}
	return fmt.Sprintf("<!-- mdf-v3-import: repo_id=%s source_kind=%s source_id=%s source_path=%s unverified_deps=%s -->",
		repoID, kind, id, srcPath, strings.Join(clean, ","))
}

// ReplaceProvenanceUnverifiedDeps updates only the managed provenance comment span in body,
// leaving every byte outside the comment completely unchanged.
func ReplaceProvenanceUnverifiedDeps(body string, unverified []string) (string, bool) {
	p, ok := ParseImportProvenance(body)
	if !ok {
		return body, false
	}
	replacement := FormatImportProvenance(p.RepoID, p.SourceKind, p.SourceID, p.SourcePath, unverified)
	if body[p.Start:p.End] == replacement {
		return body, false
	}
	return body[:p.Start] + replacement + body[p.End:], true
}

// DependencyEvaluation captures the shared dependency readiness verdict used by tree, start, and fix.
type DependencyEvaluation struct {
	State        forge.DependencyState
	OpenBlockers []forge.BlockerRef
	Unverified   []string
}

// ParseProvenanceUnverifiedDeps extracts unverified dependency tokens strictly from a complete
// `<!-- mdf-v3-import: ... -->` provenance marker. Ordinary user body prose and incomplete
// comment examples without all four identity keys are never parsed as a dependency gate.
func ParseProvenanceUnverifiedDeps(body string) []string {
	p, ok := ParseImportProvenance(body)
	if !ok {
		return nil
	}
	return p.UnverifiedDeps
}

// EvaluateDependencies computes the single canonical dependency state for a work item.
// Same-repository native BlockedBy relations are the sole truth for synced targets; cross-repo
// open blockers still block readiness but never satisfy or suppress local unverified tokens.
func EvaluateDependencies(item forge.WorkItem) DependencyEvaluation {
	sameRepoByID := make(map[string]bool, len(item.BlockedBy))
	var openBlockers []forge.BlockerRef
	for _, b := range item.BlockedBy {
		if b.Repo == "" {
			if id := strings.TrimSpace(b.ID); id != "" {
				sameRepoByID[id] = true
			}
		}
		if b.State != "closed" {
			openBlockers = append(openBlockers, b)
		}
	}

	var unverified []string
	for _, tok := range ParseProvenanceUnverifiedDeps(item.Body) {
		target, _, _ := strings.Cut(tok, ":")
		target = strings.TrimSpace(target)
		if target != "" && sameRepoByID[target] {
			continue
		}
		unverified = append(unverified, tok)
	}

	eval := DependencyEvaluation{
		State:        item.DependencyState,
		OpenBlockers: openBlockers,
		Unverified:   unverified,
	}
	switch {
	case item.SyncState != forge.SyncSynced || item.DependencyState == forge.DepUnknown:
		eval.State = forge.DepUnknown
	case len(unverified) > 0:
		eval.State = forge.DepUnknown
	case item.DependencyState == forge.DepBlocked || len(openBlockers) > 0:
		eval.State = forge.DepBlocked
	}
	return eval
}

// StartCheckOptions configures readiness validation before creating a worktree via start or fix.
type StartCheckOptions struct {
	RequireBug   bool
	Partial      bool
	ActiveBranch string
}

// ValidateStartReadiness enforces pre-start work item gates with zero disk side effects.
func ValidateStartReadiness(item forge.WorkItem, opts StartCheckOptions) error {
	depEval := EvaluateDependencies(item)
	if item.SyncState != forge.SyncSynced || depEval.State == forge.DepUnknown {
		if len(depEval.Unverified) > 0 && item.SyncState == forge.SyncSynced && item.DependencyState != forge.DepUnknown {
			return errcode.New(ErrWorkItemBlocked, fmt.Sprintf("work item %s has unverified imported dependencies: %s; resolve, verify natively, or remove them from the import provenance marker before starting", item.ID, strings.Join(depEval.Unverified, ", ")))
		}
		if len(depEval.Unverified) > 0 {
			return errcode.New(ErrWorkItemBlocked, fmt.Sprintf("work item %s has incomplete sync or unknown dependencies (sync=%s, dep=%s, unverified=%s); refusing to start", item.ID, item.SyncState, depEval.State, strings.Join(depEval.Unverified, ", ")))
		}
		return errcode.New(ErrWorkItemBlocked, fmt.Sprintf("work item %s has incomplete sync or unknown dependencies (sync=%s, dep=%s); refusing to start", item.ID, item.SyncState, item.DependencyState))
	}
	if item.State != "open" {
		return errcode.New(ErrWorkItemBlocked, fmt.Sprintf("work item %s is %s (must be open)", item.ID, item.State))
	}
	parsed := ParseTitle(item.Title)
	if !parsed.Valid {
		return errcode.New(ErrWorkItemBlocked, fmt.Sprintf("work item %s title %q lacks a valid MDF left prefix ([Bug] or [FINAL])", item.ID, item.Title))
	}
	if parsed.PrefixKind == PrefixJot {
		return errcode.New(ErrWorkItemBlocked, fmt.Sprintf("work item %s is a [Jot]; run 'mdf jot promote %s --to <prp|bug>' first", item.ID, item.ID))
	}
	if opts.RequireBug {
		if parsed.PrefixKind != PrefixBug || (!item.Degraded && item.Kind != "" && item.Kind != forge.KindBug) {
			return errcode.New(ErrWorkItemBlocked, fmt.Sprintf("mdf fix requires a [Bug] work item; %s is %s (%q)", item.ID, parsed.RawPrefix, item.Title))
		}
	} else if parsed.PrefixKind == PrefixRFC {
		return errcode.New(ErrWorkItemBlocked, fmt.Sprintf("work item %s is still %s; complete 'mdf rfc' to reach [FINAL] before starting", item.ID, parsed.RawPrefix))
	}
	if depEval.State == forge.DepBlocked {
		var openIDs []string
		for _, b := range depEval.OpenBlockers {
			openIDs = append(openIDs, b.ID)
		}
		return errcode.New(ErrWorkItemBlocked, fmt.Sprintf("work item %s is blocked by open issue(s): %s", item.ID, strings.Join(openIDs, ", ")))
	}
	if !opts.Partial && opts.ActiveBranch != "" {
		return errcode.New(ErrWorkItemBlocked, fmt.Sprintf("work item %s already has an active local delivery on branch %q (use 'mdf to %s' or pass --partial for multi-PR delivery)", item.ID, opts.ActiveBranch, opts.ActiveBranch))
	}
	if !item.Degraded && item.Status != "" {
		allowed := item.Status == forge.StatusBacklog ||
			(opts.Partial && (item.Status == forge.StatusInProgress || item.Status == forge.StatusInReview))
		if !allowed {
			return errcode.New(ErrWorkItemBlocked, fmt.Sprintf("work item %s status is %q (expected Backlog/Todo)", item.ID, item.Status))
		}
	}
	return nil
}

func needsRegressionQuoting(s string) bool {
	return strings.ContainsAny(s, " \t\r\n,;\"'`\\")
}

func hasUnbalancedBrackets(s string) bool {
	depth := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '[' {
			depth++
		} else if s[i] == ']' {
			depth--
			if depth < 0 {
				return true
			}
		}
	}
	return depth != 0
}

// FormatRegressionSpec renders a RegressionSpec in the canonical reversible form:
// simple "<module>:<test>" when unambiguous for the bare grammar,
// otherwise a double-quoted Go/JSON-escaped string.
func FormatRegressionSpec(sp RegressionSpec) string {
	raw := sp.Module + ":" + sp.Test
	if needsRegressionQuoting(sp.Module) || needsRegressionQuoting(sp.Test) || hasUnbalancedBrackets(raw) {
		return strconv.Quote(raw)
	}
	return raw
}

func isSafePOSIXToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '/' || c == ':' || c == '+' || c == '=' || c == '@' {
			continue
		}
		return false
	}
	return true
}

func shellQuotePOSIX(s string) string {
	if isSafePOSIXToken(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// FormatVerifyRecoveryCommand builds a copy-pasteable POSIX shell command to rerun
// full suites with all unmet required tests preserved verbatim.
func FormatVerifyRecoveryCommand(specs []RegressionSpec) string {
	var b strings.Builder
	b.WriteString("mdf verify --no-cache")
	for _, sp := range specs {
		b.WriteString(" --require-test ")
		b.WriteString(shellQuotePOSIX(sp.Module + ":" + sp.Test))
	}
	return b.String()
}

// FormatFixRecoveryCommand builds a copy-pasteable POSIX shell command to restore
// a missing local delivery binding from Forge.
func FormatFixRecoveryCommand(itemID, repoSlug string) string {
	cmd := "mdf fix " + shellQuotePOSIX(strings.TrimSpace(itemID))
	if slug := strings.TrimSpace(repoSlug); slug != "" {
		cmd += " --repo " + shellQuotePOSIX(slug)
	}
	return cmd
}

func isValidRegressionModule(mod string) bool {
	return mod != "" && !strings.ContainsAny(mod, " \t\r\n\"'`\\")
}

// ParseSingleRegressionSpec parses a single "<module>:<test>" specification,
// accepting either the unambiguous double-quoted escaped form or raw "<module>:<test>"
// (such as CLI --require-test after shell quote removal).
func ParseSingleRegressionSpec(raw string) (RegressionSpec, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, `"`) {
		unquoted, err := strconv.Unquote(s)
		if err != nil {
			return RegressionSpec{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid quoted regression test spec %q: %v", raw, err))
		}
		colon := strings.IndexByte(unquoted, ':')
		if colon <= 0 || colon >= len(unquoted)-1 {
			return RegressionSpec{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid regression test spec %q (expected <module>:<test>)", raw))
		}
		mod := unquoted[:colon]
		test := unquoted[colon+1:]
		if !isValidRegressionModule(mod) || test == "" || strings.ContainsAny(test, "\r\n") {
			return RegressionSpec{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid regression test spec %q (expected <module>:<test>)", raw))
		}
		return RegressionSpec{Module: mod, Test: test}, nil
	}
	colon := strings.IndexByte(s, ':')
	if colon <= 0 || colon >= len(s)-1 {
		return RegressionSpec{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid regression test spec %q (expected <module>:<test>)", raw))
	}
	mod := strings.TrimSpace(s[:colon])
	test := strings.TrimSpace(s[colon+1:])
	if !isValidRegressionModule(mod) || test == "" || strings.ContainsAny(test, "\r\n") {
		return RegressionSpec{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid regression test spec %q (expected <module>:<test>)", raw))
	}
	return RegressionSpec{Module: mod, Test: test}, nil
}

func isRegressionSep(b byte) bool {
	return b == ' ' || b == '\t' || b == ',' || b == ';'
}

func scanRegressionLine(val, rawLine string) ([]RegressionSpec, error) {
	badLine := func(reason string) error {
		return errcode.New(ErrWorkItemBlocked, fmt.Sprintf(
			"invalid or ambiguous regression declaration line (%s): %s; rewrite using unambiguous double-quoted format (e.g. Regression: \"<module>:<test>\")",
			rawLine, reason,
		))
	}
	var out []RegressionSpec
	for i := 0; i < len(val); {
		for i < len(val) && isRegressionSep(val[i]) {
			i++
		}
		if i >= len(val) {
			break
		}
		start := i
		switch val[i] {
		case '"':
			j := i + 1
			escaped := false
			closed := false
			for j < len(val) {
				ch := val[j]
				if escaped {
					escaped = false
					j++
					continue
				}
				if ch == '\\' {
					escaped = true
					j++
					continue
				}
				if ch == '"' {
					j++
					closed = true
					break
				}
				j++
			}
			if !closed {
				return nil, badLine("unclosed double quote")
			}
			if j < len(val) && !isRegressionSep(val[j]) {
				return nil, badLine("unexpected trailing characters after closing double quote")
			}
			sp, err := ParseSingleRegressionSpec(val[start:j])
			if err != nil {
				return nil, badLine(err.Error())
			}
			out = append(out, sp)
			i = j
		case '\'', '`':
			quote := val[i]
			j := i + 1
			for j < len(val) && val[j] != quote {
				j++
			}
			if j >= len(val) {
				return nil, badLine(fmt.Sprintf("unclosed %q quote", quote))
			}
			inner := val[start+1 : j]
			j++
			if j < len(val) && !isRegressionSep(val[j]) {
				return nil, badLine(fmt.Sprintf("unexpected trailing characters after closing %q quote", quote))
			}
			sp, err := ParseSingleRegressionSpec(inner)
			if err != nil {
				return nil, badLine(err.Error())
			}
			out = append(out, sp)
			i = j
		default:
			j := i
			bracketDepth := 0
			for j < len(val) && !isRegressionSep(val[j]) {
				ch := val[j]
				if ch == '"' || ch == '\'' || ch == '`' || ch == '\\' {
					return nil, badLine(fmt.Sprintf("unquoted %q character in token", ch))
				}
				if ch == '[' {
					bracketDepth++
				} else if ch == ']' {
					bracketDepth--
					if bracketDepth < 0 {
						return nil, badLine("unmatched ']' in token")
					}
				}
				j++
			}
			if bracketDepth != 0 {
				return nil, badLine("unbalanced '['/']' (likely truncated parameterized test ID)")
			}
			tok := val[start:j]
			sp, err := ParseSingleRegressionSpec(tok)
			if err != nil {
				return nil, badLine(fmt.Sprintf("token %q is not a valid <module>:<test>", tok))
			}
			out = append(out, sp)
			i = j
		}
	}
	return out, nil
}

// ParseBugRegressionSpecs extracts explicit "Regression:" entries from an issue body
// (skipping Markdown fenced code blocks) and merges them with explicit CLI --require-test flags.
func ParseBugRegressionSpecs(body string, cliSpecs []string) ([]RegressionSpec, error) {
	var specs []RegressionSpec
	for _, raw := range cliSpecs {
		sp, err := ParseSingleRegressionSpec(raw)
		if err != nil {
			return nil, err
		}
		specs = append(specs, sp)
	}

	fenceChar := byte(0)
	fenceLen := 0
	for _, rawLine := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if len(trimmed) >= 3 && (trimmed[0] == '`' || trimmed[0] == '~') {
			ch := trimmed[0]
			n := 0
			for n < len(trimmed) && trimmed[n] == ch {
				n++
			}
			if n >= 3 {
				if fenceChar == 0 {
					fenceChar = ch
					fenceLen = n
					continue
				} else if ch == fenceChar && n >= fenceLen && strings.TrimSpace(trimmed[n:]) == "" {
					fenceChar = 0
					fenceLen = 0
					continue
				}
			}
		}
		if fenceChar != 0 {
			continue
		}
		line := strings.TrimLeft(trimmed, "-* ")
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(strings.ToLower(line), "regression:") {
			continue
		}
		val := strings.TrimSpace(line[len("regression:"):])
		if val == "" {
			continue
		}
		lineSpecs, err := scanRegressionLine(val, trimmed)
		if err != nil {
			return nil, err
		}
		specs = append(specs, lineSpecs...)
	}

	return MergeRegressionSpecs(specs), nil
}

// MergeRegressionSpecs merges multiple RegressionSpec slices into a sorted deduplicated slice.
func MergeRegressionSpecs(lists ...[]RegressionSpec) []RegressionSpec {
	seen := make(map[RegressionSpec]struct{})
	var out []RegressionSpec
	for _, list := range lists {
		for _, sp := range list {
			if sp.Module == "" || sp.Test == "" {
				continue
			}
			if _, dup := seen[sp]; !dup {
				seen[sp] = struct{}{}
				out = append(out, sp)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Module != out[j].Module {
			return out[i].Module < out[j].Module
		}
		return out[i].Test < out[j].Test
	})
	return out
}

// RequiredTestsMap converts specs into verify.Options.RequiredTests format (module -> []test).
func RequiredTestsMap(specs []RegressionSpec) map[string][]string {
	if len(specs) == 0 {
		return nil
	}
	out := make(map[string][]string)
	for _, sp := range specs {
		out[sp.Module] = append(out[sp.Module], sp.Test)
	}
	return out
}

// ValidateBugRegression performs a pure in-memory read-only check of recorded test outcomes
// from verify_cache (zero ExecRunner calls, zero test re-execution).
// When no regression tests are declared, it passes with warning "no_regression_test_declared".
func ValidateBugRegression(specs []RegressionSpec, recorded map[string]map[string]string) ([]string, error) {
	if len(specs) == 0 {
		return []string{"no_regression_test_declared"}, nil
	}
	var failures []string
	hasUnconfirmed := false
	for _, sp := range specs {
		status := ""
		if modRec, ok := recorded[sp.Module]; ok {
			status = modRec[sp.Test]
		}
		if status == "passed" {
			continue
		}
		if status == "" {
			status = "not_recorded"
		}
		if status == "unconfirmed" {
			hasUnconfirmed = true
		}
		failures = append(failures, fmt.Sprintf("%s (%s)", FormatRegressionSpec(sp), status))
	}
	if len(failures) > 0 {
		note := ""
		if hasUnconfirmed {
			note = "; unconfirmed means runner output lacked file/package metadata to distinguish the exact test"
		}
		return nil, errcode.New(ErrWorkItemBlocked, fmt.Sprintf(
			"required regression test(s) not verified as passed in full suite for HEAD: %s%s; run '%s' (commit if W!=H; if delivery state was deleted, run 'mdf fix #<id>')",
			strings.Join(failures, ", "), note, FormatVerifyRecoveryCommand(specs),
		))
	}
	return nil, nil
}

// SuggestBranchName derives a clean Git branch name from a work item (e.g. fix/42-export-button).
func SuggestBranchName(prefix string, item forge.WorkItem) string {
	parsed := ParseTitle(item.Title)
	base := item.Title
	if parsed.Valid {
		base = parsed.BodyTitle
	}
	var slug strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(base) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			slug.WriteRune(r)
			prevDash = false
		} else if !prevDash && slug.Len() > 0 {
			slug.WriteByte('-')
			prevDash = true
		}
		if slug.Len() >= 36 {
			break
		}
	}
	cleanSlug := strings.Trim(slug.String(), "-")
	idPart := strings.TrimPrefix(item.ID, "#")
	idPart = strings.ToLower(idPart)
	if cleanSlug == "" {
		return fmt.Sprintf("%s/%s", prefix, idPart)
	}
	return fmt.Sprintf("%s/%s-%s", prefix, idPart, cleanSlug)
}
