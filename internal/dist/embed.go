package dist

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	skillassets "github.com/no7mks/mdf/skills/mdf"
)

const (
	// DefaultReleaseURLPrefix is the official GitHub Releases download base URL prefix.
	DefaultReleaseURLPrefix = "https://github.com/no7mks/mdf/releases/download"
	// DefaultSourceRepoURL is the official GitHub source repository URL for source-track builds.
	DefaultSourceRepoURL = "https://github.com/no7mks/mdf.git"

	bootVersionPlaceholder   = "__MDF_VERSION__"
	bootChecksumsPlaceholder = "__MDF_CHECKSUMS_SHA256__"
)

// TargetAssets holds the embedded target-version skill, bootstrapper, and CI workflow templates.
type TargetAssets struct {
	SkillMD         []byte
	OpenAIYAML      []byte
	BootShTemplate  []byte
	BootPs1Template []byte
	CIHeadlessYML   []byte
}

// CurrentEmbeddedAssets returns copies of the assets embedded into the running mdf binary.
func CurrentEmbeddedAssets() TargetAssets {
	return TargetAssets{
		SkillMD:         append([]byte(nil), skillassets.SkillMD...),
		OpenAIYAML:      append([]byte(nil), skillassets.OpenAIYAML...),
		BootShTemplate:  append([]byte(nil), skillassets.BootSh...),
		BootPs1Template: append([]byte(nil), skillassets.BootPs1...),
		CIHeadlessYML:   append([]byte(nil), skillassets.CIHeadlessYML...),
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
	if len(a.BootPs1Template) == 0 || int64(len(a.BootPs1Template)) > MaxChecksumsBytes {
		return errcode.New(ErrBuildFailed, fmt.Sprintf("invalid target boot.ps1 size %d", len(a.BootPs1Template)))
	}
	if strings.Count(string(a.BootPs1Template), bootVersionPlaceholder) != 1 ||
		strings.Count(string(a.BootPs1Template), bootChecksumsPlaceholder) != 1 {
		return errcode.New(ErrBuildFailed, "target boot.ps1 template missing unique version/checksums placeholders")
	}
	if len(a.CIHeadlessYML) == 0 || int64(len(a.CIHeadlessYML)) > MaxChecksumsBytes {
		return errcode.New(ErrBuildFailed, fmt.Sprintf("invalid target ci-headless.yml size %d", len(a.CIHeadlessYML)))
	}
	return nil
}

// ExportAssetsToDir writes embedded assets into outDir. When pin is non-nil, only the 4 rendered
// thin-entry files (SKILL.md, agents/openai.yaml, boot.sh, boot.ps1) are emitted for CI verification;
// when pin is nil, all 5 raw templates (including ci-headless.yml) are emitted for init/upgrade.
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
	bootPs1 := assets.BootPs1Template
	if pin != nil {
		var err error
		bootSh, err = RenderBootSh(assets.BootShTemplate, *pin)
		if err != nil {
			return err
		}
		bootPs1, err = RenderBootPs1(assets.BootPs1Template, *pin)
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
	if err := writeFileSynced(filepath.Join(outDir, "boot.ps1"), bootPs1, 0o644); err != nil {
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
	bootPs1, err := readBounded("boot.ps1", MaxChecksumsBytes)
	if err != nil {
		return TargetAssets{}, err
	}
	ciYML, err := readBounded("ci-headless.yml", MaxChecksumsBytes)
	if err != nil {
		return TargetAssets{}, err
	}

	assets := TargetAssets{
		SkillMD:         skillMD,
		OpenAIYAML:      openAIYAML,
		BootShTemplate:  bootSh,
		BootPs1Template: bootPs1,
		CIHeadlessYML:   ciYML,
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

// RenderBootPs1 renders boot.ps1 placeholders for pin and verifies ExtractBootPs1Pin round-trips cleanly.
func RenderBootPs1(tmpl []byte, pin Pin) ([]byte, error) {
	ver := pinAnchorVersion(pin)
	if err := config.ValidatePinPairFormat(ver, pin.ChecksumsSHA256); err != nil {
		return nil, err
	}
	s := string(tmpl)
	if strings.Count(s, bootVersionPlaceholder) != 1 || strings.Count(s, bootChecksumsPlaceholder) != 1 {
		return nil, errcode.New(ErrBuildFailed, "boot.ps1 template missing unique placeholders")
	}
	rendered := strings.Replace(s, bootVersionPlaceholder, ver, 1)
	rendered = strings.Replace(rendered, bootChecksumsPlaceholder, pin.ChecksumsSHA256, 1)
	gotVer, gotSum, ok := config.ExtractBootPs1Pin(rendered)
	if !ok || gotVer != ver || gotSum != pin.ChecksumsSHA256 {
		return nil, errcode.New(ErrBuildFailed, "rendered boot.ps1 failed ExtractBootPs1Pin self-check")
	}
	return []byte(rendered), nil
}

// RenderUnpinnedRepoConfig generates a minimal unpinned .mdf/config.yaml containing only trunk and merge_mode.
func RenderUnpinnedRepoConfig(trunk, mergeMode string) ([]byte, error) {
	if strings.TrimSpace(trunk) == "" {
		trunk = "main"
	}
	if err := config.ValidateBareBranchName(trunk); err != nil {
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

// UpdateRepoConfigDefaults updates or inserts top-level trunk and merge_mode in existing
// .mdf/config.yaml bytes without disturbing comments (including inline comments), blank lines,
// modules, contracts, source_roots, or other settings. When existing is nil, delegates to
// RenderUnpinnedRepoConfig.
func UpdateRepoConfigDefaults(existing []byte, trunk, mergeMode string) ([]byte, error) {
	if trunk != "" {
		if err := config.ValidateBareBranchName(trunk); err != nil {
			return nil, err
		}
	}
	if mergeMode != "" && mergeMode != "pr" && mergeMode != "local" {
		return nil, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("merge-mode must be 'pr' or 'local', got %q", mergeMode))
	}
	if existing == nil {
		return RenderUnpinnedRepoConfig(trunk, mergeMode)
	}

	beforeCfg, err := config.ParseRepoConfigBytes(existing)
	if err != nil {
		return nil, err
	}

	lines, nl := normalizeLinesWithNL(existing)
	trunkIdx := -1
	modeIdx := -1
	for i, line := range lines {
		if isTopLevelYAMLKey(line, "trunk") {
			trunkIdx = i
			if trunk != "" && beforeCfg.Trunk != trunk {
				rhs := line[len("trunk:"):]
				lines[i] = "trunk: " + trunk + splitYAMLInlineComment(rhs)
			}
		} else if isTopLevelYAMLKey(line, "merge_mode") {
			modeIdx = i
			if mergeMode != "" && beforeCfg.MergeMode != mergeMode {
				rhs := line[len("merge_mode:"):]
				lines[i] = "merge_mode: " + mergeMode + splitYAMLInlineComment(rhs)
			}
		}
	}

	var toInsert []string
	if trunk != "" && trunkIdx < 0 {
		toInsert = append(toInsert, "trunk: "+trunk)
	}
	if mergeMode != "" && modeIdx < 0 {
		toInsert = append(toInsert, "merge_mode: "+mergeMode)
	}
	if len(toInsert) > 0 {
		insertAt := topLevelInsertIndex(lines)
		updated := make([]string, 0, len(lines)+len(toInsert))
		updated = append(updated, lines[:insertAt]...)
		updated = append(updated, toInsert...)
		updated = append(updated, lines[insertAt:]...)
		lines = updated
	}

	out := []byte(strings.Join(lines, nl) + nl)
	if bytes.Equal(out, existing) {
		return existing, nil
	}

	afterCfg, err := config.ParseRepoConfigBytes(out)
	if err != nil {
		return nil, errcode.Wrap(errcode.ErrInternal, "re-parse updated .mdf/config.yaml", err)
	}
	wantTrunk := beforeCfg.Trunk
	if trunk != "" {
		wantTrunk = trunk
	}
	wantMode := beforeCfg.MergeMode
	if mergeMode != "" {
		wantMode = mergeMode
	}
	if afterCfg.Trunk != wantTrunk || afterCfg.MergeMode != wantMode {
		return nil, errcode.New(errcode.ErrInternal, "updated .mdf/config.yaml trunk/merge_mode readback mismatch")
	}
	if !equalRepoConfigIgnoringDefaults(beforeCfg, afterCfg) {
		return nil, errcode.New(errcode.ErrInternal, "updated .mdf/config.yaml altered non-default configuration fields")
	}
	return out, nil
}

func normalizeLinesWithNL(existing []byte) ([]string, string) {
	nl := "\n"
	if bytes.Contains(existing, []byte("\r\n")) {
		nl = "\r\n"
	}
	normalized := strings.ReplaceAll(string(existing), "\r\n", "\n")
	if strings.HasSuffix(normalized, "\n") {
		normalized = strings.TrimSuffix(normalized, "\n")
	}
	if normalized == "" {
		return nil, nl
	}
	return strings.Split(normalized, "\n"), nl
}

func topLevelInsertIndex(lines []string) int {
	insertAt := 0
	for insertAt < len(lines) {
		t := strings.TrimSpace(lines[insertAt])
		if t == "" || strings.HasPrefix(t, "#") || t == "---" {
			insertAt++
			continue
		}
		break
	}
	return insertAt
}

func isTopLevelYAMLKey(line, key string) bool {
	if !strings.HasPrefix(line, key+":") {
		return false
	}
	rest := line[len(key)+1:]
	return rest == "" || rest[0] == ' ' || rest[0] == '\t' || rest[0] == '#'
}

func hasTopLevelYAMLKey(existing []byte, key string) bool {
	lines, _ := normalizeLinesWithNL(existing)
	for _, line := range lines {
		if isTopLevelYAMLKey(line, key) {
			return true
		}
	}
	return false
}

// splitYAMLInlineComment preserves any whitespace-delimited trailing YAML comment on a scalar line.
func splitYAMLInlineComment(rhs string) string {
	var quote byte
	for i := 0; i < len(rhs); i++ {
		c := rhs[i]
		if quote != 0 {
			if c == '\\' && quote == '"' && i+1 < len(rhs) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == '#' && i > 0 && (rhs[i-1] == ' ' || rhs[i-1] == '\t') {
			start := i
			for start > 0 && (rhs[start-1] == ' ' || rhs[start-1] == '\t') {
				start--
			}
			return rhs[start:]
		}
	}
	return ""
}

func equalRepoConfigIgnoringDefaults(a, b config.RepoConfig) bool {
	a.Present, b.Present = false, false
	a.Trunk, b.Trunk = "", ""
	a.MergeMode, b.MergeMode = "", ""
	return reflect.DeepEqual(a, b)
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
		if err := config.ValidateBareBranchName(defaultTrunk); err != nil {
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

	lines, nl := normalizeLinesWithNL(existing)

	verLine := fmt.Sprintf("mdf_version: %q", ver)
	sumLine := fmt.Sprintf("mdf_checksums_sha256: %q", pin.ChecksumsSHA256)

	verIdx := -1
	sumIdx := -1
	for i, line := range lines {
		if isTopLevelYAMLKey(line, "mdf_version") {
			lines[i] = verLine
			verIdx = i
		} else if isTopLevelYAMLKey(line, "mdf_checksums_sha256") {
			lines[i] = sumLine
			sumIdx = i
		}
	}

	// Insert missing pin keys at top (after leading comment/blank/document-start lines).
	insertAt := topLevelInsertIndex(lines)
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

// StageSlotOptions configures StageSlot, invoked by boot.{sh,ps1} via `__dist stage-slot`.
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

// --- Pre-read Lstat path guard & asset helpers ---

var managedParentDirs = []string{
	".mdf",
	".agents",
	".agents/skills",
	".agents/skills/mdf",
	".agents/skills/mdf/agents",
	".github",
	".github/workflows",
}

var strictRegularLeafPaths = []string{
	".mdf/config.yaml",
	".gitignore",
	".github/workflows/mdf-ci.yml",
}

var managedThinEntryLeafPaths = []string{
	".agents/skills/mdf/SKILL.md",
	".agents/skills/mdf/agents/openai.yaml",
	".agents/skills/mdf/boot.sh",
	".agents/skills/mdf/boot.ps1",
}

// guardManagedRepoPaths walks every candidate parent directory and managed leaf path via os.Lstat
// before any ReadFile, cache lookup, or network request. Any symlink/non-directory parent,
// directory/FIFO/special leaf, or symlink at .mdf/config.yaml, .gitignore, or mdf-ci.yml fails
// immediately with ERR_INTERNAL. Symlinks on the 4 thin-entry leaves are permitted through the
// pre-read guard so non-force init reports ERR_PIN_MISMATCH and trusted upgrade/init --force can
// atomically replace them via os.Readlink + os.Rename without touching external targets.
func guardManagedRepoPaths(repoRoot string) error {
	missingDir := make(map[string]bool)
	hasMissingAncestor := func(rel string) bool {
		for dir := filepath.ToSlash(filepath.Dir(filepath.FromSlash(rel))); dir != "." && dir != ""; dir = filepath.ToSlash(filepath.Dir(filepath.FromSlash(dir))) {
			if missingDir[dir] {
				return true
			}
		}
		return false
	}

	for _, rel := range managedParentDirs {
		if hasMissingAncestor(rel) {
			missingDir[rel] = true
			continue
		}
		fi, err := os.Lstat(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				missingDir[rel] = true
				continue
			}
			return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("lstat %s", rel), err)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return errcode.New(errcode.ErrInternal, fmt.Sprintf("managed parent path %s must be a real non-symlink directory", rel))
		}
	}

	for _, rel := range strictRegularLeafPaths {
		if hasMissingAncestor(rel) {
			continue
		}
		fi, err := os.Lstat(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("lstat %s", rel), err)
		}
		if !fi.Mode().IsRegular() {
			return errcode.New(errcode.ErrInternal, fmt.Sprintf("managed file %s must be a regular non-symlink file", rel))
		}
	}

	for _, rel := range managedThinEntryLeafPaths {
		if hasMissingAncestor(rel) {
			continue
		}
		fi, err := os.Lstat(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("lstat %s", rel), err)
		}
		if !fi.Mode().IsRegular() && fi.Mode()&os.ModeSymlink == 0 {
			return errcode.New(errcode.ErrInternal, fmt.Sprintf("managed thin-entry path %s must be a regular file", rel))
		}
	}
	return nil
}

func hasAnyThinEntrySymlink(repoRoot string) (string, bool) {
	for _, rel := range managedThinEntryLeafPaths {
		fi, err := os.Lstat(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		if err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return rel, true
		}
	}
	return "", false
}

func hasAnyManagedThinDoc(repoRoot string) bool {
	for _, rel := range []string{".agents/skills/mdf/SKILL.md", ".agents/skills/mdf/agents/openai.yaml"} {
		if _, err := os.Lstat(filepath.Join(repoRoot, filepath.FromSlash(rel))); err == nil {
			return true
		}
	}
	return false
}

func checkUnmanagedInitConflicts(repoRoot string, withCI bool) error {
	paths := []string{".agents/skills/mdf/SKILL.md", ".agents/skills/mdf/agents/openai.yaml"}
	if withCI {
		paths = append(paths, ".github/workflows/mdf-ci.yml")
	}
	for _, rel := range paths {
		if _, err := os.Lstat(filepath.Join(repoRoot, filepath.FromSlash(rel))); err == nil {
			return errcode.New(ErrAlreadyInitialized, fmt.Sprintf("existing unmanaged file %s would be overwritten; remove it or pass --force", rel))
		}
	}
	return nil
}

func findHealthyHotSlotBinary(cacheRoot string, pin Pin) (string, bool) {
	root := strings.TrimSpace(cacheRoot)
	if root == "" {
		var err error
		root, err = ResolveCacheRoot()
		if err != nil {
			return "", false
		}
	}
	target := HostTarget()
	slotDir, err := SlotDir(root, pin, target)
	if err != nil {
		return "", false
	}
	st, err := inspectSlot(slotDir, pin, target)
	if err != nil || st != slotHealthyMatch {
		return "", false
	}
	return filepath.Join(slotDir, target.BinaryName()), true
}

// repoBranchRefExists checks without spawning git whether refs/heads/<branch> or
// refs/remotes/origin/<branch> exists in a Git repository's common dir.
func repoBranchRefExists(repoRoot, branch string) (isGit bool, exists bool) {
	if strings.TrimSpace(branch) == "" {
		return false, false
	}
	dotGit := filepath.Join(repoRoot, ".git")
	fi, err := os.Lstat(dotGit)
	if err != nil {
		return false, false
	}
	gitDir := dotGit
	if !fi.IsDir() {
		raw, rErr := os.ReadFile(dotGit)
		if rErr != nil {
			return false, false
		}
		line := strings.TrimSpace(string(raw))
		if !strings.HasPrefix(line, "gitdir:") {
			return false, false
		}
		target := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
		if !filepath.IsAbs(target) {
			target = filepath.Join(repoRoot, target)
		}
		gitDir = filepath.Clean(target)
	}
	commonDir := gitDir
	if raw, rErr := os.ReadFile(filepath.Join(gitDir, "commondir")); rErr == nil {
		rel := strings.TrimSpace(string(raw))
		if rel != "" {
			if !filepath.IsAbs(rel) {
				commonDir = filepath.Clean(filepath.Join(gitDir, rel))
			} else {
				commonDir = filepath.Clean(rel)
			}
		}
	}
	if cfgRaw, rErr := os.ReadFile(filepath.Join(commonDir, "config")); rErr == nil {
		if strings.Contains(strings.ToLower(string(cfgRaw)), "refstorage") && strings.Contains(strings.ToLower(string(cfgRaw)), "reftable") {
			return true, true
		}
	}
	wantRefs := []string{"refs/heads/" + branch, "refs/remotes/origin/" + branch}
	for _, ref := range wantRefs {
		p := filepath.Join(commonDir, filepath.FromSlash(ref))
		if st, sErr := os.Stat(p); sErr == nil && st.Mode().IsRegular() && st.Size() > 0 {
			if b, rErr := os.ReadFile(p); rErr == nil && len(strings.TrimSpace(string(b))) > 0 {
				return true, true
			}
		}
	}
	if packed, rErr := os.ReadFile(filepath.Join(commonDir, "packed-refs")); rErr == nil {
		for _, rawLine := range strings.Split(string(packed), "\n") {
			line := strings.TrimRight(rawLine, "\r")
			if line == "" || line[0] == '#' || line[0] == '^' {
				continue
			}
			sp := strings.IndexAny(line, " \t")
			if sp <= 0 {
				continue
			}
			refName := strings.TrimSpace(line[sp+1:])
			for _, want := range wantRefs {
				if refName == want {
					return true, true
				}
			}
		}
	}
	return true, false
}

// --- Transactional multi-file atomic commit & rollback helper ---

type txFileOp struct {
	RelPath string
	Data    []byte
	Perm    os.FileMode
}

type txFileSnapshot struct {
	RelPath    string
	FullPath   string
	Existed    bool
	IsSymlink  bool
	LinkTarget string
	Perm       os.FileMode
	Data       []byte
}

func filterPendingTxOps(repoRoot string, ops []txFileOp) []txFileOp {
	var pending []txFileOp
	for _, op := range ops {
		full := filepath.Join(repoRoot, filepath.FromSlash(op.RelPath))
		if !fileMatchesModeAndBytes(full, op.Data, op.Perm) {
			pending = append(pending, op)
		}
	}
	return pending
}

func wrapRollbackError(cause, rbErr error) error {
	if rbErr != nil {
		return errcode.New(errcode.ErrInternal, fmt.Sprintf("%v; %v", cause, rbErr))
	}
	if _, ok := errcode.CodeOf(cause); ok {
		return cause
	}
	return errcode.Wrap(errcode.ErrInternal, "transaction failed", cause)
}

func commitFileTransaction(repoRoot string, ops []txFileOp, hook func(idx int, relPath string) error) (rollback func() error, err error) {
	sorted := append([]txFileOp(nil), ops...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].RelPath < sorted[j].RelPath })

	snaps := make([]txFileSnapshot, len(sorted))
	var createdDirs []string
	seenCreatedDir := make(map[string]struct{})

	for i, op := range sorted {
		full := filepath.Join(repoRoot, filepath.FromSlash(op.RelPath))
		snap := txFileSnapshot{RelPath: op.RelPath, FullPath: full}
		fi, statErr := os.Lstat(full)
		if statErr == nil {
			if fi.IsDir() {
				return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("cannot overwrite directory at %s", op.RelPath))
			}
			snap.Existed = true
			snap.Perm = fi.Mode().Perm()
			if fi.Mode()&os.ModeSymlink != 0 {
				snap.IsSymlink = true
				target, rErr := os.Readlink(full)
				if rErr != nil {
					return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("readlink %s", op.RelPath), rErr)
				}
				snap.LinkTarget = target
			} else if !fi.Mode().IsRegular() {
				return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("cannot overwrite non-regular file at %s", op.RelPath))
			} else {
				data, rErr := os.ReadFile(full)
				if rErr != nil {
					return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("snapshot %s", op.RelPath), rErr)
				}
				snap.Data = data
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("stat %s", op.RelPath), statErr)
		}
		snaps[i] = snap

		for _, dir := range recordMissingAncestors(repoRoot, filepath.Dir(full)) {
			if dir == filepath.Clean(repoRoot) {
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

	stagedPaths := make([]string, len(sorted))
	doRollback := func(committed int) error {
		var rbErrs []string
		for idx, sp := range stagedPaths {
			if sp != "" {
				if rErr := os.Remove(sp); rErr != nil && !errors.Is(rErr, os.ErrNotExist) {
					rbErrs = append(rbErrs, fmt.Sprintf("remove staged %s: %v", sorted[idx].RelPath, rErr))
				}
				stagedPaths[idx] = ""
			}
		}
		for i := committed - 1; i >= 0; i-- {
			snap := snaps[i]
			if !snap.Existed {
				if rErr := os.Remove(snap.FullPath); rErr != nil && !errors.Is(rErr, os.ErrNotExist) {
					rbErrs = append(rbErrs, fmt.Sprintf("remove created %s: %v", snap.RelPath, rErr))
				}
				continue
			}
			if snap.IsSymlink {
				if rErr := restoreSymlinkAtomic(snap.FullPath, snap.LinkTarget); rErr != nil {
					rbErrs = append(rbErrs, fmt.Sprintf("restore symlink %s: %v", snap.RelPath, rErr))
				}
				continue
			}
			tmpRestore, tErr := writeSameDirTemp(snap.FullPath, snap.Data, snap.Perm)
			if tErr != nil {
				rbErrs = append(rbErrs, fmt.Sprintf("restore %s: %v", snap.RelPath, tErr))
				continue
			}
			if rErr := os.Rename(tmpRestore, snap.FullPath); rErr != nil {
				_ = os.Remove(tmpRestore)
				rbErrs = append(rbErrs, fmt.Sprintf("restore %s: %v", snap.RelPath, rErr))
			}
		}
		for _, dir := range createdDirs {
			if rErr := os.Remove(dir); rErr != nil && !errors.Is(rErr, os.ErrNotExist) {
				rbErrs = append(rbErrs, fmt.Sprintf("rmdir %s: %v", dir, rErr))
			}
		}
		if len(rbErrs) > 0 {
			return errcode.New(errcode.ErrInternal, "rollback errors: "+strings.Join(rbErrs, "; "))
		}
		return nil
	}

	// Phase 1: Stage every file into its destination directory (committed == 0).
	for i, op := range sorted {
		full := snaps[i].FullPath
		if mkErr := os.MkdirAll(filepath.Dir(full), 0o755); mkErr != nil {
			cause := errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("mkdir for %s", op.RelPath), mkErr)
			return nil, wrapRollbackError(cause, doRollback(0))
		}
		tmpPath, wErr := writeSameDirTemp(full, op.Data, op.Perm)
		if wErr != nil {
			return nil, wrapRollbackError(wErr, doRollback(0))
		}
		stagedPaths[i] = tmpPath
	}

	// Phase 2: Atomic per-file Rename; on failure roll back only snaps[:committed] in reverse.
	committed := 0
	for i, op := range sorted {
		if hook != nil {
			if hErr := hook(i, op.RelPath); hErr != nil {
				cause := hErr
				if _, ok := errcode.CodeOf(cause); !ok {
					cause = errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("commit %s failed", op.RelPath), hErr)
				}
				return nil, wrapRollbackError(cause, doRollback(committed))
			}
		}
		if rErr := os.Rename(stagedPaths[i], snaps[i].FullPath); rErr != nil {
			cause := errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("rename staged %s", op.RelPath), rErr)
			return nil, wrapRollbackError(cause, doRollback(committed))
		}
		stagedPaths[i] = ""
		committed++
	}

	return func() error {
		return doRollback(committed)
	}, nil
}

func restoreSymlinkAtomic(fullPath, linkTarget string) error {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	dir := filepath.Dir(fullPath)
	base := filepath.Base(fullPath)
	tmpLink := filepath.Join(dir, fmt.Sprintf(".%s.symlink.tmp.%d.%s", base, os.Getpid(), hex.EncodeToString(rnd[:])))
	if err := os.Symlink(linkTarget, tmpLink); err != nil {
		return err
	}
	if err := os.Rename(tmpLink, fullPath); err != nil {
		_ = os.Remove(tmpLink)
		if rmErr := os.Remove(fullPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return rmErr
		}
		return os.Symlink(linkTarget, fullPath)
	}
	return nil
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

func fileMatchesModeAndBytes(path string, want []byte, wantPerm os.FileMode) bool {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	if runtime.GOOS != "windows" {
		if (fi.Mode().Perm()&0o111 != 0) != (wantPerm&0o111 != 0) {
			return false
		}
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
		".agents/skills/mdf/boot.ps1",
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

func resolveCandidateChecksums(ctx context.Context, version, releaseBaseURL string, httpClient *http.Client) (Track, string, string, error) {
	if config.IsLowerHexLen(version, 40) {
		return TrackSource, version, "source:" + version, nil
	}
	canonVer, ok := config.ParseStrictSemVer(version)
	if !ok {
		return "", "", "", errcode.New(errcode.ErrPinMismatch, fmt.Sprintf("invalid --version %q (expected strict SemVer 2.0 without +build or 40-char lowercase hex SHA)", version))
	}
	client := httpClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	baseURL := defaultReleaseURL(canonVer, releaseBaseURL)
	raw, err := fetchBytes(ctx, client, baseURL, ChecksumsFilename, MaxChecksumsBytes)
	if err != nil {
		return "", "", "", err
	}
	if _, err := ParseChecksums(raw); err != nil {
		return "", "", "", err
	}
	return TrackRelease, canonVer, SHA256Bytes(raw), nil
}
