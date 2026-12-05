package main

import (
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/raop"
	"github.com/fim/odx/internal/roon"
	"github.com/fim/odx/internal/slimproto"
	"github.com/fim/odx/internal/spotify"
	"github.com/fim/odx/internal/streamer"
	"github.com/fim/odx/internal/upnp"
)

// registerFrontends hands the gateway its protocol front ends: the one place they are wired. Each is built from cfg
// (the hub as Sink, ffmpeg as Dec, the player's name, the LAN address, a state directory) and registered; the gateway
// lists every one and runs those named in --frontends and not switched off by hand.
func registerFrontends(gw *gateway.Gateway, cfg streamer.Config) {
	gw.RegisterFrontend(slimproto.New(cfg))
	gw.RegisterFrontend(upnp.New(cfg))
	gw.RegisterFrontend(raop.New(cfg))
	gw.RegisterFrontend(spotify.New(cfg))
}

// frontendIDs are the front ends serve --frontends may name.
var frontendIDs = []string{"slimproto", "upnp", "airplay", "spotify"}

// parseFrontends reads serve --frontends: "off" (or nothing) for none, else a comma-separated list of front ends.
func parseFrontends(s string) ([]string, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "off" {
		return nil, nil
	}
	var out []string
	for _, id := range strings.Split(s, ",") {
		id = strings.TrimSpace(id)
		if !slices.Contains(frontendIDs, id) {
			return nil, fmt.Errorf("%q is not a front end: want off, or some of %s", id, strings.Join(frontendIDs, ","))
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

// parseRoon reads serve --roon: "off" for no Roon extension; "on" (or nothing) for the Core on this machine, its
// port found by SOOD; or the Core's "host" or "host:port" (docs/ROON.md).
func parseRoon(s string) (*roon.Config, error) {
	s = strings.TrimSpace(s)
	switch s {
	case "off":
		return nil, nil
	case "", "on":
		return &roon.Config{}, nil
	}
	if strings.ContainsAny(s, " \t/") {
		return nil, fmt.Errorf("%q is not off, on, host or host:port", s)
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		if strings.Count(s, ":") == 1 { // "host:" or similar
			return nil, fmt.Errorf("%q is not off, on, host or host:port", s)
		}
		return &roon.Config{Host: strings.Trim(s, "[]")}, nil
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 || host == "" {
		return nil, fmt.Errorf("%q is not off, on, host or host:port", s)
	}
	return &roon.Config{Host: host, Port: p}, nil
}

// streamerState is what the CLI reads of GET /api/streamer.
type streamerState struct {
	Enabled   bool `json:"enabled"`
	Frontends []struct {
		ID, Name string
		On       bool
		Status   struct{ State, Detail string }
	} `json:"frontends"`
	Session *struct {
		Source, Controller, State string
		Format                    struct{ Rate, Bits int }
		Meta                      struct{ Title, Artist, Album string }
		PositionMs                int64
	} `json:"session"`
	Output struct {
		Selected string
		Wired    struct {
			Available bool
			Devices   []struct{ Name, ID string }
			Device    string
			Error     string
			Rate      int
			Resampled bool
		}
		Wireless struct {
			Available, Playing bool
			URL, Error         string
			DelayMs            int64
			DelayMeasured      bool
		}
		BitPerfect bool
	} `json:"output"`
	Volume    struct{ Mode string }                `json:"volume"`
	Roon      struct{ State, Core, Detail string } `json:"roon"`
	DEQXInput struct {
		Current, Wanted string
		Matches         bool
	} `json:"deqxInput"`
}

func khz(rate int) string {
	return strings.TrimSuffix(strings.TrimRight(strconv.FormatFloat(float64(rate)/1000, 'f', 1, 64), "0"), ".") + " kHz"
}

func (c *cli) streamer(args []string) error {
	cmd := "status"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "status":
		return c.streamerStatus()
	case "output":
		if len(args) == 0 {
			return fmt.Errorf("usage: odx streamer output wired DEVICE | wireless | none")
		}
		body := map[string]any{"output": args[0]}
		switch {
		case args[0] == "none":
			body["output"] = ""
		case args[0] == "wired" && len(args) > 1:
			body["device"] = strings.Join(args[1:], " ")
		case len(args) > 1:
			return fmt.Errorf("only the wired output takes a device")
		}
		if err := c.request("POST", "/api/streamer/output", body, nil); err != nil {
			return err
		}
		return c.streamerStatus()
	case "test":
		body := map[string]any{"signal": "pink"}
		if len(args) > 0 {
			body["signal"] = args[0]
		}
		if len(args) > 1 {
			s, err := strconv.ParseFloat(args[1], 64)
			if err != nil {
				return fmt.Errorf("seconds %q is not a number", args[1])
			}
			body["seconds"] = s
		}
		var out struct {
			Test struct {
				Signal  string
				Seconds float64
			}
			Output struct{ Selected string }
		}
		if err := c.request("POST", "/api/streamer/test", body, &out); err != nil {
			return err
		}
		where := "no output (choose one: odx streamer output …)"
		if out.Output.Selected != "" {
			where = "the " + out.Output.Selected + " output"
		}
		fmt.Fprintf(c.out, "playing %s for %g s to %s\n", out.Test.Signal, out.Test.Seconds, where)
		return nil
	case "stop":
		return c.request("POST", "/api/streamer/control", map[string]any{"action": "stop"}, nil)
	case "volume":
		if len(args) != 1 {
			return fmt.Errorf("usage: odx streamer volume fixed|down")
		}
		return c.request("POST", "/api/streamer/volume-mode", map[string]any{"mode": args[0]}, nil)
	case "frontend":
		if len(args) != 2 || (args[1] != "on" && args[1] != "off") {
			return fmt.Errorf("usage: odx streamer frontend ID on|off")
		}
		return c.request("POST", "/api/streamer/frontend", map[string]any{"id": args[0], "on": args[1] == "on"}, nil)
	}
	return fmt.Errorf("unknown streamer command %q (status, output, test, stop, volume, frontend)", cmd)
}

func (c *cli) streamerStatus() error {
	var raw json.RawMessage
	if err := c.request("GET", "/api/streamer", nil, &raw); err != nil {
		return err
	}
	if c.json {
		c.printRaw(raw)
		return nil
	}
	var st streamerState
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	if s := st.Session; s == nil {
		fmt.Fprintln(c.out, "nothing playing")
	} else {
		what := s.Meta.Title
		if s.Meta.Artist != "" {
			what = s.Meta.Artist + " — " + what
		}
		fmt.Fprintf(c.out, "%s: %s (%s, %s) %s %d bit, %d:%02d\n", s.State, what, s.Source, s.Controller, khz(s.Format.Rate), s.Format.Bits,
			s.PositionMs/60000, s.PositionMs/1000%60)
	}
	o := st.Output
	exact := ""
	if o.BitPerfect {
		exact = ", bit-perfect"
	}
	switch o.Selected {
	case "wired":
		line := fmt.Sprintf("output: wired, %q", o.Wired.Device)
		if o.Wired.Rate != 0 {
			line += " at " + khz(o.Wired.Rate)
		}
		if o.Wired.Resampled {
			line += ", resampled by the system (the device runs at another rate than the track)"
		}
		if o.Wired.Error != "" {
			line += ": " + o.Wired.Error
		}
		fmt.Fprintln(c.out, line+exact)
	case "wireless":
		line := "output: wireless, " + o.Wireless.URL
		if o.Wireless.Playing {
			how := "assumed"
			if o.Wireless.DelayMeasured {
				how = "measured"
			}
			line += fmt.Sprintf(", fetched by the DEQX's streamer (delay %.1f s, %s)", float64(o.Wireless.DelayMs)/1000, how)
		}
		if o.Wireless.Error != "" {
			line += ": " + o.Wireless.Error
		}
		fmt.Fprintln(c.out, line+exact)
	default:
		fmt.Fprintln(c.out, "output: none chosen (odx streamer output wired DEVICE | wireless)")
	}
	if o.Selected != "wired" || o.Wired.Error != "" {
		var names []string
		for _, d := range o.Wired.Devices {
			names = append(names, strconv.Quote(d.Name))
		}
		if len(names) > 0 {
			fmt.Fprintln(c.out, "wired devices:", strings.Join(names, ", "))
		}
	}
	fmt.Fprintln(c.out, "volume from controllers:", map[string]string{"fixed": "ignored", "down": "followed downward"}[st.Volume.Mode])
	if in := st.DEQXInput; in.Wanted != "" && !in.Matches {
		fmt.Fprintf(c.out, "DEQX input: %s; this output plays into %s (odx source %s)\n", in.Current, in.Wanted, in.Wanted)
	}
	if !st.Enabled {
		fmt.Fprintln(c.out, "front ends: off (serve --frontends)")
	}
	for _, f := range st.Frontends {
		line := fmt.Sprintf("front end %s: %s", f.ID, f.Status.State)
		if f.Status.Detail != "" {
			line += " (" + f.Status.Detail + ")"
		}
		fmt.Fprintln(c.out, line)
	}
	if r := st.Roon; r.State != "" {
		line := "roon: " + r.State
		if r.Core != "" {
			line += " (" + r.Core + ")"
		}
		if r.Detail != "" {
			line += ": " + r.Detail
		}
		fmt.Fprintln(c.out, line)
	}
	return nil
}
