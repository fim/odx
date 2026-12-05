// Package deploy holds the installer (install.sh); this file tests its guards against a fake gateway.
package deploy

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

// fakeGateway answers the GETs the installer's guards make. A path with no body set answers as an idle gateway; a
// status set for a path answers that status.
type fakeGateway struct {
	mu     sync.Mutex
	body   map[string]string
	status map[string]int
	srv    *httptest.Server
}

var idle = map[string]string{
	"/api/state":    `{"connected":true,"volumeDb":-30,"peq":[],"blind":false}`,
	"/api/compare":  `{"active":null,"comparisons":[]}`,
	"/api/play":     `{"active":null,"signals":[]}`,
	"/api/streamer": `{"enabled":true,"frontends":[]}`,
	"/api/measure":  `{"connected":false,"maxSweepDb":-20,"measurements":[{"id":"m1","name":"a \"running\":true name"}],"running":false,"setup":false,"stage":""}`,
	"/api/live":     `{"capture":true,"music":false,"streamer":false}`,
}

func newFakeGateway(t *testing.T) *fakeGateway {
	t.Helper()
	f := &fakeGateway{body: map[string]string{}, status: map[string]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		body, set := f.body[r.URL.Path]
		status := f.status[r.URL.Path]
		f.mu.Unlock()
		if !set {
			body = idle[r.URL.Path]
		}
		if status == 0 && body == "" {
			status = http.StatusNotFound
		}
		if status != 0 {
			w.WriteHeader(status)
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGateway) set(path, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.body[path] = body
}

// script reads install.sh, so the test's cached result is not reused once the script changes (go test tracks the
// files a test opens, not the ones a command it runs does).
func script(t *testing.T) {
	t.Helper()
	if _, err := os.ReadFile("install.sh"); err != nil {
		t.Fatal(err)
	}
}

// check runs the installer's guards alone (install.sh --check) against url and returns its exit code and output.
func check(t *testing.T, url string, env ...string) (int, string) {
	t.Helper()
	script(t)
	cmd := exec.Command("sh", "install.sh", "--check")
	cmd.Env = append(append(os.Environ(), "ODX_INSTALL_GATEWAY="+url, "ODX_INSTALL_TIMEOUT=1", "ODX_FORCE_INSTALL=0"), env...)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0, string(out)
	}
	ee, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("install.sh --check: %v\n%s", err, out)
	}
	return ee.ExitCode(), string(out)
}

func TestInstallGuardsLetAnIdleGatewayAndAFirstInstallThrough(t *testing.T) {
	f := newFakeGateway(t)
	if code, out := check(t, f.srv.URL); code != 0 {
		t.Fatalf("an idle gateway: exit %d\n%s", code, out)
	}
	// Nothing listening on the port: a first install.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	free := "http://" + l.Addr().String()
	l.Close()
	if code, out := check(t, free); code != 0 {
		t.Fatalf("nothing listening: exit %d\n%s", code, out)
	}
	// A gateway from before the streamer and the live page: those answer 404, which is not something in progress.
	f.mu.Lock()
	f.status["/api/streamer"], f.status["/api/live"] = 404, 404
	f.mu.Unlock()
	if code, out := check(t, f.srv.URL); code != 0 {
		t.Fatalf("an older gateway: exit %d\n%s", code, out)
	}
	// A live measurement that has ended is still listed; it is not in progress.
	f.set("/api/live", `{"capture":true,"music":false,"session":{"id":"live-1","running":false,"title":"x"},"streamer":false}`)
	f.mu.Lock()
	delete(f.status, "/api/live")
	f.mu.Unlock()
	if code, out := check(t, f.srv.URL); code != 0 {
		t.Fatalf("an ended live measurement: exit %d\n%s", code, out)
	}
}

// Everything a restart would cut off refuses the install (exit 3), and says what; ODX_FORCE_INSTALL=1 overrides.
func TestInstallGuardsRefuseWhileSomethingIsInProgress(t *testing.T) {
	for name, c := range map[string]struct{ path, body, says string }{
		"a comparison":       {"/api/compare", `{"active":{"id":"cmp-7","mode":"blind"},"comparisons":[]}`, "comparison cmp-7"},
		"a playback":         {"/api/play", `{"active":{"id":"play-3","kind":"noise"},"signals":[]}`, "playback play-3"},
		"music":              {"/api/streamer", `{"enabled":true,"session":{"source":"airplay","title":"x"}}`, "from airplay"},
		"a sweep":            {"/api/measure", `{"connected":true,"maxSweepDb":-20,"measurements":[],"running":true,"setup":true,"stage":"chirp"}`, "sweep"},
		"a live measurement": {"/api/live", `{"capture":true,"music":true,"session":{"id":"live-2","running":true,"title":"x"},"streamer":false}`, "live measurement live-2"},
		"an automatic run":   {"/api/state", `{"connected":true,"activity":{"kind":"auto","id":"auto-1","stage":"sweep","startedAt":"2026-11-14T10:00:00Z"},"blind":false}`, "auto"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGateway(t)
			f.set(c.path, c.body)
			code, out := check(t, f.srv.URL)
			if code != 3 || !strings.Contains(out, c.says) || !strings.Contains(out, "ODX_FORCE_INSTALL=1") {
				t.Fatalf("exit %d, want 3 naming %q:\n%s", code, c.says, out)
			}
			if code, out := check(t, f.srv.URL, "ODX_FORCE_INSTALL=1"); code != 0 {
				t.Fatalf("forced: exit %d\n%s", code, out)
			}
		})
	}
}

// A gateway that holds the port and does not answer in time may be busy with exactly what must not be cut off: the
// install is refused (the guards used to read no answer as nothing in progress). So is one that answers an error.
func TestInstallGuardsFailClosedWhenTheGatewayDoesNotAnswer(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var held []net.Conn
	var mu sync.Mutex
	go func() { // accepts, and never answers
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, c)
			mu.Unlock()
		}
	}()
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range held {
			c.Close()
		}
	}()
	code, out := check(t, "http://"+l.Addr().String())
	if code != 3 || !strings.Contains(out, "did not answer") {
		t.Fatalf("a gateway that does not answer: exit %d\n%s", code, out)
	}
	if code, out := check(t, "http://"+l.Addr().String(), "ODX_FORCE_INSTALL=1"); code != 0 {
		t.Fatalf("forced: exit %d\n%s", code, out)
	}

	f := newFakeGateway(t)
	f.mu.Lock()
	f.status["/api/compare"] = 500
	f.mu.Unlock()
	if code, out := check(t, f.srv.URL); code != 3 || !strings.Contains(out, "500") {
		t.Fatalf("a gateway answering 500: exit %d\n%s", code, out)
	}
	// Something that is not an odx gateway holds the port.
	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	if code, out := check(t, other.URL); code != 3 {
		t.Fatalf("another service on the port: exit %d\n%s", code, out)
	}
}

// needsMac skips a test of the macOS half of the installer where it cannot run: it edits the agent's plist with
// plutil, which only macOS has. The Linux half is tested everywhere (install_systemd_test.go).
func needsMac(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("the launchd half of the installer needs macOS's plutil")
	}
}

// install runs the whole installer with go and launchctl replaced by stand-ins (the build runs onBuild, a shell
// line) and HOME in a temporary directory. It returns the exit code, the output, the launchctl calls made and HOME.
func install(t *testing.T, url, onBuild string) (int, string, string, string) {
	t.Helper()
	return installIn(t, t.TempDir(), url, onBuild)
}

// installIn is install with HOME at home, which the test may have filled first.
func installIn(t *testing.T, home, url, onBuild string, extra ...string) (int, string, string, string) {
	t.Helper()
	needsMac(t)
	return installOn(t, "Darwin", home, url, onBuild, extra...)
}

// installOn runs the installer as on the system named (uname's "Darwin" or "Linux"), with the commands that build,
// and that start and stop services, replaced by stand-ins. The calls returned are launchctl's arguments, a line a
// call, and systemctl's with "systemctl" before them. The stand-in systemctl fails when ODX_TEST_SYSTEMCTL_FAILS is
// set, and loginctl answers that lingering is off unless ODX_TEST_LINGER says "yes".
func installOn(t *testing.T, system, home, url, onBuild string, extra ...string) (int, string, string, string) {
	t.Helper()
	script(t)
	if _, err := os.ReadFile("odx.service"); err != nil { // read, so a changed template is not a cached result
		t.Fatal(err)
	}
	bin := t.TempDir()
	calls := filepath.Join(bin, "launchctl.calls")
	for name, script := range map[string]string{
		// go build -o OUT ./cmd/odx
		"go":        "#!/bin/sh\n" + onBuild + "\necho built > \"$3\"\n",
		"launchctl": "#!/bin/sh\necho \"$@\" >> " + calls + "\n",
		"systemctl": "#!/bin/sh\n[ -z \"${ODX_TEST_SYSTEMCTL_FAILS:-}\" ] || { echo 'Failed to connect to bus: No medium found' >&2; exit 1; }\necho \"systemctl $@\" >> " + calls + "\n",
		"loginctl":  "#!/bin/sh\necho \"Linger=${ODX_TEST_LINGER:-no}\"\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// ODX_TEST_PATH replaces the system's directories on the PATH (a test of a machine that lacks a program).
	systemPath := "/usr/bin:/bin:/usr/sbin:/sbin"
	for _, e := range extra {
		if v, ok := strings.CutPrefix(e, "ODX_TEST_PATH="); ok {
			systemPath = v
		}
	}
	env := []string{"HOME=" + home, "PATH=" + bin + ":" + systemPath, "ODX_INSTALL_OS=" + system, "ODX_INSTALL_GATEWAY=" + url, "ODX_INSTALL_TIMEOUT=1", "ODX_INSTALL_NO_CHECK=1"}
	if slices.ContainsFunc(extra, func(e string) bool { return strings.HasPrefix(e, "ODX_INSTALL_CHECK_WAIT=") }) {
		env = env[:len(env)-1] // the test runs the after-install check
	}
	env = append(env, extra...)
	// The stand-ins must be the ones found: the real launchctl or systemctl would restart the gateway this machine
	// runs.
	for _, name := range []string{"go", "launchctl", "systemctl", "loginctl"} {
		which := exec.Command("sh", "-c", "command -v "+name)
		which.Env = env
		if got, err := which.Output(); err != nil || strings.TrimSpace(string(got)) != filepath.Join(bin, name) {
			t.Fatalf("%s resolves to %q (%v), not the stand-in; not running the installer", name, got, err)
		}
	}
	cmd := exec.Command("sh", "install.sh")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("install.sh: %v\n%s", err, out)
		}
		code = ee.ExitCode()
	}
	made, _ := os.ReadFile(calls)
	return code, string(out), string(made), home
}

// The guards are checked again after the build, immediately before the restart: a comparison started while the build
// ran is not restarted under, and the installed binary stays the one that is running.
func TestInstallChecksAgainAfterTheBuild(t *testing.T) {
	f := newFakeGateway(t)
	flag := filepath.Join(t.TempDir(), "started")
	// The stand-in build "takes a while": a comparison starts during it.
	code, out, calls, home := installWith(t, f, flag)
	if code != 3 || !strings.Contains(out, "comparison cmp-9") {
		t.Fatalf("exit %d, want 3 for the comparison started during the build:\n%s", code, out)
	}
	if calls != "" {
		t.Fatalf("the gateway was restarted under it: launchctl %s", calls)
	}
	binDir := filepath.Join(home, ".local", "bin")
	if _, err := os.Stat(filepath.Join(binDir, "odx")); !os.IsNotExist(err) {
		t.Fatalf("a refused install replaced the installed binary (%v)", err)
	}
	if left, _ := filepath.Glob(filepath.Join(binDir, "odx.*")); len(left) != 0 {
		t.Fatalf("a refused install left %v", left)
	}

	// With nothing in progress the same run installs: the binary is in place and the agent restarted.
	f2 := newFakeGateway(t)
	code, out, calls, home = install(t, f2.srv.URL, ":")
	if code != 0 || !strings.Contains(calls, "bootout") || !strings.Contains(calls, "bootstrap") {
		t.Fatalf("an install with nothing in progress: exit %d, launchctl %q\n%s", code, calls, out)
	}
	if b, _ := os.ReadFile(filepath.Join(home, ".local", "bin", "odx")); string(b) != "built\n" {
		t.Fatalf("the installed binary: %q", b)
	}
	if left, _ := filepath.Glob(filepath.Join(home, ".local", "bin", "odx.*")); len(left) != 0 {
		t.Fatalf("an install left %v", left)
	}
}

// installWith runs the installer against f with a build during which a comparison starts (the stand-in build touches
// flag, and f answers an active comparison once flag exists).
func installWith(t *testing.T, f *fakeGateway, flag string) (int, string, string, string) {
	t.Helper()
	f.srv.Config.Handler = startsAComparisonOnce(flag, f.srv.Config.Handler)
	return install(t, f.srv.URL, "touch "+flag)
}

// startsAComparisonOnce is a gateway that answers as inner does until the file flag exists, and from then on has a
// comparison in progress.
func startsAComparisonOnce(flag string, inner http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := os.Stat(flag); err == nil && r.URL.Path == "/api/compare" {
			_, _ = w.Write([]byte(`{"active":{"id":"cmp-9","mode":"ab"},"comparisons":[]}`))
			return
		}
		inner.ServeHTTP(w, r)
	})
}
