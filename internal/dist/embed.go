package dist

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	skillassets "github.com/no7mks/mdf/skills/mdf"
)

const (
	// DefaultReleaseURLPrefix is the official GitHub Releases download base URL prefix.
	DefaultReleaseURLPrefix = "https://github.com/no7mks/mdf/releases/download"
	// DefaultLatestReleaseAPIURL is the official GitHub Releases latest stable endpoint.
	DefaultLatestReleaseAPIURL = "https://api.github.com/repos/no7mks/mdf/releases/latest"
	// DefaultSourceRepoURL is the official GitHub source repository URL for source-track builds.
	DefaultSourceRepoURL = "https://github.com/no7mks/mdf.git"

	bootVersionPlaceholder   = "__MDF_VERSION__"
	bootChecksumsPlaceholder = "__MDF_CHECKSUMS_SHA256__"
)

// TargetAssets holds the embedded target-version skill, bootstrapper, and CI workflow templates.
type TargetAssets struct {
	SkillMD        []byte
	OpenAIYAML     []byte
	BootShTemplate []byte
	CIHeadlessYML  []byte
}

// CurrentEmbeddedAssets returns copies of the assets embedded into the running mdf binary.
func CurrentEmbeddedAssets() TargetAssets {
	return TargetAssets{
		SkillMD:        append([]byte(nil), skillassets.SkillMD...),
		OpenAIYAML:     append([]byte(nil), skillassets.OpenAIYAML...),
		BootShTemplate: append([]byte(nil), skillassets.BootSh...),
		CIHeadlessYML:  append([]byte(nil), skillassets.CIHeadlessYML...),
	}
}

// ValidateTargetAssets enforces size and placeholder invariants on exported target assets.
func ValidateTargetAssets(a TargetAssets) error {
	if err := validateSkillDocs(SkillDocs{SkillMD: a.SkillMD, OpenAIYAML: a.OpenAIYAML}); err != nil {
		return err
	}
	if len(a.BootShTemplate) == 0 || int64(len(a.BootShTemplate)) > MaxChecksumsBytes {
		return errcode.New(ErrBuildFailed, fmt.Sprintf("invalid target boot.sh size %d", len(a.BootShTemplate)))
	}
	if strings.Count(string(a.BootShTemplate), bootVersionPlaceholder) != 1 ||
		strings.Count(string(a.BootShTemplate), bootChecksumsPlaceholder) != 1 {
		return errcode.New(ErrBuildFailed, "target boot.sh template missing unique version/checksums placeholders")
	}
	if len(a.CIHeadlessYML) == 0 || int64(len(a.CIHeadlessYML)) > MaxChecksumsBytes {
		return errcode.New(ErrBuildFailed, fmt.Sprintf("invalid target ci-headless.yml size %d", len(a.CIHeadlessYML)))
	}
	return nil
}

// ExportAssetsToDir writes embedded assets into outDir. When pin is non-nil, only the 3 rendered
// thin-entry files (SKILL.md, agents/openai.yaml, boot.sh) are emitted for CI verification;
// when pin is nil, all 4 raw templates (including ci-headless.yml) are emitted for init/upgrade.
func ExportAssetsToDir(outDir string, assets TargetAssets, pin *Pin) error {
	if strings.TrimSpace(outDir) == "" {
		return errcode.New(errcode.ErrInvalidUsage, "out-dir must be non-empty")
	}
	if err := ValidateTargetAssets(assets); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(outDir, "agents"), 0o755); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "create export output directory", err)
	}

	bootSh := assets.BootShTemplate
	if pin != nil {
		var err error
		bootSh, err = RenderBootSh(assets.BootShTemplate, *pin)
		if err != nil {
			return err
		}
	}

	if err := writeFileSynced(filepath.Join(outDir, "SKILL.md"), assets.SkillMD, 0o644); err != nil {
		return err
	}
	if err := writeFileSynced(filepath.Join(outDir, "agents", "openai.yaml"), assets.OpenAIYAML, 0o644); err != nil {
		return err
	}
	if err := writeFileSynced(filepath.Join(outDir, "boot.sh"), bootSh, 0o755); err != nil {
		return err
	}
	if pin == nil {
		if err := writeFileSynced(filepath.Join(outDir, "ci-headless.yml"), assets.CIHeadlessYML, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// ExportAssetsFromBinary invokes a verified target mdf binary's hidden `__dist export-assets`
// subcommand inside an isolated config directory and validates the exported templates.
func ExportAssetsFromBinary(ctx context.Context, verifiedBinPath string) (TargetAssets, error) {
	if strings.TrimSpace(verifiedBinPath) == "" {
		return TargetAssets{}, errcode.New(errcode.ErrInvalidUsage, "verifiedBinPath must be non-empty")
	}
	isoRoot, err := os.MkdirTemp("", "mdf-export-assets-*")
	if err != nil {
		return TargetAssets{}, errcode.Wrap(errcode.ErrInternal, "create temp dir for asset export", err)
	}
	defer os.RemoveAll(isoRoot)

	cfgDir := filepath.Join(isoRoot, "cfg")
	outDir := filepath.Join(isoRoot, "out")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		return TargetAssets{}, errcode.Wrap(errcode.ErrInternal, "create isolated config dir", err)
	}

	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(runCtx, verifiedBinPath, "__dist", "export-assets", "--out-dir", outDir)
	cmd.Env = mergeEnv(os.Environ(),
		"MDF_CONFIG_HOME="+cfgDir,
		"XDG_CONFIG_HOME="+cfgDir,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return TargetAssets{}, errcode.Wrap(ErrBuildFailed, fmt.Sprintf("export assets from %s failed: %s", verifiedBinPath, strings.TrimSpace(string(out))), err)
	}

	readBounded := func(rel string, limit int64) ([]byte, error) {
		f, err := os.Open(filepath.Join(outDir, filepath.FromSlash(rel)))
		if err != nil {
			return nil, errcode.Wrap(ErrBuildFailed, fmt.Sprintf("read exported %s", rel), err)
		}
		defer f.Close()
		data, err := ReadAllLimited(f, limit)
		if err != nil {
			return nil, errcode.Wrap(ErrBuildFailed, fmt.Sprintf("read exported %s", rel), err)
		}
		return data, nil
	}

	skillMD, err := readBounded("SKILL.md", int64(skillassets.MaxSkillMDBytes-1))
	if err != nil {
		return TargetAssets{}, err
	}
	openAIYAML, err := readBounded("agents/openai.yaml", MaxChecksumsBytes)
	if err != nil {
		return TargetAssets{}, err
	}
	bootSh, err := readBounded("boot.sh", MaxChecksumsBytes)
	if err != nil {
		return TargetAssets{}, err
	}
	ciYML, err := readBounded("ci-headless.yml", MaxChecksumsBytes)
	if err != nil {
		return TargetAssets{}, err
	}

	assets := TargetAssets{
		SkillMD:        skillMD,
		OpenAIYAML:     openAIYAML,
		BootShTemplate: bootSh,
		CIHeadlessYML:  ciYML,
	}
	if err := ValidateTargetAssets(assets); err != nil {
		return TargetAssets{}, err
	}
	return assets, nil
}

// BinaryExportTargetDocs adapts ExportAssetsFromBinary to EnsureOptions.ResolveTargetDocs.
func BinaryExportTargetDocs(ctx context.Context, verifiedBinPath string, _ Target) (SkillDocs, error) {
	assets, err := ExportAssetsFromBinary(ctx, verifiedBinPath)
	if err != nil {
		return SkillDocs{}, err
	}
	return SkillDocs{
		SkillMD:    assets.SkillMD,
		OpenAIYAML: assets.OpenAIYAML,
	}, nil
}

func pinAnchorVersion(pin Pin) string {
	if pin.RawVersion != "" {
		return pin.RawVersion
	}
	return pin.Version
}

// RenderBootSh renders boot.sh placeholders for pin and verifies ExtractBootShPin round-trips cleanly.
func RenderBootSh(tmpl []byte, pin Pin) ([]byte, error) {
	ver := pinAnchorVersion(pin)
	if err := config.ValidatePinPairFormat(ver, pin.ChecksumsSHA256); err != nil {
		return nil, err
	}
	s := string(tmpl)
	if strings.Count(s, bootVersionPlaceholder) != 1 || strings.Count(s, bootChecksumsPlaceholder) != 1 {
		return nil, errcode.New(ErrBuildFailed, "boot.sh template missing unique placeholders")
	}
	rendered := strings.Replace(s, bootVersionPlaceholder, ver, 1)
	rendered = strings.Replace(rendered, bootChecksumsPlaceholder, pin.ChecksumsSHA256, 1)
	gotVer, gotSum, ok := config.ExtractBootShPin(rendered)
	if !ok || gotVer != ver || gotSum != pin.ChecksumsSHA256 {
		return nil, errcode.New(ErrBuildFailed, "rendered boot.sh failed ExtractBootShPin self-check")
	}
	return []byte(rendered), nil
}

// RenderUnpinnedRepoConfig generates a minimal unpinned .mdf/config.yaml containing only trunk and merge_mode.
func RenderUnpinnedRepoConfig(trunk, mergeMode string) ([]byte, error) {
	if strings.TrimSpace(trunk) == "" {
		trunk = "main"
	}
	if err := config.ValidateTargetRef(trunk); err != nil {
		return nil, err
	}
	if strings.TrimSpace(mergeMode) == "" {
		mergeMode = "pr"
	}
	if mergeMode != "pr" && mergeMode != "local" {
		return nil, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("merge-mode must be 'pr' or 'local', got %q", mergeMode))
	}
	out := []byte(fmt.Sprintf("trunk: %s\nmerge_mode: %s\n", trunk, mergeMode))
	if _, err := config.ParseRepoConfigBytes(out); err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateRepoConfigPin updates or inserts top-level unindented mdf_version and mdf_checksums_sha256
// in existing .mdf/config.yaml bytes without disturbing comments, blank lines, or other settings.
// When existing is nil, generates a minimal pinned config using defaultTrunk and defaultMergeMode.
func UpdateRepoConfigPin(existing []byte, pin Pin, defaultTrunk, defaultMergeMode string) ([]byte, error) {
	ver := pin.Version
	if err := config.ValidatePinPairFormat(ver, pin.ChecksumsSHA256); err != nil {
		return nil, err
	}
	if existing == nil {
		if strings.TrimSpace(defaultTrunk) == "" {
			defaultTrunk = "main"
		}
		if err := config.ValidateTargetRef(defaultTrunk); err != nil {
			return nil, err
		}
		if strings.TrimSpace(defaultMergeMode) == "" {
			defaultMergeMode = "pr"
		}
		if defaultMergeMode != "pr" && defaultMergeMode != "local" {
			return nil, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("merge-mode must be 'pr' or 'local', got %q", defaultMergeMode))
		}
		out := []byte(fmt.Sprintf("mdf_version: %q\nmdf_checksums_sha256: %q\ntrunk: %s\nmerge_mode: %s\n",
			ver, pin.ChecksumsSHA256, defaultTrunk, defaultMergeMode))
		if _, err := config.ParseRepoConfigBytes(out); err != nil {
			return nil, err
		}
		return out, nil
	}

	beforeCfg, err := config.ParseRepoConfigBytes(existing)
	if err != nil {
		return nil, err
	}

	nl := "\n"
	if bytes.Contains(existing, []byte("\r\n")) {
		nl = "\r\n"
	}
	normalized := strings.ReplaceAll(string(existing), "\r\n", "\n")
	trailingNL := strings.HasSuffix(normalized, "\n")
	if trailingNL {
		normalized = strings.TrimSuffix(normalized, "\n")
	}
	var lines []string
	if normalized != "" {
		lines = strings.Split(normalized, "\n")
	}

	verLine := fmt.Sprintf("mdf_version: %q", ver)
	sumLine := fmt.Sprintf("mdf_checksums_sha256: %q", pin.ChecksumsSHA256)

	verIdx := -1
	sumIdx := -1
	for i, line := range lines {
		if strings.HasPrefix(line, "mdf_version:") {
			lines[i] = verLine
			verIdx = i
		} else if strings.HasPrefix(line, "mdf_checksums_sha256:") {
			lines[i] = sumLine
			sumIdx = i
		}
	}

	// Insert missing pin keys at top (after leading comment/blank/document-start lines).
	insertAt := 0
	for insertAt < len(lines) {
		t := strings.TrimSpace(lines[insertAt])
		if t == "" || strings.HasPrefix(t, "#") || t == "---" {
			insertAt++
			continue
		}
		break
	}
	var toInsert []string
	if verIdx < 0 {
		toInsert = append(toInsert, verLine)
	}
	if sumIdx < 0 {
		toInsert = append(toInsert, sumLine)
	}
	if len(toInsert) > 0 {
		updated := make([]string, 0, len(lines)+len(toInsert))
		updated = append(updated, lines[:insertAt]...)
		updated = append(updated, toInsert...)
		updated = append(updated, lines[insertAt:]...)
		lines = updated
	}

	outStr := strings.Join(lines, nl) + nl
	out := []byte(outStr)

	afterCfg, err := config.ParseRepoConfigBytes(out)
	if err != nil {
		return nil, errcode.Wrap(errcode.ErrInternal, "re-parse updated .mdf/config.yaml", err)
	}
	if afterCfg.MDFVersion != ver || afterCfg.MDFChecksumsSHA256 != pin.ChecksumsSHA256 {
		return nil, errcode.New(errcode.ErrInternal, "updated .mdf/config.yaml pin readback mismatch")
	}
	if !equalRepoConfigIgnoringPin(beforeCfg, afterCfg) {
		return nil, errcode.New(errcode.ErrInternal, "updated .mdf/config.yaml altered non-pin configuration fields")
	}
	return out, nil
}

func equalRepoConfigIgnoringPin(a, b config.RepoConfig) bool {
	a.Present, b.Present = false, false
	a.MDFVersion, b.MDFVersion = "", ""
	a.MDFChecksumsSHA256, b.MDFChecksumsSHA256 = "", ""
	return reflect.DeepEqual(a, b)
}

var managedGitignoreEntries = []string{
	"/.mdf/tmp/",
	"/.test-reports/",
}

// EnsureManagedGitignore idempotently ensures root .gitignore contains /.mdf/tmp/ and /.test-reports/,
// preserving all existing lines and formatting unchanged.
func EnsureManagedGitignore(existing []byte) []byte {
	seen := make(map[string]struct{})
	if len(existing) > 0 {
		for _, raw := range strings.Split(strings.ReplaceAll(string(existing), "\r\n", "\n"), "\n") {
			seen[strings.TrimSpace(raw)] = struct{}{}
		}
	}
	var missing []string
	for _, entry := range managedGitignoreEntries {
		if _, ok := seen[entry]; !ok {
			missing = append(missing, entry)
		}
	}
	if len(missing) == 0 {
		return existing
	}

	nl := "\n"
	if bytes.Contains(existing, []byte("\r\n")) {
		nl = "\r\n"
	}
	var buf bytes.Buffer
	buf.Write(existing)
	if len(existing) > 0 && !bytes.HasSuffix(existing, []byte("\n")) {
		buf.WriteString(nl)
	}
	for _, entry := range missing {
		buf.WriteString(entry)
		buf.WriteString(nl)
	}
	return buf.Bytes()
}

// StageSlotOptions configures StageSlot, invoked by boot.sh via `__dist stage-slot`.
type StageSlotOptions struct {
	Dir                  string
	Track                Track
	Version              string
	ChecksumsSHA256      string
	ExpectedBinarySHA256 string // optional; verified when non-empty (required for release track)
	Target               Target
	PublishTo            string // optional; when non-empty (POSIX boot.sh), atomically renames Dir -> PublishTo
}

// StageSlot validates the staged binary inside opts.Dir, materializes embedded skill docs and .ready,
// and optionally atomically publishes opts.Dir into opts.PublishTo with lock-free contention reuse.
func StageSlot(opts StageSlotOptions) error {
	if strings.TrimSpace(opts.Dir) == "" {
		return errcode.New(errcode.ErrInvalidUsage, "--dir must be non-empty")
	}
	if err := opts.Target.Validate(); err != nil {
		return err
	}
	pin, err := ParsePin(opts.Version, opts.ChecksumsSHA256)
	if err != nil {
		return err
	}
	if opts.Track != "" && opts.Track != pin.Track {
		return errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("--track %q does not match pin track %q", opts.Track, pin.Track))
	}

	binPath := filepath.Join(opts.Dir, opts.Target.BinaryName())
	if err := InspectBinaryFormat(binPath, BinaryExpectation{
		Target:          opts.Target,
		AllowMissingVCS: false,
	}); err != nil {
		return err
	}
	gotBinSHA, _, err := SHA256File(binPath)
	if err != nil {
		return err
	}
	if opts.ExpectedBinarySHA256 != "" && gotBinSHA != opts.ExpectedBinarySHA256 {
		return errcode.New(ErrChecksumMismatch, fmt.Sprintf("staged binary sha256 %s != expected %s", gotBinSHA, opts.ExpectedBinarySHA256))
	}

	assets := CurrentEmbeddedAssets()
	docs := SkillDocs{SkillMD: assets.SkillMD, OpenAIYAML: assets.OpenAIYAML}
	if err := validateSkillDocs(docs); err != nil {
		return err
	}
	if err := writeSlotDocsAndReady(opts.Dir, pin, opts.Target, gotBinSHA, docs); err != nil {
		return err
	}

	if strings.TrimSpace(opts.PublishTo) == "" {
		return nil
	}

	slotDir := filepath.Clean(opts.PublishTo)
	st, stErr := inspectSlot(slotDir, pin, opts.Target)
	switch st {
	case slotHealthyMatch:
		_ = os.RemoveAll(opts.Dir)
		return nil
	case slotDigestCollision:
		return errcode.New(ErrChecksumMismatch, fmt.Sprintf("cache slot %s full digest collision with existing healthy slot", slotDir))
	case slotObstructed:
		return obstructedSlotError(slotDir)
	case slotIOError:
		return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("inspect cache slot %s before publish", slotDir), stErr)
	}

	renameErr := renameDir(opts.Dir, slotDir)
	if renameErr == nil {
		return nil
	}

	st, stErr = inspectSlot(slotDir, pin, opts.Target)
	switch st {
	case slotHealthyMatch:
		_ = os.RemoveAll(opts.Dir)
		return nil
	case slotDigestCollision:
		return errcode.New(ErrChecksumMismatch, fmt.Sprintf("cache slot %s full digest collision after publish contention", slotDir))
	case slotObstructed:
		return obstructedSlotError(slotDir)
	case slotMissing:
		if retryErr := renameDir(opts.Dir, slotDir); retryErr == nil {
			return nil
		} else {
			renameErr = retryErr
		}
		st2, st2Err := inspectSlot(slotDir, pin, opts.Target)
		switch st2 {
		case slotHealthyMatch:
			_ = os.RemoveAll(opts.Dir)
			return nil
		case slotDigestCollision:
			return errcode.New(ErrChecksumMismatch, fmt.Sprintf("cache slot %s full digest collision after publish retry", slotDir))
		case slotObstructed:
			return obstructedSlotError(slotDir)
		case slotIOError:
			return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("inspect cache slot %s after publish retry", slotDir), st2Err)
		}
		return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("atomic publish into cache slot %s failed", slotDir), renameErr)
	default:
		return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("atomic publish into cache slot %s failed (inspect err: %v)", slotDir, stErr), renameErr)
	}
}

// --- Transactional multi-file atomic commit & rollback helper ---

type txFileOp struct {
	RelPath string
	Data    []byte
	Perm    os.FileMode
}

type txFileSnapshot struct {
	FullPath   string
	Existed    bool
	IsSymlink  bool
	LinkTarget string
	Perm       os.FileMode
	Data       []byte
}

// SnapshotRepoPaths captures pre-change snapshots of repo-relative paths and missing
// ancestor directories, returning an atomic rollback closure that restores files/symlinks
// (via same-directory temp+rename) and removes newly created empty ancestor directories.
func SnapshotRepoPaths(repoRoot string, relPaths []string) (func(), error) {
	_, rollback, err := snapshotRepoPaths(repoRoot, relPaths)
	return rollback, err
}

func snapshotRepoPaths(repoRoot string, relPaths []string) ([]txFileSnapshot, func(), error) {
	snaps := make([]txFileSnapshot, len(relPaths))
	var createdDirs []string
	seenCreatedDir := make(map[string]struct{})
	cleanRoot := filepath.Clean(repoRoot)

	for i, rel := range relPaths {
		full := filepath.Join(repoRoot, filepath.FromSlash(rel))
		snap := txFileSnapshot{FullPath: full}
		fi, statErr := os.Lstat(full)
		if statErr == nil {
			if fi.IsDir() {
				return nil, nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("cannot overwrite directory at %s", rel))
			}
			snap.Existed = true
			snap.Perm = fi.Mode().Perm()
			if fi.Mode()&os.ModeSymlink != 0 {
				snap.IsSymlink = true
				target, rErr := os.Readlink(full)
				if rErr != nil {
					return nil, nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("readlink %s", rel), rErr)
				}
				snap.LinkTarget = target
			} else {
				data, rErr := os.ReadFile(full)
				if rErr != nil {
					return nil, nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("snapshot %s", rel), rErr)
				}
				snap.Data = data
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return nil, nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("stat %s", rel), statErr)
		}
		snaps[i] = snap

		for _, dir := range recordMissingAncestors(repoRoot, filepath.Dir(full)) {
			if dir == cleanRoot {
				continue
			}
			if _, ok := seenCreatedDir[dir]; !ok {
				seenCreatedDir[dir] = struct{}{}
				createdDirs = append(createdDirs, dir)
			}
		}
	}
	// Sort createdDirs deepest-first for safe empty-dir cleanup.
	sort.Slice(createdDirs, func(i, j int) bool { return len(createdDirs[i]) > len(createdDirs[j]) })

	rollback := func() {
		for _, snap := range snaps {
			if !snap.Existed {
				_ = os.Remove(snap.FullPath)
				continue
			}
			if snap.IsSymlink {
				_ = os.Remove(snap.FullPath)
				_ = os.Symlink(snap.LinkTarget, snap.FullPath)
				continue
			}
			_ = os.MkdirAll(filepath.Dir(snap.FullPath), 0o755)
			tmpRestore, tErr := writeSameDirTemp(snap.FullPath, snap.Data, snap.Perm)
			if tErr == nil {
				if rErr := os.Rename(tmpRestore, snap.FullPath); rErr != nil {
					_ = os.Remove(tmpRestore)
					_ = os.WriteFile(snap.FullPath, snap.Data, snap.Perm)
				}
			} else {
				_ = os.WriteFile(snap.FullPath, snap.Data, snap.Perm)
			}
		}
		for _, dir := range createdDirs {
			_ = os.Remove(dir)
		}
	}
	return snaps, rollback, nil
}

func commitFileTransaction(repoRoot string, ops []txFileOp, hook func(idx int, relPath string) error) (rollback func(), err error) {
	sorted := append([]txFileOp(nil), ops...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].RelPath < sorted[j].RelPath })

	relPaths := make([]string, len(sorted))
	for i, op := range sorted {
		relPaths[i] = op.RelPath
	}
	snaps, baseRollback, err := snapshotRepoPaths(repoRoot, relPaths)
	if err != nil {
		return nil, err
	}

	stagedPaths := make([]string, len(sorted))
	cleanupStaged := func() {
		for _, sp := range stagedPaths {
			if sp != "" {
				_ = os.Remove(sp)
			}
		}
	}

	doRollback := func() {
		cleanupStaged()
		baseRollback()
	}

	for i, op := range sorted {
		full := snaps[i].FullPath
		if mkErr := os.MkdirAll(filepath.Dir(full), 0o755); mkErr != nil {
			doRollback()
			return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("mkdir for %s", op.RelPath), mkErr)
		}
		tmpPath, wErr := writeSameDirTemp(full, op.Data, op.Perm)
		if wErr != nil {
			doRollback()
			return nil, wErr
		}
		stagedPaths[i] = tmpPath
	}

	for i, op := range sorted {
		if hook != nil {
			if hErr := hook(i, op.RelPath); hErr != nil {
				doRollback()
				if _, ok := errcode.CodeOf(hErr); ok {
					return nil, hErr
				}
				return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("commit %s failed", op.RelPath), hErr)
			}
		}
		if rErr := os.Rename(stagedPaths[i], snaps[i].FullPath); rErr != nil {
			doRollback()
			return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("rename staged %s", op.RelPath), rErr)
		}
		stagedPaths[i] = ""
	}

	return doRollback, nil
}

func writeSameDirTemp(targetPath string, data []byte, perm os.FileMode) (string, error) {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", errcode.Wrap(errcode.ErrInternal, "generate temp filename entropy", err)
	}
	dir := filepath.Dir(targetPath)
	base := filepath.Base(targetPath)
	tmpPath := filepath.Join(dir, fmt.Sprintf(".%s.tmp.%d.%s", base, os.Getpid(), hex.EncodeToString(rnd[:])))
	if err := writeFileSynced(tmpPath, data, perm); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := os.Chmod(tmpPath, perm); err != nil {
		_ = os.Remove(tmpPath)
		return "", errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("chmod %s", tmpPath), err)
	}
	return tmpPath, nil
}

// FileMatchesBytes reports whether path is an existing regular file whose contents equal want.
func FileMatchesBytes(path string, want []byte) bool {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	got, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return bytes.Equal(got, want)
}

func verifyManagedThinEntryOnDisk(repoRoot string, pin Pin) error {
	cfg, err := config.LoadRepoConfig(repoRoot)
	if err != nil {
		return err
	}
	thin, err := config.InspectThinEntry(repoRoot)
	if err != nil {
		return err
	}
	if err := config.ValidateSymmetricPin(cfg, thin); err != nil {
		return err
	}
	if cfg.MDFVersion != pin.Version || cfg.MDFChecksumsSHA256 != pin.ChecksumsSHA256 {
		return errcode.New(errcode.ErrPinMismatch, "post-commit pin readback mismatch")
	}
	for _, rel := range []string{
		".agents/skills/mdf/SKILL.md",
		".agents/skills/mdf/agents/openai.yaml",
		".agents/skills/mdf/boot.sh",
	} {
		full := filepath.Join(repoRoot, filepath.FromSlash(rel))
		fi, err := os.Lstat(full)
		if err != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 {
			return errcode.New(errcode.ErrInternal, fmt.Sprintf("post-commit verification failed: %s missing or empty", rel))
		}
	}
	return nil
}

func defaultReleaseURL(canonVer, override string) string {
	if strings.TrimSpace(override) != "" {
		return strings.TrimRight(strings.TrimSpace(override), "/")
	}
	return DefaultReleaseURLPrefix + "/" + canonVer
}

func defaultSourceRepo(override string) string {
	if strings.TrimSpace(override) != "" {
		return strings.TrimSpace(override)
	}
	return DefaultSourceRepoURL
}

type planTargetOptions struct {
	Track          Track
	DefaultTrack   Track
	Version        string
	ReleaseBaseURL string
	SourceRepo     string
	HTTPClient     *http.Client
	LookPath       func(string) (string, error)
}

func resolvePlanTarget(ctx context.Context, opts planTargetOptions) (Track, string, string, error) {
	rawVer := strings.TrimSpace(opts.Version)
	relBase := strings.TrimSpace(opts.ReleaseBaseURL)
	track := opts.Track

	if track != "" && track != TrackRelease && track != TrackSource {
		return "", "", "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid track %q (expected %q or %q)", track, TrackRelease, TrackSource))
	}
	if track == "" {
		switch {
		case config.IsLowerHexLen(rawVer, 40):
			track = TrackSource
		case rawVer != "":
			if _, ok := config.ParseStrictSemVer(rawVer); ok {
				track = TrackRelease
			} else if opts.DefaultTrack == TrackSource {
				track = TrackSource
			} else {
				return "", "", "", errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("invalid --version %q (expected strict SemVer 2.0 without +build, 40-char lowercase hex SHA, or explicit --source-repo <repo> for source ref)", rawVer))
			}
		case opts.DefaultTrack != "":
			track = opts.DefaultTrack
		default:
			track = TrackRelease
		}
	}

	if track == TrackSource {
		if opts.Track == TrackSource && relBase != "" {
			return "", "", "", errcode.New(errcode.ErrInvalidUsage, "--release-base-url cannot be combined with source track target")
		}
		sha, err := resolveSourcePlanTarget(ctx, rawVer, opts.SourceRepo, opts.LookPath)
		if err != nil {
			return "", "", "", err
		}
		return TrackSource, sha, "source:" + sha, nil
	}

	if config.IsLowerHexLen(rawVer, 40) {
		return "", "", "", errcode.New(errcode.ErrInvalidUsage, "--release-base-url cannot be combined with 40-char source commit SHA")
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}

	var canonVer string
	if rawVer == "" {
		if relBase != "" {
			return "", "", "", errcode.New(errcode.ErrInvalidUsage, "custom --release-base-url has no stable release metadata; pass explicit --version <ver>")
		}
		var err error
		canonVer, err = resolveLatestOfficialRelease(ctx, client)
		if err != nil {
			return "", "", "", err
		}
	} else {
		var ok bool
		canonVer, ok = config.ParseStrictSemVer(rawVer)
		if !ok {
			return "", "", "", errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("invalid --version %q (expected strict SemVer 2.0 without +build or 40-char lowercase hex SHA)", rawVer))
		}
	}

	baseURL := defaultReleaseURL(canonVer, relBase)
	raw, err := fetchBytes(ctx, client, baseURL, ChecksumsFilename, MaxChecksumsBytes)
	if err != nil {
		return "", "", "", err
	}
	if _, err := ParseChecksums(raw); err != nil {
		return "", "", "", err
	}
	return TrackRelease, canonVer, SHA256Bytes(raw), nil
}

func resolveLatestOfficialRelease(ctx context.Context, client *http.Client) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, DefaultLatestReleaseAPIURL, nil)
	if err != nil {
		return "", errcode.Wrap(ErrAssetFetchFailed, "build latest release request", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "mdf")
	resp, err := client.Do(req)
	if err != nil {
		return "", errcode.Wrap(ErrAssetFetchFailed, fmt.Sprintf("fetch %s", DefaultLatestReleaseAPIURL), err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return "", errcode.New(errcode.ErrTargetNotFound, "no official latest stable release published (pass explicit --version <ver> or --source-repo <repo>)")
	}
	if resp.StatusCode != http.StatusOK {
		return "", errcode.New(ErrAssetFetchFailed, fmt.Sprintf("fetch %s returned HTTP %d", DefaultLatestReleaseAPIURL, resp.StatusCode))
	}
	body, err := ReadAllLimited(resp.Body, MaxChecksumsBytes)
	if err != nil {
		return "", err
	}
	var payload struct {
		TagName    string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", errcode.Wrap(ErrAssetFetchFailed, "parse official latest release JSON", err)
	}
	if payload.Draft || payload.Prerelease {
		return "", errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("official latest release %q is draft or prerelease; pass explicit --version <ver> or --source-repo <repo>", payload.TagName))
	}
	canonVer, ok := config.ParseStrictSemVer(payload.TagName)
	if !ok || strings.ContainsRune(canonVer, '-') {
		return "", errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("official latest release tag %q is not a stable SemVer version; pass explicit --version <ver> or --source-repo <repo>", payload.TagName))
	}
	return canonVer, nil
}

func resolveSourcePlanTarget(ctx context.Context, rawRef, sourceRepoOverride string, lookPath func(string) (string, error)) (string, error) {
	rawSrc := strings.TrimSpace(defaultSourceRepo(sourceRepoOverride))
	if rawSrc == "" || strings.HasPrefix(rawSrc, "-") {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid SourceRepo %q", sourceRepoOverride))
	}
	sourceRepo := resolveSourceRepo(rawSrc)
	if sourceRepo == "" || strings.HasPrefix(sourceRepo, "-") {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid SourceRepo %q", sourceRepoOverride))
	}
	ref := strings.TrimSpace(rawRef)
	if ref == "" {
		ref = "HEAD"
	}
	if strings.HasPrefix(ref, "-") {
		return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid source ref %q", rawRef))
	}
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	gitBin, err := lookPath("git")
	if err != nil {
		return "", errcode.Wrap(ErrToolchainMissing, "source plan requires 'git' in PATH", err)
	}

	tmpRoot, err := os.MkdirTemp("", "mdf-dist-plan-src-*")
	if err != nil {
		return "", errcode.Wrap(errcode.ErrInternal, "create temp dir for source plan", err)
	}
	defer os.RemoveAll(tmpRoot)

	bareDir := filepath.Join(tmpRoot, "repo.git")
	if err := os.Mkdir(bareDir, 0o755); err != nil {
		return "", errcode.Wrap(errcode.ErrInternal, "create bare dir for source plan", err)
	}
	gitEnv := cleanGitEnv(os.Environ())
	safeGit := func(dir string, args ...string) (string, error) {
		full := append([]string{
			"-c", "core.hooksPath=/dev/null",
			"-c", "core.fsmonitor=false",
			"-c", "protocol.ext.allow=never",
			"-c", "core.quotepath=false",
		}, args...)
		return runGitCmd(ctx, gitBin, dir, gitEnv, full...)
	}

	if _, err := safeGit(bareDir, "init", "--bare"); err != nil {
		return "", errcode.Wrap(ErrSourceRevMismatch, "git init --bare failed", err)
	}

	var sha string
	if _, fetchErr := safeGit(bareDir, "fetch", "--depth=1", "--no-tags", "--", sourceRepo, ref); fetchErr == nil {
		got, revErr := safeGit(bareDir, "rev-parse", "--verify", "FETCH_HEAD^{commit}")
		if revErr != nil || !config.IsLowerHexLen(got, 40) {
			return "", errcode.New(ErrSourceRevMismatch, fmt.Sprintf("source ref %q from %s does not resolve to a commit", ref, sourceRepo))
		}
		if config.IsLowerHexLen(ref, 40) && got != ref {
			return "", errcode.New(ErrSourceRevMismatch, fmt.Sprintf("resolved commit %q != requested %q", got, ref))
		}
		sha = got
	} else if config.IsLowerHexLen(ref, 40) {
		// Fallback for local/file repos without uploadpack.allowReachableSHA1InWant (still --bare, zero checkout).
		_ = os.RemoveAll(bareDir)
		if _, cloneErr := safeGit(tmpRoot, "clone", "--bare", "--no-tags", "--", sourceRepo, bareDir); cloneErr != nil {
			return "", errcode.Wrap(ErrSourceRevMismatch, fmt.Sprintf("unable to reach commit %s in %s", ref, sourceRepo), cloneErr)
		}
		got, revErr := safeGit(bareDir, "rev-parse", "--verify", ref+"^{commit}")
		if revErr != nil || got != ref {
			return "", errcode.New(ErrSourceRevMismatch, fmt.Sprintf("commit %s is unreachable or not a commit in %s", ref, sourceRepo))
		}
		sha = got
	} else {
		return "", errcode.Wrap(ErrSourceRevMismatch, fmt.Sprintf("unable to resolve ref %q from %s", ref, sourceRepo), fetchErr)
	}

	if err := verifyV4SourceTree(ctx, gitBin, bareDir, gitEnv, sha); err != nil {
		return "", err
	}
	return sha, nil
}

type gitTreeEntry struct {
	mode string
	typ  string
	oid  string
	path string
}

func listGitTree(ctx context.Context, gitBin, bareDir string, gitEnv []string, sha, targetPath string) ([]gitTreeEntry, error) {
	out, err := runGitCmd(ctx, gitBin, bareDir, gitEnv,
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "protocol.ext.allow=never",
		"-c", "core.quotepath=false",
		"ls-tree", "--", sha, targetPath,
	)
	if err != nil {
		return nil, errcode.Wrap(ErrSourceRevMismatch, fmt.Sprintf("git ls-tree %s %s failed", sha, targetPath), err)
	}
	if strings.TrimSpace(out) == "" {
		return nil, nil
	}
	lines := strings.Split(out, "\n")
	entries := make([]gitTreeEntry, 0, len(lines))
	for _, line := range lines {
		tab := strings.IndexByte(line, '\t')
		if tab <= 0 {
			continue
		}
		fields := strings.Fields(line[:tab])
		if len(fields) != 3 {
			continue
		}
		entries = append(entries, gitTreeEntry{
			mode: fields[0],
			typ:  fields[1],
			oid:  fields[2],
			path: line[tab+1:],
		})
	}
	return entries, nil
}

func readGitRegularBlob(ctx context.Context, gitBin, bareDir string, gitEnv []string, sha, relPath string, maxBytes int64) ([]byte, error) {
	entries, err := listGitTree(ctx, gitBin, bareDir, gitEnv, sha, relPath)
	if err != nil {
		return nil, err
	}
	if len(entries) != 1 || entries[0].path != relPath {
		return nil, errcode.New(ErrSourceRevMismatch, fmt.Sprintf("source commit %s missing %s", sha, relPath))
	}
	e := entries[0]
	if e.typ != "blob" || (e.mode != "100644" && e.mode != "100755") {
		return nil, errcode.New(ErrSourceRevMismatch, fmt.Sprintf("source commit %s %s must be a regular file blob (got %s %s)", sha, relPath, e.mode, e.typ))
	}
	sizeStr, err := runGitCmd(ctx, gitBin, bareDir, gitEnv,
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "protocol.ext.allow=never",
		"cat-file", "-s", e.oid,
	)
	if err != nil {
		return nil, errcode.Wrap(ErrSourceRevMismatch, fmt.Sprintf("inspect size of %s in %s", relPath, sha), err)
	}
	size, err := strconv.ParseInt(sizeStr, 10, 64)
	if err != nil || size <= 0 || size > maxBytes {
		return nil, errcode.New(ErrSourceRevMismatch, fmt.Sprintf("source commit %s %s has invalid size %q (must be 1..%d bytes)", sha, relPath, sizeStr, maxBytes))
	}

	cmd := exec.CommandContext(ctx, gitBin,
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "protocol.ext.allow=never",
		"cat-file", "blob", e.oid,
	)
	cmd.Dir = bareDir
	cmd.Env = gitEnv
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, errcode.Wrap(ErrSourceRevMismatch, fmt.Sprintf("pipe %s from %s", relPath, sha), err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, errcode.Wrap(ErrSourceRevMismatch, fmt.Sprintf("read %s from %s", relPath, sha), err)
	}
	data, readErr := ReadAllLimited(stdout, maxBytes)
	waitErr := cmd.Wait()
	if readErr != nil {
		return nil, errcode.Wrap(ErrSourceRevMismatch, fmt.Sprintf("read %s from %s", relPath, sha), readErr)
	}
	if waitErr != nil {
		return nil, errcode.Wrap(ErrSourceRevMismatch, fmt.Sprintf("read %s from %s: %s", relPath, sha, strings.TrimSpace(stderr.String())), waitErr)
	}
	return data, nil
}

func verifyV4SourceTree(ctx context.Context, gitBin, bareDir string, gitEnv []string, sha string) error {
	// 1. Root go.mod must declare module github.com/no7mks/mdf.
	goMod, err := readGitRegularBlob(ctx, gitBin, bareDir, gitEnv, sha, "go.mod", MaxChecksumsBytes)
	if err != nil {
		return err
	}
	if gotMod := parseGoModModule(goMod); gotMod != DefaultModulePath {
		return errcode.New(ErrSourceRevMismatch, fmt.Sprintf("source commit %s go.mod module is %q, want %q", sha, gotMod, DefaultModulePath))
	}

	// 2. cmd/mdf/ must contain at least one regular non-test Go source file.
	cmdEntries, err := listGitTree(ctx, gitBin, bareDir, gitEnv, sha, "cmd/mdf/")
	if err != nil {
		return err
	}
	hasGoSrc := false
	for _, e := range cmdEntries {
		if e.typ != "blob" || (e.mode != "100644" && e.mode != "100755") {
			continue
		}
		base := filepath.Base(e.path)
		if strings.HasSuffix(base, ".go") && !strings.HasSuffix(base, "_test.go") {
			hasGoSrc = true
			break
		}
	}
	if !hasGoSrc {
		return errcode.New(ErrSourceRevMismatch, fmt.Sprintf("source commit %s missing Go source under cmd/mdf/", sha))
	}

	// 3. v4 skill entry files must exist as regular blobs and match v4 invariants.
	skillMD, err := readGitRegularBlob(ctx, gitBin, bareDir, gitEnv, sha, "skills/mdf/SKILL.md", int64(skillassets.MaxSkillMDBytes-1))
	if err != nil {
		return err
	}
	if !utf8.Valid(skillMD) || !hasSkillFrontmatterName(skillMD, "mdf") {
		return errcode.New(ErrSourceRevMismatch, fmt.Sprintf("source commit %s skills/mdf/SKILL.md missing valid UTF-8 frontmatter 'name: mdf'", sha))
	}
	openAIYAML, err := readGitRegularBlob(ctx, gitBin, bareDir, gitEnv, sha, "skills/mdf/agents/openai.yaml", MaxChecksumsBytes)
	if err != nil {
		return err
	}
	if err := validateSkillDocs(SkillDocs{SkillMD: skillMD, OpenAIYAML: openAIYAML}); err != nil {
		return errcode.Wrap(ErrSourceRevMismatch, fmt.Sprintf("source commit %s invalid v4 skill docs", sha), err)
	}
	bootSh, err := readGitRegularBlob(ctx, gitBin, bareDir, gitEnv, sha, "skills/mdf/boot.sh", MaxChecksumsBytes)
	if err != nil {
		return err
	}
	if strings.Count(string(bootSh), bootVersionPlaceholder) != 1 ||
		strings.Count(string(bootSh), bootChecksumsPlaceholder) != 1 {
		return errcode.New(ErrSourceRevMismatch, fmt.Sprintf("source commit %s skills/mdf/boot.sh missing unique version/checksums placeholders", sha))
	}
	return nil
}

func parseGoModModule(data []byte) string {
	for _, raw := range strings.Split(string(data), "\n") {
		if idx := strings.Index(raw, "//"); idx >= 0 {
			raw = raw[:idx]
		}
		line := strings.TrimSpace(raw)
		if !strings.HasPrefix(line, "module") {
			continue
		}
		rest := strings.TrimPrefix(line, "module")
		if rest == "" || (rest[0] != ' ' && rest[0] != '\t') {
			continue
		}
		mod := strings.TrimSpace(rest)
		if unq, err := strconv.Unquote(mod); err == nil {
			return unq
		}
		return mod
	}
	return ""
}

func hasSkillFrontmatterName(data []byte, want string) bool {
	s := strings.ReplaceAll(string(data), "\r\n", "\n")
	if !strings.HasPrefix(s, "---\n") {
		return false
	}
	end := strings.Index(s[4:], "\n---")
	if end < 0 {
		return false
	}
	fm := s[4 : 4+end]
	for _, raw := range strings.Split(fm, "\n") {
		line := strings.TrimSpace(raw)
		if !strings.HasPrefix(line, "name:") {
			continue
		}
		val := strings.TrimSpace(strings.TrimPrefix(line, "name:"))
		val = strings.Trim(val, `"'`)
		return val == want
	}
	return false
}

func inferExistingTrack(cfg config.RepoConfig, thin config.ThinEntryState) (Track, bool) {
	classify := func(ver string) Track {
		ver = strings.TrimSpace(ver)
		if ver == "" {
			return ""
		}
		if config.IsLowerHexLen(ver, 40) {
			return TrackSource
		}
		if _, ok := config.ParseStrictSemVer(ver); ok {
			return TrackRelease
		}
		return ""
	}
	cfgTrack := classify(cfg.MDFVersion)
	var thinTrack Track
	if thin.Present() {
		thinTrack = classify(thin.BootShVersion)
	}
	if cfgTrack != "" && thinTrack != "" {
		if cfgTrack != thinTrack {
			return "", true
		}
		return cfgTrack, false
	}
	if cfgTrack != "" {
		return cfgTrack, false
	}
	if thinTrack != "" {
		return thinTrack, false
	}
	return "", true
}

// FormatFollowupCommand renders mdf subcommand arguments as a POSIX-safe shell command string.
func FormatFollowupCommand(args []string) string {
	if len(args) == 0 {
		return ""
	}
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, "mdf")
	for _, a := range args {
		if isSimpleShellToken(a) {
			parts = append(parts, a)
		} else {
			parts = append(parts, quotePOSIX(a))
		}
	}
	return strings.Join(parts, " ")
}

func isSimpleShellToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '/' || c == ':'
		if !ok {
			return false
		}
	}
	return true
}

// BuildInitFollowupArgs renders the canonical mdf init follow-up argument vector.
func BuildInitFollowupArgs(opts InitOptions, track Track, canonVer, candSum string) []string {
	var args []string
	if opts.Unpinned {
		args = []string{"init", "--unpinned"}
	} else {
		args = []string{"init", "--version", canonVer, "--checksums-sha256", candSum}
	}
	if strings.TrimSpace(opts.Trunk) != "" {
		args = append(args, "--trunk", strings.TrimSpace(opts.Trunk))
	}
	if strings.TrimSpace(opts.MergeMode) != "" {
		args = append(args, "--merge-mode", strings.TrimSpace(opts.MergeMode))
	}
	if opts.WithCI && !opts.Unpinned {
		args = append(args, "--with-ci")
	}
	if opts.Force {
		args = append(args, "--force")
	}
	if !opts.Unpinned {
		if track == TrackRelease && strings.TrimSpace(opts.ReleaseBaseURL) != "" {
			args = append(args, "--release-base-url", strings.TrimSpace(opts.ReleaseBaseURL))
		}
		if track == TrackSource && strings.TrimSpace(opts.SourceRepo) != "" {
			args = append(args, "--source-repo", strings.TrimSpace(opts.SourceRepo))
		}
	}
	return args
}

func buildUpgradeFollowupArgs(opts UpgradeOptions, track Track, canonVer, candSum string) []string {
	args := []string{"upgrade", "--version", canonVer, "--checksums-sha256", candSum}
	if opts.WithCI {
		args = append(args, "--with-ci")
	}
	if track == TrackRelease && strings.TrimSpace(opts.ReleaseBaseURL) != "" {
		args = append(args, "--release-base-url", strings.TrimSpace(opts.ReleaseBaseURL))
	}
	if track == TrackSource && strings.TrimSpace(opts.SourceRepo) != "" {
		args = append(args, "--source-repo", strings.TrimSpace(opts.SourceRepo))
	}
	return args
}
