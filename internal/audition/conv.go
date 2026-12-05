package audition

import (
	"fmt"
	"math"
)

// blockSize is the convolver's partition, in frames: the head of every kernel (its first blockSize taps) runs as a
// direct-form FIR, so the convolver adds no latency, and the rest runs in the frequency domain one block behind.
// 128 balances the two halves' cost for 4096–8192 taps (BenchmarkEngine).
const blockSize = 128

// conv is a zero-latency, uniformly partitioned overlap-save convolution of one stereo stream with any number of
// stereo kernels that share its input history: the frequency-domain delay line holds the input's spectra, not a
// kernel's, so a kernel can be asked for at any block (a branch faded in by an A/B switch) and answers as if it had
// run all along. Only the kernels asked for cost anything beyond the input's one FFT per block.
//
// Output sample n of a kernel h is Σ_k h[k]·x[n−k]: the head (k < b) from the time-domain history, the tail
// (k ≥ b) as the last b samples of IFFT(Σ_{p≥1} X_{j−p}·H_p), X_i being the FFT of input blocks i−1 and i, H_p that
// of the kernel's p-th partition padded to 2b. The left and right channels share one complex FFT (l + i·r).
//
// Not safe for concurrent use.
type conv struct {
	b, n  int // block and FFT size (2b)
	parts int // tail partitions the delay line holds
	fft   *fft

	// buf holds the previous block and the current one, per channel: the head's history and the next FFT's input.
	bufL, bufR []float64
	pos        int   // frames of the current block received
	blk        int64 // counts completed blocks: a kernel's tail is valid for one
	// fdl[i] is the spectrum of the input block i blocks old (half spectrum, b+1 bins), per channel; head is fdl[0].
	fdlL, fdlR [][]complex128
	head       int
	z          []complex128 // FFT scratch
	yl, yr     []complex128 // accumulators
}

// kernel is one stereo filter prepared for a conv.
type kernel struct {
	headL, headR []float64      // the first b taps, reversed, for a dot product with the history
	hl, hr       [][]complex128 // partitions 1.. as half spectra (b+1 bins), scaled by 1/n for the inverse FFT
	tailL, tailR []float64      // the current block's tail
	tailBlk      int64          // the block tailL/R belong to; -1: none
}

// newConv makes a convolver with block b for kernels of up to taps taps.
func newConv(b, taps int) *conv {
	c := &conv{b: b, n: 2 * b, fft: newFFT(2 * b)}
	c.parts = max(0, (taps-1)/b) // partitions beyond the head
	c.bufL, c.bufR = make([]float64, c.n), make([]float64, c.n)
	c.fdlL, c.fdlR = make([][]complex128, c.parts), make([][]complex128, c.parts)
	for i := range c.fdlL {
		c.fdlL[i], c.fdlR[i] = make([]complex128, b+1), make([]complex128, b+1)
	}
	c.z = make([]complex128, c.n)
	c.yl, c.yr = make([]complex128, b+1), make([]complex128, b+1)
	return c
}

// reset forgets the input: what follows is a new stream (a new rate, a new output).
func (c *conv) reset() {
	clear(c.bufL)
	clear(c.bufR)
	for i := range c.fdlL {
		clear(c.fdlL[i])
		clear(c.fdlR[i])
	}
	c.pos, c.head = 0, 0
	c.blk++ // every kernel's tail is stale
}

// kernel prepares hl and hr (at most the taps the convolver was made for; the shorter is zero-padded).
func (c *conv) kernel(hl, hr []float64) *kernel {
	if max(len(hl), len(hr)) > (c.parts+1)*c.b {
		panic(fmt.Sprintf("audition: a kernel of %d taps for a convolver of %d", max(len(hl), len(hr)), (c.parts+1)*c.b))
	}
	k := &kernel{tailBlk: -1, tailL: make([]float64, c.b), tailR: make([]float64, c.b)}
	k.headL, k.headR = make([]float64, c.b), make([]float64, c.b)
	for i := 0; i < c.b; i++ {
		if i < len(hl) {
			k.headL[c.b-1-i] = hl[i]
		}
		if i < len(hr) {
			k.headR[c.b-1-i] = hr[i]
		}
	}
	k.hl, k.hr = make([][]complex128, c.parts), make([][]complex128, c.parts)
	scale := 1 / float64(c.n)
	for p := 1; p <= c.parts; p++ {
		clear(c.z)
		for i := 0; i < c.b; i++ {
			var l, r float64
			if j := p*c.b + i; j < len(hl) {
				l = hl[j]
			}
			if j := p*c.b + i; j < len(hr) {
				r = hr[j]
			}
			c.z[i] = complex(l*scale, r*scale)
		}
		c.fft.forward(c.z)
		k.hl[p-1], k.hr[p-1] = make([]complex128, c.b+1), make([]complex128, c.b+1)
		c.split(k.hl[p-1], k.hr[p-1])
	}
	return k
}

// split separates the spectrum in c.z of l + i·r into the half spectra of l and r.
func (c *conv) split(l, r []complex128) {
	n := c.n
	for k := 0; k <= c.b; k++ {
		a, b := c.z[k], c.z[(n-k)%n]
		bc := complex(real(b), -imag(b))
		l[k] = (a + bc) * 0.5
		d := a - bc
		r[k] = complex(imag(d)*0.5, -real(d)*0.5) // (a − b̄)/(2i)
	}
}

// process runs the frames xl, xr through the kernels ks: outs[i] receives kernel i's left and right output (each
// at least len(xl) long).
func (c *conv) process(xl, xr []float64, ks []*kernel, outs [][2][]float64) {
	b := c.b
	for at := 0; at < len(xl); {
		m := min(len(xl)-at, b-c.pos)
		copy(c.bufL[b+c.pos:], xl[at:at+m])
		copy(c.bufR[b+c.pos:], xr[at:at+m])
		for i, k := range ks {
			c.tail(k)
			ol, or := outs[i][0][at:at+m], outs[i][1][at:at+m]
			for j := 0; j < m; j++ {
				p := c.pos + j
				ol[j] = dot(k.headL, c.bufL[p+1:p+1+b]) + k.tailL[p]
				or[j] = dot(k.headR, c.bufR[p+1:p+1+b]) + k.tailR[p]
			}
		}
		c.pos += m
		at += m
		if c.pos == b {
			c.advance()
		}
	}
}

// dot is Σ a[i]·b[i] over a (b at least as long), four sums at a time so the multiplies overlap.
func dot(a, b []float64) float64 {
	b = b[:len(a)]
	var s0, s1, s2, s3 float64
	i := 0
	for ; i+4 <= len(a); i += 4 {
		s0 += a[i] * b[i]
		s1 += a[i+1] * b[i+1]
		s2 += a[i+2] * b[i+2]
		s3 += a[i+3] * b[i+3]
	}
	for ; i < len(a); i++ {
		s0 += a[i] * b[i]
	}
	return (s0 + s1) + (s2 + s3)
}

// advance closes the current block: its spectrum (with the block before) joins the delay line and it becomes the
// previous block.
func (c *conv) advance() {
	b := c.b
	if c.parts > 0 {
		for i := 0; i < c.n; i++ {
			c.z[i] = complex(c.bufL[i], c.bufR[i])
		}
		c.fft.forward(c.z)
		c.head = (c.head - 1 + c.parts) % c.parts
		c.split(c.fdlL[c.head], c.fdlR[c.head])
	}
	copy(c.bufL, c.bufL[b:])
	copy(c.bufR, c.bufR[b:])
	c.pos = 0
	c.blk++
}

// tail computes k's tail for the current block, unless it has.
func (c *conv) tail(k *kernel) {
	if k.tailBlk == c.blk {
		return
	}
	k.tailBlk = c.blk
	if c.parts == 0 {
		clear(k.tailL)
		clear(k.tailR)
		return
	}
	yl, yr := c.yl, c.yr
	clear(yl)
	clear(yr)
	for p := 0; p < c.parts; p++ {
		xl, xr := c.fdlL[(c.head+p)%c.parts], c.fdlR[(c.head+p)%c.parts]
		mac(yl, xl, k.hl[p])
		mac(yr, xr, k.hr[p])
	}
	// One inverse FFT for both: w = YL + i·YR, Hermitian halves filled in.
	n, z := c.n, c.z
	for k := 0; k <= c.b; k++ {
		l, r := yl[k], yr[k]
		z[k] = complex(real(l)-imag(r), imag(l)+real(r))
		if k > 0 && k < c.b {
			z[n-k] = complex(real(l)+imag(r), -imag(l)+real(r)) // conj(l) + i·conj(r)
		}
	}
	c.fft.inverseUnscaled(z)
	for i := 0; i < c.b; i++ {
		k.tailL[i], k.tailR[i] = real(z[c.b+i]), imag(z[c.b+i])
	}
}

// mac is y += x·h, bin by bin.
func mac(y, x, h []complex128) {
	x, h = x[:len(y)], h[:len(y)]
	for i := range y {
		a, b := x[i], h[i]
		y[i] += complex(real(a)*real(b)-imag(a)*imag(b), real(a)*imag(b)+imag(a)*real(b))
	}
}

// fft is a radix-2 complex FFT of one size with its twiddles and bit reversal worked out once.
type fft struct {
	n   int
	rev []int
	tw  []complex128 // e^{-2πik/n}, k < n/2
}

func newFFT(n int) *fft {
	if n < 2 || n&(n-1) != 0 {
		panic(fmt.Sprintf("audition: FFT size %d is not a power of two", n))
	}
	f := &fft{n: n, rev: make([]int, n), tw: make([]complex128, n/2)}
	bits := 0
	for 1<<bits < n {
		bits++
	}
	for i := range f.rev {
		r := 0
		for b := 0; b < bits; b++ {
			if i&(1<<b) != 0 {
				r |= 1 << (bits - 1 - b)
			}
		}
		f.rev[i] = r
	}
	for k := range f.tw {
		s, c := math.Sincos(-2 * math.Pi * float64(k) / float64(n))
		f.tw[k] = complex(c, s)
	}
	return f
}

// forward is the FFT in place (the same sign and scale as dsp.FFT).
func (f *fft) forward(a []complex128) {
	n := f.n
	for i, r := range f.rev {
		if i < r {
			a[i], a[r] = a[r], a[i]
		}
	}
	for size := 2; size <= n; size <<= 1 {
		half, step := size/2, n/size
		for start := 0; start < n; start += size {
			for k := 0; k < half; k++ {
				u, v := a[start+k], a[start+k+half]*f.tw[k*step]
				a[start+k], a[start+k+half] = u+v, u-v
			}
		}
	}
}

// inverseUnscaled is the inverse FFT without the 1/n (the kernels carry it).
func (f *fft) inverseUnscaled(a []complex128) {
	for i := range a {
		a[i] = complex(real(a[i]), -imag(a[i]))
	}
	f.forward(a)
	for i := range a {
		a[i] = complex(real(a[i]), -imag(a[i]))
	}
}
