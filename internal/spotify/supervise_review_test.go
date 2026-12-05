package spotify

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/fim/odx/internal/streamer"
)

// supervisorEnv makes this test binary a gateway that does nothing but run the Spotify front end (against the fake
// sidecar) with the data directory named, until it is killed: what a test needs to kill a gateway without unwinding.
const supervisorEnv = "ODX_FAKE_SUPERVISOR"

func fakeSupervisor(data string) {
	self, err := os.Executable()
	if err != nil {
		os.Exit(1)
	}
	f := NewWithOptions(streamer.Config{Name: "odx", Host: "127.0.0.1", Sink: &fakeSink{}, DataDir: data},
		Options{Binary: self})
	f.env = append(f.env, fakeEnv+"="+os.Getenv(supervisorEnv+"_MODE"))
	f.killAfter = 300 * time.Millisecond
	_ = f.Run(context.Background())
}

// sidecarPid waits for the fake sidecar under data to be up and returns its pid.
func sidecarPid(t *testing.T, data string) int {
	t.Helper()
	pid := 0
	eventually(t, "the sidecar", func() bool {
		raw, _ := os.ReadFile(filepath.Join(data, "spotify", "pid"))
		pid, _ = strconv.Atoi(string(raw))
		return alive(pid)
	})
	return pid
}

// A gateway that dies without unwinding (kill -9, a panic, launchd's SIGKILL) must not leave go-librespot behind,
// advertising the device and holding the credentials with nobody reading its audio.
func TestTheSidecarDoesNotOutliveAGatewayThatIsKilled(t *testing.T) {
	for _, mode := range []string{"ok", "stubborn"} { // stubborn ignores SIGTERM
		t.Run(mode, func(t *testing.T) {
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			data := t.TempDir()
			gw := exec.Command(self)
			gw.Env = append(os.Environ(), supervisorEnv+"="+data, supervisorEnv+"_MODE="+mode)
			if err := gw.Start(); err != nil {
				t.Fatal(err)
			}
			pid := sidecarPid(t, data)
			t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
			// One request, so that it has a child of its own to leave behind as well.
			raw, err := os.ReadFile(filepath.Join(data, "spotify", "config.yml"))
			if err != nil {
				t.Fatal(err)
			}
			port := ""
			for _, line := range strings.Split(string(raw), "\n") {
				if v, ok := strings.CutPrefix(line, "  port: "); ok {
					port = v
				}
			}
			var child int
			eventually(t, "the sidecar's API", func() bool {
				resp, err := http.Post("http://127.0.0.1:"+port+"/_test/child", "", nil)
				if err != nil {
					return false
				}
				defer resp.Body.Close()
				var buf bytes.Buffer
				_, _ = buf.ReadFrom(resp.Body)
				child, _ = strconv.Atoi(buf.String())
				return alive(child)
			})

			_ = gw.Process.Kill() // SIGKILL: nothing of the gateway's runs again
			_ = gw.Wait()
			eventually(t, "the sidecar and its child to be gone", func() bool { return !alive(pid) && !alive(child) })
		})
	}
}

// orphan starts a fake sidecar as a gateway that died left it: running from dir, in its own process group, named in
// the pidfile.
func orphan(t *testing.T, dir, mode string) int {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	conf := renderConfig(settings{Name: "odx", FIFO: filepath.Join(dir, "audio.fifo"), Port: port})
	if err := os.WriteFile(filepath.Join(dir, "config.yml"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, "--config_dir", dir)
	cmd.Env = []string{fakeEnv + "=" + mode}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait() }() // reaped, as launchd reaps a real orphan
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	pid := sidecarPid(t, filepath.Dir(dir))
	if pid != cmd.Process.Pid {
		t.Fatalf("the orphan is %d, its pid file says %d", cmd.Process.Pid, pid)
	}
	if err := os.WriteFile(filepath.Join(dir, pidFile), []byte(strconv.Itoa(pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	return pid
}

// The other half: a go-librespot that did outlive its gateway (the lifeline's own process was killed too, or the
// machine came back from a crash of ours with it still there) is stopped before a second one is started beside it.
func TestAnOrphanedSidecarIsStoppedAtStart(t *testing.T) {
	for _, mode := range []string{"ok", "stubborn"} {
		t.Run(mode, func(t *testing.T) {
			data := t.TempDir()
			old := orphan(t, filepath.Join(data, "spotify"), mode)
			h := startIn(t, "ok", data)
			eventually(t, "the orphan to be gone", func() bool { return !alive(old) })
			h.ready()
			if now := h.pid(); now == old || !alive(now) {
				t.Fatalf("the sidecar is %d (the orphan was %d)", now, old)
			}
			raw, _ := os.ReadFile(filepath.Join(h.dir, pidFile))
			if string(raw) != strconv.Itoa(h.pid()) {
				t.Fatalf("the pidfile says %q, the sidecar is %d", raw, h.pid())
			}
		})
	}
}

// A pidfile is a number someone wrote once: the process that has it now may be anything. Only a go-librespot
// started with our own directory is ours to stop.
func TestAStalePidfileNamingAnotherProgramKillsNothing(t *testing.T) {
	cases := map[string][]string{
		"an unrelated program":               {"/bin/sleep", "300"},
		"something that only mentions ours":  {"/bin/sh", "-c", `sleep 300; : "$0"`, "--config_dir DIR"},
		"a go-librespot of another data dir": {"/bin/sh", "-c", `sleep 300; : "$@"`, "x", "--config_dir", "DIR-other"},
	}
	for name, argv := range cases {
		t.Run(name, func(t *testing.T) {
			data := t.TempDir()
			dir := filepath.Join(data, "spotify")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			for i := range argv {
				argv[i] = strings.ReplaceAll(argv[i], "DIR", dir)
			}
			other := exec.Command(argv[0], argv[1:]...)
			other.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := other.Start(); err != nil {
				t.Fatal(err)
			}
			exited := make(chan struct{})
			go func() { _ = other.Wait(); close(exited) }()
			t.Cleanup(func() { _ = syscall.Kill(-other.Process.Pid, syscall.SIGKILL) })
			if err := os.WriteFile(filepath.Join(dir, pidFile), []byte(strconv.Itoa(other.Process.Pid)), 0o600); err != nil {
				t.Fatal(err)
			}
			h := startIn(t, "ok", data)
			h.ready()
			eventually(t, "the pidfile to name the new sidecar", func() bool {
				raw, _ := os.ReadFile(filepath.Join(dir, pidFile))
				return string(raw) == strconv.Itoa(h.pid())
			})
			select {
			case <-exited:
				t.Fatal("the program the stale pidfile named was killed")
			case <-time.After(500 * time.Millisecond): // longer than the harness's SIGTERM-to-SIGKILL
			}
		})
	}
}

func TestThePidfileNamesTheSidecarAndGoesWithIt(t *testing.T) {
	h := start(t, "ok")
	h.ready()
	self, _ := os.Executable()
	raw, _ := os.ReadFile(filepath.Join(h.dir, pidFile))
	if pid := h.pid(); string(raw) != strconv.Itoa(pid) || !isOurSidecar(pid, self, h.dir) {
		t.Fatalf("pidfile %q, sidecar %d, recognised as ours: %v", raw, pid, isOurSidecar(pid, self, h.dir))
	}
	if isOurSidecar(os.Getpid(), self, h.dir) {
		t.Fatal("the test itself passes for the sidecar")
	}
	h.stop()
	if _, err := os.Stat(filepath.Join(h.dir, pidFile)); !os.IsNotExist(err) {
		t.Fatalf("pidfile after stop: %v", err)
	}
}

// An event stream that is accepted and dropped at once (a go-librespot whose API is up and whose player is not) must
// not be rejoined as fast as the machine can.
func TestADroppedEventStreamIsRejoinedWithAPause(t *testing.T) {
	var joins atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		joins.Add(1)
		_ = c.CloseNow()
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	f := NewWithOptions(streamer.Config{Name: "odx", Host: "127.0.0.1", Sink: &fakeSink{}, Logf: t.Logf, DataDir: t.TempDir()}, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.follow(ctx, &apiClient{base: srv.URL, http: srv.Client()}, t.TempDir()) }()
	time.Sleep(time.Second)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// 100 ms, doubling: joins at 0, 0.1, 0.3 and 0.7 s.
	if n := joins.Load(); n < 2 || n > 6 {
		t.Fatalf("joined the event stream %d times in a second", n)
	}
}

// The whole path: a sidecar that dies having written part of a frame, and the one started after it playing quietly.
func TestACrashInsideAFrameDoesNotShiftTheNextSidecarsAudio(t *testing.T) {
	h := start(t, "ok")
	h.ready()
	first := h.pid()
	h.emit("metadata", track1)
	h.emit("playing", map[string]any{"resume": false})
	h.fake("/_test/pcm", append(quietPCM(8), 1, 2, 3))
	eventually(t, "the whole frames", func() bool { return len(h.sink.audio()) == 8*frameBytes })
	api := h.f.api.Load()
	_, _ = http.Post(api.base+"/_test/exit", "", nil)
	eventually(t, "a new process", func() bool { p := h.pid(); return p != first && alive(p) && h.f.Status().State == "ready" })
	h.emit("metadata", track1)
	h.emit("playing", map[string]any{"resume": false})
	pcm := quietPCM(1000)
	h.fake("/_test/pcm", pcm)
	settle(t, h.sink, 8*frameBytes+len(pcm))
	wantQuiet(t, h.sink.audio()[8*frameBytes:], pcm)
}
