package capture

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// avfoundation is macOS: ffmpeg's avfoundation input, which lists the devices itself and records from one by its
// place in that list.
type avfoundation struct{}

var deviceLine = regexp.MustCompile(`\]\s*\[(\d+)\]\s+(.+?)\s*$`)

// ParseDevices reads the audio inputs from ffmpeg's "-f avfoundation -list_devices true" output.
func ParseDevices(stderr string) []Device {
	var out []Device
	audio := false
	for _, line := range strings.Split(stderr, "\n") {
		switch {
		case strings.Contains(line, "AVFoundation audio devices"):
			audio = true
			continue
		case strings.Contains(line, "AVFoundation video devices"):
			audio = false
			continue
		}
		if !audio {
			continue
		}
		if m := deviceLine.FindStringSubmatch(line); m != nil {
			i, _ := strconv.Atoi(m[1])
			out = append(out, Device{Index: i, Name: m[2]})
		}
	}
	return out
}

func (avfoundation) devices(ctx context.Context, f *FFmpeg) ([]Device, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, f.Bin, "-hide_banner", "-nostdin", "-f", "avfoundation", "-list_devices", "true", "-i", "")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run() // ffmpeg exits 1 after listing: the empty input does not open
	if ee := (*exec.ExitError)(nil); err != nil && !errors.As(err, &ee) {
		return nil, fmt.Errorf("%w: %v", ErrNoFFmpeg, err)
	}
	if !strings.Contains(stderr.String(), "AVFoundation audio devices") {
		return nil, fmt.Errorf("capture: ffmpeg did not list devices: %s", strings.TrimSpace(stderr.String()))
	}
	return ParseDevices(stderr.String()), nil
}

func (avfoundation) input(_ *FFmpeg, d Device, _ Spec) ([]string, error) {
	return []string{"-f", "avfoundation", "-i", ":" + strconv.Itoa(d.Index)}, nil
}

func (avfoundation) refused(msg string) (string, bool) {
	return permissionHelp, strings.Contains(msg, "Failed to create AV capture input device") || strings.Contains(msg, "not authorized") ||
		strings.Contains(strings.ToLower(msg), "permission")
}
