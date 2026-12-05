package compare

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// Saved is a session's whole state, the blind secret included (the order behind the numbers, every trial's X), so
// the gateway can keep a comparison across a restart. It is for the gateway's own store, which keeps it encrypted at
// rest; it never goes to a client (View is what clients see).
type Saved struct {
	ID         string      `json:"id"`
	Mode       Mode        `json:"mode"`
	Created    time.Time   `json:"created"`
	Contenders []Contender `json:"contenders"`
	Seat       Seat        `json:"seat"`
	Prediction *Prediction `json:"prediction,omitempty"`
	Trims      []float64   `json:"trims"`
	Ratings    []int       `json:"ratings"`
	// Perm is the blind order: label slot i plays contender Perm[i].
	Perm    []int        `json:"perm"`
	Trials  []SavedTrial `json:"trials,omitempty"`
	Current string       `json:"current,omitempty"`
	Ended   *time.Time   `json:"ended,omitempty"`
	// Touched is the listener's last action (zero in records from before it was kept: Created stands in).
	Touched   time.Time `json:"touched,omitzero"`
	EndedIdle bool      `json:"endedIdle,omitempty"`
	// Preference is the contender the listener prefers, NoPreference for none; absent when not said.
	Preference *int `json:"preference,omitempty"`
}

// SavedTrial is one ABX trial: the contender X plays (0 A, 1 B) and the answer (-1 none yet).
type SavedTrial struct {
	X      int `json:"x"`
	Answer int `json:"answer"`
}

// Save is the session's whole state, secret included.
func (s *Session) Save() Saved {
	v := Saved{ID: s.ID, Mode: s.Mode, Created: s.Created, Contenders: slices.Clone(s.Contenders), Seat: s.Seat,
		Trims: slices.Clone(s.trims), Ratings: slices.Clone(s.ratings), Perm: slices.Clone(s.perm), Current: s.current,
		Touched: s.touched, EndedIdle: s.idle}
	if s.pred != nil {
		v.Prediction = &Prediction{LoudnessDB: slices.Clone(s.pred.LoudnessDB), OffsetDB: slices.Clone(s.pred.OffsetDB)}
	}
	if s.prefer != nil {
		p := *s.prefer
		v.Preference = &p
	}
	for _, t := range s.trials {
		v.Trials = append(v.Trials, SavedTrial{X: t.x, Answer: t.answer})
	}
	if s.ended != nil {
		at := *s.ended
		v.Ended = &at
	}
	return v
}

// Restore rebuilds a session from Save's record, checking that it is one a session could have reached. rnd is the
// random source for what is still to be drawn (an ABX test started on a restored labelled comparison).
func Restore(v Saved, rnd func(n int) int) (*Session, error) {
	if err := v.check(); err != nil {
		return nil, fmt.Errorf("compare: saved comparison %q: %w", v.ID, err)
	}
	s := &Session{ID: v.ID, Mode: v.Mode, Created: v.Created, Contenders: slices.Clone(v.Contenders), Seat: v.Seat,
		trims: slices.Clone(v.Trims), ratings: slices.Clone(v.Ratings), perm: slices.Clone(v.Perm), current: v.Current, rnd: rnd,
		touched: v.Touched, idle: v.EndedIdle && v.Ended != nil}
	if v.Prediction != nil {
		s.pred = &Prediction{LoudnessDB: slices.Clone(v.Prediction.LoudnessDB), OffsetDB: slices.Clone(v.Prediction.OffsetDB)}
	}
	// An ABX record with a preference was written before StartABX dropped it (2026-11-14): the test is restored
	// without it, as it would have been saved.
	if v.Preference != nil && v.Mode != ABX {
		p := *v.Preference
		s.prefer = &p
	}
	for _, t := range v.Trials {
		s.trials = append(s.trials, trial{x: t.X, answer: t.Answer})
	}
	if v.Ended != nil {
		at := *v.Ended
		s.ended = &at
	}
	return s, nil
}

func (v Saved) check() error {
	if strings.TrimSpace(v.ID) == "" {
		return errors.New("no id")
	}
	n := len(v.Contenders)
	if n < MinContenders || n > MaxContenders {
		return fmt.Errorf("%d contenders", n)
	}
	for i, c := range v.Contenders {
		if strings.TrimSpace(c.Profile) == "" {
			return fmt.Errorf("contender %d names no profile", i+1)
		}
	}
	if len(v.Trims) != n || len(v.Ratings) != n || len(v.Perm) != n {
		return errors.New("trims, ratings and order do not match the contenders")
	}
	for _, t := range v.Trims {
		if !(math.Abs(t) <= MaxTrimDB) {
			return fmt.Errorf("trim %v dB", t)
		}
	}
	for _, r := range v.Ratings {
		if r != 0 && (r < MinRating || r > MaxRating) {
			return fmt.Errorf("rating %d", r)
		}
	}
	seen := make([]bool, n)
	for slot, i := range v.Perm {
		if i < 0 || i >= n || seen[i] {
			return errors.New("the order is not a permutation of the contenders")
		}
		seen[i] = true
		if v.Mode != Blind && i != slot {
			return fmt.Errorf("a %s comparison in a shuffled order", v.Mode)
		}
	}
	switch v.Mode {
	case Labelled, Blind:
		if len(v.Trials) != 0 {
			return fmt.Errorf("trials in a %s comparison", v.Mode)
		}
	case ABX:
		if n != 2 {
			return fmt.Errorf("ABX of %d contenders", n)
		}
		if len(v.Trials) < MinTrials || len(v.Trials) > MaxTrials {
			return fmt.Errorf("%d trials", len(v.Trials))
		}
		open := false
		for i, t := range v.Trials {
			if t.X != 0 && t.X != 1 || t.Answer < -1 || t.Answer > 1 {
				return fmt.Errorf("trial %d is out of range", i+1)
			}
			if t.Answer >= 0 && open {
				return fmt.Errorf("trial %d is answered after one that is not", i+1)
			}
			open = open || t.Answer < 0
		}
		if !open && v.Ended == nil {
			return errors.New("every trial is answered but the test has not ended")
		}
	default:
		return fmt.Errorf("mode %q", v.Mode)
	}
	if p := v.Preference; p != nil && (*p < NoPreference || *p >= n) {
		return fmt.Errorf("preference %d in a %s comparison of %d", *p, v.Mode, n)
	}
	if p := v.Prediction; p != nil && (len(p.LoudnessDB) != n || len(p.OffsetDB) != n) {
		return errors.New("the prediction does not match the contenders")
	}
	if v.Current != "" {
		probe := &Session{Mode: v.Mode, Contenders: v.Contenders}
		if !slices.Contains(probe.Labels(), v.Current) {
			return fmt.Errorf("current label %q", v.Current)
		}
	}
	return nil
}
