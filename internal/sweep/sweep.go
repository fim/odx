// Package sweep generates the exponential (logarithmic) sine sweep a microphone measurement plays, its inverse
// filter, and (in analyse.go) recovers a linear impulse response and the harmonic distortion from a recording of it
// (Farina 2000, "Simultaneous measurement of impulse response and distortion with a swept-sine technique"). The
// sweep is Novak's synchronised variant (Novak et al. 2015): its rate L is rounded so f1·L is a whole number, which
// starts every harmonic in phase with the fundamental and puts harmonic n's impulse exactly L·ln(n) before the
// linear one.
//
// Everything is defined in continuous time by From, To and the rate L, so the same parameters describe the sweep at
// any sample rate: a file generated at 48 kHz and recorded at 44.1 kHz is analysed against the sweep regenerated at
// 44.1 kHz.
package sweep

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/fim/odx/internal/dsp"
)

// Params describes a stimulus: [Silence][marker, MarkerGap if Marker][sweep][Tail]. Times are in seconds.
type Params struct {
	FS      int     `json:"fs"`      // sample rate of the generated file
	From    float64 `json:"from"`    // f1, Hz
	To      float64 `json:"to"`      // f2, Hz
	Seconds float64 `json:"seconds"` // requested sweep length; Duration() is the synchronised length actually used
	FadeIn  float64 `json:"fadeIn"`  // raised-cosine fade at the start of the sweep
	FadeOut float64 `json:"fadeOut"` // and at its end
	Silence float64 `json:"silence"` // before the marker (or the sweep)
	Tail    float64 `json:"tail"`    // after the sweep, so the room's decay is inside the file
	LevelDB float64 `json:"levelDb"` // peak level of the sweep, dBFS
	Marker  bool    `json:"marker"`  // a short chirp before the sweep, which the analysis finds first
}

// Rates a sweep may be generated at.
var Rates = []int{44100, 48000, 88200, 96000}

// The parameters' limits, which Params.Validate enforces (and the MCP schema publishes). From, Seconds and the fades
// are also bound to each other: see Validate.
const (
	MinFromHz   = 1
	MaxFromHz   = 1000
	MinSeconds  = 1
	MaxSeconds  = 30
	MinLevelDB  = -60
	MaxLevelDB  = 0
	MaxSilenceS = 5
	MaxTailS    = 10
)

const (
	// MarkerGap is the silence between the marker and the sweep: long enough for the room to swallow the marker
	// before the sweep starts.
	MarkerGap = 0.5
	// markerSeconds, markerLow and markerHigh define the marker: a Hann-tapered linear chirp, broadband enough for
	// a sharp correlation peak, high enough to spare a woofer, short enough to be a click to the ear.
	markerSeconds = 0.03
	markerLow     = 500.0
	markerHigh    = 8000.0
)

// Defaults is a 5 s 20 Hz–20 kHz sweep at 48 kHz, −6 dBFS, with half a second of silence before and a second after.
func Defaults() Params {
	return Params{FS: 48000, From: 20, To: 20000, Seconds: 5, FadeIn: 0.05, FadeOut: 0.02, Silence: 0.5, Tail: 1, LevelDB: -6}
}

// Validate refuses parameters that do not make a usable measurement.
func (p Params) Validate() error {
	okRate := false
	for _, r := range Rates {
		okRate = okRate || p.FS == r
	}
	finite := func(v ...float64) bool {
		for _, x := range v {
			if math.IsNaN(x) || math.IsInf(x, 0) {
				return false
			}
		}
		return true
	}
	switch {
	case !okRate:
		return fmt.Errorf("sweep: sample rate %d is not one of %v", p.FS, Rates)
	case !finite(p.From, p.To, p.Seconds, p.FadeIn, p.FadeOut, p.Silence, p.Tail, p.LevelDB):
		return errors.New("sweep: parameters must be finite numbers")
	case p.From < MinFromHz || p.From > MaxFromHz:
		return fmt.Errorf("sweep: start frequency %g Hz is outside %d–%d Hz", p.From, MinFromHz, MaxFromHz)
	case p.To > float64(p.FS)/2:
		return fmt.Errorf("sweep: end frequency %g Hz is above half the sample rate (%d Hz)", p.To, p.FS/2)
	case p.To < 4*p.From:
		return fmt.Errorf("sweep: %g–%g Hz is less than two octaves", p.From, p.To)
	case p.Seconds < MinSeconds || p.Seconds > MaxSeconds:
		return fmt.Errorf("sweep: length %g s is outside %d–%d s", p.Seconds, MinSeconds, MaxSeconds)
	case math.Abs(p.Duration()-p.Seconds) > math.Max(0.5, p.Seconds/4):
		// f1·L is rounded to a whole number of at least 1, so a very low start moves the length far from the request.
		return fmt.Errorf("sweep: from %g Hz a synchronised sweep cannot last %g s (it would be %.1f s); start higher or change the length", p.From, p.Seconds, p.Duration())
	case p.LevelDB > MaxLevelDB || p.LevelDB < MinLevelDB:
		return fmt.Errorf("sweep: level %g dBFS is outside −60–0", p.LevelDB)
	case p.FadeIn < 0 || p.FadeOut < 0 || p.FadeIn+p.FadeOut > p.Seconds/4:
		return errors.New("sweep: the fades must be positive and together at most a quarter of the sweep")
	case p.Silence < 0 || p.Silence > MaxSilenceS:
		return fmt.Errorf("sweep: leading silence %g s is outside 0–%d s", p.Silence, MaxSilenceS)
	case p.Tail < 0 || p.Tail > MaxTailS:
		return fmt.Errorf("sweep: trailing silence %g s is outside 0–%d s", p.Tail, MaxTailS)
	}
	return nil
}

// Rate is the synchronised sweep rate L in seconds: the time the sweep takes to rise by a factor e. f1·L is a whole
// number (at least 1), which is what synchronises the harmonics.
func (p Params) Rate() float64 {
	k := math.Max(1, math.Round(p.From*p.Seconds/math.Log(p.To/p.From)))
	return k / p.From
}

// Duration is the length of the synchronised sweep, L·ln(f2/f1), which differs from Seconds by the rounding of L.
func (p Params) Duration() float64 { return p.Rate() * math.Log(p.To/p.From) }

// HarmonicDelay is how far before the linear impulse harmonic n's impulse appears after deconvolution, in seconds.
func (p Params) HarmonicDelay(n int) float64 { return p.Rate() * math.Log(float64(n)) }

func (p Params) samples(sec float64) int { return int(math.Round(sec * float64(p.FS))) }

// Sweep is the sweep alone: x(t) = A·sin(2π·f1·L·(exp(t/L) − 1)) with raised-cosine fades.
func (p Params) Sweep() []float64 {
	l := p.Rate()
	n := p.samples(p.Duration())
	a := math.Pow(10, p.LevelDB/20)
	x := make([]float64, n)
	for i := range x {
		t := float64(i) / float64(p.FS)
		// f1·L is whole, so dropping the "−1" changes nothing but rounding; keeping it starts the phase at exactly 0.
		x[i] = a * math.Sin(2*math.Pi*p.From*l*math.Expm1(t/l))
	}
	fade(x, p.samples(p.FadeIn), p.samples(p.FadeOut))
	return x
}

// fade applies raised-cosine fades of in and out samples to the ends of x.
func fade(x []float64, in, out int) {
	for i := 0; i < in && i < len(x); i++ {
		x[i] *= 0.5 * (1 - math.Cos(math.Pi*float64(i)/float64(in)))
	}
	for i := 0; i < out && i < len(x); i++ {
		x[len(x)-1-i] *= 0.5 * (1 - math.Cos(math.Pi*float64(i)/float64(out)))
	}
}

// MarkerSignal is the marker chirp at the sweep's level.
func (p Params) MarkerSignal() []float64 {
	n := p.samples(markerSeconds)
	a := math.Pow(10, p.LevelDB/20)
	x := make([]float64, n)
	k := (markerHigh - markerLow) / markerSeconds
	for i := range x {
		t := float64(i) / float64(p.FS)
		w := 0.5 * (1 - math.Cos(2*math.Pi*float64(i)/float64(n-1)))
		x[i] = a * w * math.Sin(2*math.Pi*(markerLow*t+k*t*t/2))
	}
	return x
}

// MarkerStart is the marker's first sample in the stimulus (meaningful only with Marker set).
func (p Params) MarkerStart() int { return p.samples(p.Silence) }

// SweepStart is the sweep's first sample in the stimulus.
func (p Params) SweepStart() int {
	s := p.samples(p.Silence)
	if p.Marker {
		s += p.samples(markerSeconds) + p.samples(MarkerGap)
	}
	return s
}

// Stimulus is the whole file: silence, the marker if asked for, the sweep, and the tail.
func (p Params) Stimulus() []float64 {
	sw := p.Sweep()
	start := p.SweepStart()
	out := make([]float64, start+len(sw)+p.samples(p.Tail))
	if p.Marker {
		copy(out[p.MarkerStart():], p.MarkerSignal())
	}
	copy(out[start:], sw)
	return out
}

// Inverse is Farina's inverse filter: the sweep reversed in time with its amplitude falling 6 dB per octave towards
// the low end (exp((t−T)/L) of the forward sweep's time, which is f(t)/f2), so the pink sweep becomes white, scaled so Convolve(Sweep(),
// Inverse()) is a unit impulse at len(Sweep())−1, flat over the sweep's band. The scale includes 1/A, so a
// recording deconvolved by it is in recorded full scale per full scale played, whatever the sweep's level.
func (p Params) Inverse() []float64 {
	x := p.Sweep()
	inv := p.farina(x)
	// Normalise on the mid-band magnitude of sweep * inverse: the log mean from two octaves above f1 to two below f2,
	// or the band's geometric centre for a sweep too narrow for that.
	y := Convolve(x, inv)
	n := dsp.NextPow2(len(y))
	buf := make([]complex128, n)
	for i, v := range y {
		buf[i] = complex(v, 0)
	}
	dsp.FFT(buf)
	bin := func(f float64) float64 { return f / float64(p.FS) * float64(n) }
	k0, k1 := int(math.Ceil(bin(p.From*4))), int(math.Floor(bin(p.To/4)))
	if k0 > k1 {
		k0 = int(math.Round(bin(math.Sqrt(p.From * p.To))))
		k1 = k0
	}
	var sum float64
	for k := k0; k <= k1; k++ {
		sum += math.Log(abs(buf[k]))
	}
	g := math.Exp(sum / float64(k1-k0+1))
	for i := range inv {
		inv[i] /= g
	}
	return inv
}

// farina is the unscaled inverse of the sweep x: reversed, with exp((t−T)/L) of the forward time.
func (p Params) farina(x []float64) []float64 {
	l := p.Rate()
	inv := make([]float64, len(x))
	end := float64(len(x)-1) / float64(p.FS)
	for i := range inv {
		j := len(x) - 1 - i
		inv[i] = x[j] * math.Exp((float64(j)/float64(p.FS)-end)/l) // f(t_j)/f2: the reversed sweep's highs stay
	}
	return inv
}

// Stereo is the stimulus as a two-channel file: ch "L" or "R" puts it on that side and leaves the other silent;
// "", "LR" or "both" (any case) on both. label names the choice ("L", "R" or "LR").
func (p Params) Stereo(ch string) (chans [][]float64, label string, err error) {
	s := p.Stimulus()
	silent := make([]float64, len(s))
	switch strings.ToUpper(ch) {
	case "L":
		return [][]float64{s, silent}, "L", nil
	case "R":
		return [][]float64{silent, s}, "R", nil
	case "", "LR", "BOTH":
		return [][]float64{s, s}, "LR", nil
	}
	return nil, "", fmt.Errorf("sweep: channel %q is not L, R or LR", ch)
}

func abs(c complex128) float64 { return math.Hypot(real(c), imag(c)) }

// Convolve is the full linear convolution of a and b (length len(a)+len(b)−1) by FFT; nil if either is empty.
func Convolve(a, b []float64) []float64 { return dsp.Convolve(a, b) }
