package gateway_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fim/odx/internal/gateway"
)

// Library management: a measurement's name and archived flag are the only things about it that change after it is
// stored. Its ID is its identity (groups, notes, comparisons and contexts refer to it), so a rename touches nothing
// else.

func startManaged(t *testing.T) (*harness, string, gateway.Config) {
	t.Helper()
	root := t.TempDir()
	cfg := gateway.Config{
		DataDir:    filepath.Join(root, "measurements"),
		GroupsPath: filepath.Join(root, "measurement-groups.json"),
		PrefsPath:  filepath.Join(root, "prefs.json"),
	}
	storePositions(t, cfg.DataDir, []float64{1, 0.8}, []float64{1})
	return startWith(t, newFakeUnit(t), cfg), root, cfg
}

func listed(t *testing.T, h *harness, id string) map[string]any {
	t.Helper()
	code, out := h.do("GET", "/api/measure", "")
	if code != 200 {
		t.Fatalf("list: %d %v", code, out)
	}
	for _, m := range out["measurements"].([]any) {
		if mm := m.(map[string]any); mm["id"] == id {
			return mm
		}
	}
	return nil
}

func TestRenamingAMeasurementKeepsItsGroupsNotesAndImpulse(t *testing.T) {
	h, _, cfg := startManaged(t)
	if code, out := h.do("PUT", "/api/measure-groups/seat", `{"left":["pos-L1","pos-L2"],"right":["pos-R1"]}`); code != 200 {
		t.Fatalf("group: %d %v", code, out)
	}
	addNote(t, h, "measurement", "pos-L1", "mic 10 cm low")

	code, out := h.do("PATCH", "/api/measure/pos-L1", `{"name":"  centre, left  "}`)
	if code != 200 || out["id"] != "pos-L1" || out["name"] != "centre, left" {
		t.Fatalf("rename: %d %v", code, out)
	}
	if _, has := out["h"]; has {
		t.Fatal("the reply is a summary, without the impulse")
	}
	if m := listed(t, h, "pos-L1"); m == nil || m["name"] != "centre, left" {
		t.Fatalf("listing after rename: %v", m)
	}
	// The group still names the same ID, nothing is missing, and its average still runs.
	_, out = h.do("GET", "/api/measure-groups", "")
	g := out["groups"].([]any)[0].(map[string]any)
	if l := g["left"].([]any); l[0] != "pos-L1" || len(g["missing"].([]any)) != 0 {
		t.Fatalf("group after rename: %v", g)
	}
	if code, out := h.do("GET", "/api/measure-groups/seat/average", ""); code != 200 {
		t.Fatalf("average after rename: %d %v", code, out)
	}
	// The note stays filed under the ID, and nothing is orphaned.
	p := getPrefs(t, h)
	if len(notesOf(p, "measurement", "pos-L1")) != 1 || len(orphanNames(p)) != 0 {
		t.Fatalf("prefs after rename: %v", p)
	}
	// The name is on disk with the impulse: a restarted gateway loads the measurement under its new name.
	h2 := startWith(t, newFakeUnit(t), cfg)
	if m := listed(t, h2, "pos-L1"); m == nil || m["name"] != "centre, left" {
		t.Fatalf("after restart: %v", m)
	}
	if code, out := h2.do("GET", "/api/measure/pos-L1", ""); code != 200 || len(out["h"].([]any)) == 0 {
		t.Fatalf("impulse after restart: %d", code)
	}
}

func TestMeasurementRenameRules(t *testing.T) {
	h, _, _ := startManaged(t)
	for _, tc := range []struct {
		body string
		code int
	}{
		{`{"name":""}`, 400},
		{`{"name":"   "}`, 400},
		{`{"name":"` + strings.Repeat("x", 129) + `"}`, 400},
		{`{"name":"a\u0007b"}`, 400},
		{`{}`, 400},                    // nothing to change
		{`{"name":"x","id":"y"}`, 400}, // the ID is not editable
		{`{"name":"` + strings.Repeat("é", 128) + `"}`, 200},
	} {
		if code, out := h.do("PATCH", "/api/measure/pos-L1", tc.body); code != tc.code {
			t.Errorf("%s: %d %v, want %d", tc.body, code, out, tc.code)
		}
	}
	if code, _ := h.do("PATCH", "/api/measure/nope", `{"name":"x"}`); code != 404 {
		t.Fatalf("unknown measurement: %d", code)
	}
}

func TestArchivingAMeasurementHidesNothingAndIsUndone(t *testing.T) {
	h, _, cfg := startManaged(t)
	if code, out := h.do("PATCH", "/api/measure/pos-R1", `{"archived":true}`); code != 200 || out["archived"] != true {
		t.Fatalf("archive: %d %v", code, out)
	}
	// Archived is a flag on the listing (pages hide such rows by default); the measurement still works everywhere.
	if m := listed(t, h, "pos-R1"); m == nil || m["archived"] != true {
		t.Fatalf("listing: %v", m)
	}
	if code, _ := h.do("GET", "/api/measure/pos-R1/response", ""); code != 200 {
		t.Fatalf("an archived measurement still analyses: %d", code)
	}
	h2 := startWith(t, newFakeUnit(t), cfg)
	if m := listed(t, h2, "pos-R1"); m["archived"] != true {
		t.Fatalf("archived after restart: %v", m)
	}
	if code, out := h2.do("PATCH", "/api/measure/pos-R1", `{"archived":false}`); code != 200 {
		t.Fatalf("restore: %d %v", code, out)
	}
	if m := listed(t, h2, "pos-R1"); m["archived"] != nil {
		t.Fatalf("restored measurement still archived: %v", m)
	}
}

func TestRenamingAGroupKeepsItsMembers(t *testing.T) {
	h, root, cfg := startManaged(t)
	if code, out := h.do("PUT", "/api/measure-groups/seat", `{"left":["pos-L1","pos-L2"],"right":["pos-R1"]}`); code != 200 {
		t.Fatalf("group: %d %v", code, out)
	}
	if code, out := h.do("PUT", "/api/measure-groups/other", `{"left":["pos-L1"]}`); code != 200 {
		t.Fatalf("group: %d %v", code, out)
	}
	_, before := h.do("GET", "/api/measure-groups", "")
	var at any
	for _, g := range before["groups"].([]any) {
		if gg := g.(map[string]any); gg["name"] == "seat" {
			at = gg["at"]
		}
	}
	code, out := h.do("POST", "/api/measure-groups/seat/rename", `{"to":" seat 9 Nov "}`)
	if code != 200 || out["name"] != "seat 9 Nov" || len(out["left"].([]any)) != 2 || out["at"] != at {
		t.Fatalf("rename: %d %v", code, out)
	}
	for _, tc := range []struct {
		path, body string
		code       int
	}{
		{"/api/measure-groups/seat/rename", `{"to":"x"}`, 404},           // gone under the old name
		{"/api/measure-groups/other/rename", `{"to":"seat 9 Nov"}`, 409}, // taken
		{"/api/measure-groups/other/rename", `{"to":"a/b"}`, 400},
		{"/api/measure-groups/other/rename", `{"to":""}`, 400},
		{"/api/measure-groups/other/rename", `{"to":"other"}`, 200}, // the same name is no change
	} {
		if code, out := h.do("POST", tc.path, tc.body); code != tc.code {
			t.Errorf("%s %s: %d %v, want %d", tc.path, tc.body, code, out, tc.code)
		}
	}
	// On disk under its new name only.
	b, err := os.ReadFile(filepath.Join(root, "measurement-groups.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Groups map[string]struct{ Name string }
	}
	if err := json.Unmarshal(b, &f); err != nil || f.Groups["seat 9 Nov"].Name != "seat 9 Nov" || len(f.Groups) != 2 {
		t.Fatalf("file: %v %s", err, b)
	}
	h2 := startWith(t, newFakeUnit(t), cfg)
	if code, _ := h2.do("GET", "/api/measure-groups/seat%209%20Nov/average", ""); code != 200 {
		t.Fatalf("average under the new name after restart: %d", code)
	}
}

func TestInfoNamesWhereThingsAreKept(t *testing.T) {
	h, root, _ := startManaged(t)
	code, out := h.do("GET", "/api/info", "")
	if code != 200 {
		t.Fatalf("info: %d %v", code, out)
	}
	files, _ := out["files"].(map[string]any)
	if files["measurements"] != filepath.Join(root, "measurements") || files["groups"] != filepath.Join(root, "measurement-groups.json") || files["prefs"] != filepath.Join(root, "prefs.json") {
		t.Fatalf("files: %v", out)
	}
	if _, ok := files["eqSets"]; !ok { // in memory only: named, empty
		t.Fatalf("eqSets missing: %v", files)
	}
	if out["maxVolumeDb"] != -10.0 || out["mcp"] != false {
		t.Fatalf("limits and features: %v", out)
	}
	if _, ok := out["measurements"].(float64); !ok {
		t.Fatalf("measurement count: %v", out)
	}
}
