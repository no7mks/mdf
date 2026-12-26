package dist

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	skillassets "github.com/no7mks/mdf/skills/mdf"
)

const (
	// ReadyFilename is the completion marker written atomically before renaming into SlotDir.
	ReadyFilename = ".ready"
	// ReadySchemaVersion is the current ReadyMarker schema version.
	ReadySchemaVersion = 1
)

// renameDir is an unexported hook over os.Rename for deterministic Phase 4 I/O error unit tests.
var renameDir = os.Rename

// ReadyMarker records full cryptographic identity inside <slotDir>/.ready.
type ReadyMarker struct {
	SchemaVersion      int    `json:"schema_version"`
	Track              Track  `json:"track"`
	Version            string `json:"version"`
	PinChecksumsSHA256 string `json:"pin_checksums_sha256"`
	BinarySHA256       string `json:"binary_sha256"`
	SkillMDSHA256      string `json:"skill_md_sha256"`
	OpenAIYAMLSHA256   string `json:"openai_yaml_sha256"`
	GOOS               string `json:"goos"`
	GOARCH             string `json:"goarch"`
}

// SkillDocs carries target-version skill documents to be materialized into <slotDir>/skill/.
type SkillDocs struct {
	SkillMD    []byte
	OpenAIYAML []byte
}

// ResolveTargetDocsFunc extracts target-version SkillDocs after the target binary has passed
// Level 1/2 checksums, InspectBinaryFormat, and (for host platform) help self-check.
type ResolveTargetDocsFunc func(ctx context.Context, verifiedBinPath string, target Target) (SkillDocs, error)

// EnsureOptions configures dual-track cache activation via Ensure and EnsureRepo.
type EnsureOptions struct {
	CacheRoot         string                       // optional; empty resolves via ResolveCacheRoot
	Target            Target                       // optional; zero defaults to HostTarget()
	ReleaseBaseURL    string                       // required for release track (http://, https://, file://)
	SourceRepo        string                       // required for source track (must not start with '-')
	HTTPClient        *http.Client                 // optional; nil defaults to 60s timeout client
	LookPath          func(string) (string, error) // optional; nil defaults to exec.LookPath
	ResolveTargetDocs ResolveTargetDocsFunc        // required for release track
	SelfCheck         bool                         // when true and target == HostTarget(), runs `<bin> help`
}

// EnsureResult describes the activated (or skipped) cache slot.
type EnsureResult struct {
	SkippedUnpinned        bool   `json:"skipped_unpinned,omitempty"`
	Track                  Track  `json:"track,omitempty"`
	Version                string `json:"version,omitempty"`
	SlotDir                string `json:"slot_dir,omitempty"`
	BinaryPath             string `json:"binary_path,omitempty"`
	SkillMDPath            string `json:"skill_md_path,omitempty"`
	OpenAIYAMLPath         string `json:"openai_yaml_path,omitempty"`
	CacheHit               bool   `json:"cache_hit,omitempty"`
	ReusedContentionWinner bool   `json:"reused_contention_winner,omitempty"`
}

type slotStatus int

const (
	slotMissing slotStatus = iota
	slotIOError
	slotHealthyMatch
	slotDigestCollision
	slotObstructed
)

// EnsureRepo inspects a repository's symmetric dual-sided pin configuration and activates the
// corresponding cache slot. If neither config pin nor thin entry scripts exist, returns
// SkippedUnpinned: true in 0ms with zero network, git, or cacheRoot writes.
func EnsureRepo(ctx context.Context, repoRoot string, opts EnsureOptions) (EnsureResult, error) {
	cfg, err := config.LoadRepoConfig(repoRoot)
	if err != nil {
		return EnsureResult{}, err
	}
	thin, err := config.InspectThinEntry(repoRoot)
	if err != nil {
		return EnsureResult{}, err
	}
	if err := config.ValidateSymmetricPin(cfg, thin); err != nil {
		return EnsureResult{}, err
	}
	if cfg.MDFVersion == "" && cfg.MDFChecksumsSHA256 == "" && !thin.Present() {
		return EnsureResult{SkippedUnpinned: true}, nil
	}
	pin, err := ParsePin(cfg.MDFVersion, cfg.MDFChecksumsSHA256)
	if err != nil {
		return EnsureResult{}, err
	}
	return Ensure(ctx, pin, opts)
}

// Ensure activates (or reuses) the unique canonical cache slot for (pin, opts.Target)
// using a 4-phase lock-free Publish-Only state machine (.ready + atomic same-volume Rename).
func Ensure(ctx context.Context, pin Pin, opts EnsureOptions) (EnsureResult, error) {
	// Phase 1: Pure read-only validation & hot cache lookup (0 writes, 0 network/git).
	target := opts.Target
	if target.GOOS == "" && target.GOARCH == "" {
		target = HostTarget()
	}
	if err := target.Validate(); err != nil {
		return EnsureResult{}, err
	}
	if pin.Track != TrackRelease && pin.Track != TrackSource {
		return EnsureResult{}, errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("invalid pin track %q", pin.Track))
	}
	cacheRoot := strings.TrimSpace(opts.CacheRoot)
	if cacheRoot == "" {
		var err error
		cacheRoot, err = ResolveCacheRoot()
		if err != nil {
			return EnsureResult{}, err
		}
	}
	slotDir, err := SlotDir(cacheRoot, pin, target)
	if err != nil {
		return EnsureResult{}, err
	}

	if pin.Track == TrackRelease {
		if opts.ResolveTargetDocs == nil {
			return EnsureResult{}, errcode.New(errcode.ErrInvalidUsage, "release track requires ResolveTargetDocs callback")
		}
		if strings.TrimSpace(opts.ReleaseBaseURL) == "" {
			return EnsureResult{}, errcode.New(errcode.ErrInvalidUsage, "release track requires non-empty ReleaseBaseURL")
		}
		if _, err := parseReleaseBaseURL(opts.ReleaseBaseURL); err != nil {
			return EnsureResult{}, err
		}
	} else {
		src := strings.TrimSpace(opts.SourceRepo)
		if src == "" || strings.HasPrefix(src, "-") {
			return EnsureResult{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid SourceRepo %q", opts.SourceRepo))
		}
	}

	st, stErr := inspectSlot(slotDir, pin, target)
	switch st {
	case slotHealthyMatch:
		return buildEnsureResult(pin, target, slotDir, true, false), nil
	case slotDigestCollision:
		return EnsureResult{}, errcode.New(ErrChecksumMismatch, fmt.Sprintf("cache slot %s full digest collision with existing healthy slot", slotDir))
	case slotIOError:
		return EnsureResult{}, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("inspect cache slot %s", slotDir), stErr)
	case slotMissing, slotObstructed:
		// Proceed to Phase 2 without touching slotDir or cacheRoot.
	}

	// Phase 2: Zero cacheRoot writes — prefetch & verify checksums (release) or build in external temp dir (source).
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}

	var wantBinSHA string
	var srcBuiltBin string
	var srcDocs SkillDocs
	var srcTmpRoot string
	defer func() {
		if srcTmpRoot != "" {
			_ = os.RemoveAll(srcTmpRoot)
		}
	}()

	if pin.Track == TrackRelease {
		rawSum, err := fetchBytes(ctx, client, opts.ReleaseBaseURL, ChecksumsFilename, MaxChecksumsBytes)
		if err != nil {
			return EnsureResult{}, err
		}
		parsed, err := VerifyChecksumsDigest(rawSum, pin.ChecksumsSHA256)
		if err != nil {
			return EnsureResult{}, err
		}
		var ok bool
		wantBinSHA, ok = parsed[target.AssetName()]
		if !ok {
			return EnsureResult{}, errcode.New(ErrChecksumMismatch, fmt.Sprintf("checksums.txt missing entry for %s", target.AssetName()))
		}
	} else {
		lookPath := opts.LookPath
		if lookPath == nil {
			lookPath = exec.LookPath
		}
		var err error
		srcTmpRoot, srcBuiltBin, wantBinSHA, srcDocs, err = buildSourceTrackOutsideCache(ctx, pin, target, opts.SourceRepo, lookPath, opts.SelfCheck)
		if err != nil {
			return EnsureResult{}, err
		}
	}

	// Phase 3: Stage into private same-volume .tmp.<pid>.<16-hex-rand> and run full verification.
	slotParent := filepath.Dir(slotDir)
	createdAncestors := recordMissingAncestors(cacheRoot, slotParent)
	if err := os.MkdirAll(slotParent, 0o755); err != nil {
		return EnsureResult{}, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("create slot parent %s", slotParent), err)
	}
	tmpDir, err := createPrivateTempDir(slotParent)
	if err != nil {
		cleanupCreatedEmptyAncestors(createdAncestors)
		return EnsureResult{}, err
	}

	published := false
	cleanupTmp := func() {
		if !published {
			_ = os.RemoveAll(tmpDir)
			cleanupCreatedEmptyAncestors(createdAncestors)
		}
	}
	defer cleanupTmp()

	tmpBinPath := filepath.Join(tmpDir, target.BinaryName())
	var docs SkillDocs
	if pin.Track == TrackRelease {
		dlPath := tmpBinPath + ".download"
		gotBinSHA, err := fetchToFile(ctx, client, opts.ReleaseBaseURL, target.AssetName(), dlPath, 0o644, MaxBinaryBytes)
		if err != nil {
			return EnsureResult{}, err
		}
		if gotBinSHA != wantBinSHA {
			return EnsureResult{}, errcode.New(ErrChecksumMismatch, fmt.Sprintf("Level 2 binary %s sha256 %s != expected %s", target.AssetName(), gotBinSHA, wantBinSHA))
		}
		if err := copyFileSynced(dlPath, tmpBinPath, 0o755); err != nil {
			return EnsureResult{}, err
		}
		if err := os.Remove(dlPath); err != nil {
			return EnsureResult{}, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("remove staging download %s", dlPath), err)
		}
		if err := InspectBinaryFormat(tmpBinPath, BinaryExpectation{
			Target:          target,
			AllowMissingVCS: false,
		}); err != nil {
			return EnsureResult{}, err
		}
		if opts.SelfCheck && target == HostTarget() {
			if err := runSelfCheck(ctx, tmpBinPath); err != nil {
				return EnsureResult{}, err
			}
		}
		docs, err = opts.ResolveTargetDocs(ctx, tmpBinPath, target)
		if err != nil {
			if _, ok := errcode.CodeOf(err); ok {
				return EnsureResult{}, err
			}
			return EnsureResult{}, errcode.Wrap(ErrBuildFailed, "ResolveTargetDocs failed", err)
		}
		if err := validateSkillDocs(docs); err != nil {
			return EnsureResult{}, err
		}
	} else {
		if err := copyFileSynced(srcBuiltBin, tmpBinPath, 0o755); err != nil {
			return EnsureResult{}, err
		}
		docs = srcDocs
	}

	if err := writeSlotDocsAndReady(tmpDir, pin, target, wantBinSHA, docs); err != nil {
		return EnsureResult{}, err
	}

	// Phase 4: Unique canonical SlotDir atomic Rename, contention-winner reuse, and precise error classification.
	st, stErr = inspectSlot(slotDir, pin, target)
	switch st {
	case slotHealthyMatch:
		return buildEnsureResult(pin, target, slotDir, false, true), nil
	case slotDigestCollision:
		return EnsureResult{}, errcode.New(ErrChecksumMismatch, fmt.Sprintf("cache slot %s full digest collision with concurrent winner", slotDir))
	case slotObstructed:
		return EnsureResult{}, obstructedSlotError(slotDir)
	case slotIOError:
		return EnsureResult{}, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("inspect cache slot %s before rename", slotDir), stErr)
	}

	renameErr := renameDir(tmpDir, slotDir)
	if renameErr == nil {
		published = true
		return buildEnsureResult(pin, target, slotDir, false, false), nil
	}

	// Rename failed: inspect slotDir cross-platform via Lstat + inspectSlot (do not rely on os.ErrExist).
	st, stErr = inspectSlot(slotDir, pin, target)
	switch st {
	case slotHealthyMatch:
		return buildEnsureResult(pin, target, slotDir, false, true), nil
	case slotDigestCollision:
		return EnsureResult{}, errcode.New(ErrChecksumMismatch, fmt.Sprintf("cache slot %s full digest collision after rename contention", slotDir))
	case slotObstructed:
		return EnsureResult{}, obstructedSlotError(slotDir)
	case slotMissing:
		// Narrow window where an external actor cleared an obstruction; retry once.
		if retryErr := renameDir(tmpDir, slotDir); retryErr == nil {
			published = true
			return buildEnsureResult(pin, target, slotDir, false, false), nil
		} else {
			renameErr = retryErr
		}
		st2, st2Err := inspectSlot(slotDir, pin, target)
		switch st2 {
		case slotHealthyMatch:
			return buildEnsureResult(pin, target, slotDir, false, true), nil
		case slotDigestCollision:
			return EnsureResult{}, errcode.New(ErrChecksumMismatch, fmt.Sprintf("cache slot %s full digest collision after retry", slotDir))
		case slotObstructed:
			return EnsureResult{}, obstructedSlotError(slotDir)
		case slotIOError:
			return EnsureResult{}, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("inspect cache slot %s after rename retry", slotDir), st2Err)
		}
		return EnsureResult{}, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("atomic rename into cache slot %s failed", slotDir), renameErr)
	default: // slotIOError
		return EnsureResult{}, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("atomic rename into cache slot %s failed (inspect err: %v)", slotDir, stErr), renameErr)
	}
}

func buildEnsureResult(pin Pin, target Target, slotDir string, cacheHit, reusedWinner bool) EnsureResult {
	return EnsureResult{
		Track:                  pin.Track,
		Version:                pin.Version,
		SlotDir:                slotDir,
		BinaryPath:             filepath.Join(slotDir, target.BinaryName()),
		SkillMDPath:            filepath.Join(slotDir, "skill", "SKILL.md"),
		OpenAIYAMLPath:         filepath.Join(slotDir, "skill", "agents", "openai.yaml"),
		CacheHit:               cacheHit,
		ReusedContentionWinner: reusedWinner,
	}
}

func inspectSlot(slotDir string, pin Pin, target Target) (slotStatus, error) {
	fi, err := os.Lstat(slotDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return slotMissing, nil
		}
		return slotIOError, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return slotObstructed, nil
	}

	readyPath := filepath.Join(slotDir, ReadyFilename)
	rfi, err := os.Lstat(readyPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return slotObstructed, nil
		}
		return slotIOError, err
	}
	if !rfi.Mode().IsRegular() {
		return slotObstructed, nil
	}
	raw, err := os.ReadFile(readyPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return slotObstructed, nil
		}
		return slotIOError, err
	}
	var marker ReadyMarker
	if err := json.Unmarshal(raw, &marker); err != nil || marker.SchemaVersion != ReadySchemaVersion {
		return slotObstructed, nil
	}
	if marker.PinChecksumsSHA256 != pin.ChecksumsSHA256 {
		return slotDigestCollision, nil
	}
	if marker.Track != pin.Track ||
		marker.Version != pin.Version ||
		marker.GOOS != target.GOOS ||
		marker.GOARCH != target.GOARCH ||
		!config.IsLowerHexLen(marker.BinarySHA256, 64) ||
		!config.IsLowerHexLen(marker.SkillMDSHA256, 64) ||
		!config.IsLowerHexLen(marker.OpenAIYAMLSHA256, 64) {
		return slotObstructed, nil
	}

	// Verify required materialized files exist as regular files within size invariants.
	binSt, err := checkRegularFileBounds(filepath.Join(slotDir, target.BinaryName()), 1, MaxBinaryBytes)
	if binSt != slotHealthyMatch {
		return binSt, err
	}
	skillSt, err := checkRegularFileBounds(filepath.Join(slotDir, "skill", "SKILL.md"), 1, int64(skillassets.MaxSkillMDBytes-1))
	if skillSt != slotHealthyMatch {
		return skillSt, err
	}
	yamlSt, err := checkRegularFileBounds(filepath.Join(slotDir, "skill", "agents", "openai.yaml"), 1, MaxChecksumsBytes)
	if yamlSt != slotHealthyMatch {
		return yamlSt, err
	}
	return slotHealthyMatch, nil
}

func checkRegularFileBounds(path string, minSize, maxSize int64) (slotStatus, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return slotObstructed, nil
		}
		return slotIOError, err
	}
	if !fi.Mode().IsRegular() || fi.Size() < minSize || fi.Size() > maxSize {
		return slotObstructed, nil
	}
	return slotHealthyMatch, nil
}

func quotePOSIX(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func quotePowerShell(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func obstructedSlotError(slotDir string) error {
	isEmptyDir := false
	if fi, err := os.Lstat(slotDir); err == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
		if entries, err := os.ReadDir(slotDir); err == nil && len(entries) == 0 {
			isEmptyDir = true
		}
	}
	px := quotePOSIX(slotDir)
	ps := quotePowerShell(slotDir)
	var recovery string
	if isEmptyDir {
		recovery = fmt.Sprintf("empty directory obstructs atomic publish; remove with `rmdir %s` (POSIX) or `Remove-Item -LiteralPath %s` (PowerShell) and retry", px, ps)
	} else {
		recovery = fmt.Sprintf("unrecognized/incomplete entry obstructs atomic publish (preserved untouched); after confirming no custom files need keeping, remove with `rm -rf %s` (POSIX) or `Remove-Item -LiteralPath %s -Recurse -Force` (PowerShell) and retry", px, ps)
	}
	return errcode.New(errcode.ErrInternal, fmt.Sprintf("cache slot %s obstructed: %s (local to this slot; other versions/platforms/pins are unaffected)", slotDir, recovery))
}

func validateSkillDocs(docs SkillDocs) error {
	if len(docs.SkillMD) == 0 || len(docs.SkillMD) >= skillassets.MaxSkillMDBytes {
		return errcode.New(ErrBuildFailed, fmt.Sprintf("invalid target SKILL.md size %d (must be 1..%d bytes)", len(docs.SkillMD), skillassets.MaxSkillMDBytes-1))
	}
	if len(docs.OpenAIYAML) == 0 || int64(len(docs.OpenAIYAML)) > MaxChecksumsBytes {
		return errcode.New(ErrBuildFailed, fmt.Sprintf("invalid target agents/openai.yaml size %d (must be 1..%d bytes)", len(docs.OpenAIYAML), MaxChecksumsBytes))
	}
	return nil
}

func writeSlotDocsAndReady(tmpDir string, pin Pin, target Target, binSHA string, docs SkillDocs) error {
	skillPath := filepath.Join(tmpDir, "skill", "SKILL.md")
	yamlPath := filepath.Join(tmpDir, "skill", "agents", "openai.yaml")
	if err := os.MkdirAll(filepath.Dir(yamlPath), 0o755); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "create skill dir in temp slot", err)
	}
	if err := writeFileSynced(skillPath, docs.SkillMD, 0o644); err != nil {
		return err
	}
	if err := writeFileSynced(yamlPath, docs.OpenAIYAML, 0o644); err != nil {
		return err
	}
	marker := ReadyMarker{
		SchemaVersion:      ReadySchemaVersion,
		Track:              pin.Track,
		Version:            pin.Version,
		PinChecksumsSHA256: pin.ChecksumsSHA256,
		BinarySHA256:       binSHA,
		SkillMDSHA256:      SHA256Bytes(docs.SkillMD),
		OpenAIYAMLSHA256:   SHA256Bytes(docs.OpenAIYAML),
		GOOS:               target.GOOS,
		GOARCH:             target.GOARCH,
	}
	raw, err := json.MarshalIndent(marker, "", "  ")
	if err != nil {
		return errcode.Wrap(errcode.ErrInternal, "marshal .ready marker", err)
	}
	raw = append(raw, '\n')
	return writeFileSynced(filepath.Join(tmpDir, ReadyFilename), raw, 0o644)
}

func writeFileSynced(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("open %s for write", path), err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("write %s", path), err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("sync %s", path), err)
	}
	if err := f.Close(); err != nil {
		return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("close %s", path), err)
	}
	return nil
}

func copyFileSynced(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("open %s for copy", src), err)
	}
	defer in.Close()
	// Synchronize local creation/writing of an executable file with concurrent fork+exec
	// calls in this process so no forked child inherits an open writable fd (Linux ETXTBSY).
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	_, _, err = CopyToFileVerified(dst, perm, in, MaxBinaryBytes)
	return err
}

func createPrivateTempDir(slotParent string) (string, error) {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", errcode.Wrap(errcode.ErrInternal, "generate random temp suffix", err)
	}
	name := fmt.Sprintf(".tmp.%d.%s", os.Getpid(), hex.EncodeToString(rnd[:]))
	dir := filepath.Join(slotParent, name)
	if err := os.Mkdir(dir, 0o755); err != nil {
		return "", errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("create temp dir %s", dir), err)
	}
	return dir, nil
}

func recordMissingAncestors(cacheRoot, slotParent string) []string {
	cleanRoot := filepath.Clean(cacheRoot)
	cur := filepath.Clean(slotParent)
	var missing []string
	for {
		if _, err := os.Lstat(cur); errors.Is(err, os.ErrNotExist) {
			missing = append(missing, cur)
		} else {
			break
		}
		if cur == cleanRoot {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return missing
}

func cleanupCreatedEmptyAncestors(ancestors []string) {
	for _, dir := range ancestors {
		if err := os.Remove(dir); err != nil {
			break
		}
	}
}

func parseReleaseBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" {
		return nil, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid ReleaseBaseURL %q", raw))
	}
	switch u.Scheme {
	case "http", "https":
		if u.Host == "" {
			return nil, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("ReleaseBaseURL %q missing host", raw))
		}
		return u, nil
	case "file":
		if _, err := fileURLToPath(u); err != nil {
			return nil, err
		}
		return u, nil
	default:
		return nil, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("unsupported ReleaseBaseURL scheme %q", u.Scheme))
	}
}

func fileURLToPath(u *url.URL) (string, error) {
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("file:// URL must not specify remote host %q", u.Host))
	}
	p := u.Path
	if len(p) >= 3 && p[0] == '/' && isASCIIAlpha(p[1]) && p[2] == ':' {
		p = p[1:]
	}
	if p == "" {
		return "", errcode.New(errcode.ErrInvalidUsage, "file:// URL has empty path")
	}
	return filepath.FromSlash(p), nil
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func openAssetReader(ctx context.Context, client *http.Client, baseURL, assetName string) (io.ReadCloser, error) {
	u, err := parseReleaseBaseURL(baseURL)
	if err != nil {
		return nil, err
	}
	if u.Scheme == "file" {
		baseDir, err := fileURLToPath(u)
		if err != nil {
			return nil, err
		}
		f, err := os.Open(filepath.Join(baseDir, assetName))
		if err != nil {
			return nil, errcode.Wrap(ErrAssetFetchFailed, fmt.Sprintf("open file asset %s", assetName), err)
		}
		return f, nil
	}
	fullURL := strings.TrimRight(baseURL, "/") + "/" + assetName
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return nil, errcode.Wrap(ErrAssetFetchFailed, fmt.Sprintf("build request for %s", fullURL), err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errcode.Wrap(ErrAssetFetchFailed, fmt.Sprintf("fetch %s", fullURL), err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, errcode.New(ErrAssetFetchFailed, fmt.Sprintf("fetch %s returned HTTP %d", fullURL, resp.StatusCode))
	}
	return resp.Body, nil
}

func fetchBytes(ctx context.Context, client *http.Client, baseURL, assetName string, limit int64) ([]byte, error) {
	rc, err := openAssetReader(ctx, client, baseURL, assetName)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return ReadAllLimited(rc, limit)
}

func fetchToFile(ctx context.Context, client *http.Client, baseURL, assetName, dstPath string, perm os.FileMode, limit int64) (string, error) {
	rc, err := openAssetReader(ctx, client, baseURL, assetName)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	sum, _, err := CopyToFileVerified(dstPath, perm, rc, limit)
	return sum, err
}

func cleanGitEnv(base []string) []string {
	drop := map[string]struct{}{
		"GIT_DIR":                          {},
		"GIT_WORK_TREE":                    {},
		"GIT_INDEX_FILE":                   {},
		"GIT_OBJECT_DIRECTORY":             {},
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": {},
		"GIT_COMMON_DIR":                   {},
		"GIT_CONFIG_PARAMETERS":            {},
		"GIT_CONFIG_COUNT":                 {},
		"GIT_PREFIX":                       {},
	}
	out := make([]string, 0, len(base)+3)
	for _, kv := range base {
		if eq := strings.IndexByte(kv, '='); eq > 0 {
			if _, ok := drop[kv[:eq]]; ok {
				continue
			}
		}
		out = append(out, kv)
	}
	return mergeEnv(out, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "LC_ALL=C")
}

func runGitCmd(ctx context.Context, gitBin, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, gitBin, args...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func resolveSourceRepo(raw string) string {
	src := strings.TrimSpace(raw)
	if src == "" || filepath.IsAbs(src) || strings.Contains(src, "://") {
		return src
	}
	// Preserve SCP-like Git remotes (e.g. git@github.com:org/repo.git or host:repo.git),
	// which have ':' before any path separator.
	if colon := strings.IndexByte(src, ':'); colon >= 0 {
		slash := strings.IndexAny(src, `/\`)
		if slash < 0 || colon < slash {
			return src
		}
	}
	if abs, err := filepath.Abs(src); err == nil {
		return abs
	}
	return src
}

func buildSourceTrackOutsideCache(
	ctx context.Context,
	pin Pin,
	target Target,
	sourceRepo string,
	lookPath func(string) (string, error),
	selfCheck bool,
) (tmpRoot, builtBin, binSHA string, docs SkillDocs, err error) {
	sourceRepo = resolveSourceRepo(sourceRepo)
	// Never look up or fall back to PATH mdf.
	goBin, goErr := lookPath("go")
	if goErr != nil {
		return "", "", "", SkillDocs{}, errcode.Wrap(ErrToolchainMissing, "source track requires 'go' in PATH", goErr)
	}
	gitBin, gitErr := lookPath("git")
	if gitErr != nil {
		return "", "", "", SkillDocs{}, errcode.Wrap(ErrToolchainMissing, "source track requires 'git' in PATH", gitErr)
	}

	tmpRoot, err = os.MkdirTemp("", "mdf-dist-src-*")
	if err != nil {
		return "", "", "", SkillDocs{}, errcode.Wrap(errcode.ErrInternal, "create temp dir for source build", err)
	}
	cleanupOnErr := func() { _ = os.RemoveAll(tmpRoot) }

	srcWorkDir := filepath.Join(tmpRoot, "repo")
	srcOutDir := filepath.Join(tmpRoot, "out")
	if err = os.MkdirAll(srcWorkDir, 0o755); err != nil {
		cleanupOnErr()
		return "", "", "", SkillDocs{}, errcode.Wrap(errcode.ErrInternal, "create source repo temp dir", err)
	}
	if err = os.MkdirAll(srcOutDir, 0o755); err != nil {
		cleanupOnErr()
		return "", "", "", SkillDocs{}, errcode.Wrap(errcode.ErrInternal, "create source out temp dir", err)
	}

	gitEnv := cleanGitEnv(os.Environ())
	if _, err = runGitCmd(ctx, gitBin, srcWorkDir, gitEnv, "init"); err != nil {
		cleanupOnErr()
		return "", "", "", SkillDocs{}, errcode.Wrap(ErrSourceRevMismatch, "git init failed", err)
	}
	if _, fetchErr := runGitCmd(ctx, gitBin, srcWorkDir, gitEnv, "fetch", "--depth=1", "--no-tags", "--", sourceRepo, pin.Version); fetchErr != nil {
		// Fallback for local/file repos that do not enable uploadpack.allowReachableSHA1InWant.
		_ = os.RemoveAll(srcWorkDir)
		if _, cloneErr := runGitCmd(ctx, gitBin, tmpRoot, gitEnv, "clone", "--no-checkout", "--no-tags", "--", sourceRepo, srcWorkDir); cloneErr != nil {
			cleanupOnErr()
			return "", "", "", SkillDocs{}, errcode.Wrap(ErrSourceRevMismatch, fmt.Sprintf("unable to fetch commit %s from %s", pin.Version, sourceRepo), cloneErr)
		}
	}
	if _, coErr := runGitCmd(ctx, gitBin, srcWorkDir, gitEnv, "checkout", "--detach", "--force", pin.Version+"^{commit}"); coErr != nil {
		cleanupOnErr()
		return "", "", "", SkillDocs{}, errcode.Wrap(ErrSourceRevMismatch, fmt.Sprintf("git checkout %s failed", pin.Version), coErr)
	}
	gotRev, revErr := runGitCmd(ctx, gitBin, srcWorkDir, gitEnv, "rev-parse", "--verify", "HEAD^{commit}")
	if revErr != nil || gotRev != pin.Version {
		cleanupOnErr()
		return "", "", "", SkillDocs{}, errcode.New(ErrSourceRevMismatch, fmt.Sprintf("checked-out HEAD %q != pinned commit %q", gotRev, pin.Version))
	}

	skillMD, err := os.ReadFile(filepath.Join(srcWorkDir, "skills", "mdf", "SKILL.md"))
	if err != nil {
		cleanupOnErr()
		return "", "", "", SkillDocs{}, errcode.Wrap(ErrBuildFailed, "read skills/mdf/SKILL.md from checked-out source", err)
	}
	openAIYAML, err := os.ReadFile(filepath.Join(srcWorkDir, "skills", "mdf", "agents", "openai.yaml"))
	if err != nil {
		cleanupOnErr()
		return "", "", "", SkillDocs{}, errcode.Wrap(ErrBuildFailed, "read skills/mdf/agents/openai.yaml from checked-out source", err)
	}
	docs = SkillDocs{SkillMD: skillMD, OpenAIYAML: openAIYAML}
	if err = validateSkillDocs(docs); err != nil {
		cleanupOnErr()
		return "", "", "", SkillDocs{}, err
	}

	builtBin = filepath.Join(srcOutDir, target.BinaryName())
	buildEnv := mergeEnv(gitEnv,
		"CGO_ENABLED=0",
		"GOOS="+target.GOOS,
		"GOARCH="+target.GOARCH,
	)
	if err = runGoBuildWithBin(ctx, goBin, buildEnv, srcWorkDir, "build", "-trimpath", "-buildvcs=true", "-ldflags=-s -w", "-o", builtBin, "./cmd/mdf"); err != nil {
		cleanupOnErr()
		return "", "", "", SkillDocs{}, err
	}
	if err = InspectBinaryFormat(builtBin, BinaryExpectation{
		Target:          target,
		AllowMissingVCS: false,
		WantRevision:    pin.Version,
		RequireCleanVCS: true,
	}); err != nil {
		cleanupOnErr()
		return "", "", "", SkillDocs{}, err
	}
	if selfCheck && target == HostTarget() {
		if err = runSelfCheck(ctx, builtBin); err != nil {
			cleanupOnErr()
			return "", "", "", SkillDocs{}, err
		}
	}
	binSHA, _, err = SHA256File(builtBin)
	if err != nil {
		cleanupOnErr()
		return "", "", "", SkillDocs{}, err
	}
	return tmpRoot, builtBin, binSHA, docs, nil
}
