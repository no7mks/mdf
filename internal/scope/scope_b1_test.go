package scope

import (
	"testing"

	"github.com/no7mks/mdf/internal/config"
)

func TestDeepestDeclaredModulePathAndExcludedGeneratedPathForModule(t *testing.T) {
	mods := map[string]config.ModuleConfig{
		"root": {Path: "."},
		"dist": {Path: "internal/dist"},
		"web":  {Path: "pkg/web"},
	}

	cases := []struct {
		rel      string
		wantMod  string
		wantExcl bool
	}{
		{"internal/dist/init.go", "internal/dist", false},
		{"internal/dist/sub/a.go", "internal/dist", false},
		{"internal/dist/gen/x.go", "internal/dist", true},
		{"internal/dist/vendor/x.go", "internal/dist", true},
		{"pkg/web/dist/bundle.js", "pkg/web", true},
		{"dist/app.js", "", true},
		{"internal/orphan/x.go", "", false},
	}
	for _, tc := range cases {
		gotMod := DeepestDeclaredModulePath(tc.rel, mods)
		if gotMod != tc.wantMod {
			t.Errorf("DeepestDeclaredModulePath(%q) = %q, want %q", tc.rel, gotMod, tc.wantMod)
		}
		gotExcl := IsExcludedGeneratedPathForModule(tc.rel, gotMod)
		if gotExcl != tc.wantExcl {
			t.Errorf("IsExcludedGeneratedPathForModule(%q, %q) = %v, want %v", tc.rel, gotMod, gotExcl, tc.wantExcl)
		}
	}
}
