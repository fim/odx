package compare

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"
)

// Mode is how the contenders are presented.
type Mode string

const (
	// Labelled shows each contender under its letter (A, B, C, D) with its identity and offset.
	Labelled Mode = "ab"
	// Blind shows the contenders under neutral numbers in a secret order; the listener rates them and the order is
	// revealed at the end.
	Blind Mode = "blind"
	// ABX plays A, B and X, where X is A or B at random in each trial; the listener says which, and the score is
	// tested against guessing.
	ABX Mode = "abx"
)

// IsBlind reports whether the mode keeps something from the listener (and so from every client) until the end.
func (m Mode) IsBlind() bool { return m == Blind || m == ABX }

// Limits. The gateway, the CLI and the MCP schemas take them from here.
const (
	MinContenders = 2
	MaxContenders = 4
	DefaultTrials = 10
	// MinTrials is the fewest ABX trials that can reach p < 0.05 (5 of 5 is 1/32).
	MinTrials = 5
	MaxTrials = 50
	// MaxTrimDB bounds the manual trim on a contender, either way.
	MaxTrimDB = 6
	MinRating = 1
	MaxRating = 5
	// EQOff as a contender's EQ means no EQ at all; an empty EQ means the profile's own stored bands.
	EQOff = "off"
)

// Contender is one thing being compared: a profile, in its normal or bypass form, with an EQ set ("off" for none,
// empty for the bands the profile has stored).
type Contender struct {
	Profile string `json:"profile"`
	Bypass  bool   `json:"bypass,omitempty"`
	EQ      string `json:"eq,omitempty"`
}

// String is the contender as ParseContender reads it: PROFILE[:bypass][@EQSET].
func (c Contender) String() string {
	s := c.Profile
	if c.Bypass {
		s += ":bypass"
	}
	if c.EQ != "" {
		s += "@" + c.EQ
	}
	return s
}

// ParseContender reads PROFILE[:bypass][@EQSET]. Profile names cannot hold ":" or "@" (the unit allows letters,
// digits, space, "_" and "-"), so the first "@" starts the EQ set's name, which may hold anything.
func ParseContender(s string) (Contender, error) {
	var c Contender
	prof, eq, hasEQ := strings.Cut(s, "@")
	prof, eq = strings.TrimSpace(prof), strings.TrimSpace(eq)
	if hasEQ {
		if eq == "" {
			return c, fmt.Errorf("compare: %q names no EQ set after @ (leave out @ for the profile's own bands, or use @%s for none)", s, EQOff)
		}
		c.EQ = eq
	}
	if base, mod, ok := strings.Cut(prof, ":"); ok {
		if strings.TrimSpace(mod) != "bypass" {
			return c, fmt.Errorf("compare: %q: after the profile only :bypass may follow", s)
		}
		prof, c.Bypass = strings.TrimSpace(base), true
	}
	if prof == "" {
		return c, fmt.Errorf("compare: %q names no profile", s)
	}
	c.Profile = prof
	return c, nil
}

// Seat names the seat measurements the prediction was made from.
type Seat struct {
	Left  string `json:"left"`
	Right string `json:"right"`
}

type trial struct {
	x      int // the contender X plays: 0 (A) or 1 (B)
	answer int // the contender the listener said X is, or -1
}

// Session is one comparison. It holds the blind secret (the order behind the numbers, the X of every trial) and
// discloses it only through View once ended. It is not safe for concurrent use.
type Session struct {
	ID         string
	Mode       Mode
	Created    time.Time
	Contenders []Contender
	Seat       Seat

	pred    *Prediction
	trims   []float64
	ratings []int
	perm    []int // label slot i plays contender perm[i]
	trials  []trial
	// prefer is the contender the listener prefers, NoPreference for none, nil when not said.
	prefer  *int
	current string
	ended   *time.Time
	idle    bool      // ended because nobody touched it, not by the listener
	touched time.Time // the listener's last action
	rnd     func(n int) int
}

// New starts a comparison. trials is for ABX only (0: DefaultTrials). rnd(n) returns a random integer in [0, n); the
// blind order and every X come from it.
func New(id string, mode Mode, cs []Contender, trials int, now time.Time, rnd func(n int) int) (*Session, error) {
	if len(cs) < MinContenders || len(cs) > MaxContenders {
		return nil, fmt.Errorf("compare: give %d to %d contenders, not %d", MinContenders, MaxContenders, len(cs))
	}
	for i, c := range cs {
		if strings.TrimSpace(c.Profile) == "" {
			return nil, fmt.Errorf("compare: contender %d names no profile", i+1)
		}
	}
	s := &Session{ID: id, Mode: mode, Created: now, Contenders: append([]Contender(nil), cs...), rnd: rnd,
		trims: make([]float64, len(cs)), ratings: make([]int, len(cs)), perm: make([]int, len(cs))}
	for i := range s.perm {
		s.perm[i] = i
	}
	switch mode {
	case Labelled, Blind:
		if trials != 0 {
			return nil, fmt.Errorf("compare: trials are for ABX only")
		}
		if mode == Blind {
			for i := len(s.perm) - 1; i > 0; i-- { // Fisher–Yates
				j := rnd(i + 1)
				s.perm[i], s.perm[j] = s.perm[j], s.perm[i]
			}
		}
	case ABX:
		s.Mode = Labelled
		if err := s.StartABX(trials); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("compare: mode must be %s, %s or %s", Labelled, Blind, ABX)
	}
	return s, nil
}

// StartABX turns a labelled comparison of two contenders into an ABX test of trials trials (0: DefaultTrials).
func (s *Session) StartABX(trials int) error {
	if err := s.live(); err != nil {
		return err
	}
	if s.Mode != Labelled {
		return fmt.Errorf("compare: ABX starts from a labelled comparison, and this one is %s", s.Mode)
	}
	if len(s.Contenders) != 2 {
		return fmt.Errorf("compare: ABX compares exactly two contenders, not %d", len(s.Contenders))
	}
	if trials == 0 {
		trials = DefaultTrials
	}
	if trials < MinTrials || trials > MaxTrials {
		return fmt.Errorf("compare: give %d to %d trials, not %d", MinTrials, MaxTrials, trials)
	}
	s.Mode = ABX
	// An ABX test is scored by its answers: the preference given while it was labelled does not go with it (and a
	// saved ABX test never holds one).
	s.prefer = nil
	s.trials = make([]trial, trials)
	for i := range s.trials {
		s.trials[i] = trial{x: s.rnd(2), answer: -1}
	}
	if s.current == "X" {
		s.current = ""
	}
	return nil
}

// SetPrediction records the predicted loudness and offsets, one per contender.
func (s *Session) SetPrediction(p *Prediction) { s.pred = p }

// Prediction is the recorded prediction, or nil.
func (s *Session) Prediction() *Prediction { return s.pred }

// Active reports whether the comparison has not ended.
func (s *Session) Active() bool { return s.ended == nil }

func (s *Session) live() error {
	if s.ended != nil {
		return errors.New("compare: the comparison has ended")
	}
	return nil
}

// Labels are what the listener sees and taps, in order.
func (s *Session) Labels() []string {
	switch s.Mode {
	case Blind:
		out := make([]string, len(s.Contenders))
		for i := range out {
			out[i] = strconv.Itoa(i + 1)
		}
		return out
	case ABX:
		return []string{"A", "B", "X"}
	}
	out := make([]string, len(s.Contenders))
	for i := range out {
		out[i] = string(rune('A' + i))
	}
	return out
}

// slot is the label's position among Labels, case and spaces aside.
func (s *Session) slot(label string) (int, error) {
	l := strings.ToUpper(strings.TrimSpace(label))
	for i, x := range s.Labels() {
		if x == l {
			return i, nil
		}
	}
	return 0, fmt.Errorf("compare: no %q in this comparison (labels: %s)", label, strings.Join(s.Labels(), ", "))
}

// trialNow is the index of the ABX trial in progress, or -1 when all are answered.
func (s *Session) trialNow() int {
	for i, t := range s.trials {
		if t.answer < 0 {
			return i
		}
	}
	return -1
}

// Resolve is the contender a label plays now. In ABX, X follows the trial in progress.
func (s *Session) Resolve(label string) (int, error) {
	if err := s.live(); err != nil {
		return 0, err
	}
	i, err := s.slot(label)
	if err != nil {
		return 0, err
	}
	if s.Mode == ABX && i == 2 {
		n := s.trialNow()
		if n < 0 {
			return 0, errors.New("compare: every trial is answered")
		}
		return s.trials[n].x, nil
	}
	return s.perm[i], nil
}

// ErrSecret is a request for what a blind or ABX test keeps from the listener until it ends.
var ErrSecret = errors.New("compare: a blind or ABX test keeps which is which until it ends")

// Slot is a label and the contender behind it.
type Slot struct {
	Label     string
	Contender int
}

// Slots lists each label with the contender behind it (X aside, which stands for A or B), in label order: any time
// for a labelled comparison, and for a blind or ABX one only once it has ended (ErrSecret before).
func (s *Session) Slots() ([]Slot, error) {
	if s.Mode.IsBlind() && s.ended == nil {
		return nil, ErrSecret
	}
	var out []Slot
	for slot, label := range s.Labels() {
		if s.Mode == ABX && slot == 2 {
			continue
		}
		out = append(out, Slot{Label: label, Contender: s.perm[slot]})
	}
	return out, nil
}

// OffsetDB is contender i's level offset: the prediction's (0 without one) plus its manual trim.
func (s *Session) OffsetDB(i int) float64 {
	off := s.trims[i]
	if s.pred != nil {
		off += s.pred.OffsetDB[i]
	}
	return off
}

// SetTrim sets the manual trim of the contender behind label, in dB (|db| ≤ MaxTrimDB). X cannot be trimmed: that
// would audibly move A or B and give X away.
func (s *Session) SetTrim(label string, db float64) error {
	if err := s.live(); err != nil {
		return err
	}
	if !(math.Abs(db) <= MaxTrimDB) {
		return fmt.Errorf("compare: a trim is at most ±%d dB", MaxTrimDB)
	}
	i, err := s.slot(label)
	if err != nil {
		return err
	}
	if s.Mode == ABX && i == 2 {
		return errors.New("compare: X cannot be trimmed; trim A or B")
	}
	s.trims[s.perm[i]] = db
	return nil
}

// Rate scores the contender behind label, MinRating..MaxRating (0 clears it). Not in ABX, whose answers are the
// score.
func (s *Session) Rate(label string, rating int) error {
	if err := s.live(); err != nil {
		return err
	}
	if s.Mode == ABX {
		return errors.New("compare: an ABX test is scored by its answers, not ratings")
	}
	if rating != 0 && (rating < MinRating || rating > MaxRating) {
		return fmt.Errorf("compare: a rating is %d to %d (0 clears it)", MinRating, MaxRating)
	}
	i, err := s.slot(label)
	if err != nil {
		return err
	}
	s.ratings[s.perm[i]] = rating
	return nil
}

// NoPreference is the listener's answer when they prefer none of the contenders; PreferNone is its label.
const (
	NoPreference = -1
	PreferNone   = "none"
)

// Prefer records which contender the listener prefers, by label; PreferNone says they prefer none, and "" takes the
// answer back. Not in ABX, whose answers are the score. A labelled comparison takes it during and after the
// comparison (nothing in it is hidden); a blind one only while it runs, since after the reveal it would be biased.
func (s *Session) Prefer(label string) error {
	if s.Mode == ABX {
		return errors.New("compare: an ABX test is scored by its answers, not a preference")
	}
	if s.ended != nil && s.Mode != Labelled {
		return errors.New("compare: a blind comparison's preference is given before the reveal")
	}
	switch l := strings.TrimSpace(label); {
	case l == "":
		s.prefer = nil
	case strings.EqualFold(l, PreferNone):
		none := NoPreference
		s.prefer = &none
	default:
		i, err := s.slot(l)
		if err != nil {
			return err
		}
		c := s.perm[i]
		s.prefer = &c
	}
	return nil
}

// Answer records "X is A" or "X is B" for the trial in progress. After the last trial the comparison ends (done).
func (s *Session) Answer(label string) (done bool, err error) {
	if err := s.live(); err != nil {
		return false, err
	}
	if s.Mode != ABX {
		return false, errors.New("compare: answers are for an ABX test")
	}
	i, err := s.slot(label)
	if err != nil || i > 1 {
		return false, fmt.Errorf("compare: the answer is A or B, not %q", label)
	}
	n := s.trialNow()
	s.trials[n].answer = i
	if s.current == "X" {
		s.current = "" // X now stands for the next trial's contender, which is not what is playing
	}
	if s.trialNow() < 0 {
		s.End(time.Now())
		return true, nil
	}
	return false, nil
}

// Select records that label is now playing. Current returns it.
func (s *Session) Select(label string) {
	if i, err := s.slot(label); err == nil {
		s.current = s.Labels()[i]
	}
}

// Deselect records that nothing known is playing (a switch failed half-way).
func (s *Session) Deselect() { s.current = "" }

// Current is the label playing, or "".
func (s *Session) Current() string { return s.current }

// End ends the comparison and lifts the secret. Ending twice keeps the first time.
func (s *Session) End(at time.Time) {
	if s.ended == nil {
		s.ended = &at
	}
}

// EndIdle ends a comparison nobody has touched for too long: the listener left without ending it.
func (s *Session) EndIdle(at time.Time) {
	if s.ended == nil {
		s.idle = true
		s.End(at)
	}
}

// Touch records an action by the listener (a switch, a trim, a rating, an answer) on a comparison in progress.
func (s *Session) Touch(at time.Time) {
	if s.ended == nil {
		s.touched = at
	}
}

// Touched is when the listener last acted: when the comparison was made, until they have.
func (s *Session) Touched() time.Time {
	if s.touched.IsZero() {
		return s.Created
	}
	return s.touched
}

// PValue is the exact one-sided binomial p-value of k or more right answers in n trials by guessing (p = ½): the
// chance of scoring at least this well without hearing any difference.
func PValue(k, n int) float64 {
	if k <= 0 || n <= 0 {
		return 1
	}
	sum := new(big.Int)
	c := big.NewInt(1) // C(n, 0)
	for i := 0; i <= n; i++ {
		if i >= k {
			sum.Add(sum, c)
		}
		c.Mul(c, big.NewInt(int64(n-i)))
		c.Quo(c, big.NewInt(int64(i+1)))
	}
	p, _ := new(big.Rat).SetFrac(sum, new(big.Int).Lsh(big.NewInt(1), uint(n))).Float64()
	return p
}

// View is what a client may see of a comparison: in a blind mode, nothing that tells the contenders apart until it
// ends.
type View struct {
	ID      string     `json:"id"`
	Mode    Mode       `json:"mode"`
	Blind   bool       `json:"blind"`
	Active  bool       `json:"active"`
	Created time.Time  `json:"created"`
	Ended   *time.Time `json:"ended,omitempty"`
	// EndedIdle: it ended by itself, untouched for too long, rather than by the listener.
	EndedIdle bool        `json:"endedIdle,omitempty"`
	Seat      Seat        `json:"seat"`
	Current   string      `json:"current,omitempty"`
	Labels    []LabelView `json:"labels"`
	ABX       *ABXView    `json:"abx,omitempty"`
	// Preference is the label the listener prefers, PreferNone, or empty when they have not said. By label, so a
	// blind one gives nothing away before the reveal.
	Preference string `json:"preference,omitempty"`
}

// LabelView is one label. Contender, the loudness and the offsets are left out while they would identify it.
type LabelView struct {
	Label       string     `json:"label"`
	Contender   *Contender `json:"contender,omitempty"`
	Name        string     `json:"name,omitempty"`
	LoudnessDB  *float64   `json:"loudnessDb,omitempty"`
	PredictedDB *float64   `json:"predictedDb,omitempty"` // the predicted offset
	TrimDB      float64    `json:"trimDb"`
	OffsetDB    *float64   `json:"offsetDb,omitempty"` // predicted + trim: what is added to the listener's volume
	Rating      int        `json:"rating,omitempty"`
}

// ABXView is the test's progress; the score and the log appear once it has ended.
type ABXView struct {
	Trials   int         `json:"trials"`
	Answered int         `json:"answered"`
	Trial    int         `json:"trial,omitempty"` // 1-based trial in progress; 0 when none is
	Correct  *int        `json:"correct,omitempty"`
	PValue   *float64    `json:"pValue,omitempty"`
	Log      []TrialView `json:"log,omitempty"`
}

// TrialView is one answered trial, revealed.
type TrialView struct {
	N       int    `json:"n"`
	X       string `json:"x"`
	Answer  string `json:"answer"`
	Correct *bool  `json:"correct"`
}

// View renders the comparison for clients.
func (s *Session) View() View {
	v := View{ID: s.ID, Mode: s.Mode, Blind: s.Mode.IsBlind(), Active: s.ended == nil, Created: s.Created, Ended: s.ended,
		EndedIdle: s.idle, Seat: s.Seat, Current: s.current, Labels: []LabelView{}}
	reveal := s.ended != nil
	if s.prefer != nil && *s.prefer == NoPreference {
		v.Preference = PreferNone
	}
	for slot, label := range s.Labels() {
		lv := LabelView{Label: label}
		if s.Mode == ABX && slot == 2 {
			v.Labels = append(v.Labels, lv)
			continue
		}
		i := s.perm[slot]
		lv.TrimDB, lv.Rating = s.trims[i], s.ratings[i]
		if s.prefer != nil && *s.prefer == i {
			v.Preference = label
		}
		if s.Mode == Labelled || s.Mode == ABX || reveal {
			c := s.Contenders[i]
			lv.Contender, lv.Name = &c, c.String()
		}
		if !s.Mode.IsBlind() || reveal {
			if s.pred != nil {
				l, p := s.pred.LoudnessDB[i], s.pred.OffsetDB[i]
				lv.LoudnessDB, lv.PredictedDB = &l, &p
			}
			o := s.OffsetDB(i)
			lv.OffsetDB = &o
		}
		v.Labels = append(v.Labels, lv)
	}
	if s.Mode == ABX {
		a := &ABXView{Trials: len(s.trials), Trial: s.trialNow() + 1}
		if reveal {
			a.Trial = 0
			a.Log = []TrialView{}
		}
		right := 0
		for n, t := range s.trials {
			if t.answer < 0 {
				continue
			}
			a.Answered++
			ok := t.answer == t.x
			if ok {
				right++
			}
			if reveal {
				a.Log = append(a.Log, TrialView{N: n + 1, X: "AB"[t.x : t.x+1], Answer: "AB"[t.answer : t.answer+1], Correct: &ok})
			}
		}
		if reveal {
			p := PValue(right, a.Answered)
			a.Correct, a.PValue = &right, &p
		}
		v.ABX = a
	}
	return v
}
