package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/fim/odx/internal/compare"
)

// stdin is what `compare abx` reads its keys from; nil is os.Stdin (tests set it).
var stdin io.Reader

const compareUsage = `compare                       the comparison in progress and the recent ones
  compare new --a PROFILE[:bypass][@EQSET] --b … [--c …] [--d …] [--blind | --abx [--trials N]] [--seat L_ID,R_ID]
                                level-matched comparison (@off: no EQ; no @: the profile's own EQ)
  compare show ID | play ID LABEL | trim ID LABEL DB | rate ID LABEL 1-5
  compare abx ID [--trials N]   interactive ABX test in the terminal
  compare end ID | abandon ID`

func (c *cli) compare(args []string) error {
	if len(args) == 0 {
		return c.compareList()
	}
	need := func(n int) error {
		if len(args)-1 < n {
			return fmt.Errorf("%w: %s", errUsage, compareUsage)
		}
		return nil
	}
	switch args[0] {
	case "new":
		return c.compareNew(args[1:])
	case "show":
		if err := need(1); err != nil {
			return err
		}
		return c.compareShow(args[1])
	case "play":
		if err := need(2); err != nil {
			return err
		}
		return c.comparePlay(args[1], args[2])
	case "trim":
		if err := need(3); err != nil {
			return err
		}
		db, err := parseDB(args[3])
		if err != nil {
			return fmt.Errorf("%w: trim wants dB, e.g. -0.5", errUsage)
		}
		return c.compareDo(args[1], "trim", map[string]any{"label": args[2], "db": db})
	case "rate":
		if err := need(3); err != nil {
			return err
		}
		n, err := strconv.Atoi(args[3])
		if err != nil {
			return fmt.Errorf("%w: rate wants a whole number %d-%d (0 clears)", errUsage, compare.MinRating, compare.MaxRating)
		}
		return c.compareDo(args[1], "rate", map[string]any{"label": args[2], "rating": n})
	case "abx":
		if err := need(1); err != nil {
			return err
		}
		return c.compareABX(args[1], args[2:])
	case "end":
		if err := need(1); err != nil {
			return err
		}
		return c.compareDo(args[1], "end", nil)
	case "abandon":
		if err := need(1); err != nil {
			return err
		}
		if err := c.request("DELETE", "/api/compare/"+url.PathEscape(args[1]), nil, nil); err != nil {
			return err
		}
		fmt.Fprintf(c.out, "comparison %s abandoned\n", args[1])
		return nil
	}
	return fmt.Errorf("%w: %s", errUsage, compareUsage)
}

func (c *cli) compareNew(args []string) error {
	fl := flag.NewFlagSet("compare new", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	specs := make([]*string, compare.MaxContenders)
	for i := range specs {
		l := string(rune('a' + i))
		specs[i] = fl.String(l, "", "contender "+strings.ToUpper(l)+": PROFILE[:bypass][@EQSET]")
	}
	blind := fl.Bool("blind", false, "neutral labels in a secret order, revealed at the end")
	abx := fl.Bool("abx", false, "ABX test of --a and --b")
	trials := fl.Int("trials", 0, "ABX trials (default 10)")
	seat := fl.String("seat", "", "seat measurements L_ID,R_ID (default: the newest whole-side ones)")
	if err := fl.Parse(args); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	var body struct {
		Contenders []compare.Contender `json:"contenders"`
		Mode       compare.Mode        `json:"mode"`
		Seat       *compare.Seat       `json:"seat,omitempty"`
		Trials     int                 `json:"trials,omitempty"`
	}
	for i, s := range specs {
		if *s == "" {
			continue
		}
		ct, err := compare.ParseContender(*s)
		if err != nil {
			return fmt.Errorf("%w: --%c: %v", errUsage, 'a'+i, err)
		}
		body.Contenders = append(body.Contenders, ct)
	}
	if len(body.Contenders) < compare.MinContenders {
		return fmt.Errorf("%w: give at least --a and --b", errUsage)
	}
	switch {
	case *blind && *abx:
		return fmt.Errorf("%w: --blind or --abx, not both", errUsage)
	case *blind:
		body.Mode = compare.Blind
	case *abx:
		body.Mode = compare.ABX
	default:
		body.Mode = compare.Labelled
	}
	if *trials != 0 && !*abx {
		return fmt.Errorf("%w: --trials is for --abx", errUsage)
	}
	body.Trials = *trials
	if *seat != "" {
		l, r, ok := strings.Cut(*seat, ",")
		if !ok || strings.TrimSpace(l) == "" || strings.TrimSpace(r) == "" {
			return fmt.Errorf("%w: --seat wants LEFT_ID,RIGHT_ID", errUsage)
		}
		body.Seat = &compare.Seat{Left: strings.TrimSpace(l), Right: strings.TrimSpace(r)}
	}
	var raw json.RawMessage
	if err := c.request("POST", "/api/compare", body, &raw); err != nil {
		return err
	}
	if c.json {
		c.printRaw(raw)
		return nil
	}
	var v compare.View
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	c.printView(v)
	if len(v.Labels) > 0 {
		fmt.Fprintf(c.out, "play with: odx compare play %s %s\n", v.ID, v.Labels[0].Label)
	}
	return nil
}

func (c *cli) compareList() error {
	var raw json.RawMessage
	if err := c.request("GET", "/api/compare", nil, &raw); err != nil {
		return err
	}
	if c.json {
		c.printRaw(raw)
		return nil
	}
	var res struct {
		Active      *compare.View
		Comparisons []compare.View
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return err
	}
	if len(res.Comparisons) == 0 {
		fmt.Fprintln(c.out, "no comparisons; start one with: odx compare new --a PROFILE@SET --b PROFILE@SET")
		return nil
	}
	for _, v := range res.Comparisons {
		state := "ended"
		if v.Active {
			state = "in progress"
		}
		names := []string{}
		for _, l := range v.Labels {
			if l.Name != "" {
				names = append(names, l.Name)
			}
		}
		fmt.Fprintf(c.out, "%s  %-5s  %-11s  %s\n", v.ID, v.Mode, state, strings.Join(names, " vs "))
	}
	return nil
}

func (c *cli) compareShow(id string) error {
	var raw json.RawMessage
	if err := c.request("GET", "/api/compare/"+url.PathEscape(id), nil, &raw); err != nil {
		return err
	}
	return c.showRaw(raw)
}

// compareDo posts one action and shows the comparison it returns.
func (c *cli) compareDo(id, action string, body any) error {
	var raw json.RawMessage
	if err := c.request("POST", "/api/compare/"+url.PathEscape(id)+"/"+action, body, &raw); err != nil {
		return err
	}
	return c.showRaw(raw)
}

func (c *cli) showRaw(raw json.RawMessage) error {
	if c.json {
		c.printRaw(raw)
		return nil
	}
	var v compare.View
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	c.printView(v)
	return nil
}

// selectReply is POST /api/compare/{id}/select's answer; Master and the offset are absent in a blind mode.
type selectReply struct {
	Comparison compare.View `json:"comparison"`
	BaseDB     float64      `json:"baseDb"`
	MasterDB   *float64     `json:"masterDb"`
	OffsetDB   *float64     `json:"offsetDb"`
}

func (c *cli) selectLabel(id, label string) (*selectReply, json.RawMessage, error) {
	var raw json.RawMessage
	if err := c.request("POST", "/api/compare/"+url.PathEscape(id)+"/select", map[string]string{"label": label}, &raw); err != nil {
		return nil, nil, err
	}
	var r selectReply
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, nil, err
	}
	return &r, raw, nil
}

func (r *selectReply) String() string {
	s := fmt.Sprintf("%s playing: base %.1f dB", r.Comparison.Current, r.BaseDB)
	if r.MasterDB != nil && r.OffsetDB != nil {
		s += fmt.Sprintf(", Master %.1f dB (offset %+.1f dB)", *r.MasterDB, *r.OffsetDB)
	}
	return s
}

func (c *cli) comparePlay(id, label string) error {
	r, raw, err := c.selectLabel(id, label)
	if err != nil {
		return err
	}
	if c.json {
		c.printRaw(raw)
		return nil
	}
	if r.Comparison.Current == "" {
		r.Comparison.Current = strings.ToUpper(label)
	}
	fmt.Fprintln(c.out, r)
	return nil
}

// printView shows a comparison: its labels (as much as the gateway discloses), and once ended the reveal and the
// ABX result.
func (c *cli) printView(v compare.View) {
	state := "in progress"
	if !v.Active {
		state = "ended"
	}
	fmt.Fprintf(c.out, "comparison %s (%s, %s), seat %s + %s\n", v.ID, v.Mode, state, v.Seat.Left, v.Seat.Right)
	for _, l := range v.Labels {
		line := "  " + l.Label
		if l.Name != "" {
			line += fmt.Sprintf("  %-32s", l.Name)
		}
		if l.OffsetDB != nil {
			line += fmt.Sprintf(" offset %+.1f dB", *l.OffsetDB)
			if l.TrimDB != 0 {
				line += fmt.Sprintf(" (trim %+.1f)", l.TrimDB)
			}
		} else if l.TrimDB != 0 {
			line += fmt.Sprintf(" trim %+.1f dB", l.TrimDB)
		}
		if l.Rating != 0 {
			line += fmt.Sprintf("  rated %d", l.Rating)
		}
		if l.Label == v.Current {
			line += "  ◀ playing"
		}
		fmt.Fprintln(c.out, strings.TrimRight(line, " "))
	}
	if a := v.ABX; a != nil {
		if a.Correct == nil {
			fmt.Fprintf(c.out, "ABX: %d of %d trials answered\n", a.Answered, a.Trials)
			return
		}
		fmt.Fprintf(c.out, "ABX: %d of %d right, p = %.4g (the chance of doing as well by guessing)\n", *a.Correct, a.Answered, *a.PValue)
		for _, t := range a.Log {
			mark := "wrong"
			if t.Correct != nil && *t.Correct {
				mark = "right"
			}
			fmt.Fprintf(c.out, "  trial %d: X was %s, answered %s (%s)\n", t.N, t.X, t.Answer, mark)
		}
	}
}

// compareABX runs an ABX test in the terminal, starting it on a labelled comparison first.
func (c *cli) compareABX(id string, args []string) error {
	fl := flag.NewFlagSet("compare abx", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	trials := fl.Int("trials", compare.DefaultTrials, "number of trials")
	if err := fl.Parse(args); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	var v compare.View
	if err := c.request("GET", "/api/compare/"+url.PathEscape(id), nil, &v); err != nil {
		return err
	}
	if v.Mode != compare.ABX {
		if err := c.request("POST", "/api/compare/"+url.PathEscape(id)+"/abx", map[string]int{"trials": *trials}, &v); err != nil {
			return err
		}
	}
	in := stdin
	if in == nil {
		in = os.Stdin
	}
	sc := bufio.NewScanner(in)
	help := "keys: a, b, x play A, B or X; =a or =b answers \"X is A/B\"; + or - changes the volume 1 dB; q leaves (the test stays open)"
	fmt.Fprintln(c.out, help)
	for v.Active {
		if v.ABX != nil {
			fmt.Fprintf(c.out, "Trial %d of %d> ", v.ABX.Trial, v.ABX.Trials)
		}
		if !sc.Scan() {
			fmt.Fprintln(c.out)
			return sc.Err()
		}
		cmd := strings.ToLower(strings.TrimSpace(sc.Text()))
		var err error
		switch cmd {
		case "a", "b", "x":
			if _, _, err = c.selectLabel(id, strings.ToUpper(cmd)); err == nil {
				fmt.Fprintf(c.out, "%s playing\n", strings.ToUpper(cmd))
			}
		case "=a", "=b":
			err = c.request("POST", "/api/compare/"+url.PathEscape(id)+"/answer", map[string]string{"answer": strings.ToUpper(cmd[1:])}, &v)
		case "+", "-":
			delta := 1.0
			if cmd == "-" {
				delta = -1
			}
			var res struct {
				VolumeDB float64 `json:"volumeDb"`
			}
			if err = c.request("POST", "/api/volume", map[string]float64{"delta": delta}, &res); err == nil {
				fmt.Fprintf(c.out, "volume %.1f dB\n", res.VolumeDB)
			}
		case "q", "quit":
			fmt.Fprintf(c.out, "left the test open; carry on with: odx compare abx %s\n", id)
			return nil
		case "":
		default:
			fmt.Fprintln(c.out, help)
		}
		if err != nil {
			fmt.Fprintln(c.out, "odx:", err)
		}
	}
	c.printView(v)
	return nil
}
