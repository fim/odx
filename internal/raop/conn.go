package raop

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fim/odx/internal/streamer"
)

// conn is one sender's RTSP connection. Its requests are handled one at a time on its own goroutine, which owns
// everything here but meta (the player reads it) and the socket (anyone may close it).
type conn struct {
	srv           *Server
	nc            *net.TCPConn
	id            int
	local, remote net.IP

	ann        *announce
	st         *stream
	sess       streamer.Session
	controller string
	clientName string
	userAgent  string
	dacpID     string
	activeRem  string
	volumeDB   float64
	haveVolume bool
	// The one Apple-Challenge this connection has had signed, and its answer.
	challenge, challengeSig string
	evicted                 bool // under srv.mu: closed to make room, and no longer counted

	metaMu sync.Mutex
	meta   streamer.Meta

	closeOnce sync.Once
}

func newConn(s *Server, nc *net.TCPConn, id int) *conn {
	return &conn{srv: s, nc: nc, id: id, local: nc.LocalAddr().(*net.TCPAddr).IP, remote: nc.RemoteAddr().(*net.TCPAddr).IP}
}

func (c *conn) logf(format string, args ...any) {
	c.srv.cfg.Logf("airplay: %v: "+format, append([]any{c.remote}, args...)...)
}

// shutdown closes the connection, from any goroutine; serve then cleans up.
func (c *conn) shutdown(why string) {
	c.closeOnce.Do(func() {
		c.logf("closing: %s", why)
		c.nc.Close()
	})
}

func (c *conn) serve() {
	defer func() {
		c.stopPlayback()
		c.srv.forget(c)
		c.closeOnce.Do(func() { c.nc.Close() })
	}()
	br := bufio.NewReaderSize(c.nc, 16<<10)
	for {
		if !c.awaitRequest(br) {
			return
		}
		// Once a request has begun, the rest of it and then its body each have requestTimeout to arrive.
		c.nc.SetReadDeadline(time.Now().Add(c.srv.requestTimeout))
		req, n, err := readHead(br)
		if err == nil && n > 0 {
			c.nc.SetReadDeadline(time.Now().Add(c.srv.requestTimeout))
			req.body, err = readBody(br, n)
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				c.logf("%v", err)
			}
			return
		}
		resp := c.handle(req)
		c.nc.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if err := resp.write(c.nc); err != nil {
			return
		}
	}
}

// awaitRequest waits for the first byte of the next request. A connection that says nothing for idle is closed: a
// sender that went away without a word would otherwise hold its place, and the hub if it was playing, for ever.
// One with a stream is there as long as anything of it is heard, on RTSP or on the stream's sockets (audio, sync,
// its answers to our clock queries): not every sender sends OPTIONS while it plays.
func (c *conn) awaitRequest(br *bufio.Reader) bool {
	last := time.Now()
	for {
		idle := c.srv.idle
		if c.st != nil {
			idle = c.srv.streamIdle
			if h := c.st.lastHeard(); h.After(last) {
				last = h
			}
		}
		deadline := last.Add(idle)
		if !deadline.After(time.Now()) {
			c.logf("closing: nothing heard for %v", idle)
			return false
		}
		c.nc.SetReadDeadline(deadline)
		_, err := br.Peek(1)
		if err == nil {
			return true
		}
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				c.logf("%v", err)
			}
			return false
		}
	}
}

func (c *conn) handle(req *request) *response {
	resp := &response{code: 200}
	resp.set("CSeq", req.get("CSeq"))
	resp.set("Server", "AirTunes/105.1")
	// A sender challenges once, in its first request. One signature a connection: each is an RSA private-key
	// operation, and requests are free to send.
	switch ch := req.get("Apple-Challenge"); {
	case ch == "":
	case c.challenge == "":
		sig, err := appleResponse(airportKey(), ch, c.local, c.srv.hardwareAddr())
		if err != nil {
			c.logf("%v", err)
			resp.code = 400
			return resp
		}
		c.challenge, c.challengeSig = ch, sig
		resp.set("Apple-Response", sig)
	case ch == c.challenge:
		resp.set("Apple-Response", c.challengeSig)
	}
	// who is sending, and how to reach its remote control: senders repeat these on every request
	if v := req.get("X-Apple-Client-Name"); v != "" {
		c.clientName = v
	}
	if v := req.get("User-Agent"); v != "" {
		c.userAgent = v
	}
	if v := req.get("DACP-ID"); v != "" {
		c.dacpID = v
	}
	if v := req.get("Active-Remote"); v != "" {
		c.activeRem = v
	}

	switch req.method {
	case "OPTIONS":
		resp.set("Public", "ANNOUNCE, SETUP, RECORD, PAUSE, FLUSH, TEARDOWN, OPTIONS, GET_PARAMETER, SET_PARAMETER")
	case "ANNOUNCE":
		c.logf("sender: %s", senderFingerprint(req))
		ann, err := parseAnnounce(req.body, airportKey())
		if err != nil {
			c.logf("ANNOUNCE refused: %v", err)
			resp.code = 415
			break
		}
		c.stopPlayback()
		c.ann = ann
		c.srv.takeOver(c)
	case "SETUP":
		resp.code = c.setup(req, resp)
	case "RECORD":
		resp.code = c.record(resp)
	case "FLUSH", "PAUSE":
		if c.st != nil {
			v, ok := param(req.get("RTP-Info"), "rtptime")
			ts, err := strconv.ParseUint(v, 10, 32)
			c.st.flush(uint32(ts), ok && err == nil)
		}
	case "TEARDOWN":
		resp.set("Connection", "close")
		c.stopPlayback()
		c.ann = nil
	case "SET_PARAMETER":
		resp.code = c.setParameter(req)
	case "GET_PARAMETER":
		if strings.Contains(string(req.body), "volume") {
			resp.set("Content-Type", "text/parameters")
			resp.body = []byte(fmt.Sprintf("volume: %.6f\r\n", c.volumeDB))
		}
	default:
		resp.code = 501
	}
	return resp
}

func (c *conn) setup(req *request, resp *response) int {
	if c.ann == nil {
		return 455
	}
	transport := req.get("Transport")
	if proto, _, _ := strings.Cut(transport, ";"); strings.Contains(strings.ToUpper(proto), "TCP") {
		return 461
	}
	port := func(name string) int {
		v, _ := param(transport, name)
		n, _ := strconv.Atoi(v)
		if n < 0 || n > 65535 {
			n = 0
		}
		return n
	}
	c.stopPlayback()
	st, err := newStream(c, c.ann, port("control_port"), port("timing_port"))
	if err != nil {
		c.logf("SETUP: %v", err)
		return 500
	}
	c.st = st
	a, ct, tm := st.ports()
	resp.set("Transport", fmt.Sprintf("RTP/AVP/UDP;unicast;mode=record;server_port=%d;control_port=%d;timing_port=%d", a, ct, tm))
	resp.set("Session", "1")
	resp.set("Audio-Jack-Status", "connected; type=analog")
	return 200
}

func (c *conn) record(resp *response) int {
	if c.st == nil {
		return 455
	}
	// What we add to the latency the sender's sync packets state, in frames: an AirPort Express says 11025.
	resp.set("Audio-Latency", strconv.Itoa(extraLatencyFrames))
	if c.sess != nil {
		return 200 // a resume: the stream is already playing
	}
	c.controller = c.controllerName()
	sess, err := c.srv.cfg.Sink.Open("airplay", c.controller, c.controls())
	if err != nil {
		c.logf("RECORD refused: %v", err)
		return 453
	}
	c.sess = sess
	if c.haveVolume {
		sess.Volume(volumeLevel(c.volumeDB))
	}
	c.st.start(sess)
	go func(st *stream) { // another source took the hub: tell the sender the only way RTSP allows
		select {
		case <-sess.Done():
			c.shutdown("another source is playing")
		case <-st.quit:
		}
	}(c.st)
	c.srv.playing(c, true)
	c.logf("playing for %s (%s %d Hz %d-bit)", c.controller, c.ann.codec, c.ann.format.Rate, c.ann.format.Bits)
	return 200
}

// stopPlayback ends the stream and the session, if any: what was buffered is dropped, as a listener who stops
// expects, unless the hub is no longer ours.
func (c *conn) stopPlayback() {
	if c.st != nil {
		c.st.signalStop()
	}
	if c.sess != nil {
		select {
		case <-c.sess.Done():
		default:
			c.sess.Flush()
		}
		c.sess.Close()
		c.sess = nil
		c.srv.playing(c, false)
	}
	if c.st != nil {
		c.st.wait()
		c.st = nil
	}
}

func (c *conn) controllerName() string {
	if c.clientName != "" {
		return c.clientName
	}
	if product, _, ok := strings.Cut(c.userAgent, "/"); ok && product != "" && product != "AirPlay" {
		return product
	}
	return c.remote.String()
}

func (c *conn) currentMeta() streamer.Meta {
	c.metaMu.Lock()
	defer c.metaMu.Unlock()
	return c.meta
}

// updateMeta changes what is known about the track and shows it.
func (c *conn) updateMeta(change func(*streamer.Meta)) {
	c.metaMu.Lock()
	change(&c.meta)
	m := c.meta
	c.metaMu.Unlock()
	if c.sess != nil {
		c.sess.SetMeta(m)
	}
}

func (c *conn) setParameter(req *request) int {
	ct, _, _ := strings.Cut(strings.ToLower(req.get("Content-Type")), ";")
	switch ct = strings.TrimSpace(ct); {
	case ct == "text/parameters":
		p := parseParameters(req.body)
		if v, ok := p["volume"]; ok {
			db, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return 400
			}
			c.volumeDB, c.haveVolume = min(max(db, -144), 0), true
			if c.sess != nil {
				c.sess.Volume(volumeLevel(db))
			}
		}
		if v, ok := p["progress"]; ok {
			start, _, end, err := parseProgress(v)
			if err != nil {
				return 400
			}
			var dur time.Duration
			if n := int32(end - start); n > 0 && c.ann != nil {
				dur = framesToDuration(int64(n), c.ann.format.Rate)
			}
			c.updateMeta(func(m *streamer.Meta) { m.Duration = dur })
			if c.st != nil {
				c.st.progress(start, end)
			}
		}
	case ct == "application/x-dmap-tagged":
		if title, artist, album, ok := parseDMAP(req.body); ok {
			c.updateMeta(func(m *streamer.Meta) { m.Title, m.Artist, m.Album = title, artist, album })
		}
	case strings.HasPrefix(ct, "image/"):
		art := artDataURL(ct, req.body)
		c.updateMeta(func(m *streamer.Meta) { m.ArtURL = art })
	}
	return 200
}

func framesToDuration(frames int64, rate int) time.Duration {
	return time.Duration(frames) * time.Second / time.Duration(rate)
}
