// Package web embeds the static web UI served by `odx serve`.
package web

import "embed"

// Files holds the UI under static/.
//
//go:embed static
var Files embed.FS
