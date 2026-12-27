package skillassets

import _ "embed"

// BootSh embeds the POSIX sh thin entry bootstrapper template.
//
//go:embed boot.sh
var BootSh []byte

// CIHeadlessYML embeds the downstream GitHub Actions headless gate workflow template.
//
//go:embed ci-headless.yml
var CIHeadlessYML []byte
