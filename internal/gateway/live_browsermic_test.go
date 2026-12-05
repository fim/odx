package gateway_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/fim/odx/internal/capture"
	"github.com/fim/odx/internal/gateway"
)

// A live measurement with the microphone on the device viewing the page: POST /api/live {"mic":"browser"} answers
// a one-time token, and the page streams its microphone to GET /api/live/mic?token=… as a WebSocket of little-endian
// float32 mono samples at 48 kHz. The gateway's own capture is not used (here there is none).

// browserRig is a gateway with a streamer and no microphone of its own; room is what a microphone in the room hears.
func browserRig(t *testing.T) (*playRig, *capture.Fake) {
	t.Helper()
	return browserRigWith(t, nil)
}

func browserRigWith(t *testing.T, tune func(*gateway.Config)) (*playRig, *capture.Fake) {
	t.Helper()
	var rm *capture.Fake
	r := startPlaybackOn(t, newMusicClock(t), func(c *gateway.Config, st *fakeStreamer) {
		c.LiveMinStoreSeconds = 2
		rm = room(st, 0.5, 0.25, 3*time.Millisecond)
		c.Capture = nil
		c.CaptureProblem = "no ffmpeg"
		if tune != nil {
			tune(c)
		}
	})
	return r, rm
}

func micURL(h *harness, token string) string {
	return "ws" + strings.TrimPrefix(h.http.URL, "http") + "/api/live/mic?token=" + url.QueryEscape(token)
}

// dialMic connects as the page would: from the gateway's own origin.
func dialMic(t *testing.T, h *harness, token string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return websocket.Dial(ctx, micURL(h, token), &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {h.http.URL}}})
}

// pushRoom starts sending the room's sound as the music plays, 20 ms per message, until ctx ends or the gateway
// closes the socket (the error then comes on done). began is the music's time of its first sample. The music waits
// for the page (musicClock.hold): a page the machine is too loaded to run on time does not fall behind what plays.
func pushRoom(ctx context.Context, c *websocket.Conn, rm *capture.Fake, clock *musicClock) (began time.Time, done <-chan error) {
	start := clock.Now()
	var pushed atomic.Int64
	release := clock.hold(func() bool {
		return clock.Now().Sub(start)-time.Duration(pushed.Load())*time.Second/48000 > musicLead
	})
	out := make(chan error, 1)
	go func() {
		defer release()
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		var at int64
		for {
			select {
			case <-ctx.Done():
				out <- ctx.Err()
				return
			case <-tick.C:
			}
			n := int64(clock.Now().Sub(start).Seconds()*48000) - at
			if n <= 0 {
				continue
			}
			p := make([]float64, n)
			rm.Fill(start, at, p)
			at += n
			b := make([]byte, 4*n)
			for i, v := range p {
				binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(float32(v)))
			}
			if err := c.Write(ctx, websocket.MessageBinary, b); err != nil {
				out <- err
				return
			}
			pushed.Store(at)
		}
	}()
	return start, out
}

func startBrowserLive(t *testing.T, r *playRig, seconds float64) (id, token string) {
	t.Helper()
	writeTrack(t, filepath.Join(r.music, "pink.wav"), seconds)
	code, out := r.do("POST", "/api/live", `{"path":"pink.wav","side":"L","name":"t","mic":"browser","device":"Umik-1  Gain: 18dB"}`)
	if code != 200 {
		t.Fatalf("live: %d %v", code, out)
	}
	token, _ = out["micToken"].(string)
	if len(token) < 16 || out["running"] != true || !strings.Contains(fmt.Sprint(out["stage"]), "microphone") {
		t.Fatalf("browser start: token %q running %v stage %v", token, out["running"], out["stage"])
	}
	// The token is for the page that started it: never in what every client reads.
	if _, mid := r.do("GET", "/api/live", ""); strings.Contains(fmt.Sprint(mid), token) {
		t.Fatalf("GET /api/live shows the token: %v", mid)
	}
	return out["id"].(string), token
}

func liveSessionNow(r *playRig) map[string]any {
	_, out := r.do("GET", "/api/live", "")
	s, _ := out["session"].(map[string]any)
	return s
}

// waitLive polls the session until cond holds and returns it. The music is paced to the gateway (musicClock), so the
// wall-clock bound only catches a session that never gets there.
func waitLive(t *testing.T, r *playRig, what string, cond func(sess map[string]any) bool) map[string]any {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(50 * time.Millisecond) {
		sess := liveSessionNow(r)
		if sess != nil && cond(sess) {
			return sess
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: never; %v", what, sess)
		}
	}
}

func TestLiveWithTheBrowsersMicrophone(t *testing.T) {
	r, rm := browserRig(t)
	before := r.gw.Snapshot()
	id, token := startBrowserLive(t, r, 8)
	c, _, err := dialMic(t, r.harness, token)
	if err != nil {
		t.Fatalf("connect the microphone: %v", err)
	}
	defer c.CloseNow()
	pushRoom(context.Background(), c, rm, r.clock)
	// The page reads too (a browser always does): that is how the gateway's close reaches it.
	closed := make(chan error, 1)
	go func() {
		_, _, err := c.Read(context.Background())
		closed <- err
	}()
	// It locks onto the music, in about 6 s of the 8 s track. The status is the engine's own, kept as it ended, so a
	// lock seen once the session has ended was held while it ran; one that ends unlocked failed.
	sess := waitLive(t, r, "locked, or ended", func(s map[string]any) bool {
		return s["status"].(map[string]any)["locked"] == true || s["running"] != true
	})
	if st := sess["status"].(map[string]any); st["locked"] != true {
		t.Fatalf("ended without a lock: %v (%v)", st, sess["error"])
	}
	if sess["device"] != "browser: Umik-1  Gain: 18dB" {
		t.Fatalf("device %v", sess["device"])
	}
	r.waitForLong(func(s gateway.Snapshot) bool { return s.Activity == nil }, 2*time.Minute)
	r.restored(before)
	// The session's end closes the socket, normally.
	select {
	case err := <-closed:
		if websocket.CloseStatus(err) != websocket.StatusNormalClosure {
			t.Fatalf("the socket ended with %v, want a normal close", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the gateway kept the socket open after the session ended")
	}
	sess = liveSessionNow(r)
	stored := sess["stored"].([]any)
	if sess["running"] != false || sess["error"] != nil || len(stored) != 1 {
		t.Fatalf("running %v error %v stored %v", sess["running"], sess["error"], stored)
	}
	_, m := r.do("GET", "/api/measure/"+stored[0].(string), "")
	lv := m["live"].(map[string]any)
	if m["origin"] != "live" || lv["device"] != "browser: Umik-1  Gain: 18dB" || lv["session"] != id {
		t.Fatalf("stored %v %v", m["origin"], lv)
	}
	if pk := peakOf(r.harness, m); math.Abs(pk+6.02) > 1 {
		t.Fatalf("stored impulse peak %.2f dB, want -6", pk)
	}
}

func TestBrowserMicrophoneTokenIsCheckedAndUsedOnce(t *testing.T) {
	r, _ := browserRig(t)
	if _, resp, err := dialMic(t, r.harness, "anything"); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("no session waiting: %v %v", err, resp)
	}
	_, token := startBrowserLive(t, r, 8)
	if _, resp, err := dialMic(t, r.harness, token+"x"); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong token: %v %v", err, resp)
	}
	c, _, err := dialMic(t, r.harness, token)
	if err != nil {
		t.Fatalf("right token: %v", err)
	}
	defer c.CloseNow()
	if _, resp, err := dialMic(t, r.harness, token); err == nil || resp == nil || resp.StatusCode != http.StatusConflict {
		t.Fatalf("the token again: %v %v", err, resp)
	}
	// A stop while the gateway waits for the first samples ends the session at once: by the stop, not by the 10 s
	// the microphone has to send them (said by what ended it, not by a wall clock a loaded run stretches).
	code, out := r.do("POST", "/api/live/stop", `{}`)
	if code != 200 || out["stopped"] != true {
		t.Fatalf("stop: %d %v", code, out)
	}
	if sess, _ := out["session"].(map[string]any); !strings.Contains(fmt.Sprint(sess["error"]), "stopped before the music started") {
		t.Fatalf("the stop did not end the wait for the microphone: %v", sess["error"])
	}
}

// upgradeFrom asks for the microphone socket as a page at origin would, from a gateway reached as host.
func upgradeFrom(t *testing.T, h *harness, token, host, origin string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, h.http.URL+"/api/live/mic?token="+url.QueryEscape(token), nil)
	req.Host = host
	req.Header.Set("Origin", origin)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// A page on another origin must not be able to feed the measurement, the token notwithstanding.
func TestBrowserMicrophoneRefusesOtherOrigins(t *testing.T) {
	r, _ := browserRig(t)
	_, token := startBrowserLive(t, r, 8)
	host := strings.TrimPrefix(r.http.URL, "http://")
	for _, c := range []struct{ host, origin string }{
		{host, "https://evil.example"},
		{"attacker.example:7341", "http://attacker.example:7341"}, // DNS rebinding: Origin and Host agree
	} {
		if got := upgradeFrom(t, r.harness, token, c.host, c.origin); got != http.StatusForbidden {
			t.Errorf("from %s to %s: %d, want 403", c.origin, c.host, got)
		}
	}
	// The refusals spent nothing: the page itself still connects.
	c, _, err := dialMic(t, r.harness, token)
	if err != nil {
		t.Fatalf("same origin after the refusals: %v", err)
	}
	c.CloseNow()
}

// waitMusic waits until the session's one state has averaged at least secs of music, and says how much it has.
func waitMusic(t *testing.T, r *playRig, secs float64) float64 {
	t.Helper()
	music := func(s map[string]any) float64 {
		if st, _ := s["states"].([]any); len(st) == 1 {
			return st[0].(map[string]any)["seconds"].(float64)
		}
		return 0
	}
	sess := waitLive(t, r, fmt.Sprintf("%.1f s of music averaged", secs), func(s map[string]any) bool {
		return music(s) >= secs || s["running"] != true
	})
	if got := music(sess); got < secs {
		t.Fatalf("the session ended with %.1f s of music averaged, want %.1f: %v", got, secs, sess)
	}
	return music(sess)
}

// A page that comes back (reloaded, or the phone unlocked) resumes the same measurement: a fresh token, the old one
// spent, and the recording kept on the clock of what played, so the averages go on from where they were. What played
// between the page's last sample and its socket closing (a locked phone suspends the page before its connection
// goes) is part of the absence.
func TestBrowserMicrophoneResumesTheSameSession(t *testing.T) {
	r, rm := browserRig(t)
	if code, out := r.do("POST", "/api/live/mic/resume", `{}`); code != http.StatusConflict {
		t.Fatalf("resume with nothing running: %d %v", code, out)
	}
	id, token := startBrowserLive(t, r, 40)
	c, _, err := dialMic(t, r.harness, token)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	first, pushed := pushRoom(ctx, c, rm, r.clock)
	r.waitForLong(func(s gateway.Snapshot) bool { return s.Activity != nil && s.Activity.Stage == "measuring" }, 2*time.Minute)
	if code, out := r.do("POST", "/api/live/mic/resume", `{}`); code != http.StatusConflict {
		t.Fatalf("resume while the microphone is connected: %d %v", code, out)
	}
	if sess := liveSessionNow(r); sess["mic"] != "browser" || sess["micAway"] != nil || sess["micGraceSeconds"] != 120.0 {
		t.Fatalf("connected: mic %v micAway %v grace %v", sess["mic"], sess["micAway"], sess["micGraceSeconds"])
	}
	had := waitMusic(t, r, 2.5)
	cancel()
	<-pushed
	r.clock.sleep(t, 1500*time.Millisecond) // the page has stopped sending; its socket is still open
	c.Close(websocket.StatusGoingAway, "page reloaded")
	waitLive(t, r, "the microphone away", func(s map[string]any) bool { return s["micAway"] != nil || s["running"] != true })
	r.clock.sleep(t, 2*time.Second)
	sess := liveSessionNow(r)
	if sess["running"] != true || sess["micAway"] == nil {
		t.Fatalf("away: running %v micAway %v (%v)", sess["running"], sess["micAway"], sess["error"])
	}
	code, out := r.do("POST", "/api/live/mic/resume", `{}`)
	fresh, _ := out["micToken"].(string)
	if code != 200 || out["id"] != id || len(fresh) < 16 || fresh == token {
		t.Fatalf("resume: %d id %v token %q (was %q): %v", code, out["id"], fresh, token, out)
	}
	if _, resp, err := dialMic(t, r.harness, token); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("the old token after a resume: %v %v", err, resp)
	}
	c2, _, err := dialMic(t, r.harness, fresh)
	if err != nil {
		t.Fatalf("the fresh token: %v", err)
	}
	defer c2.CloseNow()
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	pushRoom(ctx2, c2, rm, r.clock)
	waitLive(t, r, "the microphone back", func(s map[string]any) bool { return s["micAway"] == nil || s["running"] != true })
	// The absence was filled: with the music held still, once the engine has taken all that was pushed the recording
	// is as long as the music since its first sample. The slack is the network's: each page's samples reach the
	// gateway a moment after they were heard (the silence missing by 1.5 s would be the gap before the close).
	release := r.clock.hold(func() bool { return true })
	time.Sleep(20 * time.Millisecond) // a step already under way lands
	music := r.clock.Now().Sub(first).Seconds()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		sess = liveSessionNow(r)
		if sess["running"] != true {
			t.Fatalf("resumed: the session ended (%v)", sess["error"])
		}
		got := sess["status"].(map[string]any)["captured"].(float64)
		if math.Abs(got-music) <= 0.3 {
			break
		}
		if got > music+0.3 || time.Now().After(deadline) {
			t.Fatalf("captured %.2f s of recording in %.2f s of music: the absence was not filled", got, music)
		}
	}
	release()
	waitMusic(t, r, had+3)
	if code, out := r.do("POST", "/api/live/stop", `{}`); code != 200 || out["stopped"] != true {
		t.Fatalf("stop: %d %v", code, out)
	}
	sess = liveSessionNow(r)
	if stored, _ := sess["stored"].([]any); sess["error"] != nil || len(stored) != 1 {
		t.Fatalf("after the stop: error %v stored %v", sess["error"], sess["stored"])
	}
}

// Before the microphone has sent anything there is no recording to keep on time: a page that closes then ends the
// session at once, as it always did.
func TestBrowserMicrophoneThatNeverSentEndsAtOnce(t *testing.T) {
	r, _ := browserRig(t)
	_, token := startBrowserLive(t, r, 8)
	c, _, err := dialMic(t, r.harness, token)
	if err != nil {
		t.Fatal(err)
	}
	c.Close(websocket.StatusGoingAway, "page closed")
	r.waitForLong(func(s gateway.Snapshot) bool { return s.Activity == nil }, 30*time.Second)
	if code, out := r.do("POST", "/api/live/mic/resume", `{}`); code != http.StatusConflict {
		t.Fatalf("resume after the end: %d %v", code, out)
	}
}

// The page closing (or its connection dropping) leaves the measurement waiting for its microphone: only when none
// returns within the grace does the session end, with that said, what had enough music stored, and the DEQX put back.
func TestBrowserMicrophoneDisconnectEndsTheSessionAfterTheGrace(t *testing.T) {
	r, rm := browserRigWith(t, func(c *gateway.Config) { c.BrowserMicGrace = 2 * time.Second })
	before := r.gw.Snapshot()
	_, token := startBrowserLive(t, r, 30)
	c, _, err := dialMic(t, r.harness, token)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	_, pushed := pushRoom(ctx, c, rm, r.clock)
	r.waitForLong(func(s gateway.Snapshot) bool { return s.Activity != nil && s.Activity.Stage == "measuring" }, 2*time.Minute)
	waitMusic(t, r, 2.5) // music enough to store
	cancel()
	<-pushed
	// The grace runs on the music's clock (Config.MusicClock): stopped until the test has seen the session waiting, it
	// cannot end meanwhile, however slow the machine is to answer.
	var seen atomic.Bool
	r.clock.hold(func() bool { return !seen.Load() })
	c.Close(websocket.StatusGoingAway, "page closed")
	sess := waitLive(t, r, "the microphone away", func(s map[string]any) bool { return s["micAway"] != nil || s["running"] != true })
	if sess["running"] != true || sess["micGraceSeconds"] != 2.0 {
		t.Fatalf("after the page closed: running %v micAway %v grace %v (%v)", sess["running"], sess["micAway"], sess["micGraceSeconds"], sess["error"])
	}
	away, err := time.Parse(time.RFC3339Nano, sess["micAway"].(string))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2500 * time.Millisecond) // past the grace on the wall clock, with no music played
	if sess := liveSessionNow(r); sess["running"] != true || sess["micAway"] == nil {
		t.Fatalf("with no music played since the page closed: running %v micAway %v (%v)", sess["running"], sess["micAway"], sess["error"])
	}
	seen.Store(true)
	r.waitForLong(func(s gateway.Snapshot) bool { return s.Activity == nil }, 2*time.Minute)
	sess = liveSessionNow(r)
	// The end is no earlier than the grace after the page went (the gateway's own times: music never runs faster than
	// the wall clock).
	if ended, err := time.Parse(time.RFC3339Nano, fmt.Sprint(sess["endedAt"])); err != nil || ended.Sub(away) < 2*time.Second {
		t.Fatalf("the session ended at %v, %v after the page closed (%v): within the grace", sess["endedAt"], ended.Sub(away), err)
	}
	r.restored(before)
	if sess["running"] != false || !strings.Contains(fmt.Sprint(sess["error"]), "browser") || !strings.Contains(fmt.Sprint(sess["error"]), "microphone") {
		t.Fatalf("running %v error %v", sess["running"], sess["error"])
	}
	if stored, _ := sess["stored"].([]any); len(stored) != 1 {
		t.Fatalf("stored %v: the music before the disconnect is kept; %v", sess["stored"], sess)
	}
}
