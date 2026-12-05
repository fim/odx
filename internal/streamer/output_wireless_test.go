package streamer

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakePlayer stands in for the DEQX's Volumio.
type fakePlayer struct {
	mu      sync.Mutex
	plays   []string
	stops   []string
	at      func() time.Duration // its position; nil: not playing
	onPlay  func(url string)
	onStop  func() // called inside Stop, before it returns
	refuse  error
	playing string
}

func (p *fakePlayer) Play(_ context.Context, _ string, url string) error {
	p.mu.Lock()
	p.plays = append(p.plays, url)
	refuse, onPlay := p.refuse, p.onPlay
	if refuse == nil {
		p.playing = url
	}
	p.mu.Unlock()
	if refuse == nil && onPlay != nil {
		go onPlay(url)
	}
	return refuse
}

func (p *fakePlayer) Position(_ context.Context, url string) (bool, time.Duration, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.at == nil || p.playing != url {
		return false, 0, nil
	}
	return true, p.at(), nil
}

func (p *fakePlayer) Stop(_ context.Context, url string) error {
	p.mu.Lock()
	p.stops = append(p.stops, url)
	onStop := p.onStop
	p.mu.Unlock()
	if onStop != nil {
		onStop()
	}
	return nil
}

func (p *fakePlayer) counts() (plays, stops int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.plays), len(p.stops)
}

type wirelessRig struct {
	t   *testing.T
	w   *Wireless
	srv *httptest.Server
}

func newWirelessRig(t *testing.T, cfg WirelessConfig) *wirelessRig {
	t.Helper()
	r := &wirelessRig{t: t}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/streamer/live.wav", func(rw http.ResponseWriter, req *http.Request) { r.w.ServeStream(rw, req, "wav") })
	mux.HandleFunc("GET /api/streamer/live.flac", func(rw http.ResponseWriter, req *http.Request) { r.w.ServeStream(rw, req, "flac") })
	r.srv = httptest.NewServer(mux)
	if cfg.URL == nil {
		cfg.URL = func(_ context.Context, kind string) (string, error) {
			return r.srv.URL + "/api/streamer/live." + kind, nil
		}
	}
	if cfg.Tick == 0 {
		cfg.Tick = 5 * time.Millisecond
	}
	for _, d := range []*time.Duration{&cfg.Lead, &cfg.Trail, &cfg.Buffered} {
		if *d == 0 {
			*d = -1 // none, unless the test sets one
		}
	}
	r.w = NewWireless(cfg)
	t.Cleanup(func() { r.w.Close(); r.srv.Close() })
	return r
}

// listener is a client of the stream, collecting what it is sent.
type listener struct {
	mu    sync.Mutex
	data  []byte
	ended bool
	resp  *http.Response
}

func (r *wirelessRig) listen(kind string) *listener {
	r.t.Helper()
	resp, err := http.Get(r.srv.URL + "/api/streamer/live." + kind)
	if err != nil {
		r.t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		r.t.Fatalf("live.%s: HTTP %d", kind, resp.StatusCode)
	}
	l := &listener{resp: resp}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := resp.Body.Read(buf)
			l.mu.Lock()
			l.data = append(l.data, buf[:n]...)
			if err != nil {
				l.ended = true
			}
			l.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	r.t.Cleanup(func() { resp.Body.Close() })
	return l
}

func (l *listener) bytes() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return bytes.Clone(l.data)
}

func (l *listener) over() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ended
}

// audio is the WAV stream's samples (24-bit, as int32 left-justified) after the header.
func (l *listener) audio() []int32 {
	b := l.bytes()
	if len(b) < 44 {
		return nil
	}
	b = b[44:]
	out := make([]int32, len(b)/3)
	for i := range out {
		out[i] = int32(uint32(b[3*i])<<8 | uint32(b[3*i+1])<<16 | uint32(b[3*i+2])<<24)
	}
	return out
}

// firstSound is the index of the first non-zero sample, or -1.
func firstSound(a []int32) int {
	for i, v := range a {
		if v != 0 {
			return i
		}
	}
	return -1
}

func TestTheLiveStreamIsAnEndlessWAVThatStaysSilentWhenNothingPlays(t *testing.T) {
	r := newWirelessRig(t, WirelessConfig{})
	l := r.listen("wav")
	start := time.Now()
	eventually(t, "silence arrives", func() bool { return len(l.audio()) >= 2*4410 }) // 100 ms
	if d := time.Since(start); d < 60*time.Millisecond {
		t.Fatalf("100 ms of stream came in %v: it is not paced", d)
	}
	b := l.bytes()
	if string(b[:4]) != "RIFF" || binary.LittleEndian.Uint32(b[4:]) != 0xFFFFFFFF || binary.LittleEndian.Uint32(b[40:]) != 0xFFFFFFFF {
		t.Fatalf("header % x", b[:44])
	}
	if rate, bits, ch := binary.LittleEndian.Uint32(b[24:]), binary.LittleEndian.Uint16(b[34:]), binary.LittleEndian.Uint16(b[22:]); rate != 44100 || bits != 24 || ch != 2 {
		t.Fatalf("format %d Hz %d bit %d ch", rate, bits, ch)
	}
	if firstSound(l.audio()) != -1 {
		t.Fatal("sound with nothing playing")
	}
	if l.resp.Header.Get("Content-Type") != "audio/wav" || l.over() {
		t.Fatalf("type %q, ended %v", l.resp.Header.Get("Content-Type"), l.over())
	}
}

func TestTheStreamerIsToldToPlayAndHearsTheTrackFromItsFirstSample(t *testing.T) {
	var r *wirelessRig
	var l *listener
	var lmu sync.Mutex
	// The fake streamer fetches the URL it is given 80 ms later, as a real one takes its time.
	p := &fakePlayer{onPlay: func(url string) {
		time.Sleep(80 * time.Millisecond)
		lmu.Lock()
		l = r.listen("wav")
		lmu.Unlock()
	}}
	r = newWirelessRig(t, WirelessConfig{Player: p, Lead: 50 * time.Millisecond})
	if st := r.w.State(context.Background()); !st.Available || st.Playing || !strings.HasSuffix(st.URL, "/api/streamer/live.wav") {
		t.Fatalf("before: %+v", st)
	}
	if err := r.w.Start(cd); err != nil {
		t.Fatal(err)
	}
	want := pcm(1000, 4410) // 100 ms, written at once: the output holds it until the streamer is there
	done := make(chan error, 1)
	go func() { _, err := r.w.Write(want); done <- err }()
	eventually(t, "the streamer is told", func() bool { n, _ := p.counts(); return n == 1 })
	if p.plays[0] != r.srv.URL+"/api/streamer/live.wav" {
		t.Fatalf("told to play %q", p.plays[0])
	}
	eventually(t, "the track arrives", func() bool {
		lmu.Lock()
		defer lmu.Unlock()
		return l != nil && len(l.audio()) >= firstSound(l.audio())+2*4410 && firstSound(l.audio()) >= 0
	})
	a := l.audio()
	first := firstSound(a)
	// 50 ms of lead silence came first (the DEQX swallows a stream's start), then the track from its first frame.
	if first < 2*2205 || first > 2*2205+2*800 {
		t.Fatalf("the track starts %d samples in; the lead is 4410", first)
	}
	for i := 0; i < 4410; i++ {
		if a[first+2*i] != int32(1000+i)<<8 || a[first+2*i+1] != -int32(1000+i)<<8 {
			t.Fatalf("frame %d: %d %d", i, a[first+2*i], a[first+2*i+1])
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if st := r.w.State(context.Background()); !st.Playing || st.Error != "" {
		t.Fatalf("playing: %+v", st)
	}
	// A pause: nothing is written, and the stream goes on, silent.
	n := len(l.audio())
	eventually(t, "silence follows", func() bool { return len(l.audio()) > n+2*2205 })
	if l.over() {
		t.Fatal("the stream ended when the audio paused")
	}
}

func TestARateChangeEndsTheStreamAndTheStreamerIsToldAgain(t *testing.T) {
	p := &fakePlayer{}
	r := newWirelessRig(t, WirelessConfig{Player: p, Poll: 10 * time.Millisecond})
	r.w.Start(cd)
	connected := time.Now()
	l := r.listen("wav")
	p.mu.Lock()
	p.at = func() time.Duration { return time.Since(connected) - 100*time.Millisecond } // the streamer says it is playing the stream
	p.mu.Unlock()
	r.w.Write(pcm(1, 441))
	eventually(t, "sound", func() bool { return firstSound(l.audio()) >= 0 })
	eventually(t, "the streamer's position confirms it", func() bool { return r.w.State(context.Background()).DelayMeasured })
	// Same rate again (the next session): the streamer plays on, and is not told again.
	r.w.Stop()
	r.w.Start(cd)
	time.Sleep(30 * time.Millisecond)
	if n, _ := p.counts(); n != 1 || l.over() {
		t.Fatalf("same rate: %d plays, stream ended %v", n, l.over())
	}
	r.w.Stop()
	if err := r.w.Start(Format{Rate: 96000, Channels: 2, Bits: 24}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the 44.1 kHz stream ends", l.over)
	eventually(t, "the streamer is told to fetch the new one", func() bool { n, _ := p.counts(); return n == 2 })
	l2 := r.listen("wav")
	eventually(t, "the new stream's header", func() bool { return len(l2.bytes()) >= 44 })
	if rate := binary.LittleEndian.Uint32(l2.bytes()[24:]); rate != 96000 {
		t.Fatalf("new stream at %d Hz", rate)
	}
}

// From review: some other client of the stream (a browser tab left on live.wav) is not the DEQX's streamer. Unless
// the streamer's own position has confirmed that it is fetching, the next start tells it to play: otherwise nothing
// would be heard and nothing would say so.
func TestAClientThatIsNotTheStreamerDoesNotCountAsTheStreamerListening(t *testing.T) {
	p := &fakePlayer{} // never reports a position: it is not playing the stream
	r := newWirelessRig(t, WirelessConfig{Player: p})
	r.w.Start(cd)
	r.listen("wav") // a browser tab
	eventually(t, "told once", func() bool { n, _ := p.counts(); return n == 1 })
	r.w.Stop()
	r.w.Start(cd)
	eventually(t, "told again for the next session", func() bool { n, _ := p.counts(); return n == 2 })
}

func TestTheStreamerIsStoppedOnceTheLastAudioHasPlayedUnlessPlaybackGoesOn(t *testing.T) {
	p := &fakePlayer{}
	r := newWirelessRig(t, WirelessConfig{Player: p, Trail: 100 * time.Millisecond})
	r.w.Start(cd)
	eventually(t, "told", func() bool { n, _ := p.counts(); return n == 1 })
	r.w.Stop()
	r.w.Start(cd) // the next track's session, at once
	time.Sleep(700 * time.Millisecond)
	if _, stops := p.counts(); stops != 0 {
		t.Fatal("the streamer was stopped although playback went on")
	}
	r.w.Stop()
	if _, stops := p.counts(); stops != 0 {
		t.Fatal("the streamer was stopped at once: what it holds would be cut")
	}
	eventually(t, "the streamer is stopped", func() bool { _, stops := p.counts(); return stops == 1 })
	if p.stops[0] != p.plays[0] {
		t.Fatalf("stopped %q", p.stops[0])
	}
}

func TestSeveralClientsAndAStuckOne(t *testing.T) {
	r := newWirelessRig(t, WirelessConfig{})
	a, b := r.listen("wav"), r.listen("wav")
	// A client that connects and never reads.
	stuck, err := http.Get(r.srv.URL + "/api/streamer/live.wav")
	if err != nil {
		t.Fatal(err)
	}
	defer stuck.Body.Close()
	eventually(t, "three clients", func() bool { return r.w.Clients() == 3 })
	r.w.Start(cd)
	go r.w.Write(pcm(1, 4410))
	eventually(t, "both hear it", func() bool { return firstSound(a.audio()) >= 0 && firstSound(b.audio()) >= 0 })
	if r.w.Delay() > time.Second {
		t.Fatalf("delay %v", r.w.Delay())
	}
}

func TestTheStreamersBufferIsMeasuredFromItsPosition(t *testing.T) {
	p := &fakePlayer{}
	r := newWirelessRig(t, WirelessConfig{Player: p, Poll: 20 * time.Millisecond, Buffered: 3 * time.Second, Trail: 500 * time.Millisecond})
	r.w.Start(cd)
	if st := r.w.State(context.Background()); st.DelayMeasured || st.DelayMs != 3500 {
		t.Fatalf("assumed: %+v", st)
	}
	connected := time.Now()
	r.listen("wav")
	// The streamer started playing 300 ms after it connected: it holds 300 ms.
	p.mu.Lock()
	p.at = func() time.Duration { return time.Since(connected) - 300*time.Millisecond }
	p.mu.Unlock()
	eventually(t, "measured", func() bool {
		st := r.w.State(context.Background())
		return st.DelayMeasured && st.DelayMs > 700 && st.DelayMs < 950
	})
}

func TestARefusedPlayIsReported(t *testing.T) {
	p := &fakePlayer{refuse: io.ErrUnexpectedEOF}
	r := newWirelessRig(t, WirelessConfig{Player: p})
	r.w.Start(cd)
	eventually(t, "the error shows", func() bool { return strings.Contains(r.w.State(context.Background()).Error, "did not take the stream") })
}

func TestWithoutAStreamerTheStreamIsStillServed(t *testing.T) {
	r := newWirelessRig(t, WirelessConfig{ConnectWait: 30 * time.Millisecond})
	if st := r.w.State(context.Background()); st.Available || st.URL == "" || st.Error == "" {
		t.Fatalf("%+v", st)
	}
	r.w.Start(cd)
	done := make(chan struct{})
	go func() { // nobody listens: after ConnectWait the audio flows anyway, at its own pace
		r.w.Write(pcm(1, 22050))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the writer stayed blocked with no client")
	}
	if err := r.w.Stop(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.w.Write(pcm(0, 1)); err == nil {
		t.Fatal("write after stop")
	}
}

func TestTheFLACStreamGoesThroughTheEncoder(t *testing.T) {
	var got Format
	enc := func(_ context.Context, f Format, w io.Writer) (io.WriteCloser, error) {
		got = f
		w.Write([]byte("fLaC"))
		return nopWriteCloser{w}, nil
	}
	r := newWirelessRig(t, WirelessConfig{FLAC: enc})
	if r.w.Kind() != "flac" {
		t.Fatalf("kind %q", r.w.Kind())
	}
	r.w.Start(Format{Rate: 48000, Channels: 2, Bits: 24})
	l := r.listen("flac")
	go r.w.Write(pcm(77, 480))
	eventually(t, "encoded bytes", func() bool { return bytes.Contains(l.bytes(), pcm(77, 480)) })
	if got.Rate != 48000 || !bytes.HasPrefix(l.bytes(), []byte("fLaC")) || l.resp.Header.Get("Content-Type") != "audio/flac" {
		t.Fatalf("format %+v, starts % x", got, l.bytes()[:4])
	}
	// Without an encoder there is no FLAC stream, and it says why.
	r2 := newWirelessRig(t, WirelessConfig{})
	resp, _ := http.Get(r2.srv.URL + "/api/streamer/live.flac")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("no encoder: HTTP %d", resp.StatusCode)
	}
	resp.Body.Close()
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// With the real ffmpeg (skipped when there is none): the FLAC encoder's stream decodes back to the same 24-bit
// samples. Both children read and write pipes only; nothing is played.
func TestRealFFmpegFLACIsLossless(t *testing.T) {
	bin, err := FindFFmpeg("")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	var flac bytes.Buffer
	f := Format{Rate: 48000, Channels: 2, Bits: 24}
	enc, err := FFmpegFLAC(bin)(context.Background(), f, &flac)
	if err != nil {
		t.Fatal(err)
	}
	want := pcm(-2000, 9600)
	if _, err := enc.Write(want); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(flac.Bytes(), []byte("fLaC")) {
		t.Fatalf("not FLAC: % x", flac.Bytes()[:min(8, flac.Len())])
	}
	got, rd, err := (&FFmpegDecoder{Bin: bin}).Decode(context.Background(), &flac, "flac", Format{})
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	out, _ := io.ReadAll(rd)
	if got != f || !bytes.Equal(out, want) {
		t.Fatalf("round trip: %+v, %d bytes (want %d), equal %v", got, len(out), len(want), bytes.Equal(out, want))
	}
}

// A streamer that connects only after ConnectWait (the audio has been flowing to nobody) still gets the lead silence
// first: the DEQX swallows the start of whatever its streamer begins to play, and the gateway holds the unit's
// volume through that silence, so it must exist whenever the streamer arrives. HoldUntil says when it ends.
func TestAStreamerThatConnectsLateStillGetsTheLeadSilence(t *testing.T) {
	var r *wirelessRig
	var l *listener
	var lmu sync.Mutex
	p := &fakePlayer{onPlay: func(string) {
		time.Sleep(200 * time.Millisecond) // past ConnectWait
		lmu.Lock()
		l = r.listen("wav")
		lmu.Unlock()
	}}
	r = newWirelessRig(t, WirelessConfig{Player: p, Lead: 150 * time.Millisecond, ConnectWait: 60 * time.Millisecond})
	if err := r.w.Start(cd); err != nil {
		t.Fatal(err)
	}
	if _, connected := holdUntil(r.w); connected {
		t.Fatal("counted as connected before it connected")
	}
	stop := make(chan struct{})
	defer close(stop)
	go func() { // sound, continuously
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := r.w.Write(pcm(1000, 441)); err != nil {
				return
			}
		}
	}()
	eventually(t, "the late streamer hears sound", func() bool {
		lmu.Lock()
		defer lmu.Unlock()
		return l != nil && firstSound(l.audio()) >= 0
	})
	lmu.Lock()
	first := firstSound(l.audio())
	lmu.Unlock()
	if lead := 2 * 44100 * 150 / 1000; first < lead*8/10 {
		t.Fatalf("sound %d samples after it connected: want about %d of silence first", first, lead)
	}
	if until, connected := holdUntil(r.w); !connected || time.Until(until) > 150*time.Millisecond {
		t.Fatalf("after it connected: until %v from now, connected %v", time.Until(until), connected)
	}
}

// The streamer is not told to play a stream that is no longer wanted: the output was stopped (or switched away)
// while the gateway was still finding its own address for it.
func TestTheStreamerIsNotToldToPlayAStreamThatWasStoppedMeanwhile(t *testing.T) {
	p := &fakePlayer{}
	release := make(chan struct{})
	r := newWirelessRig(t, WirelessConfig{Player: p})
	url := r.w.cfg.URL
	r.w.cfg.URL = func(ctx context.Context, kind string) (string, error) { <-release; return url(ctx, kind) }
	if err := r.w.Start(cd); err != nil {
		t.Fatal(err)
	}
	if err := r.w.Stop(); err != nil {
		t.Fatal(err)
	}
	close(release)
	time.Sleep(150 * time.Millisecond)
	if n, _ := p.counts(); n != 0 {
		t.Fatalf("told to play %d times after the output stopped", n)
	}
}

// From review: the streamer's position is coarse and jitters, and every upward jump of the measured buffer over
// 150 ms made the live measurement's reference insert silence (it never takes any back), so the reference drifted
// later through a run. The buffer reported is the median of the last readings: one stray reading moves nothing.
func TestTheMeasuredBufferIgnoresAStrayPositionReading(t *testing.T) {
	p := &fakePlayer{}
	r := newWirelessRig(t, WirelessConfig{Player: p, Poll: 10 * time.Millisecond, Buffered: 3 * time.Second})
	r.w.Start(cd)
	connected := time.Now()
	r.listen("wav")
	var n int
	p.mu.Lock()
	p.at = func() time.Duration { // every fifth reading is 400 ms behind: the streamer's clock hiccups
		n++
		at := time.Since(connected) - 300*time.Millisecond
		if n%5 == 0 {
			at -= 400 * time.Millisecond
		}
		return at
	}
	p.mu.Unlock()
	eventually(t, "measured", func() bool { return r.w.State(context.Background()).DelayMeasured })
	time.Sleep(100 * time.Millisecond) // readings settle
	lo, hi := int64(1<<62), int64(0)
	for i := 0; i < 40; i++ {
		d := r.w.State(context.Background()).DelayMs
		lo, hi = min(lo, d), max(hi, d)
		time.Sleep(10 * time.Millisecond)
	}
	if hi-lo > 150 {
		t.Fatalf("the reported delay moved between %d and %d ms with one stray reading in five", lo, hi)
	}
}

// From the second review: when the streamer is told to play again (a new session at the same rate before its
// position had confirmed it), the connection it had does not count: HoldUntil must say "not connected" until it
// connects for THIS start, or the gateway's hold on the unit's volume ends before the streamer has even restarted.
func TestAStreamerToldAgainIsNotConnectedUntilItConnectsAgain(t *testing.T) {
	p := &fakePlayer{} // reports no position: never confirmed
	r := newWirelessRig(t, WirelessConfig{Player: p, Lead: 100 * time.Millisecond})
	r.w.Start(cd)
	r.listen("wav") // it connects for the first start
	eventually(t, "connected", func() bool { _, c := holdUntil(r.w); return c })
	r.w.Stop()
	r.w.Start(cd) // the next session: unconfirmed, so it is told again
	eventually(t, "told again", func() bool { n, _ := p.counts(); return n == 2 })
	if until, connected := holdUntil(r.w); connected {
		t.Fatalf("still counted as connected (lead ends in %v) though it was just told to play again", time.Until(until))
	}
	r.listen("wav") // it fetches the stream for this start
	eventually(t, "connected again", func() bool { _, c := holdUntil(r.w); return c })
	if until, _ := holdUntil(r.w); time.Until(until) < 40*time.Millisecond {
		t.Fatalf("the lead for the new connection ends in %v, want about 100 ms", time.Until(until))
	}
}

// From the second review: only the DEQX's streamer counts as the streamer. A browser tab or any LAN host that
// fetches the stream first must not make the output believe the streamer has connected.
func TestOnlyTheStreamersOwnAddressCountsAsItsConnection(t *testing.T) {
	p := &fakePlayer{}
	r := newWirelessRig(t, WirelessConfig{Player: p, Lead: 50 * time.Millisecond,
		IsPlayer: func(remote string) bool { return remote == "192.0.2.7" }}) // the test's own client is 127.0.0.1: not it
	r.w.Start(cd)
	r.listen("wav")
	time.Sleep(80 * time.Millisecond)
	if _, connected := holdUntil(r.w); connected {
		t.Fatal("a client that is not the streamer counted as the streamer's connection")
	}
	if st := r.w.State(context.Background()); st.Playing {
		t.Fatalf("reported as playing on the streamer: %+v", st)
	}
}

// holdUntil is the old question in terms of Player: when the lead of the streamer's current connection ends.
func holdUntil(w *Wireless) (time.Time, bool) {
	_, joined, connected := w.Player()
	if !connected {
		return time.Time{}, false
	}
	return joined.Add(w.Lead()), true
}

// soundFor writes sound to the output until stop is closed.
func soundFor(r *wirelessRig, stop <-chan struct{}) {
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := r.w.Write(pcm(1000, 441)); err != nil {
				return
			}
		}
	}()
}

// The gate (third review): when the gateway holds the unit's volume against the streamer's own, the streamer hears
// SILENCE until that hold has vouched for the volume and released this very connection. No hold, a failed hold, a
// hold that missed the connection: silence, however long. Music at a volume nobody vouched for cannot happen.
func TestAGatedStreamerHearsSilenceUntilItsConnectionIsReleased(t *testing.T) {
	var mu sync.Mutex
	var joins []int
	p := &fakePlayer{}
	r := newWirelessRig(t, WirelessConfig{Player: p, Lead: 60 * time.Millisecond, ConnectWait: 80 * time.Millisecond,
		OnPlayerJoin: func(seq int) { mu.Lock(); joins = append(joins, seq); mu.Unlock() }})
	r.w.Start(cd)
	stop := make(chan struct{})
	defer close(stop)
	soundFor(r, stop)
	l := r.listen("wav")
	eventually(t, "the gateway is told the streamer connected", func() bool { mu.Lock(); defer mu.Unlock(); return len(joins) == 1 })
	time.Sleep(400 * time.Millisecond) // far past the lead and ConnectWait
	if i := firstSound(l.audio()); i >= 0 {
		t.Fatalf("the streamer heard sound %d samples in, with nobody having released its connection", i)
	}
	if len(l.audio()) < 2*44100/5 {
		t.Fatalf("only %d samples of silence in 400 ms: the stream stalled", len(l.audio()))
	}
	mu.Lock()
	seq := joins[0]
	mu.Unlock()
	r.w.Release(seq + 7) // some other connection's release changes nothing
	time.Sleep(100 * time.Millisecond)
	if firstSound(l.audio()) >= 0 {
		t.Fatal("a release for another connection opened this one")
	}
	r.w.Release(seq)
	eventually(t, "sound after the release", func() bool { return firstSound(l.audio()) >= 0 })
}

// A streamer that drops and connects again is a new connection: silent until released anew, and the gateway is
// told of it (its volume may have been pushed again).
func TestAStreamerThatReconnectsIsSilentUntilReleasedAgain(t *testing.T) {
	var mu sync.Mutex
	var joins []int
	p := &fakePlayer{}
	r := newWirelessRig(t, WirelessConfig{Player: p, Lead: 20 * time.Millisecond,
		OnPlayerJoin: func(seq int) { mu.Lock(); joins = append(joins, seq); mu.Unlock() }})
	r.w.Start(cd)
	stop := make(chan struct{})
	defer close(stop)
	soundFor(r, stop)
	l := r.listen("wav")
	eventually(t, "joined", func() bool { mu.Lock(); defer mu.Unlock(); return len(joins) == 1 })
	mu.Lock()
	first := joins[0]
	mu.Unlock()
	r.w.Release(first)
	eventually(t, "sound", func() bool { return firstSound(l.audio()) >= 0 })
	l.resp.Body.Close() // it drops
	eventually(t, "gone", func() bool { _, _, c := r.w.Player(); return !c })
	l2 := r.listen("wav") // and comes back
	eventually(t, "joined again", func() bool { mu.Lock(); defer mu.Unlock(); return len(joins) == 2 })
	time.Sleep(200 * time.Millisecond)
	if i := firstSound(l2.audio()); i >= 0 {
		t.Fatalf("the reconnected streamer heard sound %d samples in before being released", i)
	}
	r.w.Release(first) // the old connection's release
	time.Sleep(80 * time.Millisecond)
	if firstSound(l2.audio()) >= 0 {
		t.Fatal("the old connection's release opened the new one")
	}
	mu.Lock()
	second := joins[1]
	mu.Unlock()
	r.w.Release(second)
	eventually(t, "sound again", func() bool { return firstSound(l2.audio()) >= 0 })
}

// While the gate is shut the source is not stalled for ever: once nobody released within ConnectWait the audio is
// let go (to nobody), so a front end's writes return.
func TestAShutGateDoesNotStallTheSourceForEver(t *testing.T) {
	p := &fakePlayer{}
	r := newWirelessRig(t, WirelessConfig{Player: p, Lead: 20 * time.Millisecond, ConnectWait: 60 * time.Millisecond, OnPlayerJoin: func(int) {}})
	r.w.Start(cd)
	l := r.listen("wav")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 400; i++ { // 4 s of audio: far more than the output holds
			if _, err := r.w.Write(pcm(1000, 441)); err != nil {
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("the source's writes never returned with the gate shut")
	}
	if i := firstSound(l.audio()); i >= 0 {
		t.Fatalf("the unreleased streamer heard sound %d samples in", i)
	}
}

// From the fourth review: the streamer reconnecting while its old connection is still on the books (no FIN yet) is
// a NEW connection: it becomes the one that counts, starts on its own lead, is called out and hears silence until
// released for itself; the old one is closed. Before, the second connection was never gated and heard what the
// first was released for.
func TestASecondConnectionFromTheStreamerIsGatedAnewAndReplacesTheFirst(t *testing.T) {
	var mu sync.Mutex
	var joins []int
	p := &fakePlayer{}
	r := newWirelessRig(t, WirelessConfig{Player: p, Lead: 20 * time.Millisecond,
		OnPlayerJoin: func(seq int) { mu.Lock(); joins = append(joins, seq); mu.Unlock() }})
	r.w.Start(cd)
	stop := make(chan struct{})
	defer close(stop)
	soundFor(r, stop)
	a := r.listen("wav")
	eventually(t, "first joined", func() bool { mu.Lock(); defer mu.Unlock(); return len(joins) == 1 })
	mu.Lock()
	first := joins[0]
	mu.Unlock()
	r.w.Release(first)
	eventually(t, "the first hears sound", func() bool { return firstSound(a.audio()) >= 0 })
	b := r.listen("wav") // the streamer again, the first still connected
	eventually(t, "the second is called out", func() bool { mu.Lock(); defer mu.Unlock(); return len(joins) == 2 })
	time.Sleep(200 * time.Millisecond)
	if i := firstSound(b.audio()); i >= 0 {
		t.Fatalf("the second connection heard sound %d samples in, released by nobody", i)
	}
	eventually(t, "the first connection is closed", a.over)
	mu.Lock()
	second := joins[1]
	mu.Unlock()
	if seq, _, connected := r.w.Player(); !connected || seq != second {
		t.Fatalf("the connection that counts is %d (connected %v), want the second, %d", seq, connected, second)
	}
	r.w.Release(second)
	eventually(t, "the second hears sound once released", func() bool { return firstSound(b.audio()) >= 0 })
}

// From the fourth review: the streamer fetching the stream while nothing is being played to it (someone pressed
// play on the gateway's entry in the streamer's own app) is called out too: it hears silence, and the gateway must
// know, because its volume push comes all the same.
func TestTheStreamerConnectingWhileNothingPlaysIsCalledOutAndHearsSilence(t *testing.T) {
	var mu sync.Mutex
	var joins []int
	r := newWirelessRig(t, WirelessConfig{Player: &fakePlayer{}, Lead: 20 * time.Millisecond,
		OnPlayerJoin: func(seq int) { mu.Lock(); joins = append(joins, seq); mu.Unlock() }})
	l := r.listen("wav") // not started
	eventually(t, "called out", func() bool { mu.Lock(); defer mu.Unlock(); return len(joins) == 1 })
	if _, _, connected := r.w.Player(); connected {
		t.Fatal("counted as the playing connection with nothing started")
	}
	mu.Lock()
	seq := joins[0]
	mu.Unlock()
	r.w.Release(seq) // cannot open anything
	time.Sleep(100 * time.Millisecond)
	if firstSound(l.audio()) >= 0 {
		t.Fatal("sound with nothing started")
	}
}

// From the fourth review: the stop owed for a finished session can land just after the next session started and
// judged the streamer still listening. The streamer is then stopped with nobody telling it to play again: silence
// for the whole session. A stop that finds the output started again has the streamer told anew.
func TestAStopThatLandsAfterTheNextStartHasTheStreamerToldAgain(t *testing.T) {
	p := &fakePlayer{}
	r := newWirelessRig(t, WirelessConfig{Player: p, Poll: 10 * time.Millisecond})
	r.w.Start(cd)
	connected := time.Now()
	r.listen("wav")
	p.mu.Lock()
	p.at = func() time.Duration { return time.Since(connected) - 100*time.Millisecond }
	p.onStop = func() { // the next session starts while the stop is on its way
		p.mu.Lock()
		p.onStop = nil
		p.mu.Unlock()
		r.w.Start(cd)
	}
	p.mu.Unlock()
	eventually(t, "confirmed", func() bool { return r.w.State(context.Background()).DelayMeasured })
	r.w.Stop()
	eventually(t, "the streamer is told to play again", func() bool { n, _ := p.counts(); return n == 2 })
}

// Seen live (2026-11-14): the streamer's position jitters by ±100 ms or more from one reading to the next, so even a
// median of seven moved the delay every couple of seconds. Every move shifts the live measurement's reference
// against the recording (and a move ahead inserts silence), which ruined its coherence. Once measured, the delay
// holds; only a real change (far beyond the jitter) moves it.
func TestTheMeasuredDelayHoldsThroughJitterAndFollowsARealChange(t *testing.T) {
	p := &fakePlayer{}
	r := newWirelessRig(t, WirelessConfig{Player: p, Poll: 5 * time.Millisecond, Buffered: 3 * time.Second})
	r.w.Start(cd)
	connected := time.Now()
	r.listen("wav")
	var mu sync.Mutex
	var n int
	extra := time.Duration(0)
	p.mu.Lock()
	p.at = func() time.Duration { // jitter of up to ±150 ms, in no particular order
		mu.Lock()
		defer mu.Unlock()
		n++
		j := time.Duration((n*7919)%301-150) * time.Millisecond
		return time.Since(connected) - 2*time.Second - extra + j
	}
	p.mu.Unlock()
	eventually(t, "measured", func() bool { return r.w.State(context.Background()).DelayMeasured })
	time.Sleep(100 * time.Millisecond)
	lo, hi := int64(1<<62), int64(0)
	for i := 0; i < 60; i++ {
		d := r.w.State(context.Background()).DelayMs
		lo, hi = min(lo, d), max(hi, d)
		time.Sleep(5 * time.Millisecond)
	}
	if hi != lo {
		t.Fatalf("the delay moved between %d and %d ms with nothing but jitter", lo, hi)
	}
	if lo < 1700 || lo > 2300 {
		t.Fatalf("the delay holds at %d ms, want about 2000", lo)
	}
	mu.Lock()
	extra = 1500 * time.Millisecond // the streamer now holds 1.5 s more: a real change
	mu.Unlock()
	eventually(t, "followed", func() bool { d := r.w.State(context.Background()).DelayMs; return d > 3200 && d < 3800 })
}

// Music that arrives slower than it is sent leaves holes of silence in the stream (heard as cutouts). They are
// counted, so a dropout can be told from the source's side or the streamer's.
func TestStarvedAudioIsCountedAsUnderruns(t *testing.T) {
	r := newWirelessRig(t, WirelessConfig{})
	r.w.Start(cd)
	r.listen("wav")
	if _, err := r.w.Write(make([]byte, 8*4410)); err != nil { // 100 ms, then nothing while the track goes on
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // the 100 ms play out, then 200 ms dry
	r.w.Write(make([]byte, 8*441))     // the music comes back: the dry spell before it was a cutout
	eventually(t, "underrun counted", func() bool { return r.w.State(context.Background()).UnderrunMs >= 100 })
	r.w.Stop() // a track that ended is not an underrun: what plays out after a stop is not counted
	before := r.w.State(context.Background()).UnderrunMs
	time.Sleep(100 * time.Millisecond)
	if after := r.w.State(context.Background()).UnderrunMs; after != before {
		t.Fatalf("underruns went on after the stop: %d → %d ms", before, after)
	}
}

// The silence after the last of the music, before the output is stopped (a track that ended, a queue that ran out)
// is no cutout: only a dry spell that more audio follows is counted.
func TestTheTailBeforeAStopIsNotAnUnderrun(t *testing.T) {
	r := newWirelessRig(t, WirelessConfig{})
	r.w.Start(cd)
	r.listen("wav")
	r.w.Write(make([]byte, 8*4410))
	time.Sleep(300 * time.Millisecond) // dry for 200 ms and more, then the music ends
	r.w.Stop()
	time.Sleep(50 * time.Millisecond)
	if u := r.w.State(context.Background()).UnderrunMs; u != 0 {
		t.Fatalf("%d ms counted for the silence after the last of the music", u)
	}
}
