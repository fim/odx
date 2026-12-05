package mcpserver

import (
	"context"
	"errors"
	"net/http"

	"github.com/fim/odx/internal/prefs"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ---- favourites, notes and input names (internal/prefs) ----

type favouriteSet struct {
	Kind string `json:"kind" jsonschema:"profile or eqset."`
	Name string `json:"name" jsonschema:"The profile's or EQ set's exact name (odx_profile_list, odx_eq_sets_list)."`
	On   bool   `json:"on" jsonschema:"true marks it a favourite (listed first and starred in every picker), false unmarks it."`
}

type noteAdd struct {
	Kind   string `json:"kind" jsonschema:"What the note is about: profile, eqset (a saved EQ set), compare (a listening comparison) or measurement."`
	Name   string `json:"name" jsonschema:"The profile's or EQ set's exact name, or the comparison's or measurement's id. It must exist."`
	Text   string `json:"text" jsonschema:"The note, plain text; line breaks allowed."`
	Author string `json:"author,omitempty" jsonschema:"Who or what wrote it, e.g. the device or the assistant's name; shown beside the note."`
}

type noteEdit struct {
	ID   string `json:"id" jsonschema:"The note's id, from odx_prefs_get."`
	Text string `json:"text" jsonschema:"The note's new text; it replaces the old (the time it was written is kept, and the edit is dated)."`
}

type noteID struct {
	ID string `json:"id" jsonschema:"The note's id, from odx_prefs_get."`
}

type orphansClear struct {
	ID string `json:"id,omitempty" jsonschema:"One orphan's id (from odx_prefs_get orphans); leave out to clear them all."`
}

type orphanRestore struct {
	ID   string `json:"id" jsonschema:"The orphan's id, from odx_prefs_get orphans."`
	Name string `json:"name,omitempty" jsonschema:"The existing item (same kind) to put the notes on; default the item now holding the orphan's old name."`
}

type sourceRename struct {
	Source string `json:"source" jsonschema:"The input: its canonical name (streaming, rca, optical1, optical2, xlr, usb, coax, phono, aes), an alias, or its current name."`
	Label  string `json:"label,omitempty" jsonschema:"The new local name, shown everywhere and selectable with odx_source_set. Refused if another input already answers to it."`
	Reset  bool   `json:"reset,omitempty" jsonschema:"true clears the local name, so the unit's own name (or the default) shows again. Give either label or reset."`
}

type eqSetRename struct {
	Name string `json:"name" jsonschema:"The EQ set's current name."`
	To   string `json:"to" jsonschema:"The new name (1-64 characters, no /, not off or unit); must not be taken. Its favourite and notes follow."`
}

func maxLen(n int) func(*jsonschema.Schema) { return func(s *jsonschema.Schema) { s.MaxLength = &n } }
func minLen(n int) func(*jsonschema.Schema) { return func(s *jsonschema.Schema) { s.MinLength = &n } }

func kindsEnum(ks []prefs.Kind) func(*jsonschema.Schema) {
	vals := make([]any, len(ks))
	for i, k := range ks {
		vals[i] = string(k)
	}
	return enum(vals...)
}

func prefsTools() []toolDef {
	name := []func(*jsonschema.Schema){minLen(1), maxLen(prefs.MaxNameLen)}
	text := []func(*jsonschema.Schema){minLen(1), maxLen(prefs.MaxNoteLen)}
	return []toolDef{
		def("odx_prefs_get", "Favourites and notes",
			"The listener's favourites (profile and EQ set names), notes by kind and item (each with id, text, at, "+
				"edited, author), orphans (notes left by items that were deleted or disappeared, with the reason) and "+
				"local input names. Shared by every client of the gateway. Nothing here says what a blind comparison "+
				"plays. Read-only.",
			readOnly, nil, func(ctx context.Context, g *gateway, _ none) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodGet, "/api/prefs", nil)
			}),
		def("odx_favourite_set", "Mark favourite",
			"Marks or unmarks a profile or EQ set as a favourite (the UI lists favourites first with a star). The "+
				"item must exist. Writes to the gateway only, never the unit.",
			writeIdem, props(map[string][]func(*jsonschema.Schema){"kind": {kindsEnum(prefs.FavouriteKinds)}, "name": name}),
			func(ctx context.Context, g *gateway, in favouriteSet) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPut, "/api/prefs/favourite", in)
			}),
		def("odx_note_add", "Add note",
			"Adds a dated note to a profile, EQ set, comparison or measurement (which must exist), e.g. what a "+
				"listener heard. Returns the note with its id. Writes to the gateway only.",
			write, props(map[string][]func(*jsonschema.Schema){"kind": {kindsEnum(prefs.Kinds)}, "name": name, "text": text,
				"author": {maxLen(prefs.MaxAuthorLen)}}),
			func(ctx context.Context, g *gateway, in noteAdd) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/prefs/notes", in)
			}),
		def("odx_note_edit", "Edit note",
			"Replaces a note's text. Destructive: the old text is not kept.",
			destroyIdem, props(map[string][]func(*jsonschema.Schema){"text": text}),
			func(ctx context.Context, g *gateway, in noteEdit) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPut, "/api/prefs/notes/"+esc(in.ID), map[string]string{"text": in.Text})
			}),
		def("odx_note_delete", "Delete note",
			"Deletes a note. Destructive and permanent: confirm with the user first.",
			destroyIdem, nil, func(ctx context.Context, g *gateway, in noteID) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodDelete, "/api/prefs/notes/"+esc(in.ID), nil)
			}),
		def("odx_notes_orphans_clear", "Clear orphaned notes",
			"Deletes the notes left by deleted items: one orphan, or all of them. Destructive and permanent: "+
				"confirm with the user first.",
			destroyIdem, nil, func(ctx context.Context, g *gateway, in orphansClear) (*mcp.CallToolResult, error) {
				path := "/api/prefs/orphans"
				if in.ID != "" {
					path += "/" + esc(in.ID)
				}
				return call(ctx, g, http.MethodDelete, path, nil)
			}),
		def("odx_notes_orphan_restore", "Restore orphaned notes",
			"Puts an orphan's notes (and its favourite mark) onto an existing item of the same kind, by default the "+
				"one now holding its old name. A new item never inherits them on its own. Writes to the gateway only.",
			write, nil, func(ctx context.Context, g *gateway, in orphanRestore) (*mcp.CallToolResult, error) {
				body := map[string]string{}
				if in.Name != "" {
					body["name"] = in.Name
				}
				return call(ctx, g, http.MethodPost, "/api/prefs/orphans/"+esc(in.ID)+"/restore", body)
			}),
		def("odx_source_rename", "Name an input",
			"Gives an input a local name (shown by every client; odx_source_set then accepts it), or with reset "+
				"clears it so the unit's own name (as set on the unit, e.g. \"tv\") or the default shows again. The "+
				"name is kept on the gateway: no way to write it to the unit is known. state.sourceLabels shows each "+
				"input's name and its origin (local, unit, default).",
			writeIdem, props(map[string][]func(*jsonschema.Schema){"label": {maxLen(prefs.MaxLabelLen)}}),
			func(ctx context.Context, g *gateway, in sourceRename) (*mcp.CallToolResult, error) {
				if (in.Label == "") == !in.Reset {
					return nil, errors.New("give either label (a new name) or reset: true")
				}
				body := map[string]any{"source": in.Source, "label": nil}
				if !in.Reset {
					body["label"] = in.Label
				}
				return call(ctx, g, http.MethodPut, "/api/prefs/source-label", body)
			}),
		def("odx_eq_sets_rename", "Rename EQ set",
			"Renames a saved EQ set on the gateway; its favourite mark and notes follow. Destructive in that the old "+
				"name stops existing. Refused while a blind test runs or while the comparison in progress plays the set.",
			destroy, nil, func(ctx context.Context, g *gateway, in eqSetRename) (*mcp.CallToolResult, error) {
				return call(ctx, g, http.MethodPost, "/api/peq/sets/"+esc(in.Name)+"/rename", map[string]string{"to": in.To})
			}),
	}
}
