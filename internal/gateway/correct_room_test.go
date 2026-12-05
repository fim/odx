package gateway_test

import (
	"encoding/base64"
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/correct"
	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/unit"
)

// startRoomCorrection stores the author's 2026-11-08 seat sweeps (taken through a speaker correction) in the contexts
// the room engine reads, and serves "listening room" as a speaker correction (our design for the same speakers on
// outputs 2 and 3). It returns the harness and the speaker correction's filters by output.
func startRoomCorrection(t *testing.T) (*harness, map[int][]float32) {
	t.Helper()
	b, err := os.ReadFile("../../fixtures/room-impulse-2026-11-08.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct{ Left, Right []float64 }
	if err := json.Unmarshal(b, &fx); err != nil {
		t.Fatal(err)
	}
	b, err = os.ReadFile("../../fixtures/measure-impulse-2026-11-08.json")
	if err != nil {
		t.Fatal(err)
	}
	var mi struct {
		Left, Right struct{ H []float64 }
	}
	if err := json.Unmarshal(b, &mi); err != nil {
		t.Fatal(err)
	}
	speaker := map[int][]float32{}
	for out, sh := range map[int][]float64{2: mi.Left.H, 3: mi.Right.H} {
		f, err := correct.Design(sh, 48000, correct.Params{GateMs: 3.2, MaxHz: 20000, BoostDB: 3, CutDB: 20})
		if err != nil {
			t.Fatal(err)
		}
		speaker[out] = f.Taps
	}
	dir := t.TempDir()
	at := time.Date(2026, 11, 8, 20, 0, 0, 0, time.UTC)
	through := func() *gateway.MeasureContext {
		return &gateway.MeasureContext{Purpose: "design", Subject: "seat", Profile: "listening room", EQSet: "off", Chain: gateway.ChainProfile, EQ: gateway.EQApplied}
	}
	moved := func(h []float64, by int, gain float64) []float64 { // another mic position: a little later and quieter
		out := make([]float64, len(h))
		for i := range h {
			if i >= by {
				out[i] = h[i-by] * gain
			}
		}
		return out
	}
	putMeasurement(t, dir, "seat-left", -1, at, fx.Left, through())
	putMeasurement(t, dir, "seat-right", -2, at, fx.Right, through())
	putMeasurement(t, dir, "seat-left-2", -1, at, moved(fx.Left, 7, 0.9), through())
	putMeasurement(t, dir, "seat-left-flat", -1, at, fx.Left,
		&gateway.MeasureContext{Purpose: "design", Profile: "listening room", EQSet: "off", Chain: gateway.ChainFlat, EQ: gateway.EQUnverified, Outputs: []int{2}})
	putMeasurement(t, dir, "seat-left-import", -1, at, fx.Left, nil)
	eq := through()
	eq.EQSet, eq.Bands = "custom", []unit.Band{{Channel: "L", Fc: 40, DB: -4, Q: 4}}
	putMeasurement(t, dir, "seat-left-eq", -1, at, fx.Left, eq)
	bypassed := through()
	bypassed.Bypassed = true
	putMeasurement(t, dir, "seat-left-bypassed", -1, at, fx.Left, bypassed)

	h, _ := startMeasuring(t, dir)
	doc, err := correct.Profile(speaker, 48000)
	if err != nil {
		t.Fatal(err)
	}
	h.unit.mu.Lock()
	h.unit.profileDocs = map[string]map[string]any{"listening room": doc}
	h.unit.mu.Unlock()
	return h, speaker
}

func side0(t *testing.T, out map[string]any) map[string]any {
	t.Helper()
	sides, _ := out["sides"].([]any)
	if len(sides) == 0 {
		t.Fatalf("no sides: %v", out)
	}
	return sides[0].(map[string]any)
}

// The room engine designs from seat sweeps, stacked on the speaker correction they were measured through, and
// shows it against the target, without touching the unit.
func TestRoomCorrectionPreview(t *testing.T) {
	h, _ := startRoomCorrection(t)
	code, out := h.do("POST", "/api/correct/preview", `{"engine":"room","left":"seat-left","right":"seat-right"}`)
	if code != 200 {
		t.Fatalf("preview: %d %v", code, out)
	}
	sides := out["sides"].([]any)
	if len(sides) != 2 {
		t.Fatalf("%d sides", len(sides))
	}
	for i, s := range sides {
		side := s.(map[string]any)
		room, _ := side["room"].(map[string]any)
		if side["engine"] != "room" || room == nil || room["base"] != "listening room" || side["output"] != float64(2+i) {
			t.Fatalf("side %d: %v", i, side)
		}
		for _, key := range []string{"measured", "corrected", "gain", "target"} {
			if pts, _ := side[key].([]any); len(pts) < 100 {
				t.Fatalf("side %d: %s has %d points", i, key, len(pts))
			}
		}
		if notes, _ := side["notes"].([]any); len(notes) == 0 || !strings.Contains(notes[0].(string), "listening room") {
			t.Errorf("side %d: no note on what it stacks on: %v", i, side["notes"])
		}
		if room["phase"] != nil {
			t.Errorf("side %d: the phase correction is off by default", i)
		}
	}
	if len(h.unit.imported) != 0 {
		t.Fatal("a preview reached the unit")
	}

	// More positions, and the phase correction, with settings of their own.
	code, out = h.do("POST", "/api/correct/preview", `{"engine":"room","left":"seat-left","room":{"positions":{"left":["seat-left-2"]},"highHz":400,"boostDb":2,"target":{"id":"harman2013"},"phase":{"on":true,"lowHz":120}}}`)
	if code != 200 {
		t.Fatalf("preview with positions and phase: %d %v", code, out)
	}
	room := side0(t, out)["room"].(map[string]any)
	if pos, _ := room["positions"].([]any); len(pos) != 2 {
		t.Errorf("positions %v", room["positions"])
	}
	phase, _ := room["phase"].(map[string]any)
	if phase == nil || phase["strength"] == nil || phase["preRing"] == nil {
		t.Errorf("phase %v", room["phase"])
	}
	for _, pt := range side0(t, out)["gain"].([]any) {
		if p := pt.(map[string]any); p["db"].(float64) > 2.5 {
			t.Fatalf("gain %.2f dB at %.0f Hz past the 2 dB boost", p["db"], p["hz"])
		}
	}

	// Measured with no correction in the path: the room filter alone (it replaces the speaker correction).
	code, out = h.do("POST", "/api/correct/preview", `{"engine":"room","left":"seat-left-flat"}`)
	if code != 200 || side0(t, out)["room"].(map[string]any)["base"] != "" {
		t.Fatalf("flat: %d %v", code, out)
	}
	code, out = h.do("POST", "/api/correct/preview", `{"engine":"room","left":"seat-left-bypassed"}`)
	if code != 200 || side0(t, out)["room"].(map[string]any)["base"] != "" {
		t.Fatalf("through the bypass: %d %v", code, out)
	}
}

func TestRoomCorrectionRefusesWhatItCannotDesignFor(t *testing.T) {
	h, _ := startRoomCorrection(t)
	for name, c := range map[string]struct {
		body string
		code int
		says string
	}{
		"unknown chain":          {`{"engine":"room","left":"seat-left-import"}`, 400, "base"},
		"base none over profile": {`{"engine":"room","left":"seat-left","room":{"base":"none"}}`, 400, "listening room"},
		"bad base":               {`{"engine":"room","left":"seat-left","room":{"base":"other"}}`, 400, "base"},
		"eq on":                  {`{"engine":"room","left":"seat-left-eq"}`, 400, "EQ"},
		"speaker params":         {`{"engine":"room","left":"seat-left","params":{"gateMs":3.2}}`, 400, "params"},
		"room without engine":    {`{"left":"seat-left","params":{"gateMs":3.2,"maxHz":20000,"boostDb":3,"cutDb":20},"room":{}}`, 400, "room"},
		"boost":                  {`{"engine":"room","left":"seat-left","room":{"boostDb":9}}`, 400, "boost"},
		"unknown position":       {`{"engine":"room","left":"seat-left","room":{"positions":{"left":["nope"]}}}`, 404, "nope"},
		"positions, no side":     {`{"engine":"room","left":"seat-left","room":{"positions":{"right":["seat-right"]}}}`, 400, "right"},
		"mixed bases":            {`{"engine":"room","left":"seat-left","room":{"positions":{"left":["seat-left-flat"]}}}`, 400, "through"},
		"a position twice":       {`{"engine":"room","left":"seat-left","room":{"positions":{"left":["seat-left-2","seat-left-2"]}}}`, 400, "twice"},
		"the main seat again":    {`{"engine":"room","left":"seat-left","room":{"positions":{"left":["seat-left"]}}}`, 400, "twice"},
	} {
		code, out := h.do("POST", "/api/correct/preview", c.body)
		msg, _ := out["error"].(string)
		if code != c.code || !strings.Contains(msg, c.says) {
			t.Errorf("%s: %d %q", name, code, msg)
		}
	}
	// The import is fine once it is said to be of the uncorrected speaker.
	if code, out := h.do("POST", "/api/correct/preview", `{"engine":"room","left":"seat-left-import","room":{"base":"none"}}`); code != 200 {
		t.Errorf("import, base none: %d %v", code, out)
	}
}

// Install goes the one way every correction goes: the profile from correct.Profile through the upload rules. The
// filter on the output is the product of the speaker correction and the room filter.
func TestRoomCorrectionInstallsTheProduct(t *testing.T) {
	h, speaker := startRoomCorrection(t)
	code, out := h.do("POST", "/api/correct/install", `{"engine":"room","left":"seat-left","name":"listening room with room"}`)
	if code != 200 {
		t.Fatalf("install: %d %v", code, out)
	}
	if len(h.unit.imported) != 1 {
		t.Fatalf("%d imports", len(h.unit.imported))
	}
	var doc struct {
		Fir struct {
			Wav      string  `json:"wav"`
			MaxCoeff float64 `json:"maxCoeff"`
		} `json:"fir"`
	}
	if err := json.Unmarshal([]byte(h.unit.imported[0]), &doc); err != nil {
		t.Fatal(err)
	}
	raw, _ := base64.StdEncoding.DecodeString(doc.Fir.Wav)
	installed, err := fir.ParseScaled(raw, doc.Fir.MaxCoeff)
	if err != nil {
		t.Fatal(err)
	}
	_, prev := h.do("POST", "/api/correct/preview", `{"engine":"room","left":"seat-left"}`)
	sp := &fir.FIR{Rate: 48000, Channels: [][]float32{speaker[2]}}
	for _, p := range side0(t, prev)["gain"].([]any) {
		pt := p.(map[string]any)
		hz := pt["hz"].(float64)
		if hz < 30 || hz > 16000 {
			continue
		}
		if d := installed.MagnitudeDB(2, hz) - (sp.MagnitudeDB(0, hz) + pt["db"].(float64)); math.Abs(d) > 0.5 {
			t.Fatalf("%.0f Hz: installed %.2f dB off the speaker correction plus the room gain", hz, d)
		}
	}
	if installed.MagnitudeDB(6, 1000) > -100 {
		t.Fatal("a tweeter output carries the room correction")
	}
}
