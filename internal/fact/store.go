package fact

import (
	"encoding/json"

	"github.com/no7mks/mdf/internal/store"
)

const factSectionName = "fact"

// FactState is stored under the "fact" named section of <git-common-dir>/mdf/deliveries/<state_key>.json.
type FactState struct {
	Version      int    `json:"version"`
	PassedDigest string `json:"passed_digest,omitempty"`
	UpdatedAt    string `json:"updated_at,omitempty"`
	Note         string `json:"note,omitempty"`
}

// DeriveDeliverySlug derives the fixed-length store state key for a branch name.
func DeriveDeliverySlug(branch string) string {
	key, err := store.BranchStateKey(branch)
	if err != nil {
		return ""
	}
	return key
}

func readFactState(commonDir, slug string) (st FactState, exists bool, corrupted bool, err error) {
	if commonDir == "" || slug == "" {
		return FactState{}, false, false, nil
	}
	s, err := store.Open(commonDir, slug)
	if err != nil {
		return FactState{}, false, false, err
	}
	raw, secExists, fileCorrupted, err := s.ReadSection(factSectionName)
	if err != nil {
		return FactState{}, false, false, err
	}
	if fileCorrupted {
		return FactState{}, false, true, nil
	}
	if !secExists || len(raw) == 0 {
		return FactState{}, false, false, nil
	}
	var parsed FactState
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return FactState{}, false, true, nil
	}
	return parsed, true, false, nil
}

func writeFactState(commonDir, slug string, st FactState) (rebuilt bool, err error) {
	s, err := store.Open(commonDir, slug)
	if err != nil {
		return false, err
	}
	if st.Version == 0 {
		st.Version = 1
	}
	payload, err := json.Marshal(st)
	if err != nil {
		return false, err
	}
	return s.UpdateSection(factSectionName, func(json.RawMessage, bool) (json.RawMessage, error) {
		return payload, nil
	})
}
