package gateway_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/fir/firtest"
	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/unit"
	"github.com/fim/odx/internal/writes"
)

type harness struct {
	t    *testing.T
	unit *fakeUnit
	gw   *gateway.Gateway
	http *httptest.Server
	// stop ends the gateway and its HTTP server, as a restart would; the test's cleanup calls it too.
	stop func()
}

func start(t *testing.T) *harness {
	t.Helper()
	return startWith(t, newFakeUnit(t), gateway.Config{})
}

// startWith starts a gateway that allows every class of write: most tests are about what a write does.
func startWith(t *testing.T, fu *fakeUnit, cfg gateway.Config) *harness {
	t.Helper()
	return startWrites(t, fu, cfg, writes.All())
}

// startWrites starts a gateway that allows the classes of writes in allowed (writes_test.go).
func startWrites(t *testing.T, fu *fakeUnit, cfg gateway.Config, allowed writes.Set) *harness {
	t.Helper()
	cfg.Writes = allowed
	cfg.RPCURL = fu.URL()
	cfg.Limits = unit.Limits{MaxVolumeDB: -10}
	cfg.CallTimeout = 2 * time.Second
	if cfg.Backoff == 0 {
		cfg.Backoff = 50 * time.Millisecond
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	// The server starts first, so the gateway knows the URL a fake streamer fetches its files from.
	var handler atomic.Pointer[http.Handler]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { (*handler.Load()).ServeHTTP(w, r) }))
	if cfg.PlaybackBaseURL == "" {
		cfg.PlaybackBaseURL = srv.URL
	}
	gw := gateway.New(cfg)
	gh := gw.Handler()
	handler.Store(&gh)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { gw.Run(ctx); close(done) }()
	h := &harness{t: t, unit: fu, gw: gw, http: srv}
	var once sync.Once
	h.stop = func() { once.Do(func() { h.http.Close(); cancel(); <-done }) }
	t.Cleanup(h.stop)
	h.waitFor(func(s gateway.Snapshot) bool { return s.Connected && len(s.Profiles) > 0 })
	return h
}

// waitFor polls the gateway snapshot until cond holds. The bound only catches a condition that never comes: a
// loaded -race run (the whole suite at once) can take seconds over what takes milliseconds alone.
func (h *harness) waitFor(cond func(gateway.Snapshot) bool) gateway.Snapshot {
	h.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		s := h.gw.Snapshot()
		if cond(s) {
			return s
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("condition not met; snapshot = %+v", s)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (h *harness) do(method, path, body string) (int, map[string]any) {
	h.t.Helper()
	return h.doWith(method, path, body, map[string]string{"Content-Type": "application/json"})
}

func (h *harness) doWith(method, path, body string, headers map[string]string) (int, map[string]any) {
	h.t.Helper()
	req, _ := http.NewRequest(method, h.http.URL+path, strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	b, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(b, &out)
	return resp.StatusCode, out
}

func TestStateLoadedOnConnect(t *testing.T) {
	h := start(t)
	code, s := h.do("GET", "/api/state", "")
	if code != 200 {
		t.Fatalf("status %d", code)
	}
	if s["connected"] != true || s["volumeDb"] != -32.5 || s["muted"] != false || s["source"] != "optical1" {
		t.Fatalf("state = %v", s)
	}
	if s["profile"] != "tweeter_protected_allpass" || s["bypassed"] != false || s["maxVolumeDb"] != -10.0 {
		t.Fatalf("profile/limits = %v", s)
	}
	if n := len(s["profiles"].([]any)); n != 3 {
		t.Fatalf("profiles = %v", s["profiles"])
	}
	if len(s["delays"].([]any)) != 8 || len(s["trims"].([]any)) != 8 {
		t.Fatalf("delays/trims = %v / %v", s["delays"], s["trims"])
	}
}

func TestVolumeAbsoluteAndDelta(t *testing.T) {
	h := start(t)
	code, out := h.do("POST", "/api/volume", `{"db":-30.2}`)
	if code != 200 || out["volumeDb"] != -30.0 {
		t.Fatalf("absolute: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.VolumeDB == -30 })
	code, out = h.do("POST", "/api/volume", `{"delta":1.5}`)
	if code != 200 || out["volumeDb"] != -28.5 {
		t.Fatalf("delta: %d %v", code, out)
	}
	got := h.unit.calls("Mixer.setPlaybackChVolDBJSON")
	if strings.Join(got, " ") != `["Master",0,-30] ["Master",0,-28.5]` {
		t.Fatalf("calls = %v", got)
	}
}

func TestVolumeCeilingRefusedAndNotSent(t *testing.T) {
	h := start(t)
	code, out := h.do("POST", "/api/volume", `{"db":-5}`)
	if code != http.StatusUnprocessableEntity || !strings.Contains(out["error"].(string), "ceiling") {
		t.Fatalf("got %d %v", code, out)
	}
	if n := len(h.unit.calls("Mixer.setPlaybackChVolDBJSON")); n != 0 {
		t.Fatalf("%d volume calls sent", n)
	}
	if code, _ := h.do("POST", "/api/volume", `{}`); code != 400 {
		t.Fatalf("empty body: %d", code)
	}
	if code, _ := h.do("POST", "/api/volume", `{"db":-30,"delta":1}`); code != 400 {
		t.Fatalf("both fields: %d", code)
	}
}

func TestMuteToggle(t *testing.T) {
	h := start(t)
	if code, _ := h.do("POST", "/api/mute", `{"toggle":true}`); code != 200 {
		t.Fatalf("toggle: %d", code)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Muted })
	if code, _ := h.do("POST", "/api/mute", `{"muted":false}`); code != 200 {
		t.Fatalf("unmute: %d", code)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return !s.Muted })
	if got := strings.Join(h.unit.calls("Mixer.setPlaybackSwitchJSON"), " "); got != `["Master Mute",1] ["Master Mute",0]` {
		t.Fatalf("calls = %s", got)
	}
}

func TestSourceSwitchUpdatesStateFromPushes(t *testing.T) {
	h := start(t)
	if code, out := h.do("POST", "/api/source", `{"source":"AES-3"}`); code != 200 {
		t.Fatalf("aes: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Source == unit.AES })
	if code, _ := h.do("POST", "/api/source", `{"source":"setup"}`); code != 400 {
		t.Fatalf("setup accepted: %d", code)
	}
	if got := h.unit.calls("Mixer.setSwitchJSON"); len(got) != 1 || got[0] != `["Control",8]` {
		t.Fatalf("calls = %v", got)
	}
}

func TestEventsStreamSnapshots(t *testing.T) {
	h := start(t)
	resp, err := http.Get(h.http.URL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type %q", ct)
	}
	events := make(chan map[string]any, 16)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var m map[string]any
				if json.Unmarshal([]byte(data), &m) == nil {
					events <- m
				}
			}
		}
	}()
	first := <-events
	if first["volumeDb"] != -32.5 {
		t.Fatalf("first event = %v", first)
	}
	h.unit.mu.Lock()
	h.unit.elements["Master"]["playbackVolumes"].([]any)[0].(map[string]any)["dB"] = -40.0
	h.unit.mu.Unlock()
	h.unit.pushElement("Master") // as if someone turned the knob
	deadline := time.After(3 * time.Second)
	for {
		select {
		case e := <-events:
			if e["volumeDb"] == -40.0 {
				return
			}
		case <-deadline:
			t.Fatal("no event with the knob change")
		}
	}
}

func TestProfileSelectReloadsOnPush(t *testing.T) {
	h := start(t)
	if code, out := h.do("POST", "/api/profile", `{"name":"listening room","bypass":true}`); code != 200 {
		t.Fatalf("select: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Profile == "listening room" && s.Bypassed })
	code, out := h.do("POST", "/api/profile", `{"name":"nope"}`)
	if code != http.StatusNotFound || !strings.Contains(out["error"].(string), "no profile named") {
		t.Fatalf("unknown profile: %d %v", code, out)
	}
	if code, _ := h.do("POST", "/api/profile/rename", `{"from":"listening room","to":"x/y"}`); code != 400 {
		t.Fatalf("bad rename accepted: %d", code)
	}
	if code, _ := h.do("POST", "/api/profile/delete", `{"name":"headphones"}`); code != 400 {
		t.Fatalf("built-in delete accepted: %d", code)
	}
}

func TestTrimDelayAndPEQ(t *testing.T) {
	h := start(t)
	if code, out := h.do("POST", "/api/trim", `{"channel":2,"db":-1.5}`); code != 200 {
		t.Fatalf("trim: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Trims[2].DB == -1.5 })
	if code, _ := h.do("POST", "/api/trim", `{"channel":2,"muted":true}`); code != 200 {
		t.Fatal("trim mute")
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Trims[2].Muted })
	if code, out := h.do("POST", "/api/delay", `{"channel":1,"samples":96}`); code != 200 {
		t.Fatalf("delay: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Delays[1] == 96 })
	if code, out := h.do("PUT", "/api/peq", `{"bands":[{"Fc":120,"dB":-3,"Q":2}]}`); code != 200 {
		t.Fatalf("peq: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return len(s.PEQ) == 1 && s.PEQ[0].Fc == 120 })
	if code, _ := h.do("PUT", "/api/peq", `{"bands":[{"Fc":1,"dB":0,"Q":1}]}`); code != 400 {
		t.Fatal("invalid band accepted")
	}
}

func TestReconnectsAfterDrop(t *testing.T) {
	h := start(t)
	h.unit.srv.DropClients()
	h.waitFor(func(s gateway.Snapshot) bool { return !s.Connected })
	if code, _ := h.do("POST", "/api/volume", `{"delta":1}`); code != http.StatusServiceUnavailable && code != 200 {
		t.Fatalf("write while reconnecting: %d", code)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Connected && s.Source == unit.Optical1 })
}

func TestOfflineWriteIs503(t *testing.T) {
	gw := gateway.New(gateway.Config{RPCURL: "ws://127.0.0.1:1", Limits: unit.Limits{MaxVolumeDB: -10}, CallTimeout: time.Second, Backoff: time.Hour, Writes: writes.All()})
	srv := httptest.NewServer(gw.Handler())
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/api/volume", "application/json", strings.NewReader(`{"db":-30}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestRapidRelativeStepsAccumulate(t *testing.T) {
	fu := newFakeUnit(t)
	fu.pushDelay = 300 * time.Millisecond // pushes land after all three requests
	h := startWith(t, fu, gateway.Config{})
	for i := 0; i < 3; i++ {
		if code, out := h.do("POST", "/api/volume", `{"delta":1}`); code != 200 {
			t.Fatalf("step %d: %d %v", i, code, out)
		}
	}
	got := h.unit.calls("Mixer.setPlaybackChVolDBJSON")
	if strings.Join(got, " ") != `["Master",0,-31.5] ["Master",0,-30.5] ["Master",0,-29.5]` {
		t.Fatalf("calls = %v", got)
	}
	for i := 0; i < 2; i++ {
		h.do("POST", "/api/mute", `{"toggle":true}`)
	}
	if got := strings.Join(h.unit.calls("Mixer.setPlaybackSwitchJSON"), " "); got != `["Master Mute",1] ["Master Mute",0]` {
		t.Fatalf("toggles = %s", got)
	}
}

func TestWritesRequireJSONAndSameOrigin(t *testing.T) {
	h := start(t)
	if code, _ := h.doWith("POST", "/api/source", `{"source":"aes"}`, map[string]string{"Content-Type": "text/plain"}); code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain write: %d", code)
	}
	if code, _ := h.doWith("POST", "/api/source", `{"source":"aes"}`, map[string]string{"Content-Type": "application/json", "Origin": "https://evil.example"}); code != http.StatusForbidden {
		t.Fatalf("cross-origin write: %d", code)
	}
	host := strings.TrimPrefix(h.http.URL, "http://")
	if code, out := h.doWith("POST", "/api/source", `{"source":"aes"}`, map[string]string{"Content-Type": "application/json", "Origin": "http://" + host}); code != 200 {
		t.Fatalf("same-origin write: %d %v", code, out)
	}
	if n := len(h.unit.calls("Mixer.setSwitchJSON")); n != 1 {
		t.Fatalf("%d source writes reached the unit, want 1", n)
	}
}

func TestProfileOpsNeedAnExistingProfile(t *testing.T) {
	h := start(t)
	for _, req := range []struct{ path, body string }{
		{"/api/profile/delete", `{"name":"ghost"}`},
		{"/api/profile/duplicate", `{"name":"ghost"}`},
		{"/api/profile/rename", `{"from":"ghost","to":"spirit"}`},
		{"/api/profile", `{"name":"listening room","bypass":false}`},
	} {
		code, _ := h.do("POST", req.path, req.body)
		want := http.StatusNotFound
		if req.path == "/api/profile" {
			want = 200
		}
		if code != want {
			t.Errorf("%s %s: %d, want %d", req.path, req.body, code, want)
		}
	}
	if code, _ := h.do("POST", "/api/profile", `{"name":"listening room","bypass":true}`); code != 200 {
		t.Fatal("bypass of a profile with a bypass file refused")
	}
	if code, _ := h.do("POST", "/api/profile", `{"name":"headphones","bypass":true}`); code != http.StatusNotFound {
		t.Fatalf("bypass without a bypass file: %d", code)
	}
}

func TestMissingOptionalServicesDoNotBlockControl(t *testing.T) {
	fu := newFakeUnit(t, "ParaEQServer.getFilters", "FilterManager.getCurrentProfileFirDelays")
	h := startWith(t, fu, gateway.Config{})
	if code, out := h.do("POST", "/api/volume", `{"db":-30}`); code != 200 {
		t.Fatalf("volume with PEQ unavailable: %d %v", code, out)
	}
}

func TestResyncDoesNotOverwriteNewerPush(t *testing.T) {
	fu := newFakeUnit(t)
	h := startWith(t, fu, gateway.Config{Resync: 100 * time.Millisecond})
	fu.mu.Lock()
	fu.getStateDelay = 300 * time.Millisecond
	fu.mu.Unlock()
	time.Sleep(150 * time.Millisecond) // a resync getState is now in flight with Master at -32.5
	ch, unsubscribe := h.gw.Subscribe()
	defer unsubscribe()
	h.do("POST", "/api/volume", `{"db":-20}`)
	seen20 := false
	deadline := time.After(time.Second)
	for {
		select {
		case s := <-ch:
			if s.VolumeDB == -20 {
				seen20 = true
			} else if seen20 {
				t.Fatalf("volume reverted to %v after the -20 push: a stale resync overwrote it", s.VolumeDB)
			}
		case <-deadline:
			if !seen20 {
				t.Fatal("never saw the -20 push")
			}
			return
		}
	}
}

// The delay chosen is read from the log rather than timed: under a loaded -race run a 100 ms retry took over a
// second of wall clock, and a doubling backoff is told apart from a reset one by the delay, not by the machine.
func TestBackoffResetsAfterAHealthySession(t *testing.T) {
	fu := newFakeUnit(t)
	var logs syncBuffer
	h := startWith(t, fu, gateway.Config{Backoff: 100 * time.Millisecond, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	lost := func() []string {
		var out []string
		for _, l := range strings.Split(logs.String(), "\n") {
			if strings.Contains(l, "unit connection lost") {
				out = append(out, l)
			}
		}
		return out
	}
	for i := 0; i < 5; i++ {
		h.waitFor(func(s gateway.Snapshot) bool { return s.Connected }) // a healthy session, serving
		n := len(lost())
		fu.srv.DropClients()
		for deadline := time.Now().Add(30 * time.Second); len(lost()) <= n; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("drop %d: the gateway never saw the connection go; log:\n%s", i, logs.String())
			}
		}
		// Without the reset the retries after each drop would double: 100 ms, 200 ms, 400 ms …
		if l := lost()[n]; !strings.Contains(l, "retry_in=100ms") {
			t.Fatalf("drop %d of a healthy session: %s; backoff is not being reset", i, l)
		}
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Connected })
}

func TestMuteWorksAfterTheUnitClearsItOnASourceSwitch(t *testing.T) {
	fu := newFakeUnit(t)
	fu.unmuteOnSource = 50 * time.Millisecond
	h := startWith(t, fu, gateway.Config{SourceSettle: 150 * time.Millisecond})
	h.do("POST", "/api/mute", `{"muted":true}`)
	h.waitFor(func(s gateway.Snapshot) bool { return s.Muted })
	h.do("POST", "/api/source", `{"source":"aes"}`)
	h.waitFor(func(s gateway.Snapshot) bool { return s.Source == unit.AES && !s.Muted }) // the unit says unmuted
	if code, _ := h.do("POST", "/api/mute", `{"muted":true}`); code != 200 {
		t.Fatal("mute failed")
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Muted })
	if got := strings.Join(h.unit.calls("Mixer.setPlaybackSwitchJSON"), " "); got != `["Master Mute",1] ["Master Mute",0] ["Master Mute",1]` {
		t.Fatalf("mute writes = %s; the second mute must kick the stale ALSA value", got)
	}
}

func TestMuteWhileMutedDoesNotBlip(t *testing.T) {
	h := start(t)
	h.do("POST", "/api/mute", `{"muted":true}`)
	h.waitFor(func(s gateway.Snapshot) bool { return s.Muted })
	h.do("POST", "/api/mute", `{"muted":true}`)
	if got := strings.Join(h.unit.calls("Mixer.setPlaybackSwitchJSON"), " "); got != `["Master Mute",1] ["Master Mute",1]` {
		t.Fatalf("mute writes = %s; re-asserting a real mute must never write 0", got)
	}
}

func TestMuteDuringSourceSettleIsHeldUntilTheUnitSettles(t *testing.T) {
	fu := newFakeUnit(t)
	fu.unmuteOnSource = 100 * time.Millisecond
	h := startWith(t, fu, gateway.Config{SourceSettle: 300 * time.Millisecond})
	h.do("POST", "/api/source", `{"source":"aes"}`)
	start := time.Now()
	if code, _ := h.do("POST", "/api/mute", `{"muted":true}`); code != 200 {
		t.Fatal("mute failed")
	}
	if d := time.Since(start); d < 200*time.Millisecond {
		t.Fatalf("mute sent after %v, inside the settle window where the firmware undoes it", d)
	}
	time.Sleep(200 * time.Millisecond)
	if !h.gw.Snapshot().Muted {
		t.Fatal("mute did not hold after the source switch settled")
	}
}

func TestProfileListIsReloadedEvenWhenTheUnitReportsAnError(t *testing.T) {
	h := start(t)
	code, _ := h.do("POST", "/api/profile/rename", `{"from":"listening room","to":"lounge"}`)
	if code != http.StatusBadGateway {
		t.Fatalf("rename: %d, want the unit's error passed through", code)
	}
	h.waitFor(func(s gateway.Snapshot) bool {
		for _, p := range s.Profiles {
			if p.Name == "lounge" {
				return true
			}
		}
		return false
	})
}

func TestSnapshotCarriesSetupURL(t *testing.T) {
	fu := newFakeUnit(t)
	h := startWith(t, fu, gateway.Config{SetupURL: "https://192.0.2.231:5432/"})
	if _, s := h.do("GET", "/api/state", ""); s["setupUrl"] != "https://192.0.2.231:5432/" {
		t.Fatalf("setupUrl = %v", s["setupUrl"])
	}
}

const rewLeft = "Filter  1: ON  PK  Fc 41.5 Hz  Gain -9.2 dB  Q 5\nFilter  2: ON  PK  Fc 63 Hz  Gain -3 dB  Q 2.1\n"
const rewRight = "Filter  1: ON  PK  Fc 45 Hz  Gain -6 dB  Q 4\n"

func TestImportREWPerChannel(t *testing.T) {
	h := start(t)
	if code, out := h.do("POST", "/api/peq/import", `{"text":`+jsonString(rewLeft)+`,"channel":"L"}`); code != 200 {
		t.Fatalf("import L: %d %v", code, out)
	}
	if code, out := h.do("POST", "/api/peq/import", `{"text":`+jsonString(rewRight)+`,"channel":"R"}`); code != 200 {
		t.Fatalf("import R: %d %v", code, out)
	}
	s := h.waitFor(func(s gateway.Snapshot) bool { return len(s.PEQ) == 3 })
	if s.PEQ[0].Channel != "L" || s.PEQ[2].Channel != "R" || s.PEQ[2].Fc != 45 {
		t.Fatalf("peq = %+v", s.PEQ)
	}
	// Re-importing L replaces the L bands and keeps R.
	h.do("POST", "/api/peq/import", `{"text":`+jsonString("Filter 1: ON PK Fc 100 Hz Gain -1 dB Q 1\n")+`,"channel":"L"}`)
	s = h.waitFor(func(s gateway.Snapshot) bool { return len(s.PEQ) == 2 })
	if s.PEQ[0].Fc != 45 || s.PEQ[1].Fc != 100 {
		t.Fatalf("after re-import: %+v", s.PEQ)
	}
}

func TestImportREWRefusesUnsupportedFilters(t *testing.T) {
	h := start(t)
	code, out := h.do("POST", "/api/peq/import", `{"text":`+jsonString("Filter 1: ON LS Fc 100 Hz Gain 3 dB\n")+`}`)
	if code != 400 || !strings.Contains(out["error"].(string), "peaking bands only") {
		t.Fatalf("got %d %v", code, out)
	}
	if n := len(h.unit.calls("ParaEQServer.updateFilters")); n != 0 {
		t.Fatal("a refused import reached the unit")
	}
}

func jsonString(s string) string { b, _ := json.Marshal(s); return string(b) }

func TestProfileExportImportRoundTrip(t *testing.T) {
	h := start(t)
	resp, err := http.Get(h.http.URL + "/api/profile/export?name=tweeter_protected_allpass")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Disposition"), "tweeter_protected_allpass.deqx-profile.json") {
		t.Fatalf("export: %d %q", resp.StatusCode, resp.Header.Get("Content-Disposition"))
	}
	var exported map[string]any
	if err := json.Unmarshal(body, &exported); err != nil || exported["exportType"] != "deqx-profile" {
		t.Fatalf("export body: %v", err)
	}
	req, _ := json.Marshal(map[string]any{"profile": exported, "name": "lounge"})
	code, out := h.do("POST", "/api/profile/import", string(req))
	if code != 200 {
		t.Fatalf("import: %d %v", code, out)
	}
	s := h.waitFor(func(s gateway.Snapshot) bool {
		for _, p := range s.Profiles {
			if p.Name == "lounge" && p.HasBypass {
				return true
			}
		}
		return false
	})
	_ = s
	if code, _ := h.do("POST", "/api/profile/import", string(req)); code != http.StatusConflict {
		t.Fatalf("second import of the same name: %d, want 409", code)
	}
}

func TestProfileImportRefusesAFullRangeTweeter(t *testing.T) {
	h := start(t)
	b := firtest.Profile()
	var p map[string]any
	_ = json.Unmarshal(b, &p)
	raw, _ := base64.StdEncoding.DecodeString(p["fir"].(map[string]any)["wav"].(string))
	ff, _ := fir.Parse(raw)
	copy(ff.Channels[6], ff.Channels[0])
	p["fir"] = map[string]any{"wav": base64.StdEncoding.EncodeToString(ff.Encode())}
	req, _ := json.Marshal(map[string]any{"profile": p, "name": "danger"})
	code, out := h.do("POST", "/api/profile/import", string(req))
	if code != 400 || !strings.Contains(out["error"].(string), "high L") {
		t.Fatalf("got %d %v", code, out)
	}
	if len(h.unit.imported) != 0 {
		t.Fatal("refused filter reached the unit")
	}
	req, _ = json.Marshal(map[string]any{"profile": p, "name": "fullrange", "fullRangeOnHighOutputs": true})
	if code, out := h.do("POST", "/api/profile/import", string(req)); code != 200 {
		t.Fatalf("explicit override refused: %d %v", code, out)
	}
}

func TestSlowImportUsesTheTransferTimeoutAndKeepsTheConnection(t *testing.T) {
	fu := newFakeUnit(t)
	fu.importDelay = 2500 * time.Millisecond // longer than the harness's 2 s call timeout
	h := startWith(t, fu, gateway.Config{TransferTimeout: 10 * time.Second})
	b := firtest.Profile()
	var p map[string]any
	_ = json.Unmarshal(b, &p)
	req, _ := json.Marshal(map[string]any{"profile": p, "name": "slow"})
	if code, out := h.do("POST", "/api/profile/import", string(req)); code != 200 {
		t.Fatalf("slow import: %d %v", code, out)
	}
	if !h.gw.Snapshot().Connected {
		t.Fatal("connection lost during a slow import")
	}
}

func TestProfileListReloadsAfterAnImportTimesOut(t *testing.T) {
	fu := newFakeUnit(t)
	fu.importDelay = 600 * time.Millisecond
	h := startWith(t, fu, gateway.Config{TransferTimeout: 300 * time.Millisecond})
	b := firtest.Profile()
	var p map[string]any
	_ = json.Unmarshal(b, &p)
	req, _ := json.Marshal(map[string]any{"profile": p, "name": "late"})
	if code, _ := h.do("POST", "/api/profile/import", string(req)); code != http.StatusGatewayTimeout {
		t.Fatalf("timed-out import: %d, want 504", code)
	}
	if !h.gw.Snapshot().Connected {
		t.Fatal("a timed-out call dropped the connection")
	}
	// The import landed anyway (as on the real unit); the list must catch up, not keep the stale view.
	h.waitFor(func(s gateway.Snapshot) bool {
		for _, p := range s.Profiles {
			if p.Name == "late" {
				return true
			}
		}
		return false
	})
}

func TestREWImportBuildsOnTheUnitsPEQNotAStaleSnapshot(t *testing.T) {
	h := start(t)
	h.unit.mu.Lock() // a band the gateway has not seen (no push, no reload)
	h.unit.peq = []any{map[string]any{"type": "BPF", "Fc": 45.0, "dB": -6.0, "Q": 4.0, "id": 0, "channel": "R"}}
	h.unit.mu.Unlock()
	if code, out := h.do("POST", "/api/peq/import", `{"text":`+jsonString(rewLeft)+`,"channel":"L"}`); code != 200 {
		t.Fatalf("import: %d %v", code, out)
	}
	s := h.waitFor(func(s gateway.Snapshot) bool { return len(s.PEQ) == 3 })
	if s.PEQ[0].Channel != "R" || s.PEQ[0].Fc != 45 {
		t.Fatalf("the unit's R band was lost: %+v", s.PEQ)
	}
}

func TestStereoREWImportReplacesTheWholeEQ(t *testing.T) {
	h := start(t)
	h.do("POST", "/api/peq/import", `{"text":`+jsonString(rewLeft)+`,"channel":"L"}`)
	h.do("POST", "/api/peq/import", `{"text":`+jsonString(rewRight)+`,"channel":"R"}`)
	h.do("POST", "/api/peq/import", `{"text":`+jsonString("Filter 1: ON PK Fc 80 Hz Gain -2 dB Q 1\n")+`}`)
	s := h.waitFor(func(s gateway.Snapshot) bool { return len(s.PEQ) == 1 })
	if s.PEQ[0].Fc != 80 || s.PEQ[0].Channel != "" {
		t.Fatalf("peq = %+v", s.PEQ)
	}
}

func TestRefusedImportDoesNotTouchTheUnit(t *testing.T) {
	h := start(t)
	before := len(h.unit.srv.Calls())
	req, _ := json.Marshal(map[string]any{"profile": map[string]any{"profileName": "x"}, "name": "nofilter"})
	if code, _ := h.do("POST", "/api/profile/import", string(req)); code != 400 {
		t.Fatalf("import without a filter: %d", code)
	}
	if after := len(h.unit.srv.Calls()); after != before {
		t.Fatalf("a refused import made %d unit calls", after-before)
	}
}

func TestOneProfileOperationAtATime(t *testing.T) {
	fu := newFakeUnit(t)
	fu.importDelay = 500 * time.Millisecond
	h := startWith(t, fu, gateway.Config{})
	b := firtest.Profile()
	var p map[string]any
	_ = json.Unmarshal(b, &p)
	req, _ := json.Marshal(map[string]any{"profile": p, "name": "first"})
	done := make(chan int, 1)
	go func() { code, _ := h.do("POST", "/api/profile/import", string(req)); done <- code }()
	for len(h.unit.calls("FilterManager.importProfileData")) == 0 { // the import is now with the unit
		time.Sleep(5 * time.Millisecond)
	}
	if code, out := h.do("POST", "/api/profile", `{"name":"headphones"}`); code != http.StatusConflict {
		t.Fatalf("second operation while the first runs: %d %v", code, out)
	}
	if code := <-done; code != 200 {
		t.Fatalf("first import: %d", code)
	}
}

func TestLateFailureIsLogged(t *testing.T) {
	fu := newFakeUnit(t)
	fu.importDelay = 400 * time.Millisecond
	fu.importRefusal = "disk full"
	var logs syncBuffer
	h := startWith(t, fu, gateway.Config{TransferTimeout: 150 * time.Millisecond, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	b := firtest.Profile()
	var p map[string]any
	_ = json.Unmarshal(b, &p)
	req, _ := json.Marshal(map[string]any{"profile": p, "name": "late"})
	if code, _ := h.do("POST", "/api/profile/import", string(req)); code != http.StatusGatewayTimeout {
		t.Fatalf("want 504, got %d", code)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(logs.String(), "disk full") {
		if time.Now().After(deadline) {
			t.Fatalf("late failure not logged; log:\n%s", logs.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func TestProfileMeasurements(t *testing.T) {
	h := start(t)
	code, out := h.do("GET", "/api/profile/measurements?name=headphones", "")
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	if v, ok := out["measured"]; !ok || v != nil {
		t.Fatalf("measured = %v (present %v)", v, ok)
	}
	if code, _ := h.do("GET", "/api/profile/measurements?name=ghost", ""); code != http.StatusNotFound {
		t.Fatalf("unknown profile: %d", code)
	}
}

func TestSetupModeEndpoint(t *testing.T) {
	h := start(t)
	if code, out := h.do("POST", "/api/setup", `{"on":true}`); code != 200 {
		t.Fatalf("setup on: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Source == unit.Setup })
	if code, _ := h.do("POST", "/api/setup", `{"on":false}`); code != 200 {
		t.Fatal("setup off")
	}
	if code, _ := h.do("POST", "/api/setup", `{}`); code != 400 {
		t.Fatal("missing on accepted")
	}
	if got := strings.Join(h.unit.calls("Mixer.setSwitchJSON"), " "); got != `["Control",9] ["Control",10]` {
		t.Fatalf("calls = %s", got)
	}
}

// Mode 4 with a stale Control used to read as the old source (2026-11-09: setup was on, :9000 open, yet the gateway
// said optical1 and refused to sweep). The gateway's own acknowledged Control write is the truth until the unit
// pushes a Control change of its own.
func TestSetupModeHoldsWhenTheUnitKeepsAStaleControl(t *testing.T) {
	fu := newFakeUnit(t)
	h := startWith(t, fu, gateway.Config{SetupResync: 50 * time.Millisecond})
	if code, _ := h.do("POST", "/api/source", `{"source":"optical1"}`); code != 200 {
		t.Fatal("source write failed")
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Source == unit.Optical1 })
	// The unit's own reports of that switch (Mode among them) must land before setup is entered: one arriving after
	// the setup write reads as Mode leaving setup, and that ends the hold (a loaded run did exactly that).
	fu.settle()
	fu.mu.Lock()
	fu.staleControl = true // from here Control keeps saying 7 (optical1)
	fu.mu.Unlock()
	h.do("POST", "/api/setup", `{"on":true}`) // the fake pushes the stale Control 7 right after
	h.waitFor(func(s gateway.Snapshot) bool { return s.Source == unit.Setup })
	// Setup mode drops Master to -98 without a push; seeing it means the mixer re-read (with Control 7) has run.
	h.waitFor(func(s gateway.Snapshot) bool { return s.VolumeDB == -98 })
	if s := h.gw.Snapshot().Source; s != unit.Setup {
		t.Fatalf("source %q after the re-read, want setup", s)
	}
	// A Control value other than the stale one is the unit speaking for itself: the hold ends and it counts.
	fu.mu.Lock()
	fu.elements["Control"]["enums"].([]any)[0].(map[string]any)["index"] = "5"
	fu.mu.Unlock()
	fu.pushElement("Control")
	h.waitFor(func(s gateway.Snapshot) bool { return s.Source == unit.Coax })
}

// The unit's reports of a switch lag it (0.3-0.8 s), so they can still be on their way when setup is entered: a Mode
// from before setup arriving after the setup write is not Mode leaving setup, and must not end the hold (it did: the
// stale Control 7 then counted, and setup read as optical1).
func TestSetupModeHoldsAgainstALateReportOfThePreviousSwitch(t *testing.T) {
	fu := newFakeUnit(t)
	fu.pushDelay = 300 * time.Millisecond
	h := startWith(t, fu, gateway.Config{SetupResync: 2 * time.Second}) // the re-read comes after the late reports
	if code, _ := h.do("POST", "/api/source", `{"source":"optical1"}`); code != 200 {
		t.Fatal("source write failed")
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Source == unit.Optical1 })
	fu.mu.Lock()
	fu.staleControl = true
	fu.mu.Unlock()
	if code, _ := h.do("POST", "/api/setup", `{"on":true}`); code != 200 { // before the switch's reports have landed
		t.Fatal("setup write failed")
	}
	fu.settle() // the switch's reports (Mode 0 among them), then setup's (the stale Control 7, Mode 4), all applied
	if s := h.gw.Snapshot().Source; s != unit.Setup {
		t.Fatalf("source %q once the reports landed, want setup", s)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.VolumeDB == -98 }) // the re-read, with Control 7
	if s := h.gw.Snapshot().Source; s != unit.Setup {
		t.Fatalf("source %q after the re-read, want setup", s)
	}
	// Once setup has been seen, Mode leaving it is the unit's word: the hold ends.
	fu.mu.Lock()
	fu.elements["Mode"]["enums"].([]any)[0].(map[string]any)["index"] = "0"
	fu.mu.Unlock()
	fu.pushElement("Mode")
	fu.settle()
	if gateway.ControlHeld(h.gw) {
		t.Fatal("the hold outlived Mode leaving setup")
	}
}

// A setup write the unit accepts but never acts on (Mode never reaches calibration) does not hold the stale Control
// for ever: the hold ends once Config.SetupEngageLimit has passed without setup.
func TestSetupThatNeverEngagesReleasesTheHold(t *testing.T) {
	fu := newFakeUnit(t)
	h := startWith(t, fu, gateway.Config{SetupResync: time.Hour, SetupEngageLimit: 300 * time.Millisecond})
	if code, _ := h.do("POST", "/api/source", `{"source":"optical1"}`); code != 200 {
		t.Fatal("source write failed")
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Source == unit.Optical1 })
	fu.settle()
	fu.mu.Lock()
	fu.staleControl, fu.setupIgnored = true, true
	fu.mu.Unlock()
	if code, _ := h.do("POST", "/api/setup", `{"on":true}`); code != 200 {
		t.Fatal("setup write failed")
	}
	fu.settle()
	if !gateway.ControlHeld(h.gw) {
		t.Fatal("no hold after the setup write")
	}
	for deadline := time.Now().Add(15 * time.Second); gateway.ControlHeld(h.gw); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the hold of a setup that never engaged was never released")
		}
	}
	if s := h.gw.Snapshot().Source; s != unit.Optical1 {
		t.Fatalf("source %q, want optical1 (the unit never left it)", s)
	}
}

func TestVolumeWriteIsTrustedWithoutAPush(t *testing.T) {
	fu := newFakeUnit(t)
	fu.silentVolume = true
	h := startWith(t, fu, gateway.Config{})
	if code, _ := h.do("POST", "/api/volume", `{"db":-36}`); code != 200 {
		t.Fatal("volume write failed")
	}
	if v := h.gw.Snapshot().VolumeDB; v != -36 {
		t.Fatalf("snapshot volume %v after a confirmed write with no push", v)
	}
}

func TestSetupModeChangeTriggersAMixerReread(t *testing.T) {
	fu := newFakeUnit(t)
	h := startWith(t, fu, gateway.Config{SetupResync: 100 * time.Millisecond})
	h.do("POST", "/api/setup", `{"on":true}`)
	// The unit dropped Master to -98 without telling anyone; the re-read must find it.
	h.waitFor(func(s gateway.Snapshot) bool { return s.VolumeDB == -98 })
}

// The vendor setup app installs its profile on its own connection; no push reaches us (2026-11-08). Leaving setup
// must re-read the active profile as well as the mixer.
func TestLeavingSetupRereadsTheActiveProfile(t *testing.T) {
	fu := newFakeUnit(t)
	h := startWith(t, fu, gateway.Config{SetupResync: 100 * time.Millisecond})
	h.waitFor(func(s gateway.Snapshot) bool { return s.Profile != "" })
	fu.mu.Lock()
	fu.files = append(fu.files, "room_cal.wav")
	fu.current = "room_cal.wav"
	fu.mu.Unlock()
	h.do("POST", "/api/setup", `{"on":false}`)
	h.waitFor(func(s gateway.Snapshot) bool { return s.Profile == "room_cal" })
}

func TestMuteWriteIsTrustedWithoutAPush(t *testing.T) {
	fu := newFakeUnit(t)
	fu.silentSwitch = true
	h := startWith(t, fu, gateway.Config{})
	h.do("POST", "/api/mute", `{"muted":true}`)
	if !h.gw.Snapshot().Muted {
		t.Fatal("confirmed mute not reflected without a push")
	}
	h.do("POST", "/api/mute", `{"muted":false}`)
	if h.gw.Snapshot().Muted {
		t.Fatal("confirmed unmute not reflected without a push")
	}
}

// An Equalizer APO config scopes its own channels; imported without a channel of ours, its bands keep theirs.
func TestREWImportHonoursEqualizerAPOChannels(t *testing.T) {
	h := start(t)
	apo := "Preamp: -3 dB\nChannel: L\nFilter: ON PK Fc 40 Hz Gain -5 dB Q 4\nChannel: R\nFilter: ON PK Fc 90 Hz Gain -6 dB BW Oct 0.3\nChannel: all\nFilter: ON PK Fc 120 Hz Gain -2 dB Q 2\n"
	code, out := h.do("POST", "/api/peq/import", `{"text":`+jsonString(apo)+`}`)
	if code != 200 {
		t.Fatalf("import: %d %v", code, out)
	}
	bands, _ := out["bands"].([]any)
	got := map[string]int{}
	for _, b := range bands {
		ch, _ := b.(map[string]any)["channel"].(string)
		got[ch]++
	}
	if got["L"] != 1 || got["R"] != 1 || got[""] != 1 || len(bands) != 3 {
		t.Fatalf("channels after import: %v (%v)", got, bands)
	}
	if out["preampDb"] != -3.0 {
		t.Fatalf("the file's preamp must be surfaced: %v", out["preampDb"])
	}
	// A file that speaks only for the left leaves the right's and the shared bands alone.
	code, out = h.do("POST", "/api/peq/import", `{"text":`+jsonString("Channel: L\nFilter: ON PK Fc 45 Hz Gain -4 dB Q 3\n")+`}`)
	if code != 200 {
		t.Fatalf("left-only import: %d %v", code, out)
	}
	got = map[string]int{}
	for _, b := range out["bands"].([]any) {
		ch, _ := b.(map[string]any)["channel"].(string)
		got[ch]++
	}
	if got["L"] != 1 || got["R"] != 1 || got[""] != 1 {
		t.Fatalf("a left-only file wiped other bands: %v", got)
	}
}

// Every write to the unit says who asked for it (seen 2026-11-14: the unit went into setup mode with nothing in
// the log to say whether a page, the CLI, an assistant or the unit's own app did it).
func TestEveryUnitWriteIsLoggedWithWhoAsked(t *testing.T) {
	fu := newFakeUnit(t)
	var logs syncBuffer
	h := startWith(t, fu, gateway.Config{Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if code, out := h.doWith("POST", "/api/setup", `{"on":true}`, map[string]string{"Content-Type": "application/json", "X-Odx-Run": "measure-20261128-101500", "User-Agent": "odx-cli/1"}); code != 200 {
		t.Fatalf("setup on: %d %v", code, out)
	}
	got := logs.String()
	for _, want := range []string{"unit write", "POST /api/setup", "measure-20261128-101500", "odx-cli/1", "127.0.0.1"} {
		if !strings.Contains(got, want) {
			t.Fatalf("log lacks %q:\n%s", want, got)
		}
	}
}
