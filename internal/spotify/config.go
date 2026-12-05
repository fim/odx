package spotify

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// settings are the values that vary in go-librespot's config.yml; everything else in it is fixed by renderConfig.
type settings struct {
	Name      string // the device as Spotify's apps list it
	Interface string // the network interface to advertise on ("" for all)
	FIFO      string // where it writes PCM
	Port      int    // its API, on 127.0.0.1
	Lossless  bool
}

// renderConfig is go-librespot's config.yml (keys per its config_schema.json; docs/STREAMER.md lists what each is
// relied on for). The safety-relevant ones: external_volume leaves the samples untouched whatever volume a Spotify
// app sets, and normalisation_disabled keeps it from applying gain of its own, which can be above unity.
func renderConfig(s settings) string {
	ifaces := "[]"
	if s.Interface != "" {
		ifaces = "[" + strconv.Quote(s.Interface) + "]"
	}
	var b strings.Builder
	p := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	p("# Written by odx each time it starts go-librespot; edits here are overwritten.")
	p("log_level: info")
	p("device_name: %s", strconv.Quote(s.Name))
	p("device_type: speaker")
	p("credentials:")
	p("  type: zeroconf")
	p("  zeroconf:")
	p("    persist_credentials: true")
	p("zeroconf_enabled: true")
	p("zeroconf_port: 0")
	p("zeroconf_backend: builtin")
	p("zeroconf_interfaces_to_advertise: %s", ifaces)
	p("audio_backend: pipe")
	p("audio_output_pipe: %s", strconv.Quote(s.FIFO))
	p("audio_output_pipe_format: s32le")
	p("audio_output_pipe_wait_for_reader: false")
	p("bitrate: 320")
	p("flac_enabled: %t", s.Lossless)
	p("external_volume: true")
	p("volume_steps: 100")
	p("initial_volume: 100")
	p("ignore_last_volume: true")
	p("normalisation_disabled: true")
	p("crossfade_duration: 0")
	p("mpris_enabled: false")
	p("server:")
	p("  enabled: true")
	p("  address: \"127.0.0.1\"")
	p("  port: %d", s.Port)
	return b.String()
}

var errNotInstalled = errors.New("go-librespot is not installed. " + installHint(runtime.GOOS))

// installHint says how go-librespot is installed on the system goos. Homebrew has it; elsewhere it is its project's
// own release (or a build of it), put where the gateway finds it.
func installHint(goos string) string {
	if goos == "darwin" {
		return "Install it with: brew install go-librespot"
	}
	return "Put its binary on the gateway's PATH (/usr/local/bin is on an installed service's) or name it in ODX_GO_LIBRESPOT (https://github.com/devgianlu/go-librespot)"
}

// homebrewPlaces are where Homebrew puts the binary; the gateway runs under launchd, whose PATH has neither.
var homebrewPlaces = []string{"/opt/homebrew/bin/go-librespot", "/usr/local/bin/go-librespot"}

// findBinary is the go-librespot to run: the configured path if there is one, else the first on PATH, else the first
// of places.
func findBinary(configured string, places []string) (string, error) {
	if configured != "" {
		if !executable(configured) {
			return "", fmt.Errorf("go-librespot is not at the configured path %s", configured)
		}
		return configured, nil
	}
	if p, err := exec.LookPath("go-librespot"); err == nil {
		return p, nil
	}
	for _, p := range places {
		if executable(p) {
			return p, nil
		}
	}
	return "", errNotInstalled
}

func executable(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0o111 != 0
}

// interfaceFor names the network interface that has address host, for zeroconf_interfaces_to_advertise.
func interfaceFor(host string) (string, error) {
	if host == "" {
		return "", nil
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return "", fmt.Errorf("%q is not an IP address", host)
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	for _, in := range ifaces {
		addrs, _ := in.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
				return in.Name, nil
			}
		}
	}
	return "", fmt.Errorf("no network interface has the address %s", host)
}

// openFIFO makes the pipe go-librespot writes PCM to and opens it for reading. It is opened read-write: go-librespot
// opens its end when playback first starts and fails if nobody is reading, and a reader that also holds the pipe
// open for writing is always there and never sees end-of-file when go-librespot closes its end (at every stop).
// Non-blocking, so Go's poller serves it: Close and read deadlines interrupt a read.
func openFIFO(path string) (*os.File, error) {
	if st, err := os.Lstat(path); err == nil && st.Mode()&os.ModeNamedPipe == 0 {
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil && !errors.Is(err, syscall.EEXIST) {
		return nil, fmt.Errorf("mkfifo %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, err
	}
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return os.NewFile(uintptr(fd), path), nil
}

// lockDown makes dir and everything in it the gateway user's alone (0700 / 0600): go-librespot keeps the Spotify
// account's stored credentials there (credentials.json, state.json). It is started with umask 077 as well; this
// covers files from before that, or written by a version that sets modes itself.
func lockDown(dir string) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) { // go-librespot replaces its files as it runs
				return nil
			}
			return err
		}
		mode := fs.FileMode(0o600)
		switch {
		case d.IsDir():
			mode = 0o700
		case d.Type()&fs.ModeSymlink != 0:
			return nil
		}
		if err := os.Chmod(path, mode); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	})
}
