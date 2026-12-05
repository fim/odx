// Package docs embeds the design notes the MCP server offers its clients as resources.
package docs

import _ "embed"

// Design is docs/DESIGN.md.
//
//go:embed DESIGN.md
var Design string

// MCP is docs/MCP.md.
//
//go:embed MCP.md
var MCP string
