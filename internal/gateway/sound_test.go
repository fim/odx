package gateway_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/fim/odx/internal/gateway"
)

// Library › Sound & unit reviews every write before it is sent. A REW import is reviewed like any other: the dry run
// answers the bands the import would leave on the unit, parsed and scoped as the real import does, and sends nothing.
func TestImportREWDryRunAnswersTheBandsAndWritesNothing(t *testing.T) {
	h := start(t)
	if code, out := h.do("POST", "/api/peq/import", `{"text":`+jsonString(rewLeft)+`,"channel":"L"}`); code != 200 {
		t.Fatalf("import L: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return len(s.PEQ) == 2 })
	writes := len(h.unit.calls("ParaEQServer.updateFilters"))
	code, out := h.do("POST", "/api/peq/import", `{"text":`+jsonString(rewRight)+`,"channel":"R","dryRun":true}`)
	if code != 200 || out["dryRun"] != true || out["imported"] != float64(1) {
		t.Fatalf("dry run: %d %v", code, out)
	}
	bands := out["bands"].([]any)
	var got []string
	for _, b := range bands {
		m := b.(map[string]any)
		got = append(got, fmt.Sprintf("%v %v", m["channel"], m["Fc"]))
	}
	if want := []string{"L 41.5", "L 63", "R 45"}; !slices.Equal(got, want) {
		t.Fatalf("bands %v, want %v", got, want)
	}
	if n := len(h.unit.calls("ParaEQServer.updateFilters")); n != writes {
		t.Fatal("a dry run reached the unit")
	}
	// Re-importing L in a dry run replaces the L bands and keeps R as the real import would.
	_, out = h.do("POST", "/api/peq/import", `{"text":`+jsonString("Filter 1: ON PK Fc 100 Hz Gain -1 dB Q 1\n")+`,"channel":"L","dryRun":true}`)
	if n := len(out["bands"].([]any)); n != 1 {
		t.Fatalf("re-import L: %v", out["bands"])
	}
}

// The outputs a profile's filter drives (its non-silent channels), for the inventory; read through the export once
// and kept until a profile operation changes the name.
func TestProfileOutputs(t *testing.T) {
	h := startCompare(t)
	code, out := h.do("GET", "/api/profile/outputs?name=flat", "")
	if code != 200 || fmt.Sprint(out["outputs"]) != "[2 3]" || out["name"] != "flat" {
		t.Fatalf("outputs: %d %v", code, out)
	}
	exports := func() int { h.unit.mu.Lock(); defer h.unit.mu.Unlock(); return h.unit.exports }
	before := exports()
	h.do("GET", "/api/profile/outputs?name=flat", "")
	if exports() != before {
		t.Fatal("the second ask read the export again")
	}
	if code, _ := h.do("GET", "/api/profile/outputs?name=nope", ""); code != 404 {
		t.Fatalf("an unknown profile: %d", code)
	}
}
