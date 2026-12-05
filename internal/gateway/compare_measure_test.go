package gateway_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/mcpserver"
	"github.com/fim/odx/internal/origin"
	"github.com/fim/odx/internal/wavio"
)

// recordSeat posts a microphone recording of a seat sweep with the given extra fields and returns the reply.
func recordSeat(t *testing.T, h *harness, ch int, extra string) map[string]any {
	t.Helper()
	p := twoSecondSweep()
	rec := recordSweep(p, 48000, 120, 143, -0.35, 0, 0.4)
	body := fmt.Sprintf(`{"name":"seat","channel":%d,"wav":%q,"sweep":%s%s}`, ch, b64(wavio.EncodePCM24(48000, rec)), sweepJSON(p), extra)
	code, m := h.do("POST", "/api/measure/recording", body)
	if code != 200 {
		t.Fatalf("recording: %d %v", code, m)
	}
	return m
}

// hiddenContext fails unless c hides what played but keeps the comparison's tag.
func hiddenContext(t *testing.T, where string, c map[string]any, id string) {
	t.Helper()
	b, _ := json.Marshal(c)
	if c["hidden"] != true || c["tag"] != id || c["compare"] != id {
		t.Fatalf("%s: context not hidden: %s", where, b)
	}
	for _, k := range []string{"profile", "bypassed", "eqSet", "bands", "volumeDb", "filterProfile"} {
		if _, ok := c[k]; ok {
			t.Fatalf("%s: context shows %s during the blind test: %s", where, k, b)
		}
	}
}

func TestMeasurementsTakenDuringABlindTestAreTaggedAndHiddenUntilTheReveal(t *testing.T) {
	h := startCompare(t)
	id := create(t, h, `{"mode":"blind","contenders":[{"profile":"flat","eq":"bass"},{"profile":"loud","eq":"bass"}]}`)
	sel(t, h, id, "2")
	h.waitFor(func(s gateway.Snapshot) bool { return s.Profile == "flat" || s.Profile == "loud" })
	playing := h.gw.Snapshot().Profile

	m := recordSeat(t, h, -1, `,"purpose":"validation"`)
	mid := m["id"].(string)
	hiddenContext(t, "the recording's reply", m["context"].(map[string]any), id)
	if c := m["context"].(map[string]any); c["compareLabel"] != "2" || c["purpose"] != "validation" {
		t.Fatalf("context %v", c)
	}
	_, one := h.do("GET", "/api/measure/"+mid+"?h=0", "")
	hiddenContext(t, "/api/measure/{id}", one["context"].(map[string]any), id)
	_, list := h.do("GET", "/api/measure", "")
	for _, x := range list["measurements"].([]any) {
		if x.(map[string]any)["id"] == mid {
			hiddenContext(t, "/api/measure", x.(map[string]any)["context"].(map[string]any), id)
		}
	}
	// Finding by context must not reveal it either: a profile filter finds nothing, the tag finds it.
	if _, out := h.do("GET", "/api/measurements?profile="+playing, ""); len(out["measurements"].([]any)) != 0 {
		t.Fatalf("a profile filter finds the hidden measurement: %v", out)
	}
	_, byTag := h.do("GET", "/api/measurements?tag="+id, "")
	if ms := byTag["measurements"].([]any); len(ms) != 1 {
		t.Fatalf("by tag: %v", byTag)
	}
	hiddenContext(t, "/api/measurements", byTag["measurements"].([]any)[0].(map[string]any)["context"].(map[string]any), id)
	b, _ := json.Marshal(byTag["sessions"])
	if strings.Contains(string(b), playing) || strings.Contains(string(b), "bass") {
		t.Fatalf("sessions leak: %s", b)
	}
	// A report on it would say what played: refused until the end.
	if code, _, body := h.raw("GET", "/api/validate?left="+mid); code != http.StatusConflict || !strings.Contains(string(body), "blind") {
		t.Fatalf("validate during the test: %d %s", code, body)
	}

	// The reveal: the real context, kept all along.
	if code, _ := h.do("POST", "/api/compare/"+id+"/end", `{}`); code != 200 {
		t.Fatal("end")
	}
	_, one = h.do("GET", "/api/measure/"+mid+"?h=0", "")
	c := one["context"].(map[string]any)
	if c["hidden"] != nil || c["profile"] != playing || c["eqSet"] != "bass" || c["tag"] != id || c["compareLabel"] != "2" {
		t.Fatalf("after the reveal: %v", c)
	}
	if code, _, body := h.raw("GET", "/api/validate?left="+mid); code == http.StatusConflict {
		t.Fatalf("validate after the end still refused: %s", body)
	}
}

func TestATagGivenDuringATestIsKeptAndALabelledTestHidesNothing(t *testing.T) {
	h := startCompare(t)
	id := create(t, h, flatLoud)
	sel(t, h, id, "B")
	m := recordSeat(t, h, -2, `,"tag":"mine"`)
	c := m["context"].(map[string]any)
	if c["tag"] != "mine" || c["compare"] != id || c["compareLabel"] != "B" || c["profile"] != "loud" || c["hidden"] != nil {
		t.Fatalf("labelled context %v", c)
	}
}

func TestMCPMeasurementToolsHideBlindContexts(t *testing.T) {
	h := startCompareWith(t, gateway.Config{MCP: func(api http.Handler) http.Handler { return mcpserver.Handler(api, mcpserver.Full, origin.New(nil)) }})
	cs := mcpClient(t, h)
	id := create(t, h, `{"mode":"abx","trials":5,"contenders":[{"profile":"flat","eq":"off"},{"profile":"loud","eq":"off"}]}`)
	sel(t, h, id, "X")
	mid := recordSeat(t, h, -1, `,"purpose":"validation"`)["id"].(string)
	for tool, args := range map[string]map[string]any{
		"odx_measurements_find": {"tag": id},
		"odx_measure_list":      {},
		"odx_measure_show":      {"id": mid},
	} {
		isErr, text := toolText(t, cs, tool, args)
		if isErr || !strings.Contains(text, `"hidden":true`) || strings.Contains(text, `"profile":"flat"`) || strings.Contains(text, `"profile":"loud"`) {
			t.Errorf("%s: %v %s", tool, isErr, text)
		}
	}
	if isErr, text := toolText(t, cs, "odx_validate_report", map[string]any{"left": []string{mid}}); !isErr || !strings.Contains(text, "blind") {
		t.Errorf("validate report during ABX: %v %s", isErr, text)
	}
}
