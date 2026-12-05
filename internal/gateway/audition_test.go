package gateway_test

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fim/odx/internal/audition"
	"github.com/fim/odx/internal/correct"
	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/streamer"
	"github.com/fim/odx/internal/unit"
)

// The filter audition (audition.go): the gateway convolves what it streams with a candidate filter or the installed
// one while the unit plays its pass-through bypass. These tests play through the fake wired device and watch the
// fake unit's profile: nothing here reaches a real unit or player.

const (
	auditionProfile = "listening room"
	installedFile   = "listening room.wav"
	bypassFile      = "listening room_bypass.wav"
	// a design from the stored fixture measurements, for both sides on outputs 2 and 3
	auditionBody = `{"left":"fix-left","right":"fix-right","params":{"gateMs":3.2,"maxHz":20000,"boostDb":3,"cutDb":20}}`
)

// installedTaps is the installed profile's filter on outputs 2 and 3: flat at gain, lobe at tap 240 as ours.
func installedTaps(gain float32) []float32 {
	h := make([]float32, 4096)
	h[240] = gain
	return h
}

type auditionRig struct {
	*harness
	spk    *speakers
	record string // the pending-restore file
}

func startAuditionRig(t *testing.T, fu *fakeUnit, tune func(*gateway.Config)) *auditionRig {
	t.Helper()
	dir := t.TempDir()
	storeFixtureMeasurements(t, dir)
	if fu == nil {
		fu = newFakeUnit(t)
	}
	fu.mu.Lock()
	fu.current = installedFile
	if fu.profileDocs == nil {
		doc, err := correct.Profile(map[int][]float32{2: installedTaps(0.5), 3: installedTaps(0.5)}, 48000)
		if err != nil {
			t.Fatal(err)
		}
		fu.profileDocs = map[string]map[string]any{auditionProfile: doc}
	}
	fu.mu.Unlock()
	spk := &speakers{devices: []streamer.Device{{Name: "DEQX USB", ID: "uid-deqx", Index: 1, Rate: 48000}}}
	rec := filepath.Join(t.TempDir(), "audition.json")
	cfg := gateway.Config{DataDir: dir, CalDir: t.TempDir(), PrefsPath: filepath.Join(t.TempDir(), "prefs.json"), AuditionPath: rec,
		AuditionStreamGrace: 300 * time.Millisecond, AuditionWatch: 20 * time.Millisecond}
	cfg.Streamer.Wired = spk
	if tune != nil {
		tune(&cfg)
	}
	h := startWith(t, fu, cfg)
	h.waitFor(func(s gateway.Snapshot) bool { return s.Profile == auditionProfile })
	if code, out := h.do("POST", "/api/streamer/output", `{"output":"wired","device":"DEQX USB"}`); code != 200 {
		t.Fatalf("output: %d %v", code, out)
	}
	if code, out := h.do("POST", "/api/source", `{"source":"usb"}`); code != 200 {
		t.Fatalf("source: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Source == unit.USB })
	return &auditionRig{harness: h, spk: spk, record: rec}
}

// play starts a network player's session on the hub: a steady 1 kHz sine at amp, until stop.
func (r *auditionRig) play(amp float64) (stop func()) {
	r.t.Helper()
	s, err := r.gw.Sink().Open("upnp", "Phone", streamer.Controls{})
	if err != nil {
		r.t.Fatal(err)
	}
	w, err := s.Begin(streamer.Format{Rate: 48000, Channels: 2, Bits: 24}, streamer.Meta{Title: "Sine"})
	if err != nil {
		r.t.Fatal(err)
	}
	quit := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 8*4800)
		for n := 0; ; n++ {
			for i := 0; i < 4800; i++ {
				v := uint32(int32(amp * math.Sin(2*math.Pi*1000*float64(n*4800+i)/48000) * (1<<31 - 1)))
				binary.LittleEndian.PutUint32(buf[8*i:], v)
				binary.LittleEndian.PutUint32(buf[8*i+4:], v)
			}
			select {
			case <-quit:
				return
			default:
			}
			if _, err := w.Write(buf); err != nil {
				return
			}
		}
	}()
	soon(r.t, "music reaches the speakers", func() bool { return r.spk.frames() > 4800 })
	var once sync.Once
	return func() {
		once.Do(func() {
			close(quit)
			s.Flush()
			_ = s.Close()
			<-done
		})
	}
}

// level is the peak the speakers played over the last 100 ms they hold.
func (r *auditionRig) level() float64 {
	r.spk.mu.Lock()
	defer r.spk.mu.Unlock()
	n := len(r.spk.l)
	p := 0.0
	for i := max(0, n-4800); i < n; i++ {
		p = math.Max(p, math.Abs(r.spk.l[i]))
	}
	return p
}

func (r *auditionRig) current() string {
	r.unit.mu.Lock()
	defer r.unit.mu.Unlock()
	return r.unit.current
}

func (r *auditionRig) audition() map[string]any {
	r.t.Helper()
	code, out := r.do("GET", "/api/audition", "")
	if code != 200 {
		r.t.Fatalf("GET /api/audition: %d %v", code, out)
	}
	return out
}

func (r *auditionRig) start() map[string]any {
	r.t.Helper()
	code, out := r.do("POST", "/api/audition", auditionBody)
	if code != 200 {
		r.t.Fatalf("start: %d %v", code, out)
	}
	return out
}

func (r *auditionRig) waitEnded(why string) map[string]any {
	r.t.Helper()
	var st map[string]any
	soon(r.t, "the audition ends: "+why, func() bool {
		st = r.audition()
		_, err := os.Stat(r.record)
		return st["state"] == "off" && r.current() == installedFile && os.IsNotExist(err)
	})
	if r.processed() {
		r.t.Fatal("the hub still processes after the audition ended")
	}
	if reason, _ := dig(st, "last", "reason").(string); !strings.Contains(reason, why) {
		r.t.Fatalf("ended because %q, want it to say %q", reason, why)
	}
	return st
}

func TestAuditionOnlyWorksOnMusicTheGatewayStreams(t *testing.T) {
	r := startAuditionRig(t, nil, nil)
	code, out := r.do("POST", "/api/audition", auditionBody)
	if code != 409 || !strings.Contains(out["error"].(string), "nothing is playing") {
		t.Fatalf("with nothing playing: %d %v", code, out)
	}
	if st := r.audition(); dig(st, "ready", "ok") != false || !strings.Contains(dig(st, "ready", "why").(string), "nothing is playing") {
		t.Fatalf("ready %v", st["ready"])
	}
	stop := r.play(0.5)
	defer stop()
	if st := r.audition(); dig(st, "ready", "ok") != true {
		t.Fatalf("ready with music playing: %v", st["ready"])
	}
	r.do("POST", "/api/source", `{"source":"optical1"}`)
	r.waitFor(func(s gateway.Snapshot) bool { return s.Source == unit.Optical1 })
	code, out = r.do("POST", "/api/audition", auditionBody)
	if code != 409 || !strings.Contains(out["error"].(string), "not on USB") {
		t.Fatalf("with the DEQX on another input: %d %v", code, out)
	}
	if n := len(r.unit.calls("FilterManager.switchToFilter")); n != 0 {
		t.Fatalf("a refused audition switched the unit %d times", n)
	}
}

// TestAuditionABAgainstTheInstalledFilterWithoutWritingIt: the unit goes to the bypass and back, nothing is
// imported, the hub convolves meanwhile (not bit-perfect), and every branch is level-matched under 0 dB net.
func TestAuditionABAgainstTheInstalledFilterWithoutWritingIt(t *testing.T) {
	r := startAuditionRig(t, nil, nil)
	stop := r.play(0.5)
	defer stop()
	before := r.level()
	st := r.start()
	if st["state"] != "running" || st["playing"] != "installed" || st["profile"] != auditionProfile || dig(st, "outputs", "left") != 2.0 || dig(st, "outputs", "right") != 3.0 {
		t.Fatalf("started: %v", st)
	}
	if r.current() != bypassFile {
		t.Fatalf("the unit plays %q, want the bypass", r.current())
	}
	gain := st["gainDb"].(float64)
	inst, cand := dig(st, "peaks", "installedDb").(float64), dig(st, "peaks", "candidateDb").(float64)
	if want := -math.Max(0, math.Max(inst, cand)); math.Abs(gain-want) > 1e-9 || gain > 0 {
		t.Fatalf("gain %.2f dB with peaks %.2f / %.2f: want %.2f (both attenuated alike, never above 0 dB net)", gain, inst, cand, want)
	}
	if math.Abs(inst-(-6.02)) > 0.1 {
		t.Fatalf("installed peak %.2f dB, want the installed filter's -6 dB", inst)
	}
	// Installed through the gateway: the installed filter's -6 dB (and the shared attenuation) on the music.
	soon(t, "the installed filter is heard", func() bool {
		return math.Abs(20*math.Log10(r.level()/before)-(-6.02+gain)) < 0.3
	})
	if got := dig(r.streamerState(), "output", "bitPerfect"); got != false {
		t.Fatalf("bitPerfect %v while the gateway convolves", got)
	}
	if code, out := r.do("POST", "/api/audition/select", `{"play":"candidate"}`); code != 200 || out["playing"] != "candidate" {
		t.Fatalf("select candidate: %d %v", code, out)
	}
	if code, _ := r.do("POST", "/api/audition/select", `{"play":"louder"}`); code != 400 {
		t.Fatalf("a bad branch: %d", code)
	}
	time.Sleep(200 * time.Millisecond)
	if r.current() != bypassFile {
		t.Fatal("switching A/B touched the unit")
	}
	if len(r.unit.imported) != 0 {
		t.Fatal("the candidate was written to the unit")
	}
	if p := r.spk.peak(); p > 0.5*1.001 {
		t.Fatalf("the speakers got %.4f from a 0.5 sine: louder than the music", p)
	}
	if code, out := r.do("POST", "/api/audition/stop", `{}`); code != 200 || out["state"] != "off" {
		t.Fatalf("stop: %d %v", code, out)
	}
	r.waitEnded("stopped")
	if n := len(r.unit.calls("FilterManager.switchToFilter")); n != 2 {
		t.Fatalf("%d profile switches, want 2 (bypass on, bypass off)", n)
	}
	if r.gw.Snapshot().Audition != nil {
		t.Fatal("the snapshot still shows the audition")
	}
}

// The room engine is auditioned as it would be installed: the candidate is the stacked product (the seat was measured
// through "listening room", so its filter times the room filter), exactly what install then writes. The predicted
// curves are the room design's: the seat as measured, its target, the candidate, and the seat with what plays now.
func TestAuditionOfTheRoomCorrectionPlaysWhatInstallWrites(t *testing.T) {
	b, err := os.ReadFile("../../fixtures/room-impulse-2026-11-08.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct{ Left, Right []float64 }
	if err := json.Unmarshal(b, &fx); err != nil {
		t.Fatal(err)
	}
	r := startAuditionRig(t, nil, func(c *gateway.Config) {
		at := time.Date(2026, 11, 8, 20, 0, 0, 0, time.UTC)
		for id, s := range map[string]struct {
			ch int
			h  []float64
		}{"seat-left": {-1, fx.Left}, "seat-right": {-2, fx.Right}} {
			putMeasurement(t, c.DataDir, id, s.ch, at, s.h, &gateway.MeasureContext{Purpose: "design", Subject: "seat", Profile: auditionProfile,
				EQSet: "off", Chain: gateway.ChainProfile, EQ: gateway.EQApplied})
		}
	})
	stop := r.play(0.5)
	defer stop()
	const body = `{"engine":"room","left":"seat-left","right":"seat-right"}`
	code, st := r.do("POST", "/api/audition", body)
	if code != 200 {
		t.Fatalf("start: %d %v", code, st)
	}
	candPeak := dig(st, "peaks", "candidateDb").(float64)
	sides, _ := st["sides"].([]any)
	if len(sides) != 2 {
		t.Fatalf("sides %v", st["sides"])
	}
	left := sides[0].(map[string]any)
	for _, k := range []string{"measured", "target", "candidate", "installed"} {
		if pts, _ := left[k].([]any); len(pts) < 100 {
			t.Fatalf("%s has %d points", k, len(pts))
		}
	}
	// The seat was measured through what plays now, so with it the seat is as measured.
	m, inst := left["measured"].([]any), left["installed"].([]any)
	for i := 0; i < len(m); i += 37 {
		if d := dig(inst[i], "db").(float64) - dig(m[i], "db").(float64); math.Abs(d) > 0.05 {
			t.Fatalf("installed %.2f dB from measured at %.0f Hz, want 0: the seat was measured through it", d, dig(m[i], "hz"))
		}
	}
	if code, out := r.do("POST", "/api/audition/stop", `{}`); code != 200 {
		t.Fatalf("stop: %d %v", code, out)
	}
	r.waitEnded("stopped")

	// Install the same design: the filter written has the peak the audition's candidate had, and it is the product
	// (the installed -6 dB is in it), not the room filter alone.
	if code, out := r.do("POST", "/api/correct/install", `{"engine":"room","left":"seat-left","right":"seat-right","name":"listening room with room"}`); code != 200 {
		t.Fatalf("install: %d %v", code, out)
	}
	var doc struct {
		Fir struct {
			Wav      string  `json:"wav"`
			MaxCoeff float64 `json:"maxCoeff"`
		} `json:"fir"`
	}
	if err := json.Unmarshal([]byte(r.unit.imported[len(r.unit.imported)-1]), &doc); err != nil {
		t.Fatal(err)
	}
	raw, _ := base64.StdEncoding.DecodeString(doc.Fir.Wav)
	written, err := fir.ParseScaled(raw, doc.Fir.MaxCoeff)
	if err != nil {
		t.Fatal(err)
	}
	f64s := func(v []float32) []float64 {
		out := make([]float64, len(v))
		for i, x := range v {
			out[i] = float64(x)
		}
		return out
	}
	wrote := math.Max(audition.PeakDB(f64s(written.Channels[2]), 48000, nil), audition.PeakDB(f64s(written.Channels[3]), 48000, nil))
	if math.Abs(wrote-candPeak) > 1e-6 {
		t.Fatalf("auditioned a candidate peaking at %.4f dB, installed one peaking at %.4f", candPeak, wrote)
	}
	if g := written.MagnitudeDB(2, 2000); math.Abs(g-(-6.02)) > 0.3 {
		t.Fatalf("written filter at 2 kHz %.2f dB: want the installed -6 dB, the room filter being flat there", g)
	}
}

func TestAuditionShowsThePredictedResponse(t *testing.T) {
	r := startAuditionRig(t, nil, nil)
	stop := r.play(0.5)
	defer stop()
	st := r.start()
	defer r.do("POST", "/api/audition/stop", `{}`)
	sides, _ := st["sides"].([]any)
	if len(sides) != 2 {
		t.Fatalf("sides %v", st["sides"])
	}
	left := sides[0].(map[string]any)
	if left["side"] != "L" || left["measurement"] != "fix-left" || left["output"] != 2.0 {
		t.Fatalf("left %v", left)
	}
	for _, k := range []string{"measured", "target", "candidate", "installed"} {
		if pts, _ := left[k].([]any); len(pts) < 50 {
			t.Fatalf("%s has %d points", k, len(pts))
		}
	}
	// The installed filter is flat at -6 dB: measured through it is the measurement 6 dB down.
	m, inst := left["measured"].([]any), left["installed"].([]any)
	for i := 0; i < len(m); i += 37 {
		d := dig(inst[i], "db").(float64) - dig(m[i], "db").(float64)
		if math.Abs(d+6.02) > 0.2 {
			t.Fatalf("installed %.2f dB from measured at %.0f Hz, want -6", d, dig(m[i], "hz"))
		}
	}
	// The target is flat at the design's level within the corrected band.
	for _, p := range left["target"].([]any) {
		if dig(p, "db") != 0.0 || dig(p, "hz").(float64) < left["lowHz"].(float64)*0.99 {
			t.Fatalf("target point %v", p)
		}
	}
}

func TestAuditionEndsWhenTheStreamStops(t *testing.T) {
	r := startAuditionRig(t, nil, nil)
	stop := r.play(0.5)
	r.start()
	stop()
	r.waitEnded("music stopped")
}

func TestAuditionEndsWhenNobodyKeepsItOpen(t *testing.T) {
	r := startAuditionRig(t, nil, func(c *gateway.Config) { c.AuditionLease = 400 * time.Millisecond })
	stop := r.play(0.5)
	defer stop()
	r.start()
	for i := 0; i < 6; i++ { // a page that keeps it open: 600 ms, past the lease
		time.Sleep(100 * time.Millisecond)
		if code, _ := r.do("POST", "/api/audition/keepalive", `{}`); code != 200 {
			t.Fatalf("keepalive: %d", code)
		}
	}
	if st := r.audition(); st["state"] != "running" {
		t.Fatalf("ended while kept alive: %v", st)
	}
	r.waitEnded("kept the audition open")
}

func TestAuditionEndsWhenTheInputChanges(t *testing.T) {
	r := startAuditionRig(t, nil, nil)
	stop := r.play(0.5)
	defer stop()
	r.start()
	r.do("POST", "/api/source", `{"source":"optical1"}`)
	r.waitEnded("Optical")
}

func TestAuditionEndsWhenTheProfileChangesElsewhereAndLeavesItAlone(t *testing.T) {
	r := startAuditionRig(t, nil, nil)
	stop := r.play(0.5)
	defer stop()
	r.start()
	if code, out := r.do("POST", "/api/profile", `{"name":"tweeter_protected_allpass"}`); code != 409 || !strings.Contains(out["error"].(string), "audition") {
		t.Fatalf("a profile switch through the gateway during the audition: %d %v", code, out)
	}
	if code, _ := r.do("PUT", "/api/peq", `{"bands":[]}`); code != 409 {
		t.Fatalf("an EQ write during the audition: %d", code)
	}
	// The vendor app (or the remote) switches profile under it: the audition ends and does not switch back.
	r.unit.switchToFilter([]json.RawMessage{json.RawMessage(`"tweeter_protected_allpass.wav"`)})
	soon(t, "the audition ends", func() bool { return r.audition()["state"] == "off" })
	time.Sleep(100 * time.Millisecond)
	if r.current() != "tweeter_protected_allpass.wav" {
		t.Fatalf("the unit plays %q: the audition undid someone else's choice", r.current())
	}
	if r.processed() {
		t.Fatal("the hub still processes")
	}
}

func TestAuditionPutsTheUnitBackWhenTheGatewayStops(t *testing.T) {
	r := startAuditionRig(t, nil, nil)
	stop := r.play(0.5)
	defer stop()
	r.start()
	r.stop()
	if r.current() != installedFile {
		t.Fatalf("the gateway stopped with the unit on %q", r.current())
	}
	if _, err := os.Stat(r.record); !os.IsNotExist(err) {
		t.Fatalf("the pending restore outlived the restore: %v", err)
	}
}

// TestAuditionPutsTheUnitBackAfterTheConnectionDrops: with the unit out of reach the audition ends at once (the
// music is no longer known to be matched to the unit) and the bypass is put back when the gateway reaches it again.
func TestAuditionPutsTheUnitBackAfterTheConnectionDrops(t *testing.T) {
	r := startAuditionRig(t, nil, nil)
	stop := r.play(0.5)
	defer stop()
	r.start()
	r.unit.srv.DropClients()
	r.waitEnded("connection")
}

// TestAPendingRestoreFromACrashIsPutBackOnConnect: a gateway that died mid-audition left the record and the unit in
// bypass; the next one puts the unit back as soon as it connects.
func TestAPendingRestoreFromACrashIsPutBackOnConnect(t *testing.T) {
	rec := filepath.Join(t.TempDir(), "audition.json")
	if err := os.WriteFile(rec, []byte(`{"profile":"listening room","startedAt":"2026-12-03T10:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fu := newFakeUnit(t)
	fu.current = bypassFile
	h := startWith(t, fu, gateway.Config{AuditionPath: rec})
	soon(t, "the bypass is put back", func() bool {
		fu.mu.Lock()
		defer fu.mu.Unlock()
		return fu.current == installedFile
	})
	soon(t, "the record goes", func() bool { _, err := os.Stat(rec); return os.IsNotExist(err) })
	_ = h
}

// TestAPendingRestoreLeavesAnotherChoiceAlone: if the unit plays something else by then, someone chose it.
func TestAPendingRestoreLeavesAnotherChoiceAlone(t *testing.T) {
	rec := filepath.Join(t.TempDir(), "audition.json")
	_ = os.WriteFile(rec, []byte(`{"profile":"listening room","startedAt":"2026-12-03T10:00:00Z"}`), 0o600)
	fu := newFakeUnit(t)
	startWith(t, fu, gateway.Config{AuditionPath: rec})
	soon(t, "the record goes", func() bool { _, err := os.Stat(rec); return os.IsNotExist(err) })
	if n := len(fu.calls("FilterManager.switchToFilter")); n != 0 {
		t.Fatalf("%d switches for a profile nobody is auditioning", n)
	}
}

// TestAuditionRefusesWhatTheBypassWouldNotStandInFor: the bypass must change only the outputs the gateway then
// filters, and those to a plain pass-through; anything else (a band-limited output whose bypass keeps its filter, a
// correction on another output that the bypass removes) is refused before the unit is touched.
func TestAuditionRefusesWhatTheBypassWouldNotStandInFor(t *testing.T) {
	for name, outs := range map[string]map[int][]float32{
		"a corrected output the candidate does not cover": {0: installedTaps(0.5), 2: installedTaps(0.5), 3: installedTaps(0.5)},
	} {
		t.Run(name, func(t *testing.T) {
			fu := newFakeUnit(t)
			doc, err := correct.Profile(outs, 48000)
			if err != nil {
				t.Fatal(err)
			}
			fu.profileDocs = map[string]map[string]any{auditionProfile: doc}
			r := startAuditionRig(t, fu, nil)
			stop := r.play(0.5)
			defer stop()
			code, out := r.do("POST", "/api/audition", auditionBody)
			if code != 409 || !strings.Contains(out["error"].(string), "output 0") {
				t.Fatalf("%d %v", code, out)
			}
			if n := len(r.unit.calls("FilterManager.switchToFilter")); n != 0 {
				t.Fatalf("the unit was switched %d times for a refused audition", n)
			}
		})
	}
}

// TestAuditionCarriesTheProfilesRoomEQ: the unit keeps EQ per profile variant, and the bypass's own is usually none;
// then the gateway runs the installed profile's bands itself, on both branches, so A and B both have the room EQ.
// A bypass with bands of its own is refused and switched back.
func TestAuditionCarriesTheProfilesRoomEQ(t *testing.T) {
	fu := newFakeUnit(t)
	fu.perVariantPEQ = true
	fu.peq = []any{map[string]any{"type": "BPF", "Fc": 1000.0, "dB": -6.0, "Q": 1.0, "id": 0}}
	r := startAuditionRig(t, fu, nil)
	stop := r.play(0.5)
	defer stop()
	st := r.start()
	if st["eq"] != "gateway" || st["eqBands"] != 1.0 {
		t.Fatalf("eq %v (%v bands): the gateway must run the profile's room EQ", st["eq"], st["eqBands"])
	}
	r.do("POST", "/api/audition/stop", `{}`)
	r.waitEnded("stopped")

	// Now the bypass has bands of its own.
	fu.mu.Lock()
	fu.peqBy[bypassFile] = []any{map[string]any{"type": "BPF", "Fc": 60.0, "dB": -3.0, "Q": 4.0, "id": 0}}
	fu.mu.Unlock()
	code, out := r.do("POST", "/api/audition", auditionBody)
	if code != 409 || !strings.Contains(out["error"].(string), "own EQ") {
		t.Fatalf("a bypass with its own EQ: %d %v", code, out)
	}
	soon(t, "switched back", func() bool { return r.current() == installedFile })
	if r.processed() {
		t.Fatal("the hub processes after a refused start")
	}
}

// processed is whether the hub runs the audition's processor (GET /api/streamer's output.processed).
func (r *auditionRig) processed() bool {
	r.t.Helper()
	return dig(r.streamerState(), "output", "processed") == true
}

func (r *auditionRig) streamerState() map[string]any {
	r.t.Helper()
	_, out := r.do("GET", "/api/streamer", "")
	return out
}
