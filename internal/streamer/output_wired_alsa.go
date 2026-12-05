package streamer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/fim/odx/internal/alsa"
)

// SystemWired is the WiredBackend for the system goos (as runtime.GOOS names it): ffmpeg's audiotoolbox output on
// macOS, aplay on Linux, and elsewhere one that says the wired output is not built there.
func SystemWired(goos, ffmpeg string) WiredBackend {
	switch goos {
	case "darwin":
		return &FFmpegWired{Bin: ffmpeg}
	case "linux":
		return &ALSAWired{}
	}
	return unsupportedWired{goos: goos}
}

// unsupportedWired is the wired output on a system it is not built for: no devices, and why.
type unsupportedWired struct{ goos string }

func (u unsupportedWired) err() error {
	return fmt.Errorf("the wired output is not built for %s (it is for macOS and Linux)", u.goos)
}

func (u unsupportedWired) Devices(context.Context) ([]Device, error)   { return nil, u.err() }
func (u unsupportedWired) Open(Device, Format) (io.WriteCloser, error) { return nil, u.err() }

// ALSAWired is the WiredBackend the gateway uses on Linux: the devices are the cards the kernel lists as playing
// (internal/alsa), and aplay (alsa-utils) plays the stream to one.
//
// aplay rather than ffmpeg, whose ALSA output asks the device for the largest buffer it has (up to 131072 frames:
// three seconds at 44.1 kHz) and so plays that far behind what it was given; aplay's buffer is set here, and it
// plays out what it holds when its input ends.
//
// The device is opened through ALSA's "plug" layer on the hardware itself ("plughw:"), so the gateway has it alone:
// no sound server sits in between and no other program's sound is mixed in (and while a sound server holds the
// device, opening it fails with "busy"). ALSA passes the stream on as it is where the device takes it, and converts
// where it does not: the sample format to the device's own, and the rate only for a device that cannot run at the
// track's. What the device really runs at is read from the kernel while it plays, so the state says when a track is
// being resampled or loses bits, and claims nothing while it cannot tell.
//
// Built from ALSA's documentation and tested against a stand-in aplay and hand-written /proc/asound files. It has not
// played to a real device on Linux.
type ALSAWired struct {
	Aplay string // aplay's path; empty: the one on PATH, then /usr/bin/aplay
	Root  string // where the kernel lists its sound cards; empty: /proc/asound

	look func(string) (string, error) // exec.LookPath; the tests replace it
}

// alsaBuffer is the buffer aplay is told to keep: enough to ride out the gateway's scheduling, little enough that
// what plays follows what was written closely.
const alsaBuffer = 200 * time.Millisecond

// LiveRates: a device is listed with what it runs at now, for whichever program has it open (see liveRates).
func (a *ALSAWired) LiveRates() bool { return true }

// Queue is what aplay holds between the pipe and the device, for the output's delay estimate.
func (a *ALSAWired) Queue() time.Duration { return alsaBuffer }

func (a *ALSAWired) root() string {
	if a.Root != "" {
		return a.Root
	}
	return alsa.Root
}

var errNoAplay = errors.New("aplay is not installed (it is in the alsa-utils package: e.g. sudo apt install alsa-utils), so the wired output cannot play")

// aplay finds the player.
func (a *ALSAWired) aplay() (string, error) {
	if a.Aplay != "" {
		return a.Aplay, nil
	}
	look := a.look
	if look == nil {
		look = exec.LookPath
	}
	if p, err := look("aplay"); err == nil {
		return p, nil
	}
	if a.look == nil {
		if st, err := os.Stat("/usr/bin/aplay"); err == nil && !st.IsDir() {
			return "/usr/bin/aplay", nil
		}
	}
	return "", errNoAplay
}

// sampleBits is how many bits a sample holds in an ALSA format the plug layer may have chosen for our 32-bit stream;
// 0 for one this does not know.
func sampleBits(format string) int {
	switch format {
	case "S32_LE", "S32_BE":
		return 32
	case "S24_LE", "S24_BE", "S24_3LE", "S24_3BE":
		return 24
	case "S16_LE", "S16_BE":
		return 16
	}
	return 0
}

// Devices lists the devices that play. One that is open (by this gateway while it plays, or by anything else) has the
// rate and sample size it runs at; a format this does not know leaves both unknown rather than half told.
func (a *ALSAWired) Devices(context.Context) ([]Device, error) {
	if _, err := a.aplay(); err != nil {
		return nil, err
	}
	all, err := alsa.List(a.root())
	if err != nil {
		return nil, fmt.Errorf("streamer: %w", err)
	}
	var out []alsa.PCM
	for _, p := range all {
		if p.Playback {
			out = append(out, p)
		}
	}
	ds := make([]Device, len(out))
	for i, name := range alsa.Names(out) {
		ds[i] = Device{Name: name, ID: out[i].Plug(), Index: i}
		if hw, ok := alsa.Running(a.root(), out[i], true); ok {
			if bits := sampleBits(hw.Format); bits != 0 {
				ds[i].Rate, ds[i].Bits = hw.Rate, bits
			}
		}
	}
	return ds, nil
}

// Open starts aplay playing raw s32le from its stdin to the device, in the stream's own rate and sample format.
func (a *ALSAWired) Open(d Device, fm Format) (io.WriteCloser, error) {
	bin, err := a.aplay()
	if err != nil {
		return nil, err
	}
	if d.ID == "" {
		return nil, fmt.Errorf("streamer: the output device %q names no ALSA device", d.Name)
	}
	cmd := exec.Command(bin, "-q", "-D", d.ID, "-t", "raw", "-f", "S32_LE", "-c", "2", "-r", strconv.Itoa(fm.Rate),
		"--buffer-time="+strconv.FormatInt(alsaBuffer.Microseconds(), 10))
	c, err := startWiredChild(cmd)
	if err != nil {
		return nil, fmt.Errorf("streamer: aplay: %w", err)
	}
	return c, nil
}
