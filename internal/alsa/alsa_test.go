package alsa_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/fim/odx/internal/alsa"
)

// testdata/asound is written by hand in the format the kernel prints (sound/core/init.c and sound/core/pcm.c): a
// laptop's own codec, a UMIK-1 and a USB DAC. It was not recorded from a machine.
const root = "testdata/asound"

func TestListReadsTheCardsAndTheirDevices(t *testing.T) {
	ps, err := alsa.List(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 5 {
		t.Fatalf("%d devices: %+v", len(ps), ps)
	}
	if p := ps[0]; p.Card != 0 || p.CardID != "PCH" || p.CardName != "HDA Intel PCH" || p.Device != 0 || p.Name != "ALC3246 Analog" || !p.Playback || !p.Capture {
		t.Fatalf("the codec's analog device: %+v", p)
	}
	if p := ps[1]; p.Device != 2 || p.Name != "ALC3246 Alt Analog" || p.Playback || !p.Capture {
		t.Fatalf("a device that only records: %+v", p)
	}
	if p := ps[2]; p.Device != 3 || !p.Playback || p.Capture {
		t.Fatalf("a device that only plays: %+v", p)
	}
	// A name keeps the spaces the device gave it: the UMIK-1's holds two in a row.
	if p := ps[3]; p.Card != 1 || p.CardID != "U18dB" || p.CardName != "Umik-1  Gain: 18dB" || !p.Capture || p.Playback {
		t.Fatalf("the microphone: %+v", p)
	}
	// The device is named to ALSA by the card's id, which stays when cards come and go; its number does not.
	if got := ps[3].Plug(); got != "plughw:CARD=U18dB,DEV=0" {
		t.Fatalf("the microphone's ALSA name: %q", got)
	}
}

// A card is called by its own name where one device of it is listed, and by the card's and the device's where
// several are; two alike are numbered, so each can be chosen.
func TestNamesTellDevicesApart(t *testing.T) {
	ps, err := alsa.List(root)
	if err != nil {
		t.Fatal(err)
	}
	var in, out []alsa.PCM
	for _, p := range ps {
		if p.Capture {
			in = append(in, p)
		}
		if p.Playback {
			out = append(out, p)
		}
	}
	if got, want := alsa.Names(in), []string{"HDA Intel PCH: ALC3246 Analog", "HDA Intel PCH: ALC3246 Alt Analog", "Umik-1  Gain: 18dB"}; !slices.Equal(got, want) {
		t.Fatalf("inputs %q, want %q", got, want)
	}
	if got, want := alsa.Names(out), []string{"HDA Intel PCH: ALC3246 Analog", "HDA Intel PCH: HDMI 0", "USB Audio DAC"}; !slices.Equal(got, want) {
		t.Fatalf("outputs %q, want %q", got, want)
	}
	twins := []alsa.PCM{{Card: 1, CardID: "DAC", CardName: "USB Audio DAC"}, {Card: 2, CardID: "DAC_1", CardName: "USB Audio DAC"}}
	if got, want := alsa.Names(twins), []string{"USB Audio DAC", "USB Audio DAC (2)"}; !slices.Equal(got, want) {
		t.Fatalf("twins %q, want %q", got, want)
	}
}

// What a device runs at is known only while something has it open.
func TestRunningIsWhatAnOpenDeviceRunsAt(t *testing.T) {
	ps, err := alsa.List(root)
	if err != nil {
		t.Fatal(err)
	}
	if hw, ok := alsa.Running(root, ps[4], true); !ok || hw.Rate != 44100 || hw.Format != "S32_LE" || hw.Channels != 2 {
		t.Fatalf("the DAC, playing: %+v %v", hw, ok)
	}
	if hw, ok := alsa.Running(root, ps[0], true); ok {
		t.Fatalf("a closed device: %+v", hw)
	}
	if hw, ok := alsa.Running(root, ps[3], false); ok { // no such file
		t.Fatalf("a device with nothing to read: %+v", hw)
	}
}

func TestASystemWithoutALSAIsToldApartFromOneWithoutCards(t *testing.T) {
	if _, err := alsa.List(filepath.Join(t.TempDir(), "asound")); !errors.Is(err, alsa.ErrNoALSA) {
		t.Fatalf("no /proc/asound: %v", err)
	}
	// ALSA with no card at all: the kernel prints "--- no soundcards ---".
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cards"), []byte("--- no soundcards ---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ps, err := alsa.List(dir); err != nil || len(ps) != 0 {
		t.Fatalf("no cards: %+v %v", ps, err)
	}
}

func TestLinesThatAreNotDevicesAreSkipped(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"cards": " 3 [Device         ]: USB-Audio - A - B\n                      long name\nnonsense\n",
		"pcm":   "03-00: USB Audio : A name : with colons : playback 1 : capture 1\nnot a line\n09-00: orphan : orphan : playback 1\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ps, err := alsa.List(dir)
	if err != nil || len(ps) != 1 {
		t.Fatalf("%+v %v", ps, err)
	}
	if p := ps[0]; p.Card != 3 || p.CardID != "Device" || p.CardName != "A - B" || p.Name != "A name : with colons" || !p.Playback || !p.Capture {
		t.Fatalf("%+v", p)
	}
}

// A hw_params cut short (read while the kernel was writing it, or a rate line with nothing after it) is a device
// whose rate is not known, not a crash.
func TestRunningSurvivesATruncatedFile(t *testing.T) {
	for name, text := range map[string]string{
		"nothing after rate":        "access: MMAP_INTERLEAVED\nformat: S32_LE\nsubformat: STD\nchannels: 2\nrate: ",
		"a rate line that is empty": "access: MMAP_INTERLEAVED\nformat: S32_LE\nrate: \nperiod_size: 1024\n",
		"blanks for a rate":         "format: S32_LE\nrate:    \n",
		"no rate at all":            "format: S32_LE\nchannels: 2\n",
		"empty":                     "",
	} {
		root := t.TempDir()
		dir := filepath.Join(root, "card0", "pcm0p", "sub0")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "hw_params"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		if hw, ok := alsa.Running(root, alsa.PCM{Card: 0, Device: 0, Playback: true}, true); ok || hw.Rate != 0 {
			t.Errorf("%s: %+v %v", name, hw, ok)
		}
	}
}

// The rate a device is opened at is one it has itself, where the kernel says which those are (USB audio does, in
// the card's stream file), so that ALSA has nothing to resample: the rate wanted when the device has it, else the
// nearest one above, else its highest. Where the kernel does not say, the rate wanted is all there is to ask for,
// and the caller is told it is not known.
func TestNativeRateIsOneTheDeviceHas(t *testing.T) {
	ps, err := alsa.List(root)
	if err != nil {
		t.Fatal(err)
	}
	mic, dac, builtin := ps[3], ps[4], ps[0]
	if mic.CardID != "U18dB" || dac.CardID != "DAC" || builtin.CardID != "PCH" {
		t.Fatalf("the fixtures moved: %+v", ps)
	}
	for _, c := range []struct {
		name     string
		p        alsa.PCM
		playback bool
		want     int
		rate     int
		known    bool
	}{
		{"the microphone's one rate", mic, false, 48000, 48000, true},
		{"a rate above the microphone's", mic, false, 96000, 48000, true},
		{"a rate below the microphone's", mic, false, 44100, 48000, true},
		{"a DAC that has the rate", dac, true, 44100, 44100, true},
		{"a rate of the DAC's second setting", dac, true, 192000, 192000, true},
		{"between two of the DAC's", dac, true, 64000, 88200, true},
		{"above all of the DAC's", dac, true, 384000, 192000, true},
		{"the DAC does not record", dac, false, 48000, 48000, false},
		{"the microphone does not play", mic, true, 48000, 48000, false},
		{"a card that is not USB audio", builtin, false, 44100, 44100, false},
	} {
		if rate, known := alsa.NativeRate(root, c.p, c.playback, c.want); rate != c.rate || known != c.known {
			t.Errorf("%s: %d %v, want %d %v", c.name, rate, known, c.rate, c.known)
		}
	}
	// A device that runs at any rate in a range.
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "card0"), 0o755); err != nil {
		t.Fatal(err)
	}
	text := "Capture:\n  Status: Stop\n  Interface 1\n    Altset 1\n    Format: S16_LE\n    Channels: 1\n    Rates: 8000 - 96000 (continuous)\n"
	if err := os.WriteFile(filepath.Join(dir, "card0", "stream0"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	any := alsa.PCM{Card: 0, Device: 0, Capture: true}
	for want, rate := range map[int]int{44100: 44100, 192000: 96000, 4000: 8000} {
		if got, known := alsa.NativeRate(dir, any, false, want); got != rate || !known {
			t.Errorf("continuous, %d wanted: %d %v", want, got, known)
		}
	}
	// A stream file with nothing this can read in it.
	if err := os.WriteFile(filepath.Join(dir, "card0", "stream0"), []byte("Capture:\n  Status: Stop\n    Rates: \n    Rates: fast\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, known := alsa.NativeRate(dir, any, false, 48000); got != 48000 || known {
		t.Errorf("unreadable rates: %d %v", got, known)
	}
}
