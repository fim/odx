package roon

import (
	"encoding/json"
	"testing"
	"time"
)

func zone(t *testing.T, js string) Zone {
	t.Helper()
	var z Zone
	if err := json.Unmarshal([]byte(js), &z); err != nil {
		t.Fatal(err)
	}
	return z
}

const ourZone = `{"zone_id":"z1","display_name":"odx","state":"playing",
 "outputs":[{"output_id":"o1","zone_id":"z1","display_name":"odx"}],
 "now_playing":{"seek_position":12,"length":300,"image_key":"img-1",
  "one_line":{"line1":"So What - Miles Davis"},"two_line":{"line1":"So What","line2":"Miles Davis"},
  "three_line":{"line1":"So What","line2":"Miles Davis","line3":"Kind of Blue"}}}`

func TestATrackIsReadFromTheThreeLineDisplay(t *testing.T) {
	z := zone(t, ourZone)
	tr := z.track(time.Time{}, time.Time{})
	if tr.Title != "So What" || tr.Artist != "Miles Davis" || tr.Album != "Kind of Blue" || tr.Duration != 300*time.Second || tr.ImageKey != "img-1" || tr.Position != 12*time.Second || tr.Zone != "odx" {
		t.Fatalf("%+v", tr)
	}
	z = zone(t, `{"zone_id":"z","display_name":"Z","state":"playing","now_playing":{"one_line":{"line1":"Radio"}}}`)
	if tr := z.track(time.Time{}, time.Time{}); tr.Title != "Radio" || tr.Duration != 0 {
		t.Fatalf("one line: %+v", tr)
	}
}

func TestThePositionRunsOnWhilePlayingAndStopsAtTheEnd(t *testing.T) {
	z := zone(t, ourZone)
	at := time.Now()
	if p := z.track(at, at.Add(3*time.Second)).Position; p != 15*time.Second {
		t.Fatalf("playing: %v", p)
	}
	if p := z.track(at, at.Add(time.Hour)).Position; p != 300*time.Second {
		t.Fatalf("past the end: %v", p)
	}
	z.State = "paused"
	if p := z.track(at, at.Add(3*time.Second)).Position; p != 12*time.Second {
		t.Fatalf("paused: %v", p)
	}
}

func TestMatchPrefersThePlayingZoneThatHoldsThePlayer(t *testing.T) {
	ours := zone(t, ourZone)
	pausedTwin := zone(t, ourZone) // Roon lists the Squeezebox and the AirPlay output of the same gateway apart
	pausedTwin.ZoneID, pausedTwin.State = "z2", "paused"
	other := zone(t, `{"zone_id":"k","display_name":"Kitchen","state":"playing","outputs":[{"output_id":"ok","display_name":"Kitchen"}],"now_playing":{"three_line":{"line1":"Other"}}}`)
	stopped := zone(t, `{"zone_id":"s","display_name":"odx","state":"stopped","outputs":[{"output_id":"os","display_name":"odx"}]}`)

	if z, ok := Match([]Zone{other, pausedTwin, ours, stopped}, "odx", false); !ok || z.ZoneID != "z1" {
		t.Fatalf("got %+v %v", z.ZoneID, ok)
	}
	if z, ok := Match([]Zone{other, pausedTwin}, "ODX", false); !ok || z.ZoneID != "z2" {
		t.Fatalf("paused, any case: %+v %v", z.ZoneID, ok)
	}
	// The owner renamed the zone; its output still carries the player's name (or the other way round).
	renamed := zone(t, ourZone)
	renamed.DisplayName = "Listening room"
	if _, ok := Match([]Zone{renamed}, "odx", false); !ok {
		t.Fatal("renamed zone, output named after the player: no match")
	}
	renamed.Outputs[0].DisplayName = "Listening room + odx"
	if _, ok := Match([]Zone{renamed}, "odx", false); !ok {
		t.Fatal("an output name containing the player's: no match")
	}
	if _, ok := Match([]Zone{other, stopped}, "odx", false); ok {
		t.Fatal("no zone of ours playing, no fallback: matched")
	}
}

func TestTheFallbackIsTheOneZonePlaying(t *testing.T) {
	a := zone(t, `{"zone_id":"a","display_name":"Listening room","state":"playing","outputs":[{"display_name":"Listening room"}],"now_playing":{"three_line":{"line1":"A"}}}`)
	b := zone(t, `{"zone_id":"b","display_name":"Kitchen","state":"playing","outputs":[{"display_name":"Kitchen"}],"now_playing":{"three_line":{"line1":"B"}}}`)
	p := zone(t, `{"zone_id":"p","display_name":"Study","state":"paused","outputs":[{"display_name":"Study"}],"now_playing":{"three_line":{"line1":"P"}}}`)
	if z, ok := Match([]Zone{a, p}, "odx", true); !ok || z.ZoneID != "a" {
		t.Fatalf("one playing: %v %v", z.ZoneID, ok)
	}
	if _, ok := Match([]Zone{a, b}, "odx", true); ok {
		t.Fatal("two playing: a guess was made")
	}
	if _, ok := Match([]Zone{a}, "odx", false); ok {
		t.Fatal("fallback not allowed: matched")
	}
}
