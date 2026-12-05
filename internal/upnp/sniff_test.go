package upnp

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"testing"

	"github.com/fim/odx/internal/streamer"
)

// mpegFrames is n MPEG-1 Layer III frames (128 kbit/s, 44.1 kHz: 417 bytes each), headers real, payload empty.
func mpegFrames(n int) []byte {
	var out []byte
	for i := 0; i < n; i++ {
		f := make([]byte, 417)
		copy(f, []byte{0xFF, 0xFB, 0x90, 0x64})
		out = append(out, f...)
	}
	return out
}

// adtsFrames is n ADTS frames (AAC LC, 44.1 kHz, stereo, 200 bytes each), headers real, payload empty.
func adtsFrames(n int) []byte {
	var out []byte
	for i := 0; i < n; i++ {
		f := make([]byte, 200)
		copy(f, []byte{0xFF, 0xF1, 0x50, 0x80, 200 >> 3, 0x1F, 0xFC})
		out = append(out, f...)
	}
	return out
}

func noise(n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(1)).Read(b)
	return b
}

// lpcm is headerless big-endian 16-bit stereo: a quiet signal, as a server sends audio/L16.
func lpcm(frames int) []byte {
	var b []byte
	for i := 0; i < frames; i++ {
		b = binary.BigEndian.AppendUint16(b, uint16(int16(i%200-100)))
		b = binary.BigEndian.AppendUint16(b, uint16(int16(100-i%200)))
	}
	return b
}

func TestTheBytesDecideTheCodec(t *testing.T) {
	id3 := func(size int, rest []byte) []byte { return append(id3Tag(size), rest...) }
	for name, tc := range map[string]struct {
		head  []byte
		label string
		want  string
	}{
		"FLAC":                             {[]byte("fLaC\x00\x00\x00\x22"), "", "flac"},
		"FLAC labelled MP3":                {[]byte("fLaC\x00\x00\x00\x22"), "audio/mpeg", "flac"},
		"WAV":                              {[]byte(magicWAV + "fmt "), "", "wav"},
		"WAV labelled MP3":                 {[]byte(magicWAV + "fmt "), "audio/mpeg", "wav"},
		"RF64":                             {[]byte("RF64\xff\xff\xff\xffWAVEds64"), "audio/wav", "wav"},
		"AIFF":                             {[]byte(magicAIFF + "COMM"), "", "aiff"},
		"AIFF-C":                           {[]byte("FORM\x00\x00\x08\x24AIFCFVER"), "", "aiff"},
		"Ogg":                              {[]byte("OggS\x00\x02"), "audio/flac", "ogg"},
		"MP4":                              {[]byte(magicMP4 + "\x00\x00\x00\x00"), "", "mp4"},
		"MP3 frames":                       {mpegFrames(4), "", "mp3"},
		"MP3 frames labelled FLAC":         {mpegFrames(4), "audio/flac", "mp3"},
		"MP3 behind an ID3 tag":            {id3(300, mpegFrames(4)), "", "mp3"},
		"FLAC behind an ID3 tag":           {id3(300, []byte("fLaC\x00\x00\x00\x22")), "audio/mpeg", "flac"},
		"ADTS frames":                      {adtsFrames(4), "", "aac"},
		"ADTS frames labelled MP3":         {adtsFrames(4), "audio/mpeg", "aac"},
		"ADTS behind an ID3 tag":           {id3(300, adtsFrames(4)), "audio/mpeg", "aac"},
		"a radio stream joined mid-frame":  {append(make([]byte, 133), mpegFrames(9)...), "audio/mpeg", "mp3"},
		"an AAC stream joined mid-frame":   {append(make([]byte, 77), adtsFrames(9)...), "audio/aac", "aac"},
		"a radio stream, whatever it says": {append(make([]byte, 133), mpegFrames(9)...), "audio/flac", "mp3"},
		"five frames mid-stream":           {append(make([]byte, 133), mpegFrames(5)...), "audio/mpeg", ""},
		"an ID3 tag and no more":           {id3(1<<20, nil)[:4096], "audio/mpeg", ""},
		"an ID3 tag and no more, as AAC":   {id3(1<<20, nil)[:4096], "audio/aac", ""},
		"two MP3 frames":                   {mpegFrames(2), "audio/mpeg", ""},
		"MP3 frames that do not agree":     {append(mpegFrames(2), 0xFF, 0xFB, 0x94, 0x64), "audio/mpeg", ""},
		"noise labelled MP3":               {noise(64 << 10), "audio/mpeg", ""},
		"noise labelled AAC":               {noise(64 << 10), "audio/aac", ""},
		"noise labelled FLAC":              {noise(64 << 10), "audio/flac", ""},
		"big-endian PCM without a header":  {lpcm(16 << 10), "", ""},
		"big-endian PCM labelled MP3":      {lpcm(16 << 10), "audio/mpeg", ""},
		"silence":                          {make([]byte, 64<<10), "audio/mpeg", ""},
		"a web page":                       {[]byte("<!DOCTYPE html><html><body>404</body></html>"), "audio/mpeg", ""},
		"RIFF that is no WAVE":             {[]byte("RIFF\x24\x08\x00\x00AVI LIST"), "audio/wav", ""},
		"nothing":                          {nil, "audio/flac", ""},
	} {
		got, raw, _, err := identify(bytes.NewReader(tc.head), tc.label, tc.label)
		if got != tc.want || raw.Rate != 0 || (err == nil) != (tc.want != "") {
			t.Errorf("%s: identify = %q, %+v, %v; want %q", name, got, raw, err, tc.want)
		}
		// The renderer and the decoder go by one rule: what one accepts the other does.
		if c, ok := streamer.SniffCodec(tc.head); c != tc.want || ok != (tc.want != "") {
			t.Errorf("%s: streamer.SniffCodec = %q, %v; the renderer says %q", name, c, ok, tc.want)
		}
	}
}

// The finding: the codec came from the label alone, and the decoder turns mislabelled data into full-scale noise.
func TestAMislabelledFileIsPlayedAsWhatItIsOrNotAtAll(t *testing.T) {
	h := newHarness(t)
	h.set(h.media.file("/a.mp3", "audio/mpeg", fakeMedia(magicWAV, 8000, 400)), "audio/mpeg", "A", "")
	h.play()
	h.begins(1)
	h.waitState("STOPPED")
	if got := h.dec.codecs(); len(got) != 1 || got[0] != "wav" {
		t.Fatalf("a WAV file labelled audio/mpeg was decoded as %q, want wav and never mp3", got)
	}
	if w := h.sink.tracks(); len(w) != 1 || !bytes.Equal(w[0].data, pcm(0, 400)) {
		t.Fatalf("the hub got %d tracks, want the WAV file's audio", len(w))
	}
}

func TestWhatIsNoAudioFormatIsRefusedAndNothingPlays(t *testing.T) {
	for name, tc := range map[string]struct {
		path, serverType, resType string
		body                      []byte
	}{
		"random bytes labelled audio/mpeg":          {"/a.mp3", "audio/mpeg", "audio/mpeg", noise(100 << 10)},
		"random bytes labelled audio/flac":          {"/a.flac", "audio/flac", "audio/flac", noise(100 << 10)},
		"LPCM as application/octet-stream":          {"/a", "application/octet-stream", "", lpcm(8000)},
		"LPCM with only an extension to go by":      {"/a.wav", "application/octet-stream", "", lpcm(8000)},
		"LPCM whose metadata says L16 without rate": {"/a.pcm", "application/octet-stream", "audio/L16", lpcm(8000)},
		"LPCM whose server says L16 without a rate": {"/a.pcm", "audio/L16", "", lpcm(8000)},
		"LPCM labelled audio/mpeg":                  {"/a.mp3", "audio/mpeg", "audio/mpeg", lpcm(8000)},
		"an unknown type and unknown first bytes":   {"/a.xyz", "audio/x-unknown", "audio/x-unknown", []byte("XYZ1 some new format")},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			url := h.media.file(tc.path, tc.serverType, tc.body)
			meta := ""
			if tc.resType != "" {
				meta = didlFor(url, tc.resType, "A", "")
			}
			h.avt("SetAVTransportURI", "CurrentURI", url, "CurrentURIMetaData", meta)
			h.play()
			eventually(t, "the track to be refused", func() bool {
				ti := h.avt("GetTransportInfo")
				return ti["CurrentTransportState"] == "STOPPED" && ti["CurrentTransportStatus"] == "ERROR_OCCURRED"
			})
			if n := h.dec.count(); n != 0 {
				t.Fatalf("the decoder was handed the bytes (%q)", h.dec.codecs())
			}
			if w := h.sink.tracks(); len(w) != 0 {
				t.Fatalf("%d tracks begun", len(w))
			}
		})
	}
}

func TestEveryRealFormatIsAcceptedWhateverItIsCalled(t *testing.T) {
	for name, tc := range map[string]struct {
		body  []byte
		want  string
		plays bool // the fake decoder can decode it; otherwise only the hint is checked
	}{
		"FLAC":            {fakeMedia(magicFLAC, 8000, 400), "flac", true},
		"WAV":             {fakeMedia(magicWAV, 8000, 400), "wav", true},
		"AIFF":            {fakeMedia(magicAIFF, 8000, 400), "aiff", true},
		"Ogg":             {fakeMedia(oggMagic, 8000, 400), "ogg", true},
		"MP4":             {fakeMedia(magicMP4, 8000, 400), "mp4", true},
		"MP3 with a tag":  {fakeMP3(400), "mp3", true},
		"MP3 frames":      {mpegFrames(40), "mp3", false},
		"ADTS AAC frames": {adtsFrames(80), "aac", false},
	} {
		for _, label := range []string{"audio/flac", "audio/mpeg", "audio/mp4", "application/octet-stream", ""} {
			t.Run(name+" as "+label, func(t *testing.T) {
				h := newHarness(t)
				h.avt("SetAVTransportURI", "CurrentURI", h.media.file("/a", label, tc.body), "CurrentURIMetaData", "")
				h.play()
				h.begins(1)
				h.waitState("STOPPED")
				if got := h.dec.codecs(); len(got) != 1 || got[0] != tc.want {
					t.Fatalf("decoded as %q, want %q", got, tc.want)
				}
				if w := h.sink.tracks(); tc.plays && (len(w) != 1 || !bytes.Equal(w[0].data, pcm(0, 400))) {
					t.Fatalf("the hub did not get the track's audio (%d tracks)", len(w))
				}
			})
		}
	}
}

// Raw PCM is converted by the front end only when the type says so with its rate; a file that is labelled so and
// starts as a container does is that container.
func TestRawPCMNeedsItsTypeSpelledOut(t *testing.T) {
	h := newHarness(t)
	h.avt("SetAVTransportURI", "CurrentURI", h.media.file("/a", "audio/L16;rate=8000;channels=2", fakeMedia(magicWAV, 8000, 400)), "CurrentURIMetaData", "")
	h.play()
	h.begins(1)
	h.waitState("STOPPED")
	if got := h.dec.codecs(); len(got) != 1 || got[0] != "wav" {
		t.Fatalf("a WAV file labelled audio/L16 went to the decoder as %q, want wav (not played as raw samples)", got)
	}

	// The metadata's L16 with a rate counts when the server says nothing.
	h = newHarness(t)
	url := h.media.file("/b", "application/octet-stream", lpcm(800))
	h.avt("SetAVTransportURI", "CurrentURI", url, "CurrentURIMetaData", didlFor(url, "audio/L16;rate=8000;channels=2", "B", ""))
	h.play()
	h.begins(1)
	h.waitState("STOPPED")
	if w := h.sink.tracks(); h.dec.count() != 0 || len(w) != 1 || len(w[0].data) != 800*8 {
		t.Fatalf("L16 named by the metadata: %d decoder calls, %d tracks", h.dec.count(), len(w))
	}
}
