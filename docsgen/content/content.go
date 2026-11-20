// Package content embeds the hand-written guide sources, one tree per language.
package content

import "embed"

//go:embed en zh
var FS embed.FS
