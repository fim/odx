package correct

import (
	"encoding/base64"
	"fmt"
	"math"
	"slices"
	"sort"

	"github.com/fim/odx/internal/fir"
)

// Outputs is the unit's output count; our own corrections go on 0–5, the tweeter outputs (6, 7) never carry one.
const Outputs = 8

// Profile builds the unit's profile files from per-output correction filters, as its cloud does: each filter on
// its output, every other output silent, and a bypass that passes the same outputs through unchanged, both as
// 32-bit integer PCM scaled to their largest coefficient (fir.EncodePCM32) with that maxCoeff in the document,
// the layout the unit stores (profile_test.go). The returned document is what the
// import endpoint takes. Our corrections are full range by design (correct.go holds a gain outside the corrected
// band), so the pass-through bypass is the same range as the filter, and they never go on a tweeter output.
//
// Like the stock app (lrAlignmentByChannel in the unit's export), it lines the filters' main lobes up by delaying
// the earlier ones by whole samples inside the file: the cloud's left filter peaks at tap 239 and the right at 240,
// and the installed file already has the left one sample late, so the alignment lives in the file (whether the
// unit also reads lrAlignmentMeta at run time is not known; the cloud's own install relies on the file). Our own designs put every lobe at DefaultDelay, so for them
// this is a no-op that guards against a design whose largest tap moves.
func Profile(filters map[int][]float32, fs int) (map[string]any, error) {
	return profile(filters, fs, nil)
}

// ProfileWith packs filters the user brings (an imported WAV), on any output including the tweeter outputs: for
// an active system the crossover is in the filters themselves. It does not judge them; the caller runs the upload
// rules (unit.ValidateImport with the same rules) on both the filter and the bypass. Its filters are placed exactly
// as given: no lobe alignment, since their relative timing is the user's design.
//
// The bypass keeps every band-limited output band-limited. DEQX's own app writes a profile's bypass as the
// crossover without the correction (docs/MULTIWAY.md §6.2); an imported filter cannot be split into the two, so an
// output whose filter is not full range (fullRange), and every tweeter output the rules protect whatever its
// filter, gets its main filter again in the bypass. Only a full-range output gets the pass-through, which is what
// the cloud writes for a passive pair and what Tune's "uncorrected" measurement wants. So selecting the bypass can
// never send a tweeter, or any driver behind a crossover, more of the band than the filter itself does; the price
// is that on such an output the bypass is not uncorrected.
func ProfileWith(filters map[int][]float32, fs int, rules fir.Rules) (map[string]any, error) {
	return profile(filters, fs, &rules)
}

// profile packs the filters: our own correction when imported is nil, the user's filters judged by those rules
// otherwise.
func profile(filters map[int][]float32, fs int, imported *fir.Rules) (map[string]any, error) {
	if len(filters) == 0 {
		return nil, fmt.Errorf("correct: no outputs to correct")
	}
	taps := 0
	outs := make([]int, 0, len(filters))
	for ch, f := range filters {
		if ch < 0 || ch >= Outputs {
			return nil, fmt.Errorf("correct: output %d does not exist", ch)
		}
		if (ch == 6 || ch == 7) && imported == nil {
			return nil, fmt.Errorf("correct: output %d is a tweeter output; a full-range correction never goes there", ch)
		}
		if len(f) == 0 {
			return nil, fmt.Errorf("correct: output %d has an empty filter", ch)
		}
		if taps == 0 {
			taps = len(f)
		} else if len(f) != taps {
			return nil, fmt.Errorf("correct: filters differ in length (%d and %d taps)", taps, len(f))
		}
		outs = append(outs, ch)
	}
	sort.Ints(outs)
	main := &fir.FIR{Rate: fs, Channels: make([][]float32, Outputs)}
	bypass := &fir.FIR{Rate: fs, Channels: make([][]float32, Outputs)}
	for ch := range main.Channels {
		main.Channels[ch] = make([]float32, taps)
		bypass.Channels[ch] = make([]float32, taps)
	}
	delays := map[int]int{}
	if imported == nil {
		delays = lobeAlignment(filters)
	}
	for _, ch := range outs {
		copy(main.Channels[ch][delays[ch]:], filters[ch])
		if imported != nil && (slices.Contains(imported.TweeterOutputs(), ch) || !fullRange(filters[ch], fs)) {
			copy(bypass.Channels[ch], main.Channels[ch])
		} else {
			bypass.Channels[ch][0] = 1
		}
	}
	mc := main.MaxCoeff()
	if mc == 0 || math.IsNaN(mc) || math.IsInf(mc, 0) {
		return nil, fmt.Errorf("correct: the filters are silent or not finite")
	}
	wav, err := main.EncodePCM32(mc)
	if err != nil {
		return nil, fmt.Errorf("correct: %w", err)
	}
	bmc := bypass.MaxCoeff() // 1 for a bypass of unit impulses, as the cloud writes it
	if bmc == 0 {
		bmc = 1 // every driven output silent in the main filter too: a silent bypass
	}
	bwav, err := bypass.EncodePCM32(bmc)
	if err != nil {
		return nil, fmt.Errorf("correct: %w", err)
	}
	return map[string]any{
		"fir":       map[string]any{"wav": base64.StdEncoding.EncodeToString(wav), "maxCoeff": mc},
		"firBypass": map[string]any{"wav": base64.StdEncoding.EncodeToString(bwav), "maxCoeff": bmc},
		"xover":     map[string]any{"title": "singleChannel", "tw": []any{}, "xf": []any{}},
	}, nil
}

// fullRangeMarginDB: a filter is full range when neither its 20–50 Hz band nor its 10–20 kHz band lies entirely
// more than this far below its peak between 20 Hz and 20 kHz. A crossover branch fails it at once (a high-pass
// even of second order at 120 Hz is more than 15 dB down across 20–50 Hz; a low-pass at 5 kHz of fourth order is
// down by more across 10–20 kHz), while a room or speaker correction, whose cuts are narrow and whose boosts are
// limited, passes: the test looks at the best gain in each band, so a notch inside it does not count. An error
// either way is one-sided: a full-range filter taken for band-limited only gets a bypass that is not uncorrected.
const fullRangeMarginDB = 15

// FullRange is whether taps at fs pass the whole audio band, as the bypass rule reads it (fullRangeMarginDB): a
// crossover branch does not, a correction does.
func FullRange(taps []float32, fs int) bool { return fullRange(taps, fs) }

// fullRange is whether taps pass the whole audio band (fullRangeMarginDB); a silent filter does not.
func fullRange(taps []float32, fs int) bool {
	resp := (&fir.FIR{Rate: fs, Channels: [][]float32{taps}}).Response(0)
	peak, low, high := math.Inf(-1), math.Inf(-1), math.Inf(-1)
	for i, m := range resp.DB {
		switch freq := resp.Freq(i); {
		case freq < 20 || freq > 20000:
			continue
		case freq <= 50:
			low = math.Max(low, m)
		case freq >= 10000:
			high = math.Max(high, m)
		}
		peak = math.Max(peak, m)
	}
	if peak < -200 { // the response's floor is -240 dB: silent
		return false
	}
	return low >= peak-fullRangeMarginDB && high >= peak-fullRangeMarginDB
}

// lobeAlignment is the delay per output that puts every filter's largest tap where the latest one is.
func lobeAlignment(filters map[int][]float32) map[int]int {
	peaks, latest := map[int]int{}, 0
	for ch, f := range filters {
		pk := 0
		for i, v := range f {
			if math.Abs(float64(v)) > math.Abs(float64(f[pk])) {
				pk = i
			}
		}
		peaks[ch], latest = pk, max(latest, pk)
	}
	out := map[int]int{}
	for ch, pk := range peaks {
		out[ch] = latest - pk
	}
	return out
}
