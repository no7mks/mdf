package skillassets

import _ "embed"

// BootSh embeds the POSIX sh thin entry bootstrapper template.
//
//go:embed boot.sh
var BootSh []byte

// BootPs1 embeds the PowerShell (5.1 & 7+) thin entry bootstrapper template.
//
//go:embed boot.ps1
var BootPs1 []byte

// CIHeadlessYML embeds the downstream GitHub Actions headless gate workflow template.
//
//go:embed ci-headless.yml
var CIHeadlessYML []byte
