package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/url"
	"strings"
	"text/tabwriter"
)

// The closed loop: playback through the DEQX's streamer, the gateway's own microphone capture, automatic
// measurement and the live transfer function with music (docs/DESIGN.md, "The streamer and the gateway's
// microphone").

// sideArg reads L, R or both.
func sideArg(s string) (string, error) {
	switch strings.ToUpper(s) {
	case "L", "LEFT":
		return "L", nil
	case "R", "RIGHT":
		return "R", nil
	case "BOTH", "LR":
		return "both", nil
	}
	return "", fmt.Errorf("%w: side must be L, R or both, not %q", errUsage, s)
}

func subjectFlag(fl *flag.FlagSet, def string) *string {
	return fl.String("subject", def, "what is measured: speaker, driver or seat")
}

// measureAuto: odx measure auto L|R|both [--level DB] [--name N] [--cal ID] [--device NAME] [--seconds S]
// [--purpose P] [--tag T] [--subject S].
func (c *cli) measureAuto(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: measure auto L|R|both [--level DB] [--cal ID]", errUsage)
	}
	side, err := sideArg(args[0])
	if err != nil {
		return err
	}
	fl := flag.NewFlagSet("measure auto", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	level := fl.Float64("level", math.NaN(), "Master during the sweep, dB (default the sweep ceiling less 10)")
	name := fl.String("name", "", "name for the measurements (the side is appended)")
	cal := fl.String("cal", "", "microphone calibration ID (odx mic cal)")
	device := fl.String("device", "", "a piece of the input device's name (default the gateway's, umik)")
	seconds := fl.Float64("seconds", 0, "sweep length, 1-30 s (default 5)")
	subject := subjectFlag(fl, "")
	compareID := fl.String("compare", "", "the comparison in progress (required during a blind one); --level is then the base volume")
	ctx := contextFlags(fl)
	if err := fl.Parse(args[1:]); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	body := map[string]any{"side": side}
	if *compareID != "" {
		body["compare"] = *compareID
	}
	if !math.IsNaN(*level) {
		body["levelDb"] = *level
	}
	for k, v := range map[string]string{"name": *name, "cal": *cal, "device": *device, "subject": *subject} {
		if v != "" {
			body[k] = v
		}
	}
	if *seconds != 0 {
		body["sweep"] = map[string]any{"fs": 48000, "from": 20, "to": 20000, "seconds": *seconds, "levelDb": -6,
			"fadeIn": 0.05, "fadeOut": 0.02, "silence": 0.5, "tail": 1}
	}
	if err := ctx.into(body); err != nil {
		return err
	}
	return c.autoResult("/api/measure/auto", body)
}

func (c *cli) autoResult(path string, body map[string]any) error {
	var out struct {
		Measurements []measurement `json:"measurements"`
		Tag          string        `json:"tag"`
		Page         string        `json:"page"`
		Report       string        `json:"report"`
		Cal          string        `json:"cal"`
	}
	if !c.json { // --json prints the result alone
		fmt.Fprintln(c.out, "playing the sweep through the streamer and recording… (the unit goes back to its input and volume afterwards)")
	}
	if err := c.request("POST", path, body, &out); err != nil {
		return err
	}
	if c.json {
		return json.NewEncoder(c.out).Encode(out)
	}
	for _, m := range out.Measurements {
		c.printMeasurement(m)
	}
	if out.Tag != "" {
		fmt.Fprintf(c.out, "tag %s", out.Tag)
		if out.Cal != "" {
			fmt.Fprintf(c.out, ", calibration %s", out.Cal)
		}
		fmt.Fprintln(c.out)
	}
	if out.Page != "" {
		fmt.Fprintf(c.out, "report: odx validate --left %s --right %s   (page %s)\n", out.Measurements[0].ID, out.Measurements[1].ID, out.Page)
	}
	return nil
}

// validateNow: odx validate now [--level DB] [--cal ID] [--tag T] [--name N] [--device NAME].
func (c *cli) validateNow(args []string) error {
	fl := flag.NewFlagSet("validate now", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	level := fl.Float64("level", math.NaN(), "Master during the sweeps, dB (default the sweep ceiling less 10)")
	cal := fl.String("cal", "", "calibration ID (default: the only 90° calibration, if there is exactly one)")
	tag := fl.String("tag", "", "tag for the two measurements (default validate-YYYYMMDD-HHMM)")
	name := fl.String("name", "", "name (default validate)")
	device := fl.String("device", "", "a piece of the input device's name")
	compareID := fl.String("compare", "", "the comparison in progress (required during a blind one); --level is then the base volume")
	if err := fl.Parse(args); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	body := map[string]any{}
	if *compareID != "" {
		body["compare"] = *compareID
	}
	if !math.IsNaN(*level) {
		body["levelDb"] = *level
	}
	for k, v := range map[string]string{"cal": *cal, "tag": *tag, "name": *name, "device": *device} {
		if v != "" {
			body[k] = v
		}
	}
	return c.autoResult("/api/validate/now", body)
}

// play: odx play [status] | play noise|tone|sweep [L|R|both] --level DB [...] | play music PATH [L|R|both]
// [--volume DB] | play stop.
func (c *cli) play(args []string) error {
	if len(args) == 0 || args[0] == "status" {
		var st map[string]any
		if err := c.request("GET", "/api/play", nil, &st); err != nil {
			return err
		}
		if c.json {
			return json.NewEncoder(c.out).Encode(st)
		}
		show := func(what string, v any) {
			s, ok := v.(map[string]any)
			if !ok {
				return
			}
			fmt.Fprintf(c.out, "%s: %v (%v), %v", what, s["title"], s["kind"], s["stage"])
			if e, ok := s["error"]; ok {
				fmt.Fprintf(c.out, " — %v", e)
			}
			if u, ok := s["url"]; ok {
				fmt.Fprintf(c.out, "\n  the streamer fetches %v", u)
			}
			fmt.Fprintln(c.out)
		}
		if st["active"] == nil {
			fmt.Fprintln(c.out, "nothing playing")
		}
		show("playing", st["active"])
		show("last", st["last"])
		return nil
	}
	if args[0] == "stop" {
		if err := c.request("POST", "/api/play/stop", map[string]any{}, nil); err != nil {
			return err
		}
		fmt.Fprintln(c.out, "stopped; the unit is back on its input and volume")
		return nil
	}
	kind := args[0]
	rest := args[1:]
	body := map[string]any{"kind": kind}
	if kind == "music" {
		if len(rest) == 0 {
			return fmt.Errorf("%w: play music PATH (see odx music)", errUsage)
		}
		body["path"], rest = rest[0], rest[1:]
	}
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		side, err := sideArg(rest[0])
		if err != nil {
			return err
		}
		body["side"], rest = side, rest[1:]
	}
	fl := flag.NewFlagSet("play", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	level := fl.Float64("level", math.NaN(), "Master for a test signal, dB (sweep ≤ the sweep cap, noise/tone ≤ the noise cap)")
	volume := fl.Float64("volume", math.NaN(), "Master for music, dB (default: as it is)")
	seconds := fl.Float64("seconds", 0, "length of a test signal, s")
	hz := fl.Float64("hz", 1000, "tone frequency, Hz")
	digital := fl.Float64("digital", math.NaN(), "the signal's own level, dBFS (noise RMS default -20, tone peak -20, sweep -6)")
	compareID := fl.String("compare", "", "the comparison in progress this playback is for")
	if err := fl.Parse(rest); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	switch kind {
	case "noise", "tone", "sweep":
		if math.IsNaN(*level) {
			return fmt.Errorf("%w: play %s needs --level DB, the Master it plays at", errUsage, kind)
		}
		body["levelDb"] = *level
	case "music":
		if !math.IsNaN(*volume) {
			body["volumeDb"] = *volume
		}
	default:
		return fmt.Errorf("%w: play noise|tone|sweep|music|stop", errUsage)
	}
	sig := func(def map[string]any) map[string]any {
		if *seconds != 0 {
			def["seconds"] = *seconds
		}
		if !math.IsNaN(*digital) {
			def["levelDb"] = *digital
		}
		return def
	}
	switch kind {
	case "noise":
		body["noise"] = sig(map[string]any{"fs": 48000, "seconds": 30, "levelDb": -20, "from": 20, "to": 20000})
	case "tone":
		body["tone"] = sig(map[string]any{"fs": 48000, "hz": *hz, "seconds": 10, "levelDb": -20})
	case "sweep":
		body["sweep"] = sig(map[string]any{"fs": 48000, "from": 20, "to": 20000, "seconds": 5, "levelDb": -6, "fadeIn": 0.05, "fadeOut": 0.02, "silence": 0.5, "tail": 1})
	}
	if *compareID != "" {
		body["compare"] = *compareID
	}
	var out map[string]any
	if err := c.request("POST", "/api/play", body, &out); err != nil {
		return err
	}
	if c.json {
		return json.NewEncoder(c.out).Encode(out)
	}
	fmt.Fprintf(c.out, "playing %v (%.0f s); `odx play stop` ends it and puts the unit back\n", out["title"], out["seconds"])
	return nil
}

// music: odx music [PATH]
func (c *cli) music(args []string) error {
	path := ""
	if len(args) > 0 {
		path = args[0]
	}
	var out struct {
		Dir     string `json:"dir"`
		Entries []struct {
			Name, Path string
			Dir        bool
			Size       int64
		} `json:"entries"`
	}
	if err := c.request("GET", "/api/music?path="+url.QueryEscape(path), nil, &out); err != nil {
		return err
	}
	if c.json {
		return json.NewEncoder(c.out).Encode(out)
	}
	for _, e := range out.Entries {
		if e.Dir {
			fmt.Fprintf(c.out, "%s/\n", e.Path)
		} else {
			fmt.Fprintf(c.out, "%s  (%.1f MB)\n", e.Path, float64(e.Size)/1e6)
		}
	}
	return nil
}

// capture: odx capture [devices] | capture test [--seconds S] [--device NAME]
func (c *cli) captureCmd(args []string) error {
	if len(args) == 0 || args[0] == "devices" {
		var out struct {
			Devices []struct {
				Index int
				Name  string
			}
			Device  *struct{ Name string }
			Want    string
			Problem string
		}
		if err := c.request("GET", "/api/capture/devices", nil, &out); err != nil {
			return err
		}
		if c.json {
			return json.NewEncoder(c.out).Encode(out)
		}
		for _, d := range out.Devices {
			mark := " "
			if out.Device != nil && out.Device.Name == d.Name {
				mark = "*"
			}
			fmt.Fprintf(c.out, "%s [%d] %s\n", mark, d.Index, d.Name)
		}
		if out.Problem != "" {
			fmt.Fprintln(c.out, out.Problem)
		}
		return nil
	}
	if args[0] != "test" {
		return fmt.Errorf("%w: capture [devices] | capture test [--seconds S] [--device NAME]", errUsage)
	}
	fl := flag.NewFlagSet("capture test", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	seconds := fl.Float64("seconds", 1, "how long to record, 0.5-5 s")
	device := fl.String("device", "", "a piece of the input device's name")
	if err := fl.Parse(args[1:]); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	body := map[string]any{"seconds": *seconds}
	if *device != "" {
		body["device"] = *device
	}
	var out struct {
		Device   struct{ Name string } `json:"device"`
		Rate     int                   `json:"rate"`
		PeakDBFS float64               `json:"peakDbfs"`
		RMSDBFS  float64               `json:"rmsDbfs"`
	}
	if err := c.request("POST", "/api/capture/test", body, &out); err != nil {
		return err
	}
	if c.json {
		return json.NewEncoder(c.out).Encode(out)
	}
	fmt.Fprintf(c.out, "%s at %d Hz: peak %.1f dBFS, RMS %.1f dBFS — the gateway can hear the microphone\n", out.Device.Name, out.Rate, out.PeakDBFS, out.RMSDBFS)
	return nil
}

// live: odx live [status] | live start PATH [L|R|both] [--volume DB] [--cal ID] [--compare ID] | live stop
func (c *cli) liveCmd(args []string) error {
	if len(args) == 0 || args[0] == "status" {
		var out struct {
			Session *liveSummary `json:"session"`
		}
		if err := c.request("GET", "/api/live", nil, &out); err != nil {
			return err
		}
		if c.json {
			return json.NewEncoder(c.out).Encode(out)
		}
		if out.Session == nil {
			fmt.Fprintln(c.out, "no live measurement")
			return nil
		}
		c.printLive(out.Session)
		return nil
	}
	switch args[0] {
	case "stop":
		var out struct {
			Session *liveSummary `json:"session"`
		}
		if err := c.request("POST", "/api/live/stop", map[string]any{}, &out); err != nil {
			return err
		}
		if out.Session == nil {
			fmt.Fprintln(c.out, "no live measurement was running")
			return nil
		}
		c.printLive(out.Session)
		return nil
	case "start":
	default:
		return fmt.Errorf("%w: live [status] | live start PATH [L|R|both] [--volume DB] [--cal ID] | live stop", errUsage)
	}
	rest := args[1:]
	if len(rest) == 0 {
		return fmt.Errorf("%w: live start PATH (see odx music)", errUsage)
	}
	body := map[string]any{"path": rest[0], "side": "both"}
	rest = rest[1:]
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		side, err := sideArg(rest[0])
		if err != nil {
			return err
		}
		body["side"], rest = side, rest[1:]
	}
	fl := flag.NewFlagSet("live start", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	volume := fl.Float64("volume", math.NaN(), "Master while the track plays, dB (default: as it is)")
	cal := fl.String("cal", "", "microphone calibration ID")
	compareID := fl.String("compare", "", "the comparison in progress (states are then its contenders)")
	name := fl.String("name", "", "name for the stored measurements (default live)")
	if err := fl.Parse(rest); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if !math.IsNaN(*volume) {
		body["volumeDb"] = *volume
	}
	for k, v := range map[string]string{"cal": *cal, "compare": *compareID, "name": *name} {
		if v != "" {
			body[k] = v
		}
	}
	var out liveSummary
	if err := c.request("POST", "/api/live", body, &out); err != nil {
		return err
	}
	if c.json {
		return json.NewEncoder(c.out).Encode(out)
	}
	fmt.Fprintf(c.out, "measuring with %s; watch it on /live.html; `odx live stop` ends it (states are stored then)\n", out.Title)
	return nil
}

type liveSummary struct {
	ID      string `json:"id"`
	Running bool   `json:"running"`
	Title   string `json:"title"`
	Side    string `json:"side"`
	Error   string `json:"error"`
	Status  struct {
		Locked   bool    `json:"locked"`
		DriftPPM float64 `json:"driftPpm"`
		Position float64 `json:"position"`
	} `json:"status"`
	States []struct {
		Label        string   `json:"label"`
		Seconds      float64  `json:"seconds"`
		Current      bool     `json:"current"`
		Measurements []string `json:"measurements"`
	} `json:"states"`
}

func (c *cli) printLive(s *liveSummary) {
	state := "ended"
	if s.Running {
		state = "running"
	}
	fmt.Fprintf(c.out, "live %s: %s (%s), %s", s.ID, s.Title, s.Side, state)
	if s.Status.Locked {
		fmt.Fprintf(c.out, ", locked, %.1f s in, clock drift %+.1f ppm", s.Status.Position, s.Status.DriftPPM)
	}
	fmt.Fprintln(c.out)
	if s.Error != "" {
		fmt.Fprintln(c.out, "error:", s.Error)
	}
	tw := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "\tSTATE\tMUSIC\tSTORED")
	for _, st := range s.States {
		mark := ""
		if st.Current {
			mark = "▶"
		}
		fmt.Fprintf(tw, "%s\t%s\t%.0f s\t%s\n", mark, st.Label, st.Seconds, strings.Join(st.Measurements, ", "))
	}
	_ = tw.Flush()
}
