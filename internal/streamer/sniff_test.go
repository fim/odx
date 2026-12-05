package streamer

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ---- made by hand: what each container starts with ----

// mp3Frames is n MPEG-1 Layer III frames at 128 kb/s, 44.1 kHz (417 bytes each), their payload zero.
func mp3Frames(n int) []byte {
	var b []byte
	for i := 0; i < n; i++ {
		f := make([]byte, 417)
		copy(f, []byte{0xff, 0xfb, 0x90, 0x00})
		b = append(b, f...)
	}
	return b
}

// adtsFrames is n ADTS frames (AAC-LC, 44.1 kHz, stereo) of size bytes each, their payload zero.
func adtsFrames(n, size int) []byte {
	var b []byte
	for i := 0; i < n; i++ {
		f := make([]byte, size)
		copy(f, []byte{0xff, 0xf1, 0x50, 0x80 | byte(size>>11), byte(size >> 3), byte(size<<5) | 0x1f, 0xfc})
		b = append(b, f...)
	}
	return b
}

// id3 is an ID3v2.3 tag with size bytes of content.
func id3(size int) []byte {
	b := []byte{'I', 'D', '3', 3, 0, 0, byte(size >> 21 & 0x7f), byte(size >> 14 & 0x7f), byte(size >> 7 & 0x7f), byte(size & 0x7f)}
	return append(b, make([]byte, size)...)
}

// l16 is a sine at level (of full scale) as headerless 16-bit stereo PCM, big- or little-endian.
func l16(frames int, level float64, bigEndian bool) []byte {
	b := make([]byte, 0, 4*frames)
	for i := 0; i < frames; i++ {
		v := uint16(int16(math.Round(level * 32767 * math.Sin(2*math.Pi*441*float64(i)/44100))))
		for ch := 0; ch < 2; ch++ {
			if bigEndian {
				b = binary.BigEndian.AppendUint16(b, v)
			} else {
				b = binary.LittleEndian.AppendUint16(b, v)
			}
		}
	}
	return b
}

func noise(n int, seed int64) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

func wavFile(pcm16 []byte) []byte {
	h := wavHeader(Format{Rate: 44100, Channels: 2}, 16)
	binary.LittleEndian.PutUint32(h[4:], uint32(36+len(pcm16)))
	binary.LittleEndian.PutUint32(h[40:], uint32(len(pcm16)))
	return append(h, pcm16...)
}

func TestSniffCodecKnowsEachContainerByItsMagic(t *testing.T) {
	pad := make([]byte, 64)
	for name, tc := range map[string]struct {
		head []byte
		want string
	}{
		"flac":                {append([]byte("fLaC\x00\x00\x00\x22"), pad...), "flac"},
		"flac after ID3":      {append(id3(300), "fLaC\x00\x00\x00\x22"...), "flac"},
		"wav":                 {wavFile(l16(100, 0.1, false)), "wav"},
		"rf64":                {append([]byte("RF64\xff\xff\xff\xffWAVEds64"), pad...), "wav"},
		"aiff":                {append([]byte("FORM\x00\x00\x10\x00AIFFCOMM"), pad...), "aiff"},
		"aifc":                {append([]byte("FORM\x00\x00\x10\x00AIFCFVER"), pad...), "aiff"},
		"ogg":                 {append([]byte("OggS\x00\x02"), pad...), "ogg"},
		"m4a":                 {append([]byte("\x00\x00\x00\x20ftypM4A \x00\x00\x00\x00"), pad...), "mp4"},
		"mp3":                 {mp3Frames(3), "mp3"},
		"mp3 after ID3":       {append(id3(1000), mp3Frames(3)...), "mp3"},
		"mp3 joined mid-way":  {append(noise(200, 1), mp3Frames(8)...), "mp3"},
		"adts":                {adtsFrames(3, 371), "aac"},
		"adts joined mid-way": {append(make([]byte, 99), adtsFrames(8, 371)...), "aac"},
	} {
		if got, ok := SniffCodec(tc.head); !ok || got != tc.want {
			t.Errorf("%s: sniffed %q, %v; want %q", name, got, ok, tc.want)
		}
	}
}

func TestSniffCodecRefusesWhatIsNotAContainer(t *testing.T) {
	two := mp3Frames(3)[:2*417+3] // the third frame's header is cut short
	changed := mp3Frames(3)
	changed[2*417+2] = 0x94 // the third frame claims 48 kHz
	for name, head := range map[string][]byte{
		"nothing":                       nil,
		"random bytes":                  noise(64<<10, 2),
		"more random bytes":             noise(64<<10, 3),
		"silence":                       make([]byte, 64<<10),
		"L16 big-endian at -43 dBFS":    l16(16384, 0.007, true),
		"L16 little-endian at -43 dBFS": l16(16384, 0.007, false),
		"L16 big-endian, loud":          l16(16384, 0.9, true),
		"L16 little-endian, loud":       l16(16384, 0.9, false),
		"two mp3 frames":                two,
		"mp3 frames that disagree":      changed,
		"three mp3 frames after junk":   append(noise(200, 1), mp3Frames(3)...),
		"one sync word":                 append([]byte{0xff, 0xfb, 0x90, 0x00}, noise(4096, 4)...),
		"RIFF that is not WAVE":         []byte("RIFF\x00\x00\x00\x00AVI LIST"),
		"FORM that is not AIFF":         []byte("FORM\x00\x00\x00\x008SVXVHDR"),
		"a playlist":                    []byte("#EXTM3U\n#EXT-X-VERSION:3\nfile:///etc/passwd\n"),
		"an ID3 tag and nothing":        id3(100),
		"an ID3 tag and junk":           append(id3(100), noise(8192, 5)...),
	} {
		if got, ok := SniffCodec(head); ok {
			t.Errorf("%s: sniffed as %q", name, got)
		}
	}
}

// ---- the decoder refuses before ffmpeg is ever started ----

func TestDecodeRefusesMislabelledDataWithoutStartingFFmpeg(t *testing.T) {
	wav := wavFile(l16(16384, 0.007, false))
	for name, tc := range map[string]struct {
		codec string
		data  []byte
	}{
		"random bytes as mp3":         {"mp3", noise(128<<10, 7)},
		"random bytes, no hint":       {"", noise(128<<10, 8)},
		"WAV labelled mp3":            {"mp3", wav},
		"WAV labelled flac":           {"flac", wav},
		"L16 big-endian, no hint":     {"", l16(32768, 0.007, true)},
		"L16 big-endian as mp3":       {"mp3", l16(32768, 0.007, true)},
		"L16 little-endian as wav":    {"wav", l16(32768, 0.007, false)},
		"mp3 labelled flac":           {"flac", mp3Frames(200)},
		"FLAC labelled an unknown":    {"dsd", append([]byte("fLaC"), noise(1000, 9)...)},
		"short junk":                  {"", []byte("junk")},
		"an empty stream":             {"flac", nil},
		"a playlist labelled mp3":     {"mp3", []byte("#EXTM3U\nfile:///etc/passwd\n")},
		"a playlist with no hint":     {"", []byte("#EXTM3U\nfile:///etc/passwd\n")},
		"an ID3 tag over random data": {"mp3", append(id3(2000), noise(128<<10, 10)...)},
	} {
		bin, argsFile := fakeDecoderFFmpeg(t, "  Stream #0:0: Audio: mp3, 44100 Hz, stereo, fltp", false)
		_, rd, err := (&FFmpegDecoder{Bin: bin}).Decode(context.Background(), bytes.NewReader(tc.data), tc.codec, Format{})
		if err == nil {
			rd.Close()
			t.Errorf("%s: decoded", name)
			continue
		}
		if !errors.Is(err, ErrUnrecognised) {
			t.Errorf("%s: %v, want ErrUnrecognised", name, err)
		}
		if _, err := os.Stat(argsFile); err == nil {
			t.Errorf("%s: ffmpeg was started", name)
		}
	}
}

func TestDecodeNamesTheContainerItFoundAndConfinesFFmpegToItsPipe(t *testing.T) {
	m4a := append([]byte("\x00\x00\x00\x20ftypM4A \x00\x00\x00\x00"), make([]byte, 64)...)
	for name, tc := range map[string]struct {
		codec, format string
		data          []byte
	}{
		"flac":             {"flac", "flac", append([]byte("fLaC"), make([]byte, 64)...)},
		"wav, no hint":     {"", "wav", wavFile(l16(100, 0.1, false))},
		"aiff, no hint":    {"", "aiff", append([]byte("FORM\x00\x00\x10\x00AIFFCOMM"), make([]byte, 64)...)},
		"alac in mp4":      {"alac", "mov", m4a},
		"aac in mp4":       {"aac", "mov", m4a},
		"aac as ADTS":      {"aac", "aac", adtsFrames(4, 371)},
		"mp3 behind a tag": {"mp3", "mp3", append(id3(500), mp3Frames(4)...)},
		"ogg":              {"ogg", "ogg", append([]byte("OggS\x00\x02"), make([]byte, 64)...)},
	} {
		bin, argsFile := fakeDecoderFFmpeg(t, "  Stream #0:0: Audio: flac, 96000 Hz, stereo, s32 (24 bit)", false)
		_, rd, err := (&FFmpegDecoder{Bin: bin}).Decode(context.Background(), bytes.NewReader(tc.data), tc.codec, Format{})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		io.Copy(io.Discard, rd)
		rd.Close()
		args, _ := os.ReadFile(argsFile)
		s := string(args)
		for _, want := range []string{"-nostdin\n", "-protocol_whitelist\npipe\n", "-f\n" + tc.format + "\n-i\npipe:0\n"} {
			if !strings.Contains(s, want) {
				t.Errorf("%s: ffmpeg args lack %q:\n%s", name, want, s)
			}
		}
		if strings.Index(s, "-protocol_whitelist") > strings.Index(s, "-i\n") {
			t.Errorf("%s: the protocol whitelist follows the input it must confine:\n%s", name, s)
		}
	}
}

// What precedes the first frame of a stream joined mid-way, and a tag, are not passed on: ffmpeg gets frames only.
func TestDecodeStartsFFmpegAtTheFirstFrame(t *testing.T) {
	bin, _ := fakeDecoderFFmpeg(t, "  Stream #0:0: Audio: mp3, 44100 Hz, stereo, fltp", false)
	frames := mp3Frames(9)
	for name, lead := range map[string][]byte{"a tag": id3(700), "part of a frame": make([]byte, 133)} {
		_, rd, err := (&FFmpegDecoder{Bin: bin}).Decode(context.Background(), iotestOneByte{bytes.NewReader(append(lead, frames...))}, "mp3", Format{})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		out, _ := io.ReadAll(rd) // the fake ffmpeg passes its input through
		rd.Close()
		if !bytes.Equal(out, frames) {
			t.Errorf("%s: ffmpeg was given %d bytes, want the %d of the frames alone", name, len(out), len(frames))
		}
	}
}

// ---- with the real ffmpeg (skipped when there is none): every container decodes, at the level it was made ----

func TestRealFFmpegDecodesEachContainerAtItsOwnLevel(t *testing.T) {
	bin, err := FindFFmpeg("")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	dir := t.TempDir()
	raw := filepath.Join(dir, "in.raw")
	os.WriteFile(raw, l16(22050, 0.1, false), 0o644) // half a second at -20 dBFS
	for _, tc := range []struct {
		name, file string
		hints      []string
		enc        []string
	}{
		{"flac", "a.flac", []string{"flac", ""}, []string{"-c:a", "flac"}},
		{"wav", "a.wav", []string{"wav", ""}, []string{"-c:a", "pcm_s16le"}},
		{"aiff", "a.aiff", []string{"aiff", ""}, []string{"-c:a", "pcm_s16be"}},
		{"ogg", "a.ogg", []string{"ogg", ""}, []string{"-c:a", "flac", "-f", "ogg"}},
		{"mp3", "a.mp3", []string{"mp3", ""}, []string{"-c:a", "libmp3lame", "-b:a", "128k"}},
		{"mp3 with a tag", "b.mp3", []string{"mp3", ""}, []string{"-c:a", "libmp3lame", "-b:a", "128k", "-id3v2_version", "3", "-metadata", "title=A title"}},
		{"aac in mp4", "a.m4a", []string{"aac", "mp4", ""}, []string{"-c:a", "aac", "-movflags", "+faststart"}},
		{"alac in mp4", "b.m4a", []string{"alac", ""}, []string{"-c:a", "alac", "-movflags", "+faststart"}},
		{"aac as ADTS", "a.aac", []string{"aac", ""}, []string{"-c:a", "aac", "-f", "adts"}},
	} {
		path := filepath.Join(dir, tc.file)
		args := append([]string{"-hide_banner", "-nostdin", "-loglevel", "error", "-f", "s16le", "-ar", "44100", "-ac", "2", "-i", raw}, tc.enc...)
		if out, err := exec.Command(bin, append(args, path)...).CombinedOutput(); err != nil {
			t.Logf("%s: this ffmpeg cannot make it, skipped: %v %s", tc.name, err, bytes.TrimSpace(out))
			continue
		}
		data, _ := os.ReadFile(path)
		for _, hint := range tc.hints {
			f, rd, err := (&FFmpegDecoder{Bin: bin}).Decode(context.Background(), bytes.NewReader(data), hint, Format{})
			if err != nil {
				t.Errorf("%s as %q: %v", tc.name, hint, err)
				continue
			}
			out, err := io.ReadAll(rd)
			rd.Close()
			if err != nil || f.Rate != 44100 || f.Channels != 2 {
				t.Errorf("%s as %q: %+v, %v", tc.name, hint, f, err)
				continue
			}
			if n := len(out) / 8; n < 20000 || n > 26000 {
				t.Errorf("%s as %q: %d frames came out of half a second", tc.name, hint, n)
			}
			peak := 0.0
			for i := 0; i+4 <= len(out); i += 4 {
				peak = max(peak, math.Abs(float64(int32(binary.LittleEndian.Uint32(out[i:]))))/(1<<31))
			}
			if peak < 0.08 || peak > 0.13 {
				t.Errorf("%s as %q: peak %.3f of full scale from a source at 0.100", tc.name, hint, peak)
			}
		}
		// Under any other label it is refused, not guessed at.
		wrong := "mp3"
		if strings.HasPrefix(tc.name, "mp3") {
			wrong = "flac"
		}
		if _, rd, err := (&FFmpegDecoder{Bin: bin}).Decode(context.Background(), bytes.NewReader(data), wrong, Format{}); !errors.Is(err, ErrUnrecognised) {
			if err == nil {
				rd.Close()
			}
			t.Errorf("%s labelled %s: %v, want ErrUnrecognised", tc.name, wrong, err)
		}
	}
	// What used to come out at full scale: quiet PCM under a wrong label, or none.
	for name, tc := range map[string]struct {
		codec string
		data  []byte
	}{
		"WAV as mp3":              {"mp3", wavFile(l16(44100, 0.007, false))},
		"L16 big-endian, no hint": {"", l16(44100, 0.007, true)},
		"random bytes as mp3":     {"mp3", noise(256<<10, 11)},
	} {
		if _, rd, err := (&FFmpegDecoder{Bin: bin}).Decode(context.Background(), bytes.NewReader(tc.data), tc.codec, Format{}); !errors.Is(err, ErrUnrecognised) {
			if err == nil {
				rd.Close()
			}
			t.Errorf("%s: %v, want ErrUnrecognised", name, err)
		}
	}
}
