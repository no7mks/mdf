package store_test

import (
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/store"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestBranchAndDetachedStateKeys(t *testing.T) {
	kSlash, err := store.BranchStateKey("feat/a")
	if err != nil {
		t.Fatal(err)
	}
	kDash, err := store.BranchStateKey("feat-a")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(kSlash, "-b-") || len(kSlash) != 3+64 {
		t.Fatalf("unexpected BranchStateKey format: %q (len=%d)", kSlash, len(kSlash))
	}
	if kSlash == kDash {
		t.Fatalf("feat/a and feat-a MUST produce distinct state keys, both=%q", kSlash)
	}
	if err := store.ValidateSlug(kSlash); err != nil {
		t.Fatalf("BranchStateKey must pass ValidateSlug: %v", err)
	}

	// ~240-byte ASCII branch & Unicode branch produce fixed 67-byte keys.
	kLong, err := store.BranchStateKey("feat/" + strings.Repeat("x", 235))
	if err != nil || len(kLong) != 67 {
		t.Fatalf("long branch key = (%q, %v)", kLong, err)
	}
	kUni, err := store.BranchStateKey("修复/登录")
	if err != nil || len(kUni) != 67 {
		t.Fatalf("unicode branch key = (%q, %v)", kUni, err)
	}

	// Invalid branches rejected.
	for _, bad := range []string{"", "a\x00b", "a\nb", "a\x7fb"} {
		_, err := store.BranchStateKey(bad)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}

	// DetachedStateKey.
	oid := "ABCDEF0123456789abcdef0123456789abcdef01"
	kDet, err := store.DetachedStateKey(oid)
	if err != nil || kDet != "-d-"+strings.ToLower(oid) {
		t.Fatalf("DetachedStateKey = (%q, %v)", kDet, err)
	}
	if err := store.ValidateSlug(kDet); err != nil {
		t.Fatalf("DetachedStateKey must pass ValidateSlug: %v", err)
	}
	for _, badOID := range []string{"", "not-hex", "xyz123"} {
		_, err := store.DetachedStateKey(badOID)
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}
}
