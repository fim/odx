package gateway_test

import (
	"encoding/base64"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/gateway"
)

// storeFixtureMeasurements writes the author's 2026-11-08 speaker measurements into dir as stored measurements.
func storeFixtureMeasurements(t *testing.T, dir string) {
	t.Helper()
	b, err := os.ReadFile("../../fixtures/measure-impulse-2026-11-08.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Left, Right struct {
			Channel int       `json:"channel"`
			H       []float64 `json:"h"`
		}
	}
	if err := json.Unmarshal(b, &fx); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for id, side := range map[string]struct {
		Channel int
		H       []float64
	}{"fix-left": {fx.Left.Channel, fx.Left.H}, "fix-right": {fx.Right.Channel, fx.Right.H}, "fix-nogate": {fx.Left.Channel, fx.Left.H}} {
		m := gateway.Measurement{ID: id, Name: id, Channel: side.Channel, LevelDB: -32, At: time.Now(), FS: 48000, H: side.H}
		if id != "fix-nogate" {
			m.Analysis.GateMs = 3.15
		}
		m.Analysis.PeakIndex = 144
		doc, _ := json.Marshal(m)
		if err := os.WriteFile(filepath.Join(dir, id+".json"), doc, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCorrectionPreviewDesignsWithoutTheUnit(t *testing.T) {
	dir := t.TempDir()
	storeFixtureMeasurements(t, dir)
	h, _ := startMeasuring(t, dir)
	code, out := h.do("POST", "/api/correct/preview", `{"left":"fix-left","right":"fix-right","params":{"gateMs":3.2,"maxHz":20000,"boostDb":3,"cutDb":20}}`)
	if code != 200 {
		t.Fatalf("preview: %d %v", code, out)
	}
	sides, _ := out["sides"].([]any)
	if len(sides) != 2 {
		t.Fatalf("sides %v", out)
	}
	left := sides[0].(map[string]any)
	if left["measurement"] != "fix-left" || left["output"] != 2.0 || left["lowHz"].(float64) < 312 || left["lowHz"].(float64) > 313 {
		t.Fatalf("left side %v", left)
	}
	for _, key := range []string{"measured", "corrected", "gain"} {
		if pts, _ := left[key].([]any); len(pts) < 100 {
			t.Fatalf("%s has %d points", key, len(pts))
		}
	}
	if len(h.unit.imported) != 0 {
		t.Fatal("a preview reached the unit")
	}

	if code, _ := h.do("POST", "/api/correct/preview", `{"left":"nope","params":{"gateMs":3.2,"maxHz":20000,"boostDb":3,"cutDb":20}}`); code != 404 {
		t.Fatalf("unknown measurement: %d", code)
	}
	if code, _ := h.do("POST", "/api/correct/preview", `{"params":{"gateMs":3.2,"maxHz":20000,"boostDb":3,"cutDb":20}}`); code != 400 {
		t.Fatalf("no sides: %d", code)
	}
	if code, _ := h.do("POST", "/api/correct/preview", `{"left":"fix-left","right":"fix-right","outputs":{"left":2,"right":2},"params":{"gateMs":3.2,"maxHz":20000,"boostDb":3,"cutDb":20}}`); code != 400 {
		t.Fatalf("shared output: %d", code)
	}
	if code, _ := h.do("POST", "/api/correct/preview", `{"left":"fix-left","params":{"gateMs":3.2,"maxHz":20000,"boostDb":3,"cutDb":20,"smoothOctaves":5000}}`); code != 400 {
		t.Fatalf("absurd smoothing: %d", code)
	}
	// The smoothing reaches the design: 1/3 octave flattens the measured curve the preview shows.
	roughness := func(body string) float64 {
		t.Helper()
		code, out := h.do("POST", "/api/correct/preview", body)
		sides, _ := out["sides"].([]any)
		if code != 200 || len(sides) != 1 {
			t.Fatalf("preview %s: %d %v", body, code, out)
		}
		pts := sides[0].(map[string]any)["measured"].([]any)
		var r float64
		for i := 1; i < len(pts); i++ {
			r += math.Abs(pts[i].(map[string]any)["db"].(float64) - pts[i-1].(map[string]any)["db"].(float64))
		}
		return r
	}
	fine := roughness(`{"left":"fix-left","params":{"gateMs":3.2,"maxHz":20000,"boostDb":3,"cutDb":20}}`)
	coarse := roughness(`{"left":"fix-left","params":{"gateMs":3.2,"maxHz":20000,"boostDb":3,"cutDb":20,"smoothOctaves":0.333,"linearPhase":true}}`)
	if !(coarse < fine*0.8) {
		t.Fatalf("smoothOctaves 1/3 did not smooth the design: roughness %.1f, default %.1f", coarse, fine)
	}
	// An explicit output 0 is a real request (sub left), not "use the default".
	code, out = h.do("POST", "/api/correct/preview", `{"left":"fix-left","outputs":{"left":0,"right":0},"params":{"gateMs":3.2,"maxHz":20000,"boostDb":3,"cutDb":20}}`)
	if sides, _ := out["sides"].([]any); code != 200 || sides[0].(map[string]any)["output"] != 0.0 {
		t.Fatalf("explicit output 0: %d %v", code, out)
	}
	// A window of 0 means "the one the measurement is shown with", which falls back to 5 ms when its analysis found
	// no reflection (fix-nogate has GateMs 0).
	code, out = h.do("POST", "/api/correct/preview", `{"left":"fix-nogate","params":{"maxHz":20000,"boostDb":3,"cutDb":20}}`)
	if sides, _ := out["sides"].([]any); code != 200 || math.Abs(sides[0].(map[string]any)["lowHz"].(float64)-200) > 1 {
		t.Fatalf("default window: %d %v", code, out)
	}
}

func TestCorrectionInstallImportsAProfileWithTheFiltersInPlace(t *testing.T) {
	dir := t.TempDir()
	storeFixtureMeasurements(t, dir)
	h, _ := startMeasuring(t, dir)
	code, out := h.do("POST", "/api/correct/install", `{"left":"fix-left","right":"fix-right","name":"maple ours","params":{"gateMs":3.2,"maxHz":20000,"boostDb":3,"cutDb":20}}`)
	if code != 200 {
		t.Fatalf("install: %d %v", code, out)
	}
	if len(h.unit.imported) != 1 {
		t.Fatalf("%d imports reached the unit", len(h.unit.imported))
	}
	var doc struct {
		ProfileName string `json:"profileName"`
		Fir         struct {
			Wav      string  `json:"wav"`
			MaxCoeff float64 `json:"maxCoeff"`
		} `json:"fir"`
		FirBypass struct{ Wav string } `json:"firBypass"`
	}
	if err := json.Unmarshal([]byte(h.unit.imported[0]), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.ProfileName != "maple ours" {
		t.Fatalf("profile name %q", doc.ProfileName)
	}
	b, _ := base64.StdEncoding.DecodeString(doc.Fir.Wav)
	f, err := fir.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	if f.Taps() != 4096 || f.Channels[2][240] == 0 || f.Channels[3][240] == 0 || f.Channels[6][240] != 0 {
		t.Fatalf("filters not where they belong: taps %d, ch2 %v ch3 %v ch6 %v", f.Taps(), f.Channels[2][240], f.Channels[3][240], f.Channels[6][240])
	}
	// The preview's gain is what was installed: the realised filter's magnitude, not the design it approximates.
	_, prev := h.do("POST", "/api/correct/preview", `{"left":"fix-left","right":"fix-right","params":{"gateMs":3.2,"maxHz":20000,"boostDb":3,"cutDb":20}}`)
	sideL := prev["sides"].([]any)[0].(map[string]any)
	installed, _ := fir.ParseScaled(b, doc.Fir.MaxCoeff)
	for _, p := range sideL["gain"].([]any) {
		pt := p.(map[string]any)
		if d := pt["db"].(float64) - installed.MagnitudeDB(2, pt["hz"].(float64)); math.Abs(d) > 0.02 {
			t.Fatalf("preview gain at %.0f Hz is %.2f dB off the installed filter", pt["hz"].(float64), d)
		}
	}
	if _, ok := sideL["aheadLossDb"].(float64); !ok {
		t.Fatalf("the preview does not report the energy lost ahead of the lobe: %v", sideL["aheadLossDb"])
	}
	if doc.FirBypass.Wav == "" {
		t.Fatal("no bypass")
	}

	// Installing again under the same name is refused before the unit is involved.
	h.waitFor(func(s gateway.Snapshot) bool {
		for _, p := range s.Profiles {
			if p.Name == "maple ours" {
				return true
			}
		}
		return false
	})
	if code, _ := h.do("POST", "/api/correct/install", `{"left":"fix-left","name":"maple ours","params":{"gateMs":3.2,"maxHz":20000,"boostDb":3,"cutDb":20}}`); code != 409 {
		t.Fatalf("duplicate name: %d", code)
	}
	if code, _ := h.do("POST", "/api/correct/install", `{"left":"fix-left","name":"x","params":{"gateMs":3.2,"maxHz":20000,"boostDb":3,"cutDb":20}}`); code != 400 {
		t.Fatalf("one-character name: %d", code)
	}
	if len(h.unit.imported) != 1 {
		t.Fatal("a refused install reached the unit")
	}
}
