package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/url"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/fim/odx/internal/validate"
)

// measureContext is a measurement's playback context as the gateway reports it.
type measureContext struct {
	Purpose       string   `json:"purpose"`
	Tag           string   `json:"tag"`
	Offline       bool     `json:"offline"`
	Profile       string   `json:"profile"`
	Bypassed      bool     `json:"bypassed"`
	EQSet         string   `json:"eqSet"`
	VolumeDB      *float64 `json:"volumeDb"`
	Chain         string   `json:"chain"`
	EQ            string   `json:"eq"`
	FilterProfile string   `json:"filterProfile"`
}

// describe is the context in a few words: purpose, profile, EQ, Master, tag.
func (c *measureContext) describe() string {
	if c == nil {
		return "no context (measured before contexts were kept)"
	}
	parts := []string{c.Purpose}
	switch {
	case c.Offline:
		parts = append(parts, "unit offline")
	default:
		p := c.Profile
		if c.Bypassed {
			p += " (bypassed)"
		}
		parts = append(parts, "profile "+p, "EQ "+c.EQSet)
		if c.VolumeDB != nil {
			parts = append(parts, fmt.Sprintf("Master %.1f dB", *c.VolumeDB))
		}
	}
	switch c.Chain {
	case "profile-fir":
		parts = append(parts, "setup sweep through "+c.FilterProfile+"'s filter (EQ unverified)")
	case "flat", "driver":
		parts = append(parts, "setup sweep without the correction")
	}
	if c.Tag != "" {
		parts = append(parts, "tag "+c.Tag)
	}
	return strings.Join(parts, ", ")
}

// ctxFlags are a new measurement's --purpose and --tag.
type ctxFlags struct{ purpose, tag *string }

func contextFlags(fl *flag.FlagSet) ctxFlags {
	return ctxFlags{
		purpose: fl.String("purpose", "", "design (default) or validation: why the measurement is taken"),
		tag:     fl.String("tag", "", "free text kept with the measurement, e.g. a compare session's ID"),
	}
}

// into checks the flags and adds them to a request body.
func (f ctxFlags) into(body map[string]any) error {
	if *f.purpose != "" {
		if err := validate.CheckPurpose(*f.purpose); err != nil {
			return fmt.Errorf("%w: --%v", errUsage, err)
		}
		body["purpose"] = *f.purpose
	}
	if *f.tag != "" {
		t, err := validate.CleanTag(*f.tag)
		if err != nil {
			return fmt.Errorf("%w: --tag: %v", errUsage, err)
		}
		body["tag"] = t
	}
	return nil
}

// measureLs lists measurements by context: odx measure ls [--profile P] [--eq-set S] [--purpose design|validation]
// [--tag T] [--since TIME] [--until TIME] [--sessions] [--gap MIN].
func (c *cli) measureLs(args []string) error {
	fl := flag.NewFlagSet("measure ls", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	profile := fl.String("profile", "", "only measurements taken with this profile active")
	eqSet := fl.String("eq-set", "", "only those taken with this EQ set (or custom, off)")
	purpose := fl.String("purpose", "", "design or validation")
	tag := fl.String("tag", "", "only those with this tag (e.g. a compare session's ID)")
	since := fl.String("since", "", "taken at or after this time (RFC 3339, e.g. 2026-11-10T20:00:00Z)")
	until := fl.String("until", "", "taken at or before this time")
	sessions := fl.Bool("sessions", false, "group them into sessions (same context, no long pause)")
	gap := fl.Float64("gap", 0, "minutes of pause that start a new session (default 30)")
	if err := fl.Parse(args); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if fl.NArg() > 0 {
		return fmt.Errorf("%w: measure ls takes only flags, not %q", errUsage, fl.Arg(0))
	}
	if *purpose != "" {
		if err := validate.CheckPurpose(*purpose); err != nil {
			return fmt.Errorf("%w: --%v", errUsage, err)
		}
	}
	for _, t := range []string{*since, *until} {
		if t != "" {
			if _, err := time.Parse(time.RFC3339, t); err != nil {
				return fmt.Errorf("%w: --since and --until take a time like 2026-11-10T20:00:00Z", errUsage)
			}
		}
	}
	q := url.Values{}
	for k, v := range map[string]string{"profile": *profile, "eqSet": *eqSet, "purpose": *purpose, "tag": *tag, "since": *since, "until": *until} {
		if v != "" {
			q.Set(k, v)
		}
	}
	if *gap > 0 {
		q.Set("gap", strconv.FormatFloat(*gap, 'f', -1, 64))
	}
	path := "/api/measurements"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var res struct {
		Measurements []measurement `json:"measurements"`
		Sessions     []struct {
			ID        string    `json:"id"`
			From      time.Time `json:"from"`
			To        time.Time `json:"to"`
			Profile   string    `json:"profile"`
			EQSet     string    `json:"eqSet"`
			Tag       string    `json:"tag"`
			Known     bool      `json:"known"`
			Purposes  []string  `json:"purposes"`
			Count     int       `json:"count"`
			Left      []string  `json:"left"`
			Right     []string  `json:"right"`
			Validated bool      `json:"validated"`
			VLeft     []string  `json:"validationLeft"`
			VRight    []string  `json:"validationRight"`
			VBoth     []string  `json:"validationBoth"`
		} `json:"sessions"`
	}
	if err := c.request("GET", path, nil, &res); err != nil {
		return err
	}
	if c.json {
		return json.NewEncoder(c.out).Encode(res)
	}
	if *sessions {
		if len(res.Sessions) == 0 {
			fmt.Fprintln(c.out, "no sessions")
		}
		for _, s := range res.Sessions {
			what := "no context"
			if s.Known {
				what = fmt.Sprintf("profile %s, EQ %s", s.Profile, s.EQSet)
				if s.Tag != "" {
					what += ", tag " + s.Tag
				}
				what += ", " + strings.Join(s.Purposes, "+")
			}
			fmt.Fprintf(c.out, "%s  %s – %s  %d measurements  %s\n", s.ID, s.From.Local().Format("2 Jan 15:04"), s.To.Local().Format("15:04"), s.Count, what)
			if len(s.VLeft)+len(s.VRight)+len(s.VBoth) > 0 {
				cmd := "    odx validate"
				if len(s.VLeft) > 0 {
					cmd += " --left " + strings.Join(s.VLeft, ",")
				}
				if len(s.VRight) > 0 {
					cmd += " --right " + strings.Join(s.VRight, ",")
				}
				if len(s.VBoth) > 0 {
					cmd += " --both " + strings.Join(s.VBoth, ",")
				}
				fmt.Fprintln(c.out, cmd)
			}
		}
		return nil
	}
	if len(res.Measurements) == 0 {
		fmt.Fprintln(c.out, "no measurements match")
		return nil
	}
	tw := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tOUTPUT\tPURPOSE\tPROFILE\tEQ\tTAG")
	for _, m := range res.Measurements {
		purpose, profile, eq, tag := "–", "–", "–", ""
		if x := m.Context; x != nil {
			purpose, profile, eq, tag = x.Purpose, x.Profile, x.EQSet, x.Tag
			if x.Offline {
				profile, eq = "(offline)", "(offline)"
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", m.ID, m.Name, channelLabel(m.Channel), purpose, profile, eq, tag)
	}
	return tw.Flush()
}

// validateCmd prints the validation report: odx validate [--group NAME | --left ID,… --right ID,…] [--both ID,…] [--design-group
// NAME | --design-left ID,… --design-right ID,…] [--profile P|none] [--eq context|unit|off|SET] [--simulate-eq]
// [--speaker-left ID] [--speaker-right ID] [--tol RANGES] [--room-gain DB] [--knee HZ] [--tilt DB] [--smooth OCT]
// [--pre-ring-limit DB].
func (c *cli) validateCmd(args []string) error {
	if len(args) > 0 && args[0] == "now" {
		return c.validateNow(args[1:])
	}
	fl := flag.NewFlagSet("validate", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	group := fl.String("group", "", "validation group (positions measured after the fix)")
	left := fl.String("left", "", "validation measurements, left side: ID,ID,…")
	right := fl.String("right", "", "validation measurements, right side")
	both := fl.String("both", "", "validation measurements of both speakers together (L+R, a live measurement's sum)")
	dgroup := fl.String("design-group", "", "the group the fix was designed from")
	dleft := fl.String("design-left", "", "design measurements, left side")
	dright := fl.String("design-right", "", "design measurements, right side")
	profile := fl.String("profile", "", "installed profile (default: the one the validation measurements played through; none: no filter)")
	eq := fl.String("eq", "", "EQ in the prediction: context (default), unit, off or a set's name")
	simulate := fl.Bool("simulate-eq", false, "apply the EQ to setup-mode measurements, whose EQ inclusion is unverified")
	spkL := fl.String("speaker-left", "", "a left speaker measurement for the pre-ringing check")
	spkR := fl.String("speaker-right", "", "a right speaker measurement for the pre-ringing check")
	tol := fl.String("tol", "", "scored tolerance ranges LOW-HIGH:DB,… (default 25-500:3, the range room EQ changes)")
	target := fl.String("target", "", "target preset: default, flat, harman2013, bk1974, dolby-music")
	targetSet := fl.String("target-set", "", "check against the target this EQ set was designed to")
	roomGain := fl.Float64("room-gain", math.NaN(), "target room gain below the knee, dB")
	knee := fl.Float64("knee", math.NaN(), "target knee, Hz")
	tilt := fl.Float64("tilt", math.NaN(), "target tilt, dB per octave")
	smooth := fl.Float64("smooth", math.NaN(), "smoothing in octaves (default 1/6)")
	preRing := fl.Float64("pre-ring-limit", math.NaN(), "pre-ringing limit, dB re the direct sound (default -25)")
	if err := fl.Parse(args); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	switch {
	case fl.NArg() > 0:
		return fmt.Errorf("%w: validate takes only flags, not %q", errUsage, fl.Arg(0))
	case *group == "" && *left == "" && *right == "" && *both == "":
		return fmt.Errorf("%w: validate needs --group, --left/--right or --both (the measurements taken after the fix)", errUsage)
	case *group != "" && (*left != "" || *right != ""):
		return fmt.Errorf("%w: validate takes --group or --left/--right, not both", errUsage)
	case *dgroup != "" && (*dleft != "" || *dright != ""):
		return fmt.Errorf("%w: validate takes --design-group or --design-left/--design-right, not both", errUsage)
	}
	if *tol != "" {
		if _, err := validate.ParseTolerances(*tol); err != nil {
			return fmt.Errorf("%w: --tol: %v", errUsage, err)
		}
	}
	q := url.Values{}
	for k, v := range map[string]string{"group": *group, "left": *left, "right": *right, "both": *both, "designGroup": *dgroup, "designLeft": *dleft,
		"designRight": *dright, "profile": *profile, "eq": *eq, "speakerLeft": *spkL, "speakerRight": *spkR, "tol": *tol, "target": *target, "targetSet": *targetSet} {
		if v != "" {
			q.Set(k, v)
		}
	}
	if *simulate {
		q.Set("simulateEq", "true")
	}
	for k, v := range map[string]*float64{"roomGainDb": roomGain, "kneeHz": knee, "tiltDbPerOct": tilt, "smooth": smooth, "preRingLimitDb": preRing} {
		if !math.IsNaN(*v) {
			q.Set(k, strconv.FormatFloat(*v, 'f', -1, 64))
		}
	}
	var raw json.RawMessage
	if err := c.request("GET", "/api/validate?"+q.Encode(), nil, &raw); err != nil {
		return err
	}
	if c.json {
		_, err := c.out.Write(append(raw, '\n'))
		return err
	}
	var r struct {
		Profile struct {
			Name    string `json:"name"`
			Applied bool   `json:"applied"`
		} `json:"profile"`
		EQ struct {
			Source string            `json:"source"`
			Bands  []json.RawMessage `json:"bands"`
		} `json:"eq"`
		Sides []struct {
			Channel   string  `json:"channel"`
			LevelDB   float64 `json:"levelDb"`
			Simulated bool    `json:"simulated"`
			Members   []struct{ ID string }
			Bands     []struct {
				Hz          float64  `json:"hz"`
				ToleranceDB float64  `json:"toleranceDb"`
				MeasuredDB  float64  `json:"measuredDb"`
				TargetDB    float64  `json:"targetDb"`
				DeviationDB float64  `json:"deviationDb"`
				Pass        bool     `json:"pass"`
				PredictedDB *float64 `json:"predictedDb"`
				ErrorDB     *float64 `json:"errorDb"`
			} `json:"bands"`
			Decay struct {
				Before, After *struct {
					Bands []struct {
						Hz          float64  `json:"hz"`
						EDTS        *float64 `json:"edtS"`
						T20S        *float64 `json:"t20S"`
						EDTReliable bool     `json:"edtReliable"`
					} `json:"bands"`
				}
			} `json:"decay"`
			PreRing *struct {
				ID          string  `json:"id"`
				Source      string  `json:"source"`
				PreEnergyDB float64 `json:"preEnergyDb"`
				LimitDB     float64 `json:"limitDb"`
				PrePeakDB   float64 `json:"prePeakDb"`
				PrePeakMs   float64 `json:"prePeakMs"`
				Pass        bool    `json:"pass"`
			} `json:"preRing"`
		} `json:"sides"`
		LR []struct {
			Hz          float64 `json:"hz"`
			DiffDB      float64 `json:"diffDb"`
			ToleranceDB float64 `json:"toleranceDb"`
			Pass        bool    `json:"pass"`
		} `json:"lr"`
		LRLevelDB *float64 `json:"lrLevelDb"`
		Summary   []string `json:"summary"`
		Notes     []string `json:"notes"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return err
	}
	for _, s := range r.Summary {
		fmt.Fprintln(c.out, s)
	}
	prof := "no profile filter in the prediction"
	if r.Profile.Name != "" {
		prof = "profile " + r.Profile.Name
		if !r.Profile.Applied {
			prof += " (its filter is not in the prediction)"
		}
	}
	fmt.Fprintf(c.out, "\n%s; EQ %s (%d bands)\n", prof, r.EQ.Source, len(r.EQ.Bands))
	mark := func(ok bool) string {
		if ok {
			return "pass"
		}
		return "FAIL"
	}
	sd := func(v float64) string { return strings.Replace(fmt.Sprintf("%+.1f", v), "-", "−", 1) }
	for _, s := range r.Sides {
		what := s.Channel + " side"
		if s.Channel == "LR" {
			what = "Both speakers (L+R)"
		}
		head := fmt.Sprintf("\n%s, %d positions, level %.1f dB", what, len(s.Members), s.LevelDB)
		if s.Simulated {
			head += ", EQ simulated on the measurements"
		}
		fmt.Fprintln(c.out, head)
		tw := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', tabwriter.AlignRight)
		fmt.Fprintln(tw, "band\tmeasured\ttarget\tdeviation\tlimit\t\tpredicted\tmeas−pred\t")
		for _, b := range s.Bands {
			pred, errs := "–", "–"
			if b.PredictedDB != nil {
				pred, errs = sd(*b.PredictedDB), sd(*b.ErrorDB)
			}
			fmt.Fprintf(tw, "%g Hz\t%s\t%s\t%s\t±%g\t%s\t%s\t%s\t\n", b.Hz, sd(b.MeasuredDB), sd(b.TargetDB), sd(b.DeviationDB), b.ToleranceDB, mark(b.Pass), pred, errs)
		}
		tw.Flush()
		if d := s.Decay; d.After != nil {
			fmt.Fprint(c.out, "decay (EDT):")
			for _, a := range d.After.Bands {
				if a.EDTS == nil {
					continue
				}
				line := fmt.Sprintf(" %g Hz %.2f s", a.Hz, *a.EDTS)
				if d.Before != nil {
					for _, b := range d.Before.Bands {
						if b.Hz == a.Hz && b.EDTS != nil {
							line = fmt.Sprintf(" %g Hz %.2f → %.2f s", a.Hz, *b.EDTS, *a.EDTS)
						}
					}
				}
				if !a.EDTReliable {
					line += " (unreliable)"
				}
				fmt.Fprint(c.out, line+";")
			}
			fmt.Fprintln(c.out)
		}
		if p := s.PreRing; p != nil {
			fmt.Fprintf(c.out, "pre-ringing (%s, %s): energy before the peak %s dB, limit %s dB: %s; largest %s dB %.1f ms ahead\n",
				p.ID, p.Source, sd(p.PreEnergyDB), sd(p.LimitDB), mark(p.Pass), sd(p.PrePeakDB), p.PrePeakMs)
		}
	}
	if len(r.LR) > 0 {
		lvl := ""
		if r.LRLevelDB != nil {
			lvl = fmt.Sprintf(" (level L − R %s dB)", sd(*r.LRLevelDB))
		}
		fmt.Fprintf(c.out, "\nL − R per band%s:", lvl)
		for _, b := range r.LR {
			s := fmt.Sprintf(" %g Hz %s", b.Hz, sd(b.DiffDB))
			if !b.Pass {
				s += " FAIL"
			}
			fmt.Fprint(c.out, s+";")
		}
		fmt.Fprintln(c.out)
	}
	if len(r.Notes) > 0 {
		fmt.Fprintln(c.out, "\nnotes:")
		for _, n := range r.Notes {
			fmt.Fprintln(c.out, "  "+n)
		}
	}
	return nil
}
