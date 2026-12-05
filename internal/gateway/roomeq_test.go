package gateway_test

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/roomeq"
)

// storeRoomSweeps writes the 2026-11-08 in-room sweeps (whole side, from the seat) into dir.
func storeRoomSweeps(t *testing.T, dir string) {
	t.Helper()
	b, err := os.ReadFile("../../fixtures/room-impulse-2026-11-08.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct{ Left, Right []float64 }
	if err := json.Unmarshal(b, &fx); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for id, side := range map[string]struct {
		ch int
		h  []float64
	}{"room-left": {-1, fx.Left}, "room-right": {-2, fx.Right}} {
		m := gateway.Measurement{ID: id, Name: id, Channel: side.ch, LevelDB: -32, Filter: "flat", At: time.Now(), FS: 48000, H: side.h}
		doc, _ := json.Marshal(m)
		if err := os.WriteFile(filepath.Join(dir, id+".json"), doc, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRoomEQPreviewProposesCutsPerSide(t *testing.T) {
	dir := t.TempDir()
	storeRoomSweeps(t, dir)
	h, _ := startMeasuring(t, dir)
	code, out := h.do("POST", "/api/roomeq/preview", `{"left":"room-left","right":"room-right"}`)
	if code != 200 {
		t.Fatalf("preview: %d %v", code, out)
	}
	sides, _ := out["sides"].([]any)
	if len(sides) != 2 {
		t.Fatalf("sides %v", out)
	}
	for i, ch := range []string{"L", "R"} {
		sd := sides[i].(map[string]any)
		bands, _ := sd["bands"].([]any)
		if sd["channel"] != ch || len(bands) == 0 {
			t.Fatalf("side %d: %v", i, sd)
		}
		for _, b := range bands {
			bm := b.(map[string]any)
			if bm["channel"] != ch || bm["dB"].(float64) >= 0 {
				t.Fatalf("band %v on side %s", bm, ch)
			}
		}
		if pts, _ := sd["before"].([]any); len(pts) < 100 {
			t.Fatalf("before has %d points", len(pts))
		}
	}
	if code, _ := h.do("POST", "/api/roomeq/preview", `{"left":"room-left","maxCutDb":40}`); code != 400 {
		t.Fatalf("absurd cut limit: %d", code)
	}
	if code, _ := h.do("POST", "/api/roomeq/preview", `{}`); code != 400 {
		t.Fatalf("no sides: %d", code)
	}
}

func TestRoomEQApplyReplacesOnlyTheProposedSides(t *testing.T) {
	dir := t.TempDir()
	storeRoomSweeps(t, dir)
	h, _ := startMeasuring(t, dir)
	// Existing bands: one on both channels, one on the right. The left proposal must leave both alone.
	if code, _ := h.do("PUT", "/api/peq", `{"bands":[{"Fc":120,"dB":-3,"Q":2},{"Fc":60,"dB":-2,"Q":5,"channel":"R"}]}`); code != 200 {
		t.Fatal("seeding the PEQ failed")
	}
	code, out := h.do("POST", "/api/roomeq/apply", `{"left":"room-left"}`)
	if code != 200 {
		t.Fatalf("apply: %d %v", code, out)
	}
	bands, _ := out["bands"].([]any)
	var both, right, left int
	for _, b := range bands {
		switch b.(map[string]any)["channel"] {
		case "L":
			left++
		case "R":
			right++
		default:
			both++
		}
	}
	if both != 1 || right != 1 || left == 0 {
		t.Fatalf("after apply: both %d right %d left %d in %v", both, right, left, bands)
	}
	snap := h.gw.Snapshot()
	if len(snap.PEQ) != len(bands) {
		t.Fatalf("snapshot has %d bands, reply %d", len(snap.PEQ), len(bands))
	}
	// Applying the left again replaces the left bands rather than stacking them.
	code, out = h.do("POST", "/api/roomeq/apply", `{"left":"room-left"}`)
	if again, _ := out["bands"].([]any); code != 200 || len(again) != len(bands) {
		t.Fatalf("second apply: %d, %d bands (was %d)", code, len(again), len(bands))
	}
}

// While the EQ is off the unit's bands are empty and the real ones are stashed: the apply must keep the stashed
// bands of the side it does not replace, and turn the EQ back on with the merge.
func TestRoomEQApplyWhileOffMergesWithTheStashedBands(t *testing.T) {
	dir := t.TempDir()
	storeRoomSweeps(t, dir)
	h, _ := startMeasuring(t, dir)
	if code, _ := h.do("PUT", "/api/peq", `{"bands":[{"Fc":120,"dB":-3,"Q":2},{"Fc":60,"dB":-2,"Q":5,"channel":"R"}]}`); code != 200 {
		t.Fatal("seeding the PEQ failed")
	}
	if code, _ := h.do("POST", "/api/peq/off", `{}`); code != 200 {
		t.Fatal("off failed")
	}
	code, out := h.do("POST", "/api/roomeq/apply", `{"left":"room-left"}`)
	if code != 200 {
		t.Fatalf("apply: %d %v", code, out)
	}
	var both, right, left int
	for _, b := range h.unit.unitPEQ() {
		switch b["channel"] {
		case "L":
			left++
		case "R":
			right++
		default:
			both++
		}
	}
	if both != 1 || right != 1 || left == 0 {
		t.Fatalf("unit after apply while off: both %d right %d left %d", both, right, left)
	}
	if h.gw.Snapshot().PEQOff {
		t.Fatal("still off after the apply turned the EQ back on")
	}
}

// The EQ designer's target settings: the knee and a tilt reach roomeq, and the points carry that target.
func TestRoomEQPreviewTakesTheKneeAndTilt(t *testing.T) {
	dir := t.TempDir()
	storeRoomSweeps(t, dir)
	h, _ := startMeasuring(t, dir)
	code, out := h.do("POST", "/api/roomeq/preview", `{"left":"room-left","roomGainDb":3,"kneeHz":80,"tiltDbPerOct":-0.5}`)
	if code != 200 {
		t.Fatalf("preview: %d %v", code, out)
	}
	p := roomeq.Defaults()
	p.RoomGainDB, p.KneeHz, p.TiltDBPerOct = 3, 80, -0.5
	pts := out["sides"].([]any)[0].(map[string]any)["before"].([]any)
	for _, x := range pts {
		pt := x.(map[string]any)
		if want := roomeq.Target(p, pt["hz"].(float64)); math.Abs(pt["target"].(float64)-want) > 1e-9 {
			t.Fatalf("point %v: target %v, want %v", pt, pt["target"], want)
		}
	}
	for _, body := range []string{`{"left":"room-left","tiltDbPerOct":5}`, `{"left":"room-left","kneeHz":10}`} {
		if code, _ := h.do("POST", "/api/roomeq/preview", body); code != 400 {
			t.Errorf("%s: %d, want 400", body, code)
		}
	}
}

// With "bands", the proposal is fitted on top of an EQ the designer already has: those of the side's bands (and the
// both-channel ones) are applied to the sweep first, so what they already cut is not cut again. Apply refuses them:
// it writes only the proposal and would drop them.
func TestRoomEQPreviewFitsOnTopOfExistingBands(t *testing.T) {
	dir := t.TempDir()
	storeRoomSweeps(t, dir)
	h, _ := startMeasuring(t, dir)
	total := func(out map[string]any) (s float64) {
		for _, b := range out["sides"].([]any)[0].(map[string]any)["bands"].([]any) {
			s -= b.(map[string]any)["dB"].(float64)
		}
		return s
	}
	code, first := h.do("POST", "/api/roomeq/preview", `{"left":"room-left"}`)
	if code != 200 {
		t.Fatalf("preview: %d %v", code, first)
	}
	existing, _ := json.Marshal(first["sides"].([]any)[0].(map[string]any)["bands"])
	code, second := h.do("POST", "/api/roomeq/preview", `{"left":"room-left","bands":`+string(existing)+`}`)
	if code != 200 {
		t.Fatalf("preview on top: %d %v", code, second)
	}
	if !(total(second) < total(first)/2) {
		t.Fatalf("on top of %s the proposal still cuts %.1f dB (alone %.1f)", existing, total(second), total(first))
	}
	// Bands for the other side change nothing.
	code, other := h.do("POST", "/api/roomeq/preview", `{"left":"room-left","bands":[{"Fc":39,"dB":-8,"Q":4,"channel":"R"}]}`)
	if code != 200 || total(other) != total(first) {
		t.Fatalf("right-side bands changed the left proposal: %d, %.1f vs %.1f", code, total(other), total(first))
	}
	if code, _ := h.do("POST", "/api/roomeq/preview", `{"left":"room-left","bands":[{"Fc":5,"dB":-3,"Q":1}]}`); code != 400 {
		t.Errorf("a band outside the limits: %d, want 400", code)
	}
	if code, _ := h.do("POST", "/api/roomeq/apply", `{"left":"room-left","bands":[]}`); code != 400 {
		t.Errorf("apply with bands: %d, want 400", code)
	}
}

// A side whose sweep shows nothing to cut must keep whatever bands it has: there is nothing to replace them with.
func TestRoomEQApplyLeavesASideWithNoCutsAlone(t *testing.T) {
	dir := t.TempDir()
	storeRoomSweeps(t, dir)
	flat := make([]float64, 16000)
	flat[144] = 0.02
	m := gateway.Measurement{ID: "room-flat", Name: "flat", Channel: -2, At: time.Now(), FS: 48000, H: flat}
	doc, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, "room-flat.json"), doc, 0o644); err != nil {
		t.Fatal(err)
	}
	h, _ := startMeasuring(t, dir)
	if code, _ := h.do("PUT", "/api/peq", `{"bands":[{"Fc":60,"dB":-2,"Q":5,"channel":"R"}]}`); code != 200 {
		t.Fatal("seeding the PEQ failed")
	}
	code, out := h.do("POST", "/api/roomeq/apply", `{"left":"room-left","right":"room-flat"}`)
	if code != 200 {
		t.Fatalf("apply: %d %v", code, out)
	}
	right := 0
	for _, b := range out["bands"].([]any) {
		if b.(map[string]any)["channel"] == "R" {
			right++
		}
	}
	if right != 1 {
		t.Fatalf("the right side's hand-made band was lost: %v", out["bands"])
	}
}
