package streamer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const listing = `[AudioToolbox @ 0x60000381c000] CoreAudio devices:
[AudioToolbox @ 0x60000381c000] [0]                   USB Audio Device, AppleUSBAudioEngine:KTMicro:USB Audio Device:2020-02-20-0000-0000-0000:1
[AudioToolbox @ 0x60000381c000] [1]                   USB Audio Device, AppleUSBAudioEngine:KTMicro:USB Audio Device:2020-02-20-0000-0000-0000:2
[AudioToolbox @ 0x60000381c000] [2]              Mac mini Speakers, BuiltInSpeakerDevice
[AudioToolbox @ 0x60000381c000] [3]              DEQX, Pre 8 (USB), AppleUSBAudioEngine:DEQX:Pre8:1
[audiotoolbox @ 0x141804e50] Error: AudioObjecTGetPropertyData UID (560947818)
`

const profiler = `{"SPAudioDataType":[{"_items":[
 {"_name":"USB Audio Device","coreaudio_device_input":1,"coreaudio_device_srate":48000},
 {"_name":"USB Audio Device","coreaudio_device_output":2,"coreaudio_device_srate":96000},
 {"_name":"Mac mini Speakers","coreaudio_device_output":2,"coreaudio_device_srate":48000},
 {"_name":"DEQX, Pre 8 (USB)","coreaudio_device_output":2,"coreaudio_device_srate":44100}
],"_name":"coreaudio_device"}]}`

func TestOutputDevicesAreParsedAndNamedApart(t *testing.T) {
	ds := ParseOutputDevices(listing)
	if len(ds) != 4 {
		t.Fatalf("%d devices: %+v", len(ds), ds)
	}
	if ds[0].Name != "USB Audio Device" || ds[1].Name != "USB Audio Device (2)" || ds[1].Index != 1 || !strings.HasSuffix(ds[1].ID, ":2") {
		t.Fatalf("twins: %+v %+v", ds[0], ds[1])
	}
	if ds[2].Name != "Mac mini Speakers" || ds[2].ID != "BuiltInSpeakerDevice" {
		t.Fatalf("speakers: %+v", ds[2])
	}
	if ds[3].Name != "DEQX, Pre 8 (USB)" || ds[3].ID != "AppleUSBAudioEngine:DEQX:Pre8:1" {
		t.Fatalf("a name with a comma: %+v", ds[3])
	}
	// The system's own report says which can play at all, and at what rate each runs now.
	ds = annotateDevices(ds, []byte(profiler))
	if len(ds) != 3 || ds[0].Name != "USB Audio Device (2)" || ds[0].Rate != 96000 || ds[2].Rate != 44100 {
		t.Fatalf("with the system's report: %+v", ds)
	}
	// A report that does not line up with the list changes nothing: no guessing which twin is which.
	if got := annotateDevices(ParseOutputDevices(listing), []byte(`{"SPAudioDataType":[{"_items":[{"_name":"USB Audio Device","coreaudio_device_output":2}]}]}`)); len(got) != 4 || got[0].Rate != 0 {
		t.Fatalf("mismatched report: %+v", got)
	}
}

// fakeWired is a WiredBackend with devices that take what is written to them.
type fakeWired struct {
	mu      sync.Mutex
	devices []Device
	err     error
	opened  []string // "name@rate"
	bufs    []*closeBuffer
}

type closeBuffer struct {
	mu     sync.Mutex
	b      bytes.Buffer
	closed bool
}

func (c *closeBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, io.ErrClosedPipe
	}
	return c.b.Write(p)
}

func (c *closeBuffer) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}

func (f *fakeWired) Devices(context.Context) ([]Device, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Device(nil), f.devices...), f.err
}

func (f *fakeWired) Open(d Device, fm Format) (io.WriteCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opened = append(f.opened, d.Name+"@"+strconv.Itoa(fm.Rate))
	b := &closeBuffer{}
	f.bufs = append(f.bufs, b)
	return b, nil
}

func TestWiredIsUnavailableUntilADeviceIsChosen(t *testing.T) {
	fw := &fakeWired{devices: []Device{{Name: "Mac mini Speakers", ID: "BuiltInSpeakerDevice", Index: 0, Rate: 48000}, {Name: "DEQX USB", ID: "uid-deqx", Index: 1, Rate: 44100}}}
	w := NewWired(fw)
	st := w.State(context.Background())
	if st.Available || st.Device != "" || len(st.Devices) != 2 || !strings.Contains(st.Error, "no output device") {
		t.Fatalf("nothing chosen: %+v", st)
	}
	if err := w.Start(cd); err == nil {
		t.Fatal("started with no device chosen: the hub must never fall back to a default device")
	}
	if len(fw.opened) != 0 {
		t.Fatalf("opened %v", fw.opened)
	}
	w.SetDevice("deqx usb") // by name, any case
	if st := w.State(context.Background()); !st.Available || st.Device != "DEQX USB" || st.Error != "" {
		t.Fatalf("chosen: %+v", st)
	}
	if err := w.Start(cd); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(pcm(0, 10)); err != nil {
		t.Fatal(err)
	}
	if fw.opened[0] != "DEQX USB@44100" || fw.bufs[0].b.Len() != 80 {
		t.Fatalf("opened %v, %d bytes", fw.opened, fw.bufs[0].b.Len())
	}
	if st := w.State(context.Background()); st.Resampled || st.Rate != 44100 {
		t.Fatalf("at the device's own rate: %+v", st)
	}
	if d := w.Delay(); d < 100*time.Millisecond || d > 500*time.Millisecond {
		t.Fatalf("delay %v", d)
	}
	if err := w.Stop(); err != nil {
		t.Fatal(err)
	}
	if !fw.bufs[0].closed {
		t.Fatal("stop left the device open")
	}
	if _, err := w.Write(pcm(0, 1)); err == nil {
		t.Fatal("write after stop")
	}
	_ = w.Stop() // twice is fine
	// The device runs at 44.1 kHz; a 96 kHz track is resampled by CoreAudio, and the state says so.
	if err := w.Start(Format{Rate: 96000, Channels: 2, Bits: 24}); err != nil {
		t.Fatal(err)
	}
	if st := w.State(context.Background()); !st.Resampled {
		t.Fatalf("96 kHz into a 44.1 kHz device: %+v", st)
	}
	_ = w.Stop()
	w.SetDevice("uid-deqx") // by id
	if st := w.State(context.Background()); st.Device != "DEQX USB" {
		t.Fatalf("by id: %+v", st)
	}
}

func TestWiredSaysWhenItsDeviceIsGone(t *testing.T) {
	fw := &fakeWired{devices: []Device{{Name: "Mac mini Speakers", ID: "x", Index: 0}}}
	w := NewWired(fw)
	w.SetDevice("DEQX USB")
	st := w.State(context.Background())
	if st.Available || st.Device != "DEQX USB" || !strings.Contains(st.Error, "not connected") {
		t.Fatalf("%+v", st)
	}
	if err := w.Start(cd); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("start: %v", err)
	}
	fw.mu.Lock()
	fw.err = errors.New("boom")
	fw.mu.Unlock()
	w.refreshed = time.Time{}
	if st := w.State(context.Background()); st.Available || !strings.Contains(st.Error, "boom") {
		t.Fatalf("listing failed: %+v", st)
	}
}

func TestFFmpegWiredPlaysToTheDeviceByIndexWithoutResamplingItself(t *testing.T) {
	dir := t.TempDir()
	argsFile, dataFile := filepath.Join(dir, "args"), filepath.Join(dir, "data")
	bin := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\ncat > '" + dataFile + "'\n"
	os.WriteFile(bin, []byte(script), 0o755)
	fw := &FFmpegWired{Bin: bin}
	wc, err := fw.Open(Device{Name: "DEQX USB", Index: 3}, Format{Rate: 88200, Channels: 2, Bits: 24})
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
	got, _ := os.ReadFile(dataFile)
	if !bytes.Equal(got, want) {
		t.Fatalf("the child got %d bytes", len(got))
	}
	args, _ := os.ReadFile(argsFile)
	s := string(args)
	for _, wantArg := range []string{"-f\ns32le\n", "-ar\n88200\n", "-ac\n2\n", "-i\npipe:0\n", "-c:a\npcm_s32le\n", "-f\naudiotoolbox\n", "-audio_device_index\n3\n"} {
		if !strings.Contains(s, wantArg) {
			t.Errorf("ffmpeg args lack %q:\n%s", wantArg, s)
		}
	}
	if strings.Count(s, "-ar\n") != 1 || strings.Contains(s, "-af") {
		t.Errorf("the output asks ffmpeg to convert:\n%s", s)
	}
	if _, err := (&FFmpegWired{}).Devices(context.Background()); !errors.Is(err, ErrNoFFmpeg) {
		t.Fatalf("no ffmpeg: %v", err)
	}
}

func TestFFmpegWiredReportsWhyTheChildDied(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "ffmpeg")
	os.WriteFile(bin, []byte("#!/bin/sh\necho 'Error opening output device' >&2\nexit 1\n"), 0o755)
	wc, err := (&FFmpegWired{Bin: bin}).Open(Device{Index: 0}, cd)
	if err != nil {
		t.Fatal(err)
	}
	var werr error
	for i := 0; i < 200 && werr == nil; i++ {
		_, werr = wc.Write(pcm(0, 4410))
		time.Sleep(5 * time.Millisecond)
	}
	if werr == nil || !strings.Contains(werr.Error(), "Error opening output device") {
		t.Fatalf("write error %v", werr)
	}
	_ = wc.Close()
}
