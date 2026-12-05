package spotify

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/fim/odx/internal/streamer"
)

// format is what the hub is told for every Spotify track. go-librespot plays everything at 44.1 kHz stereo (it
// refuses other rates rather than resampling) and writes its float samples to the pipe as s32le; they are rounded to
// 24 bits here, which is exact for Spotify's 16- and 24-bit lossless and beyond what Vorbis carries. One format for
// every track keeps every join gapless.
var format = streamer.Format{Rate: 44100, Channels: 2, Bits: 24}

const (
	frameBytes = 8                      // s32le stereo
	staleBytes = 44100 * frameBytes / 4 // the most dropStale discards: a quarter of a second
	// realignMax bounds realign against a writer that should not be there and never stops: far more than a pipe
	// holds.
	realignMax = 64 << 20
	// Reading an empty pipe, the pump looks again after idleMin, doubling to idleMax while nothing comes. A macOS
	// pipe holds 8192 bytes (23 ms) and go-librespot waits on it when it is full, so this is latency at the start of
	// playback and nothing more: once audio flows the pump is paced by the hub and finds the pipe full.
	idleMin = time.Millisecond
	idleMax = 20 * time.Millisecond
	// While Spotify is not playing to us (no go-librespot, nothing started, paused, another source has the hub)
	// the doubling goes on to idleSlow: four looks a second, not fifty, for all the hours nothing plays. Whatever
	// ends that state (an event that opens the gate or resumes, a go-librespot being started) wakes the pump at
	// once, so the long wait is never latency.
	idleSlow = 250 * time.Millisecond
)

// bridge turns go-librespot's events and its PCM into one streamer.Session at a time.
type bridge struct {
	sink     streamer.Sink
	logf     func(format string, args ...any)
	controls streamer.Controls
	pause    func() error // asks go-librespot to pause: used when another source takes the hub
	// where asks go-librespot how far into the track it is, for a session opened with no event having said (Spotify
	// started again after another source had the hub); nil when there is nobody to ask.
	where func() (time.Duration, bool)

	// The pipe's reading side. rmu is held only for a read that does not wait, so the pump, dropStale and realign
	// each find the pipe and the counts below as the others left them.
	rmu     sync.Mutex
	pipe    syscall.RawConn  // nil when the reader is not a file (tests)
	tail    [frameBytes]byte // the incomplete frame the pump holds
	partial int              // how many bytes of it
	skip    int              // bytes the pump must discard to be on a frame boundary again
	// flushes counts the times what had been read stopped being wanted (a seek, a skip, a restart). The pump notes it
	// with each read and writes nothing read under an earlier count. Changed with rmu held.
	flushes atomic.Uint64

	discarded atomic.Int64  // bytes the pump read and did not play (tests wait on it)
	polls     atomic.Int64  // times the pump found the pipe empty (tests count them)
	idleSlow  time.Duration // idleSlow, unless a test changed it (with mu held)
	wake      chan struct{} // buffered 1: the pump's wait is over (see kick)
	afterRead func()        // a test's hook between the pump's read and its write

	mu      sync.Mutex
	refused bool // Spotify refused this account's audio keys, and no track has played since
	sess    streamer.Session
	w       io.WriteCloser
	closed  chan struct{} // closed when we end sess ourselves, to release its watcher
	meta    streamer.Meta
	gate    bool // Spotify is known to be playing to us: PCM from the pipe may open a session
	paused  bool
	ended   bool // the current track ran out (not_playing): the next one joins it instead of replacing it
	volume  float64
	haveVol bool
	// Where in the track the next Begin's first frame belongs, when an event has said.
	start      time.Duration
	startKnown bool
	// Another source took the hub from us (lost): Spotify stays out of it until the listener starts it again.
	held         hold
	heldAt       time.Time
	pauseAckWait time.Duration // how long a "playing" can be one sent before go-librespot got to our pause
}

// hold is why Spotify is kept out of the hub after another source took it. A track change that was on its way when
// go-librespot was asked to pause still arrives, as "metadata" and perhaps "playing", and audio with it: none of
// that is the listener asking for Spotify.
type hold int

const (
	holdNone    hold = iota
	holdPausing      // go-librespot was asked to pause and has not said it did: nothing opens the gate
	holdPaused       // it is paused: the next "playing" is the listener starting it again
)

func newBridge(sink streamer.Sink, logf func(string, ...any), c streamer.Controls, pause func() error) *bridge {
	b := &bridge{sink: sink, logf: logf, pause: pause, pauseAckWait: 5 * time.Second, idleSlow: idleSlow, wake: make(chan struct{}, 1)}
	if play := c.Play; play != nil { // the Play page's own button is the listener too
		c.Play = func() error {
			b.mu.Lock()
			b.held = holdNone
			b.mu.Unlock()
			return play()
		}
	}
	b.controls = c
	return b
}

// apiTrack is the track object of go-librespot's API: the data of a "metadata" event and "track" in GET /status.
type apiTrack struct {
	URI           string   `json:"uri"`
	Name          string   `json:"name"`
	ArtistNames   []string `json:"artist_names"`
	AlbumName     string   `json:"album_name"`
	AlbumCoverURL *string  `json:"album_cover_url"`
	Position      int64    `json:"position"` // ms: where the track starts when loaded, or is when asked
	Duration      int64    `json:"duration"` // ms
}

func (t apiTrack) meta() streamer.Meta {
	m := streamer.Meta{Title: t.Name, Artist: strings.Join(t.ArtistNames, ", "), Album: t.AlbumName,
		Duration: time.Duration(t.Duration) * time.Millisecond}
	if t.AlbumCoverURL != nil {
		m.ArtURL = *t.AlbumCoverURL
	}
	return m
}

// apiStatus is the part of GET /status the bridge starts from when it meets a go-librespot that is already playing.
type apiStatus struct {
	Stopped     bool      `json:"stopped"`
	Paused      bool      `json:"paused"`
	Volume      float64   `json:"volume"`
	VolumeSteps float64   `json:"volume_steps"`
	Track       *apiTrack `json:"track"`
}

// asked is go-librespot's answer to where the track is; the zero value is no answer.
type asked struct {
	at time.Duration
	ok bool
}

// ask asks go-librespot where the track is, if a session opened now would need to be told. It is called without
// b.mu: the answer is a round trip to go-librespot (up to a second when that is slow), and the lock is what the
// pump, the events and the Play page's status all wait on.
func (b *bridge) ask() asked {
	b.mu.Lock()
	need := b.sess == nil && !b.startKnown && b.where != nil
	where := b.where
	b.mu.Unlock()
	if !need {
		return asked{}
	}
	at, ok := where()
	return asked{at, ok}
}

// kick ends the pump's wait, if it is in one: something changed that it must look at now.
func (b *bridge) kick() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// rest waits for d or until kicked, and reports which.
func (b *bridge) rest(d time.Duration) (kicked bool) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-b.wake:
		return true
	case <-t.C:
		return false
	}
}

// idle reports whether Spotify is not playing to us (the pump may then look at the pipe as rarely as every slow),
// and shut whether what the pipe holds is not wanted at all.
func (b *bridge) idle() (idle, shut bool, slow time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.gate || b.paused, !b.gate, b.idleSlow
}

// handle applies one event from go-librespot's /events websocket.
func (b *bridge) handle(typ string, data json.RawMessage) {
	var pos asked
	if typ == "playing" {
		pos = b.ask()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	defer b.kick() // whatever it changed, the pump looks again: cheap, and no event's effect waits on a slow look
	switch typ {
	case "metadata": // a track was loaded; "playing" follows when it starts
		var t apiTrack
		if err := json.Unmarshal(data, &t); err != nil {
			b.logf("spotify: unreadable metadata event: %v", err)
			return
		}
		b.meta = t.meta()
		b.start, b.startKnown = ms(t.Position), true // a transfer from another device loads mid-track
		ended := b.ended
		b.ended = false
		if b.held != holdNone { // not the listener's doing: kept for when Spotify is started again
			return
		}
		b.gate = true
		if b.sess != nil {
			if !ended { // a skip, not the track running out: drop the rest of the old one
				b.flushLocked()
			}
			b.beginLocked()
		}
	case "playing":
		if b.held == holdPausing && time.Since(b.heldAt) < b.pauseAckWait {
			return // sent before go-librespot got to our pause
		}
		b.held = holdNone
		b.gate = true
		b.refused = false
		if b.sess == nil {
			b.openLocked(pos)
		} else if b.paused {
			b.sess.Resume()
		}
		b.paused = false
	case "paused":
		if b.held == holdPausing {
			b.held = holdPaused
		}
		if b.sess != nil && !b.paused {
			b.sess.Pause()
			b.paused = true
		}
	case "seek":
		var e struct{ Position int64 }
		if err := json.Unmarshal(data, &e); err != nil {
			b.logf("spotify: unreadable seek event: %v", err)
			return
		}
		if b.sess != nil {
			b.flushLocked()
			b.sess.SetPosition(ms(e.Position))
		} else { // paused with the hub elsewhere: the session that opens later starts from here
			b.start, b.startKnown = ms(e.Position), true
		}
	case "not_playing":
		b.ended = true
	case "stopped": // nothing more will play; after a track that ran out, what is buffered plays to its end
		b.endLocked(!b.ended)
		b.held = holdNone // whatever plays next, someone started
	case "inactive": // another Spotify device took over, or the app disconnected
		b.endLocked(true)
		b.held = holdNone
	case "volume":
		var v struct{ Value, Max float64 }
		if err := json.Unmarshal(data, &v); err != nil || v.Max <= 0 {
			return
		}
		b.setVolumeLocked(v.Value / v.Max)
	case "playback_error":
		var e struct{ Message, Stage, Kind string }
		_ = json.Unmarshal(data, &e)
		b.logf("spotify: playback error (%s, %s): %s", e.Stage, e.Kind, e.Message)
		if e.Kind == "restricted" && strings.Contains(e.Message, "aes key") {
			b.refused = true
		}
	}
}

// flushLocked drops what is from before a seek or a skip wherever it is: in the pipe and in the pump's hands first
// (dropStale), so that none of it follows the flush into the hub, then in the hub.
func (b *bridge) flushLocked() {
	b.dropStale()
	b.sess.Flush()
}

// sync starts from the state of a go-librespot that was already running when its events were joined.
func (b *bridge) sync(st apiStatus) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if st.VolumeSteps > 0 {
		b.setVolumeLocked(st.Volume / st.VolumeSteps)
	}
	if b.held == holdPausing && (st.Paused || st.Stopped) { // the acknowledgement went by while the events were away
		b.held = holdPaused
	}
	if st.Track != nil {
		b.meta = st.Track.meta()
		b.start, b.startKnown = ms(st.Track.Position), true
		b.gate = !st.Stopped && !st.Paused && b.held == holdNone
		b.kick()
	}
}

func (b *bridge) setVolumeLocked(level float64) {
	b.volume, b.haveVol = min(max(level, 0), 1), true
	if b.sess != nil {
		b.sess.Volume(b.volume)
	}
}

// openLocked opens a session; pos is where go-librespot said the track is, asked before the lock was taken.
func (b *bridge) openLocked(pos asked) {
	sess, err := b.sink.Open("spotify", "Spotify", b.controls)
	if err != nil {
		b.logf("spotify: the streamer did not take the session: %v", err)
		return
	}
	b.sess, b.closed, b.paused = sess, make(chan struct{}), false
	go b.watch(sess, b.closed)
	if b.haveVol {
		sess.Volume(b.volume)
	}
	if !b.startKnown && pos.ok { // an event that said so meanwhile (a seek) knows better
		b.start, b.startKnown = pos.at, true
	}
	b.beginLocked()
}

func (b *bridge) beginLocked() {
	w, err := b.sess.Begin(format, b.meta)
	if err != nil {
		sess := b.sess
		if errors.Is(err, streamer.ErrPreempted) {
			go b.lost(sess)
			return
		}
		b.logf("spotify: the streamer did not start the track: %v", err)
		b.endLocked(true)
		return
	}
	b.w = w
	if b.startKnown && b.start > 0 { // Begin itself starts the track at 0
		b.sess.SetPosition(b.start)
	}
	b.start, b.startKnown = 0, false
}

func ms(n int64) time.Duration { return time.Duration(n) * time.Millisecond }

// endLocked closes the session from our side.
func (b *bridge) endLocked(flush bool) {
	b.gate, b.paused, b.ended = false, false, false
	if b.sess == nil {
		return
	}
	if b.w != nil {
		_ = b.w.Close()
	}
	if flush {
		b.sess.Flush()
	}
	_ = b.sess.Close()
	close(b.closed)
	b.sess, b.w, b.closed = nil, nil, nil
}

// reset ends whatever is playing at once: go-librespot stopped or its events were lost.
func (b *bridge) reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.endLocked(true)
}

// fresh is the state for a go-librespot about to be started: nothing of the one before it applies, in the session,
// in the hold or in the pipe. It is called while no go-librespot runs, so nothing is writing to the pipe.
func (b *bridge) fresh() {
	b.mu.Lock()
	b.endLocked(true)
	b.held, b.start, b.startKnown = holdNone, 0, false
	b.mu.Unlock()
	b.realign()
	b.kick()
}

func (b *bridge) watch(sess streamer.Session, closed <-chan struct{}) {
	select {
	case <-sess.Done():
		b.lost(sess)
	case <-closed:
	}
}

// lost is another source taking the hub from sess: Spotify is paused through go-librespot, so its app shows the
// truth and it stops decoding into a pipe nobody plays, and it is held out of the hub until the listener starts it
// again: a "playing" after the "paused" that answers us, or the Play page's play button. Not a "metadata" and not
// audio in the pipe: a track that ran out just then sends both without anyone having asked for Spotify.
func (b *bridge) lost(sess streamer.Session) {
	b.mu.Lock()
	if b.sess != sess {
		b.mu.Unlock()
		return
	}
	close(b.closed)
	b.sess, b.w, b.closed = nil, nil, nil
	b.held, b.heldAt = holdPausing, time.Now()
	if b.paused { // it already is: there is no acknowledgement to wait for
		b.held = holdPaused
	}
	b.gate, b.paused, b.ended = false, false, false
	b.mu.Unlock()
	b.logf("spotify: another source is playing; pausing Spotify")
	if err := b.pause(); err != nil {
		b.logf("spotify: could not pause go-librespot: %v", err)
		b.mu.Lock()
		if b.held == holdPausing { // no acknowledgement will come; "metadata" and audio still open nothing
			b.held = holdPaused
		}
		b.mu.Unlock()
	}
}

// nowPlaying is the track sounding through the hub, if one is.
func (b *bridge) nowPlaying() (title string, playing bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sess == nil || b.paused {
		return "", false
	}
	title = b.meta.Title
	if b.meta.Artist != "" {
		title += " · " + b.meta.Artist
	}
	return title, true
}

// writer is where frames the pump read at flush count gen go: nil while Spotify is not known to be playing to us,
// and nil for frames from before a seek or a skip. Audio can arrive before the "playing" event does, so the pump
// opens the session too.
func (b *bridge) writer(gen uint64) (io.WriteCloser, streamer.Session) {
	b.mu.Lock()
	defer b.mu.Unlock()
	wanted := func() bool { return b.gate && gen == b.flushes.Load() }
	if !wanted() {
		return nil, nil
	}
	if b.sess == nil {
		b.mu.Unlock()
		pos := b.ask()
		b.mu.Lock()
		if !wanted() {
			return nil, nil
		}
		if b.sess == nil {
			b.openLocked(pos)
		}
	}
	return b.w, b.sess
}

// pump carries go-librespot's PCM (s32le stereo 44.1 kHz) from the pipe to the current track's writer until r ends
// or is closed (nil), or reading it fails (the error: the caller opens the pipe again, Run in spotify.go). The writer blocks
// while the hub is full and go-librespot blocks on the full pipe behind it, so the output's clock paces Spotify.
//
// Audio that is not wanted (the gate is shut: another source has the hub and go-librespot has not paused yet, or
// could not be told to) is paced as well, by waiting out its own length before the next read. Taken as fast as it
// came, go-librespot ran through the track and then the playlist at many times their speed.
//
// A pipe is read without waiting and looked at again when it was empty. Go's poller (kqueue) is not waited on: on
// macOS a reader waiting there is never woken for a blocked write larger than the pipe (8192 bytes), and both ends
// then wait for ever (TestAWriteLargerThanThePipeIsCarried).
func (b *bridge) pump(r io.Reader) error {
	var rc syscall.RawConn
	if sc, ok := r.(syscall.Conn); ok {
		if c, err := sc.SyscallConn(); err == nil {
			rc = c
		}
	}
	b.rmu.Lock()
	b.pipe = rc
	b.realignLocked() // what an earlier reader left, in the counts or in the pipe, is not this one's
	b.rmu.Unlock()
	defer func() {
		b.rmu.Lock()
		b.pipe, b.partial, b.skip = nil, 0, 0 // the end of a reader is a frame boundary
		b.rmu.Unlock()
	}()
	// The first frameBytes are room for the held part of a frame in front of what is read.
	buf := make([]byte, frameBytes+8192)
	idle := idleMin
	for {
		if rc == nil {
			n, err := r.Read(buf[frameBytes:])
			b.rmu.Lock()
			whole, gen := b.takeLocked(buf, n), b.flushes.Load()
			b.rmu.Unlock()
			b.play(buf[:whole], gen)
			if err != nil {
				return nil // a reader that is no file ends when it ends (tests)
			}
			continue
		}
		var n, whole int
		var gen uint64
		var rerr error
		b.rmu.Lock()
		closed := rc.Read(func(fd uintptr) bool {
			for {
				n, rerr = syscall.Read(int(fd), buf[frameBytes:])
				if rerr != syscall.EINTR {
					return true // never wait here
				}
			}
		})
		empty := closed == nil && (rerr == syscall.EAGAIN || n == 0)
		switch {
		case closed != nil, rerr != nil:
		case n == 0: // every writer has closed, ours included: a frame boundary
			b.partial, b.skip = 0, 0
		default:
			whole, gen = b.takeLocked(buf, n), b.flushes.Load()
		}
		b.rmu.Unlock()
		switch {
		case closed != nil:
			return nil
		case empty:
			b.polls.Add(1)
			limit := idleMax
			if quiet, _, slow := b.idle(); quiet {
				limit = slow
			}
			if idle = min(idle, limit); b.rest(idle) {
				idle = idleMin
			} else {
				idle = min(idle*2, limit)
			}
			continue
		case rerr != nil:
			return rerr
		}
		idle = idleMin
		if !b.play(buf[:whole], gen) {
			if _, shut, _ := b.idle(); shut {
				b.rest(time.Duration(whole/frameBytes) * time.Second / time.Duration(format.Rate))
			}
		}
	}
}

// takeLocked accounts for n bytes read into buf[frameBytes:] and leaves the whole frames now in hand at the front
// of buf, returning their length; the rest of a frame the read cut is kept for the next. Called with rmu held.
func (b *bridge) takeLocked(buf []byte, n int) (whole int) {
	data := buf[frameBytes : frameBytes+max(n, 0)]
	skip := min(b.skip, len(data)) // the rest of a frame dropStale tore
	b.skip -= skip
	data = data[skip:]
	have := copy(buf, b.tail[:b.partial])
	have += copy(buf[have:], data)
	whole = have - have%frameBytes
	b.partial = copy(b.tail[:], buf[whole:have])
	return whole
}

// play sends whole frames read at flush count gen to the hub, unless they are no longer wanted: it reports whether
// they were taken (true for none at all).
func (b *bridge) play(p []byte, gen uint64) bool {
	if len(p) == 0 {
		return true
	}
	if b.afterRead != nil {
		b.afterRead()
	}
	round24(p)
	return b.write(p, gen)
}

// drainLocked reads the pipe without waiting until it is empty or limit bytes are gone, and returns how many went.
// Called with rmu held.
func (b *bridge) drainLocked(limit int) (n int) {
	if b.pipe == nil {
		return 0
	}
	tmp := make([]byte, 16384)
	_ = b.pipe.Control(func(fd uintptr) {
		for n < limit {
			m, err := syscall.Read(int(fd), tmp[:min(len(tmp), limit-n)])
			if err == syscall.EINTR {
				continue
			}
			if m <= 0 || err != nil { // empty (EAGAIN)
				return
			}
			n += m
		}
	})
	return n
}

// realign puts the pump on a frame boundary at the pipe's next byte: what the pipe holds is discarded, all of it, and
// so is the part of a frame the pump holds. It is for the moments when nothing is writing (before go-librespot is
// started, when a pump starts). A writer that died inside a frame, or bytes nobody counted, would otherwise shift
// every later sample by a few bytes, which turns quiet music into full-scale noise that nothing downstream can tell
// from music.
func (b *bridge) realign() {
	b.rmu.Lock()
	defer b.rmu.Unlock()
	b.realignLocked()
}

func (b *bridge) realignLocked() {
	b.drainLocked(realignMax)
	b.partial, b.skip = 0, 0
	b.flushes.Add(1) // what the pump has read and not yet written goes with it
}

// dropStale discards what the pipe holds at this moment and what the pump has read and not yet written: after a seek
// or a skip that is audio from before it (go-librespot's pipe output cannot take back what it has written), at most
// staleBytes of it from the pipe. Whole frames are what the hub gets afterwards whatever the count dropped: the pump
// skips the rest of a frame cut in two.
func (b *bridge) dropStale() {
	b.rmu.Lock()
	defer b.rmu.Unlock()
	n := b.drainLocked(staleBytes)
	// phase: how far into a frame the pipe's head now is.
	phase := (b.partial + (frameBytes-b.skip)%frameBytes + n) % frameBytes
	b.partial, b.skip = 0, (frameBytes-phase)%frameBytes
	b.flushes.Add(1)
}

func (b *bridge) write(p []byte, gen uint64) (taken bool) {
	w, sess := b.writer(gen)
	if w == nil {
		b.discarded.Add(int64(len(p)))
		return false
	}
	_, err := w.Write(p)
	switch {
	case err == nil:
		// A seek or a skip between writer's check and the write: these frames reached the hub after its flush.
		// Nothing newer has been written (only the pump writes), so flushing again drops exactly them.
		if gen != b.flushes.Load() {
			b.mu.Lock()
			if b.sess == sess {
				sess.Flush()
			}
			b.mu.Unlock()
		}
	case errors.Is(err, streamer.ErrPreempted):
		b.lost(sess)
	default:
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.w == w { // not merely the previous track's writer, ended by the next Begin
			b.logf("spotify: the streamer stopped taking audio: %v", err)
			b.endLocked(true)
		}
	}
	return true
}

// round24 rounds s32le samples to 24 bits in place, saturating: the low byte of every sample becomes zero, so the
// audio is left-justified 24-bit as the hub is told. go-librespot scales its float samples by 2³¹−1 and truncates,
// which lands a lossless sample one step off its 24-bit value; rounding puts it back exactly.
func round24(p []byte) {
	for i := 0; i+4 <= len(p); i += 4 {
		v := int32(binary.LittleEndian.Uint32(p[i:]))
		if v > 0x7fffff7f {
			v = 0x7fffff00
		} else {
			v = (v + 0x80) &^ 0xff
		}
		binary.LittleEndian.PutUint32(p[i:], uint32(v))
	}
}

// isRefused says whether Spotify has refused this account's audio keys since a track last played.
func (b *bridge) isRefused() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.refused
}
