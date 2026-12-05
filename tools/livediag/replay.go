package main

import (
	"fmt"

	"github.com/fim/odx/internal/live"
)

// replay feeds a dump through the live engine as the gateway does (the reference ahead of the recording by its
// stamps, both in 20 ms blocks) and prints the engine's lock every ten seconds: the same run, again, offline.
func replay(mic, l, r []float64) {
	e, err := live.NewStream(live.Config{FS: fs, Inputs: 2, RealignEvery: 1})
	if err != nil {
		fmt.Println(err)
		return
	}
	const block = fs / 50
	lead := fs // the reference arrives ahead of the recording
	f32 := func(x []float64) []float32 {
		out := make([]float32, len(x))
		for i, v := range x {
			out[i] = float32(v)
		}
		return out
	}
	n := min(len(mic), len(l), len(r))
	ri := 0
	for mi := 0; mi+block <= n; mi += block {
		for ri < min(mi+lead, n) {
			end := min(ri+block, n)
			e.WriteRef(f32(l[ri:end]), f32(r[ri:end]))
			ri = end
		}
		e.Write(mic[mi : mi+block])
		if (mi/block)%(10*50) == 0 && mi > 0 {
			st := e.Status()
			fmt.Printf("replay %5.1f s: locked %v drift %+7.1f ppm offset %.4f s quality %.1f dB points %d rejected %d scatter %.1f\n",
				float64(mi)/fs, st.Locked, st.DriftPPM, st.OffsetSeconds, st.QualityDB, st.Points, st.Rejected, st.ScatterSamples)
		}
	}
	cv := e.Live(live.DefaultGrid())
	for _, sd := range cv.Sides {
		if sd.Name != "sum" {
			continue
		}
		fmt.Print("sum coherence:")
		for _, f := range []float64{50, 125, 315, 1000, 2000, 4000, 6300, 8000, 10000, 12500} {
			best, bi := 1e9, 0
			for i, h := range cv.Hz {
				if d := (h - f) * (h - f); d < best {
					best, bi = d, i
				}
			}
			fmt.Printf(" %.0f:%.2f", f, sd.Coh[bi])
		}
		fmt.Println()
	}
}
