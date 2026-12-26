package gitprobe

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"

	"github.com/no7mks/mdf/internal/errcode"
)

// TreeEntry is the canonical Git tree entry representation shared by B, H, and W.
type TreeEntry struct {
	Mode           string `json:"mode"`
	OID            string `json:"oid"`
	SubmoduleDirty bool   `json:"submodule_dirty,omitempty"`
}

type treeDelta struct {
	present bool
	entry   TreeEntry
}

// TreeView represents a Git tree snapshot (B, H, or W) backed by an immutable
// shared base map plus a small per-tree delta overlay for O(|changed|) construction and diffing.
type TreeView struct {
	base    *map[string]TreeEntry
	overlay map[string]treeDelta
}

// NewTreeView wraps a copy of entries as a standalone TreeView.
func NewTreeView(entries map[string]TreeEntry) TreeView {
	cp := make(map[string]TreeEntry, len(entries))
	for k, v := range entries {
		cp[k] = v
	}
	return TreeView{base: &cp}
}

func newOverlayTreeView(base *map[string]TreeEntry, overlay map[string]treeDelta) TreeView {
	return TreeView{base: base, overlay: overlay}
}

// Get returns the TreeEntry at POSIX path p if present.
func (t TreeView) Get(p string) (TreeEntry, bool) {
	if d, ok := t.overlay[p]; ok {
		return d.entry, d.present
	}
	if t.base == nil {
		return TreeEntry{}, false
	}
	e, ok := (*t.base)[p]
	return e, ok
}

// ForEachPrefix invokes fn for every entry matching prefix (exact path or directory prefix)
// without materializing a copy of the full tree.
func (t TreeView) ForEachPrefix(prefix string, fn func(path string, e TreeEntry)) {
	if prefix == "" {
		return
	}
	if e, ok := t.Get(prefix); ok {
		fn(prefix, e)
		return
	}
	matchAll := prefix == "."
	dirPrefix := prefix + "/"
	if t.base != nil {
		for k, v := range *t.base {
			if _, overridden := t.overlay[k]; overridden {
				continue
			}
			if matchAll || strings.HasPrefix(k, dirPrefix) {
				fn(k, v)
			}
		}
	}
	for k, d := range t.overlay {
		if !d.present {
			continue
		}
		if matchAll || strings.HasPrefix(k, dirPrefix) {
			fn(k, d.entry)
		}
	}
}

// Len returns the number of entries in the tree.
func (t TreeView) Len() int {
	n := 0
	if t.base != nil {
		n = len(*t.base)
	}
	for k, d := range t.overlay {
		inBase := false
		if t.base != nil {
			_, inBase = (*t.base)[k]
		}
		if d.present && !inBase {
			n++
		} else if !d.present && inBase {
			n--
		}
	}
	return n
}

// Entries materializes a fresh map copy of all tree entries.
func (t TreeView) Entries() map[string]TreeEntry {
	baseLen := 0
	if t.base != nil {
		baseLen = len(*t.base)
	}
	cp := make(map[string]TreeEntry, baseLen+len(t.overlay))
	if t.base != nil {
		for k, v := range *t.base {
			cp[k] = v
		}
	}
	for k, d := range t.overlay {
		if d.present {
			cp[k] = d.entry
		} else {
			delete(cp, k)
		}
	}
	return cp
}

// TreeDiff describes a net change for a single path between two TreeViews.
type TreeDiff struct {
	Path      string
	From      TreeEntry
	FromExist bool
	To        TreeEntry
	ToExist   bool
}

// DiffTree computes the deterministic sorted net difference between from and to.
// When from and to share the same immutable base map, diffing inspects only the
// delta overlays in O(|from.overlay| + |to.overlay|) time.
func DiffTree(from, to TreeView) []TreeDiff {
	var diffs []TreeDiff
	if from.base != nil && from.base == to.base {
		seen := make(map[string]struct{}, len(from.overlay)+len(to.overlay))
		check := func(k string) {
			if _, ok := seen[k]; ok {
				return
			}
			seen[k] = struct{}{}
			vf, okF := from.Get(k)
			vt, okT := to.Get(k)
			if okF != okT || (okF && vf != vt) {
				diffs = append(diffs, TreeDiff{
					Path:      k,
					From:      vf,
					FromExist: okF,
					To:        vt,
					ToExist:   okT,
				})
			}
		}
		for k := range from.overlay {
			check(k)
		}
		for k := range to.overlay {
			check(k)
		}
		sort.Slice(diffs, func(i, j int) bool { return diffs[i].Path < diffs[j].Path })
		return diffs
	}

	fromMap := from.Entries()
	toMap := to.Entries()
	for k, vf := range fromMap {
		vt, ok := toMap[k]
		if !ok || vt != vf {
			diffs = append(diffs, TreeDiff{
				Path:      k,
				From:      vf,
				FromExist: true,
				To:        vt,
				ToExist:   ok,
			})
		}
	}
	for k, vt := range toMap {
		if _, ok := fromMap[k]; !ok {
			diffs = append(diffs, TreeDiff{
				Path:      k,
				FromExist: false,
				To:        vt,
				ToExist:   true,
			})
		}
	}
	sort.Slice(diffs, func(i, j int) bool { return diffs[i].Path < diffs[j].Path })
	return diffs
}

type statusRecord struct {
	XY   string
	Sub  string
	MH   string
	MI   string
	MW   string
	HH   string
	HI   string
	Path string
}

type statusData struct {
	HeadOID    string
	Branch     string
	Unborn     bool
	Detached   bool
	Records    []statusRecord
	Untracked  []string
	FoldedDirs []string
	Conflicts  []string
}

type diffRecord struct {
	MB   string
	MH   string
	HB   string
	HH   string
	Path string
}

type batchItem struct {
	Missing bool
	OID     string
	Type    string
	Data    []byte
}

func readNulRecord(br *bufio.Reader) ([]byte, bool, error) {
	rec, err := br.ReadSlice(0)
	if err == nil {
		return rec[:len(rec)-1], true, nil
	}
	if err == bufio.ErrBufferFull {
		buf := append([]byte(nil), rec...)
		rest, rErr := br.ReadBytes(0)
		buf = append(buf, rest...)
		if rErr != nil {
			if rErr == io.EOF {
				return buf, len(buf) > 0, nil
			}
			return nil, false, rErr
		}
		return buf[:len(buf)-1], true, nil
	}
	if err == io.EOF {
		if len(rec) == 0 {
			return nil, false, nil
		}
		return rec, true, nil
	}
	return nil, false, err
}

func internGitMode(b []byte) string {
	switch string(b) {
	case "100644":
		return "100644"
	case "100755":
		return "100755"
	case "120000":
		return "120000"
	case "160000":
		return "160000"
	default:
		return string(b)
	}
}

func parseStatusV2(r io.Reader) (statusData, error) {
	br := bufio.NewReaderSize(r, 32*1024)
	var out statusData
	for {
		raw, ok, err := readNulRecord(br)
		if err != nil {
			return statusData{}, errcode.Wrap(errcode.ErrInternal, "read git status output", err)
		}
		if !ok {
			break
		}
		rec := string(raw)
		switch {
		case strings.HasPrefix(rec, "# branch.oid "):
			oid := rec[len("# branch.oid "):]
			if oid == "(initial)" {
				out.Unborn = true
			} else {
				out.HeadOID = oid
			}
		case strings.HasPrefix(rec, "# branch.head "):
			head := rec[len("# branch.head "):]
			if head == "(detached)" {
				out.Detached = true
			} else {
				out.Branch = head
			}
		case strings.HasPrefix(rec, "1 "):
			parts := strings.SplitN(rec, " ", 9)
			if len(parts) != 9 {
				return statusData{}, errcode.New(errcode.ErrInternal, fmt.Sprintf("malformed git status record: %q", rec))
			}
			out.Records = append(out.Records, statusRecord{
				XY:   parts[1],
				Sub:  parts[2],
				MH:   parts[3],
				MI:   parts[4],
				MW:   parts[5],
				HH:   parts[6],
				HI:   parts[7],
				Path: parts[8],
			})
		case strings.HasPrefix(rec, "u "):
			parts := strings.SplitN(rec, " ", 11)
			if len(parts) != 11 {
				return statusData{}, errcode.New(errcode.ErrInternal, fmt.Sprintf("malformed git status unmerged record: %q", rec))
			}
			out.Conflicts = append(out.Conflicts, parts[10])
		case strings.HasPrefix(rec, "? "):
			p := rec[2:]
			if strings.HasSuffix(p, "/") {
				out.FoldedDirs = append(out.FoldedDirs, p)
			} else {
				out.Untracked = append(out.Untracked, p)
			}
		}
	}
	return out, nil
}

func parseLsFilesStage(r io.Reader) (map[string]TreeEntry, []string, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	entries := make(map[string]TreeEntry, 10240)
	var conflicts []string
	for {
		rec, ok, err := readNulRecord(br)
		if err != nil {
			return nil, nil, errcode.Wrap(errcode.ErrInternal, "read git ls-files --stage output", err)
		}
		if !ok {
			break
		}
		tab := bytes.IndexByte(rec, '\t')
		if tab <= 0 {
			return nil, nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("malformed ls-files --stage record: %q", string(rec)))
		}
		meta := rec[:tab]
		sp1 := bytes.IndexByte(meta, ' ')
		if sp1 <= 0 {
			return nil, nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("malformed ls-files --stage meta: %q", string(meta)))
		}
		sp2Rel := bytes.IndexByte(meta[sp1+1:], ' ')
		if sp2Rel <= 0 {
			return nil, nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("malformed ls-files --stage meta: %q", string(meta)))
		}
		sp2 := sp1 + 1 + sp2Rel
		mode := internGitMode(meta[:sp1])
		oid := string(meta[sp1+1 : sp2])
		stage := meta[sp2+1:]
		p := string(rec[tab+1:])
		if len(stage) != 1 || stage[0] != '0' {
			conflicts = append(conflicts, p)
			continue
		}
		entries[p] = TreeEntry{Mode: mode, OID: oid}
	}
	return entries, conflicts, nil
}

func parseDiffRaw(r io.Reader) ([]diffRecord, error) {
	br := bufio.NewReaderSize(r, 32*1024)
	var out []diffRecord
	for {
		metaRec, ok, err := readNulRecord(br)
		if err != nil {
			return nil, errcode.Wrap(errcode.ErrInternal, "read git diff --raw output", err)
		}
		if !ok {
			break
		}
		if len(metaRec) == 0 || metaRec[0] != ':' {
			return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("malformed git diff --raw header: %q", string(metaRec)))
		}
		fields := strings.Fields(string(metaRec[1:]))
		if len(fields) < 5 {
			return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("malformed git diff --raw fields: %q", string(metaRec)))
		}
		pathRec, ok, err := readNulRecord(br)
		if err != nil {
			return nil, errcode.Wrap(errcode.ErrInternal, "read git diff --raw path", err)
		}
		if !ok {
			return nil, errcode.New(errcode.ErrInternal, "truncated git diff --raw output")
		}
		out = append(out, diffRecord{
			MB:   fields[0],
			MH:   fields[1],
			HB:   fields[2],
			HH:   fields[3],
			Path: string(pathRec),
		})
	}
	return out, nil
}

func parseLsTree(r io.Reader) (map[string]TreeEntry, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	entries := make(map[string]TreeEntry, 10240)
	for {
		rec, ok, err := readNulRecord(br)
		if err != nil {
			return nil, errcode.Wrap(errcode.ErrInternal, "read git ls-tree output", err)
		}
		if !ok {
			break
		}
		tab := bytes.IndexByte(rec, '\t')
		if tab <= 0 {
			return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("malformed ls-tree record: %q", string(rec)))
		}
		fields := strings.Fields(string(rec[:tab]))
		if len(fields) != 3 {
			return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("malformed ls-tree meta: %q", string(rec[:tab])))
		}
		entries[string(rec[tab+1:])] = TreeEntry{Mode: fields[0], OID: fields[2]}
	}
	return entries, nil
}

// LoadCommitTree reads commitOID's tree (optionally narrowed by repo-relative paths)
// via read-only `git ls-tree -r -z` into a TreeView.
func LoadCommitTree(r GitRunner, repoRoot, commitOID string, paths ...string) (TreeView, error) {
	if r == nil {
		r = ExecGitRunner{}
	}
	args := []string{"--no-optional-locks", "ls-tree", "-r", "-z", commitOID}
	if len(paths) > 0 {
		args = append(args, "--")
		args = append(args, paths...)
	}
	res, err := r.Run(repoRoot, nil, args...)
	if err != nil {
		return TreeView{}, err
	}
	if res.ExitCode != 0 {
		return TreeView{}, errcode.New(errcode.ErrInternal, fmt.Sprintf("git ls-tree %s failed: %s", commitOID, strings.TrimSpace(string(res.Stderr))))
	}
	entries, err := parseLsTree(bytes.NewReader(res.Stdout))
	if err != nil {
		return TreeView{}, err
	}
	return NewTreeView(entries), nil
}

// ReadBlobsBatch reads multiple Git object OIDs in a single read-only `git cat-file --batch`
// invocation, deduplicating queries and omitting missing objects.
func ReadBlobsBatch(r GitRunner, repoRoot string, oids []string) (map[string][]byte, error) {
	out := make(map[string][]byte)
	if len(oids) == 0 {
		return out, nil
	}
	if r == nil {
		r = ExecGitRunner{}
	}
	seen := make(map[string]struct{}, len(oids))
	queries := make([]string, 0, len(oids))
	var stdinBuf bytes.Buffer
	for _, oid := range oids {
		if oid == "" {
			continue
		}
		if _, dup := seen[oid]; dup {
			continue
		}
		seen[oid] = struct{}{}
		queries = append(queries, oid)
		stdinBuf.WriteString(oid)
		stdinBuf.WriteByte('\n')
	}
	if len(queries) == 0 {
		return out, nil
	}
	res, err := r.Run(repoRoot, stdinBuf.Bytes(), "--no-optional-locks", "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("git cat-file --batch failed: %s", strings.TrimSpace(string(res.Stderr))))
	}
	items, err := parseCatFileBatch(bytes.NewReader(res.Stdout), queries)
	if err != nil {
		return nil, err
	}
	for oid, item := range items {
		if !item.Missing {
			out[oid] = item.Data
		}
	}
	return out, nil
}

func parseNulStrings(r io.Reader) ([]string, error) {
	br := bufio.NewReaderSize(r, 32*1024)
	var out []string
	for {
		rec, ok, err := readNulRecord(br)
		if err != nil {
			return nil, errcode.Wrap(errcode.ErrInternal, "read NUL-delimited git output", err)
		}
		if !ok {
			break
		}
		out = append(out, string(rec))
	}
	return out, nil
}

func parseMergeBases(raw []byte) []string {
	fields := strings.Fields(string(raw))
	bases := make([]string, 0, len(fields))
	for _, f := range fields {
		if len(f) == 40 {
			bases = append(bases, f)
		}
	}
	sort.Strings(bases)
	return bases
}

// parseCatFileBatch parses git cat-file --batch output with strict binary length framing.
func parseCatFileBatch(r io.Reader, queries []string) (map[string]batchItem, error) {
	br := bufio.NewReaderSize(r, 32*1024)
	res := make(map[string]batchItem, len(queries))
	for _, q := range queries {
		header, err := br.ReadString('\n')
		if err != nil {
			return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("read cat-file --batch header for %q", q), err)
		}
		line := strings.TrimSuffix(strings.TrimSuffix(header, "\n"), "\r")
		if line == q+" missing" || strings.HasSuffix(line, " missing") {
			res[q] = batchItem{Missing: true}
			continue
		}
		parts := strings.Split(line, " ")
		if len(parts) != 3 {
			return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("malformed cat-file --batch header %q", line))
		}
		size, err := strconv.Atoi(parts[2])
		if err != nil || size < 0 {
			return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("invalid cat-file --batch size in %q", line))
		}
		payload := make([]byte, size)
		if _, err := io.ReadFull(br, payload); err != nil {
			return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("read cat-file --batch payload for %q", q), err)
		}
		nl, err := br.ReadByte()
		if err != nil || nl != '\n' {
			return nil, errcode.New(errcode.ErrInternal, fmt.Sprintf("missing trailing newline in cat-file --batch for %q", q))
		}
		res[q] = batchItem{
			OID:  parts[0],
			Type: parts[1],
			Data: payload,
		}
	}
	return res, nil
}

// quoteGitStdinPath quotes paths for git hash-object --stdin-paths using Git's
// C-style octal escaping for control bytes (< 0x20 and 0x7f), quotes, and backslashes.
func quoteGitStdinPath(p string) string {
	needsQuote := strings.HasPrefix(p, "\"")
	if !needsQuote {
		for i := 0; i < len(p); i++ {
			b := p[i]
			if b == '"' || b == '\\' || b < 0x20 || b == 0x7f {
				needsQuote = true
				break
			}
		}
	}
	if !needsQuote {
		return p
	}
	var b strings.Builder
	b.Grow(len(p) + 8)
	b.WriteByte('"')
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch c {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\a':
			b.WriteString(`\a`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\v':
			b.WriteString(`\v`)
		default:
			if c < 0x20 || c == 0x7f {
				fmt.Fprintf(&b, `\%03o`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}
