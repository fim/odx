// Package firtest makes a synthetic profile export for tests: the same structure as a profile the unit exports
// (FilterManager.getDiagnosticData after the stock transform, docs/API-MAP.md), with made-up contents. It stands in
// for an export of the unit's factory profile, which is the maker's data and is not in this repository.
//
// It writes the FIR file's bytes itself and does not use package fir, so tests of fir's parser and encoder check
// them against a second description of the layout: this one was checked byte for byte against a real export.
package firtest

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

// The profile's shape: a PRE-8's eight outputs, 1025 taps at 48 kHz, the main tap in the middle.
const (
	Name     = "tweeter_protected_allpass" // the name the unit gives its factory profile
	Rate     = 48000
	Outputs  = 8
	Taps     = 1025
	Centre   = Taps / 2
	peakTime = 1700000000 // the PEAK chunk's timestamp: any fixed second
)

// HighPassHz is the −6 dB point of the tweeter outputs' high-pass (outputs 6 and 7). By design it is more than
// 60 dB down up to 800 Hz and flat within 0.1 dB from 1.2 kHz.
const HighPassHz = 950

// Channels are the filters, per output: a unit impulse at Centre on outputs 0–5 (all-pass), and on the tweeter
// outputs 6 and 7 a linear-phase high-pass (a Hamming-windowed sinc at HighPassHz).
func Channels() [][]float32 {
	pass := make([]float32, Taps)
	pass[Centre] = 1
	high := make([]float32, Taps)
	for k := range high {
		x := float64(k - Centre)
		lp := 2.0 * HighPassHz / Rate
		if x != 0 {
			lp = math.Sin(2*math.Pi*HighPassHz/Rate*x) / (math.Pi * x)
		}
		w := 0.54 - 0.46*math.Cos(2*math.Pi*float64(k)/(Taps-1))
		high[k] = float32(-lp * w)
	}
	high[Centre]++
	out := make([][]float32, Outputs)
	for c := range out {
		src := pass
		if c >= 6 {
			src = high
		}
		out[c] = append([]float32(nil), src...)
	}
	return out
}

// WAV is the profile's FIR file as the unit stores it: RIFF/WAVE with 32-bit float samples (format tag 3), the
// outputs interleaved, and four chunks in this order: "fmt " (16 bytes), "fact" (the frame count), "PEAK" (version 1,
// a timestamp, then each channel's largest magnitude and the frame it is at) and "data".
func WAV() []byte {
	chs := Channels()
	le := binary.LittleEndian
	var data, peak bytes.Buffer
	_ = binary.Write(&peak, le, []uint32{1, peakTime})
	for _, ch := range chs {
		var top float32
		var at uint32
		for k, v := range ch {
			if a := float32(math.Abs(float64(v))); a > top {
				top, at = a, uint32(k)
			}
		}
		_ = binary.Write(&peak, le, top)
		_ = binary.Write(&peak, le, at)
	}
	for k := 0; k < Taps; k++ {
		for _, ch := range chs {
			_ = binary.Write(&data, le, ch[k])
		}
	}
	var b bytes.Buffer
	b.WriteString("RIFF")
	_ = binary.Write(&b, le, uint32(4+(8+16)+(8+4)+(8+peak.Len())+(8+data.Len())))
	b.WriteString("WAVEfmt ")
	_ = binary.Write(&b, le, uint32(16))
	_ = binary.Write(&b, le, []uint16{3, Outputs})
	_ = binary.Write(&b, le, []uint32{Rate, Rate * Outputs * 4})
	_ = binary.Write(&b, le, []uint16{Outputs * 4, 32})
	b.WriteString("fact")
	_ = binary.Write(&b, le, []uint32{4, Taps})
	b.WriteString("PEAK")
	_ = binary.Write(&b, le, uint32(peak.Len()))
	b.Write(peak.Bytes())
	b.WriteString("data")
	_ = binary.Write(&b, le, uint32(data.Len()))
	b.Write(data.Bytes())
	return b.Bytes()
}

// MixerALSA is the profile's mixer state in the text form of `alsactl store`, as the unit keeps it: per output a
// trim ("Gain n Volume", 0–48 in half dB steps around 24 = 0 dB), a mute and a polarity switch, then per output a
// delay in samples. Everything is at rest: 0 dB, unmuted, not inverted, no delay.
func MixerALSA() string {
	var b strings.Builder
	n := 0
	control := func(name, value, typ, more string) {
		fmt.Fprintf(&b, "\tcontrol.%d {\n\t\tiface MIXER\n\t\tname '%s'\n\t\tvalue %s\n\t\tcomment {\n\t\t\taccess 'read write'\n\t\t\ttype %s\n\t\t\tcount 1\n%s\t\t}\n\t}\n", n, name, value, typ, more)
		n++
	}
	integer := func(lo, hi, dbMin, dbMax int) string {
		return fmt.Sprintf("\t\t\trange '%d - %d'\n\t\t\tdbmin %d\n\t\t\tdbmax %d\n\t\t\tdbvalue.0 0\n", lo, hi, dbMin, dbMax)
	}
	b.WriteString("state.deqxdigianasoun {\n")
	for o := 0; o < Outputs; o++ {
		control(fmt.Sprintf("Gain %d Volume", o), "24", "INTEGER", integer(0, 48, -1200, 1200))
		control(fmt.Sprintf("Gain %d Mute", o), "false", "BOOLEAN", "")
		control(fmt.Sprintf("Gain %d Invert", o), "false", "BOOLEAN", "")
	}
	for o := 0; o < Outputs; o++ {
		control(fmt.Sprintf("Gain %d Delay", o), "0", "INTEGER", integer(0, 48000, 0, 48000))
	}
	b.WriteString("}\n")
	return b.String()
}

// Profile is the export as JSON: the document GET /api/profile/export answers and POST /api/profile/import takes.
func Profile() []byte {
	type firFile struct {
		Wav      string  `json:"wav"`
		MaxCoeff float64 `json:"maxCoeff"`
	}
	out, err := json.MarshalIndent(struct {
		ProfileName string         `json:"profileName"`
		ExportDate  string         `json:"exportDate"`
		Xover       any            `json:"xover"`
		PEQ         map[string]any `json:"peq"`
		MixerALSA   string         `json:"mixerAlsa"`
		FirDelays   []int          `json:"firDelays"`
		Fir         firFile        `json:"fir"`
		FirBypass   map[string]any `json:"firBypass"`
	}{
		ProfileName: Name, ExportDate: "2026-01-01T00:00:00.000Z", PEQ: map[string]any{}, MixerALSA: MixerALSA(),
		FirDelays: make([]int, Outputs), Fir: firFile{Wav: base64.StdEncoding.EncodeToString(WAV()), MaxCoeff: 1},
		FirBypass: map[string]any{},
	}, "", " ")
	if err != nil {
		panic(err) // cannot happen: every field marshals
	}
	return out
}
