package store_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/store"
	"github.com/no7mks/mdf/internal/testutil"
)

func compactJSON(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		t.Fatalf("json.Compact(%q) failed: %v", string(raw), err)
	}
	return buf.String()
}

func TestStoreReadOnlyZeroSideEffectsAndRecovery(t *testing.T) {
	commonDir := t.TempDir()
	before := testutil.SnapshotDir(t, commonDir)

	// Open, StatSlug, ReadSection on non-existent store must not create mdf/ dir.
	exists, p, err := store.StatSlug(commonDir, "step-1")
	if err != nil || exists || !strings.HasSuffix(p, filepath.Join("mdf", "deliveries", "step-1.json")) {
		t.Fatalf("StatSlug = (%v, %q, %v), want (false, .../step-1.json, nil)", exists, p, err)
	}
	st, err := store.Open(commonDir, "step-1")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	if st.Path() != p {
		t.Fatalf("Path() = %q, want %q", st.Path(), p)
	}
	raw, secExists, corrupted, err := st.ReadSection("verify")
	if err != nil || secExists || corrupted || raw != nil {
		t.Fatalf("ReadSection(missing) = (%v, %v, %v, %v)", raw, secExists, corrupted, err)
	}
	testutil.AssertRepoUnchanged(t, commonDir, before)

	// Write section, read back, delete section.
	rebuilt, err := st.UpdateSection("verify", func(existing json.RawMessage, existed bool) (json.RawMessage, error) {
		if existed || existing != nil {
			t.Errorf("expected non-existent section on first write")
		}
		return json.RawMessage(`{"pass":true}`), nil
	})
	if err != nil || rebuilt {
		t.Fatalf("UpdateSection(create) = (%v, %v)", rebuilt, err)
	}
	exists, _, err = store.StatSlug(commonDir, "step-1")
	if err != nil || !exists {
		t.Fatalf("StatSlug after write = (%v, %v)", exists, err)
	}
	raw, secExists, corrupted, err = st.ReadSection("verify")
	if err != nil || !secExists || corrupted || compactJSON(t, raw) != `{"pass":true}` {
		t.Fatalf("ReadSection(verify) = (%s, %v, %v, %v)", raw, secExists, corrupted, err)
	}

	// Delete section via nil return.
	if _, err := st.UpdateSection("verify", func(json.RawMessage, bool) (json.RawMessage, error) {
		return nil, nil
	}); err != nil {
		t.Fatalf("UpdateSection(delete) failed: %v", err)
	}
	_, secExists, corrupted, err = st.ReadSection("verify")
	if err != nil || secExists || corrupted {
		t.Fatalf("ReadSection after delete = (%v, %v, %v)", secExists, corrupted, err)
	}
}

func TestStoreCorruptedJSONRebuildsSafely(t *testing.T) {
	commonDir := t.TempDir()
	st, err := store.Open(commonDir, "corrupt-slug")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(st.Path()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.Path(), []byte("{broken json"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, exists, corrupted, err := st.ReadSection("review")
	if err != nil || exists || !corrupted {
		t.Fatalf("ReadSection(corrupted) = (%v, %v, %v), want (false, true, nil)", exists, corrupted, err)
	}

	rebuilt, err := st.UpdateSection("review", func(existing json.RawMessage, existed bool) (json.RawMessage, error) {
		if existed {
			t.Errorf("expected fresh rebuild state, got existed=true")
		}
		return json.RawMessage(`{"round":1}`), nil
	})
	if err != nil || !rebuilt {
		t.Fatalf("UpdateSection(rebuild) = (%v, %v), want (true, nil)", rebuilt, err)
	}
	raw, exists, corrupted, err := st.ReadSection("review")
	if err != nil || !exists || corrupted || compactJSON(t, raw) != `{"round":1}` {
		t.Fatalf("ReadSection(after rebuild) = (%s, %v, %v, %v)", raw, exists, corrupted, err)
	}

	// S3: On corrupted file, failed callback / invalid JSON / write error must return rebuilt=false.
	if err := os.WriteFile(st.Path(), []byte("{broken again"), 0o644); err != nil {
		t.Fatal(err)
	}
	if reb, cbErr := st.UpdateSection("review", func(json.RawMessage, bool) (json.RawMessage, error) {
		return nil, errors.New("abort")
	}); reb || cbErr == nil {
		t.Fatalf("expected rebuilt=false on callback error, got (%v, %v)", reb, cbErr)
	}
	if reb, invErr := st.UpdateSection("review", func(json.RawMessage, bool) (json.RawMessage, error) {
		return json.RawMessage(`{bad`), nil
	}); reb || invErr == nil {
		t.Fatalf("expected rebuilt=false on invalid JSON, got (%v, %v)", reb, invErr)
	}
}

func TestStoreSymlinkAliasConcurrencyAndMkdirError(t *testing.T) {
	// S3: Symlink path alias must resolve to the same mutex and serialize concurrent increments.
	realDir := t.TempDir()
	linkDir := filepath.Join(t.TempDir(), "common-link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	sReal, err := store.Open(realDir, "alias-slug")
	if err != nil {
		t.Fatal(err)
	}
	sLink, err := store.Open(linkDir, "alias-slug")
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 40)
	for i := 0; i < 20; i++ {
		wg.Add(2)
		inc := func(s *store.Store) {
			defer wg.Done()
			_, uErr := s.UpdateSection("n", func(existing json.RawMessage, existed bool) (json.RawMessage, error) {
				var v int
				if existed {
					if err := json.Unmarshal(existing, &v); err != nil {
						return nil, err
					}
				}
				return json.Marshal(v + 1)
			})
			if uErr != nil {
				errCh <- uErr
			}
		}
		go inc(sReal)
		go inc(sLink)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("symlink concurrent error: %v", e)
	}
	raw, ok, cor, err := sReal.ReadSection("n")
	if err != nil || !ok || cor || compactJSON(t, raw) != "40" {
		t.Fatalf("symlink alias counter = (%s, ok=%v, cor=%v, err=%v), want 40", raw, ok, cor, err)
	}

	// Non-directory "mdf" file causes StatSlug and UpdateSection MkdirAll to return ERR_INTERNAL.
	blocked := t.TempDir()
	if err := os.WriteFile(filepath.Join(blocked, "mdf"), []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err = store.StatSlug(blocked, "x")
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
	sBlocked, err := store.Open(blocked, "x")
	if err != nil {
		t.Fatal(err)
	}
	_, err = sBlocked.UpdateSection("v", func(json.RawMessage, bool) (json.RawMessage, error) {
		return json.RawMessage(`{"ok":true}`), nil
	})
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
}

func TestStoreNegativePairedAndNoSideEffects(t *testing.T) {
	commonDir := t.TempDir()
	before := testutil.SnapshotDir(t, commonDir)

	// N-S7: Path traversal and invalid slugs/sections return ERR_INVALID_USAGE with zero side effects.
	for _, badSlug := range []string{"", ".", "..", "../escape", "a/b", "bad slug", "a\\b"} {
		_, err := store.Open(commonDir, badSlug)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		_, _, err = store.StatSlug(commonDir, badSlug)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}
	_, err := store.Open("", "step-1")
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

	st, err := store.Open(commonDir, "step-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, badSec := range []string{"", " lead", "bad sec", "x\ny"} {
		_, _, _, err := st.ReadSection(badSec)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
		_, err = st.UpdateSection(badSec, func(json.RawMessage, bool) (json.RawMessage, error) { return nil, nil })
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}
	_, err = st.UpdateSection("verify", nil)
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

	_, err = st.UpdateSection("verify", func(json.RawMessage, bool) (json.RawMessage, error) {
		return json.RawMessage(`{invalid`), nil
	})
	testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)

	cbErr := errors.New("abort update")
	_, err = st.UpdateSection("verify", func(json.RawMessage, bool) (json.RawMessage, error) {
		return nil, cbErr
	})
	if !errors.Is(err, cbErr) {
		t.Fatalf("expected callback error propagation, got %v", err)
	}

	testutil.AssertRepoUnchanged(t, commonDir, before)

	// Read-only parent directory failure (ERR_INTERNAL) leaves no stray files.
	roBase := t.TempDir()
	deliveriesDir := filepath.Join(roBase, "mdf", "deliveries")
	if err := os.MkdirAll(deliveriesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(deliveriesDir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(deliveriesDir, 0o755) }()

	roStore, err := store.Open(roBase, "ro-test")
	if err != nil {
		t.Fatal(err)
	}
	_, err = roStore.UpdateSection("verify", func(json.RawMessage, bool) (json.RawMessage, error) {
		return json.RawMessage(`{"ok":true}`), nil
	})
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
	entries, _ := os.ReadDir(deliveriesDir)
	if len(entries) != 0 {
		t.Fatalf("expected 0 stray temp files in read-only dir, got %d", len(entries))
	}

	// Paired recovery: valid write to writable store succeeds immediately.
	if _, err := st.UpdateSection("verify", func(json.RawMessage, bool) (json.RawMessage, error) {
		return json.RawMessage(`{"recovered":true}`), nil
	}); err != nil {
		t.Fatalf("recovery write failed: %v", err)
	}
	raw, ok, _, err := st.ReadSection("verify")
	if err != nil || !ok || compactJSON(t, raw) != `{"recovered":true}` {
		t.Fatalf("recovery read = (%s, %v, %v)", raw, ok, err)
	}

	// Target JSON path being a directory fails with ERR_INTERNAL on StatSlug, ReadSection, and UpdateSection.
	dirCollision := t.TempDir()
	dirAsFile := filepath.Join(dirCollision, "mdf", "deliveries", "dir-slug.json")
	if err := os.MkdirAll(dirAsFile, 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, err = store.StatSlug(dirCollision, "dir-slug")
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
	stDir, err := store.Open(dirCollision, "dir-slug")
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, err = stDir.ReadSection("verify")
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
	_, err = stDir.UpdateSection("verify", func(json.RawMessage, bool) (json.RawMessage, error) {
		return json.RawMessage(`{"x":1}`), nil
	})
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
}

func TestStoreConcurrentSectionWritesRace(t *testing.T) {
	commonDir := t.TempDir()
	shared, err := store.Open(commonDir, "concurrent-1")
	if err != nil {
		t.Fatal(err)
	}

	const (
		independentWorkers = 24
		counterWorkers     = 12
		counterIncrements  = 5
	)

	var wg sync.WaitGroup
	errCh := make(chan error, independentWorkers+counterWorkers*counterIncrements)

	// 24 workers each writing an independent named section via both shared & freshly opened instances.
	for i := 0; i < independentWorkers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			s := shared
			if id%2 == 1 {
				var openErr error
				s, openErr = store.Open(commonDir, "concurrent-1")
				if openErr != nil {
					errCh <- openErr
					return
				}
			}
			sec := fmt.Sprintf("sec_%02d", id)
			_, uErr := s.UpdateSection(sec, func(json.RawMessage, bool) (json.RawMessage, error) {
				return json.RawMessage(fmt.Sprintf(`{"id":%d}`, id)), nil
			})
			if uErr != nil {
				errCh <- uErr
			}
		}(i)
	}

	// 12 workers concurrently incrementing the same "counter" section 5 times each (= 60 total).
	for i := 0; i < counterWorkers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			s, openErr := store.Open(commonDir, "concurrent-1")
			if openErr != nil {
				errCh <- openErr
				return
			}
			for j := 0; j < counterIncrements; j++ {
				_, uErr := s.UpdateSection("counter", func(existing json.RawMessage, existed bool) (json.RawMessage, error) {
					var obj struct {
						N int `json:"n"`
					}
					if existed {
						if err := json.Unmarshal(existing, &obj); err != nil {
							return nil, err
						}
					}
					obj.N++
					return json.Marshal(obj)
				})
				if uErr != nil {
					errCh <- uErr
					return
				}
			}
		}(i)
	}

	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrent store error: %v", e)
	}

	// Verify all 24 independent sections and exact counter == 60 with zero lost updates.
	for i := 0; i < independentWorkers; i++ {
		sec := fmt.Sprintf("sec_%02d", i)
		raw, ok, cor, err := shared.ReadSection(sec)
		want := fmt.Sprintf(`{"id":%d}`, i)
		if err != nil || !ok || cor || compactJSON(t, raw) != want {
			t.Errorf("section %s = (%s, ok=%v, cor=%v, err=%v), want %s", sec, raw, ok, cor, err, want)
		}
	}
	rawCnt, ok, cor, err := shared.ReadSection("counter")
	if err != nil || !ok || cor {
		t.Fatalf("ReadSection(counter) = (%s, %v, %v, %v)", rawCnt, ok, cor, err)
	}
	var cnt struct {
		N int `json:"n"`
	}
	if err := json.Unmarshal(rawCnt, &cnt); err != nil || cnt.N != counterWorkers*counterIncrements {
		t.Fatalf("counter = %+v (err=%v), want %d", cnt, err, counterWorkers*counterIncrements)
	}

	// Verify zero leftover .tmp-* or .lock files.
	entries, err := os.ReadDir(filepath.Dir(shared.Path()))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "concurrent-1.json" {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("unexpected files in deliveries dir (want only concurrent-1.json): %v", names)
	}
}
