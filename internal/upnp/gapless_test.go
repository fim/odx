package upnp

import (
	"testing"
	"time"
)

// joinInFlight plays track A (3 s) with B (2 s) set as next, on a hub whose output stays on A after B has begun:
// all of A and the first second of B are with the hub, and the listener still hears A.
func joinInFlight(t *testing.T, sink func(*fakeSink)) (h *harness, ev *eventSink, a, b string, s *fakeSession) {
	t.Helper()
	h = newHarness(t)
	ev = newEventSink(t)
	h.subscribe("AVTransport", map[string]string{"CALLBACK": "<" + ev.URL + "/>", "NT": "upnp:event"})
	h.sink.budget, h.sink.hold = 0, true
	if sink != nil {
		sink(h.sink)
	}
	a = h.media.file("/a.flac", "audio/flac", fakeTrack(8000, 24000))
	b = h.media.file("/b.flac", "audio/flac", fakeTrack(8000, 16000))
	h.set(a, "audio/flac", "A", "0:00:03")
	h.avt("SetNextAVTransportURI", "NextURI", b, "NextURIMetaData", didlFor(b, "audio/flac", "B", "0:00:02"))
	h.play()
	h.waitState("PLAYING")
	s = h.sink.last()
	s.locked(func() { s.buffered = time.Second }) // the hub holds audio: the end of playback waits for it
	s.allow((24000 + 8000) * 8)
	eventually(t, "the first second of the next track to be with the hub", func() bool {
		w, _, _, _ := s.snapshot()
		return len(w) == 2 && len(w[1].data) == 8000*8
	})
	return h, ev, a, b, s
}

// The finding: the hub's Session.Played counts the track the output is on, which for about two seconds after the
// next track has begun is still the one before. The transport switched to the new track at Begin and reported the
// old track's position as the new one's, cut to the new one's length.
func TestPositionAcrossAGaplessJoinIsEachTracksOwn(t *testing.T) {
	h, ev, a, b, s := joinInFlight(t, nil)

	// The listener still hears A: that is the track, and the position is A's.
	for i := 0; i < 20; i++ { // for longer than the transport takes to notice a join
		pi := h.avt("GetPositionInfo")
		if pi["TrackURI"] != a || pi["RelTime"] != "0:00:03" || pi["TrackDuration"] != "0:00:03" {
			t.Fatalf("while the output is on the first track: %v", pi)
		}
		time.Sleep(time.Millisecond)
	}
	if mi := h.avt("GetMediaInfo"); mi["CurrentURI"] != a || mi["NextURI"] != b {
		t.Fatalf("GetMediaInfo while the output is on the first track: %v", mi)
	}
	for _, e := range ev.all() {
		if e.Vars["CurrentTrackURI"] == b || e.Vars["AVTransportURI"] == b {
			t.Fatalf("the track change was evented before the output reached the track: %v", e.Vars)
		}
	}

	// The output reaches B: now it is the track, at its own position (one second written and heard).
	s.release()
	changed := ev.wait(t, "CurrentTrackURI", b)
	if changed.Vars["AVTransportURI"] != b || changed.Vars["NextAVTransportURI"] != "" || changed.Vars["CurrentTrackDuration"] != "0:00:02" {
		t.Fatalf("the track-change event: %v", changed.Vars)
	}
	if pi := h.avt("GetPositionInfo"); pi["TrackURI"] != b || pi["RelTime"] != "0:00:01" || pi["TrackDuration"] != "0:00:02" {
		t.Fatalf("once the output is on the second track: %v", pi)
	}
	if mi := h.avt("GetMediaInfo"); mi["CurrentURI"] != b || mi["NextURI"] != "" {
		t.Fatalf("GetMediaInfo once the output is on the second track: %v", mi)
	}
	s.locked(func() { s.buffered = 0 })
	s.unlimited()
	h.waitState("STOPPED")
}

// What the listener asks for while a join is in flight is about the track heard, and the track behind it is not lost.
func TestStopAndNextWhileAJoinIsInFlight(t *testing.T) {
	t.Run("Stop keeps the next track", func(t *testing.T) {
		h, _, a, b, _ := joinInFlight(t, nil)
		h.avt("Stop")
		if mi := h.avt("GetMediaInfo"); mi["CurrentURI"] != a || mi["NextURI"] != b {
			t.Fatalf("after Stop: %v", mi)
		}
	})
	t.Run("Next goes to the track that had begun", func(t *testing.T) {
		h, _, _, b, s := joinInFlight(t, nil)
		h.avt("Next")
		h.begins(3)
		if mi := h.avt("GetMediaInfo"); mi["CurrentURI"] != b || mi["NextURI"] != "" {
			t.Fatalf("after Next: %v", mi)
		}
		w, _, _, flushes := s.snapshot()
		if flushes == 0 || w[2].meta.Title != "B" {
			t.Fatalf("Next: %d flushes, then %q", flushes, w[2].meta.Title)
		}
	})
	t.Run("the end of playback is on the last track", func(t *testing.T) {
		h, ev, _, b, s := joinInFlight(t, nil)
		// The hub plays everything out without the transport having been told the output moved on.
		s.locked(func() { s.buffered = 0 })
		s.unlimited()
		h.waitState("STOPPED")
		ev.wait(t, "CurrentTrackURI", b)
		if mi := h.avt("GetMediaInfo"); mi["CurrentURI"] != b {
			t.Fatalf("after the end: %v", mi)
		}
	})
}

// A hub whose writers do not count their own frames gives the transport nothing better to go by: the track changes
// when it begins, as before.
func TestAJoinOnAHubThatCountsPerSessionOnly(t *testing.T) {
	h, ev, _, b, s := joinInFlight(t, func(s *fakeSink) { s.plain = true })
	ev.wait(t, "CurrentTrackURI", b)
	if pi := h.avt("GetPositionInfo"); pi["TrackURI"] != b {
		t.Fatalf("GetPositionInfo: %v", pi)
	}
	s.locked(func() { s.buffered = 0 })
	s.unlimited()
	h.waitState("STOPPED")
}
