package rew_test

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/fim/odx/internal/rew"
)

// A REW "Export filter settings as text" file for the Generic equaliser.
const generic = `Filter Settings file

Room EQ V5.31
Dated: 19-Oct-2026 20:51:12

Notes:Listening room, left

Equaliser: Generic
Listening room L
Filter  1: ON  PK       Fc   41.50 Hz  Gain  -9.20 dB  Q  5.000
Filter  2: ON  PK       Fc   63.0 Hz   Gain  -3.0 dB   Q  2.10
Filter  3: OFF PK       Fc   1000 Hz   Gain  2.0 dB    Q  1.0
Filter  4: ON  None
Filter  5: ON  PK       Fc   12500 Hz  Gain  1.5 dB    Q  0.707
`

func TestParseGenericPeaking(t *testing.T) {
	bands, err := rew.Parse(generic)
	if err != nil {
		t.Fatal(err)
	}
	want := []rew.Band{{Fc: 41.5, DB: -9.2, Q: 5}, {Fc: 63, DB: -3, Q: 2.1}, {Fc: 12500, DB: 1.5, Q: 0.707}}
	if len(bands) != len(want) {
		t.Fatalf("bands = %+v", bands)
	}
	for i := range want {
		if bands[i] != want[i] {
			t.Errorf("band %d = %+v, want %+v", i, bands[i], want[i])
		}
	}
}

func TestParseRejectsFiltersTheUnitCannotDo(t *testing.T) {
	text := "Filter  1: ON  PK  Fc 50 Hz Gain -3 dB Q 2\nFilter  2: ON  LS  Fc 100 Hz Gain 4 dB\nFilter  3: ON  HP  Fc 30 Hz\n"
	_, err := rew.Parse(text)
	if !errors.Is(err, rew.ErrUnsupported) {
		t.Fatalf("err = %v, want ErrUnsupported", err)
	}
	for _, s := range []string{"filter 2", "LS", "filter 3", "HP"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("error %q does not name %q", err, s)
		}
	}
}

func TestParseConvertsBandwidthToQ(t *testing.T) {
	bands, err := rew.Parse("Filter  1: ON  PK  Fc 50 Hz Gain -3 dB BW Oct 0.5\n")
	if err != nil || len(bands) != 1 {
		t.Fatalf("%v %+v", err, bands)
	}
	if math.Abs(bands[0].Q-2.871) > 1e-3 { // √(2^0.5) / (2^0.5 − 1)
		t.Fatalf("Q %.4f from BW Oct 0.5, want 2.871", bands[0].Q)
	}
}

func TestParseNeedsAtLeastOneFilterLine(t *testing.T) {
	if _, err := rew.Parse("hello\nworld\n"); err == nil {
		t.Fatal("text with no filter lines accepted")
	}
	if bands, err := rew.Parse("Filter  1: OFF PK Fc 50 Hz Gain -3 dB Q 2\n"); err != nil || len(bands) != 0 {
		t.Fatalf("all-off file: %v %v", bands, err)
	}
}

func TestParseHandlesWindowsLineEndingsAndCommaDecimals(t *testing.T) {
	bands, err := rew.Parse("Filter  1: ON  PK  Fc 63,5 Hz  Gain -3,25 dB  Q 2,5\r\n")
	if err != nil || len(bands) != 1 || bands[0] != (rew.Band{Fc: 63.5, DB: -3.25, Q: 2.5}) {
		t.Fatalf("bands = %+v err = %v", bands, err)
	}
}

// Equalizer APO (and Peace, AutoEQ) write the same family of lines: an optional filter number, "BW Oct" in place
// of Q, "Preamp:" lines, and "Channel:" lines that scope what follows.
func TestParseEqualizerAPO(t *testing.T) {
	text := `Preamp: -6.5 dB
Channel: L
Filter: ON PK Fc 50 Hz Gain -10 dB Q 2.5
Filter 2: ON PK Fc 100 Hz Gain -3 dB BW Oct 1
Channel: R
Filter: ON PEQ Fc 60.5 Hz Gain -4 dB Q 5
Channel: all
Filter: ON Modal Fc 120 Hz Gain -2 dB Q 8
`
	bands, err := rew.Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	if len(bands) != 4 {
		t.Fatalf("%d bands: %+v", len(bands), bands)
	}
	if bands[0].Channel != "L" || bands[0].Fc != 50 || bands[0].DB != -10 || bands[0].Q != 2.5 {
		t.Errorf("band 0 %+v", bands[0])
	}
	if bands[1].Channel != "L" || math.Abs(bands[1].Q-1.4142) > 1e-3 { // BW 1 octave → Q √2
		t.Errorf("band 1 %+v, want Q 1.414 from BW Oct 1", bands[1])
	}
	if bands[2].Channel != "R" || bands[3].Channel != "" {
		t.Errorf("channel scoping: %+v %+v", bands[2], bands[3])
	}
	if _, err := rew.Parse("Channel: C\nFilter: ON PK Fc 50 Hz Gain -1 dB Q 1"); !errors.Is(err, rew.ErrUnsupported) {
		t.Errorf("a filter on a centre channel should be refused, got %v", err)
	}
	// A channel the unit lacks is only a problem when a filter is scoped to it.
	if b, err := rew.Parse("Channel: C\nDelay: 5 ms\nChannel: L R\nFilter: ON PK Fc 50 Hz Gain -1 dB Q 1"); err != nil || len(b) != 1 || b[0].Channel != "" {
		t.Errorf("an unused centre channel should pass: %v %+v", err, b)
	}
	r, err := rew.ParseAll(text)
	if err != nil || r.PreampDB != -6.5 {
		t.Errorf("preamp: %v %+v", err, r)
	}
	if _, err := rew.Parse("Filter: ON LS Fc 100 Hz Gain 3 dB"); !errors.Is(err, rew.ErrUnsupported) {
		t.Errorf("a shelf should still be refused, got %v", err)
	}
}

// The EQ designer exports Equalizer APO text (web/static/eqmath.js; web/test/eqmath.test.mjs checks it writes exactly
// eq-export.txt for the bands in eq-export.json). Reading that text back must give the enabled bands, in order, on
// their channels, with the preamp: a designer export round-trips through the main page's REW import.
func TestParseReadsTheEQDesignerExport(t *testing.T) {
	text, err := os.ReadFile("../../web/test/fixtures/eq-export.txt")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile("../../web/test/fixtures/eq-export.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Bands []struct {
			Fc, DB, Q float64
			Channel   string
			On        bool
		}
		PreampDB float64
	}
	if err := json.Unmarshal(doc, &fx); err != nil {
		t.Fatal(err)
	}
	var want []rew.Band
	for _, b := range fx.Bands {
		if b.On {
			want = append(want, rew.Band{Fc: b.Fc, DB: b.DB, Q: b.Q, Channel: b.Channel})
		}
	}
	r, err := rew.ParseAll(string(text))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Bands) != len(want) {
		t.Fatalf("read %+v, want %+v", r.Bands, want)
	}
	for i := range want {
		if r.Bands[i] != want[i] {
			t.Errorf("band %d = %+v, want %+v", i, r.Bands[i], want[i])
		}
	}
	if r.PreampDB != fx.PreampDB {
		t.Errorf("preamp %v, want %v", r.PreampDB, fx.PreampDB)
	}
}
