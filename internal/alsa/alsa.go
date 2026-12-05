// Package alsa reads what Linux says about its sound devices in /proc/asound: the cards, each card's devices and
// whether they play or record, and what an open device runs at. The gateway's microphone capture and wired output
// find their devices here on Linux, with nothing to install and nothing to run: the files are the kernel's own, in one
// format whatever the language of the system (the listings of arecord and aplay are translated).
//
// Nothing here is Linux-only code: it reads files, so the tests run anywhere against files written in the kernel's
// format.
package alsa

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Root is where the kernel lists its sound devices.
const Root = "/proc/asound"

// ErrNoALSA: there is no /proc/asound, so this system has no ALSA (no sound support in its kernel, or a container
// without it).
var ErrNoALSA = errors.New("this system has no ALSA sound devices (no " + Root + ")")

// PCM is one device of a sound card.
type PCM struct {
	Card     int    // the card's number now; it changes as cards come and go
	CardID   string // the card's id ("U18dB"), which stays
	CardName string // the card's name as the device gives it ("Umik-1  Gain: 18dB")
	Device   int
	Name     string // the device's own name ("USB Audio")
	Playback bool
	Capture  bool
}

// Plug is the device's name to ALSA, through its "plug" layer: the device itself, alone (nothing else can open it
// meanwhile, and nothing is mixed in), with ALSA converting the sample format, and the rate or the channels only where
// the device cannot do what is asked.
func (p PCM) Plug() string { return fmt.Sprintf("plughw:CARD=%s,DEV=%d", p.CardID, p.Device) }

var (
	// " 1 [U18dB          ]: USB-Audio - Umik-1  Gain: 18dB" (sound/core/init.c: "%2i [%-15s]: %s - %s").
	cardLine = regexp.MustCompile(`^\s*(\d+) \[(.+?)\s*\]: (.+?) - (.+?)\s*$`)
	// "01-00: USB Audio : USB Audio : capture 1" (sound/core/pcm.c: "%02i-%02i: %s : %s", then " : playback %i" and
	// " : capture %i" for the directions it has).
	pcmLine   = regexp.MustCompile(`^(\d+)-(\d+): (.*)$`)
	direction = regexp.MustCompile(`^(playback|capture) \d+$`)
)

// List reads the devices of every card under root (Root on a real system), in the kernel's order. A system with ALSA
// and no card has none; one without ALSA is ErrNoALSA.
func List(root string) ([]PCM, error) {
	cards, err := os.ReadFile(filepath.Join(root, "cards"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoALSA
	}
	if err != nil {
		return nil, fmt.Errorf("alsa: %w", err)
	}
	type card struct{ id, name string }
	byNumber := map[int]card{}
	for line := range lines(cards) {
		if m := cardLine.FindStringSubmatch(line); m != nil {
			n, _ := strconv.Atoi(m[1])
			byNumber[n] = card{id: m[2], name: m[4]}
		}
	}
	pcms, err := os.ReadFile(filepath.Join(root, "pcm"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil // cards without a single PCM device (MIDI only), or none at all
	}
	if err != nil {
		return nil, fmt.Errorf("alsa: %w", err)
	}
	var out []PCM
	for line := range lines(pcms) {
		m := pcmLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		p := PCM{}
		p.Card, _ = strconv.Atoi(m[1])
		p.Device, _ = strconv.Atoi(m[2])
		c, ok := byNumber[p.Card]
		if !ok {
			continue
		}
		p.CardID, p.CardName = c.id, c.name
		// "id : name : playback 1 : capture 1": the directions are taken from the end, since a name may hold " : ".
		fields := strings.Split(m[3], " : ")
		for len(fields) > 0 && direction.MatchString(strings.TrimSpace(fields[len(fields)-1])) {
			if strings.HasPrefix(strings.TrimSpace(fields[len(fields)-1]), "playback") {
				p.Playback = true
			} else {
				p.Capture = true
			}
			fields = fields[:len(fields)-1]
		}
		if len(fields) > 1 {
			p.Name = strings.TrimSpace(strings.Join(fields[1:], " : "))
		} else if len(fields) == 1 {
			p.Name = strings.TrimSpace(fields[0])
		}
		out = append(out, p)
	}
	return out, nil
}

func lines(b []byte) func(yield func(string) bool) {
	return func(yield func(string) bool) {
		sc := bufio.NewScanner(bytes.NewReader(b))
		for sc.Scan() {
			if !yield(sc.Text()) {
				return
			}
		}
	}
}

// Names gives each of ps the name it is shown and chosen by: its card's name, with the device's own after it where
// ps holds several devices of that card, and a number after the second and later of those that would still read the
// same. Pass the devices of one direction: a card that plays through one device and records through another has one
// of each.
func Names(ps []PCM) []string {
	perCard := map[int]int{}
	for _, p := range ps {
		perCard[p.Card]++
	}
	out := make([]string, len(ps))
	seen := map[string]int{}
	for i, p := range ps {
		name := p.CardName
		if perCard[p.Card] > 1 && p.Name != "" {
			name += ": " + p.Name
		}
		seen[name]++
		if n := seen[name]; n > 1 {
			name = fmt.Sprintf("%s (%d)", name, n)
		}
		out[i] = name
	}
	return out
}

// Params are what an open device runs at.
type Params struct {
	Rate     int
	Format   string // ALSA's name: "S32_LE", "S24_3LE", "S16_LE"
	Channels int
}

// Running reads what p runs at now, in the direction asked, from its first substream's hw_params. The kernel knows
// only while some program has the device open: otherwise (and where the file cannot be read) ok is false.
func Running(root string, p PCM, playback bool) (hw Params, ok bool) {
	dir := "c"
	if playback {
		dir = "p"
	}
	b, err := os.ReadFile(filepath.Join(root, fmt.Sprintf("card%d", p.Card), fmt.Sprintf("pcm%d%s", p.Device, dir), "sub0", "hw_params"))
	if err != nil {
		return Params{}, false
	}
	for line := range lines(b) {
		key, val, found := strings.Cut(line, ": ")
		if !found {
			continue
		}
		switch key {
		case "format":
			hw.Format = strings.TrimSpace(val)
		case "channels":
			hw.Channels, _ = strconv.Atoi(strings.TrimSpace(val))
		case "rate": // "44100 (44100/1)"; nothing after the colon in a file cut short
			if f := strings.Fields(val); len(f) > 0 {
				hw.Rate, _ = strconv.Atoi(f[0])
			}
		}
	}
	return hw, hw.Rate > 0
}

// NativeRate is the rate to open p at so that ALSA resamples nothing, for a stream wanted at want: want itself when
// the device has it, else the nearest rate of its own above want, else its highest. The rates are the ones the
// kernel lists for the direction asked in the card's stream file ("Rates: 44100, 48000" or "Rates: 8000 - 96000
// (continuous)" under "Playback:" or "Capture:"), which only USB audio cards have. For any other card, and for a
// file this cannot read, known is false and the rate is want: there is nothing better to ask for, and whoever opens
// the device through ALSA's plug layer at it may be resampled there.
func NativeRate(root string, p PCM, playback bool, want int) (rate int, known bool) {
	b, err := os.ReadFile(filepath.Join(root, fmt.Sprintf("card%d", p.Card), fmt.Sprintf("stream%d", p.Device)))
	if err != nil {
		return want, false
	}
	section := "Capture:"
	if playback {
		section = "Playback:"
	}
	above, highest := 0, 0 // the lowest of the device's rates above want, and its highest
	offer := func(lo, hi int) (has bool) {
		if lo <= 0 || hi < lo {
			return false
		}
		known = true
		if lo <= want && want <= hi {
			return true
		}
		if lo > want && (above == 0 || lo < above) {
			above = lo
		}
		highest = max(highest, hi)
		return false
	}
	in := false
	for line := range lines(b) {
		if line != "" && line[0] != ' ' && line[0] != '\t' { // a section's heading, or the card's own line
			in = strings.TrimSpace(line) == section
			continue
		}
		val, ok := strings.CutPrefix(strings.TrimSpace(line), "Rates:")
		if !in || !ok {
			continue
		}
		if lo, hi, ok := strings.Cut(val, " - "); ok {
			l, _ := strconv.Atoi(strings.TrimSpace(lo))
			h := 0
			if f := strings.Fields(hi); len(f) > 0 {
				h, _ = strconv.Atoi(f[0])
			}
			if offer(l, h) {
				return want, true
			}
			continue
		}
		for _, f := range strings.Split(val, ",") {
			r, _ := strconv.Atoi(strings.TrimSpace(f))
			if offer(r, r) {
				return want, true
			}
		}
	}
	switch {
	case !known:
		return want, false
	case above != 0:
		return above, true
	}
	return highest, true
}
