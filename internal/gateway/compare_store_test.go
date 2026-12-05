package gateway_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/secret"
)

// unitWrites are the unit methods that change what plays.
var unitWrites = []string{
	"Mixer.setPlaybackChVolDBJSON", "Mixer.setPlaybackSwitchJSON", "Mixer.setSwitchJSON", "FilterManager.switchToFilter",
	"FilterManager.setCurrentProfileChannelDelay", "FilterManager.renameFilter", "FilterManager.duplicateFilter",
	"FilterManager.deleteFilter", "FilterManager.importProfileData", "ParaEQServer.updateFilters",
}

// storedCompare is a comparison gateway whose comparisons are kept in a file (sealed with key, or plain when key is
// nil), and a way to restart it: a new gateway on the same unit, data directory and files.
type storedCompare struct {
	t   *testing.T
	fu  *fakeUnit
	cfg gateway.Config
}

func newStoredCompare(t *testing.T, key secret.Key) (*storedCompare, *harness) {
	t.Helper()
	fu, dir := compareUnit(t)
	files := t.TempDir()
	sc := &storedCompare{t: t, fu: fu, cfg: gateway.Config{
		DataDir:          dir,
		EQSetsPath:       filepath.Join(files, "eq-sets.json"),
		CompareStorePath: filepath.Join(files, "compare.bin"),
		CompareKey:       key,
	}}
	h := startWith(t, fu, sc.cfg)
	if code, out := h.do("PUT", "/api/peq/sets/bass", `{"bands":[{"Fc":50,"dB":6,"Q":1.4}]}`); code != 200 {
		t.Fatalf("set: %d %v", code, out)
	}
	return sc, h
}

// restart stops h and starts a new gateway in its place. It reports how many unit writes the new one made by the
// time it was connected.
func (sc *storedCompare) restart(h *harness) (*harness, func() []string) {
	sc.t.Helper()
	h.stop()
	before := len(sc.fu.callSeq(unitWrites...))
	h2 := startWith(sc.t, sc.fu, sc.cfg)
	return h2, func() []string { return sc.fu.callSeq(unitWrites...)[before:] }
}

func viewOf(t *testing.T, h *harness, id string) string {
	t.Helper()
	code, v := h.do("GET", "/api/compare/"+id, "")
	if code != 200 {
		t.Fatalf("view %s: %d %v", id, code, v)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func TestABlindComparisonResumesAfterARestartWithItsSecretAndMask(t *testing.T) {
	key := &secret.Memory{} // the keychain, which outlives the gateway
	sc, h := newStoredCompare(t, key)
	setVolume(t, h, `{"db":-30}`)
	h.waitFor(func(s gateway.Snapshot) bool { return s.VolumeDB == -30 })
	id := create(t, h, `{"mode":"blind","contenders":[{"profile":"flat","eq":"bass"},{"profile":"loud","eq":"off"}]}`)
	plays := map[string]string{}
	for _, l := range []string{"2", "1"} {
		sel(t, h, id, l)
		plays[l] = h.unit.currentFile()
	}
	if code, _ := h.do("POST", "/api/compare/"+id+"/rate", `{"label":"2","rating":4}`); code != 200 {
		t.Fatal("rate")
	}
	if code, _ := h.do("POST", "/api/compare/"+id+"/trim", `{"label":"1","db":-0.5}`); code != 200 {
		t.Fatal("trim")
	}
	sel(t, h, id, "1") // the trim takes effect at the next switch
	master := h.unit.fakeMaster()
	before := viewOf(t, h, id)

	// The file says nothing to a casual look: not the contenders, not the order.
	raw, err := os.ReadFile(sc.cfg.CompareStorePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"flat", "loud", "bass", "perm", id} {
		if bytes.Contains(raw, []byte(leak)) {
			t.Fatalf("the comparison file holds %q in clear", leak)
		}
	}
	if st, _ := os.Stat(sc.cfg.CompareStorePath); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
	// It is headed by the format's name, which is odx's.
	if !bytes.HasPrefix(raw, []byte("odx-comparisons-v1\n")) {
		t.Fatalf("the comparison file begins %q", raw[:min(len(raw), 24)])
	}

	h2, writes := sc.restart(h)
	snap := h2.waitFor(func(s gateway.Snapshot) bool { return s.Blind && s.Compare != nil })
	if snap.Compare.ID != id || snap.Compare.Current != "1" {
		t.Fatalf("resumed %+v", snap.Compare)
	}
	_, st := h2.do("GET", "/api/state", "")
	if st["blind"] != true || st["profile"] != "" || st["volumeDb"] != -30.0 || !slices.Contains(st["masked"].([]any), any("profile")) {
		t.Fatalf("the restored comparison is not masked, or its base moved: %v", st)
	}
	if after := viewOf(t, h2, id); after != before {
		t.Fatalf("view after the restart:\n%s\nbefore:\n%s", after, before)
	}
	_, list := h2.do("GET", "/api/compare", "")
	if a, _ := list["active"].(map[string]any); a == nil || a["id"] != id {
		t.Fatalf("list %v", list)
	}
	if w := writes(); len(w) != 0 || h2.unit.fakeMaster() != master {
		t.Fatalf("the restore touched the unit: %v (Master %v, was %v)", w, h2.unit.fakeMaster(), master)
	}
	// Still blind: what would give it away is refused.
	if code, _ := h2.do("PUT", "/api/peq", `{"bands":[]}`); code != http.StatusConflict {
		t.Fatalf("PEQ write during the restored blind test: %d", code)
	}
	// The same numbers play the same contenders, at the same base.
	for _, l := range []string{"2", "1"} {
		out := sel(t, h2, id, l)
		if out["baseDb"] != -30.0 || h2.unit.currentFile() != plays[l] {
			t.Fatalf("after the restart %s plays %s (base %v); before it played %s", l, h2.unit.currentFile(), out["baseDb"], plays[l])
		}
	}
	code, out := h2.do("POST", "/api/compare/"+id+"/end", `{}`)
	if code != 200 {
		t.Fatalf("end: %d %v", code, out)
	}
	for _, lv := range labels(out) {
		want := strings.TrimSuffix(plays[lv["label"].(string)], ".wav")
		if lv["contender"].(map[string]any)["profile"] != want {
			t.Fatalf("reveal %v, but %s played %s", lv, lv["label"], want)
		}
		if lv["label"] == "2" && lv["rating"] != 4.0 || lv["label"] == "1" && lv["trimDb"] != -0.5 {
			t.Fatalf("rating or trim lost: %v", lv)
		}
	}
}

func TestABXProgressSurvivesARestart(t *testing.T) {
	sc, h := newStoredCompare(t, &secret.Memory{})
	setVolume(t, h, `{"db":-30}`)
	id := create(t, h, `{"mode":"abx","trials":5,"contenders":[{"profile":"flat","eq":"off"},{"profile":"loud","eq":"off"}]}`)
	truth := func(h *harness) string {
		sel(t, h, id, "X")
		if h.unit.currentFile() == "loud.wav" {
			return "B"
		}
		return "A"
	}
	for range 2 {
		if code, out := h.do("POST", "/api/compare/"+id+"/answer", `{"answer":"`+truth(h)+`"}`); code != 200 {
			t.Fatalf("answer: %d %v", code, out)
		}
	}
	x3 := truth(h)
	h2, _ := sc.restart(h)
	h2.waitFor(func(s gateway.Snapshot) bool { return s.Blind && s.Compare != nil })
	_, v := h2.do("GET", "/api/compare/"+id, "")
	if abx := v["abx"].(map[string]any); abx["answered"] != 2.0 || abx["trial"] != 3.0 || v["current"] != "X" {
		t.Fatalf("restored %v", v)
	}
	if got := truth(h2); got != x3 {
		t.Fatalf("trial 3's X is %s after the restart, %s before", got, x3)
	}
	var out map[string]any
	for n := 3; n <= 5; n++ {
		var code int
		if code, out = h2.do("POST", "/api/compare/"+id+"/answer", `{"answer":"`+truth(h2)+`"}`); code != 200 {
			t.Fatalf("answer %d: %d %v", n, code, out)
		}
	}
	if abx := out["abx"].(map[string]any); out["active"] != false || abx["correct"] != 5.0 || len(abx["log"].([]any)) != 5 {
		t.Fatalf("result %v", out)
	}
}

func TestEndedComparisonsSurviveARestartAndAbandonedOnesDoNot(t *testing.T) {
	sc, h := newStoredCompare(t, &secret.Memory{})
	var ended []string
	for range 2 {
		id := create(t, h, flatLoud)
		sel(t, h, id, "B")
		if code, _ := h.do("POST", "/api/compare/"+id+"/end", `{}`); code != 200 {
			t.Fatal("end")
		}
		ended = append(ended, id)
	}
	gone := create(t, h, `{"mode":"blind","contenders":[{"profile":"flat","eq":"off"},{"profile":"loud","eq":"off"}]}`)
	if code, _ := h.do("DELETE", "/api/compare/"+gone, ""); code != 200 {
		t.Fatal("abandon")
	}
	views := map[string]string{}
	for _, id := range ended {
		views[id] = viewOf(t, h, id)
	}
	h2, _ := sc.restart(h)
	for id, v := range views {
		if got := viewOf(t, h2, id); got != v {
			t.Fatalf("%s after the restart:\n%s\nbefore:\n%s", id, got, v)
		}
	}
	if code, _ := h2.do("GET", "/api/compare/"+gone, ""); code != 404 {
		t.Fatalf("the abandoned comparison came back: %d", code)
	}
	_, list := h2.do("GET", "/api/compare", "")
	if list["active"] != nil || len(list["comparisons"].([]any)) != 2 {
		t.Fatalf("list %v", list)
	}
	if h2.gw.Snapshot().Blind {
		t.Fatal("blind with no comparison running")
	}
	// A new comparison starts as usual, and the oldest drop out past ten.
	for range 10 {
		id := create(t, h2, flatLoud)
		if code, _ := h2.do("POST", "/api/compare/"+id+"/end", `{}`); code != 200 {
			t.Fatal("end")
		}
	}
	h3, _ := sc.restart(h2)
	_, list = h3.do("GET", "/api/compare", "")
	if n := len(list["comparisons"].([]any)); n != 10 {
		t.Fatalf("%d comparisons kept, want 10", n)
	}
	if code, _ := h3.do("GET", "/api/compare/"+ended[0], ""); code != 404 {
		t.Fatal("the oldest is still kept")
	}
}

func TestAnUnreadableComparisonFileIsReportedAndNeverOverwritten(t *testing.T) {
	for name, content := range map[string]func(sc *storedCompare) []byte{
		"garbage": func(*storedCompare) []byte { return []byte("not a comparison file") },
		"another key": func(sc *storedCompare) []byte {
			other, _, _ := newStoredCompareFile(t, &secret.Memory{})
			return other
		},
		"plain where sealed is expected": func(*storedCompare) []byte { return []byte(`{"version":1,"comparisons":[]}`) },
	} {
		t.Run(name, func(t *testing.T) {
			sc, h := newStoredCompare(t, &secret.Memory{})
			bad := content(sc)
			if err := os.WriteFile(sc.cfg.CompareStorePath, bad, 0o600); err != nil {
				t.Fatal(err)
			}
			h2, _ := sc.restart(h)
			code, out := h2.do("POST", "/api/compare", flatLoud)
			if code != http.StatusInternalServerError || !strings.Contains(out["error"].(string), sc.cfg.CompareStorePath) {
				t.Fatalf("start with an unreadable store: %d %v", code, out)
			}
			_, list := h2.do("GET", "/api/compare", "")
			if e, _ := list["storeError"].(string); !strings.Contains(e, "could not be read") {
				t.Fatalf("list does not report the store: %v", list)
			}
			if got, _ := os.ReadFile(sc.cfg.CompareStorePath); !bytes.Equal(got, bad) {
				t.Fatal("the unreadable file was overwritten")
			}
		})
	}
}

// newStoredCompareFile runs a comparison on a gateway storing with key and returns the file it left.
func newStoredCompareFile(t *testing.T, key secret.Key) ([]byte, *storedCompare, *harness) {
	t.Helper()
	sc, h := newStoredCompare(t, key)
	create(t, h, flatLoud)
	b, err := os.ReadFile(sc.cfg.CompareStorePath)
	if err != nil {
		t.Fatal(err)
	}
	return b, sc, h
}

func TestThePlainComparisonFileIsPrivateAndRestores(t *testing.T) {
	raw, sc, h := newStoredCompareFile(t, nil)
	var f map[string]any
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("the plain file is not JSON: %v", err)
	}
	if st, _ := os.Stat(sc.cfg.CompareStorePath); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
	_, list := h.do("GET", "/api/compare", "")
	id := list["active"].(map[string]any)["id"].(string)
	h2, _ := sc.restart(h)
	if _, list := h2.do("GET", "/api/compare", ""); list["active"] == nil || list["active"].(map[string]any)["id"] != id {
		t.Fatalf("list %v", list)
	}
}

func TestAComparisonFileThatDoesNotAddUpIsRefusedWhole(t *testing.T) {
	raw, sc, h := newStoredCompareFile(t, nil)
	var f map[string]any
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	delete(f, "active") // the comparison has not ended, yet is not the active one
	bad, _ := json.Marshal(f)
	if err := os.WriteFile(sc.cfg.CompareStorePath, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	h2, _ := sc.restart(h)
	_, list := h2.do("GET", "/api/compare", "")
	if e, _ := list["storeError"].(string); !strings.Contains(e, "not the active one") || len(list["comparisons"].([]any)) != 0 {
		t.Fatalf("list %v", list)
	}
	if h2.gw.Snapshot().Blind || h2.gw.Snapshot().Compare != nil {
		t.Fatal("part of a refused file was resumed")
	}
	if got, _ := os.ReadFile(sc.cfg.CompareStorePath); !bytes.Equal(got, bad) {
		t.Fatal("the refused file was overwritten")
	}
}

func TestWithoutAStoreComparisonsLiveInMemory(t *testing.T) {
	h := startCompare(t)
	id := create(t, h, flatLoud)
	_, list := h.do("GET", "/api/compare", "")
	if list["active"].(map[string]any)["id"] != id || list["storeError"] != nil {
		t.Fatalf("list %v", list)
	}
}

// activeCompare is the id of the comparison in progress, or "".
func activeCompare(t *testing.T, h *harness) string {
	t.Helper()
	code, out := h.do("GET", "/api/compare", "")
	if code != 200 {
		t.Fatalf("list: %d %v", code, out)
	}
	a, _ := out["active"].(map[string]any)
	id, _ := a["id"].(string)
	return id
}

func waitCompareEnded(t *testing.T, h *harness) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if activeCompare(t, h) == "" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the comparison is still in progress")
}

const twoContenders = `{"contenders":[{"profile":"flat","eq":"bass"},{"profile":"loud","eq":"off"}]}`

// A comparison the listener walked away from (the tab closed, the music stopped) must not stay "in progress" for
// ever: it blocks the next comparison and a reinstall. It ends by itself after Config.CompareIdle without an action.
func TestAComparisonNobodyTouchesEndsByItself(t *testing.T) {
	sc, h := newStoredCompare(t, nil)
	h.stop()
	sc.cfg.CompareIdle = 600 * time.Millisecond
	h = startWith(t, sc.fu, sc.cfg)
	id := create(t, h, twoContenders)
	// Each action is the listener still being there: the clock starts again.
	time.Sleep(400 * time.Millisecond)
	sel(t, h, id, "B")
	time.Sleep(400 * time.Millisecond)
	if got := activeCompare(t, h); got != id {
		t.Fatalf("ended %v after the last switch: active %q", 400*time.Millisecond, got)
	}
	before := len(sc.fu.callSeq(unitWrites...))
	waitCompareEnded(t, h)
	v := viewOf(t, h, id)
	if !strings.Contains(v, `"active":false`) || !strings.Contains(v, `"endedIdle":true`) {
		t.Fatalf("ended as idle: %s", v)
	}
	if w := sc.fu.callSeq(unitWrites...)[before:]; len(w) != 0 {
		t.Fatalf("ending an idle comparison leaves the unit playing what it played: %v", w)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Compare == nil })
	create(t, h, twoContenders) // the next one starts
	// It is kept as ended across a restart.
	h2, _ := sc.restart(h)
	if v := viewOf(t, h2, id); !strings.Contains(v, `"endedIdle":true`) {
		t.Fatalf("after a restart: %s", v)
	}
}

func TestAComparisonLeftIdleOverARestartEndsWhenTheGatewayStarts(t *testing.T) {
	sc, h := newStoredCompare(t, nil)
	h.stop()
	sc.cfg.CompareIdle = 300 * time.Millisecond
	h = startWith(t, sc.fu, sc.cfg)
	id := create(t, h, twoContenders)
	h.stop()
	time.Sleep(400 * time.Millisecond)
	h2 := startWith(t, sc.fu, sc.cfg)
	if got := activeCompare(t, h2); got != "" {
		t.Fatalf("resumed %q though it had been idle longer than the limit", got)
	}
	if v := viewOf(t, h2, id); !strings.Contains(v, `"endedIdle":true`) {
		t.Fatalf("ended as idle: %s", v)
	}
}

// Starting a comparison while a labelled one is open (left behind on Compare, then "Compare" pressed in Tune) takes
// its place: there is no secret to protect, and refusing made the listener go and end the old one by hand. A blind
// or ABX test in progress is still refused, since ending it reveals it.
func TestStartingAComparisonEndsALabelledOneInProgressButNotABlindOne(t *testing.T) {
	_, h := newStoredCompare(t, nil)
	first := create(t, h, twoContenders)
	if code, out := h.do("POST", "/api/compare/preview", twoContenders); code != 200 {
		t.Fatalf("a preview beside a labelled comparison: %d %v", code, out)
	}
	second := create(t, h, twoContenders)
	if got := activeCompare(t, h); got != second {
		t.Fatalf("active %q, want the new one %q", got, second)
	}
	if v := viewOf(t, h, first); !strings.Contains(v, `"active":false`) || strings.Contains(v, `"endedIdle"`) {
		t.Fatalf("the first is ended, and kept: %s", v)
	}
	if code, _ := h.do("POST", "/api/compare/"+second+"/end", ""); code != 200 {
		t.Fatal("end")
	}
	blind := create(t, h, `{"mode":"blind","contenders":[{"profile":"flat","eq":"bass"},{"profile":"loud","eq":"off"}]}`)
	for _, path := range []string{"/api/compare", "/api/compare/preview"} {
		if code, out := h.do("POST", path, twoContenders); code != 409 || !strings.Contains(out["error"].(string), blind) {
			t.Fatalf("%s during a blind test: %d %v", path, code, out)
		}
	}
	if got := activeCompare(t, h); got != blind {
		t.Fatalf("the blind test goes on: active %q", got)
	}
}

// A labelled comparison records which option the listener prefers (or none), during it and after it has ended, and
// keeps it across a restart; a blind one only before its reveal; nothing is sent to the unit for it.
func TestAPreferenceIsRecordedAndKept(t *testing.T) {
	sc, h := newStoredCompare(t, &secret.Memory{})
	id := create(t, h, flatLoud)
	sel(t, h, id, "A")
	writes := len(sc.fu.callSeq(unitWrites...))
	code, out := h.do("POST", "/api/compare/"+id+"/prefer", `{"label":"B"}`)
	if code != 200 || out["preference"] != "B" {
		t.Fatalf("prefer B: %d %v", code, out)
	}
	if got := len(sc.fu.callSeq(unitWrites...)); got != writes {
		t.Fatal("a preference wrote to the unit")
	}
	if code, out := h.do("POST", "/api/compare/"+id+"/prefer", `{"label":"X"}`); code != 400 {
		t.Fatalf("X in a labelled comparison: %d %v", code, out)
	}
	if code, _ := h.do("POST", "/api/compare/"+id+"/end", `{}`); code != 200 {
		t.Fatal("end")
	}
	if code, out := h.do("POST", "/api/compare/"+id+"/prefer", `{"label":"none"}`); code != 200 || out["preference"] != "none" {
		t.Fatalf("no preference after the end: %d %v", code, out)
	}
	blind := create(t, h, `{"mode":"blind","contenders":[{"profile":"flat","eq":"bass"},{"profile":"loud","eq":"off"}]}`)
	if code, out := h.do("POST", "/api/compare/"+blind+"/prefer", `{"label":"2"}`); code != 200 || out["preference"] != "2" {
		t.Fatalf("blind preference: %d %v", code, out)
	}
	if code, _ := h.do("POST", "/api/compare/"+blind+"/end", `{}`); code != 200 {
		t.Fatal("end blind")
	}
	if code, out := h.do("POST", "/api/compare/"+blind+"/prefer", `{"label":"1"}`); code != 409 {
		t.Fatalf("a blind preference changed after the reveal: %d %v", code, out)
	}
	before := viewOf(t, h, id)
	h2, _ := sc.restart(h)
	if got := viewOf(t, h2, id); got != before || !strings.Contains(got, `"preference":"none"`) {
		t.Fatalf("after the restart:\n%s\nbefore:\n%s", got, before)
	}
	if got := viewOf(t, h2, blind); !strings.Contains(got, `"preference":"2"`) {
		t.Fatalf("blind after the restart: %s", got)
	}
	if code, _ := h2.do("POST", "/api/compare/nope/prefer", `{"label":"A"}`); code != 404 {
		t.Fatal("an unknown comparison")
	}
}
