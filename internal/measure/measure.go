// Package measure reads the unit's own acoustic measurements (the setup-mode chirp engine on wss :9000) and analyses
// them: impulse peak and polarity, the first room reflection, a gated frequency response, a REW-importable WAV
// (docs/API-MAP.md §12.3) and, from the raw sweep, harmonic distortion (§12.4).
package measure

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"math/cmplx"

	"github.com/fim/odx/internal/dsp"
)

// int32FS is the full scale of the mic capture, which the unit reports as int32-scaled doubles.
const int32FS = 2147483648.0

// Impulse is one measurement: the impulse response of what play channel Channel drove, as the mic heard it.
type Impulse struct {
	Channel     int       `json:"channel"` // output 0–7, or -1/-2 for a whole left/right side
	FS          int       `json:"fs"`
	H           []float64 `json:"h"`
	MicPeakDBFS float64   `json:"micPeakDbfs"`      // loudest mic sample during the sweep; near 0 means clipping
	Method      string    `json:"method,omitempty"` // MethodUnit or MethodOwn: where H came from
	// Mic and Chirp are the raw period the impulse came from (both int32-scaled, as the unit reports them), kept so
	// a measurement can be re-derived or diagnosed later. Nil when the result did not carry a full period of both.
	Mic   []float64 `json:"-"`
	Chirp []float64 `json:"-"`
}

type result struct {
	Error json.RawMessage `json:"error"`
	Mics  [][]float64     `json:"mics"`
	H     [][]float64     `json:"h"`
	Chirp []float64       `json:"chirp"`
}

// Row is where computeAndGetImpulsemodel puts play channel ch's data: its own row for an output, rows 0 and 1 for a
// whole-side sweep (-1 left, -2 right).
func Row(ch int) int {
	switch ch {
	case -1:
		return 0
	case -2:
		return 1
	}
	return ch
}

// ParseResult extracts play channel ch's impulse from a PlayRecordProcessEmbedded.computeAndGetImpulsemodel result.
func ParseResult(raw json.RawMessage, ch, fs int) (*Impulse, error) {
	var r result
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("measure: decode result: %w", err)
	}
	if e := bytes.TrimSpace(r.Error); len(e) > 0 && string(e) != "0" {
		return nil, fmt.Errorf("measure: unit reported %s", e)
	}
	row := Row(ch)
	if row < 0 || row >= len(r.H) || row >= len(r.Mics) {
		return nil, fmt.Errorf("measure: no row %d for channel %d (h has %d, mics %d)", row, ch, len(r.H), len(r.Mics))
	}
	h := r.H[row]
	if !nonZero(h) {
		return nil, fmt.Errorf("measure: channel %d came back silent", ch)
	}
	var pk float64
	for _, v := range r.Mics[row] {
		pk = math.Max(pk, math.Abs(v))
	}
	im := &Impulse{Channel: ch, FS: fs, H: append([]float64(nil), h...), MicPeakDBFS: db(pk / int32FS), Method: MethodUnit}
	if len(r.Chirp) == len(r.Mics[row]) && len(h) <= len(r.Chirp) { // one period of sweep and recording
		im.Mic, im.Chirp = r.Mics[row], r.Chirp
		// Same scale as the unit's h: both arrays are int32-scaled, and on a 2026-11-08 sweep ours came out at
		// 0.94 × the unit's with the peak on the same sample.
		if own := Deconvolve(im.Mic, im.Chirp, len(h)); own != nil && betterThan(own, h, fs) {
			im.H, im.Method = own, MethodOwn
		}
	}
	return im, nil
}

// Analysis summarises an impulse response.
type Analysis struct {
	PeakIndex    int     `json:"peakIndex"`
	PeakMs       float64 `json:"peakMs"`
	Polarity     int     `json:"polarity"`     // sign of the peak sample
	ReflectionMs float64 `json:"reflectionMs"` // first strong reflection after the direct sound; 0 if none found
	GateMs       float64 `json:"gateMs"`       // suggested window: just before that reflection
	NoiseDB      float64 `json:"noiseDb"`      // RMS of the last fifth of the record, relative to the peak
}

const (
	binMs      = 0.25 // envelope resolution
	settleMs   = 1.0  // the direct sound itself (crossover, driver ringing) occupies this much
	riseDB     = 8    // a reflection rises at least this far above the decay before it
	floorDB    = -20  // and is no quieter than this relative to the peak
	gateBackMs = 0.1  // the window stops this far before the reflection
)

// Analyse finds the peak, the first reflection and the noise floor.
func Analyse(h []float64, fs int) Analysis {
	pi, pk := peak(h)
	a := Analysis{PeakIndex: pi, PeakMs: ms(pi, fs), Polarity: sign(h[pi])}
	bin := int(math.Round(binMs * float64(fs) / 1000))
	minDB := math.Inf(1)
	for b := 0; ; b++ {
		s := pi + b*bin
		if s+bin > len(h) {
			break
		}
		var mx float64
		for _, v := range h[s : s+bin] {
			mx = math.Max(mx, math.Abs(v))
		}
		lvl := db(mx / pk)
		if float64(b)*binMs < settleMs {
			continue
		}
		if lvl >= floorDB && lvl-minDB >= riseDB {
			a.ReflectionMs = float64(b) * binMs
			a.GateMs = a.ReflectionMs - gateBackMs
			break
		}
		minDB = math.Min(minDB, lvl)
	}
	tail := h[len(h)*4/5:]
	var ss float64
	for _, v := range tail {
		ss += v * v
	}
	a.NoiseDB = db(math.Sqrt(ss/float64(len(tail))) / pk)
	return a
}

// Point is one frequency-response value.
type Point struct {
	Hz float64 `json:"hz"`
	DB float64 `json:"db"`
}

const (
	preMs        = 0.5 // keep this much before the peak so the onset is not cut
	pointsPerOct = 48
)

// GatedResponse is the magnitude of h windowed from just before its peak to gateMs after it, on a 1/48-octave grid
// from f0 to f1. The window's last fifth is a half-Hann fade so the cut adds no ripple.
func GatedResponse(h []float64, fs int, gateMs, f0, f1 float64) []Point {
	pi, _ := peak(h)
	start := max(0, pi-int(preMs*float64(fs)/1000))
	end := min(len(h), pi+int(gateMs*float64(fs)/1000))
	seg := append([]float64(nil), h[start:end]...)
	fade := len(seg) / 5
	for i := 0; i < fade; i++ {
		seg[len(seg)-fade+i] *= 0.5 * (1 + math.Cos(math.Pi*float64(i)/float64(fade)))
	}
	n := dsp.NextPow2(max(65536, 4*len(seg)))
	buf := make([]complex128, n)
	for i, v := range seg {
		buf[i] = complex(v, 0)
	}
	dsp.FFT(buf)
	step := float64(fs) / float64(n)
	var out []Point
	for k := 0; ; k++ {
		f := f0 * math.Pow(2, float64(k)/pointsPerOct)
		if f > f1*(1+1e-9) {
			break
		}
		x := f / step
		i := int(x)
		m := cmplx.Abs(buf[i])*(1-(x-float64(i))) + cmplx.Abs(buf[i+1])*(x-float64(i))
		out = append(out, Point{Hz: f, DB: db(m)})
	}
	return out
}

// WAV encodes h as a mono IEEE-float32 WAV at fs, unnormalised, which REW imports as an impulse response.
func WAV(h []float64, fs int) []byte {
	data := make([]byte, 4*len(h))
	for i, v := range h {
		binary.LittleEndian.PutUint32(data[4*i:], math.Float32bits(float32(v)))
	}
	var b bytes.Buffer
	chunk := func(id string, body []byte) {
		b.WriteString(id)
		_ = binary.Write(&b, binary.LittleEndian, uint32(len(body)))
		b.Write(body)
	}
	fmtc := make([]byte, 16)
	binary.LittleEndian.PutUint16(fmtc[0:], 3) // WAVE_FORMAT_IEEE_FLOAT
	binary.LittleEndian.PutUint16(fmtc[2:], 1)
	binary.LittleEndian.PutUint32(fmtc[4:], uint32(fs))
	binary.LittleEndian.PutUint32(fmtc[8:], uint32(fs*4))
	binary.LittleEndian.PutUint16(fmtc[12:], 4)
	binary.LittleEndian.PutUint16(fmtc[14:], 32)
	fact := make([]byte, 4)
	binary.LittleEndian.PutUint32(fact, uint32(len(h)))
	b.WriteString("RIFF")
	b.Write([]byte{0, 0, 0, 0})
	b.WriteString("WAVE")
	chunk("fmt ", fmtc)
	chunk("fact", fact)
	chunk("data", data)
	out := b.Bytes()
	binary.LittleEndian.PutUint32(out[4:8], uint32(len(out)-8))
	return out
}

func peak(h []float64) (int, float64) {
	var pi int
	var pk float64
	for i, v := range h {
		if a := math.Abs(v); a > pk {
			pi, pk = i, a
		}
	}
	return pi, pk
}

func nonZero(h []float64) bool {
	for _, v := range h {
		if v != 0 {
			return true
		}
	}
	return false
}

func sign(v float64) int {
	if v < 0 {
		return -1
	}
	return 1
}

func ms(i, fs int) float64 { return float64(i) * 1000 / float64(fs) }

func db(x float64) float64 { return 20 * math.Log10(math.Max(x, 1e-12)) }
