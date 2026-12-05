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
)

func floats(t *testing.T, v any) []float64 {
	t.Helper()
	xs, ok := v.([]any)
	if !ok {
		t.Fatalf("not an array: %v", v)
	}
	out := make([]float64, len(xs))
	for i, x := range xs {
		out[i] = x.(float64)
	}
	return out
}

func rows(t *testing.T, v any) [][]float64 {
	t.Helper()
	var out [][]float64
	for _, r := range v.([]any) {
		out = append(out, floats(t, r))
	}
	return out
}

// nearest is the index of the frequency closest to f.
func nearest(freqs []float64, f float64) int {
	best := 0
	for i, v := range freqs {
		if math.Abs(math.Log(v/f)) < math.Abs(math.Log(freqs[best]/f)) {
			best = i
		}
	}
	return best
}

func analysisHarness(t *testing.T) *harness {
	dir := t.TempDir()
	storeRoomSweeps(t, dir)
	h, _ := startMeasuring(t, dir)
	return h
}

func TestWaterfallOfASeatSweep(t *testing.T) {
	h := analysisHarness(t)
	code, out := h.do("GET", "/api/measure/room-left/waterfall", "")
	if code != 200 {
		t.Fatalf("waterfall: %d %v", code, out)
	}
	freqs, times, db := floats(t, out["freqs"]), floats(t, out["times"]), rows(t, out["db"])
	if len(freqs) != 200 || freqs[0] != 15 || freqs[len(freqs)-1] != 500 {
		t.Fatalf("freqs %d from %v to %v", len(freqs), freqs[0], freqs[len(freqs)-1])
	}
	if len(times) != 41 || len(db) != 41 || times[1] != 5 {
		t.Fatalf("%d times, step %v", len(times), times[1])
	}
	mx := -1e9
	for _, v := range db[0] {
		mx = math.Max(mx, v)
	}
	if mx != 0 {
		t.Fatalf("t0 slice peaks at %v dB, want 0 (its own reference)", mx)
	}
	if out["id"] != "room-left" || out["eq"] != nil {
		t.Fatalf("id %v, eq %v", out["id"], out["eq"])
	}
	// The speaker view of the same sweep: 200 Hz–20 kHz over a short window.
	if code, sp := h.do("GET", "/api/measure/room-left/waterfall?preset=speaker", ""); code != 200 || floats(t, sp["freqs"])[0] != 200 {
		t.Fatalf("speaker preset: %d %v", code, sp["freqs"])
	}
}

func TestWaterfallWithASavedEQSet(t *testing.T) {
	h := analysisHarness(t)
	if code, out := h.do("PUT", "/api/peq/sets/cuts", `{"bands":[{"Fc":40,"dB":-8,"Q":4,"channel":"L"},{"Fc":90,"dB":-8,"Q":5,"channel":"R"}]}`); code != 200 {
		t.Fatalf("save set: %d %v", code, out)
	}
	_, plain := h.do("GET", "/api/measure/room-left/waterfall", "")
	code, eq := h.do("GET", "/api/measure/room-left/waterfall?eq=cuts", "")
	if code != 200 {
		t.Fatalf("waterfall with EQ: %d %v", code, eq)
	}
	info := eq["eq"].(map[string]any)
	bands := info["bands"].([]any)
	if info["name"] != "cuts" || len(bands) != 1 || bands[0].(map[string]any)["Fc"] != 40.0 {
		t.Fatalf("applied %v: the left sweep takes only the left band", info)
	}
	if eq["refDb"] != plain["refDb"] {
		t.Fatalf("reference %v with EQ, %v without: both must read against the measurement's own", eq["refDb"], plain["refDb"])
	}
	freqs := floats(t, plain["freqs"])
	k := nearest(freqs, 40)
	before, after := rows(t, plain["db"])[0][k], rows(t, eq["db"])[0][k]
	if after > before-5 {
		t.Fatalf("40 Hz: %.1f dB without EQ, %.1f with an 8 dB cut", before, after)
	}
	if far := nearest(freqs, 300); math.Abs(rows(t, plain["db"])[0][far]-rows(t, eq["db"])[0][far]) > 0.5 {
		t.Fatal("300 Hz moved: the cuts are at 40 and 90 Hz")
	}
	_, right := h.do("GET", "/api/measure/room-right/waterfall?eq=cuts", "")
	if b := right["eq"].(map[string]any)["bands"].([]any); len(b) != 1 || b[0].(map[string]any)["Fc"] != 90.0 {
		t.Fatalf("right side took %v", b)
	}
	if code, _ := h.do("GET", "/api/measure/room-left/waterfall?eq=nope", ""); code != 404 {
		t.Fatalf("unknown set: %d", code)
	}
}

func TestEQOnTheUnitIsSimulated(t *testing.T) {
	h := analysisHarness(t)
	if code, _ := h.do("PUT", "/api/peq", `{"bands":[{"Fc":40,"dB":-6,"Q":4}]}`); code != 200 {
		t.Fatal("PUT /api/peq")
	}
	h.waitFor(func(s gateway.Snapshot) bool { return len(s.PEQ) == 1 })
	code, out := h.do("GET", "/api/measure/room-right/detail?eq=unit", "")
	if code != 200 {
		t.Fatalf("detail: %d %v", code, out)
	}
	info := out["eq"].(map[string]any)
	if info["name"] != "unit" || len(info["bands"].([]any)) != 1 {
		t.Fatalf("eq %v: a band for both channels applies to the right side too", info)
	}
}

func TestDetailSpectrogramResponseAndDecay(t *testing.T) {
	h := analysisHarness(t)
	code, d := h.do("GET", "/api/measure/room-left/detail?gate=50&lo=20&hi=20000&points=120", "")
	if code != 200 {
		t.Fatalf("detail: %d %v", code, d)
	}
	for _, k := range []string{"magDb", "phaseDeg", "groupDelayMs"} {
		if n := len(floats(t, d[k])); n != 120 {
			t.Fatalf("%s has %d points", k, n)
		}
	}
	if d["gateMs"] != 50.0 || len(floats(t, d["step"])) == 0 || d["delayMs"].(float64) < 2 {
		t.Fatalf("detail %v %v", d["gateMs"], d["delayMs"])
	}
	// Without a gate the measurement's own analysis gate is used, as GET /api/measure/{id} does.
	if code, d := h.do("GET", "/api/measure/room-left/detail", ""); code != 200 || d["gateMs"].(float64) <= 0 {
		t.Fatalf("default gate: %d %v", code, d["gateMs"])
	}

	code, s := h.do("GET", "/api/measure/room-left/spectrogram", "")
	if code != 200 {
		t.Fatalf("spectrogram: %d %v", code, s)
	}
	if len(floats(t, s["times"])) != 60 || len(floats(t, s["freqs"])) > 200 {
		t.Fatalf("spectrogram grid %v × %v", len(floats(t, s["times"])), len(floats(t, s["freqs"])))
	}

	code, r := h.do("GET", "/api/measure/room-right/response?gate=300&smooth=0.1666667", "")
	if code != 200 || len(floats(t, r["db"])) != 200 || r["gateMs"] != 300.0 {
		t.Fatalf("response: %d %v", code, r)
	}

	// gate=max is the whole record after the peak, for near-field and seat sweeps whose length the client does not know.
	for _, view := range []string{"response", "detail"} {
		code, r := h.do("GET", "/api/measure/room-left/"+view+"?gate=max", "")
		if g, _ := r["gateMs"].(float64); code != 200 || g < 320 || g > 333.4 {
			t.Fatalf("%s gate=max: %d, gate %v", view, code, r["gateMs"])
		}
	}

	if code, _ := h.do("PUT", "/api/peq/sets/cuts", `{"bands":[{"Fc":40,"dB":-8,"Q":4}]}`); code != 200 {
		t.Fatal("save set")
	}
	code, dc := h.do("GET", "/api/measure/room-left/decay?fraction=3&eq=cuts", "")
	if code != 200 {
		t.Fatalf("decay: %d %v", code, dc)
	}
	before := dc["decay"].(map[string]any)
	after := dc["after"].(map[string]any)
	if len(before["bands"].([]any)) == 0 || len(before["bands"].([]any)) != len(after["bands"].([]any)) {
		t.Fatalf("decay bands before %v after %v", before["bands"], after["bands"])
	}
	if !strings.Contains(before["limitation"].(string), "ms") {
		t.Fatalf("limitation %q", before["limitation"])
	}
	if code, dc := h.do("GET", "/api/measure/room-left/decay", ""); code != 200 || dc["after"] != nil {
		t.Fatalf("decay without EQ: %d, after %v", code, dc["after"])
	}
}

// shortSweep is a seat measurement whose record ends tailMs after its peak: a decaying 60 Hz mode over a little noise.
func shortSweep(t *testing.T, dir, id string, tailMs float64) {
	t.Helper()
	const fs, pk = 48000, 144
	h := make([]float64, pk+int(tailMs*fs/1000))
	for i := pk; i < len(h); i++ {
		tt := float64(i-pk) / fs
		h[i] = math.Exp(-tt/0.05)*math.Sin(2*math.Pi*60*tt+0.3) + 1e-4*math.Sin(float64(i)*1.7)
	}
	h[pk] = 2 // the direct sound
	m := gateway.Measurement{ID: id, Name: id, Channel: -1, At: time.Now(), FS: fs, H: h}
	doc, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, id+".json"), doc, 0o644); err != nil {
		t.Fatal(err)
	}
}

// The room preset's windows end at 300 ms; a shorter record clamps that end, and the slice step shrinks with it so
// the slices still fit inside the window.
func TestTheRoomWaterfallDrawsAShortRecord(t *testing.T) {
	dir := t.TempDir()
	shortSweep(t, dir, "tail180", 180)
	shortSweep(t, dir, "tail50", 50.5)
	h, _ := startMeasuring(t, dir)
	for _, c := range []struct {
		id  string
		end float64
	}{{"tail180", 180}, {"tail50", 50}} {
		code, out := h.do("GET", "/api/measure/"+c.id+"/waterfall", "")
		if code != 200 {
			t.Fatalf("%s: %d %v", c.id, code, out)
		}
		times := floats(t, out["times"])
		if out["endMs"] != c.end || len(times) != 41 || times[len(times)-1] > 0.8*c.end {
			t.Fatalf("%s: end %v, %d slices, last at %v ms", c.id, out["endMs"], len(times), times[len(times)-1])
		}
	}
}

func TestDecayOfARecordTooShortIsABadRequest(t *testing.T) {
	dir := t.TempDir()
	shortSweep(t, dir, "blip", 3)
	h, _ := startMeasuring(t, dir)
	code, out := h.do("GET", "/api/measure/blip/decay", "")
	if msg, _ := out["error"].(string); code != 400 || !strings.Contains(msg, "ms") {
		t.Fatalf("decay of a 3 ms record: %d %v", code, out)
	}
}

// A band the unit accepts (up to 24 kHz) but the measurement's rate cannot carry is left out of the simulation and
// named in the reply, not a reason to refuse it.
func TestASimulatedBandAboveHalfTheSampleRateIsSkippedAndNamed(t *testing.T) {
	h := analysisHarness(t)
	if code, out := h.do("PUT", "/api/peq/sets/air", `{"bands":[{"Fc":40,"dB":-8,"Q":4},{"Fc":24000,"dB":-3,"Q":1}]}`); code != 200 {
		t.Fatalf("save set: %d %v", code, out)
	}
	code, out := h.do("GET", "/api/measure/room-left/response?eq=air", "")
	if code != 200 {
		t.Fatalf("response: %d %v", code, out)
	}
	info := out["eq"].(map[string]any)
	bands, _ := info["bands"].([]any)
	skipped, _ := info["skipped"].([]any)
	if len(bands) != 1 || bands[0].(map[string]any)["Fc"] != 40.0 || len(skipped) != 1 || skipped[0].(map[string]any)["Fc"] != 24000.0 {
		t.Fatalf("eq %v", info)
	}
}

func TestAnalysisRefusesBadParameters(t *testing.T) {
	h := analysisHarness(t)
	for _, path := range []string{
		"/api/measure/room-left/waterfall?slices=500",
		"/api/measure/room-left/waterfall?lo=abc",
		"/api/measure/room-left/waterfall?preset=disco",
		"/api/measure/room-left/waterfall?end=900",
		"/api/measure/room-left/spectrogram?window=0",
		"/api/measure/room-left/detail?gate=-1",
		"/api/measure/room-left/decay?fraction=2",
		"/api/measure/room-left/response?points=5000",
	} {
		if code, out := h.do("GET", path, ""); code != 400 {
			t.Errorf("%s: %d %v", path, code, out)
		}
	}
	if code, _ := h.do("GET", "/api/measure/nope/waterfall", ""); code != 404 {
		t.Fatalf("unknown measurement: %d", code)
	}
}
