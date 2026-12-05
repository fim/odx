package validate

import (
	"fmt"
	"math"
)

// PreRingParams set the pre-ringing check: the energy that arrives before the impulse's main peak, measured from the
// start of the record to GuardMs before the peak (the main lobe's own rise is not pre-ringing), relative to the
// direct sound (GuardMs before the peak to directMs after it), must be at most LimitDB.
type PreRingParams struct {
	GuardMs float64 `json:"guardMs"`
	LimitDB float64 `json:"limitDb"`
}

// The limits CheckPreRing enforces (and the MCP schema publishes).
const (
	MinPreRingLimitDB = -80
	MaxPreRingLimitDB = -6
	MaxGuardMs        = 5
	// directMs is how much of the impulse after its peak counts as the direct sound: at 1 m, the first reflection
	// arrives later than this.
	directMs = 5
	// stepPreMs and stepPostMs bound the step response returned for plotting.
	stepPreMs, stepPostMs = 5, 20
	maxStepPoints         = 300
	// noiseTail is the part of the record taken as its noise floor, as internal/analysis's decay does.
	noiseTail = 0.15
	floorDB   = -120
)

// DefaultPreRing: a 0.5 ms guard and −25 dB. The limit is a judgement, not a standard: Dirac's patent example asks
// −60 dB at 5 ms ahead of the peak of a design, but a
// measurement's own noise sits at −40 to −60 dB, so a check on measured or predicted data asks the energy ratio.
func DefaultPreRing() PreRingParams { return PreRingParams{GuardMs: 0.5, LimitDB: -25} }

// CheckPreRing checks the settings.
func CheckPreRing(p PreRingParams) error {
	switch {
	case !(p.GuardMs >= 0 && p.GuardMs <= MaxGuardMs):
		return fmt.Errorf("the pre-ringing guard must be 0 to %d ms", MaxGuardMs)
	case !(p.LimitDB >= MinPreRingLimitDB && p.LimitDB <= MaxPreRingLimitDB):
		return fmt.Errorf("the pre-ringing limit must be %d to %d dB", MinPreRingLimitDB, MaxPreRingLimitDB)
	}
	return nil
}

// PreRing is the result of the check, with the step response around the peak.
type PreRing struct {
	AvailableMs float64 `json:"availableMs"` // record before the peak
	PreEnergyDB float64 `json:"preEnergyDb"` // energy before the guard, re the direct sound, noise subtracted
	PrePeakDB   float64 `json:"prePeakDb"`   // the largest excursion before the guard, re the peak
	PrePeakMs   float64 `json:"prePeakMs"`   // how long before the peak it is
	NoiseDB     float64 `json:"noiseDb"`     // the record's noise floor (RMS), re the peak
	LimitDB     float64 `json:"limitDb"`
	GuardMs     float64 `json:"guardMs"`
	Pass        bool    `json:"pass"`
	// StepTimes (ms, re the peak) and Step: the step response from stepPreMs before the peak to stepPostMs after,
	// scaled to a largest magnitude of 1.
	StepTimes []float64 `json:"stepTimes"`
	Step      []float64 `json:"step"`
}

func db10(x float64) float64 {
	if x <= 0 {
		return floorDB
	}
	return math.Max(floorDB, 10*math.Log10(x))
}

// PreRinging measures the energy ahead of h's main peak (largest magnitude).
func PreRinging(h []float64, fs int, p PreRingParams) (*PreRing, error) {
	if err := CheckPreRing(p); err != nil {
		return nil, err
	}
	if fs <= 0 || len(h) == 0 {
		return nil, fmt.Errorf("no impulse")
	}
	pk := 0
	for i, v := range h {
		if math.Abs(v) > math.Abs(h[pk]) {
			pk = i
		}
	}
	peak := math.Abs(h[pk])
	if peak == 0 {
		return nil, fmt.Errorf("the impulse is silent")
	}
	ms := func(n int) float64 { return float64(n) * 1000 / float64(fs) }
	samples := func(ms float64) int { return int(math.Round(ms * float64(fs) / 1000)) }
	guard := samples(p.GuardMs)
	end := pk - guard // the pre window is [0, end)
	if end < samples(0.5) {
		return nil, fmt.Errorf("the record holds only %.2f ms before its peak; pre-ringing needs at least %.1f ms more than the guard", ms(pk), 0.5)
	}
	tail := len(h) - int(float64(len(h))*noiseTail)
	noise := 0.0
	for _, v := range h[tail:] {
		noise += v * v
	}
	noise /= float64(len(h) - tail)
	pre, prePeak, prePeakAt := 0.0, 0.0, 0
	for i := 0; i < end; i++ {
		pre += h[i] * h[i]
		if a := math.Abs(h[i]); a > prePeak {
			prePeak, prePeakAt = a, i
		}
	}
	directEnd := min(len(h), pk+samples(directMs))
	direct := 0.0
	for i := end; i < directEnd; i++ {
		direct += h[i] * h[i]
	}
	pre -= noise * float64(end)
	direct -= noise * float64(directEnd-end)
	out := &PreRing{
		AvailableMs: ms(pk), PreEnergyDB: round2(db10(pre) - db10(direct)), PrePeakDB: round2(20 * math.Log10(math.Max(prePeak, 1e-12)/peak)),
		PrePeakMs: round2(ms(pk - prePeakAt)), NoiseDB: round2(db10(noise) - 20*math.Log10(peak)), LimitDB: p.LimitDB, GuardMs: p.GuardMs,
	}
	out.Pass = out.PreEnergyDB <= p.LimitDB
	// The step response, summed from the start of the record so a pre-ringing's contribution is in it.
	from, to := max(0, pk-samples(stepPreMs)), min(len(h), pk+samples(stepPostMs))
	sum, big := 0.0, 0.0
	steps := make([]float64, 0, to-from)
	for i := 0; i < to; i++ {
		sum += h[i]
		if i >= from {
			steps = append(steps, sum)
			big = math.Max(big, math.Abs(sum))
		}
	}
	every := max(1, (len(steps)+maxStepPoints-1)/maxStepPoints)
	for k := 0; k < len(steps); k += every {
		out.StepTimes = append(out.StepTimes, round2(ms(from+k-pk)))
		v := 0.0
		if big > 0 {
			v = steps[k] / big
		}
		out.Step = append(out.Step, math.Round(v*1e4)/1e4)
	}
	return out, nil
}
