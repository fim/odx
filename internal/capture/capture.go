// Package capture records from a microphone attached to the computer the gateway runs on (the UMIK-1), through
// ffmpeg: list the devices, pick one by a piece of its name, and read its samples as a stream or a fixed-length
// recording. Behind the Source interface, so the gateway's tests use Fake instead of a microphone.
//
// How ffmpeg reaches a microphone is the system's: avfoundation on macOS (avfoundation.go), ALSA on Linux (alsa.go).
// Neither file is built for its system alone, so each is tested wherever the tests run.
//
// macOS grants microphone access per process. ffmpeg is a child of the gateway, so the permission that counts is
// the one macOS attributes to the gateway (the "responsible" process): for the launchd agent, the odx binary; run
// from a terminal, the terminal app. A process without it gets silence or an error from avfoundation, which is
// reported as ErrSilent or ErrPermission with what to do (docs/GUIDE.md, "Troubleshooting").
package capture

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fim/odx/internal/media"
)

var (
	// ErrNoFFmpeg: there is no ffmpeg to capture with.
	ErrNoFFmpeg = errors.New("ffmpeg is not installed (" + media.InstallFFmpeg(runtime.GOOS) + "), or not where the gateway looks (--ffmpeg)")
	// ErrNoDevice: no input device matches the name asked for (the microphone is not plugged in).
	ErrNoDevice = errors.New("no such input device")
	// ErrPermission: the system refused the device. On macOS that is what avfoundation says for a process without
	// microphone permission (or a device another app holds exclusively); on Linux, ALSA's "busy" (another program
	// records from it) and "permission denied" (the gateway's user may not use sound devices).
	ErrPermission = errors.New("the microphone could not be opened")
	// ErrSilent: the device delivers exact digital zeros, which a real microphone never does: macOS hands a process
	// without microphone permission silence instead of an error, and a muted capture switch does it anywhere.
	ErrSilent = errors.New("the microphone delivers digital silence")
	// ErrUnsupported: recording a microphone attached to the gateway's computer is not built for this system.
	ErrUnsupported = errors.New("recording from a microphone on the gateway's computer is not built for this system")
)

// permissionHelp says what to do about ErrSilent and ErrPermission on macOS.
const permissionHelp = "macOS gives microphone access per app: grant it in System Settings › Privacy & Security › Microphone " +
	"to the process running the gateway (Terminal when run by hand; for the launchd agent see docs/GUIDE.md, " +
	"\"Troubleshooting\"), and check the input's volume in Audio MIDI Setup is not at zero"

// What to do about ErrPermission and ErrSilent on Linux, where there is no permission to grant per program.
const (
	alsaOpenHelp = "on Linux the gateway records from the ALSA device itself, which one program at a time can open: " +
		"stop another program that is recording from the microphone (PipeWire and PulseAudio let go of one nothing " +
		"records from), and make sure the user the gateway runs as may use sound devices (on many systems: add it to " +
		"the audio group; a service takes that up only when the user's service manager starts again, so reboot, or " +
		"sudo systemctl restart user@$(id -u).service and then systemctl --user restart odx)"
	alsaSilenceHelp = "on Linux that is usually the microphone's capture switch or level: unmute it and raise it " +
		"(alsamixer: F6 chooses the card, F4 shows capture), and check that the channel recorded is one the microphone has"
)

// silenceHelp says what to do about ErrSilent on the system goos.
func silenceHelp(goos string) string {
	switch goos {
	case "darwin":
		return permissionHelp
	case "linux":
		return alsaSilenceHelp
	}
	return "check that the input is not muted and its level is not at zero"
}

// FindFFmpeg is media.FindFFmpeg, mapped to this package's error.
func FindFFmpeg(explicit string) (string, error) {
	p, err := media.FindFFmpeg(explicit)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrNoFFmpeg, err)
	}
	return p, nil
}

// Device is an audio input as the system lists it.
type Device struct {
	// Index is the device's place in the list now: on macOS, what avfoundation records from.
	Index int    `json:"index"`
	Name  string `json:"name"`
	// Input is the device's name to ffmpeg where the index is not it: on Linux, the ALSA device
	// ("plughw:CARD=U18dB,DEV=0").
	Input string `json:"-"`
}

// Spec says what to record.
type Spec struct {
	// Device is a piece of the device's name, any case; "" is "umik".
	Device string `json:"device,omitempty"`
	// Rate is the sample rate; 0 is 48000. ffmpeg resamples if the device runs at another rate.
	Rate int `json:"rate,omitempty"`
	// Channel is the device's channel to keep, from 0; -1 mixes them all to mono.
	Channel int `json:"channel,omitempty"`
	// Bits is the sample format between ffmpeg and the gateway: 24 (signed integer, the UMIK-1's own) or 32
	// (float, for a device with more resolution); 0 is 24.
	Bits int `json:"bits,omitempty"`
	// Known is the device, when the caller has just listed and picked it: Open records from it without listing
	// again (an ffmpeg run of its own).
	Known *Device `json:"-"`
}

// DefaultDevice is the name piece Spec.Device defaults to.
const DefaultDevice = "umik"

// Check fills in the defaults and refuses what cannot be recorded.
func (s *Spec) Check() error {
	if s.Device == "" {
		s.Device = DefaultDevice
	}
	if s.Rate == 0 {
		s.Rate = 48000
	}
	if s.Bits == 0 {
		s.Bits = 24
	}
	switch {
	case s.Rate != 44100 && s.Rate != 48000 && s.Rate != 96000:
		return fmt.Errorf("capture: rate %d is not 44100, 48000 or 96000", s.Rate)
	case s.Bits != 24 && s.Bits != 32:
		return fmt.Errorf("capture: %d bits: want 24 or 32", s.Bits)
	case s.Channel < -1 || s.Channel > 7:
		return fmt.Errorf("capture: channel %d: want 0-7, or -1 to mix to mono", s.Channel)
	}
	return nil
}

// Source is something to record from.
type Source interface {
	// Devices lists the audio inputs.
	Devices(ctx context.Context) ([]Device, error)
	// Open starts recording; read the stream until done and close it. ctx bounds the opening only.
	Open(ctx context.Context, spec Spec) (Stream, error)
}

// Stream is a recording in progress.
type Stream interface {
	// Read fills p with the next samples (mono, full scale ±1) and returns how many, blocking until some arrive.
	// After Close it returns io.EOF.
	Read(p []float64) (int, error)
	Rate() int
	Device() Device
	Close() error
}

// Recording is a fixed-length recording.
type Recording struct {
	Samples []float64
	Rate    int
	Device  Device
}

// PeakDBFS is the loudest sample in dBFS.
func (r *Recording) PeakDBFS() float64 {
	var m float64
	for _, v := range r.Samples {
		m = math.Max(m, math.Abs(v))
	}
	return 20 * math.Log10(math.Max(m, 1e-12))
}

// RMSDBFS is the recording's RMS level in dBFS.
func (r *Recording) RMSDBFS() float64 {
	var s float64
	for _, v := range r.Samples {
		s += v * v
	}
	return 10 * math.Log10(math.Max(s/math.Max(1, float64(len(r.Samples))), 1e-24))
}

// CheckSilence refuses samples that are all exact zeros (ErrSilent), with what to do about it on this system.
func CheckSilence(x []float64) error {
	for _, v := range x {
		if v != 0 {
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrSilent, silenceHelp(runtime.GOOS))
}

// Record records seconds from src. A recording of nothing but zeros is refused (ErrSilent).
func Record(ctx context.Context, src Source, spec Spec, seconds float64) (*Recording, error) {
	if err := spec.Check(); err != nil {
		return nil, err
	}
	s, err := src.Open(ctx, spec)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	n := int(math.Round(seconds * float64(s.Rate())))
	rec := &Recording{Samples: make([]float64, n), Rate: s.Rate(), Device: s.Device()}
	stop := context.AfterFunc(ctx, func() { s.Close() })
	defer stop()
	for got := 0; got < n; {
		k, err := s.Read(rec.Samples[got:])
		got += k
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("capture: the recording ended after %d of %d samples", got, n)
			}
			return nil, err
		}
	}
	if err := CheckSilence(rec.Samples); err != nil {
		return nil, err
	}
	return rec, nil
}

// Pick finds the one device whose name contains name (any case).
func Pick(ds []Device, name string) (Device, error) {
	var hits []Device
	for _, d := range ds {
		if strings.Contains(strings.ToLower(d.Name), strings.ToLower(name)) {
			hits = append(hits, d)
		}
	}
	names := make([]string, len(ds))
	for i, d := range ds {
		names[i] = fmt.Sprintf("%q", d.Name)
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return Device{}, fmt.Errorf("%w matches %q (is it plugged in?); inputs: %s", ErrNoDevice, name, strings.Join(names, ", "))
	}
	return Device{}, fmt.Errorf("capture: %q fits %d inputs (%s); give more of the name", name, len(hits), strings.Join(names, ", "))
}

// FFmpeg records through ffmpeg, from the audio inputs of the system it runs on.
type FFmpeg struct {
	Bin string // ffmpeg's path; empty means there is none
	// OS is the system whose inputs these are, as runtime.GOOS names it; empty is the one this runs on. The tests
	// name the other one.
	OS string
	// ALSARoot is where Linux lists its sound cards; empty is /proc/asound.
	ALSARoot string
}

// system is how ffmpeg reaches the microphones of one operating system.
type system interface {
	// devices lists the audio inputs.
	devices(ctx context.Context, f *FFmpeg) ([]Device, error)
	// input is ffmpeg's arguments that make d its input, for a recording to spec.
	input(f *FFmpeg, d Device, spec Spec) ([]string, error)
	// refused reports whether what ffmpeg said means the system would not let it open the device, and what to do.
	refused(stderr string) (help string, is bool)
}

// system is the one f records on.
func (f *FFmpeg) system() (system, error) {
	goos := f.OS
	if goos == "" {
		goos = runtime.GOOS
	}
	switch goos {
	case "darwin":
		return avfoundation{}, nil
	case "linux":
		return alsaInput{}, nil
	}
	return nil, fmt.Errorf("%w (%s; it is for macOS and Linux). A microphone on the device showing the page can be used instead", ErrUnsupported, goos)
}

// Devices lists the audio inputs.
func (f *FFmpeg) Devices(ctx context.Context) ([]Device, error) {
	sys, err := f.system()
	if err != nil {
		return nil, err
	}
	if f.Bin == "" {
		return nil, ErrNoFFmpeg
	}
	return sys.devices(ctx, f)
}

// Open starts ffmpeg recording the device spec names.
func (f *FFmpeg) Open(ctx context.Context, spec Spec) (Stream, error) {
	if err := spec.Check(); err != nil {
		return nil, err
	}
	sys, err := f.system()
	if err != nil {
		return nil, err
	}
	if f.Bin == "" {
		return nil, ErrNoFFmpeg
	}
	var d Device
	if spec.Known != nil {
		d = *spec.Known
	} else {
		ds, err := f.Devices(ctx)
		if err != nil {
			return nil, err
		}
		if d, err = Pick(ds, spec.Device); err != nil {
			return nil, err
		}
	}
	format := "s24le"
	if spec.Bits == 32 {
		format = "f32le"
	}
	in, err := sys.input(f, d, spec)
	if err != nil {
		return nil, err
	}
	args := append([]string{"-hide_banner", "-nostdin", "-loglevel", "error"}, in...)
	if spec.Channel >= 0 {
		args = append(args, "-af", fmt.Sprintf("pan=mono|c0=c%d", spec.Channel))
	}
	args = append(args, "-ac", "1", "-ar", strconv.Itoa(spec.Rate), "-f", format, "pipe:1")
	cmd := exec.Command(f.Bin, args...)
	// After Close kills ffmpeg, Wait gives up on its pipes after this long, even if something it started still holds
	// them.
	cmd.WaitDelay = 2 * time.Second
	s := &ffStream{cmd: cmd, rate: spec.Rate, bits: spec.Bits, dev: d, sys: sys}
	cmd.Stderr = &s.stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoFFmpeg, err)
	}
	s.out = bufio.NewReaderSize(out, 1<<16)
	s.pipe = out
	s.slot = make(chan struct{}, 1)
	return s, nil
}

type ffStream struct {
	cmd    *exec.Cmd
	out    *bufio.Reader
	stderr lockedBuffer
	rate   int
	bits   int
	dev    Device
	sys    system

	once   sync.Once
	closed atomic.Bool // Close was called: the end of the output is the end of the stream, not a failure
	buf    []byte
	pipe   io.Closer     // ffmpeg's stdout, closed by force if a read outlives the kill
	slot   chan struct{} // held by a Read while it is in the pipe; Close takes it before it waits for ffmpeg
}

// lockedBuffer is a bytes.Buffer the exec package's copier and Read may both touch.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (s *ffStream) Rate() int      { return s.rate }
func (s *ffStream) Device() Device { return s.dev }

func (s *ffStream) Read(p []float64) (int, error) {
	s.slot <- struct{}{}
	defer func() { <-s.slot }()
	if s.closed.Load() {
		return 0, io.EOF
	}
	bps := s.bits / 8
	if cap(s.buf) < len(p)*bps {
		s.buf = make([]byte, len(p)*bps)
	}
	b := s.buf[:len(p)*bps]
	// At least one whole sample, then whatever else is already buffered, rounded down to whole samples: the bytes
	// of a sample split across pipe reads are read whole before decoding.
	n, err := io.ReadAtLeast(s.out, b, bps)
	if r := n % bps; r != 0 && err == nil {
		var k int
		k, err = io.ReadFull(s.out, b[n:n+bps-r])
		n += k
	}
	n -= n % bps
	for i := 0; i < n/bps; i++ {
		p[i] = DecodeSample(b[i*bps:], s.bits)
	}
	if err != nil {
		if s.closed.Load() {
			return n / bps, io.EOF
		}
		return n / bps, s.failure(err)
	}
	return n / bps, nil
}

// failure explains why ffmpeg's output ended.
func (s *ffStream) failure(err error) error {
	werr := s.wait()
	msg := strings.TrimSpace(s.stderr.String())
	help, refused := s.sys.refused(msg)
	switch {
	case refused:
		return fmt.Errorf("%w (%s): %s", ErrPermission, msg, help)
	case msg != "":
		return fmt.Errorf("capture: ffmpeg: %s", msg)
	case werr != nil:
		return fmt.Errorf("capture: ffmpeg: %v", werr)
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.EOF
	}
	return err
}

func (s *ffStream) wait() error {
	var err error
	s.once.Do(func() { err = s.cmd.Wait() })
	return err
}

// Close stops ffmpeg, lets a Read in progress finish (it returns what it got and io.EOF), and only then waits for
// the process: os/exec forbids Wait while the pipe is still being read. A read the kill does not end (something
// ffmpeg started still holds the pipe) is ended by closing the pipe after a moment.
func (s *ffStream) Close() error {
	if s.closed.Swap(true) {
		return nil
	}
	if s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	select {
	case s.slot <- struct{}{}:
	case <-time.After(2 * time.Second):
		_ = s.pipe.Close()
		s.slot <- struct{}{}
	}
	<-s.slot
	_ = s.wait()
	return nil
}

// DecodeSample reads one little-endian sample: 24-bit signed integer or 32-bit float.
func DecodeSample(b []byte, bits int) float64 {
	if bits == 32 {
		return float64(math.Float32frombits(binary.LittleEndian.Uint32(b)))
	}
	n := int32(uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16)
	if n&0x800000 != 0 {
		n -= 1 << 24
	}
	return float64(n) / 8388608
}

// Fake is a Source for tests: one device whose samples come from Fill, delivered in real time (a microphone cannot
// run ahead of the clock, and the gateway's timing depends on it).
type Fake struct {
	Name string // the device's name; "" is "Umik-1  Gain: 18dB"
	// Fill writes the samples from index at into p; the stream opened at start (sample 0 is that instant).
	Fill func(start time.Time, at int64, p []float64)
	// Missing makes the device absent (ErrNoDevice), as an unplugged microphone.
	Missing bool
	// Rate overrides the spec's rate, as a device that ignores it.
	Rate int
	// Clock is the time the samples are delivered in; nil is the wall clock. A test that paces the music it plays
	// sets it to that music's clock, so the microphone hears no more than has played.
	Clock func() time.Time

	mu     sync.Mutex
	opened int
}

func (f *Fake) now() time.Time {
	if f.Clock != nil {
		return f.Clock()
	}
	return time.Now()
}

// Opened counts the streams opened.
func (f *Fake) Opened() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opened
}

func (f *Fake) name() string {
	if f.Name == "" {
		return "Umik-1  Gain: 18dB"
	}
	return f.Name
}

// Devices lists the one device, unless Missing.
func (f *Fake) Devices(context.Context) ([]Device, error) {
	if f.Missing {
		return []Device{}, nil
	}
	return []Device{{Index: 0, Name: f.name()}}, nil
}

// Open starts a stream.
func (f *Fake) Open(ctx context.Context, spec Spec) (Stream, error) {
	if err := spec.Check(); err != nil {
		return nil, err
	}
	ds, _ := f.Devices(ctx)
	d, err := Pick(ds, spec.Device)
	if err != nil {
		return nil, err
	}
	rate := spec.Rate
	if f.Rate != 0 {
		rate = f.Rate
	}
	f.mu.Lock()
	f.opened++
	f.mu.Unlock()
	return &fakeStream{f: f, rate: rate, dev: d, start: f.now(), done: make(chan struct{})}, nil
}

type fakeStream struct {
	f     *Fake
	rate  int
	dev   Device
	start time.Time
	at    int64
	done  chan struct{}
	once  sync.Once
}

func (s *fakeStream) Rate() int      { return s.rate }
func (s *fakeStream) Device() Device { return s.dev }

func (s *fakeStream) Read(p []float64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	want := int64(len(p))
	if m := int64(s.rate / 50); want > m { // at most 20 ms per read, as a sound card's buffers
		want = m
	}
	for {
		avail := int64(s.f.now().Sub(s.start).Seconds()*float64(s.rate)) - s.at
		if avail >= want {
			break
		}
		wait := time.Duration(float64(want-avail) / float64(s.rate) * float64(time.Second))
		if s.f.Clock != nil {
			wait = min(wait, 5*time.Millisecond) // a test's clock may stop and go: look again soon
		}
		select {
		case <-s.done:
			return 0, io.EOF
		case <-time.After(wait):
		}
	}
	q := p[:want]
	if s.f.Fill != nil {
		s.f.Fill(s.start, s.at, q)
	} else {
		clear(q)
	}
	s.at += want
	return int(want), nil
}

func (s *fakeStream) Close() error {
	s.once.Do(func() { close(s.done) })
	return nil
}
