// Package rew reads parametric-EQ text in the Room EQ Wizard / Equalizer APO family: REW's "Export filter settings
// as text", Equalizer APO config.txt, Peace and AutoEQ ParametricEQ.txt all write "Filter N: ON PK Fc … Gain … Q …"
// lines, APO with an optional number, a "BW Oct" width in place of Q, "Preamp:" lines and "Channel:" scoping.
package rew

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Band is one peaking filter.
type Band struct {
	Fc      float64 // Hz
	DB      float64 // gain
	Q       float64
	Channel string // "" both, "L" or "R": from an Equalizer APO "Channel:" line, if any
}

// ErrUnsupported is returned when the file contains filters the unit cannot reproduce (it implements only peaking
// bands with a Q). Nothing is dropped silently: an EQ with a missing shelf or high-pass would not be the EQ REW
// designed.
var ErrUnsupported = errors.New("rew: unsupported filters")

var (
	filterLine  = regexp.MustCompile(`(?i)^\s*filter\s*(\d*)\s*:\s*(on|off)\b\s*(\S+)?(.*)$`)
	channelLine = regexp.MustCompile(`(?i)^\s*channel\s*:\s*(.+?)\s*$`)
	fcField     = regexp.MustCompile(`(?i)\bfc\s+([-\d.,]+)\s*hz`)
	gainField   = regexp.MustCompile(`(?i)\bgain\s+([-\d.,]+)\s*db`)
	qField      = regexp.MustCompile(`(?i)\bq\s+([-\d.,]+)`)
	bwField     = regexp.MustCompile(`(?i)\bbw\s+oct\s+([-\d.,]+)`)
)

// Result is a parsed file: its peaking bands, and what else it asked for.
type Result struct {
	Bands []Band
	// PreampDB is the sum of "Preamp:" lines (Equalizer APO, AutoEQ): headroom the file expects before its boosts.
	// The unit's PEQ has no preamp, so the caller must surface it (set Master, or warn).
	PreampDB float64
}

// Parse returns the active peaking bands in file order.
func Parse(text string) ([]Band, error) {
	r, err := ParseAll(text)
	if err != nil {
		return nil, err
	}
	return r.Bands, nil
}

var preampLine = regexp.MustCompile(`(?i)^\s*preamp\s*:\s*([-+\d.,]+)\s*db`)

// ParseAll is Parse with the preamp.
func ParseAll(text string) (*Result, error) {
	var out Result
	var unsupported []string
	seen := 0
	channel := ""    // Equalizer APO scopes the lines that follow a "Channel:" line
	badChannel := "" // a channel the unit lacks; an error only if a peaking filter is scoped to it
	for n, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if c := channelLine.FindStringSubmatch(line); c != nil {
			ch, err := channelScope(c[1])
			if err != nil {
				badChannel = c[1]
			} else {
				badChannel = ""
			}
			channel = ch
			continue
		}
		if pm := preampLine.FindStringSubmatch(line); pm != nil {
			if v, err := strconv.ParseFloat(strings.ReplaceAll(pm[1], ",", "."), 64); err == nil {
				out.PreampDB += v
			}
			continue
		}
		m := filterLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		seen++
		num, on, kind, rest := m[1], strings.EqualFold(m[2], "on"), strings.ToUpper(m[3]), m[4]
		if num == "" {
			num = fmt.Sprintf("on line %d", n+1)
		}
		if !on || kind == "" || kind == "NONE" {
			continue
		}
		if kind != "PK" && kind != "PEQ" && kind != "MODAL" {
			unsupported = append(unsupported, fmt.Sprintf("filter %s (%s)", num, kind))
			continue
		}
		if badChannel != "" {
			return nil, fmt.Errorf("%w: filter %s is on channel %q (the unit has L and R)", ErrUnsupported, num, badChannel)
		}
		fc, okF := field(fcField, rest)
		gain, okG := field(gainField, rest)
		q, okQ := field(qField, rest)
		if !okQ {
			if bw, okB := field(bwField, rest); okB && bw > 0 {
				w := math.Pow(2, bw)
				q, okQ = math.Sqrt(w)/(w-1), true // the usual bandwidth-in-octaves to Q conversion
			}
		}
		if !okF || !okG || !okQ {
			unsupported = append(unsupported, fmt.Sprintf("filter %s (PK without Fc, Gain and Q or BW Oct)", num))
			continue
		}
		out.Bands = append(out.Bands, Band{Fc: fc, DB: gain, Q: q, Channel: channel})
	}
	if len(unsupported) > 0 {
		return nil, fmt.Errorf("%w: the unit has peaking bands only, so these can't be loaded: %s", ErrUnsupported, strings.Join(unsupported, ", "))
	}
	if seen == 0 {
		return nil, errors.New("rew: no \"Filter N:\" lines found; export from REW with \"Export filter settings as text\", or use an Equalizer APO config")
	}
	return &out, nil
}

// channelScope maps an Equalizer APO channel list to our L, R or both. APO names channels L, R (or 1, 2) and
// accepts "all"; anything else (C, SUB, 3…) is a layout the unit does not have.
func channelScope(list string) (string, error) {
	var left, right bool
	for _, f := range strings.Fields(list) {
		switch strings.ToUpper(f) {
		case "L", "1":
			left = true
		case "R", "2":
			right = true
		case "ALL":
			left, right = true, true
		default:
			return "", fmt.Errorf("%w: channel %q", ErrUnsupported, f)
		}
	}
	switch {
	case left && right:
		return "", nil
	case left:
		return "L", nil
	case right:
		return "R", nil
	}
	return "", nil
}

func field(re *regexp.Regexp, s string) (float64, bool) {
	m := re.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(strings.ReplaceAll(m[1], ",", "."), 64)
	return v, err == nil
}
