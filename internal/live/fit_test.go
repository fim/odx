package live

import (
	"math"
	"testing"
)

// Seen live 2026-11-11: a few false alignment points (a weak correlation peak elsewhere in the ±200-sample search)
// pulled the least-squares drift to −264 ppm where the clocks differed by ~1 ppm, and smeared the response. The
// fit drops points far off the line and refits.
func TestTheDriftFitIgnoresAFewFalsePoints(t *testing.T) {
	e := &Engine{cfg: Config{FS: 48000}, b: 1}
	e.cfg.defaults()
	const ppm = 2e-6
	for i := 0; i < 30; i++ {
		c := float64(i) * 48000
		r := c*(1+ppm) + 1000
		switch i {
		case 7, 15, 22: // false matches, 150 samples off
			r += 150
		}
		e.points = append(e.points, point{c: c, r: r})
	}
	e.fit()
	if d := (e.b - 1) * 1e6; math.Abs(d-2) > 0.5 {
		t.Fatalf("drift %.1f ppm, want ~2 (the false points ignored)", d)
	}
}

// Seen live 2026-11-11 on the right speaker: its side-wall reflection arrives 0.77 ms (37 samples) after the direct
// sound and, whitened, correlates almost as strongly, so checks jumped between the two. The earliest of near-equal
// peaks is the direct sound.
func TestAStrongEchoDoesNotPullTheAlignment(t *testing.T) {
	ref := pink(1<<15, 1, 0, 0)
	pred := make([]float64, len(ref))
	for i, v := range ref {
		pred[i] = float64(v)
	}
	for _, echo := range []float64{0.9, 1.1} { // the echo just weaker, then just stronger, than the direct sound
		cap := make([]float64, len(ref))
		for i := range cap {
			d, _ := interp(ref, float64(i)-10)
			r, _ := interp(ref, float64(i)-47)
			cap[i] = d + echo*r
		}
		if got, _ := lagOf(cap, pred, 200, fs); math.Abs(got-10) > 0.5 {
			t.Errorf("echo ×%.1f: lag %.2f, want 10 (the direct sound, not the echo at 47)", echo, got)
		}
	}
}
