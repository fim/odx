// Package fir reads, writes and checks the unit's profile FIR: one RIFF WAV with 8 channels (sub, bass, mid, high;
// each L/R) of 32-bit float coefficients at 48 kHz (docs/API-MAP.md §4.3).
package fir

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/cmplx"
	"time"

	"github.com/fim/odx/internal/dsp"
)

// FIR holds one coefficient slice per output channel, all the same length.
type FIR struct {
	Rate     int
	Channels [][]float32
	// PeakTime is the PEAK chunk's Unix timestamp; Encode writes the current time when it is zero.
	PeakTime uint32
}

// ChannelNames are the outputs in WAV channel order (= mixer "Gain 0..7").
var ChannelNames = [8]string{"sub L", "sub R", "bass L", "bass R", "mid L", "mid R", "high L", "high R"}

// Taps is the filter length.
func (f *FIR) Taps() int {
	if len(f.Channels) == 0 {
		return 0
	}
	return len(f.Channels[0])
}

const (
	tagFloat      = 3
	tagExtensible = 0xFFFE
)

// floatGUID and pcmGUID are the extensible sub-formats KSDATAFORMAT_SUBTYPE_IEEE_FLOAT and _PCM.
var (
	floatGUID = []byte{0x03, 0, 0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xaa, 0, 0x38, 0x9b, 0x71}
	pcmGUID   = []byte{0x01, 0, 0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xaa, 0, 0x38, 0x9b, 0x71}
)

const tagPCM = 1

// pcmFullScale is the integer the largest coefficient becomes in the unit's integer profiles (2³¹−1, so a
// coefficient of exactly maxCoeff fits).
const pcmFullScale = math.MaxInt32

// streamDataSize is the data size DEQX's writer declares whatever the length (an "unknown length" streaming header,
// as sox writes to a pipe); fact and RIFF follow from it.
const streamDataSize = 0x7ffff000

// Parse decodes a profile FIR WAV. The unit stores two kinds: 32-bit float (its built-in profiles, and what Encode
// writes), and 32-bit integer PCM normalised to full scale with the real peak kept beside the file as maxCoeff
// (profiles its cloud made; seen on maple_a1_room, 2026-11-08). Parse takes integer data as full scale = 1; use
// ParseScaled with the document's maxCoeff to recover the coefficients.
func Parse(b []byte) (*FIR, error) { return ParseScaled(b, 1) }

// ParseScaled is Parse with integer samples scaled so that full scale = maxCoeff. Float samples are never scaled.
func ParseScaled(b []byte, maxCoeff float64) (*FIR, error) {
	if len(b) < 12 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return nil, errors.New("fir: not a RIFF/WAVE file")
	}
	if maxCoeff <= 0 || math.IsNaN(maxCoeff) || math.IsInf(maxCoeff, 0) {
		return nil, fmt.Errorf("fir: maxCoeff %v is not a positive scale", maxCoeff)
	}
	var channels, bits int
	rate := 0
	haveFmt := false
	isInt := false
	var peakTime uint32
	for i := 12; i+8 <= len(b); {
		id := string(b[i : i+4])
		size := int(binary.LittleEndian.Uint32(b[i+4 : i+8]))
		body := b[i+8:]
		if size <= len(body) {
			body = body[:size]
		}
		switch id {
		case "fmt ":
			if len(body) < 16 {
				return nil, errors.New("fir: short fmt chunk")
			}
			tag := binary.LittleEndian.Uint16(body[0:2])
			channels = int(binary.LittleEndian.Uint16(body[2:4]))
			rate = int(binary.LittleEndian.Uint32(body[4:8]))
			bits = int(binary.LittleEndian.Uint16(body[14:16]))
			ext := tag == tagExtensible && len(body) >= 40
			isFloat := tag == tagFloat || (ext && bytes.Equal(body[24:40], floatGUID))
			isInt = tag == tagPCM || (ext && bytes.Equal(body[24:40], pcmGUID))
			if !(isFloat || isInt) || bits != 32 {
				return nil, fmt.Errorf("fir: sample format must be 32-bit float or 32-bit PCM (got tag %#x, %d bits)", tag, bits)
			}
			haveFmt = true
		case "PEAK":
			if len(body) >= 8 {
				peakTime = binary.LittleEndian.Uint32(body[4:8])
			}
		case "data":
			if !haveFmt {
				return nil, errors.New("fir: data before fmt")
			}
			if channels == 0 {
				return nil, errors.New("fir: zero channels")
			}
			frames := len(body) / (4 * channels) // streaming headers declare a huge size; trust the bytes present
			f := &FIR{Rate: rate, Channels: make([][]float32, channels), PeakTime: peakTime}
			for c := range f.Channels {
				f.Channels[c] = make([]float32, frames)
			}
			for k := 0; k < frames; k++ {
				for c := 0; c < channels; c++ {
					off := (k*channels + c) * 4
					raw := binary.LittleEndian.Uint32(body[off : off+4])
					if isInt {
						f.Channels[c][k] = float32(float64(int32(raw)) * maxCoeff / pcmFullScale)
					} else {
						f.Channels[c][k] = math.Float32frombits(raw)
					}
				}
			}
			return f, nil
		}
		i += 8 + size + size&1
	}
	return nil, errors.New("fir: no data chunk")
}

// MaxCoeff is the largest coefficient magnitude over all channels: the maxCoeff an integer profile is stored with.
func (f *FIR) MaxCoeff() float64 {
	m := 0.0
	for _, ch := range f.Channels {
		for _, v := range ch {
			m = math.Max(m, math.Abs(float64(v)))
		}
	}
	return m
}

// EncodePCM32 writes the layout the unit stores for cloud-made profiles, as DEQX writes it
// (fixtures/profile-wav-layout.json): the streaming extensible header, then each coefficient as
// trunc(coeff × (2³¹−1) / maxCoeff) in 32-bit PCM. maxCoeff is normally MaxCoeff() and is what the profile document
// must carry beside the file.
func (f *FIR) EncodePCM32(maxCoeff float64) ([]byte, error) {
	ch, n := len(f.Channels), f.Taps()
	if ch == 0 {
		return nil, errors.New("fir: no channels to write")
	}
	for c, coeffs := range f.Channels {
		if len(coeffs) != n {
			return nil, fmt.Errorf("fir: channel %d has %d taps, not %d", c, len(coeffs), n)
		}
	}
	if !(maxCoeff > 0) || math.IsInf(maxCoeff, 0) {
		return nil, fmt.Errorf("fir: maxCoeff %v is not a finite positive scale", maxCoeff)
	}
	var buf bytes.Buffer
	w := func(v any) { _ = binary.Write(&buf, binary.LittleEndian, v) }
	buf.WriteString("RIFF")
	w(uint32(streamDataSize + 4 + 8 + 40 + 8 + 4 + 8))
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	w(uint32(40))
	// WAVE_FORMAT_EXTENSIBLE, 32-bit PCM, valid bits 32, channel mask 0x63F (DEQX's value for its 8 outputs).
	for _, v := range []any{uint16(tagExtensible), uint16(ch), uint32(f.Rate), uint32(f.Rate * ch * 4), uint16(ch * 4), uint16(32), uint16(22), uint16(32), uint32(0x63f)} {
		w(v)
	}
	buf.Write(pcmGUID)
	buf.WriteString("fact")
	w(uint32(4))
	w(uint32(streamDataSize / (4 * ch)))
	buf.WriteString("data")
	w(uint32(streamDataSize))
	data := make([]byte, ch*n*4)
	for k := 0; k < n; k++ {
		for c := 0; c < ch; c++ {
			v := math.Trunc(float64(f.Channels[c][k]) * pcmFullScale / maxCoeff)
			v = math.Max(math.MinInt32, math.Min(math.MaxInt32, v))
			binary.LittleEndian.PutUint32(data[(k*ch+c)*4:], uint32(int32(v)))
		}
	}
	buf.Write(data)
	return buf.Bytes(), nil
}

// Encode writes the layout the unit stores: fmt (IEEE float), fact, PEAK and data chunks.
func (f *FIR) Encode() []byte {
	ch, n := len(f.Channels), f.Taps()
	data := make([]byte, ch*n*4)
	peaks := make([]float32, ch)
	peakAt := make([]uint32, ch)
	for k := 0; k < n; k++ {
		for c := 0; c < ch; c++ {
			v := f.Channels[c][k]
			binary.LittleEndian.PutUint32(data[(k*ch+c)*4:], math.Float32bits(v))
			if a := float32(math.Abs(float64(v))); a > peaks[c] {
				peaks[c], peakAt[c] = a, uint32(k)
			}
		}
	}
	var buf bytes.Buffer
	w := func(v any) { _ = binary.Write(&buf, binary.LittleEndian, v) }
	chunk := func(id string, body []byte) {
		buf.WriteString(id)
		w(uint32(len(body)))
		buf.Write(body)
	}
	var fmtc bytes.Buffer
	for _, v := range []any{uint16(tagFloat), uint16(ch), uint32(f.Rate), uint32(f.Rate * ch * 4), uint16(ch * 4), uint16(32)} {
		_ = binary.Write(&fmtc, binary.LittleEndian, v)
	}
	var fact, peak bytes.Buffer
	_ = binary.Write(&fact, binary.LittleEndian, uint32(n))
	stamp := f.PeakTime
	if stamp == 0 {
		stamp = uint32(time.Now().Unix())
	}
	_ = binary.Write(&peak, binary.LittleEndian, []uint32{1, stamp}) // version, timestamp
	for c := 0; c < ch; c++ {
		_ = binary.Write(&peak, binary.LittleEndian, peaks[c])
		_ = binary.Write(&peak, binary.LittleEndian, peakAt[c])
	}
	buf.WriteString("RIFF")
	w(uint32(0)) // patched below
	buf.WriteString("WAVE")
	chunk("fmt ", fmtc.Bytes())
	chunk("fact", fact.Bytes())
	chunk("PEAK", peak.Bytes())
	chunk("data", data)
	out := buf.Bytes()
	binary.LittleEndian.PutUint32(out[4:8], uint32(len(out)-8))
	return out
}

// MagnitudeDB is channel ch's gain at freq Hz.
func (f *FIR) MagnitudeDB(ch int, freq float64) float64 {
	w := 2 * math.Pi * freq / float64(f.Rate)
	var sum complex128
	for k, v := range f.Channels[ch] {
		if v != 0 {
			sum += complex(float64(v), 0) * cmplx.Exp(complex(0, -w*float64(k)))
		}
	}
	return 20 * math.Log10(math.Max(cmplx.Abs(sum), 1e-12))
}

// Response is a channel's magnitude on a dense, evenly spaced grid from 0 Hz to Nyquist.
type Response struct {
	DB   []float64
	step float64 // Hz between bins
}

// Freq is bin i's frequency in Hz.
func (r Response) Freq(i int) float64 { return float64(i) * r.step }

// Response computes channel ch's magnitude with an FFT zero-padded to at least 16 times the filter length (and at
// least 65536 points), so no resonance a filter of this length can produce falls between bins.
func (f *FIR) Response(ch int) Response {
	n := 65536
	for n < 16*f.Taps() {
		n *= 2
	}
	buf := make([]complex128, n)
	for k, v := range f.Channels[ch] {
		buf[k] = complex(float64(v), 0)
	}
	dsp.FFT(buf)
	db := make([]float64, n/2+1)
	for i := range db {
		db[i] = 20 * math.Log10(math.Max(cmplx.Abs(buf[i]), 1e-12))
	}
	return Response{DB: db, step: float64(f.Rate) / float64(n)}
}

// Rules bound what may be uploaded to the unit.
type Rules struct {
	MaxTaps int
	// MaxGainDB is the highest gain any channel may have at any frequency up to Nyquist.
	MaxGainDB float64
	// HighChannels drive tweeters and must be high-passed: no gain above HighMaxDBNear anywhere from
	// 0.4×HighEdgeHz up to HighEdgeHz, nor above HighMaxDBDeep anywhere below 0.4×HighEdgeHz. The defaults
	// (-20 dB up to 500 Hz, -30 dB up to 200 Hz) were read off the factory tweeter protection, which measures -41
	// and -52 dB at those two frequencies. An edge below TweeterEdgeHz is checked at TweeterEdgeHz: a stated edge
	// can only tighten the rule.
	HighChannels                 []int
	HighEdgeHz                   float64
	HighMaxDBNear, HighMaxDBDeep float64
	// FullRangeOnHighOutputs says the HighChannels drive full-range speakers, not tweeters, so the high-pass rule
	// does not apply to them. It is a statement about the wiring and never the way to get a filter onto a tweeter
	// output: a tweeter's filter passes the rule as it is.
	FullRangeOnHighOutputs bool
}

// TweeterEdgeHz is the default, and lowest, edge of the tweeter rule.
const TweeterEdgeHz = 500

// deepFraction is where the rule's deeper limit starts, as a fraction of the edge (200 Hz for the 500 Hz edge).
const deepFraction = 0.4

// DefaultRules: up to 4096 taps (DEQX's own crossovers use N=4096), no channel above +12 dB, tweeters high-passed.
func DefaultRules() Rules {
	return Rules{MaxTaps: 4096, MaxGainDB: 12, HighChannels: []int{6, 7}, HighEdgeHz: TweeterEdgeHz, HighMaxDBNear: -20, HighMaxDBDeep: -30}
}

// WithTweeterEdge is r with the tweeter rule's edge at hz: the frequency below which an importer states its
// tweeter filters are at least 20 dB down (0 keeps the default). An edge below TweeterEdgeHz would loosen the rule
// and one above 20 kHz cannot be met, so both are refused.
func (r Rules) WithTweeterEdge(hz float64) (Rules, error) {
	switch {
	case hz == 0:
		return r, nil
	case math.IsNaN(hz) || hz < TweeterEdgeHz || hz > 20000:
		return r, fmt.Errorf("the tweeter protection edge must be %d to 20000 Hz (or left out for %d Hz), not %v", TweeterEdgeHz, TweeterEdgeHz, hz)
	}
	r.HighEdgeHz = hz
	return r, nil
}

// TweeterOutputs are the outputs the high-pass rule protects: HighChannels, or none when they drive full-range
// speakers.
func (r Rules) TweeterOutputs() []int {
	if r.FullRangeOnHighOutputs {
		return nil
	}
	return r.HighChannels
}

// Check returns every reason f must not be uploaded; none means it passed.
func Check(f *FIR, r Rules) []string {
	var problems []string
	if f.Rate != 48000 {
		problems = append(problems, fmt.Sprintf("sample rate is %d Hz; the unit's filters run at 48000 Hz", f.Rate))
	}
	if len(f.Channels) != 8 {
		return append(problems, fmt.Sprintf("has %d channels; the unit needs 8 channels (sub, bass, mid, high; L and R)", len(f.Channels)))
	}
	if n := f.Taps(); n == 0 || n > r.MaxTaps {
		problems = append(problems, fmt.Sprintf("%d taps; allowed 1..%d", n, r.MaxTaps))
	}
	for c, coeffs := range f.Channels {
		if len(coeffs) != f.Taps() {
			problems = append(problems, fmt.Sprintf("channel %d (%s) has %d taps, not %d", c, ChannelNames[c], len(coeffs), f.Taps()))
		}
		for i, v := range coeffs {
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				problems = append(problems, fmt.Sprintf("channel %d (%s) tap %d is not finite", c, ChannelNames[c], i))
				break
			}
		}
	}
	if len(problems) > 0 {
		return problems // the response checks below need a well-formed filter
	}
	responses := make([]Response, len(f.Channels))
	for c := range f.Channels {
		responses[c] = f.Response(c)
		resp := responses[c]
		peak, at := math.Inf(-1), 0.0
		for i, m := range resp.DB {
			if m > peak {
				peak, at = m, resp.Freq(i)
			}
		}
		if peak > r.MaxGainDB {
			problems = append(problems, fmt.Sprintf("channel %d (%s) reaches %+.1f dB at %.0f Hz; the limit is %+.1f dB", c, ChannelNames[c], peak, at, r.MaxGainDB))
		}
	}
	edge := math.Max(r.HighEdgeHz, TweeterEdgeHz)
	deep := deepFraction * edge
	for _, c := range r.TweeterOutputs() {
		resp := responses[c]
		belowDeep, belowEdge := math.Inf(-1), math.Inf(-1) // the worst gain anywhere in each band, not at two points
		for i, m := range resp.DB {
			switch freq := resp.Freq(i); {
			case freq <= deep:
				belowDeep = math.Max(belowDeep, m)
			case freq <= edge:
				belowEdge = math.Max(belowEdge, m)
			}
		}
		if belowDeep > r.HighMaxDBDeep || belowEdge > r.HighMaxDBNear {
			problems = append(problems, fmt.Sprintf("channel %d (%s) is not high-passed for a tweeter: up to %.1f dB below %.0f Hz and %.1f dB from %.0f to %.0f Hz (need ≤ %.0f and ≤ %.0f dB)", c, ChannelNames[c], belowDeep, deep, belowEdge, deep, edge, r.HighMaxDBDeep, r.HighMaxDBNear))
		}
	}
	return problems
}
