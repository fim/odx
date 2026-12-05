package gateway_test

import (
	"math"
	"strings"
	"testing"

	"github.com/fim/odx/internal/roomeq"
)

func TestRoomEQTargetsListsThePresets(t *testing.T) {
	h, _ := startMeasuring(t, t.TempDir())
	code, out := h.do("GET", "/api/roomeq/targets", "")
	if code != 200 {
		t.Fatalf("targets: %d %v", code, out)
	}
	ps, _ := out["presets"].([]any)
	var ids []string
	for _, p := range ps {
		pm := p.(map[string]any)
		ids = append(ids, pm["id"].(string))
		pts, _ := pm["points"].([]any)
		if approx := pm["approx"].(bool); approx != (len(pts) > 0) {
			t.Errorf("%v: approx %v with %d points", pm["id"], approx, len(pts))
		}
		if pm["id"] == "default" && pm["roomGainDb"] != 4.0 {
			t.Errorf("default: %v", pm)
		}
	}
	if strings.Join(ids, ",") != "default,flat,harman2013,bk1974,dolby-music" {
		t.Fatalf("presets %v", ids)
	}
}

// targetsOf is the target carried by a side's points, by frequency.
func targetsOf(t *testing.T, side map[string]any) map[float64]float64 {
	t.Helper()
	out := map[float64]float64{}
	pts, _ := side["before"].([]any)
	for _, p := range pts {
		pm := p.(map[string]any)
		out[pm["hz"].(float64)] = pm["target"].(float64)
	}
	if len(out) == 0 {
		t.Fatalf("no points in %v", side)
	}
	return out
}

func TestRoomEQPreviewAimsAtTheTargetGiven(t *testing.T) {
	dir := t.TempDir()
	storeRoomSweeps(t, dir)
	h, _ := startMeasuring(t, dir)
	side := func(body string) map[string]any {
		t.Helper()
		code, out := h.do("POST", "/api/roomeq/preview", body)
		if code != 200 {
			t.Fatalf("%s: %d %v", body, code, out)
		}
		return out["sides"].([]any)[0].(map[string]any)
	}
	// A preset, by id: the points carry its target.
	harman, _ := roomeq.WithPreset(roomeq.Defaults(), "harman-like")
	for hz, tgt := range targetsOf(t, side(`{"left":"room-left","target":{"id":"harman-like"}}`)) {
		if math.Abs(tgt-roomeq.Target(harman, hz)) > 1e-9 {
			t.Fatalf("harman-like at %.1f Hz: %v, want %v", hz, tgt, roomeq.Target(harman, hz))
		}
	}
	// The same curve as points and as house-curve text aims at the same target.
	pts := side(`{"left":"room-left","target":{"points":[{"hz":20,"db":5},{"hz":200,"db":0},{"hz":20000,"db":-4}]}}`)
	txt := side(`{"left":"room-left","target":{"text":"* mine\n20 5\n200, 0\n20000;-4\n"}}`)
	a, b := targetsOf(t, pts), targetsOf(t, txt)
	for hz := range a {
		if a[hz] != b[hz] {
			t.Fatalf("points and text differ at %.1f Hz: %v vs %v", hz, a[hz], b[hz])
		}
	}
	lo, hi := math.Inf(-1), math.Inf(-1)
	for hz, v := range a {
		if hz < 25 {
			lo = math.Max(lo, v)
		}
		if hz > 400 && hz < 500 {
			hi = math.Max(hi, v)
		}
	}
	if lo <= hi+3 {
		t.Errorf("the curve's bass is not in the target: %v near 20 Hz, %v near 450 Hz", lo, hi)
	}
	// The range top and the boost limit pass through.
	wide := side(`{"right":"room-right","highHz":1000,"maxBoostDb":3,"target":{"id":"flat"}}`)
	before := wide["before"].([]any)
	if last := before[len(before)-1].(map[string]any)["hz"].(float64); last < 1900 {
		t.Errorf("curves stop at %.0f Hz with a 1 kHz top", last)
	}
	for _, bd := range wide["bands"].([]any) {
		if g := bd.(map[string]any)["dB"].(float64); g > 3 {
			t.Errorf("band over the 3 dB boost limit: %v", bd)
		}
	}
	if _, ok := wide["extensionHz"].(float64); !ok {
		t.Errorf("no extension reported with boosts on: %v", wide["extensionHz"])
	}
	sk, _ := wide["skipped"].([]any)
	narrow := false
	for _, s := range sk {
		narrow = narrow || s.(map[string]any)["reason"] == roomeq.SkipNarrow
	}
	if !narrow {
		t.Errorf("a single sweep's narrow dips are not reported: %v", sk)
	}
}

func TestRoomEQTargetIsValidated(t *testing.T) {
	dir := t.TempDir()
	storeRoomSweeps(t, dir)
	h, _ := startMeasuring(t, dir)
	for _, c := range []struct{ body, want string }{
		{`{"left":"room-left","target":{"id":"harman"}}`, "harman2013"},
		{`{"left":"room-left","target":{}}`, "one of"},
		{`{"left":"room-left","target":{"id":"flat","text":"20 0\n100 0\n"}}`, "one of"},
		{`{"left":"room-left","target":{"text":"20 0\n10 1\n"}}`, "line 2"},
		{`{"left":"room-left","target":{"points":[{"hz":20,"db":0},{"hz":20,"db":1}]}}`, "point 2"},
		{`{"left":"room-left","target":{"id":"harman-like"},"roomGainDb":3}`, "curve"},
		{`{"left":"room-left","target":{"text":"20 0\n100 0\n"},"kneeHz":80}`, "curve"},
		{`{"left":"room-left","target":{"id":"flat"},"roomGainDb":3}`, "flat"},
		{`{"left":"room-left","maxBoostDb":7}`, "boost"},
		{`{"left":"room-left","highHz":1200}`, "1000 Hz"},
	} {
		code, out := h.do("POST", "/api/roomeq/preview", c.body)
		if msg, _ := out["error"].(string); code != 400 || !strings.Contains(msg, c.want) {
			t.Errorf("%s: %d %v, want 400 naming %q", c.body, code, out, c.want)
		}
	}
	// default with its own room gain is the parametric target, as without a target.
	if code, out := h.do("POST", "/api/roomeq/preview", `{"left":"room-left","target":{"id":"default"},"roomGainDb":2,"kneeHz":80}`); code != 200 {
		t.Errorf("default with room gain: %d %v", code, out)
	}
	if code, out := h.do("POST", "/api/roomeq/apply", `{"left":"room-left","target":{"id":"harman"}}`); code != 400 {
		t.Errorf("apply with an unknown target: %d %v", code, out)
	}
	if code, out := h.do("POST", "/api/roomeq/apply", `{"left":"room-left","target":{"id":"flat"},"maxBoostDb":2}`); code != 200 {
		t.Errorf("apply with a target: %d %v", code, out)
	}
}

// The page imports a house curve through the gateway's parser, so it draws what the proposal will aim at.
func TestRoomEQHouseCurveImport(t *testing.T) {
	h, _ := startMeasuring(t, t.TempDir())
	code, out := h.do("POST", "/api/roomeq/targets/import", `{"text":"* REW\nFreq dB\n20 6\n200\t0\n"}`)
	if code != 200 {
		t.Fatalf("import: %d %v", code, out)
	}
	if pts, _ := out["points"].([]any); len(pts) != 2 || pts[0].(map[string]any)["db"] != 6.0 {
		t.Fatalf("points %v", out)
	}
	code, out = h.do("POST", "/api/roomeq/targets/import", `{"text":"20 6\n200 99\n"}`)
	if msg, _ := out["error"].(string); code != 400 || !strings.Contains(msg, "line 2") {
		t.Fatalf("bad curve: %d %v", code, out)
	}
}
