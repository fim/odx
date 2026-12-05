package gateway_test

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// storeSweep writes a stored measurement for output ch and, with raw, its raw companion: one period of a unit-like
// sweep (20 Hz to 24 kHz exponential in one second) and the mic hearing it 3 ms late with 1 % second-order
// distortion.
func storeSweep(t *testing.T, dir, id string, ch int, raw bool) {
	t.Helper()
	const n, fs = 48000, 48000
	m := map[string]any{"id": id, "name": id, "channel": ch, "at": "2026-11-09T22:45:22Z", "fs": fs, "h": []float64{0, 0, 1, 0.5, 0}}
	b, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, id+".json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	if !raw {
		return
	}
	L := 1 / math.Log(1200)
	x := func(i int) float64 {
		i = (i%n + n) % n
		return math.Sin(2 * math.Pi * 20 * L * (math.Exp(float64(i)/fs/L) - 1))
	}
	chirp := make([]float64, n)
	mic := make([]float64, n)
	for i := range chirp {
		chirp[i] = 2147483647 * x(i)
		v := x(i - 144)
		mic[i] = 0.1 * 2147483648 * (v + 0.02*v*v)
	}
	b, _ = json.Marshal(map[string][]float64{"mic": mic, "chirp": chirp})
	if err := os.WriteFile(filepath.Join(dir, id+".raw"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDistortionFromTheRawCompanion(t *testing.T) {
	dir := t.TempDir()
	storeSweep(t, dir, "20261109-224522-ch2", 2, true)
	storeSweep(t, dir, "20261109-224939-ch3", 3, false)
	h, _ := startMeasuring(t, dir)

	code, d := h.do("GET", "/api/measure/20261109-224522-ch2/distortion?order=3&smooth=0.1666667", "")
	if code != 200 {
		t.Fatalf("distortion: %d %v", code, d)
	}
	if d["id"] != "20261109-224522-ch2" || d["fs"] != 48000.0 || d["smoothOct"] != 0.1666667 {
		t.Fatalf("header %v", d)
	}
	orders, _ := d["orders"].([]any)
	harm, _ := d["harmonics"].([]any)
	points, _ := d["points"].([]any)
	if len(orders) != 2 || len(harm) != 2 || len(points) < 100 {
		t.Fatalf("orders %v, %d harmonic IRs, %d points", orders, len(harm), len(points))
	}
	// x + 0.02·x² has an H2 of 1 % (-40 dB) at every frequency.
	var seen int
	for _, p := range points {
		p := p.(map[string]any)
		if hz := p["hz"].(float64); hz < 100 || hz > 5000 {
			continue
		}
		h2 := p["h"].([]any)[0].(float64)
		if math.Abs(h2+40) > 0.5 {
			t.Fatalf("H2 at %.0f Hz: %.2f dB", p["hz"], h2)
		}
		seen++
	}
	if seen == 0 {
		t.Fatal("no points between 100 Hz and 5 kHz")
	}

	// An imported or older measurement has no raw companion: say so, rather than a bare 404.
	code, e := h.do("GET", "/api/measure/20261109-224939-ch3/distortion", "")
	if msg, _ := e["error"].(string); code != 404 || !strings.Contains(msg, "raw") {
		t.Fatalf("no companion: %d %v", code, e)
	}
	if code, _ := h.do("GET", "/api/measure/nope/distortion", ""); code != 404 {
		t.Fatalf("unknown measurement: %d", code)
	}
	if code, _ := h.do("GET", "/api/measure/20261109-224522-ch2/distortion?order=20", ""); code != 400 {
		t.Fatalf("order 20: %d", code)
	}
	// A companion the analysis cannot use (here an 8-sample period, as the fake measurement server returns) is the
	// stored data's fault, not the request's.
	if err := os.WriteFile(filepath.Join(dir, "20261109-224939-ch3.raw"), []byte(`{"mic":[1,2,3,4,5,6,7,8],"chirp":[1,-1,1,-1,1,-1,1,-1]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, e := h.do("GET", "/api/measure/20261109-224939-ch3/distortion", ""); code != 422 {
		t.Fatalf("unusable companion: %d %v", code, e)
	}
}

func TestDistortionCompanionFaults(t *testing.T) {
	dir := t.TempDir()
	storeSweep(t, dir, "20261109-224522-ch2", 2, false)
	storeSweep(t, dir, "20261109-224939-ch3", 3, false)
	// Content that is not a raw companion is the stored data's fault: 422.
	if err := os.WriteFile(filepath.Join(dir, "20261109-224522-ch2.raw"), []byte("{truncated"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A companion that cannot be read at all is the gateway's storage: 500.
	if err := os.Mkdir(filepath.Join(dir, "20261109-224939-ch3.raw"), 0o755); err != nil {
		t.Fatal(err)
	}
	h, _ := startMeasuring(t, dir)
	if code, e := h.do("GET", "/api/measure/20261109-224522-ch2/distortion", ""); code != 422 {
		t.Fatalf("corrupt companion: %d %v", code, e)
	}
	if code, e := h.do("GET", "/api/measure/20261109-224939-ch3/distortion", ""); code != 500 {
		t.Fatalf("unreadable companion: %d %v", code, e)
	}
}

// The decoded companion and the order-independent analysis are kept per measurement, and dropped with it.
func TestDistortionIsCachedUntilDeleted(t *testing.T) {
	dir := t.TempDir()
	const id = "20261109-224522-ch2"
	storeSweep(t, dir, id, 2, true)
	h, _ := startMeasuring(t, dir)
	if code, d := h.do("GET", "/api/measure/"+id+"/distortion", ""); code != 200 {
		t.Fatalf("first: %d %v", code, d)
	}
	// With the file gone from under it, the cached analysis still answers, for other options too.
	if err := os.Remove(filepath.Join(dir, id+".raw")); err != nil {
		t.Fatal(err)
	}
	if code, d := h.do("GET", "/api/measure/"+id+"/distortion?order=3&window=20", ""); code != 200 || len(d["orders"].([]any)) != 2 {
		t.Fatalf("cached: %d %v", code, d)
	}
	if code, _ := h.do("DELETE", "/api/measure/"+id, ""); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	if code, e := h.do("GET", "/api/measure/"+id+"/distortion", ""); code != 404 || !strings.Contains(e["error"].(string), "no measurement") {
		t.Fatalf("after delete: %d %v", code, e)
	}
}
