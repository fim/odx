package writes_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/fim/odx/internal/writes"
)

func TestTheZeroSetAllowsNothing(t *testing.T) {
	var s writes.Set
	for _, c := range writes.Classes {
		if s.Has(c) {
			t.Errorf("the zero Set allows %s", c)
		}
	}
	if s.String() != "none" || len(s.List()) != 0 {
		t.Errorf("zero Set = %q %v", s.String(), s.List())
	}
}

func TestParse(t *testing.T) {
	for _, c := range []struct {
		in   string
		want []writes.Class
		str  string
	}{
		{"none", nil, "none"},
		{"NONE", nil, "none"},
		{"all", writes.Classes, "all"},
		{"level", []writes.Class{writes.Level}, "level"},
		{" tone , level ", []writes.Class{writes.Level, writes.Tone}, "level,tone"}, // listed in the classes' order
		{"level,level", []writes.Class{writes.Level}, "level"},
		{"level,stream,tone,profile,measure", writes.Classes, "all"},
	} {
		s, err := writes.Parse(c.in)
		if err != nil {
			t.Errorf("Parse(%q): %v", c.in, err)
			continue
		}
		if got := s.List(); !slices.Equal(got, c.want) {
			t.Errorf("Parse(%q).List() = %v, want %v", c.in, got, c.want)
		}
		if s.String() != c.str {
			t.Errorf("Parse(%q).String() = %q, want %q", c.in, s.String(), c.str)
		}
		again, err := writes.Parse(s.String())
		if err != nil || again != s {
			t.Errorf("Parse(%q) does not round-trip through %q", c.in, s.String())
		}
	}
}

func TestParseRefusesWhatItDoesNotKnow(t *testing.T) {
	for _, in := range []string{"", " ", "volume", "level,", "all,level", "none,tone", "level,,tone"} {
		if _, err := writes.Parse(in); err == nil {
			t.Errorf("Parse(%q) accepted", in)
		} else if !strings.Contains(err.Error(), "level,stream,tone,profile,measure") {
			t.Errorf("Parse(%q): %v does not list the classes", in, err)
		}
	}
}

func TestAllAndOnly(t *testing.T) {
	if writes.All().String() != "all" {
		t.Errorf("All() = %s", writes.All())
	}
	s := writes.Only(writes.Stream, writes.Measure)
	if !s.Has(writes.Stream) || !s.Has(writes.Measure) || s.Has(writes.Level) || s.String() != "stream,measure" {
		t.Errorf("Only(stream, measure) = %s", s)
	}
}

func TestEveryClassIsDescribed(t *testing.T) {
	for _, c := range writes.Classes {
		if len(c.Describe()) < 10 {
			t.Errorf("%s: %q", c, c.Describe())
		}
	}
}

// A write that needs several classes names every one that is off, in the classes' order, and the list to allow.
func TestASetsRefusalNamesEveryMissingClass(t *testing.T) {
	if got, want := writes.Only(writes.Tone).Refusal(), writes.Refusal(writes.Tone); got != want {
		t.Errorf("one class: %q, want %q", got, want)
	}
	got := writes.Only(writes.Measure, writes.Level, writes.Stream).Refusal()
	want := "writes of classes level (volume, mute and input), stream (playback through the streamer and the network player) and " +
		"measure (setup mode, sweeps, test signals, live measurement and comparisons) are off on this gateway: start odx serve with " +
		"--writes level,stream,measure (or all; env ODX_WRITES) to allow them"
	if got != want {
		t.Errorf("three classes:\n%q\nwant\n%q", got, want)
	}
	if got := writes.Only(writes.Level, writes.Tone).Missing(writes.Only(writes.Level)); got != writes.Only(writes.Tone) {
		t.Errorf("Missing = %s", got)
	}
}

func TestRefusalNamesTheClassAndTheFlag(t *testing.T) {
	msg := writes.Refusal(writes.Tone)
	for _, want := range []string{"tone", "--writes", "ODX_WRITES", writes.Tone.Describe()} {
		if !strings.Contains(msg, want) {
			t.Errorf("Refusal(tone) = %q, missing %q", msg, want)
		}
	}
}
