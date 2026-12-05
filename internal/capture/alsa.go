package capture

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/fim/odx/internal/alsa"
)

// alsaInput is Linux: the devices are the cards the kernel lists as recording (internal/alsa), and ffmpeg's ALSA
// input records from one through ALSA's "plug" layer on the device itself.
//
// What that asks of the device, since ffmpeg's ALSA input takes what it is told and finds nothing out: 32-bit
// samples, which hold whatever the device has (left alone, ffmpeg asks for 16 bits, a third of the UMIK-1's 24
// thrown away); two channels, or as many as the channel to keep needs; and a rate. Where the device cannot do the
// first two, ALSA's plug layer converts, and loses nothing by it: 24 bits fit in 32, and a mono microphone is heard
// on both channels.
//
// The rate is another matter. Asked for one the device does not have, the plug layer resamples to it with whatever
// converter the system has, which without ALSA's plugins package is linear interpolation: no way to treat a
// measurement. So the device is asked for a rate of its own (alsa.NativeRate: the recording's when it has it, else
// the nearest above), where the plug layer has nothing to convert, and ffmpeg resamples to the recording's rate
// after it, as it does on macOS. The UMIK-1 has one rate, 48 kHz, which is what the gateway records at.
//
// The limit of that: the kernel lists a device's rates only for USB audio (the stream file of its card). For any
// other card (a built-in codec, an HDMI or I2S input) they are not known before the device is opened, the device is
// asked for the recording's rate, and if it lacks that rate ALSA resamples after all, with nothing in ffmpeg's
// output to say so. Measurement microphones are USB audio; a recording from another kind of card at a rate other
// than 48 kHz (which every such card known here has) should be taken with that in mind.
//
// Built from ALSA's and ffmpeg's documentation and tested against a stand-in ffmpeg and hand-written /proc/asound
// files. It has not recorded from a real microphone on Linux.
type alsaInput struct{}

func (alsaInput) devices(_ context.Context, f *FFmpeg) ([]Device, error) {
	root := f.ALSARoot
	if root == "" {
		root = alsa.Root
	}
	all, err := alsa.List(root)
	if errors.Is(err, alsa.ErrNoALSA) {
		return nil, fmt.Errorf("%w: %w", ErrNoDevice, err)
	}
	if err != nil {
		return nil, fmt.Errorf("capture: %w", err)
	}
	var in []alsa.PCM
	for _, p := range all {
		if p.Capture {
			in = append(in, p)
		}
	}
	out := make([]Device, len(in))
	for i, name := range alsa.Names(in) {
		out[i] = Device{Index: i, Name: name, Input: in[i].Plug()}
	}
	return out, nil
}

func (alsaInput) input(f *FFmpeg, d Device, spec Spec) ([]string, error) {
	if d.Input == "" {
		return nil, fmt.Errorf("capture: the input %q names no ALSA device", d.Name)
	}
	root := f.ALSARoot
	if root == "" {
		root = alsa.Root
	}
	// The device as the kernel lists it now, for its rates. One that has gone is asked for the recording's rate, and
	// ffmpeg says that it has gone.
	rate := spec.Rate
	if all, err := alsa.List(root); err == nil {
		for _, p := range all {
			if p.Capture && p.Plug() == d.Input {
				rate, _ = alsa.NativeRate(root, p, false, spec.Rate)
				break
			}
		}
	}
	channels := max(2, spec.Channel+1)
	return []string{"-f", "alsa", "-c:a", "pcm_s32le", "-ar", strconv.Itoa(rate), "-ac", strconv.Itoa(channels), "-i", d.Input}, nil
}

func (alsaInput) refused(msg string) (string, bool) {
	return alsaOpenHelp, strings.Contains(msg, "Device or resource busy") || strings.Contains(msg, "Permission denied")
}
