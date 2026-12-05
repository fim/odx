package compare

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// roundTrip saves s, passes the record through JSON (as the store does) and restores it.
func roundTrip(t *testing.T, s *Session, rnd func(int) int) *Session {
	t.Helper()
	b, err := json.Marshal(s.Save())
	if err != nil {
		t.Fatal(err)
	}
	var v Saved
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	r, err := Restore(v, rnd)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	return r
}

func TestABlindSessionRestoresWithItsSecret(t *testing.T) {
	s := mustNew(t, Blind, []Contender{theirs, ours, plain}, 0, seq(1, 0))
	s.SetPrediction(&Prediction{LoudnessDB: []float64{-20, -21.5, -18}, OffsetDB: []float64{-1.5, 0, -3.5}})
	s.Seat = Seat{Left: "seatL", Right: "seatR"}
	if err := s.SetTrim("2", 0.5); err != nil {
		t.Fatal(err)
	}
	if err := s.Rate("1", 4); err != nil {
		t.Fatal(err)
	}
	s.Select("3")
	r := roundTrip(t, s, seq(0))
	if got, want := viewJSON(t, r), viewJSON(t, s); got != want {
		t.Fatalf("view after restore:\n%s\nwant\n%s", got, want)
	}
	for _, l := range []string{"1", "2", "3"} {
		a, _ := s.Resolve(l)
		b, _ := r.Resolve(l)
		if a != b {
			t.Fatalf("label %s plays %d after restore, %d before", l, b, a)
		}
	}
	s.End(t0.Add(time.Minute))
	r.End(t0.Add(time.Minute))
	if got, want := viewJSON(t, r), viewJSON(t, s); got != want {
		t.Fatalf("reveal after restore:\n%s\nwant\n%s", got, want)
	}
}

func TestAnABXTestRestoresMidWayAndCarriesOn(t *testing.T) {
	s := mustNew(t, ABX, []Contender{theirs, ours}, 5, seq(1, 0, 0, 1, 1))
	for _, a := range []string{"B", "B"} {
		if _, err := s.Answer(a); err != nil {
			t.Fatal(err)
		}
	}
	s.Select("X")
	r := roundTrip(t, s, seq(0))
	if got, want := viewJSON(t, r), viewJSON(t, s); got != want {
		t.Fatalf("view after restore:\n%s\nwant\n%s", got, want)
	}
	if x, _ := r.Resolve("X"); x != 0 {
		t.Fatalf("trial 3's X is %d after restore, want 0 (A)", x)
	}
	for _, a := range []string{"A", "B", "B"} {
		if _, err := r.Answer(a); err != nil {
			t.Fatal(err)
		}
	}
	v := r.View()
	if v.Active || *v.ABX.Correct != 4 || len(v.ABX.Log) != 5 {
		t.Fatalf("result %+v", v.ABX)
	}
}

func TestALabelledSessionRestoredCanStillTurnIntoABX(t *testing.T) {
	s := mustNew(t, Labelled, []Contender{theirs, ours}, 0, seq(0))
	r := roundTrip(t, s, seq(1))
	if err := r.StartABX(5); err != nil {
		t.Fatal(err)
	}
	if x, _ := r.Resolve("X"); x != 1 {
		t.Fatal("the restored session does not draw from the random source it was given")
	}
}

func TestAnEndedSessionRestoresRevealed(t *testing.T) {
	s := mustNew(t, Blind, []Contender{theirs, ours}, 0, seq(1))
	s.End(t0.Add(time.Hour))
	r := roundTrip(t, s, seq(0))
	if r.Active() || viewJSON(t, r) != viewJSON(t, s) {
		t.Fatalf("ended: %s", viewJSON(t, r))
	}
}

func TestRestoreRefusesAnInconsistentRecord(t *testing.T) {
	good := func() Saved {
		s := mustNew(t, ABX, []Contender{theirs, ours}, 5, seq(1, 0, 0, 1, 1))
		_, _ = s.Answer("B")
		s.SetPrediction(&Prediction{LoudnessDB: []float64{-20, -21}, OffsetDB: []float64{-1, 0}})
		return s.Save()
	}
	if _, err := Restore(good(), seq(0)); err != nil {
		t.Fatalf("the good record: %v", err)
	}
	blind := func() Saved { return mustNew(t, Blind, []Contender{theirs, ours, plain}, 0, seq(1, 0)).Save() }
	for name, c := range map[string]struct {
		base   func() Saved
		break_ func(*Saved)
	}{
		"no id":               {good, func(v *Saved) { v.ID = "" }},
		"unknown mode":        {good, func(v *Saved) { v.Mode = "abc" }},
		"one contender":       {blind, func(v *Saved) { v.Contenders = v.Contenders[:1] }},
		"no profile":          {blind, func(v *Saved) { v.Contenders[1].Profile = " " }},
		"short trims":         {blind, func(v *Saved) { v.Trims = v.Trims[:2] }},
		"trim too big":        {blind, func(v *Saved) { v.Trims[0] = 7 }},
		"bad rating":          {blind, func(v *Saved) { v.Ratings[0] = 6 }},
		"not a permutation":   {blind, func(v *Saved) { v.Perm = []int{0, 0, 1} }},
		"perm out of range":   {blind, func(v *Saved) { v.Perm = []int{0, 1, 3} }},
		"shuffled labelled":   {good, func(v *Saved) { v.Perm = []int{1, 0} }},
		"trials outside ABX":  {blind, func(v *Saved) { v.Trials = []SavedTrial{{X: 0, Answer: -1}} }},
		"ABX without trials":  {good, func(v *Saved) { v.Trials = nil }},
		"X out of range":      {good, func(v *Saved) { v.Trials[2].X = 2 }},
		"answer out of range": {good, func(v *Saved) { v.Trials[0].Answer = 3 }},
		"answers with a gap":  {good, func(v *Saved) { v.Trials[0].Answer, v.Trials[1].Answer = -1, 0 }},
		"all answered, live": {good, func(v *Saved) {
			for i := range v.Trials {
				v.Trials[i].Answer = 0
			}
		}},
		"too few trials":   {good, func(v *Saved) { v.Trials = v.Trials[:1] }},
		"unknown current":  {blind, func(v *Saved) { v.Current = "A" }},
		"short prediction": {good, func(v *Saved) { v.Prediction.OffsetDB = v.Prediction.OffsetDB[:1] }},
	} {
		v := c.base()
		c.break_(&v)
		if _, err := Restore(v, seq(0)); err == nil {
			t.Errorf("%s: restored", name)
		} else if !strings.HasPrefix(err.Error(), "compare: ") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestTheLastActionAndAnIdleEndAreSaved(t *testing.T) {
	t0 := time.Date(2026, 11, 11, 16, 0, 0, 0, time.UTC)
	s, err := New("x", Labelled, []Contender{{Profile: "a"}, {Profile: "b"}}, 0, t0, func(n int) int { return 0 })
	if err != nil {
		t.Fatal(err)
	}
	if !s.Touched().Equal(t0) {
		t.Fatalf("a new comparison was last touched when it was made: %v", s.Touched())
	}
	s.Touch(t0.Add(time.Minute))
	s.EndIdle(t0.Add(time.Hour))
	s.Touch(t0.Add(2 * time.Hour)) // nothing touches an ended comparison
	r, err := Restore(s.Save(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Touched().Equal(t0.Add(time.Minute)) || !r.View().EndedIdle || r.Active() {
		t.Fatalf("restored: touched %v view %+v", r.Touched(), r.View())
	}
	// A record from before this was kept counts from its creation.
	old := s.Save()
	old.Touched, old.Ended, old.EndedIdle = time.Time{}, nil, false
	if r, _ = Restore(old, nil); !r.Touched().Equal(t0) {
		t.Fatalf("an old record: touched %v", r.Touched())
	}
	// An explicit end is not an idle one.
	r.End(t0)
	if r.View().EndedIdle {
		t.Fatal("ended by the listener, shown as idle")
	}
}

func TestAPreferenceSurvivesARestart(t *testing.T) {
	s := mustNew(t, Blind, []Contender{theirs, ours, plain}, 0, seq(1, 0))
	if err := s.Prefer("3"); err != nil {
		t.Fatal(err)
	}
	if got := roundTrip(t, s, seq(0)).View().Preference; got != "3" {
		t.Fatalf("preference after restore %q", got)
	}
	n := mustNew(t, Labelled, []Contender{theirs, ours}, 0, seq(0))
	if err := n.Prefer("none"); err != nil {
		t.Fatal(err)
	}
	if got := roundTrip(t, n, seq(0)).View().Preference; got != "none" {
		t.Fatalf("no preference after restore %q", got)
	}
	// A record that does not add up is refused: a contender that is not there. (A preference in an ABX test is one
	// older gateways wrote; it restores without it: TestAnABXRecordWithAPreferenceRestoresWithoutIt.)
	v := n.Save()
	bad := 2
	v.Preference = &bad
	if _, err := Restore(v, seq(0)); err == nil {
		t.Fatal("a preference for a third contender of two restored")
	}
}
