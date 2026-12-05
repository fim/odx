package upnp

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/streamer"
)

func esc(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

// didlFor is a one-track DIDL-Lite document as a control point sends it with SetAVTransportURI.
func didlFor(url, mime, title, duration string) string {
	dur := ""
	if duration != "" {
		dur = ` duration="` + duration + `"`
	}
	return `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/">` +
		`<item id="1" parentID="0" restricted="1"><dc:title>` + esc(title) + `</dc:title><upnp:artist>Miles Davis</upnp:artist><upnp:album>Kind of Blue</upnp:album>` +
		`<upnp:albumArtURI>http://192.0.2.10/art/1.jpg</upnp:albumArtURI>` +
		`<res protocolInfo="http-get:*:` + mime + `:*"` + dur + `>` + esc(url) + `</res>` +
		`<upnp:class>object.item.audioItem.musicTrack</upnp:class></item></DIDL-Lite>`
}

// set gives the renderer a track with metadata.
func (h *harness) set(url, mime, title, duration string) {
	h.t.Helper()
	h.avt("SetAVTransportURI", "CurrentURI", url, "CurrentURIMetaData", didlFor(url, mime, title, duration))
}

func (h *harness) play() {
	h.t.Helper()
	h.avt("Play", "Speed", "1")
}

// begins waits until the newest session has had n tracks begun and returns them.
func (h *harness) begins(n int) []fakeWriter {
	h.t.Helper()
	var out []fakeWriter
	eventually(h.t, fmt.Sprintf("%d tracks to have begun", n), func() bool {
		s := h.sink.last()
		if s == nil {
			return false
		}
		out, _, _, _ = s.snapshot()
		return len(out) >= n
	})
	return out
}

func (h *harness) relTime() string {
	h.t.Helper()
	return h.avt("GetPositionInfo")["RelTime"]
}

func TestPlaysWhatAControlPointSends(t *testing.T) {
	h := newHarness(t)
	url := h.media.file("/music/so-what.flac", "audio/flac", fakeTrack(8000, 4000))
	meta := didlFor(url, "audio/x-flac", "So What", "0:09:22.000")
	// In the style of BubbleUPnP (Cling): a standalone declaration, the metadata escaped as text.
	body := `<?xml version="1.0" encoding="utf-8" standalone="yes"?><s:Envelope s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/" xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>` +
		`<u:SetAVTransportURI xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><InstanceID>0</InstanceID><CurrentURI>` + esc(url) + `</CurrentURI>` +
		`<CurrentURIMetaData>` + esc(meta) + `</CurrentURIMetaData></u:SetAVTransportURI></s:Body></s:Envelope>`
	if _, err := h.post("AVTransport", "SetAVTransportURI", body, nil); err != nil {
		t.Fatal(err)
	}
	if got := h.state(); got != "STOPPED" {
		t.Fatalf("state after SetAVTransportURI: %s", got)
	}
	if h.sink.count() != 0 {
		t.Fatal("a session was opened before Play")
	}
	mi := h.avt("GetMediaInfo")
	if mi["CurrentURI"] != url || mi["CurrentURIMetaData"] != meta || mi["NrTracks"] != "1" || mi["MediaDuration"] != "0:09:22" || mi["PlayMedium"] != "NETWORK" {
		t.Fatalf("GetMediaInfo: %v", mi)
	}
	pi := h.avt("GetPositionInfo")
	if pi["Track"] != "1" || pi["TrackDuration"] != "0:09:22" || pi["TrackURI"] != url || pi["TrackMetaData"] != meta || pi["RelTime"] != "0:00:00" {
		t.Fatalf("GetPositionInfo: %v", pi)
	}
	if got := h.avt("GetCurrentTransportActions")["Actions"]; got != "Play" {
		t.Fatalf("actions when stopped: %q", got)
	}

	h.play()
	b := h.begins(1)
	h.waitState("STOPPED")
	s := h.sink.last()
	if s.source != "upnp" || !strings.Contains(s.controller, "BubbleUPnP") {
		t.Fatalf("session opened as %q by %q", s.source, s.controller)
	}
	b, _, _, _ = s.snapshot()
	if len(b) != 1 {
		t.Fatalf("%d tracks begun", len(b))
	}
	if b[0].format != (streamer.Format{Rate: 8000, Channels: 2, Bits: 16}) {
		t.Fatalf("format %+v", b[0].format)
	}
	want := streamer.Meta{Title: "So What", Artist: "Miles Davis", Album: "Kind of Blue", ArtURL: "http://192.0.2.10/art/1.jpg", Duration: 9*time.Minute + 22*time.Second}
	if b[0].meta != want {
		t.Fatalf("meta %+v", b[0].meta)
	}
	if !bytes.Equal(b[0].data, pcm(0, 4000)) {
		t.Fatalf("the hub got %d bytes, not the track's %d", len(b[0].data), 4000*8)
	}
	if !b[0].closed {
		t.Fatal("the track's writer was left open at its end")
	}
	if c := h.dec.last(); c.codec != "flac" {
		t.Fatalf("decoder hint %q", c.codec)
	}
	// The session is given back once nothing follows.
	eventually(t, "the session to be closed", func() bool { _, _, closed, _ := s.snapshot(); return closed })
	if got := h.relTime(); got != "0:00:00" {
		t.Fatalf("position after the end: %s", got)
	}
}

func TestMetadataArrivesInOtherShapes(t *testing.T) {
	h := newHarness(t)
	url := h.media.file("/a.flac", "audio/flac", fakeTrack(8000, 80))
	meta := didlFor(url, "audio/flac", "Blue in Green", "0:05:37")
	for name, arg := range map[string]string{
		"CDATA":              "<![CDATA[" + meta + "]]>",
		"not escaped at all": meta,
	} {
		body := "<?xml version=\"1.0\"?>\r\n<s:Envelope xmlns:s=\"http://schemas.xmlsoap.org/soap/envelope/\"><s:Body><u:SetAVTransportURI xmlns:u=\"urn:schemas-upnp-org:service:AVTransport:1\">" +
			"<InstanceID>0</InstanceID><CurrentURI>" + esc(url) + "</CurrentURI><CurrentURIMetaData>" + arg + "</CurrentURIMetaData></u:SetAVTransportURI></s:Body></s:Envelope>"
		if _, err := h.post("AVTransport", "SetAVTransportURI", body, map[string]string{"User-Agent": "mconnect"}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := h.avt("GetMediaInfo"); got["MediaDuration"] != "0:05:37" || !strings.Contains(got["CurrentURIMetaData"], "Blue in Green") {
			t.Fatalf("%s: %v", name, got)
		}
		h.avt("SetAVTransportURI", "CurrentURI", "", "CurrentURIMetaData", "")
	}
	// Metadata that is no DIDL at all still plays: there is only nothing to show.
	h.avt("SetAVTransportURI", "CurrentURI", url, "CurrentURIMetaData", "<<<not & xml")
	h.play()
	if b := h.begins(1); b[0].meta != (streamer.Meta{}) {
		t.Fatalf("meta %+v", b[0].meta)
	}
	h.waitState("STOPPED")
}

func TestPauseHoldsAndPlayResumes(t *testing.T) {
	h := newHarness(t)
	h.sink.budget = 100 * 8
	h.set(h.media.file("/a.flac", "audio/flac", fakeTrack(8000, 4000)), "audio/flac", "A", "0:00:01")
	_, err := h.call("AVTransport", "Pause", "InstanceID", "0")
	wantFault(t, err, 701) // nothing is playing yet
	h.play()
	h.waitState("PLAYING")
	s := h.sink.last()
	eventually(t, "the first 100 frames", func() bool { n, _ := s.Played(); return n == 100 })
	if got := h.avt("GetCurrentTransportActions")["Actions"]; got != "Pause,Stop,Seek" {
		t.Fatalf("actions when playing: %q", got)
	}

	h.avt("Pause")
	if got := h.state(); got != "PAUSED_PLAYBACK" {
		t.Fatalf("state %s", got)
	}
	if _, paused, _, _ := s.snapshot(); !paused {
		t.Fatal("the session was not paused")
	}
	if got := h.avt("GetCurrentTransportActions")["Actions"]; got != "Play,Stop,Seek" {
		t.Fatalf("actions when paused: %q", got)
	}
	h.avt("Pause") // again: no error
	s.unlimited()
	time.Sleep(20 * time.Millisecond)
	if n, _ := s.Played(); n != 100 {
		t.Fatalf("%d frames went out while paused", n)
	}

	h.play()
	h.waitState("STOPPED") // played to its end
	b, paused, _, _ := s.snapshot()
	if paused || len(b) != 1 || !bytes.Equal(b[0].data, pcm(0, 4000)) {
		t.Fatalf("after resuming: paused %v, %d tracks, %d bytes", paused, len(b), len(b[0].data))
	}
}

func TestStopDropsWhatIsBufferedAndPlayStartsOver(t *testing.T) {
	h := newHarness(t)
	h.avt("Stop") // with nothing loaded: no error
	h.sink.budget = 100 * 8
	h.set(h.media.file("/a.flac", "audio/flac", fakeTrack(8000, 4000)), "audio/flac", "A", "0:00:01")
	h.play()
	h.waitState("PLAYING")
	s := h.sink.last()
	eventually(t, "the first 100 frames", func() bool { n, _ := s.Played(); return n == 100 })
	h.avt("Stop")
	if got := h.state(); got != "STOPPED" {
		t.Fatalf("state %s", got)
	}
	b, _, _, flushes := s.snapshot()
	if flushes == 0 || len(b) != 1 || len(b[0].data) != 100*8 {
		t.Fatalf("after Stop: %d flushes, %d bytes written", flushes, len(b[0].data))
	}
	if got := h.relTime(); got != "0:00:00" {
		t.Fatalf("position when stopped: %s", got)
	}
	h.sink.budget = -1
	s.unlimited()
	h.play()
	h.waitState("STOPPED")
	last := h.sink.last()
	b, _, _, _ = last.snapshot()
	if got := b[len(b)-1].data; !bytes.Equal(got, pcm(0, 4000)) {
		t.Fatalf("the second Play wrote %d bytes, want the whole track from its start", len(got))
	}
}

func TestSeekWithoutRangesDecodesAndSkips(t *testing.T) {
	h := newHarness(t)
	h.sink.budget = 0
	url := h.media.plain("/a.flac", "audio/flac", fakeTrack(8000, 32000))
	h.set(url, "audio/flac", "A", "0:00:04")
	_, err := h.call("AVTransport", "Seek", "InstanceID", "0", "Unit", "REL_TIME", "Target", "0:00:02")
	wantFault(t, err, 701) // stopped
	h.play()
	h.waitState("PLAYING")
	for target, code := range map[string]int{"0:00:05": 711, "soon": 711, "": 711} {
		_, err := h.call("AVTransport", "Seek", "InstanceID", "0", "Unit", "REL_TIME", "Target", target)
		wantFault(t, err, code)
	}
	_, err = h.call("AVTransport", "Seek", "InstanceID", "0", "Unit", "REL_COUNT", "Target", "5")
	wantFault(t, err, 710)

	h.avt("Seek", "Unit", "REL_TIME", "Target", "0:00:02")
	h.begins(2)
	h.waitState("PLAYING")
	s0 := h.sink.last()
	eventually(t, "the hub to be told the position", func() bool {
		s0.mu.Lock()
		defer s0.mu.Unlock()
		return len(s0.positions) == 1 && s0.positions[0] == 2*time.Second
	})
	if got := h.relTime(); got != "0:00:02" {
		t.Fatalf("position after the seek: %s", got)
	}
	s := h.sink.last()
	s.unlimited()
	h.waitState("STOPPED")
	b, _, _, flushes := s.snapshot()
	if flushes == 0 {
		t.Fatal("a seek did not flush")
	}
	if got := b[1].data; !bytes.Equal(got, pcm(16000, 16000)) {
		t.Fatalf("after the seek the hub got %d bytes, want the track's second half", len(got))
	}
	if b[1].meta.Title != "A" {
		t.Fatalf("meta after the seek: %+v", b[1].meta)
	}
}

func TestSeekUsesAByteRangeWhereBytesMapToTime(t *testing.T) {
	// audio/L16 is big-endian PCM: bytes map to time exactly, and the renderer converts it without the decoder.
	l16 := make([]byte, 0, 32000*4)
	var want []byte
	for i := 0; i < 32000; i++ {
		l, r := int16(i), int16(-i)
		l16 = binary.BigEndian.AppendUint16(l16, uint16(l))
		l16 = binary.BigEndian.AppendUint16(l16, uint16(r))
		if i >= 16000 {
			want = binary.LittleEndian.AppendUint32(want, uint32(int32(l)<<16))
			want = binary.LittleEndian.AppendUint32(want, uint32(int32(r)<<16))
		}
	}
	for name, tc := range map[string]struct {
		mime      string
		body      []byte
		wantRange string
		want      []byte
		decodes   bool
	}{
		"L16": {"audio/L16;rate=8000;channels=2", l16, "bytes=64000-", want, false},
		// By the share of the file, of which the first 96 bytes are a tag and frame headers: six frames before the
		// middle of the audio.
		"MP3": {"audio/mpeg", fakeMP3(32000), "bytes=128048-", pcm(15994, 16006), true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.sink.budget = 0
			url := h.media.file("/a", tc.mime, tc.body)
			h.set(url, tc.mime, "A", "0:00:04")
			h.play()
			h.waitState("PLAYING")
			h.avt("Seek", "Unit", "ABS_TIME", "Target", "00:00:02")
			h.begins(2)
			if got := h.relTime(); got != "0:00:02" {
				t.Fatalf("position after the seek: %s", got)
			}
			s := h.sink.last()
			s.unlimited()
			h.waitState("STOPPED")
			reqs := h.media.requests("/a")
			if len(reqs) != 2 || reqs[0].Range != "" || reqs[1].Range != tc.wantRange {
				t.Fatalf("requests: %+v", reqs)
			}
			b, _, _, _ := s.snapshot()
			if !bytes.Equal(b[1].data, tc.want) {
				t.Fatalf("after the seek the hub got %d bytes, want %d from the middle", len(b[1].data), len(tc.want))
			}
			if b[1].format != (streamer.Format{Rate: 8000, Channels: 2, Bits: 16}) {
				t.Fatalf("format %+v", b[1].format)
			}
			if (h.dec.count() > 0) != tc.decodes {
				t.Fatalf("the decoder was called %d times", h.dec.count())
			}
		})
	}
}

func TestSeekByTrackNumberRestartsTheOnlyTrack(t *testing.T) {
	h := newHarness(t)
	h.sink.budget = 0
	h.set(h.media.file("/a.flac", "audio/flac", fakeTrack(8000, 800)), "audio/flac", "A", "0:00:01")
	h.play()
	h.waitState("PLAYING")
	_, err := h.call("AVTransport", "Seek", "InstanceID", "0", "Unit", "TRACK_NR", "Target", "2")
	wantFault(t, err, 711)
	h.avt("Seek", "Unit", "TRACK_NR", "Target", "1")
	h.begins(2)
}

func TestMonoPCMIsDuplicatedAndWideSamplesKept(t *testing.T) {
	h := newHarness(t)
	// 24-bit big-endian mono: 0x010203, then -2.
	body := []byte{0x01, 0x02, 0x03, 0xff, 0xff, 0xfe}
	url := h.media.file("/a.pcm", "audio/L24;rate=48000;channels=1", body)
	h.avt("SetAVTransportURI", "CurrentURI", url, "CurrentURIMetaData", "")
	h.play()
	b := h.begins(1)
	h.waitState("STOPPED")
	b, _, _, _ = h.sink.last().snapshot()
	if b[0].format != (streamer.Format{Rate: 48000, Channels: 2, Bits: 24}) {
		t.Fatalf("format %+v", b[0].format)
	}
	var want []byte
	for _, v := range []int32{0x01020300, 0x01020300, -2 << 8, -2 << 8} {
		want = binary.LittleEndian.AppendUint32(want, uint32(v))
	}
	if !bytes.Equal(b[0].data, want) {
		t.Fatalf("got % x, want % x", b[0].data, want)
	}

	// A decoder that returns mono is duplicated the same way; more than two channels is refused.
	mono := append([]byte("fLaC FAKE 8000 16 1\n"), 1, 0, 0, 0, 2, 0, 0, 0)
	h.avt("SetAVTransportURI", "CurrentURI", h.media.file("/mono.flac", "audio/flac", mono), "CurrentURIMetaData", "")
	h.play()
	eventually(t, "the mono track", func() bool { return len(h.sink.tracks()) == 2 && h.state() == "STOPPED" })
	last := h.sink.tracks()[1]
	if last.format.Channels != 2 || !bytes.Equal(last.data, []byte{1, 0, 0, 0, 1, 0, 0, 0, 2, 0, 0, 0, 2, 0, 0, 0}) {
		t.Fatalf("mono: %+v % x", last.format, last.data)
	}
	h.avt("SetAVTransportURI", "CurrentURI", h.media.file("/surround.flac", "audio/flac", []byte("fLaC FAKE 48000 24 6\n")), "CurrentURIMetaData", "")
	h.play()
	eventually(t, "the refusal", func() bool { return h.avt("GetTransportInfo")["CurrentTransportStatus"] == "ERROR_OCCURRED" })
	if n := len(h.sink.tracks()); n != 2 {
		t.Fatalf("a six-channel track was begun (%d tracks)", n)
	}
}

func TestNextTrackFollowsWithoutAGap(t *testing.T) {
	h := newHarness(t)
	ev := newEventSink(t)
	h.subscribe("AVTransport", map[string]string{"CALLBACK": "<" + ev.URL + "/>", "NT": "upnp:event"}).Body.Close()
	h.sink.budget = 0
	a := h.media.file("/a.flac", "audio/flac", fakeTrack(8000, 4000))
	b := h.media.file("/b.flac", "audio/flac", fakeTrack(8000, 2000))
	h.set(a, "audio/flac", "A", "")
	h.play()
	h.waitState("PLAYING")
	h.avt("SetNextAVTransportURI", "NextURI", b, "NextURIMetaData", didlFor(b, "audio/flac", "B", "0:00:07"))
	if mi := h.avt("GetMediaInfo"); mi["NextURI"] != b || !strings.Contains(mi["NextURIMetaData"], "<dc:title>B</dc:title>") || mi["CurrentURI"] != a {
		t.Fatalf("GetMediaInfo: %v", mi)
	}
	ev.wait(t, "NextAVTransportURI", b)
	s := h.sink.last()
	s.unlimited()
	h.waitState("STOPPED")

	if h.sink.count() != 1 {
		t.Fatalf("%d sessions for two gapless tracks", h.sink.count())
	}
	w, _, _, flushes := s.snapshot()
	if len(w) != 2 || flushes != 0 {
		t.Fatalf("%d tracks begun, %d flushes", len(w), flushes)
	}
	if w[0].closed {
		t.Fatal("the first track's writer was closed before the next began: the join is not gapless")
	}
	if !w[1].closed {
		t.Fatal("the last track's writer was left open")
	}
	if !bytes.Equal(w[0].data, pcm(0, 4000)) || !bytes.Equal(w[1].data, pcm(0, 2000)) {
		t.Fatalf("got %d and %d bytes", len(w[0].data), len(w[1].data))
	}
	if w[1].meta.Title != "B" || w[1].meta.Duration != 7*time.Second {
		t.Fatalf("the second track's meta: %+v", w[1].meta)
	}
	mi := h.avt("GetMediaInfo")
	if mi["CurrentURI"] != b || mi["NextURI"] != "" || mi["MediaDuration"] != "0:00:07" {
		t.Fatalf("after the change: %v", mi)
	}
	// Control points learn of the change by event, and the transport never reported STOPPED in between.
	changed := ev.wait(t, "CurrentTrackURI", b)
	if changed.Vars["AVTransportURI"] != b || changed.Vars["NextAVTransportURI"] != "" || !strings.Contains(changed.Vars["CurrentTrackMetaData"], "<dc:title>B</dc:title>") {
		t.Fatalf("the track-change event: %v", changed.Vars)
	}
	ev.wait(t, "TransportState", "STOPPED")
	playing, sawChange := false, false
	for _, e := range ev.all() {
		if e.Vars["CurrentTrackURI"] == b {
			sawChange = true
		}
		switch e.Vars["TransportState"] {
		case "PLAYING":
			playing = true
		case "STOPPED":
			if playing && !sawChange {
				t.Fatalf("STOPPED was reported before the next track began: event %s %v", e.Seq, e.Vars)
			}
		}
	}
}

func TestNextTrackIsFetchedBeforeTheCurrentEnds(t *testing.T) {
	h := newHarness(t)
	h.sink.budget = 0
	a := h.media.file("/a.flac", "audio/flac", fakeTrack(8000, 4000))
	b := h.media.file("/b.flac", "audio/flac", fakeTrack(8000, 2000))
	h.set(a, "audio/flac", "A", "0:00:01") // within the lead: fetch the next at once
	h.avt("SetNextAVTransportURI", "NextURI", b, "NextURIMetaData", "")
	h.play()
	h.waitState("PLAYING")
	eventually(t, "the next track to be fetched", func() bool { return len(h.media.requests("/b.flac")) == 1 })
	if w := h.begins(1); len(w) != 1 {
		t.Fatalf("%d tracks begun while the first has not played a frame", len(w))
	}
	// A different next track replaces the one fetched.
	c := h.media.file("/c.flac", "audio/flac", fakeTrack(8000, 1000))
	h.avt("SetNextAVTransportURI", "NextURI", c, "NextURIMetaData", "")
	h.sink.last().unlimited()
	h.waitState("STOPPED")
	w, _, _, _ := h.sink.last().snapshot()
	if len(w) != 2 || !bytes.Equal(w[1].data, pcm(0, 1000)) {
		t.Fatalf("%d tracks; the second is not the one set last", len(w))
	}
	if len(h.media.requests("/b.flac")) != 1 || len(h.media.requests("/c.flac")) != 1 {
		t.Fatalf("fetches: b %d, c %d", len(h.media.requests("/b.flac")), len(h.media.requests("/c.flac")))
	}
}

func TestANextTrackThatCannotBeFetchedEndsPlayback(t *testing.T) {
	h := newHarness(t)
	h.sink.budget = 0
	h.set(h.media.file("/a.flac", "audio/flac", fakeTrack(8000, 400)), "audio/flac", "A", "")
	h.play()
	h.waitState("PLAYING")
	h.avt("SetNextAVTransportURI", "NextURI", h.media.URL+"/gone.flac", "NextURIMetaData", "")
	h.sink.last().unlimited()
	h.waitState("STOPPED")
	w, _, _, _ := h.sink.last().snapshot()
	if len(w) != 1 || !w[0].closed || !bytes.Equal(w[0].data, pcm(0, 400)) {
		t.Fatalf("%d tracks begun", len(w))
	}
	if mi := h.avt("GetMediaInfo"); mi["NextURI"] != "" {
		t.Fatalf("the unplayable next track is still queued: %v", mi)
	}
}

func TestNextAndPrevious(t *testing.T) {
	h := newHarness(t)
	h.sink.budget = 0
	a := h.media.file("/a.flac", "audio/flac", fakeTrack(8000, 4000))
	b := h.media.file("/b.flac", "audio/flac", fakeTrack(8000, 2000))
	h.set(a, "audio/flac", "A", "0:10:00")
	h.play()
	h.waitState("PLAYING")
	_, err := h.call("AVTransport", "Next", "InstanceID", "0")
	wantFault(t, err, 711) // nothing queued: a renderer has no playlist of its own
	h.avt("SetNextAVTransportURI", "NextURI", b, "NextURIMetaData", didlFor(b, "audio/flac", "B", ""))
	if got := h.avt("GetCurrentTransportActions")["Actions"]; got != "Pause,Stop,Seek,Next" {
		t.Fatalf("actions with a next track: %q", got)
	}
	h.avt("Next")
	w := h.begins(2)
	if w[1].meta.Title != "B" {
		t.Fatalf("after Next: %+v", w[1].meta)
	}
	if mi := h.avt("GetMediaInfo"); mi["CurrentURI"] != b || mi["NextURI"] != "" {
		t.Fatalf("after Next: %v", mi)
	}
	h.avt("Previous") // the start of what is playing
	w = h.begins(3)
	if w[2].meta.Title != "B" {
		t.Fatalf("after Previous: %+v", w[2].meta)
	}
	_, _, _, flushes := h.sink.last().snapshot()
	if flushes < 2 {
		t.Fatalf("%d flushes for two skips", flushes)
	}
}

func TestANewURIWhilePlayingReplacesTheTrack(t *testing.T) {
	h := newHarness(t)
	h.sink.budget = 0
	h.set(h.media.file("/a.flac", "audio/flac", fakeTrack(8000, 4000)), "audio/flac", "A", "")
	h.play()
	h.waitState("PLAYING")
	h.set(h.media.file("/b.flac", "audio/flac", fakeTrack(8000, 2000)), "audio/flac", "B", "")
	w := h.begins(2)
	if w[1].meta.Title != "B" || h.sink.count() != 1 {
		t.Fatalf("%+v in %d sessions", w[1].meta, h.sink.count())
	}
	h.waitState("PLAYING")
	// An empty URI unloads it.
	h.avt("SetAVTransportURI", "CurrentURI", "", "CurrentURIMetaData", "")
	if got := h.state(); got != "NO_MEDIA_PRESENT" {
		t.Fatalf("state %s", got)
	}
	_, err := h.call("AVTransport", "Play", "InstanceID", "0", "Speed", "1")
	wantFault(t, err, 701)
	if mi := h.avt("GetMediaInfo"); mi["NrTracks"] != "0" || mi["CurrentURI"] != "" || mi["PlayMedium"] != "NONE" {
		t.Fatalf("%v", mi)
	}
}

func TestURIsARendererMustCopeWith(t *testing.T) {
	h := newHarness(t)
	track := fakeTrack(8000, 400)
	abs := h.media.file("/music/a.flac", "audio/flac", track)
	h.media.mux.HandleFunc("/old", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/music/a.flac", http.StatusFound) })
	h.media.plain("/untyped", "application/octet-stream", track)

	plays := func(name, uri, meta string) {
		t.Helper()
		before := len(h.sink.tracks())
		h.avt("SetAVTransportURI", "CurrentURI", uri, "CurrentURIMetaData", meta)
		h.play()
		eventually(t, name+" to play", func() bool {
			b := h.sink.tracks()
			return len(b) == before+1 && h.state() == "STOPPED" && bytes.Equal(b[before].data, pcm(0, 400))
		})
		if got := h.avt("GetMediaInfo")["CurrentURI"]; got != strings.TrimSpace(uri) {
			t.Fatalf("%s: the URI is reported back as %q", name, got)
		}
	}
	plays("a redirect", h.media.URL+"/old", "")
	plays("a relative URI with an absolute res", "/music/a.flac", didlFor(abs, "audio/flac", "A", ""))
	plays("a URI with spaces around it", "  "+abs+"\n", "")
	plays("a type the server does not state, the hint from the metadata", h.media.URL+"/untyped", didlFor(h.media.URL+"/untyped", "audio/x-flac", "A", ""))
	if c := h.dec.last(); c.codec != "flac" {
		t.Fatalf("hint from the protocolInfo: %q", c.codec)
	}

	for name, uri := range map[string]string{
		"a relative URI and nothing to resolve it with": "/music/a.flac",
		"a file":         "file:///etc/passwd",
		"another scheme": "rtsp://192.0.2.1/stream",
		"no host":        "http:///a.flac",
		"not a URI":      "http://%zz/",
	} {
		_, err := h.call("AVTransport", "SetAVTransportURI", "InstanceID", "0", "CurrentURI", uri, "CurrentURIMetaData", "")
		wantFault(t, err, 716)
		_, err = h.call("AVTransport", "SetNextAVTransportURI", "InstanceID", "0", "NextURI", uri, "NextURIMetaData", "")
		if err == nil {
			t.Fatalf("%s was accepted as the next track", name)
		}
	}
}

func TestHTTPSSources(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/flac")
		w.Write(fakeTrack(8000, 400))
	}))
	defer ts.Close()
	o := testOptions()
	o.tls = ts.Client().Transport.(*http.Transport).TLSClientConfig
	h := newHarnessWith(t, o)
	h.avt("SetAVTransportURI", "CurrentURI", ts.URL+"/a.flac", "CurrentURIMetaData", "")
	h.play()
	w := h.begins(1)
	h.waitState("STOPPED")
	w, _, _, _ = h.sink.last().snapshot()
	if !bytes.Equal(w[0].data, pcm(0, 400)) {
		t.Fatalf("%d bytes over HTTPS", len(w[0].data))
	}
}

func TestFailuresStopWithAnErrorStatus(t *testing.T) {
	h := newHarness(t)
	h.media.plain("/garbage.flac", "audio/flac", []byte("this is no audio\n"))
	h.media.plain("/empty.flac", "audio/flac", nil)
	for name, uri := range map[string]string{
		"a 404":                        h.media.URL + "/gone.flac",
		"what the decoder cannot read": h.media.URL + "/garbage.flac",
		"an empty body":                h.media.URL + "/empty.flac",
		"a server that is not there":   "http://127.0.0.1:1/a.flac",
	} {
		h.avt("SetAVTransportURI", "CurrentURI", uri, "CurrentURIMetaData", "")
		h.play()
		eventually(t, name+" to fail", func() bool {
			ti := h.avt("GetTransportInfo")
			return ti["CurrentTransportState"] == "STOPPED" && ti["CurrentTransportStatus"] == "ERROR_OCCURRED"
		})
	}
	if s := h.sink.last(); s != nil {
		if b, _, _, _ := s.snapshot(); len(b) != 0 {
			t.Fatalf("%d tracks begun from sources that cannot play", len(b))
		}
	}
	// A track that plays clears the status.
	h.avt("SetAVTransportURI", "CurrentURI", h.media.file("/a.flac", "audio/flac", fakeTrack(8000, 80)), "CurrentURIMetaData", "")
	if got := h.avt("GetTransportInfo")["CurrentTransportStatus"]; got != "OK" {
		t.Fatalf("status with a new track loaded: %s", got)
	}
	h.play()
	h.begins(1)
	h.waitState("STOPPED")

	h.sink.mu.Lock()
	h.sink.openErr = errors.New("the output is unavailable")
	h.sink.mu.Unlock()
	eventually(t, "the idle session to close", func() bool { _, _, closed, _ := h.sink.last().snapshot(); return closed })
	_, err := h.call("AVTransport", "Play", "InstanceID", "0", "Speed", "1")
	wantFault(t, err, 501)
	if got := h.state(); got != "STOPPED" {
		t.Fatalf("state after a Play the hub refused: %s", got)
	}
}

func TestADroppedConnectionIsResumedWhereItBroke(t *testing.T) {
	h := newHarness(t)
	body := fakeTrack(8000, 4000)
	cut := len(body) / 2
	first := true
	h.media.mux.HandleFunc("/drop.flac", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/flac")
		if r.Header.Get("Range") == "" && first {
			first = false
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", fmt.Sprint(len(body)))
			w.Write(body[:cut])
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	})
	h.avt("SetAVTransportURI", "CurrentURI", h.media.URL+"/drop.flac", "CurrentURIMetaData", "")
	h.play()
	h.begins(1)
	h.waitState("STOPPED")
	w, _, _, _ := h.sink.last().snapshot()
	if !bytes.Equal(w[0].data, pcm(0, 4000)) {
		t.Fatalf("the hub got %d of %d bytes", len(w[0].data), 4000*8)
	}
	reqs := h.media.requests("/drop.flac")
	if len(reqs) != 2 || reqs[1].Range != fmt.Sprintf("bytes=%d-", cut) {
		t.Fatalf("requests: %+v", reqs)
	}
	if got := h.avt("GetTransportInfo")["CurrentTransportStatus"]; got != "OK" {
		t.Fatalf("status %s", got)
	}
}

// icyBody interleaves audio with SHOUTcast metadata every metaint bytes: the title after the first block, nothing
// after the others.
func icyBody(audio []byte, metaint int, title string) []byte {
	var out []byte
	for i := 0; len(audio) > 0; i++ {
		n := min(metaint, len(audio))
		out = append(out, audio[:n]...)
		audio = audio[n:]
		if n < metaint {
			break
		}
		if i == 0 {
			m := "StreamTitle='" + title + "';StreamUrl='';"
			blocks := (len(m) + 15) / 16
			out = append(out, byte(blocks))
			out = append(out, m...)
			out = append(out, make([]byte, blocks*16-len(m))...)
		} else {
			out = append(out, 0)
		}
	}
	return out
}

func TestRadioStreamsCarryTheirTitlesInBand(t *testing.T) {
	h := newHarness(t)
	audio := pcm(0, 1000)
	stream := fakeMP3(1000)
	h.media.mux.HandleFunc("/radio", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("icy-name", "Radio Test")
		if r.Header.Get("Icy-MetaData") != "1" {
			w.Write(stream)
			return
		}
		w.Header().Set("icy-metaint", "800")
		w.Write(icyBody(stream, 800, "Bill Evans - Peace Piece"))
	})
	url := h.media.URL + "/radio"
	h.set(url, "audio/mpeg", "Radio Test (the station)", "")
	if pi := h.avt("GetPositionInfo"); pi["TrackDuration"] != "0:00:00" {
		t.Fatalf("a stream's duration: %v", pi)
	}
	h.sink.budget = 0
	h.play()
	h.waitState("PLAYING")
	if got := h.avt("GetCurrentTransportActions")["Actions"]; got != "Pause,Stop" {
		t.Fatalf("actions for a stream without a length: %q", got)
	}
	_, err := h.call("AVTransport", "Seek", "InstanceID", "0", "Unit", "REL_TIME", "Target", "0:00:01")
	wantFault(t, err, 710)
	s := h.sink.last()
	s.unlimited()
	h.waitState("STOPPED")
	w, _, _, _ := s.snapshot()
	if !bytes.Equal(w[0].data, audio) {
		t.Fatalf("the hub got %d bytes, want the %d of audio without the metadata", len(w[0].data), len(audio))
	}
	if w[0].meta.Duration != 0 {
		t.Fatalf("meta %+v", w[0].meta)
	}
	m, ok := s.lastMeta()
	if !ok || m.Title != "Peace Piece" || m.Artist != "Bill Evans" || m.Album != "Radio Test" {
		t.Fatalf("SetMeta: %+v (%v)", m, ok)
	}
}

func TestShoutcastServersThatAnswerICY(t *testing.T) {
	// SHOUTcast 1 answers "ICY 200 OK", which is no HTTP status line.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	audio := pcm(0, 500)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				for {
					line, err := br.ReadString('\n')
					if err != nil || line == "\r\n" {
						break
					}
				}
				c.Write([]byte("ICY 200 OK\r\nicy-name: Old Radio\r\ncontent-type: audio/mpeg\r\n\r\n"))
				c.Write(fakeMP3(500))
			}()
		}
	}()
	h := newHarness(t)
	h.avt("SetAVTransportURI", "CurrentURI", "http://"+ln.Addr().String()+"/;stream.mp3", "CurrentURIMetaData", "")
	h.play()
	h.begins(1)
	h.waitState("STOPPED")
	w, _, _, _ := h.sink.last().snapshot()
	if !bytes.Equal(w[0].data, audio) {
		t.Fatalf("the hub got %d bytes of %d", len(w[0].data), len(audio))
	}
	if c := h.dec.last(); c.codec != "mp3" {
		t.Fatalf("hint %q", c.codec)
	}
}

func TestAnotherSourceTakingTheHubStopsTheRenderer(t *testing.T) {
	h := newHarness(t)
	h.sink.budget = 0
	h.set(h.media.file("/a.flac", "audio/flac", fakeTrack(8000, 4000)), "audio/flac", "A", "")
	h.play()
	h.waitState("PLAYING")
	first := h.sink.last()
	first.preempt()
	h.waitState("STOPPED")
	if got := h.avt("GetTransportInfo")["CurrentTransportStatus"]; got != "OK" {
		t.Fatalf("being preempted is no error: %s", got)
	}
	// Playing again takes the hub back with a new session.
	h.sink.budget = -1
	h.play()
	eventually(t, "a second session", func() bool { return h.sink.count() == 2 })
	h.waitState("STOPPED")
	w, _, _, _ := h.sink.last().snapshot()
	if len(w) != 1 || !bytes.Equal(w[0].data, pcm(0, 4000)) {
		t.Fatalf("the second session got %d tracks", len(w))
	}
}

func TestTheEndIsReportedWhenTheBufferHasPlayedOut(t *testing.T) {
	h := newHarness(t)
	h.set(h.media.file("/a.flac", "audio/flac", fakeTrack(8000, 400)), "audio/flac", "A", "")
	h.sink.budget = 0
	h.play()
	h.waitState("PLAYING")
	s := h.sink.last()
	s.locked(func() { s.buffered = time.Hour })
	s.unlimited()
	eventually(t, "the whole track to be written", func() bool { w, _, _, _ := s.snapshot(); return w[0].closed })
	time.Sleep(30 * time.Millisecond)
	if got := h.state(); got != "PLAYING" {
		t.Fatalf("state %s while the hub still holds audio", got)
	}
	s.locked(func() { s.buffered = 0 })
	h.waitState("STOPPED")
}

func TestTheGatewaysOwnButtonsDriveTheRenderer(t *testing.T) {
	h := newHarness(t)
	ev := newEventSink(t)
	h.subscribe("AVTransport", map[string]string{"CALLBACK": "<" + ev.URL + "/>", "NT": "upnp:event"})
	h.sink.budget = 0
	url := h.media.plain("/a.flac", "audio/flac", fakeTrack(8000, 32000))
	h.set(url, "audio/flac", "A", "0:00:04")
	h.play()
	h.waitState("PLAYING")
	s := h.sink.last()
	c := s.controls
	if c.Play == nil || c.Pause == nil || c.Stop == nil || c.Seek == nil || c.Next == nil || c.Prev == nil {
		t.Fatalf("controls offered: %+v", c)
	}
	if err := c.Pause(); err != nil {
		t.Fatal(err)
	}
	if got := h.state(); got != "PAUSED_PLAYBACK" {
		t.Fatalf("state %s", got)
	}
	ev.wait(t, "TransportState", "PAUSED_PLAYBACK") // the control point sees what the listener did
	if err := c.Play(); err != nil {
		t.Fatal(err)
	}
	ev.wait(t, "TransportState", "PLAYING")
	if err := c.Seek(3 * time.Second); err != nil {
		t.Fatal(err)
	}
	h.begins(2)
	if got := h.relTime(); got != "0:00:03" {
		t.Fatalf("position %s", got)
	}
	if err := c.Seek(time.Hour); err == nil {
		t.Fatal("a seek past the end was accepted")
	}
	if err := c.Next(); err == nil {
		t.Fatal("Next with nothing queued reported success")
	}
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	if got := h.state(); got != "STOPPED" {
		t.Fatalf("state %s", got)
	}
	ev.wait(t, "TransportState", "STOPPED")
	if err := c.Pause(); err == nil {
		t.Fatal("Pause when stopped reported success")
	}
}

func TestControllerNames(t *testing.T) {
	for ua, want := range map[string]string{
		"Android/14 UPnP/1.0 BubbleUPnP/4.4.2": "BubbleUPnP",
		"mconnect":                             "mconnect",
		"Linux/5.15 UPnP/1.0 Portable SDK for UPnP devices/1.14": "UPnP controller (192.0.2.7)",
		"":                         "UPnP controller (192.0.2.7)",
		"JRiver Internet Reader/1": "JRiver Internet Reader",
		"foobar2000/2.1 UPnP/1.1":  "foobar2000",
		strings.Repeat("x", 500):   "UPnP controller (192.0.2.7)",
	} {
		if got := controllerName(ua, "192.0.2.7:50123"); got != want {
			t.Errorf("controllerName(%q) = %q, want %q", ua, got, want)
		}
	}
}
