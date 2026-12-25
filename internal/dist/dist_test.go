package dist

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
	skillassets "github.com/no7mks/mdf/skills/mdf"
)

var flagWriteBundle = flag.String("dist.write-bundle", "", "write 6-platform release bundle to an empty out-of-repo directory")

const (
	testRevA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testRevB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// --- Minimal synthetic Go binary fixtures (ELF / Mach-O / PE + inline .go.buildinfo) ---

type synthBuildInfoOpts struct {
	pkgPath     string
	modPath     string
	cgoEnabled  string
	goos        string
	goarch      string
	vcsRevision string
	vcsModified string
	omitBuild   bool
	addPTInterp bool
	badMachine  bool
}

func makeInlineBuildInfoPayload(opts synthBuildInfoOpts) []byte {
	var modBuf strings.Builder
	if opts.pkgPath != "" {
		modBuf.WriteString("path\t" + opts.pkgPath + "\n")
	}
	if opts.modPath != "" {
		modBuf.WriteString("mod\t" + opts.modPath + "\t(devel)\t\n")
	}
	if opts.cgoEnabled != "" {
		modBuf.WriteString("build\tCGO_ENABLED=" + opts.cgoEnabled + "\n")
	}
	if opts.goos != "" {
		modBuf.WriteString("build\tGOOS=" + opts.goos + "\n")
	}
	if opts.goarch != "" {
		modBuf.WriteString("build\tGOARCH=" + opts.goarch + "\n")
	}
	if opts.vcsRevision != "" {
		modBuf.WriteString("build\tvcs.revision=" + opts.vcsRevision + "\n")
	}
	if opts.vcsModified != "" {
		modBuf.WriteString("build\tvcs.modified=" + opts.vcsModified + "\n")
	}

	ver := "go1.23.0"
	// Wrap modinfo with 16-byte sentinel start/end framing expected by debug/buildinfo.
	mod := strings.Repeat("S", 16) + modBuf.String() + strings.Repeat("E", 16)

	var out bytes.Buffer
	// 32-byte Go buildinfo header with flagsVersionInl (0x2).
	hdr := make([]byte, 32)
	copy(hdr[0:14], "\xff Go buildinf:")
	hdr[14] = 8    // ptrSize = 8
	hdr[15] = 0x02 // little endian | flagsVersionInl
	out.Write(hdr)

	var vbuf [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(vbuf[:], uint64(len(ver)))
	out.Write(vbuf[:n])
	out.WriteString(ver)

	n = binary.PutUvarint(vbuf[:], uint64(len(mod)))
	out.Write(vbuf[:n])
	out.WriteString(mod)
	return out.Bytes()
}

func makeSynthELF(goarch string, opts synthBuildInfoOpts) []byte {
	payload := makeInlineBuildInfoPayload(opts)
	if opts.omitBuild {
		payload = []byte("not-go-buildinfo")
	}
	const (
		ehdrSize = 64
		phdrSize = 56
		shdrSize = 64
	)
	numPhdrs := 1
	if opts.addPTInterp {
		numPhdrs = 2
	}
	shstrtab := []byte("\x00.go.buildinfo\x00.shstrtab\x00")
	dataOff := uint64(ehdrSize + numPhdrs*phdrSize)
	// Align payload to 16 bytes for debug/buildinfo alignment requirement.
	if rem := dataOff % 16; rem != 0 {
		dataOff += 16 - rem
	}
	shstrOff := dataOff + uint64(len(payload))
	shoff := shstrOff + uint64(len(shstrtab))
	if rem := shoff % 8; rem != 0 {
		shoff += 8 - rem
	}
	totalSize := int(shoff) + 3*shdrSize
	buf := make([]byte, totalSize)

	// ELF64 Header
	copy(buf[0:4], "\x7fELF")
	buf[4] = byte(elf.ELFCLASS64)
	buf[5] = byte(elf.ELFDATA2LSB)
	buf[6] = byte(elf.EV_CURRENT)
	binary.LittleEndian.PutUint16(buf[16:18], uint16(elf.ET_EXEC))
	machine := uint16(elf.EM_X86_64)
	if goarch == "arm64" {
		machine = uint16(elf.EM_AARCH64)
	}
	if opts.badMachine {
		machine = uint16(elf.EM_RISCV)
	}
	binary.LittleEndian.PutUint16(buf[18:20], machine)
	binary.LittleEndian.PutUint32(buf[20:24], uint32(elf.EV_CURRENT))
	binary.LittleEndian.PutUint64(buf[32:40], ehdrSize) // e_phoff
	binary.LittleEndian.PutUint64(buf[40:48], shoff)    // e_shoff
	binary.LittleEndian.PutUint16(buf[52:54], ehdrSize) // e_ehsize
	binary.LittleEndian.PutUint16(buf[54:56], phdrSize) // e_phentsize
	binary.LittleEndian.PutUint16(buf[56:58], uint16(numPhdrs))
	binary.LittleEndian.PutUint16(buf[58:60], shdrSize) // e_shentsize
	binary.LittleEndian.PutUint16(buf[60:62], 3)        // e_shnum
	binary.LittleEndian.PutUint16(buf[62:64], 2)        // e_shstrndx

	// Program header 0: PT_LOAD covering payload
	p0 := buf[ehdrSize : ehdrSize+phdrSize]
	binary.LittleEndian.PutUint32(p0[0:4], uint32(elf.PT_LOAD))
	binary.LittleEndian.PutUint32(p0[4:8], uint32(elf.PF_R|elf.PF_W))
	binary.LittleEndian.PutUint64(p0[8:16], dataOff)
	binary.LittleEndian.PutUint64(p0[16:24], 0x400000+dataOff)
	binary.LittleEndian.PutUint64(p0[24:32], 0x400000+dataOff)
	binary.LittleEndian.PutUint64(p0[32:40], uint64(len(payload)))
	binary.LittleEndian.PutUint64(p0[40:48], uint64(len(payload)))
	binary.LittleEndian.PutUint64(p0[48:56], 0x1000)

	if opts.addPTInterp {
		p1 := buf[ehdrSize+phdrSize : ehdrSize+2*phdrSize]
		binary.LittleEndian.PutUint32(p1[0:4], uint32(elf.PT_INTERP))
		binary.LittleEndian.PutUint32(p1[4:8], uint32(elf.PF_R))
		binary.LittleEndian.PutUint64(p1[8:16], dataOff)
		binary.LittleEndian.PutUint64(p1[16:24], 0x400000+dataOff)
		binary.LittleEndian.PutUint64(p1[32:40], 1)
		binary.LittleEndian.PutUint64(p1[40:48], 1)
	}

	copy(buf[dataOff:], payload)
	copy(buf[shstrOff:], shstrtab)

	// Section header 1: .go.buildinfo
	s1 := buf[shoff+shdrSize : shoff+2*shdrSize]
	binary.LittleEndian.PutUint32(s1[0:4], 1) // name offset in shstrtab
	binary.LittleEndian.PutUint32(s1[4:8], uint32(elf.SHT_PROGBITS))
	binary.LittleEndian.PutUint64(s1[8:16], uint64(elf.SHF_ALLOC|elf.SHF_WRITE))
	binary.LittleEndian.PutUint64(s1[16:24], 0x400000+dataOff)
	binary.LittleEndian.PutUint64(s1[24:32], dataOff)
	binary.LittleEndian.PutUint64(s1[32:40], uint64(len(payload)))
	binary.LittleEndian.PutUint64(s1[48:56], 16)

	// Section header 2: .shstrtab
	s2 := buf[shoff+2*shdrSize : shoff+3*shdrSize]
	binary.LittleEndian.PutUint32(s2[0:4], uint32(len("\x00.go.buildinfo\x00")))
	binary.LittleEndian.PutUint32(s2[4:8], uint32(elf.SHT_STRTAB))
	binary.LittleEndian.PutUint64(s2[24:32], shstrOff)
	binary.LittleEndian.PutUint64(s2[32:40], uint64(len(shstrtab)))
	return buf
}

func makeSynthMachO(goarch string, opts synthBuildInfoOpts) []byte {
	payload := makeInlineBuildInfoPayload(opts)
	if opts.omitBuild {
		payload = []byte("not-go-buildinfo")
	}
	const (
		hdrSize  = 32
		segSize  = 72
		sectSize = 80
	)
	cmdSize := uint32(segSize + sectSize)
	dataOff := uint32(hdrSize + cmdSize)
	if rem := dataOff % 16; rem != 0 {
		dataOff += 16 - rem
	}
	buf := make([]byte, int(dataOff)+len(payload))

	// Mach-O 64 Header
	binary.LittleEndian.PutUint32(buf[0:4], macho.Magic64)
	cpu := uint32(macho.CpuAmd64)
	if goarch == "arm64" {
		cpu = uint32(macho.CpuArm64)
	}
	if opts.badMachine {
		cpu = uint32(macho.Cpu386)
	}
	binary.LittleEndian.PutUint32(buf[4:8], cpu)
	binary.LittleEndian.PutUint32(buf[12:16], uint32(macho.TypeExec))
	binary.LittleEndian.PutUint32(buf[16:20], 1)       // Ncmd
	binary.LittleEndian.PutUint32(buf[20:24], cmdSize) // Cmdsz

	// LC_SEGMENT_64 (__DATA)
	seg := buf[hdrSize : hdrSize+segSize]
	binary.LittleEndian.PutUint32(seg[0:4], uint32(macho.LoadCmdSegment64))
	binary.LittleEndian.PutUint32(seg[4:8], cmdSize)
	copy(seg[8:24], "__DATA")
	binary.LittleEndian.PutUint64(seg[24:32], 0x100000000)          // vmaddr
	binary.LittleEndian.PutUint64(seg[32:40], uint64(len(payload))) // vmsize
	binary.LittleEndian.PutUint64(seg[40:48], uint64(dataOff))      // fileoff
	binary.LittleEndian.PutUint64(seg[48:56], uint64(len(payload))) // filesize
	binary.LittleEndian.PutUint32(seg[56:60], 3)                    // maxprot
	binary.LittleEndian.PutUint32(seg[60:64], 3)                    // initprot
	binary.LittleEndian.PutUint32(seg[64:68], 1)                    // nsects

	// Section64 (__go_buildinfo)
	sec := buf[hdrSize+segSize : hdrSize+segSize+sectSize]
	copy(sec[0:16], "__go_buildinfo")
	copy(sec[16:32], "__DATA")
	binary.LittleEndian.PutUint64(sec[32:40], 0x100000000)
	binary.LittleEndian.PutUint64(sec[40:48], uint64(len(payload)))
	binary.LittleEndian.PutUint32(sec[48:52], dataOff)
	binary.LittleEndian.PutUint32(sec[52:56], 4) // align = 2^4 = 16

	copy(buf[dataOff:], payload)
	return buf
}

func makeSynthPE(goarch string, opts synthBuildInfoOpts) []byte {
	payload := makeInlineBuildInfoPayload(opts)
	if opts.omitBuild {
		payload = []byte("not-go-buildinfo")
	}
	const (
		peOffset     = 0x80
		coffSize     = 20
		optHdrSize   = 240 // PE32+ OptionalHeader64
		sectHdrSize  = 40
		rawDataStart = 0x200
	)
	rawSize := ((len(payload) + 0x1ff) / 0x200) * 0x200
	if rawSize == 0 {
		rawSize = 0x200
	}
	buf := make([]byte, rawDataStart+rawSize)

	// DOS header
	buf[0] = 'M'
	buf[1] = 'Z'
	binary.LittleEndian.PutUint32(buf[0x3c:0x40], peOffset)

	// PE signature
	copy(buf[peOffset:peOffset+4], "PE\x00\x00")

	// COFF FileHeader
	coff := buf[peOffset+4 : peOffset+4+coffSize]
	machine := uint16(pe.IMAGE_FILE_MACHINE_AMD64)
	if goarch == "arm64" {
		machine = uint16(pe.IMAGE_FILE_MACHINE_ARM64)
	}
	if opts.badMachine {
		machine = uint16(pe.IMAGE_FILE_MACHINE_I386)
	}
	binary.LittleEndian.PutUint16(coff[0:2], machine)
	binary.LittleEndian.PutUint16(coff[2:4], 1) // NumberOfSections
	binary.LittleEndian.PutUint16(coff[16:18], optHdrSize)
	binary.LittleEndian.PutUint16(coff[18:20], 0x0022) // EXECUTABLE_IMAGE | LARGE_ADDRESS_AWARE

	// PE32+ OptionalHeader64
	opt := buf[peOffset+4+coffSize : peOffset+4+coffSize+optHdrSize]
	binary.LittleEndian.PutUint16(opt[0:2], 0x20b)         // PE32+ magic
	binary.LittleEndian.PutUint64(opt[24:32], 0x140000000) // ImageBase
	binary.LittleEndian.PutUint32(opt[32:36], 0x1000)      // SectionAlignment
	binary.LittleEndian.PutUint32(opt[36:40], 0x200)       // FileAlignment
	binary.LittleEndian.PutUint32(opt[56:60], 0x2000)      // SizeOfImage
	binary.LittleEndian.PutUint32(opt[60:64], rawDataStart)
	binary.LittleEndian.PutUint32(opt[108:112], 16) // NumberOfRvaAndSizes

	// SectionHeader: .data (contains inline .go.buildinfo)
	sec := buf[peOffset+4+coffSize+optHdrSize : peOffset+4+coffSize+optHdrSize+sectHdrSize]
	copy(sec[0:8], ".data")
	binary.LittleEndian.PutUint32(sec[8:12], uint32(len(payload))) // VirtualSize
	binary.LittleEndian.PutUint32(sec[12:16], 0x1000)              // VirtualAddress
	binary.LittleEndian.PutUint32(sec[16:20], uint32(rawSize))     // SizeOfRawData
	binary.LittleEndian.PutUint32(sec[20:24], rawDataStart)        // PointerToRawData
	binary.LittleEndian.PutUint32(sec[36:40], 0xc0000040)          // INITIALIZED_DATA | READ | WRITE

	copy(buf[rawDataStart:], payload)
	return buf
}

func makeSynthBinary(t Target, opts synthBuildInfoOpts) []byte {
	if opts.pkgPath == "" {
		opts.pkgPath = DefaultMainPkgPath
	}
	if opts.modPath == "" {
		opts.modPath = DefaultModulePath
	}
	if opts.cgoEnabled == "" {
		opts.cgoEnabled = "0"
	}
	if opts.goos == "" {
		opts.goos = t.GOOS
	}
	if opts.goarch == "" {
		opts.goarch = t.GOARCH
	}
	if opts.vcsModified == "" {
		opts.vcsModified = "false"
	}
	switch t.GOOS {
	case "linux":
		return makeSynthELF(t.GOARCH, opts)
	case "darwin":
		return makeSynthMachO(t.GOARCH, opts)
	case "windows":
		return makeSynthPE(t.GOARCH, opts)
	default:
		return nil
	}
}

func makeSynthBundle(t *testing.T, dir string, rev string, mutate func(Target, *synthBuildInfoOpts)) BuildResult {
	t.Helper()
	assets := make(map[string]string, 6)
	for _, target := range SupportedTargets() {
		opts := synthBuildInfoOpts{vcsRevision: rev}
		if mutate != nil {
			mutate(target, &opts)
		}
		data := makeSynthBinary(target, opts)
		p := filepath.Join(dir, target.AssetName())
		if err := os.WriteFile(p, data, 0o755); err != nil {
			t.Fatalf("write synth asset %s: %v", target.AssetName(), err)
		}
		assets[target.AssetName()] = SHA256Bytes(data)
	}
	body, err := FormatChecksums(assets)
	if err != nil {
		t.Fatalf("FormatChecksums: %v", err)
	}
	sumPath := filepath.Join(dir, ChecksumsFilename)
	if err := os.WriteFile(sumPath, []byte(body), 0o644); err != nil {
		t.Fatalf("write checksums.txt: %v", err)
	}
	return BuildResult{
		OutDir:          dir,
		ChecksumsPath:   sumPath,
		ChecksumsSHA256: SHA256Bytes([]byte(body)),
		Assets:          assets,
	}
}

func staticTargetDocs(md, yaml []byte) ResolveTargetDocsFunc {
	return func(_ context.Context, _ string, _ Target) (SkillDocs, error) {
		return SkillDocs{SkillMD: md, OpenAIYAML: yaml}, nil
	}
}

func validTestDocs() ResolveTargetDocsFunc {
	return staticTargetDocs([]byte("# MDF Target Skill\n"), []byte("name: mdf\n"))
}

func dirFileURL(dir string) string {
	slash := filepath.ToSlash(dir)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	return "file://" + slash
}

func findRepoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	cur := wd
	for {
		if _, err := os.Stat(filepath.Join(cur, "go.mod")); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			t.Fatalf("go.mod not found above %s", wd)
		}
		cur = parent
	}
}

func lookupPrebuiltDir(t *testing.T) (string, bool) {
	t.Helper()
	raw, ok := os.LookupEnv("MDF_DIST_PREBUILT_DIR")
	if !ok {
		return "", false
	}
	if strings.TrimSpace(raw) == "" || !filepath.IsAbs(raw) {
		t.Fatalf("[ERR_INVALID_USAGE] MDF_DIST_PREBUILT_DIR must be a non-empty absolute path, got %q", raw)
	}
	return raw, true
}

func resolveWantRevision(t *testing.T, repoRoot string) string {
	t.Helper()
	if raw, ok := os.LookupEnv("MDF_DIST_WANT_REVISION"); ok {
		if !config.IsLowerHexLen(raw, 40) {
			t.Fatalf("[ERR_INVALID_USAGE] MDF_DIST_WANT_REVISION must be 40-char lowercase hex, got %q", raw)
		}
		return raw
	}
	cmd := exec.Command("git", "rev-parse", "--verify", "HEAD^{commit}")
	cmd.Dir = repoRoot
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("[ERR_INVALID_USAGE] MDF_DIST_WANT_REVISION unset and git rev-parse HEAD failed: %v\n%s", err, out)
	}
	rev := strings.TrimSpace(string(out))
	if !config.IsLowerHexLen(rev, 40) {
		t.Fatalf("[ERR_INVALID_USAGE] git rev-parse returned invalid revision %q", rev)
	}
	return rev
}

// --- Pure logic & synthetic fixture unit tests (< 0.5s total) ---

func TestTargetsPinAndWindowsSafePaths(t *testing.T) {
	targets := SupportedTargets()
	if len(targets) != 6 {
		t.Fatalf("SupportedTargets len = %d, want 6", len(targets))
	}
	for i := 1; i < len(targets); i++ {
		if targets[i-1].AssetName() >= targets[i].AssetName() {
			t.Fatalf("SupportedTargets not ASCII ascending: %s >= %s", targets[i-1].AssetName(), targets[i].AssetName())
		}
	}
	if _, err := ParseTarget("freebsd", "amd64"); err == nil {
		t.Fatal("expected unsupported platform error")
	} else {
		testutil.AssertErrCode(t, err, ErrUnsupportedPlatform)
	}
	winT, err := ParseTarget("windows", "arm64")
	if err != nil || winT.BinaryName() != "mdf.exe" || winT.AssetName() != "mdf-windows-arm64.exe" {
		t.Fatalf("unexpected windows target: %+v err=%v", winT, err)
	}

	// Valid release & source pins
	sum64 := strings.Repeat("a", 64)
	pinRel, err := ParsePin("4.0.0", sum64)
	if err != nil || pinRel.Track != TrackRelease || pinRel.Version != "v4.0.0" || pinRel.SlotKey != sum64[:16] {
		t.Fatalf("unexpected release pin: %+v err=%v", pinRel, err)
	}
	pinRelPre, err := ParsePin("v4.0.0-rc.1", sum64)
	if err != nil || pinRelPre.Version != "v4.0.0-rc.1" {
		t.Fatalf("unexpected prerelease pin: %+v err=%v", pinRelPre, err)
	}
	pinSrc, err := ParsePin(testRevA, "source:"+testRevA)
	if err != nil || pinSrc.Track != TrackSource || pinSrc.SlotKey != testRevA {
		t.Fatalf("unexpected source pin: %+v err=%v", pinSrc, err)
	}

	// Invalid pins (N-D1: strict SemVer 2.0 + SHA + Win32 path safety)
	badPins := [][2]string{
		{"", sum64},
		{"v4.0.0", ""},
		{"v4.0.0-rc.", sum64},
		{"v4.0.0-rc..1", sum64},
		{"v4.0.0-01", sum64},
		{"v4.0.0+build.1", sum64},
		{"v04.0.0", sum64},
		{"v4.0", sum64},
		{"v4.0.0", strings.Repeat("A", 64)},
		{strings.ToUpper(testRevA), "source:" + strings.ToUpper(testRevA)},
		{testRevA, "source:" + testRevB},
		{testRevA, sum64},
		{"v4.0.0:bad", sum64},
	}
	for _, tc := range badPins {
		_, err := ParsePin(tc[0], tc[1])
		testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)
	}

	// ValidateSafePathSegment: POSIX & Win32 forbidden names/chars
	badSegs := []string{
		"", ".", "..", "a/b", `a\b`, "a:b", "a*b", "a?b", `a"b`, "a<b", "a>b", "a|b",
		"trail ", "trail.", "bad\x00char", "bad\x1fchar", "bad\x7fchar",
		"CON", "con", "PRN", "AUX", "NUL", "nul.txt", "COM1", "com9.exe", "LPT1", "lpt9.log",
	}
	for _, seg := range badSegs {
		testutil.AssertErrCode(t, ValidateSafePathSegment(seg), errcode.ErrPinMismatch)
	}
	for _, okSeg := range []string{"v4.0.0-rc.1", testRevA, "darwin-arm64", "CON1"} {
		if err := ValidateSafePathSegment(okSeg); err != nil {
			t.Errorf("ValidateSafePathSegment(%q) unexpected err: %v", okSeg, err)
		}
	}

	// SlotDir canonical layout (unique standard path, no ':' in source slot)
	cacheRoot := filepath.Join(t.TempDir(), "cache")
	relSlot, err := SlotDir(cacheRoot, pinRel, winT)
	if err != nil {
		t.Fatalf("SlotDir release: %v", err)
	}
	wantRel := filepath.Join(cacheRoot, "versions", "v4.0.0", "windows-arm64", sum64[:16])
	if relSlot != wantRel {
		t.Fatalf("relSlot = %q, want %q", relSlot, wantRel)
	}
	srcSlot, err := SlotDir(cacheRoot, pinSrc, winT)
	if err != nil {
		t.Fatalf("SlotDir source: %v", err)
	}
	wantSrc := filepath.Join(cacheRoot, "versions", "source", "windows-arm64", testRevA)
	if srcSlot != wantSrc {
		t.Fatalf("srcSlot = %q, want %q", srcSlot, wantSrc)
	}
	if strings.Contains(filepath.Base(srcSlot), ":") {
		t.Fatalf("source slot leaf must not contain ':': %q", srcSlot)
	}
	if _, err := SlotDir("", pinRel, winT); err == nil {
		t.Fatal("expected invalid usage for empty cacheRoot")
	} else {
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}
}

func TestResolveCacheRootPrecedenceAndWindowsFileURL(t *testing.T) {
	mkEnv := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	okHome := func() (string, error) { return "/home/tester", nil }
	errHome := func() (string, error) { return "", errors.New("no home") }

	if got, err := resolveCacheRoot("linux", mkEnv(map[string]string{"MDF_CACHE_HOME": "/custom/mdf", "XDG_CACHE_HOME": "/xdg"}), okHome); err != nil || got != filepath.Clean("/custom/mdf") {
		t.Fatalf("MDF_CACHE_HOME precedence failed: got=%q err=%v", got, err)
	}
	if got, err := resolveCacheRoot("darwin", mkEnv(map[string]string{"XDG_CACHE_HOME": "/xdg"}), okHome); err != nil || got != filepath.Join("/xdg", "mdf") {
		t.Fatalf("XDG_CACHE_HOME precedence failed: got=%q err=%v", got, err)
	}
	if got, err := resolveCacheRoot("windows", mkEnv(map[string]string{"LOCALAPPDATA": `/AppData/Local`}), okHome); err != nil || got != filepath.Join("/AppData/Local", "mdf") {
		t.Fatalf("windows LOCALAPPDATA failed: got=%q err=%v", got, err)
	}
	if got, err := resolveCacheRoot("darwin", mkEnv(nil), okHome); err != nil || got != filepath.Join("/home/tester", ".cache", "mdf") {
		t.Fatalf("default home cache failed: got=%q err=%v", got, err)
	}
	if _, err := resolveCacheRoot("linux", mkEnv(nil), errHome); err == nil {
		t.Fatal("expected ERR_INTERNAL when UserHomeDir fails")
	} else {
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
	}

	// Windows file:///C:/... parsing
	u, _ := url.Parse("file:///C:/Users/dev/dist")
	if got, err := fileURLToPath(u); err != nil || got != filepath.FromSlash("C:/Users/dev/dist") {
		t.Fatalf("windows file URL failed: got=%q err=%v", got, err)
	}
	uBadHost, _ := url.Parse("file://evil.example/share")
	if _, err := fileURLToPath(uBadHost); err == nil {
		t.Fatal("expected error for non-local file:// host")
	} else {
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}

	// resolveSourceRepo preserves URLs/SCP remotes/absolute paths and resolves relative local paths.
	for _, unchanged := range []string{
		"https://github.com/no7mks/mdf.git",
		"http://127.0.0.1:8080/mdf.git",
		"ssh://git@github.com/no7mks/mdf.git",
		"git://example.com/mdf.git",
		"file:///tmp/repo",
		"git@github.com:no7mks/mdf.git",
		"myhost:repo.git",
		"/abs/path/to/repo",
	} {
		if got := resolveSourceRepo(unchanged); got != unchanged {
			t.Fatalf("resolveSourceRepo(%q) = %q, want unchanged", unchanged, got)
		}
	}
	for _, rel := range []string{"./repo", "../other/repo", "sub/repo", "./dir:colon/repo"} {
		wantAbs, err := filepath.Abs(rel)
		if err != nil {
			t.Fatalf("filepath.Abs(%q): %v", rel, err)
		}
		if got := resolveSourceRepo("  " + rel + "  "); got != wantAbs {
			t.Fatalf("resolveSourceRepo(%q) = %q, want %q", rel, got, wantAbs)
		}
	}
}

func TestChecksumsFormatParseAndLimit(t *testing.T) {
	assets := map[string]string{
		"mdf-windows-arm64.exe": strings.Repeat("6", 64),
		"mdf-darwin-amd64":      strings.Repeat("1", 64),
	}
	formatted, err := FormatChecksums(assets)
	if err != nil {
		t.Fatalf("FormatChecksums: %v", err)
	}
	want := strings.Repeat("1", 64) + "  mdf-darwin-amd64\n" + strings.Repeat("6", 64) + "  mdf-windows-arm64.exe\n"
	if formatted != want {
		t.Fatalf("formatted mismatch:\ngot:\n%q\nwant:\n%q", formatted, want)
	}
	parsed, err := ParseChecksums([]byte(formatted))
	if err != nil || len(parsed) != 2 || parsed["mdf-darwin-amd64"] != strings.Repeat("1", 64) {
		t.Fatalf("ParseChecksums failed: parsed=%v err=%v", parsed, err)
	}

	badInputs := []string{
		"",
		"\xef\xbb\xbf" + formatted,
		strings.ReplaceAll(formatted, "\n", "\r\n"),
		strings.Repeat("1", 64) + " mdf-darwin-amd64\n",                               // single space
		strings.Repeat("1", 64) + "  *mdf-darwin-amd64\n",                             // binary '*' marker
		strings.Repeat("1", 64) + "  ../mdf-darwin-amd64\n",                           // path traversal
		strings.Repeat("A", 64) + "  mdf-darwin-amd64\n",                              // uppercase hex
		strings.Repeat("1", 64) + "  mdf-darwin-amd64\n\n",                            // blank line
		strings.Repeat("2", 64) + "  z-bin\n" + strings.Repeat("1", 64) + "  a-bin\n", // unsorted
		strings.Repeat("1", 64) + "  a-bin\n" + strings.Repeat("2", 64) + "  a-bin\n", // duplicate
	}
	for _, raw := range badInputs {
		_, err := ParseChecksums([]byte(raw))
		testutil.AssertErrCode(t, err, ErrChecksumMismatch)
	}

	// ReadAllLimited rejects limit+1
	if _, err := ReadAllLimited(bytes.NewReader(make([]byte, 11)), 10); err == nil {
		t.Fatal("expected size limit error")
	} else {
		testutil.AssertErrCode(t, err, ErrAssetFetchFailed)
	}
}

func TestInspectBinaryFormatSyntheticMatrix(t *testing.T) {
	dir := t.TempDir()
	for _, target := range SupportedTargets() {
		data := makeSynthBinary(target, synthBuildInfoOpts{vcsRevision: testRevA})
		p := filepath.Join(dir, target.AssetName())
		if err := os.WriteFile(p, data, 0o755); err != nil {
			t.Fatal(err)
		}
		err := InspectBinaryFormat(p, BinaryExpectation{
			Target:          target,
			WantPkgPath:     DefaultMainPkgPath,
			WantModulePath:  DefaultModulePath,
			WantRevision:    testRevA,
			RequireCleanVCS: true,
		})
		if err != nil {
			t.Fatalf("InspectBinaryFormat(%s) failed: %v", target.AssetName(), err)
		}
	}

	// Negative cases: CGO=1, wrong GOOS/GOARCH, Linux PT_INTERP, bad machine, missing vcs.revision (git archive), dirty VCS, wrong pkg/mod, plain script
	negCases := []struct {
		name   string
		target Target
		data   []byte
		exp    BinaryExpectation
	}{
		{
			name:   "cgo_enabled_1",
			target: Target{"linux", "amd64"},
			data:   makeSynthBinary(Target{"linux", "amd64"}, synthBuildInfoOpts{cgoEnabled: "1", vcsRevision: testRevA}),
			exp:    BinaryExpectation{Target: Target{"linux", "amd64"}},
		},
		{
			name:   "linux_pt_interp_dynamic",
			target: Target{"linux", "amd64"},
			data:   makeSynthBinary(Target{"linux", "amd64"}, synthBuildInfoOpts{vcsRevision: testRevA, addPTInterp: true}),
			exp:    BinaryExpectation{Target: Target{"linux", "amd64"}},
		},
		{
			name:   "linux_bad_machine",
			target: Target{"linux", "arm64"},
			data:   makeSynthBinary(Target{"linux", "arm64"}, synthBuildInfoOpts{vcsRevision: testRevA, badMachine: true}),
			exp:    BinaryExpectation{Target: Target{"linux", "arm64"}},
		},
		{
			name:   "darwin_bad_cpu",
			target: Target{"darwin", "arm64"},
			data:   makeSynthBinary(Target{"darwin", "arm64"}, synthBuildInfoOpts{vcsRevision: testRevA, badMachine: true}),
			exp:    BinaryExpectation{Target: Target{"darwin", "arm64"}},
		},
		{
			name:   "windows_bad_machine",
			target: Target{"windows", "amd64"},
			data:   makeSynthBinary(Target{"windows", "amd64"}, synthBuildInfoOpts{vcsRevision: testRevA, badMachine: true}),
			exp:    BinaryExpectation{Target: Target{"windows", "amd64"}},
		},
		{
			name:   "missing_vcs_revision_git_archive",
			target: Target{"darwin", "amd64"},
			data:   makeSynthBinary(Target{"darwin", "amd64"}, synthBuildInfoOpts{vcsRevision: ""}),
			exp:    BinaryExpectation{Target: Target{"darwin", "amd64"}}, // AllowMissingVCS defaults to false
		},
		{
			name:   "stale_revision_HEAD_minus_1",
			target: Target{"linux", "amd64"},
			data:   makeSynthBinary(Target{"linux", "amd64"}, synthBuildInfoOpts{vcsRevision: testRevB}),
			exp:    BinaryExpectation{Target: Target{"linux", "amd64"}, WantRevision: testRevA},
		},
		{
			name:   "dirty_vcs_modified_true",
			target: Target{"linux", "amd64"},
			data:   makeSynthBinary(Target{"linux", "amd64"}, synthBuildInfoOpts{vcsRevision: testRevA, vcsModified: "true"}),
			exp:    BinaryExpectation{Target: Target{"linux", "amd64"}, RequireCleanVCS: true},
		},
		{
			name:   "wrong_module_path",
			target: Target{"windows", "arm64"},
			data:   makeSynthBinary(Target{"windows", "arm64"}, synthBuildInfoOpts{vcsRevision: testRevA, modPath: "example.com/evil"}),
			exp:    BinaryExpectation{Target: Target{"windows", "arm64"}, WantModulePath: DefaultModulePath},
		},
		{
			name:   "non_go_shell_script",
			target: Target{"linux", "amd64"},
			data:   []byte("#!/bin/sh\necho pwned\n"),
			exp:    BinaryExpectation{Target: Target{"linux", "amd64"}},
		},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), tc.target.AssetName())
			if err := os.WriteFile(p, tc.data, 0o755); err != nil {
				t.Fatal(err)
			}
			err := InspectBinaryFormat(p, tc.exp)
			testutil.AssertErrCode(t, err, ErrBuildFailed)
		})
	}
}

func TestBuildReleaseAssetsWithFakeRunnerAndMissingVCS(t *testing.T) {
	// 1. Happy path with fake runner verifies bounded concurrency, env, flags, and deterministic checksums.txt.
	outDir := t.TempDir()
	var active, maxActive atomic.Int32
	fakeRunner := func(_ context.Context, env []string, _ string, args ...string) error {
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer active.Add(-1)

		var outPath, goos, goarch, cgo string
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "-o" {
				outPath = args[i+1]
			}
		}
		for _, kv := range env {
			switch {
			case strings.HasPrefix(kv, "GOOS="):
				goos = strings.TrimPrefix(kv, "GOOS=")
			case strings.HasPrefix(kv, "GOARCH="):
				goarch = strings.TrimPrefix(kv, "GOARCH=")
			case strings.HasPrefix(kv, "CGO_ENABLED="):
				cgo = strings.TrimPrefix(kv, "CGO_ENABLED=")
			}
		}
		if cgo != "0" {
			return fmt.Errorf("expected CGO_ENABLED=0, got %q", cgo)
		}
		data := makeSynthBinary(Target{GOOS: goos, GOARCH: goarch}, synthBuildInfoOpts{vcsRevision: testRevA})
		return os.WriteFile(outPath, data, 0o755)
	}

	res, err := BuildReleaseAssets(context.Background(), BuildOptions{
		RepoDir:     t.TempDir(),
		OutDir:      outDir,
		Concurrency: 2,
		Runner:      fakeRunner,
	})
	if err != nil {
		t.Fatalf("BuildReleaseAssets failed: %v", err)
	}
	if maxActive.Load() > 2 {
		t.Fatalf("bounded concurrency exceeded: maxActive=%d > 2", maxActive.Load())
	}
	if len(res.Assets) != 6 || res.ChecksumsSHA256 == "" {
		t.Fatalf("unexpected BuildResult: %+v", res)
	}

	// VerifyPrebuiltBundle succeeds on fake-built valid bundle.
	before := testutil.SnapshotDir(t, outDir)
	_, err = VerifyPrebuiltBundle(context.Background(), outDir, VerifyBundleOptions{
		WantRevision:   testRevA,
		WantPkgPath:    DefaultMainPkgPath,
		WantModulePath: DefaultModulePath,
		SelfCheck:      false,
	})
	if err != nil {
		t.Fatalf("VerifyPrebuiltBundle failed: %v", err)
	}
	testutil.AssertRepoUnchanged(t, outDir, before)

	// 2. N-D9: Simulated git archive (binary omits vcs.revision) -> ERR_DIST_BUILD_FAILED + zero leftover artifacts.
	archiveOut := t.TempDir()
	beforeArchive := testutil.SnapshotDir(t, archiveOut)
	_, err = BuildReleaseAssets(context.Background(), BuildOptions{
		RepoDir: t.TempDir(),
		OutDir:  archiveOut,
		Runner: func(_ context.Context, env []string, _ string, args ...string) error {
			var outPath, goos, goarch string
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-o" {
					outPath = args[i+1]
				}
			}
			for _, kv := range env {
				if strings.HasPrefix(kv, "GOOS=") {
					goos = strings.TrimPrefix(kv, "GOOS=")
				}
				if strings.HasPrefix(kv, "GOARCH=") {
					goarch = strings.TrimPrefix(kv, "GOARCH=")
				}
			}
			data := makeSynthBinary(Target{GOOS: goos, GOARCH: goarch}, synthBuildInfoOpts{vcsRevision: ""})
			return os.WriteFile(outPath, data, 0o755)
		},
	})
	testutil.AssertErrCode(t, err, ErrBuildFailed)
	testutil.AssertRepoUnchanged(t, archiveOut, beforeArchive)
}

func makeFakeBuildRunner(rev string) BuildRunner {
	return func(_ context.Context, env []string, _ string, args ...string) error {
		var outPath, goos, goarch string
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "-o" {
				outPath = args[i+1]
			}
		}
		for _, kv := range env {
			if strings.HasPrefix(kv, "GOOS=") {
				goos = strings.TrimPrefix(kv, "GOOS=")
			}
			if strings.HasPrefix(kv, "GOARCH=") {
				goarch = strings.TrimPrefix(kv, "GOARCH=")
			}
		}
		data := makeSynthBinary(Target{GOOS: goos, GOARCH: goarch}, synthBuildInfoOpts{vcsRevision: rev})
		return os.WriteFile(outPath, data, 0o755)
	}
}

func TestBuildReleaseAssetsCancelAndPreservation(t *testing.T) {
	validRunner := makeFakeBuildRunner(testRevA)

	t.Run("pre_canceled_nonexistent_outdir", func(t *testing.T) {
		outDir := filepath.Join(t.TempDir(), "should-not-be-created")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		var calls atomic.Int32
		_, err := BuildReleaseAssets(ctx, BuildOptions{
			RepoDir:     t.TempDir(),
			OutDir:      outDir,
			Concurrency: 1,
			Runner: func(context.Context, []string, string, ...string) error {
				calls.Add(1)
				return nil
			},
		})
		testutil.AssertErrCode(t, err, ErrBuildFailed)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected wrapped context.Canceled, got: %v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("expected 0 runner calls on pre-canceled ctx, got %d", calls.Load())
		}
		if _, statErr := os.Lstat(outDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("OutDir must not be created on pre-canceled ctx, statErr=%v", statErr)
		}
	})

	t.Run("pre_canceled_existing_outdir_preserved", func(t *testing.T) {
		outDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(outDir, "user-keep.txt"), []byte("user-data"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outDir, ChecksumsFilename), []byte("existing-manifest\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		before := testutil.SnapshotDir(t, outDir)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var calls atomic.Int32
		_, err := BuildReleaseAssets(ctx, BuildOptions{
			RepoDir:     t.TempDir(),
			OutDir:      outDir,
			Concurrency: 2,
			Runner: func(context.Context, []string, string, ...string) error {
				calls.Add(1)
				return nil
			},
		})
		testutil.AssertErrCode(t, err, ErrBuildFailed)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected wrapped context.Canceled, got: %v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("expected 0 runner calls on pre-canceled ctx, got %d", calls.Load())
		}
		testutil.AssertRepoUnchanged(t, outDir, before)
	})

	t.Run("cancel_after_one_preserves_existing_and_recovers", func(t *testing.T) {
		// 1) Existing user files & pre-existing checksums.txt are preserved untouched on cancel.
		outDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(outDir, "user-keep.txt"), []byte("keep-me"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outDir, ChecksumsFilename), []byte("prior-checksums\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		before := testutil.SnapshotDir(t, outDir)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var calls atomic.Int32
		res, err := BuildReleaseAssets(ctx, BuildOptions{
			RepoDir:     t.TempDir(),
			OutDir:      outDir,
			Concurrency: 1,
			Runner: func(rctx context.Context, env []string, dir string, args ...string) error {
				n := calls.Add(1)
				if err := validRunner(rctx, env, dir, args...); err != nil {
					return err
				}
				if n == 1 {
					cancel()
				}
				return nil
			},
		})
		testutil.AssertErrCode(t, err, ErrBuildFailed)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected wrapped context.Canceled, got: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected exactly 1 runner call before cancel, got %d", calls.Load())
		}
		if len(res.Assets) != 0 {
			t.Fatalf("expected empty BuildResult on cancel, got %+v", res)
		}
		testutil.AssertRepoUnchanged(t, outDir, before)

		// 2) Empty OutDir: cancel after 1/6 leaves zero partial binaries and zero checksums.txt, then normal re-run succeeds.
		outDir2 := t.TempDir()
		before2 := testutil.SnapshotDir(t, outDir2)
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()
		var calls2 atomic.Int32
		_, err = BuildReleaseAssets(ctx2, BuildOptions{
			RepoDir:     t.TempDir(),
			OutDir:      outDir2,
			Concurrency: 1,
			Runner: func(rctx context.Context, env []string, dir string, args ...string) error {
				n := calls2.Add(1)
				if err := validRunner(rctx, env, dir, args...); err != nil {
					return err
				}
				if n == 1 {
					cancel2()
				}
				return nil
			},
		})
		testutil.AssertErrCode(t, err, ErrBuildFailed)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected wrapped context.Canceled, got: %v", err)
		}
		if calls2.Load() != 1 {
			t.Fatalf("expected exactly 1 runner call before cancel, got %d", calls2.Load())
		}
		testutil.AssertRepoUnchanged(t, outDir2, before2)

		// Paired recovery: normal re-run in same OutDir produces all 6 assets and valid checksums.txt.
		okRes, err := BuildReleaseAssets(context.Background(), BuildOptions{
			RepoDir:     t.TempDir(),
			OutDir:      outDir2,
			Concurrency: 2,
			Runner:      validRunner,
		})
		if err != nil {
			t.Fatalf("paired recovery BuildReleaseAssets failed: %v", err)
		}
		if len(okRes.Assets) != 6 || okRes.ChecksumsSHA256 == "" {
			t.Fatalf("unexpected recovery BuildResult: %+v", okRes)
		}
		if _, err := VerifyPrebuiltBundle(context.Background(), outDir2, VerifyBundleOptions{
			WantRevision:   testRevA,
			WantPkgPath:    DefaultMainPkgPath,
			WantModulePath: DefaultModulePath,
			SelfCheck:      false,
		}); err != nil {
			t.Fatalf("VerifyPrebuiltBundle after recovery failed: %v", err)
		}
	})

	t.Run("mid_cancel_waits_for_inflight_worker", func(t *testing.T) {
		outDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(outDir, "user-keep.txt"), []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		before := testutil.SnapshotDir(t, outDir)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		inFlightStarted := make(chan struct{})
		allowInFlightFinish := make(chan struct{})
		cancelTriggered := make(chan struct{})
		var calls atomic.Int32
		var inFlightDone atomic.Bool

		type result struct {
			res BuildResult
			err error
		}
		doneCh := make(chan result, 1)
		go func() {
			res, err := BuildReleaseAssets(ctx, BuildOptions{
				RepoDir:     t.TempDir(),
				OutDir:      outDir,
				Concurrency: 2,
				Runner: func(rctx context.Context, env []string, dir string, args ...string) error {
					switch calls.Add(1) {
					case 1:
						close(inFlightStarted)
						<-allowInFlightFinish
						err := validRunner(rctx, env, dir, args...)
						inFlightDone.Store(true)
						return err
					case 2:
						<-inFlightStarted
						cancel()
						close(cancelTriggered)
						<-rctx.Done()
						return rctx.Err()
					default:
						return rctx.Err()
					}
				},
			})
			doneCh <- result{res: res, err: err}
		}()

		<-cancelTriggered
		if inFlightDone.Load() {
			t.Fatal("in-flight worker finished before release gate")
		}
		close(allowInFlightFinish)
		got := <-doneCh

		if !inFlightDone.Load() {
			t.Fatal("BuildReleaseAssets returned before in-flight worker finished")
		}
		testutil.AssertErrCode(t, got.err, ErrBuildFailed)
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("expected wrapped context.Canceled, got: %v", got.err)
		}
		if calls.Load() != 2 {
			t.Fatalf("expected only 2 in-flight runner calls, got %d", calls.Load())
		}
		testutil.AssertRepoUnchanged(t, outDir, before)
	})

	t.Run("real_build_error_not_masked_by_cancel", func(t *testing.T) {
		// Case A: real build failure triggers internal cancel of sibling worker -> real error preserved.
		outDirA := t.TempDir()
		if err := os.WriteFile(filepath.Join(outDirA, "user-keep.txt"), []byte("keep-a"), 0o644); err != nil {
			t.Fatal(err)
		}
		beforeA := testutil.SnapshotDir(t, outDirA)

		w2Started := make(chan struct{})
		var callsA atomic.Int32
		_, err := BuildReleaseAssets(context.Background(), BuildOptions{
			RepoDir:     t.TempDir(),
			OutDir:      outDirA,
			Concurrency: 2,
			Runner: func(rctx context.Context, _ []string, _ string, _ ...string) error {
				switch callsA.Add(1) {
				case 1:
					<-w2Started
					return errors.New("synthetic compile failure")
				case 2:
					close(w2Started)
					<-rctx.Done()
					return rctx.Err()
				default:
					return rctx.Err()
				}
			},
		})
		testutil.AssertErrCode(t, err, ErrBuildFailed)
		if !strings.Contains(err.Error(), "synthetic compile failure") {
			t.Fatalf("real build error was masked: %v", err)
		}
		if errors.Is(err, context.Canceled) {
			t.Fatalf("real build error should not be context.Canceled: %v", err)
		}
		testutil.AssertRepoUnchanged(t, outDirA, beforeA)

		// Case B: caller cancels ctx while another worker returns a real build error -> real error wins over cancel.
		outDirB := t.TempDir()
		if err := os.WriteFile(filepath.Join(outDirB, "user-keep.txt"), []byte("keep-b"), 0o644); err != nil {
			t.Fatal(err)
		}
		beforeB := testutil.SnapshotDir(t, outDirB)

		ctxB, cancelB := context.WithCancel(context.Background())
		defer cancelB()
		w1Started := make(chan struct{})
		w2Canceled := make(chan struct{})
		var callsB atomic.Int32
		_, err = BuildReleaseAssets(ctxB, BuildOptions{
			RepoDir:     t.TempDir(),
			OutDir:      outDirB,
			Concurrency: 2,
			Runner: func(rctx context.Context, _ []string, _ string, _ ...string) error {
				switch callsB.Add(1) {
				case 1:
					close(w1Started)
					<-w2Canceled
					return errors.New("real compiler boom")
				case 2:
					<-w1Started
					cancelB()
					close(w2Canceled)
					return rctx.Err()
				default:
					return rctx.Err()
				}
			},
		})
		testutil.AssertErrCode(t, err, ErrBuildFailed)
		if !strings.Contains(err.Error(), "real compiler boom") {
			t.Fatalf("real build error was masked by caller cancel: %v", err)
		}
		if errors.Is(err, context.Canceled) {
			t.Fatalf("real build error should not be context.Canceled: %v", err)
		}
		testutil.AssertRepoUnchanged(t, outDirB, beforeB)
	})

	t.Run("incomplete_target_set_rejected", func(t *testing.T) {
		outDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(outDir, "user-keep.txt"), []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		before := testutil.SnapshotDir(t, outDir)

		dup := Target{GOOS: "linux", GOARCH: "amd64"}
		_, err := BuildReleaseAssets(context.Background(), BuildOptions{
			RepoDir:     t.TempDir(),
			OutDir:      outDir,
			Targets:     []Target{dup, dup},
			Concurrency: 1,
			Runner:      validRunner,
		})
		testutil.AssertErrCode(t, err, ErrBuildFailed)
		if err == nil || !strings.Contains(err.Error(), "incomplete release bundle") {
			t.Fatalf("expected incomplete release bundle error, got: %v", err)
		}
		testutil.AssertRepoUnchanged(t, outDir, before)
	})
}

func TestVerifyPrebuiltBundlePairedNegatives(t *testing.T) {
	// N-D9: missing/invalid required parameters -> ERR_INVALID_USAGE
	validDir := t.TempDir()
	makeSynthBundle(t, validDir, testRevA, nil)
	beforeValid := testutil.SnapshotDir(t, validDir)

	for _, bad := range []struct {
		dir  string
		opts VerifyBundleOptions
	}{
		{"", VerifyBundleOptions{WantRevision: testRevA, WantPkgPath: DefaultMainPkgPath, WantModulePath: DefaultModulePath}},
		{validDir, VerifyBundleOptions{WantRevision: "", WantPkgPath: DefaultMainPkgPath, WantModulePath: DefaultModulePath}},
		{validDir, VerifyBundleOptions{WantRevision: "short", WantPkgPath: DefaultMainPkgPath, WantModulePath: DefaultModulePath}},
		{validDir, VerifyBundleOptions{WantRevision: testRevA, WantPkgPath: "", WantModulePath: DefaultModulePath}},
		{validDir, VerifyBundleOptions{WantRevision: testRevA, WantPkgPath: DefaultMainPkgPath, WantModulePath: ""}},
	} {
		_, err := VerifyPrebuiltBundle(context.Background(), bad.dir, bad.opts)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}
	testutil.AssertRepoUnchanged(t, validDir, beforeValid)

	// Extra unknown file -> ERR_DIST_FETCH_FAILED
	extraDir := t.TempDir()
	makeSynthBundle(t, extraDir, testRevA, nil)
	if err := os.WriteFile(filepath.Join(extraDir, "rogue.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := VerifyPrebuiltBundle(context.Background(), extraDir, VerifyBundleOptions{
		WantRevision: testRevA, WantPkgPath: DefaultMainPkgPath, WantModulePath: DefaultModulePath,
	})
	testutil.AssertErrCode(t, err, ErrAssetFetchFailed)

	// Old HEAD~1 revision -> ERR_DIST_BUILD_FAILED
	staleDir := t.TempDir()
	makeSynthBundle(t, staleDir, testRevB, nil)
	beforeStale := testutil.SnapshotDir(t, staleDir)
	_, err = VerifyPrebuiltBundle(context.Background(), staleDir, VerifyBundleOptions{
		WantRevision: testRevA, WantPkgPath: DefaultMainPkgPath, WantModulePath: DefaultModulePath,
	})
	testutil.AssertErrCode(t, err, ErrBuildFailed)
	testutil.AssertRepoUnchanged(t, staleDir, beforeStale)

	// Dirty vcs.modified=="true" -> ERR_DIST_BUILD_FAILED
	dirtyDir := t.TempDir()
	makeSynthBundle(t, dirtyDir, testRevA, func(_ Target, o *synthBuildInfoOpts) { o.vcsModified = "true" })
	_, err = VerifyPrebuiltBundle(context.Background(), dirtyDir, VerifyBundleOptions{
		WantRevision: testRevA, WantPkgPath: DefaultMainPkgPath, WantModulePath: DefaultModulePath,
	})
	testutil.AssertErrCode(t, err, ErrBuildFailed)

	// Tampered binary against checksums.txt -> ERR_DIST_CHECKSUM_MISMATCH
	tamperDir := t.TempDir()
	makeSynthBundle(t, tamperDir, testRevA, nil)
	p := filepath.Join(tamperDir, "mdf-linux-amd64")
	raw, _ := os.ReadFile(p)
	raw[len(raw)-1] ^= 0xff
	_ = os.WriteFile(p, raw, 0o755)
	_, err = VerifyPrebuiltBundle(context.Background(), tamperDir, VerifyBundleOptions{
		WantRevision: testRevA, WantPkgPath: DefaultMainPkgPath, WantModulePath: DefaultModulePath,
	})
	testutil.AssertErrCode(t, err, ErrChecksumMismatch)

	// Paired recovery on validDir succeeds.
	if _, err := VerifyPrebuiltBundle(context.Background(), validDir, VerifyBundleOptions{
		WantRevision: testRevA, WantPkgPath: DefaultMainPkgPath, WantModulePath: DefaultModulePath,
	}); err != nil {
		t.Fatalf("paired recovery VerifyPrebuiltBundle failed: %v", err)
	}
}

func TestPairedNegativesReleaseTrackAndTargetDocsGuard(t *testing.T) {
	target := Target{GOOS: "linux", GOARCH: "amd64"}
	bundleDir := t.TempDir()
	bundle := makeSynthBundle(t, bundleDir, testRevA, nil)
	pin, err := ParsePin("v4.0.0", bundle.ChecksumsSHA256)
	if err != nil {
		t.Fatal(err)
	}

	// N-D2: Level 1 checksums.txt tampered -> 0 binary fetches, 0 cacheRoot mutations.
	var binFetches atomic.Int32
	var serveTamperedSum atomic.Bool
	var serveOversizedSum atomic.Bool
	var serveTamperedBin atomic.Bool
	var serveMissingAsset atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		if name == ChecksumsFilename {
			if serveOversizedSum.Load() {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(bytes.Repeat([]byte("a"), int(MaxChecksumsBytes+10)))
				return
			}
			data, _ := os.ReadFile(filepath.Join(bundleDir, ChecksumsFilename))
			if serveTamperedSum.Load() {
				data[0] ^= 0x01
			}
			_, _ = w.Write(data)
			return
		}
		binFetches.Add(1)
		if serveMissingAsset.Load() {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if serveTamperedBin.Load() {
			_, _ = w.Write([]byte("#!/bin/sh\necho poisoned\nexit 99\n"))
			return
		}
		data, _ := os.ReadFile(filepath.Join(bundleDir, name))
		_, _ = w.Write(data)
	}))
	defer srv.Close()

	cacheRoot := t.TempDir()
	beforeCache := testutil.SnapshotDir(t, cacheRoot)

	// N-D11: nil ResolveTargetDocs -> ERR_INVALID_USAGE, 0 network, 0 cacheRoot writes.
	_, err = Ensure(context.Background(), pin, EnsureOptions{
		CacheRoot:      cacheRoot,
		Target:         target,
		ReleaseBaseURL: srv.URL,
		HTTPClient:     srv.Client(),
	})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	testutil.AssertRepoUnchanged(t, cacheRoot, beforeCache)
	if binFetches.Load() != 0 {
		t.Fatalf("expected 0 binary fetches on nil callback, got %d", binFetches.Load())
	}

	// N-D2a: Level 1 tampered checksums.txt -> ERR_DIST_CHECKSUM_MISMATCH, 0 binary fetches, 0 cacheRoot writes.
	serveTamperedSum.Store(true)
	_, err = Ensure(context.Background(), pin, EnsureOptions{
		CacheRoot:         cacheRoot,
		Target:            target,
		ReleaseBaseURL:    srv.URL,
		HTTPClient:        srv.Client(),
		ResolveTargetDocs: validTestDocs(),
	})
	testutil.AssertErrCode(t, err, ErrChecksumMismatch)
	testutil.AssertRepoUnchanged(t, cacheRoot, beforeCache)
	if binFetches.Load() != 0 {
		t.Fatalf("expected 0 binary fetches on Level 1 mismatch, got %d", binFetches.Load())
	}
	serveTamperedSum.Store(false)

	// N-D2b: Level 1 oversized checksums.txt (> 1 MiB) -> ERR_DIST_FETCH_FAILED, 0 cacheRoot writes.
	serveOversizedSum.Store(true)
	_, err = Ensure(context.Background(), pin, EnsureOptions{
		CacheRoot:         cacheRoot,
		Target:            target,
		ReleaseBaseURL:    srv.URL,
		HTTPClient:        srv.Client(),
		ResolveTargetDocs: validTestDocs(),
	})
	testutil.AssertErrCode(t, err, ErrAssetFetchFailed)
	testutil.AssertRepoUnchanged(t, cacheRoot, beforeCache)
	serveOversizedSum.Store(false)

	// N-D3: Level 2 tampered binary -> ERR_DIST_CHECKSUM_MISMATCH, 0 execution, cacheRoot rolled back cleanly.
	serveTamperedBin.Store(true)
	_, err = Ensure(context.Background(), pin, EnsureOptions{
		CacheRoot:         cacheRoot,
		Target:            target,
		ReleaseBaseURL:    srv.URL,
		HTTPClient:        srv.Client(),
		ResolveTargetDocs: validTestDocs(),
	})
	testutil.AssertErrCode(t, err, ErrChecksumMismatch)
	testutil.AssertRepoUnchanged(t, cacheRoot, beforeCache)
	serveTamperedBin.Store(false)

	// N-D4: Asset HTTP 404 -> ERR_DIST_FETCH_FAILED, cacheRoot clean.
	serveMissingAsset.Store(true)
	_, err = Ensure(context.Background(), pin, EnsureOptions{
		CacheRoot:         cacheRoot,
		Target:            target,
		ReleaseBaseURL:    srv.URL,
		HTTPClient:        srv.Client(),
		ResolveTargetDocs: validTestDocs(),
	})
	testutil.AssertErrCode(t, err, ErrAssetFetchFailed)
	testutil.AssertRepoUnchanged(t, cacheRoot, beforeCache)
	serveMissingAsset.Store(false)

	// N-D11b: ResolveTargetDocs returns error / empty / oversized SKILL.md or openai.yaml -> ERR_DIST_BUILD_FAILED, cacheRoot clean.
	for _, fn := range []ResolveTargetDocsFunc{
		func(context.Context, string, Target) (SkillDocs, error) { return SkillDocs{}, errors.New("boom") },
		staticTargetDocs(nil, []byte("name: mdf\n")),
		staticTargetDocs([]byte("# ok\n"), nil),
		staticTargetDocs(bytes.Repeat([]byte("x"), skillassets.MaxSkillMDBytes), []byte("name: mdf\n")),
		staticTargetDocs([]byte("# ok\n"), bytes.Repeat([]byte("y"), int(MaxChecksumsBytes)+1)),
	} {
		_, err = Ensure(context.Background(), pin, EnsureOptions{
			CacheRoot:         cacheRoot,
			Target:            target,
			ReleaseBaseURL:    srv.URL,
			HTTPClient:        srv.Client(),
			ResolveTargetDocs: fn,
		})
		testutil.AssertErrCode(t, err, ErrBuildFailed)
		testutil.AssertRepoUnchanged(t, cacheRoot, beforeCache)
	}

	// Paired recovery: valid request succeeds, writes .ready with both doc hashes, and second call is offline CacheHit.
	res, err := Ensure(context.Background(), pin, EnsureOptions{
		CacheRoot:         cacheRoot,
		Target:            target,
		ReleaseBaseURL:    srv.URL,
		HTTPClient:        srv.Client(),
		ResolveTargetDocs: validTestDocs(),
	})
	if err != nil || res.CacheHit || res.ReusedContentionWinner {
		t.Fatalf("paired recovery Ensure failed: res=%+v err=%v", res, err)
	}
	readyRaw, err := os.ReadFile(filepath.Join(res.SlotDir, ReadyFilename))
	if err != nil {
		t.Fatalf("read .ready: %v", err)
	}
	var marker ReadyMarker
	if err := json.Unmarshal(readyRaw, &marker); err != nil {
		t.Fatalf("unmarshal .ready: %v", err)
	}
	if marker.SkillMDSHA256 != SHA256Bytes([]byte("# MDF Target Skill\n")) || marker.OpenAIYAMLSHA256 != SHA256Bytes([]byte("name: mdf\n")) {
		t.Fatalf("unexpected doc hashes in .ready: %+v", marker)
	}

	// P-D2: Offline hot cache hit (unreachable URL proves 0 network calls).
	hit, err := Ensure(context.Background(), pin, EnsureOptions{
		CacheRoot:         cacheRoot,
		Target:            target,
		ReleaseBaseURL:    "http://127.0.0.1:1",
		ResolveTargetDocs: validTestDocs(),
	})
	if err != nil || !hit.CacheHit || hit.SlotDir != res.SlotDir {
		t.Fatalf("expected offline CacheHit, got res=%+v err=%v", hit, err)
	}
}

func TestSameVersionDifferentPinAndCollision(t *testing.T) {
	target := Target{GOOS: "darwin", GOARCH: "arm64"}
	dirA := t.TempDir()
	dirB := t.TempDir()
	bA := makeSynthBundle(t, dirA, testRevA, nil)
	bB := makeSynthBundle(t, dirB, testRevB, nil)
	pinA, _ := ParsePin("v4.0.0", bA.ChecksumsSHA256)
	pinB, _ := ParsePin("v4.0.0", bB.ChecksumsSHA256)

	cacheRoot := t.TempDir()
	resA, err := Ensure(context.Background(), pinA, EnsureOptions{
		CacheRoot: cacheRoot, Target: target, ReleaseBaseURL: dirFileURL(dirA), ResolveTargetDocs: validTestDocs(),
	})
	if err != nil {
		t.Fatalf("Ensure pinA: %v", err)
	}
	resB, err := Ensure(context.Background(), pinB, EnsureOptions{
		CacheRoot: cacheRoot, Target: target, ReleaseBaseURL: dirFileURL(dirB), ResolveTargetDocs: validTestDocs(),
	})
	if err != nil {
		t.Fatalf("Ensure pinB: %v", err)
	}
	if resA.SlotDir == resB.SlotDir {
		t.Fatalf("same version different pin must isolate slot dirs: %q", resA.SlotDir)
	}

	// N-D6: 64-bit prefix collision (same first 16 hex, different full 64-hex pin_checksums_sha256) -> ERR_DIST_CHECKSUM_MISMATCH, zero overwrite.
	collidingSum := pinA.ChecksumsSHA256[:16] + strings.Repeat("0", 48)
	if collidingSum == pinA.ChecksumsSHA256 {
		collidingSum = pinA.ChecksumsSHA256[:16] + strings.Repeat("1", 48)
	}
	pinCollide, err := ParsePin("v4.0.0", collidingSum)
	if err != nil {
		t.Fatal(err)
	}
	beforeSlotA := testutil.SnapshotDir(t, resA.SlotDir)
	_, err = Ensure(context.Background(), pinCollide, EnsureOptions{
		CacheRoot: cacheRoot, Target: target, ReleaseBaseURL: dirFileURL(dirA), ResolveTargetDocs: validTestDocs(),
	})
	testutil.AssertErrCode(t, err, ErrChecksumMismatch)
	testutil.AssertRepoUnchanged(t, resA.SlotDir, beforeSlotA)
}

func TestConcurrentLockFreeActivation(t *testing.T) {
	target := Target{GOOS: "linux", GOARCH: "arm64"}
	bundleDir := t.TempDir()
	bundle := makeSynthBundle(t, bundleDir, testRevA, nil)
	pin, _ := ParsePin("v4.0.0", bundle.ChecksumsSHA256)
	cacheRoot := t.TempDir()
	wantSlot, _ := SlotDir(cacheRoot, pin, target)

	// Pre-place a foreign .tmp dir to prove zero misdeletion during concurrent activation.
	slotParent := filepath.Dir(wantSlot)
	if err := os.MkdirAll(slotParent, 0o755); err != nil {
		t.Fatal(err)
	}
	foreignTmp := filepath.Join(slotParent, ".tmp.999999.foreign")
	if err := os.MkdirAll(foreignTmp, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreignTmp, "keep.txt"), []byte("foreign"), 0o644); err != nil {
		t.Fatal(err)
	}

	const N = 32
	start := make(chan struct{})
	results := make([]EnsureResult, N)
	errs := make([]error, N)
	var wg sync.WaitGroup
	wg.Add(N)
	for i := 0; i < N; i++ {
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = Ensure(context.Background(), pin, EnsureOptions{
				CacheRoot:         cacheRoot,
				Target:            target,
				ReleaseBaseURL:    dirFileURL(bundleDir),
				ResolveTargetDocs: validTestDocs(),
			})
		}(i)
	}
	close(start)
	wg.Wait()

	winners := 0
	reused := 0
	for i := 0; i < N; i++ {
		if errs[i] != nil {
			t.Fatalf("goroutine %d failed: %v", i, errs[i])
		}
		if results[i].SlotDir != wantSlot {
			t.Fatalf("goroutine %d slot = %q, want %q", i, results[i].SlotDir, wantSlot)
		}
		if results[i].ReusedContentionWinner || results[i].CacheHit {
			reused++
		} else {
			winners++
		}
	}
	if winners != 1 || reused != N-1 {
		t.Fatalf("expected 1 winner + %d reused/hit, got winners=%d reused=%d", N-1, winners, reused)
	}

	// Verify zero leftover own .tmp.* dirs, zero .lock files, and foreign .tmp preserved intact.
	entries, err := os.ReadDir(slotParent)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".lock") {
			t.Fatalf("unexpected lock file %q", e.Name())
		}
		if strings.HasPrefix(e.Name(), ".tmp.") && e.Name() != ".tmp.999999.foreign" {
			t.Fatalf("unexpected leftover temp dir %q", e.Name())
		}
	}
	if data, err := os.ReadFile(filepath.Join(foreignTmp, "keep.txt")); err != nil || string(data) != "foreign" {
		t.Fatalf("foreign .tmp dir was damaged: err=%v data=%q", err, data)
	}
}

func TestObstructedSlotPreservationAndRecovery(t *testing.T) {
	target := Target{GOOS: "linux", GOARCH: "amd64"}
	bundleDir := t.TempDir()
	bundle := makeSynthBundle(t, bundleDir, testRevA, nil)
	pin, _ := ParsePin("v4.0.0", bundle.ChecksumsSHA256)
	otherBundleDir := t.TempDir()
	otherBundle := makeSynthBundle(t, otherBundleDir, testRevB, nil)
	otherPin, _ := ParsePin("v4.1.0", otherBundle.ChecksumsSHA256)

	// Sub-cases for N-D10: non-empty obstructed dir, empty dir, regular file at slotDir.
	for _, kind := range []string{"non_empty_dir", "empty_dir", "regular_file"} {
		t.Run(kind, func(t *testing.T) {
			cacheRoot := t.TempDir()
			slotDir, _ := SlotDir(cacheRoot, pin, target)
			slotParent := filepath.Dir(slotDir)
			if err := os.MkdirAll(slotParent, 0o755); err != nil {
				t.Fatal(err)
			}
			// Sibling foreign .tmp must never be touched.
			foreignTmp := filepath.Join(slotParent, ".tmp.999999.foreign")
			if err := os.MkdirAll(foreignTmp, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(foreignTmp, "sentinel"), []byte("keep"), 0o644); err != nil {
				t.Fatal(err)
			}

			switch kind {
			case "non_empty_dir":
				if err := os.MkdirAll(slotDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(slotDir, "user-note.txt"), []byte("do-not-delete"), 0o644); err != nil {
					t.Fatal(err)
				}
			case "empty_dir":
				if err := os.MkdirAll(slotDir, 0o755); err != nil {
					t.Fatal(err)
				}
			case "regular_file":
				if err := os.WriteFile(slotDir, []byte("not-a-dir"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			beforeCache := testutil.SnapshotDir(t, cacheRoot)

			// 1) Tampered source with pre-existing obstruction -> fails in Phase 2 with ERR_DIST_CHECKSUM_MISMATCH, cacheRoot untouched.
			badPin, _ := ParsePin("v4.0.0", pin.ChecksumsSHA256[:16]+strings.Repeat("f", 48))
			if badPin.ChecksumsSHA256 == pin.ChecksumsSHA256 {
				badPin, _ = ParsePin("v4.0.0", pin.ChecksumsSHA256[:16]+strings.Repeat("e", 48))
			}
			_, err := Ensure(context.Background(), badPin, EnsureOptions{
				CacheRoot: cacheRoot, Target: target, ReleaseBaseURL: dirFileURL(bundleDir), ResolveTargetDocs: validTestDocs(),
			})
			testutil.AssertErrCode(t, err, ErrChecksumMismatch)
			testutil.AssertRepoUnchanged(t, cacheRoot, beforeCache)

			// 2) Valid source with obstructed slotDir -> ERR_INTERNAL with exact slotDir + recovery command, zero mutation, no -fallback dir!
			_, err = Ensure(context.Background(), pin, EnsureOptions{
				CacheRoot: cacheRoot, Target: target, ReleaseBaseURL: dirFileURL(bundleDir), ResolveTargetDocs: validTestDocs(),
			})
			testutil.AssertErrCode(t, err, errcode.ErrInternal)
			testutil.AssertRepoUnchanged(t, cacheRoot, beforeCache)
			if !strings.Contains(err.Error(), slotDir) {
				t.Fatalf("error must mention exact slotDir %q, got: %v", slotDir, err)
			}
			if kind == "empty_dir" && !strings.Contains(err.Error(), "rmdir") {
				t.Fatalf("empty_dir error should include rmdir hint, got: %v", err)
			}
			if kind != "empty_dir" && !strings.Contains(err.Error(), "rm -rf") {
				t.Fatalf("%s error should include rm -rf hint, got: %v", kind, err)
			}
			if _, statErr := os.Lstat(slotDir + "-fallback"); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("must never create -fallback slot dir")
			}

			// 3) Another version in same cacheRoot is NOT blocked.
			otherRes, err := Ensure(context.Background(), otherPin, EnsureOptions{
				CacheRoot: cacheRoot, Target: target, ReleaseBaseURL: dirFileURL(otherBundleDir), ResolveTargetDocs: validTestDocs(),
			})
			if err != nil || otherRes.SlotDir == slotDir {
				t.Fatalf("other version should not be blocked: res=%+v err=%v", otherRes, err)
			}

			// 4) Remove only the obstructed slotDir -> in-place retry succeeds at exact unique standard slotDir, foreign .tmp still intact.
			if err := os.RemoveAll(slotDir); err != nil {
				t.Fatal(err)
			}
			res, err := Ensure(context.Background(), pin, EnsureOptions{
				CacheRoot: cacheRoot, Target: target, ReleaseBaseURL: dirFileURL(bundleDir), ResolveTargetDocs: validTestDocs(),
			})
			if err != nil || res.SlotDir != slotDir || res.CacheHit {
				t.Fatalf("recovery Ensure failed: res=%+v err=%v", res, err)
			}
			if data, err := os.ReadFile(filepath.Join(foreignTmp, "sentinel")); err != nil || string(data) != "keep" {
				t.Fatalf("foreign .tmp damaged after recovery: err=%v data=%q", err, data)
			}
			// Offline hot hit
			hit, err := Ensure(context.Background(), pin, EnsureOptions{
				CacheRoot: cacheRoot, Target: target, ReleaseBaseURL: "http://127.0.0.1:1", ResolveTargetDocs: validTestDocs(),
			})
			if err != nil || !hit.CacheHit {
				t.Fatalf("expected offline hot hit after recovery, got res=%+v err=%v", hit, err)
			}
		})
	}

	// N-D10 ③: Distinguish real underlying Rename I/O failure from obstruction/collision.
	t.Run("real_rename_io_error", func(t *testing.T) {
		cacheRoot := t.TempDir()
		before := testutil.SnapshotDir(t, cacheRoot)
		origRename := renameDir
		t.Cleanup(func() { renameDir = origRename })
		renameDir = func(_, _ string) error {
			return errors.New("simulated EIO disk full")
		}
		_, err := Ensure(context.Background(), pin, EnsureOptions{
			CacheRoot: cacheRoot, Target: target, ReleaseBaseURL: dirFileURL(bundleDir), ResolveTargetDocs: validTestDocs(),
		})
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
		if !strings.Contains(err.Error(), "simulated EIO disk full") {
			t.Fatalf("expected wrapped underlying I/O error, got: %v", err)
		}
		testutil.AssertRepoUnchanged(t, cacheRoot, before)
	})
}

func TestReleaseWorkflowContract(t *testing.T) {
	repoRoot := findRepoRoot(t)
	wfPath := filepath.Join(repoRoot, ".github", "workflows", "release.yml")
	raw, err := os.ReadFile(wfPath)
	if err != nil {
		t.Fatalf("read release.yml: %v", err)
	}
	content := string(raw)

	requiredSnippets := []string{
		"name: Release",
		"tags:",
		"'v[0-9]*.[0-9]*.[0-9]*'",
		"cancel-in-progress: false",
		"verify-and-package:",
		"publish-release:",
		"contents: read",
		"contents: write",
		"CGO_ENABLED=0",
		"-buildvcs=true",
		"MDF_DIST_PREBUILT_DIR",
		"MDF_DIST_WANT_REVISION",
		"TestReleasePrebuiltBundle",
		`sub(/\r$/, "", $2)`,
		"PRERELEASE_ARGS",
		"mdf-darwin-amd64",
		"mdf-darwin-arm64",
		"mdf-linux-amd64",
		"mdf-linux-arm64",
		"mdf-windows-amd64.exe",
		"mdf-windows-arm64.exe",
		"checksums.txt",
		"--verify-tag",
	}
	for _, want := range requiredSnippets {
		if !strings.Contains(content, want) {
			t.Errorf("release.yml missing required contract snippet %q", want)
		}
	}
	if strings.Contains(content, "--clobber") {
		t.Error("release.yml must not use --clobber")
	}
	// Verify strict SemVer 2.0 ERE rejects malformed prerelease tags.
	ere := regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-((0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(\.(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*))?$`)
	for _, good := range []string{"v4.0.0", "v4.1.2-rc.1", "v0.0.1-0a.1"} {
		if !ere.MatchString(good) {
			t.Errorf("SemVer ERE should accept %q", good)
		}
	}
	for _, bad := range []string{"v4.0.0-rc.", "v4.0.0-rc..1", "v4.0.0-01", "v4.0.0+build", "4.0.0"} {
		if ere.MatchString(bad) {
			t.Errorf("SemVer ERE should reject %q", bad)
		}
	}
}

// TestReleasePrebuiltBundle follows the strict 5-step gating order (plan-v1.3.md §3.2 S1):
// 1) -dist.write-bundle -> write + verify 6-platform bundle once (no MDF_TEST_TIER needed)
// 2) MDF_DIST_PREBUILT_DIR -> read-only verify existing bundle (release.yml & release tier)
// 3) testutil.RequireReleaseTier(t) -> skip in base/smoke/smoke-gobco
// 4) GOBCO_STATS != "" -> fatal if release-tier gobco lacks MDF_DIST_PREBUILT_DIR
// 5) default -> build + verify in t.TempDir()
func TestReleasePrebuiltBundle(t *testing.T) {
	repoRoot := findRepoRoot(t)
	ctx := context.Background()

	// Step 1: -dist.write-bundle write mode
	if *flagWriteBundle != "" {
		if _, hasPrebuilt := os.LookupEnv("MDF_DIST_PREBUILT_DIR"); hasPrebuilt {
			t.Fatalf("[ERR_INVALID_USAGE] -dist.write-bundle and MDF_DIST_PREBUILT_DIR are mutually exclusive")
		}
		outDir := *flagWriteBundle
		if entries, err := os.ReadDir(outDir); err == nil && len(entries) > 0 {
			t.Fatalf("[ERR_INVALID_USAGE] -dist.write-bundle target dir %q must be empty", outDir)
		}
		wantRev := resolveWantRevision(t, repoRoot)
		if _, err := BuildReleaseAssets(ctx, BuildOptions{RepoDir: repoRoot, OutDir: outDir}); err != nil {
			t.Fatalf("BuildReleaseAssets failed: %v", err)
		}
		if _, err := VerifyPrebuiltBundle(ctx, outDir, VerifyBundleOptions{
			WantRevision:   wantRev,
			WantPkgPath:    DefaultMainPkgPath,
			WantModulePath: DefaultModulePath,
			SelfCheck:      true,
		}); err != nil {
			t.Fatalf("VerifyPrebuiltBundle failed: %v", err)
		}
		return
	}

	// Step 2: MDF_DIST_PREBUILT_DIR read-only verify mode
	if prebuiltDir, ok := lookupPrebuiltDir(t); ok {
		wantRev := resolveWantRevision(t, repoRoot)
		if _, err := VerifyPrebuiltBundle(ctx, prebuiltDir, VerifyBundleOptions{
			WantRevision:   wantRev,
			WantPkgPath:    DefaultMainPkgPath,
			WantModulePath: DefaultModulePath,
			SelfCheck:      true,
		}); err != nil {
			t.Fatalf("VerifyPrebuiltBundle(%q) failed: %v", prebuiltDir, err)
		}
		return
	}

	// Step 3: RequireReleaseTier (skips cleanly in base/smoke/smoke-gobco)
	testutil.RequireReleaseTier(t)

	// Step 4: Block gobco instrumented rebuild in release tier
	if os.Getenv("GOBCO_STATS") != "" {
		t.Fatalf("[ERR_INVALID_USAGE] release-tier gobco requires MDF_DIST_PREBUILT_DIR to avoid rebuilding dirty instrumented binaries")
	}

	// Step 5: Default standalone release-tier build + verify
	wantRev := resolveWantRevision(t, repoRoot)
	outDir := t.TempDir()
	if _, err := BuildReleaseAssets(ctx, BuildOptions{RepoDir: repoRoot, OutDir: outDir}); err != nil {
		t.Fatalf("BuildReleaseAssets failed: %v", err)
	}
	if _, err := VerifyPrebuiltBundle(ctx, outDir, VerifyBundleOptions{
		WantRevision:   wantRev,
		WantPkgPath:    DefaultMainPkgPath,
		WantModulePath: DefaultModulePath,
		SelfCheck:      true,
	}); err != nil {
		t.Fatalf("VerifyPrebuiltBundle failed: %v", err)
	}
}

// Verify SHA256Bytes helper produces expected hex digest.
func TestSHA256Bytes(t *testing.T) {
	sum := sha256.Sum256([]byte("mdf"))
	if got := SHA256Bytes([]byte("mdf")); got != hex.EncodeToString(sum[:]) {
		t.Fatalf("SHA256Bytes mismatch: got %q", got)
	}
	if HostTarget().GOOS != runtime.GOOS || HostTarget().GOARCH != runtime.GOARCH {
		t.Fatalf("HostTarget mismatch: %+v", HostTarget())
	}
}

func TestEdgeCoverageTargetsChecksumsBuildAndCache(t *testing.T) {
	// 1) ResolveCacheRoot public entrypoint + SlotDir validation branches + ParsePin edge cases
	customCache := filepath.Join(t.TempDir(), "custom-cache")
	t.Setenv("MDF_CACHE_HOME", customCache)
	if got, err := ResolveCacheRoot(); err != nil || got != customCache {
		t.Fatalf("ResolveCacheRoot() = %q, err=%v", got, err)
	}
	sum64 := strings.Repeat("c", 64)
	if _, err := ParsePin("v4.0.0-0", sum64); err != nil {
		t.Fatalf("single zero prerelease id is valid SemVer 2.0: %v", err)
	}
	for _, bad := range []string{"v4.0.0-", "v4.0.0-rc$1", "v4.a.0"} {
		_, err := ParsePin(bad, sum64)
		testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)
	}
	goodTarget := Target{GOOS: "linux", GOARCH: "amd64"}
	if _, err := SlotDir(customCache, Pin{Track: TrackRelease, Version: "v4.0.0", SlotKey: "short"}, goodTarget); err == nil {
		t.Fatal("expected invalid release slot key")
	} else {
		testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)
	}
	if _, err := SlotDir(customCache, Pin{Track: TrackRelease, Version: "../bad", SlotKey: sum64[:16]}, goodTarget); err == nil {
		t.Fatal("expected unsafe release version segment")
	} else {
		testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)
	}
	if _, err := SlotDir(customCache, Pin{Track: TrackSource, SlotKey: "short"}, goodTarget); err == nil {
		t.Fatal("expected invalid source slot key")
	} else {
		testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)
	}
	if _, err := SlotDir(customCache, Pin{Track: "bogus"}, goodTarget); err == nil {
		t.Fatal("expected unsupported track error")
	} else {
		testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)
	}
	if _, err := SlotDir(customCache, Pin{Track: TrackRelease}, Target{GOOS: "plan9", GOARCH: "amd64"}); err == nil {
		t.Fatal("expected unsupported platform error")
	} else {
		testutil.AssertErrCode(t, err, ErrUnsupportedPlatform)
	}

	// 2) checksums.go edge paths: SHA256File missing, CopyToFileVerified limit & open error, FormatChecksums errors, ParseChecksums missing LF
	if _, _, err := SHA256File(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("expected missing file error")
	} else {
		testutil.AssertErrCode(t, err, ErrAssetFetchFailed)
	}
	if _, _, err := CopyToFileVerified(filepath.Join(t.TempDir(), "over.bin"), 0o644, bytes.NewReader(make([]byte, 16)), 10); err == nil {
		t.Fatal("expected binary stream limit error")
	} else {
		testutil.AssertErrCode(t, err, ErrAssetFetchFailed)
	}
	if _, _, err := CopyToFileVerified(filepath.Join(t.TempDir(), "no-dir", "f.bin"), 0o644, bytes.NewReader([]byte("x")), 10); err == nil {
		t.Fatal("expected create file error")
	} else {
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
	}
	for _, m := range []map[string]string{
		{},
		{"../bad": sum64},
		{"mdf-linux-amd64": "short"},
	} {
		_, err := FormatChecksums(m)
		testutil.AssertErrCode(t, err, ErrChecksumMismatch)
	}
	_, err := ParseChecksums([]byte(sum64 + "  mdf-linux-amd64")) // missing trailing LF
	testutil.AssertErrCode(t, err, ErrChecksumMismatch)

	// InspectBinaryFormat extra branches: unsupported target, wrong GOOS, wrong PkgPath, AllowMissingVCS=true, ELF ET_REL
	testutil.AssertErrCode(t, InspectBinaryFormat("unused", BinaryExpectation{Target: Target{"plan9", "amd64"}}), ErrUnsupportedPlatform)
	wrongGOOS := filepath.Join(t.TempDir(), "wrong-goos")
	_ = os.WriteFile(wrongGOOS, makeSynthBinary(Target{"linux", "amd64"}, synthBuildInfoOpts{goos: "darwin", vcsRevision: testRevA}), 0o755)
	testutil.AssertErrCode(t, InspectBinaryFormat(wrongGOOS, BinaryExpectation{Target: Target{"linux", "amd64"}}), ErrBuildFailed)

	wrongPkg := filepath.Join(t.TempDir(), "wrong-pkg")
	_ = os.WriteFile(wrongPkg, makeSynthBinary(Target{"linux", "amd64"}, synthBuildInfoOpts{pkgPath: "example.com/other", vcsRevision: testRevA}), 0o755)
	testutil.AssertErrCode(t, InspectBinaryFormat(wrongPkg, BinaryExpectation{Target: Target{"linux", "amd64"}, WantPkgPath: DefaultMainPkgPath}), ErrBuildFailed)

	noVCS := filepath.Join(t.TempDir(), "no-vcs")
	_ = os.WriteFile(noVCS, makeSynthBinary(Target{"linux", "amd64"}, synthBuildInfoOpts{vcsRevision: ""}), 0o755)
	if err := InspectBinaryFormat(noVCS, BinaryExpectation{Target: Target{"linux", "amd64"}, AllowMissingVCS: true}); err != nil {
		t.Fatalf("AllowMissingVCS=true should accept synthetic binary without vcs.revision: %v", err)
	}

	relELF := makeSynthBinary(Target{"linux", "amd64"}, synthBuildInfoOpts{vcsRevision: testRevA})
	binary.LittleEndian.PutUint16(relELF[16:18], uint16(elf.ET_REL))
	relELFPath := filepath.Join(t.TempDir(), "rel.elf")
	_ = os.WriteFile(relELFPath, relELF, 0o755)
	testutil.AssertErrCode(t, InspectBinaryFormat(relELFPath, BinaryExpectation{Target: Target{"linux", "amd64"}}), ErrBuildFailed)

	// 3) BuildReleaseAssets parameter validation, custom target, AllowMissingVCS=true, runner error wrapping
	_, err = BuildReleaseAssets(context.Background(), BuildOptions{RepoDir: "", OutDir: t.TempDir()})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = BuildReleaseAssets(context.Background(), BuildOptions{RepoDir: t.TempDir(), OutDir: t.TempDir(), Concurrency: -1})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	_, err = BuildReleaseAssets(context.Background(), BuildOptions{RepoDir: t.TempDir(), OutDir: t.TempDir(), Targets: []Target{{GOOS: "plan9", GOARCH: "amd64"}}})
	testutil.AssertErrCode(t, err, ErrUnsupportedPlatform)
	_, err = BuildReleaseAssets(context.Background(), BuildOptions{
		RepoDir: t.TempDir(),
		OutDir:  t.TempDir(),
		Targets: []Target{goodTarget},
		Package: "./cmd/custom",
		Runner:  func(context.Context, []string, string, ...string) error { return errors.New("runner boom") },
	})
	testutil.AssertErrCode(t, err, ErrBuildFailed)
	_, err = BuildReleaseAssets(context.Background(), BuildOptions{
		RepoDir:         t.TempDir(),
		OutDir:          t.TempDir(),
		Targets:         []Target{goodTarget},
		AllowMissingVCS: true,
		Runner: func(_ context.Context, _ []string, _ string, args ...string) error {
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-o" {
					return os.WriteFile(args[i+1], makeSynthBinary(goodTarget, synthBuildInfoOpts{vcsRevision: ""}), 0o755)
				}
			}
			return errors.New("missing -o")
		},
	})
	if err != nil {
		t.Fatalf("BuildReleaseAssets AllowMissingVCS=true failed: %v", err)
	}

	// 4) VerifyPrebuiltBundle extra branches: missing dir, missing asset, 0-byte asset, bad checksums.txt, fewer than 6 entries
	vOpts := VerifyBundleOptions{WantRevision: testRevA, WantPkgPath: DefaultMainPkgPath, WantModulePath: DefaultModulePath}
	_, err = VerifyPrebuiltBundle(context.Background(), filepath.Join(t.TempDir(), "does-not-exist"), vOpts)
	testutil.AssertErrCode(t, err, ErrAssetFetchFailed)

	missDir := t.TempDir()
	makeSynthBundle(t, missDir, testRevA, nil)
	_ = os.Remove(filepath.Join(missDir, "mdf-darwin-amd64"))
	_, err = VerifyPrebuiltBundle(context.Background(), missDir, vOpts)
	testutil.AssertErrCode(t, err, ErrAssetFetchFailed)

	zeroDir := t.TempDir()
	makeSynthBundle(t, zeroDir, testRevA, nil)
	_ = os.WriteFile(filepath.Join(zeroDir, "mdf-darwin-amd64"), nil, 0o755)
	_, err = VerifyPrebuiltBundle(context.Background(), zeroDir, vOpts)
	testutil.AssertErrCode(t, err, ErrAssetFetchFailed)

	badSumDir := t.TempDir()
	makeSynthBundle(t, badSumDir, testRevA, nil)
	_ = os.WriteFile(filepath.Join(badSumDir, ChecksumsFilename), []byte("not-a-valid-checksums\n"), 0o644)
	_, err = VerifyPrebuiltBundle(context.Background(), badSumDir, vOpts)
	testutil.AssertErrCode(t, err, ErrChecksumMismatch)

	shortSumDir := t.TempDir()
	makeSynthBundle(t, shortSumDir, testRevA, nil)
	_ = os.WriteFile(filepath.Join(shortSumDir, ChecksumsFilename), []byte(sum64+"  mdf-darwin-amd64\n"), 0o644)
	_, err = VerifyPrebuiltBundle(context.Background(), shortSumDir, vOpts)
	testutil.AssertErrCode(t, err, ErrChecksumMismatch)

	wrongNameSumDir := t.TempDir()
	makeSynthBundle(t, wrongNameSumDir, testRevA, nil)
	wrongEntries := map[string]string{
		"mdf-darwin-amd64":       sum64,
		"mdf-darwin-arm64":       sum64,
		"mdf-linux-amd64":        sum64,
		"mdf-linux-arm64":        sum64,
		"mdf-windows-amd64.exe":  sum64,
		"mdf-zz-unknown-bin.exe": sum64,
	}
	wrongSumTxt, _ := FormatChecksums(wrongEntries)
	_ = os.WriteFile(filepath.Join(wrongNameSumDir, ChecksumsFilename), []byte(wrongSumTxt), 0o644)
	_, err = VerifyPrebuiltBundle(context.Background(), wrongNameSumDir, vOpts)
	testutil.AssertErrCode(t, err, ErrChecksumMismatch)

	// 5) Ensure URL/param validation, missing target in checksums.txt, inspectSlot malformed markers, and Phase 4 race outcomes
	bundleDir := t.TempDir()
	bundle := makeSynthBundle(t, bundleDir, testRevA, nil)
	pin, _ := ParsePin("v4.0.0", bundle.ChecksumsSHA256)

	_, err = Ensure(context.Background(), pin, EnsureOptions{CacheRoot: t.TempDir(), Target: Target{"plan9", "amd64"}, ReleaseBaseURL: dirFileURL(bundleDir), ResolveTargetDocs: validTestDocs()})
	testutil.AssertErrCode(t, err, ErrUnsupportedPlatform)
	_, err = Ensure(context.Background(), Pin{Track: "bogus"}, EnsureOptions{CacheRoot: t.TempDir(), Target: goodTarget})
	testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)
	for _, badURL := range []string{"", "ftp://example.com/dist", "http:///nohost", "file://"} {
		_, err = Ensure(context.Background(), pin, EnsureOptions{CacheRoot: t.TempDir(), Target: goodTarget, ReleaseBaseURL: badURL, ResolveTargetDocs: validTestDocs()})
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}

	// Checksums missing requested target asset
	oneOnlyDir := t.TempDir()
	oneSum, _ := FormatChecksums(map[string]string{"mdf-darwin-amd64": sum64})
	_ = os.WriteFile(filepath.Join(oneOnlyDir, ChecksumsFilename), []byte(oneSum), 0o644)
	onePin, _ := ParsePin("v4.0.0", SHA256Bytes([]byte(oneSum)))
	_, err = Ensure(context.Background(), onePin, EnsureOptions{CacheRoot: t.TempDir(), Target: goodTarget, ReleaseBaseURL: dirFileURL(oneOnlyDir), ResolveTargetDocs: validTestDocs()})
	testutil.AssertErrCode(t, err, ErrChecksumMismatch)

	// inspectSlot malformed cases: symlink slotDir, dir .ready, corrupt JSON .ready, mismatched metadata, missing required files
	slotTestRoot := t.TempDir()
	symSlot := filepath.Join(slotTestRoot, "sym-slot")
	_ = os.Symlink(bundleDir, symSlot)
	if st, _ := inspectSlot(symSlot, pin, goodTarget); st != slotObstructed {
		t.Fatalf("symlink slot expected slotObstructed, got %v", st)
	}
	dirReadySlot := filepath.Join(slotTestRoot, "dir-ready")
	_ = os.MkdirAll(filepath.Join(dirReadySlot, ReadyFilename), 0o755)
	if st, _ := inspectSlot(dirReadySlot, pin, goodTarget); st != slotObstructed {
		t.Fatalf("dir .ready expected slotObstructed, got %v", st)
	}
	badJSONSlot := filepath.Join(slotTestRoot, "bad-json")
	_ = os.MkdirAll(badJSONSlot, 0o755)
	_ = os.WriteFile(filepath.Join(badJSONSlot, ReadyFilename), []byte("{invalid"), 0o644)
	if st, _ := inspectSlot(badJSONSlot, pin, goodTarget); st != slotObstructed {
		t.Fatalf("bad JSON .ready expected slotObstructed, got %v", st)
	}
	badMetaSlot := filepath.Join(slotTestRoot, "bad-meta")
	_ = os.MkdirAll(badMetaSlot, 0o755)
	badMeta, _ := json.Marshal(ReadyMarker{SchemaVersion: 1, Track: TrackRelease, Version: "v9.9.9", PinChecksumsSHA256: pin.ChecksumsSHA256, BinarySHA256: sum64, SkillMDSHA256: sum64, OpenAIYAMLSHA256: sum64, GOOS: "linux", GOARCH: "amd64"})
	_ = os.WriteFile(filepath.Join(badMetaSlot, ReadyFilename), badMeta, 0o644)
	if st, _ := inspectSlot(badMetaSlot, pin, goodTarget); st != slotObstructed {
		t.Fatalf("mismatched metadata .ready expected slotObstructed, got %v", st)
	}
	missFileSlot := filepath.Join(slotTestRoot, "miss-file")
	_ = os.MkdirAll(missFileSlot, 0o755)
	goodMeta, _ := json.Marshal(ReadyMarker{SchemaVersion: 1, Track: TrackRelease, Version: pin.Version, PinChecksumsSHA256: pin.ChecksumsSHA256, BinarySHA256: sum64, SkillMDSHA256: sum64, OpenAIYAMLSHA256: sum64, GOOS: "linux", GOARCH: "amd64"})
	_ = os.WriteFile(filepath.Join(missFileSlot, ReadyFilename), goodMeta, 0o644)
	if st, _ := inspectSlot(missFileSlot, pin, goodTarget); st != slotObstructed {
		t.Fatalf("missing binary expected slotObstructed, got %v", st)
	}

	// Safe quoting in obstructedSlotError when cache path has single quote and space
	quotedRoot := filepath.Join(t.TempDir(), "cache with 'quote' and space")
	qSlot, _ := SlotDir(quotedRoot, pin, goodTarget)
	_ = os.MkdirAll(qSlot, 0o755)
	qErr := obstructedSlotError(qSlot)
	if !strings.Contains(qErr.Error(), `'\''`) || !strings.Contains(qErr.Error(), `''`) {
		t.Fatalf("expected safe POSIX & PowerShell quoting in recovery hint, got: %v", qErr)
	}

	// Phase 4 deterministic rename hook cases:
	// (a) transient failure while slotMissing -> retry succeeds!
	t.Run("phase4_retry_on_transient_missing", func(t *testing.T) {
		cRoot := t.TempDir()
		orig := renameDir
		t.Cleanup(func() { renameDir = orig })
		var calls int
		renameDir = func(oldp, newp string) error {
			calls++
			if calls == 1 {
				return errors.New("transient rename hiccup")
			}
			return os.Rename(oldp, newp)
		}
		res, err := Ensure(context.Background(), pin, EnsureOptions{
			CacheRoot: cRoot, Target: goodTarget, ReleaseBaseURL: dirFileURL(bundleDir), ResolveTargetDocs: validTestDocs(),
		})
		if err != nil || calls != 2 || res.CacheHit {
			t.Fatalf("expected retry success on 2nd rename: calls=%d res=%+v err=%v", calls, res, err)
		}
	})

	// (b) rename loses race to concurrent healthy winner -> ReusedContentionWinner=true
	t.Run("phase4_rename_loses_to_winner", func(t *testing.T) {
		cRoot := t.TempDir()
		orig := renameDir
		t.Cleanup(func() { renameDir = orig })
		renameDir = func(oldp, newp string) error {
			// Simulate another goroutine winning right before our rename fails.
			if err := os.Rename(oldp, newp); err != nil {
				return err
			}
			return errors.New("simulated EEXIST after winner")
		}
		res, err := Ensure(context.Background(), pin, EnsureOptions{
			CacheRoot: cRoot, Target: goodTarget, ReleaseBaseURL: dirFileURL(bundleDir), ResolveTargetDocs: validTestDocs(),
		})
		if err != nil || !res.ReusedContentionWinner {
			t.Fatalf("expected ReusedContentionWinner=true, got res=%+v err=%v", res, err)
		}
	})

	// (c) pre-rename check sees concurrent winner materialized during Phase 3 (inside ResolveTargetDocs)
	t.Run("phase4_prerename_detects_winner_and_collision", func(t *testing.T) {
		cRoot := t.TempDir()
		sDir, _ := SlotDir(cRoot, pin, goodTarget)
		res, err := Ensure(context.Background(), pin, EnsureOptions{
			CacheRoot:      cRoot,
			Target:         goodTarget,
			ReleaseBaseURL: dirFileURL(bundleDir),
			ResolveTargetDocs: func(ctx context.Context, bin string, tg Target) (SkillDocs, error) {
				// Populate healthy slot before Phase 4 runs.
				_ = os.MkdirAll(filepath.Join(sDir, "skill", "agents"), 0o755)
				_ = os.WriteFile(filepath.Join(sDir, tg.BinaryName()), []byte("x"), 0o755)
				_ = os.WriteFile(filepath.Join(sDir, "skill", "SKILL.md"), []byte("# x\n"), 0o644)
				_ = os.WriteFile(filepath.Join(sDir, "skill", "agents", "openai.yaml"), []byte("name: x\n"), 0o644)
				m, _ := json.Marshal(ReadyMarker{
					SchemaVersion: 1, Track: pin.Track, Version: pin.Version,
					PinChecksumsSHA256: pin.ChecksumsSHA256, BinarySHA256: sum64,
					SkillMDSHA256: sum64, OpenAIYAMLSHA256: sum64, GOOS: tg.GOOS, GOARCH: tg.GOARCH,
				})
				_ = os.WriteFile(filepath.Join(sDir, ReadyFilename), m, 0o644)
				return validTestDocs()(ctx, bin, tg)
			},
		})
		if err != nil || !res.ReusedContentionWinner {
			t.Fatalf("expected pre-rename winner reuse, got res=%+v err=%v", res, err)
		}

		// Now test pre-rename digest collision detection
		cRoot2 := t.TempDir()
		sDir2, _ := SlotDir(cRoot2, pin, goodTarget)
		_, err = Ensure(context.Background(), pin, EnsureOptions{
			CacheRoot:      cRoot2,
			Target:         goodTarget,
			ReleaseBaseURL: dirFileURL(bundleDir),
			ResolveTargetDocs: func(ctx context.Context, bin string, tg Target) (SkillDocs, error) {
				_ = os.MkdirAll(sDir2, 0o755)
				m, _ := json.Marshal(ReadyMarker{SchemaVersion: 1, PinChecksumsSHA256: strings.Repeat("9", 64)})
				_ = os.WriteFile(filepath.Join(sDir2, ReadyFilename), m, 0o644)
				return validTestDocs()(ctx, bin, tg)
			},
		})
		testutil.AssertErrCode(t, err, ErrChecksumMismatch)
	})

	// (d) rename fails and finds slotDigestCollision or slotObstructed
	t.Run("phase4_rename_loses_to_collision_and_obstruction", func(t *testing.T) {
		cRoot := t.TempDir()
		orig := renameDir
		t.Cleanup(func() { renameDir = orig })
		renameDir = func(_, newp string) error {
			_ = os.MkdirAll(newp, 0o755)
			m, _ := json.Marshal(ReadyMarker{SchemaVersion: 1, PinChecksumsSHA256: strings.Repeat("8", 64)})
			_ = os.WriteFile(filepath.Join(newp, ReadyFilename), m, 0o644)
			return errors.New("simulated EEXIST collision")
		}
		_, err := Ensure(context.Background(), pin, EnsureOptions{
			CacheRoot: cRoot, Target: goodTarget, ReleaseBaseURL: dirFileURL(bundleDir), ResolveTargetDocs: validTestDocs(),
		})
		testutil.AssertErrCode(t, err, ErrChecksumMismatch)

		cRoot2 := t.TempDir()
		renameDir = func(_, newp string) error {
			_ = os.MkdirAll(newp, 0o755)
			return errors.New("simulated EEXIST empty dir")
		}
		_, err = Ensure(context.Background(), pin, EnsureOptions{
			CacheRoot: cRoot2, Target: goodTarget, ReleaseBaseURL: dirFileURL(bundleDir), ResolveTargetDocs: validTestDocs(),
		})
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
	})

	// (e) default zero Target (HostTarget) + default empty CacheRoot (MDF_CACHE_HOME)
	if HostTarget().Validate() == nil {
		isoCache := filepath.Join(t.TempDir(), "env-cache")
		t.Setenv("MDF_CACHE_HOME", isoCache)
		res, err := Ensure(context.Background(), pin, EnsureOptions{
			ReleaseBaseURL:    dirFileURL(bundleDir),
			ResolveTargetDocs: validTestDocs(),
		})
		if err != nil || !strings.HasPrefix(res.SlotDir, isoCache) {
			t.Fatalf("default Target+CacheRoot Ensure failed: res=%+v err=%v", res, err)
		}
	}

	// (f) inspectSlot slotIOError via unreadable parent dir (non-root POSIX)
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		noPermRoot := t.TempDir()
		noPermParent := filepath.Join(noPermRoot, "versions", pin.Version, goodTarget.DirName())
		_ = os.MkdirAll(noPermParent, 0o755)
		_ = os.Chmod(noPermParent, 0o000)
		t.Cleanup(func() { _ = os.Chmod(noPermParent, 0o755) })
		_, err := Ensure(context.Background(), pin, EnsureOptions{
			CacheRoot: noPermRoot, Target: goodTarget, ReleaseBaseURL: dirFileURL(bundleDir), ResolveTargetDocs: validTestDocs(),
		})
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
	}
}
