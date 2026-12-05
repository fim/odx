package live

import (
	"errors"
	"math"
	"math/cmplx"
	"sort"

	"github.com/fim/odx/internal/dsp"
)

// Grid is where curves are read: log-spaced frequencies, each the centre of a band Width octaves wide.
type Grid struct {
	Hz    []float64
	Width float64 // octaves
}

// NewGrid spaces perOctave points from lo to hi Hz with bands width octaves wide.
func NewGrid(lo, hi float64, perOctave int, width float64) Grid {
	var hz []float64
	for f := lo; f <= hi*1.0001; f *= math.Pow(2, 1/float64(perOctave)) {
		hz = append(hz, f)
	}
	return Grid{Hz: hz, Width: width}
}

// DefaultGrid is 20 Hz–20 kHz, 24 points per octave, 1/12-octave bands.
func DefaultGrid() Grid { return NewGrid(20, 20000, 24, 1.0/12) }

// Side is one curve: magnitude in dB, phase in degrees (wrapped), and trust 0–1 (the coherence; for a separated
// side, the multiple coherence less what the channels' likeness takes away).
type Side struct {
	Name string    `json:"name"` // "H" with one input; "L", "R" and "sum" with two
	DB   []float64 `json:"db"`
	Deg  []float64 `json:"deg"`
	Coh  []float64 `json:"coh"`
}

// Curves are an average read on a grid.
type Curves struct {
	Hz      []float64 `json:"hz"`
	Sides   []Side    `json:"sides"`
	Blocks  int       `json:"blocks"`
	Seconds float64   `json:"seconds"` // of recording the average holds (for the live view, blocks are weighted)
}

// floorDB is what a band with no signal reads.
const floorDB = -120

// Live is the live (exponentially averaged) transfer function; empty curves before the first block.
func (e *Engine) Live(g Grid) Curves { return e.curves(e.live, g) }

// Snapshot is state key's average over all the time it was active.
func (e *Engine) Snapshot(key string, g Grid) (Curves, float64, bool) {
	a := e.states[key]
	if a == nil {
		return Curves{}, 0, false
	}
	c := e.curves(a, g)
	return c, c.Seconds, true
}

// StateSeconds lists every state with the seconds of recording in its average.
func (e *Engine) StateSeconds() map[string]float64 {
	out := map[string]float64{}
	for k, a := range e.states {
		out[k] = e.seconds(a)
	}
	return out
}

func (e *Engine) seconds(a *acc) float64 {
	if a == nil {
		return 0
	}
	return float64(a.blocks*e.cfg.NFFT/2) / float64(e.cfg.FS)
}

// bins is the half-open bin range of the band around f.
func (e *Engine) bins(f, width float64) (int, int) {
	df := float64(e.cfg.FS) / float64(e.cfg.NFFT)
	half := e.cfg.NFFT / 2
	lo := int(math.Ceil(f * math.Pow(2, -width/2) / df))
	hi := int(math.Floor(f*math.Pow(2, width/2)/df)) + 1
	if hi <= lo { // narrower than a bin: the nearest one
		lo = int(math.Round(f / df))
		hi = lo + 1
	}
	lo = max(lo, 1)
	hi = min(hi, half+1)
	return lo, hi
}

// perBin are one bin's estimates for one curve.
type perBin struct {
	h     complex128
	trust float64
	w     float64 // the input's power in the bin
}

// estimates computes every curve's per-bin estimates in bin k.
func (e *Engine) estimates(a *acc, k int) []perBin {
	single := func(sxx float64, sxy complex128) perBin {
		if sxx <= 0 || a.syy[k] <= 0 {
			return perBin{}
		}
		return perBin{h: sxy / complex(sxx, 0), trust: sq(sxy) / (sxx * a.syy[k]), w: sxx}
	}
	if a.s22 == nil {
		return []perBin{single(a.s11[k], a.s1y[k])}
	}
	s11, s22, s12, s1y, s2y := a.s11[k], a.s22[k], a.s12[k], a.s1y[k], a.s2y[k]
	sum := single(s11+s22+2*real(s12), s1y+s2y)
	det := s11*s22 - sq(s12)
	if s11 <= 0 || s22 <= 0 || det <= 1e-9*s11*s22 || a.syy[k] <= 0 {
		return []perBin{{w: s11}, {w: s22}, sum}
	}
	h1 := (complex(s22, 0)*s1y - s12*s2y) / complex(det, 0)
	h2 := (complex(s11, 0)*s2y - cmplx.Conj(s12)*s1y) / complex(det, 0)
	multiple := real(cmplx.Conj(h1)*s1y+cmplx.Conj(h2)*s2y) / a.syy[k]
	alike := sq(s12) / (s11 * s22)
	trust := math.Max(0, math.Min(1, multiple)) * (1 - alike)
	return []perBin{{h: h1, trust: trust, w: s11}, {h: h2, trust: trust, w: s22}, sum}
}

func (e *Engine) curves(a *acc, g Grid) Curves {
	out := Curves{Hz: g.Hz}
	names := []string{"H"}
	if e.cfg.Inputs == 2 {
		names = []string{"L", "R", "sum"}
	}
	for _, n := range names {
		out.Sides = append(out.Sides, Side{Name: n, DB: make([]float64, len(g.Hz)), Deg: make([]float64, len(g.Hz)), Coh: make([]float64, len(g.Hz))})
	}
	if a == nil {
		for i := range out.Sides {
			for j := range out.Sides[i].DB {
				out.Sides[i].DB[j] = floorDB
			}
		}
		return out
	}
	out.Blocks, out.Seconds = a.blocks, e.seconds(a)
	for gi, f := range g.Hz {
		lo, hi := e.bins(f, g.Width)
		type band struct {
			pow, w, tw, trust float64
			ph                complex128
		}
		bs := make([]band, len(names))
		for k := lo; k < hi; k++ {
			for s, pb := range e.estimates(a, k) {
				b := &bs[s]
				// Magnitude: the power average of |H| weighted by the input's power and how far the bin can be
				// trusted; phase: the complex average; trust: power-weighted.
				w := pb.w * pb.trust
				b.pow += w * sq(pb.h)
				b.tw += w
				b.ph += complex(w, 0) * pb.h
				b.trust += pb.w * pb.trust
				b.w += pb.w
			}
		}
		for s := range names {
			b := bs[s]
			side := &out.Sides[s]
			if b.w <= 0 || b.tw <= 0 {
				side.DB[gi] = floorDB
				continue
			}
			side.DB[gi] = 10 * math.Log10(math.Max(b.pow/b.tw, 1e-12))
			side.Deg[gi] = cmplx.Phase(b.ph) * 180 / math.Pi
			side.Coh[gi] = b.trust / b.w
		}
	}
	return out
}

// SideSum is Impulse's side for both speakers together with two inputs: L+R as one input, the "sum" curve.
const SideSum = 2

// Impulse is state key's average as an impulse response for side (0 with one input; with two, 0/1 = left/right and
// SideSum both together): the per-bin transfer function, with bins the track did not excite (and bins that cannot be
// trusted: for a side, where the sides cannot be told apart) set to zero, transformed back and turned so its peak is
// 3 ms in, as stored measurements have it. It is NFFT samples long at the engine's rate.
func (e *Engine) Impulse(key string, side int) ([]float64, error) {
	a := e.states[key]
	if a == nil || a.blocks == 0 {
		return nil, errors.New("live: no recording for that state")
	}
	if side < 0 || side >= e.cfg.Inputs && !(e.cfg.Inputs == 2 && side == SideSum) {
		return nil, errors.New("live: no such side")
	}
	n := e.cfg.NFFT
	var peak float64
	for k := range a.s11 {
		peak = math.Max(peak, a.s11[k])
		if a.s22 != nil {
			peak = math.Max(peak, a.s22[k])
		}
	}
	spec := make([]complex128, n)
	for k := 0; k <= n/2; k++ {
		pb := e.estimates(a, k)[side]
		if pb.w < 1e-6*peak || pb.trust < 0.2 {
			continue // not excited, or not separable: leave it out rather than invent it
		}
		spec[k] = pb.h
		if k > 0 && k < n/2 {
			spec[n-k] = cmplx.Conj(pb.h)
		}
	}
	spec[n/2] = complex(real(spec[n/2]), 0)
	dsp.IFFT(spec)
	pre := int(math.Round(preDelaySeconds * float64(e.cfg.FS)))
	// Find the peak first: the alignment puts it at time zero, give or take the room's own delay, so it may sit
	// just past the start or wrapped to the end.
	pk, at := 0.0, 0
	for i, v := range spec {
		if m := math.Abs(real(v)); m > pk {
			pk, at = m, i
		}
	}
	h := make([]float64, n)
	for i := range h {
		h[i] = real(spec[((i-pre+at)%n+n)%n])
	}
	return h, nil
}

// Keys lists the states with recordings, longest first.
func (e *Engine) Keys() []string {
	out := make([]string, 0, len(e.states))
	for k := range e.states {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		si, sj := e.states[out[i]].blocks, e.states[out[j]].blocks
		if si != sj {
			return si > sj
		}
		return out[i] < out[j]
	})
	return out
}
