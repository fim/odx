package validate

import (
	"fmt"
	"math"
	"strings"

	"github.com/fim/odx/internal/analysis"
)

// Side is what Summarise needs to know about one side's report.
type Side struct {
	Channel string // "L", "R", or "LR" for both speakers together
	// Bands are the scored range (Scope.Tolerances); FullBands the full range (Scope.Full), shown but not scored.
	Bands, FullBands []BandResult
	// Below are the bands under the speakers' roll-off (Scope.Below): reported apart, never scored.
	Below     []BandResult
	Simulated bool // the EQ was applied to the measurements by simulation, not measured through the unit
	PreRing   *PreRing
	// DecayBefore is the design (before the fix) measurement's decay, DecayAfter the validation one's.
	DecayBefore, DecayAfter *analysis.DecayResult
}

// signed writes a level with its sign and a real minus.
func signed(v float64, prec int) string {
	s := fmt.Sprintf("%+.*f", prec, v)
	return strings.Replace(s, "-", "−", 1)
}

func sideName(ch string) string {
	switch ch {
	case "R":
		return "Right"
	case "LR":
		return "Both speakers"
	}
	return "Left"
}

func freq(hz float64) string {
	if hz >= 1000 {
		return fmt.Sprintf("%g kHz", hz/1000)
	}
	return fmt.Sprintf("%g Hz", hz)
}

// Scope is what a report scores and what it only shows: the scored ranges and tolerances (the verdict) and the
// full range beside them.
type Scope struct {
	Tolerances, Full []Tolerance
	// Below is the part of the asked ranges under the speakers' roll-off at RollOffHz (0: not known), split off the
	// scored ranges by SplitBelow: described per side, never scored.
	Below     []Tolerance
	RollOffHz float64
}

// tally counts the bands within tolerance and finds the worst: the one furthest past (or nearest to) its limit.
func tally(bs []BandResult) (failed int, worst BandResult) {
	worst = bs[0]
	for _, b := range bs {
		if !b.Pass {
			failed++
		}
		if math.Abs(b.DeviationDB)-b.ToleranceDB > math.Abs(worst.DeviationDB)-worst.ToleranceDB {
			worst = b
		}
	}
	return failed, worst
}

// scoreLine says how many of bs are within limits, as a share, and the biggest miss: "93% of third-octave bands
// 25–500 Hz within ±3 dB (13 of 14); biggest miss +5.0 dB at 40 Hz".
func scoreLine(bs []BandResult, span, limits string) string {
	failed, worst := tally(bs)
	n := len(bs)
	what := "third-octave bands"
	if span != "" {
		what += " " + span
	}
	if failed == 0 {
		return fmt.Sprintf("all %d %s within %s (largest deviation %s dB at %s)", n, what, limits, signed(worst.DeviationDB, 1), freq(worst.Hz))
	}
	pct := int(math.Round(100 * float64(n-failed) / float64(n)))
	return fmt.Sprintf("%d%% of %s within %s (%d of %d); biggest miss %s dB at %s", pct, what, limits, n-failed, n, signed(worst.DeviationDB, 1), freq(worst.Hz))
}

// Summarise writes the report in a few plain sentences, the verdict first (naming the range and tolerance it
// scored), and says whether every scored check passed. The full range is described, not scored.
func Summarise(sides []Side, lr []LRBand, sc Scope) (lines []string, pass bool) {
	pass = true
	var body, full []string
	span, limits := SpanText(sc.Tolerances), LimitText(sc.Tolerances)
	for _, s := range sides {
		name := sideName(s.Channel)
		sim := ""
		if s.Simulated {
			sim = " The EQ is simulated on these measurements, not measured through the unit."
		}
		if len(s.FullBands) > 0 {
			full = append(full, fmt.Sprintf("%s, full range %s (not what the room EQ changes): %s.", name, SpanText(sc.Full), scoreLine(s.FullBands, "", LimitText(sc.Full))))
		}
		if len(s.Below) > 0 {
			full = append(full, belowLine(name, s.Below, sc))
		}
		if len(s.Bands) == 0 {
			continue
		}
		if failed, _ := tally(s.Bands); failed > 0 {
			pass = false
		}
		body = append(body, fmt.Sprintf("%s: %s.%s", name, scoreLine(s.Bands, span, limits), sim))
		if s.Bands[0].ErrorDB != nil {
			sum, big := 0.0, s.Bands[0]
			for _, b := range s.Bands {
				sum += math.Abs(*b.ErrorDB)
				if math.Abs(*b.ErrorDB) > math.Abs(*big.ErrorDB) {
					big = b
				}
			}
			body = append(body, fmt.Sprintf("%s: the measurement is %.1f dB from the prediction on average (largest %s dB at %s).", sideName(s.Channel), sum/float64(len(s.Bands)), signed(*big.ErrorDB, 1), freq(big.Hz)))
		}
		if pr := s.PreRing; pr != nil {
			verdict := "within the limit"
			if !pr.Pass {
				verdict, pass = "over the limit", false
			}
			body = append(body, fmt.Sprintf("%s pre-ringing: energy before the peak %s dB against the direct sound (limit %s dB), %s.", sideName(s.Channel), signed(pr.PreEnergyDB, 0), signed(pr.LimitDB, 0), verdict))
		}
		if line := decayLine(s); line != "" {
			body = append(body, line)
		}
	}
	if len(lr) > 0 {
		failed, worst, sum := 0, lr[0], 0.0
		for _, b := range lr {
			sum += b.DiffDB
			if !b.Pass {
				failed++
			}
			if math.Abs(b.DiffDB) > math.Abs(worst.DiffDB) {
				worst = b
			}
		}
		mean := sum / float64(len(lr))
		louder := "left"
		if mean < 0 {
			louder = "right"
		}
		balance := fmt.Sprintf("on average the %s side is %.1f dB louder", louder, math.Abs(mean))
		if failed == 0 {
			body = append(body, fmt.Sprintf("Left and right agree within tolerance in every band (largest difference %.1f dB at %s); %s.", math.Abs(worst.DiffDB), freq(worst.Hz), balance))
		} else {
			pass = false
			body = append(body, fmt.Sprintf("Left and right differ by more than the tolerance in %d of %d bands (largest %.1f dB at %s); %s.", failed, len(lr), math.Abs(worst.DiffDB), freq(worst.Hz), balance))
		}
	}
	scored := fmt.Sprintf("third octaves %s within %s of the target", span, limits)
	verdict := fmt.Sprintf("Pass: every check is within its limits (%s).", scored)
	if !pass {
		verdict = fmt.Sprintf("Not yet: some checks are outside their limits (scored: %s; below).", scored)
	}
	if len(body) == 0 {
		verdict, pass = "Nothing to check: no validation measurements.", false
	}
	return append(append([]string{verdict}, body...), full...), pass
}

// belowLine describes a side's bands under the speakers' roll-off: "Left, below the speakers' range (they roll off
// at 37 Hz; not scored): 25–31.5 Hz, biggest deviation −14.0 dB at 25 Hz."
func belowLine(name string, bs []BandResult, sc Scope) string {
	worst := bs[0]
	for _, b := range bs {
		if math.Abs(b.DeviationDB) > math.Abs(worst.DeviationDB) {
			worst = b
		}
	}
	why := "not scored"
	if sc.RollOffHz > 0 {
		why = fmt.Sprintf("they roll off at %s; not scored", freq(math.Round(sc.RollOffHz)))
	}
	span := freq(bs[0].Hz)
	if len(bs) > 1 {
		span = fmt.Sprintf("%g–%s", bs[0].Hz, freq(bs[len(bs)-1].Hz))
	}
	return fmt.Sprintf("%s, below the speakers' range (%s): %s, biggest deviation %s dB at %s.", name, why, span, signed(worst.DeviationDB, 1), freq(worst.Hz))
}

// decayLine names the reliable EDT changes of 10 % or more between before and after.
func decayLine(s Side) string {
	if s.DecayBefore == nil || s.DecayAfter == nil {
		return ""
	}
	var parts []string
	for _, a := range s.DecayAfter.Bands {
		for _, b := range s.DecayBefore.Bands {
			if b.Hz != a.Hz || b.EDTS == nil || a.EDTS == nil || !b.EDTReliable || !a.EDTReliable || *b.EDTS <= 0 {
				continue
			}
			if r := *a.EDTS / *b.EDTS; r < 0.9 || r > 1.1 {
				parts = append(parts, fmt.Sprintf("%s %.2f → %.2f s", freq(a.Hz), *b.EDTS, *a.EDTS))
			}
		}
	}
	if len(parts) == 0 {
		return fmt.Sprintf("%s decay: no reliable band's EDT changed by 10 %% or more.", sideName(s.Channel))
	}
	return fmt.Sprintf("%s decay (EDT, before → after): %s.", sideName(s.Channel), strings.Join(parts, "; "))
}

// ScoreLine is scoreLine for bands scored over ts: "all 14 third-octave bands 25–500 Hz within ±3 dB (largest
// deviation +2.1 dB at 40 Hz)", for checks other than the report that score by the same rule (the live verdict).
func ScoreLine(bs []BandResult, ts []Tolerance) string {
	if len(bs) == 0 {
		return ""
	}
	return scoreLine(bs, SpanText(ts), LimitText(ts))
}
