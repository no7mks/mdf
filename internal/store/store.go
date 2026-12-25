package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/no7mks/mdf/internal/errcode"
)

var (
	pathLocksMu sync.Mutex
	pathLocks   = make(map[string]*sync.Mutex)
)

func canonicalizePath(absPath string) string {
	clean := filepath.Clean(absPath)
	cur := clean
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func lockForPath(absPath string) *sync.Mutex {
	clean := canonicalizePath(absPath)
	pathLocksMu.Lock()
	defer pathLocksMu.Unlock()
	mu, ok := pathLocks[clean]
	if !ok {
		mu = &sync.Mutex{}
		pathLocks[clean] = mu
	}
	return mu
}

// BranchStateKey derives the fixed-length shared delivery state key ("-b-" + 64-char lowercase
// sha256 hex) for a named branch. The leading '-' makes it strictly disjoint from all legacy
// trimmed delivery slugs and readable worktree directory names.
func BranchStateKey(branch string) (string, error) {
	if branch == "" {
		return "", errcode.New(errcode.ErrInvalidUsage, "branch name must not be empty")
	}
	for i := 0; i < len(branch); i++ {
		if branch[i] < 0x20 || branch[i] == 0x7f {
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("branch name %q contains control characters", branch))
		}
	}
	sum := sha256.Sum256([]byte(branch))
	return "-b-" + hex.EncodeToString(sum[:]), nil
}

// DetachedStateKey derives the shared delivery state key ("-d-" + lowercase hex headOID)
// for a detached HEAD commit. Empty/unborn headOID returns ERR_INVALID_USAGE so callers
// stay memory-only without writing state files.
func DetachedStateKey(headOID string) (string, error) {
	if headOID == "" {
		return "", errcode.New(errcode.ErrInvalidUsage, "detached HEAD OID must not be empty")
	}
	for i := 0; i < len(headOID); i++ {
		c := headOID[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return "", errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid detached HEAD OID %q", headOID))
		}
	}
	return "-d-" + strings.ToLower(headOID), nil
}

// ValidateSlug verifies that slug is a safe delivery filename component ([A-Za-z0-9._-]).
func ValidateSlug(slug string) error {
	if slug == "" || slug == "." || slug == ".." {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid delivery slug %q", slug))
	}
	for i := 0; i < len(slug); i++ {
		c := slug[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == '-'
		if !ok {
			return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid delivery slug %q: disallowed character %q", slug, c))
		}
	}
	return nil
}

// ValidateSection verifies a named section key inside a delivery state file.
func ValidateSection(section string) error {
	if section == "" || strings.TrimSpace(section) != section {
		return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid section name %q", section))
	}
	for i := 0; i < len(section); i++ {
		if section[i] <= 0x20 || section[i] == 0x7f {
			return errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid section name %q", section))
		}
	}
	return nil
}

// DeliveryPath computes <commonDir>/mdf/deliveries/<slug>.json without touching disk.
func DeliveryPath(commonDir, slug string) (string, error) {
	if strings.TrimSpace(commonDir) == "" {
		return "", errcode.New(errcode.ErrInvalidUsage, "git common dir must not be empty")
	}
	if err := ValidateSlug(slug); err != nil {
		return "", err
	}
	p := filepath.Join(commonDir, "mdf", "deliveries", slug+".json")
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", errcode.Wrap(errcode.ErrInternal, "resolve delivery store path", err)
	}
	return filepath.Clean(abs), nil
}

// StatSlug reports whether the delivery state file for slug exists without creating directories.
func StatSlug(commonDir, slug string) (exists bool, path string, err error) {
	p, err := DeliveryPath(commonDir, slug)
	if err != nil {
		return false, "", err
	}
	info, statErr := os.Stat(p)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return false, p, nil
		}
		return false, p, errcode.Wrap(errcode.ErrInternal, "stat delivery store", statErr)
	}
	if info.IsDir() {
		return false, p, errcode.New(errcode.ErrInternal, fmt.Sprintf("delivery store path %q is a directory", p))
	}
	return true, p, nil
}

// Store manages atomic named-section reads and updates for a single delivery slug
// using a process-local per-path mutex and atomic same-directory temp file rename.
type Store struct {
	path string
	slug string
	mu   *sync.Mutex
}

// Open returns a Store handle for <commonDir>/mdf/deliveries/<slug>.json without creating files or directories.
func Open(commonDir, slug string) (*Store, error) {
	p, err := DeliveryPath(commonDir, slug)
	if err != nil {
		return nil, err
	}
	return &Store{
		path: p,
		slug: slug,
		mu:   lockForPath(p),
	}, nil
}

// Path returns the canonical absolute path of the backing JSON file.
func (s *Store) Path() string {
	return s.path
}

// ReadSection reads a single named section. Missing files return (nil, false, false, nil)
// without creating directories; corrupted JSON returns (nil, false, true, nil).
func (s *Store) ReadSection(section string) (raw json.RawMessage, exists bool, corrupted bool, err error) {
	if err := ValidateSection(section); err != nil {
		return nil, false, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	sections, cor, err := s.readAllLocked()
	if err != nil {
		return nil, false, false, err
	}
	if cor {
		return nil, false, true, nil
	}
	val, ok := sections[section]
	if !ok {
		return nil, false, false, nil
	}
	cp := append(json.RawMessage(nil), val...)
	return cp, true, false, nil
}

// UpdateSection atomically reads, transforms, and persists a single named section.
// Returning nil or empty slice from fn deletes the section. Corrupted files are safely rebuilt.
func (s *Store) UpdateSection(section string, fn func(existing json.RawMessage, existed bool) (json.RawMessage, error)) (rebuilt bool, err error) {
	if err := ValidateSection(section); err != nil {
		return false, err
	}
	if fn == nil {
		return false, errcode.New(errcode.ErrInvalidUsage, "UpdateSection callback must not be nil")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	sections, cor, err := s.readAllLocked()
	if err != nil {
		return false, err
	}
	if cor {
		sections = make(map[string]json.RawMessage)
		rebuilt = true
	}

	existing, existed := sections[section]
	var existingCopy json.RawMessage
	if existed {
		existingCopy = append(json.RawMessage(nil), existing...)
	}

	next, err := fn(existingCopy, existed)
	if err != nil {
		return false, err
	}
	if len(next) == 0 {
		delete(sections, section)
	} else {
		if !json.Valid(next) {
			return false, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("section %q update produced invalid JSON", section))
		}
		sections[section] = append(json.RawMessage(nil), next...)
	}

	if err := s.writeAllLocked(sections); err != nil {
		return false, err
	}
	return rebuilt, nil
}

func (s *Store) readAllLocked() (map[string]json.RawMessage, bool, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return make(map[string]json.RawMessage), false, nil
		}
		return nil, false, errcode.Wrap(errcode.ErrInternal, "read delivery store", err)
	}
	var sections map[string]json.RawMessage
	if err := json.Unmarshal(data, &sections); err != nil || sections == nil {
		return nil, true, nil
	}
	return sections, false, nil
}

func (s *Store) writeAllLocked(sections map[string]json.RawMessage) error {
	payload, err := json.MarshalIndent(sections, "", "  ")
	if err != nil {
		return errcode.Wrap(errcode.ErrInternal, "marshal delivery store", err)
	}
	payload = append(payload, '\n')

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "create delivery store directory", err)
	}

	tmp, err := os.CreateTemp(dir, ".tmp-"+s.slug+"-*")
	if err != nil {
		return errcode.Wrap(errcode.ErrInternal, "create delivery store temp file", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}

	if _, err := tmp.Write(payload); err != nil {
		cleanup()
		return errcode.Wrap(errcode.ErrInternal, "write delivery store temp file", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return errcode.Wrap(errcode.ErrInternal, "sync delivery store temp file", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return errcode.Wrap(errcode.ErrInternal, "close delivery store temp file", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		_ = os.Remove(tmpName)
		return errcode.Wrap(errcode.ErrInternal, "commit delivery store rename", err)
	}
	return nil
}
