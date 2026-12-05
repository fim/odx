// Package spotify makes the gateway a Spotify Connect device by running go-librespot
// (github.com/devgianlu/go-librespot, GPL-3.0) as a separate program and carrying its audio and state into the
// streamer hub. None of its code is linked or copied here: the gateway writes its config file, starts and stops it,
// reads the PCM it writes to a named pipe, and talks to its local HTTP/websocket API. docs/STREAMER.md ("Spotify")
// has the why, the settings relied on, and what is still to be checked against the real program.
package spotify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"github.com/fim/odx/internal/streamer"
)

// Options are what the Spotify front end takes beyond streamer.Config; the zero value is right for a Homebrew
// install.
type Options struct {
	// Binary is the path to go-librespot. Empty: $ODX_GO_LIBRESPOT, then PATH,
	// then Homebrew's bin directories.
	Binary string
	// Lossless asks go-librespot to prefer FLAC where the account has it (its flac_enabled). Off by default: not yet
	// tried against the real program.
	Lossless bool
}

// Frontend supervises go-librespot. It implements streamer.Frontend.
type Frontend struct {
	cfg  streamer.Config
	opts Options
	b    *bridge
	api  atomic.Pointer[apiClient] // the running go-librespot's API; nil while none runs

	mu sync.Mutex
	st streamer.Status

	// Seams and timings, changed only by tests.
	find           func() (string, error)
	openPipe       func(path string) (*os.File, error) // openFIFO
	ifaceFor       func(host string) (string, error)
	env            []string // go-librespot's whole environment
	findRetry      time.Duration
	backoffMin     time.Duration
	backoffMax     time.Duration
	stableAfter    time.Duration // a run this long was not part of a crash loop
	killAfter      time.Duration // from SIGTERM to SIGKILL
	connectTimeout time.Duration // for its API to answer after it starts
	rejoinMin      time.Duration // before joining its event stream again after it dropped
	rejoinMax      time.Duration
}

// New is the Spotify Connect front end with default Options.
func New(cfg streamer.Config) *Frontend { return NewWithOptions(cfg, Options{}) }

// NewWithOptions is the Spotify Connect front end. Nothing runs until Run.
func NewWithOptions(cfg streamer.Config, opts Options) *Frontend {
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if opts.Binary == "" {
		opts.Binary = os.Getenv("ODX_GO_LIBRESPOT")
	}
	f := &Frontend{
		cfg: cfg, opts: opts,
		st:             streamer.Status{State: "starting"},
		ifaceFor:       interfaceFor,
		findRetry:      10 * time.Second,
		backoffMin:     time.Second,
		backoffMax:     30 * time.Second,
		stableAfter:    30 * time.Second,
		killAfter:      3 * time.Second,
		connectTimeout: 20 * time.Second,
		rejoinMin:      100 * time.Millisecond,
		rejoinMax:      5 * time.Second,
	}
	f.find = func() (string, error) { return findBinary(f.opts.Binary, homebrewPlaces) }
	// Not the gateway's environment: go-librespot gets what a program needs to find its libraries and its home, and
	// none of whatever else the gateway was started with.
	for _, k := range []string{"PATH", "HOME", "USER", "LOGNAME", "TMPDIR", "LANG"} {
		if v, ok := os.LookupEnv(k); ok {
			f.env = append(f.env, k+"="+v)
		}
	}
	post := func(path string, body any) func() error {
		return func() error { return f.post(path, body) }
	}
	controls := streamer.Controls{
		Play:  post("/player/resume", nil),
		Pause: post("/player/pause", nil),
		Stop:  post("/player/stop", nil),
		Next:  post("/player/next", struct{}{}),
		Prev:  post("/player/prev", struct{}{}),
		Seek: func(to time.Duration) error {
			return f.post("/player/seek", map[string]int64{"position": to.Milliseconds()})
		},
	}
	f.b = newBridge(cfg.Sink, cfg.Logf, controls, controls.Pause)
	f.b.where = f.position
	return f
}

// refusedText is the status while Spotify refuses the account's audio keys (code 1): Spotify's own decision, made
// for some accounts (Family and Duo members above all) towards every third-party player.
const refusedText = "Spotify refused to play this account's tracks here (it does so for some accounts, often on Family or Duo plans). Play from the Spotify app over AirPlay to “odx” instead, or sign in with another account"

func (f *Frontend) ID() string   { return "spotify" }
func (f *Frontend) Name() string { return "Spotify Connect" }

// Status is "playing" with the track while Spotify sounds through the hub, else the supervisor's own state.
func (f *Frontend) Status() streamer.Status {
	f.mu.Lock()
	st := f.st
	f.mu.Unlock()
	if st.State == "ready" {
		if title, playing := f.b.nowPlaying(); playing {
			return streamer.Status{State: "playing", Detail: title}
		}
		if f.b.isRefused() {
			return streamer.Status{State: "error", Detail: refusedText}
		}
	}
	return st
}

func (f *Frontend) setStatus(state, detail string) {
	f.mu.Lock()
	f.st = streamer.Status{State: state, Detail: detail}
	f.mu.Unlock()
}

// Run keeps go-librespot running until ctx is cancelled: it waits for the program to be installed, restarts it with
// a growing pause when it stops, and takes it and anything it started down with it on the way out.
func (f *Frontend) Run(ctx context.Context) error {
	if f.cfg.DataDir == "" || f.cfg.Sink == nil {
		err := errors.New("spotify: no data directory or no sink")
		f.setStatus("error", err.Error())
		return err
	}
	dir := filepath.Join(f.cfg.DataDir, "spotify")
	fail := func(err error) error {
		f.setStatus("error", err.Error())
		return fmt.Errorf("spotify: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fail(err)
	}
	if err := lockDown(dir); err != nil {
		return fail(err)
	}
	fifoPath := filepath.Join(dir, "audio.fifo")
	if f.openPipe == nil {
		f.openPipe = openFIFO
	}
	pipe, err := f.startPump(fifoPath)
	if err != nil {
		return fail(err)
	}
	defer func() {
		f.b.reset()
		if pipe != nil {
			pipe.stop()
		}
	}()

	backoff, pipeBackoff := f.backoffMin, f.backoffMin
	// pipeFailed says so, waits, and opens the pipe again. It is called while no go-librespot runs: the pump of a
	// new pipe starts on a frame boundary only if nothing is writing to it (bridge.realign).
	pipeFailed := func(why error) {
		if pipe != nil {
			pipe.stop()
			pipe = nil
		}
		for ctx.Err() == nil {
			f.cfg.Logf("spotify: the audio pipe failed (%v); opening it again in %v", why, pipeBackoff)
			f.setStatus("error", fmt.Sprintf("The audio pipe failed (%v); opening it again in %v", why, pipeBackoff))
			sleep(ctx, pipeBackoff)
			pipeBackoff = min(pipeBackoff*2, f.backoffMax)
			if ctx.Err() != nil {
				return
			}
			if pipe, why = f.startPump(fifoPath); why == nil {
				f.cfg.Logf("spotify: the audio pipe is open again")
				return
			}
		}
	}
	for ctx.Err() == nil {
		if pipe == nil {
			break // only when ctx ended inside pipeFailed
		}
		if pipe.ended() { // between two lives of go-librespot
			pipeFailed(pipe.err)
			continue
		}
		bin, err := f.find()
		if err != nil {
			f.setStatus("error", err.Error())
			sleep(ctx, f.findRetry)
			continue
		}
		f.setStatus("starting", "Starting go-librespot")
		started := time.Now()
		// One life of go-librespot, ended early if the pipe's reader fails under it: what it has written can no
		// longer be counted, so it is not left to write on to a reader that would join it mid-frame.
		runCtx, endRun := context.WithCancel(ctx)
		go func(p *pipePump) {
			select {
			case <-p.done:
				endRun()
			case <-runCtx.Done():
			}
		}(pipe)
		err = f.runOnce(runCtx, bin, dir, fifoPath)
		endRun()
		if ctx.Err() != nil {
			break
		}
		if time.Since(started) >= f.stableAfter {
			backoff, pipeBackoff = f.backoffMin, f.backoffMin
		}
		if pipe.ended() {
			pipeFailed(pipe.err)
			continue
		}
		f.cfg.Logf("spotify: go-librespot stopped (%v); starting it again in %v", err, backoff)
		f.setStatus("error", fmt.Sprintf("go-librespot stopped (%v); starting it again in %v", err, backoff))
		sleep(ctx, backoff)
		backoff = min(backoff*2, f.backoffMax)
	}
	return nil
}

// pipePump is the audio pipe open for reading and the pump that reads it.
type pipePump struct {
	file *os.File
	done chan struct{} // closed when the pump has returned
	err  error         // why, once done is closed: nil when the pipe was closed under it
}

// startPump opens the pipe and starts carrying what is written to it to the hub.
func (f *Frontend) startPump(path string) (*pipePump, error) {
	file, err := f.openPipe(path)
	if err != nil {
		return nil, err
	}
	p := &pipePump{file: file, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		p.err = f.b.pump(file)
	}()
	return p, nil
}

// ended reports whether the pump has returned, which it does by itself only when reading the pipe failed.
func (p *pipePump) ended() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *pipePump) stop() {
	_ = p.file.Close()
	<-p.done
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// runOnce is one life of go-librespot: one left by a gateway that died is stopped, config written, process started in
// its own process group with a lifeline to this one, events followed until it exits or ctx is cancelled. It returns
// why the process is no longer running; nothing of it is left behind.
func (f *Frontend) runOnce(ctx context.Context, bin, dir, fifoPath string) error {
	f.reapStale(bin, dir)
	// Nothing is writing to the pipe now: what a go-librespot that died left in it, part of a frame included, goes.
	f.b.fresh()
	iface, err := f.ifaceFor(f.cfg.Host)
	if err != nil {
		return err
	}
	port, err := freePort()
	if err != nil {
		return err
	}
	conf := renderConfig(settings{Name: f.cfg.Name, Interface: iface, FIFO: fifoPath, Port: port, Lossless: f.opts.Lossless})
	if err := os.WriteFile(filepath.Join(dir, "config.yml"), []byte(conf), 0o600); err != nil {
		return err
	}
	if err := lockDown(dir); err != nil {
		return err
	}

	// umask 077 so that what go-librespot creates (its credential cache above all) is private from the first byte;
	// exec so the shell is replaced and the process we hold is go-librespot itself.
	cmd := exec.Command("/bin/sh", "-c", `umask 077; exec "$0" "$@"`, bin, "--config_dir", dir)
	cmd.Dir = dir
	cmd.Env = f.env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // its own group: one signal reaches all it started
	out := &lineLog{logf: f.cfg.Logf}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = time.Second // a child of its holding the output open must not hold up Wait
	if err := cmd.Start(); err != nil {
		return err
	}
	pgid := cmd.Process.Pid
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	pidPath := filepath.Join(dir, pidFile)
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(pgid)), 0o600); err != nil {
		f.cfg.Logf("spotify: could not note go-librespot's pid: %v", err)
	}
	defer os.Remove(pidPath)
	release, err := lifeline(pgid, f.killAfter)
	if err != nil { // not run unguarded: a gateway that died would leave it advertising
		f.terminate(pgid, exited)
		return fmt.Errorf("its lifeline: %w", err)
	}
	defer release()

	api := &apiClient{base: fmt.Sprintf("http://127.0.0.1:%d", port), http: &http.Client{Timeout: 5 * time.Second}}
	f.api.Store(api)
	evCtx, stopEvents := context.WithCancel(ctx)
	evErr := make(chan error, 1)
	go func() { evErr <- f.follow(evCtx, api, dir) }()

	var why error
	select {
	case why = <-exited:
	case why = <-evErr: // its API never answered: a process that is no use; replace it
		evErr <- nil
		f.terminate(pgid, exited)
	case <-ctx.Done():
		f.terminate(pgid, exited)
		why = ctx.Err()
	}
	stopEvents()
	<-evErr
	f.api.Store(nil)
	f.b.reset()
	_ = syscall.Kill(-pgid, syscall.SIGKILL) // whatever it started and left behind
	_ = lockDown(dir)
	if why == nil {
		why = errors.New("it exited")
	}
	if last := out.last(); last != "" && ctx.Err() == nil {
		why = fmt.Errorf("%w: %s", why, last)
	}
	return why
}

// pidFile, in DataDir/spotify, holds the pid of the go-librespot this gateway runs, for the gateway after it.
const pidFile = "go-librespot.pid"

// lifeline ties the process group pgid to this process: a small watcher reads a pipe whose only writing end this
// process holds, and when that end closes, as it does however this process ends (kill -9, a panic, launchd's
// SIGKILL), it stops the group, SIGTERM and after grace SIGKILL. The gateway's own stopping of go-librespot needs
// the gateway to be running; this does not. The watcher is in a process group of its own, so that whatever takes the
// gateway's group down leaves it to do this. release ends the watcher without it doing anything, and is called once
// the group is known to be gone.
func lifeline(pgid int, grace time.Duration) (release func(), err error) {
	r, w, err := os.Pipe() // close-on-exec: go-librespot and every other child are without the writing end
	if err != nil {
		return nil, err
	}
	// "kill -s TERM --", not "kill -TERM --": dash, which is /bin/sh on Debian and its kin, takes the second form's
	// "--" for the process to signal and stops nothing (seen 2026-12-05 in a Debian container).
	const script = `/bin/cat >/dev/null; kill -s TERM -- "-$1" 2>/dev/null; /bin/sleep "$2"; kill -s KILL -- "-$1" 2>/dev/null`
	cmd := exec.Command("/bin/sh", "-c", script, "odx-spotify-lifeline",
		strconv.Itoa(pgid), strconv.FormatFloat(grace.Seconds(), 'f', 3, 64))
	cmd.Stdin = r
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = cmd.Start()
	_ = r.Close()
	if err != nil {
		_ = w.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // before the pipe closes: it must not act on a group that is gone
		_ = w.Close()
		_ = cmd.Wait()
	}, nil
}

// reapStale stops the go-librespot an earlier gateway left running, if the pidfile names one: it would go on
// advertising the device and holding this directory beside the one about to be started. The pid is only a number
// someone wrote once, so the process that has it now is stopped only if its command line is go-librespot's with
// this directory, exactly as runOnce starts it.
func (f *Frontend) reapStale(bin, dir string) {
	path := filepath.Join(dir, pidFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	defer os.Remove(path)
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 || pid == os.Getpid() || !isOurSidecar(pid, bin, dir) {
		return
	}
	f.cfg.Logf("spotify: stopping the go-librespot an earlier gateway left running (pid %d)", pid)
	target := pid
	if pgid, err := syscall.Getpgid(pid); err == nil && pgid == pid { // as we start it: its group with it
		target = -pid
	}
	_ = syscall.Kill(target, syscall.SIGTERM)
	if !waitGone(pid, f.killAfter) && isOurSidecar(pid, bin, dir) {
		_ = syscall.Kill(target, syscall.SIGKILL)
		if !waitGone(pid, f.killAfter) {
			f.cfg.Logf("spotify: the go-librespot left running (pid %d) did not stop", pid)
		}
	}
}

// isOurSidecar reports whether pid is a go-librespot started with dir as its config directory: its command line, as
// ps shows it, is "<program> --config_dir <dir>" and the program is bin or is called go-librespot.
func isOurSidecar(pid int, bin, dir string) bool {
	out, err := exec.Command("/bin/ps", "-ww", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	if err != nil { // no such process
		return false
	}
	prog, ok := strings.CutSuffix(strings.TrimSpace(string(out)), " --config_dir "+dir)
	return ok && (prog == bin || filepath.Base(prog) == "go-librespot")
}

// waitGone waits up to d for pid to no longer exist.
func waitGone(pid int, d time.Duration) bool {
	for deadline := time.Now().Add(d); ; time.Sleep(20 * time.Millisecond) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// terminate stops the process group: SIGTERM (go-librespot shuts down cleanly on it), SIGKILL if that is not enough.
func (f *Frontend) terminate(pgid int, exited <-chan error) {
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	t := time.NewTimer(f.killAfter)
	defer t.Stop()
	select {
	case <-exited:
	case <-t.C:
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		<-exited
	}
}

func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// follow joins go-librespot's event stream and feeds the bridge until ctx ends, rejoining if the stream drops. It
// returns an error only when the API has not answered connectTimeout after the start.
func (f *Frontend) follow(ctx context.Context, api *apiClient, dir string) error {
	deadline := time.Now().Add(f.connectTimeout)
	rejoin := f.rejoinMin
	for ctx.Err() == nil {
		dialCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		conn, _, err := websocket.Dial(dialCtx, "ws"+strings.TrimPrefix(api.base, "http")+"/events", nil)
		cancel()
		if err != nil {
			if time.Now().After(deadline) {
				return fmt.Errorf("its API did not answer within %v", f.connectTimeout)
			}
			sleep(ctx, 100*time.Millisecond)
			continue
		}
		conn.SetReadLimit(4 << 20) // "cluster" events carry every device of the account
		var st apiStatus
		if found, err := api.get(ctx, "/status", &st); err != nil {
			f.cfg.Logf("spotify: go-librespot's status: %v", err)
		} else if found {
			f.b.sync(st)
		}
		f.setStatus("ready", fmt.Sprintf("Visible in Spotify's device list as “%s”", f.cfg.Name))
		joined := time.Now()
		for {
			_, msg, err := conn.Read(ctx)
			if err != nil {
				break
			}
			var ev struct {
				Type string          `json:"type"`
				Data json.RawMessage `json:"data"`
			}
			if json.Unmarshal(msg, &ev) != nil {
				continue
			}
			if ev.Type == "active" { // a Spotify app has just logged in to it: the credential cache was written
				_ = lockDown(dir)
			}
			f.b.handle(ev.Type, ev.Data)
		}
		_ = conn.CloseNow()
		if ctx.Err() != nil {
			break
		}
		// The stream dropped with the process still there: without events the session cannot be trusted.
		f.b.reset()
		f.setStatus("starting", "Reconnecting to go-librespot")
		// A stream that is accepted and dropped at once would otherwise be rejoined as fast as the machine can.
		if time.Since(joined) >= f.stableAfter {
			rejoin = f.rejoinMin
		}
		sleep(ctx, rejoin)
		rejoin = min(rejoin*2, f.rejoinMax)
		deadline = time.Now().Add(f.connectTimeout)
	}
	return nil
}

// apiClient talks to one running go-librespot's HTTP API (its api-spec.yml), on 127.0.0.1 only.
type apiClient struct {
	base string
	http *http.Client
}

func (a *apiClient) get(ctx context.Context, path string, into any) (found bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.base+path, nil)
	if err != nil {
		return false, err
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, json.NewDecoder(resp.Body).Decode(into)
	case http.StatusNoContent: // no Spotify session
		return false, nil
	}
	return false, fmt.Errorf("GET %s: %s", path, resp.Status)
}

// position asks the running go-librespot how far into the current track it is.
func (f *Frontend) position() (time.Duration, bool) {
	api := f.api.Load()
	if api == nil {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var st apiStatus
	if found, err := api.get(ctx, "/status", &st); err != nil || !found || st.Track == nil {
		return 0, false
	}
	return ms(st.Track.Position), true
}

// post sends one player command to the running go-librespot.
func (f *Frontend) post(path string, body any) error {
	api := f.api.Load()
	if api == nil {
		return errors.New("spotify: go-librespot is not running")
	}
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(raw)
	}
	resp, err := api.http.Post(api.base+path, "application/json", rd)
	if err != nil {
		return fmt.Errorf("spotify: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	switch {
	case resp.StatusCode == http.StatusNoContent:
		return errors.New("spotify: no Spotify app is connected")
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("spotify: POST %s: %s", path, resp.Status)
	}
	return nil
}

// lineLog passes go-librespot's output to the gateway's log line by line, and remembers the last line for the
// status when it dies. A line that could carry a credential is withheld whole: the gateway never logs Spotify
// credentials, and does not rely on go-librespot never printing one.
type lineLog struct {
	logf func(format string, args ...any)
	mu   sync.Mutex
	buf  []byte
	tail string
}

func (l *lineLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf = append(l.buf, p...)
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimSpace(string(l.buf[:i]))
		l.buf = l.buf[i+1:]
		switch {
		case line == "":
		case sensitive(line):
			l.logf("go-librespot: (a line that mentions credentials was withheld)")
		default:
			l.tail = line
			l.logf("go-librespot: %s", line)
		}
	}
	if len(l.buf) > 64<<10 { // not a line
		l.buf = l.buf[:0]
	}
	return len(p), nil
}

func (l *lineLog) last() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.tail
}

func sensitive(line string) bool {
	line = strings.ToLower(line)
	for _, word := range []string{"token", "password", "secret", "credential", "blob", "authorization", "bearer"} {
		if strings.Contains(line, word) {
			return true
		}
	}
	return false
}
