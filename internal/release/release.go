package release

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/no7mks/mdf/internal/changelog"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/store"
)

const (
	// ErrReleaseInvalid indicates invalid release version/branch/cutpoint, empty cutpoint,
	// incomparable fork baseline ambiguity, or changelog sync conflict.
	ErrReleaseInvalid errcode.Code = "ERR_RELEASE_INVALID"
	// ErrReleaseNotesInvalid indicates invalid release-notes.json, missing/duplicate CHANGELOG coverage,
	// template slot leakage, external resource link, or HTML DOM audit failure.
	ErrReleaseNotesInvalid errcode.Code = "ERR_RELEASE_NOTES_INVALID"
	// ErrReleaseTagConflict indicates an existing remote or local tag with the same name is lightweight,
	// points to a different commit, or carries a different message body.
	ErrReleaseTagConflict errcode.Code = "ERR_RELEASE_TAG_CONFLICT"
	// ErrReleaseImmutable indicates an attempt to mutate release artifacts after PublishedCommit is locked,
	// or HEAD has diverged from the locked PublishedCommit ancestry.
	ErrReleaseImmutable errcode.Code = "ERR_RELEASE_IMMUTABLE"

	// StoreSection is the named delivery store section persisted by internal/release.
	StoreSection = "release"

	// EmptyTreeOID is the canonical Git empty tree SHA-1 used as the diff baseline for initial releases.
	EmptyTreeOID = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
)

// SemVer holds a parsed strict SemVer 2.0 version (without +build metadata).
type SemVer struct {
	Major      int
	Minor      int
	Patch      int
	Prerelease string
	Canonical  string // e.g. "v1.2.3"
	Bare       string // e.g. "1.2.3"
}

// ParseStrictSemVer parses raw via config.ParseStrictSemVer and extracts numeric components.
func ParseStrictSemVer(raw string) (SemVer, bool) {
	canon, ok := config.ParseStrictSemVer(strings.TrimSpace(raw))
	if !ok {
		return SemVer{}, false
	}
	bare := strings.TrimPrefix(canon, "v")
	core := bare
	pre := ""
	if idx := strings.IndexByte(bare, '-'); idx >= 0 {
		core = bare[:idx]
		pre = bare[idx+1:]
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return SemVer{}, false
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	pat, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return SemVer{}, false
	}
	return SemVer{
		Major:      maj,
		Minor:      min,
		Patch:      pat,
		Prerelease: pre,
		Canonical:  canon,
		Bare:       bare,
	}, true
}

// CompareSemVer compares a and b according to SemVer 2.0 precedence rules (-1, 0, +1).
func CompareSemVer(a, b SemVer) int {
	if a.Major != b.Major {
		if a.Major < b.Major {
			return -1
		}
		return 1
	}
	if a.Minor != b.Minor {
		if a.Minor < b.Minor {
			return -1
		}
		return 1
	}
	if a.Patch != b.Patch {
		if a.Patch < b.Patch {
			return -1
		}
		return 1
	}
	if a.Prerelease == b.Prerelease {
		return 0
	}
	if a.Prerelease == "" {
		return 1
	}
	if b.Prerelease == "" {
		return -1
	}
	aParts := strings.Split(a.Prerelease, ".")
	bParts := strings.Split(b.Prerelease, ".")
	n := len(aParts)
	if len(bParts) < n {
		n = len(bParts)
	}
	for i := 0; i < n; i++ {
		if aParts[i] == bParts[i] {
			continue
		}
		aNum, aErr := strconv.Atoi(aParts[i])
		bNum, bErr := strconv.Atoi(bParts[i])
		switch {
		case aErr == nil && bErr == nil:
			if aNum < bNum {
				return -1
			}
			return 1
		case aErr == nil:
			return -1
		case bErr == nil:
			return 1
		default:
			if aParts[i] < bParts[i] {
				return -1
			}
			return 1
		}
	}
	if len(aParts) < len(bParts) {
		return -1
	}
	if len(aParts) > len(bParts) {
		return 1
	}
	return 0
}

// ParseSupportLine validates "<major>.<minor>" (non-leading-zero integers) and returns (major, minor, "M.m", ok).
func ParseSupportLine(raw string) (int, int, string, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "support/")
	parts := strings.Split(s, ".")
	if len(parts) != 2 {
		return 0, 0, "", false
	}
	for _, p := range parts {
		if p == "" || (len(p) > 1 && p[0] == '0') {
			return 0, 0, "", false
		}
		for i := 0; i < len(p); i++ {
			if p[i] < '0' || p[i] > '9' {
				return 0, 0, "", false
			}
		}
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return 0, 0, "", false
	}
	return maj, min, fmt.Sprintf("%d.%d", maj, min), true
}

// ParseSupportBranch parses "support/<major>.<minor>" strictly.
func ParseSupportBranch(branch string) (int, int, string, bool) {
	if !strings.HasPrefix(branch, "support/") {
		return 0, 0, "", false
	}
	return ParseSupportLine(strings.TrimPrefix(branch, "support/"))
}

// ParseReleaseBranch parses "release/v?<strict-semver>" and returns the normalized bare SemVer (no leading 'v').
func ParseReleaseBranch(branch string) (string, bool) {
	if !strings.HasPrefix(branch, "release/") {
		return "", false
	}
	raw := strings.TrimPrefix(branch, "release/")
	sv, ok := ParseStrictSemVer(raw)
	if !ok {
		return "", false
	}
	return sv.Bare, true
}

// IsReleaseBranch reports whether branch is a release branch ("release/v?<strict-semver>").
func IsReleaseBranch(branch string) bool {
	_, ok := ParseReleaseBranch(branch)
	return ok
}

// TagName returns the canonical annotated tag name "v<bareVer>".
func TagName(bareVer string) string {
	return "v" + strings.TrimPrefix(strings.TrimSpace(bareVer), "v")
}

// ArchiveDir returns the normalized archive directory "changes/<bareVer>".
func ArchiveDir(bareVer string) string {
	return "changes/" + strings.TrimPrefix(strings.TrimSpace(bareVer), "v")
}

// ReleaseNotesJSONPath returns "changes/<bareVer>/release-notes.json".
func ReleaseNotesJSONPath(bareVer string) string {
	return ArchiveDir(bareVer) + "/release-notes.json"
}

// ReleaseNotesHTMLPath returns "changes/<bareVer>/release-notes-<bareVer>.html".
func ReleaseNotesHTMLPath(bareVer string) string {
	bare := strings.TrimPrefix(strings.TrimSpace(bareVer), "v")
	return ArchiveDir(bare) + "/release-notes-" + bare + ".html"
}

// DefaultTagMessage returns the canonical annotated tag message for bareVer.
func DefaultTagMessage(bareVer string) string {
	return "Release " + TagName(bareVer)
}

// ReleaseMeta is persisted under <common-dir>/mdf/deliveries/<slug>.json's "release" section.
type ReleaseMeta struct {
	Version         string `json:"version"`
	TargetRef       string `json:"target_ref"`
	CutpointOID     string `json:"cutpoint_oid,omitempty"`
	FromCommit      string `json:"from_commit,omitempty"`
	LastTag         string `json:"last_tag,omitempty"`
	PublishedCommit string `json:"published_commit,omitempty"`
	PublishedTagOID string `json:"published_tag_oid,omitempty"`
}

// ReadMeta performs a read-only load of the "release" section (zero directory creation).
func ReadMeta(commonDir, slug string) (ReleaseMeta, bool, bool, error) {
	if commonDir == "" || slug == "" {
		return ReleaseMeta{}, false, false, nil
	}
	st, err := store.Open(commonDir, slug)
	if err != nil {
		return ReleaseMeta{}, false, false, err
	}
	raw, exists, corrupted, err := st.ReadSection(StoreSection)
	if err != nil {
		return ReleaseMeta{}, false, false, err
	}
	if corrupted {
		return ReleaseMeta{}, false, true, nil
	}
	if !exists || len(raw) == 0 {
		return ReleaseMeta{}, false, false, nil
	}
	var meta ReleaseMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return ReleaseMeta{}, false, true, nil
	}
	return meta, true, false, nil
}

// WriteMeta atomically writes meta under the "release" section of <slug>.json.
func WriteMeta(commonDir, slug string, meta ReleaseMeta) (bool, error) {
	if commonDir == "" || slug == "" {
		return false, errcode.New(errcode.ErrInvalidUsage, "cannot persist release meta without commonDir and slug")
	}
	st, err := store.Open(commonDir, slug)
	if err != nil {
		return false, err
	}
	payload, err := json.Marshal(meta)
	if err != nil {
		return false, errcode.Wrap(errcode.ErrInternal, "marshal release meta", err)
	}
	return st.UpdateSection(StoreSection, func(json.RawMessage, bool) (json.RawMessage, error) {
		return payload, nil
	})
}

// RecoverMeta loads ReleaseMeta from local store, falling back to branch name + Git facts when the
// cache file is missing or corrupted. When checkRemote is false, it is strictly zero-network and
// inspects only local annotated refs/tags/v<ver>^{commit}.
func RecoverMeta(repo gitprobe.RepoInfo, branch, targetRef, slug string, runner gitprobe.GitRunner, checkRemote bool) (ReleaseMeta, bool, error) {
	r := defaultGitRunner(runner)
	meta, exists, _, err := ReadMeta(repo.CommonDir, slug)
	if err != nil {
		return ReleaseMeta{}, false, err
	}
	bareVer, isRelBranch := ParseReleaseBranch(branch)
	if !exists {
		if !isRelBranch {
			return ReleaseMeta{}, false, nil
		}
		meta = ReleaseMeta{
			Version:   bareVer,
			TargetRef: targetRef,
		}
		if targetRef != "" {
			if mb, ok := resolveMergeBaseSingle(r, repo.Root, targetRef, "HEAD"); ok {
				meta.CutpointOID = mb
			}
		}
	} else {
		if meta.Version == "" && isRelBranch {
			meta.Version = bareVer
		}
		if meta.TargetRef == "" {
			meta.TargetRef = targetRef
		}
	}
	if meta.Version == "" {
		return ReleaseMeta{}, false, nil
	}

	// Self-heal PublishedCommit from local annotated tag refs/tags/v<ver>.
	if meta.PublishedCommit == "" {
		if tagOID, commitOID, ok := readLocalAnnotatedTag(r, repo.Root, TagName(meta.Version)); ok {
			meta.PublishedCommit = commitOID
			meta.PublishedTagOID = tagOID
		} else if checkRemote {
			if tagOID, commitOID, ok := readRemoteAnnotatedTag(r, repo.Root, "origin", TagName(meta.Version)); ok {
				meta.PublishedCommit = commitOID
				meta.PublishedTagOID = tagOID
			}
		}
	}
	return meta, true, nil
}

// --- Shared Git read-only helpers ---

func defaultGitRunner(r gitprobe.GitRunner) gitprobe.GitRunner {
	if r != nil {
		return r
	}
	return gitprobe.ExecGitRunner{}
}

func resolveCommitOID(r gitprobe.GitRunner, dir, ref string) (string, error) {
	res, err := r.Run(dir, nil, "--no-optional-locks", "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	oid := strings.TrimSpace(string(res.Stdout))
	if res.ExitCode != 0 || !forge.IsValidSHA40(oid) {
		return "", errcode.New(errcode.ErrTargetNotFound, fmt.Sprintf("commit ref %q not found", ref))
	}
	return oid, nil
}

// IsAncestor reports whether ancestorOID is an ancestor of (or equal to) descendantOID.
func IsAncestor(r gitprobe.GitRunner, dir, ancestorOID, descendantOID string) (bool, error) {
	r = defaultGitRunner(r)
	res, err := r.Run(dir, nil, "--no-optional-locks", "merge-base", "--is-ancestor", ancestorOID, descendantOID)
	if err != nil {
		return false, err
	}
	if res.ExitCode == 0 {
		return true, nil
	}
	if res.ExitCode == 1 {
		return false, nil
	}
	return false, errcode.New(errcode.ErrInternal, fmt.Sprintf("git merge-base --is-ancestor %s %s failed: %s", ancestorOID, descendantOID, strings.TrimSpace(string(res.Stderr))))
}

func resolveMergeBasesAll(r gitprobe.GitRunner, dir, a, b string) ([]string, error) {
	res, err := r.Run(dir, nil, "--no-optional-locks", "merge-base", "--all", a, b)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, nil
	}
	var out []string
	for _, f := range strings.Fields(string(res.Stdout)) {
		if forge.IsValidSHA40(f) {
			out = append(out, f)
		}
	}
	return out, nil
}

func resolveMergeBaseSingle(r gitprobe.GitRunner, dir, a, b string) (string, bool) {
	bases, err := resolveMergeBasesAll(r, dir, a, b)
	if err != nil || len(bases) != 1 {
		return "", false
	}
	return bases[0], true
}

func readObjectType(r gitprobe.GitRunner, dir, oid string) (string, bool) {
	res, err := r.Run(dir, nil, "--no-optional-locks", "cat-file", "-t", oid)
	if err != nil || res.ExitCode != 0 {
		return "", false
	}
	return strings.TrimSpace(string(res.Stdout)), true
}

type localTagInfo struct {
	Name       string
	ObjectType string
	ObjectOID  string
	PeeledOID  string
	CommitOID  string
	SemVer     SemVer
}

func listLocalStableTags(r gitprobe.GitRunner, dir string) ([]localTagInfo, error) {
	res, err := r.Run(dir, nil, "--no-optional-locks", "for-each-ref",
		"--format=%(refname:short)\t%(objecttype)\t%(objectname)\t%(*objectname)",
		"refs/tags",
	)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("list local tags: %s", strings.TrimSpace(string(res.Stderr))))
	}
	var tags []localTagInfo
	for _, line := range strings.Split(strings.TrimSpace(string(res.Stdout)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 4 {
			continue
		}
		name, objType, objOID, peeledOID := parts[0], parts[1], parts[2], parts[3]
		sv, ok := ParseStrictSemVer(name)
		if !ok || sv.Prerelease != "" {
			continue
		}
		commitOID := ""
		switch objType {
		case "commit":
			commitOID = objOID
		case "tag":
			if forge.IsValidSHA40(peeledOID) {
				if typ, ok := readObjectType(r, dir, peeledOID); ok && typ == "commit" {
					commitOID = peeledOID
				}
			}
		}
		if !forge.IsValidSHA40(commitOID) {
			continue
		}
		tags = append(tags, localTagInfo{
			Name:       name,
			ObjectType: objType,
			ObjectOID:  objOID,
			PeeledOID:  peeledOID,
			CommitOID:  commitOID,
			SemVer:     sv,
		})
	}
	return tags, nil
}

func readLocalAnnotatedTag(r gitprobe.GitRunner, dir, tagName string) (tagOID, commitOID string, ok bool) {
	res, err := r.Run(dir, nil, "--no-optional-locks", "for-each-ref",
		"--format=%(objecttype)\t%(objectname)\t%(*objectname)",
		"refs/tags/"+tagName,
	)
	if err != nil || res.ExitCode != 0 {
		return "", "", false
	}
	line := strings.TrimSpace(string(res.Stdout))
	if line == "" {
		return "", "", false
	}
	parts := strings.Split(line, "\t")
	if len(parts) != 3 || parts[0] != "tag" || !forge.IsValidSHA40(parts[1]) || !forge.IsValidSHA40(parts[2]) {
		return "", "", false
	}
	return parts[1], parts[2], true
}

type remoteTagRef struct {
	RawOID    string
	PeeledOID string
}

// parseRemoteTagLSRemote parses `git ls-remote` output (without --refs) into optional branch OID
// and tag refs keyed by tag name (distinguishing annotated tag OIDs from `^{}` peeled commit OIDs).
func parseRemoteTagLSRemote(stdout []byte, branchRef string) (branchOID string, tags map[string]remoteTagRef) {
	tags = make(map[string]remoteTagRef)
	for _, line := range strings.Split(strings.TrimSpace(string(stdout)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || !forge.IsValidSHA40(fields[0]) {
			continue
		}
		oid, ref := fields[0], fields[1]
		if branchRef != "" && ref == branchRef {
			branchOID = oid
			continue
		}
		if strings.HasPrefix(ref, "refs/tags/") {
			name := strings.TrimPrefix(ref, "refs/tags/")
			if strings.HasSuffix(name, "^{}") {
				base := strings.TrimSuffix(name, "^{}")
				entry := tags[base]
				entry.PeeledOID = oid
				tags[base] = entry
			} else {
				entry := tags[name]
				entry.RawOID = oid
				tags[name] = entry
			}
		}
	}
	return branchOID, tags
}

// findUniqueBound returns the unique commit C in oids such that every other X in oids satisfies
// is-ancestor(X, C) when wantUpper is true, or is-ancestor(C, X) when wantUpper is false.
func findUniqueBound(r gitprobe.GitRunner, dir string, oids []string, wantUpper bool) (string, bool, error) {
	if len(oids) == 0 {
		return "", false, nil
	}
	if len(oids) == 1 {
		return oids[0], true, nil
	}
	var winners []string
	for _, cand := range oids {
		ok := true
		for _, other := range oids {
			if cand == other {
				continue
			}
			a, b := cand, other
			if wantUpper {
				a, b = other, cand
			}
			anc, err := IsAncestor(r, dir, a, b)
			if err != nil {
				return "", false, err
			}
			if !anc {
				ok = false
				break
			}
		}
		if ok {
			winners = append(winners, cand)
		}
	}
	if len(winners) != 1 {
		return "", false, nil
	}
	return winners[0], true, nil
}

// SectionHasItems reports whether a CHANGELOG section contains at least one bullet item.
func SectionHasItems(sec changelog.Section) bool {
	if len(sec.DirectItems) > 0 {
		return true
	}
	for _, sub := range sec.Subsections {
		if len(sub.Items) > 0 {
			return true
		}
	}
	return false
}

// FindChangelogSection locates the non-unreleased section matching bareVer in doc.
func FindChangelogSection(doc changelog.Document, bareVer string) (*changelog.Section, int) {
	for i := range doc.Sections {
		if !doc.Sections[i].Unreleased && doc.Sections[i].NormVersion == bareVer {
			cp := doc.Sections[i]
			return &cp, i
		}
	}
	return nil, -1
}

// ParseChangelogSection parses raw CHANGELOG.md bytes and looks up bareVer, returning structured
// errors tagged with errCode on parse errors (section may be nil if absent).
func ParseChangelogSection(raw []byte, bareVer string, errCode errcode.Code) (changelog.Document, *changelog.Section, int, error) {
	doc, diags := changelog.Parse(raw)
	if len(diags) > 0 {
		return changelog.Document{}, nil, -1, errcode.New(errCode, fmt.Sprintf("CHANGELOG.md:%d: %s", diags[0].Line, diags[0].Message))
	}
	sec, idx := FindChangelogSection(doc, bareVer)
	return doc, sec, idx, nil
}

func readRemoteAnnotatedTag(r gitprobe.GitRunner, dir, remote, tagName string) (tagOID, commitOID string, ok bool) {
	res, err := r.Run(dir, nil, "--no-optional-locks",
		"ls-remote", remote, "refs/tags/"+tagName, "refs/tags/"+tagName+"^{}")
	if err != nil || res.ExitCode != 0 {
		return "", "", false
	}
	_, tags := parseRemoteTagLSRemote(res.Stdout, "")
	if ref := tags[tagName]; ref.RawOID != "" && ref.PeeledOID != "" {
		return ref.RawOID, ref.PeeledOID, true
	}
	return "", "", false
}
