package fir_test

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/fir/firtest"
)

// factory returns the FIR of a profile shaped like the unit's tweeter_protected_allpass (firtest: all-pass on
// outputs 0–5, a 950 Hz high-pass on the tweeter outputs).
func factory(t *testing.T) *fir.FIR {
	t.Helper()
	b := firtest.Profile()
	var p struct {
		Fir struct {
			Wav string `json:"wav"`
		} `json:"fir"`
	}
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(p.Fir.Wav)
	if err != nil {
		t.Fatal(err)
	}
	f, err := fir.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestParseFactoryProfile(t *testing.T) {
	f := factory(t)
	if f.Rate != 48000 || len(f.Channels) != 8 || f.Taps() != 1025 {
		t.Fatalf("rate %d, %d channels, %d taps", f.Rate, len(f.Channels), f.Taps())
	}
	if f.Channels[0][512] != 1 {
		t.Fatalf("channel 0 is not a centred unit impulse")
	}
	// The tweeter high-pass, by its design: at least 60 dB down up to 800 Hz, −6 dB at 950 Hz, flat from 1.2 kHz.
	for _, c := range []struct{ f, lo, hi float64 }{{50, -200, -60}, {500, -200, -60}, {800, -200, -60}, {950, -7, -5}, {2000, -0.1, 0.1}, {10000, -0.1, 0.1}} {
		if m := f.MagnitudeDB(6, c.f); m < c.lo || m > c.hi {
			t.Errorf("ch6 @ %v Hz = %.1f dB, want %v..%v", c.f, m, c.lo, c.hi)
		}
	}
}

func TestEncodeRoundTrips(t *testing.T) {
	f := factory(t)
	g, err := fir.Parse(f.Encode())
	if err != nil {
		t.Fatal(err)
	}
	if g.Rate != f.Rate || g.Taps() != f.Taps() {
		t.Fatalf("header changed: %d Hz %d taps", g.Rate, g.Taps())
	}
	for c := range f.Channels {
		for i := range f.Channels[c] {
			if f.Channels[c][i] != g.Channels[c][i] {
				t.Fatalf("ch%d tap %d differs", c, i)
			}
		}
	}
}

func TestFactoryPassesTheSafetyChecks(t *testing.T) {
	if problems := fir.Check(factory(t), fir.DefaultRules()); len(problems) != 0 {
		t.Fatalf("factory profile failed: %v", problems)
	}
}

func expectProblem(t *testing.T, f *fir.FIR, rules fir.Rules, want string) {
	t.Helper()
	problems := fir.Check(f, rules)
	for _, p := range problems {
		if strings.Contains(p, want) {
			return
		}
	}
	t.Fatalf("problems %v do not mention %q", problems, want)
}

func TestCheckCatchesAFullRangeTweeter(t *testing.T) {
	f := factory(t)
	copy(f.Channels[7], f.Channels[0]) // pass-through on high R: full range into the tweeter
	expectProblem(t, f, fir.DefaultRules(), "channel 7 (high R)")
	rules := fir.DefaultRules()
	rules.FullRangeOnHighOutputs = true
	if problems := fir.Check(f, rules); len(problems) != 0 {
		t.Fatalf("override ignored: %v", problems)
	}
	if got := rules.TweeterOutputs(); len(got) != 0 {
		t.Fatalf("with full-range speakers on 6 and 7 there are no tweeter outputs, got %v", got)
	}
	if got := fir.DefaultRules().TweeterOutputs(); len(got) != 2 || got[0] != 6 || got[1] != 7 {
		t.Fatalf("tweeter outputs %v, want [6 7]", got)
	}
}

// highPass is a linear-phase windowed-sinc (Blackman) high-pass: n taps (odd), -6 dB at fc, about 74 dB of
// stopband, a transition about 5.5×48000/n wide.
func highPass(n int, fc float64) []float32 {
	out := make([]float32, n)
	m := n / 2
	for k := range out {
		x := float64(k - m)
		lp := 2 * fc / 48000
		if x != 0 {
			lp = math.Sin(2*math.Pi*fc/48000*x) / (math.Pi * x)
		}
		w := 0.42 - 0.5*math.Cos(2*math.Pi*float64(k)/float64(n-1)) + 0.08*math.Cos(4*math.Pi*float64(k)/float64(n-1))
		out[k] = float32(-lp * w)
	}
	out[m] += 1
	return out
}

// The tweeter rule's edge is 500 Hz unless the importer states a higher one (the tweeter's real protection
// frequency); then the filter must be 20 dB down from 0.4× that edge to the edge and 30 dB down below 0.4× it. A
// stated edge can only tighten the rule: below 500 Hz it is refused.
func TestTheTweeterRuleTakesAStatedEdge(t *testing.T) {
	f := factory(t) // its high-pass is flat from about 1 kHz
	if problems := fir.Check(f, fir.DefaultRules()); len(problems) != 0 {
		t.Fatalf("the factory profile fails the default rule: %v", problems)
	}
	at2k, err := fir.DefaultRules().WithTweeterEdge(2000)
	if err != nil {
		t.Fatal(err)
	}
	expectProblem(t, f, at2k, "channel 6 (high L) is not high-passed for a tweeter: up to")
	expectProblem(t, f, at2k, "below 800 Hz")
	expectProblem(t, f, at2k, "from 800 to 2000 Hz")

	g := factory(t)
	hp := highPass(1025, 3000) // a tweeter crossed at 3 kHz: deep stopband below about 2.7 kHz
	g.Channels[6], g.Channels[7] = hp, append([]float32(nil), hp...)
	if problems := fir.Check(g, at2k); len(problems) != 0 {
		t.Fatalf("a 3 kHz high-pass fails a 2 kHz edge: %v", problems)
	}
	for _, bad := range []float64{-1, 100, 499, 24001} {
		if _, err := fir.DefaultRules().WithTweeterEdge(bad); err == nil {
			t.Errorf("edge %v Hz was taken", bad)
		}
	}
	if r, err := fir.DefaultRules().WithTweeterEdge(0); err != nil || r.HighEdgeHz != fir.TweeterEdgeHz {
		t.Errorf("no stated edge: %v %v, want the default", r.HighEdgeHz, err)
	}
	// A Rules value with a lower edge than the default (built by hand) is checked at the default.
	low := fir.DefaultRules()
	low.HighEdgeHz = 50
	h := factory(t)
	copy(h.Channels[7], h.Channels[0])
	expectProblem(t, h, low, "channel 7 (high R)")
}

func TestCheckCatchesExcessGain(t *testing.T) {
	f := factory(t)
	for i := range f.Channels[2] {
		f.Channels[2][i] *= 10 // +20 dB
	}
	expectProblem(t, f, fir.DefaultRules(), "channel 2 (bass L)")
}

func TestCheckCatchesFormatProblems(t *testing.T) {
	f := factory(t)
	f.Channels[3][10] = float32(math.NaN())
	expectProblem(t, f, fir.DefaultRules(), "not finite")

	g := factory(t)
	g.Channels = g.Channels[:2]
	expectProblem(t, g, fir.DefaultRules(), "8 channels")

	h := factory(t)
	h.Rate = 44100
	expectProblem(t, h, fir.DefaultRules(), "48000")

	long := factory(t)
	for c := range long.Channels {
		long.Channels[c] = append(long.Channels[c], make([]float32, 4000)...)
	}
	expectProblem(t, long, fir.DefaultRules(), "taps")
}

func TestParseRejectsNonFloatWAV(t *testing.T) {
	b := factory(t).Encode()
	b[20] = 1  // fmt tag: integer PCM, which the unit uses at 32 bits (see TestParseScaledRecoversTheUnitsIntegerProfiles) …
	b[34] = 16 // … but never at 16
	if _, err := fir.Parse(b); err == nil {
		t.Fatal("16-bit PCM accepted")
	}
	if _, err := fir.Parse([]byte("RIFF")); err == nil {
		t.Fatal("truncated file accepted")
	}
}

// impulse returns a FIR whose channels are centred unit impulses, except the tweeter channels, which copy the
// factory high-pass.
func withChannel(t *testing.T, ch int, coeffs []float32) *fir.FIR {
	t.Helper()
	f := factory(t)
	f.Channels[ch] = coeffs
	return f
}

// sine adds a windowed tone at freq with the given peak gain into a centred impulse: a narrow resonance.
func resonance(n int, freq, gain float64) []float32 {
	out := make([]float32, n)
	out[n/2] = 1
	for k := range out {
		x := float64(k - n/2)
		w := 0.5 + 0.5*math.Cos(2*math.Pi*x/float64(n)) // Hann over the whole filter: very narrow in frequency
		out[k] += float32(2 * gain / float64(n) * w * math.Cos(2*math.Pi*freq*x/48000))
	}
	return out
}

func TestCheckFindsANarrowPeakBetweenGridPoints(t *testing.T) {
	f := withChannel(t, 2, resonance(1025, 10300, 60)) // ~+30 dB at 10.3 kHz, about 100 Hz wide
	expectProblem(t, f, fir.DefaultRules(), "channel 2 (bass L)")
}

func TestCheckFindsGainAbove20kHz(t *testing.T) {
	f := withChannel(t, 3, resonance(1025, 22000, 60))
	expectProblem(t, f, fir.DefaultRules(), "channel 3 (bass R)")
}

// A tweeter filter that is flat at low frequencies but has notches exactly at 200 Hz and 500 Hz must not pass.
func TestTweeterRuleIsNotFooledByNotches(t *testing.T) {
	n := 1025
	h := make([]float32, n)
	h[n/2] = 1
	for _, notch := range []float64{200, 500} {
		// subtract a narrow tone of unit gain at the notch frequency: deep null there, ~0 dB elsewhere below
		r := resonance(n, notch, 1)
		for k := range h {
			if k != n/2 {
				h[k] -= r[k]
			} else {
				h[k] -= r[k] - 1
			}
		}
	}
	f := withChannel(t, 6, h)
	expectProblem(t, f, fir.DefaultRules(), "channel 6 (high L)")
}

// The unit exports cloud-made profiles as it stores them (maple_a1_room, 2026-11-08): WAVE_FORMAT_EXTENSIBLE
// 32-bit PCM, normalised so the largest coefficient is full scale, with the real peak beside the file as maxCoeff,
// under a streaming RIFF/data size and a fact chunk.
func extensibleHeader(dataSize uint32) []byte {
	fmtBody, _ := hex.DecodeString("feff080080bb00000070170020002000160020003f0600000100000000001000800000aa00389b71")
	var b bytes.Buffer
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(0x7ffff048))
	b.WriteString("WAVE")
	b.WriteString("fmt ")
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(fmtBody)))
	b.Write(fmtBody)
	b.WriteString("fact")
	_ = binary.Write(&b, binary.LittleEndian, uint32(4))
	_ = binary.Write(&b, binary.LittleEndian, uint32(0x03ffff80))
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, dataSize)
	return b.Bytes()
}

func TestParseScaledRecoversTheUnitsIntegerProfiles(t *testing.T) {
	const frames = 64
	data := make([]byte, 4*8*frames)
	peak, half := int32(math.MaxInt32), int32(-1<<30)
	binary.LittleEndian.PutUint32(data[4*2:], uint32(peak))       // frame 0, channel 2: the peak
	binary.LittleEndian.PutUint32(data[4*(8*5+3):], uint32(half)) // frame 5, channel 3: half scale, negative
	f, err := fir.ParseScaled(append(extensibleHeader(0x7ffff000), data...), 0.7114)
	if err != nil {
		t.Fatal(err)
	}
	if f.Rate != 48000 || len(f.Channels) != 8 || f.Taps() != frames {
		t.Fatalf("parsed %d ch, %d taps, rate %d", len(f.Channels), f.Taps(), f.Rate)
	}
	if got := f.Channels[2][0]; math.Abs(float64(got)-0.7114) > 1e-6 {
		t.Fatalf("peak coefficient %v, want 0.7114", got)
	}
	if got := f.Channels[3][5]; math.Abs(float64(got)+0.3557) > 1e-6 {
		t.Fatalf("half-scale coefficient %v, want -0.3557", got)
	}
	// Without the document's scale, full scale is 1.
	g, err := fir.Parse(append(extensibleHeader(uint32(len(data))), data...))
	if err != nil || math.Abs(float64(g.Channels[2][0])-1) > 1e-6 {
		t.Fatalf("Parse of integer data: %v, peak %v", err, g.Channels[2][0])
	}
	if _, err := fir.ParseScaled(data, 0); err == nil {
		t.Fatal("a zero scale was accepted")
	}
}

// EncodePCM32 writes the unit's integer layout exactly: the streaming header DEQX writes, samples truncated from
// coeff × (2³¹−1) / maxCoeff, so the largest coefficient is full scale and ParseScaled recovers it.
func TestEncodePCM32WritesTheUnitsIntegerLayout(t *testing.T) {
	f := &fir.FIR{Rate: 48000, Channels: make([][]float32, 8)}
	for c := range f.Channels {
		f.Channels[c] = make([]float32, 16)
	}
	f.Channels[2][0], f.Channels[3][5], f.Channels[3][6] = 0.5, -0.25, 1e-9
	if mc := f.MaxCoeff(); mc != 0.5 {
		t.Fatalf("MaxCoeff %v, want 0.5", mc)
	}
	b, err := f.EncodePCM32(0.5)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b[:80], extensibleHeader(0x7ffff000)) || len(b) != 80+16*32 {
		t.Fatalf("header %x (%d bytes)", b[:80], len(b))
	}
	sample := func(frame, ch int) int32 { return int32(binary.LittleEndian.Uint32(b[80+(frame*8+ch)*4:])) }
	if sample(0, 2) != math.MaxInt32 || sample(5, 3) != -(math.MaxInt32/2) || sample(6, 3) != 4 {
		t.Fatalf("samples %d %d %d, want %d %d 4 (truncated)", sample(0, 2), sample(5, 3), sample(6, 3), math.MaxInt32, -(math.MaxInt32 / 2))
	}
	g, err := fir.ParseScaled(b, 0.5)
	if err != nil || g.Channels[2][0] != 0.5 || g.Channels[3][5] != -0.25 {
		t.Fatalf("round trip: %v %v %v", err, g.Channels[2][0], g.Channels[3][5])
	}
}

// EncodePCM32 refuses what it cannot write: no channels, ragged channels, or a scale that is not a finite positive
// number.
func TestEncodePCM32RefusesNonsense(t *testing.T) {
	ok := &fir.FIR{Rate: 48000, Channels: [][]float32{{1, 0}, {0, 0}}}
	for _, mc := range []float64{0, -1, math.NaN(), math.Inf(1)} {
		if _, err := ok.EncodePCM32(mc); err == nil {
			t.Errorf("maxCoeff %v accepted", mc)
		}
	}
	for _, f := range []*fir.FIR{{Rate: 48000}, {Rate: 48000, Channels: [][]float32{{1, 0}, {0}}}} {
		if _, err := f.EncodePCM32(1); err == nil {
			t.Errorf("%d channels %v accepted", len(f.Channels), f.Channels)
		}
	}
}
