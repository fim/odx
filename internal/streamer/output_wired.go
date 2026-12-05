package streamer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Device is an audio output device of the computer the gateway runs on: a CoreAudio device on macOS, an ALSA one on
// Linux.
type Device struct {
	// Name as the system shows it; when two devices share one, the later ones get " (2)", " (3)" so each can be
	// chosen.
	Name string `json:"name"`
	// ID stays across restarts and re-plugging: CoreAudio's UID, or the device's ALSA name
	// ("plughw:CARD=DAC,DEV=0").
	ID string `json:"id"`
	// Index is the device's place in the list now (it changes as devices come and go).
	Index int `json:"-"`
	// Rate is the rate the device runs at now, 0 when unknown: on macOS its nominal sample rate; on Linux what the
	// kernel says while something has it open, and unknown otherwise.
	Rate int `json:"-"`
	// Bits is how many bits the device's samples hold now, 0 when unknown (always on macOS).
	Bits int `json:"-"`
}

// WiredBackend plays PCM to an output device of this computer: ffmpeg (macOS) or aplay (Linux) in the gateway, a
// fake in tests.
type WiredBackend interface {
	// Devices lists the output devices now.
	Devices(ctx context.Context) ([]Device, error)
	// Open starts playing s32le stereo at f.Rate to d. Writes block at the device's pace; Close lets what was
	// written play out and ends.
	Open(d Device, f Format) (io.WriteCloser, error)
}

// WiredState is the wired output as the API gives it.
type WiredState struct {
	Available bool     `json:"available"`
	Devices   []Device `json:"devices"`
	Device    string   `json:"device"`
	Error     string   `json:"error"`
	// Rate is the rate the chosen device runs at now (0: unknown). Resampled: the track playing is at another
	// rate, so the system converts it (see docs/STREAMER.md: on macOS ffmpeg's audiotoolbox output never changes a
	// device's rate; on Linux ALSA converts for a device that cannot do the track's).
	Rate      int   `json:"rate"`
	Resampled bool  `json:"resampled"`
	DelayMs   int64 `json:"delayMs"`
	// Bits is how many bits the chosen device's samples hold now, where the system says (Linux, while it plays): a
	// track with more loses the rest on the way. Left out when unknown.
	Bits int `json:"bits,omitempty"`
}

// Whole reports whether a track in format f reaches the device as its own samples, as far as this state can tell: the
// device runs at the track's rate (unknown is no), and its samples hold the track's bits (where the system does not
// say how many, as macOS never does, that part is taken on trust as it always was).
func (s WiredState) Whole(f Format) bool {
	return s.Rate != 0 && !s.Resampled && (s.Bits == 0 || f.Bits <= s.Bits)
}

// Wired is the wired Output: an audio device of this computer, chosen by name. It never picks a device itself: until
// one is chosen (and while the chosen one is not connected) it is unavailable and Start fails.
type Wired struct {
	backend WiredBackend

	mu        sync.Mutex
	device    string // the chosen device: a name or an id; "" none
	devices   []Device
	listErr   error
	refreshed time.Time
	w         io.WriteCloser
	f         Format
	devRate   int // the device's rate when the output started, where the listing gave the one it is set to; else 0
}

// liveRates reports whether b lists a device with what it is doing now, for whoever has it open (ALSA, which says so
// with a LiveRates method), not with the rate it is set to (CoreAudio's nominal rate). A live rate from before the
// output opened the device is another program's, and one from after it is the output's own, as soon as the kernel
// has it.
func liveRates(b WiredBackend) bool {
	l, ok := b.(interface{ LiveRates() bool })
	return ok && l.LiveRates()
}

// deviceListAge is how long a device listing is reused for the state (Start always lists afresh).
const deviceListAge = 5 * time.Second

func NewWired(b WiredBackend) *Wired { return &Wired{backend: b} }

// SetDevice chooses the device by name or id ("" for none). It takes effect at the next Start.
func (w *Wired) SetDevice(nameOrID string) {
	w.mu.Lock()
	w.device = strings.TrimSpace(nameOrID)
	w.mu.Unlock()
}

// Chosen is the device chosen, as it was given.
func (w *Wired) Chosen() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.device
}

// list is the device list, read afresh when fresh is asked for or the last one is old.
func (w *Wired) list(ctx context.Context, fresh bool) ([]Device, error) {
	w.mu.Lock()
	if !fresh && time.Since(w.refreshed) < deviceListAge {
		ds, err := w.devices, w.listErr
		w.mu.Unlock()
		return ds, err
	}
	w.mu.Unlock()
	ds, err := w.backend.Devices(ctx)
	w.mu.Lock()
	w.devices, w.listErr, w.refreshed = ds, err, time.Now()
	w.mu.Unlock()
	return ds, err
}

// PickDevice finds the device named (by name or id, any case) in ds.
func PickDevice(ds []Device, nameOrID string) (Device, bool) {
	for _, d := range ds {
		if strings.EqualFold(d.Name, nameOrID) || d.ID == nameOrID {
			return d, true
		}
	}
	return Device{}, false
}

// Find lists the devices and finds the one named, for a caller checking a choice before it is kept.
func (w *Wired) Find(ctx context.Context, nameOrID string) (Device, error) {
	ds, err := w.list(ctx, true)
	if err != nil {
		return Device{}, err
	}
	d, ok := PickDevice(ds, nameOrID)
	if !ok {
		return Device{}, fmt.Errorf("the output device %q is not connected", nameOrID)
	}
	return d, nil
}

// State reports the devices, the chosen one and whether it can play.
func (w *Wired) State(ctx context.Context) WiredState {
	ds, err := w.list(ctx, false)
	w.mu.Lock()
	chosen, playing, f, devRate := w.device, w.w != nil, w.f, w.devRate
	w.mu.Unlock()
	if playing && err == nil && liveRates(w.backend) {
		// The player opens the device a moment after it starts: until the kernel says what the device runs at, a
		// listing that does not know is not kept.
		if d, ok := PickDevice(ds, chosen); ok && d.Rate == 0 {
			ds, err = w.list(ctx, true)
		}
	}
	st := WiredState{Devices: ds, Device: chosen}
	if st.Devices == nil {
		st.Devices = []Device{}
	}
	switch {
	case err != nil:
		st.Error = err.Error()
	case chosen == "":
		st.Error = "no output device is chosen"
	default:
		d, ok := PickDevice(ds, chosen)
		if !ok {
			st.Error = fmt.Sprintf("the output device %q is not connected", chosen)
			break
		}
		st.Available, st.Device, st.Rate, st.Bits = true, d.Name, d.Rate, d.Bits
	}
	if playing {
		// The rate the device ran at when the output started, where it was known then (macOS); else the one it is
		// listed with now, which is where Linux first knows it.
		if devRate != 0 {
			st.Rate = devRate
		}
		st.Resampled = st.Rate != 0 && st.Rate != f.Rate
		st.DelayMs = w.Delay().Milliseconds()
	}
	return st
}

func (w *Wired) Start(f Format) error {
	w.mu.Lock()
	chosen := w.device
	w.mu.Unlock()
	if chosen == "" {
		return errors.New("no output device is chosen")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	d, err := w.Find(ctx, chosen)
	if err != nil {
		return err
	}
	wc, err := w.backend.Open(d, f)
	if err != nil {
		return err
	}
	w.mu.Lock()
	old := w.w
	w.w, w.f, w.devRate = wc, f, d.Rate
	if liveRates(w.backend) {
		// What the device was listed with was from before it was opened for this stream: not kept, and the listing
		// is read again at the next State, not when it has grown old.
		w.devRate, w.refreshed = 0, time.Time{}
	}
	w.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	return nil
}

func (w *Wired) Write(p []byte) (int, error) {
	w.mu.Lock()
	wc := w.w
	w.mu.Unlock()
	if wc == nil {
		return 0, io.ErrClosedPipe
	}
	return wc.Write(p)
}

// wiredPipeBytes is what the pipe to ffmpeg holds (macOS grows a pipe to 64 KiB under a writer that fills it, and
// Linux makes one that size), and
// wiredQueueFrames what ffmpeg's audiotoolbox output queues: two buffers of one packet each, a raw PCM packet being
// at most 1024 frames. wiredDeviceDelay is a typical USB device's own latency. None of this is measured (the gateway
// cannot hear its output): it is the best the output knows.
const (
	wiredPipeBytes   = 64 << 10
	wiredQueueFrames = 2 * 1024
	wiredDeviceDelay = 20 * time.Millisecond
)

// Delay is an estimate from the buffers between the hub and the device, not a measurement: the pipe, what the
// backend's player queues (its own figure where it has one, else ffmpeg's audiotoolbox queue) and the device.
func (w *Wired) Delay() time.Duration {
	w.mu.Lock()
	rate := w.f.Rate
	w.mu.Unlock()
	if rate == 0 {
		return 0
	}
	frames := func(n int) time.Duration { return time.Duration(n) * time.Second / time.Duration(rate) }
	queue := frames(wiredQueueFrames)
	if q, ok := w.backend.(interface{ Queue() time.Duration }); ok {
		queue = q.Queue()
	}
	return frames(wiredPipeBytes/8) + queue + wiredDeviceDelay
}

func (w *Wired) Stop() error {
	w.mu.Lock()
	wc := w.w
	w.w = nil
	w.mu.Unlock()
	if wc == nil {
		return nil
	}
	return wc.Close()
}

// ---- ffmpeg ----

// FFmpegWired is the WiredBackend the gateway uses on macOS: ffmpeg's audiotoolbox output.
//
// What that output does and does not do (read from libavdevice/audiotoolbox.m, FFmpeg 9.0): it opens an AudioQueue
// in the stream's own format on the device chosen by index, and never sets the device's sample rate, never takes
// the device exclusively. So the stream's rate is kept only up to the queue: when the device runs at another rate,
// CoreAudio resamples, and other applications' sound is mixed in. A wired path is bit-perfect only while the device
// already runs at the track's rate and nothing else plays to it; the state reports the device's rate and whether
// the track is being resampled, and never claims more.
type FFmpegWired struct {
	Bin string // ffmpeg's path; empty: unavailable
	// Profiler is the command that reports the system's audio devices as JSON; default system_profiler. Empty
	// output or a failure only means the devices' rates are unknown.
	Profiler []string
}

var deviceLine = regexp.MustCompile(`\[AudioToolbox @ [^\]]+\] \[(\d+)\]\s+(.+)$`)

// ParseOutputDevices reads ffmpeg's "-f audiotoolbox -list_devices true" listing: "[i] name, uid" a line.
func ParseOutputDevices(stderr string) []Device {
	var out []Device
	seen := map[string]int{}
	for _, line := range strings.Split(stderr, "\n") {
		m := deviceLine.FindStringSubmatch(strings.TrimRight(line, "\r "))
		if m == nil {
			continue
		}
		idx, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		name, id := m[2], ""
		if i := strings.LastIndex(m[2], ", "); i >= 0 { // a name may hold a comma; a UID holds no ", "
			name, id = m[2][:i], m[2][i+2:]
		}
		name = strings.TrimSpace(name)
		seen[name]++
		if n := seen[name]; n > 1 {
			name = fmt.Sprintf("%s (%d)", name, n)
		}
		out = append(out, Device{Name: name, ID: id, Index: idx})
	}
	return out
}

// annotateDevices adds what the system's own report (system_profiler SPAudioDataType -json) knows: each device's
// current rate, and which devices are inputs only (those are left out). The report has no UIDs, so it is matched to
// the list by name in order, and used only when it lists exactly the same names in the same order.
func annotateDevices(ds []Device, profilerJSON []byte) []Device {
	var rep struct {
		SPAudioDataType []struct {
			Items []struct {
				Name   string  `json:"_name"`
				Output float64 `json:"coreaudio_device_output"`
				Rate   float64 `json:"coreaudio_device_srate"`
			} `json:"_items"`
		}
	}
	if json.Unmarshal(profilerJSON, &rep) != nil || len(rep.SPAudioDataType) == 0 {
		return ds
	}
	items := rep.SPAudioDataType[0].Items
	if len(items) != len(ds) {
		return ds
	}
	var out []Device
	seen := map[string]int{}
	for i, it := range items {
		name := it.Name
		seen[name]++
		if n := seen[name]; n > 1 {
			name = fmt.Sprintf("%s (%d)", name, n)
		}
		if name != ds[i].Name {
			return ds
		}
		if it.Output <= 0 {
			continue
		}
		d := ds[i]
		d.Rate = int(it.Rate)
		out = append(out, d)
	}
	return out
}

// Devices lists the output devices without opening any: the listing is asked for with a device index that does not
// exist, so ffmpeg prints the list and stops before it would open an audio queue.
func (f *FFmpegWired) Devices(ctx context.Context) ([]Device, error) {
	if f.Bin == "" {
		return nil, ErrNoFFmpeg
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, f.Bin, "-hide_banner", "-nostdin", "-f", "lavfi", "-i", "anullsrc", "-t", "0",
		"-f", "audiotoolbox", "-list_devices", "true", "-audio_device_index", "99999", "-")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run() // exits non-zero by design: the index is refused after the list is printed
	if ee := (*exec.ExitError)(nil); err != nil && !errors.As(err, &ee) {
		return nil, fmt.Errorf("%w: %v", ErrNoFFmpeg, err)
	}
	if !strings.Contains(stderr.String(), "CoreAudio devices") {
		return nil, fmt.Errorf("streamer: ffmpeg did not list output devices: %s", lastLines(stderr.String(), 3))
	}
	ds := ParseOutputDevices(stderr.String())
	prof := f.Profiler
	if prof == nil {
		prof = []string{"/usr/sbin/system_profiler", "SPAudioDataType", "-json"}
	}
	if len(prof) > 0 {
		if out, err := exec.CommandContext(ctx, prof[0], prof[1:]...).Output(); err == nil {
			ds = annotateDevices(ds, out)
		}
	}
	return ds, nil
}

// Open starts ffmpeg playing raw s32le from its stdin to the device, in the stream's own rate and sample format
// (ffmpeg itself converts nothing).
func (f *FFmpegWired) Open(d Device, fm Format) (io.WriteCloser, error) {
	if f.Bin == "" {
		return nil, ErrNoFFmpeg
	}
	cmd := exec.Command(f.Bin, "-hide_banner", "-nostdin", "-loglevel", "error",
		"-f", "s32le", "-ar", strconv.Itoa(fm.Rate), "-ac", "2", "-i", "pipe:0",
		"-c:a", "pcm_s32le", "-f", "audiotoolbox", "-audio_device_index", strconv.Itoa(d.Index), "-")
	c, err := startWiredChild(cmd)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoFFmpeg, err)
	}
	return c, nil
}

// startWiredChild starts cmd, a player that plays what it reads on its standard input.
func startWiredChild(cmd *exec.Cmd) (*wiredChild, error) {
	cmd.WaitDelay = 2 * time.Second
	c := &wiredChild{cmd: cmd, exited: make(chan struct{})}
	cmd.Stderr = &c.stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c.stdin = stdin
	go func() { c.err = cmd.Wait(); close(c.exited) }()
	return c, nil
}

// wiredChild is a player (ffmpeg, aplay) playing to a device.
type wiredChild struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr lockedBuffer
	exited chan struct{}
	err    error // cmd.Wait's, once exited is closed
	once   sync.Once
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.b.Len() > 16<<10 {
		l.b.Reset()
	}
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "; ")
}

func (c *wiredChild) Write(p []byte) (int, error) {
	n, err := c.stdin.Write(p)
	if err != nil {
		// The pipe broke because ffmpeg ended: say what it said (the device went away, or could not be opened).
		select {
		case <-c.exited:
		case <-time.After(500 * time.Millisecond):
		}
		if said := lastLines(c.stderr.String(), 2); said != "" {
			return n, fmt.Errorf("streamer: the output device stopped: %s", said)
		}
		return n, fmt.Errorf("streamer: the output device stopped: %w", err)
	}
	return n, nil
}

// wiredDrain is how long a closed child may take to play out what it holds before it is killed.
const wiredDrain = 1500 * time.Millisecond

// Close ends the input, so ffmpeg plays out what it holds and exits; it is killed if that takes too long.
func (c *wiredChild) Close() error {
	c.once.Do(func() {
		_ = c.stdin.Close()
		select {
		case <-c.exited:
		case <-time.After(wiredDrain):
			_ = c.cmd.Process.Kill()
			<-c.exited
		}
	})
	return nil
}
