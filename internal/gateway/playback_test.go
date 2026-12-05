package gateway_test

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fim/odx/internal/capture"
	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/media"
	"github.com/fim/odx/internal/unit"
	"github.com/fim/odx/internal/wavio"
)

// fakeStreamer stands in for the DEQX's Volumio: replaceAndPlay fetches the URL it is given (from the gateway, as
// the real one does) and "plays" it from latency later; getState reports it; stop stops it.
type fakeStreamer struct {
	t       *testing.T
	srv     *httptest.Server
	latency time.Duration
	refuse  bool          // replaceAndPlay answers an error
	replay  bool          // like Volumio with a "webradio" stream: when the file ends, it reconnects and plays it again
	onPlay  func()        // called (in its own goroutine) once a stream starts playing
	jumpAt  time.Duration // once, this far into the file, its position jumps back to 0 (a reconnect mid-file)
	jumped  bool
	clock   *musicClock // the time it plays in; nil is the wall clock

	mu       sync.Mutex
	status   string
	uri      string
	start    time.Time
	l, r     []float64
	rate     int
	plays    []string // the URIs given, in order
	commands []string
}

func newFakeStreamer(t *testing.T) *fakeStreamer { return newFakeStreamerOn(t, nil) }

// newFakeStreamerOn is a fake streamer playing in clock's time (live tests pace it: musicClock).
func newFakeStreamerOn(t *testing.T, clock *musicClock) *fakeStreamer {
	f := &fakeStreamer{t: t, latency: 150 * time.Millisecond, status: "stop", clock: clock}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeStreamer) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/api/v1/getState":
		f.mu.Lock()
		f.tick()
		seek := int64(0)
		if f.status == "play" {
			seek = f.clock.Now().Sub(f.start).Milliseconds()
		}
		b, _ := json.Marshal(map[string]any{"status": f.status, "uri": f.uri, "service": "webradio", "seek": seek, "title": "x"})
		f.mu.Unlock()
		w.Write(b)
	case r.URL.Path == "/api/v1/replaceAndPlay" && r.Method == http.MethodPost:
		var body struct {
			Item struct{ URI, Service string }
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.plays = append(f.plays, body.Item.URI)
		refuse := f.refuse
		f.mu.Unlock()
		if refuse {
			w.Write([]byte(`{"response":"error","error":"refused"}`))
			return
		}
		resp, err := http.Get(body.Item.URI)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		wf, err := wavio.Decode(b)
		if err != nil {
			f.t.Errorf("streamer: %s is not a WAV (%d %q): %v", body.Item.URI, resp.StatusCode, resp.Header.Get("Content-Type"), err)
			http.Error(w, err.Error(), 500)
			return
		}
		f.mu.Lock()
		f.status, f.uri, f.start, f.rate = "play", body.Item.URI, f.clock.Now().Add(f.latency), wf.Rate
		f.l, f.r = wf.Channels[0], wf.Channels[1]
		onPlay := f.onPlay
		f.mu.Unlock()
		if onPlay != nil {
			go onPlay()
		}
		w.Write([]byte(`{"response":"success"}`))
	case r.URL.Path == "/api/v1/commands/":
		f.mu.Lock()
		cmd := r.URL.Query().Get("cmd")
		f.commands = append(f.commands, cmd)
		if cmd == "stop" {
			f.status = "stop"
		}
		f.mu.Unlock()
		w.Write([]byte(`{"response":"ok"}`))
	default:
		http.NotFound(w, r)
	}
}

// tick ends the stream once its file has played. Call with mu held.
func (f *fakeStreamer) tick() {
	now := f.clock.Now()
	if f.status == "play" && f.jumpAt > 0 && !f.jumped && now.Sub(f.start) > f.jumpAt {
		f.jumped, f.start = true, now
	}
	if f.status == "play" && f.rate > 0 && now.Sub(f.start) > time.Duration(float64(len(f.l))/float64(f.rate)*float64(time.Second)) {
		if f.replay {
			f.start = now // seek starts again from 0
			return
		}
		f.status = "stop"
	}
}

// playing is what the speakers play, as seen from a microphone stream that opened at micStart: the file's channels
// and the microphone sample its first frame lands on (a whole number of samples, so no sample is doubled or
// dropped). ok is false when nothing plays.
func (f *fakeStreamer) playing(micStart time.Time) (l, r []float64, first int64, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.status != "play" {
		return nil, nil, 0, false
	}
	return f.l, f.r, int64(math.Round(f.start.Sub(micStart).Seconds() * 48000)), true
}

func (f *fakeStreamer) playList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.plays...)
}

// room is the microphone's view: each speaker at its gain, after an acoustic delay, plus quiet noise.
func room(st *fakeStreamer, gainL, gainR float64, delay time.Duration) *capture.Fake {
	var mu sync.Mutex
	rng := rand.New(rand.NewPCG(5, 6))
	return &capture.Fake{Clock: st.clock.fn(), Fill: func(start time.Time, at int64, p []float64) {
		mu.Lock()
		defer mu.Unlock()
		l, r, first, ok := st.playing(start)
		first += int64(math.Round(delay.Seconds() * 48000))
		for i := range p {
			p[i] = 1e-5 * rng.NormFloat64()
			if k := at + int64(i) - first; ok && k >= 0 && k < int64(len(l)) {
				p[i] += gainL*l[k] + gainR*r[k]
			}
		}
	}}
}

// paceLive holds clock while gw's live engine is behind its microphone.
func paceLive(clock *musicClock, gw *gateway.Gateway) {
	clock.hold(func() bool { return gw.LiveBacklog() > musicLead })
}

type playRig struct {
	*harness
	streamer *fakeStreamer
	mic      *capture.Fake
	music    string
	clock    *musicClock // the music's time (nil: the wall clock)
}

func startPlayback(t *testing.T, tune func(*gateway.Config, *fakeStreamer)) *playRig {
	t.Helper()
	return startPlaybackOn(t, nil, tune)
}

// startPlaybackOn is startPlayback with the music in clock's time, held back to what the gateway's live engine keeps
// up with (musicClock); a nil clock is the wall clock.
func startPlaybackOn(t *testing.T, clock *musicClock, tune func(*gateway.Config, *fakeStreamer)) *playRig {
	t.Helper()
	st := newFakeStreamerOn(t, clock)
	music := t.TempDir()
	cfg := gateway.Config{VolumioURL: st.srv.URL, DataDir: t.TempDir(), CalDir: t.TempDir(), Music: &media.Library{Root: music},
		PlayPoll: 50 * time.Millisecond, PlayStartTimeout: 3 * time.Second, SetupResync: 100 * time.Millisecond,
		StreamLead: -1, StreamTail: -1} // no padding: tests time the signal itself (the padding tests set it)
	cfg.PlaybackHold = true // the tests exercise it; installed, it is off until proven (see the test of that)
	cfg.Capture = room(st, 0.5, 0.25, 3*time.Millisecond)
	cfg.MusicClock = clock.fn()
	if tune != nil {
		tune(&cfg, st)
	}
	h := startWith(t, newFakeUnit(t), cfg)
	paceLive(clock, h.gw)
	mic, _ := cfg.Capture.(*capture.Fake)
	return &playRig{harness: h, streamer: st, mic: mic, music: music, clock: clock}
}

func (r *playRig) source() unit.Source { return r.gw.Snapshot().Source }

func TestNoisePlaysThroughTheStreamerAndTheDEQXComesBack(t *testing.T) {
	r := startPlayback(t, nil)
	before := r.gw.Snapshot()
	if before.Source == unit.Streaming {
		t.Fatal("the fixture starts on the streaming input; the test needs another")
	}
	code, out := r.do("POST", "/api/play", `{"kind":"noise","side":"L","levelDb":-30,"noise":{"fs":48000,"seconds":1,"levelDb":-20,"from":20,"to":20000}}`)
	if code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	plays := r.streamer.playList()
	if len(plays) != 1 || !strings.HasPrefix(plays[0], r.http.URL+"/api/play/stream/") || !strings.HasSuffix(plays[0], ".wav") {
		t.Fatalf("streamer was given %v", plays)
	}
	snap := r.gw.Snapshot()
	if snap.Source != unit.Streaming || snap.VolumeDB != -30 || snap.Activity == nil || snap.Activity.Kind != "play" {
		t.Fatalf("during: source %s, volume %v, activity %+v", snap.Source, snap.VolumeDB, snap.Activity)
	}
	r.waitForLong(func(s gateway.Snapshot) bool { return s.Activity == nil }, 6*time.Second)
	r.restored(before)
	_, st := r.do("GET", "/api/play", "")
	if last := st["last"].(map[string]any); last["stage"] != "ended" || last["error"] != nil {
		t.Fatalf("last %v", last)
	}
}

func (h *harness) waitForLong(cond func(gateway.Snapshot) bool, d time.Duration) {
	h.t.Helper()
	deadline := time.Now().Add(d)
	for !cond(h.gw.Snapshot()) {
		if time.Now().After(deadline) {
			h.t.Fatalf("condition not met in %v; snapshot %+v", d, h.gw.Snapshot())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestPlaybackRefusesWhatIsTooLoudAndChangesNothing(t *testing.T) {
	r := startPlayback(t, nil)
	before := r.gw.Snapshot()
	for _, body := range []string{
		`{"kind":"noise","levelDb":-20}`,               // above the noise cap (-25)
		`{"kind":"tone","levelDb":-24}`,                // a tone has the same cap
		`{"kind":"sweep","levelDb":-15}`,               // above the sweep cap (-20)
		`{"kind":"noise"}`,                             // no level
		`{"kind":"music","path":"x.wav","volumeDb":0}`, // above the ceiling (decoding fails first: no such file)
	} {
		if code, out := r.do("POST", "/api/play", body); code < 400 {
			t.Errorf("%s: %d %v", body, code, out)
		}
	}
	if p := r.streamer.playList(); len(p) != 0 {
		t.Fatalf("the streamer was asked to play %v", p)
	}
	if s := r.gw.Snapshot(); s.Source != before.Source || s.VolumeDB != before.VolumeDB {
		t.Fatalf("state changed: %s %v", s.Source, s.VolumeDB)
	}
}

func TestAStreamerThatNeverPlaysIsUndone(t *testing.T) {
	r := startPlayback(t, func(_ *gateway.Config, st *fakeStreamer) { st.refuse = true })
	before := r.gw.Snapshot()
	code, out := r.do("POST", "/api/play", `{"kind":"tone","levelDb":-40,"tone":{"fs":48000,"hz":1000,"seconds":2,"levelDb":-20}}`)
	if code < 400 || !strings.Contains(fmt.Sprint(out["error"]), "refused") {
		t.Fatalf("play: %d %v", code, out)
	}
	r.restored(before)
}

// restored waits for the input and volume to be what they were before (the unit's pushes for the switches land a
// moment after the writes), with nothing running.
func (r *playRig) restored(before gateway.Snapshot) {
	r.t.Helper()
	r.waitForLong(func(s gateway.Snapshot) bool {
		return s.Source == before.Source && s.VolumeDB == before.VolumeDB && s.Activity == nil
	}, 4*time.Second)
}

func TestStopEndsThePlaybackAndRestores(t *testing.T) {
	r := startPlayback(t, nil)
	before := r.gw.Snapshot()
	if code, out := r.do("POST", "/api/play", `{"kind":"noise","levelDb":-35,"noise":{"fs":48000,"seconds":30,"levelDb":-20,"from":20,"to":20000}}`); code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	if code, out := r.do("POST", "/api/play/stop", `{}`); code != 200 || out["stopped"] != true {
		t.Fatalf("stop: %d %v", code, out)
	}
	r.restored(before)
	r.streamer.mu.Lock()
	defer r.streamer.mu.Unlock()
	if r.streamer.status != "stop" {
		t.Fatal("the streamer still plays")
	}
}

func TestAListenerWhoTurnsTheVolumeKeepsIt(t *testing.T) {
	r := startPlayback(t, nil)
	if code, out := r.do("POST", "/api/play", `{"kind":"noise","levelDb":-35,"noise":{"fs":48000,"seconds":30,"levelDb":-20,"from":20,"to":20000}}`); code != 200 {
		t.Fatalf("play: %d %v", code, out)
	}
	if code, out := r.do("POST", "/api/volume", `{"db":-40}`); code != 200 {
		t.Fatalf("volume: %d %v", code, out)
	}
	r.do("POST", "/api/play/stop", `{}`)
	if s := r.gw.Snapshot(); s.VolumeDB != -40 {
		t.Fatalf("volume %v: the listener's -40 was overwritten", s.VolumeDB)
	}
}

func TestPlaybackIsRefusedDuringABlindComparison(t *testing.T) {
	st := newFakeStreamer(t)
	h := startCompareWith(t, gateway.Config{VolumioURL: st.srv.URL, PlayPoll: 50 * time.Millisecond})
	id := create(t, h, `{"mode":"blind","contenders":[{"profile":"flat","eq":"bass"},{"profile":"loud","eq":"bass"}]}`)
	sel(t, h, id, "1")
	if code, out := h.do("POST", "/api/play", `{"kind":"noise","levelDb":-40,"noise":{"fs":48000,"seconds":1,"levelDb":-20,"from":20,"to":20000}}`); code != http.StatusConflict {
		t.Fatalf("play during a blind test: %d %v", code, out)
	}
	// The comparison itself may: the music plays at the comparison's volume.
	if code, out := h.do("POST", "/api/play", fmt.Sprintf(`{"kind":"noise","levelDb":-40,"compare":%q,"noise":{"fs":48000,"seconds":1,"levelDb":-20,"from":20,"to":20000}}`, id)); code != 200 {
		t.Fatalf("play for the comparison: %d %v", code, out)
	}
	h.do("POST", "/api/play/stop", `{}`)
	if p := st.playList(); len(p) != 1 {
		t.Fatalf("streamer plays %v", p)
	}
}

func TestSignalFilesAreServed(t *testing.T) {
	h := start(t)
	code, hdr, body := h.raw("GET", "/api/noise.wav?seconds=2&level=-20&ch=R")
	if code != 200 || hdr.Get("Content-Type") != "audio/wav" {
		t.Fatalf("noise: %d %s", code, hdr.Get("Content-Type"))
	}
	f, err := wavio.Decode(body)
	if err != nil || f.Frames() != 96000 || f.Peaks[0] != 0 || f.Peaks[1] == 0 {
		t.Fatalf("noise file %v %v", err, f.Peaks)
	}
	if code, _, _ := h.raw("GET", "/api/tone.wav?hz=1000&seconds=1&level=-3"); code != 400 {
		t.Fatalf("a tone above its level limit: %d", code)
	}
	if code, _, _ := h.raw("GET", "/api/tone.wav?hz=1000&bogus=1"); code != 400 {
		t.Fatalf("an unknown parameter: %d", code)
	}
	if code, _, _ := h.raw("GET", "/api/play/stream/nothing.wav"); code != 404 {
		t.Fatalf("an unknown stream: %d", code)
	}
}

func TestMusicListingStaysInTheFolder(t *testing.T) {
	r := startPlayback(t, nil)
	writeTrack(t, filepath.Join(r.music, "Album", "song.wav"), 1)
	_, out := r.do("GET", "/api/music", "")
	es := out["entries"].([]any)
	if len(es) != 1 || es[0].(map[string]any)["name"] != "Album" {
		t.Fatalf("top %v", out)
	}
	_, out = r.do("GET", "/api/music?path=Album", "")
	if es := out["entries"].([]any); len(es) != 1 || es[0].(map[string]any)["path"] != "Album/song.wav" {
		t.Fatalf("album %v", out)
	}
	for _, p := range []string{"..", "../..", "/etc", "Album/../.."} {
		if code, _ := r.do("GET", "/api/music?path="+p, ""); code != 400 {
			t.Errorf("path %q: %d", p, code)
		}
	}
}

// writeTrack writes seconds of stereo pink-ish noise as a 48 kHz WAV.
func writeTrack(t *testing.T, path string, seconds float64) {
	t.Helper()
	n := int(seconds * 48000)
	rng := rand.New(rand.NewPCG(9, 9))
	l, rr := make([]float64, n), make([]float64, n)
	var b0, b1 float64
	for i := range l {
		w := rng.NormFloat64()
		b0 = 0.99*b0 + 0.1*w
		b1 = 0.6*b1 + 0.5*w
		l[i] = 0.05 * (b0 + b1 + 0.2*w)
		rr[i] = 0.05 * (b0 + b1 - 0.2*w)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, wavio.EncodePCM24(48000, l, rr), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCaptureDevicesAndTest(t *testing.T) {
	r := startPlayback(t, func(c *gateway.Config, _ *fakeStreamer) { c.HostName = "Alex's Mac mini" })
	_, out := r.do("GET", "/api/capture/devices", "")
	if d, _ := out["device"].(map[string]any); d == nil || !strings.Contains(d["name"].(string), "Umik") {
		t.Fatalf("devices %v", out)
	}
	// The page names the computer the gateway records on: the mic may be on another one.
	if out["host"] != "Alex's Mac mini" {
		t.Fatalf("host %v, want the gateway computer's name", out["host"])
	}
	r.mic.Fill = nil // silence: what macOS gives a process without microphone permission, and a muted input anywhere
	code, out := r.do("POST", "/api/capture/test", `{"seconds":0.5}`)
	// The error says what it is and goes on to what to do about it, which is the system's (internal/capture).
	if code != 503 || !strings.Contains(fmt.Sprint(out["error"]), "digital silence: ") {
		t.Fatalf("silent capture: %d %v", code, out)
	}
	h := start(t)
	if code, out := h.do("POST", "/api/capture/test", `{}`); code != 503 {
		t.Fatalf("no capture configured: %d %v", code, out)
	}
}
