package samplesembed

import "embed"

// FS holds built-in public-domain sample EPUB archives shipped with the plugin binary.
//
//go:embed *.epub
var FS embed.FS
