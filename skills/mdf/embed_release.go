package skillassets

import _ "embed"

// ReleaseNotesHTML embeds the offline warm-paper editorial release notes HTML template (#39).
//
//go:embed release-notes.html
var ReleaseNotesHTML []byte
