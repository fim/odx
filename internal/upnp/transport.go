package upnp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/fim/odx/internal/streamer"
)

// AVTransport's states.
const (
	stNoMedia       = "NO_MEDIA_PRESENT"
	stStopped       = "STOPPED"
	stTransitioning = "TRANSITIONING" // fetching, or skipping to a seek's target
	stPlaying       = "PLAYING"
	stPaused        = "PAUSED_PLAYBACK"
)

var (
	errNoTransition  = errUPnP(701, "Transition not available")
	errSeekMode      = errUPnP(710, "Seek mode not supported")
	errSeekTarget    = errUPnP(711, "Illegal seek target")
	errIllegalMIME   = errUPnP(714, "Illegal MIME-type")
	errNoResource    = errUPnP(716, "Resource not found")
	errPlaySpeed     = errUPnP(717, "Play speed not supported")
	errPlayMode      = errUPnP(712, "Play mode not supported")
	errAVTInstanceID = errUPnP(718, "Invalid InstanceID")
)

// maxURI bounds a track's URI: it is sent on to every subscriber as it is, and cannot be cut short as metadata can.
// Streaming services' signed URLs run to a kilobyte or two.
const maxURI = 8 << 10

// track is what a control point set with SetAVTransportURI or SetNextAVTransportURI.
type track struct {
	uri      string // as the control point wrote it, and as it is reported back
	fetchURL string // the absolute http(s) URL it is fetched from
	local    bool   // set by a control point on this machine, which may name this machine (netguard.go)
	metaXML  string // the DIDL-Lite document, as received
	eventXML string // … and as events carry it: the same, or what the renderer read of one too large to send on
	item     didlItem
	meta     streamer.Meta

	// guarded by the transport's mu
	plan  seekPlan      // what the first fetch taught about seeking
	exact time.Duration // the length the bytes gave when the metadata gave none
}

// newTrack reads a URI and its metadata, set by a control point on this machine (local) or elsewhere. An empty URI
// is no track (nil); one that cannot or may not be fetched is refused.
func newTrack(uri, metaXML string, local bool) (*track, error) {
	uri = strings.TrimSpace(uri)
	if uri == "" {
		return nil, nil
	}
	if len(uri) > maxURI {
		return nil, errNoResource
	}
	tr := &track{uri: uri, metaXML: metaXML, item: parseDIDL(metaXML), local: local}
	u, err := url.Parse(uri)
	switch {
	case err != nil:
		return nil, errNoResource
	case fetchable(u):
		tr.fetchURL = u.String()
	case u.Scheme == "" && u.Host == "":
		// A relative URI names nothing by itself; the metadata's res elements carry the absolute one.
		for _, r := range tr.item.Res {
			if ru, err := url.Parse(r.URL); err == nil && fetchable(ru) && (tr.fetchURL == "" || strings.HasSuffix(ru.Path, u.Path)) {
				tr.fetchURL = ru.String()
				if strings.HasSuffix(ru.Path, u.Path) {
					break
				}
			}
		}
		if tr.fetchURL == "" {
			return nil, errNoResource
		}
	default:
		return nil, errNoResource
	}
	if u, err := url.Parse(tr.fetchURL); err != nil || !dialable(u, local) {
		return nil, errNoResource
	}
	tr.eventXML = tr.item.eventXML(metaXML, tr.fetchURL)
	tr.meta = streamer.Meta{
		Title: sanitize(tr.item.Title), Artist: sanitize(tr.item.Artist), Album: sanitize(tr.item.Album),
		ArtURL: artURL(tr.item.ArtURL, tr.fetchURL, local), Duration: tr.item.duration(tr.fetchURL),
	}
	return tr, nil
}

// fetchable reports whether u is something the renderer will GET: http or https with a host, nothing else (no
// files, no other schemes).
func fetchable(u *url.URL) bool {
	return (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != ""
}

// dialable reports whether u's host may be connected to for a control point on this machine (local) or elsewhere,
// as far as the URL tells: an address is judged here, so the control point is told at once (716); a name is judged
// when it is resolved and dialled, like every redirect (netguard.go).
func dialable(u *url.URL, local bool) bool {
	ip := net.ParseIP(u.Hostname())
	return ip == nil || streamer.Reachable(ip) || (local && ownAddress(ip))
}

// artURL is the artwork URL as the gateway can fetch it: absolute, a relative one resolved against the track's,
// and none at an address the track itself could not be at.
func artURL(art, trackURL string, local bool) string {
	art = strings.TrimSpace(art)
	if art == "" {
		return ""
	}
	if strings.HasPrefix(art, "data:") {
		return art
	}
	base, err := url.Parse(trackURL)
	if err != nil {
		return ""
	}
	u, err := base.Parse(art)
	if err != nil || !fetchable(u) || !dialable(u, local) {
		return ""
	}
	return u.String()
}

// playback is one run of the player goroutine: from a Play, a seek or a skip until it ends or is halted.
type playback struct {
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	gen    uint64
	w      *onceWriter // the track being written; guarded by the transport's mu
}

type onceWriter struct {
	io.WriteCloser
	once sync.Once
	err  error
}

func (w *onceWriter) Close() error {
	w.once.Do(func() { w.err = w.WriteCloser.Close() })
	return w.err
}

// transport is the AVTransport instance: the track set, the session on the hub and the goroutine playing into it.
//
// Two locks. op serialises the transitions (an action from a control point, the gateway's own buttons, the hub
// taking the session away, the idle timer) and is held across calls into the hub; mu guards the fields and is
// never held across one. The player goroutine takes only mu, so a transition may wait for it while holding op.
type transport struct {
	sink   streamer.Sink
	opener *opener
	opt    options
	logf   func(string, ...any)
	ev     *eventer
	level  func() float64 // the volume to open a session with

	op sync.Mutex

	mu         sync.Mutex
	state      string
	status     string // TransportStatus: OK or ERROR_OCCURRED
	cur, next  *track
	controller string
	sess       streamer.Session
	sessEnd    chan struct{} // closed when the transport gives the session up
	play       *playback
	gen        uint64 // of the playback whose reports count
	base       time.Duration
	begun      bool // the current playback's track has begun on the hub
	rate       int
	heard      streamer.Track // the current track's writer, where the hub's writers count their own frames
	joins      []*join        // tracks begun without a gap that the output has yet to reach, oldest first
	idleGen    uint64
	published  map[string]string
	closed     bool
	wg         sync.WaitGroup
}

func newTransport(cfg streamer.Config, opt options, logf func(string, ...any), level func() float64) *transport {
	t := &transport{
		sink: cfg.Sink, opt: opt, logf: logf, level: level, state: stNoMedia, status: "OK",
		opener:    &opener{peers: newFetcher(false, opt.tls), local: newFetcher(true, opt.tls), dec: cfg.Dec, logf: logf, wait: opt.retryWait},
		published: map[string]string{},
	}
	t.ev = newEventer("urn:schemas-upnp-org:metadata-1-0/AVT/", opt, logf, t.eventVars)
	for _, v := range t.eventVars() {
		t.published[v.name] = v.value
	}
	return t
}

// ---- transitions (op) ----

func (t *transport) setController(name string) {
	t.mu.Lock()
	t.controller = name
	t.mu.Unlock()
}

func (t *transport) setURI(uri, metaXML string, local bool) error {
	tr, err := newTrack(uri, metaXML, local)
	if err != nil {
		return err
	}
	t.op.Lock()
	defer t.op.Unlock()
	t.mu.Lock()
	was := t.state
	t.mu.Unlock()
	t.haltOp(false)
	t.mu.Lock()
	t.cur, t.next = tr, nil
	t.status, t.base, t.begun = "OK", 0, false
	t.state = stStopped
	if tr == nil {
		t.state = stNoMedia
	}
	if tr != nil && (was == stPlaying || was == stTransitioning) {
		// A new URI while playing replaces what plays.
		t.mu.Unlock()
		return t.startOp(tr, 0, stTransitioning)
	}
	t.armIdleLocked()
	t.publishLocked()
	t.mu.Unlock()
	return nil
}

func (t *transport) setNext(uri, metaXML string, local bool) error {
	tr, err := newTrack(uri, metaXML, local)
	if err != nil {
		return err
	}
	t.op.Lock()
	defer t.op.Unlock()
	t.mu.Lock()
	t.next = tr
	t.publishLocked()
	t.mu.Unlock()
	return nil
}

func (t *transport) playOp() error {
	t.op.Lock()
	defer t.op.Unlock()
	t.mu.Lock()
	state, tr, sess := t.state, t.cur, t.sess
	t.mu.Unlock()
	switch state {
	case stNoMedia:
		return errNoTransition
	case stPlaying, stTransitioning:
		return nil
	case stPaused:
		if sess != nil {
			sess.Resume()
		}
		t.mu.Lock()
		t.state = stTransitioning
		if t.begun {
			t.state = stPlaying
		}
		t.publishLocked()
		t.mu.Unlock()
		return nil
	}
	return t.startOp(tr, 0, stTransitioning)
}

func (t *transport) pauseOp() error {
	t.op.Lock()
	defer t.op.Unlock()
	t.mu.Lock()
	state, sess := t.state, t.sess
	t.mu.Unlock()
	switch state {
	case stPaused:
		return nil
	case stPlaying, stTransitioning:
	default:
		return errNoTransition
	}
	if sess != nil {
		sess.Pause()
	}
	t.mu.Lock()
	t.state = stPaused
	t.publishLocked()
	t.mu.Unlock()
	return nil
}

func (t *transport) stopOp() error {
	t.op.Lock()
	defer t.op.Unlock()
	t.haltOp(false)
	t.mu.Lock()
	if t.state != stNoMedia {
		t.state = stStopped
	}
	t.base, t.begun = 0, false
	t.armIdleLocked()
	t.publishLocked()
	t.mu.Unlock()
	return nil
}

// seek is AVTransport's Seek: a time in the track, or track 1 (the only one).
func (t *transport) seek(unit, target string) error {
	t.mu.Lock()
	active := t.activeLocked()
	t.mu.Unlock()
	if !active {
		return errNoTransition
	}
	switch unit {
	case "REL_TIME", "ABS_TIME":
		to, ok := parseDuration(target)
		if !ok {
			return errSeekTarget
		}
		return t.seekTo(to)
	case "TRACK_NR":
		if target != "1" {
			return errSeekTarget
		}
		return t.restart()
	}
	return errSeekMode
}

func (t *transport) seekTo(to time.Duration) error {
	t.op.Lock()
	defer t.op.Unlock()
	t.mu.Lock()
	active, tr := t.activeLocked(), t.cur
	dur := t.durationLocked(tr)
	t.mu.Unlock()
	switch {
	case !active:
		return errNoTransition
	case dur <= 0:
		return errSeekMode // a stream without a length
	case to < 0 || to > dur:
		return errSeekTarget
	}
	return t.jumpOp(tr, to)
}

// restart plays the current track from its start.
func (t *transport) restart() error {
	t.op.Lock()
	defer t.op.Unlock()
	t.mu.Lock()
	active, state, tr := t.activeLocked(), t.state, t.cur
	t.mu.Unlock()
	switch {
	case state == stNoMedia:
		return errNoTransition
	case !active:
		return nil
	}
	return t.jumpOp(tr, 0)
}

// jumpOp restarts playback of tr at offset, staying paused if it was.
func (t *transport) jumpOp(tr *track, offset time.Duration) error {
	t.mu.Lock()
	state := stTransitioning
	if t.state == stPaused {
		state = stPaused
	}
	t.mu.Unlock()
	t.haltOp(true)
	return t.startOp(tr, offset, state)
}

// nextOp skips to the track set with SetNextAVTransportURI; a renderer has no other playlist.
func (t *transport) nextOp() error {
	t.op.Lock()
	defer t.op.Unlock()
	t.mu.Lock()
	nt, after, active := t.next, (*track)(nil), t.activeLocked()
	if len(t.joins) > 0 {
		// The next track has begun on the hub and is not heard yet: it is still the one to skip to, and what was
		// set to follow it stays.
		nt, after = t.joins[0].tr, t.next
	}
	t.mu.Unlock()
	if nt == nil {
		return errSeekTarget
	}
	t.haltOp(false)
	t.mu.Lock()
	t.cur, t.next = nt, after
	t.base, t.begun = 0, false
	if !active {
		t.state = stStopped
		t.publishLocked()
		t.mu.Unlock()
		return nil
	}
	t.mu.Unlock()
	return t.startOp(nt, 0, stTransitioning)
}

// haltOp ends the playback in flight and drops what the hub holds of it. A paused session is resumed (there is
// nothing left to hold) unless keepPaused: a seek while paused stays paused.
func (t *transport) haltOp(keepPaused bool) {
	t.mu.Lock()
	pb, sess, paused := t.play, t.sess, t.state == stPaused
	t.play = nil
	t.gen++
	t.dropJoinsLocked()
	t.mu.Unlock()
	if pb != nil {
		pb.cancel()
	}
	if sess == nil {
		return
	}
	if pb != nil {
		sess.Flush() // frees a writer blocked on a full buffer
		if !waitFor(pb.done, t.opt.stopWait) {
			t.mu.Lock()
			w := pb.w
			t.mu.Unlock()
			if w != nil {
				w.Close()
			}
			if !waitFor(pb.done, t.opt.stopWait) {
				t.logf("upnp: the player did not stop within %s; going on without it", 2*t.opt.stopWait)
			}
		}
	}
	sess.Flush() // and what its last write left
	if paused && !keepPaused {
		sess.Resume()
	}
}

func waitFor(done <-chan struct{}, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// startOp plays tr from offset in the given state (TRANSITIONING until its first frame is with the hub, or
// PAUSED_PLAYBACK for a seek while paused).
func (t *transport) startOp(tr *track, offset time.Duration, state string) error {
	sess, err := t.sessionOp()
	if err != nil {
		t.mu.Lock()
		t.state = stStopped
		t.base, t.begun = 0, false
		t.publishLocked()
		t.mu.Unlock()
		t.logf("upnp: the hub refused a session: %v", err)
		return errUPnP(501, "Action Failed: "+err.Error())
	}
	ctx, cancel := context.WithCancel(context.Background())
	pb := &playback{ctx: ctx, cancel: cancel, done: make(chan struct{})}
	t.mu.Lock()
	t.gen++
	pb.gen = t.gen
	t.play = pb
	t.state, t.status, t.base, t.begun = state, "OK", offset, false
	t.idleGen++ // the session is in use
	plan := tr.plan
	t.publishLocked()
	t.wg.Add(1)
	t.mu.Unlock()
	go t.run(pb, sess, tr, offset, plan)
	return nil
}

// sessionOp is the session on the hub, opened if the transport holds none.
func (t *transport) sessionOp() (streamer.Session, error) {
	t.mu.Lock()
	sess, controller, closed := t.sess, t.controller, t.closed
	t.mu.Unlock()
	if closed {
		return nil, errors.New("the renderer is shutting down")
	}
	if sess != nil {
		return sess, nil
	}
	sess, err := t.sink.Open("upnp", controller, t.controls())
	if err != nil {
		return nil, err
	}
	end := make(chan struct{})
	t.mu.Lock()
	t.sess, t.sessEnd = sess, end
	t.wg.Add(1)
	t.mu.Unlock()
	sess.Volume(t.level()) // after the session is known to setVolume, so a change made meanwhile is not lost
	go func() {
		defer t.wg.Done()
		select {
		case <-sess.Done():
			t.preempted(sess)
		case <-end:
		}
	}()
	return sess, nil
}

// dropSessionOp gives the session back to the hub.
func (t *transport) dropSessionOp() {
	t.mu.Lock()
	sess, end := t.sess, t.sessEnd
	t.sess, t.sessEnd = nil, nil
	t.mu.Unlock()
	if sess != nil {
		close(end)
		sess.Close()
	}
}

// preempted is the hub taking the session away: another source plays now.
func (t *transport) preempted(sess streamer.Session) {
	t.op.Lock()
	defer t.op.Unlock()
	t.mu.Lock()
	mine := t.sess == sess
	t.mu.Unlock()
	if !mine {
		return
	}
	t.haltOp(false)
	t.dropSessionOp()
	t.mu.Lock()
	if t.state != stNoMedia {
		t.state = stStopped
	}
	t.base, t.begun = 0, false
	t.publishLocked()
	t.mu.Unlock()
}

// armIdleLocked starts the wait after which an unused session is given back. Control points that step through a
// playlist themselves send Stop, SetAVTransportURI and Play for every track: the session is kept across that.
func (t *transport) armIdleLocked() {
	t.idleGen++
	if t.sess == nil || t.closed {
		return
	}
	gen := t.idleGen
	time.AfterFunc(t.opt.idleClose, func() {
		t.op.Lock()
		defer t.op.Unlock()
		t.mu.Lock()
		idle := t.idleGen == gen && t.play == nil && !t.closed
		t.mu.Unlock()
		if idle {
			t.dropSessionOp()
		}
	})
}

// close stops everything for good.
func (t *transport) close() {
	t.op.Lock()
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
	t.haltOp(false)
	t.dropSessionOp()
	t.op.Unlock()
	t.wg.Wait()
	t.ev.close()
}

// controls are the gateway's own transport buttons: the same transitions a control point asks for, so every
// control point sees them through LastChange.
func (t *transport) controls() streamer.Controls {
	return streamer.Controls{
		Play: t.playOp, Pause: t.pauseOp, Stop: t.stopOp, Next: t.nextOp, Prev: t.restart, Seek: t.seekTo,
	}
}

// setVolume passes the control point's level to the session, if one is open.
func (t *transport) setVolume(level float64) {
	t.mu.Lock()
	sess := t.sess
	t.mu.Unlock()
	if sess != nil {
		sess.Volume(level)
	}
}

// ---- the player goroutine (mu only) ----

// prefetch is the next track being opened while the current one still plays.
type prefetch struct {
	tr     *track
	cancel context.CancelFunc
	done   chan struct{}
	src    *source
	plan   seekPlan
	err    error
}

func (t *transport) prefetch(ctx context.Context, tr *track) *prefetch {
	ctx, cancel := context.WithCancel(ctx)
	p := &prefetch{tr: tr, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		p.src, p.plan, p.err = t.opener.open(ctx, tr, 0, seekPlan{})
	}()
	return p
}

func (p *prefetch) discard() {
	p.cancel()
	<-p.done
	if p.src != nil {
		p.src.Close()
	}
}

func (t *transport) run(pb *playback, sess streamer.Session, tr *track, offset time.Duration, plan seekPlan) {
	defer t.wg.Done()
	defer close(pb.done)
	defer pb.cancel()
	ctx := pb.ctx
	src, plan, err := t.opener.open(ctx, tr, offset, plan)
	if err != nil {
		t.failed(pb, fmt.Errorf("%s: %w", tr.fetchURL, err))
		return
	}
	var pre *prefetch
	defer func() {
		if pre != nil {
			pre.discard()
		}
	}()
	for {
		hw, err := sess.Begin(src.format, src.currentMeta())
		if err != nil {
			src.Close()
			t.failed(pb, err)
			return
		}
		w := &onceWriter{WriteCloser: hw}
		if !t.began(pb, tr, src, plan, w) {
			w.Close()
			src.Close()
			return
		}
		if src.base > 0 {
			sess.SetPosition(src.base)
		}
		src.setLive(sess)
		frames, werr, rerr := copyPCM(ctx, w, src, func(written int64) {
			want := t.nextWithin(pb, tr, src, written)
			if pre != nil && pre.tr != want {
				pre.discard()
				pre = nil
			}
			if want != nil && pre == nil {
				pre = t.prefetch(ctx, want)
			}
		})
		src.setLive(nil)
		src.Close()
		switch {
		case ctx.Err() != nil:
			w.Close()
			return
		case werr != nil:
			w.Close()
			t.failed(pb, werr)
			return
		case rerr != nil:
			t.logf("upnp: %s ended early: %v", tr.fetchURL, rerr)
		}
		if frames == 0 {
			w.Close()
			t.failed(pb, fmt.Errorf("%s: no audio", tr.fetchURL))
			return
		}

		// The track is with the hub. If another is set, begin it on the same session without closing this one's
		// writer: with the format unchanged the hub joins them without a gap.
		nt := t.nextTrack(pb)
		var nsrc *source
		if nt != nil {
			if pre != nil && pre.tr == nt {
				<-pre.done
				nsrc, plan, err = pre.src, pre.plan, pre.err
				pre = nil
			} else {
				nsrc, plan, err = t.opener.open(ctx, nt, 0, seekPlan{})
			}
			if err != nil && ctx.Err() == nil {
				t.logf("upnp: the next track %s: %v", nt.fetchURL, err)
			}
		}
		if nsrc == nil {
			w.Close()
			t.drain(ctx, sess)
			t.finished(pb, nt)
			return
		}
		tr, src = nt, nsrc
	}
}

// copyPCM writes src to w in whole frames until it ends, calling each before every read with the frames written so
// far. A failed write and a failed read are told apart: the first ends the session's use, the second the track.
func copyPCM(ctx context.Context, w io.Writer, src *source, each func(written int64)) (frames int64, werr, rerr error) {
	buf := make([]byte, 16<<10)
	fb := src.format.FrameBytes()
	for ctx.Err() == nil {
		each(frames)
		n, err := io.ReadFull(src.pcm, buf)
		if n -= n % fb; n > 0 {
			if ctx.Err() != nil {
				return frames, nil, nil
			}
			if _, werr := w.Write(buf[:n]); werr != nil {
				return frames, werr, nil
			}
			frames += int64(n / fb)
		}
		switch {
		case err == io.EOF || err == io.ErrUnexpectedEOF:
			return frames, nil, nil
		case err != nil:
			return frames, nil, err
		}
	}
	return frames, nil, nil
}

// began records that tr's first frame is about to go to the hub; false when the playback was halted meanwhile.
func (t *transport) began(pb *playback, tr *track, src *source, plan seekPlan, w *onceWriter) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.gen != pb.gen {
		return false
	}
	pb.w = w
	tr.plan = plan
	if src.exact > 0 {
		tr.exact = src.exact
	}
	own, _ := w.WriteCloser.(streamer.Track)
	if t.cur != tr { // the next track, following without a gap
		if t.next == tr {
			t.next = nil
		}
		if own != nil {
			// The hub holds a couple of seconds: the listener, and Session.Played, are still on the track before.
			// This one is the current track from its first frame heard, which its writer tells (settleJoins).
			t.joins = append(t.joins, &join{tr: tr, w: own, base: src.base, rate: src.format.Rate})
			if len(t.joins) == 1 {
				t.wg.Add(1)
				go t.watchJoins(pb)
			}
			return true
		}
		t.cur = tr // a hub that does not say: the track changes as it begins
	}
	t.base, t.begun, t.rate, t.heard = src.base, true, src.format.Rate, own
	if t.state == stTransitioning {
		t.state = stPlaying
	}
	t.publishLocked()
	return true
}

// join is a track begun on the hub without a gap after another: written to, and not heard yet.
type join struct {
	tr   *track
	w    streamer.Track
	base time.Duration
	rate int
}

// dropJoinsLocked forgets the joins in flight (what the hub held of them is being dropped). The first of them is
// the next track again, unless another was set since.
func (t *transport) dropJoinsLocked() {
	if len(t.joins) > 0 && t.next == nil {
		t.next = t.joins[0].tr
	}
	t.joins, t.heard = nil, nil
}

// watchJoins asks the hub, while playback pb has joins in flight, whether the output has reached them.
func (t *transport) watchJoins(pb *playback) {
	defer t.wg.Done()
	tick := time.NewTicker(t.opt.joinPoll)
	defer tick.Stop()
	for {
		select {
		case <-pb.ctx.Done():
			return
		case <-tick.C:
		}
		if !t.settleJoins(pb.gen, false) {
			return
		}
	}
}

// settleJoins makes the newest joined track the output has reached the current one (every one of them with all:
// the hub has played out what it held). It reports whether joins remain in flight for playback gen.
func (t *transport) settleJoins(gen uint64, all bool) bool {
	t.mu.Lock()
	joins := t.joins
	stale := t.gen != gen
	t.mu.Unlock()
	if stale || len(joins) == 0 {
		return false
	}
	reached := -1
	for i, j := range joins {
		if frames, _ := j.w.Played(); frames > 0 || all {
			reached = i
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.gen != gen || len(t.joins) < len(joins) || t.joins[0] != joins[0] {
		return t.gen == gen && len(t.joins) > 0 // halted or settled meanwhile
	}
	if reached < 0 {
		return true
	}
	j := joins[reached]
	t.joins = t.joins[reached+1:]
	t.cur, t.heard, t.base, t.rate = j.tr, j.w, j.base, j.rate
	t.publishLocked()
	return len(t.joins) > 0
}

// nextWithin is the next track once the current one is close enough to its end to fetch it; nil before, and when
// the length is unknown (it is then fetched when the current track's audio ends).
func (t *transport) nextWithin(pb *playback, tr *track, src *source, written int64) *track {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.gen != pb.gen || t.next == nil {
		return nil
	}
	dur := t.durationLocked(tr)
	at := src.base + time.Duration(float64(written)/float64(src.format.Rate)*float64(time.Second))
	if dur <= 0 || dur-at > t.opt.prefetchLead {
		return nil
	}
	return t.next
}

func (t *transport) nextTrack(pb *playback) *track {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.gen != pb.gen {
		return nil
	}
	return t.next
}

// drain waits until the hub has played out what it holds, so STOPPED is reported when the music stops and not when
// the last byte was handed over (a control point starts its next track on STOPPED).
func (t *transport) drain(ctx context.Context, sess streamer.Session) {
	deadline := time.NewTimer(t.opt.drainMax)
	defer deadline.Stop()
	tick := time.NewTicker(t.opt.drainPoll)
	defer tick.Stop()
	for sess.Buffered() > 0 {
		select {
		case <-ctx.Done():
			return
		case <-sess.Done():
			return
		case <-deadline.C:
			return
		case <-tick.C:
		}
	}
}

// finished is the natural end of playback. unplayable is a next track that could not be opened: it is dropped.
func (t *transport) finished(pb *playback, unplayable *track) {
	t.settleJoins(pb.gen, true) // everything has played: the last track begun is where playback ended
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.gen != pb.gen {
		return
	}
	if unplayable != nil && t.next == unplayable {
		t.next = nil
	}
	t.play = nil
	t.state, t.base, t.begun = stStopped, 0, false
	t.armIdleLocked()
	t.publishLocked()
}

// failed ends the playback with an error status. Losing the hub to another source is no error.
func (t *transport) failed(pb *playback, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.gen != pb.gen {
		return
	}
	t.play = nil
	t.dropJoinsLocked()
	t.state, t.base, t.begun = stStopped, 0, false
	if !errors.Is(err, streamer.ErrPreempted) {
		t.status = "ERROR_OCCURRED"
		t.logf("upnp: playback stopped: %v", err)
	}
	t.armIdleLocked()
	t.publishLocked()
}

// ---- state for the actions and the events ----

func (t *transport) activeLocked() bool {
	return t.state == stPlaying || t.state == stPaused || t.state == stTransitioning
}

func (t *transport) durationLocked(tr *track) time.Duration {
	switch {
	case tr == nil:
		return 0
	case tr.meta.Duration > 0:
		return tr.meta.Duration
	}
	return tr.exact
}

// position is the evented state and, of the same moment, the elapsed time in the current track: where its PCM
// started (a seek's target) plus what the hub says has left for the output, less what the output has yet to make
// heard. The count is the track's own where the hub's writers keep one: the session's is of whichever track the
// output is on, which across a gapless join is not the one just begun.
func (t *transport) position() ([]kv, time.Duration) {
	t.mu.Lock()
	gen := t.gen
	t.mu.Unlock()
	t.settleJoins(gen, false)
	t.mu.Lock()
	active, sess, own, pos, begun, rate := t.activeLocked(), t.sess, t.heard, t.base, t.begun, t.rate
	dur := t.durationLocked(t.cur)
	vars := t.varsLocked(false)
	t.mu.Unlock()
	if !active {
		return vars, 0
	}
	if begun && sess != nil && rate > 0 {
		played := sess.Played
		if own != nil {
			played = own.Played
		}
		frames, at := played()
		pos += time.Duration(float64(frames) / float64(rate) * float64(time.Second))
		if lag := time.Until(at); lag > 0 {
			pos -= lag
		}
	}
	if dur > 0 && pos > dur {
		pos = dur
	}
	return vars, max(pos, 0)
}

func (t *transport) actionsLocked() string {
	var a []string
	switch t.state {
	case stStopped:
		a = []string{"Play"}
	case stPlaying:
		a = []string{"Pause", "Stop"}
	case stPaused:
		a = []string{"Play", "Stop"}
	case stTransitioning:
		a = []string{"Stop"}
	}
	if t.state == stPlaying || t.state == stPaused {
		if t.durationLocked(t.cur) > 0 {
			a = append(a, "Seek")
		}
		if t.next != nil || len(t.joins) > 0 {
			a = append(a, "Next")
		}
	}
	return strings.Join(a, ",")
}

// eventVars is the evented state, as LastChange carries it.
func (t *transport) eventVars() []kv {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.varsLocked(true)
}

// varsLocked is the state: as the actions report it, or forEvent as LastChange carries it.
func (t *transport) varsLocked(forEvent bool) []kv {
	var uri, meta, nextURI, nextMeta string
	tracks, medium := "0", "NONE"
	// An event goes to every subscriber, unasked: it carries metadata of a bounded size (track.eventXML). The
	// actions answer the control point that asked with what was set.
	xml := func(tr *track) string {
		if forEvent {
			return tr.eventXML
		}
		return tr.metaXML
	}
	if t.cur != nil {
		uri, meta, tracks, medium = t.cur.uri, xml(t.cur), "1", "NETWORK"
	}
	next := t.next
	if len(t.joins) > 0 {
		next = t.joins[0].tr // begun on the hub, and for the listener still to come
	}
	if next != nil {
		nextURI, nextMeta = next.uri, xml(next)
	}
	dur := formatDuration(t.durationLocked(t.cur))
	return []kv{
		{name: "TransportState", value: t.state},
		{name: "TransportStatus", value: t.status},
		{name: "PlaybackStorageMedium", value: medium},
		{name: "RecordStorageMedium", value: "NOT_IMPLEMENTED"},
		{name: "PossiblePlaybackStorageMedia", value: "NETWORK"},
		{name: "PossibleRecordStorageMedia", value: "NOT_IMPLEMENTED"},
		{name: "CurrentPlayMode", value: "NORMAL"},
		{name: "TransportPlaySpeed", value: "1"},
		{name: "RecordMediumWriteStatus", value: "NOT_IMPLEMENTED"},
		{name: "CurrentRecordQualityMode", value: "NOT_IMPLEMENTED"},
		{name: "PossibleRecordQualityModes", value: "NOT_IMPLEMENTED"},
		{name: "NumberOfTracks", value: tracks},
		{name: "CurrentTrack", value: tracks},
		{name: "CurrentTrackDuration", value: dur},
		{name: "CurrentMediaDuration", value: dur},
		{name: "CurrentTrackMetaData", value: meta},
		{name: "CurrentTrackURI", value: uri},
		{name: "AVTransportURI", value: uri},
		{name: "AVTransportURIMetaData", value: meta},
		{name: "NextAVTransportURI", value: nextURI},
		{name: "NextAVTransportURIMetaData", value: nextMeta},
		{name: "CurrentTransportActions", value: t.actionsLocked()},
	}
}

// publishLocked events what changed since the last call.
func (t *transport) publishLocked() {
	var changes []kv
	for _, v := range t.varsLocked(true) {
		if old, ok := t.published[v.name]; !ok || old != v.value {
			t.published[v.name] = v.value
			changes = append(changes, v)
		}
	}
	t.ev.notify(changes)
}

// invoke answers an AVTransport action.
func (t *transport) invoke(c *call) error {
	if id := c.arg("InstanceID"); id != "" && id != "0" {
		return errAVTInstanceID
	}
	t.setController(controllerName(c.req.UserAgent(), c.req.RemoteAddr))
	switch c.action {
	case "SetAVTransportURI":
		return t.setURI(c.in["CurrentURI"], c.in["CurrentURIMetaData"], t.opt.thisMachine(remoteIP(c.req)))
	case "SetNextAVTransportURI":
		return t.setNext(c.in["NextURI"], c.in["NextURIMetaData"], t.opt.thisMachine(remoteIP(c.req)))
	case "Play":
		if s := c.arg("Speed"); s != "" && s != "1" {
			return errPlaySpeed
		}
		return t.playOp()
	case "Pause":
		return t.pauseOp()
	case "Stop":
		return t.stopOp()
	case "Seek":
		return t.seek(c.arg("Unit"), c.arg("Target"))
	case "Next":
		return t.nextOp()
	case "Previous":
		return t.restart()
	case "SetPlayMode":
		if m := c.arg("NewPlayMode"); m != "" && m != "NORMAL" {
			return errPlayMode
		}
		return nil
	}
	vars, at := t.position()
	v := map[string]string{}
	for _, x := range vars {
		v[x.name] = x.value
	}
	switch c.action {
	case "GetMediaInfo":
		c.out = map[string]string{
			"NrTracks": v["NumberOfTracks"], "MediaDuration": v["CurrentMediaDuration"], "CurrentURI": v["AVTransportURI"],
			"CurrentURIMetaData": v["AVTransportURIMetaData"], "NextURI": v["NextAVTransportURI"], "NextURIMetaData": v["NextAVTransportURIMetaData"],
			"PlayMedium": v["PlaybackStorageMedium"], "RecordMedium": v["RecordStorageMedium"], "WriteStatus": v["RecordMediumWriteStatus"],
		}
	case "GetTransportInfo":
		c.out = map[string]string{"CurrentTransportState": v["TransportState"], "CurrentTransportStatus": v["TransportStatus"], "CurrentSpeed": "1"}
	case "GetPositionInfo":
		pos := formatDuration(at)
		c.out = map[string]string{
			"Track": v["CurrentTrack"], "TrackDuration": v["CurrentTrackDuration"], "TrackMetaData": v["CurrentTrackMetaData"], "TrackURI": v["CurrentTrackURI"],
			"RelTime": pos, "AbsTime": pos, "RelCount": "2147483647", "AbsCount": "2147483647",
		}
	case "GetDeviceCapabilities":
		c.out = map[string]string{"PlayMedia": "NETWORK", "RecMedia": "NOT_IMPLEMENTED", "RecQualityModes": "NOT_IMPLEMENTED"}
	case "GetTransportSettings":
		c.out = map[string]string{"PlayMode": "NORMAL", "RecQualityMode": "NOT_IMPLEMENTED"}
	case "GetCurrentTransportActions":
		c.out = map[string]string{"Actions": v["CurrentTransportActions"]}
	default:
		return errInvalidAction
	}
	return nil
}

// controllerName is how the session names who is playing: the control point's product from its User-Agent
// ("OS/version UPnP/1.0 product/version", UDA 1.0 section 4), or its address when that names only a toolkit.
func controllerName(userAgent, remoteAddr string) string {
	if name := productOf(userAgent); name != "" {
		return name
	}
	host := remoteAddr
	if i := strings.LastIndexByte(remoteAddr, ':'); i > 0 {
		host = strings.Trim(remoteAddr[:i], "[]")
	}
	return "UPnP controller (" + host + ")"
}

func productOf(ua string) string {
	ua = strings.TrimSpace(sanitize(ua))
	if ua == "" || len(ua) > 200 {
		return ""
	}
	before, after := ua, ""
	if i := strings.Index(" "+ua, " UPnP/"); i >= 0 {
		before = strings.TrimSpace(ua[:max(i-1, 0)])
		_, after, _ = strings.Cut(ua[i:], " ")
	}
	for _, p := range []string{after, before} {
		// The name of the product token: up to its "/version".
		name := strings.TrimSpace(p)
		if i := strings.LastIndexByte(name, '/'); i >= 0 {
			name = strings.TrimSpace(name[:i])
		}
		if i := strings.LastIndexByte(name, '/'); i >= 0 { // "a/1 b/2": the last product
			if j := strings.LastIndexByte(name, ' '); j > i {
				name = name[j+1:]
			} else {
				continue
			}
		}
		if name == "" || len(name) > 40 || generic(name) {
			continue
		}
		return name
	}
	return ""
}

// generic reports names that say which toolkit or system a control point is built on, not which one it is.
func generic(name string) bool {
	for _, word := range strings.Fields(strings.ToLower(name)) {
		switch word {
		case "sdk", "cling", "platinum", "gupnp", "libupnp", "mozilla", "okhttp", "dalvik", "java", "python", "curl", "dlnadoc",
			"linux", "android", "windows", "darwin", "macos", "mac", "ios", "go-http-client":
			return true
		}
	}
	return false
}
