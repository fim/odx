// Command odx controls a DEQX PRE-8. `odx serve` runs the gateway and web UI; every other subcommand talks to
// that gateway over HTTP.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/fim/odx/internal/apierr"
	"github.com/fim/odx/internal/capture"
	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/mcpserver"
	"github.com/fim/odx/internal/measure"
	"github.com/fim/odx/internal/media"
	"github.com/fim/odx/internal/origin"
	"github.com/fim/odx/internal/secret"
	"github.com/fim/odx/internal/tlscert"
	"github.com/fim/odx/internal/unit"
	"github.com/fim/odx/internal/writes"
	"github.com/fim/odx/web"
)

const usage = `usage: odx [--gateway URL] [--json] <command> [args]

  serve [flags]                 run the gateway and web UI, with MCP at /mcp; read-only unless --writes (odx serve -h)
  mcp [--mcp read|full]         MCP server on stdin/stdout for AI clients, calling the gateway (docs/MCP.md)
  status                        volume, mute, source, profile, what the gateway may write
  info                          unit identity, sample rate, board voltages
  vol [-30 | +2 | up [N] | down [N]]
  mute [on | off | toggle]
  source [NAME]                 list the inputs with their names, or select one by canonical name (streaming rca
                                optical2 xlr usb coax phono optical1 aes), alias or name (e.g. the unit's "tv")
  source rename SOURCE NAME | source rename SOURCE --reset
                                a local name for an input (shown everywhere); --reset shows the unit's own again
  profile [ls]                  list profiles (* = active)
  profile use NAME [--bypass]
  profile rename OLD NEW | dup NAME | rm NAME
  profile export NAME [FILE|-]  save a profile as .deqx-profile.json
  profile measurements NAME [FILE|-]   save its stored room/speaker measurements
  profile import FILE [--name NAME] [--tweeter-protect-hz HZ | --full-range-on-high-outputs]
                                upload (safety-checked; outputs 6/7 must be high-passed for a tweeter)
  trim [CH DB | CH mute|unmute|invert|normal]     output channels 0-7
  delay [CH SAMPLES]            per-channel delay, samples at 48 kHz
  peq [ls] | peq add FC DB Q [L|R] | peq rm N | peq clear
  peq import FILE [L|R] [--append]   load a REW "Export filter settings as text" file
  peq sets                      saved EQ sets (* = the set now on the unit)
  peq save NAME | peq use NAME | peq forget NAME   save the current bands as a set, apply one, delete one
  peq rename OLD NEW            rename a saved EQ set (its favourite and notes follow)
  peq off | peq on              stash the bands and clear the EQ; put them back
  undo                          put back the profile and EQ from before the last EQ or profile write (once)
  restore-point [show] | restore-point restore | restore-point release
                                what an interrupted measurement run found on the unit; put it back; or keep what plays
  fav [ls] | fav add|rm profile|eq NAME
                                favourite profiles and EQ sets (listed first everywhere)
  note ls [KIND NAME] | note add KIND NAME TEXT [--author A] | note edit ID TEXT | note rm ID
                                dated notes on a profile, eq (set), compare (ID) or measurement (ID); --author
                                defaults to $ODX_AUTHOR
  note orphans [clear [ID] | restore ID [NAME]]
                                notes left by deleted items: read, clear, or put back onto an item
  stream [play|pause|stop|toggle|next|prev]
  watch                         print every state change
  meters [--once]               live input/output levels (dBFS)
  diag [ID]                     list the unit's diagnostic logs, or print one
  setup on|off                  enter/leave setup (calibration) mode for DEQX's setup app
  measure                       setup state and stored sweeps
  measure sweep CH --level DB [--name N] [--on 2,3] [--profile-filter [--filter-profile P]] [--purpose design|validation] [--tag T]
                                CH 0-5, or L/R for a whole side (then --on names its outputs); --profile-filter loads the
                                active profile's filter for those outputs into the measurement filter (correction included;
                                whether the unit's EQ is in a setup-mode sweep is unverified)
  measure ls [--profile P] [--eq-set S] [--purpose design|validation] [--tag T] [--since TIME] [--until TIME]
          [--sessions] [--gap MIN]
                                measurements by playback context, or grouped into sessions
  measure show ID [--gate MS]   analysis and gated response (1/3 octave)
  measure export ID FILE.wav    the impulse as a WAV REW can import
  measure rename ID NAME        a new name; the ID stays, so groups, notes and comparisons keep working
  measure archive ID | measure unarchive ID
                                hide a take from the pages' lists and pickers (nothing is deleted), or bring it back
  measure rm ID | measure stop
  measure recording FILE.wav --name N --channel CH [--cal ID] [--file-channel K] [sweep flags] [--ir-seconds S]
          [--purpose design|validation] [--tag T]
                                analyse a microphone recording of a sweep made by "odx sweep" (any mic, any player)
                                and store it as a measurement (CH: output 0-7, or L/R)
  measure auto L|R|both [--level DB] [--cal ID] [--name N] [--device NAME] [--seconds S] [--purpose P] [--tag T]
          [--subject speaker|driver|seat]
                                play the sweep through the DEQX's streamer while the gateway records the UMIK itself,
                                and store the result (the unit goes back to its input and volume afterwards)
  validate now [--level DB] [--cal ID] [--tag T]
                                one automatic seat measurement of both sides for validation, and its report
  play [status] | play stop     what the gateway plays through the streamer; stop it and put the unit back
  play noise|tone|sweep [L|R|both] --level DB [--seconds S] [--hz HZ] [--digital DBFS]
                                a test signal through the streamer at Master DB (noise and tone ≤ --max-noise)
  play music PATH [L|R|both] [--volume DB]
                                a track from the music folder through the streamer
  music [PATH]                  list the music folder (serve --music-dir, default ~/Music)
  streamer [status]             the gateway as a network player: what plays, the output, the front ends
  streamer output wired DEVICE | wireless | none
                                where it plays: an audio device of the gateway's computer (the DEQX's USB input),
                                or a stream the DEQX's own streamer fetches; the DEQX's input is yours to switch
                                (odx source)
  streamer test [pink|sine] [SECONDS] | streamer stop
                                a quiet test signal (−30 dBFS) through the chosen output, to check it end to end
  streamer volume fixed|down    what a controller's volume does: nothing, or attenuate (never louder)
  streamer frontend ID on|off   start or stop one front end (slimproto, upnp, airplay, spotify)
  capture [devices] | capture test [--seconds S] [--device NAME]
                                the gateway's microphone inputs; record a moment and report its level
  live [status] | live start PATH [L|R|both] [--volume DB] [--cal ID] [--compare ID] | live stop
                                transfer function from music: states per profile/EQ/contender, stored at the end
  sweep FILE.wav [--fs 48000] [--from 20] [--to 20000] [--seconds 5] [--level -6] [--ch L|R|LR] [--marker]
          [--silence 0.5] [--tail 1] [--fade-in 0.05] [--fade-out 0.02]
                                write a log sweep (24-bit WAV) to play from any player or the streamer
  mic cal [ls] | mic cal add FILE [--angle 0|90] [--name N] | mic cal rm ID
                                microphone calibration files (UMIK-1 / REW format)
  measure group                 measurement groups (mic positions averaged for room EQ)
  measure group create NAME --left ID,ID,… [--right ID,ID,…]   define (or redefine) a group; first ID = centre
  measure group show NAME [--method power|db] [--normalize band|none] [--centre-weight W] [--smooth OCT]
                                the averaged response per side with the spread across positions (1/3 octave)
  measure group rm NAME | measure group rename NAME NEW
  correct --left ID [--right ID] [--gate MS] [--boost DB] [--cut DB] [--max HZ] [--smooth OCT] [--linear-phase]
          [--outputs 2,3] [--install NAME]
                                design a speaker correction from stored sweeps; preview, or install as a profile
  correct --room --left ID [--right ID] [--more-left ID,…] [--more-right ID,…] [--room-low HZ] [--room-high HZ]
          [--boost DB] [--cut DB] [--target PRESET] [--phase [--phase-low HZ] [--phase-high HZ]] [--base none]
          [--outputs 2,3] [--install NAME]
                                an in-room FIR from seat sweeps (frequency-dependent window, target, minimum phase,
                                optionally excess phase): stacked on the profile the seat was measured through
  audition start --left ID --right ID [the correct design flags, --room ones included] [--detach]
                                hear the design on the music the gateway streams, A/B against the installed
                                profile, without installing it: a, b or Enter to switch, q to stop
  audition [status] | a | b | keepalive | stop
                                the audition in progress (a detached one ends after 2 min without a keepalive)
  roomeq --left ID [--right ID] [--room-gain DB] [--max-bands N] [--max-cut DB] [--tolerance DB] [--apply]
                                propose bass cuts from in-room sweeps taken at the seat; --apply writes them to the EQ
  roomeq --group NAME [--method power|db] [--normalize band|none] [--centre-weight W] [...]
                                the same from a group's averaged positions; peaks the positions disagree on are left alone
  validate [--group NAME | --left ID,… --right ID,…] [--design-group NAME | --design-left ID,… --design-right ID,…]
          [--profile P|none] [--eq context|unit|off|SET] [--simulate-eq] [--speaker-left ID] [--speaker-right ID]
          [--tol 30-200:3,200-10000:2] [--room-gain DB] [--knee HZ] [--tilt DB] [--smooth OCT] [--pre-ring-limit DB]
                                check the room after the fix: measured vs predicted vs target per third octave,
                                left vs right, decay before/after, pre-ringing
  import fir FILE.wav --name N [--outputs 2,3 | --channels 0:2,1:3]
          [--tweeter-protect-hz HZ | --full-range-on-high-outputs]
                                install a filter from a WAV (any rate; at most 4096 taps at 48 kHz) as a profile
  import measurement FILE.wav --name N --channel CH [--file-channel K]
                                store an impulse response from a WAV as a measurement (CH: output 0-7, or L/R)
  compare                       the comparison in progress and the recent ones
  compare new --a PROFILE[:bypass][@EQSET] --b … [--c …] [--d …] [--blind | --abx [--trials N]] [--seat L_ID,R_ID]
                                level-matched listening comparison: each contender is trimmed down to the
                                quietest as predicted at the seat (@off: no EQ; no @: the profile's own EQ)
  compare show ID | play ID LABEL | trim ID LABEL DB | rate ID LABEL 1-5
  compare abx ID [--trials 10]  interactive ABX test in the terminal (starts it on a labelled pair)
  compare end ID | abandon ID   reveal and finish, or drop without a reveal

The gateway defaults to $ODX_GATEWAY or http://127.0.0.1:7341.
`

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

type cli struct {
	gateway string
	json    bool
	out     io.Writer
	http    *http.Client
}

var errUsage = errors.New("usage")

func run(args []string, stdout, stderr io.Writer) int {
	c := &cli{gateway: os.Getenv("ODX_GATEWAY"), out: stdout, http: &http.Client{Timeout: 2 * time.Minute}} // profile import/export may take a minute on a busy unit
	if c.gateway == "" {
		c.gateway = "http://127.0.0.1:7341"
	}
	// Global flags come before the command; parse them by hand so "vol -30" is not taken for a flag.
	for len(args) > 0 {
		switch {
		case args[0] == "--json":
			c.json, args = true, args[1:]
		case args[0] == "--gateway" && len(args) > 1:
			c.gateway, args = args[1], args[2:]
		case strings.HasPrefix(args[0], "--gateway="):
			c.gateway, args = strings.TrimPrefix(args[0], "--gateway="), args[1:]
		case args[0] == "-h" || args[0] == "--help" || args[0] == "help":
			fmt.Fprint(stdout, usage)
			return 0
		default:
			goto parsed
		}
	}
parsed:
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	c.gateway = strings.TrimRight(c.gateway, "/")
	cmd, rest := args[0], args[1:]
	var err error
	switch cmd {
	case "serve":
		return serve(rest, stderr)
	case "mcp":
		return mcpStdio(rest, c.gateway, os.Stdin, stdout, stderr)
	case "status":
		err = c.status()
	case "info":
		err = c.info()
	case "vol", "volume":
		err = c.volume(rest)
	case "mute":
		err = c.mute(rest)
	case "source", "src":
		err = c.source(rest)
	case "profile", "profiles":
		err = c.profile(rest)
	case "trim":
		err = c.trim(rest)
	case "delay":
		err = c.delay(rest)
	case "peq":
		err = c.peq(rest)
	case "stream":
		err = c.stream(rest)
	case "streamer":
		err = c.streamer(rest)
	case "watch":
		err = c.watch()
	case "diag":
		err = c.diag(rest)
	case "setup":
		err = c.setup(rest)
	case "undo":
		err = c.undo(rest)
	case "restore-point":
		err = c.restorePoint(rest)
	case "measure":
		err = c.measure(rest)
	case "correct":
		err = c.correct(rest)
	case "roomeq":
		err = c.roomEQ(rest)
	case "validate":
		err = c.validateCmd(rest)
	case "import":
		err = c.importCmd(rest)
	case "meters":
		err = c.meters(rest)
	case "sweep":
		err = c.sweepCmd(rest)
	case "mic":
		err = c.mic(rest)
	case "play":
		err = c.play(rest)
	case "music":
		err = c.music(rest)
	case "capture":
		err = c.captureCmd(rest)
	case "live":
		err = c.liveCmd(rest)
	case "compare":
		err = c.compare(rest)
	case "audition":
		err = c.audition(rest)
	case "fav", "favourite", "favorite":
		err = c.fav(rest)
	case "note", "notes":
		err = c.note(rest)
	default:
		err = errUsage
	}
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errUsage):
		if err != errUsage { // say what was wrong before the full usage
			fmt.Fprintln(stderr, "odx:", strings.TrimPrefix(err.Error(), "usage: "))
			fmt.Fprintln(stderr)
		}
		fmt.Fprint(stderr, usage)
		return 2
	default:
		fmt.Fprintln(stderr, "odx:", err)
		return 1
	}
}

// request sends a JSON request to the gateway and decodes the reply into out (if non-nil).
func (c *cli) request(method, path string, body, out any) error {
	if body == nil && method != http.MethodGet {
		body = struct{}{} // the gateway only accepts JSON writes
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.gateway+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("gateway unreachable at %s (is `odx serve` running?): %w", c.gateway, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return apierr.Parse(resp.StatusCode, b)
	}
	if out != nil {
		if raw, ok := out.(*json.RawMessage); ok {
			*raw = b
			return nil
		}
		return json.Unmarshal(b, out)
	}
	return nil
}

func (c *cli) state() (*gateway.Snapshot, json.RawMessage, error) {
	var raw json.RawMessage
	if err := c.request("GET", "/api/state", nil, &raw); err != nil {
		return nil, nil, err
	}
	var s gateway.Snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, nil, err
	}
	return &s, raw, nil
}

func (c *cli) printRaw(raw json.RawMessage) {
	var buf bytes.Buffer
	if json.Indent(&buf, raw, "", "  ") != nil {
		buf.Reset()
		buf.Write(raw)
	}
	fmt.Fprintln(c.out, strings.TrimSpace(buf.String()))
}

func (c *cli) status() error {
	s, raw, err := c.state()
	if err != nil {
		return err
	}
	if c.json {
		c.printRaw(raw)
		return nil
	}
	conn := "connected"
	if !s.Connected {
		conn = "DISCONNECTED: " + s.Error
	}
	mute := ""
	if s.Muted {
		mute = "  [MUTED]"
	}
	profile := s.Profile
	if s.Bypassed {
		profile += " (bypassed)"
	}
	volume := fmt.Sprintf("%.1f dB%s", s.VolumeDB, mute)
	if !s.Connected && s.Source == "" {
		volume, profile = "–", "–" // the gateway has not read the unit yet; 0 dB would be a lie
	}
	fmt.Fprintf(c.out, "volume   %s\nsource   %s\nprofile  %s\nunit     %s\n", volume, shownSource(s.Source, s.SourceLabels), profile, conn)
	if s.Writes != nil { // a gateway from before write classes does not say
		allowed := writes.Only(s.Writes...)
		shown := allowed.String()
		if allowed == 0 {
			shown += " (read-only)"
		}
		fmt.Fprintf(c.out, "writes   %s\n", shown)
	}
	return nil
}

func (c *cli) info() error {
	var raw json.RawMessage
	if err := c.request("GET", "/api/status", nil, &raw); err != nil {
		return err
	}
	if c.json {
		c.printRaw(raw)
		return nil
	}
	var s struct {
		Model, OSRevision, FWRevision, IP, DACFilter, CloudEnv string
		SampleRateKHz                                          int
		FanRPM                                                 float64
		DiskUsedPct                                            int
		DigitalBoard, AnalogueBoard                            map[string]float64
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "model    %s  (OS %s, FW %s)\nip       %s\noutput   %d kHz, DAC filter %s\nfan      %.0f rpm\ndisk     %d%% used\n",
		s.Model, s.OSRevision, s.FWRevision, s.IP, s.SampleRateKHz, s.DACFilter, s.FanRPM, s.DiskUsedPct)
	for _, b := range []struct {
		name string
		v    map[string]float64
	}{{"digital", s.DigitalBoard}, {"analogue", s.AnalogueBoard}} {
		var parts []string
		for _, k := range sortedKeys(b.v) {
			parts = append(parts, fmt.Sprintf("%s=%g", k, b.v[k]))
		}
		fmt.Fprintf(c.out, "%-8s %s\n", b.name, strings.Join(parts, " "))
	}
	return nil
}

func parseDB(s string) (float64, error) {
	s = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(s), "dB"), "db")
	return strconv.ParseFloat(s, 64)
}

func (c *cli) volume(args []string) error {
	if len(args) == 0 {
		s, _, err := c.state()
		if err != nil {
			return err
		}
		fmt.Fprintf(c.out, "%.1f dB\n", s.VolumeDB)
		return nil
	}
	var body map[string]float64
	switch a := args[0]; {
	case a == "up" || a == "down":
		step := 1.0
		if len(args) > 1 {
			v, err := parseDB(args[1])
			if err != nil || v <= 0 {
				return fmt.Errorf("%w: step must be a positive number", errUsage)
			}
			step = v
		}
		if a == "down" {
			step = -step
		}
		body = map[string]float64{"delta": step}
	case strings.HasPrefix(a, "+"):
		v, err := parseDB(a[1:])
		if err != nil {
			return errUsage
		}
		body = map[string]float64{"delta": v}
	default:
		v, err := parseDB(a)
		if err != nil {
			return errUsage
		}
		body = map[string]float64{"db": v}
	}
	var res struct {
		VolumeDB float64 `json:"volumeDb"`
	}
	if err := c.request("POST", "/api/volume", body, &res); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "%.1f dB\n", res.VolumeDB)
	return nil
}

func (c *cli) mute(args []string) error {
	var body any = map[string]bool{"toggle": true}
	if len(args) > 0 {
		switch args[0] {
		case "on":
			body = map[string]bool{"muted": true}
		case "off":
			body = map[string]bool{"muted": false}
		case "toggle":
		default:
			return errUsage
		}
	}
	var res struct{ Muted bool }
	if err := c.request("POST", "/api/mute", body, &res); err != nil {
		return err
	}
	fmt.Fprintln(c.out, map[bool]string{true: "muted", false: "unmuted"}[res.Muted])
	return nil
}

// source lists the inputs with their names, selects one (by canonical name, alias or name, case-insensitively), or
// renames one locally: source rename SOURCE NAME | SOURCE --reset.
func (c *cli) source(args []string) error {
	if len(args) == 0 {
		s, _, err := c.state()
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
		for _, src := range s.Sources {
			mark := " "
			if src == s.Source {
				mark = "*"
			}
			name := ""
			if l, ok := s.SourceLabels[src]; ok {
				name = l.Label
				if l.Origin != unit.LabelDefault {
					name += " (" + l.Origin + ")"
				}
			}
			fmt.Fprintf(tw, "%s %s\t%s\n", mark, src, name)
		}
		return tw.Flush()
	}
	if args[0] == "rename" {
		return c.sourceRename(args[1:])
	}
	var res struct {
		Source unit.Source
		Label  string
	}
	if err := c.request("POST", "/api/source", map[string]string{"source": strings.Join(args, " ")}, &res); err != nil {
		return err
	}
	switch {
	case res.Source == "":
		fmt.Fprintln(c.out, "source:", strings.Join(args, " "))
	case res.Label == "" || strings.EqualFold(res.Label, string(res.Source)):
		fmt.Fprintln(c.out, "source:", res.Source)
	default:
		fmt.Fprintf(c.out, "source: %s (%s)\n", res.Label, res.Source)
	}
	return nil
}

func (c *cli) profile(args []string) error {
	if len(args) == 0 || args[0] == "ls" || args[0] == "list" {
		s, _, err := c.state()
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
		for _, p := range s.Profiles {
			mark, notes := " ", []string{}
			if p.Name == s.Profile {
				mark = "*"
				if s.Bypassed {
					notes = append(notes, "bypassed")
				}
			}
			if p.HasBypass {
				notes = append(notes, "has bypass")
			}
			if p.BuiltIn {
				notes = append(notes, "built-in")
			}
			fmt.Fprintf(tw, "%s %s\t%s\n", mark, p.Name, strings.Join(notes, ", "))
		}
		return tw.Flush()
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "use":
		bypass := false
		var name []string
		for _, a := range rest {
			if a == "--bypass" {
				bypass = true
			} else {
				name = append(name, a)
			}
		}
		if len(name) == 0 {
			return errUsage
		}
		return c.request("POST", "/api/profile", map[string]any{"name": strings.Join(name, " "), "bypass": bypass}, nil)
	case "rename":
		if len(rest) != 2 {
			return fmt.Errorf("%w: profile rename OLD NEW (quote names with spaces)", errUsage)
		}
		return c.request("POST", "/api/profile/rename", map[string]string{"from": rest[0], "to": rest[1]}, nil)
	case "dup", "duplicate":
		if len(rest) == 0 {
			return errUsage
		}
		return c.request("POST", "/api/profile/duplicate", map[string]string{"name": strings.Join(rest, " ")}, nil)
	case "export":
		return c.profileExport(rest)
	case "measurements":
		return c.profileMeasurements(rest)
	case "import":
		return c.profileImport(rest)
	case "rm", "delete":
		if len(rest) == 0 {
			return errUsage
		}
		return c.request("POST", "/api/profile/delete", map[string]string{"name": strings.Join(rest, " ")}, nil)
	}
	return errUsage
}

// profileExport saves a profile as an importable document: profile export NAME [FILE|-].
func (c *cli) profileExport(args []string) error {
	if len(args) == 0 || len(args) > 2 {
		return fmt.Errorf("%w: profile export NAME [FILE|-] (quote names with spaces)", errUsage)
	}
	name := args[0]
	path := name + ".deqx-profile.json"
	if len(args) == 2 {
		path = args[1]
	}
	var raw json.RawMessage
	if err := c.request("GET", "/api/profile/export?name="+url.QueryEscape(name), nil, &raw); err != nil {
		return err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, raw, "", "  "); err != nil {
		return err
	}
	pretty.WriteByte('\n')
	if path == "-" {
		_, err := c.out.Write(pretty.Bytes())
		return err
	}
	if err := os.WriteFile(path, pretty.Bytes(), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "exported %q to %s\n", name, path)
	return nil
}

// profileMeasurements saves a profile's stored measurements: profile measurements NAME [FILE|-].
func (c *cli) profileMeasurements(args []string) error {
	if len(args) == 0 || len(args) > 2 {
		return fmt.Errorf("%w: profile measurements NAME [FILE|-]", errUsage)
	}
	var raw json.RawMessage
	if err := c.request("GET", "/api/profile/measurements?name="+url.QueryEscape(args[0]), nil, &raw); err != nil {
		return err
	}
	var m struct{ Measured, Verification json.RawMessage }
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	if (len(m.Measured) == 0 || string(m.Measured) == "null") && (len(m.Verification) == 0 || string(m.Verification) == "null") {
		fmt.Fprintf(c.out, "%q has no measurements on the unit (it was not calibrated with DEQX's setup app)\n", args[0])
		return nil
	}
	path := args[0] + ".measurements.json"
	if len(args) == 2 {
		path = args[1]
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, raw, "", "  "); err != nil {
		return err
	}
	pretty.WriteByte('\n')
	if path == "-" {
		_, err := c.out.Write(pretty.Bytes())
		return err
	}
	if err := os.WriteFile(path, pretty.Bytes(), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "saved measurements of %q to %s\n", args[0], path)
	return nil
}

// oldTweeterFlag is the answer to --allow-full-range-high, which used to switch the tweeter rule off as the price
// of reaching outputs 6 and 7.
const oldTweeterFlag = "--allow-full-range-high is gone: a filter on outputs 6 and 7 is taken when it passes the tweeter high-pass rule, with no flag (--tweeter-protect-hz HZ raises the rule's 500 Hz edge); if 6 and 7 drive full-range speakers rather than tweeters, say so with --full-range-on-high-outputs"

// profileImport uploads a .deqx-profile.json: profile import FILE [--name NAME] [--tweeter-protect-hz HZ |
// --full-range-on-high-outputs]. The gateway refuses filters that fail its safety checks and says why.
func (c *cli) profileImport(args []string) error {
	const usage = "profile import FILE [--name NAME] [--tweeter-protect-hz HZ | --full-range-on-high-outputs]"
	var file, name string
	body := map[string]any{}
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--name" && i+1 < len(args):
			name = args[i+1]
			i++
		case a == "--tweeter-protect-hz" && i+1 < len(args):
			hz, err := strconv.ParseFloat(args[i+1], 64)
			if err != nil {
				return fmt.Errorf("%w: --tweeter-protect-hz wants a frequency in Hz", errUsage)
			}
			body["tweeterProtectHz"] = hz
			i++
		case a == "--full-range-on-high-outputs":
			body["fullRangeOnHighOutputs"] = true
		case a == "--allow-full-range-high":
			return fmt.Errorf("%w: %s", errUsage, oldTweeterFlag)
		case file == "" && !strings.HasPrefix(a, "--"):
			file = a
		default:
			return fmt.Errorf("%w: %s", errUsage, usage)
		}
	}
	if file == "" {
		return fmt.Errorf("%w: %s", errUsage, usage)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		return fmt.Errorf("%s is not a profile document: %w", file, err)
	}
	body["profile"] = doc
	if name != "" {
		body["name"] = name
	}
	if err := c.request("POST", "/api/profile/import", body, nil); err != nil {
		return err
	}
	if name == "" {
		name, _ = doc["profileName"].(string)
	}
	fmt.Fprintf(c.out, "imported %q (select it with: odx profile use %q)\n", name, name)
	return nil
}

var trimLabels = [8]string{"sub L", "sub R", "bass L", "bass R", "mid L", "mid R", "high L", "high R"}

func (c *cli) trim(args []string) error {
	if len(args) == 0 {
		s, _, err := c.state()
		if err != nil {
			return err
		}
		for i, t := range s.Trims {
			flags := []string{}
			if t.Muted {
				flags = append(flags, "muted")
			}
			if t.Inverted {
				flags = append(flags, "inverted")
			}
			fmt.Fprintf(c.out, "%d  %-7s %+5.1f dB  %s\n", i, trimLabels[i], t.DB, strings.Join(flags, " "))
		}
		return nil
	}
	if len(args) != 2 {
		return errUsage
	}
	ch, err := strconv.Atoi(args[0])
	if err != nil {
		return errUsage
	}
	body := map[string]any{"channel": ch}
	switch args[1] {
	case "mute":
		body["muted"] = true
	case "unmute":
		body["muted"] = false
	case "invert":
		body["inverted"] = true
	case "normal":
		body["inverted"] = false
	default:
		db, err := parseDB(args[1])
		if err != nil {
			return errUsage
		}
		body["db"] = db
	}
	return c.request("POST", "/api/trim", body, nil)
}

func (c *cli) delay(args []string) error {
	if len(args) == 0 {
		s, _, err := c.state()
		if err != nil {
			return err
		}
		for i, d := range s.Delays {
			fmt.Fprintf(c.out, "%d  %-7s %6d samples  %7.3f ms  %6.1f mm\n", i, trimLabels[i], d, float64(d)*1000/48000, float64(d)*343*1000/48000)
		}
		return nil
	}
	if len(args) != 2 {
		return errUsage
	}
	ch, err1 := strconv.Atoi(args[0])
	n, err2 := strconv.Atoi(args[1])
	if err1 != nil || err2 != nil {
		return errUsage
	}
	return c.request("POST", "/api/delay", map[string]int{"channel": ch, "samples": n}, nil)
}

func (c *cli) peq(args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "import":
			return c.peqImport(args[1:])
		case "sets":
			if len(args) != 1 {
				return errUsage
			}
			return c.peqSets()
		case "save", "use", "forget":
			name := strings.TrimSpace(strings.Join(args[1:], " "))
			if name == "" {
				return fmt.Errorf("%w: peq %s NAME", errUsage, args[0])
			}
			path := "/api/peq/sets/" + url.PathEscape(name)
			switch args[0] {
			case "save":
				return c.request("PUT", path, nil, nil) // no bands: the gateway saves the unit's current ones
			case "use":
				return c.request("POST", path+"/apply", nil, nil)
			default:
				return c.request("DELETE", path, nil, nil)
			}
		case "off", "on":
			if len(args) != 1 {
				return errUsage
			}
			return c.request("POST", "/api/peq/"+args[0], nil, nil)
		case "rename":
			if len(args) != 3 {
				return fmt.Errorf("%w: peq rename OLD NEW (quote names with spaces)", errUsage)
			}
			return c.request("POST", "/api/peq/sets/"+url.PathEscape(args[1])+"/rename", map[string]string{"to": args[2]}, nil)
		}
	}
	s, _, err := c.state()
	if err != nil {
		return err
	}
	if len(args) == 0 || args[0] == "ls" {
		if len(s.PEQ) == 0 {
			fmt.Fprintln(c.out, "no PEQ bands")
		}
		for i, b := range s.PEQ {
			ch := b.Channel
			if ch == "" {
				ch = "L+R"
			}
			fmt.Fprintf(c.out, "%d  %8.1f Hz  %+5.1f dB  Q %.2f  %s\n", i+1, b.Fc, b.DB, b.Q, ch)
		}
		return nil
	}
	bands := append([]unit.Band{}, s.PEQ...)
	switch args[0] {
	case "add":
		if len(args) < 4 || len(args) > 5 {
			return errUsage
		}
		var v [3]float64
		for i := range v {
			if v[i], err = parseDB(args[1+i]); err != nil {
				return errUsage
			}
		}
		b := unit.Band{Fc: v[0], DB: v[1], Q: v[2]}
		if len(args) == 5 {
			b.Channel = strings.ToUpper(args[4])
		}
		bands = append(bands, b)
	case "rm":
		if len(args) != 2 {
			return errUsage
		}
		n, err := strconv.Atoi(args[1])
		if err != nil || n < 1 || n > len(bands) {
			return fmt.Errorf("%w: peq rm takes a band number from `odx peq`", errUsage)
		}
		bands = append(bands[:n-1], bands[n:]...)
	case "clear":
		bands = []unit.Band{}
	default:
		return errUsage
	}
	return c.request("PUT", "/api/peq", map[string]any{"bands": bands}, nil)
}

// peqSets lists the saved EQ sets, marking the one whose bands are on the unit now.
func (c *cli) peqSets() error {
	var raw json.RawMessage
	if err := c.request("GET", "/api/peq/sets", nil, &raw); err != nil {
		return err
	}
	if c.json {
		c.printRaw(raw)
		return nil
	}
	var res struct {
		Sets []struct {
			Name  string
			Bands []unit.Band
		}
		Off bool
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return err
	}
	s, _, err := c.state()
	if err != nil {
		return err
	}
	if res.Off {
		fmt.Fprintln(c.out, "EQ is off (odx peq on restores it)")
	}
	if len(res.Sets) == 0 {
		fmt.Fprintln(c.out, "no EQ sets (odx peq save NAME saves the current bands)")
	}
	for _, set := range res.Sets {
		mark := " "
		if !res.Off && sameBands(set.Bands, s.PEQ) {
			mark = "*"
		}
		fmt.Fprintf(c.out, "%s %s  (%d bands)\n", mark, set.Name, len(set.Bands))
	}
	return nil
}

// sameBands compares two band lists regardless of order, to the precision the unit keeps.
func sameBands(a, b []unit.Band) bool {
	key := func(bs []unit.Band) string {
		ks := make([]string, len(bs))
		for i, x := range bs {
			ks[i] = fmt.Sprintf("%s|%.1f|%.2f|%.3f", x.Channel, x.Fc, x.DB, x.Q)
		}
		slices.Sort(ks)
		return strings.Join(ks, ";")
	}
	return len(a) == len(b) && key(a) == key(b)
}

// peqImport loads a REW "Export filter settings as text" file: odx peq import FILE [L|R] [--append].
func (c *cli) peqImport(args []string) error {
	var file, channel string
	appendBands := false
	for _, a := range args {
		switch {
		case a == "--append":
			appendBands = true
		case a == "L" || a == "R" || a == "l" || a == "r":
			channel = strings.ToUpper(a)
		case file == "":
			file = a
		default:
			return errUsage
		}
	}
	if file == "" {
		return fmt.Errorf("%w: peq import FILE [L|R] [--append]", errUsage)
	}
	text, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var res struct{ Imported int }
	if err := c.request("POST", "/api/peq/import", map[string]any{"text": string(text), "channel": channel, "append": appendBands}, &res); err != nil {
		return err
	}
	where := "both channels"
	if channel != "" {
		where = "channel " + channel
	}
	fmt.Fprintf(c.out, "imported %d band(s) on %s\n", res.Imported, where)
	return nil
}

func (c *cli) stream(args []string) error {
	if len(args) == 0 {
		var raw json.RawMessage
		if err := c.request("GET", "/api/stream", nil, &raw); err != nil {
			return err
		}
		if c.json {
			c.printRaw(raw)
			return nil
		}
		var np struct{ Status, Title, Artist, Album string }
		if err := json.Unmarshal(raw, &np); err != nil {
			return err
		}
		switch {
		case np.Title == "" && np.Artist == "":
			fmt.Fprintln(c.out, "nothing playing")
		case np.Artist == "":
			fmt.Fprintf(c.out, "%s: %s\n", np.Status, np.Title)
		default:
			fmt.Fprintf(c.out, "%s: %s — %s\n", np.Status, np.Artist, np.Title)
		}
		return nil
	}
	return c.request("POST", "/api/stream/"+args[0], nil, nil)
}

func (c *cli) watch() error {
	resp, err := (&http.Client{}).Get(c.gateway + "/api/events")
	if err != nil {
		return fmt.Errorf("gateway unreachable at %s: %w", c.gateway, err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	var prev *gateway.Snapshot
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		if c.json {
			fmt.Fprintln(c.out, data)
			continue
		}
		var s gateway.Snapshot
		if json.Unmarshal([]byte(data), &s) != nil {
			continue
		}
		for _, line := range diff(prev, &s) {
			fmt.Fprintf(c.out, "%s  %s\n", time.Now().Format("15:04:05"), line)
		}
		prev = &s
	}
	return sc.Err()
}

func (c *cli) setup(args []string) error {
	if len(args) != 1 || (args[0] != "on" && args[0] != "off") {
		return fmt.Errorf("%w: setup on|off", errUsage)
	}
	on := args[0] == "on"
	var reply struct {
		SetupURL string `json:"setupUrl"` // DEQX's setup app on the unit the gateway is configured for
	}
	if err := c.request("POST", "/api/setup", map[string]bool{"on": on}, &reply); err != nil {
		return err
	}
	if on {
		if reply.SetupURL != "" {
			fmt.Fprintf(c.out, "entering setup mode; DEQX's setup app is at %s (open it in Chrome)\n", reply.SetupURL)
		} else {
			fmt.Fprintln(c.out, "entering setup mode")
		}
	} else {
		fmt.Fprintln(c.out, "leaving setup mode")
	}
	return nil
}

// undo puts back what the gateway snapshotted before the last EQ or profile write.
func (c *cli) undo(args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("%w: undo takes no arguments", errUsage)
	}
	var s struct {
		Profile  string `json:"profile"`
		Bypassed bool   `json:"bypassed"`
		PEQ      []any  `json:"peq"`
		PEQOff   bool   `json:"peqOff"`
	}
	if err := c.request("POST", "/api/undo", struct{}{}, &s); err != nil {
		return err
	}
	bypass := ""
	if s.Bypassed {
		bypass = " (bypassed)"
	}
	eq := fmt.Sprintf("%d EQ band(s)", len(s.PEQ))
	if s.PEQOff {
		eq = "its EQ off" // the bands are stashed, the unit's EQ is empty
	}
	fmt.Fprintf(c.out, "undone: %s%s with %s\n", s.Profile, bypass, eq)
	return nil
}

// restorePoint shows, puts back or releases the gateway's restore point: what a measurement run found on the unit
// before its first write.
func (c *cli) restorePoint(args []string) error {
	verb := "show"
	if len(args) > 0 {
		verb = args[0]
	}
	if len(args) > 1 {
		return fmt.Errorf("%w: restore-point %s takes no arguments", errUsage, verb)
	}
	switch verb {
	case "show":
		var p *struct {
			ID        string    `json:"id"`
			At        time.Time `json:"at"`
			Reason    string    `json:"reason"`
			Run       string    `json:"run"`
			Profile   string    `json:"profile"`
			Bypassed  bool      `json:"bypassed"`
			EQOff     bool      `json:"eqOff"`
			Bands     []any     `json:"bands"`
			EQSet     string    `json:"eqSet"`
			Matches   bool      `json:"matches"`
			Live      bool      `json:"live"`
			Disturbed bool      `json:"disturbed"`
			Others    []struct {
				Profile  string `json:"profile"`
				Bypassed bool   `json:"bypassed"`
			} `json:"others"`
		}
		if err := c.request("GET", "/api/restore-point", nil, &p); err != nil {
			return err
		}
		if p == nil {
			fmt.Fprintln(c.out, "no restore point is pending")
			return nil
		}
		variant := func(name string, bypassed bool) string {
			if bypassed {
				return name + " (bypassed)"
			}
			return name
		}
		eq := fmt.Sprintf("%d EQ band(s)", len(p.Bands))
		if p.EQSet != "" {
			eq = fmt.Sprintf("the EQ set %q", p.EQSet)
		}
		if p.EQOff {
			eq = "its EQ off"
		}
		run := p.Reason
		if p.Run != "" {
			run = p.Run
		}
		fmt.Fprintf(c.out, "restore point %s, taken %s by %s\n", p.ID, p.At.Local().Format("2006-01-02 15:04:05"), run)
		fmt.Fprintf(c.out, "  the unit had: %s with %s\n", variant(p.Profile, p.Bypassed), eq)
		for _, o := range p.Others {
			fmt.Fprintf(c.out, "  the run also changed the EQ of %s\n", variant(o.Profile, o.Bypassed))
		}
		switch {
		case p.Matches:
			fmt.Fprintln(c.out, "  the unit holds all of it: nothing to put back")
		case p.Disturbed:
			fmt.Fprintln(c.out, "  not back: someone else changed the unit while the run was at work, so the gateway puts nothing back by itself; odx restore-point restore puts it back, release keeps what plays")
		case p.Live:
			fmt.Fprintln(c.out, "  not back: its run is still at work")
		default:
			fmt.Fprintln(c.out, "  not back, and its run is not heard from: odx restore-point restore puts it back, release keeps what plays")
		}
		return nil
	case "restore":
		var res struct {
			Restored bool `json:"restored"`
			Pending  bool `json:"pending"`
			Steps    []struct {
				What  string `json:"what"`
				OK    bool   `json:"ok"`
				Error string `json:"error"`
			} `json:"steps"`
		}
		if err := c.request("POST", "/api/restore-point/restore", struct{}{}, &res); err != nil {
			return err
		}
		if !res.Restored && !res.Pending {
			fmt.Fprintln(c.out, "no restore point is pending")
			return nil
		}
		var failed []string
		for _, st := range res.Steps {
			if st.OK {
				fmt.Fprintf(c.out, "  ok      %s\n", st.What)
				continue
			}
			fmt.Fprintf(c.out, "  FAILED  %s: %s\n", st.What, st.Error)
			failed = append(failed, st.What+": "+st.Error)
		}
		if !res.Restored {
			return fmt.Errorf("not all of it could be put back (%s); the restore point is still pending", strings.Join(failed, "; "))
		}
		if len(res.Steps) == 0 {
			fmt.Fprintln(c.out, "put back: the unit already held all of it")
		} else {
			fmt.Fprintln(c.out, "put back")
		}
		return nil
	case "release":
		var res struct {
			Released bool `json:"released"`
		}
		if err := c.request("POST", "/api/restore-point/release", struct{}{}, &res); err != nil {
			return err
		}
		if !res.Released {
			fmt.Fprintln(c.out, "no restore point is pending")
			return nil
		}
		fmt.Fprintln(c.out, "released: the unit keeps what plays")
		return nil
	}
	return fmt.Errorf("%w: restore-point show, restore or release", errUsage)
}

func (c *cli) diag(args []string) error {
	if len(args) == 0 {
		var list []struct{ ID, Label string }
		if err := c.request("GET", "/api/diag", nil, &list); err != nil {
			return err
		}
		tw := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
		for _, e := range list {
			fmt.Fprintf(tw, "%s\t%s\n", e.ID, e.Label)
		}
		return tw.Flush()
	}
	var raw json.RawMessage
	if err := c.request("GET", "/api/diag/"+url.PathEscape(args[0]), nil, &raw); err != nil {
		return err
	}
	_, err := c.out.Write(raw)
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		fmt.Fprintln(c.out)
	}
	return err
}

var (
	inputLabels = []string{"in L", "in R"}
	meterFloor  = -80.0
)

// metersOnceTimeout bounds how long `meters --once` waits for a frame (the unit may be unreachable).
var metersOnceTimeout = 15 * time.Second

// meters prints live levels from /api/levels; --once prints the first frame and exits.
func (c *cli) meters(args []string) error {
	once := len(args) > 0 && args[0] == "--once"
	ctx := context.Background()
	if once {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, metersOnceTimeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.gateway+"/api/levels", nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return fmt.Errorf("gateway unreachable at %s: %w", c.gateway, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return apierr.Read(resp)
	}
	sc := bufio.NewScanner(resp.Body)
	drawn := 0
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		var l struct{ In, Out []float64 }
		if json.Unmarshal([]byte(data), &l) != nil {
			continue
		}
		if drawn > 0 {
			fmt.Fprintf(c.out, "\x1b[%dA", drawn) // redraw in place
		}
		drawn = 0
		row := func(label string, db float64) {
			fill := int((math.Max(db, meterFloor) - meterFloor) / -meterFloor * 40)
			fmt.Fprintf(c.out, "%-7s %6.1f dB  %s%s\x1b[K\n", label, db, strings.Repeat("█", fill), strings.Repeat("·", 40-fill))
			drawn++
		}
		for i, v := range l.In {
			label := fmt.Sprintf("in %d", i)
			if i < len(inputLabels) {
				label = inputLabels[i]
			}
			row(label, v)
		}
		for i, v := range l.Out {
			label := fmt.Sprintf("out %d", i)
			if i < len(trimLabels) {
				label = trimLabels[i]
			}
			row(label, v)
		}
		if once {
			return nil
		}
	}
	if once && ctx.Err() != nil {
		return fmt.Errorf("no level frames within %s (is the unit reachable? see `odx status`)", metersOnceTimeout)
	}
	return sc.Err()
}

// diff describes what changed between two snapshots, in words.
func diff(a, b *gateway.Snapshot) []string {
	if a == nil {
		return []string{fmt.Sprintf("volume %.1f dB, muted %v, source %s, profile %s", b.VolumeDB, b.Muted, b.Source, b.Profile)}
	}
	var out []string
	if a.Connected != b.Connected {
		out = append(out, map[bool]string{true: "connected", false: "disconnected: " + b.Error}[b.Connected])
	}
	if a.VolumeDB != b.VolumeDB {
		out = append(out, fmt.Sprintf("volume %.1f dB", b.VolumeDB))
	}
	if a.Muted != b.Muted {
		out = append(out, map[bool]string{true: "muted", false: "unmuted"}[b.Muted])
	}
	if a.Source != b.Source {
		out = append(out, "source "+string(b.Source))
	}
	if a.Profile != b.Profile || a.Bypassed != b.Bypassed {
		out = append(out, fmt.Sprintf("profile %s (bypassed %v)", b.Profile, b.Bypassed))
	}
	if a.Trims != b.Trims {
		out = append(out, "trims changed")
	}
	if a.Delays != b.Delays {
		out = append(out, fmt.Sprintf("delays %v", b.Delays))
	}
	return out
}

func serve(args []string, stderr io.Writer) int {
	fl := flag.NewFlagSet("serve", flag.ContinueOnError)
	fl.SetOutput(stderr)
	fl.Usage = func() {
		fmt.Fprintln(stderr, "usage: odx serve [flags]")
		fl.PrintDefaults()
	}
	// Names, not IPs: the units' DHCP addresses change across power cycles; the gateway resolves them on each dial.
	unitIP := fl.String("unit", envOr("ODX_UNIT", factoryUnitHost), "the unit's control box, host name or address (env ODX_UNIT); the default is DEQX's factory name for it")
	streamer := fl.String("streamer", envOr("ODX_STREAMER", factoryStreamerHost), "the unit's Volumio streamer, host name or address (env ODX_STREAMER); the default is DEQX's factory name for it; empty disables")
	listen := fl.String("listen", envOr("ODX_LISTEN", ":7341"), "HTTP listen address")
	maxVol := fl.Float64("max-volume", defaultMaxVolumeDB, "highest Master volume in dB the gateway will set; the default is low on purpose: raise it to what is loud but safe on your system")
	rpcURL := fl.String("rpc-url", "", "override ws://UNIT:9001")
	statusURL := fl.String("status-url", "", "override ws://UNIT:4320")
	levelsURL := fl.String("levels-url", "", "override ws://UNIT:9002")
	diagURL := fl.String("diag-url", "", "override http://UNIT:4321 (diagnostic logs)")
	volumioURL := fl.String("volumio-url", "", "override http://STREAMER:3000")
	measureURL := fl.String("measure-url", "", "override wss://UNIT:9000 (the setup-mode measurement engine)")
	maxSweep := fl.Float64("max-sweep", -20, "highest Master volume in dB during a measurement sweep; never above --max-volume (left unset, it follows a lower one down)")
	dataDir := fl.String("data-dir", envOr("ODX_DATA", defaultDataDir()), "where measurements are stored")
	eqSets := fl.String("eq-sets", defaultEQSetsPath(), "JSON file holding the saved EQ sets and the EQ off state")
	tlsListen := fl.String("tls-listen", envOr("ODX_TLS_LISTEN", ":7342"), "HTTPS listen address (the microphone page needs a secure page off localhost); empty disables")
	tlsDir := fl.String("tls-dir", filepath.Join(filepath.Dir(defaultDataDir()), "tls"), "where the local CA and the HTTPS certificate are kept")
	calDir := fl.String("mic-cal", "", "where microphone calibration files are kept (default: mic-cal beside --data-dir)")
	groups := fl.String("groups", defaultGroupsPath(), "JSON file holding the measurement groups (mic positions averaged for room EQ)")
	prefsPath := fl.String("prefs", defaultPrefsPath(), "JSON file holding favourites, notes and local input names")
	compareStore := fl.String("compare-store", defaultCompareStorePath(), "file keeping the comparisons (the one in progress and the last ended ones) across restarts; empty keeps them in memory only")
	restorePoint := fl.String("restore-point", defaultRestorePointPath(), "JSON file holding the pending restore point (what a measurement run found on the unit, to put back); empty keeps it in memory only")
	auditionRecord := fl.String("audition-record", defaultAuditionPath(), "JSON file naming the profile a filter audition switched to its bypass, put back by the next start if the gateway stopped first; empty keeps it in memory only")
	liveDump := fl.String("live-dump", os.Getenv("ODX_LIVE_DUMP"), "directory where each live measurement of a network player's music leaves what it was given (the recording and the reference, raw float32, five minutes at most), for working out a bad run (env ODX_LIVE_DUMP); empty: nothing is kept")
	restoreIdleEnv, restoreIdleErr := envDuration("ODX_RESTORE_IDLE", os.Getenv)
	restoreIdle := fl.Duration("restore-idle", restoreIdleEnv, "how long a measurement run may stay silent before the gateway puts its restore point back by itself (env ODX_RESTORE_IDLE); 0: the default, 3m; negative: never, the point is only offered")
	compareKeyKind := fl.String("compare-key", defaultCompareKey(runtime.GOOS), `how --compare-store is protected: "keychain" (AES-256-GCM, its key in the login keychain; macOS only, and the only choice there) or "plain" (JSON, mode 0600; everywhere else, Linux included)`)
	writesArg := fl.String("writes", "none", "the classes of writes to the unit and its streamer the gateway makes: none (read-only), all, or a comma list of "+
		"level,stream,tone,profile,measure (docs/DESIGN.md, \"Write classes\"; env ODX_WRITES)")
	mcpArg := fl.String("mcp", "read", "MCP at /mcp: off, read (read-only tools) or full (also the write tools of the classes --writes allows)")
	musicDir := fl.String("music-dir", envOr("ODX_MUSIC", defaultMusicDir()), "the folder of music the streamer may play (live measurement); empty disables")
	ffmpegPath := fl.String("ffmpeg", envOr("ODX_FFMPEG", ""), "ffmpeg to decode music and record the microphone (default: the one on PATH, then /opt/homebrew/bin, /usr/local/bin)")
	captureDevice := fl.String("capture-device", envOr("ODX_CAPTURE_DEVICE", "umik"), "a piece of the microphone's input name, for automatic and live measurements")
	maxNoise := fl.Float64("max-noise", -25, "highest Master volume in dB for pink noise and tones through the streamer; never above --max-volume (left unset, it follows a lower one down)")
	playbackHold := fl.Bool("playback-hold", os.Getenv("ODX_PLAYBACK_HOLD") == "1", "hold the unit's volume while the streamer starts music the gateway plays with no level of its own (docs/STREAMER.md, Safety): off until proven on the unit")
	wirelessOut := fl.Bool("wireless-out", os.Getenv("ODX_WIRELESS_OUT") == "1", "allow the network player's wireless output, which starts the DEQX's own streamer (it changes the unit's volume as it starts: docs/STREAMER.md, Safety)")
	frontends := fl.String("frontends", envOr("ODX_FRONTENDS", "off"), "the network-player front ends to run: off, or some of slimproto,upnp,airplay,spotify (docs/STREAMER.md)")
	roonArg := fl.String("roon", envOr("ODX_ROON", "on"), "show Roon's now playing for sessions from Roon, as a read-only Roon extension: on (the Core on this machine), off, or the Core's host[:port] (docs/ROON.md)")
	playbackURL := fl.String("playback-url", envOr("ODX_PLAYBACK_URL", ""), "the URL the streamer reaches this gateway at (default http://<our address on the streamer's network>:<listen port>)")
	var extraHosts []string
	fl.Func("allowed-host", "a host name a browser may use to reach the gateway and still write (repeatable); IPs, localhost and this machine's mDNS name are always allowed", func(v string) error {
		extraHosts = append(extraHosts, v)
		return nil
	})
	if err := fl.Parse(args); err != nil {
		return 2
	}
	given := map[string]bool{}
	fl.Visit(func(f *flag.Flag) { given[f.Name] = true })
	limits := unit.Limits{MaxVolumeDB: *maxVol}
	if err := limits.Validate(); err != nil {
		fmt.Fprintln(stderr, "odx: --max-volume:", err)
		return 2
	}
	var ceilErr error
	if *maxSweep, *maxNoise, ceilErr = serveCeilings(*maxVol, *maxSweep, *maxNoise, given["max-sweep"], given["max-noise"]); ceilErr != nil {
		fmt.Fprintln(stderr, "odx:", ceilErr)
		return 2
	}
	if restoreIdleErr != nil {
		fmt.Fprintln(stderr, "odx:", restoreIdleErr)
		return 2
	}
	if *calDir == "" {
		*calDir = calDirFor(*dataDir)
	}
	cmpKey, err := compareKey(*compareKeyKind, runtime.GOOS)
	if err != nil {
		fmt.Fprintln(stderr, "odx: --compare-key:", err)
		return 2
	}
	for name, path := range map[string]string{"--eq-sets": *eqSets, "--groups": *groups, "--prefs": *prefsPath, "--mic-cal": *calDir, "--compare-store": *compareStore, "--restore-point": *restorePoint} {
		if path == "" {
			continue
		}
		// The measurements loader takes every .json file in its directory for a measurement (the calibration
		// directory may not even be that directory itself).
		if *dataDir != "" && insideDir(*dataDir, path) {
			fmt.Fprintf(stderr, "odx: %s %s must not be inside --data-dir %s\n", name, path, *dataDir)
			return 2
		}
	}
	if err := closeAppDir(runtime.GOOS, appDir()); err != nil {
		fmt.Fprintf(stderr, "odx: WARNING: %s could not be closed to other users (%v): what the gateway keeps there, the comparisons among it, is only as private as each file's own mode\n", appDir(), err)
	}
	fronts, err := parseFrontends(*frontends)
	if err != nil {
		fmt.Fprintln(stderr, "odx: --frontends:", err)
		return 2
	}
	roonCfg, err := parseRoon(*roonArg)
	if err != nil {
		fmt.Fprintln(stderr, "odx: --roon:", err)
		return 2
	}
	mcpMode, err := mcpserver.ParseMode(*mcpArg)
	if err != nil {
		fmt.Fprintln(stderr, "odx:", err)
		return 2
	}
	allowed, err := serveWrites(*writesArg, given["writes"], os.Getenv(writes.Env))
	if err != nil {
		fmt.Fprintln(stderr, "odx:", err)
		return 2
	}
	logger := slog.New(slog.NewTextHandler(stderr, nil))
	cfg := gateway.Config{
		RPCURL:     orDefault(*rpcURL, "ws://"+*unitIP+":9001"),
		StatusURL:  orDefault(*statusURL, "ws://"+*unitIP+":4320"),
		LevelsURL:  orDefault(*levelsURL, "ws://"+*unitIP+":9002"),
		DiagURL:    orDefault(*diagURL, "http://"+*unitIP+":4321"),
		VolumioURL: *volumioURL,
		HostName:   computerName(),
		Limits:     limits,
		SetupURL:   "https://" + *unitIP + ":5432/",
		MeasureURL: orDefault(*measureURL, "wss://"+*unitIP+":9000"),
		MaxSweepDB: *maxSweep,
		DataDir:    *dataDir,
		EQSetsPath: *eqSets,
		CalDir:     *calDir,
		GroupsPath: *groups,
		PrefsPath:  *prefsPath,
		// The comparisons hold the blind secret: sealed under a key in the keychain (unless --compare-key plain).
		CompareStorePath: *compareStore,
		RestorePointPath: *restorePoint,
		AuditionPath:     *auditionRecord,
		RestoreIdle:      *restoreIdle,
		LiveDumpDir:      *liveDump,
		CompareKey:       cmpKey,
		Logger:           logger,
		// The mDNS name is the one name a browser on the LAN is likely to use besides the IP.
		AllowedHosts: allowedHosts(extraHosts),
		Writes:       allowed,
	}
	if *rpcURL == "" { // with --rpc-url the unit is not where --unit says
		cfg.UnitHint = unitHint(*unitIP)
	}
	if allowed == 0 {
		logger.Info("read-only: the gateway makes no writes to the unit or its streamer; serve --writes allows them", "writes", allowed.String())
	} else {
		logger.Info("writes allowed", "writes", allowed.String())
	}
	if cfg.VolumioURL == "" && *streamer != "" {
		cfg.VolumioURL = "http://" + *streamer + ":3000"
	}
	ui, err := fs.Sub(web.Files, "static")
	if err != nil {
		fmt.Fprintln(stderr, "odx:", err)
		return 1
	}
	cfg.UI = ui
	if mcpMode != mcpserver.Off {
		policy := origin.New(cfg.AllowedHosts)
		cfg.MCP = func(api http.Handler) http.Handler {
			return mcpserver.Handler(api, mcpMode, policy, mcpserver.WithWrites(allowed))
		}
	}
	cfg.MaxNoiseDB = *maxNoise
	cfg.PlaybackBaseURL = *playbackURL
	if _, port, err := net.SplitHostPort(*listen); err == nil {
		if p, err := strconv.Atoi(port); err == nil {
			cfg.ListenPort = p
		}
	}
	ff, ffErr := media.FindFFmpeg(*ffmpegPath)
	if *musicDir != "" {
		cfg.Music = &media.Library{Root: *musicDir, FFmpeg: ff}
	}
	cfg.CaptureDevice = *captureDevice
	if ffErr != nil {
		cfg.CaptureProblem = ffErr.Error()
		cfg.Logger.Warn("no microphone capture or music decoding", "err", ffErr)
	} else {
		cfg.Capture = &capture.FFmpeg{Bin: ff}
	}
	// The gateway as a network player: the hub, its outputs and the API are always there; front ends run when named.
	cfg.PlaybackHold = *playbackHold
	cfg.Streamer = gateway.StreamerConfig{FFmpeg: ff, Frontends: fronts, DataDir: filepath.Join(filepath.Dir(*dataDir), "streamer"), WirelessOut: *wirelessOut, Roon: roonCfg}
	gw := gateway.New(cfg)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	registerFrontends(gw, gw.FrontendConfig(ctx))
	runDone := make(chan struct{})
	go func() { gw.Run(ctx); close(runDone) }()
	srv := &http.Server{
		Addr:              *listen,
		ReadHeaderTimeout: 10 * time.Second,
		// Request contexts derive from ctx, so open event streams end when shutdown starts.
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	shutdownDone := make(chan struct{})
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
		close(shutdownDone)
	}()
	handler := withTLSInfo(gw.Handler(), *tlsDir, *tlsListen)
	srv.Handler = handler
	var tlsSrv *http.Server
	if *tlsListen != "" {
		cert, err := tlscert.LoadOrCreate(*tlsDir, tlscert.LocalNames(extraHosts))
		if err != nil {
			cfg.Logger.Warn("HTTPS disabled: no certificate", "dir", *tlsDir, "err", err)
		} else {
			tlsSrv = &http.Server{
				Addr:              *tlsListen,
				Handler:           handler,
				ReadHeaderTimeout: 10 * time.Second,
				TLSConfig:         &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
				BaseContext:       func(net.Listener) context.Context { return ctx },
			}
			go func() {
				<-ctx.Done()
				sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				_ = tlsSrv.Shutdown(sctx)
			}()
			go func() {
				cfg.Logger.Info("odx gateway listening (https)", "addr", *tlsListen, "ca", filepath.Join(*tlsDir, tlscert.CAFile))
				if err := tlsSrv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
					cfg.Logger.Warn("HTTPS listener stopped", "err", err)
				}
			}()
		}
	}
	cfg.Logger.Info("odx gateway listening", "addr", *listen, "unit", cfg.RPCURL, "max_volume_db", *maxVol, "mcp", string(mcpMode))
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(stderr, "odx:", err)
		return 1
	}
	<-shutdownDone
	<-runDone
	return 0
}

// withTLSInfo serves the local CA (so a phone can trust the HTTPS certificate) and tells pages where the HTTPS
// listener is, in front of the gateway's own handler. Both are reads of public information.
func withTLSInfo(next http.Handler, dir, tlsListen string) http.Handler {
	mux := http.NewServeMux()
	ca := func(w http.ResponseWriter, r *http.Request) {
		if tlsListen == "" {
			http.NotFound(w, r)
			return
		}
		b, err := os.ReadFile(filepath.Join(dir, tlscert.CAFile))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-x509-ca-cert")
		w.Header().Set("Content-Disposition", `attachment; filename="odx-ca.pem"`)
		_, _ = w.Write(b)
	}
	mux.HandleFunc("GET /odx-ca.pem", ca)

	mux.HandleFunc("GET /api/tls", func(w http.ResponseWriter, r *http.Request) {
		port := ""
		if tlsListen != "" {
			if _, p, err := net.SplitHostPort(tlsListen); err == nil {
				port = p
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"enabled": port != "", "port": port, "ca": "/odx-ca.pem"})
	})
	mux.Handle("/", next)
	return mux
}

// allowedHosts is this machine's mDNS name (from its host name) plus the names given with --allowed-host.
func allowedHosts(extra []string) []string {
	var hosts []string
	if h, err := os.Hostname(); err == nil {
		if name := origin.MDNSName(h); name != "" {
			hosts = append(hosts, name)
		}
	}
	return origin.New(append(hosts, extra...)).Hosts()
}

// envDuration reads a duration from the environment ("90s", "5m"; a bare 0 too). Unset or empty is 0.
func envDuration(k string, getenv func(string) string) (time.Duration, error) {
	v := strings.TrimSpace(getenv(k))
	if v == "" || v == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not a duration (give 90s, 5m, or a negative one for never)", k, v)
	}
	return d, nil
}

// serveWrites is the classes of writes serve allows: --writes when given (flag; given empty, it is refused, never
// taken for "use the environment"), else ODX_WRITES (env), else none.
func serveWrites(flag string, given bool, env string) (writes.Set, error) {
	switch {
	case given:
		return writes.Parse(flag)
	case env != "":
		s, err := writes.Parse(env)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", writes.Env, err)
		}
		return s, nil
	}
	return 0, nil
}

// DEQX's factory host names for a PRE-8's two hosts, the defaults of serve --unit and --streamer. They are the
// vendor's, not one unit's: DEQX's own web UI on the unit is hard-coded to them (its pages connect to deqxy3.local
// and frame http://deqx-gen-4.local/; docs/API-MAP.md, sections 1 and 10). A unit that does not answer to them
// (no mDNS on the network, or a renamed host) is named with the flags.
const (
	factoryUnitHost     = "deqxy3.local"
	factoryStreamerHost = "deqx-gen-4.local"
)

// defaultMaxVolumeDB is serve --max-volume's default: low enough to be safe as a first start on a system nobody has
// described to the gateway. The owner raises it knowingly.
const defaultMaxVolumeDB = -30

// serveCeilings is the sweep and noise ceilings serve runs with, from --max-volume and the two flags. Neither is
// ever above the volume ceiling: one left at its default follows a lower volume ceiling down, one given above it is
// an error (NaN-safe: a NaN is refused too).
func serveCeilings(maxVol, sweep, noise float64, sweepGiven, noiseGiven bool) (float64, float64, error) {
	if !(sweep <= maxVol) {
		if sweepGiven {
			return 0, 0, fmt.Errorf("--max-sweep %.1f must not exceed --max-volume %.1f", sweep, maxVol)
		}
		sweep = maxVol
	}
	if !(noise <= maxVol) {
		if noiseGiven {
			return 0, 0, fmt.Errorf("--max-noise %.1f must not exceed --max-volume %.1f", noise, maxVol)
		}
		noise = maxVol
	}
	return sweep, noise, nil
}

// unitHint is what the gateway adds to its state's error while it cannot reach the unit at host: where it looks and
// the flag that names another place.
func unitHint(host string) string {
	if host == factoryUnitHost {
		return "the unit is looked for at " + host + ", DEQX's factory name for it; if yours answers elsewhere, pass serve --unit HOST (its name or address) or set ODX_UNIT"
	}
	return "the unit is looked for at " + host + " (serve --unit or ODX_UNIT)"
}

// envOr is $k, or def when that is empty.
func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func orDefault(v, def string) string {
	if v != "" {
		return v
	}
	return def
}

func sortedKeys(m map[string]float64) []string { return slices.Sorted(maps.Keys(m)) }

// measurement mirrors the gateway's view of a stored sweep.
type measurement struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Channel     int     `json:"channel"`
	LevelDB     float64 `json:"levelDb"`
	Filter      string  `json:"filter"`
	Origin      string  `json:"origin"`
	At          string  `json:"at"`
	FS          int     `json:"fs"`
	MicPeakDBFS float64 `json:"micPeakDbfs"`
	Method      string  `json:"method"`
	Analysis    struct {
		PeakMs       float64 `json:"peakMs"`
		Polarity     int     `json:"polarity"`
		ReflectionMs float64 `json:"reflectionMs"`
		GateMs       float64 `json:"gateMs"`
		NoiseDB      float64 `json:"noiseDb"`
	} `json:"analysis"`
	GateMs   float64 `json:"gateMs"`
	Response []struct {
		Hz float64 `json:"hz"`
		DB float64 `json:"db"`
	} `json:"response"`
	Recording *gateway.RecordingInfo `json:"recording,omitempty"`
	Context   *measureContext        `json:"context,omitempty"`
}

func channelLabel(ch int) string {
	switch ch {
	case -3:
		return "L+R (both together)"
	case -1:
		return "L (whole side)"
	case -2:
		return "R (whole side)"
	}
	return fmt.Sprintf("out %d", ch)
}

// measure drives the unit's own sweep engine through the gateway (setup mode must be on).
func (c *cli) measure(args []string) error {
	if len(args) == 0 {
		var st struct {
			Setup, Connected, Running bool
			Stage                     string
			MaxSweepDB                float64 `json:"maxSweepDb"`
			Measurements              []measurement
		}
		if err := c.request("GET", "/api/measure", nil, &st); err != nil {
			return err
		}
		if c.json {
			return json.NewEncoder(c.out).Encode(st)
		}
		mode := "off"
		if st.Setup {
			mode = "on"
		}
		fmt.Fprintf(c.out, "setup mode: %s   sweep ceiling %.0f dB", mode, st.MaxSweepDB)
		if st.Running {
			fmt.Fprintf(c.out, "   sweep running (%s)", st.Stage)
		}
		fmt.Fprintln(c.out)
		if len(st.Measurements) == 0 {
			fmt.Fprintln(c.out, "no measurements")
			return nil
		}
		tw := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tNAME\tOUTPUT\tLEVEL\tMIC PEAK\tREFLECTION\tPURPOSE\tTAG")
		for _, m := range st.Measurements {
			refl := "none found"
			if m.Analysis.ReflectionMs > 0 {
				refl = fmt.Sprintf("%.2f ms", m.Analysis.ReflectionMs)
			}
			level := fmt.Sprintf("%.1f dB", m.LevelDB)
			switch m.Origin {
			case "import":
				level = "file" // an imported impulse has no sweep level
			case "recording":
				level = "mic"
			}
			purpose, tag := "–", ""
			if m.Context != nil {
				purpose, tag = m.Context.Purpose, m.Context.Tag
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%.1f dBFS\t%s\t%s\t%s\n", m.ID, m.Name, channelLabel(m.Channel), level, m.MicPeakDBFS, refl, purpose, tag)
		}
		return tw.Flush()
	}
	switch args[0] {
	case "auto":
		return c.measureAuto(args[1:])
	case "sweep":
		return c.measureSweep(args[1:])
	case "show":
		return c.measureShow(args[1:])
	case "recording":
		return c.measureRecording(args[1:])
	case "ls", "find":
		return c.measureLs(args[1:])
	case "group", "groups":
		return c.measureGroup(args[1:])
	case "export":
		if len(args) != 3 {
			return fmt.Errorf("%w: measure export ID FILE.wav", errUsage)
		}
		var raw json.RawMessage
		if err := c.request("GET", "/api/measure/"+url.PathEscape(args[1])+"/wav", nil, &raw); err != nil {
			return err
		}
		if err := os.WriteFile(args[2], raw, 0o644); err != nil {
			return err
		}
		fmt.Fprintf(c.out, "wrote %s (%d bytes)\n", args[2], len(raw))
		return nil
	case "rm":
		if len(args) != 2 {
			return fmt.Errorf("%w: measure rm ID", errUsage)
		}
		if err := c.request("DELETE", "/api/measure/"+url.PathEscape(args[1]), nil, nil); err != nil {
			return err
		}
		fmt.Fprintf(c.out, "deleted %s\n", args[1])
		return nil
	case "stop":
		if err := c.request("POST", "/api/measure/stop", nil, nil); err != nil {
			return err
		}
		fmt.Fprintln(c.out, "sweep stopped")
		return nil
	case "rename":
		if len(args) < 3 {
			return fmt.Errorf("%w: measure rename ID NAME", errUsage)
		}
		var m struct{ ID, Name string }
		if err := c.request("PATCH", "/api/measure/"+url.PathEscape(args[1]), map[string]string{"name": strings.Join(args[2:], " ")}, &m); err != nil {
			return err
		}
		fmt.Fprintf(c.out, "renamed %s: %s\n", m.ID, m.Name)
		return nil
	case "archive", "unarchive":
		if len(args) != 2 {
			return fmt.Errorf("%w: measure %s ID", errUsage, args[0])
		}
		on := args[0] == "archive"
		if err := c.request("PATCH", "/api/measure/"+url.PathEscape(args[1]), map[string]bool{"archived": on}, nil); err != nil {
			return err
		}
		if on {
			fmt.Fprintf(c.out, "archived %s\n", args[1])
		} else {
			fmt.Fprintf(c.out, "restored %s\n", args[1])
		}
		return nil
	}
	return fmt.Errorf("%w: measure [auto|sweep|show|ls|group|recording|export|rename|archive|unarchive|rm|stop]", errUsage)
}

func (c *cli) measureSweep(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: measure sweep CH --level DB", errUsage)
	}
	var ch int
	switch strings.ToUpper(args[0]) {
	case "L":
		ch = -1
	case "R":
		ch = -2
	default:
		n, err := strconv.Atoi(args[0])
		if err != nil || n < 0 || n > 7 {
			return fmt.Errorf("%w: output must be 0-5, L or R", errUsage)
		}
		if n == 6 || n == 7 {
			return fmt.Errorf("%w: output %d is a tweeter output and is never swept", errUsage, n)
		}
		ch = n
	}
	fl := flag.NewFlagSet("measure sweep", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	level := fl.Float64("level", math.NaN(), "Master volume during the sweep (dB, at most the gateway's ceiling)")
	name := fl.String("name", "", "name for the measurement")
	on := fl.String("on", "", "play through a pass-through measurement filter on these outputs, e.g. 2 or 2,3 (required for L/R)")
	profileFilter := fl.Bool("profile-filter", false, "with --on: load the active profile's filter for those outputs instead of a pass-through")
	filterProfile := fl.String("filter-profile", "", "with --profile-filter: another profile's filter instead of the active one's")
	ctx := contextFlags(fl)
	if err := fl.Parse(args[1:]); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if (*profileFilter || *filterProfile != "") && *on == "" {
		return fmt.Errorf("%w: --profile-filter needs --on (the outputs its filter goes on)", errUsage)
	}
	if *filterProfile != "" && !*profileFilter {
		return fmt.Errorf("%w: --filter-profile goes with --profile-filter", errUsage)
	}
	if math.IsNaN(*level) {
		return fmt.Errorf("%w: measure sweep needs --level DB (how loud the sweep plays; -32 worked well)", errUsage)
	}
	body := map[string]any{"channel": ch, "levelDb": *level, "name": *name, "filter": "", "filterChannels": []int{}}
	if *on != "" {
		var chs []int
		for _, f := range strings.Split(*on, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(f))
			if err != nil {
				return fmt.Errorf("%w: --on wants output numbers, e.g. --on 2,3", errUsage)
			}
			chs = append(chs, n)
		}
		body["filter"], body["filterChannels"] = "flat", chs
		if *profileFilter {
			body["filter"] = "profile"
		}
		if *filterProfile != "" {
			body["filterProfile"] = *filterProfile
		}
	}
	if err := ctx.into(body); err != nil {
		return err
	}
	var m measurement
	if err := c.request("POST", "/api/measure/sweep", body, &m); err != nil {
		return err
	}
	if c.json {
		return json.NewEncoder(c.out).Encode(m)
	}
	c.printMeasurement(m)
	return nil
}

func (c *cli) measureShow(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: measure show ID [--gate MS]", errUsage)
	}
	fl := flag.NewFlagSet("measure show", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	gate := fl.Float64("gate", 0, "window after the peak in ms (default: the suggested gate)")
	if err := fl.Parse(args[1:]); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	path := "/api/measure/" + url.PathEscape(args[0])
	if *gate > 0 {
		path += "?gate=" + strconv.FormatFloat(*gate, 'f', -1, 64)
	}
	var m measurement
	if err := c.request("GET", path, nil, &m); err != nil {
		return err
	}
	if c.json {
		return json.NewEncoder(c.out).Encode(m)
	}
	c.printMeasurement(m)
	return nil
}

// printMeasurement shows the analysis and the gated response thinned to 1/3 octave.
func (c *cli) printMeasurement(m measurement) {
	switch {
	case m.Recording != nil:
		fmt.Fprintf(c.out, "%s  %s  %s, recorded at %g kHz / %d-bit\n", m.ID, m.Name, channelLabel(m.Channel), float64(m.Recording.SampleRate)/1000, m.Recording.Bits)
		c.printRecording(m)
	case m.Origin == "import":
		fmt.Fprintf(c.out, "%s  %s  %s, imported\n", m.ID, m.Name, channelLabel(m.Channel))
	default:
		fmt.Fprintf(c.out, "%s  %s  %s at %.1f dB\n", m.ID, m.Name, channelLabel(m.Channel), m.LevelDB)
	}
	pol := "normal"
	if m.Analysis.Polarity < 0 {
		pol = "inverted"
	}
	fmt.Fprintf(c.out, "mic peak %.1f dBFS   impulse at %.2f ms, polarity %s   noise %.0f dB below peak\n", m.MicPeakDBFS, m.Analysis.PeakMs, pol, -m.Analysis.NoiseDB)
	if m.Analysis.ReflectionMs > 0 {
		fmt.Fprintf(c.out, "first reflection %.2f ms (suggested gate %.2f ms, trust above %.0f Hz)\n", m.Analysis.ReflectionMs, m.Analysis.GateMs, 1000/m.Analysis.GateMs)
	} else {
		fmt.Fprintln(c.out, "no reflection found in the record")
	}
	if m.Method == measure.MethodOwn {
		fmt.Fprintln(c.out, "impulse computed by the gateway from the mic recording (the unit's own model returned noise)")
	}
	if len(m.Response) == 0 {
		return
	}
	fmt.Fprintf(c.out, "response, gate %.2f ms:\n", m.GateMs)
	tw := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
	next := m.Response[0].Hz
	for _, p := range m.Response {
		if p.Hz < next*0.999 {
			continue
		}
		fmt.Fprintf(tw, "  %.0f Hz\t%+.1f dB\n", p.Hz, p.DB)
		next = p.Hz * math.Pow(2, 1.0/3)
	}
	tw.Flush()
}

// defaultMusicDir is ~/Music, or nothing when there is no home directory.
func defaultMusicDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, "Music")
}

// appDir is the per-user application directory odx keeps its files in: ~/Library/Application Support/odx on macOS,
// ~/.local/share/odx on Linux (or under $XDG_DATA_HOME). Without a home directory it is relative.
func appDir() string {
	return appDirFor(runtime.GOOS, os.Getenv, os.UserConfigDir, os.UserHomeDir)
}

// closeAppDir makes the application directory the gateway's user's alone on Linux (mode 0700), making it first if
// need be. The comparison store there is plain JSON holding the blind secret (see compareKey), and the other stores
// would make the directory first as one anybody may read. On macOS, where that store is sealed, nothing is made and
// nothing changed.
func closeAppDir(goos, dir string) error {
	if goos != "linux" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return os.Chmod(dir, 0o700)
}

// appDirFor is appDir for a system and its environment. What odx keeps is data (measurements, EQ sets, comparisons,
// certificates), so on Linux it follows the XDG Base Directory Specification's data directory: $XDG_DATA_HOME when
// that is an absolute path (the specification has a relative one ignored), else ~/.local/share. Everywhere else it is
// the directory os.UserConfigDir names, as it has always been on macOS.
func appDirFor(goos string, getenv func(string) string, configDir, homeDir func() (string, error)) string {
	if goos == "linux" {
		if dir := getenv("XDG_DATA_HOME"); filepath.IsAbs(dir) {
			return filepath.Join(dir, "odx")
		}
		home, err := homeDir()
		if err != nil || home == "" {
			return "odx-data"
		}
		return filepath.Join(home, ".local", "share", "odx")
	}
	dir, err := configDir()
	if err != nil {
		return "odx-data"
	}
	return filepath.Join(dir, "odx")
}

// defaultDataDir is the measurements directory inside the per-user application directory
// (~/Library/Application Support/odx/measurements on macOS, ~/.local/share/odx/measurements on Linux); the other
// stores sit beside it.
func defaultDataDir() string {
	return filepath.Join(appDir(), "measurements")
}

// defaultEQSetsPath sits beside the measurements directory, never inside it: that directory's loader takes every
// .json file in it for a measurement.
func defaultEQSetsPath() string {
	return filepath.Join(filepath.Dir(defaultDataDir()), "eq-sets.json")
}

// defaultCompareStorePath sits beside eq-sets.json and prefs.json, never inside the measurements directory.
func defaultCompareStorePath() string {
	return filepath.Join(filepath.Dir(defaultDataDir()), "compare-store.bin")
}

// defaultRestorePointPath sits beside eq-sets.json, never inside the measurements directory.
func defaultRestorePointPath() string {
	return filepath.Join(filepath.Dir(defaultDataDir()), "restore-point.json")
}

// defaultAuditionPath sits beside eq-sets.json, never inside the measurements directory.
func defaultAuditionPath() string {
	return filepath.Join(filepath.Dir(defaultDataDir()), "audition.json")
}

// defaultCompareKey is the keychain on macOS and a plain file elsewhere, where there is no security(1).
func defaultCompareKey(goos string) string {
	if goos == "darwin" {
		return "keychain"
	}
	return "plain"
}

// compareKey is the key --compare-key names: the login keychain's (service odx, account compare-key), or none for
// a plain file. Plain
// is refused on macOS, where the keychain is there: the file holds the blind secret. The keychain is refused elsewhere, where security(1) is not.
// On Linux that leaves the comparisons as JSON only the gateway's user can read (mode 0600, secret.WriteFileAtomic,
// in the application directory, which serve closes to other users when it starts: closeAppDir): there is no keyring a service without a desktop session can count on, and a key kept in a
// file beside the one it locks would protect nothing more than the file's mode already does.
func compareKey(kind, goos string) (secret.Key, error) {
	switch kind {
	case "keychain":
		if goos != "darwin" {
			return nil, fmt.Errorf("the keychain is macOS's; use plain on %s", goos)
		}
		return &secret.Keychain{Service: "odx", Account: "compare-key", Label: "odx comparisons key"}, nil
	case "plain":
		if goos == "darwin" {
			return nil, errors.New("plain is for systems without a keychain; on macOS the comparisons are encrypted with a key in the keychain")
		}
		return nil, nil
	}
	return nil, fmt.Errorf("%q: want keychain or plain", kind)
}

// designFlags registers a correction design's flags (correct, audition start) on fl; body builds the request from
// them once fl is parsed. --room switches to the in-room design (engine "room"): its own settings under "room", the
// speaker correction's window, upper limit, smoothing and phase switch refused with it.
func designFlags(fl *flag.FlagSet) (body func() (map[string]any, error)) {
	left := fl.String("left", "", "measurement for the left speaker (with --room: the left side's seat sweep)")
	right := fl.String("right", "", "measurement for the right speaker (with --room: the right side's seat sweep)")
	gate := fl.Float64("gate", 0, "window after the peak in ms (default: each measurement's suggested gate)")
	boost := fl.Float64("boost", 3, "most the correction may raise, dB")
	cut := fl.Float64("cut", 20, "most it may lower, dB")
	maxHz := fl.Float64("max", 20000, "highest corrected frequency, Hz")
	smoothArg := fl.String("smooth", "", "smoothing of the measured response in octaves, 1/48..1, e.g. 1/3 or 0.333 (default: 1/12, as DEQX's cloud)")
	linear := fl.Bool("linear-phase", false, "correct the magnitude only, leaving the speaker's phase (default: correct both, as DEQX's cloud)")
	outputs := fl.String("outputs", "2,3", "outputs the left and right filters go on")
	room := fl.Bool("room", false, "an in-room correction from seat sweeps (FDW, target, minimum phase) instead of the speaker correction")
	moreLeft := fl.String("more-left", "", "--room: more seat sweeps of the left side, comma-separated, averaged with --left")
	moreRight := fl.String("more-right", "", "--room: more seat sweeps of the right side")
	roomLow := fl.Float64("room-low", 0, "--room: lowest corrected frequency, Hz (default 20)")
	roomHigh := fl.Float64("room-high", 0, "--room: highest corrected frequency, Hz (default 500)")
	target := fl.String("target", "", "--room: target preset (default, flat, harman2013, bk1974, dolby-music)")
	phase := fl.Bool("phase", false, "--room: also correct the excess phase, within the pre-ringing limits")
	phaseLow := fl.Float64("phase-low", 0, "--room --phase: lowest frequency of the phase correction, Hz (default 100)")
	phaseHigh := fl.Float64("phase-high", 0, "--room --phase: highest, Hz (default 1000)")
	base := fl.String("base", "", "--room: none when the sweeps measured the uncorrected speaker and their context does not say")
	return func() (map[string]any, error) {
		if *left == "" && *right == "" {
			return nil, fmt.Errorf("%w: name --left ID and/or --right ID (see odx measure)", errUsage)
		}
		set := map[string]bool{}
		fl.Visit(func(f *flag.Flag) { set[f.Name] = true })
		for _, name := range []string{"gate", "max", "smooth", "linear-phase"} {
			if *room && set[name] {
				return nil, fmt.Errorf("%w: --%s is the speaker correction's; --room takes --room-low, --room-high, --target, --phase", errUsage, name)
			}
		}
		for _, name := range []string{"more-left", "more-right", "room-low", "room-high", "target", "phase", "phase-low", "phase-high", "base"} {
			if !*room && set[name] {
				return nil, fmt.Errorf("%w: --%s needs --room", errUsage, name)
			}
		}
		if *left == "" && *moreLeft != "" || *right == "" && *moreRight != "" {
			return nil, fmt.Errorf("%w: --more-left and --more-right need that side's --left or --right", errUsage)
		}
		if !*phase && (set["phase-low"] || set["phase-high"]) {
			return nil, fmt.Errorf("%w: --phase-low and --phase-high set the excess-phase correction's band; add --phase", errUsage)
		}
		smooth := 0.0 // the design's default
		if *smoothArg != "" {
			v, err := parseOctaves(*smoothArg)
			if err != nil || !(v >= 1.0/48-1e-12 && v <= 1) {
				return nil, fmt.Errorf("%w: --smooth wants a width between 1/48 and 1 octave, e.g. 1/3 or 0.333", errUsage)
			}
			smooth = v
		}
		var outs [2]int
		parts := strings.Split(*outputs, ",")
		if len(parts) != 2 {
			return nil, fmt.Errorf("%w: --outputs wants two output numbers, e.g. 2,3", errUsage)
		}
		for i, p := range parts {
			n, err := strconv.Atoi(strings.TrimSpace(p))
			if err != nil {
				return nil, fmt.Errorf("%w: --outputs wants two output numbers, e.g. 2,3", errUsage)
			}
			outs[i] = n
		}
		body := map[string]any{
			"left": *left, "right": *right,
			"params":  map[string]any{"gateMs": *gate, "maxHz": *maxHz, "boostDb": *boost, "cutDb": *cut, "smoothOctaves": smooth, "linearPhase": *linear},
			"outputs": map[string]int{"left": outs[0], "right": outs[1]},
		}
		if *room {
			delete(body, "params")
			body["engine"] = "room"
			body["room"] = roomBody(set, roomFlags{boost: *boost, cut: *cut, low: *roomLow, high: *roomHigh, moreLeft: *moreLeft, moreRight: *moreRight,
				target: *target, base: *base, phase: *phase, phaseLow: *phaseLow, phaseHigh: *phaseHigh})
		}
		return body, nil
	}
}

// correct designs a speaker correction (or with --room an in-room one) from stored measurements and shows what it
// does, or installs it.
func (c *cli) correct(args []string) error {
	fl := flag.NewFlagSet("correct", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	design := designFlags(fl)
	install := fl.String("install", "", "install the correction as a profile with this name")
	if err := fl.Parse(args); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	body, err := design()
	if err != nil {
		return err
	}
	room := body["engine"] == "room"
	if *install != "" {
		body["name"] = *install
		if err := c.request("POST", "/api/correct/install", body, nil); err != nil {
			return err
		}
		fmt.Fprintf(c.out, "installed profile %q; select it with: odx profile use %q\n", *install, *install)
		return nil
	}
	var res struct {
		Sides []struct {
			Measurement string  `json:"measurement"`
			Output      int     `json:"output"`
			LowHz       float64 `json:"lowHz"`
			LevelDB     float64 `json:"levelDb"`
			Measured    []struct{ Hz, DB float64 }
			Corrected   []struct{ Hz, DB float64 }
			Gain        []struct{ Hz, DB float64 }
		}
	}
	if c.json { // the gateway's own shape, not this command's reading of it
		var raw json.RawMessage
		if err := c.request("POST", "/api/correct/preview", body, &raw); err != nil {
			return err
		}
		_, err := c.out.Write(append(raw, '\n'))
		return err
	}
	if room {
		return c.showRoomCorrection(body)
	}
	if err := c.request("POST", "/api/correct/preview", body, &res); err != nil {
		return err
	}
	for _, s := range res.Sides {
		fmt.Fprintf(c.out, "%s -> output %d: corrected from %.0f Hz, target level %.1f dB\n", s.Measurement, s.Output, s.LowHz, s.LevelDB)
		tw := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "  FREQ\tSPEAKER\tFILTER\tRESULT")
		next := 0.0
		for i, p := range s.Measured {
			if p.Hz < next*0.999 {
				continue
			}
			fmt.Fprintf(tw, "  %.0f Hz\t%+.1f\t%+.1f\t%+.1f\n", p.Hz, p.DB, s.Gain[i].DB, s.Corrected[i].DB)
			next = p.Hz * math.Pow(2, 1.0/3)
		}
		tw.Flush()
	}
	fmt.Fprintln(c.out, "add --install NAME to put it on the unit as a profile")
	return nil
}

// roomFlags are odx correct --room's settings.
type roomFlags struct {
	boost, cut, low, high float64
	moreLeft, moreRight   string
	target, base          string
	phase                 bool
	phaseLow, phaseHigh   float64
}

// roomBody is the request's "room" object: only what was set, so the gateway's defaults hold for the rest.
func roomBody(set map[string]bool, f roomFlags) map[string]any {
	o := map[string]any{}
	for _, s := range []struct {
		flag, key string
		v         float64
	}{{"boost", "boostDb", f.boost}, {"cut", "cutDb", f.cut}, {"room-low", "lowHz", f.low}, {"room-high", "highHz", f.high}} {
		if set[s.flag] {
			o[s.key] = s.v
		}
	}
	pos := map[string]any{}
	for side, list := range map[string]string{"left": f.moreLeft, "right": f.moreRight} {
		if list != "" {
			pos[side] = strings.Split(list, ",")
		}
	}
	if len(pos) > 0 {
		o["positions"] = pos
	}
	if f.target != "" {
		o["target"] = map[string]any{"id": f.target}
	}
	if f.base != "" {
		o["base"] = f.base
	}
	if f.phase {
		ph := map[string]any{"on": true}
		if set["phase-low"] {
			ph["lowHz"] = f.phaseLow
		}
		if set["phase-high"] {
			ph["highHz"] = f.phaseHigh
		}
		o["phase"] = ph
	}
	return o
}

// showRoomCorrection previews the room engine's design and prints it: per side what it stacks on, the seat, filter,
// result and target every third of an octave up to twice the corrected band, the nulls left alone and the phase
// correction.
func (c *cli) showRoomCorrection(body map[string]any) error {
	type pt struct{ Hz, DB float64 }
	var res struct {
		Sides []struct {
			Measurement string   `json:"measurement"`
			Output      int      `json:"output"`
			LowHz       float64  `json:"lowHz"`
			Notes       []string `json:"notes"`
			Measured    []pt
			Corrected   []pt
			Gain        []pt
			Target      []pt
			Room        struct {
				Positions   []string `json:"positions"`
				HighHz      float64  `json:"highHz"`
				ExtensionHz float64  `json:"extensionHz"`
				NotFilled   []pt     `json:"notFilled"`
				Phase       *struct {
					Strength       float64 `json:"strength"`
					MaxStrength    float64 `json:"maxStrength"`
					AdvanceMs      float64 `json:"advanceMs"`
					ExcessBeforeMs float64 `json:"excessBeforeMs"`
					ExcessAfterMs  float64 `json:"excessAfterMs"`
					PreRing        struct {
						PreEnergyDB float64 `json:"preEnergyDb"`
						LimitDB     float64 `json:"limitDb"`
						Pass        bool    `json:"pass"`
					} `json:"preRing"`
					FilterPreRing struct {
						PreEnergyDB float64 `json:"preEnergyDb"`
						Pass        bool    `json:"pass"`
					} `json:"filterPreRing"`
				} `json:"phase"`
			} `json:"room"`
		}
	}
	if err := c.request("POST", "/api/correct/preview", body, &res); err != nil {
		return err
	}
	for _, s := range res.Sides {
		fmt.Fprintf(c.out, "%s -> output %d: in-room correction %.0f–%.0f Hz from %d position(s)\n", s.Measurement, s.Output, s.LowHz, s.Room.HighHz, len(s.Room.Positions))
		for _, n := range s.Notes {
			fmt.Fprintf(c.out, "  %s\n", n)
		}
		tw := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "  FREQ\tSEAT\tFILTER\tRESULT\tTARGET")
		next := 0.0
		for i, p := range s.Measured {
			if p.Hz < next*0.999 || p.Hz > 2*s.Room.HighHz || i >= len(s.Gain) || i >= len(s.Corrected) || i >= len(s.Target) {
				continue
			}
			fmt.Fprintf(tw, "  %.0f Hz\t%+.1f\t%+.1f\t%+.1f\t%+.1f\n", p.Hz, p.DB, s.Gain[i].DB, s.Corrected[i].DB, s.Target[i].DB)
			next = p.Hz * math.Pow(2, 1.0/3)
		}
		tw.Flush()
		if s.Room.ExtensionHz > 0 {
			fmt.Fprintf(c.out, "  no boost below the speaker's bass extension, %.0f Hz\n", s.Room.ExtensionHz)
		}
		for _, n := range s.Room.NotFilled {
			fmt.Fprintf(c.out, "  null at %.0f Hz (%.1f dB under the target) left alone\n", n.Hz, -n.DB)
		}
		if ph := s.Room.Phase; ph != nil {
			verdict := "within"
			if !ph.PreRing.Pass || !ph.FilterPreRing.Pass {
				verdict = "past"
			}
			fmt.Fprintf(c.out, "  excess phase: strength %.2f (the anticipation allows %.2f), %.2f ms ahead of the lobe; excess group delay %.2f -> %.2f ms RMS; pre-ringing at the seat %.1f dB, the filter alone %.1f dB, %s the %.0f dB limit\n",
				ph.Strength, ph.MaxStrength, ph.AdvanceMs, ph.ExcessBeforeMs, ph.ExcessAfterMs, ph.PreRing.PreEnergyDB, ph.FilterPreRing.PreEnergyDB, verdict, ph.PreRing.LimitDB)
		}
	}
	fmt.Fprintln(c.out, "add --install NAME to put it on the unit as a profile")
	return nil
}

// roomEQ proposes parametric-EQ cuts for the room's bass peaks from in-room sweeps, and applies them on request.
func (c *cli) roomEQ(args []string) error {
	fl := flag.NewFlagSet("roomeq", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	left := fl.String("left", "", "in-room sweep of the left side")
	right := fl.String("right", "", "in-room sweep of the right side")
	gain := fl.Float64("room-gain", math.NaN(), "bass allowed above the midband below 60 Hz, dB (default 4)")
	bands := fl.Int("max-bands", -1, "most cuts per side (default 4)")
	cut := fl.Float64("max-cut", math.NaN(), "deepest cut, dB (default 8)")
	tol := fl.Float64("tolerance", math.NaN(), "peaks this far over the target are left alone, dB (default 1.5)")
	apply := fl.Bool("apply", false, "write the cuts to the unit's EQ, replacing that side's bands")
	group := fl.String("group", "", "a measurement group: its positions are averaged per side")
	var avg averageFlags
	avg.register(fl)
	if err := fl.Parse(args); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	body := map[string]any{}
	switch {
	case *group != "" && (*left != "" || *right != ""):
		return fmt.Errorf("%w: roomeq takes --group or --left/--right, not both", errUsage)
	case *group != "":
		body["group"] = *group
		o, err := avg.options()
		if err != nil {
			return err
		}
		if len(o) > 0 {
			body["average"] = o
		}
	case *left == "" && *right == "":
		return fmt.Errorf("%w: roomeq needs --left ID and/or --right ID (in-room sweeps, see odx measure), or --group NAME", errUsage)
	case avg.set():
		return fmt.Errorf("%w: --method, --normalize and --centre-weight average a --group", errUsage)
	}
	if *left != "" {
		body["left"] = *left
	}
	if *right != "" {
		body["right"] = *right
	}
	if !math.IsNaN(*gain) {
		body["roomGainDb"] = *gain
	}
	if *bands >= 0 {
		body["maxBands"] = *bands
	}
	if !math.IsNaN(*cut) {
		body["maxCutDb"] = *cut
	}
	if !math.IsNaN(*tol) {
		body["toleranceDb"] = *tol
	}
	path := "/api/roomeq/preview"
	if *apply {
		path = "/api/roomeq/apply"
	}
	var res struct {
		Sides []struct {
			Channel     string   `json:"channel"`
			Measurement string   `json:"measurement"`
			Group       string   `json:"group"`
			Members     []string `json:"members"`
			LevelDB     float64  `json:"levelDb"`
			Bands       []struct {
				Fc float64 `json:"Fc"`
				DB float64 `json:"dB"`
				Q  float64 `json:"Q"`
			} `json:"bands"`
			Before, After []struct{ Hz, DB, Target float64 }
			Skipped       []struct {
				Hz       float64 `json:"hz"`
				ExcessDB float64 `json:"excessDb"`
				SpreadDB float64 `json:"spreadDb"`
			} `json:"skipped"`
		}
	}
	if c.json { // the gateway's own shape, not this command's reading of it
		var raw json.RawMessage
		if err := c.request("POST", path, body, &raw); err != nil {
			return err
		}
		_, err := c.out.Write(append(raw, '\n'))
		return err
	}
	if err := c.request("POST", path, body, &res); err != nil {
		return err
	}
	for _, s := range res.Sides {
		from := s.Measurement
		if s.Group != "" {
			from = fmt.Sprintf("group %s, average of %d positions", s.Group, len(s.Members))
		}
		fmt.Fprintf(c.out, "%s (%s): midband level %.1f dB\n", s.Channel, from, s.LevelDB)
		if len(s.Bands) == 0 {
			fmt.Fprintln(c.out, "  nothing sticks out; no cuts")
		}
		for _, b := range s.Bands {
			fmt.Fprintf(c.out, "  cut %.0f Hz %+.1f dB Q %.1f\n", b.Fc, b.DB, b.Q)
		}
		for _, k := range s.Skipped {
			fmt.Fprintf(c.out, "  left alone: %.0f Hz %+.1f dB over the target, but the positions disagree (spread ±%.1f dB)\n", k.Hz, k.ExcessDB, k.SpreadDB)
		}
		worst := func(pts []struct{ Hz, DB, Target float64 }) float64 {
			m := -math.MaxFloat64
			for _, p := range pts {
				if p.Hz <= 300 {
					m = math.Max(m, p.DB-p.Target)
				}
			}
			return m
		}
		fmt.Fprintf(c.out, "  worst excess over the target: %+.1f dB before, %+.1f dB after\n", worst(s.Before), worst(s.After))
	}
	if *apply {
		fmt.Fprintln(c.out, "applied to the unit's EQ (odx peq ls shows the bands; odx peq clear removes them all)")
	} else {
		fmt.Fprintln(c.out, "add --apply to write these cuts to the unit's EQ")
	}
	return nil
}

// importCmd loads a WAV from disk: as a filter profile, or as a stored measurement.
func (c *cli) importCmd(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("%w: import fir|measurement FILE.wav …", errUsage)
	}
	kind, file := args[0], args[1]
	if kind != "fir" && kind != "measurement" {
		return fmt.Errorf("%w: import fir|measurement FILE.wav …", errUsage)
	}
	fl := flag.NewFlagSet("import "+kind, flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	name := fl.String("name", "", "name for the profile or measurement")
	outputs := fl.String("outputs", "", "outputs for a mono or stereo filter, e.g. 2,3 (default 2,3)")
	channels := fl.String("channels", "", "file channel to output map for a multichannel filter, e.g. 0:2,1:3")
	fullHigh := fl.Bool("full-range-on-high-outputs", false, "outputs 6 and 7 drive full-range speakers, not tweeters: lifts the tweeter high-pass rule for them")
	protectHz := fl.Float64("tweeter-protect-hz", 0, "raise the tweeter rule's edge (default and lowest 500 Hz): tweeter filters at least 20 dB down below it")
	oldHigh := fl.Bool("allow-full-range-high", false, "gone; see --full-range-on-high-outputs")
	channel := fl.String("channel", "", "the output the measurement stands for: 0-7, or L/R for a whole side")
	fileChannel := fl.Int("file-channel", -1, "which channel of a multichannel file to take")
	if err := fl.Parse(args[2:]); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if *oldHigh {
		return fmt.Errorf("%w: %s", errUsage, oldTweeterFlag)
	}
	if *name == "" {
		return fmt.Errorf("%w: import needs --name", errUsage)
	}
	if kind == "fir" && (*channel != "" || *fileChannel >= 0) {
		return fmt.Errorf("%w: --channel and --file-channel belong to import measurement", errUsage)
	}
	if kind == "measurement" && (*outputs != "" || *channels != "" || *fullHigh || *protectHz != 0) {
		return fmt.Errorf("%w: --outputs, --channels, --full-range-on-high-outputs and --tweeter-protect-hz belong to import fir", errUsage)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	body := map[string]any{"name": *name, "wav": base64.StdEncoding.EncodeToString(data)}
	switch kind {
	case "fir":
		if *channels != "" {
			m := map[string]int{}
			for _, pair := range strings.Split(*channels, ",") {
				k, v, ok := strings.Cut(strings.TrimSpace(pair), ":")
				out, err := strconv.Atoi(strings.TrimSpace(v))
				if !ok || err != nil {
					return fmt.Errorf("%w: --channels wants file:output pairs, e.g. 0:2,1:3", errUsage)
				}
				m[strings.TrimSpace(k)] = out
			}
			body["channels"] = m
		} else if *outputs != "" {
			parts := strings.Split(*outputs, ",")
			l, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
			r, err2 := 0, error(nil)
			if len(parts) == 2 {
				r, err2 = strconv.Atoi(strings.TrimSpace(parts[1]))
			}
			if len(parts) != 2 || err1 != nil || err2 != nil {
				return fmt.Errorf("%w: --outputs wants two output numbers, e.g. 2,3", errUsage)
			}
			body["outputs"] = map[string]int{"left": l, "right": r}
		}
		if *fullHigh {
			body["fullRangeOnHighOutputs"] = true
		}
		if *protectHz != 0 {
			body["tweeterProtectHz"] = *protectHz
		}
		var raw json.RawMessage
		if err := c.request("POST", "/api/import/fir", body, &raw); err != nil {
			return err
		}
		if c.json {
			_, err := c.out.Write(append(raw, '\n'))
			return err
		}
		fmt.Fprintf(c.out, "installed profile %q; select it with: odx profile use %q\n", *name, *name)
		return nil
	case "measurement":
		if *channel == "" {
			return fmt.Errorf("%w: import measurement needs --channel (output 0-7, or L/R)", errUsage)
		}
		ch := 0
		switch strings.ToUpper(*channel) {
		case "L":
			ch = -1
		case "R":
			ch = -2
		default:
			n, err := strconv.Atoi(*channel)
			if err != nil || n < 0 || n > 7 {
				return fmt.Errorf("%w: --channel must be 0-7, L or R", errUsage)
			}
			ch = n
		}
		body["channel"] = ch
		if *fileChannel >= 0 {
			body["fileChannel"] = *fileChannel
		}
		var m measurement
		if err := c.request("POST", "/api/import/measurement", body, &m); err != nil {
			return err
		}
		if c.json {
			return json.NewEncoder(c.out).Encode(m)
		}
		c.printMeasurement(m)
		return nil
	}
	return fmt.Errorf("%w: import fir|measurement FILE.wav …", errUsage)
}

// parseOctaves reads a width in octaves as a decimal (0.333) or a fraction (1/3).
func parseOctaves(s string) (float64, error) {
	num, den, isFrac := strings.Cut(s, "/")
	n, err := strconv.ParseFloat(strings.TrimSpace(num), 64)
	if err != nil {
		return 0, err
	}
	if !isFrac {
		return n, nil
	}
	d, err := strconv.ParseFloat(strings.TrimSpace(den), 64)
	if err != nil || d == 0 {
		return 0, fmt.Errorf("bad fraction %q", s)
	}
	return n / d, nil
}
