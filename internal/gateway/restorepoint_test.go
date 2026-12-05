package gateway_test

import (
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/fir/firtest"
	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/unit"
	"github.com/fim/odx/internal/writes"
)

// The gateway-held restore point (docs/DESIGN.md, "The restore point"): a measurement run records what the unit has
// before its first write, in the gateway, and the gateway puts all of it back in one request, or by itself when the
// run is not heard from any more.

const (
	bandA = `{"Fc":50,"dB":-3,"Q":4}`
	bandB = `{"Fc":80,"dB":-2,"Q":3}`
	bandC = `{"Fc":200,"dB":-1,"Q":2}`
)

type rpPaths struct{ sets, point string }

func rpStart(t *testing.T, cfg gateway.Config, tune ...func(*fakeUnit)) (*harness, rpPaths) {
	t.Helper()
	dir := t.TempDir()
	p := rpPaths{filepath.Join(dir, "eq-sets.json"), filepath.Join(dir, "restore-point.json")}
	fu := newFakeUnit(t)
	fu.perVariantPEQ = true
	for _, f := range tune {
		f(fu)
	}
	cfg.EQSetsPath, cfg.RestorePointPath = p.sets, p.point
	if cfg.RestoreIdle == 0 {
		cfg.RestoreIdle = -1 // no watchdog unless the test is about it
	}
	return startWith(t, fu, cfg), p
}

// as sends a write the way a run does: with its run id, so the gateway knows the write as the run's own.
func (h *harness) as(run, method, path, body string) (int, map[string]any) {
	h.t.Helper()
	return h.doWith(method, path, body, map[string]string{"Content-Type": "application/json", "X-Odx-Run": run})
}

func (h *harness) ok(method, path, body string) map[string]any {
	h.t.Helper()
	code, out := h.do(method, path, body)
	if code != 200 {
		h.t.Fatalf("%s %s: %d %v", method, path, code, out)
	}
	return out
}

func (h *harness) okAs(run, method, path, body string) map[string]any {
	h.t.Helper()
	code, out := h.as(run, method, path, body)
	if code != 200 {
		h.t.Fatalf("%s %s as %s: %d %v", method, path, run, code, out)
	}
	return out
}

// pendingPoint is GET /api/restore-point: the pending point, or nil.
func pendingPoint(t *testing.T, h *harness) map[string]any {
	t.Helper()
	resp, err := http.Get(h.http.URL + "/api/restore-point")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/restore-point: %d", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("GET /api/restore-point: %v", err)
	}
	return out
}

// briefPoint is the snapshot's compact restorePoint, or nil.
func briefPoint(t *testing.T, h *harness) map[string]any {
	t.Helper()
	_, st := h.do("GET", "/api/state", "")
	b, _ := st["restorePoint"].(map[string]any)
	return b
}

func stepsOf(out map[string]any) (all []string, failed []string) {
	steps, _ := out["steps"].([]any)
	for _, s := range steps {
		m := s.(map[string]any)
		all = append(all, m["what"].(string))
		if m["ok"] != true {
			failed = append(failed, m["what"].(string)+": "+m["error"].(string))
		}
	}
	return all, failed
}

func eqAndProfileWrites(h *harness) int {
	return len(h.unit.calls("ParaEQServer.updateFilters")) + len(h.unit.calls("FilterManager.switchToFilter"))
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func jsonOf(v any) string { b, _ := json.Marshal(v); return string(b) }

// A validation that picks another profile: the profile, its bypass and both profiles' EQ come back from one request.
func TestRestorePointPutsBackProfileBypassAndEQInOneRequest(t *testing.T) {
	h, paths := rpStart(t, gateway.Config{})
	selectProfile(t, h, "listening room", true)
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("PUT", "/api/peq/sets/mine", `{"bands":[`+bandA+`]}`)

	run := "validate-20261114-101500"
	p := h.ok("POST", "/api/restore-point", `{"reason":"validate","run":"`+run+`"}`)
	id, _ := p["id"].(string)
	if id == "" || p["reason"] != "validate" || p["profile"] != "listening room" || p["bypassed"] != true || p["eqOff"] != false || p["eqSet"] != "mine" || len(p["bands"].([]any)) != 1 {
		t.Fatalf("the point = %v", p)
	}
	if _, err := time.Parse(time.RFC3339Nano, p["at"].(string)); err != nil {
		t.Fatalf("at = %v", p["at"])
	}
	if got := pendingPoint(t, h); got["id"] != id || got["profile"] != "listening room" {
		t.Fatalf("GET = %v", got)
	}
	if b := briefPoint(t, h); b["id"] != id || b["reason"] != "validate" || b["matches"] != true || b["live"] != true {
		t.Fatalf("the snapshot's brief = %v", b)
	}
	if _, err := os.Stat(paths.point); err != nil {
		t.Fatalf("the point is not on disk before the run's first write: %v", err)
	}

	// The run: the other profile, unbypassed, with its own bands replaced.
	h.okAs(run, "POST", "/api/profile", `{"name":"tweeter_protected_allpass","bypass":false}`)
	h.okAs(run, "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	if b := briefPoint(t, h); b["matches"] != false {
		t.Fatalf("matches while the run's EQ plays: %v", b)
	}
	if got := pendingPoint(t, h); got["others"] == nil || len(got["others"].([]any)) != 1 {
		t.Fatalf("the picked profile's own EQ was not recorded before the run wrote it: %v", got)
	}

	out := h.ok("POST", "/api/restore-point/restore", `{}`)
	all, failed := stepsOf(out)
	if out["restored"] != true || len(failed) != 0 || len(all) == 0 {
		t.Fatalf("restore = %v", out)
	}
	if got := h.unit.currentFile(); got != "listening room_bypass.wav" {
		t.Fatalf("the unit plays %s", got)
	}
	if !sameFc(h.unit.unitPEQ(), 50) {
		t.Fatalf("the profile from before has %v", h.unit.unitPEQ())
	}
	setFake(h, func(f *fakeUnit) {
		if got := f.peqBy["tweeter_protected_allpass.wav"]; len(got) != 0 {
			t.Errorf("the picked profile kept the run's bands: %v", got)
		}
	})
	s := h.waitFor(func(s gateway.Snapshot) bool { return s.Profile == "listening room" && s.Bypassed })
	if s.PEQOff || len(s.PEQ) != 1 || s.PEQ[0].Fc != 50 {
		t.Fatalf("the snapshot after the restore: %+v", s.PEQ)
	}
	if u := undoInfo(t, h); u != nil {
		t.Fatalf("the undo step the run left is still offered: %v", u)
	}
	if got := pendingPoint(t, h); got != nil {
		t.Fatalf("the point is still pending: %v", got)
	}
	if b := briefPoint(t, h); b != nil {
		t.Fatalf("the snapshot still shows it: %v", b)
	}
	if _, err := os.Stat(paths.point); !os.IsNotExist(err) {
		t.Fatalf("the file is still there: %v", err)
	}
	// Nothing pending: a second restore says so and writes nothing.
	writes := eqAndProfileWrites(h)
	if out := h.ok("POST", "/api/restore-point/restore", `{}`); out["restored"] != false || out["pending"] != false {
		t.Fatalf("restore with nothing pending = %v", out)
	}
	if eqAndProfileWrites(h) != writes {
		t.Fatal("a restore with nothing pending wrote to the unit")
	}
}

// An EQ that was off comes back off with its bands kept aside; one the run turned off comes back on.
func TestRestorePointPutsTheEQOffStateBack(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/peq/off", `{}`)
	p := h.ok("POST", "/api/restore-point", `{"reason":"validate","run":"v1"}`)
	if p["eqOff"] != true || len(p["bands"].([]any)) != 1 {
		t.Fatalf("an EQ that is off is recorded with the bands kept aside: %v", p)
	}
	h.okAs("v1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	if out := h.ok("POST", "/api/restore-point/restore", `{}`); out["restored"] != true {
		t.Fatalf("restore = %v", out)
	}
	if s := h.gw.Snapshot(); !s.PEQOff || len(s.PEQ) != 0 || len(h.unit.unitPEQ()) != 0 {
		t.Fatalf("the EQ is not off again: off %v, %v", s.PEQOff, h.unit.unitPEQ())
	}
	h.ok("POST", "/api/peq/on", `{}`)
	if !sameFc(h.unit.unitPEQ(), 50) {
		t.Fatalf("on brings %v", h.unit.unitPEQ())
	}

	// The other way: the run turned it off.
	h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`)
	h.okAs("a1", "POST", "/api/peq/off", `{}`)
	out := h.ok("POST", "/api/restore-point/restore", `{}`)
	if out["restored"] != true {
		t.Fatalf("restore = %v", out)
	}
	if s := h.gw.Snapshot(); s.PEQOff || !sameFc(h.unit.unitPEQ(), 50) {
		t.Fatalf("the EQ is not back on: off %v, %v", s.PEQOff, h.unit.unitPEQ())
	}
}

// Speaker Auto: the profile's bypass on and the bypass version's room EQ off; both come back.
func TestRestorePointPutsBackABypassAndItsEQ(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{})
	selectProfile(t, h, "listening room", true)
	h.ok("PUT", "/api/peq", `{"bands":[`+bandC+`]}`) // the bypass version's own bands
	selectProfile(t, h, "listening room", false)
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/restore-point", `{"reason":"speaker","run":"speaker-1"}`)
	h.okAs("speaker-1", "POST", "/api/profile/bypass", `{"on":true}`)
	h.okAs("speaker-1", "POST", "/api/peq/off", `{}`)
	out := h.ok("POST", "/api/restore-point/restore", `{}`)
	if _, failed := stepsOf(out); out["restored"] != true || len(failed) != 0 {
		t.Fatalf("restore = %v", out)
	}
	if h.unit.currentFile() != "listening room.wav" || !sameFc(h.unit.unitPEQ(), 50) {
		t.Fatalf("the unit plays %s with %v", h.unit.currentFile(), h.unit.unitPEQ())
	}
	setFake(h, func(f *fakeUnit) {
		if b := jsonOf(f.peqBy["listening room_bypass.wav"]); !strings.Contains(b, `"Fc":200`) {
			t.Errorf("the bypass version's EQ is not back on: %s", b)
		}
	})
}

// With the unit as the point says, a restore writes nothing and still ends the matter.
func TestRestorePointRestoreWritesNothingWhenTheUnitMatches(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`)
	h.okAs("a1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	h.okAs("a1", "PUT", "/api/peq", `{"bands":[`+bandA+`]}`) // the run put it back itself
	if b := briefPoint(t, h); b["matches"] != true {
		t.Fatalf("matches = %v", b)
	}
	writes := eqAndProfileWrites(h)
	if out := h.ok("POST", "/api/restore-point/restore", `{}`); out["restored"] != true {
		t.Fatalf("restore = %v", out)
	}
	if eqAndProfileWrites(h) != writes {
		t.Fatal("a restore of what the unit already holds wrote to it")
	}
	if pendingPoint(t, h) != nil || undoInfo(t, h) != nil {
		t.Fatal("the point or the undo step is still there")
	}
}

func TestOnlyOneRestorePointAtATime(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	p := h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"auto-1"}`)
	code, out := h.do("POST", "/api/restore-point", `{"reason":"validate","run":"validate-2"}`)
	if code != http.StatusConflict || !strings.Contains(out["error"].(string), p["id"].(string)) || !strings.Contains(out["error"].(string), "auto-1") {
		t.Fatalf("a second point: %d %v", code, out)
	}
	if code, out := h.do("POST", "/api/restore-point", `{"reason":"auto"}`); code != http.StatusConflict {
		t.Fatalf("a second point without a run: %d %v", code, out)
	}
	// The same run asking again gets the one it has, as it was first taken.
	h.okAs("auto-1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	again := h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"auto-1"}`)
	if again["id"] != p["id"] || !strings.Contains(jsonOf(again["bands"]), `"Fc":50`) {
		t.Fatalf("the same run again = %v", again)
	}
	// A restore or release naming another point is refused.
	if code, _ := h.do("POST", "/api/restore-point/restore", `{"id":"nope"}`); code != http.StatusConflict {
		t.Fatalf("restore of another id: %d", code)
	}
	if code, _ := h.do("POST", "/api/restore-point/release", `{"id":"nope"}`); code != http.StatusConflict {
		t.Fatalf("release of another id: %d", code)
	}

	// Release: the listener keeps what plays. Nothing is written, the point and the undo step go.
	if undoInfo(t, h) == nil {
		t.Fatal("no undo step after the run's write")
	}
	writes := eqAndProfileWrites(h)
	if out := h.ok("POST", "/api/restore-point/release", `{"id":"`+p["id"].(string)+`"}`); out["released"] != true {
		t.Fatalf("release = %v", out)
	}
	if eqAndProfileWrites(h) != writes || !sameFc(h.unit.unitPEQ(), 80) {
		t.Fatal("release wrote to the unit")
	}
	if pendingPoint(t, h) != nil || briefPoint(t, h) != nil || undoInfo(t, h) != nil {
		t.Fatal("the point or the undo step is still there after release")
	}
	if out := h.ok("POST", "/api/restore-point/release", `{}`); out["released"] != false {
		t.Fatalf("a second release = %v", out)
	}
	// And the next run can take its own.
	h.ok("POST", "/api/restore-point", `{"reason":"validate","run":"validate-2"}`)
}

func TestRestorePointRefusals(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{})
	for _, body := range []string{`{}`, `{"reason":"party"}`, `{"reason":"auto","run":"has spaces"}`, `{"reason":"auto","extra":1}`} {
		if code, out := h.do("POST", "/api/restore-point", body); code != http.StatusBadRequest {
			t.Fatalf("%s: %d %v", body, code, out)
		}
	}
	// The unit's EQ cannot be read: what would be put back could not be vouched for.
	setFake(h, func(f *fakeUnit) { f.failPEQRead = true })
	if code, out := h.do("POST", "/api/restore-point", `{"reason":"auto"}`); code != http.StatusConflict || !strings.Contains(out["error"].(string), "could not be read") {
		t.Fatalf("with the EQ unreadable: %d %v", code, out)
	}
	setFake(h, func(f *fakeUnit) { f.failPEQRead = false })
	if pendingPoint(t, h) != nil {
		t.Fatal("a refused point is pending")
	}
	// A write like every other: JSON only, same origin.
	if code, _ := h.doWith("POST", "/api/restore-point", `{"reason":"auto"}`, map[string]string{"Content-Type": "text/plain"}); code != http.StatusUnsupportedMediaType {
		t.Fatalf("as text/plain: %d", code)
	}
	if code, _ := h.doWith("POST", "/api/restore-point/restore", `{}`, map[string]string{"Content-Type": "application/json", "Origin": "http://evil.example"}); code != http.StatusForbidden {
		t.Fatalf("from another origin: %d", code)
	}
	// Touch with nothing pending says so: a run whose point is gone must not go on measuring.
	if code, out := h.do("POST", "/api/restore-point/touch", `{}`); code != http.StatusConflict {
		t.Fatalf("touch with nothing pending: %d %v", code, out)
	}
}

func TestRestorePointNeedsTheUnit(t *testing.T) {
	gw := gateway.New(gateway.Config{RPCURL: "ws://127.0.0.1:1", Limits: unit.Limits{MaxVolumeDB: -10}, CallTimeout: time.Second, Backoff: time.Hour, RestoreIdle: -1, Writes: writes.All()})
	srv := httptest.NewServer(gw.Handler())
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/api/restore-point", "application/json", strings.NewReader(`{"reason":"auto"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(out["error"].(string), "not connected") {
		t.Fatalf("offline: %d %v", resp.StatusCode, out)
	}
}

// A blind or ABX comparison: no point is taken, none is put back, and the snapshot does not show one.
func TestRestorePointDuringABlindComparison(t *testing.T) {
	dir := t.TempDir()
	h := startCompareWith(t, gateway.Config{RestorePointPath: filepath.Join(dir, "restore-point.json"), RestoreIdle: 100 * time.Millisecond})
	h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`)
	h.okAs("a1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	// A sweep holds the watchdog off until the blind test runs (however slow the machine): from its release on, only
	// the blind test does.
	release := h.gw.HoldSweepForTest()
	id := create(t, h, `{"mode":"blind","contenders":[{"profile":"flat","eq":"bass"},{"profile":"loud","eq":"off"}]}`)
	sel(t, h, id, "1")
	release()
	if b := briefPoint(t, h); b != nil {
		t.Fatalf("the blind snapshot shows the point: %v", b)
	}
	for _, path := range []string{"/api/restore-point", "/api/restore-point/restore"} {
		body := `{}`
		if path == "/api/restore-point" {
			body = `{"reason":"validate","run":"v2"}`
		}
		if code, out := h.do("POST", path, body); code != http.StatusConflict || !strings.Contains(out["error"].(string), "a blind comparison is in progress") {
			t.Fatalf("%s during a blind test: %d %v", path, code, out)
		}
	}
	if code, out := h.do("GET", "/api/restore-point", ""); code != http.StatusConflict || !strings.Contains(out["error"].(string), "blind") {
		t.Fatalf("GET during a blind test: %d %v", code, out)
	}
	// The watchdog waits too, however long the run has been silent.
	time.Sleep(400 * time.Millisecond)
	h.ok("POST", "/api/compare/"+id+"/end", `{}`)
	if pendingPoint(t, h) == nil {
		t.Fatal("the point was put back or dropped during the blind test")
	}
}

// A step the unit refuses is reported, the rest still happens, and the point stays for another try.
func TestRestorePointKeepsWhatCouldNotBePutBack(t *testing.T) {
	h, paths := rpStart(t, gateway.Config{})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	p := h.ok("POST", "/api/restore-point", `{"reason":"validate","run":"v1"}`)
	h.okAs("v1", "POST", "/api/profile", `{"name":"listening room","bypass":false}`)
	h.okAs("v1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	setFake(h, func(f *fakeUnit) { f.failPEQWrite = true })
	out := h.ok("POST", "/api/restore-point/restore", `{}`)
	all, failed := stepsOf(out)
	if out["restored"] != false || out["pending"] != true || len(failed) != 1 || !strings.Contains(failed[0], "write refused") {
		t.Fatalf("restore = %v", out)
	}
	// The picked profile's bands could not be written; the profile from before was still selected (its own EQ was
	// never touched, so it is whole again), and the response says which step is still wrong.
	if len(all) < 2 || h.unit.currentFile() != "tweeter_protected_allpass.wav" {
		t.Fatalf("steps %v, the unit plays %s", all, h.unit.currentFile())
	}
	if got := pendingPoint(t, h); got["id"] != p["id"] {
		t.Fatalf("the point is gone after a partial restore: %v", got)
	}
	if b := briefPoint(t, h); b["matches"] != false || b["live"] != false {
		t.Fatalf("a failed restore is not offered at once: %v", b)
	}
	if _, err := os.Stat(paths.point); err != nil {
		t.Fatalf("the file: %v", err)
	}
	setFake(h, func(f *fakeUnit) { f.failPEQWrite = false })
	if out := h.ok("POST", "/api/restore-point/restore", `{"id":"`+p["id"].(string)+`"}`); out["restored"] != true {
		t.Fatalf("the second try = %v", out)
	}
	setFake(h, func(f *fakeUnit) {
		if got := f.peqBy["listening room.wav"]; len(got) != 0 {
			t.Errorf("the picked profile kept the run's bands: %v", got)
		}
	})
	if h.unit.currentFile() != "tweeter_protected_allpass.wav" || !sameFc(h.unit.unitPEQ(), 50) {
		t.Fatalf("the unit plays %s with %v", h.unit.currentFile(), h.unit.unitPEQ())
	}
}

// The point outlives the gateway: a restart still knows what to put back, and what the run last wrote. It is offered
// from then on (TestRestorePointFoundAtStartupIsOnlyOffered): the new gateway puts it back when asked.
func TestRestorePointSurvivesARestart(t *testing.T) {
	h, paths := rpStart(t, gateway.Config{})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	p := h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`)
	h.okAs("a1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	h.stop()
	h2 := startWith(t, h.unit, gateway.Config{EQSetsPath: paths.sets, RestorePointPath: paths.point, RestoreIdle: 300 * time.Millisecond})
	got := pendingPoint(t, h2)
	if got == nil || got["id"] != p["id"] || got["run"] != "a1" || got["live"] != false || !strings.Contains(jsonOf(got["ran"]), `"Fc":80`) {
		t.Fatalf("after the restart: %v", got)
	}
	if out := h2.ok("POST", "/api/restore-point/restore", `{}`); out["restored"] != true || !sameFc(h2.unit.unitPEQ(), 50) {
		t.Fatalf("restore = %v, unit %v", out, h2.unit.unitPEQ())
	}
	if pendingPoint(t, h2) != nil {
		t.Fatal("the point is still pending")
	}
}

// The watchdog: a run that is not heard from for the idle limit is put back by the gateway itself.
func TestRestorePointWatchdogPutsBackAfterTheRunWentSilent(t *testing.T) {
	var logs syncBuffer
	h, _ := rpStart(t, gateway.Config{RestoreIdle: 600 * time.Millisecond, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	p := h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`)
	h.okAs("a1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	// While the run says it is alive, nothing happens, however long.
	for i := 0; i < 12; i++ {
		time.Sleep(50 * time.Millisecond)
		if out := h.ok("POST", "/api/restore-point/touch", `{"id":"`+p["id"].(string)+`"}`); out["id"] != p["id"] {
			t.Fatalf("touch = %v", out)
		}
	}
	if !sameFc(h.unit.unitPEQ(), 80) || pendingPoint(t, h) == nil {
		t.Fatal("the watchdog fired on a run that kept saying it was alive")
	}
	if b := briefPoint(t, h); b["live"] != true {
		t.Fatalf("a touched point is not live: %v", b)
	}
	// The tab dies: no pagehide, no request.
	eventually(t, "the watchdog's restore", func() bool { return sameFc(h.unit.unitPEQ(), 50) })
	eventually(t, "the point cleared", func() bool { return pendingPoint(t, h) == nil })
	if undoInfo(t, h) != nil {
		t.Fatal("the undo step the run left is still offered")
	}
	if !strings.Contains(logs.String(), "restore point") || !strings.Contains(logs.String(), "a1") {
		t.Fatalf("the automatic restore is not in the log:\n%s", logs.String())
	}
}

// The watchdog never fights the listener: when the unit no longer holds what the run last wrote, somebody chose
// something else since, and the gateway keeps the point and lets the banner ask.
func TestRestorePointWatchdogLeavesAUnitSomeoneElseChanged(t *testing.T) {
	var logs syncBuffer
	h, _ := rpStart(t, gateway.Config{RestoreIdle: 400 * time.Millisecond, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`)
	h.okAs("a1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	h.ok("PUT", "/api/peq", `{"bands":[`+bandC+`]}`) // the listener, from another page: not the run's write
	eventually(t, "the point offered", func() bool { b := briefPoint(t, h); return b != nil && b["live"] == false })
	time.Sleep(time.Second)
	if !sameFc(h.unit.unitPEQ(), 200) {
		t.Fatalf("the watchdog overwrote the listener's EQ: %v", h.unit.unitPEQ())
	}
	if pendingPoint(t, h) == nil {
		t.Fatal("the point is gone: the banner can no longer offer it")
	}
	if b := briefPoint(t, h); b["matches"] != false {
		t.Fatalf("brief = %v", b)
	}
	if !strings.Contains(logs.String(), "not what the run last wrote") {
		t.Fatalf("the log does not say why nothing was put back:\n%s", logs.String())
	}
	// Asked for, it is still put back.
	if out := h.ok("POST", "/api/restore-point/restore", `{}`); out["restored"] != true || !sameFc(h.unit.unitPEQ(), 50) {
		t.Fatalf("restore = %v, unit %v", out, h.unit.unitPEQ())
	}
}

// A change made behind the gateway's back (the vendor app, the remote) counts the same: the unit is read, not assumed.
func TestRestorePointWatchdogReadsTheUnit(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{RestoreIdle: 300 * time.Millisecond})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`)
	h.okAs("a1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	h.unit.setUnitPEQ(map[string]any{"Fc": 200.0, "dB": -1.0, "Q": 2.0})
	time.Sleep(900 * time.Millisecond)
	if !sameFc(h.unit.unitPEQ(), 200) || pendingPoint(t, h) == nil {
		t.Fatalf("unit %v, point %v", h.unit.unitPEQ(), pendingPoint(t, h))
	}
}

// A point whose run wrote nothing, on a unit nobody changed, has nothing to put back: it just goes.
func TestRestorePointWatchdogDropsAPointWithNothingToPutBack(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{RestoreIdle: 150 * time.Millisecond})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`)
	writes := eqAndProfileWrites(h)
	eventually(t, "the point cleared", func() bool { return pendingPoint(t, h) == nil })
	if eqAndProfileWrites(h) != writes {
		t.Fatal("dropping a point the unit matches wrote to it")
	}
}

// Never while a sweep is running, and a sweep counts as the run being alive.
func TestRestorePointWatchdogWaitsForASweep(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{RestoreIdle: 300 * time.Millisecond})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`)
	h.okAs("a1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	release := h.gw.HoldSweepForTest()
	time.Sleep(900 * time.Millisecond)
	if !sameFc(h.unit.unitPEQ(), 80) || pendingPoint(t, h) == nil {
		t.Fatal("the watchdog fired while a sweep was running")
	}
	if b := briefPoint(t, h); b["live"] != true {
		t.Fatalf("a point whose run is sweeping is not live: %v", b)
	}
	release()
	eventually(t, "the watchdog's restore after the sweep", func() bool { return sameFc(h.unit.unitPEQ(), 50) })
}

// An automatic restore that fails is not tried over and over: the point stays, and is offered.
func TestRestorePointWatchdogTriesOnce(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{RestoreIdle: 300 * time.Millisecond})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`)
	h.okAs("a1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	setFake(h, func(f *fakeUnit) { f.failPEQWrite = true })
	before := len(h.unit.calls("ParaEQServer.updateFilters"))
	eventually(t, "the attempt", func() bool { return len(h.unit.calls("ParaEQServer.updateFilters")) > before })
	time.Sleep(900 * time.Millisecond)
	if got := len(h.unit.calls("ParaEQServer.updateFilters")); got != before+1 {
		t.Fatalf("%d automatic attempts", got-before)
	}
	if b := briefPoint(t, h); b == nil || b["live"] != false {
		t.Fatalf("brief = %v", b)
	}
}

// Only the run's own writes add a variant to the point: what the listener changes on another profile meanwhile is
// the listener's, and is not undone with the run.
func TestRestorePointRecordsOnlyTheRunsOwnWritesToOtherVariants(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/restore-point", `{"reason":"validate","run":"v1"}`)
	h.ok("POST", "/api/profile", `{"name":"listening room","bypass":false}`) // the listener, not the run
	h.ok("PUT", "/api/peq", `{"bands":[`+bandC+`]}`)
	if got := pendingPoint(t, h); got["others"] != nil {
		t.Fatalf("a write that was not the run's was recorded: %v", got["others"])
	}
	// A run id that is not the pending point's is nobody's either.
	h.okAs("someone-else", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	if got := pendingPoint(t, h); got["others"] != nil || got["ran"] != nil {
		t.Fatalf("another run's write was taken for this one's: %v", got)
	}
	if out := h.ok("POST", "/api/restore-point/restore", `{}`); out["restored"] != true {
		t.Fatalf("restore = %v", out)
	}
	setFake(h, func(f *fakeUnit) {
		if b := jsonOf(f.peqBy["listening room.wav"]); !strings.Contains(b, `"Fc":80`) {
			t.Errorf("the listener's own EQ on the other profile was undone: %s", b)
		}
	})
}

// A run's write to another variant whose EQ cannot be recorded first is refused: it could not be put back.
func TestRestorePointRefusesARunWriteItCouldNotPutBack(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/restore-point", `{"reason":"validate","run":"v1"}`)
	h.okAs("v1", "POST", "/api/profile", `{"name":"listening room","bypass":false}`)
	setFake(h, func(f *fakeUnit) { f.failPEQRead = true })
	writes := len(h.unit.calls("ParaEQServer.updateFilters"))
	if code, out := h.as("v1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`); code == 200 || !strings.Contains(out["error"].(string), "could not be put back") {
		t.Fatalf("the write: %d %v", code, out)
	}
	if got := len(h.unit.calls("ParaEQServer.updateFilters")); got != writes {
		t.Fatal("bands were written over an EQ that had not been recorded")
	}
}

// A page sends the restore as it goes away: the request is cut off, the restore is not.
func TestRestorePointRestoreOutlivesItsRequest(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/restore-point", `{"reason":"validate","run":"v1"}`)
	h.okAs("v1", "POST", "/api/profile", `{"name":"listening room","bypass":false}`)
	h.okAs("v1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	conn, err := net.Dial("tcp", strings.TrimPrefix(h.http.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("POST /api/restore-point/restore HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}")); err != nil {
		t.Fatal(err)
	}
	conn.Close() // the page is gone before any answer
	eventually(t, "the restore", func() bool { return pendingPoint(t, h) == nil })
	if h.unit.currentFile() != "tweeter_protected_allpass.wav" || !sameFc(h.unit.unitPEQ(), 50) {
		t.Fatalf("the unit plays %s with %v", h.unit.currentFile(), h.unit.unitPEQ())
	}
}

// The run's last profile switch may still be running on the unit as its page closes and sends the restore: the
// restore waits for it instead of giving up.
func TestRestorePointRestoreWaitsForAProfileOperation(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/restore-point", `{"reason":"validate","run":"v1"}`)
	h.okAs("v1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	setFake(h, func(f *fakeUnit) { f.importDelay = 600 * time.Millisecond })
	b := firtest.Profile()
	var doc map[string]any
	_ = json.Unmarshal(b, &doc)
	req, _ := json.Marshal(map[string]any{"profile": doc, "name": "slow"})
	started := make(chan struct{})
	done := make(chan int, 1)
	go func() {
		close(started)
		code, _ := h.do("POST", "/api/profile/import", string(req))
		done <- code
	}()
	<-started
	eventually(t, "the import under way", func() bool { return len(h.unit.calls("FilterManager.importProfileData")) == 1 })
	out := h.ok("POST", "/api/restore-point/restore", `{}`)
	if out["restored"] != true || !sameFc(h.unit.unitPEQ(), 50) {
		t.Fatalf("restore during a profile operation = %v, unit %v", out, h.unit.unitPEQ())
	}
	if code := <-done; code != 200 {
		t.Fatalf("the import: %d", code)
	}
}

// A run that only switched the profile and then died is still the watchdog's to put back: what the run last left is
// read from the unit, not taken from a snapshot.
func TestRestorePointWatchdogPutsBackAProfileSwitch(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{RestoreIdle: 300 * time.Millisecond})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/restore-point", `{"reason":"validate","run":"v1"}`)
	h.okAs("v1", "POST", "/api/profile", `{"name":"listening room","bypass":false}`)
	eventually(t, "the watchdog's restore", func() bool { return h.unit.currentFile() == "tweeter_protected_allpass.wav" })
	eventually(t, "the point cleared", func() bool { return pendingPoint(t, h) == nil })
}

// Reading a validation report is not a measurement: it neither hides an offered point nor holds the watchdog off.
func TestRestorePointReadingAReportIsNotTheRun(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`)
	h.okAs("a1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	setFake(h, func(f *fakeUnit) { f.failPEQWrite = true })
	h.ok("POST", "/api/restore-point/restore", `{}`)
	if b := briefPoint(t, h); b["live"] != false {
		t.Fatalf("after a failed restore: %v", b)
	}
	h.do("GET", "/api/validate", "")
	// Nor does a sweep somebody starts: it keeps the watchdog waiting, but the offer stays.
	h.do("POST", "/api/measure/sweep", `{}`)
	if b := briefPoint(t, h); b["live"] != false {
		t.Fatalf("a report read or a refused sweep hid the offer: %v", b)
	}
	// A restore sent with the run's id leaves a failed point offered too.
	h.as("a1", "POST", "/api/restore-point/restore", `{}`)
	if b := briefPoint(t, h); b["live"] != false {
		t.Fatalf("a failed restore carrying the run id is not offered: %v", b)
	}
}
