package gateway_test

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/measure"
)

// highPassImpulse is a speaker's impulse at 1 m as far as its bass goes: a second-order high-pass at fc (RBJ, Q 0.707),
// 48 kHz, its peak a few ms in.
func highPassImpulse(fc float64) []float64 {
	w := 2 * math.Pi * fc / 48000
	alpha := math.Sin(w) / (2 * 0.7071)
	cw := math.Cos(w)
	b0, b1, b2 := (1+cw)/2, -(1 + cw), (1+cw)/2
	a0, a1, a2 := 1+alpha, -2*cw, 1-alpha
	h := make([]float64, 48000)
	var x1, x2, y1, y2 float64
	for n := range h {
		x := 0.0
		if n == 200 {
			x = 1
		}
		y := (b0*x + b1*x1 + b2*x2 - a1*y1 - a2*y2) / a0
		x2, x1, y2, y1 = x1, x, y1, y
		h[n] = y
	}
	return h
}

// putSpeaker stores a 1 m speaker sweep of a whole side, analysed (its noise floor well under its peak).
func putSpeaker(t *testing.T, dir, id string, ch int, at time.Time, h []float64) {
	t.Helper()
	m := gateway.Measurement{ID: id, Name: id, Channel: ch, LevelDB: -32, At: at, FS: 48000, H: h,
		Analysis: measure.Analysis{NoiseDB: -70}, Context: &gateway.MeasureContext{Purpose: "design", Subject: "speaker", Chain: gateway.ChainFlat, EQ: gateway.EQUnverified}}
	b, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, id+".json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

type rollOffReport struct {
	RollOff struct {
		Hz     *float64 `json:"hz"`
		FromHz *float64 `json:"fromHz"`
		Source string   `json:"source"`
		Sides  map[string]struct {
			Hz     *float64 `json:"hz"`
			Source string   `json:"source"`
			IDs    []string `json:"ids"`
		} `json:"sides"`
	} `json:"rollOff"`
	Tolerances      []map[string]float64 `json:"tolerances"`
	BelowTolerances []map[string]float64 `json:"belowTolerances"`
	Sides           []struct {
		Channel string `json:"channel"`
		Pass    bool   `json:"pass"`
		Bands   []struct {
			Hz float64 `json:"hz"`
		} `json:"bands"`
		BelowBands []struct {
			Hz          float64 `json:"hz"`
			DeviationDB float64 `json:"deviationDb"`
		} `json:"belowBands"`
	} `json:"sides"`
	LR      []map[string]any `json:"lr"`
	Summary []string         `json:"summary"`
}

func getRollOff(t *testing.T, h *harness, q string) rollOffReport {
	t.Helper()
	code, _, b := h.raw("GET", "/api/validate?"+q)
	if code != 200 {
		t.Fatalf("validate %s: %d %s", q, code, b)
	}
	var r rollOffReport
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// The scored range starts at the speakers' low-frequency roll-off (their −6 dB point against the 300–600 Hz level, from
// the newest 1 m speaker sweep of each side), rounded to a third-octave band; the bands under it are reported apart
// and never decide the verdict. From a design review of real results: "both worst misses are at 25 Hz, below where the
// speakers roll off".
func TestValidationScoresFromTheSpeakersRollOff(t *testing.T) {
	t0 := time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)
	// An older pair rolling off at 80 Hz and a newer at 45 Hz (−6 dB near 37 Hz).
	h := startValidationWith(t, func(dir string) {
		putSpeaker(t, dir, "spkOldL", -1, t0, highPassImpulse(80))
		putSpeaker(t, dir, "spkOldR", -2, t0, highPassImpulse(80))
		putSpeaker(t, dir, "spkNewL", -1, t0.Add(time.Hour), highPassImpulse(45))
		putSpeaker(t, dir, "spkNewR", -2, t0.Add(time.Hour), highPassImpulse(45))
	})

	r := getRollOff(t, h, "left=vL1,vL2&right=vR1,vR2")
	if r.RollOff.Source != "speaker" || r.RollOff.Hz == nil || *r.RollOff.Hz < 33 || *r.RollOff.Hz > 40 {
		t.Fatalf("roll-off %+v", r.RollOff)
	}
	if r.RollOff.FromHz == nil || *r.RollOff.FromHz != 40 && *r.RollOff.FromHz != 31.5 {
		t.Fatalf("scored from %v", r.RollOff.FromHz)
	}
	from := *r.RollOff.FromHz
	if l := r.RollOff.Sides["L"]; l.Source != "speaker" || len(l.IDs) != 1 || l.IDs[0] != "spkNewL" {
		t.Fatalf("left roll-off from %+v", l)
	}
	if r.Tolerances[0]["lowHz"] != from || len(r.BelowTolerances) != 1 || r.BelowTolerances[0]["lowHz"] != 25 {
		t.Fatalf("tolerances %v below %v", r.Tolerances, r.BelowTolerances)
	}
	for _, s := range r.Sides {
		if s.Bands[0].Hz != from || len(s.BelowBands) == 0 || s.BelowBands[0].Hz != 25 || s.BelowBands[len(s.BelowBands)-1].Hz >= from {
			t.Fatalf("%s: scored from %g, below %+v", s.Channel, s.Bands[0].Hz, s.BelowBands)
		}
	}
	if r.LR[0]["hz"].(float64) != from {
		t.Errorf("left against right scored from %v", r.LR[0]["hz"])
	}
	text := strings.Join(r.Summary, "\n")
	if !strings.Contains(r.Summary[0], "–500 Hz") || strings.Contains(r.Summary[0], "25–500 Hz") {
		t.Errorf("the verdict still names 25 Hz: %q", r.Summary[0])
	}
	if !strings.Contains(text, "below the speakers' range") {
		t.Errorf("no below-range line:\n%s", text)
	}

	// An archived sweep does not count: with the 45 Hz pair archived, the 80 Hz pair rules.
	for _, id := range []string{"spkNewL", "spkNewR"} {
		if code, b := h.do("PATCH", "/api/measure/"+id, `{"archived":true}`); code != 200 {
			t.Fatalf("archive %s: %d %v", id, code, b)
		}
	}
	r = getRollOff(t, h, "left=vL1&right=vR1")
	if r.RollOff.FromHz == nil || *r.RollOff.FromHz < 63 || *r.RollOff.FromHz > 80 {
		t.Fatalf("with the newest archived, scored from %v (%+v)", r.RollOff.FromHz, r.RollOff)
	}

	// Given by hand, or turned off.
	r = getRollOff(t, h, "left=vL1&rollOff=50")
	if r.RollOff.Source != "given" || *r.RollOff.FromHz != 50 || r.Sides[0].Bands[0].Hz != 50 {
		t.Fatalf("rollOff=50: %+v, first band %v", r.RollOff, r.Sides[0].Bands[0])
	}
	r = getRollOff(t, h, "left=vL1&rollOff=off")
	if r.RollOff.Source != "off" || r.RollOff.FromHz != nil || r.Sides[0].Bands[0].Hz != 25 || len(r.Sides[0].BelowBands) != 0 || len(r.BelowTolerances) != 0 {
		t.Fatalf("rollOff=off: %+v", r.RollOff)
	}
	for _, bad := range []string{"rollOff=5", "rollOff=abc", "rollOff=30000"} {
		if code, _, b := h.raw("GET", "/api/validate?left=vL1&"+bad); code != 400 {
			t.Errorf("%s: %d %s", bad, code, b)
		}
	}
}

// Without a speaker sweep the roll-off comes from the validation measurements themselves, with the EQ they played
// through taken back out by its model (the seat's EQ-off response).
func TestValidationRollOffFallsBackToTheSeatWithoutEQ(t *testing.T) {
	h := startValidationWith(t, func(dir string) {
		// A seat take that rolls off at 45 Hz (−6 dB near 37 Hz), through the profile with no EQ bands.
		putMeasurement(t, dir, "hpL", -1, time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC), highPassImpulse(45),
			&gateway.MeasureContext{Purpose: "validation", Subject: "seat", Profile: "listening room", EQSet: "off", Chain: gateway.ChainProfile, EQ: gateway.EQApplied})
	})
	r := getRollOff(t, h, "left=hpL")
	if l := r.RollOff.Sides["L"]; r.RollOff.Source != "seat" || r.RollOff.Hz == nil || *r.RollOff.Hz < 33 || *r.RollOff.Hz > 40 || l.Source != "seat" || len(l.IDs) != 1 {
		t.Fatalf("roll-off %+v", r.RollOff)
	}
	// The room's own takes have no roll-off above 20 Hz: each side still says the seat was read, and the report's
	// source that none was found.
	r = getRollOff(t, h, "left=vL1,vL2&right=vR1")
	if r.RollOff.Hz == nil && r.RollOff.Source != "none" || r.RollOff.Hz != nil && r.RollOff.Source != "seat" {
		t.Fatalf("roll-off %+v", r.RollOff)
	}
	if l := r.RollOff.Sides["L"]; l.Source != "seat" || len(l.IDs) != 2 {
		t.Fatalf("left %+v", l)
	}
	// Whatever it found, the scored range and the bands below it meet without a gap or an overlap.
	for _, s := range r.Sides {
		if n := len(s.BelowBands); n > 0 && s.BelowBands[n-1].Hz >= s.Bands[0].Hz {
			t.Fatalf("%s: below %+v overlaps scored from %g", s.Channel, s.BelowBands, s.Bands[0].Hz)
		}
	}
}
