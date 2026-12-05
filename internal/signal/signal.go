// Package signal generates the steady test signals the gateway serves for the streamer to play: band-limited pink
// noise and a sine tone. (The measurement sweep is internal/sweep's.) Both are deterministic: the same parameters
// always give the same file, so a recording can be compared against a regenerated copy.
package signal

import (
	"fmt"
	"math"
	"math/rand/v2"
	"strings"

	"github.com/fim/odx/internal/dsp"
)

// Limits the parameters are checked against.
const (
	MinSeconds = 1
	MaxSeconds = 120
	MinLevelDB = -60
	// MaxNoiseLevelDB is the loudest pink noise, as RMS dBFS. Gaussian noise peaks about 14 dB above its RMS over a
	// minute, so −18 dBFS RMS keeps every sample below full scale with room to spare.
	MaxNoiseLevelDB = -18
	// MaxToneLevelDB is the loudest tone, as peak dBFS.
	MaxToneLevelDB = -6
	fadeSeconds    = 0.02
)

// Rates a signal may be generated at.
var Rates = []int{44100, 48000, 88200, 96000}

func checkCommon(fs int, seconds, level, maxLevel float64) error {
	okRate := false
	for _, r := range Rates {
		okRate = okRate || r == fs
	}
	switch {
	case !okRate:
		return fmt.Errorf("signal: sample rate %d is not one of %v", fs, Rates)
	case !(seconds >= MinSeconds && seconds <= MaxSeconds):
		return fmt.Errorf("signal: length %g s is outside %d–%d s", seconds, MinSeconds, MaxSeconds)
	case !(level >= MinLevelDB && level <= maxLevel):
		return fmt.Errorf("signal: level %g dBFS is outside %d to %g dBFS", level, MinLevelDB, maxLevel)
	}
	return nil
}

// Noise is pink noise (equal power per octave) between From and To Hz at LevelDB RMS dBFS.
type Noise struct {
	FS      int     `json:"fs"`
	Seconds float64 `json:"seconds"`
	LevelDB float64 `json:"levelDb"` // RMS, dBFS
	From    float64 `json:"from"`
	To      float64 `json:"to"`
}

// DefaultNoise is 30 s of 20 Hz–20 kHz pink noise at −20 dBFS RMS, 48 kHz.
func DefaultNoise() Noise { return Noise{FS: 48000, Seconds: 30, LevelDB: -20, From: 20, To: 20000} }

// Validate refuses parameters that do not make a usable signal.
func (p Noise) Validate() error {
	if err := checkCommon(p.FS, p.Seconds, p.LevelDB, MaxNoiseLevelDB); err != nil {
		return err
	}
	if !(p.From >= 10 && p.To > 2*p.From && p.To <= float64(p.FS)/2) {
		return fmt.Errorf("signal: band %g–%g Hz must span an octave, from 10 Hz up to half the sample rate", p.From, p.To)
	}
	return nil
}

// Samples is the noise, shaped in the frequency domain: random phases, magnitude ∝ 1/√f inside the band and zero
// outside, scaled to the RMS level, with 20 ms raised-cosine fades.
func (p Noise) Samples() []float64 {
	n := int(math.Round(p.Seconds * float64(p.FS)))
	size := dsp.NextPow2(n)
	rng := rand.New(rand.NewPCG(0x6465_7178, uint64(p.FS))) // "deqx": a fixed seed, so the file is reproducible
	spec := make([]complex128, size)
	for k := 1; k < size/2; k++ {
		f := float64(k) * float64(p.FS) / float64(size)
		if f < p.From || f > p.To {
			continue
		}
		mag := 1 / math.Sqrt(f)
		ph := 2 * math.Pi * rng.Float64()
		spec[k] = complex(mag*math.Cos(ph), mag*math.Sin(ph))
		spec[size-k] = complex(real(spec[k]), -imag(spec[k]))
	}
	dsp.IFFT(spec)
	x := make([]float64, n)
	var sum float64
	for i := range x {
		x[i] = real(spec[i])
		sum += x[i] * x[i]
	}
	g := math.Pow(10, p.LevelDB/20) / math.Sqrt(sum/float64(n))
	for i := range x {
		x[i] *= g
	}
	fade(x, int(fadeSeconds*float64(p.FS)))
	return x
}

// Tone is a sine at Hz with its peak at LevelDB dBFS.
type Tone struct {
	FS      int     `json:"fs"`
	Hz      float64 `json:"hz"`
	Seconds float64 `json:"seconds"`
	LevelDB float64 `json:"levelDb"` // peak, dBFS
}

// DefaultTone is 10 s of 1 kHz at −20 dBFS, 48 kHz.
func DefaultTone() Tone { return Tone{FS: 48000, Hz: 1000, Seconds: 10, LevelDB: -20} }

// Validate refuses parameters that do not make a usable signal.
func (p Tone) Validate() error {
	if err := checkCommon(p.FS, p.Seconds, p.LevelDB, MaxToneLevelDB); err != nil {
		return err
	}
	if !(p.Hz >= 10 && p.Hz < 0.45*float64(p.FS)) {
		return fmt.Errorf("signal: tone %g Hz must be from 10 Hz to 0.45 × the sample rate", p.Hz)
	}
	return nil
}

// Samples is the tone with 20 ms raised-cosine fades.
func (p Tone) Samples() []float64 {
	n := int(math.Round(p.Seconds * float64(p.FS)))
	a := math.Pow(10, p.LevelDB/20)
	x := make([]float64, n)
	for i := range x {
		x[i] = a * math.Sin(2*math.Pi*p.Hz*float64(i)/float64(p.FS))
	}
	fade(x, int(fadeSeconds*float64(p.FS)))
	return x
}

// fade applies raised-cosine fades of n samples at both ends; the first and last samples become 0.
func fade(x []float64, n int) {
	if n > len(x)/2 {
		n = len(x) / 2
	}
	for i := 0; i < n; i++ {
		w := 0.5 - 0.5*math.Cos(math.Pi*float64(i)/float64(n))
		x[i] *= w
		x[len(x)-1-i] *= w
	}
}

// Stereo is x as a two-channel file: ch "L" or "R" puts it on that side and leaves the other silent; "", "LR" or
// "both" (any case) on both.
func Stereo(x []float64, ch string) ([][]float64, error) {
	silent := make([]float64, len(x))
	switch strings.ToUpper(ch) {
	case "L":
		return [][]float64{x, silent}, nil
	case "R":
		return [][]float64{silent, x}, nil
	case "", "LR", "BOTH":
		return [][]float64{x, x}, nil
	}
	return nil, fmt.Errorf("signal: channel %q is not L, R or LR", ch)
}
