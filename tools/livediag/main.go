// Command livediag reads a live measurement's dump (serve --live-dump: mic.f32, refL.f32, refR.f32, raw float32
// little-endian mono at 48 kHz) and reports, window by window, how the recording lines up with the reference: the
// lag and the correlation peak broadband and in octave bands. It is for working out a bad run afterwards; it reads
// files and prints, nothing else.
//
//	go run ./tools/livediag <dump dir> [window seconds]
package main

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/cmplx"
	"os"
	"path/filepath"
	"strconv"

	"github.com/fim/odx/internal/dsp"
)

const fs = 48000

func load(path string) []float64 {
	b, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	x := make([]float64, len(b)/4)
	for i := range x {
		x[i] = float64(math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:])))
	}
	return x
}

func rms(x []float64) float64 {
	var s float64
	for _, v := range x {
		s += v * v
	}
	return math.Sqrt(s / float64(max(len(x), 1)))
}

// bandXcorr is the cross-correlation of y against x restricted to [lo, hi) Hz, normalised to the band's energies,
// as lags -maxLag..maxLag; and the peak's lag and value.
func bandXcorr(x, y []float64, lo, hi float64, maxLag int) (lag int, peak float64) {
	n := dsp.NextPow2(2 * len(x))
	X := make([]complex128, n)
	Y := make([]complex128, n)
	w := hann(len(x))
	for i := range x {
		X[i] = complex(x[i]*w[i], 0)
		Y[i] = complex(y[i]*w[i], 0)
	}
	dsp.FFT(X)
	dsp.FFT(Y)
	R := make([]complex128, n)
	var ex, ey float64
	for k := 0; k <= n/2; k++ {
		f := float64(k) * fs / float64(n)
		if f < lo || f >= hi {
			continue
		}
		R[k] = cmplx.Conj(X[k]) * Y[k]
		if k > 0 && k < n/2 {
			R[n-k] = cmplx.Conj(R[k])
		}
		ex += sq(X[k])
		ey += sq(Y[k])
	}
	dsp.IFFT(R)
	norm := math.Sqrt(ex*ey) / float64(n) * 2
	best := -1.0
	for l := -maxLag; l <= maxLag; l++ {
		v := real(R[(l+n)%n]) / max(norm, 1e-30)
		if math.Abs(v) > best {
			best, lag = math.Abs(v), l
		}
	}
	return lag, best
}

func sq(c complex128) float64 { return real(c)*real(c) + imag(c)*imag(c) }

func hann(n int) []float64 {
	w := make([]float64, n)
	for i := range w {
		w[i] = 0.5 - 0.5*math.Cos(2*math.Pi*float64(i)/float64(n-1))
	}
	return w
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: livediag <dump dir> [window seconds]")
		os.Exit(2)
	}
	dir := os.Args[1]
	win := 1.0
	if len(os.Args) > 2 {
		win, _ = strconv.ParseFloat(os.Args[2], 64)
	}
	mic := load(filepath.Join(dir, "mic.f32"))
	l := load(filepath.Join(dir, "refL.f32"))
	r := load(filepath.Join(dir, "refR.f32"))
	if os.Getenv("REPLAY") != "" {
		replay(mic, l, r)
		return
	}
	ref := make([]float64, min(len(l), len(r)))
	for i := range ref {
		ref[i] = (l[i] + r[i]) / 2
	}
	fmt.Printf("mic %.1f s (rms %.1f dBFS), reference %.1f s (rms %.1f dBFS)\n", float64(len(mic))/fs, 20*math.Log10(rms(mic)), float64(len(ref))/fs, 20*math.Log10(rms(ref)))
	// The whole-run offset first: the recording is the reference delayed by the room, the streamer and the stamps.
	seg := min(len(mic), len(ref), 20*fs)
	off, q := bandXcorr(ref[:seg], mic[:seg], 100, 4000, 3*fs)
	fmt.Printf("offset over the first %.0f s: %d samples (%.1f ms), peak %.2f\n", float64(seg)/fs, off, float64(off)/48, q)
	bands := [][2]float64{{100, 500}, {500, 2000}, {2000, 6000}, {6000, 12000}, {12000, 20000}}
	// Impulse response per window: where its peak sits (a wandering peak is timing between reference and
	// recording) and the coherence in each band (energy-weighted, over the window's segments).
	fmt.Printf("\nimpulse response per %.0f s window (segments of 32768, offset %d):\n%7s %6s %8s %6s", 2*win, off, "t (s)", "refdB", "peak", "PNR")
	for _, b := range bands {
		fmt.Printf("  %5.0f-%-5.0f", b[0], b[1])
	}
	fmt.Println()
	wn := int(2 * win * fs)
	for s := 0; s+wn+abs(off)+64 < min(len(mic), len(ref)); s += wn {
		if s+off < 0 {
			continue
		}
		x := ref[s : s+wn]
		y := mic[s+off : s+off+wn]
		at, pnr, coh, phat := irWindowPhat(x, y, 32768, bands)
		fmt.Printf("%7.1f %6.1f %8d %6.1f phat %8.2f", float64(s)/fs, 20*math.Log10(rms(x)+1e-12), at, pnr, phat)
		for _, c := range coh {
			fmt.Printf("  %11.2f", c)
		}
		fmt.Println()
	}
	fmt.Println()
	fmt.Printf("%7s %6s %7s", "t (s)", "refdB", "lag")
	for _, b := range bands {
		fmt.Printf("  %5.0f-%-5.0f", b[0], b[1])
	}
	fmt.Println()
	n := int(win * fs)
	for s := 0; s+n+abs(off)+64 < min(len(mic), len(ref)); s += n {
		x := ref[s : s+n]
		var y []float64
		if s+off < 0 {
			continue
		}
		y = mic[s+off : s+off+n]
		lag, _ := bandXcorr(x, y, 100, 20000, 400)
		fmt.Printf("%7.1f %6.1f %7d", float64(s)/fs, 20*math.Log10(rms(x)+1e-12), lag)
		for _, b := range bands {
			bl, bq := bandXcorr(x, y, b[0], b[1], 400)
			fmt.Printf("  %5.2f@%-5d", bq, bl)
		}
		fmt.Println()
	}
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
