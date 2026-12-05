package raop

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// stillOpen reports whether the server has left the connection open: it answers an OPTIONS.
func (c *rtspClient) stillOpen() bool {
	c.cseq++
	c.conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := fmt.Fprintf(c.conn, "OPTIONS * RTSP/1.0\r\nCSeq: %d\r\n\r\n", c.cseq); err != nil {
		return false
	}
	for {
		line, err := c.br.ReadString('\n')
		if err != nil {
			return false
		}
		if line == "\r\n" {
			return true
		}
	}
}

// closedWithin reports whether the server ends the connection within d.
func (c *rtspClient) closedWithin(d time.Duration) bool {
	c.conn.SetReadDeadline(time.Now().Add(d))
	_, err := c.br.ReadByte()
	return err != nil && !strings.Contains(err.Error(), "timeout")
}

// One address gets two connections (a sender, and the same sender coming back before its old connection was seen
// to be dead). A third takes the place of the oldest that is not the one playing, so a sender is never shut out by
// its own leftovers and never has more than two.
func TestConnectionsFromOneAddressAreCapped(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, nil)
	playing := play(t, s, nil) // the oldest, and the one that may play
	idle1 := dialRTSP(t, s)
	idle1.ok("OPTIONS", nil, nil)
	if !playing.stillOpen() || !idle1.stillOpen() {
		t.Fatal("two connections from one address are not both served")
	}
	idle2 := dialRTSP(t, s)
	idle2.ok("OPTIONS", nil, nil)
	if !idle1.closedWithin(2 * time.Second) {
		t.Fatal("a third connection from one address did not close the oldest idle one")
	}
	if !playing.stillOpen() || !idle2.stillOpen() {
		t.Fatal("the playing connection or the newest one was closed")
	}
	if sink.session(t, 0).snap().closed {
		t.Fatal("the session playing was ended by connections that only connected")
	}
}

// And all addresses together get eight: the ninth takes the place of the oldest that is not playing.
func TestConnectionsInAllAreCapped(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, func(s *Server) { s.maxConnsPerIP = 100 }) // the tests have one address
	playing := play(t, s, nil)
	var idle []*rtspClient
	for range maxConns - 1 {
		c := dialRTSP(t, s)
		c.ok("OPTIONS", nil, nil)
		idle = append(idle, c)
	}
	for _, c := range idle {
		if !c.stillOpen() {
			t.Fatalf("one of %d connections was closed", maxConns)
		}
	}
	ninth := dialRTSP(t, s)
	ninth.ok("OPTIONS", nil, nil)
	if !idle[0].closedWithin(2 * time.Second) {
		t.Fatal("a ninth connection did not close the oldest idle one")
	}
	if !playing.stillOpen() || !ninth.stillOpen() || !idle[1].stillOpen() {
		t.Fatal("the wrong connection was closed")
	}
}

// A connection that says nothing is closed: after idle between requests, and sooner inside a request or its body.
func TestSilentConnectionsAreClosed(t *testing.T) {
	s := startServer(t, &fakeSink{}, func(s *Server) {
		s.idle, s.requestTimeout = 300*time.Millisecond, 150*time.Millisecond
	})
	t.Run("between requests", func(t *testing.T) {
		c := dialRTSP(t, s)
		c.ok("OPTIONS", nil, nil)
		start := time.Now()
		if !c.closedWithin(3 * time.Second) {
			t.Fatal("still open")
		}
		if d := time.Since(start); d < 250*time.Millisecond {
			t.Fatalf("closed after %v, before it had been idle", d)
		}
	})
	t.Run("inside a request", func(t *testing.T) {
		c := dialRTSP(t, s)
		io.WriteString(c.conn, "OPTIONS * RTSP/1.0\r\nCSeq: 1\r\n")
		start := time.Now()
		if !c.closedWithin(3*time.Second) || time.Since(start) > 280*time.Millisecond {
			t.Fatalf("a request left unfinished was not given up on after the request's own time (%v)", time.Since(start))
		}
	})
	t.Run("inside a body", func(t *testing.T) {
		c := dialRTSP(t, s)
		io.WriteString(c.conn, "SET_PARAMETER * RTSP/1.0\r\nCSeq: 1\r\nContent-Type: image/jpeg\r\nContent-Length: 8000000\r\n\r\nabc")
		start := time.Now()
		if !c.closedWithin(3*time.Second) || time.Since(start) > 280*time.Millisecond {
			t.Fatalf("a body left unfinished was not given up on (%v)", time.Since(start))
		}
	})
}

// A sender that is playing says nothing on RTSP for as long as the music lasts (not every sender sends OPTIONS to
// keep the connection): its audio and its answers to our clock queries are what show it is there.
func TestAPlayingSenderIsNotIdle(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, func(s *Server) { s.idle, s.streamIdle = 200*time.Millisecond, 200*time.Millisecond })
	sn := play(t, s, nil)
	payloads, _ := raopFixtures(t, "ffmpeg-music")
	for end := time.Now().Add(700 * time.Millisecond); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		sn.send(sn.next(payloads[0]))
	}
	if !sn.stillOpen() {
		t.Fatal("a sender that was sending audio all along was closed as idle")
	}
	// It goes away without a word (out of range, out of battery): the hub is given up.
	start := time.Now()
	if !sn.closedWithin(3 * time.Second) {
		t.Fatal("a sender gone silent on every channel still holds its connection")
	}
	if d := time.Since(start); d < 150*time.Millisecond {
		t.Fatalf("closed %v after its last word", d)
	}
	waitFor(t, "its session to close", func() bool { return sink.session(t, 0).snap().closed })
}

// Only artwork is large. Everything else a sender sends as a body (SDP, parameters, DMAP text) is a few kilobytes,
// and is refused beyond 64 kB.
func TestBodyLimits(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, nil)
	sn := play(t, s, nil)
	art := make([]byte, 3<<20)
	rand.Read(art)
	art[0], art[1], art[2] = 0xff, 0xd8, 0xff
	sn.ok("SET_PARAMETER", map[string]string{"Content-Type": "image/jpeg"}, art)
	want := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(art)
	waitFor(t, "the artwork", func() bool {
		m := sink.session(t, 0).snap().metas
		return len(m) > 0 && m[len(m)-1].ArtURL == want
	})

	for name, head := range map[string]string{
		"parameters":         "SET_PARAMETER * RTSP/1.0\r\nCSeq: 1\r\nContent-Type: text/parameters\r\nContent-Length: 65537\r\n\r\n",
		"an announcement":    "ANNOUNCE * RTSP/1.0\r\nCSeq: 1\r\nContent-Type: application/sdp\r\nContent-Length: 1000000\r\n\r\n",
		"artwork not as one": "OPTIONS * RTSP/1.0\r\nCSeq: 1\r\nContent-Type: image/jpeg\r\nContent-Length: 1000000\r\n\r\n",
		"artwork too large":  "SET_PARAMETER * RTSP/1.0\r\nCSeq: 1\r\nContent-Type: image/jpeg\r\nContent-Length: 8388609\r\n\r\n",
	} {
		c := dialRTSP(t, s)
		io.WriteString(c.conn, head)
		if !c.closedWithin(2 * time.Second) {
			t.Errorf("%s: a body over the limit was waited for", name)
		}
	}
	c := dialRTSP(t, s)
	c.ok("SET_PARAMETER", map[string]string{"Content-Type": "text/parameters"}, bytes.Repeat([]byte("x"), 65536))
}

// The length a request claims is not memory: the body is taken as it arrives.
func TestABodyIsNotAllocatedBeforeItArrives(t *testing.T) {
	raw := "SET_PARAMETER * RTSP/1.0\r\nContent-Type: image/jpeg\r\nContent-Length: 8388608\r\n\r\nonly this much"
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range 20 {
		if _, err := readRequest(bufio.NewReader(strings.NewReader(raw))); err == nil {
			t.Fatal("a body cut short was accepted")
		}
	}
	runtime.ReadMemStats(&after)
	if got := (after.TotalAlloc - before.TotalAlloc) / 20; got > 1<<20 {
		t.Fatalf("%d bytes allocated for a request that sent 14 of the 8388608 it claimed", got)
	}
}

// Answering an Apple-Challenge is an RSA signature. A sender asks once; a connection gets one.
func TestOneAppleChallengeIsSignedPerConnection(t *testing.T) {
	s := startServer(t, &fakeSink{}, nil)
	c := dialRTSP(t, s)
	challenge := func() string {
		b := make([]byte, 16)
		rand.Read(b)
		return base64.RawStdEncoding.EncodeToString(b)
	}
	if r := c.do("OPTIONS", map[string]string{"Apple-Challenge": "!!"}, nil); r.code != 400 {
		t.Fatalf("a malformed challenge: status %d", r.code)
	}
	first := challenge()
	sig := c.ok("OPTIONS", map[string]string{"Apple-Challenge": first}, nil).header["apple-response"]
	if sig == "" {
		t.Fatal("the first challenge was not answered")
	}
	if again := c.ok("ANNOUNCE", map[string]string{"Apple-Challenge": first, "Content-Type": "application/sdp"}, []byte(testSDP(t, make([]byte, 16), make([]byte, 16)))); again.header["apple-response"] != sig {
		t.Fatal("the same challenge repeated was not given the same answer")
	}
	for range 3 {
		if r := c.ok("OPTIONS", map[string]string{"Apple-Challenge": challenge()}, nil); r.header["apple-response"] != "" {
			t.Fatal("a second challenge on one connection was signed")
		}
	}
	// Another connection has its own.
	if r := dialRTSP(t, s).ok("OPTIONS", map[string]string{"Apple-Challenge": challenge()}, nil); r.header["apple-response"] == "" {
		t.Fatal("a new connection's challenge was not answered")
	}
}

// A packet that does not decode is played as silence, which the listener hears as nothing at all. The log says why,
// once for a stream and not once a packet: a sender whose every packet is refused sends 125 a second.
func TestWhyPacketsAreRefusedIsLoggedOnce(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	sink := &fakeSink{}
	s := startServer(t, sink, func(s *Server) {
		s.cfg.Logf = func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, fmt.Sprintf(format, args...))
		}
	})
	sn := play(t, s, nil)
	payloads, _ := raopFixtures(t, "ffmpeg-music")
	noEnd := append([]byte(nil), payloads[0]...)
	noEnd[len(noEnd)-1] = 0 // the END tag gone, as from a sender that never wrote one
	for range 5 {
		sn.send(sn.next(noEnd))
	}
	sn.send(sn.next(payloads[0]))
	waitFor(t, "the six packets to be played", func() bool { return len(sink.session(t, 0).snap().pcm) == 6*352*8 })
	sn.ok("TEARDOWN", nil, nil)
	said := func(what string) (n int) {
		mu.Lock()
		defer mu.Unlock()
		for _, l := range lines {
			if strings.Contains(l, what) {
				n++
			}
		}
		return n
	}
	waitFor(t, "the count at the end", func() bool { return said("5 packets that did not decode") == 1 })
	if n := said("no END after the element"); n != 1 {
		t.Fatalf("the reason was logged %d times, want once", n)
	}
}
