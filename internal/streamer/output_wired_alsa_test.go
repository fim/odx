package streamer

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The Linux side of the wired output, tested wherever the tests run: the sound cards are files written in the
// kernel's format (internal/alsa/testdata, by hand, not recorded from a machine) and aplay is a stand-in script. No
// test here has met a real ALSA device.
const asound = "../alsa/testdata/asound"

// fakeAplay writes a script standing in for aplay: it leaves its arguments in args and what it was fed in data.
func fakeAplay(t *testing.T) (bin, args, data string) {
	t.Helper()
	dir := t.TempDir()
	args, data, bin = filepath.Join(dir, "args"), filepath.Join(dir, "data"), filepath.Join(dir, "aplay")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + args + "'\ncat > '" + data + "'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, args, data
}

func TestALSAWiredListsTheCardsThatPlay(t *testing.T) {
	bin, _, _ := fakeAplay(t)
	ds, err := (&ALSAWired{Aplay: bin, Root: asound}).Devices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ds) != 3 {
		t.Fatalf("devices %+v", ds)
	}
	for i, want := range []Device{
		// Closed: what it would run at is not known.
		{Name: "HDA Intel PCH: ALC3246 Analog", ID: "plughw:CARD=PCH,DEV=0", Index: 0},
		// Open, by whatever has it: the kernel says what it runs at, and how many bits its samples hold.
		{Name: "HDA Intel PCH: HDMI 0", ID: "plughw:CARD=PCH,DEV=3", Index: 1, Rate: 48000, Bits: 16},
		{Name: "USB Audio DAC", ID: "plughw:CARD=DAC,DEV=0", Index: 2, Rate: 44100, Bits: 32},
	} {
		if ds[i] != want {
			t.Errorf("device %d: %+v, want %+v", i, ds[i], want)
		}
	}
	// A device is chosen by its name or by its ALSA name, as on macOS by name or UID.
	if d, ok := PickDevice(ds, "usb audio dac"); !ok || d.Index != 2 {
		t.Fatalf("by name: %+v", d)
	}
	if d, ok := PickDevice(ds, "plughw:CARD=DAC,DEV=0"); !ok || d.Index != 2 {
		t.Fatalf("by ALSA name: %+v", d)
	}
}

func TestALSAWiredPlaysTheStreamAsItIsThroughAplay(t *testing.T) {
	bin, argsFile, dataFile := fakeAplay(t)
	aw := &ALSAWired{Aplay: bin, Root: asound}
	wc, err := aw.Open(Device{Name: "USB Audio DAC", ID: "plughw:CARD=DAC,DEV=0", Index: 2}, Format{Rate: 88200, Channels: 2, Bits: 24})
	if err != nil {
		t.Fatal(err)
	}
	want := pcm(9, 500)
	if _, err := wc.Write(want); err != nil {
		t.Fatal(err)
	}
	if err := wc.Close(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dataFile); !bytes.Equal(got, want) {
		t.Fatalf("the child got %d bytes", len(got))
	}
	args, _ := os.ReadFile(argsFile)
	// The stream's own format and rate, to the device itself, with a buffer the delay estimate knows.
	if want := "-q\n-D\nplughw:CARD=DAC,DEV=0\n-t\nraw\n-f\nS32_LE\n-c\n2\n-r\n88200\n--buffer-time=200000\n"; string(args) != want {
		t.Fatalf("aplay's arguments:\n%s\nwant:\n%s", args, want)
	}
	// A device that was not listed here names no ALSA device: refused, never a default device.
	if _, err := aw.Open(Device{Name: "DEQX USB", Index: 3}, cd); err == nil {
		t.Fatal("a device without an ALSA name was opened")
	}
}

func TestALSAWiredReportsWhyTheChildDied(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "aplay")
	os.WriteFile(bin, []byte("#!/bin/sh\necho 'aplay: main:831: audio open error: Device or resource busy' >&2\nexit 1\n"), 0o755)
	wc, err := (&ALSAWired{Aplay: bin, Root: asound}).Open(Device{ID: "plughw:CARD=DAC,DEV=0"}, cd)
	if err != nil {
		t.Fatal(err)
	}
	var werr error
	for i := 0; i < 200 && werr == nil; i++ {
		_, werr = wc.Write(pcm(0, 4410))
		time.Sleep(5 * time.Millisecond)
	}
	if werr == nil || !strings.Contains(werr.Error(), "Device or resource busy") {
		t.Fatalf("write error %v", werr)
	}
	_ = wc.Close()
}

func TestALSAWiredSaysWhatIsMissing(t *testing.T) {
	// No aplay: the devices could be listed, but none could be played to.
	aw := &ALSAWired{Root: asound, look: func(string) (string, error) { return "", os.ErrNotExist }}
	if _, err := aw.Devices(context.Background()); err == nil || !strings.Contains(err.Error(), "aplay") || !strings.Contains(err.Error(), "alsa-utils") {
		t.Fatalf("no aplay: %v", err)
	}
	if _, err := aw.Open(Device{ID: "plughw:CARD=DAC,DEV=0"}, cd); err == nil || !strings.Contains(err.Error(), "aplay") {
		t.Fatalf("open without aplay: %v", err)
	}
	// No ALSA (a container, a kernel without sound).
	bin, _, _ := fakeAplay(t)
	if _, err := (&ALSAWired{Aplay: bin, Root: filepath.Join(t.TempDir(), "asound")}).Devices(context.Background()); err == nil || !strings.Contains(err.Error(), "ALSA") {
		t.Fatalf("no ALSA: %v", err)
	}
}

// The gateway's wired backend is the system's; a system it is not built for says so in the output's state.
func TestSystemWiredIsTheSystemsBackend(t *testing.T) {
	if b, ok := SystemWired("darwin", "/x/ffmpeg").(*FFmpegWired); !ok || b.Bin != "/x/ffmpeg" {
		t.Fatalf("macOS: %T", SystemWired("darwin", "/x/ffmpeg"))
	}
	if _, ok := SystemWired("linux", "/x/ffmpeg").(*ALSAWired); !ok {
		t.Fatalf("Linux: %T", SystemWired("linux", "/x/ffmpeg"))
	}
	w := NewWired(SystemWired("windows", "/x/ffmpeg"))
	w.SetDevice("Speakers")
	st := w.State(context.Background())
	if st.Available || !strings.Contains(st.Error, "not built for windows") || st.Devices == nil {
		t.Fatalf("another system: %+v", st)
	}
	if err := w.Start(cd); err == nil || !strings.Contains(err.Error(), "not built for windows") {
		t.Fatalf("start on another system: %v", err)
	}
}

// On Linux what a device runs at is known only once it is open: the state learns it from the listing after the
// start, and says when ALSA is converting the rate, and how many bits reach the device.
func TestWiredLearnsTheRateOfADeviceOnceItPlays(t *testing.T) {
	fw := &fakeWired{devices: []Device{{Name: "USB Audio DAC", ID: "plughw:CARD=DAC,DEV=0"}}}
	w := NewWired(fw)
	w.SetDevice("USB Audio DAC")
	if err := w.Start(cd); err != nil {
		t.Fatal(err)
	}
	if st := w.State(context.Background()); st.Rate != 0 || st.Resampled || st.Bits != 0 {
		t.Fatalf("before the device says what it runs at: %+v", st)
	}
	listed := func(rate, bits int) WiredState {
		fw.mu.Lock()
		fw.devices[0].Rate, fw.devices[0].Bits = rate, bits
		fw.mu.Unlock()
		w.mu.Lock()
		w.refreshed = time.Time{}
		w.mu.Unlock()
		return w.State(context.Background())
	}
	if st := listed(44100, 32); st.Rate != 44100 || st.Resampled || st.Bits != 32 {
		t.Fatalf("at the track's rate: %+v", st)
	}
	if st := listed(48000, 16); st.Rate != 48000 || !st.Resampled || st.Bits != 16 {
		t.Fatalf("a device that cannot do the track's rate: %+v", st)
	}
	if d := w.Delay(); d < 100*time.Millisecond || d > 500*time.Millisecond {
		t.Fatalf("delay %v", d)
	}
	_ = w.Stop()
}

// The delay through aplay counts aplay's buffer, which the gateway sets.
func TestWiredDelayCountsTheBackendsOwnBuffer(t *testing.T) {
	bin, _, _ := fakeAplay(t)
	aw := &ALSAWired{Aplay: bin, Root: asound}
	w := NewWired(aw)
	w.SetDevice("USB Audio DAC")
	if err := w.Start(cd); err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	// The pipe (64 KiB of 8-byte frames at 44.1 kHz: 186 ms), aplay's 200 ms and the device's own 20.
	if d := w.Delay(); d < 400*time.Millisecond || d > 410*time.Millisecond {
		t.Fatalf("delay %v", d)
	}
}

// A wired path carries a track whole when the device runs at the track's rate and its samples hold the track's bits;
// what is not known is not claimed, except the sample size on macOS, which never says it.
func TestWiredCarriesATrackWholeOnlyWhenItCanTell(t *testing.T) {
	cd24 := Format{Rate: 44100, Channels: 2, Bits: 24}
	for _, c := range []struct {
		name string
		st   WiredState
		f    Format
		want bool
	}{
		{"the rate is not known", WiredState{}, cd, false},
		{"at the track's rate", WiredState{Rate: 44100}, cd, true},
		{"resampled", WiredState{Rate: 48000, Resampled: true}, cd, false},
		{"a device with the track's bits", WiredState{Rate: 44100, Bits: 24}, cd24, true},
		{"a device with more", WiredState{Rate: 44100, Bits: 32}, cd24, true},
		{"a device with fewer", WiredState{Rate: 44100, Bits: 16}, cd24, false},
	} {
		if got := c.st.Whole(c.f); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// liveWired is a backend whose listing says what a device is doing now (ALSA), not what it is set to (CoreAudio).
type liveWired struct{ *fakeWired }

func (liveWired) LiveRates() bool { return true }

// On ALSA the rate a device is listed with before it is opened is whatever another program was running it at, and
// says nothing of what it will do for this stream: it is not kept as the output's rate.
func TestWiredDoesNotKeepARateFromBeforeItOpenedTheDevice(t *testing.T) {
	fw := &fakeWired{devices: []Device{{Name: "USB Audio DAC", ID: "plughw:CARD=DAC,DEV=0", Rate: 48000, Bits: 16}}}
	w := NewWired(liveWired{fw})
	w.SetDevice("USB Audio DAC")
	if err := w.Start(cd); err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	// The device now runs the track as it is.
	fw.mu.Lock()
	fw.devices[0].Rate, fw.devices[0].Bits = 44100, 32
	fw.mu.Unlock()
	// Asked at once, with no waiting for the listing kept from the start to grow old.
	if st := w.State(context.Background()); st.Rate != 44100 || st.Resampled || st.Bits != 32 {
		t.Fatalf("after the start: %+v", st)
	}
}

// The player opens the device a moment after it is started: until the kernel says what the device runs at, the state
// asks again each time instead of keeping "unknown" for as long as a listing is kept.
func TestWiredAsksAgainWhileTheRateIsNotKnown(t *testing.T) {
	fw := &fakeWired{devices: []Device{{Name: "USB Audio DAC", ID: "plughw:CARD=DAC,DEV=0"}}}
	w := NewWired(liveWired{fw})
	w.SetDevice("USB Audio DAC")
	if err := w.Start(cd); err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	if st := w.State(context.Background()); st.Rate != 0 || st.Resampled {
		t.Fatalf("before the device is open: %+v", st)
	}
	fw.mu.Lock()
	fw.devices[0].Rate, fw.devices[0].Bits = 48000, 24
	fw.mu.Unlock()
	if st := w.State(context.Background()); st.Rate != 48000 || !st.Resampled || st.Bits != 24 {
		t.Fatalf("once it is: %+v", st)
	}
}

// A backend whose listing gives the rate a device is set to (macOS) keeps the one from the start, as it always has.
func TestWiredKeepsANominalRateFromTheStart(t *testing.T) {
	fw := &fakeWired{devices: []Device{{Name: "USB Audio DAC", ID: "uid", Rate: 48000}}}
	w := NewWired(fw)
	w.SetDevice("USB Audio DAC")
	if err := w.Start(cd); err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	fw.mu.Lock()
	fw.devices[0].Rate = 44100
	fw.mu.Unlock()
	w.mu.Lock()
	w.refreshed = time.Time{}
	w.mu.Unlock()
	if st := w.State(context.Background()); st.Rate != 48000 || !st.Resampled {
		t.Fatalf("%+v", st)
	}
}

func TestTheALSABackendsRatesAreLive(t *testing.T) {
	if l, ok := SystemWired("linux", "").(interface{ LiveRates() bool }); !ok || !l.LiveRates() {
		t.Fatal("the ALSA backend does not say its listed rates are live")
	}
	if _, ok := SystemWired("darwin", "").(interface{ LiveRates() bool }); ok {
		t.Fatal("the macOS backend's rates are nominal")
	}
}
