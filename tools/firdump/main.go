// firdump prints what each output channel of a profile's FIR holds, from a .deqx-profile.json export.
//
//	go run ./tools/firdump PROFILE.deqx-profile.json
package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"os"

	"github.com/fim/odx/internal/fir"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: firdump PROFILE.deqx-profile.json")
		os.Exit(2)
	}
	var doc map[string]json.RawMessage
	must(json.Unmarshal(read(os.Args[1]), &doc))
	for _, key := range []string{"fir", "firBypass"} {
		var sub struct {
			Wav      string  `json:"wav"`
			MaxCoeff float64 `json:"maxCoeff"`
		}
		must(json.Unmarshal(doc[key], &sub))
		b, err := base64.StdEncoding.DecodeString(sub.Wav)
		must(err)
		if sub.MaxCoeff == 0 {
			sub.MaxCoeff = 1
		}
		f, err := fir.ParseScaled(b, sub.MaxCoeff)
		must(err)
		fmt.Printf("%s: %d channels, %d taps, %d Hz, maxCoeff %v\n", key, len(f.Channels), f.Taps(), f.Rate, sub.MaxCoeff)
		for ch, taps := range f.Channels {
			pk, sum, energy, nz := 0, 0.0, 0.0, 0
			for i, v := range taps {
				if math.Abs(float64(v)) > math.Abs(float64(taps[pk])) {
					pk = i
				}
				sum += float64(v)
				energy += float64(v) * float64(v)
				if v != 0 {
					nz++
				}
			}
			fmt.Printf("  ch%d: peak %+.4f @%d  dc %+.3f (%.1f dB)  energy %.4f  nonzero %d\n", ch, taps[pk], pk, sum, 20*math.Log10(math.Max(math.Abs(sum), 1e-9)), energy, nz)
		}
		if key == "fir" && os.Getenv("FIRDUMP_RESPONSE") != "" {
			printResponse(f.Channels, f.Rate)
		}
	}
}

// printResponse prints the magnitude of every non-silent channel at 1/3-octave centres (FIRDUMP_RESPONSE=1).
func printResponse(chans [][]float32, rate int) {
	fmt.Print("  Hz    ")
	var live []int
	for ch, taps := range chans {
		for _, v := range taps {
			if v != 0 {
				live = append(live, ch)
				fmt.Printf("   ch%d", ch)
				break
			}
		}
	}
	fmt.Println()
	for hz := 20.0; hz < 21000; hz *= math.Pow(2, 1.0/3) {
		fmt.Printf("  %-6.0f", hz)
		for _, ch := range live {
			var re, im float64
			for i, v := range chans[ch] {
				a := 2 * math.Pi * hz * float64(i) / float64(rate)
				re += float64(v) * math.Cos(a)
				im -= float64(v) * math.Sin(a)
			}
			fmt.Printf(" %+5.1f", 10*math.Log10(re*re+im*im))
		}
		fmt.Println()
	}
}

func read(path string) []byte {
	b, err := os.ReadFile(path)
	must(err)
	return b
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "firdump:", err)
		os.Exit(1)
	}
}
