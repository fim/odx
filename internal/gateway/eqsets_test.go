package gateway_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/fim/odx/internal/gateway"
)

// unitPEQ is the fake unit's band list, as JSON, for comparing what actually reached the unit.
func (f *fakeUnit) unitPEQ() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := json.Marshal(f.peq)
	var out []map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func (f *fakeUnit) setUnitPEQ(bands ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.peq = []any{}
	for i, b := range bands {
		b["type"], b["id"] = "BPF", i
		f.peq = append(f.peq, b)
	}
}

func startSets(t *testing.T, path string) *harness {
	t.Helper()
	return startWith(t, newFakeUnit(t), gateway.Config{EQSetsPath: path})
}

// setNames lists the stored sets as name:bandCount, in the order the API returns them.
func setNames(t *testing.T, h *harness) (names []string, off bool) {
	t.Helper()
	code, out := h.do("GET", "/api/peq/sets", "")
	if code != 200 {
		t.Fatalf("list: %d %v", code, out)
	}
	sets, ok := out["sets"].([]any)
	if !ok {
		t.Fatalf("sets is not a list: %v", out)
	}
	for _, s := range sets {
		m := s.(map[string]any)
		names = append(names, m["name"].(string)+":"+strconv.Itoa(len(m["bands"].([]any))))
	}
	return names, out["off"] == true
}

func TestEQSetSaveCurrentReadsTheUnitNotTheSnapshot(t *testing.T) {
	h := startSets(t, "")
	// The unit's bands change behind the gateway's back: the cached snapshot still says none.
	h.unit.setUnitPEQ(map[string]any{"Fc": 45.0, "dB": -6.0, "Q": 4.0, "channel": "R"}, map[string]any{"Fc": 90.0, "dB": -3.0, "Q": 5.0})
	code, out := h.do("PUT", "/api/peq/sets/Late%20night", `{}`)
	if code != 200 {
		t.Fatalf("save: %d %v", code, out)
	}
	if out["name"] != "Late night" || len(out["bands"].([]any)) != 2 {
		t.Fatalf("save reply = %v", out)
	}
	_, list := h.do("GET", "/api/peq/sets", "")
	got := list["sets"].([]any)[0].(map[string]any)
	b0 := got["bands"].([]any)[0].(map[string]any)
	if got["name"] != "Late night" || b0["Fc"] != 45.0 || b0["channel"] != "R" {
		t.Fatalf("stored = %v", got)
	}
	if n := len(h.unit.calls("ParaEQServer.updateFilters")); n != 0 {
		t.Fatalf("saving wrote to the unit %d times", n)
	}
}

func TestEQSetSaveExplicitListSortedAndDelete(t *testing.T) {
	h := startSets(t, "")
	if code, out := h.do("PUT", "/api/peq/sets/b-flat", `{"bands":[]}`); code != 200 {
		t.Fatalf("save empty: %d %v", code, out)
	}
	if code, out := h.do("PUT", "/api/peq/sets/A%20bass", `{"bands":[{"Fc":40,"dB":-4,"Q":3,"channel":"L"},{"Fc":80,"dB":-2,"Q":2}]}`); code != 200 {
		t.Fatalf("save explicit: %d %v", code, out)
	}
	names, off := setNames(t, h)
	if strings.Join(names, ",") != "A bass:2,b-flat:0" || off {
		t.Fatalf("list = %v off=%v", names, off)
	}
	// Re-saving under the same name replaces the set.
	h.do("PUT", "/api/peq/sets/b-flat", `{"bands":[{"Fc":1000,"dB":1,"Q":1}]}`)
	if names, _ := setNames(t, h); strings.Join(names, ",") != "A bass:2,b-flat:1" {
		t.Fatalf("after replace = %v", names)
	}
	if code, _ := h.do("DELETE", "/api/peq/sets/b-flat", `{}`); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	if names, _ := setNames(t, h); strings.Join(names, ",") != "A bass:2" {
		t.Fatalf("after delete = %v", names)
	}
	if code, _ := h.do("DELETE", "/api/peq/sets/b-flat", `{}`); code != 404 {
		t.Fatalf("deleting a missing set: %d", code)
	}
	// Bands outside the unit's limits are refused at save time, not at apply time.
	if code, _ := h.do("PUT", "/api/peq/sets/bad", `{"bands":[{"Fc":1,"dB":0,"Q":1}]}`); code != 400 {
		t.Fatalf("invalid band saved: %d", code)
	}
}

func TestEQSetApplyWritesTheUnitAndTheSnapshot(t *testing.T) {
	h := startSets(t, "")
	h.do("PUT", "/api/peq/sets/room", `{"bands":[{"Fc":39,"dB":-5.5,"Q":4.3,"channel":"L"},{"Fc":90,"dB":-6,"Q":6,"channel":"R"}]}`)
	code, out := h.do("POST", "/api/peq/sets/room/apply", `{}`)
	if code != 200 {
		t.Fatalf("apply: %d %v", code, out)
	}
	if len(out["bands"].([]any)) != 2 {
		t.Fatalf("apply reply = %v", out)
	}
	ub := h.unit.unitPEQ()
	if len(ub) != 2 || ub[0]["Fc"] != 39.0 || ub[0]["channel"] != "L" || ub[1]["Fc"] != 90.0 {
		t.Fatalf("unit bands = %v", ub)
	}
	s := h.gw.Snapshot()
	if len(s.PEQ) != 2 || s.PEQ[1].Channel != "R" {
		t.Fatalf("snapshot not updated by the apply itself: %+v", s.PEQ)
	}
	if code, _ := h.do("POST", "/api/peq/sets/nope/apply", `{}`); code != 404 {
		t.Fatalf("applying a missing set: %d", code)
	}
}

func TestEQSetBadNames(t *testing.T) {
	h := startSets(t, "")
	for _, name := range []string{"%20%20", "a%2Fb", strings.Repeat("x", 65), "tab%09in"} {
		if code, out := h.do("PUT", "/api/peq/sets/"+name, `{"bands":[]}`); code != 400 {
			t.Errorf("name %q: %d %v", name, code, out)
		}
	}
	// Surrounding spaces are trimmed, not kept as part of the name.
	if code, out := h.do("PUT", "/api/peq/sets/%20padded%20", `{"bands":[]}`); code != 200 || out["name"] != "padded" {
		t.Fatalf("padded: %d %v", code, out)
	}
	if code, _ := h.do("PUT", "/api/peq/sets/"+strings.Repeat("é", 64), `{"bands":[]}`); code != 200 {
		t.Fatalf("64 characters (not bytes) must be allowed: %d", code)
	}
}

func TestEQOffAndOnRoundTripSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eq-sets.json")
	h := startSets(t, path)
	if code, _ := h.do("PUT", "/api/peq", `{"bands":[{"Fc":120,"dB":-3,"Q":2},{"Fc":60,"dB":-2,"Q":5,"channel":"R"}]}`); code != 200 {
		t.Fatal("seeding the PEQ failed")
	}
	if code, out := h.do("POST", "/api/peq/off", `{}`); code != 200 {
		t.Fatalf("off: %d %v", code, out)
	}
	if ub := h.unit.unitPEQ(); len(ub) != 0 {
		t.Fatalf("EQ still on the unit: %v", ub)
	}
	if s := h.gw.Snapshot(); !s.PEQOff || len(s.PEQ) != 0 {
		t.Fatalf("snapshot after off: off=%v peq=%v", s.PEQOff, s.PEQ)
	}
	// Off again is a no-op: it must not stash the now-empty EQ over the real one.
	if code, _ := h.do("POST", "/api/peq/off", `{}`); code != 200 {
		t.Fatalf("second off: %d", code)
	}

	// A restarted gateway still knows what to turn back on.
	h2 := startSets(t, path)
	if _, off := setNames(t, h2); !off {
		t.Fatal("the stash did not survive a restart")
	}
	if !h2.gw.Snapshot().PEQOff {
		t.Fatal("restarted snapshot does not say the EQ is off")
	}
	code, out := h2.do("POST", "/api/peq/on", `{}`)
	if code != 200 || len(out["bands"].([]any)) != 2 {
		t.Fatalf("on: %d %v", code, out)
	}
	if ub := h2.unit.unitPEQ(); len(ub) != 2 || ub[1]["channel"] != "R" {
		t.Fatalf("unit bands after on = %v", ub)
	}
	if s := h2.gw.Snapshot(); s.PEQOff || len(s.PEQ) != 2 {
		t.Fatalf("snapshot after on: %+v", s.PEQ)
	}
	if code, _ := h2.do("POST", "/api/peq/on", `{}`); code != http.StatusConflict {
		t.Fatalf("on without a stash: %d", code)
	}
	h3 := startSets(t, path)
	if _, off := setNames(t, h3); off {
		t.Fatal("on did not clear the persisted stash")
	}
}

func TestAnyOtherEQWriteDropsTheOffStash(t *testing.T) {
	h := startSets(t, "")
	h.do("PUT", "/api/peq", `{"bands":[{"Fc":120,"dB":-3,"Q":2}]}`)
	h.do("POST", "/api/peq/off", `{}`)
	if code, _ := h.do("PUT", "/api/peq", `{"bands":[{"Fc":800,"dB":1,"Q":1}]}`); code != 200 {
		t.Fatal("PUT /api/peq failed")
	}
	if _, off := setNames(t, h); off || h.gw.Snapshot().PEQOff {
		t.Fatal("PUT /api/peq left the stash behind")
	}
	if code, _ := h.do("POST", "/api/peq/on", `{}`); code != http.StatusConflict {
		t.Fatalf("on resurrected stale bands: %d", code)
	}
	if ub := h.unit.unitPEQ(); len(ub) != 1 || ub[0]["Fc"] != 800.0 {
		t.Fatalf("unit bands = %v", ub)
	}

	// Applying a set and importing REW text drop it too.
	h.do("POST", "/api/peq/off", `{}`)
	h.do("PUT", "/api/peq/sets/s", `{"bands":[{"Fc":50,"dB":-1,"Q":1}]}`)
	h.do("POST", "/api/peq/sets/s/apply", `{}`)
	if _, off := setNames(t, h); off {
		t.Fatal("applying a set left the stash behind")
	}
	h.do("POST", "/api/peq/off", `{}`)
	if code, _ := h.do("POST", "/api/peq/import", `{"text":`+jsonString("Filter 1: ON PK Fc 100 Hz Gain -1 dB Q 1\n")+`}`); code != 200 {
		t.Fatal("import failed")
	}
	if _, off := setNames(t, h); off {
		t.Fatal("a REW import left the stash behind")
	}
}

// selectProfile switches the unit and waits until the snapshot shows that variant.
func selectProfile(t *testing.T, h *harness, name string, bypass bool) {
	t.Helper()
	if code, out := h.do("POST", "/api/profile", `{"name":`+jsonString(name)+`,"bypass":`+strconv.FormatBool(bypass)+`}`); code != 200 {
		t.Fatalf("profile %s: %d %v", name, code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Profile == name && s.Bypassed == bypass })
}

func setFake(h *harness, fn func(f *fakeUnit)) {
	h.unit.mu.Lock()
	defer h.unit.mu.Unlock()
	fn(h.unit)
}

// The unit keeps bands per profile variant (profile, bypassed): a stash belongs to the variant it was taken from,
// survives switching away and back, and "on" restores it only on that variant. (The fake unit has one band list for
// all profiles; these tests check the stash bookkeeping, not a per-profile model.)
func TestTheOffStashBelongsToItsProfileVariant(t *testing.T) {
	h := startSets(t, "")
	selectProfile(t, h, "listening room", false)
	h.do("PUT", "/api/peq", `{"bands":[{"Fc":120,"dB":-3,"Q":2}]}`)
	if code, out := h.do("POST", "/api/peq/off", `{}`); code != 200 {
		t.Fatalf("off: %d %v", code, out)
	}
	selectProfile(t, h, "listening room", true)
	if h.gw.Snapshot().PEQOff {
		t.Fatal("the bypass variant shows the other variant's off state")
	}
	if _, off := setNames(t, h); off {
		t.Fatal("GET says off on a variant without a stash")
	}
	code, out := h.do("POST", "/api/peq/on", `{}`)
	if code != http.StatusConflict || !strings.Contains(out["error"].(string), "listening room") {
		t.Fatalf("on from another variant: %d %v", code, out)
	}
	if ub := h.unit.unitPEQ(); len(ub) != 0 {
		t.Fatalf("on wrote bands on the wrong variant: %v", ub)
	}
	selectProfile(t, h, "listening room", false)
	if !h.gw.Snapshot().PEQOff {
		t.Fatal("switching back lost the stash")
	}
	if code, out := h.do("POST", "/api/peq/on", `{}`); code != 200 || len(out["bands"].([]any)) != 1 {
		t.Fatalf("on: %d %v", code, out)
	}
}

func TestEachVariantKeepsItsOwnStashAcrossARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eq-sets.json")
	h := startSets(t, path)
	selectProfile(t, h, "listening room", false)
	h.do("PUT", "/api/peq", `{"bands":[{"Fc":120,"dB":-3,"Q":2}]}`)
	h.do("POST", "/api/peq/off", `{}`)
	selectProfile(t, h, "headphones", false)
	h.do("PUT", "/api/peq", `{"bands":[{"Fc":900,"dB":2,"Q":1},{"Fc":3000,"dB":-1,"Q":2}]}`)
	h.do("POST", "/api/peq/off", `{}`)
	selectProfile(t, h, "tweeter_protected_allpass", false)
	// An EQ write drops only the stash of the variant it writes: this one has none, the others keep theirs.
	h.do("PUT", "/api/peq", `{"bands":[{"Fc":50,"dB":-1,"Q":1}]}`)

	h2 := startSets(t, path)
	selectProfile(t, h2, "headphones", false)
	if code, out := h2.do("POST", "/api/peq/on", `{}`); code != 200 || len(out["bands"].([]any)) != 2 {
		t.Fatalf("headphones on after restart: %d %v", code, out)
	}
	selectProfile(t, h2, "listening room", false)
	if code, out := h2.do("POST", "/api/peq/on", `{}`); code != 200 || len(out["bands"].([]any)) != 1 {
		t.Fatalf("listening room on after restart: %d %v", code, out)
	}
}

func TestAnEQWriteDropsOnlyItsOwnVariantsStash(t *testing.T) {
	h := startSets(t, "")
	selectProfile(t, h, "listening room", false)
	h.do("PUT", "/api/peq", `{"bands":[{"Fc":120,"dB":-3,"Q":2}]}`)
	h.do("POST", "/api/peq/off", `{}`)
	selectProfile(t, h, "listening room", true)
	h.do("PUT", "/api/peq", `{"bands":[{"Fc":200,"dB":-2,"Q":2}]}`)
	h.do("POST", "/api/peq/off", `{}`)
	h.do("PUT", "/api/peq", `{"bands":[{"Fc":300,"dB":-2,"Q":2}]}`) // drops the bypass variant's stash
	if code, _ := h.do("POST", "/api/peq/on", `{}`); code != http.StatusConflict {
		t.Fatalf("bypass variant still off after a write: %d", code)
	}
	selectProfile(t, h, "listening room", false)
	if !h.gw.Snapshot().PEQOff {
		t.Fatal("a write on the bypass variant dropped the normal variant's stash")
	}
}

func TestOffIsRefusedWhenTheUnitCannotNameTheActiveProfile(t *testing.T) {
	h := startSets(t, "")
	h.do("PUT", "/api/peq", `{"bands":[{"Fc":120,"dB":-3,"Q":2}]}`)
	setFake(h, func(f *fakeUnit) { f.current = "" })
	code, out := h.do("POST", "/api/peq/off", `{}`)
	if code == 200 || !strings.Contains(out["error"].(string), "profile") {
		t.Fatalf("off without a known profile: %d %v", code, out)
	}
	if ub := h.unit.unitPEQ(); len(ub) != 1 {
		t.Fatalf("the EQ was cleared anyway: %v", ub)
	}
}

func TestOffKeepsTheStashWhenOnlyTheReadBackFails(t *testing.T) {
	h := startSets(t, "")
	h.do("PUT", "/api/peq", `{"bands":[{"Fc":120,"dB":-3,"Q":2}]}`)
	setFake(h, func(f *fakeUnit) { f.failPEQReadBack = true })
	if code, _ := h.do("POST", "/api/peq/off", `{}`); code == 200 {
		t.Fatal("a failed read-back was reported as success")
	}
	if ub := h.unit.unitPEQ(); len(ub) != 0 {
		t.Fatalf("the clear did not reach the unit: %v", ub)
	}
	setFake(h, func(f *fakeUnit) { f.failPEQReadBack = false })
	// The unit's EQ is empty: the stash is the only copy of the bands and must still be there.
	if code, out := h.do("POST", "/api/peq/on", `{}`); code != 200 || len(out["bands"].([]any)) != 1 {
		t.Fatalf("on: %d %v", code, out)
	}
}

func TestOffRollsBackTheStashWhenTheClearIsRefused(t *testing.T) {
	h := startSets(t, "")
	h.do("PUT", "/api/peq", `{"bands":[{"Fc":120,"dB":-3,"Q":2}]}`)
	setFake(h, func(f *fakeUnit) { f.failPEQWrite = true })
	if code, _ := h.do("POST", "/api/peq/off", `{}`); code == 200 {
		t.Fatal("a refused clear was reported as success")
	}
	if _, off := setNames(t, h); off || h.gw.Snapshot().PEQOff {
		t.Fatal("the EQ is still on, but the gateway says off")
	}
}

func TestAWriteDropsTheStashEvenWhenItsReadBackFails(t *testing.T) {
	h := startSets(t, "")
	h.do("PUT", "/api/peq", `{"bands":[{"Fc":120,"dB":-3,"Q":2}]}`)
	h.do("POST", "/api/peq/off", `{}`)
	setFake(h, func(f *fakeUnit) { f.failPEQReadBack = true })
	h.do("PUT", "/api/peq", `{"bands":[{"Fc":800,"dB":1,"Q":1}]}`)
	setFake(h, func(f *fakeUnit) { f.failPEQReadBack = false })
	if code, _ := h.do("POST", "/api/peq/on", `{}`); code != http.StatusConflict {
		t.Fatalf("on would overwrite the bands just written: %d", code)
	}
	if ub := h.unit.unitPEQ(); len(ub) != 1 || ub[0]["Fc"] != 800.0 {
		t.Fatalf("unit bands = %v", ub)
	}
}

func TestSaveCurrentWhileOffSavesTheStashedBands(t *testing.T) {
	h := startSets(t, "")
	h.do("PUT", "/api/peq", `{"bands":[{"Fc":120,"dB":-3,"Q":2},{"Fc":60,"dB":-2,"Q":5}]}`)
	h.do("POST", "/api/peq/off", `{}`)
	if code, out := h.do("PUT", "/api/peq/sets/kept", `{}`); code != 200 || len(out["bands"].([]any)) != 2 {
		t.Fatalf("save while off: %d %v", code, out)
	}
}

func TestListingSetsReportsAFileThatCannotBeRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eq-sets.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := startSets(t, path)
	code, out := h.do("GET", "/api/peq/sets", "")
	if msg, _ := out["error"].(string); code < 500 || !strings.Contains(msg, path) {
		t.Fatalf("list with an unreadable file: %d %v", code, out)
	}
}

// The first version of the file held one stash as an object; it still loads.
func TestASingleStashFileFromTheFirstFormatLoads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eq-sets.json")
	old := `{"sets":{},"off":{"profile":"tweeter_protected_allpass","bypassed":false,"bands":[{"Fc":120,"dB":-3,"Q":2}]}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	h := startSets(t, path)
	h.waitFor(func(s gateway.Snapshot) bool { return s.PEQOff })
	if code, out := h.do("POST", "/api/peq/on", `{}`); code != 200 || len(out["bands"].([]any)) != 1 {
		t.Fatalf("on: %d %v", code, out)
	}
}

func TestDotNamesAreRefused(t *testing.T) {
	h := startSets(t, "")
	for _, name := range []string{"%2E", "%2E%2E"} {
		h.do("PUT", "/api/peq/sets/"+name, `{"bands":[]}`)
	}
	if names, _ := setNames(t, h); len(names) != 0 {
		t.Fatalf("stored %v", names)
	}
}

func TestEQSetsFileThatCannotBeReadIsNeverOverwritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eq-sets.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := startSets(t, path)
	if code, _ := h.do("PUT", "/api/peq/sets/x", `{"bands":[]}`); code == 200 {
		t.Fatal("a save replaced a sets file the gateway could not read")
	}
	if b, _ := os.ReadFile(path); string(b) != "{not json" {
		t.Fatalf("file changed: %q", b)
	}
}

func TestEQSetsWithTheUnitOffline(t *testing.T) {
	h := startSets(t, "")
	h.unit.srv.Close()
	h.waitFor(func(s gateway.Snapshot) bool { return !s.Connected })
	if code, _ := h.do("PUT", "/api/peq/sets/x", `{}`); code != http.StatusServiceUnavailable {
		t.Fatalf("save current offline: %d", code)
	}
	// An explicit set needs no unit.
	if code, _ := h.do("PUT", "/api/peq/sets/x", `{"bands":[]}`); code != 200 {
		t.Fatalf("save explicit offline: %d", code)
	}
}

// The EQ designer checks its bands against the limits the gateway enforces, which it reads here; they need no unit.
func TestPEQLimitsArePublished(t *testing.T) {
	h := start(t)
	h.unit.srv.Close()
	h.waitFor(func(s gateway.Snapshot) bool { return !s.Connected })
	code, out := h.do("GET", "/api/peq/limits", "")
	if code != 200 {
		t.Fatalf("limits: %d %v", code, out)
	}
	want := map[string]any{"fcMinHz": 10.0, "fcMaxHz": 24000.0, "gainMinDb": -24.0, "gainMaxDb": 24.0, "qMin": 0.1, "qMax": 30.0}
	for k, v := range want {
		if out[k] != v {
			t.Errorf("%s = %v, want %v", k, out[k], v)
		}
	}
	if ch, _ := json.Marshal(out["channels"]); string(ch) != `["","L","R"]` {
		t.Errorf("channels = %s", ch)
	}
}
