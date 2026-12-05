package mcpserver_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/fim/odx/internal/mcpserver"
)

func TestMeasureAutoCallsTheGatewayAndDropsImpulses(t *testing.T) {
	st := newStub(t)
	st.answer("POST /api/measure/auto", 200, `{"measurements":[{"id":"a","h":[1,2,3],"response":[]}]}`)
	cs := connect(t, st, mcpserver.Full)
	res, text := callTool(t, cs, "odx_measure_auto", map[string]any{"side": "both", "levelDb": -30, "cal": "c-90", "purpose": "validation"})
	if res.IsError || strings.Contains(text, `"h"`) {
		t.Fatalf("%v %s", res.IsError, text)
	}
	want := `POST /api/measure/auto {"cal":"c-90","levelDb":-30,"purpose":"validation","side":"both"}`
	if got := st.requests(); len(got) != 1 || got[0] != want {
		t.Fatalf("requests %v\nwant %s", got, want)
	}
}

func TestPlayBuildsTheSignal(t *testing.T) {
	st := newStub(t)
	st.answer("POST /api/play", 200, `{"id":"p","stage":"playing"}`)
	cs := connect(t, st, mcpserver.Full)
	if res, text := callTool(t, cs, "odx_play", map[string]any{"kind": "tone", "side": "L", "levelDb": -40, "hz": 100, "seconds": 3}); res.IsError {
		t.Fatal(text)
	}
	got := st.requests()[0]
	body := got[strings.Index(got, "{"):]
	var b map[string]any
	if err := json.Unmarshal([]byte(body), &b); err != nil {
		t.Fatal(err)
	}
	tone := b["tone"].(map[string]any)
	if b["kind"] != "tone" || b["side"] != "L" || b["levelDb"] != -40.0 || tone["hz"] != 100.0 || tone["seconds"] != 3.0 || tone["levelDb"] != -20.0 {
		t.Fatalf("body %v", b)
	}
}

func TestLiveStatusThinsTheCurves(t *testing.T) {
	st := newStub(t)
	hz, db := make([]float64, 240), make([]float64, 240)
	for i := range hz {
		hz[i], db[i] = 20+float64(i), -6
	}
	sess := map[string]any{"id": "x", "live": map[string]any{"hz": hz, "sides": []any{map[string]any{"name": "H", "db": db, "deg": db, "coh": db}}}}
	b, _ := json.Marshal(map[string]any{"session": sess})
	st.answer("GET /api/live", 200, string(b))
	cs := connect(t, st, mcpserver.Read)
	res, text := callTool(t, cs, "odx_live_status", map[string]any{"maxPoints": 24})
	if res.IsError {
		t.Fatal(text)
	}
	var out struct {
		Session struct {
			Live struct {
				Hz    []float64
				Sides []struct{ DB []float64 }
			}
		}
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil || len(out.Session.Live.Hz) != 24 || len(out.Session.Live.Sides[0].DB) != 24 {
		t.Fatalf("%v %.200s", err, text)
	}
}

// The verdict reaches an agent in words and numbers; the target curve it carries for the page's plot does not.
func TestLiveStatusKeepsTheVerdictButNotItsTargetCurve(t *testing.T) {
	st := newStub(t)
	verdict := map[string]any{"quality": map[string]any{"grade": "good", "summary": "Readable from 40 Hz to 8 kHz."},
		"target": map[string]any{"id": "flat", "db": make([]float64, 240)}, "checks": map[string]any{"sum": map[string]any{"summary": "ok"}}}
	sess := map[string]any{"id": "x", "states": []any{map[string]any{"key": "k", "verdict": verdict}}}
	b, _ := json.Marshal(map[string]any{"session": sess})
	st.answer("GET /api/live", 200, string(b))
	cs := connect(t, st, mcpserver.Read)
	_, text := callTool(t, cs, "odx_live_status", map[string]any{})
	if !strings.Contains(text, "Readable from 40 Hz") || !strings.Contains(text, `"flat"`) || strings.Contains(text, `"db"`) {
		t.Fatalf("%.400s", text)
	}
}
