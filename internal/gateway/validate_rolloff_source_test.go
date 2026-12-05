package gateway_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/measure"
)

// putAnalysed stores a whole-side sweep with context c, analysed (its noise floor well under its peak).
func putAnalysed(t *testing.T, dir, id string, ch int, at time.Time, h []float64, c *gateway.MeasureContext) {
	t.Helper()
	m := gateway.Measurement{ID: id, Name: id, Channel: ch, LevelDB: -32, At: at, FS: 48000, H: h, Analysis: measure.Analysis{NoiseDB: -70}, Context: c}
	b, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, id+".json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

type rollOffNotes struct {
	rollOffReport
	Notes []string `json:"notes"`
}

func getRollOffNotes(t *testing.T, h *harness, q string) rollOffNotes {
	t.Helper()
	code, _, b := h.raw("GET", "/api/validate?"+q)
	if code != 200 {
		t.Fatalf("validate %s: %d %s", q, code, b)
	}
	var r rollOffNotes
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// The takes of the unattended seat loop of 2026-11-11 are stored as subject "speaker" (the loop sent the wrong
// subject): whole sides at the seat, through the profile with its EQ, purpose validation, tagged seat-loop-1111. They
// are not 1 m speaker sweeps, and the roll-off is not read from them. (Code review, 2026-11-14: on the real store the
// report said source "speaker", ids [20261111-140801-chL], hz null, and scored from 25 Hz.)
func TestRollOffIsNotReadFromSeatLoopTakesStoredAsSpeakerSweeps(t *testing.T) {
	t0 := time.Date(2026, 11, 11, 14, 8, 1, 0, time.UTC)
	loop := func() *gateway.MeasureContext {
		return &gateway.MeasureContext{Purpose: "validation", Subject: "speaker", Tag: "seat-loop-1111", Profile: "listening room", EQSet: "custom", Bands: fixEQ,
			Chain: gateway.ChainProfile, EQ: gateway.EQApplied}
	}
	h := startValidationWith(t, func(dir string) {
		putAnalysed(t, dir, "20261111-140801-chL", -1, t0, highPassImpulse(12), loop())
		putAnalysed(t, dir, "20261111-140821-chR", -2, t0.Add(20*time.Second), highPassImpulse(12), loop())
	})
	r := getRollOffNotes(t, h, "left=vL1,vL2&right=vR1,vR2")
	for side, s := range r.RollOff.Sides {
		if s.Source != "seat" || slices.ContainsFunc(s.IDs, func(id string) bool { return strings.HasPrefix(id, "20261111-") }) {
			t.Errorf("%s: roll-off read from %s %v, want the validation positions", side, s.Source, s.IDs)
		}
	}
	if r.RollOff.Source == "speaker" {
		t.Errorf("the report claims a speaker source: %+v", r.RollOff)
	}
}

// Only an uncorrected design sweep of a whole speaker is a 1 m speaker sweep: one taken for validation, one through a
// profile's filter (in setup mode or in normal playback) and one whose subject is the seat are passed over; a sweep
// with no subject counts when its run is a speaker run.
func TestRollOffSpeakerSweepMustBeAnUncorrectedDesignSweepOfTheSpeaker(t *testing.T) {
	t0 := time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)
	ctx := func(purpose, subject, chain string) *gateway.MeasureContext {
		eq := gateway.EQUnverified
		if chain == gateway.ChainProfile {
			eq = gateway.EQApplied
		}
		return &gateway.MeasureContext{Purpose: purpose, Subject: subject, Chain: chain, EQ: eq}
	}
	h := startValidationWith(t, func(dir string) {
		// The real ones, oldest: 45 Hz.
		putAnalysed(t, dir, "goodL", -1, t0, highPassImpulse(45), ctx("design", "speaker", gateway.ChainFlat))
		byRun := ctx("design", "", gateway.ChainFlat)
		byRun.Run = &gateway.MeasureRun{ID: "speaker-20261112-090000", Kind: gateway.RunSpeaker, Take: 1}
		putAnalysed(t, dir, "goodR", -2, t0, highPassImpulse(45), byRun)
		// Newer, and none of them a 1 m speaker sweep: all at 80 Hz.
		for i, c := range []*gateway.MeasureContext{
			ctx("validation", "speaker", gateway.ChainFlat),
			ctx("design", "speaker", gateway.ChainProfileFIR),
			ctx("design", "speaker", gateway.ChainProfile),
			ctx("design", "speaker", gateway.ChainImport),
			ctx("design", "seat", gateway.ChainFlat),
			ctx("design", "", gateway.ChainFlat),
		} {
			at := t0.Add(time.Duration(i+1) * time.Hour)
			putAnalysed(t, dir, "badL"+string(rune('a'+i)), -1, at, highPassImpulse(80), c)
			putAnalysed(t, dir, "badR"+string(rune('a'+i)), -2, at, highPassImpulse(80), c)
		}
	})
	r := getRollOffNotes(t, h, "left=vL1&right=vR1")
	if l := r.RollOff.Sides["L"]; l.Source != "speaker" || len(l.IDs) != 1 || l.IDs[0] != "goodL" {
		t.Errorf("left roll-off from %+v, want goodL", l)
	}
	if rs := r.RollOff.Sides["R"]; rs.Source != "speaker" || len(rs.IDs) != 1 || rs.IDs[0] != "goodR" {
		t.Errorf("right roll-off from %+v, want goodR (a speaker run's sweep)", rs)
	}
	if r.RollOff.Hz == nil || *r.RollOff.Hz < 33 || *r.RollOff.Hz > 40 {
		t.Errorf("roll-off %+v, want the 45 Hz pair's (about 37 Hz)", r.RollOff)
	}
}

// When no roll-off is found the report says so: the source is "none" (each side still says what was read) and a note
// says the ranges are scored as asked. It never names a source for a roll-off it does not have.
func TestRollOffNotFoundIsSaid(t *testing.T) {
	t0 := time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)
	spk := &gateway.MeasureContext{Purpose: "design", Subject: "speaker", Chain: gateway.ChainFlat, EQ: gateway.EQUnverified}
	h := startValidationWith(t, func(dir string) {
		putAnalysed(t, dir, "deepL", -1, t0, highPassImpulse(5), spk)
		putAnalysed(t, dir, "deepR", -2, t0, highPassImpulse(5), spk)
	})
	r := getRollOffNotes(t, h, "left=vL1&right=vR1")
	if r.RollOff.Hz != nil || r.RollOff.FromHz != nil || r.RollOff.Source != "none" {
		t.Fatalf("roll-off %+v, want none found and source none", r.RollOff)
	}
	if l := r.RollOff.Sides["L"]; l.Source != "speaker" || l.Hz != nil || len(l.IDs) != 1 || l.IDs[0] != "deepL" {
		t.Errorf("left %+v", l)
	}
	if !slices.ContainsFunc(r.Notes, func(n string) bool {
		return strings.Contains(n, "No low-frequency roll-off was found") && strings.Contains(n, "scored as asked")
	}) {
		t.Errorf("no note says the roll-off was not found:\n%s", strings.Join(r.Notes, "\n"))
	}
	if r.Sides[0].Bands[0].Hz != 25 {
		t.Errorf("scored from %g Hz, want as asked (25)", r.Sides[0].Bands[0].Hz)
	}

	// A response under the threshold from above 100 Hz down is not believed, and the note says what was read.
	h = startValidationWith(t, func(dir string) {
		putAnalysed(t, dir, "smallL", -1, t0, highPassImpulse(200), spk)
	})
	r = getRollOffNotes(t, h, "left=vL1")
	if r.RollOff.Hz != nil || r.RollOff.Source != "none" {
		t.Fatalf("roll-off %+v, want none believed", r.RollOff)
	}
	if !slices.ContainsFunc(r.Notes, func(n string) bool { return strings.Contains(n, "100 Hz") && strings.Contains(n, "scored as asked") }) {
		t.Errorf("no note says a crossing above 100 Hz was not believed:\n%s", strings.Join(r.Notes, "\n"))
	}
}
