package audition

import (
	"math"
	"math/rand/v2"
	"testing"

	"github.com/fim/odx/internal/dsp"
)

// direct is the reference: the full linear convolution of x and h, cut to len(x) (what a zero-latency stream
// convolver must produce sample for sample).
func direct(x, h []float64) []float64 {
	return dsp.Convolve(x, h)[:len(x)]
}

func noise(r *rand.Rand, n int) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = r.Float64()*2 - 1
	}
	return out
}

// TestConvolverMatchesDirectConvolution feeds stereo noise in chunks of awkward sizes through kernels shorter than,
// equal to and much longer than a block, and compares every output sample with the direct convolution: no latency,
// no lost or repeated samples at block edges.
func TestConvolverMatchesDirectConvolution(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for _, taps := range []int{1, 5, blockSize - 1, blockSize, blockSize + 1, 1000, 4096, 8192} {
		hl, hr := noise(r, taps), noise(r, taps)
		c := newConv(blockSize, 8192)
		k := c.kernel(hl, hr)
		n := 3*taps + 5000
		xl, xr := noise(r, n), noise(r, n)
		var yl, yr []float64
		for at := 0; at < n; {
			m := min(n-at, 1+r.IntN(3000))
			ol, or := make([]float64, m), make([]float64, m)
			c.process(xl[at:at+m], xr[at:at+m], []*kernel{k}, [][2][]float64{{ol, or}})
			yl, yr = append(yl, ol...), append(yr, or...)
			at += m
		}
		wl, wr := direct(xl, hl), direct(xr, hr)
		for i := range wl {
			if math.Abs(yl[i]-wl[i]) > 1e-9*float64(taps) || math.Abs(yr[i]-wr[i]) > 1e-9*float64(taps) {
				t.Fatalf("%d taps: sample %d is (%g, %g), want (%g, %g)", taps, i, yl[i], yr[i], wl[i], wr[i])
			}
		}
	}
}

// TestConvolverKernelsShareHistory: a kernel asked for only part-way through the stream (the branch faded in by an
// A/B switch) answers as if it had run all along, because the input's history is the convolver's, not the kernel's.
func TestConvolverKernelsShareHistory(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	ha, hb := noise(r, 3000), noise(r, 3000)
	c := newConv(blockSize, 4096)
	a, b := c.kernel(ha, ha), c.kernel(hb, hb)
	n := 20000
	x := noise(r, n)
	var got []float64
	for at := 0; at < n; {
		m := min(n-at, 777)
		ks := []*kernel{a}
		if at >= 9000 {
			ks = []*kernel{b}
		}
		out := make([]float64, m)
		c.process(x[at:at+m], x[at:at+m], ks, [][2][]float64{{out, make([]float64, m)}})
		got = append(got, out...)
		at += m
	}
	want := direct(x, hb)
	start := 9000 + 777 - 9000%777 // the first chunk that asked for b
	if 9000%777 == 0 {
		start = 9000
	}
	for i := start; i < n; i++ {
		if math.Abs(got[i]-want[i]) > 1e-8 {
			t.Fatalf("sample %d: %g, want %g", i, got[i], want[i])
		}
	}
}

func TestConvolverIsZeroLatency(t *testing.T) {
	c := newConv(blockSize, 4096)
	h := []float64{0.5, 0.25, -0.125}
	k := c.kernel(h, h)
	x := make([]float64, 10)
	x[0] = 1
	got := make([]float64, 10)
	c.process(x, x, []*kernel{k}, [][2][]float64{{got, make([]float64, len(x))}})
	for i, w := range []float64{0.5, 0.25, -0.125, 0} {
		if math.Abs(got[i]-w) > 1e-12 {
			t.Fatalf("y[%d] = %g, want %g (the impulse's answer in the same call)", i, got[i], w)
		}
	}
}

func TestConvolverReset(t *testing.T) {
	c := newConv(blockSize, 4096)
	h := noise(rand.New(rand.NewPCG(5, 6)), 2000)
	k := c.kernel(h, h)
	x := noise(rand.New(rand.NewPCG(7, 8)), 3000)
	c.process(x, x, []*kernel{k}, [][2][]float64{{make([]float64, len(x)), make([]float64, len(x))}})
	c.reset()
	imp := make([]float64, 2500)
	imp[0] = 1
	got := make([]float64, len(imp))
	c.process(imp, imp, []*kernel{k}, [][2][]float64{{got, make([]float64, len(imp))}})
	for i := range h {
		if math.Abs(got[i]-h[i]) > 1e-9 {
			t.Fatalf("after reset, y[%d] = %g, want %g: history from before leaked in", i, got[i], h[i])
		}
	}
}

func TestFFTPlanMatchesDSP(t *testing.T) {
	r := rand.New(rand.NewPCG(9, 10))
	for _, n := range []int{2, 8, 256, 4096} {
		p := newFFT(n)
		a := make([]complex128, n)
		for i := range a {
			a[i] = complex(r.Float64(), r.Float64())
		}
		b := append([]complex128(nil), a...)
		p.forward(a)
		dsp.FFT(b)
		for i := range a {
			if d := a[i] - b[i]; math.Hypot(real(d), imag(d)) > 1e-9 {
				t.Fatalf("n=%d bin %d: %v, want %v", n, i, a[i], b[i])
			}
		}
	}
}
