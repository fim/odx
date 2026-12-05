package gateway_test

import (
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/unit"
)

func TestAListenerWhoChoosesAnotherInputKeepsIt(t *testing.T) {
	r := startPlayback(t, nil)
	if code, out := r.do("POST", "/api/play", `{"kind":"noise","levelDb":-35,"noise":{"fs":48000,"seconds":30,"levelDb":-20,"from":20,"to":20000}}`); code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	if code, out := r.do("POST", "/api/source", `{"source":"coax"}`); code != 200 {
		t.Fatalf("source: %d %v", code, out)
	}
	r.do("POST", "/api/play/stop", `{}`)
	time.Sleep(300 * time.Millisecond) // the resync, had there been one
	if s := r.gw.Snapshot(); s.Source != unit.Coax {
		t.Fatalf("source %s: the listener's coax was overwritten", s.Source)
	}
}

const quickSweep = `{"fs":48000,"from":20,"to":20000,"seconds":1,"levelDb":-6,"fadeIn":0.05,"fadeOut":0.02,"silence":0.3,"tail":0.5}`

// peakOf is the stored impulse's largest sample in dB.
func peakOf(h *harness, m map[string]any) float64 {
	_, full := h.do("GET", "/api/measure/"+m["id"].(string), "")
	var pk float64
	for _, v := range full["h"].([]any) {
		pk = math.Max(pk, math.Abs(v.(float64)))
	}
	return 20 * math.Log10(pk)
}

func TestAutoMeasureBothSidesThroughTheStreamer(t *testing.T) {
	r := startPlayback(t, nil) // the room: left speaker at 0.5, right at 0.25
	before := r.gw.Snapshot()
	body := `{"side":"both","levelDb":-30,"name":"seat","purpose":"validation","tag":"t1","subject":"seat","sweep":` + quickSweep + `}`
	code, out := r.do("POST", "/api/measure/auto", body)
	if code != 200 {
		t.Fatalf("auto: %d %v", code, out)
	}
	ms := out["measurements"].([]any)
	if len(ms) != 2 {
		t.Fatalf("%d measurements", len(ms))
	}
	var peaks []float64
	for i, want := range []struct {
		ch   float64
		gain float64
		name string
	}{{-1, 0.5, "seat L"}, {-2, 0.25, "seat R"}} {
		m := ms[i].(map[string]any)
		if m["channel"] != want.ch || m["origin"] != "recording" || m["method"] != "farina" || m["name"] != want.name {
			t.Fatalf("measurement %d: %v %v %v %v", i, m["channel"], m["origin"], m["method"], m["name"])
		}
		rec := m["recording"].(map[string]any)
		if rec["via"] != "streamer" || !strings.Contains(rec["device"].(string), "Umik") {
			t.Fatalf("recording %v", rec)
		}
		c := m["context"].(map[string]any)
		if c["source"] != "streaming" || c["volumeDb"] != -30.0 || c["purpose"] != "validation" || c["tag"] != "t1" || c["subject"] != "seat" || c["chain"] != "profile" {
			t.Fatalf("context %v", c)
		}
		// The impulse's peak is the speaker's gain, less ~1.6 dB for the 20 Hz-20 kHz band limit.
		peaks = append(peaks, peakOf(r.harness, m))
		if wantDB := 20*math.Log10(want.gain) - 1.6; math.Abs(peaks[i]-wantDB) > 0.5 {
			t.Errorf("%s: peak %.2f dB, want %.2f", want.name, peaks[i], wantDB)
		}
	}
	// Each side heard only its own speaker: the left (0.5) is 6 dB above the right (0.25).
	if d := peaks[0] - peaks[1]; math.Abs(d-6.02) > 0.2 {
		t.Errorf("left over right %.2f dB, want 6.02", d)
	}
	plays := r.streamer.playList()
	if len(plays) != 2 {
		t.Fatalf("streamer played %v", plays)
	}
	r.restored(before)
}

func TestAutoMeasureWithoutTheMicrophoneTouchesNothing(t *testing.T) {
	r := startPlayback(t, nil)
	r.mic.Missing = true
	before := r.gw.Snapshot()
	code, out := r.do("POST", "/api/measure/auto", `{"side":"L","levelDb":-30}`)
	if code != 503 || !strings.Contains(fmt.Sprint(out["error"]), "plugged in") {
		t.Fatalf("auto: %d %v", code, out)
	}
	if p := r.streamer.playList(); len(p) != 0 {
		t.Fatalf("streamer played %v", p)
	}
	if s := r.gw.Snapshot(); s.Source != before.Source || s.VolumeDB != before.VolumeDB {
		t.Fatal("the unit was touched")
	}
	for _, body := range []string{`{"side":"L","levelDb":-15}`, `{"levelDb":-30}`, `{"side":"C","levelDb":-30}`, `{"side":"L","cal":"nope"}`} {
		if code, out := r.do("POST", "/api/measure/auto", body); code < 400 {
			t.Errorf("%s: %d %v", body, code, out)
		}
	}
}

func TestAutoMeasureFindsNoSweepInSilence(t *testing.T) {
	r := startPlayback(t, nil)
	before := r.gw.Snapshot()
	r.mic.Fill = func(_ time.Time, at int64, p []float64) { // a microphone in another room: noise only
		for i := range p {
			p[i] = 1e-4 * math.Sin(float64(at+int64(i))*0.37)
		}
	}
	code, out := r.do("POST", "/api/measure/auto", `{"side":"L","levelDb":-30,"sweep":`+quickSweep+`}`)
	if code != 422 || !strings.Contains(fmt.Sprint(out["error"]), "no sweep") {
		t.Fatalf("auto: %d %v", code, out)
	}
	r.restored(before)
}

func TestValidateNowMeasuresBothSidesForValidation(t *testing.T) {
	r := startPlayback(t, nil)
	if code, out := r.do("POST", "/api/mic/cal", `{"text":`+jsonString(umikCal)+`,"fileName":"7012345_90deg.txt"}`); code != 200 {
		t.Fatalf("cal: %d %v", code, out)
	}
	code, out := r.do("POST", "/api/validate/now", `{"levelDb":-30,"sweep":`+quickSweep+`}`)
	if code != 200 {
		t.Fatalf("validate now: %d %v", code, out)
	}
	ms := out["measurements"].([]any)
	l, rr := ms[0].(map[string]any), ms[1].(map[string]any)
	if out["cal"] != "7012345-90" || l["recording"].(map[string]any)["cal"] != "7012345-90" {
		t.Fatalf("calibration %v / %v", out["cal"], l["recording"])
	}
	tag := out["tag"].(string)
	if !strings.HasPrefix(tag, "validate-") || l["context"].(map[string]any)["purpose"] != "validation" || l["context"].(map[string]any)["subject"] != "seat" {
		t.Fatalf("tag %q context %v", tag, l["context"])
	}
	// One Validate run, both sides at position 1.
	for _, m := range []map[string]any{l, rr} {
		run, _ := m["context"].(map[string]any)["run"].(map[string]any)
		if run["kind"] != "validate" || !strings.HasPrefix(fmt.Sprint(run["id"]), "validate-") || run["pos"] != 1.0 || run["take"] != 1.0 {
			t.Fatalf("run %v", run)
		}
	}
	if l["context"].(map[string]any)["run"].(map[string]any)["id"] != rr["context"].(map[string]any)["run"].(map[string]any)["id"] {
		t.Fatal("two runs")
	}
	if out["page"] != "/validate.html?left="+l["id"].(string)+"&right="+rr["id"].(string) {
		t.Fatalf("page %v", out["page"])
	}
	if code, rep := r.do("GET", out["report"].(string), ""); code != 200 {
		t.Fatalf("report: %d %v", code, rep)
	}
}

func TestLiveMeasurementFollowsTheProfileAndStoresEachState(t *testing.T) {
	// The music is paced to the live engine (musicClock): under a loaded -race run the engine fell to a fraction of real
	// time, and the track ended with the second state's music still queued.
	r := startPlaybackOn(t, newMusicClock(t), func(c *gateway.Config, _ *fakeStreamer) { c.LiveMinStoreSeconds = 2 })
	before := r.gw.Snapshot()
	writeTrack(t, filepath.Join(r.music, "pink.wav"), 16)
	code, out := r.do("POST", "/api/live", `{"path":"pink.wav","side":"L","name":"t"}`)
	if code != 200 {
		t.Fatalf("live: %d %v", code, out)
	}
	id := out["id"].(string)
	if s := r.gw.Snapshot(); s.Source != unit.Streaming || s.Activity == nil || s.Activity.Kind != "live" {
		t.Fatalf("during: %s %+v", s.Source, s.Activity)
	}
	// Locking takes about 7 s of music, and the live curve's first average comes a little after the lock: wait for
	// them (the track is 16 s, so the profile switch below still lands mid-track).
	var sess map[string]any
	averaged := func(s map[string]any) bool {
		lv, _ := s["live"].(map[string]any)
		hz, _ := lv["hz"].([]any)
		sides, _ := lv["sides"].([]any)
		if len(hz) == 0 || len(sides) == 0 {
			return false
		}
		db, _ := sides[0].(map[string]any)["db"].([]any)
		for i, f := range hz {
			if f.(float64) > 1000 && i < len(db) {
				return db[i].(float64) > -100
			}
		}
		return false
	}
	// The deadline is in music, not wall time: what matters is that the lock comes with enough of the 16 s track left
	// for the profile switch. The wall-clock bound only catches a session that never gets there.
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(250 * time.Millisecond) {
		_, mid := r.do("GET", "/api/live", "")
		sess = mid["session"].(map[string]any)
		st := sess["status"].(map[string]any)
		if st["locked"] == true && averaged(sess) {
			break
		}
		if pos, _ := st["position"].(float64); pos > 11 || time.Now().After(deadline) {
			t.Fatalf("not locked with a live curve %.1f s into the track: %v", pos, st)
		}
	}
	// The live curve: the left speaker at 0.5 is -6 dB.
	lv := sess["live"].(map[string]any)
	hz, side := lv["hz"].([]any), lv["sides"].([]any)[0].(map[string]any)
	for i, f := range hz {
		if f.(float64) > 200 && f.(float64) < 5000 {
			if d := side["db"].([]any)[i].(float64); math.Abs(d+6.02) > 1 {
				t.Errorf("%.0f Hz: %.2f dB, want -6", f, d)
			}
		}
	}
	if code, out := r.do("POST", "/api/profile", `{"name":"listening room"}`); code != 200 {
		t.Fatalf("profile: %d %v", code, out)
	}
	r.waitForLong(func(s gateway.Snapshot) bool { return s.Activity == nil }, 2*time.Minute)
	r.restored(before)
	_, end := r.do("GET", "/api/live", "")
	sess = end["session"].(map[string]any)
	states := sess["states"].([]any)
	if len(states) != 2 || sess["running"] != false || sess["error"] != nil {
		t.Fatalf("states %v running %v error %v", states, sess["running"], sess["error"])
	}
	if !strings.Contains(states[1].(map[string]any)["label"].(string), "listening room") {
		t.Fatalf("second state %v", states[1])
	}
	stored := sess["stored"].([]any)
	if len(stored) != 2 {
		t.Fatalf("stored %v", stored)
	}
	ids := states[1].(map[string]any)["measurements"].([]any)
	if len(ids) != 1 {
		t.Fatalf("the second state's measurements %v", ids)
	}
	_, m := r.do("GET", "/api/measure/"+ids[0].(string), "")
	c := m["context"].(map[string]any)
	if m["origin"] != "live" || m["method"] != "transfer-function" || m["channel"] != -1.0 || c["tag"] != "live:"+id ||
		c["purpose"] != "validation" || c["profile"] != "listening room" {
		t.Fatalf("stored %v %v %v %v", m["origin"], m["method"], m["channel"], c)
	}
	if pk := peakOf(r.harness, m); math.Abs(pk+6.02) > 1 {
		t.Fatalf("stored impulse peak %.2f dB", pk)
	}
	// The stored measurement says where it reads (the coherence's usable range), and the session its verdict.
	if li := m["live"].(map[string]any); li["usableFromHz"] == nil || li["usableToHz"].(float64) <= li["usableFromHz"].(float64) {
		t.Fatalf("stored usable range %v", li)
	}
	if sess["lock"] == nil || states[1].(map[string]any)["verdict"].(map[string]any)["quality"].(map[string]any)["grade"] == "" {
		t.Fatalf("no verdict: lock %v, state %v", sess["lock"], states[1])
	}
	_, snaps := r.do("GET", "/api/live/snapshots", "")
	if ss := snaps["states"].([]any); len(ss) != 2 || ss[0].(map[string]any)["curves"] == nil {
		t.Fatalf("snapshots %v", snaps)
	}
}
