package gateway_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/roon"
	"github.com/fim/odx/internal/roon/roontest"
	"github.com/fim/odx/internal/streamer"
)

// A Roon zone playing to the gateway, as the transport service describes it.
func roonZone(zoneName, outputName, title string, imageKey string) map[string]any {
	np := map[string]any{"seek_position": 61, "length": 545,
		"three_line": map[string]any{"line1": title, "line2": "Miles Davis", "line3": "Kind of Blue"},
		"two_line":   map[string]any{"line1": title, "line2": "Miles Davis"}, "one_line": map[string]any{"line1": title}}
	if imageKey != "" {
		np["image_key"] = imageKey
	}
	return map[string]any{"zone_id": "z-" + zoneName, "display_name": zoneName, "state": "playing",
		"outputs":     []any{map[string]any{"output_id": "o-" + zoneName, "zone_id": "z-" + zoneName, "display_name": outputName}},
		"now_playing": np}
}

var roonJPEG = append([]byte{0xff, 0xd8, 0xff, 0xe0, 0, 0x10, 'J', 'F', 'I', 'F', 0}, bytes.Repeat([]byte{7}, 64)...)

func startWithRoon(t *testing.T, core *roontest.Core) *streamerRig {
	t.Helper()
	return startStreamer(t, func(c *gateway.Config) {
		c.Streamer.Roon = &roon.Config{Host: "127.0.0.1", Port: core.Port(), Grace: 50 * time.Millisecond,
			Backoff: 20 * time.Millisecond, MaxBackoff: 50 * time.Millisecond}
	})
}

func (r *streamerRig) roonState() string {
	s, _ := dig(r.state(), "roon", "state").(string)
	return s
}

func openPlaying(t *testing.T, r *streamerRig, source, controller string) streamer.Session {
	t.Helper()
	s, err := r.gw.Sink().Open(source, controller, streamer.Controls{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if _, err := s.Begin(streamer.Format{Rate: 44100, Channels: 2, Bits: 16}, streamer.Meta{}); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestASqueezeboxSessionFromRoonShowsRoonsNowPlaying(t *testing.T) {
	core := roontest.New(t)
	core.Approved = true
	core.SetZones(roonZone("odx", "odx", "So What", "img-1"), roonZone("Kitchen", "Kitchen", "Other", "img-k"))
	core.SetImage("img-1", "image/jpeg", roonJPEG)
	r := startWithRoon(t, core)
	soon(t, "connected to Roon", func() bool { return r.roonState() == "connected" })
	if c := dig(r.state(), "roon", "core"); c != "Fake Core" {
		t.Errorf("core %v", c)
	}
	openPlaying(t, r, "squeezebox", "Roon")
	var st map[string]any
	soon(t, "Roon's track", func() bool { st = r.state(); return dig(st, "session", "meta", "title") == "So What" })
	if dig(st, "session", "meta", "artist") != "Miles Davis" || dig(st, "session", "meta", "album") != "Kind of Blue" ||
		dig(st, "session", "meta", "durationMs") != float64(545000) || dig(st, "session", "controller") != "Roon" {
		t.Fatalf("session %v", dig(st, "session"))
	}
	if p, _ := dig(st, "session", "positionMs").(float64); p < 61000 || p > 63000 {
		t.Errorf("position %v, want Roon's 61 s", p)
	}
	art, _ := dig(st, "session", "meta", "artUrl").(string)
	if !strings.HasPrefix(art, "/api/streamer/art?v=") {
		t.Fatalf("artUrl %q", art)
	}
	code, hdr, body := r.raw("GET", art)
	if code != 200 || hdr.Get("Content-Type") != "image/jpeg" || !bytes.Equal(body, roonJPEG) {
		t.Fatalf("art: %d %q %d bytes", code, hdr.Get("Content-Type"), len(body))
	}
	if q := core.ImageRequests(); len(q) != 1 || q[0]["image_key"] != "img-1" {
		t.Fatalf("image requests %v", q)
	}
	// The snapshot carries the title too, so pages read the new state when Roon moves on.
	r.waitFor(func(s gateway.Snapshot) bool { return s.Streamer != nil && s.Streamer.Title == "So What" })
	core.Changed(map[string]any{"zones_changed": []any{roonZone("odx", "odx", "Freddie Freeloader", "img-2")}})
	r.waitFor(func(s gateway.Snapshot) bool { return s.Streamer != nil && s.Streamer.Title == "Freddie Freeloader" })
}

func TestAnAirPlaySessionFromRoonCallingItselfITunesIsNamedRoon(t *testing.T) {
	core := roontest.New(t)
	core.Approved = true
	core.SetZones(roonZone("odx", "odx", "So What", ""))
	r := startWithRoon(t, core)
	soon(t, "connected to Roon", func() bool { return r.roonState() == "connected" })
	s := openPlaying(t, r, "airplay", "iTunes")
	s.SetMeta(streamer.Meta{Title: "What AirPlay said"})
	var st map[string]any
	soon(t, "Roon's track", func() bool { st = r.state(); return dig(st, "session", "meta", "title") == "So What" })
	if dig(st, "session", "controller") != "Roon" {
		t.Fatalf("controller %v", dig(st, "session", "controller"))
	}
	if dig(st, "session", "meta", "artUrl") != "" {
		t.Fatalf("no artwork from either, yet artUrl %v", dig(st, "session", "meta", "artUrl"))
	}
}

func TestSessionsNotFromRoonKeepTheirOwnMeta(t *testing.T) {
	core := roontest.New(t)
	core.Approved = true
	core.SetZones(roonZone("odx", "odx", "So What", "img-1"))
	r := startWithRoon(t, core)
	soon(t, "connected to Roon", func() bool { return r.roonState() == "connected" })
	for _, tc := range []struct{ source, controller string }{{"airplay", "Alex's iPhone"}, {"squeezebox", "Lyrion"}, {"upnp", "BubbleUPnP"}} {
		s := openPlaying(t, r, tc.source, tc.controller)
		s.SetMeta(streamer.Meta{Title: "Its own"})
		st := r.state()
		if dig(st, "session", "meta", "title") != "Its own" || dig(st, "session", "controller") != tc.controller {
			t.Errorf("%s from %s: %v", tc.source, tc.controller, dig(st, "session"))
		}
		s.Close()
	}
}

func TestTheOneZonePlayingIsTakenOnlyForASessionKnownToBeRoons(t *testing.T) {
	core := roontest.New(t)
	core.Approved = true
	core.SetZones(roonZone("Listening room", "Listening room", "So What", "")) // renamed by the owner
	r := startWithRoon(t, core)
	soon(t, "connected to Roon", func() bool { return r.roonState() == "connected" })
	s := openPlaying(t, r, "airplay", "iTunes") // could be iTunes itself
	s.SetMeta(streamer.Meta{Title: "Its own"})
	if st := r.state(); dig(st, "session", "meta", "title") != "Its own" {
		t.Fatalf("an iTunes session took the only playing zone's track: %v", dig(st, "session"))
	}
	s.Close()
	openPlaying(t, r, "squeezebox", "Roon")
	if st := r.state(); dig(st, "session", "meta", "title") != "So What" {
		t.Fatalf("Roon's Squeezebox session did not take the only playing zone: %v", dig(st, "session"))
	}
}

func TestTheRoonStatusSaysWhenItWaitsForApproval(t *testing.T) {
	core := roontest.New(t)
	r := startWithRoon(t, core)
	soon(t, "waiting for approval", func() bool { return r.roonState() == "waiting for approval" })
	if d, _ := dig(r.state(), "roon", "detail").(string); !strings.Contains(d, "Settings") || !strings.Contains(d, "Extensions") {
		t.Errorf("detail %q", d)
	}
	core.Approve()
	soon(t, "connected", func() bool { return r.roonState() == "connected" })
}

func TestWithoutRoonTheStatusIsOff(t *testing.T) {
	r := startStreamer(t, nil)
	st := r.state()
	if dig(st, "roon", "state") != "off" {
		b, _ := json.Marshal(dig(st, "roon"))
		t.Fatalf("roon %s", b)
	}
}
