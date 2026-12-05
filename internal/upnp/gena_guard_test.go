package upnp

import (
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// elsewhere stands for requests that do not come from this machine. The tests' requests all come from 127.0.0.1,
// which is this machine; with this the renderer treats them as a LAN peer's, and every guard stays as it is.
func elsewhere(o options) options {
	o.thisMachine = func(net.IP) bool { return false }
	return o
}

// The finding: any http callback was accepted, so a peer could have the renderer send events (the whole state
// first, metadata included) to any host it named.
func TestEventsGoOnlyToTheSubscribersOwnAddress(t *testing.T) {
	h := newHarness(t)
	ev := newEventSink(t)
	port := ev.Listener.Addr().(*net.TCPAddr).Port
	for name, cb := range map[string]string{
		"another host":                 fmt.Sprintf("<http://192.0.2.1:%d/>", port),
		"a name":                       fmt.Sprintf("<http://localhost:%d/>", port),
		"this machine's other face":    fmt.Sprintf("<http://[::1]:%d/>", port),
		"another host and then a name": fmt.Sprintf("<http://192.0.2.1:%d/> <http://localhost:%d/>", port, port),
	} {
		if got := h.subscribe("RenderingControl", map[string]string{"CALLBACK": cb, "NT": "upnp:event"}).StatusCode; got != http.StatusPreconditionFailed {
			t.Errorf("a callback to %s: HTTP %d, want 412", name, got)
		}
	}
	time.Sleep(30 * time.Millisecond)
	if n := len(ev.all()); n != 0 {
		t.Fatalf("%d events were sent for subscriptions that were refused", n)
	}
	// Of several callbacks the subscriber's own is kept.
	resp := h.subscribe("RenderingControl", map[string]string{"CALLBACK": "<http://192.0.2.1/> <" + ev.URL + "/>", "NT": "upnp:event"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("a subscription with its own address among the callbacks: HTTP %d", resp.StatusCode)
	}
	ev.wait(t, "Volume", "100")
}

// A control point on this machine (Roon's Core runs on the gateway's Mac) is sent its events at its own address.
// One elsewhere is never sent anything at an address of this machine: the events are dialled under
// streamer.GuardDial.
func TestEventsToAPeerAreDialledUnderTheGuard(t *testing.T) {
	h := newHarnessWith(t, elsewhere(testOptions()))
	ev := newEventSink(t)
	resp := h.subscribe("RenderingControl", map[string]string{"CALLBACK": "<" + ev.URL + "/>", "NT": "upnp:event"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SUBSCRIBE: HTTP %d", resp.StatusCode)
	}
	sid := resp.Header.Get("SID")
	gone := func() bool {
		return h.gena("SUBSCRIBE", "RenderingControl", map[string]string{"SID": sid}).StatusCode == http.StatusPreconditionFailed
	}
	for v := 1; v <= 50 && !gone(); v++ {
		h.must("RenderingControl", "SetVolume", "InstanceID", "0", "Channel", "Master", "DesiredVolume", fmt.Sprint(v))
		eventuallyQuiet(h)
	}
	if n := len(ev.all()); n != 0 {
		t.Fatalf("%d events reached an address of this machine for a subscriber that is not on it", n)
	}
	if !gone() {
		t.Fatal("a subscription whose events cannot be sent is still held")
	}
}

// The finding: 32 subscriptions nobody listens for locked every control point out for half an hour. One address
// now holds eight at most and a ninth replaces its own oldest; nobody else's is touched.
func TestOneAddressCannotCrowdOutTheOthers(t *testing.T) {
	h := newHarness(t)
	ev := newEventSink(t)
	var sids []string
	for i := 0; i < maxSubsPerSource+3; i++ {
		resp := h.subscribe("ConnectionManager", map[string]string{"CALLBACK": fmt.Sprintf("<%s/%d>", ev.URL, i), "NT": "upnp:event"})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("subscription %d: HTTP %d", i, resp.StatusCode)
		}
		sids = append(sids, resp.Header.Get("SID"))
	}
	for i, sid := range sids {
		got := h.gena("SUBSCRIBE", "ConnectionManager", map[string]string{"SID": sid}).StatusCode
		if want := map[bool]int{true: http.StatusPreconditionFailed, false: http.StatusOK}[i < 3]; got != want {
			t.Errorf("renewing subscription %d of %d: HTTP %d, want %d", i, len(sids), got, want)
		}
	}

	// Across addresses: a new subscriber is always let in, at the cost of whoever holds the most.
	e := newEventer("", testOptions(), func(string, ...any) {}, func() []kv { return nil })
	defer e.close()
	dead := []string{"http://127.0.0.1:1/"}
	first := map[string]string{}
	for i := 0; i < maxSubscriptions; i++ {
		src := fmt.Sprintf("192.0.2.%d", 1+i%4) // four addresses, eight each
		sid := e.subscribe(dead, 1800, src, false)
		if sid == "" {
			t.Fatalf("subscription %d from %s was refused", i, src)
		}
		if _, ok := first[src]; !ok {
			first[src] = sid
		}
	}
	sid := e.subscribe(dead, 1800, "192.0.2.99", false)
	if sid == "" {
		t.Fatal("a fifth address was refused while four others hold every subscription")
	}
	if !e.renew(sid, 1800) {
		t.Fatal("the newcomer's subscription is not held")
	}
	evicted := 0
	for _, s := range first {
		if !e.renew(s, 1800) {
			evicted++
		}
	}
	if evicted != 1 {
		t.Fatalf("%d of the four oldest subscriptions were dropped to let one in, want 1", evicted)
	}
	e.mu.Lock()
	n := len(e.subs)
	e.mu.Unlock()
	if n != maxSubscriptions {
		t.Fatalf("%d subscriptions held, want %d", n, maxSubscriptions)
	}
}

// The finding: the first event carried the whole state, including up to 512 kB of metadata a peer had set.
func TestEventedMetadataIsBounded(t *testing.T) {
	h := newHarness(t)
	ev := newEventSink(t)
	h.subscribe("AVTransport", map[string]string{"CALLBACK": "<" + ev.URL + "/>", "NT": "upnp:event"})
	url := h.media.file("/a.flac", "audio/flac", fakeTrack(8000, 80))
	big := strings.Replace(didlFor(url, "audio/flac", "Fran & Dance", "0:05:49"), "<upnp:class>",
		"<desc>"+strings.Repeat("padding &amp; more ", 12000)+"</desc><upnp:class>", 1)
	if len(big) < 200<<10 {
		t.Fatalf("the test's metadata is only %d bytes", len(big))
	}
	h.avt("SetAVTransportURI", "CurrentURI", url, "CurrentURIMetaData", big)
	h.avt("SetNextAVTransportURI", "NextURI", url, "NextURIMetaData", big)
	check := func(e event) {
		t.Helper()
		if len(e.Body) > 96<<10 {
			t.Fatalf("an event of %d bytes", len(e.Body))
		}
		for _, name := range []string{"CurrentTrackMetaData", "AVTransportURIMetaData", "NextAVTransportURIMetaData"} {
			v, ok := e.Vars[name]
			if !ok {
				continue
			}
			if len(v) > maxEventMeta {
				t.Fatalf("%s is %d bytes in an event", name, len(v))
			}
			leaves(t, []byte(v)) // fails unless well-formed
			item := parseDIDL(v)
			if item.Title != "Fran & Dance" || item.Artist != "Miles Davis" || item.Album != "Kind of Blue" || len(item.Res) != 1 ||
				item.Res[0].URL != url || item.Res[0].Duration != 5*time.Minute+49*time.Second || item.Res[0].MIME != "audio/flac" {
				t.Fatalf("%s in an event lost the track: %+v", name, item)
			}
		}
	}
	check(ev.wait(t, "AVTransportURI", url))
	check(ev.wait(t, "NextAVTransportURI", url))
	// A new subscriber's first event is the whole state: bounded too.
	late := newEventSink(t)
	h.subscribe("AVTransport", map[string]string{"CALLBACK": "<" + late.URL + "/>", "NT": "upnp:event"})
	first := late.wait(t, "AVTransportURI", url)
	if first.Vars["CurrentTrackMetaData"] == "" || first.Vars["NextAVTransportURIMetaData"] == "" {
		t.Fatalf("the first event lacks the metadata: %v", first.Vars)
	}
	check(first)
	// The control point that asks is told what was set, whole.
	if mi := h.avt("GetMediaInfo"); mi["CurrentURIMetaData"] != big {
		t.Fatalf("GetMediaInfo returned %d bytes of metadata, want the %d set", len(mi["CurrentURIMetaData"]), len(big))
	}
	// Metadata of an ordinary size is evented as it was set.
	small := didlFor(url, "audio/flac", "A", "0:00:01")
	h.avt("SetAVTransportURI", "CurrentURI", url, "CurrentURIMetaData", small)
	ev.wait(t, "CurrentTrackMetaData", small)

	// A URI is evented too, and cannot be cut short: one of absurd length is no resource.
	_, err := h.call("AVTransport", "SetAVTransportURI", "InstanceID", "0", "CurrentURI", url+"?"+strings.Repeat("x", maxURI), "CurrentURIMetaData", "")
	wantFault(t, err, 716)
}
