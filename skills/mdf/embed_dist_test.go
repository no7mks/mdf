package skillassets_test

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"

	skillassets "github.com/no7mks/mdf/skills/mdf"
)

func TestDistAssetsEmbedInvariants(t *testing.T) {
	assets := []struct {
		name         string
		data         []byte
		placeholders []string
	}{
		{
			name:         "boot.sh",
			data:         skillassets.BootSh,
			placeholders: []string{"__MDF_VERSION__", "__MDF_CHECKSUMS_SHA256__"},
		},
		{
			name:         "boot.ps1",
			data:         skillassets.BootPs1,
			placeholders: []string{"__MDF_VERSION__", "__MDF_CHECKSUMS_SHA256__"},
		},
		{
			name: "ci-headless.yml",
			data: skillassets.CIHeadlessYML,
		},
	}

	bom := []byte{0xef, 0xbb, 0xbf}
	for _, tc := range assets {
		t.Run(tc.name, func(t *testing.T) {
			if len(tc.data) == 0 {
				t.Fatalf("%s is empty", tc.name)
			}
			if !utf8.Valid(tc.data) {
				t.Fatalf("%s is not valid UTF-8", tc.name)
			}
			if bytes.HasPrefix(tc.data, bom) {
				t.Fatalf("%s must not have UTF-8 BOM", tc.name)
			}
			if bytes.IndexByte(tc.data, '\r') >= 0 {
				t.Fatalf("%s must use LF line endings only", tc.name)
			}
			s := string(tc.data)
			for _, ph := range tc.placeholders {
				if cnt := strings.Count(s, ph); cnt != 1 {
					t.Errorf("%s placeholder %q count = %d, want 1", tc.name, ph, cnt)
				}
			}
		})
	}

	if !strings.HasPrefix(string(skillassets.BootSh), "#!/bin/sh\n") {
		t.Error("boot.sh must start with #!/bin/sh")
	}
	ci := string(skillassets.CIHeadlessYML)
	for _, want := range []string{
		"contents: read",
		"__dist export-assets",
		"cmp -s",
		"boot.sh check",
		"boot.sh verify",
	} {
		if !strings.Contains(ci, want) {
			t.Errorf("ci-headless.yml missing %q", want)
		}
	}
}
