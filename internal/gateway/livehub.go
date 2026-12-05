package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fim/odx/internal/analysis"
	"github.com/fim/odx/internal/capture"
	"github.com/fim/odx/internal/live"
	"github.com/fim/odx/internal/measure"
	"github.com/fim/odx/internal/media"
	"github.com/fim/odx/internal/origin"
	"github.com/fim/odx/internal/streamer"
	"github.com/fim/odx/internal/validate"
)

// Live transfer function with music (internal/live): while a track from the music folder plays through the
// streamer, the gateway records the microphone continuously and compares it with the decoded track. Every change of
// what the DEQX plays through (profile, bypass, EQ, or the contender a comparison switched to) starts a new "state";
// each state keeps its own average, so after listening the states can be laid over each other. At the end each
// state with enough music is stored as a measurement (origin "live", method "transfer-function", purpose
// validation, tag "live:<id>").

const (
	// OriginLive marks a measurement made from music by the live transfer function.
	OriginLive = "live"
	// MethodTransferFunction is how its impulse was found: H = Sxy/Sxx, averaged over the state's time.
	MethodTransferFunction = "transfer-function"
	// liveTick is how often the live view is pushed.
	liveTick = time.Second
	// liveMicWait is how long the microphone has to deliver its first samples.
	liveMicWait = 10 * time.Second
	// browserMicBuffer is how far (samples) the engine may fall behind a browser's microphone before the session
	// ends (capture.ErrOverrun): 10 s.
	browserMicBuffer = 10 * media.Rate
	// browserMicMessage caps one message from the browser: 1 s of float32 samples.
	browserMicMessage = 4 * media.Rate
)

// LiveInfo is what a live measurement keeps about how it was made.
type LiveInfo struct {
	Session  string  `json:"session"`
	Track    string  `json:"track"`
	State    string  `json:"state"`
	Seconds  float64 `json:"seconds"`  // of music averaged
	DriftPPM float64 `json:"driftPpm"` // the microphone's clock against the DEQX's
	Inputs   int     `json:"inputs"`   // 1: one side played the track; 2: both, separated
	Device   string  `json:"device,omitempty"`
	Cal      string  `json:"cal,omitempty"`
	// UsableFromHz–UsableToHz is where this measurement's curve read (coherence at least cohUsable, liveverdict.go):
	// outside it the stored impulse holds little but noise. With both speakers playing, a side's low end is often
	// unreadable, the music's bass being the same in both channels; the two together (channel analysis.Both) read
	// there.
	UsableFromHz float64 `json:"usableFromHz,omitempty"`
	UsableToHz   float64 `json:"usableToHz,omitempty"`
}

type liveHub struct {
	mu   sync.Mutex
	cur  *liveSession
	last *liveSession
}

// liveSession is one live measurement.
type liveSession struct {
	dump                        *liveDump // what the engine is given, kept for diagnosis (Config.LiveDumpDir); nil: not kept
	id, path, title, side, name string
	inputs                      int
	started                     time.Time
	play                        *playSession
	cal                         *calEntry
	device                      string
	mic                         *liveMic // the browser's microphone; nil when the gateway's computer records
	done                        chan struct{}
	// stream: the reference is what a network player plays through the hub (source "streamer"), not a track of
	// the music folder; track is what that was, for the stored measurements.
	stream bool
	track  string

	mu     sync.Mutex
	eng    *live.Engine // nil once the session ended and its results were frozen
	frozen *liveFrozen
	read   atomic.Int64 // samples the reader has taken from the microphone, queued or not

	// The view clients get while the session runs: built once per tick (the curves are the costly part) and shared
	// by every SSE client and GET, rebuilt early only when a blind comparison starts or ends (labels change).
	viewMu    sync.Mutex
	view      *liveSessionView
	viewBlind string
	builds    int // views built, for tests
	states    map[string]*liveState
	events    []liveEvent
	current   string
	running   bool
	ended     time.Time
	err       string
	stored    []string
	lastVol   float64
	haveVol   bool
	captured  float64 // seconds recorded, for event times
	// speakerRoll is the speakers' roll-off from the newest 1 m speaker sweeps (Gateway.speakerRollOff), read once
	// per session for the verdict's target check; nil: none, and each state's own curve is read for it.
	rollOnce    sync.Once
	speakerRoll *float64
}

// liveState is one thing the DEQX played through during a live session.
type liveState struct {
	key   string
	ctx   *MeasureContext // as it was when the state began: the stored measurement's context
	first time.Time
	ids   []string
}

type liveEvent struct {
	At    float64 `json:"at"` // seconds into the recording
	Kind  string  `json:"kind"`
	Key   string  `json:"key,omitempty"`
	Label string  `json:"label"`
}

func (g *Gateway) liveRoutes(mux *http.ServeMux, policy *origin.Policy) {
	mux.HandleFunc("GET /api/live/mic", g.liveMic(policy))
	mux.HandleFunc("POST /api/live/mic/resume", g.postLiveMicResume)
	mux.HandleFunc("GET /api/live", g.getLive)
	mux.HandleFunc("POST /api/live", g.notAuditioning(g.postLive))
	mux.HandleFunc("POST /api/live/stop", g.postLiveStop)
	mux.HandleFunc("GET /api/live/snapshots", g.getLiveSnapshots)
	mux.HandleFunc("GET /api/live/events", g.liveEvents)
}

// liveKey names what the DEQX plays through now: the comparison's contender while a comparison runs (never its
// identity, which a blind test hides), else profile, bypass and EQ. "" while nothing known plays (a comparison
// switching, the unit offline).
func (g *Gateway) liveKey(s Snapshot) string {
	if s.Compare != nil {
		if s.Compare.Current == "" {
			return ""
		}
		return "compare:" + s.Compare.ID + ":" + s.Compare.Current
	}
	if !s.Connected || s.Profile == "" {
		return ""
	}
	eq := g.matchSet(s.PEQ)
	if eq == EQSetCustom {
		b, _ := json.Marshal(s.PEQ)
		sum := sha256.Sum256(b)
		eq += ":" + hex.EncodeToString(sum[:4])
	}
	return fmt.Sprintf("%s|%t|%s", s.Profile, s.Bypassed, eq)
}

// liveLabel says what a state played, as clients may see it now: a blind comparison's contender by its label only.
func (g *Gateway) liveLabel(st *liveState) string {
	c := st.ctx.hide(g.blindCompare())
	if c == nil {
		return st.key
	}
	if c.Hidden {
		return "Contender " + c.CompareLabel
	}
	var parts []string
	if c.Profile != "" {
		p := c.Profile
		if c.Bypassed {
			p += " (bypassed)"
		}
		parts = append(parts, p)
	}
	switch c.EQSet {
	case "":
	case EQSetOff:
		parts = append(parts, "EQ off")
	case EQSetCustom:
		parts = append(parts, fmt.Sprintf("custom EQ (%d bands)", len(c.Bands)))
	default:
		parts = append(parts, "EQ "+c.EQSet)
	}
	label := strings.Join(parts, " · ")
	if c.CompareLabel != "" {
		label = c.CompareLabel + ": " + label
	}
	return label
}

// liveRequest is POST /api/live's body.
type liveRequest struct {
	// Source is what is measured: "" or "file", a track of the music folder the gateway plays (Path); "streamer",
	// whatever a network player is playing to the gateway now (no path, side or volume: nothing is changed).
	Source   string   `json:"source"`
	Path     string   `json:"path"`     // the track, relative to the music folder
	Side     string   `json:"side"`     // L | R (that speaker plays the track, the other is silent) | both
	VolumeDB *float64 `json:"volumeDb"` // Master while it plays; default: left as it is
	Cal      string   `json:"cal"`
	// Mic is where the microphone is: "" or "gateway", on the gateway's computer (Device: a piece of its name);
	// "browser", on the device viewing the page, which streams it to GET /api/live/mic with the answer's micToken
	// (Device: its label, for the record).
	Mic     string `json:"mic"`
	Device  string `json:"device"`
	Compare string `json:"compare"`
	Name    string `json:"name"`
}

func (g *Gateway) postLive(w http.ResponseWriter, r *http.Request) {
	var req liveRequest
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	ls, err := g.startLive(r.Context(), req)
	if err != nil {
		fail(w, err)
		return
	}
	v := g.sharedLiveView(ls)
	if ls.mic != nil {
		ls.mu.Lock()
		v.MicToken = ls.mic.token // only here: the page that started the session is the one to feed it
		ls.mu.Unlock()
	}
	writeJSON(w, http.StatusOK, v)
}

// newLiveMic is a browser microphone's side of a session: the pipe it feeds and its first token.
func (g *Gateway) newLiveMic(dev capture.Device) *liveMic {
	return &liveMic{token: newID() + newID(), pipe: capture.NewPipe(dev, media.Rate, browserMicBuffer), grace: g.cfg.BrowserMicGrace}
}

// sharedLiveView is the session's view with its live curves: while it runs, the one built this tick (built now if
// there is none, or if a blind comparison started or ended since); once ended, built from the frozen results, which
// costs nothing worth sharing.
func (g *Gateway) sharedLiveView(ls *liveSession) liveSessionView {
	ls.mu.Lock()
	running := ls.running
	ls.mu.Unlock()
	if !running {
		return g.liveView(ls, true)
	}
	blind := g.blindCompare()
	ls.viewMu.Lock()
	defer ls.viewMu.Unlock()
	if ls.view == nil || ls.viewBlind != blind {
		v := g.liveView(ls, true)
		ls.view, ls.viewBlind = &v, blind
		ls.builds++
	}
	return *ls.view
}

// refreshLiveView drops the shared view: the next client of this tick builds it.
func (g *Gateway) refreshLiveView(ls *liveSession) {
	ls.viewMu.Lock()
	ls.view = nil
	ls.viewMu.Unlock()
}

func (g *Gateway) startLive(ctx context.Context, req liveRequest) (*liveSession, error) {
	switch req.Source {
	case "", "file":
	case "streamer":
		return g.startLiveStreamer(ctx, req)
	default:
		return nil, fmt.Errorf("%w: source %q: want file or streamer", errBadRequest, req.Source)
	}
	side, err := sideCode(req.Side)
	if err != nil {
		return nil, err
	}
	if req.Path == "" {
		return nil, fmt.Errorf("%w: give path, a track in the music folder (GET /api/music)", errBadRequest)
	}
	var browser bool
	switch req.Mic {
	case "", "gateway":
	case "browser":
		browser = true
	default:
		return nil, fmt.Errorf("%w: mic %q: want gateway or browser", errBadRequest, req.Mic)
	}
	var cal *calEntry
	if req.Cal != "" {
		c, ok := g.cals.get(req.Cal)
		if !ok {
			return nil, fmt.Errorf("%w: no calibration %q", errNotFound, req.Cal)
		}
		cal = c
	}
	if !browser && g.cfg.Capture == nil {
		return nil, fmt.Errorf("%w: capture is not configured: %s", errUnavailable, g.cfg.CaptureProblem)
	}
	// Refused before the track is decoded (seconds of ffmpeg, hundreds of MB) and before the microphone is listed.
	if err := g.liveBusy(); err != nil {
		return nil, err
	}
	var spec capture.Spec
	dev := capture.Device{Index: -1, Name: browserMicName(req.Device)}
	if !browser {
		spec = g.captureSpec(req.Device)
		if err := spec.Check(); err != nil {
			return nil, fmt.Errorf("%w: %v", errBadRequest, err)
		}
		if spec.Rate != media.Rate {
			return nil, fmt.Errorf("%w: the live measurement records at %d Hz", errBadRequest, media.Rate)
		}
		ds, err := g.cfg.Capture.Devices(ctx)
		if err != nil {
			return nil, captureErr(err)
		}
		if dev, err = capture.Pick(ds, spec.Device); err != nil {
			return nil, captureErr(err)
		}
		spec.Known = &dev
	}
	// The streamer is claimed before the track is decoded: a refused start runs no ffmpeg and leaves the cached
	// track alone. From here every failure ends the claim, which drops the track this session decoded.
	title := trackTitle(req.Path)
	s, err := g.claimPlayback(playOpts{owner: "live", kind: playKindMusic, title: title, side: side, volume: req.VolumeDB, compare: req.Compare})
	if err != nil {
		return nil, err
	}
	release := func(err error) (*liveSession, error) {
		s.fail(err)
		g.endPlayback(s)
		return nil, err
	}
	a, err := g.decodeTrack(ctx, req.Path, s.id)
	if err != nil {
		return release(err)
	}
	ref, inputs := [][]float32{a.L, a.R}, 2
	if side != "LR" {
		mono := make([]float32, len(a.L))
		for i := range mono {
			mono[i] = 0.5 * (a.L[i] + a.R[i])
		}
		ref, inputs = [][]float32{mono}, 1
	}
	eng, err := live.New(live.Config{FS: media.Rate, Inputs: inputs, RealignEvery: 1}, ref)
	if err != nil {
		return release(fmt.Errorf("%w: %v", errUnprocessable, err))
	}
	g.live.mu.Lock()
	if g.live.cur != nil {
		g.live.mu.Unlock()
		return release(fmt.Errorf("%w: a live measurement is running; stop it first", errConflict))
	}
	g.live.mu.Unlock()
	if err := g.preparePlayback(ctx, s); err != nil {
		return nil, err // ended, and the track dropped, by preparePlayback
	}
	name := req.Name
	if name == "" {
		name = "live"
	}
	ls := &liveSession{id: s.id, path: req.Path, track: req.Path, title: title, side: side, name: name, inputs: inputs, started: time.Now(),
		play: s, cal: cal, device: dev.Name, done: make(chan struct{}), eng: eng, states: map[string]*liveState{}, running: true}
	if browser {
		ls.mic = g.newLiveMic(dev)
	}
	g.live.mu.Lock()
	g.live.cur = ls
	g.live.mu.Unlock()
	f := musicFile(title, a, side)
	if browser {
		// The page connects once it has the token, so the rest runs after the answer; a failure from here on is
		// the session's error, as one while it measures.
		g.stageTo(s, "waiting for the browser's microphone")
		go func() { _ = g.listenLive(ls, ls.mic.pipe, f) }()
		return ls, nil
	}
	g.stageTo(s, "starting the microphone")
	st, err := g.cfg.Capture.Open(s.ctx, spec)
	if err != nil {
		return nil, g.abortLive(ls, captureErr(err))
	}
	if err := g.listenLive(ls, st, f); err != nil {
		return nil, err
	}
	return ls, nil
}

// browserMicName is how a browser's microphone is recorded: "browser: " and the label the page gave.
func browserMicName(label string) string {
	label = strings.Join(strings.FieldsFunc(label, func(r rune) bool { return r < ' ' || r == 0x7f }), " ")
	if r := []rune(strings.TrimSpace(label)); len(r) > 80 {
		label = string(r[:80])
	}
	if label = strings.TrimSpace(label); label == "" {
		return "browser"
	}
	return "browser: " + label
}

// abortLive ends a session that failed before it measured: the DEQX is put back and the error kept.
func (g *Gateway) abortLive(ls *liveSession, err error) error {
	s := ls.play
	s.fail(err)
	g.endPlayback(s)
	ls.freeze()
	ls.finish(err)
	g.live.mu.Lock()
	g.live.cur, g.live.last = nil, ls
	g.live.mu.Unlock()
	close(ls.done)
	return err
}

// listenLive starts the recording from st: once its first samples arrive the music is started, and runLive takes
// over. A failure ends the session (abortLive) and is returned.
func (g *Gateway) listenLive(ls *liveSession, st capture.Stream, f streamFile) error {
	s := ls.play
	abort := func(err error) error { return g.abortLive(ls, err) }
	blocks := make(chan []float64, 64)
	readErr := make(chan error, 1)
	go func() {
		defer close(blocks)
		for {
			p := make([]float64, 2400)
			n, err := st.Read(p)
			if n > 0 {
				ls.read.Add(int64(n))
				blocks <- p[:n]
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					readErr <- err
				}
				return
			}
		}
	}()
	// stopCapture ends the recording on the way out of a failed start, draining what the reader still holds so it
	// can finish.
	stopCapture := func() {
		st.Close()
		go func() {
			for range blocks {
			}
		}()
	}
	silent := fmt.Errorf("%w: the microphone delivered nothing for %v", errUnavailable, liveMicWait)
	if ls.mic != nil {
		silent = fmt.Errorf("%w: the browser's microphone sent nothing for %v (is the page still open?)", errUnavailable, liveMicWait)
	}
	// The first samples prove the microphone runs before the music is asked for.
	var first []float64
	select {
	case b, ok := <-blocks:
		if !ok {
			stopCapture()
			err := fmt.Errorf("%w: the microphone stopped at once", errUnavailable)
			select { // the reader sends its error before it closes the channel
			case rerr := <-readErr:
				err = captureErr(rerr)
			default:
			}
			return abort(err)
		}
		first = b
	case err := <-readErr:
		stopCapture()
		return abort(captureErr(err))
	case <-s.ctx.Done():
		stopCapture()
		return abort(errors.New("stopped before the music started"))
	case <-time.After(liveMicWait):
		stopCapture()
		return abort(silent)
	}
	ls.write(first)
	startErr := make(chan error, 1)
	if ls.stream {
		// The music is already playing: its reference is laid on the recording's clock, which began with the first
		// sample read.
		began := g.cfg.MusicClock().Add(-time.Duration(float64(len(first)) / media.Rate * float64(time.Second)))
		go g.feedLiveReference(ls, began)
		startErr <- nil
	} else {
		g.stageTo(s, "starting the music")
		// Keep reading while the streamer starts, so the recording has no gap.
		go func() { _, err := g.streamOn(s, f); startErr <- err }()
	}
	for waiting := true; waiting; {
		select {
		case b, ok := <-blocks:
			if !ok {
				// The recording ended while the streamer started: say why, once the start has finished.
				err := <-startErr
				select {
				case rerr := <-readErr:
					err = captureErr(rerr)
				default:
					if err == nil {
						err = fmt.Errorf("%w: the microphone stopped", errUnavailable)
					}
				}
				stopCapture()
				return abort(err)
			}
			ls.write(b)
		case err := <-startErr:
			if err != nil {
				stopCapture()
				return abort(err)
			}
			waiting = false
		}
	}
	g.stageTo(s, "measuring")
	g.liveMark(ls) // the state playing as the music starts
	go g.runLive(ls, st, blocks, readErr, f.seconds)
	return nil
}

func (ls *liveSession) write(b []float64) {
	ls.mu.Lock()
	if ls.eng != nil {
		ls.eng.Write(b)
	}
	ls.captured += float64(len(b)) / media.Rate
	ls.mu.Unlock()
	ls.dump.micSamples(b)
}

func (ls *liveSession) finish(err error) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	ls.running = false
	ls.ended = time.Now()
	ls.dump.close()
	if err != nil && ls.err == "" {
		ls.err = err.Error()
	}
}

// liveMark follows the snapshot: a new state when what the DEQX plays through changes, an event when the volume
// moves (not during a blind test, where Master carries the contender's offset).
func (g *Gateway) liveMark(ls *liveSession) {
	snap := g.Snapshot()
	key := g.liveKey(snap)
	// Blocks still queued between the microphone and the engine were recorded before this change: it is stamped at
	// the reader's count, not at what the engine has taken.
	at := ls.read.Load()
	atS := float64(at) / media.Rate
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.eng == nil {
		return
	}
	if key != ls.current {
		ls.current = key
		ls.eng.SetStateAt(key, at)
		if key != "" {
			st := ls.states[key]
			if st == nil {
				mctx := g.captureContext(contextRequest{Purpose: validate.Validation, Tag: "live:" + ls.id, Subject: validate.Seat}, ChainProfile)
				st = &liveState{key: key, ctx: mctx, first: time.Now()}
				ls.states[key] = st
			}
			ls.events = append(ls.events, liveEvent{At: atS, Kind: "state", Key: key})
		} else {
			ls.events = append(ls.events, liveEvent{At: atS, Kind: "state", Label: "switching"})
		}
	}
	if snap.Connected && !snap.Blind {
		if ls.haveVol && math.Abs(snap.VolumeDB-ls.lastVol) >= 0.5 {
			ls.events = append(ls.events, liveEvent{At: atS, Kind: "volume", Label: fmt.Sprintf("Volume %.1f dB", snap.VolumeDB)})
		}
		ls.lastVol, ls.haveVol = snap.VolumeDB, true
	}
}

// runLive feeds the engine until the track ends, the session is stopped or the microphone fails, then stores the
// states and puts the DEQX back.
func (g *Gateway) runLive(ls *liveSession, st capture.Stream, blocks <-chan []float64, readErr <-chan error, seconds float64) {
	s := ls.play
	sub, unsubscribe := g.Subscribe()
	defer unsubscribe()
	ended := make(chan string, 1)
	go func() {
		if !ls.stream {
			ended <- g.waitStreamEnd(s, time.Duration((seconds+30)*float64(time.Second)))
			return
		}
		select { // a network player's music has no end of its own: until stopped, or the limit
		case <-s.ctx.Done():
			ended <- "stopped"
		case <-time.After(liveStreamLimit):
			ended <- "ended"
		}
	}()
	tick := time.NewTicker(liveTick)
	defer tick.Stop()
	var runErr error
loop:
	for {
		select {
		case b, ok := <-blocks:
			if !ok {
				select { // the reader sends its error before it closes the channel
				case err := <-readErr:
					runErr = captureErr(err)
				default:
					runErr = fmt.Errorf("%w: the microphone stopped", errUnavailable)
				}
				break loop
			}
			ls.write(b)
		case <-sub:
			g.liveMark(ls)
		case <-tick.C:
			g.refreshLiveView(ls)
		case err := <-readErr:
			runErr = captureErr(err)
			break loop
		case why := <-ended:
			if why == "replaced" {
				runErr = fmt.Errorf("%w: something else took over the streamer", errConflict)
			}
			break loop
		}
	}
	st.Close()
	for range blocks { // drain, so the reader ends
	}
	g.stageTo(s, "storing")
	if err := g.storeLive(ls); err != nil && runErr == nil {
		runErr = err
	}
	if runErr != nil {
		s.fail(runErr)
	}
	g.endPlayback(s) // drops the decoded track too
	ls.freeze()
	ls.finish(runErr)
	g.live.mu.Lock()
	if g.live.cur == ls {
		g.live.cur = nil
	}
	g.live.last = ls
	g.live.mu.Unlock()
	close(ls.done)
}

// storeLive stores every state with enough music as a measurement per side, and with both sides playing one of the
// two together (channel analysis.Both).
func (g *Gateway) storeLive(ls *liveSession) error {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	secs := ls.eng.StateSeconds()
	drift := ls.eng.Status().DriftPPM
	var errs []error
	for _, key := range ls.eng.Keys() {
		st := ls.states[key]
		if st == nil || secs[key] < g.cfg.LiveMinStoreSeconds {
			continue
		}
		// One curve per stored measurement: the side that played, or with both playing each side and the two
		// together (the sum: music's bass is the same in both channels, so below a few hundred hertz only the sum
		// reads). The engine's curves come in this order.
		type stored struct {
			side, word string
			ch, curve  int
		}
		sides := []stored{{ls.side, ls.side, -1, 0}}
		if ls.side == "R" {
			sides[0].ch = -2
		}
		if ls.inputs == 2 {
			sides = []stored{{"L", "L", -1, 0}, {"R", "R", -2, 1}, {"LR", "Both", analysis.Both, live.SideSum}}
		}
		label := g.liveLabel(st)
		curves, _, _ := ls.eng.Snapshot(key, live.DefaultGrid())
		for _, sd := range sides {
			h, err := ls.eng.Impulse(key, sd.curve)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			info := &LiveInfo{Session: ls.id, Track: ls.track, State: key, Seconds: math.Round(secs[key]*10) / 10,
				DriftPPM: math.Round(drift*100) / 100, Inputs: ls.inputs, Device: ls.device}
			if sd.curve < len(curves.Sides) {
				r := usableRange(curves.Sides[sd.curve], curves.Hz)
				info.UsableFromHz, info.UsableToHz = r.FromHz, r.ToHz
			}
			if ls.cal != nil {
				h = ls.cal.Cal.Correct(h, media.Rate)
				info.Cal = ls.cal.ID
			}
			ctx := *st.ctx
			m := &Measurement{
				Name: fmt.Sprintf("%s %s %s", ls.name, label, sd.word), Channel: sd.ch, Origin: OriginLive, At: st.first,
				FS: media.Rate, Method: MethodTransferFunction, Analysis: measure.Analyse(h, media.Rate), H: h,
				Context: &ctx, Live: info,
			}
			if err := g.measure.store.put(m); err != nil {
				errs = append(errs, fmt.Errorf("store measurement: %w", err))
				continue
			}
			st.ids = append(st.ids, m.ID)
			ls.stored = append(ls.stored, m.ID)
		}
	}
	return errors.Join(errs...)
}

// liveStateView is a state as clients see it.
type liveStateView struct {
	Key          string          `json:"key"`
	Label        string          `json:"label"`
	Seconds      float64         `json:"seconds"`
	Current      bool            `json:"current,omitempty"`
	Context      *MeasureContext `json:"context,omitempty"`
	Measurements []string        `json:"measurements,omitempty"`
	Curves       *live.Curves    `json:"curves,omitempty"`
	// Verdict is how far the state's measurement can be trusted and how far it is from the target (liveverdict.go).
	Verdict *liveVerdict `json:"verdict,omitempty"`
}

// liveSessionView is a session as clients see it.
type liveSessionView struct {
	ID        string          `json:"id"`
	Running   bool            `json:"running"`
	Title     string          `json:"title"`
	Path      string          `json:"path"`
	Side      string          `json:"side"`
	Inputs    int             `json:"inputs"`
	StartedAt time.Time       `json:"startedAt"`
	EndedAt   time.Time       `json:"endedAt,omitzero"`
	Error     string          `json:"error,omitempty"`
	Stage     string          `json:"stage,omitempty"`
	Status    live.Status     `json:"status"`
	Current   string          `json:"current"`
	States    []liveStateView `json:"states"`
	Events    []liveEvent     `json:"events"`
	Live      *live.Curves    `json:"live,omitempty"`
	Stored    []string        `json:"stored,omitempty"`
	Device    string          `json:"device,omitempty"` // the microphone: a name on the gateway computer, or "browser: <label>"
	// MicToken, in POST /api/live's answer only, is what the page connects its microphone with (GET /api/live/mic).
	MicToken string `json:"micToken,omitempty"`
	// Mic is "browser" when the device viewing a page records (GET /api/live/mic). MicAway, while the session runs,
	// is when that microphone went away: the session waits MicGraceSeconds from then for one to resume
	// (POST /api/live/mic/resume) before it ends.
	Mic             string    `json:"mic,omitempty"`
	MicAway         time.Time `json:"micAway,omitzero"`
	MicGraceSeconds float64   `json:"micGraceSeconds,omitempty"`
	// MinStoreSeconds is the least music a state needs to be stored.
	MinStoreSeconds float64 `json:"minStoreSeconds"`
	// Lock is how steady the alignment was; Effects the measured change between states with enough music against
	// the EQ's designed one (liveverdict.go).
	Lock    *liveLock    `json:"lock,omitempty"`
	Effects []liveEffect `json:"effects,omitempty"`
}

// liveView is the session as clients may see it now: with the live curves when asked, every state's label and
// context under the blind rules.
func (g *Gateway) liveView(ls *liveSession, withLive bool) liveSessionView {
	return g.liveViewWith(ls, withLive, false)
}

func (g *Gateway) liveViewWith(ls *liveSession, withLive, withStates bool) liveSessionView {
	ls.rollOnce.Do(func() { ls.speakerRoll = g.speakerRollOff() })
	blind := g.blindCompare()
	ls.play.mu.Lock()
	stage := ls.play.stage
	ls.play.mu.Unlock()
	ls.mu.Lock()
	defer ls.mu.Unlock()
	v := liveSessionView{ID: ls.id, Running: ls.running, Title: ls.title, Path: ls.path, Side: ls.side, Inputs: ls.inputs,
		StartedAt: ls.started, EndedAt: ls.ended, Error: ls.err, Stage: stage, Status: ls.status(), Current: ls.current,
		States: []liveStateView{}, Events: []liveEvent{}, Stored: ls.stored, Device: ls.device, MinStoreSeconds: g.cfg.LiveMinStoreSeconds}
	if ls.mic != nil {
		v.Mic, v.MicGraceSeconds = "browser", ls.mic.grace.Seconds()
		if ls.running {
			v.MicAway = ls.mic.away
		}
	}
	secs := ls.stateSeconds()
	grid := live.DefaultGrid()
	keys := make([]string, 0, len(ls.states))
	for k := range ls.states {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return ls.states[keys[i]].first.Before(ls.states[keys[j]].first) })
	labels := map[string]string{}
	// What clients may see of each state: during a blind comparison its context is hidden, so neither its verdict's
	// target nor an effect's prediction can tell what played.
	order := make([]*liveState, len(keys))
	for i, k := range keys {
		h := *ls.states[k]
		h.ctx = h.ctx.hide(blind)
		order[i] = &h
	}
	lock := lockOf(ls.status())
	v.Lock = &lock
	curves := map[string]live.Curves{}
	for i, k := range keys {
		st := ls.states[k]
		sv := liveStateView{Key: k, Label: g.liveLabel(st), Seconds: math.Round(secs[k]*10) / 10, Current: k == ls.current,
			Context: st.ctx.hide(blind), Measurements: st.ids}
		if c, ok := ls.snapshot(k, grid); ok {
			curves[k] = c
			if withStates {
				sv.Curves = &c
			}
			sv.Verdict = g.stateVerdict(ls, order[i], order, c, lock)
		}
		labels[k] = sv.Label
		v.States = append(v.States, sv)
	}
	v.Effects = g.liveEffects(ls, order, curves, labels, secs)
	for _, e := range ls.events {
		if e.Kind == "state" && e.Key != "" {
			e.Label = labels[e.Key]
		}
		v.Events = append(v.Events, e)
	}
	if withLive && ls.eng != nil {
		c := roundCurves(ls.eng.Live(grid))
		v.Live = &c
	}
	return v
}

// liveFrozen is what an ended session keeps once its engine (the decoded track, the spectra) is released.
type liveFrozen struct {
	status live.Status
	secs   map[string]float64
	curves map[string]live.Curves // rounded
}

// freeze keeps the ended session's results and releases its engine.
func (ls *liveSession) freeze() {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.eng == nil {
		return
	}
	f := &liveFrozen{status: ls.eng.Status(), secs: ls.eng.StateSeconds(), curves: map[string]live.Curves{}}
	for _, k := range ls.eng.Keys() {
		if c, _, ok := ls.eng.Snapshot(k, live.DefaultGrid()); ok {
			f.curves[k] = roundCurves(c)
		}
	}
	ls.frozen, ls.eng = f, nil
}

// status, stateSeconds and snapshot read the engine, or what froze of it. Call with ls.mu held.
func (ls *liveSession) status() live.Status {
	if ls.eng == nil {
		if ls.frozen == nil {
			return live.Status{}
		}
		return ls.frozen.status
	}
	return ls.eng.Status()
}

func (ls *liveSession) stateSeconds() map[string]float64 {
	if ls.eng == nil {
		if ls.frozen == nil {
			return map[string]float64{}
		}
		return ls.frozen.secs
	}
	return ls.eng.StateSeconds()
}

func (ls *liveSession) snapshot(key string, g live.Grid) (live.Curves, bool) {
	if ls.eng == nil {
		if ls.frozen == nil {
			return live.Curves{}, false
		}
		c, ok := ls.frozen.curves[key]
		return c, ok
	}
	c, _, ok := ls.eng.Snapshot(key, g)
	return roundCurves(c), ok
}

// liveBusy refuses a live start while one runs or the streamer is busy.
func (g *Gateway) liveBusy() error {
	g.live.mu.Lock()
	running := g.live.cur != nil
	g.live.mu.Unlock()
	if running {
		return fmt.Errorf("%w: a live measurement is running; stop it first", errConflict)
	}
	g.play.mu.Lock()
	busy := g.play.cur
	g.play.mu.Unlock()
	if busy != nil {
		return fmt.Errorf("%w: the streamer is busy with a %s (%s); stop it first", errConflict, busy.owner, busy.title)
	}
	return nil
}

// dropTrack forgets the decoded track (it can be hundreds of MB) when session owner is done with it; a track a newer
// session decoded or took over is left alone.
func (g *Gateway) dropTrack(owner string) {
	g.play.trackMu.Lock()
	if t := g.play.track; t != nil && t.owner == owner {
		g.play.track = nil
	}
	g.play.trackMu.Unlock()
}

// roundCurves keeps what a plot needs: dB to 0.01, degrees to 0.1, trust to 0.001.
func roundCurves(c live.Curves) live.Curves {
	r := func(v []float64, q float64) []float64 {
		out := make([]float64, len(v))
		for i, x := range v {
			out[i] = math.Round(x*q) / q
		}
		return out
	}
	out := live.Curves{Hz: r(c.Hz, 10), Blocks: c.Blocks, Seconds: math.Round(c.Seconds*10) / 10}
	for _, s := range c.Sides {
		out.Sides = append(out.Sides, live.Side{Name: s.Name, DB: r(s.DB, 100), Deg: r(s.Deg, 10), Coh: r(s.Coh, 1000)})
	}
	return out
}

func (g *Gateway) currentLive() *liveSession {
	g.live.mu.Lock()
	defer g.live.mu.Unlock()
	if g.live.cur != nil {
		return g.live.cur
	}
	return g.live.last
}

func (g *Gateway) getLive(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"capture": g.cfg.Capture != nil, "music": g.cfg.Music != nil && g.cfg.Music.Root != "", "streamer": g.volumio != nil}
	if g.cfg.Capture == nil {
		out["captureProblem"] = g.cfg.CaptureProblem
	}
	if ls := g.currentLive(); ls != nil {
		out["session"] = g.sharedLiveView(ls)
	}
	writeJSON(w, http.StatusOK, out)
}

// getLiveSnapshots is every state's average of the current or last session, for overlays.
func (g *Gateway) getLiveSnapshots(w http.ResponseWriter, r *http.Request) {
	ls := g.currentLive()
	if ls == nil {
		fail(w, fmt.Errorf("%w: no live measurement", errNotFound))
		return
	}
	v := g.liveViewWith(ls, false, true)
	writeJSON(w, http.StatusOK, map[string]any{"id": v.ID, "running": v.Running, "states": v.States, "events": v.Events})
}

func (g *Gateway) postLiveStop(w http.ResponseWriter, r *http.Request) {
	g.live.mu.Lock()
	ls := g.live.cur
	g.live.mu.Unlock()
	if ls == nil {
		writeJSON(w, http.StatusOK, map[string]any{"stopped": false})
		return
	}
	ls.play.cancel()
	select {
	case <-ls.done:
	case <-r.Context().Done():
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"stopped": true, "session": g.sharedLiveView(ls)})
}

// liveEvents streams the live view as Server-Sent Events: a "live" event every second while a session runs (and
// once more when it ends), each the view with the live curves.
func (g *Gateway) liveEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		fail(w, errors.New("streaming unsupported"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	tick := time.NewTicker(liveTick)
	defer tick.Stop()
	var sentEnd string
	send := func() bool {
		ls := g.currentLive()
		var payload any = map[string]any{"session": nil}
		if ls != nil {
			v := g.sharedLiveView(ls)
			if !v.Running && sentEnd == v.ID {
				return true // nothing new
			}
			if !v.Running {
				sentEnd = v.ID
			}
			payload = map[string]any{"session": v}
		}
		b, err := json.Marshal(payload)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "event: live\ndata: %s\n\n", b); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	if !send() {
		return
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
			if !send() {
				return
			}
		}
	}
}

// liveStreamLimit ends a live measurement of a network player's music that nobody stopped.
const liveStreamLimit = 30 * time.Minute

// startLiveStreamer starts a live measurement of what a network player is playing through the hub: the reference is
// the hub's ring of what it sent to its output, not a decoded file. Nothing is played, switched or set by it: the
// music is the listener's, at the listener's volume.
func (g *Gateway) startLiveStreamer(ctx context.Context, req liveRequest) (*liveSession, error) {
	switch {
	case req.Path != "":
		return nil, fmt.Errorf("%w: source streamer measures what is playing; leave path out", errBadRequest)
	case req.Side != "" || req.VolumeDB != nil || req.Compare != "":
		return nil, fmt.Errorf("%w: source streamer changes nothing: leave side, volumeDb and compare out", errBadRequest)
	}
	var browser bool
	switch req.Mic {
	case "", "gateway":
	case "browser":
		browser = true
	default:
		return nil, fmt.Errorf("%w: mic %q: want gateway or browser", errBadRequest, req.Mic)
	}
	var cal *calEntry
	if req.Cal != "" {
		c, ok := g.cals.get(req.Cal)
		if !ok {
			return nil, fmt.Errorf("%w: no calibration %q", errNotFound, req.Cal)
		}
		cal = c
	}
	if !browser && g.cfg.Capture == nil {
		return nil, fmt.Errorf("%w: capture is not configured: %s", errUnavailable, g.cfg.CaptureProblem)
	}
	st := g.str.hub.State()
	if st.Session == nil {
		return nil, fmt.Errorf("%w: nothing is playing to the gateway; start the music first", errConflict)
	}
	if g.Snapshot().Blind {
		return nil, errBlind()
	}
	if err := g.liveBusy(); err != nil {
		return nil, err
	}
	var spec capture.Spec
	dev := capture.Device{Index: -1, Name: browserMicName(req.Device)}
	if !browser {
		spec = g.captureSpec(req.Device)
		if err := spec.Check(); err != nil {
			return nil, fmt.Errorf("%w: %v", errBadRequest, err)
		}
		if spec.Rate != media.Rate {
			return nil, fmt.Errorf("%w: the live measurement records at %d Hz", errBadRequest, media.Rate)
		}
		ds, err := g.cfg.Capture.Devices(ctx)
		if err != nil {
			return nil, captureErr(err)
		}
		if dev, err = capture.Pick(ds, spec.Device); err != nil {
			return nil, captureErr(err)
		}
		spec.Known = &dev
	}
	title := st.Session.Meta.Title
	if title == "" {
		title = st.Session.Source
	}
	eng, err := live.NewStream(live.Config{FS: media.Rate, Inputs: 2, RealignEvery: 1})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errUnprocessable, err)
	}
	// The playback slot is held, though nothing is played: no test signal may start under the measurement.
	sctx, cancel := context.WithCancel(context.Background())
	snap := g.Snapshot()
	s := &playSession{id: newID(), owner: "live", kind: playKindStreamer, title: title, side: "LR", started: time.Now(),
		ctx: sctx, cancel: cancel, done: make(chan struct{}), prevSource: snap.Source, prevVolume: snap.VolumeDB, stage: "preparing", token: newID()}
	g.play.mu.Lock()
	if busy := g.play.cur; busy != nil {
		g.play.mu.Unlock()
		cancel()
		return nil, fmt.Errorf("%w: the streamer is busy with a %s (%s); stop it first", errConflict, busy.owner, busy.title)
	}
	g.play.cur = s
	g.play.mu.Unlock()
	g.setActivity(&Activity{Kind: "live", ID: s.id, Stage: "preparing", Title: title, Side: "LR", StartedAt: s.started})
	name := req.Name
	if name == "" {
		name = "live"
	}
	ls := &liveSession{id: s.id, title: title, track: "streamer: " + st.Session.Source + ": " + title, side: "LR", name: name, inputs: 2,
		started: time.Now(), play: s, cal: cal, device: dev.Name, done: make(chan struct{}), eng: eng, states: map[string]*liveState{},
		running: true, stream: true}
	ls.dump = g.newLiveDump(g.cfg.LiveDumpDir, ls.id, map[string]any{"session": ls.id, "track": ls.track, "device": dev.Name, "source": st.Session.Source,
		"format": st.Session.Format})
	if browser {
		ls.mic = g.newLiveMic(dev)
	}
	g.live.mu.Lock()
	if g.live.cur != nil {
		g.live.mu.Unlock()
		err := fmt.Errorf("%w: a live measurement is running; stop it first", errConflict)
		s.fail(err)
		g.endPlayback(s)
		return nil, err
	}
	g.live.cur = ls
	g.live.mu.Unlock()
	if browser {
		g.stageTo(s, "waiting for the browser's microphone")
		go func() { _ = g.listenLive(ls, ls.mic.pipe, streamFile{}) }()
		return ls, nil
	}
	g.stageTo(s, "starting the microphone")
	mic, err := g.cfg.Capture.Open(s.ctx, spec)
	if err != nil {
		return nil, g.abortLive(ls, captureErr(err))
	}
	if err := g.listenLive(ls, mic, streamFile{}); err != nil {
		return nil, err
	}
	return ls, nil
}

// feedLiveReference gives the engine what the hub plays, laid on the recording's clock (which began at began): the
// reference ring's chunks, each where its stamp says it is heard, at the engine's rate. The stamps are only as good
// as the output's knowledge of its own delay; the engine's alignment finds the rest.
func (g *Gateway) feedLiveReference(ls *liveSession, began time.Time) {
	ref := g.str.hub.Reference()
	tl := streamer.NewTimeline(media.Rate, began)
	chunks, seq := ref.Since(0) // what was sent and is still to be heard is part of the recording too
	for {
		for _, c := range chunks {
			l, r := tl.Feed(c)
			if len(l) == 0 {
				continue
			}
			ls.mu.Lock()
			if ls.eng != nil {
				ls.eng.WriteRef(l, r)
			}
			ls.mu.Unlock()
			ls.dump.refSamples(l, r)
		}
		var err error
		if chunks, seq, err = ref.Wait(ls.play.ctx, seq); err != nil {
			return
		}
	}
}
