package streamer

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeOutput records what the hub does to an output. With gate set, each Write waits for a token (or the gate's
// closing).
type fakeOutput struct {
	mu      sync.Mutex
	events  []string // "start 44100", "stop"
	data    []byte
	gate    chan struct{}
	failN   int // the next failN Starts fail
	delay   time.Duration
	stopped chan struct{}
	// slowStop is how long Stop takes before it acts (a device that is slow to close).
	slowStop time.Duration
}

func (o *fakeOutput) Start(f Format) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.failN > 0 {
		o.failN--
		o.events = append(o.events, "fail")
		return errors.New("device gone")
	}
	o.events = append(o.events, "start "+strconv.Itoa(f.Rate))
	o.stopped = make(chan struct{})
	return nil
}

func (o *fakeOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	gate, stopped := o.gate, o.stopped
	o.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-stopped:
			return 0, io.ErrClosedPipe
		}
	}
	o.mu.Lock()
	o.data = append(o.data, p...)
	o.mu.Unlock()
	return len(p), nil
}

func (o *fakeOutput) Delay() time.Duration { return o.delay }

func (o *fakeOutput) Stop() error {
	time.Sleep(o.slowStop)
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, "stop")
	if o.stopped != nil {
		select {
		case <-o.stopped:
		default:
			close(o.stopped)
		}
	}
	return nil
}

func (o *fakeOutput) got() []byte {
	o.mu.Lock()
	defer o.mu.Unlock()
	return bytes.Clone(o.data)
}

func (o *fakeOutput) log() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.events...)
}

func (o *fakeOutput) last() string {
	ev := o.log()
	if len(ev) == 0 {
		return ""
	}
	return ev[len(ev)-1]
}

// pcm is n stereo frames counting up from first (left) and down (right).
func pcm(first, n int) []byte {
	b := make([]byte, 8*n)
	for i := 0; i < n; i++ {
		binary.LittleEndian.PutUint32(b[8*i:], uint32(int32(first+i)<<8))
		binary.LittleEndian.PutUint32(b[8*i+4:], uint32(int32(-(first+i))<<8))
	}
	return b
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func newTestHub(t *testing.T, o Output) *Hub {
	t.Helper()
	h := NewHub(HubConfig{})
	if o != nil {
		h.SetOutput("wired", o)
	}
	t.Cleanup(h.Close)
	return h
}

var cd = Format{Rate: 44100, Channels: 2, Bits: 16}

func TestHubPlaysWhatASessionWrites(t *testing.T) {
	out := &fakeOutput{}
	h := newTestHub(t, out)
	s, err := h.Open("squeezebox", "Roon", Controls{})
	if err != nil {
		t.Fatal(err)
	}
	w, err := s.Begin(cd, Meta{Title: "One", Artist: "A", Duration: 3 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	want := pcm(1, 5000)
	// An odd split: the hub must reassemble frames across writes.
	if _, err := w.Write(want[:1003]); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(want[1003:]); err != nil {
		t.Fatal(err)
	}
	eventually(t, "all frames at the output", func() bool { return len(out.got()) == len(want) })
	if !bytes.Equal(out.got(), want) {
		t.Fatal("the output got different bytes: the hub must not alter the samples")
	}
	if ev := out.log(); len(ev) != 1 || ev[0] != "start 44100" {
		t.Fatalf("events %v", ev)
	}
	eventually(t, "the count follows", func() bool { f, _ := s.Played(); return f == 5000 })
	if _, at := s.Played(); at.IsZero() {
		t.Fatal("no time for the last frame")
	}
	st := h.State()
	if st.Session == nil || st.Session.Source != "squeezebox" || st.Session.Controller != "Roon" || st.Session.Meta.Title != "One" ||
		st.Session.Meta.DurationMs != 180000 || st.Session.Format != cd || st.Session.State != "playing" {
		t.Fatalf("state %+v", st.Session)
	}
	if st.Session.PositionMs != 5000*1000/44100 {
		t.Fatalf("position %d ms", st.Session.PositionMs)
	}
}

func TestHubRejectsFormatsItCannotPlay(t *testing.T) {
	h := newTestHub(t, &fakeOutput{})
	s, _ := h.Open("upnp", "x", Controls{})
	for _, f := range []Format{{}, {Rate: 44100, Channels: 1, Bits: 16}, {Rate: 384000, Channels: 2, Bits: 24}, {Rate: 48000, Channels: 2, Bits: 20}} {
		if _, err := s.Begin(f, Meta{}); !errors.Is(err, ErrFormat) {
			t.Errorf("Begin(%+v): %v", f, err)
		}
	}
}

func TestTheNewestSourceTakesTheHub(t *testing.T) {
	out := &fakeOutput{gate: make(chan struct{})}
	h := newTestHub(t, out)
	a, _ := h.Open("airplay", "iPhone", Controls{})
	wa, _ := a.Begin(cd, Meta{Title: "old"})
	blocked := make(chan error, 1)
	go func() {
		var err error
		for err == nil { // fills the buffer, then blocks
			_, err = wa.Write(pcm(0, 4410))
		}
		blocked <- err
	}()
	eventually(t, "the buffer fills", func() bool { return a.Buffered() >= 1900*time.Millisecond })
	b, err := h.Open("squeezebox", "Roon", Controls{})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-blocked:
		if !errors.Is(err, ErrPreempted) {
			t.Fatalf("the old writer got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the old writer is still blocked")
	}
	select {
	case <-a.Done():
	default:
		t.Fatal("the old session's Done is open")
	}
	if _, err := a.Begin(cd, Meta{}); !errors.Is(err, ErrPreempted) {
		t.Fatalf("Begin on the old session: %v", err)
	}
	if err := a.Close(); !errors.Is(err, ErrPreempted) {
		t.Fatalf("close: %v", err)
	}
	a.Pause() // harmless
	a.Flush()
	select {
	case <-b.Done():
		t.Fatal("the new session's Done is closed")
	default:
	}
	if st := h.State(); st.Session == nil || st.Session.Controller != "Roon" {
		t.Fatalf("state %+v", st.Session)
	}
	if a.Buffered() != 0 {
		t.Fatalf("the preempted session still holds %v", a.Buffered())
	}
}

func TestTheWriterBlocksAtTwoSecondsBuffered(t *testing.T) {
	out := &fakeOutput{gate: make(chan struct{})}
	h := newTestHub(t, out)
	s, _ := h.Open("upnp", "x", Controls{})
	w, _ := s.Begin(cd, Meta{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 40; i++ { // 4 s of audio
			if _, err := w.Write(pcm(0, 4410)); err != nil {
				return
			}
		}
	}()
	eventually(t, "the buffer fills", func() bool { return s.Buffered() >= 1900*time.Millisecond })
	time.Sleep(50 * time.Millisecond)
	if b := s.Buffered(); b > 2300*time.Millisecond {
		t.Fatalf("buffered %v: the writer was not held back", b)
	}
	select {
	case <-done:
		t.Fatal("4 s were accepted with the output stalled")
	default:
	}
	close(out.gate) // the output runs: everything drains
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the writer never finished")
	}
}

func TestPauseHoldsAndFlushDrops(t *testing.T) {
	out := &fakeOutput{}
	h := newTestHub(t, out)
	s, _ := h.Open("upnp", "x", Controls{})
	w, _ := s.Begin(cd, Meta{})
	s.Pause()
	if _, err := w.Write(pcm(0, 4410)); err != nil {
		t.Fatal(err)
	}
	if st := h.State().Session.State; st != "paused" {
		t.Fatalf("state %q", st)
	}
	time.Sleep(60 * time.Millisecond)
	if n := len(out.got()); n != 0 {
		t.Fatalf("%d bytes played while paused", n)
	}
	if s.Buffered() != 100*time.Millisecond {
		t.Fatalf("buffered %v", s.Buffered())
	}
	s.Flush()
	if s.Buffered() != 0 {
		t.Fatalf("buffered %v after a flush", s.Buffered())
	}
	if _, err := w.Write(pcm(7, 441)); err != nil {
		t.Fatal(err)
	}
	s.Resume()
	eventually(t, "the frames after the flush play", func() bool { return len(out.got()) == 441*8 })
	if !bytes.Equal(out.got(), pcm(7, 441)) {
		t.Fatal("flushed audio was played")
	}
	if st := h.State().Session.State; st != "playing" {
		t.Fatalf("state %q after resume", st)
	}
}

func TestSameFormatJoinsGaplessAndARateChangeRestartsTheOutput(t *testing.T) {
	out := &fakeOutput{}
	h := newTestHub(t, out)
	s, _ := h.Open("squeezebox", "Roon", Controls{})
	w1, _ := s.Begin(cd, Meta{Title: "one"})
	w1.Write(pcm(0, 1000))
	w2, err := s.Begin(cd, Meta{Title: "two"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w1.Write(pcm(0, 10)); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("the first track's writer after the second began: %v", err)
	}
	w2.Write(pcm(1000, 1000))
	eventually(t, "both tracks play", func() bool { return len(out.got()) == 16000 })
	if !bytes.Equal(out.got(), pcm(0, 2000)) {
		t.Fatal("the join is not sample-exact")
	}
	if ev := out.log(); len(ev) != 1 {
		t.Fatalf("the output was restarted between tracks of one format: %v", ev)
	}
	eventually(t, "the second track shows", func() bool { return h.State().Session.Meta.Title == "two" })
	eventually(t, "the second track counts from its own start", func() bool { f, _ := s.Played(); return f == 1000 })
	hi := Format{Rate: 96000, Channels: 2, Bits: 24}
	w3, _ := s.Begin(hi, Meta{Title: "three"})
	w3.Write(pcm(0, 960))
	eventually(t, "the third track plays", func() bool { return len(out.got()) == 16000+960*8 })
	if ev := out.log(); len(ev) != 3 || ev[1] != "stop" || ev[2] != "start 96000" {
		t.Fatalf("events %v", ev)
	}
	eventually(t, "the format shows", func() bool { return h.State().Session.Format == hi })
}

func TestVolumeIsIgnoredOrFollowedDownwardNeverUp(t *testing.T) {
	out := &fakeOutput{}
	h := newTestHub(t, out)
	s, _ := h.Open("airplay", "x", Controls{})
	w, _ := s.Begin(cd, Meta{})
	one := make([]byte, 8)
	binary.LittleEndian.PutUint32(one, uint32(int32(1<<30)))
	binary.LittleEndian.PutUint32(one[4:], uint32(0x80000000)) // the most negative sample
	sample := func(i int) int32 { return int32(binary.LittleEndian.Uint32(out.got()[4*i:])) }
	play := func(n int) {
		t.Helper()
		w.Write(one)
		eventually(t, "frame played", func() bool { return len(out.got()) == 8*n })
	}
	if h.State().Volume.Mode != "fixed" {
		t.Fatalf("default mode %q", h.State().Volume.Mode)
	}
	s.Volume(0.25)
	play(1)
	if sample(0) != 1<<30 || sample(1) != -1<<31 {
		t.Fatalf("fixed mode changed the samples: %d %d", sample(0), sample(1))
	}
	if h.State().Attenuated {
		t.Fatal("fixed mode reports attenuation")
	}
	if err := h.SetVolumeMode("down"); err != nil {
		t.Fatal(err)
	}
	play(2)
	if sample(2) != 1<<28 || sample(3) != -1<<29 {
		t.Fatalf("down mode at 0.25: %d %d", sample(2), sample(3))
	}
	if !h.State().Attenuated {
		t.Fatal("attenuation is not reported")
	}
	s.Volume(7) // a controller asking for more than full scale
	play(3)
	if sample(4) != 1<<30 || sample(5) != -1<<31 {
		t.Fatalf("a level above 1 changed the samples: %d %d", sample(4), sample(5))
	}
	s.Volume(-1)
	play(4)
	if sample(6) != 0 || sample(7) != 0 {
		t.Fatalf("a negative level: %d", sample(6))
	}
	if err := h.SetVolumeMode("up"); err == nil {
		t.Fatal("an unknown mode was accepted")
	}
}

func TestClosePlaysOutThenTheOutputStops(t *testing.T) {
	out := &fakeOutput{gate: make(chan struct{})}
	h := newTestHub(t, out)
	s, _ := h.Open("upnp", "x", Controls{})
	w, _ := s.Begin(cd, Meta{})
	w.Write(pcm(0, 4410))
	w.Close()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if h.State().Session == nil {
		t.Fatal("the session vanished with audio still buffered")
	}
	close(out.gate)
	eventually(t, "buffered audio plays out", func() bool { return len(out.got()) == 4410*8 })
	eventually(t, "the session ends", func() bool { return h.State().Session == nil })
	eventually(t, "the output stops", func() bool { return out.last() == "stop" })
	select {
	case <-s.Done():
		t.Fatal("Done closed for a session its front end closed")
	default:
	}
	if _, err := s.Begin(cd, Meta{}); err == nil {
		t.Fatal("Begin on a closed session")
	}
}

func TestControlsReachTheSource(t *testing.T) {
	h := newTestHub(t, &fakeOutput{})
	if err := h.Control("pause", 0); !errors.Is(err, ErrNoSession) {
		t.Fatalf("no session: %v", err)
	}
	var sought time.Duration
	paused := 0
	_, _ = h.Open("upnp", "x", Controls{Pause: func() error { paused++; return nil }, Seek: func(to time.Duration) error { sought = to; return nil }})
	if got := h.State().Session.Controls; len(got) != 2 || got[0] != "pause" || got[1] != "seek" {
		t.Fatalf("controls %v", got)
	}
	if err := h.Control("pause", 0); err != nil || paused != 1 {
		t.Fatalf("pause: %v %d", err, paused)
	}
	if err := h.Control("seek", 90*time.Second); err != nil || sought != 90*time.Second {
		t.Fatalf("seek: %v %v", err, sought)
	}
	if err := h.Control("next", 0); !errors.Is(err, ErrNoControl) {
		t.Fatalf("next: %v", err)
	}
	if err := h.Control("explode", 0); !errors.Is(err, ErrBadControl) {
		t.Fatalf("unknown: %v", err)
	}
}

func TestAFailingOutputIsReportedAndRetried(t *testing.T) {
	out := &fakeOutput{failN: 1}
	h := NewHub(HubConfig{Retry: 150 * time.Millisecond})
	h.SetOutput("wired", out)
	t.Cleanup(h.Close)
	s, _ := h.Open("upnp", "x", Controls{})
	w, _ := s.Begin(cd, Meta{})
	w.Write(pcm(0, 100))
	eventually(t, "the failure shows", func() bool { return h.State().OutputError != "" })
	if st := h.State().Session.State; st != "buffering" {
		t.Fatalf("state %q while the output fails", st)
	}
	eventually(t, "the output is retried and plays", func() bool { return len(out.got()) == 800 })
	if !bytes.Equal(out.got(), pcm(0, 100)) {
		t.Fatal("audio was lost to the failed start")
	}
	eventually(t, "the error clears", func() bool { return h.State().OutputError == "" })
}

func TestSwitchingTheOutputMidStream(t *testing.T) {
	a, b := &fakeOutput{}, &fakeOutput{}
	h := newTestHub(t, a)
	s, _ := h.Open("upnp", "x", Controls{})
	w, _ := s.Begin(cd, Meta{})
	w.Write(pcm(0, 100))
	eventually(t, "a plays", func() bool { return len(a.got()) == 800 })
	h.SetOutput("wireless", b)
	eventually(t, "a stops", func() bool { return a.last() == "stop" })
	w.Write(pcm(100, 100))
	eventually(t, "b plays", func() bool { return len(b.got()) == 800 })
	if ev := b.log(); ev[0] != "start 44100" {
		t.Fatalf("b events %v", ev)
	}
	if h.State().Output != "wireless" {
		t.Fatalf("output %q", h.State().Output)
	}
}

func TestWithNoOutputTheHubStillPacesTheSource(t *testing.T) {
	h := newTestHub(t, nil)
	s, _ := h.Open("upnp", "x", Controls{})
	w, _ := s.Begin(cd, Meta{})
	start := time.Now()
	w.Write(pcm(0, 8820)) // 200 ms
	eventually(t, "it is consumed", func() bool { f, _ := s.Played(); return f == 8820 })
	if d := time.Since(start); d < 100*time.Millisecond {
		t.Fatalf("200 ms of audio went in %v: nothing paced it", d)
	}
	if h.State().Output != "" {
		t.Fatalf("output %q", h.State().Output)
	}
}

// With a Clock the reference is stamped in its time, not the wall clock's: a test that paces its music hears it on
// the same clock as its microphone.
func TestTheReferenceIsStampedOnTheHubsClock(t *testing.T) {
	music := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	h := NewHub(HubConfig{Clock: func() time.Time { return music }})
	h.SetOutput("wired", &fakeOutput{delay: 300 * time.Millisecond})
	t.Cleanup(h.Close)
	s, _ := h.Open("upnp", "x", Controls{})
	w, _ := s.Begin(cd, Meta{})
	w.Write(pcm(1, 441)) // 10 ms
	var chunks []RefChunk
	eventually(t, "the reference fills", func() bool { chunks, _ = h.Reference().Since(0); return len(chunks) > 0 })
	if want := music.Add(290 * time.Millisecond); !chunks[0].At.Equal(want) {
		t.Fatalf("stamp %v, want %v: the clock, plus the output's delay, less the chunk's length", chunks[0].At, want)
	}
}

func TestTheReferenceHoldsWhatWasSent(t *testing.T) {
	out := &fakeOutput{delay: 300 * time.Millisecond}
	h := newTestHub(t, out)
	s, _ := h.Open("upnp", "x", Controls{})
	w, _ := s.Begin(cd, Meta{})
	before := time.Now()
	w.Write(pcm(1, 1000))
	var chunks []RefChunk
	eventually(t, "the reference fills", func() bool {
		chunks, _ = h.Reference().Since(0)
		n := 0
		for _, c := range chunks {
			n += len(c.L)
		}
		return n == 1000
	})
	if chunks[0].Rate != 44100 {
		t.Fatalf("rate %d", chunks[0].Rate)
	}
	if got, want := chunks[0].L[0], float32(1<<8)/float32(1<<31); got != want {
		t.Fatalf("first sample %v, want %v", got, want)
	}
	if chunks[0].R[0] >= 0 {
		t.Fatal("right channel is not the right channel")
	}
	// Stamped with when it will be heard: the output's delay ahead.
	if d := chunks[0].At.Sub(before); d < 250*time.Millisecond || d > 600*time.Millisecond {
		t.Fatalf("stamp %v after the write", d)
	}
	// The position shown trails what was sent by the output's delay.
	if p := h.State().Session.PositionMs; p != 0 {
		t.Fatalf("position %d ms with 22 ms sent into a 300 ms delay", p)
	}
}

func TestSetMetaAndOffset(t *testing.T) {
	h := newTestHub(t, &fakeOutput{})
	s, _ := h.Open("upnp", "x", Controls{})
	w, _ := s.Begin(cd, Meta{Title: "radio"})
	w.Write(pcm(0, 441))
	s.SetMeta(Meta{Title: "Song", Artist: "Band", ArtURL: "http://x/y.jpg"})
	eventually(t, "meta shows", func() bool { return h.State().Session.Meta.Title == "Song" })
	if m, ok := h.CurrentMeta(); !ok || m.ArtURL != "http://x/y.jpg" {
		t.Fatalf("meta %+v", m)
	}
}

func TestSetPositionCountsOnFromWhereTheNextFrameBelongs(t *testing.T) {
	out := &fakeOutput{gate: make(chan struct{}, 100)}
	h := newTestHub(t, out)
	s, _ := h.Open("spotify", "phone", Controls{})
	w, _ := s.Begin(cd, Meta{Title: "Song"})
	pos := func() int64 { return h.State().Session.PositionMs }
	step := func(n int) {
		for i := 0; i < n; i++ {
			out.gate <- struct{}{}
		}
	}
	// A controller hands over mid-track: the first frame written sits two minutes in.
	s.SetPosition(2 * time.Minute)
	w.Write(pcm(0, 2205)) // one 50 ms chunk
	step(1)
	eventually(t, "position counts on from the handover", func() bool { return pos() == 120050 })
	if f, _ := s.Played(); f != 2205 {
		t.Fatalf("Played is %d: it counts the frames since Begin, whatever position was given", f)
	}
	// A seek with audio still queued: the queued audio keeps its old position; what is written next is at 10 s.
	w.Write(pcm(0, 2205))
	s.SetPosition(10 * time.Second)
	w.Write(pcm(0, 2205))
	step(1)
	// Once the queued chunk has played, the next frame heard is the one the seek placed.
	eventually(t, "the queued chunk plays out before the seek shows", func() bool { return pos() == 10000 })
	step(1)
	eventually(t, "then the seek shows", func() bool { return pos() == 10050 })
	// A seek after a flush: nothing of the old position is left.
	w.Write(pcm(0, 2205))
	s.Flush()
	s.SetPosition(time.Minute)
	w.Write(pcm(0, 2205))
	step(1)
	eventually(t, "after a flush", func() bool { return pos() == 60050 })
	// Begin starts the next track at 0.
	w, _ = s.Begin(cd, Meta{Title: "Next"})
	w.Write(pcm(0, 2205))
	step(1)
	eventually(t, "a new track starts at 0", func() bool { return pos() == 50 })
}

func TestCloseEndsEverything(t *testing.T) {
	out := &fakeOutput{gate: make(chan struct{})}
	h := NewHub(HubConfig{})
	h.SetOutput("wired", out)
	s, _ := h.Open("upnp", "x", Controls{})
	w, _ := s.Begin(cd, Meta{})
	w.Write(pcm(0, 100))
	eventually(t, "the output starts", func() bool { return out.last() != "" })
	h.Close()
	select {
	case <-s.Done():
	case <-time.After(time.Second):
		t.Fatal("Done stayed open after the hub shut down")
	}
	if _, err := h.Open("upnp", "x", Controls{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("open after close: %v", err)
	}
	h.Close() // twice is fine
	eventually(t, "the output stops", func() bool { return out.last() == "stop" })
}

func TestClientsAreToldWhenASourceRunsDry(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	var h *Hub
	h = NewHub(HubConfig{OnChange: func() {
		st := "none"
		if s := h.State().Session; s != nil {
			st = s.State
		}
		mu.Lock()
		seen = append(seen, st)
		mu.Unlock()
	}})
	h.SetOutput("wired", &fakeOutput{})
	t.Cleanup(h.Close)
	s, _ := h.Open("upnp", "x", Controls{})
	w, _ := s.Begin(cd, Meta{})
	w.Write(pcm(0, 441))
	last := func() string {
		mu.Lock()
		defer mu.Unlock()
		if len(seen) == 0 {
			return ""
		}
		return seen[len(seen)-1]
	}
	eventually(t, "playing is announced", func() bool { return last() == "playing" })
	// Nothing more is written (a stalled network source): the state turns to buffering, and that is announced
	// without anyone asking.
	eventually(t, "buffering is announced", func() bool { return last() == "buffering" })
	w.Write(pcm(0, 441))
	eventually(t, "playing again", func() bool { return h.State().Session.State == "playing" })
}

func TestFlushAndCloseUnblockAWriterWaitingForRoom(t *testing.T) {
	out := &fakeOutput{gate: make(chan struct{})}
	h := newTestHub(t, out)
	s, _ := h.Open("upnp", "x", Controls{})
	w, _ := s.Begin(cd, Meta{})
	blocked := func() chan error {
		done := make(chan error, 1)
		go func() { _, err := w.Write(pcm(0, 5*44100)); done <- err }() // 5 s into a 2 s buffer
		eventually(t, "the buffer fills", func() bool { return s.Buffered() >= 1900*time.Millisecond })
		return done
	}
	done := blocked()
	s.Flush()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the write a flush released: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("the writer stayed blocked after a flush")
	}
	// The rest of that write was from before the flush: none of it is queued behind it.
	if b := s.Buffered(); b > 100*time.Millisecond {
		t.Fatalf("%v of pre-flush audio was queued after the flush", b)
	}
	done = blocked()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("the write a close released: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("the writer stayed blocked after the session closed")
	}
}

func TestASessionOpenedBeforeItHasAudioIsBuffering(t *testing.T) {
	h := newTestHub(t, &fakeOutput{})
	s, _ := h.Open("upnp", "Controller", Controls{})
	st := h.State().Session
	if st == nil || st.State != "buffering" || st.Format != (Format{}) || st.PositionMs != 0 {
		t.Fatalf("opened, nothing begun: %+v", st)
	}
	if f, at := s.Played(); f != 0 || !at.IsZero() {
		t.Fatalf("played %d at %v", f, at)
	}
	s.SetPosition(time.Minute) // before any track: nothing to place
	s.SetMeta(Meta{Title: "early"})
	if h.State().Session.Meta.Title != "" {
		t.Fatal("meta given before Begin was shown for a track that does not exist")
	}
}

// A front end's control handler calls back into its session (pause the hub when the controller is told to pause):
// the hub must not hold its lock while it calls the handler.
func TestAControlHandlerMayCallBackIntoTheSession(t *testing.T) {
	h := newTestHub(t, &fakeOutput{})
	var s Session
	s, _ = h.Open("upnp", "x", Controls{
		Pause: func() error { s.Pause(); _ = s.Buffered(); _, _ = s.Played(); return nil },
		Stop:  func() error { s.Flush(); return s.Close() },
	})
	done := make(chan error, 2)
	go func() { done <- h.Control("pause", 0); done <- h.Control("stop", 0) }()
	for i := 0; i < 2; i++ {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("a control handler that calls its session deadlocked")
		}
	}
}

// underrunOutput is a fakeOutput that says how much silence it has sent because it ran dry.
type underrunOutput struct {
	fakeOutput
	under atomic.Int64
}

func (o *underrunOutput) Underrun() int64 { return o.under.Load() }

// The silence an output sent because it ran dry goes into the reference with the chunk that follows it.
func TestACutoutIsToldToTheReference(t *testing.T) {
	out := &underrunOutput{}
	h := newTestHub(t, out)
	s, _ := h.Open("upnp", "x", Controls{})
	w, _ := s.Begin(cd, Meta{})
	w.Write(pcm(1, 1000))
	count := func() (n int, gaps []int64) {
		chunks, _ := h.Reference().Since(0)
		for _, c := range chunks {
			n += len(c.L)
			gaps = append(gaps, c.Gap)
		}
		return
	}
	eventually(t, "the first audio is sent", func() bool { n, _ := count(); return n == 1000 })
	out.under.Store(441) // 10 ms of silence went out before anything more arrived
	w.Write(pcm(1, 1000))
	eventually(t, "the rest is sent", func() bool { n, _ := count(); return n == 2000 })
	_, gaps := count()
	var sum int64
	for _, g := range gaps {
		sum += g
	}
	if gaps[0] != 0 || sum != 441 {
		t.Fatalf("gaps %v, want none before the first chunk and 441 frames in all after it", gaps)
	}
}
