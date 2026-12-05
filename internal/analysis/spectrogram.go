package analysis

import (
	"errors"
	"fmt"
	"math"

	"github.com/fim/odx/internal/dsp"
)

// SpectrogramParams set up a short-time Fourier transform: Hann windows of WindowMs centred at Frames times from
// StartMs to EndMs (after time zero), each read on a log-frequency grid.
type SpectrogramParams struct {
	LowHz, HighHz  float64
	WindowMs       float64
	StartMs, EndMs float64 // first and last frame centres
	Frames         int
	Points         int
	Ref            int // time-zero sample; -1 for the peak
	RefDB          *float64
	// RefDB is the absolute level that reads 0 dB; nil uses this grid's own maximum.
}

// RoomSpectrogram is the room view: 15–500 Hz with 80 ms windows (12.5 Hz resolution), frames from 0 to 250 ms.
func RoomSpectrogram() SpectrogramParams {
	return SpectrogramParams{LowHz: 15, HighHz: 500, WindowMs: 80, StartMs: 0, EndMs: 250, Frames: 60, Points: 160, Ref: -1}
}

// SpeakerSpectrogram is the loudspeaker view: 200 Hz–20 kHz with 2 ms windows over the first 20 ms.
func SpeakerSpectrogram() SpectrogramParams {
	return SpectrogramParams{LowHz: 200, HighHz: 20000, WindowMs: 2, StartMs: -1, EndMs: 20, Frames: 60, Points: 160, Ref: -1}
}

// Spectrogram computes the STFT of h. Samples outside the record count as silence.
func Spectrogram(h []float64, fs int, p SpectrogramParams) (*Grid, error) {
	if err := checkRange(p.LowHz, p.HighHz, p.Points, fs); err != nil {
		return nil, err
	}
	switch {
	case silent(h):
		return nil, errors.New("analysis: the impulse is silent")
	case !(p.WindowMs >= 0.5 && p.WindowMs <= 300):
		return nil, errors.New("analysis: the window must be 0.5 to 300 ms")
	case p.Frames < 2 || p.Frames > MaxFrames:
		return nil, fmt.Errorf("analysis: 2 to %d frames", MaxFrames)
	case !(p.EndMs > p.StartMs):
		return nil, errors.New("analysis: the last frame must come after the first")
	}
	pk := peakIndex(h, p.Ref)
	win := samples(p.WindowMs, fs)
	hann := make([]float64, win)
	for i := range hann {
		hann[i] = 0.5 * (1 - math.Cos(2*math.Pi*(float64(i)+0.5)/float64(win)))
	}
	n := dsp.NextPow2(max(1<<13, 4*win))
	binHz := float64(fs) / float64(n)
	freqs := logFreqs(p.LowHz, p.HighHz, p.Points)
	g := &Grid{Freqs: roundAll(freqs), Times: make([]float64, p.Frames), DB: make([][]float64, p.Frames)}
	seg := make([]float64, win)
	mx := math.Inf(-1)
	for k := range p.Frames {
		c := p.StartMs + (p.EndMs-p.StartMs)*float64(k)/float64(p.Frames-1)
		g.Times[k] = math.Round(c*1000) / 1000
		first := pk + samples(c, fs) - win/2
		for i := range seg {
			seg[i] = 0
			if j := first + i; j >= 0 && j < len(h) {
				seg[i] = h[j] * hann[i]
			}
		}
		g.DB[k] = sampleLog(powerOf(spectrum(seg, n)), binHz, freqs, 0)
		for _, v := range g.DB[k] {
			mx = math.Max(mx, v)
		}
	}
	g.RefDB = mx
	if p.RefDB != nil {
		g.RefDB = *p.RefDB
	}
	for _, row := range g.DB {
		for i, v := range row {
			row[i] = round2(math.Max(v-g.RefDB, floorDB))
		}
	}
	g.RefDB = round2(g.RefDB)
	return g, nil
}
