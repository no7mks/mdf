package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestExtractBootShAndPs1PinStrict(t *testing.T) {
	sha64 := strings.Repeat("a", 64)
	sha40 := strings.Repeat("b", 40)

	t.Run("boot.sh valid forms", func(t *testing.T) {
		cases := []struct {
			name    string
			content string
			wantVer string
			wantSum string
		}{
			{
				name:    "double quoted with shebang and body",
				content: "#!/bin/sh\n# comment\nMDF_VERSION=\"v4.0.0\"\nMDF_CHECKSUMS_SHA256=\"" + sha64 + "\"\n\nset -eu\necho \"$MDF_VERSION\"\n",
				wantVer: "v4.0.0",
				wantSum: sha64,
			},
			{
				name:    "single quoted with CRLF and inline comments",
				content: "#!/bin/sh\r\nMDF_VERSION='v4.1.0-rc.1' # pin ver\r\nMDF_CHECKSUMS_SHA256='" + sha64 + "' # pin sum\r\nset -eu\r\n",
				wantVer: "v4.1.0-rc.1",
				wantSum: sha64,
			},
			{
				name:    "unquoted source track with inline comment",
				content: "MDF_VERSION=" + sha40 + " # dev\nMDF_CHECKSUMS_SHA256=source:" + sha40 + "\nset -eu\n",
				wantVer: sha40,
				wantSum: "source:" + sha40,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				v, s, ok := ExtractBootShPin(tc.content)
				if !ok || v != tc.wantVer || s != tc.wantSum {
					t.Fatalf("ExtractBootShPin = (%q, %q, %v), want (%q, %q, true)", v, s, ok, tc.wantVer, tc.wantSum)
				}
			})
		}
	})

	t.Run("boot.sh invalid forms rejected", func(t *testing.T) {
		badCases := []struct {
			name    string
			content string
		}{
			{"missing checksums", "#!/bin/sh\nMDF_VERSION=\"v4.0.0\"\nset -eu\n"},
			{"missing version", "#!/bin/sh\nMDF_CHECKSUMS_SHA256=\"" + sha64 + "\"\nset -eu\n"},
			{"duplicate in header", "MDF_VERSION=\"v4.0.0\"\nMDF_VERSION=\"v4.0.1\"\nMDF_CHECKSUMS_SHA256=\"" + sha64 + "\"\n"},
			{"appended override at tail", "MDF_VERSION=\"v4.0.0\"\nMDF_CHECKSUMS_SHA256=\"" + sha64 + "\"\nset -eu\nMDF_VERSION=\"v9.9.9\"\n"},
			{"compound assignment at tail", "MDF_VERSION=\"v4.0.0\"\nMDF_CHECKSUMS_SHA256=\"" + sha64 + "\"\nset -eu\ntrue; MDF_CHECKSUMS_SHA256=\"" + sha64 + "\"\n"},
			{"after executable statement", "set -eu\nMDF_VERSION=\"v4.0.0\"\nMDF_CHECKSUMS_SHA256=\"" + sha64 + "\"\n"},
			{"space before equals", "MDF_VERSION = \"v4.0.0\"\nMDF_CHECKSUMS_SHA256=\"" + sha64 + "\"\n"},
			{"unclosed double quote", "MDF_VERSION=\"v4.0.0\nMDF_CHECKSUMS_SHA256=\"" + sha64 + "\"\n"},
			{"dollar expansion", "MDF_VERSION=\"$OTHER\"\nMDF_CHECKSUMS_SHA256=\"" + sha64 + "\"\n"},
			{"backtick expansion", "MDF_VERSION=\"`id`\"\nMDF_CHECKSUMS_SHA256=\"" + sha64 + "\"\n"},
			{"trailing garbage after quote", "MDF_VERSION=\"v4.0.0\" extra\nMDF_CHECKSUMS_SHA256=\"" + sha64 + "\"\n"},
			{"unquoted space", "MDF_VERSION=v4.0.0 extra\nMDF_CHECKSUMS_SHA256=" + sha64 + "\n"},
			{"empty value", "MDF_VERSION=\"\"\nMDF_CHECKSUMS_SHA256=\"" + sha64 + "\"\n"},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				if v, s, ok := ExtractBootShPin(tc.content); ok {
					t.Fatalf("ExtractBootShPin unexpectedly succeeded: v=%q s=%q", v, s)
				}
			})
		}
	})
}

func TestInspectThinEntrySymlinkAndPairedRecoveryN4B1(t *testing.T) {
	repo := t.TempDir()
	sha64 := strings.Repeat("d", 64)
	if err := os.MkdirAll(filepath.Join(repo, ".mdf"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".agents", "skills", "mdf"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := "trunk: v4\nmdf_version: \"v4.0.0\"\nmdf_checksums_sha256: \"" + sha64 + "\"\n"
	if err := os.WriteFile(filepath.Join(repo, ".mdf", "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	outside := filepath.Join(t.TempDir(), "outside-boot.sh")
	validSh := "#!/bin/sh\nMDF_VERSION=\"v4.0.0\"\nMDF_CHECKSUMS_SHA256=\"" + sha64 + "\"\n"
	if err := os.WriteFile(outside, []byte(validSh), 0o755); err != nil {
		t.Fatal(err)
	}

	shPath := filepath.Join(repo, ".agents", "skills", "mdf", "boot.sh")

	// Symlink boot.sh must be rejected with ERR_PIN_MISMATCH without modifying repo.
	if err := os.Symlink(outside, shPath); err != nil {
		t.Fatal(err)
	}
	before := testutil.SnapshotDir(t, repo)
	_, err := LoadEffective(repo, Overrides{})
	testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)
	testutil.AssertRepoUnchanged(t, repo, before)

	// Paired recovery: replace symlink with valid regular boot.sh -> LoadEffective succeeds.
	if err := os.Remove(shPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shPath, []byte(validSh), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEffective(repo, Overrides{}); err != nil {
		t.Fatalf("paired recovery LoadEffective failed: %v", err)
	}
}

func TestParseStrictSemVerAndHex(t *testing.T) {
	valid := map[string]string{
		"4.0.0":              "v4.0.0",
		"v4.0.0":             "v4.0.0",
		"v0.1.0-rc.1":        "v0.1.0-rc.1",
		"1.2.3-alpha.0.beta": "v1.2.3-alpha.0.beta",
	}
	for raw, want := range valid {
		got, ok := ParseStrictSemVer(raw)
		if !ok || got != want {
			t.Errorf("ParseStrictSemVer(%q) = (%q, %v), want (%q, true)", raw, got, ok, want)
		}
	}
	invalid := []string{"", "v", "v4.0", "v4.0.0+build1", "v04.0.0", "v4.0.0-", "v4.0.0-01", "v4.0.0-a..b", "v4.0.0-a_b"}
	for _, raw := range invalid {
		if got, ok := ParseStrictSemVer(raw); ok {
			t.Errorf("ParseStrictSemVer(%q) unexpectedly succeeded: %q", raw, got)
		}
	}
	if !IsLowerHexLen("0123456789abcdef", 16) || IsLowerHexLen("0123456789ABCDef", 16) || IsLowerHexLen("0123", 16) {
		t.Error("IsLowerHexLen failed basic checks")
	}
}
