package slimproto

import (
	"bytes"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// noEvents fails if the player reports anything but its heartbeat within d.
func noEvents(t *testing.T, c *srvConn, d time.Duration, why string) {
	t.Helper()
	for _, f := range c.quiet(d) {
		if f.op == "STAT" && string(f.payload[:4]) != "STMt" {
			t.Fatalf("STAT %s %s", f.payload[:4], why)
		}
	}
}

// ---- S1: each track's own progress across a gapless join ----

// The hub goes on counting the track being heard after the next one has begun (it holds about two seconds). The
// next track is reported started when its own first frame is heard, and until then the elapsed time is the first
// track's.
func TestTheNextTrackStartsWhenItIsHeardNotWhenItBegins(t *testing.T) {
	e := start(t)
	c, _ := e.connect()
	one, two := pcm(22050, 1), pcm(11025, 5000)
	sc := e.play(c)
	sc.send([]byte(okHeaders))
	sc.send(fakeEncoded(44100, 16, 2, one))
	c.expect("STMf", "STMc", "STMh", "STMs")
	s := e.session(0)
	e.written(s, 0, len(one))

	e.sink.setHold(true)
	s.setLag(4410) // 100 ms of the first track are still in the hub
	sc.close()
	c.expect("STMd")
	sc2 := e.play(c)
	sc2.send([]byte(okHeaders))
	sc2.send(fakeEncoded(44100, 16, 2, two))
	c.expect("STMf", "STMc", "STMh")
	e.written(s, 1, len(two))
	if st := c.timer(1); st.elapsedMs != 400 {
		t.Fatalf("elapsed %d ms with 100 ms of the first track to go, want its 400", st.elapsedMs)
	}
	s.setLag(2205)
	if st := c.timer(2); st.elapsedMs != 450 {
		t.Fatalf("elapsed %d ms with 50 ms of the first track to go, want its 450", st.elapsedMs)
	}
	sc2.close()
	c.expect("STMd")
	noEvents(t, c, 100*time.Millisecond, "while the first track is still being heard")
	s.setLag(0)
	if st := c.timer(3); st.elapsedMs != 500 {
		t.Fatalf("elapsed %d ms at the end of the first track, want its 500", st.elapsedMs)
	}
	noEvents(t, c, 50*time.Millisecond, "before the output reached the second track")
	if s.count("close") != 0 {
		t.Fatal("the session was closed with a track still to play")
	}
	s.release()
	if st := c.expect("STMs"); st.elapsedMs != 250 {
		t.Fatalf("elapsed %d ms as the second track is heard (whole, in the fake), want 250", st.elapsedMs)
	}
	c.expect("STMu")
}

// A next track shorter than what the hub holds is all written while the previous one is still heard: that is not
// the end of playback.
func TestANextTrackShorterThanTheHubsBufferWaitsItsTurn(t *testing.T) {
	e := start(t)
	c, _ := e.connect()
	one, two := pcm(88200, 1), pcm(4410, 5000)
	sc := e.play(c)
	sc.send([]byte(okHeaders))
	sc.send(fakeEncoded(44100, 16, 2, one))
	c.expect("STMf", "STMc", "STMh", "STMs")
	s := e.session(0)
	e.written(s, 0, len(one))

	e.sink.setHold(true)
	s.setLag(44100) // a second of the first track is still in the hub
	sc.close()
	c.expect("STMd")
	sc2 := e.play(c)
	sc2.send([]byte(okHeaders))
	sc2.send(fakeEncoded(44100, 16, 2, two))
	sc2.close()
	c.expect("STMf", "STMc", "STMh", "STMd")
	noEvents(t, c, 150*time.Millisecond, "for a track that has not been heard yet")
	if s.count("close") != 0 {
		t.Fatal("the session was closed under the first track's last second and the whole second track")
	}
	if st := c.timer(1); st.elapsedMs != 1000 {
		t.Fatalf("elapsed %d ms, want the first track's 1000", st.elapsedMs)
	}
	s.release()
	if st := c.expect("STMs"); st.elapsedMs != 100 {
		t.Fatalf("elapsed %d ms as the short track is heard, want its 100", st.elapsedMs)
	}
	c.expect("STMu")
	eventually(t, "the session closed after the last track", func() bool { return s.count("close") == 1 })
	_, tracks := s.snapshot()
	if len(tracks) != 2 || !bytes.Equal(tracks[1].data, two) {
		t.Fatal("the short track did not reach the sink whole")
	}
}

// A sink whose writers are no streamer.Track is still played to, counting by the session.
func TestASinkThatCountsOnlyPerSessionStillPlays(t *testing.T) {
	e := start(t)
	e.sink.mu.Lock()
	e.sink.plain = true
	e.sink.mu.Unlock()
	c, _ := e.connect()
	sc := e.play(c)
	sc.send([]byte(okHeaders))
	sc.send(fakeEncoded(44100, 16, 2, pcm(4410, 1)))
	c.expect("STMf", "STMc", "STMh", "STMs")
	e.written(e.session(0), 0, 4410*8)
	if st := c.timer(1); st.elapsedMs != 100 {
		t.Fatalf("elapsed %d ms, want 100", st.elapsedMs)
	}
	sc.close()
	c.expect("STMd", "STMu")
}

// ---- S2: where a stream may be fetched, and what may be sent there ----

func TestStreamRequestMustBeOneWellFormedGET(t *testing.T) {
	for _, ok := range []string{
		request,
		"GET /stream.flac HTTP/1.1\r\nHost: 192.0.2.9:9000\r\nIcy-MetaData: 1\r\nAccept: */*\r\n\r\n",
		"GET /a%20b?x=1&y=\xc3\xa9 HTTP/1.0\r\n\r\n",
	} {
		if err := validRequest([]byte(ok)); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range badRequests {
		if err := validRequest([]byte(bad)); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

var badRequests = []string{
	"",
	"POST /x HTTP/1.0\r\n\r\n",
	"get /x HTTP/1.0\r\n\r\n",
	"GET /x HTTP/1.0\r\n",
	"GET /x HTTP/1.0\r\n\r\nGET /y HTTP/1.0\r\n\r\n",
	"GET /x HTTP/1.0\r\n\r\nbody",
	"GET /x HTTP/1.0\r\nA: b\x00\r\n\r\n",
	"GET /x HTTP/1.0\nHost: a\n\n",
	"GET /x HTTP/1.0\r\nHost: a\nEvil: 1\r\n\r\n",
	"GET /x HTTP/1.0\r\nHost: a\rEvil: 1\r\n\r\n",
	"GET /x HTTP/2\r\n\r\n",
	"GET /x HTTP/1.0 extra\r\n\r\n",
	"GET  /x HTTP/1.0\r\n\r\n",
	"GET x HTTP/1.0\r\n\r\n",
	"GET /x\r\n\r\n",
	"GET /x HTTP/1.0\r\nno colon here\r\n\r\n",
	"GET /x HTTP/1.0\r\n: empty name\r\n\r\n",
	"GET /x HTTP/1.0\r\nBad Name: 1\r\n\r\n",
	"GET /x HTTP/1.0\r\nA: 1\r\n folded\r\n\r\n",
	"GET /x HTTP/1.0\r\nA: \x01\r\n\r\n",
	"\x16\x03\x01\x02\x00\x01\x00\x01\xfc\x03\x03",
	"*1\r\n$8\r\nFLUSHALL\r\n\r\n",
}

// A request that is not one GET is never sent anywhere: the track fails before a connection is made.
func TestAStreamRequestThatIsNotAGETIsNotSent(t *testing.T) {
	e := start(t)
	c, _ := e.connect()
	for _, bad := range badRequests {
		c.strm('s', strmOpts{port: e.srv.streamPort(), header: bad})
		c.expect("STMf", "STMn")
	}
	time.Sleep(50 * time.Millisecond)
	if n := e.srv.fetches.Load(); n != 0 {
		t.Fatalf("%d connections were made for requests that are not a GET", n)
	}
	if e.sink.count() != 0 {
		t.Fatal("the hub was opened")
	}
	// The player is not left broken by them.
	sc := e.play(c)
	sc.send([]byte(okHeaders))
	sc.send(fakeEncoded(44100, 16, 2, pcm(441, 1)))
	c.expect("STMf", "STMc", "STMh", "STMs")
}

// ownAddress is an address of this machine that is not loopback; the test is skipped when it has none.
func ownAddress(t *testing.T) net.IP {
	t.Helper()
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			return n.IP.To4()
		}
	}
	t.Skip("this machine has no address but loopback")
	return nil
}

// A server (anything that answered discovery) cannot point the player at another service of this machine.
func TestAStreamFromAnotherAddressOfThisMachineIsRefused(t *testing.T) {
	own := ownAddress(t)
	l, err := net.Listen("tcp4", net.JoinHostPort(own.String(), "0"))
	if err != nil {
		t.Skipf("cannot listen on %s: %v", own, err)
	}
	defer l.Close()
	var reached atomic.Bool
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			reached.Store(true)
			conn.Close()
		}
	}()
	e := start(t)
	c, _ := e.connect()
	c.strm('s', strmOpts{port: l.Addr().(*net.TCPAddr).Port, ip: [4]byte(own), header: request})
	c.expect("STMf", "STMn") // refused before anything is dialled: the address is not the server's
	time.Sleep(50 * time.Millisecond)
	if reached.Load() {
		t.Fatal("the player connected to a service of this machine that is not its server")
	}
}

// ---- S3: a server that keeps sending the player away ----

func TestARedirectLoopBacksOffAndLeaksNothing(t *testing.T) {
	// The JSON-RPC port of the "server": it accepts and never answers, and counts how many probes hang on it at once.
	hang, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer hang.Close()
	var open, most atomic.Int32
	go func() {
		for {
			conn, err := hang.Accept()
			if err != nil {
				return
			}
			if n := open.Add(1); n > most.Load() {
				most.Store(n)
			}
			go func() {
				io.Copy(io.Discard, conn) // until the client gives up
				open.Add(-1)
				conn.Close()
			}()
		}
	}()
	e := start(t, func(o *options) { o.jsonPort = hang.Addr().(*net.TCPAddr).Port })
	var connections atomic.Int32
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			case c := <-e.srv.conns:
				connections.Add(1)
				if f, err := c.tryRead(wait); err == nil && f.op == "HELO" {
					b := []byte{0, 8, 's', 'e', 'r', 'v', 127, 0, 0, 1} // go to this very server
					c.c.Write(b)
				}
				go func() { io.Copy(io.Discard, c.c); c.c.Close() }()
			}
		}
	}()
	time.Sleep(600 * time.Millisecond)
	n := connections.Load()
	close(stop)
	wg.Wait()
	e.stop()
	// With the test's backoff of 10 to 50 ms: the first redirect is followed at once, the rest ever more slowly.
	if n < 3 || n > 25 {
		t.Fatalf("%d connections in 600 ms of being redirected to the same server, want a handful", n)
	}
	if m := most.Load(); m > 2 {
		t.Fatalf("%d JSON-RPC probes were open at once: each pass left one behind", m)
	}
}

// ---- S4: a timed pause and a real one ----

func playing(t *testing.T) (*env, *srvConn, *fakeSession) {
	t.Helper()
	e := start(t)
	c, _ := e.connect()
	sc := e.play(c)
	sc.send([]byte(okHeaders))
	sc.send(fakeEncoded(44100, 16, 2, pcm(4410, 1)))
	c.expect("STMf", "STMc", "STMh", "STMs")
	return e, c, e.session(0)
}

func TestATimedPauseResumesByItself(t *testing.T) {
	_, c, s := playing(t)
	c.strm('p', strmOpts{gain: 60})
	eventually(t, "paused", func() bool { return s.count("pause") == 1 })
	eventually(t, "resumed after the interval", func() bool { return s.count("resume") == 1 })
	time.Sleep(100 * time.Millisecond)
	if n := s.count("resume"); n != 1 {
		t.Fatalf("resumed %d times", n)
	}
}

func TestATimedPauseDoesNotUndoARealPause(t *testing.T) {
	_, c, s := playing(t)
	c.strm('p', strmOpts{gain: 150})
	eventually(t, "paused for the interval", func() bool { return s.count("pause") == 1 })
	c.strm('p', strmOpts{}) // the listener pauses inside the interval
	c.expect("STMp")
	time.Sleep(300 * time.Millisecond)
	if n := s.count("resume"); n != 0 {
		t.Fatal("the timed pause's end resumed playback the listener had paused")
	}
	c.strm('u', strmOpts{})
	c.expect("STMr")
	eventually(t, "resumed by the server", func() bool { return s.count("resume") == 1 })
}

func TestStopAndUnpauseEndATimedPause(t *testing.T) {
	_, c, s := playing(t)
	c.strm('p', strmOpts{gain: 400})
	eventually(t, "paused for the interval", func() bool { return s.count("pause") == 1 })
	c.strm('u', strmOpts{}) // the server resumes before the interval is over
	c.expect("STMr")
	begun := time.Now()
	eventually(t, "resumed at once", func() bool { return s.count("resume") == 1 })
	if d := time.Since(begun); d > 200*time.Millisecond {
		t.Fatalf("resumed after %v: the unpause waited for the timer", d)
	}
	time.Sleep(500 * time.Millisecond)
	if n := s.count("resume"); n != 1 {
		t.Fatalf("resumed %d times: the timer fired after the unpause", n)
	}

	c.strm('p', strmOpts{gain: 100})
	eventually(t, "paused again", func() bool { return s.count("pause") == 2 })
	c.strm('q', strmOpts{})
	c.expect("STMf")
	eventually(t, "closed by stop", func() bool { return s.count("close") == 1 })
	time.Sleep(250 * time.Millisecond)
	if n := s.count("resume"); n != 1 {
		t.Fatal("the timed pause's end resumed a session that was stopped")
	}
}

// ---- S5: a new stream over an unfinished one ----

func TestANewStreamOverAnUnfinishedTrackFlushesIt(t *testing.T) {
	e, c, s := playing(t) // its stream is still open: the track is not all here
	e.written(s, 0, 4410*8)
	sc2 := e.play(c) // the listener chose another track
	c.expect("STMf", "STMc")
	eventually(t, "what was buffered of the abandoned track is dropped", func() bool { return s.count("flush") == 1 })
	if st := c.timer(1); st.elapsedMs != 0 {
		t.Fatalf("elapsed %d ms after the track was abandoned, want 0 until the new one is heard", st.elapsedMs)
	}
	sc2.send([]byte(okHeaders))
	sc2.send(fakeEncoded(44100, 16, 2, pcm(8820, 77)))
	c.expect("STMh", "STMs")
	e.written(s, 1, 8820*8)
	if st := c.timer(2); st.elapsedMs != 200 {
		t.Fatalf("elapsed %d ms in the new track, want 200", st.elapsedMs)
	}
	sc2.close()
	c.expect("STMd", "STMu")
	if s.count("flush") != 1 || e.sink.count() != 1 {
		t.Fatal("want one flush, in the one session")
	}
}

// The track that follows gaplessly, and one that replaces it before any of it reached the hub, flush nothing: the
// track being heard plays out.
func TestANextStreamBehindACompleteTrackDoesNotFlush(t *testing.T) {
	e := start(t)
	c, _ := e.connect()
	sc := e.play(c)
	sc.send([]byte(okHeaders))
	sc.send(fakeEncoded(44100, 16, 2, pcm(4410, 1)))
	c.expect("STMf", "STMc", "STMh", "STMs")
	s := e.session(0)
	e.sink.setHold(true)
	s.setLag(2205)
	sc.close()
	c.expect("STMd")
	e.play(c) // the next track: nothing of it comes yet
	c.expect("STMf", "STMc")
	sc3 := e.play(c) // the listener changed what is next
	c.expect("STMf", "STMc")
	sc3.send([]byte(okHeaders))
	sc3.send(fakeEncoded(44100, 16, 2, pcm(441, 9)))
	c.expect("STMh")
	e.written(s, 1, 441*8)
	if s.count("flush") != 0 {
		t.Fatal("the track being heard was flushed for a change of what follows it")
	}
	s.release()
	c.expect("STMs")
}
