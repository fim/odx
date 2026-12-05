package streamer

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func s32(b []byte, i int) int32 { return int32(binary.LittleEndian.Uint32(b[4*i:])) }

func TestRawPCMIsConvertedWithoutFFmpeg(t *testing.T) {
	d := &FFmpegDecoder{} // no ffmpeg at all
	// 16-bit mono: left-justified and duplicated.
	in := []byte{0x01, 0x00, 0xff, 0xff, 0x00, 0x80}
	f, rd, err := d.Decode(context.Background(), bytes.NewReader(in), "pcm", Format{Rate: 44100, Channels: 1, Bits: 16})
	if err != nil {
		t.Fatal(err)
	}
	if f != (Format{Rate: 44100, Channels: 2, Bits: 16}) {
		t.Fatalf("format %+v", f)
	}
	out, _ := io.ReadAll(rd)
	if len(out) != 24 || s32(out, 0) != 1<<16 || s32(out, 1) != 1<<16 || s32(out, 2) != -1<<16 || s32(out, 4) != -1<<31 {
		t.Fatalf("16-bit mono: % x", out)
	}
	// 24-bit stereo, read in awkward pieces.
	in = []byte{0x01, 0x00, 0x00, 0xff, 0xff, 0xff, 0x00, 0x00, 0x80, 0xff, 0xff, 0x7f}
	f, rd, err = d.Decode(context.Background(), iotestOneByte{bytes.NewReader(in)}, "pcm", Format{Rate: 96000, Channels: 2, Bits: 24})
	if err != nil {
		t.Fatal(err)
	}
	out, _ = io.ReadAll(rd)
	if f.Bits != 24 || f.Rate != 96000 || len(out) != 16 || s32(out, 0) != 1<<8 || s32(out, 1) != -1<<8 || s32(out, 2) != -1<<31 || s32(out, 3) != 0x7fffff00 {
		t.Fatalf("24-bit stereo: %+v % x", f, out)
	}
	// 32-bit stereo passes through untouched.
	in = pcm(5, 3)
	_, rd, _ = d.Decode(context.Background(), bytes.NewReader(in), "pcm", Format{Rate: 48000, Channels: 2, Bits: 32})
	out, _ = io.ReadAll(rd)
	if !bytes.Equal(out, in) {
		t.Fatal("32-bit stereo was changed")
	}
	if err := rd.Close(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Format{{Rate: 44100, Channels: 3, Bits: 16}, {Rate: 44100, Channels: 2, Bits: 8}, {Rate: 0, Channels: 2, Bits: 16}} {
		if _, _, err := d.Decode(context.Background(), bytes.NewReader(nil), "pcm", bad); !errors.Is(err, ErrFormat) {
			t.Errorf("raw %+v: %v", bad, err)
		}
	}
}

type iotestOneByte struct{ r io.Reader }

func (o iotestOneByte) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return o.r.Read(p[:1])
}

func TestSwapBytes(t *testing.T) {
	out, _ := io.ReadAll(SwapBytes(iotestOneByte{bytes.NewReader([]byte{1, 2, 3, 4, 5, 6, 7})}, 3))
	if !bytes.Equal(out, []byte{3, 2, 1, 6, 5, 4}) {
		t.Fatalf("% x", out)
	}
}

func TestCompressedAudioNeedsFFmpeg(t *testing.T) {
	d := &FFmpegDecoder{}
	if _, _, err := d.Decode(context.Background(), bytes.NewReader([]byte("fLaC")), "flac", Format{}); !errors.Is(err, ErrNoFFmpeg) {
		t.Fatalf("err %v", err)
	}
}

// fakeDecoderFFmpeg is a script standing in for ffmpeg: it records its arguments, prints an input description on
// stderr as ffmpeg does, writes a WAV header for 96 kHz and then whatever it reads on stdin, slowly if asked.
func fakeDecoderFFmpeg(t *testing.T, stderrLine string, hang bool) (bin, argsFile string) {
	t.Helper()
	dir := t.TempDir()
	argsFile = filepath.Join(dir, "args")
	hdr := filepath.Join(dir, "hdr")
	if err := os.WriteFile(hdr, wavHeader(Format{Rate: 96000, Channels: 2, Bits: 32}, 32), 0o644); err != nil {
		t.Fatal(err)
	}
	tail := "cat\n"
	if hang {
		tail = "cat\nexec sleep 30\n"
	}
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\necho '" + stderrLine + "' >&2\ncat '" + hdr + "'\n" + tail
	bin = filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, argsFile
}

func TestFFmpegDecodesAtTheSourcesOwnRate(t *testing.T) {
	bin, argsFile := fakeDecoderFFmpeg(t, "  Stream #0:0: Audio: flac, 96000 Hz, stereo, s32 (24 bit)", false)
	d := &FFmpegDecoder{Bin: bin}
	in := append([]byte("fLaC"), pcm(3, 100)[4:]...) // what makes it FLAC to the decoder; the fake passes it through
	f, rd, err := d.Decode(context.Background(), bytes.NewReader(in), "flac", Format{})
	if err != nil {
		t.Fatal(err)
	}
	if f != (Format{Rate: 96000, Channels: 2, Bits: 24}) {
		t.Fatalf("format %+v", f)
	}
	out, err := io.ReadAll(rd)
	if err != nil || !bytes.Equal(out, in) {
		t.Fatalf("pcm: %d bytes, %v", len(out), err)
	}
	if err := rd.Close(); err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(argsFile)
	s := string(args)
	for _, want := range []string{"-f\nflac\n", "-i\npipe:0\n", "-ac\n2\n", "-c:a\npcm_s32le\n", "-f\nwav\n", "pipe:1"} {
		if !strings.Contains(s, want) {
			t.Errorf("ffmpeg args lack %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "-ar\n") {
		t.Errorf("the decoder asks ffmpeg to resample:\n%s", s)
	}
}

func TestClosingTheReaderStopsFFmpegPromptly(t *testing.T) {
	bin, _ := fakeDecoderFFmpeg(t, "  Stream #0:0: Audio: mp3, 44100 Hz, stereo, fltp, 320 kb/s", true)
	d := &FFmpegDecoder{Bin: bin}
	pr, pw := io.Pipe() // a source that never ends
	defer pw.Close()
	go pw.Write(mp3Frames(3)) // enough to know it for MP3: Decode does not wait for more of a stream that has no end
	f, rd, err := d.Decode(context.Background(), pr, "", Format{})
	if err != nil {
		t.Fatal(err)
	}
	if f.Bits != 24 { // a lossy codec decodes to floats: no native depth
		t.Fatalf("format %+v", f)
	}
	buf := make([]byte, 80)
	if _, err := io.ReadFull(rd, buf); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := rd.Close(); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("close took %v", d)
	}
	if _, err := rd.Read(buf); err == nil {
		t.Fatal("read after close succeeded")
	}
}

func TestAFailedDecodeSaysWhy(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "ffmpeg")
	os.WriteFile(bin, []byte("#!/bin/sh\necho 'pipe:0: Invalid data found when processing input' >&2\nexit 1\n"), 0o755)
	d := &FFmpegDecoder{Bin: bin}
	_, _, err := d.Decode(context.Background(), bytes.NewReader([]byte("fLaC and then junk")), "", Format{})
	if err == nil || !strings.Contains(err.Error(), "Invalid data") {
		t.Fatalf("err %v", err)
	}
}

// With the real ffmpeg (skipped when there is none): a FLAC made by ffmpeg into a temporary file decodes to its own
// rate and depth, sample-exact. Nothing is played: both ffmpeg runs write to files and pipes only.
func TestRealFFmpegDecodesFLACBitExact(t *testing.T) {
	bin, err := FindFFmpeg("")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	dir := t.TempDir()
	raw := make([]byte, 0, 4*2*4410)
	for i := 0; i < 4410; i++ {
		raw = binary.LittleEndian.AppendUint16(raw, uint16(int16(i*7)))
		raw = binary.LittleEndian.AppendUint16(raw, uint16(int16(-i*3)))
	}
	rawFile, flacFile := filepath.Join(dir, "in.raw"), filepath.Join(dir, "in.flac")
	os.WriteFile(rawFile, raw, 0o644)
	if out, err := exec.Command(bin, "-hide_banner", "-nostdin", "-loglevel", "error", "-f", "s16le", "-ar", "44100", "-ac", "2", "-i", rawFile, "-c:a", "flac", flacFile).CombinedOutput(); err != nil {
		t.Fatalf("make the FLAC: %v %s", err, out)
	}
	flac, _ := os.ReadFile(flacFile)
	d := &FFmpegDecoder{Bin: bin}
	f, rd, err := d.Decode(context.Background(), bytes.NewReader(flac), "flac", Format{})
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	if f != (Format{Rate: 44100, Channels: 2, Bits: 16}) {
		t.Fatalf("format %+v", f)
	}
	out, err := io.ReadAll(rd)
	if err != nil || len(out) != 8*4410 {
		t.Fatalf("%d bytes, %v", len(out), err)
	}
	for i := 0; i < 4410; i++ {
		if s32(out, 2*i) != int32(int16(i*7))<<16 || s32(out, 2*i+1) != int32(int16(-i*3))<<16 {
			t.Fatalf("frame %d: %d %d", i, s32(out, 2*i), s32(out, 2*i+1))
		}
	}
}
