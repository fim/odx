package roomeq_test

import (
	"testing"

	"github.com/fim/odx/internal/roomeq"
)

// A preset id, or an earlier alias of one, names that preset; anything else names none.
func TestPresetByID(t *testing.T) {
	for id, want := range map[string]string{"harman2013": "harman2013", "harman-like": "harman2013", "bk1974-like": "bk1974", "default": "default", "dolby-music": "dolby-music"} {
		p, ok := roomeq.PresetByID(id)
		if !ok || p.ID != want {
			t.Errorf("%q → %q %v, want %q", id, p.ID, ok, want)
		}
	}
	if _, ok := roomeq.PresetByID("nope"); ok {
		t.Error("an unknown id names a preset")
	}
}

// An EQ set saved before sets recorded their target is named after it by Tune ("target <preset name> <stamp>",
// without the name's bracket): the name says which preset it was designed to. Other names say nothing.
func TestInferPresetFromSetName(t *testing.T) {
	for name, want := range map[string]string{
		"target Harman 2026-11-11 21:04":                 "harman2013",
		"target Harman (Olive, Welti & McMullin 2013) x": "harman2013",
		"Harman-like room":                               "harman2013",
		"target B&K 1974 2026-11-10 20:00":               "bk1974",
		"bk1974 evening":                                 "bk1974",
		"target Dolby Atmos music room 2026-11-11 10:00": "dolby-music",
		"target Default room gain 2026-11-11 10:00":      "default",
		"target Flat 2026-11-11 10:00":                   "flat",
		"TARGET harman 2026":                             "harman2013",
	} {
		if got, ok := roomeq.InferPreset(name); !ok || got != want {
			t.Errorf("%q → %q %v, want %q", name, got, ok, want)
		}
	}
	for _, name := range []string{"room", "flat out", "late night", "before 9 Nov", "default", "bk"} {
		if got, ok := roomeq.InferPreset(name); ok {
			t.Errorf("%q → %q: says nothing about a target", name, got)
		}
	}
}
