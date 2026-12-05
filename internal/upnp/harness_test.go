package upnp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fim/odx/internal/streamer"
)

// ---- a fake hub ----

type fakeSink struct {
	mu       sync.Mutex
	sessions []*fakeSession
	openErr  error
	budget   int64 // what a new session's writers may take before blocking; -1 is no limit
	hold     bool  // a new session's output stays on a track across a gapless join until release
	plain    bool  // a new session's writers are no streamer.Track: a hub that counts per session only
}

func newFakeSink() *fakeSink { return &fakeSink{budget: -1} }

func (s *fakeSink) Open(source, controller string, c streamer.Controls) (streamer.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.openErr != nil {
		return nil, s.openErr
	}
	fs := &fakeSession{source: source, controller: controller, controls: c, budget: s.budget, hold: s.hold, plain: s.plain, done: make(chan struct{})}
	fs.cond = sync.NewCond(&fs.mu)
	s.sessions = append(s.sessions, fs)
	return fs, nil
}

func (s *fakeSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

// last is the newest session, nil before the first Open.
func (s *fakeSink) last() *fakeSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.sessions) == 0 {
		return nil
	}
	return s.sessions[len(s.sessions)-1]
}

type fakeSession struct {
	source, controller string
	controls           streamer.Controls

	mu        sync.Mutex
	cond      *sync.Cond
	begins    []*fakeWriter
	metas     []streamer.Meta
	volumes   []float64
	positions []time.Duration
	paused    bool
	flushes   int
	closed    bool
	budget    int64
	buffered  time.Duration
	done      chan struct{}
	over      bool // preempted
	hold      bool // the output does not move on to a track joined without a gap until release
	plain     bool
}

// fakeWriter is a track on the fake hub. Like the hub's it is a streamer.Track: it counts its own frames, none until
// the output has reached it. The hub holds a couple of seconds of audio, so a track begun without a gap after
// another is written to while the output, and with it Session.Played, is still on the one before.
type fakeWriter struct {
	s       *fakeSession
	format  streamer.Format
	meta    streamer.Meta
	data    []byte // guarded by s.mu
	ended   bool   // by Close or by the next Begin
	closed  bool   // by Close
	reached bool   // the output is on this track, or has been
}

var _ streamer.Track = (*fakeWriter)(nil)

func (w *fakeWriter) Played() (int64, time.Time) {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	return w.playedLocked(), time.Now()
}

func (w *fakeWriter) playedLocked() int64 {
	if !w.reached {
		return 0
	}
	return int64(len(w.data) / w.format.FrameBytes())
}

// release lets the output move on to the tracks joined since: what the hub held of the ones before has played.
func (s *fakeSession) release() {
	s.locked(func() {
		s.hold = false
		for _, w := range s.begins {
			w.reached = true
		}
	})
}

func (s *fakeSession) Begin(f streamer.Format, m streamer.Meta) (io.WriteCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.over {
		return nil, streamer.ErrPreempted
	}
	if !f.Valid() {
		return nil, fmt.Errorf("fake hub: format %+v", f)
	}
	w := &fakeWriter{s: s, format: f, meta: m, reached: true}
	if n := len(s.begins); n > 0 {
		s.begins[n-1].ended = true
		w.reached = s.begins[n-1].closed // a join without a gap: the output is still on the track before
	}
	s.begins = append(s.begins, w)
	s.cond.Broadcast()
	if s.plain {
		return struct{ io.WriteCloser }{w}, nil
	}
	return w, nil
}

func (w *fakeWriter) Write(p []byte) (int, error) {
	s := w.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(p)%w.format.FrameBytes() != 0 {
		return 0, fmt.Errorf("fake hub: a write of %d bytes is not whole frames", len(p))
	}
	flushes := s.flushes
	n := 0
	for n < len(p) {
		switch {
		case s.over:
			return n, streamer.ErrPreempted
		case w.ended || s.closed:
			return n, io.ErrClosedPipe
		case s.flushes != flushes:
			return len(p), nil // what waited was dropped with the buffer
		case s.paused || s.budget == 0:
			s.cond.Wait()
			continue
		}
		take := int64(len(p) - n)
		if s.budget > 0 && take > s.budget {
			take = s.budget
		}
		if s.budget > 0 {
			s.budget -= take
		}
		w.data = append(w.data, p[n:n+int(take)]...)
		if !s.hold {
			w.reached = true
		}
		n += int(take)
		s.cond.Broadcast()
	}
	return n, nil
}

func (w *fakeWriter) Close() error {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	w.ended, w.closed = true, true
	w.s.cond.Broadcast()
	return nil
}

func (s *fakeSession) SetMeta(m streamer.Meta) { s.locked(func() { s.metas = append(s.metas, m) }) }
func (s *fakeSession) SetPosition(p time.Duration) {
	s.locked(func() { s.positions = append(s.positions, p) })
}
func (s *fakeSession) Pause()  { s.locked(func() { s.paused = true }) }
func (s *fakeSession) Resume() { s.locked(func() { s.paused = false }) }
func (s *fakeSession) Flush()  { s.locked(func() { s.flushes++ }) }
func (s *fakeSession) Volume(level float64) {
	s.locked(func() { s.volumes = append(s.volumes, level) })
}
func (s *fakeSession) Done() <-chan struct{} { return s.done }

func (s *fakeSession) Played() (int64, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The track the output is on: the last it has reached.
	for i := len(s.begins) - 1; i >= 0; i-- {
		if w := s.begins[i]; w.reached {
			return w.playedLocked(), time.Now()
		}
	}
	return 0, time.Now()
}

func (s *fakeSession) Buffered() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buffered
}

func (s *fakeSession) Close() error {
	s.locked(func() { s.closed = true })
	return nil
}

func (s *fakeSession) locked(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
	s.cond.Broadcast()
}

// allow lets the writers take n more bytes.
func (s *fakeSession) allow(n int64) { s.locked(func() { s.budget += n }) }

// unlimited lifts the budget.
func (s *fakeSession) unlimited() { s.locked(func() { s.budget = -1 }) }

// preempt ends the session as the hub does when another source takes it.
func (s *fakeSession) preempt() {
	s.locked(func() {
		if !s.over {
			s.over = true
			close(s.done)
		}
	})
}

func (s *fakeSession) snapshot() (begins []fakeWriter, paused, closed bool, flushes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range s.begins {
		c := *w
		c.data = append([]byte(nil), w.data...)
		begins = append(begins, c)
	}
	return begins, s.paused, s.closed, s.flushes
}

func (s *fakeSession) lastVolume() (float64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.volumes) == 0 {
		return 0, false
	}
	return s.volumes[len(s.volumes)-1], true
}

func (s *fakeSession) lastMeta() (streamer.Meta, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.metas) == 0 {
		return streamer.Meta{}, false
	}
	return s.metas[len(s.metas)-1], true
}

// ---- a fake decoder ----

// fakeDecoder "decodes" the test media: a container's magic bytes, then a line " FAKE <rate> <bits> <channels>",
// then s32le PCM. With the hints "mp3" and "aac" (the codecs the renderer seeks by byte range) the stream has no
// header: any offset decodes, as an MPEG stream does, to 8 kHz 16-bit stereo, and the tag and frames a file starts
// with (fakeMP3Lead) are skipped. Like the gateway's decoder it is never to be asked to guess: an empty hint fails.
type fakeDecoder struct {
	mu    sync.Mutex
	calls []decodeCall
	err   error
}

type decodeCall struct {
	codec string
	in    streamer.Format
}

const headerless = "mp3 aac"

func (d *fakeDecoder) Decode(ctx context.Context, enc io.Reader, codec string, in streamer.Format) (streamer.Format, io.ReadCloser, error) {
	d.mu.Lock()
	d.calls = append(d.calls, decodeCall{codec, in})
	err := d.err
	d.mu.Unlock()
	if err != nil {
		return streamer.Format{}, nil, err
	}
	if codec == "" {
		return streamer.Format{}, nil, errors.New("fake decoder: no codec named: it does not guess")
	}
	br := bufio.NewReader(enc)
	if strings.Contains(headerless, codec) {
		if head, _ := br.Peek(len(fakeMP3Lead)); bytes.Equal(head, fakeMP3Lead) {
			br.Discard(len(fakeMP3Lead))
		}
		return streamer.Format{Rate: 8000, Channels: 2, Bits: 16}, io.NopCloser(br), nil
	}
	line, err := br.ReadString('\n')
	if err != nil {
		return streamer.Format{}, nil, fmt.Errorf("fake decoder: no header: %w", err)
	}
	_, desc, ok := strings.Cut(line, " FAKE ")
	var f streamer.Format
	if _, err := fmt.Sscanf(desc, "%d %d %d\n", &f.Rate, &f.Bits, &f.Channels); !ok || err != nil {
		return streamer.Format{}, nil, fmt.Errorf("fake decoder: not the test format: %q", line)
	}
	return f, io.NopCloser(br), nil
}

// codecs is every hint the decoder was called with, in order.
func (d *fakeDecoder) codecs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, c := range d.calls {
		out = append(out, c.codec)
	}
	return out
}

func (d *fakeDecoder) last() decodeCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.calls) == 0 {
		return decodeCall{codec: "(never called)"}
	}
	return d.calls[len(d.calls)-1]
}

func (d *fakeDecoder) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.calls)
}

// pcm is n stereo frames starting at frame from: the left sample is the frame's number, the right its negative, so a
// test can tell where in a track the audio it received came from.
func pcm(from, n int) []byte {
	b := make([]byte, 0, n*8)
	for i := from; i < from+n; i++ {
		b = binary.LittleEndian.AppendUint32(b, uint32(int32(i)))
		b = binary.LittleEndian.AppendUint32(b, uint32(int32(-i)))
	}
	return b
}

// The first bytes of each container the renderer plays, as files have them.
const (
	magicFLAC = "fLaC"
	magicWAV  = "RIFF\x24\x08\x00\x00WAVE"
	magicAIFF = "FORM\x00\x00\x08\x24AIFF"
	oggMagic  = "OggS\x00"
	magicMP4  = "\x00\x00\x00\x20ftypM4A "
)

// fakeMedia is test media the fake decoder understands: a file that starts as magic does, of frames stereo frames
// at rate.
func fakeMedia(magic string, rate, frames int) []byte {
	return append([]byte(fmt.Sprintf("%s FAKE %d 16 2\n", magic, rate)), pcm(0, frames)...)
}

// fakeTrack is fakeMedia as a FLAC file.
func fakeTrack(rate, frames int) []byte { return fakeMedia(magicFLAC, rate, frames) }

// fakeMP3Lead is how the fake MP3 starts, so that it is MP3 by its bytes (streamer.SniffCodec): an ID3v2.3 tag of
// 14 bytes (24 with its header), then three MPEG-2 Layer III frame headers (8 kbit/s, 24 kHz: 24 bytes a frame).
// 96 bytes: a whole number of the fake MP3's frames.
var fakeMP3Lead = func() []byte {
	b := append([]byte{'I', 'D', '3', 3, 0, 0, 0, 0, 0, 14}, make([]byte, 14)...)
	for i := 0; i < 3; i++ {
		b = append(b, append([]byte{0xFF, 0xF3, 0x14, 0xC4}, make([]byte, 20)...)...)
	}
	return b
}()

// fakeMP3 is test media for the hints "mp3" and "aac": the lead, then frames stereo frames at 8 kHz in which every
// byte offset decodes.
func fakeMP3(frames int) []byte {
	return append(append([]byte(nil), fakeMP3Lead...), pcm(0, frames)...)
}

// ---- a media server ----

type mediaServer struct {
	*httptest.Server
	mux *http.ServeMux
	mu  sync.Mutex
	got []mediaRequest
}

type mediaRequest struct {
	Path, Range, Icy string
}

func newMediaServer(t *testing.T) *mediaServer {
	m := &mediaServer{mux: http.NewServeMux()}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.got = append(m.got, mediaRequest{r.URL.Path, r.Header.Get("Range"), r.Header.Get("Icy-MetaData")})
		m.mu.Unlock()
		m.mux.ServeHTTP(w, r)
	}))
	t.Cleanup(m.Close)
	return m
}

// file serves body at path as contentType, with byte ranges.
func (m *mediaServer) file(path, contentType string, body []byte) string {
	m.mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	})
	return m.URL + path
}

// plain serves body at path without byte ranges, as a transcoding server does.
func (m *mediaServer) plain(path, contentType string, body []byte) string {
	m.mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		w.Write(body)
	})
	return m.URL + path
}

func (m *mediaServer) requests(path string) []mediaRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []mediaRequest
	for _, r := range m.got {
		if r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

// ---- the renderer under test ----

type harness struct {
	t     *testing.T
	dev   *device
	srv   *httptest.Server
	base  string // the renderer's URL
	sink  *fakeSink
	dec   *fakeDecoder
	media *mediaServer
}

// testLog is a Logf that goes quiet when the test ends: a late line from a goroutine must not fail it.
func testLog(t *testing.T) func(string, ...any) {
	var over atomic.Bool
	t.Cleanup(func() { over.Store(true) })
	return func(format string, args ...any) {
		if !over.Load() {
			t.Logf(format, args...)
		}
	}
}

func testOptions() options {
	o := defaultOptions()
	o.eventGap = 5 * time.Millisecond
	o.idleClose = 40 * time.Millisecond
	o.retryWait = time.Millisecond
	o.joinPoll = 2 * time.Millisecond
	o.ssdpDelay = func(time.Duration) time.Duration { return 0 }
	return o
}

func newHarness(t *testing.T) *harness {
	return newHarnessWith(t, testOptions())
}

func newHarnessWith(t *testing.T, o options) *harness {
	t.Helper()
	h := &harness{t: t, sink: newFakeSink(), dec: &fakeDecoder{}, media: newMediaServer(t)}
	cfg := streamer.Config{Name: "odx", Host: "127.0.0.1", Dec: h.dec, Sink: h.sink, Logf: testLog(t), DataDir: t.TempDir()}
	h.dev = newDevice(cfg, o, "uuid:00000000-0000-4000-8000-000000000001")
	h.srv = httptest.NewServer(h.dev.handler())
	h.base = h.srv.URL
	t.Cleanup(func() {
		h.dev.close()
		h.srv.Close()
	})
	return h
}

type soapFault struct {
	HTTP int
	Code int
	Desc string
}

func (f *soapFault) Error() string {
	return fmt.Sprintf("UPnP error %d (%s), HTTP %d", f.Code, f.Desc, f.HTTP)
}

// envelope is a plain SOAP request for action of service svc; args are name, value pairs.
func envelope(svc, action string, args ...string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body>`)
	fmt.Fprintf(&b, `<u:%s xmlns:u="urn:schemas-upnp-org:service:%s:1">`, action, svc)
	for i := 0; i+1 < len(args); i += 2 {
		b.WriteString("<" + args[i] + ">")
		xml.EscapeText(&b, []byte(args[i+1]))
		b.WriteString("</" + args[i] + ">")
	}
	fmt.Fprintf(&b, `</u:%s></s:Body></s:Envelope>`, action)
	return b.String()
}

// post sends body to svc's control URL as a control point would and returns the response's arguments, or the fault.
func (h *harness) post(svc, action, body string, header map[string]string) (map[string]string, error) {
	h.t.Helper()
	req, err := http.NewRequest("POST", h.base+"/upnp/control/"+svc, strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPACTION", fmt.Sprintf(`"urn:schemas-upnp-org:service:%s:1#%s"`, svc, action))
	req.Header.Set("User-Agent", "Android/14 UPnP/1.0 BubbleUPnP/4.4.2")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := leaves(h.t, raw)
	if resp.StatusCode != 200 {
		f := &soapFault{HTTP: resp.StatusCode, Desc: out["errorDescription"]}
		fmt.Sscan(out["errorCode"], &f.Code)
		return nil, f
	}
	if !bytes.Contains(raw, []byte(action+"Response")) {
		h.t.Fatalf("%s: the response is no %sResponse: %s", action, action, raw)
	}
	return out, nil
}

func (h *harness) call(svc, action string, args ...string) (map[string]string, error) {
	h.t.Helper()
	return h.post(svc, action, envelope(svc, action, args...), nil)
}

func (h *harness) must(svc, action string, args ...string) map[string]string {
	h.t.Helper()
	out, err := h.call(svc, action, args...)
	if err != nil {
		h.t.Fatalf("%s: %v", action, err)
	}
	return out
}

// avt calls an AVTransport action on instance 0.
func (h *harness) avt(action string, args ...string) map[string]string {
	h.t.Helper()
	return h.must("AVTransport", action, append([]string{"InstanceID", "0"}, args...)...)
}

func (h *harness) state() string {
	h.t.Helper()
	return h.avt("GetTransportInfo")["CurrentTransportState"]
}

func (h *harness) waitState(want string) {
	h.t.Helper()
	eventually(h.t, "the transport to be "+want, func() bool { return h.state() == want })
}

// wantFault fails unless err is the UPnP error code.
func wantFault(t *testing.T, err error, code int) {
	t.Helper()
	f, ok := err.(*soapFault)
	if !ok || f.Code != code {
		t.Fatalf("got %v, want UPnP error %d", err, code)
	}
	if f.HTTP != 500 {
		t.Fatalf("a UPnP error came with HTTP %d, want 500", f.HTTP)
	}
}

// leaves reads an XML document into its leaf elements' text by local name (the last one wins).
func leaves(t *testing.T, raw []byte) map[string]string {
	t.Helper()
	out := map[string]string{}
	d := xml.NewDecoder(bytes.NewReader(raw))
	var text strings.Builder
	leaf := false
	for {
		tok, err := d.Token()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatalf("not XML (%v): %s", err, raw)
		}
		switch e := tok.(type) {
		case xml.StartElement:
			text.Reset()
			leaf = true
		case xml.CharData:
			text.Write(e)
		case xml.EndElement:
			if leaf {
				out[e.Name.Local] = text.String()
			}
			leaf = false
		}
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// ---- a control point's event listener ----

type eventSink struct {
	*httptest.Server
	mu     sync.Mutex
	events []event
}

type event struct {
	SID, NT, NTS string
	Seq          string
	Body         []byte
	Vars         map[string]string // the properties; for a LastChange, the variables inside it
}

func newEventSink(t *testing.T) *eventSink {
	s := &eventSink{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "NOTIFY" {
			http.Error(w, "NOTIFY only", http.StatusMethodNotAllowed)
			return
		}
		body, _ := io.ReadAll(r.Body)
		e := event{SID: r.Header.Get("SID"), NT: r.Header.Get("NT"), NTS: r.Header.Get("NTS"), Seq: r.Header.Get("SEQ"), Body: body, Vars: map[string]string{}}
		props := leaves(t, body)
		if lc, ok := props["LastChange"]; ok {
			d := xml.NewDecoder(strings.NewReader(lc))
			for {
				tok, err := d.Token()
				if err != nil {
					break
				}
				if el, ok := tok.(xml.StartElement); ok && el.Name.Local != "Event" && el.Name.Local != "InstanceID" {
					e.Vars[el.Name.Local] = attr(el, "val")
				}
			}
		} else {
			e.Vars = props
		}
		s.mu.Lock()
		s.events = append(s.events, e)
		s.mu.Unlock()
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *eventSink) all() []event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]event(nil), s.events...)
}

// wait blocks until an event carries name = value.
func (s *eventSink) wait(t *testing.T, name, value string) event {
	t.Helper()
	var found event
	eventually(t, "an event with "+name+" = "+value, func() bool {
		for _, e := range s.all() {
			if v, ok := e.Vars[name]; ok && v == value {
				found = e
				return true
			}
		}
		return false
	})
	return found
}

// subscribe sends a SUBSCRIBE for svc with the listener as callback and returns the response.
func (h *harness) subscribe(svc string, header map[string]string) *http.Response {
	h.t.Helper()
	return h.gena("SUBSCRIBE", svc, header)
}

func (h *harness) gena(method, svc string, header map[string]string) *http.Response {
	h.t.Helper()
	req, err := http.NewRequest(method, h.base+"/upnp/event/"+svc, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}
