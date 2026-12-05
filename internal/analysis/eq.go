package analysis

import (
	"fmt"
	"math"
	"math/cmplx"
	"strings"

	"github.com/fim/odx/internal/unit"
)

// Biquad is a second-order section normalised to a0 = 1.
type Biquad struct{ B0, B1, B2, A1, A2 float64 }

// Peaking is the RBJ Audio EQ Cookbook peaking equaliser, the digital form roomeq.PeakingDB's analog prototype is
// matched to (bilinear transform with the centre pre-warped, so the gain at fc is exact).
func Peaking(fs int, fc, gainDB, q float64) Biquad {
	a := math.Pow(10, gainDB/40)
	w0 := 2 * math.Pi * fc / float64(fs)
	alpha := math.Sin(w0) / (2 * q)
	a0 := 1 + alpha/a
	return Biquad{
		B0: (1 + alpha*a) / a0, B1: -2 * math.Cos(w0) / a0, B2: (1 - alpha*a) / a0,
		A1: -2 * math.Cos(w0) / a0, A2: (1 - alpha/a) / a0,
	}
}

// MagnitudeDB is the section's gain at f Hz.
func (b Biquad) MagnitudeDB(f float64, fs int) float64 {
	z := cmplx.Rect(1, -2*math.Pi*f/float64(fs)) // z^-1
	num := complex(b.B0, 0) + complex(b.B1, 0)*z + complex(b.B2, 0)*z*z
	den := 1 + complex(b.A1, 0)*z + complex(b.A2, 0)*z*z
	return 20 * math.Log10(cmplx.Abs(num/den))
}

// filter runs x through the section (transposed direct form II) in place.
func (b Biquad) filter(x []float64) {
	var s1, s2 float64
	for i, v := range x {
		y := b.B0*v + s1
		s1 = b.B1*v - b.A1*y + s2
		s2 = b.B2*v - b.A2*y
		x[i] = y
	}
}

// ApplyEQ returns h through the bands, each a peaking biquad, in the time domain: what the unit's PEQ would do to
// the measured system. The tail the filters would add beyond the record is lost, as it would be in any measurement
// of that length. h is not modified.
//
// A band at or above half the sample rate (the unit accepts up to 24 kHz, which a 48 kHz record cannot carry) has
// no digital form at that rate: it is left out and returned in skipped.
func ApplyEQ(h []float64, fs int, bands []unit.Band) (out []float64, skipped []unit.Band, err error) {
	if err := unit.ValidateBands(bands); err != nil {
		return nil, nil, err
	}
	out = append([]float64(nil), h...)
	for _, b := range bands {
		if b.Fc >= float64(fs)/2 {
			skipped = append(skipped, b)
			continue
		}
		Peaking(fs, b.Fc, b.DB, b.Q).filter(out)
	}
	return out, skipped, nil
}

// Both is the channel of a measurement of both speakers together (the live measurement's sum: music's bass is the
// same in both channels, so only the two together read there). It is neither side: Side calls it "LR", and whatever
// needs one side (room EQ per side, a group's positions, Validate's left and right) refuses it.
const Both = -3

// Side is the PEQ channel ("L" or "R") a measurement belongs to: even outputs and -1 are left, odd outputs and -2
// right, which is how the unit pairs its outputs (0/1 sub, 2/3 bass/main, 4/5 mid, 6/7 high); Both is "LR".
func Side(channel int) string {
	switch {
	case channel == Both:
		return "LR"
	case channel == -1:
		return "L"
	case channel == -2:
		return "R"
	case channel >= 0 && channel%2 == 0:
		return "L"
	}
	return "R"
}

// BandsFor keeps the bands that act on the measured channel's side: that side's and those for both (channel ""). For
// Both it keeps only those for both, which is the whole EQ only when BothBands says so.
func BandsFor(bands []unit.Band, channel int) []unit.Band {
	side := Side(channel)
	out := []unit.Band{}
	for _, b := range bands {
		if b.Channel == "" || b.Channel == side {
			out = append(out, b)
		}
	}
	return out
}

// BothBands is the EQ a measurement of both speakers together goes through: bands, when every one acts on both
// sides alike. A band on one side only is an error: what it does to that speaker cannot be put into (or taken out
// of) the two heard together.
func BothBands(bands []unit.Band) ([]unit.Band, error) {
	var sided []string
	for _, b := range bands {
		if b.Channel != "" {
			side := "left"
			if b.Channel == "R" {
				side = "right"
			}
			sided = append(sided, fmt.Sprintf("%g Hz (%s)", b.Fc, side))
		}
	}
	if len(sided) > 0 {
		return nil, fmt.Errorf("the EQ has bands on one side only (%s): what they do cannot be applied to, or taken out of, both speakers measured together", strings.Join(sided, ", "))
	}
	return append([]unit.Band{}, bands...), nil
}
