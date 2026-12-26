package workitem

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/store"
)

var (
	fileLocksMu sync.Mutex
	fileLocks   = make(map[string]*sync.Mutex)
)

func lockFile(p string) *sync.Mutex {
	clean := filepath.Clean(p)
	fileLocksMu.Lock()
	defer fileLocksMu.Unlock()
	mu, ok := fileLocks[clean]
	if !ok {
		mu = &sync.Mutex{}
		fileLocks[clean] = mu
	}
	return mu
}

func atomicWriteFile(dst string, payload []byte, perm os.FileMode) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return errcode.Wrap(errcode.ErrInternal, "create directory for "+dst, err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-mdf-*")
	if err != nil {
		return errcode.Wrap(errcode.ErrInternal, "create temp file", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return errcode.Wrap(errcode.ErrInternal, "chmod temp file", err)
	}
	if _, err := tmp.Write(payload); err != nil {
		cleanup()
		return errcode.Wrap(errcode.ErrInternal, "write temp file", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return errcode.Wrap(errcode.ErrInternal, "sync temp file", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return errcode.Wrap(errcode.ErrInternal, "close temp file", err)
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		return errcode.Wrap(errcode.ErrInternal, "atomic rename", err)
	}
	return nil
}

// CacheFile represents <git-common-dir>/mdf/workitems-cache.json.
type CacheFile struct {
	Version   int              `json:"version"`
	RepoSlug  string           `json:"repo_slug,omitempty"`
	UpdatedAt string           `json:"updated_at,omitempty"`
	SyncState forge.SyncState  `json:"sync_state"`
	Items     []forge.WorkItem `json:"items,omitempty"`
	Warnings  []string         `json:"warnings,omitempty"`
}

// CachePath returns <commonDir>/mdf/workitems-cache.json.
func CachePath(commonDir string) string {
	return filepath.Join(commonDir, "mdf", "workitems-cache.json")
}

// ReadCache reads workitems-cache.json without creating directories.
func ReadCache(commonDir string) (CacheFile, bool, error) {
	if strings.TrimSpace(commonDir) == "" {
		return CacheFile{Version: 1, SyncState: forge.SyncUnsynced}, false, nil
	}
	p := CachePath(commonDir)
	mu := lockFile(p)
	mu.Lock()
	defer mu.Unlock()

	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return CacheFile{Version: 1, SyncState: forge.SyncUnsynced}, false, nil
		}
		return CacheFile{Version: 1, SyncState: forge.SyncUnsynced}, false, errcode.Wrap(errcode.ErrInternal, "read workitems cache", err)
	}
	var cf CacheFile
	if err := json.Unmarshal(data, &cf); err != nil {
		return CacheFile{Version: 1, SyncState: forge.SyncUnsynced}, false, nil
	}
	if cf.Version == 0 {
		cf.Version = 1
	}
	if cf.SyncState == "" {
		cf.SyncState = forge.SyncUnsynced
	}
	return cf, true, nil
}

// WriteCache atomically writes workitems-cache.json.
func WriteCache(commonDir string, cf CacheFile) error {
	if strings.TrimSpace(commonDir) == "" {
		return errcode.New(errcode.ErrInvalidUsage, "commonDir must not be empty")
	}
	if cf.Version == 0 {
		cf.Version = 1
	}
	p := CachePath(commonDir)
	mu := lockFile(p)
	mu.Lock()
	defer mu.Unlock()

	payload, err := json.MarshalIndent(cf, "", "  ")
	if err != nil {
		return errcode.Wrap(errcode.ErrInternal, "marshal workitems cache", err)
	}
	return atomicWriteFile(p, append(payload, '\n'), 0o644)
}

// RefreshCache synchronizes open work items from client into workitems-cache.json.
// On offline/auth/pagination errors it NEVER writes a fake SyncSynced snapshot and marks
// returned items with DepUnknown so callers never mistake unknown state for unblocked.
func RefreshCache(ctx context.Context, commonDir, repoSlug string, client forge.WorkItemClient, now func() time.Time) (CacheFile, error) {
	if now == nil {
		now = time.Now
	}
	if client == nil {
		return CacheFile{
			Version:   1,
			RepoSlug:  repoSlug,
			SyncState: forge.SyncUnsynced,
			Warnings:  []string{"forge workitem client unavailable"},
		}, errcode.New(errcode.ErrForgeUnavailable, "forge workitem client unavailable")
	}

	res, err := client.ListWorkItems(ctx, forge.ListWorkItemsOptions{State: "open"})
	if err != nil || res.SyncState != forge.SyncSynced {
		syncState := res.SyncState
		if syncState == "" || syncState == forge.SyncSynced {
			syncState = forge.SyncUnsynced
		}
		items := make([]forge.WorkItem, len(res.Items))
		for i, it := range res.Items {
			it.SyncState = syncState
			it.DependencyState = forge.DepUnknown
			items[i] = it
		}
		warnings := append([]string(nil), res.Warnings...)
		if err != nil {
			warnings = append(warnings, err.Error())
		}
		return CacheFile{
			Version:   1,
			RepoSlug:  repoSlug,
			UpdatedAt: now().UTC().Format(time.RFC3339),
			SyncState: syncState,
			Items:     items,
			Warnings:  warnings,
		}, err
	}

	cf := CacheFile{
		Version:   1,
		RepoSlug:  repoSlug,
		UpdatedAt: now().UTC().Format(time.RFC3339),
		SyncState: forge.SyncSynced,
		Items:     res.Items,
		Warnings:  res.Warnings,
	}
	if commonDir != "" {
		if wErr := WriteCache(commonDir, cf); wErr != nil {
			return cf, wErr
		}
	}
	return cf, nil
}

// LocalJotEntry represents a single line item in the user-private <UserConfigDir>/jots/<repo-id>.md file.
type LocalJotEntry struct {
	Timestamp string `json:"timestamp,omitempty"`
	Title     string `json:"title"`
	Body      string `json:"body,omitempty"`
}

// RepoID computes a safe deterministic identifier for <UserConfigDir>/jots/<repo-id>.md.
func RepoID(repoSlug, commonDir string) string {
	s := strings.TrimSpace(repoSlug)
	if s != "" {
		var b strings.Builder
		for i := 0; i < len(s); i++ {
			c := s[i]
			switch {
			case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-':
				b.WriteByte(c)
			case c == '/':
				b.WriteString("--")
			default:
				b.WriteByte('-')
			}
		}
		clean := strings.Trim(b.String(), ".-")
		if clean != "" {
			return clean
		}
	}
	sum := sha256.Sum256([]byte(filepath.Clean(commonDir)))
	return "local-" + hex.EncodeToString(sum[:8])
}

// LocalJotsPath returns <UserConfigDir>/jots/<repo-id>.md.
func LocalJotsPath(repoID string) (string, error) {
	dir := config.ResolveUserConfigDir()
	if dir == "" {
		return "", errcode.New(errcode.ErrInternal, "cannot resolve user config directory for private jots")
	}
	if err := store.ValidateSlug(repoID); err != nil {
		return "", err
	}
	return filepath.Join(dir, "jots", repoID+".md"), nil
}

// AppendLocalJot appends an entry to the user-private <UserConfigDir>/jots/<repo-id>.md file.
// Private jots are original user data and are never cleaned by cache resets or close-out.
func AppendLocalJot(repoID, title, body string, now time.Time) (string, LocalJotEntry, error) {
	t := strings.TrimSpace(title)
	if t == "" {
		return "", LocalJotEntry{}, errcode.New(errcode.ErrInvalidUsage, "jot text must not be empty")
	}
	p, err := LocalJotsPath(repoID)
	if err != nil {
		return "", LocalJotEntry{}, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	entry := LocalJotEntry{
		Timestamp: now.UTC().Format(time.RFC3339),
		Title:     t,
		Body:      strings.TrimSpace(body),
	}

	mu := lockFile(p)
	mu.Lock()
	defer mu.Unlock()

	existing, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", LocalJotEntry{}, errcode.Wrap(errcode.ErrInternal, "read private jots file", err)
	}
	var buf strings.Builder
	if len(existing) == 0 {
		buf.WriteString("# Private Jots (" + repoID + ")\n\n")
	} else {
		buf.Write(existing)
		if existing[len(existing)-1] != '\n' {
			buf.WriteByte('\n')
		}
	}
	fmt.Fprintf(&buf, "- [%s] %s\n", entry.Timestamp, entry.Title)
	if entry.Body != "" {
		for _, line := range strings.Split(strings.ReplaceAll(entry.Body, "\r\n", "\n"), "\n") {
			buf.WriteString("  " + line + "\n")
		}
	}
	if err := atomicWriteFile(p, []byte(buf.String()), 0o600); err != nil {
		return "", LocalJotEntry{}, err
	}
	return p, entry, nil
}

// ListLocalJots parses entries from the user-private <UserConfigDir>/jots/<repo-id>.md file.
func ListLocalJots(repoID string) (string, []LocalJotEntry, error) {
	p, err := LocalJotsPath(repoID)
	if err != nil {
		return "", nil, err
	}
	mu := lockFile(p)
	mu.Lock()
	defer mu.Unlock()

	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return p, nil, nil
		}
		return p, nil, errcode.Wrap(errcode.ErrInternal, "read private jots file", err)
	}
	var entries []LocalJotEntry
	for _, rawLine := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		if strings.HasPrefix(rawLine, "- [") {
			rest := strings.TrimPrefix(rawLine, "- [")
			if closeIdx := strings.IndexByte(rest, ']'); closeIdx > 0 {
				ts := strings.TrimSpace(rest[:closeIdx])
				title := strings.TrimSpace(rest[closeIdx+1:])
				entries = append(entries, LocalJotEntry{Timestamp: ts, Title: title})
				continue
			}
		}
		if strings.HasPrefix(rawLine, "  ") && len(entries) > 0 {
			line := strings.TrimPrefix(rawLine, "  ")
			last := &entries[len(entries)-1]
			if last.Body == "" {
				last.Body = line
			} else {
				last.Body += "\n" + line
			}
		}
	}
	return p, entries, nil
}

// CreateJot creates a remote Draft [Jot] work item (or previews when dryRun is true).
func CreateJot(ctx context.Context, client forge.WorkItemClient, title, body string, dryRun bool) (forge.WorkItem, error) {
	clean := strings.TrimSpace(title)
	if strings.HasPrefix(clean, "[Jot] ") {
		clean = strings.TrimSpace(strings.TrimPrefix(clean, "[Jot] "))
	}
	formatted, err := FormatTitle(PrefixJot, 0, clean)
	if err != nil {
		return forge.WorkItem{}, err
	}
	if dryRun {
		return forge.WorkItem{
			Title:  formatted,
			Body:   body,
			State:  "open",
			Kind:   forge.KindJot,
			Status: forge.StatusDraft,
		}, nil
	}
	if client == nil {
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeUnavailable, "forge workitem client unavailable")
	}
	return client.CreateWorkItem(ctx, forge.CreateWorkItemInput{
		Title:  formatted,
		Body:   body,
		Kind:   forge.KindJot,
		Status: forge.StatusDraft,
	})
}

// PromoteOptions configures in-place same-ID promotion of a [Jot] work item.
type PromoteOptions struct {
	To         string // "prp" | "rfc" | "bug"
	OpenReview bool
	Title      string
	Body       string
	HasBody    bool
	DryRun     bool
}

// PromoteJot promotes an existing open [Jot] in place (same ID, zero duplicate creates).
// If a prior promotion partially succeeded (e.g. title became [RFC v1] without status/type),
// PromoteJot computes the remaining field delta and converges idempotently.
func PromoteJot(ctx context.Context, client forge.WorkItemClient, id string, opts PromoteOptions) (forge.WorkItem, error) {
	target := strings.ToLower(strings.TrimSpace(opts.To))
	switch target {
	case "prp", "rfc":
		target = "prp"
	case "bug":
	default:
		return forge.WorkItem{}, errcode.New(errcode.ErrInvalidUsage, fmt.Sprintf("invalid --to target %q (expected prp, rfc, or bug)", opts.To))
	}
	if opts.OpenReview && target == "bug" {
		return forge.WorkItem{}, errcode.New(errcode.ErrInvalidUsage, "--open-review is only valid when promoting to prp/rfc")
	}
	normID, err := NormalizeRef(id)
	if err != nil {
		return forge.WorkItem{}, err
	}
	if client == nil {
		return forge.WorkItem{}, errcode.New(errcode.ErrForgeUnavailable, "forge workitem client unavailable")
	}

	cur, err := client.GetWorkItem(ctx, normID)
	if err != nil {
		return forge.WorkItem{}, err
	}
	if cur.State != "open" {
		return forge.WorkItem{}, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("cannot promote closed work item %s", cur.ID))
	}
	parsed := ParseTitle(cur.Title)
	if !parsed.Valid {
		return forge.WorkItem{}, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("work item %s title %q does not have a valid MDF prefix", cur.ID, cur.Title))
	}
	if parsed.PrefixKind == PrefixFINAL {
		return forge.WorkItem{}, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("work item %s is already [FINAL] and cannot be promoted", cur.ID))
	}

	var (
		wantTitle  string
		wantKind   forge.WorkItemKind
		wantStatus forge.WorkItemStatus
	)
	bodyTitle := parsed.BodyTitle
	if strings.TrimSpace(opts.Title) != "" {
		bodyTitle = strings.TrimSpace(opts.Title)
	}

	if target == "prp" {
		if parsed.PrefixKind != PrefixJot && !(parsed.PrefixKind == PrefixRFC && parsed.RFCVersion == 1) {
			return forge.WorkItem{}, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("cannot promote %s (%s) to prp (must be [Jot] or partially promoted [RFC v1])", cur.ID, parsed.RawPrefix))
		}
		wantTitle, err = FormatTitle(PrefixRFC, 1, bodyTitle)
		if err != nil {
			return forge.WorkItem{}, err
		}
		wantKind = forge.KindPRP
		wantStatus = forge.StatusBacklog
		if opts.OpenReview {
			wantStatus = forge.StatusInReview
		}
	} else {
		if parsed.PrefixKind != PrefixJot && parsed.PrefixKind != PrefixBug {
			return forge.WorkItem{}, errcode.New(ErrWorkItemBlocked, fmt.Sprintf("cannot promote %s (%s) to bug (must be [Jot] or partially promoted [Bug])", cur.ID, parsed.RawPrefix))
		}
		wantTitle, err = FormatTitle(PrefixBug, 0, bodyTitle)
		if err != nil {
			return forge.WorkItem{}, err
		}
		wantKind = forge.KindBug
		wantStatus = forge.StatusBacklog
	}

	var upd forge.UpdateWorkItemInput
	changed := false
	if cur.Title != wantTitle {
		t := wantTitle
		upd.Title = &t
		changed = true
	}
	if opts.HasBody && cur.Body != opts.Body {
		b := opts.Body
		upd.Body = &b
		changed = true
	}
	if cur.Kind != wantKind || (wantKind == forge.KindPRP && !strings.EqualFold(cur.IssueType, "Feature")) || (wantKind == forge.KindBug && !strings.EqualFold(cur.IssueType, "Bug")) {
		k := wantKind
		upd.Kind = &k
		changed = true
	}
	if cur.Status != wantStatus {
		s := wantStatus
		upd.Status = &s
		changed = true
	}

	if opts.DryRun {
		preview := cur
		preview.Title = wantTitle
		if opts.HasBody {
			preview.Body = opts.Body
		}
		preview.Kind = wantKind
		preview.Status = wantStatus
		return preview, nil
	}
	if !changed {
		return cur, nil
	}
	return client.UpdateWorkItem(ctx, cur.ID, upd)
}
