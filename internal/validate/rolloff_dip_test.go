package validate

import (
	"math"
	"testing"
)

// rollsOffAt is a second-order high-pass whose −6 dB point is at hz.
func rollsOffAt(hz float64, dip func(float64) float64) Curve {
	return highPass(hz/0.7607, 2, 70, dip) // r⁴/(1+r⁴) = ¼ at r = 0.7607
}

// broadDip is a room dip depth dB deep at centre, half an octave wide (a raised cosine).
func broadDip(centre, depth float64) func(float64) float64 {
	return func(f float64) float64 {
		d := math.Abs(math.Log2(f / centre))
		if d >= 0.5 {
			return 0
		}
		return -depth * (1 + math.Cos(2*math.Pi*d)) / 2
	}
}

// A broad room dip above the speakers' roll-off is not the roll-off: the response recovers below it. (Code review,
// 2026-11-14: these read 93, 143 and 229 Hz, moving most of the room EQ's range to "below".)
func TestRollOffIsNotABroadRoomDip(t *testing.T) {
	for _, c := range []struct{ centre, depth float64 }{{80, 10}, {120, 12}, {200, 8}} {
		hz, ok := RollOff(rollsOffAt(30, broadDip(c.centre, c.depth)), 300, 600, 6)
		if !ok || hz < 28 || hz > 32 {
			t.Errorf("a %g dB dip at %g Hz over a 30 Hz roll-off reads %.1f Hz (%v)", c.depth, c.centre, hz, ok)
		}
	}
	for _, want := range []float64{45, 60} {
		if hz, ok := RollOff(rollsOffAt(want, nil), 300, 600, 6); !ok || math.Abs(hz-want) > 2 {
			t.Errorf("a %g Hz roll-off reads %.1f Hz (%v)", want, hz, ok)
		}
	}
	// Ripples under the threshold on the way down do not matter: the roll-off need not be monotone.
	ripple := func(f float64) float64 {
		if f < 38 {
			return 2 * math.Sin(2*math.Pi*math.Log2(f)*4)
		}
		return 0
	}
	if hz, ok := RollOff(rollsOffAt(45, ripple), 300, 600, 6); !ok || math.Abs(hz-45) > 2 {
		t.Errorf("a rippled 45 Hz roll-off reads %.1f Hz (%v)", hz, ok)
	}
}

// A response under the threshold from above RollOffMaxHz down is not taken as the speakers' roll-off (a room dip or
// a small speaker: either way most of what a room EQ works on would stop being scored); the crossing is still
// returned, so the caller can say what was refused.
func TestRollOffIsCappedAt100Hz(t *testing.T) {
	hz, ok := RollOff(rollsOffAt(150, nil), 300, 600, 6)
	if ok || hz < 140 || hz > 160 {
		t.Fatalf("a 150 Hz crossing: %.1f Hz, ok %v; want about 150 and not ok", hz, ok)
	}
	// A dip that runs into the roll-off without recovering reads as its upper edge, above the cap: refused.
	if hz, ok := RollOff(rollsOffAt(75, broadDip(100, 14)), 300, 600, 6); ok || hz < 100 {
		t.Fatalf("a dip joined to the roll-off was accepted at %.1f Hz", hz)
	}
	if hz, ok := RollOff(rollsOffAt(95, nil), 300, 600, 6); !ok || math.Abs(hz-95) > 3 {
		t.Fatalf("a 95 Hz roll-off: %.1f (%v)", hz, ok)
	}
	// None at all: no crossing to report.
	if hz, ok := RollOff(highPass(8, 4, 0, nil), 300, 600, 6); ok || hz != 0 {
		t.Fatalf("a speaker flat to 20 Hz: %.1f (%v)", hz, ok)
	}
}
