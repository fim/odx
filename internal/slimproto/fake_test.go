package slimproto

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fim/odx/internal/streamer"
)

const wait = 5 * time.Second

// ---- a fake sink: records what the front end does to the hub ----

type fakeSink struct {
	mu       sync.Mutex
	opens    []fakeOpen
	sessions []*fakeSession
	hold     bool // tracks begun from now on are not reached by the output until released
	plain    bool // Begin's writers are no streamer.Track: a sink that only counts per session
}

type fakeOpen struct {
	source, controller string
	controls           streamer.Controls
}

func (s *fakeSink) Open(source, controller string, c streamer.Controls) (streamer.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, old := range s.sessions { // the newest listener wins
		old.preempt()
	}
	fs := &fakeSession{sink: s, done: make(chan struct{})}
	s.opens = append(s.opens, fakeOpen{source, controller, c})
	s.sessions = append(s.sessions, fs)
	return fs, nil
}

func (s *fakeSink) session(i int) *fakeSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i < len(s.sessions) {
		return s.sessions[i]
	}
	return nil
}

func (s *fakeSink) open(i int) fakeOpen {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opens[i]
}

func (s *fakeSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

func (s *fakeSink) setHold(v bool) {
	s.mu.Lock()
	s.hold = v
	s.mu.Unlock()
}

type fakeTrack struct {
	f    streamer.Format
	m    streamer.Meta
	data []byte
	held bool
	over bool
}

type fakeSession struct {
	sink      *fakeSink
	mu        sync.Mutex
	tracks    []*fakeTrack
	events    []string
	metas     []streamer.Meta
	volumes   []float64
	positions []time.Duration
	done      chan struct{}
	preempted bool
	closed    bool
	lag       int64 // frames written but not yet heard: the tail still in the hub
}

func (s *fakeSession) setLag(n int64) {
	s.mu.Lock()
	s.lag = n
	s.mu.Unlock()
}

func (s *fakeSession) log(e string) { s.events = append(s.events, e) }

func (s *fakeSession) Begin(f streamer.Format, m streamer.Meta) (io.WriteCloser, error) {
	s.sink.mu.Lock()
	hold, plain := s.sink.hold, s.sink.plain
	s.sink.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.preempted {
		return nil, streamer.ErrPreempted
	}
	if s.closed {
		return nil, io.ErrClosedPipe
	}
	for _, t := range s.tracks {
		t.over = true
	}
	t := &fakeTrack{f: f, m: m, held: hold}
	s.tracks = append(s.tracks, t)
	s.log("begin")
	w := &fakeWriter{s: s, t: t}
	if plain {
		return struct{ io.WriteCloser }{w}, nil
	}
	return w, nil
}

// on is the track the output is on, as the hub has it: the newest one it has reached; nil before any. Call with
// s.mu held.
func (s *fakeSession) on() *fakeTrack {
	for i := len(s.tracks) - 1; i >= 0; i-- {
		if !s.tracks[i].held {
			return s.tracks[i]
		}
	}
	return nil
}

// Played implements streamer.Track as the hub does: the track's own frames, none until the output reaches it, all
// of them once the output has moved on.
func (w *fakeWriter) Played() (int64, time.Time) {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	if w.t.held {
		return 0, time.Time{}
	}
	frames := int64(len(w.t.data) / w.t.f.FrameBytes())
	if w.s.on() == w.t {
		frames = max(0, frames-w.s.lag)
	}
	return frames, time.Now()
}

type fakeWriter struct {
	s *fakeSession
	t *fakeTrack
}

func (w *fakeWriter) Write(b []byte) (int, error) {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	switch {
	case w.s.preempted:
		return 0, streamer.ErrPreempted
	case w.s.closed, w.t.over:
		return 0, io.ErrClosedPipe
	}
	w.t.data = append(w.t.data, b...)
	return len(b), nil
}

func (w *fakeWriter) Close() error {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	w.t.over = true
	w.s.log("end")
	return nil
}

func (s *fakeSession) SetMeta(m streamer.Meta) {
	s.mu.Lock()
	s.metas = append(s.metas, m)
	s.mu.Unlock()
}
func (s *fakeSession) SetPosition(d time.Duration) {
	s.mu.Lock()
	s.positions = append(s.positions, d)
	s.mu.Unlock()
}
func (s *fakeSession) Pause()  { s.mu.Lock(); s.log("pause"); s.mu.Unlock() }
func (s *fakeSession) Resume() { s.mu.Lock(); s.log("resume"); s.mu.Unlock() }
func (s *fakeSession) Flush()  { s.mu.Lock(); s.log("flush"); s.mu.Unlock() }
func (s *fakeSession) Volume(l float64) {
	s.mu.Lock()
	s.volumes = append(s.volumes, l)
	s.mu.Unlock()
}

// Played is the hub's: the frames of the track the output is on. Across a gapless join that is still the previous
// track (all of it but the lag: its tail in the hub) while the one just begun is held; nothing here says how far
// the new one has got.
func (s *fakeSession) Played() (int64, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.on()
	if t == nil {
		return 0, time.Now()
	}
	return max(0, int64(len(t.data)/t.f.FrameBytes())-s.lag), time.Now()
}
func (s *fakeSession) Buffered() time.Duration { return 0 }
func (s *fakeSession) Done() <-chan struct{}   { return s.done }
func (s *fakeSession) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		s.log("close")
	}
	return nil
}

func (s *fakeSession) preempt() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.preempted && !s.closed {
		s.preempted = true
		close(s.done)
	}
}

func (s *fakeSession) release() {
	s.mu.Lock()
	s.lag = 0
	for _, t := range s.tracks {
		t.held = false
	}
	s.mu.Unlock()
}

func (s *fakeSession) snapshot() (events []string, tracks []fakeTrack) {
	s.mu.Lock()
	defer s.mu.Unlock()
	events = append(events, s.events...)
	for _, t := range s.tracks {
		c := *t
		c.data = append([]byte(nil), t.data...)
		tracks = append(tracks, c)
	}
	return
}

func (s *fakeSession) count(event string) int {
	ev, _ := s.snapshot()
	n := 0
	for _, e := range ev {
		if e == event {
			n++
		}
	}
	return n
}

func (s *fakeSession) lastVolume() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.volumes) == 0 {
		return -1
	}
	return s.volumes[len(s.volumes)-1]
}

func (s *fakeSession) lastMeta() streamer.Meta {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.metas) == 0 {
		return streamer.Meta{}
	}
	return s.metas[len(s.metas)-1]
}

// ---- a fake decoder: "FAKE" + rate(u32) + bits(u8) + channels(u8), then s32le PCM ----

type fakeDecoder struct {
	mu     sync.Mutex
	codecs []string
}

func fakeEncoded(rate, bits, ch int, pcm []byte) []byte {
	b := []byte("FAKE")
	b = binary.BigEndian.AppendUint32(b, uint32(rate))
	b = append(b, byte(bits), byte(ch))
	return append(b, pcm...)
}

func (d *fakeDecoder) Decode(ctx context.Context, enc io.Reader, codec string, in streamer.Format) (streamer.Format, io.ReadCloser, error) {
	d.mu.Lock()
	d.codecs = append(d.codecs, codec)
	d.mu.Unlock()
	if codec == "wav" { // the fake WAV is a RIFF/WAVE tag in front of the fake payload
		if _, err := io.ReadFull(enc, make([]byte, 12)); err != nil {
			return streamer.Format{}, nil, err
		}
	}
	h := make([]byte, 10)
	if _, err := io.ReadFull(enc, h); err != nil {
		return streamer.Format{}, nil, err
	}
	if string(h[:4]) != "FAKE" {
		return streamer.Format{}, nil, fmt.Errorf("fake decoder: not a fake stream")
	}
	f := streamer.Format{Rate: int(binary.BigEndian.Uint32(h[4:])), Bits: int(h[8]), Channels: int(h[9])}
	return f, io.NopCloser(enc), nil
}

func (d *fakeDecoder) seen() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.codecs...)
}

// pcm makes n stereo s32le frames with a recognisable ramp starting at seed.
func pcm(n int, seed uint32) []byte {
	b := make([]byte, 0, n*8)
	for i := 0; i < n; i++ {
		b = binary.LittleEndian.AppendUint32(b, seed+uint32(i)<<8)
		b = binary.LittleEndian.AppendUint32(b, ^(seed + uint32(i)<<8))
	}
	return b
}

// ---- a fake SlimProto server: the control connection, the stream endpoint, discovery and (optionally) JSON-RPC ----

type fakeServer struct {
	t       *testing.T
	slim    net.Listener
	stream  net.Listener
	udp     *net.UDPConn
	conns   chan *srvConn
	streams chan *streamConn
	fetches atomic.Int32 // connections made to the stream endpoint, whatever was sent on them
	mu      sync.Mutex
	json    int // the JSON port discovery answers with; 0 for none
	queries [][]byte
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	s := &fakeServer{t: t, conns: make(chan *srvConn, 8), streams: make(chan *streamConn, 8)}
	var err error
	for try := 0; ; try++ { // TCP and UDP on the same port, as a real server's 3483
		if s.slim, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			t.Fatal(err)
		}
		s.udp, err = net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: s.port()})
		if err == nil {
			break
		}
		s.slim.Close()
		if try > 20 {
			t.Fatal(err)
		}
	}
	if s.stream, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.slim.Close(); s.stream.Close(); s.udp.Close() })
	go func() {
		for {
			c, err := s.slim.Accept()
			if err != nil {
				return
			}
			s.conns <- &srvConn{t: t, c: c, br: bufio.NewReader(c)}
		}
	}()
	go func() {
		for {
			c, err := s.stream.Accept()
			if err != nil {
				return
			}
			s.fetches.Add(1)
			go func() {
				br := bufio.NewReader(c)
				var req strings.Builder
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						c.Close()
						return
					}
					req.WriteString(line)
					if line == "\r\n" {
						break
					}
				}
				s.streams <- &streamConn{t: t, c: c, req: req.String()}
			}()
		}
	}()
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := s.udp.ReadFromUDP(buf)
			if err != nil {
				return
			}
			s.mu.Lock()
			s.queries = append(s.queries, append([]byte(nil), buf[:n]...))
			jp := s.json
			s.mu.Unlock()
			if n == 0 || buf[0] != 'e' {
				continue
			}
			reply := []byte("E")
			if n > 1 { // a TLV request gets TLVs; a bare "e" a bare "E"
				reply = append(reply, "NAME\x04Test"...)
				if jp != 0 {
					v := strconv.Itoa(jp)
					reply = append(reply, "JSON"...)
					reply = append(reply, byte(len(v)))
					reply = append(reply, v...)
				}
			}
			s.udp.WriteToUDP(reply, from)
		}
	}()
	return s
}

func (s *fakeServer) port() int       { return s.slim.Addr().(*net.TCPAddr).Port }
func (s *fakeServer) streamPort() int { return s.stream.Addr().(*net.TCPAddr).Port }
func (s *fakeServer) addr() string    { return s.slim.Addr().String() }

func (s *fakeServer) setJSON(port int) {
	s.mu.Lock()
	s.json = port
	s.mu.Unlock()
}

func (s *fakeServer) accept() *srvConn {
	s.t.Helper()
	select {
	case c := <-s.conns:
		s.t.Cleanup(func() { c.c.Close() })
		return c
	case <-time.After(wait):
		s.t.Fatal("the player did not connect")
		return nil
	}
}

func (s *fakeServer) nextStream() *streamConn {
	s.t.Helper()
	select {
	case c := <-s.streams:
		s.t.Cleanup(func() { c.c.Close() })
		return c
	case <-time.After(wait):
		s.t.Fatal("the player did not fetch the stream")
		return nil
	}
}

type streamConn struct {
	t   *testing.T
	c   net.Conn
	req string
}

const okHeaders = "HTTP/1.1 200 OK\r\nContent-Type: audio/flac\r\nConnection: close\r\n\r\n"

func (s *streamConn) send(b []byte) {
	s.t.Helper()
	if _, err := s.c.Write(b); err != nil {
		s.t.Fatalf("stream write: %v", err)
	}
}
func (s *streamConn) close() { s.c.Close() }

type srvConn struct {
	t      *testing.T
	c      net.Conn
	br     *bufio.Reader
	others []frame // frames read past while waiting for something else
}

type frame struct {
	op      string
	payload []byte
}

// read returns the next client frame: opcode, 32-bit length, payload.
func (s *srvConn) read() frame {
	s.t.Helper()
	f, err := s.tryRead(wait)
	if err != nil {
		s.t.Fatalf("reading a frame: %v", err)
	}
	return f
}

func (s *srvConn) tryRead(d time.Duration) (frame, error) {
	s.c.SetReadDeadline(time.Now().Add(d))
	h := make([]byte, 8)
	if _, err := io.ReadFull(s.br, h); err != nil {
		return frame{}, err
	}
	p := make([]byte, binary.BigEndian.Uint32(h[4:]))
	if _, err := io.ReadFull(s.br, p); err != nil {
		return frame{}, err
	}
	return frame{string(h[:4]), p}, nil
}

// send writes a server frame: 16-bit length, opcode, payload.
func (s *srvConn) send(op string, payload []byte) {
	s.t.Helper()
	b := binary.BigEndian.AppendUint16(nil, uint16(4+len(payload)))
	b = append(b, op...)
	b = append(b, payload...)
	if _, err := s.c.Write(b); err != nil {
		s.t.Fatalf("server write: %v", err)
	}
}

type gotStat struct {
	event                        string
	streamSize, streamFull       uint32
	bytesReceived                uint64
	signal                       uint16
	jiffies, outSize, outFull    uint32
	elapsedSec, elapsedMs, stamp uint32
}

func parseStat(t *testing.T, p []byte) gotStat {
	t.Helper()
	if len(p) != 53 {
		t.Fatalf("STAT payload is %d bytes, want 53", len(p))
	}
	be := binary.BigEndian
	return gotStat{
		event: string(p[:4]), streamSize: be.Uint32(p[7:]), streamFull: be.Uint32(p[11:]),
		bytesReceived: uint64(be.Uint32(p[15:]))<<32 | uint64(be.Uint32(p[19:])), signal: be.Uint16(p[23:]),
		jiffies: be.Uint32(p[25:]), outSize: be.Uint32(p[29:]), outFull: be.Uint32(p[33:]),
		elapsedSec: be.Uint32(p[37:]), elapsedMs: be.Uint32(p[43:]), stamp: be.Uint32(p[47:]),
	}
}

// event returns the next STAT that is not a heartbeat (an STMt with no server timestamp); other frames are kept.
func (s *srvConn) event() gotStat {
	s.t.Helper()
	for {
		f := s.read()
		if f.op != "STAT" {
			s.others = append(s.others, f)
			continue
		}
		st := parseStat(s.t, f.payload)
		if st.event == "STMt" && st.stamp == 0 {
			continue
		}
		return st
	}
}

// expect reads the next events and fails unless they are exactly these, in this order.
func (s *srvConn) expect(events ...string) gotStat {
	s.t.Helper()
	var last gotStat
	for _, want := range events {
		last = s.event()
		if last.event != want {
			s.t.Fatalf("event %s, want %s (of %v)", last.event, want, events)
		}
	}
	return last
}

// frame reads on until a frame with this opcode arrives.
func (s *srvConn) frame(op string) []byte {
	s.t.Helper()
	for i, f := range s.others {
		if f.op == op {
			s.others = append(s.others[:i], s.others[i+1:]...)
			return f.payload
		}
	}
	for {
		f := s.read()
		if f.op == op {
			return f.payload
		}
		s.others = append(s.others, f)
	}
}

// quiet reads for d and returns every frame that came.
func (s *srvConn) quiet(d time.Duration) []frame {
	var got []frame
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		f, err := s.tryRead(time.Until(end))
		if err != nil {
			break
		}
		got = append(got, f)
	}
	return got
}

// timer asks for a status (strm t) with a timestamp and returns the STAT that echoes it.
func (s *srvConn) timer(stamp uint32) gotStat {
	s.t.Helper()
	s.strm('t', strmOpts{gain: stamp})
	for {
		st := s.event()
		if st.event == "STMt" && st.stamp == stamp {
			return st
		}
		s.t.Fatalf("event %s while waiting for the status reply", st.event)
	}
}

type strmOpts struct {
	autostart, format, size, rate, ch, endian byte
	threshold                                 byte
	gain                                      uint32
	port                                      int
	ip                                        [4]byte // where the stream is to be fetched; zero: from the server
	header                                    string
}

func (s *srvConn) strm(cmd byte, o strmOpts) {
	s.t.Helper()
	def := func(b *byte, v byte) {
		if *b == 0 {
			*b = v
		}
	}
	def(&o.autostart, '1')
	def(&o.format, 'f')
	def(&o.size, '?')
	def(&o.rate, '?')
	def(&o.ch, '?')
	def(&o.endian, '?')
	p := []byte{cmd, o.autostart, o.format, o.size, o.rate, o.ch, o.endian, o.threshold, 0, 0, '0', 0, 0, 0}
	p = binary.BigEndian.AppendUint32(p, o.gain)
	p = binary.BigEndian.AppendUint16(p, uint16(o.port))
	p = append(p, o.ip[:]...) // server address 0: the control connection's
	p = append(p, o.header...)
	s.send("strm", p)
}

const request = "GET /stream.flac?player=aa:bb HTTP/1.0\r\nUser-Agent: test\r\n\r\n"

// ---- JSON-RPC as a Lyrion server answers it ----

type fakeJSON struct {
	mu       sync.Mutex
	srv      *httptest.Server
	commands [][]any
	players  []string
	status   map[string]any
}

func newFakeJSON(t *testing.T) *fakeJSON {
	j := &fakeJSON{}
	j.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/jsonrpc.js" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Method != "slim.request" || len(req.Params) != 2 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		cmd, _ := req.Params[1].([]any)
		player, _ := req.Params[0].(string)
		j.mu.Lock()
		j.commands = append(j.commands, cmd)
		j.players = append(j.players, player)
		result := map[string]any{}
		if len(cmd) > 0 {
			switch cmd[0] {
			case "version":
				result = map[string]any{"_version": "9.0.0"}
			case "status":
				result = j.status
			}
		}
		j.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"id": 1, "method": "slim.request", "result": result})
	}))
	t.Cleanup(j.srv.Close)
	return j
}

func (j *fakeJSON) port() int { return j.srv.Listener.Addr().(*net.TCPAddr).Port }

func (j *fakeJSON) setStatus(st map[string]any) {
	j.mu.Lock()
	j.status = st
	j.mu.Unlock()
}

// sent reports whether a command with exactly these words was received, and for which player.
func (j *fakeJSON) sent(words ...string) (bool, string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for n, c := range j.commands {
		if len(c) != len(words) {
			continue
		}
		ok := true
		for i, w := range words {
			if fmt.Sprint(c[i]) != w {
				ok = false
			}
		}
		if ok {
			return true, j.players[n]
		}
	}
	return false, ""
}

// ---- the player under test ----

type env struct {
	t    *testing.T
	srv  *fakeServer
	sink *fakeSink
	hub  streamer.Sink // played to instead of the fake sink when set: the real hub
	dec  *fakeDecoder
	p    *Player
	dir  string
	stop func()
}

func testOptions(o *options) {
	o.tick = 5 * time.Millisecond
	o.heartbeat = 40 * time.Millisecond
	o.backoffMin = 10 * time.Millisecond
	o.backoffMax = 50 * time.Millisecond
	o.discoverWait = 200 * time.Millisecond
	o.jsonPort = 0 // no JSON-RPC unless discovery names a port: nothing on this machine's :9000 is asked
	o.metaRefresh = 30 * time.Millisecond
}

func start(t *testing.T, opts ...Option) *env {
	t.Helper()
	e := &env{t: t, srv: newFakeServer(t), sink: &fakeSink{}, dec: &fakeDecoder{}, dir: t.TempDir()}
	e.run(append([]Option{WithServer(e.srv.addr())}, opts...)...)
	return e
}

func (e *env) config() streamer.Config {
	var sink streamer.Sink = e.sink
	if e.hub != nil {
		sink = e.hub
	}
	return streamer.Config{Name: "odx", Host: "127.0.0.1", Dec: e.dec, Sink: sink, DataDir: e.dir,
		Logf: func(f string, a ...any) {}}
}

func (e *env) run(opts ...Option) {
	e.t.Helper()
	e.p = New(e.config(), append([]Option{testOptions}, opts...)...)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.p.Run(ctx) }()
	var once sync.Once
	e.stop = func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					e.t.Errorf("Run returned %v after its context was cancelled, want nil", err)
				}
			case <-time.After(wait):
				e.t.Error("Run did not return after its context was cancelled")
			}
		})
	}
	e.t.Cleanup(e.stop)
}

// connect accepts the player's connection and reads its HELO.
func (e *env) connect() (*srvConn, []byte) {
	e.t.Helper()
	c := e.srv.accept()
	f := c.read()
	if f.op != "HELO" {
		e.t.Fatalf("first frame %q, want HELO", f.op)
	}
	return c, f.payload
}

// play starts a FLAC-like stream and returns its connection once the player has asked for it.
func (e *env) play(c *srvConn) *streamConn {
	e.t.Helper()
	c.strm('s', strmOpts{port: e.srv.streamPort(), header: request})
	sc := e.srv.nextStream()
	if sc.req != request {
		e.t.Fatalf("stream request %q, want the strm frame's headers %q", sc.req, request)
	}
	return sc
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	end := time.Now().Add(wait)
	for !ok() {
		if time.Now().After(end) {
			t.Fatalf("never happened: %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (e *env) session(i int) *fakeSession {
	e.t.Helper()
	eventually(e.t, fmt.Sprintf("session %d opened", i), func() bool { return e.sink.session(i) != nil })
	return e.sink.session(i)
}

// written waits until track i of the session holds n bytes and returns them.
func (e *env) written(s *fakeSession, i, n int) []byte {
	e.t.Helper()
	var got []byte
	eventually(e.t, fmt.Sprintf("track %d holding %d bytes", i, n), func() bool {
		_, tr := s.snapshot()
		if i < len(tr) {
			got = tr[i].data
		}
		return len(got) >= n
	})
	return got
}
