package review

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"

	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/store"
)

const reviewSectionName = "review"
const reviewStateVersion = 1

// ReviewedSnapshot records the last reviewed candidate fingerprint and dual-end entries
// inside <git-common-dir>/mdf/deliveries/<slug>.json under the "review" section.
type ReviewedSnapshot struct {
	CodeDigest    string                  `json:"code_digest"`
	BaseOID       string                  `json:"base_oid,omitempty"`
	TargetRef     string                  `json:"target_ref,omitempty"`
	Candidate     Candidate               `json:"candidate"`
	Entries       []scope.CodeReviewEntry `json:"entries,omitempty"`
	BaseContracts []scope.TreeRef         `json:"base_contracts,omitempty"`
	ReviewRules   []scope.TreeRef         `json:"review_rules,omitempty"`
	RulePrefixes  []string                `json:"rule_prefixes,omitempty"`
	UpdatedAt     string                  `json:"updated_at"`
}

// ReviewState is the persisted payload stored in the "review" section of <slug>.json.
type ReviewState struct {
	Version      int               `json:"version"`
	LastReviewed *ReviewedSnapshot `json:"last_reviewed,omitempty"`
	Findings     []Finding         `json:"findings,omitempty"`
}

// LoadedReviewState caches a single read-only load of the delivery review state so callers
// checking prewarm eligibility and review.Run share one read with zero double I/O.
type LoadedReviewState struct {
	State    ReviewState
	Warnings []string
	Err      error
}

// LoadReviewStateReadOnly performs a single read-only load of the delivery review state.
func LoadReviewStateReadOnly(commonDir, slug string) LoadedReviewState {
	st, warns, err := loadReviewStateReadOnly(commonDir, slug)
	return LoadedReviewState{State: st, Warnings: warns, Err: err}
}

// loadReviewStateReadOnly reads the "review" section without creating any directory or file.
// Corrupted JSON falls back silently with a warning (Iron Law 2).
func loadReviewStateReadOnly(commonDir, slug string) (ReviewState, []string, error) {
	if commonDir == "" || slug == "" {
		return ReviewState{Version: reviewStateVersion}, nil, nil
	}
	exists, _, err := store.StatSlug(commonDir, slug)
	if err != nil {
		return ReviewState{Version: reviewStateVersion}, nil, err
	}
	if !exists {
		return ReviewState{Version: reviewStateVersion}, nil, nil
	}
	st, err := store.Open(commonDir, slug)
	if err != nil {
		return ReviewState{Version: reviewStateVersion}, nil, err
	}
	raw, sectionExists, corrupted, err := st.ReadSection(reviewSectionName)
	if err != nil {
		return ReviewState{Version: reviewStateVersion}, nil, err
	}
	if corrupted {
		return ReviewState{Version: reviewStateVersion}, []string{"delivery state JSON corrupted; falling back to fresh review delta"}, nil
	}
	if !sectionExists || len(raw) == 0 {
		return ReviewState{Version: reviewStateVersion}, nil, nil
	}
	var state ReviewState
	if err := json.Unmarshal(raw, &state); err != nil {
		return ReviewState{Version: reviewStateVersion}, []string{"review section JSON corrupted; falling back to fresh review delta"}, nil
	}
	if state.Version == 0 {
		state.Version = reviewStateVersion
	}
	sortFindings(state.Findings)
	return state, nil, nil
}

func crSnapshotDir(commonDir, slug string) string {
	return filepath.Join(commonDir, "mdf", "deliveries", slug, "cr-snapshot")
}

// writeDirtySnapshots copies dirty/untracked regular P_our files (<= 2 MiB) into
// <commonDir>/mdf/deliveries/<slug>/cr-snapshot/<cand_oid> using same-directory
// CreateTemp + Rename. Existing OIDs are skipped; race losses reuse the winner.
func writeDirtySnapshots(snapDir, repoRoot string, hTree, wTree gitprobe.TreeView, entries []scope.CodeReviewEntry) {
	if snapDir == "" || repoRoot == "" {
		return
	}
	dirCreated := false
	for _, e := range entries {
		if e.CandOID == "" || (e.CandMode != "100644" && e.CandMode != "100755") {
			continue
		}
		hEntry, hOK := hTree.Get(e.Path)
		wEntry, wOK := wTree.Get(e.Path)
		if !wOK || (hOK && wEntry.OID == hEntry.OID) {
			continue
		}
		if !isSafeHexOID(e.CandOID) {
			continue
		}
		dst := filepath.Join(snapDir, e.CandOID)
		if _, err := os.Stat(dst); err == nil {
			continue
		}
		fullPath := filepath.Join(repoRoot, filepath.FromSlash(e.Path))
		obj, err := readBoundedRegularFile(fullPath, e.CandOID)
		if err != nil || obj.Missing || obj.Oversized || obj.IsBinary {
			continue
		}
		if !dirCreated {
			if err := os.MkdirAll(snapDir, 0o755); err != nil {
				return
			}
			dirCreated = true
		}
		writeAtomicSnapshotFile(snapDir, e.CandOID, obj.Data)
	}
}

func writeAtomicSnapshotFile(snapDir, oid string, data []byte) {
	dst := filepath.Join(snapDir, oid)
	tmp, err := os.CreateTemp(snapDir, ".tmp-"+oid+"-*")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
	}
}

// readCRSnapshot attempts a bounded read of <snapDir>/<oid>.
func readCRSnapshot(snapDir, oid string) (BatchObject, bool) {
	if snapDir == "" || !isSafeHexOID(oid) {
		return BatchObject{}, false
	}
	full := filepath.Join(snapDir, oid)
	obj, err := readBoundedRegularFile(full, oid)
	if err != nil || obj.Missing {
		return BatchObject{}, false
	}
	obj.OID = oid
	obj.Type = "blob"
	return obj, true
}

// pruneStaleSnapshots removes snapshot files not referenced by keepOIDs.
func pruneStaleSnapshots(snapDir string, keepOIDs map[string]struct{}) {
	if snapDir == "" {
		return
	}
	entries, err := os.ReadDir(snapDir)
	if err != nil {
		return
	}
	for _, de := range entries {
		name := de.Name()
		if _, keep := keepOIDs[name]; keep {
			continue
		}
		_ = os.Remove(filepath.Join(snapDir, name))
	}
}

func isSafeHexOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func sortFindings(findings []Finding) {
	sort.Slice(findings, func(i, j int) bool { return findings[i].ID < findings[j].ID })
}
