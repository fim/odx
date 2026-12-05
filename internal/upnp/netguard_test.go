package upnp

import (
	"context"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/fim/odx/internal/streamer"
)

func TestDialGuards(t *testing.T) {
	for addr, want := range map[string]struct{ peer, local bool }{
		"192.0.2.7:80":       {true, true}, // a host on a network
		"127.0.0.1:7341":     {false, true},
		"[::1]:7341":         {false, true},
		"0.0.0.0:7341":       {false, false},
		"[::]:7341":          {false, false},
		"169.254.169.254:80": {false, false},
		"239.255.255.250:80": {false, false},
		"gateway.local:80":   {false, false}, // a control sees addresses; what is none is refused
	} {
		if got := dialControl(false)("tcp", addr, nil) == nil; got != want.peer {
			t.Errorf("for a peer, dialling %s allowed: %v, want %v", addr, got, want.peer)
		}
		if got := dialControl(true)("tcp", addr, nil) == nil; got != want.local {
			t.Errorf("for this machine, dialling %s allowed: %v, want %v", addr, got, want.local)
		}
	}
	if own := lanAddress(); own != "" {
		if dialControl(false)("tcp", net.JoinHostPort(own, "80"), nil) == nil {
			t.Errorf("for a peer, dialling this machine's %s is allowed", own)
		}
		if dialControl(true)("tcp", net.JoinHostPort(own, "80"), nil) != nil {
			t.Errorf("for this machine, dialling its own %s is refused", own)
		}
		if !ownAddress(net.ParseIP(own)) || streamer.Reachable(net.ParseIP(own)) {
			t.Errorf("%s is this machine's", own)
		}
	}
	if ownAddress(net.ParseIP("192.0.2.7")) || ownAddress(nil) || !ownAddress(net.ParseIP("127.0.0.1")) {
		t.Error("ownAddress")
	}
}

// A SHOUTcast server is spoken to over a connection of the renderer's own making: it is dialled under the guard too.
func TestTheICYConnectionIsGuarded(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			accepted <- struct{}{}
			c.Close()
		}
	}()
	u, _ := url.Parse("http://" + ln.Addr().String() + "/;stream.mp3")
	if resp, err := newFetcher(false, nil).fetchICY(context.Background(), u); err == nil {
		resp.Body.Close()
		t.Fatal("a peer's SHOUTcast URL on this machine was connected to")
	}
	select {
	case <-accepted:
		t.Fatal("a connection reached this machine")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestArtworkIsNotFetchedFromWhereATrackCouldNotBe(t *testing.T) {
	const track = "http://192.0.2.7:9000/music/a.flac"
	for art, want := range map[string]struct{ peer, local string }{
		"http://192.0.2.7/art.jpg":       {"http://192.0.2.7/art.jpg", "http://192.0.2.7/art.jpg"},
		"art/1.jpg":                      {"http://192.0.2.7:9000/music/art/1.jpg", "http://192.0.2.7:9000/music/art/1.jpg"},
		"http://127.0.0.1:7341/api/x":    {"", "http://127.0.0.1:7341/api/x"},
		"http://[::1]:7341/api/x":        {"", "http://[::1]:7341/api/x"},
		"http://0.0.0.0:7341/api/x":      {"", ""},
		"http://169.254.169.254/latest":  {"", ""},
		"file:///etc/passwd":             {"", ""},
		"http://covers.example/a/b.jpg":  {"http://covers.example/a/b.jpg", "http://covers.example/a/b.jpg"},
		"data:image/png;base64,iVBORw0=": {"data:image/png;base64,iVBORw0=", "data:image/png;base64,iVBORw0="},
	} {
		if got := artURL(art, track, false); got != want.peer {
			t.Errorf("for a peer, artURL(%q) = %q, want %q", art, got, want.peer)
		}
		if got := artURL(art, track, true); got != want.local {
			t.Errorf("for this machine, artURL(%q) = %q, want %q", art, got, want.local)
		}
	}
}
