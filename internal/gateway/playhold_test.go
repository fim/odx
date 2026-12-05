package gateway_test

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/unit"
	"github.com/fim/odx/internal/wavio"
)

// waitPlay polls GET /api/play until cond holds on its reply.
func (r *playRig) waitPlay(t *testing.T, cond func(st map[string]any) bool, what string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		_, st := r.do("GET", "/api/play", "")
		if cond(st) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s: %v", what, st)
		}
		time.Sleep(30 * time.Millisecond)
	}
}

// nudged waits until Master has been written to half a dB below db and then to db: a nudge, both writes of it
// taken by the unit. Between the two the unit reads half a dB low, so Master is compared with db after this, not
// after a sleep that may end there.
func nudged(t *testing.T, u *fakeUnit, db float64) {
	t.Helper()
	soon(t, fmt.Sprintf("Master is nudged to %v and back to %v", db-0.5, db), func() bool {
		w := u.writes()
		for i := 1; i < len(w); i++ {
			if w[i-1] == db-0.5 && w[i] == db {
				return true
			}
		}
		return false
	})
}

func activeStage(st map[string]any) string {
	a, _ := st["active"].(map[string]any)
	if a == nil {
		return ""
	}
	s, _ := a["stage"].(string)
	return s
}

// A browser records the sweep while the gateway plays it: the gateway must keep the unit on the streamer, at the
// sweep's Master, until the browser has stopped recording, and the measurement must carry what played during the
// sweep (not what the unit went back to).
func TestAHeldSweepKeepsTheStreamerUntilReleasedAndTheRecordingTakesItsContext(t *testing.T) {
	r := startPlayback(t, nil)
	before := r.gw.Snapshot()
	p := twoSecondSweep()
	p.Marker = true
	code, out := r.do("POST", "/api/play", fmt.Sprintf(`{"kind":"sweep","side":"L","levelDb":-30,"hold":true,"sweep":%s}`, sweepJSON(p)))
	if code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	id := out["id"].(string)
	st := r.waitPlay(t, func(st map[string]any) bool { return activeStage(st) == "played" }, "the sweep to finish playing")
	if a := st["active"].(map[string]any); a["complete"] != true || a["id"] != id {
		t.Fatalf("held session %v, want it complete", a)
	}
	time.Sleep(200 * time.Millisecond)
	if snap := r.gw.Snapshot(); snap.Source != unit.Streaming || snap.VolumeDB != -30 {
		t.Fatalf("held: source %s volume %v, want streaming at -30 until released", snap.Source, snap.VolumeDB)
	}
	if code, out := r.do("POST", "/api/play/stop", `{}`); code != 200 || out["stopped"] != true {
		t.Fatalf("release: %d %v", code, out)
	}
	r.restored(before)
	_, st = r.do("GET", "/api/play", "")
	if last := st["last"].(map[string]any); last["complete"] != true || last["stage"] != "ended" {
		t.Fatalf("last %v", last)
	}
	// The recording comes in after the restore; its context is the playback's.
	rec := recordSweep(p, 48000, 120, 143, -0.35, 0, 0.4)
	body := fmt.Sprintf(`{"name":"here L","channel":-1,"play":%q,"device":"Umik-1  Gain: 18dB (2752:0007)","purpose":"validation","wav":%q,"sweep":%s}`, id, b64(wavio.EncodePCM24(48000, rec)), sweepJSON(p))
	code, m := r.do("POST", "/api/measure/recording", body)
	if code != 200 {
		t.Fatalf("recording: %d %v", code, m)
	}
	if info := m["recording"].(map[string]any); info["device"] != "browser: Umik-1  Gain: 18dB (2752:0007)" || info["via"] != "streamer" {
		t.Fatalf("recording %v: want the browser's mic named, played via the streamer", info)
	}
	c := m["context"].(map[string]any)
	if c["volumeDb"] != -30.0 || c["source"] != string(unit.Streaming) || c["purpose"] != "validation" {
		t.Fatalf("context %v, want the sweep's (streaming at -30) with the request's purpose", c)
	}
}

// A sweep stopped part-way (Listen's stop, another player taking the streamer) must not become a measurement.
func TestARecordingOfAPlaybackCutShortIsRefused(t *testing.T) {
	r := startPlayback(t, nil)
	p := twoSecondSweep()
	p.Marker = true
	code, out := r.do("POST", "/api/play", fmt.Sprintf(`{"kind":"sweep","side":"R","levelDb":-30,"hold":true,"sweep":%s}`, sweepJSON(p)))
	if code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	id := out["id"].(string)
	if code, out := r.do("POST", "/api/play/stop", `{}`); code != 200 {
		t.Fatalf("stop: %d %v", code, out)
	}
	_, st := r.do("GET", "/api/play", "")
	if last := st["last"].(map[string]any); last["complete"] == true {
		t.Fatalf("a stopped sweep reported complete: %v", last)
	}
	rec := recordSweep(p, 48000, 120, 143, -0.35, 0, 0.4)
	wav := b64(wavio.EncodePCM24(48000, rec))
	code, m := r.do("POST", "/api/measure/recording", fmt.Sprintf(`{"channel":-2,"play":%q,"wav":%q,"sweep":%s}`, id, wav, sweepJSON(p)))
	if code != 409 || !strings.Contains(fmt.Sprint(m["error"]), "did not play to the end") {
		t.Fatalf("cut-short recording: %d %v", code, m)
	}
	code, m = r.do("POST", "/api/measure/recording", fmt.Sprintf(`{"channel":-2,"play":"nosuch","wav":%q,"sweep":%s}`, wav, sweepJSON(p)))
	if code != 404 {
		t.Fatalf("unknown playback: %d %v", code, m)
	}
}

// A held playback nobody releases (the page closed) ends by itself.
func TestAnUnreleasedHoldEndsByItself(t *testing.T) {
	r := startPlayback(t, func(c *gateway.Config, _ *fakeStreamer) { c.PlayHoldLimit = 300 * time.Millisecond })
	before := r.gw.Snapshot()
	p := twoSecondSweep()
	if code, out := r.do("POST", "/api/play", fmt.Sprintf(`{"kind":"sweep","levelDb":-30,"hold":true,"sweep":%s}`, sweepJSON(p))); code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	r.waitPlay(t, func(st map[string]any) bool { return st["active"] == nil && st["last"] != nil }, "the hold to lapse")
	r.restored(before)
}

// The DEQX takes a moment to lock onto the streaming input after the switch, swallowing the file's first moments:
// every test signal it streams starts with StreamLead of silence, so only silence is lost.
func TestStreamedSignalsStartWithSilenceForTheInputSwitch(t *testing.T) {
	r := startPlayback(t, func(c *gateway.Config, _ *fakeStreamer) { c.StreamLead = time.Second })
	p := twoSecondSweep()
	if code, out := r.do("POST", "/api/play", fmt.Sprintf(`{"kind":"sweep","side":"L","levelDb":-30,"sweep":%s}`, sweepJSON(p))); code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	r.streamer.mu.Lock()
	l := r.streamer.l
	r.streamer.mu.Unlock()
	want := 48000 + len(p.Stimulus())
	if len(l) != want {
		t.Fatalf("%d frames streamed, want %d (1 s of lead, then the sweep file)", len(l), want)
	}
	for i := 0; i < 48000; i++ {
		if l[i] != 0 {
			t.Fatalf("frame %d of the lead is %g, want silence", i, l[i])
		}
	}
	var peak float64
	for _, v := range l[48000:] {
		peak = max(peak, v)
	}
	if peak == 0 {
		t.Fatal("the sweep after the lead is silent")
	}
}

// Volumio plays our WAV as a radio stream: when it ends, it reconnects and plays it again (seen live 2026-11-11, the
// second sweep's start landing in the recording). The gateway follows the streamer's position and stops it at the
// file's end, before a replay can be heard; a test signal ends with StreamTail of silence, so the audio still in the
// streamer's buffer at that moment is silence too.
func TestAStreamerThatReplaysTheFileIsStoppedAtItsEnd(t *testing.T) {
	r := startPlayback(t, func(c *gateway.Config, st *fakeStreamer) {
		c.StreamLead, c.StreamTail = 300*time.Millisecond, 300*time.Millisecond
		st.replay = true
	})
	before := r.gw.Snapshot()
	start := time.Now()
	if code, out := r.do("POST", "/api/play", `{"kind":"noise","levelDb":-30,"noise":{"fs":48000,"seconds":1,"levelDb":-20,"from":20,"to":20000}}`); code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	st := r.waitPlay(t, func(st map[string]any) bool { return st["active"] == nil && st["last"] != nil }, "the end")
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("ended after %v: the replay ran on to the time limit", took)
	}
	if last := st["last"].(map[string]any); last["complete"] != true || last["stage"] != "ended" {
		t.Fatalf("last %v", last)
	}
	r.streamer.mu.Lock()
	cmds := append([]string(nil), r.streamer.commands...)
	r.streamer.mu.Unlock()
	if !slices.Contains(cmds, "stop") {
		t.Fatalf("the streamer was never stopped: %v", cmds)
	}
	r.restored(before)
}

func TestStreamedSignalsEndWithSilence(t *testing.T) {
	r := startPlayback(t, func(c *gateway.Config, _ *fakeStreamer) { c.StreamTail = time.Second })
	p := twoSecondSweep()
	if code, out := r.do("POST", "/api/play", fmt.Sprintf(`{"kind":"sweep","side":"L","levelDb":-30,"sweep":%s}`, sweepJSON(p))); code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	r.streamer.mu.Lock()
	l := r.streamer.l
	r.streamer.mu.Unlock()
	if want := len(p.Stimulus()) + 48000; len(l) != want {
		t.Fatalf("%d frames streamed, want %d (the sweep file, then 1 s of tail)", len(l), want)
	}
	for _, v := range l[len(l)-48000:] {
		if v != 0 {
			t.Fatal("the tail is not silent")
		}
	}
}

// Volumio applies its own stored volume to the DEQX as its playback starts (seen live 2026-11-11: the unit pushed
// the listening level, −35, a moment after the gateway raised Master to the sweep's −20, and the sweep played 15 dB
// low). The gateway sets the playback's Master again once the streamer has settled.
func TestThePlaybacksMasterIsSetAgainAfterTheStreamerApplysItsOwnVolume(t *testing.T) {
	var r *playRig
	r = startPlayback(t, func(c *gateway.Config, st *fakeStreamer) {
		c.VolumeReassert = []time.Duration{400 * time.Millisecond}
		c.StreamLead = 100 * time.Millisecond // a test signal (silent lead) is nudged
		st.onPlay = func() {
			time.Sleep(150 * time.Millisecond)
			r.unit.externalVolume(r.gw.Snapshot().VolumeDB - 3) // not the gateway's value
		}
	})
	if code, out := r.do("POST", "/api/play", `{"kind":"noise","levelDb":-30,"noise":{"fs":48000,"seconds":2,"levelDb":-20,"from":20,"to":20000}}`); code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	nudged(t, r.unit, -30) // the one reassertion, 400 ms in
	if got := r.unit.masterDB(); got != -30 {
		t.Fatalf("Master during the playback %v, want -30 set again after the streamer's own volume", got)
	}
}

// The unit can hold the gateway's Master in its mixer while the hardware plays at the streamer's (seen live
// 2026-11-11: read-backs said −20, the sweep played at −35; a 0.5 dB nudge and back fixed every take). So each check
// nudges Master down and back to the playback's, never above it.
func TestEachCheckNudgesMasterSoTheUnitAppliesIt(t *testing.T) {
	r := startPlayback(t, func(c *gateway.Config, _ *fakeStreamer) {
		c.VolumeReassert, c.StreamLead = []time.Duration{200 * time.Millisecond}, 100*time.Millisecond
	})
	if code, out := r.do("POST", "/api/play", `{"kind":"noise","levelDb":-30,"noise":{"fs":48000,"seconds":2,"levelDb":-20,"from":20,"to":20000}}`); code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	nudged(t, r.unit, -30) // the one check, 200 ms in
	w := r.unit.writes()
	for _, v := range w {
		if v > -30 {
			t.Fatalf("Master written above the playback's: %v", w)
		}
	}
	if got := r.unit.masterDB(); got != -30 {
		t.Fatalf("Master writes %v, now %v: want it back at -30 after the nudge", w, got)
	}
}

// From review: a stop landing between a nudge's two writes must still leave the volume put back.
func TestAStopDuringANudgeStillRestoresTheVolume(t *testing.T) {
	r := startPlayback(t, func(c *gateway.Config, _ *fakeStreamer) {
		c.VolumeReassert, c.StreamLead = []time.Duration{100 * time.Millisecond}, 100*time.Millisecond
	})
	before := r.gw.Snapshot()
	if code, out := r.do("POST", "/api/play", `{"kind":"noise","levelDb":-30,"noise":{"fs":48000,"seconds":5,"levelDb":-20,"from":20,"to":20000}}`); code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	r.unit.mu.Lock()
	r.unit.volumeDelay = 150 * time.Millisecond // the nudge's first write is in flight when the stop comes
	r.unit.mu.Unlock()
	time.Sleep(180 * time.Millisecond)
	if code, out := r.do("POST", "/api/play/stop", `{}`); code != 200 {
		t.Fatalf("stop: %d %v", code, out)
	}
	r.restored(before)
	if got := r.unit.masterDB(); got != before.VolumeDB {
		t.Fatalf("Master %v after the stop, want %v put back", got, before.VolumeDB)
	}
}

// From review: a jump back early in the file (a reconnect mid-file) is not the replay at the end: not complete.
func TestAJumpBackMidFileIsNotAPlayedFile(t *testing.T) {
	r := startPlayback(t, func(c *gateway.Config, st *fakeStreamer) {
		c.StreamLead, c.StreamTail = 300*time.Millisecond, 300*time.Millisecond
		st.jumpAt = 2 * time.Second
	})
	// 6.6 s in all: a jump at 2 s is far from the end (StreamTail + 3 s).
	if code, out := r.do("POST", "/api/play", `{"kind":"noise","levelDb":-30,"noise":{"fs":48000,"seconds":6,"levelDb":-20,"from":20,"to":20000}}`); code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	st := r.waitPlay(t, func(st map[string]any) bool { return st["active"] == nil && st["last"] != nil }, "the end")
	if last := st["last"].(map[string]any); last["complete"] == true {
		t.Fatalf("a playback that jumped back mid-file reported complete: %v", last)
	}
}

// Music has no silent lead, but the DEQX swallows the first ~5 s of any stream: music is nudged only within the
// first 4 s (inaudible), and not after (a listener would hear it, and a turn-down would be undone).
func TestMusicIsNudgedOnlyWhileItsStartIsSwallowed(t *testing.T) {
	r := startPlayback(t, func(c *gateway.Config, _ *fakeStreamer) {
		c.VolumeReassert = []time.Duration{100 * time.Millisecond, 4500 * time.Millisecond}
	})
	writeTrack(t, filepath.Join(r.music, "a.wav"), 6)
	if code, out := r.do("POST", "/api/play", `{"kind":"music","path":"a.wav","volumeDb":-30}`); code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	time.Sleep(5200 * time.Millisecond)
	r.unit.mu.Lock()
	w := append([]float64(nil), r.unit.masterWrites...)
	r.unit.mu.Unlock()
	n := 0
	for _, v := range w {
		if v == -30.5 {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("music nudged %d times (writes %v): want once, at 100 ms only", n, w)
	}
}

// From the third review: music the gateway plays through the DEQX's streamer WITHOUT a level of its own (a live
// measurement on music, a comparison) had nothing holding Master at all, while the streamer applies its own stored
// volume as it starts. It is held now as the network player's stream is: the unit's own Master, read before the
// streamer is told to play, is put back through the seconds in which the DEQX still swallows the stream's start,
// never above.
func TestMusicWithoutALevelOfItsOwnHasItsMasterHeld(t *testing.T) {
	var r *playRig
	var before float64
	var pushed atomic.Bool
	r = startPlayback(t, func(c *gateway.Config, st *fakeStreamer) {
		c.PlaybackHoldEvery = 100 * time.Millisecond
		st.onPlay = func() { r.unit.externalVolume(before + 12); pushed.Store(true) } // the streamer's own volume lands, louder
	})
	before = r.unit.masterDB()
	writeTrack(t, filepath.Join(r.music, "a.wav"), 6)
	if code, out := r.do("POST", "/api/play", `{"kind":"music","path":"a.wav"}`); code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	// Seen back at what it was, after the push: one look, and not a second one for the verdict (the hold is still
	// running, and between a nudge's two writes the unit reads half a dB lower).
	soon(t, fmt.Sprintf("the streamer's push (%v) is put back to %v", before+12, before), func() bool {
		return pushed.Load() && r.unit.masterDB() == before
	})
	w := r.unit.writes()
	for _, v := range w {
		if v > before {
			t.Fatalf("Master written above what it was (%v): %v", before, w)
		}
	}
}

// And when it cannot be put back, the music is stopped.
func TestMusicWhoseMasterCannotBeHeldIsStopped(t *testing.T) {
	var r *playRig
	var before float64
	r = startPlayback(t, func(c *gateway.Config, st *fakeStreamer) {
		c.PlaybackHoldEvery = 100 * time.Millisecond
		c.PlaybackHoldFor = 600 * time.Millisecond
		st.onPlay = func() {
			r.unit.mu.Lock()
			r.unit.dropVolume = 1 << 20 // the unit acknowledges writes and keeps what it has
			r.unit.mu.Unlock()
			r.unit.externalVolume(before + 12)
		}
	})
	before = r.unit.masterDB()
	writeTrack(t, filepath.Join(r.music, "a.wav"), 6)
	if code, out := r.do("POST", "/api/play", `{"kind":"music","path":"a.wav"}`); code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	st := r.waitPlay(t, func(st map[string]any) bool { return st["active"] == nil && st["last"] != nil }, "the music to be stopped")
	if last := st["last"].(map[string]any); last["complete"] == true {
		t.Fatalf("music whose volume could not be held played to its end: %v", last)
	}
}

// From the fourth review: music stopped within its first seconds left its hold running (for an hour): it kept
// writing Master, and a turn-down on the unit was written back up. The hold ends with the playback.
func TestTheHoldOnMusicEndsWithTheMusic(t *testing.T) {
	r := startPlayback(t, func(c *gateway.Config, _ *fakeStreamer) { c.PlaybackHoldEvery = 60 * time.Millisecond })
	before := r.unit.masterDB()
	writeTrack(t, filepath.Join(r.music, "a.wav"), 6)
	if code, out := r.do("POST", "/api/play", `{"kind":"music","path":"a.wav"}`); code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	writes := func() int { r.unit.mu.Lock(); defer r.unit.mu.Unlock(); return len(r.unit.masterWrites) }
	deadline := time.Now().Add(3 * time.Second)
	for writes() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if writes() == 0 {
		t.Fatal("the hold never wrote")
	}
	if code, out := r.do("POST", "/api/play/stop", `{}`); code != 200 {
		t.Fatalf("stop: %d %v", code, out)
	}
	r.waitPlay(t, func(st map[string]any) bool { return st["active"] == nil }, "the stop")
	n := writes()
	r.unit.externalVolume(before - 15) // the listener turns it down on the unit itself
	time.Sleep(600 * time.Millisecond)
	if m := writes(); m != n {
		t.Fatalf("%d Master writes after the music was stopped", m-n)
	}
	if got := r.unit.masterDB(); got != before-15 {
		t.Fatalf("the listener's %v on the unit was written back to %v", before-15, got)
	}
	if got := r.gw.Snapshot().VolumeDB; got != before-15 {
		t.Fatalf("the snapshot shows %v, the unit has %v", got, before-15)
	}
}

// From the fourth review: when the hold cannot put Master back, the playback is stopped, and the previous input
// must NOT be switched back in at the streamer's louder volume. It is left on the streamer's (now silent) input,
// the volume shown is what the unit really has, and the playback says what to do.
func TestMusicWhoseMasterCannotBeHeldLeavesTheOldInputOff(t *testing.T) {
	var r *playRig
	var before float64
	r = startPlayback(t, func(c *gateway.Config, st *fakeStreamer) {
		c.PlaybackHoldEvery = 60 * time.Millisecond
		c.PlaybackHoldFor = 400 * time.Millisecond
		st.onPlay = func() {
			r.unit.mu.Lock()
			r.unit.dropVolume = 1 << 20
			r.unit.mu.Unlock()
			r.unit.externalVolume(before + 12)
		}
	})
	before = r.unit.masterDB()
	was := r.source()
	if was == unit.Streaming {
		t.Fatal("the fixture starts on the streaming input")
	}
	writeTrack(t, filepath.Join(r.music, "a.wav"), 6)
	if code, out := r.do("POST", "/api/play", `{"kind":"music","path":"a.wav"}`); code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	st := r.waitPlay(t, func(st map[string]any) bool { return st["active"] == nil && st["last"] != nil }, "the music to be stopped")
	last := st["last"].(map[string]any)
	if msg, _ := last["error"].(string); !strings.Contains(msg, "volume") || !strings.Contains(msg, "input") {
		t.Fatalf("the playback's error does not say what happened and what was left: %q", msg)
	}
	time.Sleep(300 * time.Millisecond)
	if got := r.source(); got == was {
		t.Fatalf("the old input (%s) was switched back in with Master at %v, 12 dB above what it was", was, r.unit.masterDB())
	}
	if got := r.gw.Snapshot().VolumeDB; got != before+12 {
		t.Fatalf("the snapshot shows %v; the unit is at %v", got, before+12)
	}
}

// The hold on music with no level of its own changes what happens during playbacks the listener makes every day:
// it is off unless switched on (serve --playback-hold), and off, nothing is written to Master for such a playback.
func TestTheHoldOnMusicIsOffUnlessSwitchedOn(t *testing.T) {
	r := startPlayback(t, func(c *gateway.Config, _ *fakeStreamer) {
		c.PlaybackHold = false
		c.PlaybackHoldEvery = 50 * time.Millisecond
	})
	writeTrack(t, filepath.Join(r.music, "a.wav"), 3)
	if code, out := r.do("POST", "/api/play", `{"kind":"music","path":"a.wav"}`); code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	time.Sleep(800 * time.Millisecond)
	r.unit.mu.Lock()
	defer r.unit.mu.Unlock()
	if len(r.unit.masterWrites) != 0 {
		t.Fatalf("Master written %v with the hold off", r.unit.masterWrites)
	}
}
