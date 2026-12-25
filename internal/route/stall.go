package route

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/store"
)

const (
	routeSectionName = "route"
	stallThreshold   = 3
)

// StallTracker tracks consecutive identical failures without progress (#36, #73).
// Changing the input digest, switching the root-cause hypothesis, or narrowing failure_count
// resets consecutive attempts to 1. Waiting for CI, reviews, or comments never increments it.
type StallTracker struct {
	Stage            Stage    `json:"stage"`
	InputDigest      string   `json:"input_digest"`
	FailureSignature string   `json:"failure_signature"`
	Hypothesis       string   `json:"hypothesis,omitempty"`
	FailureCount     int      `json:"failure_count"`
	Attempts         int      `json:"attempts"`
	ExcludedPaths    []string `json:"excluded_paths,omitempty"`
	UpdatedAt        string   `json:"updated_at,omitempty"`
}

// SkipRecord records an honest single-stage !sudo bypass bound to a specific content digest.
// It never writes fake green entries into verify/review/fact sections and auto-invalidates on any digest change.
type SkipRecord struct {
	Stage     Stage  `json:"stage"`
	Digest    string `json:"digest"`
	Reason    string `json:"reason"`
	Label     string `json:"label"`
	CreatedAt string `json:"created_at,omitempty"`
}

// RouteState is persisted under the optional "route" named section of <slug>.json.
type RouteState struct {
	Version int                  `json:"version"`
	Stall   *StallTracker        `json:"stall,omitempty"`
	Skips   map[Stage]SkipRecord `json:"skips,omitempty"`
}

// ReadRouteState performs a read-only load of the "route" section (zero directory creation).
func ReadRouteState(commonDir, slug string) (st RouteState, exists bool, corrupted bool, err error) {
	if commonDir == "" || slug == "" {
		return RouteState{}, false, false, nil
	}
	s, err := store.Open(commonDir, slug)
	if err != nil {
		return RouteState{}, false, false, err
	}
	raw, secExists, fileCorrupted, err := s.ReadSection(routeSectionName)
	if err != nil {
		return RouteState{}, false, false, err
	}
	if fileCorrupted {
		return RouteState{}, false, true, nil
	}
	if !secExists || len(raw) == 0 {
		return RouteState{}, false, false, nil
	}
	var parsed RouteState
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return RouteState{}, false, true, nil
	}
	return parsed, true, false, nil
}

// WriteRouteState atomically persists RouteState under the "route" section.
func WriteRouteState(commonDir, slug string, st RouteState) (bool, error) {
	if commonDir == "" || slug == "" {
		return false, errcode.New(errcode.ErrInvalidUsage, "cannot persist route state without repository commonDir and delivery slug")
	}
	s, err := store.Open(commonDir, slug)
	if err != nil {
		return false, err
	}
	if st.Version == 0 {
		st.Version = 1
	}
	payload, err := json.Marshal(st)
	if err != nil {
		return false, errcode.Wrap(errcode.ErrInternal, "marshal route state", err)
	}
	return s.UpdateSection(routeSectionName, func(json.RawMessage, bool) (json.RawMessage, error) {
		return payload, nil
	})
}

// RecordSkip records a single-stage !sudo skip bound to digest without overwriting other stages' skips.
func RecordSkip(commonDir, slug string, stage Stage, digest, reason string, now func() time.Time) (SkipRecord, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return SkipRecord{}, errcode.New(errcode.ErrInvalidUsage, "--sudo requires a non-empty reason")
	}
	if stage == "" {
		return SkipRecord{}, errcode.New(errcode.ErrInvalidUsage, "cannot record !sudo skip without target stage")
	}
	ts := time.Now().UTC()
	if now != nil {
		ts = now().UTC()
	}
	rec := SkipRecord{
		Stage:     stage,
		Digest:    digest,
		Reason:    reason,
		Label:     "skipped (!sudo)",
		CreatedAt: ts.Format(time.RFC3339),
	}
	st, _, _, err := ReadRouteState(commonDir, slug)
	if err != nil {
		return SkipRecord{}, err
	}
	if st.Skips == nil {
		st.Skips = make(map[Stage]SkipRecord)
	}
	st.Skips[stage] = rec
	if _, err := WriteRouteState(commonDir, slug, st); err != nil {
		return SkipRecord{}, err
	}
	return rec, nil
}

// FailureObservation describes one deterministic failure event for StallTracker evaluation.
type FailureObservation struct {
	Stage            Stage
	InputDigest      string
	FailureSignature string
	Hypothesis       string
	FailureCount     int
	ExcludedPath     string
}

// AdvanceStall computes the next StallTracker state purely in memory.
// Returns (next, stalled=true) when 3 consecutive identical attempts occur without narrowing failureCount.
func AdvanceStall(prev *StallTracker, obs FailureObservation, now time.Time) (StallTracker, bool) {
	hyp := strings.TrimSpace(obs.Hypothesis)
	sig := strings.TrimSpace(obs.FailureSignature)
	count := obs.FailureCount
	if count <= 0 {
		count = 1
	}

	sameProblem := prev != nil &&
		prev.Stage == obs.Stage &&
		prev.InputDigest == obs.InputDigest &&
		prev.FailureSignature == sig &&
		prev.Hypothesis == hyp &&
		count >= prev.FailureCount

	attempts := 1
	var excluded []string
	if sameProblem {
		attempts = prev.Attempts + 1
		excluded = append(excluded, prev.ExcludedPaths...)
	} else if prev != nil && prev.Stage == obs.Stage {
		// Preserve previously excluded paths across hypothesis changes on the same stage.
		excluded = append(excluded, prev.ExcludedPaths...)
	}
	if p := strings.TrimSpace(obs.ExcludedPath); p != "" {
		found := false
		for _, ex := range excluded {
			if ex == p {
				found = true
				break
			}
		}
		if !found {
			excluded = append(excluded, p)
		}
	}

	next := StallTracker{
		Stage:            obs.Stage,
		InputDigest:      obs.InputDigest,
		FailureSignature: sig,
		Hypothesis:       hyp,
		FailureCount:     count,
		Attempts:         attempts,
		ExcludedPaths:    excluded,
		UpdatedAt:        now.UTC().Format(time.RFC3339),
	}
	return next, attempts >= stallThreshold
}

// RecordFailure persists the updated StallTracker and returns ERR_NO_PROGRESS when stalled (3 consecutive attempts).
func RecordFailure(commonDir, slug string, obs FailureObservation, now func() time.Time) (StallTracker, error) {
	ts := time.Now().UTC()
	if now != nil {
		ts = now().UTC()
	}
	st, _, _, err := ReadRouteState(commonDir, slug)
	if err != nil {
		return StallTracker{}, err
	}
	next, stalled := AdvanceStall(st.Stall, obs, ts)
	st.Stall = &next
	if _, err := WriteRouteState(commonDir, slug, st); err != nil {
		return StallTracker{}, err
	}
	if stalled {
		detail := fmt.Sprintf("3 consecutive attempts failed on stage %q with unchanged input/root-cause (%s)", next.Stage, next.FailureSignature)
		if len(next.ExcludedPaths) > 0 {
			detail += "; excluded paths: " + strings.Join(next.ExcludedPaths, "; ")
		}
		return next, errcode.New(errcode.ErrNoProgress, detail)
	}
	return next, nil
}

// ResetStall clears StallTracker after a stage makes progress or passes (preserving Skips).
func ResetStall(commonDir, slug string) error {
	if commonDir == "" || slug == "" {
		return nil
	}
	st, exists, corrupted, err := ReadRouteState(commonDir, slug)
	if err != nil || corrupted || !exists || st.Stall == nil {
		return err
	}
	st.Stall = nil
	_, err = WriteRouteState(commonDir, slug, st)
	return err
}

func matchSkip(st RouteState, stage Stage, digest string) (SkipRecord, bool) {
	if len(st.Skips) == 0 || digest == "" {
		return SkipRecord{}, false
	}
	rec, ok := st.Skips[stage]
	if !ok || rec.Digest == "" || rec.Digest != digest {
		return SkipRecord{}, false
	}
	if rec.Label == "" {
		rec.Label = "skipped (!sudo)"
	}
	return rec, true
}
