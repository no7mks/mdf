package verify

import (
	"context"
	"testing"

	"github.com/no7mks/mdf/internal/config"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/store"
	"github.com/no7mks/mdf/internal/testutil"
)

func TestVerifyFullTreeEmptySharedParity(t *testing.T) {
	t.Run("pure hard-isolated repo with trunk v4 passes empty scope consistently", func(t *testing.T) {
		repo := makeFakeRepo(t)
		cfgYAML := "trunk: v4\nmodules: {}\n"
		cfg, err := config.ParseRepoConfigBytes([]byte(cfgYAML))
		if err != nil {
			t.Fatal(err)
		}
		tree := map[string]gitprobe.TreeEntry{
			".mdf/config.yaml":                 {Mode: "100644", OID: "cfg1"},
			"CHANGELOG.md":                     {Mode: "100644", OID: "cl1"},
			"AGENTS.md":                        {Mode: "100644", OID: "ag1"},
			"docs/system/overview.md":          {Mode: "100644", OID: "doc1"},
			"changes/1.0.0/release-notes.html": {Mode: "100644", OID: "rn1"},
		}
		probe := makeProbe(repo, "release/v1.0.0", tree, tree, tree, map[string][]byte{
			"B:.mdf/config.yaml": []byte(cfgYAML),
			"H:.mdf/config.yaml": []byte(cfgYAML),
		})
		opts := Options{
			Repo:            repo,
			EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"},
			Probe:           probe,
			Full:            true,
			Candidate:       CandidateHead,
			Runner:          &mockRunner{},
		}

		cc, err := CheckCache(opts)
		if err != nil {
			t.Fatalf("CheckCache failed: %v", err)
		}
		if !cc.EmptyScope || !cc.AllCached || cc.NoRunnableCommands {
			t.Fatalf("CheckCache = %+v, want EmptyScope=true AllCached=true", cc)
		}

		rep, err := Run(context.Background(), opts)
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if !rep.OK || !rep.EmptyScope || rep.DispatchedCommands != 0 {
			t.Fatalf("Run = %+v, want OK=true EmptyScope=true DispatchedCommands=0", rep)
		}
		exists, _, _ := store.StatSlug(repo.CommonDir, "release-v1.0.0")
		if exists {
			t.Fatalf("empty --full verify must not write cache store")
		}
	})

	cases := []struct {
		name    string
		cfgYAML string
		tree    map[string]gitprobe.TreeEntry
	}{
		{
			name:    "configured module without runnable commands",
			cfgYAML: "trunk: v4\nmodules:\n  app:\n    path: pkg/app\n",
			tree: map[string]gitprobe.TreeEntry{
				".mdf/config.yaml": {Mode: "100644", OID: "cfg1"},
				"pkg/app/main.go":  {Mode: "100644", OID: "app1"},
			},
		},
		{
			name:    "docs contract matched by contracts list",
			cfgYAML: "trunk: v4\ncontracts:\n  - docs/api.yaml\nmodules: {}\n",
			tree: map[string]gitprobe.TreeEntry{
				".mdf/config.yaml": {Mode: "100644", OID: "cfg1"},
				"docs/api.yaml":    {Mode: "100644", OID: "api1"},
			},
		},
		{
			name:    "unowned non-isolated source file without modules",
			cfgYAML: "trunk: v4\nmodules: {}\n",
			tree: map[string]gitprobe.TreeEntry{
				".mdf/config.yaml": {Mode: "100644", OID: "cfg1"},
				"app.go":           {Mode: "100644", OID: "go1"},
			},
		},
		{
			name:    "unowned root README without modules",
			cfgYAML: "trunk: v4\nmodules: {}\n",
			tree: map[string]gitprobe.TreeEntry{
				".mdf/config.yaml": {Mode: "100644", OID: "cfg1"},
				"README.md":        {Mode: "100644", OID: "rd1"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := makeFakeRepo(t)
			cfg, err := config.ParseRepoConfigBytes([]byte(tc.cfgYAML))
			if err != nil {
				t.Fatal(err)
			}
			probe := makeProbe(repo, "release/v1.0.0", tc.tree, tc.tree, tc.tree, map[string][]byte{
				"B:.mdf/config.yaml": []byte(tc.cfgYAML),
				"H:.mdf/config.yaml": []byte(tc.cfgYAML),
			})
			opts := Options{
				Repo:            repo,
				EffectiveConfig: config.EffectiveConfig{Repo: cfg, TargetRef: "v4"},
				Probe:           probe,
				Full:            true,
				Candidate:       CandidateHead,
				Runner:          &mockRunner{},
			}

			cc, err := CheckCache(opts)
			if err != nil {
				t.Fatalf("CheckCache error: %v", err)
			}
			if cc.EmptyScope || cc.AllCached || !cc.NoRunnableCommands {
				t.Fatalf("CheckCache = %+v, want EmptyScope=false AllCached=false NoRunnableCommands=true", cc)
			}

			rep, err := Run(context.Background(), opts)
			testutil.AssertErrCode(t, err, ErrVerifyFailed)
			if rep.OK || rep.EmptyScope || rep.Reason != "no_runnable_verify_commands" {
				t.Fatalf("Run = %+v, want OK=false EmptyScope=false Reason=no_runnable_verify_commands", rep)
			}
			exists, _, _ := store.StatSlug(repo.CommonDir, "release-v1.0.0")
			if exists {
				t.Fatalf("failed no_runnable_verify_commands must not write cache store")
			}
		})
	}
}
