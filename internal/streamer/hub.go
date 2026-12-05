package streamer

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"sync"
	"time"
)

// HubConfig tunes a Hub; zero values take the defaults.
type HubConfig struct {
	// Buffer is how much audio the hub holds before a track's writer blocks. Default 2 s.
	Buffer time.Duration
	// Retry is how long the hub waits before starting a failed output again. Default 2 s.
	Retry time.Duration
	// OnChange is called (from the hub's goroutines, with no lock held) when what State reports changed in a way
	// worth telling clients: a session came or went, a track began, the transport or the output changed. It must
	// not block.
	OnChange func()
	Logf     func(format string, args ...any)
	// Clock is the time the Reference is stamped in (when each chunk is heard); nil is the wall clock. The live
	// measurement lays the stamps on its recording's clock, so the two must agree: a test pacing its music gives both
	// its own.
	Clock func() time.Time
}

// Hub is the gateway's Sink: one session at a time plays through the selected Output, and what was played is kept
// in the Reference for the live measurement. It applies no gain above unity; in volume mode "down" it attenuates by
// the level the controller asked for, and otherwise passes the samples through untouched. The one DSP it runs is a
// Processor the gateway sets for a filter audition (SetProcessor), which never raises the level either.
type Hub struct {
	cfg HubConfig

	mu   sync.Mutex
	cond *sync.Cond
	cur  *session

	out      Output // never nil: the null output while none is selected
	outName  string // "wired", "wireless" or ""
	outGen   int    // counts SetOutput calls: a start that raced one is undone
	outBusy  int    // SetOutput calls still stopping the output they replaced: the pump starts nothing meanwhile
	outOn    bool
	outFmt   Format
	outErr   string
	retryAt  time.Time
	lastSent time.Time // when the last frames left for the output

	volMode string
	proc    Processor // nil: the samples pass untouched
	ref     *Reference
	// The output's count of silence sent because it ran dry, as last seen, and the output it was read from.
	underOf   Output
	underSeen int64
	closed    bool
	dirty     bool // OnChange is owed
	stall     bool // a notice is armed for when the session, out of audio, stops counting as playing
	pumped    chan struct{}
}

// NewHub starts a hub with no output selected.
func NewHub(cfg HubConfig) *Hub {
	if cfg.Buffer == 0 {
		cfg.Buffer = 2 * time.Second
	}
	if cfg.Retry == 0 {
		cfg.Retry = 2 * time.Second
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	h := &Hub{cfg: cfg, out: &nullOutput{}, volMode: VolumeFixed, ref: NewReference(ReferenceSeconds * time.Second), pumped: make(chan struct{})}
	h.cond = sync.NewCond(&h.mu)
	go h.pump()
	return h
}

// unlock releases the hub and delivers the change notice owed, if any.
func (h *Hub) unlock() {
	notify := h.dirty && h.cfg.OnChange != nil
	h.dirty = false
	h.mu.Unlock()
	if notify {
		h.cfg.OnChange()
	}
}

// Reference is the ring of what the hub sent to its output.
func (h *Hub) Reference() *Reference { return h.ref }

// SetOutput selects where the hub plays, by the name the state shows ("wired", "wireless"; "" with a nil output for
// none). A session in progress continues on the new output. Selecting the output already selected restarts it (a
// wired output takes a newly chosen device at its next Start).
func (h *Hub) SetOutput(name string, o Output) {
	if o == nil {
		name, o = "", &nullOutput{}
	}
	h.mu.Lock()
	old, wasOn := h.out, h.outOn
	h.out, h.outName, h.outOn, h.outErr, h.retryAt = o, name, false, "", time.Time{}
	h.outGen++
	h.dirty = true
	if !wasOn {
		h.cond.Broadcast()
		h.unlock()
		return
	}
	// The pump starts no output until the old one is stopped: when both are the same object (the output selected
	// again), a stop landing after the pump's new start would leave it stopped and taken for running.
	h.outBusy++
	h.unlock()
	_ = old.Stop() // also unblocks a write in flight
	h.mu.Lock()
	h.outBusy--
	h.cond.Broadcast()
	h.unlock()
}

// Processor is DSP the hub runs on the audio on its way to the output: the filter audition (internal/audition). It
// gets s32le interleaved stereo frames at rate and returns as many, processed (it may return its input). It is called
// from the hub's one playing goroutine, with no lock of the hub's held, and must never make anything louder than
// 0 dB net.
type Processor interface {
	Process(rate int, pcm []byte) []byte
}

// SetProcessor sets the processor every chunk goes through from the next one on (nil: none). What it returns is what
// the output plays and what the reference keeps; volume mode "down" applies after it.
func (h *Hub) SetProcessor(p Processor) {
	h.mu.Lock()
	h.dirty = h.dirty || (h.proc == nil) != (p == nil)
	h.proc = p
	h.unlock()
}

// SetVolumeMode chooses what a controller's volume does: VolumeFixed or VolumeDown.
func (h *Hub) SetVolumeMode(mode string) error {
	if mode != VolumeFixed && mode != VolumeDown {
		return fmt.Errorf("streamer: volume mode %q: want %q or %q", mode, VolumeFixed, VolumeDown)
	}
	h.mu.Lock()
	h.dirty = h.dirty || h.volMode != mode
	h.volMode = mode
	h.unlock()
	return nil
}

// Close ends the session (its Done closes), stops the output and the hub. Open fails with ErrClosed afterwards.
func (h *Hub) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		<-h.pumped
		return
	}
	h.closed = true
	if s := h.cur; s != nil {
		s.end(ErrClosed, true)
		h.cur = nil
	}
	out, on := h.out, h.outOn
	h.outOn = false
	h.cond.Broadcast()
	h.mu.Unlock()
	if on {
		_ = out.Stop()
	}
	<-h.pumped
}

// Open implements Sink: the new session takes the hub from whichever source had it.
func (h *Hub) Open(source, controller string, c Controls) (Session, error) {
	h.mu.Lock()
	defer h.unlock()
	if h.closed {
		return nil, ErrClosed
	}
	if old := h.cur; old != nil {
		old.end(ErrPreempted, true)
	}
	s := &session{h: h, source: source, controller: controller, controls: c, level: 1, done: make(chan struct{})}
	h.cur = s
	h.dirty = true
	h.cond.Broadcast()
	return s, nil
}

// Control passes a transport action from the gateway's own buttons to the source playing.
func (h *Hub) Control(action string, seekTo time.Duration) error {
	h.mu.Lock()
	s := h.cur
	h.mu.Unlock()
	var fn func() error
	var c Controls
	if s != nil {
		c = s.controls
	}
	switch action {
	case "play":
		fn = c.Play
	case "pause":
		fn = c.Pause
	case "stop":
		fn = c.Stop
	case "next":
		fn = c.Next
	case "prev":
		fn = c.Prev
	case "seek":
		if c.Seek != nil {
			fn = func() error { return c.Seek(seekTo) }
		}
	default:
		return fmt.Errorf("%w %q", ErrBadControl, action)
	}
	if s == nil {
		return ErrNoSession
	}
	if fn == nil {
		return fmt.Errorf("%w: %s", ErrNoControl, action)
	}
	return fn()
}

// ---- state ----

// MetaState is a track's Meta as the API gives it.
type MetaState struct {
	Title      string `json:"title"`
	Artist     string `json:"artist"`
	Album      string `json:"album"`
	ArtURL     string `json:"artUrl"`
	DurationMs int64  `json:"durationMs"`
}

// SessionState is the session playing, as the API gives it.
type SessionState struct {
	Source     string    `json:"source"`
	Controller string    `json:"controller"`
	State      string    `json:"state"` // "playing", "paused", "buffering"
	Format     Format    `json:"format"`
	Meta       MetaState `json:"meta"`
	PositionMs int64     `json:"positionMs"`
	Controls   []string  `json:"controls"`
}

// VolumeState is the volume mode.
type VolumeState struct {
	Mode string `json:"mode"`
}

// HubState is what the hub is doing.
type HubState struct {
	Session *SessionState
	// Output is the selected output's name; On whether it is started, in Format; Error why it is not.
	Output       string
	OutputOn     bool
	OutputFormat Format
	OutputError  string
	Delay        time.Duration
	Volume       VolumeState
	// Attenuated: volume mode "down" is scaling the samples now (so the output is not bit-perfect).
	Attenuated bool
	// Processed: a Processor (the filter audition) is set, so the output is not bit-perfect.
	Processed bool
}

// playingFor is how recently frames must have left for the output for the session to count as playing.
const playingFor = 700 * time.Millisecond

// State reports the session and the output.
func (h *Hub) State() HubState {
	h.mu.Lock()
	out, on := h.out, h.outOn
	st := HubState{Output: h.outName, OutputOn: on, OutputFormat: h.outFmt, OutputError: h.outErr, Volume: VolumeState{Mode: h.volMode}, Processed: h.proc != nil}
	s := h.cur
	h.mu.Unlock()
	if on {
		st.Delay = out.Delay() // outside the lock: an output may take its own
	}
	if s == nil {
		return st
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if s.over != nil || h.cur != s {
		return st
	}
	ss := &SessionState{Source: s.source, Controller: s.controller, Controls: s.controlNames()}
	if t := s.shown(); t != nil {
		ss.Format = t.f
		ss.Meta = MetaState{Title: t.meta.Title, Artist: t.meta.Artist, Album: t.meta.Album, ArtURL: t.meta.ArtURL, DurationMs: t.meta.Duration.Milliseconds()}
		ss.PositionMs = t.position(t.played - int64(st.Delay.Seconds()*float64(t.f.Rate))).Milliseconds()
	}
	switch {
	case s.paused:
		ss.State = "paused"
	case h.outErr == "" && (len(s.q) > 0 || time.Since(h.lastSent) < playingFor):
		ss.State = "playing"
	default:
		ss.State = "buffering"
	}
	st.Session = ss
	st.Attenuated = h.volMode == VolumeDown && s.level < 1
	return st
}

// CurrentMeta is the Meta of the track shown, and whether a session is playing at all.
func (h *Hub) CurrentMeta() (Meta, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cur == nil {
		return Meta{}, false
	}
	if t := h.cur.shown(); t != nil {
		return t.meta, true
	}
	return Meta{}, true
}

// ---- the pump ----

// pump is the hub's one playing goroutine: it takes the session's audio a chunk at a time and writes it to the
// output, starting the output (again) when the rate changes.
func (h *Hub) pump() {
	defer close(h.pumped)
	h.mu.Lock()
	for {
		if h.closed {
			h.mu.Unlock()
			return
		}
		s := h.cur
		if s != nil && s.closing && len(s.q) == 0 {
			// The front end closed it and everything has left for the output: the session is over.
			s.end(io.ErrClosedPipe, false)
			h.cur, s = nil, nil
			h.dirty = true
		}
		if s == nil {
			if h.outOn {
				out := h.out
				h.outOn = false
				h.dirty = true
				h.unlock()
				_ = out.Stop()
				h.mu.Lock()
				continue
			}
			h.wait()
			continue
		}
		if s.paused || len(s.q) == 0 {
			if !s.paused && !h.stall && !h.lastSent.IsZero() {
				// Out of audio: once that has lasted, the state reads "buffering", and clients are told.
				h.stall = true
				time.AfterFunc(playingFor+50*time.Millisecond, func() {
					h.mu.Lock()
					h.dirty = true
					h.cond.Broadcast()
					h.mu.Unlock()
				})
			}
			h.wait()
			continue
		}
		if wait := time.Until(h.retryAt); wait > 0 {
			time.AfterFunc(wait, h.wake)
			h.wait()
			continue
		}
		if h.outBusy > 0 {
			h.wait() // an output just replaced is still being stopped
			continue
		}
		c := s.q[0]
		if !h.outOn || h.outFmt.Rate != c.t.f.Rate {
			h.startOutput(c.t.f)
			continue
		}
		s.q = s.q[1:]
		h.stall = false
		c.t.taken += int64(len(c.data) / 8)
		if s.playing != c.t {
			s.playing = c.t
			h.dirty = true
		}
		data, rate, proc := c.data, c.t.f.Rate, h.proc
		level := 1.0
		if h.volMode == VolumeDown && s.level < 1 {
			level = s.level
		}
		out, gen := h.out, h.outGen
		h.cond.Broadcast() // room for the writer
		h.unlock()
		if proc != nil {
			data = proc.Process(rate, data)
		}
		if level < 1 {
			data = attenuate(data, level)
		}
		_, err := out.Write(data)
		delay := time.Duration(0)
		if err == nil {
			delay = out.Delay()
		}
		now := time.Now()
		h.mu.Lock()
		if gen != h.outGen {
			continue // the output was switched under the write: the chunk is lost with the old output
		}
		if err != nil {
			h.outFailed(out, err)
			continue
		}
		frames := int64(len(data) / 8)
		c.t.played += frames
		c.t.sent = now
		if now.Sub(h.lastSent) >= playingFor {
			h.dirty = true // the first audio after silence: the state reads "playing" from here
		}
		h.lastSent = now
		// Stamped with when its first frame is heard: now, less its own length, plus what the output still holds.
		// With it, the silence the output sent since the last chunk because it had run dry (a cutout): the output
		// sends none while it holds audio, so all of it was heard after the chunk before and ahead of this one.
		var gap int64
		if u, ok := out.(interface{ Underrun() int64 }); ok {
			total := u.Underrun()
			if h.underOf == out && total > h.underSeen {
				gap = total - h.underSeen
			}
			h.underOf, h.underSeen = out, total
		}
		heard := now
		if h.cfg.Clock != nil {
			heard = h.cfg.Clock()
		}
		h.ref.AddAfter(c.t.f.Rate, data, heard.Add(delay-time.Duration(frames)*time.Second/time.Duration(c.t.f.Rate)), gap)
	}
}

// wait releases the lock (delivering a notice owed) until something changes. Call with h.mu held.
func (h *Hub) wait() {
	if h.dirty && h.cfg.OnChange != nil {
		h.unlock()
		h.mu.Lock()
		return // look again: the world may have changed while unlocked
	}
	h.cond.Wait()
}

func (h *Hub) wake() {
	h.mu.Lock()
	h.cond.Broadcast()
	h.mu.Unlock()
}

// startOutput (re)starts the output for f. Call with h.mu held; it is released while the output works.
func (h *Hub) startOutput(f Format) {
	out, gen, wasOn := h.out, h.outGen, h.outOn
	h.outOn = false
	h.mu.Unlock()
	if wasOn {
		_ = out.Stop()
	}
	err := out.Start(f)
	h.mu.Lock()
	if gen != h.outGen || h.closed {
		// Switched (or shut down) while it started: whoever did that stopped it before our start, so stop it again.
		if err == nil {
			h.mu.Unlock()
			_ = out.Stop()
			h.mu.Lock()
		}
		return
	}
	if err != nil {
		h.outFailed(out, err)
		return
	}
	h.outOn, h.outFmt, h.outErr = true, f, ""
	h.dirty = true
}

// outFailed records an output's failure and holds the pump for Retry. Call with h.mu held.
func (h *Hub) outFailed(out Output, err error) {
	h.cfg.Logf("streamer: output %q: %v", h.outName, err)
	wasOn := h.outOn
	h.outOn, h.outErr, h.retryAt = false, err.Error(), time.Now().Add(h.cfg.Retry)
	h.dirty = true
	if wasOn {
		h.mu.Unlock()
		_ = out.Stop()
		h.mu.Lock()
	}
}

// attenuate scales s32le samples by level (0…1) into a new slice.
func attenuate(p []byte, level float64) []byte {
	out := make([]byte, len(p))
	for i := 0; i+4 <= len(p); i += 4 {
		v := float64(int32(binary.LittleEndian.Uint32(p[i:]))) * level
		binary.LittleEndian.PutUint32(out[i:], uint32(int32(math.Round(v))))
	}
	return out
}

// ---- a session ----

type track struct {
	f      Format
	meta   Meta
	taken  int64     // frames the pump has taken from the queue
	played int64     // frames that have left for the output
	sent   time.Time // when the last of them left
	marks  []mark    // positions given by SetPosition, oldest first
	closed bool      // its writer was closed, or a newer track began
}

// mark says that the track's frame at (counted as the hub takes them) sits pos into the track.
type mark struct {
	at  int64
	pos time.Duration
}

// position is where in the track its frame number heard sits: the last position given at or before it, counted on;
// from 0 before any.
func (t *track) position(heard int64) time.Duration {
	heard = max(heard, 0)
	var at int64
	var pos time.Duration
	for _, m := range t.marks {
		if m.at > heard {
			break
		}
		at, pos = m.at, m.pos
	}
	return pos + time.Duration(heard-at)*time.Second/time.Duration(t.f.Rate)
}

type chunk struct {
	t    *track
	data []byte // whole frames
}

type session struct {
	h                  *Hub
	source, controller string
	controls           Controls
	done               chan struct{}

	// Under h.mu:
	q       []chunk
	writing *track // the track most recently begun
	playing *track // the track whose audio last left for the output
	paused  bool
	closing bool
	flushes int // counts Flush calls: a write that was waiting for room when one came is dropped with the rest
	level   float64
	over    error // why the session is over: ErrPreempted, ErrClosed, or io.ErrClosedPipe after its own Close
}

// end marks the session over and wakes everyone waiting on it. Call with h.mu held.
func (s *session) end(why error, closeDone bool) {
	if s.over != nil {
		return
	}
	s.over = why
	s.q = nil
	if s.writing != nil {
		s.writing.closed = true
	}
	if closeDone {
		close(s.done)
	}
	s.h.cond.Broadcast()
}

// shown is the track the state describes: the one whose audio last left for the output, or, before anything has, the
// one begun. A track begun ahead of time (gapless) shows once its own audio plays.
func (s *session) shown() *track {
	if s.playing != nil {
		return s.playing
	}
	return s.writing
}

func (s *session) controlNames() []string {
	names := []string{}
	for _, c := range []struct {
		name string
		ok   bool
	}{{"play", s.controls.Play != nil}, {"pause", s.controls.Pause != nil}, {"next", s.controls.Next != nil},
		{"prev", s.controls.Prev != nil}, {"seek", s.controls.Seek != nil}, {"stop", s.controls.Stop != nil}} {
		if c.ok {
			names = append(names, c.name)
		}
	}
	return names
}

// buffered is the audio waiting. Call with h.mu held.
func (s *session) buffered() time.Duration {
	var d time.Duration
	var frames int64
	rate := 0
	flush := func() {
		if rate > 0 {
			d += time.Duration(frames) * time.Second / time.Duration(rate)
		}
		frames = 0
	}
	for _, c := range s.q {
		if c.t.f.Rate != rate {
			flush()
			rate = c.t.f.Rate
		}
		frames += int64(len(c.data) / 8)
	}
	flush()
	return d
}

func (s *session) Begin(f Format, m Meta) (io.WriteCloser, error) {
	if !f.Valid() {
		return nil, fmt.Errorf("%w: %d Hz, %d channels, %d bits", ErrFormat, f.Rate, f.Channels, f.Bits)
	}
	h := s.h
	h.mu.Lock()
	defer h.unlock()
	if s.over != nil {
		return nil, s.over
	}
	if s.closing {
		return nil, io.ErrClosedPipe
	}
	if s.writing != nil {
		s.writing.closed = true
	}
	t := &track{f: f, meta: m}
	s.writing = t
	h.dirty = true
	h.cond.Broadcast()
	return &trackWriter{s: s, t: t, flushes: s.flushes}, nil
}

func (s *session) SetMeta(m Meta) {
	h := s.h
	h.mu.Lock()
	defer h.unlock()
	if s.over != nil || s.writing == nil {
		return
	}
	s.writing.meta = m
	h.dirty = true
}

func (s *session) SetPosition(pos time.Duration) {
	h := s.h
	h.mu.Lock()
	defer h.unlock()
	t := s.writing
	if s.over != nil || t == nil {
		return
	}
	// The next frame written follows what is queued: it will be the track's frame number taken + queued.
	at := t.taken
	for _, c := range s.q {
		if c.t == t {
			at += int64(len(c.data) / 8)
		}
	}
	for len(t.marks) > 0 && t.marks[len(t.marks)-1].at >= at {
		t.marks = t.marks[:len(t.marks)-1] // a position given again before anything was written after the last
	}
	t.marks = append(t.marks, mark{at: at, pos: max(pos, 0)})
	if len(t.marks) > 16 {
		t.marks = t.marks[len(t.marks)-16:]
	}
	h.dirty = true
}

func (s *session) setPaused(p bool) {
	h := s.h
	h.mu.Lock()
	defer h.unlock()
	if s.over != nil || s.paused == p {
		return
	}
	if p && s.closing {
		return // closed: what is buffered plays out and the session ends; a pause now would hold it for good
	}
	s.paused = p
	h.dirty = true
	h.cond.Broadcast()
}

func (s *session) Pause()  { s.setPaused(true) }
func (s *session) Resume() { s.setPaused(false) }

func (s *session) Flush() {
	h := s.h
	h.mu.Lock()
	defer h.unlock()
	if s.over != nil {
		return
	}
	s.q = nil
	s.flushes++
	h.cond.Broadcast()
}

func (s *session) Volume(level float64) {
	if math.IsNaN(level) {
		return
	}
	level = math.Max(0, math.Min(1, level)) // never above unity, whatever the controller asks
	h := s.h
	h.mu.Lock()
	defer h.unlock()
	if s.over != nil {
		return
	}
	h.dirty = h.dirty || (h.volMode == VolumeDown && s.level != level)
	s.level = level
}

func (s *session) Played() (int64, time.Time) {
	h := s.h
	h.mu.Lock()
	out, on, last := h.out, h.outOn && h.cur == s, h.lastSent
	t := s.playing
	if t == nil {
		t = s.writing
	}
	var frames int64
	if t != nil {
		frames = t.played
	}
	h.mu.Unlock()
	if on {
		last = last.Add(out.Delay())
	}
	return frames, last
}

func (s *session) Buffered() time.Duration {
	s.h.mu.Lock()
	defer s.h.mu.Unlock()
	return s.buffered()
}

func (s *session) Done() <-chan struct{} { return s.done }

func (s *session) Close() error {
	h := s.h
	h.mu.Lock()
	defer h.unlock()
	if s.over != nil {
		if s.over == io.ErrClosedPipe {
			return nil // closed twice
		}
		return s.over
	}
	s.closing, s.paused = true, false // what is buffered plays out
	if s.writing != nil {
		s.writing.closed = true
	}
	h.cond.Broadcast()
	return nil
}

// trackWriter is one track's way into the hub, and its Track.
type trackWriter struct {
	s *session
	t *track
	// Under h.mu:
	rem     []byte // a frame's first bytes, waiting for the rest
	skip    int    // bytes of the stream to drop before its next frame boundary (a flush cut a frame)
	flushes int    // the session's flushes this writer has accounted for
}

// flushed accounts for a flush since the writer last looked. The part of a frame it held is from before the flush
// and goes with what was buffered; so must the rest of that frame when it comes, or every frame after it would be
// assembled across a frame boundary: noise at full scale. cut is how many bytes of the stream that follow the held
// part are dropped here and now. Call with h.mu held.
func (w *trackWriter) flushed(cut int) {
	w.flushes = w.s.flushes
	frame := w.t.f.FrameBytes()
	// Where in its frame the stream stands once the cut bytes are gone; skip is what is then owed to a boundary.
	phase := (len(w.rem) + (frame-w.skip)%frame + cut) % frame
	w.rem = nil
	w.skip = (frame - phase) % frame
}

func (w *trackWriter) Write(p []byte) (int, error) {
	s, h := w.s, w.s.h
	piece := w.t.f.Rate / 20 * w.t.f.FrameBytes() // 50 ms a chunk: the pump stays responsive to pause and preemption
	h.mu.Lock()
	defer h.unlock()
	if s.flushes != w.flushes {
		w.flushed(0) // flushed between two writes: p is from after it
	}
	n := 0
	for {
		if s.flushes != w.flushes {
			// Flushed while this write waited for room (a seek, a skip): the rest of it is from before the flush and
			// goes the way of what was buffered. The writer returns at once, as if it had been taken.
			w.flushed(len(p) - n)
			return len(p), nil
		}
		switch {
		case s.over != nil && s.over != io.ErrClosedPipe:
			return n, s.over
		case s.over != nil || w.t.closed:
			return n, io.ErrClosedPipe
		}
		if drop := min(w.skip, len(p)-n); drop > 0 {
			n += drop
			w.skip -= drop
		}
		if n == len(p) {
			return n, nil
		}
		if s.buffered() >= h.cfg.Buffer {
			h.cond.Wait()
			continue
		}
		take := min(len(p)-n, piece-len(w.rem)%piece)
		buf := append(w.rem, p[n:n+take]...)
		n += take
		whole := len(buf) - len(buf)%w.t.f.FrameBytes()
		w.rem = append([]byte(nil), buf[whole:]...)
		if whole > 0 {
			s.q = append(s.q, chunk{t: w.t, data: buf[:whole:whole]})
			h.cond.Broadcast()
		}
	}
}

// Played implements Track: this track's own frames that have left for the output, and when the last of them is
// heard. It is 0 (and no time) until the output reaches the track, and stays at its last count once it has ended.
func (w *trackWriter) Played() (int64, time.Time) {
	h := w.s.h
	h.mu.Lock()
	frames, at := w.t.played, w.t.sent
	out, on := h.out, h.outOn && h.cur == w.s
	h.mu.Unlock()
	if on && !at.IsZero() {
		at = at.Add(out.Delay()) // outside the lock: an output may take its own
	}
	return frames, at
}

var _ Track = (*trackWriter)(nil)

// Close ends the track; the hub plays out what it holds. A partial last frame is dropped.
func (w *trackWriter) Close() error {
	h := w.s.h
	h.mu.Lock()
	defer h.unlock()
	w.t.closed = true
	h.cond.Broadcast()
	return nil
}
