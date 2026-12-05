package unit_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/fim/odx/internal/unit"
)

// The author's unit on 2026-11-10: Optical 1 renamed to "minidisc" on the unit, everything else as shipped.
const renamedButtonNames = `{"aes":"AES-3","stream":"stream","coax":"coax","phono":"phono","opt1":"minidisc","rca":"RCA","opt2":"opt 2","xlr":"XLR","usb":"USB"}`

func TestParseButtonNamesKeepsOnlyTheUnitsCustomNames(t *testing.T) {
	got, err := unit.ParseButtonNames([]byte(renamedButtonNames))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[unit.Optical1] != "minidisc" {
		t.Fatalf("got %v, want only optical1 = minidisc (the rest are the unit's stock names)", got)
	}
}

func TestParseButtonNamesMapsEveryKey(t *testing.T) {
	doc := `{"aes":"a","stream":"b","coax":"c","phono":"d","opt1":"e","rca":"f","opt2":"g","xlr":"h","usb":"i","mic":"ignored","opt3":"ignored"}`
	got, err := unit.ParseButtonNames([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	want := map[unit.Source]string{unit.AES: "a", unit.Streaming: "b", unit.Coax: "c", unit.Phono: "d", unit.Optical1: "e",
		unit.RCA: "f", unit.Optical2: "g", unit.XLR: "h", unit.USB: "i"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

func TestParseButtonNamesSkipsWhatIsNotAUsableName(t *testing.T) {
	doc := `{"opt1":"  minidisc  ","opt2":"","coax":42,"rca":null,"xlr":"bad\u0007","usb":"` + strings.Repeat("x", 65) + `"}`
	got, err := unit.ParseButtonNames([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[unit.Optical1] != "minidisc" {
		t.Fatalf("got %v", got)
	}
	for _, bad := range []string{``, `[]`, `"opt1"`, `{"opt1":`} {
		if _, err := unit.ParseButtonNames([]byte(bad)); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

func TestResolveLabelsLocalThenUnitThenDefault(t *testing.T) {
	ls := unit.ResolveLabels(
		map[string]string{"optical1": "MiniDisc Pro", "coax": "TV"},
		map[unit.Source]string{unit.Optical1: "minidisc", unit.XLR: "phono stage"},
	)
	if len(ls) != len(unit.Sources) {
		t.Fatalf("%d labels, want one per source", len(ls))
	}
	for src, want := range map[unit.Source]unit.SourceLabel{
		unit.Optical1:  {Label: "MiniDisc Pro", Origin: unit.LabelLocal, Unit: "minidisc"},
		unit.Coax:      {Label: "TV", Origin: unit.LabelLocal},
		unit.XLR:       {Label: "phono stage", Origin: unit.LabelUnit, Unit: "phono stage"},
		unit.Optical2:  {Label: "Optical 2", Origin: unit.LabelDefault},
		unit.Streaming: {Label: "Streaming", Origin: unit.LabelDefault},
	} {
		if ls[src] != want {
			t.Errorf("%s = %+v, want %+v", src, ls[src], want)
		}
	}
}

func TestMatchSourceByLabelOrName(t *testing.T) {
	ls := unit.ResolveLabels(map[string]string{"coax": "TV"}, map[unit.Source]string{unit.Optical1: "minidisc"})
	for in, want := range map[string]unit.Source{
		"minidisc": unit.Optical1, "MINIDISC": unit.Optical1, " minidisc ": unit.Optical1, "optical1": unit.Optical1, "opt 1": unit.Optical1,
		"tv": unit.Coax, "coax": unit.Coax, "Optical 2": unit.Optical2, "aes-3": unit.AES, "Streaming": unit.Streaming,
	} {
		got, err := unit.MatchSource(in, ls)
		if err != nil || got != want {
			t.Errorf("%q: %v %v, want %s", in, got, err, want)
		}
	}
	if _, err := unit.MatchSource("nothing", ls); !errors.Is(err, unit.ErrInvalid) {
		t.Errorf("unknown: %v", err)
	}
}

func TestMatchSourceRefusesAnAmbiguousName(t *testing.T) {
	// The unit names two inputs alike; and a local name equals another input's own name.
	ls := unit.ResolveLabels(map[string]string{"rca": "xlr"}, map[unit.Source]string{unit.Optical1: "TV", unit.Optical2: "tv"})
	for _, in := range []string{"tv", "xlr"} {
		_, err := unit.MatchSource(in, ls)
		if !errors.Is(err, unit.ErrInvalid) || !strings.Contains(err.Error(), "ambiguous") {
			t.Errorf("%q: %v", in, err)
		}
	}
}

func TestCheckLocalLabelRefusesACollision(t *testing.T) {
	ls := unit.ResolveLabels(nil, map[unit.Source]string{unit.Optical1: "minidisc"})
	for _, c := range []struct {
		src   unit.Source
		label string
		ok    bool
	}{
		{unit.Optical1, "MiniDisc Pro", true},
		{unit.Optical1, "minidisc", true},  // its own unit name
		{unit.Optical1, "Optical 1", true}, // its own default
		{unit.Coax, "Minidisc", false},     // optical1's name
		{unit.Coax, "usb", false},          // usb's own name
		{unit.Coax, "opt2", false},         // an alias of optical2
		{unit.Coax, "Optical 2", false},    // optical2's default name
		{unit.Coax, "TV", true},
	} {
		err := unit.CheckLocalLabel(c.src, c.label, ls)
		if (err == nil) != c.ok {
			t.Errorf("%s = %q: %v", c.src, c.label, err)
		}
	}
}
