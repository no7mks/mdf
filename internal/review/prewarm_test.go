package review_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/review"
	"github.com/no7mks/mdf/internal/testutil"
)

func initPrewarmSmallGitRepo(t *testing.T) (dir, smallOID string) {
	t.Helper()
	dir = t.TempDir()
	runGit(t, dir, "init", "-b", "v4")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test")

	if err := os.WriteFile(filepath.Join(dir, "small.txt"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "small.txt")
	runGit(t, dir, "commit", "-m", "init")

	smallOID = strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD:small.txt"))
	return dir, smallOID
}

func initPrewarmOversizedGitRepo(t *testing.T) (dir, smallOID, bigTextOID, bigBinOID string) {
	t.Helper()
	dir, smallOID = initPrewarmSmallGitRepo(t)
	bigText := bytes.Repeat([]byte("line-of-text-0123456789abcdef\n"), (review.MaxDiffFileBytes/30)+200)
	if len(bigText) <= review.MaxDiffFileBytes {
		t.Fatalf("expected bigText > 2MiB, got %d", len(bigText))
	}
	if err := os.WriteFile(filepath.Join(dir, "oversized.txt"), bigText, 0o644); err != nil {
		t.Fatal(err)
	}
	bigBin := make([]byte, review.MaxDiffFileBytes+4096)
	bigBin[16] = 0
	for i := 17; i < len(bigBin); i++ {
		bigBin[i] = 'x'
	}
	if err := os.WriteFile(filepath.Join(dir, "oversized.bin"), bigBin, 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "oversized.txt", "oversized.bin")
	runGit(t, dir, "commit", "-m", "add oversized blobs")

	bigTextOID = strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD:oversized.txt"))
	bigBinOID = strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD:oversized.bin"))
	return dir, smallOID, bigTextOID, bigBinOID
}

func TestPrewarmedBatchReader_OversizedAndNormal(t *testing.T) {
	t.Parallel()
	dir, smallOID, bigTextOID, bigBinOID := initPrewarmOversizedGitRepo(t)
	ctx := context.Background()

	r := review.NewPrewarmedBatchReader()
	defer r.Close()
	if err := r.Start(ctx, dir); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	// Second Start must be an idempotent no-op.
	if err := r.Start(ctx, dir); err != nil {
		t.Fatalf("idempotent Start failed: %v", err)
	}

	missingOID := strings.Repeat("a", 40)
	objs, err := r.ReadBatch(ctx, dir, []string{smallOID, bigTextOID, bigBinOID, missingOID, smallOID})
	if err != nil {
		t.Fatalf("ReadBatch failed: %v", err)
	}
	if s := objs[smallOID]; s.Missing || s.Oversized || s.IsBinary || string(s.Data) != "hello world\n" {
		t.Fatalf("unexpected small object: %+v", s)
	}
	if b := objs[bigTextOID]; b.Missing || !b.Oversized || b.IsBinary || len(b.Data) != 0 || b.Size <= review.MaxDiffFileBytes {
		t.Fatalf("expected bounded 2 MiB oversized text drain, got: %+v", b)
	}
	if b := objs[bigBinOID]; b.Missing || !b.Oversized || !b.IsBinary || len(b.Data) != 0 || b.Size <= review.MaxDiffFileBytes {
		t.Fatalf("expected bounded 2 MiB oversized binary drain, got: %+v", b)
	}
	if m := objs[missingOID]; !m.Missing {
		t.Fatalf("expected missing object, got: %+v", m)
	}

	// Second ReadBatch on an already-consumed reader falls back cleanly to execBatchObjectReader.
	objs2, err := r.ReadBatch(ctx, dir, []string{smallOID})
	if err != nil || string(objs2[smallOID].Data) != "hello world\n" {
		t.Fatalf("post-consumed fallback ReadBatch failed: objs=%+v err=%v", objs2, err)
	}
}

func TestPrewarmedBatchReader_UnconsumedCloseAndNilFallback(t *testing.T) {
	t.Parallel()
	dir, smallOID := initPrewarmSmallGitRepo(t)

	// Nil / unstarted Close and fallback ReadBatch.
	var nilReader *review.PrewarmedBatchReader
	nilReader.Close()
	if err := nilReader.Start(context.Background(), dir); err != nil {
		t.Fatalf("nil Start returned error: %v", err)
	}
	if objs, err := nilReader.ReadBatch(context.Background(), dir, []string{smallOID}); err != nil || string(objs[smallOID].Data) != "hello world\n" {
		t.Fatalf("nil ReadBatch fallback failed: objs=%+v err=%v", objs, err)
	}

	unstarted := review.NewPrewarmedBatchReader()
	unstarted.Close()
	if objs, err := unstarted.ReadBatch(context.Background(), dir, []string{smallOID}); err != nil || string(objs[smallOID].Data) != "hello world\n" {
		t.Fatalf("unstarted ReadBatch fallback failed: objs=%+v err=%v", objs, err)
	}

	// Started and never consumed: Close must reap promptly and be idempotent.
	r := review.NewPrewarmedBatchReader()
	if err := r.Start(nil, dir); err != nil {
		t.Fatalf("Start(nil) failed: %v", err)
	}
	done := make(chan struct{})
	go func() {
		r.Close()
		r.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Close() hung waiting to reap unconsumed prewarmed process")
	}
}

func TestPrewarmedBatchReader_EarlyErrorLargeStdinNoDeadlock(t *testing.T) {
	dir := t.TempDir()

	// Fake git shim that emits a malformed cat-file header and exits immediately
	// without draining >64KiB stdin, testing full pipe-close + Kill + Wait reclamation.
	fakeBinDir := t.TempDir()
	fakeGit := filepath.Join(fakeBinDir, "git")
	script := "#!/bin/sh\nprintf 'malformed-header-line\\n'\nprintf 'simulated fatal error\\n' >&2\nexit 128\n"
	if err := os.WriteFile(fakeGit, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	r := review.NewPrewarmedBatchReader()
	defer r.Close()
	if err := r.Start(context.Background(), dir); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// 4000 unique OIDs (~164 KiB > 64 KiB pipe buffer).
	oids := make([]string, 4000)
	for i := range oids {
		oids[i] = fmt.Sprintf("%040x", i+1)
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := r.ReadBatch(context.Background(), dir, oids)
		errCh <- err
	}()

	select {
	case err := <-errCh:
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
		if !strings.Contains(err.Error(), "simulated fatal error") {
			t.Fatalf("expected stderr summary preserved in error, got: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ReadBatch deadlocked on early error with >64KiB stdin")
	}

	// Sub-case: valid batch frame followed by non-zero git exit code (waitErr path).
	scriptExit := "#!/bin/sh\nread line\nprintf '%s missing\\n' \"$line\"\nprintf 'late exit failure\\n' >&2\nexit 128\n"
	if err := os.WriteFile(fakeGit, []byte(scriptExit), 0o755); err != nil {
		t.Fatal(err)
	}
	r2 := review.NewPrewarmedBatchReader()
	defer r2.Close()
	if err := r2.Start(context.Background(), dir); err != nil {
		t.Fatalf("Start r2 failed: %v", err)
	}
	_, err := r2.ReadBatch(context.Background(), dir, []string{strings.Repeat("b", 40)})
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
	if !strings.Contains(err.Error(), "late exit failure") {
		t.Fatalf("expected waitErr stderr preserved, got: %v", err)
	}
}

func TestPrewarmedBatchReader_ContextCancellationPreservesCtxErr(t *testing.T) {
	dir, smallOID := initPrewarmSmallGitRepo(t)

	// Case 1: Pre-cancelled ctx passed to ReadBatch.
	r1 := review.NewPrewarmedBatchReader()
	defer r1.Close()
	if err := r1.Start(context.Background(), dir); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	cctx1, cancel1 := context.WithCancel(context.Background())
	cancel1()
	_, err := r1.ReadBatch(cctx1, dir, []string{smallOID})
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected errors.Is(err, context.Canceled), got: %v", err)
	}

	// Case 2: Pre-cancelled ctx passed to fallback unstarted reader.
	rUnstarted := review.NewPrewarmedBatchReader()
	_, err = rUnstarted.ReadBatch(cctx1, dir, []string{smallOID})
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected fallback pre-cancel to preserve context.Canceled, got: %v", err)
	}

	// Stalling fake git for in-flight cancellation cases.
	fakeBinDir := t.TempDir()
	fakeGit := filepath.Join(fakeBinDir, "git")
	script := "#!/bin/sh\nexec sleep 30\n"
	if err := os.WriteFile(fakeGit, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Case 3: ReadBatch child ctx times out while cat-file is stalled -> preserves context.DeadlineExceeded.
	r2 := review.NewPrewarmedBatchReader()
	defer r2.Close()
	if err := r2.Start(context.Background(), dir); err != nil {
		t.Fatalf("Start r2 failed: %v", err)
	}
	cctx2, cancel2 := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel2()
	errCh2 := make(chan error, 1)
	go func() {
		_, err := r2.ReadBatch(cctx2, dir, []string{smallOID})
		errCh2 <- err
	}()
	select {
	case err := <-errCh2:
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected errors.Is(err, context.DeadlineExceeded), got: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ReadBatch did not abort promptly on child ctx timeout")
	}

	// Case 4: Parent Start ctx cancels while ReadBatch(context.Background()) is stalled -> preserves context.Canceled.
	parentCtx, parentCancel := context.WithCancel(context.Background())
	r3 := review.NewPrewarmedBatchReader()
	defer r3.Close()
	if err := r3.Start(parentCtx, dir); err != nil {
		t.Fatalf("Start r3 failed: %v", err)
	}
	errCh3 := make(chan error, 1)
	go func() {
		_, err := r3.ReadBatch(context.Background(), dir, []string{smallOID})
		errCh3 <- err
	}()
	time.AfterFunc(120*time.Millisecond, parentCancel)
	select {
	case err := <-errCh3:
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected parent ctx cancellation to preserve context.Canceled, got: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ReadBatch did not abort promptly on parent ctx cancellation")
	}

	// Case 5: Unstarted fallback execBatchObjectReader in-flight timeout -> preserves context.DeadlineExceeded.
	r4 := review.NewPrewarmedBatchReader()
	cctx4, cancel4 := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel4()
	errCh4 := make(chan error, 1)
	go func() {
		_, err := r4.ReadBatch(cctx4, dir, []string{smallOID})
		errCh4 <- err
	}()
	select {
	case err := <-errCh4:
		testutil.AssertErrCode(t, err, errcode.ErrInternal)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected fallback in-flight cancel to preserve context.DeadlineExceeded, got: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("fallback ReadBatch did not abort promptly on ctx timeout")
	}
}

func TestPrewarmedBatchReader_EmptyOIDsAndStartFailure(t *testing.T) {
	dir, _ := initPrewarmSmallGitRepo(t)

	// Empty OIDs short-circuits and tears down prewarmed process cleanly.
	r := review.NewPrewarmedBatchReader()
	defer r.Close()
	if err := r.Start(context.Background(), dir); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	objs, err := r.ReadBatch(context.Background(), dir, nil)
	if err != nil || len(objs) != 0 {
		t.Fatalf("ReadBatch(nil) = (%v, %v), want empty nil err", objs, err)
	}

	// Start against nonexistent repo dir fails cleanly without leaking pipes.
	rBadDir := review.NewPrewarmedBatchReader()
	defer rBadDir.Close()
	err = rBadDir.Start(context.Background(), filepath.Join(dir, "does-not-exist"))
	testutil.AssertErrCode(t, err, errcode.ErrInternal)

	// Start with missing git in PATH fails cleanly with ErrInternal.
	t.Setenv("PATH", t.TempDir())
	rNoGit := review.NewPrewarmedBatchReader()
	defer rNoGit.Close()
	err = rNoGit.Start(context.Background(), dir)
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
}

func TestLoadReviewStateReadOnlyAndPreloadedState(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runGit(t, dir, "init", "-b", "v4")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test")
	writeFile(t, dir, ".mdf/config.yaml", "trunk: v4\nmerge_mode: pr\nsource_roots:\n  - pkg\nmodules:\n  m0:\n    path: pkg/m0\n")
	writeFile(t, dir, "pkg/m0/a.go", "package m0\nfunc A() int { return 1 }\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")
	runGit(t, dir, "checkout", "-b", "feat/preloaded")
	writeFile(t, dir, "pkg/m0/a.go", "package m0\nfunc A() int { return 2 }\n")
	runGit(t, dir, "add", "pkg/m0/a.go")
	runGit(t, dir, "commit", "-m", "change")

	opts := probeAndOpts(t, dir, "feat-preloaded", review.CandidateWorktree)

	// Fresh state loaded once via LoadReviewStateReadOnly.
	loaded := review.LoadReviewStateReadOnly(opts.Repo.CommonDir, opts.DeliverySlug)
	if loaded.Err != nil || loaded.State.LastReviewed != nil || len(loaded.Warnings) != 0 {
		t.Fatalf("unexpected fresh loaded state: %+v", loaded)
	}

	// Pass preloaded state with synthetic warning to prove review.Run reuses PreloadedState without double-reading.
	loaded.Warnings = []string{"preloaded-sentinel-warning"}
	opts.PreloadedState = &loaded
	rep, _, err := review.Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("review.Run with PreloadedState failed: %v", err)
	}
	foundSentinel := false
	for _, w := range rep.Warnings {
		if w == "preloaded-sentinel-warning" {
			foundSentinel = true
			break
		}
	}
	if !foundSentinel {
		t.Fatalf("expected review.Run to reuse PreloadedState warnings, got %v", rep.Warnings)
	}

	// Preloaded error propagates verbatim without re-reading.
	injectedErr := errcode.New(errcode.ErrInternal, "injected preload error")
	opts.PreloadedState = &review.LoadedReviewState{Err: injectedErr}
	_, _, err = review.Run(context.Background(), opts)
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
	if !errors.Is(err, injectedErr) {
		t.Fatalf("expected injected preload error, got: %v", err)
	}
}
