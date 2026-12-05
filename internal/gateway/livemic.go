package gateway

import (
	"context"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/fim/odx/internal/capture"
	"github.com/fim/odx/internal/media"
	"github.com/fim/odx/internal/origin"
)

// A live measurement with the microphone on the device viewing the page (POST /api/live {"mic":"browser"}): the page
// streams it to GET /api/live/mic?token=<micToken>, a WebSocket of binary messages, each little-endian float32 mono
// samples at 48 kHz. The samples feed the session's capture.Pipe.
//
// The socket closing does not end the measurement: pages get left, reloaded and locked while the music plays. Once
// the microphone has sent anything, its going away starts a grace (Config.BrowserMicGrace) in which the gateway feeds
// the pipe digital silence at real time, so the recording's sample clock keeps pace with what plays (a gap without
// samples would shift the recording against the reference; the engine skips the zeros and finds the music again
// afterwards). The silence makes the recording as long as the music since its first sample, so what played between
// the page's last sample and its socket closing (a locked phone suspends the page before its connection goes) is
// filled too. POST /api/live/mic/resume hands a page a fresh token for the same session; a microphone connecting
// with it takes over from the silence. Only when none does within the grace does the session end. Both the silence
// and the grace are counted on Config.MusicClock: the music's time.

// errBrowserMicGone is the session's error when the page's microphone stopped and did not come back.
var errBrowserMicGone = fmt.Errorf("%w: the browser's microphone disconnected (the page was closed, or lost its connection to the gateway) and did not come back", errUnavailable)

// micFillBlock is how often the silence standing in for an absent microphone is pushed.
const micFillBlock = 100 * time.Millisecond

// liveMic is a microphone on the device viewing the page, streamed to GET /api/live/mic.
type liveMic struct {
	pipe  *capture.Pipe
	grace time.Duration
	// pushed counts the samples in the pipe, the microphone's and the silence's: the recording's length.
	pushed atomic.Int64

	// Under liveSession.mu.
	token string    // one-time: given to the page that started (or resumed) the session, spent by its connection
	taken bool      // a socket holds the microphone
	sent  bool      // a microphone has delivered samples: the recording has begun, and its clock is to be kept
	began time.Time // on the music's clock, when the recording's first sample was heard (set with sent)
	away  time.Time
	fill  *micFill // the silence fed while the microphone is away; nil while one sends
}

// micFill is a running silence filler: closing stop makes it catch up to now and return, done closes once it has.
type micFill struct {
	stop, done chan struct{}
}

// liveMic connects the browser's microphone. GET is not guarded by sameOriginJSON, so the origin policy is applied
// here: a page on another origin must not feed the measurement, whatever token it has.
func (g *Gateway) liveMic(policy *origin.Policy) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !policy.Allowed(r) {
			fail(w, fmt.Errorf("%w: cross-origin microphones are not allowed (a page served under another name can be allowed with serve --allowed-host)", errForbidden))
			return
		}
		ls, err := g.takeLiveMic(r.URL.Query().Get("token"))
		if err != nil {
			fail(w, err)
			return
		}
		c, err := websocket.Accept(w, r, nil) // answers a failed upgrade itself
		if err != nil {
			ls.mu.Lock()
			ls.mic.taken = false // nothing connected: the page may try again
			ls.mu.Unlock()
			return
		}
		g.feedLiveMic(c, ls)
	}
}

// takeLiveMic spends the token of the session waiting for the browser's microphone.
func (g *Gateway) takeLiveMic(token string) (*liveSession, error) {
	refused := fmt.Errorf("%w: no live measurement is waiting for this microphone (the token is wrong or was replaced, or its session ended)", errForbidden)
	g.live.mu.Lock()
	ls := g.live.cur
	g.live.mu.Unlock()
	if ls == nil || ls.mic == nil || token == "" {
		return nil, refused
	}
	select {
	case <-ls.mic.pipe.Done():
		return nil, fmt.Errorf("%w: the live measurement this token was for has ended", errForbidden)
	default:
	}
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if subtle.ConstantTimeCompare([]byte(token), []byte(ls.mic.token)) != 1 {
		return nil, refused
	}
	if ls.mic.taken {
		return nil, fmt.Errorf("%w: a microphone is already connected to this live measurement", errConflict)
	}
	ls.mic.taken = true
	return ls, nil
}

// postLiveMicResume gives a page a fresh token for the running session's browser microphone while it is away (the
// old token is spent). Refused while a microphone is connected: a second page must not cut off the one measuring.
func (g *Gateway) postLiveMicResume(w http.ResponseWriter, r *http.Request) {
	g.live.mu.Lock()
	ls := g.live.cur
	g.live.mu.Unlock()
	if ls == nil || ls.mic == nil {
		fail(w, fmt.Errorf("%w: no live measurement with the browser's microphone is running", errConflict))
		return
	}
	select {
	case <-ls.mic.pipe.Done():
		fail(w, fmt.Errorf("%w: the live measurement has ended", errConflict))
		return
	default:
	}
	ls.mu.Lock()
	m := ls.mic
	var err error
	switch {
	case m.taken:
		err = fmt.Errorf("%w: a microphone is connected to this live measurement (on another page or device?)", errConflict)
	case m.away.IsZero():
		err = fmt.Errorf("%w: the live measurement's microphone is not away: it has not connected yet", errConflict)
	default:
		m.token = newID() + newID()
	}
	token := m.token
	ls.mu.Unlock()
	if err != nil {
		fail(w, err)
		return
	}
	g.log.Info("live: a page resumes the browser's microphone", "session", ls.id)
	v := g.sharedLiveView(ls)
	v.MicToken = token
	writeJSON(w, http.StatusOK, v)
}

// feedLiveMic pushes the socket's samples into the session until either ends: the session ending (the pipe closes)
// closes the socket normally; the socket closing leaves the microphone away (micGone).
func (g *Gateway) feedLiveMic(c *websocket.Conn, ls *liveSession) {
	p := ls.mic.pipe
	c.SetReadLimit(browserMicMessage)
	ctx, cancel := context.WithCancel(context.Background())
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		select {
		case <-p.Done():
			c.Close(websocket.StatusNormalClosure, "the live measurement ended")
		case <-ctx.Done():
			c.CloseNow()
		}
	}()
	defer func() {
		cancel()
		<-closed
	}()
	first := true
	for {
		typ, b, err := c.Read(ctx)
		if err != nil {
			g.micGone(ls)
			return
		}
		x, err := float32LE(typ, b)
		if err != nil {
			g.log.Warn("live: the browser's microphone", "err", err)
			p.End(fmt.Errorf("%w: the browser's microphone sent what the gateway cannot read: %v", errBadRequest, err))
			return
		}
		if first {
			g.micBack(ls, len(x)) // the silence stops just where these samples begin
			first = false
		}
		if err := p.Push(x); err != nil {
			if !errors.Is(err, capture.ErrPipeClosed) { // an overrun; a closed pipe is the session having ended
				g.log.Warn("live: the browser's microphone", "err", err)
			}
			return // the pipe has ended: its watcher closes the socket
		}
		ls.mic.pushed.Add(int64(len(x)))
	}
}

// micGone is the socket closing. Before the microphone sent anything there is no recording to keep on time and the
// session ends, as a page that never started; after, the microphone is away and the silence filler starts (unless it
// already runs: a resumed socket that closed before sending leaves the first absence's grace counting).
func (g *Gateway) micGone(ls *liveSession) {
	m := ls.mic
	select {
	case <-m.pipe.Done():
		ls.mu.Lock()
		m.taken = false
		ls.mu.Unlock()
		return // the session ended first
	default:
	}
	ls.mu.Lock()
	m.taken = false
	if !m.sent {
		ls.mu.Unlock()
		m.pipe.End(errBrowserMicGone)
		return
	}
	if m.fill == nil {
		m.away = time.Now()
		m.fill = &micFill{stop: make(chan struct{}), done: make(chan struct{})}
		go g.fillLiveMic(m, m.fill, m.began)
		g.log.Info("live: the browser's microphone went away; waiting for it", "session", ls.id, "grace", m.grace)
	}
	ls.mu.Unlock()
	g.refreshLiveView(ls)
}

// micBack is a connected microphone's first n samples: the silence filler (if any) catches up to now and stops
// before they are pushed, so the recording runs on without a gap or an overlap. The very first ones begin the
// recording, as long ago as they last.
func (g *Gateway) micBack(ls *liveSession, n int) {
	m := ls.mic
	ls.mu.Lock()
	f := m.fill
	away := m.away
	if !m.sent {
		m.began = g.cfg.MusicClock().Add(-time.Duration(float64(n) / media.Rate * float64(time.Second)))
	}
	m.fill, m.away, m.sent = nil, time.Time{}, true
	ls.mu.Unlock()
	if f == nil {
		return
	}
	close(f.stop)
	<-f.done
	g.log.Info("live: the browser's microphone is back", "session", ls.id, "away", time.Since(away).Round(time.Millisecond))
	g.refreshLiveView(ls)
}

// fillLiveMic pushes digital silence into m's pipe until the recording is as long as the music since it began (at
// began), counted on the music's clock (Config.MusicClock) rather than by the ticks, so a late tick never shortens
// the recording. It ends the pipe with errBrowserMicGone once the grace has run on that clock, and returns when
// stopped (after catching up to now) or when the pipe ends.
func (g *Gateway) fillLiveMic(m *liveMic, f *micFill, began time.Time) {
	defer close(f.done)
	p := m.pipe
	from := g.cfg.MusicClock()
	tick := time.NewTicker(micFillBlock)
	defer tick.Stop()
	zeros := make([]float64, media.Rate/10)
	catchUp := func(now time.Time) error {
		for n := int64(now.Sub(began).Seconds()*media.Rate) - m.pushed.Load(); n > 0; {
			k := min(n, int64(len(zeros)))
			if err := p.Push(zeros[:k]); err != nil {
				return err
			}
			m.pushed.Add(k)
			n -= k
		}
		return nil
	}
	for {
		select {
		case <-f.stop:
			_ = catchUp(g.cfg.MusicClock()) // an error is the pipe having ended: the session sees it
			return
		case <-p.Done():
			return
		case <-tick.C:
			now := g.cfg.MusicClock()
			if now.Sub(from) >= m.grace {
				p.End(errBrowserMicGone)
				return
			}
			if err := catchUp(now); err != nil {
				if !errors.Is(err, capture.ErrPipeClosed) {
					g.log.Warn("live: filling the browser's microphone's absence", "err", err)
				}
				return
			}
		}
	}
}

// float32LE decodes a message of little-endian float32 samples.
func float32LE(typ websocket.MessageType, b []byte) ([]float64, error) {
	if typ != websocket.MessageBinary {
		return nil, errors.New("a text message; want binary float32 samples")
	}
	if len(b)%4 != 0 {
		return nil, fmt.Errorf("%d bytes is not a whole number of float32 samples", len(b))
	}
	x := make([]float64, len(b)/4)
	for i := range x {
		v := float64(math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:])))
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, fmt.Errorf("sample %d is %v", i, v)
		}
		x[i] = v
	}
	return x, nil
}
