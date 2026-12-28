package review

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
)

const (
	// MaxDiffFileBytes caps in-memory blob/worktree file reads at 2 MiB.
	MaxDiffFileBytes = 2 * 1024 * 1024
	// binarySniffBytes follows Git's 8000-byte NUL heuristic for binary detection.
	binarySniffBytes = 8000
	// maxBatchHeaderBytes caps a single cat-file --batch header line to prevent OOM on malformed streams.
	maxBatchHeaderBytes = 4096
	// MaxMyersEditDistance bounds Myers LCS edit distance before falling back to a single replace hunk.
	MaxMyersEditDistance = 2000
	// MaxMyersSegmentLines bounds total lines in a single Myers sub-segment before fallback.
	MaxMyersSegmentLines = 10000
	// longLineThreshold marks hunk descriptors containing lines longer than 1024 bytes.
	longLineThreshold = 1024
)

// BatchObject represents a single object read from git cat-file --batch or bounded disk I/O.
type BatchObject struct {
	OID       string
	Type      string
	Size      int64
	Data      []byte
	Missing   bool
	IsBinary  bool
	Oversized bool
}

// BatchObjectReader abstracts batched Git object reads for production and pure-memory unit tests.
type BatchObjectReader interface {
	ReadBatch(ctx context.Context, repoRoot string, oids []string) (map[string]BatchObject, error)
}

// HunkDescriptor describes one unified diff hunk for oversized single-file navigation (#44).
type HunkDescriptor struct {
	Index        int    `json:"index"`
	Header       string `json:"header"`
	OldStart     int    `json:"old_start"`
	OldLines     int    `json:"old_lines"`
	NewStart     int    `json:"new_start"`
	NewLines     int    `json:"new_lines"`
	DiffBytes    int    `json:"diff_bytes"`
	LongLineHint bool   `json:"long_line_hint,omitempty"`
}

// ChangedFile holds the deterministic diff payload and metadata for one changed P_our entry.
type ChangedFile struct {
	Path                string           `json:"path"`
	Module              string           `json:"module,omitempty"`
	Reason              string           `json:"reason,omitempty"`
	BaseMode            string           `json:"base_mode,omitempty"`
	BaseOID             string           `json:"base_oid,omitempty"`
	CandMode            string           `json:"cand_mode,omitempty"`
	CandOID             string           `json:"cand_oid,omitempty"`
	SubmoduleDirty      bool             `json:"submodule_dirty,omitempty"`
	IsBinary            bool             `json:"is_binary,omitempty"`
	OversizedSingleFile bool             `json:"oversized_single_file,omitempty"`
	DiffLines           int              `json:"diff_lines"`
	DiffBytes           int              `json:"diff_bytes"`
	AddedLines          int              `json:"added_lines"`
	DeletedLines        int              `json:"deleted_lines"`
	Diff                string           `json:"diff,omitempty"`
	IncrementalDiff     string           `json:"incremental_diff,omitempty"`
	HunkIndex           []HunkDescriptor `json:"hunk_index,omitempty"`
}

type execBatchObjectReader struct{}

func startBatchProcess(ctx context.Context, repoRoot string) (*exec.Cmd, io.WriteCloser, io.ReadCloser, *bytes.Buffer, error) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		return nil, nil, nil, nil, errcode.Wrap(errcode.ErrInternal, "locate git in PATH", err)
	}
	cmd := exec.CommandContext(ctx, gitBin, "--no-optional-locks", "cat-file", "--batch")
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, nil, errcode.Wrap(errcode.ErrInternal, "open cat-file stdin pipe", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return nil, nil, nil, nil, errcode.Wrap(errcode.ErrInternal, "open cat-file stdout pipe", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		_ = stdoutPipe.Close()
		return nil, nil, nil, nil, errcode.Wrap(errcode.ErrInternal, "start git cat-file --batch", err)
	}
	return cmd, stdinPipe, stdoutPipe, &stderr, nil
}

// streamBatchProcess runs the single-stage concurrent stdin writer + bounded 2 MiB
// streaming stdout parser against an already-started git cat-file --batch process.
func streamBatchProcess(
	cmd *exec.Cmd,
	stdinPipe io.WriteCloser,
	stdoutPipe io.ReadCloser,
	stderr *bytes.Buffer,
	unique []string,
) (map[string]BatchObject, error) {
	writeErrCh := make(chan error, 1)
	go func() {
		bw := bufio.NewWriterSize(stdinPipe, 32*1024)
		var wErr error
		for _, oid := range unique {
			if _, err := bw.WriteString(oid); err != nil {
				wErr = err
				break
			}
			if err := bw.WriteByte('\n'); err != nil {
				wErr = err
				break
			}
		}
		if wErr == nil {
			wErr = bw.Flush()
		}
		cErr := stdinPipe.Close()
		if wErr == nil {
			wErr = cErr
		}
		if wErr != nil && isBenignPipeClose(wErr) {
			wErr = nil
		}
		writeErrCh <- wErr
	}()

	abort := func(cause error) (map[string]BatchObject, error) {
		_ = stdinPipe.Close()
		_ = stdoutPipe.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-writeErrCh
		_ = cmd.Wait()
		if _, ok := errcode.CodeOf(cause); ok {
			return nil, cause
		}
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("stream git cat-file --batch (%s)", msg), cause)
		}
		return nil, errcode.Wrap(errcode.ErrInternal, "stream git cat-file --batch", cause)
	}

	objs, parseErr := parseBatchStream(stdoutPipe, unique)
	if parseErr != nil {
		return abort(parseErr)
	}

	writeErr := <-writeErrCh
	waitErr := cmd.Wait()
	if writeErr != nil {
		return nil, errcode.Wrap(errcode.ErrInternal, "write git cat-file --batch stdin", writeErr)
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, errcode.Wrap(errcode.ErrInternal, fmt.Sprintf("git cat-file --batch failed: %s", msg), waitErr)
		}
		return nil, errcode.Wrap(errcode.ErrInternal, "git cat-file --batch failed", waitErr)
	}
	return objs, nil
}

// ReadBatch executes a single git --no-optional-locks cat-file --batch process with
// concurrent stdin writer goroutine and streaming bounded stdout reader (2 MiB cap + drain).
func (execBatchObjectReader) ReadBatch(ctx context.Context, repoRoot string, oids []string) (map[string]BatchObject, error) {
	if len(oids) == 0 {
		return map[string]BatchObject{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, errcode.Wrap(errcode.ErrInternal, "git cat-file --batch canceled", err)
	}
	unique := sortedUniqueStrings(oids)
	cmd, stdinPipe, stdoutPipe, stderr, err := startBatchProcess(ctx, repoRoot)
	if err != nil {
		return nil, err
	}
	if ctx.Done() != nil {
		stop := context.AfterFunc(ctx, func() {
			_ = stdinPipe.Close()
			_ = stdoutPipe.Close()
		})
		defer stop()
	}
	objs, err := streamBatchProcess(cmd, stdinPipe, stdoutPipe, stderr, unique)
	if err != nil && ctx.Err() != nil {
		return nil, errcode.Wrap(errcode.ErrInternal, "git cat-file --batch canceled", ctx.Err())
	}
	return objs, err
}

// PrewarmedBatchReader overlaps only the startup of git cat-file --batch with independent
// Wave-2 work, keeping stdin completely idle until the final exact OID set is passed once
// to the shared single-stage streamBatchProcess reader.
type PrewarmedBatchReader struct {
	started    bool
	consumed   bool
	parentCtx  context.Context
	pCtx       context.Context
	cancel     context.CancelFunc
	cmd        *exec.Cmd
	stdinPipe  io.WriteCloser
	stdoutPipe io.ReadCloser
	stderr     *bytes.Buffer
}

// NewPrewarmedBatchReader creates a lazy PrewarmedBatchReader.
func NewPrewarmedBatchReader() *PrewarmedBatchReader {
	return &PrewarmedBatchReader{}
}

// Start spawns git --no-optional-locks cat-file --batch with an idle stdin pipe.
// Never sends any OIDs before ReadBatch receives the exact final OID set.
func (p *PrewarmedBatchReader) Start(ctx context.Context, repoRoot string) error {
	if p == nil || p.started || p.consumed {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pCtx, cancel := context.WithCancel(ctx)
	cmd, stdinPipe, stdoutPipe, stderr, err := startBatchProcess(pCtx, repoRoot)
	if err != nil {
		cancel()
		return err
	}
	p.started = true
	p.parentCtx = ctx
	p.pCtx = pCtx
	p.cancel = cancel
	p.cmd = cmd
	p.stdinPipe = stdinPipe
	p.stdoutPipe = stdoutPipe
	p.stderr = stderr
	return nil
}

// ReadBatch feeds the final exact OID set once to the prewarmed cat-file --batch process
// via the shared single-stage streamBatchProcess, or delegates to execBatchObjectReader
// when Start was not triggered.
func (p *PrewarmedBatchReader) ReadBatch(ctx context.Context, repoRoot string, oids []string) (map[string]BatchObject, error) {
	if p == nil || !p.started || p.consumed {
		return execBatchObjectReader{}.ReadBatch(ctx, repoRoot, oids)
	}
	p.consumed = true
	if cErr := firstCanceledErr(ctx, p.parentCtx); cErr != nil {
		p.teardown()
		return nil, errcode.Wrap(errcode.ErrInternal, "git cat-file --batch canceled", cErr)
	}
	if len(oids) == 0 {
		p.teardown()
		return map[string]BatchObject{}, nil
	}
	defer p.cancel()
	stopPipe := context.AfterFunc(p.pCtx, func() {
		_ = p.stdinPipe.Close()
		_ = p.stdoutPipe.Close()
	})
	defer stopPipe()
	if ctx != nil && ctx.Done() != nil && ctx != p.parentCtx {
		stopCtx := context.AfterFunc(ctx, p.cancel)
		defer stopCtx()
	}
	objs, err := streamBatchProcess(p.cmd, p.stdinPipe, p.stdoutPipe, p.stderr, sortedUniqueStrings(oids))
	if err != nil {
		if cErr := firstCanceledErr(ctx, p.parentCtx); cErr != nil {
			return nil, errcode.Wrap(errcode.ErrInternal, "git cat-file --batch canceled", cErr)
		}
	}
	return objs, err
}

// Close safely terminates and reaps an unconsumed prewarmed cat-file process (e.g. on hash-object error).
func (p *PrewarmedBatchReader) Close() {
	if p == nil || !p.started || p.consumed {
		return
	}
	p.consumed = true
	p.teardown()
}

func (p *PrewarmedBatchReader) teardown() {
	_ = p.stdinPipe.Close()
	_ = p.stdoutPipe.Close()
	if p.cancel != nil {
		p.cancel()
	}
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	if p.cmd != nil {
		_ = p.cmd.Wait()
	}
}

func firstCanceledErr(ctx, parent context.Context) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if parent != nil && parent.Err() != nil {
		return parent.Err()
	}
	return nil
}

func isBenignPipeClose(err error) bool {
	return errors.Is(err, io.ErrClosedPipe) || errors.Is(err, os.ErrClosed) || errors.Is(err, syscall.EPIPE)
}

// parseBatchStream parses the exact framing of git cat-file --batch from r with bounded memory.
func parseBatchStream(r io.Reader, oids []string) (map[string]BatchObject, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	out := make(map[string]BatchObject, len(oids))

	for _, reqOID := range oids {
		hdr, err := readBoundedLine(br, maxBatchHeaderBytes)
		if err != nil {
			return nil, fmt.Errorf("read batch header for %s: %w", reqOID, err)
		}
		fields := strings.Fields(hdr)
		if len(fields) == 2 && fields[1] == "missing" {
			out[reqOID] = BatchObject{OID: reqOID, Missing: true}
			continue
		}
		if len(fields) != 3 {
			return nil, fmt.Errorf("malformed cat-file header for %s: %q", reqOID, hdr)
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 {
			return nil, fmt.Errorf("invalid object size %q for %s", fields[2], reqOID)
		}

		obj := BatchObject{
			OID:  fields[0],
			Type: fields[1],
			Size: size,
		}
		if size <= MaxDiffFileBytes {
			buf := make([]byte, size)
			if _, err := io.ReadFull(br, buf); err != nil {
				return nil, fmt.Errorf("read object body for %s: %w", reqOID, err)
			}
			if err := consumeFrameLF(br, reqOID); err != nil {
				return nil, err
			}
			if isBinaryBytes(buf) {
				obj.IsBinary = true
				obj.Data = nil
			} else {
				obj.Data = buf
			}
		} else {
			sniffLen := int64(binarySniffBytes)
			sniff := make([]byte, sniffLen)
			if _, err := io.ReadFull(br, sniff); err != nil {
				return nil, fmt.Errorf("read oversized sniff for %s: %w", reqOID, err)
			}
			obj.IsBinary = isBinaryBytes(sniff)
			obj.Oversized = true
			if rem := size - sniffLen; rem > 0 {
				if _, err := io.CopyN(io.Discard, br, rem); err != nil {
					return nil, fmt.Errorf("drain oversized object %s: %w", reqOID, err)
				}
			}
			if err := consumeFrameLF(br, reqOID); err != nil {
				return nil, err
			}
		}
		out[reqOID] = obj
	}

	// Verify exact EOF after all requested frames.
	if b, err := br.ReadByte(); err != io.EOF {
		if err != nil {
			return nil, fmt.Errorf("verify batch EOF: %w", err)
		}
		return nil, fmt.Errorf("unexpected trailing byte %q after batch stream", b)
	}
	return out, nil
}

func readBoundedLine(br *bufio.Reader, limit int) (string, error) {
	var buf []byte
	for len(buf) < limit {
		frag, err := br.ReadSlice('\n')
		buf = append(buf, frag...)
		if err == nil {
			return strings.TrimSuffix(string(buf), "\n"), nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return "", err
		}
	}
	return "", fmt.Errorf("header line exceeds %d bytes", limit)
}

func consumeFrameLF(br *bufio.Reader, oid string) error {
	b, err := br.ReadByte()
	if err != nil {
		return fmt.Errorf("read frame terminator for %s: %w", oid, err)
	}
	if b != '\n' {
		return fmt.Errorf("expected '\\n' frame terminator for %s, got %q", oid, b)
	}
	return nil
}

func isBinaryBytes(data []byte) bool {
	n := len(data)
	if n > binarySniffBytes {
		n = binarySniffBytes
	}
	return bytes.IndexByte(data[:n], 0) >= 0
}

// readBoundedRegularFile reads a regular worktree or snapshot file capped at 2 MiB.
// It verifies Lstat and f.Stat regular-file mode to avoid blocking on FIFOs or following symlinks.
func readBoundedRegularFile(fullPath, expectedOID string) (BatchObject, error) {
	lst, err := os.Lstat(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return BatchObject{Missing: true}, nil
		}
		return BatchObject{}, errcode.Wrap(errcode.ErrInternal, "lstat file "+fullPath, err)
	}
	if !lst.Mode().IsRegular() {
		return BatchObject{Missing: true}, nil
	}
	f, err := os.Open(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return BatchObject{Missing: true}, nil
		}
		return BatchObject{}, errcode.Wrap(errcode.ErrInternal, "open file "+fullPath, err)
	}
	defer f.Close()

	fst, err := f.Stat()
	if err != nil {
		return BatchObject{}, errcode.Wrap(errcode.ErrInternal, "stat open file "+fullPath, err)
	}
	if !fst.Mode().IsRegular() {
		return BatchObject{Missing: true}, nil
	}

	if fst.Size() > MaxDiffFileBytes {
		sniff, err := io.ReadAll(io.LimitReader(f, binarySniffBytes))
		if err != nil {
			return BatchObject{}, errcode.Wrap(errcode.ErrInternal, "sniff oversized file "+fullPath, err)
		}
		return BatchObject{
			OID:       expectedOID,
			Type:      "blob",
			Size:      fst.Size(),
			IsBinary:  isBinaryBytes(sniff),
			Oversized: true,
		}, nil
	}

	data, err := io.ReadAll(io.LimitReader(f, MaxDiffFileBytes+1))
	if err != nil {
		return BatchObject{}, errcode.Wrap(errcode.ErrInternal, "read bounded file "+fullPath, err)
	}
	if len(data) > MaxDiffFileBytes {
		return BatchObject{
			OID:       expectedOID,
			Type:      "blob",
			Size:      int64(len(data)),
			IsBinary:  isBinaryBytes(data),
			Oversized: true,
		}, nil
	}
	if isBinaryBytes(data) {
		return BatchObject{
			OID:      expectedOID,
			Type:     "blob",
			Size:     int64(len(data)),
			IsBinary: true,
		}, nil
	}
	// Align CRLF working tree files with Git autocrlf normalized blob OID if applicable.
	if expectedOID != "" && bytes.Contains(data, []byte("\r\n")) {
		if gitBlobSHA1(data) != expectedOID {
			lf := bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
			if gitBlobSHA1(lf) == expectedOID {
				data = lf
			}
		}
	}
	return BatchObject{
		OID:  expectedOID,
		Type: "blob",
		Size: int64(len(data)),
		Data: data,
	}, nil
}

func gitBlobSHA1(data []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(data))
	_, _ = h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

func buildDiffs(
	ctx context.Context,
	reader BatchObjectReader,
	repoRoot string,
	cand Candidate,
	hTree, wTree gitprobe.TreeView,
	snapDir string,
	changed []classifiedEntry,
	ruleDeltas []RuleDelta,
	applicableRules []scope.TreeRef,
	prevSnap *ReviewedSnapshot,
) ([]ChangedFile, []ChangedFile, []ApplicableRule, []string, int, error) {
	prevMap := make(map[string]scope.CodeReviewEntry)
	if prevSnap != nil {
		for _, pe := range prevSnap.Entries {
			prevMap[pe.Path] = pe
		}
	}

	// Collect all OIDs that must be fetched from git cat-file --batch.
	batchOIDs := make([]string, 0, len(changed)*2+len(ruleDeltas)*2+len(applicableRules))
	snapObjs := make(map[string]BatchObject)
	isDirtyWorktree := func(path string) bool {
		if cand != CandidateWorktree {
			return false
		}
		hEntry, hOK := hTree.Get(path)
		wEntry, wOK := wTree.Get(path)
		return !wOK || !hOK || wEntry.OID != hEntry.OID
	}

	addOID := func(mode, oid string) {
		if oid == "" || mode == "160000" {
			return
		}
		batchOIDs = append(batchOIDs, oid)
	}

	for _, ch := range changed {
		e := ch.Entry
		addOID(e.BaseMode, e.BaseOID)
		if e.CandOID != "" && e.CandMode != "160000" && !isDirtyWorktree(e.Path) {
			addOID(e.CandMode, e.CandOID)
		}
		if pe, ok := prevMap[e.Path]; ok && canComputeIncremental(pe, e) {
			if cand == CandidateWorktree && snapDir != "" {
				if sobj, hit := readCRSnapshot(snapDir, pe.CandOID); hit {
					snapObjs[pe.CandOID] = sobj
					continue
				}
			}
			addOID(pe.CandMode, pe.CandOID)
		}
	}
	for _, rd := range ruleDeltas {
		addOID(rd.BaseMode, rd.BaseOID)
		if rd.CandOID != "" && rd.CandMode != "160000" && !isDirtyWorktree(rd.Path) {
			addOID(rd.CandMode, rd.CandOID)
		}
	}
	for _, ar := range applicableRules {
		if ar.OID != "" && ar.Mode != "160000" && !isDirtyWorktree(ar.Path) {
			addOID(ar.Mode, ar.OID)
		}
	}

	batchMap, err := reader.ReadBatch(ctx, repoRoot, batchOIDs)
	if err != nil {
		return nil, nil, nil, nil, 0, err
	}

	loadSide := func(path, mode, oid string, isCand bool, subDirty bool) (BatchObject, error) {
		if oid == "" {
			return BatchObject{Missing: true}, nil
		}
		if mode == "160000" {
			line := "Subproject commit " + oid
			if subDirty {
				line += "-dirty"
			}
			line += "\n"
			return BatchObject{OID: oid, Type: "commit", Size: int64(len(line)), Data: []byte(line)}, nil
		}
		if isCand && isDirtyWorktree(path) {
			fullPath := filepath.Join(repoRoot, filepath.FromSlash(path))
			if mode == "120000" {
				target, rErr := os.Readlink(fullPath)
				if rErr != nil {
					return BatchObject{Missing: true}, nil
				}
				return BatchObject{OID: oid, Type: "blob", Size: int64(len(target)), Data: []byte(target)}, nil
			}
			return readBoundedRegularFile(fullPath, oid)
		}
		if obj, ok := batchMap[oid]; ok {
			return obj, nil
		}
		return BatchObject{OID: oid, Missing: true}, nil
	}

	totalBytes := 0
	outChanged := make([]ChangedFile, 0, len(changed))
	for _, ch := range changed {
		e := ch.Entry
		baseObj, err := loadSide(e.Path, e.BaseMode, e.BaseOID, false, false)
		if err != nil {
			return nil, nil, nil, nil, 0, err
		}
		candObj, err := loadSide(e.Path, e.CandMode, e.CandOID, true, e.SubmoduleDirty)
		if err != nil {
			return nil, nil, nil, nil, 0, err
		}

		cf := buildChangedFile(e.Path, ch.Module, ch.Reason, e.BaseMode, e.BaseOID, e.CandMode, e.CandOID, e.SubmoduleDirty, baseObj, candObj)

		if pe, ok := prevMap[e.Path]; ok && canComputeIncremental(pe, e) && !cf.IsBinary && !cf.OversizedSingleFile {
			var prevObj BatchObject
			var hasPrev bool
			if sobj, hit := snapObjs[pe.CandOID]; hit {
				prevObj, hasPrev = sobj, true
			} else if bobj, hit := batchMap[pe.CandOID]; hit && !bobj.Missing {
				prevObj, hasPrev = bobj, true
			}
			if hasPrev && !prevObj.IsBinary && !prevObj.Oversized && !candObj.IsBinary && !candObj.Oversized {
				incDiff, _, _, _, _ := computeUnifiedDiff(e.Path, prevObj.Data, candObj.Data)
				cf.IncrementalDiff = incDiff
			}
		}

		totalBytes += cf.DiffBytes
		outChanged = append(outChanged, cf)
	}

	type checkedRuleCand struct {
		obj      BatchObject
		verified bool
	}
	checkedRules := make(map[string]checkedRuleCand, len(ruleDeltas)+len(applicableRules))
	var ruleWarnings []string
	loadVerifiedRuleCand := func(path, mode, oid string) (checkedRuleCand, error) {
		if oid == "" {
			return checkedRuleCand{obj: BatchObject{Missing: true}, verified: true}, nil
		}
		key := path + "\x00" + mode + "\x00" + oid
		if cached, ok := checkedRules[key]; ok {
			return cached, nil
		}
		obj, err := loadSide(path, mode, oid, true, false)
		if err != nil {
			return checkedRuleCand{}, err
		}
		res := checkedRuleCand{obj: obj, verified: true}
		if isDirtyWorktree(path) && mode != "160000" {
			if obj.Missing {
				res.verified = false
				ruleWarnings = append(ruleWarnings, fmt.Sprintf("review_rules entry %q became unreadable for oid %s; rerun mdf cr to refresh", path, oid))
			} else if !obj.IsBinary && !obj.Oversized && gitBlobSHA1(obj.Data) != oid {
				res.verified = false
				ruleWarnings = append(ruleWarnings, fmt.Sprintf("review_rules entry %q content changed or normalized differently from oid %s; rerun mdf cr to refresh (if this repeats, check Git attributes and normalized content)", path, oid))
			}
		}
		checkedRules[key] = res
		return res, nil
	}

	var outRules []ChangedFile
	for _, rd := range ruleDeltas {
		candRes, err := loadVerifiedRuleCand(rd.Path, rd.CandMode, rd.CandOID)
		if err != nil {
			return nil, nil, nil, nil, 0, err
		}
		if !candRes.verified {
			continue
		}
		baseObj, err := loadSide(rd.Path, rd.BaseMode, rd.BaseOID, false, false)
		if err != nil {
			return nil, nil, nil, nil, 0, err
		}
		outRules = append(outRules, buildChangedFile(rd.Path, "", "review_rules_changed", rd.BaseMode, rd.BaseOID, rd.CandMode, rd.CandOID, false, baseObj, candRes.obj))
	}

	var outApplicable []ApplicableRule
	if len(applicableRules) > 0 {
		outApplicable = make([]ApplicableRule, 0, len(applicableRules))
		for _, r := range applicableRules {
			candRes, err := loadVerifiedRuleCand(r.Path, r.Mode, r.OID)
			if err != nil {
				return nil, nil, nil, nil, 0, err
			}
			ar := ApplicableRule{
				Path:      r.Path,
				Mode:      r.Mode,
				OID:       r.OID,
				Source:    cand,
				IsBinary:  candRes.obj.IsBinary,
				Oversized: candRes.obj.Oversized,
			}
			if candRes.verified && !candRes.obj.Missing && !candRes.obj.IsBinary && !candRes.obj.Oversized {
				ar.Content = string(candRes.obj.Data)
			}
			outApplicable = append(outApplicable, ar)
		}
	}

	return outChanged, outRules, outApplicable, ruleWarnings, totalBytes, nil
}

func canComputeIncremental(prev, cur scope.CodeReviewEntry) bool {
	if prev.BaseOID != cur.BaseOID || prev.CandOID == "" || prev.CandOID == cur.CandOID {
		return false
	}
	isReg := func(m string) bool { return m == "100644" || m == "100755" }
	if isReg(prev.CandMode) && isReg(cur.CandMode) {
		return true
	}
	return prev.CandMode == "120000" && cur.CandMode == "120000"
}

func buildChangedFile(
	path, mod, reason, baseMode, baseOID, candMode, candOID string,
	subDirty bool,
	baseObj, candObj BatchObject,
) ChangedFile {
	cf := ChangedFile{
		Path:           path,
		Module:         mod,
		Reason:         reason,
		BaseMode:       baseMode,
		BaseOID:        baseOID,
		CandMode:       candMode,
		CandOID:        candOID,
		SubmoduleDirty: subDirty,
	}

	if baseObj.IsBinary || candObj.IsBinary {
		cf.IsBinary = true
		cf.Diff = fmt.Sprintf("Binary files a/%s and b/%s differ\n", path, path)
		cf.DiffLines = 1
		cf.DiffBytes = len(cf.Diff)
		return cf
	}

	if baseObj.Oversized || candObj.Oversized {
		cf.OversizedSingleFile = true
		maxSize := baseObj.Size
		if candObj.Size > maxSize {
			maxSize = candObj.Size
		}
		cf.DiffBytes = int(maxSize)
		cf.HunkIndex = []HunkDescriptor{{
			Index:     1,
			Header:    fmt.Sprintf("@@ file exceeds %d-byte bounded diff limit (size=%d) @@", MaxDiffFileBytes, maxSize),
			DiffBytes: int(maxSize),
		}}
		return cf
	}

	diffText, hunks, diffLines, added, deleted := computeUnifiedDiff(path, baseObj.Data, candObj.Data)
	cf.DiffLines = diffLines
	cf.DiffBytes = len(diffText)
	cf.AddedLines = added
	cf.DeletedLines = deleted
	cf.HunkIndex = hunks

	if diffLines > MaxGroupDiffLines || len(diffText) > MaxGroupDiffBytes {
		cf.OversizedSingleFile = true
		cf.Diff = ""
		return cf
	}
	cf.Diff = diffText
	return cf
}

type diffOpKind byte

const (
	opEqual diffOpKind = iota
	opDelete
	opInsert
)

type diffOp struct {
	kind diffOpKind
	text string
	oldN int
	newN int
}

func splitLinesPreserveEOF(data []byte) (lines []string, hasTrailingNL bool) {
	if len(data) == 0 {
		return nil, true
	}
	hasTrailingNL = data[len(data)-1] == '\n'
	s := string(data)
	if hasTrailingNL {
		s = s[:len(s)-1]
	}
	return strings.Split(s, "\n"), hasTrailingNL
}

func computeUnifiedDiff(path string, oldData, newData []byte) (diffText string, hunks []HunkDescriptor, diffLines, added, deleted int) {
	if bytes.Equal(oldData, newData) {
		return "", nil, 0, 0, 0
	}
	oldLines, oldNL := splitLinesPreserveEOF(oldData)
	newLines, newNL := splitLinesPreserveEOF(newData)

	ops := diffLineSlices(oldLines, newLines)

	// When only the trailing EOF newline changed on an otherwise identical final line,
	// turn that final opEqual into a standard delete+insert pair so hunk ranges,
	// added/deleted counts, and "\ No newline at end of file" markers match unified diff.
	if oldNL != newNL && len(oldLines) > 0 && len(newLines) > 0 && len(ops) > 0 {
		last := ops[len(ops)-1]
		if last.kind == opEqual && last.oldN == len(oldLines) && last.newN == len(newLines) {
			ops = append(ops[:len(ops)-1],
				diffOp{kind: opDelete, text: last.text, oldN: last.oldN},
				diffOp{kind: opInsert, text: last.text, newN: last.newN},
			)
		}
	}

	// Group into unified diff hunks with 3 lines of context.
	const ctxLines = 3
	type hunkRange struct{ start, end int }
	var ranges []hunkRange
	for i, op := range ops {
		if op.kind == opEqual {
			continue
		}
		lo := i - ctxLines
		if lo < 0 {
			lo = 0
		}
		hi := i + ctxLines + 1
		if hi > len(ops) {
			hi = len(ops)
		}
		if len(ranges) > 0 && lo <= ranges[len(ranges)-1].end {
			if hi > ranges[len(ranges)-1].end {
				ranges[len(ranges)-1].end = hi
			}
		} else {
			ranges = append(ranges, hunkRange{start: lo, end: hi})
		}
	}

	if len(ranges) == 0 {
		return "", nil, 0, 0, 0
	}

	var out strings.Builder
	oldHeader := "a/" + path
	if len(oldData) == 0 {
		oldHeader = "/dev/null"
	}
	newHeader := "b/" + path
	if len(newData) == 0 {
		newHeader = "/dev/null"
	}
	fmt.Fprintf(&out, "--- %s\n+++ %s\n", oldHeader, newHeader)

	hunks = make([]HunkDescriptor, 0, len(ranges))
	for idx, r := range ranges {
		oldStart, oldCount := 0, 0
		newStart, newCount := 0, 0
		for _, op := range ops[r.start:r.end] {
			switch op.kind {
			case opEqual:
				if oldCount == 0 {
					oldStart = op.oldN
				}
				if newCount == 0 {
					newStart = op.newN
				}
				oldCount++
				newCount++
			case opDelete:
				if oldCount == 0 {
					oldStart = op.oldN
				}
				oldCount++
			case opInsert:
				if newCount == 0 {
					newStart = op.newN
				}
				newCount++
			}
		}
		if oldCount == 0 {
			oldStart = firstOldBefore(ops, r.start)
		}
		if newCount == 0 {
			newStart = firstNewBefore(ops, r.start)
		}

		header := fmt.Sprintf("@@ -%d,%d +%d,%d @@", oldStart, oldCount, newStart, newCount)
		var hb strings.Builder
		hb.WriteString(header)
		hb.WriteByte('\n')
		diffLines++

		longLine := false
		for j := r.start; j < r.end; j++ {
			op := ops[j]
			if len(op.text) > longLineThreshold {
				longLine = true
			}
			switch op.kind {
			case opEqual:
				hb.WriteByte(' ')
				hb.WriteString(op.text)
				hb.WriteByte('\n')
				diffLines++
				if !oldNL && op.oldN == len(oldLines) && !newNL && op.newN == len(newLines) {
					hb.WriteString("\\ No newline at end of file\n")
					diffLines++
				}
			case opDelete:
				hb.WriteByte('-')
				hb.WriteString(op.text)
				hb.WriteByte('\n')
				diffLines++
				deleted++
				if !oldNL && op.oldN == len(oldLines) {
					hb.WriteString("\\ No newline at end of file\n")
					diffLines++
				}
			case opInsert:
				hb.WriteByte('+')
				hb.WriteString(op.text)
				hb.WriteByte('\n')
				diffLines++
				added++
				if !newNL && op.newN == len(newLines) {
					hb.WriteString("\\ No newline at end of file\n")
					diffLines++
				}
			}
		}
		hunkStr := hb.String()
		out.WriteString(hunkStr)
		hunks = append(hunks, HunkDescriptor{
			Index:        idx + 1,
			Header:       header,
			OldStart:     oldStart,
			OldLines:     oldCount,
			NewStart:     newStart,
			NewLines:     newCount,
			DiffBytes:    len(hunkStr),
			LongLineHint: longLine,
		})
	}
	return out.String(), hunks, diffLines, added, deleted
}

func firstOldBefore(ops []diffOp, idx int) int {
	for i := idx - 1; i >= 0; i-- {
		if ops[i].oldN > 0 {
			return ops[i].oldN
		}
	}
	return 0
}

func firstNewBefore(ops []diffOp, idx int) int {
	for i := idx - 1; i >= 0; i-- {
		if ops[i].newN > 0 {
			return ops[i].newN
		}
	}
	return 0
}

func diffLineSlices(a, b []string) []diffOp {
	var ops []diffOp
	// Strip common prefix.
	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		ops = append(ops, diffOp{kind: opEqual, text: a[prefix], oldN: prefix + 1, newN: prefix + 1})
		prefix++
	}
	// Strip common suffix.
	aEnd, bEnd := len(a), len(b)
	for aEnd > prefix && bEnd > prefix && a[aEnd-1] == b[bEnd-1] {
		aEnd--
		bEnd--
	}

	mid := diffAnchored(a[prefix:aEnd], b[prefix:bEnd], prefix+1, prefix+1)
	ops = append(ops, mid...)

	for i := 0; i < len(a)-aEnd; i++ {
		ops = append(ops, diffOp{kind: opEqual, text: a[aEnd+i], oldN: aEnd + i + 1, newN: bEnd + i + 1})
	}
	return ops
}

type anchorPair struct{ ai, bi int }

func diffAnchored(a, b []string, aOff, bOff int) []diffOp {
	if len(a) == 0 {
		out := make([]diffOp, len(b))
		for i, s := range b {
			out[i] = diffOp{kind: opInsert, text: s, newN: bOff + i}
		}
		return out
	}
	if len(b) == 0 {
		out := make([]diffOp, len(a))
		for i, s := range a {
			out[i] = diffOp{kind: opDelete, text: s, oldN: aOff + i}
		}
		return out
	}

	anchors := findUniqueAnchors(a, b)
	if len(anchors) == 0 {
		return myersBounded(a, b, aOff, bOff)
	}

	var out []diffOp
	curA, curB := 0, 0
	for _, anc := range anchors {
		if curA < anc.ai || curB < anc.bi {
			out = append(out, myersBounded(a[curA:anc.ai], b[curB:anc.bi], aOff+curA, bOff+curB)...)
		}
		out = append(out, diffOp{kind: opEqual, text: a[anc.ai], oldN: aOff + anc.ai, newN: bOff + anc.bi})
		curA = anc.ai + 1
		curB = anc.bi + 1
	}
	if curA < len(a) || curB < len(b) {
		out = append(out, myersBounded(a[curA:], b[curB:], aOff+curA, bOff+curB)...)
	}
	return out
}

func findUniqueAnchors(a, b []string) []anchorPair {
	countA := make(map[string]int, len(a))
	posA := make(map[string]int, len(a))
	for i, s := range a {
		countA[s]++
		posA[s] = i
	}
	countB := make(map[string]int, len(b))
	for _, s := range b {
		countB[s]++
	}
	var cands []anchorPair
	for j, s := range b {
		if countB[s] == 1 && countA[s] == 1 {
			cands = append(cands, anchorPair{ai: posA[s], bi: j})
		}
	}
	if len(cands) == 0 {
		return nil
	}
	// Patience LIS on ai (bi is already strictly increasing).
	tails := make([]int, 0, len(cands))
	tailIdx := make([]int, 0, len(cands))
	prev := make([]int, len(cands))
	for i, c := range cands {
		prev[i] = -1
		pos := sort.SearchInts(tails, c.ai)
		if pos > 0 {
			prev[i] = tailIdx[pos-1]
		}
		if pos == len(tails) {
			tails = append(tails, c.ai)
			tailIdx = append(tailIdx, i)
		} else {
			tails[pos] = c.ai
			tailIdx[pos] = i
		}
	}
	lis := make([]anchorPair, len(tails))
	k := tailIdx[len(tailIdx)-1]
	for i := len(lis) - 1; i >= 0; i-- {
		lis[i] = cands[k]
		k = prev[k]
	}
	return lis
}

func fallbackReplaceOps(a, b []string, aOff, bOff int) []diffOp {
	out := make([]diffOp, 0, len(a)+len(b))
	for i, s := range a {
		out = append(out, diffOp{kind: opDelete, text: s, oldN: aOff + i})
	}
	for i, s := range b {
		out = append(out, diffOp{kind: opInsert, text: s, newN: bOff + i})
	}
	return out
}

// myersBounded runs Myers O((N+M)D) SES capped at MaxMyersEditDistance and MaxMyersSegmentLines.
// Exceeding either bound deterministically falls back to a single replace block.
func myersBounded(a, b []string, aOff, bOff int) []diffOp {
	n, m := len(a), len(b)
	if n == 0 || m == 0 {
		return fallbackReplaceOps(a, b, aOff, bOff)
	}
	if n+m > MaxMyersSegmentLines {
		return fallbackReplaceOps(a, b, aOff, bOff)
	}
	maxD := n + m
	if maxD > MaxMyersEditDistance {
		maxD = MaxMyersEditDistance
	}

	offset := maxD
	v := make([]int, 2*maxD+1)
	trace := make([][]int, 0, minInt(maxD+1, 64))

	foundD := -1
	for d := 0; d <= maxD; d++ {
		snap := make([]int, 2*d+1)
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				x = v[offset+k+1]
			} else {
				x = v[offset+k-1] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[offset+k] = x
			snap[k+d] = x
			if x >= n && y >= m {
				foundD = d
				break
			}
		}
		trace = append(trace, snap)
		if foundD >= 0 {
			break
		}
	}
	if foundD < 0 {
		return fallbackReplaceOps(a, b, aOff, bOff)
	}

	// Backtrack from (n, m) to (0, 0).
	var rev []diffOp
	x, y := n, m
	for d := foundD; d > 0; d-- {
		prev := trace[d-1]
		k := x - y
		var prevK int
		if k == -d || (k != d && prev[k-1+(d-1)] < prev[k+1+(d-1)]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := prev[prevK+(d-1)]
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			x--
			y--
			rev = append(rev, diffOp{kind: opEqual, text: a[x], oldN: aOff + x, newN: bOff + y})
		}
		if x == prevX {
			y--
			rev = append(rev, diffOp{kind: opInsert, text: b[y], newN: bOff + y})
		} else {
			x--
			rev = append(rev, diffOp{kind: opDelete, text: a[x], oldN: aOff + x})
		}
	}
	for x > 0 && y > 0 {
		x--
		y--
		rev = append(rev, diffOp{kind: opEqual, text: a[x], oldN: aOff + x, newN: bOff + y})
	}
	// Reverse in place.
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
