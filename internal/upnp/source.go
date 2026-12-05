package upnp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fim/odx/internal/streamer"
)

const userAgent = "odx-gateway/1 UPnP/1.0 DLNADOC/1.50"

const (
	maxRedirects = 5        // followed for one track: a streaming service's link, then its CDN's
	maxICYHeader = 64 << 10 // bytes of a SHOUTcast server's status line and headers
)

// fetcher is what tracks are fetched with. Every connection it makes (the URL's, each redirect's, a SHOUTcast
// server's) is dialled under the guard of netguard.go: for a control point elsewhere, never to this machine.
type fetcher struct {
	client *http.Client
	dialer *net.Dialer
}

// newFetcher builds the fetcher for tracks named by a control point on this machine (local) or elsewhere. Its HTTP
// client has no overall timeout (a track or a radio stream is read for as long as it plays) but bounds connecting
// and waiting for the response to start; it follows a few redirects and uses no proxy, since the servers are on
// the LAN or named by it. tlsConfig is nil outside tests.
func newFetcher(local bool, tlsConfig *tls.Config) *fetcher {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 15 * time.Second, Control: dialControl(local)}
	return &fetcher{dialer: dialer, client: &http.Client{
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           dialer.DialContext,
			TLSClientConfig:       tlsConfig,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 20 * time.Second,
			DisableCompression:    true, // byte offsets must be the file's
			MaxIdleConnsPerHost:   2,
			IdleConnTimeout:       30 * time.Second,
		},
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return fmt.Errorf("more than %d redirects", maxRedirects)
			}
			return nil
		},
	}}
}

// fetch GETs rawurl from byte offset from. It returns 200 and 206 responses; anything else is an error.
func (f *fetcher) fetch(ctx context.Context, rawurl string, from int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawurl, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "*/*")
	if from > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(from, 10)+"-")
	} else {
		req.Header.Set("Icy-MetaData", "1") // a radio stream then carries its titles in band
	}
	resp, err := f.client.Do(req)
	if err != nil {
		// SHOUTcast 1 answers "ICY 200 OK", which net/http refuses as no HTTP at all.
		if from == 0 && req.URL.Scheme == "http" && ctx.Err() == nil && strings.Contains(err.Error(), "malformed HTTP") {
			return f.fetchICY(ctx, req.URL)
		}
		return nil, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		resp.Body.Close()
		return nil, fmt.Errorf("HTTP %s", resp.Status)
	}
	// A partial answer is the bytes asked for only if it says so: one from another offset shifts every sample of
	// raw PCM or WAV behind it (by an odd byte: noise at full scale), so it is no answer at all.
	if resp.StatusCode == http.StatusPartialContent {
		cr := resp.Header.Get("Content-Range")
		if start, ok := contentRangeStart(cr); !ok || start != from {
			resp.Body.Close()
			return nil, fmt.Errorf("%w: asked for the bytes from %d, answered with Content-Range %q", errWrongRange, from, cr)
		}
	}
	return resp, nil
}

// errWrongRange: a server answered a byte range with other bytes than were asked for, or did not say which.
var errWrongRange = errors.New("the server answered a byte range with another")

// contentRangeStart is the first byte of a Content-Range ("bytes 100-199/200", "bytes 100-199/*").
func contentRangeStart(v string) (int64, bool) {
	unit, rest, ok := strings.Cut(strings.TrimSpace(v), " ")
	if !ok || !strings.EqualFold(unit, "bytes") {
		return 0, false
	}
	first, _, ok := strings.Cut(strings.TrimSpace(rest), "-")
	if !ok || first == "" {
		return 0, false
	}
	for _, c := range first {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(first, 10, 64)
	return n, err == nil
}

// fetchICY speaks to a SHOUTcast 1 server: an HTTP request, answered by "ICY 200 OK" and headers.
func (f *fetcher) fetchICY(ctx context.Context, u *url.URL) (*http.Response, error) {
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "80")
	}
	conn, err := f.dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	_, err = fmt.Fprintf(conn, "GET %s HTTP/1.0\r\nHost: %s\r\nUser-Agent: %s\r\nAccept: */*\r\nIcy-MetaData: 1\r\n\r\n", u.RequestURI(), u.Host, userAgent)
	if err != nil {
		stop()
		conn.Close()
		return nil, err
	}
	// The status line and the headers are read within a limit: a line that never ends is not collected.
	limit := &io.LimitedReader{R: conn, N: maxICYHeader}
	br := bufio.NewReaderSize(limit, 16<<10)
	tp := textproto.NewReader(br)
	status, err := tp.ReadLine()
	if err == nil && !strings.HasPrefix(status, "ICY 200") {
		err = fmt.Errorf("%q", status)
	}
	var header textproto.MIMEHeader
	if err == nil {
		header, err = tp.ReadMIMEHeader()
	}
	if err != nil {
		stop()
		conn.Close()
		if limit.N <= 0 {
			err = fmt.Errorf("its headers are longer than %d kB", maxICYHeader>>10)
		}
		return nil, fmt.Errorf("a SHOUTcast answer: %w", err)
	}
	limit.N = math.MaxInt64 // the stream itself has no end
	conn.SetDeadline(time.Time{})
	body := &closerFunc{Reader: br, close: func() error { stop(); return conn.Close() }}
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header(header), Body: body, ContentLength: -1}, nil
}

type closerFunc struct {
	io.Reader
	close func() error
}

func (c *closerFunc) Close() error { return c.close() }

// resumeBody is a response body that asks again from where it broke: a server drops a connection that a paused
// renderer has not read from for a while, and the track must go on from there when the listener resumes.
type resumeBody struct {
	ctx  context.Context
	from *fetcher
	url  string
	wait time.Duration // before a retry, times the attempt
	logf func(string, ...any)

	body     io.ReadCloser
	pos, end int64 // bytes of the resource read so far, and its size
	tries    int
}

const maxResumes = 3

func (b *resumeBody) Read(p []byte) (int, error) {
	for {
		n, err := b.body.Read(p)
		b.pos += int64(n)
		if n > 0 {
			b.tries = 0
		}
		if err == nil || b.pos >= b.end || b.ctx.Err() != nil {
			return n, err
		}
		if b.tries >= maxResumes {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return n, err
		}
		b.tries++
		b.logf("upnp: the connection broke at byte %d of %d (%v); asking again from there", b.pos, b.end, err)
		b.body.Close()
		b.body = io.NopCloser(strings.NewReader(""))
		select {
		case <-b.ctx.Done():
			return n, b.ctx.Err()
		case <-time.After(b.wait * time.Duration(b.tries)):
		}
		resp, ferr := b.from.fetch(b.ctx, b.url, b.pos)
		switch {
		case errors.Is(ferr, errWrongRange): // not asked again, and nothing of it is read
			return n, fmt.Errorf("resuming at byte %d: %w", b.pos, ferr)
		case ferr != nil:
			b.logf("upnp: resuming: %v", ferr)
		case resp.StatusCode != http.StatusPartialContent:
			resp.Body.Close()
			return n, fmt.Errorf("the server would not resume at byte %d: %w", b.pos, err)
		default:
			b.body = resp.Body
		}
		if n > 0 {
			return n, nil
		}
	}
}

func (b *resumeBody) Close() error { return b.body.Close() }

// icyReader removes SHOUTcast metadata from a stream: after every metaint bytes of audio comes a length byte (in
// units of 16 bytes) and that much text, of which StreamTitle is the title playing.
type icyReader struct {
	r       io.Reader
	metaint int
	left    int // audio bytes until the next metadata block
	title   func(string)
}

func (i *icyReader) Read(p []byte) (int, error) {
	if i.left == 0 {
		var n [1]byte
		if _, err := io.ReadFull(i.r, n[:]); err != nil {
			return 0, err
		}
		if n[0] > 0 {
			meta := make([]byte, int(n[0])*16)
			if _, err := io.ReadFull(i.r, meta); err != nil {
				return 0, err
			}
			if t, ok := streamTitle(string(meta)); ok {
				i.title(t)
			}
		}
		i.left = i.metaint
	}
	if len(p) > i.left {
		p = p[:i.left]
	}
	n, err := i.r.Read(p)
	i.left -= n
	return n, err
}

// streamTitle finds StreamTitle='…'; in a metadata block. Titles contain apostrophes, so the value ends at the
// last "';" before the next field or the end.
func streamTitle(meta string) (string, bool) {
	meta = strings.TrimRight(meta, "\x00")
	_, rest, ok := strings.Cut(meta, "StreamTitle='")
	if !ok {
		return "", false
	}
	end := strings.Index(rest, "';Stream")
	if end < 0 {
		end = strings.LastIndex(rest, "';")
	}
	if end < 0 {
		end = len(strings.TrimSuffix(rest, "'"))
	}
	return strings.TrimSpace(sanitize(rest[:end])), true
}

// bePCM converts big-endian PCM (audio/L16, audio/L24) to the hub's s32le stereo: samples are left-justified, a
// mono stream is duplicated.
type bePCM struct {
	r        io.Reader
	bytes    int // per sample: 2 or 3
	channels int // 1 or 2
	buf      []byte
}

func (b *bePCM) Read(p []byte) (int, error) {
	frames := len(p) / 8
	if frames == 0 {
		return 0, io.ErrShortBuffer
	}
	in := b.bytes * b.channels
	if cap(b.buf) < frames*in {
		b.buf = make([]byte, frames*in)
	}
	n, err := io.ReadFull(b.r, b.buf[:frames*in])
	frames = n / in // a partial frame at the very end is dropped
	if frames > 0 && errors.Is(err, io.ErrUnexpectedEOF) {
		err = nil // the next Read reports the end
	} else if errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.EOF
	}
	for f := 0; f < frames; f++ {
		for c := 0; c < 2; c++ {
			s := b.buf[f*in+(c%b.channels)*b.bytes:]
			var v uint32
			if b.bytes == 2 {
				v = uint32(s[0])<<24 | uint32(s[1])<<16
			} else {
				v = uint32(s[0])<<24 | uint32(s[1])<<16 | uint32(s[2])<<8
			}
			binary.LittleEndian.PutUint32(p[f*8+c*4:], v)
		}
	}
	return frames * 8, err
}

// monoToStereo duplicates the channel of s32le mono PCM.
type monoToStereo struct {
	r   io.Reader
	buf []byte
}

func (m *monoToStereo) Read(p []byte) (int, error) {
	frames := len(p) / 8
	if frames == 0 {
		return 0, io.ErrShortBuffer
	}
	if cap(m.buf) < frames*4 {
		m.buf = make([]byte, frames*4)
	}
	n, err := io.ReadFull(m.r, m.buf[:frames*4])
	frames = n / 4
	if errors.Is(err, io.ErrUnexpectedEOF) {
		if err = nil; frames == 0 {
			err = io.EOF
		}
	}
	for f := 0; f < frames; f++ {
		copy(p[f*8:], m.buf[f*4:f*4+4])
		copy(p[f*8+4:], m.buf[f*4:f*4+4])
	}
	return frames * 8, err
}

// source is one track opened for playing: its PCM in the hub's format, and what goes with it.
type source struct {
	format streamer.Format
	pcm    io.Reader     // s32le stereo
	base   time.Duration // where in the track the PCM starts
	exact  time.Duration // the track's length when the bytes say so (raw PCM); 0 otherwise

	closeOnce sync.Once
	closers   []io.Closer
	cancel    context.CancelFunc

	mu      sync.Mutex
	meta    streamer.Meta
	station string
	live    streamer.Session // the session to tell of new titles while this source is what plays
}

func (s *source) Close() {
	s.closeOnce.Do(func() {
		s.cancel()
		for i := len(s.closers) - 1; i >= 0; i-- {
			s.closers[i].Close()
		}
	})
}

func (s *source) currentMeta() streamer.Meta {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta
}

// setLive names the session that shows this source's titles, nil when it no longer plays.
func (s *source) setLive(sess streamer.Session) {
	s.mu.Lock()
	s.live = sess
	s.mu.Unlock()
}

// setTitle takes a radio stream's in-band title: "Artist - Title" as stations write it.
func (s *source) setTitle(t string) {
	if t == "" {
		return
	}
	s.mu.Lock()
	if artist, title, ok := strings.Cut(t, " - "); ok {
		s.meta.Artist, s.meta.Title = strings.TrimSpace(artist), strings.TrimSpace(title)
	} else {
		s.meta.Artist, s.meta.Title = "", t
	}
	if s.station != "" {
		s.meta.Album = s.station
	}
	m, live := s.meta, s.live
	s.mu.Unlock()
	if live != nil {
		live.SetMeta(m)
	}
}

// seekPlan is what a track's first response taught about seeking in it.
type seekPlan struct {
	size   int64           // of the resource in bytes; 0 when unknown
	ranges bool            // the server takes byte ranges
	codec  string          // what the track's first bytes said it is: the decoder's hint
	raw    streamer.Format // the source's format when it is raw PCM; Rate 0 otherwise
}

// byteOffset is the byte at which to ask for the track to start at offset, and whether bytes map to time at all:
// exactly for raw PCM, by the share of the file for the frame-synchronised codecs (MP3, ADTS AAC), which decode
// from any byte. Other formats need their header, so they are decoded from the start and skipped.
func (p seekPlan) byteOffset(offset, duration time.Duration) (int64, bool) {
	if !p.ranges || p.size <= 0 || offset <= 0 {
		return 0, false
	}
	switch {
	case p.raw.Rate > 0:
		frame := int64(p.raw.Channels * p.raw.Bits / 8)
		at := int64(offset.Seconds()*float64(p.raw.Rate)) * frame
		return at, at < p.size
	case (p.codec == "mp3" || p.codec == "aac") && duration > 0:
		at := int64(float64(p.size) * offset.Seconds() / duration.Seconds())
		return at, at > 0 && at < p.size
	}
	return 0, false
}

// identify says what a track is from its first bytes: the codec to decode it as, or the format of raw PCM. rest is
// the track from its first byte again. What is a container is known by streamer.SniffCodec alone, the rule the
// decoder itself goes by (sniff.go): no label makes data a format its bytes do not show.
//
// Raw PCM has no first bytes to know it by, so it is taken on a label, and only on one that spells it out, from
// the party that sends the bytes: the SERVER's own Content-Type audio/L16 or audio/L24 with a rate. The control
// point's word (the res element's protocolInfo) counts only when the server gives no type of its own (none, or
// application/octet-stream) and the protocolInfo states rate and channels both. It is never inferred from an
// extension. And a label is not enough against the bytes: what starts as a container is decoded as that, and what
// is text, or carries a chain of MPEG or ADTS frames anywhere in what is looked at, is refused. Anything else that
// is no format the renderer knows is refused too: nothing of it reaches the decoder or the hub.
func identify(body io.Reader, contentType, resType string) (codec string, raw streamer.Format, rest io.Reader, err error) {
	raw, isRaw := rawPCMLabel(contentType, resType)
	var head []byte
	limit := sniffBytes
	var rerr error
	for want := 512; rerr == nil; want *= 4 { // a little first: a radio stream at a low bit rate takes seconds to send much
		if tag := id3v2Size(head); tag > 0 { // look past a tag (cover art) as far as the decoder does
			limit = min(max(limit, tag+sniffBytes), sniffMax)
			want = max(want, tag+4096)
		}
		want = min(want, limit)
		if len(head) < want {
			head = append(head, make([]byte, want-len(head))...)[:len(head)]
			var n int
			n, rerr = io.ReadFull(body, head[len(head):want])
			head = head[:len(head)+n]
		}
		if c, ok := streamer.SniffCodec(head); ok {
			return c, streamer.Format{}, io.MultiReader(bytes.NewReader(head), body), nil
		}
		if len(head) >= limit {
			break
		}
	}
	if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
		return "", streamer.Format{}, nil, rerr
	}
	said := mediaType(contentType)
	if said == "" {
		said = "of no stated type"
	}
	if !isRaw {
		return "", streamer.Format{}, nil, fmt.Errorf("%w: the data (%s) starts as no audio format the renderer plays", errIllegalMIME, said)
	}
	switch {
	case looksLikeText(head):
		return "", streamer.Format{}, nil, fmt.Errorf("%w: the data (%s) is text, not samples", errIllegalMIME, said)
	case carriesFrames(head):
		return "", streamer.Format{}, nil, fmt.Errorf("%w: the data (%s) carries MPEG or AAC frames, not samples", errIllegalMIME, said)
	}
	return "", raw, io.MultiReader(bytes.NewReader(head), body), nil
}

// rawPCMLabel is the format of raw PCM when the track is labelled as that by who may say so: see identify.
func rawPCMLabel(contentType, resType string) (streamer.Format, bool) {
	if f, ok := parsePCMType(contentType); ok {
		return f, true
	}
	switch mediaType(contentType) {
	case "", "application/octet-stream": // the server says nothing of its own
	default:
		return streamer.Format{}, false
	}
	if f, ok := parsePCMType(resType); ok && statesChannels(resType) {
		return f, true
	}
	return streamer.Format{}, false
}

// opener opens tracks: the fetchers, the decoder and the options they are used with.
type opener struct {
	peers, local *fetcher // for tracks set by a control point elsewhere, and by one on this machine
	dec          streamer.Decoder
	logf         func(string, ...any)
	wait         time.Duration
}

// open fetches tr and starts decoding it from offset. plan is what an earlier open of the same track learned (the
// zero value for the first); the plan returned is for the next.
func (o *opener) open(parent context.Context, tr *track, offset time.Duration, plan seekPlan) (*source, seekPlan, error) {
	ctx, cancel := context.WithCancel(parent)
	src := &source{base: offset, cancel: cancel, meta: tr.meta}
	fail := func(err error) (*source, seekPlan, error) {
		src.Close()
		return nil, plan, err
	}
	from, ranged := plan.byteOffset(offset, tr.meta.Duration)
	fetcher := o.peers
	if tr.local {
		fetcher = o.local
	}
	resp, err := fetcher.fetch(ctx, tr.fetchURL, from)
	if err != nil {
		return fail(err)
	}
	src.closers = append(src.closers, resp.Body)
	if ranged && resp.StatusCode != http.StatusPartialContent {
		ranged = false // the server sent the whole file after all: skip through it
	}

	// A stream that carries its titles in band (SHOUTcast) is never asked for by byte range, to seek or to resume:
	// the offsets would count the metadata, and the bytes of a range come without it (it is asked for only from
	// the start), so the reader below would cut "metadata" out of audio. When its connection breaks the track
	// ends; the control point starts it again, from the start of what is live.
	metaint, _ := strconv.Atoi(resp.Header.Get("Icy-Metaint"))
	if metaint > 0 && ranged {
		return fail(errors.New("a byte range of a stream with in-band metadata"))
	}

	if !ranged { // a whole response: learn what a later seek needs
		// Many servers take byte ranges without saying so: one is tried unless the server says "none", and a
		// whole response to it is skipped through instead.
		plan = seekPlan{size: resp.ContentLength, ranges: metaint <= 0 && !strings.EqualFold(resp.Header.Get("Accept-Ranges"), "none")}
		if plan.size < 0 {
			plan.size = 0
		}
	}

	var body io.Reader = resp.Body
	if plan.ranges && plan.size > 0 {
		rb := &resumeBody{ctx: ctx, from: fetcher, url: tr.fetchURL, wait: o.wait, logf: o.logf, body: resp.Body, pos: from, end: plan.size}
		src.closers[0] = rb
		body = rb
	}
	if metaint > 0 {
		src.station = sanitize(strings.TrimSpace(resp.Header.Get("Icy-Name")))
		body = &icyReader{r: body, metaint: metaint, left: metaint, title: src.setTitle}
	}

	if !ranged {
		// What the track is. A byte range of it (a seek, below) is of the track this found; it has no first bytes
		// to look at.
		res, _ := tr.item.resFor(tr.fetchURL)
		if plan.codec, plan.raw, body, err = identify(body, resp.Header.Get("Content-Type"), res.MIME); err != nil {
			return fail(err)
		}
	}

	if plan.raw.Rate > 0 {
		src.format = streamer.Format{Rate: plan.raw.Rate, Channels: 2, Bits: plan.raw.Bits}
		src.pcm = &bePCM{r: body, bytes: plan.raw.Bits / 8, channels: plan.raw.Channels}
		if plan.size > 0 {
			frames := plan.size / int64(plan.raw.Channels*plan.raw.Bits/8)
			src.exact = time.Duration(float64(frames) / float64(plan.raw.Rate) * float64(time.Second))
		}
	} else {
		if plan.codec == "" { // the decoder is never left to guess what it is given
			return fail(errIllegalMIME)
		}
		f, pcm, err := o.dec.Decode(ctx, body, plan.codec, streamer.Format{})
		if err != nil {
			return fail(fmt.Errorf("decoding: %w", err))
		}
		src.closers = append(src.closers, pcm)
		src.format, src.pcm = f, pcm
		switch f.Channels {
		case 2:
		case 1:
			src.format.Channels = 2
			src.pcm = &monoToStereo{r: pcm}
		default:
			return fail(fmt.Errorf("%d channels: the hub plays stereo", f.Channels))
		}
	}
	if !src.format.Valid() {
		return fail(fmt.Errorf("a format the hub cannot play: %d Hz, %d bit", src.format.Rate, src.format.Bits))
	}
	if offset > 0 && !ranged {
		skip := int64(offset.Seconds()*float64(src.format.Rate)) * int64(src.format.FrameBytes())
		if _, err := io.CopyN(io.Discard, src.pcm, skip); err != nil {
			return fail(fmt.Errorf("skipping to %s: %w", formatDuration(offset), err))
		}
	}
	return src, plan, nil
}
