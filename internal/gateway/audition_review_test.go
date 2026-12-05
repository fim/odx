package gateway_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/streamer"
)

// Review findings on the filter audition (2026-12-03): each test is one way the bypass could be left on the unit,
// or the audition could be left half-started, or another write could pull the ground from under it.

// TestAuditionRefusesOutputsOutOfRangeAndCanStartAfterwards: an output the unit does not have is a bad request, not
// a panic that leaves the gateway thinking a start is still under way.
func TestAuditionRefusesOutputsOutOfRangeAndCanStartAfterwards(t *testing.T) {
	r := startAuditionRig(t, nil, nil)
	stop := r.play(0.5)
	defer stop()
	for _, outs := range []string{`{"left":9,"right":3}`, `{"left":2,"right":-1}`} {
		body := strings.Replace(auditionBody, `"right":"fix-right",`, `"right":"fix-right","outputs":`+outs+`,`, 1)
		if code, out := r.do("POST", "/api/audition", body); code != 400 || !strings.Contains(out["error"].(string), "output") {
			t.Fatalf("outputs %s: %d %v", outs, code, out)
		}
	}
	if st := r.audition(); st["state"] != "off" || r.gw.Snapshot().Audition != nil {
		t.Fatalf("after a refused start: %v", st)
	}
	r.start()
	r.do("POST", "/api/audition/stop", `{}`)
	r.waitEnded("stopped")
}

// TestAuditionChecksTheUnitBeforeLeavingItInBypass: the snapshot said another profile plays (it was, for a moment),
// but by the time the audition ends the unit plays its bypass again: the gateway reads the unit and puts it back.
func TestAuditionChecksTheUnitBeforeLeavingItInBypass(t *testing.T) {
	r := startAuditionRig(t, nil, func(c *gateway.Config) { c.AuditionWatch = 700 * time.Millisecond })
	stop := r.play(0.5)
	defer stop()
	r.start()
	r.unit.switchToFilter([]json.RawMessage{json.RawMessage(`"tweeter_protected_allpass.wav"`)})
	r.waitFor(func(s gateway.Snapshot) bool { return s.Profile == "tweeter_protected_allpass" })
	r.unit.mu.Lock()
	r.unit.current = bypassFile // back, without a word to the gateway: its snapshot is now stale
	r.unit.mu.Unlock()
	r.waitEnded("changed elsewhere")
}

// TestWhileAuditioningOtherWritesThatMoveTheGroundWait: every write that switches the variant, replaces a profile,
// changes what the bypass's outputs play, or measures through the unit is refused while an audition runs.
func TestWhileAuditioningOtherWritesThatMoveTheGroundWait(t *testing.T) {
	r := startAuditionRig(t, nil, nil)
	stop := r.play(0.5)
	defer stop()
	r.start()
	for _, path := range []string{"/api/restore-point", "/api/restore-point/restore", "/api/profile/import", "/api/correct/install",
		"/api/import/fir", "/api/profile/duplicate", "/api/trim", "/api/delay", "/api/setup", "/api/measure/sweep",
		"/api/measure/auto", "/api/validate/now", "/api/live", "/api/play", "/api/streamer/test"} {
		code, out := r.do("POST", path, `{}`)
		if code != 409 || !strings.Contains(out["error"].(string), "audition") {
			t.Errorf("%s during an audition: %d %v", path, code, out)
		}
	}
	r.do("POST", "/api/audition/stop", `{}`)
	r.waitEnded("stopped")
}

func TestAuditionWaitsForAPendingRestorePoint(t *testing.T) {
	r := startAuditionRig(t, nil, nil)
	stop := r.play(0.5)
	defer stop()
	if code, out := r.do("POST", "/api/restore-point", `{"reason":"validate","run":"v1"}`); code != 200 {
		t.Fatalf("restore point: %d %v", code, out)
	}
	code, out := r.do("POST", "/api/audition", auditionBody)
	if code != 409 || !strings.Contains(out["error"].(string), "restore point") {
		t.Fatalf("an audition over a pending restore point: %d %v", code, out)
	}
	if n := len(r.unit.calls("FilterManager.switchToFilter")); n != 0 {
		t.Fatalf("%d switches", n)
	}
}

// TestAuditionDrainsTheOutputEvenWhenPaused: the filter ran, so the output may still hold filtered audio; the unit
// comes out of bypass only once that has played, however long ago the last chunk went through.
func TestAuditionDrainsTheOutputEvenWhenPaused(t *testing.T) {
	r := startAuditionRig(t, nil, nil)
	s, err := r.gw.Sink().Open("upnp", "Phone", streamer.Controls{})
	if err != nil {
		t.Fatal(err)
	}
	w, _ := s.Begin(streamer.Format{Rate: 48000, Channels: 2, Bits: 24}, streamer.Meta{})
	go func() { _, _ = w.Write(noise(10 * 48000)) }()
	soon(t, "it plays", func() bool { return r.spk.frames() > 4800 })
	r.start()
	time.Sleep(200 * time.Millisecond)
	s.Pause()
	time.Sleep(600 * time.Millisecond) // nothing has gone through the filter for a while
	delay := time.Duration(dig(r.streamerState(), "output", "wired", "delayMs").(float64)) * time.Millisecond
	if delay < 100*time.Millisecond {
		t.Fatalf("the wired output says it holds %v: too little for this test", delay)
	}
	began := time.Now()
	r.do("POST", "/api/audition/stop", `{}`)
	if took := time.Since(began); took < delay {
		t.Fatalf("the unit was put back %v after the stop, before the output's %v had played", took, delay)
	}
	r.waitEnded("stopped")
	s.Close()
}

// TestAFailedRestoreIsTriedAgain: the unit refused the switch back; the gateway keeps trying until it takes.
func TestAFailedRestoreIsTriedAgain(t *testing.T) {
	r := startAuditionRig(t, nil, nil)
	stop := r.play(0.5)
	defer stop()
	r.start()
	r.unit.mu.Lock()
	r.unit.failSwitch = 1
	r.unit.mu.Unlock()
	_, out := r.do("POST", "/api/audition/stop", `{}`)
	if dig(out, "last", "restored") != false || dig(out, "last", "error") == nil {
		t.Fatalf("a refused switch back reported as %v", out["last"])
	}
	r.waitEnded("stopped")
}

func TestAuditionNeedsARecordOnDisk(t *testing.T) {
	r := startAuditionRig(t, nil, func(c *gateway.Config) { c.AuditionPath = "" })
	stop := r.play(0.5)
	defer stop()
	code, out := r.do("POST", "/api/audition", auditionBody)
	if code != 409 || !strings.Contains(out["error"].(string), "audition-record") {
		t.Fatalf("without a record file: %d %v", code, out)
	}
	if _, err := os.Stat(r.record); !os.IsNotExist(err) {
		t.Fatal("a record was written")
	}
}
