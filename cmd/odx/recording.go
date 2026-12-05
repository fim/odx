package main

import (
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/fim/odx/internal/sweep"
	"github.com/fim/odx/internal/wavio"
)

// sweepFlags registers the sweep's parameters on fl, defaulting to sweep.Defaults().
func sweepFlags(fl *flag.FlagSet) *sweep.Params {
	p := sweep.Defaults()
	fl.IntVar(&p.FS, "fs", p.FS, "sample rate of the sweep file: 44100, 48000, 88200 or 96000")
	fl.Float64Var(&p.From, "from", p.From, "start frequency, Hz")
	fl.Float64Var(&p.To, "to", p.To, "end frequency, Hz")
	fl.Float64Var(&p.Seconds, "seconds", p.Seconds, "sweep length, s")
	fl.Float64Var(&p.LevelDB, "level", p.LevelDB, "sweep peak level, dBFS")
	fl.Float64Var(&p.FadeIn, "fade-in", p.FadeIn, "fade at the start of the sweep, s")
	fl.Float64Var(&p.FadeOut, "fade-out", p.FadeOut, "fade at its end, s")
	fl.Float64Var(&p.Silence, "silence", p.Silence, "silence before the sweep, s")
	fl.Float64Var(&p.Tail, "tail", p.Tail, "silence after the sweep, s")
	fl.BoolVar(&p.Marker, "marker", p.Marker, "a short chirp before the sweep, to find it in a long recording")
	return &p
}

// sweepArgs is the flags that reproduce p for `measure recording`: the band, length and level always, the rest only
// where they differ from the defaults. The rate does not change the analysis, but it bounds the band, so a rate
// other than 48 kHz is passed on too.
func sweepArgs(p sweep.Params) string {
	d := sweep.Defaults()
	args := fmt.Sprintf("--from %g --to %g --seconds %g --level %g", p.From, p.To, p.Seconds, p.LevelDB)
	for _, o := range []struct {
		name   string
		v, def float64
	}{{"fade-in", p.FadeIn, d.FadeIn}, {"fade-out", p.FadeOut, d.FadeOut}, {"silence", p.Silence, d.Silence}, {"tail", p.Tail, d.Tail}} {
		if o.v != o.def {
			args += fmt.Sprintf(" --%s %g", o.name, o.v)
		}
	}
	if p.Marker {
		args += " --marker"
	}
	if p.FS != d.FS {
		args += fmt.Sprintf(" --fs %d", p.FS)
	}
	return args
}

// sweepCmd writes a sweep file. It needs no gateway: the sweep is fully defined by its parameters, and the gateway
// regenerates the same one to analyse a recording.
func (c *cli) sweepCmd(args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return fmt.Errorf("%w: sweep FILE.wav [--fs --from --to --seconds --level --ch]", errUsage)
	}
	file := args[0]
	fl := flag.NewFlagSet("sweep", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	p := sweepFlags(fl)
	ch := fl.String("ch", "LR", "which side plays the sweep: L, R or LR (both)")
	if err := fl.Parse(args[1:]); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if err := p.Validate(); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	chans, label, err := p.Stereo(*ch)
	if err != nil {
		return fmt.Errorf("%w: --ch must be L, R or LR", errUsage)
	}
	side := map[string]string{"L": "left only", "R": "right only", "LR": "both sides"}[label]
	s := chans[0]
	if err := os.WriteFile(file, wavio.EncodePCM24(p.FS, chans...), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "wrote %s: %.2f s sweep %g Hz–%g Hz at %g dBFS, %.2f s file, %g kHz 24-bit, %s\n",
		file, p.Duration(), p.From, p.To, p.LevelDB, float64(len(s))/float64(p.FS), float64(p.FS)/1000, side)
	fmt.Fprintf(c.out, "record it for at least %.0f s, then: odx measure recording REC.wav --name NAME --channel L|R|0-7 %s\n",
		math.Ceil(float64(len(s))/float64(p.FS)+1), sweepArgs(*p))
	return nil
}

// measureRecording sends a microphone recording of a sweep to the gateway for analysis and storage.
func (c *cli) measureRecording(args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return fmt.Errorf("%w: measure recording FILE.wav --name N --channel CH", errUsage)
	}
	file := args[0]
	fl := flag.NewFlagSet("measure recording", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	p := sweepFlags(fl)
	name := fl.String("name", "", "name for the measurement")
	channel := fl.String("channel", "", "the output the measurement stands for: 0-7, or L/R for a whole side")
	cal := fl.String("cal", "", "microphone calibration ID (see odx mic cal)")
	fileChannel := fl.Int("file-channel", -1, "which channel of a multichannel recording holds the microphone")
	irSeconds := fl.Float64("ir-seconds", 0, "length of the stored impulse, s (default 1)")
	ctx := contextFlags(fl)
	if err := fl.Parse(args[1:]); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if *channel == "" {
		return fmt.Errorf("%w: measure recording needs --channel (output 0-7, or L/R)", errUsage)
	}
	ch, err := parseChannel(*channel)
	if err != nil {
		return err
	}
	if err := p.Validate(); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	body := map[string]any{"name": *name, "channel": ch, "wav": base64.StdEncoding.EncodeToString(data), "sweep": p}
	if *cal != "" {
		body["cal"] = *cal
	}
	if *fileChannel >= 0 {
		body["fileChannel"] = *fileChannel
	}
	if *irSeconds > 0 {
		body["irSeconds"] = *irSeconds
	}
	if err := ctx.into(body); err != nil {
		return err
	}
	var m measurement
	if err := c.request("POST", "/api/measure/recording", body, &m); err != nil {
		return err
	}
	if c.json {
		return json.NewEncoder(c.out).Encode(m)
	}
	c.printMeasurement(m)
	return nil
}

// parseChannel reads an output 0-7, or L/R for a whole side (-1/-2).
func parseChannel(s string) (int, error) {
	switch strings.ToUpper(s) {
	case "L":
		return -1, nil
	case "R":
		return -2, nil
	}
	var n int
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil || n < 0 || n > 7 || fmt.Sprint(n) != s {
		return 0, fmt.Errorf("%w: --channel must be 0-7, L or R", errUsage)
	}
	return n, nil
}

// printRecording adds what a recorded measurement knows: calibration, SPL scale and distortion at a few points.
func (c *cli) printRecording(m measurement) {
	r := m.Recording
	cal := "no microphone calibration"
	if r.Cal != "" {
		cal = "calibration " + r.Cal
	}
	fmt.Fprintf(c.out, "sweep %g–%g Hz, %g s, found %.3f s into the recording; %s", r.Sweep.From, r.Sweep.To, r.Sweep.Seconds, r.SweepAt, cal)
	if r.SPLOffsetDB != nil {
		fmt.Fprintf(c.out, "; response + %.1f dB = SPL (approximate)", *r.SPLOffsetDB)
	}
	fmt.Fprintln(c.out)
	// Distortion has one home for every kind of measurement: /api/measure/{id}/distortion.
	var dist struct {
		Points []struct {
			Hz     float64  `json:"hz"`
			THDPct *float64 `json:"thdPct"`
		} `json:"points"`
	}
	if err := c.request("GET", "/api/measure/"+url.PathEscape(m.ID)+"/distortion", nil, &dist); err != nil {
		fmt.Fprintf(c.out, "distortion unavailable: %v\n", err)
		return
	}
	var parts []string
	for _, hz := range []float64{50, 100, 1000, 5000} {
		best := -1
		for i, d := range dist.Points {
			if d.THDPct != nil && (best < 0 || math.Abs(math.Log(d.Hz/hz)) < math.Abs(math.Log(dist.Points[best].Hz/hz))) {
				best = i
			}
		}
		if best >= 0 && math.Abs(math.Log2(dist.Points[best].Hz/hz)) < 0.25 {
			d := dist.Points[best]
			parts = append(parts, fmt.Sprintf("%s %.2f %%", hzLabel(d.Hz), *d.THDPct))
		}
	}
	if len(parts) > 0 {
		fmt.Fprintf(c.out, "THD: %s\n", strings.Join(parts, ", "))
	}
}

func hzLabel(f float64) string {
	if f >= 1000 {
		return fmt.Sprintf("%g kHz", math.Round(f/100)/10)
	}
	return fmt.Sprintf("%.0f Hz", f)
}

// mic manages microphone calibration files on the gateway.
func (c *cli) mic(args []string) error {
	if len(args) == 0 || args[0] != "cal" {
		return fmt.Errorf("%w: mic cal [ls|add FILE|rm ID]", errUsage)
	}
	args = args[1:]
	if len(args) == 0 || args[0] == "ls" {
		var out struct {
			Cals []struct {
				ID           string   `json:"id"`
				Name         string   `json:"name"`
				Angle        int      `json:"angle"`
				Serial       string   `json:"serial"`
				SensFactorDB *float64 `json:"sensFactorDb"`
				Points       int      `json:"points"`
				LowHz        float64  `json:"lowHz"`
				HighHz       float64  `json:"highHz"`
			} `json:"cals"`
		}
		var raw json.RawMessage
		if err := c.request("GET", "/api/mic/cal", nil, &raw); err != nil {
			return err
		}
		if c.json {
			_, err := c.out.Write(append(raw, '\n'))
			return err
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return err
		}
		if len(out.Cals) == 0 {
			fmt.Fprintln(c.out, "no calibration files; add one with: odx mic cal add FILE.txt [--angle 90]")
			return nil
		}
		tw := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tNAME\tANGLE\tSERIAL\tSENS FACTOR\tRANGE")
		for _, k := range out.Cals {
			sens := "-"
			if k.SensFactorDB != nil {
				sens = fmt.Sprintf("%g dB", *k.SensFactorDB)
			}
			fmt.Fprintf(tw, "%s\t%s\t%d°\t%s\t%s\t%g Hz–%g Hz (%d points)\n", k.ID, k.Name, k.Angle, k.Serial, sens, k.LowHz, k.HighHz, k.Points)
		}
		return tw.Flush()
	}
	switch args[0] {
	case "add":
		if len(args) < 2 || strings.HasPrefix(args[1], "-") {
			return fmt.Errorf("%w: mic cal add FILE [--angle 0|90] [--name N]", errUsage)
		}
		fl := flag.NewFlagSet("mic cal add", flag.ContinueOnError)
		fl.SetOutput(io.Discard)
		angle := fl.Int("angle", -1, "0 (on axis, for speaker sweeps) or 90 (pointing up, for the listening seat); default from the file name")
		name := fl.String("name", "", "a name for it")
		if err := fl.Parse(args[2:]); err != nil {
			return fmt.Errorf("%w: %v", errUsage, err)
		}
		if *angle != -1 && *angle != 0 && *angle != 90 {
			return fmt.Errorf("%w: --angle must be 0 or 90", errUsage)
		}
		text, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		body := map[string]any{"text": string(text), "fileName": filepath.Base(args[1])}
		if *angle >= 0 {
			body["angle"] = *angle
		}
		if *name != "" {
			body["name"] = *name
		}
		var out struct {
			ID     string `json:"id"`
			Angle  int    `json:"angle"`
			Points int    `json:"points"`
		}
		if err := c.request("POST", "/api/mic/cal", body, &out); err != nil {
			return err
		}
		fmt.Fprintf(c.out, "stored %s (%d°, %d points); use it with --cal %s\n", out.ID, out.Angle, out.Points, out.ID)
		return nil
	case "rm":
		if len(args) != 2 {
			return fmt.Errorf("%w: mic cal rm ID", errUsage)
		}
		if err := c.request("DELETE", "/api/mic/cal/"+url.PathEscape(args[1]), nil, nil); err != nil {
			return err
		}
		fmt.Fprintf(c.out, "deleted %s\n", args[1])
		return nil
	}
	return fmt.Errorf("%w: mic cal [ls|add FILE|rm ID]", errUsage)
}

// calDirFor is where calibrations live for a measurements directory: beside it, never inside it (that directory's
// loader takes every .json file in it for a measurement).
func calDirFor(dataDir string) string {
	return filepath.Join(filepath.Dir(filepath.Clean(dataDir)), "mic-cal")
}
