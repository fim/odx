package analysis

import (
	"errors"
	"fmt"
	"math"

	"github.com/fim/odx/internal/dsp"
)

// WaterfallParams set up a cumulative spectral decay. Slice k's window opens at StepMs·k after time zero (with a
// half-Hann rise of RiseMs ending there) and closes at EndMs for every slice, the last tenth of it a half-Hann fade.
type WaterfallParams struct {
	LowHz, HighHz float64
	EndMs         float64 // fixed end of every window, after time zero
	StepMs        float64 // between slice starts
	Slices        int
	RiseMs        float64 // the rise before each slice's start; 0 cuts in hard
	SmoothOctaves float64 // 0 for none
	Points        int     // frequencies, log-spaced
	Ref           int     // time-zero sample; -1 for the peak
	RefDB         *float64
	// RefDB is the absolute level that reads 0 dB; nil uses this impulse's own t0 slice maximum. A simulated EQ passes
	// the unequalised measurement's, so the cut shows as a cut.
}

// RoomWaterfall is the room-mode view: 15–500 Hz, 1/6-octave smoothing, slices every 5 ms to 200 ms, windows to
// 300 ms, 10 ms rise, 200 points.
func RoomWaterfall() WaterfallParams {
	return WaterfallParams{LowHz: 15, HighHz: 500, EndMs: 300, StepMs: 5, Slices: 41, RiseMs: 10, SmoothOctaves: 1.0 / 6, Points: 200, Ref: -1}
}

// SpeakerWaterfall is the loudspeaker view over a short anechoic window: 200 Hz–20 kHz, 1/12-octave smoothing,
// thirty slices spread over the first 60 % of endMs, a rise of one slice step.
func SpeakerWaterfall(endMs float64) WaterfallParams {
	step := endMs * 0.6 / 30
	return WaterfallParams{LowHz: 200, HighHz: 20000, EndMs: endMs, StepMs: step, Slices: 31, RiseMs: step * 2, SmoothOctaves: 1.0 / 12, Points: 200, Ref: -1}
}

// endTaper is the fraction of the window, before its fixed end, that fades out.
const endTaper = 0.1

// Waterfall computes the cumulative spectral decay of h.
func Waterfall(h []float64, fs int, p WaterfallParams) (*Grid, error) {
	if err := checkRange(p.LowHz, p.HighHz, p.Points, fs); err != nil {
		return nil, err
	}
	if err := checkSmoothing(p.SmoothOctaves); err != nil {
		return nil, err
	}
	pk := peakIndex(h, p.Ref)
	avail := msOf(len(h)-pk, fs)
	switch {
	case silent(h):
		return nil, errors.New("analysis: the impulse is silent")
	case p.Slices < 1 || p.Slices > MaxSlices:
		return nil, fmt.Errorf("analysis: 1 to %d slices", MaxSlices)
	case !(p.EndMs > 0) || p.EndMs > avail:
		return nil, fmt.Errorf("analysis: the window must end after time zero and within the record (%.0f ms after it)", avail)
	case p.Slices > 1 && !(p.StepMs > 0):
		return nil, errors.New("analysis: the slice step must be positive")
	case float64(p.Slices-1)*p.StepMs > (1-2*endTaper)*p.EndMs:
		return nil, fmt.Errorf("analysis: the last slice must start within the first %.0f%% of the window (%.1f ms)", (1-2*endTaper)*100, (1-2*endTaper)*p.EndMs)
	case !(p.RiseMs >= 0) || p.RiseMs > p.EndMs:
		return nil, errors.New("analysis: the rise must be between 0 and the window length")
	}
	end := pk + samples(p.EndMs, fs)
	fade := end - (pk + samples((1-endTaper)*p.EndMs, fs))
	n := dsp.NextPow2(max(1<<16, 2*(end-max(0, pk-samples(p.RiseMs, fs)))))
	binHz := float64(fs) / float64(n)
	freqs := logFreqs(p.LowHz, p.HighHz, p.Points)
	g := &Grid{Freqs: roundAll(freqs), Times: make([]float64, p.Slices), DB: make([][]float64, p.Slices)}
	seg := make([]float64, 0, end)
	for k := range p.Slices {
		t := float64(k) * p.StepMs
		g.Times[k] = math.Round(t*1000) / 1000
		open := pk + samples(t, fs)
		rise := samples(p.RiseMs, fs)
		seg = seg[:0]
		for i := max(0, open-rise); i < end; i++ {
			w := 1.0
			if i < open {
				w = halfHannUp(i-(open-rise), rise)
			}
			if j := i - (end - fade); j >= 0 {
				w *= 1 - halfHannUp(j, fade)
			}
			seg = append(seg, h[i]*w)
		}
		g.DB[k] = sampleLog(powerOf(spectrum(seg, n)), binHz, freqs, p.SmoothOctaves)
	}
	g.RefDB = math.Inf(-1)
	if p.RefDB != nil {
		g.RefDB = *p.RefDB
	} else {
		for _, v := range g.DB[0] {
			g.RefDB = math.Max(g.RefDB, v)
		}
	}
	for _, row := range g.DB {
		for i, v := range row {
			row[i] = round2(math.Max(v-g.RefDB, floorDB))
		}
	}
	g.RefDB = round2(g.RefDB)
	return g, nil
}

func roundAll(xs []float64) []float64 {
	out := make([]float64, len(xs))
	for i, v := range xs {
		out[i] = math.Round(v*1000) / 1000
	}
	return out
}
