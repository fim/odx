package gateway_test

import (
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
)

// A run's score depends on more than its own sweeps and target: the range it is scored over starts at the speakers'
// roll-off, read from the newest 1 m speaker sweeps. A 1 m sweep that appears (or goes) changes the score the runs
// list shows, at once. (Code review, 2026-11-14: the score was cached by the run's sweeps and target alone.)
func TestARunsScoreFollowsTheSpeakerSweepsItsRollOffIsReadFrom(t *testing.T) {
	t0 := time.Date(2026, 11, 12, 10, 0, 0, 0, time.Local)
	const run = "validate-20261112-100000"
	val := func(take int) *gateway.MeasureContext {
		return &gateway.MeasureContext{Purpose: "validation", Subject: "seat", Profile: "listening room", EQSet: "off", Chain: gateway.ChainProfile, EQ: gateway.EQApplied,
			Run: &gateway.MeasureRun{ID: run, Kind: gateway.RunValidate, Pos: 1, Take: take}}
	}
	spk := &gateway.MeasureContext{Purpose: "design", Subject: "speaker", Chain: gateway.ChainFlat, EQ: gateway.EQUnverified}
	h := startValidationWith(t, func(dir string) {
		// The seat reaches 25 Hz; the speakers at 1 m roll off at 80 Hz (−6 dB near 63 Hz).
		putAnalysed(t, dir, "rvL", -1, t0, highPassImpulse(30), val(1))
		putAnalysed(t, dir, "rvR", -2, t0.Add(20*time.Second), highPassImpulse(30), val(1))
		putAnalysed(t, dir, "spk80L", -1, t0.Add(-time.Hour), highPassImpulse(80), spk)
		putAnalysed(t, dir, "spk80R", -2, t0.Add(-time.Hour), highPassImpulse(80), spk)
	})
	scored := func() (of float64, tolerance string) {
		t.Helper()
		r := findRun(t, listRuns(t, h, ""), run)
		sc, _ := r["score"].(map[string]any)
		if sc == nil {
			t.Fatalf("run not scored: %v", r)
		}
		return sc["left"].(map[string]any)["of"].(float64), sc["tolerance"].(string)
	}
	archive := func(on string) {
		t.Helper()
		for _, id := range []string{"spk80L", "spk80R"} {
			if code, out := h.do("PATCH", "/api/measure/"+id, `{"archived":`+on+`}`); code != 200 {
				t.Fatalf("archive %s: %d %v", id, code, out)
			}
		}
	}
	withSpeaker, words := scored()
	if words == "±3 dB, 25–500 Hz" {
		t.Errorf("the score says it scored %q, the range asked, not the one it scored from the roll-off", words)
	}
	archive("true")
	fromSeat, seatWords := scored()
	if fromSeat <= withSpeaker {
		t.Fatalf("with the speaker sweeps archived the run is still scored over %g bands (%g with them)", fromSeat, withSpeaker)
	}
	if seatWords != "±3 dB, 25–500 Hz" {
		t.Errorf("scored %q from the seat", seatWords)
	}
	archive("false")
	if got, _ := scored(); got != withSpeaker {
		t.Fatalf("with the speaker sweeps back the run is scored over %g bands, want %g", got, withSpeaker)
	}
	for _, id := range []string{"spk80L", "spk80R"} {
		if code, out := h.do("DELETE", "/api/measure/"+id, ""); code != 200 {
			t.Fatalf("delete %s: %d %v", id, code, out)
		}
	}
	if got, _ := scored(); got != fromSeat {
		t.Fatalf("with the speaker sweeps deleted the run is scored over %g bands, want %g", got, fromSeat)
	}
}
