package gateway_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"testing"

	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/fir/firtest"
	"github.com/fim/odx/internal/gateway"
)

// crossoverBranch is a linear-phase windowed-sinc (Blackman, 1025 taps) low-pass at fc, or with hp its
// complementary high-pass: about 74 dB of stopband, a transition about 260 Hz wide.
func crossoverBranch(fc float64, hp bool) []float64 {
	const m = 1025
	out := make([]float64, m)
	for k := range out {
		x := float64(k - m/2)
		lp := 2 * fc / 48000
		if x != 0 {
			lp = math.Sin(2*math.Pi*fc/48000*x) / (math.Pi * x)
		}
		w := 0.42 - 0.5*math.Cos(2*math.Pi*float64(k)/(m-1)) + 0.08*math.Cos(4*math.Pi*float64(k)/(m-1))
		out[k] = lp * w
		if hp {
			out[k] = -out[k]
			if x == 0 {
				out[k]++
			}
		}
	}
	return out
}

// importedFIR is one of the FIRs of the n-th document the fake unit was sent.
func importedFIR(t *testing.T, h *harness, n int, key string) *fir.FIR {
	t.Helper()
	var doc map[string]struct {
		Wav      string  `json:"wav"`
		MaxCoeff float64 `json:"maxCoeff"`
	}
	_ = json.Unmarshal([]byte(h.unit.imported[n]), &doc)
	b, _ := base64.StdEncoding.DecodeString(doc[key].Wav)
	f, err := fir.ParseScaled(b, doc[key].MaxCoeff)
	if err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	return f
}

// A two-way crossover goes onto a tweeter output with the tweeter rule on and no flag at all, and the bypass the
// gateway builds keeps the tweeter's high-pass.
func TestImportFIRTakesATweeterFilterWithTheCheckOn(t *testing.T) {
	h, _ := startMeasuring(t, "")
	woofer, tweeter := crossoverBranch(2500, false), crossoverBranch(2500, true)
	body := fmt.Sprintf(`{"name":"two way","wav":%q,"channels":{"0":2,"1":6}}`, b64(floatWAV(48000, woofer, tweeter)))
	if code, out := h.do("POST", "/api/import/fir", body); code != 200 {
		t.Fatalf("a high-passed tweeter filter on output 6: %d %v", code, out)
	}
	main, bypass := importedFIR(t, h, 0, "fir"), importedFIR(t, h, 0, "firBypass")
	if g := bypass.MagnitudeDB(6, 100); g > -60 {
		t.Errorf("the bypass passes %.1f dB at 100 Hz to the tweeter output; it must keep the high-pass", g)
	}
	if g, m := bypass.MagnitudeDB(6, 8000), main.MagnitudeDB(6, 8000); math.Abs(g-m) > 0.01 {
		t.Errorf("tweeter bypass %.2f dB at 8 kHz, main filter %.2f dB: the bypass is the main filter", g, m)
	}
	if fir.Check(bypass, fir.DefaultRules()) != nil {
		t.Errorf("the bypass fails the default rules: %v", fir.Check(bypass, fir.DefaultRules()))
	}
}

// The tweeter rule's edge can be raised to the importer's real protection frequency, never lowered.
func TestImportFIRTakesAStatedTweeterEdge(t *testing.T) {
	h, _ := startMeasuring(t, "")
	wav := b64(floatWAV(48000, crossoverBranch(1200, false), crossoverBranch(1200, true)))
	if code, out := h.do("POST", "/api/import/fir", fmt.Sprintf(`{"name":"low","wav":%q,"channels":{"0":2,"1":6},"tweeterProtectHz":3000}`, wav)); code != 400 || !strings.Contains(fmt.Sprint(out["error"]), "from 1200 to 3000 Hz") {
		t.Fatalf("a 1.2 kHz tweeter filter against a stated 3 kHz edge: %d %v", code, out)
	}
	if code, out := h.do("POST", "/api/import/fir", fmt.Sprintf(`{"name":"loose","wav":%q,"channels":{"0":2,"1":6},"tweeterProtectHz":300}`, wav)); code != 400 || !strings.Contains(fmt.Sprint(out["error"]), "500 to 20000 Hz") {
		t.Fatalf("an edge below the default: %d %v", code, out)
	}
	if len(h.unit.imported) != 0 {
		t.Fatal("a refused import reached the unit")
	}
	if code, out := h.do("POST", "/api/import/fir", fmt.Sprintf(`{"name":"ok","wav":%q,"channels":{"0":2,"1":6},"tweeterProtectHz":800}`, wav)); code != 200 {
		t.Fatalf("a 1.2 kHz tweeter filter against an 800 Hz edge: %d %v", code, out)
	}
}

// The old flag switched the tweeter rule off as the price of reaching outputs 6 and 7. It is refused by name, so
// that no client keeps sending it believing it means what it did; the rule stays on, and the one override left is
// the statement that 6 and 7 drive full-range speakers, which is logged.
func TestTheTweeterRuleHasNoBackDoor(t *testing.T) {
	var logs syncBuffer
	h := startMeasuringLogged(t, &logs)
	flat := make([]float64, 64)
	flat[0] = 0.5
	wav := b64(floatWAV(48000, flat, flat))
	for _, path := range []string{"/api/import/fir", "/api/profile/import"} {
		var body string
		if path == "/api/import/fir" {
			body = fmt.Sprintf(`{"name":"old","wav":%q,"outputs":{"left":6,"right":7},"allowFullRangeHigh":true}`, wav)
		} else {
			body = profileImportBody(t, "old", map[string]any{"allowFullRangeHigh": true})
		}
		code, out := h.do("POST", path, body)
		if code != 400 || !strings.Contains(fmt.Sprint(out["error"]), "fullRangeOnHighOutputs") {
			t.Fatalf("%s with allowFullRangeHigh: %d %v", path, code, out)
		}
	}
	if code, _ := h.do("POST", "/api/import/fir", fmt.Sprintf(`{"name":"bare","wav":%q,"outputs":{"left":6,"right":7}}`, wav)); code != 400 {
		t.Fatalf("a full-range filter on 6 and 7: %d", code)
	}
	if len(h.unit.imported) != 0 {
		t.Fatal("a refused import reached the unit")
	}
	if code, out := h.do("POST", "/api/import/fir", fmt.Sprintf(`{"name":"wired full","wav":%q,"outputs":{"left":6,"right":7},"fullRangeOnHighOutputs":true}`, wav)); code != 200 {
		t.Fatalf("full-range speakers stated on 6 and 7: %d %v", code, out)
	}
	if code, out := h.do("POST", "/api/profile/import", profileImportBody(t, "wired full too", map[string]any{"fullRangeOnHighOutputs": true})); code != 200 {
		t.Fatalf("profile import with full-range speakers stated on 6 and 7: %d %v", code, out)
	}
	if n := strings.Count(logs.String(), "tweeter high-pass rule lifted"); n != 2 {
		t.Fatalf("the override was logged %d times, want 2:\n%s", n, logs.String())
	}
}

func startMeasuringLogged(t *testing.T, logs *syncBuffer) *harness {
	t.Helper()
	return startWith(t, newFakeUnit(t), gateway.Config{Logger: slog.New(slog.NewTextHandler(logs, nil))})
}

// profileImportBody is a /api/profile/import request for the factory profile with a pass-through on output 6,
// which only full-range speakers on the high outputs may take, plus extra fields.
func profileImportBody(t *testing.T, name string, extra map[string]any) string {
	t.Helper()
	b := firtest.Profile()
	var p map[string]any
	_ = json.Unmarshal(b, &p)
	raw, _ := base64.StdEncoding.DecodeString(p["fir"].(map[string]any)["wav"].(string))
	ff, _ := fir.Parse(raw)
	copy(ff.Channels[6], ff.Channels[0])
	p["fir"] = map[string]any{"wav": base64.StdEncoding.EncodeToString(ff.Encode())}
	req := map[string]any{"profile": p, "name": name}
	for k, v := range extra {
		req[k] = v
	}
	out, _ := json.Marshal(req)
	return string(out)
}
