package gateway_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/fim/odx/internal/capture"
	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/streamer"
	"github.com/fim/odx/internal/unit"
)

// speakers is a fake CoreAudio backend: devices that take PCM at the audio's own pace (as a real device does) and
// keep what they were sent, with the time its first frame plays.
type speakers struct {
	clock   *musicClock // the time they play in; nil is the wall clock
	mu      sync.Mutex
	devices []streamer.Device
	opened  []string
	rate    int
	start   time.Time // when frame 0 of the current stream plays
	l, r    []float64
}

type speakerStream struct {
	s      *speakers
	closed bool
}

func (s *speakers) Devices(context.Context) ([]streamer.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]streamer.Device(nil), s.devices...), nil
}

func (s *speakers) Open(d streamer.Device, f streamer.Format) (io.WriteCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opened = append(s.opened, d.Name)
	s.rate, s.start, s.l, s.r = f.Rate, time.Time{}, nil, nil
	return &speakerStream{s: s}, nil
}

// speakerBuffer is how far ahead of its clock the fake device takes audio.
const speakerBuffer = 150 * time.Millisecond

func (w *speakerStream) Write(p []byte) (int, error) {
	s := w.s
	s.mu.Lock()
	if w.closed {
		s.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if s.start.IsZero() {
		s.start = s.clock.Now().Add(speakerBuffer)
	}
	for i := 0; i+8 <= len(p); i += 8 {
		s.l = append(s.l, float64(int32(binary.LittleEndian.Uint32(p[i:])))/(1<<31))
		s.r = append(s.r, float64(int32(binary.LittleEndian.Uint32(p[i+4:])))/(1<<31))
	}
	ends := s.start.Add(time.Duration(float64(len(s.l)) / float64(s.rate) * float64(time.Second)))
	s.mu.Unlock()
	if s.clock == nil {
		if wait := time.Until(ends) - speakerBuffer; wait > 0 {
			time.Sleep(wait)
		}
		return len(p), nil
	}
	for s.clock.Now().Before(ends.Add(-speakerBuffer)) { // a paced clock may stop and go: look again soon
		time.Sleep(5 * time.Millisecond)
	}
	return len(p), nil
}

func (w *speakerStream) Close() error {
	w.s.mu.Lock()
	w.closed = true
	w.s.mu.Unlock()
	return nil
}

// heard is what the speakers play at time t: the frame, and whether anything does.
func (s *speakers) heard(t time.Time) (l, r float64, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.start.IsZero() {
		return 0, 0, false
	}
	k := int(math.Round(t.Sub(s.start).Seconds() * float64(s.rate)))
	if k < 0 || k >= len(s.l) {
		return 0, 0, false
	}
	return s.l[k], s.r[k], true
}

func (s *speakers) frames() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.l)
}

func (s *speakers) peak() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var p float64
	for i := range s.l {
		p = math.Max(p, math.Max(math.Abs(s.l[i]), math.Abs(s.r[i])))
	}
	return p
}

type streamerRig struct {
	*harness
	spk   *speakers
	prefs string
}

func startStreamer(t *testing.T, tune func(*gateway.Config)) *streamerRig {
	t.Helper()
	return startStreamerOn(t, nil, tune)
}

// startStreamerOn is startStreamer with the speakers, the hub's reference and the gateway's music in clock's time,
// held back to what the live engine keeps up with (musicClock); a nil clock is the wall clock.
func startStreamerOn(t *testing.T, clock *musicClock, tune func(*gateway.Config)) *streamerRig {
	t.Helper()
	spk := &speakers{clock: clock, devices: []streamer.Device{{Name: "Mac mini Speakers", ID: "BuiltInSpeakerDevice", Index: 0, Rate: 48000}, {Name: "DEQX USB", ID: "uid-deqx", Index: 1, Rate: 48000}}}
	cfg := gateway.Config{PrefsPath: filepath.Join(t.TempDir(), "prefs.json"), DataDir: t.TempDir(), CalDir: t.TempDir()}
	cfg.Streamer.Wired = spk
	cfg.Streamer.Restart = 50 * time.Millisecond
	cfg.Streamer.WirelessOut = true // the tests exercise it; installed, it is off until proven (see the test of that)
	cfg.MusicClock = clock.fn()
	if tune != nil {
		tune(&cfg)
	}
	h := startWith(t, newFakeUnit(t), cfg)
	paceLive(clock, h.gw)
	return &streamerRig{harness: h, spk: spk, prefs: cfg.PrefsPath}
}

// state is GET /api/streamer.
func (r *streamerRig) state() map[string]any {
	r.t.Helper()
	code, out := r.do("GET", "/api/streamer", "")
	if code != 200 {
		r.t.Fatalf("GET /api/streamer: %d %v", code, out)
	}
	return out
}

// holdEnds waits until the wireless output's hold on Master has ended. Only then is Master compared with what was
// held: while the hold runs, the unit reads half a dB lower between a nudge's two writes, and how long the hold
// runs depends on when the DEQX's streamer connected, which no sleep knows. The bound is a hang guard.
func (r *streamerRig) holdEnds() {
	r.t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); r.gw.WaitStreamerHold() }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		r.t.Fatalf("the hold on Master never ended; Master writes %v", r.unit.writes())
	}
}

func dig(v any, path ...string) any {
	for _, k := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

func soon(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTheStreamerStartsWithNoOutputAndNoFrontEnds(t *testing.T) {
	r := startStreamer(t, nil)
	st := r.state()
	if st["enabled"] != false || len(st["frontends"].([]any)) != 0 || st["session"] != nil {
		t.Fatalf("state %v", st)
	}
	if dig(st, "output", "selected") != "" || dig(st, "output", "wired", "available") != false || dig(st, "output", "wired", "device") != "" {
		t.Fatalf("an output was chosen for the listener: %v", st["output"])
	}
	if devs := dig(st, "output", "wired", "devices").([]any); len(devs) != 2 || dig(devs[1], "name") != "DEQX USB" || dig(devs[1], "id") != "uid-deqx" {
		t.Fatalf("devices %v", dig(st, "output", "wired", "devices"))
	}
	if dig(st, "volume", "mode") != "fixed" || dig(st, "output", "bitPerfect") != false {
		t.Fatalf("volume %v, bitPerfect %v", st["volume"], dig(st, "output", "bitPerfect"))
	}
	if dig(st, "deqxInput", "wanted") != "" || dig(st, "deqxInput", "matches") != false || dig(st, "deqxInput", "current") != string(r.gw.Snapshot().Source) {
		t.Fatalf("deqxInput %v", st["deqxInput"])
	}
	if r.gw.Snapshot().Streamer != nil {
		t.Fatal("the snapshot shows a session")
	}
}

func TestChoosingTheWiredOutputNeedsADeviceAndIsRemembered(t *testing.T) {
	r := startStreamer(t, nil)
	if code, out := r.do("POST", "/api/streamer/output", `{"output":"wired"}`); code != 400 {
		t.Fatalf("wired with no device: %d %v", code, out)
	}
	if code, out := r.do("POST", "/api/streamer/output", `{"output":"wired","device":"Nonesuch"}`); code != 422 {
		t.Fatalf("an absent device: %d %v", code, out)
	}
	if code, out := r.do("POST", "/api/streamer/output", `{"output":"loud"}`); code != 400 {
		t.Fatalf("an unknown output: %d %v", code, out)
	}
	code, out := r.do("POST", "/api/streamer/output", `{"output":"wired","device":"deqx usb"}`)
	if code != 200 || dig(out, "output", "selected") != "wired" || dig(out, "output", "wired", "device") != "DEQX USB" || dig(out, "output", "wired", "available") != true {
		t.Fatalf("choose: %d %v", code, out)
	}
	if dig(out, "deqxInput", "wanted") != string(unit.USB) {
		t.Fatalf("deqxInput %v", out["deqxInput"])
	}
	if code, _ := r.do("POST", "/api/streamer/volume-mode", `{"mode":"down"}`); code != 200 {
		t.Fatalf("volume mode: %d", code)
	}
	if code, _ := r.do("POST", "/api/streamer/volume-mode", `{"mode":"up"}`); code != 400 {
		t.Fatalf("a bad volume mode: %d", code)
	}
	// A restart: the same choices.
	r.stop()
	r2 := startStreamer(t, func(c *gateway.Config) { c.PrefsPath = r.prefs; c.VolumioURL = newFakeVolumio(t).srv.URL }) // the wireless output needs the DEQX's streamer
	st := r2.state()
	if dig(st, "output", "selected") != "wired" || dig(st, "output", "wired", "device") != "DEQX USB" || dig(st, "volume", "mode") != "down" {
		t.Fatalf("after a restart: %v %v", st["output"], st["volume"])
	}
	// Back to the wireless output: the device stays remembered for next time, and wired alone selects it again.
	if code, out := r2.do("POST", "/api/streamer/output", `{"output":"wireless"}`); code != 200 || dig(out, "deqxInput", "wanted") != string(unit.Streaming) {
		t.Fatalf("wireless: %d %v", code, out)
	}
	if code, out := r2.do("POST", "/api/streamer/output", `{"output":"wired"}`); code != 200 || dig(out, "output", "wired", "device") != "DEQX USB" {
		t.Fatalf("wired again: %d %v", code, out)
	}
}

func TestTheTestSignalPlaysQuietlyThroughTheChosenOutput(t *testing.T) {
	r := startStreamer(t, nil)
	if code, out := r.do("POST", "/api/streamer/output", `{"output":"wired","device":"DEQX USB"}`); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	for _, bad := range []string{`{"signal":"square"}`, `{"signal":"pink","seconds":0.2}`, `{"signal":"pink","seconds":600}`, `{"signal":"pink","levelDb":0}`} {
		if code, _ := r.do("POST", "/api/streamer/test", bad); code != 400 {
			t.Errorf("%s: %d", bad, code)
		}
	}
	code, out := r.do("POST", "/api/streamer/test", `{"signal":"pink","seconds":1}`)
	if code != 200 || dig(out, "test", "levelDbfs") != float64(-30) || dig(out, "output", "selected") != "wired" || out["name"] != "odx" {
		t.Fatalf("test: %d %v", code, out)
	}
	soon(t, "the session shows", func() bool { return r.state()["session"] != nil })
	st := r.state()
	if dig(st, "session", "source") != "test" || dig(st, "session", "format", "rate") != float64(48000) || !strings.Contains(dig(st, "session", "meta", "title").(string), "Pink noise") {
		t.Fatalf("session %v", st["session"])
	}
	if c := dig(st, "session", "controls").([]any); len(c) != 1 || c[0] != "stop" {
		t.Fatalf("controls %v", c)
	}
	// The source offers no pause: 409, as the API says.
	if code, out := r.do("POST", "/api/streamer/control", `{"action":"pause"}`); code != 409 {
		t.Fatalf("pause: %d %v", code, out)
	}
	if code, _ := r.do("POST", "/api/streamer/control", `{"action":"explode"}`); code != 400 {
		t.Fatalf("an unknown action: %d", code)
	}
	if code, _ := r.do("POST", "/api/streamer/control", `{"action":"seek"}`); code != 400 {
		t.Fatalf("seek without a position: %d", code)
	}
	r.waitFor(func(s gateway.Snapshot) bool {
		return s.Streamer != nil && s.Streamer.Source == "test" && s.Streamer.State == "playing"
	})
	soon(t, "it reaches the device", func() bool { return r.spk.frames() >= 40000 })
	soon(t, "bit-perfect is reported at the device's own rate", func() bool {
		st := r.state()
		return dig(st, "output", "bitPerfect") == true && dig(st, "session", "bitPerfect") == true
	})
	r.waitForLong(func(s gateway.Snapshot) bool { return s.Streamer == nil }, 5*time.Second)
	if n := r.spk.frames(); n != 48000 {
		t.Fatalf("%d frames reached the device, want 48000", n)
	}
	if r.spk.opened[0] != "DEQX USB" {
		t.Fatalf("played to %v", r.spk.opened)
	}
	// −30 dBFS RMS pink noise peaks around −16 dBFS: nowhere near full scale.
	if p := r.spk.peak(); p < 0.02 || p > 0.25 {
		t.Fatalf("peak %.3f of full scale", p)
	}
	if code, out := r.do("POST", "/api/streamer/control", `{"action":"stop"}`); code != 409 {
		t.Fatalf("stop with nothing playing: %d %v", code, out)
	}
}

func TestStopEndsTheTestSignal(t *testing.T) {
	r := startStreamer(t, nil)
	r.do("POST", "/api/streamer/output", `{"output":"wired","device":"DEQX USB"}`)
	if code, out := r.do("POST", "/api/streamer/test", `{"signal":"sine","seconds":30}`); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	r.waitFor(func(s gateway.Snapshot) bool { return s.Streamer != nil })
	rev := r.gw.Snapshot().StreamerRev
	if code, out := r.do("POST", "/api/streamer/control", `{"action":"stop"}`); code != 200 || out["output"] == nil {
		t.Fatalf("stop: %d %v (a streamer write answers with the full state)", code, out)
	}
	// A change to the output is counted in the snapshot, so pages read the state again.
	r.do("POST", "/api/streamer/output", `{"output":""}`)
	if got := r.gw.Snapshot().StreamerRev; got <= rev {
		t.Fatalf("streamerRev %d → %d after the output changed", rev, got)
	}
	r.waitFor(func(s gateway.Snapshot) bool { return s.Streamer == nil })
}

// fakeFrontend is a protocol front end as the gateway sees one.
type fakeFrontend struct {
	id      string
	mu      sync.Mutex
	runs    int
	running bool
	fail    error // the next run ends with it
}

func (f *fakeFrontend) ID() string   { return f.id }
func (f *fakeFrontend) Name() string { return "Fake (" + f.id + ")" }
func (f *fakeFrontend) Status() streamer.Status {
	return streamer.Status{State: "ready", Detail: "Visible as “odx”"}
}

func (f *fakeFrontend) Run(ctx context.Context) error {
	f.mu.Lock()
	f.runs++
	fail := f.fail
	f.fail = nil
	f.running = fail == nil
	f.mu.Unlock()
	if fail != nil {
		return fail
	}
	<-ctx.Done()
	f.mu.Lock()
	f.running = false
	f.mu.Unlock()
	return nil
}

func (f *fakeFrontend) state() (runs int, running bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runs, f.running
}

func TestFrontEndsRunWhenAllowedAndNotSwitchedOff(t *testing.T) {
	r := startStreamer(t, func(c *gateway.Config) { c.Streamer.Frontends = []string{"slimproto", "upnp"} })
	slim, upnp, air := &fakeFrontend{id: "slimproto"}, &fakeFrontend{id: "upnp", fail: errors.New("port 1900 in use")}, &fakeFrontend{id: "airplay"}
	for _, f := range []*fakeFrontend{slim, upnp, air} {
		r.gw.RegisterFrontend(f)
	}
	cfg := r.gw.FrontendConfig(context.Background())
	if cfg.Sink == nil || cfg.Dec == nil || cfg.Name != "odx" || cfg.Logf == nil {
		t.Fatalf("front end config %+v", cfg)
	}
	soon(t, "slimproto runs", func() bool { _, on := slim.state(); return on })
	// A front end that fails is reported, and started again.
	soon(t, "upnp is restarted after its failure", func() bool { n, on := upnp.state(); return n >= 2 && on })
	if _, on := air.state(); on {
		t.Fatal("airplay runs although the gateway was started without it")
	}
	st := r.state()
	fe := st["frontends"].([]any)
	if st["enabled"] != true || len(fe) != 3 || dig(fe[0], "id") != "slimproto" || dig(fe[0], "on") != true || dig(fe[0], "status", "state") != "ready" ||
		dig(fe[0], "name") != "Fake (slimproto)" || dig(fe[2], "on") != false || dig(fe[2], "status", "state") != "off" {
		t.Fatalf("frontends %v", fe)
	}
	if code, out := r.do("POST", "/api/streamer/frontend", `{"id":"airplay","on":true}`); code != 409 {
		t.Fatalf("switching on a front end the gateway was started without: %d %v", code, out)
	}
	if code, out := r.do("POST", "/api/streamer/frontend", `{"id":"roon","on":true}`); code != 404 {
		t.Fatalf("an unknown front end: %d %v", code, out)
	}
	code, out := r.do("POST", "/api/streamer/frontend", `{"id":"slimproto","on":false}`)
	if code != 200 || dig(out["frontends"].([]any)[0], "on") != false {
		t.Fatalf("off: %d %v", code, out)
	}
	if _, on := slim.state(); on {
		t.Fatal("slimproto still runs after it was switched off")
	}
	// Remembered: a restart leaves it off.
	r.stop()
	r2 := startStreamer(t, func(c *gateway.Config) { c.PrefsPath = r.prefs; c.Streamer.Frontends = []string{"slimproto", "upnp"} })
	slim2 := &fakeFrontend{id: "slimproto"}
	r2.gw.RegisterFrontend(slim2)
	time.Sleep(50 * time.Millisecond)
	if _, on := slim2.state(); on {
		t.Fatal("slimproto runs after a restart although it was switched off")
	}
	if code, _ := r2.do("POST", "/api/streamer/frontend", `{"id":"slimproto","on":true}`); code != 200 {
		t.Fatalf("on: %d", code)
	}
	soon(t, "slimproto runs again", func() bool { _, on := slim2.state(); return on })
	r2.stop()
	if _, on := slim2.state(); on {
		t.Fatal("a front end outlived the gateway")
	}
}

// fakeVolumio is the DEQX's streamer for the wireless output: told to play a URL it fetches it and keeps reading
// (the stream never ends), reports it, and stops when told.
type fakeVolumio struct {
	srv *httptest.Server

	mu       sync.Mutex
	uri      string
	status   string
	plays    []string
	commands []string
	got      []byte
	cancel   context.CancelFunc
	started  time.Time
}

func newFakeVolumio(t *testing.T) *fakeVolumio {
	f := &fakeVolumio{status: "stop"}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/getState":
			f.mu.Lock()
			seek := int64(0)
			if f.status == "play" && len(f.got) > 0 {
				seek = max(time.Since(f.started).Milliseconds(), 0)
			}
			b, _ := json.Marshal(map[string]any{"status": f.status, "uri": f.uri, "seek": seek})
			f.mu.Unlock()
			w.Write(b)
		case r.URL.Path == "/api/v1/replaceAndPlay":
			var body struct{ Item struct{ URI string } }
			_ = json.NewDecoder(r.Body).Decode(&body)
			ctx, cancel := context.WithCancel(context.Background())
			f.mu.Lock()
			if f.cancel != nil {
				f.cancel()
			}
			f.plays, f.uri, f.status, f.cancel, f.started, f.got = append(f.plays, body.Item.URI), body.Item.URI, "play", cancel, time.Now(), nil
			f.mu.Unlock()
			go func() {
				req, _ := http.NewRequestWithContext(ctx, "GET", body.Item.URI, nil)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					return
				}
				defer resp.Body.Close()
				buf := make([]byte, 8192)
				for {
					n, err := resp.Body.Read(buf)
					f.mu.Lock()
					if f.uri == body.Item.URI {
						if len(f.got) == 0 { // it starts playing a moment after the first bytes: its position counts from there
							f.started = time.Now().Add(30 * time.Millisecond)
						}
						f.got = append(f.got, buf[:n]...)
					}
					f.mu.Unlock()
					if err != nil {
						return
					}
				}
			}()
			w.Write([]byte(`{"response":"success"}`))
		case r.URL.Path == "/api/v1/commands/":
			f.mu.Lock()
			cmd := r.URL.Query().Get("cmd")
			f.commands = append(f.commands, cmd)
			if cmd == "stop" {
				f.status = "stop"
				if f.cancel != nil {
					f.cancel()
				}
			}
			f.mu.Unlock()
			w.Write([]byte(`{"response":"ok"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		f.mu.Lock()
		if f.cancel != nil {
			f.cancel()
		}
		f.mu.Unlock()
		f.srv.Close()
	})
	return f
}

func (f *fakeVolumio) snapshot() (plays, commands []string, got []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.plays...), append([]string(nil), f.commands...), bytes.Clone(f.got)
}

func TestTheWirelessOutputHasTheDEQXsStreamerPlayTheLiveStreamAndStopsItAfterwards(t *testing.T) {
	vol := newFakeVolumio(t)
	r := startStreamer(t, func(c *gateway.Config) {
		c.VolumioURL = vol.srv.URL
		c.Streamer.WirelessOut = true
		c.Streamer.Wireless = streamer.WirelessConfig{Lead: 50 * time.Millisecond, Trail: 50 * time.Millisecond, Buffered: 50 * time.Millisecond,
			Poll: 50 * time.Millisecond, Tick: 5 * time.Millisecond}
	})
	code, out := r.do("POST", "/api/streamer/output", `{"output":"wireless"}`)
	want := r.http.URL + "/api/streamer/live.wav" // no ffmpeg in this rig: the WAV stream
	if code != 200 || dig(out, "output", "wireless", "available") != true || dig(out, "output", "wireless", "url") != want || dig(out, "output", "wireless", "playing") != false {
		t.Fatalf("wireless: %d %v", code, out["output"])
	}
	before := r.gw.Snapshot()
	if code, out := r.do("POST", "/api/streamer/test", `{"signal":"sine","seconds":1}`); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	soon(t, "the DEQX's streamer is told to play the live stream", func() bool { p, _, _ := vol.snapshot(); return len(p) == 1 })
	if p, _, _ := vol.snapshot(); p[0] != want {
		t.Fatalf("told to play %q", p[0])
	}
	soon(t, "it is fetching", func() bool { return dig(r.state(), "output", "wireless", "playing") == true })
	soon(t, "the tone arrives", func() bool {
		_, _, got := vol.snapshot()
		return len(got) > 44 && bytes.ContainsFunc(got[44:], func(r rune) bool { return r != 0 })
	})
	soon(t, "its buffering is measured", func() bool { return dig(r.state(), "output", "wireless", "delayMeasured") == true })
	r.waitForLong(func(s gateway.Snapshot) bool { return s.Streamer == nil }, 5*time.Second)
	soon(t, "the streamer is stopped once the tone has played out", func() bool { _, c, _ := vol.snapshot(); return len(c) == 1 && c[0] == "stop" })
	// The hub wrote nothing to the unit: the input and the volume are the listener's.
	after := r.gw.Snapshot()
	if after.Source != before.Source || after.VolumeDB != before.VolumeDB || after.Muted != before.Muted {
		t.Fatalf("the unit changed: %s %.1f → %s %.1f", before.Source, before.VolumeDB, after.Source, after.VolumeDB)
	}
	if st := r.state(); dig(st, "deqxInput", "wanted") != string(unit.Streaming) || dig(st, "deqxInput", "matches") != (before.Source == unit.Streaming) {
		t.Fatalf("deqxInput %v", st["deqxInput"])
	}
}

func TestTheLiveStreamIsServedToAnyClient(t *testing.T) {
	r := startStreamer(t, nil)
	resp, err := http.Get(r.http.URL + "/api/streamer/live.wav")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	hdr := make([]byte, 44+4800)
	if _, err := io.ReadFull(resp.Body, hdr); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "audio/wav" || string(hdr[:4]) != "RIFF" {
		t.Fatalf("HTTP %d %q % x", resp.StatusCode, resp.Header.Get("Content-Type"), hdr[:12])
	}
	// No ffmpeg in this rig: the FLAC stream says so rather than serving nothing.
	if code, _, _ := r.raw("GET", "/api/streamer/live.flac"); code != http.StatusServiceUnavailable {
		t.Fatalf("live.flac without an encoder: %d", code)
	}
}

func TestArtworkIsProxiedForTheSessionPlayingOnly(t *testing.T) {
	png, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==")
	hits := 0
	art := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { // self-signed, as a controller on the LAN
		hits++
		switch r.URL.Path {
		case "/cover.png":
			w.Write(png)
		case "/page.html":
			w.Header().Set("Content-Type", "image/png") // lying about it
			w.Write([]byte("<html><script>alert(1)</script></html>"))
		}
	}))
	defer art.Close()
	// The test's "controller" is on this machine; the guard that refuses that is tested below.
	r := startStreamer(t, func(c *gateway.Config) {
		c.Streamer.ArtDial = func(string, string, syscall.RawConn) error { return nil }
	})
	if code, _, _ := r.raw("GET", "/api/streamer/art"); code != 404 {
		t.Fatalf("art with nothing playing: %d", code)
	}
	s, err := r.gw.Sink().Open("upnp", "Controller", streamer.Controls{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	f := streamer.Format{Rate: 44100, Channels: 2, Bits: 16}
	if _, err := s.Begin(f, streamer.Meta{Title: "Song", Artist: "Band", Album: "LP", ArtURL: art.URL + "/cover.png", Duration: 200 * time.Second}); err != nil {
		t.Fatal(err)
	}
	st := r.state()
	path, _ := dig(st, "session", "meta", "artUrl").(string)
	if !strings.HasPrefix(path, "/api/streamer/art?v=") || dig(st, "session", "meta", "durationMs") != float64(200000) || dig(st, "session", "controller") != "Controller" {
		t.Fatalf("meta %v", dig(st, "session", "meta"))
	}
	code, hdr, body := r.raw("GET", path)
	if code != 200 || hdr.Get("Content-Type") != "image/png" || !bytes.Equal(body, png) {
		t.Fatalf("art: %d %q %d bytes", code, hdr.Get("Content-Type"), len(body))
	}
	r.raw("GET", path)
	if hits != 1 {
		t.Fatalf("the artwork was fetched %d times", hits)
	}
	// Whatever the request says, only the session's own artwork is fetched.
	if code, _, body := r.raw("GET", "/api/streamer/art?url="+art.URL+"/page.html"); code != 200 || !bytes.Equal(body, png) {
		t.Fatalf("a url parameter changed what was served: %d", code)
	}
	s.SetMeta(streamer.Meta{Title: "Song", ArtURL: art.URL + "/page.html"})
	if code, _, body := r.raw("GET", "/api/streamer/art"); code != 404 || bytes.Contains(body, []byte("<script>")) {
		t.Fatalf("something that is not an image was served: %d %s", code, body)
	}
	s.SetMeta(streamer.Meta{Title: "Song", ArtURL: "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)})
	if code, hdr, body := r.raw("GET", "/api/streamer/art"); code != 200 || hdr.Get("Content-Type") != "image/png" || !bytes.Equal(body, png) {
		t.Fatalf("a data URL: %d", code)
	}
	s.SetMeta(streamer.Meta{Title: "Song", ArtURL: "file:///etc/passwd"})
	if code, _, _ := r.raw("GET", "/api/streamer/art"); code != 404 {
		t.Fatalf("a file URL: %d", code)
	}
}

// From review: the artwork's address is whatever an unauthenticated controller on the LAN put in its metadata. The
// gateway fetches it only from another host on the network (never this machine: its own API and anything listening
// locally), follows no redirect (which could lead anywhere), and does not ask a dead address again at once.
func TestTheArtworkFetchNeverReachesThisMachineOrFollowsARedirect(t *testing.T) {
	png, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==")
	var mu sync.Mutex
	hits := map[string]int{}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits["target"]++
		mu.Unlock()
		w.Write(png)
	}))
	defer target.Close()
	art := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, target.URL+"/cover.png", http.StatusFound)
			return
		}
		http.Error(w, "gone", http.StatusNotFound)
	}))
	defer art.Close()
	count := func(k string) int { mu.Lock(); defer mu.Unlock(); return hits[k] }

	// With the guard as installed, an address on this machine is not fetched at all.
	r := startStreamer(t, nil)
	s, err := r.gw.Sink().Open("upnp", "Controller", streamer.Controls{})
	if err != nil {
		t.Fatal(err)
	}
	f := streamer.Format{Rate: 44100, Channels: 2, Bits: 16}
	if _, err := s.Begin(f, streamer.Meta{Title: "Song", ArtURL: target.URL + "/cover.png"}); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := r.raw("GET", "/api/streamer/art"); code == 200 || count("target") != 0 {
		t.Fatalf("artwork on this machine: HTTP %d, fetched %d times", code, count("target"))
	}
	s.Close()

	// Past the guard (as a controller elsewhere on the LAN would be), a redirect is not followed and a failure is
	// remembered for a moment.
	r2 := startStreamer(t, func(c *gateway.Config) {
		c.Streamer.ArtDial = func(string, string, syscall.RawConn) error { return nil }
	})
	s2, err := r2.gw.Sink().Open("upnp", "Controller", streamer.Controls{})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if _, err := s2.Begin(f, streamer.Meta{Title: "Song", ArtURL: art.URL + "/redirect"}); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := r2.raw("GET", "/api/streamer/art"); code == 200 || count("target") != 0 {
		t.Fatalf("a redirect was followed: HTTP %d, the target fetched %d times", code, count("target"))
	}
	s2.SetMeta(streamer.Meta{Title: "Song", ArtURL: art.URL + "/dead"})
	r2.raw("GET", "/api/streamer/art")
	r2.raw("GET", "/api/streamer/art")
	if n := count("/dead"); n != 1 {
		t.Fatalf("a dead artwork address was asked %d times in a row", n)
	}
}

// noise is n frames of pinkish noise as s32le stereo, the two channels independent.
func noise(n int) []byte {
	rng := rand.New(rand.NewPCG(11, 12))
	b := make([]byte, 0, 8*n)
	var l0, r0 float64
	for i := 0; i < n; i++ {
		l0 = 0.97*l0 + 0.03*rng.NormFloat64()
		r0 = 0.97*r0 + 0.03*rng.NormFloat64()
		l := 0.6*l0 + 0.02*rng.NormFloat64()
		rr := 0.6*r0 + 0.02*rng.NormFloat64()
		b = binary.LittleEndian.AppendUint32(b, uint32(int32(l*(1<<30))))
		b = binary.LittleEndian.AppendUint32(b, uint32(int32(rr*(1<<30))))
	}
	return b
}

// The live measurement takes its reference from the streamer's session: a "network player" plays through the hub
// to the (fake) wired device, a microphone hears the device's two channels at different levels, and the transfer
// function comes out, per side, with nothing decoded from a file and nothing changed on the unit.
func TestLiveMeasuresWhatANetworkPlayerPlays(t *testing.T) {
	if testing.Short() {
		t.Skip("plays 20 s in real time")
	}
	// The network player's music, the speakers, the microphone and the gateway's reference all run on a clock paced
	// to the live engine (musicClock): against the wall clock a loaded -race run left the engine far behind the stream.
	clock := newMusicClock(t)
	var spk *speakers
	const acoustic = 12 * time.Millisecond
	rng := rand.New(rand.NewPCG(5, 6))
	var micMu sync.Mutex
	mic := &capture.Fake{Clock: clock.Now, Fill: func(start time.Time, at int64, p []float64) {
		micMu.Lock()
		defer micMu.Unlock()
		for i := range p {
			when := start.Add(time.Duration(float64(at+int64(i)) / 48000 * float64(time.Second))).Add(-acoustic)
			p[i] = 1e-5 * rng.NormFloat64()
			if l, r, ok := spk.heard(when); ok {
				p[i] += 0.5*l + 0.25*r
			}
		}
	}}
	dump := t.TempDir()
	r := startStreamerOn(t, clock, func(c *gateway.Config) { c.Capture = mic; c.LiveMinStoreSeconds = 3; c.LiveDumpDir = dump })
	spk = r.spk
	if code, out := r.do("POST", "/api/live", `{"source":"streamer"}`); code != 409 {
		t.Fatalf("live with nothing playing: %d %v", code, out)
	}
	r.do("POST", "/api/streamer/output", `{"output":"wired","device":"DEQX USB"}`)
	s, err := r.gw.Sink().Open("squeezebox", "Roon", streamer.Controls{})
	if err != nil {
		t.Fatal(err)
	}
	w, err := s.Begin(streamer.Format{Rate: 48000, Channels: 2, Bits: 24}, streamer.Meta{Title: "Noise", Artist: "Test"})
	if err != nil {
		t.Fatal(err)
	}
	go func() { // the hub's backpressure paces it, as it paces a real source
		_, _ = w.Write(noise(25 * 48000))
		_ = w.Close()
	}()
	soon(t, "it plays", func() bool { return r.spk.frames() > 4800 })
	before := r.gw.Snapshot()
	for _, bad := range []string{`{"source":"streamer","path":"a.wav"}`, `{"source":"streamer","volumeDb":-30}`, `{"source":"tape"}`} {
		if code, _ := r.do("POST", "/api/live", bad); code != 400 {
			t.Errorf("%s: %d", bad, code)
		}
	}
	code, out := r.do("POST", "/api/live", `{"source":"streamer","name":"t"}`)
	if code != 200 || out["running"] != true || out["inputs"] != float64(2) || out["title"] != "Noise" {
		t.Fatalf("live: %d %v", code, out)
	}
	// While it measures, the playback slot is taken: no test signal starts under it.
	if code, _ := r.do("POST", "/api/play", `{"kind":"noise","side":"L","levelDb":-30}`); code < 400 {
		t.Fatalf("a test signal started under the measurement: %d", code)
	}
	deadline := time.Now().Add(2 * time.Minute) // a hang guard: the music waits for the engine
	var view map[string]any
	for {
		_, got := r.do("GET", "/api/live", "")
		view, _ = got["session"].(map[string]any)
		if b, _ := dig(view, "status", "blocks").(float64); b >= 12 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no lock on the stream: %v", dig(view, "status"))
		}
		time.Sleep(200 * time.Millisecond)
	}
	code, stopped := r.do("POST", "/api/live/stop", `{}`)
	if code != 200 || stopped["stopped"] != true {
		t.Fatalf("stop: %d %v", code, stopped)
	}
	sess := stopped["session"].(map[string]any)
	if sess["error"] != nil {
		t.Fatalf("session error %v", sess["error"])
	}
	// With a dump directory the session leaves what the engine was given, for working out a bad run afterwards: the
	// recording and both channels of the reference, raw float32 at 48 kHz.
	size := func(name string) int64 {
		fi, err := os.Stat(filepath.Join(dump, sess["id"].(string), name))
		if err != nil {
			t.Fatalf("dump: %v", err)
		}
		return fi.Size()
	}
	if size("mic.f32") < 4*48000*5 || size("refL.f32") < 4*48000*5 || size("refL.f32") != size("refR.f32") || size("meta.json") == 0 {
		t.Fatalf("dump sizes: mic %d, refL %d, refR %d", size("mic.f32"), size("refL.f32"), size("refR.f32"))
	}
	_, snaps := r.do("GET", "/api/live/snapshots", "")
	states, _ := dig(snaps, "states").([]any)
	if len(states) == 0 {
		t.Fatalf("no states: %v", snaps)
	}
	curves := dig(states[0], "curves").(map[string]any)
	hz := curves["hz"].([]any)
	sides := curves["sides"].([]any)
	want := map[string]float64{"L": 20 * math.Log10(0.5), "R": 20 * math.Log10(0.25)}
	for _, sd := range sides {
		name := dig(sd, "name").(string)
		target, ok := want[name]
		if !ok {
			continue
		}
		db := dig(sd, "db").([]any)
		for i, f := range hz {
			if f.(float64) < 200 || f.(float64) > 5000 {
				continue
			}
			if got := db[i].(float64); math.Abs(got-target) > 1.5 {
				t.Fatalf("%s at %.0f Hz: %.2f dB, want %.2f", name, f, got, target)
			}
		}
	}
	// Nothing on the unit was touched, and the music plays on.
	after := r.gw.Snapshot()
	if after.Source != before.Source || after.VolumeDB != before.VolumeDB {
		t.Fatalf("the unit changed: %s %.1f → %s %.1f", before.Source, before.VolumeDB, after.Source, after.VolumeDB)
	}
	if after.Activity != nil || after.Streamer == nil {
		t.Fatalf("after: activity %+v, streamer %+v", after.Activity, after.Streamer)
	}
	// Per side, and both speakers together (the sum: L+R as one input), each with where it read.
	stored, _ := sess["stored"].([]any)
	if len(stored) != 3 {
		t.Fatalf("stored %v", sess["stored"])
	}
	chans := map[float64]map[string]any{}
	for _, id := range stored {
		_, m := r.do("GET", "/api/measure/"+id.(string)+"?h=0", "")
		chans[m["channel"].(float64)] = m
		li, _ := m["live"].(map[string]any)
		if li == nil || li["usableToHz"] == nil {
			t.Fatalf("%v: no usable range: %v", id, m["live"])
		}
	}
	both := chans[-3]
	if both == nil || chans[-1] == nil || chans[-2] == nil {
		t.Fatalf("channels %v", stored)
	}
	if id := both["id"].(string); !strings.HasSuffix(id, "-chLR") || !strings.HasSuffix(both["name"].(string), " Both") {
		t.Fatalf("both: id %q name %q", id, both["name"])
	}
	if both["origin"] != "live" || dig(both, "context", "purpose") != "validation" || dig(both, "context", "subject") != "seat" {
		t.Fatalf("both: origin %v context %v", both["origin"], both["context"])
	}
	// The noise is uncorrelated between the channels and as loud in each: L+R as one input is the mean, 0.375.
	resp := both["response"].([]any)
	for _, p := range resp {
		hz, db := dig(p, "hz").(float64), dig(p, "db").(float64)
		if hz > 300 && hz < 3000 && math.Abs(db-20*math.Log10(0.375)) > 2 {
			t.Fatalf("both at %.0f Hz: %.2f dB, want %.2f", hz, db, 20*math.Log10(0.375))
		}
	}
	// Listed with the rest, as a session's measurements.
	if ids, _ := dig(sess["states"].([]any)[0], "measurements").([]any); len(ids) != 3 {
		t.Fatalf("the state's measurements %v", ids)
	}
}

// The DEQX's streamer applies its own stored volume to the unit as it starts playing (seen live 2026-11-11: 19 % ↔
// −35 dB, and it could as well be louder). The gateway's ceiling does not bound that write, so the wireless output
// holds Master itself (masterHold, with its own tests): what the unit had before the streamer was told to play is
// put back during the lead silence, by a nudge down and back, never above.
func TestTheWirelessOutputHoldsMasterWhileTheDEQXsStreamerStarts(t *testing.T) {
	vol := newFakeVolumio(t)
	r := startStreamer(t, func(c *gateway.Config) {
		c.VolumioURL = vol.srv.URL
		c.Streamer.WirelessOut = true
		c.Streamer.HoldEvery = 100 * time.Millisecond
		c.Streamer.Wireless = streamer.WirelessConfig{Lead: 600 * time.Millisecond, Trail: 50 * time.Millisecond, Buffered: 50 * time.Millisecond,
			Poll: 50 * time.Millisecond, Tick: 5 * time.Millisecond}
	})
	before := r.unit.masterDB()
	if code, out := r.do("POST", "/api/streamer/output", `{"output":"wireless"}`); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	if code, out := r.do("POST", "/api/streamer/test", `{"signal":"sine","seconds":2}`); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	soon(t, "the DEQX's streamer is told to play", func() bool { p, _, _ := vol.snapshot(); return len(p) == 1 })
	r.unit.externalVolume(before + 12) // the streamer's own volume lands, louder
	soon(t, "Master is put back", func() bool { return r.unit.masterDB() == before })
	r.holdEnds() // through every check, and no longer between a nudge's two writes
	w := r.unit.writes()
	nudged := false
	for i, v := range w {
		if v > before {
			t.Fatalf("Master written above what it was (%v): %v", before, w)
		}
		if i > 0 && w[i-1] == before-0.5 && v == before {
			nudged = true
		}
	}
	if !nudged || r.unit.masterDB() != before {
		t.Fatalf("Master writes %v, now %v: want a nudge to %v and back to %v", w, r.unit.masterDB(), before-0.5, before)
	}
}

// Without the unit the gateway cannot hold Master, so it does not start the DEQX's streamer at all.
func TestTheWirelessOutputDoesNotStartTheDEQXsStreamerWhileTheUnitIsUnreachable(t *testing.T) {
	vol := newFakeVolumio(t)
	r := startStreamer(t, func(c *gateway.Config) {
		c.VolumioURL = vol.srv.URL
		c.Streamer.WirelessOut = true
		c.Streamer.Wireless = streamer.WirelessConfig{Lead: 50 * time.Millisecond, Tick: 5 * time.Millisecond, Poll: 50 * time.Millisecond}
	})
	if code, out := r.do("POST", "/api/streamer/output", `{"output":"wireless"}`); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	r.unit.srv.Close()
	r.waitFor(func(s gateway.Snapshot) bool { return !s.Connected })
	r.do("POST", "/api/streamer/test", `{"signal":"sine","seconds":1}`)
	time.Sleep(400 * time.Millisecond)
	if p, _, _ := vol.snapshot(); len(p) != 0 {
		t.Fatalf("the DEQX's streamer was told to play %v with the unit unreachable", p)
	}
	soon(t, "the page says why", func() bool {
		e, _ := dig(r.state(), "output", "wireless", "error").(string)
		return strings.Contains(e, "volume")
	})
}

// The unit's Master as the hardware has it, changed with no push: the gateway's snapshot goes stale, as it does when
// a push is lost.
func (f *fakeUnit) setVolumeSilently(db float64) {
	f.mu.Lock()
	v := f.elements["Master"]["playbackVolumes"].([]any)[0].(map[string]any)
	v["dB"] = db
	v["level"] = math.Round(255 + db*2)
	f.mu.Unlock()
}

// From review: the hold must restore what the UNIT has, not what the gateway remembers. Here the listener turned
// Master down 12 dB on the unit and the push was lost: nothing may be written above the unit's own value.
func TestTheWirelessOutputHoldsTheUnitsOwnMasterNotAStaleSnapshot(t *testing.T) {
	vol := newFakeVolumio(t)
	r := startStreamer(t, func(c *gateway.Config) {
		c.VolumioURL = vol.srv.URL
		c.Streamer.WirelessOut = true
		c.Streamer.HoldEvery = 80 * time.Millisecond
		c.Streamer.Wireless = streamer.WirelessConfig{Lead: 400 * time.Millisecond, Trail: 50 * time.Millisecond, Buffered: 50 * time.Millisecond,
			Poll: 50 * time.Millisecond, Tick: 5 * time.Millisecond}
	})
	stale := r.gw.Snapshot().VolumeDB
	real := stale - 12
	r.unit.setVolumeSilently(real)
	if code, out := r.do("POST", "/api/streamer/output", `{"output":"wireless"}`); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	if code, out := r.do("POST", "/api/streamer/test", `{"signal":"sine","seconds":2}`); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	soon(t, "the DEQX's streamer is told to play", func() bool { p, _, _ := vol.snapshot(); return len(p) == 1 })
	soon(t, "the hold has written", func() bool {
		r.unit.mu.Lock()
		defer r.unit.mu.Unlock()
		return len(r.unit.masterWrites) >= 2
	})
	r.holdEnds()
	w := r.unit.writes()
	for _, v := range w {
		if v > real {
			t.Fatalf("Master written to %v, above the unit's own %v (the stale snapshot said %v): %v", v, real, stale, w)
		}
	}
	if got := r.unit.masterDB(); got != real {
		t.Fatalf("Master %v after the hold, want the unit's own %v", got, real)
	}
}

// The listener's own change during the hold stands: the hold takes their value as what it holds, writes nothing
// above it from then on (the way back to the old value included), and ends with the unit at it.
func TestTheListenersVolumeChangeDuringTheHoldStands(t *testing.T) {
	vol := newFakeVolumio(t)
	r := startStreamer(t, func(c *gateway.Config) {
		c.VolumioURL = vol.srv.URL
		c.Streamer.WirelessOut = true
		c.Streamer.HoldEvery = 60 * time.Millisecond
		c.Streamer.Wireless = streamer.WirelessConfig{Lead: 800 * time.Millisecond, Trail: 50 * time.Millisecond, Buffered: 50 * time.Millisecond,
			Poll: 50 * time.Millisecond, Tick: 5 * time.Millisecond}
	})
	before := r.unit.masterDB()
	want := before - 10
	// The listener's request is made at the worst moment, and made there rather than waited for: the first half of
	// the hold's first nudge (the half dB down) is in flight to the unit, and the way back up to the old value
	// would be next.
	var once sync.Once
	posted := make(chan string, 1)
	r.unit.mu.Lock()
	r.unit.onMasterWrite = func(db float64) {
		if db != before-0.5 {
			return
		}
		once.Do(func() {
			asked := r.gw.VolumeRequests()
			go func() {
				resp, err := http.Post(r.http.URL+"/api/volume", "application/json", strings.NewReader(fmt.Sprintf(`{"db":%v}`, want)))
				if err != nil {
					posted <- err.Error()
					return
				}
				resp.Body.Close()
				if resp.StatusCode != 200 {
					posted <- resp.Status
					return
				}
				posted <- ""
			}()
			for deadline := time.Now().Add(15 * time.Second); r.gw.VolumeRequests() == asked && time.Now().Before(deadline); {
				time.Sleep(time.Millisecond) // until the gateway has taken the request: this write is still in flight
			}
		})
	}
	r.unit.mu.Unlock()
	if code, out := r.do("POST", "/api/streamer/output", `{"output":"wireless"}`); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	if code, out := r.do("POST", "/api/streamer/test", `{"signal":"sine","seconds":2}`); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	select {
	case failed := <-posted:
		if failed != "" {
			t.Fatalf("the listener's volume: %s", failed)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("the hold never nudged Master, so the listener's volume was never set: %v", r.unit.writes())
	}
	r.holdEnds()
	w := r.unit.writes()
	at := slices.Index(w, want)
	if at < 1 || w[at-1] != before-0.5 || slices.Contains(w[:at], before) {
		t.Fatalf("Master writes %v: want the listener's %v straight after the hold's first %v, the way back to %v never written", w, want, before-0.5, before)
	}
	for _, v := range w[at:] { // the hold goes on at the listener's value: a half dB down and back, never above
		if v != want && v != want-0.5 {
			t.Fatalf("Master written to %v after the listener set %v during the hold: %v", v, want, w)
		}
	}
	if got := r.unit.masterDB(); got != want || w[len(w)-1] != want {
		t.Fatalf("Master %v as the hold ended, after the listener set %v during it: %v", got, want, w)
	}
	if e, _ := dig(r.state(), "output", "wireless", "error").(string); e != "" {
		t.Fatalf("the hold failed (%s) because the listener set the volume", e)
	}
	r.waitFor(func(s gateway.Snapshot) bool { return s.VolumeDB == want })
	// And the hold is over: through the rest of the tone nothing more is written.
	soon(t, "the tone has ended", func() bool { return r.state()["session"] == nil })
	if after := r.unit.writes(); len(after) != len(w) || r.unit.masterDB() != want {
		t.Fatalf("Master written after the hold ended: %v (Master %v, want %v)", after[len(w):], r.unit.masterDB(), want)
	}
}

// The wireless output starts the DEQX's own streamer, which moves the unit's volume: until that path has been
// proven with the listener present it is switched off (serve --wireless-out), cannot be selected, and a choice of it
// remembered from before is not used.
func TestTheWirelessOutputIsOffUnlessSwitchedOn(t *testing.T) {
	vol := newFakeVolumio(t)
	prefs := filepath.Join(t.TempDir(), "prefs.json")
	if err := os.WriteFile(prefs, []byte(`{"streamer":{"output":"wireless"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r := startStreamer(t, func(c *gateway.Config) {
		c.VolumioURL = vol.srv.URL
		c.PrefsPath = prefs
		c.Streamer.WirelessOut = false
	})
	st := r.state()
	if dig(st, "output", "selected") != "" || dig(st, "output", "wireless", "available") != false {
		t.Fatalf("output %v", st["output"])
	}
	if e, _ := dig(st, "output", "wireless", "error").(string); !strings.Contains(e, "not switched on") {
		t.Fatalf("wireless error %q", e)
	}
	if code, out := r.do("POST", "/api/streamer/output", `{"output":"wireless"}`); code != 409 {
		t.Fatalf("selecting it: %d %v", code, out)
	}
	if code, out := r.do("POST", "/api/streamer/test", `{"signal":"sine","seconds":1}`); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	time.Sleep(300 * time.Millisecond)
	if p, _, _ := vol.snapshot(); len(p) != 0 {
		t.Fatalf("the DEQX's streamer was told to play %v", p)
	}
}

// The gate, end to end: the DEQX's streamer pushes its own (louder) volume as it starts and the unit will not take
// the gateway's back. The hold cannot vouch for Master, so the streamer's connection is never released: it is sent
// silence for as long as it stays, the page says why, and the streamer is asked to stop. Music at the streamer's
// volume does not happen, whatever becomes of that stop request.
func TestWhenMasterCannotBeVouchedForTheDEQXsStreamerHearsOnlySilence(t *testing.T) {
	vol := newFakeVolumio(t)
	r := startStreamer(t, func(c *gateway.Config) {
		c.VolumioURL = vol.srv.URL
		c.Streamer.HoldEvery = 60 * time.Millisecond
		c.Streamer.Wireless = streamer.WirelessConfig{Lead: 200 * time.Millisecond, Trail: 50 * time.Millisecond, Buffered: 50 * time.Millisecond,
			Poll: 50 * time.Millisecond, Tick: 5 * time.Millisecond}
	})
	before := r.unit.masterDB()
	if code, out := r.do("POST", "/api/streamer/output", `{"output":"wireless"}`); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	if code, out := r.do("POST", "/api/streamer/test", `{"signal":"sine","seconds":2}`); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	soon(t, "the DEQX's streamer is told to play", func() bool { p, _, _ := vol.snapshot(); return len(p) == 1 })
	r.unit.mu.Lock()
	r.unit.dropVolume = 1 << 20 // from now on the unit acknowledges writes and keeps what it has
	r.unit.mu.Unlock()
	r.unit.externalVolume(before + 12) // the streamer's own volume lands, louder, and stays
	soon(t, "the page says why nothing plays", func() bool {
		e, _ := dig(r.state(), "output", "wireless", "error").(string)
		return strings.Contains(e, "volume")
	})
	soon(t, "the streamer is asked to stop", func() bool { _, c, _ := vol.snapshot(); return len(c) >= 1 && c[0] == "stop" })
	time.Sleep(1500 * time.Millisecond) // the rest of the tone
	_, _, got := vol.snapshot()
	if len(got) <= 44 {
		t.Fatalf("the streamer fetched %d bytes: the test proved nothing", len(got))
	}
	if i := bytes.IndexFunc(got[44:], func(r rune) bool { return r != 0 }); i >= 0 {
		t.Fatalf("the DEQX's streamer was sent sound (%d bytes in) with Master %v above what it was and not put back", i, 12.0)
	}
}

// From the third review: while the hold runs, the unit reports the streamer's pushed volume and the hold's own
// half-dB dips. The gateway must not show or compute from those: a volume tap in that window would otherwise be
// "the streamer's value plus a step", and the hold would then defend it. The snapshot keeps the hold's target.
func TestTheSnapshotShowsTheHeldVolumeNotTheStreamersPush(t *testing.T) {
	vol := newFakeVolumio(t)
	r := startStreamer(t, func(c *gateway.Config) {
		c.VolumioURL = vol.srv.URL
		c.Streamer.HoldEvery = 80 * time.Millisecond
		c.Streamer.Wireless = streamer.WirelessConfig{Lead: 700 * time.Millisecond, Trail: 50 * time.Millisecond, Buffered: 50 * time.Millisecond,
			Poll: 50 * time.Millisecond, Tick: 5 * time.Millisecond}
	})
	before := r.unit.masterDB()
	if code, out := r.do("POST", "/api/streamer/output", `{"output":"wireless"}`); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	if code, out := r.do("POST", "/api/streamer/test", `{"signal":"sine","seconds":2}`); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	soon(t, "the DEQX's streamer is told to play", func() bool { p, _, _ := vol.snapshot(); return len(p) == 1 })
	seen := map[float64]bool{}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				seen[r.gw.Snapshot().VolumeDB] = true
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()
	for i := 0; i < 5; i++ {
		r.unit.externalVolume(before + 12) // the push, again and again through the lead
		time.Sleep(60 * time.Millisecond)
	}
	close(stop)
	<-done
	for v := range seen {
		if v != before {
			t.Fatalf("the snapshot showed %v during the hold (held: %v): %v", v, before, seen)
		}
	}
}

// From the fourth review: the listener's own volume change during a hold is shown at once, not when the hold next
// looks (up to 1.5 s later): another device computing from the old value would undo it.
func TestTheListenersVolumeIsShownAtOnceDuringAHold(t *testing.T) {
	vol := newFakeVolumio(t)
	r := startStreamer(t, func(c *gateway.Config) {
		c.VolumioURL = vol.srv.URL
		c.Streamer.HoldEvery = 600 * time.Millisecond // the hold looks rarely
		c.Streamer.Wireless = streamer.WirelessConfig{Lead: 1500 * time.Millisecond, Trail: 50 * time.Millisecond, Buffered: 50 * time.Millisecond,
			Poll: 50 * time.Millisecond, Tick: 5 * time.Millisecond}
	})
	before := r.unit.masterDB()
	if code, out := r.do("POST", "/api/streamer/output", `{"output":"wireless"}`); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	if code, out := r.do("POST", "/api/streamer/test", `{"signal":"sine","seconds":3}`); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	soon(t, "the hold has written", func() bool {
		r.unit.mu.Lock()
		defer r.unit.mu.Unlock()
		return len(r.unit.masterWrites) >= 2
	})
	want := before - 10
	if code, out := r.do("POST", "/api/volume", fmt.Sprintf(`{"db":%v}`, want)); code != 200 {
		t.Fatalf("volume: %d %v", code, out)
	}
	for i := 0; i < 40; i++ { // the next 200 ms: before the hold has looked again
		if got := r.gw.Snapshot().VolumeDB; got != want {
			t.Fatalf("%d ms after the listener set %v the snapshot shows %v", i*5, want, got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// From the fourth review: when a hold ends, what the gateway shows is what the unit has: after a failed hold the
// streamer's louder value, not the quiet target the mask was showing.
func TestAfterAFailedHoldTheSnapshotShowsWhatTheUnitHas(t *testing.T) {
	vol := newFakeVolumio(t)
	r := startStreamer(t, func(c *gateway.Config) {
		c.VolumioURL = vol.srv.URL
		c.Streamer.HoldEvery = 60 * time.Millisecond
		c.Streamer.Wireless = streamer.WirelessConfig{Lead: 200 * time.Millisecond, Trail: 50 * time.Millisecond, Buffered: 50 * time.Millisecond,
			Poll: 50 * time.Millisecond, Tick: 5 * time.Millisecond}
	})
	before := r.unit.masterDB()
	r.do("POST", "/api/streamer/output", `{"output":"wireless"}`)
	if code, out := r.do("POST", "/api/streamer/test", `{"signal":"sine","seconds":2}`); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	soon(t, "told", func() bool { p, _, _ := vol.snapshot(); return len(p) == 1 })
	r.unit.mu.Lock()
	r.unit.dropVolume = 1 << 20
	r.unit.mu.Unlock()
	r.unit.externalVolume(before + 12)
	soon(t, "the hold has failed", func() bool {
		e, _ := dig(r.state(), "output", "wireless", "error").(string)
		return strings.Contains(e, "volume")
	})
	soon(t, "the snapshot shows the unit's real volume", func() bool { return r.gw.Snapshot().VolumeDB == before+12 })
}

// From the fourth review: with no DEQX streamer configured there is nobody to hold the unit's volume for, and the
// stream would be served ungated to whoever fetched it: the wireless output is not offered at all.
func TestTheWirelessOutputNeedsTheDEQXsStreamer(t *testing.T) {
	r := startStreamer(t, nil) // no VolumioURL
	if code, out := r.do("POST", "/api/streamer/output", `{"output":"wireless"}`); code != 409 {
		t.Fatalf("selected without a streamer: %d %v", code, out)
	}
	if got := dig(r.state(), "output", "selected"); got != "" {
		t.Fatalf("output %v", got)
	}
}
