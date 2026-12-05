package validate

import "testing"

// ScoreLine is the report's own score sentence for bands scored over ts, for other checks (the live verdict) that
// reuse the rule and should read the same.
func TestScoreLineReadsAsTheReportDoes(t *testing.T) {
	ts := DefaultTolerances()
	bands := Compare(Curve{Hz: []float64{20, 40, 100, 500, 1000}, DB: []float64{5, 5, 0, 0, 0}}, func(float64) float64 { return 0 }, ts, nil)
	got := ScoreLine(bands, ts)
	want := scoreLine(bands, SpanText(ts), LimitText(ts))
	if got != want || got == "" {
		t.Fatalf("%q, want %q", got, want)
	}
}
