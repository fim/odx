package upnp

import (
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/streamer"
)

// In the style of what BubbleUPnP sends for a local FLAC: several res elements, DLNA attributes, artwork with a
// profile attribute, an artist with a role. Not a capture: no real control point has been recorded yet.
const didlBubble = `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/" xmlns:dlna="urn:schemas-dlna-org:metadata-1-0/">` +
	`<item id="1$4$27" parentID="1$4" restricted="1"><dc:title>So What</dc:title><dc:creator>Miles Davis</dc:creator>` +
	`<upnp:artist role="AlbumArtist">Miles Davis Sextet</upnp:artist><upnp:artist>Miles Davis</upnp:artist>` +
	`<upnp:album>Kind of Blue</upnp:album><upnp:originalTrackNumber>1</upnp:originalTrackNumber>` +
	`<upnp:albumArtURI dlna:profileID="JPEG_TN">http://192.0.2.10:57645/art/27.jpg?size=160&amp;x=1</upnp:albumArtURI>` +
	`<res protocolInfo="http-get:*:audio/x-flac:DLNA.ORG_OP=01;DLNA.ORG_FLAGS=01700000000000000000000000000000" size="31457280" duration="0:09:22.000" bitrate="176400" sampleFrequency="96000" bitsPerSample="24" nrAudioChannels="2">http://192.0.2.10:57645/proxy/27.flac</res>` +
	`<res protocolInfo="http-get:*:audio/mpeg:DLNA.ORG_PN=MP3" duration="0:09:22.000">http://192.0.2.10:57645/proxy/27.mp3</res>` +
	`<upnp:class>object.item.audioItem.musicTrack</upnp:class></item></DIDL-Lite>`

func TestParseDIDLReadsTheTrack(t *testing.T) {
	d := parseDIDL(didlBubble)
	if d.Title != "So What" || d.Artist != "Miles Davis" || d.Album != "Kind of Blue" {
		t.Fatalf("got %+v", d)
	}
	if d.ArtURL != "http://192.0.2.10:57645/art/27.jpg?size=160&x=1" {
		t.Fatalf("art %q", d.ArtURL)
	}
	if len(d.Res) != 2 {
		t.Fatalf("%d res", len(d.Res))
	}
	r := d.Res[0]
	if r.URL != "http://192.0.2.10:57645/proxy/27.flac" || r.MIME != "audio/x-flac" || r.Duration != 9*time.Minute+22*time.Second ||
		r.Rate != 96000 || r.Bits != 24 || r.Channels != 2 {
		t.Fatalf("res %+v", r)
	}
	if got, ok := d.resFor("http://192.0.2.10:57645/proxy/27.mp3"); !ok || got.MIME != "audio/mpeg" {
		t.Fatalf("resFor: %+v %v", got, ok)
	}
	if got, ok := d.resFor("http://elsewhere/x"); ok {
		t.Fatalf("resFor matched a URL that is no res: %+v", got)
	}
}

func TestParseDIDLFallsBackToTheCreator(t *testing.T) {
	d := parseDIDL(`<DIDL-Lite xmlns:dc="http://purl.org/dc/elements/1.1/"><item><dc:title>T</dc:title><dc:creator>C</dc:creator></item></DIDL-Lite>`)
	if d.Artist != "C" {
		t.Fatalf("artist %q", d.Artist)
	}
}

func TestParseDIDLSurvivesMalformedInput(t *testing.T) {
	for name, in := range map[string]string{
		"empty":        "",
		"not xml":      "NOT_IMPLEMENTED",
		"truncated":    didlBubble[:len(didlBubble)/2],
		"bare amp":     `<DIDL-Lite><item><dc:title>Rock & Roll</dc:title><upnp:artist>AC&DC</upnp:artist><res duration="0:03:00">http://h/a?x=1&y=2</res></item></DIDL-Lite>`,
		"no namespace": `<DIDL-Lite><item><title>Rock & Roll</title></item></DIDL-Lite>`,
		"latin1 decl":  `<?xml version="1.0" encoding="ISO-8859-1"?><DIDL-Lite><item><dc:title>Rock & Roll</dc:title></item></DIDL-Lite>`,
		"binary":       "\x00\x01<<<>>&&&",
	} {
		d := parseDIDL(in) // must not panic
		switch name {
		case "truncated":
			if d.Title != "So What" {
				t.Errorf("%s: the title before the cut was lost: %+v", name, d)
			}
		case "bare amp":
			if d.Title != "Rock & Roll" || d.Artist != "AC&DC" || len(d.Res) != 1 || d.Res[0].URL != "http://h/a?x=1&y=2" || d.Res[0].Duration != 3*time.Minute {
				t.Errorf("%s: %+v", name, d)
			}
		case "no namespace", "latin1 decl":
			if d.Title != "Rock & Roll" {
				t.Errorf("%s: %+v", name, d)
			}
		}
	}
}

func TestParseDIDLIsBounded(t *testing.T) {
	in := `<DIDL-Lite><item>` + strings.Repeat(`<res protocolInfo="http-get:*:audio/flac:*">http://h/x.flac</res>`, 5000)
	if d := parseDIDL(in + `</item></DIDL-Lite>`); len(d.Res) > maxDIDLRes {
		t.Fatalf("%d res kept", len(d.Res))
	}
}

func TestDurations(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"0:09:22":     9*time.Minute + 22*time.Second,
		"0:09:22.500": 9*time.Minute + 22*time.Second + 500*time.Millisecond,
		"1:00:00":     time.Hour,
		"00:03:05":    3*time.Minute + 5*time.Second,
		"3:05":        3*time.Minute + 5*time.Second,
		"125":         125 * time.Second,
		" 0:00:10 ":   10 * time.Second,
		"+0:00:10":    10 * time.Second,
		"0:00:10.1/2": 10 * time.Second,
		"100:00:00":   100 * time.Hour,
		"0:00:00.000": 0,
		"0:01:30,250": 90*time.Second + 250*time.Millisecond,
	} {
		got, ok := parseDuration(in)
		if !ok || got != want {
			t.Errorf("parseDuration(%q) = %v, %v; want %v", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "NOT_IMPLEMENTED", "a:b:c", "-0:00:10", "0:99:00", "0:00:99", "1:2:3:4", "99999999999:00:00"} {
		if got, ok := parseDuration(in); ok {
			t.Errorf("parseDuration(%q) = %v, want a refusal", in, got)
		}
	}
	for d, want := range map[time.Duration]string{
		0: "0:00:00", 9*time.Minute + 22*time.Second + 600*time.Millisecond: "0:09:22", 25 * time.Hour: "25:00:00", -time.Second: "0:00:00",
	} {
		if got := formatDuration(d); got != want {
			t.Errorf("formatDuration(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestParsePCMType(t *testing.T) {
	for in, want := range map[string]streamer.Format{
		"audio/L16;rate=44100;channels=2":     {Rate: 44100, Channels: 2, Bits: 16},
		"audio/L16; rate=48000; channels=1":   {Rate: 48000, Channels: 1, Bits: 16},
		"audio/l24;channels=2;rate=96000":     {Rate: 96000, Channels: 2, Bits: 24},
		"audio/L16;rate=44100":                {Rate: 44100, Channels: 1, Bits: 16}, // RFC 2586: one channel unless said
		`audio/L16;rate="44100";channels="2"`: {Rate: 44100, Channels: 2, Bits: 16},
	} {
		got, ok := parsePCMType(in)
		if !ok || got != want {
			t.Errorf("parsePCMType(%q) = %+v, %v; want %+v", in, got, ok, want)
		}
	}
	for _, in := range []string{"audio/flac", "audio/L16", "audio/L16;rate=abc", "audio/L8;rate=8000", "audio/L16;rate=44100;channels=6", "audio/L16;rate=999999999"} {
		if got, ok := parsePCMType(in); ok {
			t.Errorf("parsePCMType(%q) = %+v, want a refusal", in, got)
		}
	}
}
