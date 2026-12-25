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
	BootShPresent        bool   `json:"boot_sh_present"`
	BootPs1Present       bool   `json:"boot_ps1_present"`
	BootShNonRegular     bool   `json:"boot_sh_non_regular,omitempty"`
	BootPs1NonRegular    bool   `json:"boot_ps1_non_regular,omitempty"`
	BootShInvalidAnchor  bool   `json:"boot_sh_invalid_anchor,omitempty"`
	BootPs1InvalidAnchor bool   `json:"boot_ps1_invalid_anchor,omitempty"`
	BootShVersion        string `json:"boot_sh_version,omitempty"`
	BootShChecksums      string `json:"boot_sh_checksums,omitempty"`
	BootPs1Version       string `json:"boot_ps1_version,omitempty"`
	BootPs1Checksums     string `json:"boot_ps1_checksums,omitempty"`
}

// Present reports whether either thin entry bootstrap script exists in the repository.
func (t ThinEntryState) Present() bool {
	return t.BootShPresent || t.BootPs1Present
}

// InspectThinEntry inspects .agents/skills/mdf/boot.{sh,ps1} via os.Lstat without following symlinks
// or modifying the repository. Directories at script paths return ERR_INTERNAL; symlinks or other
// non-regular files are flagged via *NonRegular without reading their target.
func InspectThinEntry(repoRoot string) (ThinEntryState, error) {
	var st ThinEntryState

	shPath := filepath.Join(repoRoot, ".agents", "skills", "mdf", "boot.sh")
	if fi, err := os.Lstat(shPath); err == nil {
		if fi.IsDir() {
			return ThinEntryState{}, errcode.New(errcode.ErrInternal, "read boot.sh: path is a directory")
		}
		st.BootShPresent = true
		if !fi.Mode().IsRegular() {
			st.BootShNonRegular = true
		} else {
			data, readErr := os.ReadFile(shPath)
			if readErr != nil {
				return ThinEntryState{}, errcode.Wrap(errcode.ErrInternal, "read boot.sh", readErr)
			}
			ver, sum, ok := ExtractBootShPin(string(data))
			if ok {
				st.BootShVersion = ver
				st.BootShChecksums = sum
			} else {
				st.BootShInvalidAnchor = true
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return ThinEntryState{}, errcode.Wrap(errcode.ErrInternal, "stat boot.sh", err)
	}

	psPath := filepath.Join(repoRoot, ".agents", "skills", "mdf", "boot.ps1")
	if fi, err := os.Lstat(psPath); err == nil {
		if fi.IsDir() {
			return ThinEntryState{}, errcode.New(errcode.ErrInternal, "read boot.ps1: path is a directory")
		}
		st.BootPs1Present = true
		if !fi.Mode().IsRegular() {
			st.BootPs1NonRegular = true
		} else {
			data, readErr := os.ReadFile(psPath)
			if readErr != nil {
				return ThinEntryState{}, errcode.Wrap(errcode.ErrInternal, "read boot.ps1", readErr)
			}
			ver, sum, ok := ExtractBootPs1Pin(string(data))
			if ok {
				st.BootPs1Version = ver
				st.BootPs1Checksums = sum
			} else {
				st.BootPs1InvalidAnchor = true
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return ThinEntryState{}, errcode.Wrap(errcode.ErrInternal, "stat boot.ps1", err)
	}

	return st, nil
}

// ExtractBootShPin strictly extracts unique top-header MDF_VERSION and MDF_CHECKSUMS_SHA256
// anchors from boot.sh. Both keys must appear exactly once in the entire file, within the top
// declaration region before any executable statement, with safe literal values (no unclosed quotes,
// backticks, or '$' expansion).
func ExtractBootShPin(content string) (version, checksums string, ok bool) {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	inHeader := true
	verCount := 0
	sumCount := 0

	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if inHeader {
			if val, matched, valid := parseHeaderAssign(line, "MDF_VERSION", false); matched {
				if !valid {
					return "", "", false
				}
				verCount++
				version = val
				continue
			}
			if val, matched, valid := parseHeaderAssign(line, "MDF_CHECKSUMS_SHA256", false); matched {
				if !valid {
					return "", "", false
				}
				sumCount++
				checksums = val
				continue
			}
			inHeader = false
		}
		if containsShellAssign(line, "MDF_VERSION") || containsShellAssign(line, "MDF_CHECKSUMS_SHA256") {
			return "", "", false
		}
	}
	if verCount != 1 || sumCount != 1 || version == "" || checksums == "" {
		return "", "", false
	}
	return version, checksums, true
}

// ExtractBootPs1Pin strictly extracts unique top-header $MdfVersion and $MdfChecksumsSha256
// anchors from boot.ps1. Variable name matching is ASCII case-insensitive across the entire file;
// both keys must appear exactly once, within the top declaration region before any executable
// statement, with safe literal values (no unclosed quotes, backticks, or '$' expansion).
func ExtractBootPs1Pin(content string) (version, checksums string, ok bool) {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	inHeader := true
	verCount := 0
	sumCount := 0

	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if inHeader {
			if val, matched, valid := parseHeaderAssign(line, "$MdfVersion", true); matched {
				if !valid {
					return "", "", false
				}
				verCount++
				version = val
				continue
			}
			if val, matched, valid := parseHeaderAssign(line, "$MdfChecksumsSha256", true); matched {
				if !valid {
					return "", "", false
				}
				sumCount++
				checksums = val
				continue
			}
			inHeader = false
		}
		if containsPSAssign(line, "$MdfVersion") || containsPSAssign(line, "$MdfChecksumsSha256") {
			return "", "", false
		}
	}
	if verCount != 1 || sumCount != 1 || version == "" || checksums == "" {
		return "", "", false
	}
	return version, checksums, true
}

func parseHeaderAssign(line, key string, caseInsensitive bool) (val string, matched bool, valid bool) {
	if len(line) <= len(key) {
		return "", false, false
	}
	prefix := line[:len(key)]
	if caseInsensitive {
		if !strings.EqualFold(prefix, key) {
			return "", false, false
		}
	} else if prefix != key {
		return "", false, false
	}
	rest := line[len(key):]
	if caseInsensitive {
		rest = strings.TrimLeft(rest, " \t")
	} else {
		// POSIX shell assignment allows no space before '='; reject key prefix of a longer identifier.
		if rest == "" || rest[0] != '=' {
			return "", false, false
		}
	}
	if len(rest) == 0 || rest[0] != '=' || (len(rest) > 1 && rest[1] == '=') {
		return "", false, false
	}
	rhs := strings.TrimSpace(rest[1:])
	parsed, ok := parseAnchorLiteral(rhs)
	return parsed, true, ok
}

func parseAnchorLiteral(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	var val string
	switch raw[0] {
	case '"', '\'':
		quote := raw[0]
		end := strings.IndexByte(raw[1:], quote)
		if end < 0 {
			return "", false
		}
		val = raw[1 : 1+end]
		tail := strings.TrimSpace(raw[2+end:])
		if tail != "" && !strings.HasPrefix(tail, "#") {
			return "", false
		}
	default:
		// Strip trailing whitespace-delimited inline comment.
		s := raw
		for i := 0; i < len(s); i++ {
			if s[i] == '#' && i > 0 && (s[i-1] == ' ' || s[i-1] == '\t') {
				s = s[:i]
				break
			}
		}
		val = strings.TrimSpace(s)
		if val == "" || strings.ContainsAny(val, " \t\"'") {
			return "", false
		}
	}
	if val == "" || strings.ContainsAny(val, "$`") {
		return "", false
	}
	return val, true
}

func containsShellAssign(line, key string) bool {
	needle := key + "="
	idx := 0
	for {
		pos := strings.Index(line[idx:], needle)
		if pos < 0 {
			return false
		}
		abs := idx + pos
		beforeOK := abs == 0 || isShellAssignBoundary(line[abs-1])
		after := abs + len(needle)
		notEqEq := after >= len(line) || line[after] != '='
		if beforeOK && notEqEq {
			return true
		}
		idx = abs + 1
	}
}

func isShellAssignBoundary(c byte) bool {
	return c == ' ' || c == '\t' || c == ';' || c == '&' || c == '|' || c == '('
}

func containsPSAssign(line, key string) bool {
	lowerLine := strings.ToLower(line)
	lowerKey := strings.ToLower(key)
	idx := 0
	for {
		pos := strings.Index(lowerLine[idx:], lowerKey)
		if pos < 0 {
			return false
		}
		abs := idx + pos
		after := abs + len(lowerKey)
		// Ensure key is not a prefix of a longer variable name.
		if after < len(lowerLine) && isIdentChar(lowerLine[after]) {
			idx = abs + 1
			continue
		}
		rest := strings.TrimLeft(lowerLine[after:], " \t")
		if len(rest) > 0 && rest[0] == '=' && (len(rest) == 1 || rest[1] != '=') {
			return true
		}
		idx = abs + 1
	}
}

func isIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

// ValidateSymmetricPin enforces the strict symmetric two-sided pin invariant (#115 §3.2):
// neither side present -> silent pass; any side present -> config must carry a strictly valid
// dual-track pair, BOTH boot.sh and boot.ps1 must exist as regular files with valid unique top
// anchors, and both scripts must match .mdf/config.yaml byte-for-byte.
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
	if err := ValidatePinPairFormat(cfg.MDFVersion, cfg.MDFChecksumsSHA256); err != nil {
		return err
	}
	if !thin.BootShPresent || !thin.BootPs1Present {
		return errcode.New(errcode.ErrPinMismatch, "both .agents/skills/mdf/boot.sh and boot.ps1 must be present when pinning is active")
	}
	if thin.BootShNonRegular {
		return errcode.New(errcode.ErrPinMismatch, "boot.sh must be a regular non-symlink file")
	}
	if thin.BootPs1NonRegular {
		return errcode.New(errcode.ErrPinMismatch, "boot.ps1 must be a regular non-symlink file")
	}
	if thin.BootShInvalidAnchor {
		return errcode.New(errcode.ErrPinMismatch, "boot.sh pin anchors are missing, duplicated, or invalid")
	}
	if thin.BootPs1InvalidAnchor {
		return errcode.New(errcode.ErrPinMismatch, "boot.ps1 pin anchors are missing, duplicated, or invalid")
	}
	if thin.BootShVersion != cfg.MDFVersion || thin.BootShChecksums != cfg.MDFChecksumsSHA256 {
		return errcode.New(errcode.ErrPinMismatch, "boot.sh pin does not match .mdf/config.yaml")
	}
	if thin.BootPs1Version != cfg.MDFVersion || thin.BootPs1Checksums != cfg.MDFChecksumsSHA256 {
		return errcode.New(errcode.ErrPinMismatch, "boot.ps1 pin does not match .mdf/config.yaml")
	}
	return nil
}

// ValidatePinPairFormat validates a (mdf_version, mdf_checksums_sha256) pair for release or source track.
func ValidatePinPairFormat(version, checksums string) error {
	if IsLowerHexLen(version, 40) {
		want := "source:" + version
		if checksums != want {
			return errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("source-mode mdf_checksums_sha256 must equal %q, got %q", want, checksums))
		}
		return nil
	}
	if _, ok := ParseStrictSemVer(version); ok {
		if !IsLowerHexLen(checksums, 64) {
			return errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("release-mode mdf_checksums_sha256 must be 64 lowercase hex chars, got %q", checksums))
		}
		return nil
	}
	return errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("invalid mdf_version %q (expected strict SemVer 2.0 without +build or 40-char lowercase hex SHA)", version))
}

// ParseStrictSemVer validates v?MAJOR.MINOR.PATCH(-PRERELEASE)? (no +build, no leading zeros on
// numeric identifiers) and returns the canonical form carrying a leading "v".
func ParseStrictSemVer(raw string) (string, bool) {
	s := strings.TrimPrefix(raw, "v")
	if s == "" || strings.ContainsRune(s, '+') {
		return "", false
	}
	core := s
	pre := ""
	hasPre := false
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		core = s[:idx]
		pre = s[idx+1:]
		hasPre = true
		if pre == "" {
			return "", false
		}
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return "", false
	}
	for _, p := range parts {
		if !isStrictNumericID(p) {
			return "", false
		}
	}
	if hasPre {
		ids := strings.Split(pre, ".")
		for _, id := range ids {
			if id == "" {
				return "", false
			}
			allDigits := true
			for i := 0; i < len(id); i++ {
				c := id[i]
				if c >= '0' && c <= '9' {
					continue
				}
				allDigits = false
				if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-' {
					continue
				}
				return "", false
			}
			if allDigits && len(id) > 1 && id[0] == '0' {
				return "", false
			}
		}
	}
	return "v" + s, true
}

func isStrictNumericID(s string) bool {
	if len(s) == 0 || (len(s) > 1 && s[0] == '0') {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// IsLowerHexLen reports whether s has exact length wantLen and consists solely of lowercase hex digits.
func IsLowerHexLen(s string, wantLen int) bool {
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
