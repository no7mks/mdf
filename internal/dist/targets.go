package dist

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/no7mks/mdf/internal/errcode"
)

const (
	// ErrUnsupportedPlatform indicates GOOS/GOARCH is outside the 6-platform release matrix.
	ErrUnsupportedPlatform errcode.Code = "ERR_DIST_UNSUPPORTED_PLATFORM"
	// ErrAssetFetchFailed indicates failure fetching or reading checksums.txt or binary assets, or size limit exceeded.
	ErrAssetFetchFailed errcode.Code = "ERR_DIST_FETCH_FAILED"
	// ErrChecksumMismatch indicates Level 1/2 SHA-256 mismatch, malformed/unsorted checksums.txt, or 64-bit slot prefix collision.
	ErrChecksumMismatch errcode.Code = "ERR_DIST_CHECKSUM_MISMATCH"
	// ErrToolchainMissing indicates source-track build cannot find go or git (never falls back to PATH mdf).
	ErrToolchainMissing errcode.Code = "ERR_DIST_TOOLCHAIN_MISSING"
	// ErrSourceRevMismatch indicates source-track fetch/checkout failed or HEAD does not match the pinned 40-hex commit.
	ErrSourceRevMismatch errcode.Code = "ERR_DIST_SOURCE_REV_MISMATCH"
	// ErrBuildFailed indicates go build failure, InspectBinaryFormat failure, self-check failure, or invalid target skill docs.
	ErrBuildFailed errcode.Code = "ERR_DIST_BUILD_FAILED"
)

// Target represents a supported GOOS/GOARCH binary release target.
type Target struct {
	GOOS   string `json:"goos"`
	GOARCH string `json:"goarch"`
}

// supportedTargets is ordered strictly in ASCII ascending order of AssetName().
var supportedTargets = []Target{
	{GOOS: "darwin", GOARCH: "amd64"},
	{GOOS: "darwin", GOARCH: "arm64"},
	{GOOS: "linux", GOARCH: "amd64"},
	{GOOS: "linux", GOARCH: "arm64"},
	{GOOS: "windows", GOARCH: "amd64"},
	{GOOS: "windows", GOARCH: "arm64"},
}

// SupportedTargets returns a fresh copy of the 6-platform release matrix in ASCII ascending asset-name order.
func SupportedTargets() []Target {
	out := make([]Target, len(supportedTargets))
	copy(out, supportedTargets)
	return out
}

// HostTarget returns the runtime GOOS/GOARCH target.
func HostTarget() Target {
	return Target{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}
}

// ParseTarget constructs and validates a Target against the 6-platform whitelist.
func ParseTarget(goos, goarch string) (Target, error) {
	t := Target{GOOS: goos, GOARCH: goarch}
	if err := t.Validate(); err != nil {
		return Target{}, err
	}
	return t, nil
}

// Validate checks whether t is within the 6-platform release whitelist.
func (t Target) Validate() error {
	for _, s := range supportedTargets {
		if t == s {
			return nil
		}
	}
	return errcode.New(ErrUnsupportedPlatform, fmt.Sprintf("unsupported platform %s/%s", t.GOOS, t.GOARCH))
}

// AssetName returns the deterministic release asset filename (e.g. mdf-linux-amd64, mdf-windows-arm64.exe).
func (t Target) AssetName() string {
	name := "mdf-" + t.GOOS + "-" + t.GOARCH
	if t.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// BinaryName returns the executable filename stored inside a cache slot ("mdf" or "mdf.exe").
func (t Target) BinaryName() string {
	if t.GOOS == "windows" {
		return "mdf.exe"
	}
	return "mdf"
}

// DirName returns the platform directory segment ("<goos>-<goarch>").
func (t Target) DirName() string {
	return t.GOOS + "-" + t.GOARCH
}

// Track distinguishes release-binary activation from source-commit activation.
type Track string

const (
	TrackRelease Track = "release"
	TrackSource  Track = "source"
)

// Pin is a strictly validated dual-track trust anchor.
type Pin struct {
	Track           Track  `json:"track"`
	RawVersion      string `json:"raw_version"`
	Version         string `json:"version"`          // canonical "vMAJOR.MINOR.PATCH(-PRE)?" or 40-hex SHA
	ChecksumsSHA256 string `json:"checksums_sha256"` // 64-hex SHA-256 or "source:<40-hex-sha>"
	SlotKey         string `json:"slot_key"`         // ChecksumsSHA256[:16] (release) or pure 40-hex SHA (source)
}

// ParsePin strictly validates a version/checksums pin pair for release or source track.
func ParsePin(version, checksums string) (Pin, error) {
	if isLowerHexLen(version, 40) {
		want := "source:" + version
		if checksums != want {
			return Pin{}, errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("source pin checksums must equal %q, got %q", want, checksums))
		}
		return Pin{
			Track:           TrackSource,
			RawVersion:      version,
			Version:         version,
			ChecksumsSHA256: checksums,
			SlotKey:         version,
		}, nil
	}
	canonical, ok := parseStrictSemVer(version)
	if !ok {
		return Pin{}, errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("invalid mdf_version %q (expected strict SemVer 2.0 without +build or 40-char lowercase hex SHA)", version))
	}
	if !isLowerHexLen(checksums, 64) {
		return Pin{}, errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("release pin checksums must be 64 lowercase hex chars, got %q", checksums))
	}
	return Pin{
		Track:           TrackRelease,
		RawVersion:      version,
		Version:         canonical,
		ChecksumsSHA256: checksums,
		SlotKey:         checksums[:16],
	}, nil
}

// parseStrictSemVer validates v?MAJOR.MINOR.PATCH(-PRERELEASE)? (no +build, no leading zeros on numeric IDs)
// and normalizes the result to always carry a leading "v".
func parseStrictSemVer(raw string) (string, bool) {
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

var win32ReservedNames = map[string]struct{}{
	"CON": {}, "PRN": {}, "AUX": {}, "NUL": {},
	"COM1": {}, "COM2": {}, "COM3": {}, "COM4": {}, "COM5": {}, "COM6": {}, "COM7": {}, "COM8": {}, "COM9": {},
	"LPT1": {}, "LPT2": {}, "LPT3": {}, "LPT4": {}, "LPT5": {}, "LPT6": {}, "LPT7": {}, "LPT8": {}, "LPT9": {},
}

// ValidateSafePathSegment enforces cross-platform (macOS/Linux/Windows) single-segment path safety.
func ValidateSafePathSegment(seg string) error {
	if seg == "" || seg == "." || seg == ".." {
		return errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("unsafe path segment %q", seg))
	}
	last := seg[len(seg)-1]
	if last == ' ' || last == '.' {
		return errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("path segment %q has trailing space or dot", seg))
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if c < 0x20 || c == 0x7f || c == '/' || c == '\\' || strings.ContainsRune(`<>:"|?*`, rune(c)) {
			return errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("path segment %q contains forbidden character", seg))
		}
	}
	base := seg
	if dot := strings.IndexByte(base, '.'); dot >= 0 {
		base = base[:dot]
	}
	if _, reserved := win32ReservedNames[strings.ToUpper(base)]; reserved {
		return errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("path segment %q uses Windows reserved device name", seg))
	}
	return nil
}

// ResolveCacheRoot resolves the MDF cache root without ever falling back to the current working directory.
// Precedence: MDF_CACHE_HOME -> XDG_CACHE_HOME/mdf -> Windows %LOCALAPPDATA%\mdf -> <UserHome>/.cache/mdf.
func ResolveCacheRoot() (string, error) {
	return resolveCacheRoot(runtime.GOOS, os.Getenv, os.UserHomeDir)
}

func resolveCacheRoot(goos string, getenv func(string) string, userHomeDir func() (string, error)) (string, error) {
	if v := strings.TrimSpace(getenv("MDF_CACHE_HOME")); v != "" {
		return filepath.Clean(v), nil
	}
	if v := strings.TrimSpace(getenv("XDG_CACHE_HOME")); v != "" {
		return filepath.Join(filepath.Clean(v), "mdf"), nil
	}
	if goos == "windows" {
		if v := strings.TrimSpace(getenv("LOCALAPPDATA")); v != "" {
			return filepath.Join(filepath.Clean(v), "mdf"), nil
		}
	}
	home, err := userHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", errcode.Wrap(errcode.ErrInternal, "cannot resolve user home directory for MDF cache root", err)
	}
	return filepath.Join(filepath.Clean(home), ".cache", "mdf"), nil
}

// SlotDir returns the single canonical cache slot directory for (pin, target):
//   - release: <cacheRoot>/versions/<canonical-v-semver>/<goos>-<goarch>/<checksums_sha256[:16]>
//   - source:  <cacheRoot>/versions/source/<goos>-<goarch>/<40-hex-sha>
func SlotDir(cacheRoot string, pin Pin, target Target) (string, error) {
	if strings.TrimSpace(cacheRoot) == "" {
		return "", errcode.New(errcode.ErrInvalidUsage, "cacheRoot must be non-empty")
	}
	if err := target.Validate(); err != nil {
		return "", err
	}
	switch pin.Track {
	case TrackRelease:
		if err := ValidateSafePathSegment(pin.Version); err != nil {
			return "", err
		}
		if !isLowerHexLen(pin.SlotKey, 16) {
			return "", errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("invalid release slot key %q", pin.SlotKey))
		}
		return filepath.Join(filepath.Clean(cacheRoot), "versions", pin.Version, target.DirName(), pin.SlotKey), nil
	case TrackSource:
		if !isLowerHexLen(pin.SlotKey, 40) {
			return "", errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("invalid source slot key %q", pin.SlotKey))
		}
		return filepath.Join(filepath.Clean(cacheRoot), "versions", "source", target.DirName(), pin.SlotKey), nil
	default:
		return "", errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("unsupported pin track %q", pin.Track))
	}
}
