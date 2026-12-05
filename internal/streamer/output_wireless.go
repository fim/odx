package streamer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"time"
)

// Player is the DEQX's own streamer (its Volumio) as the wireless output uses it: told to play the gateway's live
// stream, asked how far it has got, and told to stop it. The gateway adapts internal/volumio to it; nothing else on
// the unit is touched from here.
type Player interface {
	// Play replaces what the streamer plays with the stream at url.
	Play(ctx context.Context, title, url string) error
	// Position reports whether the streamer is playing url, and how far into it its own clock says it is.
	Position(ctx context.Context, url string) (playing bool, at time.Duration, err error)
	// Stop stops the streamer if it is playing url, and leaves anything else it plays alone.
	Stop(ctx context.Context, url string) error
}

// Encoder starts a lossless encoder for PCM in f (s32le stereo) writing its stream to w; closing the writer ends
// it.
type Encoder func(ctx context.Context, f Format, w io.Writer) (io.WriteCloser, error)

// WirelessConfig configures the wireless output; zero values take the defaults.
type WirelessConfig struct {
	// Player is the DEQX's streamer; nil: the stream is served, and nobody is told to play it.
	Player Player
	// URL is the live stream's address as the DEQX's streamer reaches it, for the given kind ("flac" or "wav").
	URL func(ctx context.Context, kind string) (string, error)
	// FLAC encodes the stream; nil: only the WAV stream exists, and the streamer is given that.
	FLAC Encoder
	// IsPlayer says whether a client of the stream, by its address, is the streamer itself. Only the streamer's own
	// connection counts as "the streamer is playing" (State, HoldUntil, the measured delay): a browser tab or any
	// other host fetching the stream is served and otherwise ignored. nil: every client counts (no streamer known).
	IsPlayer func(remoteIP string) bool
	// OnPlayerJoin gates the stream: when set, each connection of the streamer is called out here (with a number
	// that names it) and hears SILENCE until Release is called with that number. The gateway holds the unit's
	// volume against the streamer's own stored one and releases a connection only once it has vouched for it, so
	// that music at a volume nobody vouched for cannot happen: no hold, a failed hold, a hold that missed the
	// connection all mean silence. nil: connections are released as they join (after the lead).
	OnPlayerJoin func(seq int)
	// Title is what the streamer shows for the stream. Default "odx".
	Title string
	// Lead is the silence sent after the streamer connects, before the audio: the DEQX locks onto its streamer only
	// once it plays and swallows the first ~5.2 s (measured 2026-11-11 with test signals). Default 6 s; negative
	// for none.
	Lead time.Duration
	// ConnectWait is how long the audio is held for the streamer to connect; after it the audio flows anyway (and
	// is heard by nobody). Default 10 s.
	ConnectWait time.Duration
	// Trail is how far the sound runs behind the streamer's own position: about 2 s on the DEQX's Volumio (noted
	// 2026-11-11), which the gateway cannot measure itself. Default 2 s; negative for none.
	Trail time.Duration
	// Buffered is how much the streamer is assumed to hold before its position has been read. Default 2 s.
	Buffered time.Duration
	// Poll is how often the streamer's position is read while it plays. Default 2 s.
	Poll time.Duration
	// Tick is the stream's pace: a piece is sent to the clients this often. Default 20 ms.
	Tick time.Duration
	Logf func(format string, args ...any)
}

// WirelessState is the wireless output as the API gives it.
type WirelessState struct {
	Available bool   `json:"available"`
	URL       string `json:"url"`
	Playing   bool   `json:"playing"` // the DEQX's streamer is fetching the stream
	DelayMs   int64  `json:"delayMs"`
	Error     string `json:"error"`
	// DelayMeasured: delayMs holds the streamer's own buffering as read from its position (plus the assumed
	// trail); false: all of it is assumed.
	DelayMeasured bool `json:"delayMeasured"`
	// UnderrunMs is how much silence went out in all because the music arrived too slowly for the stream (heard
	// as cutouts), since the gateway started.
	UnderrunMs int64 `json:"underrunMs"`
}

// Wireless is the wireless Output: one endless stream of what the hub plays, served over HTTP as FLAC or WAV to
// whoever fetches it (the DEQX's streamer, told to by Player), at the audio's own pace, silent while nothing plays
// so a client stays connected.
type Wireless struct {
	cfg WirelessConfig

	mu      sync.Mutex
	space   *sync.Cond // a Write waiting for room, or Start waiting for the old stream to play out
	f       Format     // the stream's format
	started bool       // between Start and Stop
	epoch   int        // counts Starts
	fifo    []byte     // audio written and not yet sent
	clients map[*wirelessClient]struct{}
	running bool // the pacing goroutine is alive
	closed  bool

	flowing   bool      // audio is being taken from the fifo (else silence: the lead, or waiting for a client)
	leadLeft  int64     // frames of lead silence still to send once a client is there
	startedAt time.Time // when Start asked the streamer to play
	url       string    // the address given to the streamer
	primary   *wirelessClient
	joinedAt  time.Time       // when primary joined
	joinSeq   int             // names primary's connection: Release must give it
	released  bool            // primary's connection may hear the audio (always, without a gate)
	draining  bool            // the gate is shut and nobody is coming: the audio is let go, to nobody, so the source is not stalled
	held      []time.Duration // the last readings of what primary holds
	heldOf    *wirelessClient
	underrun  int64           // frames of silence sent in all because the fifo ran dry while a track played
	underLog  time.Time       // when an underrun was last logged
	dry       int64           // frames of the dry spell going on, counted into underrun once audio follows
	underAt   int64           // underrun as last logged
	stableOf  *wirelessClient // the connection the held delay (buffered) was measured for
	buffered  time.Duration   // what the streamer holds, from its position
	measured  bool
	err       string
	stopTimer *time.Timer // the streamer's stop, owed once the last audio has played out
	polling   bool
}

type wirelessClient struct {
	ch     chan []byte // pieces of s32le PCM; closed when the stream's format changes or the output closes
	sent   int64       // frames sent, under Wireless.mu
	epoch  int
	closed bool
}

// wirelessFifo is how much audio the output holds ahead of the stream.
// A second: the Mac the gateway runs on stalls the source for a few hundred milliseconds now and then (seen
// 2026-11-14 with its processors busy), and at 200 ms each stall was a cutout.
const wirelessFifo = time.Second

// wirelessFifoStart is how much it holds before the audio flows.
const wirelessFifoStart = 200 * time.Millisecond

func NewWireless(cfg WirelessConfig) *Wireless {
	if cfg.Title == "" {
		cfg.Title = "odx"
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		} else if *d < 0 {
			*d = 0
		}
	}
	def(&cfg.Lead, 6*time.Second)
	def(&cfg.ConnectWait, 10*time.Second)
	def(&cfg.Trail, 2*time.Second)
	def(&cfg.Buffered, 2*time.Second)
	def(&cfg.Poll, 2*time.Second)
	def(&cfg.Tick, 20*time.Millisecond)
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	w := &Wireless{cfg: cfg, f: Format{Rate: 44100, Channels: 2, Bits: 16}, clients: map[*wirelessClient]struct{}{}}
	w.space = sync.NewCond(&w.mu)
	return w
}

// Kind is the stream the streamer is given: FLAC when there is an encoder, else WAV.
// ConnectWait is how long the audio is held for the streamer to connect (WirelessConfig.ConnectWait as in force).
func (w *Wireless) ConnectWait() time.Duration { return w.cfg.ConnectWait }

// Fail records why the stream is not being heard, for the state the page shows.
func (w *Wireless) Fail(why string) {
	w.mu.Lock()
	w.err = why
	w.mu.Unlock()
}

// wirelessWriteWait bounds one piece's write to a client.
const wirelessWriteWait = 10 * time.Second

// gated reports whether the streamer's connections wait for Release.
func (w *Wireless) gated() bool { return w.cfg.Player != nil && w.cfg.OnPlayerJoin != nil }

// Lead is the silence a connection of the streamer starts with (WirelessConfig.Lead as in force): the DEQX plays
// none of a stream's first seconds.
func (w *Wireless) Lead() time.Duration { return max(w.cfg.Lead, 0) }

// Player is the streamer's connection to the stream as last told to play it: its number (see OnPlayerJoin), when
// it joined, and whether there is one.
func (w *Wireless) Player() (seq int, joined time.Time, connected bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.joinSeq, w.joinedAt, w.primary != nil
}

// Release lets the streamer's connection numbered seq hear the audio, once its lead has run. A number that is not
// the present connection's does nothing: that connection is gone, and the one that replaced it waits for its own.
func (w *Wireless) Release(seq int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.primary != nil && seq == w.joinSeq {
		w.released, w.draining = true, false
	}
}

func (w *Wireless) Kind() string {
	if w.cfg.FLAC != nil {
		return "flac"
	}
	return "wav"
}

// Close ends every client's stream and the output.
func (w *Wireless) Close() {
	w.mu.Lock()
	w.closed, w.started = true, false
	w.kick()
	if w.stopTimer != nil {
		w.stopTimer.Stop()
	}
	w.space.Broadcast()
	w.mu.Unlock()
}

// kick ends every client's stream. Call with w.mu held.
func (w *Wireless) kick() {
	for c := range w.clients {
		c.closed = true
		close(c.ch)
		delete(w.clients, c)
	}
	w.primary = nil
}

// frames is d in frames of the stream's format. Call with w.mu held.
func (w *Wireless) frames(d time.Duration) int64 {
	return int64(d.Seconds() * float64(w.f.Rate))
}

// delayStep is how far the measured buffer must move before the delay follows it: beyond the position's jitter.
const delayStep = 500 * time.Millisecond

// clientDelay is how long after a frame is sent it is heard: what the streamer holds, plus the trail.
func (w *Wireless) clientDelay() time.Duration {
	return w.buffered + w.cfg.Trail
}

func (w *Wireless) Start(f Format) error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return ErrClosed
	}
	if w.stopTimer != nil { // the stop owed for the stream before: it is still wanted, or replaced below
		w.stopTimer.Stop()
		w.stopTimer = nil
	}
	w.epoch++
	epoch := w.epoch
	rateChange := f.Rate != w.f.Rate
	if rateChange && len(w.clients) > 0 {
		// A stream has one rate, so this one ends and the streamer fetches a new one. What it still holds of the old
		// one plays out first (as silence is sent behind it): cutting now would drop the last track's end.
		wake := time.AfterFunc(min(w.clientDelay()+wirelessFifo, 8*time.Second), func() {
			w.mu.Lock()
			w.space.Broadcast()
			w.mu.Unlock()
		})
		deadline := time.Now().Add(min(w.clientDelay()+wirelessFifo, 8*time.Second))
		for time.Now().Before(deadline) && w.epoch == epoch && !w.closed {
			w.space.Wait()
		}
		wake.Stop()
		if w.epoch != epoch || w.closed {
			w.mu.Unlock()
			return ErrClosed
		}
	}
	if rateChange {
		w.kick()
		w.fifo = nil
	}
	w.f = f
	w.started, w.startedAt, w.err = true, time.Now(), ""
	w.dry = 0
	// The streamer is still on the stream (same rate) and plays on, with no new lead: only when its own position
	// has confirmed that it is the one fetching. Any other client of the stream (a browser tab, a media player)
	// does not count, or the streamer would never be told and nothing would be heard.
	listening := w.primary != nil && w.measured && w.released && len(w.clients) > 0
	if w.cfg.Player == nil { // no streamer to tell: whoever fetches the stream is the audience
		listening = len(w.clients) > 0
	}
	w.flowing = listening
	w.leadLeft = w.frames(w.cfg.Lead)
	if !listening {
		w.buffered, w.measured = w.cfg.Buffered, false
		// The streamer is about to be told to play (again): whatever connection it had is not its connection for
		// this start. Until it connects anew it counts as not connected (HoldUntil), and that connection gets the
		// lead.
		w.primary, w.released = nil, false
	}
	w.draining = false
	w.ensureRunning()
	needPoll := w.cfg.Player != nil && !w.polling
	if needPoll {
		w.polling = true
	}
	w.mu.Unlock()
	if w.cfg.Player != nil && !listening {
		go w.tellPlayer(epoch)
	}
	if needPoll {
		go w.poll()
	}
	return nil
}

// tellPlayer asks the streamer to play the stream.
func (w *Wireless) tellPlayer(epoch int) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	url, err := w.streamURL(ctx)
	wanted := func() bool { // under w.mu: this start is still the one in force
		return w.epoch == epoch && w.started && !w.closed
	}
	if err == nil {
		w.mu.Lock()
		if !wanted() { // stopped or switched away while the address was being found: the streamer is left alone
			w.mu.Unlock()
			return
		}
		w.url = url
		w.mu.Unlock()
		err = w.cfg.Player.Play(ctx, w.cfg.Title, url)
		w.mu.Lock()
		stale := err == nil && !wanted() && w.stopTimer == nil
		w.mu.Unlock()
		if stale { // stopped while Play was on its way, with no stop owed: stop what was just started
			if serr := w.cfg.Player.Stop(ctx, url); serr != nil {
				w.cfg.Logf("streamer: wireless: stop the DEQX's streamer: %v", serr)
			}
			return
		}
	}
	if err != nil {
		w.cfg.Logf("streamer: wireless: %v", err)
		w.mu.Lock()
		if w.epoch == epoch {
			w.err = "the DEQX's streamer did not take the stream: " + err.Error()
		}
		w.mu.Unlock()
	}
}

func (w *Wireless) streamURL(ctx context.Context) (string, error) {
	if w.cfg.URL == nil {
		return "", errors.New("the gateway's address for the streamer is not known")
	}
	return w.cfg.URL(ctx, w.Kind())
}

// poll reads the streamer's position while the output is started, to measure how much it holds: the frames sent to
// its connection, less where its own clock says it is.
func (w *Wireless) poll() {
	for {
		time.Sleep(w.cfg.Poll)
		w.mu.Lock()
		if !w.started || w.closed {
			w.polling = false
			w.mu.Unlock()
			return
		}
		url, c := w.url, w.primary
		var sent time.Duration
		if c != nil {
			sent = time.Duration(float64(c.sent) / float64(w.f.Rate) * float64(time.Second))
		}
		w.mu.Unlock()
		if url == "" || c == nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		playing, at, err := w.cfg.Player.Position(ctx, url)
		cancel()
		if err != nil || !playing || at <= 0 {
			continue
		}
		// The position was read some time during the call; the sent count just before it. The difference is what
		// the streamer has fetched and not yet played.
		if held := sent - at; held >= 0 && held < 30*time.Second {
			w.mu.Lock()
			if w.primary == c {
				// The streamer's position is coarse and jitters: the median of the last readings, so that one
				// stray one does not move the delay (the live measurement's reference follows it, and inserts
				// silence for every jump ahead).
				if w.heldOf != c {
					w.heldOf, w.held = c, w.held[:0]
				}
				if w.held = append(w.held, held); len(w.held) > 7 {
					w.held = w.held[1:]
				}
				sorted := slices.Clone(w.held)
				slices.Sort(sorted)
				// Once measured for this connection the delay holds: the position jitters by well over 100 ms
				// even through the median (seen live), and each move would shift the live measurement's reference
				// against the recording. Only a move far beyond the jitter is a real change (the streamer holding
				// more or less), and is followed.
				if m := sorted[len(sorted)/2]; !w.measured || w.stableOf != c || (m-w.buffered).Abs() > delayStep {
					w.buffered, w.stableOf = m, c
				}
				w.measured = true
			}
			w.mu.Unlock()
		}
	}
}

func (w *Wireless) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	epoch := w.epoch
	n := 0
	for n < len(p) {
		if !w.started || w.epoch != epoch || w.closed {
			return n, io.ErrClosedPipe
		}
		// Until the audio flows (the streamer has connected and its lead has run) only a little is taken ahead, so
		// that a sound shorter than the buffer is still being written, and its session still open, when the streamer
		// arrives. Once it flows, a source that can run ahead fills the whole buffer.
		hold := wirelessFifoStart
		if w.flowing {
			hold = wirelessFifo
		}
		limit := int(w.frames(hold)) * 8
		room := limit - len(w.fifo)
		if room <= 0 {
			w.space.Wait()
			continue
		}
		take := min(room, len(p)-n)
		w.fifo = append(w.fifo, p[n:n+take]...)
		n += take
	}
	return n, nil
}

// Underrun is how many frames of silence the output has sent in all because the music arrived too slowly, the dry
// spell going on included: the hub asks just after writing more audio, so that spell is one more audio follows.
func (w *Wireless) Underrun() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.underrun + w.dry
}

// Delay is the audio the output still holds, any lead still to come, and the streamer's own delay.
func (w *Wireless) Delay() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	d := time.Duration(len(w.fifo)/8) * time.Second / time.Duration(w.f.Rate)
	if w.started && !w.flowing {
		d += time.Duration(w.leadLeft) * time.Second / time.Duration(w.f.Rate)
	}
	return d + w.clientDelay()
}

// Stop ends the output's part: the stream stays up, silent, and the streamer is stopped once what it holds has
// played out, unless the output starts again first.
func (w *Wireless) Stop() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.started {
		return nil
	}
	w.started = false
	w.dry = 0
	w.space.Broadcast()
	if w.cfg.Player == nil || w.closed {
		return nil
	}
	url, epoch := w.url, w.epoch
	wait := time.Duration(len(w.fifo)/8)*time.Second/time.Duration(w.f.Rate) + w.clientDelay() + 500*time.Millisecond
	w.stopTimer = time.AfterFunc(wait, func() {
		w.mu.Lock()
		again := w.epoch != epoch || w.started || w.closed
		w.mu.Unlock()
		if again || url == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := w.cfg.Player.Stop(ctx, url); err != nil {
			w.cfg.Logf("streamer: wireless: stop the DEQX's streamer: %v", err)
		}
		// The next session may have started while that was on its way and judged the streamer still listening: it
		// has just been stopped, so it is told again (as for any start that finds nobody listening).
		w.mu.Lock()
		if !w.started || w.closed {
			w.mu.Unlock()
			return
		}
		w.primary, w.released, w.flowing = nil, false, false
		w.leadLeft, w.draining = w.frames(w.cfg.Lead), false
		w.buffered, w.measured = w.cfg.Buffered, false
		w.startedAt = time.Now()
		retell := w.epoch
		w.mu.Unlock()
		go w.tellPlayer(retell)
	})
	return nil
}

// State reports the stream's address and whether the streamer is on it.
func (w *Wireless) State(ctx context.Context) WirelessState {
	url, uerr := w.streamURL(ctx)
	w.mu.Lock()
	defer w.mu.Unlock()
	st := WirelessState{URL: url, Playing: w.primary != nil, Error: w.err, DelayMeasured: w.measured && w.primary != nil}
	st.DelayMs = w.clientDelay().Milliseconds()
	if w.f.Rate > 0 {
		st.UnderrunMs = w.underrun * 1000 / int64(w.f.Rate)
	}
	switch {
	case uerr != nil:
		st.Error = uerr.Error()
	case w.cfg.Player == nil:
		st.Error = "no DEQX streamer is configured to play the stream (serve --streamer-url); the stream itself is served"
	default:
		st.Available = true
	}
	return st
}

// ensureRunning starts the pacing goroutine if it is not alive. Call with w.mu held.
func (w *Wireless) ensureRunning() {
	if !w.running {
		w.running = true
		go w.run()
	}
}

// run paces the stream: every tick it sends the clients as many frames as the time passed, audio when it flows and
// silence otherwise. It ends when the output is stopped and no client is left.
func (w *Wireless) run() {
	tick := time.NewTicker(w.cfg.Tick)
	defer tick.Stop()
	var base time.Time
	var emitted int64
	rate := 0
	for range tick.C {
		w.mu.Lock()
		if w.closed || (!w.started && len(w.clients) == 0 && len(w.fifo) == 0) {
			w.running = false
			w.fifo = nil
			w.mu.Unlock()
			return
		}
		now := time.Now()
		if rate != w.f.Rate || base.IsZero() {
			rate, base, emitted = w.f.Rate, now, 0
		}
		due := int64(now.Sub(base).Seconds()*float64(rate)) - emitted
		if due > int64(rate) { // stalled for over a second (the machine slept): a new clock, not a burst
			base, emitted, due = now, 0, 0
		}
		if due <= 0 {
			w.mu.Unlock()
			continue
		}
		emitted += due
		gated := w.gated()
		was := w.flowing // a piece that completes the lead is still silence
		if w.started && !w.flowing {
			switch {
			case w.primary != nil || (w.cfg.Player == nil && len(w.clients) > 0): // the streamer itself is on the stream (or, with none, anyone): its lead runs
				if w.leadLeft = max(w.leadLeft-due, 0); w.leadLeft == 0 && (!gated || w.released) {
					w.flowing = true
				} else if gated && !w.released && now.Sub(w.joinedAt) > w.cfg.ConnectWait+w.Lead() {
					w.draining = true // nobody has vouched for this connection: it stays silent, the source goes on
				}
			case now.Sub(w.startedAt) > w.cfg.ConnectWait:
				if gated {
					w.draining = true
				} else {
					w.flowing = true
				}
				if w.err == "" && w.cfg.Player != nil {
					w.err = "the DEQX's streamer has not fetched the stream: can it reach " + w.url + "?"
				}
			}
		}
		// What this piece carries: the audio only once the lead has run and, with a gate, the connection is released.
		// The tail after a stop plays out to whoever was hearing it; a shut gate hears silence to the end.
		audio := was || (!w.started && !gated)
		if !audio && w.draining && len(w.fifo) > 0 {
			n := min(int(due)*8, len(w.fifo))
			w.fifo = w.fifo[n:]
			w.space.Broadcast()
		}
		piece := make([]byte, due*8)
		if audio {
			n := copy(piece, w.fifo)
			w.fifo = w.fifo[n:]
			if n > 0 {
				w.space.Broadcast()
			}
			// A dry spell counts once more audio follows it: the silence after the last of the music, before the
			// output is stopped, is the music having ended, not a cutout.
			if n > 0 && w.dry > 0 {
				w.underrun += w.dry
				if now.Sub(w.underLog) > 10*time.Second {
					w.cfg.Logf("streamer: the music arrived too slowly for the wireless stream: %d ms of silence sent (%d ms in all)",
						(w.underrun-w.underAt)*1000/int64(rate), w.underrun*1000/int64(rate))
					w.underLog, w.underAt = now, w.underrun
				}
				w.dry = 0
			}
			if w.started && n < len(piece) {
				w.dry += int64(len(piece)-n) / 8
			}
		}
		for c := range w.clients {
			select {
			case c.ch <- piece:
				c.sent += due
			default: // it stopped reading seconds ago: drop it rather than hold the stream
				c.closed = true
				close(c.ch)
				delete(w.clients, c)
				if w.primary == c {
					w.primary, w.released = nil, false
					if w.gated() {
						w.flowing = false
					}
				}
			}
		}
		w.mu.Unlock()
	}
}

// join adds a client to the stream.
func (w *Wireless) join(remoteIP string) (*wirelessClient, Format, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil, Format{}, ErrClosed
	}
	c := &wirelessClient{ch: make(chan []byte, int(5*time.Second/w.cfg.Tick)), epoch: w.epoch}
	w.clients[c] = struct{}{}
	if isPlayer := w.cfg.IsPlayer == nil || w.cfg.IsPlayer(remoteIP); isPlayer && w.started && (w.primary == nil || w.gated()) {
		// Every connection of the streamer starts on the lead, whenever it comes (first, late, again after a drop,
		// or again while its old connection is still on the books): the DEQX swallows the start of whatever its
		// streamer begins, and with a gate the connection waits there, silent, until it is released for itself.
		// A connection it replaces is closed: it is gone, whatever TCP still says.
		if old := w.primary; old != nil && !old.closed {
			old.closed = true
			close(old.ch)
			delete(w.clients, old)
		}
		w.primary, w.joinedAt = c, time.Now()
		w.joinSeq++
		w.released, w.draining = !w.gated(), false
		w.flowing, w.leadLeft = false, w.frames(w.cfg.Lead)
		w.err = ""
		w.heldOf, w.held, w.measured = nil, nil, false
		if w.gated() {
			go w.cfg.OnPlayerJoin(w.joinSeq)
		}
	} else if isPlayer && !w.started && w.gated() {
		// The streamer fetching the stream while nothing is played to it (play pressed on the streamer itself): it
		// hears silence and is never the playing connection, but its volume push comes all the same, so the
		// gateway is told. The number is one no connection will have: releasing it opens nothing.
		w.joinSeq++
		go w.cfg.OnPlayerJoin(w.joinSeq)
	}
	w.ensureRunning()
	return c, w.f, nil
}

func (w *Wireless) leave(c *wirelessClient) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !c.closed {
		c.closed = true
		delete(w.clients, c)
	}
	if w.primary == c {
		w.primary, w.released = nil, false
		if w.gated() {
			w.flowing = false // the next connection waits for its own release
		}
	}
}

// Clients is how many connections are fetching the stream.
func (w *Wireless) Clients() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.clients)
}

// ServeStream serves the live stream as kind ("flac" or "wav") until the client leaves or the stream's rate
// changes (the response then ends, and a player fetches it again for the new one).
func (w *Wireless) ServeStream(rw http.ResponseWriter, r *http.Request, kind string) {
	if kind != "wav" && kind != "flac" {
		http.NotFound(rw, r)
		return
	}
	if kind == "flac" && w.cfg.FLAC == nil {
		http.Error(rw, "the FLAC stream needs ffmpeg; live.wav is served without it", http.StatusServiceUnavailable)
		return
	}
	rw.Header().Set("Content-Type", map[string]string{"wav": "audio/wav", "flac": "audio/flac"}[kind])
	rw.Header().Set("Cache-Control", "no-store")
	rw.Header().Set("Accept-Ranges", "none")
	if r.Method == http.MethodHead {
		return
	}
	remote, _, _ := net.SplitHostPort(r.RemoteAddr)
	c, f, err := w.join(remote)
	if err != nil {
		http.Error(rw, err.Error(), http.StatusServiceUnavailable)
		return
	}
	defer w.leave(c)
	rc := http.NewResponseController(rw)
	out := io.Writer(flushWriter{rw})
	var enc io.WriteCloser
	if kind == "flac" {
		if enc, err = w.cfg.FLAC(r.Context(), f, out); err != nil {
			http.Error(rw, err.Error(), http.StatusServiceUnavailable)
			return
		}
		defer enc.Close()
		out = enc
	} else if _, err := out.Write(wavHeader(f, 24)); err != nil {
		return
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case p, ok := <-c.ch:
			if !ok {
				return
			}
			if kind == "wav" {
				p = pack24(p)
			}
			// A client that stopped reading must not pin this handler (and its encoder) for ever: the response has
			// a deadline, and a write into the encoder (blocked behind that response) is given up on, which ends
			// the request and with it the encoder.
			_ = rc.SetWriteDeadline(time.Now().Add(wirelessWriteWait))
			if err := writeWithin(out, p, wirelessWriteWait+2*time.Second); err != nil {
				return
			}
		}
	}
}

// writeWithin writes p to w, giving up after d: the write itself may go on in the background until w is closed
// (the caller returns, which closes it).
func writeWithin(w io.Writer, p []byte, d time.Duration) error {
	done := make(chan error, 1)
	go func() { _, err := w.Write(p); done <- err }()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case err := <-done:
		return err
	case <-t.C:
		return errors.New("streamer: the client stopped reading")
	}
}

type flushWriter struct{ w http.ResponseWriter }

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if fl, ok := f.w.(http.Flusher); ok {
		fl.Flush()
	}
	return n, err
}

// pack24 keeps the top 24 bits of each s32le sample: the WAV stream's samples.
func pack24(p []byte) []byte {
	out := make([]byte, len(p)/4*3)
	for i, o := 0, 0; i+4 <= len(p); i, o = i+4, o+3 {
		out[o], out[o+1], out[o+2] = p[i+1], p[i+2], p[i+3]
	}
	return out
}

// FFmpegFLAC is the gateway's Encoder: an ffmpeg child per client, encoding 24-bit FLAC (so 16- and 24-bit tracks
// pass losslessly; a 32-bit track loses its lowest 8 bits).
func FFmpegFLAC(bin string) Encoder {
	return func(ctx context.Context, f Format, w io.Writer) (io.WriteCloser, error) {
		cmd := exec.CommandContext(ctx, bin, "-hide_banner", "-nostdin", "-loglevel", "error",
			"-f", "s32le", "-ar", strconv.Itoa(f.Rate), "-ac", "2", "-i", "pipe:0",
			"-c:a", "flac", "-sample_fmt", "s32", "-bits_per_raw_sample", "24", "-compression_level", "5",
			"-flush_packets", "1", "-f", "flac", "pipe:1")
		cmd.WaitDelay = 2 * time.Second
		cmd.Stdout = w
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrNoFFmpeg, err)
		}
		return &encoderChild{cmd: cmd, stdin: stdin}, nil
	}
}

type encoderChild struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	once  sync.Once
}

func (e *encoderChild) Write(p []byte) (int, error) { return e.stdin.Write(p) }

// Close ends the input and waits for the encoder to write what it holds; its context (the request's) kills it if
// the client is gone.
func (e *encoderChild) Close() error {
	e.once.Do(func() {
		_ = e.stdin.Close()
		done := make(chan struct{})
		go func() { _ = e.cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			_ = e.cmd.Process.Kill()
			<-done
		}
	})
	return nil
}
