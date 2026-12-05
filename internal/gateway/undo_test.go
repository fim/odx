package gateway_test

import (
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/fim/odx/internal/gateway"
)

// Undo: every EQ or profile write from a client first snapshots the active variant (profile, bypass, its bands and
// its EQ off state); POST /api/undo puts the last snapshot back once.

func bandsFc(bs []map[string]any) []float64 {
	out := []float64{}
	for _, b := range bs {
		out = append(out, b["Fc"].(float64))
	}
	return out
}

func sameFc(got []map[string]any, want ...float64) bool {
	f := bandsFc(got)
	if len(f) != len(want) {
		return false
	}
	for i := range f {
		if math.Abs(f[i]-want[i]) > 1e-9 {
			return false
		}
	}
	return true
}

func undoInfo(t *testing.T, h *harness) map[string]any {
	t.Helper()
	_, st := h.do("GET", "/api/state", "")
	u, _ := st["undo"].(map[string]any)
	return u
}

func TestUndoPutsTheBandsBackAfterASetIsApplied(t *testing.T) {
	h := startSets(t, "")
	h.unit.setUnitPEQ(map[string]any{"Fc": 45.0, "dB": -6.0, "Q": 4.0, "channel": "L"})
	if u := undoInfo(t, h); u != nil {
		t.Fatalf("an undo before any write: %v", u)
	}
	h.do("PUT", "/api/peq/sets/room", `{"bands":[{"Fc":90,"dB":-3,"Q":5}]}`)
	if code, out := h.do("POST", "/api/peq/sets/room/apply", `{}`); code != 200 {
		t.Fatalf("apply: %d %v", code, out)
	}
	if !sameFc(h.unit.unitPEQ(), 90) {
		t.Fatalf("unit after apply %v", h.unit.unitPEQ())
	}
	u := undoInfo(t, h)
	if u == nil || !strings.Contains(u["what"].(string), "room") || u["profile"] != "tweeter_protected_allpass" || u["bands"] != 1.0 {
		t.Fatalf("undo info = %v", u)
	}
	code, out := h.do("POST", "/api/undo", `{}`)
	if code != 200 {
		t.Fatalf("undo: %d %v", code, out)
	}
	if !sameFc(h.unit.unitPEQ(), 45) || h.unit.unitPEQ()[0]["channel"] != "L" {
		t.Fatalf("unit after undo %v", h.unit.unitPEQ())
	}
	s := h.waitFor(func(s gateway.Snapshot) bool { return len(s.PEQ) == 1 && s.PEQ[0].Fc == 45 })
	if s.Undo != nil {
		t.Fatalf("the undo is still offered after it was used: %+v", s.Undo)
	}
	// One level: a second undo has nothing to put back.
	if code, out := h.do("POST", "/api/undo", `{}`); code != http.StatusConflict || !strings.Contains(out["error"].(string), "nothing to undo") {
		t.Fatalf("second undo: %d %v", code, out)
	}
}

func TestUndoCoversEveryEQWrite(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, body string
	}{
		{"put", "PUT", "/api/peq", `{"bands":[{"Fc":90,"dB":-3,"Q":5}]}`},
		{"rew", "POST", "/api/peq/import", `{"text":"Filter 1: ON PK Fc 90 Hz Gain -3 dB Q 5\n"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := startSets(t, "")
			h.unit.setUnitPEQ(map[string]any{"Fc": 45.0, "dB": -6.0, "Q": 4.0})
			if code, out := h.do(tc.method, tc.path, tc.body); code != 200 {
				t.Fatalf("write: %d %v", code, out)
			}
			if code, out := h.do("POST", "/api/undo", `{}`); code != 200 {
				t.Fatalf("undo: %d %v", code, out)
			}
			if !sameFc(h.unit.unitPEQ(), 45) {
				t.Fatalf("unit after undo %v", h.unit.unitPEQ())
			}
		})
	}
}

func TestUndoOfEQOffBringsTheBandsBack(t *testing.T) {
	h := startSets(t, "")
	h.unit.setUnitPEQ(map[string]any{"Fc": 45.0, "dB": -6.0, "Q": 4.0})
	if code, out := h.do("POST", "/api/peq/off", `{}`); code != 200 {
		t.Fatalf("off: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.PEQOff })
	if code, out := h.do("POST", "/api/undo", `{}`); code != 200 {
		t.Fatalf("undo: %d %v", code, out)
	}
	if !sameFc(h.unit.unitPEQ(), 45) {
		t.Fatalf("unit after undo %v", h.unit.unitPEQ())
	}
	h.waitFor(func(s gateway.Snapshot) bool { return !s.PEQOff })
	// The stash went with the undo: "on" now has nothing to restore.
	if code, _ := h.do("POST", "/api/peq/on", `{}`); code != http.StatusConflict {
		t.Fatalf("on after undoing off: %d", code)
	}
}

func TestUndoOfEQOnTurnsItOffAgainWithItsStash(t *testing.T) {
	h := startSets(t, "")
	h.unit.setUnitPEQ(map[string]any{"Fc": 45.0, "dB": -6.0, "Q": 4.0})
	h.do("POST", "/api/peq/off", `{}`)
	if code, out := h.do("POST", "/api/peq/on", `{}`); code != 200 {
		t.Fatalf("on: %d %v", code, out)
	}
	if code, out := h.do("POST", "/api/undo", `{}`); code != 200 {
		t.Fatalf("undo: %d %v", code, out)
	}
	if len(h.unit.unitPEQ()) != 0 {
		t.Fatalf("unit after undoing on %v", h.unit.unitPEQ())
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.PEQOff })
	if code, _ := h.do("POST", "/api/peq/on", `{}`); code != 200 {
		t.Fatal("on again")
	}
	if !sameFc(h.unit.unitPEQ(), 45) {
		t.Fatalf("the stash was lost: %v", h.unit.unitPEQ())
	}
}

func TestUndoSelectsThePreviousProfileVariantAndItsBands(t *testing.T) {
	h := startSets(t, "")
	h.unit.setUnitPEQ(map[string]any{"Fc": 45.0, "dB": -6.0, "Q": 4.0})
	selectProfile(t, h, "listening room", true)
	if u := undoInfo(t, h); u == nil || u["profile"] != "tweeter_protected_allpass" || u["bypassed"] != false {
		t.Fatalf("undo info = %v", u)
	}
	h.unit.setUnitPEQ() // the bypass form loads its own (here: no) bands
	if code, out := h.do("POST", "/api/undo", `{}`); code != 200 {
		t.Fatalf("undo: %d %v", code, out)
	}
	if f := h.unit.currentFile(); f != "tweeter_protected_allpass.wav" {
		t.Fatalf("unit plays %s after undo", f)
	}
	if !sameFc(h.unit.unitPEQ(), 45) {
		t.Fatalf("unit bands after undo %v", h.unit.unitPEQ())
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Profile == "tweeter_protected_allpass" && !s.Bypassed })
}

func TestUndoOfTheBypassSwitch(t *testing.T) {
	h := startSets(t, "")
	selectProfile(t, h, "listening room", false)
	if code, out := h.do("POST", "/api/profile/bypass", `{"on":true}`); code != 200 {
		t.Fatalf("bypass: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Bypassed })
	if code, out := h.do("POST", "/api/undo", `{}`); code != 200 {
		t.Fatalf("undo: %d %v", code, out)
	}
	if f := h.unit.currentFile(); f != "listening room.wav" {
		t.Fatalf("unit plays %s after undo", f)
	}
}

func TestAFailedWriteKeepsTheEarlierUndo(t *testing.T) {
	h := startSets(t, "")
	h.unit.setUnitPEQ(map[string]any{"Fc": 45.0, "dB": -6.0, "Q": 4.0})
	h.do("PUT", "/api/peq", `{"bands":[{"Fc":90,"dB":-3,"Q":5}]}`)
	before := undoInfo(t, h)
	setFake(h, func(f *fakeUnit) { f.failPEQWrite = true })
	if code, _ := h.do("PUT", "/api/peq", `{"bands":[{"Fc":1000,"dB":-3,"Q":5}]}`); code == 200 {
		t.Fatal("the failing write succeeded")
	}
	if after := undoInfo(t, h); after == nil || after["id"] != before["id"] {
		t.Fatalf("undo after a failed write = %v, before %v", after, before)
	}
	setFake(h, func(f *fakeUnit) { f.failPEQWrite = false })
	h.do("POST", "/api/undo", `{}`)
	if !sameFc(h.unit.unitPEQ(), 45) {
		t.Fatalf("unit after undo %v", h.unit.unitPEQ())
	}
}

// Deleting the snapshot's profile drops the snapshot, so undo has nothing to put back (and never a deleted profile).
func TestUndoAfterItsProfileWasDeletedHasNothingToDo(t *testing.T) {
	h := startSets(t, "")
	selectProfile(t, h, "listening room", false)
	selectProfile(t, h, "tweeter_protected_allpass", false)
	if code, out := h.do("POST", "/api/profile/delete", `{"name":"listening room"}`); code != 200 {
		t.Fatalf("delete: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return !hasProfile("listening room")(s) })
	if code, out := h.do("POST", "/api/undo", `{}`); code != http.StatusConflict || !strings.Contains(out["error"].(string), "nothing to undo") {
		t.Fatalf("undo to a deleted profile: %d %v", code, out)
	}
}

func TestUndoIsRefusedAndHiddenDuringABlindComparison(t *testing.T) {
	h := startCompare(t)
	if code, out := h.do("PUT", "/api/peq", `{"bands":[{"Fc":90,"dB":-3,"Q":5}]}`); code != 200 {
		t.Fatalf("put: %d %v", code, out)
	}
	if undoInfo(t, h) == nil {
		t.Fatal("no undo after a write")
	}
	id := create(t, h, `{"mode":"blind","contenders":[{"profile":"flat","eq":"bass"},{"profile":"loud","eq":"bass"}]}`)
	sel(t, h, id, "1")
	if u := undoInfo(t, h); u != nil {
		t.Fatalf("the blind snapshot offers an undo (it names a profile): %v", u)
	}
	if code, _ := h.do("POST", "/api/undo", `{}`); code != http.StatusConflict {
		t.Fatalf("undo during a blind test: %d", code)
	}
	// Starting the comparison dropped the snapshot: undoing it afterwards would undo the comparison's switches.
	h.do("POST", "/api/compare/"+id+"/end", `{}`)
	if u := undoInfo(t, h); u != nil {
		t.Fatalf("an undo from before the comparison survived it: %v", u)
	}
}

func TestUndoNeedsJSONLikeEveryWrite(t *testing.T) {
	h := startSets(t, "")
	if code, _ := h.doWith("POST", "/api/undo", `{}`, map[string]string{"Content-Type": "text/plain"}); code != http.StatusUnsupportedMediaType {
		t.Fatalf("undo as text/plain: %d", code)
	}
}

func TestUndoIsDroppedWhenItsProfileGoes(t *testing.T) {
	// A profile deleted (and maybe imported again under its name) is not the profile the snapshot was taken on.
	h := startSets(t, "")
	selectProfile(t, h, "listening room", false)
	if code, out := h.do("PUT", "/api/peq", `{"bands":[{"Fc":90,"dB":-3,"Q":5}]}`); code != 200 {
		t.Fatalf("put: %d %v", code, out)
	}
	selectProfile(t, h, "tweeter_protected_allpass", false) // the snapshot now names listening room
	if u := undoInfo(t, h); u == nil || u["profile"] != "listening room" {
		t.Fatalf("undo info = %v", u)
	}
	if code, out := h.do("POST", "/api/profile/delete", `{"name":"listening room"}`); code != 200 {
		t.Fatalf("delete: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return !hasProfile("listening room")(s) })
	if u := undoInfo(t, h); u != nil {
		t.Fatalf("the snapshot of a deleted profile is still offered: %v", u)
	}
}

func TestAFailedRestoreOfAnOffEQLeavesTheStashAsItWas(t *testing.T) {
	h := startSets(t, "")
	h.unit.setUnitPEQ(map[string]any{"Fc": 45.0, "dB": -6.0, "Q": 4.0})
	h.do("POST", "/api/peq/off", `{}`)
	h.do("POST", "/api/peq/on", `{}`)
	setFake(h, func(f *fakeUnit) { f.failPEQWrite = true })
	if code, _ := h.do("POST", "/api/undo", `{}`); code == 200 {
		t.Fatal("the restore succeeded although the unit refused the write")
	}
	// The unit still plays the bands: the EQ must not be reported off, and "on" has nothing to restore.
	if s := h.gw.Snapshot(); s.PEQOff {
		t.Fatal("the EQ is reported off while the unit still has its bands")
	}
	if u := undoInfo(t, h); u == nil {
		t.Fatal("a failed restore dropped the snapshot; it should be kept for a retry")
	}
	setFake(h, func(f *fakeUnit) { f.failPEQWrite = false })
	if code, out := h.do("POST", "/api/undo", `{}`); code != 200 {
		t.Fatalf("retry: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.PEQOff })
}
