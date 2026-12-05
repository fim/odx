package gateway_test

import (
	"net/http"
	"strings"
	"testing"
)

// POST /api/undo/drop forgets the undo snapshot, for a page whose run has just finished: an Auto or Validate run
// makes many EQ writes of its own (EQ off, each target round, the put-back), and the snapshot left by the last of
// them is a state the run passed through and rejected, not one to offer back. (Code review, 2026-11-14.)
func TestUndoDropForgetsTheSnapshot(t *testing.T) {
	h := startSets(t, "")
	if code, out := h.do("POST", "/api/undo/drop", `{}`); code != 200 || out["dropped"] != false {
		t.Fatalf("drop with nothing to undo: %d %v", code, out)
	}
	if code, out := h.do("PUT", "/api/peq", `{"bands":[{"Fc":90,"dB":-3,"Q":5}]}`); code != 200 {
		t.Fatalf("put: %d %v", code, out)
	}
	if undoInfo(t, h) == nil {
		t.Fatal("no undo after a write")
	}
	writes := len(h.unit.calls("ParaEQServer.updateFilters"))
	if code, out := h.do("POST", "/api/undo/drop", `{}`); code != 200 || out["dropped"] != true {
		t.Fatalf("drop: %d %v", code, out)
	}
	if u := undoInfo(t, h); u != nil {
		t.Fatalf("the state still offers an undo: %v", u)
	}
	if code, out := h.do("POST", "/api/undo", `{}`); code != http.StatusConflict || !strings.Contains(out["error"].(string), "nothing to undo") {
		t.Fatalf("undo after a drop: %d %v", code, out)
	}
	if got := len(h.unit.calls("ParaEQServer.updateFilters")); got != writes {
		t.Fatal("dropping the undo wrote to the unit")
	}
	if code, out := h.do("POST", "/api/undo/drop", `{}`); code != 200 || out["dropped"] != false {
		t.Fatalf("a second drop: %d %v", code, out)
	}
	// A write after it is undoable as usual.
	if code, out := h.do("PUT", "/api/peq", `{"bands":[]}`); code != 200 {
		t.Fatalf("put: %d %v", code, out)
	}
	if undoInfo(t, h) == nil {
		t.Fatal("no undo after a later write")
	}
	// A write like every other: JSON only (a page of another origin cannot send it), and a body that is one.
	if code, _ := h.doWith("POST", "/api/undo/drop", `{}`, map[string]string{"Content-Type": "text/plain"}); code != http.StatusUnsupportedMediaType {
		t.Fatalf("drop as text/plain: %d", code)
	}
	if code, _ := h.doWith("POST", "/api/undo/drop", `{}`, map[string]string{"Content-Type": "application/json", "Origin": "http://evil.example"}); code != http.StatusForbidden {
		t.Fatalf("drop from another origin: %d", code)
	}
	if undoInfo(t, h) == nil {
		t.Fatal("a refused drop dropped the undo")
	}
}
