package slimproto

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httputil"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fim/odx/internal/streamer"
)

const (
	streamBufSize = 2 << 20 // the stream buffer: what STAT reports, and how far the fetch runs ahead of the decoder
	outBufSize    = 8 << 20 // the nominal size reported for the hub's buffer, which the player cannot see
	playoutGrace  = 3 * time.Second
)

// track is one "strm s": a stream fetched from the server, decoded and written to the hub.
type track struct {
	p      *Player
	ctx    context.Context
	cancel context.CancelFunc
	s      strm
	addr   string // where the stream is fetched
	srv    string // the server that asked for it (its address): a stream may always come from there
	buf    *streamBuf

	cont      chan struct{} // closed when the fetch may read the body (at once, or on "cont")
	contOnce  sync.Once
	metaint   atomic.Int64
	start     chan struct{} // closed when the track may play (at once, or on "strm u")
	startOnce sync.Once
	codc      chan [5]byte
	fetching  atomic.Bool  // the stream's connection is open
	skipMs    atomic.Int64 // "strm a": audio to drop

	// Only the track's play goroutine:
	meta   streamer.Meta
	offset time.Duration // where in the track the stream started (a seek), as far as the server told

	// Guarded by Player.mu:
	sess     streamer.Session // the session it was begun on
	tr       streamer.Track   // the hub's count of this track's own frames; nil when the sink keeps none
	begun    bool             // Begin was called
	heard    bool             // its first frame has been heard: STMs was sent
	complete bool             // all of it is in the hub: STMd was sent
	ended    bool             // its play goroutine is over
	tail     bool             // the next track has begun behind it; h0 at t0 is where it was then
	rate     int
	written  int64 // frames written since the last Begin
	base     int64 // frames from before that (a stream resumed after another source had the hub)
	h0       int64
	t0       time.Time
	deadline time.Time // when a complete track has surely played out, however the hub counts
}

// played is how far the hub has got with a track: the track's own count when the hub keeps one (Begin's writer is
// a streamer.Track), else the session's, which across a gapless join is still the previous track's.
func played(tr streamer.Track, sess streamer.Session) (int64, time.Time) {
	if tr != nil {
		return tr.Played()
	}
	return sess.Played()
}

// heard is how many of the frames the hub reports have reached the listener by now.
func heard(frames int64, at, now time.Time, rate int) int64 {
	if at.After(now) {
		frames -= int64(at.Sub(now).Seconds() * float64(rate))
	}
	return max(0, frames)
}

// elapsed is the position in the track being heard, in ms from the start of its stream.
func (p *Player) elapsed() uint32 {
	now := time.Now()
	p.mu.Lock()
	sess, cur := p.sess, p.cur
	if sess == nil || cur == nil || p.paused || cur.rate == 0 {
		defer p.mu.Unlock()
		return p.lastMs
	}
	tr := cur.tr
	if tr == nil && cur.tail { // the session now counts the next track: this one's tail runs on by the clock
		pos := min(cur.written, cur.h0+int64(now.Sub(cur.t0).Seconds()*float64(cur.rate)))
		p.lastMs = uint32((cur.base + pos) * 1000 / int64(cur.rate))
		defer p.mu.Unlock()
		return p.lastMs
	}
	base, rate := cur.base, cur.rate
	p.mu.Unlock()
	frames, at := played(tr, sess)
	ms := uint32((base + heard(frames, at, time.Now(), rate)) * 1000 / int64(rate))
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sess == sess && p.cur == cur && !p.paused && (tr != nil || !cur.tail) {
		p.lastMs = ms
	}
	return ms
}

// ---- the server's stream commands (called with evMu held) ----

func (p *Player) strm(s strm, srv server) {
	switch s.Cmd {
	case 't': // status; the timestamp comes back as it was sent
		p.sendStat("STMt", s.ReplayGain)
	case 's':
		p.startTrack(s, srv)
	case 'p':
		p.pause(time.Duration(s.ReplayGain) * time.Millisecond)
	case 'u':
		p.unpause()
	case 'q':
		p.stop()
		p.sendStat("STMf", 0)
	case 'f':
		if p.flush() {
			p.sendStat("STMf", 0)
		}
	case 'a':
		if t := p.newest(); t != nil {
			t.skipMs.Add(int64(s.ReplayGain))
		}
	}
}

func (p *Player) wakeLocked() {
	close(p.wake)
	p.wake = make(chan struct{})
}

// startTrack begins fetching a stream. What is playing is not touched: when the previous track is complete the new
// one follows it without a gap.
func (p *Player) startTrack(s strm, srv server) {
	p.sendStat("STMf", 0)
	if s.Format != 'f' && s.Format != 'p' && s.Format != '?' {
		p.logf("the server sent codec %q, which was never advertised", s.Format)
		p.sendStat("STMn", 0)
		return
	}
	if err := validRequest(s.Header); err != nil {
		p.logf("the server's request for the stream is not sent: %v", err)
		p.sendStat("STMn", 0)
		return
	}
	// A stream is fetched from the control server's own address: the frame's server_ip is 0 ("from you"), or that
	// address. For any other the player would be fetching for the server from a third host, with a request the
	// server wrote, and reporting what answered (RESP): it is refused, and nothing is dialled or sent.
	if s.IP != [4]byte{} && !net.IP(s.IP[:]).Equal(net.ParseIP(srv.host)) {
		p.logf("the server at %s asked for a stream from %s: streams are fetched from the server only", srv.host, net.IP(s.IP[:]))
		p.sendStat("STMn", 0)
		return
	}
	p.mu.Lock()
	ctx, cancel := context.WithCancel(p.runCtx)
	t := &track{p: p, ctx: ctx, cancel: cancel, s: s, addr: net.JoinHostPort(srv.host, strconv.Itoa(int(s.Port))), srv: srv.host,
		buf: newStreamBuf(streamBufSize), cont: make(chan struct{}), start: make(chan struct{}), codc: make(chan [5]byte, 1)}
	context.AfterFunc(ctx, t.buf.Abort)
	if s.Autostart < '2' {
		t.contOnce.Do(func() { close(t.cont) })
	}
	autoplay := s.Autostart == '1' || s.Autostart == '3'
	old := p.dec
	p.dec = t
	// A track that is not all here is abandoned for this one (the listener chose another). What the hub holds of it
	// is dropped, as a seek's flush would: left in, it would play on for seconds under the new track's name. A next
	// track replaced before any of it reached the hub leaves the hub alone: the track being heard plays out.
	abandon := old != nil && !old.complete
	var drop streamer.Session
	if abandon && old.begun {
		drop, p.cur = p.sess, nil
	}
	if p.cur == nil {
		p.lastMs = 0
	}
	var resume streamer.Session
	if autoplay { // a stream that starts by itself ends a pause, and takes the hub back if another source has it
		t.startOnce.Do(func() { close(t.start) })
		if timed := p.cancelTimed(); timed || p.paused {
			resume = p.sess
		}
		p.paused, p.preempted = false, false
		p.wakeLocked()
	}
	p.idleSince = time.Time{}
	p.mu.Unlock()
	p.bytes.Store(0)
	if abandon {
		old.cancel()
	}
	if drop != nil {
		drop.Flush()
	}
	if resume != nil {
		resume.Resume()
	}
	p.sendStat("STMc", 0)
	p.tracks.Add(2)
	go t.fetch()
	go t.play()
}

// pause holds playback; with an interval (a sync adjustment) it resumes by itself.
func (p *Player) pause(interval time.Duration) {
	now := time.Now()
	p.elapsed() // the position to report while paused
	p.mu.Lock()
	sess := p.sess
	if interval > 0 {
		if sess == nil || p.paused { // inside a real pause it changes nothing
			p.mu.Unlock()
			return
		}
		p.cancelTimed()
		gen := p.timedGen
		p.timed = time.AfterFunc(interval, func() { p.endTimedPause(gen, sess) })
		p.mu.Unlock()
		sess.Pause()
		return
	}
	p.cancelTimed() // a real pause takes over from a timed one, whose end must not resume it
	if !p.paused {
		p.paused, p.pausedAt = true, now
	}
	p.mu.Unlock()
	if sess != nil {
		sess.Pause()
	}
	p.sendStat("STMp", 0)
}

// cancelTimed ends a timed pause without resuming, and reports whether there was one. Call with p.mu held.
func (p *Player) cancelTimed() bool {
	if p.timed == nil {
		return false
	}
	p.timed.Stop()
	p.timed = nil
	p.timedGen++ // its timer may have fired already and be waiting to run
	return true
}

// endTimedPause resumes when a timed pause's interval is over, unless something ended that pause first: a real
// pause, an unpause, a stop, a new stream, the hub being taken. It runs as an event, like the commands it must
// not cross.
func (p *Player) endTimedPause(gen int, sess streamer.Session) {
	p.evMu.Lock()
	defer p.evMu.Unlock()
	p.mu.Lock()
	ours := p.timed != nil && p.timedGen == gen
	if ours {
		p.timed = nil
	}
	p.mu.Unlock()
	if ours {
		sess.Resume()
	}
}

// unpause resumes: a paused session, a track that waited for the server's go, or a stream held since another
// source took the hub.
func (p *Player) unpause() {
	now := time.Now()
	p.mu.Lock()
	sess, dec := p.sess, p.dec
	wasPaused, wasPreempted := p.paused, p.preempted
	p.paused, p.preempted = false, false
	timed := p.cancelTimed()
	if wasPaused {
		held := now.Sub(p.pausedAt)
		for _, t := range []*track{p.cur, p.dec} {
			if t != nil && !t.t0.IsZero() {
				t.t0 = t.t0.Add(held)
			}
			if t != nil && !t.deadline.IsZero() {
				t.deadline = t.deadline.Add(held)
			}
		}
	}
	// Nothing left to resume: the hub was taken while the last track's tail played.
	over := wasPreempted && (p.cur != nil || dec != nil) && (dec == nil || dec.complete || dec.ended)
	if over {
		p.cur, p.dec = nil, nil
	}
	p.lastBeat = now
	p.wakeLocked()
	p.mu.Unlock()
	if dec != nil {
		dec.startOnce.Do(func() { close(dec.start) })
	}
	if sess != nil && (wasPaused || timed) {
		sess.Resume()
	}
	p.sendStat("STMr", 0)
	if over {
		p.sendStat("STMu", 0)
	}
}

// stop ends playback at once and gives the hub back.
func (p *Player) stop() {
	p.mu.Lock()
	sess, cur, dec := p.sess, p.cur, p.dec
	p.sess, p.cur, p.dec = nil, nil, nil
	p.paused, p.preempted = false, false
	p.cancelTimed()
	p.lastMs = 0
	p.wakeLocked()
	p.mu.Unlock()
	for _, t := range []*track{cur, dec} {
		if t != nil {
			t.cancel()
		}
	}
	if sess != nil {
		sess.Flush()
		sess.Close()
	}
}

// flush drops what is buffered (a seek: the next stream follows) and keeps the session. It reports whether a
// stream was still being fetched, which is when the server expects to be told.
func (p *Player) flush() bool {
	p.mu.Lock()
	sess, cur, dec := p.sess, p.cur, p.dec
	p.cur, p.dec = nil, nil
	p.lastMs = 0
	p.idleSince = time.Now()
	p.mu.Unlock()
	connected := dec != nil && dec.fetching.Load()
	for _, t := range []*track{cur, dec} {
		if t != nil {
			t.cancel()
		}
	}
	if sess != nil {
		sess.Flush()
	}
	return connected
}

// lost is called when the session turns out to be over: another source took the hub. The stream is kept where it
// is; the server is told playback paused, and its unpause (the listener pressing play there) takes the hub back.
func (p *Player) lost(sess streamer.Session) {
	p.mu.Lock()
	if sess == nil || p.sess != sess {
		p.mu.Unlock()
		return
	}
	p.sess, p.preempted = nil, true
	p.cancelTimed()
	wasPaused, r := p.paused, p.rpc
	p.mu.Unlock()
	sess.Close()
	p.logf("another source took the output")
	if wasPaused {
		return
	}
	go func() {
		pause := p.controls(r).Pause
		if pause == nil {
			return
		}
		if err := pause(); err != nil {
			p.logf("telling the server playback stopped here: %v", err)
		}
	}()
}

// ---- watching playback ----

func (p *Player) monitor(ctx context.Context) {
	tick := time.NewTicker(p.opt.tick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			p.evMu.Lock()
			p.look(now)
			p.evMu.Unlock()
		}
	}
}

// look turns what the hub reports into the protocol's events: STMs when a track is first heard, STMu when the last
// one has played out, STMt while playing. Called with evMu held.
func (p *Player) look(now time.Time) {
	p.mu.Lock()
	sess, cur, dec := p.sess, p.cur, p.dec
	if sess == nil {
		p.mu.Unlock()
		return
	}
	select {
	case <-sess.Done():
		p.mu.Unlock()
		p.lost(sess)
		return
	default:
	}
	if p.paused {
		p.mu.Unlock()
		return
	}
	pending := dec != nil && dec.begun && !dec.heard
	decOver := dec == nil || dec == cur || (dec.ended && !dec.begun)
	switch {
	case cur == nil && !pending && decOver: // nothing to play: a flush nothing followed, or a stream that failed
		if p.idleSince.IsZero() {
			p.idleSince = now
		}
		idle := now.Sub(p.idleSince) > p.opt.idleClose
		if idle {
			p.sess, p.dec = nil, nil
		}
		p.mu.Unlock()
		if idle {
			sess.Close()
		}
		return
	case pending:
		// The track begun is started (STMs) when its own first frame is heard. The hub counts the previous track
		// on until then, so only the new track's own count says so; a sink that keeps none is asked for the session's.
		rate, empty := dec.rate, dec.complete && dec.written == 0 && dec.base == 0
		tr := dec.tr
		// before: the previous track is still being heard, so one with no audio at all has not had its turn yet.
		before := cur != nil && cur.tr == nil && cur.tail && cur.h0+int64(now.Sub(cur.t0).Seconds()*float64(cur.rate)) < cur.written
		var prev streamer.Track
		var prevWritten int64
		var prevRate int
		if cur != nil && cur != dec && cur.tr != nil {
			prev, prevWritten, prevRate = cur.tr, cur.written, cur.rate
		}
		p.mu.Unlock()
		if prev != nil && empty {
			frames, at := prev.Played()
			before = heard(frames, at, time.Now(), prevRate) < prevWritten
		}
		frames, at := played(tr, sess)
		if heard(frames, at, time.Now(), rate) == 0 && !(empty && !before) {
			break
		}
		p.mu.Lock()
		if p.sess != sess || p.dec != dec {
			p.mu.Unlock()
			return
		}
		dec.heard = true
		p.cur, p.lastBeat, p.metaDue = dec, now, true
		p.mu.Unlock()
		p.sendStat("STMs", 0)
		return
	case cur != nil && cur.complete && decOver:
		written, deadline, tr := cur.written, cur.deadline, cur.tr
		p.mu.Unlock()
		frames, at := played(tr, sess) // the track's own: a short one is not over because the one before it was longer
		now = time.Now()               // the hub's "at" is compared with a time taken after it
		if deadline.IsZero() {         // in case the hub never counts the last frames out
			deadline = now.Add(sess.Buffered() + max(0, at.Sub(now)) + playoutGrace)
			p.mu.Lock()
			cur.deadline = deadline
			p.mu.Unlock()
		}
		if !(frames >= written && !at.After(now)) && now.Before(deadline) {
			break
		}
		p.elapsed()
		p.mu.Lock()
		if p.sess != sess || p.cur != cur {
			p.mu.Unlock()
			return
		}
		p.sess, p.cur, p.dec = nil, nil, nil
		p.mu.Unlock()
		sess.Close() // what the hub still holds plays out
		p.sendStat("STMu", 0)
		return
	default:
		p.mu.Unlock()
	}

	p.mu.Lock()
	beat := p.cur != nil && now.Sub(p.lastBeat) >= p.opt.heartbeat
	if beat {
		p.lastBeat = now
	}
	r := p.rpc
	refresh := r.ok && p.cur != nil && !pending && !p.metaBusy && (p.metaDue || now.Sub(p.metaAt) >= p.opt.metaRefresh)
	if refresh {
		p.metaBusy, p.metaDue, p.metaAt = true, false, now
	}
	cur = p.cur
	p.mu.Unlock()
	if beat {
		p.sendStat("STMt", 0)
	} else if cur != nil {
		p.elapsed() // kept current for when playback is taken away
	}
	if refresh {
		go p.refreshMeta(r, sess, cur)
	}
}

// refreshMeta follows what a Lyrion server says is playing: a radio's titles, artwork that came late.
func (p *Player) refreshMeta(r rpc, sess streamer.Session, cur *track) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	m, _, ok := p.nowPlaying(ctx, r, false)
	p.mu.Lock()
	p.metaBusy = false
	set := ok && p.sess == sess && p.cur == cur && p.dec == cur && m != p.shown
	if set {
		p.shown = m
	}
	p.mu.Unlock()
	if set {
		sess.SetMeta(m)
	}
}

// ---- a track's two goroutines ----

// fetch reads the stream from the server into the track's buffer.
func (t *track) fetch() {
	defer t.p.tracks.Done()
	t.buf.CloseWrite(t.stream())
}

// disconnected tells the server how the stream's connection ended: 0 closed by the server, 2 broken, 3 unreachable.
func (t *track) disconnected(reason byte) {
	if t.ctx.Err() == nil {
		t.p.send(clientFrame("DSCO", []byte{reason}))
	}
}

func (t *track) stream() error {
	p := t.p
	// The port is the server's choice, the address is the server's own: the guard holds the dial to that.
	d := net.Dialer{Timeout: 10 * time.Second, Control: streamGuard(t.srv)}
	c, err := d.DialContext(t.ctx, "tcp", t.addr)
	if err != nil {
		p.logf("fetching the stream from %s: %v", t.addr, err)
		t.disconnected(3)
		return err
	}
	defer c.Close()
	defer context.AfterFunc(t.ctx, func() { c.Close() })()
	t.fetching.Store(true)
	defer t.fetching.Store(false)
	if _, err := c.Write(t.s.Header); err != nil { // the request is the server's (one GET: startTrack saw to that)
		t.disconnected(2)
		return err
	}
	br := bufio.NewReaderSize(c, 32<<10)
	head, err := readHeaders(br)
	if err != nil {
		t.disconnected(2)
		return err
	}
	if err := t.ctx.Err(); err != nil {
		return err
	}
	p.send(clientFrame("RESP", head))
	p.sendStat("STMh", 0)
	status, fields := parseHeaders(head)
	if status/100 != 2 {
		t.disconnected(0)
		return fmt.Errorf("the server answered the stream request with status %d", status)
	}
	select {
	case <-t.cont:
	case <-t.ctx.Done():
		return t.ctx.Err()
	}
	var body io.Reader = br
	if strings.Contains(strings.ToLower(fields["transfer-encoding"]), "chunked") {
		body = httputil.NewChunkedReader(br)
	} else if n, err := strconv.ParseInt(fields["content-length"], 10, 64); err == nil && n >= 0 {
		body = io.LimitReader(br, n)
	}
	if n := int(t.metaint.Load()); n > 0 {
		body = &icyReader{r: body, interval: n, left: n, onMeta: func(b []byte) { p.send(clientFrame("META", b)) }}
	}
	buf := make([]byte, 32<<10)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			p.bytes.Add(uint64(n))
			if _, werr := t.buf.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if err == io.EOF {
			t.disconnected(0)
			return nil
		}
		if err != nil {
			t.disconnected(2)
			return err
		}
	}
}

// readHeaders reads an HTTP response's head, up to and including its blank line.
func readHeaders(br *bufio.Reader) ([]byte, error) {
	var head []byte
	for {
		line, err := br.ReadSlice('\n')
		head = append(head, line...)
		if err != nil && err != bufio.ErrBufferFull {
			return nil, err
		}
		if len(head) > 64<<10 {
			return nil, errors.New("slimproto: the stream's response headers never end")
		}
		if err == nil && len(bytes.TrimRight(line, "\r\n")) == 0 {
			return head, nil
		}
	}
}

// parseHeaders gives the status code and the header fields (names in lower case) of a response head. The status
// line may be HTTP's or Shoutcast's ("ICY 200 OK").
func parseHeaders(head []byte) (status int, fields map[string]string) {
	fields = map[string]string{}
	for i, line := range strings.Split(string(head), "\n") {
		line = strings.TrimRight(line, "\r")
		if i == 0 {
			if f := strings.Fields(line); len(f) >= 2 {
				status, _ = strconv.Atoi(f[1])
			}
			continue
		}
		if k, v, ok := strings.Cut(line, ":"); ok {
			fields[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	return status, fields
}

// play decodes the buffered stream and writes it to the hub.
func (t *track) play() {
	p := t.p
	defer p.tracks.Done()
	defer t.cancel() // whatever happened, the fetch has nothing left to feed
	err := t.run()
	p.evMu.Lock()
	defer p.evMu.Unlock()
	p.mu.Lock()
	t.ended = true
	failed := err != nil && p.dec == t && t.ctx.Err() == nil
	p.mu.Unlock()
	if failed {
		p.logf("track failed: %v", err)
		p.sendStat("STMn", 0)
	}
}

func (t *track) run() error {
	p, s := t.p, t.s
	if s.Format == '?' {
		select {
		case c := <-t.codc:
			s.Format, s.SampleSize, s.SampleRate, s.Channels, s.Endian = c[0], c[1], c[2], c[3], c[4]
		case <-t.ctx.Done():
			return t.ctx.Err()
		}
	}
	if err := t.buf.waitFill(t.ctx, int(s.Threshold)*1024); err != nil {
		return err
	}
	if err := t.buf.failed(); err != nil { // nothing came: do not take the hub for it
		return err
	}
	if s.Autostart == '0' || s.Autostart == '2' { // buffered; the server says when to play
		p.sendStat("STMl", 0)
	}
	select {
	case <-t.start:
	case <-t.ctx.Done():
		return t.ctx.Err()
	}
	if p.cfg.Dec == nil || p.cfg.Sink == nil {
		return errors.New("slimproto: no decoder or no sink configured")
	}

	var (
		f   streamer.Format
		pcm io.Reader
		rc  io.ReadCloser
		err error
	)
	switch s.Format {
	case 'f':
		f, rc, err = p.cfg.Dec.Decode(t.ctx, t.buf, "flac", streamer.Format{})
	case 'p':
		br := bufio.NewReaderSize(t.buf, 64<<10)
		head, _ := br.Peek(12)
		raw, bigEndian, described := s.pcm()
		switch {
		case len(head) == 12 && string(head[:4]) == "RIFF" && string(head[8:]) == "WAVE":
			f, rc, err = p.cfg.Dec.Decode(t.ctx, br, "wav", streamer.Format{})
		case len(head) == 12 && string(head[:4]) == "FORM" && (string(head[8:]) == "AIFF" || string(head[8:]) == "AIFC"):
			f, rc, err = p.cfg.Dec.Decode(t.ctx, br, "", streamer.Format{})
		case described: // headerless, and exact: converted here, not by the decoder
			f = streamer.Format{Rate: raw.Rate, Channels: 2, Bits: raw.Bits}
			pcm = newRawPCM(br, raw.Bits/8, raw.Channels, bigEndian)
		default:
			err = errors.New("PCM with neither a header nor a described format")
		}
	default:
		err = fmt.Errorf("codec %q is not one this player advertises", s.Format)
	}
	if err != nil {
		return err
	}
	if rc != nil {
		defer rc.Close()
		pcm = rc
		if f.Channels == 1 {
			pcm, f.Channels = newMonoDup(rc), 2
		}
	}
	if !f.Valid() {
		return fmt.Errorf("the hub cannot play %d Hz, %d bit, %d channels", f.Rate, f.Bits, f.Channels)
	}
	w, sess, err := t.begin(f)
	if err != nil {
		return err
	}

	buf := make([]byte, 32<<10)
	have, skip := 0, int64(0)
	for {
		n, rerr := pcm.Read(buf[have:])
		have += n
		chunk := buf[:have-have%f.FrameBytes()] // whole frames only
		rest := buf[len(chunk):have]
		skip += t.skipMs.Swap(0) * int64(f.Rate) / 1000 * int64(f.FrameBytes())
		drop := min(skip, int64(len(chunk)))
		skip -= drop
		for chunk = chunk[drop:]; len(chunk) > 0; {
			if err := t.ctx.Err(); err != nil {
				return err
			}
			_, werr := w.Write(chunk)
			if werr == nil {
				p.mu.Lock()
				t.written += int64(len(chunk) / f.FrameBytes())
				p.mu.Unlock()
				break
			}
			if err := t.ctx.Err(); err != nil {
				return err
			}
			if !errors.Is(werr, streamer.ErrPreempted) {
				return werr
			}
			// Another source took the hub. Hold the stream here until the server resumes it.
			p.evMu.Lock()
			p.lost(sess)
			p.evMu.Unlock()
			if w, sess, err = t.begin(f); err != nil {
				return err
			}
		}
		have = copy(buf, rest)
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			if err := t.ctx.Err(); err != nil {
				return err
			}
			return rerr
		}
	}

	// All of it is in the hub: the server may send the next track, which will follow without a gap.
	p.evMu.Lock()
	defer p.evMu.Unlock()
	p.look(time.Now()) // so a short track is reported started before it is reported decoded
	p.mu.Lock()
	ok := p.dec == t && t.ctx.Err() == nil
	if ok {
		t.complete = true
	}
	p.mu.Unlock()
	if ok {
		p.sendStat("STMd", 0)
	}
	return nil
}

// begin starts the track on the hub's session, opening one if there is none, and waits first for as long as
// another source holds the hub.
func (t *track) begin(f streamer.Format) (io.WriteCloser, streamer.Session, error) {
	p := t.p
	for {
		if err := t.ctx.Err(); err != nil {
			return nil, nil, err
		}
		p.mu.Lock()
		if p.preempted {
			wake := p.wake
			p.mu.Unlock()
			select {
			case <-wake:
			case <-t.ctx.Done():
			}
			continue
		}
		again := t.begun
		p.mu.Unlock()

		sess, err := p.session(t)
		if err != nil {
			return nil, nil, err
		}
		if !again {
			t.meta, t.offset = p.describe(t)
		}
		// The track playing now runs on behind this one: note where it is, as the hub will count the new one.
		p.mu.Lock()
		cur := p.cur
		follow := cur != nil && cur != t && !cur.tail
		same := follow && cur.sess == sess && cur.tr == nil // a track the hub counts by itself needs no such note
		p.mu.Unlock()
		var frames int64
		var at time.Time
		if same {
			frames, at = sess.Played()
		}
		now := time.Now()
		p.mu.Lock()
		if follow {
			cur.tail, cur.t0, cur.h0 = true, now, cur.written // gone with its session, unless …
			if same {
				cur.h0 = heard(frames, at, now, cur.rate)
			}
		}
		p.mu.Unlock()

		w, err := sess.Begin(f, t.meta)
		if errors.Is(err, streamer.ErrPreempted) {
			p.evMu.Lock()
			p.lost(sess)
			p.evMu.Unlock()
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		p.mu.Lock()
		if t.begun {
			t.base += t.written
		}
		t.begun, t.sess, t.rate, t.written = true, sess, f.Rate, 0
		t.tr, _ = w.(streamer.Track)
		t.deadline = time.Time{}
		p.shown = t.meta
		pos := t.offset + time.Duration(t.base)*time.Second/time.Duration(f.Rate)
		p.mu.Unlock()
		if pos > 0 {
			sess.SetPosition(pos)
		}
		return w, sess, nil
	}
}

// session gives the hub's session, opening one (and so taking the hub) if the player has none.
func (p *Player) session(t *track) (streamer.Session, error) {
	p.mu.Lock()
	if p.dec != t {
		p.mu.Unlock()
		return nil, context.Canceled
	}
	if s := p.sess; s != nil {
		p.mu.Unlock()
		return s, nil
	}
	probed := p.rpcDone
	p.mu.Unlock()
	if probed != nil { // who the server is decides the controller's name and its controls
		select {
		case <-probed:
		case <-time.After(time.Second):
		case <-t.ctx.Done():
			return nil, t.ctx.Err()
		}
	}
	r := p.rpcNow()
	s, err := p.cfg.Sink.Open("squeezebox", controllerName(r), p.controls(r))
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	if p.dec != t || t.ctx.Err() != nil { // stopped meanwhile
		p.mu.Unlock()
		s.Close()
		return nil, context.Canceled
	}
	p.sess = s
	level, has := p.volume, p.hasVolume
	p.mu.Unlock()
	if has {
		s.Volume(level)
	}
	return s, nil
}

// describe asks a Lyrion server about the track: its metadata, and where in it the stream starts when the server
// says playback is already some way in (the listener seeked).
func (p *Player) describe(t *track) (streamer.Meta, time.Duration) {
	r := p.rpcNow()
	if !r.ok {
		return streamer.Meta{}, 0
	}
	p.mu.Lock()
	next := p.cur != nil && p.cur != t // buffered behind the track that is playing
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.ctx, time.Second)
	defer cancel()
	m, pos, _ := p.nowPlaying(ctx, r, next)
	if pos < time.Second {
		pos = 0
	}
	return m, pos
}
