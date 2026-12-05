package roon

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fim/odx/internal/roon/roontest"
)

func soon(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type rig struct {
	t       *testing.T
	core    *roontest.Core
	c       *Client
	dir     string
	changes atomic.Int64
	stop    context.CancelFunc
	done    chan error
}

func start(t *testing.T, core *roontest.Core, dir string) *rig {
	t.Helper()
	r := &rig{t: t, core: core, dir: dir, done: make(chan error, 1)}
	r.c = New(Config{Host: "127.0.0.1", Port: core.Port(), DataDir: dir, Grace: 50 * time.Millisecond,
		Backoff: 20 * time.Millisecond, MaxBackoff: 50 * time.Millisecond, Heartbeat: time.Second,
		OnChange: func() { r.changes.Add(1) }, Logf: t.Logf})
	ctx, cancel := context.WithCancel(context.Background())
	r.stop = cancel
	go func() { r.done <- r.c.Run(ctx) }()
	t.Cleanup(r.close)
	return r
}

func (r *rig) close() {
	if r.stop == nil {
		return
	}
	r.stop()
	r.stop = nil
	select {
	case err := <-r.done:
		if err != nil {
			r.t.Errorf("Run: %v", err)
		}
	case <-time.After(3 * time.Second):
		r.t.Error("Run did not return after cancel")
	}
}

func TestRegistrationWaitsForApprovalThenConnects(t *testing.T) {
	core := roontest.New(t)
	r := start(t, core, t.TempDir())
	soon(t, "waiting for approval", func() bool { return r.c.Status().State == "waiting for approval" })
	if d := r.c.Status().Detail; !bytes.Contains([]byte(d), []byte("Settings")) || !bytes.Contains([]byte(d), []byte("Extensions")) {
		t.Errorf("the hint does not say where to enable it: %q", d)
	}
	regs := core.Registrations()
	if len(regs) != 1 {
		t.Fatalf("registrations %v", regs)
	}
	reg := regs[0]
	if reg["extension_id"] != ExtensionID || reg["display_name"] != "odx" || reg["publisher"] != "odx" || reg["email"] != "noreply@localhost" {
		t.Errorf("reginfo %v", reg)
	}
	if _, has := reg["token"]; has {
		t.Errorf("a token was sent before one was issued: %v", reg)
	}
	js, _ := json.Marshal(reg)
	for _, want := range []string{`"required_services":["com.roonlabs.transport:2","com.roonlabs.image:1"]`, `"com.roonlabs.ping:1"`, `"com.roonlabs.status:1"`} {
		if !bytes.Contains(js, []byte(want)) {
			t.Errorf("reginfo lacks %s: %s", want, js)
		}
	}
	core.Approve()
	soon(t, "connected", func() bool { return r.c.Status().State == "connected" })
	if st := r.c.Status(); st.Core != "Fake Core" {
		t.Errorf("status %+v", st)
	}
	soon(t, "subscribed to zones", core.Subscribed)
}

func TestTheTokenIsKeptPrivateAndReused(t *testing.T) {
	dir := t.TempDir()
	core := roontest.New(t)
	core.Approved = true
	r := start(t, core, dir)
	soon(t, "connected", func() bool { return r.c.Status().State == "connected" })
	path := filepath.Join(dir, "roon.json")
	soon(t, "token saved", func() bool { _, err := os.Stat(path); return err == nil })
	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("token file mode %v", fi.Mode().Perm())
	}
	b, _ := os.ReadFile(path)
	if !bytes.Contains(b, []byte(core.Token())) || !bytes.Contains(b, []byte(core.ID)) {
		t.Errorf("token file %s", b)
	}
	r.close()

	// The same Core, no longer approving strangers: the kept token gets in at once.
	core.Approved = false
	r2 := start(t, core, dir)
	soon(t, "connected again", func() bool { return r2.c.Status().State == "connected" })
	regs := core.Registrations()
	if last := regs[len(regs)-1]; last["token"] != core.Token() {
		t.Fatalf("second register %v", last)
	}
}

// A token kept for another extension id (or in a file that names no id) is not sent: it was issued to that
// extension, and the Core is asked afresh.
func TestATokenForAnotherExtensionIDIsNotSent(t *testing.T) {
	dir := t.TempDir()
	core := roontest.New(t)
	core.Approved = true
	if err := os.WriteFile(filepath.Join(dir, "roon.json"), []byte(`{"tokens":{"`+core.ID+`":"old-token"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r := start(t, core, dir)
	soon(t, "connected", func() bool { return r.c.Status().State == "connected" })
	regs := core.Registrations()
	if _, has := regs[0]["token"]; has {
		t.Fatalf("the old extension's token was sent: %v", regs[0])
	}
	b, _ := os.ReadFile(filepath.Join(dir, "roon.json"))
	if bytes.Contains(b, []byte("old-token")) || !bytes.Contains(b, []byte(ExtensionID)) || !bytes.Contains(b, []byte(core.Token())) {
		t.Fatalf("token file after a new token %s", b)
	}
}

func TestZonesFollowSubscribedAndChanged(t *testing.T) {
	core := roontest.New(t)
	core.Approved = true
	var z1 map[string]any
	_ = json.Unmarshal([]byte(ourZone), &z1)
	core.SetZones(z1)
	r := start(t, core, t.TempDir())
	soon(t, "the zone", func() bool { return len(r.c.Zones()) == 1 })
	tr, ok := r.c.NowPlaying("odx", false)
	if !ok || tr.Title != "So What" || tr.Album != "Kind of Blue" {
		t.Fatalf("now playing %+v %v", tr, ok)
	}
	before := r.changes.Load()

	var changed map[string]any
	_ = json.Unmarshal([]byte(`{"zone_id":"z1","display_name":"odx","state":"playing",
	 "outputs":[{"output_id":"o1","zone_id":"z1","display_name":"odx"}],
	 "now_playing":{"seek_position":0,"length":200,"image_key":"img-2","three_line":{"line1":"Freddie Freeloader","line2":"Miles Davis","line3":"Kind of Blue"}}}`), &changed)
	core.Changed(map[string]any{"zones_changed": []any{changed}})
	soon(t, "the next track", func() bool { tr, _ := r.c.NowPlaying("odx", false); return tr.Title == "Freddie Freeloader" })
	soon(t, "a change notice", func() bool { return r.changes.Load() > before })

	core.Changed(map[string]any{"zones_seek_changed": []any{map[string]any{"zone_id": "z1", "seek_position": 42, "queue_time_remaining": 100}}})
	soon(t, "the seek", func() bool {
		tr, _ := r.c.NowPlaying("odx", false)
		return tr.Position >= 42*time.Second && tr.Position < 44*time.Second
	})

	core.Changed(map[string]any{"zones_added": []any{map[string]any{"zone_id": "k", "display_name": "Kitchen", "state": "stopped"}}})
	soon(t, "the added zone", func() bool { return len(r.c.Zones()) == 2 })
	core.Changed(map[string]any{"zones_removed": []any{"z1"}})
	soon(t, "the removed zone", func() bool { return len(r.c.Zones()) == 1 })
	if _, ok := r.c.NowPlaying("odx", false); ok {
		t.Fatal("a removed zone still plays")
	}
}

func TestImagesAreFetchedOnceAtABoundedSize(t *testing.T) {
	core := roontest.New(t)
	core.Approved = true
	jpeg := append([]byte{0xff, 0xd8, 0xff, 0xe0, 0, 0x10, 'J', 'F', 'I', 'F', 0}, bytes.Repeat([]byte{1}, 100)...)
	core.SetImage("img-1", "image/jpeg", jpeg)
	core.SetImage("bad", "image/jpeg", []byte("<html><script>x</script></html>"))
	r := start(t, core, t.TempDir())
	soon(t, "connected", func() bool { return r.c.Status().State == "connected" })
	ctx := context.Background()
	body, ctype, err := r.c.Image(ctx, "img-1")
	if err != nil || ctype != "image/jpeg" || !bytes.Equal(body, jpeg) {
		t.Fatalf("image %q %d %v", ctype, len(body), err)
	}
	if _, _, err := r.c.Image(ctx, "img-1"); err != nil {
		t.Fatal(err)
	}
	reqs := core.ImageRequests()
	if len(reqs) != 1 {
		t.Fatalf("fetched %d times", len(reqs))
	}
	if q := reqs[0]; q["image_key"] != "img-1" || q["scale"] != "fit" || q["width"] != float64(ImageSize) || q["height"] != float64(ImageSize) || q["format"] != "image/jpeg" {
		t.Fatalf("request %v", q)
	}
	if _, _, err := r.c.Image(ctx, "missing"); err == nil {
		t.Fatal("a missing image was served")
	}
	if _, _, err := r.c.Image(ctx, "bad"); err == nil {
		t.Fatal("something that is not an image was served")
	}
}

func TestTheCoresRequestsAreAnswered(t *testing.T) {
	core := roontest.New(t)
	core.Approved = true
	r := start(t, core, t.TempDir())
	soon(t, "connected", func() bool { return r.c.Status().State == "connected" })
	m, err := core.Request("com.roonlabs.ping:1/ping", nil)
	if err != nil || m.Verb != "COMPLETE" || m.Name != "Success" {
		t.Fatalf("ping: %+v %v", m, err)
	}
	m, err = core.Request("com.roonlabs.status:1/subscribe_status", map[string]any{"subscription_key": 0})
	if err != nil || m.Verb != "CONTINUE" || m.Name != "Subscribed" || !bytes.Contains(m.Body, []byte(`"is_error":false`)) || !bytes.Contains(m.Body, []byte(`"message"`)) {
		t.Fatalf("status: %+v %s %v", m, m.Body, err)
	}
	m, err = core.Request("com.roonlabs.nothing:1/what", nil)
	if err != nil || m.Verb != "COMPLETE" || m.Name != "InvalidRequest" {
		t.Fatalf("unknown service: %+v %v", m, err)
	}
}

func TestItReconnectsAfterTheCoreDrops(t *testing.T) {
	core := roontest.New(t)
	core.Approved = true
	var z1 map[string]any
	_ = json.Unmarshal([]byte(ourZone), &z1)
	core.SetZones(z1)
	r := start(t, core, t.TempDir())
	soon(t, "the zone", func() bool { return len(r.c.Zones()) == 1 })
	core.SetZones()
	core.Drop()
	soon(t, "reconnected with the new zones", func() bool {
		return r.c.Status().State == "connected" && len(r.c.Zones()) == 0 && core.Connections() == 1 && core.Subscribed()
	})
	if n := len(core.Registrations()); n < 2 {
		t.Fatalf("registered %d times", n)
	}
}

func TestWithNoCoreItKeepsLooking(t *testing.T) {
	c := New(Config{Host: "127.0.0.1", Port: 1, DataDir: t.TempDir(), Backoff: 10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	soon(t, "looking", func() bool {
		st := c.Status()
		return st.State == "looking" && bytes.Contains([]byte(st.Detail), []byte("no Roon Core"))
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if st := c.Status(); st.State != "off" {
		t.Fatalf("after Run: %+v", st)
	}
}

func TestThePortIsFoundBySoodOrTheDefaults(t *testing.T) {
	core := roontest.New(t)
	core.Approved = true
	sood, _ := fakeSood(t, soodReply("service_id", roonServiceID, "unique_id", "u1", "http_port", itoa(core.Port())))
	c := New(Config{Host: "127.0.0.1", SoodPort: sood, Ports: []int{1}, DataDir: t.TempDir()})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	soon(t, "connected through SOOD", func() bool { return c.Status().State == "connected" })
	cancel()

	// No SOOD answer: the default ports are tried in turn.
	silent, _ := fakeSood(t, nil)
	c2 := New(Config{Host: "127.0.0.1", SoodPort: silent, SoodWait: 50 * time.Millisecond, Ports: []int{1, core.Port()}, DataDir: t.TempDir()})
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	go c2.Run(ctx2)
	soon(t, "connected on a default port", func() bool { return c2.Status().State == "connected" })
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }
