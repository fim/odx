package gateway_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
)

// A subject put right by hand stays as it was put: a seat loop's take patched to "speaker" (it really was one, say)
// is read as a speaker sweep from then on, in the measurement, the list and its run, and across a restart. (Code
// review, 2026-11-14: the PATCH was accepted and stored, and the take was still read as the seat by its tag.)
func TestADeliberatelyPatchedSubjectIsNotCorrectedByTheSeatLoopTag(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "m")
	loop := func() *gateway.MeasureContext {
		return &gateway.MeasureContext{Purpose: "validation", Subject: "speaker", Tag: "seat-loop-1111", Chain: gateway.ChainProfile, EQ: gateway.EQApplied}
	}
	at := time.Now().Add(-time.Hour)
	storeRaw(t, dir, []gateway.Measurement{
		{ID: "loop1", Name: "v4 -20 L 1", Channel: -1, At: at, Context: loop()},
		{ID: "loop2", Name: "v4 -20 L 2", Channel: -1, At: at.Add(time.Minute), Context: loop()},
	})
	fu := newFakeUnit(t)
	h := startWith(t, fu, gateway.Config{DataDir: dir})
	code, out := h.do("PATCH", "/api/measure/loop1", `{"context":{"subject":"speaker"}}`)
	if c := ctxOf(t, out); code != 200 || c["subject"] != "speaker" || c["subjectFrom"] != nil || c["subjectSet"] != true {
		t.Fatalf("patch: %d %v", code, out)
	}
	check := func(h *harness) {
		t.Helper()
		_, one := h.do("GET", "/api/measure/loop1", "")
		if c := ctxOf(t, one); c["subject"] != "speaker" || c["subjectFrom"] != nil || c["subjectSet"] != true {
			t.Fatalf("the patched take reads %v", c)
		}
		// The take beside it, not patched, is still read as the seat.
		_, two := h.do("GET", "/api/measure/loop2", "")
		if c := ctxOf(t, two); c["subject"] != "seat" || c["subjectFrom"] != "tag" || c["subjectSet"] != nil {
			t.Fatalf("the unpatched take reads %v", c)
		}
		for _, r := range listRuns(t, h, "?scores=0") {
			for _, s := range r["sweeps"].([]any) {
				sw := s.(map[string]any)
				if want := map[string]string{"loop1": "speaker", "loop2": "seat"}[sw["id"].(string)]; sw["subject"] != want {
					t.Errorf("run %v lists %v as %v, want %s", r["id"], sw["id"], sw["subject"], want)
				}
			}
		}
	}
	check(h)
	if b, _ := os.ReadFile(filepath.Join(dir, "loop1.json")); !strings.Contains(string(b), `"subjectSet":true`) {
		t.Fatalf("the file does not record that the subject was set by hand: %s", b)
	}
	h.stop()
	check(startWith(t, fu, gateway.Config{DataDir: dir}))
}
