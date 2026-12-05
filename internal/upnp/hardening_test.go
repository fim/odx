package upnp

import (
	"bytes"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRequestsFromWebPagesAreRefused(t *testing.T) {
	h := newHarness(t)
	_, err := h.post("AVTransport", "Stop", envelope("AVTransport", "Stop", "InstanceID", "0"), map[string]string{"Origin": "http://evil.example", "Content-Type": "text/plain"})
	if f, ok := err.(*soapFault); !ok || f.HTTP != http.StatusForbidden {
		t.Fatalf("a browser's cross-origin POST: %v", err)
	}
	if got := h.gena("SUBSCRIBE", "AVTransport", map[string]string{"Origin": "http://evil.example", "CALLBACK": "<http://192.0.2.1/>", "NT": "upnp:event"}).StatusCode; got != http.StatusForbidden {
		t.Fatalf("a browser's SUBSCRIBE: HTTP %d", got)
	}
}

func TestASubscriberThatKeepsFailingIsDropped(t *testing.T) {
	h := newHarness(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://" + ln.Addr().String() + "/"
	ln.Close()
	sid := h.subscribe("RenderingControl", map[string]string{"CALLBACK": "<" + dead + ">", "NT": "upnp:event"}).Header.Get("SID")
	gone := func() bool {
		return h.gena("SUBSCRIBE", "RenderingControl", map[string]string{"SID": sid}).StatusCode == http.StatusPreconditionFailed
	}
	changeUntil(h, gone)
	if !gone() {
		t.Fatal("a subscriber nobody listens for is still subscribed after ten seconds of events")
	}
}

// changeUntil changes the volume, again and again, until done says so or ten seconds have gone. A count of changes
// would not do: several made within one gap between events are sent as one, and how many fit in a gap is the
// machine's speed (in a Linux container fifty changes made three events, and the subscriber was never dropped).
func changeUntil(h *harness, done func() bool) {
	h.t.Helper()
	for v, deadline := 1, time.Now().Add(10*time.Second); !done() && time.Now().Before(deadline); v++ {
		h.must("RenderingControl", "SetVolume", "InstanceID", "0", "Channel", "Master", "DesiredVolume", strconv.Itoa(1+v%50))
		eventuallyQuiet(h)
		time.Sleep(2 * time.Millisecond)
	}
}

// eventuallyQuiet gives the event senders a moment between changes, so each change is its own event.
func eventuallyQuiet(h *harness) {
	h.t.Helper()
	for i := 0; i < 3; i++ {
		h.must("RenderingControl", "GetVolume", "InstanceID", "0", "Channel", "Master")
	}
}

func TestSeekFallsBackToSkippingWhenTheServerIgnoresRanges(t *testing.T) {
	h := newHarness(t)
	h.sink.budget = 0
	url := h.media.plain("/a.mp3", "audio/mpeg", fakeMP3(32000)) // sends the whole file whatever is asked
	h.set(url, "audio/mpeg", "A", "0:00:04")
	h.play()
	h.waitState("PLAYING")
	h.avt("Seek", "Unit", "REL_TIME", "Target", "0:00:01")
	h.begins(2)
	s := h.sink.last()
	s.unlimited()
	h.waitState("STOPPED")
	reqs := h.media.requests("/a.mp3")
	if len(reqs) != 2 || !strings.HasPrefix(reqs[1].Range, "bytes=") {
		t.Fatalf("requests: %+v", reqs)
	}
	w, _, _, _ := s.snapshot()
	if !bytes.Equal(w[1].data, pcm(8000, 24000)) {
		t.Fatalf("after the seek the hub got %d bytes, want the last three seconds", len(w[1].data))
	}
}
