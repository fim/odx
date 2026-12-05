package upnp

import (
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSubscribingBringsTheWholeStateThenTheChanges(t *testing.T) {
	h := newHarness(t)
	ev := newEventSink(t)
	resp := h.subscribe("AVTransport", map[string]string{"CALLBACK": "<" + ev.URL + "/events/avt>", "NT": "upnp:event", "TIMEOUT": "Second-300"})
	sid := resp.Header.Get("SID")
	if resp.StatusCode != 200 || !strings.HasPrefix(sid, "uuid:") || resp.Header.Get("TIMEOUT") != "Second-300" {
		t.Fatalf("SUBSCRIBE: %d SID %q TIMEOUT %q", resp.StatusCode, sid, resp.Header.Get("TIMEOUT"))
	}
	first := ev.wait(t, "TransportState", "NO_MEDIA_PRESENT")
	if first.Seq != "0" || first.SID != sid || first.NT != "upnp:event" || first.NTS != "upnp:propchange" {
		t.Fatalf("the initial event: %+v", first)
	}
	for _, v := range []string{"TransportStatus", "CurrentPlayMode", "TransportPlaySpeed", "NumberOfTracks", "CurrentTrack", "CurrentTrackDuration",
		"CurrentMediaDuration", "CurrentTrackURI", "CurrentTrackMetaData", "AVTransportURI", "AVTransportURIMetaData", "NextAVTransportURI",
		"NextAVTransportURIMetaData", "CurrentTransportActions", "PlaybackStorageMedium", "PossiblePlaybackStorageMedia"} {
		if _, ok := first.Vars[v]; !ok {
			t.Errorf("the initial event lacks %s", v)
		}
	}
	if !strings.Contains(string(first.Body), `&lt;Event xmlns="urn:schemas-upnp-org:metadata-1-0/AVT/"&gt;&lt;InstanceID val="0"&gt;`) {
		t.Fatalf("LastChange is not an escaped AVT event document: %s", first.Body)
	}

	url := h.media.file("/a.flac", "audio/flac", fakeTrack(8000, 800))
	meta := didlFor(url, "audio/flac", "Fran & Dance", "0:05:49")
	h.avt("SetAVTransportURI", "CurrentURI", url, "CurrentURIMetaData", meta)
	e := ev.wait(t, "AVTransportURI", url)
	if e.Vars["TransportState"] != "STOPPED" || e.Vars["CurrentTrackDuration"] != "0:05:49" || e.Vars["CurrentTrackMetaData"] != meta || e.Vars["NumberOfTracks"] != "1" {
		t.Fatalf("the event after SetAVTransportURI: %v", e.Vars)
	}
	if _, again := e.Vars["CurrentPlayMode"]; again {
		t.Fatalf("an event repeated a variable that did not change: %v", e.Vars)
	}
	h.sink.budget = 0
	h.play()
	ev.wait(t, "TransportState", "PLAYING")
	h.sink.last().unlimited()
	ev.wait(t, "TransportState", "STOPPED")
	// Keys go up by one from zero, per subscription.
	for i, e := range ev.all() {
		if e.Seq != strconv.Itoa(i) || e.SID != sid {
			t.Fatalf("event %d has SEQ %s SID %s", i, e.Seq, e.SID)
		}
	}
}

func TestRenderingControlAndConnectionManagerEvents(t *testing.T) {
	h := newHarness(t)
	rc, cm := newEventSink(t), newEventSink(t)
	h.subscribe("RenderingControl", map[string]string{"CALLBACK": "<" + rc.URL + "/>", "NT": "upnp:event"})
	h.subscribe("ConnectionManager", map[string]string{"CALLBACK": "<" + cm.URL + "/>", "NT": "upnp:event"})
	first := rc.wait(t, "Volume", "100")
	if first.Vars["Mute"] != "0" || !strings.Contains(string(first.Body), `&lt;Volume channel="Master" val="100"/&gt;`) ||
		!strings.Contains(string(first.Body), "urn:schemas-upnp-org:metadata-1-0/RCS/") {
		t.Fatalf("the initial RenderingControl event: %s", first.Body)
	}
	h.must("RenderingControl", "SetVolume", "InstanceID", "0", "Channel", "Master", "DesiredVolume", "30")
	rc.wait(t, "Volume", "30")
	h.must("RenderingControl", "SetMute", "InstanceID", "0", "Channel", "Master", "DesiredMute", "1")
	rc.wait(t, "Mute", "1")

	e := cm.wait(t, "CurrentConnectionIDs", "0")
	if e.Seq != "0" || !strings.Contains(e.Vars["SinkProtocolInfo"], "http-get:*:audio/flac:*") {
		t.Fatalf("the initial ConnectionManager event: %v", e.Vars)
	}
	if _, ok := e.Vars["SourceProtocolInfo"]; !ok || strings.Contains(string(e.Body), "LastChange") {
		t.Fatalf("ConnectionManager events its variables themselves: %s", e.Body)
	}
}

func TestEventsAreModerated(t *testing.T) {
	o := testOptions()
	o.eventGap = 150 * time.Millisecond
	h := newHarnessWith(t, o)
	ev := newEventSink(t)
	h.subscribe("RenderingControl", map[string]string{"CALLBACK": "<" + ev.URL + "/>", "NT": "upnp:event"})
	ev.wait(t, "Volume", "100")
	for v := 1; v <= 30; v++ {
		h.must("RenderingControl", "SetVolume", "InstanceID", "0", "Channel", "Master", "DesiredVolume", strconv.Itoa(v))
	}
	ev.wait(t, "Volume", "30")
	if n := len(ev.all()); n > 5 {
		t.Fatalf("%d events for a burst of 30 changes", n)
	}
}

func TestRenewingAndUnsubscribing(t *testing.T) {
	h := newHarness(t)
	ev := newEventSink(t)
	sid := h.subscribe("RenderingControl", map[string]string{"CALLBACK": "<" + ev.URL + "/>", "NT": "upnp:event", "TIMEOUT": "Second-infinite"}).Header.Get("SID")
	ev.wait(t, "Volume", "100")

	resp := h.subscribe("RenderingControl", map[string]string{"SID": sid, "TIMEOUT": "Second-600"})
	if resp.StatusCode != 200 || resp.Header.Get("SID") != sid || resp.Header.Get("TIMEOUT") != "Second-600" {
		t.Fatalf("renewal: %d %v", resp.StatusCode, resp.Header)
	}
	for name, tc := range map[string]struct {
		method string
		header map[string]string
		want   int
	}{
		"a renewal that also names a callback": {"SUBSCRIBE", map[string]string{"SID": sid, "CALLBACK": "<" + ev.URL + "/>", "NT": "upnp:event"}, 400},
		"a renewal of an unknown subscription": {"SUBSCRIBE", map[string]string{"SID": "uuid:nobody"}, 412},
		"no callback":                          {"SUBSCRIBE", map[string]string{"NT": "upnp:event"}, 412},
		"a callback that is no http URL":       {"SUBSCRIBE", map[string]string{"CALLBACK": "<ftp://192.0.2.1/x>", "NT": "upnp:event"}, 412},
		"a callback without brackets":          {"SUBSCRIBE", map[string]string{"CALLBACK": "garbage", "NT": "upnp:event"}, 412},
		"another notification type":            {"SUBSCRIBE", map[string]string{"CALLBACK": "<" + ev.URL + "/>", "NT": "upnp:other"}, 412},
		"unsubscribing nobody":                 {"UNSUBSCRIBE", map[string]string{"SID": "uuid:nobody"}, 412},
		"unsubscribing without a SID":          {"UNSUBSCRIBE", nil, 412},
		"unsubscribing with a callback":        {"UNSUBSCRIBE", map[string]string{"SID": sid, "NT": "upnp:event"}, 400},
		"a GET":                                {"GET", nil, 405},
	} {
		if got := h.gena(tc.method, "RenderingControl", tc.header).StatusCode; got != tc.want {
			t.Errorf("%s: HTTP %d, want %d", name, got, tc.want)
		}
	}
	if got := h.gena("SUBSCRIBE", "Tuner", map[string]string{"CALLBACK": "<" + ev.URL + "/>", "NT": "upnp:event"}).StatusCode; got != 404 {
		t.Errorf("subscribing to an unknown service: HTTP %d", got)
	}

	if got := h.gena("UNSUBSCRIBE", "RenderingControl", map[string]string{"SID": sid}).StatusCode; got != 200 {
		t.Fatalf("UNSUBSCRIBE: HTTP %d", got)
	}
	if got := h.gena("UNSUBSCRIBE", "RenderingControl", map[string]string{"SID": sid}).StatusCode; got != 412 {
		t.Fatalf("a second UNSUBSCRIBE: HTTP %d", got)
	}
	n := len(ev.all())
	h.must("RenderingControl", "SetVolume", "InstanceID", "0", "Channel", "Master", "DesiredVolume", "30")
	time.Sleep(40 * time.Millisecond)
	if len(ev.all()) != n {
		t.Fatal("an event arrived after unsubscribing")
	}
}

func TestSubscriptionsExpire(t *testing.T) {
	h := newHarness(t)
	ev := newEventSink(t)
	resp := h.subscribe("RenderingControl", map[string]string{"CALLBACK": "<" + ev.URL + "/>", "NT": "upnp:event", "TIMEOUT": "Second-1"})
	sid := resp.Header.Get("SID")
	if resp.Header.Get("TIMEOUT") != "Second-1" {
		t.Fatalf("granted %q", resp.Header.Get("TIMEOUT"))
	}
	ev.wait(t, "Volume", "100")
	time.Sleep(1100 * time.Millisecond)
	if got := h.subscribe("RenderingControl", map[string]string{"SID": sid}).StatusCode; got != 412 {
		t.Fatalf("renewing an expired subscription: HTTP %d", got)
	}
	n := len(ev.all())
	h.must("RenderingControl", "SetVolume", "InstanceID", "0", "Channel", "Master", "DesiredVolume", "30")
	time.Sleep(40 * time.Millisecond)
	if len(ev.all()) != n {
		t.Fatal("an event went to an expired subscription")
	}
	// A request for longer than the renderer grants is cut to its limit.
	if got := h.subscribe("RenderingControl", map[string]string{"CALLBACK": "<" + ev.URL + "/>", "NT": "upnp:event", "TIMEOUT": "Second-999999"}).Header.Get("TIMEOUT"); got != "Second-1800" {
		t.Fatalf("granted %q", got)
	}
}

func TestADeadSubscriberDoesNotHoldUpTheOthers(t *testing.T) {
	h := newHarness(t)
	// A callback nobody listens on, listed first; the second URL of the same subscription is tried next.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://" + ln.Addr().String() + "/"
	ln.Close()
	ev, other := newEventSink(t), newEventSink(t)
	h.subscribe("RenderingControl", map[string]string{"CALLBACK": "<" + dead + ">", "NT": "upnp:event"})
	h.subscribe("RenderingControl", map[string]string{"CALLBACK": "<" + dead + "> <" + ev.URL + "/>", "NT": "upnp:event"})
	h.subscribe("RenderingControl", map[string]string{"CALLBACK": "<" + other.URL + "/>", "NT": "upnp:event"})
	h.must("RenderingControl", "SetVolume", "InstanceID", "0", "Channel", "Master", "DesiredVolume", "30")
	ev.wait(t, "Volume", "30")
	other.wait(t, "Volume", "30")
}
