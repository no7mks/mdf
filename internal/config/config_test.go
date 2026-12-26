package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/no7mks/mdf/internal/errcode"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestParseRepoConfigValidAndDefaults(t *testing.T) {
	t.Run("full valid config with comments, quotes, inline arrays, block lists", func(t *testing.T) {
		raw := `
# Repo config comment
trunk: v4 # inline comment
merge_mode: "pr"
source_roots: [cmd, "internal", 'skills']
fact_roots:
  - docs/system
contracts:
  - "docs/contracts/api.yaml"
trust_boundaries: [cli-args, "file:paths"]
review_rules:
  - docs/review/rules.md
disposable_ignored:
  - .tmp/cache
review_policy:
  min_reviewers: 2
  require_independent: true
modules:
  errcode:
    path: internal/errcode
    docs: [docs/system/overview.md]
    test_cmd: "go test ./internal/errcode"
    lint_cmd: 'go vet ./internal/errcode'
    coverage_cmd: "go test -cover ./internal/errcode"
    parallel: true
  cli:
    path: cmd/mdf
    depends_on: [errcode]
    extra_inputs: [go.mod]
    docs: none
`
		cfg, err := ParseRepoConfigBytes([]byte(raw))
		if err != nil {
			t.Fatalf("ParseRepoConfigBytes failed: %v", err)
		}
		if !cfg.Present || cfg.Trunk != "v4" || cfg.MergeMode != "pr" {
			t.Fatalf("unexpected header fields: %+v", cfg)
		}
		if len(cfg.SourceRoots) != 3 || cfg.SourceRoots[0] != "cmd" || cfg.SourceRoots[2] != "skills" {
			t.Errorf("unexpected source_roots: %v", cfg.SourceRoots)
		}
		if len(cfg.FactRoots) != 1 || cfg.FactRoots[0] != "docs/system" {
			t.Errorf("unexpected fact_roots: %v", cfg.FactRoots)
		}
		if cfg.ReviewPolicy.MinReviewers != 2 || !cfg.ReviewPolicy.RequireIndependent {
			t.Errorf("unexpected review_policy: %+v", cfg.ReviewPolicy)
		}
		if !cfg.Modules["cli"].DocsNone || len(cfg.Modules["cli"].DependsOn) != 1 {
			t.Errorf("unexpected cli module: %+v", cfg.Modules["cli"])
		}
		if !cfg.Modules["errcode"].Parallel || cfg.Modules["errcode"].TestCmd == "" {
			t.Errorf("unexpected errcode module: %+v", cfg.Modules["errcode"])
		}
	})

	t.Run("empty file uses defaults including DefaultFactRoots", func(t *testing.T) {
		cfg, err := ParseRepoConfigBytes([]byte("# only comment\n\n"))
		if err != nil {
			t.Fatalf("ParseRepoConfigBytes(empty) failed: %v", err)
		}
		if cfg.Trunk != "main" || cfg.MergeMode != "pr" || len(cfg.FactRoots) != 2 {
			t.Errorf("unexpected defaults: %+v", cfg)
		}
	})

	t.Run("explicit empty fact_roots preserves empty list", func(t *testing.T) {
		cfg, err := ParseRepoConfigBytes([]byte("fact_roots: []\nmodules: {}\nmerge_mode: local\n"))
		if err != nil {
			t.Fatalf("ParseRepoConfigBytes failed: %v", err)
		}
		if len(cfg.FactRoots) != 0 || cfg.MergeMode != "local" {
			t.Errorf("unexpected config: %+v", cfg)
		}
	})

	t.Run("quoted string escapes", func(t *testing.T) {
		raw := "modules:\n  a:\n    path: pkg/a\n    test_cmd: \"echo \\\"hi\\\"\\t\\\\\\n\\r\"\n    lint_cmd: 'it''s ok # not comment'\n"
		cfg, err := ParseRepoConfigBytes([]byte(raw))
		if err != nil {
			t.Fatalf("ParseRepoConfigBytes failed: %v", err)
		}
		if cfg.Modules["a"].LintCmd != "it's ok # not comment" {
			t.Errorf("LintCmd = %q", cfg.Modules["a"].LintCmd)
		}
		if !strings.Contains(cfg.Modules["a"].TestCmd, "\"hi\"\t\\\n\r") {
			t.Errorf("TestCmd = %q", cfg.Modules["a"].TestCmd)
		}
	})
}

func TestParseRepoConfigErrors(t *testing.T) {
	cases := []struct {
		name string
		yaml string
	}{
		{"tab indentation", "modules:\n\ta:\n\t\tpath: a\n"},
		{"odd indentation", "modules:\n   a:\n     path: a\n"},
		{"leading indentation", "  trunk: v4\n"},
		{"duplicate key", "trunk: v4\ntrunk: main\n"},
		{"unclosed double quote", "trunk: \"v4\n"},
		{"unclosed single quote", "trunk: 'v4\n"},
		{"anchor forbidden", "trunk: &a v4\n"},
		{"alias forbidden", "trunk: *a\n"},
		{"merge key forbidden", "<<: foo\n"},
		{"multi-doc separator", "---\ntrunk: v4\n"},
		{"block scalar forbidden", "trunk: |\n"},
		{"inline map forbidden", "review_policy: {min_reviewers: 1}\n"},
		{"unclosed inline array", "source_roots: [cmd, internal\n"},
		{"nested inline array", "source_roots: [[cmd]]\n"},
		{"empty inline array elem", "source_roots: [cmd, ]\n"},
		{"bad escape", "trunk: \"\\x\"\n"},
		{"trailing escape", "trunk: \"abc\\\"\n"},
		{"mid double quote", "trunk: \"a\"b\"\n"},
		{"mid single quote", "trunk: 'a'b'\n"},
		{"unclosed quote in array", "source_roots: [\"cmd]\n"},
		{"unexpected seq in map", "trunk: v4\n- item\n"},
		{"root sequence instead of map", "- cmd\n"},
		{"missing colon", "trunk\n"},
		{"empty key", "\"\": v4\n"},
		{"unexpected deeper indent", "trunk: v4\n  extra: 1\n"},
		{"jump 4 spaces", "modules:\n    a:\n      path: a\n"},
		{"repo cross-scope harness", "harness: codex\n"},
		{"repo cross-scope model", "model: gpt-5\n"},
		{"repo cross-scope effort", "effort: high\n"},
		{"unknown top-level key", "bogus: 1\n"},
		{"invalid trunk flag", "trunk: -bad\n"},
		{"invalid merge_mode", "merge_mode: squash\n"},
		{"path traversal", "source_roots: [../outside]\n"},
		{"backslash path", "source_roots: [cmd\\mdf]\n"},
		{"absolute path", "source_roots: [/etc/passwd]\n"},
		{"windows drive path", "source_roots: [C:/foo]\n"},
		{"empty path", "source_roots: [\"\"]\n"},
		{"review_policy not map", "review_policy: 2\n"},
		{"review_policy model forbidden", "review_policy:\n  model: x\n"},
		{"review_policy negative", "review_policy:\n  min_reviewers: -1\n"},
		{"review_policy non-int", "review_policy:\n  min_reviewers: abc\n"},
		{"review_policy quoted int", "review_policy:\n  min_reviewers: \"2\"\n"},
		{"review_policy non-bool", "review_policy:\n  require_independent: maybe\n"},
		{"review_policy quoted bool", "review_policy:\n  require_independent: \"true\"\n"},
		{"review_policy unknown", "review_policy:\n  extra: 1\n"},
		{"modules not map", "modules: [a]\n"},
		{"module not map", "modules:\n  a: foo\n"},
		{"module model forbidden", "modules:\n  a:\n    path: a\n    model: x\n"},
		{"module missing path", "modules:\n  a:\n    parallel: false\n"},
		{"module bad docs scalar", "modules:\n  a:\n    path: a\n    docs: all\n"},
		{"module unknown key", "modules:\n  a:\n    path: a\n    bogus: 1\n"},
		{"unknown depends_on", "modules:\n  a:\n    path: a\n    depends_on: [missing]\n"},
		{"depends_on cycle", "modules:\n  a:\n    path: a\n    depends_on: [b]\n  b:\n    path: b\n    depends_on: [c]\n  c:\n    path: c\n    depends_on: [a]\n"},
		{"non-string scalar in list", "source_roots:\n  -\n    nested: 1\n"},
		{"non-list source_roots", "source_roots: cmd\n"},
		{"non-string trunk", "trunk:\n  - a\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseRepoConfigBytes([]byte(tc.yaml))
			testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
		})
	}
}

func TestFeishuSpaceURIConfigValidation(t *testing.T) {
	t.Parallel()
	valid := []struct {
		name string
		yaml string
		want string
	}{
		{"omitted", "trunk: v4\n", ""},
		{"feishu.cn", "feishu_space_uri: https://acme.feishu.cn/wiki/spc_synth\n", "https://acme.feishu.cn/wiki/spc_synth"},
		{"root feishu.cn", "feishu_space_uri: https://feishu.cn/docx/doc_1\n", "https://feishu.cn/docx/doc_1"},
		{"larksuite.com", "feishu_space_uri: https://team.larksuite.com/wiki/spc_2\n", "https://team.larksuite.com/wiki/spc_2"},
		{"larkoffice.com", "feishu_space_uri: https://corp.larkoffice.com/drive/folder/fld_3\n", "https://corp.larkoffice.com/drive/folder/fld_3"},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			cfg, err := ParseRepoConfigBytes([]byte(tc.yaml))
			if err != nil {
				t.Fatalf("ParseRepoConfigBytes(%q) err: %v", tc.yaml, err)
			}
			if cfg.FeishuSpaceURI != tc.want {
				t.Fatalf("FeishuSpaceURI = %q, want %q", cfg.FeishuSpaceURI, tc.want)
			}
		})
	}

	invalid := []struct {
		name string
		yaml string
	}{
		{"explicit empty", "feishu_space_uri: \"\"\n"},
		{"http scheme", "feishu_space_uri: http://acme.feishu.cn/wiki/spc\n"},
		{"non feishu host", "feishu_space_uri: https://example.com/wiki/spc\n"},
		{"evil suffix host", "feishu_space_uri: https://evil-feishu.cn/wiki/spc\n"},
		{"empty subdomain", "feishu_space_uri: https://.feishu.cn/wiki/spc\n"},
		{"double dot host", "feishu_space_uri: https://a..feishu.cn/wiki/spc\n"},
		{"query param credential", "feishu_space_uri: https://acme.feishu.cn/wiki/spc?token=secret\n"},
		{"fragment", "feishu_space_uri: https://acme.feishu.cn/wiki/spc#top\n"},
		{"userinfo credential", "feishu_space_uri: https://u:p@acme.feishu.cn/wiki/spc\n"},
		{"whitespace", "feishu_space_uri: \"https://acme.feishu.cn/wiki/spc 1\"\n"},
		{"missing path", "feishu_space_uri: https://acme.feishu.cn\n"},
		{"root slash only", "feishu_space_uri: https://acme.feishu.cn/\n"},
		{"path traversal", "feishu_space_uri: https://acme.feishu.cn/wiki/../secret\n"},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			_, err := ParseRepoConfigBytes([]byte(tc.yaml))
			testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
		})
	}
}

func TestParseUserConfigAndLookupPriority(t *testing.T) {
	raw := `
stages:
  code_review:
    - harness: codex
      model: gpt-5
      effort: high
    - harness: claude
      model: opus
  fact_audit:
    -
      harness: gemini
      model: pro
interaction:
  language: zh-CN
  confirm_mode: ask
`
	uc, err := ParseUserConfigBytes([]byte(raw))
	if err != nil {
		t.Fatalf("ParseUserConfigBytes failed: %v", err)
	}
	if len(uc.Stages["code_review"]) != 2 || uc.Stages["code_review"][0].Effort != "high" {
		t.Errorf("unexpected code_review prefs: %+v", uc.Stages["code_review"])
	}
	if len(uc.Stages["fact_audit"]) != 1 || uc.Stages["fact_audit"][0].Harness != "gemini" {
		t.Errorf("unexpected fact_audit prefs: %+v", uc.Stages["fact_audit"])
	}
	if uc.Interaction.Language != "zh-CN" || uc.Interaction.ConfirmMode != "ask" {
		t.Errorf("unexpected interaction: %+v", uc.Interaction)
	}

	invalidCases := []struct {
		name string
		yaml string
	}{
		{"repo key trunk forbidden", "trunk: v4\n"},
		{"repo key modules forbidden", "modules: {}\n"},
		{"repo key feishu_space_uri forbidden", "feishu_space_uri: https://acme.feishu.cn/wiki/spc_synth\n"},
		{"unknown top key", "foo: bar\n"},
		{"unknown stage", "stages:\n  unknown_stage: []\n"},
		{"stage not seq", "stages:\n  code_review: codex\n"},
		{"stage item not map", "stages:\n  code_review:\n    - codex\n"},
		{"stage missing model", "stages:\n  code_review:\n    - harness: codex\n"},
		{"stage unknown field", "stages:\n  code_review:\n    - harness: codex\n      model: x\n      extra: 1\n"},
		{"stage inline map dup key", "stages:\n  code_review:\n    - harness: a\n      harness: b\n      model: m\n"},
		{"stage inline map merge key", "stages:\n  code_review:\n    - <<: x\n"},
		{"bad confirm_mode", "interaction:\n  confirm_mode: force\n"},
		{"unknown interaction key", "interaction:\n  theme: dark\n"},
		{"interaction not map", "interaction: []\n"},
		{"stages not map", "stages: []\n"},
		{"root not map", "- item\n"},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			_, err := ParseUserConfigBytes([]byte(tc.yaml))
			testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
		})
	}

	// Lookup priority checks (pure function, no env mutation required)
	envMap := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	homeOK := func() (string, error) { return "/home/u", nil }
	homeErr := func() (string, error) { return "", os.ErrNotExist }

	if got := resolveUserConfigPath("darwin", envMap(map[string]string{"MDF_CONFIG_HOME": "/m", "XDG_CONFIG_HOME": "/x"}), homeOK); got != filepath.Join("/m", "config.yaml") {
		t.Errorf("MDF_CONFIG_HOME priority failed: %s", got)
	}
	if got := resolveUserConfigPath("darwin", envMap(map[string]string{"XDG_CONFIG_HOME": "/x"}), homeOK); got != filepath.Join("/x", "mdf", "config.yaml") {
		t.Errorf("XDG_CONFIG_HOME priority failed: %s", got)
	}
	if got := resolveUserConfigPath("windows", envMap(map[string]string{"APPDATA": `C:\AppData`}), homeOK); got != filepath.Join(`C:\AppData`, "mdf", "config.yaml") {
		t.Errorf("Windows APPDATA priority failed: %s", got)
	}
	if got := resolveUserConfigPath("linux", envMap(nil), homeOK); got != filepath.Join("/home/u", ".config", "mdf", "config.yaml") {
		t.Errorf("POSIX home fallback failed: %s", got)
	}
	if got := resolveUserConfigPath("linux", envMap(nil), homeErr); got != "" {
		t.Errorf("expected empty path on home error, got %s", got)
	}
}

func TestValidateSymmetricPin(t *testing.T) {
	sha40 := strings.Repeat("a", 40)
	sha64 := strings.Repeat("b", 64)

	t.Run("neither side present passes silently", func(t *testing.T) {
		if err := ValidateSymmetricPin(DefaultRepoConfig(), ThinEntryState{}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("release mode matching both scripts passes", func(t *testing.T) {
		cfg := RepoConfig{MDFVersion: "v4.1.0-rc.1", MDFChecksumsSHA256: sha64}
		thin := ThinEntryState{
			BootShPresent: true, BootShVersion: cfg.MDFVersion, BootShChecksums: sha64,
			BootPs1Present: true, BootPs1Version: cfg.MDFVersion, BootPs1Checksums: sha64,
		}
		if err := ValidateSymmetricPin(cfg, thin); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("source mode matching both scripts passes", func(t *testing.T) {
		cfg := RepoConfig{MDFVersion: sha40, MDFChecksumsSHA256: "source:" + sha40}
		thin := ThinEntryState{
			BootShPresent: true, BootShVersion: sha40, BootShChecksums: "source:" + sha40,
			BootPs1Present: true, BootPs1Version: sha40, BootPs1Checksums: "source:" + sha40,
		}
		if err := ValidateSymmetricPin(cfg, thin); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	mismatchCases := []struct {
		name string
		cfg  RepoConfig
		thin ThinEntryState
	}{
		{"only mdf_version set", RepoConfig{MDFVersion: "4.0.0"}, ThinEntryState{}},
		{"only checksums set", RepoConfig{MDFChecksumsSHA256: sha64}, ThinEntryState{}},
		{"thin entry exists without config pin", RepoConfig{}, ThinEntryState{BootShPresent: true}},
		{"config pin exists without thin entry", RepoConfig{MDFVersion: "4.0.0", MDFChecksumsSHA256: sha64}, ThinEntryState{}},
		{"single-sided missing boot.ps1", RepoConfig{MDFVersion: "4.0.0", MDFChecksumsSHA256: sha64}, ThinEntryState{BootShPresent: true, BootShVersion: "4.0.0", BootShChecksums: sha64}},
		{"single-sided missing boot.sh", RepoConfig{MDFVersion: "4.0.0", MDFChecksumsSHA256: sha64}, ThinEntryState{BootPs1Present: true, BootPs1Version: "4.0.0", BootPs1Checksums: sha64}},
		{"semver +build rejected", RepoConfig{MDFVersion: "v4.1.0-rc.1+build1", MDFChecksumsSHA256: sha64}, ThinEntryState{BootShPresent: true, BootShVersion: "v4.1.0-rc.1+build1", BootShChecksums: sha64, BootPs1Present: true, BootPs1Version: "v4.1.0-rc.1+build1", BootPs1Checksums: sha64}},
		{"boot.sh symlink rejected", RepoConfig{MDFVersion: "4.0.0", MDFChecksumsSHA256: sha64}, ThinEntryState{BootShPresent: true, BootShNonRegular: true, BootPs1Present: true, BootPs1Version: "4.0.0", BootPs1Checksums: sha64}},
		{"boot.ps1 symlink rejected", RepoConfig{MDFVersion: "4.0.0", MDFChecksumsSHA256: sha64}, ThinEntryState{BootShPresent: true, BootShVersion: "4.0.0", BootShChecksums: sha64, BootPs1Present: true, BootPs1NonRegular: true}},
		{"boot.sh invalid anchor rejected", RepoConfig{MDFVersion: "4.0.0", MDFChecksumsSHA256: sha64}, ThinEntryState{BootShPresent: true, BootShInvalidAnchor: true, BootPs1Present: true, BootPs1Version: "4.0.0", BootPs1Checksums: sha64}},
		{"boot.ps1 invalid anchor rejected", RepoConfig{MDFVersion: "4.0.0", MDFChecksumsSHA256: sha64}, ThinEntryState{BootShPresent: true, BootShVersion: "4.0.0", BootShChecksums: sha64, BootPs1Present: true, BootPs1InvalidAnchor: true}},
		{"source mode wrong checksum prefix", RepoConfig{MDFVersion: sha40, MDFChecksumsSHA256: sha64}, ThinEntryState{BootShPresent: true, BootPs1Present: true}},
		{"release mode short checksum", RepoConfig{MDFVersion: "4.0.0", MDFChecksumsSHA256: "abcd"}, ThinEntryState{BootShPresent: true, BootPs1Present: true}},
		{"invalid version format", RepoConfig{MDFVersion: "04.0.0", MDFChecksumsSHA256: sha64}, ThinEntryState{BootShPresent: true, BootPs1Present: true}},
		{"invalid version trailing dash", RepoConfig{MDFVersion: "4.0.0-", MDFChecksumsSHA256: sha64}, ThinEntryState{BootShPresent: true, BootPs1Present: true}},
		{"invalid version trailing plus", RepoConfig{MDFVersion: "4.0.0+", MDFChecksumsSHA256: sha64}, ThinEntryState{BootShPresent: true, BootPs1Present: true}},
		{"invalid version non-digit", RepoConfig{MDFVersion: "4.a.0", MDFChecksumsSHA256: sha64}, ThinEntryState{BootShPresent: true, BootPs1Present: true}},
		{"boot.sh mismatch", RepoConfig{MDFVersion: "4.0.0", MDFChecksumsSHA256: sha64}, ThinEntryState{BootShPresent: true, BootShVersion: "4.0.1", BootShChecksums: sha64, BootPs1Present: true, BootPs1Version: "4.0.0", BootPs1Checksums: sha64}},
		{"boot.ps1 mismatch", RepoConfig{MDFVersion: "4.0.0", MDFChecksumsSHA256: sha64}, ThinEntryState{BootShPresent: true, BootShVersion: "4.0.0", BootShChecksums: sha64, BootPs1Present: true, BootPs1Version: "4.0.0", BootPs1Checksums: strings.Repeat("c", 64)}},
	}
	for _, tc := range mismatchCases {
		t.Run(tc.name, func(t *testing.T) {
			testutil.AssertErrCode(t, ValidateSymmetricPin(tc.cfg, tc.thin), errcode.ErrPinMismatch)
		})
	}
}

func TestLoadEffectiveAndThinEntryInspection(t *testing.T) {
	repo := t.TempDir()
	userDir := t.TempDir()
	t.Setenv("MDF_CONFIG_HOME", userDir)
	t.Setenv("XDG_CONFIG_HOME", userDir)

	// Missing repo & user configs still succeed with defaults.
	before := testutil.SnapshotDir(t, repo)
	eff, err := LoadEffective(repo, Overrides{})
	if err != nil {
		t.Fatalf("LoadEffective(empty repo) failed: %v", err)
	}
	if eff.Repo.Present || eff.TargetRef != "main" || eff.NarrowDiagnostic {
		t.Fatalf("unexpected effective config: %+v", eff)
	}
	testutil.AssertRepoUnchanged(t, repo, before)

	// TargetRef override does not mutate Repo.Trunk; NarrowPaths sets NarrowDiagnostic.
	eff2, err := LoadEffective(repo, Overrides{TargetRef: "origin/v4", NarrowPaths: []string{"cmd/mdf/"}})
	if err != nil {
		t.Fatalf("LoadEffective(overrides) failed: %v", err)
	}
	if eff2.TargetRef != "origin/v4" || eff2.Repo.Trunk != "main" || !eff2.NarrowDiagnostic || eff2.Overrides.NarrowPaths[0] != "cmd/mdf" {
		t.Fatalf("unexpected override result: %+v", eff2)
	}

	// Negative: invalid --against ref returns ERR_INVALID_USAGE.
	for _, bad := range []string{"-inject", "bad ref", "a\x00b"} {
		_, err := LoadEffective(repo, Overrides{TargetRef: bad})
		testutil.AssertErrCode(t, err, errcode.ErrInvalidUsage)
	}
	testutil.AssertErrCode(t, ValidateTargetRef(""), errcode.ErrInvalidUsage)

	// Negative: invalid narrow path returns ERR_CONFIG_INVALID.
	_, err = LoadEffective(repo, Overrides{NarrowPaths: []string{"../escape"}})
	testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)

	// Write valid pinned repo config + matching boot.sh & boot.ps1 + user config.
	sha64 := strings.Repeat("f", 64)
	if err := os.MkdirAll(filepath.Join(repo, ".mdf"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".agents", "skills", "mdf"), 0o755); err != nil {
		t.Fatal(err)
	}
	repoYAML := "mdf_version: v4.0.0\nmdf_checksums_sha256: " + sha64 + "\ntrunk: v4\n"
	if err := os.WriteFile(filepath.Join(repo, ".mdf", "config.yaml"), []byte(repoYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	bootSh := "#!/bin/sh\nMDF_VERSION=\"v4.0.0\"\nMDF_CHECKSUMS_SHA256='" + sha64 + "'\n"
	bootPs1 := "# ps1\n$MdfVersion = \"v4.0.0\"\n$MdfChecksumsSha256 = '" + sha64 + "'\n"
	if err := os.WriteFile(filepath.Join(repo, ".agents", "skills", "mdf", "boot.sh"), []byte(bootSh), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agents", "skills", "mdf", "boot.ps1"), []byte(bootPs1), 0o644); err != nil {
		t.Fatal(err)
	}
	userYAML := "stages:\n  code_review:\n    - harness: codex\n      model: gpt-5\n"
	if err := os.WriteFile(filepath.Join(userDir, "config.yaml"), []byte(userYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	eff3, err := LoadEffective(repo, Overrides{})
	if err != nil {
		t.Fatalf("LoadEffective(pinned) failed: %v", err)
	}
	if !eff3.Repo.Present || !eff3.User.Present || !eff3.ThinEntry.BootShPresent || !eff3.ThinEntry.BootPs1Present || eff3.TargetRef != "v4" {
		t.Fatalf("unexpected pinned effective config: %+v", eff3)
	}
}

func TestConfigAdditionalValidationAndYAMLBranches(t *testing.T) {
	// Valid edge YAML forms: non-whitespace '#', single-quoted key, empty scalar, empty seq item, inline map with nested block.
	validYAML := "trunk: v4\nmodules:\n  'a''1':\n    path: pkg/a#1\n    test_cmd:\n"
	cfg, err := ParseRepoConfigBytes([]byte(validYAML))
	if err != nil || cfg.Modules["a'1"].Path != "pkg/a#1" {
		t.Fatalf("ParseRepoConfigBytes(edge valid) = (%+v, %v)", cfg, err)
	}

	userNested := "stages:\n  code_review:\n    - harness: codex\n      model: gpt-5\n    -\n      harness: claude\n      model: opus\n"
	if _, err := ParseUserConfigBytes([]byte(userNested)); err != nil {
		t.Fatalf("ParseUserConfigBytes(nested) failed: %v", err)
	}

	// Additional invalid Repo-Scope field types & cross-scope keys.
	badRepoCases := []string{
		"stages: {}\n",
		"interaction: {}\n",
		"mdf_version: [v1]\n",
		"mdf_checksums_sha256: [abc]\n",
		"merge_mode: [pr]\n",
		"fact_roots: docs\n",
		"contracts: [../x]\n",
		"trust_boundaries: cli\n",
		"review_rules: [../r]\n",
		"disposable_ignored: [../d]\n",
		"review_policy:\n  harness: codex\n",
		"review_policy:\n  effort: high\n",
		"modules:\n  a:\n    path: a\n    harness: codex\n",
		"modules:\n  a:\n    path: a\n    effort: high\n",
		"modules:\n  a:\n    path: [a]\n",
		"modules:\n  a:\n    path: ../a\n",
		"modules:\n  a:\n    path: a\n    depends_on: b\n",
		"modules:\n  a:\n    path: a\n    extra_inputs: [../x]\n",
		"modules:\n  a:\n    path: a\n    test_cmd: [go]\n",
		"modules:\n  a:\n    path: a\n    lint_cmd: [go]\n",
		"modules:\n  a:\n    path: a\n    coverage_cmd: [go]\n",
		"modules:\n  a:\n    path: a\n    docs: [../d]\n",
		"modules:\n  a:\n    path: a\n    parallel: yes\n",
		"source_roots:\n  - a\n    - b\n",
		"source_roots:\n  - a\n  notseq: 1\n",
		"source_roots:\n  -\n      bad: 1\n",
		"source_roots: [\"a\\nb\", 'it''s', bad]]\n",
	}
	for i, y := range badRepoCases {
		_, err := ParseRepoConfigBytes([]byte(y))
		testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
		_ = i
	}

	// Additional invalid User-Scope field types.
	badUserCases := []string{
		"stages:\n  code_review:\n    - harness: [a]\n      model: m\n",
		"stages:\n  code_review:\n    - harness: a\n      model: [m]\n",
		"stages:\n  code_review:\n    - harness: a\n      model: m\n      effort: [h]\n",
		"interaction:\n  language: [zh]\n",
		"interaction:\n  confirm_mode: [ask]\n",
	}
	for _, y := range badUserCases {
		_, err := ParseUserConfigBytes([]byte(y))
		testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
	}

	// Additional pin.go branches: unquoted assignment, uppercase hex rejection, 2-part SemVer, bare "v", unreadable boot.sh dir.
	v, s, ok := ExtractBootShPin("MDF_VERSION=v4.0.0\nMDF_CHECKSUMS_SHA256=" + strings.Repeat("a", 64) + "\nMDF_VERSION_EXTRA=ignored\n")
	if !ok || v != "v4.0.0" || len(s) != 64 {
		t.Errorf("ExtractBootShPin unquoted failed: v=%q s=%q ok=%v", v, s, ok)
	}
	testutil.AssertErrCode(t, ValidatePinPairFormat("v", strings.Repeat("a", 64)), errcode.ErrPinMismatch)
	testutil.AssertErrCode(t, ValidatePinPairFormat("4.0", strings.Repeat("a", 64)), errcode.ErrPinMismatch)
	testutil.AssertErrCode(t, ValidatePinPairFormat("4.0.0", strings.Repeat("A", 64)), errcode.ErrPinMismatch)

	// Unreadable config/boot paths (directory at file path) return ERR_INTERNAL.
	dirErr := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dirErr, ".mdf", "config.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = LoadRepoConfig(dirErr)
	testutil.AssertErrCode(t, err, errcode.ErrInternal)

	bootErrDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(bootErrDir, ".agents", "skills", "mdf", "boot.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = InspectThinEntry(bootErrDir)
	testutil.AssertErrCode(t, err, errcode.ErrInternal)

	bootPsErrDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(bootPsErrDir, ".agents", "skills", "mdf", "boot.ps1"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = InspectThinEntry(bootPsErrDir)
	testutil.AssertErrCode(t, err, errcode.ErrInternal)

	userDirErr := t.TempDir()
	if err := os.MkdirAll(filepath.Join(userDirErr, "config.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MDF_CONFIG_HOME", userDirErr)
	_, err = LoadUserConfig()
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
}

func TestParseYAMLQuotedKeysAndInlineMapIndent(t *testing.T) {
	// S2 regression: sequence inline maps with quoted keys and strict mapIndent+2 validation.
	userYAML := "stages:\n  code_review:\n    - \"harness\": codex\n      model: gpt-5\n    - 'harness': claude\n      model: opus\n"
	uc, err := ParseUserConfigBytes([]byte(userYAML))
	if err != nil {
		t.Fatalf("ParseUserConfigBytes with quoted inline map keys failed: %v", err)
	}
	if len(uc.Stages["code_review"]) != 2 || uc.Stages["code_review"][0].Harness != "codex" || uc.Stages["code_review"][1].Harness != "claude" {
		t.Fatalf("unexpected parsed prefs: %+v", uc.Stages["code_review"])
	}

	// Quoted scalar containing ': ' inside a sequence must remain a scalar, not a mapping.
	repoYAML := "trust_boundaries:\n  - \"http: boundary\"\n  - 'single: boundary'\n"
	rc, err := ParseRepoConfigBytes([]byte(repoYAML))
	if err != nil {
		t.Fatalf("ParseRepoConfigBytes with quoted colon scalar failed: %v", err)
	}
	if len(rc.TrustBoundaries) != 2 || rc.TrustBoundaries[0] != "http: boundary" || rc.TrustBoundaries[1] != "single: boundary" {
		t.Fatalf("unexpected trust_boundaries: %+v", rc.TrustBoundaries)
	}

	// Sequence inline map with over-indented nested block (jump 4 spaces instead of +2) must fail.
	badIndent := "stages:\n  code_review:\n    - harness:\n          bad: 1\n"
	_, err = ParseUserConfigBytes([]byte(badIndent))
	testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)

	// Diamond DAG (revisiting done node) passes, and non-root cycle (a -> b -> c -> b) fails with ERR_CONFIG_INVALID.
	diamondYAML := "modules:\n  a:\n    path: a\n    depends_on: [b, c]\n  b:\n    path: b\n    depends_on: [d]\n  c:\n    path: c\n    depends_on: [d]\n  d:\n    path: d\n"
	if _, err := ParseRepoConfigBytes([]byte(diamondYAML)); err != nil {
		t.Fatalf("diamond DAG should succeed: %v", err)
	}
	nonRootCycle := "modules:\n  a:\n    path: a\n    depends_on: [b]\n  b:\n    path: b\n    depends_on: [c]\n  c:\n    path: c\n    depends_on: [b]\n"
	_, err = ParseRepoConfigBytes([]byte(nonRootCycle))
	testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)

	// Windows empty APPDATA falls back to home dir; LoadEffective propagates repo/thin/pin/user errors.
	if got := resolveUserConfigPath("windows", func(string) string { return "" }, func() (string, error) { return "/h", nil }); got != filepath.Join("/h", ".config", "mdf", "config.yaml") {
		t.Errorf("windows empty APPDATA fallback = %q", got)
	}
	errRepo := t.TempDir()
	_ = os.MkdirAll(filepath.Join(errRepo, ".mdf"), 0o755)
	_ = os.WriteFile(filepath.Join(errRepo, ".mdf", "config.yaml"), []byte("bad_key: 1\n"), 0o644)
	_, err = LoadEffective(errRepo, Overrides{})
	testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)

	_ = os.WriteFile(filepath.Join(errRepo, ".mdf", "config.yaml"), []byte("mdf_version: v4.0.0\n"), 0o644)
	_, err = LoadEffective(errRepo, Overrides{})
	testutil.AssertErrCode(t, err, errcode.ErrPinMismatch)

	_ = os.WriteFile(filepath.Join(errRepo, ".mdf", "config.yaml"), []byte("trunk: v4\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(errRepo, ".agents", "skills", "mdf", "boot.sh"), 0o755)
	_, err = LoadEffective(errRepo, Overrides{})
	testutil.AssertErrCode(t, err, errcode.ErrInternal)
	_ = os.RemoveAll(filepath.Join(errRepo, ".agents"))

	badUser := t.TempDir()
	_ = os.WriteFile(filepath.Join(badUser, "config.yaml"), []byte("trunk: v4\n"), 0o644)
	t.Setenv("MDF_CONFIG_HOME", badUser)
	_, err = LoadEffective(errRepo, Overrides{})
	testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
}

func TestParseModuleCoverageMin(t *testing.T) {
	valid := "modules:\n  a:\n    path: pkg/a\n    coverage_min: 0\n  b:\n    path: pkg/b\n    coverage_min: 79.95\n  c:\n    path: pkg/c\n    coverage_min: 100\n"
	cfg, err := ParseRepoConfigBytes([]byte(valid))
	if err != nil {
		t.Fatalf("ParseRepoConfigBytes valid coverage_min failed: %v", err)
	}
	if cfg.Modules["a"].CoverageMin != 0 || cfg.Modules["b"].CoverageMin != 79.95 || cfg.Modules["c"].CoverageMin != 100 {
		t.Fatalf("unexpected coverage_min values: a=%v b=%v c=%v", cfg.Modules["a"].CoverageMin, cfg.Modules["b"].CoverageMin, cfg.Modules["c"].CoverageMin)
	}

	invalidCases := []struct {
		name string
		raw  string
	}{
		{"negative", "modules:\n  a:\n    path: pkg/a\n    coverage_min: -0.1\n"},
		{"above_100", "modules:\n  a:\n    path: pkg/a\n    coverage_min: 100.1\n"},
		{"nan", "modules:\n  a:\n    path: pkg/a\n    coverage_min: NaN\n"},
		{"yaml_nan", "modules:\n  a:\n    path: pkg/a\n    coverage_min: .nan\n"},
		{"inf", "modules:\n  a:\n    path: pkg/a\n    coverage_min: Inf\n"},
		{"pos_inf", "modules:\n  a:\n    path: pkg/a\n    coverage_min: +Inf\n"},
		{"neg_inf", "modules:\n  a:\n    path: pkg/a\n    coverage_min: -Inf\n"},
		{"yaml_inf", "modules:\n  a:\n    path: pkg/a\n    coverage_min: .inf\n"},
		{"quoted", "modules:\n  a:\n    path: pkg/a\n    coverage_min: \"80\"\n"},
		{"single_quoted", "modules:\n  a:\n    path: pkg/a\n    coverage_min: '80'\n"},
		{"non_numeric", "modules:\n  a:\n    path: pkg/a\n    coverage_min: high\n"},
		{"sequence", "modules:\n  a:\n    path: pkg/a\n    coverage_min: [80]\n"},
		{"empty", "modules:\n  a:\n    path: pkg/a\n    coverage_min:\n"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseRepoConfigBytes([]byte(tc.raw))
			testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
		})
	}
}

func TestParseYAMLGeneralVsStrictBoundaries(t *testing.T) {
	// General ParseYAML supports doc markers, CRLF, relaxed indent, block scalars, flow maps/lists, null/~, and inline comments.
	raw := "---\r\nschema_version: 3 # inline comment\r\nlatest_release: null\r\nalt_null: ~\r\nflag: True\r\ncov: 82.5\r\nworkflow: {model: 'github-flow', trunk: \"main\"}\r\nlist: [a, \"b,c\", 'd''e', [nested]]\r\ndesc: >-\r\n    line one\r\n    line two\r\nliteral: |\r\n  first\r\n  second\r\nitems:\r\n  - path: \"a.go\"\r\n    region: \"L1\"\r\n    region: \"L2\"\r\n  -\r\n    k: v\r\n  -\r\n...\r\n"
	node, err := ParseYAML([]byte(raw))
	if err != nil {
		t.Fatalf("ParseYAML valid doc failed: %v", err)
	}
	if node.Kind() != YAMLMap || node.Get("schema_version").Str() != "3" {
		t.Fatalf("unexpected root/schema_version: kind=%v ver=%q", node.Kind(), node.Get("schema_version").Str())
	}
	if node.Get("latest_release").Str() != "" || node.Get("alt_null").Str() != "" {
		t.Fatalf("expected null/~ -> empty scalar, got %q / %q", node.Get("latest_release").Str(), node.Get("alt_null").Str())
	}
	if !node.Get("flag").BoolVal() {
		t.Fatalf("expected flag BoolVal=true")
	}
	if f, ok := node.Get("cov").FloatVal(); !ok || f != 82.5 {
		t.Fatalf("unexpected FloatVal: %v %v", f, ok)
	}
	if node.Get("workflow", "model").Str() != "github-flow" || node.Get("workflow", "trunk").Str() != "main" {
		t.Fatalf("unexpected flow map: %+v", node.Get("workflow").Keys())
	}
	if node.Get("desc").Str() != "line one line two" || node.Get("literal").Str() != "first\nsecond" {
		t.Fatalf("unexpected block scalars: desc=%q lit=%q", node.Get("desc").Str(), node.Get("literal").Str())
	}
	if items := node.Get("items").Items(); len(items) != 2 || items[0].Get("region").Str() != "L2" || items[1].Get("k").Str() != "v" {
		t.Fatalf("unexpected seq items: len=%d", len(items))
	}
	// Nil & non-matching node accessor safety.
	var nilNode *YAMLNode
	if nilNode.Kind() != YAMLScalar || nilNode.Keys() != nil || nilNode.Items() != nil || nilNode.Get("a") != nil || nilNode.Str() != "" || nilNode.StrSlice() != nil || nilNode.BoolVal() {
		t.Fatal("nil YAMLNode accessors returned unexpected values")
	}
	if _, ok := nilNode.FloatVal(); ok {
		t.Fatal("nil YAMLNode FloatVal should return ok=false")
	}
	if s := node.Get("schema_version").StrSlice(); len(s) != 1 || s[0] != "3" {
		t.Fatalf("scalar StrSlice = %v", s)
	}
	if node.Get("latest_release").StrSlice() != nil || node.Get("workflow").StrSlice() != nil {
		t.Fatal("empty scalar / map StrSlice should be nil")
	}

	// Empty / comment-only doc returns empty YAMLMap.
	emptyNode, err := ParseYAML([]byte("# comment\n---\n...\n"))
	if err != nil || emptyNode.Kind() != YAMLMap || len(emptyNode.Keys()) != 0 {
		t.Fatalf("empty ParseYAML = (%v, %v)", emptyNode, err)
	}

	// ParseYAML error boundaries.
	for _, bad := range []string{
		"k:\n\tv: 1\n",
		"k: \"unclosed\n",
		"k: 'unclosed\n",
		"k: [a, b\n",
		"k: {a: 1\n",
		"k: {badentry}\n",
		"k: [a, [b]\n",
		"not-a-kv\n",
		"a: 1\n  b: 2\n",
		"list:\n  - a\n    - b\n",
		"list:\n  - \"unclosed\n",
		"k: \"a\\x\"\n",
	} {
		// Note: "k: \"a\\x\"\n" uses relaxed fallback unquoting and must succeed; others must fail!
		_, err := ParseYAML([]byte(bad))
		if bad == "k: \"a\\x\"\n" {
			if err != nil {
				t.Fatalf("relaxed ParseYAML should tolerate non-Go escape via fallback: %v", err)
			}
			continue
		}
		testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
	}

	// Strict ParseRepoConfigBytes MUST continue to reject relaxed-only YAML syntax.
	for _, strictReject := range []string{
		"---\ntrunk: v4\n",
		"trunk: |\n  v4\n",
		"review_policy: {min_reviewers: 1}\n",
		"modules:\n    a:\n      path: a\n",
		"trunk: v4\ntrunk: main\n",
	} {
		_, err := ParseRepoConfigBytes([]byte(strictReject))
		testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
	}
}

func TestParseModulesPathsCollapseAndMutualExclusion(t *testing.T) {
	t.Parallel()

	// Multi-path reorder, dedup, ancestor collapse, '-' < '/' guard, and single-path isomorphism.
	cfgA, err := ParseRepoConfigBytes([]byte(`
trunk: v4
modules:
  multi:
    paths:
      - src/b
      - src/a/sub
      - src/a-1
      - src/a
      - src/b
  collapsed_single:
    paths:
      - pkg/one
      - pkg/one/nested
  root_collapse:
    paths:
      - src/x
      - "."
`))
	if err != nil {
		t.Fatalf("valid paths config failed: %v", err)
	}
	wantMulti := []string{"src/a", "src/a-1", "src/b"}
	if len(cfgA.Modules["multi"].Paths) != 3 ||
		cfgA.Modules["multi"].Paths[0] != wantMulti[0] ||
		cfgA.Modules["multi"].Paths[1] != wantMulti[1] ||
		cfgA.Modules["multi"].Paths[2] != wantMulti[2] ||
		cfgA.Modules["multi"].Path != "src/a" {
		t.Fatalf("multi paths=%v path=%q, want %v", cfgA.Modules["multi"].Paths, cfgA.Modules["multi"].Path, wantMulti)
	}
	if cfgA.Modules["collapsed_single"].Path != "pkg/one" || cfgA.Modules["collapsed_single"].Paths != nil {
		t.Fatalf("single-collapsed module must be isomorphic to scalar path: %+v", cfgA.Modules["collapsed_single"])
	}
	if cfgA.Modules["root_collapse"].Path != "." || cfgA.Modules["root_collapse"].Paths != nil {
		t.Fatalf("root-collapsed module must collapse to '.': %+v", cfgA.Modules["root_collapse"])
	}
	if got := (ModuleConfig{}).EffectivePaths(); got != nil {
		t.Fatalf("empty ModuleConfig.EffectivePaths = %v, want nil", got)
	}
	if got := CollapseModulePaths(nil); got != nil {
		t.Fatalf("CollapseModulePaths(nil) = %v, want nil", got)
	}

	// N-9(1): mutual exclusion, empty paths, missing both, escaping path -> ERR_CONFIG_INVALID.
	for _, bad := range []string{
		"trunk: v4\nmodules:\n  a:\n    path: src/a\n    paths:\n      - src/b\n",
		"trunk: v4\nmodules:\n  a:\n    paths: []\n",
		"trunk: v4\nmodules:\n  a:\n    test_cmd: \"true\"\n",
		"trunk: v4\nmodules:\n  a:\n    paths:\n      - ../escape\n",
	} {
		_, err := ParseRepoConfigBytes([]byte(bad))
		testutil.AssertErrCode(t, err, errcode.ErrConfigInvalid)
	}
}
