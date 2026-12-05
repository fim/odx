package analysis

import (
	"errors"
	"fmt"

	"github.com/fim/odx/internal/dsp"
)

// gated is h from detailPreMs before pk to gateMs after it, the last fifth faded out, and where it starts in h.
func gated(h []float64, fs, pk int, gateMs float64) ([]float64, int) {
	start := max(0, pk-samples(detailPreMs, fs))
	end := min(len(h), pk+samples(gateMs, fs))
	seg := append([]float64(nil), h[start:end]...)
	fade := len(seg) / gateFadePart
	for i := range fade {
		seg[len(seg)-fade+i] *= 1 - halfHannUp(i, fade)
	}
	return seg, start
}

// ResponseParams window and smooth a magnitude response.
type ResponseParams struct {
	GateMs        float64
	LowHz, HighHz float64
	Points        int
	SmoothOctaves float64
	Ref           int // time-zero sample; -1 for the peak
}

// ResponseResult is a windowed magnitude response in absolute dB.
type ResponseResult struct {
	GateMs float64   `json:"gateMs"`
	Freqs  []float64 `json:"freqs"`
	DB     []float64 `json:"db"`
}

// Response is the windowed magnitude alone (Detail's MagDB without the phase work), for overlays.
func Response(h []float64, fs int, p ResponseParams) (*ResponseResult, error) {
	if err := checkRange(p.LowHz, p.HighHz, p.Points, fs); err != nil {
		return nil, err
	}
	if err := checkSmoothing(p.SmoothOctaves); err != nil {
		return nil, err
	}
	if silent(h) {
		return nil, errors.New("analysis: the impulse is silent")
	}
	pk := peakIndex(h, p.Ref)
	if avail := msOf(len(h)-pk, fs); !(p.GateMs >= 0.2) || p.GateMs > avail {
		return nil, fmt.Errorf("analysis: the window must be 0.2 ms to the end of the record (%.0f ms)", avail)
	}
	seg, _ := gated(h, fs, pk, p.GateMs)
	n := dsp.NextPow2(max(1<<16, 4*len(seg)))
	f := logFreqs(p.LowHz, p.HighHz, p.Points)
	db := sampleLog(powerOf(spectrum(seg, n)), float64(fs)/float64(n), f, p.SmoothOctaves)
	for i := range db {
		db[i] = round2(db[i])
	}
	return &ResponseResult{GateMs: p.GateMs, Freqs: roundAll(f), DB: db}, nil
}
