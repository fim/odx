// Package miccal reads microphone calibration files (miniDSP UMIK-1 and REW style) and removes the microphone's
// response from a measured impulse.
//
// A file is "freq dB [phase]" lines, separated by spaces, tabs or commas, frequencies rising. Lines that are not
// numbers before the first data line are comments (REW's "*" lines, miniDSP's quoted header); miniDSP's header
// `"Sens Factor =-1.378dB, SERNO: 7012345"` (UMIK-2 adds `AGain =18dB`) gives the sensitivity and serial number.
// The 0° and 90° files differ only in their numbers: which one applies is the caller's choice.
//
// The correction is minimum phase. Calibration files carry magnitude only (a phase column, when present, is
// ignored), and a capsule's deviation from flat is, to a good approximation, a minimum-phase response: its phase
// error is the one its magnitude implies. Undoing it with the minimum-phase inverse therefore removes the
// capsule's phase error as well, keeps the impulse causal and leaves the peak where it was. A zero-phase
// correction would add pre-ringing; a magnitude-only one cannot be applied to an impulse at all.
package miccal

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/fim/odx/internal/dsp"
)

// Point is one calibration value: the microphone reads DB too loud at Hz.
type Point struct {
	Hz float64 `json:"hz"`
	DB float64 `json:"db"`
}

// Cal is a parsed calibration file.
type Cal struct {
	SensFactorDB *float64 `json:"sensFactorDb,omitempty"`
	AGainDB      *float64 `json:"aGainDb,omitempty"`
	Serial       string   `json:"serial,omitempty"`
	Points       []Point  `json:"points"`
}

const (
	maxPoints = 20000
	maxAbsDB  = 40 // no real microphone deviates this far; a larger value is a wrong column or a wrong file
	// umikDBFSAt94 is the UMIK-1's nominal sensitivity, −18 dBFS for 94 dB SPL at 1 kHz with the computer's input
	// gain at maximum; the file's Sens Factor is taken as this unit's deviation from it. This is the miniDSP
	// figure as widely quoted; it has not been checked against a sound level meter here.
	umikDBFSAt94 = -18.0
)

var (
	sensRe   = regexp.MustCompile(`(?i)sens\s*factor\s*=\s*([-+]?(?:\d+\.?\d*|\.\d+))\s*db`)
	againRe  = regexp.MustCompile(`(?i)again\s*=\s*([-+]?(?:\d+\.?\d*|\.\d+))\s*db`)
	serialRe = regexp.MustCompile(`(?i)serno\s*:\s*([A-Za-z0-9-]+)`)
)

// Parse reads a calibration file.
func Parse(text string) (*Cal, error) {
	c := &Cal{}
	lines := strings.Split(strings.ReplaceAll(text, "\r", "\n"), "\n")
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if m := sensRe.FindStringSubmatch(line); m != nil {
			v, _ := strconv.ParseFloat(m[1], 64)
			c.SensFactorDB = &v
			if m := againRe.FindStringSubmatch(line); m != nil {
				g, _ := strconv.ParseFloat(m[1], 64)
				c.AGainDB = &g
			}
			if m := serialRe.FindStringSubmatch(line); m != nil {
				c.Serial = m[1]
			}
			continue
		}
		fields := strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' || r == ',' || r == ';' })
		var f, db float64
		var err error
		if len(fields) >= 2 {
			f, err = strconv.ParseFloat(fields[0], 64)
			if err == nil {
				db, err = strconv.ParseFloat(fields[1], 64)
			}
		} else {
			err = errors.New("short")
		}
		if err != nil {
			if len(c.Points) == 0 {
				continue // a comment or header before the data
			}
			return nil, fmt.Errorf("miccal: line %d is not \"frequency dB\": %q", i+1, line)
		}
		switch {
		case math.IsNaN(f) || math.IsInf(f, 0) || math.IsNaN(db) || math.IsInf(db, 0):
			return nil, fmt.Errorf("miccal: line %d is not a finite number", i+1)
		case f <= 0:
			return nil, fmt.Errorf("miccal: line %d: frequency %g Hz", i+1, f)
		case math.Abs(db) > maxAbsDB:
			return nil, fmt.Errorf("miccal: line %d: %g dB is not a microphone deviation", i+1, db)
		case len(c.Points) > 0 && f <= c.Points[len(c.Points)-1].Hz:
			return nil, fmt.Errorf("miccal: line %d: frequencies must rise (%g after %g)", i+1, f, c.Points[len(c.Points)-1].Hz)
		case len(c.Points) == maxPoints:
			return nil, fmt.Errorf("miccal: more than %d points", maxPoints)
		}
		c.Points = append(c.Points, Point{Hz: f, DB: db})
	}
	if len(c.Points) < 2 {
		return nil, errors.New("miccal: no calibration data (want \"frequency dB\" lines)")
	}
	return c, nil
}

// DBAt is the calibration at f, interpolated linearly on log frequency and held flat beyond the file's ends.
func (c *Cal) DBAt(f float64) float64 {
	p := c.Points
	if f <= p[0].Hz {
		return p[0].DB
	}
	if f >= p[len(p)-1].Hz {
		return p[len(p)-1].DB
	}
	i := sort.Search(len(p), func(i int) bool { return p[i].Hz >= f })
	a, b := p[i-1], p[i]
	t := math.Log(f/a.Hz) / math.Log(b.Hz/a.Hz)
	return a.DB + t*(b.DB-a.DB)
}

// FullScaleSPL is the SPL that reads 0 dBFS, from the file's sensitivity: 94 − (umikDBFSAt94 + Sens Factor). False
// when the file has no Sens Factor.
func (c *Cal) FullScaleSPL() (float64, bool) {
	if c.SensFactorDB == nil {
		return 0, false
	}
	return 94 - (umikDBFSAt94 + *c.SensFactorDB), true
}

// Correct returns h with the microphone's response removed by its minimum-phase inverse, same length as h.
func (c *Cal) Correct(h []float64, fs int) []float64 {
	// Long enough that neither the impulse nor the correction's own decay wraps around, and that the cepstrum
	// does not alias.
	n := dsp.NextPow2(max(65536, 4*len(h)))
	corr := c.minimumPhaseInverse(n, fs)
	buf := make([]complex128, n)
	for i, v := range h {
		buf[i] = complex(v, 0)
	}
	dsp.FFT(buf)
	for i := range buf {
		buf[i] *= corr[i]
	}
	dsp.IFFT(buf)
	out := make([]float64, len(h))
	for i := range out {
		out[i] = real(buf[i])
	}
	return out
}

// minimumPhaseInverse is the n-point spectrum of the minimum-phase filter whose magnitude is −DBAt(f), by the
// folded real cepstrum (Oppenheim & Schafer §5.6).
func (c *Cal) minimumPhaseInverse(n, fs int) []complex128 {
	mag := make([]float64, n/2+1)
	for k := range mag {
		mag[k] = math.Pow(10, -c.DBAt(float64(k)*float64(fs)/float64(n))/20) // the correction's magnitude
	}
	return dsp.MinimumPhase(mag, n)
}
