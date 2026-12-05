package dsp

// Convolve is the full linear convolution of a and b (length len(a)+len(b)-1), by FFT. Either empty gives nil.
func Convolve(a, b []float64) []float64 {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	out := len(a) + len(b) - 1
	n := NextPow2(out)
	x := make([]complex128, n)
	y := make([]complex128, n)
	for i, v := range a {
		x[i] = complex(v, 0)
	}
	for i, v := range b {
		y[i] = complex(v, 0)
	}
	FFT(x)
	FFT(y)
	for i := range x {
		x[i] *= y[i]
	}
	IFFT(x)
	res := make([]float64, out)
	for i := range res {
		res[i] = real(x[i])
	}
	return res
}
