package mcpserver_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/fim/odx/internal/mcpserver"
	"github.com/fim/odx/internal/prefs"
)

func TestPrefsToolsCallTheGatewayAPI(t *testing.T) {
	st := newStub(t)
	cs := connect(t, st, mcpserver.Full)
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"odx_prefs_get", map[string]any{}},
		{"odx_favourite_set", map[string]any{"kind": "profile", "name": "listening room", "on": true}},
		{"odx_favourite_set", map[string]any{"kind": "eqset", "name": "micstand", "on": false}},
		{"odx_note_add", map[string]any{"kind": "compare", "name": "c1", "text": "B is wider", "author": "Claude"}},
		{"odx_note_add", map[string]any{"kind": "measurement", "name": "20261110-190000-chL", "text": "mic low"}},
		{"odx_note_edit", map[string]any{"id": "n1", "text": "B is wider, A tighter"}},
		{"odx_note_delete", map[string]any{"id": "n 1"}},
		{"odx_notes_orphans_clear", map[string]any{}},
		{"odx_notes_orphans_clear", map[string]any{"id": "o1"}},
		{"odx_notes_orphan_restore", map[string]any{"id": "o1"}},
		{"odx_notes_orphan_restore", map[string]any{"id": "o1", "name": "lounge"}},
		{"odx_source_rename", map[string]any{"source": "optical1", "label": "MiniDisc Pro"}},
		{"odx_source_rename", map[string]any{"source": "minidisc", "reset": true}},
		{"odx_eq_sets_rename", map[string]any{"name": "micstand", "to": "micstand 9 Nov"}},
	} {
		if res, text := callTool(t, cs, c.tool, c.args); res.IsError {
			t.Fatalf("%s: %s", c.tool, text)
		}
	}
	want := []string{
		`GET /api/prefs`,
		`PUT /api/prefs/favourite {"kind":"profile","name":"listening room","on":true}`,
		`PUT /api/prefs/favourite {"kind":"eqset","name":"micstand","on":false}`,
		`POST /api/prefs/notes {"kind":"compare","name":"c1","text":"B is wider","author":"Claude"}`,
		`POST /api/prefs/notes {"kind":"measurement","name":"20261110-190000-chL","text":"mic low"}`,
		`PUT /api/prefs/notes/n1 {"text":"B is wider, A tighter"}`,
		`DELETE /api/prefs/notes/n%201 {}`,
		`DELETE /api/prefs/orphans {}`,
		`DELETE /api/prefs/orphans/o1 {}`,
		`POST /api/prefs/orphans/o1/restore {}`,
		`POST /api/prefs/orphans/o1/restore {"name":"lounge"}`,
		`PUT /api/prefs/source-label {"label":"MiniDisc Pro","source":"optical1"}`,
		`PUT /api/prefs/source-label {"label":null,"source":"minidisc"}`,
		`POST /api/peq/sets/micstand/rename {"to":"micstand 9 Nov"}`,
	}
	if got := st.requests(); !slices.Equal(got, want) {
		t.Fatalf("requests:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The bounds come from internal/prefs, which enforces them: a schema and the store can never disagree.
func TestPrefsSchemasCarryTheStoresBounds(t *testing.T) {
	tools := listTools(t, connect(t, newStub(t), mcpserver.Full))
	prop := func(tool, p string) map[string]any {
		t.Helper()
		ps := tools[tool].InputSchema.(map[string]any)["properties"].(map[string]any)
		m, ok := ps[p].(map[string]any)
		if !ok {
			t.Fatalf("%s has no %s", tool, p)
		}
		return m
	}
	num := func(m map[string]any, k string) int { f, _ := m[k].(float64); return int(f) }
	for _, c := range []struct {
		tool, prop string
		max        int
	}{
		{"odx_note_add", "text", prefs.MaxNoteLen}, {"odx_note_edit", "text", prefs.MaxNoteLen},
		{"odx_note_add", "author", prefs.MaxAuthorLen}, {"odx_note_add", "name", prefs.MaxNameLen},
		{"odx_favourite_set", "name", prefs.MaxNameLen}, {"odx_source_rename", "label", prefs.MaxLabelLen},
	} {
		if got := num(prop(c.tool, c.prop), "maxLength"); got != c.max {
			t.Errorf("%s.%s maxLength %d, want %d", c.tool, c.prop, got, c.max)
		}
	}
	kinds := func(tool string) []string {
		var out []string
		for _, v := range prop(tool, "kind")["enum"].([]any) {
			out = append(out, v.(string))
		}
		return out
	}
	var all, fav []string
	for _, k := range prefs.Kinds {
		all = append(all, string(k))
	}
	for _, k := range prefs.FavouriteKinds {
		fav = append(fav, string(k))
	}
	if got := kinds("odx_note_add"); !slices.Equal(got, all) {
		t.Errorf("note kinds %v, want %v", got, all)
	}
	if got := kinds("odx_favourite_set"); !slices.Equal(got, fav) {
		t.Errorf("favourite kinds %v, want %v", got, fav)
	}
	// Probe the bound against the validator itself.
	if _, err := prefs.CleanNote(strings.Repeat("x", prefs.MaxNoteLen)); err != nil {
		t.Errorf("the store refuses what the schema allows: %v", err)
	}
	if _, err := prefs.CleanNote(strings.Repeat("x", prefs.MaxNoteLen+1)); err == nil {
		t.Error("the store allows more than the schema")
	}
}

func TestPrefsSchemasRefuseBeforeTheGateway(t *testing.T) {
	st := newStub(t)
	cs := connect(t, st, mcpserver.Full)
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"odx_favourite_set", map[string]any{"kind": "measurement", "name": "m1", "on": true}},
		{"odx_note_add", map[string]any{"kind": "speaker", "name": "x", "text": "y"}},
		{"odx_note_add", map[string]any{"kind": "profile", "name": "x", "text": strings.Repeat("x", prefs.MaxNoteLen+1)}},
		{"odx_note_add", map[string]any{"kind": "profile", "name": "x", "text": ""}},
		{"odx_source_rename", map[string]any{"source": "optical1"}}, // neither a label nor reset
		{"odx_source_rename", map[string]any{"source": "optical1", "label": "x", "reset": true}},
	} {
		if res, _ := callTool(t, cs, c.tool, c.args); !res.IsError {
			t.Errorf("%s %v accepted", c.tool, c.args)
		}
	}
	if got := st.requests(); len(got) != 0 {
		t.Fatalf("invalid calls reached the gateway: %v", got)
	}
}
