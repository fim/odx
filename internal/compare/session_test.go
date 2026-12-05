package compare

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

var (
	theirs = Contender{Profile: "maple_a1_room", EQ: "micstand 9 Nov"}
	ours   = Contender{Profile: "maple_v3_micstand", EQ: "micstand 9 Nov"}
	plain  = Contender{Profile: "maple_v3_micstand", Bypass: true, EQ: EQOff}
	t0     = time.Date(2026, 11, 10, 20, 0, 0, 0, time.UTC)
)

// seq is a deterministic stand-in for the random source: it returns its values in turn (mod n).
func seq(vals ...int) func(int) int {
	i := 0
	return func(n int) int {
		v := vals[i%len(vals)] % n
		i++
		return v
	}
}

func mustNew(t *testing.T, mode Mode, cs []Contender, trials int, rnd func(int) int) *Session {
	t.Helper()
	s, err := New("c1", mode, cs, trials, t0, rnd)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func viewJSON(t *testing.T, s *Session) string {
	t.Helper()
	b, err := json.Marshal(s.View())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestLabelledShowsEverything(t *testing.T) {
	s := mustNew(t, Labelled, []Contender{theirs, ours, plain}, 0, seq(0))
	s.SetPrediction(&Prediction{LoudnessDB: []float64{-20, -21.5, -18}, OffsetDB: []float64{-1.5, 0, -3.5}})
	if got := strings.Join(s.Labels(), ","); got != "A,B,C" {
		t.Fatalf("labels %s", got)
	}
	for label, want := range map[string]int{"A": 0, "b": 1, " C ": 2} {
		if i, err := s.Resolve(label); err != nil || i != want {
			t.Fatalf("resolve %q = %d, %v", label, i, err)
		}
	}
	if err := s.SetTrim("A", 0.5); err != nil {
		t.Fatal(err)
	}
	if got := s.OffsetDB(0); got != -1.0 {
		t.Fatalf("offset with trim = %v", got)
	}
	v := s.View()
	if v.Blind || len(v.Labels) != 3 || v.Labels[0].Contender == nil || v.Labels[0].Contender.Profile != "maple_a1_room" {
		t.Fatalf("view %+v", v)
	}
	if v.Labels[0].OffsetDB == nil || *v.Labels[0].OffsetDB != -1 || *v.Labels[0].PredictedDB != -1.5 || v.Labels[0].TrimDB != 0.5 {
		t.Fatalf("A = %+v", v.Labels[0])
	}
	if _, err := s.Resolve("X"); err == nil {
		t.Fatal("X in a labelled comparison")
	}
	if _, err := s.Resolve("D"); err == nil {
		t.Fatal("D with three contenders")
	}
}

// Blind: neutral labels in a secret order. Nothing in the view, the JSON included, says which is which (not even
// the offsets, which would identify them) until the end; then the reveal agrees with what was played.
func TestBlindHidesTheMappingUntilTheEnd(t *testing.T) {
	s := mustNew(t, Blind, []Contender{theirs, ours, plain}, 0, seq(1, 0)) // a fixed shuffle
	s.SetPrediction(&Prediction{LoudnessDB: []float64{-20, -21.5, -18}, OffsetDB: []float64{-1.5, 0, -3.5}})
	if got := strings.Join(s.Labels(), ","); got != "1,2,3" {
		t.Fatalf("labels %s", got)
	}
	played := map[string]int{}
	for _, l := range s.Labels() {
		i, err := s.Resolve(l)
		if err != nil {
			t.Fatal(err)
		}
		played[l] = i
	}
	if played["1"] == 0 && played["2"] == 1 && played["3"] == 2 {
		t.Fatal("this shuffle should not be the identity")
	}
	if err := s.Rate("2", 4); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTrim("3", -0.5); err != nil {
		t.Fatal(err)
	}
	s.Select("2")
	js := viewJSON(t, s)
	for _, leak := range []string{"maple", "micstand", "bypass", "offsetDb", "predictedDb", "loudnessDb", "-1.5", "-3.5"} {
		if strings.Contains(js, leak) {
			t.Fatalf("blind view leaks %q: %s", leak, js)
		}
	}
	if !s.View().Blind || s.View().Current != "2" || s.View().Labels[1].Rating != 4 || s.View().Labels[2].TrimDB != -0.5 {
		t.Fatalf("view %s", js)
	}
	s.End(t0.Add(time.Minute))
	v := s.View()
	if v.Active || v.Ended == nil {
		t.Fatalf("not ended: %+v", v)
	}
	all := []Contender{theirs, ours, plain}
	for _, lv := range v.Labels {
		if lv.Contender == nil || *lv.Contender != all[played[lv.Label]] || lv.OffsetDB == nil {
			t.Fatalf("reveal of %s = %+v, played contender %d", lv.Label, lv, played[lv.Label])
		}
	}
}

func TestABXTrialsScoreAndReveal(t *testing.T) {
	// X is B, A, B, B, A for the five trials.
	s := mustNew(t, ABX, []Contender{theirs, ours}, 5, seq(1, 0, 1, 1, 0))
	s.SetPrediction(&Prediction{LoudnessDB: []float64{-20, -21}, OffsetDB: []float64{-1, 0}})
	if got := strings.Join(s.Labels(), ","); got != "A,B,X" {
		t.Fatalf("labels %s", got)
	}
	// A and B are known in ABX; X is the hidden one.
	if i, _ := s.Resolve("A"); i != 0 {
		t.Fatal("A")
	}
	if i, _ := s.Resolve("x"); i != 1 {
		t.Fatalf("X in trial 1 = %d", i)
	}
	if err := s.SetTrim("X", 1); err == nil {
		t.Fatal("trimming X would move A or B audibly and give X away")
	}
	if err := s.Rate("A", 3); err == nil {
		t.Fatal("ABX has no ratings")
	}
	s.Select("X")
	answers := []string{"B", "A", "A", "B", "A"} // four right, trial 3 wrong
	for n, a := range answers {
		js := viewJSON(t, s)
		if strings.Contains(js, `"log"`) || strings.Contains(js, `"correct"`) || strings.Contains(js, `"pValue"`) {
			t.Fatalf("trial %d: the view reveals results: %s", n+1, js)
		}
		if strings.Contains(js, "offsetDb") {
			t.Fatalf("ABX view shows offsets: %s", js)
		}
		v := s.View()
		if v.ABX.Trial != n+1 || v.ABX.Answered != n {
			t.Fatalf("progress %+v", v.ABX)
		}
		if n == 1 && v.Current != "" {
			t.Fatalf("after an answer X means another contender, so nothing is selected; current %q", v.Current)
		}
		done, err := s.Answer(a)
		if err != nil {
			t.Fatal(err)
		}
		if done != (n == len(answers)-1) {
			t.Fatalf("done after trial %d = %v", n+1, done)
		}
	}
	v := s.View()
	if v.Active || v.ABX.Correct == nil || *v.ABX.Correct != 4 || v.ABX.Answered != 5 {
		t.Fatalf("result %+v", v.ABX)
	}
	if math.Abs(*v.ABX.PValue-6.0/32) > 1e-12 {
		t.Fatalf("p = %v, want 6/32", *v.ABX.PValue)
	}
	if len(v.ABX.Log) != 5 || v.ABX.Log[0].X != "B" || v.ABX.Log[2].Answer != "A" || *v.ABX.Log[2].Correct {
		t.Fatalf("log %+v", v.ABX.Log)
	}
	if _, err := s.Answer("A"); err == nil {
		t.Fatal("answer after the end")
	}
	if _, err := s.Resolve("A"); err == nil {
		t.Fatal("resolve after the end")
	}
}

func TestABXEndedEarlyScoresTheAnsweredTrials(t *testing.T) {
	s := mustNew(t, ABX, []Contender{theirs, ours}, 10, seq(0))
	for range 3 {
		if _, err := s.Answer("A"); err != nil {
			t.Fatal(err)
		}
	}
	s.End(t0)
	v := s.View()
	if *v.ABX.Correct != 3 || v.ABX.Answered != 3 || math.Abs(*v.ABX.PValue-0.125) > 1e-12 || len(v.ABX.Log) != 3 {
		t.Fatalf("%+v", v.ABX)
	}
}

func TestStartABXOnALabelledPair(t *testing.T) {
	s := mustNew(t, Labelled, []Contender{theirs, ours}, 0, seq(1))
	if err := s.StartABX(0); err != nil {
		t.Fatal(err)
	}
	if v := s.View(); v.Mode != ABX || !v.Blind || v.ABX.Trials != DefaultTrials {
		t.Fatalf("%+v", v)
	}
	if err := s.StartABX(10); err == nil {
		t.Fatal("started twice")
	}
	three := mustNew(t, Labelled, []Contender{theirs, ours, plain}, 0, seq(0))
	if err := three.StartABX(10); err == nil {
		t.Fatal("ABX needs exactly two")
	}
	blind := mustNew(t, Blind, []Contender{theirs, ours}, 0, seq(0))
	if err := blind.StartABX(10); err == nil {
		t.Fatal("ABX from a blind comparison")
	}
}

func TestBinomialPValue(t *testing.T) {
	for _, c := range []struct {
		k, n int
		want float64
	}{{10, 10, 1.0 / 1024}, {9, 10, 11.0 / 1024}, {8, 10, 56.0 / 1024}, {5, 10, 638.0 / 1024}, {0, 10, 1}, {0, 0, 1}, {16, 16, 1.0 / 65536}} {
		if got := PValue(c.k, c.n); math.Abs(got-c.want) > 1e-15 {
			t.Errorf("P(%d of %d) = %v, want %v", c.k, c.n, got, c.want)
		}
	}
}

func TestNewAndActionsValidate(t *testing.T) {
	bad := map[string]func() error{
		"one contender": func() error { _, err := New("x", Labelled, []Contender{theirs}, 0, t0, seq(0)); return err },
		"five": func() error {
			_, err := New("x", Labelled, []Contender{theirs, ours, plain, theirs, ours}, 0, t0, seq(0))
			return err
		},
		"abx of three":    func() error { _, err := New("x", ABX, []Contender{theirs, ours, plain}, 10, t0, seq(0)); return err },
		"few trials":      func() error { _, err := New("x", ABX, []Contender{theirs, ours}, MinTrials-1, t0, seq(0)); return err },
		"many trials":     func() error { _, err := New("x", ABX, []Contender{theirs, ours}, MaxTrials+1, t0, seq(0)); return err },
		"trials on blind": func() error { _, err := New("x", Blind, []Contender{theirs, ours}, 10, t0, seq(0)); return err },
		"mode":            func() error { _, err := New("x", "mushra", []Contender{theirs, ours}, 0, t0, seq(0)); return err },
		"no profile":      func() error { _, err := New("x", Labelled, []Contender{theirs, {}}, 0, t0, seq(0)); return err },
	}
	for name, f := range bad {
		if f() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	s := mustNew(t, Labelled, []Contender{theirs, ours}, 0, seq(0))
	if err := s.SetTrim("A", MaxTrimDB+0.5); err == nil {
		t.Error("trim beyond the bound")
	}
	if err := s.SetTrim("A", math.NaN()); err == nil {
		t.Error("NaN trim")
	}
	if err := s.Rate("A", MaxRating+1); err == nil {
		t.Error("rating beyond the scale")
	}
	if _, err := s.Answer("A"); err == nil {
		t.Error("answer outside ABX")
	}
	s.End(t0)
	if err := s.SetTrim("A", 1); err == nil {
		t.Error("trim after the end")
	}
}

func TestParseContender(t *testing.T) {
	for in, want := range map[string]Contender{
		"maple_a1_room":                   {Profile: "maple_a1_room"},
		"maple_a1_room@micstand 9 Nov":    {Profile: "maple_a1_room", EQ: "micstand 9 Nov"},
		"maple_v3_micstand:bypass":        {Profile: "maple_v3_micstand", Bypass: true},
		"maple_v3_micstand:bypass@off":    {Profile: "maple_v3_micstand", Bypass: true, EQ: EQOff},
		"listening room@a:b@c":            {Profile: "listening room", EQ: "a:b@c"},
		" maple_a1_room @ micstand 9 Nov": {Profile: "maple_a1_room", EQ: "micstand 9 Nov"},
	} {
		got, err := ParseContender(in)
		if err != nil || got != want {
			t.Errorf("%q = %+v, %v; want %+v", in, got, err, want)
		}
		if err == nil {
			back, _ := ParseContender(got.String())
			if back != got {
				t.Errorf("%q round trip: %q → %+v", in, got.String(), back)
			}
		}
	}
	for _, in := range []string{"", "@set", "x:bypassed", "x@", ":bypass"} {
		if _, err := ParseContender(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

// Slots names the contender behind each label, which is the secret of a blind test: a labelled comparison says it any
// time, a blind or ABX one only once it has ended.
func TestSlotsKeepTheSecretUntilTheEnd(t *testing.T) {
	ab := mustNew(t, Labelled, []Contender{theirs, ours, plain}, 0, seq(0))
	got, err := ab.Slots()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != (Slot{"A", 0}) || got[2] != (Slot{"C", 2}) {
		t.Fatalf("labelled slots %v", got)
	}

	blind := mustNew(t, Blind, []Contender{theirs, ours, plain}, 0, seq(0, 0)) // perm: [1 2 0]
	if _, err := blind.Slots(); !errors.Is(err, ErrSecret) {
		t.Fatalf("blind in progress: %v", err)
	}
	blind.End(t0)
	got, err = blind.Slots()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("blind slots %v", got)
	}
	for _, sl := range got {
		if blind.perm[sl.Label[0]-'1'] != sl.Contender {
			t.Fatalf("blind slot %v against perm %v", sl, blind.perm)
		}
	}

	abx := mustNew(t, ABX, []Contender{theirs, ours}, 5, seq(1))
	if _, err := abx.Slots(); !errors.Is(err, ErrSecret) {
		t.Fatalf("abx in progress: %v", err)
	}
	abx.End(t0)
	got, err = abx.Slots()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != (Slot{"A", 0}) || got[1] != (Slot{"B", 1}) {
		t.Fatalf("abx slots (X aside) %v", got)
	}
}

// A preference: which contender the listener prefers, or that they have none. A labelled comparison may record it
// during and after the comparison (nothing is hidden); a blind one only while it runs (after the reveal it would be
// biased), by label, so it gives nothing away; ABX is scored by its answers.
func TestPreference(t *testing.T) {
	s := mustNew(t, Labelled, []Contender{theirs, ours}, 0, seq(0))
	if s.View().Preference != "" {
		t.Fatal("a preference before one was given")
	}
	if err := s.Prefer("b"); err != nil {
		t.Fatal(err)
	}
	if got := s.View().Preference; got != "B" {
		t.Fatalf("preference %q, want B", got)
	}
	if err := s.Prefer("X"); err == nil {
		t.Fatal("X preferred in a labelled comparison")
	}
	if err := s.Prefer("None"); err != nil || s.View().Preference != "none" {
		t.Fatalf("no preference: %v %q", err, s.View().Preference)
	}
	s.End(t0.Add(time.Minute))
	if err := s.Prefer("A"); err != nil || s.View().Preference != "A" {
		t.Fatalf("after the end of a labelled comparison: %v %q", err, s.View().Preference)
	}
	if err := s.Prefer(""); err != nil || s.View().Preference != "" {
		t.Fatalf("cleared: %v %q", err, s.View().Preference)
	}

	cs := []Contender{theirs, ours, plain}
	b := mustNew(t, Blind, cs, 0, seq(1, 0))
	if err := b.Prefer("2"); err != nil {
		t.Fatal(err)
	}
	if got := b.View().Preference; got != "2" {
		t.Fatalf("blind preference %q, want the label 2", got)
	}
	if strings.Contains(viewJSON(t, b), "maple") {
		t.Fatal("a blind preference names a contender before the end")
	}
	behind, _ := b.Resolve("2")
	b.End(t0.Add(time.Minute))
	v := b.View()
	if v.Preference != "2" || v.Labels[1].Contender == nil || *v.Labels[1].Contender != cs[behind] {
		t.Fatalf("revealed preference %q on %+v", v.Preference, v.Labels[1])
	}
	if err := b.Prefer("1"); err == nil {
		t.Fatal("a blind preference changed after the reveal")
	}

	x := mustNew(t, ABX, []Contender{theirs, ours}, 5, seq(0, 1))
	if err := x.Prefer("A"); err == nil {
		t.Fatal("a preference in an ABX test")
	}
}
