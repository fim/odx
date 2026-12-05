package fir_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/fim/odx/internal/fir/firtest"
)

// Our encoder writes the same bytes the unit stores, so an uploaded profile looks exactly like one of its own. The
// unit's bytes are firtest's, written there without this package and checked against a real export.
func TestEncodeMatchesTheUnitsBytes(t *testing.T) {
	b := firtest.Profile()
	var p struct{ Fir struct{ Wav string } }
	_ = json.Unmarshal(b, &p)
	orig, _ := base64.StdEncoding.DecodeString(p.Fir.Wav)
	got := factory(t).Encode()
	if !bytes.Equal(got, orig) {
		for i := range orig {
			if i >= len(got) || got[i] != orig[i] {
				t.Fatalf("differs at byte %d (len %d vs %d): ours % x, unit's % x", i, len(got), len(orig), got[max(0, i-4):min(len(got), i+12)], orig[max(0, i-4):min(len(orig), i+12)])
			}
		}
		t.Fatalf("length %d vs %d", len(got), len(orig))
	}
}
