package roomeq

import (
	"bufio"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// CurvePoint is one point of a target curve: a level in dB at a frequency. Only the curve's shape matters; its
// level is set by the reference band.
type CurvePoint struct {
	Hz float64 `json:"hz"`
	DB float64 `json:"db"`
}

// A target curve's limits, which ValidateCurve enforces.
const (
	MinCurvePoints = 2
	MaxCurvePoints = 2000
	MinCurveHz     = 10
	MaxCurveHz     = 24000
	MaxCurveDB     = 30 // either way
)

// ValidateCurve checks a target curve: 2–2000 points on strictly ascending frequencies within 10 Hz–24 kHz, each
// level finite and within ±30 dB. Errors name the point, counting from 1.
func ValidateCurve(c []CurvePoint) error {
	return validateCurve(c, func(i int) string { return fmt.Sprintf("point %d", i+1) })
}

func validateCurve(c []CurvePoint, name func(i int) string) error {
	if len(c) < MinCurvePoints {
		return fmt.Errorf("roomeq: a target curve needs at least %d points", MinCurvePoints)
	}
	if len(c) > MaxCurvePoints {
		return fmt.Errorf("roomeq: %s: a target curve has at most %d points", name(MaxCurvePoints), MaxCurvePoints)
	}
	for i, pt := range c {
		switch {
		case !(pt.Hz >= MinCurveHz && pt.Hz <= MaxCurveHz):
			return fmt.Errorf("roomeq: %s: %g Hz is outside %d Hz–%d kHz", name(i), pt.Hz, MinCurveHz, MaxCurveHz/1000)
		case !(math.Abs(pt.DB) <= MaxCurveDB):
			return fmt.Errorf("roomeq: %s: %g dB is beyond ±%d dB", name(i), pt.DB, MaxCurveDB)
		case i > 0 && !(pt.Hz > c[i-1].Hz):
			return fmt.Errorf("roomeq: %s: frequencies must ascend (%g Hz after %g Hz)", name(i), pt.Hz, c[i-1].Hz)
		}
	}
	return nil
}

// ParseCurve reads a house curve as REW writes and reads them: one "frequency level" pair per line, separated by
// whitespace, a comma or a semicolon. Lines starting with *, # or ; and lines that do not start with a number (a
// header) are skipped; columns after the level are ignored. The result is checked as ValidateCurve does, and
// errors name the line, counting from 1.
func ParseCurve(text string) ([]CurvePoint, error) {
	const bom = string(rune(0xFEFF)) // a byte-order mark some editors put first
	var out []CurvePoint
	var lines []int // the line each point came from
	sc := bufio.NewScanner(strings.NewReader(strings.TrimPrefix(text, bom)))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	n := 0
	for sc.Scan() {
		n++
		s := strings.TrimSpace(sc.Text())
		if s == "" || strings.ContainsAny(s[:1], "*#;") {
			continue
		}
		f := strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' || r == ' ' || r == '\t' })
		hz, err := strconv.ParseFloat(f[0], 64)
		if err != nil || math.IsNaN(hz) || math.IsInf(hz, 0) {
			continue // a header, or other text
		}
		if len(f) < 2 {
			return nil, fmt.Errorf("roomeq: line %d: no level after %g Hz", n, hz)
		}
		db, err := strconv.ParseFloat(f[1], 64)
		if err != nil || math.IsNaN(db) || math.IsInf(db, 0) {
			return nil, fmt.Errorf("roomeq: line %d: %q is not a level in dB", n, f[1])
		}
		out = append(out, CurvePoint{Hz: hz, DB: db})
		lines = append(lines, n)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("roomeq: %v", err)
	}
	if err := validateCurve(out, func(i int) string { return fmt.Sprintf("line %d", lines[i]) }); err != nil {
		return nil, err
	}
	return out, nil
}

// curveTarget is the target a curve gives: the curve interpolated linearly in log frequency, held flat past its
// ends, less its mean over the reference band (taken in log frequency, so every octave counts alike), so that the
// reference band reads 0 dB as it does for the parametric target. The curve has been validated.
func curveTarget(c []CurvePoint, refLow, refHigh float64) func(float64) float64 {
	at := func(hz float64) float64 {
		i := sort.Search(len(c), func(i int) bool { return c[i].Hz >= hz })
		switch {
		case i == 0:
			return c[0].DB
		case i == len(c):
			return c[len(c)-1].DB
		}
		t := math.Log(hz/c[i-1].Hz) / math.Log(c[i].Hz/c[i-1].Hz)
		return c[i-1].DB*(1-t) + c[i].DB*t
	}
	// The curve is a straight line in log frequency between its points, so the mean is exact: the trapezoids
	// between the band's edges and every point inside it.
	knots := []float64{refLow}
	for _, pt := range c {
		if pt.Hz > refLow && pt.Hz < refHigh {
			knots = append(knots, pt.Hz)
		}
	}
	knots = append(knots, refHigh)
	area := 0.0
	for k := 1; k < len(knots); k++ {
		area += (at(knots[k-1]) + at(knots[k])) / 2 * math.Log2(knots[k]/knots[k-1])
	}
	mean := area / math.Log2(refHigh/refLow)
	return func(hz float64) float64 { return at(hz) - mean }
}

// targetFunc is Target for one set of settings, with a curve's reference mean worked out once.
func targetFunc(p Params) func(float64) float64 {
	tilt := func(hz float64) float64 {
		if p.TiltDBPerOct == 0 {
			return 0
		}
		return p.TiltDBPerOct * math.Log2(hz/math.Sqrt(p.RefLowHz*p.RefHighHz))
	}
	if len(p.Curve) > 0 {
		c := curveTarget(p.Curve, p.RefLowHz, p.RefHighHz)
		return func(hz float64) float64 { return c(hz) + tilt(hz) }
	}
	return func(hz float64) float64 {
		var t float64
		switch {
		case hz <= p.KneeHz:
			t = p.RoomGainDB
		case hz >= p.HighHz:
			t = 0
		default: // straight line in log frequency from the knee to the top of the range
			t = p.RoomGainDB * (1 - math.Log2(hz/p.KneeHz)/math.Log2(p.HighHz/p.KneeHz))
		}
		return t + tilt(hz)
	}
}

// Preset is a named target. One without Points is the parametric target with RoomGainDB below KneeHz; one with
// Points is that curve. Approx marks a curve built from a published description of the target (its stated levels and
// slopes) rather than digitised from its figure, which is not published as data.
type Preset struct {
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	Description string       `json:"description"`
	Approx      bool         `json:"approx"`
	Points      []CurvePoint `json:"points,omitempty"`
	RoomGainDB  float64      `json:"roomGainDb"` // parametric presets only
	KneeHz      float64      `json:"kneeHz,omitempty"`
}

// The published in-room targets exist as figures, not tables: the curves below are built from what their authors
// state in words and numbers, sampled every 1/6 octave from 20 Hz to 20 kHz. Levels are relative: the reference band
// sets the 0 dB.

// shelfDB is a shelf's level at hz: gainDB on the low side of centreHz (low) or the high side, half of it at
// centreHz, 0 dB on the other side; the transition is a logistic in octaves reaching 90 % one octave from the centre.
// The published targets state levels and turnover frequencies, not the transition's shape: this one is ours.
func shelfDB(hz, centreHz, gainDB float64, low bool) float64 {
	o := math.Log2(hz / centreHz) // octaves above the centre
	if !low {
		o = -o
	}
	return gainDB / (1 + math.Exp(math.Log(9)*o))
}

func sampled(f func(hz float64) float64) []CurvePoint {
	var pts []CurvePoint
	for i := 0; ; i++ {
		hz := 20 * math.Pow(2, float64(i)/6)
		if hz > 20000 {
			hz = 20000
		}
		pts = append(pts, CurvePoint{Hz: math.Round(hz*100) / 100, DB: math.Round(f(hz)*1000) / 1000})
		if hz == 20000 {
			return pts
		}
	}
}

var (
	// Olive, Welti & McMullin (2013), "Listener Preferences for In-Room Loudspeaker and Headphone Target Responses",
	// AES 135th Convention, paper 8994: on average the listeners preferred +6.6 dB of bass below 105 Hz and −2.4 dB
	// of treble above 2.5 kHz, relative to 1 kHz. Here: shelves of those levels centred there.
	harman2013 = sampled(func(hz float64) float64 { return shelfDB(hz, 105, 6.6, true) + shelfDB(hz, 2500, -2.4, false) })
	// Brüel & Kjær (1974), application note 17-197, the "optimum curve for hi-fi equipment measured in the listening
	// room": flat from 20 Hz to about 160 Hz, then a gradual, straight slope to about −6 dB at 20 kHz.
	bk1974 = sampled(func(hz float64) float64 {
		if hz <= 160 {
			return 0
		}
		return -6 * math.Log2(hz/160) / math.Log2(20000.0/160)
	})
	// Dolby's Atmos music room target: a +1 dB shelf below about 160 Hz, flat from 160 Hz to 1.6 kHz, −1.5 dB per
	// octave from 1.6 to 10 kHz, −3 dB per octave above. Here the shelf is centred on 160 Hz.
	dolbyMusic = sampled(func(hz float64) float64 {
		t := shelfDB(hz, 160, 1, true)
		if hz > 1600 {
			t -= 1.5 * math.Log2(math.Min(hz, 10000)/1600)
		}
		if hz > 10000 {
			t -= 3 * math.Log2(hz/10000)
		}
		return t
	})
)

// presetAliases are earlier ids, still accepted.
var presetAliases = map[string]string{"harman-like": "harman2013", "bk1974-like": "bk1974"}

// Presets are the targets offered by name: today's parametric target, flat, and three published in-room targets.
func Presets() []Preset {
	d := Defaults()
	return []Preset{
		{ID: "default", Name: "Default room gain", Description: fmt.Sprintf("+%g dB of room gain below %g Hz, tapering to 0 dB at the top of the range: the target used so far.", d.RoomGainDB, d.KneeHz),
			RoomGainDB: d.RoomGainDB, KneeHz: d.KneeHz},
		{ID: "flat", Name: "Flat", Description: "0 dB everywhere: no room gain.", KneeHz: d.KneeHz},
		{ID: "harman2013", Name: "Harman (Olive, Welti & McMullin 2013)", Approx: true, Points: harman2013,
			Description: "The listeners' preferred in-room response from Harman's 2013 study (AES paper 8994): +6.6 dB of bass below 105 Hz and −2.4 dB of treble above 2.5 kHz, relative to 1 kHz. Built from those published figures as shelves about an octave wide (the transitions' shape is ours); the paper's curve is a figure, not published as data."},
		{ID: "bk1974", Name: "B&K 1974", Approx: true, Points: bk1974,
			Description: "Brüel & Kjær's 1974 in-room curve (application note 17-197): flat to about 160 Hz, then a straight slope to about −6 dB at 20 kHz. Built from that published description; the original is a figure, not published as data."},
		{ID: "dolby-music", Name: "Dolby Atmos music room", Approx: true, Points: dolbyMusic,
			Description: "Dolby's Atmos music room target: +1 dB below about 160 Hz, flat to 1.6 kHz, −1.5 dB per octave to 10 kHz, −3 dB per octave above. Built from those published figures; the shelf's shape is ours."},
	}
}

// PresetIDs lists the presets' ids, for messages.
func PresetIDs() []string {
	var ids []string
	for _, pr := range Presets() {
		ids = append(ids, pr.ID)
	}
	return ids
}

// WithPreset is p aiming at the named preset: a curve preset sets Curve, a parametric one clears it and sets the
// room gain and knee.
func WithPreset(p Params, id string) (Params, error) {
	if now, ok := presetAliases[id]; ok {
		id = now
	}
	for _, pr := range Presets() {
		if pr.ID != id {
			continue
		}
		if pr.Points != nil {
			p.Curve = append([]CurvePoint(nil), pr.Points...)
		} else {
			p.Curve, p.RoomGainDB, p.KneeHz = nil, pr.RoomGainDB, pr.KneeHz
		}
		return p, nil
	}
	return p, errors.New("roomeq: no target " + strconv.Quote(id) + "; the presets are " + strings.Join(PresetIDs(), ", "))
}

// PresetByID is the preset named id (or an earlier alias of it).
func PresetByID(id string) (Preset, bool) {
	if now, ok := presetAliases[id]; ok {
		id = now
	}
	for _, pr := range Presets() {
		if pr.ID == id {
			return pr, true
		}
	}
	return Preset{}, false
}

// InferPreset reads which preset an EQ set was designed to from its name, for sets saved before sets recorded their
// target: Tune names a kept design "target <preset name> <time>" (the name's bracket left out), and people write
// "Harman-like" or "bk1974". A name that says nothing of a target says nothing; "default" and "flat" are too common
// as words to count without Tune's "target " in front.
func InferPreset(name string) (string, bool) {
	n := strings.ToLower(strings.TrimSpace(name))
	switch {
	case strings.Contains(n, "harman"):
		return "harman2013", true
	case strings.Contains(n, "b&k"), strings.Contains(n, "bk1974"), strings.Contains(n, "bk 1974"):
		return "bk1974", true
	case strings.Contains(n, "dolby"):
		return "dolby-music", true
	case strings.HasPrefix(n, "target default"):
		return "default", true
	case strings.HasPrefix(n, "target flat"):
		return "flat", true
	}
	return "", false
}
