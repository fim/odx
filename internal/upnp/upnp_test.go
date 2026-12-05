package upnp

import (
	"context"
	"encoding/xml"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/streamer"
)

var _ streamer.Frontend = (*Renderer)(nil)

func testRenderer(t *testing.T, dir string) (*Renderer, *fakeSink) {
	t.Helper()
	sink := newFakeSink()
	r := New(streamer.Config{Name: "odx", Host: "127.0.0.1", Dec: &fakeDecoder{}, Sink: sink, Logf: testLog(t), DataDir: dir})
	r.opt = testOptions()
	r.opt.ports = []int{0}
	r.opt.ssdp = false // the LAN's multicast group is not for tests; ssdp_test.go covers discovery on loopback
	return r, sink
}

// start runs r until the test ends or stop is called, and waits for it to be ready.
func start(t *testing.T, r *Renderer) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	stopped := false
	stop = func() error {
		if stopped {
			return nil
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("Run did not return after its context was cancelled")
			return nil
		}
	}
	t.Cleanup(func() { stop() })
	eventually(t, "the renderer to be ready", func() bool {
		s := r.Status()
		if s.State == "error" {
			t.Fatalf("Run failed: %s", s.Detail)
		}
		return s.State == "ready"
	})
	return stop
}

func TestRendererIsAFrontEnd(t *testing.T) {
	r, sink := testRenderer(t, t.TempDir())
	if r.ID() != "upnp" || r.Name() != "UPnP / DLNA renderer" {
		t.Fatalf("%q %q", r.ID(), r.Name())
	}
	if s := r.Status(); s.State != "starting" {
		t.Fatalf("status before Run: %+v", s)
	}
	stop := start(t, r)
	if s := r.Status(); !strings.Contains(s.Detail, "odx") {
		t.Fatalf("status when ready: %+v", s)
	}
	loc := r.location()
	if !strings.HasPrefix(loc, "http://127.0.0.1:") {
		t.Fatalf("location %q", loc)
	}
	_, raw := get(t, loc)
	var d xmlDevice
	if err := xml.Unmarshal(raw, &d); err != nil || d.Device.FriendlyName != "odx" {
		t.Fatalf("%v: %s", err, raw)
	}

	// Playing shows in the status; stopping the front end ends the session.
	media := newMediaServer(t)
	sink.budget = 0
	base := strings.TrimSuffix(loc, "/upnp/device.xml")
	h := &harness{t: t, sink: sink, media: media, base: base}
	h.avt("SetAVTransportURI", "CurrentURI", media.file("/a.flac", "audio/flac", fakeTrack(8000, 4000)), "CurrentURIMetaData", "")
	h.play()
	eventually(t, "the status to say playing", func() bool { return r.Status().State == "playing" })
	if err := stop(); err != nil {
		t.Fatalf("Run returned %v", err)
	}
	if _, _, closed, _ := sink.last().snapshot(); !closed {
		t.Fatal("the session outlived the front end")
	}
	if c, err := net.DialTimeout("tcp", strings.TrimPrefix(base, "http://"), time.Second); err == nil {
		c.Close()
		t.Fatal("the renderer still listens after Run returned")
	}
}

func TestTheUUIDIsKeptAcrossRuns(t *testing.T) {
	dir := t.TempDir()
	udn := func() string {
		r, _ := testRenderer(t, dir)
		stop := start(t, r)
		_, raw := get(t, r.location())
		var d xmlDevice
		if err := xml.Unmarshal(raw, &d); err != nil {
			t.Fatal(err)
		}
		if err := stop(); err != nil {
			t.Fatal(err)
		}
		return d.Device.UDN
	}
	first := udn()
	if !regexp.MustCompile(`^uuid:[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(first) {
		t.Fatalf("UDN %q", first)
	}
	if again := udn(); again != first {
		t.Fatalf("the UDN changed between runs: %q then %q", first, again)
	}
	saved, err := os.ReadFile(filepath.Join(dir, "upnp-uuid"))
	if err != nil || "uuid:"+strings.TrimSpace(string(saved)) != first {
		t.Fatalf("saved %q (%v)", saved, err)
	}
	// A file that holds no UUID is replaced, not advertised.
	if err := os.WriteFile(filepath.Join(dir, "upnp-uuid"), []byte("<html>not a uuid"), 0o600); err != nil {
		t.Fatal(err)
	}
	if replaced := udn(); replaced == first || !strings.HasPrefix(replaced, "uuid:") || strings.Contains(replaced, "<") {
		t.Fatalf("UDN from a damaged file: %q", replaced)
	}
	// Without a data directory the UUID still does not change between runs.
	a, _ := deviceUUID("", "odx", "192.0.2.1")
	b, _ := deviceUUID("", "odx", "192.0.2.1")
	if a != b || a == "" {
		t.Fatalf("UUIDs without a data directory: %q, %q", a, b)
	}
}

func TestRunCanBeRepeated(t *testing.T) {
	r, _ := testRenderer(t, t.TempDir())
	for i := 0; i < 2; i++ {
		stop := start(t, r)
		if err := stop(); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
		if s := r.Status(); s.State != "starting" {
			t.Fatalf("status after run %d: %+v", i, s)
		}
	}
}

func TestRunFailsWithoutAnAddress(t *testing.T) {
	for name, cfg := range map[string]streamer.Config{
		"no host":      {Name: "x", Dec: &fakeDecoder{}, Sink: newFakeSink()},
		"not an IP":    {Name: "x", Host: "gateway.local", Dec: &fakeDecoder{}, Sink: newFakeSink()},
		"no sink":      {Name: "x", Host: "127.0.0.1", Dec: &fakeDecoder{}},
		"no decoder":   {Name: "x", Host: "127.0.0.1", Sink: newFakeSink()},
		"not our host": {Name: "x", Host: "192.0.2.1", Dec: &fakeDecoder{}, Sink: newFakeSink()},
	} {
		r := New(cfg)
		r.opt.ports = []int{0}
		r.opt.ssdp = false
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := r.Run(ctx)
		cancel()
		if err == nil {
			t.Errorf("%s: Run returned nil", name)
		}
		if s := r.Status(); s.State != "error" || s.Detail == "" {
			t.Errorf("%s: status %+v", name, s)
		}
	}
}

func TestAPortInUseFallsBackToAnother(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	r, _ := testRenderer(t, t.TempDir())
	r.opt.ports = []int{ln.Addr().(*net.TCPAddr).Port, 0}
	start(t, r)
	if loc := r.location(); strings.Contains(loc, ln.Addr().String()) || loc == "" {
		t.Fatalf("location %q", loc)
	}
}
