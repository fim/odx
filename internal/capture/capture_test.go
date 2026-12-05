package capture_test

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fim/odx/internal/capture"
)

// listing is what ffmpeg 7 prints for -list_devices on a Mac with the UMIK-1 plugged in (format as ffmpeg's
// avfoundation input prints it: "[AVFoundation indev @ 0x…] [n] name").
const listing = `[AVFoundation indev @ 0x13a604a40] AVFoundation video devices:
[AVFoundation indev @ 0x13a604a40] [0] FaceTime HD Camera
[AVFoundation indev @ 0x13a604a40] [1] Capture screen 0
[AVFoundation indev @ 0x13a604a40] AVFoundation audio devices:
[AVFoundation indev @ 0x13a604a40] [0] MacBook Pro Microphone
[AVFoundation indev @ 0x13a604a40] [1] Umik-1  Gain: 18dB
[AVFoundation indev @ 0x13a604a40] [2] Microsoft Teams Audio
[in#0 @ 0x13a604780] Error opening input: Input/output error
Error opening input file .
`

func TestParseDevicesTakesTheAudioSection(t *testing.T) {
	ds := capture.ParseDevices(listing)
	if len(ds) != 3 || ds[1].Index != 1 || ds[1].Name != "Umik-1  Gain: 18dB" || ds[0].Name != "MacBook Pro Microphone" {
		t.Fatalf("devices %+v", ds)
	}
}

func TestPickDeviceBySubstring(t *testing.T) {
	ds := capture.ParseDevices(listing)
	d, err := capture.Pick(ds, "UMIK")
	if err != nil || d.Index != 1 {
		t.Fatalf("%+v %v", d, err)
	}
	if _, err := capture.Pick(ds, "scarlett"); !errors.Is(err, capture.ErrNoDevice) || !strings.Contains(err.Error(), "Umik-1") {
		t.Fatalf("missing device: %v", err)
	}
	if _, err := capture.Pick(ds, "o"); err == nil {
		t.Fatal("an ambiguous name was accepted") // "o" fits three devices
	}
}

func TestSpecDefaultsAndChecks(t *testing.T) {
	s := capture.Spec{}
	if err := s.Check(); err != nil {
		t.Fatal(err)
	}
	if s.Device != "umik" || s.Rate != 48000 || s.Bits != 24 || s.Channel != 0 {
		t.Fatalf("defaults %+v", s)
	}
	for _, bad := range []capture.Spec{{Bits: 16}, {Rate: 22050}, {Channel: -2}, {Channel: 9}} {
		if err := bad.Check(); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

// fakeFFmpeg writes a script standing in for ffmpeg: -list_devices prints the listing on stderr; a capture prints
// its arguments to argsFile and streams the given s24le samples.
func fakeFFmpeg(t *testing.T, samples []int32, stderr string, exit int) (bin, argsFile string) {
	t.Helper()
	dir := t.TempDir()
	raw := make([]byte, 0, 3*len(samples))
	for _, s := range samples {
		raw = append(raw, byte(s), byte(s>>8), byte(s>>16))
	}
	if err := os.WriteFile(filepath.Join(dir, "raw"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "listing"), []byte(listing), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "stderr"), []byte(stderr), 0o644); err != nil {
		t.Fatal(err)
	}
	argsFile = filepath.Join(dir, "args")
	bin = filepath.Join(dir, "ffmpeg")
	script := `#!/bin/sh
case "$*" in *list_devices*) cat '` + dir + `/listing' >&2; exit 1;; esac
printf '%s\n' "$@" > '` + argsFile + `'
cat '` + dir + `/raw'
cat '` + dir + `/stderr' >&2
exit ` + string(rune('0'+exit)) + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, argsFile
}

func TestFFmpegCapturesTheChosenDeviceAndChannel(t *testing.T) {
	n := 48000
	samples := make([]int32, n)
	for i := range samples {
		samples[i] = int32(4000000 * math.Sin(float64(i)/10))
	}
	bin, argsFile := fakeFFmpeg(t, samples, "", 0)
	src := &capture.FFmpeg{Bin: bin, OS: "darwin"}
	ds, err := src.Devices(context.Background())
	if err != nil || len(ds) != 3 {
		t.Fatalf("devices %v %v", ds, err)
	}
	rec, err := capture.Record(context.Background(), src, capture.Spec{Channel: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Rate != 48000 || len(rec.Samples) != n || rec.Device.Name != "Umik-1  Gain: 18dB" {
		t.Fatalf("recording %d Hz, %d samples, %q", rec.Rate, len(rec.Samples), rec.Device.Name)
	}
	if math.Abs(rec.Samples[5]-4000000*math.Sin(0.5)/8388608) > 1e-6 {
		t.Fatalf("sample %v", rec.Samples[5])
	}
	if pk := rec.PeakDBFS(); math.Abs(pk-20*math.Log10(4000000.0/8388608)) > 0.01 {
		t.Fatalf("peak %.2f", pk)
	}
	// A device the caller already picked is recorded from without listing again.
	if _, err := capture.Record(context.Background(), src, capture.Spec{Known: &capture.Device{Index: 7, Name: "x"}}, 0.1); err != nil {
		t.Fatal(err)
	}
	if args, _ := os.ReadFile(argsFile); !strings.Contains(string(args), "-i\n:7\n") {
		t.Fatalf("known device: %s", args)
	}
	if _, err := capture.Record(context.Background(), src, capture.Spec{Channel: 1}, 1); err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(argsFile)
	for _, want := range []string{"-f\navfoundation\n", "-i\n:1\n", "pan=mono|c0=c1", "-ar\n48000\n", "-f\ns24le\n", "pipe:1"} {
		if !strings.Contains(string(args), want) {
			t.Errorf("args lack %q:\n%s", want, args)
		}
	}
}

func TestSilenceIsReportedAsAPermissionProblem(t *testing.T) {
	bin, _ := fakeFFmpeg(t, make([]int32, 48000), "", 0)
	_, err := capture.Record(context.Background(), &capture.FFmpeg{Bin: bin, OS: "darwin"}, capture.Spec{}, 1)
	// What to do about it is the running system's (TestSilenceIsExplainedForTheSystem).
	if !errors.Is(err, capture.ErrSilent) || !strings.Contains(err.Error(), capture.SilenceHelp(runtime.GOOS)) {
		t.Fatalf("err %v", err)
	}
}

func TestFFmpegFailureIsExplained(t *testing.T) {
	bin, _ := fakeFFmpeg(t, nil, "[avfoundation @ 0x1] Failed to create AV capture input device: Cannot use Umik-1\n", 1)
	_, err := capture.Record(context.Background(), &capture.FFmpeg{Bin: bin, OS: "darwin"}, capture.Spec{}, 1)
	if !errors.Is(err, capture.ErrPermission) || !strings.Contains(err.Error(), "Cannot use Umik-1") {
		t.Fatalf("err %v", err)
	}
	if _, err := (&capture.FFmpeg{OS: "darwin"}).Devices(context.Background()); !errors.Is(err, capture.ErrNoFFmpeg) {
		t.Fatalf("no ffmpeg: %v", err)
	}
}

func TestFakeStreamsInRealTime(t *testing.T) {
	f := &capture.Fake{Fill: func(_ time.Time, at int64, p []float64) {
		for i := range p {
			p[i] = float64(at+int64(i)) / 1e6
		}
	}}
	start := time.Now()
	rec, err := capture.Record(context.Background(), f, capture.Spec{}, 0.3)
	if err != nil {
		t.Fatal(err)
	}
	if el := time.Since(start); el < 250*time.Millisecond {
		t.Fatalf("0.3 s took %v: the fake must keep time", el)
	}
	if len(rec.Samples) != 14400 || rec.Samples[100] != 100/1e6 {
		t.Fatalf("%d samples, [100]=%v", len(rec.Samples), rec.Samples[100])
	}
	f.Missing = true
	if _, err := capture.Record(context.Background(), f, capture.Spec{}, 0.1); !errors.Is(err, capture.ErrNoDevice) {
		t.Fatalf("missing device: %v", err)
	}
}

// A Fake on a test's clock delivers what that clock has run, not what the wall clock has: stopped, it delivers
// nothing; moved on, the samples since.
func TestFakeKeepsItsOwnClock(t *testing.T) {
	var mu sync.Mutex
	now := time.Now()
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	opened := now
	f := &capture.Fake{Clock: clock, Fill: func(start time.Time, at int64, p []float64) {
		if !start.Equal(opened) {
			t.Errorf("the stream opened at %v, not on its clock (%v)", start, opened)
		}
		for i := range p {
			p[i] = float64(at + int64(i))
		}
	}}
	st, err := f.Open(context.Background(), capture.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	got := make(chan int, 1)
	go func() {
		n, _ := st.Read(make([]float64, 480))
		got <- n
	}()
	select {
	case n := <-got:
		t.Fatalf("read %d samples with the clock stopped", n)
	case <-time.After(150 * time.Millisecond):
	}
	mu.Lock()
	now = now.Add(10 * time.Millisecond)
	mu.Unlock()
	select {
	case n := <-got:
		if n != 480 {
			t.Fatalf("read %d samples after 10 ms of the clock, want 480", n)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no samples after the clock moved on")
	}
}

func TestDecodeFormats(t *testing.T) {
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, math.Float32bits(0.25))
	if v := capture.DecodeSample(b, 32); v != 0.25 {
		t.Fatalf("f32 %v", v)
	}
	if v := capture.DecodeSample([]byte{0, 0, 0x80}, 24); v != -1 {
		t.Fatalf("s24 %v", v)
	}
}

// TestRealCapture records a second from the real microphone. Opt in with ODX_CAPTURE_TEST=1 (and
// ODX_CAPTURE_DEVICE to pick another device than the UMIK-1).
func TestRealCapture(t *testing.T) {
	if os.Getenv("ODX_CAPTURE_TEST") != "1" {
		t.Skip("set ODX_CAPTURE_TEST=1 to record from the real microphone")
	}
	bin, err := capture.FindFFmpeg("")
	if err != nil {
		t.Fatal(err)
	}
	src := &capture.FFmpeg{Bin: bin} // the system the test runs on
	ds, err := src.Devices(context.Background())
	t.Logf("devices: %+v (%v)", ds, err)
	rec, err := capture.Record(context.Background(), src, capture.Spec{Device: os.Getenv("ODX_CAPTURE_DEVICE")}, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: %d samples at %d Hz, peak %.1f dBFS, RMS %.1f dBFS", rec.Device.Name, len(rec.Samples), rec.Rate, rec.PeakDBFS(), rec.RMSDBFS())
}
