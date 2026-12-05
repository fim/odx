package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fim/odx/internal/capture"
	"github.com/fim/odx/internal/media"
	"github.com/fim/odx/internal/netx"
	"github.com/fim/odx/internal/signal"
	"github.com/fim/odx/internal/sweep"
	"github.com/fim/odx/internal/unit"
)

// Playback through the DEQX's own streamer (Volumio, the "streaming" input): the gateway serves a file (a test signal
// or a track from the music folder) at a URL the streamer can reach, has the streamer play it, and holds the DEQX on
// the streaming input at a set Master for as long as it plays. Afterwards (or on a failure or a stop) it puts back
// the input and the volume it found, unless someone changed them meanwhile. One playback at a time; the automatic
// measurement and the live transfer function are built on it.

// Activity is what the gateway is doing on its own that clients should show: a playback, an automatic measurement
// or a live measurement, with its stage.
type Activity struct {
	Kind      string    `json:"kind"` // "play", "auto" or "live"
	ID        string    `json:"id"`
	Stage     string    `json:"stage"`
	Title     string    `json:"title,omitempty"`
	Side      string    `json:"side,omitempty"`
	StartedAt time.Time `json:"startedAt"`
}

const (
	playKindSweep = "sweep"
	playKindNoise = "noise"
	playKindTone  = "tone"
	playKindMusic = "music"
	// playKindStreamer is not a playback of the gateway's at all: a live measurement of what a network player is
	// playing through the hub. It holds the playback slot (so no test signal starts under the measurement) and
	// changes nothing on the unit or its streamer.
	playKindStreamer = "streamer"
)

// playHub holds the one playback session.
type playHub struct {
	hold atomic.Pointer[masterHold] // the hold on Master of the playback with no level of its own, while it runs (its mask)
	mu   sync.Mutex
	cur  *playSession
	last *playSession

	trackMu sync.Mutex
	track   *decodedTrack // the last decoded music file, kept for a replay or a live measurement
}

type decodedTrack struct {
	path  string
	audio *media.Audio
	owner string // the session using it: only that session's end drops it
}

// playSession is one playback: what the streamer plays, and what to put back afterwards.
type playSession struct {
	id      string
	owner   string // "play", "auto", "live"
	kind    string
	title   string
	side    string
	compare string
	started time.Time

	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}  // closed once ended and restored
	reassert sync.WaitGroup // the Master re-sets in flight; endPlayback waits for them before restoring

	prevSource unit.Source
	prevVolume float64
	switched   bool        // we switched the input to streaming
	switchedAt time.Time   // g.lastSourceAt as our switch left it: a later write is someone else's
	setVolume  *float64    // Master as we set it
	raiseTo    *float64    // a louder Master, set once our stream plays (never before: the old input would blare)
	target     *float64    // Master for the playback (a comparison's base plus its offset already added); nil: as it is
	held       *float64    // the unit's own Master read before the streamer was told to play: what a playback with no level of its own holds to
	heldGen    uint64      // the generation of volume writes when it was read
	holdM      *masterHold // that hold, while it runs: endPlayback waits for it
	loud       string      // why Master could not be vouched for: the old input is then not switched back in

	hold bool // after the file, keep the unit on the streamer until released (a browser still recording)
	// stopping is set (under mu) as endPlayback begins: no Master re-set may start after it.
	stopping bool

	mu       sync.Mutex
	signal   bool            // the file is a test signal with a silent lead (streamFile.signal)
	complete bool            // the whole file played: not stopped, paused or replaced part-way
	mctx     *MeasureContext // what played, read while the stream played: a recording's context
	token    string          // the stream's URL path element
	rate     int
	frames   int
	frame    func(i int) (float32, float32)
	url      string
	seconds  float64
	stage    string
	err      string
	ended    time.Time
}

// playView is a session as clients see it.
type playView struct {
	ID        string    `json:"id"`
	Owner     string    `json:"owner"`
	Kind      string    `json:"kind"`
	Title     string    `json:"title"`
	Side      string    `json:"side,omitempty"`
	Stage     string    `json:"stage"`
	URL       string    `json:"url,omitempty"`
	Seconds   float64   `json:"seconds,omitempty"`
	StartedAt time.Time `json:"startedAt"`
	EndedAt   time.Time `json:"endedAt,omitzero"`
	Error     string    `json:"error,omitempty"`
	Hold      bool      `json:"hold,omitempty"`
	Complete  bool      `json:"complete"` // the whole file played
	Restore   struct {
		Source   unit.Source `json:"source"`
		VolumeDB *float64    `json:"volumeDb,omitempty"`
	} `json:"restore"`
}

func (s *playSession) view(blind bool) playView {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := playView{ID: s.id, Owner: s.owner, Kind: s.kind, Title: s.title, Side: s.side, Stage: s.stage, URL: s.url,
		Seconds: s.seconds, StartedAt: s.started, EndedAt: s.ended, Error: s.err, Hold: s.hold, Complete: s.complete}
	v.Restore.Source = s.prevSource
	if s.setVolume != nil || s.raiseTo != nil {
		if !blind { // Master carries a blind comparison's offset
			pv := s.prevVolume
			v.Restore.VolumeDB = &pv
		}
	}
	return v
}

func newID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// playOpts is what a playback needs from the DEQX.
type playOpts struct {
	owner, kind, title, side string
	// volume is Master for the playback; nil leaves it alone.
	volume  *float64
	compare string // the comparison in progress that asked for it
}

// beginPlayback claims the streamer, stops whatever it plays, and puts the DEQX on the streaming input at the
// playback's Master (turning down before switching, up only after our stream plays). On any failure it puts back
// what it changed. End the session with endPlayback.
func (g *Gateway) beginPlayback(ctx context.Context, o playOpts) (*playSession, error) {
	s, err := g.claimPlayback(o)
	if err != nil {
		return nil, err
	}
	if err := g.preparePlayback(ctx, s); err != nil {
		return nil, err
	}
	return s, nil
}

// claimPlayback checks that a playback may start and claims the streamer for it, changing nothing on the unit or the
// streamer yet: a request that is refused here has done no work (no decoding, no cached track replaced). Finish with
// preparePlayback, or end the claim with endPlayback.
//
// During a comparison (o.compare names it), a test signal's level is the listener's base volume, not Master: Master
// is that level plus the offset of the option playing, so a measurement of each option keeps the level match, and
// the cap is checked on that Master. Music never sets the volume then (the comparison owns it).
func (g *Gateway) claimPlayback(o playOpts) (*playSession, error) {
	if g.volumio == nil {
		return nil, fmt.Errorf("%w: no streamer is configured (serve --streamer)", errUnavailable)
	}
	if g.unitClient() == nil {
		return nil, errOffline
	}
	snap := g.Snapshot()
	switch {
	case snap.Source == unit.Setup:
		return nil, fmt.Errorf("%w: the unit is in setup mode, which mutes every input; turn it off first", errConflict)
	case o.compare != "" && (snap.Compare == nil || snap.Compare.ID != o.compare):
		return nil, fmt.Errorf("%w: comparison %q is not the one in progress", errConflict, o.compare)
	case snap.Blind && o.compare == "":
		return nil, fmt.Errorf("%w: a blind comparison is in progress; play from the comparison (give its id as \"compare\") or end it first", errConflict)
	case o.compare != "" && o.kind == playKindMusic && o.volume != nil:
		return nil, fmt.Errorf("%w: the comparison sets the volume; leave volumeDb out", errBadRequest)
	}
	var target *float64
	if o.volume != nil {
		v := *o.volume
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, fmt.Errorf("%w: volume %v is not a number", errBadRequest, v)
		}
		if o.compare != "" {
			v = unit.QuantizeVolume(v + snap.cmpApplied) // the base, plus the offset of the option playing
			if o.kind != playKindMusic && v > g.signalCap(o.kind) {
				return nil, fmt.Errorf("%w: at that base volume the option playing needs Master at %.1f dB, above the %s cap of %g dB; give a base %.1f dB lower",
					unit.ErrAboveCeiling, v, o.kind, g.signalCap(o.kind), v-g.signalCap(o.kind))
			}
		}
		if limit := g.cfg.Limits.MaxVolumeDB; v > limit {
			return nil, fmt.Errorf("%w: %.1f dB is above the ceiling of %.1f dB", unit.ErrAboveCeiling, v, limit)
		}
		target = &v
	}
	g.play.mu.Lock()
	if g.play.cur != nil {
		busy := g.play.cur
		g.play.mu.Unlock()
		return nil, fmt.Errorf("%w: the streamer is busy with a %s (%s); stop it first", errConflict, busy.owner, busy.title)
	}
	sctx, cancel := context.WithCancel(context.Background())
	s := &playSession{id: newID(), owner: o.owner, kind: o.kind, title: o.title, side: o.side, compare: o.compare,
		started: time.Now(), ctx: sctx, cancel: cancel, done: make(chan struct{}), prevSource: snap.Source,
		prevVolume: snap.VolumeDB, stage: "preparing", token: newID(), target: target}
	g.play.cur = s
	g.play.mu.Unlock()
	g.setActivity(&Activity{Kind: o.owner, ID: s.id, Stage: "preparing", Title: o.title, Side: o.side, StartedAt: s.started})
	return s, nil
}

// preparePlayback stops whatever the streamer plays and puts the DEQX on the streaming input at the session's Master
// (turning down before switching, up only after our stream plays). What it finds is what endPlayback puts back. On
// a failure it ends the session (restoring what it changed) and returns the error.
func (g *Gateway) preparePlayback(ctx context.Context, s *playSession) error {
	err := func() error {
		c := g.unitClient()
		if c == nil {
			return errOffline
		}
		snap := g.Snapshot()
		s.mu.Lock()
		s.prevSource, s.prevVolume = snap.Source, snap.VolumeDB
		target := s.target
		s.mu.Unlock()
		wctx, wcancel := context.WithTimeout(ctx, 2*g.cfg.CallTimeout)
		defer wcancel()
		// Silence the streamer first, so neither its old stream nor anything switched below plays at a wrong level.
		if np, err := g.volumio.NowPlaying(wctx); err == nil && np.Status == "play" {
			if err := g.volumio.Command(wctx, "stop"); err != nil {
				return fmt.Errorf("stop the streamer: %w", err)
			}
		}
		down := target != nil && *target <= snap.VolumeDB
		if down {
			if err := g.setMaster(wctx, c, *target); err != nil {
				return err
			}
			s.mu.Lock()
			s.setVolume = target
			s.mu.Unlock()
		}
		// Switched even when the snapshot already says streaming: right after another playback's restore, or a
		// switch elsewhere, the unit's reports can still be on their way, and a sweep must not go to another input.
		if err := g.switchSource(wctx, c, unit.Streaming); err != nil {
			return fmt.Errorf("switch to the streaming input: %w", err)
		}
		g.mu.Lock()
		at := g.lastSourceAt
		g.mu.Unlock()
		s.mu.Lock()
		s.switched, s.switchedAt = true, at
		s.mu.Unlock()
		if target != nil && !down {
			s.mu.Lock()
			s.raiseTo = target
			s.mu.Unlock()
		}
		return nil
	}()
	if err != nil {
		s.fail(err)
		g.endPlayback(s)
	}
	return err
}

// setMaster sets Master and waits for the unit's answer.
func (g *Gateway) setMaster(ctx context.Context, c *unit.Client, db float64) error {
	_, err := g.vol.set(ctx, absolute(db), func() float64 { return g.Snapshot().VolumeDB }, c.SetVolume)
	if err != nil {
		return fmt.Errorf("set the volume: %w", err)
	}
	return nil
}

// restore is what the session changed, read under its lock: Master as set, a raise still to come, and whether (and
// when) it switched the input.
func (s *playSession) restore() (setVolume, raiseTo *float64, switched bool, switchedAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.setVolume, s.raiseTo, s.switched, s.switchedAt
}

func (s *playSession) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == "" {
		s.err = err.Error()
	}
}

func (s *playSession) setStage(st string) {
	s.mu.Lock()
	s.stage = st
	s.mu.Unlock()
}

// stageTo sets the session's stage and the snapshot's activity.
func (g *Gateway) stageTo(s *playSession, stage string) {
	s.setStage(stage)
	g.update(func(snap *Snapshot) bool {
		if snap.Activity == nil || snap.Activity.ID != s.id || snap.Activity.Stage == stage {
			return false
		}
		a := *snap.Activity
		a.Stage = stage
		snap.Activity = &a
		return true
	})
}

func (g *Gateway) setActivity(a *Activity) {
	g.update(func(snap *Snapshot) bool {
		if a == nil && snap.Activity == nil {
			return false
		}
		snap.Activity = a
		return true
	})
}

// streamFile is a stereo file the streamer fetches from us.
type streamFile struct {
	title   string
	rate    int
	frames  int
	frame   func(i int) (float32, float32)
	seconds float64
	signal  bool // a test signal with StreamLead's silence first: its Master is nudged during that silence
}

// signalFile makes a test signal into a stream file on side ("L", "R" or "LR").
func floatFile(title string, rate int, l, r []float64) streamFile {
	return streamFile{title: title, rate: rate, frames: len(l), seconds: float64(len(l)) / float64(rate),
		frame: func(i int) (float32, float32) { return float32(l[i]), float32(r[i]) }}
}

// signalFile is a test signal as the streamer plays it: StreamLead of silence, the signal, StreamTail of silence.
// The DEQX's input switch swallows the file's start, and the streamer drops what it still buffers at the end: both
// fall on silence.
func (g *Gateway) signalFile(title string, rate int, l, r []float64) streamFile {
	f := floatFile(title, rate, l, r)
	pad := func(d time.Duration) int {
		if d <= 0 {
			return 0
		}
		return int(math.Round(d.Seconds() * float64(rate)))
	}
	lead, tail := pad(g.cfg.StreamLead), pad(g.cfg.StreamTail)
	if lead == 0 && tail == 0 {
		return f
	}
	f.signal = lead > 0
	inner, n := f.frame, f.frames
	f.frames += lead + tail
	f.seconds = float64(f.frames) / float64(rate)
	f.frame = func(i int) (float32, float32) {
		if i < lead || i >= lead+n {
			return 0, 0
		}
		return inner(i - lead)
	}
	return f
}

// playbackBase is the URL base the streamer reaches us at.
func (g *Gateway) playbackBase(ctx context.Context) (string, error) {
	if g.cfg.PlaybackBaseURL != "" {
		return strings.TrimRight(g.cfg.PlaybackBaseURL, "/"), nil
	}
	ip, err := netx.LocalAddrFor(ctx, g.volumio.Host())
	if err != nil {
		return "", fmt.Errorf("%w: no address of ours the streamer can reach: %v", errUnavailable, err)
	}
	return fmt.Sprintf("http://%s:%d", ip, g.cfg.ListenPort), nil
}

// streamOn has the streamer play f and waits until it reports playing it; then raises Master if the playback is
// louder than what was playing. It returns when the stream started.
func (g *Gateway) streamOn(s *playSession, f streamFile) (time.Time, error) {
	base, err := g.playbackBase(s.ctx)
	if err != nil {
		return time.Time{}, err
	}
	s.mu.Lock()
	s.token = newID()
	s.rate, s.frames, s.frame, s.seconds, s.signal = f.rate, f.frames, f.frame, f.seconds, f.signal
	s.url = base + "/api/play/stream/" + s.token + ".wav"
	url := s.url
	s.mu.Unlock()
	// A playback that sets no level of its own (or runs inside a comparison, which sets Master itself) is not
	// re-set by reassertMaster, and the streamer applies its own stored volume as it starts: the unit's Master is
	// read now, before the streamer is told to play, to be held to (holdPlaybackMaster). Unreadable: not played.
	if g.cfg.PlaybackHold && (s.target == nil || s.compare != "") {
		rctx, rcancel := context.WithTimeout(s.ctx, 2*g.cfg.CallTimeout)
		db, rerr := g.readUnitMaster(rctx)
		rcancel()
		if rerr != nil {
			return time.Time{}, fmt.Errorf("%w: the DEQX's volume could not be read, so the gateway could not hold it while the streamer starts (%v): not played", errUnavailable, rerr)
		}
		s.mu.Lock()
		s.held = &db
		s.heldGen, _, _ = g.vol.state()
		s.mu.Unlock()
	}
	ctx, cancel := context.WithTimeout(s.ctx, g.cfg.CallTimeout)
	err = g.volumio.ReplaceAndPlay(ctx, f.title, url)
	cancel()
	if err != nil {
		return time.Time{}, fmt.Errorf("the streamer did not take the stream: %w", err)
	}
	deadline := time.Now().Add(g.cfg.PlayStartTimeout)
	for {
		np, err := g.volumio.NowPlaying(s.ctx)
		if err == nil && np.Status == "play" && np.URI == url {
			break
		}
		if time.Now().After(deadline) {
			why := "it never reported playing it"
			if err != nil {
				why = err.Error()
			} else if np.URI != url {
				why = fmt.Sprintf("it is on %q", np.URI)
			}
			return time.Time{}, fmt.Errorf("%w: the streamer did not start our stream within %s (%s); can it reach %s?", errUnavailable, g.cfg.PlayStartTimeout, why, base)
		}
		select {
		case <-s.ctx.Done():
			return time.Time{}, s.ctx.Err()
		case <-time.After(g.cfg.PlayPoll):
		}
	}
	at := time.Now()
	if _, raise, _, _ := s.restore(); raise != nil {
		c := g.unitClient()
		if c == nil {
			return time.Time{}, errOffline
		}
		ctx, cancel := context.WithTimeout(s.ctx, g.cfg.CallTimeout)
		err := g.setMaster(ctx, c, *raise)
		cancel()
		if err != nil {
			return time.Time{}, err
		}
		s.mu.Lock()
		s.setVolume, s.raiseTo = raise, nil
		s.mu.Unlock()
	}
	g.reassertMaster(s, at)
	return at, nil
}

// musicReassertMax is the latest a music playback is nudged: the DEQX still swallows its start then.
const musicReassertMax = 4 * time.Second

// holdPlaybackMaster holds Master at db, the unit's own value from before the streamer was told to play, through
// the first PlaybackHoldFor of a playback that sets no level of its own, as the network player's stream is held
// (masterHold: nudges that never go above, someone else's volume adopted, a check at the end). If Master cannot be
// vouched for then, the playback is stopped: the listener hears it end rather than go on at the streamer's volume.
func (g *Gateway) holdPlaybackMaster(s *playSession, started time.Time, db float64) {
	every, window := g.cfg.PlaybackHoldEvery, g.cfg.PlaybackHoldFor
	if every <= 0 {
		every = 1500 * time.Millisecond
	}
	if window <= 0 {
		window = musicReassertMax
	}
	h := &masterHold{
		every: every, margin: min(300*time.Millisecond, every/2), limit: time.Hour, lead: window,
		read:    g.readUnitMaster,
		vol:     g.vol.state,
		write:   g.writeHeldMaster,
		player:  func() (int, time.Time, bool) { return 1, started, true },
		release: func(int) {},
		// The hold ends with the playback (endPlayback waits for it): without this it went on writing Master, and
		// writing a turn-down on the unit back up, long after the music had stopped.
		gone:   func() bool { return s.ctx.Err() != nil },
		settle: g.confirmVolume,
		mem:    &g.holdMem,
		stop: func(_ context.Context, why string) {
			// Master is above what it was and could not be put back. The music is stopped, and the input it
			// came from is NOT switched back in at this volume (endPlayback): silence on the streamer's input
			// rather than the old input blaring.
			s.mu.Lock()
			s.loud = why
			s.mu.Unlock()
			s.cancel()
		},
		logf: func(format string, args ...any) { g.log.Warn(fmt.Sprintf(format, args...)) },
		note: func(format string, args ...any) { g.log.Info(fmt.Sprintf(format, args...)) },
	}
	s.holdM = h
	g.play.hold.Store(h)
	h.startAt(db)
}

// vouchAfterPlayback checks Master at the end of a playback that set no level of its own: if it reads above what
// the playback was held to and nobody has set the volume through the gateway since the hold last stood, it is put
// back (a nudge, as the hold's), and if it still reads above, the playback is marked loud (see endPlayback). When
// someone has set the volume, it is theirs and nothing is done.
func (g *Gateway) vouchAfterPlayback(ctx context.Context, s *playSession) {
	s.mu.Lock()
	already, held := s.loud != "", s.held
	s.mu.Unlock()
	if already || held == nil {
		return
	}
	gen, commanded, known := g.vol.state()
	target := *held
	if known && gen != s.heldGen {
		return // the listener (or a comparison) set the volume during the playback: it is theirs
	}
	got, err := g.readUnitMaster(ctx)
	if err != nil || got <= target+holdSlack {
		return // unreadable: nothing can be said, and nothing was pushed that we know of
	}
	_ = commanded
	if err := g.writeHeldMaster(ctx, gen, target-0.5); err == nil {
		err = g.writeHeldMaster(ctx, gen, target)
		_ = err
	}
	if got, err = g.readUnitMaster(ctx); err == nil && got > target+holdSlack {
		g.confirmVolume(got)
		s.mu.Lock()
		s.loud = fmt.Sprintf("the DEQX's volume was at %.1f dB when the music ended, above the %.1f dB it had before, and could not be put back", got, target)
		s.mu.Unlock()
	}
}

// reassertMaster sets the playback's Master again at VolumeReassert after it started, by a nudge down and back: the
// streamer applies its own stored volume to the DEQX as it begins playing, whichever write lands last wins, and the
// unit can report our value while playing the streamer's (seen live 2026-11-11; a nudge fixed every take).
func (g *Gateway) reassertMaster(s *playSession, started time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A comparison moves Master itself. Music has no silent lead, but the DEQX swallows the first ~5 s of any stream:
	// it is nudged only within musicReassertMax (inaudible; later a nudge would be heard and undo a listener's change).
	if s.stopping {
		return
	}
	if s.target == nil || s.compare != "" {
		if s.held != nil {
			g.holdPlaybackMaster(s, started, *s.held)
		}
		return
	}
	var at []time.Duration
	for _, d := range g.cfg.VolumeReassert {
		if s.signal || d <= musicReassertMax {
			at = append(at, d)
		}
	}
	if len(at) == 0 {
		return
	}
	db := *s.target
	s.reassert.Add(1)
	go func() {
		defer s.reassert.Done()
		for _, d := range at {
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(time.Until(started.Add(d))):
			}
			c := g.unitClient()
			if c == nil {
				return
			}
			if got, err := c.StoredVolume(s.ctx); err == nil && math.Abs(got-db) > 0.3 {
				g.log.Info("playback: the unit's Master changed under the playback", "at", d, "unit", got, "want", db)
			}
			// Nudged down and back, never above: the unit can hold our value in its mixer while the hardware plays
			// at the streamer's, and only a change makes it apply ours (writing the same value does nothing). Once
			// the first write is sent the second always follows, even past a stop, so Master never stays 0.5 dB off
			// (endPlayback waits for both before it restores).
			if err := g.setMaster(s.ctx, c, db-0.5); err != nil {
				if s.ctx.Err() == nil {
					g.log.Warn("playback: set the volume again", "err", err)
				}
				return
			}
			back, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), 2*g.cfg.CallTimeout)
			err := g.setMaster(back, c, db)
			cancel()
			if err != nil {
				g.log.Warn("playback: set the volume back after a nudge", "err", err)
				return
			}
		}
	}()
}

// waitStreamEnd returns when the streamer stops playing our stream, after limit, or when the session is cancelled:
// "played" (its position jumped back from near the end: Volumio replaying it; the gateway stopped it there),
// "restarted" (jumped back earlier: a reconnect cut it short), "ended" (it stopped, or the limit), "replaced"
// (someone else took the streamer) or "stopped" (cancelled).
func (g *Gateway) waitStreamEnd(s *playSession, limit time.Duration) string {
	s.mu.Lock()
	url := s.url
	s.mu.Unlock()
	s.mu.Lock()
	fileMs := int64(s.seconds * 1000)
	s.mu.Unlock()
	began := g.cfg.MusicClock() // the limit is on the music's clock: a file plays in it
	off := 0
	var lastSeek int64
	for {
		select {
		case <-s.ctx.Done():
			return "stopped"
		case <-time.After(g.cfg.PlayPoll):
		}
		if g.cfg.MusicClock().Sub(began) >= limit {
			return "ended"
		}
		np, err := g.volumio.NowPlaying(s.ctx)
		if err != nil {
			continue // a missed poll is not the end
		}
		if np.Status == "play" && np.URI == url {
			off = 0
			// Volumio plays our file as a radio stream: at its end it reconnects and plays it again. Its position
			// jumping back says the file has played; stop it then, during the replay's silent lead. Not at the
			// position's end: the sound trails the position by ~2 s, and that would cut the file's end.
			if fileMs > 0 && np.Seek+1000 < lastSeek {
				ctx, cancel := context.WithTimeout(context.Background(), g.cfg.CallTimeout)
				if err := g.volumio.Command(ctx, "stop"); err != nil {
					g.log.Warn("playback: stop the streamer at the file's end", "err", err)
				}
				cancel()
				// Near the end it is the replay; earlier, a reconnect cut the file short.
				if lastSeek >= fileMs-int64((g.cfg.StreamTail+3*time.Second)/time.Millisecond) {
					return "played" // to the end, by the streamer's own position
				}
				return "restarted"
			}
			lastSeek = np.Seek
			continue
		}
		if off++; off >= 2 {
			if np.URI != url {
				return "replaced"
			}
			return "ended"
		}
	}
}

// endPlayback stops our stream and puts back the input and the volume, unless someone changed them since we set
// them: a listener who turned the volume during the music keeps it. Idempotent.
func (g *Gateway) endPlayback(s *playSession) {
	g.play.mu.Lock()
	if g.play.cur != s {
		g.play.mu.Unlock()
		<-s.done
		return
	}
	g.play.mu.Unlock()
	s.mu.Lock()
	s.stopping = true
	s.mu.Unlock()
	s.cancel()
	s.reassert.Wait() // no re-set may land after the restore below
	s.mu.Lock()
	hold := s.holdM
	s.mu.Unlock()
	hold.wait() // nor the hold's (it ends when the session's context does)
	ctx, cancel := context.WithTimeout(context.Background(), 2*g.cfg.CallTimeout)
	defer cancel()
	s.mu.Lock()
	url := s.url
	s.mu.Unlock()
	if url != "" {
		if np, err := g.volumio.NowPlaying(ctx); err == nil && np.URI == url && np.Status == "play" {
			if err := g.volumio.Command(ctx, "stop"); err != nil {
				g.log.Warn("playback: stop the streamer", "err", err)
			}
		}
	}
	// A playback with no level of its own writes no volume at the end, and the streamer may have pushed its own
	// after the hold's seconds (on a replay, a reconnect): before the old input comes back, Master is checked
	// against what it was held to, and put back if nobody has set it since.
	if s.held != nil {
		g.vouchAfterPlayback(ctx, s)
	}
	s.mu.Lock()
	loud := s.loud
	s.mu.Unlock()
	if loud != "" {
		s.fail(fmt.Errorf("%w: %s. The music was stopped and the DEQX was left on the streamer's input, which is silent, so that the input before does not come back at that volume: set the volume, then choose the input", errUnavailable, loud))
	}
	if c := g.unitClient(); c != nil {
		snap := g.Snapshot()
		setVolume, _, switched, switchedAt := s.restore()
		restoreVol := setVolume != nil && math.Abs(snap.VolumeDB-*setVolume) <= 0.3
		// The input goes back unless someone chose another since: a source write after ours, or a third input
		// reported (the snapshot may still show the old input for a moment after our switch: it is not a third).
		g.mu.Lock()
		ours := g.lastSourceAt.Equal(switchedAt)
		g.mu.Unlock()
		restoreSrc := switched && ours && (snap.Source == unit.Streaming || snap.Source == s.prevSource) &&
			s.prevSource != unit.Streaming && s.prevSource != "" && loud == ""
		// Turn down before switching back; up only after (the old input must not come back loud).
		volFirst := restoreVol && s.prevVolume < snap.VolumeDB
		if volFirst {
			if err := g.setMaster(ctx, c, s.prevVolume); err != nil {
				g.log.Warn("playback: put the volume back", "err", err)
				s.fail(fmt.Errorf("could not put the volume back to %.1f dB: %w", s.prevVolume, err))
			}
		}
		if restoreSrc {
			if err := g.switchSource(ctx, c, s.prevSource); err != nil {
				g.log.Warn("playback: put the input back", "err", err)
				s.fail(fmt.Errorf("could not put the input back to %s: %w", s.prevSource, err))
			} else {
				// The unit's pushes for the switch to streaming may still be on their way, and Mode and Digital
				// Input decide the source as much as Control: re-read the mixer once they have landed.
				select {
				case g.resyncSoon <- struct{}{}:
				default:
				}
			}
		}
		if restoreVol && !volFirst {
			if err := g.setMaster(ctx, c, s.prevVolume); err != nil {
				g.log.Warn("playback: put the volume back", "err", err)
				s.fail(fmt.Errorf("could not put the volume back to %.1f dB: %w", s.prevVolume, err))
			}
		}
	} else if setVolume, _, switched, _ := s.restore(); switched || setVolume != nil {
		s.fail(errors.New("the unit was offline at the end: the input and volume were not put back"))
	}
	s.mu.Lock()
	s.ended = time.Now()
	s.frame = nil // the stream is over; what it played (a decoded track, hundreds of MB) can go
	if s.stage != "failed" {
		s.stage = "ended"
		if s.err != "" {
			s.stage = "failed"
		}
	}
	s.mu.Unlock()
	g.play.mu.Lock()
	g.play.cur, g.play.last = nil, s
	g.dropTrack(s.id) // only the track this session decoded or took over
	g.play.mu.Unlock()
	g.update(func(snap *Snapshot) bool {
		if snap.Activity == nil || snap.Activity.ID != s.id {
			return false
		}
		snap.Activity = nil
		return true
	})
	close(s.done)
}

// stopPlayback cancels the session in progress (its owner ends it and restores).
func (g *Gateway) stopPlayback() *playSession {
	g.play.mu.Lock()
	s := g.play.cur
	g.play.mu.Unlock()
	if s != nil {
		s.cancel()
	}
	return s
}

// ---- HTTP ----

func (g *Gateway) playRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/play", g.getPlay)
	mux.HandleFunc("POST /api/play", g.notAuditioning(g.postPlay))
	mux.HandleFunc("POST /api/play/stop", g.postPlayStop)
	mux.HandleFunc("GET /api/play/stream/{file}", g.getPlayStream)
	mux.HandleFunc("GET /api/noise.wav", g.getNoiseWAV)
	mux.HandleFunc("GET /api/tone.wav", g.getToneWAV)
	mux.HandleFunc("GET /api/music", g.getMusic)
	mux.HandleFunc("GET /api/capture/devices", g.getCaptureDevices)
	mux.HandleFunc("POST /api/capture/test", g.postCaptureTest)
}

func (g *Gateway) getPlay(w http.ResponseWriter, r *http.Request) {
	g.play.mu.Lock()
	cur, last := g.play.cur, g.play.last
	g.play.mu.Unlock()
	blind := g.Snapshot().Blind
	out := map[string]any{"streamer": g.volumio != nil, "music": g.cfg.Music != nil && g.cfg.Music.Root != "",
		"capture": g.cfg.Capture != nil, "maxSweepDb": g.cfg.MaxSweepDB, "maxNoiseDb": g.cfg.MaxNoiseDB, "maxVolumeDb": g.cfg.Limits.MaxVolumeDB}
	g.play.trackMu.Lock()
	if t := g.play.track; t != nil {
		out["cachedTrack"] = t.path // decoded and held in memory
	}
	g.play.trackMu.Unlock()
	if cur != nil {
		out["active"] = cur.view(blind)
	}
	if last != nil {
		out["last"] = last.view(blind)
	}
	writeJSON(w, http.StatusOK, out)
}

// playRequest starts a playback: a test signal at a Master within its cap, or a music file.
type playRequest struct {
	Kind     string        `json:"kind"`     // sweep | noise | tone | music
	Side     string        `json:"side"`     // L | R | both (default both)
	LevelDB  *float64      `json:"levelDb"`  // Master for a test signal (required)
	VolumeDB *float64      `json:"volumeDb"` // Master for music (optional: left alone)
	Sweep    *sweep.Params `json:"sweep"`
	Noise    *signal.Noise `json:"noise"`
	Tone     *signal.Tone  `json:"tone"`
	Path     string        `json:"path"` // a music file, relative to the music folder
	Compare  string        `json:"compare"`
	// Hold keeps the unit on the streamer after the file ends (stage "played") until POST /api/play/stop, so a
	// recording made elsewhere (a browser) ends before the input and volume go back. At most PlayHoldLimit.
	Hold bool `json:"hold"`
}

// sideCode normalises a side: "L", "R" or "LR".
func sideCode(s string) (string, error) {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "L", "LEFT":
		return "L", nil
	case "R", "RIGHT":
		return "R", nil
	case "", "LR", "BOTH":
		return "LR", nil
	}
	return "", fmt.Errorf("%w: side %q is not L, R or both", errBadRequest, s)
}

// signalCap is the highest Master a test signal of kind may play at.
func (g *Gateway) signalCap(kind string) float64 {
	if kind == playKindSweep {
		return g.cfg.MaxSweepDB
	}
	return g.cfg.MaxNoiseDB
}

// checkSignalLevel refuses a test signal's Master above its cap.
func (g *Gateway) checkSignalLevel(kind string, level *float64) error {
	if level == nil {
		return fmt.Errorf("%w: give levelDb, the Master volume the %s plays at (at most %g dB)", errBadRequest, kind, g.signalCap(kind))
	}
	if v := *level; math.IsNaN(v) || math.IsInf(v, 0) || v > g.signalCap(kind) {
		return fmt.Errorf("%w: a %s plays at %g dB at most, not %g", errBadRequest, kind, g.signalCap(kind), v)
	}
	return nil
}

// buildFile makes the file a request plays, and its title.
func (g *Gateway) buildFile(ctx context.Context, req *playRequest, side, owner string) (streamFile, error) {
	switch req.Kind {
	case playKindSweep:
		p := sweep.Defaults()
		if req.Sweep != nil {
			p = *req.Sweep
		}
		if err := p.Validate(); err != nil {
			return streamFile{}, fmt.Errorf("%w: %v", errBadRequest, err)
		}
		chans, _, err := p.Stereo(side)
		if err != nil {
			return streamFile{}, fmt.Errorf("%w: %v", errBadRequest, err)
		}
		return g.signalFile("odx sweep "+side, p.FS, chans[0], chans[1]), nil
	case playKindNoise:
		p := signal.DefaultNoise()
		if req.Noise != nil {
			p = *req.Noise
		}
		if err := p.Validate(); err != nil {
			return streamFile{}, fmt.Errorf("%w: %v", errBadRequest, err)
		}
		chans, _ := signal.Stereo(p.Samples(), side)
		return g.signalFile("odx pink noise "+side, p.FS, chans[0], chans[1]), nil
	case playKindTone:
		p := signal.DefaultTone()
		if req.Tone != nil {
			p = *req.Tone
		}
		if err := p.Validate(); err != nil {
			return streamFile{}, fmt.Errorf("%w: %v", errBadRequest, err)
		}
		chans, _ := signal.Stereo(p.Samples(), side)
		return g.signalFile(fmt.Sprintf("odx tone %g Hz %s", p.Hz, side), p.FS, chans[0], chans[1]), nil
	case playKindMusic:
		a, err := g.decodeTrack(ctx, req.Path, owner)
		if err != nil {
			return streamFile{}, err
		}
		return musicFile(trackTitle(req.Path), a, side), nil
	}
	return streamFile{}, fmt.Errorf("%w: kind %q is not sweep, noise, tone or music", errBadRequest, req.Kind)
}

// musicFile is a track as served: stereo as it is, or one side only (the other silent) carrying the mix of both
// channels, so a single speaker plays the whole track.
func musicFile(title string, a *media.Audio, side string) streamFile {
	f := streamFile{title: title, rate: a.Rate, frames: len(a.L), seconds: a.Seconds()}
	switch side {
	case "L":
		f.frame = func(i int) (float32, float32) { return 0.5 * (a.L[i] + a.R[i]), 0 }
	case "R":
		f.frame = func(i int) (float32, float32) { return 0, 0.5 * (a.L[i] + a.R[i]) }
	default:
		f.frame = func(i int) (float32, float32) { return a.L[i], a.R[i] }
	}
	return f
}

func trackTitle(path string) string {
	name := path[strings.LastIndex(path, "/")+1:]
	if i := strings.LastIndex(name, "."); i > 0 {
		name = name[:i]
	}
	return name
}

// decodeTrack decodes a music file for session owner, keeping it (the same file again is not decoded again; it
// becomes owner's).
func (g *Gateway) decodeTrack(ctx context.Context, path, owner string) (*media.Audio, error) {
	if g.cfg.Music == nil || g.cfg.Music.Root == "" {
		return nil, fmt.Errorf("%w: no music folder is configured (serve --music-dir)", errUnavailable)
	}
	g.play.trackMu.Lock()
	defer g.play.trackMu.Unlock()
	if t := g.play.track; t != nil && t.path == path {
		t.owner = owner
		return t.audio, nil
	}
	a, err := g.cfg.Music.Decode(ctx, path)
	if err != nil {
		return nil, mediaErr(err)
	}
	g.play.track = &decodedTrack{path: path, audio: a, owner: owner}
	return a, nil
}

func mediaErr(err error) error {
	switch {
	case errors.Is(err, media.ErrBadPath), errors.Is(err, media.ErrNotAudio):
		return fmt.Errorf("%w: %v", errBadRequest, err)
	case errors.Is(err, media.ErrNotFound):
		return fmt.Errorf("%w: %v", errNotFound, err)
	case errors.Is(err, media.ErrNoFFmpeg):
		return fmt.Errorf("%w: %v", errUnavailable, err)
	}
	return fmt.Errorf("%w: %v", errUnprocessable, err)
}

// postPlay plays a test signal or a track through the streamer, and answers once it plays. The DEQX goes back to its
// input and volume when it ends or on POST /api/play/stop.
func (g *Gateway) postPlay(w http.ResponseWriter, r *http.Request) {
	var req playRequest
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	side, err := sideCode(req.Side)
	if err != nil {
		fail(w, err)
		return
	}
	var vol *float64
	switch req.Kind {
	case playKindSweep, playKindNoise, playKindTone:
		// During a comparison the level is the listener's base volume: claimPlayback adds the option's offset and checks the
		// Master that makes against the cap.
		if req.Compare == "" || req.LevelDB == nil {
			if err := g.checkSignalLevel(req.Kind, req.LevelDB); err != nil {
				fail(w, err)
				return
			}
		}
		if req.VolumeDB != nil {
			fail(w, fmt.Errorf("%w: a test signal's Master is levelDb", errBadRequest))
			return
		}
		vol = req.LevelDB
	case playKindMusic:
		if req.LevelDB != nil {
			fail(w, fmt.Errorf("%w: music's Master is volumeDb (optional)", errBadRequest))
			return
		}
		vol = req.VolumeDB
	}
	switch req.Kind {
	case playKindSweep, playKindNoise, playKindTone, playKindMusic:
	default:
		fail(w, fmt.Errorf("%w: kind %q is not sweep, noise, tone or music", errBadRequest, req.Kind))
		return
	}
	if req.Kind == playKindMusic && (g.cfg.Music == nil || g.cfg.Music.Root == "") {
		fail(w, fmt.Errorf("%w: no music folder is configured (serve --music-dir)", errUnavailable))
		return
	}
	// The streamer is claimed before anything is decoded or generated: a refused request does no work.
	title := req.Kind
	if req.Kind == playKindMusic {
		title = trackTitle(req.Path)
	}
	s, err := g.claimPlayback(playOpts{owner: "play", kind: req.Kind, title: title, side: side, volume: vol, compare: req.Compare})
	if err != nil {
		fail(w, err)
		return
	}
	s.hold = req.Hold
	f, err := g.buildFile(r.Context(), &req, side, s.id)
	if err == nil {
		s.mu.Lock()
		s.title = f.title
		s.mu.Unlock()
		err = g.preparePlayback(r.Context(), s)
	} else {
		s.fail(err)
		g.endPlayback(s)
	}
	if err != nil {
		fail(w, err)
		return
	}
	started := make(chan error, 1)
	go func() {
		defer g.endPlayback(s)
		g.stageTo(s, "starting")
		if _, err := g.streamOn(s, f); err != nil {
			s.fail(err)
			started <- err
			return
		}
		g.stageTo(s, "playing")
		playing := time.Now()
		mctx := g.captureContext(contextRequest{}, ChainProfile) // what the microphone hears is what plays now
		s.mu.Lock()
		s.mctx = mctx
		s.mu.Unlock()
		started <- nil
		why := g.waitStreamEnd(s, time.Duration((f.seconds+5)*float64(time.Second)))
		switch {
		case why == "replaced":
			s.fail(errors.New("something else took over the streamer before the file ended"))
			return
		case why == "played": // the streamer's position reached the end
		case why == "restarted":
			s.fail(errors.New("the streamer restarted the file part-way"))
			return
		case why != "ended" || time.Since(playing) < time.Duration((f.seconds-0.5)*float64(time.Second)):
			return // stopped, or paused part-way: not complete
		}
		s.mu.Lock()
		s.complete = true
		s.mu.Unlock()
		if s.hold {
			g.stageTo(s, "played")
			select {
			case <-s.ctx.Done(): // released (POST /api/play/stop)
			case <-time.After(g.cfg.PlayHoldLimit):
			}
		}
	}()
	if err := <-started; err != nil {
		<-s.done
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.view(g.Snapshot().Blind))
}

func (g *Gateway) postPlayStop(w http.ResponseWriter, r *http.Request) {
	s := g.stopPlayback()
	if s == nil {
		writeJSON(w, http.StatusOK, map[string]any{"stopped": false})
		return
	}
	select {
	case <-s.done:
	case <-r.Context().Done():
		return
	case <-time.After(3 * g.cfg.CallTimeout):
	}
	writeJSON(w, http.StatusOK, map[string]any{"stopped": true, "session": s.view(g.Snapshot().Blind)})
}

// getPlayStream serves the file of the session in progress (or the one just ended) to the streamer, by the token in
// its URL: nothing else of the music folder is reachable this way.
func (g *Gateway) getPlayStream(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSuffix(r.PathValue("file"), ".wav")
	g.play.mu.Lock()
	var s *playSession
	for _, c := range []*playSession{g.play.cur, g.play.last} {
		if c != nil {
			c.mu.Lock()
			if c.token == token && c.frame != nil {
				s = c
			}
			c.mu.Unlock()
		}
	}
	g.play.mu.Unlock()
	if s == nil {
		fail(w, fmt.Errorf("%w: no such stream", errNotFound))
		return
	}
	s.mu.Lock()
	rd := media.NewWAVReader(s.rate, s.frames, s.frame)
	s.mu.Unlock()
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, "", time.Time{}, rd)
}

func (g *Gateway) getNoiseWAV(w http.ResponseWriter, r *http.Request) {
	p := signal.DefaultNoise()
	q := r.URL.Query()
	if err := queryFloats(q, map[string]*float64{"seconds": &p.Seconds, "level": &p.LevelDB, "from": &p.From, "to": &p.To}, &p.FS, "ch"); err != nil {
		fail(w, err)
		return
	}
	if err := p.Validate(); err != nil {
		fail(w, fmt.Errorf("%w: %v", errBadRequest, err))
		return
	}
	chans, err := signal.Stereo(p.Samples(), q.Get("ch"))
	if err != nil {
		fail(w, fmt.Errorf("%w: %v", errBadRequest, err))
		return
	}
	serveFloatWAV(w, r, fmt.Sprintf("odx-pink-%gs-%gdB.wav", p.Seconds, p.LevelDB), p.FS, chans)
}

func (g *Gateway) getToneWAV(w http.ResponseWriter, r *http.Request) {
	p := signal.DefaultTone()
	q := r.URL.Query()
	if err := queryFloats(q, map[string]*float64{"seconds": &p.Seconds, "level": &p.LevelDB, "hz": &p.Hz}, &p.FS, "ch"); err != nil {
		fail(w, err)
		return
	}
	if err := p.Validate(); err != nil {
		fail(w, fmt.Errorf("%w: %v", errBadRequest, err))
		return
	}
	chans, err := signal.Stereo(p.Samples(), q.Get("ch"))
	if err != nil {
		fail(w, fmt.Errorf("%w: %v", errBadRequest, err))
		return
	}
	serveFloatWAV(w, r, fmt.Sprintf("odx-tone-%gHz-%gdB.wav", p.Hz, p.LevelDB), p.FS, chans)
}

func serveFloatWAV(w http.ResponseWriter, r *http.Request, name string, rate int, chans [][]float64) {
	f := floatFile(name, rate, chans[0], chans[1])
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename=%q`, name))
	http.ServeContent(w, r, "", time.Time{}, media.NewWAVReader(rate, f.frames, f.frame))
}

// queryFloats reads the named float parameters and fs; any other key besides extra is refused.
func queryFloats(q map[string][]string, floats map[string]*float64, fs *int, extra ...string) error {
	for k, vs := range q {
		v := vs[0]
		if dst, ok := floats[k]; ok {
			var f float64
			if _, err := fmt.Sscan(v, &f); err != nil {
				return fmt.Errorf("%w: %s=%q is not a number", errBadRequest, k, v)
			}
			*dst = f
			continue
		}
		if k == "fs" {
			if _, err := fmt.Sscan(v, fs); err != nil {
				return fmt.Errorf("%w: fs=%q is not a sample rate", errBadRequest, v)
			}
			continue
		}
		known := false
		for _, e := range extra {
			known = known || e == k
		}
		if !known {
			return fmt.Errorf("%w: unknown parameter %q", errBadRequest, k)
		}
	}
	return nil
}

func (g *Gateway) getMusic(w http.ResponseWriter, r *http.Request) {
	if g.cfg.Music == nil || g.cfg.Music.Root == "" {
		fail(w, fmt.Errorf("%w: no music folder is configured (serve --music-dir)", errUnavailable))
		return
	}
	l, err := g.cfg.Music.List(r.URL.Query().Get("path"))
	if err != nil {
		fail(w, mediaErr(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"dir": l.Dir, "parent": l.Parent, "entries": l.Entries, "ffmpeg": g.cfg.Music.FFmpeg != ""})
}

// captureSpec is the gateway's capture spec with a request's device name, if any.
func (g *Gateway) captureSpec(device string) capture.Spec {
	s := capture.Spec{Device: g.cfg.CaptureDevice}
	if device != "" {
		s.Device = device
	}
	return s
}

func captureErr(err error) error {
	switch {
	case errors.Is(err, capture.ErrNoDevice), errors.Is(err, capture.ErrNoFFmpeg), errors.Is(err, capture.ErrPermission), errors.Is(err, capture.ErrSilent),
		errors.Is(err, capture.ErrUnsupported):
		return fmt.Errorf("%w: %v", errUnavailable, err)
	}
	return err
}

func (g *Gateway) getCaptureDevices(w http.ResponseWriter, r *http.Request) {
	if g.cfg.Capture == nil {
		fail(w, fmt.Errorf("%w: capture is not configured: %s", errUnavailable, g.cfg.CaptureProblem))
		return
	}
	ds, err := g.cfg.Capture.Devices(r.Context())
	if err != nil {
		fail(w, captureErr(err))
		return
	}
	spec := g.captureSpec("")
	out := map[string]any{"devices": ds, "want": spec.Device, "host": g.hostName()}
	if d, err := capture.Pick(ds, spec.Device); err == nil {
		out["device"] = d
	} else {
		out["problem"] = err.Error()
	}
	writeJSON(w, http.StatusOK, out)
}

// hostName names the computer the gateway runs on, for people: the configured name, else the host name's first label.
func (g *Gateway) hostName() string {
	if g.cfg.HostName != "" {
		return g.cfg.HostName
	}
	h, _ := os.Hostname()
	return strings.Split(h, ".")[0]
}

// postCaptureTest records a moment from the microphone and reports its level: the check that ffmpeg runs, the
// device is there and the system lets the gateway hear it. {"seconds"?: 0.5–5 (default 1), "device"?}.
func (g *Gateway) postCaptureTest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Seconds float64 `json:"seconds"`
		Device  string  `json:"device"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if req.Seconds == 0 {
		req.Seconds = 1
	}
	if !(req.Seconds >= 0.5 && req.Seconds <= 5) {
		fail(w, fmt.Errorf("%w: seconds must be 0.5–5", errBadRequest))
		return
	}
	if g.cfg.Capture == nil {
		fail(w, fmt.Errorf("%w: capture is not configured: %s", errUnavailable, g.cfg.CaptureProblem))
		return
	}
	rec, err := capture.Record(r.Context(), g.cfg.Capture, g.captureSpec(req.Device), req.Seconds)
	if err != nil {
		fail(w, captureErr(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"device": rec.Device, "rate": rec.Rate, "seconds": req.Seconds,
		"peakDbfs": round2(rec.PeakDBFS()), "rmsDbfs": round2(rec.RMSDBFS()), "clipped": rec.PeakDBFS() > -0.01})
}

// playedContext is the context of the playback id (the one in progress or the last), once it played to the end.
func (g *Gateway) playedContext(id string) (*MeasureContext, error) {
	g.play.mu.Lock()
	var s *playSession
	for _, c := range []*playSession{g.play.cur, g.play.last} {
		if c != nil && c.id == id {
			s = c
		}
	}
	g.play.mu.Unlock()
	if s == nil {
		return nil, fmt.Errorf("%w: no playback %q (another one has played since)", errNotFound, id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.complete || s.mctx == nil {
		return nil, fmt.Errorf("%w: the sweep did not play to the end (stopped, paused or replaced on the streamer)", errConflict)
	}
	return s.mctx, nil
}
