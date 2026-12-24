package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/no7mks/mdf/internal/errcode"
)

// ThinEntryState summarizes the presence and pinned anchors of target-repo thin entry scripts.
type ThinEntryState struct {
	BootShPresent    bool   `json:"boot_sh_present"`
	BootPs1Present   bool   `json:"boot_ps1_present"`
	BootShVersion    string `json:"boot_sh_version,omitempty"`
	BootShChecksums  string `json:"boot_sh_checksums,omitempty"`
	BootPs1Version   string `json:"boot_ps1_version,omitempty"`
	BootPs1Checksums string `json:"boot_ps1_checksums,omitempty"`
}

// Present reports whether either thin entry bootstrap script exists in the repository.
func (t ThinEntryState) Present() bool {
	return t.BootShPresent || t.BootPs1Present
}

// InspectThinEntry inspects .agents/skills/mdf/boot.{sh,ps1} without modifying the repo.
func InspectThinEntry(repoRoot string) (ThinEntryState, error) {
	var st ThinEntryState

	shPath := filepath.Join(repoRoot, ".agents", "skills", "mdf", "boot.sh")
	if data, err := os.ReadFile(shPath); err == nil {
		st.BootShPresent = true
		st.BootShVersion, st.BootShChecksums = extractShellPin(string(data))
	} else if !errors.Is(err, os.ErrNotExist) {
		return ThinEntryState{}, errcode.Wrap(errcode.ErrInternal, "read boot.sh", err)
	}

	psPath := filepath.Join(repoRoot, ".agents", "skills", "mdf", "boot.ps1")
	if data, err := os.ReadFile(psPath); err == nil {
		st.BootPs1Present = true
		st.BootPs1Version, st.BootPs1Checksums = extractPowerShellPin(string(data))
	} else if !errors.Is(err, os.ErrNotExist) {
		return ThinEntryState{}, errcode.Wrap(errcode.ErrInternal, "read boot.ps1", err)
	}

	return st, nil
}

func extractShellPin(content string) (version, checksums string) {
	for _, raw := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if v, ok := parseAssignValue(line, "MDF_VERSION"); ok {
			version = v
		}
		if v, ok := parseAssignValue(line, "MDF_CHECKSUMS_SHA256"); ok {
			checksums = v
		}
	}
	return version, checksums
}

func extractPowerShellPin(content string) (version, checksums string) {
	for _, raw := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		for _, key := range []string{"$MdfVersion", "$MDF_VERSION"} {
			if v, ok := parseAssignValue(line, key); ok {
				version = v
			}
		}
		for _, key := range []string{"$MdfChecksumsSha256", "$MDF_CHECKSUMS_SHA256"} {
			if v, ok := parseAssignValue(line, key); ok {
				checksums = v
			}
		}
	}
	return version, checksums
}

func parseAssignValue(line, key string) (string, bool) {
	if !strings.HasPrefix(line, key) {
		return "", false
	}
	rest := strings.TrimSpace(line[len(key):])
	if !strings.HasPrefix(rest, "=") {
		return "", false
	}
	val := strings.TrimSpace(rest[1:])
	if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
		val = val[1 : len(val)-1]
	}
	return val, true
}

// ValidateSymmetricPin enforces the symmetric two-sided pin invariant (#115 §3.2):
// neither side present -> silent pass; any side present -> both sides must be
// complete, valid, and byte-for-byte equal.
func ValidateSymmetricPin(cfg RepoConfig, thin ThinEntryState) error {
	hasCfgVer := cfg.MDFVersion != ""
	hasCfgSum := cfg.MDFChecksumsSHA256 != ""
	hasCfgAny := hasCfgVer || hasCfgSum
	hasThin := thin.Present()

	if !hasCfgAny && !hasThin {
		return nil
	}
	if !hasCfgVer || !hasCfgSum {
		return errcode.New(errcode.ErrPinMismatch, "mdf_version and mdf_checksums_sha256 must both be set when pinning is active")
	}
	if err := validatePinPairFormat(cfg.MDFVersion, cfg.MDFChecksumsSHA256); err != nil {
		return err
	}
	if !hasThin {
		return errcode.New(errcode.ErrPinMismatch, "config declares mdf pin but .agents/skills/mdf/boot.{sh,ps1} is missing")
	}
	if thin.BootShPresent {
		if thin.BootShVersion != cfg.MDFVersion || thin.BootShChecksums != cfg.MDFChecksumsSHA256 {
			return errcode.New(errcode.ErrPinMismatch, "boot.sh pin does not match .mdf/config.yaml")
		}
	}
	if thin.BootPs1Present {
		if thin.BootPs1Version != cfg.MDFVersion || thin.BootPs1Checksums != cfg.MDFChecksumsSHA256 {
			return errcode.New(errcode.ErrPinMismatch, "boot.ps1 pin does not match .mdf/config.yaml")
		}
	}
	return nil
}

func validatePinPairFormat(version, checksums string) error {
	if isLowerHexLen(version, 40) {
		want := "source:" + version
		if checksums != want {
			return errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("source-mode mdf_checksums_sha256 must equal %q, got %q", want, checksums))
		}
		return nil
	}
	if isValidSemVer(version) {
		if !isLowerHexLen(checksums, 64) {
			return errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("release-mode mdf_checksums_sha256 must be 64 lowercase hex chars, got %q", checksums))
		}
		return nil
	}
	return errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("invalid mdf_version %q (expected SemVer or 40-char lowercase hex SHA)", version))
}

func isLowerHexLen(s string, wantLen int) bool {
	if len(s) != wantLen {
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

func isValidSemVer(v string) bool {
	s := strings.TrimPrefix(v, "v")
	if s == "" {
		return false
	}
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		if idx == len(s)-1 {
			return false
		}
		s = s[:idx]
	}
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		if idx == len(s)-1 {
			return false
		}
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return false
	}
	for _, p := range parts {
		if len(p) == 0 || (len(p) > 1 && p[0] == '0') {
			return false
		}
		for i := 0; i < len(p); i++ {
			if p[i] < '0' || p[i] > '9' {
				return false
			}
		}
	}
	return true
}
