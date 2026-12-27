package check_test

import (
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/check"
	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/scope"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestCheckPinAndThinEntryMatrixN4B1AndN4B2(t *testing.T) {
	sha64 := strings.Repeat("a", 64)
	validSh := "#!/bin/sh\nMDF_VERSION=\"v4.0.0\"\nMDF_CHECKSUMS_SHA256=\"" + sha64 + "\"\nset -eu\n"

	pinnedCfg := config.RepoConfig{
		Present:            true,
		Trunk:              "main",
		MergeMode:          "pr",
		FactRoots:          append([]string(nil), config.DefaultFactRoots...),
		MDFVersion:         "v4.0.0",
		MDFChecksumsSHA256: sha64,
		Modules:            map[string]config.ModuleConfig{},
	}

	makePinnedTree := func() (map[string]gitprobe.TreeEntry, map[string][]byte) {
		entries := map[string]gitprobe.TreeEntry{
			".mdf/config.yaml":                      {Mode: "100644", OID: "cfg"},
			".agents/skills/mdf/SKILL.md":           {Mode: "100644", OID: "sk"},
			".agents/skills/mdf/agents/openai.yaml": {Mode: "100644", OID: "oa"},
			".agents/skills/mdf/boot.sh":            {Mode: "100755", OID: "sh"},
		}
		blobs := map[string][]byte{
			".agents/skills/mdf/SKILL.md":           []byte("# MDF\n"),
			".agents/skills/mdf/agents/openai.yaml": []byte("display_name: \"MDF\"\n"),
			".agents/skills/mdf/boot.sh":            []byte(validSh),
		}
		return entries, blobs
	}

	t.Run("unpinned repo with legacy mdf_entry.py passes O(1) with 0 ReadBlob calls", func(t *testing.T) {
		unpinnedCfg := config.DefaultRepoConfig()
		tree := gitprobe.NewTreeView(map[string]gitprobe.TreeEntry{
			".agents/skills/mdf/mdf_entry.py": {Mode: "100644", OID: "legacy"},
		})
		reads := 0
		reader := func(p string) ([]byte, error) {
			reads++
			return []byte("#!/usr/bin/env python3\n"), nil
		}
		for _, mode := range []check.Mode{check.ModeBranch, check.ModeFull} {
			rep, err := check.Run(check.Input{
				Mode:       mode,
				Config:     unpinnedCfg,
				BaseTree:   tree,
				TargetTree: tree,
				CheckScope: scope.CheckScope{EmptyScope: true},
				ReadBlob:   reader,
			})
			if err != nil {
				t.Fatalf("unpinned check(%s) failed: %v", mode, err)
			}
			if len(rep.Findings) != 0 {
				t.Fatalf("unpinned check(%s) unexpected findings: %+v", mode, rep.Findings)
			}
		}
		if reads != 0 {
			t.Fatalf("unpinned check performed %d ReadBlob calls, want 0", reads)
		}
	})

	t.Run("valid pinned tree passes both ModeBranch and ModeFull", func(t *testing.T) {
		entries, blobs := makePinnedTree()
		tree := gitprobe.NewTreeView(entries)
		reader := func(p string) ([]byte, error) { return blobs[p], nil }
		for _, mode := range []check.Mode{check.ModeBranch, check.ModeFull} {
			rep, err := check.Run(check.Input{
				Mode:       mode,
				Config:     pinnedCfg,
				BaseTree:   gitprobe.NewTreeView(nil),
				TargetTree: tree,
				CheckScope: scope.CheckScope{EmptyScope: false, ChangedPaths: []string{".mdf/config.yaml", ".agents/skills/mdf/boot.sh"}},
				ReadBlob:   reader,
			})
			if err != nil {
				t.Fatalf("valid pinned check(%s) failed: %v", mode, err)
			}
			if len(rep.Findings) != 0 {
				t.Fatalf("valid pinned check(%s) findings: %+v", mode, rep.Findings)
			}
		}
	})

	t.Run("N-4B-1 H view missing git-added boot.sh returns ERR_PIN_MISMATCH then recovers", func(t *testing.T) {
		entriesH, blobs := makePinnedTree()
		delete(entriesH, ".agents/skills/mdf/boot.sh")
		treeH := gitprobe.NewTreeView(entriesH)
		reader := func(p string) ([]byte, error) { return blobs[p], nil }

		_, err := check.Run(check.Input{
			Mode:       check.ModeBranch,
			Config:     pinnedCfg,
			BaseTree:   gitprobe.NewTreeView(nil),
			TargetTree: treeH,
			CheckScope: scope.CheckScope{EmptyScope: true},
			ReadBlob:   reader,
		})
		testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)

		// Recovery: stage boot.sh into H -> passes.
		entriesH[".agents/skills/mdf/boot.sh"] = gitprobe.TreeEntry{Mode: "100755", OID: "sh"}
		treeHFixed := gitprobe.NewTreeView(entriesH)
		if _, err := check.Run(check.Input{
			Mode:       check.ModeBranch,
			Config:     pinnedCfg,
			BaseTree:   treeHFixed,
			TargetTree: treeHFixed,
			CheckScope: scope.CheckScope{EmptyScope: true},
			ReadBlob:   reader,
		}); err != nil {
			t.Fatalf("recovery H check failed: %v", err)
		}
	})

	t.Run("N-4B-1 symlink boot.sh or duplicate tail anchor returns ERR_PIN_MISMATCH", func(t *testing.T) {
		// Symlink boot.sh
		entries, blobs := makePinnedTree()
		entries[".agents/skills/mdf/boot.sh"] = gitprobe.TreeEntry{Mode: "120000", OID: "sym"}
		_, err := check.Run(check.Input{
			Mode:       check.ModeFull,
			Config:     pinnedCfg,
			BaseTree:   gitprobe.NewTreeView(nil),
			TargetTree: gitprobe.NewTreeView(entries),
			ReadBlob:   func(p string) ([]byte, error) { return blobs[p], nil },
		})
		testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)

		// Duplicate tail anchor in boot.sh
		entries2, blobs2 := makePinnedTree()
		blobs2[".agents/skills/mdf/boot.sh"] = []byte(validSh + "\nMDF_VERSION=\"v9.9.9\"\n")
		_, err = check.Run(check.Input{
			Mode:       check.ModeFull,
			Config:     pinnedCfg,
			BaseTree:   gitprobe.NewTreeView(nil),
			TargetTree: gitprobe.NewTreeView(entries2),
			ReadBlob:   func(p string) ([]byte, error) { return blobs2[p], nil },
		})
		testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)
	})

	t.Run("N-4B-2 rogue.sh or missing/empty SKILL.md under pinned tree returns ERR_CHECK_FAILED thin_entry.invalid", func(t *testing.T) {
		// Extra rogue.sh
		entries, blobs := makePinnedTree()
		entries[".agents/skills/mdf/rogue.sh"] = gitprobe.TreeEntry{Mode: "100755", OID: "rog"}
		blobs[".agents/skills/mdf/rogue.sh"] = []byte("#!/bin/sh\necho bad\n")
		rep, err := check.Run(check.Input{
			Mode:       check.ModeBranch,
			Config:     pinnedCfg,
			BaseTree:   gitprobe.NewTreeView(nil),
			TargetTree: gitprobe.NewTreeView(entries),
			CheckScope: scope.CheckScope{EmptyScope: true},
			ReadBlob:   func(p string) ([]byte, error) { return blobs[p], nil },
		})
		testutil.AssertErrCode(t, err, errcode.ErrCheckFailed)
		if !strings.Contains(err.Error(), "[thin_entry.invalid]") || len(rep.Findings) != 1 || rep.Findings[0].Rule != check.RuleThinEntryInvalid {
			t.Fatalf("expected thin_entry.invalid for rogue.sh, got rep=%+v err=%v", rep, err)
		}

		// Leftover boot.ps1 under active pin -> thin_entry.invalid
		entriesPs, blobsPs := makePinnedTree()
		entriesPs[".agents/skills/mdf/boot.ps1"] = gitprobe.TreeEntry{Mode: "100644", OID: "ps"}
		blobsPs[".agents/skills/mdf/boot.ps1"] = []byte("# legacy ps1\n")
		repPs, errPs := check.Run(check.Input{
			Mode:       check.ModeFull,
			Config:     pinnedCfg,
			BaseTree:   gitprobe.NewTreeView(nil),
			TargetTree: gitprobe.NewTreeView(entriesPs),
			ReadBlob:   func(p string) ([]byte, error) { return blobsPs[p], nil },
		})
		testutil.AssertErrCode(t, errPs, errcode.ErrCheckFailed)
		if len(repPs.Findings) != 1 || repPs.Findings[0].Rule != check.RuleThinEntryInvalid || repPs.Findings[0].Path != ".agents/skills/mdf/boot.ps1" {
			t.Fatalf("expected thin_entry.invalid for leftover boot.ps1, got rep=%+v err=%v", repPs, errPs)
		}

		// Missing SKILL.md
		entries2, blobs2 := makePinnedTree()
		delete(entries2, ".agents/skills/mdf/SKILL.md")
		rep2, err2 := check.Run(check.Input{
			Mode:       check.ModeFull,
			Config:     pinnedCfg,
			BaseTree:   gitprobe.NewTreeView(nil),
			TargetTree: gitprobe.NewTreeView(entries2),
			ReadBlob:   func(p string) ([]byte, error) { return blobs2[p], nil },
		})
		testutil.AssertErrCode(t, err2, errcode.ErrCheckFailed)
		if len(rep2.Findings) != 1 || rep2.Findings[0].Path != ".agents/skills/mdf/SKILL.md" {
			t.Fatalf("expected missing SKILL.md finding, got %+v", rep2.Findings)
		}

		// Empty openai.yaml and symlink SKILL.md
		entries3, blobs3 := makePinnedTree()
		blobs3[".agents/skills/mdf/agents/openai.yaml"] = nil
		entries3[".agents/skills/mdf/SKILL.md"] = gitprobe.TreeEntry{Mode: "120000", OID: "sym"}
		rep3, err3 := check.Run(check.Input{
			Mode:       check.ModeFull,
			Config:     pinnedCfg,
			BaseTree:   gitprobe.NewTreeView(nil),
			TargetTree: gitprobe.NewTreeView(entries3),
			ReadBlob:   func(p string) ([]byte, error) { return blobs3[p], nil },
		})
		testutil.AssertErrCode(t, err3, errcode.ErrCheckFailed)
		if len(rep3.Findings) != 2 {
			t.Fatalf("expected 2 thin_entry.invalid findings, got %+v", rep3.Findings)
		}
	})
}
