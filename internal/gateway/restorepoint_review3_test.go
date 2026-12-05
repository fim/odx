package gateway_test

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fim/odx/internal/fir/firtest"
	"github.com/fim/odx/internal/gateway"
)

// The third review of the restore point. The watchdog acts by itself, so whenever there is doubt about whose state
// the unit is in, it does not put anything back: the point is offered and the banner asks.

const someoneChanged = "someone changed what the unit plays"

// rpClock is a wall clock a test can move.
type rpClock struct {
	mu  sync.Mutex
	off time.Duration
}

func (c *rpClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Round(0).Add(c.off)
}

func (c *rpClock) shift(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.off = d
}

func rpLogs() (*syncBuffer, *slog.Logger) {
	var b syncBuffer
	return &b, slog.New(slog.NewTextHandler(&b, nil))
}

func fileText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// dropFile makes a profile file unselectable on the fake unit.
func dropFile(h *harness, file string) {
	setFake(h, func(f *fakeUnit) {
		for i, x := range f.files {
			if x == file {
				f.files = append(append([]string{}, f.files[:i]...), f.files[i+1:]...)
				return
			}
		}
	})
}

// ---- R1: a touch verifies, it does not adopt -----------------------------------------------------------------------

// The run waits at "move the mic", touching; the listener picks something else from their phone; the next touch must
// not take that for the run's own state. The tab then dies, and nothing is put back over the listener's choice.
func TestRestorePointATouchDoesNotAdoptWhatSomeoneElsePut(t *testing.T) {
	h, paths := rpStart(t, gateway.Config{RestoreIdle: 400 * time.Millisecond})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	p := h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`)
	touch := `{"id":"` + p["id"].(string) + `"}`
	h.okAs("a1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	h.ok("POST", "/api/restore-point/touch", touch)
	h.ok("PUT", "/api/peq", `{"bands":[`+bandC+`]}`) // the listener, from their phone
	code, out := h.do("POST", "/api/restore-point/touch", touch)
	if code != http.StatusConflict || !strings.Contains(out["error"].(string), someoneChanged) || !strings.Contains(out["error"].(string), "nothing was put back") {
		t.Fatalf("the touch after somebody else's change: %d %v", code, out)
	}
	if b := briefPoint(t, h); b == nil || b["live"] != false || b["disturbed"] != true {
		t.Fatalf("brief = %v", b)
	}
	if got := pendingPoint(t, h); got["disturbed"] != true || !strings.Contains(jsonOf(got["ran"]), `"Fc":80`) {
		t.Fatalf("the point = %v", got)
	}
	if !strings.Contains(fileText(t, paths.point), `"disturbed": true`) {
		t.Fatalf("disturbed is not on disk:\n%s", fileText(t, paths.point))
	}
	// The tab dies. However long: the listener's choice stays.
	time.Sleep(1200 * time.Millisecond)
	if !sameFc(h.unit.unitPEQ(), 200) || pendingPoint(t, h) == nil {
		t.Fatalf("the watchdog put the point back over the listener's choice: %v", h.unit.unitPEQ())
	}
	// Nothing makes it the run's again: not a touch, not the unit going back to what the run left.
	h.ok("PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	if code, _ := h.do("POST", "/api/restore-point/touch", touch); code != http.StatusConflict {
		t.Fatalf("a touch of a disturbed point: %d", code)
	}
	time.Sleep(900 * time.Millisecond)
	if !sameFc(h.unit.unitPEQ(), 80) {
		t.Fatalf("a disturbed point was put back by the watchdog: %v", h.unit.unitPEQ())
	}
	// Asked for (the banner), it is put back.
	if out := h.ok("POST", "/api/restore-point/restore", touch); out["restored"] != true || !sameFc(h.unit.unitPEQ(), 50) {
		t.Fatalf("restore = %v, unit %v", out, h.unit.unitPEQ())
	}
}

// The ordinary case: a run that touches between its own writes (EQ, a profile switch, the EQ off) stays live, and
// when it dies the watchdog puts back what it left.
func TestRestorePointARunTouchingBetweenItsOwnWritesStaysLive(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{RestoreIdle: 500 * time.Millisecond})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	p := h.ok("POST", "/api/restore-point", `{"reason":"validate","run":"v1"}`)
	touch := `{"id":"` + p["id"].(string) + `"}`
	h.ok("POST", "/api/restore-point/touch", touch) // before its first write
	for _, w := range [][3]string{
		{"PUT", "/api/peq", `{"bands":[` + bandB + `]}`},
		{"POST", "/api/profile", `{"name":"listening room","bypass":false}`},
		{"PUT", "/api/peq", `{"bands":[` + bandC + `]}`},
		{"POST", "/api/peq/off", `{}`},
		{"POST", "/api/profile/bypass", `{"on":true}`},
	} {
		h.okAs("v1", w[0], w[1], w[2])
		h.ok("POST", "/api/restore-point/touch", touch)
		h.ok("POST", "/api/restore-point/touch", touch)
		if b := briefPoint(t, h); b["live"] != true || b["disturbed"] == true {
			t.Fatalf("after the run's own %s %s: %v", w[1], w[2], b)
		}
	}
	eventually(t, "the watchdog's restore", func() bool {
		return h.unit.currentFile() == "tweeter_protected_allpass.wav" && sameFc(h.unit.unitPEQ(), 50)
	})
	eventually(t, "the point cleared", func() bool { return pendingPoint(t, h) == nil })
}

// The run's next write after somebody else's change lands (it may be its clean-up), but the point is disturbed from
// then on: what the run then leaves is not taken for a unit nobody else uses.
func TestRestorePointARunWriteAfterSomeoneElsesChangeMarksItDisturbed(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{RestoreIdle: 300 * time.Millisecond})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/restore-point", `{"reason":"validate","run":"v1"}`)
	h.okAs("v1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	h.ok("POST", "/api/profile", `{"name":"listening room","bypass":false}`) // the listener picks another profile
	h.okAs("v1", "PUT", "/api/peq", `{"bands":[`+bandC+`]}`)                 // the run, not knowing
	if b := briefPoint(t, h); b["disturbed"] != true || b["live"] != false {
		t.Fatalf("brief = %v", b)
	}
	time.Sleep(900 * time.Millisecond)
	if h.unit.currentFile() != "listening room.wav" {
		t.Fatalf("the watchdog switched the listener's profile away: %s", h.unit.currentFile())
	}
}

// While one of the run's own writes is under way the unit may be between two states (a profile operation takes
// seconds): a touch that lands then concludes nothing, and what the unit holds when the write is over is what the
// run left.
func TestRestorePointNothingIsConcludedDuringTheRunsOwnWrite(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	p := h.ok("POST", "/api/restore-point", `{"reason":"speaker","run":"s1"}`)
	touch := `{"id":"` + p["id"].(string) + `"}`
	h.okAs("s1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	setFake(h, func(f *fakeUnit) { f.importDelay = 600 * time.Millisecond })
	b := firtest.Profile()
	var doc map[string]any
	_ = json.Unmarshal(b, &doc)
	req, _ := json.Marshal(map[string]any{"profile": doc, "name": "slow"})
	done := make(chan int, 1)
	go func() {
		code, _ := h.as("s1", "POST", "/api/profile/import", string(req))
		done <- code
	}()
	eventually(t, "the import under way", func() bool { return len(h.unit.calls("FilterManager.importProfileData")) == 1 })
	h.unit.setUnitPEQ(map[string]any{"Fc": 200.0, "dB": -1.0, "Q": 2.0}) // the unit, mid-operation
	h.ok("POST", "/api/restore-point/touch", touch)
	if code := <-done; code != 200 {
		t.Fatalf("the import: %d", code)
	}
	eventually(t, "stock taken after the write", func() bool { return strings.Contains(jsonOf(pendingPoint(t, h)["ran"]), `"Fc":200`) })
	h.ok("POST", "/api/restore-point/touch", touch)
	if b := briefPoint(t, h); b["disturbed"] == true || b["live"] != true {
		t.Fatalf("brief = %v", b)
	}
}

// The run's own end (Stop, a failure, its page closing) is automatic too: it does not put the point back over what
// somebody else chose meanwhile. The banner's restore, which a person asks for, still does.
func TestRestorePointTheRunsOwnEndDoesNotOverwriteSomeoneElsesChoice(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	p := h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`)
	h.okAs("a1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	h.ok("PUT", "/api/peq", `{"bands":[`+bandC+`]}`) // the listener
	writes := eqAndProfileWrites(h)
	out := h.ok("POST", "/api/restore-point/restore", `{"id":"`+p["id"].(string)+`","run":"a1"}`)
	_, failed := stepsOf(out)
	if out["restored"] != false || out["pending"] != true || out["disturbed"] != true || len(failed) != 1 || !strings.Contains(failed[0], someoneChanged) {
		t.Fatalf("the run's own restore = %v", out)
	}
	if eqAndProfileWrites(h) != writes || !sameFc(h.unit.unitPEQ(), 200) {
		t.Fatalf("the run's end wrote over the listener's choice: %v", h.unit.unitPEQ())
	}
	if b := briefPoint(t, h); b["disturbed"] != true || b["live"] != false {
		t.Fatalf("brief = %v", b)
	}
	if out := h.ok("POST", "/api/restore-point/restore", `{"id":"`+p["id"].(string)+`"}`); out["restored"] != true || !sameFc(h.unit.unitPEQ(), 50) {
		t.Fatalf("the banner's restore = %v, unit %v", out, h.unit.unitPEQ())
	}
	// And the ordinary end of an undisturbed run puts back as ever.
	p = h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a2"}`)
	h.okAs("a2", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	if out := h.ok("POST", "/api/restore-point/restore", `{"id":"`+p["id"].(string)+`","run":"a2"}`); out["restored"] != true || !sameFc(h.unit.unitPEQ(), 50) {
		t.Fatalf("an undisturbed run's own restore = %v, unit %v", out, h.unit.unitPEQ())
	}
}

// ---- R2: age, restarts, sleep --------------------------------------------------------------------------------------

// What the hub knows beside the point is on disk too: when the run was last heard from, and that it is only offered.
func TestRestorePointKeepsSeenAndOfferedOnDisk(t *testing.T) {
	h, paths := rpStart(t, gateway.Config{})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`)
	h.okAs("a1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	if f := fileText(t, paths.point); !strings.Contains(f, `"seen": "20`) || strings.Contains(f, `"offered": true`) {
		t.Fatalf("the file of a living run:\n%s", f)
	}
	setFake(h, func(f *fakeUnit) { f.failPEQWrite = true })
	h.ok("POST", "/api/restore-point/restore", `{}`)
	if f := fileText(t, paths.point); !strings.Contains(f, `"offered": true`) {
		t.Fatalf("a failed restore's offer is not on disk:\n%s", f)
	}
}

// A point that is older than the age limit is not put back by the watchdog: too much may have happened.
func TestRestorePointWatchdogOnlyOffersAnOldPoint(t *testing.T) {
	for _, tc := range []struct {
		name string
		age  time.Duration
		auto bool
	}{{"young", 10 * time.Minute, true}, {"old", 40 * time.Minute, false}} {
		t.Run(tc.name, func(t *testing.T) {
			logs, logger := rpLogs()
			h, _ := rpStart(t, gateway.Config{RestoreIdle: 300 * time.Millisecond, Logger: logger})
			clock := &rpClock{}
			clock.shift(-tc.age)
			h.gw.SetRestoreClockForTest(clock.now)
			h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
			h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`) // taken that long ago
			clock.shift(0)
			h.okAs("a1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`) // the run's last word, now
			if tc.auto {
				eventually(t, "the watchdog's restore", func() bool { return sameFc(h.unit.unitPEQ(), 50) })
				return
			}
			eventually(t, "the point offered", func() bool { b := briefPoint(t, h); return b != nil && b["live"] == false })
			time.Sleep(900 * time.Millisecond)
			if !sameFc(h.unit.unitPEQ(), 80) || pendingPoint(t, h) == nil {
				t.Fatalf("the watchdog put back a point taken %s ago: %v", tc.age, h.unit.unitPEQ())
			}
			if !strings.Contains(logs.String(), "taken more than") {
				t.Fatalf("the log does not say why:\n%s", logs.String())
			}
		})
	}
}

// The age limit is the gateway's to set.
func TestRestorePointMaxAgeIsConfigurable(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{RestoreIdle: 300 * time.Millisecond})
	h.gw.SetRestoreMaxAgeForTest(100 * time.Millisecond)
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`)
	h.okAs("a1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	eventually(t, "the point offered", func() bool { b := briefPoint(t, h); return b != nil && b["live"] == false })
	time.Sleep(900 * time.Millisecond)
	if !sameFc(h.unit.unitPEQ(), 80) || pendingPoint(t, h) == nil {
		t.Fatalf("the watchdog put back a point older than the limit: %v", h.unit.unitPEQ())
	}
}

// The machine slept (the wall clock ran far ahead of the timer): the silence was not three minutes of anybody's
// time, and nothing is put back on waking.
func TestRestorePointWatchdogOnlyOffersAfterTheMachineSlept(t *testing.T) {
	logs, logger := rpLogs()
	h, _ := rpStart(t, gateway.Config{RestoreIdle: 300 * time.Millisecond, Logger: logger})
	clock := &rpClock{}
	h.gw.SetRestoreClockForTest(clock.now)
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`)
	h.okAs("a1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	clock.shift(5 * time.Minute) // asleep for five minutes, well inside the age limit
	eventually(t, "the point offered", func() bool { b := briefPoint(t, h); return b != nil && b["live"] == false })
	time.Sleep(900 * time.Millisecond)
	if !sameFc(h.unit.unitPEQ(), 80) || pendingPoint(t, h) == nil {
		t.Fatalf("the watchdog put the point back after a sleep: %v", h.unit.unitPEQ())
	}
	if !strings.Contains(logs.String(), "asleep") {
		t.Fatalf("the log does not say why:\n%s", logs.String())
	}
}

// A point found at startup is never put back by the gateway itself, whatever its run says afterwards.
func TestRestorePointFoundAtStartupIsOnlyOffered(t *testing.T) {
	h, paths := rpStart(t, gateway.Config{})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	p := h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`)
	h.okAs("a1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	h.stop()
	h2 := startWith(t, h.unit, gateway.Config{EQSetsPath: paths.sets, RestorePointPath: paths.point, RestoreIdle: 200 * time.Millisecond})
	if b := briefPoint(t, h2); b == nil || b["id"] != p["id"] || b["live"] != false {
		t.Fatalf("after the restart: %v", b)
	}
	time.Sleep(800 * time.Millisecond)
	if !sameFc(h2.unit.unitPEQ(), 80) || pendingPoint(t, h2) == nil {
		t.Fatalf("a point found at startup was put back by the watchdog: %v", h2.unit.unitPEQ())
	}
	// Its run's page is still there after all: it works on (the banner hides), but the gateway keeps its hands off.
	h2.ok("POST", "/api/restore-point/touch", `{"id":"`+p["id"].(string)+`"}`)
	if b := briefPoint(t, h2); b["live"] != true {
		t.Fatalf("a touched point is not live: %v", b)
	}
	time.Sleep(800 * time.Millisecond)
	if !sameFc(h2.unit.unitPEQ(), 80) || pendingPoint(t, h2) == nil {
		t.Fatalf("a point found at startup was put back by the watchdog after a touch: %v", h2.unit.unitPEQ())
	}
	if b := briefPoint(t, h2); b["live"] != false {
		t.Fatalf("the silent run's point is not offered: %v", b)
	}
	if out := h2.ok("POST", "/api/restore-point/restore", `{}`); out["restored"] != true || !sameFc(h2.unit.unitPEQ(), 50) {
		t.Fatalf("restore = %v", out)
	}
}

// ---- R3: the unit's bands are read even when the gateway holds the EQ as off -----------------------------------------

// The run turned the EQ off (the bands kept aside by the gateway). The vendor's app then writes bands of its own:
// the unit no longer holds what the run left, and the watchdog must see that on the unit, not in its own notes.
func TestRestorePointWatchdogReadsTheUnitsBandsWhileTheEQIsOff(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{RestoreIdle: 300 * time.Millisecond})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`)
	h.okAs("a1", "POST", "/api/peq/off", `{}`)
	h.unit.setUnitPEQ(map[string]any{"Fc": 200.0, "dB": -1.0, "Q": 2.0}) // behind the gateway's back
	time.Sleep(time.Second)
	if !sameFc(h.unit.unitPEQ(), 200) || pendingPoint(t, h) == nil {
		t.Fatalf("the watchdog overwrote bands written from elsewhere: %v, point %v", h.unit.unitPEQ(), pendingPoint(t, h))
	}
	if b := briefPoint(t, h); b["live"] != false || b["disturbed"] != true {
		t.Fatalf("brief = %v", b)
	}
}

// Nor is such a unit recorded as "EQ off": a restore would clear bands that were never the gateway's.
func TestRestorePointIsNotTakenWhileTheUnitHoldsBandsBehindAnEQThatIsOff(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/peq/off", `{}`)
	h.unit.setUnitPEQ(map[string]any{"Fc": 200.0, "dB": -1.0, "Q": 2.0})
	if code, out := h.do("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`); code != http.StatusConflict || !strings.Contains(out["error"].(string), "written from elsewhere") {
		t.Fatalf("the point: %d %v", code, out)
	}
}

// ---- R4: a restore that fails part-way ---------------------------------------------------------------------------------

// The run changed the EQ of two other variants and died on one of them. The restore visits the other, and then the
// profile from before cannot be selected: the unit must not stay on a variant nobody was listening to (bypassed, at
// that). It goes back to where the restore began, and the steps say where the unit was left.
func TestRestorePointAFailedRestoreGoesBackToWhereItBegan(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{})
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/restore-point", `{"reason":"speaker","run":"s1"}`)
	h.okAs("s1", "POST", "/api/profile", `{"name":"listening room","bypass":true}`)
	h.okAs("s1", "PUT", "/api/peq", `{"bands":[`+bandB+`]}`)
	h.okAs("s1", "POST", "/api/profile", `{"name":"listening room","bypass":false}`)
	h.okAs("s1", "PUT", "/api/peq", `{"bands":[`+bandC+`]}`)
	if got := pendingPoint(t, h); len(got["others"].([]any)) != 2 {
		t.Fatalf("others = %v", got["others"])
	}
	dropFile(h, "tweeter_protected_allpass.wav") // the profile from before cannot be selected any more
	out := h.ok("POST", "/api/restore-point/restore", `{}`)
	all, failed := stepsOf(out)
	if out["restored"] != false || out["pending"] != true {
		t.Fatalf("restore = %v", out)
	}
	if got := h.unit.currentFile(); got != "listening room.wav" {
		t.Fatalf("the unit was left on %s, not where the restore began; steps %v", got, all)
	}
	last := ""
	if len(failed) > 0 {
		last = failed[len(failed)-1]
	}
	if !strings.Contains(last, "the unit is left on") || !strings.Contains(last, `"listening room"`) || strings.Contains(last, "bypassed") {
		t.Fatalf("the steps do not say where the unit was left: %v", failed)
	}
}

// Where the restore began is itself the bypass the run turned on, and the profile from before (not bypassed) cannot
// be selected: the steps say the unit is left bypassed.
func TestRestorePointAFailedRestoreSaysWhenTheBypassIsLeftOn(t *testing.T) {
	h, _ := rpStart(t, gateway.Config{})
	selectProfile(t, h, "listening room", false)
	h.ok("PUT", "/api/peq", `{"bands":[`+bandA+`]}`)
	h.ok("POST", "/api/restore-point", `{"reason":"speaker","run":"s1"}`)
	h.okAs("s1", "POST", "/api/profile/bypass", `{"on":true}`)
	dropFile(h, "listening room.wav")
	out := h.ok("POST", "/api/restore-point/restore", `{}`)
	_, failed := stepsOf(out)
	if out["restored"] != false || len(failed) == 0 || !strings.Contains(failed[len(failed)-1], "the unit is left on") || !strings.Contains(failed[len(failed)-1], "bypassed") {
		t.Fatalf("restore = %v", out)
	}
}
