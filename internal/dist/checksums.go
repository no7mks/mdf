package dist

import (
	"bytes"
	"crypto/sha256"
	"debug/buildinfo"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
)

const (
	// ChecksumsFilename is the canonical release manifest filename.
	ChecksumsFilename = "checksums.txt"
	// MaxChecksumsBytes is the hard size ceiling (1 MiB) when reading checksums.txt.
	MaxChecksumsBytes int64 = 1 << 20
	// MaxBinaryBytes is the hard size ceiling (256 MiB) when streaming a downloaded binary.
	MaxBinaryBytes int64 = 256 << 20
	// DefaultMainPkgPath is the expected Go main package path for official MDF binaries.
	DefaultMainPkgPath = "github.com/no7mks/mdf/cmd/mdf"
	// DefaultModulePath is the expected Go module path for official MDF binaries.
	DefaultModulePath = "github.com/no7mks/mdf"
)

// SHA256Bytes returns the lowercase 64-char hex SHA-256 of data.
func SHA256Bytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// SHA256File streams path and returns its lowercase 64-char hex SHA-256 and byte length.
func SHA256File(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, errcode.Wrap(ErrAssetFetchFailed, fmt.Sprintf("open %s for sha256", path), err)
	}
	defer f.Close()

	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, errcode.Wrap(ErrAssetFetchFailed, fmt.Sprintf("hash %s", path), err)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// ReadAllLimited reads from r up to limit bytes, failing with ERR_DIST_FETCH_FAILED if more than limit bytes exist.
func ReadAllLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, errcode.Wrap(ErrAssetFetchFailed, "read asset stream", err)
	}
	if int64(len(data)) > limit {
		return nil, errcode.New(ErrAssetFetchFailed, fmt.Sprintf("asset stream exceeded %d-byte limit", limit))
	}
	return data, nil
}

// CopyToFileVerified streams r into dstPath up to limit bytes, computing SHA-256 and syncing before close.
func CopyToFileVerified(dstPath string, perm os.FileMode, r io.Reader, limit int64) (string, int64, error) {
	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return "", 0, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("create %s", dstPath), err)
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, limit+1))
	if copyErr != nil {
		_ = f.Close()
		_ = os.Remove(dstPath)
		return "", 0, errcode.Wrap(ErrAssetFetchFailed, "stream asset to file", copyErr)
	}
	if n > limit {
		_ = f.Close()
		_ = os.Remove(dstPath)
		return "", 0, errcode.New(ErrAssetFetchFailed, fmt.Sprintf("binary stream exceeded %d-byte limit", limit))
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(dstPath)
		return "", 0, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("sync %s", dstPath), err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(dstPath)
		return "", 0, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("close %s", dstPath), err)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// FormatChecksums formats asset->sha256 entries in deterministic ASCII ascending asset-name order
// matching `LC_ALL=C sha256sum` ("<64-hex>  <asset_name>\n").
func FormatChecksums(entries map[string]string) (string, error) {
	if len(entries) == 0 {
		return "", errcode.New(ErrChecksumMismatch, "checksums entries must not be empty")
	}
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)

	var sb strings.Builder
	for _, name := range names {
		if err := ValidateSafePathSegment(name); err != nil {
			return "", errcode.New(ErrChecksumMismatch, fmt.Sprintf("invalid asset name %q in checksums", name))
		}
		sum := entries[name]
		if !config.IsLowerHexLen(sum, 64) {
			return "", errcode.New(ErrChecksumMismatch, fmt.Sprintf("invalid sha256 %q for %q", sum, name))
		}
		sb.WriteString(sum)
		sb.WriteString("  ")
		sb.WriteString(name)
		sb.WriteByte('\n')
	}
	return sb.String(), nil
}

// ParseChecksums strictly parses a deterministic LF-delimited checksums.txt in ASCII ascending order.
func ParseChecksums(data []byte) (map[string]string, error) {
	if len(data) == 0 {
		return nil, errcode.New(ErrChecksumMismatch, "checksums.txt is empty")
	}
	if bytes.HasPrefix(data, []byte{0xef, 0xbb, 0xbf}) {
		return nil, errcode.New(ErrChecksumMismatch, "checksums.txt must not contain UTF-8 BOM")
	}
	if bytes.IndexByte(data, '\r') >= 0 {
		return nil, errcode.New(ErrChecksumMismatch, "checksums.txt must use LF line endings only")
	}
	if data[len(data)-1] != '\n' {
		return nil, errcode.New(ErrChecksumMismatch, "checksums.txt must end with LF")
	}
	lines := strings.Split(string(data[:len(data)-1]), "\n")
	out := make(map[string]string, len(lines))
	prevName := ""
	for i, line := range lines {
		if len(line) <= 66 || line[64:66] != "  " {
			return nil, errcode.New(ErrChecksumMismatch, fmt.Sprintf("malformed checksums.txt line %d", i+1))
		}
		sum := line[:64]
		name := line[66:]
		if !config.IsLowerHexLen(sum, 64) {
			return nil, errcode.New(ErrChecksumMismatch, fmt.Sprintf("invalid hex digest on checksums.txt line %d", i+1))
		}
		if name == "" || name[0] == ' ' || name[0] == '*' {
			return nil, errcode.New(ErrChecksumMismatch, fmt.Sprintf("invalid asset name %q on checksums.txt line %d", name, i+1))
		}
		if err := ValidateSafePathSegment(name); err != nil {
			return nil, errcode.New(ErrChecksumMismatch, fmt.Sprintf("unsafe asset name %q on checksums.txt line %d", name, i+1))
		}
		if prevName != "" && name <= prevName {
			return nil, errcode.New(ErrChecksumMismatch, fmt.Sprintf("checksums.txt entries must be strictly ascending and unique (line %d: %q after %q)", i+1, name, prevName))
		}
		prevName = name
		out[name] = sum
	}
	return out, nil
}

// VerifyChecksumsDigest verifies Level 1 SHA-256 of checksums.txt and parses its entries.
func VerifyChecksumsDigest(raw []byte, wantSHA256 string) (map[string]string, error) {
	got := SHA256Bytes(raw)
	if got != wantSHA256 {
		return nil, errcode.New(ErrChecksumMismatch, fmt.Sprintf("Level 1 checksums.txt sha256 mismatch: got %s, want %s", got, wantSHA256))
	}
	return ParseChecksums(raw)
}

// BinaryExpectation defines strict Go buildinfo and native static-header invariants for InspectBinaryFormat.
type BinaryExpectation struct {
	Target          Target
	AllowMissingVCS bool   // zero value false enforces non-empty 40-hex vcs.revision
	WantPkgPath     string // optional: when non-empty, info.Path must match
	WantModulePath  string // optional: when non-empty, info.Main.Path must match
	WantRevision    string // optional: when non-empty, vcs.revision must match
	RequireCleanVCS bool   // when true, vcs.modified must equal "false"
}

// InspectBinaryFormat validates that path is a genuine CGO_ENABLED=0 Go static binary
// matching exp via both standard-library debug/buildinfo and native ELF/Mach-O/PE headers.
func InspectBinaryFormat(path string, exp BinaryExpectation) error {
	if err := exp.Target.Validate(); err != nil {
		return err
	}
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return errcode.Wrap(ErrBuildFailed, fmt.Sprintf("read Go buildinfo from %s", path), err)
	}
	settings := make(map[string]string, len(info.Settings))
	for _, s := range info.Settings {
		settings[s.Key] = s.Value
	}
	if settings["CGO_ENABLED"] != "0" {
		return errcode.New(ErrBuildFailed, fmt.Sprintf("binary %s has CGO_ENABLED=%q, want \"0\"", path, settings["CGO_ENABLED"]))
	}
	if settings["GOOS"] != exp.Target.GOOS || settings["GOARCH"] != exp.Target.GOARCH {
		return errcode.New(ErrBuildFailed, fmt.Sprintf("binary %s build target %s/%s != expected %s/%s", path, settings["GOOS"], settings["GOARCH"], exp.Target.GOOS, exp.Target.GOARCH))
	}
	vcsRev := settings["vcs.revision"]
	if !exp.AllowMissingVCS && !config.IsLowerHexLen(vcsRev, 40) {
		return errcode.New(ErrBuildFailed, fmt.Sprintf("binary %s missing valid 40-hex vcs.revision (got %q; build from a clean Git checkout)", path, vcsRev))
	}
	if exp.WantPkgPath != "" && info.Path != exp.WantPkgPath {
		return errcode.New(ErrBuildFailed, fmt.Sprintf("binary %s package path %q != expected %q", path, info.Path, exp.WantPkgPath))
	}
	if exp.WantModulePath != "" && info.Main.Path != exp.WantModulePath {
		return errcode.New(ErrBuildFailed, fmt.Sprintf("binary %s module path %q != expected %q", path, info.Main.Path, exp.WantModulePath))
	}
	if exp.WantRevision != "" && vcsRev != exp.WantRevision {
		return errcode.New(ErrBuildFailed, fmt.Sprintf("binary %s vcs.revision %q != expected %q", path, vcsRev, exp.WantRevision))
	}
	if exp.RequireCleanVCS && settings["vcs.modified"] != "false" {
		return errcode.New(ErrBuildFailed, fmt.Sprintf("binary %s vcs.modified=%q, want \"false\"", path, settings["vcs.modified"]))
	}
	return inspectNativeHeader(path, exp.Target)
}

func inspectNativeHeader(path string, target Target) error {
	switch target.GOOS {
	case "linux":
		f, err := elf.Open(path)
		if err != nil {
			return errcode.Wrap(ErrBuildFailed, fmt.Sprintf("open ELF header for %s", path), err)
		}
		defer f.Close()
		if f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN {
			return errcode.New(ErrBuildFailed, fmt.Sprintf("ELF %s has unexpected type %v", path, f.Type))
		}
		wantMachine := elf.EM_X86_64
		if target.GOARCH == "arm64" {
			wantMachine = elf.EM_AARCH64
		}
		if f.Machine != wantMachine {
			return errcode.New(ErrBuildFailed, fmt.Sprintf("ELF %s machine %v != expected %v", path, f.Machine, wantMachine))
		}
		for _, prog := range f.Progs {
			if prog.Type == elf.PT_INTERP {
				return errcode.New(ErrBuildFailed, fmt.Sprintf("ELF %s contains forbidden dynamic linker segment PT_INTERP", path))
			}
		}
		return nil

	case "darwin":
		f, err := macho.Open(path)
		if err != nil {
			return errcode.Wrap(ErrBuildFailed, fmt.Sprintf("open Mach-O header for %s", path), err)
		}
		defer f.Close()
		wantCPU := macho.CpuAmd64
		if target.GOARCH == "arm64" {
			wantCPU = macho.CpuArm64
		}
		if f.Cpu != wantCPU {
			return errcode.New(ErrBuildFailed, fmt.Sprintf("Mach-O %s CPU %v != expected %v", path, f.Cpu, wantCPU))
		}
		return nil

	case "windows":
		f, err := pe.Open(path)
		if err != nil {
			return errcode.Wrap(ErrBuildFailed, fmt.Sprintf("open PE header for %s", path), err)
		}
		defer f.Close()
		wantMachine := uint16(pe.IMAGE_FILE_MACHINE_AMD64)
		if target.GOARCH == "arm64" {
			wantMachine = uint16(pe.IMAGE_FILE_MACHINE_ARM64)
		}
		if f.Machine != wantMachine {
			return errcode.New(ErrBuildFailed, fmt.Sprintf("PE %s machine 0x%x != expected 0x%x", path, f.Machine, wantMachine))
		}
		return nil

	default:
		return errcode.New(ErrUnsupportedPlatform, fmt.Sprintf("unsupported platform %s/%s", target.GOOS, target.GOARCH))
	}
}
