package fact

import (
	"encoding/json"
	"strings"

	"github.com/no7mks/mdf/internal/store"
)

const factSectionName = "fact"

// FactState is stored under the "fact" named section of <git-common-dir>/mdf/deliveries/<slug>.json.
type FactState struct {
	Version      int    `json:"version"`
	PassedDigest string `json:"passed_digest,omitempty"`
	UpdatedAt    string `json:"updated_at,omitempty"`
	Note         string `json:"note,omitempty"`
}

// DeriveDeliverySlug normalizes a branch name into a valid store delivery slug.
func DeriveDeliverySlug(branch string) string {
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
