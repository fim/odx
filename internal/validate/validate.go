// Package validate checks a room after its fix (a speaker correction and/or room EQ is installed) against what the
// fix was meant to do, from microphone measurements taken afterwards: the measured response per third octave against
// the room-EQ target and tolerance bands, against the predicted response, left against right, and the corrected
// speaker's step response for pre-ringing. It works on magnitude curves and impulses the gateway has already
// prepared; nothing here reads measurements or talks to the unit.
//
// It also owns the vocabulary a measurement's context uses (its purpose and its free-text tag), so the gateway, the
// CLI and the MCP schemas share one definition.
package validate

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Purposes a measurement is taken for.
const (
	// Design measurements are what a correction or room EQ is designed from.
	Design = "design"
	// Validation measurements are taken after the fix is installed, to check it.
	Validation = "validation"
)

// Purposes lists the valid purposes.
var Purposes = []string{Design, Validation}

// CheckPurpose accepts Design or Validation.
func CheckPurpose(p string) error {
	if p != Design && p != Validation {
		return fmt.Errorf("purpose must be %q or %q", Design, Validation)
	}
	return nil
}

// Subjects: what a measurement measured, as the Measure page asks it ("what are you measuring?"). Optional; older
// measurements and imports have none and the pages infer it from the output and the name.
const (
	// Speaker is a whole speaker from about 1 m, mic between the midrange and the tweeter: speaker correction.
	Speaker = "speaker"
	// Driver is one driver near-field, a few cm away: crossover checks.
	Driver = "driver"
	// Seat is the listening position, both sides, often several mic positions averaged: room EQ and validation.
	Seat = "seat"
)

// Subjects lists the valid subjects.
var Subjects = []string{Speaker, Driver, Seat}

// CheckSubject accepts "" (not said) or one of Subjects.
func CheckSubject(s string) error {
	if s != "" && s != Speaker && s != Driver && s != Seat {
		return fmt.Errorf("subject must be %q, %q or %q", Speaker, Driver, Seat)
	}
	return nil
}

// MaxTagLen bounds a measurement's tag, in characters. A compare session's ID fits many times over.
const MaxTagLen = 128

// MaxSessionGapMin bounds the pause, in minutes, that starts a new measurement session (a week).
const MaxSessionGapMin = 7 * 24 * 60

// CleanTag trims a tag and checks it: at most MaxTagLen characters, valid UTF-8, no control characters. Empty is
// no tag.
func CleanTag(s string) (string, error) {
	t := strings.TrimSpace(s)
	switch {
	case !utf8.ValidString(t):
		return "", errors.New("the tag is not valid UTF-8")
	case utf8.RuneCountInString(t) > MaxTagLen:
		return "", fmt.Errorf("the tag is longer than %d characters", MaxTagLen)
	case strings.IndexFunc(t, unicode.IsControl) >= 0:
		return "", errors.New("the tag must not contain control characters")
	}
	return t, nil
}

// Tolerance is how far the measured response may stray from the target, ±DB, for third-octave bands centred from
// LowHz up to HighHz (below HighHz, except that the last range includes it).
type Tolerance struct {
	LowHz  float64 `json:"lowHz"`
	HighHz float64 `json:"highHz"`
	DB     float64 `json:"db"`
}

// The limits CheckTolerances enforces (and the MCP schema publishes).
const (
	MinHz          = 10
	MaxHz          = 20000
	MaxToleranceDB = 20
	MaxTolerances  = 8
)

// DefaultTolerances is the range a check is scored on: the room EQ's own, 25–500 Hz (Tune designs room EQ up to
// 500 Hz), at ±3 dB per third octave. Above it the seat hears the speakers and the room's reflections (side-wall
// comb notches), which room EQ does not change; until 2026-11-11 the default also held 200 Hz–10 kHz to ±2 dB, which
// a well-set-up room at the seat rarely meets, so most checks read 50–80 % whatever the EQ did.
func DefaultTolerances() []Tolerance {
	return []Tolerance{{25, 500, 3}}
}

// DefaultFullTolerances is the full range a report shows beside the scored one: 20 Hz–20 kHz, ±3 dB to 500 Hz, ±4 dB
// to 10 kHz and ±6 dB above (where a seat measurement depends on the mic's aim and position most).
func DefaultFullTolerances() []Tolerance {
	return []Tolerance{{20, 500, 3}, {500, 10000, 4}, {10000, 20000, 6}}
}

// hzText writes a frequency the way the summary does: "500 Hz", "10 kHz", "3.15 kHz".
func hzText(hz float64) string {
	if hz >= 1000 {
		return fmt.Sprintf("%g kHz", hz/1000)
	}
	return fmt.Sprintf("%g Hz", hz)
}

// SpanText is the frequencies the ranges cover: "25–500 Hz", "20 Hz–20 kHz".
func SpanText(ts []Tolerance) string {
	if len(ts) == 0 {
		return ""
	}
	lo, hi := ts[0].LowHz, ts[len(ts)-1].HighHz
	if hi < 1000 {
		return fmt.Sprintf("%g–%g Hz", lo, hi)
	}
	return hzText(lo) + "–" + hzText(hi)
}

// LimitText is the tolerance the ranges allow: "±3 dB" when they agree, else "±3 dB to 500 Hz, ±4 dB to 10 kHz".
func LimitText(ts []Tolerance) string {
	same := true
	for _, t := range ts {
		same = same && t.DB == ts[0].DB
	}
	if same && len(ts) > 0 {
		return fmt.Sprintf("±%g dB", ts[0].DB)
	}
	parts := make([]string, len(ts))
	for i, t := range ts {
		parts[i] = fmt.Sprintf("±%g dB to %s", t.DB, hzText(t.HighHz))
	}
	return strings.Join(parts, ", ")
}

// CheckTolerances checks each range (MinHz ≤ low < high ≤ MaxHz, 0 < dB ≤ MaxToleranceDB) and that the ranges
// ascend without overlapping.
func CheckTolerances(ts []Tolerance) error {
	if len(ts) == 0 || len(ts) > MaxTolerances {
		return fmt.Errorf("give 1 to %d tolerance ranges", MaxTolerances)
	}
	for i, t := range ts {
		switch {
		case !(t.LowHz >= MinHz && t.HighHz > t.LowHz && t.HighHz <= MaxHz):
			return fmt.Errorf("tolerance range %g–%g Hz must run upwards within %d–%d Hz", t.LowHz, t.HighHz, MinHz, MaxHz)
		case !(t.DB > 0 && t.DB <= MaxToleranceDB):
			return fmt.Errorf("tolerance ±%g dB must be above 0 and at most %d dB", t.DB, MaxToleranceDB)
		case i > 0 && t.LowHz < ts[i-1].HighHz:
			return fmt.Errorf("tolerance ranges must ascend without overlapping (%g Hz starts inside the range before it)", t.LowHz)
		}
	}
	return nil
}

// ParseTolerances reads "LOW-HIGH:DB" ranges separated by commas, e.g. "30-200:3,200-10000:2".
func ParseTolerances(s string) ([]Tolerance, error) {
	var out []Tolerance
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		rng, db, ok := strings.Cut(part, ":")
		lo, hi, ok2 := strings.Cut(rng, "-")
		if !ok || !ok2 {
			return nil, fmt.Errorf("tolerance %q is not LOW-HIGH:DB", part)
		}
		var t Tolerance
		var err1, err2, err3 error
		t.LowHz, err1 = strconv.ParseFloat(strings.TrimSpace(lo), 64)
		t.HighHz, err2 = strconv.ParseFloat(strings.TrimSpace(hi), 64)
		t.DB, err3 = strconv.ParseFloat(strings.TrimSpace(db), 64)
		if err := errors.Join(err1, err2, err3); err != nil {
			return nil, fmt.Errorf("tolerance %q is not LOW-HIGH:DB", part)
		}
		out = append(out, t)
	}
	if err := CheckTolerances(out); err != nil {
		return nil, err
	}
	return out, nil
}

// FormatTolerances writes ranges the way ParseTolerances reads them.
func FormatTolerances(ts []Tolerance) string {
	parts := make([]string, len(ts))
	for i, t := range ts {
		parts[i] = fmt.Sprintf("%g-%g:%g", t.LowHz, t.HighHz, t.DB)
	}
	return strings.Join(parts, ",")
}

// nominal are the third-octave centres (IEC 61260) a report names its bands by.
var nominal = []float64{25, 31.5, 40, 50, 63, 80, 100, 125, 160, 200, 250, 315, 400, 500, 630, 800, 1000, 1250, 1600,
	2000, 2500, 3150, 4000, 5000, 6300, 8000, 10000, 12500, 16000, 20000}

// Band is one third octave a report checks: its nominal centre, its edges (about the exact base-2 centre the nominal
// stands for, as internal/analysis's decay bands) and the tolerance that applies to it.
type Band struct {
	Hz          float64 `json:"hz"`
	LowHz       float64 `json:"lowHz"`
	HighHz      float64 `json:"highHz"`
	ToleranceDB float64 `json:"toleranceDb"`
}

// Bands lists the third octaves whose centres fall inside the tolerance ranges.
func Bands(ts []Tolerance) []Band {
	var out []Band
	for _, c := range nominal {
		exact := 1000 * math.Pow(2, math.Round(math.Log2(c/1000)*3)/3)
		for i, t := range ts {
			last := i == len(ts)-1
			if c >= t.LowHz && (c < t.HighHz || last && c <= t.HighHz) {
				out = append(out, Band{Hz: c, LowHz: exact * math.Pow(2, -1.0/6), HighHz: exact * math.Pow(2, 1.0/6), ToleranceDB: t.DB})
				break
			}
		}
	}
	return out
}

// Curve is a magnitude response in dB on ascending frequencies.
type Curve struct {
	Hz []float64 `json:"hz"`
	DB []float64 `json:"db"`
}

// mean is the curve's mean level in dB over lo..hi, less f there (nil: nothing subtracted); with no point inside,
// the level interpolated (in log frequency) at the band's geometric centre.
func (c Curve) mean(lo, hi float64, f func(float64) float64) float64 {
	sub := func(hz float64) float64 {
		if f == nil {
			return 0
		}
		return f(hz)
	}
	sum, n := 0.0, 0
	for i, hz := range c.Hz {
		if hz >= lo && hz <= hi {
			sum += c.DB[i] - sub(hz)
			n++
		}
	}
	if n > 0 {
		return sum / float64(n)
	}
	mid := math.Sqrt(lo * hi)
	return c.at(mid) - sub(mid)
}

// at interpolates the curve in log frequency, held flat past its ends.
func (c Curve) at(hz float64) float64 {
	n := len(c.Hz)
	if n == 0 {
		return math.NaN()
	}
	i := sort.SearchFloat64s(c.Hz, hz)
	switch {
	case i == 0:
		return c.DB[0]
	case i >= n:
		return c.DB[n-1]
	}
	t := math.Log(hz/c.Hz[i-1]) / math.Log(c.Hz[i]/c.Hz[i-1])
	return c.DB[i-1]*(1-t) + c.DB[i]*t
}

// BandResult is one band of the measured response against the target, and against the prediction when there is one.
type BandResult struct {
	Band
	MeasuredDB  float64 `json:"measuredDb"`  // mean level over the band, relative to the reference level
	TargetDB    float64 `json:"targetDb"`    // the target's mean over the band
	DeviationDB float64 `json:"deviationDb"` // measured − target
	Pass        bool    `json:"pass"`        // |deviation| ≤ tolerance
	// PredictedDB is the prediction's mean over the band; ErrorDB is measured − predicted.
	PredictedDB *float64 `json:"predictedDb,omitempty"`
	ErrorDB     *float64 `json:"errorDb,omitempty"`
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

// Compare reads measured (and predicted, if not nil) per third octave against target, all relative to the same
// reference level, with ts deciding which bands are checked and how strictly.
func Compare(measured Curve, target func(hz float64) float64, ts []Tolerance, predicted *Curve) []BandResult {
	out := []BandResult{}
	for _, b := range Bands(ts) {
		r := BandResult{Band: b}
		r.MeasuredDB = round2(measured.mean(b.LowHz, b.HighHz, nil))
		r.DeviationDB = round2(measured.mean(b.LowHz, b.HighHz, target))
		r.TargetDB = round2(r.MeasuredDB - r.DeviationDB)
		r.Pass = math.Abs(r.DeviationDB) <= b.ToleranceDB
		if predicted != nil {
			p := round2(predicted.mean(b.LowHz, b.HighHz, nil))
			e := round2(measured.mean(b.LowHz, b.HighHz, nil) - predicted.mean(b.LowHz, b.HighHz, nil))
			r.PredictedDB, r.ErrorDB = &p, &e
		}
		out = append(out, r)
	}
	return out
}

// LRBand is the difference between the left and right responses over one band.
type LRBand struct {
	Hz          float64 `json:"hz"`
	DiffDB      float64 `json:"diffDb"` // left − right
	ToleranceDB float64 `json:"toleranceDb"`
	Pass        bool    `json:"pass"`
}

// LeftRight compares the two sides per third octave, both on the same absolute scale; the tolerance of each band
// applies to their difference.
func LeftRight(l, r Curve, ts []Tolerance) []LRBand {
	out := []LRBand{}
	for _, b := range Bands(ts) {
		d := round2(l.mean(b.LowHz, b.HighHz, nil) - r.mean(b.LowHz, b.HighHz, nil))
		out = append(out, LRBand{Hz: b.Hz, DiffDB: d, ToleranceDB: b.ToleranceDB, Pass: math.Abs(d) <= b.ToleranceDB})
	}
	return out
}
