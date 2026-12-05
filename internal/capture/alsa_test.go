package capture_test

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fim/odx/internal/alsa"
	"github.com/fim/odx/internal/capture"
)

// The Linux side of the capture, tested wherever the tests run: the sound cards are files written in the kernel's
// format (internal/alsa/testdata, by hand, not recorded from a machine) and ffmpeg is the same stand-in script the
// macOS tests use. No test here has met a real ALSA device.
const asound = "../alsa/testdata/asound"

func linux(bin string) *capture.FFmpeg {
	return &capture.FFmpeg{Bin: bin, OS: "linux", ALSARoot: asound}
}

func TestLinuxListsTheCardsThatRecord(t *testing.T) {
	bin, _ := fakeFFmpeg(t, nil, "", 0)
	ds, err := linux(bin).Devices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ds) != 3 {
		t.Fatalf("devices %+v", ds)
	}
	for i, want := range []capture.Device{
		{Index: 0, Name: "HDA Intel PCH: ALC3246 Analog", Input: "plughw:CARD=PCH,DEV=0"},
		{Index: 1, Name: "HDA Intel PCH: ALC3246 Alt Analog", Input: "plughw:CARD=PCH,DEV=2"},
		{Index: 2, Name: "Umik-1  Gain: 18dB", Input: "plughw:CARD=U18dB,DEV=0"},
	} {
		if ds[i] != want {
			t.Errorf("device %d: %+v, want %+v", i, ds[i], want)
		}
	}
	// The default microphone is found by the same piece of its name as on macOS.
	if d, err := capture.Pick(ds, capture.DefaultDevice); err != nil || d.Index != 2 {
		t.Fatalf("the UMIK-1: %+v %v", d, err)
	}
	// Listing needs no ffmpeg run, but recording does: without one, say so now rather than at the recording.
	if _, err := (&capture.FFmpeg{OS: "linux", ALSARoot: asound}).Devices(context.Background()); !errors.Is(err, capture.ErrNoFFmpeg) {
		t.Fatalf("no ffmpeg: %v", err)
	}
}

func TestLinuxRecordsThroughALSA(t *testing.T) {
	n := 4800
	samples := make([]int32, n)
	for i := range samples {
		samples[i] = int32(4000000 * math.Sin(float64(i)/10))
	}
	bin, argsFile := fakeFFmpeg(t, samples, "", 0)
	rec, err := capture.Record(context.Background(), linux(bin), capture.Spec{Channel: 1}, 0.1)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Rate != 48000 || len(rec.Samples) != n || rec.Device.Name != "Umik-1  Gain: 18dB" {
		t.Fatalf("recording %d Hz, %d samples, %q", rec.Rate, len(rec.Samples), rec.Device.Name)
	}
	if math.Abs(rec.Samples[5]-4000000*math.Sin(0.5)/8388608) > 1e-6 {
		t.Fatalf("sample %v", rec.Samples[5])
	}
	args, _ := os.ReadFile(argsFile)
	// The device is asked for 32-bit samples, which hold whatever it has (the UMIK-1's 24 bits whole: ffmpeg's ALSA
	// input would otherwise ask for 16), at the recording's rate, with two channels: then ffmpeg keeps the one chosen.
	want := "-f\nalsa\n-c:a\npcm_s32le\n-ar\n48000\n-ac\n2\n-i\nplughw:CARD=U18dB,DEV=0\n-af\npan=mono|c0=c1\n-ac\n1\n-ar\n48000\n-f\ns24le\npipe:1\n"
	if !strings.HasSuffix(string(args), want) || strings.Contains(string(args), "avfoundation") {
		t.Fatalf("ffmpeg's arguments:\n%s\nwant them to end:\n%s", args, want)
	}
	// A channel beyond the second is asked of the device too. And a rate the microphone does not have is not asked
	// of it: ALSA would resample to it, with whatever converter the system has (a linear one where its plugins are
	// not installed), which is no way to treat a measurement. The device is opened at a rate of its own (the kernel
	// lists the UMIK-1's: 48 kHz) and ffmpeg resamples, as it does on macOS.
	if _, err := capture.Record(context.Background(), linux(bin), capture.Spec{Channel: 5, Rate: 96000, Bits: 32}, 0.01); err != nil {
		t.Fatal(err)
	}
	args, _ = os.ReadFile(argsFile)
	for _, want := range []string{"-ar\n48000\n-ac\n6\n-i\nplughw:CARD=U18dB,DEV=0\n", "pan=mono|c0=c5", "-ac\n1\n-ar\n96000\n-f\nf32le\n"} {
		if !strings.Contains(string(args), want) {
			t.Errorf("args lack %q:\n%s", want, args)
		}
	}
	// A card whose rates the kernel does not list (anything but USB audio) is asked for the recording's rate: there
	// is nothing better to ask for.
	if _, err := capture.Record(context.Background(), linux(bin), capture.Spec{Device: "ALC3246 Analog", Rate: 44100}, 0.01); err != nil {
		t.Fatal(err)
	}
	if args, _ := os.ReadFile(argsFile); !strings.Contains(string(args), "-ar\n44100\n-ac\n2\n-i\nplughw:CARD=PCH,DEV=0\n") {
		t.Fatalf("a card with unknown rates: %s", args)
	}
	// A device the caller listed and picked is recorded from as it was listed.
	known := capture.Device{Index: 0, Name: "HDA Intel PCH: ALC3246 Analog", Input: "plughw:CARD=PCH,DEV=0"}
	if _, err := capture.Record(context.Background(), linux(bin), capture.Spec{Known: &known}, 0.01); err != nil {
		t.Fatal(err)
	}
	if args, _ := os.ReadFile(argsFile); !strings.Contains(string(args), "-i\nplughw:CARD=PCH,DEV=0\n") {
		t.Fatalf("known device: %s", args)
	}
	// One that names no ALSA device (it was not listed here) is refused, not guessed at.
	if _, err := capture.Record(context.Background(), linux(bin), capture.Spec{Known: &capture.Device{Index: 7, Name: "x"}}, 0.01); err == nil {
		t.Fatal("a device without an ALSA name was recorded from")
	}
}

// What a failure says is about the system it happened on: nothing about macOS's permissions on Linux.
func TestLinuxFailuresAreExplainedForLinux(t *testing.T) {
	for name, stderr := range map[string]string{
		"held by another program": "[alsa @ 0x55d0c0a1b2c0] cannot open audio device plughw:CARD=U18dB,DEV=0 (Device or resource busy)\n",
		"not allowed":             "[alsa @ 0x55d0c0a1b2c0] cannot open audio device plughw:CARD=U18dB,DEV=0 (Permission denied)\n",
	} {
		bin, _ := fakeFFmpeg(t, nil, stderr, 1)
		_, err := capture.Record(context.Background(), linux(bin), capture.Spec{}, 0.1)
		if !errors.Is(err, capture.ErrPermission) {
			t.Fatalf("%s: %v", name, err)
		}
		// The audio group reaches a service only when the user's service manager starts again: logging in again does
		// nothing for a service that lingers.
		for _, want := range []string{"cannot open audio device", "audio group", "another program", "restart", "user@"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: the error does not say %q: %v", name, want, err)
			}
		}
		for _, wrong := range []string{"macOS", "System Settings", "Audio MIDI", "launchd", "log in again"} {
			if strings.Contains(err.Error(), wrong) {
				t.Errorf("%s: the error speaks of %s: %v", name, wrong, err)
			}
		}
	}
	// A failure that is neither is given as ffmpeg said it.
	bin, _ := fakeFFmpeg(t, nil, "[alsa @ 0x55d0c0a1b2c0] cannot open audio device plughw:CARD=U18dB,DEV=0 (No such device)\n", 1)
	if _, err := capture.Record(context.Background(), linux(bin), capture.Spec{}, 0.1); err == nil || errors.Is(err, capture.ErrPermission) || !strings.Contains(err.Error(), "No such device") {
		t.Fatalf("an unplugged device: %v", err)
	}
}

func TestSilenceIsExplainedForTheSystem(t *testing.T) {
	mac, lin := capture.SilenceHelp("darwin"), capture.SilenceHelp("linux")
	if !strings.Contains(mac, "System Settings") || !strings.Contains(mac, "Microphone") {
		t.Errorf("macOS: %q", mac)
	}
	if !strings.Contains(lin, "alsamixer") || strings.Contains(lin, "macOS") || strings.Contains(lin, "System Settings") {
		t.Errorf("Linux: %q", lin)
	}
	if other := capture.SilenceHelp("plan9"); other == "" || strings.Contains(other, "macOS") || strings.Contains(other, "alsamixer") {
		t.Errorf("another system: %q", other)
	}
}

func TestLinuxWithoutSoundCards(t *testing.T) {
	bin, _ := fakeFFmpeg(t, nil, "", 0)
	// No /proc/asound at all (a container, a kernel without sound).
	src := &capture.FFmpeg{Bin: bin, OS: "linux", ALSARoot: filepath.Join(t.TempDir(), "asound")}
	if _, err := src.Devices(context.Background()); !errors.Is(err, capture.ErrNoDevice) || !errors.Is(err, alsa.ErrNoALSA) {
		t.Fatalf("no ALSA: %v", err)
	}
	// ALSA, and no card that records: an empty list, and the recording names the microphone that is missing.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cards"), []byte("--- no soundcards ---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src.ALSARoot = dir
	if ds, err := src.Devices(context.Background()); err != nil || ds == nil || len(ds) != 0 {
		t.Fatalf("no cards: %#v %v", ds, err)
	}
	if _, err := capture.Record(context.Background(), src, capture.Spec{}, 0.1); !errors.Is(err, capture.ErrNoDevice) || !strings.Contains(err.Error(), "umik") {
		t.Fatalf("no microphone: %v", err)
	}
}

// A system the capture is not built for says so, instead of running ffmpeg with another system's input.
func TestASystemWithoutCaptureSaysSo(t *testing.T) {
	bin, argsFile := fakeFFmpeg(t, []int32{1, 2, 3}, "", 0)
	src := &capture.FFmpeg{Bin: bin, OS: "windows"}
	if _, err := src.Devices(context.Background()); !errors.Is(err, capture.ErrUnsupported) || !strings.Contains(err.Error(), "windows") {
		t.Fatalf("devices: %v", err)
	}
	if _, err := capture.Record(context.Background(), src, capture.Spec{Known: &capture.Device{Index: 1, Name: "x"}}, 0.01); !errors.Is(err, capture.ErrUnsupported) {
		t.Fatalf("record: %v", err)
	}
	if _, err := os.Stat(argsFile); err == nil {
		t.Fatal("ffmpeg was run")
	}
}
