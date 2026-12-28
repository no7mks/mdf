package workitem

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/store"
)

// ErrWorkItemBlocked is the machine error code returned when a work item workflow
// precondition, blind review gate, partial-delivery rule, or regression verification fails.
const ErrWorkItemBlocked errcode.Code = "ERR_WORKITEM_BLOCKED"

// DeliverySectionName is the section key inside <common-dir>/mdf/deliveries/<slug>.json.
const DeliverySectionName = "workitem"

// PrefixKind classifies the unique left title prefix allowed by MDF v4 (§5.1).
type PrefixKind string

const (
	PrefixInvalid PrefixKind = "invalid"
	PrefixJot     PrefixKind = "jot"
	PrefixBug     PrefixKind = "bug"
	PrefixRFC     PrefixKind = "rfc"
	PrefixFINAL   PrefixKind = "final"
)

// ParsedTitle holds the parsed unique left prefix and remaining body title.
type ParsedTitle struct {
	Valid      bool       `json:"valid"`
	PrefixKind PrefixKind `json:"prefix_kind"`
	RFCVersion int        `json:"rfc_version,omitempty"`
	RawPrefix  string     `json:"raw_prefix,omitempty"`
	BodyTitle  string     `json:"body_title,omitempty"`
}

var (
	rfcPrefixRe    = regexp.MustCompile(`^\[RFC v([1-9][0-9]*)\] (.+)$`)
	trailingTagRe  = regexp.MustCompile(`(?i)\[(?:jot|bug|final|prp|rfc(?:\s+v[0-9]+|\s+draft)?)\]\s*$`)
	leadingTagRe   = regexp.MustCompile(`(?i)^\[(?:jot|bug|final|prp|rfc(?:\s+v[0-9]+|\s+draft)?)\]`)
	shortCodeRefRe = regexp.MustCompile(`^[A-Z]{2,8}-[A-Z0-9]{2,16}$`)
)

// ParseTitle strictly validates the 4 unique left prefixes ([Jot], [Bug], [RFC v<N>], [FINAL])
// and rejects legacy/lowercase/double/trailing tags ([RFC Draft], [prp], double-tagged titles).
func ParseTitle(title string) ParsedTitle {
	trimmed := strings.TrimSpace(title)
	if trimmed == "" {
		return ParsedTitle{PrefixKind: PrefixInvalid}
	}

	var (
		kind   PrefixKind
		ver    int
		rawPfx string
		body   string
	)
	switch {
	case strings.HasPrefix(trimmed, "[Jot] "):
		kind = PrefixJot
		rawPfx = "[Jot]"
		body = strings.TrimSpace(strings.TrimPrefix(trimmed, "[Jot] "))
	case strings.HasPrefix(trimmed, "[Bug] "):
		kind = PrefixBug
		rawPfx = "[Bug]"
		body = strings.TrimSpace(strings.TrimPrefix(trimmed, "[Bug] "))
	case strings.HasPrefix(trimmed, "[FINAL] "):
		kind = PrefixFINAL
		rawPfx = "[FINAL]"
		body = strings.TrimSpace(strings.TrimPrefix(trimmed, "[FINAL] "))
	default:
		m := rfcPrefixRe.FindStringSubmatch(trimmed)
		if len(m) != 3 {
			return ParsedTitle{PrefixKind: PrefixInvalid}
		}
		v, err := strconv.Atoi(m[1])
		if err != nil || v <= 0 {
			return ParsedTitle{PrefixKind: PrefixInvalid}
		}
		kind = PrefixRFC
		ver = v
		rawPfx = fmt.Sprintf("[RFC v%d]", v)
		body = strings.TrimSpace(m[2])
	}

	if body == "" || leadingTagRe.MatchString(body) || trailingTagRe.MatchString(body) {
		return ParsedTitle{PrefixKind: PrefixInvalid}
	}
	return ParsedTitle{
		Valid:      true,
		PrefixKind: kind,
		RFCVersion: ver,
		RawPrefix:  rawPfx,
		BodyTitle:  body,
	}
}

// FormatTitle constructs a canonical single-prefix title.
func FormatTitle(kind PrefixKind, rfcVersion int, bodyTitle string) (string, error) {
	body := strings.TrimSpace(bodyTitle)
	if body == "" {
		return "", errcode.New(errcode.ErrInvalidUsage, "work item title must not be empty")
	}
	if leadingTagRe.MatchString(body) || trailingTagRe.MatchString(body) {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("work item title body %q must not contain duplicate or trailing status prefixes", body))
	}
	switch kind {
	case PrefixJot:
		return "[Jot] " + body, nil
	case PrefixBug:
		return "[Bug] " + body, nil
	case PrefixFINAL:
		return "[FINAL] " + body, nil
	case PrefixRFC:
		if rfcVersion <= 0 {
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid RFC version %d (must be >= 1)", rfcVersion))
		}
		return fmt.Sprintf("[RFC v%d] %s", rfcVersion, body), nil
	default:
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid work item prefix kind %q", kind))
	}
}

// NormalizeRef normalizes a work item reference: accepts "#42", "42", and Step 6A short codes like "PRP-01A2".
func NormalizeRef(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "-") {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid work item reference %q", raw))
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] == 0x7f {
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("work item reference %q contains whitespace or control characters", raw))
		}
	}
	numPart := strings.TrimPrefix(s, "#")
	if n, err := strconv.Atoi(numPart); err == nil {
		if n <= 0 {
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid numeric work item reference %q", raw))
		}
		return fmt.Sprintf("#%d", n), nil
	}
	if shortCodeRefRe.MatchString(s) {
		return s, nil
	}
	return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid work item reference %q (expected #<number> or <PREFIX>-<CODE>)", raw))
}

// RegressionSpec binds an explicit required regression test to a configured module.
type RegressionSpec struct {
	Module string `json:"module"`
	Test   string `json:"test"`
}

// DeliveryBinding is stored in <common-dir>/mdf/deliveries/<slug>.json under the "workitem" section.
type DeliveryBinding struct {
	ItemID          string             `json:"item_id"`
	Kind            forge.WorkItemKind `json:"kind,omitempty"`
	Title           string             `json:"title,omitempty"`
	Partial         bool               `json:"partial,omitempty"`
	RegressionSpecs []RegressionSpec   `json:"regression_specs,omitempty"`
	Degraded        bool               `json:"degraded,omitempty"`
}

// ReadDeliveryBinding reads the "workitem" section for slug without creating directories.
func ReadDeliveryBinding(commonDir, slug string) (DeliveryBinding, bool, error) {
	if commonDir == "" || slug == "" {
		return DeliveryBinding{}, false, nil
	}
	exists, _, err := store.StatSlug(commonDir, slug)
	if err != nil || !exists {
		return DeliveryBinding{}, false, err
	}
	st, err := store.Open(commonDir, slug)
	if err != nil {
		return DeliveryBinding{}, false, err
	}
	raw, secExists, corrupted, err := st.ReadSection(DeliverySectionName)
	if err != nil || corrupted || !secExists || len(raw) == 0 {
		return DeliveryBinding{}, false, err
	}
	var b DeliveryBinding
	if err := json.Unmarshal(raw, &b); err != nil {
		return DeliveryBinding{}, false, nil
	}
	return b, true, nil
}

// WriteDeliveryBinding atomically persists the "workitem" section for slug.
func WriteDeliveryBinding(commonDir, slug string, b DeliveryBinding) error {
	if commonDir == "" || slug == "" {
		return errcode.New(errcode.ErrInvalidUsage, "delivery store commonDir and slug must not be empty")
	}
	st, err := store.Open(commonDir, slug)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(b)
	if err != nil {
		return errcode.Wrap(errcode.ErrInternal, "marshal workitem delivery binding", err)
	}
	_, err = st.UpdateSection(DeliverySectionName, func(json.RawMessage, bool) (json.RawMessage, error) {
		return payload, nil
	})
	return err
}

// ListActiveDeliveries scans <commonDir>/mdf/deliveries/*.json and returns a map of
// normalized work item ID -> active delivery branch name (best-effort, ignores corrupt files).
func ListActiveDeliveries(commonDir string) map[string]string {
	out := make(map[string]string)
	if commonDir == "" {
		return out
	}
	dir := filepath.Join(commonDir, "mdf", "deliveries")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, de.Name()))
		if err != nil {
			continue
		}
		var sections map[string]json.RawMessage
		if err := json.Unmarshal(data, &sections); err != nil {
			continue
		}
		branch := ""
		issueRef := ""
		if rawWT, ok := sections["worktree"]; ok {
			var wt struct {
				Branch   string `json:"branch"`
				IssueRef string `json:"issue_ref"`
			}
			if json.Unmarshal(rawWT, &wt) == nil {
				branch = wt.Branch
				issueRef = wt.IssueRef
			}
		}
		if rawWI, ok := sections[DeliverySectionName]; ok {
			var wi DeliveryBinding
			if json.Unmarshal(rawWI, &wi) == nil && wi.ItemID != "" {
				issueRef = wi.ItemID
			}
		}
		if issueRef != "" {
			if norm, err := NormalizeRef(issueRef); err == nil {
				if branch == "" {
					branch = strings.TrimSuffix(de.Name(), ".json")
				}
				if _, exists := out[norm]; !exists {
					out[norm] = branch
				}
			}
		}
	}
	return out
}

func findAutoCloseMatches(client forge.WorkItemClient, itemID, text string) []forge.AutoCloseMatch {
	if client == nil || text == "" {
		return nil
	}
	if finder, ok := client.(forge.AutoCloseFinder); ok {
		return finder.FindAutoCloseKeywords(text)
	}
	cands := client.ExtractReferencedWorkItems(text)
	if id := strings.TrimSpace(itemID); id != "" {
		cands = append(cands, id)
	}
	seen := make(map[string]struct{}, len(cands))
	var out []forge.AutoCloseMatch
	for _, raw := range cands {
		ref := strings.TrimSpace(raw)
		if ref == "" {
			continue
		}
		if norm := client.FormatWorkItemRef(ref); norm != "" {
			ref = norm
		}
		if _, dup := seen[ref]; dup {
			continue
		}
		seen[ref] = struct{}{}
		if client.HasAutoCloseKeyword(text, ref) {
			out = append(out, forge.AutoCloseMatch{Ref: ref, Match: ref})
		}
	}
	return out
}

func formatAutoCloseMatches(matches []forge.AutoCloseMatch) (hits, suggestions string) {
	hParts := make([]string, 0, len(matches))
	sParts := make([]string, 0, len(matches))
	for _, m := range matches {
		if m.Match != "" && m.Match != m.Ref {
			hParts = append(hParts, fmt.Sprintf("%q (%s)", m.Match, m.Ref))
		} else {
			hParts = append(hParts, m.Ref)
		}
		sParts = append(sParts, "Ref "+m.Ref)
	}
	return strings.Join(hParts, ", "), strings.Join(sParts, ", ")
}

func partialDeliveryError(field, itemID string, matches []forge.AutoCloseMatch, existingPR int) error {
	hits, suggestions := formatAutoCloseMatches(matches)
	target := "partial delivery"
	if id := strings.TrimSpace(itemID); id != "" {
		target = fmt.Sprintf("partial delivery for %s", id)
	}
	if existingPR > 0 {
		return errcode.New(ErrWorkItemBlocked, fmt.Sprintf(
			"%s blocked: existing open PR #%d %s still contains auto-closing keyword(s) %s; update PR #%d separately to use %s instead before resuming (even if the new draft uses Ref)",
			target, existingPR, field, hits, existingPR, suggestions,
		))
	}
	return errcode.New(ErrWorkItemBlocked, fmt.Sprintf(
		"%s forbids auto-closing keywords in %s: %s; use %s instead",
		target, field, hits, suggestions,
	))
}

// ValidatePartialTitleBody delegates platform-specific auto-close keyword detection to client
// so --partial PRs never accidentally close any same-repository work item (including unbound or cross-issue).
func ValidatePartialTitleBody(client forge.WorkItemClient, itemID, title, body string) error {
	if client == nil {
		return nil
	}
	if matches := findAutoCloseMatches(client, itemID, title); len(matches) > 0 {
		return partialDeliveryError("title", itemID, matches, 0)
	}
	if matches := findAutoCloseMatches(client, itemID, body); len(matches) > 0 {
		return partialDeliveryError("body", itemID, matches, 0)
	}
	return nil
}

// ValidatePartialMessage validates a merge message under --partial against any same-repository auto-close keyword.
func ValidatePartialMessage(client forge.WorkItemClient, itemID, message string) error {
	if client == nil {
		return nil
	}
	if matches := findAutoCloseMatches(client, itemID, message); len(matches) > 0 {
		return partialDeliveryError("merge message", itemID, matches, 0)
	}
	return nil
}

// ValidatePartialExistingPR verifies that an existing open PR's currently active title and body
// do not contain same-repository auto-closing keywords before pushing or merging under --partial.
func ValidatePartialExistingPR(client forge.WorkItemClient, itemID string, prNumber int, title, body string) error {
	if client == nil {
		return nil
	}
	if matches := findAutoCloseMatches(client, itemID, title); len(matches) > 0 {
		return partialDeliveryError("title", itemID, matches, prNumber)
	}
	if matches := findAutoCloseMatches(client, itemID, body); len(matches) > 0 {
		return partialDeliveryError("body", itemID, matches, prNumber)
	}
	return nil
}

// RecoverUniqueItemRef delegates work item reference extraction to client across texts.
// Returns (id, true, candidates) ONLY when exactly one distinct work item is referenced.
func RecoverUniqueItemRef(client forge.WorkItemClient, texts ...string) (string, bool, []string) {
	if client == nil {
		return "", false, nil
	}
	seen := make(map[string]struct{})
	var cands []string
	for _, t := range texts {
		for _, ref := range client.ExtractReferencedWorkItems(t) {
			if _, dup := seen[ref]; !dup {
				seen[ref] = struct{}{}
				cands = append(cands, ref)
			}
		}
	}
	if len(cands) == 1 {
		return cands[0], true, cands
	}
	return "", false, cands
}
