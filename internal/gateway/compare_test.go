package gateway_test

import (
	"bufio"
	"encoding/json"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/correct"
	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/gateway"
)

// cmpProfile is a profile document whose filter is a plain gain on outputs 2 and 3 (a speaker per side), with
// stored PEQ bands.
func cmpProfile(t *testing.T, gain float64, peq ...map[string]any) map[string]any {
	t.Helper()
	taps := make([]float32, 64)
	taps[0] = float32(gain)
	doc, err := correct.ProfileWith(map[int][]float32{2: taps, 3: slices.Clone(taps)}, 48000, fir.DefaultRules())
	if err != nil {
		t.Fatal(err)
	}
	filters := []any{}
	for i, b := range peq {
		b["type"], b["id"] = "BPF", i
		filters = append(filters, b)
	}
	doc["peq"] = map[string]any{"id": "peq.global", "filters": filters}
	return doc
}

// storeSeat writes a flat seat measurement (a unit impulse) for a side.
func storeSeat(t *testing.T, dir, id string, ch int, at time.Time) {
	t.Helper()
	h := make([]float64, 16384)
	h[144] = 1
	m := gateway.Measurement{ID: id, Name: id, Channel: ch, LevelDB: -32, Filter: "flat", At: at, FS: 48000, H: h}
	doc, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, id+".json"), doc, 0o644); err != nil {
		t.Fatal(err)
	}
}

// startCompare runs a gateway whose unit has profiles "flat" (0 dB) and "loud" (+3 dB), each with a bypass form,
// seat measurements (the newest are seat-L and seat-R) and an EQ set "bass".
func startCompare(t *testing.T, tune ...func(*fakeUnit)) *harness {
	t.Helper()
	return startCompareWith(t, gateway.Config{}, tune...)
}

func startCompareWith(t *testing.T, cfg gateway.Config, tune ...func(*fakeUnit)) *harness {
	t.Helper()
	fu, dir := compareUnit(t, tune...)
	cfg.DataDir = dir
	h := startWith(t, fu, cfg)
	if code, out := h.do("PUT", "/api/peq/sets/bass", `{"bands":[{"Fc":50,"dB":6,"Q":1.4}]}`); code != 200 {
		t.Fatalf("set: %d %v", code, out)
	}
	return h
}

// compareUnit is startCompareWith's unit and data directory (the seat measurements).
func compareUnit(t *testing.T, tune ...func(*fakeUnit)) (*fakeUnit, string) {
	t.Helper()
	dir := t.TempDir()
	now := time.Now()
	storeSeat(t, dir, "seat-old-L", -1, now.Add(-time.Hour))
	storeSeat(t, dir, "seat-old-R", -2, now.Add(-time.Hour))
	storeSeat(t, dir, "seat-L", -1, now)
	storeSeat(t, dir, "seat-R", -2, now)
	storeSeat(t, dir, "spk-2", 2, now.Add(time.Minute)) // newer, but not a whole side
	fu := newFakeUnit(t)
	fu.files = append(fu.files, "flat.wav", "flat_bypass.wav", "loud.wav", "loud_bypass.wav")
	fu.profileDocs = map[string]map[string]any{
		"flat": cmpProfile(t, 1, map[string]any{"Fc": 100.0, "dB": -2.0, "Q": 1.0, "channel": "ST"}),
		"loud": cmpProfile(t, math.Pow(10, 3.0/20)),
	}
	for _, f := range tune {
		f(fu)
	}
	return fu, dir
}

// fakeMaster is the Master volume the fake unit holds.
func (f *fakeUnit) fakeMaster() float64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.elements["Master"]["playbackVolumes"].([]any)[0].(map[string]any)["dB"].(float64)
}

func (f *fakeUnit) currentFile() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.current
}

// callSeq lists the unit calls of the given methods in order, as "method[args]".
func (f *fakeUnit) callSeq(methods ...string) []string {
	var out []string
	for _, c := range f.srv.Calls() {
		if slices.Contains(methods, c.Method) {
			parts := make([]string, len(c.Args))
			for i, a := range c.Args {
				parts[i] = string(a)
			}
			out = append(out, c.Method+"["+strings.Join(parts, ",")+"]")
		}
	}
	return out
}

func labels(out map[string]any) []map[string]any {
	var ls []map[string]any
	if cmp, ok := out["comparison"].(map[string]any); ok {
		out = cmp
	}
	for _, l := range out["labels"].([]any) {
		ls = append(ls, l.(map[string]any))
	}
	return ls
}

func create(t *testing.T, h *harness, body string) string {
	t.Helper()
	code, out := h.do("POST", "/api/compare", body)
	if code != 200 {
		t.Fatalf("create %s: %d %v", body, code, out)
	}
	return out["id"].(string)
}

func sel(t *testing.T, h *harness, id, label string) map[string]any {
	t.Helper()
	code, out := h.do("POST", "/api/compare/"+id+"/select", `{"label":"`+label+`"}`)
	if code != 200 {
		t.Fatalf("select %s: %d %v", label, code, out)
	}
	return out
}

func setVolume(t *testing.T, h *harness, body string) {
	t.Helper()
	if code, out := h.do("POST", "/api/volume", body); code != 200 {
		t.Fatalf("volume %s: %d %v", body, code, out)
	}
}

const flatLoud = `{"contenders":[{"profile":"flat","eq":"off"},{"profile":"loud","eq":"off"}]}`

func TestComparePredictsOffsetsFromTheNewestSeatSweeps(t *testing.T) {
	h := startCompare(t)
	code, out := h.do("POST", "/api/compare", flatLoud)
	if code != 200 {
		t.Fatalf("create: %d %v", code, out)
	}
	seat := out["seat"].(map[string]any)
	if seat["left"] != "seat-L" || seat["right"] != "seat-R" || out["mode"] != "ab" || out["blind"] != false {
		t.Fatalf("create = %v", out)
	}
	ls := labels(out)
	if ls[0]["label"] != "A" || ls[0]["offsetDb"] != 0.0 || math.Abs(ls[1]["offsetDb"].(float64)+3) > 1e-4 {
		t.Fatalf("labels %v", ls)
	}
	if ls[1]["name"] != "loud@off" {
		t.Fatalf("name %v", ls[1]["name"])
	}
	_, st := h.do("GET", "/api/state", "")
	if cmp := st["compare"].(map[string]any); cmp["id"] != out["id"] || st["blind"] != false {
		t.Fatalf("state %v", st)
	}
	// The filters are read once per profile and kept.
	if code, _ := h.do("POST", "/api/compare/"+out["id"].(string)+"/end", `{}`); code != 200 {
		t.Fatal("end")
	}
	create(t, h, `{"contenders":[{"profile":"loud","eq":"off"},{"profile":"flat","eq":"bass"}],"seat":{"left":"seat-old-L","right":"seat-old-R"}}`)
	if n := len(h.unit.calls("FilterManager.getDiagnosticData")); n != 2 {
		t.Fatalf("%d exports for two profiles", n)
	}
}

func TestCompareAsStoredUsesTheProfilesOwnBands(t *testing.T) {
	h := startCompare(t)
	// flat's stored EQ cuts 2 dB at 100 Hz, so flat as stored is the quietest.
	_, out := h.do("POST", "/api/compare", `{"contenders":[{"profile":"flat"},{"profile":"flat","eq":"off"}]}`)
	ls := labels(out)
	if ls[0]["offsetDb"] != 0.0 || !(ls[1]["offsetDb"].(float64) < -0.01) {
		t.Fatalf("labels %v", ls)
	}
}

func TestCompareRefusesWhatItCannotPlayOrPredict(t *testing.T) {
	h := startCompare(t)
	for body, want := range map[string]int{
		`{"contenders":[{"profile":"flat"},{"profile":"nope"}]}`:                                           404,
		`{"contenders":[{"profile":"flat"},{"profile":"loud","eq":"nope"}]}`:                               404,
		`{"contenders":[{"profile":"flat"},{"profile":"headphones","bypass":true}]}`:                       404,
		`{"contenders":[{"profile":"flat"}]}`:                                                              400,
		`{"contenders":[{"profile":"flat"},{"profile":"loud"}],"seat":{"left":"seat-R","right":"seat-R"}}`: 400,
		`{"contenders":[{"profile":"flat"},{"profile":"loud"}],"seat":{"left":"seat-L","right":"gone"}}`:   404,
		`{"contenders":[{"profile":"flat"},{"profile":"loud"}],"mode":"mushra"}`:                           400,
		// The bypass form's stored EQ is not in the export and cannot be read without selecting it.
		`{"contenders":[{"profile":"flat"},{"profile":"loud","bypass":true}]}`: 409,
	} {
		if code, out := h.do("POST", "/api/compare", body); code != want {
			t.Errorf("%s: %d %v, want %d", body, code, out, want)
		}
	}
	if n := len(h.unit.calls("FilterManager.switchToFilter")); n != 0 {
		t.Fatalf("a refused comparison switched profiles %d times", n)
	}
}

func TestCompareSelectHoldsTheMatchWhileTheListenerChangesVolume(t *testing.T) {
	h := startCompare(t)
	setVolume(t, h, `{"db":-30}`)
	h.waitFor(func(s gateway.Snapshot) bool { return s.VolumeDB == -30 })
	id := create(t, h, flatLoud)
	out := sel(t, h, id, "A")
	if h.unit.currentFile() != "flat.wav" || h.unit.fakeMaster() != -30 || out["baseDb"] != -30.0 || out["masterDb"] != -30.0 {
		t.Fatalf("A: file %s master %v reply %v", h.unit.currentFile(), h.unit.fakeMaster(), out)
	}
	before := len(h.unit.srv.Calls())
	out = sel(t, h, id, "b")
	if h.unit.currentFile() != "loud.wav" || h.unit.fakeMaster() != -33 || out["masterDb"] != -33.0 || out["baseDb"] != -30.0 {
		t.Fatalf("B: file %s master %v reply %v", h.unit.currentFile(), h.unit.fakeMaster(), out)
	}
	// Going to a louder filter, the volume comes down first, so the switch never plays it too loud.
	seq := h.unit.callSeq("Mixer.setPlaybackChVolDBJSON", "FilterManager.switchToFilter")
	if i, j := slices.Index(seq, `Mixer.setPlaybackChVolDBJSON["Master",0,-33]`), slices.Index(seq, `FilterManager.switchToFilter["loud.wav"]`); i < 0 || j < 0 || i > j || before == 0 {
		t.Fatalf("order %v", seq)
	}
	// The listener turns it up 2 dB on B: the match holds when going back to A.
	setVolume(t, h, `{"delta":2}`)
	h.waitFor(func(s gateway.Snapshot) bool { return s.VolumeDB == -31 })
	_, st := h.do("GET", "/api/state", "")
	if st["compare"].(map[string]any)["baseDb"] != -28.0 || st["volumeDb"] != -31.0 {
		t.Fatalf("state %v", st)
	}
	out = sel(t, h, id, "A")
	if h.unit.fakeMaster() != -28 || out["baseDb"] != -28.0 {
		t.Fatalf("A again: master %v reply %v", h.unit.fakeMaster(), out)
	}
	if out["comparison"].(map[string]any)["current"] != "A" {
		t.Fatalf("current %v", out)
	}
}

func TestCompareRetriesAVolumeWriteDroppedAfterASwitch(t *testing.T) {
	h := startCompare(t, func(f *fakeUnit) { f.dropVolumeAfterSwitch = 1 })
	setVolume(t, h, `{"db":-30}`)
	id := create(t, h, flatLoud)
	sel(t, h, id, "B") // volume first (-33), then the switch: nothing to drop
	if h.unit.fakeMaster() != -33 {
		t.Fatalf("B master %v", h.unit.fakeMaster())
	}
	n := len(h.unit.calls("Mixer.setPlaybackChVolDBJSON"))
	sel(t, h, id, "A") // switch, then -30: the first write is dropped and read back as -33, the retry lands
	writes := h.unit.calls("Mixer.setPlaybackChVolDBJSON")[n:]
	if strings.Join(writes, " ") != `["Master",0,-30] ["Master",0,-30]` || h.unit.fakeMaster() != -30 {
		t.Fatalf("writes after the switch %v, master %v", writes, h.unit.fakeMaster())
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.VolumeDB == -30 })

	// A unit that drops every write: refused with a clear message, and nothing is said to be playing.
	h.unit.mu.Lock()
	h.unit.dropVolumeAfterSwitch = 5
	h.unit.mu.Unlock()
	sel(t, h, id, "B")
	code, out := h.do("POST", "/api/compare/"+id+"/select", `{"label":"A"}`)
	if code != http.StatusBadGateway || !strings.Contains(out["error"].(string), "not level-matched") {
		t.Fatalf("dropped twice: %d %v", code, out)
	}
	if _, v := h.do("GET", "/api/compare/"+id, ""); v["current"] != nil {
		t.Fatalf("current after a failed switch: %v", v["current"])
	}
}

func TestCompareRefusesAMatchAboveTheCeiling(t *testing.T) {
	h := startCompare(t)
	setVolume(t, h, `{"db":-10}`)
	id := create(t, h, flatLoud)
	if code, out := h.do("POST", "/api/compare/"+id+"/trim", `{"label":"A","db":1}`); code != 200 || labels(out)[0]["trimDb"] != 1.0 || labels(out)[0]["offsetDb"] != 1.0 {
		t.Fatalf("trim: %d %v", code, out)
	}
	code, out := h.do("POST", "/api/compare/"+id+"/select", `{"label":"A"}`)
	if code != http.StatusUnprocessableEntity || !strings.Contains(out["error"].(string), "ceiling") {
		t.Fatalf("above the ceiling: %d %v", code, out)
	}
	if n := len(h.unit.calls("FilterManager.switchToFilter")); n != 0 {
		t.Fatalf("switched anyway (%d)", n)
	}
	if code, _ := h.do("POST", "/api/compare/"+id+"/trim", `{"label":"A","db":7}`); code != 400 {
		t.Fatalf("trim beyond the bound: %d", code)
	}
}

func TestCompareAppliesEachContendersEQ(t *testing.T) {
	h := startCompare(t)
	// The unit's stored bands for the profile, as selecting it would load them.
	h.unit.setUnitPEQ(map[string]any{"Fc": 100.0, "dB": -2.0, "Q": 1.0})
	id := create(t, h, `{"contenders":[{"profile":"flat","eq":"bass"},{"profile":"flat"},{"profile":"loud","eq":"off"}]}`)
	peqOf := func() string {
		b, _ := json.Marshal(h.unit.unitPEQ())
		return string(b)
	}
	sel(t, h, id, "A")
	if p := peqOf(); !strings.Contains(p, `"Fc":50`) || strings.Contains(p, `"Fc":100`) {
		t.Fatalf("A (bass): %s", p)
	}
	sel(t, h, id, "B")
	if p := peqOf(); !strings.Contains(p, `"Fc":100`) || strings.Contains(p, `"Fc":50`) {
		t.Fatalf("B (as stored): %s", p)
	}
	sel(t, h, id, "C")
	if p := peqOf(); p != "[]" && p != "null" {
		t.Fatalf("C (off): %s", p)
	}
}

func readEvent(t *testing.T, h *harness) map[string]any {
	t.Helper()
	resp, err := http.Get(h.http.URL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			var m map[string]any
			if err := json.Unmarshal([]byte(data), &m); err != nil {
				t.Fatal(err)
			}
			return m
		}
	}
	t.Fatal("no event")
	return nil
}

func TestBlindComparisonMasksTheStateAndRefusesWritesThatWouldLeakOrSpoilIt(t *testing.T) {
	h := startCompare(t)
	setVolume(t, h, `{"db":-30}`)
	h.waitFor(func(s gateway.Snapshot) bool { return s.VolumeDB == -30 })
	id := create(t, h, `{"mode":"blind","contenders":[{"profile":"flat","eq":"bass"},{"profile":"loud","eq":"bass"}]}`)
	for _, l := range []string{"1", "2", "1"} {
		out := sel(t, h, id, l)
		if _, ok := out["masterDb"]; ok {
			t.Fatalf("a blind select reports the Master volume, which gives the offset away: %v", out)
		}
		if out["baseDb"] != -30.0 {
			t.Fatalf("base %v", out)
		}
	}
	h.waitFor(func(s gateway.Snapshot) bool { return (s.Profile == "flat" || s.Profile == "loud") && len(s.PEQ) == 1 })
	masked := func(st map[string]any, where string) {
		t.Helper()
		b, _ := json.Marshal(st)
		js := string(b)
		if st["blind"] != true || st["profile"] != "" || st["bypassed"] != false || len(st["peq"].([]any)) != 0 || st["volumeDb"] != -30.0 {
			t.Fatalf("%s not masked: %s", where, js)
		}
		if !slices.Contains(st["masked"].([]any), any("profile")) {
			t.Fatalf("%s: masked = %v", where, st["masked"])
		}
	}
	_, st := h.do("GET", "/api/state", "")
	masked(st, "/api/state")
	masked(readEvent(t, h), "SSE")
	_, sets := h.do("GET", "/api/peq/sets", "")
	if sets["off"] != false {
		t.Fatalf("sets %v", sets)
	}
	_, v := h.do("GET", "/api/compare/"+id, "")
	b, _ := json.Marshal(v)
	if strings.Contains(string(b), "flat") || strings.Contains(string(b), "loud") || strings.Contains(string(b), "offsetDb") {
		t.Fatalf("the comparison leaks: %s", b)
	}
	for _, w := range [][2]string{
		{"POST", "/api/profile"}, {"POST", "/api/profile/bypass"}, {"PUT", "/api/peq"}, {"POST", "/api/peq/sets/bass/apply"},
		{"POST", "/api/peq/off"}, {"POST", "/api/peq/on"}, {"PUT", "/api/peq/sets/x"}, {"POST", "/api/trim"}, {"POST", "/api/delay"},
	} {
		if code, out := h.do(w[0], w[1], `{}`); code != http.StatusConflict || !strings.Contains(out["error"].(string), "blind") {
			t.Errorf("%s %s during a blind test: %d %v", w[0], w[1], code, out)
		}
	}
	if code, _ := h.do("GET", "/api/measure/seat-L/response?eq=unit", ""); code != http.StatusConflict {
		t.Errorf("analysis with the unit's EQ during a blind test: %d", code)
	}
	// An absolute volume is the listener's base: the offset in effect is kept under it.
	real := h.unit.fakeMaster()
	code, out := h.do("POST", "/api/volume", `{"db":-25}`)
	if code != 200 || out["volumeDb"] != -25.0 || h.unit.fakeMaster() != real+5 {
		t.Fatalf("blind volume: %d %v, master %v (was %v)", code, out, h.unit.fakeMaster(), real)
	}
	// The end reveals the order and lifts the mask.
	code, out = h.do("POST", "/api/compare/"+id+"/end", `{}`)
	if code != 200 || out["active"] != false {
		t.Fatalf("end: %d %v", code, out)
	}
	ls := labels(out)
	cur := strings.TrimSuffix(h.unit.currentFile(), ".wav")
	if ls[0]["contender"].(map[string]any)["profile"] != cur {
		t.Fatalf("label 1 was playing %s; reveal %v", cur, ls)
	}
	_, st = h.do("GET", "/api/state", "")
	if st["blind"] != false || st["profile"] != cur || st["compare"] != nil {
		t.Fatalf("after the end: %v", st)
	}
	if code, _ := h.do("POST", "/api/peq/sets/bass/apply", `{}`); code != 200 {
		t.Fatalf("EQ write after the end: %d", code)
	}
}

func TestABXOverHTTP(t *testing.T) {
	h := startCompare(t)
	setVolume(t, h, `{"db":-30}`)
	id := create(t, h, flatLoud)
	code, out := h.do("POST", "/api/compare/"+id+"/abx", `{"trials":5}`)
	if code != 200 || out["mode"] != "abx" {
		t.Fatalf("abx: %d %v", code, out)
	}
	if _, st := h.do("GET", "/api/state", ""); st["blind"] != true {
		t.Fatal("ABX is blind")
	}
	for n := range 5 {
		sel(t, h, id, "X")
		x := "A"
		if h.unit.currentFile() == "loud.wav" {
			x = "B"
		}
		sel(t, h, id, "A") // switching around is allowed
		if n == 2 {
			x = map[string]string{"A": "B", "B": "A"}[x] // one wrong
		}
		_, v := h.do("GET", "/api/compare/"+id, "")
		if b, _ := json.Marshal(v); strings.Contains(string(b), `"log"`) || strings.Contains(string(b), `"correct"`) {
			t.Fatalf("trial %d leaks: %s", n+1, b)
		}
		code, out = h.do("POST", "/api/compare/"+id+"/answer", `{"answer":"`+x+`"}`)
		if code != 200 {
			t.Fatalf("answer: %d %v", code, out)
		}
	}
	abx := out["abx"].(map[string]any)
	if out["active"] != false || abx["correct"] != 4.0 || math.Abs(abx["pValue"].(float64)-6.0/32) > 1e-12 || len(abx["log"].([]any)) != 5 {
		t.Fatalf("result %v", out)
	}
	if _, st := h.do("GET", "/api/state", ""); st["blind"] != false {
		t.Fatal("still blind after the last trial")
	}
}

func TestAbandonLiftsTheMaskAndForgets(t *testing.T) {
	h := startCompare(t)
	id := create(t, h, `{"mode":"blind","contenders":[{"profile":"flat","eq":"off"},{"profile":"loud","eq":"off"}]}`)
	if code, _ := h.do("DELETE", "/api/compare/"+id, ""); code != 200 {
		t.Fatal("abandon")
	}
	if _, st := h.do("GET", "/api/state", ""); st["blind"] != false || st["compare"] != nil {
		t.Fatalf("state %v", st)
	}
	if code, _ := h.do("GET", "/api/compare/"+id, ""); code != 404 {
		t.Fatalf("abandoned comparison still served: %d", code)
	}
	_, list := h.do("GET", "/api/compare", "")
	if list["active"] != nil {
		t.Fatalf("list %v", list)
	}
}
