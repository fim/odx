package mcpserver

import (
	"math"
	"strconv"
	"strings"
)

// Analysis results are grids of hundreds or thousands of numbers. An AI client pays for every digit, and four
// significant figures (0.1 dB at -30 dB, 1 Hz at 2 kHz) are more than any reading of them needs, so the tools that
// return grids round them, and thin their curves to a number of points the caller can raise.

// sigDigits is the precision analysis numbers are returned with.
const sigDigits = 4

// exact are keys whose values are positions, counts or identifiers, never measured quantities: they are returned
// exactly as the gateway gave them, whatever their type, and so is everything under them.
var exact = map[string]bool{
	"start": true, "total": true, "n": true, "count": true, "taps": true, "index": true, "fs": true,
	"channel": true, "fileChannel": true, "filterChannels": true, "outputs": true, "output": true, "fraction": true,
	"frames": true, "slices": true, "points": true, "bytes": true, "size": true, "polarity": true,
}

// isExact reports whether key names a position or count: one of exact, or ending in Index or Count.
func isExact(key string) bool {
	return exact[key] || strings.HasSuffix(key, "Index") || strings.HasSuffix(key, "Count")
}

// round rounds the fractional numbers in a decoded JSON value to sig significant digits, in place where it can.
// Whole numbers are left alone (decoded JSON cannot tell an integer field from a float one, and an integer is
// never noise), and so is anything under a key isExact names.
func round(v any, sig int) any {
	switch x := v.(type) {
	case float64:
		if x == math.Trunc(x) || math.IsNaN(x) || math.IsInf(x, 0) {
			return x
		}
		r, err := strconv.ParseFloat(strconv.FormatFloat(x, 'g', sig, 64), 64)
		if err != nil {
			return x
		}
		return r
	case []any:
		for i := range x {
			x[i] = round(x[i], sig)
		}
		return x
	case map[string]any:
		for k := range x {
			if isExact(k) {
				x[k] = roundObjects(x[k], sig)
			} else {
				x[k] = round(x[k], sig)
			}
		}
		return x
	}
	return v
}

// roundObjects leaves the numbers under an exact key as they are, but rounds inside any object found there: a key
// named like a count may hold a list of measured points (the distortion result's "points").
func roundObjects(v any, sig int) any {
	switch x := v.(type) {
	case []any:
		for i := range x {
			x[i] = roundObjects(x[i], sig)
		}
	case map[string]any:
		return round(x, sig)
	}
	return v
}

// pick returns the indices of n points spread evenly over 0..total-1, first and last included. n <= 0 or n >= total
// keeps everything.
func pick(total, n int) []int {
	if n <= 0 || n >= total {
		idx := make([]int, total)
		for i := range idx {
			idx[i] = i
		}
		return idx
	}
	if n == 1 {
		return []int{0}
	}
	idx := make([]int, n)
	for i := range idx {
		idx[i] = int(math.Round(float64(i) * float64(total-1) / float64(n-1)))
	}
	return idx
}

// thin reduces the arrays under keys in obj, which run in parallel (frequencies and their values), to n points
// taken at the same indices. Keys that are missing or not arrays are left alone. It reports whether anything was cut.
func thin(obj map[string]any, n int, keys ...string) bool {
	total := -1
	for _, k := range keys {
		if a, ok := obj[k].([]any); ok && (total < 0 || len(a) < total) {
			total = len(a)
		}
	}
	if total < 0 || n <= 0 || n >= total {
		return false
	}
	idx := pick(total, n)
	for _, k := range keys {
		a, ok := obj[k].([]any)
		if !ok {
			continue
		}
		out := make([]any, len(idx))
		for i, j := range idx {
			out[i] = a[j]
		}
		obj[k] = out
	}
	return true
}
