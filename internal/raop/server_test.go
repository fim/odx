package raop

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fim/odx/internal/streamer"
)

// ---- a fake hub ----

type fakeSink struct {
	mu       sync.Mutex
	sessions []*fakeSession
	err      error
}

func (k *fakeSink) Open(source, controller string, c streamer.Controls) (streamer.Session, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.err != nil {
		return nil, k.err
	}
	if n := len(k.sessions); n > 0 {
		k.sessions[n-1].preempt()
	}
	s := &fakeSession{source: source, controller: controller, controls: c, done: make(chan struct{})}
	k.sessions = append(k.sessions, s)
	return s, nil
}

func (k *fakeSink) count() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.sessions)
}

// session waits for the i-th session to be opened.
func (k *fakeSink) session(t *testing.T, i int) *fakeSession {
	t.Helper()
	waitFor(t, "a session to open", func() bool { return k.count() > i })
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.sessions[i]
}

type fakeSession struct {
	source, controller string
	controls           streamer.Controls

	mu        sync.Mutex
	formats   []streamer.Format
	begins    []streamer.Meta
	metas     []streamer.Meta
	positions []time.Duration
	volumes   []float64
	pcm       []byte
	firstPCM  time.Time
	flushes   int
	closed    bool
	gone      bool
	done      chan struct{}
}

func (s *fakeSession) preempt() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.gone && !s.closed {
		s.gone = true
		close(s.done)
	}
}

func (s *fakeSession) Begin(f streamer.Format, m streamer.Meta) (io.WriteCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gone {
		return nil, streamer.ErrPreempted
	}
	s.formats, s.begins = append(s.formats, f), append(s.begins, m)
	return fakeWriter{s}, nil
}
func (s *fakeSession) SetMeta(m streamer.Meta) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metas = append(s.metas, m)
}
func (s *fakeSession) SetPosition(p time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.positions = append(s.positions, p)
}
func (s *fakeSession) Pause()  {}
func (s *fakeSession) Resume() {}
func (s *fakeSession) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flushes++
}
func (s *fakeSession) Volume(l float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.volumes = append(s.volumes, l)
}
func (s *fakeSession) Played() (int64, time.Time) { return 0, time.Now() }
func (s *fakeSession) Buffered() time.Duration    { return 0 }
func (s *fakeSession) Done() <-chan struct{}      { return s.done }
func (s *fakeSession) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

// snap returns a copy of the session's record under its lock.
func (s *fakeSession) snap() fakeSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fakeSession{
		formats: append([]streamer.Format{}, s.formats...), begins: append([]streamer.Meta{}, s.begins...),
		metas: append([]streamer.Meta{}, s.metas...), positions: append([]time.Duration{}, s.positions...),
		volumes: append([]float64{}, s.volumes...), pcm: append([]byte{}, s.pcm...), firstPCM: s.firstPCM,
		flushes: s.flushes, closed: s.closed, gone: s.gone,
	}
}

type fakeWriter struct{ s *fakeSession }

func (w fakeWriter) Write(p []byte) (int, error) {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	if w.s.gone {
		return 0, streamer.ErrPreempted
	}
	if w.s.closed {
		return 0, io.ErrClosedPipe
	}
	if len(w.s.pcm) == 0 {
		w.s.firstPCM = time.Now()
	}
	w.s.pcm = append(w.s.pcm, p...)
	return len(p), nil
}
func (w fakeWriter) Close() error { return nil }

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// ---- a sender ----

func startServer(t *testing.T, sink streamer.Sink, tune func(*Server)) *Server {
	t.Helper()
	s := New(streamer.Config{Name: "odx", Host: "127.0.0.1", Sink: sink, Logf: t.Logf, DataDir: t.TempDir()})
	s.noMDNS = true
	s.fallbackLatency = 0
	if tune != nil {
		tune(s)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run returned %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Run did not return after its context was cancelled")
		}
	})
	waitFor(t, "the server to listen", func() bool { return s.listenAddr() != nil })
	return s
}

type rtspClient struct {
	t      *testing.T
	conn   net.Conn
	br     *bufio.Reader
	cseq   int
	always map[string]string // headers on every request
}

func dialRTSP(t *testing.T, s *Server) *rtspClient {
	t.Helper()
	conn, err := net.Dial("tcp4", s.listenAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return &rtspClient{t: t, conn: conn, br: bufio.NewReader(conn), always: map[string]string{}}
}

type rtspReply struct {
	code   int
	header map[string]string
	body   []byte
}

func (c *rtspClient) do(method string, headers map[string]string, body []byte) rtspReply {
	c.t.Helper()
	c.cseq++
	var b strings.Builder
	fmt.Fprintf(&b, "%s rtsp://127.0.0.1/1234 RTSP/1.0\r\nCSeq: %d\r\n", method, c.cseq)
	for _, hs := range []map[string]string{c.always, headers} {
		for k, v := range hs {
			fmt.Fprintf(&b, "%s: %s\r\n", k, v)
		}
	}
	if len(body) > 0 {
		fmt.Fprintf(&b, "Content-Length: %d\r\n", len(body))
	}
	b.WriteString("\r\n")
	c.conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.conn.Write(append([]byte(b.String()), body...)); err != nil {
		c.t.Fatalf("%s: %v", method, err)
	}
	line, err := c.br.ReadString('\n')
	if err != nil {
		c.t.Fatalf("%s: reading the reply: %v", method, err)
	}
	f := strings.Fields(line)
	if len(f) < 2 || f[0] != "RTSP/1.0" {
		c.t.Fatalf("%s: status line %q", method, line)
	}
	r := rtspReply{header: map[string]string{}}
	r.code, _ = strconv.Atoi(f[1])
	for {
		line, err := c.br.ReadString('\n')
		if err != nil {
			c.t.Fatal(err)
		}
		if line = strings.TrimRight(line, "\r\n"); line == "" {
			break
		}
		k, v, _ := strings.Cut(line, ":")
		r.header[strings.ToLower(k)] = strings.TrimSpace(v)
	}
	if n, _ := strconv.Atoi(r.header["content-length"]); n > 0 {
		r.body = make([]byte, n)
		if _, err := io.ReadFull(c.br, r.body); err != nil {
			c.t.Fatal(err)
		}
	}
	if r.header["cseq"] != strconv.Itoa(c.cseq) {
		c.t.Fatalf("%s: CSeq %q, want %d", method, r.header["cseq"], c.cseq)
	}
	return r
}

func (c *rtspClient) ok(method string, headers map[string]string, body []byte) rtspReply {
	c.t.Helper()
	r := c.do(method, headers, body)
	if r.code != 200 {
		c.t.Fatalf("%s: status %d", method, r.code)
	}
	return r
}

// closedByServer reports whether the server ends the connection (it sends nothing unasked).
func (c *rtspClient) closedByServer() bool {
	c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err := c.br.ReadByte()
	return err == io.EOF || (err != nil && !strings.Contains(err.Error(), "timeout"))
}

// sender is a RAOP sender past its handshake: it can send audio, and has the control and timing sockets the
// receiver talks back to.
type sender struct {
	*rtspClient
	audio           *net.UDPConn // to the receiver's audio port
	control, timing *net.UDPConn
	toControl       *net.UDPAddr // the receiver's control port
	key, iv         []byte
	seq             uint16
	ts              uint32
}

func listenLoopbackUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// connect performs ANNOUNCE and SETUP as an iOS sender does. sdp "" announces encrypted ALAC.
func connect(t *testing.T, s *Server, headers map[string]string, sdp string) *sender {
	t.Helper()
	sn := &sender{rtspClient: dialRTSP(t, s), seq: 7000, ts: 100000}
	for k, v := range headers {
		sn.always[k] = v
	}
	if sdp == "" {
		sn.key, sn.iv = make([]byte, 16), make([]byte, 16)
		rand.Read(sn.key)
		rand.Read(sn.iv)
		sdp = testSDP(t, sn.key, sn.iv)
	}
	sn.ok("ANNOUNCE", map[string]string{"Content-Type": "application/sdp"}, []byte(sdp))
	sn.control, sn.timing = listenLoopbackUDP(t), listenLoopbackUDP(t)
	r := sn.ok("SETUP", map[string]string{"Transport": fmt.Sprintf("RTP/AVP/UDP;unicast;interleaved=0-1;mode=record;control_port=%d;timing_port=%d",
		sn.control.LocalAddr().(*net.UDPAddr).Port, sn.timing.LocalAddr().(*net.UDPAddr).Port)}, nil)
	tr := r.header["transport"]
	port := func(name string) int {
		v, _ := param(tr, name)
		n, err := strconv.Atoi(v)
		if err != nil || n == 0 {
			t.Fatalf("SETUP reply has no %s: %q", name, tr)
		}
		return n
	}
	if r.header["session"] == "" || !strings.Contains(tr, "RTP/AVP/UDP") || !strings.Contains(tr, "mode=record") {
		t.Fatalf("SETUP reply %v", r.header)
	}
	var err error
	if sn.audio, err = net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port("server_port")}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sn.audio.Close() })
	sn.toControl = &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port("control_port")}
	port("timing_port")
	return sn
}

func (sn *sender) record() {
	sn.t.Helper()
	r := sn.ok("RECORD", map[string]string{"Range": "npt=0-", "RTP-Info": fmt.Sprintf("seq=%d;rtptime=%d", sn.seq, sn.ts)}, nil)
	if r.header["audio-latency"] == "" {
		sn.t.Fatalf("RECORD reply has no Audio-Latency: %v", r.header)
	}
}

// play is connect and RECORD.
func play(t *testing.T, s *Server, headers map[string]string) *sender {
	t.Helper()
	sn := connect(t, s, headers, "")
	sn.record()
	return sn
}

// rtp builds one audio packet as the sender puts it on the wire: AES-CBC over the whole blocks, the tail in clear.
func (sn *sender) rtp(seq uint16, ts uint32, payload []byte) []byte {
	b := make([]byte, 12, 12+len(payload))
	b[0], b[1] = 0x80, 0x60
	binary.BigEndian.PutUint16(b[2:], seq)
	binary.BigEndian.PutUint32(b[4:], ts)
	binary.BigEndian.PutUint32(b[8:], 0xdecafbad)
	b = append(b, payload...)
	if sn.key != nil {
		block, _ := aes.NewCipher(sn.key)
		n := len(payload) &^ 15
		cipher.NewCBCEncrypter(block, sn.iv).CryptBlocks(b[12:12+n], b[12:12+n])
	}
	return b
}

// next builds the next packet in sequence without sending it.
func (sn *sender) next(payload []byte) []byte {
	b := sn.rtp(sn.seq, sn.ts, payload)
	sn.seq++
	sn.ts += 352
	return b
}

func (sn *sender) send(packets ...[]byte) {
	sn.t.Helper()
	for _, p := range packets {
		if _, err := sn.audio.Write(p); err != nil {
			sn.t.Fatal(err)
		}
	}
}

// sync sends a sync packet on the control channel: the frame rtpNow is the one to be heard as it arrives.
func (sn *sender) sync(rtpNow uint32) {
	b := make([]byte, 20)
	b[0], b[1] = 0x90, 0xd4
	binary.BigEndian.PutUint32(b[4:], rtpNow)
	binary.BigEndian.PutUint32(b[16:], rtpNow+88200)
	if _, err := sn.control.WriteToUDP(b, sn.toControl); err != nil {
		sn.t.Fatal(err)
	}
}

func s32(pcm []int16) []byte {
	out := make([]byte, 0, 4*len(pcm))
	for _, s := range pcm {
		out = binary.LittleEndian.AppendUint32(out, uint32(int32(s)<<16))
	}
	return out
}

// wantPCM waits for the session to have been written exactly want.
func wantPCM(t *testing.T, s *fakeSession, want []byte) {
	t.Helper()
	waitFor(t, fmt.Sprintf("%d bytes of PCM", len(want)), func() bool { return len(s.snap().pcm) >= len(want) })
	time.Sleep(20 * time.Millisecond) // nothing more may follow
	got := s.snap().pcm
	if len(got) != len(want) {
		t.Fatalf("%d bytes of PCM written, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("PCM differs at byte %d (frame %d)", i, i/8)
		}
	}
}

// fixtures as RAOP packets (352 frames, no frame count) and the PCM they hold
func raopFixtures(t *testing.T, names ...string) (payloads [][]byte, pcm []byte) {
	t.Helper()
	for _, n := range names {
		f := loadFixture(t, n)
		payloads = append(payloads, stripSize(t, f.packets[0]))
		pcm = append(pcm, s32(f.pcm)...)
	}
	return payloads, pcm
}

var silence352 = make([]byte, 352*8)

// ---- the tests ----

func TestHandshakeAndEncryptedALACPlaysBitExact(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, nil)
	c := dialRTSP(t, s)

	// the sender checks it talks to "an AirPort Express"
	chal := make([]byte, 16)
	rand.Read(chal)
	r := c.ok("OPTIONS", map[string]string{"Apple-Challenge": base64.RawStdEncoding.EncodeToString(chal)}, nil)
	for _, m := range []string{"ANNOUNCE", "SETUP", "RECORD", "FLUSH", "TEARDOWN", "OPTIONS", "GET_PARAMETER", "SET_PARAMETER"} {
		if !strings.Contains(r.header["public"], m) {
			t.Errorf("OPTIONS does not offer %s: %q", m, r.header["public"])
		}
	}
	sig, err := base64.RawStdEncoding.DecodeString(r.header["apple-response"])
	if err != nil {
		t.Fatal(err)
	}
	mac := s.hardwareAddr()
	msg := append(append(append([]byte{}, chal...), 127, 0, 0, 1), mac[:]...)
	msg = append(msg, make([]byte, 32-len(msg))...)
	if err := rsa.VerifyPKCS1v15(&airportKey().PublicKey, 0, msg, sig); err != nil {
		t.Fatalf("Apple-Response does not verify: %v", err)
	}
	if sink.count() != 0 {
		t.Fatal("a session was opened before anything played")
	}

	sn := play(t, s, map[string]string{"X-Apple-Client-Name": "Alex's iPhone", "User-Agent": "AirPlay/380.20.1"})
	sess := sink.session(t, 0)
	if sess.source != "airplay" || sess.controller != "Alex's iPhone" {
		t.Fatalf("session opened as %q by %q", sess.source, sess.controller)
	}
	if st := s.Status(); st.State != "playing" || !strings.Contains(st.Detail, "Alex's iPhone") {
		t.Errorf("status while playing: %+v", st)
	}

	payloads, want := raopFixtures(t, "ffmpeg-music", "ffmpeg-music2", "ffmpeg-quiet", "ffmpeg-noise", "ffmpeg-silence")
	verb := make([]int16, 704)
	for i := range verb {
		verb[i] = int16(i*91 - 30000)
	}
	payloads, want = append(payloads, verbatimALAC(verb)), append(want, s32(verb)...)
	for _, p := range payloads {
		sn.send(sn.next(p))
	}
	wantPCM(t, sess, want)
	got := sess.snap()
	if len(got.formats) != 1 || got.formats[0] != (streamer.Format{Rate: 44100, Channels: 2, Bits: 16}) {
		t.Fatalf("Begin formats %+v", got.formats)
	}

	if r := sn.ok("TEARDOWN", nil, nil); r.header["connection"] != "close" {
		t.Errorf("TEARDOWN reply %v", r.header)
	}
	waitFor(t, "the session to close", func() bool { return sess.snap().closed })
	waitFor(t, "the status to return to ready", func() bool { return s.Status().State == "ready" })
}

func TestUnencryptedALACAndPCM(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, nil)
	payloads, want := raopFixtures(t, "ffmpeg-music")

	sn := connect(t, s, nil, testSDP(t, nil, nil))
	sn.record()
	sn.send(sn.next(payloads[0]))
	wantPCM(t, sink.session(t, 0), want)

	// AirPlay's uncompressed mode: big-endian 16-bit
	f := loadFixture(t, "ffmpeg-music")
	raw := make([]byte, 0, 2*len(f.pcm))
	for _, v := range f.pcm {
		raw = binary.BigEndian.AppendUint16(raw, uint16(v))
	}
	sn2 := connect(t, s, nil, "v=0\r\nm=audio 0 RTP/AVP 96\r\na=rtpmap:96 L16/44100/2\r\n")
	sn2.record()
	sn2.send(sn2.next(raw))
	wantPCM(t, sink.session(t, 1), want)
}

func TestReorderedPacketsPlayInOrder(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, nil)
	sn := play(t, s, nil)
	payloads, want := raopFixtures(t, "ffmpeg-music", "ffmpeg-music2", "ffmpeg-quiet", "ffmpeg-noise")
	var p [][]byte
	for _, pl := range payloads {
		p = append(p, sn.next(pl))
	}
	sn.send(p[0], p[2], p[3], p[1])
	wantPCM(t, sink.session(t, 0), want)
}

// readControl reads the receiver's next packet on the sender's control port.
func (sn *sender) readControl() []byte {
	sn.t.Helper()
	buf := make([]byte, 2048)
	sn.control.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, _, err := sn.control.ReadFromUDP(buf)
	if err != nil {
		sn.t.Fatal("nothing on the control port:", err)
	}
	return buf[:n]
}

func TestAMissingPacketIsAskedForAndTheRetransmitPlayed(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, nil)
	sn := play(t, s, nil)
	payloads, want := raopFixtures(t, "ffmpeg-music", "ffmpeg-music2", "ffmpeg-quiet")
	first := sn.seq
	p0, p1, p2 := sn.next(payloads[0]), sn.next(payloads[1]), sn.next(payloads[2])
	sn.send(p0, p2)
	req := sn.readControl()
	if len(req) != 8 || req[0] != 0x80 || req[1] != 0xd5 || binary.BigEndian.Uint16(req[4:]) != first+1 || binary.BigEndian.Uint16(req[6:]) != 1 {
		t.Fatalf("resend request % x, want one for packet %d", req, first+1)
	}
	// the retransmit comes back on the control channel, wrapped
	if _, err := sn.control.WriteToUDP(append([]byte{0x80, 0xd6, 0, 1}, p1...), sn.toControl); err != nil {
		t.Fatal(err)
	}
	wantPCM(t, sink.session(t, 0), want)
}

func TestALostPacketBecomesSilence(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, nil)
	sn := play(t, s, nil)
	payloads, pcm := raopFixtures(t, "ffmpeg-music", "ffmpeg-music2", "ffmpeg-quiet")
	p0, _, p2 := sn.next(payloads[0]), sn.next(payloads[1]), sn.next(payloads[2])
	sn.send(p0, p2)
	want := append(append(append([]byte{}, pcm[:352*8]...), silence352...), pcm[2*352*8:]...)
	wantPCM(t, sink.session(t, 0), want)
}

// … and so do the three packets after it (stream.go, quarantine): audio is heard again from the fourth.
func TestADamagedPacketBecomesSilence(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, nil)
	sn := play(t, s, nil)
	payloads, pcm := raopFixtures(t, "ffmpeg-music", "ffmpeg-music2")
	sn.send(sn.next(payloads[0]), sn.next([]byte{0xff, 0xff, 0xff, 0xff}))
	for range quarantine {
		sn.send(sn.next(payloads[0]))
	}
	sn.send(sn.next(payloads[1]))
	want := append([]byte{}, pcm[:352*8]...)
	for range 1 + quarantine {
		want = append(want, silence352...)
	}
	wantPCM(t, sink.session(t, 0), append(want, pcm[352*8:]...))
}

func TestPacketsFromAnotherAddressOrOfAnotherKindAreIgnored(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, nil)
	sn := play(t, s, nil)
	payloads, want := raopFixtures(t, "ffmpeg-music")
	junk := sn.rtp(sn.seq, sn.ts, payloads[0])
	junk[1] = 0x61 // not an audio packet
	sn.send(junk, []byte{0x80}, sn.next(payloads[0]))
	wantPCM(t, sink.session(t, 0), want)
}

func TestVolumeMetadataArtworkAndProgress(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, nil)
	sn := connect(t, s, nil, "")
	text := map[string]string{"Content-Type": "text/parameters"}
	// iOS sets the volume before it starts
	sn.ok("SET_PARAMETER", text, []byte("volume: -15.000000\r\n"))
	if r := sn.ok("GET_PARAMETER", text, []byte("volume\r\n")); !strings.HasPrefix(string(r.body), "volume: -15.0") {
		t.Errorf("GET_PARAMETER volume: %q", r.body)
	}
	sn.record()
	sess := sink.session(t, 0)
	waitFor(t, "the first volume", func() bool { return len(sess.snap().volumes) == 1 })
	sn.ok("SET_PARAMETER", text, []byte("volume: -144.000000\r\n"))
	sn.ok("SET_PARAMETER", text, []byte("volume: 0.000000\r\n"))
	sn.ok("SET_PARAMETER", text, []byte("volume: 12\r\n")) // no sender does; nothing may amplify
	if v := sess.snap().volumes; len(v) != 4 || v[0] != 0.5 || v[1] != 0 || v[2] != 1 || v[3] != 1 {
		t.Fatalf("volumes %v", v)
	}
	if r := sn.do("SET_PARAMETER", text, []byte("volume: loud\r\n")); r.code != 400 {
		t.Errorf("a malformed volume: status %d", r.code)
	}

	inner := bytes.Join([][]byte{dmapItem("minm", "So What"), dmapItem("asar", "Miles Davis"), dmapItem("asal", "Kind of Blue")}, nil)
	sn.ok("SET_PARAMETER", map[string]string{"Content-Type": "application/x-dmap-tagged", "RTP-Info": "rtptime=100000"}, dmapItem("mlit", string(inner)))
	jpeg := []byte{0xff, 0xd8, 0xff, 0xe0, 1, 2, 3}
	sn.ok("SET_PARAMETER", map[string]string{"Content-Type": "image/jpeg"}, jpeg)
	// 10 s into a 200 s track
	sn.ok("SET_PARAMETER", text, []byte(fmt.Sprintf("progress: %d/%d/%d\r\n", sn.ts-441000, sn.ts, sn.ts-441000+200*44100)))
	wantMeta := streamer.Meta{Title: "So What", Artist: "Miles Davis", Album: "Kind of Blue",
		ArtURL: "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpeg), Duration: 200 * time.Second}
	got := sess.snap()
	if n := len(got.metas); n != 3 || got.metas[n-1] != wantMeta {
		t.Fatalf("metadata %+v", got.metas)
	}

	// the track starts with what is known, at the position the sender gave
	payloads, want := raopFixtures(t, "ffmpeg-music")
	sn.send(sn.next(payloads[0]))
	wantPCM(t, sess, want)
	got = sess.snap()
	if len(got.begins) != 1 || got.begins[0] != wantMeta {
		t.Fatalf("Begin metadata %+v", got.begins)
	}
	if len(got.positions) != 1 || got.positions[0] != 10*time.Second {
		t.Fatalf("positions %v, want 10 s", got.positions)
	}

	// artwork withdrawn
	sn.ok("SET_PARAMETER", map[string]string{"Content-Type": "image/none"}, nil)
	if m := sess.snap().metas; m[len(m)-1].ArtURL != "" || m[len(m)-1].Title != "So What" {
		t.Fatalf("after image/none: %+v", m[len(m)-1])
	}
	// a progress report while playing moves the position: the next frame is 352 frames past the 10 s mark
	sn.ok("SET_PARAMETER", text, []byte(fmt.Sprintf("progress: %d/%d/%d\r\n", sn.ts-352-441000, sn.ts, sn.ts+44100)))
	p := sess.snap().positions
	if want := 10*time.Second + time.Duration(352)*time.Second/44100; len(p) != 2 || p[1] != want {
		t.Fatalf("positions %v, want the last %v", p, want)
	}
}

func TestANewTrackBeginsWhereItsProgressSaysItStarts(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, nil)
	sn := play(t, s, nil)
	sess := sink.session(t, 0)
	payloads, want := raopFixtures(t, "ffmpeg-music", "ffmpeg-music2", "ffmpeg-quiet")
	sn.send(sn.next(payloads[0]))
	wantPCM(t, sess, want[:352*8])
	// the next track starts one packet from now
	sn.ok("SET_PARAMETER", map[string]string{"Content-Type": "application/x-dmap-tagged"}, dmapItem("minm", "Next"))
	sn.ok("SET_PARAMETER", map[string]string{"Content-Type": "text/parameters"}, []byte(fmt.Sprintf("progress: %d/%d/%d\r\n", sn.ts+352, sn.ts, sn.ts+352+44100)))
	sn.send(sn.next(payloads[1]))
	wantPCM(t, sess, want[:2*352*8])
	if n := len(sess.snap().begins); n != 1 {
		t.Fatalf("%d Begins before the new track's first frame", n)
	}
	sn.send(sn.next(payloads[2]))
	wantPCM(t, sess, want)
	got := sess.snap()
	if len(got.begins) != 2 || got.begins[1].Title != "Next" || got.begins[1].Duration != time.Second {
		t.Fatalf("Begins %+v", got.begins)
	}
	if got.flushes != 0 {
		t.Fatal("a gapless track change flushed")
	}
}

func TestFlushDropsWhatIsBufferedAndStartsAfresh(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, nil)
	sn := play(t, s, nil)
	sess := sink.session(t, 0)
	payloads, want := raopFixtures(t, "ffmpeg-music", "ffmpeg-music2")
	sn.send(sn.next(payloads[0]))
	wantPCM(t, sess, want[:352*8])

	straggler := sn.next(payloads[0])
	sn.ts += 441000 // a seek
	sn.ok("FLUSH", map[string]string{"RTP-Info": fmt.Sprintf("seq=%d;rtptime=%d", sn.seq, sn.ts)}, nil)
	if got := sess.snap(); got.flushes == 0 {
		t.Fatal("FLUSH did not flush the session")
	}
	sn.send(straggler, sn.next(payloads[1])) // the first was sent before the flush: not played
	wantPCM(t, sess, want)
	if got := sess.snap(); len(got.begins) != 2 {
		t.Fatalf("%d Begins, want a new track after the flush", len(got.begins))
	}
}

func TestSyncPacketsSetWhenAudioStarts(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, func(s *Server) { s.fallbackLatency = 3 * time.Second })
	sn := play(t, s, nil)
	sess := sink.session(t, 0)
	payloads, want := raopFixtures(t, "ffmpeg-music")
	// the first frame is due 0.3 s from now: 13230 frames after the one playing as the sync packet arrives
	sn.sync(sn.ts - 13230)
	time.Sleep(20 * time.Millisecond)
	sent := time.Now()
	sn.send(sn.next(payloads[0]))
	wantPCM(t, sess, want)
	if d := sess.snap().firstPCM.Sub(sent); d < 200*time.Millisecond || d > 1500*time.Millisecond {
		t.Fatalf("audio started %v after it was sent, want about 0.3 s", d)
	}
}

func TestWithoutSyncAudioStartsAfterTheSendersLatency(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, func(s *Server) { s.fallbackLatency = 300 * time.Millisecond })
	sn := play(t, s, nil)
	payloads, want := raopFixtures(t, "ffmpeg-music")
	sent := time.Now()
	sn.send(sn.next(payloads[0]))
	wantPCM(t, sink.session(t, 0), want)
	if d := sink.session(t, 0).snap().firstPCM.Sub(sent); d < 250*time.Millisecond || d > 1500*time.Millisecond {
		t.Fatalf("audio started %v after it was sent, want about 0.3 s", d)
	}
}

func TestTimingRequestsGoToTheSender(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, nil)
	sn := play(t, s, nil)
	buf := make([]byte, 64)
	sn.timing.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, from, err := sn.timing.ReadFromUDP(buf)
	if err != nil {
		t.Fatal("no timing request:", err)
	}
	if n != 32 || buf[0] != 0x80 || buf[1] != 0xd2 {
		t.Fatalf("timing request % x", buf[:n])
	}
	// answer as a sender whose clock reads an hour ahead; the receiver must keep playing sensibly
	reply := make([]byte, 32)
	reply[0], reply[1] = 0x80, 0xd3
	copy(reply[8:16], buf[24:32])
	theirs := binary.BigEndian.Uint64(buf[24:32]) + 3600<<32
	binary.BigEndian.PutUint64(reply[16:], theirs)
	binary.BigEndian.PutUint64(reply[24:], theirs)
	sn.timing.WriteToUDP(reply, from)
	sn.timing.WriteToUDP([]byte{0x80, 0xd3, 0}, from) // and a runt
	time.Sleep(20 * time.Millisecond)
	payloads, want := raopFixtures(t, "ffmpeg-music")
	sn.send(sn.next(payloads[0]))
	wantPCM(t, sink.session(t, 0), want)
}

func TestTheNewestSenderWinsAndTheOldOneIsToldByClosingItsConnection(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, nil)
	a := play(t, s, map[string]string{"X-Apple-Client-Name": "A"})
	first := sink.session(t, 0)
	b := play(t, s, map[string]string{"X-Apple-Client-Name": "B"})
	second := sink.session(t, 1)
	if !a.closedByServer() {
		t.Fatal("the first sender's connection stayed open")
	}
	waitFor(t, "the first session to close", func() bool { return first.snap().closed })
	payloads, want := raopFixtures(t, "ffmpeg-music")
	b.send(b.next(payloads[0]))
	wantPCM(t, second, want)
	if second.controller != "B" || s.Status().State != "playing" {
		t.Fatalf("second session by %q, status %+v", second.controller, s.Status())
	}
}

func TestAnotherSourceTakingTheHubEndsTheSendersConnection(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, nil)
	sn := play(t, s, nil)
	sess := sink.session(t, 0)
	sess.preempt()
	if !sn.closedByServer() {
		t.Fatal("the sender's connection stayed open after another source took over")
	}
	waitFor(t, "the status to return to ready", func() bool { return s.Status().State == "ready" })
	if got := sess.snap(); got.flushes != 0 {
		t.Error("flushed a session that was no longer ours")
	}
}

func TestTheSenderGoingAwayEndsTheSession(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, nil)
	sn := play(t, s, nil)
	sess := sink.session(t, 0)
	sn.conn.Close()
	waitFor(t, "the session to close", func() bool { g := sess.snap(); return g.closed && g.flushes > 0 })
}

func TestDACPControlsWhenTheSenderOffersARemote(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path+" "+r.Header.Get("Active-Remote"))
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/previtem") {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer remote.Close()
	_, portStr, _ := net.SplitHostPort(remote.Listener.Addr().String())
	port, _ := strconv.Atoi(portStr)
	var asked []string
	sink := &fakeSink{}
	s := startServer(t, sink, func(s *Server) {
		s.dacpPort = func(_ context.Context, _ net.IP, id string) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			asked = append(asked, id)
			return port, nil
		}
	})
	play(t, s, map[string]string{"DACP-ID": "1A2B3C4D5E6F7788", "Active-Remote": "1986535575"})
	c := sink.session(t, 0).controls
	if c.Play == nil || c.Pause == nil || c.Next == nil || c.Prev == nil {
		t.Fatalf("controls missing: %+v", c)
	}
	if c.Seek != nil {
		t.Error("AirPlay cannot seek from the receiver, yet Seek is offered")
	}
	for _, f := range []func() error{c.Play, c.Pause, c.Next} {
		if err := f(); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Prev(); err == nil {
		t.Error("a refused command reported success")
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"GET /ctrl-int/1/play 1986535575", "GET /ctrl-int/1/pause 1986535575", "GET /ctrl-int/1/nextitem 1986535575", "GET /ctrl-int/1/previtem 1986535575"}
	if strings.Join(calls, "|") != strings.Join(want, "|") {
		t.Fatalf("remote got %v", calls)
	}
	if len(asked) != 1 || asked[0] != "1A2B3C4D5E6F7788" {
		t.Fatalf("looked the remote up %v, want once", asked)
	}
}

func TestNoControlsWithoutARemote(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, nil)
	play(t, s, map[string]string{"User-Agent": "iTunes/12.9 (Macintosh; OS X 10.14)"})
	sess := sink.session(t, 0)
	if c := sess.controls; c.Play != nil || c.Pause != nil || c.Next != nil || c.Prev != nil || c.Stop != nil || c.Seek != nil {
		t.Fatalf("controls offered without a remote: %+v", c)
	}
	if sess.controller != "iTunes" {
		t.Errorf("controller %q", sess.controller)
	}
	// an id that is not one is not looked up either
	play(t, s, map[string]string{"DACP-ID": "../../x", "Active-Remote": "1"})
	if c := sink.session(t, 1).controls; c.Play != nil {
		t.Fatal("controls offered for a malformed DACP-ID")
	}
}

func TestRequestsOutOfOrderAndUnknownAreRefused(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, nil)
	c := dialRTSP(t, s)
	if r := c.do("SETUP", map[string]string{"Transport": "RTP/AVP/UDP;unicast;mode=record"}, nil); r.code != 455 {
		t.Errorf("SETUP before ANNOUNCE: %d", r.code)
	}
	if r := c.do("RECORD", nil, nil); r.code != 455 {
		t.Errorf("RECORD before SETUP: %d", r.code)
	}
	if r := c.do("ANNOUNCE", nil, []byte("m=audio 0 RTP/AVP 96\r\na=rtpmap:96 mpeg4-generic/44100/2\r\n")); r.code != 415 {
		t.Errorf("AAC announced: %d", r.code)
	}
	if r := c.do("POST", nil, []byte("x")); r.code != 501 {
		t.Errorf("POST: %d", r.code)
	}
	if r := c.do("OPTIONS", map[string]string{"Apple-Challenge": "!!"}, nil); r.code != 400 {
		t.Errorf("malformed challenge: %d", r.code)
	}
	c.ok("FLUSH", nil, nil)    // nothing to flush: harmless
	c.ok("TEARDOWN", nil, nil) // nothing to tear down
	c.ok("ANNOUNCE", nil, []byte(testSDP(t, nil, nil)))
	if r := c.do("SETUP", map[string]string{"Transport": "RTP/AVP/TCP;unicast;interleaved=0-1;mode=record"}, nil); r.code != 461 {
		t.Errorf("TCP transport: %d", r.code)
	}
	if sink.count() != 0 {
		t.Fatal("a session was opened")
	}
	// garbage ends the connection
	c.conn.Write([]byte("\x00\x01garbage\r\n\r\n"))
	if !c.closedByServer() {
		t.Error("the connection survived garbage")
	}
}

func TestRecordIsRefusedWhenTheHubWillNotOpen(t *testing.T) {
	sink := &fakeSink{err: fmt.Errorf("no output selected")}
	s := startServer(t, sink, nil)
	sn := connect(t, s, nil, "")
	if r := sn.do("RECORD", nil, nil); r.code != 453 {
		t.Fatalf("RECORD: %d", r.code)
	}
}

func TestTheHardwareAddressIsStableAndTheServerRestarts(t *testing.T) {
	dir := t.TempDir()
	var macs [][6]byte
	s := New(streamer.Config{Name: "odx", Host: "127.0.0.1", Sink: &fakeSink{}, DataDir: dir})
	s.noMDNS = true
	if s.ID() != "airplay" || s.Name() != "AirPlay" {
		t.Fatalf("front end %q %q", s.ID(), s.Name())
	}
	if st := s.Status(); st.State != "starting" {
		t.Fatalf("status before Run: %+v", st)
	}
	for i := 0; i < 2; i++ { // the gateway may switch a front end off and on again
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- s.Run(ctx) }()
		waitFor(t, "the server to listen", func() bool { return s.listenAddr() != nil })
		if st := s.Status(); st.State != "ready" || !strings.Contains(st.Detail, "odx") {
			t.Fatalf("status %+v", st)
		}
		mac := s.hardwareAddr()
		if mac[0]&1 != 0 || mac[0]&2 == 0 {
			t.Fatalf("hardware address % x is not a locally administered unicast one", mac)
		}
		macs = append(macs, mac)
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if s.listenAddr() != nil {
			t.Fatal("still listening after Run returned")
		}
	}
	if macs[0] != macs[1] {
		t.Fatalf("hardware address changed: % x then % x", macs[0], macs[1])
	}
	// without a directory to keep it in, it follows from the name and address
	a, b := New(streamer.Config{Name: "x", Host: "127.0.0.1"}), New(streamer.Config{Name: "x", Host: "127.0.0.1"})
	ma, _ := a.loadMAC()
	mb, _ := b.loadMAC()
	if ma != mb || ma == macs[0] {
		t.Fatalf("derived addresses % x % x", ma, mb)
	}
}

func TestRunFailsWithoutAnIPv4Address(t *testing.T) {
	s := New(streamer.Config{Name: "x", Host: "not-an-address", Sink: &fakeSink{}})
	if err := s.Run(context.Background()); err == nil {
		t.Fatal("Run succeeded")
	}
	if st := s.Status(); st.State != "error" || st.Detail == "" {
		t.Fatalf("status %+v", st)
	}
}

func TestTXTRecordDescribesAnAirPlay1Receiver(t *testing.T) {
	txt := raopTXT()
	for _, want := range []string{"txtvers=1", "ch=2", "cn=0,1", "et=0,1", "sr=44100", "ss=16", "tp=UDP", "pw=false", "md=0,1,2"} {
		found := false
		for _, e := range txt {
			found = found || e == want
		}
		if !found {
			t.Errorf("TXT lacks %s: %v", want, txt)
		}
	}
	for _, key := range []string{"vn=", "vs=", "am="} {
		found := false
		for _, e := range txt {
			found = found || strings.HasPrefix(e, key)
		}
		if !found {
			t.Errorf("TXT lacks %s", key)
		}
	}
}

// TestAdvertisesOverMDNS runs the whole front end with its responder on the loopback interface and a port of its
// own: the service announced must lead to the RTSP port. Skipped where multicast is not allowed.
func TestAdvertisesOverMDNS(t *testing.T) {
	lo := net.IPv4(127, 0, 0, 1)
	probe := listenLoopbackUDP(t)
	port := probe.LocalAddr().(*net.UDPAddr).Port
	probe.Close()
	listener, err := openMDNS(lo, port)
	if err != nil {
		t.Skip("multicast is not available here:", err)
	}
	defer listener.Close()
	if _, err := listener.WriteToUDP([]byte{0}, &net.UDPAddr{IP: mdnsGroup, Port: port}); err != nil {
		t.Skip("multicast send is not allowed here:", err)
	}
	s := startServer(t, &fakeSink{}, func(s *Server) { s.noMDNS, s.mdnsPort = false, port })
	buf := make([]byte, 9000)
	for end := time.Now().Add(3 * time.Second); ; {
		listener.SetReadDeadline(end)
		n, _, err := listener.ReadFromUDP(buf)
		if err != nil {
			t.Skip("multicast does not loop back here:", err)
		}
		m, err := parseDNS(buf[:n])
		if err != nil || !m.response {
			continue
		}
		mac := s.hardwareAddr()
		var srv, ptr bool
		for _, r := range m.answers {
			switch r.typ {
			case typePTR:
				ptr = ptr || (r.name.equal(raopPTR) && r.ptr[0] == fmt.Sprintf("%X@odx", mac[:]))
			case typeSRV:
				srv = int(r.srvPort) == s.listenAddr().Port
			}
		}
		if !srv || !ptr {
			t.Fatalf("announcement %+v", m.answers)
		}
		return
	}
}
