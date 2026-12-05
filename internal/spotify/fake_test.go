package spotify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/fim/odx/internal/streamer"
)

// The fake go-librespot is this test binary run again with fakeEnv set: it reads the config.yml the supervisor wrote,
// serves the documented API on the port named there, writes PCM to the FIFO named there, and takes its script from
// the test over /_test/ calls. Nothing here is the real program, and nothing leaves 127.0.0.1.
const fakeEnv = "ODX_FAKE_GO_LIBRESPOT"

func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeEnv); mode != "" {
		fakeSidecar(mode)
		return
	}
	if data := os.Getenv(supervisorEnv); data != "" {
		fakeSupervisor(data)
		return
	}
	os.Exit(m.Run())
}

func fakeSidecar(mode string) {
	if mode == "crash" {
		fmt.Fprintln(os.Stderr, "fake: cannot start")
		os.Exit(3)
	}
	dir := ""
	for i, a := range os.Args {
		if a == "--config_dir" && i+1 < len(os.Args) {
			dir = os.Args[i+1]
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "config.yml"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake: no config:", err)
		os.Exit(1)
	}
	port, fifo := "", ""
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "  port: "); ok {
			port = v
		}
		if v, ok := strings.CutPrefix(line, "audio_output_pipe: "); ok {
			fifo, _ = strconv.Unquote(v)
		}
	}
	if mode == "stubborn" {
		signal.Ignore(syscall.SIGTERM)
	}
	// What the real one keeps beside its config: written here with the process's umask, so the test sees what the
	// supervisor's umask and sweep make of them.
	_ = os.WriteFile(filepath.Join(dir, "credentials.json"), []byte("{}"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "state.json"), []byte("{}"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(os.Getpid())), 0o644)

	var mu sync.Mutex
	var conns []*websocket.Conn
	emit := func(msg []byte) {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Write(context.Background(), websocket.MessageText, msg)
		}
	}
	record := func(r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f, _ := os.OpenFile(filepath.Join(dir, "calls.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		fmt.Fprintln(f, strings.TrimSpace(fmt.Sprintf("%s %s %s", r.Method, r.URL.Path, body)))
		f.Close()
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"playback_ready":true}`) })
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		_, _, _ = c.Read(context.Background()) // until the client goes
	})
	mux.HandleFunc("/player/", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		if r.URL.Path == "/player/pause" {
			emit([]byte(`{"type":"paused","data":{"uri":"spotify:track:1"}}`))
		}
	})
	mux.HandleFunc("/_test/emit", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		emit(body)
	})
	mux.HandleFunc("/_test/pcm", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		// As the real pipe backend opens it: write-only, failing when nobody reads.
		f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer f.Close()
		if _, err := f.Write(body); err != nil {
			http.Error(w, err.Error(), 500)
		}
	})
	mux.HandleFunc("/_test/child", func(w http.ResponseWriter, r *http.Request) {
		c := exec.Command("sleep", "300")
		if err := c.Start(); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		fmt.Fprint(w, c.Process.Pid)
	})
	mux.HandleFunc("/_test/exit", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(os.Stderr, "fake: told to crash")
		os.Exit(7)
	})
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake: listen:", err)
		os.Exit(1)
	}
	fmt.Fprintln(os.Stderr, "fake: api server listening on", ln.Addr(), "access_token=hunter2")
	_ = http.Serve(ln, mux)
}

// fakeSink records what a front end does to the hub, in order.
type fakeSink struct {
	mu       sync.Mutex
	log      []string
	pcm      bytes.Buffer
	sessions []*fakeSession
	controls streamer.Controls
	hold     chan struct{} // when set, a Write waits here first: a hub whose buffer is full
	held     atomic.Int32  // writes waiting on hold
}

func (s *fakeSink) add(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log = append(s.log, fmt.Sprintf(format, args...))
}

func (s *fakeSink) calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.log...)
}

func (s *fakeSink) audio() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.pcm.Bytes()...)
}

func (s *fakeSink) last() *fakeSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.sessions) == 0 {
		return nil
	}
	return s.sessions[len(s.sessions)-1]
}

func (s *fakeSink) ctl() streamer.Controls {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.controls
}

func (s *fakeSink) Open(source, controller string, c streamer.Controls) (streamer.Session, error) {
	s.add("open %s/%s", source, controller)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.controls = c
	fs := &fakeSession{sink: s, done: make(chan struct{})}
	s.sessions = append(s.sessions, fs)
	return fs, nil
}

type fakeSession struct {
	sink    *fakeSink
	once    sync.Once
	done    chan struct{}
	flushes atomic.Int32
}

// preempt is another source taking the hub.
func (f *fakeSession) preempt() { f.once.Do(func() { close(f.done) }) }

func (f *fakeSession) gone() bool {
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

func (f *fakeSession) Begin(fm streamer.Format, m streamer.Meta) (io.WriteCloser, error) {
	if f.gone() {
		return nil, streamer.ErrPreempted
	}
	f.sink.add("begin %d/%d/%d %s|%s|%s|%s|%s", fm.Rate, fm.Channels, fm.Bits, m.Title, m.Artist, m.Album, m.ArtURL, m.Duration)
	return &fakeWriter{f}, nil
}
func (f *fakeSession) SetMeta(m streamer.Meta)     { f.sink.add("meta %s", m.Title) }
func (f *fakeSession) SetPosition(d time.Duration) { f.sink.add("position %s", d) }
func (f *fakeSession) Pause()                      { f.sink.add("pause") }
func (f *fakeSession) Resume()                     { f.sink.add("resume") }
func (f *fakeSession) Flush()                      { f.flushes.Add(1); f.sink.add("flush") }
func (f *fakeSession) Volume(l float64)            { f.sink.add("volume %.2f", l) }
func (f *fakeSession) Played() (int64, time.Time)  { return 0, time.Time{} }
func (f *fakeSession) Buffered() time.Duration     { return 0 }
func (f *fakeSession) Done() <-chan struct{}       { return f.done }
func (f *fakeSession) Close() error                { f.sink.add("close"); return nil }

type fakeWriter struct{ s *fakeSession }

func (w *fakeWriter) Write(p []byte) (int, error) {
	if w.s.gone() {
		return 0, streamer.ErrPreempted
	}
	w.s.sink.mu.Lock()
	hold := w.s.sink.hold
	w.s.sink.mu.Unlock()
	if hold != nil {
		flushes := w.s.flushes.Load()
		w.s.sink.held.Add(1)
		<-hold
		if w.s.flushes.Load() != flushes { // as the hub: a write that a flush found waiting goes with what was buffered
			return len(p), nil
		}
	}
	w.s.sink.mu.Lock()
	defer w.s.sink.mu.Unlock()
	w.s.sink.pcm.Write(p)
	return len(p), nil
}
func (w *fakeWriter) Close() error { return nil }

// eventually polls cond for up to 5 s.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func raw(data any) json.RawMessage {
	b, _ := json.Marshal(data)
	return b
}
