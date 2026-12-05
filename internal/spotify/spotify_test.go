package spotify

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fim/odx/internal/streamer"
)

var _ streamer.Frontend = (*Frontend)(nil)

func TestConfigGolden(t *testing.T) {
	got := renderConfig(settings{
		Name:      "odx",
		Interface: "en0",
		FIFO:      "/home/x/Library/Application Support/odx/spotify/audio.fifo",
		Port:      36842,
	})
	want, err := os.ReadFile("testdata/config.golden.yml")
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("config.yml:\n%s\nwant:\n%s", got, want)
	}
}

func TestConfigVariants(t *testing.T) {
	got := renderConfig(settings{Name: "Alex's \"big\" rig", FIFO: "/f", Port: 1, Lossless: true})
	for _, line := range []string{
		`device_name: "Alex's \"big\" rig"`,
		"zeroconf_interfaces_to_advertise: []", // no known interface: all of them, as go-librespot's default
		"flac_enabled: true",
	} {
		if !strings.Contains(got, line+"\n") {
			t.Errorf("config lacks %q:\n%s", line, got)
		}
	}
}

func TestIdentity(t *testing.T) {
	f := New(streamer.Config{Name: "odx"})
	if f.ID() != "spotify" || f.Name() != "Spotify Connect" {
		t.Fatalf("ID %q, Name %q", f.ID(), f.Name())
	}
	if st := f.Status(); st.State != "starting" {
		t.Fatalf("status before Run = %+v", st)
	}
}

// The fix for a missing go-librespot is the system's: Homebrew has it, Linux does not.
func TestInstallHintIsTheSystemsOwnWay(t *testing.T) {
	if got := installHint("darwin"); !strings.Contains(got, "brew install go-librespot") {
		t.Errorf("macOS: %q", got)
	}
	if got := installHint("linux"); strings.Contains(got, "brew") || !strings.Contains(got, "PATH") || !strings.Contains(got, "ODX_GO_LIBRESPOT") {
		t.Errorf("Linux: %q", got)
	}
}

func TestMissingBinaryIsAnErrorWithTheFix(t *testing.T) {
	f := New(streamer.Config{Name: "odx", Sink: &fakeSink{}, Logf: t.Logf, DataDir: t.TempDir()})
	f.find = func() (string, error) { return "", errNotInstalled }
	f.findRetry = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.Run(ctx) }()
	eventually(t, "the error status", func() bool { return f.Status().State == "error" })
	if d := f.Status().Detail; !strings.Contains(d, installHint(runtime.GOOS)) {
		t.Fatalf("detail %q does not say how to fix it", d)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run = %v", err)
	}
}

func TestFindBinary(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "go-librespot")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := findBinary(bin, nil); err != nil || got != bin {
		t.Fatalf("configured path: %q, %v", got, err)
	}
	if _, err := findBinary(filepath.Join(dir, "nope"), nil); err == nil || errors.Is(err, errNotInstalled) {
		t.Fatalf("a configured path that is not there must say so, got %v", err)
	}
	t.Setenv("PATH", t.TempDir())
	if got, err := findBinary("", []string{filepath.Join(dir, "missing"), bin}); err != nil || got != bin {
		t.Fatalf("known places: %q, %v", got, err)
	}
	if _, err := findBinary("", []string{filepath.Join(dir, "missing")}); !errors.Is(err, errNotInstalled) {
		t.Fatalf("nowhere: %v", err)
	}
	t.Setenv("PATH", dir)
	if got, err := findBinary("", nil); err != nil || got != bin {
		t.Fatalf("PATH: %q, %v", got, err)
	}
}

// harness runs the front end against the fake sidecar.
type harness struct {
	t      *testing.T
	f      *Frontend
	sink   *fakeSink
	dir    string // DataDir/spotify
	cancel context.CancelFunc
	done   chan error
}

func start(t *testing.T, mode string) *harness {
	t.Helper()
	return startIn(t, mode, t.TempDir())
}

// startIn is start with a data directory that may already hold something.
func startIn(t *testing.T, mode, data string) *harness {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	sink := &fakeSink{}
	f := NewWithOptions(streamer.Config{Name: "odx", Host: "127.0.0.1", Sink: sink, Logf: t.Logf, DataDir: data},
		Options{Binary: self})
	f.env = append(f.env, fakeEnv+"="+mode)
	f.backoffMin, f.backoffMax = 20*time.Millisecond, 50*time.Millisecond
	f.killAfter = 300 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{t: t, f: f, sink: sink, dir: filepath.Join(data, "spotify"), cancel: cancel, done: make(chan error, 1)}
	go func() { h.done <- f.Run(ctx) }()
	t.Cleanup(h.stop)
	return h
}

func (h *harness) stop() {
	h.cancel()
	select {
	case err := <-h.done:
		h.done <- nil
		if err != nil {
			h.t.Errorf("Run = %v", err)
		}
	case <-time.After(10 * time.Second):
		h.t.Fatal("Run did not return after cancel")
	}
}

func (h *harness) ready() {
	h.t.Helper()
	eventually(h.t, "ready", func() bool { return h.f.Status().State == "ready" })
}

func (h *harness) pid() int {
	raw, _ := os.ReadFile(filepath.Join(h.dir, "pid"))
	n, _ := strconv.Atoi(string(raw))
	return n
}

// fake calls the fake sidecar's test endpoint on the port the supervisor gave it.
func (h *harness) fake(path string, body []byte) string {
	h.t.Helper()
	api := h.f.api.Load()
	if api == nil {
		h.t.Fatal("no sidecar running")
	}
	resp, err := http.Post(api.base+path, "application/octet-stream", bytes.NewReader(body))
	if err != nil {
		h.t.Fatalf("%s: %v", path, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		h.t.Fatalf("%s: %s %s", path, resp.Status, out)
	}
	return string(out)
}

func (h *harness) emit(typ string, data any) {
	h.fake("/_test/emit", []byte(fmt.Sprintf(`{"type":%q,"data":%s}`, typ, raw(data))))
}

func (h *harness) apiCalls() string {
	raw, _ := os.ReadFile(filepath.Join(h.dir, "calls.log"))
	return string(raw)
}

func alive(pid int) bool { return pid > 0 && syscall.Kill(pid, 0) == nil }

func TestPlaysThroughTheSidecar(t *testing.T) {
	h := start(t, "ok")
	h.ready()
	if d := h.f.Status().Detail; !strings.Contains(d, "odx") {
		t.Fatalf("ready detail %q", d)
	}
	h.emit("metadata", track1)
	h.emit("playing", map[string]any{"resume": false})
	pcm := bytes.Repeat([]byte{0, 1, 2, 3}, 2000) // 1000 frames, already on 24-bit steps
	h.fake("/_test/pcm", pcm)
	eventually(t, "the PCM at the sink", func() bool { return len(h.sink.audio()) == len(pcm) })
	if !bytes.Equal(h.sink.audio(), pcm) {
		t.Fatal("PCM changed on the way")
	}
	wantCalls(t, h.sink, "open spotify/Spotify", begin1)
	if st := h.f.Status(); st.State != "playing" || !strings.Contains(st.Detail, "So What") {
		t.Fatalf("status while playing = %+v", st)
	}

	// The gateway's own transport buttons go to go-librespot's API.
	c := h.sink.ctl()
	for name, fn := range map[string]func() error{"play": c.Play, "pause": c.Pause, "next": c.Next, "prev": c.Prev, "stop": c.Stop} {
		if fn == nil {
			t.Fatalf("no %s control", name)
		}
		if err := fn(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if err := c.Seek(83500 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"POST /player/resume", "POST /player/pause", "POST /player/next {}", "POST /player/prev {}",
		"POST /player/stop", `POST /player/seek {"position":83500}`} {
		if !strings.Contains(h.apiCalls(), want+"\n") {
			t.Errorf("API calls lack %q:\n%s", want, h.apiCalls())
		}
	}
}

func TestStateIsPrivate(t *testing.T) {
	h := start(t, "ok")
	h.ready()
	if st, err := os.Stat(h.dir); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("%s: %v, %v", h.dir, st.Mode(), err)
	}
	for _, name := range []string{"config.yml", "credentials.json", "state.json", "audio.fifo"} {
		st, err := os.Stat(filepath.Join(h.dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Errorf("%s is %v, want 0600", name, st.Mode().Perm())
		}
	}
}

func TestPreemptedByAnotherSourcePausesSpotify(t *testing.T) {
	h := start(t, "ok")
	h.ready()
	h.emit("metadata", track1)
	h.emit("playing", map[string]any{"resume": false})
	eventually(t, "the track to begin", func() bool { return len(h.sink.calls()) == 2 }) // preempted before, Begin fails
	h.sink.last().preempt()
	eventually(t, "pause through the API", func() bool { return strings.Contains(h.apiCalls(), "POST /player/pause") })
	eventually(t, "no longer playing", func() bool { return h.f.Status().State == "ready" })
	wantCalls(t, h.sink, "open spotify/Spotify", begin1) // and it did not take the hub back
}

func TestRestartsAfterACrash(t *testing.T) {
	h := start(t, "ok")
	h.ready()
	first := h.pid()
	h.emit("metadata", track1)
	h.emit("playing", map[string]any{"resume": false})
	eventually(t, "the session", func() bool { return h.sink.last() != nil })
	api := h.f.api.Load()
	_, _ = http.Post(api.base+"/_test/exit", "", nil) // dies mid-request
	eventually(t, "a new process", func() bool { p := h.pid(); return p != first && alive(p) && h.f.Status().State == "ready" })
	wantCalls(t, h.sink, "open spotify/Spotify", begin1, "flush", "close") // the dead one's session is not left open
	h.emit("metadata", track2)                                             // and the new one works
	h.emit("playing", map[string]any{"resume": false})
	eventually(t, "playing again", func() bool { return h.f.Status().State == "playing" })
}

func TestACrashLoopIsAnErrorThatKeepsTrying(t *testing.T) {
	h := start(t, "crash")
	eventually(t, "the error", func() bool {
		st := h.f.Status()
		return st.State == "error" && strings.Contains(st.Detail, "exit status 3") && strings.Contains(st.Detail, "cannot start")
	})
}

func TestShutdownLeavesNoOrphans(t *testing.T) {
	for _, mode := range []string{"ok", "stubborn"} { // stubborn ignores SIGTERM
		t.Run(mode, func(t *testing.T) {
			h := start(t, mode)
			h.ready()
			pid := h.pid()
			child, _ := strconv.Atoi(h.fake("/_test/child", nil))
			if !alive(pid) || !alive(child) {
				t.Fatalf("sidecar %d or its child %d not running", pid, child)
			}
			h.stop()
			eventually(t, "the sidecar and its child to be gone", func() bool { return !alive(pid) && !alive(child) })
		})
	}
}

func TestSidecarLogLinesWithSecretsAreWithheld(t *testing.T) {
	var lines []string
	lw := &lineLog{logf: func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }}
	fmt.Fprint(lw, "time=1 msg=\"running go-librespot 0.10\"\ntime=2 msg=\"stored cred")
	fmt.Fprint(lw, "entials\" access_token=hunter2\nfailed to open fifo\n")
	joined := strings.Join(lines, "\n")
	if strings.Contains(joined, "hunter2") || !strings.Contains(joined, "running go-librespot") || len(lines) != 3 {
		t.Fatalf("logged: %q", lines)
	}
	if lw.last() != "failed to open fifo" {
		t.Fatalf("last = %q", lw.last())
	}
}

// Spotify refusing the audio keys (code 1: some accounts, Family and Duo members above all, are refused to every
// third-party player) is said in the status, with what works instead; a track that plays clears it.
func TestRefusedAccountIsSaidInTheStatus(t *testing.T) {
	f := New(streamer.Config{Name: "odx", Sink: &fakeSink{}, Logf: t.Logf, DataDir: t.TempDir()})
	f.setStatus("ready", "Visible in Spotify's device list as “odx”")
	f.b.handle("playback_error", raw(map[string]string{"stage": "load", "kind": "restricted",
		"message": "failed creating stream for spotify:track:x: failed retrieving audio key: failed retrieving aes key with code 1"}))
	st := f.Status()
	if st.State != "error" || !strings.Contains(st.Detail, "refused") || !strings.Contains(st.Detail, "AirPlay") {
		t.Fatalf("status %+v after Spotify refused the audio key", st)
	}
	// Another kind of error says nothing of the account.
	g := New(streamer.Config{Name: "odx", Sink: &fakeSink{}, Logf: t.Logf, DataDir: t.TempDir()})
	g.setStatus("ready", "Visible")
	g.b.handle("playback_error", raw(map[string]string{"stage": "load", "kind": "unknown", "message": "status 451"}))
	if st := g.Status(); st.State != "ready" {
		t.Fatalf("status %+v after an ordinary error", st)
	}
	// A track that plays: the account is not refused after all.
	f.b.handle("metadata", raw(track1))
	f.b.handle("playing", raw(nil))
	f.b.handle("stopped", raw(nil))
	if st := f.Status(); st.State != "ready" || strings.Contains(st.Detail, "refused") {
		t.Fatalf("status %+v after a track played", st)
	}
}
