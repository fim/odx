package mcpserver_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/fim/odx/internal/mcpserver"
)

// Measurement and group renames, and archiving, go to the gateway's own endpoints; the sweep and recording tools
// pass what was measured (subject) through.
func TestManageToolsCallTheGatewayAPI(t *testing.T) {
	st := newStub(t)
	cs := connect(t, st, mcpserver.Full)
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"odx_measure_rename", map[string]any{"id": "20261109-225354-chL", "name": "seat left (micstand)"}},
		{"odx_measure_archive", map[string]any{"id": "20261109-225354-chL", "archived": true}},
		{"odx_measure_archive", map[string]any{"id": "20261109-225354-chL", "archived": false}},
		{"odx_measure_group_rename", map[string]any{"name": "seat", "to": "seat 9 Nov"}},
		{"odx_measure_sweep", map[string]any{"channel": -1, "levelDb": -32, "filter": "flat", "filterChannels": []int{2}, "subject": "seat"}},
	} {
		if res, text := callTool(t, cs, c.tool, c.args); res.IsError {
			t.Fatalf("%s: %s", c.tool, text)
		}
	}
	want := []string{
		`PATCH /api/measure/20261109-225354-chL {"name":"seat left (micstand)"}`,
		`PATCH /api/measure/20261109-225354-chL {"archived":true}`,
		`PATCH /api/measure/20261109-225354-chL {"archived":false}`,
		`POST /api/measure-groups/seat/rename {"to":"seat 9 Nov"}`,
		`POST /api/measure/sweep {"channel":-1,"filter":"flat","filterChannels":[2],"levelDb":-32,"name":"","subject":"seat"}`,
	}
	if got := st.requests(); !slices.Equal(got, want) {
		t.Fatalf("requests:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// A subject outside the vocabulary is refused by the schema, before the gateway.
	if res, _ := callTool(t, cs, "odx_measure_sweep", map[string]any{"channel": -1, "levelDb": -32, "subject": "room"}); !res.IsError {
		t.Fatal("subject room was accepted")
	}
}
